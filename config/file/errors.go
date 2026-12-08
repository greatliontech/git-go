package file

import "fmt"

// ErrorKind identifies the lockfile-specific failure classes of configuration
// file operations.
type ErrorKind string

// Error sentinels for errors.Is classification on configuration file edits.
const (
	ErrLockHeld       ErrorKind = "config/file: lock held"
	ErrOutcomeUnknown ErrorKind = "config/file: outcome unknown"
)

// String returns the canonical string form of k.
func (k ErrorKind) String() string { return k.Error() }

// Error returns the error message for k.
func (k ErrorKind) Error() string {
	if k == "" {
		return "config/file: unspecified error"
	}
	return string(k)
}

// LockHeldError reports that a configuration file lock could not be acquired
// within the caller's wait bound.
type LockHeldError struct {
	Path string
	Err  error
}

// Kind returns [ErrLockHeld], or "" when e is nil.
func (e *LockHeldError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrLockHeld
}

// Error formats the lock-held error message.
func (e *LockHeldError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Err != nil {
		return fmt.Sprintf("config/file: lock held on %q: %v", e.Path, e.Err)
	}
	return fmt.Sprintf("config/file: lock held on %q", e.Path)
}

// Is reports whether target matches [ErrLockHeld].
func (e *LockHeldError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrLockHeld
}

// Unwrap returns the underlying lock acquisition error, if any.
func (e *LockHeldError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// OutcomeUnknownError reports that an atomic configuration file rename may have
// taken effect, but durability could not be established.
type OutcomeUnknownError struct {
	Path            string
	RenameCompleted bool
	Err             error
}

// Kind returns [ErrOutcomeUnknown], or "" when e is nil.
func (e *OutcomeUnknownError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrOutcomeUnknown
}

// Error formats the outcome-unknown error message.
func (e *OutcomeUnknownError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("config/file: outcome unknown for %q (rename_completed=%v): %v",
		e.Path, e.RenameCompleted, e.Err)
}

// Is reports whether target matches [ErrOutcomeUnknown].
func (e *OutcomeUnknownError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrOutcomeUnknown
}

// Unwrap returns the underlying durability or commit error, if any.
func (e *OutcomeUnknownError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}
