// Package bundle implements Git bundle v2 and v3 header codecs, prerequisite
// reachability verification, pack unbundling, forward-only bundle stream
// writing, and bundle-URI list parsing over narrow capabilities and byte
// streams without requiring an open repository.
package bundle

import (
	"fmt"
	"slices"

	"github.com/greatliontech/git-go/object"
)

// ErrorKind classifies structured errors returned by package bundle.
type ErrorKind string

// Error returns the canonical sentinel string for k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrInvalidBundle reports an unknown bundle signature, unsupported capability,
	// malformed or incomplete header record, or unrepresentable supplied header
	// value.
	ErrInvalidBundle ErrorKind = "transport/bundle: invalid bundle"

	// ErrPrerequisiteMissing reports that one or more bundle prerequisite commits
	// or their required reachable history are absent from the receiving object
	// source.
	ErrPrerequisiteMissing ErrorKind = "transport/bundle: bundle prerequisite missing"

	// ErrCarrierFailure reports exhausted header bounds, unsupported operations
	// (such as push to a read-only bundle), or underlying bundle stream failures.
	ErrCarrierFailure ErrorKind = "transport/bundle: carrier failure"
)

// InvalidBundleError carries the byte offset and offending header field for a
// malformed or unsupported bundle header or write request.
type InvalidBundleError struct {
	Offset int64
	Field  string
	Value  string
	Reason string
	Cause  error
}

// Kind returns [ErrInvalidBundle], or "" when e is nil.
func (e *InvalidBundleError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidBundle
}

// Error formats the invalid-bundle offset, field, and reason.
func (e *InvalidBundleError) Error() string {
	if e == nil {
		return ErrInvalidBundle.Error()
	}
	if e.Field != "" && e.Reason != "" {
		return fmt.Sprintf("invalid bundle at offset %d (%s): %s", e.Offset, e.Field, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("invalid bundle at offset %d: %s", e.Offset, e.Reason)
	}
	return ErrInvalidBundle.Error()
}

// Is reports whether target is [ErrInvalidBundle].
func (e *InvalidBundleError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidBundle
}

// Unwrap returns e.Cause, or nil when e is nil.
func (e *InvalidBundleError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// PrerequisiteMissingError reports missing prerequisite commits or incomplete
// reachable history required before unbundling a pack.
type PrerequisiteMissingError struct {
	MissingIDs []object.ID
	Reason     string
}

// Kind returns [ErrPrerequisiteMissing], or "" when e is nil.
func (e *PrerequisiteMissingError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrPrerequisiteMissing
}

// Error formats the missing bundle prerequisite count, first ID, and reason.
func (e *PrerequisiteMissingError) Error() string {
	if e == nil {
		return ErrPrerequisiteMissing.Error()
	}
	if len(e.MissingIDs) > 0 && e.Reason != "" {
		return fmt.Sprintf("bundle prerequisite missing (%d object(s), first %s): %s", len(e.MissingIDs), e.MissingIDs[0], e.Reason)
	}
	if len(e.MissingIDs) > 0 {
		return fmt.Sprintf("bundle prerequisite missing (%d object(s), first %s)", len(e.MissingIDs), e.MissingIDs[0])
	}
	if e.Reason != "" {
		return fmt.Sprintf("bundle prerequisite missing: %s", e.Reason)
	}
	return ErrPrerequisiteMissing.Error()
}

// Is reports whether target is [ErrPrerequisiteMissing].
func (e *PrerequisiteMissingError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrPrerequisiteMissing
}

// CarrierFailureError reports an exhausted bundle header bound, a read-only
// push refusal, or a bundle stream I/O failure.
type CarrierFailureError struct {
	Phase    string
	Bound    string
	Limit    int64
	Observed int64
	Offset   int64
	Reason   string
	Cause    error
}

// Kind returns [ErrCarrierFailure], or "" when e is nil.
func (e *CarrierFailureError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrCarrierFailure
}

// IsBoundExhausted reports whether e was caused by exhausting a finite header
// or stream bound.
func (e *CarrierFailureError) IsBoundExhausted() bool {
	return e != nil && e.Bound != ""
}

// Error formats the exhausted bundle bound or carrier failure phase and reason.
func (e *CarrierFailureError) Error() string {
	if e == nil {
		return ErrCarrierFailure.Error()
	}
	if e.Bound != "" {
		return fmt.Sprintf("bundle bound %s (%d) exceeded (%d) at offset %d", e.Bound, e.Limit, e.Observed, e.Offset)
	}
	if e.Phase != "" && e.Reason != "" {
		return fmt.Sprintf("bundle %s failure: %s", e.Phase, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("bundle failure: %s", e.Reason)
	}
	return ErrCarrierFailure.Error()
}

// Is reports whether target is [ErrCarrierFailure].
func (e *CarrierFailureError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrCarrierFailure
}

// Unwrap returns e.Cause, or nil when e is nil.
func (e *CarrierFailureError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func cloneMissingIDs(ids []object.ID) []object.ID {
	out := slices.Clone(ids)
	object.SortIDs(out)
	return slices.Compact(out)
}
