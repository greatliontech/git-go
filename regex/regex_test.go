package regex_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestEffectiveLocaleAndDefaultLimits(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-regex-inputs",
		"REQ-regex-compile-limits",
		"REQ-regex-posix-limits",
		"REQ-regex-readonly",
	)

	if got := regex.EffectiveLocale(""); got != regex.LocaleC {
		t.Fatalf("EffectiveLocale(\"\") = %q, want %q", got, regex.LocaleC)
	}
	if got := regex.EffectiveLocale("C.UTF-8"); got != regex.LocaleUTF8 {
		t.Fatalf("EffectiveLocale(\"C.UTF-8\") = %q, want %q", got, regex.LocaleUTF8)
	}

	defaults := regex.DefaultLimits()
	if defaults.MaxPatternBytes != 1<<20 ||
		defaults.MaxNesting != 256 ||
		defaults.MaxCompileHeap != 20<<20 ||
		defaults.MaxMatchSteps != 10_000_000 ||
		defaults.MaxMatchDepth != 10_000_000 ||
		defaults.MaxMatchHeap != 20<<20 {
		t.Fatalf("unexpected DefaultLimits: %+v", defaults)
	}
	if err := defaults.Validate("posix", regex.DialectERE, "test"); err != nil {
		t.Fatalf("DefaultLimits.Validate: %v", err)
	}

	// (Limits).WithDefaults fills zero fields from defaults while preserving explicit positive overrides.
	if got := (regex.Limits{}).WithDefaults(defaults); got != defaults {
		t.Fatalf("(Limits{}).WithDefaults(defaults) = %+v, want %+v", got, defaults)
	}
	partial := (regex.Limits{
		MaxPatternBytes: 4096,
		MaxMatchSteps:   1234,
	}).WithDefaults(defaults)
	if partial.MaxPatternBytes != 4096 ||
		partial.MaxNesting != defaults.MaxNesting ||
		partial.MaxCompileHeap != defaults.MaxCompileHeap ||
		partial.MaxMatchSteps != 1234 ||
		partial.MaxMatchDepth != defaults.MaxMatchDepth ||
		partial.MaxMatchHeap != defaults.MaxMatchHeap {
		t.Fatalf("partial WithDefaults = %+v, want overrides preserved and zero fields defaulted from %+v", partial, defaults)
	}
	allSet := regex.Limits{
		MaxPatternBytes: 1,
		MaxNesting:      2,
		MaxCompileHeap:  3,
		MaxMatchSteps:   4,
		MaxMatchDepth:   5,
		MaxMatchHeap:    6,
	}
	if got := allSet.WithDefaults(defaults); got != allSet {
		t.Fatalf("allSet.WithDefaults = %+v, want %+v", got, allSet)
	}

	negCases := []regex.Limits{
		{MaxPatternBytes: -1},
		{MaxNesting: -1},
		{MaxCompileHeap: -1},
		{MaxMatchSteps: -1},
		{MaxMatchDepth: -1},
		{MaxMatchHeap: -1},
	}
	for i, lim := range negCases {
		err := lim.Validate("eng", regex.DialectERE, "orig")
		if !errors.Is(err, regex.ErrInvalidPattern) {
			t.Fatalf("negCases[%d].Validate = %v, want ErrInvalidPattern", i, err)
		}
	}
}

func TestRequestBoundsAndCompilerFunc(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	req := regex.NewRequest("abcdef")
	if s, e, ok := req.Bounds(); !ok || s != 0 || e != 6 {
		t.Fatalf("NewRequest.Bounds = (%d, %d, %v), want (0, 6, true)", s, e, ok)
	}

	validIntervals := []regex.Request{
		regex.NewIntervalRequest("abcdef", 0, 0),
		regex.NewIntervalRequest("abcdef", 2, 5),
		regex.NewIntervalRequest("abcdef", 6, 6),
	}
	for _, r := range validIntervals {
		iv := r.Interval.ValueOrZero()
		if s, e, ok := r.Bounds(); !ok || s != iv.Start || e != iv.End {
			t.Fatalf("Bounds(%+v) = (%d, %d, %v)", r, s, e, ok)
		}
	}

	invalidIntervals := []regex.Request{
		regex.NewIntervalRequest("abcdef", -1, 2),
		regex.NewIntervalRequest("abcdef", 4, 3),
		regex.NewIntervalRequest("abcdef", 0, 7),
	}
	for _, r := range invalidIntervals {
		if _, _, ok := r.Bounds(); ok {
			t.Fatalf("Bounds(%+v) = true, want false", r)
		}
	}

	var nilComp regex.CompilerFunc
	if _, err := nilComp.Compile(ctx, "a", regex.CompileOptions{Dialect: regex.DialectERE}); !errors.Is(err, regex.ErrCapabilityUnavailable) {
		t.Fatalf("nil CompilerFunc.Compile = %v, want ErrCapabilityUnavailable", err)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on CompilerFunc.Compile(nil ctx)")
			}
		}()
		var nilCtx context.Context
		_, _ = nilComp.Compile(nilCtx, "a", regex.CompileOptions{})
	}()
}

func TestBooleanMatcherCapabilitiesPrecedenceAndContextRefusal(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-regex-provider",
		"REQ-regex-provider-capabilities",
		"REQ-regex-provider-boolean",
		"REQ-regex-provider-unavailable",
		"REQ-regex-provider-answer",
		"REQ-regex-match-endings",
		"REQ-regex-match-precedence",
	)
	ctx := context.Background()

	bm := regex.NewBooleanMatcher(true, func(_ context.Context, subject string) (bool, error) {
		return strings.HasPrefix(subject, "ok:"), nil
	})
	caps := bm.Capabilities()
	if caps.Ranges || caps.Captures || caps.SubjectContext || caps.UTF8 || !caps.ConcurrentSafe {
		t.Fatalf("unexpected BooleanMatcher capabilities: %+v", caps)
	}

	got, err := bm.Search(ctx, regex.NewRequest("ok:value"))
	if err != nil || !got.Matched || got.Range.Matched || len(got.Groups) != 0 {
		t.Fatalf("BooleanMatcher match = (%+v, %v)", got, err)
	}
	if err := regex.ValidateMatch(regex.NewRequest("ok:value"), caps, got); err != nil {
		t.Fatalf("ValidateMatch(boolean) = %v", err)
	}

	// Full-subject explicit interval [0, len] is permitted; proper sub-interval, NotBOL, and NotEOL are refused.
	fullInterval := regex.NewIntervalRequest("ok:x", 0, 4)
	if res, err := bm.Search(ctx, fullInterval); err != nil || !res.Matched {
		t.Fatalf("BooleanMatcher full interval = (%+v, %v)", res, err)
	}

	unavailableReqs := []regex.Request{
		regex.NewIntervalRequest("ok:x", 1, 4),
		regex.NewIntervalRequest("ok:x", 0, 3),
		{Subject: "ok:x", NotBOL: true},
		{Subject: "ok:x", NotEOL: true},
	}
	for _, r := range unavailableReqs {
		_, err := bm.Search(ctx, r)
		var capErr *regex.CapabilityUnavailableError
		if !errors.Is(err, regex.ErrCapabilityUnavailable) || !errors.As(err, &capErr) || capErr.Capability != "subject_context" {
			t.Fatalf("BooleanMatcher(%+v) = %v, want CapabilityUnavailableError(subject_context)", r, err)
		}
	}

	// Invalid interval bounds fail as ErrEngineFailed.
	if _, err := bm.Search(ctx, regex.NewIntervalRequest("abc", 2, 1)); !errors.Is(err, regex.ErrEngineFailed) {
		t.Fatalf("BooleanMatcher invalid interval = %v, want ErrEngineFailed", err)
	}

	// Nil predicate fails as ErrEngineFailed.
	nilBM := regex.NewBooleanMatcher(false, nil)
	if _, err := nilBM.Search(ctx, regex.NewRequest("abc")); !errors.Is(err, regex.ErrEngineFailed) {
		t.Fatalf("nil BooleanMatcher = %v, want ErrEngineFailed", err)
	}

	// Pre-call and post-call cancellation precedence (REQ-regex-match-precedence).
	cancCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := bm.Search(cancCtx, regex.NewRequest("ok:x")); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-cancelled BooleanMatcher = %v, want context.Canceled", err)
	}

	postCtx, postCancel := context.WithCancel(ctx)
	postBM := regex.NewBooleanMatcher(true, func(_ context.Context, _ string) (bool, error) {
		postCancel()
		return true, nil
	})
	if _, err := postBM.Search(postCtx, regex.NewRequest("ok:x")); !errors.Is(err, context.Canceled) {
		t.Fatalf("post-cancelled BooleanMatcher = %v, want context.Canceled", err)
	}

	// Underlying error cause is preserved inside ErrEngineFailed, while regex sentinels pass through.
	sentinelCause := errors.New("boom")
	errBM := regex.NewBooleanMatcher(true, func(_ context.Context, _ string) (bool, error) {
		return false, sentinelCause
	})
	if _, err := errBM.Search(ctx, regex.NewRequest("x")); !errors.Is(err, regex.ErrEngineFailed) || !errors.Is(err, sentinelCause) {
		t.Fatalf("errBM = %v, want ErrEngineFailed wrapping cause", err)
	}

	costlyBM := regex.NewBooleanMatcher(true, func(_ context.Context, _ string) (bool, error) {
		return false, &regex.PatternTooCostlyError{Phase: "match", Limit: "steps", Bound: 10}
	})
	if _, err := costlyBM.Search(ctx, regex.NewRequest("x")); !errors.Is(err, regex.ErrPatternTooCostly) {
		t.Fatalf("costlyBM = %v, want ErrPatternTooCostly", err)
	}
}

type nonConcurrentTestMatcher struct {
	inFlight atomic.Int32
	overlap  atomic.Bool
}

func (m *nonConcurrentTestMatcher) Capabilities() regex.Capabilities {
	return regex.Capabilities{Ranges: true, ConcurrentSafe: false}
}

func (m *nonConcurrentTestMatcher) Search(_ context.Context, req regex.Request) (regex.Match, error) {
	if m.inFlight.Add(1) > 1 {
		m.overlap.Store(true)
	}
	defer m.inFlight.Add(-1)
	return regex.Match{
		Matched: true,
		Range:   regex.Span{Start: 0, End: len(req.Subject), Matched: true},
	}, nil
}

func TestSerializeConcurrencyAndPassthrough(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-regex-provider-lifecycle",
		"REQ-regex-provider-serialization",
	)
	ctx := context.Background()

	if regex.Serialize(nil) != nil {
		t.Fatal("Serialize(nil) must return nil")
	}

	safe := regex.NewBooleanMatcher(true, func(_ context.Context, _ string) (bool, error) { return true, nil })
	if regex.Serialize(safe) != safe {
		t.Fatal("Serialize on ConcurrentSafe matcher must return original matcher")
	}

	unsafe := &nonConcurrentTestMatcher{}
	wrapped := regex.Serialize(unsafe)
	if !wrapped.Capabilities().ConcurrentSafe || !wrapped.Capabilities().Ranges {
		t.Fatalf("unexpected serialized capabilities: %+v", wrapped.Capabilities())
	}

	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 40 {
				res, err := wrapped.Search(ctx, regex.NewRequest("subject"))
				if err != nil || !res.Matched {
					t.Errorf("Search = (%+v, %v)", res, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if unsafe.overlap.Load() {
		t.Fatal("Serialize allowed concurrent Search calls on non-concurrent matcher")
	}
}

func TestValidateMatch(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-regex-provider-answer",
		"REQ-regex-match-success",
		"REQ-regex-match-endings",
	)

	req := regex.NewIntervalRequest("0123456789", 2, 8)
	req.MaxGroups = -1
	fullCaps := regex.Capabilities{Ranges: true, Captures: true, SubjectContext: true}
	boolCaps := regex.Capabilities{}

	// Unmatched result is valid.
	if err := regex.ValidateMatch(req, fullCaps, regex.Match{Matched: false}); err != nil {
		t.Fatalf("ValidateMatch(unmatched) = %v", err)
	}

	// Valid match with participating and non-participating groups.
	validMatch := regex.Match{
		Matched: true,
		Range:   regex.Span{Start: 3, End: 7, Matched: true},
		Groups: []regex.Span{
			{Start: 3, End: 7, Matched: true},
			{Matched: false},
			{Start: 4, End: 6, Matched: true},
		},
	}
	if err := regex.ValidateMatch(req, fullCaps, validMatch); err != nil {
		t.Fatalf("ValidateMatch(valid) = %v", err)
	}

	badCases := []struct {
		name string
		req  regex.Request
		caps regex.Capabilities
		m    regex.Match
	}{
		{
			name: "invalid request bounds",
			req:  regex.NewIntervalRequest("abc", 3, 1),
			caps: fullCaps,
			m:    regex.Match{Matched: false},
		},
		{
			name: "missing overall Range when Ranges=true",
			req:  req,
			caps: fullCaps,
			m:    regex.Match{Matched: true},
		},
		{
			name: "Range before interval start",
			req:  req,
			caps: fullCaps,
			m:    regex.Match{Matched: true, Range: regex.Span{Start: 1, End: 5, Matched: true}},
		},
		{
			name: "Range inverted",
			req:  req,
			caps: fullCaps,
			m:    regex.Match{Matched: true, Range: regex.Span{Start: 6, End: 4, Matched: true}},
		},
		{
			name: "Range past interval end",
			req:  req,
			caps: fullCaps,
			m:    regex.Match{Matched: true, Range: regex.Span{Start: 3, End: 9, Matched: true}},
		},
		{
			name: "fabricated Range on boolean matcher",
			req:  regex.NewRequest("abc"),
			caps: boolCaps,
			m:    regex.Match{Matched: true, Range: regex.Span{Start: 0, End: 1, Matched: true}},
		},
		{
			name: "Groups returned without Captures capability",
			req:  req,
			caps: regex.Capabilities{Ranges: true},
			m: regex.Match{
				Matched: true,
				Range:   regex.Span{Start: 3, End: 5, Matched: true},
				Groups:  []regex.Span{{Start: 3, End: 5, Matched: true}},
			},
		},
		{
			name: "Groups[0] unmatched",
			req:  req,
			caps: fullCaps,
			m: regex.Match{
				Matched: true,
				Range:   regex.Span{Start: 3, End: 5, Matched: true},
				Groups:  []regex.Span{{Matched: false}},
			},
		},
		{
			name: "Groups[0] differs from Range",
			req:  req,
			caps: fullCaps,
			m: regex.Match{
				Matched: true,
				Range:   regex.Span{Start: 3, End: 5, Matched: true},
				Groups:  []regex.Span{{Start: 3, End: 4, Matched: true}},
			},
		},
		{
			name: "capture group out of bounds",
			req:  req,
			caps: fullCaps,
			m: regex.Match{
				Matched: true,
				Range:   regex.Span{Start: 3, End: 5, Matched: true},
				Groups: []regex.Span{
					{Start: 3, End: 5, Matched: true},
					{Start: 3, End: 9, Matched: true},
				},
			},
		},
		{
			name: "non-participating capture with non-zero coordinates",
			req:  req,
			caps: fullCaps,
			m: regex.Match{
				Matched: true,
				Range:   regex.Span{Start: 3, End: 5, Matched: true},
				Groups: []regex.Span{
					{Start: 3, End: 5, Matched: true},
					{Start: -1, End: 2, Matched: false},
				},
			},
		},
		{
			name: "unmatched result with non-zero Range",
			req:  req,
			caps: fullCaps,
			m: regex.Match{
				Matched: false,
				Range:   regex.Span{Start: 3, End: 5, Matched: true},
			},
		},
		{
			name: "unmatched result with non-empty Groups",
			req:  req,
			caps: fullCaps,
			m: regex.Match{
				Matched: false,
				Groups:  []regex.Span{{Start: 3, End: 5, Matched: true}},
			},
		},
		{
			name: "Groups exceeding MaxGroups=0",
			req:  regex.NewIntervalRequest("0123456789", 2, 8),
			caps: fullCaps,
			m: regex.Match{
				Matched: true,
				Range:   regex.Span{Start: 3, End: 5, Matched: true},
				Groups:  []regex.Span{{Start: 3, End: 5, Matched: true}},
			},
		},
		{
			name: "Groups exceeding MaxGroups=1",
			req: func() regex.Request {
				r := regex.NewIntervalRequest("0123456789", 2, 8)
				r.MaxGroups = 1
				return r
			}(),
			caps: fullCaps,
			m: regex.Match{
				Matched: true,
				Range:   regex.Span{Start: 3, End: 5, Matched: true},
				Groups: []regex.Span{
					{Start: 3, End: 5, Matched: true},
					{Start: 3, End: 4, Matched: true},
				},
			},
		},
	}

	for _, tc := range badCases {
		if err := regex.ValidateMatch(tc.req, tc.caps, tc.m); !errors.Is(err, regex.ErrEngineFailed) {
			t.Fatalf("%s: ValidateMatch = %v, want ErrEngineFailed", tc.name, err)
		}
	}
}

func TestValidateMatchRapidProperties(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		subjLen := rapid.IntRange(0, 32).Draw(rt, "subjLen")
		subj := strings.Repeat("x", subjLen)
		start := rapid.IntRange(0, subjLen).Draw(rt, "start")
		end := rapid.IntRange(start, subjLen).Draw(rt, "end")
		req := regex.NewIntervalRequest(subj, start, end)
		req.MaxGroups = -1

		rStart := rapid.IntRange(start, end).Draw(rt, "rStart")
		rEnd := rapid.IntRange(rStart, end).Draw(rt, "rEnd")
		whole := regex.Span{Start: rStart, End: rEnd, Matched: true}
		m := regex.Match{
			Matched: true,
			Range:   whole,
			Groups:  []regex.Span{whole, {Matched: false}},
		}
		caps := regex.Capabilities{Ranges: true, Captures: true, SubjectContext: true}
		if err := regex.ValidateMatch(req, caps, m); err != nil {
			rt.Fatalf("ValidateMatch rejected valid match: %v", err)
		}
	})
}

func TestBooleanMatcherInternalTimeoutVsCallerCancellation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-regex-match-endings",
		"REQ-regex-match-precedence",
	)

	// Internal child DeadlineExceeded/Canceled while caller ctx is still active
	// must classify as *EngineFailedError (preserving cause), never false caller cancellation.
	for _, internalErr := range []error{context.DeadlineExceeded, context.Canceled} {
		m := regex.NewBooleanMatcher(true, func(_ context.Context, _ string) (bool, error) {
			return false, internalErr
		})
		_, err := m.Search(context.Background(), regex.NewRequest("subject"))
		var engErr *regex.EngineFailedError
		if !errors.Is(err, regex.ErrEngineFailed) || !errors.As(err, &engErr) || !errors.Is(err, internalErr) {
			t.Fatalf("internal %v under active ctx = %v, want *EngineFailedError wrapping %v", internalErr, err, internalErr)
		}
	}

	// Caller cancellation raised: Search propagates caller cancellation cleanly.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	m := regex.NewBooleanMatcher(true, func(_ context.Context, _ string) (bool, error) {
		return false, context.DeadlineExceeded
	})
	if _, err := m.Search(canceledCtx, regex.NewRequest("subject")); !errors.Is(err, context.Canceled) || errors.Is(err, regex.ErrEngineFailed) {
		t.Fatalf("caller canceled Search = %v, want context.Canceled", err)
	}
}
