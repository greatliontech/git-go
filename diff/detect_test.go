package diff_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type customFixedScorer struct {
	scheme diff.ScoreScheme
	score  int
}

func (s customFixedScorer) Scheme() diff.ScoreScheme { return s.scheme }

func (s customFixedScorer) Score(ctx context.Context, req diff.ScoreRequest) (diff.Score, error) {
	if err := ctx.Err(); err != nil {
		return diff.Score{}, err
	}
	if req.Content != nil {
		if _, err := req.Content.Size(ctx, req.Source); err != nil {
			return diff.Score{}, err
		}
		if _, err := req.Content.Read(ctx, req.Source); err != nil {
			return diff.Score{}, err
		}
	}
	return diff.Score{
		Value:          s.score,
		Scheme:         s.scheme,
		Provenance:     diff.ScoreProvenanceDetected,
		UnroundedKnown: true,
	}, nil
}

func TestCustomDetectionPolicyScorerAndPairer(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-rename-detect-inputs",
		"REQ-rename-detect-seams",
		"REQ-rename-detect-score-scheme",
		"REQ-rename-detect-facts",
		"REQ-rename-detect-destination",
		"REQ-rename-detect-source-reuse",
		"REQ-rename-detect-coverage",
		"REQ-rename-detect-content",
		"REQ-rename-detect-lifecycle",
		"REQ-rename-detect-stage-order",
		"REQ-rename-detect-search-report",
		"REQ-rename-detect-completeness",
		"REQ-rename-detect-endings",
		"REQ-rename-detect-evidence",
		"REQ-tree-compare-stage",
		"REQ-tree-compare-custom-detection",
		"REQ-tree-compare-pair-data",
		"REQ-tree-compare-pair-consumption",
	)
	ctx := context.Background()

	eOld, _ := makeBlobEntry("old.txt", object.ModeRegular, []byte("hello world\n"))
	eNew, _ := makeBlobEntry("new.txt", object.ModeRegular, []byte("hello world!\n"))

	diffs := []diff.TreeDifference{
		{
			Path:   "old.txt",
			Old:    diff.Side{Present: true, Path: "old.txt", Mode: object.ModeRegular, ID: eOld.TargetID(), Entry: eOld},
			Status: diff.StatusDeleted,
		},
		{
			Path:   "new.txt",
			New:    diff.Side{Present: true, Path: "new.txt", Mode: object.ModeRegular, ID: eNew.TargetID(), Entry: eNew},
			Status: diff.StatusAdded,
		},
	}

	customScheme := diff.ScoreScheme("custom-1000")
	scorer := customFixedScorer{scheme: customScheme, score: 875}
	pairer := diff.PairerFunc(func(ctx context.Context, req diff.PairRequest) (diff.PairAnswer, error) {
		sc, err := req.Scorer.Score(ctx, diff.ScoreRequest{
			Source:      req.Sources[0].Side,
			Destination: req.Destinations[0].Side,
			Content:     req.Content,
		})
		if err != nil {
			return diff.PairAnswer{}, err
		}
		return diff.PairAnswer{
			PassesRun: []diff.DetectionPass{diff.PassCustom},
			Pairs: []diff.PairDecision{
				{
					SourceCandidateIndex:      0,
					DestinationCandidateIndex: 0,
					Status:                    diff.StatusRenamed,
					Score:                     sc,
					Pass:                      diff.PassCustom,
					ConsumeSource:             true,
				},
			},
		}, nil
	})

	policy := diff.NewCustomPolicy(diff.CustomPolicyConfig{
		Name:   "test-custom-policy",
		Scheme: customScheme,
		Scorer: scorer,
		Pairer: pairer,
	})

	opts := diff.DefaultDetectionOptions()
	opts.Policy = policy
	opts.Content = diff.EntryContentSource()
	report, err := diff.Detect(ctx, diffs, opts)
	if err != nil {
		t.Fatalf("Detect with custom policy failed: %v", err)
	}

	// CustomPolicyConfig with empty Scheme derives ScoreScheme from Scorer's optional SchemeReporter.
	derivedOpts := diff.DefaultDetectionOptions()
	derivedOpts.Policy = diff.NewCustomPolicy(diff.CustomPolicyConfig{
		Name:   "test-scorer-scheme",
		Scorer: scorer,
		Pairer: pairer,
	})
	derivedOpts.Content = diff.EntryContentSource()
	derivedReport, err := diff.Detect(ctx, diffs, derivedOpts)
	if err != nil {
		t.Fatalf("Detect with scorer-derived scheme failed: %v", err)
	}
	if derivedReport.Evidence.ScoreScheme != customScheme {
		t.Fatalf("expected ScoreScheme %q from Scorer.Scheme(), got %q", customScheme, derivedReport.Evidence.ScoreScheme)
	}
	if len(report.Differences) != 1 {
		t.Fatalf("expected 1 paired rename difference, got %+v", report.Differences)
	}
	d := report.Differences[0]
	if d.Status != diff.StatusRenamed || d.Old.Path != "old.txt" || d.New.Path != "new.txt" ||
		d.Score.Value != 875 || d.Score.Scheme != customScheme {
		t.Fatalf("unexpected paired difference: %+v", d)
	}
	if d.Evidence == nil || d.Evidence.PolicyName != "test-custom-policy" || d.Evidence.Pass != diff.PassCustom || !d.Evidence.SourceConsumed {
		t.Fatalf("unexpected PairEvidence: %+v", d.Evidence)
	}
	if report.Evidence.ScoringInvocations != 1 || report.Evidence.ContentBytesDelivered != uint64(len("hello world\n")) {
		t.Fatalf("unexpected DetectionEvidence counters: %+v", report.Evidence)
	}

	// Plain 1-method ScorerFunc and DetectionPolicyFunc work out of the box,
	// defaulting PolicyName to "custom" and ScoreScheme to diff.SchemeGit60000.
	fnScorerPol := diff.NewCustomPolicy(diff.CustomPolicyConfig{
		Scorer: diff.ScorerFunc(func(_ context.Context, _ diff.ScoreRequest) (diff.Score, error) {
			return diff.GitScore(42000), nil
		}),
		Pairer: pairer,
	})
	fnOpts := diff.DefaultDetectionOptions()
	fnOpts.Policy = fnScorerPol
	fnRep, err := diff.Detect(ctx, diffs, fnOpts)
	if err != nil || len(fnRep.Differences) != 1 || fnRep.Differences[0].Score.Value != 42000 {
		t.Fatalf("ScorerFunc custom policy failed: %+v (err=%v)", fnRep, err)
	}
	if fnRep.Evidence.PolicyName != "custom" || fnRep.Evidence.ScoreScheme != diff.SchemeGit60000 {
		t.Fatalf("unexpected ScorerFunc policy defaults: %+v", fnRep.Evidence)
	}

	directFuncOpts := diff.DefaultDetectionOptions()
	directFuncOpts.Content = diff.EntryContentSource()
	directFuncOpts.Policy = diff.DetectionPolicyFunc(func(ctx context.Context, req diff.PolicyRequest) (diff.DetectionReport, error) {
		if _, err := req.Content.Read(ctx, req.Differences[0].Old); err != nil {
			return diff.DetectionReport{}, err
		}
		return diff.DetectionReport{Differences: req.Differences}, nil
	})
	directRep, err := diff.Detect(ctx, diffs, directFuncOpts)
	if err != nil {
		t.Fatalf("DetectionPolicyFunc failed: %v", err)
	}
	if directRep.Evidence.PolicyName != "custom" || directRep.Evidence.ScoreScheme != diff.SchemeGit60000 || directRep.Evidence.ContentBytesDelivered != uint64(len("hello world\n")) {
		t.Fatalf("unexpected DetectionPolicyFunc evidence: %+v", directRep.Evidence)
	}
}

func TestDetectionAnswerValidation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-rename-detect-destination",
		"REQ-rename-detect-source-reuse",
		"REQ-rename-detect-answer-validation",
		"REQ-rename-detect-lifecycle",
		"REQ-rename-detect-evidence",
		"REQ-tree-compare-pair-consumption",
	)
	ctx := context.Background()

	id1 := computeObjectID(object.SHA1, object.KindBlob, []byte("1"))
	id2 := computeObjectID(object.SHA1, object.KindBlob, []byte("2"))
	baseDiffs := []diff.TreeDifference{
		{
			Path:   "del.txt",
			Old:    diff.Side{Present: true, Path: "del.txt", Mode: object.ModeRegular, ID: id1},
			Status: diff.StatusDeleted,
		},
		{
			Path:   "mod.txt",
			Old:    diff.Side{Present: true, Path: "mod.txt", Mode: object.ModeRegular, ID: id1},
			New:    diff.Side{Present: true, Path: "mod.txt", Mode: object.ModeRegular, ID: id2},
			Status: diff.StatusModified,
		},
		{
			Path:   "add1.txt",
			New:    diff.Side{Present: true, Path: "add1.txt", Mode: object.ModeRegular, ID: id1},
			Status: diff.StatusAdded,
		},
		{
			Path:   "add2.txt",
			New:    diff.Side{Present: true, Path: "add2.txt", Mode: object.ModeRegular, ID: id2},
			Status: diff.StatusAdded,
		},
	}

	cases := []struct {
		name         string
		allowCopies  bool
		incModified  bool
		decisions    []diff.PairDecision
		wantErrField string
	}{
		{
			name: "unknown source index",
			decisions: []diff.PairDecision{
				{SourceCandidateIndex: 99, DestinationCandidateIndex: 0, Status: diff.StatusRenamed, Score: diff.GitScore(60000), ConsumeSource: true},
			},
			wantErrField: "PairDecision.SourceCandidateIndex",
		},
		{
			name: "unknown destination index",
			decisions: []diff.PairDecision{
				{SourceCandidateIndex: 0, DestinationCandidateIndex: 99, Status: diff.StatusRenamed, Score: diff.GitScore(60000), ConsumeSource: true},
			},
			wantErrField: "PairDecision.DestinationCandidateIndex",
		},
		{
			name:        "duplicate destination consumption",
			allowCopies: true,
			decisions: []diff.PairDecision{
				{SourceCandidateIndex: 0, DestinationCandidateIndex: 0, Status: diff.StatusRenamed, Score: diff.GitScore(60000), ConsumeSource: true},
				{SourceCandidateIndex: 0, DestinationCandidateIndex: 0, Status: diff.StatusCopied, Score: diff.GitScore(60000), ConsumeSource: true},
			},
			wantErrField: "PairDecision.DestinationCandidateIndex",
		},
		{
			name: "source reused when copies disabled",
			decisions: []diff.PairDecision{
				{SourceCandidateIndex: 0, DestinationCandidateIndex: 0, Status: diff.StatusRenamed, Score: diff.GitScore(60000), ConsumeSource: true},
				{SourceCandidateIndex: 0, DestinationCandidateIndex: 1, Status: diff.StatusCopied, Score: diff.GitScore(60000), ConsumeSource: true},
			},
			wantErrField: "PairDecision.SourceCandidateIndex",
		},
		{
			name:        "consume non-deleted modified source",
			allowCopies: true,
			incModified: true,
			decisions: []diff.PairDecision{
				{SourceCandidateIndex: 1, DestinationCandidateIndex: 0, Status: diff.StatusRenamed, Score: diff.GitScore(60000), ConsumeSource: true},
			},
			wantErrField: "PairDecision.ConsumeSource",
		},
		{
			name: "negative score",
			decisions: []diff.PairDecision{
				{SourceCandidateIndex: 0, DestinationCandidateIndex: 0, Status: diff.StatusRenamed, Score: diff.GitScore(-1), ConsumeSource: true},
			},
			wantErrField: "PairDecision.Score",
		},
		{
			name: "score scheme mismatch",
			decisions: []diff.PairDecision{
				{
					SourceCandidateIndex:      0,
					DestinationCandidateIndex: 0,
					Status:                    diff.StatusRenamed,
					Score:                     diff.Score{Value: 10, Scheme: "other-scheme"},
					ConsumeSource:             true,
				},
			},
			wantErrField: "PairDecision.Score.Scheme",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pol := diff.NewCustomPolicy(diff.CustomPolicyConfig{
				AllowCopies:            tc.allowCopies,
				IncludeModifiedSources: tc.incModified,
				Pairer: diff.PairerFunc(func(ctx context.Context, req diff.PairRequest) (diff.PairAnswer, error) {
					return diff.PairAnswer{Pairs: tc.decisions}, nil
				}),
			})
			dopts := diff.DefaultDetectionOptions()
			dopts.Policy = pol
			_, err := diff.Detect(ctx, baseDiffs, dopts)
			if !errors.Is(err, diff.ErrInvalidComparisonOptions) {
				t.Fatalf("expected ErrInvalidComparisonOptions, got %v", err)
			}
			var optErr *diff.InvalidComparisonOptionsError
			if !errors.As(err, &optErr) || optErr.Option != tc.wantErrField {
				t.Fatalf("got Option=%q (%v), want %q", optErr.Option, err, tc.wantErrField)
			}
		})
	}
}

func TestDetectionBoundsAndErrorPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-rename-detect-content",
		"REQ-rename-detect-search-report",
		"REQ-rename-detect-bound-enforcement",
		"REQ-rename-detect-endings",
		"REQ-rename-detect-precedence",
		"REQ-rename-detect-evidence",
	)

	eOld, _ := makeBlobEntry("old.txt", object.ModeRegular, []byte("0123456789"))
	eNew, _ := makeBlobEntry("new.txt", object.ModeRegular, []byte("0123456789"))
	diffs := []diff.TreeDifference{
		{
			Path:   "old.txt",
			Old:    diff.Side{Present: true, Path: "old.txt", Mode: object.ModeRegular, ID: eOld.TargetID(), Entry: eOld},
			Status: diff.StatusDeleted,
		},
		{
			Path:   "new.txt",
			New:    diff.Side{Present: true, Path: "new.txt", Mode: object.ModeRegular, ID: eNew.TargetID(), Entry: eNew},
			Status: diff.StatusAdded,
		},
	}

	// 1. MaxScoringInvocations = 0 refuses the first scorer invocation with ErrDetectionLimitExceeded
	// and PartialEvidence (REQ-rename-detect-bound-enforcement).
	scoringPol := diff.NewCustomPolicy(diff.CustomPolicyConfig{
		Scorer: customFixedScorer{scheme: diff.SchemeGit60000, score: 50000},
		Pairer: diff.PairerFunc(func(ctx context.Context, req diff.PairRequest) (diff.PairAnswer, error) {
			_, err := req.Scorer.Score(ctx, diff.ScoreRequest{
				Source:      req.Sources[0].Side,
				Destination: req.Destinations[0].Side,
				Content:     req.Content,
			})
			return diff.PairAnswer{}, err
		}),
	})

	// 0. Plain zero-value DetectionBounds{} is unbounded and admits scoring + content reads.
	if _, err := diff.Detect(context.Background(), diffs, diff.DetectionOptions{
		Policy:  scoringPol,
		Content: diff.EntryContentSource(),
		Bounds:  diff.DetectionBounds{},
	}); err != nil {
		t.Fatalf("Detect with zero-value DetectionBounds{} failed: %v", err)
	}

	_, err := diff.Detect(context.Background(), diffs, diff.DetectionOptions{
		Policy:  scoringPol,
		Content: diff.EntryContentSource(),
		Bounds:  diff.DetectionBounds{MaxScoringInvocations: opt.Of[int64](0)},
	})
	if !errors.Is(err, diff.ErrDetectionLimitExceeded) {
		t.Fatalf("expected ErrDetectionLimitExceeded for MaxScoringInvocations=0, got %v", err)
	}
	var limErr *diff.DetectionLimitExceededError
	if !errors.As(err, &limErr) || limErr.LimitKind != diff.LimitScoringInvocations || limErr.Bound != 0 || limErr.Observed != 1 {
		t.Fatalf("unexpected DetectionLimitExceededError: %+v", limErr)
	}

	// 2. MaxContentBytes = 5 refuses reading a 10-byte blob before delivering bytes above the bound
	// (REQ-rename-detect-bound-enforcement).
	_, err = diff.Detect(context.Background(), diffs, diff.DetectionOptions{
		Policy:  scoringPol,
		Content: diff.EntryContentSource(),
		Bounds:  diff.DetectionBounds{MaxContentBytes: opt.Of[int64](5)},
	})
	if !errors.Is(err, diff.ErrDetectionLimitExceeded) {
		t.Fatalf("expected ErrDetectionLimitExceeded for MaxContentBytes=5, got %v", err)
	}
	if !errors.As(err, &limErr) || limErr.LimitKind != diff.LimitContentBytes || limErr.Bound != 5 || limErr.Observed != 10 {
		t.Fatalf("unexpected DetectionLimitExceededError: %+v", limErr)
	}

	// 2b. Missing Content capability fails with diff.ErrCapabilityUnavailable (REQ-rename-detect-content).
	_, err = diff.Detect(context.Background(), diffs, diff.DetectionOptions{
		Policy: scoringPol,
		Bounds: diff.DefaultDetectionBounds(),
	})
	if !errors.Is(err, diff.ErrCapabilityUnavailable) {
		t.Fatalf("expected ErrCapabilityUnavailable when Content is nil, got %v", err)
	}

	// 3. Error precedence: invalid options/bounds (< 0) beat unusable candidate paths, which beat
	// already-canceled context (REQ-rename-detect-precedence).
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	badPathDiffs := []diff.TreeDifference{
		{
			Path:   "../escape",
			Old:    diff.Side{Present: true, Path: "../escape", Mode: object.ModeRegular, ID: eOld.TargetID()},
			Status: diff.StatusDeleted,
		},
	}

	_, err = diff.Detect(canceledCtx, badPathDiffs, diff.DetectionOptions{
		Bounds: diff.DetectionBounds{MaxScoringInvocations: opt.Of[int64](-1)},
	})
	if !errors.Is(err, diff.ErrInvalidComparisonOptions) {
		t.Fatalf("precedence 1a (invalid MaxScoringInvocations < 0): got %v, want ErrInvalidComparisonOptions", err)
	}
	_, err = diff.Detect(canceledCtx, badPathDiffs, diff.DetectionOptions{
		Bounds: diff.DetectionBounds{MaxContentBytes: opt.Of[int64](-1)},
	})
	if !errors.Is(err, diff.ErrInvalidComparisonOptions) {
		t.Fatalf("precedence 1b (invalid MaxContentBytes < 0): got %v, want ErrInvalidComparisonOptions", err)
	}

	_, err = diff.Detect(canceledCtx, badPathDiffs, diff.DefaultDetectionOptions())
	if !errors.Is(err, diff.ErrOutsideRoot) {
		t.Fatalf("precedence 2 (unusable candidate path): got %v, want ErrOutsideRoot", err)
	}

	_, err = diff.Detect(canceledCtx, diffs, diff.DefaultDetectionOptions())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("precedence 3 (canceled context): got %v, want context.Canceled", err)
	}

	// Nil DetectionPolicyFunc behaves as unset ("none"), nil Content reports ErrCapabilityUnavailable when read,
	// and GitDetectionPolicy implements ActivityReporter accurately.
	var nilPolicy diff.DetectionPolicyFunc
	nilPolicyOpts := diff.DefaultDetectionOptions()
	nilPolicyOpts.Policy = nilPolicy
	repNilPolicy, err := diff.Detect(context.Background(), diffs, nilPolicyOpts)
	if err != nil || repNilPolicy.Evidence.PolicyName != "none" {
		t.Fatalf("Detect(nil DetectionPolicyFunc) = (%+v, %v), want PolicyName=\"none\"", repNilPolicy.Evidence, err)
	}
	needContentOpts := diff.DefaultDetectionOptions()
	needContentOpts.Policy = diff.DetectionPolicyFunc(func(ctx context.Context, req diff.PolicyRequest) (diff.DetectionReport, error) {
		_, rErr := req.Content.Read(ctx, diffs[0].Old)
		return diff.DetectionReport{}, rErr
	})
	if _, err := diff.Detect(context.Background(), diffs, needContentOpts); !errors.Is(err, diff.ErrCapabilityUnavailable) {
		t.Fatalf("Detect(nil Content) = %v, want ErrCapabilityUnavailable", err)
	}

	assertActive := func(gOpts diff.GitDetectionOptions, want bool) {
		t.Helper()
		ar, ok := diff.GitDetectionPolicy(gOpts).(diff.ActivityReporter)
		if !ok {
			t.Fatal("expected GitDetectionPolicy to implement ActivityReporter")
		}
		if got := ar.IsDetectionActive(); got != want {
			t.Fatalf("IsDetectionActive(%+v) = %v, want %v", gOpts, got, want)
		}
	}
	assertActive(diff.DefaultGitDetectionOptions(), false)
	renOpts := diff.DefaultGitDetectionOptions()
	renOpts.Mode = diff.DetectRenames
	assertActive(renOpts, true)
	harderOpts := diff.DefaultGitDetectionOptions()
	harderOpts.FindCopiesHarder = true
	assertActive(harderOpts, true)
}

func TestDetectionCoverageProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-rename-detect-facts",
		"REQ-rename-detect-destination",
		"REQ-rename-detect-source-reuse",
		"REQ-rename-detect-coverage",
		"REQ-rename-detect-stage-order",
		"REQ-rename-detect-completeness",
		"REQ-tree-compare-pair-consumption",
	)
	rapid.Check(t, func(rt *rapid.T) {
		nDel := rapid.IntRange(1, 5).Draw(rt, "nDel")
		nAdd := rapid.IntRange(1, 5).Draw(rt, "nAdd")
		var diffs []diff.TreeDifference
		for i := 0; i < nDel; i++ {
			p := rapid.StringMatching(`old[0-9]_[a-z]\.txt`).Draw(rt, "oldPath")
			id := computeObjectID(object.SHA1, object.KindBlob, []byte(p))
			diffs = append(diffs, diff.TreeDifference{
				Path:   p,
				Old:    diff.Side{Present: true, Path: p, Mode: object.ModeRegular, ID: id},
				Status: diff.StatusDeleted,
			})
		}
		for i := 0; i < nAdd; i++ {
			p := rapid.StringMatching(`new[0-9]_[a-z]\.txt`).Draw(rt, "newPath")
			id := computeObjectID(object.SHA1, object.KindBlob, []byte(p))
			diffs = append(diffs, diff.TreeDifference{
				Path:   p,
				New:    diff.Side{Present: true, Path: p, Mode: object.ModeRegular, ID: id},
				Status: diff.StatusAdded,
			})
		}

		// Pair the first deletion and first addition as a rename.
		pol := diff.NewCustomPolicy(diff.CustomPolicyConfig{
			Pairer: diff.PairerFunc(func(ctx context.Context, req diff.PairRequest) (diff.PairAnswer, error) {
				return diff.PairAnswer{
					Pairs: []diff.PairDecision{
						{
							SourceCandidateIndex:      0,
							DestinationCandidateIndex: 0,
							Status:                    diff.StatusRenamed,
							Score:                     diff.GitScore(50000),
							ConsumeSource:             true,
						},
					},
				}, nil
			}),
		})

		dopts := diff.DefaultDetectionOptions()
		dopts.Policy = pol
		rep, err := diff.Detect(context.Background(), diffs, dopts)
		if err != nil {
			rt.Fatalf("Detect failed: %v", err)
		}
		// One deletion was consumed and one addition became a rename, so len(rep.Differences) == len(diffs) - 1.
		if len(rep.Differences) != len(diffs)-1 {
			rt.Fatalf("len(Differences) = %d, want %d", len(rep.Differences), len(diffs)-1)
		}
	})
}

type nonOpenerContentSource struct {
	data []byte
}

func (s nonOpenerContentSource) Size(context.Context, diff.Side) (uint64, error) {
	return uint64(len(s.data)), nil
}

func (s nonOpenerContentSource) Read(context.Context, diff.Side) ([]byte, error) {
	return s.data, nil
}

type overDeliverOpenerSource struct {
	declared uint64
	stream   []byte
}

func (s overDeliverOpenerSource) Size(context.Context, diff.Side) (uint64, error) {
	return s.declared, nil
}

func (s overDeliverOpenerSource) Read(context.Context, diff.Side) ([]byte, error) {
	return s.stream, nil
}

func (s overDeliverOpenerSource) Open(context.Context, diff.Side) (io.ReadCloser, uint64, error) {
	return io.NopCloser(bytes.NewReader(s.stream)), s.declared, nil
}

func TestDetectSideOpenerEnforcesMaxContentBytesAndAccountsBytes(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-rename-detect-bound-enforcement")
	ctx := context.Background()

	eOld, _ := makeBlobEntry("old.txt", object.ModeRegular, []byte("0123456789"))
	eNew, _ := makeBlobEntry("new.txt", object.ModeRegular, []byte("0123456789"))
	diffs := []diff.TreeDifference{
		{
			Path:   "old.txt",
			Old:    diff.Side{Present: true, Path: "old.txt", Mode: object.ModeRegular, ID: eOld.TargetID(), Entry: eOld},
			Status: diff.StatusDeleted,
		},
		{
			Path:   "new.txt",
			New:    diff.Side{Present: true, Path: "new.txt", Mode: object.ModeRegular, ID: eNew.TargetID(), Entry: eNew},
			Status: diff.StatusAdded,
		},
	}

	streamingPol := diff.DetectionPolicyFunc(func(ctx context.Context, req diff.PolicyRequest) (diff.DetectionReport, error) {
		opener, ok := diff.UnwrapContentSourceAs[diff.SideOpener](req.Content)
		if !ok {
			return diff.DetectionReport{Differences: req.Differences}, nil
		}
		rc, _, err := opener.Open(ctx, req.Differences[0].Old)
		if err != nil {
			return diff.DetectionReport{}, err
		}
		_, rErr := io.ReadAll(rc)
		cErr := rc.Close()
		if jErr := errors.Join(rErr, cErr); jErr != nil {
			return diff.DetectionReport{}, jErr
		}
		return diff.DetectionReport{Differences: req.Differences}, nil
	})

	// 1. Reading past MaxContentBytes via NewCustomPolicy Pairer + SideOpener fails and stays sticky on subsequent Read.
	customPairerPol := diff.NewCustomPolicy(diff.CustomPolicyConfig{
		Pairer: diff.PairerFunc(func(ctx context.Context, req diff.PairRequest) (diff.PairAnswer, error) {
			opener, ok := diff.UnwrapContentSourceAs[diff.SideOpener](req.Content)
			if !ok {
				t.Fatal("expected SideOpener on NewCustomPolicy PairRequest.Content")
			}
			rc, _, err := opener.Open(ctx, req.Differences[0].Old)
			if err != nil {
				return diff.PairAnswer{}, err
			}
			defer func() { _ = rc.Close() }()
			var buf [8]byte
			_, rErr := rc.Read(buf[:])
			if rErr == nil {
				return diff.PairAnswer{}, nil
			}
			// Subsequent smaller Read after overflow must remain rejected (sticky).
			var one [1]byte
			if n2, rErr2 := rc.Read(one[:]); n2 != 0 || !errors.Is(rErr2, diff.ErrDetectionLimitExceeded) {
				t.Fatalf("subsequent Read after SideOpener overflow = (%d, %v), want (0, ErrDetectionLimitExceeded)", n2, rErr2)
			}
			return diff.PairAnswer{}, rErr
		}),
	})
	_, err := diff.Detect(ctx, diffs, diff.DetectionOptions{
		Policy:  customPairerPol,
		Content: diff.EntryContentSource(),
		Bounds:  diff.DetectionBounds{MaxContentBytes: opt.Of[int64](5)},
	})
	var limErr *diff.DetectionLimitExceededError
	if !errors.As(err, &limErr) || limErr.LimitKind != diff.LimitContentBytes || limErr.Bound != 5 || limErr.Observed != 6 {
		t.Fatalf("NewCustomPolicy Pairer SideOpener overflow = %v, want LimitContentBytes(bound=5, observed=6)", err)
	}

	// 1b. Bounded prefix peek (4 bytes of a 10-byte blob under MaxContentBytes=5) succeeds and records 4 bytes delivered.
	peekPol := diff.NewCustomPolicy(diff.CustomPolicyConfig{
		Pairer: diff.PairerFunc(func(ctx context.Context, req diff.PairRequest) (diff.PairAnswer, error) {
			opener, ok := diff.UnwrapContentSourceAs[diff.SideOpener](req.Content)
			if !ok {
				t.Fatal("expected SideOpener on PairRequest.Content")
			}
			rc, sz, err := opener.Open(ctx, req.Differences[0].Old)
			if err != nil {
				return diff.PairAnswer{}, err
			}
			if sz != 10 {
				t.Fatalf("declared size = %d, want 10", sz)
			}
			var prefix [4]byte
			if _, rErr := io.ReadFull(rc, prefix[:]); rErr != nil {
				_ = rc.Close()
				return diff.PairAnswer{}, rErr
			}
			if cErr := rc.Close(); cErr != nil {
				return diff.PairAnswer{}, cErr
			}
			return diff.PairAnswer{}, nil
		}),
	})
	peekRep, err := diff.Detect(ctx, diffs, diff.DetectionOptions{
		Policy:  peekPol,
		Content: diff.EntryContentSource(),
		Bounds:  diff.DetectionBounds{MaxContentBytes: opt.Of[int64](5)},
	})
	if err != nil || peekRep.Evidence.ContentBytesDelivered != 4 {
		t.Fatalf("SideOpener 4-byte prefix peek on 10-byte blob = (delivered=%d, err=%v), want (4, nil)", peekRep.Evidence.ContentBytesDelivered, err)
	}

	// 2. MaxContentBytes == 0 rejects even empty blobs via SideOpener.Open.
	eEmpty, _ := makeBlobEntry("empty.txt", object.ModeRegular, nil)
	emptyDiffs := []diff.TreeDifference{
		{
			Path:   "empty.txt",
			Old:    diff.Side{Present: true, Path: "empty.txt", Mode: object.ModeRegular, ID: eEmpty.TargetID(), Entry: eEmpty},
			Status: diff.StatusDeleted,
		},
	}
	_, err = diff.Detect(ctx, emptyDiffs, diff.DetectionOptions{
		Policy:  streamingPol,
		Content: diff.EntryContentSource(),
		Bounds:  diff.DetectionBounds{MaxContentBytes: opt.Of[int64](0)},
	})
	if !errors.As(err, &limErr) || limErr.LimitKind != diff.LimitContentBytes || limErr.Bound != 0 || limErr.Observed != 1 {
		t.Fatalf("SideOpener MaxContentBytes=0 on empty = %v, want LimitContentBytes(bound=0, observed=1)", err)
	}

	// 3. Stream delivering more bytes than declared/allowed fails mid-stream with LimitContentBytes.
	_, err = diff.Detect(ctx, diffs, diff.DetectionOptions{
		Policy:  streamingPol,
		Content: overDeliverOpenerSource{declared: 4, stream: []byte("01234567")},
		Bounds:  diff.DetectionBounds{MaxContentBytes: opt.Of[int64](5)},
	})
	if !errors.As(err, &limErr) || limErr.LimitKind != diff.LimitContentBytes || limErr.Bound != 5 {
		t.Fatalf("SideOpener mid-stream overflow = %v, want LimitContentBytes(bound=5)", err)
	}

	// 4. Allowed SideOpener read records ContentBytesDelivered, and non-SideOpener base does not synthesize SideOpener.
	rep, err := diff.Detect(ctx, diffs, diff.DetectionOptions{
		Policy:  streamingPol,
		Content: diff.EntryContentSource(),
		Bounds:  diff.DetectionBounds{MaxContentBytes: opt.Of[int64](10)},
	})
	if err != nil || rep.Evidence.ContentBytesDelivered != 10 {
		t.Fatalf("SideOpener within bound = (delivered=%d, err=%v), want (10, nil)", rep.Evidence.ContentBytesDelivered, err)
	}

	nonOpenerPol := diff.DetectionPolicyFunc(func(_ context.Context, req diff.PolicyRequest) (diff.DetectionReport, error) {
		if _, ok := diff.UnwrapContentSourceAs[diff.SideOpener](req.Content); ok {
			t.Fatal("UnwrapContentSourceAs[SideOpener] must be false when base ContentSource lacks SideOpener")
		}
		return diff.DetectionReport{Differences: req.Differences}, nil
	})
	if _, err := diff.Detect(ctx, diffs, diff.DetectionOptions{
		Policy:  nonOpenerPol,
		Content: nonOpenerContentSource{data: []byte("plain")},
		Bounds:  diff.DetectionBounds{MaxContentBytes: opt.Of[int64](10)},
	}); err != nil {
		t.Fatalf("non-opener Detect: %v", err)
	}
}
