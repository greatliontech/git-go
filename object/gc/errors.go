package gc

import "fmt"

// ErrorKind classifies domain errors originating in package gc.
type ErrorKind string

// Error returns the sentinel error string.
func (k ErrorKind) Error() string { return string(k) }

// Sentinel errors returned by garbage-collection and store maintenance operations.
const (
	ErrInvalidOptions ErrorKind = "gc: invalid options"
	ErrRemovalRefused ErrorKind = "gc: removal refused"
)

// InvalidOptionsError reports an invalid option supplied to a maintenance or GC operation.
type InvalidOptionsError struct {
	Option string
	Reason string
}

// Error formats the invalid option error.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return ErrInvalidOptions.Error()
	}
	return fmt.Sprintf("gc: invalid %s: %s", e.Option, e.Reason)
}

// Is reports whether target matches [ErrInvalidOptions].
func (e *InvalidOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidOptions
}

// RemovalRefusedError reports why garbage collection refused to remove objects.
type RemovalRefusedError struct {
	Subject string
	Reason  string
}

// Error formats the removal refusal error.
func (e *RemovalRefusedError) Error() string {
	if e == nil {
		return ErrRemovalRefused.Error()
	}
	if e.Reason != "" {
		return fmt.Sprintf("removal refused for %q: %s", e.Subject, e.Reason)
	}
	return fmt.Sprintf("removal refused for %q", e.Subject)
}

// Is reports whether target matches [ErrRemovalRefused].
func (e *RemovalRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrRemovalRefused
}
