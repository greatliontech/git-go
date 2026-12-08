package diff

import "fmt"

// ErrorKind classifies errors originating in the diff package and serves as the
// immutable error sentinel for [errors.Is] comparisons.
type ErrorKind string

// Error returns the human-readable description of k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrInvalidComparisonOptions indicates invalid comparison, detection,
	// rewrite-breaking, content-search, ordering, rotation, or status-filter
	// options, or an invalid answer from a supplied detection policy/pairer/scorer.
	ErrInvalidComparisonOptions ErrorKind = "diff: invalid comparison options"

	// ErrCapabilityUnavailable indicates that a required content, regex, or
	// score-conversion capability is absent.
	ErrCapabilityUnavailable ErrorKind = "diff: capability unavailable"

	// ErrOutsideRoot indicates that a tree entry component or candidate path
	// violates confined tree-path admission.
	ErrOutsideRoot ErrorKind = "diff: path outside tree root"

	// ErrDetectionLimitExceeded indicates that a scoring invocation or content
	// byte delivery would exceed a caller-supplied DetectionBounds limit.
	ErrDetectionLimitExceeded ErrorKind = "diff: detection limit exceeded"
)

// InvalidComparisonOptionsError reports an invalid comparison, detection, or
// selection option or an invalid provider answer.
type InvalidComparisonOptionsError struct {
	Option string
	Value  string
	Reason string
	Cause  error
}

// Kind returns [ErrInvalidComparisonOptions].
func (e *InvalidComparisonOptionsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidComparisonOptions
}

// Error returns the formatted error message.
func (e *InvalidComparisonOptionsError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Value != "" {
		return fmt.Sprintf("diff: invalid option %s (%q): %s", e.Option, e.Value, e.Reason)
	}
	return fmt.Sprintf("diff: invalid option %s: %s", e.Option, e.Reason)
}

// Unwrap returns Cause if non-nil, or ErrInvalidComparisonOptions.
func (e *InvalidComparisonOptionsError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrInvalidComparisonOptions
}

// Is reports whether target matches ErrInvalidComparisonOptions.
func (e *InvalidComparisonOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidComparisonOptions
}

// CapabilityUnavailableError reports that a required content, regex, or
// score-conversion capability is unavailable.
type CapabilityUnavailableError struct {
	Capability string
	Role       string
	Reason     string
	Cause      error
}

// Kind returns [ErrCapabilityUnavailable].
func (e *CapabilityUnavailableError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrCapabilityUnavailable
}

// Error returns the formatted error message.
func (e *CapabilityUnavailableError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Reason != "" {
		return fmt.Sprintf("diff: capability %q unavailable for %s: %s", e.Capability, e.Role, e.Reason)
	}
	return fmt.Sprintf("diff: capability %q unavailable for %s", e.Capability, e.Role)
}

// Unwrap returns Cause if non-nil, or ErrCapabilityUnavailable.
func (e *CapabilityUnavailableError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrCapabilityUnavailable
}

// Is reports whether target matches ErrCapabilityUnavailable.
func (e *CapabilityUnavailableError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrCapabilityUnavailable
}

// OutsideRootError reports that a tree entry component or candidate path
// violates confined tree-path admission.
type OutsideRootError struct {
	Path   string
	Detail string
	Cause  error
}

// Kind returns [ErrOutsideRoot].
func (e *OutsideRootError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrOutsideRoot
}

// Error returns the formatted error message.
func (e *OutsideRootError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Detail != "" {
		return fmt.Sprintf("diff: path %q is outside tree root: %s", e.Path, e.Detail)
	}
	return fmt.Sprintf("diff: path %q is outside tree root", e.Path)
}

// Unwrap returns Cause if non-nil, or ErrOutsideRoot.
func (e *OutsideRootError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrOutsideRoot
}

// Is reports whether target matches ErrOutsideRoot.
func (e *OutsideRootError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrOutsideRoot
}

// DetectionLimitKind identifies which DetectionBounds limit was exceeded.
type DetectionLimitKind string

const (
	// LimitScoringInvocations indicates MaxScoringInvocations was exceeded.
	LimitScoringInvocations DetectionLimitKind = "scoring_invocations"
	// LimitContentBytes indicates MaxContentBytes was exceeded.
	LimitContentBytes DetectionLimitKind = "content_bytes"
)

// DetectionLimitExceededError reports that a scoring invocation or content
// delivery exceeded the caller's DetectionBounds, carrying the bound, observed
// count, and partial evidence accumulated before refusal.
type DetectionLimitExceededError struct {
	LimitKind       DetectionLimitKind
	Bound           uint64
	Observed        uint64
	PartialEvidence DetectionEvidence
}

// Kind returns [ErrDetectionLimitExceeded].
func (e *DetectionLimitExceededError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrDetectionLimitExceeded
}

// Error returns the formatted error message.
func (e *DetectionLimitExceededError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("diff: detection limit %s exceeded: observed %d > bound %d",
		e.LimitKind, e.Observed, e.Bound)
}

// Unwrap returns ErrDetectionLimitExceeded.
func (e *DetectionLimitExceededError) Unwrap() error {
	if e == nil {
		return nil
	}
	return ErrDetectionLimitExceeded
}

// Is reports whether target matches ErrDetectionLimitExceeded.
func (e *DetectionLimitExceededError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrDetectionLimitExceeded
}
