package text_test

import (
	"context"
	"errors"
	"testing"
	"unicode"

	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestRegionKindsAndDefaultRegionPolicyCombination(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-content-lines",
		"REQ-merge-content-algorithm",
		"REQ-merge-content-regions",
		"REQ-merge-content-append",
		"REQ-merge-content-copy-spelling",
	)

	for _, tc := range []struct {
		k    text.RegionKind
		want string
		ok   bool
	}{
		{text.RegionUnchanged, "unchanged", true},
		{text.RegionOurs, "ours", true},
		{text.RegionTheirs, "theirs", true},
		{text.RegionEqual, "equal", true},
		{text.RegionConflict, "conflict", true},
		{text.RegionKind(99), "RegionKind(99)", false},
	} {
		if tc.k.Valid() != tc.ok || tc.k.String() != tc.want {
			t.Fatalf("RegionKind(%v) = (%v, %q), want (%v, %q)", tc.k, tc.k.Valid(), tc.k.String(), tc.ok, tc.want)
		}
	}

	ctx := context.Background()

	// 1. Separated one-sided edits commute cleanly.
	opts := text.DefaultOptions()
	res, err := text.Merge(ctx, opts, text.Request{
		Base:   []byte("top\nmid\nbot\n"),
		Ours:   []byte("TOP_OURS\nmid\nbot\n"),
		Theirs: []byte("top\nmid\nBOT_THEIRS\n"),
		Path:   "sep.txt",
	})
	if err != nil {
		t.Fatalf("separated edits failed: %v", err)
	}
	if !res.Clean || string(res.Content) != "TOP_OURS\nmid\nBOT_THEIRS\n" {
		t.Fatalf("separated edits = (clean=%v, %q)", res.Clean, res.Content)
	}
	if len(res.Settlements) != 2 || res.Settlements[0].Kind != text.SettlementOurs || res.Settlements[1].Kind != text.SettlementTheirs {
		t.Fatalf("unexpected settlements: %+v", res.Settlements)
	}

	// 2. Adjacent/touching base edits (no unchanged separator line) conflict!
	resTouch, err := text.Merge(ctx, opts, text.Request{
		Base:   []byte("line1\nline2\n"),
		Ours:   []byte("OURS1\nline2\n"),
		Theirs: []byte("line1\nTHEIRS2\n"),
		Path:   "touch.txt",
	})
	if err != nil {
		t.Fatalf("touching edits failed: %v", err)
	}
	if resTouch.Clean || resTouch.ConflictCount != 1 {
		t.Fatalf("touching edits expected 1 conflict, got clean=%v count=%d content=%q",
			resTouch.Clean, resTouch.ConflictCount, resTouch.Content)
	}

	// 3. Equal edits under whitespace identity retain ours' spelling.
	wsOpts := text.DefaultOptions()
	wsOpts.Identity = lines.WhitespaceIdentity(lines.IgnoreSpaceChange)
	resEq, err := text.Merge(ctx, wsOpts, text.Request{
		Base:   []byte("keep  1\nchange\nsep\nkeep  2\n"),
		Ours:   []byte("keep   1\nSAME  VALUE\nsep\nkeep\t2\n"),
		Theirs: []byte("keep 1\nSAME\tVALUE\nsep\nother\n"),
		Path:   "ws.txt",
	})
	if err != nil {
		t.Fatalf("whitespace equal edit failed: %v", err)
	}
	if !resEq.Clean {
		t.Fatalf("expected clean whitespace merge, got %q", resEq.Content)
	}
	// Unchanged lines and equal edit line 1 keep ours' bytes; line 3 takes theirs' one-sided edit.
	if string(resEq.Content) != "keep   1\nSAME  VALUE\nsep\nother\n" {
		t.Fatalf("copy-spelling mismatch: got %q", resEq.Content)
	}

	// 4. All-empty inputs return empty clean result.
	resEmpty, err := text.Merge(ctx, opts, text.Request{Path: "empty.txt"})
	if err != nil || !resEmpty.Clean || len(resEmpty.Content) != 0 {
		t.Fatalf("empty merge = (%+v, %v)", resEmpty, err)
	}

	// 5. Connected chain of touching base edits across both sides coalesces into
	// one conflict component without overlapping a separated trailing edit.
	resChain, err := text.Merge(ctx, text.Options{
		Algorithm:      lines.Myers(),
		Identity:       lines.ExactIdentity(),
		Profile:        text.ProfileTree,
		Style:          text.StyleDiff3,
		MarkerSize:     text.DefaultMarkerSize,
		Classification: text.ClassifyAuto,
		Favor:          text.FavorNone,
	}, text.Request{
		Base:   []byte("b0\nb1\nb2\nb3\nsep\nb5\n"),
		Ours:   []byte("O0\nb1\nO2\nb3\nsep\nO5\n"),
		Theirs: []byte("b0\nT1\nb2\nT3\nsep\nb5\n"),
		Path:   "chain.txt",
	})
	if err != nil {
		t.Fatalf("chain merge failed: %v", err)
	}
	if resChain.Clean || resChain.ConflictCount != 1 {
		t.Fatalf("chain merge expected 1 coalesced conflict, got clean=%v count=%d\n%s",
			resChain.Clean, resChain.ConflictCount, resChain.Content)
	}
	if got := resChain.Conflicts[0]; got.Base != (lines.Range{Start: 0, Count: 4}) ||
		got.Ours != (lines.Range{Start: 0, Count: 4}) ||
		got.Theirs != (lines.Range{Start: 0, Count: 4}) {
		t.Fatalf("chain conflict ranges = %+v, want [0,+4) on all three sides", got)
	}
	if len(resChain.Settlements) != 1 || resChain.Settlements[0].Kind != text.SettlementOurs ||
		resChain.Settlements[0].Base != (lines.Range{Start: 5, Count: 1}) {
		t.Fatalf("chain trailing one-sided edit not preserved cleanly: %+v", resChain.Settlements)
	}

	// 6. Pure insertion touching an opposite-side edit chains cleanly into a
	// single connected component with exact bounds.
	resInsChain, err := text.Merge(ctx, text.Options{
		Algorithm:      lines.Myers(),
		Identity:       lines.ExactIdentity(),
		Profile:        text.ProfileTree,
		Style:          text.StyleDiff3,
		MarkerSize:     text.DefaultMarkerSize,
		Classification: text.ClassifyAuto,
		Favor:          text.FavorNone,
	}, text.Request{
		Base:   []byte("keep0\nmid1\nmid2\nkeep3\n"),
		Ours:   []byte("keep0\nINS\nmid1\nOURS2\nkeep3\n"),
		Theirs: []byte("keep0\nTHEIRS1\nmid2\nkeep3\n"),
		Path:   "ins_chain.txt",
	})
	if err != nil {
		t.Fatalf("insertion chain merge failed: %v", err)
	}
	if resInsChain.ConflictCount != 1 {
		t.Fatalf("insertion chain expected 1 conflict, got %d\n%s", resInsChain.ConflictCount, resInsChain.Content)
	}
	if got := resInsChain.Conflicts[0]; got.Base != (lines.Range{Start: 1, Count: 2}) ||
		got.Ours != (lines.Range{Start: 1, Count: 3}) ||
		got.Theirs != (lines.Range{Start: 1, Count: 2}) {
		t.Fatalf("insertion chain conflict ranges = %+v, want base=[1,+2) ours=[1,+3) theirs=[1,+2)", got)
	}

	// 7. An independent equal edit between two conflicts stays settled as
	// RegionEqual rather than being swallowed into a conflict.
	resEqMid, err := text.Merge(ctx, opts, text.Request{
		Base:   []byte("c1\n \neq\n \nc2\n"),
		Ours:   []byte("O1\n \nSAME\n \nO2\n"),
		Theirs: []byte("T1\n \nSAME\n \nT2\n"),
		Path:   "eq_mid.txt",
	})
	if err != nil {
		t.Fatalf("equal-between-conflicts merge failed: %v", err)
	}
	if resEqMid.ConflictCount != 2 || len(resEqMid.Settlements) != 1 || resEqMid.Settlements[0].Kind != text.SettlementEqual {
		t.Fatalf("expected 2 conflicts and 1 SettlementEqual, got conflicts=%d settlements=%+v\n%s",
			resEqMid.ConflictCount, resEqMid.Settlements, resEqMid.Content)
	}

	// 8. Theirs-before-ours separated edits (`t.Old.End() < o.Old.Start`) commute cleanly.
	resTheirsFirst, err := text.Merge(ctx, opts, text.Request{
		Base:   []byte("top\nmid\nbot\n"),
		Ours:   []byte("top\nmid\nBOT_OURS\n"),
		Theirs: []byte("TOP_THEIRS\nmid\nbot\n"),
		Path:   "theirs_first.txt",
	})
	if err != nil || !resTheirsFirst.Clean || string(resTheirsFirst.Content) != "TOP_THEIRS\nmid\nBOT_OURS\n" {
		t.Fatalf("theirs-first merge = (clean=%v, %q, err=%v)", resTheirsFirst.Clean, resTheirsFirst.Content, err)
	}

	// 9. Overlapping edit where theirs starts earlier than ours (`oLead > 0`)
	// extends ours backwards across the leading base lines cleanly.
	resOLead, err := text.Merge(ctx, text.Options{
		Algorithm:      lines.Myers(),
		Identity:       lines.ExactIdentity(),
		Profile:        text.ProfileTree,
		Style:          text.StyleDiff3,
		MarkerSize:     text.DefaultMarkerSize,
		Classification: text.ClassifyAuto,
		Favor:          text.FavorNone,
	}, text.Request{
		Base:   []byte("b0\nb1\nb2\nb3\n"),
		Ours:   []byte("b0\nO1\nO2\nb3\n"),
		Theirs: []byte("T0\nT1\nb2\nb3\n"),
		Path:   "olead.txt",
	})
	if err != nil {
		t.Fatalf("oLead merge failed: %v", err)
	}
	if resOLead.ConflictCount != 1 {
		t.Fatalf("oLead ConflictCount = %d, want 1", resOLead.ConflictCount)
	}
	if got := resOLead.Conflicts[0]; got.Base != (lines.Range{Start: 0, Count: 3}) ||
		got.Ours != (lines.Range{Start: 0, Count: 3}) ||
		got.Theirs != (lines.Range{Start: 0, Count: 3}) {
		t.Fatalf("oLead conflict ranges = %+v, want [0,+3) on all sides", got)
	}

	// 10. Matching and conflicting pure insertions (`Old.Count == 0`) at the same base offset.
	resInsEq, err := text.Merge(ctx, opts, text.Request{
		Base:   []byte("a\nb\n"),
		Ours:   []byte("a\nSAME_INS\nb\n"),
		Theirs: []byte("a\nSAME_INS\nb\n"),
		Path:   "ins_eq.txt",
	})
	if err != nil || !resInsEq.Clean || string(resInsEq.Content) != "a\nSAME_INS\nb\n" {
		t.Fatalf("matching pure insertions = (clean=%v, %q, err=%v)", resInsEq.Clean, resInsEq.Content, err)
	}
	resInsConf, err := text.Merge(ctx, opts, text.Request{
		Base:   []byte("a\nb\n"),
		Ours:   []byte("a\nOURS_INS\nb\n"),
		Theirs: []byte("a\nTHEIRS_INS\nb\n"),
		Path:   "ins_conf.txt",
	})
	if err != nil || resInsConf.Clean || resInsConf.ConflictCount != 1 ||
		resInsConf.Conflicts[0].Base != (lines.Range{Start: 1, Count: 0}) {
		t.Fatalf("conflicting pure insertions = (clean=%v, count=%d, conflicts=%+v, err=%v)",
			resInsConf.Clean, resInsConf.ConflictCount, resInsConf.Conflicts, err)
	}

	// 11. Matching and adjacent pure deletions (`New.Count == 0`).
	resDelEq, err := text.Merge(ctx, opts, text.Request{
		Base:   []byte("a\ndrop\nb\n"),
		Ours:   []byte("a\nb\n"),
		Theirs: []byte("a\nb\n"),
		Path:   "del_eq.txt",
	})
	if err != nil || !resDelEq.Clean || string(resDelEq.Content) != "a\nb\n" {
		t.Fatalf("matching pure deletions = (clean=%v, %q, err=%v)", resDelEq.Clean, resDelEq.Content, err)
	}
	resDelTouch, err := text.Merge(ctx, opts, text.Request{
		Base:   []byte("a\ndrop1\ndrop2\nb\n"),
		Ours:   []byte("a\ndrop2\nb\n"),
		Theirs: []byte("a\ndrop1\nb\n"),
		Path:   "del_touch.txt",
	})
	if err != nil || resDelTouch.Clean || resDelTouch.ConflictCount != 1 ||
		resDelTouch.Conflicts[0].Base != (lines.Range{Start: 1, Count: 2}) {
		t.Fatalf("touching pure deletions = (clean=%v, count=%d, conflicts=%+v, err=%v)",
			resDelTouch.Clean, resDelTouch.ConflictCount, resDelTouch.Conflicts, err)
	}
}

func TestValidateRegionsAndAlgorithmValidation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-content-profile-scope",
		"REQ-merge-content-algorithm-validation",
		"REQ-merge-content-error-data",
	)

	ctx := context.Background()

	var nilPol text.RegionPolicyFunc
	if _, err := nilPol.CombineRegions(ctx, text.RegionRequest{Path: "a.txt"}); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("nil RegionPolicyFunc err = %v, want ErrInvalidMergeOptions", err)
	}

	badRegionCases := []struct {
		name     string
		regions  []text.Region
		wantRule string
	}{
		{
			name: "unknown_kind",
			regions: []text.Region{{
				Kind: text.RegionKind(77),
				Ours: lines.Range{Start: 0, Count: 2},
			}},
			wantRule: "kind",
		},
		{
			name: "base_out_of_bounds",
			regions: []text.Region{{
				Kind: text.RegionOurs,
				Base: lines.Range{Start: 1, Count: 3},
				Ours: lines.Range{Start: 0, Count: 2},
			}},
			wantRule: "bounds",
		},
		{
			name: "ours_gap",
			regions: []text.Region{{
				Kind: text.RegionOurs,
				Ours: lines.Range{Start: 1, Count: 1},
			}},
			wantRule: "coverage",
		},
		{
			name: "ours_overlap",
			regions: []text.Region{
				{Kind: text.RegionUnchanged, Ours: lines.Range{Start: 0, Count: 2}, Theirs: lines.Range{Start: 0, Count: 1}},
				{Kind: text.RegionOurs, Ours: lines.Range{Start: 1, Count: 1}, Theirs: lines.Range{Start: 1, Count: 1}},
			},
			wantRule: "order",
		},
		{
			name: "theirs_backwards",
			regions: []text.Region{
				{Kind: text.RegionOurs, Ours: lines.Range{Start: 0, Count: 1}, Theirs: lines.Range{Start: 1, Count: 1}},
				{Kind: text.RegionTheirs, Ours: lines.Range{Start: 1, Count: 1}, Theirs: lines.Range{Start: 0, Count: 1}},
			},
			wantRule: "order",
		},
		{
			name: "ours_uncovered_suffix",
			regions: []text.Region{{
				Kind: text.RegionUnchanged,
				Ours: lines.Range{Start: 0, Count: 1},
			}},
			wantRule: "coverage",
		},
	}

	for _, tc := range badRegionCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := text.ValidateRegions(2, 2, 2, tc.regions, "p.txt")
			if !errors.Is(err, text.ErrInvalidSeamAnswer) {
				t.Fatalf("ValidateRegions err = %v, want ErrInvalidSeamAnswer", err)
			}
			var seamErr *text.InvalidSeamAnswerError
			if !errors.As(err, &seamErr) || seamErr.Role != text.SeamRegionPolicy || seamErr.Rule != tc.wantRule || seamErr.Answer == "" || seamErr.Seam == "" {
				t.Fatalf("InvalidSeamAnswerError = %+v, want role=%v rule=%q non-empty Answer/Seam", seamErr, text.SeamRegionPolicy, tc.wantRule)
			}
		})
	}

	// Direct DefaultRegionPolicy validation on nil Algorithm, invalid Style/Profile, and out-of-bounds changes.
	pol := text.DefaultRegionPolicy()
	if _, err := pol.CombineRegions(ctx, text.RegionRequest{Profile: text.Profile(99)}); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("invalid Profile err = %v, want ErrInvalidMergeOptions", err)
	}
	if _, err := pol.CombineRegions(ctx, text.RegionRequest{Style: text.ConflictStyle(99)}); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("invalid Style err = %v, want ErrInvalidMergeOptions", err)
	}
	if _, err := pol.CombineRegions(ctx, text.RegionRequest{Style: text.StyleMerge, Algorithm: nil}); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("nil Algorithm on StyleMerge err = %v, want ErrInvalidMergeOptions", err)
	}
	if _, err := pol.CombineRegions(ctx, text.RegionRequest{
		Style:       text.StyleDiff3,
		BaseLines:   rawLines("a\n"),
		OursLines:   rawLines("b\n"),
		TheirsLines: rawLines("c\n"),
		OursChanges: []lines.RangePair{{Old: lines.Range{Start: 0, Count: 5}, New: lines.Range{Start: 0, Count: 1}}},
	}); !errors.Is(err, lines.ErrInvalidAlgorithmAnswer) {
		t.Fatalf("out-of-bounds OursChanges err = %v, want ErrInvalidAlgorithmAnswer", err)
	}

	// Custom algorithm returning invalid partition -> lines.ErrInvalidAlgorithmAnswer.
	badPartOpts := text.DefaultOptions()
	badPartOpts.Algorithm = lines.AlgorithmFunc(func(_ context.Context, _, _ []lines.Line) ([]lines.RangePair, error) {
		return []lines.RangePair{{
			Old:     lines.Range{Start: 0, Count: 99},
			New:     lines.Range{Start: 0, Count: 99},
			Matched: true,
		}}, nil
	})
	_, err := text.Analyze(ctx, badPartOpts, text.Request{
		Base:   []byte("a\n"),
		Ours:   []byte("b\n"),
		Theirs: []byte("c\n"),
		Path:   "bad_alg.txt",
	})
	if !errors.Is(err, lines.ErrInvalidAlgorithmAnswer) {
		t.Fatalf("expected ErrInvalidAlgorithmAnswer, got %v", err)
	}

	// Custom algorithm returning runtime error -> lines.ErrLineAlgorithmFailed.
	failAlgOpts := text.DefaultOptions()
	algBoom := errors.New("alg boom")
	failAlgOpts.Algorithm = lines.AlgorithmFunc(func(_ context.Context, _, _ []lines.Line) ([]lines.RangePair, error) {
		return nil, algBoom
	})
	_, err = text.Analyze(ctx, failAlgOpts, text.Request{
		Base:   []byte("a\n"),
		Ours:   []byte("b\n"),
		Theirs: []byte("c\n"),
		Path:   "fail_alg.txt",
	})
	if !errors.Is(err, lines.ErrLineAlgorithmFailed) || !errors.Is(err, algBoom) {
		t.Fatalf("expected ErrLineAlgorithmFailed wrapping algBoom, got %v", err)
	}

	// Uncompacted valid partitions with adjacent Matched=false RangePairs MUST
	// coalesce cleanly in DefaultRegionPolicy().CombineRegions without panic or
	// out-of-bounds Region ranges across all three conflict styles.
	uncompBase := rawLines("a\n", "b\n")
	uncompOurs := rawLines("a\n")
	uncompTheirs := rawLines("x\n")
	uncompOursChanges := []lines.RangePair{
		{Matched: true, Old: lines.Range{Start: 0, Count: 1}, New: lines.Range{Start: 0, Count: 1}},
		{Matched: false, Old: lines.Range{Start: 1, Count: 1}, New: lines.Range{Start: 1, Count: 0}},
	}
	uncompTheirsChanges := []lines.RangePair{
		{Matched: false, Old: lines.Range{Start: 0, Count: 1}, New: lines.Range{Start: 0, Count: 1}},
		{Matched: false, Old: lines.Range{Start: 1, Count: 1}, New: lines.Range{Start: 1, Count: 0}},
	}
	for _, st := range []text.ConflictStyle{text.StyleMerge, text.StyleDiff3, text.StyleZDiff3} {
		regs, cErr := text.DefaultRegionPolicy().CombineRegions(ctx, text.RegionRequest{
			Path:          "uncompacted.txt",
			BaseLines:     uncompBase,
			OursLines:     uncompOurs,
			TheirsLines:   uncompTheirs,
			OursChanges:   uncompOursChanges,
			TheirsChanges: uncompTheirsChanges,
			Algorithm:     lines.Myers(),
			Profile:       text.ProfileStandalone,
			Style:         st,
		})
		if cErr != nil {
			t.Fatalf("CombineRegions(style=%v) uncompacted failed: %v", st, cErr)
		}
		if vErr := text.ValidateRegions(len(uncompBase), len(uncompOurs), len(uncompTheirs), regs, "uncompacted.txt"); vErr != nil {
			t.Fatalf("CombineRegions(style=%v) produced out-of-bounds cover: %v (%+v)", st, vErr, regs)
		}
	}
}

func TestDefaultRegionPolicyCoverRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-content-regions",
		"REQ-merge-content-append",
		"REQ-merge-content-refinement",
		"REQ-merge-content-profile",
		"REQ-merge-content-diff3-regions",
	)

	ctx := context.Background()
	algs := []lines.Algorithm{lines.Myers(), lines.Minimal(), lines.Patience(), lines.Histogram()}
	styles := []text.ConflictStyle{text.StyleMerge, text.StyleDiff3, text.StyleZDiff3}
	profiles := []text.Profile{text.ProfileStandalone, text.ProfileTree}
	wsFlags := []lines.WhitespaceFlags{lines.WhitespaceNone, lines.IgnoreSpaceChange, lines.IgnoreAllSpace, lines.IgnoreCRAtEOL}

	rapid.Check(t, func(rt *rapid.T) {
		sample := genThreeWaySample().Draw(rt, "sample")
		opts := text.DefaultOptions()
		opts.Algorithm = rapid.SampledFrom(algs).Draw(rt, "alg")
		opts.Style = rapid.SampledFrom(styles).Draw(rt, "style")
		opts.Profile = rapid.SampledFrom(profiles).Draw(rt, "profile")
		opts.IndentHeuristic = rapid.Bool().Draw(rt, "indent")
		opts.Identity = lines.WhitespaceIdentity(rapid.SampledFrom(wsFlags).Draw(rt, "ws"))
		if rapid.Bool().Draw(rt, "explicit_policy") {
			opts.RegionPolicy = text.DefaultRegionPolicy()
		}

		analysis, err := text.Analyze(ctx, opts, text.Request{
			Base:   sample.Base,
			Ours:   sample.Ours,
			Theirs: sample.Theirs,
			Path:   "prop.txt",
		})
		if err != nil {
			rt.Fatalf("Analyze failed: %v", err)
		}
		regs := make([]text.Region, len(analysis.Regions))
		for i, ar := range analysis.Regions {
			regs[i] = ar.Region
		}
		if err := text.ValidateRegions(len(analysis.BaseLines), len(analysis.OursLines), len(analysis.TheirsLines), regs, "prop.txt"); err != nil {
			rt.Fatalf("DefaultRegionPolicy produced invalid cover: %v\nregions=%+v", err, regs)
		}

		// Universal region post-conditions across all styles and profiles.
		for i, r := range regs {
			switch r.Kind {
			case text.RegionUnchanged, text.RegionEqual:
				if r.Ours.Count != r.Theirs.Count {
					rt.Fatalf("region[%d] (%v) unequal counts ours=%d theirs=%d", i, r.Kind, r.Ours.Count, r.Theirs.Count)
				}
				for k := range r.Ours.Count {
					oRaw := analysis.OursLines[r.Ours.Start+k].Raw
					tRaw := analysis.TheirsLines[r.Theirs.Start+k].Raw
					if !opts.Identity.Equal(oRaw, tRaw) {
						rt.Fatalf("region[%d] (%v) line %d differs under identity: %q vs %q", i, r.Kind, k, oRaw, tRaw)
					}
				}
			case text.RegionConflict:
				if opts.Style == text.StyleZDiff3 && r.Ours.Count > 0 && r.Theirs.Count > 0 {
					if opts.Identity.Equal(analysis.OursLines[r.Ours.Start].Raw, analysis.TheirsLines[r.Theirs.Start].Raw) {
						rt.Fatalf("StyleZDiff3 region[%d] left untrimmed common prefix line", i)
					}
					if opts.Identity.Equal(analysis.OursLines[r.Ours.End()-1].Raw, analysis.TheirsLines[r.Theirs.End()-1].Raw) {
						rt.Fatalf("StyleZDiff3 region[%d] left untrimmed common suffix line", i)
					}
				}
			}
		}

		if opts.Style == text.StyleMerge {
			for i := 0; i < len(regs); i++ {
				if regs[i].Kind != text.RegionConflict {
					continue
				}
				// Adjacent conflicts with no intervening region must have coalesced.
				if i+1 < len(regs) && regs[i+1].Kind == text.RegionConflict {
					rt.Fatalf("StyleMerge left directly adjacent conflicts at %d and %d", i, i+1)
				}
				// Two conflicts separated solely by a trivial RegionUnchanged gap must have coalesced.
				if i+2 < len(regs) && regs[i+1].Kind == text.RegionUnchanged && regs[i+2].Kind == text.RegionConflict {
					gap := analysis.OursLines[regs[i+1].Ours.Start:regs[i+1].Ours.End()]
					if isSpecTrivialGap(gap, opts.Profile) {
						rt.Fatalf("StyleMerge (%v) failed to coalesce conflicts %d and %d across trivial gap %+v",
							opts.Profile, i, i+2, gap)
					}
				}
			}
		}
	})
}

func isSpecTrivialGap(gap []lines.Line, prof text.Profile) bool {
	for _, l := range gap {
		for _, r := range l.Raw {
			if prof == text.ProfileStandalone {
				if unicode.IsLetter(r) || unicode.IsDigit(r) {
					return false
				}
			} else if !unicode.IsSpace(r) {
				return false
			}
		}
	}
	return true
}
