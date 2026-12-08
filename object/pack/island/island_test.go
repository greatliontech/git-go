package island_test

import (
	"bytes"
	"context"
	"errors"
	"github.com/greatliontech/git-go/lib/opt"
	"math"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/pack/island"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/regex/stdlib"
	"pgregory.net/rapid"
)

type recordingCompiler struct {
	inner        regex.Compiler
	seenPatterns []string
	seenOpts     []regex.CompileOptions
}

func newRecordingPOSIXCompiler() *recordingCompiler {
	return &recordingCompiler{
		inner: stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true}),
	}
}

func (c *recordingCompiler) Compile(ctx context.Context, pattern string, opts regex.CompileOptions) (regex.Matcher, error) {
	c.seenPatterns = append(c.seenPatterns, pattern)
	c.seenOpts = append(c.seenOpts, opts)
	return c.inner.Compile(ctx, pattern, opts)
}

type staticMatcher struct {
	caps regex.Capabilities
	fn   func(ctx context.Context, req regex.Request) (regex.Match, error)
}

func (m *staticMatcher) Capabilities() regex.Capabilities { return m.caps }

func (m *staticMatcher) Search(ctx context.Context, req regex.Request) (regex.Match, error) {
	return m.fn(ctx, req)
}

func fullCaptureCaps(concurrentSafe bool) regex.Capabilities {
	return regex.Capabilities{
		Ranges:         true,
		Captures:       true,
		UTF8:           true,
		ConcurrentSafe: concurrentSafe,
	}
}

func TestCompileMissingUnsuitableProviderAndVerbatimPatterns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cancCtx, cancel := context.WithCancel(ctx)
	cancel()

	// 1. Missing provider with non-empty rules fails with ErrCapabilityUnavailable ahead of cancellation.
	_, err := island.Compile(cancCtx, nil, []island.Rule{{Pattern: "^refs/heads/.*"}}, island.Options{})
	if !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Compile(nil compiler) error = %v, want ErrCapabilityUnavailable", err)
	}
	var capErr *object.CapabilityUnavailableError
	if !errors.As(err, &capErr) || capErr.Capability != "regex.Compiler" {
		t.Fatalf("unexpected CapabilityUnavailableError: %+v", err)
	}

	// 2. Default Go-regexp compiler (AllowPOSIXDialects == false) refuses DefaultOptions() (DialectERE) cleanly as capability unavailable,
	//    while zero-value Options{} (unset Dialect) and explicit DialectGo succeed without POSIX dialect translation.
	if def := island.DefaultOptions(); def.Dialect != regex.DialectERE {
		t.Fatalf("DefaultOptions().Dialect = %q, want %q", def.Dialect, regex.DialectERE)
	}
	_, err = island.Compile(ctx, stdlib.NewCompiler(stdlib.Options{}), []island.Rule{{Pattern: "^refs/heads/(.*)"}}, island.DefaultOptions())
	if !errors.Is(err, object.ErrCapabilityUnavailable) || !errors.Is(err, regex.ErrCapabilityUnavailable) {
		t.Fatalf("Compile(default StdlibCompiler, DefaultOptions) error = %v, want object & regex ErrCapabilityUnavailable", err)
	}
	zeroClassifier, err := island.Compile(ctx, stdlib.NewCompiler(stdlib.Options{}), []island.Rule{{Prefix: "branch", Pattern: "^refs/heads/(.*)"}}, island.Options{})
	if err != nil {
		t.Fatalf("Compile(zero Options{}, default StdlibCompiler): %v", err)
	}
	zeroIslands, err := zeroClassifier.ClassifyRef(ctx, "refs/heads/main")
	if err != nil || len(zeroIslands) != 1 || zeroIslands[0] != "branch-main" {
		t.Fatalf("ClassifyRef(zero Options{}) = (%v, %v), want ([branch-main], nil)", zeroIslands, err)
	}
	goClassifier, err := island.Compile(ctx, stdlib.NewCompiler(stdlib.Options{}), []island.Rule{{Prefix: "branch", Pattern: "^refs/heads/(.*)"}}, island.Options{Dialect: regex.DialectGo})
	if err != nil {
		t.Fatalf("Compile(DialectGo, default StdlibCompiler): %v", err)
	}
	goIslands, err := goClassifier.ClassifyRef(ctx, "refs/heads/main")
	if err != nil || len(goIslands) != 1 || goIslands[0] != "branch-main" {
		t.Fatalf("ClassifyRef(DialectGo) = (%v, %v), want ([branch-main], nil)", goIslands, err)
	}

	// 3. Boolean-only matcher lacking capture groups fails with Capability == "regex.Captures".
	_, err = island.Compile(ctx, regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
		return regex.NewBooleanMatcher(true, func(_ context.Context, _ string) (bool, error) {
			return true, nil
		}), nil
	}), []island.Rule{{Pattern: "^refs/heads/(.*)"}}, island.Options{})
	if !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Compile(boolean matcher) error = %v, want ErrCapabilityUnavailable", err)
	}
	if !errors.As(err, &capErr) || capErr.Capability != "regex.Captures" {
		t.Fatalf("unexpected CapabilityUnavailableError for boolean matcher: %+v", err)
	}

	// 4. Empty rule list with nil compiler succeeds on live context and fails on cancelled context.
	if _, err := island.Compile(cancCtx, nil, nil, island.Options{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Compile(cancelled, empty rules) error = %v, want context.Canceled", err)
	}
	emptyClassifier, err := island.Compile(ctx, nil, nil, island.Options{})
	if err != nil {
		t.Fatalf("Compile(empty rules): %v", err)
	}
	got, err := emptyClassifier.ClassifyRef(ctx, "refs/heads/main")
	if err != nil || len(got) != 0 {
		t.Fatalf("empty Classifier.ClassifyRef = (%v, %v), want (nil, nil)", got, err)
	}

	// 5. Patterns are compiled verbatim as-is (no implicit "^" prepending) with DefaultOptions() ERE + C locale + Origin defaulting to "island-rule" or preserving Rule.Origin.
	comp := newRecordingPOSIXCompiler()
	cl, err := island.Compile(ctx, comp, []island.Rule{
		{Pattern: "^"},
		{Pattern: "refs/sub/(.*)"},
		{Prefix: "head", Pattern: "^refs/heads/(.*)", Origin: "pack.island"},
		{Prefix: "tag", Pattern: "^refs/tags/(.*)"},
	}, island.DefaultOptions())
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	wantPatterns := []string{"^", "refs/sub/(.*)", "^refs/heads/(.*)", "^refs/tags/(.*)"}
	wantOrigins := []string{"island-rule", "island-rule", "pack.island", "island-rule"}
	if len(comp.seenPatterns) != len(wantPatterns) {
		t.Fatalf("seenPatterns = %v, want %v", comp.seenPatterns, wantPatterns)
	}
	for i, want := range wantPatterns {
		if comp.seenPatterns[i] != want {
			t.Fatalf("seenPatterns[%d] = %q, want %q", i, comp.seenPatterns[i], want)
		}
		opt := comp.seenOpts[i]
		if opt.Dialect != regex.DialectERE || opt.Locale != regex.LocaleC || opt.Newline || opt.Origin != wantOrigins[i] {
			t.Fatalf("seenOpts[%d] = %+v, want ERE / LocaleC / Newline=false / Origin=%q", i, opt, wantOrigins[i])
		}
	}

	// Anchored "^refs/heads/(.*)" does not match "x/refs/heads/main", falling back to rule 0 ("^" -> "").
	gotFallback, err := cl.ClassifyRef(ctx, "x/refs/heads/main")
	if err != nil || len(gotFallback) != 1 || gotFallback[0] != "" {
		t.Fatalf("ClassifyRef(x/refs/heads/main) = (%v, %v), want ([\"\"], nil)", gotFallback, err)
	}
	// Unanchored "refs/sub/(.*)" matches anywhere because island.Compile compiles Pattern verbatim.
	gotUnanchored, err := cl.ClassifyRef(ctx, "x/refs/sub/topic")
	if err != nil || len(gotUnanchored) != 1 || gotUnanchored[0] != "topic" {
		t.Fatalf("ClassifyRef(x/refs/sub/topic) = (%v, %v), want ([\"topic\"], nil)", gotUnanchored, err)
	}
	gotHead, err := cl.ClassifyRef(ctx, "refs/heads/feature")
	if err != nil || len(gotHead) != 1 || gotHead[0] != "head-feature" {
		t.Fatalf("ClassifyRef(refs/heads/feature) = (%v, %v), want ([\"head-feature\"], nil)", gotHead, err)
	}
	gotTag, err := cl.ClassifyRef(ctx, "refs/tags/v1.0")
	if err != nil || len(gotTag) != 1 || gotTag[0] != "tag-v1.0" {
		t.Fatalf("ClassifyRef(refs/tags/v1.0) = (%v, %v), want ([\"tag-v1.0\"], nil)", gotTag, err)
	}
}

func TestCompileErrorCauseAndBrokenProvider(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Invalid ERE syntax from StdlibCompiler wraps in *pack.InvalidOptionsError preserving regex.ErrInvalidPattern.
	_, err := island.Compile(ctx, newRecordingPOSIXCompiler(), []island.Rule{{Pattern: "^refs/heads/("}}, island.DefaultOptions())
	if !errors.Is(err, pack.ErrInvalidOptions) || !errors.Is(err, regex.ErrInvalidPattern) {
		t.Fatalf("Compile syntax error = %v, want ErrInvalidOptions wrapping regex.ErrInvalidPattern", err)
	}
	var optErr *pack.InvalidOptionsError
	if !errors.As(err, &optErr) || optErr.Field != "IslandRules" || optErr.Value != "^refs/heads/(" {
		t.Fatalf("unexpected InvalidOptionsError: %+v", err)
	}

	// Compiler returning nil matcher without error fails as ErrCallbackFailed.
	_, err = island.Compile(ctx, regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
		return nil, nil
	}), []island.Rule{{Pattern: "^refs/heads/main"}}, island.Options{})
	if !errors.Is(err, object.ErrCallbackFailed) {
		t.Fatalf("Compile(nil matcher) error = %v, want ErrCallbackFailed", err)
	}

	// Compiler returning context.Canceled propagates context.Canceled.
	_, err = island.Compile(ctx, regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
		return nil, context.Canceled
	}), []island.Rule{{Pattern: "^refs/heads/main"}}, island.Options{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Compile(context.Canceled) error = %v, want context.Canceled", err)
	}

	// Compiler cancelling ctx while returning (matcher, nil) must still fail with context.Canceled.
	cbCtx, cbCancel := context.WithCancel(ctx)
	_, err = island.Compile(cbCtx, regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
		cbCancel()
		return &staticMatcher{
			caps: fullCaptureCaps(true),
			fn: func(_ context.Context, _ regex.Request) (regex.Match, error) {
				return regex.Match{}, nil
			},
		}, nil
	}), []island.Rule{{Pattern: "^refs/heads/main"}}, island.Options{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Compile(post-callback cancel with nil err) = %v, want context.Canceled", err)
	}

	// Pre-cancelled context must NOT hide invalid syntax or missing capabilities on any rule!
	cancCtx, cancel := context.WithCancel(ctx)
	cancel()
	_, err = island.Compile(cancCtx, newRecordingPOSIXCompiler(), []island.Rule{
		{Pattern: "^refs/heads/(.*)"},
		{Pattern: "^refs/heads/("},
	}, island.DefaultOptions())
	if !errors.Is(err, pack.ErrInvalidOptions) || !errors.Is(err, regex.ErrInvalidPattern) {
		t.Fatalf("Compile(cancelled, rule 1 invalid syntax) = %v, want ErrInvalidOptions", err)
	}
	_, err = island.Compile(cancCtx, regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
		return regex.NewBooleanMatcher(true, func(_ context.Context, _ string) (bool, error) { return true, nil }), nil
	}), []island.Rule{{Pattern: "^refs/heads/(.*)"}}, island.Options{})
	if !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Compile(cancelled, boolean matcher) = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := island.Compile(cancCtx, newRecordingPOSIXCompiler(), []island.Rule{{Pattern: "^refs/heads/(.*)"}}, island.DefaultOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("Compile(cancelled, valid rules) = %v, want context.Canceled", err)
	}
}

func TestLastMatchWinsCapturesAndNotices(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var rule0Calls atomic.Int32
	var notices []island.TooManyCapturesNotice

	comp := newRecordingPOSIXCompiler()
	// 1. Default unbounded capture groups (MaxCaptureGroups == 0): 14, 15, and 16
	// participating capture groups are ALL joined with zero notices, and earlier
	// overridden rule 0 is never evaluated.
	rules := []island.Rule{
		{Pattern: "^never-reached"},
		{Prefix: "pfx", Pattern: `^refs/fourteen/(1)(2)(3)(4)(5)(6)(7)(8)(9)(a)(b)(c)(d)(e)`},
		{Prefix: "pfx", Pattern: `^refs/fifteen/(1)(2)(3)(4)(5)(6)(7)(8)(9)(a)(b)(c)(d)(e)(f)`},
		{Pattern: "^refs/empty-group"},
		{Pattern: `^refs/sixteen/(1)(2)(3)(4)(5)(6)(7)(8)(9)(a)(b)(c)(d)(e)(f)?(g)`},
	}
	compileWith := func(opts island.Options) (*island.Classifier, error) {
		return island.Compile(ctx, regex.CompilerFunc(func(ctx context.Context, pattern string, cOpts regex.CompileOptions) (regex.Matcher, error) {
			if pattern == "^never-reached" {
				return &staticMatcher{
					caps: fullCaptureCaps(true),
					fn: func(_ context.Context, _ regex.Request) (regex.Match, error) {
						rule0Calls.Add(1)
						return regex.Match{}, errors.New("earlier overridden rule must not be evaluated")
					},
				}, nil
			}
			if pattern == "^refs/empty-group" {
				// Group 1 non-participating, group 2 participating empty [5:5], group 3 participating "b" [5:6].
				return &staticMatcher{
					caps: fullCaptureCaps(true),
					fn: func(_ context.Context, req regex.Request) (regex.Match, error) {
						if req.Subject != "refs/b" {
							return regex.Match{}, nil
						}
						whole := regex.Span{Start: 0, End: 6, Matched: true}
						return regex.Match{
							Matched: true,
							Range:   whole,
							Groups: []regex.Span{
								whole,
								{Matched: false},
								{Start: 5, End: 5, Matched: true},
								{Start: 5, End: 6, Matched: true},
							},
						}, nil
					},
				}, nil
			}
			return comp.Compile(ctx, pattern, cOpts)
		}), rules, opts)
	}

	// Negative MaxCaptureGroups is rejected as *pack.InvalidOptionsError{Field: "MaxCaptureGroups"}
	// ahead of cancelled contexts, nil compilers, and empty rule lists.
	cancCtx, canc := context.WithCancel(ctx)
	canc()
	for _, negErr := range []error{
		func() error { _, e := compileWith(island.Options{MaxCaptureGroups: -1}); return e }(),
		func() error {
			_, e := island.Compile(cancCtx, nil, nil, island.Options{MaxCaptureGroups: -1})
			return e
		}(),
	} {
		var optErr *pack.InvalidOptionsError
		if !errors.Is(negErr, pack.ErrInvalidOptions) || !errors.As(negErr, &optErr) || optErr.Field != "MaxCaptureGroups" {
			t.Fatalf("Compile(MaxCaptureGroups=-1) = %v, want *pack.InvalidOptionsError{Field: MaxCaptureGroups}", negErr)
		}
	}

	// MaxCaptureGroups == math.MaxInt with a non-nil callback must not overflow or panic.
	clMaxCap, err := compileWith(island.Options{
		MaxCaptureGroups: math.MaxInt,
		OnTooManyCaptures: func(n island.TooManyCapturesNotice) {
			notices = append(notices, n)
		},
	})
	if err != nil {
		t.Fatalf("Compile(MaxCaptureGroups=math.MaxInt): %v", err)
	}
	if gotMax, err := clMaxCap.ClassifyRef(ctx, "refs/fifteen/123456789abcdef"); err != nil || len(gotMax) != 1 || gotMax[0] != "pfx-1-2-3-4-5-6-7-8-9-a-b-c-d-e-f" || len(notices) != 0 {
		t.Fatalf("ClassifyRef(MaxCaptureGroups=math.MaxInt) = (%v, %v) notices=%v", gotMax, err, notices)
	}

	clUnbounded, err := compileWith(island.Options{
		OnTooManyCaptures: func(n island.TooManyCapturesNotice) {
			notices = append(notices, n)
		},
	})
	if err != nil {
		t.Fatalf("Compile(unbounded): %v", err)
	}

	got14, err := clUnbounded.ClassifyRef(ctx, "refs/fourteen/123456789abcde")
	if err != nil || len(got14) != 1 || got14[0] != "pfx-1-2-3-4-5-6-7-8-9-a-b-c-d-e" {
		t.Fatalf("14 captures = (%v, %v)", got14, err)
	}
	got15Unbounded, err := clUnbounded.ClassifyRef(ctx, "refs/fifteen/123456789abcdef")
	if err != nil || len(got15Unbounded) != 1 || got15Unbounded[0] != "pfx-1-2-3-4-5-6-7-8-9-a-b-c-d-e-f" {
		t.Fatalf("15 captures (unbounded) = (%v, %v)", got15Unbounded, err)
	}
	got16Unbounded, err := clUnbounded.ClassifyRef(ctx, "refs/sixteen/123456789abcdeg")
	if err != nil || len(got16Unbounded) != 1 || got16Unbounded[0] != "1-2-3-4-5-6-7-8-9-a-b-c-d-e-g" {
		t.Fatalf("16 captures (unbounded) = (%v, %v)", got16Unbounded, err)
	}
	if len(notices) != 0 || rule0Calls.Load() != 0 {
		t.Fatalf("unexpected unbounded notices=%v or rule0Calls=%d", notices, rule0Calls.Load())
	}

	// Participating empty capture before "b" yields "b", NOT "-b".
	gotEmpty, err := clUnbounded.ClassifyRef(ctx, "refs/b")
	if err != nil || len(gotEmpty) != 1 || gotEmpty[0] != "b" {
		t.Fatalf("empty leading capture = (%v, %v), want ([\"b\"], nil)", gotEmpty, err)
	}

	// 2. Explicit opt-in capture cap (MaxCaptureGroups: 14): groups 1..14 joined and
	// structured TooManyCapturesNotice emitted when group 15 or group 16 participates
	// (even when group 15 does not participate).
	const capLimit = 14
	clCapped, err := compileWith(island.Options{
		MaxCaptureGroups: capLimit,
		OnTooManyCaptures: func(n island.TooManyCapturesNotice) {
			notices = append(notices, n)
		},
	})
	if err != nil {
		t.Fatalf("Compile(capped): %v", err)
	}

	got14Capped, err := clCapped.ClassifyRef(ctx, "refs/fourteen/123456789abcde")
	if err != nil || len(got14Capped) != 1 || got14Capped[0] != "pfx-1-2-3-4-5-6-7-8-9-a-b-c-d-e" || len(notices) != 0 {
		t.Fatalf("14 captures (capped) = (%v, %v) notices=%v", got14Capped, err, notices)
	}
	got15Capped, err := clCapped.ClassifyRef(ctx, "refs/fifteen/123456789abcdef")
	if err != nil || len(got15Capped) != 1 || got15Capped[0] != "pfx-1-2-3-4-5-6-7-8-9-a-b-c-d-e" {
		t.Fatalf("15 captures (capped) = (%v, %v)", got15Capped, err)
	}
	if len(notices) != 1 || notices[0].RuleIndex != 2 || notices[0].MaxGroups != capLimit || notices[0].RefName != "refs/fifteen/123456789abcdef" {
		t.Fatalf("unexpected 15-capture notice: %+v", notices)
	}
	got16Capped, err := clCapped.ClassifyRef(ctx, "refs/sixteen/123456789abcdeg")
	if err != nil || len(got16Capped) != 1 || got16Capped[0] != "1-2-3-4-5-6-7-8-9-a-b-c-d-e" {
		t.Fatalf("16th capture (capped) = (%v, %v)", got16Capped, err)
	}
	if len(notices) != 2 || notices[1].RuleIndex != 4 || notices[1].MaxGroups != capLimit {
		t.Fatalf("expected second notice on rule 4, got %+v", notices)
	}
	if rule0Calls.Load() != 0 {
		t.Fatalf("expected overridden rule 0 not to run, got %d calls", rule0Calls.Load())
	}
}

func TestMatchFailuresCancellationAndMatchValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Match-time PatternTooCostlyError is never converted to "no match".
	errCostly := &regex.PatternTooCostlyError{
		Engine:  "test",
		Dialect: regex.DialectERE,
		Phase:   "match",
		Limit:   "match_steps",
		Bound:   100,
	}
	costlyClassifier, err := island.Compile(ctx, regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
		return &staticMatcher{
			caps: fullCaptureCaps(true),
			fn: func(_ context.Context, _ regex.Request) (regex.Match, error) {
				return regex.Match{}, errCostly
			},
		}, nil
	}), []island.Rule{{Pattern: "^refs/.*"}}, island.Options{})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	_, mErr := costlyClassifier.ClassifyRef(ctx, "refs/heads/main")
	if !errors.Is(mErr, object.ErrCallbackFailed) {
		t.Fatalf("ClassifyRef error = %v, want ErrCallbackFailed", mErr)
	}
	var cbErr *object.CallbackFailedError
	if !errors.As(mErr, &cbErr) || cbErr.Callback != "regex.Matcher" || cbErr.Cause != errCostly || !errors.Is(cbErr.Cause, regex.ErrPatternTooCostly) {
		t.Fatalf("expected CallbackFailedError preserving Cause=errCostly, got %+v", mErr)
	}

	// Post-match cancellation beats a seemingly successful answer (REQ-regex-match-precedence).
	postCancCtx, cancel := context.WithCancel(ctx)
	postCancelClassifier, err := island.Compile(ctx, regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
		return &staticMatcher{
			caps: fullCaptureCaps(true),
			fn: func(_ context.Context, req regex.Request) (regex.Match, error) {
				cancel()
				whole := regex.Span{Start: 0, End: len(req.Subject), Matched: true}
				return regex.Match{Matched: true, Range: whole, Groups: []regex.Span{whole}}, nil
			},
		}, nil
	}), []island.Rule{{Pattern: "^refs/.*"}}, island.Options{})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	if _, err := postCancelClassifier.ClassifyRef(postCancCtx, "refs/heads/main"); !errors.Is(err, context.Canceled) {
		t.Fatalf("post-match cancel error = %v, want context.Canceled", err)
	}

	// Malformed Match answers fail cleanly with ErrCallbackFailed wrapping regex.ErrEngineFailed.
	badMatches := []regex.Match{
		{Matched: true},
		{Matched: true, Range: regex.Span{Start: -1, End: 2, Matched: true}},
		{Matched: true, Range: regex.Span{Start: 3, End: 1, Matched: true}},
		{Matched: true, Range: regex.Span{Start: 0, End: 100, Matched: true}},
		{
			Matched: true,
			Range:   regex.Span{Start: 0, End: 4, Matched: true},
			Groups:  []regex.Span{{Start: 0, End: 3, Matched: true}},
		},
		{
			Matched: true,
			Range:   regex.Span{Start: 0, End: 4, Matched: true},
			Groups: []regex.Span{
				{Start: 0, End: 4, Matched: true},
				{Start: 3, End: 2, Matched: true},
			},
		},
		{
			Matched: true,
			Range:   regex.Span{Start: 0, End: 4, Matched: true},
			Groups: []regex.Span{
				{Start: 0, End: 4, Matched: true},
				{Start: 1, End: 2, Matched: false},
			},
		},
	}
	for i, bad := range badMatches {
		cl, err := island.Compile(ctx, regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
			return &staticMatcher{
				caps: fullCaptureCaps(true),
				fn: func(_ context.Context, _ regex.Request) (regex.Match, error) {
					return bad, nil
				},
			}, nil
		}), []island.Rule{{Pattern: "^refs/.*"}}, island.Options{})
		if err != nil {
			t.Fatalf("Compile: %v", err)
		}
		_, err = cl.ClassifyRef(ctx, "refs/heads/main")
		if !errors.Is(err, object.ErrCallbackFailed) || !errors.As(err, &cbErr) || !errors.Is(cbErr.Cause, regex.ErrEngineFailed) {
			t.Fatalf("bad match #%d (%+v): got err=%v, want ErrCallbackFailed with Cause=ErrEngineFailed", i, bad, err)
		}
	}
}

type statefulNonConcurrentMatcher struct {
	inFlight atomic.Int32
	overlap  atomic.Bool
	scratch  []byte
}

func (m *statefulNonConcurrentMatcher) Capabilities() regex.Capabilities {
	return fullCaptureCaps(false)
}

func (m *statefulNonConcurrentMatcher) Search(_ context.Context, req regex.Request) (regex.Match, error) {
	if m.inFlight.Add(1) > 1 {
		m.overlap.Store(true)
	}
	defer m.inFlight.Add(-1)
	m.scratch = append(m.scratch[:0], req.Subject...)
	if len(m.scratch) == 0 {
		return regex.Match{}, nil
	}
	whole := regex.Span{Start: 0, End: len(m.scratch), Matched: true}
	return regex.Match{Matched: true, Range: whole, Groups: []regex.Span{whole}}, nil
}

type barrierConcurrentMatcher struct {
	entered atomic.Int32
	release chan struct{}
}

func (m *barrierConcurrentMatcher) Capabilities() regex.Capabilities {
	return fullCaptureCaps(true)
}

func (m *barrierConcurrentMatcher) Search(_ context.Context, req regex.Request) (regex.Match, error) {
	if m.entered.Add(1) == 2 {
		close(m.release)
	}
	<-m.release
	whole := regex.Span{Start: 0, End: len(req.Subject), Matched: true}
	return regex.Match{Matched: true, Range: whole, Groups: []regex.Span{whole}}, nil
}

func TestMatcherConcurrencySerializationAndParallelism(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Stateful matcher with ConcurrentSafe == false is serialized via regex.Serialize.
	stateful := &statefulNonConcurrentMatcher{}
	serClassifier, err := island.Compile(ctx, regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
		return stateful, nil
	}), []island.Rule{{Prefix: "ser", Pattern: "^refs/.*"}}, island.Options{})
	if err != nil {
		t.Fatalf("Compile stateful: %v", err)
	}

	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 25 {
				got, err := serClassifier.ClassifyRef(ctx, "refs/heads/main")
				if err != nil || len(got) != 1 || got[0] != "ser" {
					t.Errorf("ClassifyRef = (%v, %v), want ([ser], nil)", got, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if stateful.overlap.Load() {
		t.Fatalf("non-concurrent matcher experienced overlapping Search calls")
	}

	// 2. ConcurrentSafe == true runs without mutex serialization (two callers reach barrier together).
	barrier := &barrierConcurrentMatcher{release: make(chan struct{})}
	parClassifier, err := island.Compile(ctx, regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
		return barrier, nil
	}), []island.Rule{{Prefix: "par", Pattern: "^refs/.*"}}, island.Options{})
	if err != nil {
		t.Fatalf("Compile concurrent: %v", err)
	}
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := parClassifier.ClassifyRef(ctx, "refs/heads/main")
			if err != nil || len(got) != 1 || got[0] != "par" {
				t.Errorf("parallel ClassifyRef = (%v, %v)", got, err)
			}
		}()
	}
	wg.Wait()
}

type memObjectReader struct {
	format object.Format
	objs   map[object.ID]object.Object
}

func (r *memObjectReader) Format() object.Format { return r.format }

func (r *memObjectReader) Object(_ context.Context, id object.ID) (object.Object, error) {
	if obj, ok := r.objs[id]; ok {
		return obj, nil
	}
	return nil, &object.MissingObjectError{ID: id}
}

func TestDirectVsCompiledIslandEquivalenceAndEmptyCoreIsland(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := &memObjectReader{format: object.SHA1, objs: make(map[object.ID]object.Object)}
	put := func(objs ...object.Object) {
		for _, o := range objs {
			st.objs[o.ID()] = o
		}
	}

	blobCore, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("shared island payload 0123456789abcdef0123456789abcdef\nvariant core\n"))
	blobFork, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("shared island payload 0123456789abcdef0123456789abcdef\nvariant fork\n"))
	put(blobCore, blobFork)

	eCore, _ := object.NewEntry("file.txt", object.ModeRegular, blobCore)
	tCore, _ := object.NewTree(ctx, object.SHA1, []object.Entry{eCore})
	eFork, _ := object.NewEntry("file.txt", object.ModeRegular, blobFork)
	tFork, _ := object.NewTree(ctx, object.SHA1, []object.Entry{eFork})
	put(tCore, tFork)

	ident := object.Identity{Name: "A", Email: "a@b", When: object.RecordedTime{Seconds: 1700000000}}
	cCore, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: tCore, Author: ident, Committer: ident, Message: object.NewStringContent("core\n"),
	})
	cFork, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: tFork, Author: ident, Committer: ident, Message: object.NewStringContent("fork\n"),
	})
	tagCore, _ := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target: cCore, Name: "v1.0", Tagger: opt.Of(ident), Message: object.NewStringContent("release\n"),
	})
	put(cCore, cFork, tagCore)

	reqIDs := []object.ID{cFork.ID(), tFork.ID(), blobFork.ID(), tagCore.ID(), cCore.ID(), tCore.ID(), blobCore.ID()}

	// 0. Baseline without islands: verify delta search actually deltifies one blob against the other.
	noIslRes, err := pack.Write(ctx, st, reqIDs, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("baseline pack.Write without islands: %v", err)
	}
	sawBlobDelta := false
	for _, e := range noIslRes.Entries {
		if (e.ID == blobCore.ID() || e.ID == blobFork.ID()) && e.IsDelta {
			sawBlobDelta = true
		}
	}
	if !sawBlobDelta {
		t.Fatalf("expected blob deltification when islands are disabled")
	}

	// 1. Direct programmatic IslandMarks construction (using "" as the core island name).
	directOpts := pack.DefaultWriteOptions()
	directOpts.CoreIsland = opt.Of("")
	directOpts.IslandMarks = map[object.ID][]string{
		tagCore.ID(): {""},
		cFork.ID():   {"fork-1"},
	}
	directRes, err := pack.Write(ctx, st, reqIDs, directOpts)
	if err != nil {
		t.Fatalf("direct pack.Write: %v", err)
	}

	// 2. Compiled island rule construction (capture-free pattern -> "" island; capture pattern -> "fork-1").
	cl, err := island.Compile(ctx, newRecordingPOSIXCompiler(), []island.Rule{
		{Pattern: `^refs/tags/v.*`},
		{Pattern: `^refs/remotes/([^/]+)/heads/.*`},
	}, island.DefaultOptions())
	if err != nil {
		t.Fatalf("island.Compile: %v", err)
	}
	ruleOpts := pack.DefaultWriteOptions()
	ruleOpts.CoreIsland = opt.Of("")
	ruleOpts.IslandRefs = map[string]object.ID{
		"refs/tags/v1.0":                 tagCore.ID(),
		"refs/remotes/fork-1/heads/main": cFork.ID(),
	}
	ruleOpts.IslandClassifier = cl
	ruleRes, err := pack.Write(ctx, st, reqIDs, ruleOpts)
	if err != nil {
		t.Fatalf("rule pack.Write: %v", err)
	}

	if !bytes.Equal(directRes.PackBytes, ruleRes.PackBytes) {
		t.Fatalf("expected identical pack bytes from direct IslandMarks and compiled IslandClassifier")
	}

	coreSet := map[object.ID]bool{
		tagCore.ID(): true, cCore.ID(): true, tCore.ID(): true, blobCore.ID(): true,
	}
	seenNonCore := false
	for _, e := range directRes.Entries {
		if coreSet[e.ID] {
			if seenNonCore {
				t.Fatalf("core-island object %s emitted after non-core object", e.ID)
			}
		} else {
			seenNonCore = true
		}
		if (e.ID == blobCore.ID() || e.ID == blobFork.ID()) && e.IsDelta {
			t.Fatalf("cross-island delta emitted for %s against %s", e.ID, e.BaseID)
		}
	}
}

func TestRapidIslandCompileAndClassifyProperties(t *testing.T) {
	t.Parallel()
	comp := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
	rapid.Check(t, func(t *rapid.T) {
		ctx := context.Background()
		prefix1 := rapid.StringMatching(`[a-z0-9]{0,5}`).Draw(t, "prefix1")
		prefix2 := rapid.StringMatching(`[a-z0-9]{0,5}`).Draw(t, "prefix2")
		branch := rapid.StringMatching(`[a-z0-9]{1,8}`).Draw(t, "branch")
		anchored := rapid.Bool().Draw(t, "anchored")
		overrideLater := rapid.Bool().Draw(t, "overrideLater")

		pat := `refs/heads/(.*)`
		if anchored {
			pat = `^` + pat
		}
		rules := []island.Rule{
			{Prefix: prefix1, Pattern: pat},
		}
		if overrideLater {
			rules = append(rules, island.Rule{Prefix: prefix2, Pattern: pat})
		}

		cl, err := island.Compile(ctx, comp, rules, island.DefaultOptions())
		if err != nil {
			t.Fatalf("Compile: %v", err)
		}
		got, err := cl.ClassifyRef(ctx, "refs/heads/"+branch)
		if err != nil || len(got) != 1 {
			t.Fatalf("ClassifyRef = (%v, %v)", got, err)
		}
		winPrefix := prefix1
		if overrideLater {
			winPrefix = prefix2
		}
		want := branch
		if winPrefix != "" {
			want = winPrefix + "-" + branch
		}
		if got[0] != want {
			t.Fatalf("ClassifyRef = %q, want %q", got[0], want)
		}

		prefixedSubject := "other/refs/heads/" + branch
		prefixedGot, err := cl.ClassifyRef(ctx, prefixedSubject)
		if err != nil {
			t.Fatalf("ClassifyRef(%q): %v", prefixedSubject, err)
		}
		if anchored {
			if len(prefixedGot) != 0 {
				t.Fatalf("anchored rule matched prefixed ref %q: %v", prefixedSubject, prefixedGot)
			}
		} else {
			if len(prefixedGot) != 1 || prefixedGot[0] != want {
				t.Fatalf("unanchored rule on %q = %v, want [%q]", prefixedSubject, prefixedGot, want)
			}
		}
	})
}
