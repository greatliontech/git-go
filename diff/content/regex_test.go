package content_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestCompileLineMatchersAndCapabilities(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-ignore-patterns",
		"REQ-line-diff-matching-adapter",
		"REQ-line-diff-matching-unavailable",
		"REQ-line-diff-option-data",
	)
	ctx := context.Background()

	// Missing compiler yields diff.ErrCapabilityUnavailable (REQ-line-diff-matching-unavailable).
	_, err := content.CompileLineMatcher(ctx, nil, "^#", "")
	if !errors.Is(err, diff.ErrCapabilityUnavailable) {
		t.Fatalf("expected ErrCapabilityUnavailable, got %v", err)
	}

	// Empty pattern list returns nil without requiring compiler.
	empty, err := content.CompileLineMatchers(ctx, nil, nil, "")
	if err != nil || len(empty) != 0 {
		t.Fatalf("expected empty slice, got %v, %v", empty, err)
	}

	comp := &testRegexCompiler{}
	matchers, err := content.CompileLineMatchers(ctx, comp, []string{"^#", "TODO$"}, "")
	if err != nil || len(matchers) != 2 {
		t.Fatalf("CompileLineMatchers failed: %v", err)
	}
	if len(comp.seenOpts) != 2 || comp.seenOpts[0].Dialect != regex.DialectERE || !comp.seenOpts[0].Newline || comp.seenOpts[0].Locale != regex.LocaleC {
		t.Fatalf("unexpected CompileOptions: %+v", comp.seenOpts)
	}

	// Matches against original line including terminal LF (REQ-line-diff-ignore-patterns).
	ok, err := matchers[0].MatchLine(ctx, "# comment\n")
	if err != nil || !ok {
		t.Fatalf("expected match on '# comment\\n', got ok=%v err=%v", ok, err)
	}
	ok, err = matchers[1].MatchLine(ctx, "fix TODO\n")
	if err != nil || !ok {
		t.Fatalf("expected newline-mode '$' to match before terminal LF, got ok=%v err=%v", ok, err)
	}

	// CompileLineMatcherWithOptions supports DefaultLineMatcherOptions, Dialect, CaseInsensitive, and custom Role.
	if defLM := content.DefaultLineMatcherOptions(); defLM.Dialect != regex.DialectERE {
		t.Fatalf("DefaultLineMatcherOptions() = %+v, want DialectERE", defLM)
	}
	icaseComp := &testRegexCompiler{}
	icaseMatcher, err := content.CompileLineMatcherWithOptions(ctx, icaseComp, "^needle$", content.LineMatcherOptions{
		Dialect:         regex.DialectBRE,
		Locale:          "C.UTF-8",
		CaseInsensitive: true,
		Role:            "pickaxe_changed_lines",
	})
	if err != nil {
		t.Fatalf("CompileLineMatcherWithOptions failed: %v", err)
	}
	if len(icaseComp.seenOpts) != 1 || icaseComp.seenOpts[0].Dialect != regex.DialectBRE || !icaseComp.seenOpts[0].CaseInsensitive || icaseComp.seenOpts[0].Origin != "pickaxe_changed_lines" {
		t.Fatalf("unexpected CompileLineMatcherWithOptions CompileOptions: %+v", icaseComp.seenOpts)
	}
	if ok, err := icaseMatcher.MatchLine(ctx, "NEEDLE\n"); err != nil || !ok {
		t.Fatalf("expected case-insensitive match, got ok=%v err=%v", ok, err)
	}
	_, badRoleErr := content.CompileLineMatcherWithOptions(ctx, icaseComp, "[unclosed", content.LineMatcherOptions{
		Role: "pickaxe_changed_lines",
	})
	var invPat *content.InvalidPatternError
	if !errors.As(badRoleErr, &invPat) || invPat.Role != "pickaxe_changed_lines" {
		t.Fatalf("expected InvalidPatternError with Role=pickaxe_changed_lines, got %v", badRoleErr)
	}

	// Invalid regex syntax fails with ErrInvalidPattern (which also matches ErrInvalidLineOptions).
	_, err = content.CompileLineMatcher(ctx, comp, "[unclosed", "C.UTF-8")
	if !errors.Is(err, content.ErrInvalidPattern) || !errors.Is(err, lines.ErrInvalidLineOptions) {
		t.Fatalf("expected ErrInvalidPattern/ErrInvalidLineOptions, got %v", err)
	}

	// Boolean-only regex.Matcher succeeds in CompileLineMatcher.
	boolCompiler := regex.CompilerFunc(func(_ context.Context, pattern string, _ regex.CompileOptions) (regex.Matcher, error) {
		return regex.NewBooleanMatcher(false, func(_ context.Context, subject string) (bool, error) {
			return strings.HasPrefix(subject, pattern), nil
		}), nil
	})
	boolMatcher, err := content.CompileLineMatcher(ctx, boolCompiler, "SKIP:", "")
	if err != nil {
		t.Fatalf("CompileLineMatcher with boolean-only matcher failed: %v", err)
	}
	ok, err = boolMatcher.MatchLine(ctx, "SKIP: generated\n")
	if err != nil || !ok {
		t.Fatalf("expected boolean-only matcher to match, got ok=%v err=%v", ok, err)
	}

	// Provider capability/costly/nil errors map deterministically.
	capCompiler := regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
		return nil, &regex.CapabilityUnavailableError{Capability: "locale", Detail: "unsupported"}
	})
	if _, err := content.CompileLineMatcher(ctx, capCompiler, "a", ""); !errors.Is(err, diff.ErrCapabilityUnavailable) {
		t.Fatalf("expected ErrCapabilityUnavailable from regex.ErrCapabilityUnavailable, got %v", err)
	}
	costlyCompiler := regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
		return nil, &regex.PatternTooCostlyError{Limit: "states", Bound: 100}
	})
	if _, err := content.CompileLineMatcher(ctx, costlyCompiler, "a", ""); !errors.Is(err, regex.ErrPatternTooCostly) || errors.Is(err, content.ErrInvalidPattern) {
		t.Fatalf("expected ErrPatternTooCostly without InvalidPattern wrapping, got %v", err)
	}
	nilMatcherCompiler := regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
		return nil, nil
	})
	if _, err := content.CompileLineMatcher(ctx, nilMatcherCompiler, "a", ""); !errors.Is(err, diff.ErrCapabilityUnavailable) {
		t.Fatalf("expected ErrCapabilityUnavailable for nil matcher, got %v", err)
	}

	// Runtime Search error propagation, runtime ErrCapabilityUnavailable wrapping,
	// and ValidateMatch out-of-bounds span rejection.
	boom := errors.New("engine search boom")
	errMatcher, err := content.CompileLineMatcher(ctx, regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
		return &faultyMatcher{
			caps:      regex.Capabilities{Ranges: true, ConcurrentSafe: true},
			searchErr: boom,
		}, nil
	}), "a", "")
	if err != nil {
		t.Fatalf("CompileLineMatcher faulty setup failed: %v", err)
	}
	if _, err := errMatcher.MatchLine(ctx, "abc\n"); !errors.Is(err, boom) {
		t.Fatalf("expected runtime search error %v, got %v", boom, err)
	}

	rtCapMatcher, err := content.CompileLineMatcher(ctx, regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
		return &faultyMatcher{
			caps:      regex.Capabilities{Ranges: true, ConcurrentSafe: true},
			searchErr: &regex.CapabilityUnavailableError{Capability: "subject_context", Detail: "unsupported"},
		}, nil
	}), "a", "")
	if err != nil {
		t.Fatalf("CompileLineMatcher runtime cap setup failed: %v", err)
	}
	if _, err := rtCapMatcher.MatchLine(ctx, "abc\n"); !errors.Is(err, diff.ErrCapabilityUnavailable) || !errors.Is(err, regex.ErrCapabilityUnavailable) {
		t.Fatalf("expected diff & regex ErrCapabilityUnavailable from Search, got %v", err)
	}

	// Pre-cancelled context must NOT hide missing compiler or later invalid pattern in CompileLineMatchers.
	cancCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := content.CompileLineMatcher(cancCtx, nil, "^#", ""); !errors.Is(err, diff.ErrCapabilityUnavailable) {
		t.Fatalf("CompileLineMatcher(cancelled, nil compiler) = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := content.CompileLineMatchers(cancCtx, comp, []string{"^#", "[unclosed"}, ""); !errors.Is(err, content.ErrInvalidPattern) {
		t.Fatalf("CompileLineMatchers(cancelled, [valid, invalid]) = %v, want ErrInvalidPattern", err)
	}
	if _, err := content.CompileLineMatchers(cancCtx, comp, []string{"^#"}, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("CompileLineMatchers(cancelled, valid) = %v, want context.Canceled", err)
	}

	oobMatcher, err := content.CompileLineMatcher(ctx, regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
		return &faultyMatcher{
			caps: regex.Capabilities{Ranges: true, ConcurrentSafe: true},
			result: regex.Match{
				Matched: true,
				Range:   regex.Span{Start: 0, End: 99, Matched: true},
			},
		}, nil
	}), "a", "")
	if err != nil {
		t.Fatalf("CompileLineMatcher oob setup failed: %v", err)
	}
	if _, err := oobMatcher.MatchLine(ctx, "abc\n"); !errors.Is(err, regex.ErrEngineFailed) {
		t.Fatalf("expected ErrEngineFailed on out-of-bounds span, got %v", err)
	}

	// Non-concurrent matcher is serialized safely across goroutines.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 32; i++ {
				if matched, mErr := matchers[0].MatchLine(ctx, "# comment\n"); mErr != nil || !matched {
					t.Errorf("concurrent MatchLine = (%v, %v), want (true, nil)", matched, mErr)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestCompileFuncnameNegationCaptureAndTruncation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-matching-adapter",
		"REQ-line-diff-matching-unavailable",
		"REQ-line-diff-function-pattern",
		"REQ-line-diff-function-text",
		"REQ-line-diff-option-data",
	)
	ctx := context.Background()

	if _, err := content.CompileFuncname(ctx, nil, content.FuncnamePattern{Pattern: "^func"}, ""); !errors.Is(err, diff.ErrCapabilityUnavailable) {
		t.Fatalf("expected ErrCapabilityUnavailable for nil compiler, got %v", err)
	}

	comp := &testRegexCompiler{concurrent: true}

	// Empty pattern is rejected (REQ-line-diff-function-pattern, REQ-line-diff-option-data).
	if _, err := content.CompileFuncname(ctx, comp, content.FuncnamePattern{}, ""); !errors.Is(err, content.ErrInvalidPattern) {
		t.Fatalf("expected ErrInvalidPattern for empty FuncnamePattern, got %v", err)
	}

	// Zero-value Dialect defaults to regex.DialectERE.
	defaultDialectComp := &testRegexCompiler{}
	nonConcurrentFinder, err := content.CompileFuncname(ctx, defaultDialectComp, content.FuncnamePattern{
		Pattern: "^func ([A-Za-z0-9_]+)",
	}, "")
	if err != nil {
		t.Fatalf("CompileFuncname with zero Dialect failed: %v", err)
	}
	if len(defaultDialectComp.seenOpts) != 1 || defaultDialectComp.seenOpts[0].Dialect != regex.DialectERE {
		t.Fatalf("expected zero FuncnamePattern.Dialect to default to ERE, got %+v", defaultDialectComp.seenOpts)
	}

	// Non-concurrent matcher is serialized safely across goroutines in CompileFuncname.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 32; i++ {
				if h, ok, fErr := nonConcurrentFinder.FindFuncname(ctx, "func Run()\n"); fErr != nil || !ok || h != "Run" {
					t.Errorf("concurrent FindFuncname = (%q, %v, %v), want (\"Run\", true, nil)", h, ok, fErr)
					return
				}
			}
		}()
	}
	wg.Wait()

	// Boolean-only or Ranges-without-Captures matcher is rejected on positive rules in CompileFuncname,
	// whereas boolean-only matcher is permitted on negated exclusion rules when positive rules have Ranges+Captures.
	boolCompiler := regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
		return regex.NewBooleanMatcher(true, func(_ context.Context, _ string) (bool, error) {
			return true, nil
		}), nil
	})
	if _, err := content.CompileFuncname(ctx, boolCompiler, content.FuncnamePattern{Pattern: "^func"}, ""); !errors.Is(err, diff.ErrCapabilityUnavailable) {
		t.Fatalf("expected ErrCapabilityUnavailable when CompileFuncname receives boolean-only matcher, got %v", err)
	}
	rangesNoCapturesComp := regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
		return &faultyMatcher{caps: regex.Capabilities{Ranges: true, Captures: false, ConcurrentSafe: true}}, nil
	})
	var capErr *diff.CapabilityUnavailableError
	if _, err := content.CompileFuncname(ctx, rangesNoCapturesComp, content.FuncnamePattern{Pattern: "^func"}, ""); !errors.Is(err, diff.ErrCapabilityUnavailable) || !errors.As(err, &capErr) || capErr.Capability != "regex_captures" {
		t.Fatalf("expected ErrCapabilityUnavailable(regex_captures) when matcher lacks Captures, got %v", err)
	}

	mixedNegBoolComp := regex.CompilerFunc(func(ctx context.Context, pat string, opts regex.CompileOptions) (regex.Matcher, error) {
		if pat == "skip" {
			return regex.NewBooleanMatcher(true, func(_ context.Context, subj string) (bool, error) {
				return strings.HasPrefix(subj, "skip"), nil
			}), nil
		}
		return comp.Compile(ctx, pat, opts)
	})
	mixedFinder, err := content.CompileFuncname(ctx, mixedNegBoolComp, content.FuncnamePattern{Pattern: "!skip\n^func ([A-Za-z]+)"}, "")
	if err != nil {
		t.Fatalf("CompileFuncname with boolean negated rule failed: %v", err)
	}
	if _, ok, err := mixedFinder.FindFuncname(ctx, "skip this\n"); err != nil || ok {
		t.Fatalf("expected boolean negated rule to exclude line, got ok=%v err=%v", ok, err)
	}
	if h, ok, err := mixedFinder.FindFuncname(ctx, "func Ok()\n"); err != nil || !ok || h != "Ok" {
		t.Fatalf("expected positive rule after boolean negated rule to match 'Ok', got (%q, %v, %v)", h, ok, err)
	}

	// Pre-cancelled context must NOT hide nil compiler, empty pattern, negated last rule, or later rule syntax error.
	cancCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := content.CompileFuncname(cancCtx, nil, content.FuncnamePattern{Pattern: "^func"}, ""); !errors.Is(err, diff.ErrCapabilityUnavailable) {
		t.Fatalf("CompileFuncname(cancelled, nil compiler) = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := content.CompileFuncname(cancCtx, comp, content.FuncnamePattern{}, ""); !errors.Is(err, content.ErrInvalidPattern) {
		t.Fatalf("CompileFuncname(cancelled, empty pattern) = %v, want ErrInvalidPattern", err)
	}
	if _, err := content.CompileFuncname(cancCtx, comp, content.FuncnamePattern{Pattern: "^func\n!^bad"}, ""); !errors.Is(err, content.ErrInvalidPattern) {
		t.Fatalf("CompileFuncname(cancelled, negated last) = %v, want ErrInvalidPattern", err)
	}
	// Left-to-right rule evaluation: rule 0 syntax/capability failure is reported ahead of rule 1 negated-last check.
	_, l2rErr := content.CompileFuncname(ctx, comp, content.FuncnamePattern{Pattern: "[unclosed\n!^bad"}, "")
	var invPatErr *content.InvalidPatternError
	if !errors.As(l2rErr, &invPatErr) || invPatErr.Pattern != "[unclosed" {
		t.Fatalf("CompileFuncname('[unclosed\\n!^bad') = %v (%+v), want InvalidPatternError on rule 0 '[unclosed'", l2rErr, invPatErr)
	}
	if _, err := content.CompileFuncname(cancCtx, comp, content.FuncnamePattern{Pattern: "^func\n[unclosed"}, ""); !errors.Is(err, content.ErrInvalidPattern) {
		t.Fatalf("CompileFuncname(cancelled, invalid second rule) = %v, want ErrInvalidPattern", err)
	}
	if _, err := content.CompileFuncname(cancCtx, comp, content.FuncnamePattern{Pattern: "^func"}, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("CompileFuncname(cancelled, valid) = %v, want context.Canceled", err)
	}

	// Runtime Search ErrCapabilityUnavailable wraps in *diff.CapabilityUnavailableError.
	rtCapFinder, err := content.CompileFuncname(ctx, regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
		return &faultyMatcher{
			caps:      regex.Capabilities{Ranges: true, Captures: true, ConcurrentSafe: true},
			searchErr: &regex.CapabilityUnavailableError{Capability: "captures", Detail: "unavailable"},
		}, nil
	}), content.FuncnamePattern{Pattern: "^func"}, "")
	if err != nil {
		t.Fatalf("CompileFuncname runtime cap setup failed: %v", err)
	}
	if _, _, err := rtCapFinder.FindFuncname(ctx, "func A()\n"); !errors.Is(err, diff.ErrCapabilityUnavailable) || !errors.Is(err, regex.ErrCapabilityUnavailable) {
		t.Fatalf("expected diff & regex ErrCapabilityUnavailable from FindFuncname Search, got %v", err)
	}

	// Runtime Search error and ValidateMatch out-of-bounds span rejection in CompileFuncname.
	boom := errors.New("funcname search boom")
	errFinder, err := content.CompileFuncname(ctx, regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
		return &faultyMatcher{
			caps:      regex.Capabilities{Ranges: true, Captures: true, ConcurrentSafe: true},
			searchErr: boom,
		}, nil
	}), content.FuncnamePattern{Pattern: "^func"}, "")
	if err != nil {
		t.Fatalf("CompileFuncname faulty setup failed: %v", err)
	}
	if _, _, err := errFinder.FindFuncname(ctx, "func A()\n"); !errors.Is(err, boom) {
		t.Fatalf("expected runtime search error %v, got %v", boom, err)
	}

	oobFinder, err := content.CompileFuncname(ctx, regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
		return &faultyMatcher{
			caps: regex.Capabilities{Ranges: true, Captures: true, ConcurrentSafe: true},
			result: regex.Match{
				Matched: true,
				Range:   regex.Span{Start: 0, End: 4, Matched: true},
				Groups: []regex.Span{
					{Start: 0, End: 4, Matched: true},
					{Start: 2, End: 50, Matched: true},
				},
			},
		}, nil
	}), content.FuncnamePattern{Pattern: "^func"}, "")
	if err != nil {
		t.Fatalf("CompileFuncname oob setup failed: %v", err)
	}
	if _, _, err := oobFinder.FindFuncname(ctx, "func A()\n"); !errors.Is(err, regex.ErrEngineFailed) {
		t.Fatalf("expected ErrEngineFailed on out-of-bounds group span, got %v", err)
	}

	// Last expression negated is rejected (REQ-line-diff-function-pattern).
	_, err = content.CompileFuncname(ctx, comp, content.FuncnamePattern{
		Pattern: "^func .*\n!^func private",
		Dialect: regex.DialectERE,
	}, "")
	if !errors.Is(err, content.ErrInvalidPattern) {
		t.Fatalf("expected ErrInvalidPattern when last expression is negated, got %v", err)
	}

	// Negative exclusion followed by positive patterns with group 1 capture and whole-match fallback (REQ-line-diff-function-text).
	finder, err := content.CompileFuncname(ctx, comp, content.FuncnamePattern{
		Pattern: "!^[ \t]*if[ \t]*\\(\n^[ \t]*func[ \t]+([a-zA-Z0-9_]+\\([^)]*\\)).*$\n^type [a-zA-Z0-9_]+ struct.*",
		Dialect: regex.DialectERE,
	}, "")
	if err != nil {
		t.Fatalf("CompileFuncname failed: %v", err)
	}

	if _, ok, err := finder.FindFuncname(ctx, "  if (x > 0) {\n"); err != nil || ok {
		t.Fatalf("expected negative pattern to exclude 'if (', got ok=%v err=%v", ok, err)
	}

	heading, ok, err := finder.FindFuncname(ctx, "\tfunc Greet(name string)   {\r\n")
	if err != nil || !ok || heading != "Greet(name string)" {
		t.Fatalf("got (%q, %v, %v), want (\"Greet(name string)\", true, nil)", heading, ok, err)
	}

	longStruct := "type " + strings.Repeat("A", 67) + " struct\fextra   \r\n"
	heading, ok, err = finder.FindFuncname(ctx, longStruct)
	if err != nil || !ok {
		t.Fatalf("expected match on struct line, got ok=%v err=%v", ok, err)
	}
	if len(heading) != 80 || !strings.HasSuffix(heading, "\f") {
		t.Fatalf("expected 80-byte heading ending in '\\f', got len=%d %q", len(heading), heading)
	}

	// DialectFixed FuncnamePattern works with non-capturing matchers (regex.NewFixedCompiler)
	// while non-fixed dialects still require Captures == true.
	fixedFinder, err := content.CompileFuncname(ctx, regex.NewFixedCompiler(), content.FuncnamePattern{
		Pattern: "!private_fn\nfunc ",
		Dialect: regex.DialectFixed,
	}, "")
	if err != nil {
		t.Fatalf("CompileFuncname(DialectFixed): %v", err)
	}
	if _, ok, err := fixedFinder.FindFuncname(ctx, "func private_fn() {\n"); err != nil || ok {
		t.Fatalf("DialectFixed negative rule = (%v, %v), want excluded", ok, err)
	}
	fixedHead, ok, err := fixedFinder.FindFuncname(ctx, "export func public_fn() {\n")
	if err != nil || !ok || fixedHead != "func" {
		t.Fatalf("DialectFixed positive rule = (%q, %v, %v), want (\"func\", true, nil)", fixedHead, ok, err)
	}
}
