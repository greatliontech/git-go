// Package regex defines the regular-expression and literal byte-pattern
// provider contract shared across git-go subsystems, together with a fixed-byte
// literal adapter.
//
// Consumers accept compiled [Matcher] values directly or compile patterns
// through an explicitly supplied [Compiler], keeping matching independent of
// global registries, ambient locale state, Go's [regexp] engine, and external C
// libraries such as libc regex or PCRE2.
//
// [Matcher] pairs Capabilities and Search on a single two-method interface so
// every compiled matcher reports feature and concurrency guarantees
// ([Capabilities]) bound to that exact compiled automaton instance rather than
// relying on separate engine-wide metadata that could drift per pattern or
// compile option.
package regex

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/greatliontech/git-go/lib/opt"
)

// Dialect names a regular-expression or literal pattern language profile.
type Dialect string

// Standard pattern dialect identifiers.
const (
	DialectBRE   Dialect = "BRE"
	DialectERE   Dialect = "ERE"
	DialectPerl  Dialect = "PCRE2"
	DialectGo    Dialect = "Go"
	DialectFixed Dialect = "fixed"
)

// Locale names an explicit character and case-folding locale profile.
type Locale string

// Supported locale profiles.
const (
	LocaleC    Locale = "C"
	LocaleUTF8 Locale = "C.UTF-8"
)

// EffectiveLocale returns [LocaleC] when raw is empty and Locale(raw) otherwise.
func EffectiveLocale(raw string) Locale {
	if raw == "" {
		return LocaleC
	}
	return Locale(raw)
}

// Default compilation and matching resource bounds for shipped pure-Go engines.
const (
	defaultMaxPatternBytes int64 = 1 << 20
	defaultMaxNesting      int   = 256
	defaultCompileHeap     int64 = 20 << 20
	defaultMatchSteps      int64 = 10_000_000
	defaultMatchDepth      int64 = 10_000_000
	defaultMatchHeap       int64 = 20 << 20
)

// Limits specifies finite non-negative compilation and matching resource bounds
// carried across the [Compiler] SPI.
//
// Zero fields leave engine-specific defaults in effect; negative fields are
// rejected as invalid options ([*InvalidPatternError]). Each provider enforces
// the bounds applicable to its execution model: [CompileFixed] enforces
// MaxPatternBytes; `regex/stdlib` enforces MaxPatternBytes, MaxNesting,
// `regexp/syntax` program/repetition size caps, and per-start-position
// MaxMatchSteps; external backtracking or custom-allocator providers (such as
// PCRE2) additionally enforce MaxCompileHeap, MaxMatchDepth, and MaxMatchHeap.
type Limits struct {
	MaxPatternBytes int64
	MaxNesting      int
	MaxCompileHeap  int64
	MaxMatchSteps   int64
	MaxMatchDepth   int64
	MaxMatchHeap    int64
}

// DefaultLimits returns baseline positive compilation and matching bounds
// across all six [Limits] dimensions (`1 MiB` pattern bytes, `256` nesting
// depth, `20 MiB` compile/match heap, and `10,000,000` match steps/depth).
func DefaultLimits() Limits {
	return Limits{
		MaxPatternBytes: defaultMaxPatternBytes,
		MaxNesting:      defaultMaxNesting,
		MaxCompileHeap:  defaultCompileHeap,
		MaxMatchSteps:   defaultMatchSteps,
		MaxMatchDepth:   defaultMatchDepth,
		MaxMatchHeap:    defaultMatchHeap,
	}
}

// WithDefaults returns l with any zero fields populated from defaults.
func (l Limits) WithDefaults(defaults Limits) Limits {
	out := l
	if out.MaxPatternBytes == 0 {
		out.MaxPatternBytes = defaults.MaxPatternBytes
	}
	if out.MaxNesting == 0 {
		out.MaxNesting = defaults.MaxNesting
	}
	if out.MaxCompileHeap == 0 {
		out.MaxCompileHeap = defaults.MaxCompileHeap
	}
	if out.MaxMatchSteps == 0 {
		out.MaxMatchSteps = defaults.MaxMatchSteps
	}
	if out.MaxMatchDepth == 0 {
		out.MaxMatchDepth = defaults.MaxMatchDepth
	}
	if out.MaxMatchHeap == 0 {
		out.MaxMatchHeap = defaults.MaxMatchHeap
	}
	return out
}

// Validate rejects any negative limit field with [*InvalidPatternError].
func (l Limits) Validate(engine string, dialect Dialect, origin string) error {
	check := func(name string, val int64) error {
		if val < 0 {
			return &InvalidPatternError{
				Engine:  engine,
				Dialect: dialect,
				Origin:  origin,
				Detail:  fmt.Sprintf("negative %s limit %d", name, val),
			}
		}
		return nil
	}
	if err := check("MaxPatternBytes", l.MaxPatternBytes); err != nil {
		return err
	}
	if err := check("MaxNesting", int64(l.MaxNesting)); err != nil {
		return err
	}
	if err := check("MaxCompileHeap", l.MaxCompileHeap); err != nil {
		return err
	}
	if err := check("MaxMatchSteps", l.MaxMatchSteps); err != nil {
		return err
	}
	if err := check("MaxMatchDepth", l.MaxMatchDepth); err != nil {
		return err
	}
	return check("MaxMatchHeap", l.MaxMatchHeap)
}

// CompileOptions configures pattern compilation on a [Compiler].
type CompileOptions struct {
	Dialect         Dialect
	CaseInsensitive bool
	Newline         bool
	UTF8            bool
	Locale          Locale
	Origin          string
	Limits          Limits
}

// DefaultCompileOptions returns zero-initialized [CompileOptions].
func DefaultCompileOptions() CompileOptions {
	return CompileOptions{}
}

// Capabilities declares the features and concurrency guarantees supported by a
// [Matcher].
type Capabilities struct {
	Ranges         bool
	Captures       bool
	SubjectContext bool
	UTF8           bool
	ConcurrentSafe bool
}

// Span is a zero-based half-open byte range [Start, End) within Request.Subject.
// Non-participating spans have Matched == false, Start == 0, and End == 0.
type Span struct {
	Start   int
	End     int
	Matched bool
}

// Match holds the outcome of a [Matcher.Search] call.
//
// When Matched is true and the matcher supports occurrence ranges, Range holds
// the whole-match byte span. When capture groups are populated, Groups[0] equals
// Range and Groups[1..N] hold capture groups 1..N with Matched == false for
// non-participating groups.
type Match struct {
	Matched bool
	Range   Span
	Groups  []Span
}

// Interval is a zero-based search interval [Start, End] within [Request.Subject].
type Interval struct {
	Start int
	End   int
}

// Request describes a single search invocation against Subject.
//
// When Interval is unset, the search interval is [0, len(Subject)]. When
// Interval is set, the search interval is [Interval.Start, Interval.End] within
// Subject, and all returned [Span] offsets remain relative to Subject.
//
// MaxGroups controls capture extraction: 0 requests no Groups slice, 1 requests
// at most the whole-match entry Groups[0], n > 1 requests up to n entries
// Groups[0..n-1], and negative values request all groups.
type Request struct {
	Subject   string
	Interval  opt.Val[Interval]
	NotBOL    bool
	NotEOL    bool
	MaxGroups int
}

// NewRequest constructs a full-subject [Request] for subject.
func NewRequest(subject string) Request {
	return Request{Subject: subject}
}

// NewIntervalRequest constructs a [Request] searching [start, end] within subject.
func NewIntervalRequest(subject string, start, end int) Request {
	return Request{
		Subject:  subject,
		Interval: opt.Of(Interval{Start: start, End: end}),
	}
}

// Bounds returns the effective search interval [start, end] within r.Subject
// and reports whether it satisfies 0 <= start <= end <= len(r.Subject).
func (r Request) Bounds() (start, end int, ok bool) {
	iv, hasIV := r.Interval.Get()
	if !hasIV {
		return 0, len(r.Subject), true
	}
	if iv.Start < 0 || iv.Start > iv.End || iv.End > len(r.Subject) {
		return 0, 0, false
	}
	return iv.Start, iv.End, true
}

// Matcher evaluates a compiled pattern or boolean predicate against a subject.
type Matcher interface {
	Capabilities() Capabilities
	Search(ctx context.Context, req Request) (Match, error)
}

// Compiler compiles a pattern string and [CompileOptions] into a [Matcher].
type Compiler interface {
	Compile(ctx context.Context, pattern string, opts CompileOptions) (Matcher, error)
}

// CompilerFunc adapts a function to [Compiler].
type CompilerFunc func(ctx context.Context, pattern string, opts CompileOptions) (Matcher, error)

// Compile calls f(ctx, pattern, opts), or returns [*CapabilityUnavailableError]
// if f is nil.
func (f CompilerFunc) Compile(ctx context.Context, pattern string, opts CompileOptions) (Matcher, error) {
	if ctx == nil {
		panic("regex: nil context.Context in CompilerFunc.Compile is misuse")
	}
	if f == nil {
		return nil, &CapabilityUnavailableError{
			Capability: "compiler",
			Dialect:    opts.Dialect,
			Detail:     "nil CompilerFunc",
		}
	}
	return f(ctx, pattern, opts)
}

type booleanMatcher struct {
	concurrentSafe bool
	fn             func(ctx context.Context, subject string) (bool, error)
}

// NewBooleanMatcher adapts a boolean-only admission predicate to [Matcher]
// without fabricating match ranges.
//
// Any request requiring sub-interval slicing, NotBOL, or NotEOL fails with
// [*CapabilityUnavailableError] naming "subject_context".
func NewBooleanMatcher(concurrentSafe bool, fn func(ctx context.Context, subject string) (bool, error)) Matcher {
	return &booleanMatcher{
		concurrentSafe: concurrentSafe,
		fn:             fn,
	}
}

func (m *booleanMatcher) Capabilities() Capabilities {
	return Capabilities{ConcurrentSafe: m.concurrentSafe}
}

func (m *booleanMatcher) Search(ctx context.Context, req Request) (Match, error) {
	if ctx == nil {
		panic("regex: nil context.Context in Matcher.Search is misuse")
	}
	if err := ctx.Err(); err != nil {
		return Match{}, err
	}
	start, end, ok := req.Bounds()
	if !ok {
		iv := req.Interval.ValueOrZero()
		return Match{}, &EngineFailedError{
			Engine: "boolean",
			Detail: fmt.Sprintf("invalid request interval [%d, %d] for subject length %d", iv.Start, iv.End, len(req.Subject)),
		}
	}
	if (req.Interval.IsSet() && (start != 0 || end != len(req.Subject))) || req.NotBOL || req.NotEOL {
		return Match{}, &CapabilityUnavailableError{
			Capability: "subject_context",
			Detail:     "boolean matcher requires full-subject unanchored context",
		}
	}
	if m.fn == nil {
		return Match{}, &EngineFailedError{
			Engine: "boolean",
			Detail: "nil boolean matcher function",
		}
	}
	matched, err := m.fn(ctx, req.Subject)
	if err != nil {
		if ctx.Err() != nil {
			if errors.Is(err, ctx.Err()) {
				return Match{}, err
			}
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return Match{}, ctx.Err()
			}
		}
		if errors.Is(err, ErrPatternTooCostly) || errors.Is(err, ErrEngineFailed) || errors.Is(err, ErrCapabilityUnavailable) {
			return Match{}, err
		}
		return Match{}, &EngineFailedError{
			Engine: "boolean",
			Detail: err.Error(),
			Err:    err,
		}
	}
	if err := ctx.Err(); err != nil {
		return Match{}, err
	}
	return Match{Matched: matched}, nil
}

type serializedMatcher struct {
	mu    sync.Mutex
	inner Matcher
}

// Serialize returns m unchanged when m is nil or declares ConcurrentSafe, and
// otherwise wraps m in a mutex-serialized [Matcher] whose Capabilities report
// ConcurrentSafe == true.
func Serialize(m Matcher) Matcher {
	if m == nil || m.Capabilities().ConcurrentSafe {
		return m
	}
	return &serializedMatcher{inner: m}
}

func (s *serializedMatcher) Capabilities() Capabilities {
	caps := s.inner.Capabilities()
	caps.ConcurrentSafe = true
	return caps
}

func (s *serializedMatcher) Search(ctx context.Context, req Request) (Match, error) {
	if ctx == nil {
		panic("regex: nil context.Context in Matcher.Search is misuse")
	}
	if err := ctx.Err(); err != nil {
		return Match{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.Search(ctx, req)
}

// ValidateMatch checks that m is structurally consistent with req.Bounds() and
// caps, returning [*EngineFailedError] if an untrusted provider returned
// out-of-bounds or inconsistent spans.
func ValidateMatch(req Request, caps Capabilities, m Match) error {
	start, end, ok := req.Bounds()
	if !ok {
		iv := req.Interval.ValueOrZero()
		return &EngineFailedError{
			Detail: fmt.Sprintf("invalid request interval [%d, %d] for subject length %d", iv.Start, iv.End, len(req.Subject)),
		}
	}
	if !m.Matched {
		if m.Range.Matched || m.Range.Start != 0 || m.Range.End != 0 {
			return &EngineFailedError{Detail: "unmatched result returned non-zero Range"}
		}
		if len(m.Groups) > 0 {
			return &EngineFailedError{Detail: "unmatched result returned non-empty Groups"}
		}
		return nil
	}
	if caps.Ranges {
		if !m.Range.Matched {
			return &EngineFailedError{Detail: "matched result missing overall range"}
		}
		if m.Range.Start < start || m.Range.Start > m.Range.End || m.Range.End > end {
			return &EngineFailedError{
				Detail: fmt.Sprintf("overall range [%d, %d] out of bounds [%d, %d]", m.Range.Start, m.Range.End, start, end),
			}
		}
	} else if m.Range.Matched || m.Range.Start != 0 || m.Range.End != 0 {
		return &EngineFailedError{Detail: "matcher without Ranges capability returned non-zero Range"}
	}

	if req.MaxGroups >= 0 && len(m.Groups) > req.MaxGroups {
		return &EngineFailedError{
			Detail: fmt.Sprintf("matcher returned %d capture groups exceeding MaxGroups %d", len(m.Groups), req.MaxGroups),
		}
	}
	if len(m.Groups) == 0 {
		return nil
	}
	if !caps.Captures {
		return &EngineFailedError{Detail: "matcher without Captures capability returned Groups"}
	}
	if !m.Groups[0].Matched {
		return &EngineFailedError{Detail: "Groups[0] must be matched when Groups is non-empty"}
	}
	if caps.Ranges && m.Groups[0] != m.Range {
		return &EngineFailedError{
			Detail: fmt.Sprintf("Groups[0] %+v does not equal Range %+v", m.Groups[0], m.Range),
		}
	}
	for i, g := range m.Groups {
		if g.Matched {
			if g.Start < start || g.Start > g.End || g.End > end {
				return &EngineFailedError{
					Detail: fmt.Sprintf("capture group %d span [%d, %d] out of bounds [%d, %d]", i, g.Start, g.End, start, end),
				}
			}
		} else if g.Start != 0 || g.End != 0 {
			return &EngineFailedError{
				Detail: fmt.Sprintf("non-participating capture group %d has non-zero span [%d, %d]", i, g.Start, g.End),
			}
		}
	}
	return nil
}
