package lines_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestCompactChangesAndIndentHeuristic(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-line-diff-compact", "REQ-line-diff-options")
	ctx := context.Background()

	assertPanics(t, func() {
		_, _ = lines.CompactChanges(nil, nil, nil, nil, true, nil)
	})

	// Classic slider case where indent heuristic prefers splitting before the
	// outer block rather than inside the closing brace + blank line.
	oldSrc := []byte("def f():\n    if a:\n        do_a()\n\n    return 0\n")
	newSrc := []byte("def f():\n    if a:\n        do_a()\n\n    if b:\n        do_b()\n\n    return 0\n")
	oldL, newL := lines.SplitAndClassifyLines(oldSrc, newSrc, lines.ExactIdentity())

	rawPairs, err := lines.Myers().Diff(ctx, oldL, newL)
	if err != nil {
		t.Fatalf("Myers failed: %v", err)
	}

	compactedHeur, err := lines.CompactChanges(ctx, oldL, newL, rawPairs, true, nil)
	if err != nil {
		t.Fatalf("CompactChanges(indentHeuristic=true) failed: %v", err)
	}
	if err := lines.ValidatePartition(oldL, newL, compactedHeur); err != nil {
		t.Fatalf("invalid partition: %v", err)
	}

	compactedNoHeur, err := lines.CompactChanges(ctx, oldL, newL, rawPairs, false, nil)
	if err != nil {
		t.Fatalf("CompactChanges(indentHeuristic=false) failed: %v", err)
	}
	if err := lines.ValidatePartition(oldL, newL, compactedNoHeur); err != nil {
		t.Fatalf("invalid partition: %v", err)
	}

	// With indent heuristic ON, the 3-line insertion starts at line 4 ("    if b:\n")
	// rather than sliding down across "\n    if b:\n" to end at "    return 0\n".
	var heurChanged lines.RangePair
	for _, p := range compactedHeur {
		if !p.Matched {
			heurChanged = p
		}
	}
	if heurChanged.New.Start != 4 || heurChanged.New.Count != 3 {
		t.Fatalf("expected indent heuristic to place insertion at new[4..7), got %+v", heurChanged)
	}

	// Brace-delimited block slider: indent heuristic keeps the inserted `if b { ... }`
	// block intact rather than splitting across the previous closing brace.
	oldBrace := []byte("func f() {\n    if a {\n        step1()\n    }\n\n    return\n}\n")
	newBrace := []byte("func f() {\n    if a {\n        step1()\n    }\n\n    if b {\n        step2()\n    }\n\n    return\n}\n")
	oldBL, newBL := lines.SplitAndClassifyLines(oldBrace, newBrace, lines.ExactIdentity())
	rawBrace, err := lines.Myers().Diff(ctx, oldBL, newBL)
	if err != nil {
		t.Fatal(err)
	}
	compBrace, err := lines.CompactChanges(ctx, oldBL, newBL, rawBrace, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := lines.ValidatePartition(oldBL, newBL, compBrace); err != nil {
		t.Fatal(err)
	}
	var braceIns lines.RangePair
	for _, p := range compBrace {
		if !p.Matched {
			braceIns = p
		}
	}
	if braceIns.New.Start != 5 || braceIns.New.Count != 4 {
		t.Fatalf("expected brace slider insertion at new[5..9), got %+v", braceIns)
	}

	// MergedGroupRediffer error propagation and invalid-partition refusal.
	// Partition: delete old[0] ("k"), match old[1]==new[0] ("k"), insert new[1] ("z").
	// Sliding old[0] down to old[1] merges the deletion with the insertion of new[1].
	rediffOld, rediffNew := lines.SplitAndClassifyLines([]byte("k\nk\n"), []byte("k\nz\n"), lines.ExactIdentity())
	initPairs := []lines.RangePair{
		{Matched: false, Old: lines.Range{Start: 0, Count: 1}, New: lines.Range{Start: 0, Count: 0}},
		{Matched: true, Old: lines.Range{Start: 1, Count: 1}, New: lines.Range{Start: 0, Count: 1}},
		{Matched: false, Old: lines.Range{Start: 2, Count: 0}, New: lines.Range{Start: 1, Count: 1}},
	}
	boom := errors.New("rediff boom")
	if _, err := lines.CompactChanges(ctx, rediffOld, rediffNew, initPairs, true, redifferFunc(func(ctx context.Context, o, n []lines.Line) ([]lines.RangePair, error) {
		return nil, boom
	})); !errors.Is(err, lines.ErrLineAlgorithmFailed) || !errors.Is(err, boom) {
		t.Fatalf("expected ErrLineAlgorithmFailed wrapping boom, got %v", err)
	}
	if _, err := lines.CompactChanges(ctx, rediffOld, rediffNew, initPairs, true, redifferFunc(func(ctx context.Context, o, n []lines.Line) ([]lines.RangePair, error) {
		return nil, nil
	})); !errors.Is(err, lines.ErrInvalidAlgorithmAnswer) {
		t.Fatalf("expected ErrInvalidAlgorithmAnswer from invalid rediffer, got %v", err)
	}

	// Pass 2 (new-side) compaction must still pass (subOld, subNew) in canonical
	// (old, new) order to MergedGroupRediffer, and returning newly matched lines
	// followed by a subsequent changed group must preserve valid partition and gaps.
	p2Old, p2New := lines.SplitAndClassifyLines(
		[]byte("k\nold_only\nsep\np\np\n"),
		[]byte("k\nk\nsep\np\nnew_tail\n"),
		lines.ExactIdentity(),
	)
	// Initial partition:
	//   insert new[0] ("k"), match old[0]==new[1] ("k"), delete old[1] ("old_only"),
	//   match old[2]==new[2] ("sep"), delete old[3] ("p"), match old[4]==new[3] ("p"),
	//   insert new[4] ("new_tail").
	// Pass 1 merges old[3] ("p") with new[4] ("new_tail").
	// Pass 2 slides new[0] ("k") down onto old[1] ("old_only") and invokes rediffer with (old=["old_only"], new=["k"]).
	p2Pairs := []lines.RangePair{
		{Matched: false, Old: lines.Range{Start: 0, Count: 0}, New: lines.Range{Start: 0, Count: 1}},
		{Matched: true, Old: lines.Range{Start: 0, Count: 1}, New: lines.Range{Start: 1, Count: 1}},
		{Matched: false, Old: lines.Range{Start: 1, Count: 1}, New: lines.Range{Start: 2, Count: 0}},
		{Matched: true, Old: lines.Range{Start: 2, Count: 1}, New: lines.Range{Start: 2, Count: 1}},
		{Matched: false, Old: lines.Range{Start: 3, Count: 1}, New: lines.Range{Start: 3, Count: 0}},
		{Matched: true, Old: lines.Range{Start: 4, Count: 1}, New: lines.Range{Start: 3, Count: 1}},
		{Matched: false, Old: lines.Range{Start: 5, Count: 0}, New: lines.Range{Start: 4, Count: 1}},
	}
	sawPass2 := false
	compP2, err := lines.CompactChanges(ctx, p2Old, p2New, p2Pairs, true, redifferFunc(func(ctx context.Context, o, n []lines.Line) ([]lines.RangePair, error) {
		if len(o) == 1 && o[0].Raw == "old_only\n" && len(n) == 1 && n[0].Raw == "k\n" {
			sawPass2 = true
		}
		if len(o) == 1 && o[0].Raw == "k\n" && len(n) == 1 && n[0].Raw == "old_only\n" {
			t.Errorf("Pass 2 inverted (old, new) order in RediffMergedGroup: got old=%q new=%q", o[0].Raw, n[0].Raw)
		}
		return lines.Myers().Diff(ctx, o, n)
	}))
	if err != nil {
		t.Fatalf("CompactChanges Pass 2 rediffer failed: %v", err)
	}
	if !sawPass2 {
		t.Fatal("expected Pass 2 to invoke RediffMergedGroup with (old=[\"old_only\\n\"], new=[\"k\\n\"])")
	}
	if err := lines.ValidatePartition(p2Old, p2New, compP2); err != nil {
		t.Fatalf("Pass 2 rediffer produced invalid partition: %v", err)
	}

	// Rediffer introducing new matches inside a merged group followed by another
	// changed run must keep unchanged-gap tracking consistent.
	validMatchOld, validMatchNew := lines.SplitAndClassifyLines(
		[]byte("a\nx\na\nsep\nb\nb\n"),
		[]byte("a\nx\nsep\nb\nq\n"),
		lines.ExactIdentity(),
	)
	validMatchPairs := []lines.RangePair{
		{Matched: false, Old: lines.Range{Start: 0, Count: 2}, New: lines.Range{Start: 0, Count: 0}},
		{Matched: true, Old: lines.Range{Start: 2, Count: 1}, New: lines.Range{Start: 0, Count: 1}},
		{Matched: false, Old: lines.Range{Start: 3, Count: 0}, New: lines.Range{Start: 1, Count: 1}},
		{Matched: true, Old: lines.Range{Start: 3, Count: 1}, New: lines.Range{Start: 2, Count: 1}},
		{Matched: false, Old: lines.Range{Start: 4, Count: 1}, New: lines.Range{Start: 3, Count: 0}},
		{Matched: true, Old: lines.Range{Start: 5, Count: 1}, New: lines.Range{Start: 3, Count: 1}},
		{Matched: false, Old: lines.Range{Start: 6, Count: 0}, New: lines.Range{Start: 4, Count: 1}},
	}
	matchedInsideRediff := false
	compMatch, err := lines.CompactChanges(ctx, validMatchOld, validMatchNew, validMatchPairs, true, redifferFunc(func(ctx context.Context, o, n []lines.Line) ([]lines.RangePair, error) {
		p, err := lines.Myers().Diff(ctx, o, n)
		for _, rp := range p {
			if rp.Matched {
				matchedInsideRediff = true
			}
		}
		return p, err
	}))
	if err != nil {
		t.Fatalf("CompactChanges matched-rediff failed: %v", err)
	}
	if !matchedInsideRediff {
		t.Fatal("expected rediffer to discover a new match inside the merged group")
	}
	if err := lines.ValidatePartition(validMatchOld, validMatchNew, compMatch); err != nil {
		t.Fatalf("CompactChanges matched-rediff produced invalid partition: %v", err)
	}
}

type redifferFunc func(ctx context.Context, old, new []lines.Line) ([]lines.RangePair, error)

func (f redifferFunc) RediffMergedGroup(ctx context.Context, old, new []lines.Line) ([]lines.RangePair, error) {
	return f(ctx, old, new)
}

func TestPropertyCompactChangesPreservesValidPartition(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-line-diff-compact", "REQ-line-diff-partition-contract")
	ctx := context.Background()

	rapid.Check(t, func(t *rapid.T) {
		oldBytes := genDiffText().Draw(t, "old")
		newBytes := genDiffText().Draw(t, "new")
		heur := rapid.Bool().Draw(t, "indentHeuristic")

		oldL, newL := lines.SplitAndClassifyLines(oldBytes, newBytes, lines.ExactIdentity())
		alg := lines.Histogram()
		pairs, err := alg.Diff(ctx, oldL, newL)
		if err != nil {
			t.Fatalf("Histogram error: %v", err)
		}
		rediffer, _ := alg.(lines.MergedGroupRediffer)
		compacted, err := lines.CompactChanges(ctx, oldL, newL, pairs, heur, rediffer)
		if err != nil {
			t.Fatalf("CompactChanges error: %v", err)
		}
		if err := lines.ValidatePartition(oldL, newL, compacted); err != nil {
			t.Fatalf("CompactChanges produced invalid partition: %v", err)
		}
	})
}
