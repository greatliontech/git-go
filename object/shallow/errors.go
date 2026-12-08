package shallow

import (
	"fmt"

	"github.com/greatliontech/git-go/object"
)

// ErrorKind classifies domain errors originating in package shallow.
type ErrorKind string

// Error returns the sentinel error string.
func (k ErrorKind) Error() string { return string(k) }

// Sentinels for shallow-boundary conflicts, invalid changes, and lock contention.
const (
	ErrConflict      ErrorKind = "shallow: boundary conflict"
	ErrInvalidChange ErrorKind = "shallow: invalid boundary change"
	ErrLocked        ErrorKind = "shallow: lock held"
)

type (
	// ConflictError reports an optimistic concurrency mismatch on the shallow boundary set.
	ConflictError struct {
		Expected, Actual []object.ID
		Path, Reason     string
	}
	// InvalidChangeError reports an inadmissible commit or boundary ID in a shallow update.
	InvalidChangeError struct {
		ID, CommitID object.ID
		ActualKind   object.Kind
		Reason       string
	}
	// LockedError reports that the shallow boundary file is currently locked.
	LockedError struct{ Lock string }
)

// Error formats the shallow boundary conflict error message.
func (e *ConflictError) Error() string {
	if e == nil {
		return ErrConflict.Error()
	}
	if e.Reason != "" {
		return fmt.Sprintf("shallow conflict: %s", e.Reason)
	}
	return fmt.Sprintf("shallow conflict: expected %d entries, found %d", len(e.Expected), len(e.Actual))
}

// Is reports whether target matches [ErrConflict].
func (e *ConflictError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrConflict
}

// Error formats the invalid shallow change error message.
func (e *InvalidChangeError) Error() string {
	if e == nil {
		return ErrInvalidChange.Error()
	}
	if e.CommitID.IsSet() {
		return fmt.Sprintf("invalid shallow change for target %s on commit %s: %s", e.ID.String(), e.CommitID.String(), e.Reason)
	}
	return fmt.Sprintf("invalid shallow change for %s: %s", e.ID.String(), e.Reason)
}

// Is reports whether target matches [ErrInvalidChange].
func (e *InvalidChangeError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidChange
}

// Error formats the shallow lock contention error message.
func (e *LockedError) Error() string {
	if e == nil {
		return ErrLocked.Error()
	}
	return fmt.Sprintf("shallow lock %q already exists", e.Lock)
}

// Is reports whether target matches [ErrLocked].
func (e *LockedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrLocked
}
