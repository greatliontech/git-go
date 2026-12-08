// Package diff implements high-level Git diff workflows across trees,
// commits, the index, workspaces, and standalone non-repository inputs. It
// composes merge-base and three-dot comparisons, conflict-stage and
// submodule handling, diffstat and dirstat summaries, whitespace checking, and
// unified patch generation. Repository diffs take an explicit [Target], while
// standalone comparisons and whitespace checks accept explicit inputs and typed
// options without reading ambient configuration or OS globals.
//
// # Start Here
//
//   - [ForWorktree], [ForRepository], and [ForStores]: build a [Target] from
//     a worktree, repository, or narrow stores.
//   - [Diff] and [DefaultOptions]: compare commits, trees, the index, and the
//     working tree using explicit [Endpoint] values or auto-selected modes.
//   - [NoIndex], [DefaultNoIndexOptions], and [NoIndexSide] constructors
//     ([PathSide], [BytesSide], [ContentSide], [AbsentSide]): compare two
//     arbitrary files or byte inputs outside a repository.
//   - [CheckWhitespace] and [DefaultCheckOptions]: audit diff changes for
//     whitespace errors and leftover conflict markers.
package diff

import (
	"context"
	"fmt"
)

// ErrorKind classifies errors returned directly by `porcelain/diff`.
type ErrorKind string

const (
	// ErrInvalidOptions indicates invalid mode or option combinations, missing
	// required target capabilities, or invalid operand syntax.
	ErrInvalidOptions ErrorKind = "invalid porcelain diff options"
	// ErrPreconditionFailed indicates a failed operation precondition (such as
	// zero or multiple merge bases under `MergeBase: true` or an unborn `HEAD`
	// when `HEAD` is required for merge-base resolution).
	ErrPreconditionFailed ErrorKind = "porcelain diff precondition failed"
)

// String returns the stable label for k.
func (k ErrorKind) String() string { return string(k) }

// Error implements the error interface so [ErrorKind] constants serve directly
// as `errors.Is` sentinels without mutable global variables.
func (k ErrorKind) Error() string { return string(k) }

// InvalidOptionsError reports invalid porcelain diff or whitespace-check
// options or incompatible option combinations.
type InvalidOptionsError struct {
	Operation string
	Option    string
	Value     string
	Reason    string
	Cause     error
}

// Kind returns [ErrInvalidOptions] when e is non-nil.
func (e *InvalidOptionsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidOptions
}

// Error formats the invalid porcelain diff options error message.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return "<nil>"
	}
	prefix := "porcelain/diff"
	if e.Operation != "" {
		prefix = "porcelain/diff: " + e.Operation
	}
	if e.Option != "" && e.Value != "" {
		if e.Cause != nil {
			return fmt.Sprintf("%s: invalid option %s (%q): %s: %v", prefix, e.Option, e.Value, e.Reason, e.Cause)
		}
		return fmt.Sprintf("%s: invalid option %s (%q): %s", prefix, e.Option, e.Value, e.Reason)
	}
	if e.Option != "" {
		if e.Cause != nil {
			return fmt.Sprintf("%s: invalid option %s: %s: %v", prefix, e.Option, e.Reason, e.Cause)
		}
		return fmt.Sprintf("%s: invalid option %s: %s", prefix, e.Option, e.Reason)
	}
	if e.Cause != nil {
		return fmt.Sprintf("%s: %s: %v", prefix, e.Reason, e.Cause)
	}
	return fmt.Sprintf("%s: %s", prefix, e.Reason)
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

// PreconditionFailedError reports a failed porcelain diff admission check.
type PreconditionFailedError struct {
	Operation string
	Check     string
	Refs      []string
	Reason    string
	Cause     error
}

// Kind returns [ErrPreconditionFailed] when e is non-nil.
func (e *PreconditionFailedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrPreconditionFailed
}

// Error formats the porcelain diff precondition error message.
func (e *PreconditionFailedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("porcelain/diff: %s precondition %s failed: %s", e.Operation, e.Check, e.Reason)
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

// EventKind classifies events emitted by `porcelain/diff`.
type EventKind uint8

const (
	eventKindInvalid EventKind = iota
	// EventNotice reports an actionable non-fatal notice (such as multiple merge
	// bases during symmetric `...` comparison).
	EventNotice
)

// Valid reports whether k is a defined [EventKind].
func (k EventKind) Valid() bool {
	return k == EventNotice
}

// String returns a stable label for k.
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

// EventSink receives ordered execution events from `porcelain/diff` operations.
type EventSink interface {
	OnEvent(ctx context.Context, ev Event)
}

// EventSinkFunc adapts an ordinary function to [EventSink].
type EventSinkFunc func(ctx context.Context, ev Event)

// OnEvent invokes f(ctx, ev) when f is non-nil, panicking on a nil ctx.
func (f EventSinkFunc) OnEvent(ctx context.Context, ev Event) {
	if ctx == nil {
		panic("porcelain/diff: nil context.Context in EventSinkFunc.OnEvent is misuse")
	}
	if f == nil {
		return
	}
	f(ctx, ev)
}

func emitNotice(ctx context.Context, sink EventSink, notices *[]string, op, phase, msg string) {
	if notices != nil {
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
