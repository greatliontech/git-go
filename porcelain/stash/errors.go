// Package stash implements Git stash stack workflows, including capturing
// working-tree and index changes, listing and inspecting stash entries,
// applying or popping entries, creating branches from stashes, and exporting
// or importing stash stacks. Operations run against an explicit [Target] and
// typed options without reading ambient configuration or OS globals.
//
// # Start Here
//
//   - [ForWorktree], [ForRepository], and [ForStores]: build a [Target] from
//     a worktree, repository, or narrow object and reference stores.
//   - [Push], [Create], and [Store]: capture working-tree changes onto the
//     stash stack or create and store stash commits directly.
//   - [List] and [Show]: enumerate stash entries and inspect diffs or
//     summaries for a selected entry.
//   - [Apply], [Pop], [Branch], [Drop], and [Clear]: restore stashed changes,
//     turn a stash into a new branch, or remove entries (selected via
//     [DefaultSelector], [AtOrdinal], [AtRevision], or [AtID]).
//   - [Export] and [Import]: serialize a stash stack to a single commit for
//     transfer and import it back onto a stash ref.
package stash

import (
	"context"
	"errors"
	"fmt"

	"github.com/greatliontech/git-go/object"
	porcdiff "github.com/greatliontech/git-go/porcelain/diff"
	porcwt "github.com/greatliontech/git-go/porcelain/worktree"
	"github.com/greatliontech/git-go/worktree"
)

// ErrorKind classifies errors returned directly by `porcelain/stash`.
type ErrorKind string

const (
	// ErrInvalidOptions reports unknown modes, incompatible typed option
	// choices, or missing required target or operand inputs.
	ErrInvalidOptions ErrorKind = "porcelain/stash: invalid options"
	// ErrInvalidStash reports a commit lacking required stash-like fields or
	// failing export/import topology, header, or message checks.
	ErrInvalidStash ErrorKind = "porcelain/stash: invalid stash"
	// ErrPreconditionFailed reports a failed stash admission check before
	// mutation (such as push without an initial `HEAD` commit, unmerged capture
	// index, unmatched push pathspec, drop of an arbitrary non-stack commit, or
	// unapplicable `--index` restoration patch).
	ErrPreconditionFailed ErrorKind = "porcelain/stash: precondition failed"
	// ErrSelectionEmpty reports hunk-filtered stash capture selecting zero changes.
	ErrSelectionEmpty ErrorKind = "porcelain/stash: selection empty"
)

// String returns a stable label for k.
func (k ErrorKind) String() string {
	if k == "" {
		return "porcelain/stash: unknown error"
	}
	return string(k)
}

// Error implements the error interface so [ErrorKind] constants serve directly as
// `errors.Is` sentinels without mutable globals.
func (k ErrorKind) Error() string { return k.String() }

// InvalidOptionsError reports invalid porcelain stash options.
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
		return fmt.Sprintf("porcelain/stash: %s: invalid %s=%q: %s", e.Operation, e.Option, e.Value, e.Reason)
	}
	if e.Option != "" {
		return fmt.Sprintf("porcelain/stash: %s: invalid %s: %s", e.Operation, e.Option, e.Reason)
	}
	return fmt.Sprintf("porcelain/stash: %s: %s", e.Operation, e.Reason)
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

// InvalidStashError reports that an operand failed stash-like field or
// export/import topology/header validation.
type InvalidStashError struct {
	Operation string
	ID        object.ID
	Check     string
	Reason    string
	Cause     error
}

// Kind returns [ErrInvalidStash], or "" when e is nil.
func (e *InvalidStashError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidStash
}

// Error formats the invalid stash diagnostic.
func (e *InvalidStashError) Error() string {
	if e == nil {
		return ErrInvalidStash.Error()
	}
	if e.ID.IsSet() {
		return fmt.Sprintf("porcelain/stash: %s: invalid stash %s (%s): %s", e.Operation, e.ID, e.Check, e.Reason)
	}
	return fmt.Sprintf("porcelain/stash: %s: invalid stash (%s): %s", e.Operation, e.Check, e.Reason)
}

// Unwrap returns the underlying cause, if any.
func (e *InvalidStashError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Is reports whether target matches [ErrInvalidStash] or [worktree.ErrInvalidStash].
func (e *InvalidStashError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidStash || target == worktree.ErrInvalidStash
}

// PreconditionFailedError reports a failed stash admission check.
type PreconditionFailedError struct {
	Operation string
	Check     string
	Subject   string
	Paths     []string
	Reason    string
	Steps     []StepRecord
	Notices   []string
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
		return fmt.Sprintf("porcelain/stash: %s: precondition %s failed on %s: %s", e.Operation, e.Check, e.Subject, e.Reason)
	}
	return fmt.Sprintf("porcelain/stash: %s: precondition %s failed: %s", e.Operation, e.Check, e.Reason)
}

// Unwrap returns the underlying cause, if any.
func (e *PreconditionFailedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Is reports whether target matches [ErrPreconditionFailed] or [worktree.ErrStashPreconditionFailed].
func (e *PreconditionFailedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrPreconditionFailed || target == worktree.ErrStashPreconditionFailed
}

// SelectionEmptyError reports that hunk-filtered stash capture selected zero
// changes.
type SelectionEmptyError struct {
	Operation string
	Reason    string
	Cause     error
}

// Kind returns [ErrSelectionEmpty], or "" when e is nil.
func (e *SelectionEmptyError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrSelectionEmpty
}

// Error formats the empty selection diagnostic.
func (e *SelectionEmptyError) Error() string {
	if e == nil {
		return ErrSelectionEmpty.Error()
	}
	if e.Reason != "" {
		return fmt.Sprintf("porcelain/stash: %s: %s", e.Operation, e.Reason)
	}
	return ErrSelectionEmpty.Error()
}

// Unwrap returns the underlying cause, if any.
func (e *SelectionEmptyError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Is reports whether target matches [ErrSelectionEmpty] or [worktree.ErrStashSelectionEmpty].
func (e *SelectionEmptyError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrSelectionEmpty || target == worktree.ErrStashSelectionEmpty
}

func translateWorktreeStashErr(op string, err error) error {
	if err == nil {
		return nil
	}
	var invOpt *worktree.InvalidOptionsError
	if errors.As(err, &invOpt) && invOpt != nil {
		return &InvalidOptionsError{
			Operation: op,
			Option:    invOpt.Option,
			Value:     invOpt.Value,
			Reason:    invOpt.Reason,
			Cause:     err,
		}
	}
	var invSt *worktree.InvalidStashError
	if errors.As(err, &invSt) && invSt != nil {
		return &InvalidStashError{
			Operation: op,
			ID:        invSt.ID,
			Check:     invSt.Check,
			Reason:    invSt.Reason,
			Cause:     err,
		}
	}
	var preErr *worktree.StashPreconditionError
	if errors.As(err, &preErr) && preErr != nil {
		return &PreconditionFailedError{
			Operation: op,
			Check:     preErr.Operation,
			Paths:     preErr.Paths,
			Reason:    preErr.Reason,
			Cause:     err,
		}
	}
	var emptyErr *worktree.StashSelectionEmptyError
	if errors.As(err, &emptyErr) && emptyErr != nil {
		return &SelectionEmptyError{
			Operation: op,
			Reason:    emptyErr.Reason,
			Cause:     err,
		}
	}
	return err
}

// StepStatus records whether an ordered composition phase completed or failed.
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

// StepRecord summarizes one ordered phase executed by a stash composition.
type StepRecord struct {
	Phase  string
	Target string
	Status StepStatus
}

// PhaseFailureError wraps an error occurring after earlier phases have already
// published objects, stack entries, or worktree edits.
type PhaseFailureError struct {
	Operation     string
	Phase         string
	StashCommitID object.ID
	PublishedIDs  []object.ID
	StackStored   bool
	StashApplied  bool
	AppliedPaths  []string
	Steps         []StepRecord
	Notices       []string
	Cause         error
}

// Error formats the phase failure diagnostic.
func (e *PhaseFailureError) Error() string {
	if e == nil {
		return "porcelain/stash: phase failure"
	}
	if e.Cause != nil {
		return fmt.Sprintf("porcelain/stash: %s failed in phase %s: %v", e.Operation, e.Phase, e.Cause)
	}
	return fmt.Sprintf("porcelain/stash: %s failed in phase %s", e.Operation, e.Phase)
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

// Event carries structured operation, phase, target, and message context to an
// [EventSink].
type Event struct {
	Operation string
	Phase     string
	Kind      EventKind
	Target    string
	Message   string
}

// EventSink receives ordered execution events during `porcelain/stash`
// operations.
type EventSink interface {
	OnEvent(ctx context.Context, ev Event)
}

// EventSinkFunc adapts an ordinary function to [EventSink].
type EventSinkFunc func(ctx context.Context, ev Event)

// OnEvent invokes f(ctx, ev) when f is non-nil, panicking on a nil ctx.
func (f EventSinkFunc) OnEvent(ctx context.Context, ev Event) {
	if ctx == nil {
		panic("porcelain/stash: nil context.Context in EventSinkFunc.OnEvent is misuse")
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

func wtEventSinkAdapter(op string, sink EventSink) porcwt.EventSink {
	if sink == nil {
		return nil
	}
	if fn, ok := sink.(EventSinkFunc); ok && fn == nil {
		return nil
	}
	return porcwt.EventSinkFunc(func(ctx context.Context, ev porcwt.Event) {
		kind := EventStep
		if ev.Kind == porcwt.EventNotice {
			kind = EventNotice
		}
		emitEvent(ctx, sink, Event{
			Operation: op,
			Phase:     ev.Phase,
			Kind:      kind,
			Target:    ev.Target,
			Message:   ev.Message,
		})
	})
}

func diffEventSinkAdapter(op string, sink EventSink) porcdiff.EventSink {
	if sink == nil {
		return nil
	}
	if fn, ok := sink.(EventSinkFunc); ok && fn == nil {
		return nil
	}
	return porcdiff.EventSinkFunc(func(ctx context.Context, ev porcdiff.Event) {
		emitEvent(ctx, sink, Event{
			Operation: op,
			Phase:     ev.Phase,
			Kind:      EventNotice,
			Message:   ev.Message,
		})
	})
}
