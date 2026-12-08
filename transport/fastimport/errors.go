// Package fastimport implements Git fast-import stream parsing and consumption
// and fast-export stream encoding and history production over narrow object,
// reference, signature, and staging capabilities without ambient filesystem or
// configuration access.
package fastimport

import (
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// ErrorKind classifies terminal fast-import and fast-export failures.
type ErrorKind string

// Sentinel errors for [errors.Is] classification across fast-import and
// fast-export operations.
const (
	// ErrInvalidImportStream matches [*InvalidImportStreamError] (invalid
	// command, field, ordering, unresolved mark, wrong object type, missing
	// terminator, exceeded stream bound, or refused signed input).
	ErrInvalidImportStream ErrorKind = "fastimport: invalid import stream"
	// ErrInvalidExportRequest matches [*InvalidExportRequestError] (unknown
	// export mode, invalid selection or marks input, or content refused by the
	// selected signature, encoding, or filtered-tag policy).
	ErrInvalidExportRequest ErrorKind = "fastimport: invalid export request"
	// ErrCheckedOutBranch matches [*CheckedOutBranchError] and repository
	// checked-out-branch rejections when an import attempts to update or delete
	// a branch checked out in an attached worktree without an explicit override.
	ErrCheckedOutBranch ErrorKind = "fastimport: checked-out branch"
)

// Error returns the canonical sentinel label for k.
func (k ErrorKind) Error() string { return string(k) }

// IsCheckedOutBranch reports whether k is [ErrCheckedOutBranch].
func (k ErrorKind) IsCheckedOutBranch() bool {
	return k == ErrCheckedOutBranch
}

// InvalidImportStreamError reports a grammatical, structural, mark-resolution,
// object-type, bound, or signing-policy violation in a fast-import stream.
type InvalidImportStreamError struct {
	Command    string
	Offset     int64
	Field      string
	Mark       uint64
	ObjectID   object.ID
	Bound      string
	Limit      int64
	Observed   int64
	Reason     string
	Cause      error
	Completed  int
	ObjectIDs  []object.ID
	MarksCount int
}

// Kind returns [ErrInvalidImportStream], or "" when e is nil.
func (e *InvalidImportStreamError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidImportStream
}

// Error formats e without exposing unredacted external paths.
func (e *InvalidImportStreamError) Error() string {
	if e == nil {
		return "<nil>"
	}
	var prefix string
	if e.Command != "" {
		prefix = fmt.Sprintf("fastimport: %s at byte %d", e.Command, e.Offset)
	} else {
		prefix = fmt.Sprintf("fastimport: at byte %d", e.Offset)
	}
	if e.Field != "" {
		prefix += " (" + e.Field + ")"
	}
	if e.Bound != "" {
		return fmt.Sprintf("%s: bound %s exceeded (%d > %d): %s", prefix, e.Bound, e.Observed, e.Limit, e.Reason)
	}
	if e.Reason != "" {
		return prefix + ": " + e.Reason
	}
	if e.Cause != nil {
		return prefix + ": " + e.Cause.Error()
	}
	return prefix + ": invalid import stream"
}

// Is matches [ErrInvalidImportStream].
func (e *InvalidImportStreamError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidImportStream
}

// Unwrap returns e.Cause.
func (e *InvalidImportStreamError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// InvalidExportRequestError reports an invalid fast-export option, selection,
// marks input, or policy refusal during export.
type InvalidExportRequestError struct {
	Field    string
	Value    string
	ObjectID object.ID
	Reason   string
	Cause    error
}

// Kind returns [ErrInvalidExportRequest], or "" when e is nil.
func (e *InvalidExportRequestError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidExportRequest
}

// Error formats e for diagnostics.
func (e *InvalidExportRequestError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Field != "" && e.Reason != "" {
		return fmt.Sprintf("fastimport: invalid export request (%s): %s", e.Field, e.Reason)
	}
	if e.Reason != "" {
		return "fastimport: invalid export request: " + e.Reason
	}
	if e.Cause != nil {
		return "fastimport: invalid export request: " + e.Cause.Error()
	}
	return "fastimport: invalid export request"
}

// Is matches [ErrInvalidExportRequest].
func (e *InvalidExportRequestError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidExportRequest
}

// Unwrap returns e.Cause.
func (e *InvalidExportRequestError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// ImportDependencyError wraps a stream, object-store, reference-batch,
// expression, signature, or marks-file failure while retaining partial
// completed checkpoints and published objects.
type ImportDependencyError struct {
	Phase    string
	Command  string
	Offset   int64
	Field    string
	Mark     uint64
	ObjectID object.ID
	Cause    error
	Partial  ImportResult
}

// Error formats e with its phase and underlying cause.
func (e *ImportDependencyError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Command != "" && e.Cause != nil {
		return fmt.Sprintf("fastimport: %s during %s at byte %d: %v", e.Phase, e.Command, e.Offset, e.Cause)
	}
	if e.Phase != "" && e.Cause != nil {
		return fmt.Sprintf("fastimport: %s: %v", e.Phase, e.Cause)
	}
	if e.Cause != nil {
		return "fastimport: " + e.Cause.Error()
	}
	return "fastimport: dependency failure"
}

// Unwrap returns e.Cause so callers preserve the underlying store, batch,
// cancellation, or signature error kind.
func (e *ImportDependencyError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// CheckedOutBranchError reports that an import refused to update or delete a
// reference currently checked out in an attached worktree.
type CheckedOutBranchError struct {
	Update       reference.Update
	WorktreeID   string
	WorktreePath string
	Reason       string
	Cause        error
}

// Kind returns [ErrCheckedOutBranch], or "" when e is nil.
func (e *CheckedOutBranchError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrCheckedOutBranch
}

// Error formats e for diagnostics.
func (e *CheckedOutBranchError) Error() string {
	if e == nil {
		return "<nil>"
	}
	wtDesc := e.WorktreeID
	if wtDesc == "" {
		wtDesc = e.WorktreePath
	}
	if wtDesc == "" {
		wtDesc = "main"
	}
	if e.Reason != "" {
		return fmt.Sprintf("fastimport: checked-out branch %q in worktree %q: %s", e.Update.Name, wtDesc, e.Reason)
	}
	return fmt.Sprintf("fastimport: checked-out branch %q in worktree %q", e.Update.Name, wtDesc)
}

// Is matches [ErrCheckedOutBranch] and compatible checked-out-branch sentinels.
func (e *CheckedOutBranchError) Is(target error) bool {
	if e == nil {
		return false
	}
	if target == ErrCheckedOutBranch {
		return true
	}
	m, ok := target.(interface{ IsCheckedOutBranch() bool })
	return ok && m.IsCheckedOutBranch()
}

// Unwrap returns e.Cause.
func (e *CheckedOutBranchError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// IsCheckedOutBranch reports true for a non-nil [CheckedOutBranchError].
func (e *CheckedOutBranchError) IsCheckedOutBranch() bool {
	return e != nil
}
