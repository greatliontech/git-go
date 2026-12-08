package zlibstream

import "fmt"

// ErrorKind classifies errors returned by package zlibstream via [errors.Is].
type ErrorKind string

// Error returns the string representation of k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrInvalidLevel reports an unsupported zlib compression level (outside -1 and 0..9).
	ErrInvalidLevel ErrorKind = "zlibstream: invalid compression level"
	// ErrInvalidHeader reports a truncated or malformed 2-byte RFC 1950 header.
	ErrInvalidHeader ErrorKind = "zlibstream: invalid RFC 1950 header"
	// ErrPresetDictionary reports an RFC 1950 header with FDICT set.
	ErrPresetDictionary ErrorKind = "zlibstream: preset dictionary not allowed"
	// ErrCorruptStream reports malformed deflate data, premature stream EOF, or Adler-32 mismatch.
	ErrCorruptStream ErrorKind = "zlibstream: corrupt zlib stream"
	// ErrSizeMismatch reports an inflated payload shorter or longer than the declared size, or size overflow.
	ErrSizeMismatch ErrorKind = "zlibstream: uncompressed size mismatch"
	// ErrTrailingBytes reports unconsumed bytes remaining after a standalone RFC 1950 stream.
	ErrTrailingBytes ErrorKind = "zlibstream: trailing bytes after zlib stream"
)

// InvalidLevelError reports a compression level outside -1 (default) and 0..9.
type InvalidLevelError struct {
	Level int
}

// Error formats the out-of-range compression level diagnostic.
func (e *InvalidLevelError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("zlibstream: invalid compression level %d (must be -1 or 0..9)", e.Level)
}

// Is reports whether target matches [ErrInvalidLevel].
func (e *InvalidLevelError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidLevel
}

// HeaderError reports an invalid, truncated, or dictionary-requiring 2-byte RFC 1950 header.
type HeaderError struct {
	Kind      ErrorKind
	Offset    uint64
	Header    [2]byte
	Truncated bool
	Reason    string
}

// Error formats the RFC 1950 header validation diagnostic with byte offset.
func (e *HeaderError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Truncated {
		if e.Reason != "" {
			return fmt.Sprintf("zlibstream: truncated header at offset %d: %s", e.Offset, e.Reason)
		}
		return fmt.Sprintf("zlibstream: truncated header at offset %d", e.Offset)
	}
	prefix := string(e.Kind)
	if prefix == "" {
		prefix = string(ErrInvalidHeader)
	}
	if e.Reason != "" {
		return fmt.Sprintf("%s [0x%02x, 0x%02x] at offset %d: %s", prefix, e.Header[0], e.Header[1], e.Offset, e.Reason)
	}
	return fmt.Sprintf("%s [0x%02x, 0x%02x] at offset %d", prefix, e.Header[0], e.Header[1], e.Offset)
}

// Is reports whether target matches e.Kind.
func (e *HeaderError) Is(target error) bool {
	if e == nil {
		return false
	}
	return e.Kind != "" && target == e.Kind
}

// StreamError reports a corrupt deflate/Adler-32 payload or trailing bytes after a stream.
type StreamError struct {
	Kind   ErrorKind
	Reason string
	Cause  error
}

// Error formats the stream framing, decompression, or trailing-byte diagnostic.
func (e *StreamError) Error() string {
	if e == nil {
		return "<nil>"
	}
	prefix := string(e.Kind)
	if prefix == "" {
		prefix = string(ErrCorruptStream)
	}
	switch {
	case e.Reason != "" && e.Cause != nil && e.Reason != e.Cause.Error():
		return fmt.Sprintf("%s: %s: %v", prefix, e.Reason, e.Cause)
	case e.Reason != "":
		return fmt.Sprintf("%s: %s", prefix, e.Reason)
	case e.Cause != nil:
		return fmt.Sprintf("%s: %v", prefix, e.Cause)
	default:
		return prefix
	}
}

// Is reports whether target matches e.Kind.
func (e *StreamError) Is(target error) bool {
	if e == nil {
		return false
	}
	return e.Kind != "" && target == e.Kind
}

// Unwrap returns the underlying decompression error, if any.
func (e *StreamError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// SizeMismatchError reports that an inflated stream did not match the declared uncompressed size.
type SizeMismatchError struct {
	Declared  uint64
	Actual    uint64
	Truncated bool
	Exceeded  bool
	Overflow  bool
}

// Error formats the uncompressed payload size mismatch diagnostic.
func (e *SizeMismatchError) Error() string {
	if e == nil {
		return "<nil>"
	}
	switch {
	case e.Overflow:
		return fmt.Sprintf("zlibstream: declared uncompressed size %d overflows platform buffer limit", e.Declared)
	case e.Truncated:
		return fmt.Sprintf("zlibstream: uncompressed payload truncated after %d of %d declared bytes", e.Actual, e.Declared)
	case e.Exceeded:
		return fmt.Sprintf("zlibstream: uncompressed payload exceeded %d declared bytes (at least %d bytes)", e.Declared, e.Actual)
	default:
		return fmt.Sprintf("zlibstream: uncompressed size mismatch: got %d bytes, want %d", e.Actual, e.Declared)
	}
}

// Is reports whether target matches [ErrSizeMismatch].
func (e *SizeMismatchError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrSizeMismatch
}
