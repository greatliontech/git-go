package statefiles

import "fmt"

// ErrorKind classifies native operation-state decoding and validation failures.
// Its Go type is distinct from error kinds in other packages so callers can
// match state-file failure classes precisely via [errors.Is].
type ErrorKind string

const (
	// ErrNoEntry reports that a queried relative path does not exist in a [StateTree].
	ErrNoEntry ErrorKind = "statefiles: entry does not exist"

	// ErrOutsideRoot reports that a queried or referenced relative path escapes
	// the confining root of a [StateTree].
	ErrOutsideRoot ErrorKind = "statefiles: path escapes state tree root"

	// ErrCorrupt reports a malformed state file or a detected operation missing
	// mandatory companion files.
	ErrCorrupt ErrorKind = "statefiles: corrupt operation state"

	// ErrUnknownOperation reports recognizable operation-state files whose
	// command, option, section, or feature cannot be interpreted safely.
	ErrUnknownOperation ErrorKind = "statefiles: unknown operation in progress"

	// ErrInvalidOptions reports invalid caller-supplied [ReadOptions] or a nil [StateTree].
	ErrInvalidOptions ErrorKind = "statefiles: invalid options"

	// ErrStorageFailure reports an underlying [StateTree] or [reference.Reader] I/O failure.
	ErrStorageFailure ErrorKind = "statefiles: storage failure"

	// ErrLockHeld reports that an exclusive native `.lock` file is already held
	// after exhausting the caller's wait bound.
	ErrLockHeld ErrorKind = "statefiles: lock held"
)

// Error returns the sentinel diagnostic string of k.
func (k ErrorKind) Error() string { return string(k) }

// String returns the sentinel diagnostic string of k.
func (k ErrorKind) String() string { return string(k) }

// CorruptStateError describes a malformed operation-state file or an incomplete
// operation record missing a required file or field.
type CorruptStateError struct {
	Operation Kind
	Path      string
	Field     string
	Offset    int64
	Reason    string
	Cause     error
}

// Kind returns [ErrCorrupt], or "" when e is nil.
func (e *CorruptStateError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrCorrupt
}

// Error formats the corrupt operation-state diagnostic.
func (e *CorruptStateError) Error() string {
	if e == nil {
		return string(ErrCorrupt)
	}
	prefix := "statefiles: corrupt"
	if e.Operation != "" {
		prefix = fmt.Sprintf("statefiles: corrupt %s state", e.Operation)
	}
	switch {
	case e.Path != "" && e.Field != "" && e.Reason != "":
		return fmt.Sprintf("%s at %q (field %s): %s", prefix, e.Path, e.Field, e.Reason)
	case e.Path != "" && e.Reason != "":
		return fmt.Sprintf("%s at %q: %s", prefix, e.Path, e.Reason)
	case e.Field != "" && e.Reason != "":
		return fmt.Sprintf("%s (field %s): %s", prefix, e.Field, e.Reason)
	case e.Path != "":
		return fmt.Sprintf("%s at %q", prefix, e.Path)
	case e.Reason != "":
		return fmt.Sprintf("%s: %s", prefix, e.Reason)
	default:
		return prefix
	}
}

// Is reports whether target matches [ErrCorrupt].
func (e *CorruptStateError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrCorrupt
}

// Unwrap returns Cause.
func (e *CorruptStateError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// UnknownOperationError describes recognizable operation-state files carrying an
// unsupported option, section, or command that must be preserved untouched.
type UnknownOperationError struct {
	Operation Kind
	Paths     []string
	Feature   string
	Reason    string
	Cause     error
}

// Kind returns [ErrUnknownOperation], or "" when e is nil.
func (e *UnknownOperationError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrUnknownOperation
}

// Error formats the unknown operation-state diagnostic.
func (e *UnknownOperationError) Error() string {
	if e == nil {
		return string(ErrUnknownOperation)
	}
	prefix := "statefiles: unknown operation in progress"
	if e.Operation != "" {
		prefix = fmt.Sprintf("statefiles: unknown %s operation in progress", e.Operation)
	}
	switch {
	case e.Feature != "" && e.Reason != "":
		return fmt.Sprintf("%s (%s): %s", prefix, e.Feature, e.Reason)
	case e.Feature != "":
		return fmt.Sprintf("%s (%s)", prefix, e.Feature)
	case e.Reason != "":
		return fmt.Sprintf("%s: %s", prefix, e.Reason)
	default:
		return prefix
	}
}

// Is reports whether target matches [ErrUnknownOperation].
func (e *UnknownOperationError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrUnknownOperation
}

// Unwrap returns Cause.
func (e *UnknownOperationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// InvalidOptionsError describes an invalid option passed to [ReadNative].
type InvalidOptionsError struct {
	Field  string
	Reason string
}

// Kind returns [ErrInvalidOptions], or "" when e is nil.
func (e *InvalidOptionsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidOptions
}

// Error formats the invalid options diagnostic.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return string(ErrInvalidOptions)
	}
	if e.Field != "" && e.Reason != "" {
		return fmt.Sprintf("statefiles: invalid option %s: %s", e.Field, e.Reason)
	}
	if e.Field != "" {
		return fmt.Sprintf("statefiles: invalid option %s", e.Field)
	}
	if e.Reason != "" {
		return fmt.Sprintf("statefiles: invalid options: %s", e.Reason)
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

// StorageFailureError describes an I/O failure encountered while reading native
// operation-state files or references.
type StorageFailureError struct {
	Path  string
	Op    string
	Cause error
}

// Kind returns [ErrStorageFailure], or "" when e is nil.
func (e *StorageFailureError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrStorageFailure
}

// Error formats the storage failure diagnostic.
func (e *StorageFailureError) Error() string {
	if e == nil {
		return string(ErrStorageFailure)
	}
	switch {
	case e.Op != "" && e.Path != "" && e.Cause != nil:
		return fmt.Sprintf("statefiles: %s %q: %v", e.Op, e.Path, e.Cause)
	case e.Path != "" && e.Cause != nil:
		return fmt.Sprintf("statefiles: %q: %v", e.Path, e.Cause)
	case e.Op != "" && e.Path != "":
		return fmt.Sprintf("statefiles: %s %q", e.Op, e.Path)
	case e.Cause != nil:
		return fmt.Sprintf("statefiles: storage failure: %v", e.Cause)
	default:
		return string(ErrStorageFailure)
	}
}

// Is reports whether target matches [ErrStorageFailure].
func (e *StorageFailureError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrStorageFailure
}

// Unwrap returns Cause.
func (e *StorageFailureError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// OutsideRootError describes a path-confinement rejection encountered while
// reading native operation-state files through a [StateTree].
type OutsideRootError struct {
	Path  string
	Op    string
	Cause error
}

// Kind returns [ErrOutsideRoot], or "" when e is nil.
func (e *OutsideRootError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrOutsideRoot
}

// Error formats the path-outside-root diagnostic.
func (e *OutsideRootError) Error() string {
	if e == nil {
		return string(ErrOutsideRoot)
	}
	switch {
	case e.Op != "" && e.Path != "" && e.Cause != nil:
		return fmt.Sprintf("statefiles: %s %q: %v", e.Op, e.Path, e.Cause)
	case e.Path != "" && e.Cause != nil:
		return fmt.Sprintf("statefiles: %q: %v", e.Path, e.Cause)
	case e.Op != "" && e.Path != "":
		return fmt.Sprintf("statefiles: %s %q: %s", e.Op, e.Path, ErrOutsideRoot)
	case e.Path != "":
		return fmt.Sprintf("statefiles: %q: %s", e.Path, ErrOutsideRoot)
	default:
		return string(ErrOutsideRoot)
	}
}

// Is reports whether target matches [ErrOutsideRoot].
func (e *OutsideRootError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrOutsideRoot
}

// Unwrap returns Cause.
func (e *OutsideRootError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// LockHeldError reports that acquiring an exclusive native `.lock` file timed
// out because the lock remained occupied.
type LockHeldError struct {
	Path  string
	Cause error
}

// Kind returns [ErrLockHeld], or "" when e is nil.
func (e *LockHeldError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrLockHeld
}

// Error formats the lock-held diagnostic.
func (e *LockHeldError) Error() string {
	if e == nil {
		return string(ErrLockHeld)
	}
	if e.Path != "" && e.Cause != nil {
		return fmt.Sprintf("statefiles: lock held at %q: %v", e.Path, e.Cause)
	}
	if e.Path != "" {
		return fmt.Sprintf("statefiles: lock held at %q", e.Path)
	}
	if e.Cause != nil {
		return fmt.Sprintf("statefiles: lock held: %v", e.Cause)
	}
	return string(ErrLockHeld)
}

// Is reports whether target matches [ErrLockHeld].
func (e *LockHeldError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrLockHeld
}

// Unwrap returns Cause.
func (e *LockHeldError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}
