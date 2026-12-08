package repository

import (
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// ErrorKind classifies repository coordination and assembly errors. Its Go type
// is distinct from [object.ErrorKind], [reference.ErrorKind], and
// [worktree.ErrorKind] so every repository error kind is distinguishable via
// [errors.Is].
type ErrorKind string

// Error returns the sentinel diagnostic string of k.
func (k ErrorKind) Error() string { return string(k) }

// String returns the sentinel diagnostic string of k.
func (k ErrorKind) String() string { return string(k) }

// IsCheckedOutBranch reports whether k is [ErrCheckedOutBranch].
func (k ErrorKind) IsCheckedOutBranch() bool { return k == ErrCheckedOutBranch }

// IsUnheldTarget reports whether k is [ErrUnheldTarget].
func (k ErrorKind) IsUnheldTarget() bool { return k == ErrUnheldTarget }

// IsPublicationDenied reports whether k is [ErrPublicationDenied].
func (k ErrorKind) IsPublicationDenied() bool { return k == ErrPublicationDenied }

const (
	// ErrCheckedOutBranch reports that a reference or reflog mutation would alter a
	// checked-out branch, worktree HEAD, or symbolic chain without own-update
	// authority or explicit caller override.
	ErrCheckedOutBranch ErrorKind = "repository: checked-out branch"

	// ErrUnheldTarget reports that a reference or reflog mutation sets a direct
	// object ID not held in the repository's object store.
	ErrUnheldTarget ErrorKind = "repository: unheld target"

	// ErrInconsistentParts reports that repository parts disagree on
	// [object.Format] or omit required worktree registry state.
	ErrInconsistentParts ErrorKind = "repository: inconsistent parts"

	// ErrMissingContext reports that an operation requested an implicit current
	// reference or worktree session absent from the assembled repository.
	ErrMissingContext ErrorKind = "repository: missing repository context"

	// ErrRepositoryExists reports that repository creation encountered an existing
	// repository or non-empty part.
	ErrRepositoryExists ErrorKind = "repository: repository already exists"

	// ErrNoRepository reports that repository opening or discovery found no
	// recognizable repository.
	ErrNoRepository ErrorKind = "repository: no repository found"

	// ErrPublicationDenied reports that a configured [reference.Validator] rejected
	// a proposed reference or reflog mutation.
	ErrPublicationDenied ErrorKind = "repository: reference publication denied"

	// ErrUnsupportedFormat reports an unsupported repository format version or
	// extension declaration.
	ErrUnsupportedFormat ErrorKind = "repository: unsupported format"
)

// CheckedOutBranchError carries the rejected update and worktree metadata for
// [ErrCheckedOutBranch].
type CheckedOutBranchError struct {
	Update       reference.Update
	WorktreeID   string
	WorktreePath string
	Reason       string
}

// Kind returns [ErrCheckedOutBranch], or "" when e is nil.
func (e *CheckedOutBranchError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrCheckedOutBranch
}

// Error formats the checked-out branch refusal diagnostic.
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
		return fmt.Sprintf("repository: checked-out branch %q in worktree %q: %s", e.Update.Name, wtDesc, e.Reason)
	}
	return fmt.Sprintf("repository: checked-out branch %q in worktree %q", e.Update.Name, wtDesc)
}

// Is reports whether target matches [ErrCheckedOutBranch].
func (e *CheckedOutBranchError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrCheckedOutBranch
}

// IsCheckedOutBranch marks [*CheckedOutBranchError] for cross-package checks.
func (e *CheckedOutBranchError) IsCheckedOutBranch() bool { return e != nil }

// CheckedOutBranchDetails returns the rejected update and worktree metadata on
// e so higher-tier callers can preserve structured details without importing
// package repository.
func (e *CheckedOutBranchError) CheckedOutBranchDetails() (update reference.Update, worktreeID, worktreePath, reason string) {
	if e == nil {
		return reference.Update{}, "", "", ""
	}
	return e.Update, e.WorktreeID, e.WorktreePath, e.Reason
}

// UnheldTargetError carries the rejected update and missing [object.ID] for
// [ErrUnheldTarget].
type UnheldTargetError struct {
	Update reference.Update
	Target object.ID
}

// Kind returns [ErrUnheldTarget], or "" when e is nil.
func (e *UnheldTargetError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrUnheldTarget
}

// Error formats the unheld reference target diagnostic.
func (e *UnheldTargetError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("repository: unheld target %s for reference %q", e.Target, e.Update.Name)
}

// Is reports whether target matches [ErrUnheldTarget].
func (e *UnheldTargetError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrUnheldTarget
}

// IsUnheldTarget marks [*UnheldTargetError] for cross-package checks.
func (e *UnheldTargetError) IsUnheldTarget() bool { return e != nil }

// InconsistentPartsError carries the conflicting part, hash formats, and reason
// for [ErrInconsistentParts].
type InconsistentPartsError struct {
	Part           string
	ExpectedFormat object.Format
	ActualFormat   object.Format
	Reason         string
}

// Kind returns [ErrInconsistentParts], or "" when e is nil.
func (e *InconsistentPartsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInconsistentParts
}

// Error formats the inconsistent repository parts diagnostic.
func (e *InconsistentPartsError) Error() string {
	if e == nil {
		return "<nil>"
	}
	switch {
	case e.Part != "" && e.Reason != "":
		return fmt.Sprintf("repository: inconsistent parts (%s): %s", e.Part, e.Reason)
	case e.Part != "" && (e.ExpectedFormat.Valid() || e.ActualFormat.Valid()):
		return fmt.Sprintf("repository: inconsistent parts (%s): expected format %q, got %q", e.Part, e.ExpectedFormat, e.ActualFormat)
	case e.Reason != "":
		return fmt.Sprintf("repository: inconsistent parts: %s", e.Reason)
	case e.Part != "":
		return fmt.Sprintf("repository: inconsistent parts (%s)", e.Part)
	default:
		return string(ErrInconsistentParts)
	}
}

// Is reports whether target matches [ErrInconsistentParts].
func (e *InconsistentPartsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInconsistentParts
}

// MissingContextError carries the operation and absent implicit context for
// [ErrMissingContext].
type MissingContextError struct {
	Operation string
	Missing   string
}

// Kind returns [ErrMissingContext], or "" when e is nil.
func (e *MissingContextError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrMissingContext
}

// Error formats the missing repository context diagnostic.
func (e *MissingContextError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Operation != "" && e.Missing != "" {
		return fmt.Sprintf("repository: missing %s context for %s", e.Missing, e.Operation)
	}
	if e.Missing != "" {
		return fmt.Sprintf("repository: missing %s context", e.Missing)
	}
	return string(ErrMissingContext)
}

// Is reports whether target matches [ErrMissingContext].
func (e *MissingContextError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrMissingContext
}

// ExistsError carries the destination location or non-empty part for
// [ErrRepositoryExists].
type ExistsError struct {
	Location string
	Part     string
}

// Kind returns [ErrRepositoryExists], or "" when e is nil.
func (e *ExistsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrRepositoryExists
}

// Error formats the existing-repository refusal diagnostic.
func (e *ExistsError) Error() string {
	if e == nil {
		return "<nil>"
	}
	switch {
	case e.Location != "" && e.Part != "":
		return fmt.Sprintf("repository: repository already exists at %q (%s)", e.Location, e.Part)
	case e.Location != "":
		return fmt.Sprintf("repository: repository already exists at %q", e.Location)
	case e.Part != "":
		return fmt.Sprintf("repository: repository already exists (%s)", e.Part)
	default:
		return string(ErrRepositoryExists)
	}
}

// Is reports whether target matches [ErrRepositoryExists].
func (e *ExistsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrRepositoryExists
}

// NoRepositoryError carries the probed location or part for [ErrNoRepository].
type NoRepositoryError struct {
	Location string
	Part     string
}

// Kind returns [ErrNoRepository], or "" when e is nil.
func (e *NoRepositoryError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrNoRepository
}

// Error formats the missing-repository diagnostic.
func (e *NoRepositoryError) Error() string {
	if e == nil {
		return "<nil>"
	}
	switch {
	case e.Location != "" && e.Part != "":
		return fmt.Sprintf("repository: no repository found at %q (%s)", e.Location, e.Part)
	case e.Location != "":
		return fmt.Sprintf("repository: no repository found at %q", e.Location)
	case e.Part != "":
		return fmt.Sprintf("repository: no repository found (%s)", e.Part)
	default:
		return string(ErrNoRepository)
	}
}

// Is reports whether target matches [ErrNoRepository].
func (e *NoRepositoryError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrNoRepository
}

// PublicationDeniedError carries the rejected operation, affected reference
// names, diagnostic reason, and underlying validator cause for
// [ErrPublicationDenied].
type PublicationDeniedError struct {
	Operation string
	Names     []reference.Name
	Reason    string
	Cause     error
}

// Kind returns [ErrPublicationDenied], or "" when e is nil.
func (e *PublicationDeniedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrPublicationDenied
}

// Error formats the reference publication denial diagnostic.
func (e *PublicationDeniedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	var namesDesc string
	if len(e.Names) > 0 {
		parts := make([]string, len(e.Names))
		for i, n := range e.Names {
			parts[i] = n.String()
		}
		namesDesc = strings.Join(parts, ", ")
	}
	reason := e.Reason
	if reason == "" && e.Cause != nil {
		reason = e.Cause.Error()
	}
	switch {
	case e.Operation != "" && namesDesc != "" && reason != "":
		return fmt.Sprintf("repository: reference publication denied in %s for [%s]: %s", e.Operation, namesDesc, reason)
	case e.Operation != "" && reason != "":
		return fmt.Sprintf("repository: reference publication denied in %s: %s", e.Operation, reason)
	case namesDesc != "" && reason != "":
		return fmt.Sprintf("repository: reference publication denied for [%s]: %s", namesDesc, reason)
	case reason != "":
		return fmt.Sprintf("repository: reference publication denied: %s", reason)
	default:
		return string(ErrPublicationDenied)
	}
}

// Is reports whether target matches [ErrPublicationDenied].
func (e *PublicationDeniedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrPublicationDenied
}

// Unwrap returns Cause.
func (e *PublicationDeniedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// IsPublicationDenied marks [*PublicationDeniedError] for cross-package checks.
func (e *PublicationDeniedError) IsPublicationDenied() bool { return e != nil }

// UnsupportedFormatError reports an unsupported repository format version or
// extension declaration.
type UnsupportedFormatError struct {
	Location    string
	Line        int
	Declaration string
	Value       string
	Version     int
	HasVersion  bool
	Reason      string
}

// Kind returns [ErrUnsupportedFormat], or "" when e is nil.
func (e *UnsupportedFormatError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrUnsupportedFormat
}

// Error formats the unsupported repository format diagnostic.
func (e *UnsupportedFormatError) Error() string {
	if e == nil {
		return "<nil>"
	}
	var loc string
	if e.Location != "" {
		if e.Line > 0 {
			loc = fmt.Sprintf(" (%s:%d)", e.Location, e.Line)
		} else {
			loc = fmt.Sprintf(" (%s)", e.Location)
		}
	}
	decl := e.Declaration
	if decl == "" && e.HasVersion {
		decl = fmt.Sprintf("version=%d", e.Version)
	}
	switch {
	case decl != "" && e.Value != "" && e.Reason != "":
		return fmt.Sprintf("repository: unsupported format%s %s=%q: %s", loc, decl, e.Value, e.Reason)
	case decl != "" && e.Reason != "":
		return fmt.Sprintf("repository: unsupported format%s %s: %s", loc, decl, e.Reason)
	case decl != "" && e.Value != "":
		return fmt.Sprintf("repository: unsupported format%s %s=%q", loc, decl, e.Value)
	case decl != "":
		return fmt.Sprintf("repository: unsupported format%s %s", loc, decl)
	case e.Reason != "":
		return fmt.Sprintf("repository: unsupported format%s: %s", loc, e.Reason)
	default:
		return string(ErrUnsupportedFormat)
	}
}

// Is reports whether target matches [ErrUnsupportedFormat].
func (e *UnsupportedFormatError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrUnsupportedFormat
}
