// Package bisect provides pure commit-graph bisection candidate selection,
// reachable candidate weight computation, deterministic skip-away arithmetic,
// replayable log record formatting, and virtual predicate-driven bisection
// loops over narrow [object.Reader] capabilities.
//
// Operations in this package are stateless and side-effect-free with respect to
// repositories, reference stores, worktrees, and caller-supplied [State]
// values, honoring replacement overlays, shallow boundaries, promisor absence
// cuts, first-parent restrictions, and [diff.Selector] path simplification.
package bisect

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
)

const panicNilContext = "bisect: nil context.Context is misuse"

func assertContext(ctx context.Context) {
	if ctx == nil {
		panic(panicNilContext)
	}
}

// ErrorKind classifies domain errors originating in the bisect package.
type ErrorKind string

// Error returns the human-readable description of k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrInvalidOptions matches [*InvalidOptionsError].
	ErrInvalidOptions ErrorKind = "bisect: invalid options"
	// ErrInvalidState matches [*InvalidStateError].
	ErrInvalidState ErrorKind = "bisect: invalid state"
	// ErrTestFailed matches [*TestFailedError].
	ErrTestFailed ErrorKind = "bisect: test failed"
)

// InvalidOptionsError reports an invalid bisection option, nil required
// capability, or malformed classification batch.
type InvalidOptionsError struct {
	Option string
	Value  string
	Reason string
	Cause  error
}

// Error returns the formatted error message.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return string(ErrInvalidOptions)
	}
	if e.Option != "" && e.Reason != "" {
		return fmt.Sprintf("bisect: invalid option %s: %s", e.Option, e.Reason)
	}
	if e.Option != "" && e.Cause != nil {
		return fmt.Sprintf("bisect: invalid option %s: %v", e.Option, e.Cause)
	}
	if e.Option != "" {
		return fmt.Sprintf("bisect: invalid option %s", e.Option)
	}
	if e.Reason != "" {
		return fmt.Sprintf("bisect: invalid options: %s", e.Reason)
	}
	if e.Cause != nil {
		return fmt.Sprintf("bisect: invalid options: %v", e.Cause)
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

// Unwrap returns e.Cause.
func (e *InvalidOptionsError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// InvalidStateError reports a structurally invalid [State] field such as a
// malformed, null, or format-mismatched object ID or invalid term pair.
type InvalidStateError struct {
	Field  string
	Reason string
	Cause  error
}

// Error returns the formatted error message.
func (e *InvalidStateError) Error() string {
	if e == nil {
		return string(ErrInvalidState)
	}
	if e.Field != "" && e.Reason != "" {
		return fmt.Sprintf("bisect: invalid state field %s: %s", e.Field, e.Reason)
	}
	if e.Field != "" && e.Cause != nil {
		return fmt.Sprintf("bisect: invalid state field %s: %v", e.Field, e.Cause)
	}
	if e.Field != "" {
		return fmt.Sprintf("bisect: invalid state field %s", e.Field)
	}
	if e.Reason != "" {
		return fmt.Sprintf("bisect: invalid state: %s", e.Reason)
	}
	if e.Cause != nil {
		return fmt.Sprintf("bisect: invalid state: %v", e.Cause)
	}
	return string(ErrInvalidState)
}

// Is reports whether target matches [ErrInvalidState].
func (e *InvalidStateError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidState
}

// Unwrap returns e.Cause.
func (e *InvalidStateError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// TestFailedError reports that a caller-supplied [TestPredicate] returned an
// operational error or an unrecognized [Verdict] while testing a candidate
// commit.
type TestFailedError struct {
	Candidate object.ID
	Verdict   Verdict
	Reason    string
	Cause     error
}

// Error returns the formatted error message.
func (e *TestFailedError) Error() string {
	if e == nil {
		return string(ErrTestFailed)
	}
	switch {
	case e.Candidate.IsSet() && e.Reason != "" && e.Cause != nil:
		return fmt.Sprintf("bisect: test failed at %s (%s): %v", e.Candidate, e.Reason, e.Cause)
	case e.Candidate.IsSet() && e.Cause != nil:
		return fmt.Sprintf("bisect: test failed at %s: %v", e.Candidate, e.Cause)
	case e.Candidate.IsSet() && e.Reason != "":
		return fmt.Sprintf("bisect: test failed at %s: %s", e.Candidate, e.Reason)
	case e.Candidate.IsSet():
		return fmt.Sprintf("bisect: test failed at %s", e.Candidate)
	case e.Cause != nil:
		return fmt.Sprintf("bisect: test failed: %v", e.Cause)
	case e.Reason != "":
		return fmt.Sprintf("bisect: test failed: %s", e.Reason)
	default:
		return string(ErrTestFailed)
	}
}

// Is reports whether target matches [ErrTestFailed].
func (e *TestFailedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrTestFailed
}

// Unwrap returns e.Cause.
func (e *TestFailedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}
