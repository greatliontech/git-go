package content

import (
	"fmt"

	"github.com/greatliontech/git-go/diff/lines"
)

// ErrorKind classifies errors originating in the content package and serves as
// the immutable error sentinel for [errors.Is] comparisons.
type ErrorKind string

// String returns the human-readable description of k.
func (k ErrorKind) String() string { return string(k) }

// Error returns the human-readable description of k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrInvalidPattern indicates an invalid regular expression or a
	// function-heading pattern whose final expression is negated.
	ErrInvalidPattern ErrorKind = "content: invalid pattern"

	// ErrInvalidStatOptions indicates invalid diffstat or dirstat options, missing
	// content sources, or disallowed directory difference rows.
	ErrInvalidStatOptions ErrorKind = "content: invalid stat options"
)

// InvalidPatternError reports an invalid regular expression or function-heading
// pattern specification.
type InvalidPatternError struct {
	Role    string
	Pattern string
	Reason  string
	Cause   error
}

// Kind returns [ErrInvalidPattern].
func (e *InvalidPatternError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidPattern
}

// Error returns the formatted error message.
func (e *InvalidPatternError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Cause != nil {
		return fmt.Sprintf("content: invalid %s pattern %q: %s: %v", e.Role, e.Pattern, e.Reason, e.Cause)
	}
	return fmt.Sprintf("content: invalid %s pattern %q: %s", e.Role, e.Pattern, e.Reason)
}

// Unwrap returns Cause if non-nil, or ErrInvalidPattern.
func (e *InvalidPatternError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrInvalidPattern
}

// Is reports whether target matches ErrInvalidPattern or lines.ErrInvalidLineOptions.
func (e *InvalidPatternError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidPattern || target == lines.ErrInvalidLineOptions
}

// WalkValidationError reports an invalid line/content option or a disallowed
// directory difference row encountered by [ValidateContentWalkInput] so callers
// can map it into their domain-specific invalid-options error type via
// [errors.As] while preserving Cause in the unwrap chain.
type WalkValidationError struct {
	Option    string
	Role      string
	Value     string
	Reason    string
	DiffIndex int
	Cause     error
}

// Error returns the formatted error message.
func (e *WalkValidationError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Value != "" {
		return fmt.Sprintf("content: invalid %s option %s (%q): %s", e.Role, e.Option, e.Value, e.Reason)
	}
	return fmt.Sprintf("content: invalid %s option %s: %s", e.Role, e.Option, e.Reason)
}

// Unwrap returns Cause if non-nil.
func (e *WalkValidationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// InvalidStatOptionsError reports an invalid diffstat or dirstat option,
// missing content source, or disallowed directory difference row.
type InvalidStatOptionsError struct {
	Option string
	Role   string
	Value  string
	Reason string
	Cause  error
}

// Kind returns [ErrInvalidStatOptions].
func (e *InvalidStatOptionsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidStatOptions
}

// Error returns the formatted error message.
func (e *InvalidStatOptionsError) Error() string {
	if e == nil {
		return "<nil>"
	}
	target := e.Option
	if target == "" {
		target = e.Role
	}
	if e.Cause != nil {
		return fmt.Sprintf("content: invalid stat option %s (%q): %s: %v", target, e.Value, e.Reason, e.Cause)
	}
	if e.Value != "" {
		return fmt.Sprintf("content: invalid stat option %s (%q): %s", target, e.Value, e.Reason)
	}
	return fmt.Sprintf("content: invalid stat option %s: %s", target, e.Reason)
}

// Unwrap returns Cause if non-nil, or [ErrInvalidStatOptions].
func (e *InvalidStatOptionsError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrInvalidStatOptions
}

// Is reports whether target matches [ErrInvalidStatOptions].
func (e *InvalidStatOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidStatOptions
}
