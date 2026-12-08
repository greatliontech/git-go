package notes

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/merge/statefiles"
	mergetext "github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/git-go/object"
	objnotes "github.com/greatliontech/git-go/object/notes"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/revparse"
	"github.com/greatliontech/git-go/worktree"
)

// PendingMerge captures an unfinalized conflicted notes merge for inspection or
// in-process continuation via [MergeResolve].
type PendingMerge struct {
	LocalRef        reference.Name
	RemoteSpelling  string
	Parents         []object.Commit
	OldExpectation  reference.Expectation
	OldCommitID     object.ID
	PartialCommitID object.ID
	ProposedMessage string
	MergeResult     *objnotes.MergeResult
	StateInstalled  bool
}

// MergeStrategy selects how conflicting per-object note additions and edits are
// resolved during [Merge].
//
// Zero ([MergeStrategyUnset]) defaults to [MergeStrategyManual].
type MergeStrategy uint8

const (
	// MergeStrategyUnset defers strategy selection to [MergeStrategyManual].
	MergeStrategyUnset MergeStrategy = iota
	// MergeStrategyManual leaves conflicting per-object notes unresolved for manual resolution.
	MergeStrategyManual
	// MergeStrategyOurs resolves conflicting per-object notes in favor of the local side.
	MergeStrategyOurs
	// MergeStrategyTheirs resolves conflicting per-object notes in favor of the remote side.
	MergeStrategyTheirs
	// MergeStrategyUnion resolves conflicting per-object notes by concatenating lines from both sides.
	MergeStrategyUnion
	// MergeStrategyCatSortUniq resolves conflicting per-object notes by concatenating, sorting, and deduplicating lines.
	MergeStrategyCatSortUniq
)

// Valid reports whether s is [MergeStrategyUnset] or a defined strategy.
func (s MergeStrategy) Valid() bool {
	return s <= MergeStrategyCatSortUniq
}

// String returns the canonical strategy name (`""` for [MergeStrategyUnset]).
func (s MergeStrategy) String() string {
	switch s {
	case MergeStrategyUnset:
		return ""
	case MergeStrategyManual:
		return "manual"
	case MergeStrategyOurs:
		return "ours"
	case MergeStrategyTheirs:
		return "theirs"
	case MergeStrategyUnion:
		return "union"
	case MergeStrategyCatSortUniq:
		return "cat_sort_uniq"
	default:
		return fmt.Sprintf("MergeStrategy(%d)", uint8(s))
	}
}

// ParseMergeStrategy parses a canonical notes merge strategy name
// (`"manual"`, `"ours"`, `"theirs"`, `"union"`, `"cat_sort_uniq"`).
func ParseMergeStrategy(name string) (MergeStrategy, bool) {
	switch name {
	case "manual":
		return MergeStrategyManual, true
	case "ours":
		return MergeStrategyOurs, true
	case "theirs":
		return MergeStrategyTheirs, true
	case "union":
		return MergeStrategyUnion, true
	case "cat_sort_uniq":
		return MergeStrategyCatSortUniq, true
	default:
		return 0, false
	}
}

// MergeStrategyFromCore converts a core [objnotes.MergeStrategy] to a porcelain
// [MergeStrategy].
func MergeStrategyFromCore(s objnotes.MergeStrategy) (MergeStrategy, bool) {
	switch s {
	case objnotes.StrategyManual:
		return MergeStrategyManual, true
	case objnotes.StrategyOurs:
		return MergeStrategyOurs, true
	case objnotes.StrategyTheirs:
		return MergeStrategyTheirs, true
	case objnotes.StrategyUnion:
		return MergeStrategyUnion, true
	case objnotes.StrategyCatSortUniq:
		return MergeStrategyCatSortUniq, true
	default:
		return 0, false
	}
}

// Core returns the core [objnotes.MergeStrategy] for s, mapping
// [MergeStrategyUnset] to [objnotes.StrategyManual].
func (s MergeStrategy) Core() (objnotes.MergeStrategy, bool) {
	switch s {
	case MergeStrategyUnset, MergeStrategyManual:
		return objnotes.StrategyManual, true
	case MergeStrategyOurs:
		return objnotes.StrategyOurs, true
	case MergeStrategyTheirs:
		return objnotes.StrategyTheirs, true
	case MergeStrategyUnion:
		return objnotes.StrategyUnion, true
	case MergeStrategyCatSortUniq:
		return objnotes.StrategyCatSortUniq, true
	default:
		return 0, false
	}
}

// MergeRequest configures [Merge].
type MergeRequest struct {
	Selection     RefSelection
	RemoteRef     reference.Name
	Remote        string
	RemoteCommit  object.ID
	Strategy      MergeStrategy
	Content       mergetext.Options
	LockWaitBound time.Duration
	Identity      CommitIdentityOptions
}

// DefaultMergeRequest returns [MergeRequest] initialized with
// [MergeStrategyManual] and [mergetext.DefaultOptions].
func DefaultMergeRequest(remote string) MergeRequest {
	return MergeRequest{
		Remote:   remote,
		Strategy: MergeStrategyManual,
		Content:  mergetext.DefaultOptions(),
	}
}

// MergeOutcome reports the completed, trivial, or stopped-conflict result of
// [Merge], [MergeFinalize], or [MergeResolve].
type MergeOutcome struct {
	Outcome           Outcome
	LocalRef          reference.Name
	RemoteSpelling    string
	FastForward       bool
	UpToDate          bool
	OldCommitID       object.ID
	CommitID          object.ID
	PartialCommitID   object.ID
	TreeID            object.ID
	SelectedMergeBase object.ID
	MergeBases        []object.ID
	Parents           []object.ID
	ProposedMessage   string
	HistoryMessage    string
	NoteConflicts     []objnotes.NoteConflict
	NonNoteConflicts  []objnotes.NonNoteConflict
	NonNotes          []objnotes.NonNote
	Pending           *PendingMerge
	PersistedIDs      []object.ID
	Steps             []PublicationStep
}

// MergeFinalizeOptions configures [MergeFinalize].
type MergeFinalizeOptions struct {
	Identity      CommitIdentityOptions
	LockWaitBound time.Duration
}

// DefaultMergeFinalizeOptions returns [MergeFinalizeOptions] with default
// identity options and standard lock wait bound (`0`).
func DefaultMergeFinalizeOptions() MergeFinalizeOptions {
	return MergeFinalizeOptions{
		Identity: DefaultCommitIdentityOptions(),
	}
}

// MergeAbortOptions configures [MergeAbort].
type MergeAbortOptions struct {
	LockWaitBound time.Duration
	Events        EventSink
}

// DefaultMergeAbortOptions returns [MergeAbortOptions] with standard defaults.
func DefaultMergeAbortOptions() MergeAbortOptions {
	return MergeAbortOptions{}
}

// MergeResolveOptions configures [MergeResolve].
type MergeResolveOptions struct {
	Message       opt.Val[string]
	Identity      CommitIdentityOptions
	LockWaitBound time.Duration
}

// DefaultMergeResolveOptions returns [MergeResolveOptions] with default
// identity options and unset `Message`.
func DefaultMergeResolveOptions() MergeResolveOptions {
	return MergeResolveOptions{
		Identity: DefaultCommitIdentityOptions(),
	}
}

func (t Target) resolveRemoteNotesOperand(ctx context.Context, req MergeRequest) (object.Commit, reference.Name, string, error) {
	if !req.RemoteRef.IsZero() {
		if req.RemoteCommit.IsSet() {
			if !req.RemoteCommit.Format().Valid() {
				return nil, reference.Name{}, "", &object.InvalidIDError{Format: req.RemoteCommit.Format()}
			}
			if req.RemoteCommit.Format() != t.format {
				return nil, reference.Name{}, "", &object.FormatMismatchError{Expected: t.format, Actual: req.RemoteCommit.Format(), ID: req.RemoteCommit}
			}
			if req.RemoteCommit.IsNull() {
				return nil, reference.Name{}, "", &object.InvalidLookupArgumentError{ID: req.RemoteCommit}
			}
			obj, err := t.objs.Object(ctx, req.RemoteCommit)
			if err != nil {
				return nil, reference.Name{}, "", object.AttachSourceErrorID(req.RemoteCommit, err)
			}
			peeled, err := revision.PeelToKind(ctx, object.BindReader(obj, t.objs), object.KindCommit)
			if err != nil {
				return nil, reference.Name{}, "", err
			}
			return object.BindReader(peeled, t.objs).(object.Commit), req.RemoteRef, req.RemoteRef.String(), nil
		}
		res, rErr := reference.Resolve(ctx, t.refs, req.RemoteRef)
		if rErr != nil {
			if errors.Is(rErr, reference.ErrNotExist) {
				return nil, req.RemoteRef, req.RemoteRef.String(), nil
			}
			return nil, reference.Name{}, "", rErr
		}
		if res.Unborn || !res.ID.IsSet() {
			return nil, req.RemoteRef, req.RemoteRef.String(), nil
		}
		obj, err := t.objs.Object(ctx, res.ID)
		if err != nil {
			return nil, reference.Name{}, "", object.AttachSourceErrorID(res.ID, err)
		}
		peeled, err := revision.PeelToKind(ctx, object.BindReader(obj, t.objs), object.KindCommit)
		if err != nil {
			return nil, reference.Name{}, "", err
		}
		return object.BindReader(peeled, t.objs).(object.Commit), req.RemoteRef, req.RemoteRef.String(), nil
	}

	raw := req.Remote
	explicitID := req.RemoteCommit
	if explicitID.IsSet() {
		if !explicitID.Format().Valid() {
			return nil, reference.Name{}, "", &object.InvalidIDError{Format: explicitID.Format()}
		}
		if explicitID.Format() != t.format {
			return nil, reference.Name{}, "", &object.FormatMismatchError{Expected: t.format, Actual: explicitID.Format(), ID: explicitID}
		}
		if explicitID.IsNull() {
			return nil, reference.Name{}, "", &object.InvalidLookupArgumentError{ID: explicitID}
		}
		obj, err := t.objs.Object(ctx, explicitID)
		if err != nil {
			return nil, reference.Name{}, "", object.AttachSourceErrorID(explicitID, err)
		}
		peeled, err := revision.PeelToKind(ctx, object.BindReader(obj, t.objs), object.KindCommit)
		if err != nil {
			return nil, reference.Name{}, "", err
		}
		spelling := explicitID.String()
		if raw != "" {
			if strings.HasPrefix(raw, "refs/notes/") || strings.HasPrefix(raw, "notes/") {
				if expRef, eErr := ExpandRefName(raw); eErr == nil {
					return object.BindReader(peeled, t.objs).(object.Commit), expRef, expRef.String(), nil
				}
			} else if t.refs != nil {
				if expRef, eErr := ExpandRefName(raw); eErr == nil {
					if res, rErr := reference.Resolve(ctx, t.refs, expRef); rErr == nil && !res.Unborn && res.ID.IsSet() {
						return object.BindReader(peeled, t.objs).(object.Commit), expRef, expRef.String(), nil
					}
				}
			}
			spelling = raw
		}
		return object.BindReader(peeled, t.objs).(object.Commit), reference.Name{}, spelling, nil
	}

	// First resolve `raw` directly as a reference or revision; if unresolved,
	// expand via `ExpandRefName` (`refs/notes/...`).
	if expr, pErr := revparse.ParseWithOptions(t.format, raw, revparse.DefaultParseOptions()); pErr == nil && !expr.IsRange() {
		refs, revOpts := t.revparseInputs()
		if oRes, rErr := revparse.ResolveObject(ctx, t.objs, refs, expr, revOpts); rErr == nil && oRes.ID.IsSet() {
			obj, oErr := t.objs.Object(ctx, oRes.ID)
			if oErr != nil {
				return nil, reference.Name{}, "", object.AttachSourceErrorID(oRes.ID, oErr)
			}
			peeled, kErr := revision.PeelToKind(ctx, object.BindReader(obj, t.objs), object.KindCommit)
			if kErr != nil {
				return nil, reference.Name{}, "", kErr
			}
			spelling := raw
			var refName reference.Name
			if !oRes.ResolvedReference.IsZero() {
				refName = oRes.ResolvedReference
				spelling = oRes.ResolvedReference.String()
			} else if !oRes.MatchedReference.IsZero() {
				refName = oRes.MatchedReference
				spelling = oRes.MatchedReference.String()
			} else if refpolicy.IsValidRefName(raw) {
				if rn, nErr := reference.NewName(raw); nErr == nil {
					refName = rn
					spelling = rn.String()
				}
			}
			return object.BindReader(peeled, t.objs).(object.Commit), refName, spelling, nil
		}
	}

	expanded, expErr := ExpandRefName(raw)
	if expErr != nil {
		return nil, reference.Name{}, "", expErr
	}
	res, rErr := reference.Resolve(ctx, t.refs, expanded)
	if rErr != nil {
		if errors.Is(rErr, reference.ErrNotExist) {
			return nil, expanded, expanded.String(), nil
		}
		return nil, reference.Name{}, "", rErr
	}
	if res.Unborn || !res.ID.IsSet() {
		return nil, expanded, expanded.String(), nil
	}
	obj, err := t.objs.Object(ctx, res.ID)
	if err != nil {
		return nil, reference.Name{}, "", object.AttachSourceErrorID(res.ID, err)
	}
	peeled, err := revision.PeelToKind(ctx, object.BindReader(obj, t.objs), object.KindCommit)
	if err != nil {
		return nil, reference.Name{}, "", err
	}
	return object.BindReader(peeled, t.objs).(object.Commit), expanded, expanded.String(), nil
}

// Merge merges a remote notes reference or commit into the selected local
// `refs/notes/*` reference using `manual`, `ours`, `theirs`, `union`, or
// `cat_sort_uniq`.
func Merge(ctx context.Context, target Target, req MergeRequest) (MergeOutcome, error) {
	if ctx == nil {
		panic("notes: nil context.Context in Merge is misuse")
	}

	persister, refStore, err := target.requireMutateStores("Merge")
	if err != nil {
		return MergeOutcome{}, err
	}
	if err := validateCommitIdentityUpfront("Merge", req.Identity); err != nil {
		return MergeOutcome{}, err
	}
	strat, ok := req.Strategy.Core()
	if !ok {
		return MergeOutcome{}, &InvalidOptionsError{
			Operation: "Merge",
			Option:    "Strategy",
			Value:     req.Strategy.String(),
			Reason:    "unknown notes merge strategy",
		}
	}
	if !req.RemoteRef.IsZero() && req.Remote != "" {
		return MergeOutcome{}, &InvalidOptionsError{
			Operation: "Merge",
			Option:    "RemoteRef",
			Reason:    "RemoteRef and Remote are mutually exclusive",
		}
	}
	if !req.RemoteRef.IsZero() && !refpolicy.IsValidRefName(req.RemoteRef.String()) {
		return MergeOutcome{}, &InvalidOptionsError{
			Operation: "Merge",
			Option:    "RemoteRef",
			Value:     req.RemoteRef.String(),
			Reason:    "invalid notes merge reference name",
		}
	}
	if req.RemoteRef.IsZero() && req.Remote == "" && !req.RemoteCommit.IsSet() {
		return MergeOutcome{}, &InvalidOptionsError{
			Operation: "Merge",
			Option:    "Remote",
			Reason:    "RemoteRef, Remote, or RemoteCommit is required",
		}
	}
	localRef, err := ResolveRefName(req.Selection)
	if err != nil {
		return MergeOutcome{}, err
	}
	if err := checkWriteScope("Merge", localRef); err != nil {
		return MergeOutcome{}, err
	}
	if err := ctx.Err(); err != nil {
		return MergeOutcome{}, err
	}

	// Delegate worktree-backed merges to `Worktree.NotesMerge` so operation
	// readiness, overlap admission, and recoverable `TransitionRecord` installation
	// are governed by the single worktree owner.
	if target.wt != nil {
		remoteCommit, remoteRef, remoteSpelling, rErr := target.resolveRemoteNotesOperand(ctx, req)
		if rErr != nil {
			return MergeOutcome{}, rErr
		}
		_, localParent, oldExpect, oldTipID, lErr := target.loadWriteNotesState(ctx, localRef)
		if lErr != nil {
			return MergeOutcome{}, lErr
		}
		wtOpts := worktree.DefaultNotesMergeOptions()
		wtOpts.DestinationRef = localRef
		if !remoteRef.IsZero() {
			wtOpts.RemoteRef = remoteRef
		}
		wtOpts.RemoteLabel = remoteLabel(remoteRef, remoteSpelling)
		if remoteCommit != nil {
			wtOpts.RemoteCommit = remoteCommit.ID()
		}
		wtOpts.Strategy = strat
		wtOpts.Content = req.Content
		wtOpts.LockWaitBound = req.LockWaitBound
		wtOpts.Prepare.Author = req.Identity.Author
		wtOpts.Prepare.Committer = req.Identity.Committer
		wtOpts.Prepare.IdentityResolver = req.Identity.IdentityResolver
		wtOpts.Prepare.Clock = req.Identity.Clock

		wtCtx := ctx
		if req.Identity.HistoryMode == reflog.HistoryAlways {
			wtCtx = reflog.WithRecordHistory(wtCtx)
		}
		wtRes, wErr := target.wt.NotesMerge(wtCtx, wtOpts)
		if wErr != nil {
			if errors.Is(wErr, worktree.ErrOperationPreconditionFailed) {
				return MergeOutcome{}, &PreconditionError{
					Operation: "Merge",
					Check:     "notes-refs",
					Ref:       localRef,
					Reason:    wErr.Error(),
					Cause:     wErr,
				}
			}
			return MergeOutcome{}, wErr
		}
		return buildWorktreeMergeOutcome(ctx, target, localRef, remoteSpelling, localParent, remoteCommit, oldExpect, oldTipID, wtRes)
	}

	// Non-worktree merge (repository or bare stores, optionally with `WithStateTree`):
	remoteCommit, remoteRef, remoteSpelling, err := target.resolveRemoteNotesOperand(ctx, req)
	if err != nil {
		return MergeOutcome{}, err
	}
	_, localCommit, oldExpect, oldTipID, err := target.loadWriteNotesState(ctx, localRef)
	if err != nil {
		return MergeOutcome{}, err
	}

	if localCommit == nil && remoteCommit == nil {
		return MergeOutcome{}, &PreconditionError{
			Operation: "Merge",
			Check:     "both-absent",
			Ref:       localRef,
			Reason:    fmt.Sprintf("cannot merge absent notes ref %q into absent %q", remoteSpelling, localRef),
		}
	}
	if remoteCommit == nil {
		return MergeOutcome{
			Outcome:        OutcomeUnchanged,
			LocalRef:       localRef,
			RemoteSpelling: remoteSpelling,
			UpToDate:       true,
			OldCommitID:    oldTipID,
			CommitID:       localCommit.ID(),
		}, nil
	}

	ffHistMsg := fmt.Sprintf("notes: Merged notes from %s into %s", remoteSpelling, localRef)
	if localCommit == nil {
		steps, uErr := target.updateNotesRefDirect(ctx, localRef, oldExpect, oldTipID, remoteCommit.ID(), ffHistMsg, req.Identity)
		if uErr != nil {
			return MergeOutcome{}, uErr
		}
		return MergeOutcome{
			Outcome:        OutcomeComplete,
			LocalRef:       localRef,
			RemoteSpelling: remoteSpelling,
			FastForward:    true,
			CommitID:       remoteCommit.ID(),
			HistoryMessage: ffHistMsg,
			Steps:          steps,
		}, nil
	}

	if localCommit.ID() == remoteCommit.ID() {
		return MergeOutcome{
			Outcome:        OutcomeUnchanged,
			LocalRef:       localRef,
			RemoteSpelling: remoteSpelling,
			UpToDate:       true,
			OldCommitID:    oldTipID,
			CommitID:       localCommit.ID(),
		}, nil
	}
	ancLocal, err := revision.IsAncestor(ctx, remoteCommit, localCommit)
	if err != nil {
		return MergeOutcome{}, err
	}
	if ancLocal.IsAncestor {
		return MergeOutcome{
			Outcome:        OutcomeUnchanged,
			LocalRef:       localRef,
			RemoteSpelling: remoteSpelling,
			UpToDate:       true,
			OldCommitID:    oldTipID,
			CommitID:       localCommit.ID(),
		}, nil
	}
	ancRemote, err := revision.IsAncestor(ctx, localCommit, remoteCommit)
	if err != nil {
		return MergeOutcome{}, err
	}
	if ancRemote.IsAncestor {
		steps, uErr := target.updateNotesRefDirect(ctx, localRef, oldExpect, oldTipID, remoteCommit.ID(), ffHistMsg, req.Identity)
		if uErr != nil {
			return MergeOutcome{}, uErr
		}
		return MergeOutcome{
			Outcome:        OutcomeComplete,
			LocalRef:       localRef,
			RemoteSpelling: remoteSpelling,
			FastForward:    true,
			OldCommitID:    oldTipID,
			CommitID:       remoteCommit.ID(),
			HistoryMessage: ffHistMsg,
			Steps:          steps,
		}, nil
	}

	mbRes, err := revision.MergeBases(ctx, localCommit, remoteCommit)
	if err != nil {
		return MergeOutcome{}, err
	}
	var baseTree object.Tree
	var selectedBaseID object.ID
	baseIDs := make([]object.ID, 0, len(mbRes.Bases))
	for _, b := range mbRes.Bases {
		baseIDs = append(baseIDs, b.ID())
	}
	if len(mbRes.Bases) > 0 {
		selectedBaseID = mbRes.Bases[0].ID()
		bc := object.BindReader(mbRes.Bases[0], target.objs).(object.Commit)
		baseTree, err = bc.Tree(ctx)
		if err != nil {
			return MergeOutcome{}, err
		}
	}
	oursTree, err := localCommit.Tree(ctx)
	if err != nil {
		return MergeOutcome{}, err
	}
	theirsTree, err := remoteCommit.Tree(ctx)
	if err != nil {
		return MergeOutcome{}, err
	}

	nRes, err := objnotes.MergeTrees(ctx, target.format, baseTree, oursTree, theirsTree, objnotes.MergeOptions{Strategy: strat})
	if err != nil {
		return MergeOutcome{}, err
	}

	if nRes.HasConflicts() && target.state != nil {
		natSt, rErr := statefiles.ReadNative(ctx, target.state, target.refs, statefiles.ReadOptions{Format: target.format})
		if rErr != nil {
			return MergeOutcome{}, rErr
		}
		if natSt.NotesMerge != nil {
			return MergeOutcome{}, &worktree.OperationBusyError{
				Requested:   worktree.OpNotesMerge,
				Obstructing: worktree.OpNotesMerge,
				Reason:      "a notes merge is already in progress",
			}
		}
	}

	msgStr := objnotes.FormatMergeMessage(localRef.String(), remoteSpelling, nRes.NoteConflicts())
	partialNotesTree := nRes.Tree()
	buildRes, err := partialNotesTree.Build(ctx)
	if err != nil {
		return MergeOutcome{}, err
	}
	rootTree := buildRes.Root
	newObjs := slices.Clone(buildRes.NewObjects)
	if rootTree == nil {
		emptyT, eErr := object.NewTree(ctx, target.format, nil)
		if eErr != nil {
			return MergeOutcome{}, eErr
		}
		rootTree = emptyT
		newObjs = append(newObjs, emptyT)
	}

	prepReq := merge.DefaultPrepareCommitRequest()
	prepReq.Format = target.format
	prepReq.Tree = rootTree
	prepReq.Parents = []object.Commit{localCommit, remoteCommit}
	prepReq.Author = req.Identity.Author
	prepReq.Committer = req.Identity.Committer
	prepReq.IdentityResolver = req.Identity.IdentityResolver
	prepReq.Clock = req.Identity.Clock
	prepReq.Message = []byte(msgStr)
	prepReq.Provenance = merge.ProvenanceMerge
	prepReq.CleanupMode = merge.CleanupVerbatim
	prepReq.AllowEmpty = true
	prepReq.Context = merge.CommitContextMerge

	prepared, err := merge.PrepareCommit(ctx, target.objs, prepReq)
	if err != nil {
		return MergeOutcome{}, err
	}

	toPersist := append(newObjs, prepared.Commit)
	if err := persister.Persist(ctx, toPersist...); err != nil {
		return MergeOutcome{}, err
	}
	var persistedIDs []object.ID
	seen := make(map[object.ID]bool, len(toPersist))
	for _, o := range toPersist {
		if o != nil && !seen[o.ID()] {
			seen[o.ID()] = true
			persistedIDs = append(persistedIDs, o.ID())
		}
	}
	steps := []PublicationStep{{
		Kind:         StepPersistObjects,
		Ref:          localRef,
		NewID:        prepared.ID(),
		PersistedIDs: slices.Clone(persistedIDs),
	}}
	nonNotes, _ := partialNotesTree.NonNotes(ctx)
	subjectLine, _, _ := strings.Cut(msgStr, "\n")
	histMsg := "notes: " + strings.TrimSpace(subjectLine)

	if !nRes.HasConflicts() {
		uSteps, uErr := target.updateNotesRefDirectWithCommitter(ctx, localRef, oldExpect, oldTipID, prepared.ID(), prepared.Committer, histMsg, req.Identity)
		if uErr != nil {
			return MergeOutcome{}, &PartialPublicationError{
				Ref:               localRef,
				PublishedTreeID:   rootTree.ID(),
				PublishedCommitID: prepared.ID(),
				PersistedIDs:      persistedIDs,
				Cause:             uErr,
			}
		}
		steps = append(steps, uSteps...)
		return MergeOutcome{
			Outcome:           OutcomeComplete,
			LocalRef:          localRef,
			RemoteSpelling:    remoteSpelling,
			OldCommitID:       oldTipID,
			CommitID:          prepared.ID(),
			TreeID:            rootTree.ID(),
			SelectedMergeBase: selectedBaseID,
			MergeBases:        baseIDs,
			Parents:           []object.ID{localCommit.ID(), remoteCommit.ID()},
			ProposedMessage:   msgStr,
			HistoryMessage:    histMsg,
			NonNotes:          nonNotes,
			PersistedIDs:      persistedIDs,
			Steps:             steps,
		}, nil
	}

	// Conflicted notes merge: install state onto target.state when present and
	// return `PendingMerge` for in-process or worktree completion.
	installed := false
	if target.state != nil {
		conflictFiles, cErr := renderNotesConflictFiles(ctx, nRes, req.Content, localRef.String(), remoteLabel(remoteRef, remoteSpelling))
		if cErr != nil {
			return MergeOutcome{}, cErr
		}
		if wErr := statefiles.WriteNotesMergeState(
			ctx,
			target.state,
			refStore,
			statefiles.NotesMergeState{
				Destination: localRef,
				Partial:     prepared.ID(),
			},
			conflictFiles,
			statefiles.WriteOptions{Format: target.format, LockWaitBound: req.LockWaitBound},
		); wErr != nil {
			return MergeOutcome{}, wErr
		}
		installed = true
		emitEvent(req.Identity.Events, StepInstallMergeState, localRef, prepared.ID(), "installed NOTES_MERGE_* state")
		steps = append(steps, PublicationStep{
			Kind:  StepInstallMergeState,
			Ref:   localRef,
			OldID: oldTipID,
			NewID: prepared.ID(),
		})
	}

	return MergeOutcome{
		Outcome:           OutcomeStoppedConflict,
		LocalRef:          localRef,
		RemoteSpelling:    remoteSpelling,
		OldCommitID:       oldTipID,
		PartialCommitID:   prepared.ID(),
		TreeID:            rootTree.ID(),
		SelectedMergeBase: selectedBaseID,
		MergeBases:        baseIDs,
		Parents:           []object.ID{localCommit.ID(), remoteCommit.ID()},
		ProposedMessage:   msgStr,
		NoteConflicts:     nRes.NoteConflicts(),
		NonNoteConflicts:  nRes.NonNoteConflicts(),
		NonNotes:          nonNotes,
		Pending: &PendingMerge{
			LocalRef:        localRef,
			RemoteSpelling:  remoteSpelling,
			Parents:         []object.Commit{localCommit, remoteCommit},
			OldExpectation:  oldExpect,
			OldCommitID:     oldTipID,
			PartialCommitID: prepared.ID(),
			ProposedMessage: msgStr,
			MergeResult:     nRes,
			StateInstalled:  installed,
		},
		PersistedIDs: persistedIDs,
		Steps:        steps,
	}, nil
}

func remoteLabel(remoteRef reference.Name, remoteSpelling string) string {
	if !remoteRef.IsZero() {
		return remoteRef.String()
	}
	return remoteSpelling
}

func readContentAll(ctx context.Context, c object.Content) ([]byte, error) {
	rc, err := c.Open(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	return io.ReadAll(rc)
}

func renderNotesConflictFiles(
	ctx context.Context,
	nRes *objnotes.MergeResult,
	contentOpts mergetext.Options,
	oursLabel, theirsLabel string,
) (map[object.ID][]byte, error) {
	cOpts := contentOpts
	if cOpts.Algorithm == nil || cOpts.MarkerSize == 0 {
		def := mergetext.DefaultOptions()
		if cOpts.Algorithm == nil {
			cOpts.Algorithm = def.Algorithm
		}
		if cOpts.MarkerSize == 0 {
			cOpts.MarkerSize = def.MarkerSize
		}
	}
	out := make(map[object.ID][]byte, len(nRes.NoteConflicts()))
	for _, nc := range nRes.NoteConflicts() {
		bBlob, oBlob, tBlob, _ := nRes.NoteConflictBlobs(nc.AnnotatedID)
		var bBytes, oBytes, tBytes []byte
		var err error
		if bBlob != nil {
			if bBytes, err = object.ReadAll(ctx, bBlob); err != nil {
				return nil, err
			}
		}
		if oBlob != nil {
			if oBytes, err = object.ReadAll(ctx, oBlob); err != nil {
				return nil, err
			}
		}
		if tBlob != nil {
			if tBytes, err = object.ReadAll(ctx, tBlob); err != nil {
				return nil, err
			}
		}
		switch {
		case oBlob != nil && tBlob != nil:
			mRes, mErr := mergetext.Merge(ctx, cOpts, mergetext.Request{
				Path:        nc.AnnotatedID.String(),
				Base:        bBytes,
				Ours:        oBytes,
				Theirs:      tBytes,
				OursLabel:   oursLabel,
				TheirsLabel: theirsLabel,
			})
			if mErr != nil {
				return nil, mErr
			}
			out[nc.AnnotatedID] = mRes.Content
		case oBlob != nil:
			out[nc.AnnotatedID] = oBytes
		case tBlob != nil:
			out[nc.AnnotatedID] = tBytes
		}
	}
	return out, nil
}

func buildWorktreeMergeOutcome(
	ctx context.Context,
	target Target,
	localRef reference.Name,
	remoteSpelling string,
	localParent, remoteCommit object.Commit,
	oldExpect reference.Expectation,
	oldTipID object.ID,
	wtRes worktree.NotesMergeResult,
) (MergeOutcome, error) {
	if wtRes.UpToDate {
		return MergeOutcome{
			Outcome:        OutcomeUnchanged,
			LocalRef:       localRef,
			RemoteSpelling: remoteSpelling,
			UpToDate:       true,
			OldCommitID:    oldTipID,
			CommitID:       wtRes.CommitID,
		}, nil
	}
	if wtRes.FastForward {
		ffHist := fmt.Sprintf("notes: Merged notes from %s into %s", remoteSpelling, localRef)
		return MergeOutcome{
			Outcome:        OutcomeComplete,
			LocalRef:       localRef,
			RemoteSpelling: remoteSpelling,
			FastForward:    true,
			OldCommitID:    oldTipID,
			CommitID:       wtRes.CommitID,
			HistoryMessage: ffHist,
			Steps: []PublicationStep{{
				Kind:           StepUpdateReference,
				Ref:            localRef,
				OldID:          oldTipID,
				NewID:          wtRes.CommitID,
				HistoryMessage: ffHist,
			}},
		}, nil
	}
	var parents []object.ID
	var parentCommits []object.Commit
	if localParent != nil {
		parents = append(parents, localParent.ID())
		parentCommits = append(parentCommits, localParent)
	}
	if remoteCommit != nil {
		parents = append(parents, remoteCommit.ID())
		parentCommits = append(parentCommits, remoteCommit)
	}
	msgStr := objnotes.FormatMergeMessage(localRef.String(), remoteSpelling, wtRes.NoteConflicts)
	subj, _, _ := strings.Cut(msgStr, "\n")
	histMsg := "notes: " + strings.TrimSpace(subj)

	if wtRes.Stopped {
		var treeID object.ID
		if pObj, err := target.objs.Object(ctx, wtRes.PartialCommitID); err == nil {
			if tr, tErr := object.BindReader(pObj, target.objs).(object.Commit).Tree(ctx); tErr == nil {
				treeID = tr.ID()
			}
		}
		return MergeOutcome{
			Outcome:           OutcomeStoppedConflict,
			LocalRef:          localRef,
			RemoteSpelling:    remoteSpelling,
			OldCommitID:       oldTipID,
			PartialCommitID:   wtRes.PartialCommitID,
			TreeID:            treeID,
			SelectedMergeBase: wtRes.SelectedMergeBase,
			MergeBases:        wtRes.MergeBases,
			Parents:           parents,
			ProposedMessage:   msgStr,
			NoteConflicts:     wtRes.NoteConflicts,
			NonNoteConflicts:  wtRes.NonNoteConflicts,
			Pending: &PendingMerge{
				LocalRef:        localRef,
				RemoteSpelling:  remoteSpelling,
				Parents:         parentCommits,
				OldExpectation:  oldExpect,
				OldCommitID:     oldTipID,
				PartialCommitID: wtRes.PartialCommitID,
				ProposedMessage: msgStr,
				MergeResult:     wtRes.MergeResult,
				StateInstalled:  true,
			},
			PersistedIDs: wtRes.PersistedIDs,
			Steps: []PublicationStep{
				{Kind: StepPersistObjects, Ref: localRef, NewID: wtRes.PartialCommitID, PersistedIDs: slices.Clone(wtRes.PersistedIDs)},
				{Kind: StepInstallMergeState, Ref: localRef, OldID: oldTipID, NewID: wtRes.PartialCommitID},
			},
		}, nil
	}

	var treeID object.ID
	if cObj, err := target.objs.Object(ctx, wtRes.CommitID); err == nil {
		if tr, tErr := object.BindReader(cObj, target.objs).(object.Commit).Tree(ctx); tErr == nil {
			treeID = tr.ID()
		}
	}
	return MergeOutcome{
		Outcome:           OutcomeComplete,
		LocalRef:          localRef,
		RemoteSpelling:    remoteSpelling,
		OldCommitID:       oldTipID,
		CommitID:          wtRes.CommitID,
		TreeID:            treeID,
		SelectedMergeBase: wtRes.SelectedMergeBase,
		MergeBases:        wtRes.MergeBases,
		Parents:           parents,
		ProposedMessage:   msgStr,
		HistoryMessage:    histMsg,
		PersistedIDs:      wtRes.PersistedIDs,
		Steps: []PublicationStep{
			{Kind: StepPersistObjects, Ref: localRef, NewID: wtRes.CommitID, PersistedIDs: slices.Clone(wtRes.PersistedIDs)},
			{Kind: StepUpdateReference, Ref: localRef, OldID: oldTipID, NewID: wtRes.CommitID, HistoryMessage: histMsg},
		},
	}, nil
}

func (t Target) updateNotesRefDirect(
	ctx context.Context,
	notesRef reference.Name,
	oldExpect reference.Expectation,
	oldTipID, newTipID object.ID,
	histMsg string,
	idOpts CommitIdentityOptions,
) ([]PublicationStep, error) {
	var comm object.Identity
	if idOpts.Committer != nil {
		comm.Name = idOpts.Committer.Name
		comm.Email = idOpts.Committer.Email
		if idOpts.Committer.When != nil {
			comm.When = *idOpts.Committer.When
		} else if idOpts.Clock != nil {
			now := idOpts.Clock.Now()
			_, zSec := now.Zone()
			comm.When = object.RecordedTime{Seconds: now.Unix(), OffsetMinutes: int16(zSec / 60)}
		}
	} else if idOpts.IdentityResolver != nil {
		if act, err := idOpts.IdentityResolver.ResolveIdentity(ctx, merge.IdentityCommitter); err == nil {
			comm.Name = act.Name
			comm.Email = act.Email
			if act.When != nil {
				comm.When = *act.When
			} else if idOpts.Clock != nil {
				now := idOpts.Clock.Now()
				_, zSec := now.Zone()
				comm.When = object.RecordedTime{Seconds: now.Unix(), OffsetMinutes: int16(zSec / 60)}
			}
		}
	}
	return t.updateNotesRefDirectWithCommitter(ctx, notesRef, oldExpect, oldTipID, newTipID, comm, histMsg, idOpts)
}

func (t Target) updateNotesRefDirectWithCommitter(
	ctx context.Context,
	notesRef reference.Name,
	oldExpect reference.Expectation,
	oldTipID, newTipID object.ID,
	comm object.Identity,
	histMsg string,
	idOpts CommitIdentityOptions,
) ([]PublicationStep, error) {
	refStore, err := t.requireRefStore("Merge")
	if err != nil {
		return nil, err
	}
	var logIn opt.Val[reflog.Input]
	updCtx := ctx
	if idOpts.HistoryMode == reflog.HistoryAlways && oldTipID != newTipID {
		logIn = opt.Of(reflog.Input{Committer: comm, Message: histMsg})
	} else {
		updCtx = reflog.WithLogMetadata(updCtx, comm, histMsg)
	}
	if t.wt != nil {
		updCtx = worktree.WithOwnUpdate(updCtx, t.wt)
	}
	if _, hasLog := reference.UnwrapAs[reflog.BatchUpdater](refStore); hasLog {
		if _, err := reflog.Update(updCtx, refStore, reflog.Batch{
			Updates: []reflog.BatchUpdate{{
				Name: notesRef,
				Old:  oldExpect,
				New:  reference.SetDirect(newTipID),
				Log:  logIn,
			}},
		}); err != nil {
			return nil, err
		}
	} else {
		if _, err := refStore.Update(updCtx, reference.Batch{
			Updates: []reference.Update{{
				Name: notesRef,
				Old:  oldExpect,
				New:  reference.SetDirect(newTipID),
			}},
		}); err != nil {
			return nil, err
		}
	}
	emitEvent(idOpts.Events, StepUpdateReference, notesRef, newTipID, histMsg)
	return []PublicationStep{{
		Kind:           StepUpdateReference,
		Ref:            notesRef,
		OldID:          oldTipID,
		NewID:          newTipID,
		HistoryMessage: histMsg,
	}}, nil
}

// MergeFinalize concludes an active conflicted notes merge from
// `.git/NOTES_MERGE_WORKTREE`, `.git/NOTES_MERGE_PARTIAL`, and
// `.git/NOTES_MERGE_REF`.
func MergeFinalize(ctx context.Context, target Target, opts MergeFinalizeOptions) (MergeOutcome, error) {
	if ctx == nil {
		panic("notes: nil context.Context in MergeFinalize is misuse")
	}
	persister, refStore, err := target.requireMutateStores("MergeFinalize")
	if err != nil {
		return MergeOutcome{}, err
	}
	if err := validateCommitIdentityUpfront("MergeFinalize", opts.Identity); err != nil {
		return MergeOutcome{}, err
	}
	if err := ctx.Err(); err != nil {
		return MergeOutcome{}, err
	}

	if target.wt != nil {
		wtCtx := ctx
		if opts.Identity.HistoryMode == reflog.HistoryAlways {
			wtCtx = reflog.WithRecordHistory(wtCtx)
		}
		wtRes, err := target.wt.NotesMergeCommit(wtCtx, worktree.NotesMergeCommitOptions{
			Author:           opts.Identity.Author,
			Committer:        opts.Identity.Committer,
			IdentityResolver: opts.Identity.IdentityResolver,
			Clock:            opts.Identity.Clock,
			LockWaitBound:    opts.LockWaitBound,
		})
		if err != nil {
			if errors.Is(err, worktree.ErrOperationPreconditionFailed) {
				return MergeOutcome{}, &PreconditionError{
					Operation: "MergeFinalize",
					Check:     "active-notes-merge",
					Reason:    err.Error(),
					Cause:     err,
				}
			}
			return MergeOutcome{}, err
		}
		var treeID object.ID
		var parents []object.ID
		var histMsg string
		if cObj, oErr := target.objs.Object(ctx, wtRes.CommitID); oErr == nil {
			c := object.BindReader(cObj, target.objs).(object.Commit)
			if tr, tErr := c.Tree(ctx); tErr == nil {
				treeID = tr.ID()
			}
			if ps, pErr := c.Parents(ctx); pErr == nil {
				for _, p := range ps {
					parents = append(parents, p.ID())
				}
			}
			if mc, mErr := c.Message(ctx); mErr == nil {
				if mBytes, rErr := readContentAll(ctx, mc); rErr == nil {
					subj, _, _ := strings.Cut(string(mBytes), "\n")
					histMsg = "notes: " + strings.TrimSpace(subj)
				}
			}
		}
		return MergeOutcome{
			Outcome:        OutcomeComplete,
			CommitID:       wtRes.CommitID,
			TreeID:         treeID,
			Parents:        parents,
			HistoryMessage: histMsg,
			PersistedIDs:   wtRes.PersistedIDs,
			Steps: []PublicationStep{
				{Kind: StepPersistObjects, NewID: wtRes.CommitID, PersistedIDs: slices.Clone(wtRes.PersistedIDs)},
				{Kind: StepUpdateReference, NewID: wtRes.CommitID, HistoryMessage: histMsg},
				{Kind: StepClearMergeState, NewID: wtRes.CommitID},
			},
		}, nil
	}

	if target.state == nil {
		return MergeOutcome{}, &object.CapabilityUnavailableError{
			Capability: "statefiles.WritableStateTree",
			Subject:    "notes.MergeFinalize",
		}
	}

	natSt, err := statefiles.ReadNative(ctx, target.state, target.refs, statefiles.ReadOptions{Format: target.format})
	if err != nil {
		return MergeOutcome{}, err
	}
	if natSt.NotesMerge == nil || natSt.NotesMerge.Incomplete || natSt.NotesMerge.Destination.IsZero() || !natSt.NotesMerge.Partial.IsSet() {
		return MergeOutcome{}, &PreconditionError{
			Operation: "MergeFinalize",
			Check:     "active-notes-merge",
			Reason:    "no complete notes merge is in progress",
		}
	}
	destRef := natSt.NotesMerge.Destination
	if err := checkWriteScope("MergeFinalize", destRef); err != nil {
		return MergeOutcome{}, err
	}

	partialObj, err := target.objs.Object(ctx, natSt.NotesMerge.Partial)
	if err != nil {
		return MergeOutcome{}, object.AttachSourceErrorID(natSt.NotesMerge.Partial, err)
	}
	partialCommit := object.BindReader(partialObj, target.objs).(object.Commit)
	partialTree, err := partialCommit.Tree(ctx)
	if err != nil {
		return MergeOutcome{}, err
	}
	parents, err := partialCommit.Parents(ctx)
	if err != nil {
		return MergeOutcome{}, err
	}
	msgContent, err := partialCommit.Message(ctx)
	if err != nil {
		return MergeOutcome{}, err
	}
	msgBytes, err := readContentAll(ctx, msgContent)
	if err != nil {
		return MergeOutcome{}, err
	}

	nt, err := objnotes.Open(ctx, target.format, object.BindReader(partialTree, target.objs).(object.Tree))
	if err != nil {
		return MergeOutcome{}, err
	}
	wtInfo, lErr := target.state.Lstat(ctx, "NOTES_MERGE_WORKTREE")
	if lErr != nil {
		if errors.Is(lErr, statefiles.ErrNoEntry) {
			return MergeOutcome{}, &statefiles.CorruptStateError{
				Operation: statefiles.KindNotesMerge,
				Path:      "NOTES_MERGE_WORKTREE",
				Reason:    "missing NOTES_MERGE_WORKTREE directory",
				Cause:     lErr,
			}
		}
		return MergeOutcome{}, lErr
	}
	if wtInfo.Kind != statefiles.EntryDir {
		return MergeOutcome{}, &statefiles.CorruptStateError{
			Operation: statefiles.KindNotesMerge,
			Path:      "NOTES_MERGE_WORKTREE",
			Reason:    "NOTES_MERGE_WORKTREE is not a directory",
		}
	}
	entries, rErr := target.state.ReadDir(ctx, "NOTES_MERGE_WORKTREE")
	if rErr != nil {
		return MergeOutcome{}, rErr
	}
	for _, ent := range entries {
		if ent.Kind != statefiles.EntryRegular {
			continue
		}
		annID, pErr := object.ParseID(target.format, ent.Name)
		if pErr != nil || annID.Format() != target.format || annID.IsNull() {
			continue
		}
		content, fErr := target.state.ReadFile(ctx, "NOTES_MERGE_WORKTREE/"+ent.Name)
		if fErr != nil {
			return MergeOutcome{}, fErr
		}
		if _, sErr := nt.SetBytes(ctx, annID, content); sErr != nil {
			return MergeOutcome{}, sErr
		}
	}

	var oldExpect = reference.ExpectNoRef()
	var oldTipID object.ID
	if len(parents) > 0 {
		oldTipID = parents[0].ID()
		oldExpect = reference.ExpectID(oldTipID)
	}

	buildRes, err := nt.Build(ctx)
	if err != nil {
		return MergeOutcome{}, err
	}
	rootTree := buildRes.Root
	newObjs := slices.Clone(buildRes.NewObjects)
	if rootTree == nil {
		emptyT, eErr := object.NewTree(ctx, target.format, nil)
		if eErr != nil {
			return MergeOutcome{}, eErr
		}
		rootTree = emptyT
		newObjs = append(newObjs, emptyT)
	}

	prepReq := merge.DefaultPrepareCommitRequest()
	prepReq.Format = target.format
	prepReq.Tree = rootTree
	prepReq.Parents = parents
	prepReq.Author = opts.Identity.Author
	prepReq.Committer = opts.Identity.Committer
	prepReq.IdentityResolver = opts.Identity.IdentityResolver
	prepReq.Clock = opts.Identity.Clock
	prepReq.Message = msgBytes
	prepReq.Provenance = merge.ProvenanceMerge
	prepReq.CleanupMode = merge.CleanupVerbatim
	prepReq.AllowEmpty = true
	prepReq.Context = merge.CommitContextMerge

	prepared, err := merge.PrepareCommit(ctx, target.objs, prepReq)
	if err != nil {
		return MergeOutcome{}, err
	}
	toPersist := append(newObjs, prepared.Commit)
	if err := persister.Persist(ctx, toPersist...); err != nil {
		return MergeOutcome{}, err
	}
	var persistedIDs []object.ID
	for _, o := range toPersist {
		if o != nil {
			persistedIDs = append(persistedIDs, o.ID())
		}
	}
	subj, _, _ := strings.Cut(string(msgBytes), "\n")
	histMsg := "notes: " + strings.TrimSpace(subj)
	steps, err := target.updateNotesRefDirectWithCommitter(ctx, destRef, oldExpect, oldTipID, prepared.ID(), prepared.Committer, histMsg, opts.Identity)
	if err != nil {
		return MergeOutcome{}, &PartialPublicationError{
			Ref:               destRef,
			PublishedTreeID:   rootTree.ID(),
			PublishedCommitID: prepared.ID(),
			PersistedIDs:      persistedIDs,
			Cause:             err,
		}
	}
	if err := statefiles.ClearNotesMergeState(ctx, target.state, refStore); err != nil {
		return MergeOutcome{}, err
	}
	steps = append([]PublicationStep{{Kind: StepPersistObjects, Ref: destRef, NewID: prepared.ID(), PersistedIDs: slices.Clone(persistedIDs)}}, steps...)
	steps = append(steps, PublicationStep{Kind: StepClearMergeState, Ref: destRef, NewID: prepared.ID()})
	parentIDs := make([]object.ID, len(parents))
	for i, p := range parents {
		parentIDs[i] = p.ID()
	}
	return MergeOutcome{
		Outcome:        OutcomeComplete,
		LocalRef:       destRef,
		OldCommitID:    oldTipID,
		CommitID:       prepared.ID(),
		TreeID:         rootTree.ID(),
		Parents:        parentIDs,
		HistoryMessage: histMsg,
		PersistedIDs:   persistedIDs,
		Steps:          steps,
	}, nil
}

// MergeAbort abandons an active (complete or incomplete) notes merge without
// moving the destination notes reference.
func MergeAbort(ctx context.Context, target Target, opts MergeAbortOptions) error {
	if ctx == nil {
		panic("notes: nil context.Context in MergeAbort is misuse")
	}
	if !target.Valid() {
		return &InvalidOptionsError{Operation: "MergeAbort", Option: "Target", Reason: "uninitialized Target"}
	}
	var refStore reference.Store
	if target.wt == nil {
		if target.state == nil {
			return &object.CapabilityUnavailableError{
				Capability: "statefiles.WritableStateTree",
				Subject:    "notes.MergeAbort",
			}
		}
		var err error
		refStore, err = target.requireRefStore("MergeAbort")
		if err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if target.wt != nil {
		err := target.wt.NotesMergeAbort(ctx, worktree.NotesMergeAbortOptions{
			LockWaitBound: opts.LockWaitBound,
		})
		if errors.Is(err, worktree.ErrOperationPreconditionFailed) {
			return &PreconditionError{
				Operation: "MergeAbort",
				Check:     "active-notes-merge",
				Reason:    err.Error(),
				Cause:     err,
			}
		}
		if err == nil {
			emitEvent(opts.Events, StepClearMergeState, reference.Name{}, object.ID{}, "aborted notes merge")
		}
		return err
	}
	natSt, err := statefiles.ReadNative(ctx, target.state, target.refs, statefiles.ReadOptions{Format: target.format})
	if err != nil {
		return err
	}
	if natSt.NotesMerge == nil {
		return &PreconditionError{
			Operation: "MergeAbort",
			Check:     "active-notes-merge",
			Reason:    "no notes merge is in progress",
		}
	}
	if err := statefiles.ClearNotesMergeState(ctx, target.state, refStore); err != nil {
		return err
	}
	emitEvent(opts.Events, StepClearMergeState, natSt.NotesMerge.Destination, object.ID{}, "aborted notes merge")
	return nil
}

// MergeResolve completes a conflicted [PendingMerge] in process using explicit
// note and non-note replacement entries, failing with [*PreconditionError]
// while retaining any installed state when `resolutions` is incomplete.
func MergeResolve(
	ctx context.Context,
	target Target,
	pending *PendingMerge,
	resolutions objnotes.MergeResolutions,
	opts MergeResolveOptions,
) (MergeOutcome, error) {
	if ctx == nil {
		panic("notes: nil context.Context in MergeResolve is misuse")
	}
	if pending == nil || pending.MergeResult == nil {
		return MergeOutcome{}, &InvalidOptionsError{
			Operation: "MergeResolve",
			Option:    "Pending",
			Reason:    "non-nil PendingMerge with MergeResult is required",
		}
	}
	persister, refStore, err := target.requireMutateStores("MergeResolve")
	if err != nil {
		return MergeOutcome{}, err
	}
	if err := validateCommitIdentityUpfront("MergeResolve", opts.Identity); err != nil {
		return MergeOutcome{}, err
	}
	if err := checkWriteScope("MergeResolve", pending.LocalRef); err != nil {
		return MergeOutcome{}, err
	}
	if err := ctx.Err(); err != nil {
		return MergeOutcome{}, err
	}

	resolvedTree, err := pending.MergeResult.Resolve(ctx, resolutions)
	if err != nil {
		if errors.Is(err, objnotes.ErrIncompleteResolution) {
			return MergeOutcome{}, &PreconditionError{
				Operation: "MergeResolve",
				Check:     "incomplete-resolutions",
				Ref:       pending.LocalRef,
				Reason:    err.Error(),
				Cause:     err,
			}
		}
		return MergeOutcome{}, err
	}

	buildRes, err := resolvedTree.Build(ctx)
	if err != nil {
		return MergeOutcome{}, err
	}
	rootTree := buildRes.Root
	newObjs := slices.Clone(buildRes.NewObjects)
	if rootTree == nil {
		emptyT, eErr := object.NewTree(ctx, target.format, nil)
		if eErr != nil {
			return MergeOutcome{}, eErr
		}
		rootTree = emptyT
		newObjs = append(newObjs, emptyT)
	}

	msgStr := pending.ProposedMessage
	if m, ok := opts.Message.Get(); ok {
		msgStr = m
	}

	prepReq := merge.DefaultPrepareCommitRequest()
	prepReq.Format = target.format
	prepReq.Tree = rootTree
	prepReq.Parents = slices.Clone(pending.Parents)
	prepReq.Author = opts.Identity.Author
	prepReq.Committer = opts.Identity.Committer
	prepReq.IdentityResolver = opts.Identity.IdentityResolver
	prepReq.Clock = opts.Identity.Clock
	prepReq.Message = []byte(msgStr)
	prepReq.Provenance = merge.ProvenanceMerge
	prepReq.CleanupMode = merge.CleanupVerbatim
	prepReq.AllowEmpty = true
	prepReq.Context = merge.CommitContextMerge

	prepared, err := merge.PrepareCommit(ctx, target.objs, prepReq)
	if err != nil {
		return MergeOutcome{}, err
	}
	toPersist := append(newObjs, prepared.Commit)
	if err := persister.Persist(ctx, toPersist...); err != nil {
		return MergeOutcome{}, err
	}
	var persistedIDs []object.ID
	for _, o := range toPersist {
		if o != nil {
			persistedIDs = append(persistedIDs, o.ID())
		}
	}
	subj, _, _ := strings.Cut(msgStr, "\n")
	histMsg := "notes: " + strings.TrimSpace(subj)

	uSteps, err := target.updateNotesRefDirectWithCommitter(
		ctx, pending.LocalRef, pending.OldExpectation, pending.OldCommitID, prepared.ID(), prepared.Committer, histMsg, opts.Identity,
	)
	if err != nil {
		return MergeOutcome{}, &PartialPublicationError{
			Ref:               pending.LocalRef,
			PublishedTreeID:   rootTree.ID(),
			PublishedCommitID: prepared.ID(),
			PersistedIDs:      persistedIDs,
			Cause:             err,
		}
	}
	steps := append([]PublicationStep{{
		Kind:         StepPersistObjects,
		Ref:          pending.LocalRef,
		NewID:        prepared.ID(),
		PersistedIDs: slices.Clone(persistedIDs),
	}}, uSteps...)

	if pending.StateInstalled {
		switch {
		case target.wt != nil:
			_ = target.wt.NotesMergeAbort(ctx, worktree.NotesMergeAbortOptions{LockWaitBound: opts.LockWaitBound})
			steps = append(steps, PublicationStep{Kind: StepClearMergeState, Ref: pending.LocalRef, NewID: prepared.ID()})
		case target.state != nil:
			_ = statefiles.ClearNotesMergeState(ctx, target.state, refStore)
			steps = append(steps, PublicationStep{Kind: StepClearMergeState, Ref: pending.LocalRef, NewID: prepared.ID()})
		}
	}

	parentIDs := make([]object.ID, len(pending.Parents))
	for i, p := range pending.Parents {
		parentIDs[i] = p.ID()
	}
	nonNotes, _ := resolvedTree.NonNotes(ctx)
	return MergeOutcome{
		Outcome:         OutcomeComplete,
		LocalRef:        pending.LocalRef,
		RemoteSpelling:  pending.RemoteSpelling,
		OldCommitID:     pending.OldCommitID,
		CommitID:        prepared.ID(),
		TreeID:          rootTree.ID(),
		Parents:         parentIDs,
		ProposedMessage: msgStr,
		HistoryMessage:  histMsg,
		NonNotes:        nonNotes,
		PersistedIDs:    persistedIDs,
		Steps:           steps,
	}, nil
}
