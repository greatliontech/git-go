// Package text implements pure byte-level three-way content merging over
// tokenized diff lines: separated region analysis and conflict refinement
// (standalone, tree, diff3, and zdiff3), region resolution and conflict-marker
// presentation seams, built-in text/binary/union drivers, named custom drivers
// with single-step inner-merge substitution, and result-size containment.
package text

import (
	"fmt"
	"strings"
)

// ErrorKind classifies failure causes in the text content-merge package.
type ErrorKind string

const (
	// ErrInvalidMergeOptions indicates an out-of-domain merge option, profile,
	// style, favor, classification, marker size, size bound, depth/inner pair,
	// duplicate driver registration, missing required built-in driver, or
	// selected configured driver lacking a command.
	ErrInvalidMergeOptions ErrorKind = "merge/text: invalid merge options"
	// ErrInvalidSeamAnswer indicates that a region policy, resolver, presenter,
	// driver selector, or custom driver returned an out-of-domain or
	// invariant-violating answer.
	ErrInvalidSeamAnswer ErrorKind = "merge/text: invalid seam answer"
	// ErrDriverResultTooLarge indicates that merged result bytes exceeded the
	// caller's finite nonnegative result-byte bound.
	ErrDriverResultTooLarge ErrorKind = "merge/text: driver result too large"
	// ErrMergeSeamFailed indicates that a region policy, resolver, presenter,
	// driver selector, or custom driver returned a non-cancellation execution
	// failure.
	ErrMergeSeamFailed ErrorKind = "merge/text: merge seam failed"
	// ErrStorageFailure indicates that temporary-file creation, reading, or
	// cleanup failed during external driver execution.
	ErrStorageFailure ErrorKind = "merge/text: storage failure"
)

// Error returns the sentinel diagnostic string of k.
func (k ErrorKind) Error() string { return string(k) }

// Valid reports whether k is a defined [ErrorKind].
func (k ErrorKind) Valid() bool {
	switch k {
	case ErrInvalidMergeOptions, ErrInvalidSeamAnswer, ErrDriverResultTooLarge, ErrMergeSeamFailed, ErrStorageFailure:
		return true
	default:
		return false
	}
}

// String returns the canonical name of k.
func (k ErrorKind) String() string {
	return string(k)
}

// SeamRole identifies which pluggable content-merge seam failed or returned an
// invalid answer.
type SeamRole string

const (
	// SeamRegionPolicy identifies a custom 3-way [RegionPolicy].
	SeamRegionPolicy SeamRole = "combination_policy"
	// SeamResolver identifies a conflict-region [Resolver].
	SeamResolver SeamRole = "resolver"
	// SeamPresenter identifies a conflict-region [Presenter].
	SeamPresenter SeamRole = "presenter"
	// SeamSelector identifies a [DriverSelector].
	SeamSelector SeamRole = "selector"
	// SeamDriver identifies a content-merge [Driver].
	SeamDriver SeamRole = "driver"
)

// Valid reports whether r is a defined [SeamRole].
func (r SeamRole) Valid() bool {
	switch r {
	case SeamRegionPolicy, SeamResolver, SeamPresenter, SeamSelector, SeamDriver:
		return true
	default:
		return false
	}
}

// String returns the canonical name of r.
func (r SeamRole) String() string {
	return string(r)
}

// InvalidMergeOptionsError reports an invalid merge option, inconsistent
// request field, or selected configured driver lacking its command.
type InvalidMergeOptionsError struct {
	Path   string
	Option string
	Value  string
	Reason string
	Cause  error
}

// Kind returns [ErrInvalidMergeOptions].
func (e *InvalidMergeOptionsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidMergeOptions
}

// Error formats the invalid merge options diagnostic.
func (e *InvalidMergeOptionsError) Error() string {
	if e == nil {
		return "<nil>"
	}
	loc := e.Option
	if e.Path != "" {
		loc = fmt.Sprintf("%s (path %q)", e.Option, e.Path)
	}
	if e.Value != "" {
		if e.Cause != nil {
			return fmt.Sprintf("merge/text: invalid option %s=%q: %s: %v", loc, e.Value, e.Reason, e.Cause)
		}
		return fmt.Sprintf("merge/text: invalid option %s=%q: %s", loc, e.Value, e.Reason)
	}
	if e.Cause != nil {
		return fmt.Sprintf("merge/text: invalid option %s: %s: %v", loc, e.Reason, e.Cause)
	}
	return fmt.Sprintf("merge/text: invalid option %s: %s", loc, e.Reason)
}

// Unwrap returns Cause if non-nil, or [ErrInvalidMergeOptions].
func (e *InvalidMergeOptionsError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrInvalidMergeOptions
}

// Is reports whether target matches [ErrInvalidMergeOptions].
func (e *InvalidMergeOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidMergeOptions
}

// InvalidSeamAnswerError reports that a pluggable seam returned an answer
// violating its domain, line-syntax, or range-containment rules.
type InvalidSeamAnswerError struct {
	Role         SeamRole
	Seam         string
	Path         string
	RegionIndex  int
	HasRegion    bool
	LineIndex    int
	HasLineIndex bool
	Answer       string
	Rule         string
	Detail       string
}

// Kind returns [ErrInvalidSeamAnswer].
func (e *InvalidSeamAnswerError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidSeamAnswer
}

// Error formats the invalid seam answer diagnostic.
func (e *InvalidSeamAnswerError) Error() string {
	if e == nil {
		return "<nil>"
	}
	label := string(e.Role)
	if e.Seam != "" {
		label = fmt.Sprintf("%s %q", e.Role, e.Seam)
	}
	switch {
	case e.HasRegion && e.HasLineIndex:
		return fmt.Sprintf("merge/text: invalid %s answer (path=%q, region=%d, line=%d, rule=%s): %s",
			label, e.Path, e.RegionIndex, e.LineIndex, e.Rule, e.Detail)
	case e.HasRegion:
		return fmt.Sprintf("merge/text: invalid %s answer (path=%q, region=%d, rule=%s): %s",
			label, e.Path, e.RegionIndex, e.Rule, e.Detail)
	default:
		return fmt.Sprintf("merge/text: invalid %s answer (path=%q, rule=%s): %s",
			label, e.Path, e.Rule, e.Detail)
	}
}

// Unwrap returns [ErrInvalidSeamAnswer].
func (e *InvalidSeamAnswerError) Unwrap() error {
	if e == nil {
		return nil
	}
	return ErrInvalidSeamAnswer
}

// Is reports whether target matches [ErrInvalidSeamAnswer].
func (e *InvalidSeamAnswerError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidSeamAnswer
}

// DriverResultTooLargeError reports that merged output bytes exceeded the
// configured finite nonnegative result-byte bound.
type DriverResultTooLargeError struct {
	Path   string
	Driver string
	Size   int64
	Bound  int64
}

// Kind returns [ErrDriverResultTooLarge].
func (e *DriverResultTooLargeError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrDriverResultTooLarge
}

// Error formats the oversized driver result diagnostic.
func (e *DriverResultTooLargeError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("merge/text: driver %q result for %q size %d exceeds bound %d",
		e.Driver, e.Path, e.Size, e.Bound)
}

// Unwrap returns [ErrDriverResultTooLarge].
func (e *DriverResultTooLargeError) Unwrap() error {
	if e == nil {
		return nil
	}
	return ErrDriverResultTooLarge
}

// Is reports whether target matches [ErrDriverResultTooLarge].
func (e *DriverResultTooLargeError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrDriverResultTooLarge
}

// MergeSeamFailedError wraps a non-cancellation execution error returned by a
// pluggable seam.
type MergeSeamFailedError struct {
	Role     SeamRole
	Seam     string
	Path     string
	Program  string
	ExitCode int
	HasExit  bool
	Cause    error
}

// Kind returns [ErrMergeSeamFailed].
func (e *MergeSeamFailedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrMergeSeamFailed
}

// Error formats the merge seam execution failure diagnostic.
func (e *MergeSeamFailedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	label := string(e.Role)
	if e.Seam != "" {
		label = fmt.Sprintf("%s %q", e.Role, e.Seam)
	}
	if e.HasExit {
		return fmt.Sprintf("merge/text: %s failed for %q (program=%q, exit=%d): %v",
			label, e.Path, e.Program, e.ExitCode, e.Cause)
	}
	return fmt.Sprintf("merge/text: %s failed for %q: %v", label, e.Path, e.Cause)
}

// Unwrap returns e.Cause if non-nil, or [ErrMergeSeamFailed].
func (e *MergeSeamFailedError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrMergeSeamFailed
}

// Is reports whether target matches [ErrMergeSeamFailed].
func (e *MergeSeamFailedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrMergeSeamFailed
}

// StorageFailureError reports a failure creating, reading, or removing
// temporary files during external merge driver execution, retaining affected
// paths and the underlying cause.
type StorageFailureError struct {
	Operation string
	Paths     []string
	Reason    string
	Cause     error
}

// Kind returns [ErrStorageFailure].
func (e *StorageFailureError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrStorageFailure
}

// Error formats the temporary-file storage failure diagnostic.
func (e *StorageFailureError) Error() string {
	if e == nil {
		return "<nil>"
	}
	paths := strings.Join(e.Paths, ", ")
	if e.Cause != nil {
		if paths != "" {
			return fmt.Sprintf("merge/text: storage failure during %s (%s): %s: %v", e.Operation, paths, e.Reason, e.Cause)
		}
		return fmt.Sprintf("merge/text: storage failure during %s: %s: %v", e.Operation, e.Reason, e.Cause)
	}
	if paths != "" {
		return fmt.Sprintf("merge/text: storage failure during %s (%s): %s", e.Operation, paths, e.Reason)
	}
	return fmt.Sprintf("merge/text: storage failure during %s: %s", e.Operation, e.Reason)
}

// Unwrap returns e.Cause if non-nil, or [ErrStorageFailure].
func (e *StorageFailureError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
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
