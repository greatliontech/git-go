// Package iobound provides OS-free idle-deadline and context-cancellable
// [io.Reader] and [io.Writer] adapters that bound blocking stream operations
// without closing caller-borrowed streams unless an explicit owned [io.Closer]
// is supplied.
package iobound

import (
	"fmt"
	"io"
	"reflect"
	"time"
)

func sameCloser(a, b io.Closer) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return reflect.ValueOf(a).Comparable() && reflect.ValueOf(b).Comparable() && a == b
}

// ErrorKind classifies errors returned by package iobound via [errors.Is].
type ErrorKind string

// Error returns the string representation of k.
func (k ErrorKind) Error() string { return string(k) }

// ErrIdleTimeout reports that a stream read or write exceeded its idle deadline.
const ErrIdleTimeout ErrorKind = "iobound: idle deadline exceeded"

// IdleTimeoutError reports that a stream read or write exceeded its configured
// idle deadline or timeout.
type IdleTimeoutError struct {
	Op   string
	Idle time.Duration
}

// Error formats the idle-timeout diagnostic.
func (e *IdleTimeoutError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Op != "" && e.Idle > 0 {
		return fmt.Sprintf("iobound: %s exceeded idle timeout (%s)", e.Op, e.Idle)
	}
	if e.Op != "" {
		return fmt.Sprintf("iobound: %s exceeded idle deadline", e.Op)
	}
	return string(ErrIdleTimeout)
}

// Kind returns [ErrIdleTimeout].
func (e *IdleTimeoutError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrIdleTimeout
}

// Is reports whether target matches [ErrIdleTimeout].
func (e *IdleTimeoutError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrIdleTimeout
}

// Timeout reports true on non-nil [*IdleTimeoutError] for [os.IsTimeout] and
// `net.Error`-style timeout checks.
func (e *IdleTimeoutError) Timeout() bool {
	return e != nil
}

// Temporary reports true on non-nil [*IdleTimeoutError].
func (e *IdleTimeoutError) Temporary() bool {
	return e != nil
}
