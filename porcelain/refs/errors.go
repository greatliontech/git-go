// Package refs implements high-level branch, tag, upstream-tracking, and
// reference-listing workflows, including version-aware sorting and
// merged-branch cleanup. Operations take an explicit [Target], optional
// [ConfigStore], and typed options without reading ambient configuration or
// OS globals.
//
// # Start Here
//
//   - [ForWorktree], [ForRepository], and [ForStores]: build a [Target] from
//     a worktree, repository, or narrow object and reference stores.
//   - [CreateBranch], [DeleteBranch], [DeleteMergedBranches], [RenameBranch],
//     and [CopyBranch]: create, rename, copy, and remove local branches.
//   - [SetBranchUpstream] and [UnsetBranchUpstream]: configure or clear
//     branch upstream tracking metadata.
//   - [CreateTag] and [DeleteTag]: create lightweight or annotated tags and
//     delete existing tags.
//   - [ListReferences] and [CompareVersion]: list and filter references with
//     Git-compatible version comparison.
package refs

import (
	"context"
	"fmt"
)

// ErrorKind classifies errors returned directly by `porcelain/refs`.
type ErrorKind string

const (
	// ErrInvalidOptions reports unknown modes, incompatible typed option
	// choices, or missing required target capabilities or operands.
	ErrInvalidOptions ErrorKind = "porcelain/refs: invalid options"
	// ErrPreconditionFailed reports a failed operation-specific admission check
	// (such as unmerged branch deletion without force, missing upstream config
	// on unset, unborn branch copy, or occupied destination without force).
	ErrPreconditionFailed ErrorKind = "porcelain/refs: precondition failed"
)

// String returns a stable label for k.
func (k ErrorKind) String() string {
	if k == "" {
		return "porcelain/refs: unknown error"
	}
	return string(k)
}

// Error implements the error interface so [ErrorKind] constants act directly as `errors.Is`
// sentinels without mutable package globals.
func (k ErrorKind) Error() string { return k.String() }

// InvalidOptionsError reports invalid porcelain options or missing required
// inputs.
type InvalidOptionsError struct {
	Operation string
	Option    string
	Value     string
	Reason    string
	Cause     error
}

// Kind returns [ErrInvalidOptions], or "" when e is nil.
func (e *InvalidOptionsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidOptions
}

// Error formats the invalid options diagnostic.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return ErrInvalidOptions.Error()
	}
	if e.Option != "" && e.Value != "" {
		return fmt.Sprintf("porcelain/refs: %s: invalid %s=%q: %s", e.Operation, e.Option, e.Value, e.Reason)
	}
	if e.Option != "" {
		return fmt.Sprintf("porcelain/refs: %s: invalid %s: %s", e.Operation, e.Option, e.Reason)
	}
	return fmt.Sprintf("porcelain/refs: %s: %s", e.Operation, e.Reason)
}

// Unwrap returns the underlying cause, if any.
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

// PreconditionFailedError reports a failed admission check alongside any steps
// completed prior to the failure.
type PreconditionFailedError struct {
	Operation string
	Check     string
	Subject   string
	Observed  string
	Reason    string
	Notices   []string
	Steps     []StepRecord
	Cause     error
}

// Kind returns [ErrPreconditionFailed], or "" when e is nil.
func (e *PreconditionFailedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrPreconditionFailed
}

// Error formats the precondition failure diagnostic.
func (e *PreconditionFailedError) Error() string {
	if e == nil {
		return ErrPreconditionFailed.Error()
	}
	if e.Subject != "" {
		return fmt.Sprintf("porcelain/refs: %s: precondition %s failed on %s: %s", e.Operation, e.Check, e.Subject, e.Reason)
	}
	return fmt.Sprintf("porcelain/refs: %s: precondition %s failed: %s", e.Operation, e.Check, e.Reason)
}

// Unwrap returns the underlying cause, if any.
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

// StepStatus records whether an ordered phase completed or failed.
type StepStatus uint8

const (
	stepStatusInvalid StepStatus = iota
	// StepCompleted indicates the phase published its state change.
	StepCompleted
	// StepFailed indicates the phase failed.
	StepFailed
)

// Valid reports whether s is [StepCompleted] or [StepFailed].
func (s StepStatus) Valid() bool {
	return s == StepCompleted || s == StepFailed
}

// String returns the canonical label of s.
func (s StepStatus) String() string {
	switch s {
	case StepCompleted:
		return "completed"
	case StepFailed:
		return "failed"
	default:
		return fmt.Sprintf("StepStatus(%d)", uint8(s))
	}
}

// StepRecord summarizes one ordered phase executed by a mutating composition.
type StepRecord struct {
	Phase  string
	Target string
	Status StepStatus
}

// PhaseFailureError wraps a dependency error that occurred after one or more
// earlier phases had already published state changes, preserving both `Unwrap`
// to the underlying dependency error and the completed [StepRecord]s.
type PhaseFailureError struct {
	Operation string
	Phase     string
	Steps     []StepRecord
	Notices   []string
	Cause     error
}

// Error formats the phase failure diagnostic.
func (e *PhaseFailureError) Error() string {
	if e == nil {
		return "porcelain/refs: phase failure"
	}
	if e.Cause != nil {
		return fmt.Sprintf("porcelain/refs: %s failed in phase %s: %v", e.Operation, e.Phase, e.Cause)
	}
	return fmt.Sprintf("porcelain/refs: %s failed in phase %s", e.Operation, e.Phase)
}

// Unwrap returns the underlying dependency error.
func (e *PhaseFailureError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// EventKind classifies events emitted to an [EventSink].
type EventKind uint8

const (
	eventKindInvalid EventKind = iota
	// EventNotice reports an actionable non-fatal notice.
	EventNotice
	// EventStep reports completion of an ordered composition phase.
	EventStep
)

// Valid reports whether k is a defined [EventKind].
func (k EventKind) Valid() bool {
	return k == EventNotice || k == EventStep
}

// String returns the canonical label of k.
func (k EventKind) String() string {
	switch k {
	case EventNotice:
		return "notice"
	case EventStep:
		return "step"
	default:
		return fmt.Sprintf("EventKind(%d)", uint8(k))
	}
}

// Event carries structured operation, phase, and message context to an
// [EventSink].
type Event struct {
	Operation string
	Phase     string
	Kind      EventKind
	Target    string
	Message   string
}

// EventSink receives ordered events during `porcelain/refs` operations.
type EventSink interface {
	OnEvent(ctx context.Context, ev Event)
}

// EventSinkFunc adapts an ordinary function to [EventSink].
type EventSinkFunc func(ctx context.Context, ev Event)

// OnEvent invokes f(ctx, ev) when f is non-nil, panicking on a nil ctx.
func (f EventSinkFunc) OnEvent(ctx context.Context, ev Event) {
	if ctx == nil {
		panic("porcelain/refs: nil context.Context in EventSinkFunc.OnEvent is misuse")
	}
	if f == nil {
		return
	}
	f(ctx, ev)
}

func emitEvent(ctx context.Context, sink EventSink, ev Event) {
	if sink == nil {
		return
	}
	if fn, ok := sink.(EventSinkFunc); ok && fn == nil {
		return
	}
	sink.OnEvent(ctx, ev)
}

func emitNotice(ctx context.Context, sink EventSink, notices *[]string, op, phase, target, msg string) {
	if notices != nil && msg != "" {
		*notices = append(*notices, msg)
	}
	emitEvent(ctx, sink, Event{
		Operation: op,
		Phase:     phase,
		Kind:      EventNotice,
		Target:    target,
		Message:   msg,
	})
}

func recordCompletedStep(ctx context.Context, sink EventSink, steps *[]StepRecord, op, phase, target string) {
	if steps != nil {
		*steps = append(*steps, StepRecord{
			Phase:  phase,
			Target: target,
			Status: StepCompleted,
		})
	}
	emitEvent(ctx, sink, Event{
		Operation: op,
		Phase:     phase,
		Kind:      EventStep,
		Target:    target,
		Message:   phase + " completed",
	})
}
