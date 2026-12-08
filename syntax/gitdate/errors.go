package gitdate

import "fmt"

// ErrorKind classifies date and expiry parsing failure categories.
type ErrorKind string

// String returns the canonical string form of k.
func (k ErrorKind) String() string { return string(k) }

// Error returns the error message for k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrInvalidDate indicates an empty date string, missing evaluation instant,
	// unparseable date or expiry expression, or out-of-range timezone offset.
	ErrInvalidDate ErrorKind = "gitdate: invalid date"
)

// InvalidDateError carries structured diagnostic data for an invalid Git date
// or expiry expression.
type InvalidDateError struct {
	Input  string
	Reason string
}

// Kind returns [ErrInvalidDate], or empty when e is nil.
func (e *InvalidDateError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidDate
}

// Error formats the invalid date error message.
func (e *InvalidDateError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Input != "" && e.Reason != "" {
		return fmt.Sprintf("gitdate: invalid date %q: %s", e.Input, e.Reason)
	}
	if e.Input != "" {
		return fmt.Sprintf("gitdate: invalid date %q", e.Input)
	}
	if e.Reason != "" {
		return fmt.Sprintf("gitdate: invalid date: %s", e.Reason)
	}
	return string(ErrInvalidDate)
}

// Is matches [ErrInvalidDate].
func (e *InvalidDateError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidDate
}
