package gitdir

import (
	"fmt"
	"strings"
)

// ErrorKind classifies `.git` directory layout, recognition, format, creation,
// and storage errors for [errors.Is] matching.
type ErrorKind string

// Error returns the error kind message.
func (k ErrorKind) Error() string { return string(k) }

// String returns the sentinel diagnostic string of k.
func (k ErrorKind) String() string { return string(k) }

const (
	// ErrUnknownExtension reports that a version-1 repository declared one or more
	// unimplemented extensions.
	ErrUnknownExtension ErrorKind = "gitdir: unknown repository extension"

	// ErrInvalidRepositoryInput reports contradictory repository options or
	// colliding/escaping paths.
	ErrInvalidRepositoryInput ErrorKind = "gitdir: invalid repository input"

	// ErrLocationOccupied reports a non-empty creation destination that holds no
	// recognizable repository.
	ErrLocationOccupied ErrorKind = "gitdir: location occupied"

	// ErrCreationCleanupRefused reports that explicit residue cleanup refused an
	// invalid staging container or an already recognizable or unowned destination.
	ErrCreationCleanupRefused ErrorKind = "gitdir: creation cleanup refused"

	// ErrCorrupt reports malformed `.git` location metadata or static advertisement
	// wire records.
	ErrCorrupt ErrorKind = "gitdir: corrupt"

	// ErrStorageFailure reports an underlying directory or file I/O failure.
	ErrStorageFailure ErrorKind = "gitdir: storage failure"

	// ErrOutcomeUnknown reports that a directory mutation may have taken effect
	// before post-publication durability synchronization failed.
	ErrOutcomeUnknown ErrorKind = "gitdir: outcome unknown"

	// ErrInvalidWorktreeInput reports an empty or unsafe registration identifier,
	// an unencodable location-link path, contradictory main/linked,
	// branch/detached, or relative-path inputs, or a request to repair the main
	// worktree as a linked worktree.
	ErrInvalidWorktreeInput ErrorKind = "gitdir: invalid worktree input"

	// ErrWorktreeLocationMismatch reports that existing worktree storage's `.git`
	// entry does not identify the registration being moved or removed, or that
	// repair encountered an existing `.git` entry identifying another registration
	// or repository.
	ErrWorktreeLocationMismatch ErrorKind = "gitdir: worktree location mismatch"

	// ErrWorktreeHasSubmodules reports that moving or removing a worktree was
	// refused because its registration holds a submodule repository under
	// `modules/` or its index holds a populated gitlink entry.
	ErrWorktreeHasSubmodules ErrorKind = "gitdir: worktree has submodules"
)

// UnknownExtensionError carries the configuration path, format version, and all
// unimplemented extension names for [ErrUnknownExtension].
type UnknownExtensionError struct {
	Path       string
	Version    int
	Extensions []string
}

// Kind returns [ErrUnknownExtension], or "" when e is nil.
func (e *UnknownExtensionError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrUnknownExtension
}

// Error formats the unknown repository extension diagnostic.
func (e *UnknownExtensionError) Error() string {
	if e == nil {
		return "<nil>"
	}
	exts := strings.Join(e.Extensions, ", ")
	switch {
	case e.Path != "" && exts != "":
		return fmt.Sprintf("gitdir: unknown repository extension(s) in %q (version %d): %s", e.Path, e.Version, exts)
	case exts != "":
		return fmt.Sprintf("gitdir: unknown repository extension(s) (version %d): %s", e.Version, exts)
	case e.Path != "":
		return fmt.Sprintf("gitdir: unknown repository extension in %q (version %d)", e.Path, e.Version)
	default:
		return string(ErrUnknownExtension)
	}
}

// Is reports whether target matches [ErrUnknownExtension].
func (e *UnknownExtensionError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrUnknownExtension
}

// InvalidRepositoryInputError carries the offending path, option field, value,
// and diagnostic reason for [ErrInvalidRepositoryInput].
type InvalidRepositoryInputError struct {
	Path   string
	Field  string
	Value  string
	Reason string
}

// Kind returns [ErrInvalidRepositoryInput], or "" when e is nil.
func (e *InvalidRepositoryInputError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidRepositoryInput
}

// Error formats the invalid repository input diagnostic.
func (e *InvalidRepositoryInputError) Error() string {
	if e == nil {
		return "<nil>"
	}
	var subject string
	switch {
	case e.Field != "" && e.Value != "":
		subject = fmt.Sprintf("%s=%q", e.Field, e.Value)
	case e.Field != "":
		subject = e.Field
	case e.Value != "":
		subject = fmt.Sprintf("%q", e.Value)
	}
	switch {
	case e.Path != "" && subject != "" && e.Reason != "":
		return fmt.Sprintf("gitdir: invalid repository input at %q (%s): %s", e.Path, subject, e.Reason)
	case e.Path != "" && e.Reason != "":
		return fmt.Sprintf("gitdir: invalid repository input at %q: %s", e.Path, e.Reason)
	case subject != "" && e.Reason != "":
		return fmt.Sprintf("gitdir: invalid repository input (%s): %s", subject, e.Reason)
	case e.Reason != "":
		return fmt.Sprintf("gitdir: invalid repository input: %s", e.Reason)
	case e.Path != "":
		return fmt.Sprintf("gitdir: invalid repository input at %q", e.Path)
	default:
		return string(ErrInvalidRepositoryInput)
	}
}

// Is reports whether target matches [ErrInvalidRepositoryInput].
func (e *InvalidRepositoryInputError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidRepositoryInput
}

// LocationOccupiedError carries the obstructed destination path for
// [ErrLocationOccupied].
type LocationOccupiedError struct {
	Path   string
	Reason string
}

// Kind returns [ErrLocationOccupied], or "" when e is nil.
func (e *LocationOccupiedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrLocationOccupied
}

// Error formats the occupied destination diagnostic.
func (e *LocationOccupiedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	switch {
	case e.Path != "" && e.Reason != "":
		return fmt.Sprintf("gitdir: location %q is occupied: %s", e.Path, e.Reason)
	case e.Path != "":
		return fmt.Sprintf("gitdir: location %q is occupied", e.Path)
	case e.Reason != "":
		return fmt.Sprintf("gitdir: location occupied: %s", e.Reason)
	default:
		return string(ErrLocationOccupied)
	}
}

// Is reports whether target matches [ErrLocationOccupied].
func (e *LocationOccupiedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrLocationOccupied
}

// CreationCleanupRefusedError carries the refused path, failed check, and
// diagnostic reason for [ErrCreationCleanupRefused].
type CreationCleanupRefusedError struct {
	Path   string
	Check  string
	Reason string
}

// Kind returns [ErrCreationCleanupRefused], or "" when e is nil.
func (e *CreationCleanupRefusedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrCreationCleanupRefused
}

// Error formats the creation cleanup refusal diagnostic.
func (e *CreationCleanupRefusedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	switch {
	case e.Path != "" && e.Check != "" && e.Reason != "":
		return fmt.Sprintf("gitdir: creation cleanup refused at %q (%s): %s", e.Path, e.Check, e.Reason)
	case e.Path != "" && e.Check != "":
		return fmt.Sprintf("gitdir: creation cleanup refused at %q (%s)", e.Path, e.Check)
	case e.Path != "" && e.Reason != "":
		return fmt.Sprintf("gitdir: creation cleanup refused at %q: %s", e.Path, e.Reason)
	case e.Reason != "":
		return fmt.Sprintf("gitdir: creation cleanup refused: %s", e.Reason)
	default:
		return string(ErrCreationCleanupRefused)
	}
}

// Is reports whether target matches [ErrCreationCleanupRefused].
func (e *CreationCleanupRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrCreationCleanupRefused
}

// CorruptError carries the file path, byte offset, offending field, and reason
// for [ErrCorrupt].
type CorruptError struct {
	Path   string
	Offset int64
	Field  string
	Reason string
	Cause  error
}

// Kind returns [ErrCorrupt], or "" when e is nil.
func (e *CorruptError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrCorrupt
}

// Error formats the corrupt layout or metadata diagnostic.
func (e *CorruptError) Error() string {
	if e == nil {
		return "<nil>"
	}
	reason := e.Reason
	if reason == "" && e.Cause != nil {
		reason = e.Cause.Error()
	}
	switch {
	case e.Path != "" && e.Field != "" && reason != "":
		return fmt.Sprintf("gitdir: corrupt %s in %q (offset %d): %s", e.Field, e.Path, e.Offset, reason)
	case e.Path != "" && reason != "":
		return fmt.Sprintf("gitdir: corrupt %q (offset %d): %s", e.Path, e.Offset, reason)
	case e.Path != "":
		return fmt.Sprintf("gitdir: corrupt %q", e.Path)
	case reason != "":
		return fmt.Sprintf("gitdir: corrupt: %s", reason)
	default:
		return string(ErrCorrupt)
	}
}

// Is reports whether target matches [ErrCorrupt].
func (e *CorruptError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrCorrupt
}

// Unwrap returns the underlying parse or validation error, if any.
func (e *CorruptError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// StorageFailureError carries the path, operation, optional worktree
// registration ID, removed and retained paths, and underlying OS cause for
// [ErrStorageFailure].
type StorageFailureError struct {
	Path          string
	Op            string
	ID            string
	RemovedPaths  []string
	RetainedPaths []string
	Cause         error
}

// Kind returns [ErrStorageFailure], or "" when e is nil.
func (e *StorageFailureError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrStorageFailure
}

// Error formats the storage I/O failure diagnostic.
func (e *StorageFailureError) Error() string {
	if e == nil {
		return "<nil>"
	}
	var suffix string
	if len(e.RemovedPaths) > 0 && len(e.RetainedPaths) > 0 {
		suffix = fmt.Sprintf(" (removed=%v, retained=%v)", e.RemovedPaths, e.RetainedPaths)
	} else if len(e.RemovedPaths) > 0 {
		suffix = fmt.Sprintf(" (removed=%v)", e.RemovedPaths)
	} else if len(e.RetainedPaths) > 0 {
		suffix = fmt.Sprintf(" (retained=%v)", e.RetainedPaths)
	}
	switch {
	case e.Op != "" && e.Path != "" && e.Cause != nil:
		return fmt.Sprintf("gitdir: storage failure (%s %q): %v%s", e.Op, e.Path, e.Cause, suffix)
	case e.Path != "" && e.Cause != nil:
		return fmt.Sprintf("gitdir: storage failure (%q): %v%s", e.Path, e.Cause, suffix)
	case e.Op != "" && e.Path != "":
		return fmt.Sprintf("gitdir: storage failure (%s %q)%s", e.Op, e.Path, suffix)
	case e.Cause != nil:
		return fmt.Sprintf("gitdir: storage failure: %v%s", e.Cause, suffix)
	default:
		return string(ErrStorageFailure) + suffix
	}
}

// Is reports whether target matches [ErrStorageFailure].
func (e *StorageFailureError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrStorageFailure
}

// Unwrap returns the underlying OS or storage error, if any.
func (e *StorageFailureError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// OutcomeUnknownError carries the primary and secondary paths, operation,
// optional worktree registration ID, observed marker and backlink states,
// completed and uncertain step names, and underlying durability cause for
// [ErrOutcomeUnknown].
type OutcomeUnknownError struct {
	Path          string
	SecondaryPath string
	Op            string
	ID            string
	MarkerState   string
	BacklinkState string
	Completed     []string
	Uncertain     []string
	Cause         error
}

// Kind returns [ErrOutcomeUnknown], or "" when e is nil.
func (e *OutcomeUnknownError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrOutcomeUnknown
}

// Error formats the ambiguous post-publication outcome diagnostic.
func (e *OutcomeUnknownError) Error() string {
	if e == nil {
		return "<nil>"
	}
	switch {
	case e.Op != "" && e.Path != "" && e.Cause != nil:
		return fmt.Sprintf("gitdir: outcome unknown (%s %q): %v", e.Op, e.Path, e.Cause)
	case e.Path != "" && e.Cause != nil:
		return fmt.Sprintf("gitdir: outcome unknown (%q): %v", e.Path, e.Cause)
	case e.Op != "" && e.Path != "":
		return fmt.Sprintf("gitdir: outcome unknown (%s %q)", e.Op, e.Path)
	case e.Cause != nil:
		return fmt.Sprintf("gitdir: outcome unknown: %v", e.Cause)
	default:
		return string(ErrOutcomeUnknown)
	}
}

// Is reports whether target matches [ErrOutcomeUnknown].
func (e *OutcomeUnknownError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrOutcomeUnknown
}

// Unwrap returns the underlying synchronization error, if any.
func (e *OutcomeUnknownError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// InvalidWorktreeInputError carries the rejected identifier, path, option
// field/value, and diagnostic reason for [ErrInvalidWorktreeInput].
type InvalidWorktreeInputError struct {
	ID     string
	Path   string
	Field  string
	Value  string
	Reason string
}

// Kind returns [ErrInvalidWorktreeInput], or "" when e is nil.
func (e *InvalidWorktreeInputError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidWorktreeInput
}

// Error formats the invalid worktree input diagnostic.
func (e *InvalidWorktreeInputError) Error() string {
	if e == nil {
		return "<nil>"
	}
	var subject string
	switch {
	case e.ID != "":
		subject = fmt.Sprintf("id=%q", e.ID)
	case e.Field != "" && e.Value != "":
		subject = fmt.Sprintf("%s=%q", e.Field, e.Value)
	case e.Field != "":
		subject = e.Field
	case e.Value != "":
		subject = fmt.Sprintf("%q", e.Value)
	}
	switch {
	case e.Path != "" && subject != "" && e.Reason != "":
		return fmt.Sprintf("gitdir: invalid worktree input at %q (%s): %s", e.Path, subject, e.Reason)
	case e.Path != "" && e.Reason != "":
		return fmt.Sprintf("gitdir: invalid worktree input at %q: %s", e.Path, e.Reason)
	case subject != "" && e.Reason != "":
		return fmt.Sprintf("gitdir: invalid worktree input (%s): %s", subject, e.Reason)
	case e.Reason != "":
		return fmt.Sprintf("gitdir: invalid worktree input: %s", e.Reason)
	default:
		return string(ErrInvalidWorktreeInput)
	}
}

// Is reports whether target matches [ErrInvalidWorktreeInput].
func (e *InvalidWorktreeInputError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidWorktreeInput
}

// WorktreeLocationMismatchError carries the storage path, expected registration
// directory and ID, and observed `.git` state for
// [ErrWorktreeLocationMismatch].
type WorktreeLocationMismatchError struct {
	StoragePath    string
	ExpectedRegDir string
	ExpectedID     string
	ObservedDotGit string
	Reason         string
}

// Kind returns [ErrWorktreeLocationMismatch], or "" when e is nil.
func (e *WorktreeLocationMismatchError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrWorktreeLocationMismatch
}

// Error formats the worktree location mismatch diagnostic.
func (e *WorktreeLocationMismatchError) Error() string {
	if e == nil {
		return "<nil>"
	}
	switch {
	case e.StoragePath != "" && e.ExpectedRegDir != "" && e.Reason != "":
		return fmt.Sprintf("gitdir: worktree location mismatch at %q (expected %q, observed %q): %s", e.StoragePath, e.ExpectedRegDir, e.ObservedDotGit, e.Reason)
	case e.StoragePath != "" && e.Reason != "":
		return fmt.Sprintf("gitdir: worktree location mismatch at %q: %s", e.StoragePath, e.Reason)
	case e.Reason != "":
		return fmt.Sprintf("gitdir: worktree location mismatch: %s", e.Reason)
	default:
		return string(ErrWorktreeLocationMismatch)
	}
}

// Is reports whether target matches [ErrWorktreeLocationMismatch].
func (e *WorktreeLocationMismatchError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrWorktreeLocationMismatch
}

// WorktreeHasSubmodulesError carries the registration ID, registration
// directory, and submodule repository paths for [ErrWorktreeHasSubmodules].
type WorktreeHasSubmodulesError struct {
	ID             string
	RegDir         string
	SubmodulePaths []string
	Reason         string
}

// Kind returns [ErrWorktreeHasSubmodules], or "" when e is nil.
func (e *WorktreeHasSubmodulesError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrWorktreeHasSubmodules
}

// Error formats the submodule-presence refusal diagnostic.
func (e *WorktreeHasSubmodulesError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if len(e.SubmodulePaths) > 0 {
		return fmt.Sprintf("gitdir: worktree %q (%q) has submodules: %v", e.ID, e.RegDir, e.SubmodulePaths)
	}
	if e.Reason != "" {
		return fmt.Sprintf("gitdir: worktree %q has submodules: %s", e.ID, e.Reason)
	}
	return string(ErrWorktreeHasSubmodules)
}

// Is reports whether target matches [ErrWorktreeHasSubmodules].
func (e *WorktreeHasSubmodulesError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrWorktreeHasSubmodules
}
