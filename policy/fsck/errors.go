// Package fsck implements read-only semantic and physical-inspector integrity
// checking across Git object stores, reference stores, reflog histories,
// worktree index snapshots, and pack/commit-graph/bitmap sidecars, alongside
// standalone reference verification ([VerifyRefs]) and index entry path
// admission policy ([IndexEntryValidator]).
package fsck

import (
	"errors"
	"fmt"
	"slices"

	"github.com/greatliontech/git-go/lib/check"
)

// ErrorKind classifies option-admission failures in [Check], [CheckObjects],
// and [CheckRepository] via [errors.Is].
type ErrorKind string

// Error returns the canonical sentinel description of k.
func (k ErrorKind) Error() string { return string(k) }

// String returns the canonical sentinel description of k.
func (k ErrorKind) String() string { return string(k) }

// ErrInvalidOptions matches [*InvalidOptionsError] via [errors.Is].
const ErrInvalidOptions ErrorKind = "fsck: invalid options"

// InvalidOptionsError reports a contradictory scope combination, invalid
// severity override, negative byte limit, or malformed/mismatched input part or
// object ID rejected before storage reads.
type InvalidOptionsError struct {
	Field    string
	Check    check.ID
	Severity string
	Reason   string
	Cause    error
}

// Kind returns [ErrInvalidOptions], or "" when e is nil.
func (e *InvalidOptionsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidOptions
}

// Error formats e as a human-readable invalid-options message.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return string(ErrInvalidOptions)
	}
	switch {
	case e.Check != "" && e.Severity != "" && e.Reason != "":
		return fmt.Sprintf("fsck: invalid override %q=%q: %s", e.Check, e.Severity, e.Reason)
	case e.Check != "" && e.Severity != "":
		return fmt.Sprintf("fsck: invalid override %q=%q", e.Check, e.Severity)
	case e.Field != "" && e.Reason != "":
		return fmt.Sprintf("fsck: invalid option %s: %s", e.Field, e.Reason)
	case e.Reason != "":
		return fmt.Sprintf("fsck: invalid options: %s", e.Reason)
	case e.Cause != nil:
		return fmt.Sprintf("fsck: invalid options: %v", e.Cause)
	default:
		return string(ErrInvalidOptions)
	}
}

// Is matches [ErrInvalidOptions] via [errors.Is].
func (e *InvalidOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidOptions
}

// Unwrap returns the underlying cause, if any.
func (e *InvalidOptionsError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// IncompleteCheckError wraps an operational read failure or context
// cancellation together with the immutable partial [Report] and remaining
// unexamined [PhaseKind] list so already established findings are retained
// without claiming that unexamined scope is sound.
type IncompleteCheckError struct {
	Report    Report
	Remaining []PhaseKind
	Cause     error
}

// Error formats the underlying operational or cancellation error with remaining
// scope context.
func (e *IncompleteCheckError) Error() string {
	if e == nil {
		return "fsck: incomplete check"
	}
	if e.Cause != nil && len(e.Remaining) > 0 {
		return fmt.Sprintf("fsck: check interrupted with %d remaining phase(s): %v", len(e.Remaining), e.Cause)
	}
	if e.Cause != nil {
		return fmt.Sprintf("fsck: check interrupted: %v", e.Cause)
	}
	return "fsck: check interrupted"
}

// Unwrap returns the underlying operational or cancellation error so callers
// can match [context.Canceled], [context.DeadlineExceeded], or domain storage
// errors directly via [errors.Is] and [errors.As].
func (e *IncompleteCheckError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// PartialReportFromError extracts the partial [Report] and remaining
// [PhaseKind] slice from an [*IncompleteCheckError] in err's chain, if present.
func PartialReportFromError(err error) (Report, []PhaseKind, bool) {
	var ic *IncompleteCheckError
	if errors.As(err, &ic) && ic != nil {
		return ic.Report.Clone(), slices.Clone(ic.Remaining), true
	}
	return Report{}, nil, false
}
