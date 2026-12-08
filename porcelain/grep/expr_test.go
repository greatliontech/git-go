package grep_test

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/grep"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestExprPrecedenceColumnsWordOnlyMatchingAndCapabilities(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-grep-engines",
		"REQ-grep-construct",
		"REQ-grep-predicate-boolean",
		"REQ-grep-predicate-ranges",
		"REQ-grep-unavailable-ranges",
		"REQ-grep-fixed",
		"REQ-grep-go-regexp",
		"REQ-grep-word",
		"REQ-grep-perl",
		"REQ-grep-pattern-lines",
		"REQ-grep-native-nul",
		"REQ-grep-expression",
		"REQ-grep-column",
		"REQ-grep-ranges",
		"REQ-grep-empty-range",
	)
	ctx := context.Background()

	// 1. Clause precedence: NOT > AND > OR.
	// "!a && b || c" means "(NOT a AND b) OR c", NOT "NOT (a AND (b OR c))".
	expr, err := grep.BuildClauseExpr([]grep.Clause{
		{Kind: grep.ClauseNot},
		{Kind: grep.ClauseAtom, Atom: grep.Atom{Pattern: "a"}},
		{Kind: grep.ClauseAnd},
		{Kind: grep.ClauseAtom, Atom: grep.Atom{Pattern: "b"}},
		{Kind: grep.ClauseOr},
		{Kind: grep.ClauseAtom, Atom: grep.Atom{Pattern: "c"}},
	})
	if err != nil {
		t.Fatalf("BuildClauseExpr: %v", err)
	}
	res, err := searchSingleBlob(t, "ab\nb\nac\na\n", func(o *grep.Options) {
		o.Dialect = regex.DialectFixed
		o.Expr = expr
	})
	if err != nil {
		t.Fatalf("Search(precedence): %v", err)
	}
	if len(res.Files) != 1 || res.Files[0].SelectedLineCount != 2 ||
		res.Files[0].Lines[0].Line != 2 || res.Files[0].Lines[1].Line != 3 {
		t.Fatalf("unexpected precedence matches: %+v", res.Files)
	}

	// Malformed clause lists reject with ErrInvalidPattern.
	for _, bad := range [][]grep.Clause{
		{},
		{{Kind: grep.ClauseNot}},
		{{Kind: grep.ClauseAtom, Atom: grep.Atom{Pattern: "a"}}, {Kind: grep.ClauseAnd}},
		{{Kind: grep.ClauseAtom, Atom: grep.Atom{Pattern: "a"}}, {Kind: grep.ClauseOr}},
		{{Kind: grep.ClauseOpenParen}, {Kind: grep.ClauseCloseParen}},
		{{Kind: grep.ClauseOpenParen}, {Kind: grep.ClauseAtom, Atom: grep.Atom{Pattern: "a"}}},
		{{Kind: grep.ClauseAtom, Atom: grep.Atom{Pattern: "a"}}, {Kind: grep.ClauseCloseParen}},
	} {
		if _, bErr := grep.BuildClauseExpr(bad); !errors.Is(bErr, grep.ErrInvalidPattern) {
			t.Fatalf("BuildClauseExpr(%+v) = %v, want ErrInvalidPattern", bad, bErr)
		}
	}

	// 2. Multi-line pattern splitting (REQ-grep-pattern-lines): "a\n\nb" has an empty alternative matching every line;
	// PatternsExpr(nil) returns nil (rejected by ValidateOptions).
	if grep.PatternsExpr(nil, regex.DialectFixed, "") != nil {
		t.Fatal("PatternsExpr(nil) must return nil")
	}
	resSplit, err := searchSingleBlob(t, "first\nsecond\n", func(o *grep.Options) {
		o.Dialect = regex.DialectFixed
		o.Expr = grep.Atom{Pattern: "nomatch\n\nalso-nomatch"}
	})
	if err != nil || len(resSplit.Files) != 1 || resSplit.Files[0].SelectedLineCount != 2 {
		t.Fatalf("multi-line pattern empty branch = (%+v, %v)", resSplit, err)
	}

	// 3. REQ-grep-native-nul: core fixed accepts NUL; NativeCompatibility fixed/BRE/ERE rejects NUL; Perl provider receives NUL.
	resNULCore, err := searchSingleBlob(t, "xxa\x00byy\n", func(o *grep.Options) {
		o.Dialect = regex.DialectFixed
		o.Binary = grep.BinaryText
		o.Expr = grep.Atom{Pattern: "a\x00b"}
	})
	if err != nil || len(resNULCore.Files) != 1 || resNULCore.Files[0].Lines[0].Column != 3 {
		t.Fatalf("core fixed NUL match = (%+v, %v)", resNULCore, err)
	}
	_, err = searchSingleBlob(t, "xxa\x00byy\n", func(o *grep.Options) {
		o.Dialect = regex.DialectFixed
		o.NativeCompatibility = true
		o.Expr = grep.Atom{Pattern: "a\x00b"}
	})
	if !errors.Is(err, grep.ErrInvalidPattern) {
		t.Fatalf("NativeCompatibility fixed NUL = %v, want ErrInvalidPattern", err)
	}
	var perlNULPat string
	_, err = searchSingleBlob(t, "xxa\x00byy\n", func(o *grep.Options) {
		o.Dialect = regex.DialectPerl
		o.NativeCompatibility = true
		o.Binary = grep.BinaryText
		o.Expr = grep.Atom{Pattern: "a\x00b"}
		o.Compiler = regex.CompilerFunc(func(_ context.Context, pat string, _ regex.CompileOptions) (regex.Matcher, error) {
			perlNULPat = pat
			return regex.NewFixedCompiler().Compile(ctx, pat, regex.CompileOptions{Dialect: regex.DialectFixed})
		})
	})
	if err != nil || perlNULPat != "a\x00b" {
		t.Fatalf("NativeCompatibility DialectPerl NUL = (%q, %v), want (%q, nil)", perlNULPat, err, "a\x00b")
	}

	// 4. REQ-grep-perl: selecting DialectPerl without a Perl Compiler (nil or typed-nil) fails as ErrCapabilityUnavailable (never interpreted as Go RE2!).
	for _, tc := range []struct {
		name string
		comp regex.Compiler
	}{
		{"nil", nil},
		{"typed-nil", regex.CompilerFunc(nil)},
	} {
		_, err = searchSingleBlob(t, "ab\n", func(o *grep.Options) {
			o.Dialect = regex.DialectPerl
			o.Compiler = tc.comp
			o.Expr = grep.Atom{Pattern: "a(?=b)"}
		})
		if !errors.Is(err, regex.ErrCapabilityUnavailable) {
			t.Fatalf("DialectPerl(%s) without provider = %v, want ErrCapabilityUnavailable", tc.name, err)
		}
	}

	// Negative RegexLimits under DialectPerl with Compiler==nil and pre-cancelled ctx fails as ErrInvalidPattern first.
	limitStore := newMemObjectStore(object.SHA1)
	limitBlob := limitStore.putBlob(t, []byte("a+b\n"))
	limitTree := limitStore.putTree(t, treeEntrySpec{name: "x.txt", mode: object.ModeRegular, target: limitBlob})
	limitSource := grep.Source{Kind: grep.SourceTree, Trees: []grep.TreeOperand{{Tree: limitTree, Name: "HEAD"}}}

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	negLimitOpts := grep.DefaultOptions()
	negLimitOpts.Source = limitSource
	negLimitOpts.Dialect = regex.DialectPerl
	negLimitOpts.RegexLimits = regex.Limits{MaxMatchSteps: -1}
	negLimitOpts.Expr = grep.Atom{Pattern: "ab"}
	if _, nErr := grep.Search(cancelledCtx, negLimitOpts); !errors.Is(nErr, grep.ErrInvalidPattern) {
		t.Fatalf("negative RegexLimits under DialectPerl = %v, want ErrInvalidPattern ahead of capability/cancel", nErr)
	}

	// Search(DialectPerl) forwards pattern, Newline=true, UTF8/Locale matching effective locale,
	// CaseInsensitive, Origin, and zero/partial RegexLimits untouched to the Perl Compiler.
	for _, tc := range []struct {
		name     string
		locale   regex.Locale
		ci       bool
		limits   regex.Limits
		wantUTF8 bool
		wantLoc  regex.Locale
	}{
		{name: "empty-locale", locale: "", ci: false, limits: regex.Limits{}, wantUTF8: false, wantLoc: regex.LocaleC},
		{name: "posix-locale", locale: "POSIX", ci: false, limits: regex.Limits{}, wantUTF8: false, wantLoc: "POSIX"},
		{name: "raw-utf8-locale", locale: "UTF-8", ci: false, limits: regex.Limits{}, wantUTF8: true, wantLoc: "UTF-8"},
		{name: "utf8-zero-limits", locale: regex.LocaleUTF8, ci: false, limits: regex.Limits{}, wantUTF8: true, wantLoc: regex.LocaleUTF8},
		{name: "utf8-ci-partial-limits", locale: regex.LocaleUTF8, ci: true, limits: regex.Limits{MaxMatchSteps: 42}, wantUTF8: true, wantLoc: regex.LocaleUTF8},
		{name: "c-locale", locale: regex.LocaleC, ci: true, limits: regex.Limits{MaxMatchSteps: 7}, wantUTF8: false, wantLoc: regex.LocaleC},
	} {
		var seenPat string
		var seenOpts regex.CompileOptions
		_, sErr := searchSingleBlob(t, "ab\n", func(o *grep.Options) {
			o.Dialect = regex.DialectPerl
			o.Locale = tc.locale
			o.CaseInsensitive = tc.ci
			o.RegexLimits = tc.limits
			o.Expr = grep.Atom{Pattern: "a+b", Origin: tc.name}
			o.Compiler = regex.CompilerFunc(func(_ context.Context, pat string, cOpts regex.CompileOptions) (regex.Matcher, error) {
				seenPat = pat
				seenOpts = cOpts
				return regex.NewFixedCompiler().Compile(ctx, "ab", regex.CompileOptions{Dialect: regex.DialectFixed})
			})
		})
		if sErr != nil {
			t.Fatalf("Search(DialectPerl %s): %v", tc.name, sErr)
		}
		if seenPat != "a+b" || seenOpts.Dialect != regex.DialectPerl || !seenOpts.Newline ||
			seenOpts.UTF8 != tc.wantUTF8 || seenOpts.Locale != tc.wantLoc ||
			seenOpts.CaseInsensitive != tc.ci || seenOpts.Origin != tc.name || seenOpts.Limits != tc.limits {
			t.Fatalf("Search(DialectPerl %s) forwarded (%q, %+v), want UTF8=%v Locale=%q CI=%v Limits=%+v",
				tc.name, seenPat, seenOpts, tc.wantUTF8, tc.wantLoc, tc.ci, tc.limits)
		}
	}

	// SearchCompatible with DialectPerl delegates directly to the Perl Compiler with identical options.
	var compatPerlPat string
	var compatPerlOpts regex.CompileOptions
	compatPerl := grep.DefaultCompatibleOptions()
	compatPerl.Source = limitSource
	compatPerl.Dialect = regex.DialectPerl
	compatPerl.Locale = regex.LocaleUTF8
	compatPerl.RegexLimits = regex.Limits{MaxMatchSteps: 19}
	compatPerl.Expr = grep.Atom{Pattern: "a(?=b)", Origin: "compat-perl"}
	compatPerl.Compiler = regex.CompilerFunc(func(_ context.Context, pat string, cOpts regex.CompileOptions) (regex.Matcher, error) {
		compatPerlPat = pat
		compatPerlOpts = cOpts
		return regex.NewFixedCompiler().Compile(ctx, "a+b", regex.CompileOptions{Dialect: regex.DialectFixed})
	})
	if _, cErr := grep.SearchCompatible(ctx, compatPerl); cErr != nil {
		t.Fatalf("SearchCompatible(DialectPerl): %v", cErr)
	}
	if compatPerlPat != "a(?=b)" || compatPerlOpts.Dialect != regex.DialectPerl || !compatPerlOpts.Newline ||
		!compatPerlOpts.UTF8 || compatPerlOpts.Locale != regex.LocaleUTF8 || compatPerlOpts.Limits.MaxMatchSteps != 19 {
		t.Fatalf("SearchCompatible(DialectPerl) forwarded (%q, %+v)", compatPerlPat, compatPerlOpts)
	}

	// Non-Perl dialects (DialectFixed, DialectBRE, DialectERE) route directly to their own
	// dialect without silently rewriting patterns or rerouting to DialectPerl.
	for _, d := range []regex.Dialect{regex.DialectFixed, regex.DialectBRE, regex.DialectERE} {
		var gotDialect regex.Dialect
		var gotPat string
		_, dErr := searchSingleBlob(t, "plain\n", func(o *grep.Options) {
			o.Dialect = d
			o.Expr = grep.Atom{Pattern: "plain"}
			o.Compiler = regex.CompilerFunc(func(_ context.Context, pat string, cOpts regex.CompileOptions) (regex.Matcher, error) {
				gotDialect = cOpts.Dialect
				gotPat = pat
				return regex.NewFixedCompiler().Compile(ctx, pat, regex.CompileOptions{Dialect: regex.DialectFixed})
			})
		})
		if dErr != nil || gotDialect != d || gotPat != "plain" {
			t.Fatalf("direct dialect routing(%s) = (%q, %q, %v), want (%q, %q, nil)", d, gotDialect, gotPat, dErr, d, "plain")
		}
	}

	// Shipped DialectGo and DialectFixed fall back to shipped providers when a POSIX-only Compiler declines DialectGo/DialectFixed!
	posixOnly := regex.NewRouter(map[regex.Dialect]regex.Compiler{
		regex.DialectERE: stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true}),
	}, nil)
	resGoWithPOSIX, err := searchSingleBlob(t, "hello\n", func(o *grep.Options) {
		o.Dialect = regex.DialectGo
		o.Compiler = posixOnly
		o.Expr = grep.Atom{Pattern: "hel+o"}
	})
	if err != nil || len(resGoWithPOSIX.Files) != 1 {
		t.Fatalf("DialectGo with POSIX-only Compiler = (%+v, %v), want shipped RE2 fallback", resGoWithPOSIX, err)
	}

	// 5. REQ-grep-word: longest match checked at each start without retrying shorter branch;
	// after failure advances to next position following a non-word byte with NotBOL.
	posixComp := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
	resWord1, err := searchSingleBlob(t, "a-bc\n", func(o *grep.Options) {
		o.Dialect = regex.DialectERE
		o.Compiler = posixComp
		o.WordRegexp = true
		o.Expr = grep.Atom{Pattern: "a|a-b"}
	})
	if err != nil || len(resWord1.Files) != 0 {
		t.Fatalf("word-bounded 'a|a-b' on 'a-bc' = (%+v, %v), want no match", resWord1.Files, err)
	}
	resWord2, err := searchSingleBlob(t, "foobar foo\n", func(o *grep.Options) {
		o.Dialect = regex.DialectERE
		o.Compiler = posixComp
		o.WordRegexp = true
		o.Expr = grep.Atom{Pattern: "^foo"}
	})
	if err != nil || len(resWord2.Files) != 0 {
		t.Fatalf("word-bounded '^foo' on 'foobar foo' falsely treated retry as BOL: %+v", resWord2.Files)
	}
	resWord3, err := searchSingleBlob(t, "foobar foo\n", func(o *grep.Options) {
		o.Dialect = regex.DialectERE
		o.Compiler = posixComp
		o.WordRegexp = true
		o.Expr = grep.Atom{Pattern: "foo"}
	})
	if err != nil || len(resWord3.Files) != 1 || resWord3.Files[0].Lines[0].Column != 8 {
		t.Fatalf("word-bounded 'foo' on 'foobar foo' = (%+v, %v), want column 8", resWord3.Files, err)
	}

	// 6. REQ-grep-column: NOT swaps (col, icol), non-short-circuiting AND/OR, Invert picks icol, and column 1 when none matched.
	// Line: "xxb_a": Or(Atom("a") [start 4], Atom("b") [start 2]) -> non-short-circuiting OR records least start 2 -> column 3!
	resColOr, err := searchSingleBlob(t, "xxb_a\n", func(o *grep.Options) {
		o.Dialect = regex.DialectFixed
		o.WantColumn = true
		o.Expr = grep.Or{Left: grep.Atom{Pattern: "a"}, Right: grep.Atom{Pattern: "b"}}
	})
	if err != nil || resColOr.Files[0].Lines[0].Column != 3 {
		t.Fatalf("non-short-circuit OR column = (%+v, %v), want 3", resColOr.Files, err)
	}
	// Invert on Not(Atom("b")) over "xxb": Atom("b") hits at index 2 -> under Not, icol=2, Not=false -> Invert flips to true and picks icol=2 -> column 3!
	resColInvNot, err := searchSingleBlob(t, "xxb\n", func(o *grep.Options) {
		o.Dialect = regex.DialectFixed
		o.WantColumn = true
		o.Invert = true
		o.Expr = grep.Not{Child: grep.Atom{Pattern: "b"}}
	})
	if err != nil || resColInvNot.Files[0].Lines[0].Column != 3 {
		t.Fatalf("Invert(Not(b)) column = (%+v, %v), want 3", resColInvNot.Files, err)
	}
	// Invert on Atom("absent") over "hello": no atom matched -> column 1!
	resColInvNone, err := searchSingleBlob(t, "hello\n", func(o *grep.Options) {
		o.Dialect = regex.DialectFixed
		o.WantColumn = true
		o.Invert = true
		o.Expr = grep.Atom{Pattern: "absent"}
	})
	if err != nil || resColInvNone.Files[0].Lines[0].Column != 1 {
		t.Fatalf("Invert(no atom hit) column = (%+v, %v), want 1", resColInvNone.Files, err)
	}

	// 7. REQ-grep-ranges & REQ-grep-empty-range: longest extent at equal start, NotBOL suffix rematch, and stop at first zero-width match!
	resRanges, err := searchSingleBlob(t, "aaaa\n", func(o *grep.Options) {
		o.Dialect = regex.DialectFixed
		o.OnlyMatching = true
		o.Expr = grep.Or{Left: grep.Atom{Pattern: "a"}, Right: grep.Atom{Pattern: "aa"}}
	})
	if err != nil || len(resRanges.Files[0].Lines[0].Ranges) != 2 ||
		resRanges.Files[0].Lines[0].Ranges[0] != (grep.ByteRange{Start: 0, End: 2}) ||
		resRanges.Files[0].Lines[0].Ranges[1] != (grep.ByteRange{Start: 2, End: 4}) {
		t.Fatalf("longest tie-break ranges = %+v", resRanges.Files[0].Lines[0].Ranges)
	}
	// Zero-width stop: pattern "b*" on "aba\nba\n":
	// On line 1 ("aba"): at offset 0, "b*" matches [0, 0] (zero-width) -> stops immediately on line 1 with 0 ranges!
	// On line 2 ("ba"): at offset 0, "b*" matches [0, 1] ("b"), then suffix "a" matches [0, 0] -> stops with 1 range [0, 1]!
	resZeroStop, err := searchSingleBlob(t, "aba\nba\n", func(o *grep.Options) {
		o.Dialect = regex.DialectERE
		o.Compiler = posixComp
		o.OnlyMatching = true
		o.Expr = grep.Atom{Pattern: "b*"}
	})
	if err != nil || len(resZeroStop.Files) != 1 || len(resZeroStop.Files[0].Lines) != 2 {
		t.Fatalf("zero-width stop search = (%+v, %v)", resZeroStop, err)
	}
	if len(resZeroStop.Files[0].Lines[0].Ranges) != 0 {
		t.Fatalf("line 1 ('aba') should stop at initial zero-width match with 0 ranges, got %+v", resZeroStop.Files[0].Lines[0].Ranges)
	}
	if len(resZeroStop.Files[0].Lines[1].Ranges) != 1 || resZeroStop.Files[0].Lines[1].Ranges[0] != (grep.ByteRange{Start: 0, End: 1}) {
		t.Fatalf("line 2 ('ba') ranges = %+v, want [{0 1}]", resZeroStop.Files[0].Lines[1].Ranges)
	}

	// 8. Boolean-only predicates (REQ-grep-predicate-boolean, REQ-grep-predicate-ranges, REQ-grep-unavailable-ranges).
	boolMatcher := regex.NewBooleanMatcher(true, func(_ context.Context, subject string) (bool, error) {
		return strings.Contains(subject, "magic"), nil
	})
	resBool, err := searchSingleBlob(t, "plain\nhas magic here\n", func(o *grep.Options) {
		o.Expr = grep.Atom{Matcher: boolMatcher}
	})
	if err != nil || len(resBool.Files) != 1 || resBool.Files[0].SelectedLineCount != 1 {
		t.Fatalf("boolean-only predicate search = (%+v, %v)", resBool, err)
	}
	lrBool := resBool.Files[0].Lines[0]
	if !lrBool.RangesUnavailable || lrBool.HasColumn || len(lrBool.Ranges) != 0 {
		t.Fatalf("boolean-only LineResult must mark RangesUnavailable=true and HasColumn=false: %+v", lrBool)
	}
	for _, configure := range []func(*grep.Options){
		func(o *grep.Options) { o.WordRegexp = true },
		func(o *grep.Options) { o.OnlyMatching = true },
		func(o *grep.Options) { o.WantColumn = true },
	} {
		_, capErr := searchSingleBlob(t, "magic\n", func(o *grep.Options) {
			o.Expr = grep.Atom{Matcher: boolMatcher}
			configure(o)
		})
		if !errors.Is(capErr, regex.ErrCapabilityUnavailable) {
			t.Fatalf("boolean-only matcher with range-dependent option = %v, want ErrCapabilityUnavailable", capErr)
		}
	}

	// WrapRegexp (Ranges=true, SubjectContext=false): supports line search + column, refuses WordRegexp and OnlyMatching.
	wrapM := stdlib.WrapRegexp(regexp.MustCompile("magic"))
	resWrap, err := searchSingleBlob(t, "xxmagic\n", func(o *grep.Options) {
		o.WantColumn = true
		o.Expr = grep.Atom{Matcher: wrapM}
	})
	if err != nil || resWrap.Files[0].Lines[0].Column != 3 || !resWrap.Files[0].Lines[0].RangesUnavailable {
		t.Fatalf("WrapRegexp column search = (%+v, %v)", resWrap, err)
	}
	if _, err := searchSingleBlob(t, "xxmagic\n", func(o *grep.Options) {
		o.OnlyMatching = true
		o.Expr = grep.Atom{Matcher: wrapM}
	}); !errors.Is(err, regex.ErrCapabilityUnavailable) {
		t.Fatalf("WrapRegexp OnlyMatching = %v, want ErrCapabilityUnavailable", err)
	}
	_ = ctx
}

func TestBooleanExpressionTruthTableRapid(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		hasA := rapid.Bool().Draw(rt, "hasA")
		hasB := rapid.Bool().Draw(rt, "hasB")
		hasC := rapid.Bool().Draw(rt, "hasC")
		invert := rapid.Bool().Draw(rt, "invert")

		var parts []string
		if hasA {
			parts = append(parts, "alpha")
		}
		if hasB {
			parts = append(parts, "beta")
		}
		if hasC {
			parts = append(parts, "gamma")
		}
		line := strings.Join(parts, " ") + "\n"

		// Expression: (alpha AND NOT beta) OR gamma
		expr := grep.Or{
			Left: grep.And{
				Left:  grep.Atom{Pattern: "alpha"},
				Right: grep.Not{Child: grep.Atom{Pattern: "beta"}},
			},
			Right: grep.Atom{Pattern: "gamma"},
		}
		res, err := searchSingleBlob(rt, line, func(o *grep.Options) {
			o.Dialect = regex.DialectFixed
			o.Invert = invert
			o.Expr = expr
		})
		if err != nil {
			rt.Fatalf("Search: %v", err)
		}

		want := (hasA && !hasB) || hasC
		if invert {
			want = !want
		}
		got := len(res.Files) == 1 && res.Files[0].Matched
		if got != want {
			rt.Fatalf("line=%q invert=%v: got %v, want %v", line, invert, got, want)
		}
	})
}
