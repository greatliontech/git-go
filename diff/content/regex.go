package content

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/regex"
)

// FuncnamePattern holds an immutable function-heading pattern specification.
type FuncnamePattern struct {
	Pattern         string
	Dialect         regex.Dialect
	CaseInsensitive bool
}

// LineMatcherOptions configures regular-expression line-matcher compilation in
// [CompileLineMatcherWithOptions]. An empty Dialect defaults to
// [regex.DialectERE].
type LineMatcherOptions struct {
	Dialect         regex.Dialect
	Locale          string
	CaseInsensitive bool
	Role            string
}

// DefaultLineMatcherOptions returns [LineMatcherOptions] configured for POSIX
// ERE line matching ([regex.DialectERE]).
func DefaultLineMatcherOptions() LineMatcherOptions {
	return LineMatcherOptions{
		Dialect: regex.DialectERE,
	}
}

func dialectCapabilityName(dialect regex.Dialect) string {
	switch dialect {
	case regex.DialectPerl:
		return "perl_regex"
	case regex.DialectFixed:
		return "fixed_regex"
	default:
		return "posix_regex"
	}
}

func isContextCancelError(ctx context.Context, err error) bool {
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		(ctx.Err() != nil && errors.Is(err, ctx.Err()))
}

func mapRegexCompileError(ctx context.Context, dialect regex.Dialect, role, pattern, invalidReason string, err error) error {
	if isContextCancelError(ctx, err) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	var capErr *diff.CapabilityUnavailableError
	if errors.As(err, &capErr) {
		return err
	}
	if errors.Is(err, regex.ErrCapabilityUnavailable) {
		return &diff.CapabilityUnavailableError{
			Capability: dialectCapabilityName(dialect),
			Role:       role,
			Reason:     err.Error(),
			Cause:      err,
		}
	}
	if errors.Is(err, regex.ErrPatternTooCostly) || errors.Is(err, regex.ErrEngineFailed) {
		return err
	}
	return &InvalidPatternError{
		Role:    role,
		Pattern: pattern,
		Reason:  invalidReason,
		Cause:   err,
	}
}

func mapRegexSearchError(ctx context.Context, dialect regex.Dialect, role string, err error) error {
	if isContextCancelError(ctx, err) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	var capErr *diff.CapabilityUnavailableError
	if errors.As(err, &capErr) {
		return err
	}
	if errors.Is(err, regex.ErrCapabilityUnavailable) {
		return &diff.CapabilityUnavailableError{
			Capability: dialectCapabilityName(dialect),
			Role:       role,
			Reason:     err.Error(),
			Cause:      err,
		}
	}
	return err
}

// CompileLineMatcher compiles a single ignore-matching-lines (-I) ERE pattern
// in newline mode under locale ("C" when empty) using compiler.
func CompileLineMatcher(ctx context.Context, compiler regex.Compiler, pattern string, locale string) (lines.LineMatcher, error) {
	return CompileLineMatcherWithOptions(ctx, compiler, pattern, LineMatcherOptions{
		Dialect: regex.DialectERE,
		Locale:  locale,
		Role:    string(lines.RoleIgnoreLines),
	})
}

// CompileLineMatcherWithOptions compiles a single regular-expression
// line-matching pattern in newline mode with configurable dialect (defaulting
// when empty to [regex.DialectERE]), locale, case-insensitivity, and diagnostic
// role.
func CompileLineMatcherWithOptions(ctx context.Context, compiler regex.Compiler, pattern string, opts LineMatcherOptions) (lines.LineMatcher, error) {
	if ctx == nil {
		panic("content: nil context.Context in CompileLineMatcherWithOptions is misuse")
	}
	role := opts.Role
	if role == "" {
		role = string(lines.RoleIgnoreLines)
	}
	dialect := opts.Dialect
	if dialect == "" {
		dialect = regex.DialectERE
	}
	if compiler == nil {
		return nil, &diff.CapabilityUnavailableError{
			Capability: dialectCapabilityName(dialect),
			Role:       role,
			Reason:     "no regex.Compiler provided",
		}
	}
	compileOpts := regex.CompileOptions{
		Dialect:         dialect,
		CaseInsensitive: opts.CaseInsensitive,
		Newline:         true,
		Locale:          regex.EffectiveLocale(opts.Locale),
		Origin:          role,
	}
	invalidReason := fmt.Sprintf("invalid %s regular expression", role)
	if role == string(lines.RoleIgnoreLines) {
		invalidReason = "invalid ignore-matching-lines regular expression"
	}
	m, err := compiler.Compile(ctx, pattern, compileOpts)
	if err != nil {
		return nil, mapRegexCompileError(ctx, dialect, role, pattern, invalidReason, err)
	}
	if m == nil {
		return nil, &diff.CapabilityUnavailableError{
			Capability: dialectCapabilityName(dialect),
			Role:       role,
			Reason:     "compiler returned nil matcher",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	safe := regex.Serialize(m)
	return lines.LineMatcherFunc(func(ctx context.Context, line string) (bool, error) {
		if ctx == nil {
			panic("content: nil context.Context in LineMatcher.MatchLine is misuse")
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		req := regex.NewRequest(line)
		res, err := safe.Search(ctx, req)
		if err != nil {
			return false, mapRegexSearchError(ctx, dialect, role, err)
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if err := regex.ValidateMatch(req, safe.Capabilities(), res); err != nil {
			return false, err
		}
		return res.Matched, nil
	}), nil
}

// CompileLineMatchers compiles a slice of ignore-matching-lines (-I) ERE
// patterns in order.
func CompileLineMatchers(ctx context.Context, compiler regex.Compiler, patterns []string, locale string) ([]lines.LineMatcher, error) {
	if ctx == nil {
		panic("content: nil context.Context in CompileLineMatchers is misuse")
	}
	if len(patterns) == 0 {
		return nil, nil
	}
	out := make([]lines.LineMatcher, 0, len(patterns))
	var firstCancelErr error
	for _, p := range patterns {
		m, err := CompileLineMatcher(ctx, compiler, p, locale)
		if err != nil {
			if isContextCancelError(ctx, err) {
				if firstCancelErr == nil {
					firstCancelErr = err
				}
				continue
			}
			return nil, err
		}
		out = append(out, m)
	}
	if firstCancelErr != nil {
		return nil, firstCancelErr
	}
	return out, nil
}

type compiledFuncRule struct {
	negate      bool
	hasCaptures bool
	matcher     regex.Matcher
}

// CompileFuncname compiles a FuncnamePattern (an LF-separated list of positive
// and '!'-prefixed negative BRE/ERE expressions, requiring the last expression
// to be positive) into a lines.FuncnameFinder that evaluates rules in order,
// extracts the first submatch (or whole match when ungrouped), and formats the
// heading text.
func CompileFuncname(ctx context.Context, compiler regex.Compiler, fp FuncnamePattern, locale string) (lines.FuncnameFinder, error) {
	if ctx == nil {
		panic("content: nil context.Context in CompileFuncname is misuse")
	}
	dialect := fp.Dialect
	if dialect == "" {
		dialect = regex.DialectERE
	}
	if compiler == nil {
		return nil, &diff.CapabilityUnavailableError{
			Capability: dialectCapabilityName(dialect),
			Role:       string(lines.RoleFuncname),
			Reason:     "no regex.Compiler provided",
		}
	}

	if fp.Pattern == "" {
		return nil, &InvalidPatternError{
			Role:    string(lines.RoleFuncname),
			Pattern: fp.Pattern,
			Reason:  "function-heading pattern must not be empty",
		}
	}

	parts := strings.Split(fp.Pattern, "\n")

	rules := make([]compiledFuncRule, 0, len(parts))
	opts := regex.CompileOptions{
		Dialect:         dialect,
		CaseInsensitive: fp.CaseInsensitive,
		Newline:         false,
		Locale:          regex.EffectiveLocale(locale),
		Origin:          string(lines.RoleFuncname),
	}

	var firstCancelErr error
	for i, rawExpr := range parts {
		negate := strings.HasPrefix(rawExpr, "!")
		if negate && i == len(parts)-1 {
			return nil, &InvalidPatternError{
				Role:    string(lines.RoleFuncname),
				Pattern: rawExpr,
				Reason:  "last expression must not be negated",
			}
		}
		expr := rawExpr
		if negate {
			expr = rawExpr[1:]
		}
		m, err := compiler.Compile(ctx, expr, opts)
		if err != nil {
			if isContextCancelError(ctx, err) {
				if firstCancelErr == nil {
					firstCancelErr = err
				}
				continue
			}
			return nil, mapRegexCompileError(ctx, dialect, string(lines.RoleFuncname), expr, "invalid function-heading regular expression", err)
		}
		if m == nil {
			return nil, &diff.CapabilityUnavailableError{
				Capability: dialectCapabilityName(dialect),
				Role:       string(lines.RoleFuncname),
				Reason:     "compiler returned nil matcher",
			}
		}
		var ruleCaps regex.Capabilities
		if !negate {
			ruleCaps = m.Capabilities()
			if !ruleCaps.Ranges {
				return nil, &diff.CapabilityUnavailableError{
					Capability: "regex_range",
					Role:       string(lines.RoleFuncname),
					Reason:     "matcher lacks range capability required for function heading extraction",
				}
			}
			if dialect != regex.DialectFixed && !ruleCaps.Captures {
				return nil, &diff.CapabilityUnavailableError{
					Capability: "regex_captures",
					Role:       string(lines.RoleFuncname),
					Reason:     "matcher lacks capture capability required for function heading extraction",
				}
			}
		}
		if firstCancelErr == nil {
			if err := ctx.Err(); err != nil {
				firstCancelErr = err
			}
		}
		rules = append(rules, compiledFuncRule{
			negate:      negate,
			hasCaptures: ruleCaps.Captures,
			matcher:     regex.Serialize(m),
		})
	}
	if firstCancelErr != nil {
		return nil, firstCancelErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return lines.FuncnameFinderFunc(func(ctx context.Context, line string) (string, bool, error) {
		if ctx == nil {
			panic("content: nil context.Context in FuncnameFinder.FindFuncname is misuse")
		}
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		stripped := stripLineTerminator(line)
		for _, rule := range rules {
			maxGroups := 2
			if rule.negate || !rule.hasCaptures {
				maxGroups = 0
			}
			req := regex.Request{
				Subject:   stripped,
				MaxGroups: maxGroups,
			}
			res, err := rule.matcher.Search(ctx, req)
			if err != nil {
				return "", false, mapRegexSearchError(ctx, dialect, string(lines.RoleFuncname), err)
			}
			if err := ctx.Err(); err != nil {
				return "", false, err
			}
			if err := regex.ValidateMatch(req, rule.matcher.Capabilities(), res); err != nil {
				return "", false, err
			}
			if !res.Matched {
				continue
			}
			if rule.negate {
				return "", false, nil
			}
			chosen := res.Range
			if len(res.Groups) > 1 && res.Groups[1].Matched {
				chosen = res.Groups[1]
			}
			return lines.FormatHeadingText(stripped[chosen.Start:chosen.End]), true, nil
		}
		return "", false, nil
	}), nil
}

// stripLineTerminator removes one terminal '\n' and, when that '\n' was
// present, one immediately preceding '\r'.
func stripLineTerminator(s string) string {
	if len(s) > 0 && s[len(s)-1] == '\n' {
		s = s[:len(s)-1]
		if len(s) > 0 && s[len(s)-1] == '\r' {
			s = s[:len(s)-1]
		}
	}
	return s
}
