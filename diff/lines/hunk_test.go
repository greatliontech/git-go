package lines_test

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestCompareBytesOptionsPrecedenceAndLimits(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-options",
		"REQ-line-diff-comparison-limit",
		"REQ-line-diff-comparison-size",
		"REQ-line-diff-option-data",
		"REQ-line-diff-sequence-errors",
	)
	ctx := context.Background()

	assertPanics(t, func() {
		_, _ = lines.CompareBytes(nil, []byte("a\n"), []byte("b\n"), lines.DefaultOptions())
	})

	// DefaultOptions carries standard defaults.
	def := lines.DefaultOptions()
	if err := lines.ValidateOptions(def); err != nil {
		t.Fatalf("ValidateOptions(DefaultOptions()) failed: %v", err)
	}
	if def.Algorithm == nil || lines.AlgorithmName(def.Algorithm) != "myers" {
		t.Fatalf("unexpected default algorithm: %v", def.Algorithm)
	}
	if def.Whitespace != lines.WhitespaceNone || !def.IndentHeuristic ||
		def.ContextLines != lines.DefaultContextLines || def.InterHunkContextLines != 0 ||
		def.FunctionContext || !lines.IsDefaultFuncnameFinder(def.Funcname) ||
		def.MaxComparisonSize != lines.DefaultMaxComparisonSize {
		t.Fatalf("unexpected DefaultOptions(): %+v", def)
	}

	// Zero-value Options{} is valid and uses literal zero/off/nil field states.
	if err := lines.ValidateOptions(lines.Options{}); err != nil {
		t.Fatalf("ValidateOptions(Options{}) failed: %v", err)
	}

	// Invalid options rejected before cancellation (REQ-line-diff-precedence).
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	badCtx := lines.DefaultOptions()
	badCtx.ContextLines = -1
	_, err := lines.CompareBytes(canceledCtx, []byte("a\n"), []byte("b\n"), badCtx)
	if !errors.Is(err, lines.ErrInvalidLineOptions) {
		t.Fatalf("expected ErrInvalidLineOptions ahead of cancellation, got %v", err)
	}

	badInter := lines.DefaultOptions()
	badInter.InterHunkContextLines = -2
	_, err = lines.CompareBytes(ctx, []byte("a\n"), []byte("b\n"), badInter)
	if !errors.Is(err, lines.ErrInvalidLineOptions) {
		t.Fatalf("expected ErrInvalidLineOptions for negative InterHunkContextLines, got %v", err)
	}

	badMax := lines.DefaultOptions()
	badMax.MaxComparisonSize = -1
	_, err = lines.CompareBytes(ctx, []byte("a\n"), []byte("b\n"), badMax)
	if !errors.Is(err, lines.ErrInvalidLineOptions) {
		t.Fatalf("expected ErrInvalidLineOptions for negative MaxComparisonSize, got %v", err)
	}

	badWS := lines.DefaultOptions()
	badWS.Whitespace = lines.WhitespaceFlags(1 << 29)
	_, err = lines.CompareBytes(ctx, []byte("a\n"), []byte("b\n"), badWS)
	if !errors.Is(err, lines.ErrInvalidLineOptions) {
		t.Fatalf("expected ErrInvalidLineOptions for unknown Whitespace bits, got %v", err)
	}

	badIgnore := lines.DefaultOptions()
	badIgnore.IgnoreLines = []lines.LineMatcher{nil}
	_, err = lines.CompareBytes(ctx, []byte("a\n"), []byte("b\n"), badIgnore)
	if !errors.Is(err, lines.ErrInvalidLineOptions) {
		t.Fatalf("expected ErrInvalidLineOptions for nil LineMatcher, got %v", err)
	}

	// Valid options + canceled context returns context.Canceled.
	_, err = lines.CompareBytes(canceledCtx, []byte("a\n"), []byte("b\n"), lines.DefaultOptions())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// Zero-value Options{}: MaxComparisonSize == 0 permits empty sides and rejects non-empty sides;
	// ContextLines == 0, IndentHeuristic == false, and Funcname == nil act as literal off/zero states.
	resEmpty, err := lines.CompareBytes(ctx, nil, nil, lines.Options{})
	if err != nil || len(resEmpty.Hunks) != 0 {
		t.Fatalf("expected empty inputs on zero Options{} to succeed, got %+v, %v", resEmpty, err)
	}
	_, err = lines.CompareBytes(ctx, []byte{}, []byte{}, lines.Options{})
	if err != nil {
		t.Fatalf("expected empty slices on zero Options{} to succeed, got %v", err)
	}

	var sizeErr *lines.ComparisonTooLargeError
	_, err = lines.CompareBytes(ctx, []byte("x"), nil, lines.Options{})
	if !errors.As(err, &sizeErr) || sizeErr.Side != lines.SideOld || sizeErr.Size != 1 || sizeErr.Limit != 0 {
		t.Fatalf("expected ComparisonTooLargeError on SideOld for zero Options{}, got %v", err)
	}

	_, err = lines.CompareBytes(ctx, nil, []byte("y"), lines.Options{})
	if !errors.As(err, &sizeErr) || sizeErr.Side != lines.SideNew || sizeErr.Size != 1 || sizeErr.Limit != 0 {
		t.Fatalf("expected ComparisonTooLargeError on SideNew for zero Options{}, got %v", err)
	}

	resPlainZero, err := lines.CompareBytes(
		ctx,
		[]byte("func f() {\n\told()\n}\n"),
		[]byte("func f() {\n\tnew()\n}\n"),
		lines.Options{MaxComparisonSize: 64},
	)
	if err != nil {
		t.Fatalf("CompareBytes with plain zero-context/nil-funcname failed: %v", err)
	}
	if len(resPlainZero.Hunks) != 1 || resPlainZero.Hunks[0].OldRange.Count != 1 || resPlainZero.Hunks[0].FunctionHeading != "" {
		t.Fatalf("expected -U0 hunk with suppressed heading on nil Funcname, got %+v", resPlainZero.Hunks)
	}

	resFuncCtxSuppressedHeading, err := lines.CompareBytes(
		ctx,
		[]byte("package p\n\nfunc f() {\n\tkeep()\n\told()\n}\n"),
		[]byte("package p\n\nfunc f() {\n\tkeep()\n\tnew()\n}\n"),
		lines.Options{FunctionContext: true, MaxComparisonSize: 128},
	)
	if err != nil {
		t.Fatalf("CompareBytes with FunctionContext=true and nil Funcname failed: %v", err)
	}
	if len(resFuncCtxSuppressedHeading.Hunks) != 1 ||
		resFuncCtxSuppressedHeading.Hunks[0].OldRange.Start != 2 ||
		resFuncCtxSuppressedHeading.Hunks[0].FunctionHeading != "" {
		t.Fatalf("expected -W hunk expanded to function body with suppressed heading on nil Funcname, got %+v", resFuncCtxSuppressedHeading.Hunks)
	}

	// Comparison size limit equality is admitted (REQ-line-diff-comparison-limit, REQ-line-diff-comparison-size).
	optsLim4 := lines.DefaultOptions()
	optsLim4.MaxComparisonSize = 4
	_, err = lines.CompareBytes(ctx, []byte("1234"), []byte("1234"), optsLim4)
	if err != nil {
		t.Fatalf("expected size == limit to succeed, got %v", err)
	}

	optsLim2 := lines.DefaultOptions()
	optsLim2.MaxComparisonSize = 2
	_, err = lines.CompareBytes(ctx, []byte("12"), []byte("123"), optsLim2)
	if !errors.As(err, &sizeErr) || sizeErr.Side != lines.SideNew || sizeErr.Size != 3 || sizeErr.Limit != 2 {
		t.Fatalf("expected ComparisonTooLargeError on SideNew, got %v", err)
	}
}

func TestCompareBytesSuppliedAlgorithmAndEqualInputs(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-profile-boundary",
		"REQ-line-diff-function-input",
		"REQ-line-diff-function-validate",
		"REQ-line-diff-function-failure",
		"REQ-line-diff-function-surrounding",
		"REQ-line-diff-empty",
		"REQ-line-diff-supplied-partition",
		"REQ-line-diff-sequence-errors",
		"REQ-line-diff-no-write",
		"REQ-line-diff-events",
	)
	ctx := context.Background()

	// Built-in algorithms on equal inputs yield 0 hunks and 0 counts (REQ-line-diff-empty).
	for _, alg := range []lines.Algorithm{lines.Myers(), lines.Minimal(), lines.Patience(), lines.Histogram()} {
		opts := lines.DefaultOptions()
		opts.Algorithm = alg
		res, err := lines.CompareBytes(ctx, []byte("a\nb\n"), []byte("a\nb\n"), opts)
		if err != nil {
			t.Fatalf("%s failed: %v", lines.AlgorithmName(alg), err)
		}
		if len(res.Hunks) != 0 || res.AddedLines != 0 || res.RemovedLines != 0 {
			t.Fatalf("%s expected empty result on equal inputs, got %+v", lines.AlgorithmName(alg), res)
		}
	}

	// Non-minimal supplied algorithm on equal inputs MUST NOT be bypassed by an
	// undeclared equal-input shortcut (REQ-line-diff-supplied-partition).
	nonMinimal := lines.AlgorithmFunc(func(ctx context.Context, old, new []lines.Line) ([]lines.RangePair, error) {
		return []lines.RangePair{
			{Matched: false, Old: lines.Range{Start: 0, Count: len(old)}, New: lines.Range{Start: 0, Count: len(new)}},
		}, nil
	})
	optsNonMin := lines.DefaultOptions()
	optsNonMin.Algorithm = nonMinimal
	res, err := lines.CompareBytes(ctx, []byte("same\n"), []byte("same\n"), optsNonMin)
	if err != nil {
		t.Fatalf("non-minimal algorithm failed: %v", err)
	}
	if len(res.Hunks) != 1 || res.AddedLines != 1 || res.RemovedLines != 1 {
		t.Fatalf("expected non-minimal partition to produce 1 hunk (+1/-1), got %+v", res)
	}

	// Supplied algorithm returning an invalid partition fails with ErrInvalidAlgorithmAnswer (REQ-line-diff-function-validate).
	badAlg := lines.AlgorithmFunc(func(ctx context.Context, old, new []lines.Line) ([]lines.RangePair, error) {
		return nil, nil
	})
	optsBad := lines.DefaultOptions()
	optsBad.Algorithm = badAlg
	_, err = lines.CompareBytes(ctx, []byte("a\n"), []byte("a\n"), optsBad)
	if !errors.Is(err, lines.ErrInvalidAlgorithmAnswer) {
		t.Fatalf("expected ErrInvalidAlgorithmAnswer, got %v", err)
	}

	// Supplied algorithm returning an error fails with ErrLineAlgorithmFailed (REQ-line-diff-function-failure).
	algBoom := errors.New("solver exploded")
	failAlg := lines.AlgorithmFunc(func(ctx context.Context, old, new []lines.Line) ([]lines.RangePair, error) {
		return nil, algBoom
	})
	optsFail := lines.DefaultOptions()
	optsFail.Algorithm = failAlg
	_, err = lines.CompareBytes(ctx, []byte("a\n"), []byte("b\n"), optsFail)
	if !errors.Is(err, lines.ErrLineAlgorithmFailed) || !errors.Is(err, algBoom) {
		t.Fatalf("expected ErrLineAlgorithmFailed wrapping algBoom, got %v", err)
	}
}

func TestCompareBytesContextInterhunkAndSuppressions(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-blank",
		"REQ-line-diff-ignore-matching",
		"REQ-line-diff-matching-provider",
		"REQ-line-diff-matching-failure",
		"REQ-line-diff-blank-context",
		"REQ-line-diff-context",
		"REQ-line-diff-interhunk",
		"REQ-line-diff-sequence-errors",
	)
	ctx := context.Background()

	// Unchanged context lines are taken from the new side when whitespace flags equate lines (REQ-line-diff-context).
	optsEOL := lines.DefaultOptions()
	optsEOL.Whitespace = lines.IgnoreSpaceAtEOL
	optsEOL.ContextLines = 1
	res, err := lines.CompareBytes(ctx,
		[]byte("ctx_old  \nchanged_old\n"),
		[]byte("ctx_old\nchanged_new\n"),
		optsEOL,
	)
	if err != nil {
		t.Fatalf("CompareBytes failed: %v", err)
	}
	if len(res.Hunks) != 1 || len(res.Hunks[0].Lines) != 3 {
		t.Fatalf("unexpected hunks: %+v", res.Hunks)
	}
	if res.Hunks[0].Lines[0].Kind != lines.HunkLineContext || res.Hunks[0].Lines[0].Line.Raw != "ctx_old\n" {
		t.Fatalf("expected context line text from new side ('ctx_old\\n'), got %q", res.Hunks[0].Lines[0].Line.Raw)
	}

	// Inter-hunk context merges two hunks when unchanged gap <= 2*ctx + interhunk (REQ-line-diff-interhunk).
	oldGap := []byte("edit1_old\n1\n2\n3\nedit2_old\n")
	newGap := []byte("edit1_new\n1\n2\n3\nedit2_new\n")
	optsSep := lines.DefaultOptions()
	optsSep.ContextLines = 1
	optsSep.InterHunkContextLines = 0
	resSeparate, err := lines.CompareBytes(ctx, oldGap, newGap, optsSep)
	if err != nil || len(resSeparate.Hunks) != 2 {
		t.Fatalf("expected 2 separate hunks at -U1 --inter-hunk-context=0, got %d (%v)", len(resSeparate.Hunks), err)
	}
	optsJoin := lines.DefaultOptions()
	optsJoin.ContextLines = 1
	optsJoin.InterHunkContextLines = 1
	resJoined, err := lines.CompareBytes(ctx, oldGap, newGap, optsJoin)
	if err != nil || len(resJoined.Hunks) != 1 {
		t.Fatalf("expected 1 joined hunk at -U1 --inter-hunk-context=1, got %d (%v)", len(resJoined.Hunks), err)
	}

	// --ignore-blank-lines and -I suppression without clearing already-ignored blank edits
	// (REQ-line-diff-blank, REQ-line-diff-ignore-matching, REQ-line-diff-blank-context).
	optsIgnored := lines.DefaultOptions()
	optsIgnored.Whitespace = lines.IgnoreBlankLines
	optsIgnored.IgnoreLines = []lines.LineMatcher{
		lines.LineMatcherFunc(func(ctx context.Context, line string) (bool, error) {
			return strings.HasPrefix(line, "#"), nil
		}),
	}
	resIgnored, err := lines.CompareBytes(ctx,
		[]byte("a\n\nb\n# comment old\nc\n"),
		[]byte("a\n\n\nb\n# comment new\nc\n"),
		optsIgnored,
	)
	if err != nil {
		t.Fatalf("CompareBytes failed: %v", err)
	}
	if len(resIgnored.Hunks) != 0 || resIgnored.AddedLines != 0 || resIgnored.RemovedLines != 0 {
		t.Fatalf("expected all-ignorable edits to produce 0 hunks, got %+v", resIgnored)
	}

	// LineMatcher failure retains cause and RoleIgnoreLines (REQ-line-diff-matching-failure).
	matchBoom := errors.New("regex error")
	optsMatchErr := lines.DefaultOptions()
	optsMatchErr.IgnoreLines = []lines.LineMatcher{
		lines.LineMatcherFunc(func(ctx context.Context, line string) (bool, error) {
			return false, matchBoom
		}),
	}
	_, err = lines.CompareBytes(ctx, []byte("a\n"), []byte("b\n"), optsMatchErr)
	var lmErr *lines.LineMatchingError
	if !errors.As(err, &lmErr) || lmErr.Role != lines.RoleIgnoreLines || !errors.Is(err, matchBoom) {
		t.Fatalf("expected LineMatchingError(RoleIgnoreLines), got %v", err)
	}
}

func TestCompareBytesFunctionHeadingsAndFunctionContext(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-matching-provider",
		"REQ-line-diff-matching-failure",
		"REQ-line-diff-function-context",
		"REQ-line-diff-function-pattern",
		"REQ-line-diff-function-text",
	)
	ctx := context.Background()

	// DefaultFuncnameFinder truncates to 80 bytes and strips trailing ' ', '\t', '\r', '\n'
	// while preserving '\v' and '\f' (REQ-line-diff-function-text).
	longHeader := "func_" + strings.Repeat("x", 70) + "abc\v \t\r\n"
	finder := lines.DefaultFuncnameFinder()
	heading, ok, err := finder.FindFuncname(ctx, longHeader)
	if err != nil || !ok {
		t.Fatalf("DefaultFuncnameFinder failed: ok=%v err=%v", ok, err)
	}
	if len(heading) > lines.MaxFuncnameLen || !strings.HasSuffix(heading, "\v") {
		t.Fatalf("expected heading <= 80 bytes preserving trailing '\\v', got %q (len=%d)", heading, len(heading))
	}

	// --function-context (-W) expands hunk to entire function and joins edits in the same function (REQ-line-diff-function-context).
	oldFunc := []byte("// comment attached\nfunc alpha() {\n\tline1()\n\tline2()\n\tline3()\n\tline4()\n\tline5()\n}\n\nfunc beta() {\n\tkeep()\n}\n")
	newFunc := []byte("// comment attached\nfunc alpha() {\n\tline1_mod()\n\tline2()\n\tline3()\n\tline4()\n\tline5_mod()\n}\n\nfunc beta() {\n\tkeep()\n}\n")

	optsW := lines.DefaultOptions()
	optsW.ContextLines = 1
	optsW.FunctionContext = true
	resW, err := lines.CompareBytes(ctx, oldFunc, newFunc, optsW)
	if err != nil {
		t.Fatalf("CompareBytes(FunctionContext=true) failed: %v", err)
	}
	if len(resW.Hunks) != 1 {
		t.Fatalf("expected 1 joined function-context hunk, got %d", len(resW.Hunks))
	}
	if resW.Hunks[0].OldRange.Start != 0 || resW.Hunks[0].OldRange.Count != 8 {
		t.Fatalf("expected hunk to span lines 0..8 (attached comment through closing brace), got %+v", resW.Hunks[0].OldRange)
	}

	// With Funcname == nil and FunctionContext == true, -W still uses DefaultFuncnameFinder()
	// for function boundaries while omitting hunk-header FunctionHeading emission.
	optsWNoHeading := optsW
	optsWNoHeading.Funcname = nil
	resWNoHeading, err := lines.CompareBytes(ctx, oldFunc, newFunc, optsWNoHeading)
	if err != nil {
		t.Fatalf("CompareBytes(FunctionContext=true, Funcname=nil) failed: %v", err)
	}
	if len(resWNoHeading.Hunks) != 1 || resWNoHeading.Hunks[0].OldRange != resW.Hunks[0].OldRange {
		t.Fatalf("expected identical -W extent with Funcname=nil, got %+v", resWNoHeading.Hunks)
	}
	if resWNoHeading.Hunks[0].FunctionHeading != "" {
		t.Fatalf("expected empty FunctionHeading when Funcname=nil, got %q", resWNoHeading.Hunks[0].FunctionHeading)
	}

	// FuncnameFinder error retains cause and RoleFuncname (REQ-line-diff-matching-failure).
	fnBoom := errors.New("funcname failure")
	optsFnErr := lines.DefaultOptions()
	optsFnErr.ContextLines = 1
	optsFnErr.Funcname = lines.FuncnameFinderFunc(func(ctx context.Context, line string) (string, bool, error) {
		return "", false, fnBoom
	})
	_, err = lines.CompareBytes(ctx, []byte("func a()\n1\n2\n3\n4\nold\n"), []byte("func a()\n1\n2\n3\n4\nnew\n"), optsFnErr)
	var lmErr *lines.LineMatchingError
	if !errors.As(err, &lmErr) || lmErr.Role != lines.RoleFuncname || !errors.Is(err, fnBoom) {
		t.Fatalf("expected LineMatchingError(RoleFuncname), got %v", err)
	}
}

func TestIsDefaultFuncnameFinder(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-line-diff-options", "REQ-line-diff-function-pattern")

	if !lines.IsDefaultFuncnameFinder(lines.DefaultFuncnameFinder()) {
		t.Fatal("expected DefaultFuncnameFinder() to be recognized")
	}
	if !lines.IsDefaultFuncnameFinder(lines.DefaultOptions().Funcname) {
		t.Fatal("expected DefaultOptions().Funcname to be recognized")
	}
	if lines.IsDefaultFuncnameFinder(nil) {
		t.Fatal("expected nil FuncnameFinder to return false")
	}
	customFn := lines.FuncnameFinderFunc(func(ctx context.Context, line string) (string, bool, error) {
		return "", false, nil
	})
	if lines.IsDefaultFuncnameFinder(customFn) {
		t.Fatal("expected custom FuncnameFinderFunc to return false")
	}

	rapid.Check(t, func(rt *rapid.T) {
		useDefault := rapid.Bool().Draw(rt, "useDefault")
		prefix := rapid.String().Draw(rt, "prefix")
		var f lines.FuncnameFinder
		if useDefault {
			f = lines.DefaultFuncnameFinder()
		} else if rapid.Bool().Draw(rt, "nonNilCustom") {
			f = lines.FuncnameFinderFunc(func(ctx context.Context, line string) (string, bool, error) {
				return prefix, strings.HasPrefix(line, prefix), nil
			})
		}
		if got := lines.IsDefaultFuncnameFinder(f); got != useDefault {
			rt.Fatalf("IsDefaultFuncnameFinder = %v, want %v", got, useDefault)
		}
	})
}

func TestCompareBytesZeroContextTailTrimCoordinates(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-line-diff-tail", "REQ-line-diff-context")
	ctx := context.Background()

	// Common tail > 4 KiB at -U0 exercises TrimCommonTail coordinate preservation
	// and HunkLine.Line Class/classifyDigest coherence with Result.OldLines/NewLines (REQ-line-diff-tail).
	commonTail := append(bytes.Repeat([]byte("unchanged_tail_line_0123456789\n"), 200), []byte("tail_unique_only_in_trimmed_suffix\n")...)
	oldBytes := append([]byte("head1\nold_mid\n"), commonTail...)
	newBytes := append([]byte("head1\nnew_mid\n"), commonTail...)

	opts := lines.DefaultOptions()
	opts.ContextLines = 0
	res, err := lines.CompareBytes(ctx, oldBytes, newBytes, opts)
	if err != nil {
		t.Fatalf("CompareBytes(-U0) failed: %v", err)
	}
	if len(res.Hunks) != 1 {
		t.Fatalf("expected 1 hunk, got %d", len(res.Hunks))
	}
	if res.Hunks[0].OldRange != (lines.Range{Start: 1, Count: 1}) || res.Hunks[0].NewRange != (lines.Range{Start: 1, Count: 1}) {
		t.Fatalf("unexpected hunk coordinates: old=%+v new=%+v", res.Hunks[0].OldRange, res.Hunks[0].NewRange)
	}
	if len(res.OldLines) != 203 || len(res.NewLines) != 203 {
		t.Fatalf("expected full line slices (203 lines) in Result, got %d and %d", len(res.OldLines), len(res.NewLines))
	}
	for _, hl := range res.Hunks[0].Lines {
		if hl.Kind == lines.HunkLineRemoved {
			if hl.Line != res.OldLines[hl.OldIndex] {
				t.Fatalf("removed HunkLine %+v != OldLines[%d] %+v", hl.Line, hl.OldIndex, res.OldLines[hl.OldIndex])
			}
		} else {
			if hl.Line != res.NewLines[hl.NewIndex] {
				t.Fatalf("non-removed HunkLine %+v != NewLines[%d] %+v", hl.Line, hl.NewIndex, res.NewLines[hl.NewIndex])
			}
		}
	}
}

func TestGroupPartitionHunks(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-options",
		"REQ-line-diff-precedence",
		"REQ-line-diff-function-validate",
		"REQ-line-diff-blank",
		"REQ-line-diff-ignore-matching",
		"REQ-line-diff-matching-failure",
		"REQ-line-diff-context",
		"REQ-line-diff-interhunk",
		"REQ-line-diff-function-context",
		"REQ-line-diff-function-text",
		"REQ-line-diff-counts",
	)
	ctx := context.Background()

	oldLines := lines.SplitLines([]byte("func a() {\n\t1\n\t2\n\t3\n\told1\n\t4\n\t5\n\t6\n\told2\n}\n"))
	newLines := lines.SplitLines([]byte("func a() {\n\t1\n\t2\n\t3\n\tnew1\n\t4\n\t5\n\t6\n\tnew2\n}\n"))
	validPartition := []lines.RangePair{
		{Matched: true, Old: lines.Range{Start: 0, Count: 4}, New: lines.Range{Start: 0, Count: 4}},
		{Matched: false, Old: lines.Range{Start: 4, Count: 1}, New: lines.Range{Start: 4, Count: 1}},
		{Matched: true, Old: lines.Range{Start: 5, Count: 3}, New: lines.Range{Start: 5, Count: 3}},
		{Matched: false, Old: lines.Range{Start: 8, Count: 1}, New: lines.Range{Start: 8, Count: 1}},
		{Matched: true, Old: lines.Range{Start: 9, Count: 1}, New: lines.Range{Start: 9, Count: 1}},
	}

	assertPanics(t, func() {
		_, _, _, _ = lines.GroupPartitionHunks(nil, oldLines, newLines, validPartition, lines.Options{})
	})

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	// Precedence: invalid options > invalid partition > canceled context.
	_, _, _, err := lines.GroupPartitionHunks(canceledCtx, oldLines, newLines, nil, lines.Options{ContextLines: -1})
	if !errors.Is(err, lines.ErrInvalidLineOptions) {
		t.Fatalf("expected ErrInvalidLineOptions first, got %v", err)
	}

	_, _, _, err = lines.GroupPartitionHunks(canceledCtx, oldLines, newLines, nil, lines.Options{ContextLines: 1})
	if !errors.Is(err, lines.ErrInvalidAlgorithmAnswer) {
		t.Fatalf("expected ErrInvalidAlgorithmAnswer ahead of cancellation, got %v", err)
	}

	_, _, _, err = lines.GroupPartitionHunks(canceledCtx, oldLines, newLines, validPartition, lines.Options{ContextLines: 1})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// MaxComparisonSize == 0 does not reject pre-split non-empty lines in GroupPartitionHunks,
	// and backward Funcname scan carries across hunks in the same function.
	hunks, add, rem, err := lines.GroupPartitionHunks(ctx, oldLines, newLines, validPartition, lines.Options{
		ContextLines: 1,
		Funcname:     lines.DefaultFuncnameFinder(),
	})
	if err != nil {
		t.Fatalf("GroupPartitionHunks failed: %v", err)
	}
	if len(hunks) != 2 || add != 2 || rem != 2 {
		t.Fatalf("expected 2 hunks (+2/-2), got len=%d +%d/-%d", len(hunks), add, rem)
	}
	if hunks[0].FunctionHeading != "func a() {" || hunks[1].FunctionHeading != "func a() {" {
		t.Fatalf("expected carried FunctionHeading 'func a() {', got %q and %q",
			hunks[0].FunctionHeading, hunks[1].FunctionHeading)
	}

	// InterHunkContextLines merges the two hunks.
	joined, addJ, remJ, err := lines.GroupPartitionHunks(ctx, oldLines, newLines, validPartition, lines.Options{
		ContextLines:          1,
		InterHunkContextLines: 1,
		Funcname:              lines.DefaultFuncnameFinder(),
	})
	if err != nil || len(joined) != 1 || addJ != 2 || remJ != 2 {
		t.Fatalf("expected 1 joined hunk (+2/-2), got len=%d +%d/-%d err=%v", len(joined), addJ, remJ, err)
	}

	// Unclassified lines with Whitespace flag validate and do not mutate caller slices.
	unclassOld := lines.SplitLines([]byte("same  \nold\n"))
	unclassNew := lines.SplitLines([]byte("same\nnew\n"))
	wsPart := []lines.RangePair{
		{Matched: true, Old: lines.Range{Start: 0, Count: 1}, New: lines.Range{Start: 0, Count: 1}},
		{Matched: false, Old: lines.Range{Start: 1, Count: 1}, New: lines.Range{Start: 1, Count: 1}},
	}
	wsHunks, _, _, err := lines.GroupPartitionHunks(ctx, unclassOld, unclassNew, wsPart, lines.Options{
		Whitespace:   lines.IgnoreSpaceAtEOL,
		ContextLines: 1,
	})
	if err != nil || len(wsHunks) != 1 {
		t.Fatalf("GroupPartitionHunks with unclassified whitespace-equated lines failed: hunks=%d err=%v", len(wsHunks), err)
	}
	if unclassOld[0].Hash != 0 || unclassNew[0].Hash != 0 {
		t.Fatal("GroupPartitionHunks must not mutate caller Line slices")
	}

	// Funcname callback failure surfaces *LineMatchingError with RoleFuncname.
	fnBoom := errors.New("bad funcname callback")
	_, _, _, err = lines.GroupPartitionHunks(ctx, oldLines, newLines, validPartition, lines.Options{
		ContextLines: 1,
		Funcname: lines.FuncnameFinderFunc(func(ctx context.Context, line string) (string, bool, error) {
			return "", false, fnBoom
		}),
	})
	var lmErr *lines.LineMatchingError
	if !errors.As(err, &lmErr) || lmErr.Role != lines.RoleFuncname || !errors.Is(err, fnBoom) {
		t.Fatalf("expected LineMatchingError(RoleFuncname), got %v", err)
	}
}

func TestPropertyCompareBytesCountsAndCoordinates(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-counts",
		"REQ-line-diff-context",
		"REQ-line-diff-interhunk",
		"REQ-line-diff-function-context",
		"REQ-line-diff-no-write",
		"REQ-line-diff-events",
	)
	ctx := context.Background()

	rapid.Check(t, func(t *rapid.T) {
		oldBytes := genDiffText().Draw(t, "old")
		newBytes := genDiffText().Draw(t, "new")
		alg := rapid.SampledFrom([]lines.Algorithm{
			lines.Myers(),
			lines.Minimal(),
			lines.Patience("func "),
			lines.Histogram(),
		}).Draw(t, "alg")
		ctxLines := rapid.IntRange(0, 4).Draw(t, "ctxLines")
		interHunk := rapid.IntRange(0, 3).Draw(t, "interHunk")
		funcCtx := rapid.Bool().Draw(t, "funcCtx")
		heur := rapid.Bool().Draw(t, "heur")
		ws := rapid.SampledFrom([]lines.WhitespaceFlags{
			lines.WhitespaceNone,
			lines.IgnoreCRAtEOL,
			lines.IgnoreSpaceAtEOL,
			lines.IgnoreSpaceChange,
			lines.IgnoreAllSpace,
			lines.IgnoreBlankLines,
			lines.IgnoreSpaceChange | lines.IgnoreBlankLines,
		}).Draw(t, "ws")

		opts := lines.DefaultOptions()
		opts.Algorithm = alg
		opts.Whitespace = ws
		opts.IndentHeuristic = heur
		opts.ContextLines = ctxLines
		opts.InterHunkContextLines = interHunk
		opts.FunctionContext = funcCtx
		if rapid.Bool().Draw(t, "omitFuncname") {
			opts.Funcname = nil
		}

		res, err := lines.CompareBytes(ctx, oldBytes, newBytes, opts)
		if err != nil {
			t.Fatalf("CompareBytes failed: %v", err)
		}

		// Verify REQ-line-diff-counts, HunkLine coherence, non-overlapping ranges,
		// and exact byte reconstruction under WhitespaceNone.
		wantAdd, wantRem := 0, 0
		prevOldEnd, prevNewEnd := 0, 0
		var reconstructed strings.Builder
		reconOldPos := 0
		for hi, h := range res.Hunks {
			if !funcCtx && hi > 0 && (h.OldRange.Start < prevOldEnd || h.NewRange.Start < prevNewEnd) {
				t.Fatalf("hunk %d overlaps prior hunk: prev=(%d,%d) cur=(%d,%d)",
					hi, prevOldEnd, prevNewEnd, h.OldRange.Start, h.NewRange.Start)
			}
			prevOldEnd = h.OldRange.End()
			prevNewEnd = h.NewRange.End()

			oldCount, newCount := 0, 0
			for _, hl := range h.Lines {
				switch hl.Kind {
				case lines.HunkLineContext:
					if hl.Line != res.NewLines[hl.NewIndex] {
						t.Fatalf("context HunkLine %+v != NewLines[%d] %+v", hl.Line, hl.NewIndex, res.NewLines[hl.NewIndex])
					}
					oldCount++
					newCount++
				case lines.HunkLineRemoved:
					if hl.Line != res.OldLines[hl.OldIndex] {
						t.Fatalf("removed HunkLine %+v != OldLines[%d] %+v", hl.Line, hl.OldIndex, res.OldLines[hl.OldIndex])
					}
					wantRem++
					oldCount++
				case lines.HunkLineAdded:
					if hl.Line != res.NewLines[hl.NewIndex] {
						t.Fatalf("added HunkLine %+v != NewLines[%d] %+v", hl.Line, hl.NewIndex, res.NewLines[hl.NewIndex])
					}
					wantAdd++
					newCount++
				}
			}
			if oldCount != h.OldRange.Count || newCount != h.NewRange.Count {
				t.Fatalf("hunk line counts (%d, %d) != range counts (%d, %d)",
					oldCount, newCount, h.OldRange.Count, h.NewRange.Count)
			}

			if ws == lines.WhitespaceNone {
				if h.OldRange.Start >= reconOldPos {
					for k := reconOldPos; k < h.OldRange.Start; k++ {
						reconstructed.WriteString(res.OldLines[k].Raw)
					}
					for _, hl := range h.Lines {
						if hl.Kind == lines.HunkLineContext || hl.Kind == lines.HunkLineAdded {
							reconstructed.WriteString(hl.Line.Raw)
						}
					}
					reconOldPos = h.OldRange.End()
				}
			}
		}
		if res.AddedLines != wantAdd || res.RemovedLines != wantRem {
			t.Fatalf("result counts (+%d/-%d) != summed hunk lines (+%d/-%d)",
				res.AddedLines, res.RemovedLines, wantAdd, wantRem)
		}
		if ws == lines.WhitespaceNone && !funcCtx {
			for k := reconOldPos; k < len(res.OldLines); k++ {
				reconstructed.WriteString(res.OldLines[k].Raw)
			}
			if reconstructed.String() != string(newBytes) {
				t.Fatalf("reconstructed bytes %q != newBytes %q", reconstructed.String(), string(newBytes))
			}
		}
	})
}

func TestPropertyGroupPartitionHunksMatchesCompareBytes(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-profile-boundary",
		"REQ-line-diff-compact",
		"REQ-line-diff-context",
		"REQ-line-diff-interhunk",
		"REQ-line-diff-function-context",
		"REQ-line-diff-counts",
	)
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		oldBytes := genDiffText().Draw(rt, "old")
		newBytes := genDiffText().Draw(rt, "new")
		alg := rapid.SampledFrom([]lines.Algorithm{
			lines.Myers(),
			lines.Minimal(),
			lines.Patience("func "),
			lines.Histogram(),
		}).Draw(rt, "alg")
		ws := rapid.SampledFrom([]lines.WhitespaceFlags{
			lines.WhitespaceNone,
			lines.IgnoreCRAtEOL,
			lines.IgnoreSpaceAtEOL,
			lines.IgnoreSpaceChange,
			lines.IgnoreAllSpace,
			lines.IgnoreBlankLines,
			lines.IgnoreSpaceChange | lines.IgnoreBlankLines,
		}).Draw(rt, "ws")
		heur := rapid.Bool().Draw(rt, "heur")
		ctxLines := rapid.IntRange(0, 4).Draw(rt, "ctxLines")
		interHunk := rapid.IntRange(0, 3).Draw(rt, "interHunk")
		funcCtx := rapid.Bool().Draw(rt, "funcCtx")
		emitFunc := rapid.Bool().Draw(rt, "emitFunc")

		opts := lines.DefaultOptions()
		opts.Algorithm = alg
		opts.Whitespace = ws
		opts.IndentHeuristic = heur
		opts.ContextLines = ctxLines
		opts.InterHunkContextLines = interHunk
		opts.FunctionContext = funcCtx
		if !emitFunc {
			opts.Funcname = nil
		}

		want, err := lines.CompareBytes(ctx, oldBytes, newBytes, opts)
		if err != nil {
			rt.Fatalf("CompareBytes: %v", err)
		}

		workOldBytes, workNewBytes := oldBytes, newBytes
		if ctxLines == 0 && !funcCtx {
			workOldBytes, workNewBytes = lines.TrimCommonTail(oldBytes, newBytes)
		}
		oldL, newL := lines.SplitAndClassifyLines(workOldBytes, workNewBytes, lines.WhitespaceIdentity(ws))
		pairs, err := alg.Diff(ctx, oldL, newL)
		if err != nil {
			rt.Fatalf("Diff: %v", err)
		}
		rediffer, _ := alg.(lines.MergedGroupRediffer)
		compacted, err := lines.CompactChanges(ctx, oldL, newL, pairs, heur, rediffer)
		if err != nil {
			rt.Fatalf("CompactChanges: %v", err)
		}

		groupOpts := opts
		groupOpts.MaxComparisonSize = 0
		gotHunks, gotAdd, gotRem, err := lines.GroupPartitionHunks(ctx, oldL, newL, compacted, groupOpts)
		if err != nil {
			rt.Fatalf("GroupPartitionHunks: %v", err)
		}

		if gotAdd != want.AddedLines || gotRem != want.RemovedLines {
			rt.Fatalf("counts (+%d/-%d) != CompareBytes (+%d/-%d)", gotAdd, gotRem, want.AddedLines, want.RemovedLines)
		}
		if !reflect.DeepEqual(gotHunks, want.Hunks) {
			rt.Fatalf("GroupPartitionHunks hunks != CompareBytes hunks:\ngot:  %+v\nwant: %+v", gotHunks, want.Hunks)
		}
	})
}
