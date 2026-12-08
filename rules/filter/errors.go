package filter

import (
	"fmt"

	"github.com/greatliontech/git-go/worktree"
)

// ErrorKind classifies content conversion failure categories for [errors.Is]
// matching.
type ErrorKind string

// Error returns the error message for k.
func (k ErrorKind) Error() string { return string(k) }

// String returns the error message for k.
func (k ErrorKind) String() string { return string(k) }

const (
	// ErrInvalidOptions indicates an out-of-domain conversion option, a missing
	// required native line-ending choice, a missing hash format for ident
	// expansion, a nil source stream, or a boolean working-tree-encoding state.
	ErrInvalidOptions ErrorKind = "rules/filter: invalid conversion options"

	// ErrFilterMissing indicates that a selected required driver lacks the
	// requested direction or an unconfigured driver was selected inbound without
	// missing-driver passthrough permission.
	ErrFilterMissing ErrorKind = "rules/filter: filter missing"

	// ErrFilterFailed indicates that an invoked filter driver failed without
	// qualifying for optional failed-driver passthrough.
	ErrFilterFailed ErrorKind = "rules/filter: filter failed"

	// ErrEncodingFailure indicates invalid encoded input, a missing or prohibited
	// byte-order mark, unrepresentable output characters, or a failed encoding
	// round-trip check.
	ErrEncodingFailure ErrorKind = "rules/filter: encoding failure"

	// ErrIrreversibleEOL indicates that inbound line-ending safety checking in
	// reject mode detected lost CRLF or lost lone-LF line endings.
	ErrIrreversibleEOL ErrorKind = "rules/filter: irreversible line endings"
)

// InvalidOptionsError reports invalid conversion options or attribute states.
type InvalidOptionsError struct {
	Path      string
	Direction worktree.FilterDirection
	Option    string
	Value     string
	Reason    string
	Cause     error
}

// Kind returns [ErrInvalidOptions], or "" when e is nil.
func (e *InvalidOptionsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidOptions
}

// Error formats the invalid conversion options error message.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return string(ErrInvalidOptions)
	}
	msg := string(ErrInvalidOptions)
	if e.Path != "" {
		msg = fmt.Sprintf("rules/filter: invalid conversion options for %q (%s)", e.Path, e.Direction)
	}
	if e.Option != "" {
		if e.Value != "" {
			msg = fmt.Sprintf("%s: option %s=%q", msg, e.Option, e.Value)
		} else {
			msg = fmt.Sprintf("%s: option %s", msg, e.Option)
		}
	}
	if e.Reason != "" {
		msg = fmt.Sprintf("%s: %s", msg, e.Reason)
	}
	if e.Cause != nil {
		msg = fmt.Sprintf("%s: %v", msg, e.Cause)
	}
	return msg
}

// Is matches [ErrInvalidOptions].
func (e *InvalidOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidOptions
}

// Unwrap returns the underlying cause, if any.
func (e *InvalidOptionsError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// MissingError reports a missing unconfigured inbound driver or a required
// driver lacking the requested direction.
type MissingError struct {
	Path      string
	Direction worktree.FilterDirection
	Driver    string
	Required  bool
	Reason    string
}

// Kind returns [ErrFilterMissing], or "" when e is nil.
func (e *MissingError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrFilterMissing
}

// Error formats the missing filter driver error message.
func (e *MissingError) Error() string {
	if e == nil {
		return string(ErrFilterMissing)
	}
	if e.Reason != "" {
		return fmt.Sprintf("rules/filter: filter %q missing for %q (%s): %s", e.Driver, e.Path, e.Direction, e.Reason)
	}
	return fmt.Sprintf("rules/filter: filter %q missing for %q (%s)", e.Driver, e.Path, e.Direction)
}

// Is matches [ErrFilterMissing].
func (e *MissingError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrFilterMissing
}

// FailedError reports a failed filter driver invocation.
type FailedError struct {
	Path      string
	Direction worktree.FilterDirection
	Driver    string
	Reason    string
	Cause     error
}

// Kind returns [ErrFilterFailed], or "" when e is nil.
func (e *FailedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrFilterFailed
}

// Error formats the failed filter driver error message.
func (e *FailedError) Error() string {
	if e == nil {
		return string(ErrFilterFailed)
	}
	msg := fmt.Sprintf("rules/filter: filter %q failed for %q (%s)", e.Driver, e.Path, e.Direction)
	if e.Reason != "" {
		msg = fmt.Sprintf("%s: %s", msg, e.Reason)
	}
	if e.Cause != nil {
		msg = fmt.Sprintf("%s: %v", msg, e.Cause)
	}
	return msg
}

// Is matches [ErrFilterFailed].
func (e *FailedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrFilterFailed
}

// Unwrap returns the underlying driver error cause, if any.
func (e *FailedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// EncodingError reports decoding, encoding, byte-order mark, or round-trip
// validation failures.
type EncodingError struct {
	Path      string
	Direction worktree.FilterDirection
	Codec     string
	Operation string
	Reason    string
	Cause     error
}

// Kind returns [ErrEncodingFailure], or "" when e is nil.
func (e *EncodingError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrEncodingFailure
}

// Error formats the encoding conversion error message.
func (e *EncodingError) Error() string {
	if e == nil {
		return string(ErrEncodingFailure)
	}
	msg := fmt.Sprintf("rules/filter: encoding %q (%s) failed", e.Codec, e.Operation)
	if e.Path != "" {
		msg = fmt.Sprintf("rules/filter: encoding %q (%s) failed for %q (%s)", e.Codec, e.Operation, e.Path, e.Direction)
	}
	if e.Reason != "" {
		msg = fmt.Sprintf("%s: %s", msg, e.Reason)
	}
	if e.Cause != nil {
		msg = fmt.Sprintf("%s: %v", msg, e.Cause)
	}
	return msg
}

// Is matches [ErrEncodingFailure].
func (e *EncodingError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrEncodingFailure
}

// Unwrap returns the underlying converter error cause, if any.
func (e *EncodingError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// IrreversibleEOLError reports a line-ending loss finding in reject safety
// mode.
type IrreversibleEOLError struct {
	Path      string
	Direction worktree.FilterDirection
	Finding   SafetyFinding
}

// Kind returns [ErrIrreversibleEOL], or "" when e is nil.
func (e *IrreversibleEOLError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrIrreversibleEOL
}

// Error formats the irreversible line-ending error message.
func (e *IrreversibleEOLError) Error() string {
	if e == nil {
		return string(ErrIrreversibleEOL)
	}
	return fmt.Sprintf(
		"rules/filter: irreversible line endings (%s) for %q (%s, output=%s)",
		e.Finding.Loss,
		e.Path,
		e.Direction,
		e.Finding.Output,
	)
}

// Is matches [ErrIrreversibleEOL].
func (e *IrreversibleEOLError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrIrreversibleEOL
}
