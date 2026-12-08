package content_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestOrderRotateStatusFilterAndRunPipeline(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-order-stage",
		"REQ-tree-compare-order-values",
		"REQ-tree-compare-selection-order",
		"REQ-tree-compare-status",
		"REQ-tree-compare-status-filter",
		"REQ-tree-compare-status-filter-all",
		"REQ-tree-compare-rotation",
	)
	ctx := context.Background()

	id1 := computeObjectID(object.SHA1, object.KindBlob, []byte("1"))
	id2 := computeObjectID(object.SHA1, object.KindBlob, []byte("2"))

	diffs := []diff.TreeDifference{
		{
			Path:   "c.txt",
			Old:    diff.Side{Present: true, Path: "c.txt", Mode: object.ModeRegular, ID: id1},
			Status: diff.StatusDeleted,
		},
		{
			Path:   "docs/readme.md",
			New:    diff.Side{Present: true, Path: "docs/readme.md", Mode: object.ModeRegular, ID: id1},
			Status: diff.StatusAdded,
		},
		{
			Path:   "a.go",
			Old:    diff.Side{Present: true, Path: "a.go", Mode: object.ModeRegular, ID: id1},
			New:    diff.Side{Present: true, Path: "a.go", Mode: object.ModeRegular, ID: id2},
			Status: diff.StatusModified,
			Score:  diff.GitScore(42000), // matches 'B' in StatusFilter (REQ-tree-compare-status)
		},
		{
			Path:   "b.go",
			Old:    diff.Side{Present: true, Path: "b.go", Mode: object.ModeRegular, ID: id1},
			New:    diff.Side{Present: true, Path: "b.go", Mode: object.ModeRegular, ID: id2},
			Status: diff.StatusModified,
		},
	}

	// 1. OrderByOrderfile matches wildmatch without Pathname flag against path or ancestor prefix
	// (REQ-tree-compare-order-stage, REQ-tree-compare-order-values).
	orderfile := []byte("# comment\ndocs\n*.go\n")
	if _, err := content.OrderByOrderfile(diffs, orderfile, nil); !errors.Is(err, diff.ErrCapabilityUnavailable) {
		t.Fatalf("expected ErrCapabilityUnavailable for active orderfile without GlobCompiler, got %v", err)
	}
	if commentOnlyRanker, err := content.OrderfileRanker([]byte("# comment only\n\n"), nil); err != nil || commentOnlyRanker == nil {
		t.Fatalf("expected comment-only orderfile to succeed with nil GlobCompiler, got (%v, %v)", commentOnlyRanker, err)
	}
	ordered, err := content.OrderByOrderfile(diffs, orderfile, wildmatch.Compiler())
	if err != nil {
		t.Fatalf("OrderByOrderfile failed: %v", err)
	}
	wantOrder := []string{"docs/readme.md", "a.go", "b.go", "c.txt"}
	for i, want := range wantOrder {
		if ordered[i].Path != want {
			t.Fatalf("ordered[%d].Path = %q, want %q", i, ordered[i].Path, want)
		}
	}

	// Direct PatternRanker clones slice and ignores nil matchers.
	rawPatterns := []pattern.Matcher{
		nil,
		pattern.Func(func(p string) bool { return p == "docs" }),
		pattern.Func(func(p string) bool { return strings.HasSuffix(p, ".go") }),
	}
	patRanker := content.PatternRanker(rawPatterns)
	rawPatterns[1] = nil
	patOrdered := content.OrderByRanker(diffs, patRanker)
	for i, want := range wantOrder {
		if patOrdered[i].Path != want {
			t.Fatalf("patOrdered[%d].Path = %q, want %q", i, patOrdered[i].Path, want)
		}
	}

	// 2. Rotate: strict, non-strict, and skip (REQ-tree-compare-rotation).
	rotStrict, err := content.Rotate(ordered, content.RotateOptions{Path: "a.go", Strict: true})
	if err != nil {
		t.Fatalf("Rotate strict failed: %v", err)
	}
	if rotStrict[0].Path != "a.go" || rotStrict[len(rotStrict)-1].Path != "docs/readme.md" {
		t.Fatalf("unexpected strict rotation: %+v", rotStrict)
	}

	_, err = content.Rotate(ordered, content.RotateOptions{Path: "missing.txt", Strict: true})
	if !errors.Is(err, diff.ErrInvalidComparisonOptions) {
		t.Fatalf("expected ErrInvalidComparisonOptions on missing strict Rotate path, got %v", err)
	}
	_, err = content.Rotate(nil, content.RotateOptions{Path: "missing.txt", Strict: true})
	if !errors.Is(err, diff.ErrInvalidComparisonOptions) {
		t.Fatalf("expected ErrInvalidComparisonOptions on empty slice with strict Rotate path, got %v", err)
	}
	rotEmptyNonStrict, err := content.Rotate(nil, content.RotateOptions{Path: "missing.txt", Strict: false})
	if err != nil || len(rotEmptyNonStrict) != 0 {
		t.Fatalf("expected nil, nil on empty slice with non-strict Rotate, got (%+v, %v)", rotEmptyNonStrict, err)
	}

	rotSkip, err := content.Rotate(ordered, content.RotateOptions{Path: "b.go", Strict: true, Skip: true})
	if err != nil || len(rotSkip) != 2 || rotSkip[0].Path != "b.go" || rotSkip[1].Path != "c.txt" {
		t.Fatalf("unexpected skip rotation: (%+v, %v)", rotSkip, err)
	}

	// 3. ValidateStatusFilter & FilterByStatus, including StatusBroken ('B')
	// matching broken-scored modifications and AllOrNone
	// (REQ-tree-compare-status, REQ-tree-compare-status-filter, REQ-tree-compare-status-filter-all).
	fBroken := content.StatusFilter{Included: map[diff.Status]bool{diff.StatusBroken: true}}
	if err := content.ValidateStatusFilter(fBroken); err != nil {
		t.Fatalf("ValidateStatusFilter(B) failed: %v", err)
	}
	onlyB := content.FilterByStatus(diffs, fBroken)
	if len(onlyB) != 1 || onlyB[0].Path != "a.go" {
		t.Fatalf("expected only a.go to match filter B, got %+v", onlyB)
	}

	fModOnly := content.StatusFilter{Included: map[diff.Status]bool{diff.StatusModified: true}}
	if err := content.ValidateStatusFilter(fModOnly); err != nil {
		t.Fatalf("ValidateStatusFilter(M) failed: %v", err)
	}
	onlyM := content.FilterByStatus(diffs, fModOnly)
	if len(onlyM) != 1 || onlyM[0].Path != "b.go" {
		t.Fatalf("expected only b.go (unscored M) to match filter M, got %+v", onlyM)
	}

	fNoDel := content.StatusFilter{Excluded: map[diff.Status]bool{diff.StatusDeleted: true}}
	if err := content.ValidateStatusFilter(fNoDel); err != nil {
		t.Fatalf("ValidateStatusFilter(exclude D) failed: %v", err)
	}
	noDel := content.FilterByStatus(diffs, fNoDel)
	if len(noDel) != 3 {
		t.Fatalf("expected 3 non-deleted diffs, got %+v", noDel)
	}

	fIncExc := content.StatusFilter{
		Included: map[diff.Status]bool{diff.StatusAdded: true, diff.StatusModified: true},
		Excluded: map[diff.Status]bool{diff.StatusModified: true},
	}
	if got := content.FilterByStatus(diffs, fIncExc); len(got) != 1 || got[0].Path != "docs/readme.md" {
		t.Fatalf("expected only docs/readme.md for Included{A,M} Excluded{M}, got %+v", got)
	}

	fAllHit := content.StatusFilter{
		Included:  map[diff.Status]bool{diff.StatusAdded: true},
		AllOrNone: true,
	}
	if got := content.FilterByStatus(diffs, fAllHit); len(got) != len(diffs) {
		t.Fatalf("expected all %d diffs retained for A+AllOrNone, got %d", len(diffs), len(got))
	}
	fAllMiss := content.StatusFilter{
		Included:  map[diff.Status]bool{diff.StatusUnmerged: true},
		AllOrNone: true,
	}
	if got := content.FilterByStatus(diffs, fAllMiss); len(got) != 0 {
		t.Fatalf("expected 0 diffs for U+AllOrNone, got %+v", got)
	}

	for _, badFilter := range []content.StatusFilter{
		{Included: map[diff.Status]bool{diff.Status('Z'): true}},
		{Excluded: map[diff.Status]bool{diff.Status('a'): true}},
		{Included: map[diff.Status]bool{0: false}},
	} {
		err := content.ValidateStatusFilter(badFilter)
		if !errors.Is(err, diff.ErrInvalidComparisonOptions) {
			t.Fatalf("ValidateStatusFilter(%+v): expected ErrInvalidComparisonOptions, got %v", badFilter, err)
		}
		var optErr *diff.InvalidComparisonOptionsError
		if !errors.As(err, &optErr) || optErr.Option != "StatusFilter" {
			t.Fatalf("ValidateStatusFilter(%+v): expected InvalidComparisonOptionsError{Option: StatusFilter}, got %+v", badFilter, err)
		}
	}

	badPipeOpts := content.DefaultPipelineOptions()
	badPipeOpts.StatusFilter = content.StatusFilter{Included: map[diff.Status]bool{diff.Status('Z'): true}}
	if _, err := content.RunPipeline(ctx, diffs, badPipeOpts); !errors.Is(err, diff.ErrInvalidComparisonOptions) {
		t.Fatalf("expected RunPipeline to fail on invalid StatusFilter, got %v", err)
	}

	// 4. DefaultPipelineOptions populates standard Break, Detection, and Search defaults,
	// disabled GitDetectionPolicy(DefaultGitDetectionOptions()) does not trigger candidate-path
	// validation or populate Report.Evidence.PolicyName, and callers compose OrderfileRanker into Ranker.
	defOpts := content.DefaultPipelineOptions()
	if defOpts.Ranker != nil {
		t.Fatalf("expected DefaultPipelineOptions().Ranker == nil, got %v", defOpts.Ranker)
	}
	if defOpts.Break.Enabled ||
		defOpts.Break.BreakScore != diff.DefaultBreakScore ||
		defOpts.Break.MergeScore != diff.DefaultMergeScore {
		t.Fatalf("unexpected DefaultPipelineOptions().Break = %+v", defOpts.Break)
	}
	if defOpts.Detection.Bounds != diff.DefaultDetectionBounds() {
		t.Fatalf("unexpected DefaultPipelineOptions().Detection.Bounds = %+v, want %+v",
			defOpts.Detection.Bounds, diff.DefaultDetectionBounds())
	}
	if defOpts.Search.Kind != content.PickaxeNone ||
		defOpts.Search.Content.BinarySizeThreshold != diff.DefaultBinarySizeThreshold {
		t.Fatalf("unexpected DefaultPipelineOptions().Search = %+v", defOpts.Search)
	}

	disabledGitOpts := content.DefaultPipelineOptions()
	disabledGitOpts.Detection.Policy = diff.GitDetectionPolicy(diff.DefaultGitDetectionOptions())
	unusableDiff := []diff.TreeDifference{{
		Path: ".",
		New:  diff.Side{Present: true, Path: ".", Mode: object.ModeRegular, ID: id2},
	}}
	disabledRes, err := content.RunPipeline(ctx, unusableDiff, disabledGitOpts)
	if err != nil {
		t.Fatalf("RunPipeline with disabled GitDetectionPolicy failed on unusable candidate path: %v", err)
	}
	if disabledRes.Report.Evidence.PolicyName != "" {
		t.Fatalf("expected empty Report.Evidence.PolicyName when detection is inactive, got %q", disabledRes.Report.Evidence.PolicyName)
	}

	orderRanker, err := content.OrderfileRanker(orderfile, wildmatch.Compiler())
	if err != nil {
		t.Fatalf("OrderfileRanker: %v", err)
	}
	pipeOpts := content.DefaultPipelineOptions()
	pipeOpts.Ranker = orderRanker
	pipeOpts.Rotate = content.RotateOptions{Path: "a.go", Strict: true}
	pipeOpts.StatusFilter = content.StatusFilter{
		Included: map[diff.Status]bool{
			diff.StatusBroken:   true,
			diff.StatusModified: true,
		},
	}
	pipeRes, err := content.RunPipeline(ctx, diffs, pipeOpts)
	if err != nil {
		t.Fatalf("RunPipeline failed: %v", err)
	}
	if len(pipeRes.Diffs) != 2 || pipeRes.Diffs[0].Path != "a.go" || pipeRes.Diffs[1].Path != "b.go" {
		t.Fatalf("unexpected RunPipeline result: %+v", pipeRes.Diffs)
	}
}

func TestRapidRunPipelineEquivalence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-tree-compare-selection-order")

	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(1, 8).Draw(rt, "n")
		id1 := computeObjectID(object.SHA1, object.KindBlob, []byte("1"))
		id2 := computeObjectID(object.SHA1, object.KindBlob, []byte("2"))
		diffs := make([]diff.TreeDifference, n)
		for i := 0; i < n; i++ {
			ext := rapid.SampledFrom([]string{".go", ".md", ".txt"}).Draw(rt, "ext")
			p := rapid.StringMatching(`f[0-9]{1,2}`).Draw(rt, "base") + ext
			if rapid.Bool().Draw(rt, "isMod") {
				diffs[i] = diff.TreeDifference{
					Path: p,
					Old:  diff.Side{Present: true, Path: p, Mode: object.ModeRegular, ID: id1},
					New:  diff.Side{Present: true, Path: p, Mode: object.ModeRegular, ID: id2},
				}
			} else {
				diffs[i] = diff.TreeDifference{
					Path: p,
					New:  diff.Side{Present: true, Path: p, Mode: object.ModeRegular, ID: id2},
				}
			}
		}

		orderBytes := []byte("*.go\n*.md\n")
		rotTarget := rapid.StringMatching(`f[0-9]{1,2}\.go`).Draw(rt, "rotTarget")
		filter := content.StatusFilter{
			Included: map[diff.Status]bool{diff.StatusModified: true},
		}

		ranker, err := content.OrderfileRanker(orderBytes, wildmatch.Compiler())
		if err != nil {
			rt.Fatalf("OrderfileRanker: %v", err)
		}
		opts := content.DefaultPipelineOptions()
		opts.Ranker = ranker
		opts.Rotate = content.RotateOptions{Path: rotTarget, Strict: false}
		opts.StatusFilter = filter

		got, err := content.RunPipeline(ctx, diffs, opts)
		if err != nil {
			rt.Fatalf("RunPipeline: %v", err)
		}

		step1, err := content.OrderByOrderfile(diffs, orderBytes, wildmatch.Compiler())
		if err != nil {
			rt.Fatalf("OrderByOrderfile: %v", err)
		}
		step2, err := content.Rotate(step1, opts.Rotate)
		if err != nil {
			rt.Fatalf("Rotate: %v", err)
		}
		step3 := content.ResolveStatus(step2)
		want := content.FilterByStatus(step3, filter)

		if len(got.Diffs) != len(want) {
			rt.Fatalf("len(got.Diffs) = %d, want %d", len(got.Diffs), len(want))
		}
		for i := range want {
			if got.Diffs[i].Path != want[i].Path || got.Diffs[i].Status != want[i].Status {
				rt.Fatalf("Diffs[%d] = %+v, want %+v", i, got.Diffs[i], want[i])
			}
		}
	})
}
