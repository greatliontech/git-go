package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/pcre-go"
)

const pcreEngineName = "pcre-go"

func defaultPCRELimits() regex.Limits {
	return regex.Limits{
		MaxPatternBytes: 1 << 20,
		MaxNesting:      250,
		MaxCompileHeap:  20 << 20,
		MaxMatchSteps:   10_000_000,
		MaxMatchDepth:   10_000_000,
		MaxMatchHeap:    20_000_000 * 1024,
	}
}

// pcreCompiler adapts github.com/greatliontech/pcre-go to git-go's regex.Compiler
// contract so grep, log, and diff pickaxe can execute Perl-compatible patterns
// without pulling a PCRE dependency into core git-go packages.
type pcreCompiler struct{}

func (pcreCompiler) Compile(ctx context.Context, pattern string, opts regex.CompileOptions) (regex.Matcher, error) {
	if ctx == nil {
		panic("pcreCompiler: nil context.Context in Compile")
	}
	dialect := opts.Dialect
	if dialect == "" {
		dialect = regex.DialectPerl
	}
	if err := opts.Limits.Validate(pcreEngineName, dialect, opts.Origin); err != nil {
		return nil, err
	}
	if dialect != regex.DialectPerl {
		return nil, &regex.CapabilityUnavailableError{
			Capability: "dialect",
			Dialect:    opts.Dialect,
			Detail:     fmt.Sprintf("%s supports only %q", pcreEngineName, regex.DialectPerl),
		}
	}

	effLimits := opts.Limits.WithDefaults(defaultPCRELimits())
	if int64(len(pattern)) > effLimits.MaxPatternBytes {
		return nil, &regex.PatternTooCostlyError{
			Engine:      pcreEngineName,
			Dialect:     dialect,
			Phase:       "compile",
			Limit:       "pattern_bytes",
			Bound:       effLimits.MaxPatternBytes,
			Observed:    int64(len(pattern)),
			HasObserved: true,
			Origin:      opts.Origin,
		}
	}

	// Translate git-go's resource limits into PCRE2 compile and execution policies
	// so adversarial or runaway patterns fail safely with PatternTooCostlyError.
	compPolicy, err := pcre.NewCompilePolicy(pcre.CompilePolicyLimits{
		MaxWork:        pcre.UnlimitedLimit[uint64](),
		MaxMemoryBytes: pcre.BoundedLimit(uint64(effLimits.MaxCompileHeap)),
		MaxParensNest:  pcre.BoundedLimit(uint32(effLimits.MaxNesting)),
	})
	if err != nil {
		return nil, &regex.EngineFailedError{
			Engine:  pcreEngineName,
			Dialect: dialect,
			Origin:  opts.Origin,
			Detail:  err.Error(),
			Err:     err,
		}
	}
	execPolicy, err := pcre.NewExecPolicy(pcre.ExecPolicyLimits{
		MaxWork:        pcre.BoundedLimit(uint64(effLimits.MaxMatchSteps)),
		MaxDepth:       pcre.BoundedLimit(uint64(effLimits.MaxMatchDepth)),
		MaxMemoryBytes: pcre.BoundedLimit(uint64(effLimits.MaxMatchHeap)),
	})
	if err != nil {
		return nil, &regex.EngineFailedError{
			Engine:  pcreEngineName,
			Dialect: dialect,
			Origin:  opts.Origin,
			Detail:  err.Error(),
			Err:     err,
		}
	}

	compCfg := pcre.CompileConfig{
		UTF:              opts.UTF8,
		UCP:              opts.UTF8,
		MatchInvalidUTF:  opts.UTF8,
		Caseless:         opts.CaseInsensitive,
		Multiline:        opts.Newline,
		DotAll:           !opts.Newline,
		ParensNestLimit:  pcre.SomeUint32(uint32(effLimits.MaxNesting)),
		MaxPatternLength: pcre.SomeInt(int(effLimits.MaxPatternBytes)),
	}

	compiled, err := pcre.Compile(ctx, compPolicy, pattern, compCfg)
	if err != nil {
		return nil, mapPCREError(ctx, pattern, dialect, opts.Origin, "compile", err)
	}
	return &pcreMatcher{
		pat:        compiled,
		execPolicy: execPolicy,
		utf8:       opts.UTF8,
		origin:     opts.Origin,
	}, nil
}

type pcreMatcher struct {
	pat        *pcre.Pattern
	execPolicy pcre.ExecPolicy
	utf8       bool
	origin     string
}

// Capabilities advertises SubjectContext and ConcurrentSafe so callers can
// pass sub-line search intervals with full surrounding context for lookarounds
// and reuse one compiled matcher across parallel grep workers.
func (m *pcreMatcher) Capabilities() regex.Capabilities {
	return regex.Capabilities{
		Ranges:         true,
		Captures:       true,
		SubjectContext: true,
		UTF8:           m.utf8,
		ConcurrentSafe: true,
	}
}

func (m *pcreMatcher) Search(ctx context.Context, req regex.Request) (regex.Match, error) {
	if ctx == nil {
		panic("pcreMatcher: nil context.Context in Search")
	}
	if err := ctx.Err(); err != nil {
		return regex.Match{}, err
	}
	start, end, ok := req.Bounds()
	if !ok {
		iv := req.Interval.ValueOrZero()
		return regex.Match{}, &regex.EngineFailedError{
			Engine:  pcreEngineName,
			Dialect: regex.DialectPerl,
			Origin:  m.origin,
			Detail:  fmt.Sprintf("invalid request interval [%d, %d] for subject length %d", iv.Start, iv.End, len(req.Subject)),
		}
	}

	// Pass req.Subject[:end] with StartOffset=start rather than slicing from start
	// so lookbehind assertions can still inspect bytes preceding start.
	found, matched, err := m.pat.Find(ctx, m.execPolicy, req.Subject[:end], pcre.MatchConfig{
		StartOffset: start,
		NotBOL:      req.NotBOL,
		NotEOL:      req.NotEOL,
	})
	if err != nil {
		return regex.Match{}, mapPCREError(ctx, "", regex.DialectPerl, m.origin, "match", err)
	}
	if !matched {
		return regex.Match{}, nil
	}

	sp := found.Span()
	whole := regex.Span{
		Start:   max(sp.Start, start),
		End:     min(sp.End, end),
		Matched: true,
	}
	if req.MaxGroups == 0 {
		return regex.Match{Matched: true, Range: whole}, nil
	}
	if req.MaxGroups == 1 {
		return regex.Match{Matched: true, Range: whole, Groups: []regex.Span{whole}}, nil
	}

	rawGroups := found.Groups()
	limit := len(rawGroups)
	if req.MaxGroups > 0 && limit > req.MaxGroups {
		limit = req.MaxGroups
	}
	groups := make([]regex.Span, limit)
	groups[0] = whole
	for i := 1; i < limit; i++ {
		if rawGroups[i].IsSet() && rawGroups[i].Start >= start && rawGroups[i].End <= end {
			groups[i] = regex.Span{
				Start:   rawGroups[i].Start,
				End:     rawGroups[i].End,
				Matched: true,
			}
		}
	}
	return regex.Match{
		Matched: true,
		Range:   whole,
		Groups:  groups,
	}, nil
}

// mapPCREError translates engine-specific errors into git-go's typed regex errors.
func mapPCREError(ctx context.Context, pattern string, dialect regex.Dialect, origin, phase string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	var ce *pcre.CompileError
	if errors.As(err, &ce) {
		return &regex.InvalidPatternError{
			Engine:    pcreEngineName,
			Dialect:   dialect,
			Pattern:   pattern,
			Origin:    origin,
			Offset:    ce.Offset,
			HasOffset: ce.Offset >= 0,
			Detail:    ce.Message,
			Err:       err,
		}
	}
	var le *pcre.LimitError
	if errors.As(err, &le) {
		return &regex.PatternTooCostlyError{
			Engine:  pcreEngineName,
			Dialect: dialect,
			Phase:   phase,
			Limit:   le.Message,
			Bound:   int64(le.Limit),
			Origin:  origin,
			Err:     err,
		}
	}
	return &regex.EngineFailedError{
		Engine:  pcreEngineName,
		Dialect: dialect,
		Origin:  origin,
		Detail:  err.Error(),
		Err:     err,
	}
}
