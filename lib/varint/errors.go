package varint

import "fmt"

// ErrorKind classifies failures returned while decoding a Git bijective varint.
type ErrorKind string

// Error returns the string representation of k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrTruncated reports an empty input or a missing continuation byte.
	ErrTruncated ErrorKind = "varint: truncated input"

	// ErrOverflow reports an encoded value exceeding math.MaxUint64.
	ErrOverflow ErrorKind = "varint: uint64 overflow"
)

// DecodeError reports a malformed or overflowing varint sequence.
type DecodeError struct {
	Offset int
	Kind   ErrorKind
	Reason string
}

// Error formats the varint decode error diagnostic with byte offset and reason.
func (e *DecodeError) Error() string {
	if e == nil {
		return "<nil>"
	}
	switch {
	case e.Kind != "" && e.Reason != "":
		return fmt.Sprintf("%s at byte %d: %s", e.Kind, e.Offset, e.Reason)
	case e.Kind != "":
		return fmt.Sprintf("%s at byte %d", e.Kind, e.Offset)
	case e.Reason != "":
		return fmt.Sprintf("varint: decode error at byte %d: %s", e.Offset, e.Reason)
	default:
		return fmt.Sprintf("varint: decode error at byte %d", e.Offset)
	}
}

// Is reports whether target matches e.Kind.
func (e *DecodeError) Is(target error) bool {
	if e == nil {
		return false
	}
	return e.Kind != "" && target == e.Kind
}
