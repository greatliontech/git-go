package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/revision"
)

// CommitPrepMode selects between ordinary snapshot commit preparation and
// explicitly exclusive held-index preparation.
type CommitPrepMode uint8

const (
	// PrepSnapshot prepares a commit from immutable snapshots of HEAD and the
	// index without holding `index.lock`, verifying expectations at commit time.
	PrepSnapshot CommitPrepMode = 0
	// PrepExclusiveHeldIndex holds operation and index replacement exclusion from
	// snapshot through conclusion, running candidate staging against an
	// unpublished candidate index and replacing the live index once atomically
	// after the reference transition.
	PrepExclusiveHeldIndex CommitPrepMode = 1
)

// Valid reports whether m is [PrepSnapshot] or [PrepExclusiveHeldIndex].
func (m CommitPrepMode) Valid() bool {
	return m <= PrepExclusiveHeldIndex
}

// CandidateStager mutates an unpublished candidate [*index.Index] synchronously
// under held exclusions during [PrepExclusiveHeldIndex] commit preparation
// without re-entering worktree or index write locks.
type CandidateStager interface {
	StageCandidate(ctx context.Context, candidate *index.Index, ws Workspace, objs object.Reader) ([]object.Object, error)
}

// CandidateStagerFunc adapts an ordinary function to [CandidateStager].
type CandidateStagerFunc func(ctx context.Context, candidate *index.Index, ws Workspace, objs object.Reader) ([]object.Object, error)

// StageCandidate invokes f(ctx, candidate, ws, objs).
func (f CandidateStagerFunc) StageCandidate(ctx context.Context, candidate *index.Index, ws Workspace, objs object.Reader) ([]object.Object, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in CandidateStagerFunc.StageCandidate is misuse")
	}
	if f == nil {
		return nil, &merge.InvalidCommitOptionsError{Option: "CandidateStager", Reason: "nil CandidateStagerFunc"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, candidate, ws, objs)
}

// PostMergeHook receives the squash flag (`0` for real/fast-forward merges, `1`
// for squash merges) after merge installation completes.
type PostMergeHook interface {
	RunPostMerge(ctx context.Context, squash int) ([]byte, error)
}

// PostMergeHookFunc adapts an ordinary function to [PostMergeHook].
type PostMergeHookFunc func(ctx context.Context, squash int) ([]byte, error)

// RunPostMerge invokes f(ctx, squash).
func (f PostMergeHookFunc) RunPostMerge(ctx context.Context, squash int) ([]byte, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in PostMergeHookFunc.RunPostMerge is misuse")
	}
	if f == nil {
		return nil, &merge.InvalidCommitOptionsError{Option: "PostMerge", Reason: "nil PostMergeHookFunc"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, squash)
}

// PrepareCommitOptions configures [Worktree.PrepareCommit].
type PrepareCommitOptions struct {
	Amend          bool
	Prepare        merge.PrepareCommitRequest
	PersistObjects bool
	Filter         Filter
	LockWaitBound  time.Duration
}

// DefaultPrepareCommitOptions returns standard worktree commit preparation
// options initialized with [merge.DefaultPrepareCommitRequest].
func DefaultPrepareCommitOptions() PrepareCommitOptions {
	return PrepareCommitOptions{
		Prepare: merge.DefaultPrepareCommitRequest(),
	}
}

// PreparedCommit holds the prepared commit, resolved tree, parent commits,
// conclusion kind, and bound HEAD/index snapshots captured by
// [Worktree.PrepareCommit].
type PreparedCommit struct {
	Prepared         merge.PreparedCommit
	Tree             object.Tree
	Parents          []object.Commit
	ConclusionKind   OperationKind
	SequencerAction  statefiles.SequencerAction
	PersistedObjects []object.ID

	boundHeadPresent   bool
	boundHeadVal       reference.Value
	boundBranch        reference.Name
	boundDetached      bool
	boundUnborn        bool
	boundOldCommitID   object.ID
	boundIdxSnap       index.Snapshot
	builtIdx           *index.Index
	unpersistedObjects []object.Object
}

// CommitOptions configures [Worktree.Commit] using plain scalar fields whose
// zero values mean literal off/unset.
type CommitOptions struct {
	Mode                   CommitPrepMode
	Prepared               *PreparedCommit
	Amend                  bool
	AllTracked             bool
	IncludePaths           []AddItem
	OnlyPaths              []AddItem
	CandidateStager        CandidateStager
	Prepare                merge.PrepareCommitRequest
	HistoryMode            reflog.HistoryMode
	HistoryActor           *merge.Actor
	ReflogActionOverride   string
	ExplicitHistoryMessage string
	Filter                 Filter
	ConflictRecorder       ConflictRecorder
	LockWaitBound          time.Duration
}

// DefaultCommitOptions returns standard worktree commit options initialized
// with [merge.DefaultPrepareCommitRequest].
func DefaultCommitOptions() CommitOptions {
	return CommitOptions{
		Mode:    PrepSnapshot,
		Prepare: merge.DefaultPrepareCommitRequest(),
	}
}

// CommitResult holds the published commit, persisted objects, reference batch
// result, index update status, withdrawn state, and post-hook reports of
// [Worktree.Commit].
type CommitResult struct {
	Prepared        merge.PreparedCommit
	PersistedIDs    []object.ID
	BatchResult     reference.BatchResult
	IndexUpdated    bool
	ConcludedKind   OperationKind
	PostHookReports []merge.HookReport
}

// ID returns the published commit's [object.ID].
func (r CommitResult) ID() object.ID {
	return r.Prepared.ID()
}

type commitHeadContext struct {
	rawHeadPresent  bool
	rawHeadVal      reference.Value
	branch          reference.Name
	detached        bool
	unborn          bool
	curCommitID     object.ID
	curCommit       object.Commit
	curTree         object.Tree
	parents         []object.Commit
	amendCommit     object.Commit
	contextKind     merge.CommitContextKind
	concludedKind   OperationKind
	sequencerAction statefiles.SequencerAction
	defaultMessage  []byte
	hasDefaultMsg   bool
	defaultProv     merge.MessageProvenance
	defaultAuthor   *merge.Actor
	sourceCommitID  object.ID
	isMergeConcl    bool
}

func readCommitMessageBytes(ctx context.Context, c object.Commit) ([]byte, error) {
	return object.ReadCommitMessageBytes(ctx, c)
}

func (w *Worktree) resolveCommitHeadAndState(
	ctx context.Context,
	amend bool,
	hasOnlyPaths bool,
) (commitHeadContext, error) {
	var hc commitHeadContext
	rawRefs := reference.RawView(w.refs)
	if rawRefs == nil {
		rawRefs = w.refs
	}
	headRef := w.effectiveHeadRef()
	hv, hErr := rawRefs.Lookup(ctx, headRef)
	if hErr == nil {
		hc.rawHeadPresent = true
		hc.rawHeadVal = hv
	} else if !errors.Is(hErr, reference.ErrNotExist) {
		return hc, hErr
	}

	branch, detached, unborn, curID, curTree, err := w.resolveHeadState(ctx)
	if err != nil {
		return hc, err
	}
	hc.branch = branch
	hc.detached = detached
	hc.unborn = unborn
	hc.curCommitID = curID
	hc.curTree = curTree
	if !unborn && curID.IsSet() {
		cObj, oErr := w.objs.Object(ctx, curID)
		if oErr != nil {
			return hc, oErr
		}
		c, ok := cObj.(object.Commit)
		if !ok {
			return hc, &object.UnexpectedObjectTypeError{ID: curID, Expected: object.KindCommit, Actual: cObj.Kind()}
		}
		hc.curCommit = c
	}

	natSt, hasWritable, err := w.readNativeState(ctx)
	if err != nil {
		return hc, err
	}

	hasMerge := natSt.Merge != nil && len(natSt.Merge.Heads) > 0
	pickHeadID := natSt.CherryPickHead
	if !pickHeadID.IsSet() && natSt.Sequencer != nil {
		pickHeadID = natSt.Sequencer.CherryPickHead
	}
	revertHeadID := natSt.RevertHead
	if !revertHeadID.IsSet() && natSt.Sequencer != nil {
		revertHeadID = natSt.Sequencer.RevertHead
	}
	hasPick := pickHeadID.IsSet()
	hasRevert := revertHeadID.IsSet()
	hasAM := natSt.AM != nil && natSt.AM.Applying
	hasRebasePick := hasPick && natSt.Rebase != nil && natSt.Rebase.RebaseHead.IsSet() &&
		natSt.Rebase.RebaseHead == pickHeadID

	// Partial commits (`--only`) are refused during merge, cherry-pick, or rebase
	// conclusion.
	if hasOnlyPaths && (hasMerge || hasPick || hasRebasePick) {
		return hc, &merge.InvalidCommitOptionsError{
			Option: "OnlyPaths",
			Reason: "cannot perform a partial commit during a merge, cherry-pick, or rebase conclusion",
		}
	}
	if amend {
		if hasMerge {
			return hc, &merge.InvalidCommitOptionsError{
				Option: "Amend",
				Reason: "cannot amend in the middle of a merge",
			}
		}
		if unborn || hc.curCommit == nil {
			return hc, &merge.InvalidCommitOptionsError{
				Option: "Amend",
				Reason: "cannot amend an unborn HEAD with no commits",
			}
		}
		hc.amendCommit = hc.curCommit
		hc.contextKind = merge.CommitContextAmend
		return hc, nil
	}

	// Read auxiliary message files from state tree (`SQUASH_MSG`, `MERGE_MSG`).
	var (
		squashMsg    []byte
		hasSquashMsg bool
		mergeMsg     []byte
		hasMergeMsg  bool
	)
	if hasWritable {
		stTree, closer, _, err := w.openWritableState(ctx)
		if err != nil {
			return hc, err
		}
		var sErr, mErr error
		squashMsg, sErr = stTree.ReadFile(ctx, "SQUASH_MSG")
		hasSquashMsg = sErr == nil
		mergeMsg, mErr = stTree.ReadFile(ctx, "MERGE_MSG")
		hasMergeMsg = mErr == nil
		_ = closer.Close()
	} else if natSt.Merge != nil {
		if len(natSt.Merge.SquashMessage) > 0 {
			squashMsg = bytes.Clone(natSt.Merge.SquashMessage)
			hasSquashMsg = true
		}
		if natSt.Merge.HasMessage {
			mergeMsg = bytes.Clone(natSt.Merge.Message)
			hasMergeMsg = true
		}
	}

	switch {
	case hasPick:
		// `CHERRY_PICK_HEAD` uses sole HEAD parent even when `MERGE_HEAD` coexists.
		if hc.curCommit != nil {
			hc.parents = []object.Commit{hc.curCommit}
		}
		if hasRebasePick {
			hc.contextKind = merge.CommitContextRebasePick
		} else {
			hc.contextKind = merge.CommitContextCherryPick
		}
		hc.concludedKind = OpCherryPick
		hc.sequencerAction = statefiles.SequencerPick
		hc.sourceCommitID = pickHeadID
		hc.defaultProv = merge.ProvenanceCommit
		if pObj, pErr := w.objs.Object(ctx, pickHeadID); pErr == nil {
			if pc, ok := pObj.(object.Commit); ok {
				if auth, aErr := pc.Author(ctx); aErr == nil {
					hc.defaultAuthor = merge.ActorFromIdentity(auth)
				}
				if !hasMergeMsg {
					if msg, msgErr := readCommitMessageBytes(ctx, pc); msgErr == nil {
						hc.defaultMessage = msg
						hc.hasDefaultMsg = true
					}
				}
			}
		}
		if hasMergeMsg {
			hc.defaultMessage = mergeMsg
			hc.hasDefaultMsg = true
		}

	case hasRevert:
		// `REVERT_HEAD` uses sole HEAD parent even when `MERGE_HEAD` coexists, with
		// `"commit"` history wording.
		if hc.curCommit != nil {
			hc.parents = []object.Commit{hc.curCommit}
			hc.contextKind = merge.CommitContextOrdinary
		} else {
			hc.contextKind = merge.CommitContextInitial
		}
		hc.concludedKind = OpRevert
		hc.sequencerAction = statefiles.SequencerRevert
		hc.sourceCommitID = revertHeadID
		if hasMergeMsg {
			hc.defaultMessage = mergeMsg
			hc.hasDefaultMsg = true
			hc.defaultProv = merge.ProvenanceMerge
		}

	case hasAM:
		// Active patch-mail application (`rebase-apply/applying`) uses a sole HEAD
		// parent even when `MERGE_HEAD` coexists, retaining `rebase-apply/` for
		// explicit sequence continuation.
		if hc.curCommit != nil {
			hc.parents = []object.Commit{hc.curCommit}
			hc.contextKind = merge.CommitContextOrdinary
		} else {
			hc.contextKind = merge.CommitContextInitial
		}
		if natSt.AM.Author != nil {
			hc.defaultAuthor = parseAuthorScriptActor(natSt.AM.Author)
		}
		if len(natSt.AM.FinalCommit) > 0 {
			hc.defaultMessage = bytes.Clone(natSt.AM.FinalCommit)
			hc.hasDefaultMsg = true
		} else if len(natSt.AM.Msg) > 0 {
			hc.defaultMessage = bytes.Clone(natSt.AM.Msg)
			hc.hasDefaultMsg = true
		} else if hasMergeMsg {
			hc.defaultMessage = mergeMsg
			hc.hasDefaultMsg = true
		}

	case hasMerge:
		if unborn || hc.curCommit == nil {
			return hc, &OperationPreconditionError{
				Operation:    OpMerge,
				Precondition: "born-head",
				Reason:       "cannot conclude a merge on an unborn HEAD",
			}
		}
		// Peel recorded tag heads to commits and reduce parents.
		peeledRemotes := make([]object.Commit, 0, len(natSt.Merge.Heads))
		for _, hid := range natSt.Merge.Heads {
			hObj, oErr := w.objs.Object(ctx, hid)
			if oErr != nil {
				return hc, &CorruptStateError{
					Operation: OpMerge,
					Path:      "MERGE_HEAD",
					Reason:    fmt.Sprintf("cannot read MERGE_HEAD %s: %v", hid, oErr),
					Cause:     oErr,
				}
			}
			peeled, pErr := revision.PeelToKind(ctx, object.BindReader(hObj, w.objs), object.KindCommit)
			if pErr != nil {
				return hc, &CorruptStateError{
					Operation: OpMerge,
					Path:      "MERGE_HEAD",
					Reason:    fmt.Sprintf("MERGE_HEAD %s does not peel to a commit: %v", hid, pErr),
					Cause:     pErr,
				}
			}
			peeledRemotes = append(peeledRemotes, peeled.(object.Commit))
		}
		if natSt.Merge.NoFF {
			ind, iErr := revision.Independent(ctx, peeledRemotes...)
			if iErr != nil {
				return hc, iErr
			}
			hc.parents = []object.Commit{hc.curCommit}
			for _, rc := range ind.Commits {
				if rc.ID() != hc.curCommit.ID() {
					hc.parents = append(hc.parents, rc)
				}
			}
		} else {
			all := append([]object.Commit{hc.curCommit}, peeledRemotes...)
			ind, iErr := revision.Independent(ctx, all...)
			if iErr != nil {
				return hc, iErr
			}
			hc.parents = ind.Commits
		}
		hc.contextKind = merge.CommitContextMerge
		hc.concludedKind = OpMerge
		hc.isMergeConcl = true
		hc.defaultProv = merge.ProvenanceMerge
		if hasMergeMsg {
			hc.defaultMessage = mergeMsg
			hc.hasDefaultMsg = true
		}

	default:
		if hc.curCommit != nil {
			hc.parents = []object.Commit{hc.curCommit}
			hc.contextKind = merge.CommitContextOrdinary
		} else {
			hc.contextKind = merge.CommitContextInitial
		}
		// prepend SQUASH_MSG to MERGE_MSG when both exist, with provenance `squash`!
		if hasSquashMsg {
			if hasMergeMsg {
				combined := make([]byte, 0, len(squashMsg)+len(mergeMsg))
				combined = append(combined, squashMsg...)
				combined = append(combined, mergeMsg...)
				hc.defaultMessage = combined
			} else {
				hc.defaultMessage = squashMsg
			}
			hc.hasDefaultMsg = true
			hc.defaultProv = merge.ProvenanceSquash
		} else if hasMergeMsg {
			hc.defaultMessage = mergeMsg
			hc.hasDefaultMsg = true
			hc.defaultProv = merge.ProvenanceMerge
		}
	}
	return hc, nil
}

func checkIndexUnmerged(idx *index.Index) error {
	if idx == nil {
		return nil
	}
	paths := idx.ConflictedPaths()
	if len(paths) > 0 {
		return &index.UnmergedError{Path: paths[0], Reason: "unresolved conflict entries present"}
	}
	return nil
}

// PrepareCommit prepares an in-memory commit from a snapshot of w's HEAD,
// index, and active operation state without moving references or mutating the
// live index (persisting objects only when `opts.PersistObjects` is true).
func (w *Worktree) PrepareCommit(ctx context.Context, opts PrepareCommitOptions) (PreparedCommit, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.PrepareCommit is misuse")
	}
	if !opts.Prepare.CleanupMode.Valid() {
		return PreparedCommit{}, &merge.InvalidCommitOptionsError{
			Option: "Prepare.CleanupMode",
			Value:  opts.Prepare.CleanupMode.String(),
			Reason: "unknown commit cleanup mode",
		}
	}
	if err := ctx.Err(); err != nil {
		return PreparedCommit{}, err
	}

	w.coord.frameMu.RLock()
	tr := w.coord.activeTransition.Clone()
	w.coord.frameMu.RUnlock()
	if tr != nil && tr.Phase != PhaseReady {
		return PreparedCommit{}, &OperationNotReadyError{
			Operation: tr.Operation,
			Phase:     tr.Phase,
			Step:      tr.Step,
			Reason:    "pending transition requires recovery before preparing a commit",
		}
	}

	hc, err := w.resolveCommitHeadAndState(ctx, opts.Amend, false)
	if err != nil {
		return PreparedCommit{}, err
	}

	var idxSnap index.Snapshot
	if w.indexStore != nil {
		idxSnap, err = w.indexStore.ReadIndex(ctx)
		if err != nil {
			return PreparedCommit{}, err
		}
	}
	workIdx := index.New(w.format)
	if idxSnap.Index != nil {
		if idxSnap.Index.Format() != w.format {
			return PreparedCommit{}, &object.FormatMismatchError{Expected: w.format, Actual: idxSnap.Index.Format()}
		}
		workIdx = idxSnap.Index.Clone()
	}
	if err := checkIndexUnmerged(workIdx); err != nil {
		return PreparedCommit{}, err
	}

	// Build root tree in memory without persisting unless PersistObjects is true!
	memPersister := newInMemoryObjectCollector(w.format, w.objs)
	rootTree, err := workIdx.BuildTree(ctx, memPersister)
	if err != nil {
		return PreparedCommit{}, err
	}

	prepReq := buildPrepareCommitRequest(w.format, rootTree, hc, opts.Prepare)
	prepared, err := merge.PrepareCommit(ctx, memPersister, prepReq)
	if err != nil {
		return PreparedCommit{}, err
	}

	var persistedIDs []object.ID
	var unpersisted []object.Object
	if opts.PersistObjects {
		toPersist := append(memPersister.objects(), prepared.Commit)
		if err := w.objs.Persist(ctx, toPersist...); err != nil {
			return PreparedCommit{}, err
		}
		for _, o := range toPersist {
			persistedIDs = append(persistedIDs, o.ID())
		}
	} else {
		unpersisted = memPersister.objects()
	}

	return PreparedCommit{
		Prepared:           prepared,
		Tree:               rootTree,
		Parents:            slices.Clone(hc.parents),
		ConclusionKind:     hc.concludedKind,
		SequencerAction:    hc.sequencerAction,
		PersistedObjects:   persistedIDs,
		boundHeadPresent:   hc.rawHeadPresent,
		boundHeadVal:       hc.rawHeadVal,
		boundBranch:        hc.branch,
		boundDetached:      hc.detached,
		boundUnborn:        hc.unborn,
		boundOldCommitID:   hc.curCommitID,
		boundIdxSnap:       idxSnap,
		builtIdx:           workIdx,
		unpersistedObjects: unpersisted,
	}, nil
}

type inMemoryObjectCollector struct {
	format object.Format
	base   object.Reader
	byID   map[object.ID]object.Object
	order  []object.Object
}

func newInMemoryObjectCollector(format object.Format, base object.Reader) *inMemoryObjectCollector {
	return &inMemoryObjectCollector{
		format: format,
		base:   base,
		byID:   make(map[object.ID]object.Object),
	}
}

func (c *inMemoryObjectCollector) Format() object.Format { return c.format }

func (c *inMemoryObjectCollector) Has(ctx context.Context, id object.ID) (bool, error) {
	if _, ok := c.byID[id]; ok {
		return true, nil
	}
	if c.base == nil {
		return false, nil
	}
	if chk, ok := object.UnwrapAs[object.Checker](c.base); ok {
		return chk.Has(ctx, id)
	}
	_, err := c.base.Object(ctx, id)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, object.ErrNotFound) {
		return false, nil
	}
	return false, err
}

func (c *inMemoryObjectCollector) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if o, ok := c.byID[id]; ok {
		return o, nil
	}
	if c.base == nil {
		return nil, &object.MissingObjectError{ID: id}
	}
	return c.base.Object(ctx, id)
}

func (c *inMemoryObjectCollector) Persist(ctx context.Context, objs ...object.Object) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, o := range objs {
		if o == nil {
			continue
		}
		if !object.HasInMemoryPayload(o) {
			if object.HasAuthoritativeReader(o, func(cur object.Reader) bool {
				return object.SameReader(cur, c) || (c.base != nil && object.SameReader(cur, c.base))
			}) {
				continue
			}
			if _, exists := c.byID[o.ID()]; !exists {
				c.byID[o.ID()] = o
				c.order = append(c.order, o)
			}
			continue
		}
		bound := object.BindReader(o, c)
		if _, exists := c.byID[bound.ID()]; !exists {
			c.byID[bound.ID()] = bound
			c.order = append(c.order, bound)
		}
	}
	return nil
}

func (c *inMemoryObjectCollector) objects() []object.Object {
	return slices.Clone(c.order)
}

func buildPrepareCommitRequest(
	format object.Format,
	rootTree object.Tree,
	hc commitHeadContext,
	baseReq merge.PrepareCommitRequest,
) merge.PrepareCommitRequest {
	req := baseReq
	req.Format = format
	req.Tree = rootTree
	if hc.amendCommit != nil {
		req.AmendCommit = hc.amendCommit
		req.Parents = nil
		req.Context = merge.CommitContextAmend
	} else {
		req.Parents = slices.Clone(hc.parents)
		if req.Context == merge.CommitContextOrdinary {
			req.Context = hc.contextKind
		}
	}
	if req.Author == nil && hc.defaultAuthor != nil {
		cp := *hc.defaultAuthor
		req.Author = &cp
	}
	if req.Message == nil && hc.hasDefaultMsg {
		req.Message = bytes.Clone(hc.defaultMessage)
		if req.Provenance == "" {
			req.Provenance = hc.defaultProv
		}
	}
	if !req.SourceCommitID.IsSet() && hc.sourceCommitID.IsSet() {
		req.SourceCommitID = hc.sourceCommitID
	}
	// Merge conclusions are exempt from empty-commit refusal even when the result
	// tree equals the first parent's tree.
	if hc.isMergeConcl {
		req.AllowEmpty = true
	}
	return req
}

func (w *Worktree) stageSelectedPathsIntoIndex(
	ctx context.Context,
	targetIdx *index.Index,
	items []AddItem,
	trackedOnly bool,
	knownSet map[string]struct{},
	fl Filter,
	validator index.EntryValidator,
) ([]object.Object, error) {
	return w.stageSelectedPathsIntoIndexOpts(ctx, targetIdx, items, trackedOnly, true, knownSet, fl, validator)
}

func (w *Worktree) stageSelectedPathsIntoIndexOpts(
	ctx context.Context,
	targetIdx *index.Index,
	items []AddItem,
	trackedOnly bool,
	requireEveryItemMatched bool,
	knownSet map[string]struct{},
	fl Filter,
	validator index.EntryValidator,
) ([]object.Object, error) {
	if w.ws == nil {
		return nil, &WorkspaceError{Kind: ErrNoEntry, Op: "commit-stage"}
	}
	props := w.ws.Properties()
	ig := w.ignore
	if fn, ok := ig.(IgnoreFunc); ok && fn == nil {
		ig = nil
	}
	trackedSet := make(map[string]index.Entry)
	for _, e := range targetIdx.Entries() {
		if e.Mode != object.ModeDir && e.Stage == index.StageMerged {
			trackedSet[e.Path] = e
		}
	}

	var candidatePaths []string
	wsFound := make(map[string]WorkspaceEntry)
	var walkWS func(dir string) error
	walkWS = func(dir string) error {
		entries, err := w.ws.ReadDir(ctx, dir)
		if err != nil {
			if errors.Is(err, ErrNoEntry) {
				return nil
			}
			return err
		}
		for _, ent := range entries {
			rel := joinRelPath(dir, ent.Name)
			if ent.Kind == KindDirectory {
				if prev, ok := trackedSet[rel]; ok && prev.Mode == object.ModeGitlink {
					wsFound[rel] = ent
					continue
				}
				if err := walkWS(rel); err != nil {
					return err
				}
				continue
			}
			wsFound[rel] = ent
			candidatePaths = append(candidatePaths, rel)
		}
		return nil
	}
	if err := walkWS(""); err != nil {
		return nil, err
	}
	for tp := range trackedSet {
		if _, ok := wsFound[tp]; !ok {
			candidatePaths = append(candidatePaths, tp)
		}
	}
	for kp := range knownSet {
		if _, ok := wsFound[kp]; !ok {
			candidatePaths = append(candidatePaths, kp)
		}
	}
	slices.Sort(candidatePaths)
	candidatePaths = slices.Compact(candidatePaths)

	matchedPerItem := make([]bool, len(items))
	matchesAnyItem := func(p string, kind diff.SubjectKind) (bool, error) {
		if len(items) == 0 {
			return true, nil
		}
		anyMatch := false
		for i, it := range items {
			m, err := matchAddItem(ctx, it, p, kind)
			if err != nil {
				return false, err
			}
			if m {
				matchedPerItem[i] = true
				anyMatch = true
			}
		}
		return anyMatch, nil
	}

	var blobs []object.Object
	for _, p := range candidatePaths {
		prev, isTracked := trackedSet[p]
		_, isKnown := knownSet[p]
		if knownSet != nil && !isKnown && !isTracked && !targetIdx.IsPathConflicted(p) {
			continue
		}
		if trackedOnly && !isTracked && !isKnown && !targetIdx.IsPathConflicted(p) {
			continue
		}
		if !isTracked && !isKnown && ig != nil {
			if ignored, iErr := ig.IsIgnored(ctx, p, false); iErr != nil {
				return nil, iErr
			} else if ignored {
				continue
			}
		}
		kind := diff.SubjectRegular
		if isTracked && prev.Mode == object.ModeGitlink {
			kind = diff.SubjectSubmodule
		}
		matched, mErr := matchesAnyItem(p, kind)
		if mErr != nil {
			return nil, mErr
		}
		if !matched {
			continue
		}

		ent, onDisk := wsFound[p]
		if !onDisk {
			if _, err := targetIdx.Remove(p); err != nil {
				return nil, err
			}
			continue
		}
		if isTracked && prev.Mode == object.ModeGitlink && ent.Kind == KindDirectory {
			continue
		}

		var mode object.Mode
		var data []byte
		switch ent.Kind {
		case KindSymlink:
			mode = object.ModeSymlink
			t, lErr := w.ws.Readlink(ctx, p)
			if lErr != nil {
				return nil, lErr
			}
			data = []byte(t)
		case KindRegular:
			if isTracked && prev.Mode == object.ModeSymlink && !props.SupportsSymlinks {
				mode = object.ModeSymlink
			} else if props.SupportsExecutable {
				if ent.Executable {
					mode = object.ModeExecutable
				} else {
					mode = object.ModeRegular
				}
			} else if isTracked && (prev.Mode == object.ModeExecutable || prev.Mode == object.ModeRegular) {
				mode = prev.Mode
			} else {
				mode = object.ModeRegular
			}
			raw, rErr := w.ws.ReadFile(ctx, p)
			if rErr != nil {
				return nil, rErr
			}
			if fl != nil && mode != object.ModeSymlink {
				rc, cErr := fl.Convert(ctx, FilterRequest{Path: p, Direction: FilterClean}, bytes.NewReader(raw))
				if cErr != nil {
					return nil, cErr
				}
				conv, crErr := io.ReadAll(rc)
				ccErr := rc.Close()
				if jErr := errors.Join(crErr, ccErr); jErr != nil {
					return nil, jErr
				}
				raw = conv
			}
			data = raw
		default:
			continue
		}
		if err := CheckWorktreePath(p, mode, validator); err != nil {
			return nil, err
		}
		bObj, bErr := object.NewBlob(ctx, w.format, object.NewBytesContent(data))
		if bErr != nil {
			return nil, bErr
		}
		blobs = append(blobs, bObj)
		if _, err := targetIdx.SetWithOptions(index.Entry{
			Path:  p,
			Mode:  mode,
			ID:    bObj.ID(),
			Stage: index.StageMerged,
			Stat:  index.StatFromObserved(ent.Stat),
		}, index.SetOptions{ReplaceDirectoryFile: true, KeepStat: true}); err != nil {
			return nil, err
		}
	}
	if requireEveryItemMatched {
		var unmatched []string
		for i, it := range items {
			if !matchedPerItem[i] {
				unmatched = append(unmatched, it.displayString())
			}
		}
		if len(unmatched) > 0 {
			return nil, &NothingMatchedError{Items: unmatched}
		}
	}
	return blobs, nil
}

// Commit creates and publishes a commit on w's HEAD (or attached branch)
// according to `opts.Mode` ([PrepSnapshot] or [PrepExclusiveHeldIndex]),
// recording a durable concluding transition before updating references,
// completing index installation before withdrawing concluded merge/sequencer
// state, preserving `rebase-merge/*` byte-for-byte on manual commits during a
// stopped rebase, and releasing all locks on every ending.
func (w *Worktree) Commit(ctx context.Context, opts CommitOptions) (CommitResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.Commit is misuse")
	}
	if !opts.Mode.Valid() {
		return CommitResult{}, &merge.InvalidCommitOptionsError{
			Option: "Mode",
			Value:  fmt.Sprintf("%d", opts.Mode),
			Reason: "unknown CommitPrepMode",
		}
	}
	hasOnly := opts.OnlyPaths != nil
	hasInclude := len(opts.IncludePaths) > 0 || opts.AllTracked
	if hasOnly && hasInclude {
		return CommitResult{}, &merge.InvalidCommitOptionsError{
			Option: "OnlyPaths",
			Reason: "OnlyPaths cannot be combined with IncludePaths or AllTracked",
		}
	}
	if opts.AllTracked && len(opts.IncludePaths) > 0 {
		return CommitResult{}, &merge.InvalidCommitOptionsError{
			Option: "IncludePaths",
			Reason: "IncludePaths cannot be combined with AllTracked",
		}
	}
	if fn, ok := opts.CandidateStager.(CandidateStagerFunc); ok && fn == nil {
		return CommitResult{}, &merge.InvalidCommitOptionsError{
			Option: "CandidateStager",
			Reason: "nil CandidateStagerFunc",
		}
	}
	if opts.Prepared == nil && !opts.Prepare.CleanupMode.Valid() {
		return CommitResult{}, &merge.InvalidCommitOptionsError{
			Option: "Prepare.CleanupMode",
			Value:  opts.Prepare.CleanupMode.String(),
			Reason: "unknown commit cleanup mode",
		}
	}
	// Check external post-hook permissions BEFORE persisting objects.
	if opts.Prepare.Hooks.PostCommit != nil && !opts.Prepare.Hooks.SkipPostCommit {
		if ext, ok := opts.Prepare.Hooks.PostCommit.(merge.ExternalProgramHook); ok {
			if opts.Prepare.ProgramPermission == nil {
				return CommitResult{}, &merge.ProgramRefusedError{
					Program: ext.ProgramName(),
					Role:    merge.HookPostCommit.String(),
					Reason:  "program execution requires a ProgramPermissionChecker",
				}
			}
			if pErr := opts.Prepare.ProgramPermission.CheckProgramPermission(ctx, ext.ProgramName(), merge.HookPostCommit.String()); pErr != nil {
				return CommitResult{}, pErr
			}
		}
	}
	if opts.Amend && opts.Prepare.Hooks.PostRewrite != nil && !opts.Prepare.Hooks.SkipPostRewrite {
		if ext, ok := opts.Prepare.Hooks.PostRewrite.(merge.ExternalProgramHook); ok {
			if opts.Prepare.ProgramPermission == nil {
				return CommitResult{}, &merge.ProgramRefusedError{
					Program: ext.ProgramName(),
					Role:    merge.HookPostRewrite.String(),
					Reason:  "program execution requires a ProgramPermissionChecker",
				}
			}
			if pErr := opts.Prepare.ProgramPermission.CheckProgramPermission(ctx, ext.ProgramName(), merge.HookPostRewrite.String()); pErr != nil {
				return CommitResult{}, pErr
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return CommitResult{}, err
	}

	unlockOp, err := w.acquireOpLock(ctx, opts.LockWaitBound)
	if err != nil {
		return CommitResult{}, err
	}
	defer unlockOp()

	// Check active transition:
	if err := w.requireWritableState(ctx); err != nil {
		return CommitResult{}, err
	}
	w.coord.frameMu.RLock()
	tr := w.coord.activeTransition.Clone()
	w.coord.frameMu.RUnlock()
	if tr != nil && tr.Phase != PhaseReady {
		if tr.Phase == PhaseConcluding && tr.ConcludingCommitID.IsSet() {
			return w.recoverConcludingCommitLocked(ctx, tr, opts.ConflictRecorder, opts.LockWaitBound)
		}
		return CommitResult{}, &OperationNotReadyError{
			Operation: tr.Operation,
			Phase:     tr.Phase,
			Step:      tr.Step,
			Reason:    "pending transition requires recovery before committing",
		}
	}

	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return CommitResult{}, err
	}

	fl := opts.Filter
	if fl == nil {
		fl = w.filter
	}
	if fn, ok := fl.(FilterFunc); ok && fn == nil {
		fl = nil
	}
	validator := w.PathValidator()

	exclusiveMode := opts.Mode == PrepExclusiveHeldIndex || hasOnly || hasInclude || opts.CandidateStager != nil

	var lease index.Lease
	committedLease := false
	if w.indexStore != nil && exclusiveMode {
		lease, err = w.indexStore.LockIndex(ctx, opts.LockWaitBound)
		if err != nil {
			return CommitResult{}, err
		}
		defer func() {
			if !committedLease {
				_ = lease.Rollback()
			}
		}()
	}

	hc, err := w.resolveCommitHeadAndState(ctx, opts.Amend, hasOnly)
	if err != nil {
		return CommitResult{}, err
	}

	var curSnap index.Snapshot
	if lease != nil {
		curSnap = lease.Snapshot()
	} else if w.indexStore != nil {
		curSnap, err = w.indexStore.ReadIndex(ctx)
		if err != nil {
			return CommitResult{}, err
		}
	}
	liveIdx := index.New(w.format)
	if curSnap.Index != nil {
		if curSnap.Index.Format() != w.format {
			return CommitResult{}, &object.FormatMismatchError{Expected: w.format, Actual: curSnap.Index.Format()}
		}
		liveIdx = curSnap.Index.Clone()
	}

	var prepared merge.PreparedCommit
	var installIdx *index.Index
	var persistedIDs []object.ID

	if opts.Prepared != nil {
		// Pre-prepared snapshot commit: verify captured HEAD and index snapshot
		// expectations.
		wp := opts.Prepared
		if hc.rawHeadPresent != wp.boundHeadPresent || (hc.rawHeadPresent && hc.rawHeadVal != wp.boundHeadVal) {
			return CommitResult{}, &RecoveryStateChangedError{
				Operation: "commit",
				Part:      "HEAD",
				Reason:    "HEAD changed after snapshot PrepareCommit",
			}
		}
		if w.indexStore != nil && !index.SnapshotEqualValue(curSnap, wp.boundIdxSnap) {
			return CommitResult{}, &index.ReplacedError{
				Reason: "index changed after snapshot PrepareCommit",
			}
		}
		installIdx = liveIdx.Clone()
		memCol := newInMemoryObjectCollector(w.format, w.objs)
		if len(wp.unpersistedObjects) > 0 {
			if err := memCol.Persist(ctx, wp.unpersistedObjects...); err != nil {
				return CommitResult{}, err
			}
		}
		if _, tErr := installIdx.BuildTree(ctx, memCol); tErr != nil {
			return CommitResult{}, tErr
		}
		toPersist := append(memCol.objects(), wp.Prepared.Commit)
		if err := w.objs.Persist(ctx, toPersist...); err != nil {
			return CommitResult{}, err
		}
		seenID := make(map[object.ID]struct{}, len(toPersist))
		for _, o := range toPersist {
			if _, ok := seenID[o.ID()]; !ok {
				seenID[o.ID()] = struct{}{}
				persistedIDs = append(persistedIDs, o.ID())
			}
		}
		prepared = wp.Prepared
		hc.concludedKind = wp.ConclusionKind
		hc.sequencerAction = wp.SequencerAction
	} else {
		var commitInputIdx *index.Index
		var stagedBlobs []object.Object

		if hasOnly {
			// `--only` partial commit: 1. Commit-input index starts from HEAD's tree (empty
			// when unborn) + selected known paths.
			commitInputIdx = index.New(w.format)
			if validator != nil {
				commitInputIdx.SetValidator(validator)
			}
			if !hc.unborn && hc.curTree != nil {
				if err := commitInputIdx.LoadTree(ctx, bindTree(hc.curTree, w.objs)); err != nil {
					return CommitResult{}, err
				}
			}
			knownOnly := make(map[string]struct{})
			for _, e := range commitInputIdx.Entries() {
				knownOnly[e.Path] = struct{}{}
			}
			for _, e := range liveIdx.Entries() {
				knownOnly[e.Path] = struct{}{}
			}
			b1, sErr := w.stageSelectedPathsIntoIndex(ctx, commitInputIdx, opts.OnlyPaths, true, knownOnly, fl, validator)
			if sErr != nil {
				return CommitResult{}, sErr
			}
			stagedBlobs = append(stagedBlobs, b1...)

			// 2. Install-candidate index starts from liveIdx + same selected path edits,
			//    preserving unrelated staged entries!
			installIdx = liveIdx.Clone()
			b2, sErr2 := w.stageSelectedPathsIntoIndex(ctx, installIdx, opts.OnlyPaths, true, knownOnly, fl, validator)
			if sErr2 != nil {
				return CommitResult{}, sErr2
			}
			stagedBlobs = append(stagedBlobs, b2...)
		} else if exclusiveMode {
			candidate := liveIdx.Clone()
			if validator != nil && candidate.Validator() == nil {
				candidate.SetValidator(validator)
			}
			if hasInclude {
				b, sErr := w.stageSelectedPathsIntoIndex(ctx, candidate, opts.IncludePaths, true, nil, fl, validator)
				if sErr != nil {
					return CommitResult{}, sErr
				}
				stagedBlobs = append(stagedBlobs, b...)
			}
			if opts.CandidateStager != nil {
				b, cErr := opts.CandidateStager.StageCandidate(ctx, candidate, w.ws, w.objs)
				if cErr != nil {
					return CommitResult{}, cErr
				}
				stagedBlobs = append(stagedBlobs, b...)
			}
			commitInputIdx = candidate
			installIdx = candidate
		} else {
			commitInputIdx = liveIdx.Clone()
			installIdx = commitInputIdx
		}

		if err := checkIndexUnmerged(commitInputIdx); err != nil {
			return CommitResult{}, err
		}

		// Collect tree objects in memory first so hooks/message/options refusals happen
		// BEFORE persisting objects.
		memCollector := newInMemoryObjectCollector(w.format, w.objs)
		if len(stagedBlobs) > 0 {
			if err := memCollector.Persist(ctx, stagedBlobs...); err != nil {
				return CommitResult{}, err
			}
		}
		rootTree, tErr := commitInputIdx.BuildTree(ctx, memCollector)
		if tErr != nil {
			return CommitResult{}, tErr
		}

		prepReq := buildPrepareCommitRequest(w.format, rootTree, hc, opts.Prepare)
		prepared, err = merge.PrepareCommit(ctx, memCollector, prepReq)
		if err != nil {
			return CommitResult{}, err
		}

		// Persist all newly created blobs, trees, and the commit BEFORE naming the
		// concluding commit in TransitionRecord.
		toPersist := append(memCollector.objects(), prepared.Commit)
		if err := w.objs.Persist(ctx, toPersist...); err != nil {
			return CommitResult{}, err
		}
		seenID := make(map[object.ID]struct{}, len(toPersist))
		for _, o := range toPersist {
			if _, ok := seenID[o.ID()]; !ok {
				seenID[o.ID()] = struct{}{}
				persistedIDs = append(persistedIDs, o.ID())
			}
		}
	}

	// Under non-exclusive PrepSnapshot mode, re-verify index snapshot has not been
	// replaced while hooks/signing ran.
	if lease == nil && w.indexStore != nil {
		latestSnap, sErr := w.indexStore.ReadIndex(ctx)
		if sErr != nil {
			return CommitResult{Prepared: prepared, PersistedIDs: persistedIDs}, sErr
		}
		if !index.SnapshotEqualValue(latestSnap, curSnap) {
			return CommitResult{Prepared: prepared, PersistedIDs: persistedIDs}, &index.ReplacedError{
				Reason: "index changed during snapshot commit preparation",
			}
		}
	}

	// Build single atomic reference batch moving HEAD / branch.
	headRef := w.effectiveHeadRef()
	var updates []reference.Update
	if hc.detached || hc.branch.IsZero() {
		oldExp := reference.ExpectNoRef()
		if !hc.unborn && hc.curCommitID.IsSet() {
			oldExp = reference.ExpectID(hc.curCommitID)
		}
		updates = append(updates, reference.Update{
			Name:    headRef,
			Old:     oldExp,
			New:     reference.SetDirect(prepared.ID()),
			NoDeref: true,
		})
	} else {
		oldExp := reference.ExpectNoRef()
		if !hc.unborn && hc.curCommitID.IsSet() {
			oldExp = reference.ExpectID(hc.curCommitID)
		}
		updates = append(updates,
			reference.Update{
				Name:    headRef,
				Old:     reference.ExpectTarget(hc.branch),
				New:     reference.Unchanged(),
				NoDeref: true,
			},
			reference.Update{
				Name: hc.branch,
				Old:  oldExp,
				New:  reference.SetDirect(prepared.ID()),
			},
		)
	}
	batch := reference.Batch{Updates: updates}

	// Record durable PhaseConcluding transition BEFORE requesting reference batch!
	conclOp := hc.concludedKind
	if conclOp == "" {
		conclOp = "commit"
	}
	w.coord.frameMu.Lock()
	w.coord.activeTransition = &TransitionRecord{
		Operation:            conclOp,
		Phase:                PhaseConcluding,
		Step:                 hc.sequencerAction.String(),
		ExpectedHeadName:     hc.branch,
		ExpectedHeadSymbolic: !hc.detached && !hc.branch.IsZero(),
		ExpectedHeadID:       hc.curCommitID,
		TargetHeadID:         prepared.ID(),
		ConcludingCommitID:   prepared.ID(),
		BeforeIndex:          liveIdx.Clone(),
		AfterIndex:           installIdx.Clone(),
		PendingBatches:       []reference.Batch{batch},
		RerereSelected:       opts.ConflictRecorder != nil,
	}
	w.coord.frameMu.Unlock()

	// Resolve reflog history message.
	histMsg := merge.FormatCommitHistoryMessage(
		prepared.Context,
		prepared.FinalMessage,
		opts.ReflogActionOverride,
		opts.ExplicitHistoryMessage,
	)
	histIdent := prepared.Committer
	if opts.HistoryActor != nil {
		histIdent.Name = opts.HistoryActor.Name
		histIdent.Email = opts.HistoryActor.Email
		if opts.HistoryActor.When != nil {
			histIdent.When = *opts.HistoryActor.When
		}
	}
	updCtx := WithOwnUpdate(ctx, w)
	updCtx = reflog.WithLogMetadata(updCtx, histIdent, histMsg)
	if opts.HistoryMode == reflog.HistoryAlways {
		updCtx = reflog.WithRecordHistory(updCtx)
	}

	bRes, uErr := w.refs.Update(updCtx, batch)
	if uErr != nil {
		// On failed reference expectation (no mutation happened), clear concluding
		// frame and preserve live index.
		if errors.Is(uErr, reference.ErrWrongOldValue) || errors.Is(uErr, reference.ErrAlreadyExists) || errors.Is(uErr, reference.ErrNotExist) {
			w.coord.frameMu.Lock()
			w.coord.activeTransition = nil
			w.coord.frameMu.Unlock()
		}
		return CommitResult{Prepared: prepared, PersistedIDs: persistedIDs}, uErr
	}

	w.coord.frameMu.Lock()
	if w.coord.activeTransition != nil {
		w.coord.activeTransition.AppliedBatchCount = 1
	}
	w.coord.frameMu.Unlock()

	// Install held candidate index AFTER HEAD move and BEFORE withdrawing state.
	idxUpdated := false
	if lease != nil && installIdx != nil {
		if _, cErr := lease.Commit(ctx, installIdx); cErr != nil {
			return CommitResult{
				Prepared:     prepared,
				PersistedIDs: persistedIDs,
				BatchResult:  bRes,
			}, cErr
		}
		committedLease = true
		idxUpdated = true
	}

	// Run post-commit ConflictRecorder.
	if opts.ConflictRecorder != nil {
		rrSess := w.newMergeRRSession(opts.LockWaitBound)
		defer rrSess.close()
		rrRes, rErr := opts.ConflictRecorder.RecordResolved(ctx, ResolvedRecordRequest{
			Operation:      conclOp,
			Index:          installIdx.Clone(),
			Workspace:      w.ws,
			Objects:        w.objs,
			Filter:         fl,
			LockWaitBound:  opts.LockWaitBound,
			AcquireMergeRR: rrSess.acquire,
		})
		if rErr != nil {
			return CommitResult{
				Prepared:     prepared,
				PersistedIDs: persistedIDs,
				BatchResult:  bRes,
				IndexUpdated: idxUpdated,
			}, rErr
		}
		w.coord.frameMu.Lock()
		if w.coord.activeTransition != nil {
			w.coord.activeTransition.RerereRan = true
			w.coord.activeTransition.HasMergeRR = rrRes.HasMergeRR
			w.coord.activeTransition.MergeRRBytes = bytes.Clone(rrRes.MergeRRBytes)
		}
		w.coord.frameMu.Unlock()
		if rrRes.HasMergeRR {
			if mErr := rrSess.publish(ctx, rrRes.MergeRRBytes); mErr != nil {
				return CommitResult{
					Prepared:     prepared,
					PersistedIDs: persistedIDs,
					BatchResult:  bRes,
					IndexUpdated: idxUpdated,
				}, mErr
			}
		}
	}

	// Withdraw ONLY the concluded step's native state while preserving any
	// enclosing `rebase-merge/*` byte-for-byte.
	if err := w.withdrawConcludedCommitState(ctx, hc.concludedKind, hc.sequencerAction); err != nil {
		return CommitResult{
			Prepared:     prepared,
			PersistedIDs: persistedIDs,
			BatchResult:  bRes,
			IndexUpdated: idxUpdated,
		}, err
	}

	w.coord.frameMu.Lock()
	w.coord.activeTransition = nil
	w.coord.frameMu.Unlock()

	// Invoke PostCommit and PostRewrite hooks: failures are reported without
	// undoing or failing the completed commit!
	var postReports []merge.HookReport
	boundC := object.BindReader(prepared.Commit, w.objs).(object.Commit)
	var cTreeID object.ID
	if cTree, tErr := boundC.Tree(ctx); tErr == nil && cTree != nil {
		cTreeID = cTree.ID()
	}
	var parentIDs []object.ID
	if cParents, pErr := boundC.Parents(ctx); pErr == nil {
		for _, pc := range cParents {
			parentIDs = append(parentIDs, pc.ID())
		}
	}
	hctx := merge.HookContext{
		Tree:           cTreeID,
		Parents:        parentIDs,
		Author:         prepared.Author,
		Committer:      prepared.Committer,
		ContextKind:    prepared.Context,
		Provenance:     prepared.Provenance,
		SourceCommitID: prepared.SourceCommitID,
	}
	if opts.Prepare.Hooks.PostCommit != nil {
		if opts.Prepare.Hooks.SkipPostCommit {
			postReports = append(postReports, merge.HookReport{Role: merge.HookPostCommit, Skipped: true})
		} else {
			out, pErr := opts.Prepare.Hooks.PostCommit.RunPostCommit(ctx, hctx, prepared.ID())
			postReports = append(postReports, merge.HookReport{
				Role:   merge.HookPostCommit,
				Ran:    true,
				Output: bytes.Clone(out),
				Err:    pErr,
			})
		}
	} else if opts.Prepare.Hooks.SkipPostCommit {
		postReports = append(postReports, merge.HookReport{Role: merge.HookPostCommit, Skipped: true})
	}
	if opts.Amend && hc.curCommitID.IsSet() {
		if opts.Prepare.Hooks.PostRewrite != nil {
			if opts.Prepare.Hooks.SkipPostRewrite {
				postReports = append(postReports, merge.HookReport{Role: merge.HookPostRewrite, Skipped: true})
			} else {
				out, rErr := opts.Prepare.Hooks.PostRewrite.RunPostRewrite(ctx, "amend", []merge.RewritePair{{
					OldID: hc.curCommitID,
					NewID: prepared.ID(),
				}})
				postReports = append(postReports, merge.HookReport{
					Role:   merge.HookPostRewrite,
					Ran:    true,
					Output: bytes.Clone(out),
					Err:    rErr,
				})
			}
		} else if opts.Prepare.Hooks.SkipPostRewrite {
			postReports = append(postReports, merge.HookReport{Role: merge.HookPostRewrite, Skipped: true})
		}
	}

	return CommitResult{
		Prepared:        prepared,
		PersistedIDs:    persistedIDs,
		BatchResult:     bRes,
		IndexUpdated:    idxUpdated,
		ConcludedKind:   hc.concludedKind,
		PostHookReports: postReports,
	}, nil
}

func (w *Worktree) withdrawConcludedCommitState(
	ctx context.Context,
	concluded OperationKind,
	seqAction statefiles.SequencerAction,
) error {
	stTree, closer, _, err := w.openWritableState(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = closer.Close() }()

	switch concluded {
	case OpCherryPick:
		return statefiles.ConcludeSequencerStep(WithOwnUpdate(ctx, w), stTree, w.refs, statefiles.SequencerPick)
	case OpRevert:
		return statefiles.ConcludeSequencerStep(WithOwnUpdate(ctx, w), stTree, w.refs, statefiles.SequencerRevert)
	case OpMerge:
		return statefiles.ConcludeMergeState(WithOwnUpdate(ctx, w), stTree, w.refs)
	default:
		_ = seqAction
		// Ordinary / amend / squash commit (including manual commit during a stopped
		// `rebase-merge`!): remove ONLY `SQUASH_MSG`, `MERGE_MSG`, and `AUTO_MERGE`,
		// preserving `rebase-merge/*` byte-for-byte.
		for _, f := range []string{"SQUASH_MSG", "MERGE_MSG"} {
			rErr := stTree.RemoveFile(ctx, f)
			if rErr != nil && !errors.Is(rErr, statefiles.ErrNoEntry) {
				return rErr
			}
		}
		if dErr := statefiles.DeleteRootRef(WithOwnUpdate(ctx, w), w.refs, "AUTO_MERGE"); dErr != nil {
			return dErr
		}
		err = stTree.SyncDir(ctx, ".")
		if err != nil && !errors.Is(err, statefiles.ErrNoEntry) {
			return err
		}
		return nil
	}
}

func (w *Worktree) recoverConcludingCommitLocked(
	ctx context.Context,
	tr *TransitionRecord,
	recorder ConflictRecorder,
	lockWait time.Duration,
) (CommitResult, error) {
	cObj, err := w.objs.Object(ctx, tr.ConcludingCommitID)
	if err != nil {
		return CommitResult{}, err
	}
	c, ok := cObj.(object.Commit)
	if !ok {
		return CommitResult{}, &object.UnexpectedObjectTypeError{ID: tr.ConcludingCommitID, Expected: object.KindCommit, Actual: cObj.Kind()}
	}

	branch, detached, unborn, curID, _, err := w.resolveHeadState(ctx)
	if err != nil {
		return CommitResult{}, err
	}
	if (!detached && !branch.IsZero()) != tr.ExpectedHeadSymbolic || branch != tr.ExpectedHeadName {
		return CommitResult{}, &RecoveryStateChangedError{
			Operation: tr.Operation,
			Phase:     tr.Phase,
			Part:      "HEAD",
			Reason:    "HEAD attachment changed during interrupted commit conclusion",
		}
	}

	var bRes reference.BatchResult
	if curID == tr.ConcludingCommitID && !unborn {
		// Reference batch already landed!
	} else if curID == tr.ExpectedHeadID && len(tr.PendingBatches) > 0 {
		bRes, err = w.refs.Update(WithOwnUpdate(ctx, w), tr.PendingBatches[0])
		if err != nil {
			return CommitResult{}, err
		}
	} else {
		return CommitResult{}, &RecoveryStateChangedError{
			Operation: tr.Operation,
			Phase:     tr.Phase,
			Part:      "HEAD",
			Expected:  tr.ExpectedHeadID.String(),
			Observed:  curID.String(),
			Reason:    "HEAD commit matches neither before-state nor concluding commit",
		}
	}

	idxUpdated := false
	if w.indexStore != nil && tr.AfterIndex != nil {
		lease, lErr := w.indexStore.LockIndex(ctx, lockWait)
		if lErr != nil {
			return CommitResult{}, lErr
		}
		snap := lease.Snapshot()
		curDigest := computeIndexLogicalDigest(w.format, snap.Index)
		beforeDigest := computeIndexLogicalDigest(w.format, tr.BeforeIndex)
		afterDigest := computeIndexLogicalDigest(w.format, tr.AfterIndex)
		if curDigest != afterDigest {
			if curDigest != beforeDigest {
				_ = lease.Rollback()
				return CommitResult{}, &RecoveryStateChangedError{
					Operation: tr.Operation,
					Phase:     tr.Phase,
					Part:      "index",
					Reason:    "index entries match neither before-index nor after-index",
				}
			}
			if _, cErr := lease.Commit(ctx, tr.AfterIndex); cErr != nil {
				_ = lease.Rollback()
				return CommitResult{}, cErr
			}
			idxUpdated = true
		} else {
			_ = lease.Rollback()
		}
	}

	// replay saved MERGE_RR if recorder already ran; otherwise run recorder once
	// after reference update!
	if tr.RerereRan {
		if tr.HasMergeRR {
			if err := w.writeMergeRR(ctx, tr.MergeRRBytes, lockWait); err != nil {
				return CommitResult{}, err
			}
		}
	} else if tr.RerereSelected && recorder != nil {
		rrSess := w.newMergeRRSession(lockWait)
		defer rrSess.close()
		rrRes, rErr := recorder.RecordResolved(ctx, ResolvedRecordRequest{
			Operation:      tr.Operation,
			Index:          tr.AfterIndex.Clone(),
			Workspace:      w.ws,
			Objects:        w.objs,
			Filter:         w.filter,
			LockWaitBound:  lockWait,
			AcquireMergeRR: rrSess.acquire,
		})
		if rErr != nil {
			return CommitResult{}, rErr
		}
		if rrRes.HasMergeRR {
			if err := rrSess.publish(ctx, rrRes.MergeRRBytes); err != nil {
				return CommitResult{}, err
			}
		}
	}

	var seqAct statefiles.SequencerAction
	if tr.Step == "pick" {
		seqAct = statefiles.SequencerPick
	} else if tr.Step == "revert" {
		seqAct = statefiles.SequencerRevert
	}
	if err := w.withdrawConcludedCommitState(ctx, tr.Operation, seqAct); err != nil {
		return CommitResult{}, err
	}

	w.coord.frameMu.Lock()
	w.coord.activeTransition = nil
	w.coord.frameMu.Unlock()

	auth, _ := c.Author(ctx)
	comm, _ := c.Committer(ctx)
	msg, _ := readCommitMessageBytes(ctx, c)
	return CommitResult{
		Prepared: merge.PreparedCommit{
			Commit:       c,
			Author:       auth,
			Committer:    comm,
			FinalMessage: msg,
		},
		BatchResult:   bRes,
		IndexUpdated:  idxUpdated,
		ConcludedKind: tr.Operation,
	}, nil
}

// SquashMergeOptions configures [Worktree.SquashMerge] using plain scalar
// fields whose zero values mean literal off/unset.
type SquashMergeOptions struct {
	Heads             []object.ID
	HeadLabels        []string
	Strategies        []merge.Strategy
	Merge             merge.CommitMergeOptions
	AllowUnrelated    bool
	Commit            bool
	NoFF              bool
	CleanupMode       merge.CleanupMode
	CommentPrefix     string
	AbbrevLen         int
	Filter            Filter
	Ignore            Ignore
	ReadOnly          ReadOnlyRule
	PathValidator     index.EntryValidator
	ConflictRecorder  ConflictRecorder
	AutoUpdateRerere  bool
	PostMerge         PostMergeHook
	ProgramPermission merge.ProgramPermissionChecker
	LockWaitBound     time.Duration
}

// DefaultSquashMergeOptions returns standard squash-merge options initialized
// with [merge.DefaultCommitMergeOptions] and `"#"` comment prefix.
func DefaultSquashMergeOptions() SquashMergeOptions {
	return SquashMergeOptions{
		Merge:         merge.DefaultCommitMergeOptions(),
		CommentPrefix: "#",
	}
}

// SquashMergeResult reports the outcome of [Worktree.SquashMerge].
type SquashMergeResult struct {
	UpToDate        bool
	Clean           bool
	OrigHead        object.ID
	SquashMessage   []byte
	MergeMessage    []byte
	AutoMergeID     object.ID
	Conflicts       []merge.Conflict
	Notices         []merge.Notice
	WrittenPaths    []string
	RemovedPaths    []string
	PersistedIDs    []object.ID
	PostMergeOutput []byte
	PostMergeErr    error
}

// SquashMerge merges `opts.Heads` into w's workspace and index without creating
// a commit, moving HEAD, or writing `MERGE_HEAD` — writing `SQUASH_MSG` (plus
// conflict-hint `MERGE_MSG` and ort `AUTO_MERGE` when conflicted) and invoking
// any selected `PostMerge` hook with squash flag `1`.
func (w *Worktree) SquashMerge(ctx context.Context, opts SquashMergeOptions) (SquashMergeResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.SquashMerge is misuse")
	}
	// Reject explicit Commit or NoFF combined with squash.
	if opts.Commit {
		return SquashMergeResult{}, &merge.InvalidCommitOptionsError{
			Option: "Commit",
			Reason: "cannot combine explicit Commit request with SquashMerge",
		}
	}
	if opts.NoFF {
		return SquashMergeResult{}, &merge.InvalidCommitOptionsError{
			Option: "NoFF",
			Reason: "cannot combine NoFF mode with SquashMerge",
		}
	}
	if len(opts.Heads) == 0 {
		return SquashMergeResult{}, &merge.InvalidMergeOptionsError{
			Option: "Heads",
			Reason: "at least one head is required for SquashMerge",
		}
	}
	if !opts.CleanupMode.Valid() {
		return SquashMergeResult{}, &merge.InvalidCommitOptionsError{
			Option: "CleanupMode",
			Value:  opts.CleanupMode.String(),
			Reason: "unknown commit cleanup mode",
		}
	}
	commentPrefix := opts.CommentPrefix
	if commentPrefix == "" {
		commentPrefix = "#"
	}
	if err := merge.ValidateCommentPrefix(commentPrefix); err != nil {
		return SquashMergeResult{}, err
	}
	if fn, ok := opts.PostMerge.(PostMergeHookFunc); ok && fn == nil {
		return SquashMergeResult{}, &merge.InvalidCommitOptionsError{Option: "PostMerge", Reason: "nil PostMergeHookFunc"}
	}
	if fn, ok := opts.ProgramPermission.(merge.ProgramPermissionCheckerFunc); ok && fn == nil {
		return SquashMergeResult{}, &InvalidOptionsError{Option: "ProgramPermission", Reason: "nil ProgramPermissionCheckerFunc"}
	}
	if opts.PostMerge != nil {
		if ext, ok := opts.PostMerge.(merge.ExternalProgramHook); ok {
			if opts.ProgramPermission == nil {
				return SquashMergeResult{}, &merge.ProgramRefusedError{
					Program: ext.ProgramName(),
					Role:    "post-merge",
					Reason:  "program execution requires a ProgramPermissionChecker",
				}
			}
			if pErr := opts.ProgramPermission.CheckProgramPermission(ctx, ext.ProgramName(), "post-merge"); pErr != nil {
				return SquashMergeResult{}, pErr
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return SquashMergeResult{}, err
	}

	unlockOp, err := w.acquireOpLock(ctx, opts.LockWaitBound)
	if err != nil {
		return SquashMergeResult{}, err
	}
	defer unlockOp()

	if err := w.checkReadyAndOverlapLocked(ctx, OpMerge, false); err != nil {
		return SquashMergeResult{}, err
	}
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return SquashMergeResult{}, err
	}

	_, _, unborn, headID, headTree, err := w.resolveHeadState(ctx)
	if err != nil {
		return SquashMergeResult{}, err
	}
	if unborn || !headID.IsSet() {
		return SquashMergeResult{}, &OperationPreconditionError{
			Operation:    OpMerge,
			Precondition: "born-head",
			Reason:       "cannot squash-merge onto an unborn HEAD",
		}
	}
	headObj, err := w.objs.Object(ctx, headID)
	if err != nil {
		return SquashMergeResult{}, err
	}
	headCommit, ok := headObj.(object.Commit)
	if !ok {
		return SquashMergeResult{}, &object.UnexpectedObjectTypeError{ID: headID, Expected: object.KindCommit, Actual: headObj.Kind()}
	}
	headCommit = object.BindReader(headCommit, w.objs).(object.Commit)

	remoteCommits := make([]object.Commit, 0, len(opts.Heads))
	for _, hid := range opts.Heads {
		ro, oErr := w.objs.Object(ctx, hid)
		if oErr != nil {
			return SquashMergeResult{}, oErr
		}
		peeled, pErr := revision.PeelToKind(ctx, object.BindReader(ro, w.objs), object.KindCommit)
		if pErr != nil {
			return SquashMergeResult{}, pErr
		}
		remoteCommits = append(remoteCommits, peeled.(object.Commit))
	}

	// Record `ORIG_HEAD` once HEAD and target heads resolve.
	if err := w.recordOrigHeadLocked(ctx, headID, opts.LockWaitBound); err != nil {
		return SquashMergeResult{}, err
	}

	// Check up-to-date:
	allAncestors := true
	for _, rc := range remoteCommits {
		anc, aErr := revision.IsAncestor(ctx, rc, headCommit)
		if aErr != nil {
			return SquashMergeResult{}, aErr
		}
		if !anc.IsAncestor {
			allAncestors = false
			break
		}
	}
	if allAncestors {
		return SquashMergeResult{
			UpToDate: true,
			Clean:    true,
			OrigHead: headID,
		}, nil
	}

	// Clean-index check (with `OrigHeadUpdated: true`).
	idxSnap, curIdx, err := w.readCurrentIndexSnapshot(ctx)
	if err != nil {
		return SquashMergeResult{}, err
	}
	if err := w.requireIndexMatchesHeadTree(ctx, curIdx, headTree, OpMerge, true); err != nil {
		return SquashMergeResult{}, err
	}

	// Compute merge result via selected strategies (even when fast-forwardable,
	// SquashMerge installs merged files/index without moving HEAD).
	stratRes, isOrt, err := w.executeMergeStrategies(
		ctx,
		headCommit,
		remoteCommits,
		opts.HeadLabels,
		opts.Strategies,
		opts.Merge,
		opts.AllowUnrelated,
	)
	if err != nil {
		return SquashMergeResult{}, err
	}

	// Format `SQUASH_MSG` over `HEAD..remoteCommits` walk order.
	abbrevFn, err := object.NewIDAbbreviator(w.objs, opts.AbbrevLen, 0, w.format)
	if err != nil {
		abbrevFn = object.UniqueIDAbbreviator(w.objs, 7, 0, w.format)
	}
	var squashEntries []statefiles.SquashCommitEntry
	if _, wErr := revision.Walk(ctx, revision.WalkDefinition{
		Starts:   remoteCommits,
		Excludes: []object.Commit{headCommit},
	}, func(entry revision.WalkEntry) error {
		c := entry.Commit
		auth, aErr := c.Author(ctx)
		if aErr != nil {
			return aErr
		}
		msg, mErr := readCommitMessageBytes(ctx, c)
		if mErr != nil {
			return mErr
		}
		parents, pErr := c.Parents(ctx)
		if pErr != nil {
			return pErr
		}
		var shortParents []string
		if len(parents) >= 2 {
			shortParents = make([]string, len(parents))
			for i, p := range parents {
				sp, sErr := abbrevFn.AbbreviateID(ctx, p.ID())
				if sErr != nil {
					return sErr
				}
				shortParents[i] = sp
			}
		}
		squashEntries = append(squashEntries, statefiles.SquashCommitEntry{
			ID:           c.ID(),
			ShortParents: shortParents,
			Author:       auth,
			Message:      msg,
		})
		return nil
	}); wErr != nil {
		return SquashMergeResult{}, wErr
	}
	squashMsg, err := statefiles.FormatSquashMessage(squashEntries)
	if err != nil {
		return SquashMergeResult{}, err
	}

	// On conflict, build conflict-hint-only `MERGE_MSG` (`\n#
	// Conflicts:\n#\t<path>\n`)!
	var conflictMergeMsg []byte
	if !stratRes.Clean() {
		conflictPaths := collectConflictPaths(stratRes.TreeResult)
		if len(conflictPaths) > 0 {
			conflictMergeMsg = merge.AppendConflictsHint(nil, conflictPaths, commentPrefix, opts.CleanupMode)
		}
	}

	var autoMergeID object.ID
	if isOrt && !stratRes.Clean() && stratRes.Tree != nil {
		autoMergeID = stratRes.Tree.ID()
	}

	instRes, err := w.installMergeTreeLocked(ctx, mergeInstallRequest{
		operation:        OpMerge,
		baseSnap:         idxSnap,
		headTree:         headTree,
		mergeResult:      stratRes.TreeResult,
		contentOpts:      opts.Merge.Tree.Content,
		filter:           opts.Filter,
		ignore:           opts.Ignore,
		readOnly:         opts.ReadOnly,
		pathValidator:    opts.PathValidator,
		conflictRecorder: opts.ConflictRecorder,
		autoUpdateRerere: opts.AutoUpdateRerere,
		lockWaitBound:    opts.LockWaitBound,
		publishState: func(pCtx context.Context, stTree statefiles.WritableStateTree) error {
			return statefiles.WriteMergeState(WithOwnUpdate(pCtx, w), stTree, w.refs, statefiles.MergeState{
				AutoMerge:     autoMergeID,
				SquashMessage: squashMsg,
				Message:       conflictMergeMsg,
				HasMessage:    len(conflictMergeMsg) > 0,
			}, statefiles.WriteOptions{Format: w.format, LockWaitBound: opts.LockWaitBound})
		},
	})
	if err != nil {
		return SquashMergeResult{}, err
	}

	var pmOut []byte
	var pmErr error
	if opts.PostMerge != nil {
		pmOut, pmErr = opts.PostMerge.RunPostMerge(ctx, 1)
	}

	return SquashMergeResult{
		Clean:           stratRes.Clean(),
		OrigHead:        headID,
		SquashMessage:   squashMsg,
		MergeMessage:    conflictMergeMsg,
		AutoMergeID:     autoMergeID,
		Conflicts:       slices.Clone(stratRes.Conflicts),
		Notices:         slices.Clone(stratRes.Notices),
		WrittenPaths:    instRes.writtenPaths,
		RemovedPaths:    instRes.removedPaths,
		PersistedIDs:    instRes.persistedIDs,
		PostMergeOutput: bytes.Clone(pmOut),
		PostMergeErr:    pmErr,
	}, nil
}
