// Package blame attributes selected lines of a starting blob or synthetic
// uncommitted buffer across commit history using pluggable line-difference,
// regular-expression, function-heading, and text-conversion capabilities.
//
// Attribution operates directly over an [object.Reader] view without requiring
// a live worktree, index, or ambient host configuration. Callers may consume
// attributed line ranges incrementally in resolution order via [Open] and
// [*Stream.Next] or collect final-line-sorted, coalesced ranges via [Blame].
// Options configure 1-based, regex, relative-offset, and function-heading line
// selectors, whitespace-ignoring comparison, whole-file rename following,
// intra-file move and cross-file copy detection, first-parent traversal,
// committer-timestamp cutoffs, pluggable ignored-revision line matching,
// ordered parent overrides, and forward reverse-blame attribution.
package blame

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
)

const (
	panicNilContext   = "blame: nil context.Context is misuse"
	panicNilStream    = "blame: nil *Stream is misuse"
	panicClosedStream = "blame: Stream used after Close"
)

func assertContext(ctx context.Context) {
	if ctx == nil {
		panic(panicNilContext)
	}
}

// ErrorKind classifies domain errors originating in the blame package.
type ErrorKind string

// Error returns the human-readable description of k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrInvalidOptions matches [*InvalidOptionsError].
	ErrInvalidOptions ErrorKind = "blame: invalid options"
	// ErrPathUnavailable matches [*PathUnavailableError].
	ErrPathUnavailable ErrorKind = "blame: path unavailable"
)

// InvalidOptionsError reports an invalid option value, malformed or unresolved
// line selector, incompatible request combination, invalid parent-override or
// ignored-revision input, or nil/uninitialized argument supplied to blame.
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
	switch {
	case e.Option != "" && e.Value != "" && e.Reason != "":
		return fmt.Sprintf("blame: invalid option %s (%q): %s", e.Option, e.Value, e.Reason)
	case e.Option != "" && e.Value != "" && e.Cause != nil:
		return fmt.Sprintf("blame: invalid option %s (%q): %v", e.Option, e.Value, e.Cause)
	case e.Option != "" && e.Value != "":
		return fmt.Sprintf("blame: invalid option %s (%q)", e.Option, e.Value)
	case e.Option != "" && e.Reason != "":
		return fmt.Sprintf("blame: invalid option %s: %s", e.Option, e.Reason)
	case e.Option != "" && e.Cause != nil:
		return fmt.Sprintf("blame: invalid option %s: %v", e.Option, e.Cause)
	case e.Option != "":
		return fmt.Sprintf("blame: invalid option %s", e.Option)
	case e.Reason != "":
		return fmt.Sprintf("blame: invalid options: %s", e.Reason)
	case e.Cause != nil:
		return fmt.Sprintf("blame: invalid options: %v", e.Cause)
	default:
		return string(ErrInvalidOptions)
	}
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

// ObservedPathKind classifies why a starting tree path could not be blamed as a
// blob-bearing regular file or symbolic link.
type ObservedPathKind string

const (
	// ObservedAbsent indicates that the path does not exist in the starting tree.
	ObservedAbsent ObservedPathKind = "absent"
	// ObservedDirectory indicates that the path resolves to a directory tree.
	ObservedDirectory ObservedPathKind = "directory"
	// ObservedSubmodule indicates that the path resolves to (or traverses) a
	// gitlink submodule entry.
	ObservedSubmodule ObservedPathKind = "submodule"
	// ObservedUnexpectedObject indicates that a non-directory, non-submodule
	// entry resolved to a non-blob object.
	ObservedUnexpectedObject ObservedPathKind = "unexpected-object"
)

// Valid reports whether k is a recognized [ObservedPathKind].
func (k ObservedPathKind) Valid() bool {
	switch k {
	case ObservedAbsent, ObservedDirectory, ObservedSubmodule, ObservedUnexpectedObject:
		return true
	default:
		return false
	}
}

// String returns the string representation of k.
func (k ObservedPathKind) String() string {
	if k == "" {
		return "unknown"
	}
	return string(k)
}

// PathUnavailableError reports that the starting tree path is missing, a
// directory, a submodule gitlink, or not a blob-bearing entry.
type PathUnavailableError struct {
	CommitID object.ID
	Path     string
	Observed ObservedPathKind
	Mode     object.Mode
	Cause    error
}

// Error returns the formatted error message.
func (e *PathUnavailableError) Error() string {
	if e == nil {
		return string(ErrPathUnavailable)
	}
	obs := e.Observed.String()
	switch {
	case e.Path != "" && e.CommitID.IsSet():
		return fmt.Sprintf("blame: path %q unavailable in %s (%s)", e.Path, e.CommitID, obs)
	case e.Path != "":
		return fmt.Sprintf("blame: path %q unavailable (%s)", e.Path, obs)
	default:
		return string(ErrPathUnavailable)
	}
}

// Is reports whether target matches [ErrPathUnavailable].
func (e *PathUnavailableError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrPathUnavailable
}

// Unwrap returns e.Cause.
func (e *PathUnavailableError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}
