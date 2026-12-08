package base85

import "fmt"

// ErrorKind classifies failures returned by base85 encoding and decoding
// operations.
type ErrorKind string

// Error returns the string representation of k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrInvalidChunkLength reports a line chunk outside 1..MaxLineBytes.
	ErrInvalidChunkLength ErrorKind = "base85: invalid chunk length"

	// ErrInvalidBase85 reports malformed, truncated, or overflowing base85 data.
	ErrInvalidBase85 ErrorKind = "base85: invalid base85 data"
)

// ChunkLengthError reports an out-of-range input slice length passed to
// [EncodeLine].
type ChunkLengthError struct {
	Length int
}

// Error formats the out-of-range chunk length diagnostic.
func (e *ChunkLengthError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("base85: invalid chunk length %d (must be in 1..%d)", e.Length, MaxLineBytes)
}

// Is reports whether target matches [ErrInvalidChunkLength].
func (e *ChunkLengthError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidChunkLength
}

// CorruptError reports malformed base85 wire data at an optional 1-based line
// number and 0-based byte offset.
type CorruptError struct {
	Line   int
	Offset int
	Reason string
}

// Error formats the corrupt base85 diagnostic with any line and byte offset.
func (e *CorruptError) Error() string {
	if e == nil {
		return "<nil>"
	}
	switch {
	case e.Line > 0 && e.Reason != "":
		return fmt.Sprintf("base85: invalid data at line %d, byte %d: %s", e.Line, e.Offset, e.Reason)
	case e.Line > 0:
		return fmt.Sprintf("base85: invalid data at line %d, byte %d", e.Line, e.Offset)
	case e.Reason != "":
		return fmt.Sprintf("base85: invalid data at byte %d: %s", e.Offset, e.Reason)
	default:
		return fmt.Sprintf("base85: invalid data at byte %d", e.Offset)
	}
}

// Is reports whether target matches [ErrInvalidBase85].
func (e *CorruptError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidBase85
}
