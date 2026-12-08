package regex

import "fmt"

// ErrorKind classifies regular-expression and literal pattern provider errors.
type ErrorKind string

// Error implements the error interface.
func (k ErrorKind) Error() string {
	return string(k)
}

// Sentinel error kinds for errors.Is classification.
const (
	ErrInvalidPattern        ErrorKind = "regex: invalid pattern"
	ErrPatternTooCostly      ErrorKind = "regex: pattern too costly"
	ErrEngineFailed          ErrorKind = "regex: engine failed"
	ErrCapabilityUnavailable ErrorKind = "regex: capability unavailable"
)

// InvalidPatternError reports invalid pattern syntax, invalid compilation
// options, or a construct outside the selected dialect.
type InvalidPatternError struct {
	Engine    string
	Dialect   Dialect
	Pattern   string
	Origin    string
	Offset    int
	HasOffset bool
	Detail    string
	Err       error
}

// Kind returns [ErrInvalidPattern], or empty on a nil receiver.
func (e *InvalidPatternError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidPattern
}

// Error formats the invalid-pattern diagnostic.
func (e *InvalidPatternError) Error() string {
	if e == nil {
		return string(ErrInvalidPattern)
	}
	msg := string(ErrInvalidPattern)
	if e.Engine != "" || e.Dialect != "" {
		switch {
		case e.Engine != "" && e.Dialect != "":
			msg += fmt.Sprintf(" (%s/%s)", e.Engine, e.Dialect)
		case e.Engine != "":
			msg += fmt.Sprintf(" (%s)", e.Engine)
		default:
			msg += fmt.Sprintf(" (%s)", e.Dialect)
		}
	}
	if e.Origin != "" {
		msg += fmt.Sprintf(" from %s", e.Origin)
	}
	if e.HasOffset {
		msg += fmt.Sprintf(" at byte %d", e.Offset)
	}
	if e.Pattern != "" {
		msg += fmt.Sprintf(" in %q", e.Pattern)
	}
	switch {
	case e.Detail != "":
		msg += ": " + e.Detail
	case e.Err != nil:
		msg += ": " + e.Err.Error()
	}
	return msg
}

// Is matches [ErrInvalidPattern].
func (e *InvalidPatternError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidPattern
}

// Unwrap returns the underlying error cause, if any.
func (e *InvalidPatternError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// PatternTooCostlyError reports that compilation or matching exceeded an
// explicit pattern-size, nesting, step, depth, or heap bound.
type PatternTooCostlyError struct {
	Engine      string
	Dialect     Dialect
	Phase       string
	Limit       string
	Bound       int64
	Observed    int64
	HasObserved bool
	Origin      string
	Err         error
}

// Kind returns [ErrPatternTooCostly], or empty on a nil receiver.
func (e *PatternTooCostlyError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrPatternTooCostly
}

// Error formats the resource-limit exhaustion diagnostic.
func (e *PatternTooCostlyError) Error() string {
	if e == nil {
		return string(ErrPatternTooCostly)
	}
	msg := string(ErrPatternTooCostly)
	if e.Engine != "" || e.Dialect != "" {
		switch {
		case e.Engine != "" && e.Dialect != "":
			msg += fmt.Sprintf(" (%s/%s)", e.Engine, e.Dialect)
		case e.Engine != "":
			msg += fmt.Sprintf(" (%s)", e.Engine)
		default:
			msg += fmt.Sprintf(" (%s)", e.Dialect)
		}
	}
	if e.Phase != "" {
		msg += fmt.Sprintf(" during %s", e.Phase)
	}
	if e.Origin != "" {
		msg += fmt.Sprintf(" from %s", e.Origin)
	}
	if e.Limit != "" {
		if e.HasObserved {
			msg += fmt.Sprintf(": %s %d exceeds bound %d", e.Limit, e.Observed, e.Bound)
		} else {
			msg += fmt.Sprintf(": %s exceeded bound %d", e.Limit, e.Bound)
		}
	} else if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

// Is matches [ErrPatternTooCostly].
func (e *PatternTooCostlyError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrPatternTooCostly
}

// Unwrap returns the underlying error cause, if any.
func (e *PatternTooCostlyError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// EngineFailedError reports an internal engine fault, malformed request or
// engine answer, runtime recursion loop, or subject UTF validation failure.
type EngineFailedError struct {
	Engine  string
	Dialect Dialect
	Origin  string
	Detail  string
	Err     error
}

// Kind returns [ErrEngineFailed], or empty on a nil receiver.
func (e *EngineFailedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrEngineFailed
}

// Error formats the engine-failure diagnostic.
func (e *EngineFailedError) Error() string {
	if e == nil {
		return string(ErrEngineFailed)
	}
	msg := string(ErrEngineFailed)
	if e.Engine != "" || e.Dialect != "" {
		switch {
		case e.Engine != "" && e.Dialect != "":
			msg += fmt.Sprintf(" (%s/%s)", e.Engine, e.Dialect)
		case e.Engine != "":
			msg += fmt.Sprintf(" (%s)", e.Engine)
		default:
			msg += fmt.Sprintf(" (%s)", e.Dialect)
		}
	}
	if e.Origin != "" {
		msg += fmt.Sprintf(" from %s", e.Origin)
	}
	switch {
	case e.Detail != "":
		msg += ": " + e.Detail
	case e.Err != nil:
		msg += ": " + e.Err.Error()
	}
	return msg
}

// Is matches [ErrEngineFailed].
func (e *EngineFailedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrEngineFailed
}

// Unwrap returns the underlying error cause, if any.
func (e *EngineFailedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// CapabilityUnavailableError reports that a requested dialect, locale folding
// rule, range/capture capability, or subject-context mode is not supported by
// the selected provider.
type CapabilityUnavailableError struct {
	Capability string
	Dialect    Dialect
	Detail     string
}

// Kind returns [ErrCapabilityUnavailable], or empty on a nil receiver.
func (e *CapabilityUnavailableError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrCapabilityUnavailable
}

// Error formats the capability-unavailable diagnostic.
func (e *CapabilityUnavailableError) Error() string {
	if e == nil {
		return string(ErrCapabilityUnavailable)
	}
	msg := string(ErrCapabilityUnavailable)
	if e.Capability != "" {
		msg += fmt.Sprintf(" (%s)", e.Capability)
	}
	if e.Dialect != "" {
		msg += fmt.Sprintf(" for dialect %s", e.Dialect)
	}
	if e.Detail != "" {
		msg += ": " + e.Detail
	}
	return msg
}

// Is matches [ErrCapabilityUnavailable].
func (e *CapabilityUnavailableError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrCapabilityUnavailable
}
