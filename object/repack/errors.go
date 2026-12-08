package repack

import "fmt"

// ErrorKind classifies domain errors originating in package repack.
type ErrorKind string

// Error returns the sentinel error string.
func (k ErrorKind) Error() string { return string(k) }

// Sentinel errors returned by repack, promisor-eviction, and removal-round operations.
const (
	ErrNotPromisorStore            ErrorKind = "repack: store has no promisor configuration"
	ErrInvalidRewriteSelection     ErrorKind = "repack: invalid rewrite selection"
	ErrInvalidEvictPromisorOptions ErrorKind = "repack: invalid evict promisor options"
	ErrRoundAbandoned              ErrorKind = "repack: removal round abandoned"
	ErrPackPinned                  ErrorKind = "repack: pack has active reader pins"
)

// RoundAbandonedError reports that a removal round was abandoned because
// another round modified the store between pre-hold snapshot and lock acquisition,
// or because waiting/holding exceeded the configured bound.
type RoundAbandonedError struct {
	Reason string
	Cause  error
}

// Error formats the round abandonment error.
func (e *RoundAbandonedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Cause != nil {
		return fmt.Sprintf("object removal round abandoned: %s: %v", e.Reason, e.Cause)
	}
	return "object removal round abandoned: " + e.Reason
}

// Unwrap returns the underlying cause, if any.
func (e *RoundAbandonedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Is reports whether target matches [ErrRoundAbandoned].
func (e *RoundAbandonedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrRoundAbandoned
}

// InvalidRewriteSelectionError reports an invalid rewrite selection or option combination.
type InvalidRewriteSelectionError struct {
	Choice string
	Factor int
	Reason string
}

// Error formats the invalid rewrite selection error.
func (e *InvalidRewriteSelectionError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("repack: invalid rewrite selection %q: %s", e.Choice, e.Reason)
}

// Is reports whether target matches [ErrInvalidRewriteSelection].
func (e *InvalidRewriteSelectionError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidRewriteSelection
}

// InvalidEvictPromisorOptionsError reports an invalid [EvictPromisorOptions] field.
type InvalidEvictPromisorOptionsError struct {
	Field  string
	Reason string
}

// Error formats the invalid promisor eviction options error.
func (e *InvalidEvictPromisorOptionsError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("repack: invalid EvictPromisorOptions.%s: %s", e.Field, e.Reason)
}

// Is reports whether target matches [ErrInvalidEvictPromisorOptions] or [ErrInvalidRewriteSelection].
func (e *InvalidEvictPromisorOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidEvictPromisorOptions || target == ErrInvalidRewriteSelection
}

// PackPinnedError reports that a pack cannot be retired immediately because
// one or more in-process reader pins are active on it.
type PackPinnedError struct {
	Pack string
}

// Error formats the active-pin refusal error.
func (e *PackPinnedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Pack != "" {
		return fmt.Sprintf("repack: pack %q has active reader pins", e.Pack)
	}
	return ErrPackPinned.Error()
}

// Is reports whether target matches [ErrPackPinned].
func (e *PackPinnedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrPackPinned
}
