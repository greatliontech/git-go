// Package ewah implements Git's 64-bit word-aligned Enhanced Word-Aligned
// Hybrid (EWAH) compressed bitmaps used in index extensions (link, UNTR, FSMN)
// and reachability .bitmap files.
package ewah

import "fmt"

// ErrorKind identifies a distinct category of EWAH bitmap failure.
type ErrorKind string

// Error returns the string representation of k.
func (k ErrorKind) Error() string { return string(k) }

// ErrCorrupt reports that an EWAH bitmap payload or operation violates wire or
// structural bounds.
const ErrCorrupt ErrorKind = "ewah: corrupt bitmap"

// CorruptError reports a malformed or out-of-bounds EWAH bitmap stream or bit
// position.
type CorruptError struct {
	Offset int
	Reason string
	Cause  error
}

// Error formats the corrupt EWAH bitmap diagnostic with byte offset and reason.
func (e *CorruptError) Error() string {
	if e == nil {
		return "<nil>"
	}
	msg := fmt.Sprintf("ewah: corrupt bitmap at byte %d: %s", e.Offset, e.Reason)
	if e.Cause != nil {
		return msg + ": " + e.Cause.Error()
	}
	return msg
}

// Unwrap returns the underlying cause of e, if any.
func (e *CorruptError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Is reports whether target matches [ErrCorrupt].
func (e *CorruptError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrCorrupt
}
