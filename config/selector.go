package config

import (
	"context"
	"errors"
	"strings"

	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/regex"
)

type valueSelectorKind uint8

const (
	valueSelectAll valueSelectorKind = iota
	valueSelectFixed
	valueSelectPattern
	valueSelectRegex
	valueSelectInvalid
)

// ValueSelector specifies which entries of a matching key an edit or lookup
// selects. The zero ValueSelector selects all entries for the key.
type ValueSelector struct {
	kind         valueSelectorKind
	fixed        string
	valueless    bool
	matcher      pattern.Matcher
	regexMatcher regex.Matcher
	negated      bool
	err          error
}

// SelectAllValues returns a ValueSelector that selects all entries for a key.
func SelectAllValues() ValueSelector {
	return ValueSelector{kind: valueSelectAll}
}

// SelectFixedValue returns a ValueSelector that selects entries whose decoded
// string value equals val and that are not valueless (--fixed-value).
func SelectFixedValue(val string) ValueSelector {
	return ValueSelector{
		kind:  valueSelectFixed,
		fixed: val,
	}
}

// SelectValueless returns a ValueSelector that selects only valueless entries.
func SelectValueless() ValueSelector {
	return ValueSelector{
		kind:      valueSelectFixed,
		valueless: true,
	}
}

// SelectValueMatcher returns a ValueSelector that selects entries whose value
// (or "" for a valueless entry) matches m, or does not match m when negated is
// true.
func SelectValueMatcher(m pattern.Matcher, negated bool) ValueSelector {
	if m == nil {
		return ValueSelector{
			kind: valueSelectInvalid,
			err:  &InvalidPatternError{Pattern: "", Err: ErrInvalidPattern},
		}
	}
	return ValueSelector{
		kind:    valueSelectPattern,
		matcher: m,
		negated: negated,
	}
}

// SelectRegexMatcher returns a ValueSelector that selects entries whose value
// (or "" for a valueless entry) matches m, or does not match m when negated is
// true. Non-concurrent matchers are serialized via [regex.Serialize].
func SelectRegexMatcher(m regex.Matcher, negated bool) ValueSelector {
	if m == nil {
		return ValueSelector{
			kind: valueSelectInvalid,
			err:  &InvalidPatternError{Pattern: "", Err: ErrInvalidPattern},
		}
	}
	return ValueSelector{
		kind:         valueSelectRegex,
		regexMatcher: regex.Serialize(m),
		negated:      negated,
	}
}

// CompileValueSelector compiles expr into a ValueSelector using compiler, or
// constructs a fixed-value selector when fixed is true. When fixed is false and
// expr begins with '!', the leading '!' is removed and the compiled matcher is
// negated.
func CompileValueSelector(ctx context.Context, expr string, fixed bool, compiler regex.Compiler) (ValueSelector, error) {
	if ctx == nil {
		panic("config: nil context.Context in CompileValueSelector is misuse")
	}
	if fixed {
		if stringsIndexByteZero(expr) {
			err := &InvalidEditError{Reason: "fixed value selector contains NUL byte"}
			return ValueSelector{kind: valueSelectInvalid, err: err}, err
		}
		if err := ctx.Err(); err != nil {
			return ValueSelector{kind: valueSelectInvalid, err: err}, err
		}
		return SelectFixedValue(expr), nil
	}
	negated := false
	rawExpr := expr
	if strings.HasPrefix(expr, "!") {
		negated = true
		expr = expr[1:]
	}
	if compiler == nil {
		err := &InvalidPatternError{
			Pattern: rawExpr,
			Err: &regex.CapabilityUnavailableError{
				Capability: "compiler",
				Dialect:    regex.DialectERE,
				Detail:     "nil regex.Compiler",
			},
		}
		return ValueSelector{kind: valueSelectInvalid, err: err}, err
	}
	m, cErr := compiler.Compile(ctx, expr, regex.CompileOptions{
		Dialect: regex.DialectERE,
		Locale:  regex.LocaleC,
		Origin:  "config.value_pattern",
	})
	if cErr != nil {
		if isContextCancelError(ctx, cErr) {
			return ValueSelector{kind: valueSelectInvalid, err: cErr}, cErr
		}
		err := &InvalidPatternError{Pattern: rawExpr, Err: cErr}
		return ValueSelector{kind: valueSelectInvalid, err: err}, err
	}
	if m == nil {
		err := &InvalidPatternError{
			Pattern: rawExpr,
			Err: &regex.CapabilityUnavailableError{
				Capability: "compiler",
				Dialect:    regex.DialectERE,
				Detail:     "compiler returned nil Matcher",
			},
		}
		return ValueSelector{kind: valueSelectInvalid, err: err}, err
	}
	if err := ctx.Err(); err != nil {
		return ValueSelector{kind: valueSelectInvalid, err: err}, err
	}
	return SelectRegexMatcher(m, negated), nil
}

func isContextCancelError(ctx context.Context, err error) bool {
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		(ctx.Err() != nil && errors.Is(err, ctx.Err()))
}

// Validate reports any deferred pattern compilation or NUL-byte error on s.
func (s ValueSelector) Validate() error {
	if s.kind == valueSelectInvalid {
		if s.err != nil {
			return s.err
		}
		return &InvalidPatternError{}
	}
	if s.kind == valueSelectFixed && !s.valueless && stringsIndexByteZero(s.fixed) {
		return &InvalidEditError{Reason: "fixed value selector contains NUL byte"}
	}
	return nil
}

// MatchEntry evaluates whether s selects entry e under ctx, returning any
// deferred validation failure, cancellation, or runtime engine error without
// inverting failures when s is negated.
func (s ValueSelector) MatchEntry(ctx context.Context, e Entry) (bool, error) {
	if ctx == nil {
		panic("config: nil context.Context in ValueSelector.MatchEntry is misuse")
	}
	if err := s.Validate(); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	switch s.kind {
	case valueSelectAll:
		return true, nil
	case valueSelectFixed:
		if s.valueless {
			return e.Valueless, nil
		}
		return !e.Valueless && e.Value == s.fixed, nil
	case valueSelectPattern:
		val := e.Value
		if e.Valueless {
			val = ""
		}
		matched := s.matcher.Match(val)
		if s.negated {
			return !matched, nil
		}
		return matched, nil
	case valueSelectRegex:
		val := e.Value
		if e.Valueless {
			val = ""
		}
		req := regex.NewRequest(val)
		res, err := s.regexMatcher.Search(ctx, req)
		if err != nil {
			return false, err
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if err := regex.ValidateMatch(req, s.regexMatcher.Capabilities(), res); err != nil {
			return false, err
		}
		if s.negated {
			return !res.Matched, nil
		}
		return res.Matched, nil
	default:
		return false, &InvalidPatternError{}
	}
}

// Matches reports whether s selects entry e under [context.Background],
// returning false when validation or runtime pattern evaluation fails.
func (s ValueSelector) Matches(e Entry) bool {
	ok, err := s.MatchEntry(context.Background(), e)
	return err == nil && ok
}
