package multi

import "fmt"

// ErrorKind classifies domain errors originating in package multi.
type ErrorKind string

// Error returns the sentinel error string.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrAlternateConflict indicates an optimistic concurrency conflict when
	// updating an alternates entry list.
	ErrAlternateConflict ErrorKind = "multi: alternate conflict"
)

// AlternateConflictError reports that an alternates entry list differed from
// the caller's expected list.
type AlternateConflictError struct {
	Path      string
	Expected  []string
	Actual    []string
	Offending string
	Reason    string
}

// Error formats the alternate concurrency conflict error message.
func (e *AlternateConflictError) Error() string {
	if e == nil {
		return ErrAlternateConflict.Error()
	}
	return fmt.Sprintf("multi: alternate conflict at %q: %s", e.Path, e.Reason)
}

// Is reports whether target matches [ErrAlternateConflict].
func (e *AlternateConflictError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrAlternateConflict
}
