// Package delta implements Git binary delta codecs, hash-indexed binary delta
// encoding, base-free instruction validation, pathname hashing, and
// sliding-window search.
package delta

import (
	"fmt"

	"github.com/greatliontech/git-go/object"
)

// ErrorKind classifies domain errors originating in package delta.
type ErrorKind string

// Error returns the sentinel error string.
func (k ErrorKind) Error() string { return string(k) }

// Sentinels for delta format, limit, and search-option errors.
const (
	ErrInvalid              ErrorKind = "delta: invalid delta"
	ErrLimitExceeded        ErrorKind = "delta: delta limit exceeded"
	ErrInvalidSearchOptions ErrorKind = "delta: invalid search options"
)

// InvalidError reports malformed delta wire bytes.
type InvalidError struct {
	ID               object.ID
	Location, Reason string
	Offset           uint64
}

// Error formats the malformed delta error message.
func (e *InvalidError) Error() string {
	return fmt.Sprintf("delta: invalid delta at offset %d (%s): %s", e.Offset, e.Location, e.Reason)
}

// Is reports whether target matches [ErrInvalid] or [object.ErrCorrupt].
func (e *InvalidError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalid || target == object.ErrCorrupt
}

// WithSourceID returns a copy of e with ID populated when not already set.
func (e *InvalidError) WithSourceID(id object.ID) (error, bool) {
	if e.ID.IsSet() {
		return e, false
	}
	cp := *e
	cp.ID = id
	return &cp, true
}

// LimitKind identifies which delta resource bound was exceeded.
type LimitKind string

// Resource bound kinds reported by [*LimitExceededError].
const (
	LimitResultBytes LimitKind = "delta-result-bytes"
)

// LimitExceededError reports that a delta operation exceeded a configured resource bound.
type LimitExceededError struct {
	Kind                    LimitKind
	Limit, Observed, Offset uint64
	ID                      object.ID
	Location                string
}

// Error formats the exceeded resource bound error message.
func (e *LimitExceededError) Error() string {
	return fmt.Sprintf("delta: limit %s exceeded: observed %d > limit %d", e.Kind, e.Observed, e.Limit)
}

// Is reports whether target matches [ErrLimitExceeded].
func (e *LimitExceededError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrLimitExceeded
}

// WithSourceID returns a copy of e with ID populated when not already set.
func (e *LimitExceededError) WithSourceID(id object.ID) (error, bool) {
	if e.ID.IsSet() {
		return e, false
	}
	cp := *e
	cp.ID = id
	return &cp, true
}

// InvalidSearchOptionsError reports an invalid sliding-window search option.
type InvalidSearchOptionsError struct {
	Field, Value, Reason string
}

// Error formats the invalid search option error message.
func (e *InvalidSearchOptionsError) Error() string {
	if e == nil {
		return ErrInvalidSearchOptions.Error()
	}
	if e.Field != "" && e.Value != "" && e.Reason != "" {
		return fmt.Sprintf("delta: invalid search option %s=%s: %s", e.Field, e.Value, e.Reason)
	}
	if e.Field != "" && e.Reason != "" {
		return fmt.Sprintf("delta: invalid search option %s: %s", e.Field, e.Reason)
	}
	if e.Field != "" && e.Value != "" {
		return fmt.Sprintf("delta: invalid search option %s=%s", e.Field, e.Value)
	}
	if e.Field != "" {
		return fmt.Sprintf("delta: invalid search option %s", e.Field)
	}
	if e.Reason != "" {
		return fmt.Sprintf("delta: invalid search options: %s", e.Reason)
	}
	return ErrInvalidSearchOptions.Error()
}

// Is reports whether target matches [ErrInvalidSearchOptions].
func (e *InvalidSearchOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidSearchOptions
}
