package stdlib_test

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestCompilerDialectSelectionAndPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-regex-profile-selection",
		"REQ-regex-compile-success",
		"REQ-regex-compile-endings",
		"REQ-regex-compile-live",
		"REQ-regex-compile-precedence",
		"REQ-regex-compile-limits",
		"REQ-regex-limits-enforcement",
		"REQ-regex-cancel",
		"REQ-regex-readonly",
		"REQ-grep-go-regexp",
	)
	ctx := context.Background()

	strict := stdlib.NewCompiler(stdlib.Options{})
	permissive := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})

	// Strict compiler accepts "" and DialectGo, and refuses BRE, ERE, PCRE2, and fixed.
	for _, d := range []regex.Dialect{"", regex.DialectGo} {
		if _, err := strict.Compile(ctx, "a+b", regex.CompileOptions{Dialect: d}); err != nil {
			t.Fatalf("strict.Compile(%q) = %v", d, err)
		}
	}
	for _, d := range []regex.Dialect{regex.DialectBRE, regex.DialectERE, regex.DialectPerl, regex.DialectFixed, "unknown"} {
		if _, err := strict.Compile(ctx, "a+b", regex.CompileOptions{Dialect: d}); !errors.Is(err, regex.ErrCapabilityUnavailable) {
			t.Fatalf("strict.Compile(%q) = %v, want ErrCapabilityUnavailable", d, err)
		}
	}

	// Permissive compiler translates POSIX ERE and BRE accurately, while still refusing PCRE2 and fixed.
	mERE, err := permissive.Compile(ctx, `^refs/heads/(.*)`, regex.CompileOptions{Dialect: regex.DialectERE})
	if err != nil {
		t.Fatalf("permissive.Compile(ERE) = %v", err)
	}
	resERE, err := mERE.Search(ctx, regex.Request{Subject: "refs/heads/main", MaxGroups: 2})
	if err != nil || !resERE.Matched || len(resERE.Groups) != 2 || resERE.Groups[1] != (regex.Span{Start: 11, End: 15, Matched: true}) {
		t.Fatalf("permissive ERE match = (%+v, %v)", resERE, err)
	}

	mBRE, err := permissive.Compile(ctx, `^refs/heads/\(.*\)`, regex.CompileOptions{Dialect: regex.DialectBRE})
	if err != nil {
		t.Fatalf("permissive.Compile(BRE) = %v", err)
	}
	resBRE, err := mBRE.Search(ctx, regex.Request{Subject: "refs/heads/topic", MaxGroups: 2})
	if err != nil || !resBRE.Matched || len(resBRE.Groups) != 2 || resBRE.Groups[1] != (regex.Span{Start: 11, End: 16, Matched: true}) {
		t.Fatalf("permissive BRE capture match = (%+v, %v)", resBRE, err)
	}

	// Unescaped ERE metacharacters `(`, `)`, `|`, `+`, `?`, `{`, `}` are literal in BRE.
	mBRELit, err := permissive.Compile(ctx, `(a|b)+?{1}`, regex.CompileOptions{Dialect: regex.DialectBRE})
	if err != nil {
		t.Fatalf("permissive.Compile(BRE literals) = %v", err)
	}
	if res, sErr := mBRELit.Search(ctx, regex.NewRequest("(a|b)+?{1}")); sErr != nil || !res.Matched {
		t.Fatalf("BRE literal match failed: (%+v, %v)", res, sErr)
	}
	if res, sErr := mBRELit.Search(ctx, regex.NewRequest("a")); sErr != nil || res.Matched {
		t.Fatalf("BRE literal falsely matched ERE alternation 'a': (%+v, %v)", res, sErr)
	}

	if _, err := permissive.Compile(ctx, "a+b", regex.CompileOptions{Dialect: regex.DialectPerl}); !errors.Is(err, regex.ErrCapabilityUnavailable) {
		t.Fatalf("permissive.Compile(PCRE2) = %v, want ErrCapabilityUnavailable", err)
	}

	// REQ-regex-compile-precedence: invalid limits, pattern byte bound, NUL, and syntax errors
	// must all be reported ahead of an already-cancelled context!
	cancCtx, cancel := context.WithCancel(ctx)
	cancel()

	// 1. Negative limit -> ErrInvalidPattern ahead of context.Canceled.
	_, err = strict.Compile(cancCtx, "abc", regex.CompileOptions{
		Limits: regex.Limits{MaxNesting: -5},
	})
	if !errors.Is(err, regex.ErrInvalidPattern) {
		t.Fatalf("negative limit on cancelled ctx = %v, want ErrInvalidPattern", err)
	}

	// 2. MaxPatternBytes -> ErrPatternTooCostly ahead of context.Canceled.
	_, err = strict.Compile(cancCtx, "abcdef", regex.CompileOptions{
		Origin: "test",
		Limits: regex.Limits{MaxPatternBytes: 4},
	})
	var costlyErr *regex.PatternTooCostlyError
	if !errors.Is(err, regex.ErrPatternTooCostly) || !errors.As(err, &costlyErr) || costlyErr.Limit != "pattern_bytes" || costlyErr.Observed != 6 || costlyErr.Bound != 4 {
		t.Fatalf("MaxPatternBytes on cancelled ctx = %v (%+v)", err, costlyErr)
	}

	// 3. Embedded NUL -> ErrInvalidPattern with exact byte Offset ahead of context.Canceled.
	_, err = strict.Compile(cancCtx, "ab\x00cd", regex.CompileOptions{Origin: "test"})
	var invErr *regex.InvalidPatternError
	if !errors.Is(err, regex.ErrInvalidPattern) || !errors.As(err, &invErr) || !invErr.HasOffset || invErr.Offset != 2 {
		t.Fatalf("embedded NUL on cancelled ctx = %v (%+v)", err, invErr)
	}

	// 4. Invalid UTF-8 -> ErrInvalidPattern with exact byte Offset ahead of context.Canceled.
	_, err = strict.Compile(cancCtx, "abc\xffdef", regex.CompileOptions{})
	if !errors.Is(err, regex.ErrInvalidPattern) || !errors.As(err, &invErr) || !invErr.HasOffset || invErr.Offset != 3 {
		t.Fatalf("invalid UTF-8 on cancelled ctx = %v (%+v)", err, invErr)
	}

	// 5. Syntax error -> ErrInvalidPattern ahead of context.Canceled.
	_, err = strict.Compile(cancCtx, "foo[unclosed", regex.CompileOptions{})
	if !errors.Is(err, regex.ErrInvalidPattern) {
		t.Fatalf("syntax error on cancelled ctx = %v, want ErrInvalidPattern", err)
	}

	// 6. Nesting limit -> ErrPatternTooCostly ahead of context.Canceled (including non-capturing groups
	// and >1000 nested groups exceeding Go syntax.Parse's internal height).
	_, err = strict.Compile(cancCtx, "(?:(?:(?:a)))", regex.CompileOptions{
		Limits: regex.Limits{MaxNesting: 2},
	})
	if !errors.Is(err, regex.ErrPatternTooCostly) || !errors.As(err, &costlyErr) || costlyErr.Limit != "nesting" || costlyErr.Observed != 3 {
		t.Fatalf("MaxNesting(2) on cancelled ctx = %v (%+v)", err, costlyErr)
	}

	deep1200 := strings.Repeat("(", 1200) + "a" + strings.Repeat(")", 1200)
	_, err = strict.Compile(cancCtx, deep1200, regex.CompileOptions{})
	if !errors.Is(err, regex.ErrPatternTooCostly) || !errors.As(err, &costlyErr) || costlyErr.Limit != "nesting" || costlyErr.Bound != 256 {
		t.Fatalf("deep1200 default MaxNesting = %v (%+v)", err, costlyErr)
	}

	// Literal parens in escapes, character classes, POSIX classes, and \Q...\E must NOT count toward group nesting.
	mLit, err := strict.Compile(ctx, `\(\(\([(][[:alpha:](]\Q(((\E(a)`, regex.CompileOptions{
		Limits: regex.Limits{MaxNesting: 1},
	})
	if err != nil || mLit == nil {
		t.Fatalf("literal parens falsely counted toward MaxNesting: %v", err)
	}

	// 7. Valid pattern on cancelled ctx -> context.Canceled.
	if _, err := strict.Compile(cancCtx, "abc", regex.CompileOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("valid pattern on cancelled ctx = %v, want context.Canceled", err)
	}
}

func TestMatcherFlagsLongestCapturesAndWrapRegexp(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-regex-provider",
		"REQ-regex-provider-capabilities",
		"REQ-regex-provider-unavailable",
		"REQ-regex-provider-lifecycle",
		"REQ-regex-provider-answer",
		"REQ-regex-match-success",
		"REQ-regex-match-endings",
		"REQ-regex-match-live",
		"REQ-regex-match-precedence",
		"REQ-grep-go-regexp",
	)
	ctx := context.Background()
	comp := stdlib.NewCompiler(stdlib.Options{})

	// Leftmost-longest selection (REQ-grep-go-regexp): "a|aa" on "aa" selects [0, 2].
	mLong, err := comp.Compile(ctx, "a|aa", regex.CompileOptions{})
	if err != nil {
		t.Fatalf("Compile(a|aa): %v", err)
	}
	resLong, err := mLong.Search(ctx, regex.NewRequest("aa"))
	if err != nil || !resLong.Matched || resLong.Range.Start != 0 || resLong.Range.End != 2 {
		t.Fatalf("Longest a|aa = (%+v, %v), want [0, 2]", resLong, err)
	}

	// Newline: false -> '.' matches '\n' and '^'/'$' match only whole-subject ends.
	mNoNL, err := comp.Compile(ctx, "^a.b$", regex.CompileOptions{Newline: false})
	if err != nil {
		t.Fatalf("Compile(Newline=false): %v", err)
	}
	if res, err := mNoNL.Search(ctx, regex.NewRequest("a\nb")); err != nil || !res.Matched {
		t.Fatalf("Newline=false '^a.b$' on 'a\\nb' = (%+v, %v), want match", res, err)
	}
	mAnchorNoNL, _ := comp.Compile(ctx, "^def$", regex.CompileOptions{Newline: false})
	if res, err := mAnchorNoNL.Search(ctx, regex.NewRequest("abc\ndef")); err != nil || res.Matched {
		t.Fatalf("Newline=false '^def$' on 'abc\\ndef' = (%+v, %v), want no match", res, err)
	}

	// Newline: true -> '.' excludes '\n' and '^'/'$' match line boundaries.
	mNL, err := comp.Compile(ctx, "^def$", regex.CompileOptions{Newline: true})
	if err != nil {
		t.Fatalf("Compile(Newline=true): %v", err)
	}
	if res, err := mNL.Search(ctx, regex.NewRequest("abc\ndef")); err != nil || !res.Matched || res.Range.Start != 4 || res.Range.End != 7 {
		t.Fatalf("Newline=true '^def$' on 'abc\\ndef' = (%+v, %v), want [4, 7]", res, err)
	}
	mDotNL, _ := comp.Compile(ctx, "a.b", regex.CompileOptions{Newline: true})
	if res, err := mDotNL.Search(ctx, regex.NewRequest("a\nb")); err != nil || res.Matched {
		t.Fatalf("Newline=true 'a.b' on 'a\\nb' = (%+v, %v), want no match", res, err)
	}

	// CaseInsensitive: true.
	mICase, err := comp.Compile(ctx, "hello", regex.CompileOptions{CaseInsensitive: true})
	if err != nil {
		t.Fatalf("Compile(CaseInsensitive=true): %v", err)
	}
	if res, err := mICase.Search(ctx, regex.NewRequest("xxHeLLoyy")); err != nil || !res.Matched || res.Range.Start != 2 || res.Range.End != 7 {
		t.Fatalf("CaseInsensitive match = (%+v, %v), want [2, 7]", res, err)
	}

	// MaxGroups modes: 0 (no Groups), 1 (Groups[0]), 2 (Groups[0..1]), -1 (all groups including non-participating).
	mGroups, err := comp.Compile(ctx, `(a)(b)?(c)`, regex.CompileOptions{})
	if err != nil {
		t.Fatalf("Compile(groups): %v", err)
	}
	res0, err := mGroups.Search(ctx, regex.Request{Subject: "ac", MaxGroups: 0})
	if err != nil || !res0.Matched || len(res0.Groups) != 0 || res0.Range != (regex.Span{Start: 0, End: 2, Matched: true}) {
		t.Fatalf("MaxGroups=0 = (%+v, %v)", res0, err)
	}
	res1, err := mGroups.Search(ctx, regex.Request{Subject: "ac", MaxGroups: 1})
	if err != nil || len(res1.Groups) != 1 || res1.Groups[0] != res1.Range {
		t.Fatalf("MaxGroups=1 = (%+v, %v)", res1, err)
	}
	res2, err := mGroups.Search(ctx, regex.Request{Subject: "ac", MaxGroups: 2})
	if err != nil || len(res2.Groups) != 2 || res2.Groups[1] != (regex.Span{Start: 0, End: 1, Matched: true}) {
		t.Fatalf("MaxGroups=2 = (%+v, %v)", res2, err)
	}
	resAll, err := mGroups.Search(ctx, regex.Request{Subject: "ac", MaxGroups: -1})
	if err != nil || len(resAll.Groups) != 4 || resAll.Groups[2].Matched || resAll.Groups[3] != (regex.Span{Start: 1, End: 2, Matched: true}) {
		t.Fatalf("MaxGroups=-1 = (%+v, %v)", resAll, err)
	}
	if err := regex.ValidateMatch(regex.Request{Subject: "ac", MaxGroups: -1}, mGroups.Capabilities(), resAll); err != nil {
		t.Fatalf("ValidateMatch(resAll) = %v", err)
	}

	// WrapRegexp and honest SubjectContext refusal.
	if stdlib.WrapRegexp(nil) != nil {
		t.Fatal("WrapRegexp(nil) must return nil")
	}
	wrapped := stdlib.WrapRegexp(regexp.MustCompile(`^bar`))
	if wrapped.Capabilities().SubjectContext {
		t.Fatal("WrapRegexp must declare SubjectContext=false")
	}
	for _, r := range []regex.Request{
		regex.NewIntervalRequest("foobar", 3, 6),
		{Subject: "bar", NotBOL: true},
		{Subject: "bar", NotEOL: true},
	} {
		if _, err := wrapped.Search(ctx, r); !errors.Is(err, regex.ErrCapabilityUnavailable) {
			t.Fatalf("WrapRegexp(%+v) = %v, want ErrCapabilityUnavailable", r, err)
		}
	}
}

func TestCompilerRapidProperties(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		comp := stdlib.NewCompiler(stdlib.Options{})
		lit := rapid.StringMatching(`[a-z]{1,6}`).Draw(rt, "lit")
		prefix := rapid.StringMatching(`[0-9]{0,5}`).Draw(rt, "prefix")
		suffix := rapid.StringMatching(`[0-9]{0,5}`).Draw(rt, "suffix")

		m, err := comp.Compile(ctx, "("+lit+")", regex.CompileOptions{})
		if err != nil {
			rt.Fatalf("Compile(%q): %v", lit, err)
		}
		subj := prefix + lit + suffix
		res, err := m.Search(ctx, regex.Request{Subject: subj, MaxGroups: -1})
		if err != nil || !res.Matched {
			rt.Fatalf("Search(%q in %q) = (%+v, %v)", lit, subj, res, err)
		}
		if err := regex.ValidateMatch(regex.Request{Subject: subj, MaxGroups: -1}, m.Capabilities(), res); err != nil {
			rt.Fatalf("ValidateMatch: %v", err)
		}
		if subj[res.Range.Start:res.Range.End] != lit || res.Groups[1] != res.Range {
			rt.Fatalf("unexpected match span %+v on %q", res, subj)
		}
	})
}

func TestPOSIXBREAndERETranslationAndCapabilities(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-regex-posix-dialect",
		"REQ-regex-posix-grammar",
		"REQ-regex-posix-escapes",
		"REQ-regex-posix-brackets",
		"REQ-regex-posix-newline",
		"REQ-regex-posix-anchors",
		"REQ-regex-posix-case",
		"REQ-regex-posix-selection",
		"REQ-regex-posix-errors",
		"REQ-regex-posix-repetition",
	)
	ctx := context.Background()
	comp := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
	cancCtx, cancel := context.WithCancel(ctx)
	cancel()

	// 1. BRE GNU operators \+, \?, \|, intervals \{m,n\}, \{,n\}, \{,\}, and position-sensitive ^, $, *.
	mBREOps, err := comp.Compile(ctx, `^\(\*a\+\|b\?\)c\{,2\}d\{,\}a$b$`, regex.CompileOptions{
		Dialect: regex.DialectBRE,
		Newline: true,
	})
	if err != nil {
		t.Fatalf("Compile(BRE operators): %v", err)
	}
	for _, okSubj := range []string{"*aaaca$b", "bccddda$b", "a$b"} {
		res, sErr := mBREOps.Search(ctx, regex.Request{Subject: okSubj, MaxGroups: 2})
		if sErr != nil || !res.Matched {
			t.Fatalf("BRE operators failed on %q: (%+v, %v)", okSubj, res, sErr)
		}
	}

	// 2. Literal backslash in POSIX brackets ([a\] and [\d]), single-byte [[.-.]], and Newline negated bracket excluding LF.
	mBracket, err := comp.Compile(ctx, `^[a\][\d][^x][[.a.]]-[z]$`, regex.CompileOptions{
		Dialect: regex.DialectBRE,
		Newline: true,
	})
	if err != nil {
		t.Fatalf("Compile(BRE bracket): %v", err)
	}
	if res, sErr := mBracket.Search(ctx, regex.NewRequest(`\\ya-z`)); sErr != nil || !res.Matched {
		t.Fatalf("BRE bracket literal '\\' failed: (%+v, %v)", res, sErr)
	}
	if res, sErr := mBracket.Search(ctx, regex.NewRequest(`a5ya-z`)); sErr != nil || res.Matched {
		t.Fatalf("POSIX [\\d] falsely matched digit '5': (%+v, %v)", res, sErr)
	}
	if res, sErr := mBracket.Search(ctx, regex.NewRequest("ad\na-z")); sErr != nil || res.Matched {
		t.Fatalf("REG_NEWLINE [^x] falsely matched '\\n': (%+v, %v)", res, sErr)
	}

	// 3. Valid POSIX backreferences (\1, or \2 inside open group 1) fail honestly
	// with ErrCapabilityUnavailable, whereas referencing an absent or still-open group
	// fails with ErrInvalidPattern, and GNU word-side anchors (\<, \>) and POSIX
	// subexpression selection succeed natively!
	for _, d := range []regex.Dialect{regex.DialectBRE, regex.DialectERE} {
		pat := `(a)\1`
		nestedClosedRef := `((a)\2)`
		nestedOpenRef := `((a)\1)`
		if d == regex.DialectBRE {
			pat = `\(a\)\1`
			nestedClosedRef = `\(\(a\)\2\)`
			nestedOpenRef = `\(\(a\)\1\)`
		}
		if _, err := comp.Compile(cancCtx, pat, regex.CompileOptions{Dialect: d}); !errors.Is(err, regex.ErrCapabilityUnavailable) {
			t.Fatalf("Compile(%s valid backref) = %v, want ErrCapabilityUnavailable", d, err)
		}
		if _, err := comp.Compile(cancCtx, nestedClosedRef, regex.CompileOptions{Dialect: d}); !errors.Is(err, regex.ErrCapabilityUnavailable) {
			t.Fatalf("Compile(%s nested completed group \\2) = %v, want ErrCapabilityUnavailable", d, err)
		}
		if _, err := comp.Compile(cancCtx, nestedOpenRef, regex.CompileOptions{Dialect: d}); !errors.Is(err, regex.ErrInvalidPattern) {
			t.Fatalf("Compile(%s still-open outer group \\1) = %v, want ErrInvalidPattern", d, err)
		}
		if _, err := comp.Compile(cancCtx, `\1`, regex.CompileOptions{Dialect: d}); !errors.Is(err, regex.ErrInvalidPattern) {
			t.Fatalf("Compile(%s absent backref) = %v, want ErrInvalidPattern", d, err)
		}
		mWS, wsErr := comp.Compile(ctx, `\<[ab][a-z]*\>`, regex.CompileOptions{Dialect: d, Newline: true})
		if wsErr != nil {
			t.Fatalf("Compile(%s word-side anchor): %v", d, wsErr)
		}
		if res, sErr := mWS.Search(ctx, regex.NewRequest("xxab bar")); sErr != nil || !res.Matched || res.Range != (regex.Span{Start: 5, End: 8, Matched: true}) {
			t.Fatalf("Search(%s \\<[ab][a-z]*\\>) = (%+v, %v), want [5, 8]", d, res, sErr)
		}
		if _, err := comp.Compile(cancCtx, "abc", regex.CompileOptions{Dialect: d, Locale: regex.LocaleUTF8}); !errors.Is(err, regex.ErrCapabilityUnavailable) {
			t.Fatalf("Compile(%s LocaleUTF8) = %v, want ErrCapabilityUnavailable", d, err)
		}
		if _, err := comp.Compile(cancCtx, "abc", regex.CompileOptions{Dialect: d, UTF8: true}); !errors.Is(err, regex.ErrCapabilityUnavailable) {
			t.Fatalf("Compile(%s UTF8:true) = %v, want ErrCapabilityUnavailable", d, err)
		}
	}

	// POSIX subexpression selection (REQ-regex-posix-selection):
	// (a|aa)(a?) on "aa" selects Group 1 = [0, 2] ("aa"), Group 2 = [2, 2] ("").
	mSub, err := comp.Compile(ctx, `(a|aa)(a?)`, regex.CompileOptions{Dialect: regex.DialectERE, Newline: true})
	if err != nil {
		t.Fatalf("Compile((a|aa)(a?)): %v", err)
	}
	resSub, err := mSub.Search(ctx, regex.Request{Subject: "aa", MaxGroups: -1})
	if err != nil || !resSub.Matched || len(resSub.Groups) != 3 ||
		resSub.Groups[1] != (regex.Span{Start: 0, End: 2, Matched: true}) ||
		resSub.Groups[2] != (regex.Span{Start: 2, End: 2, Matched: true}) {
		t.Fatalf("POSIX (a|aa)(a?) on 'aa' = (%+v, %v), want G1=[0,2], G2=[2,2]", resSub, err)
	}
	// Greedy preceding unparenthesized quantifier: .*(a+) on "xaa" keeps .*=[0,2], G1=[2,3].
	mGreedyPrefix, err := comp.Compile(ctx, `.*(a+)`, regex.CompileOptions{Dialect: regex.DialectERE, Newline: true})
	if err != nil {
		t.Fatalf("Compile(.*(a+)): %v", err)
	}
	resGP, err := mGreedyPrefix.Search(ctx, regex.Request{Subject: "xaa", MaxGroups: -1})
	if err != nil || !resGP.Matched || resGP.Groups[1] != (regex.Span{Start: 2, End: 3, Matched: true}) {
		t.Fatalf("POSIX .*(a+) on 'xaa' = (%+v, %v), want G1=[2,3]", resGP, err)
	}
	// Participating empty capture preferred over nonparticipating capture: |(a*) on "".
	mEmptyPart, err := comp.Compile(ctx, `|(a*)`, regex.CompileOptions{Dialect: regex.DialectERE, Newline: true})
	if err != nil {
		t.Fatalf("Compile(|(a*)): %v", err)
	}
	resEP, err := mEmptyPart.Search(ctx, regex.Request{Subject: "", MaxGroups: -1})
	if err != nil || !resEP.Matched || resEP.Groups[1] != (regex.Span{Start: 0, End: 0, Matched: true}) {
		t.Fatalf("POSIX |(a*) on '' = (%+v, %v), want participating G1=[0,0]", resEP, err)
	}
	// Repeated alternation group: (a|aa)* on "aa" selects single longest repetition G1=[0,2].
	mRepAlt, err := comp.Compile(ctx, `(a|aa)*`, regex.CompileOptions{Dialect: regex.DialectERE, Newline: true})
	if err != nil {
		t.Fatalf("Compile((a|aa)*): %v", err)
	}
	resRA, err := mRepAlt.Search(ctx, regex.Request{Subject: "aa", MaxGroups: -1})
	if err != nil || !resRA.Matched || resRA.Groups[1] != (regex.Span{Start: 0, End: 2, Matched: true}) {
		t.Fatalf("POSIX (a|aa)* on 'aa' = (%+v, %v), want G1=[0,2]", resRA, err)
	}
	// Multi-iteration repeated alternation: (a|aa)* on "aaa" maximizes Iteration 1 ([0,2]), leaving Iteration 2 = [2,3].
	resRA3, err := mRepAlt.Search(ctx, regex.Request{Subject: "aaa", MaxGroups: -1})
	if err != nil || !resRA3.Matched || resRA3.Groups[1] != (regex.Span{Start: 2, End: 3, Matched: true}) {
		t.Fatalf("POSIX (a|aa)* on 'aaa' = (%+v, %v), want G1=[2,3]", resRA3, err)
	}
	posixMultiIterCases := []struct {
		pattern string
		subject string
		wantG1  regex.Span
	}{
		{`(..|...)*`, "aaaaa", regex.Span{Start: 3, End: 5, Matched: true}},
		{`(a|aa){2}`, "aaa", regex.Span{Start: 2, End: 3, Matched: true}},
		{`(a?)*`, "", regex.Span{Start: 0, End: 0, Matched: true}},
		{`(a?)*`, "a", regex.Span{Start: 0, End: 1, Matched: true}},
		{`(a?)*(b?)`, "a", regex.Span{Start: 0, End: 1, Matched: true}},
		{`(a?){1,3}`, "a", regex.Span{Start: 0, End: 1, Matched: true}},
		{`(a*)*`, "a", regex.Span{Start: 0, End: 1, Matched: true}},
		{`(a*)*`, "aa", regex.Span{Start: 0, End: 2, Matched: true}},
		{`((a?)(b?))*`, "a", regex.Span{Start: 0, End: 1, Matched: true}},
		{`((a?)(b?))*`, "b", regex.Span{Start: 0, End: 1, Matched: true}},
	}
	for _, tc := range posixMultiIterCases {
		mCase, cErr := comp.Compile(ctx, tc.pattern, regex.CompileOptions{Dialect: regex.DialectERE, Newline: true})
		if cErr != nil {
			t.Fatalf("Compile(%q): %v", tc.pattern, cErr)
		}
		gotRes, sErr := mCase.Search(ctx, regex.Request{Subject: tc.subject, MaxGroups: -1})
		if sErr != nil || !gotRes.Matched || gotRes.Groups[1] != tc.wantG1 {
			t.Fatalf("POSIX %q on %q = (%+v, %v), want G1=%+v", tc.pattern, tc.subject, gotRes, sErr, tc.wantG1)
		}
	}

	// 4. Invalid BRE/ERE patterns report original Pattern and exact byte Offset ahead of cancelled ctx.
	invalidPOSIX := []struct {
		dialect    regex.Dialect
		pattern    string
		wantOffset int
	}{
		{regex.DialectBRE, `abc\(unclosed`, 3},
		{regex.DialectBRE, `abc\)unmatched`, 3},
		{regex.DialectBRE, `^\{1\}`, 1},
		{regex.DialectBRE, `a\{3,1\}`, 1},
		{regex.DialectBRE, `a**\+`, 2},
		{regex.DialectBRE, `abc\`, 3},
		{regex.DialectERE, `[[:alpha]`, 0},
		{regex.DialectERE, `[[.a]`, 0},
		{regex.DialectERE, `[[=a]`, 0},
		{regex.DialectERE, `[[:a:b:]]`, 1},
		{regex.DialectERE, `[a-c-e]`, 4},
		{regex.DialectERE, `[[:digit:]-z]`, 10},
		{regex.DialectERE, `[[=a=]-z]`, 6},
		{regex.DialectERE, `[[.space.]]`, 1},
		{regex.DialectERE, `a{32768}`, 1},
		{regex.DialectERE, `+abc`, 0},
	}
	for _, tc := range invalidPOSIX {
		_, err := comp.Compile(cancCtx, tc.pattern, regex.CompileOptions{Dialect: tc.dialect, Origin: "unit"})
		var invErr *regex.InvalidPatternError
		if !errors.Is(err, regex.ErrInvalidPattern) || !errors.As(err, &invErr) {
			t.Fatalf("Compile(%s, %q) = %v, want *InvalidPatternError", tc.dialect, tc.pattern, err)
		}
		if invErr.Pattern != tc.pattern || !invErr.HasOffset || invErr.Offset != tc.wantOffset {
			t.Fatalf("Compile(%s, %q) InvalidPatternError = (Pattern:%q, Offset:%d, HasOffset:%v), want Offset=%d",
				tc.dialect, tc.pattern, invErr.Pattern, invErr.Offset, invErr.HasOffset, tc.wantOffset)
		}
	}

	// 5. ERE unmatched ')' is literal, consecutive ERE quantifiers compose, BRE quantifiers after
	// non-^ anchors are literal, [[..]] / [[.].]] single-byte collating symbols work, POSIX '.'
	// excludes NUL, and C-locale CaseInsensitive folds ASCII A-Z <-> a-z only (before bracket negation).
	mUnmatchedClose, err := comp.Compile(ctx, `a)b+?`, regex.CompileOptions{Dialect: regex.DialectERE})
	if err != nil {
		t.Fatalf("Compile(ERE unmatched ')' + composed '+?'): %v", err)
	}
	if res, sErr := mUnmatchedClose.Search(ctx, regex.NewRequest("a)bb")); sErr != nil || !res.Matched || res.Range != (regex.Span{Start: 0, End: 4, Matched: true}) {
		t.Fatalf("ERE 'a)b+?' on 'a)bb' = (%+v, %v), want [0, 4]", res, sErr)
	}

	// Verify \b*, \B\+, \`\?, \'* directly as literal quantifiers after BRE anchors:
	for _, patSubj := range [][2]string{
		{`\b*a`, "w*a"},
		{`\B\+a`, "+a"},
		{"\\`\\?a", "?a"},
		{`a\'*`, "a"}, // literal '*' after \' end-of-subject cannot match anything, but MUST compile!
	} {
		mAQ, aqErr := comp.Compile(ctx, patSubj[0], regex.CompileOptions{Dialect: regex.DialectBRE})
		if aqErr != nil {
			t.Fatalf("Compile(BRE %q) failed: %v", patSubj[0], aqErr)
		}
		if patSubj[0] != `a\'*` {
			if res, sErr := mAQ.Search(ctx, regex.NewRequest(patSubj[1])); sErr != nil || !res.Matched {
				t.Fatalf("BRE %q failed on %q: (%+v, %v)", patSubj[0], patSubj[1], res, sErr)
			}
		}
	}

	mCollDotClose, err := comp.Compile(ctx, `^[[...]][[.].]]$`, regex.CompileOptions{Dialect: regex.DialectERE})
	if err != nil {
		t.Fatalf("Compile(^[[...]][[.].]]$) = %v", err)
	}
	if res, sErr := mCollDotClose.Search(ctx, regex.NewRequest(".]")); sErr != nil || !res.Matched {
		t.Fatalf("^[[...]][[.].]]$ on '.]' = (%+v, %v)", res, sErr)
	}

	for _, nl := range []bool{false, true} {
		mDot, dErr := comp.Compile(ctx, `^a.b$`, regex.CompileOptions{Dialect: regex.DialectERE, Newline: nl})
		if dErr != nil {
			t.Fatalf("Compile(^a.b$, Newline:%v): %v", nl, dErr)
		}
		if res, sErr := mDot.Search(ctx, regex.NewRequest("a\x00b")); sErr != nil || res.Matched {
			t.Fatalf("POSIX '.' falsely matched NUL (Newline=%v): (%+v, %v)", nl, res, sErr)
		}
	}

	mICase, err := comp.Compile(ctx, `^ksé[^a][[:lower:]][Z-a]$`, regex.CompileOptions{
		Dialect:         regex.DialectERE,
		CaseInsensitive: true,
	})
	if err != nil {
		t.Fatalf("Compile(C-locale CaseInsensitive): %v", err)
	}
	if res, sErr := mICase.Search(ctx, regex.NewRequest("KSéBZA")); sErr != nil || !res.Matched {
		t.Fatalf("C-locale CaseInsensitive positive match failed: (%+v, %v)", res, sErr)
	}
	for _, bad := range []string{"\u212ASéBZA", "K\u017FéBZA", "KSÉBZA", "KSéAZA", "KSéaZA"} {
		if res, sErr := mICase.Search(ctx, regex.NewRequest(bad)); sErr != nil || res.Matched {
			t.Fatalf("C-locale CaseInsensitive falsely matched %q: (%+v, %v)", bad, res, sErr)
		}
	}

	// 5b. C-locale byte semantics on POSIX dialects: Capabilities().UTF8 == false, arbitrary non-UTF-8
	// pattern bytes and unsigned-byte ranges, 1-byte '.' / repetition / bracket elements on multi-byte
	// UTF-8 sequences, and zero U+FFFD replacement collision on 0xff.
	if mICase.Capabilities().UTF8 {
		t.Fatal("POSIX C-locale matcher must report Capabilities().UTF8 == false")
	}
	mGoUTF8, err := comp.Compile(ctx, "abc", regex.CompileOptions{Dialect: regex.DialectGo})
	if err != nil || !mGoUTF8.Capabilities().UTF8 {
		t.Fatalf("DialectGo matcher Capabilities().UTF8 = %v, err = %v; want true", mGoUTF8.Capabilities().UTF8, err)
	}

	mRawBytes, err := comp.Compile(ctx, "^[\x80-\xff]+$", regex.CompileOptions{Dialect: regex.DialectERE})
	if err != nil {
		t.Fatalf("Compile(C-locale raw byte range [\\x80-\\xff]): %v", err)
	}
	if res, sErr := mRawBytes.Search(ctx, regex.NewRequest("\x80\xa9\xff")); sErr != nil || !res.Matched || res.Range != (regex.Span{Start: 0, End: 3, Matched: true}) {
		t.Fatalf("raw byte range match = (%+v, %v), want [0, 3]", res, sErr)
	}

	mByteRep, err := comp.Compile(ctx, "^é*$", regex.CompileOptions{Dialect: regex.DialectERE})
	if err != nil {
		t.Fatalf("Compile(^é*$): %v", err)
	}
	if res, sErr := mByteRep.Search(ctx, regex.NewRequest("\xc3")); sErr != nil || !res.Matched {
		t.Fatalf("C-locale '^é*$' failed on single byte 0xc3: (%+v, %v)", res, sErr)
	}
	if res, sErr := mByteRep.Search(ctx, regex.NewRequest("\xc3\xa9\xa9")); sErr != nil || !res.Matched {
		t.Fatalf("C-locale '^é*$' failed on '\\xc3\\xa9\\xa9': (%+v, %v)", res, sErr)
	}
	if res, sErr := mByteRep.Search(ctx, regex.NewRequest("éé")); sErr != nil || res.Matched {
		t.Fatalf("C-locale '^é*$' falsely matched 'éé' as UTF-8 rune: (%+v, %v)", res, sErr)
	}

	mSingleDot, _ := comp.Compile(ctx, "^.$", regex.CompileOptions{Dialect: regex.DialectERE})
	if res, sErr := mSingleDot.Search(ctx, regex.NewRequest("é")); sErr != nil || res.Matched {
		t.Fatalf("C-locale '^.$' falsely matched 2-byte 'é': (%+v, %v)", res, sErr)
	}
	mTwoDots, _ := comp.Compile(ctx, "^(..)$", regex.CompileOptions{Dialect: regex.DialectERE})
	if res, sErr := mTwoDots.Search(ctx, regex.Request{Subject: "é", MaxGroups: 2}); sErr != nil || !res.Matched || res.Groups[1] != (regex.Span{Start: 0, End: 2, Matched: true}) {
		t.Fatalf("C-locale '^(..)$' failed on 2-byte 'é': (%+v, %v)", res, sErr)
	}

	mFFFD, err := comp.Compile(ctx, "\xef\xbf\xbd", regex.CompileOptions{Dialect: regex.DialectERE})
	if err != nil {
		t.Fatalf("Compile(U+FFFD bytes): %v", err)
	}
	if res, sErr := mFFFD.Search(ctx, regex.NewRequest("\xff")); sErr != nil || res.Matched {
		t.Fatalf("C-locale '\\xef\\xbf\\xbd' falsely matched invalid UTF-8 byte '\\xff': (%+v, %v)", res, sErr)
	}

	// 6. Rapid property: any printable string quoted with BRE escaping matches itself and only itself at exact span.
	rapid.Check(t, func(rt *rapid.T) {
		needle := rapid.StringMatching(`[a-zA-Z0-9()|+?{}\[\].*^$\\]{1,12}`).Draw(rt, "needle")
		var quoted strings.Builder
		for i := 0; i < len(needle); i++ {
			switch needle[i] {
			case '*', '\\', '[', '.', '^', '$':
				quoted.WriteByte('\\')
			}
			quoted.WriteByte(needle[i])
		}
		m, cErr := comp.Compile(ctx, quoted.String(), regex.CompileOptions{Dialect: regex.DialectBRE})
		if cErr != nil {
			rt.Fatalf("Compile(BRE quoted %q -> %q): %v", needle, quoted.String(), cErr)
		}
		subj := "<<" + needle + ">>"
		res, sErr := m.Search(ctx, regex.NewRequest(subj))
		if sErr != nil || !res.Matched || res.Range != (regex.Span{Start: 2, End: 2 + len(needle), Matched: true}) {
			rt.Fatalf("BRE quoted match on %q = (%+v, %v)", subj, res, sErr)
		}
	})
}
