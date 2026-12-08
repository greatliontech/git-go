package notes

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	objnotes "github.com/greatliontech/git-go/object/notes"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/worktree"
)

// MessagePartKind identifies whether a [MessagePart] supplies literal bytes or
// reuses an existing blob.
type MessagePartKind uint8

const (
	messagePartInvalid MessagePartKind = iota
	// MessagePartLiteral supplies raw message bytes (`-m` / `-F`).
	MessagePartLiteral
	// MessagePartReuseBlob reuses an existing blob object (`-C` / `-c`).
	MessagePartReuseBlob
)

// MessagePart supplies one ordered message item to [Add] or [Append].
type MessagePart struct {
	kind   MessagePartKind
	data   []byte
	blobID object.ID
}

// LiteralBytes constructs a literal-bytes [MessagePart].
func LiteralBytes(data []byte) MessagePart {
	return MessagePart{
		kind: MessagePartLiteral,
		data: bytes.Clone(data),
	}
}

// ReuseBlobID constructs a blob-reuse [MessagePart] referencing blobID.
func ReuseBlobID(blobID object.ID) MessagePart {
	return MessagePart{
		kind:   MessagePartReuseBlob,
		blobID: blobID,
	}
}

// Kind returns the [MessagePartKind] of p.
func (p MessagePart) Kind() MessagePartKind { return p.kind }

// MessageInput configures note message assembly.
type MessageInput struct {
	Parts   []MessagePart
	Options objnotes.MessageOptions
}

// DefaultMessageInput returns [MessageInput] initialized with
// [objnotes.DefaultMessageOptions] (`Separator: "\n"` and
// `StripspaceLiterals`).
func DefaultMessageInput(parts ...MessagePart) MessageInput {
	return MessageInput{
		Parts:   slices.Clone(parts),
		Options: objnotes.DefaultMessageOptions(),
	}
}

// CommitIdentityOptions supplies explicit author, committer, identity resolver,
// clock, reflog history mode, and lifecycle event inputs for notes commits.
type CommitIdentityOptions struct {
	Author           *merge.Actor
	Committer        *merge.Actor
	IdentityResolver merge.IdentityResolver
	Clock            object.Clock
	HistoryMode      reflog.HistoryMode
	Events           EventSink
}

// DefaultCommitIdentityOptions returns [CommitIdentityOptions] with standard
// zero-value defaults (`HistoryAuto`, unset actor/clock overrides).
func DefaultCommitIdentityOptions() CommitIdentityOptions {
	return CommitIdentityOptions{}
}

// RemoveOutcome reports the per-target outcome of [Remove].
type RemoveOutcome struct {
	AnnotatedID object.ID
	Removed     bool
}

// EditResult reports the structured outcome of [Add], [Append], [Copy],
// [CopyBatch], [Remove], or [Prune].
type EditResult struct {
	Outcome        Outcome
	Ref            reference.Name
	OldCommitID    object.ID
	CommitID       object.ID
	TreeID         object.ID
	HistoryMessage string
	ChangedIDs     []object.ID
	RemovedIDs     []object.ID
	RefusedIDs     []object.ID
	MissingIDs     []object.ID
	PrunedIDs      []object.ID
	CopyOutcomes   []objnotes.CopyOutcome
	RemoveOutcomes []RemoveOutcome
	NonNotes       []objnotes.NonNote
	PersistedIDs   []object.ID
	Steps          []PublicationStep
}

func validateCommitIdentityUpfront(op string, idOpts CommitIdentityOptions) error {
	if !idOpts.HistoryMode.Valid() {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "Identity.HistoryMode",
			Reason:    "invalid reflog.HistoryMode",
		}
	}
	if fn, ok := idOpts.IdentityResolver.(merge.IdentityResolverFunc); ok && fn == nil {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "Identity.IdentityResolver",
			Reason:    "nil IdentityResolverFunc",
		}
	}
	return nil
}

func (t Target) resolveMessageInput(ctx context.Context, op string, msg MessageInput) ([]byte, error) {
	if !msg.Options.Stripspace.Valid() {
		return nil, &InvalidOptionsError{
			Operation: op,
			Option:    "Message.Options.Stripspace",
			Reason:    "invalid StripspaceMode",
		}
	}
	items := make([]objnotes.MessageItem, 0, len(msg.Parts))
	for i, part := range msg.Parts {
		switch part.kind {
		case MessagePartLiteral:
			items = append(items, objnotes.LiteralMessage(part.data))
		case MessagePartReuseBlob:
			if !part.blobID.IsSet() || part.blobID.IsNull() || !part.blobID.Format().Valid() {
				return nil, &object.InvalidLookupArgumentError{ID: part.blobID}
			}
			if part.blobID.Format() != t.format {
				return nil, &object.FormatMismatchError{Expected: t.format, Actual: part.blobID.Format(), ID: part.blobID}
			}
			obj, err := t.objs.Object(ctx, part.blobID)
			if err != nil {
				return nil, object.AttachSourceErrorID(part.blobID, err)
			}
			if obj.Kind() != object.KindBlob {
				return nil, &object.UnexpectedObjectTypeError{
					ID:       part.blobID,
					Expected: object.KindBlob,
					Actual:   obj.Kind(),
				}
			}
			items = append(items, objnotes.ReuseBlobMessage(object.BindReader(obj, t.objs).(object.Blob)))
		default:
			return nil, &InvalidOptionsError{
				Operation: op,
				Option:    fmt.Sprintf("Message.Parts[%d]", i),
				Reason:    "uninitialized MessagePart",
			}
		}
	}
	return objnotes.PrepareMessage(ctx, t.format, items, msg.Options)
}

func (t Target) publishNotesTree(
	ctx context.Context,
	notesRef reference.Name,
	nt *objnotes.Tree,
	parentCommit object.Commit,
	oldExpect reference.Expectation,
	oldTipID object.ID,
	commitMsg string,
	idOpts CommitIdentityOptions,
) (object.ID, object.ID, string, []object.ID, []PublicationStep, error) {
	buildRes, err := nt.Build(ctx)
	if err != nil {
		return object.ID{}, object.ID{}, "", nil, nil, err
	}
	rootTree := buildRes.Root
	newObjs := slices.Clone(buildRes.NewObjects)
	if rootTree == nil {
		emptyT, eErr := object.NewTree(ctx, t.format, nil)
		if eErr != nil {
			return object.ID{}, object.ID{}, "", nil, nil, eErr
		}
		rootTree = emptyT
		newObjs = append(newObjs, emptyT)
	}

	var parents []object.Commit
	if parentCommit != nil {
		parents = []object.Commit{parentCommit}
	}

	prepReq := merge.DefaultPrepareCommitRequest()
	prepReq.Format = t.format
	prepReq.Tree = rootTree
	prepReq.Parents = parents
	prepReq.Author = idOpts.Author
	prepReq.Committer = idOpts.Committer
	prepReq.IdentityResolver = idOpts.IdentityResolver
	prepReq.Clock = idOpts.Clock
	prepReq.Message = []byte(commitMsg)
	prepReq.Provenance = merge.ProvenanceMessage
	prepReq.CleanupMode = merge.CleanupVerbatim
	prepReq.AllowEmpty = true
	prepReq.Context = merge.CommitContextOrdinary

	prepared, err := merge.PrepareCommit(ctx, t.objs, prepReq)
	if err != nil {
		return object.ID{}, object.ID{}, "", nil, nil, err
	}

	toPersist := append(newObjs, prepared.Commit)
	var persistedIDs []object.ID
	seen := make(map[object.ID]bool, len(toPersist))
	for _, o := range toPersist {
		if o != nil && !seen[o.ID()] {
			seen[o.ID()] = true
			persistedIDs = append(persistedIDs, o.ID())
		}
	}

	persister, refStore, err := t.requireMutateStores("publish")
	if err != nil {
		return object.ID{}, object.ID{}, "", nil, nil, err
	}
	histMsg := "notes: " + strings.TrimSuffix(commitMsg, "\n")
	if err := persister.Persist(ctx, toPersist...); err != nil {
		return object.ID{}, object.ID{}, "", nil, nil, err
	}
	emitEvent(idOpts.Events, StepPersistObjects, notesRef, prepared.ID(), "persisted notes objects")
	steps := []PublicationStep{{
		Kind:         StepPersistObjects,
		Ref:          notesRef,
		NewID:        prepared.ID(),
		PersistedIDs: slices.Clone(persistedIDs),
	}}

	var logIn opt.Val[reflog.Input]
	updCtx := ctx
	if idOpts.HistoryMode == reflog.HistoryAlways && oldTipID != prepared.ID() {
		logIn = opt.Of(reflog.Input{
			Committer: prepared.Committer,
			Message:   histMsg,
		})
		updCtx = reflog.WithRecordHistory(updCtx)
	}
	updCtx = reflog.WithLogMetadata(updCtx, prepared.Committer, histMsg)
	if t.wt != nil {
		updCtx = worktree.WithOwnUpdate(updCtx, t.wt)
	}
	if _, hasLog := reference.UnwrapAs[reflog.BatchUpdater](refStore); hasLog {
		_, uErr := reflog.Update(updCtx, refStore, reflog.Batch{
			Updates: []reflog.BatchUpdate{{
				Name: notesRef,
				Old:  oldExpect,
				New:  reference.SetDirect(prepared.ID()),
				Log:  logIn,
			}},
		})
		if uErr != nil {
			return object.ID{}, object.ID{}, "", nil, nil, &PartialPublicationError{
				Ref:               notesRef,
				PublishedTreeID:   rootTree.ID(),
				PublishedCommitID: prepared.ID(),
				PersistedIDs:      persistedIDs,
				Cause:             uErr,
			}
		}
	} else {
		_, uErr := refStore.Update(updCtx, reference.Batch{
			Updates: []reference.Update{{
				Name: notesRef,
				Old:  oldExpect,
				New:  reference.SetDirect(prepared.ID()),
			}},
		})
		if uErr != nil {
			return object.ID{}, object.ID{}, "", nil, nil, &PartialPublicationError{
				Ref:               notesRef,
				PublishedTreeID:   rootTree.ID(),
				PublishedCommitID: prepared.ID(),
				PersistedIDs:      persistedIDs,
				Cause:             uErr,
			}
		}
	}

	emitEvent(idOpts.Events, StepUpdateReference, notesRef, prepared.ID(), histMsg)
	steps = append(steps, PublicationStep{
		Kind:           StepUpdateReference,
		Ref:            notesRef,
		OldID:          oldTipID,
		NewID:          prepared.ID(),
		HistoryMessage: histMsg,
	})
	return prepared.ID(), rootTree.ID(), histMsg, persistedIDs, steps, nil
}

// AddRequest configures [Add].
type AddRequest struct {
	Selection  RefSelection
	Object     ObjectSpec
	Message    MessageInput
	Force      bool
	AllowEmpty bool
	Identity   CommitIdentityOptions
}

// DefaultAddRequest returns [AddRequest] initialized with
// [DefaultMessageInput].
func DefaultAddRequest(parts ...MessagePart) AddRequest {
	return AddRequest{
		Message: DefaultMessageInput(parts...),
	}
}

// Add adds or overwrites (when `Force` is true) the note on `req.Object`
// (defaulting to resolved `HEAD`), removing an existing note when the prepared
// message is empty and `AllowEmpty` is false.
func Add(ctx context.Context, target Target, req AddRequest) (EditResult, error) {
	if ctx == nil {
		panic("notes: nil context.Context in Add is misuse")
	}
	if err := target.validateWritable("Add"); err != nil {
		return EditResult{}, err
	}
	if err := validateCommitIdentityUpfront("Add", req.Identity); err != nil {
		return EditResult{}, err
	}
	notesRef, err := ResolveRefName(req.Selection)
	if err != nil {
		return EditResult{}, err
	}
	if err := checkWriteScope("Add", notesRef); err != nil {
		return EditResult{}, err
	}
	if req.Object.ID.IsSet() && req.Object.Revision != "" {
		return EditResult{}, &InvalidOptionsError{
			Operation: "Add",
			Option:    "Object",
			Reason:    "cannot specify both ID and Revision on ObjectSpec",
		}
	}
	if err := ctx.Err(); err != nil {
		return EditResult{}, err
	}

	annotatedID, err := target.resolveObjectSpec(ctx, "Add", "Object", req.Object, true)
	if err != nil {
		return EditResult{}, err
	}
	preparedMsg, err := target.resolveMessageInput(ctx, "Add", req.Message)
	if err != nil {
		return EditResult{}, err
	}
	nt, parent, oldExpect, oldTipID, err := target.loadWriteNotesState(ctx, notesRef)
	if err != nil {
		return EditResult{}, err
	}

	changed, removed, err := nt.Add(ctx, annotatedID, preparedMsg, objnotes.AddOptions{
		Force:      req.Force,
		AllowEmpty: req.AllowEmpty,
	})
	if err != nil {
		if errors.Is(err, objnotes.ErrNoteExists) {
			return EditResult{}, &PreconditionError{
				Operation:   "Add",
				Check:       "note-exists",
				Ref:         notesRef,
				AnnotatedID: annotatedID,
				Reason:      fmt.Sprintf("cannot add note on %s: note already exists (pass Force: true to overwrite)", annotatedID),
				Cause:       err,
			}
		}
		return EditResult{}, err
	}

	// empty message without AllowEmpty marks dirty only when an existing note was
	// actually removed; non-empty (or AllowEmpty) add always requests a commit even
	// when its blob ID equals the previous blob ID!
	dirty := false
	var commitMsg string
	var changedIDs, removedIDs []object.ID
	if len(preparedMsg) == 0 && !req.AllowEmpty {
		if removed {
			dirty = true
			commitMsg = "Notes removed by 'git notes add'\n"
			removedIDs = []object.ID{annotatedID}
		}
	} else {
		_ = changed
		dirty = true
		commitMsg = "Notes added by 'git notes add'\n"
		changedIDs = []object.ID{annotatedID}
	}

	nonNotes, _ := nt.NonNotes(ctx)
	if !dirty {
		return EditResult{
			Outcome:     OutcomeUnchanged,
			Ref:         notesRef,
			OldCommitID: oldTipID,
			CommitID:    oldTipID,
			NonNotes:    nonNotes,
		}, nil
	}

	commitID, treeID, histMsg, persisted, steps, err := target.publishNotesTree(
		ctx, notesRef, nt, parent, oldExpect, oldTipID, commitMsg, req.Identity,
	)
	if err != nil {
		return EditResult{}, err
	}
	return EditResult{
		Outcome:        OutcomeComplete,
		Ref:            notesRef,
		OldCommitID:    oldTipID,
		CommitID:       commitID,
		TreeID:         treeID,
		HistoryMessage: histMsg,
		ChangedIDs:     changedIDs,
		RemovedIDs:     removedIDs,
		NonNotes:       nonNotes,
		PersistedIDs:   persisted,
		Steps:          steps,
	}, nil
}

// AppendRequest configures [Append].
type AppendRequest struct {
	Selection     RefSelection
	Object        ObjectSpec
	Message       MessageInput
	Separator     string
	OmitSeparator bool
	AllowEmpty    bool
	Identity      CommitIdentityOptions
}

// DefaultAppendRequest returns [AppendRequest] initialized with `Separator: "\n"`
// and [DefaultMessageInput].
func DefaultAppendRequest(parts ...MessagePart) AppendRequest {
	return AppendRequest{
		Message:   DefaultMessageInput(parts...),
		Separator: "\n",
	}
}

// Append appends prepared message bytes to any existing note on `req.Object`
// (defaulting to resolved `HEAD`), creating the note if absent and removing it
// when the resulting content is empty and `AllowEmpty` is false.
func Append(ctx context.Context, target Target, req AppendRequest) (EditResult, error) {
	if ctx == nil {
		panic("notes: nil context.Context in Append is misuse")
	}
	if err := target.validateWritable("Append"); err != nil {
		return EditResult{}, err
	}
	if err := validateCommitIdentityUpfront("Append", req.Identity); err != nil {
		return EditResult{}, err
	}
	notesRef, err := ResolveRefName(req.Selection)
	if err != nil {
		return EditResult{}, err
	}
	if err := checkWriteScope("Append", notesRef); err != nil {
		return EditResult{}, err
	}
	if req.Object.ID.IsSet() && req.Object.Revision != "" {
		return EditResult{}, &InvalidOptionsError{
			Operation: "Append",
			Option:    "Object",
			Reason:    "cannot specify both ID and Revision on ObjectSpec",
		}
	}
	if err := ctx.Err(); err != nil {
		return EditResult{}, err
	}

	annotatedID, err := target.resolveObjectSpec(ctx, "Append", "Object", req.Object, true)
	if err != nil {
		return EditResult{}, err
	}
	preparedMsg, err := target.resolveMessageInput(ctx, "Append", req.Message)
	if err != nil {
		return EditResult{}, err
	}
	nt, parent, oldExpect, oldTipID, err := target.loadWriteNotesState(ctx, notesRef)
	if err != nil {
		return EditResult{}, err
	}

	sep := req.Separator
	if req.OmitSeparator {
		sep = ""
	} else if sep == "" {
		sep = "\n"
	} else if !strings.HasSuffix(sep, "\n") {
		sep += "\n"
	}

	_, hadNote, gErr := nt.Get(ctx, annotatedID)
	if gErr != nil {
		return EditResult{}, gErr
	}

	_, removed, err := nt.Append(ctx, annotatedID, preparedMsg, objnotes.AppendOptions{
		AllowEmpty: req.AllowEmpty,
		Separator:  sep,
	})
	if err != nil {
		return EditResult{}, err
	}

	_, hasNoteAfter, gErr := nt.Get(ctx, annotatedID)
	if gErr != nil {
		return EditResult{}, gErr
	}

	dirty := false
	var commitMsg string
	var changedIDs, removedIDs []object.ID
	switch {
	case removed:
		dirty = true
		commitMsg = "Notes removed by 'git notes append'\n"
		removedIDs = []object.ID{annotatedID}
	case hasNoteAfter:
		dirty = true
		commitMsg = "Notes added by 'git notes append'\n"
		changedIDs = []object.ID{annotatedID}
	default:
		_ = hadNote
	}

	nonNotes, _ := nt.NonNotes(ctx)
	if !dirty {
		return EditResult{
			Outcome:     OutcomeUnchanged,
			Ref:         notesRef,
			OldCommitID: oldTipID,
			CommitID:    oldTipID,
			NonNotes:    nonNotes,
		}, nil
	}

	commitID, treeID, histMsg, persisted, steps, err := target.publishNotesTree(
		ctx, notesRef, nt, parent, oldExpect, oldTipID, commitMsg, req.Identity,
	)
	if err != nil {
		return EditResult{}, err
	}
	return EditResult{
		Outcome:        OutcomeComplete,
		Ref:            notesRef,
		OldCommitID:    oldTipID,
		CommitID:       commitID,
		TreeID:         treeID,
		HistoryMessage: histMsg,
		ChangedIDs:     changedIDs,
		RemovedIDs:     removedIDs,
		NonNotes:       nonNotes,
		PersistedIDs:   persisted,
		Steps:          steps,
	}, nil
}

// CopyRequest configures single-pair [Copy].
type CopyRequest struct {
	Selection RefSelection
	From      ObjectSpec
	To        ObjectSpec
	Force     bool
	Identity  CommitIdentityOptions
}

// Copy copies the note from `req.From` (required) onto `req.To` (defaulting to
// resolved `HEAD`), refusing a missing source note or an occupied destination
// without `Force` as [*PreconditionError].
func Copy(ctx context.Context, target Target, req CopyRequest) (EditResult, error) {
	if ctx == nil {
		panic("notes: nil context.Context in Copy is misuse")
	}
	if err := target.validateWritable("Copy"); err != nil {
		return EditResult{}, err
	}
	if err := validateCommitIdentityUpfront("Copy", req.Identity); err != nil {
		return EditResult{}, err
	}
	notesRef, err := ResolveRefName(req.Selection)
	if err != nil {
		return EditResult{}, err
	}
	if err := checkWriteScope("Copy", notesRef); err != nil {
		return EditResult{}, err
	}
	if !req.From.ID.IsSet() && req.From.Revision == "" {
		return EditResult{}, &InvalidOptionsError{
			Operation: "Copy",
			Option:    "From",
			Reason:    "From object ID or Revision is required",
		}
	}
	if err := ctx.Err(); err != nil {
		return EditResult{}, err
	}

	fromID, err := target.resolveObjectSpec(ctx, "Copy", "From", req.From, false)
	if err != nil {
		return EditResult{}, err
	}
	toID, err := target.resolveObjectSpec(ctx, "Copy", "To", req.To, true)
	if err != nil {
		return EditResult{}, err
	}

	nt, parent, oldExpect, oldTipID, err := target.loadWriteNotesState(ctx, notesRef)
	if err != nil {
		return EditResult{}, err
	}

	if err := nt.Copy(ctx, fromID, toID, req.Force); err != nil {
		switch {
		case errors.Is(err, objnotes.ErrNoteExists):
			return EditResult{}, &PreconditionError{
				Operation:   "Copy",
				Check:       "destination-exists",
				Ref:         notesRef,
				AnnotatedID: toID,
				Reason:      fmt.Sprintf("cannot copy note onto %s: destination already has a note", toID),
				Cause:       err,
			}
		case errors.Is(err, objnotes.ErrNoteNotFound):
			return EditResult{}, &PreconditionError{
				Operation:   "Copy",
				Check:       "source-missing",
				Ref:         notesRef,
				AnnotatedID: fromID,
				Reason:      fmt.Sprintf("missing note on source object %s", fromID),
				Cause:       err,
			}
		default:
			return EditResult{}, err
		}
	}

	nonNotes, _ := nt.NonNotes(ctx)
	commitMsg := "Notes added by 'git notes copy'\n"
	commitID, treeID, histMsg, persisted, steps, err := target.publishNotesTree(
		ctx, notesRef, nt, parent, oldExpect, oldTipID, commitMsg, req.Identity,
	)
	if err != nil {
		return EditResult{}, err
	}
	return EditResult{
		Outcome:        OutcomeComplete,
		Ref:            notesRef,
		OldCommitID:    oldTipID,
		CommitID:       commitID,
		TreeID:         treeID,
		HistoryMessage: histMsg,
		ChangedIDs:     []object.ID{toID},
		NonNotes:       nonNotes,
		PersistedIDs:   persisted,
		Steps:          steps,
	}, nil
}

// CopyPairSpec specifies one `(From, To)` pair in [CopyBatchRequest].
type CopyPairSpec struct {
	From ObjectSpec
	To   ObjectSpec
}

// CopyBatchRequest configures [CopyBatch].
type CopyBatchRequest struct {
	Selection RefSelection
	Pairs     []CopyPairSpec
	Force     bool
	Combine   objnotes.CombineFunc
	Identity  CommitIdentityOptions
}

// CopyBatch resolves all `(From, To)` pairs before mutating, applies them in
// slice order on the selected notes reference, and publishes at most one commit
// while returning occupied-destination refusals and applied edits as structured
// per-pair outcomes.
func CopyBatch(ctx context.Context, target Target, req CopyBatchRequest) (EditResult, error) {
	if ctx == nil {
		panic("notes: nil context.Context in CopyBatch is misuse")
	}
	if err := target.validateWritable("CopyBatch"); err != nil {
		return EditResult{}, err
	}
	if err := validateCommitIdentityUpfront("CopyBatch", req.Identity); err != nil {
		return EditResult{}, err
	}
	notesRef, err := ResolveRefName(req.Selection)
	if err != nil {
		return EditResult{}, err
	}
	if err := checkWriteScope("CopyBatch", notesRef); err != nil {
		return EditResult{}, err
	}
	for i, p := range req.Pairs {
		if (!p.From.ID.IsSet() && p.From.Revision == "") || (!p.To.ID.IsSet() && p.To.Revision == "") {
			return EditResult{}, &InvalidOptionsError{
				Operation: "CopyBatch",
				Option:    fmt.Sprintf("Pairs[%d]", i),
				Reason:    "both From and To must be specified",
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return EditResult{}, err
	}

	resolvedPairs := make([]objnotes.CopyPair, len(req.Pairs))
	for i, p := range req.Pairs {
		fromID, fErr := target.resolveObjectSpec(ctx, "CopyBatch", fmt.Sprintf("Pairs[%d].From", i), p.From, false)
		if fErr != nil {
			return EditResult{}, fErr
		}
		toID, tErr := target.resolveObjectSpec(ctx, "CopyBatch", fmt.Sprintf("Pairs[%d].To", i), p.To, false)
		if tErr != nil {
			return EditResult{}, tErr
		}
		resolvedPairs[i] = objnotes.CopyPair{From: fromID, To: toID}
	}

	nt, parent, oldExpect, oldTipID, err := target.loadWriteNotesState(ctx, notesRef)
	if err != nil {
		return EditResult{}, err
	}

	var outcomes []objnotes.CopyOutcome
	var dirty bool
	var changedIDs, removedIDs, refusedIDs []object.ID

	if req.Combine != nil {
		// Explicit rewrite-copy mode (`--for-rewrite` / custom combine):
		dirty, err = nt.Rewrite(ctx, resolvedPairs, req.Combine)
		if err != nil {
			return EditResult{}, err
		}
		for _, rp := range resolvedPairs {
			if dirty {
				changedIDs = append(changedIDs, rp.To)
			}
		}
	} else {
		outcomes, dirty, err = nt.CopyBatch(ctx, resolvedPairs, req.Force)
		if err != nil {
			return EditResult{}, err
		}
		for _, oc := range outcomes {
			switch oc.Status {
			case objnotes.CopyApplied:
				changedIDs = append(changedIDs, oc.To)
			case objnotes.CopyRemovedDestination:
				removedIDs = append(removedIDs, oc.To)
			case objnotes.CopyRefusedExists:
				refusedIDs = append(refusedIDs, oc.To)
			}
		}
	}

	nonNotes, _ := nt.NonNotes(ctx)
	if !dirty {
		return EditResult{
			Outcome:      OutcomeUnchanged,
			Ref:          notesRef,
			OldCommitID:  oldTipID,
			CommitID:     oldTipID,
			RefusedIDs:   refusedIDs,
			CopyOutcomes: outcomes,
			NonNotes:     nonNotes,
		}, nil
	}

	commitMsg := "Notes added by 'git notes copy'\n"
	commitID, treeID, histMsg, persisted, steps, err := target.publishNotesTree(
		ctx, notesRef, nt, parent, oldExpect, oldTipID, commitMsg, req.Identity,
	)
	if err != nil {
		return EditResult{}, err
	}
	return EditResult{
		Outcome:        OutcomeComplete,
		Ref:            notesRef,
		OldCommitID:    oldTipID,
		CommitID:       commitID,
		TreeID:         treeID,
		HistoryMessage: histMsg,
		ChangedIDs:     changedIDs,
		RemovedIDs:     removedIDs,
		RefusedIDs:     refusedIDs,
		CopyOutcomes:   outcomes,
		NonNotes:       nonNotes,
		PersistedIDs:   persisted,
		Steps:          steps,
	}, nil
}

// RemoveRequest configures [Remove].
type RemoveRequest struct {
	Selection     RefSelection
	Objects       []ObjectSpec
	IgnoreMissing bool
	Identity      CommitIdentityOptions
}

// Remove deletes annotations for `req.Objects` (defaulting to single resolved
// `HEAD` when `Objects` is empty), refusing missing notes as
// [*PreconditionError] before publication unless `IgnoreMissing` is true.
func Remove(ctx context.Context, target Target, req RemoveRequest) (EditResult, error) {
	if ctx == nil {
		panic("notes: nil context.Context in Remove is misuse")
	}
	if err := target.validateWritable("Remove"); err != nil {
		return EditResult{}, err
	}
	if err := validateCommitIdentityUpfront("Remove", req.Identity); err != nil {
		return EditResult{}, err
	}
	notesRef, err := ResolveRefName(req.Selection)
	if err != nil {
		return EditResult{}, err
	}
	if err := checkWriteScope("Remove", notesRef); err != nil {
		return EditResult{}, err
	}
	specs := req.Objects
	if len(specs) == 0 {
		specs = []ObjectSpec{{}}
	}
	for i, sp := range specs {
		if sp.ID.IsSet() && sp.Revision != "" {
			return EditResult{}, &InvalidOptionsError{
				Operation: "Remove",
				Option:    fmt.Sprintf("Objects[%d]", i),
				Reason:    "cannot specify both ID and Revision on ObjectSpec",
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return EditResult{}, err
	}

	resolvedIDs := make([]object.ID, len(specs))
	for i, sp := range specs {
		id, rErr := target.resolveObjectSpec(ctx, "Remove", fmt.Sprintf("Objects[%d]", i), sp, true)
		if rErr != nil {
			return EditResult{}, rErr
		}
		resolvedIDs[i] = id
	}

	nt, parent, oldExpect, oldTipID, err := target.loadWriteNotesState(ctx, notesRef)
	if err != nil {
		return EditResult{}, err
	}

	var removedIDs, missingIDs []object.ID
	removeOutcomes := make([]RemoveOutcome, 0, len(resolvedIDs))
	var firstMissingErr error
	for _, id := range resolvedIDs {
		removed, rErr := nt.Remove(ctx, id, req.IgnoreMissing)
		if rErr != nil {
			if errors.Is(rErr, objnotes.ErrNoteNotFound) {
				missingIDs = append(missingIDs, id)
				removeOutcomes = append(removeOutcomes, RemoveOutcome{AnnotatedID: id, Removed: false})
				if firstMissingErr == nil {
					firstMissingErr = rErr
				}
				continue
			}
			return EditResult{}, rErr
		}
		if removed {
			removedIDs = append(removedIDs, id)
			removeOutcomes = append(removeOutcomes, RemoveOutcome{AnnotatedID: id, Removed: true})
		} else {
			missingIDs = append(missingIDs, id)
			removeOutcomes = append(removeOutcomes, RemoveOutcome{AnnotatedID: id, Removed: false})
		}
	}

	if firstMissingErr != nil {
		return EditResult{
			Ref:            notesRef,
			OldCommitID:    oldTipID,
			MissingIDs:     missingIDs,
			RemoveOutcomes: removeOutcomes,
		}, &PreconditionError{
			Operation:   "Remove",
			Check:       "note-missing",
			Ref:         notesRef,
			AnnotatedID: missingIDs[0],
			Reason:      fmt.Sprintf("object %s has no note", missingIDs[0]),
			Cause:       firstMissingErr,
		}
	}

	nonNotes, _ := nt.NonNotes(ctx)
	if len(removedIDs) == 0 {
		return EditResult{
			Outcome:        OutcomeUnchanged,
			Ref:            notesRef,
			OldCommitID:    oldTipID,
			CommitID:       oldTipID,
			MissingIDs:     missingIDs,
			RemoveOutcomes: removeOutcomes,
			NonNotes:       nonNotes,
		}, nil
	}

	commitMsg := "Notes removed by 'git notes remove'\n"
	commitID, treeID, histMsg, persisted, steps, err := target.publishNotesTree(
		ctx, notesRef, nt, parent, oldExpect, oldTipID, commitMsg, req.Identity,
	)
	if err != nil {
		return EditResult{}, err
	}
	return EditResult{
		Outcome:        OutcomeComplete,
		Ref:            notesRef,
		OldCommitID:    oldTipID,
		CommitID:       commitID,
		TreeID:         treeID,
		HistoryMessage: histMsg,
		RemovedIDs:     removedIDs,
		MissingIDs:     missingIDs,
		RemoveOutcomes: removeOutcomes,
		NonNotes:       nonNotes,
		PersistedIDs:   persisted,
		Steps:          steps,
	}, nil
}

// PruneRequest configures [Prune].
type PruneRequest struct {
	Selection            RefSelection
	DryRun               bool
	AllowAuthorizedFetch bool
	Identity             CommitIdentityOptions
}

type pruneExistenceChecker struct {
	objs       object.Reader
	promised   map[object.ID]object.ID
	allowFetch bool
}

func (c pruneExistenceChecker) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	checkCtx := ctx
	if !c.allowFetch {
		checkCtx = promisor.WithoutFetch(ctx)
	}
	if chk, ok := object.UnwrapAs[object.Checker](c.objs); ok {
		held, err := chk.Has(checkCtx, id)
		if err != nil {
			if errors.Is(err, promisor.ErrPromised) {
				return true, nil
			}
			return false, err
		}
		if held {
			return true, nil
		}
		if !c.allowFetch {
			if _, isPromised := c.promised[id]; isPromised {
				return true, nil
			}
			return false, nil
		}
	}
	_, err := c.objs.Object(checkCtx, id)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, promisor.ErrPromised) {
		return true, nil
	}
	if errors.Is(err, object.ErrNotFound) {
		if !c.allowFetch {
			if _, isPromised := c.promised[id]; isPromised {
				return true, nil
			}
		}
		return false, nil
	}
	return false, err
}

// Prune removes notes whose annotated objects do not exist in `target`'s object
// source while retaining held unreachable objects and promised objects absent
// without authorized fetch.
func Prune(ctx context.Context, target Target, req PruneRequest) (EditResult, error) {
	if ctx == nil {
		panic("notes: nil context.Context in Prune is misuse")
	}
	if req.DryRun {
		if err := target.validateReadable("Prune"); err != nil {
			return EditResult{}, err
		}
	} else {
		if err := target.validateWritable("Prune"); err != nil {
			return EditResult{}, err
		}
	}
	if err := validateCommitIdentityUpfront("Prune", req.Identity); err != nil {
		return EditResult{}, err
	}
	notesRef, err := ResolveRefName(req.Selection)
	if err != nil {
		return EditResult{}, err
	}
	if !req.DryRun {
		if err := checkWriteScope("Prune", notesRef); err != nil {
			return EditResult{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return EditResult{}, err
	}

	promisedMap, err := promisor.PromisedIDMap(ctx, target.objs)
	if err != nil {
		return EditResult{}, err
	}
	checker := pruneExistenceChecker{
		objs:       target.objs,
		promised:   promisedMap,
		allowFetch: req.AllowAuthorizedFetch,
	}

	if req.DryRun {
		nt, refTipID, lErr := target.loadReadNotesTree(ctx, notesRef)
		if lErr != nil {
			return EditResult{}, lErr
		}
		pruned, pErr := nt.Prune(ctx, checker, true)
		if pErr != nil {
			return EditResult{}, pErr
		}
		return EditResult{
			Outcome:     OutcomeDryRun,
			Ref:         notesRef,
			OldCommitID: refTipID,
			CommitID:    refTipID,
			PrunedIDs:   pruned,
		}, nil
	}

	nt, parent, oldExpect, oldTipID, err := target.loadWriteNotesState(ctx, notesRef)
	if err != nil {
		return EditResult{}, err
	}
	pruned, err := nt.Prune(ctx, checker, false)
	if err != nil {
		return EditResult{}, err
	}
	nonNotes, _ := nt.NonNotes(ctx)
	if len(pruned) == 0 {
		return EditResult{
			Outcome:     OutcomeUnchanged,
			Ref:         notesRef,
			OldCommitID: oldTipID,
			CommitID:    oldTipID,
			NonNotes:    nonNotes,
		}, nil
	}

	commitMsg := "Notes removed by 'git notes prune'\n"
	commitID, treeID, histMsg, persisted, steps, err := target.publishNotesTree(
		ctx, notesRef, nt, parent, oldExpect, oldTipID, commitMsg, req.Identity,
	)
	if err != nil {
		return EditResult{}, err
	}
	return EditResult{
		Outcome:        OutcomeComplete,
		Ref:            notesRef,
		OldCommitID:    oldTipID,
		CommitID:       commitID,
		TreeID:         treeID,
		HistoryMessage: histMsg,
		RemovedIDs:     pruned,
		PrunedIDs:      pruned,
		NonNotes:       nonNotes,
		PersistedIDs:   persisted,
		Steps:          steps,
	}, nil
}

// RewriteCause selects the commit and history message template used by
// [Rewrite].
type RewriteCause string

const (
	// RewriteCauseAmend emits `Notes added by 'git commit --amend'`.
	RewriteCauseAmend RewriteCause = "amend"
	// RewriteCauseRebase emits `Notes added by 'git rebase'`.
	RewriteCauseRebase RewriteCause = "rebase"
	// RewriteCauseNotesCopy emits `Notes added by 'git notes copy'`.
	RewriteCauseNotesCopy RewriteCause = "copy"
)

// Valid reports whether c is a defined [RewriteCause].
func (c RewriteCause) Valid() bool {
	switch c {
	case RewriteCauseAmend, RewriteCauseRebase, RewriteCauseNotesCopy:
		return true
	default:
		return false
	}
}

func (c RewriteCause) commitMessage() string {
	switch c {
	case RewriteCauseAmend:
		return "Notes added by 'git commit --amend'\n"
	case RewriteCauseRebase:
		return "Notes added by 'git rebase'\n"
	default:
		return "Notes added by 'git notes copy'\n"
	}
}

// RewriteRequest configures [Rewrite] across one or more `refs/notes/*`
// references.
type RewriteRequest struct {
	Enabled  bool
	Refs     []reference.Name
	Combine  objnotes.CombineFunc
	Cause    RewriteCause
	Pairs    []objnotes.CopyPair
	Identity CommitIdentityOptions
}

// DefaultRewriteRequest returns [RewriteRequest] with `Enabled: true`,
// `Combine: objnotes.CombineConcatenate`, and `Cause: RewriteCauseRebase`.
func DefaultRewriteRequest() RewriteRequest {
	return RewriteRequest{
		Enabled: true,
		Combine: objnotes.CombineConcatenate,
		Cause:   RewriteCauseRebase,
	}
}

// RewriteRefOutcome reports the per-reference result of [Rewrite].
type RewriteRefOutcome struct {
	Ref            reference.Name
	Dirty          bool
	OldCommitID    object.ID
	CommitID       object.ID
	TreeID         object.ID
	HistoryMessage string
	PersistedIDs   []object.ID
}

// RewriteResult holds the aggregate result of [Rewrite].
type RewriteResult struct {
	Outcome     Outcome
	RefOutcomes []RewriteRefOutcome
	Steps       []PublicationStep
}

// Rewrite copies notes across `req.Refs` for each `(From, To)` pair in
// `req.Pairs`, publishing at most one commit per dirty notes reference.
func Rewrite(ctx context.Context, target Target, req RewriteRequest) (RewriteResult, error) {
	if ctx == nil {
		panic("notes: nil context.Context in Rewrite is misuse")
	}
	if !req.Cause.Valid() {
		return RewriteResult{}, &InvalidOptionsError{
			Operation: "Rewrite",
			Option:    "Cause",
			Value:     string(req.Cause),
			Reason:    "Cause must be amend, rebase, or copy",
		}
	}
	if err := validateCommitIdentityUpfront("Rewrite", req.Identity); err != nil {
		return RewriteResult{}, err
	}
	if !req.Enabled || len(req.Refs) == 0 || len(req.Pairs) == 0 {
		if err := ctx.Err(); err != nil {
			return RewriteResult{}, err
		}
		return RewriteResult{Outcome: OutcomeUnchanged}, nil
	}
	if err := target.validateWritable("Rewrite"); err != nil {
		return RewriteResult{}, err
	}
	for _, r := range req.Refs {
		if err := checkWriteScope("Rewrite", r); err != nil {
			return RewriteResult{}, err
		}
	}
	for i, p := range req.Pairs {
		if !p.From.IsSet() || p.From.IsNull() || !p.From.Format().Valid() {
			return RewriteResult{}, &object.InvalidLookupArgumentError{ID: p.From}
		}
		if !p.To.IsSet() || p.To.IsNull() || !p.To.Format().Valid() {
			return RewriteResult{}, &object.InvalidLookupArgumentError{ID: p.To}
		}
		if p.From.Format() != target.format {
			return RewriteResult{}, &object.FormatMismatchError{Expected: target.format, Actual: p.From.Format(), ID: p.From}
		}
		if p.To.Format() != target.format {
			return RewriteResult{}, &object.FormatMismatchError{Expected: target.format, Actual: p.To.Format(), ID: p.To}
		}
		_ = i
	}
	if err := ctx.Err(); err != nil {
		return RewriteResult{}, err
	}

	combineFn := req.Combine
	if combineFn == nil {
		combineFn = objnotes.CombineConcatenate
	}
	commitMsg := req.Cause.commitMessage()

	var out RewriteResult
	anyDirty := false
	seenRefs := make(map[reference.Name]bool, len(req.Refs))
	for _, notesRef := range req.Refs {
		if seenRefs[notesRef] {
			continue
		}
		seenRefs[notesRef] = true

		nt, parent, oldExpect, oldTipID, err := target.loadWriteNotesState(ctx, notesRef)
		if err != nil {
			return RewriteResult{}, err
		}
		dirty, err := nt.Rewrite(ctx, req.Pairs, combineFn)
		if err != nil {
			return RewriteResult{}, err
		}
		if !dirty {
			out.RefOutcomes = append(out.RefOutcomes, RewriteRefOutcome{
				Ref:         notesRef,
				Dirty:       false,
				OldCommitID: oldTipID,
				CommitID:    oldTipID,
			})
			continue
		}
		anyDirty = true
		commitID, treeID, histMsg, persisted, steps, err := target.publishNotesTree(
			ctx, notesRef, nt, parent, oldExpect, oldTipID, commitMsg, req.Identity,
		)
		if err != nil {
			return RewriteResult{}, err
		}
		out.RefOutcomes = append(out.RefOutcomes, RewriteRefOutcome{
			Ref:            notesRef,
			Dirty:          true,
			OldCommitID:    oldTipID,
			CommitID:       commitID,
			TreeID:         treeID,
			HistoryMessage: histMsg,
			PersistedIDs:   persisted,
		})
		out.Steps = append(out.Steps, steps...)
	}

	if anyDirty {
		out.Outcome = OutcomeComplete
	} else {
		out.Outcome = OutcomeUnchanged
	}
	return out, nil
}
