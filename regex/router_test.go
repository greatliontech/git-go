package regex_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestNewRouterDispatchFallbackImmutabilityAndPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-regex-profile-selection",
		"REQ-regex-provider-unavailable",
		"REQ-regex-compile-precedence",
	)
	ctx := context.Background()
	cancCtx, cancel := context.WithCancel(ctx)
	cancel()

	var seenDialect regex.Dialect
	perlStub := regex.CompilerFunc(func(_ context.Context, pat string, opts regex.CompileOptions) (regex.Matcher, error) {
		seenDialect = opts.Dialect
		return regex.CompileFixed(pat, regex.CompileOptions{})
	})

	routes := map[regex.Dialect]regex.Compiler{
		regex.DialectFixed: regex.NewFixedCompiler(),
		regex.DialectPerl:  perlStub,
		regex.DialectBRE:   regex.CompilerFunc(nil), // typed-nil adapter ignored
	}
	router := regex.NewRouter(routes, nil)
	// Mutating caller map after construction must not affect router.
	delete(routes, regex.DialectPerl)

	mFixed, err := router.Compile(ctx, "a+b", regex.CompileOptions{Dialect: regex.DialectFixed})
	if err != nil {
		t.Fatalf("Compile(DialectFixed): %v", err)
	}
	res, err := mFixed.Search(ctx, regex.NewRequest("xxa+byy"))
	if err != nil || !res.Matched || res.Range != (regex.Span{Start: 2, End: 5, Matched: true}) {
		t.Fatalf("Search(DialectFixed) = (%+v, %v), want [2, 5]", res, err)
	}

	if _, err := router.Compile(ctx, "lit", regex.CompileOptions{Dialect: regex.DialectPerl}); err != nil || seenDialect != regex.DialectPerl {
		t.Fatalf("Compile(DialectPerl) = %v (seen=%q), want nil & PCRE2", err, seenDialect)
	}

	// Unmapped dialect without fallback fails with CapabilityUnavailableError ahead of cancelled ctx.
	var capErr *regex.CapabilityUnavailableError
	_, err = router.Compile(cancCtx, "x", regex.CompileOptions{Dialect: regex.DialectBRE})
	if !errors.Is(err, regex.ErrCapabilityUnavailable) || !errors.As(err, &capErr) || capErr.Capability != "dialect" || capErr.Dialect != regex.DialectBRE {
		t.Fatalf("unmapped dialect on cancelled ctx = %v (%+v), want dialect CapabilityUnavailableError", err, capErr)
	}

	// Fallback compiler handles unmapped dialects; typed-nil fallback is ignored.
	fallbackCalled := false
	fb := regex.CompilerFunc(func(_ context.Context, pat string, opts regex.CompileOptions) (regex.Matcher, error) {
		fallbackCalled = true
		return regex.CompileFixed(pat, regex.CompileOptions{CaseInsensitive: opts.CaseInsensitive})
	})
	withFB := regex.NewRouter(map[regex.Dialect]regex.Compiler{
		regex.DialectFixed: regex.NewFixedCompiler(),
	}, fb)
	if _, err := withFB.Compile(ctx, "ere", regex.CompileOptions{Dialect: regex.DialectERE}); err != nil || !fallbackCalled {
		t.Fatalf("fallback Compile(DialectERE) = %v, called=%v", err, fallbackCalled)
	}

	nilFB := regex.NewRouter(nil, regex.CompilerFunc(nil))
	if _, err := nilFB.Compile(cancCtx, "ere", regex.CompileOptions{Dialect: regex.DialectERE}); !errors.Is(err, regex.ErrCapabilityUnavailable) {
		t.Fatalf("typed-nil fallback Compile = %v, want ErrCapabilityUnavailable", err)
	}
}

func TestNewRouterRapidProperties(t *testing.T) {
	t.Parallel()

	allDialects := []regex.Dialect{
		regex.DialectFixed,
		regex.DialectGo,
		regex.DialectBRE,
		regex.DialectERE,
		regex.DialectPerl,
	}

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		routes := make(map[regex.Dialect]regex.Compiler)
		registered := make(map[regex.Dialect]bool)
		for _, d := range allDialects {
			if rapid.Bool().Draw(rt, string(d)) {
				target := d
				routes[d] = regex.CompilerFunc(func(_ context.Context, pat string, opts regex.CompileOptions) (regex.Matcher, error) {
					if opts.Dialect != target {
						rt.Fatalf("route %q received dialect %q", target, opts.Dialect)
					}
					return regex.CompileFixed(pat, regex.CompileOptions{})
				})
				registered[d] = true
			}
		}
		hasFallback := rapid.Bool().Draw(rt, "hasFallback")
		var fb regex.Compiler
		if hasFallback {
			fb = regex.CompilerFunc(func(_ context.Context, pat string, _ regex.CompileOptions) (regex.Matcher, error) {
				return regex.CompileFixed(pat, regex.CompileOptions{})
			})
		}

		r := regex.NewRouter(routes, fb)
		query := rapid.SampledFrom(allDialects).Draw(rt, "query")
		m, err := r.Compile(ctx, "tok", regex.CompileOptions{Dialect: query})
		if registered[query] || hasFallback {
			if err != nil || m == nil {
				rt.Fatalf("expected routed matcher for %q (reg=%v, fb=%v), got (%v, %v)", query, registered[query], hasFallback, m, err)
			}
		} else if !errors.Is(err, regex.ErrCapabilityUnavailable) {
			rt.Fatalf("expected ErrCapabilityUnavailable for unmapped %q, got %v", query, err)
		}
	})
}
