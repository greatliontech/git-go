// Package submodule implements tracked .gitmodules declaration parsing and
// lossless editing, declaration and workspace-path safety checks, relative
// submodule URL resolution, and module-directory path validation, collision,
// default encoding, and absorbed-link formatting rules.
package submodule

import (
	"fmt"
	"strings"
)

// ErrorKind classifies failures reported by submodule rule operations.
type ErrorKind string

// Error returns the error message for k.
func (k ErrorKind) Error() string { return string(k) }

// String returns the error message for k.
func (k ErrorKind) String() string { return string(k) }

const (
	// ErrUnsafeDeclaration indicates that a submodule declaration or workspace path
	// violates submodule safety invariants.
	ErrUnsafeDeclaration ErrorKind = "rules/submodule: unsafe declaration"

	// ErrOverlap indicates that a candidate submodule repository path lies within
	// or contains another submodule repository or collides with another submodule's
	// configured gitdir mapping.
	ErrOverlap ErrorKind = "rules/submodule: submodule overlap"

	// ErrUndeclared indicates that an operation required a submodule declaration
	// that was absent from .gitmodules.
	ErrUndeclared ErrorKind = "rules/submodule: undeclared submodule"

	// ErrUsesGitDirectory indicates that depopulating a submodule was refused
	// because its repository or a populated descendant's repository remains
	// unabsorbed inside the worktree.
	ErrUsesGitDirectory ErrorKind = "rules/submodule: submodule uses a git directory"

	// ErrLifecycleRefused indicates that a submodule operation failed an input or
	// lifecycle precondition.
	ErrLifecycleRefused ErrorKind = "rules/submodule: submodule lifecycle refused"

	// ErrProgramFailed indicates that a permitted custom update command failed to
	// start or exited non-zero.
	ErrProgramFailed ErrorKind = "rules/submodule: submodule program failed"
)

// UnsafeCause identifies the specific safety rule violated by a submodule
// declaration or workspace path.
type UnsafeCause uint8

const (
	// UnsafeEmptyName indicates an empty submodule name.
	UnsafeEmptyName UnsafeCause = iota + 1
	// UnsafeDotDotName indicates a ".." path component in a submodule name
	// using either '/' or '\' as component separators.
	UnsafeDotDotName
	// UnsafeOptionPath indicates a submodule path starting with '-'.
	UnsafeOptionPath
	// UnsafeOptionURL indicates a submodule URL starting with '-'.
	UnsafeOptionURL
	// UnsafeURLNewline indicates a decoded newline byte in a submodule URL.
	UnsafeURLNewline
	// UnsafeURLDotDotTarget indicates leading "../" or "..\" URL segments
	// terminating immediately at ':' or '/'.
	UnsafeURLDotDotTarget
	// UnsafeUnnormalizableURL indicates a curl-transport URL that fails URL
	// normalization.
	UnsafeUnnormalizableURL
	// UnsafeCommandUpdate indicates a "!command" update strategy inside a
	// tracked .gitmodules declaration.
	UnsafeCommandUpdate
	// UnsafeSymlinkPath indicates a symbolic link at or along a submodule's
	// workspace path.
	UnsafeSymlinkPath
)

// Valid reports whether c is a defined non-zero [UnsafeCause].
func (c UnsafeCause) Valid() bool {
	return c >= UnsafeEmptyName && c <= UnsafeSymlinkPath
}

// String returns the canonical hyphenated name of c, or "unset" for zero.
func (c UnsafeCause) String() string {
	switch c {
	case 0:
		return "unset"
	case UnsafeEmptyName:
		return "empty-name"
	case UnsafeDotDotName:
		return "dotdot-name"
	case UnsafeOptionPath:
		return "option-path"
	case UnsafeOptionURL:
		return "option-url"
	case UnsafeURLNewline:
		return "url-newline"
	case UnsafeURLDotDotTarget:
		return "url-dotdot-target"
	case UnsafeUnnormalizableURL:
		return "unnormalizable-url"
	case UnsafeCommandUpdate:
		return "command-update"
	case UnsafeSymlinkPath:
		return "symlink-path"
	default:
		return fmt.Sprintf("unsafe-cause(%d)", uint8(c))
	}
}

// UnsafeDeclarationError reports a submodule declaration or workspace path
// rejected by submodule safety validation.
type UnsafeDeclarationError struct {
	Submodule string
	Path      string
	URL       string
	Cause     UnsafeCause
	Detail    string
	Err       error
}

// Kind returns [ErrUnsafeDeclaration], or "" when e is nil.
func (e *UnsafeDeclarationError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrUnsafeDeclaration
}

// Error formats the unsafe submodule declaration error message.
func (e *UnsafeDeclarationError) Error() string {
	if e == nil {
		return ErrUnsafeDeclaration.Error()
	}
	var parts []string
	if e.Submodule != "" {
		parts = append(parts, fmt.Sprintf("submodule=%q", e.Submodule))
	}
	if e.Path != "" {
		parts = append(parts, fmt.Sprintf("path=%q", e.Path))
	}
	if e.URL != "" {
		parts = append(parts, fmt.Sprintf("url=%q", e.URL))
	}
	if e.Cause.Valid() {
		parts = append(parts, fmt.Sprintf("cause=%s", e.Cause))
	}
	if e.Detail != "" {
		parts = append(parts, e.Detail)
	}
	if e.Err != nil {
		parts = append(parts, e.Err.Error())
	}
	if len(parts) == 0 {
		return ErrUnsafeDeclaration.Error()
	}
	return fmt.Sprintf("%s (%s)", ErrUnsafeDeclaration, strings.Join(parts, "; "))
}

// Is matches [ErrUnsafeDeclaration].
func (e *UnsafeDeclarationError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrUnsafeDeclaration
}

// Unwrap returns the underlying error, if any.
func (e *UnsafeDeclarationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// OverlapError reports a repository nesting conflict inside the parent's
// modules area or a configured gitdir mapping collision with another submodule.
type OverlapError struct {
	Submodule            string
	Candidate            string
	ConflictingSubmodule string
	ConflictingPath      string
	Reason               string
}

// Kind returns [ErrOverlap], or "" when e is nil.
func (e *OverlapError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrOverlap
}

// Error formats the submodule path overlap error message.
func (e *OverlapError) Error() string {
	if e == nil {
		return ErrOverlap.Error()
	}
	var parts []string
	if e.Submodule != "" {
		parts = append(parts, fmt.Sprintf("submodule=%q", e.Submodule))
	}
	if e.Candidate != "" {
		parts = append(parts, fmt.Sprintf("candidate=%q", e.Candidate))
	}
	if e.ConflictingSubmodule != "" {
		parts = append(parts, fmt.Sprintf("conflictingSubmodule=%q", e.ConflictingSubmodule))
	}
	if e.ConflictingPath != "" {
		parts = append(parts, fmt.Sprintf("conflictingPath=%q", e.ConflictingPath))
	}
	if e.Reason != "" {
		parts = append(parts, e.Reason)
	}
	if len(parts) == 0 {
		return ErrOverlap.Error()
	}
	return fmt.Sprintf("%s (%s)", ErrOverlap, strings.Join(parts, "; "))
}

// Is matches [ErrOverlap].
func (e *OverlapError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrOverlap
}

// UndeclaredError reports an operation on a submodule path or name that has no
// corresponding .gitmodules declaration.
type UndeclaredError struct {
	Path      string
	Submodule string
}

// Kind returns [ErrUndeclared], or "" when e is nil.
func (e *UndeclaredError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrUndeclared
}

// Error formats the undeclared submodule error message.
func (e *UndeclaredError) Error() string {
	if e == nil {
		return ErrUndeclared.Error()
	}
	if e.Submodule != "" && e.Path != "" {
		return fmt.Sprintf("%s (submodule=%q; path=%q)", ErrUndeclared, e.Submodule, e.Path)
	}
	if e.Submodule != "" {
		return fmt.Sprintf("%s (submodule=%q)", ErrUndeclared, e.Submodule)
	}
	if e.Path != "" {
		return fmt.Sprintf("%s (path=%q)", ErrUndeclared, e.Path)
	}
	return ErrUndeclared.Error()
}

// Is matches [ErrUndeclared].
func (e *UndeclaredError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrUndeclared
}

// UsesGitDirectoryError reports that depopulating a submodule worktree was
// refused because an unabsorbed .git directory remains inside it.
type UsesGitDirectoryError struct {
	Submodule string
	Path      string
	GitDir    string
}

// Kind returns [ErrUsesGitDirectory], or "" when e is nil.
func (e *UsesGitDirectoryError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrUsesGitDirectory
}

// Error formats the unabsorbed git-directory error message.
func (e *UsesGitDirectoryError) Error() string {
	if e == nil {
		return ErrUsesGitDirectory.Error()
	}
	var parts []string
	if e.Submodule != "" {
		parts = append(parts, fmt.Sprintf("submodule=%q", e.Submodule))
	}
	if e.Path != "" {
		parts = append(parts, fmt.Sprintf("path=%q", e.Path))
	}
	if e.GitDir != "" {
		parts = append(parts, fmt.Sprintf("gitdir=%q", e.GitDir))
	}
	if len(parts) == 0 {
		return ErrUsesGitDirectory.Error()
	}
	return fmt.Sprintf("%s (%s)", ErrUsesGitDirectory, strings.Join(parts, "; "))
}

// Is matches [ErrUsesGitDirectory].
func (e *UsesGitDirectoryError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrUsesGitDirectory
}

// LifecycleRefusedError reports an input or lifecycle precondition refusal on a
// submodule operation.
type LifecycleRefusedError struct {
	Submodule      string
	Check          string
	Key            string
	Value          string
	Path           string
	RepositoryPath string
	Detail         string
	Err            error
}

// Kind returns [ErrLifecycleRefused], or "" when e is nil.
func (e *LifecycleRefusedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrLifecycleRefused
}

// Error formats the submodule lifecycle refusal error message.
func (e *LifecycleRefusedError) Error() string {
	if e == nil {
		return ErrLifecycleRefused.Error()
	}
	var parts []string
	if e.Submodule != "" {
		parts = append(parts, fmt.Sprintf("submodule=%q", e.Submodule))
	}
	if e.Check != "" {
		parts = append(parts, fmt.Sprintf("check=%q", e.Check))
	}
	if e.Key != "" {
		parts = append(parts, fmt.Sprintf("key=%q", e.Key))
	}
	if e.Value != "" {
		parts = append(parts, fmt.Sprintf("value=%q", e.Value))
	}
	if e.Path != "" {
		parts = append(parts, fmt.Sprintf("path=%q", e.Path))
	}
	if e.RepositoryPath != "" {
		parts = append(parts, fmt.Sprintf("repository=%q", e.RepositoryPath))
	}
	if e.Detail != "" {
		parts = append(parts, e.Detail)
	}
	if e.Err != nil {
		parts = append(parts, e.Err.Error())
	}
	if len(parts) == 0 {
		return ErrLifecycleRefused.Error()
	}
	return fmt.Sprintf("%s (%s)", ErrLifecycleRefused, strings.Join(parts, "; "))
}

// Is matches [ErrLifecycleRefused].
func (e *LifecycleRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrLifecycleRefused
}

// Unwrap returns the underlying error, if any.
func (e *LifecycleRefusedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// ProgramFailedError reports that a permitted custom update command failed to
// start or terminated with a non-zero exit status.
type ProgramFailedError struct {
	Submodule string
	Program   string
	ExitCode  int
	Started   bool
	Err       error
}

// Kind returns [ErrProgramFailed], or "" when e is nil.
func (e *ProgramFailedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrProgramFailed
}

// Error formats the submodule custom update program failure error message.
func (e *ProgramFailedError) Error() string {
	if e == nil {
		return ErrProgramFailed.Error()
	}
	if e.Started {
		if e.Err != nil {
			return fmt.Sprintf("%s (submodule=%q; program=%q; exit=%d: %v)",
				ErrProgramFailed, e.Submodule, e.Program, e.ExitCode, e.Err)
		}
		return fmt.Sprintf("%s (submodule=%q; program=%q; exit=%d)",
			ErrProgramFailed, e.Submodule, e.Program, e.ExitCode)
	}
	if e.Err != nil {
		return fmt.Sprintf("%s (submodule=%q; program=%q: %v)",
			ErrProgramFailed, e.Submodule, e.Program, e.Err)
	}
	return fmt.Sprintf("%s (submodule=%q; program=%q)",
		ErrProgramFailed, e.Submodule, e.Program)
}

// Is matches [ErrProgramFailed].
func (e *ProgramFailedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrProgramFailed
}

// Unwrap returns the underlying error, if any.
func (e *ProgramFailedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}
