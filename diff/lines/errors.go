// Package lines implements line splitting, whitespace identity classification,
// open line-diff partitioning (Myers, Minimal, Patience, and Histogram),
// boundary compaction with the indent heuristic, ignorable change suppression,
// and hunk construction with function-context and heading search.
//
// [IdentityRule] pairs Hash and Equal on a single two-method interface so
// bucketed line-equivalence classification keeps the hash function and equality
// relation coherent (Equal(a, b) implies Hash(a) == Hash(b)) on one value
// rather than accepting mismatched callbacks.
package lines

import "fmt"

// ErrorKind classifies failure causes in the lines package and serves as the
// immutable error sentinel for [errors.Is] comparisons.
type ErrorKind string

// Error returns the human-readable description of k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrInvalidLineOptions indicates invalid line comparison options,
	// negative context/threshold/limit values, or invalid pattern syntax.
	ErrInvalidLineOptions ErrorKind = "lines: invalid line options"
	// ErrInvalidAlgorithmAnswer indicates that an Algorithm returned a
	// partition violating bounds, order, equality, or coverage invariants.
	ErrInvalidAlgorithmAnswer ErrorKind = "lines: invalid algorithm answer"
	// ErrLineAlgorithmFailed indicates that an Algorithm returned an
	// execution error.
	ErrLineAlgorithmFailed ErrorKind = "lines: line algorithm failed"
	// ErrComparisonTooLarge indicates that a required text comparison side
	// exceeded the resolved comparison size limit.
	ErrComparisonTooLarge ErrorKind = "lines: comparison too large"
	// ErrLineMatchingFailed indicates that an ignore-lines or funcname
	// callback returned an execution error.
	ErrLineMatchingFailed ErrorKind = "lines: line matching failed"
)

// PartitionRule identifies which partition invariant failed during
// ValidatePartition.
type PartitionRule string

const (
	// RuleBounds indicates a range with negative coordinates, out-of-bounds extent,
	// or a pair empty on both sides.
	RuleBounds PartitionRule = "bounds"
	// RuleOrder indicates overlapping, crossed, or backwards-moving ranges.
	RuleOrder PartitionRule = "order"
	// RuleEquality indicates a matched range pair with unequal lengths or unequal
	// line identities.
	RuleEquality PartitionRule = "equality"
	// RuleCoverage indicates a gap in prefix/interior coverage or missing suffix
	// coverage.
	RuleCoverage PartitionRule = "coverage"
)

// ComparisonSide identifies which side of a comparison failed a check.
type ComparisonSide string

const (
	// SideOld identifies the old (preimage) comparison side.
	SideOld ComparisonSide = "old"
	// SideNew identifies the new (postimage) comparison side.
	SideNew ComparisonSide = "new"
)

// LineRole identifies the callback role that failed during line matching.
type LineRole string

const (
	// RoleIgnoreLines identifies an ignore-matching-lines (-I) predicate.
	RoleIgnoreLines LineRole = "ignore_lines"
	// RoleFuncname identifies a function-heading recognizer.
	RoleFuncname LineRole = "funcname"
)

// InvalidLineOptionsError reports an invalid option value or pattern.
type InvalidLineOptionsError struct {
	Option string
	Value  string
	Reason string
	Cause  error
}

// Kind returns [ErrInvalidLineOptions].
func (e *InvalidLineOptionsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidLineOptions
}

// Error returns the formatted error message.
func (e *InvalidLineOptionsError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Value != "" {
		return fmt.Sprintf("lines: invalid option %s (%q): %s", e.Option, e.Value, e.Reason)
	}
	return fmt.Sprintf("lines: invalid option %s: %s", e.Option, e.Reason)
}

// Unwrap returns Cause if non-nil, or ErrInvalidLineOptions.
func (e *InvalidLineOptionsError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrInvalidLineOptions
}

// Is reports whether target matches ErrInvalidLineOptions.
func (e *InvalidLineOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidLineOptions
}

// InvalidAlgorithmAnswerError reports the first violated partition invariant in
// the precedence order bounds, order, equality, coverage.
type InvalidAlgorithmAnswerError struct {
	Rule        PartitionRule
	PairIndex   int
	EndOfAnswer bool
	Detail      string
}

// Kind returns [ErrInvalidAlgorithmAnswer].
func (e *InvalidAlgorithmAnswerError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidAlgorithmAnswer
}

// Error returns the formatted error message.
func (e *InvalidAlgorithmAnswerError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.EndOfAnswer {
		return fmt.Sprintf("lines: invalid algorithm answer (rule=%s, location=end_of_answer): %s", e.Rule, e.Detail)
	}
	return fmt.Sprintf("lines: invalid algorithm answer (rule=%s, pair=%d): %s", e.Rule, e.PairIndex, e.Detail)
}

// Unwrap returns ErrInvalidAlgorithmAnswer.
func (e *InvalidAlgorithmAnswerError) Unwrap() error {
	if e == nil {
		return nil
	}
	return ErrInvalidAlgorithmAnswer
}

// Is reports whether target matches ErrInvalidAlgorithmAnswer.
func (e *InvalidAlgorithmAnswerError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidAlgorithmAnswer
}

// LineAlgorithmFailedError wraps a non-cancellation error returned by an
// Algorithm.
type LineAlgorithmFailedError struct {
	Algorithm string
	Cause     error
}

// Kind returns [ErrLineAlgorithmFailed].
func (e *LineAlgorithmFailedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrLineAlgorithmFailed
}

// Error returns the formatted error message.
func (e *LineAlgorithmFailedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Algorithm != "" {
		return fmt.Sprintf("lines: algorithm %q failed: %v", e.Algorithm, e.Cause)
	}
	return fmt.Sprintf("lines: algorithm failed: %v", e.Cause)
}

// Unwrap returns e.Cause.
func (e *LineAlgorithmFailedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Is reports whether target matches ErrLineAlgorithmFailed.
func (e *LineAlgorithmFailedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrLineAlgorithmFailed
}

// ComparisonTooLargeError reports that a text comparison input exceeded the
// configured comparison size limit.
type ComparisonTooLargeError struct {
	Side  ComparisonSide
	Size  int64
	Limit int64
}

// Kind returns [ErrComparisonTooLarge].
func (e *ComparisonTooLargeError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrComparisonTooLarge
}

// Error returns the formatted error message.
func (e *ComparisonTooLargeError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("lines: %s side size %d exceeds comparison limit %d", e.Side, e.Size, e.Limit)
}

// Unwrap returns ErrComparisonTooLarge.
func (e *ComparisonTooLargeError) Unwrap() error {
	if e == nil {
		return nil
	}
	return ErrComparisonTooLarge
}

// Is reports whether target matches ErrComparisonTooLarge.
func (e *ComparisonTooLargeError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrComparisonTooLarge
}

// LineMatchingError reports a failure from an ignore-lines or funcname callback
// while preserving its cause and line role.
type LineMatchingError struct {
	Role      LineRole
	LineIndex int
	Cause     error
}

// Kind returns [ErrLineMatchingFailed].
func (e *LineMatchingError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrLineMatchingFailed
}

// Error returns the formatted error message.
func (e *LineMatchingError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("lines: %s matching failed at line %d: %v", e.Role, e.LineIndex, e.Cause)
}

// Unwrap returns e.Cause.
func (e *LineMatchingError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Is reports whether target matches ErrLineMatchingFailed.
func (e *LineMatchingError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrLineMatchingFailed
}
