package stdlib_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestCompiledMatcherSubjectContextNotBOLNotEOLAndStepLimits(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-regex-provider-context",
		"REQ-regex-provider-slicing",
		"REQ-regex-posix-newline",
		"REQ-regex-posix-anchors",
		"REQ-regex-posix-limits",
		"REQ-regex-limits-enforcement",
		"REQ-regex-cancel",
	)
	ctx := context.Background()
	comp := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})

	// 1. Compiled matchers advertise SubjectContext == true.
	mBOL, err := comp.Compile(ctx, `^foo`, regex.CompileOptions{
		Dialect: regex.DialectERE,
		Newline: true,
	})
	if err != nil {
		t.Fatalf("Compile(^foo): %v", err)
	}
	if !mBOL.Capabilities().SubjectContext {
		t.Fatalf("expected SubjectContext=true on compiled matcher: %+v", mBOL.Capabilities())
	}

	// NotBOL suppresses initial BOL at start, while retaining interior BOL after '\n'.
	if res, err := mBOL.Search(ctx, regex.Request{Subject: "foo\nfoo", NotBOL: true}); err != nil || !res.Matched || res.Range != (regex.Span{Start: 4, End: 7, Matched: true}) {
		t.Fatalf("NotBOL '^foo' on 'foo\\nfoo' = (%+v, %v), want [4, 7]", res, err)
	}
	if res, err := mBOL.Search(ctx, regex.Request{Subject: "foo", NotBOL: true}); err != nil || res.Matched {
		t.Fatalf("NotBOL '^foo' on single-line 'foo' = (%+v, %v), want no match", res, err)
	}

	// GNU absolute start anchor \` (\A) is NOT suppressed by NotBOL (REQ-regex-posix-anchors).
	mAbsStart, err := comp.Compile(ctx, "\\`foo", regex.CompileOptions{
		Dialect: regex.DialectERE,
		Newline: false,
	})
	if err != nil {
		t.Fatalf("Compile(\\`foo): %v", err)
	}
	if res, err := mAbsStart.Search(ctx, regex.Request{Subject: "foobar", NotBOL: true}); err != nil || !res.Matched || res.Range != (regex.Span{Start: 0, End: 3, Matched: true}) {
		t.Fatalf("NotBOL '\\`foo' on 'foobar' = (%+v, %v), want [0, 3]", res, err)
	}
	// Whereas POSIX '^' with Newline: false IS suppressed by NotBOL, and never matches after interior '\n'.
	mSingleBOL, err := comp.Compile(ctx, `^foo`, regex.CompileOptions{
		Dialect: regex.DialectERE,
		Newline: false,
	})
	if err != nil {
		t.Fatalf("Compile(Newline=false ^foo): %v", err)
	}
	if res, err := mSingleBOL.Search(ctx, regex.Request{Subject: "foo\nfoo", NotBOL: true}); err != nil || res.Matched {
		t.Fatalf("Newline=false NotBOL '^foo' on 'foo\\nfoo' = (%+v, %v), want no match", res, err)
	}

	// DialectGo with Newline: false (and inline (?-m)) suppresses '^'/'$' under NotBOL/NotEOL
	// while keeping '\A'/'\z' unsuppressed!
	mGoSingle, err := comp.Compile(ctx, `^foo$`, regex.CompileOptions{
		Dialect: regex.DialectGo,
		Newline: false,
	})
	if err != nil {
		t.Fatalf("Compile(DialectGo Newline=false ^foo$): %v", err)
	}
	if res, err := mGoSingle.Search(ctx, regex.Request{Subject: "foo", NotBOL: true}); err != nil || res.Matched {
		t.Fatalf("DialectGo Newline=false NotBOL '^foo$' = (%+v, %v), want no match", res, err)
	}
	if res, err := mGoSingle.Search(ctx, regex.Request{Subject: "foo", NotEOL: true}); err != nil || res.Matched {
		t.Fatalf("DialectGo Newline=false NotEOL '^foo$' = (%+v, %v), want no match", res, err)
	}
	mGoAbs, err := comp.Compile(ctx, `\Afoo\z`, regex.CompileOptions{
		Dialect: regex.DialectGo,
		Newline: false,
	})
	if err != nil {
		t.Fatalf("Compile(DialectGo \\Afoo\\z): %v", err)
	}
	if res, err := mGoAbs.Search(ctx, regex.Request{Subject: "foo", NotBOL: true, NotEOL: true}); err != nil || !res.Matched {
		t.Fatalf("DialectGo NotBOL/NotEOL '\\Afoo\\z' = (%+v, %v), want match", res, err)
	}
	mGoInlineFlag, err := comp.Compile(ctx, `(?m:^foo)|(?-m:^bar)`, regex.CompileOptions{
		Dialect: regex.DialectGo,
		Newline: false,
	})
	if err != nil {
		t.Fatalf("Compile(DialectGo inline ?m/?-m): %v", err)
	}
	if res, err := mGoInlineFlag.Search(ctx, regex.Request{Subject: "bar\nfoo", NotBOL: true}); err != nil || !res.Matched || res.Range != (regex.Span{Start: 4, End: 7, Matched: true}) {
		t.Fatalf("DialectGo inline (?m:^foo)|(?-m:^bar) NotBOL = (%+v, %v), want [4, 7]", res, err)
	}

	// 2. NotEOL suppresses final EOL at end, while retaining interior EOL before '\n' and GNU \' (\z).
	mEOL, err := comp.Compile(ctx, `bar$`, regex.CompileOptions{
		Dialect: regex.DialectERE,
		Newline: true,
	})
	if err != nil {
		t.Fatalf("Compile(bar$): %v", err)
	}
	if res, err := mEOL.Search(ctx, regex.Request{Subject: "bar\nbar", NotEOL: true}); err != nil || !res.Matched || res.Range != (regex.Span{Start: 0, End: 3, Matched: true}) {
		t.Fatalf("NotEOL 'bar$' on 'bar\\nbar' = (%+v, %v), want [0, 3]", res, err)
	}
	if res, err := mEOL.Search(ctx, regex.Request{Subject: "bar", NotEOL: true}); err != nil || res.Matched {
		t.Fatalf("NotEOL 'bar$' on 'bar' = (%+v, %v), want no match", res, err)
	}
	mAbsEnd, err := comp.Compile(ctx, `bar\'`, regex.CompileOptions{
		Dialect: regex.DialectERE,
		Newline: true,
	})
	if err != nil {
		t.Fatalf("Compile(bar\\'): %v", err)
	}
	if res, err := mAbsEnd.Search(ctx, regex.Request{Subject: "foobar", NotEOL: true}); err != nil || !res.Matched || res.Range != (regex.Span{Start: 3, End: 6, Matched: true}) {
		t.Fatalf("NotEOL 'bar\\'' on 'foobar' = (%+v, %v), want [3, 6]", res, err)
	}

	// 3. Interval preserves surrounding Subject word-boundary context and returns Subject-relative offsets
	// (REQ-regex-provider-context), whereas explicit Subject slicing drops prefix context (REQ-regex-provider-slicing).
	mWord, err := comp.Compile(ctx, `\bbar\b`, regex.CompileOptions{Dialect: regex.DialectGo, Newline: true})
	if err != nil {
		t.Fatalf("Compile(\\bbar\\b): %v", err)
	}
	// In "foobar bar", interval [3, 10] starts right after word char 'o': "bar" at [3, 6] is NOT a word boundary,
	// so search skips [3, 6] and selects [7, 10]!
	reqInterval := regex.NewIntervalRequest("foobar bar", 3, 10)
	reqInterval.NotBOL = true
	resInterval, err := mWord.Search(ctx, reqInterval)
	if err != nil || !resInterval.Matched || resInterval.Range != (regex.Span{Start: 7, End: 10, Matched: true}) {
		t.Fatalf("Interval word boundary = (%+v, %v), want [7, 10]", resInterval, err)
	}
	if err := regex.ValidateMatch(reqInterval, mWord.Capabilities(), resInterval); err != nil {
		t.Fatalf("ValidateMatch(resInterval): %v", err)
	}
	// Explicit sliced subject "bar bar" has no prefix word char before index 0, so [0, 3] matches.
	resSliced, err := mWord.Search(ctx, regex.Request{Subject: "bar bar", NotBOL: true})
	if err != nil || !resSliced.Matched || resSliced.Range != (regex.Span{Start: 0, End: 3, Matched: true}) {
		t.Fatalf("sliced subject word boundary = (%+v, %v), want [0, 3]", resSliced, err)
	}

	// 4. MaxMatchSteps enforces per-start-position transition bound and returns *PatternTooCostlyError.
	mStepBound, err := comp.Compile(ctx, `abcdef`, regex.CompileOptions{
		Dialect: regex.DialectERE,
		Origin:  "step-test",
		Limits:  regex.Limits{MaxMatchSteps: 3},
	})
	if err != nil {
		t.Fatalf("Compile(MaxMatchSteps=3): %v", err)
	}
	_, err = mStepBound.Search(ctx, regex.NewRequest("abcdef"))
	var costly *regex.PatternTooCostlyError
	if !errors.Is(err, regex.ErrPatternTooCostly) || !errors.As(err, &costly) || costly.Phase != "match" || costly.Limit != "match_steps" || costly.Bound != 3 {
		t.Fatalf("MaxMatchSteps=3 on 'abcdef' = %v (%+v), want match_steps PatternTooCostlyError", err, costly)
	}

	// Branching InstAlt fan-out shares a single per-start-position transition counter.
	mAltStepBound, err := comp.Compile(ctx, `((((a|b)|(c|d))|((e|f)|(g|h))))`, regex.CompileOptions{
		Dialect: regex.DialectERE,
		Limits:  regex.Limits{MaxMatchSteps: 5},
	})
	if err != nil {
		t.Fatalf("Compile(MaxMatchSteps=5 branching): %v", err)
	}
	if _, err := mAltStepBound.Search(ctx, regex.NewRequest("h")); !errors.Is(err, regex.ErrPatternTooCostly) {
		t.Fatalf("MaxMatchSteps=5 on wide alternation tree = %v, want ErrPatternTooCostly", err)
	}

	// Because the step counter restarts at each candidate start position (REQ-regex-posix-limits),
	// a short pattern with MaxMatchSteps sufficient for one match still matches near the end of a long non-matching prefix.
	mPerStart, err := comp.Compile(ctx, `z`, regex.CompileOptions{
		Dialect: regex.DialectERE,
		Limits:  regex.Limits{MaxMatchSteps: 4},
	})
	if err != nil {
		t.Fatalf("Compile(MaxMatchSteps=4): %v", err)
	}
	resPerStart, err := mPerStart.Search(ctx, regex.NewRequest("aaaaaaaaaaaaaaaaaaaaz"))
	if err != nil || !resPerStart.Matched || resPerStart.Range != (regex.Span{Start: 20, End: 21, Matched: true}) {
		t.Fatalf("per-start MaxMatchSteps search = (%+v, %v), want [20, 21]", resPerStart, err)
	}
}

func TestProgRunnerMatchesStdlibRegexpDifferential(t *testing.T) {
	t.Parallel()

	patterns := []string{
		`a|aa`,
		`(a|aa)(a?)`,
		`^([a-c]+|[b-d]*)$`,
		`\b[a-z]+\b`,
		`\B[a-z]+`,
		`(x+)?(y*)(z|zz)`,
		`\Afoo.*bar\z`,
		`([0-9]*)-([a-z]*)`,
		`[^a\n]+`,
		`é+|a+`,
	}

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		comp := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
		pat := rapid.SampledFrom(patterns).Draw(rt, "pattern")
		newline := rapid.Bool().Draw(rt, "newline")
		ci := rapid.Bool().Draw(rt, "caseInsensitive")
		useERE := rapid.Bool().Draw(rt, "ere")
		maxGroups := rapid.SampledFrom([]int{0, 1, 2, -1}).Draw(rt, "maxGroups")

		dialect := regex.DialectGo
		if useERE {
			if pat == `é+|a+` || pat == `\Afoo.*bar\z` {
				dialect = regex.DialectGo
			} else {
				dialect = regex.DialectERE
			}
		}

		subjBytes := rapid.SliceOfN(rapid.SampledFrom([]byte{'a', 'b', 'c', 'x', 'y', 'z', '0', '9', '-', ' ', '\n', 0xc3, 0xa9, 0xff}), 0, 24).Draw(rt, "subject")
		subj := string(subjBytes)

		mFast, err := comp.Compile(ctx, pat, regex.CompileOptions{
			Dialect:         dialect,
			Newline:         newline,
			CaseInsensitive: ci,
		})
		if err != nil {
			rt.Fatalf("Compile(fast %q): %v", pat, err)
		}
		mProg, err := comp.Compile(ctx, pat, regex.CompileOptions{
			Dialect:         dialect,
			Newline:         newline,
			CaseInsensitive: ci,
			Limits:          regex.Limits{MaxMatchSteps: 1_000_000},
		})
		if err != nil {
			rt.Fatalf("Compile(prog %q): %v", pat, err)
		}

		req := regex.Request{Subject: subj, MaxGroups: maxGroups}
		want, err1 := mFast.Search(ctx, req)
		got, err2 := mProg.Search(ctx, req)
		if err1 != nil || err2 != nil {
			rt.Fatalf("Search err: fast=%v prog=%v", err1, err2)
		}
		if err := regex.ValidateMatch(req, mProg.Capabilities(), got); err != nil {
			rt.Fatalf("ValidateMatch(prog): %v", err)
		}
		if want.Matched != got.Matched || want.Range != got.Range || len(want.Groups) != len(got.Groups) {
			rt.Fatalf("mismatch on (%s, %q, nl=%v, ci=%v) subj=%q: fast=%+v prog=%+v", dialect, pat, newline, ci, subj, want, got)
		}
		for i := range want.Groups {
			if want.Groups[i] != got.Groups[i] {
				rt.Fatalf("group %d mismatch on (%s, %q) subj=%q: fast=%+v prog=%+v", i, dialect, pat, subj, want.Groups, got.Groups)
			}
		}
	})
}

func TestPOSIXRepeatedSubmatchReferenceOracleRapid(t *testing.T) {
	t.Parallel()

	// Independent exact reference oracle for ERE "(a|aa)*" on "a"^N (N >= 1):
	// POSIX greedy-per-iteration consumes "aa" as many times as possible from left to right,
	// so when N is even the final iteration is [N-2, N], and when N is odd the final iteration is [N-1, N].
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		comp := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
		m, err := comp.Compile(ctx, `(a|aa)*`, regex.CompileOptions{Dialect: regex.DialectERE, Newline: true})
		if err != nil {
			rt.Fatalf("Compile((a|aa)*): %v", err)
		}
		n := rapid.IntRange(0, 19).Draw(rt, "n")
		buf := make([]byte, n)
		for i := range buf {
			buf[i] = 'a'
		}
		subj := string(buf)
		res, err := m.Search(ctx, regex.Request{Subject: subj, MaxGroups: -1})
		if err != nil || !res.Matched || res.Range != (regex.Span{Start: 0, End: n, Matched: true}) {
			rt.Fatalf("Search(n=%d) = (%+v, %v)", n, res, err)
		}
		switch {
		case n == 0:
			if res.Groups[1].Matched {
				rt.Fatalf("n=0: expected non-participating Group 1 on (a|aa)*, got %+v", res.Groups[1])
			}
		case n%2 == 0:
			want := regex.Span{Start: n - 2, End: n, Matched: true}
			if res.Groups[1] != want {
				rt.Fatalf("n=%d even: got G1=%+v, want %+v", n, res.Groups[1], want)
			}
		default:
			want := regex.Span{Start: n - 1, End: n, Matched: true}
			if res.Groups[1] != want {
				rt.Fatalf("n=%d odd: got G1=%+v, want %+v", n, res.Groups[1], want)
			}
		}
	})
}

func TestPooledProgMachineVaryingGroupCountsAndConcurrency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	comp := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
	m, err := comp.Compile(ctx, `(foo|foobar)([0-9]+)`, regex.CompileOptions{
		Dialect: regex.DialectERE,
		Newline: true,
		Limits:  regex.Limits{MaxMatchSteps: 500_000},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Sequential pos=0 match followed by pos=0 match exercises monotonic epsGen across pooled reuses.
	for _, subj := range []string{"foobar1", "foo2", "foobar99"} {
		res, sErr := m.Search(ctx, regex.Request{Subject: subj, MaxGroups: -1, NotBOL: true})
		if sErr != nil || !res.Matched || res.Range != (regex.Span{Start: 0, End: len(subj), Matched: true}) {
			t.Fatalf("sequential Search(%q) = (%+v, %v), want [0, %d]", subj, res, sErr, len(subj))
		}
	}

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, maxGroups := range []int{0, 1, 2, -1, 0, -1, 1, 3} {
				res, sErr := m.Search(ctx, regex.Request{
					Subject:   "prefix foobar42 suffix",
					MaxGroups: maxGroups,
					NotBOL:    true,
				})
				if sErr != nil || !res.Matched || res.Range != (regex.Span{Start: 7, End: 15, Matched: true}) {
					t.Errorf("Search(maxGroups=%d) = (%+v, %v)", maxGroups, res, sErr)
					return
				}
				if maxGroups < 0 || maxGroups >= 3 {
					if len(res.Groups) != 3 ||
						res.Groups[1] != (regex.Span{Start: 7, End: 13, Matched: true}) ||
						res.Groups[2] != (regex.Span{Start: 13, End: 15, Matched: true}) {
						t.Errorf("Search(maxGroups=%d) groups = %+v", maxGroups, res.Groups)
						return
					}
				}
			}
		}()
	}
	wg.Wait()
}
