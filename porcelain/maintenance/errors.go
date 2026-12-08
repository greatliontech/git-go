// Package maintenance implements repository maintenance planning, scheduled
// and auto-filtered phased task execution, garbage collection and repacking,
// accelerator generation, lost-found export, and derived-structure repair.
// Maintenance tasks run against an explicit [Target] (and registration uses an
// explicit [ConfigEditor]) with typed options without reading ambient Git
// configuration or OS globals.
//
// # Start Here
//
//   - [ForRepository] and [ForStores]: build a [Target] from a repository or
//     narrow object and reference readers.
//   - [Plan] and [Run]: evaluate auto thresholds or schedules and execute
//     phased maintenance plans (using [DefaultPlanOptions] and
//     [DefaultRunOptions]).
//   - [GC], [Repack], [GeometricRepack], [PackRefs], [Prune],
//     [RunCommitGraph], and [RunMIDX]: run individual maintenance tasks
//     directly.
//   - [RunPostCommand] and [WithPostMaintenance]: trigger post-command auto
//     maintenance after mutating porcelain operations.
//   - [WriteLostFound], [Repair], [Register], and [Unregister]: export
//     unreachable objects, repair derived files, and manage scheduled
//     maintenance registration.
package maintenance

import (
	"fmt"
	"strings"
)

// ErrorKind classifies errors produced by package maintenance compositions.
type ErrorKind string

const (
	// ErrInvalidOptions reports unknown task/strategy/schedule modes, duplicate
	// explicit task selections, incompatible option combinations, or missing
	// required operands before storage changes.
	ErrInvalidOptions ErrorKind = "maintenance: invalid options"

	// ErrPreconditionFailed reports a failed state admission check before
	// mutations (such as an in-progress worktree operation or index-referenced
	// blob during promisor eviction, or an unregistered repository during
	// non-forced unregistration).
	ErrPreconditionFailed ErrorKind = "maintenance: precondition failed"

	// ErrHookRefused reports that a supplied `pre-auto-gc` callback or script
	// refused an automatic maintenance run or phase.
	ErrHookRefused ErrorKind = "maintenance: hook refused"
)

// String returns the canonical sentinel message of k.
func (k ErrorKind) String() string { return k.Error() }

// Error returns the canonical sentinel message of k.
func (k ErrorKind) Error() string {
	if k == "" {
		return "maintenance: error"
	}
	return string(k)
}

// InvalidOptionsError reports an invalid porcelain option or incompatible
// option combination.
type InvalidOptionsError struct {
	Operation string
	Option    string
	Value     string
	Reason    string
	Cause     error
}

// Kind returns [ErrInvalidOptions].
func (e *InvalidOptionsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidOptions
}

// Error formats the invalid maintenance options error message.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return "<nil>"
	}
	var b strings.Builder
	b.WriteString(string(ErrInvalidOptions))
	if e.Operation != "" {
		b.WriteString(" in ")
		b.WriteString(e.Operation)
	}
	if e.Option != "" {
		b.WriteString(" (")
		b.WriteString(e.Option)
		if e.Value != "" {
			b.WriteByte('=')
			b.WriteString(e.Value)
		}
		b.WriteByte(')')
	}
	if e.Reason != "" {
		b.WriteString(": ")
		b.WriteString(e.Reason)
	} else if e.Cause != nil {
		b.WriteString(": ")
		b.WriteString(e.Cause.Error())
	}
	return b.String()
}

// Unwrap returns the underlying cause of e, if any.
func (e *InvalidOptionsError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Is reports whether target matches [ErrInvalidOptions].
func (e *InvalidOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidOptions
}

// PreconditionFailedError reports a failed state precondition before mutations.
type PreconditionFailedError struct {
	Operation string
	Check     string
	Subject   string
	Reason    string
	Cause     error
}

// Kind returns [ErrPreconditionFailed].
func (e *PreconditionFailedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrPreconditionFailed
}

// Error formats the maintenance precondition error message.
func (e *PreconditionFailedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	var b strings.Builder
	b.WriteString(string(ErrPreconditionFailed))
	if e.Operation != "" {
		b.WriteString(" in ")
		b.WriteString(e.Operation)
	}
	if e.Check != "" {
		b.WriteString(" [")
		b.WriteString(e.Check)
		if e.Subject != "" {
			b.WriteString(": ")
			b.WriteString(e.Subject)
		}
		b.WriteByte(']')
	}
	if e.Reason != "" {
		b.WriteString(": ")
		b.WriteString(e.Reason)
	} else if e.Cause != nil {
		b.WriteString(": ")
		b.WriteString(e.Cause.Error())
	}
	return b.String()
}

// Unwrap returns the underlying cause of e, if any.
func (e *PreconditionFailedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Is reports whether target matches [ErrPreconditionFailed].
func (e *PreconditionFailedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrPreconditionFailed
}

// HookRefusedError reports refusal of an auto run or phase by `pre-auto-gc`.
type HookRefusedError struct {
	Task     TaskName
	Phase    Phase
	ExitCode int
	Stdout   []byte
	Stderr   []byte
	Reason   string
	Cause    error
}

// Kind returns [ErrHookRefused].
func (e *HookRefusedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrHookRefused
}

// Error formats the hook refusal error message.
func (e *HookRefusedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Reason != "" {
		return fmt.Sprintf("%s (%s/%s): %s", ErrHookRefused, e.Task, e.Phase, e.Reason)
	}
	return fmt.Sprintf("%s (%s/%s): exit code %d", ErrHookRefused, e.Task, e.Phase, e.ExitCode)
}

// Unwrap returns the underlying cause of e, if any.
func (e *HookRefusedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Is reports whether target matches [ErrHookRefused].
func (e *HookRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrHookRefused
}

// PlanError wraps a measurement read or capability failure while retaining the
// incomplete [PlanResult] obtained prior to the failure.
type PlanError struct {
	Task    TaskName
	Partial PlanResult
	Cause   error
}

// Error formats the plan measurement error message.
func (e *PlanError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Cause != nil {
		return fmt.Sprintf("maintenance: plan measurement failed for %s: %v", e.Task, e.Cause)
	}
	return fmt.Sprintf("maintenance: plan measurement failed for %s", e.Task)
}

// Unwrap returns the underlying measurement error.
func (e *PlanError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// PartialRunError wraps a task failure or cancellation while retaining the
// completed, failed, uncertain, and unattempted steps of the stopped [Run].
type PartialRunError struct {
	FailedTask TaskName
	Phase      Phase
	Result     RunResult
	Cause      error
}

// Error formats the partial maintenance run error message.
func (e *PartialRunError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Cause != nil {
		return fmt.Sprintf("maintenance: task %s (%s) stopped: %v", e.FailedTask, e.Phase, e.Cause)
	}
	return fmt.Sprintf("maintenance: task %s (%s) stopped", e.FailedTask, e.Phase)
}

// Unwrap returns the underlying task or cancellation error.
func (e *PartialRunError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// LostFoundError wraps a check, object-read, or confined-tree publication error
// during [WriteLostFound], retaining the completed, uncertain, and unattempted
// file paths.
type LostFoundError struct {
	Path   string
	Result LostFoundResult
	Cause  error
}

// Error formats the lost-found export error message.
func (e *LostFoundError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Path != "" && e.Cause != nil {
		return fmt.Sprintf("maintenance: lost-found %s: %v", e.Path, e.Cause)
	}
	if e.Cause != nil {
		return fmt.Sprintf("maintenance: lost-found: %v", e.Cause)
	}
	return "maintenance: lost-found failed"
}

// Unwrap returns the underlying check, read, or publication error.
func (e *LostFoundError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}
