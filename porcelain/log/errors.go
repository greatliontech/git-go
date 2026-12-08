// Package log implements programmatic commit-history queries, object
// inspection, line-range history, commit-count and disk-usage aggregation, and
// last-modified path attribution. Operations take an explicit [Target] and
// typed options without reading ambient configuration or OS globals.
//
// # Start Here
//
//   - [ForWorktree], [ForRepository], and [ForStores]: build a [Target] from
//     a worktree, repository, or narrow object and reference readers.
//   - [Log], [OpenStream], and [DefaultOptions]: walk commit history with
//     decorations, notes, diffs, signatures, or line-range tracking via
//     [ParseLineRangeArg].
//   - [Show] and [DefaultShowOptions]: inspect commits, tags, trees, and
//     blobs with structured records.
//   - [RevListCount], [DiskUsage], and [LastModified]: compute revision
//     counts, reachable object disk usage, and per-path last-modifying commits.
package log

import (
	"context"
	"fmt"
)

// ErrorKind classifies porcelain history and inspection errors.
type ErrorKind string

const (
	// ErrInvalidOptions reports unknown modes, incompatible typed option choices,
	// or missing required operands (`invalid porcelain options`).
	ErrInvalidOptions ErrorKind = "porcelain/log: invalid options"
	// ErrPreconditionFailed reports a failed operation-specific admission check
	// (`porcelain precondition failed`).
	ErrPreconditionFailed ErrorKind = "porcelain/log: precondition failed"
)

// String returns the canonical string form of k.
func (k ErrorKind) String() string { return k.Error() }

// Error returns the sentinel diagnostic string of k.
func (k ErrorKind) Error() string {
	if k == "" {
		return "porcelain/log: unknown error"
	}
	return string(k)
}

// InvalidOptionsError reports invalid porcelain options for a `porcelain/log`
// operation.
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

// Error formats the invalid porcelain log options error message.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return ErrInvalidOptions.Error()
	}
	if e.Option != "" && e.Value != "" {
		return fmt.Sprintf("porcelain/log: %s: invalid %s=%q: %s", e.Operation, e.Option, e.Value, e.Reason)
	}
	if e.Option != "" {
		return fmt.Sprintf("porcelain/log: %s: invalid %s: %s", e.Operation, e.Option, e.Reason)
	}
	return fmt.Sprintf("porcelain/log: %s: %s", e.Operation, e.Reason)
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

// PreconditionFailedError reports a failed admission check in a `porcelain/log`
// operation.
type PreconditionFailedError struct {
	Operation string
	Check     string
	Subject   string
	Observed  string
	Reason    string
	Cause     error
}

// Kind returns [ErrPreconditionFailed], or "" when e is nil.
func (e *PreconditionFailedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrPreconditionFailed
}

// Error formats the porcelain log precondition error message.
func (e *PreconditionFailedError) Error() string {
	if e == nil {
		return ErrPreconditionFailed.Error()
	}
	if e.Subject != "" {
		return fmt.Sprintf("porcelain/log: %s: precondition %s failed on %s: %s", e.Operation, e.Check, e.Subject, e.Reason)
	}
	return fmt.Sprintf("porcelain/log: %s: precondition %s failed: %s", e.Operation, e.Check, e.Reason)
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

// EventKind classifies events emitted during `porcelain/log` operations.
type EventKind uint8

const (
	eventKindInvalid EventKind = iota
	// EventNotice reports an actionable non-fatal notice (such as a pruned
	// reflog object skipped during `--reflog` enumeration).
	EventNotice
)

// Valid reports whether k is a recognized [EventKind].
func (k EventKind) Valid() bool {
	return k == EventNotice
}

// String returns the canonical name of k.
func (k EventKind) String() string {
	switch k {
	case EventNotice:
		return "notice"
	default:
		return fmt.Sprintf("EventKind(%d)", uint8(k))
	}
}

// Event carries structured phase and notice context to an [EventSink].
type Event struct {
	Operation string
	Phase     string
	Kind      EventKind
	Message   string
}

// EventSink receives ordered operation events.
type EventSink interface {
	OnEvent(ctx context.Context, ev Event)
}

// EventSinkFunc adapts an ordinary function to [EventSink].
type EventSinkFunc func(ctx context.Context, ev Event)

// OnEvent invokes f(ctx, ev) when f is non-nil, panicking on a nil ctx.
func (f EventSinkFunc) OnEvent(ctx context.Context, ev Event) {
	if ctx == nil {
		panic("porcelain/log: nil context.Context in EventSinkFunc.OnEvent is misuse")
	}
	if f == nil {
		return
	}
	f(ctx, ev)
}

func emitNotice(ctx context.Context, sink EventSink, notices *[]string, op, phase, msg string) {
	if notices != nil && msg != "" {
		*notices = append(*notices, msg)
	}
	if sink == nil {
		return
	}
	if fn, ok := sink.(EventSinkFunc); ok && fn == nil {
		return
	}
	sink.OnEvent(ctx, Event{
		Operation: op,
		Phase:     phase,
		Kind:      EventNotice,
		Message:   msg,
	})
}
