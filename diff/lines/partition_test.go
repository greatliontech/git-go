package lines_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestValidatePartitionRulesAndPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-partition-contract",
		"REQ-line-diff-function-validate",
		"REQ-line-diff-range-bounds",
		"REQ-line-diff-range-order",
		"REQ-line-diff-range-equal",
		"REQ-line-diff-range-cover",
		"REQ-line-diff-range-refusal",
	)

	oldLines, newLines := lines.SplitAndClassifyLines(
		[]byte("a\nb\nc\n"),
		[]byte("a\nx\nc\n"),
		lines.ExactIdentity(),
	)

	// Valid partition.
	valid := []lines.RangePair{
		{Matched: true, Old: lines.Range{Start: 0, Count: 1}, New: lines.Range{Start: 0, Count: 1}},
		{Matched: false, Old: lines.Range{Start: 1, Count: 1}, New: lines.Range{Start: 1, Count: 1}},
		{Matched: true, Old: lines.Range{Start: 2, Count: 1}, New: lines.Range{Start: 2, Count: 1}},
	}
	if err := lines.ValidatePartition(oldLines, newLines, valid); err != nil {
		t.Fatalf("unexpected error on valid partition: %v", err)
	}

	// Empty sequences allow empty answer.
	if err := lines.ValidatePartition(nil, nil, nil); err != nil {
		t.Fatalf("unexpected error on empty partition: %v", err)
	}

	checkErr := func(t *testing.T, err error, wantRule lines.PartitionRule, wantIdx int, wantEOF bool) {
		t.Helper()
		var ansErr *lines.InvalidAlgorithmAnswerError
		if !errors.As(err, &ansErr) {
			t.Fatalf("expected *InvalidAlgorithmAnswerError, got %v", err)
		}
		if ansErr.Rule != wantRule || ansErr.PairIndex != wantIdx || ansErr.EndOfAnswer != wantEOF {
			t.Fatalf("got (rule=%s, pair=%d, eof=%v), want (rule=%s, pair=%d, eof=%v)",
				ansErr.Rule, ansErr.PairIndex, ansErr.EndOfAnswer, wantRule, wantIdx, wantEOF)
		}
	}

	// 1. Bounds errors (negative start, overflow extent, both sides empty).
	checkErr(t, lines.ValidatePartition(oldLines, newLines, []lines.RangePair{
		{Matched: false, Old: lines.Range{Start: -1, Count: 1}, New: lines.Range{Start: 0, Count: 1}},
	}), lines.RuleBounds, 0, false)

	checkErr(t, lines.ValidatePartition(oldLines, newLines, []lines.RangePair{
		{Matched: false, Old: lines.Range{Start: 0, Count: 1}, New: lines.Range{Start: 0, Count: 4}},
	}), lines.RuleBounds, 0, false)

	checkErr(t, lines.ValidatePartition(oldLines, newLines, []lines.RangePair{
		{Matched: false, Old: lines.Range{Start: 0, Count: 0}, New: lines.Range{Start: 0, Count: 0}},
	}), lines.RuleBounds, 0, false)

	// 2. Order errors (overlapping or backwards movement, including empty side moving backwards).
	checkErr(t, lines.ValidatePartition(oldLines, newLines, []lines.RangePair{
		{Matched: false, Old: lines.Range{Start: 0, Count: 2}, New: lines.Range{Start: 0, Count: 1}},
		{Matched: false, Old: lines.Range{Start: 1, Count: 2}, New: lines.Range{Start: 1, Count: 2}},
	}), lines.RuleOrder, 1, false)

	checkErr(t, lines.ValidatePartition(oldLines, newLines, []lines.RangePair{
		{Matched: false, Old: lines.Range{Start: 0, Count: 2}, New: lines.Range{Start: 0, Count: 1}},
		{Matched: false, Old: lines.Range{Start: 1, Count: 0}, New: lines.Range{Start: 1, Count: 2}},
	}), lines.RuleOrder, 1, false)

	// 3. Equality errors (unequal counts on matched pair, or mismatched line identities).
	checkErr(t, lines.ValidatePartition(oldLines, newLines, []lines.RangePair{
		{Matched: true, Old: lines.Range{Start: 0, Count: 2}, New: lines.Range{Start: 0, Count: 1}},
		{Matched: false, Old: lines.Range{Start: 2, Count: 1}, New: lines.Range{Start: 1, Count: 2}},
	}), lines.RuleEquality, 0, false)

	checkErr(t, lines.ValidatePartition(oldLines, newLines, []lines.RangePair{
		{Matched: true, Old: lines.Range{Start: 0, Count: 1}, New: lines.Range{Start: 0, Count: 1}},
		{Matched: true, Old: lines.Range{Start: 1, Count: 1}, New: lines.Range{Start: 1, Count: 1}},
		{Matched: true, Old: lines.Range{Start: 2, Count: 1}, New: lines.Range{Start: 2, Count: 1}},
	}), lines.RuleEquality, 1, false)

	// 4. Coverage errors (prefix gap, interior gap, and suffix gap with EndOfAnswer=true).
	checkErr(t, lines.ValidatePartition(oldLines, newLines, []lines.RangePair{
		{Matched: false, Old: lines.Range{Start: 1, Count: 2}, New: lines.Range{Start: 0, Count: 3}},
	}), lines.RuleCoverage, 0, false)

	checkErr(t, lines.ValidatePartition(oldLines, newLines, []lines.RangePair{
		{Matched: true, Old: lines.Range{Start: 0, Count: 1}, New: lines.Range{Start: 0, Count: 1}},
		{Matched: true, Old: lines.Range{Start: 2, Count: 1}, New: lines.Range{Start: 2, Count: 1}},
	}), lines.RuleCoverage, 1, false)

	checkErr(t, lines.ValidatePartition(oldLines, newLines, []lines.RangePair{
		{Matched: true, Old: lines.Range{Start: 0, Count: 1}, New: lines.Range{Start: 0, Count: 1}},
		{Matched: false, Old: lines.Range{Start: 1, Count: 1}, New: lines.Range{Start: 1, Count: 1}},
	}), lines.RuleCoverage, 2, true)

	// Rule precedence (REQ-line-diff-range-refusal):
	// Pair 0 has a coverage gap AND Pair 1 has a bounds violation -> RuleBounds at pair 1 wins!
	checkErr(t, lines.ValidatePartition(oldLines, newLines, []lines.RangePair{
		{Matched: false, Old: lines.Range{Start: 1, Count: 1}, New: lines.Range{Start: 0, Count: 1}},
		{Matched: false, Old: lines.Range{Start: 2, Count: 5}, New: lines.Range{Start: 1, Count: 2}},
	}), lines.RuleBounds, 1, false)

	// Pair 0 has an equality violation AND Pair 1 has an order violation -> RuleOrder at pair 1 wins!
	checkErr(t, lines.ValidatePartition(oldLines, newLines, []lines.RangePair{
		{Matched: true, Old: lines.Range{Start: 1, Count: 1}, New: lines.Range{Start: 1, Count: 1}},
		{Matched: false, Old: lines.Range{Start: 0, Count: 1}, New: lines.Range{Start: 2, Count: 1}},
	}), lines.RuleOrder, 1, false)

	// Pair 0 has a coverage gap AND Pair 1 has an equality violation -> RuleEquality at pair 1 wins!
	checkErr(t, lines.ValidatePartition(oldLines, newLines, []lines.RangePair{
		{Matched: false, Old: lines.Range{Start: 1, Count: 0}, New: lines.Range{Start: 0, Count: 1}},
		{Matched: true, Old: lines.Range{Start: 1, Count: 1}, New: lines.Range{Start: 1, Count: 1}},
	}), lines.RuleEquality, 1, false)

	// Custom IdentityRule yielding Hash == 0 and Class == 0 for all lines is
	// still recognized as classified by ValidatePartition and CompareBytes.
	zeroOld, zeroNew := lines.SplitAndClassifyLines([]byte("hello\n"), []byte("HELLO\n"), zeroHashCaseFoldRule{})
	if err := lines.ValidatePartition(zeroOld, zeroNew, []lines.RangePair{
		{Matched: true, Old: lines.Range{Start: 0, Count: 1}, New: lines.Range{Start: 0, Count: 1}},
	}); err != nil {
		t.Fatalf("expected classified zero-hash/zero-class lines to validate as equal, got %v", err)
	}
	optsZero := lines.DefaultOptions()
	optsZero.Identity = zeroHashCaseFoldRule{}
	resZero, err := lines.CompareBytes(context.Background(), []byte("hello\n"), []byte("HELLO\n"), optsZero)
	if err != nil || len(resZero.Hunks) != 0 {
		t.Fatalf("expected 0 hunks under case-folding zero-hash IdentityRule, got hunks=%d err=%v", len(resZero.Hunks), err)
	}
}

func TestAlgorithmFuncAndNames(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-line-diff-profile-boundary", "REQ-line-diff-algorithms", "REQ-line-diff-function-input")

	if lines.AlgorithmName(nil) != "" {
		t.Fatal("expected empty name for nil algorithm")
	}
	if lines.AlgorithmName(lines.Myers()) != "myers" {
		t.Fatalf("got %q", lines.AlgorithmName(lines.Myers()))
	}
	if lines.AlgorithmName(lines.Minimal()) != "minimal" {
		t.Fatalf("got %q", lines.AlgorithmName(lines.Minimal()))
	}
	if lines.AlgorithmName(lines.Patience()) != "patience" {
		t.Fatalf("got %q", lines.AlgorithmName(lines.Patience()))
	}
	if lines.AlgorithmName(lines.Histogram()) != "histogram" {
		t.Fatalf("got %q", lines.AlgorithmName(lines.Histogram()))
	}

	fn := lines.AlgorithmFunc(func(ctx context.Context, old, new []lines.Line) ([]lines.RangePair, error) {
		return nil, nil
	})
	if lines.AlgorithmName(fn) != "custom" {
		t.Fatalf("got %q, want custom", lines.AlgorithmName(fn))
	}
	pairs, err := fn.Diff(context.Background(), nil, nil)
	if err != nil || len(pairs) != 0 {
		t.Fatalf("unexpected result: %v, %v", pairs, err)
	}
}

type constantZeroHashRule struct{}

func (constantZeroHashRule) Hash(string) uint64 { return 0 }
func (constantZeroHashRule) Equal(a, b string) bool {
	return a == b
}

func TestPartialSeparateAndNegativeClassLinesReclassifyCleanly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	algos := []struct {
		name string
		alg  lines.Algorithm
	}{
		{"myers", lines.Myers()},
		{"minimal", lines.Minimal()},
		{"patience", lines.Patience()},
		{"histogram", lines.Histogram()},
	}

	// 1. Separately classified slices (including under a non-injective constant-0 Hash rule
	// and equal-length short and >8-byte inputs) must NOT false-match.
	distinctPairs := [][2]string{
		{"alpha\n", "beta\n"},
		{"alpha\n", "bravo\n"},
		{"01234567a\n", "01234567b\n"},
	}
	for _, rule := range []lines.IdentityRule{nil, constantZeroHashRule{}} {
		for _, pair := range distinctPairs {
			for _, tc := range algos {
				oldOne := lines.SplitLines([]byte(pair[0]))
				newOne := lines.SplitLines([]byte(pair[1]))
				lines.ClassifyLines(oldOne, nil, rule)
				lines.ClassifyLines(newOne, nil, rule)

				pairs, err := tc.alg.Diff(ctx, oldOne, newOne)
				if err != nil {
					t.Fatalf("%s.Diff(separately classified): %v", tc.name, err)
				}
				for _, p := range pairs {
					if p.Matched {
						t.Fatalf("%s.Diff(separately classified %q vs %q) produced false match: %+v", tc.name, pair[0], pair[1], pairs)
					}
				}
				if err := lines.ValidatePartition(oldOne, newOne, []lines.RangePair{
					{Old: lines.Range{Start: 0, Count: 1}, New: lines.Range{Start: 0, Count: 1}, Matched: true},
				}); !errors.Is(err, lines.ErrInvalidAlgorithmAnswer) {
					t.Fatalf("ValidatePartition(separately classified %q vs %q) = %v, want ErrInvalidAlgorithmAnswer", pair[0], pair[1], err)
				}
			}
		}
	}

	// 2. Partially classified slice (appending unclassified Line{Raw: "beta\n"} after ClassifyLines) must NOT false-match.
	oldPart := lines.SplitLines([]byte("alpha\ngamma\n"))
	lines.ClassifyLines(oldPart, nil, nil)
	newPart := []lines.Line{{Raw: "beta\n"}, {Raw: "gamma\n"}}
	for _, tc := range algos {
		pairs, err := tc.alg.Diff(ctx, oldPart, newPart)
		if err != nil {
			t.Fatalf("%s.Diff(partially classified): %v", tc.name, err)
		}
		if err := lines.ValidatePartition(oldPart, newPart, pairs); err != nil {
			t.Fatalf("%s.Diff(partially classified) invalid partition: %v (%+v)", tc.name, err, pairs)
		}
		if len(pairs) != 2 || pairs[0].Matched || !pairs[1].Matched {
			t.Fatalf("%s.Diff(partially classified) = %+v, want [unmatched(1,1), matched(1,1)]", tc.name, pairs)
		}
	}

	// 3. Caller-supplied negative Line.Class must never panic with out-of-range slice indexing.
	negOld := []lines.Line{{Raw: "alpha\n", Class: -1}, {Raw: "keep\n", Class: -5}}
	negNew := []lines.Line{{Raw: "beta\n", Class: -2}, {Raw: "keep\n"}}
	for _, tc := range algos {
		pairs, err := tc.alg.Diff(ctx, negOld, negNew)
		if err != nil {
			t.Fatalf("%s.Diff(negative Class): %v", tc.name, err)
		}
		if len(pairs) != 2 || pairs[0].Matched || !pairs[1].Matched {
			t.Fatalf("%s.Diff(negative Class) = %+v, want [unmatched, matched]", tc.name, pairs)
		}
		compacted, err := lines.CompactChanges(ctx, negOld, negNew, pairs, true, nil)
		if err != nil || len(compacted) != 2 {
			t.Fatalf("CompactChanges(negative Class) = (%+v, %v)", compacted, err)
		}
	}
}
