// Package notes implements Git notes inspection, editing, batch copying,
// pruning, commit-rewrite note transfer, and five-strategy notes merging with
// conflict finalization and abandonment. Operations run against an explicit
// [Target] and typed request structs without reading ambient configuration or
// OS globals.
//
// # Start Here
//
//   - [ForWorktree], [ForRepository], and [ForStores]: build a [Target] from
//     a worktree, repository, or narrow object and reference readers.
//   - [Show] and [List]: read note contents for an object or enumerate all
//     annotated objects under a notes ref.
//   - [Add], [Append], [Remove], [Copy], [CopyBatch], [Prune], and [Rewrite]:
//     create, update, copy, and clean up notes across commits.
//   - [Merge], [MergeResolve], [MergeFinalize], and [MergeAbort]: merge notes
//     trees and resolve, finalize, or abandon merge conflicts.
package notes

import (
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// ErrorKind classifies porcelain notes errors.
type ErrorKind string

// String returns the string representation of k.
func (k ErrorKind) String() string { return string(k) }

// Error returns the string representation of k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrInvalidOptions indicates invalid or mutually incompatible porcelain notes
	// options.
	ErrInvalidOptions ErrorKind = "notes: invalid options"
	// ErrPreconditionFailed indicates a failed porcelain notes precondition such as
	// a write target outside `refs/notes/`, an existing note without force, a
	// missing note without ignore-missing, both merge sides absent, no active notes
	// merge, or an incomplete in-process conflict resolution set.
	ErrPreconditionFailed ErrorKind = "notes: precondition failed"
	// ErrPartialPublication reports that notes objects were persisted to the object
	// store before the subsequent reference update failed.
	ErrPartialPublication ErrorKind = "notes: partial publication"
)

// InvalidOptionsError reports an invalid or mutually incompatible option in a
// porcelain notes request.
type InvalidOptionsError struct {
	Operation string
	Option    string
	Value     string
	Reason    string
	Cause     error
}

// Kind returns [ErrInvalidOptions].
func (e *InvalidOptionsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidOptions
}

// Error returns a formatted description of the invalid options error.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Option != "" && e.Value != "" {
		return fmt.Sprintf("%s: %s=%q: %s", ErrInvalidOptions, e.Option, e.Value, e.Reason)
	}
	if e.Option != "" {
		return fmt.Sprintf("%s: %s: %s", ErrInvalidOptions, e.Option, e.Reason)
	}
	return fmt.Sprintf("%s: %s", ErrInvalidOptions, e.Reason)
}

// Is reports whether target matches [ErrInvalidOptions].
func (e *InvalidOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidOptions
}

// Unwrap returns the underlying cause, if any.
func (e *InvalidOptionsError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// PreconditionError reports a failed notes operation precondition.
type PreconditionError struct {
	Operation   string
	Check       string
	Ref         reference.Name
	AnnotatedID object.ID
	Reason      string
	Cause       error
}

// Kind returns [ErrPreconditionFailed].
func (e *PreconditionError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrPreconditionFailed
}

// Error returns a formatted description of the precondition failure.
func (e *PreconditionError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if !e.Ref.IsZero() {
		return fmt.Sprintf("%s (%s on %s): %s", ErrPreconditionFailed, e.Check, e.Ref, e.Reason)
	}
	if e.AnnotatedID.IsSet() {
		return fmt.Sprintf("%s (%s on %s): %s", ErrPreconditionFailed, e.Check, e.AnnotatedID, e.Reason)
	}
	return fmt.Sprintf("%s (%s): %s", ErrPreconditionFailed, e.Check, e.Reason)
}

// Is reports whether target matches [ErrPreconditionFailed].
func (e *PreconditionError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrPreconditionFailed
}

// Unwrap returns the underlying cause, if any.
func (e *PreconditionError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// PartialPublicationError reports that objects were persisted to the object
// store before the final reference update failed or was cancelled.
type PartialPublicationError struct {
	Ref               reference.Name
	PublishedTreeID   object.ID
	PublishedCommitID object.ID
	PersistedIDs      []object.ID
	Cause             error
}

// Kind returns [ErrPartialPublication].
func (e *PartialPublicationError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrPartialPublication
}

// Error returns a formatted description of the partial publication error.
func (e *PartialPublicationError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("%s updating %s to %s: %v", ErrPartialPublication, e.Ref, e.PublishedCommitID, e.Cause)
}

// Is reports whether target matches [ErrPartialPublication].
func (e *PartialPublicationError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrPartialPublication
}

// Unwrap returns the underlying reference update or cancellation error.
func (e *PartialPublicationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}
