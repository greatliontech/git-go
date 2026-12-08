// Package notes implements Git's object-annotation tree codec, policy-driven
// fanout layout, lazy untouched fanout-subtree reuse, non-note entry retention,
// note message preparation, and fanout-independent keyed 3-way notes merging
// over object.Format, object.Tree, and object.Blob.
//
// All operations are pure Tier 1 primitives free of ambient configuration,
// environment variables, reference stores, or filesystem state. Reference
// resolution, commit history construction, and .git/NOTES_MERGE_* worktree
// state-file orchestration belong to higher tiers.
package notes

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
)

const panicNilContext = "object/notes: nil context.Context is misuse"

// ErrorKind classifies domain errors originating in the notes package.
type ErrorKind string

// Error returns the sentinel error string.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrNoteExists matches [*NoteExistsError].
	ErrNoteExists ErrorKind = "object/notes: note already exists"
	// ErrNoteNotFound matches [*NoteNotFoundError].
	ErrNoteNotFound ErrorKind = "object/notes: note not found"
	// ErrUnknownMergeStrategy matches [*UnknownMergeStrategyError].
	ErrUnknownMergeStrategy ErrorKind = "object/notes: unknown merge strategy"
	// ErrIncompleteResolution matches [*IncompleteResolutionError].
	ErrIncompleteResolution ErrorKind = "object/notes: incomplete merge resolution"
	// ErrInvalidOptions matches [*InvalidOptionsError].
	ErrInvalidOptions ErrorKind = "object/notes: invalid options"
)

// NoteExistsError reports an attempt to add or copy a note onto an annotated
// object that already carries a note when overwrite is not enabled.
type NoteExistsError struct {
	AnnotatedID    object.ID
	ExistingNoteID object.ID
}

// Error formats the duplicate note error message.
func (e *NoteExistsError) Error() string {
	if e == nil {
		return string(ErrNoteExists)
	}
	return fmt.Sprintf("object/notes: object %s already has note %s", e.AnnotatedID, e.ExistingNoteID)
}

// Is reports whether target matches [ErrNoteExists].
func (e *NoteExistsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrNoteExists
}

// NoteNotFoundError reports an attempt to remove or copy from an annotated
// object that has no note when missing-note tolerance is not enabled.
type NoteNotFoundError struct {
	AnnotatedID object.ID
}

// Error formats the missing note error message.
func (e *NoteNotFoundError) Error() string {
	if e == nil {
		return string(ErrNoteNotFound)
	}
	return fmt.Sprintf("object/notes: no note found for object %s", e.AnnotatedID)
}

// Is reports whether target matches [ErrNoteNotFound].
func (e *NoteNotFoundError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrNoteNotFound
}

// UnknownMergeStrategyError reports an unrecognized notes merge strategy name
// or enum value.
type UnknownMergeStrategyError struct {
	Strategy string
}

// Error formats the unrecognized merge strategy error message.
func (e *UnknownMergeStrategyError) Error() string {
	if e == nil {
		return string(ErrUnknownMergeStrategy)
	}
	return fmt.Sprintf("object/notes: unknown merge strategy %q", e.Strategy)
}

// Is reports whether target matches [ErrUnknownMergeStrategy].
func (e *UnknownMergeStrategyError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrUnknownMergeStrategy
}

// IncompleteResolutionError reports an in-process merge completion call whose
// resolution map omits one or more conflicted notes or non-note paths.
type IncompleteResolutionError struct {
	MissingNotes    []object.ID
	MissingNonNotes []string
}

// Error formats the incomplete merge resolution error message.
func (e *IncompleteResolutionError) Error() string {
	if e == nil {
		return string(ErrIncompleteResolution)
	}
	return fmt.Sprintf(
		"object/notes: incomplete merge resolution (%d unresolved note(s), %d unresolved non-note path(s))",
		len(e.MissingNotes), len(e.MissingNonNotes),
	)
}

// Is reports whether target matches [ErrIncompleteResolution].
func (e *IncompleteResolutionError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrIncompleteResolution
}

// InvalidOptionsError reports invalid caller options, message items, or
// conflict-resolution inputs.
type InvalidOptionsError struct {
	Field  string
	Reason string
}

// Error formats the invalid notes options error message.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return string(ErrInvalidOptions)
	}
	if e.Field != "" {
		return fmt.Sprintf("object/notes: invalid %s: %s", e.Field, e.Reason)
	}
	return fmt.Sprintf("object/notes: invalid options: %s", e.Reason)
}

// Is reports whether target matches [ErrInvalidOptions].
func (e *InvalidOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidOptions
}

func assertContext(ctx context.Context) {
	if ctx == nil {
		panic(panicNilContext)
	}
}

func checkContext(ctx context.Context) error {
	assertContext(ctx)
	return ctx.Err()
}
