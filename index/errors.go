package index

import (
	"context"
	"errors"
	"fmt"

	"github.com/greatliontech/git-go/object"
)

// ErrorKind classifies errors returned by the index package and its store bricks.
type ErrorKind string

const (
	// ErrUnmerged indicates that an operation requires a settled index or
	// settled path, but stages 1..3 are present.
	ErrUnmerged ErrorKind = "index: unmerged entries present"
	// ErrReplaced indicates that the underlying index was concurrently
	// replaced or modified since the caller's read snapshot.
	ErrReplaced ErrorKind = "index: concurrently replaced"
	// ErrInvalidEntry indicates that an index entry or mutation violates
	// structural path, mode, stage, flag, or directory/file exclusivity rules.
	ErrInvalidEntry ErrorKind = "index: invalid entry"
	// ErrLockHeld indicates that exclusive lock acquisition on the index failed
	// because another writer holds the lock.
	ErrLockHeld ErrorKind = "index: lock held"
	// ErrCorrupt indicates that serialized index or extension bytes violate wire
	// framing, ordering, digest, or checksum rules.
	ErrCorrupt ErrorKind = "index: corrupt data"
	// ErrStorageFailure indicates an I/O or lockfile storage failure before
	// publication completed.
	ErrStorageFailure ErrorKind = "index: storage failure"
	// ErrOutcomeUnknown indicates that a failure occurred after the atomic
	// rename of the index lockfile may have taken effect.
	ErrOutcomeUnknown ErrorKind = "index: publication outcome unknown"
	// ErrUnknownExtension indicates that an index file contains an unrecognized
	// required extension signature whose first byte is not in 'A'..'Z'.
	ErrUnknownExtension ErrorKind = "index: unknown required extension"
	// ErrInvalidOption indicates that a caller-supplied option struct violates
	// option constraints.
	ErrInvalidOption ErrorKind = "index: invalid option"
)

// Error implements error for ErrorKind sentinels.
func (k ErrorKind) Error() string { return string(k) }

// UnmergedError reports that an operation cannot proceed because unmerged
// conflict stages (1..3) exist at Path (or in the index).
type UnmergedError struct {
	Path   string
	Reason string
}

// Error returns a formatted diagnostic describing the unmerged index state.
func (e *UnmergedError) Error() string {
	if e == nil {
		return ErrUnmerged.Error()
	}
	if e.Path != "" && e.Reason != "" {
		return fmt.Sprintf("index: unmerged path %q: %s", e.Path, e.Reason)
	}
	if e.Path != "" {
		return fmt.Sprintf("index: unmerged path %q", e.Path)
	}
	if e.Reason != "" {
		return fmt.Sprintf("index: unmerged: %s", e.Reason)
	}
	return ErrUnmerged.Error()
}

// Kind returns [ErrUnmerged] when e is non-nil.
func (e *UnmergedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrUnmerged
}

// Is reports whether target matches [ErrUnmerged].
func (e *UnmergedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrUnmerged
}

// ReplacedError reports that an optimistic replacement or concurrent read
// detected a changed index file.
type ReplacedError struct {
	Path   string
	Reason string
}

// Error returns a formatted diagnostic describing the concurrent index replacement.
func (e *ReplacedError) Error() string {
	if e == nil {
		return ErrReplaced.Error()
	}
	if e.Path != "" && e.Reason != "" {
		return fmt.Sprintf("index: %q replaced: %s", e.Path, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("index: replaced: %s", e.Reason)
	}
	return ErrReplaced.Error()
}

// Kind returns [ErrReplaced] when e is non-nil.
func (e *ReplacedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrReplaced
}

// Is reports whether target matches [ErrReplaced].
func (e *ReplacedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrReplaced
}

// InvalidEntryError reports a structural or policy violation on an index entry
// or mutation request.
type InvalidEntryError struct {
	Path   string
	Stage  Stage
	Reason string
	Err    error
}

// Error returns a formatted diagnostic describing the invalid entry or mutation.
func (e *InvalidEntryError) Error() string {
	if e == nil {
		return ErrInvalidEntry.Error()
	}
	if e.Path != "" && e.Reason != "" {
		return fmt.Sprintf("index: invalid entry %q (stage %d): %s", e.Path, e.Stage, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("index: invalid entry: %s", e.Reason)
	}
	if e.Err != nil {
		return fmt.Sprintf("index: invalid entry %q: %v", e.Path, e.Err)
	}
	return ErrInvalidEntry.Error()
}

// Unwrap returns the underlying validation cause, if any.
func (e *InvalidEntryError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Kind returns [ErrInvalidEntry] when e is non-nil.
func (e *InvalidEntryError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidEntry
}

// Is reports whether target matches [ErrInvalidEntry].
func (e *InvalidEntryError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidEntry
}

// LockHeldError reports that the index lock could not be acquired within the
// caller's wait bound.
type LockHeldError struct {
	Path string
	Err  error
}

// Error returns a formatted diagnostic describing the contended index lock.
func (e *LockHeldError) Error() string {
	if e == nil {
		return ErrLockHeld.Error()
	}
	if e.Path != "" && e.Err != nil {
		return fmt.Sprintf("index: lock held on %q: %v", e.Path, e.Err)
	}
	if e.Path != "" {
		return fmt.Sprintf("index: lock held on %q", e.Path)
	}
	return ErrLockHeld.Error()
}

// Unwrap returns the underlying lock acquisition error, if any.
func (e *LockHeldError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Kind returns [ErrLockHeld] when e is non-nil.
func (e *LockHeldError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrLockHeld
}

// Is reports whether target matches [ErrLockHeld].
func (e *LockHeldError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrLockHeld
}

// CorruptError reports malformed or inconsistent serialized index or extension
// data.
type CorruptError struct {
	File   string
	Path   string
	Offset int64
	Reason string
	Err    error
}

// Error returns a formatted diagnostic describing the corrupt index data.
func (e *CorruptError) Error() string {
	if e == nil {
		return ErrCorrupt.Error()
	}
	if e.File != "" && e.Path != "" && e.Offset >= 0 {
		return fmt.Sprintf("index: corrupt %q (%s) at offset %d: %s", e.File, e.Path, e.Offset, e.Reason)
	}
	if e.File != "" && e.Offset >= 0 {
		return fmt.Sprintf("index: corrupt %q at offset %d: %s", e.File, e.Offset, e.Reason)
	}
	if e.Path != "" && e.Offset >= 0 {
		return fmt.Sprintf("index: corrupt %q at offset %d: %s", e.Path, e.Offset, e.Reason)
	}
	if e.Offset >= 0 {
		return fmt.Sprintf("index: corrupt at offset %d: %s", e.Offset, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("index: corrupt: %s", e.Reason)
	}
	return ErrCorrupt.Error()
}

// Unwrap returns the underlying parse or integrity error, if any.
func (e *CorruptError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Kind returns [ErrCorrupt] when e is non-nil.
func (e *CorruptError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrCorrupt
}

// Is reports whether target matches [ErrCorrupt].
func (e *CorruptError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrCorrupt
}

// StorageFailureError reports an I/O or lockfile failure before atomic
// publication completed.
type StorageFailureError struct {
	Path string
	Op   string
	Err  error
}

// Error returns a formatted diagnostic describing the pre-publication storage failure.
func (e *StorageFailureError) Error() string {
	if e == nil {
		return ErrStorageFailure.Error()
	}
	if e.Path != "" && e.Op != "" && e.Err != nil {
		return fmt.Sprintf("index: storage failure (%s %q): %v", e.Op, e.Path, e.Err)
	}
	if e.Op != "" && e.Err != nil {
		return fmt.Sprintf("index: storage failure (%s): %v", e.Op, e.Err)
	}
	return ErrStorageFailure.Error()
}

// Unwrap returns the underlying I/O or lockfile error, if any.
func (e *StorageFailureError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Kind returns [ErrStorageFailure] when e is non-nil.
func (e *StorageFailureError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrStorageFailure
}

// Is reports whether target matches [ErrStorageFailure].
func (e *StorageFailureError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrStorageFailure
}

// OutcomeUnknownError reports a late failure after the atomic rename of the
// index lockfile may have already taken effect.
type OutcomeUnknownError struct {
	Path            string
	Op              string
	RenameCompleted bool
	Err             error
}

// Error returns a formatted diagnostic describing the ambiguous publication outcome.
func (e *OutcomeUnknownError) Error() string {
	if e == nil {
		return ErrOutcomeUnknown.Error()
	}
	if e.Path != "" && e.Err != nil {
		return fmt.Sprintf("index: publication outcome unknown for %q (%s, rename=%v): %v", e.Path, e.Op, e.RenameCompleted, e.Err)
	}
	if e.Err != nil {
		return fmt.Sprintf("index: publication outcome unknown (%s): %v", e.Op, e.Err)
	}
	return ErrOutcomeUnknown.Error()
}

// Unwrap returns the underlying post-rename error, if any.
func (e *OutcomeUnknownError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Kind returns [ErrOutcomeUnknown] when e is non-nil.
func (e *OutcomeUnknownError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrOutcomeUnknown
}

// Is reports whether target matches [ErrOutcomeUnknown].
func (e *OutcomeUnknownError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrOutcomeUnknown
}

// UnknownExtensionError reports an unrecognized required extension signature
// whose first byte is not in 'A'..'Z'.
type UnknownExtensionError struct {
	Signature [4]byte
	Offset    int64
}

// Error returns a formatted diagnostic naming the unrecognized required extension.
func (e *UnknownExtensionError) Error() string {
	if e == nil {
		return ErrUnknownExtension.Error()
	}
	return fmt.Sprintf("index: unknown required extension %q at offset %d", string(e.Signature[:]), e.Offset)
}

// Kind returns [ErrUnknownExtension] when e is non-nil.
func (e *UnknownExtensionError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrUnknownExtension
}

// Is reports whether target matches [ErrUnknownExtension].
func (e *UnknownExtensionError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrUnknownExtension
}

// InvalidOptionError reports an invalid option configuration.
type InvalidOptionError struct {
	Field  string
	Reason string
	Err    error
}

// Error returns a formatted diagnostic describing the invalid option field.
func (e *InvalidOptionError) Error() string {
	if e == nil {
		return ErrInvalidOption.Error()
	}
	if e.Field != "" && e.Reason != "" {
		return fmt.Sprintf("index: invalid option %s: %s", e.Field, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("index: invalid option: %s", e.Reason)
	}
	return ErrInvalidOption.Error()
}

// Unwrap returns the underlying option error, if any.
func (e *InvalidOptionError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Kind returns [ErrInvalidOption] when e is non-nil.
func (e *InvalidOptionError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidOption
}

// Is reports whether target matches [ErrInvalidOption].
func (e *InvalidOptionError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidOption
}

func isIndexDomainError(err error) bool {
	for _, k := range []ErrorKind{
		ErrUnmerged,
		ErrReplaced,
		ErrInvalidEntry,
		ErrLockHeld,
		ErrCorrupt,
		ErrStorageFailure,
		ErrOutcomeUnknown,
		ErrUnknownExtension,
		ErrInvalidOption,
	} {
		if errors.Is(err, k) {
			return true
		}
	}
	for _, ok := range []object.ErrorKind{
		object.ErrNotFound,
		object.ErrCorrupt,
		object.ErrStorageFailure,
		object.ErrUnexpectedObjectType,
		object.ErrMalformedObject,
		object.ErrOutcomeUnknown,
		object.ErrLockHeld,
	} {
		if errors.Is(err, ok) {
			return true
		}
	}
	return false
}

// CombineRollbackError combines an operation error opErr with a lock rollback
// error rbErr while preserving single-sentinel domain error classification.
func CombineRollbackError(opErr, rbErr error, lockPath string) error {
	if rbErr == nil {
		return opErr
	}
	if opErr == nil {
		return rbErr
	}
	if errors.Is(opErr, ErrOutcomeUnknown) {
		return opErr
	}
	var sf *StorageFailureError
	if errors.As(opErr, &sf) && sf != nil {
		path := sf.Path
		if path == "" {
			path = lockPath
		}
		op := sf.Op
		if op == "" {
			op = "rollback"
		}
		return &StorageFailureError{
			Path: path,
			Op:   op,
			Err:  errors.Join(sf.Err, rbErr),
		}
	}
	if errors.Is(opErr, ErrStorageFailure) {
		return &StorageFailureError{
			Path: lockPath,
			Op:   "rollback",
			Err:  errors.Join(opErr, rbErr),
		}
	}
	if !isIndexDomainError(opErr) &&
		(errors.Is(opErr, context.Canceled) || errors.Is(opErr, context.DeadlineExceeded)) {
		return &StorageFailureError{
			Path: lockPath,
			Op:   "rollback",
			Err:  errors.Join(opErr, rbErr),
		}
	}
	return opErr
}
