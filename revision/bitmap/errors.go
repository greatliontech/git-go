// Package bitmap implements reachability bitmap version 1 wire codecs,
// pack and multi-pack-index bit-position spaces, multi-layer type-bitmap
// families, commit window selection, pseudo-merge grouping, XOR-compressed
// bitmap building, object-walk reachability acceleration, and structural and
// object-closure verification.
package bitmap

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
)

func checkContext(ctx context.Context) error {
	if ctx == nil {
		panic("bitmap: nil context.Context is misuse")
	}
	return ctx.Err()
}

// ErrorKind classifies domain errors originating in the bitmap package.
type ErrorKind string

// Error returns the human-readable description of k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrInvalidOptions matches [*InvalidOptionsError].
	ErrInvalidOptions ErrorKind = "bitmap: invalid options"
	// ErrWritingRefused matches [*WritingRefusedError].
	ErrWritingRefused ErrorKind = "bitmap: writing refused"
)

// InvalidOptionsError reports an invalid bitmap option, such as an unknown
// selection mode, trust mode, or damage policy, an invalid pseudo-merge group
// parameter, a missing pseudo-merge pattern, or an unstable cutoff earlier than
// its stable cutoff.
type InvalidOptionsError struct {
	Option string
	Group  string
	Value  string
	Reason string
	Cause  error
}

// Error returns the formatted error message.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return string(ErrInvalidOptions)
	}
	if e.Group != "" && e.Option != "" && e.Reason != "" {
		return fmt.Sprintf("bitmap: invalid option %s on pseudo-merge group %q: %s", e.Option, e.Group, e.Reason)
	}
	if e.Option != "" && e.Value != "" && e.Reason != "" {
		return fmt.Sprintf("bitmap: invalid option %s (%s): %s", e.Option, e.Value, e.Reason)
	}
	if e.Option != "" && e.Reason != "" {
		return fmt.Sprintf("bitmap: invalid option %s: %s", e.Option, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("bitmap: invalid options: %s", e.Reason)
	}
	return string(ErrInvalidOptions)
}

// Is reports whether target matches [ErrInvalidOptions].
func (e *InvalidOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidOptions
}

// Unwrap returns e.Cause.
func (e *InvalidOptionsError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// WritingRefusedError reports that bitmap generation was refused because the
// target lacks object-link closure from a selected or pseudo-merge commit, a
// selected commit lies outside the target, an unambiguous target position
// mapping is unavailable, or a count or offset exceeds format bounds.
type WritingRefusedError struct {
	Target   string
	CommitID object.ID
	ObjectID object.ID
	Field    string
	Value    uint64
	Max      uint64
	Reason   string
	Cause    error
}

// Error returns the formatted error message.
func (e *WritingRefusedError) Error() string {
	if e == nil {
		return string(ErrWritingRefused)
	}
	if e.CommitID.IsSet() && e.ObjectID.IsSet() && e.Reason != "" {
		return fmt.Sprintf("bitmap: writing refused for commit %s (object %s): %s", e.CommitID, e.ObjectID, e.Reason)
	}
	if e.CommitID.IsSet() && e.Reason != "" {
		return fmt.Sprintf("bitmap: writing refused for commit %s: %s", e.CommitID, e.Reason)
	}
	if e.Field != "" && e.Reason != "" {
		return fmt.Sprintf("bitmap: writing refused on %s (%d > %d): %s", e.Field, e.Value, e.Max, e.Reason)
	}
	if e.Target != "" && e.Reason != "" {
		return fmt.Sprintf("bitmap: writing refused on %q: %s", e.Target, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("bitmap: writing refused: %s", e.Reason)
	}
	return string(ErrWritingRefused)
}

// Is reports whether target matches [ErrWritingRefused].
func (e *WritingRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrWritingRefused
}

// Unwrap returns e.Cause.
func (e *WritingRefusedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}
