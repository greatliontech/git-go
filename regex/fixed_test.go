package regex_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestFixedCompilerCapabilitiesPrecedenceAndCaseFolding(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-regex-provider",
		"REQ-regex-provider-capabilities",
		"REQ-regex-provider-unavailable",
		"REQ-regex-provider-context",
		"REQ-regex-provider-slicing",
		"REQ-regex-provider-lifecycle",
		"REQ-regex-provider-answer",
		"REQ-regex-posix-case",
		"REQ-regex-inputs",
		"REQ-regex-compile-success",
		"REQ-regex-compile-endings",
		"REQ-regex-compile-live",
		"REQ-regex-compile-precedence",
		"REQ-regex-compile-limits",
		"REQ-regex-match-success",
		"REQ-regex-match-endings",
		"REQ-regex-match-live",
		"REQ-regex-match-precedence",
		"REQ-regex-cancel",
		"REQ-regex-readonly",
		"REQ-grep-fixed",
	)
	ctx := context.Background()
	comp := regex.NewFixedCompiler()

	// Dialect check: "" and DialectFixed accepted; others refused.
	for _, d := range []regex.Dialect{regex.DialectERE, regex.DialectBRE, regex.DialectPerl, regex.DialectGo} {
		if _, err := comp.Compile(ctx, "abc", regex.CompileOptions{Dialect: d}); !errors.Is(err, regex.ErrCapabilityUnavailable) {
			t.Fatalf("FixedCompiler(%q) = %v, want ErrCapabilityUnavailable", d, err)
		}
	}

	// Precedence on already-cancelled context: negative limits, pattern_bytes, and unsupported locale precede ctx.Err().
	cancCtx, cancel := context.WithCancel(ctx)
	cancel()

	if _, err := comp.Compile(cancCtx, "abc", regex.CompileOptions{
		Limits: regex.Limits{MaxMatchSteps: -1},
	}); !errors.Is(err, regex.ErrInvalidPattern) {
		t.Fatalf("negative limit on cancelled ctx = %v, want ErrInvalidPattern", err)
	}
	if _, err := comp.Compile(cancCtx, "abcdef", regex.CompileOptions{
		Limits: regex.Limits{MaxPatternBytes: 3},
	}); !errors.Is(err, regex.ErrPatternTooCostly) {
		t.Fatalf("MaxPatternBytes on cancelled ctx = %v, want ErrPatternTooCostly", err)
	}
	if _, err := comp.Compile(cancCtx, "abc", regex.CompileOptions{
		CaseInsensitive: true,
		Locale:          "tr_TR.UTF-8",
	}); !errors.Is(err, regex.ErrCapabilityUnavailable) {
		t.Fatalf("unsupported locale on cancelled ctx = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := comp.Compile(cancCtx, "abc", regex.CompileOptions{
		CaseInsensitive: true,
		Locale:          regex.LocaleUTF8,
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("valid LocaleUTF8 compile on cancelled ctx = %v, want context.Canceled", err)
	}
	if _, err := comp.Compile(cancCtx, "abc", regex.CompileOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("valid fixed compile on cancelled ctx = %v, want context.Canceled", err)
	}

	// Exact bytes including NUL and regex metacharacters (`\E`, `.*`, `[a-z]`).
	needle := "a\\E.*\x00[z]"
	mExact, err := regex.CompileFixed(needle, regex.CompileOptions{})
	if err != nil {
		t.Fatalf("CompileFixed: %v", err)
	}
	caps := mExact.Capabilities()
	if !caps.Ranges || caps.Captures || !caps.SubjectContext || caps.UTF8 || !caps.ConcurrentSafe {
		t.Fatalf("unexpected fixed capabilities: %+v", caps)
	}

	subj := "xx" + needle + "yy" + needle
	// Full subject match finds first occurrence at [2, 2+len(needle)].
	res1, err := mExact.Search(ctx, regex.NewRequest(subj))
	if err != nil || !res1.Matched || res1.Range.Start != 2 || res1.Range.End != 2+len(needle) {
		t.Fatalf("exact fixed search = (%+v, %v)", res1, err)
	}
	// Regex-metacharacter expansion must NOT happen (`a\E.` does NOT match `ab`).
	if resNo, err := mExact.Search(ctx, regex.NewRequest("xxab\x00[z]")); err != nil || resNo.Matched {
		t.Fatalf("fixed matcher falsely treated syntax as regex: (%+v, %v)", resNo, err)
	}

	// Sub-interval search [3, len(subj)] skips first occurrence and returns Subject-relative offsets of second occurrence!
	subReq := regex.NewIntervalRequest(subj, 3, len(subj))
	subReq.NotBOL = true
	subReq.NotEOL = true
	res2, err := mExact.Search(ctx, subReq)
	wantStart := 2 + len(needle) + 2
	if err != nil || !res2.Matched || res2.Range.Start != wantStart || res2.Range.End != wantStart+len(needle) {
		t.Fatalf("sub-interval fixed search = (%+v, %v), want [%d, %d]", res2, err, wantStart, wantStart+len(needle))
	}
	if err := regex.ValidateMatch(subReq, caps, res2); err != nil {
		t.Fatalf("ValidateMatch(fixed sub-interval) = %v", err)
	}

	// Empty fixed pattern matches zero-width span at interval Start.
	mEmpty, err := regex.CompileFixed("", regex.CompileOptions{})
	if err != nil {
		t.Fatalf("CompileFixed(empty): %v", err)
	}
	resEmpty, err := mEmpty.Search(ctx, regex.NewIntervalRequest("abcdef", 4, 6))
	if err != nil || !resEmpty.Matched || resEmpty.Range != (regex.Span{Start: 4, End: 4, Matched: true}) {
		t.Fatalf("empty fixed search = (%+v, %v), want [4, 4]", resEmpty, err)
	}

	// C-locale ASCII case-insensitive folding folds A-Z <-> a-z ONLY (never Unicode U+212A Kelvin sign or U+017F long s).
	mCI, err := regex.CompileFixed("kS", regex.CompileOptions{CaseInsensitive: true, Locale: regex.LocaleC})
	if err != nil {
		t.Fatalf("CompileFixed(CI): %v", err)
	}
	if resKelvin, err := mCI.Search(ctx, regex.NewRequest("\u212As")); err != nil || resKelvin.Matched {
		t.Fatalf("C-locale fixed CI falsely matched U+212A KELVIN SIGN: (%+v, %v)", resKelvin, err)
	}
	if resLongS, err := mCI.Search(ctx, regex.NewRequest("k\u017F")); err != nil || resLongS.Matched {
		t.Fatalf("C-locale fixed CI falsely matched U+017F LONG S: (%+v, %v)", resLongS, err)
	}
	if resASCII, err := mCI.Search(ctx, regex.NewRequest("--Ks--")); err != nil || !resASCII.Matched || resASCII.Range.Start != 2 || resASCII.Range.End != 4 {
		t.Fatalf("C-locale fixed CI ASCII match = (%+v, %v), want [2, 4]", resASCII, err)
	}

	// C.UTF-8 single-codepoint uppercase folding (REQ-regex-posix-case, REQ-grep-fixed).
	mUTF8Accent, err := regex.CompileFixed("é", regex.CompileOptions{CaseInsensitive: true, Locale: regex.LocaleUTF8})
	if err != nil {
		t.Fatalf("CompileFixed(UTF8 é): %v", err)
	}
	if !mUTF8Accent.Capabilities().UTF8 {
		t.Fatalf("expected UTF8=true on LocaleUTF8 fixed matcher: %+v", mUTF8Accent.Capabilities())
	}
	if res, err := mUTF8Accent.Search(ctx, regex.NewRequest("xÉy")); err != nil || !res.Matched || res.Range != (regex.Span{Start: 1, End: 3, Matched: true}) {
		t.Fatalf("UTF-8 é vs xÉy = (%+v, %v), want [1, 3]", res, err)
	}

	// 'k' <-> 'K' matches, U+212A KELVIN SIGN does NOT match 'k' (single-codepoint ToUpper(U+212A) == U+212A).
	mUTF8K, err := regex.CompileFixed("k", regex.CompileOptions{CaseInsensitive: true, UTF8: true})
	if err != nil {
		t.Fatalf("CompileFixed(UTF8 k): %v", err)
	}
	if res, err := mUTF8K.Search(ctx, regex.NewRequest("\u212A")); err != nil || res.Matched {
		t.Fatalf("UTF-8 'k' falsely matched U+212A KELVIN SIGN: (%+v, %v)", res, err)
	}
	if res, err := mUTF8K.Search(ctx, regex.NewRequest("K")); err != nil || !res.Matched {
		t.Fatalf("UTF-8 'k' failed to match 'K': (%+v, %v)", res, err)
	}

	// 'i', 'I', and 'ı' (U+0131) match each other, whereas 'İ' (U+0130) does NOT match 'i'/'I'.
	mUTF8I, err := regex.CompileFixed("i", regex.CompileOptions{CaseInsensitive: true, Locale: regex.LocaleUTF8})
	if err != nil {
		t.Fatalf("CompileFixed(UTF8 i): %v", err)
	}
	if res, err := mUTF8I.Search(ctx, regex.NewRequest("x\u0131y")); err != nil || !res.Matched || res.Range != (regex.Span{Start: 1, End: 3, Matched: true}) {
		t.Fatalf("UTF-8 'i' vs dotless ı = (%+v, %v), want [1, 3]", res, err)
	}
	if res, err := mUTF8I.Search(ctx, regex.NewRequest("\u0130")); err != nil || res.Matched {
		t.Fatalf("UTF-8 'i' falsely matched dotted İ (U+0130): (%+v, %v)", res, err)
	}

	// 'ſ' (U+017F, 2 bytes) matches 's'/'S' (1 byte) with subject-accurate byte span, and 'σ' matches 'ς'.
	mUTF8S, err := regex.CompileFixed("s", regex.CompileOptions{CaseInsensitive: true, Locale: regex.LocaleUTF8})
	if err != nil {
		t.Fatalf("CompileFixed(UTF8 s): %v", err)
	}
	if res, err := mUTF8S.Search(ctx, regex.NewRequest("x\u017Fy")); err != nil || !res.Matched || res.Range != (regex.Span{Start: 1, End: 3, Matched: true}) {
		t.Fatalf("UTF-8 's' vs 'xſy' = (%+v, %v), want [1, 3]", res, err)
	}
	mUTF8LongS, err := regex.CompileFixed("\u017F", regex.CompileOptions{CaseInsensitive: true, Locale: regex.LocaleUTF8})
	if err != nil {
		t.Fatalf("CompileFixed(UTF8 ſ): %v", err)
	}
	if res, err := mUTF8LongS.Search(ctx, regex.NewRequest("xSy")); err != nil || !res.Matched || res.Range != (regex.Span{Start: 1, End: 2, Matched: true}) {
		t.Fatalf("UTF-8 'ſ' vs 'xSy' = (%+v, %v), want [1, 2]", res, err)
	}
	mUTF8Sigma, err := regex.CompileFixed("σ", regex.CompileOptions{CaseInsensitive: true, Locale: regex.LocaleUTF8})
	if err != nil {
		t.Fatalf("CompileFixed(UTF8 σ): %v", err)
	}
	if res, err := mUTF8Sigma.Search(ctx, regex.NewRequest("xςy")); err != nil || !res.Matched || res.Range != (regex.Span{Start: 1, End: 3, Matched: true}) {
		t.Fatalf("UTF-8 'σ' vs 'xςy' = (%+v, %v), want [1, 3]", res, err)
	}
	// Never multi-character fold ('ß' != "SS").
	mUTF8Eszett, err := regex.CompileFixed("ß", regex.CompileOptions{CaseInsensitive: true, Locale: regex.LocaleUTF8})
	if err != nil {
		t.Fatalf("CompileFixed(UTF8 ß): %v", err)
	}
	if res, err := mUTF8Eszett.Search(ctx, regex.NewRequest("SS")); err != nil || res.Matched {
		t.Fatalf("UTF-8 'ß' falsely multi-char folded to 'SS': (%+v, %v)", res, err)
	}

	// Malformed UTF-8 bytes match only identical opaque raw bytes, never U+FFFD or inside valid multibyte UTF-8.
	mBadFF, err := regex.CompileFixed("\xff", regex.CompileOptions{CaseInsensitive: true, Locale: regex.LocaleUTF8})
	if err != nil {
		t.Fatalf("CompileFixed(UTF8 \\xff): %v", err)
	}
	if res, err := mBadFF.Search(ctx, regex.NewRequest("a\xffb")); err != nil || !res.Matched || res.Range != (regex.Span{Start: 1, End: 2, Matched: true}) {
		t.Fatalf("UTF-8 '\\xff' vs 'a\\xffb' = (%+v, %v), want [1, 2]", res, err)
	}
	if res, err := mBadFF.Search(ctx, regex.NewRequest("\uFFFD")); err != nil || res.Matched {
		t.Fatalf("UTF-8 '\\xff' falsely matched U+FFFD: (%+v, %v)", res, err)
	}
	mBadC5, err := regex.CompileFixed("\xc5", regex.CompileOptions{CaseInsensitive: true, Locale: regex.LocaleUTF8})
	if err != nil {
		t.Fatalf("CompileFixed(UTF8 \\xc5): %v", err)
	}
	if res, err := mBadC5.Search(ctx, regex.NewRequest("x\u017Fy")); err != nil || res.Matched {
		t.Fatalf("UTF-8 '\\xc5' falsely matched lead byte of valid U+017F: (%+v, %v)", res, err)
	}
}

func TestFixedMatcherRapidProperties(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		rawBytes := rapid.SliceOfN(rapid.Byte(), 0, 12).Draw(rt, "needle")
		subjBytes := rapid.SliceOfN(rapid.Byte(), 0, 40).Draw(rt, "subject")
		ci := rapid.Bool().Draw(rt, "caseInsensitive")
		useUTF8 := rapid.Bool().Draw(rt, "utf8")
		loc := regex.LocaleC
		if useUTF8 {
			loc = regex.LocaleUTF8
		}

		needle := string(rawBytes)
		subj := string(subjBytes)
		start := rapid.IntRange(0, len(subj)).Draw(rt, "start")
		end := rapid.IntRange(start, len(subj)).Draw(rt, "end")

		m, err := regex.CompileFixed(needle, regex.CompileOptions{
			Dialect:         regex.DialectFixed,
			CaseInsensitive: ci,
			Locale:          loc,
		})
		if err != nil {
			rt.Fatalf("CompileFixed: %v", err)
		}

		req := regex.NewIntervalRequest(subj, start, end)
		res, err := m.Search(ctx, req)
		if err != nil {
			rt.Fatalf("Search: %v", err)
		}
		if err := regex.ValidateMatch(req, m.Capabilities(), res); err != nil {
			rt.Fatalf("ValidateMatch: %v", err)
		}

		wantSub := subj[start:end]
		var wantIdx, wantLen int
		switch {
		case len(needle) == 0:
			wantIdx, wantLen = 0, 0
		case !ci:
			wantIdx = strings.Index(wantSub, needle)
			wantLen = len(needle)
		case useUTF8:
			wantIdx, wantLen = referenceUTF8FoldIndex(wantSub, needle)
		default:
			wantIdx = strings.Index(asciiOnlyFold(wantSub), asciiOnlyFold(needle))
			wantLen = len(needle)
		}

		if wantIdx < 0 {
			if res.Matched {
				rt.Fatalf("unexpected match %+v", res)
			}
		} else {
			if !res.Matched || res.Range.Start != start+wantIdx || res.Range.End != start+wantIdx+wantLen {
				rt.Fatalf("got match %+v, want [%d, %d]", res, start+wantIdx, start+wantIdx+wantLen)
			}
		}
	})
}

func referenceUTF8FoldIndex(sub, needle string) (int, int) {
	type unit struct {
		key   int64
		start int
		end   int
	}
	parse := func(s string) []unit {
		var out []unit
		for i := 0; i < len(s); {
			r, w := utf8.DecodeRuneInString(s[i:])
			if r == utf8.RuneError && w == 1 {
				out = append(out, unit{key: -1 - int64(s[i]), start: i, end: i + 1})
				i++
				continue
			}
			out = append(out, unit{key: int64(unicode.ToUpper(r)), start: i, end: i + w})
			i += w
		}
		return out
	}
	nu := parse(needle)
	su := parse(sub)
	if len(nu) == 0 {
		return 0, 0
	}
	for i := 0; i+len(nu) <= len(su); i++ {
		ok := true
		for j := range nu {
			if su[i+j].key != nu[j].key {
				ok = false
				break
			}
		}
		if ok {
			st := su[i].start
			en := su[i+len(nu)-1].end
			return st, en - st
		}
	}
	return -1, 0
}

func asciiOnlyFold(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}
