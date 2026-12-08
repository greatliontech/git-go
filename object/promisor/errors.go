package promisor

import (
	"fmt"

	"github.com/greatliontech/git-go/object"
)

// ErrorKind classifies domain errors originating in package promisor.
type ErrorKind string

// Error returns the sentinel error string.
func (k ErrorKind) Error() string { return string(k) }

// Sentinels for promisor operations.
const (
	ErrPromised        ErrorKind = "promisor: object promised"
	ErrInvalidRef      ErrorKind = "promisor: invalid promisor ref"
	ErrFetchFailed     ErrorKind = "promisor: fetch failed"
	ErrIncompleteFetch ErrorKind = "promisor: incomplete fetch"
)

// InvalidRefError reports an invalid reference line in a .promisor file.
type InvalidRefError struct {
	RefName string
	Reason  string
}

// Error formats the invalid promisor reference error message.
func (e *InvalidRefError) Error() string {
	if e == nil {
		return ErrInvalidRef.Error()
	}
	return fmt.Sprintf("promisor: invalid promisor ref %q: %s", e.RefName, e.Reason)
}

// Is reports whether target matches [ErrInvalidRef].
func (e *InvalidRefError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidRef
}

// PromisedError reports that an object is absent locally because it is promised
// by a promisor pack or promisor provenance record.
type PromisedError struct {
	ID       object.ID
	BaseID   object.ID
	SourceID object.ID
	Reason   string
	Cause    error
}

// Error formats the promised-object absence error message.
func (e *PromisedError) Error() string {
	if e == nil {
		return ErrPromised.Error()
	}
	if e.Reason != "" {
		return fmt.Sprintf("promised object not held locally: %s (%s)", e.ID.String(), e.Reason)
	}
	return fmt.Sprintf("promised object not held locally: %s", e.ID.String())
}

// Unwrap returns the underlying cause, if any.
func (e *PromisedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Is reports whether target matches [ErrPromised].
func (e *PromisedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrPromised
}

// IsPromised marks PromisedError as an absent promised-object lookup miss for
// cross-package graph walkers without requiring an object/promisor import.
func (e *PromisedError) IsPromised() bool {
	return e != nil
}

// WithSourceID returns a copy of e with ID populated when not already set.
func (e *PromisedError) WithSourceID(id object.ID) (error, bool) {
	if e == nil {
		return nil, false
	}
	if e.ID.IsSet() {
		return e, false
	}
	cp := *e
	cp.ID = id
	return &cp, true
}

// WithBaseID returns a copy of e with ID and BaseID populated when not already set.
func (e *PromisedError) WithBaseID(id, baseID object.ID) (error, bool) {
	if e == nil {
		return nil, false
	}
	changed := false
	cp := *e
	if !cp.ID.IsSet() && id.IsSet() {
		cp.ID = id
		changed = true
	}
	if !cp.BaseID.IsSet() && baseID.IsSet() {
		cp.BaseID = baseID
		changed = true
	}
	return &cp, changed
}

// FetchError reports a failure returned by a promisor [Fetcher] or [SizeFetcher].
type FetchError struct {
	ID    object.ID
	Cause error
}

// Error formats the promisor fetch failure error message.
func (e *FetchError) Error() string {
	if e == nil {
		return ErrFetchFailed.Error()
	}
	if e.Cause != nil {
		return fmt.Sprintf("promisor: fetch %s: %v", e.ID.String(), e.Cause)
	}
	return fmt.Sprintf("promisor: fetch %s failed", e.ID.String())
}

// Unwrap returns the underlying fetch failure cause, if any.
func (e *FetchError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Is reports whether target matches [ErrFetchFailed].
func (e *FetchError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrFetchFailed
}

// WithSourceID returns a copy of e with ID populated when not already set.
func (e *FetchError) WithSourceID(id object.ID) (error, bool) {
	if e == nil {
		return nil, false
	}
	if e.ID.IsSet() {
		return e, false
	}
	cp := *e
	cp.ID = id
	return &cp, true
}

// IncompleteFetchError reports that a [Fetcher] or [SizeFetcher] completed
// without supplying a requested promised object or size.
type IncompleteFetchError struct {
	ID       object.ID
	SourceID object.ID
	Reason   string
	Cause    error
}

// Error formats the incomplete promisor fetch error message.
func (e *IncompleteFetchError) Error() string {
	if e == nil {
		return ErrIncompleteFetch.Error()
	}
	if e.Reason != "" {
		return fmt.Sprintf("promisor: incomplete fetch for %s: %s", e.ID.String(), e.Reason)
	}
	return fmt.Sprintf("promisor: incomplete fetch for %s", e.ID.String())
}

// Unwrap returns the underlying cause, if any.
func (e *IncompleteFetchError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Is reports whether target matches [ErrIncompleteFetch] or [ErrPromised].
func (e *IncompleteFetchError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrIncompleteFetch || target == ErrPromised
}

// IsPromised marks IncompleteFetchError as an absent promised-object lookup miss.
func (e *IncompleteFetchError) IsPromised() bool {
	return e != nil
}

// WithSourceID returns a copy of e with ID populated when not already set.
func (e *IncompleteFetchError) WithSourceID(id object.ID) (error, bool) {
	if e == nil {
		return nil, false
	}
	if e.ID.IsSet() {
		return e, false
	}
	cp := *e
	cp.ID = id
	return &cp, true
}
