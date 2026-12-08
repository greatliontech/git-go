package notes

import (
	"bytes"
	"context"

	"github.com/greatliontech/git-go/object"
	objnotes "github.com/greatliontech/git-go/object/notes"
	"github.com/greatliontech/git-go/reference"
)

// GetRefOptions configures [GetRef].
type GetRefOptions struct {
	Selection RefSelection
}

// DefaultGetRefOptions returns [GetRefOptions] selecting the default notes
// reference (`refs/notes/commits`).
func DefaultGetRefOptions() GetRefOptions {
	return GetRefOptions{}
}

// GetRef returns the resolved full notes [reference.Name] without reading or
// mutating storage.
func GetRef(ctx context.Context, opts GetRefOptions) (reference.Name, error) {
	if ctx == nil {
		panic("notes: nil context.Context in GetRef is misuse")
	}
	name, err := ResolveRefName(opts.Selection)
	if err != nil {
		return reference.Name{}, err
	}
	if err := ctx.Err(); err != nil {
		return reference.Name{}, err
	}
	return name, nil
}

// ShowRequest configures [Show].
type ShowRequest struct {
	Selection RefSelection
	Object    ObjectSpec
}

// ShowResult holds the read-only outcome of [Show].
type ShowResult struct {
	Outcome     Outcome
	Ref         reference.Name
	RefCommitID object.ID
	AnnotatedID object.ID
	NoteID      object.ID
	Found       bool
	Content     []byte
}

// Show inspects the note attached to `req.Object` (defaulting to resolved
// `HEAD`), returning [OutcomeAbsentNote] with `Found == false` when the target
// object has no note.
func Show(ctx context.Context, target Target, req ShowRequest) (ShowResult, error) {
	if ctx == nil {
		panic("notes: nil context.Context in Show is misuse")
	}
	if err := target.validateReadable("Show"); err != nil {
		return ShowResult{}, err
	}
	notesRef, err := ResolveRefName(req.Selection)
	if err != nil {
		return ShowResult{}, err
	}
	if req.Object.ID.IsSet() && req.Object.Revision != "" {
		return ShowResult{}, &InvalidOptionsError{
			Operation: "Show",
			Option:    "Object",
			Reason:    "cannot specify both ID and Revision on ObjectSpec",
		}
	}
	if err := ctx.Err(); err != nil {
		return ShowResult{}, err
	}

	annotatedID, err := target.resolveObjectSpec(ctx, "Show", "Object", req.Object, true)
	if err != nil {
		return ShowResult{}, err
	}
	nt, refTipID, err := target.loadReadNotesTree(ctx, notesRef)
	if err != nil {
		return ShowResult{}, err
	}
	blob, ok, err := nt.Get(ctx, annotatedID)
	if err != nil {
		return ShowResult{}, err
	}
	if !ok || blob == nil {
		return ShowResult{
			Outcome:     OutcomeAbsentNote,
			Ref:         notesRef,
			RefCommitID: refTipID,
			AnnotatedID: annotatedID,
			Found:       false,
		}, nil
	}
	data, err := object.ReadAll(ctx, blob)
	if err != nil {
		return ShowResult{}, err
	}
	return ShowResult{
		Outcome:     OutcomeComplete,
		Ref:         notesRef,
		RefCommitID: refTipID,
		AnnotatedID: annotatedID,
		NoteID:      blob.ID(),
		Found:       true,
		Content:     bytes.Clone(data),
	}, nil
}

// ListRequest configures [List]. When Object has neither ID nor Revision set,
// List returns all notes in ascending AnnotatedID order; otherwise it inspects
// only Object.
type ListRequest struct {
	Selection RefSelection
	Object    ObjectSpec
}

// ListResult holds the read-only outcome of [List].
type ListResult struct {
	Outcome     Outcome
	Ref         reference.Name
	RefCommitID object.ID
	Entries     []objnotes.Entry
	NonNotes    []objnotes.NonNote
}

// List returns either all `(NoteID, AnnotatedID)` pairs in ascending
// `AnnotatedID` order when `req.Object` is zero, or the single pair for
// `req.Object` (`OutcomeAbsentNote` when absent), without writes.
func List(ctx context.Context, target Target, req ListRequest) (ListResult, error) {
	if ctx == nil {
		panic("notes: nil context.Context in List is misuse")
	}
	if err := target.validateReadable("List"); err != nil {
		return ListResult{}, err
	}
	notesRef, err := ResolveRefName(req.Selection)
	if err != nil {
		return ListResult{}, err
	}
	hasTarget := req.Object.ID.IsSet() || req.Object.Revision != ""
	if req.Object.ID.IsSet() && req.Object.Revision != "" {
		return ListResult{}, &InvalidOptionsError{
			Operation: "List",
			Option:    "Object",
			Reason:    "cannot specify both ID and Revision on ObjectSpec",
		}
	}
	if err := ctx.Err(); err != nil {
		return ListResult{}, err
	}

	nt, refTipID, err := target.loadReadNotesTree(ctx, notesRef)
	if err != nil {
		return ListResult{}, err
	}

	if hasTarget {
		annotatedID, rErr := target.resolveObjectSpec(ctx, "List", "Object", req.Object, false)
		if rErr != nil {
			return ListResult{}, rErr
		}
		blob, ok, gErr := nt.Get(ctx, annotatedID)
		if gErr != nil {
			return ListResult{}, gErr
		}
		if !ok || blob == nil {
			return ListResult{
				Outcome:     OutcomeAbsentNote,
				Ref:         notesRef,
				RefCommitID: refTipID,
			}, nil
		}
		return ListResult{
			Outcome:     OutcomeComplete,
			Ref:         notesRef,
			RefCommitID: refTipID,
			Entries: []objnotes.Entry{{
				AnnotatedID: annotatedID,
				NoteID:      blob.ID(),
			}},
		}, nil
	}

	entries, err := nt.List(ctx)
	if err != nil {
		return ListResult{}, err
	}
	nonNotes, err := nt.NonNotes(ctx)
	if err != nil {
		return ListResult{}, err
	}
	return ListResult{
		Outcome:     OutcomeComplete,
		Ref:         notesRef,
		RefCommitID: refTipID,
		Entries:     entries,
		NonNotes:    nonNotes,
	}, nil
}
