package blame_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/revision/blame"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestRangeEnumsAndValidateRangeSpec(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-blame-ranges", "REQ-blame-options")

	defRangeOpts := blame.DefaultRangeResolveOptions()
	if defRangeOpts.Dialect != regex.DialectBRE || defRangeOpts.Locale != regex.LocaleC || defRangeOpts.Compiler != nil || defRangeOpts.Funcname != nil {
		t.Fatalf("DefaultRangeResolveOptions() = %+v", defRangeOpts)
	}

	anchorCases := []struct {
		k     blame.AnchorKind
		valid bool
		str   string
	}{
		{blame.AnchorOmitted, true, "omitted"},
		{blame.AnchorLine, true, "line"},
		{blame.AnchorRegex, true, "regex"},
		{blame.AnchorFuncname, true, "funcname"},
		{blame.AnchorKind(99), false, "AnchorKind(99)"},
	}
	for _, tc := range anchorCases {
		if tc.k.Valid() != tc.valid {
			t.Fatalf("AnchorKind(%d).Valid() = %v, want %v", tc.k, tc.k.Valid(), tc.valid)
		}
		if tc.k.String() != tc.str {
			t.Fatalf("AnchorKind(%d).String() = %q, want %q", tc.k, tc.k.String(), tc.str)
		}
	}

	endCases := []struct {
		k     blame.EndKind
		valid bool
		str   string
	}{
		{blame.EndOmitted, true, "omitted"},
		{blame.EndLine, true, "line"},
		{blame.EndRegex, true, "regex"},
		{blame.EndOffset, true, "offset"},
		{blame.EndKind(77), false, "EndKind(77)"},
	}
	for _, tc := range endCases {
		if tc.k.Valid() != tc.valid {
			t.Fatalf("EndKind(%d).Valid() = %v, want %v", tc.k, tc.k.Valid(), tc.valid)
		}
		if tc.k.String() != tc.str {
			t.Fatalf("EndKind(%d).String() = %q, want %q", tc.k, tc.k.String(), tc.str)
		}
	}

	r := blame.LineRange{Start: 3, End: 9}
	if r.Count() != 6 {
		t.Fatalf("LineRange{3,9}.Count() = %d, want 6", r.Count())
	}

	invalidSpecs := []struct {
		spec    blame.RangeSpec
		wantOpt string
	}{
		{blame.RangeSpec{StartKind: blame.AnchorKind(9)}, "Ranges.StartKind"},
		{blame.RangeSpec{StartKind: blame.AnchorOmitted, EndKind: blame.EndKind(9)}, "Ranges.EndKind"},
		{blame.RangeSpec{StartKind: blame.AnchorLine, StartLine: 0}, "Ranges.StartLine"},
		{blame.RangeSpec{StartKind: blame.AnchorLine, StartLine: -3}, "Ranges.StartLine"},
		{blame.RangeSpec{StartKind: blame.AnchorOmitted, StartLine: 4}, "Ranges.StartLine"},
		{blame.RangeSpec{StartKind: blame.AnchorRegex, StartPattern: "x", StartLine: 4}, "Ranges.StartLine"},
		{blame.RangeSpec{StartKind: blame.AnchorOmitted, StartPattern: "x"}, "Ranges.StartPattern"},
		{blame.RangeSpec{StartKind: blame.AnchorLine, StartLine: 1, StartPattern: "x"}, "Ranges.StartPattern"},
		{blame.RangeSpec{StartKind: blame.AnchorOmitted, EndKind: blame.EndLine, EndLine: 0}, "Ranges.EndLine"},
		{blame.RangeSpec{StartKind: blame.AnchorOmitted, EndKind: blame.EndLine, EndLine: -2}, "Ranges.EndLine"},
		{blame.RangeSpec{StartKind: blame.AnchorOmitted, EndKind: blame.EndOmitted, EndLine: 5}, "Ranges.EndLine"},
		{blame.RangeSpec{StartKind: blame.AnchorOmitted, EndKind: blame.EndOmitted, EndPattern: "y"}, "Ranges.EndPattern"},
		{blame.RangeSpec{StartKind: blame.AnchorOmitted, EndKind: blame.EndLine, EndLine: 5, EndPattern: "y"}, "Ranges.EndPattern"},
		{blame.RangeSpec{StartKind: blame.AnchorLine, StartLine: 1, EndKind: blame.EndOffset, EndOffset: 0}, "Ranges.EndOffset"},
		{blame.RangeSpec{StartKind: blame.AnchorLine, StartLine: 1, EndKind: blame.EndOmitted, EndOffset: 3}, "Ranges.EndOffset"},
		{blame.RangeSpec{StartKind: blame.AnchorFuncname, StartPattern: ""}, "Ranges.StartPattern"},
		{blame.RangeSpec{StartKind: blame.AnchorFuncname, StartPattern: "fn", EndKind: blame.EndLine, EndLine: 10}, "Ranges.EndKind"},
		{blame.RangeSpec{StartKind: blame.AnchorFuncname, StartPattern: "fn", EndKind: blame.EndOmitted, EndLine: 10}, "Ranges.EndLine"},
		{blame.RangeSpec{StartKind: blame.AnchorLine, StartLine: 1, ResetAnchor: true}, "Ranges.ResetAnchor"},
		{blame.RangeSpec{StartKind: blame.AnchorOmitted, ResetAnchor: true}, "Ranges.ResetAnchor"},
	}
	for i, tc := range invalidSpecs {
		err := blame.ValidateRangeSpec(tc.spec)
		var invErr *blame.InvalidOptionsError
		if !errors.As(err, &invErr) || invErr.Option != tc.wantOpt {
			t.Fatalf("invalidSpecs[%d] (%+v): got %v (opt=%v), want InvalidOptionsError(Option=%q)", i, tc.spec, err, invErr, tc.wantOpt)
		}
	}
}

func TestParseRangeSpecGrammar(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-blame-ranges")

	validCases := []struct {
		raw  string
		want blame.RangeSpec
	}{
		{
			raw:  "",
			want: blame.RangeSpec{StartKind: blame.AnchorOmitted, EndKind: blame.EndOmitted},
		},
		{
			raw:  ",",
			want: blame.RangeSpec{StartKind: blame.AnchorOmitted, EndKind: blame.EndOmitted},
		},
		{
			raw:  "5",
			want: blame.RangeSpec{StartKind: blame.AnchorLine, StartLine: 5, EndKind: blame.EndOmitted},
		},
		{
			raw:  "+5,",
			want: blame.RangeSpec{StartKind: blame.AnchorLine, StartLine: 5, EndKind: blame.EndOmitted},
		},
		{
			raw:  ",12",
			want: blame.RangeSpec{StartKind: blame.AnchorOmitted, EndKind: blame.EndLine, EndLine: 12},
		},
		{
			raw:  "3,9",
			want: blame.RangeSpec{StartKind: blame.AnchorLine, StartLine: 3, EndKind: blame.EndLine, EndLine: 9},
		},
		{
			raw:  "4,+6",
			want: blame.RangeSpec{StartKind: blame.AnchorLine, StartLine: 4, EndKind: blame.EndOffset, EndOffset: 6},
		},
		{
			raw:  "8,-3",
			want: blame.RangeSpec{StartKind: blame.AnchorLine, StartLine: 8, EndKind: blame.EndOffset, EndOffset: -3},
		},
		{
			raw:  `/start\/here/,/end\/there/`,
			want: blame.RangeSpec{StartKind: blame.AnchorRegex, StartPattern: `start\/here`, EndKind: blame.EndRegex, EndPattern: `end\/there`},
		},
		{
			raw:  `^/top/,+2`,
			want: blame.RangeSpec{StartKind: blame.AnchorRegex, StartPattern: "top", ResetAnchor: true, EndKind: blame.EndOffset, EndOffset: 2},
		},
		{
			raw:  `:compute\:sum`,
			want: blame.RangeSpec{StartKind: blame.AnchorFuncname, StartPattern: `compute\:sum`},
		},
		{
			raw:  `^:mainFunc`,
			want: blame.RangeSpec{StartKind: blame.AnchorFuncname, StartPattern: "mainFunc", ResetAnchor: true},
		},
	}

	for _, tc := range validCases {
		got, err := blame.ParseRangeSpec(tc.raw)
		if err != nil {
			t.Fatalf("ParseRangeSpec(%q) failed: %v", tc.raw, err)
		}
		if got != tc.want {
			t.Fatalf("ParseRangeSpec(%q) = %+v, want %+v", tc.raw, got, tc.want)
		}
	}

	malformed := []string{
		"0",
		"-3,5",
		"1,0",
		"1,+0",
		"1,-0",
		"1,+",
		"1,-",
		"1,+abc",
		"1,2,3",
		":",
		"^:",
		"::",
		":func:extra",
		"/unterminated",
		`/escaped\/`,
		"1,/unterminated",
		"1,/foo/bar",
		"^5,10",
		"^,5",
		"garbage",
	}
	for _, raw := range malformed {
		if _, err := blame.ParseRangeSpec(raw); !errors.Is(err, blame.ErrInvalidOptions) {
			t.Fatalf("ParseRangeSpec(%q): got err=%v, want ErrInvalidOptions", raw, err)
		}
	}
}

func TestResolveRangesSelectorsAnchorsAndClipping(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-ranges",
		"REQ-blame-selection-union",
		"REQ-blame-live",
	)

	ctx := context.Background()
	comp := posixRegexCompiler()

	// Empty file behavior.
	gotEmpty, err := blame.ResolveRanges(ctx, nil, nil, blame.RangeResolveOptions{})
	if err != nil || len(gotEmpty) != 0 {
		t.Fatalf("ResolveRanges(empty, nil) = (%v, %v), want (nil, nil)", gotEmpty, err)
	}
	commaSpec, err := blame.ParseRangeSpec(",")
	if err != nil {
		t.Fatalf("ParseRangeSpec(','): %v", err)
	}
	gotCommaEmpty, err := blame.ResolveRanges(ctx, nil, []blame.RangeSpec{commaSpec}, blame.RangeResolveOptions{})
	if err != nil || len(gotCommaEmpty) != 0 {
		t.Fatalf("ResolveRanges(empty, ',') = (%v, %v), want (nil, nil)", gotCommaEmpty, err)
	}
	line1Spec := blame.RangeSpec{StartKind: blame.AnchorLine, StartLine: 1}
	if _, err := blame.ResolveRanges(ctx, nil, []blame.RangeSpec{line1Spec}, blame.RangeResolveOptions{}); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("ResolveRanges(empty, -L1): got %v, want ErrInvalidOptions", err)
	}

	nineLines := []byte("L1\nL2\nL3\nL4\nL5\nL6\nL7\nL8\nL9\n")

	// Default full selection.
	full, err := blame.ResolveRanges(ctx, nineLines, nil, blame.RangeResolveOptions{})
	if err != nil || len(full) != 1 || full[0] != (blame.LineRange{Start: 0, End: 9}) {
		t.Fatalf("ResolveRanges(nineLines, nil) = (%v, %v)", full, err)
	}

	// Negative offset clamping to line 1: -L 3,-4 -> lines 1..3 = [0, 3).
	negClampSpec, _ := blame.ParseRangeSpec("3,-4")
	negClamp, err := blame.ResolveRanges(ctx, nineLines, []blame.RangeSpec{negClampSpec}, blame.RangeResolveOptions{})
	if err != nil || len(negClamp) != 1 || negClamp[0] != (blame.LineRange{Start: 0, End: 3}) {
		t.Fatalf("ResolveRanges(nineLines, 3,-4) = (%v, %v), want [0,3)", negClamp, err)
	}

	// Reversed endpoints swap & end past EOF clips: -L 7,4 -> [3, 7); -L 8,50 -> [7, 9).
	swapSpec, _ := blame.ParseRangeSpec("7,4")
	clipSpec, _ := blame.ParseRangeSpec("8,50")
	swapped, err := blame.ResolveRanges(ctx, nineLines, []blame.RangeSpec{swapSpec, clipSpec}, blame.RangeResolveOptions{})
	if err != nil || len(swapped) != 2 ||
		swapped[0] != (blame.LineRange{Start: 3, End: 7}) ||
		swapped[1] != (blame.LineRange{Start: 7, End: 9}) {
		// Wait: [3,7) and [7,9) are adjacent, so union merges them into [3, 9)!
		if err != nil || len(swapped) != 1 || swapped[0] != (blame.LineRange{Start: 3, End: 9}) {
			t.Fatalf("ResolveRanges(adjacent [3,7)+[7,9)) = (%v, %v), want merged [3,9)", swapped, err)
		}
	}

	// Start beyond EOF fails.
	tooHighSpec, _ := blame.ParseRangeSpec("10,12")
	if _, err := blame.ResolveRanges(ctx, nineLines, []blame.RangeSpec{tooHighSpec}, blame.RangeResolveOptions{}); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions for start > totalLines, got %v", err)
	}

	// Sequential regex anchor progression vs ^/reset/.
	src := []byte(strings.Join([]string{
		"// header",          // 0 (line 1)
		"func alpha() {",     // 1 (line 2)
		"\tmarker := 1",      // 2 (line 3)
		"}",                  // 3 (line 4)
		"func beta() {",      // 4 (line 5)
		"\tmarker := 2",      // 5 (line 6)
		"\treturn",           // 6 (line 7)
		"}",                  // 7 (line 8)
		"func gamma() int {", // 8 (line 9)
		"\treturn 3",         // 9 (line 10)
		"}",                  // 10 (line 11)
	}, "\n") + "\n")

	r1, _ := blame.ParseRangeSpec("/marker/,+1")  // matches line 3 -> [2, 3), anchor becomes 4
	r2, _ := blame.ParseRangeSpec("/marker/,+2")  // continues at line 4 -> matches line 6 -> [5, 7), anchor becomes 8
	r3, _ := blame.ParseRangeSpec("^/marker/,+1") // resets to line 1 -> matches line 3 -> [2, 3) (union deduplicates!)
	gotRegex, err := blame.ResolveRanges(ctx, src, []blame.RangeSpec{r1, r2, r3}, blame.RangeResolveOptions{
		Compiler: comp,
	})
	if err != nil {
		t.Fatalf("ResolveRanges(regex) failed: %v", err)
	}
	wantRegex := []blame.LineRange{{Start: 2, End: 3}, {Start: 5, End: 7}}
	if len(gotRegex) != len(wantRegex) || gotRegex[0] != wantRegex[0] || gotRegex[1] != wantRegex[1] {
		t.Fatalf("ResolveRanges(regex) = %v, want %v", gotRegex, wantRegex)
	}

	// Missing compiler or typed-nil *Func(nil) adapters fail before content work and ahead of canceled ctx.
	if _, err := blame.ResolveRanges(ctx, src, []blame.RangeSpec{r1}, blame.RangeResolveOptions{}); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions when Compiler is nil, got %v", err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	var invOpt *blame.InvalidOptionsError
	if _, err := blame.ResolveRanges(canceledCtx, src, nil, blame.RangeResolveOptions{
		Compiler: regex.CompilerFunc(nil),
	}); !errors.As(err, &invOpt) || invOpt.Option != "Compiler" {
		t.Fatalf("expected InvalidOptionsError(Compiler) for typed-nil CompilerFunc, got %v", err)
	}
	invOpt = nil
	if _, err := blame.ResolveRanges(canceledCtx, src, nil, blame.RangeResolveOptions{
		Funcname: lines.FuncnameFinderFunc(nil),
	}); !errors.As(err, &invOpt) || invOpt.Option != "Funcname" {
		t.Fatalf("expected InvalidOptionsError(Funcname) for typed-nil FuncnameFinderFunc, got %v", err)
	}
	invOpt = nil
	if _, err := blame.ResolveRanges(canceledCtx, src, nil, blame.RangeResolveOptions{
		Dialect: regex.Dialect("bogus"),
	}); !errors.As(err, &invOpt) || invOpt.Option != "Dialect" {
		t.Fatalf("expected InvalidOptionsError(Dialect) for unknown Dialect, got %v", err)
	}

	// Explicit DialectERE supports unescaped '+' and '|' in range anchors.
	ereSpec, err := blame.ParseRangeSpec("/(beta|gamma)+/,+1")
	if err != nil {
		t.Fatalf("ParseRangeSpec(ERE): %v", err)
	}
	gotERE, err := blame.ResolveRanges(ctx, src, []blame.RangeSpec{ereSpec}, blame.RangeResolveOptions{
		Compiler: comp,
		Dialect:  regex.DialectERE,
	})
	if err != nil || len(gotERE) != 1 || gotERE[0] != (blame.LineRange{Start: 4, End: 5}) {
		t.Fatalf("ResolveRanges(DialectERE) = (%v, %v), want [4, 5)", gotERE, err)
	}

	// Funcname selector with default & custom FuncnameFinder, including ^:reset.
	fnBeta, _ := blame.ParseRangeSpec(":beta")
	fnAlphaNoReset, _ := blame.ParseRangeSpec(":alpha")
	fnAlphaReset, _ := blame.ParseRangeSpec("^:alpha")

	// Beta spans lines 5..8 -> [4, 8), advancing anchor to line 9; :alpha without ^ fails!
	if _, err := blame.ResolveRanges(ctx, src, []blame.RangeSpec{fnBeta, fnAlphaNoReset}, blame.RangeResolveOptions{
		Compiler: comp,
	}); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("expected forward :alpha after :beta to fail, got %v", err)
	}

	gotFuncs, err := blame.ResolveRanges(ctx, src, []blame.RangeSpec{fnBeta, fnAlphaReset}, blame.RangeResolveOptions{
		Compiler: comp,
	})
	if err != nil {
		t.Fatalf("ResolveRanges(:beta, ^:alpha) failed: %v", err)
	}
	// alpha is lines 2..4 = [1, 4), beta is lines 5..8 = [4, 8) -> adjacent union [1, 8)!
	if len(gotFuncs) != 1 || gotFuncs[0] != (blame.LineRange{Start: 1, End: 8}) {
		t.Fatalf("ResolveRanges(:beta, ^:alpha) = %v, want [1, 8)", gotFuncs)
	}

	// Custom FuncnameFinder recognizing only "def " headers.
	pySrc := []byte("# comment def fake\ndef first():\n    pass\n\ndef second():\n    return 1\n")
	pyFinder := lines.FuncnameFinderFunc(func(_ context.Context, line string) (string, bool, error) {
		if strings.HasPrefix(line, "def ") {
			return strings.TrimSpace(line), true, nil
		}
		return "", false, nil
	})
	pySpec, _ := blame.ParseRangeSpec(":def")
	gotPy, err := blame.ResolveRanges(ctx, pySrc, []blame.RangeSpec{pySpec}, blame.RangeResolveOptions{
		Compiler: comp,
		Funcname: pyFinder,
	})
	if err != nil {
		t.Fatalf("ResolveRanges(custom FuncnameFinder) failed: %v", err)
	}
	// Skips "# comment def fake" (not a funcname header), matches "def first():" (line 2) up to before "def second():" (line 5) -> [1, 4).
	if len(gotPy) != 1 || gotPy[0] != (blame.LineRange{Start: 1, End: 4}) {
		t.Fatalf("ResolveRanges(custom FuncnameFinder) = %v, want [1, 4)", gotPy)
	}

	// Leading-newline function pattern across a preceding blank line:
	// After -L 1,1 advances anchor to line 2 (the blank line "\n"), -L ":\nfunc main"
	// matches at pos=0 of the remaining slice ("\nfunc main() {\n...") and advances
	// bol past the blank line's '\n' onto "func main() {" (lines 3..4 -> [2, 4)).
	blankBeforeFuncSrc := []byte("// header\n\nfunc main() {\n\treturn\n}\n")
	leadL1, _ := blame.ParseRangeSpec("1,1")
	leadFn, err := blame.ParseRangeSpec(":\nfunc main")
	if err != nil {
		t.Fatalf("ParseRangeSpec(leading newline funcname): %v", err)
	}
	gotLeadFn, err := blame.ResolveRanges(ctx, blankBeforeFuncSrc, []blame.RangeSpec{leadL1, leadFn}, blame.RangeResolveOptions{
		Compiler: comp,
	})
	if err != nil {
		t.Fatalf("ResolveRanges(-L 1,1 -L ':\\nfunc main') failed: %v", err)
	}
	wantLeadFn := []blame.LineRange{{Start: 0, End: 1}, {Start: 2, End: 5}}
	if len(gotLeadFn) != 2 || gotLeadFn[0] != wantLeadFn[0] || gotLeadFn[1] != wantLeadFn[1] {
		t.Fatalf("ResolveRanges(leading newline funcname) = %v, want %v", gotLeadFn, wantLeadFn)
	}
	// Starting from line 1 directly (match.Range.Start > 0 at the blank line's '\n'),
	// bol stays at the blank line and does not falsely match.
	if _, err := blame.ResolveRanges(ctx, blankBeforeFuncSrc, []blame.RangeSpec{leadFn}, blame.RangeResolveOptions{
		Compiler: comp,
	}); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions for single -L ':\\nfunc main' from line 1, got %v", err)
	}
}

func TestBlameNonAdjacentRangesDoNotCoalesce(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-ranges",
		"REQ-blame-selection-union",
		"REQ-blame-coordinates",
	)

	store := newMemObjectStore(object.SHA1)
	t1 := mustBuildTree(t, store, map[string]fileSpec{
		"f.txt": regularFile("ABC\nDEF\n"),
	}, nil)
	c1 := mustCommit(t, store, t1, nil, 1000, "orig\n")

	t2 := mustBuildTree(t, store, map[string]fileSpec{
		"f.txt": regularFile("ABC\nSPLIT\nDEF\n"),
	}, nil)
	c2 := mustCommit(t, store, t2, []object.Commit{c1}, 2000, "split\n")

	opts := blame.DefaultOptions()
	s1, _ := blame.ParseRangeSpec("1,1")
	s3, _ := blame.ParseRangeSpec("3,3")
	opts.Ranges = []blame.RangeSpec{s1, s3}

	res, err := blame.Blame(context.Background(), store, blame.Request{
		Start:   c2,
		Path:    "f.txt",
		Options: opts,
	})
	if err != nil {
		t.Fatalf("Blame failed: %v", err)
	}
	if len(res.Ranges) != 2 {
		t.Fatalf("got %d ranges (%+v), want 2 uncoalesced ranges", len(res.Ranges), res.Ranges)
	}
	if res.Ranges[0].CommitID != c1.ID() || res.Ranges[0].OrigStart != 0 || res.Ranges[0].FinalStart != 0 || res.Ranges[0].LineCount != 1 {
		t.Fatalf("range[0] = %+v", res.Ranges[0])
	}
	if res.Ranges[1].CommitID != c1.ID() || res.Ranges[1].OrigStart != 1 || res.Ranges[1].FinalStart != 2 || res.Ranges[1].LineCount != 1 {
		t.Fatalf("range[1] = %+v", res.Ranges[1])
	}
}

func TestResolveRangesUnionProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-blame-selection-union")

	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		numLines := rapid.IntRange(1, 30).Draw(rt, "numLines")
		var b strings.Builder
		for i := range numLines {
			b.WriteString("line")
			b.WriteByte(byte('A' + (i % 26)))
			b.WriteByte('\n')
		}
		data := []byte(b.String())

		numSpecs := rapid.IntRange(1, 8).Draw(rt, "numSpecs")
		specs := make([]blame.RangeSpec, numSpecs)
		wantSelected := make([]bool, numLines)

		for i := range numSpecs {
			s := rapid.IntRange(1, numLines).Draw(rt, "start")
			e := rapid.IntRange(1, numLines+5).Draw(rt, "end")
			specs[i] = blame.RangeSpec{
				StartKind: blame.AnchorLine,
				StartLine: s,
				EndKind:   blame.EndLine,
				EndLine:   e,
			}
			lo, hi := s, e
			if hi < lo {
				lo, hi = hi, lo
			}
			if hi > numLines {
				hi = numLines
			}
			for ln := lo - 1; ln < hi; ln++ {
				wantSelected[ln] = true
			}
		}

		got, err := blame.ResolveRanges(ctx, data, specs, blame.RangeResolveOptions{})
		if err != nil {
			rt.Fatalf("ResolveRanges failed: %v", err)
		}

		gotSelected := make([]bool, numLines)
		for i, r := range got {
			if r.Start < 0 || r.End > numLines || r.Start >= r.End {
				rt.Fatalf("invalid interval %d: %+v (numLines=%d)", i, r, numLines)
			}
			if i > 0 && got[i-1].End >= r.Start {
				rt.Fatalf("intervals %d (%+v) and %d (%+v) overlap or touch", i-1, got[i-1], i, r)
			}
			for ln := r.Start; ln < r.End; ln++ {
				if gotSelected[ln] {
					rt.Fatalf("line %d selected more than once", ln)
				}
				gotSelected[ln] = true
			}
		}

		for ln := range numLines {
			if gotSelected[ln] != wantSelected[ln] {
				rt.Fatalf("line %d: gotSelected=%v, wantSelected=%v (got=%v)", ln, gotSelected[ln], wantSelected[ln], got)
			}
		}
	})
}
