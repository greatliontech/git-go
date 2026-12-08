package quote

import "fmt"

// ErrorKind classifies failures returned while unquoting C-style or shell
// single-quoted strings.
type ErrorKind string

// Error returns the string representation of k.
func (k ErrorKind) Error() string { return string(k) }

// ErrInvalidQuoted reports malformed C-style or shell single-quoted syntax.
const ErrInvalidQuoted ErrorKind = "quote: invalid quoted string"

// SyntaxError reports a malformed quoted token at a specific byte offset.
type SyntaxError struct {
	Offset int
	Reason string
}

// Error formats the syntax error diagnostic with byte offset and reason.
func (e *SyntaxError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Reason != "" {
		return fmt.Sprintf("quote: invalid quoted string at byte %d: %s", e.Offset, e.Reason)
	}
	return fmt.Sprintf("quote: invalid quoted string at byte %d", e.Offset)
}

// Is reports whether target matches [ErrInvalidQuoted].
func (e *SyntaxError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidQuoted
}
