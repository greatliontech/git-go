package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/mail"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/index/dirc"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/merge/statefiles"
	mergetext "github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/notes"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/bisect"
)

// FastForwardMode selects fast-forward policy for [Worktree.Merge].
type FastForwardMode uint8

const (
	// FFAllow (the zero value) fast-forwards when possible and otherwise creates
	// a merge commit.
	FFAllow FastForwardMode = 0
	// FFNo (`--no-ff`) forbids fast-forwarding even when HEAD is an ancestor of
	// the merged head.
	FFNo FastForwardMode = 1
	// FFOnly (`--ff-only`) refuses the merge unless HEAD can fast-forward cleanly.
	FFOnly FastForwardMode = 2
)

// Valid reports whether m is a defined [FastForwardMode].
func (m FastForwardMode) Valid() bool {
	return m <= FFOnly
}

type markerFileSpec struct {
	mode    object.Mode
	content []byte
}

type mergeInstallRequest struct {
	operation        OperationKind
	stepMarker       string
	inSequence       bool
	baseSnap         index.Snapshot
	headTree         object.Tree
	mergeResult      merge.TreeResult
	contentOpts      mergetext.Options
	baseLabel        string
	oursLabel        string
	theirsLabel      string
	filter           Filter
	ignore           Ignore
	readOnly         ReadOnlyRule
	pathValidator    index.EntryValidator
	conflictRecorder ConflictRecorder
	autoUpdateRerere bool
	lockWaitBound    time.Duration
	keepInstalling   bool
	publishState     func(ctx context.Context, stTree statefiles.WritableStateTree) error
}

type mergeInstallResult struct {
	afterIdx     *index.Index
	writtenPaths []string
	removedPaths []string
	persistedIDs []object.ID
	hasMergeRR   bool
	mergeRRBytes []byte
}

func collectConflictPaths(tr merge.TreeResult) []string {
	var paths []string
	for _, c := range tr.Conflicts {
		if c.Path != "" {
			paths = append(paths, c.Path)
		}
	}
	for _, hs := range tr.HigherStages() {
		if hs.Path != "" {
			paths = append(paths, hs.Path)
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}

func (w *Worktree) readCurrentIndexSnapshot(ctx context.Context) (index.Snapshot, *index.Index, error) {
	var snap index.Snapshot
	if w.indexStore != nil {
		var err error
		snap, err = w.indexStore.ReadIndex(ctx)
		if err != nil {
			return index.Snapshot{}, nil, err
		}
	}
	idx := index.New(w.format)
	if snap.Index != nil {
		if snap.Index.Format() != w.format {
			return index.Snapshot{}, nil, &object.FormatMismatchError{Expected: w.format, Actual: snap.Index.Format()}
		}
		idx = snap.Index.Clone()
	}
	return snap, idx, nil
}

func (w *Worktree) requireIndexMatchesHeadTree(
	ctx context.Context,
	curIdx *index.Index,
	headTree object.Tree,
	op OperationKind,
	origUpdated bool,
) error {
	if uErr := checkIndexUnmerged(curIdx); uErr != nil {
		paths := curIdx.ConflictedPaths()
		return &OperationPreconditionError{
			Operation:       op,
			Precondition:    "unmerged-index",
			Paths:           paths,
			OrigHeadUpdated: origUpdated,
			Reason:          "cannot start operation while index has unmerged conflict stages",
			Cause:           uErr,
		}
	}
	var headFlat []StagedEntryView
	if headTree != nil {
		if err := collectFlatTreeEntries(ctx, w.objs, headTree, "", nil, &headFlat); err != nil {
			return err
		}
	}
	var idxFlat []StagedEntryView
	for _, e := range curIdx.Entries() {
		if e.Mode != object.ModeDir && e.Stage == index.StageMerged && !e.Flags.IntentToAdd {
			idxFlat = append(idxFlat, StagedEntryView{Path: e.Path, Mode: e.Mode, ID: e.ID})
		}
	}
	var diffPaths []string
	headMap := make(map[string]StagedEntryView, len(headFlat))
	for _, he := range headFlat {
		headMap[he.Path] = he
	}
	idxMap := make(map[string]StagedEntryView, len(idxFlat))
	for _, ie := range idxFlat {
		idxMap[ie.Path] = ie
		if he, ok := headMap[ie.Path]; !ok || he.Mode != ie.Mode || he.ID != ie.ID {
			diffPaths = append(diffPaths, ie.Path)
		}
	}
	for _, he := range headFlat {
		if _, ok := idxMap[he.Path]; !ok {
			diffPaths = append(diffPaths, he.Path)
		}
	}
	// Stage-0 tree comparison ignores IntentToAdd placeholders that carry no staged tree entry.
	if len(diffPaths) > 0 {
		slices.Sort(diffPaths)
		return &OperationPreconditionError{
			Operation:       op,
			Precondition:    "clean-index",
			Paths:           slices.Compact(diffPaths),
			OrigHeadUpdated: origUpdated,
			Reason:          "your local changes to the following files would be overwritten or index differs from HEAD",
		}
	}
	return nil
}

// checkReadyAndOverlapLocked verifies that any in-process transition is at a
// quiescent ready point and enforces active-operation overlap rules.
func (w *Worktree) checkReadyAndOverlapLocked(
	ctx context.Context,
	requested OperationKind,
	needsSequencerDir bool,
) error {
	w.coord.frameMu.RLock()
	tr := w.coord.activeTransition.Clone()
	w.coord.frameMu.RUnlock()
	if tr != nil && tr.Phase != PhaseReady {
		return &OperationNotReadyError{
			Operation: tr.Operation,
			Phase:     tr.Phase,
			Step:      tr.Step,
			Reason:    "pending transition requires recovery before starting another operation",
		}
	}

	natSt, hasWritable, err := w.readNativeState(ctx)
	if err != nil {
		return err
	}
	if !hasWritable {
		return w.requireWritableState(ctx)
	}
	rawKinds := natSt.Kinds()
	active := make([]OperationKind, len(rawKinds))
	for i, k := range rawKinds {
		active[i] = OperationKind(k)
	}

	switch requested {
	case OpMerge:
		// New merge is refused ONLY when MERGE_HEAD or CHERRY_PICK_HEAD is present.
		if natSt.Merge != nil && len(natSt.Merge.Heads) > 0 {
			return &OperationBusyError{
				Requested:   OpMerge,
				ActiveKinds: active,
				Obstructing: OpMerge,
				Reason:      "MERGE_HEAD already exists",
			}
		}
		if natSt.CherryPickHead.IsSet() || (natSt.Sequencer != nil && natSt.Sequencer.CherryPickHead.IsSet()) {
			return &OperationBusyError{
				Requested:   OpMerge,
				ActiveKinds: active,
				Obstructing: OpCherryPick,
				Reason:      "CHERRY_PICK_HEAD is in progress",
			}
		}

	case OpRebase:
		// New rebase is refused when rebase-merge or rebase-apply (including am)
		// exists.
		if natSt.Rebase != nil {
			return &OperationBusyError{
				Requested:   OpRebase,
				ActiveKinds: active,
				Obstructing: OpRebase,
				Reason:      "a rebase is already in progress",
			}
		}
		if natSt.AM != nil {
			return &OperationBusyError{
				Requested:   OpRebase,
				ActiveKinds: active,
				Obstructing: OpAM,
				Reason:      "an am session (rebase-apply) is already in progress",
			}
		}

	case OpCherryPick, OpRevert:
		// Multi-commit pick/revert needing a new sequencer directory is refused when
		// `sequencer/` already exists; standalone single-commit pick/revert is allowed.
		if needsSequencerDir && natSt.Sequencer != nil && natSt.Sequencer.HasDir {
			obs := OpCherryPick
			if natSt.Sequencer.Action == statefiles.SequencerRevert {
				obs = OpRevert
			}
			return &OperationBusyError{
				Requested:   requested,
				ActiveKinds: active,
				Obstructing: obs,
				Reason:      "sequencer directory already exists",
			}
		}

	case OpAM:
		if natSt.AM != nil {
			return &OperationBusyError{
				Requested:   OpAM,
				ActiveKinds: active,
				Obstructing: OpAM,
				Reason:      "rebase-apply already exists",
			}
		}
		if natSt.Rebase != nil && natSt.Rebase.Backend == statefiles.RebaseBackendApply {
			return &OperationBusyError{
				Requested:   OpAM,
				ActiveKinds: active,
				Obstructing: OpRebase,
				Reason:      "rebase-apply already exists",
			}
		}
	}
	return nil
}

func (w *Worktree) recordOrigHeadLocked(ctx context.Context, headID object.ID, lockWait time.Duration) error {
	rawRefs := reference.RawView(w.refs)
	var oldExp reference.Expectation
	origName := reference.MustNewName("ORIG_HEAD")
	if rawRefs != nil {
		if cur, err := rawRefs.Lookup(ctx, origName); err == nil {
			oldExp = reference.ExpectValue(cur)
		} else {
			oldExp = reference.ExpectNoRef()
		}
	} else {
		oldExp = reference.ExpectAny()
	}

	var newState reference.NewState
	if headID.IsSet() {
		newState = reference.SetDirect(headID)
	} else {
		newState = reference.Delete()
	}
	batch := reference.Batch{
		SkipObjectCheck: true,
		Updates: []reference.Update{{
			Name:    origName,
			Old:     oldExp,
			New:     newState,
			NoDeref: true,
		}},
	}

	// Record recoverable ORIG_HEAD update intent.
	w.coord.frameMu.Lock()
	w.coord.activeTransition = &TransitionRecord{
		Operation:      "orig-head",
		Phase:          PhaseInstalling,
		PendingBatches: []reference.Batch{batch},
	}
	w.coord.frameMu.Unlock()

	var err error
	if headID.IsSet() {
		err = statefiles.SetRootRef(WithOwnUpdate(ctx, w), w.refs, "ORIG_HEAD", headID, statefiles.WriteOptions{
			Format:        w.format,
			LockWaitBound: lockWait,
		})
	} else {
		err = statefiles.DeleteRootRef(WithOwnUpdate(ctx, w), w.refs, "ORIG_HEAD")
	}
	if err != nil {
		return err
	}
	w.coord.frameMu.Lock()
	w.coord.activeTransition = nil
	w.coord.frameMu.Unlock()
	return nil
}

func (w *Worktree) renderConflictMarkerSpec(
	ctx context.Context,
	objs object.Reader,
	c merge.Conflict,
	contentOpts mergetext.Options,
	baseLabel, oursLabel, theirsLabel string,
) (markerFileSpec, bool, error) {
	readStageBytes := func(se *merge.StageEntry) ([]byte, bool, error) {
		if se == nil || !se.ID.IsSet() || se.Mode == object.ModeDir || se.Mode == object.ModeGitlink {
			return nil, false, nil
		}
		data, err := diff.ReaderContentSource(objs).Read(ctx, diff.Side{
			Present: true,
			Path:    c.Path,
			Mode:    se.Mode,
			ID:      se.ID,
		})
		if err != nil {
			return nil, false, err
		}
		return data, true, nil
	}

	// Both ours and theirs regular/executable files -> 3-way marker rendering!
	if c.Ours != nil && c.Theirs != nil &&
		(c.Ours.Mode == object.ModeRegular || c.Ours.Mode == object.ModeExecutable) &&
		(c.Theirs.Mode == object.ModeRegular || c.Theirs.Mode == object.ModeExecutable) {
		var baseBytes []byte
		if c.Base != nil {
			var err error
			baseBytes, _, err = readStageBytes(c.Base)
			if err != nil {
				return markerFileSpec{}, false, err
			}
		}
		oursBytes, _, err := readStageBytes(c.Ours)
		if err != nil {
			return markerFileSpec{}, false, err
		}
		theirsBytes, _, err := readStageBytes(c.Theirs)
		if err != nil {
			return markerFileSpec{}, false, err
		}
		mOpts := fillUnsetMergeTextDefaults(contentOpts)
		res, err := mergetext.Merge(ctx, mOpts, mergetext.Request{
			Path:        c.Path,
			Base:        baseBytes,
			Ours:        oursBytes,
			Theirs:      theirsBytes,
			BaseLabel:   baseLabel,
			OursLabel:   oursLabel,
			TheirsLabel: theirsLabel,
		})
		if err != nil {
			return markerFileSpec{}, false, err
		}
		mode := c.Ours.Mode
		if c.Theirs.Mode == object.ModeExecutable {
			mode = object.ModeExecutable
		}
		content := res.Content
		if res.BinaryConflict && len(content) == 0 {
			// Binary conflict leaves ours bytes in working file as native ort does.
			content = oursBytes
		}
		return markerFileSpec{mode: mode, content: content}, true, nil
	}

	// Modify/delete or one-sided surviving file: materialize the surviving side's
	// content at c.Path (unless directory/file relocated it elsewhere)!
	if len(c.RelocatedPaths) == 0 {
		if c.Ours != nil && c.Ours.Mode != object.ModeDir && c.Ours.Mode != object.ModeGitlink {
			b, ok, err := readStageBytes(c.Ours)
			if err != nil || !ok {
				return markerFileSpec{}, false, err
			}
			return markerFileSpec{mode: c.Ours.Mode, content: b}, true, nil
		}
		if c.Theirs != nil && c.Theirs.Mode != object.ModeDir && c.Theirs.Mode != object.ModeGitlink {
			b, ok, err := readStageBytes(c.Theirs)
			if err != nil || !ok {
				return markerFileSpec{}, false, err
			}
			return markerFileSpec{mode: c.Theirs.Mode, content: b}, true, nil
		}
	}
	return markerFileSpec{}, false, nil
}

func isOrtOrResolveStrategyName(name string) bool {
	switch name {
	case "", merge.StrategyNameOrt, merge.StrategyNameRecursive, merge.StrategyNameSubtree, merge.StrategyNameResolve:
		return true
	default:
		return false
	}
}

func resolveBuiltinWorktreeStrategy(name string) merge.Strategy {
	switch name {
	case "", merge.StrategyNameOrt:
		return merge.OrtStrategy(merge.StrategyNameOrt)
	case merge.StrategyNameRecursive:
		return merge.OrtStrategy(merge.StrategyNameRecursive)
	case merge.StrategyNameSubtree:
		return merge.SubtreeStrategy()
	case merge.StrategyNameResolve:
		return merge.ResolveStrategy()
	case merge.StrategyNameOurs:
		return merge.OursStrategy()
	case merge.StrategyNameOctopus:
		return merge.OctopusStrategy()
	default:
		return nil
	}
}

func preparePickOrRevertCfg(action statefiles.SequencerAction, cfg *pickOrRevertCfg) error {
	stratName := merge.StrategyNameOrt
	if action != statefiles.SequencerRevert && cfg.strategy != nil {
		stratName = cfg.strategy.Name()
	}
	if stratName == merge.StrategyNameResolve && !cfg.mergeOpts.StrategyOverrides.IsZero() {
		return &merge.InvalidMergeOptionsError{
			Option: "Merge.StrategyOverrides",
			Reason: "resolve strategy does not accept strategy-specific options",
		}
	}
	if _, err := cfg.mergeOpts.StrategyOverrides.Apply(cfg.mergeOpts.Tree); err != nil {
		return err
	}
	return nil
}

func restorePickOrRevertCfgFromState(
	action statefiles.SequencerAction,
	seqOpts statefiles.SequencerOptions,
	allowEmptyOverride bool,
	mergeTree opt.Val[merge.TreeOptions],
	author, committer *merge.Actor,
	identityResolver merge.IdentityResolver,
	clock object.Clock,
	signer signature.Signer,
	sigFormats []signature.Format,
	progPerm merge.ProgramPermissionChecker,
	hooks merge.CommitHooks,
	filter Filter,
	ignore Ignore,
	readOnly ReadOnlyRule,
	pathValidator index.EntryValidator,
	conflictRecorder ConflictRecorder,
	autoUpdateRerere opt.Toggle,
	lockWaitBound time.Duration,
) (pickOrRevertCfg, error) {
	emptyRes := merge.EmptyStop
	if seqOpts.DropRedundantCommits {
		emptyRes = merge.EmptyDrop
	} else if seqOpts.KeepRedundantCommits {
		emptyRes = merge.EmptyKeep
	}
	mergeOpts := merge.DefaultCommitMergeOptions()
	if mt, ok := mergeTree.Get(); ok {
		mergeOpts.Tree = mt
	}
	prepOpts := merge.DefaultReplayCommitOptions()
	prepOpts.Author = author
	prepOpts.Committer = committer
	prepOpts.IdentityResolver = identityResolver
	prepOpts.Clock = clock
	prepOpts.Signer = signer
	prepOpts.SignatureFormats = slices.Clone(sigFormats)
	prepOpts.ProgramPermission = progPerm
	prepOpts.Hooks = hooks
	prepOpts.Signoff = seqOpts.Signoff
	prepOpts.RecordOrigin = seqOpts.RecordOrigin
	prepOpts.AllowEmptyMessage = seqOpts.AllowEmptyMessage
	if seqOpts.DefaultMsgCleanup != "" {
		if cm, ok := merge.ParseCleanupMode(seqOpts.DefaultMsgCleanup); ok {
			prepOpts.CleanupMode = cm
		}
	}
	var strat merge.Strategy
	if seqOpts.Strategy != "" {
		strat = resolveBuiltinWorktreeStrategy(seqOpts.Strategy)
	}
	if len(seqOpts.StrategyOptions) > 0 {
		stratName := seqOpts.Strategy
		if stratName == "" {
			stratName = merge.StrategyNameOrt
		}
		if action != statefiles.SequencerRevert && isOrtOrResolveStrategyName(stratName) {
			ov, aErr := merge.ParseTreeStrategyOverrides(stratName, mergeOpts.StrategyOverrides, seqOpts.StrategyOptions)
			if aErr != nil {
				return pickOrRevertCfg{}, aErr
			}
			mergeOpts.StrategyOverrides = ov
		}
	}
	cfg := pickOrRevertCfg{
		noCommit:             seqOpts.NoCommit,
		fastForward:          seqOpts.AllowFF,
		allowEmpty:           seqOpts.AllowEmpty || allowEmptyOverride,
		keepRedundantCommits: seqOpts.KeepRedundantCommits,
		emptyResult:          emptyRes,
		mainline:             seqOpts.Mainline,
		strategy:             strat,
		mergeOpts:            mergeOpts,
		prepareOpts:          prepOpts,
		filter:               filter,
		ignore:               ignore,
		readOnly:             readOnly,
		pathValidator:        pathValidator,
		conflictRecorder:     conflictRecorder,
		autoUpdateRerere:     autoUpdateRerere.Resolve(seqOpts.HasAllowRerereAuto && seqOpts.AllowRerereAuto),
		lockWaitBound:        lockWaitBound,
	}
	if err := preparePickOrRevertCfg(action, &cfg); err != nil {
		return pickOrRevertCfg{}, err
	}
	return cfg, nil
}

func restoreRebaseSequenceOptionsFromState(
	rb *statefiles.RebaseState,
	allowEmpty bool,
	mergeTree opt.Val[merge.TreeOptions],
	author, committer *merge.Actor,
	identityResolver merge.IdentityResolver,
	clock object.Clock,
	signer signature.Signer,
	sigFormats []signature.Format,
	progPerm merge.ProgramPermissionChecker,
	hooks merge.CommitHooks,
) (merge.SequenceOptions, error) {
	seqOpts := merge.DefaultRebaseSequenceOptions()
	seqOpts.AllowEmpty = allowEmpty
	seqOpts.KeepRedundantCommits = rb.Options.KeepRedundantCommits
	if !rb.Options.DropRedundantCommits && !rb.Options.KeepRedundantCommits {
		seqOpts.EmptyResult = merge.EmptyStop
	}
	seqOpts.RescheduleFailedExec = rb.Options.RescheduleFailedExec
	if st := resolveBuiltinWorktreeStrategy(rb.Options.Strategy); st != nil {
		seqOpts.Strategy = st
	}
	if mt, ok := mergeTree.Get(); ok {
		seqOpts.Merge.Tree = mt
	}
	if len(rb.Options.StrategyOpts) > 0 {
		stratName := rb.Options.Strategy
		if stratName == "" {
			stratName = merge.StrategyNameOrt
		}
		if isOrtOrResolveStrategyName(stratName) {
			ov, aErr := merge.ParseTreeStrategyOverrides(stratName, seqOpts.Merge.StrategyOverrides, rb.Options.StrategyOpts)
			if aErr != nil {
				return merge.SequenceOptions{}, aErr
			}
			seqOpts.Merge.StrategyOverrides = ov
		}
	}
	seqOpts.Prepare.Author = author
	seqOpts.Prepare.Committer = committer
	seqOpts.Prepare.IdentityResolver = identityResolver
	seqOpts.Prepare.Clock = clock
	seqOpts.Prepare.Signer = signer
	seqOpts.Prepare.SignatureFormats = slices.Clone(sigFormats)
	seqOpts.Prepare.ProgramPermission = progPerm
	seqOpts.Prepare.Hooks = hooks
	seqOpts.Prepare.Signoff = rb.Options.Signoff
	seqOpts.Prepare.IgnoreDate = rb.Options.IgnoreDate
	seqOpts.Prepare.CommitterDateIsAuthorDate = rb.Options.CDateIsADate
	return seqOpts, nil
}

func (w *Worktree) executeMergeStrategies(
	ctx context.Context,
	ours object.Commit,
	heads []object.Commit,
	headLabels []string,
	strategies []merge.Strategy,
	mergeOpts merge.CommitMergeOptions,
	allowUnrelated bool,
) (merge.StrategyResult, bool, error) {
	if len(strategies) == 0 {
		if len(heads) > 1 {
			strategies = []merge.Strategy{merge.OctopusStrategy()}
		} else {
			strategies = []merge.Strategy{merge.OrtStrategy()}
		}
	}
	if !allowUnrelated && len(heads) == 1 && len(mergeOpts.Bases) == 0 {
		// Check unrelated histories unless OursStrategy is the sole strategy.
		if !(len(strategies) == 1 && strategies[0].Name() == merge.StrategyNameOurs) {
			mb, bErr := revision.MergeBases(ctx, ours, heads[0])
			if bErr != nil {
				return merge.StrategyResult{}, false, bErr
			}
			if len(mb.Bases) == 0 {
				return merge.StrategyResult{}, false, &OperationPreconditionError{
					Operation:       OpMerge,
					Precondition:    "unrelated-histories",
					OrigHeadUpdated: true,
					Reason:          "refusing to merge unrelated histories",
				}
			}
		}
	}

	if !mergeOpts.StrategyOverrides.IsZero() {
		if len(strategies) == 1 && strategies[0] != nil && strategies[0].Name() == merge.StrategyNameResolve {
			return merge.StrategyResult{}, false, &merge.InvalidMergeOptionsError{
				Option: "Merge.StrategyOverrides",
				Reason: "resolve strategy does not accept strategy-specific options",
			}
		}
		if _, aErr := mergeOpts.StrategyOverrides.Apply(mergeOpts.Tree); aErr != nil {
			return merge.StrategyResult{}, false, aErr
		}
	}

	mergeOpts.Tree.MaterializeConflicts = true
	if mergeOpts.Tree.OursLabel == "" {
		mergeOpts.Tree.OursLabel = "HEAD"
	}
	if mergeOpts.Tree.TheirsLabel == "" && len(headLabels) > 0 && headLabels[0] != "" {
		mergeOpts.Tree.TheirsLabel = headLabels[0]
	} else if mergeOpts.Tree.TheirsLabel == "" && len(heads) == 1 {
		mergeOpts.Tree.TheirsLabel = heads[0].ID().String()
	}

	res, attempts, err := merge.RunStrategies(ctx, w.objs, strategies, merge.StrategyRequest{
		Ours:       ours,
		Heads:      heads,
		HeadLabels: headLabels,
		Options:    mergeOpts,
	})
	if err != nil {
		return merge.StrategyResult{}, false, err
	}
	usedOrt := false
	if len(attempts) > 0 {
		lastName := attempts[len(attempts)-1].Name
		usedOrt = lastName == merge.StrategyNameOrt || lastName == merge.StrategyNameRecursive || lastName == merge.StrategyNameSubtree
	}
	return res, usedOrt, nil
}

func collectUnpersistedSubtreeObjects(ctx context.Context, dst object.Checker, r object.Reader, t object.Tree, seen map[object.ID]struct{}, out *[]object.Object) error {
	if t == nil {
		return nil
	}
	if object.BoundReader(t) == nil && r != nil {
		t = bindTree(t, r)
	}
	tid := t.ID()
	if _, ok := seen[tid]; ok {
		return nil
	}
	seen[tid] = struct{}{}
	if dst != nil {
		has, hErr := dst.Has(ctx, tid)
		if hErr != nil {
			return hErr
		}
		if has {
			return nil
		}
	}
	entries, err := t.Entries(ctx)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Mode() == object.ModeGitlink {
			continue
		}
		eid := e.TargetID()
		if _, dup := seen[eid]; dup {
			continue
		}
		if dst != nil {
			has, hErr := dst.Has(ctx, eid)
			if hErr != nil {
				return hErr
			}
			if has {
				seen[eid] = struct{}{}
				continue
			}
		}
		var childObj object.Object
		if obj, hasMem := e.Object(); hasMem && obj != nil {
			if object.HasInMemoryPayload(obj) || object.BoundReader(obj) != nil {
				childObj = obj
			} else if r != nil {
				childObj = object.BindReader(obj, r)
			}
		}
		if childObj == nil {
			if r == nil {
				return &object.MissingObjectError{ID: eid}
			}
			loaded, lErr := r.Object(ctx, eid)
			if lErr != nil {
				return lErr
			}
			if loaded == nil {
				return &object.MissingObjectError{ID: eid}
			}
			childObj = loaded
		}
		if subT, isTree := childObj.(object.Tree); isTree {
			if err := collectUnpersistedSubtreeObjects(ctx, dst, r, subT, seen, out); err != nil {
				return err
			}
		} else {
			seen[eid] = struct{}{}
			*out = append(*out, childObj)
		}
	}
	*out = append(*out, t)
	return nil
}

func (w *Worktree) installMergeTreeLocked(
	ctx context.Context,
	req mergeInstallRequest,
) (mergeInstallResult, error) {
	if w.ws == nil {
		return mergeInstallResult{}, &WorkspaceError{Kind: ErrNoEntry, Op: "install-merge"}
	}
	if w.indexStore == nil {
		return mergeInstallResult{}, &InvalidOptionsError{Option: "IndexStore", Reason: "Worktree has no configured index.Store"}
	}

	fl := req.filter
	if fl == nil {
		fl = w.filter
	}
	if fn, ok := fl.(FilterFunc); ok && fn == nil {
		fl = nil
	}
	ig := req.ignore
	if ig == nil {
		ig = w.ignore
	}
	if fn, ok := ig.(IgnoreFunc); ok && fn == nil {
		ig = nil
	}
	validator := normEntryValidator(req.pathValidator)
	if validator == nil {
		validator = w.PathValidator()
	}
	roRule := normReadOnlyRule(req.readOnly)
	props := w.ws.Properties()
	statOpts := index.DefaultStatOptions()
	statOpts.CheckExecutable = props.SupportsExecutable
	statOpts.SupportSymlinks = props.SupportsSymlinks

	lease, err := w.indexStore.LockIndex(ctx, req.lockWaitBound)
	if err != nil {
		return mergeInstallResult{}, err
	}
	committedLease := false
	defer func() {
		if !committedLease {
			_ = lease.Rollback()
		}
	}()

	curSnap := lease.Snapshot()
	if req.baseSnap.Index != nil && !index.SnapshotEqualValue(curSnap, req.baseSnap) {
		return mergeInstallResult{}, &index.ReplacedError{Reason: "index changed before merge installation"}
	}
	if curSnap.HasMTime {
		statOpts.IndexMTimeSec = curSnap.MTimeSec
		statOpts.IndexMTimeNsec = curSnap.MTimeNsec
	}

	curIdx := index.New(w.format)
	if curSnap.Index != nil {
		curIdx = curSnap.Index.Clone()
	}

	oursEntries := make(map[string]index.Entry)
	trackedSet := make(map[string]struct{})
	for _, e := range curIdx.Entries() {
		if e.Mode != object.ModeDir {
			oursEntries[e.Path] = e
			trackedSet[e.Path] = struct{}{}
		}
	}

	treeReader := object.BoundReader(req.mergeResult.Tree)
	if treeReader == nil {
		treeReader = w.objs
	}
	resultEntries := make(map[string]StagedEntryView)
	if req.mergeResult.Tree != nil {
		var rFlat []StagedEntryView
		if err := collectFlatTreeEntries(ctx, treeReader, req.mergeResult.Tree, "", nil, &rFlat); err != nil {
			return mergeInstallResult{}, err
		}
		for _, re := range rFlat {
			resultEntries[re.Path] = re
		}
	}
	higherByPath := make(map[string][]merge.HigherStageEntry)
	for _, hs := range req.mergeResult.HigherStages() {
		higherByPath[hs.Path] = append(higherByPath[hs.Path], hs)
	}

	allPathsMap := make(map[string]struct{})
	for p := range oursEntries {
		allPathsMap[p] = struct{}{}
	}
	for p := range resultEntries {
		allPathsMap[p] = struct{}{}
	}
	for p := range higherByPath {
		allPathsMap[p] = struct{}{}
	}
	sortedPaths := make([]string, 0, len(allPathsMap))
	for p := range allPathsMap {
		sortedPaths = append(sortedPaths, p)
	}
	slices.Sort(sortedPaths)

	var activePaths []string
	plannedRemovals := make(map[string]struct{})
	for _, p := range sortedPaths {
		re, inR := resultEntries[p]
		_, inH := higherByPath[p]
		_, inO := oursEntries[p]
		var m object.Mode
		if inR {
			m = re.Mode
		}
		if err := CheckWorktreePath(p, m, validator); err != nil {
			return mergeInstallResult{}, err
		}
		if inR || inH {
			activePaths = append(activePaths, p)
		}
		if inO && !inR && !inH {
			plannedRemovals[p] = struct{}{}
		}
	}
	if err := checkRepresentablePaths(activePaths, props); err != nil {
		return mergeInstallResult{}, err
	}

	// Check local-change & untracked overwrite conflicts BEFORE recording intent.
	var conflicts []CheckoutConflict
	for _, p := range sortedPaths {
		re, inR := resultEntries[p]
		_, inH := higherByPath[p]
		oe, inO := oursEntries[p]
		if inO && inR && !inH && oe.Mode == re.Mode && oe.ID == re.ID {
			// Untouched path: preserve unstaged edits!
			continue
		}
		obs, oErr := w.observeFileForBinding(ctx, p, props, fl, re.Mode)
		if oErr != nil {
			return mergeInstallResult{}, oErr
		}
		if inO {
			matches, mErr := w.workspaceFileMatchesIndexEntry(ctx, oe, obs, props, true, statOpts, true)
			if mErr != nil {
				return mergeInstallResult{}, mErr
			}
			if !matches {
				conflicts = append(conflicts, CheckoutConflict{
					Path:   p,
					Cause:  ConflictLocalChange,
					Detail: "your local changes to tracked files would be overwritten by merge",
				})
			}
		} else if inR || inH {
			conf, _, cErr := w.checkWriteObstruction(ctx, p, obs, trackedSet, plannedRemovals, ig, false, false)
			if cErr != nil {
				return mergeInstallResult{}, cErr
			}
			if conf != nil {
				conflicts = append(conflicts, *conf)
			}
		}
	}
	if len(conflicts) > 0 {
		return mergeInstallResult{}, &CheckoutConflictError{
			Conflicts: conflicts,
			Operation: req.operation,
		}
	}

	// Render conflict markers and collect all generated objects to persist BEFORE
	// recording roots.
	oursLbl := req.oursLabel
	if oursLbl == "" {
		oursLbl = "HEAD"
	}
	theirsLbl := req.theirsLabel
	if theirsLbl == "" {
		theirsLbl = "merged"
	}
	baseLbl := req.baseLabel
	if baseLbl == "" {
		baseLbl = "base"
	}
	markerSpecs := make(map[string]markerFileSpec)
	if !req.mergeResult.MaterializedMarkers {
		for _, c := range req.mergeResult.Conflicts {
			ms, hasFile, mErr := w.renderConflictMarkerSpec(ctx, treeReader, c, req.contentOpts, baseLbl, oursLbl, theirsLbl)
			if mErr != nil {
				return mergeInstallResult{}, mErr
			}
			if hasFile {
				markerSpecs[c.Path] = ms
			}
		}
	}

	seenObjs := make(map[object.ID]struct{})
	var toPersist []object.Object
	if req.mergeResult.Tree != nil {
		if err := collectUnpersistedSubtreeObjects(ctx, w.objs, treeReader, req.mergeResult.Tree, seenObjs, &toPersist); err != nil {
			return mergeInstallResult{}, err
		}
	}
	for _, hs := range req.mergeResult.HigherStages() {
		if hs.Mode == object.ModeGitlink || hs.Mode == object.ModeDir {
			continue
		}
		if _, dup := seenObjs[hs.ID]; dup {
			continue
		}
		has, hErr := w.objs.Has(ctx, hs.ID)
		if hErr != nil {
			return mergeInstallResult{}, hErr
		}
		if has {
			seenObjs[hs.ID] = struct{}{}
			continue
		}
		if treeReader == nil {
			return mergeInstallResult{}, &object.MissingObjectError{ID: hs.ID}
		}
		obj, oErr := treeReader.Object(ctx, hs.ID)
		if oErr != nil {
			return mergeInstallResult{}, oErr
		}
		if obj == nil {
			return mergeInstallResult{}, &object.MissingObjectError{ID: hs.ID}
		}
		seenObjs[hs.ID] = struct{}{}
		toPersist = append(toPersist, obj)
	}
	var persistedIDs []object.ID
	if len(toPersist) > 0 {
		if err := w.objs.Persist(ctx, toPersist...); err != nil {
			return mergeInstallResult{}, err
		}
		for _, o := range toPersist {
			persistedIDs = append(persistedIDs, o.ID())
		}
	}

	// Capture `BeforePaths` (and retain first before-images across sequence steps)
	// and record durable `PhaseInstalling`!
	beforePaths := make(map[string]SavedPathState)
	for _, p := range sortedPaths {
		re, inR := resultEntries[p]
		_, inH := higherByPath[p]
		oe, inO := oursEntries[p]
		if inO && inR && !inH && oe.Mode == re.Mode && oe.ID == re.ID {
			continue
		}
		ps, sErr := w.captureSavedPathState(ctx, p, fl)
		if sErr != nil {
			return mergeInstallResult{}, sErr
		}
		beforePaths[p] = ps
	}

	// Precompute planned after-paths (including any outbound FilterSmudge bytes so
	// recovery never re-runs conversions) and logical after-index BEFORE the first
	// removal or write!
	plannedAfterPaths := make(map[string]SavedPathState, len(beforePaths))
	plannedAfterIdx := curIdx.Clone()
	if validator != nil && plannedAfterIdx.Validator() == nil {
		plannedAfterIdx.SetValidator(validator)
	}
	for _, p := range sortedPaths {
		re, inR := resultEntries[p]
		hsList, inH := higherByPath[p]
		ms, hasM := markerSpecs[p]
		oe, inO := oursEntries[p]
		if inO && inR && !inH && !hasM && oe.Mode == re.Mode && oe.ID == re.ID {
			continue
		}
		_, _ = plannedAfterIdx.Remove(p)
		if inH {
			for _, hs := range hsList {
				_, _ = plannedAfterIdx.SetWithOptions(index.Entry{
					Path:  hs.Path,
					Mode:  hs.Mode,
					ID:    hs.ID,
					Stage: index.Stage(hs.Stage),
				}, index.SetOptions{ReplaceDirectoryFile: true})
			}
		} else if inR {
			_, _ = plannedAfterIdx.SetWithOptions(index.Entry{
				Path:  p,
				Mode:  re.Mode,
				ID:    re.ID,
				Stage: index.StageMerged,
			}, index.SetOptions{ReplaceDirectoryFile: true})
		}

		switch {
		case hasM:
			kind := KindRegular
			plannedAfterPaths[p] = SavedPathState{
				Present:       true,
				Kind:          kind,
				Mode:          ms.mode,
				HasExactBytes: true,
				ExactBytes:    bytes.Clone(ms.content),
			}
		case inR:
			ro := false
			if roRule != nil && re.Mode != object.ModeSymlink && re.Mode != object.ModeGitlink {
				var rErr error
				ro, rErr = roRule.IsReadOnly(ctx, p)
				if rErr != nil {
					return mergeInstallResult{}, rErr
				}
			}
			if re.Mode == object.ModeGitlink {
				plannedAfterPaths[p] = SavedPathState{Present: true, Kind: KindDirectory, Mode: object.ModeDir}
			} else if re.Mode == object.ModeSymlink && props.SupportsSymlinks {
				symRaw, sErr := diff.ReaderContentSource(w.objs).Read(ctx, diff.Side{Present: true, Path: p, Mode: re.Mode, ID: re.ID})
				if sErr != nil {
					return mergeInstallResult{}, sErr
				}
				plannedAfterPaths[p] = SavedPathState{
					Present:       true,
					Kind:          KindSymlink,
					Mode:          object.ModeSymlink,
					BlobID:        re.ID,
					SymlinkTarget: string(symRaw),
				}
			} else if fl != nil && re.Mode != object.ModeSymlink {
				rawBlob, rErr := diff.ReaderContentSource(w.objs).Read(ctx, diff.Side{Present: true, Path: p, Mode: re.Mode, ID: re.ID})
				if rErr != nil {
					return mergeInstallResult{}, rErr
				}
				rc, cErr := fl.Convert(ctx, FilterRequest{Path: p, Direction: FilterSmudge, TreeBlobID: re.ID}, bytes.NewReader(rawBlob))
				if cErr != nil {
					return mergeInstallResult{}, cErr
				}
				smudgedBytes, rdErr := io.ReadAll(rc)
				clErr := rc.Close()
				if jErr := errors.Join(rdErr, clErr); jErr != nil {
					return mergeInstallResult{}, jErr
				}
				plannedAfterPaths[p] = SavedPathState{
					Present:       true,
					Kind:          KindRegular,
					Mode:          re.Mode,
					BlobID:        re.ID,
					ReadOnly:      ro,
					HasExactBytes: true,
					ExactBytes:    smudgedBytes,
				}
			} else {
				plannedAfterPaths[p] = SavedPathState{
					Present:              true,
					Kind:                 KindRegular,
					Mode:                 re.Mode,
					BlobID:               re.ID,
					ReadOnly:             ro,
					ReproducibleFromBlob: true,
				}
			}
		default:
			plannedAfterPaths[p] = SavedPathState{Present: false}
		}
	}

	var publishCompleteHook func(context.Context) error
	if req.publishState != nil {
		publishFn := req.publishState
		publishCompleteHook = func(rCtx context.Context) error {
			stTree, closer, _, oErr := w.openWritableState(rCtx)
			if oErr != nil {
				return oErr
			}
			pErr := publishFn(rCtx, stTree)
			_ = closer.Close()
			if pErr != nil {
				return pErr
			}
			return nil
		}
	}

	w.coord.frameMu.Lock()
	if req.inSequence {
		if w.coord.sequenceStartIndex == nil {
			w.coord.sequenceStartIndex = curIdx.Clone()
		}
		if w.coord.sequenceImages == nil {
			w.coord.sequenceImages = make(map[string]SavedPathState)
		}
		for p, ps := range beforePaths {
			if _, alreadySaved := w.coord.sequenceImages[p]; !alreadySaved {
				w.coord.sequenceImages[p] = ps.Clone()
			}
		}
	}
	w.coord.activeTransition = &TransitionRecord{
		Operation:       req.operation,
		Phase:           PhaseInstalling,
		Step:            req.stepMarker,
		BeforeIndex:     curIdx.Clone(),
		AfterIndex:      plannedAfterIdx,
		BeforePaths:     beforePaths,
		AfterPaths:      plannedAfterPaths,
		RerereSelected:  !req.mergeResult.Clean() && req.conflictRecorder != nil,
		LastReadyMarker: req.stepMarker,
		completeHook:    publishCompleteHook,
	}
	w.coord.frameMu.Unlock()

	targetWS := w.ws
	var stagedTreeWS *TreeWorkspace
	if origTreeWS, isTree := w.ws.(*TreeWorkspace); isTree {
		stagedTreeWS = origTreeWS.Clone()
		targetWS = stagedTreeWS
	}

	var removedPaths []string
	var writtenPaths []string
	writtenStats := make(map[string]index.Stat)

	// 1. Removals first.
	for _, p := range sortedPaths {
		_, inR := resultEntries[p]
		_, inH := higherByPath[p]
		_, hasM := markerSpecs[p]
		_, inO := oursEntries[p]
		if inO && !inR && !inH && !hasM {
			if err := targetWS.Remove(ctx, p); err != nil && !errors.Is(err, ErrNoEntry) {
				return mergeInstallResult{}, err
			}
			pruneEmptyAncestorDirs(ctx, targetWS, p)
			removedPaths = append(removedPaths, p)
		}
	}

	// 2. Clean writes + conflict marker writes.
	for _, p := range sortedPaths {
		re, inR := resultEntries[p]
		_, inH := higherByPath[p]
		ms, hasM := markerSpecs[p]
		oe, inO := oursEntries[p]
		if inO && inR && !inH && !hasM && oe.Mode == re.Mode && oe.ID == re.ID {
			continue
		}
		if hasM {
			if err := writeRawOrConvertedFile(ctx, targetWS, props, nil, p, ms.mode, ms.content, object.ID{}, false); err != nil {
				return mergeInstallResult{}, err
			}
			writtenPaths = append(writtenPaths, p)
			continue
		}
		if inR {
			ap := plannedAfterPaths[p]
			if ap.HasExactBytes {
				if err := writeRawOrConvertedFile(ctx, targetWS, props, nil, p, re.Mode, ap.ExactBytes, re.ID, ap.ReadOnly); err != nil {
					return mergeInstallResult{}, err
				}
				if ent, lErr := targetWS.Lstat(ctx, p); lErr == nil {
					writtenStats[p] = index.StatFromObserved(ent.Stat)
				}
			} else {
				st, mErr := materializeTargetEntry(ctx, w.objs, targetWS, props, nil, p, re.Mode, re.ID, ap.ReadOnly, true, true, nil)
				if mErr != nil {
					return mergeInstallResult{}, mErr
				}
				writtenStats[p] = st
			}
			writtenPaths = append(writtenPaths, p)
		}
	}

	// 3. Build `afterIdx` with clean stage-0 entries + higher stages `1..3`.
	afterIdx := curIdx.Clone()
	if validator != nil && afterIdx.Validator() == nil {
		afterIdx.SetValidator(validator)
	}
	for _, p := range sortedPaths {
		re, inR := resultEntries[p]
		hsList, inH := higherByPath[p]
		oe, inO := oursEntries[p]
		if inO && inR && !inH && oe.Mode == re.Mode && oe.ID == re.ID {
			continue
		}
		_, _ = afterIdx.Remove(p)
		if inH {
			for _, hs := range hsList {
				_, _ = afterIdx.SetWithOptions(index.Entry{
					Path:  hs.Path,
					Mode:  hs.Mode,
					ID:    hs.ID,
					Stage: index.Stage(hs.Stage),
				}, index.SetOptions{ReplaceDirectoryFile: true})
			}
		} else if inR {
			st, hasSt := writtenStats[p]
			_, _ = afterIdx.SetWithOptions(index.Entry{
				Path:  p,
				Mode:  re.Mode,
				ID:    re.ID,
				Stage: index.StageMerged,
				Stat:  st,
			}, index.SetOptions{ReplaceDirectoryFile: true, KeepStat: hasSt})
		}
	}

	// 4. Invoke post-installation ConflictRecorder when the merge stopped with
	//    unresolved conflicts.
	rrSess := w.newMergeRRSession(req.lockWaitBound)
	defer rrSess.close()
	var rrRes ConflictRecordResult
	if !req.mergeResult.Clean() && req.conflictRecorder != nil {
		confPaths := collectConflictPaths(req.mergeResult)
		var rErr error
		rrRes, rErr = req.conflictRecorder.RecordConflicts(ctx, ConflictRecordRequest{
			Operation:       req.operation,
			ConflictedPaths: confPaths,
			Index:           afterIdx.Clone(),
			Workspace:       targetWS,
			Objects:         w.objs,
			Filter:          fl,
			AutoUpdate:      req.autoUpdateRerere,
			LockWaitBound:   req.lockWaitBound,
			AcquireMergeRR:  rrSess.acquire,
		})
		if rErr != nil {
			return mergeInstallResult{}, rErr
		}
		if err := w.stageRecorderAutoUpdates(ctx, targetWS, props, fl, afterIdx, &rrRes, &persistedIDs); err != nil {
			return mergeInstallResult{}, err
		}
	}

	afterPaths := make(map[string]SavedPathState, len(beforePaths))
	for p := range beforePaths {
		ps, sErr := captureWorkspacePathStateFromWS(ctx, targetWS, w.format, p, fl)
		if sErr != nil {
			return mergeInstallResult{}, sErr
		}
		afterPaths[p] = ps
	}
	w.coord.frameMu.Lock()
	if w.coord.activeTransition != nil {
		w.coord.activeTransition.AfterIndex = afterIdx.Clone()
		w.coord.activeTransition.AfterPaths = afterPaths
		w.coord.activeTransition.RerereRan = !req.mergeResult.Clean() && req.conflictRecorder != nil
		w.coord.activeTransition.HasMergeRR = rrRes.HasMergeRR
		w.coord.activeTransition.MergeRRBytes = bytes.Clone(rrRes.MergeRRBytes)
	}
	w.coord.frameMu.Unlock()

	if stagedTreeWS != nil {
		w.ws.(*TreeWorkspace).replaceStateFrom(stagedTreeWS)
	}
	if _, err := lease.Commit(ctx, afterIdx); err != nil {
		return mergeInstallResult{}, err
	}
	committedLease = true

	if rrRes.HasMergeRR {
		if err := rrSess.publish(ctx, rrRes.MergeRRBytes); err != nil {
			return mergeInstallResult{}, err
		}
	}
	if req.publishState != nil {
		stTree, closer, _, oErr := w.openWritableState(ctx)
		if oErr != nil {
			return mergeInstallResult{}, oErr
		}
		pErr := req.publishState(ctx, stTree)
		_ = closer.Close()
		if pErr != nil {
			return mergeInstallResult{}, pErr
		}
	}

	// Mark transition `PhaseReady` (or clear if clean/committing) AFTER files,
	// index, and native state are durable.
	w.coord.frameMu.Lock()
	if req.keepInstalling {
		// Caller continues into commit conclusion within the same locked call.
	} else if !req.mergeResult.Clean() {
		if w.coord.activeTransition != nil {
			w.coord.activeTransition.Phase = PhaseReady
		}
	} else {
		w.coord.activeTransition = nil
	}
	w.coord.frameMu.Unlock()

	return mergeInstallResult{
		afterIdx:     afterIdx,
		writtenPaths: writtenPaths,
		removedPaths: removedPaths,
		persistedIDs: persistedIDs,
		hasMergeRR:   rrRes.HasMergeRR,
		mergeRRBytes: rrRes.MergeRRBytes,
	}, nil
}

func (w *Worktree) restoreSavedPathStates(ctx context.Context, targetStates map[string]SavedPathState) error {
	if w.ws == nil || len(targetStates) == 0 {
		return nil
	}
	props := w.ws.Properties()
	targetWS := w.ws
	var stagedTreeWS *TreeWorkspace
	if origTreeWS, isTree := w.ws.(*TreeWorkspace); isTree {
		stagedTreeWS = origTreeWS.Clone()
		targetWS = stagedTreeWS
	}

	keys := make([]string, 0, len(targetStates))
	for p := range targetStates {
		keys = append(keys, p)
	}
	slices.Sort(keys)

	// Removals first, then restorations.
	for _, p := range keys {
		ps := targetStates[p]
		if !ps.Present {
			if err := targetWS.Remove(ctx, p); err != nil && !errors.Is(err, ErrNoEntry) {
				return err
			}
			pruneEmptyAncestorDirs(ctx, targetWS, p)
		}
	}
	for _, p := range keys {
		ps := targetStates[p]
		if !ps.Present {
			continue
		}
		switch ps.Kind {
		case KindDirectory:
			if err := targetWS.MkdirAll(ctx, p); err != nil {
				return err
			}
		case KindSymlink:
			if err := writeRawOrConvertedFile(ctx, targetWS, props, nil, p, object.ModeSymlink, []byte(ps.SymlinkTarget), ps.BlobID, false); err != nil {
				return err
			}
		case KindRegular:
			if ps.HasExactBytes {
				if err := writeRawOrConvertedFile(ctx, targetWS, props, nil, p, ps.Mode, ps.ExactBytes, ps.BlobID, ps.ReadOnly); err != nil {
					return err
				}
			} else if ps.ReproducibleFromBlob && ps.BlobID.IsSet() {
				var fl Filter
				if ps.Smudged {
					fl = w.filter
				}
				if _, err := materializeTargetEntry(ctx, w.objs, targetWS, props, fl, p, ps.Mode, ps.BlobID, ps.ReadOnly, true, true, nil); err != nil {
					return err
				}
			}
		}
	}
	if stagedTreeWS != nil {
		w.ws.(*TreeWorkspace).replaceStateFrom(stagedTreeWS)
	}
	return nil
}

// MergeOptions configures [Worktree.Merge] using plain scalar fields whose zero
// values mean literal off/unset.
type MergeOptions struct {
	Heads                  []object.ID
	HeadLabels             []string
	FastForward            FastForwardMode
	NoCommit               bool
	Autostash              bool
	AllowUnrelated         bool
	Strategies             []merge.Strategy
	Merge                  merge.CommitMergeOptions
	PrimaryBranches        []reference.Name
	Prepare                merge.PrepareCommitRequest
	ReflogActionOverride   string
	ExplicitHistoryMessage string
	Filter                 Filter
	Ignore                 Ignore
	ReadOnly               ReadOnlyRule
	PathValidator          index.EntryValidator
	ConflictRecorder       ConflictRecorder
	AutoUpdateRerere       bool
	PostMerge              PostMergeHook
	LockWaitBound          time.Duration
}

// DefaultMergeOptions returns standard worktree merge options initialized with
// [FFAllow], [merge.DefaultCommitMergeOptions], and [merge.DefaultPrepareCommitRequest].
func DefaultMergeOptions() MergeOptions {
	return MergeOptions{
		FastForward: FFAllow,
		Merge:       merge.DefaultCommitMergeOptions(),
		Prepare:     merge.DefaultPrepareCommitRequest(),
	}
}

// MergeResult reports the completed or stopped outcome of [Worktree.Merge].
type MergeResult struct {
	UpToDate            bool
	FastForward         bool
	Stopped             bool
	Clean               bool
	CommitID            object.ID
	OrigHead            object.ID
	AutoMergeID         object.ID
	AutostashID         object.ID
	AutostashConflicted bool
	MergeMessage        []byte
	Conflicts           []merge.Conflict
	Notices             []merge.Notice
	WrittenPaths        []string
	RemovedPaths        []string
	PersistedIDs        []object.ID
	PostMergeOutput     []byte
	PostMergeErr        error
}

// Merge merges `opts.Heads` into w's current branch or detached HEAD —
// handling up-to-date, fast-forward, real committing merge, `--no-commit`,
// `--autostash`, and conflicted stops with exact native state projection.
func (w *Worktree) Merge(ctx context.Context, opts MergeOptions) (MergeResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.Merge is misuse")
	}
	if !opts.FastForward.Valid() {
		return MergeResult{}, &InvalidOptionsError{
			Option: "FastForward",
			Value:  fmt.Sprintf("%d", opts.FastForward),
			Reason: "unrecognized FastForwardMode",
		}
	}
	if len(opts.Heads) == 0 {
		return MergeResult{}, &merge.InvalidMergeOptionsError{
			Option: "Heads",
			Reason: "at least one head is required for Merge",
		}
	}
	if fn, ok := opts.PostMerge.(PostMergeHookFunc); ok && fn == nil {
		return MergeResult{}, &merge.InvalidCommitOptionsError{Option: "PostMerge", Reason: "nil PostMergeHookFunc"}
	}
	if fn, ok := opts.Prepare.ProgramPermission.(merge.ProgramPermissionCheckerFunc); ok && fn == nil {
		return MergeResult{}, &InvalidOptionsError{Option: "Prepare.ProgramPermission", Reason: "nil ProgramPermissionCheckerFunc"}
	}
	if opts.PostMerge != nil {
		if ext, ok := opts.PostMerge.(merge.ExternalProgramHook); ok {
			if opts.Prepare.ProgramPermission == nil {
				return MergeResult{}, &merge.ProgramRefusedError{
					Program: ext.ProgramName(),
					Role:    "post-merge",
					Reason:  "program execution requires a ProgramPermissionChecker",
				}
			}
			if pErr := opts.Prepare.ProgramPermission.CheckProgramPermission(ctx, ext.ProgramName(), "post-merge"); pErr != nil {
				return MergeResult{}, pErr
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return MergeResult{}, err
	}

	unlockOp, err := w.acquireOpLock(ctx, opts.LockWaitBound)
	if err != nil {
		return MergeResult{}, err
	}
	defer unlockOp()

	if err := w.checkReadyAndOverlapLocked(ctx, OpMerge, false); err != nil {
		return MergeResult{}, err
	}
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return MergeResult{}, err
	}

	branch, detached, unborn, headID, headTree, err := w.resolveHeadState(ctx)
	if err != nil {
		return MergeResult{}, err
	}

	// Peel remote heads to commits while keeping original unpeeled IDs (e.g.
	// annotated tags) for `MERGE_HEAD`.
	peeledRemotes := make([]object.Commit, 0, len(opts.Heads))
	for _, hid := range opts.Heads {
		ro, oErr := w.objs.Object(ctx, hid)
		if oErr != nil {
			return MergeResult{}, oErr
		}
		peeled, pErr := revision.PeelToKind(ctx, object.BindReader(ro, w.objs), object.KindCommit)
		if pErr != nil {
			return MergeResult{}, pErr
		}
		peeledRemotes = append(peeledRemotes, peeled.(object.Commit))
	}

	// Unborn HEAD fast-forward when allowed and single remote head!
	if unborn {
		if opts.FastForward == FFNo || opts.NoCommit || len(peeledRemotes) != 1 {
			return MergeResult{}, &OperationPreconditionError{
				Operation:    OpMerge,
				Precondition: "born-head",
				Reason:       "cannot perform non-fast-forward merge on unborn HEAD",
			}
		}
		targetC := peeledRemotes[0]
		targetTree, tErr := targetC.Tree(ctx)
		if tErr != nil {
			return MergeResult{}, tErr
		}
		plan, pErr := w.PlanCheckout(ctx, CheckoutOptions{
			Mode:          CheckoutTwoTree,
			TargetTree:    targetTree,
			Filter:        opts.Filter,
			Ignore:        opts.Ignore,
			ReadOnly:      opts.ReadOnly,
			PathValidator: opts.PathValidator,
			UseStatCache:  true,
			Stat:          index.DefaultStatOptions(),
			LockWaitBound: opts.LockWaitBound,
		})
		if pErr != nil {
			return MergeResult{}, pErr
		}
		if len(plan.Conflicts) > 0 {
			return MergeResult{}, &CheckoutConflictError{Conflicts: slices.Clone(plan.Conflicts), Operation: OpMerge}
		}
		headRef := w.effectiveHeadRef()
		var updates []reference.Update
		if detached || branch.IsZero() {
			updates = append(updates, reference.Update{
				Name: headRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(targetC.ID()), NoDeref: true,
			})
		} else {
			updates = append(updates,
				reference.Update{Name: headRef, Old: reference.ExpectTarget(branch), New: reference.Unchanged(), NoDeref: true},
				reference.Update{Name: branch, Old: reference.ExpectNoRef(), New: reference.SetDirect(targetC.ID())},
			)
		}
		if _, uErr := w.refs.Update(WithOwnUpdate(ctx, w), reference.Batch{Updates: updates}); uErr != nil {
			return MergeResult{}, uErr
		}
		var switchedVal reference.Value
		if detached || branch.IsZero() {
			switchedVal = reference.MustDirect(targetC.ID())
		} else {
			switchedVal = reference.MustSymbolic(branch)
		}
		coRes, aErr := w.applyCheckoutPlanLocked(ctx, plan, ApplyPlanOptions{
			LockWaitBound: opts.LockWaitBound,
			SwitchedHead:  opt.Of(switchedVal),
		})
		if aErr != nil {
			return MergeResult{}, aErr
		}
		var pmOut []byte
		var pmErr error
		if opts.PostMerge != nil {
			pmOut, pmErr = opts.PostMerge.RunPostMerge(ctx, 0)
		}
		return MergeResult{
			FastForward:     true,
			Clean:           true,
			CommitID:        targetC.ID(),
			WrittenPaths:    coRes.WrittenPaths,
			RemovedPaths:    coRes.RemovedPaths,
			PostMergeOutput: bytes.Clone(pmOut),
			PostMergeErr:    pmErr,
		}, nil
	}

	hObj, err := w.objs.Object(ctx, headID)
	if err != nil {
		return MergeResult{}, err
	}
	headCommit, ok := hObj.(object.Commit)
	if !ok {
		return MergeResult{}, &object.UnexpectedObjectTypeError{ID: headID, Expected: object.KindCommit, Actual: hObj.Kind()}
	}
	headCommit = object.BindReader(headCommit, w.objs).(object.Commit)

	// Record `ORIG_HEAD` at merge start BEFORE fast-forward, up-to-date, or
	// cleanliness checks.
	if err := w.recordOrigHeadLocked(ctx, headID, opts.LockWaitBound); err != nil {
		return MergeResult{}, err
	}

	// Reduce heads:
	indAll, err := revision.Independent(ctx, append([]object.Commit{headCommit}, peeledRemotes...)...)
	if err != nil {
		return MergeResult{}, err
	}
	headSubsumed := true
	var reducedRemotes []object.Commit
	for _, c := range indAll.Commits {
		if c.ID() == headCommit.ID() {
			headSubsumed = false
		} else {
			reducedRemotes = append(reducedRemotes, c)
		}
	}

	// Up-to-date check (`!headSubsumed && len(reducedRemotes) == 0`): Uses checkout
	// local-change exemption!
	if !headSubsumed && len(reducedRemotes) == 0 && opts.FastForward != FFNo {
		return MergeResult{
			UpToDate: true,
			Clean:    true,
			CommitID: headID,
			OrigHead: headID,
		}, nil
	}

	// Capture autostash if requested and dirty.
	var autostashID object.ID
	if opts.Autostash {
		actor := w.fallbackStashActor(opts.Prepare)
		capRes, cErr := w.captureStashInternal(ctx, CaptureStashOptions{
			Author:        merge.ActorFromIdentity(actor),
			Committer:     merge.ActorFromIdentity(actor),
			Filter:        opts.Filter,
			Ignore:        opts.Ignore,
			PathValidator: opts.PathValidator,
			LockWaitBound: opts.LockWaitBound,
		}, true)
		if cErr != nil {
			return MergeResult{OrigHead: headID}, cErr
		}
		if !capRes.NoChanges {
			autostashID = capRes.StashCommit.ID()
			// Clean tracked index and files to headTree before merge!
			if _, rErr := w.applyResetToTreeLocked(ctx, headTree, opts.Filter, opts.ReadOnly, opts.PathValidator, opts.LockWaitBound); rErr != nil {
				return MergeResult{OrigHead: headID, AutostashID: autostashID}, rErr
			}
		}
	}

	// Fast-forward path (`headSubsumed && len(reducedRemotes) == 1 && FastForward
	// != FFNo && !NoCommit`): Uses checkout's local-change rules rather than
	// requiring `I == H`!
	if headSubsumed && len(reducedRemotes) == 1 && opts.FastForward != FFNo && !opts.NoCommit {
		targetC := reducedRemotes[0]
		targetTree, tErr := targetC.Tree(ctx)
		if tErr != nil {
			return MergeResult{OrigHead: headID}, tErr
		}
		plan, pErr := w.PlanCheckout(ctx, CheckoutOptions{
			Mode:            CheckoutTwoTree,
			TargetTree:      targetTree,
			AllowInProgress: true,
			Filter:          opts.Filter,
			Ignore:          opts.Ignore,
			ReadOnly:        opts.ReadOnly,
			PathValidator:   opts.PathValidator,
			UseStatCache:    true,
			Stat:            index.DefaultStatOptions(),
			LockWaitBound:   opts.LockWaitBound,
		})
		if pErr != nil {
			return MergeResult{OrigHead: headID}, pErr
		}
		if len(plan.Conflicts) > 0 {
			return MergeResult{OrigHead: headID}, &CheckoutConflictError{
				Conflicts: slices.Clone(plan.Conflicts),
				Operation: OpMerge,
			}
		}

		headRef := w.effectiveHeadRef()
		var updates []reference.Update
		if detached || branch.IsZero() {
			updates = append(updates, reference.Update{
				Name: headRef, Old: reference.ExpectID(headID), New: reference.SetDirect(targetC.ID()), NoDeref: true,
			})
		} else {
			updates = append(updates,
				reference.Update{Name: headRef, Old: reference.ExpectTarget(branch), New: reference.Unchanged(), NoDeref: true},
				reference.Update{Name: branch, Old: reference.ExpectID(headID), New: reference.SetDirect(targetC.ID())},
			)
		}
		label := targetC.ID().String()
		if len(opts.HeadLabels) > 0 && opts.HeadLabels[0] != "" {
			label = opts.HeadLabels[0]
		}
		histMsg := opts.ExplicitHistoryMessage
		if histMsg == "" {
			prefix := "merge " + label
			if opts.ReflogActionOverride != "" {
				prefix = opts.ReflogActionOverride
			}
			histMsg = merge.NormalizeHistoryMessage(prefix + ": Fast-forward")
		}
		updCtx := WithOwnUpdate(ctx, w)
		updCtx = reflog.WithLogMetadata(updCtx, w.fallbackStashActor(opts.Prepare), histMsg)
		if _, uErr := w.refs.Update(updCtx, reference.Batch{Updates: updates}); uErr != nil {
			return MergeResult{OrigHead: headID}, uErr
		}

		var switchedVal reference.Value
		if detached || branch.IsZero() {
			switchedVal = reference.MustDirect(targetC.ID())
		} else {
			switchedVal = reference.MustSymbolic(branch)
		}
		coRes, aErr := w.applyCheckoutPlanLocked(ctx, plan, ApplyPlanOptions{
			LockWaitBound: opts.LockWaitBound,
			SwitchedHead:  opt.Of(switchedVal),
		})
		if aErr != nil {
			return MergeResult{OrigHead: headID}, aErr
		}

		autostashConf := false
		if autostashID.IsSet() {
			asRes, asErr := w.applyStashLocked(ctx, ApplyStashOptions{
				StashID:        autostashID,
				AutostashOwner: OpMerge,
				Merge:          merge.DefaultTreeOptions(),
				Filter:         opts.Filter,
				Ignore:         opts.Ignore,
				LockWaitBound:  opts.LockWaitBound,
			}, false)
			if asErr != nil || !asRes.Clean {
				autostashConf = true
				_ = w.saveStashCommitToStackLocked(ctx, autostashID, w.fallbackStashActor(opts.Prepare), "merge autostash")
			}
		}

		var pmOut []byte
		var pmErr error
		if opts.PostMerge != nil {
			pmOut, pmErr = opts.PostMerge.RunPostMerge(ctx, 0)
		}
		return MergeResult{
			FastForward:         true,
			Clean:               true,
			CommitID:            targetC.ID(),
			OrigHead:            headID,
			AutostashID:         autostashID,
			AutostashConflicted: autostashConf,
			WrittenPaths:        coRes.WrittenPaths,
			RemovedPaths:        coRes.RemovedPaths,
			PostMergeOutput:     bytes.Clone(pmOut),
			PostMergeErr:        pmErr,
		}, nil
	}

	if opts.FastForward == FFOnly {
		return MergeResult{OrigHead: headID}, &OperationPreconditionError{
			Operation:       OpMerge,
			Precondition:    "ff-only",
			OrigHeadUpdated: true,
			Reason:          "not possible to fast-forward, aborting",
		}
	}

	// Real merge (including `--no-commit` and `--no-ff`): require `I == H`.
	idxSnap, curIdx, err := w.readCurrentIndexSnapshot(ctx)
	if err != nil {
		return MergeResult{OrigHead: headID}, err
	}
	if err := w.requireIndexMatchesHeadTree(ctx, curIdx, headTree, OpMerge, true); err != nil {
		return MergeResult{OrigHead: headID}, err
	}

	if len(reducedRemotes) == 0 {
		// `--no-ff` when remote is already an ancestor (e.g. `merge --no-ff HEAD` or ancestor):
		reducedRemotes = slices.Clone(peeledRemotes)
	}

	stratRes, isOrt, err := w.executeMergeStrategies(
		ctx,
		headCommit,
		reducedRemotes,
		opts.HeadLabels,
		opts.Strategies,
		opts.Merge,
		opts.AllowUnrelated,
	)
	if err != nil {
		return MergeResult{OrigHead: headID}, err
	}

	// Assemble default merge message (`MERGE_MSG`).
	mergeMsg := bytes.Clone(opts.Prepare.Message)
	if len(mergeMsg) == 0 {
		label := opts.Heads[0].String()
		if len(opts.HeadLabels) > 0 && opts.HeadLabels[0] != "" {
			label = fmt.Sprintf("branch '%s'", opts.HeadLabels[0])
		} else {
			label = fmt.Sprintf("commit '%s'", label)
		}
		suppressTarget := !branch.IsZero() && slices.Contains(opts.PrimaryBranches, branch)
		if !detached && !branch.IsZero() && !suppressTarget {
			shortInto := strings.TrimPrefix(branch.String(), "refs/heads/")
			mergeMsg = []byte(fmt.Sprintf("Merge %s into %s\n", label, shortInto))
		} else {
			mergeMsg = []byte(fmt.Sprintf("Merge %s\n", label))
		}
	}
	commentPrefix := opts.Prepare.CommentPrefix
	if commentPrefix == "" {
		commentPrefix = "#"
	}
	if !stratRes.Clean() {
		mergeMsg = merge.AppendConflictsHint(
			mergeMsg,
			collectConflictPaths(stratRes.TreeResult),
			commentPrefix,
			opts.Prepare.CleanupMode,
		)
	} else if len(mergeMsg) > 0 && mergeMsg[len(mergeMsg)-1] != '\n' {
		mergeMsg = append(mergeMsg, '\n')
	}

	var autoMergeID object.ID
	if isOrt && (!stratRes.Clean() || opts.NoCommit) && stratRes.Tree != nil {
		autoMergeID = stratRes.Tree.ID()
	}

	needNativeStop := !stratRes.Clean() || opts.NoCommit
	instRes, err := w.installMergeTreeLocked(ctx, mergeInstallRequest{
		operation:        OpMerge,
		baseSnap:         idxSnap,
		headTree:         headTree,
		mergeResult:      stratRes.TreeResult,
		contentOpts:      opts.Merge.Tree.Content,
		oursLabel:        opts.Merge.Tree.OursLabel,
		theirsLabel:      opts.Merge.Tree.TheirsLabel,
		baseLabel:        stratRes.BaseLabel,
		filter:           opts.Filter,
		ignore:           opts.Ignore,
		readOnly:         opts.ReadOnly,
		pathValidator:    opts.PathValidator,
		conflictRecorder: opts.ConflictRecorder,
		autoUpdateRerere: opts.AutoUpdateRerere,
		lockWaitBound:    opts.LockWaitBound,
		keepInstalling:   !needNativeStop,
		publishState: func(pCtx context.Context, stTree statefiles.WritableStateTree) error {
			if !needNativeStop {
				return nil
			}
			// Preserve original unpeeled `opts.Heads` in `MERGE_HEAD`!
			return statefiles.WriteMergeState(WithOwnUpdate(pCtx, w), stTree, w.refs, statefiles.MergeState{
				Heads:      slices.Clone(opts.Heads),
				NoFF:       opts.FastForward == FFNo,
				HasMode:    true,
				Message:    mergeMsg,
				HasMessage: true,
				OrigHead:   headID,
				AutoMerge:  autoMergeID,
				AutoStash:  autostashID,
			}, statefiles.WriteOptions{Format: w.format, LockWaitBound: opts.LockWaitBound})
		},
	})
	if err != nil {
		return MergeResult{OrigHead: headID, AutostashID: autostashID}, err
	}

	if needNativeStop {
		return MergeResult{
			Stopped:      true,
			Clean:        stratRes.Clean(),
			OrigHead:     headID,
			AutoMergeID:  autoMergeID,
			AutostashID:  autostashID,
			MergeMessage: mergeMsg,
			Conflicts:    slices.Clone(stratRes.Conflicts),
			Notices:      slices.Clone(stratRes.Notices),
			WrittenPaths: instRes.writtenPaths,
			RemovedPaths: instRes.removedPaths,
			PersistedIDs: instRes.persistedIDs,
		}, nil
	}

	// Clean committing merge: build & publish merge commit `[headCommit, reducedRemotes...]`!
	var parents []object.Commit
	if opts.FastForward == FFNo {
		parents = append([]object.Commit{headCommit}, reducedRemotes...)
	} else {
		parents = indAll.Commits
	}
	prepReq := opts.Prepare
	prepReq.Format = w.format
	prepReq.Tree = stratRes.Tree
	prepReq.Parents = parents
	prepReq.Context = merge.CommitContextMerge
	prepReq.AllowEmpty = true
	if len(prepReq.Message) == 0 {
		prepReq.Message = mergeMsg
		if prepReq.Provenance == "" {
			prepReq.Provenance = merge.ProvenanceMerge
		}
	} else {
		prepReq.Message = mergeMsg
		if prepReq.Provenance == "" {
			prepReq.Provenance = merge.ProvenanceMessage
		}
	}
	prepared, err := merge.PrepareCommit(ctx, w.objs, prepReq)
	if err != nil {
		w.coord.frameMu.Lock()
		w.coord.activeTransition = nil
		w.coord.frameMu.Unlock()
		return MergeResult{OrigHead: headID}, err
	}
	if err := w.objs.Persist(ctx, prepared.Commit); err != nil {
		return MergeResult{OrigHead: headID}, err
	}
	persisted := append(slices.Clone(instRes.persistedIDs), prepared.ID())

	label := opts.Heads[0].String()
	if len(opts.HeadLabels) > 0 && opts.HeadLabels[0] != "" {
		label = opts.HeadLabels[0]
	}
	stratName := merge.StrategyNameOrt
	if len(opts.Strategies) > 0 {
		stratName = opts.Strategies[0].Name()
	}
	histMsg := opts.ExplicitHistoryMessage
	if histMsg == "" {
		prefix := "merge " + label
		if opts.ReflogActionOverride != "" {
			prefix = opts.ReflogActionOverride
		}
		histMsg = merge.NormalizeHistoryMessage(fmt.Sprintf("%s: Merge made by the '%s' strategy.", prefix, stratName))
	}
	if err := w.concludeStepCommitLocked(ctx, OpMerge, branch, detached, headID, prepared.ID(), prepared.Committer, histMsg, nil); err != nil {
		return MergeResult{OrigHead: headID, PersistedIDs: persisted}, err
	}

	autostashConf := false
	if autostashID.IsSet() {
		asRes, asErr := w.applyStashLocked(ctx, ApplyStashOptions{
			StashID:        autostashID,
			AutostashOwner: OpMerge,
			Merge:          merge.DefaultTreeOptions(),
			Filter:         opts.Filter,
			Ignore:         opts.Ignore,
			LockWaitBound:  opts.LockWaitBound,
		}, false)
		if asErr != nil || !asRes.Clean {
			autostashConf = true
			_ = w.saveStashCommitToStackLocked(ctx, autostashID, prepared.Committer, "merge autostash")
		}
	}

	var pmOut []byte
	var pmErr error
	if opts.PostMerge != nil {
		pmOut, pmErr = opts.PostMerge.RunPostMerge(ctx, 0)
	}
	return MergeResult{
		Clean:               true,
		CommitID:            prepared.ID(),
		OrigHead:            headID,
		AutostashID:         autostashID,
		AutostashConflicted: autostashConf,
		MergeMessage:        prepared.FinalMessage,
		Notices:             slices.Clone(stratRes.Notices),
		WrittenPaths:        instRes.writtenPaths,
		RemovedPaths:        instRes.removedPaths,
		PersistedIDs:        persisted,
		PostMergeOutput:     bytes.Clone(pmOut),
		PostMergeErr:        pmErr,
	}, nil
}

func (w *Worktree) fallbackStashActor(prep merge.PrepareCommitRequest) object.Identity {
	if prep.Committer != nil {
		var when object.RecordedTime
		if prep.Committer.When != nil {
			when = *prep.Committer.When
		}
		return object.Identity{Name: prep.Committer.Name, Email: prep.Committer.Email, When: when}
	}
	return object.Identity{
		Name:  "git stash",
		Email: "git@stash",
		When:  object.RecordedTime{Seconds: 0, OffsetMinutes: 0},
	}
}

func (w *Worktree) applyResetToTreeLocked(
	ctx context.Context,
	targetTree object.Tree,
	fl Filter,
	ro ReadOnlyRule,
	validator index.EntryValidator,
	lockWait time.Duration,
) (CheckoutResult, error) {
	plan, err := w.PlanCheckout(ctx, CheckoutOptions{
		Mode:            CheckoutReset,
		TargetTree:      targetTree,
		AllowInProgress: true,
		Filter:          fl,
		ReadOnly:        ro,
		PathValidator:   validator,
		LockWaitBound:   lockWait,
	})
	if err != nil {
		return CheckoutResult{}, err
	}
	return w.applyCheckoutPlanLocked(ctx, plan, ApplyPlanOptions{LockWaitBound: lockWait})
}

func (w *Worktree) buildHeadAdvanceBatch(
	branch reference.Name,
	detached bool,
	oldID object.ID,
	newID object.ID,
) reference.Batch {
	headRef := w.effectiveHeadRef()
	oldExp := reference.ExpectNoRef()
	if oldID.IsSet() {
		oldExp = reference.ExpectID(oldID)
	}
	if detached || branch.IsZero() {
		return reference.Batch{
			Updates: []reference.Update{{
				Name:    headRef,
				Old:     oldExp,
				New:     reference.SetDirect(newID),
				NoDeref: true,
			}},
		}
	}
	return reference.Batch{
		Updates: []reference.Update{
			{
				Name:    headRef,
				Old:     reference.ExpectTarget(branch),
				New:     reference.Unchanged(),
				NoDeref: true,
			},
			{
				Name: branch,
				Old:  oldExp,
				New:  reference.SetDirect(newID),
			},
		},
	}
}

func (w *Worktree) advanceHeadOrBranchLocked(
	ctx context.Context,
	branch reference.Name,
	detached bool,
	oldID object.ID,
	newID object.ID,
	actor object.Identity,
	histMsg string,
) error {
	batch := w.buildHeadAdvanceBatch(branch, detached, oldID, newID)
	updCtx := WithOwnUpdate(ctx, w)
	updCtx = reflog.WithLogMetadata(updCtx, actor, histMsg)
	_, err := w.refs.Update(updCtx, batch)
	return err
}

func (w *Worktree) concludeStepCommitLocked(
	ctx context.Context,
	op OperationKind,
	branch reference.Name,
	detached bool,
	oldID object.ID,
	newID object.ID,
	actor object.Identity,
	histMsg string,
	postCleanup func(context.Context) error,
) error {
	batch := w.buildHeadAdvanceBatch(branch, detached, oldID, newID)
	w.coord.frameMu.Lock()
	w.coord.activeTransition = &TransitionRecord{
		Operation:          op,
		Phase:              PhaseConcluding,
		ExpectedHeadID:     oldID,
		ConcludingCommitID: newID,
		PendingBatches:     []reference.Batch{batch},
		completeHook:       postCleanup,
	}
	w.coord.frameMu.Unlock()

	updCtx := reflog.WithLogMetadata(WithOwnUpdate(ctx, w), actor, histMsg)
	if _, err := w.refs.Update(updCtx, batch); err != nil {
		return err
	}
	w.coord.frameMu.Lock()
	if w.coord.activeTransition != nil {
		w.coord.activeTransition.AppliedBatchCount = 1
	}
	w.coord.frameMu.Unlock()

	if postCleanup != nil {
		if err := postCleanup(ctx); err != nil {
			return err
		}
	}
	w.coord.frameMu.Lock()
	w.coord.activeTransition = nil
	w.coord.frameMu.Unlock()
	return nil
}

// CherryPickOptions configures [Worktree.CherryPick] using plain scalar fields
// whose zero values mean literal off/unset.
type CherryPickOptions struct {
	Commits              []object.ID
	NoCommit             bool
	FastForward          bool
	AllowEmpty           bool
	KeepRedundantCommits bool
	EmptyResult          merge.EmptyPolicy
	Mainline             int
	Strategy             merge.Strategy
	Merge                merge.CommitMergeOptions
	Prepare              merge.ReplayCommitOptions
	AbbrevLen            int
	AlwaysWriteSequencer bool
	Filter               Filter
	Ignore               Ignore
	ReadOnly             ReadOnlyRule
	PathValidator        index.EntryValidator
	ConflictRecorder     ConflictRecorder
	AutoUpdateRerere     bool
	LockWaitBound        time.Duration
}

// DefaultCherryPickOptions returns standard worktree cherry-pick options.
func DefaultCherryPickOptions() CherryPickOptions {
	return CherryPickOptions{
		EmptyResult: merge.EmptyStop,
		Merge:       merge.DefaultCommitMergeOptions(),
		Prepare:     merge.DefaultReplayCommitOptions(),
	}
}

// RevertOptions configures [Worktree.Revert] using plain scalar fields whose
// zero values mean literal off/unset.
type RevertOptions struct {
	Commits              []object.ID
	NoCommit             bool
	AllowEmpty           bool
	KeepRedundantCommits bool
	EmptyResult          merge.EmptyPolicy
	Mainline             int
	Merge                merge.CommitMergeOptions
	Prepare              merge.ReplayCommitOptions
	AbbrevLen            int
	AlwaysWriteSequencer bool
	Filter               Filter
	Ignore               Ignore
	ReadOnly             ReadOnlyRule
	PathValidator        index.EntryValidator
	ConflictRecorder     ConflictRecorder
	AutoUpdateRerere     bool
	LockWaitBound        time.Duration
}

// DefaultRevertOptions returns standard worktree revert options.
func DefaultRevertOptions() RevertOptions {
	return RevertOptions{
		EmptyResult: merge.EmptyStop,
		Merge:       merge.DefaultCommitMergeOptions(),
		Prepare:     merge.DefaultReplayCommitOptions(),
	}
}

// SequenceOpResult reports the completed or stopped outcome of
// [Worktree.CherryPick], [Worktree.Revert], [Worktree.Continue], or
// [Worktree.Skip].
type SequenceOpResult struct {
	Clean           bool
	Stopped         bool
	StopReason      merge.SequenceStopReason
	StoppedCommit   object.ID
	StoppedPatch    int
	TipCommitID     object.ID
	CompletedSteps  []object.ID
	AMStepOutcomes  []AMStepOutcome
	PostHookReports []merge.HookReport
	AutoMergeID     object.ID
	MergeMessage    []byte
	Conflicts       []merge.Conflict
	Notices         []merge.Notice
	WrittenPaths    []string
	RemovedPaths    []string
	PersistedIDs    []object.ID
}

// CherryPick applies one or more commits onto w's current branch or detached
// HEAD — using standalone state files for a single explicit commit and
// `.git/sequencer/` for multi-commit sequences.
func (w *Worktree) CherryPick(ctx context.Context, opts CherryPickOptions) (SequenceOpResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.CherryPick is misuse")
	}
	if len(opts.Commits) == 0 {
		return SequenceOpResult{}, &InvalidOptionsError{Option: "Commits", Reason: "at least one commit is required"}
	}
	if !opts.EmptyResult.Valid() {
		return SequenceOpResult{}, &InvalidOptionsError{Option: "EmptyResult", Reason: "unknown EmptyPolicy"}
	}
	cfg := pickOrRevertCfg{
		noCommit:             opts.NoCommit,
		fastForward:          opts.FastForward,
		allowEmpty:           opts.AllowEmpty,
		keepRedundantCommits: opts.KeepRedundantCommits,
		emptyResult:          opts.EmptyResult,
		mainline:             opts.Mainline,
		strategy:             opts.Strategy,
		mergeOpts:            opts.Merge,
		prepareOpts:          opts.Prepare,
		abbrevLen:            opts.AbbrevLen,
		alwaysWriteSequencer: opts.AlwaysWriteSequencer,
		filter:               opts.Filter,
		ignore:               opts.Ignore,
		readOnly:             opts.ReadOnly,
		pathValidator:        opts.PathValidator,
		conflictRecorder:     opts.ConflictRecorder,
		autoUpdateRerere:     opts.AutoUpdateRerere,
		lockWaitBound:        opts.LockWaitBound,
	}
	if err := preparePickOrRevertCfg(statefiles.SequencerPick, &cfg); err != nil {
		return SequenceOpResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return SequenceOpResult{}, err
	}
	return w.runPickOrRevertSequence(ctx, statefiles.SequencerPick, opts.Commits, cfg)
}

// Revert reverts one or more commits onto w's current branch or detached HEAD.
func (w *Worktree) Revert(ctx context.Context, opts RevertOptions) (SequenceOpResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.Revert is misuse")
	}
	if len(opts.Commits) == 0 {
		return SequenceOpResult{}, &InvalidOptionsError{Option: "Commits", Reason: "at least one commit is required"}
	}
	if !opts.EmptyResult.Valid() {
		return SequenceOpResult{}, &InvalidOptionsError{Option: "EmptyResult", Reason: "unknown EmptyPolicy"}
	}
	cfg := pickOrRevertCfg{
		noCommit:             opts.NoCommit,
		allowEmpty:           opts.AllowEmpty,
		keepRedundantCommits: opts.KeepRedundantCommits,
		emptyResult:          opts.EmptyResult,
		mainline:             opts.Mainline,
		mergeOpts:            opts.Merge,
		prepareOpts:          opts.Prepare,
		abbrevLen:            opts.AbbrevLen,
		alwaysWriteSequencer: opts.AlwaysWriteSequencer,
		filter:               opts.Filter,
		ignore:               opts.Ignore,
		readOnly:             opts.ReadOnly,
		pathValidator:        opts.PathValidator,
		conflictRecorder:     opts.ConflictRecorder,
		autoUpdateRerere:     opts.AutoUpdateRerere,
		lockWaitBound:        opts.LockWaitBound,
	}
	if err := preparePickOrRevertCfg(statefiles.SequencerRevert, &cfg); err != nil {
		return SequenceOpResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return SequenceOpResult{}, err
	}
	return w.runPickOrRevertSequence(ctx, statefiles.SequencerRevert, opts.Commits, cfg)
}

type pickOrRevertCfg struct {
	noCommit             bool
	fastForward          bool
	allowEmpty           bool
	keepRedundantCommits bool
	emptyResult          merge.EmptyPolicy
	mainline             int
	strategy             merge.Strategy
	mergeOpts            merge.CommitMergeOptions
	prepareOpts          merge.ReplayCommitOptions
	abbrevLen            int
	alwaysWriteSequencer bool
	filter               Filter
	ignore               Ignore
	readOnly             ReadOnlyRule
	pathValidator        index.EntryValidator
	conflictRecorder     ConflictRecorder
	autoUpdateRerere     bool
	lockWaitBound        time.Duration
}

func (w *Worktree) runPickOrRevertSequence(
	ctx context.Context,
	action statefiles.SequencerAction,
	commitIDs []object.ID,
	cfg pickOrRevertCfg,
) (SequenceOpResult, error) {
	unlockOp, err := w.acquireOpLock(ctx, cfg.lockWaitBound)
	if err != nil {
		return SequenceOpResult{}, err
	}
	defer unlockOp()

	opKind := OpCherryPick
	if action == statefiles.SequencerRevert {
		opKind = OpRevert
	}
	useSeqDir := len(commitIDs) > 1 || cfg.alwaysWriteSequencer
	if err := w.checkReadyAndOverlapLocked(ctx, opKind, useSeqDir); err != nil {
		return SequenceOpResult{}, err
	}
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return SequenceOpResult{}, err
	}

	branch, detached, unborn, curHeadID, curHeadTree, err := w.resolveHeadState(ctx)
	if err != nil {
		return SequenceOpResult{}, err
	}

	idxSnap, curIdx, err := w.readCurrentIndexSnapshot(ctx)
	if err != nil {
		return SequenceOpResult{}, err
	}
	// Committing pick/revert requires the index to match HEAD, whereas
	// no-commit pick/revert requires only zero unmerged stages.
	if cfg.noCommit {
		if uErr := checkIndexUnmerged(curIdx); uErr != nil {
			return SequenceOpResult{}, &OperationPreconditionError{
				Operation:    opKind,
				Precondition: "unmerged-index",
				Reason:       "cannot run no-commit pick/revert with unmerged index entries",
				Cause:        uErr,
			}
		}
	} else {
		if err := w.requireIndexMatchesHeadTree(ctx, curIdx, curHeadTree, opKind, false); err != nil {
			return SequenceOpResult{}, err
		}
	}

	commits := make([]object.Commit, len(commitIDs))
	todoEntries := make([]statefiles.SequencerTodoEntry, len(commitIDs))
	for i, cid := range commitIDs {
		co, oErr := w.objs.Object(ctx, cid)
		if oErr != nil {
			return SequenceOpResult{}, oErr
		}
		peeled, pErr := revision.PeelToKind(ctx, object.BindReader(co, w.objs), object.KindCommit)
		if pErr != nil {
			return SequenceOpResult{}, pErr
		}
		c := peeled.(object.Commit)
		commits[i] = c
		msg, mErr := readCommitMessageBytes(ctx, c)
		if mErr != nil {
			return SequenceOpResult{}, mErr
		}
		todoEntries[i] = statefiles.SequencerTodoEntry{
			Action:  action,
			ID:      c.ID(),
			Subject: formatOnelineSubject(msg),
		}
	}

	// Write `sequencer/` BEFORE applying first commit when multi-commit.
	if useSeqDir {
		todoBytes, tErr := statefiles.FormatSequencerTodo(ctx, w.objs, todoEntries, cfg.abbrevLen)
		if tErr != nil {
			return SequenceOpResult{}, tErr
		}
		headIDForFile := curHeadID
		if !headIDForFile.IsSet() {
			headIDForFile, _ = w.format.NullID()
		}
		stratName := ""
		if action != statefiles.SequencerRevert && cfg.strategy != nil {
			stratName = cfg.strategy.Name()
		}
		var persistedStratOpts []string
		if isOrtOrResolveStrategyName(stratName) {
			effOverrides := cfg.mergeOpts.StrategyOverrides
			if effOverrides.Whitespace == 0 {
				if ws, ok := lines.WhitespaceFlagsOf(cfg.mergeOpts.Tree.Content.Identity); ok && ws != lines.WhitespaceNone {
					effOverrides.Whitespace = ws
				}
			}
			persistedStratOpts = effOverrides.FormatTokens()
		}
		seqOpts := statefiles.SequencerOptions{
			NoCommit:             cfg.noCommit,
			AllowEmpty:           cfg.allowEmpty,
			AllowEmptyMessage:    cfg.prepareOpts.AllowEmptyMessage,
			DropRedundantCommits: cfg.emptyResult == merge.EmptyDrop,
			KeepRedundantCommits: cfg.keepRedundantCommits || cfg.emptyResult == merge.EmptyKeep,
			Signoff:              cfg.prepareOpts.Signoff,
			RecordOrigin:         cfg.prepareOpts.RecordOrigin,
			AllowFF:              cfg.fastForward,
			AllowRerereAuto:      cfg.autoUpdateRerere,
			HasAllowRerereAuto:   cfg.autoUpdateRerere,
			Mainline:             cfg.mainline,
			StrategyOptions:      persistedStratOpts,
		}
		if cfg.strategy != nil {
			seqOpts.Strategy = cfg.strategy.Name()
		}
		stTree, closer, _, oErr := w.openWritableState(ctx)
		if oErr != nil {
			return SequenceOpResult{}, oErr
		}
		wErr := statefiles.WriteSequencerState(WithOwnUpdate(ctx, w), stTree, w.refs, statefiles.SequencerState{
			HasDir:         true,
			Head:           headIDForFile,
			AbortSafety:    curHeadID,
			HasAbortSafety: true,
			Opts:           seqOpts,
			HasOpts:        true,
			Todo:           todoBytes,
		}, statefiles.WriteOptions{Format: w.format, LockWaitBound: cfg.lockWaitBound})
		_ = closer.Close()
		if wErr != nil {
			return SequenceOpResult{}, wErr
		}
		w.coord.frameMu.Lock()
		w.coord.sequenceStartIndex = curIdx.Clone()
		w.coord.sequenceImages = make(map[string]SavedPathState)
		w.coord.frameMu.Unlock()
	} else {
		w.coord.frameMu.Lock()
		w.coord.sequenceStartIndex = nil
		w.coord.sequenceImages = nil
		w.coord.frameMu.Unlock()
	}

	var out SequenceOpResult
	out.TipCommitID = curHeadID
	_ = idxSnap

	for stepIdx, srcCommit := range commits {
		stepRes, stopped, sErr := w.executeSinglePickOrRevertLocked(
			ctx,
			action,
			srcCommit,
			branch,
			detached,
			unborn,
			out.TipCommitID,
			useSeqDir,
			cfg,
		)
		if sErr != nil {
			return out, sErr
		}
		out.WrittenPaths = append(out.WrittenPaths, stepRes.WrittenPaths...)
		out.RemovedPaths = append(out.RemovedPaths, stepRes.RemovedPaths...)
		out.PersistedIDs = append(out.PersistedIDs, stepRes.PersistedIDs...)
		out.Notices = append(out.Notices, stepRes.Notices...)
		if stopped {
			out.Stopped = true
			out.Clean = false
			out.StopReason = stepRes.StopReason
			out.StoppedCommit = srcCommit.ID()
			out.AutoMergeID = stepRes.AutoMergeID
			out.MergeMessage = stepRes.MergeMessage
			out.Conflicts = stepRes.Conflicts
			return out, nil
		}
		out.TipCommitID = stepRes.TipCommitID
		unborn = !out.TipCommitID.IsSet()
		out.CompletedSteps = append(out.CompletedSteps, srcCommit.ID())

		if useSeqDir {
			stTree, closer, _, oErr := w.openWritableState(ctx)
			if oErr != nil {
				return out, oErr
			}
			if stepIdx == len(commits)-1 {
				err = statefiles.ClearSequencerState(WithOwnUpdate(ctx, w), stTree, w.refs)
			} else {
				err = statefiles.AdvanceSequencerState(ctx, stTree, out.TipCommitID, statefiles.WriteOptions{
					Format:        w.format,
					LockWaitBound: cfg.lockWaitBound,
				})
			}
			_ = closer.Close()
			if err != nil {
				return out, err
			}
		}
	}

	if useSeqDir {
		w.coord.frameMu.Lock()
		w.coord.sequenceImages = nil
		w.coord.sequenceStartIndex = nil
		w.coord.frameMu.Unlock()
	}
	out.Clean = true
	return out, nil
}

func (w *Worktree) executeSinglePickOrRevertLocked(
	ctx context.Context,
	action statefiles.SequencerAction,
	srcCommit object.Commit,
	branch reference.Name,
	detached bool,
	unborn bool,
	curTipID object.ID,
	inSeqDir bool,
	cfg pickOrRevertCfg,
) (SequenceOpResult, bool, error) {
	opKind := OpCherryPick
	if action == statefiles.SequencerRevert {
		opKind = OpRevert
	}

	idxSnap, curIdx, err := w.readCurrentIndexSnapshot(ctx)
	if err != nil {
		return SequenceOpResult{}, false, err
	}

	// `--no-commit` path: Uses current index tree as `ours` without creating a
	// commit or moving HEAD!
	if cfg.noCommit {
		memCol := newInMemoryObjectCollector(w.format, w.objs)
		oursTree, tErr := curIdx.BuildTree(ctx, memCol)
		if tErr != nil {
			return SequenceOpResult{}, false, tErr
		}
		parents, pErr := srcCommit.Parents(ctx)
		if pErr != nil {
			return SequenceOpResult{}, false, pErr
		}
		var parentTree object.Tree
		var mainlineParentID object.ID
		if len(parents) > 1 {
			if cfg.mainline <= 0 || cfg.mainline > len(parents) {
				return SequenceOpResult{}, false, &merge.InvalidMergeOptionsError{
					Option: "Mainline",
					Reason: "merge commit requires valid 1-based Mainline parent",
				}
			}
			mp := object.BindReader(parents[cfg.mainline-1], w.objs).(object.Commit)
			mainlineParentID = mp.ID()
			parentTree, err = mp.Tree(ctx)
			if err != nil {
				return SequenceOpResult{}, false, err
			}
		} else if len(parents) == 1 {
			p0 := object.BindReader(parents[0], w.objs).(object.Commit)
			parentTree, err = p0.Tree(ctx)
			if err != nil {
				return SequenceOpResult{}, false, err
			}
		}
		srcTree, sErr := srcCommit.Tree(ctx)
		if sErr != nil {
			return SequenceOpResult{}, false, sErr
		}

		var baseT, theirsT object.Tree
		if action == statefiles.SequencerPick {
			baseT = bindTree(parentTree, memCol)
			theirsT = bindTree(srcTree, memCol)
		} else {
			baseT = bindTree(srcTree, memCol)
			theirsT = bindTree(parentTree, memCol)
		}
		tOpts := cfg.mergeOpts.Tree
		ov := cfg.mergeOpts.StrategyOverrides
		appliedTree, aErr := ov.Apply(tOpts)
		if aErr != nil {
			return SequenceOpResult{}, false, aErr
		}
		tOpts = appliedTree
		tOpts.MaterializeConflicts = true
		if tOpts.OursLabel == "" {
			tOpts.OursLabel = "HEAD"
		}
		srcMsg, _ := readCommitMessageBytes(ctx, srcCommit)
		srcSubj := formatOnelineSubject(srcMsg)
		if tOpts.TheirsLabel == "" {
			if action == statefiles.SequencerRevert {
				tOpts.TheirsLabel = "parent of " + srcCommit.ID().String()[:7] + " (" + srcSubj + ")"
			} else {
				tOpts.TheirsLabel = srcCommit.ID().String()[:7] + " (" + srcSubj + ")"
			}
		}
		tRes, mErr := merge.Trees(ctx, memCol, baseT, oursTree, theirsT, tOpts)
		if mErr != nil {
			return SequenceOpResult{}, false, mErr
		}

		var msgBytes []byte
		if action == statefiles.SequencerRevert {
			msgBytes = merge.FormatRevertMessage(srcSubj, srcCommit.ID(), len(parents) > 1, mainlineParentID)
		} else {
			msgBytes = srcMsg
		}
		cPrefix := cfg.prepareOpts.CommentPrefix
		if cPrefix == "" {
			cPrefix = "#"
		}
		if !tRes.Clean() {
			msgBytes = merge.AppendConflictsHint(msgBytes, collectConflictPaths(tRes), cPrefix, cfg.prepareOpts.CleanupMode)
		}

		var autoMergeID object.ID
		if !tRes.Clean() && tRes.Tree != nil {
			autoMergeID = tRes.Tree.ID()
		}

		// A no-commit cherry-pick omits CHERRY_PICK_HEAD, whereas revert writes
		// REVERT_HEAD on conflict or clean no-commit application.
		var cpHead, rvHead object.ID
		if action == statefiles.SequencerRevert {
			rvHead = srcCommit.ID()
		}

		instRes, iErr := w.installMergeTreeLocked(ctx, mergeInstallRequest{
			operation:        opKind,
			inSequence:       inSeqDir,
			baseSnap:         idxSnap,
			mergeResult:      tRes,
			contentOpts:      tOpts.Content,
			oursLabel:        tOpts.OursLabel,
			theirsLabel:      tOpts.TheirsLabel,
			filter:           cfg.filter,
			ignore:           cfg.ignore,
			readOnly:         cfg.readOnly,
			pathValidator:    cfg.pathValidator,
			conflictRecorder: cfg.conflictRecorder,
			autoUpdateRerere: cfg.autoUpdateRerere,
			lockWaitBound:    cfg.lockWaitBound,
			publishState: func(pCtx context.Context, stTree statefiles.WritableStateTree) error {
				if autoMergeID.IsSet() {
					if err := statefiles.SetRootRef(WithOwnUpdate(pCtx, w), w.refs, "AUTO_MERGE", autoMergeID, statefiles.WriteOptions{Format: w.format}); err != nil {
						return err
					}
				}
				return statefiles.WriteSequencerState(WithOwnUpdate(pCtx, w), stTree, w.refs, statefiles.SequencerState{
					MergeMsg:       msgBytes,
					CherryPickHead: cpHead,
					RevertHead:     rvHead,
				}, statefiles.WriteOptions{Format: w.format, LockWaitBound: cfg.lockWaitBound})
			},
		})
		if iErr != nil {
			return SequenceOpResult{}, false, iErr
		}
		if !tRes.Clean() {
			return SequenceOpResult{
				Stopped:       true,
				StopReason:    merge.StopConflict,
				StoppedCommit: srcCommit.ID(),
				TipCommitID:   curTipID,
				AutoMergeID:   autoMergeID,
				MergeMessage:  msgBytes,
				Conflicts:     slices.Clone(tRes.Conflicts),
				Notices:       slices.Clone(tRes.Notices),
				WrittenPaths:  instRes.writtenPaths,
				RemovedPaths:  instRes.removedPaths,
				PersistedIDs:  instRes.persistedIDs,
			}, true, nil
		}
		return SequenceOpResult{
			Clean:        true,
			TipCommitID:  curTipID,
			MergeMessage: msgBytes,
			Notices:      slices.Clone(tRes.Notices),
			WrittenPaths: instRes.writtenPaths,
			RemovedPaths: instRes.removedPaths,
			PersistedIDs: instRes.persistedIDs,
		}, false, nil
	}

	// Committing single step via `merge.CherryPick` / `merge.Revert`!
	var curTipCommit object.Commit
	if !unborn && curTipID.IsSet() {
		co, oErr := w.objs.Object(ctx, curTipID)
		if oErr != nil {
			return SequenceOpResult{}, false, oErr
		}
		curTipCommit = object.BindReader(co.(object.Commit), w.objs).(object.Commit)
	}

	stepMergeOpts := cfg.mergeOpts
	stepMergeOpts.Tree.MaterializeConflicts = true
	var stepRes merge.StepResult
	if action == statefiles.SequencerPick {
		stepRes, err = merge.CherryPick(ctx, w.objs, merge.CherryPickRequest{
			CurrentTip:           curTipCommit,
			Source:               srcCommit,
			Mainline:             cfg.mainline,
			FastForward:          cfg.fastForward,
			AllowEmpty:           cfg.allowEmpty,
			KeepRedundantCommits: cfg.keepRedundantCommits,
			EmptyResult:          cfg.emptyResult,
			Strategy:             cfg.strategy,
			Merge:                stepMergeOpts,
			Prepare:              cfg.prepareOpts,
		})
	} else {
		stepRes, err = merge.Revert(ctx, w.objs, merge.RevertRequest{
			CurrentTip:           curTipCommit,
			Source:               srcCommit,
			Mainline:             cfg.mainline,
			AllowEmpty:           cfg.allowEmpty,
			KeepRedundantCommits: cfg.keepRedundantCommits,
			EmptyResult:          cfg.emptyResult,
			Merge:                stepMergeOpts,
			Prepare:              cfg.prepareOpts,
		})
	}
	if err != nil {
		return SequenceOpResult{}, false, err
	}

	// Dropped redundant commit: no file, index, or HEAD change!
	if stepRes.Clean() && stepRes.Disposition == merge.DispositionEmptyDropped {
		return SequenceOpResult{
			Clean:       true,
			TipCommitID: curTipID,
			Notices:     slices.Clone(stepRes.Notices),
		}, false, nil
	}

	cPrefix := cfg.prepareOpts.CommentPrefix
	if cPrefix == "" {
		cPrefix = "#"
	}
	mergeMsg := bytes.Clone(stepRes.AssembledMessage)
	if len(stepRes.Conflicts) > 0 {
		mergeMsg = merge.AppendConflictsHint(
			mergeMsg,
			collectConflictPaths(merge.TreeResult{Tree: stepRes.Tree, Conflicts: stepRes.Conflicts}),
			cPrefix,
			cfg.prepareOpts.CleanupMode,
		)
	}

	var autoMergeID object.ID
	if len(stepRes.Conflicts) > 0 && stepRes.Tree != nil {
		autoMergeID = stepRes.Tree.ID()
	}

	stopped := !stepRes.Clean()
	instRes, err := w.installMergeTreeLocked(ctx, mergeInstallRequest{
		operation:  opKind,
		stepMarker: srcCommit.ID().String(),
		inSequence: inSeqDir,
		baseSnap:   idxSnap,
		mergeResult: merge.TreeResult{
			Tree:                stepRes.Tree,
			Conflicts:           stepRes.Conflicts,
			Settlements:         stepRes.Settlements,
			Notices:             stepRes.Notices,
			RenameLimit:         stepRes.RenameLimit,
			MaterializedMarkers: stepRes.MaterializedMarkers,
		},
		contentOpts:      cfg.mergeOpts.Tree.Content,
		oursLabel:        cfg.mergeOpts.Tree.OursLabel,
		theirsLabel:      cfg.mergeOpts.Tree.TheirsLabel,
		filter:           cfg.filter,
		ignore:           cfg.ignore,
		readOnly:         cfg.readOnly,
		pathValidator:    cfg.pathValidator,
		conflictRecorder: cfg.conflictRecorder,
		autoUpdateRerere: cfg.autoUpdateRerere,
		lockWaitBound:    cfg.lockWaitBound,
		keepInstalling:   !stopped,
		publishState: func(pCtx context.Context, stTree statefiles.WritableStateTree) error {
			if !stopped {
				return nil
			}
			if autoMergeID.IsSet() {
				if err := statefiles.SetRootRef(WithOwnUpdate(pCtx, w), w.refs, "AUTO_MERGE", autoMergeID, statefiles.WriteOptions{Format: w.format}); err != nil {
					return err
				}
			}
			var cpH, rvH object.ID
			if action == statefiles.SequencerPick {
				cpH = srcCommit.ID()
			} else {
				rvH = srcCommit.ID()
			}
			return statefiles.WriteSequencerState(WithOwnUpdate(pCtx, w), stTree, w.refs, statefiles.SequencerState{
				MergeMsg:       mergeMsg,
				CherryPickHead: cpH,
				RevertHead:     rvH,
			}, statefiles.WriteOptions{Format: w.format, LockWaitBound: cfg.lockWaitBound})
		},
	})
	if err != nil {
		return SequenceOpResult{}, false, err
	}

	if stopped {
		reason := merge.StopConflict
		if stepRes.StoppedEmpty {
			reason = merge.StopEmpty
		}
		return SequenceOpResult{
			Stopped:       true,
			StopReason:    reason,
			StoppedCommit: srcCommit.ID(),
			TipCommitID:   curTipID,
			AutoMergeID:   autoMergeID,
			MergeMessage:  mergeMsg,
			Conflicts:     slices.Clone(stepRes.Conflicts),
			Notices:       slices.Clone(stepRes.Notices),
			WrittenPaths:  instRes.writtenPaths,
			RemovedPaths:  instRes.removedPaths,
			PersistedIDs:  instRes.persistedIDs,
		}, true, nil
	}

	// Clean step (`DispositionRewritten`, `DispositionReused`, or `DispositionEmptyKept`):
	persisted := slices.Clone(instRes.persistedIDs)
	if stepRes.Disposition != merge.DispositionReused && stepRes.Commit != nil {
		if err := w.objs.Persist(ctx, stepRes.Commit); err != nil {
			return SequenceOpResult{}, false, err
		}
		persisted = append(persisted, stepRes.Commit.ID())
	}

	actor := stepRes.Author
	if stepRes.Prepared != nil {
		actor = stepRes.Prepared.Committer
	}
	cleanSequencerStep := func(cCtx context.Context) error {
		stTree, closer, _, oErr := w.openWritableState(cCtx)
		if oErr != nil {
			return oErr
		}
		defer func() { _ = closer.Close() }()
		if action == statefiles.SequencerPick {
			_ = statefiles.DeleteRootRef(WithOwnUpdate(cCtx, w), w.refs, "CHERRY_PICK_HEAD")
		} else {
			_ = statefiles.DeleteRootRef(WithOwnUpdate(cCtx, w), w.refs, "REVERT_HEAD")
		}
		_ = stTree.RemoveFile(cCtx, "MERGE_MSG")
		_ = statefiles.DeleteRootRef(WithOwnUpdate(cCtx, w), w.refs, "AUTO_MERGE")
		return nil
	}
	if err := w.concludeStepCommitLocked(ctx, opKind, branch, detached, curTipID, stepRes.Commit.ID(), actor, stepRes.HistoryMessage, cleanSequencerStep); err != nil {
		return SequenceOpResult{}, false, err
	}

	return SequenceOpResult{
		Clean:        true,
		TipCommitID:  stepRes.Commit.ID(),
		Notices:      slices.Clone(stepRes.Notices),
		WrittenPaths: instRes.writtenPaths,
		RemovedPaths: instRes.removedPaths,
		PersistedIDs: persisted,
	}, false, nil
}

// RebaseOptions configures [Worktree.Rebase] using plain scalar fields whose
// zero values mean literal off/unset.
type RebaseOptions struct {
	Upstream           object.ID
	UpstreamLabel      string
	Onto               object.ID
	OntoLabel          string
	Root               bool
	KeepBase           bool
	ForkPoint          bool
	UpstreamHistory    []reflog.Entry
	RebaseMerges       bool
	RebaseCousins      bool
	Autosquash         bool
	Reapply            bool
	UpdateRefs         bool
	ExecCommands       [][]byte
	LocalBranches      []merge.BranchDecoration
	CheckedOutRefs     []reference.Name
	Instructions       []merge.Instruction
	Sequence           merge.SequenceOptions
	PreRebase          merge.PreRebaseHook
	ExecRunner         merge.ExecRunner
	Autostash          bool
	AbbrevLen          int
	AbbreviateCommands bool
	Quiet              bool
	Verbose            bool
	CDateIsADate       bool
	IgnoreDate         bool
	Filter             Filter
	Ignore             Ignore
	ReadOnly           ReadOnlyRule
	PathValidator      index.EntryValidator
	ConflictRecorder   ConflictRecorder
	AutoUpdateRerere   opt.Toggle
	LockWaitBound      time.Duration
}

// DefaultRebaseOptions returns standard worktree rebase options initialized
// with [merge.DefaultRebaseSequenceOptions].
func DefaultRebaseOptions() RebaseOptions {
	return RebaseOptions{
		Sequence: merge.DefaultRebaseSequenceOptions(),
	}
}

// RebaseResult reports the completed or stopped outcome of [Worktree.Rebase].
type RebaseResult struct {
	Clean               bool
	Stopped             bool
	StopReason          merge.SequenceStopReason
	StoppedCommit       object.ID
	TipCommitID         object.ID
	OrigHead            object.ID
	OntoID              object.ID
	AutostashID         object.ID
	AutostashConflicted bool
	CompletedSteps      []object.ID
	RewrittenPairs      []merge.RewritePair
	AutoMergeID         object.ID
	MergeMessage        []byte
	Conflicts           []merge.Conflict
	Notices             []merge.Notice
	WrittenPaths        []string
	RemovedPaths        []string
	PersistedIDs        []object.ID
}

// Rebase plans and executes a merge-backend rebase of w's current branch or
// detached HEAD onto Upstream/Onto (or from root when Root is true).
func (w *Worktree) Rebase(ctx context.Context, opts RebaseOptions) (RebaseResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.Rebase is misuse")
	}
	if !opts.AutoUpdateRerere.Valid() {
		return RebaseResult{}, &InvalidOptionsError{Option: "AutoUpdateRerere", Value: opts.AutoUpdateRerere.String(), Reason: "invalid opt.Toggle"}
	}
	if opts.Root && opts.Upstream.IsSet() {
		return RebaseResult{}, &InvalidOptionsError{
			Option: "Root",
			Reason: "Root cannot be combined with Upstream",
		}
	}
	if opts.KeepBase && opts.Onto.IsSet() {
		return RebaseResult{}, &InvalidOptionsError{
			Option: "KeepBase",
			Reason: "KeepBase cannot be combined with Onto",
		}
	}
	if opts.KeepBase && opts.Root {
		return RebaseResult{}, &InvalidOptionsError{
			Option: "KeepBase",
			Reason: "KeepBase cannot be combined with Root",
		}
	}
	if opts.CDateIsADate && opts.IgnoreDate {
		return RebaseResult{}, &InvalidOptionsError{
			Option: "CDateIsADate",
			Reason: "CDateIsADate cannot be combined with IgnoreDate",
		}
	}
	if !opts.Root && !opts.Upstream.IsSet() && len(opts.Instructions) == 0 {
		return RebaseResult{}, &InvalidOptionsError{
			Option: "Upstream",
			Reason: "Upstream commit ID is required when Root is false",
		}
	}
	if !opts.Sequence.EmptyResult.Valid() {
		return RebaseResult{}, &InvalidOptionsError{Option: "Sequence.EmptyResult", Reason: "unknown EmptyPolicy"}
	}
	rbStratName := merge.StrategyNameOrt
	if opts.Sequence.Strategy != nil {
		rbStratName = opts.Sequence.Strategy.Name()
	}
	if rbStratName == merge.StrategyNameResolve && !opts.Sequence.Merge.StrategyOverrides.IsZero() {
		return RebaseResult{}, &merge.InvalidMergeOptionsError{
			Option: "Sequence.Merge.StrategyOverrides",
			Reason: "resolve strategy does not accept strategy-specific options",
		}
	}
	if _, aErr := opts.Sequence.Merge.StrategyOverrides.Apply(opts.Sequence.Merge.Tree); aErr != nil {
		return RebaseResult{}, aErr
	}
	if err := ctx.Err(); err != nil {
		return RebaseResult{}, err
	}

	unlockOp, err := w.acquireOpLock(ctx, opts.LockWaitBound)
	if err != nil {
		return RebaseResult{}, err
	}
	defer unlockOp()

	if err := w.checkReadyAndOverlapLocked(ctx, OpRebase, false); err != nil {
		return RebaseResult{}, err
	}
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return RebaseResult{}, err
	}

	branch, detached, unborn, headID, headTree, err := w.resolveHeadState(ctx)
	if err != nil {
		return RebaseResult{}, err
	}
	if unborn || !headID.IsSet() {
		return RebaseResult{}, &OperationPreconditionError{
			Operation:    OpRebase,
			Precondition: "born-head",
			Reason:       "cannot rebase unborn HEAD",
		}
	}

	headObj, err := w.objs.Object(ctx, headID)
	if err != nil {
		return RebaseResult{}, err
	}
	headCommit := object.BindReader(headObj.(object.Commit), w.objs).(object.Commit)

	var upstreamCommit object.Commit
	if opts.Upstream.IsSet() {
		uo, uErr := w.objs.Object(ctx, opts.Upstream)
		if uErr != nil {
			return RebaseResult{}, uErr
		}
		peeled, pErr := revision.PeelToKind(ctx, object.BindReader(uo, w.objs), object.KindCommit)
		if pErr != nil {
			return RebaseResult{}, pErr
		}
		upstreamCommit = peeled.(object.Commit)
	}
	var explicitOnto object.Commit
	if opts.Onto.IsSet() {
		oo, oErr := w.objs.Object(ctx, opts.Onto)
		if oErr != nil {
			return RebaseResult{}, oErr
		}
		peeled, pErr := revision.PeelToKind(ctx, object.BindReader(oo, w.objs), object.KindCommit)
		if pErr != nil {
			return RebaseResult{}, pErr
		}
		explicitOnto = peeled.(object.Commit)
	}

	// Pre-rebase hook runs before autostash/object persistence.
	if opts.PreRebase != nil {
		upArg := opts.UpstreamLabel
		if upArg == "" {
			if opts.Root {
				upArg = "--root"
			} else if upstreamCommit != nil {
				upArg = upstreamCommit.ID().String()
			}
		}
		branchArg := ""
		hasBranchArg := !detached && !branch.IsZero()
		if hasBranchArg {
			branchArg = strings.TrimPrefix(branch.String(), "refs/heads/")
		}
		if out, hErr := opts.PreRebase.RunPreRebase(ctx, upArg, branchArg, hasBranchArg); hErr != nil {
			if !errors.Is(hErr, context.Canceled) && !errors.Is(hErr, context.DeadlineExceeded) {
				return RebaseResult{}, &merge.HookRefusedError{Role: merge.HookPreRebase, Output: out, Cause: hErr}
			}
			return RebaseResult{}, hErr
		}
	}

	// Rebase cleanliness check.
	_, curIdx, err := w.readCurrentIndexSnapshot(ctx)
	if err != nil {
		return RebaseResult{}, err
	}
	if uErr := checkIndexUnmerged(curIdx); uErr != nil {
		return RebaseResult{}, &OperationPreconditionError{
			Operation:    OpRebase,
			Precondition: "unmerged-index",
			Reason:       "cannot rebase with unmerged index entries",
			Cause:        uErr,
		}
	}
	indexDirty := w.requireIndexMatchesHeadTree(ctx, curIdx, headTree, OpRebase, false) != nil
	trackedDirtyPaths, err := w.findTrackedUnstagedPaths(ctx, curIdx, opts.Filter)
	if err != nil {
		return RebaseResult{}, err
	}
	var autostashID object.ID
	if indexDirty || len(trackedDirtyPaths) > 0 {
		if !opts.Autostash {
			reason := "cannot rebase: You have unstaged changes."
			if indexDirty {
				reason = "cannot rebase: Your index contains uncommitted changes."
			}
			return RebaseResult{}, &OperationPreconditionError{
				Operation:    OpRebase,
				Precondition: "clean-worktree",
				Paths:        trackedDirtyPaths,
				Reason:       reason,
			}
		}
		stashRes, sErr := w.captureStashInternal(ctx, CaptureStashOptions{
			Author:           opts.Sequence.Prepare.Author,
			Committer:        opts.Sequence.Prepare.Committer,
			IdentityResolver: opts.Sequence.Prepare.IdentityResolver,
			Clock:            opts.Sequence.Prepare.Clock,
			UntrackedMode:    StashUntrackedNone,
			Filter:           opts.Filter,
			Ignore:           opts.Ignore,
			PathValidator:    opts.PathValidator,
			LockWaitBound:    opts.LockWaitBound,
		}, true)
		if sErr != nil && !errors.Is(sErr, ErrStashSelectionEmpty) {
			return RebaseResult{}, sErr
		}
		if sErr == nil && !stashRes.NoChanges && stashRes.StashCommit != nil {
			autostashID = stashRes.StashCommit.ID()
			if _, rErr := w.applyResetToTreeLocked(ctx, headTree, opts.Filter, opts.ReadOnly, opts.PathValidator, opts.LockWaitBound); rErr != nil {
				return RebaseResult{}, rErr
			}
		}
	}

	// Plan rebase sequence (`merge.PlanSequence`) or use explicit `opts.Instructions`.
	commentPrefix := opts.Sequence.Prepare.CommentPrefix
	if commentPrefix == "" {
		commentPrefix = "#"
	}
	planReq := merge.PlanSequenceRequest{
		Branch:             headCommit,
		BranchRef:          branch,
		Upstream:           upstreamCommit,
		Onto:               explicitOnto,
		Root:               opts.Root,
		KeepBase:           opts.KeepBase,
		ForkPoint:          opts.ForkPoint,
		UpstreamHistory:    opts.UpstreamHistory,
		RebaseMerges:       opts.RebaseMerges,
		RebaseCousins:      opts.RebaseCousins,
		Autosquash:         opts.Autosquash,
		Reapply:            opts.Reapply,
		KeepInitialEmpty:   opts.Sequence.KeepInitialEmpty,
		UpdateRefs:         opts.UpdateRefs,
		ExecCommands:       opts.ExecCommands,
		AbbreviateCommands: opts.AbbreviateCommands,
		AbbrevLen:          opts.AbbrevLen,
		MaxLabelLength:     merge.DefaultMaxLabelLength,
		CommentPrefix:      commentPrefix,
		LocalBranches:      opts.LocalBranches,
		CheckedOutRefs:     opts.CheckedOutRefs,
		Author:             opts.Sequence.Prepare.Author,
		Committer:          opts.Sequence.Prepare.Committer,
		IdentityResolver:   opts.Sequence.Prepare.IdentityResolver,
		Clock:              opts.Sequence.Prepare.Clock,
		Strategy:           opts.Sequence.Strategy,
	}

	var planRes merge.SequencePlanResult
	if len(opts.Instructions) > 0 {
		ontoC := explicitOnto
		if ontoC == nil {
			ontoC = upstreamCommit
		}
		if _, vErr := merge.ValidateSequencePlan(ctx, opts.Instructions, merge.ValidatePlanOptions{
			Kind:          merge.SequenceRebase,
			Onto:          ontoC,
			Mainline:      opts.Sequence.Mainline,
			MissingPolicy: opts.Sequence.MissingPolicy,
			AllowExec:     opts.ExecRunner != nil,
		}); vErr != nil {
			return RebaseResult{}, vErr
		}
		planRes.Instructions = make([]merge.Instruction, len(opts.Instructions))
		for i, ins := range opts.Instructions {
			planRes.Instructions[i] = merge.CloneInstruction(ins)
		}
		planRes.Onto = ontoC
		if opts.Root && ontoC == nil {
			// Build synthetic squash-onto root commit via PlanSequence helper.
			tmpPlan, pErr := merge.PlanSequence(ctx, w.objs, planReq)
			if pErr != nil {
				return RebaseResult{}, pErr
			}
			planRes.SyntheticOntoCommit = tmpPlan.SyntheticOntoCommit
			planRes.SyntheticOntoTree = tmpPlan.SyntheticOntoTree
			planRes.Onto = tmpPlan.SyntheticOntoCommit
		}
		planRes.Todo = merge.TodoSheet{Kind: merge.SequenceRebase, Instructions: planRes.Instructions}
		planRes.CanonicalTodoBytes = merge.FormatTodo(planRes.Todo, merge.FormatTodoOptions{
			Kind:               merge.SequenceRebase,
			AbbreviateCommands: opts.AbbreviateCommands,
			AbbrevLen:          opts.AbbrevLen,
			CommentPrefix:      commentPrefix,
		})
	} else {
		var pErr error
		planRes, pErr = merge.PlanSequence(ctx, w.objs, planReq)
		if pErr != nil {
			return RebaseResult{}, pErr
		}
	}

	var persistedIDs []object.ID
	if planRes.SyntheticOntoTree != nil {
		if err := w.objs.Persist(ctx, planRes.SyntheticOntoTree); err != nil {
			return RebaseResult{}, err
		}
		persistedIDs = append(persistedIDs, planRes.SyntheticOntoTree.ID())
	}
	if planRes.SyntheticOntoCommit != nil {
		if err := w.objs.Persist(ctx, planRes.SyntheticOntoCommit); err != nil {
			return RebaseResult{}, err
		}
		persistedIDs = append(persistedIDs, planRes.SyntheticOntoCommit.ID())
	}

	ontoCommit := planRes.Onto
	if ontoCommit == nil {
		ontoCommit = planRes.SyntheticOntoCommit
	}
	if ontoCommit == nil {
		ontoCommit = headCommit
	}
	ontoID := ontoCommit.ID()

	// Record ORIG_HEAD.
	if err := w.recordOrigHeadLocked(ctx, headID, opts.LockWaitBound); err != nil {
		return RebaseResult{}, err
	}

	// Scan leading reusable fast-forward `pick` prefix.
	instructions := planRes.Instructions
	allowReuse := opts.Sequence.AllowReuse && !opts.Sequence.ForceRebase
	reusedCount := 0
	detachCommit := ontoCommit
	if allowReuse && planRes.SyntheticOntoCommit == nil {
		runningBaseID := ontoID
		for reusedCount < len(instructions) {
			ins := instructions[reusedCount]
			if ins.Kind == merge.InstDrop {
				reusedCount++
				continue
			}
			if ins.Kind != merge.InstPick || ins.Commit == nil {
				break
			}
			parents, pErr := ins.Commit.Parents(ctx)
			if pErr != nil || len(parents) != 1 || parents[0].ID() != runningBaseID {
				break
			}
			detachCommit = object.BindReader(ins.Commit, w.objs).(object.Commit)
			runningBaseID = detachCommit.ID()
			reusedCount++
		}
	}

	var doneBuf bytes.Buffer
	var completedSteps []object.ID
	var rewrittenPending []object.ID
	fmtOpts := merge.FormatTodoOptions{
		Kind:               merge.SequenceRebase,
		AbbreviateCommands: opts.AbbreviateCommands,
		AbbrevLen:          opts.AbbrevLen,
		CommentPrefix:      commentPrefix,
	}
	for i := 0; i < reusedCount; i++ {
		line := merge.FormatTodo(merge.TodoSheet{Kind: merge.SequenceRebase, Instructions: []merge.Instruction{instructions[i]}}, fmtOpts)
		doneBuf.Write(line)
		if instructions[i].Kind == merge.InstPick && instructions[i].Commit != nil {
			completedSteps = append(completedSteps, instructions[i].Commit.ID())
		}
	}
	if reusedCount > 0 && reusedCount < len(instructions) {
		nextKind := instructions[reusedCount].Kind
		if (nextKind == merge.InstSquash || nextKind == merge.InstFixup) && detachCommit != nil {
			rewrittenPending = []object.ID{detachCommit.ID()}
		}
	}

	remainingIns := instructions[reusedCount:]
	remainingTodo := merge.FormatTodo(merge.TodoSheet{Kind: merge.SequenceRebase, Instructions: remainingIns}, fmtOpts)

	// Checkout and single initial detach at `detachCommit`.
	var detachTree object.Tree
	if planRes.SyntheticOntoCommit != nil && detachCommit.ID() == planRes.SyntheticOntoCommit.ID() {
		detachTree = planRes.SyntheticOntoTree
	} else {
		var tErr error
		detachTree, tErr = detachCommit.Tree(ctx)
		if tErr != nil {
			return RebaseResult{OrigHead: headID}, tErr
		}
	}

	// Capture pre-detach index and path states from `orig-head` BEFORE resetting to
	// `detachTree` so saved-image `Abort(OpRebase)` restores the pre-rebase index
	// and files.
	_, preDetachIdx, pdErr := w.readCurrentIndexSnapshot(ctx)
	if pdErr != nil {
		return RebaseResult{OrigHead: headID, AutostashID: autostashID}, pdErr
	}
	var detachPlanPaths []string
	if w.ws != nil {
		var headFlat, detachFlat []StagedEntryView
		if headTree != nil {
			_ = collectFlatTreeEntries(ctx, w.objs, headTree, "", nil, &headFlat)
		}
		if detachTree != nil {
			_ = collectFlatTreeEntries(ctx, w.objs, detachTree, "", nil, &detachFlat)
		}
		pathUnion := make(map[string]struct{}, len(headFlat)+len(detachFlat))
		for _, he := range headFlat {
			pathUnion[he.Path] = struct{}{}
		}
		for _, de := range detachFlat {
			pathUnion[de.Path] = struct{}{}
		}
		for p := range pathUnion {
			detachPlanPaths = append(detachPlanPaths, p)
		}
	}
	effFl := w.effectiveFilter(opts.Filter)
	preDetachImgs := make(map[string]SavedPathState, len(detachPlanPaths))
	if w.ws != nil {
		for _, p := range detachPlanPaths {
			if ps, sErr := captureWorkspacePathStateFromWS(ctx, w.ws, w.format, p, effFl); sErr == nil {
				preDetachImgs[p] = ps
			}
		}
	}

	coRes, err := w.applyResetToTreeLocked(ctx, detachTree, opts.Filter, opts.ReadOnly, opts.PathValidator, opts.LockWaitBound)
	if err != nil {
		return RebaseResult{OrigHead: headID, AutostashID: autostashID}, err
	}
	w.coord.frameMu.Lock()
	w.coord.sequenceStartIndex = preDetachIdx.Clone()
	w.coord.sequenceImages = preDetachImgs
	w.coord.frameMu.Unlock()

	ontoSpelling := opts.OntoLabel
	if ontoSpelling == "" {
		if opts.Onto.IsSet() {
			ontoSpelling = opts.Onto.String()
		} else if opts.UpstreamLabel != "" {
			ontoSpelling = opts.UpstreamLabel
		} else if opts.Root {
			ontoSpelling = "root"
		} else {
			ontoSpelling = ontoID.String()
		}
	}
	startActor := w.fallbackStashActor(merge.PrepareCommitRequest{
		Committer: opts.Sequence.Prepare.Committer,
	})
	startHistMsg := merge.NormalizeHistoryMessage(fmt.Sprintf("rebase (start): checkout %s", ontoSpelling))
	headRef := w.effectiveHeadRef()
	_, err = w.refs.Update(reflog.WithLogMetadata(WithOwnUpdate(ctx, w), startActor, startHistMsg), reference.Batch{
		Updates: []reference.Update{{
			Name:    headRef,
			Old:     reference.ExpectAny(),
			New:     reference.SetDirect(detachCommit.ID()),
			NoDeref: true,
		}},
	})
	if err != nil {
		return RebaseResult{OrigHead: headID, AutostashID: autostashID}, err
	}

	// Clear any coexisting merge state cleared by initial rebase reset.
	stTreeInit, closerInit, _, err := w.openWritableState(ctx)
	if err != nil {
		return RebaseResult{OrigHead: headID, AutostashID: autostashID}, err
	}
	_ = statefiles.ConcludeMergeState(WithOwnUpdate(ctx, w), stTreeInit, w.refs)

	headNameStr := "detached HEAD"
	if !detached && !branch.IsZero() {
		headNameStr = branch.String()
	}
	var updateRefRecs []statefiles.UpdateRefRecord
	nullID, _ := w.format.NullID()
	for refName, beforeID := range planRes.UpdateRefTargets {
		bID := beforeID
		if !bID.IsSet() {
			bID = nullID
		}
		updateRefRecs = append(updateRefRecs, statefiles.UpdateRefRecord{
			Ref:      refName,
			BeforeID: bID,
			AfterID:  nullID,
		})
	}
	stratName := ""
	if opts.Sequence.Strategy != nil {
		stratName = opts.Sequence.Strategy.Name()
	}
	var stratOpts []string
	if isOrtOrResolveStrategyName(stratName) {
		effOverrides := opts.Sequence.Merge.StrategyOverrides
		if effOverrides.Whitespace == 0 {
			if ws, ok := lines.WhitespaceFlagsOf(opts.Sequence.Merge.Tree.Content.Identity); ok && ws != lines.WhitespaceNone {
				effOverrides.Whitespace = ws
			}
		}
		stratOpts = effOverrides.FormatTokens()
	}
	rbState := statefiles.RebaseState{
		Backend:          statefiles.RebaseBackendMerge,
		Interactive:      true,
		HeadName:         headNameStr,
		DetachedHead:     detached || branch.IsZero(),
		Onto:             ontoID,
		OrigHead:         headID,
		Done:             doneBuf.Bytes(),
		Todo:             remainingTodo,
		TodoBackup:       planRes.CanonicalTodoBytes,
		MsgNum:           max(1, reusedCount),
		End:              max(1, len(instructions)),
		HasCounts:        true,
		RewrittenPending: rewrittenPending,
		AutoStash:        autostashID,
		UpdateRefs:       updateRefRecs,
		Options: statefiles.RebaseOptions{
			Quiet:                 opts.Quiet,
			Verbose:               opts.Verbose,
			CDateIsADate:          opts.CDateIsADate,
			IgnoreDate:            opts.IgnoreDate,
			DropRedundantCommits:  opts.Sequence.EmptyResult == merge.EmptyDrop,
			KeepRedundantCommits:  opts.Sequence.KeepRedundantCommits || opts.Sequence.EmptyResult == merge.EmptyKeep,
			RescheduleFailedExec:  opts.Sequence.RescheduleFailedExec,
			HasRescheduleChoice:   opts.Sequence.RescheduleFailedExec,
			AllowRerereAutoUpdate: opts.AutoUpdateRerere.IsTrue(),
			HasRerereChoice:       opts.AutoUpdateRerere.IsSet(),
			Signoff:               opts.Sequence.Prepare.Signoff,
			Strategy:              stratName,
			StrategyOpts:          stratOpts,
		},
	}
	if planRes.SyntheticOntoCommit != nil {
		rbState.SquashOnto = planRes.SyntheticOntoCommit.ID()
	}
	if err := statefiles.WriteRebaseState(WithOwnUpdate(ctx, w), stTreeInit, w.refs, rbState, statefiles.WriteOptions{
		Format:        w.format,
		LockWaitBound: opts.LockWaitBound,
	}); err != nil {
		_ = closerInit.Close()
		return RebaseResult{OrigHead: headID, AutostashID: autostashID}, err
	}
	_ = closerInit.Close()

	execCfg := rebaseLoopCfg{
		seqOpts:            opts.Sequence,
		execRunner:         opts.ExecRunner,
		abbrevLen:          opts.AbbrevLen,
		abbreviateCommands: opts.AbbreviateCommands,
		commentPrefix:      commentPrefix,
		filter:             opts.Filter,
		ignore:             opts.Ignore,
		readOnly:           opts.ReadOnly,
		pathValidator:      opts.PathValidator,
		conflictRecorder:   opts.ConflictRecorder,
		autoUpdateRerere:   opts.AutoUpdateRerere.IsTrue(),
		lockWaitBound:      opts.LockWaitBound,
	}
	loopRes, err := w.executeRebaseLoopLocked(ctx, detachCommit.ID(), reusedCount, max(1, len(instructions)), execCfg)
	loopRes.OrigHead = headID
	loopRes.OntoID = ontoID
	loopRes.AutostashID = autostashID
	loopRes.CompletedSteps = append(completedSteps, loopRes.CompletedSteps...)
	loopRes.WrittenPaths = append(slices.Clone(coRes.WrittenPaths), loopRes.WrittenPaths...)
	loopRes.RemovedPaths = append(slices.Clone(coRes.RemovedPaths), loopRes.RemovedPaths...)
	loopRes.PersistedIDs = append(persistedIDs, loopRes.PersistedIDs...)
	return loopRes, err
}

type rebaseLoopCfg struct {
	seqOpts            merge.SequenceOptions
	execRunner         merge.ExecRunner
	abbrevLen          int
	abbreviateCommands bool
	commentPrefix      string
	filter             Filter
	ignore             Ignore
	readOnly           ReadOnlyRule
	pathValidator      index.EntryValidator
	conflictRecorder   ConflictRecorder
	autoUpdateRerere   bool
	lockWaitBound      time.Duration
}

func (w *Worktree) resolveRebaseTodoCommit(ctx context.Context, spec string) (object.Commit, error) {
	if id, err := object.ParseID(w.format, spec); err == nil {
		o, oErr := w.objs.Object(ctx, id)
		if oErr != nil {
			return nil, oErr
		}
		peeled, pErr := revision.PeelToKind(ctx, object.BindReader(o, w.objs), object.KindCommit)
		if pErr != nil {
			return nil, pErr
		}
		return peeled.(object.Commit), nil
	}
	resolvedID, err := w.objs.ResolvePrefix(ctx, spec)
	if err == nil {
		o, oErr := w.objs.Object(ctx, resolvedID)
		if oErr != nil {
			return nil, oErr
		}
		peeled, pErr := revision.PeelToKind(ctx, object.BindReader(o, w.objs), object.KindCommit)
		if pErr != nil {
			return nil, pErr
		}
		return peeled.(object.Commit), nil
	}
	// Check refs/rewritten/<spec> or regular refs.
	rawRefs := reference.RawView(w.refs)
	if rawRefs != nil {
		for _, cand := range []string{"refs/rewritten/" + spec, spec, "refs/heads/" + spec, "refs/tags/" + spec} {
			if rn, nErr := reference.NewName(cand); nErr == nil {
				if res, rErr := reference.Resolve(ctx, rawRefs, rn); rErr == nil && !res.Unborn && res.ID.IsSet() {
					o, oErr := w.objs.Object(ctx, res.ID)
					if oErr != nil {
						return nil, oErr
					}
					peeled, pErr := revision.PeelToKind(ctx, object.BindReader(o, w.objs), object.KindCommit)
					if pErr != nil {
						return nil, pErr
					}
					return peeled.(object.Commit), nil
				}
			}
		}
	}
	return nil, err
}

func (w *Worktree) executeRebaseLoopLocked(
	ctx context.Context,
	curTipID object.ID,
	doneCount int,
	endCount int,
	cfg rebaseLoopCfg,
) (RebaseResult, error) {
	var out RebaseResult
	out.TipCommitID = curTipID

	for {
		natSt, _, err := w.readNativeState(ctx)
		if err != nil {
			return out, err
		}
		if natSt.Rebase == nil {
			out.Clean = true
			return out, nil
		}
		rb := natSt.Rebase
		var ontoCommit object.Commit
		if rb.Onto.IsSet() {
			if oo, oErr := w.objs.Object(ctx, rb.Onto); oErr == nil {
				if c, ok := oo.(object.Commit); ok {
					ontoCommit = object.BindReader(c, w.objs).(object.Commit)
				}
			}
		}
		cp := cfg.commentPrefix
		if cp == "" {
			cp = "#"
		}
		sheet, err := merge.ParseTodo(ctx, rb.Todo, merge.ParseTodoOptions{
			Kind:          merge.SequenceRebase,
			CommentPrefix: cp,
			Onto:          ontoCommit,
			Resolver:      merge.CommitResolverFunc(w.resolveRebaseTodoCommit),
		})
		if err != nil {
			return out, err
		}
		if len(sheet.Instructions) == 0 {
			// Finish rebase!
			finRes, fErr := w.finishRebaseLocked(ctx, rb, out.TipCommitID, cfg)
			out.AutostashConflicted = finRes.AutostashConflicted
			out.RewrittenPairs = finRes.RewrittenPairs
			out.Clean = fErr == nil
			return out, fErr
		}

		ins := sheet.Instructions[0]
		restIns := sheet.Instructions[1:]
		fmtOpts := merge.FormatTodoOptions{
			Kind:               merge.SequenceRebase,
			AbbreviateCommands: cfg.abbreviateCommands,
			AbbrevLen:          cfg.abbrevLen,
			CommentPrefix:      cp,
		}
		consumedLine := merge.FormatTodo(merge.TodoSheet{Kind: merge.SequenceRebase, Instructions: []merge.Instruction{ins}}, fmtOpts)
		remainingTodo := merge.FormatTodo(merge.TodoSheet{Kind: merge.SequenceRebase, Instructions: restIns}, fmtOpts)
		doneCount++
		if endCount < doneCount {
			endCount = max(1, rb.End)
		}

		stTree, closer, _, err := w.openWritableState(ctx)
		if err != nil {
			return out, err
		}
		if err := statefiles.AdvanceRebaseTodoCursor(ctx, stTree, consumedLine, remainingTodo, doneCount, max(1, endCount), cfg.lockWaitBound); err != nil {
			_ = closer.Close()
			return out, err
		}
		_ = closer.Close()

		switch ins.Kind {
		case merge.InstDrop:
			continue

		case merge.InstBreak:
			out.Stopped = true
			out.StopReason = merge.StopBreak
			return out, nil

		case merge.InstLabel:
			lblRef := "refs/rewritten/" + ins.Label
			stTreeL, closerL, _, lErr := w.openWritableState(ctx)
			if lErr != nil {
				return out, lErr
			}
			if sErr := statefiles.SetRootRef(WithOwnUpdate(ctx, w), w.refs, lblRef, out.TipCommitID, statefiles.WriteOptions{Format: w.format}); sErr != nil {
				_ = closerL.Close()
				return out, sErr
			}
			rtd := slices.Clone(rb.RefsToDelete)
			rn := reference.MustNewName(lblRef)
			if !slices.Contains(rtd, rn) {
				rtd = append(rtd, rn)
			}
			var rtdBuf bytes.Buffer
			for _, name := range rtd {
				rtdBuf.WriteString(name.String())
				rtdBuf.WriteByte('\n')
			}
			_ = stTreeL.WriteFileAtomic(ctx, "rebase-merge/refs-to-delete", rtdBuf.Bytes())
			_ = closerL.Close()
			continue

		case merge.InstUpdateRef:
			recs := slices.Clone(rb.UpdateRefs)
			found := false
			nullID, _ := w.format.NullID()
			for i := range recs {
				if recs[i].Ref == ins.Ref {
					recs[i].AfterID = out.TipCommitID
					found = true
					break
				}
			}
			if !found {
				beforeID := nullID
				if curVal, lErr := w.refs.Lookup(ctx, ins.Ref); lErr == nil && curVal.IsDirect() {
					beforeID = curVal.TargetID()
				}
				recs = append(recs, statefiles.UpdateRefRecord{
					Ref:      ins.Ref,
					BeforeID: beforeID,
					AfterID:  out.TipCommitID,
				})
			}
			stTreeU, closerU, _, uErr := w.openWritableState(ctx)
			if uErr != nil {
				return out, uErr
			}
			wErr := statefiles.WriteRebaseUpdateRefs(ctx, stTreeU, recs, statefiles.WriteOptions{
				Format:        w.format,
				LockWaitBound: cfg.lockWaitBound,
			})
			_ = closerU.Close()
			if wErr != nil {
				return out, wErr
			}
			continue

		case merge.InstReset:
			var targetCommit object.Commit
			var resetLabel string
			if ins.NewRoot {
				resetLabel = "new root"
				if rb.SquashOnto.IsSet() {
					if so, oErr := w.objs.Object(ctx, rb.SquashOnto); oErr == nil {
						targetCommit = object.BindReader(so.(object.Commit), w.objs).(object.Commit)
					}
				}
				if targetCommit == nil {
					tmpPlan, pErr := merge.PlanSequence(ctx, w.objs, merge.PlanSequenceRequest{
						Branch:    ontoCommit,
						Root:      true,
						Author:    cfg.seqOpts.Prepare.Author,
						Committer: cfg.seqOpts.Prepare.Committer,
						Clock:     cfg.seqOpts.Prepare.Clock,
					})
					if pErr != nil {
						return out, pErr
					}
					if err := w.objs.Persist(ctx, tmpPlan.SyntheticOntoTree); err != nil {
						return out, err
					}
					if err := w.objs.Persist(ctx, tmpPlan.SyntheticOntoCommit); err != nil {
						return out, err
					}
					out.PersistedIDs = append(out.PersistedIDs, tmpPlan.SyntheticOntoTree.ID(), tmpPlan.SyntheticOntoCommit.ID())
					targetCommit = tmpPlan.SyntheticOntoCommit
					stTreeS, closerS, _, oErr := w.openWritableState(ctx)
					if oErr == nil {
						_ = stTreeS.WriteFileAtomic(ctx, "rebase-merge/squash-onto", []byte(strings.ToLower(targetCommit.ID().String())+"\n"))
						_ = closerS.Close()
					}
				}
			} else if ins.Label == "onto" {
				resetLabel = "onto"
				targetCommit = ontoCommit
			} else if ins.Label != "" {
				resetLabel = ins.Label
				rawRefs := reference.RawView(w.refs)
				if rawRefs != nil {
					if res, rErr := reference.Resolve(ctx, rawRefs, reference.MustNewName("refs/rewritten/"+ins.Label)); rErr == nil && !res.Unborn && res.ID.IsSet() {
						if co, oErr := w.objs.Object(ctx, res.ID); oErr == nil {
							targetCommit = object.BindReader(co.(object.Commit), w.objs).(object.Commit)
						}
					}
				}
			} else if ins.Commit != nil {
				resetLabel = ins.Commit.ID().String()
				targetCommit = object.BindReader(ins.Commit, w.objs).(object.Commit)
			}
			if targetCommit == nil {
				return out, &OperationPreconditionError{
					Operation:    OpRebase,
					Precondition: "reset-target",
					Reason:       fmt.Sprintf("could not resolve rebase reset target %q", resetLabel),
				}
			}
			tTree, tErr := targetCommit.Tree(ctx)
			if tErr != nil {
				return out, tErr
			}
			coRes, cErr := w.applyResetToTreeLocked(ctx, tTree, cfg.filter, cfg.readOnly, cfg.pathValidator, cfg.lockWaitBound)
			if cErr != nil {
				return out, cErr
			}
			out.WrittenPaths = append(out.WrittenPaths, coRes.WrittenPaths...)
			out.RemovedPaths = append(out.RemovedPaths, coRes.RemovedPaths...)
			actor := w.fallbackStashActor(merge.PrepareCommitRequest{Committer: cfg.seqOpts.Prepare.Committer})
			histMsg := merge.NormalizeHistoryMessage(fmt.Sprintf("rebase (reset): '%s'", resetLabel))
			if err := w.advanceHeadOrBranchLocked(ctx, reference.Name{}, true, out.TipCommitID, targetCommit.ID(), actor, histMsg); err != nil {
				return out, err
			}
			out.TipCommitID = targetCommit.ID()
			stTreeR, closerR, _, oErr := w.openWritableState(ctx)
			if oErr == nil {
				_ = stTreeR.RemoveFile(ctx, "rebase-merge/current-fixups")
				_ = stTreeR.RemoveFile(ctx, "rebase-merge/message-squash")
				_ = stTreeR.RemoveFile(ctx, "rebase-merge/message-fixup")
				_ = stTreeR.RemoveFile(ctx, "rebase-merge/rewritten-pending")
				_ = closerR.Close()
			}
			continue

		case merge.InstExec:
			if cfg.execRunner == nil {
				return out, &merge.InvalidSequenceError{Position: doneCount - 1, Input: "exec", Reason: "ExecRunner is required"}
			}
			var tipC object.Commit
			if out.TipCommitID.IsSet() && (!rb.SquashOnto.IsSet() || out.TipCommitID != rb.SquashOnto) {
				if co, oErr := w.objs.Object(ctx, out.TipCommitID); oErr == nil {
					tipC = object.BindReader(co.(object.Commit), w.objs).(object.Commit)
				}
			}
			exRes, exErr := cfg.execRunner.RunExec(ctx, merge.ExecRequest{
				Position:   doneCount - 1,
				Command:    ins.Command,
				CurrentTip: tipC,
				Objects:    w.objs,
			})
			if exErr != nil {
				if rb.Options.RescheduleFailedExec || cfg.seqOpts.RescheduleFailedExec {
					resched := append(bytes.Clone(consumedLine), remainingTodo...)
					stTreeE, closerE, _, oErr := w.openWritableState(ctx)
					if oErr == nil {
						_ = stTreeE.WriteFileAtomic(ctx, "rebase-merge/git-rebase-todo", resched)
						_ = closerE.Close()
					}
				}
				out.Stopped = true
				out.StopReason = merge.StopExecFailed
				return out, nil
			}
			for _, obj := range exRes.Objects {
				if err := w.objs.Persist(ctx, obj); err != nil {
					return out, err
				}
				out.PersistedIDs = append(out.PersistedIDs, obj.ID())
			}
			if exRes.NewTip != nil && exRes.NewTip.ID() != out.TipCommitID {
				if err := w.objs.Persist(ctx, exRes.NewTip); err != nil {
					return out, err
				}
				out.PersistedIDs = append(out.PersistedIDs, exRes.NewTip.ID())
				ntTree, tErr := exRes.NewTip.Tree(ctx)
				if tErr != nil {
					return out, tErr
				}
				coRes, cErr := w.applyResetToTreeLocked(ctx, ntTree, cfg.filter, cfg.readOnly, cfg.pathValidator, cfg.lockWaitBound)
				if cErr != nil {
					return out, cErr
				}
				out.WrittenPaths = append(out.WrittenPaths, coRes.WrittenPaths...)
				out.RemovedPaths = append(out.RemovedPaths, coRes.RemovedPaths...)
				actor := w.fallbackStashActor(merge.PrepareCommitRequest{Committer: cfg.seqOpts.Prepare.Committer})
				if err := w.advanceHeadOrBranchLocked(ctx, reference.Name{}, true, out.TipCommitID, exRes.NewTip.ID(), actor, "rebase (exec)"); err != nil {
					return out, err
				}
				out.TipCommitID = exRes.NewTip.ID()
			}
			continue

		case merge.InstMerge:
			stepOut, stopped, mErr := w.executeRebaseMergeInstructionLocked(ctx, rb, ins, out.TipCommitID, cfg)
			if mErr != nil {
				return out, mErr
			}
			out.WrittenPaths = append(out.WrittenPaths, stepOut.WrittenPaths...)
			out.RemovedPaths = append(out.RemovedPaths, stepOut.RemovedPaths...)
			out.PersistedIDs = append(out.PersistedIDs, stepOut.PersistedIDs...)
			out.Notices = append(out.Notices, stepOut.Notices...)
			if stopped {
				out.Stopped = true
				out.StopReason = stepOut.StopReason
				out.StoppedCommit = stepOut.StoppedCommit
				out.AutoMergeID = stepOut.AutoMergeID
				out.MergeMessage = stepOut.MergeMessage
				out.Conflicts = stepOut.Conflicts
				return out, nil
			}
			out.TipCommitID = stepOut.TipCommitID
			if ins.Commit != nil {
				out.CompletedSteps = append(out.CompletedSteps, ins.Commit.ID())
			}
			continue

		default:
			// InstPick, InstReword, InstEdit, InstSquash, InstFixup:
			nextIsCombine := len(restIns) > 0 && (restIns[0].Kind == merge.InstSquash || restIns[0].Kind == merge.InstFixup)
			stepOut, stopped, pErr := w.executeRebasePickFamilyLocked(ctx, rb, ins, nextIsCombine, out.TipCommitID, cfg)
			if pErr != nil {
				return out, pErr
			}
			out.WrittenPaths = append(out.WrittenPaths, stepOut.WrittenPaths...)
			out.RemovedPaths = append(out.RemovedPaths, stepOut.RemovedPaths...)
			out.PersistedIDs = append(out.PersistedIDs, stepOut.PersistedIDs...)
			out.Notices = append(out.Notices, stepOut.Notices...)
			if stopped {
				out.Stopped = true
				out.StopReason = stepOut.StopReason
				out.StoppedCommit = stepOut.StoppedCommit
				out.TipCommitID = stepOut.TipCommitID
				out.AutoMergeID = stepOut.AutoMergeID
				out.MergeMessage = stepOut.MergeMessage
				out.Conflicts = stepOut.Conflicts
				return out, nil
			}
			out.TipCommitID = stepOut.TipCommitID
			if ins.Commit != nil {
				out.CompletedSteps = append(out.CompletedSteps, ins.Commit.ID())
			}
		}
	}
}

func (w *Worktree) executeRebasePickFamilyLocked(
	ctx context.Context,
	rb *statefiles.RebaseState,
	ins merge.Instruction,
	nextIsCombine bool,
	curTipID object.ID,
	cfg rebaseLoopCfg,
) (RebaseResult, bool, error) {
	srcCommit := object.BindReader(ins.Commit, w.objs).(object.Commit)
	isSquashOrFixup := ins.Kind == merge.InstSquash || ins.Kind == merge.InstFixup

	var curTipCommit object.Commit
	isRootTarget := rb.SquashOnto.IsSet() && curTipID == rb.SquashOnto
	if !isRootTarget && curTipID.IsSet() {
		co, oErr := w.objs.Object(ctx, curTipID)
		if oErr != nil {
			return RebaseResult{}, false, oErr
		}
		curTipCommit = object.BindReader(co.(object.Commit), w.objs).(object.Commit)
	}
	if isSquashOrFixup && curTipCommit == nil {
		return RebaseResult{}, false, &merge.InvalidSequenceError{
			Position: -1,
			Input:    ins.Kind.String(),
			Reason:   "cannot squash or fixup without a previous commit",
		}
	}

	idxSnap, _, err := w.readCurrentIndexSnapshot(ctx)
	if err != nil {
		return RebaseResult{}, false, err
	}

	prepOpts := cfg.seqOpts.Prepare
	if ins.Message != nil {
		prepOpts.Message = bytes.Clone(ins.Message)
	}
	allowReuse := cfg.seqOpts.AllowReuse && !cfg.seqOpts.ForceRebase && ins.Kind == merge.InstPick && !isRootTarget
	emptyPol := cfg.seqOpts.EmptyResult
	allowEmp := cfg.seqOpts.AllowEmpty || (ins.OriginallyEmpty && cfg.seqOpts.KeepInitialEmpty)

	stepMergeOpts := cfg.seqOpts.Merge
	stepMergeOpts.Tree.MaterializeConflicts = true
	stepRes, err := merge.CherryPick(ctx, w.objs, merge.CherryPickRequest{
		CurrentTip:           curTipCommit,
		Source:               srcCommit,
		Mainline:             cfg.seqOpts.Mainline,
		FastForward:          allowReuse,
		AllowEmpty:           allowEmp,
		KeepRedundantCommits: cfg.seqOpts.KeepRedundantCommits,
		EmptyResult:          emptyPol,
		Strategy:             cfg.seqOpts.Strategy,
		Merge:                stepMergeOpts,
		Prepare:              prepOpts,
	})
	if err != nil {
		return RebaseResult{}, false, err
	}
	if stepRes.Clean() && stepRes.Disposition == merge.DispositionEmptyDropped && !isSquashOrFixup && ins.Kind != merge.InstEdit {
		return RebaseResult{TipCommitID: curTipID, Notices: slices.Clone(stepRes.Notices)}, false, nil
	}

	srcAuthor, err := srcCommit.Author(ctx)
	if err != nil {
		return RebaseResult{}, false, err
	}
	srcMsg, err := readCommitMessageBytes(ctx, srcCommit)
	if err != nil {
		return RebaseResult{}, false, err
	}

	effectiveAuthor := srcAuthor
	var amendTarget object.ID
	var finalMsg []byte
	if isSquashOrFixup {
		firstAuth, aErr := curTipCommit.Author(ctx)
		if aErr != nil {
			return RebaseResult{}, false, aErr
		}
		effectiveAuthor = firstAuth
		amendTarget = curTipCommit.ID()
		prevMsg, mErr := readCommitMessageBytes(ctx, curTipCommit)
		if mErr != nil {
			return RebaseResult{}, false, mErr
		}
		switch {
		case ins.Message != nil:
			finalMsg = bytes.Clone(ins.Message)
		case ins.Kind == merge.InstFixup && (ins.FixupFlag == merge.FixupReplaceMessage || ins.FixupFlag == merge.FixupEditMessage):
			finalMsg = srcMsg
		case ins.Kind == merge.InstFixup:
			finalMsg = prevMsg
		default:
			// InstSquash combines messages (`prevMsg + "\n" + srcMsg`).
			var cb bytes.Buffer
			cb.Write(prevMsg)
			if len(prevMsg) > 0 && prevMsg[len(prevMsg)-1] != '\n' {
				cb.WriteByte('\n')
			}
			cb.WriteByte('\n')
			cb.Write(srcMsg)
			finalMsg = cb.Bytes()
		}
	} else if ins.Message != nil {
		finalMsg = bytes.Clone(ins.Message)
	} else {
		finalMsg = bytes.Clone(stepRes.AssembledMessage)
	}

	cp := cfg.commentPrefix
	if cp == "" {
		cp = "#"
	}
	stopped := !stepRes.Clean()
	mergeMsg := bytes.Clone(finalMsg)
	if len(stepRes.Conflicts) > 0 {
		mergeMsg = merge.AppendConflictsHint(
			mergeMsg,
			collectConflictPaths(merge.TreeResult{Tree: stepRes.Tree, Conflicts: stepRes.Conflicts}),
			cp,
			prepOpts.CleanupMode,
		)
	}
	var autoMergeID object.ID
	if len(stepRes.Conflicts) > 0 && stepRes.Tree != nil {
		autoMergeID = stepRes.Tree.ID()
	}

	// Track `current-fixups` and `rewritten-pending`.
	fixups := slices.Clone(rb.CurrentFixups)
	rwPending := slices.Clone(rb.RewrittenPending)
	if isSquashOrFixup {
		fk := statefiles.FixupSquash
		if ins.Kind == merge.InstFixup {
			if ins.FixupFlag == merge.FixupEditMessage {
				fk = statefiles.FixupFixupAmendMessage
			} else {
				fk = statefiles.FixupFixup
			}
		}
		fixups = append(fixups, statefiles.FixupRecord{Kind: fk, ID: srcCommit.ID()})
		if len(rwPending) == 0 {
			// Include the preceding base commit's original ID if found in rewritten-list, or curTipCommit.ID().
			baseOrig := curTipCommit.ID()
			for i := len(rb.RewrittenList) - 1; i >= 0; i-- {
				if rb.RewrittenList[i].NewID == curTipCommit.ID() {
					baseOrig = rb.RewrittenList[i].OldID
					break
				}
			}
			rwPending = append(rwPending, baseOrig)
		}
		rwPending = append(rwPending, srcCommit.ID())
	} else if nextIsCombine {
		fixups = nil
		rwPending = []object.ID{srcCommit.ID()}
	} else {
		fixups = nil
		rwPending = nil
	}

	authorScript := statefiles.AuthorScript{
		Name:  effectiveAuthor.Name,
		Email: effectiveAuthor.Email,
		Date:  statefiles.FormatSequencerAuthorDate(effectiveAuthor.When),
	}

	instRes, err := w.installMergeTreeLocked(ctx, mergeInstallRequest{
		operation:  OpRebase,
		stepMarker: srcCommit.ID().String(),
		inSequence: true,
		baseSnap:   idxSnap,
		mergeResult: merge.TreeResult{
			Tree:                stepRes.Tree,
			Conflicts:           stepRes.Conflicts,
			Settlements:         stepRes.Settlements,
			Notices:             stepRes.Notices,
			RenameLimit:         stepRes.RenameLimit,
			MaterializedMarkers: stepRes.MaterializedMarkers,
		},
		contentOpts:      cfg.seqOpts.Merge.Tree.Content,
		oursLabel:        cfg.seqOpts.Merge.Tree.OursLabel,
		theirsLabel:      cfg.seqOpts.Merge.Tree.TheirsLabel,
		filter:           cfg.filter,
		ignore:           cfg.ignore,
		readOnly:         cfg.readOnly,
		pathValidator:    cfg.pathValidator,
		conflictRecorder: cfg.conflictRecorder,
		autoUpdateRerere: cfg.autoUpdateRerere,
		lockWaitBound:    cfg.lockWaitBound,
		keepInstalling:   !stopped,
		publishState: func(pCtx context.Context, stTree statefiles.WritableStateTree) error {
			if !stopped {
				return nil
			}
			if autoMergeID.IsSet() {
				if err := statefiles.SetRootRef(WithOwnUpdate(pCtx, w), w.refs, "AUTO_MERGE", autoMergeID, statefiles.WriteOptions{Format: w.format}); err != nil {
					return err
				}
			}
			if err := statefiles.SetRootRef(WithOwnUpdate(pCtx, w), w.refs, "REBASE_HEAD", srcCommit.ID(), statefiles.WriteOptions{Format: w.format}); err != nil {
				return err
			}
			if err := stTree.WriteFileAtomic(pCtx, "MERGE_MSG", mergeMsg); err != nil {
				return err
			}
			if err := stTree.WriteFileAtomic(pCtx, "rebase-merge/message", finalMsg); err != nil {
				return err
			}
			if err := stTree.WriteFileAtomic(pCtx, "rebase-merge/stopped-sha", []byte(strings.ToLower(srcCommit.ID().String())+"\n")); err != nil {
				return err
			}
			asBytes, asErr := statefiles.FormatAuthorScript(authorScript, false)
			if asErr != nil {
				return asErr
			}
			if err := stTree.WriteFileAtomic(pCtx, "rebase-merge/author-script", asBytes); err != nil {
				return err
			}
			if amendTarget.IsSet() {
				if err := stTree.WriteFileAtomic(pCtx, "rebase-merge/amend", []byte(strings.ToLower(amendTarget.String())+"\n")); err != nil {
					return err
				}
			} else {
				_ = stTree.RemoveFile(pCtx, "rebase-merge/amend")
			}
			return w.writeRebaseFixupTracking(pCtx, stTree, fixups, rwPending, rb.RewrittenList)
		},
	})
	if err != nil {
		return RebaseResult{}, false, err
	}

	if stopped {
		reason := merge.StopConflict
		if stepRes.StoppedEmpty {
			reason = merge.StopEmpty
		}
		return RebaseResult{
			Stopped:       true,
			StopReason:    reason,
			StoppedCommit: srcCommit.ID(),
			TipCommitID:   curTipID,
			AutoMergeID:   autoMergeID,
			MergeMessage:  mergeMsg,
			Conflicts:     slices.Clone(stepRes.Conflicts),
			Notices:       slices.Clone(stepRes.Notices),
			WrittenPaths:  instRes.writtenPaths,
			RemovedPaths:  instRes.removedPaths,
			PersistedIDs:  instRes.persistedIDs,
		}, true, nil
	}

	// Clean step: commit (or amend for squash/fixup, or reuse for fast-forward pick).
	persisted := slices.Clone(instRes.persistedIDs)
	var finalCommit object.Commit
	var committer object.Identity

	if isSquashOrFixup || ins.Kind == merge.InstReword {
		var parents []object.Commit
		if isSquashOrFixup {
			rawP, pErr := curTipCommit.Parents(ctx)
			if pErr != nil {
				return RebaseResult{}, false, pErr
			}
			for _, p := range rawP {
				parents = append(parents, object.BindReader(p, w.objs).(object.Commit))
			}
		} else if curTipCommit != nil {
			parents = []object.Commit{curTipCommit}
		}
		authorCopy := merge.Actor{
			Name:  effectiveAuthor.Name,
			Email: effectiveAuthor.Email,
			When:  &effectiveAuthor.When,
		}
		prepared, pErr := merge.PrepareCommit(ctx, w.objs, merge.PrepareCommitRequest{
			Format:           w.format,
			Tree:             stepRes.Tree,
			Parents:          parents,
			Author:           &authorCopy,
			Committer:        prepOpts.Committer,
			IdentityResolver: prepOpts.IdentityResolver,
			Clock:            prepOpts.Clock,
			Message:          finalMsg,
			Provenance:       merge.ProvenanceCommit,
			CleanupMode:      prepOpts.CleanupMode,
			CommentPrefix:    cp,
			Signoff:          prepOpts.Signoff,
			AllowEmpty:       true,
			Context:          merge.CommitContextRebasePick,
		})
		if pErr != nil {
			return RebaseResult{}, false, pErr
		}
		if err := w.objs.Persist(ctx, prepared.Commit); err != nil {
			return RebaseResult{}, false, err
		}
		persisted = append(persisted, prepared.ID())
		finalCommit = prepared.Commit
		committer = prepared.Committer
	} else {
		finalCommit = stepRes.Commit
		if stepRes.Disposition != merge.DispositionReused && finalCommit != nil {
			if err := w.objs.Persist(ctx, finalCommit); err != nil {
				return RebaseResult{}, false, err
			}
			persisted = append(persisted, finalCommit.ID())
		}
		committer = effectiveAuthor
		if stepRes.Prepared != nil {
			committer = stepRes.Prepared.Committer
		}
	}

	// Update rewritten-list / rewritten-pending / edit-stop files.
	rwList := slices.Clone(rb.RewrittenList)
	if !nextIsCombine {
		if len(rwPending) > 0 {
			filtered := make([]statefiles.RewrittenPair, 0, len(rwList)+len(rwPending))
			pendSet := make(map[object.ID]bool, len(rwPending))
			for _, pid := range rwPending {
				pendSet[pid] = true
			}
			for _, pair := range rwList {
				if !pendSet[pair.OldID] {
					filtered = append(filtered, pair)
				}
			}
			for _, pid := range rwPending {
				filtered = append(filtered, statefiles.RewrittenPair{OldID: pid, NewID: finalCommit.ID()})
			}
			rwList = filtered
			rwPending = nil
			fixups = nil
		} else if stepRes.Disposition != merge.DispositionReused && ins.Kind != merge.InstEdit {
			rwList = append(rwList, statefiles.RewrittenPair{OldID: srcCommit.ID(), NewID: finalCommit.ID()})
		}
	}

	subj := formatOnelineSubject(finalMsg)
	actionWord := string(ins.Kind)
	histMsg := merge.NormalizeHistoryMessage(fmt.Sprintf("rebase (%s): %s", actionWord, subj))
	postStepState := func(cCtx context.Context) error {
		stTree, closer, _, oErr := w.openWritableState(cCtx)
		if oErr != nil {
			return oErr
		}
		defer func() { _ = closer.Close() }()
		_ = w.writeRebaseFixupTracking(cCtx, stTree, fixups, rwPending, rwList)
		if ins.Kind == merge.InstEdit {
			_ = statefiles.SetRootRef(WithOwnUpdate(cCtx, w), w.refs, "REBASE_HEAD", srcCommit.ID(), statefiles.WriteOptions{Format: w.format})
			_ = stTree.WriteFileAtomic(cCtx, "rebase-merge/amend", []byte(strings.ToLower(finalCommit.ID().String())+"\n"))
			_ = stTree.WriteFileAtomic(cCtx, "rebase-merge/stopped-sha", []byte(strings.ToLower(srcCommit.ID().String())+"\n"))
			_ = stTree.WriteFileAtomic(cCtx, "rebase-merge/message", finalMsg)
			if asBytes, asErr := statefiles.FormatAuthorScript(authorScript, false); asErr == nil {
				_ = stTree.WriteFileAtomic(cCtx, "rebase-merge/author-script", asBytes)
			}
		}
		return nil
	}
	if err := w.concludeStepCommitLocked(ctx, OpRebase, reference.Name{}, true, curTipID, finalCommit.ID(), committer, histMsg, postStepState); err != nil {
		return RebaseResult{}, false, err
	}

	if ins.Kind == merge.InstEdit {
		return RebaseResult{
			Stopped:       true,
			StopReason:    merge.StopEdit,
			StoppedCommit: srcCommit.ID(),
			TipCommitID:   finalCommit.ID(),
			MergeMessage:  finalMsg,
			Notices:       slices.Clone(stepRes.Notices),
			WrittenPaths:  instRes.writtenPaths,
			RemovedPaths:  instRes.removedPaths,
			PersistedIDs:  persisted,
		}, true, nil
	}

	return RebaseResult{
		TipCommitID:  finalCommit.ID(),
		Notices:      slices.Clone(stepRes.Notices),
		WrittenPaths: instRes.writtenPaths,
		RemovedPaths: instRes.removedPaths,
		PersistedIDs: persisted,
	}, false, nil
}

func (w *Worktree) writeRebaseFixupTracking(
	ctx context.Context,
	stTree statefiles.WritableStateTree,
	fixups []statefiles.FixupRecord,
	rwPending []object.ID,
	rwList []statefiles.RewrittenPair,
) error {
	if len(fixups) > 0 {
		var sb strings.Builder
		for i, fx := range fixups {
			if i > 0 {
				sb.WriteByte('\n')
			}
			sb.WriteString(fx.Kind.String())
			sb.WriteByte(' ')
			sb.WriteString(strings.ToLower(fx.ID.String()))
		}
		if err := stTree.WriteFileAtomic(ctx, "rebase-merge/current-fixups", []byte(sb.String())); err != nil {
			return err
		}
	} else {
		_ = stTree.RemoveFile(ctx, "rebase-merge/current-fixups")
	}
	if len(rwPending) > 0 {
		var pb bytes.Buffer
		for _, pid := range rwPending {
			pb.WriteString(strings.ToLower(pid.String()))
			pb.WriteByte('\n')
		}
		if err := stTree.WriteFileAtomic(ctx, "rebase-merge/rewritten-pending", pb.Bytes()); err != nil {
			return err
		}
	} else {
		_ = stTree.RemoveFile(ctx, "rebase-merge/rewritten-pending")
	}
	if len(rwList) > 0 {
		var lb bytes.Buffer
		for _, pair := range rwList {
			lb.WriteString(strings.ToLower(pair.OldID.String()))
			lb.WriteByte(' ')
			lb.WriteString(strings.ToLower(pair.NewID.String()))
			lb.WriteByte('\n')
		}
		if err := stTree.WriteFileAtomic(ctx, "rebase-merge/rewritten-list", lb.Bytes()); err != nil {
			return err
		}
	} else {
		_ = stTree.RemoveFile(ctx, "rebase-merge/rewritten-list")
	}
	return nil
}

func (w *Worktree) executeRebaseMergeInstructionLocked(
	ctx context.Context,
	rb *statefiles.RebaseState,
	ins merge.Instruction,
	curTipID object.ID,
	cfg rebaseLoopCfg,
) (RebaseResult, bool, error) {
	co, err := w.objs.Object(ctx, curTipID)
	if err != nil {
		return RebaseResult{}, false, err
	}
	headCommit := object.BindReader(co.(object.Commit), w.objs).(object.Commit)
	headTree, err := headCommit.Tree(ctx)
	if err != nil {
		return RebaseResult{}, false, err
	}

	var targetCommits []object.Commit
	var targetIDs []object.ID
	var targetLabels []string
	rawRefs := reference.RawView(w.refs)
	for _, mt := range ins.MergeTargets {
		var tc object.Commit
		lbl := mt.Label
		if mt.Label == "onto" && rb.Onto.IsSet() {
			oo, oErr := w.objs.Object(ctx, rb.Onto)
			if oErr != nil {
				return RebaseResult{}, false, oErr
			}
			tc = object.BindReader(oo.(object.Commit), w.objs).(object.Commit)
		} else if mt.Label != "" && rawRefs != nil {
			res, rErr := reference.Resolve(ctx, rawRefs, reference.MustNewName("refs/rewritten/"+mt.Label))
			if rErr != nil {
				return RebaseResult{}, false, rErr
			}
			oo, oErr := w.objs.Object(ctx, res.ID)
			if oErr != nil {
				return RebaseResult{}, false, oErr
			}
			tc = object.BindReader(oo.(object.Commit), w.objs).(object.Commit)
		} else if mt.Commit != nil {
			tc = object.BindReader(mt.Commit, w.objs).(object.Commit)
			lbl = tc.ID().String()
		}
		targetCommits = append(targetCommits, tc)
		targetIDs = append(targetIDs, tc.ID())
		targetLabels = append(targetLabels, lbl)
	}

	var strategies []merge.Strategy
	if cfg.seqOpts.Strategy != nil {
		strategies = []merge.Strategy{cfg.seqOpts.Strategy}
	}
	stratRes, isOrt, err := w.executeMergeStrategies(
		ctx,
		headCommit,
		targetCommits,
		targetLabels,
		strategies,
		cfg.seqOpts.Merge,
		true,
	)
	if err != nil {
		return RebaseResult{}, false, err
	}

	var mergeMsg []byte
	var authorOverride *merge.Actor
	if ins.Message != nil {
		mergeMsg = bytes.Clone(ins.Message)
	} else if ins.Commit != nil && ins.MergeFlag != merge.FlagNone {
		srcC := object.BindReader(ins.Commit, w.objs).(object.Commit)
		mergeMsg, _ = readCommitMessageBytes(ctx, srcC)
		if srcAuth, aErr := srcC.Author(ctx); aErr == nil {
			authorOverride = &merge.Actor{Name: srcAuth.Name, Email: srcAuth.Email, When: &srcAuth.When}
		}
	} else {
		mergeMsg = []byte(fmt.Sprintf("Merge branch '%s'\n", targetLabels[0]))
	}
	cp := cfg.commentPrefix
	if cp == "" {
		cp = "#"
	}
	stopped := !stratRes.Clean()
	if stopped {
		mergeMsg = merge.AppendConflictsHint(mergeMsg, collectConflictPaths(stratRes.TreeResult), cp, cfg.seqOpts.Prepare.CleanupMode)
	}
	var autoMergeID object.ID
	if stopped && isOrt && stratRes.Tree != nil {
		autoMergeID = stratRes.Tree.ID()
	}

	idxSnap, _, err := w.readCurrentIndexSnapshot(ctx)
	if err != nil {
		return RebaseResult{}, false, err
	}
	instRes, err := w.installMergeTreeLocked(ctx, mergeInstallRequest{
		operation:        OpRebase,
		inSequence:       true,
		baseSnap:         idxSnap,
		headTree:         headTree,
		mergeResult:      stratRes.TreeResult,
		contentOpts:      cfg.seqOpts.Merge.Tree.Content,
		oursLabel:        cfg.seqOpts.Merge.Tree.OursLabel,
		theirsLabel:      cfg.seqOpts.Merge.Tree.TheirsLabel,
		baseLabel:        stratRes.BaseLabel,
		filter:           cfg.filter,
		ignore:           cfg.ignore,
		readOnly:         cfg.readOnly,
		pathValidator:    cfg.pathValidator,
		conflictRecorder: cfg.conflictRecorder,
		autoUpdateRerere: cfg.autoUpdateRerere,
		lockWaitBound:    cfg.lockWaitBound,
		keepInstalling:   !stopped,
		publishState: func(pCtx context.Context, stTree statefiles.WritableStateTree) error {
			if !stopped {
				return nil
			}
			var mhBuf bytes.Buffer
			for _, tid := range targetIDs {
				mhBuf.WriteString(strings.ToLower(tid.String()))
				mhBuf.WriteByte('\n')
			}
			if err := stTree.WriteFileAtomic(pCtx, "MERGE_HEAD", mhBuf.Bytes()); err != nil {
				return err
			}
			if err := stTree.WriteFileAtomic(pCtx, "MERGE_MSG", mergeMsg); err != nil {
				return err
			}
			if autoMergeID.IsSet() {
				if err := statefiles.SetRootRef(WithOwnUpdate(pCtx, w), w.refs, "AUTO_MERGE", autoMergeID, statefiles.WriteOptions{Format: w.format}); err != nil {
					return err
				}
			}
			if ins.Commit != nil {
				_ = statefiles.SetRootRef(WithOwnUpdate(pCtx, w), w.refs, "REBASE_HEAD", ins.Commit.ID(), statefiles.WriteOptions{Format: w.format})
			}
			return nil
		},
	})
	if err != nil {
		return RebaseResult{}, false, err
	}
	if stopped {
		var stoppedID object.ID
		if ins.Commit != nil {
			stoppedID = ins.Commit.ID()
		} else {
			stoppedID = targetIDs[0]
		}
		return RebaseResult{
			Stopped:       true,
			StopReason:    merge.StopConflict,
			StoppedCommit: stoppedID,
			TipCommitID:   curTipID,
			AutoMergeID:   autoMergeID,
			MergeMessage:  mergeMsg,
			Conflicts:     slices.Clone(stratRes.Conflicts),
			Notices:       slices.Clone(stratRes.Notices),
			WrittenPaths:  instRes.writtenPaths,
			RemovedPaths:  instRes.removedPaths,
			PersistedIDs:  instRes.persistedIDs,
		}, true, nil
	}

	parents := append([]object.Commit{headCommit}, targetCommits...)
	prepared, err := merge.PrepareCommit(ctx, w.objs, merge.PrepareCommitRequest{
		Format:           w.format,
		Tree:             stratRes.Tree,
		Parents:          parents,
		Author:           authorOverride,
		Committer:        cfg.seqOpts.Prepare.Committer,
		IdentityResolver: cfg.seqOpts.Prepare.IdentityResolver,
		Clock:            cfg.seqOpts.Prepare.Clock,
		Message:          mergeMsg,
		Provenance:       merge.ProvenanceMerge,
		CleanupMode:      cfg.seqOpts.Prepare.CleanupMode,
		CommentPrefix:    cp,
		AllowEmpty:       true,
		Context:          merge.CommitContextMerge,
	})
	if err != nil {
		return RebaseResult{}, false, err
	}
	if err := w.objs.Persist(ctx, prepared.Commit); err != nil {
		return RebaseResult{}, false, err
	}
	persisted := append(slices.Clone(instRes.persistedIDs), prepared.ID())
	histMsg := merge.NormalizeHistoryMessage(fmt.Sprintf("rebase (merge): %s", formatOnelineSubject(prepared.FinalMessage)))
	var postMergeStep func(context.Context) error
	if ins.Commit != nil {
		rwList := append(slices.Clone(rb.RewrittenList), statefiles.RewrittenPair{OldID: ins.Commit.ID(), NewID: prepared.ID()})
		postMergeStep = func(cCtx context.Context) error {
			stTree, closer, _, oErr := w.openWritableState(cCtx)
			if oErr != nil {
				return oErr
			}
			defer func() { _ = closer.Close() }()
			_ = w.writeRebaseFixupTracking(cCtx, stTree, nil, nil, rwList)
			return nil
		}
	}
	if err := w.concludeStepCommitLocked(ctx, OpRebase, reference.Name{}, true, curTipID, prepared.ID(), prepared.Committer, histMsg, postMergeStep); err != nil {
		return RebaseResult{}, false, err
	}
	return RebaseResult{
		TipCommitID:  prepared.ID(),
		Notices:      slices.Clone(stratRes.Notices),
		WrittenPaths: instRes.writtenPaths,
		RemovedPaths: instRes.removedPaths,
		PersistedIDs: persisted,
	}, false, nil
}

func (w *Worktree) finishRebaseLocked(
	ctx context.Context,
	rb *statefiles.RebaseState,
	finalTipID object.ID,
	cfg rebaseLoopCfg,
) (RebaseResult, error) {
	actor := w.fallbackStashActor(merge.PrepareCommitRequest{Committer: cfg.seqOpts.Prepare.Committer})
	headRef := w.effectiveHeadRef()

	var batches []reference.Batch
	var branchUpdates []reference.Update
	if !rb.DetachedHead && rb.HeadName != "" && strings.HasPrefix(rb.HeadName, "refs/") {
		targetBranch := reference.MustNewName(rb.HeadName)
		oldExp := reference.ExpectAny()
		if rb.OrigHead.IsSet() {
			oldExp = reference.ExpectID(rb.OrigHead)
		}
		branchUpdates = append(branchUpdates, reference.Update{
			Name: targetBranch,
			Old:  oldExp,
			New:  reference.SetDirect(finalTipID),
		})
	}
	for _, urec := range rb.UpdateRefs {
		if !urec.AfterID.IsSet() || urec.AfterID.IsNull() {
			continue
		}
		oldExp := reference.ExpectNoRef()
		if urec.BeforeID.IsSet() && !urec.BeforeID.IsNull() {
			oldExp = reference.ExpectID(urec.BeforeID)
		}
		branchUpdates = append(branchUpdates, reference.Update{
			Name: urec.Ref,
			Old:  oldExp,
			New:  reference.SetDirect(urec.AfterID),
		})
	}
	if len(branchUpdates) > 0 {
		batches = append(batches, reference.Batch{Updates: branchUpdates})
	}
	if !rb.DetachedHead && rb.HeadName != "" && strings.HasPrefix(rb.HeadName, "refs/") {
		targetBranch := reference.MustNewName(rb.HeadName)
		batches = append(batches, reference.Batch{
			Updates: []reference.Update{{
				Name:    headRef,
				Old:     reference.ExpectID(finalTipID),
				New:     reference.SetSymbolic(targetBranch),
				NoDeref: true,
			}},
		})
	}

	w.coord.frameMu.Lock()
	w.coord.activeTransition = &TransitionRecord{
		Operation:          OpRebase,
		Phase:              PhaseConcluding,
		ConcludingCommitID: finalTipID,
		PendingBatches:     batches,
	}
	w.coord.frameMu.Unlock()

	for i, b := range batches {
		histMsg := fmt.Sprintf("rebase (finish): %s onto %s", rb.HeadName, rb.Onto)
		if i == 1 {
			histMsg = fmt.Sprintf("rebase (finish): returning to %s", rb.HeadName)
		}
		updCtx := reflog.WithLogMetadata(WithOwnUpdate(ctx, w), actor, merge.NormalizeHistoryMessage(histMsg))
		if _, err := w.refs.Update(updCtx, b); err != nil {
			return RebaseResult{}, err
		}
		w.coord.frameMu.Lock()
		if w.coord.activeTransition != nil {
			w.coord.activeTransition.AppliedBatchCount = i + 1
		}
		w.coord.frameMu.Unlock()
	}

	var rwPairs []merge.RewritePair
	for _, p := range rb.RewrittenList {
		rwPairs = append(rwPairs, merge.RewritePair{OldID: p.OldID, NewID: p.NewID})
	}

	stTree, closer, _, err := w.openWritableState(ctx)
	if err != nil {
		return RebaseResult{}, err
	}
	cErr := statefiles.ClearRebaseState(WithOwnUpdate(ctx, w), stTree, w.refs, true)
	_ = closer.Close()
	if cErr != nil {
		return RebaseResult{}, cErr
	}

	w.coord.frameMu.Lock()
	w.coord.activeTransition = nil
	w.coord.sequenceImages = nil
	w.coord.sequenceStartIndex = nil
	w.coord.frameMu.Unlock()

	autostashConf := false
	if rb.AutoStash.IsSet() {
		asRes, asErr := w.applyStashLocked(ctx, ApplyStashOptions{
			StashID:        rb.AutoStash,
			AutostashOwner: OpRebase,
			Merge:          merge.DefaultTreeOptions(),
			Filter:         cfg.filter,
			Ignore:         cfg.ignore,
			LockWaitBound:  cfg.lockWaitBound,
		}, false)
		if asErr != nil || !asRes.Clean {
			autostashConf = true
			_ = w.saveStashCommitToStackLocked(ctx, rb.AutoStash, actor, "rebase autostash")
		}
	}

	if cfg.seqOpts.Prepare.Hooks.PostRewrite != nil && !cfg.seqOpts.Prepare.Hooks.SkipPostRewrite && len(rwPairs) > 0 {
		_, _ = cfg.seqOpts.Prepare.Hooks.PostRewrite.RunPostRewrite(ctx, "rebase", rwPairs)
	}

	return RebaseResult{
		Clean:               true,
		TipCommitID:         finalTipID,
		AutostashConflicted: autostashConf,
		RewrittenPairs:      rwPairs,
	}, nil
}

// AMEmptyPolicy selects how [Worktree.StartAM] handles mails lacking a patch.
type AMEmptyPolicy uint8

const (
	// AMEmptyStop (the zero value and explicit default) stops on an empty mail.
	AMEmptyStop AMEmptyPolicy = 0
	// AMEmptyDrop drops an empty mail and advances to the next mail.
	AMEmptyDrop AMEmptyPolicy = 1
	// AMEmptyKeep prepares and publishes an empty commit for an empty mail.
	AMEmptyKeep AMEmptyPolicy = 2
)

// Valid reports whether p is a defined [AMEmptyPolicy].
func (p AMEmptyPolicy) Valid() bool {
	return p <= AMEmptyKeep
}

// String returns the canonical name of p.
func (p AMEmptyPolicy) String() string {
	switch p {
	case AMEmptyStop:
		return "stop"
	case AMEmptyDrop:
		return "drop"
	case AMEmptyKeep:
		return "keep"
	default:
		return fmt.Sprintf("AMEmptyPolicy(%d)", uint8(p))
	}
}

// AMStepOutcome describes the outcome of one completed or skipped mail step
// during [Worktree.StartAM], [Worktree.Continue], or [Worktree.Skip].
type AMStepOutcome struct {
	Ordinal        int
	Disposition    merge.StepDisposition
	AlreadyApplied bool
	ThreeWayUsed   bool
	CommitID       object.ID
	TreeID         object.ID
	HistoryMessage string
	HookReports    []merge.HookReport
}

// AMMailItem carries one decoded mail step supplied to [Worktree.StartAM].
type AMMailItem struct {
	RawMail        []byte
	Patch          []byte
	Message        []byte
	Subject        string
	MessageID      string
	Author         object.Identity
	OriginalCommit object.ID
	Info           []byte
}

// AMKeepMode selects subject-bracket cleanup behavior for [Worktree.StartAM]
// and [AMMailDecodeRequest].
type AMKeepMode uint8

const (
	// AMKeepUnset leaves the `rebase-apply/keep` option file absent (default cleanup).
	AMKeepUnset AMKeepMode = 0
	// AMKeepStrip strips `Re:`, colons, and all leading `[...]` pairs (`keep = "f"`).
	AMKeepStrip AMKeepMode = 1
	// AMKeepSubject preserves the raw `Subject:` line (`keep = "t"`).
	AMKeepSubject AMKeepMode = 2
	// AMKeepNonPatchBrackets strips `[PATCH...]` while retaining other bracketed prefixes (`keep = "b"`).
	AMKeepNonPatchBrackets AMKeepMode = 3
)

// Valid reports whether m is a defined [AMKeepMode].
func (m AMKeepMode) Valid() bool { return m <= AMKeepNonPatchBrackets }

// WireName returns the persisted `rebase-apply/keep` value (`""`, `"f"`, `"t"`, or `"b"`).
func (m AMKeepMode) WireName() string {
	switch m {
	case AMKeepStrip:
		return "f"
	case AMKeepSubject:
		return "t"
	case AMKeepNonPatchBrackets:
		return "b"
	default:
		return ""
	}
}

// String returns a human-readable representation of m.
func (m AMKeepMode) String() string {
	if !m.Valid() {
		return fmt.Sprintf("AMKeepMode(%d)", uint8(m))
	}
	if m == AMKeepUnset {
		return "unset"
	}
	return m.WireName()
}

// ParseAMKeepMode parses a persisted `rebase-apply/keep` value.
func ParseAMKeepMode(raw string) (AMKeepMode, bool) {
	switch raw {
	case "":
		return AMKeepUnset, true
	case "f", "false":
		return AMKeepStrip, true
	case "t", "true":
		return AMKeepSubject, true
	case "b":
		return AMKeepNonPatchBrackets, true
	default:
		return 0, false
	}
}

// AMScissorsMode selects scissors-line body trimming for [Worktree.StartAM] and
// [AMMailDecodeRequest].
type AMScissorsMode uint8

const (
	// AMScissorsUnset leaves the `rebase-apply/scissors` option file absent.
	AMScissorsUnset AMScissorsMode = 0
	// AMScissorsDisabled explicitly disables scissors trimming (`scissors = "f"`).
	AMScissorsDisabled AMScissorsMode = 1
	// AMScissorsEnabled enables scissors trimming (`scissors = "t"`).
	AMScissorsEnabled AMScissorsMode = 2
)

// Valid reports whether m is a defined [AMScissorsMode].
func (m AMScissorsMode) Valid() bool { return m <= AMScissorsEnabled }

// WireName returns the persisted `rebase-apply/scissors` value (`""`, `"f"`, or `"t"`).
func (m AMScissorsMode) WireName() string {
	switch m {
	case AMScissorsDisabled:
		return "f"
	case AMScissorsEnabled:
		return "t"
	default:
		return ""
	}
}

// String returns a human-readable representation of m.
func (m AMScissorsMode) String() string {
	if !m.Valid() {
		return fmt.Sprintf("AMScissorsMode(%d)", uint8(m))
	}
	if m == AMScissorsUnset {
		return "unset"
	}
	return m.WireName()
}

// ParseAMScissorsMode parses a persisted `rebase-apply/scissors` value.
func ParseAMScissorsMode(raw string) (AMScissorsMode, bool) {
	switch raw {
	case "":
		return AMScissorsUnset, true
	case "f", "false":
		return AMScissorsDisabled, true
	case "t", "true":
		return AMScissorsEnabled, true
	default:
		return 0, false
	}
}

// AMQuotedCRMode selects quoted-CR handling for [Worktree.StartAM] and
// [AMMailDecodeRequest].
type AMQuotedCRMode uint8

const (
	// AMQuotedCRUnset leaves the `rebase-apply/quoted-cr` option file absent.
	AMQuotedCRUnset AMQuotedCRMode = 0
	// AMQuotedCRNowarn keeps CRLF without warning (`quoted-cr = "nowarn"`).
	AMQuotedCRNowarn AMQuotedCRMode = 1
	// AMQuotedCRWarn keeps CRLF with warning (`quoted-cr = "warn"`).
	AMQuotedCRWarn AMQuotedCRMode = 2
	// AMQuotedCRStrip strips CR before LF (`quoted-cr = "strip"`).
	AMQuotedCRStrip AMQuotedCRMode = 3
)

// Valid reports whether m is a defined [AMQuotedCRMode].
func (m AMQuotedCRMode) Valid() bool { return m <= AMQuotedCRStrip }

// WireName returns the persisted `rebase-apply/quoted-cr` value (`""`, `"nowarn"`, `"warn"`, or `"strip"`).
func (m AMQuotedCRMode) WireName() string {
	switch m {
	case AMQuotedCRNowarn:
		return "nowarn"
	case AMQuotedCRWarn:
		return "warn"
	case AMQuotedCRStrip:
		return "strip"
	default:
		return ""
	}
}

// String returns a human-readable representation of m.
func (m AMQuotedCRMode) String() string {
	if !m.Valid() {
		return fmt.Sprintf("AMQuotedCRMode(%d)", uint8(m))
	}
	if m == AMQuotedCRUnset {
		return "unset"
	}
	return m.WireName()
}

// ParseAMQuotedCRMode parses a persisted `rebase-apply/quoted-cr` value.
func ParseAMQuotedCRMode(raw string) (AMQuotedCRMode, bool) {
	switch raw {
	case "":
		return AMQuotedCRUnset, true
	case "nowarn":
		return AMQuotedCRNowarn, true
	case "warn":
		return AMQuotedCRWarn, true
	case "strip":
		return AMQuotedCRStrip, true
	default:
		return 0, false
	}
}

func formatAMApplyOptTokens(pOpts patch.ParseOptions, aOpts patch.ApplyOptions) []string {
	var tokens []string
	defApply := patch.DefaultApplyOptions()
	strip := aOpts.StripComponents
	if pOpts.StripComponents != patch.DefaultStripComponents && strip == defApply.StripComponents {
		strip = pOpts.StripComponents
	}
	if strip != patch.DefaultStripComponents {
		tokens = append(tokens, fmt.Sprintf("-p%d", strip))
	}
	if aOpts.Directory != "" {
		tokens = append(tokens, "--directory="+aOpts.Directory)
	}
	for _, r := range aOpts.Selection {
		if r.Exclude {
			tokens = append(tokens, "--exclude="+r.Pattern)
		} else {
			tokens = append(tokens, "--include="+r.Pattern)
		}
	}
	if aOpts.ReduceContext {
		tokens = append(tokens, fmt.Sprintf("-C%d", aOpts.MinContext))
	}
	if aOpts.AllowZeroContext {
		tokens = append(tokens, "--unidiff-zero")
	}
	if aOpts.InaccurateEOF {
		tokens = append(tokens, "--inaccurate-eof")
	}
	if aOpts.Reject {
		tokens = append(tokens, "--reject")
	}
	switch aOpts.WhitespaceMatch {
	case patch.WhitespaceMatchSpaceChange:
		tokens = append(tokens, "--ignore-space-change")
	case patch.WhitespaceMatchAll:
		tokens = append(tokens, "--ignore-whitespace")
	}
	if aOpts.WhitespaceAction != defApply.WhitespaceAction && aOpts.WhitespaceAction.Valid() {
		tokens = append(tokens, "--whitespace="+aOpts.WhitespaceAction.String())
	}
	return tokens
}

func restoreAMApplyOptTokens(tokens []string, pOpts *patch.ParseOptions, aOpts *patch.ApplyOptions) {
	for _, tok := range tokens {
		switch {
		case strings.HasPrefix(tok, "-p"):
			if n, err := strconv.Atoi(strings.TrimPrefix(tok, "-p")); err == nil && n >= 0 {
				pOpts.StripComponents = n
				aOpts.StripComponents = n
			}
		case strings.HasPrefix(tok, "-C"):
			if n, err := strconv.Atoi(strings.TrimPrefix(tok, "-C")); err == nil && n >= 0 {
				aOpts.ReduceContext = true
				aOpts.MinContext = n
			}
		case strings.HasPrefix(tok, "--directory="):
			aOpts.Directory = strings.TrimPrefix(tok, "--directory=")
		case strings.HasPrefix(tok, "--exclude="):
			aOpts.Selection = append(aOpts.Selection, patch.ExcludePath(strings.TrimPrefix(tok, "--exclude=")))
		case strings.HasPrefix(tok, "--include="):
			aOpts.Selection = append(aOpts.Selection, patch.IncludePath(strings.TrimPrefix(tok, "--include=")))
		case tok == "--unidiff-zero":
			aOpts.AllowZeroContext = true
		case tok == "--inaccurate-eof":
			aOpts.InaccurateEOF = true
		case tok == "--reject":
			aOpts.Reject = true
		case tok == "--ignore-space-change":
			aOpts.WhitespaceMatch = patch.WhitespaceMatchSpaceChange
		case tok == "--ignore-whitespace":
			aOpts.WhitespaceMatch = patch.WhitespaceMatchAll
		case strings.HasPrefix(tok, "--whitespace="):
			switch strings.TrimPrefix(tok, "--whitespace=") {
			case "nowarn":
				aOpts.WhitespaceAction = patch.WhitespaceNowarn
			case "warn":
				aOpts.WhitespaceAction = patch.WhitespaceWarn
			case "fix":
				aOpts.WhitespaceAction = patch.WhitespaceFix
			case "error":
				aOpts.WhitespaceAction = patch.WhitespaceError
			case "error-all":
				aOpts.WhitespaceAction = patch.WhitespaceErrorAll
			}
		}
	}
}

// AMMailDecodeRequest describes a queued raw patch mail in `.git/rebase-apply/`
// together with its persisted mail-reading options.
type AMMailDecodeRequest struct {
	Ordinal   int
	RawMail   []byte
	Keep      AMKeepMode
	Scissors  AMScissorsMode
	QuotedCR  AMQuotedCRMode
	UTF8      opt.Toggle
	MessageID bool
}

// AMMailDecoder decodes a queued raw patch mail stored in `.git/rebase-apply/`
// when resuming a stopped `am` sequence via [Worktree.Continue] or
// [Worktree.Skip].
type AMMailDecoder interface {
	DecodeAMMail(ctx context.Context, req AMMailDecodeRequest) (AMMailItem, error)
}

// AMMailDecoderFunc adapts an ordinary function to [AMMailDecoder].
type AMMailDecoderFunc func(ctx context.Context, req AMMailDecodeRequest) (AMMailItem, error)

// DecodeAMMail invokes f(ctx, req) when f is non-nil.
func (f AMMailDecoderFunc) DecodeAMMail(ctx context.Context, req AMMailDecodeRequest) (AMMailItem, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in AMMailDecoderFunc.DecodeAMMail is misuse")
	}
	if f == nil {
		return AMMailItem{}, &InvalidOptionsError{Option: "MailDecoder", Reason: "nil AMMailDecoderFunc"}
	}
	if err := ctx.Err(); err != nil {
		return AMMailItem{}, err
	}
	return f(ctx, req)
}

// AMStartOptions configures [Worktree.StartAM] using plain scalar fields whose
// zero values mean literal off/unset.
type AMStartOptions struct {
	Mails                     []AMMailItem
	Quiet                     bool
	UTF8                      bool
	MessageID                 bool
	Keep                      AMKeepMode
	Scissors                  AMScissorsMode
	QuotedCR                  AMQuotedCRMode
	AllowEmpty                bool
	EmptyPolicy               AMEmptyPolicy
	IgnoreDate                bool
	CommitterDateIsAuthorDate bool
	NoVerify                  bool
	AMHooks                   merge.AMHooks
	MailDecoder               AMMailDecoder
	ReflogAction              string
	ExplicitHistoryMessage    string
	Prepare                   merge.PrepareCommitRequest
	PatchParse                patch.ParseOptions
	PatchApply                patch.ApplyOptions
	Merge                     merge.TreeOptions
	Filter                    Filter
	Ignore                    Ignore
	ReadOnly                  ReadOnlyRule
	PathValidator             index.EntryValidator
	ConflictRecorder          ConflictRecorder
	AutoUpdateRerere          opt.Toggle
	LockWaitBound             time.Duration
}

// DefaultAMStartOptions returns standard options for [Worktree.StartAM].
func DefaultAMStartOptions() AMStartOptions {
	return AMStartOptions{
		UTF8:        true,
		EmptyPolicy: AMEmptyStop,
		Prepare:     merge.DefaultPrepareCommitRequest(),
		PatchParse:  patch.DefaultParseOptions(),
		PatchApply:  patch.DefaultApplyOptions(),
		Merge:       merge.DefaultAMTreeOptions(),
	}
}

// AMResult reports the completed or stopped outcome of [Worktree.StartAM].
type AMResult struct {
	Clean            bool
	Stopped          bool
	StopReason       merge.SequenceStopReason
	StoppedPatch     int
	PendingMessage   []byte
	Conflicts        []merge.Conflict
	TipCommitID      object.ID
	CompletedCommits []object.ID
	StepOutcomes     []AMStepOutcome
	PostHookReports  []merge.HookReport
	WrittenPaths     []string
	RemovedPaths     []string
	PersistedIDs     []object.ID
}

// StartAM writes standalone `rebase-apply/` state and applies decoded mail
// patches sequentially onto w.
func (w *Worktree) StartAM(ctx context.Context, opts AMStartOptions) (AMResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.StartAM is misuse")
	}
	if len(opts.Mails) == 0 {
		return AMResult{}, &InvalidOptionsError{Option: "Mails", Reason: "at least one AMMailItem is required"}
	}
	if !opts.EmptyPolicy.Valid() {
		return AMResult{}, &InvalidOptionsError{Option: "EmptyPolicy", Value: opts.EmptyPolicy.String(), Reason: "invalid AMEmptyPolicy"}
	}
	if !opts.Keep.Valid() {
		return AMResult{}, &InvalidOptionsError{Option: "Keep", Value: opts.Keep.String(), Reason: "invalid AMKeepMode"}
	}
	if !opts.Scissors.Valid() {
		return AMResult{}, &InvalidOptionsError{Option: "Scissors", Value: opts.Scissors.String(), Reason: "invalid AMScissorsMode"}
	}
	if !opts.QuotedCR.Valid() {
		return AMResult{}, &InvalidOptionsError{Option: "QuotedCR", Value: opts.QuotedCR.String(), Reason: "invalid AMQuotedCRMode"}
	}
	if !opts.AutoUpdateRerere.Valid() {
		return AMResult{}, &InvalidOptionsError{Option: "AutoUpdateRerere", Value: opts.AutoUpdateRerere.String(), Reason: "invalid opt.Toggle"}
	}
	if err := merge.ValidateAMHooks(opts.AMHooks); err != nil {
		return AMResult{}, &InvalidOptionsError{Option: "AMHooks", Reason: err.Error(), Cause: err}
	}
	if fn, ok := opts.Prepare.ProgramPermission.(merge.ProgramPermissionCheckerFunc); ok && fn == nil {
		return AMResult{}, &InvalidOptionsError{Option: "Prepare.ProgramPermission", Reason: "nil ProgramPermissionCheckerFunc"}
	}
	if fn, ok := opts.Prepare.IdentityResolver.(merge.IdentityResolverFunc); ok && fn == nil {
		return AMResult{}, &InvalidOptionsError{Option: "Prepare.IdentityResolver", Reason: "nil IdentityResolverFunc"}
	}
	if fn, ok := opts.Prepare.Signer.(signature.SignerFunc); ok && fn == nil {
		return AMResult{}, &InvalidOptionsError{Option: "Prepare.Signer", Reason: "nil SignerFunc"}
	}
	if fn, ok := opts.MailDecoder.(AMMailDecoderFunc); ok && fn == nil {
		return AMResult{}, &InvalidOptionsError{Option: "MailDecoder", Reason: "nil AMMailDecoderFunc"}
	}
	if err := ctx.Err(); err != nil {
		return AMResult{}, err
	}

	unlockOp, err := w.acquireOpLock(ctx, opts.LockWaitBound)
	if err != nil {
		return AMResult{}, err
	}
	defer unlockOp()

	if err := w.checkReadyAndOverlapLocked(ctx, OpAM, false); err != nil {
		return AMResult{}, err
	}
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return AMResult{}, err
	}

	_, _, _, headID, headTree, err := w.resolveHeadState(ctx)
	if err != nil {
		return AMResult{}, err
	}
	_, curIdx, err := w.readCurrentIndexSnapshot(ctx)
	if err != nil {
		return AMResult{}, err
	}
	if uErr := checkIndexUnmerged(curIdx); uErr != nil {
		return AMResult{}, &OperationPreconditionError{
			Operation:    OpAM,
			Precondition: "unmerged-index",
			Reason:       "cannot start am with unmerged index entries",
			Cause:        uErr,
		}
	}
	dirtyIndex := w.requireIndexMatchesHeadTree(ctx, curIdx, headTree, OpAM, false) != nil

	normalizedMails := make([]AMMailItem, len(opts.Mails))
	mailsMap := make(map[int][]byte, len(opts.Mails))
	for i, item := range opts.Mails {
		norm := normalizeAMMailItem(item, opts.Keep, w.format, object.Identity{})
		normalizedMails[i] = norm
		mailsMap[i+1] = bytes.Clone(norm.RawMail)
	}

	threeWay := opts.PatchApply.ThreeWay.Policy != patch.ThreeWayNone
	amState := statefiles.AMState{
		Next:                1,
		Last:                len(normalizedMails),
		Applying:            true,
		DirtyIndex:          dirtyIndex,
		ThreeWay:            threeWay,
		Quiet:               opts.Quiet,
		Sign:                opts.Prepare.Signoff,
		UTF8:                opts.UTF8,
		HasUTF8:             true,
		MessageID:           opts.MessageID,
		RerereAutoUpdate:    opts.AutoUpdateRerere.IsTrue(),
		HasRerereAutoUpdate: opts.AutoUpdateRerere.IsSet(),
		Keep:                opts.Keep.WireName(),
		Scissors:            opts.Scissors.WireName(),
		QuotedCR:            opts.QuotedCR.WireName(),
		ApplyOpt:            formatAMApplyOptTokens(opts.PatchParse, opts.PatchApply),
		AbortSafety:         headID,
		Mails:               mailsMap,
	}

	stTree, closer, _, err := w.openWritableState(ctx)
	if err != nil {
		return AMResult{}, err
	}
	origHeadCopy := headID
	wErr := statefiles.WriteAMState(WithOwnUpdate(ctx, w), stTree, w.refs, amState, &origHeadCopy, statefiles.WriteOptions{
		Format:        w.format,
		LockWaitBound: opts.LockWaitBound,
	})
	_ = closer.Close()
	if wErr != nil {
		return AMResult{}, wErr
	}

	if dirtyIndex {
		return AMResult{}, &OperationPreconditionError{
			Operation:    OpAM,
			Precondition: "dirty-index",
			Reason:       "Dirty index: cannot apply patches",
		}
	}

	w.coord.frameMu.Lock()
	w.coord.sequenceStartIndex = curIdx.Clone()
	w.coord.sequenceImages = make(map[string]SavedPathState)
	w.coord.frameMu.Unlock()

	return w.executeAMLoopLocked(ctx, normalizedMails, 1, headID, opts)
}

func formatAMHistoryMessage(finalMsg []byte, actionOverride, explicitMsg string) string {
	if explicitMsg != "" {
		return merge.NormalizeHistoryMessage(explicitMsg)
	}
	act := "am"
	if strings.TrimSpace(actionOverride) != "" {
		act = strings.TrimSpace(actionOverride)
	}
	subj := formatOnelineSubject(finalMsg)
	if subj == "" {
		return merge.NormalizeHistoryMessage(act)
	}
	return merge.NormalizeHistoryMessage(fmt.Sprintf("%s: %s", act, subj))
}

func resolveAMIdentities(
	ctx context.Context,
	mailAuthor object.Identity,
	authorOverride *merge.Actor,
	committerOverride *merge.Actor,
	resolver merge.IdentityResolver,
	clock object.Clock,
	ignoreDate bool,
	committerMatchesAuthor bool,
) (object.Identity, object.Identity, error) {
	commIdent, err := resolveWorktreeActor(ctx, committerOverride, merge.IdentityCommitter, resolver, clock)
	if err != nil {
		return object.Identity{}, object.Identity{}, err
	}

	var authIdent object.Identity
	if authorOverride != nil {
		if strings.TrimSpace(authorOverride.Email) == "" {
			return object.Identity{}, object.Identity{}, &merge.NoIdentityError{
				Role:   merge.IdentityAuthor,
				Reason: "AuthorOverride requires a non-empty Email",
			}
		}
		authIdent.Email = authorOverride.Email
		authIdent.Name = authorOverride.Name
		if strings.TrimSpace(authIdent.Name) == "" {
			authIdent.Name = authIdent.Email
		}
		if authorOverride.When != nil {
			authIdent.When = *authorOverride.When
		} else if mailAuthor.When != (object.RecordedTime{}) {
			authIdent.When = mailAuthor.When
		} else {
			authIdent.When = commIdent.When
		}
	} else {
		if strings.TrimSpace(mailAuthor.Email) == "" {
			return object.Identity{}, object.Identity{}, &merge.NoIdentityError{
				Role:   merge.IdentityAuthor,
				Reason: "patch mail is missing author email",
			}
		}
		if strings.TrimSpace(mailAuthor.Name) == "" {
			mailAuthor.Name = mailAuthor.Email
		}
		authIdent = mailAuthor
		if authIdent.When == (object.RecordedTime{}) {
			authIdent.When = commIdent.When
		}
	}
	if ignoreDate {
		if clock == nil {
			return object.Identity{}, object.Identity{}, &merge.NoIdentityError{
				Role:   merge.IdentityAuthor,
				Reason: "IgnoreDate requires a non-nil Clock",
			}
		}
		now := clock.Now()
		_, zSec := now.Zone()
		authIdent.When = object.RecordedTime{
			Seconds:       now.Unix(),
			OffsetMinutes: int16(zSec / 60),
		}
	}
	if committerMatchesAuthor {
		commIdent.When = authIdent.When
	}
	return authIdent, commIdent, nil
}

func resolveWorktreeActor(
	ctx context.Context,
	explicit *merge.Actor,
	role merge.IdentityRole,
	resolver merge.IdentityResolver,
	clock object.Clock,
) (object.Identity, error) {
	var act merge.Actor
	if explicit != nil {
		act = *explicit
	} else {
		if resolver == nil {
			return object.Identity{}, &merge.NoIdentityError{
				Role:   role,
				Reason: "identity omitted and no IdentityResolver supplied",
			}
		}
		var err error
		act, err = resolver.ResolveIdentity(ctx, role)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, merge.ErrNoIdentity) {
				return object.Identity{}, err
			}
			return object.Identity{}, &merge.NoIdentityError{
				Role:   role,
				Reason: err.Error(),
				Cause:  err,
			}
		}
	}
	var when object.RecordedTime
	if act.When != nil {
		when = *act.When
	} else {
		if clock == nil {
			return object.Identity{}, &merge.InvalidCommitOptionsError{
				Option: "Clock",
				Reason: fmt.Sprintf("omitted %s timestamp requires a non-nil Clock", role),
			}
		}
		now := clock.Now()
		_, zSec := now.Zone()
		when = object.RecordedTime{
			Seconds:       now.Unix(),
			OffsetMinutes: int16(zSec / 60),
		}
	}
	return object.Identity{
		Name:  act.Name,
		Email: act.Email,
		When:  when,
	}, nil
}

func (w *Worktree) executeAMLoopLocked(
	ctx context.Context,
	items []AMMailItem,
	startPatch int,
	curTipID object.ID,
	opts AMStartOptions,
) (AMResult, error) {
	var out AMResult
	out.TipCommitID = curTipID
	lastPatch := len(items)

	effEmpty := opts.EmptyPolicy
	if effEmpty == AMEmptyStop && opts.AllowEmpty {
		effEmpty = AMEmptyKeep
	}

	for patchNum := startPatch; patchNum <= lastPatch; patchNum++ {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		item := items[patchNum-1]
		branch, detached, _, tipID, curHeadTree, err := w.resolveHeadState(ctx)
		if err != nil {
			return out, err
		}
		out.TipCommitID = tipID

		authIdent, commIdent, err := resolveAMIdentities(
			ctx,
			item.Author,
			opts.Prepare.Author,
			opts.Prepare.Committer,
			opts.Prepare.IdentityResolver,
			opts.Prepare.Clock,
			opts.IgnoreDate,
			opts.CommitterDateIsAuthorDate,
		)
		if err != nil {
			return out, err
		}

		msgBytes, _ := merge.CleanMessageBytes(item.Message, merge.CleanupWhitespace, "")
		if opts.Prepare.Signoff {
			msgBytes = merge.AppendSignoff(msgBytes, commIdent, "#")
		}

		authorScript := statefiles.AuthorScript{
			Name:  authIdent.Name,
			Email: authIdent.Email,
			Date:  statefiles.FormatSequencerAuthorDate(authIdent.When),
		}
		writeStopFiles := func(finalCommit []byte) error {
			stTree, closer, _, oErr := w.openWritableState(ctx)
			if oErr != nil {
				return oErr
			}
			defer func() { _ = closer.Close() }()
			if asBytes, asErr := statefiles.FormatAuthorScript(authorScript, true); asErr == nil {
				_ = stTree.WriteFileAtomic(ctx, "rebase-apply/author-script", asBytes)
			}
			_ = stTree.WriteFileAtomic(ctx, "rebase-apply/msg", item.Message)
			_ = stTree.WriteFileAtomic(ctx, "rebase-apply/final-commit", finalCommit)
			_ = stTree.WriteFileAtomic(ctx, "rebase-apply/patch", item.Patch)
			if item.Info != nil {
				_ = stTree.WriteFileAtomic(ctx, "rebase-apply/info", item.Info)
			}
			if item.OriginalCommit.IsSet() {
				_ = stTree.WriteFileAtomic(ctx, "rebase-apply/original-commit", []byte(strings.ToLower(item.OriginalCommit.String())+"\n"))
				_ = statefiles.SetRootRef(WithOwnUpdate(ctx, w), w.refs, "REBASE_HEAD", item.OriginalCommit, statefiles.WriteOptions{Format: w.format})
			}
			return nil
		}

		advanceOrClearAM := func() error {
			stTree, closer, _, oErr := w.openWritableState(ctx)
			if oErr != nil {
				return oErr
			}
			var sErr error
			if patchNum == lastPatch {
				sErr = statefiles.ClearAMState(ctx, stTree)
			} else {
				sErr = statefiles.AdvanceAMState(WithOwnUpdate(ctx, w), stTree, w.refs, out.TipCommitID, patchNum+1, statefiles.WriteOptions{Format: w.format})
			}
			_ = closer.Close()
			if sErr != nil {
				return sErr
			}
			return nil
		}

		toKeep := false
		if len(item.Patch) == 0 {
			switch effEmpty {
			case AMEmptyDrop:
				if err := advanceOrClearAM(); err != nil {
					return out, err
				}
				out.StepOutcomes = append(out.StepOutcomes, AMStepOutcome{
					Ordinal:     patchNum,
					Disposition: merge.DispositionEmptyDropped,
				})
				continue
			case AMEmptyKeep:
				toKeep = true
			default: // AMEmptyStop
				_ = writeStopFiles(msgBytes)
				out.Stopped = true
				out.StopReason = merge.StopEmpty
				out.StoppedPatch = patchNum
				out.PendingMessage = bytes.Clone(msgBytes)
				return out, nil
			}
		}

		if err := writeStopFiles(msgBytes); err != nil {
			return out, err
		}

		subj := item.Subject
		if subj == "" {
			subj = formatOnelineSubject(msgBytes)
		}
		targetRef := branch
		if detached {
			targetRef = reference.Name{}
		}
		hctx := merge.AMHookContext{
			Ordinal:      patchNum,
			StepPosition: patchNum - 1,
			Author:       authIdent,
			Subject:      subj,
			MessageID:    item.MessageID,
			ParentID:     out.TipCommitID,
			Ref:          targetRef,
		}
		var stepHooks []merge.HookReport

		// 1. applypatch-msg hook.
		if opts.AMHooks.ApplypatchMsg != nil {
			if opts.NoVerify || opts.AMHooks.SkipApplypatchMsg {
				stepHooks = append(stepHooks, merge.HookReport{Role: merge.HookApplypatchMsg, Skipped: true})
			} else {
				if ext, ok := opts.AMHooks.ApplypatchMsg.(merge.ExternalProgramHook); ok {
					if pErr := merge.CheckExternalProgramPermission(ctx, opts.Prepare.ProgramPermission, ext, merge.HookApplypatchMsg); pErr != nil {
						return out, pErr
					}
				}
				rep, hOut, hErr := opts.AMHooks.ApplypatchMsg.RunApplypatchMsg(ctx, hctx, bytes.Clone(msgBytes))
				if hErr != nil {
					if errors.Is(hErr, context.Canceled) || errors.Is(hErr, context.DeadlineExceeded) || errors.Is(hErr, merge.ErrProgramRefused) || errors.Is(hErr, merge.ErrStorageFailure) {
						return out, hErr
					}
					return out, &merge.HookRefusedError{
						Role:           merge.HookApplypatchMsg,
						MessageOrdinal: patchNum,
						Output:         bytes.Clone(hOut),
						Cause:          hErr,
					}
				}
				if rep != nil {
					msgBytes = bytes.Clone(rep)
					if err := writeStopFiles(msgBytes); err != nil {
						return out, err
					}
				}
				stepHooks = append(stepHooks, merge.HookReport{
					Role:   merge.HookApplypatchMsg,
					Ran:    true,
					Output: bytes.Clone(hOut),
				})
			}
		} else if opts.AMHooks.SkipApplypatchMsg {
			stepHooks = append(stepHooks, merge.HookReport{Role: merge.HookApplypatchMsg, Skipped: true})
		}

		threeWayUsed := false
		if !toKeep {
			parseOpts := opts.PatchParse
			if opts.PatchApply.StripComponents != patch.DefaultStripComponents && parseOpts.StripComponents == patch.DefaultStripComponents {
				parseOpts.StripComponents = opts.PatchApply.StripComponents
			}
			parsedSet, pErr := patch.Parse(ctx, item.Patch, parseOpts)
			if pErr != nil || len(parsedSet.Files) == 0 {
				if errors.Is(pErr, context.Canceled) || errors.Is(pErr, context.DeadlineExceeded) {
					return out, pErr
				}
				out.Stopped = true
				out.StopReason = merge.StopAM
				out.StoppedPatch = patchNum
				out.PendingMessage = bytes.Clone(msgBytes)
				return out, nil
			}

			directApply := opts.PatchApply
			directApply.TargetProfile = patch.TargetIndexAndFiles
			directApply.ThreeWay.Policy = patch.ThreeWayNone
			appRes, aErr := w.applyPatchInternal(ctx, ApplyPatchOptions{
				Patch:         parsedSet,
				Apply:         directApply,
				Filter:        opts.Filter,
				PathValidator: opts.PathValidator,
				LockWaitBound: opts.LockWaitBound,
			}, true)
			if aErr != nil {
				if errors.Is(aErr, context.Canceled) || errors.Is(aErr, context.DeadlineExceeded) ||
					errors.Is(aErr, ErrCheckoutConflict) || errors.Is(aErr, ErrUnsafePath) {
					return out, aErr
				}
				if opts.PatchApply.ThreeWay.Policy != patch.ThreeWayNone {
					tRes, tErr := merge.ApplyAMPatchToTree(
						ctx,
						w.objs,
						w.format,
						curHeadTree,
						parsedSet,
						opts.PatchApply,
						opts.Merge,
						formatOnelineSubject(msgBytes),
					)
					if tErr == nil {
						threeWayUsed = true
						if tRes.AlreadyApplied {
							if err := advanceOrClearAM(); err != nil {
								return out, err
							}
							out.StepOutcomes = append(out.StepOutcomes, AMStepOutcome{
								Ordinal:        patchNum,
								Disposition:    merge.DispositionEmptyDropped,
								AlreadyApplied: true,
								ThreeWayUsed:   true,
								HookReports:    stepHooks,
							})
							continue
						}
						if tRes.MergeResult != nil {
							curSnap, _, sErr := w.readCurrentIndexSnapshot(ctx)
							if sErr != nil {
								return out, sErr
							}
							instRes, iErr := w.installMergeTreeLocked(ctx, mergeInstallRequest{
								operation:        OpAM,
								stepMarker:       strconv.Itoa(patchNum),
								inSequence:       true,
								baseSnap:         curSnap,
								headTree:         curHeadTree,
								mergeResult:      *tRes.MergeResult,
								contentOpts:      opts.Merge.Content,
								baseLabel:        "constructed fake ancestor",
								oursLabel:        "HEAD",
								theirsLabel:      formatOnelineSubject(msgBytes),
								filter:           opts.Filter,
								ignore:           opts.Ignore,
								readOnly:         opts.ReadOnly,
								pathValidator:    opts.PathValidator,
								conflictRecorder: opts.ConflictRecorder,
								autoUpdateRerere: opts.AutoUpdateRerere.IsTrue(),
								lockWaitBound:    opts.LockWaitBound,
							})
							if iErr != nil {
								return out, iErr
							}
							out.WrittenPaths = append(out.WrittenPaths, instRes.writtenPaths...)
							out.RemovedPaths = append(out.RemovedPaths, instRes.removedPaths...)
							out.PersistedIDs = append(out.PersistedIDs, instRes.persistedIDs...)
							if !tRes.Clean {
								if tRes.BaseTree != nil {
									pmIdx := index.New(w.format)
									if lErr := pmIdx.LoadTree(ctx, tRes.BaseTree); lErr == nil {
										if pmBytes, eErr := dirc.Encode(pmIdx, dirc.EncodeOptions{}); eErr == nil {
											if stTree, closer, _, oErr := w.openWritableState(ctx); oErr == nil {
												_ = stTree.WriteFileAtomic(ctx, "rebase-apply/patch-merge-index", pmBytes)
												_ = closer.Close()
											}
										}
									}
								}
								out.Stopped = true
								out.StopReason = merge.StopConflict
								out.StoppedPatch = patchNum
								out.PendingMessage = bytes.Clone(msgBytes)
								out.Conflicts = slices.Clone(tRes.MergeResult.Conflicts)
								return out, nil
							}
						}
					} else if errors.Is(tErr, context.Canceled) || errors.Is(tErr, context.DeadlineExceeded) {
						return out, tErr
					} else {
						out.Stopped = true
						out.StopReason = merge.StopAM
						out.StoppedPatch = patchNum
						out.PendingMessage = bytes.Clone(msgBytes)
						return out, nil
					}
				} else {
					out.Stopped = true
					out.StopReason = merge.StopAM
					out.StoppedPatch = patchNum
					out.PendingMessage = bytes.Clone(msgBytes)
					return out, nil
				}
			} else {
				out.WrittenPaths = append(out.WrittenPaths, appRes.FileInstall.WrittenPaths...)
				out.RemovedPaths = append(out.RemovedPaths, appRes.FileInstall.RemovedPaths...)
				out.PersistedIDs = append(out.PersistedIDs, appRes.IndexInstall.PersistedIDs...)
			}
		}

		// Build candidate commit tree from index.
		_, nextIdx, err := w.readCurrentIndexSnapshot(ctx)
		if err != nil {
			return out, err
		}
		builtTree, err := nextIdx.BuildTree(ctx, w.objs)
		if err != nil {
			return out, err
		}
		hctx.Tree = builtTree.ID()

		// 2. pre-applypatch hook after clean installation and before commit creation.
		if opts.AMHooks.PreApplypatch != nil {
			if opts.NoVerify || opts.AMHooks.SkipPreApplypatch {
				stepHooks = append(stepHooks, merge.HookReport{Role: merge.HookPreApplypatch, Skipped: true})
			} else {
				if ext, ok := opts.AMHooks.PreApplypatch.(merge.ExternalProgramHook); ok {
					if pErr := merge.CheckExternalProgramPermission(ctx, opts.Prepare.ProgramPermission, ext, merge.HookPreApplypatch); pErr != nil {
						return out, pErr
					}
				}
				preOut, hErr := opts.AMHooks.PreApplypatch.RunPreApplypatch(ctx, hctx)
				if hErr != nil {
					if errors.Is(hErr, context.Canceled) || errors.Is(hErr, context.DeadlineExceeded) || errors.Is(hErr, merge.ErrProgramRefused) || errors.Is(hErr, merge.ErrStorageFailure) {
						return out, hErr
					}
					return out, &merge.HookRefusedError{
						Role:           merge.HookPreApplypatch,
						MessageOrdinal: patchNum,
						Output:         bytes.Clone(preOut),
						Cause:          hErr,
					}
				}
				stepHooks = append(stepHooks, merge.HookReport{
					Role:   merge.HookPreApplypatch,
					Ran:    true,
					Output: bytes.Clone(preOut),
				})
			}
		} else if opts.AMHooks.SkipPreApplypatch {
			stepHooks = append(stepHooks, merge.HookReport{Role: merge.HookPreApplypatch, Skipped: true})
		}

		// 3. Preflight post-applypatch external program permission BEFORE commit
		// publication.
		if opts.AMHooks.PostApplypatch != nil && !opts.AMHooks.SkipPostApplypatch {
			if ext, ok := opts.AMHooks.PostApplypatch.(merge.ExternalProgramHook); ok {
				if pErr := merge.CheckExternalProgramPermission(ctx, opts.Prepare.ProgramPermission, ext, merge.HookPostApplypatch); pErr != nil {
					return out, pErr
				}
			}
		}

		var parents []object.Commit
		if out.TipCommitID.IsSet() {
			co, oErr := w.objs.Object(ctx, out.TipCommitID)
			if oErr != nil {
				return out, oErr
			}
			parents = []object.Commit{object.BindReader(co.(object.Commit), w.objs).(object.Commit)}
		}
		prepReq := opts.Prepare
		prepReq.Format = w.format
		prepReq.Tree = builtTree
		prepReq.Parents = parents
		prepReq.Author = merge.ActorFromIdentity(authIdent)
		prepReq.Committer = merge.ActorFromIdentity(commIdent)
		prepReq.Message = msgBytes
		prepReq.Provenance = merge.ProvenanceMessage
		prepReq.CleanupMode = merge.CleanupVerbatim
		prepReq.Signoff = false
		prepReq.AllowEmpty = true
		prepReq.Context = merge.CommitContextOrdinary
		prepReq.Hooks = merge.CommitHooks{}
		prepared, err := merge.PrepareCommit(ctx, w.objs, prepReq)
		if err != nil {
			return out, err
		}
		if err := w.objs.Persist(ctx, prepared.Commit); err != nil {
			return out, err
		}
		out.PersistedIDs = append(out.PersistedIDs, builtTree.ID(), prepared.ID())

		histMsg := formatAMHistoryMessage(prepared.FinalMessage, opts.ReflogAction, opts.ExplicitHistoryMessage)
		hctx.HistoryMessage = histMsg
		if err := w.advanceHeadOrBranchLocked(ctx, branch, detached, out.TipCommitID, prepared.ID(), prepared.Committer, histMsg); err != nil {
			return out, err
		}
		out.TipCommitID = prepared.ID()
		out.CompletedCommits = append(out.CompletedCommits, prepared.ID())

		if err := advanceOrClearAM(); err != nil {
			return out, err
		}

		// 4. post-applypatch hook after commit publication.
		if opts.AMHooks.PostApplypatch != nil {
			if opts.AMHooks.SkipPostApplypatch {
				rep := merge.HookReport{Role: merge.HookPostApplypatch, Skipped: true}
				stepHooks = append(stepHooks, rep)
				out.PostHookReports = append(out.PostHookReports, rep)
			} else {
				postOut, postErr := opts.AMHooks.PostApplypatch.RunPostApplypatch(ctx, hctx, prepared.ID())
				rep := merge.HookReport{
					Role:   merge.HookPostApplypatch,
					Ran:    true,
					Output: bytes.Clone(postOut),
					Err:    postErr,
				}
				stepHooks = append(stepHooks, rep)
				out.PostHookReports = append(out.PostHookReports, rep)
			}
		} else if opts.AMHooks.SkipPostApplypatch {
			rep := merge.HookReport{Role: merge.HookPostApplypatch, Skipped: true}
			stepHooks = append(stepHooks, rep)
			out.PostHookReports = append(out.PostHookReports, rep)
		}

		out.StepOutcomes = append(out.StepOutcomes, AMStepOutcome{
			Ordinal:        patchNum,
			Disposition:    merge.DispositionRewritten,
			ThreeWayUsed:   threeWayUsed,
			CommitID:       prepared.ID(),
			TreeID:         builtTree.ID(),
			HistoryMessage: histMsg,
			HookReports:    stepHooks,
		})
	}

	w.coord.frameMu.Lock()
	w.coord.sequenceImages = nil
	w.coord.sequenceStartIndex = nil
	w.coord.frameMu.Unlock()
	out.Clean = true
	return out, nil
}

func normalizeAMMailItem(item AMMailItem, keep AMKeepMode, format object.Format, fallbackAuthor object.Identity) AMMailItem {
	out := item
	if len(out.RawMail) > 0 && (len(out.Patch) == 0 || len(out.Message) == 0 || (out.Author.Name == "" && out.Author.Email == "")) {
		decoded := decodeAMMailItem(out.RawMail, keep, format, fallbackAuthor)
		if len(out.Patch) == 0 {
			out.Patch = decoded.Patch
		}
		if len(out.Message) == 0 {
			out.Message = decoded.Message
		}
		if out.Author.Name == "" && out.Author.Email == "" {
			out.Author = decoded.Author
		}
		if !out.OriginalCommit.IsSet() {
			out.OriginalCommit = decoded.OriginalCommit
		}
	}
	if out.Author.Name == "" && out.Author.Email == "" {
		out.Author = fallbackAuthor
	}
	if len(out.RawMail) == 0 {
		out.RawMail = encodeAMMailBytes(out)
	}
	return out
}

func encodeAMMailBytes(item AMMailItem) []byte {
	var buf bytes.Buffer
	if item.OriginalCommit.IsSet() {
		fmt.Fprintf(&buf, "From %s Mon Sep 17 00:00:00 2001\n", strings.ToLower(item.OriginalCommit.String()))
	}
	if item.Author.Email != "" {
		addr := (&mail.Address{Name: item.Author.Name, Address: item.Author.Email}).String()
		fmt.Fprintf(&buf, "From: %s\n", addr)
	} else if item.Author.Name != "" {
		fmt.Fprintf(&buf, "From: %s\n", item.Author.Name)
	}
	loc := time.FixedZone("", int(item.Author.When.OffsetMinutes)*60)
	dt := time.Unix(item.Author.When.Seconds, 0).In(loc)
	fmt.Fprintf(&buf, "Date: %s\n", dt.Format(time.RFC1123Z))

	msgStr := strings.TrimSuffix(string(item.Message), "\n")
	subj := msgStr
	body := ""
	if nl := strings.IndexByte(msgStr, '\n'); nl >= 0 {
		subj = msgStr[:nl]
		body = strings.TrimPrefix(msgStr[nl+1:], "\n")
	}
	fmt.Fprintf(&buf, "Subject: %s\n\n", subj)
	if body != "" {
		buf.WriteString(body)
		if !strings.HasSuffix(body, "\n") {
			buf.WriteByte('\n')
		}
	}
	buf.WriteString("---\n")
	buf.Write(item.Patch)
	return buf.Bytes()
}

func decodeAMMailItem(raw []byte, keep AMKeepMode, format object.Format, fallbackAuthor object.Identity) AMMailItem {
	out := AMMailItem{
		RawMail: bytes.Clone(raw),
		Author:  fallbackAuthor,
	}
	rest := raw
	if bytes.HasPrefix(rest, []byte("From ")) {
		if nl := bytes.IndexByte(rest, '\n'); nl >= 0 {
			fields := strings.Fields(string(rest[:nl]))
			if len(fields) >= 2 {
				if oid, err := object.ParseID(format, fields[1]); err == nil {
					out.OriginalCommit = oid
				}
			}
			rest = rest[nl+1:]
		}
	}
	if bytes.HasPrefix(rest, []byte("diff --git ")) ||
		bytes.HasPrefix(rest, []byte("--- ")) ||
		bytes.HasPrefix(rest, []byte("Index: ")) {
		out.Patch = bytes.Clone(rest)
		return out
	}
	parsedMsg, err := mail.ReadMessage(bytes.NewReader(rest))
	if err != nil {
		out.Patch = bytes.Clone(rest)
		return out
	}
	if fromHdr := strings.TrimSpace(parsedMsg.Header.Get("From")); fromHdr != "" {
		if addr, aErr := mail.ParseAddress(fromHdr); aErr == nil {
			out.Author.Name = addr.Name
			out.Author.Email = addr.Address
		} else if lt := strings.IndexByte(fromHdr, '<'); lt >= 0 {
			if gt := strings.IndexByte(fromHdr[lt:], '>'); gt >= 0 {
				out.Author.Name = strings.Trim(strings.TrimSpace(fromHdr[:lt]), `"`)
				out.Author.Email = strings.TrimSpace(fromHdr[lt+1 : lt+gt])
			}
		} else {
			out.Author.Name = fromHdr
		}
	}
	if dateHdr := strings.TrimSpace(parsedMsg.Header.Get("Date")); dateHdr != "" {
		if dt, dErr := mail.ParseDate(dateHdr); dErr == nil {
			_, offSec := dt.Zone()
			out.Author.When = object.RecordedTime{
				Seconds:       dt.Unix(),
				OffsetMinutes: int16(offSec / 60),
			}
		}
	}
	subj := strings.TrimSpace(parsedMsg.Header.Get("Subject"))
	switch keep {
	case AMKeepSubject:
		// Keep raw subject unchanged.
	case AMKeepNonPatchBrackets:
		subj = stripMailSubjectPatchBracketsOnly(subj)
	default:
		subj = stripMailSubjectPrefix(subj)
	}
	bodyAndPatch, _ := io.ReadAll(parsedMsg.Body)
	bodyBytes, patchBytes := splitAMBodyAndPatch(bodyAndPatch)
	bodyStr := strings.TrimRight(string(bodyBytes), "\r\n")
	switch {
	case subj != "" && bodyStr != "":
		out.Message = []byte(subj + "\n\n" + bodyStr + "\n")
	case subj != "":
		out.Message = []byte(subj + "\n")
	case bodyStr != "":
		out.Message = []byte(bodyStr + "\n")
	}
	out.Patch = bytes.Clone(patchBytes)
	return out
}

func stripMailSubjectPrefix(subj string) string {
	s := strings.TrimSpace(subj)
	for {
		lower := strings.ToLower(s)
		if strings.HasPrefix(lower, "re:") || strings.HasPrefix(lower, "fw:") {
			s = strings.TrimSpace(s[3:])
			continue
		}
		if strings.HasPrefix(lower, "fwd:") {
			s = strings.TrimSpace(s[4:])
			continue
		}
		if strings.HasPrefix(s, "[") {
			if closeIdx := strings.IndexByte(s, ']'); closeIdx >= 0 {
				s = strings.TrimSpace(s[closeIdx+1:])
				continue
			}
		}
		break
	}
	return strings.Join(strings.Fields(s), " ")
}

func stripMailSubjectPatchBracketsOnly(subj string) string {
	s := strings.TrimSpace(subj)
	var kept []string
	for {
		lower := strings.ToLower(s)
		if strings.HasPrefix(lower, "re:") || strings.HasPrefix(lower, "fw:") {
			s = strings.TrimSpace(s[3:])
			continue
		}
		if strings.HasPrefix(lower, "fwd:") {
			s = strings.TrimSpace(s[4:])
			continue
		}
		if strings.HasPrefix(s, ":") {
			s = strings.TrimSpace(s[1:])
			continue
		}
		if strings.HasPrefix(s, "[") {
			if closeIdx := strings.IndexByte(s, ']'); closeIdx >= 0 {
				inside := s[1:closeIdx]
				rest := strings.TrimSpace(s[closeIdx+1:])
				if strings.Contains(inside, "PATCH") {
					s = rest
					continue
				}
				kept = append(kept, "["+inside+"]")
				s = rest
				continue
			}
		}
		break
	}
	s = strings.Join(strings.Fields(s), " ")
	if len(kept) > 0 {
		if s == "" {
			return strings.Join(kept, " ")
		}
		return strings.Join(kept, " ") + " " + s
	}
	return s
}

func splitAMBodyAndPatch(data []byte) (body []byte, diffPart []byte) {
	if bytes.HasPrefix(data, []byte("---\n")) {
		return nil, data[4:]
	}
	if bytes.HasPrefix(data, []byte("---\r\n")) {
		return nil, data[5:]
	}
	if bytes.HasPrefix(data, []byte("diff --git ")) {
		return nil, data
	}
	if idx := bytes.Index(data, []byte("\n---\n")); idx >= 0 {
		return data[:idx], data[idx+5:]
	}
	if idx := bytes.Index(data, []byte("\n---\r\n")); idx >= 0 {
		return data[:idx], data[idx+6:]
	}
	if idx := bytes.Index(data, []byte("\ndiff --git ")); idx >= 0 {
		return data[:idx], data[idx+1:]
	}
	return data, nil
}

func parseAuthorScriptActor(as *statefiles.AuthorScript) *merge.Actor {
	if as == nil {
		return nil
	}
	act := &merge.Actor{
		Name:  as.Name,
		Email: as.Email,
	}
	if rt, ok := parseAuthorScriptDate(as.Date); ok {
		act.When = &rt
	}
	return act
}

func parseAuthorScriptDate(s string) (object.RecordedTime, bool) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return object.RecordedTime{}, false
	}
	raw := strings.TrimPrefix(trimmed, "@")
	fields := strings.Fields(raw)
	if len(fields) == 2 {
		if sec, err := strconv.ParseInt(fields[0], 10, 64); err == nil {
			tz := fields[1]
			if len(tz) == 5 && (tz[0] == '+' || tz[0] == '-') {
				hh, hErr := strconv.Atoi(tz[1:3])
				mm, mErr := strconv.Atoi(tz[3:5])
				if hErr == nil && mErr == nil {
					off := hh*60 + mm
					if tz[0] == '-' {
						off = -off
					}
					return object.RecordedTime{Seconds: sec, OffsetMinutes: int16(off)}, true
				}
			}
		}
	}
	if dt, err := mail.ParseDate(trimmed); err == nil {
		_, offSec := dt.Zone()
		return object.RecordedTime{Seconds: dt.Unix(), OffsetMinutes: int16(offSec / 60)}, true
	}
	return object.RecordedTime{}, false
}

// BisectVerdict classifies a bisection mark step (`bad`, `good`, or `skip`).
type BisectVerdict uint8

const (
	// BisectMarkBad marks a commit with the session's bad/new term.
	BisectMarkBad BisectVerdict = 1
	// BisectMarkGood marks a commit with the session's good/old term.
	BisectMarkGood BisectVerdict = 2
	// BisectMarkSkip marks a commit as skipped.
	BisectMarkSkip BisectVerdict = 3
)

// Valid reports whether v is a defined [BisectVerdict].
func (v BisectVerdict) Valid() bool {
	return v >= BisectMarkBad && v <= BisectMarkSkip
}

// BisectResetMode selects automatic reset behavior when bisection converges on
// a first bad commit (`BISECT_RESET_WHEN_FOUND`).
type BisectResetMode uint8

const (
	// BisectResetNone leaves the bisection session active on the found commit.
	BisectResetNone BisectResetMode = 0
	// BisectResetOriginal resets back to the recorded starting branch or commit (`original`).
	BisectResetOriginal BisectResetMode = 1
	// BisectResetFound resets to the found first-bad commit (`found`).
	BisectResetFound BisectResetMode = 2
)

// Valid reports whether m is a defined [BisectResetMode].
func (m BisectResetMode) Valid() bool { return m <= BisectResetFound }

// WireName returns `"original"`, `"found"`, or `""` for [BisectResetNone].
func (m BisectResetMode) WireName() string {
	switch m {
	case BisectResetOriginal:
		return "original"
	case BisectResetFound:
		return "found"
	default:
		return ""
	}
}

// String returns a human-readable representation of m.
func (m BisectResetMode) String() string {
	if !m.Valid() {
		return fmt.Sprintf("BisectResetMode(%d)", uint8(m))
	}
	if m == BisectResetNone {
		return "none"
	}
	return m.WireName()
}

// ParseBisectResetMode parses `"original"`, `"found"`, or `""` into [BisectResetMode].
func ParseBisectResetMode(raw string) (BisectResetMode, bool) {
	switch raw {
	case "":
		return BisectResetNone, true
	case "original":
		return BisectResetOriginal, true
	case "found":
		return BisectResetFound, true
	default:
		return 0, false
	}
}

// BisectStartOptions configures [Worktree.BisectStart] using plain scalar
// fields whose zero values mean literal off/unset.
type BisectStartOptions struct {
	Bad            object.ID
	Good           []object.ID
	Terms          bisect.Terms
	NoCheckout     bool
	FirstParent    bool
	ResetWhenFound BisectResetMode
	StartLogArgs   []string
	PathNames      []string
	PathSelector   diff.Selector
	AllowEmptyGood bool
	Actor          opt.Val[object.Identity]
	Filter         Filter
	ReadOnly       ReadOnlyRule
	PathValidator  index.EntryValidator
	LockWaitBound  time.Duration
}

// DefaultBisectStartOptions returns zero-value [BisectStartOptions].
func DefaultBisectStartOptions() BisectStartOptions {
	return BisectStartOptions{}
}

// BisectMarkOptions configures [Worktree.BisectMark].
type BisectMarkOptions struct {
	Commits        []object.ID
	Operands       []string
	Verdict        BisectVerdict
	Terms          bisect.Terms
	EstablishTerms bool
	RecordOnly     bool
	NoCheckout     bool
	PathSelector   diff.Selector
	AllowEmptyGood bool
	Actor          opt.Val[object.Identity]
	Filter         Filter
	ReadOnly       ReadOnlyRule
	PathValidator  index.EntryValidator
	LockWaitBound  time.Duration
}

// DefaultBisectMarkOptions returns zero-value [BisectMarkOptions].
func DefaultBisectMarkOptions() BisectMarkOptions {
	return BisectMarkOptions{}
}

// BisectNextOptions configures [Worktree.BisectNext].
type BisectNextOptions struct {
	NoCheckout       bool
	ResetWhenFound   BisectResetMode
	AppendWaitingLog bool
	PathSelector     diff.Selector
	AllowEmptyGood   bool
	Actor            opt.Val[object.Identity]
	Filter           Filter
	ReadOnly         ReadOnlyRule
	PathValidator    index.EntryValidator
	LockWaitBound    time.Duration
}

// DefaultBisectNextOptions returns zero-value [BisectNextOptions].
func DefaultBisectNextOptions() BisectNextOptions {
	return BisectNextOptions{}
}

// BisectResetOptions configures [Worktree.BisectReset] and
// [Worktree.BisectResetDetailed].
type BisectResetOptions struct {
	TargetCommit  object.ID
	TargetBranch  reference.Name
	Actor         opt.Val[object.Identity]
	Filter        Filter
	ReadOnly      ReadOnlyRule
	PathValidator index.EntryValidator
	LockWaitBound time.Duration
}

// DefaultBisectResetOptions returns zero-value [BisectResetOptions].
func DefaultBisectResetOptions() BisectResetOptions {
	return BisectResetOptions{}
}

func (w *Worktree) checkBisectReadyLocked(action string) error {
	if _, ok := w.state.(statefiles.WritableStateTreeOpener); !ok || w.state == nil {
		return &object.CapabilityUnavailableError{
			Capability: "worktree.StateStore",
			Subject:    "worktree",
		}
	}
	w.coord.frameMu.RLock()
	tr := w.coord.activeTransition.Clone()
	w.coord.frameMu.RUnlock()
	if tr != nil && tr.Phase != PhaseReady {
		return &OperationNotReadyError{
			Operation: tr.Operation,
			Phase:     tr.Phase,
			Reason:    "pending transition requires recovery before " + action,
		}
	}
	return nil
}

func (w *Worktree) bisectReflogContext(ctx context.Context, actor opt.Val[object.Identity], msg string) context.Context {
	updCtx := WithOwnUpdate(ctx, w)
	if idVal, ok := actor.Get(); ok {
		return reflog.WithLogMetadata(updCtx, idVal, msg)
	}
	if committer, _, ok := reflog.LogMetadataFromContext(ctx); ok {
		return reflog.WithLogMetadata(updCtx, committer, msg)
	}
	return updCtx
}

// BisectResetResult reports the restored branch/commit and checkout changes
// from [Worktree.BisectResetDetailed].
type BisectResetResult struct {
	RestoredBranch reference.Name
	RestoredCommit object.ID
	NoCheckout     bool
	WrittenPaths   []string
	RemovedPaths   []string
}

// BisectStepResult reports the outcome of [Worktree.BisectStart],
// [Worktree.BisectMark], or [Worktree.BisectNext].
type BisectStepResult struct {
	Choice       bisect.Choice
	CheckedOutID object.ID
	WrittenPaths []string
	RemovedPaths []string
}

// BisectStart starts (or restarts) a bisection session on w, recording
// `BISECT_START` and `BISECT_NAMES` before `BISECT_LOG` and optionally marking
// initial Bad/Good endpoints.
func (w *Worktree) BisectStart(ctx context.Context, opts BisectStartOptions) (BisectStepResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.BisectStart is misuse")
	}
	terms := opts.Terms.Effective()
	if terms.Bad == "" || terms.Good == "" || terms.Bad == terms.Good {
		return BisectStepResult{}, &InvalidOptionsError{Option: "Terms", Reason: "distinct non-empty Bad and Good terms are required"}
	}
	if !opts.ResetWhenFound.Valid() {
		return BisectStepResult{}, &InvalidOptionsError{Option: "ResetWhenFound", Value: opts.ResetWhenFound.String(), Reason: "ResetWhenFound must be BisectResetNone, BisectResetOriginal, or BisectResetFound"}
	}
	if opts.ResetWhenFound != BisectResetNone && opts.NoCheckout {
		return BisectStepResult{}, &InvalidOptionsError{Option: "ResetWhenFound", Reason: "ResetWhenFound cannot be combined with NoCheckout"}
	}
	if err := ctx.Err(); err != nil {
		return BisectStepResult{}, err
	}

	// Resolve and peel initial endpoints before any state mutation.
	type resolvedInitEndpoint struct {
		id      object.ID
		term    string
		subject string
	}
	var initEndpoints []resolvedInitEndpoint
	resolveInitCommit := func(rawID object.ID, term string) error {
		co, oErr := w.objs.Object(ctx, rawID)
		if oErr != nil {
			return oErr
		}
		peeled, pErr := revision.PeelToKind(ctx, object.BindReader(co, w.objs), object.KindCommit)
		if pErr != nil {
			return pErr
		}
		c := object.BindReader(peeled, w.objs).(object.Commit)
		subj, sErr := bisect.ReadCommitSubject(ctx, c)
		if sErr != nil {
			return sErr
		}
		initEndpoints = append(initEndpoints, resolvedInitEndpoint{
			id:      c.ID(),
			term:    term,
			subject: subj,
		})
		return nil
	}
	if opts.Bad.IsSet() {
		if err := resolveInitCommit(opts.Bad, terms.Bad); err != nil {
			return BisectStepResult{}, err
		}
	}
	for _, gid := range opts.Good {
		if err := resolveInitCommit(gid, terms.Good); err != nil {
			return BisectStepResult{}, err
		}
	}

	unlockOp, err := w.acquireOpLock(ctx, opts.LockWaitBound)
	if err != nil {
		return BisectStepResult{}, err
	}
	defer unlockOp()

	if err := w.checkBisectReadyLocked("starting bisect"); err != nil {
		return BisectStepResult{}, err
	}
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return BisectStepResult{}, err
	}

	// If bisect is already active, reset it first so BISECT_START preserves the original start point or restarts cleanly.
	natSt, _, err := w.readNativeState(ctx)
	if err != nil {
		return BisectStepResult{}, err
	}
	if natSt.Bisect != nil {
		if _, err := w.bisectResetLocked(ctx, BisectResetOptions{
			Actor:         opts.Actor,
			Filter:        opts.Filter,
			ReadOnly:      opts.ReadOnly,
			PathValidator: opts.PathValidator,
			LockWaitBound: opts.LockWaitBound,
		}); err != nil {
			return BisectStepResult{}, err
		}
	}

	branch, detached, unborn, headID, _, err := w.resolveHeadState(ctx)
	if err != nil {
		return BisectStepResult{}, err
	}
	if unborn || !headID.IsSet() {
		return BisectStepResult{}, &OperationPreconditionError{
			Operation:    OpBisect,
			Precondition: "born-head",
			Reason:       "cannot start bisect on unborn HEAD",
		}
	}

	if natSt.Bisect == nil {
		cleanTree, cleanCloser, _, cErr := w.openWritableState(ctx)
		if cErr != nil {
			return BisectStepResult{}, cErr
		}
		cStateErr := statefiles.ClearBisectState(WithOwnUpdate(ctx, w), cleanTree, w.refs)
		_ = cleanCloser.Close()
		if cStateErr != nil {
			return BisectStepResult{}, cStateErr
		}
	}

	startStr := strings.ToLower(headID.String())
	if !detached && !branch.IsZero() && strings.HasPrefix(branch.String(), "refs/heads/") {
		startStr = strings.TrimPrefix(branch.String(), "refs/heads/")
	}

	var logRecords []bisect.LogRecord
	for _, ep := range initEndpoints {
		logRecords = append(logRecords, bisect.LogRecord{
			Kind:     bisect.LogKindInitialCommit,
			Term:     ep.term,
			CommitID: ep.id,
			Subject:  ep.subject,
		})
	}
	var startArgs []string
	if opts.StartLogArgs != nil {
		startArgs = slices.Clone(opts.StartLogArgs)
	} else {
		if opts.FirstParent {
			startArgs = append(startArgs, "--first-parent")
		}
		if opts.NoCheckout {
			startArgs = append(startArgs, "--no-checkout")
		}
		if opts.ResetWhenFound != BisectResetNone {
			startArgs = append(startArgs, "--reset-when-found="+opts.ResetWhenFound.WireName())
		}
		if opts.Terms.Bad != "" || opts.Terms.Good != "" {
			startArgs = append(startArgs, "--term-bad="+terms.Bad, "--term-good="+terms.Good)
		}
		if opts.Bad.IsSet() {
			startArgs = append(startArgs, strings.ToLower(opts.Bad.String()))
		}
		for _, gid := range opts.Good {
			startArgs = append(startArgs, strings.ToLower(gid.String()))
		}
		if len(opts.PathNames) > 0 {
			startArgs = append(startArgs, "--")
			startArgs = append(startArgs, opts.PathNames...)
		}
	}
	logRecords = append(logRecords, bisect.LogRecord{
		Kind: bisect.LogKindStart,
		Args: startArgs,
	})

	var bisectHead object.ID
	if opts.NoCheckout {
		bisectHead = headID
	}

	bs := statefiles.BisectState{
		Start:          startStr,
		StartBranch:    branch,
		StartCommit:    headID,
		Names:          slices.Clone(opts.PathNames),
		HasNames:       true,
		BadTerm:        terms.Bad,
		GoodTerm:       terms.Good,
		HasTerms:       len(initEndpoints) > 0 || opts.Terms.Bad != "" || opts.Terms.Good != "",
		FirstParent:    opts.FirstParent,
		ResetWhenFound: opts.ResetWhenFound.WireName(),
		BisectHead:     bisectHead,
		Log:            bisect.FormatLog(logRecords),
	}

	stTree, closer, _, err := w.openWritableState(ctx)
	if err != nil {
		return BisectStepResult{}, err
	}
	if len(initEndpoints) > 0 {
		if bErr := w.writeBisectRefBatchLocked(ctx, stTree, func() []bisectRefItem {
			items := make([]bisectRefItem, 0, len(initEndpoints))
			for i, ep := range initEndpoints {
				if i == 0 && opts.Bad.IsSet() {
					items = append(items, bisectRefItem{name: "refs/bisect/" + terms.Bad, id: ep.id})
				} else {
					items = append(items, bisectRefItem{name: "refs/bisect/" + terms.Good + "-" + strings.ToLower(ep.id.String()), id: ep.id})
				}
			}
			return items
		}(), opts.LockWaitBound); bErr != nil {
			_ = closer.Close()
			return BisectStepResult{}, bErr
		}
	}
	wErr := statefiles.WriteBisectState(WithOwnUpdate(ctx, w), stTree, w.refs, bs, statefiles.WriteOptions{
		Format:        w.format,
		LockWaitBound: opts.LockWaitBound,
	})
	_ = closer.Close()
	if wErr != nil {
		return BisectStepResult{}, wErr
	}

	return w.bisectAdvanceLocked(ctx, BisectNextOptions{
		NoCheckout:       opts.NoCheckout,
		AppendWaitingLog: true,
		PathSelector:     opts.PathSelector,
		AllowEmptyGood:   opts.AllowEmptyGood,
		Actor:            opts.Actor,
		Filter:           opts.Filter,
		ReadOnly:         opts.ReadOnly,
		PathValidator:    opts.PathValidator,
		LockWaitBound:    opts.LockWaitBound,
	})
}

type bisectRefItem struct {
	name string
	id   object.ID
}

func (w *Worktree) writeBisectRefBatchLocked(ctx context.Context, stTree statefiles.WritableStateTree, items []bisectRefItem, waitBound time.Duration) error {
	if len(items) == 0 {
		return nil
	}
	ownCtx := WithOwnUpdate(ctx, w)
	if raw := reference.RawView(w.refs); raw != nil {
		if upd, ok := reference.UnwrapAs[reference.Updater](raw); ok {
			// Deduplicate last-wins within a single batch so repeated classifications
			// of the same commit never collide on reference.Batch duplicate-name checks.
			dedup := make([]reference.Update, 0, len(items))
			idxByName := make(map[reference.Name]int, len(items))
			for _, it := range items {
				rn := reference.RawName(it.name)
				u := reference.Update{
					Name:    rn,
					Old:     reference.ExpectAny(),
					New:     reference.SetDirect(it.id),
					NoDeref: true,
				}
				if pos, exists := idxByName[rn]; exists {
					dedup[pos] = u
				} else {
					idxByName[rn] = len(dedup)
					dedup = append(dedup, u)
				}
			}
			b := reference.Batch{
				SkipObjectCheck: true,
				Updates:         dedup,
			}
			if waitBound > 0 {
				b.LockTimeout = opt.Of(waitBound)
			}
			_, err := upd.Update(ownCtx, b)
			return err
		}
	}
	for _, it := range items {
		if err := statefiles.SetRootRef(ownCtx, w.refs, it.name, it.id, statefiles.WriteOptions{Format: w.format, LockWaitBound: waitBound}); err != nil {
			return err
		}
	}
	return nil
}

// BisectMark records one or more bad/good/skip classifications and advances the
// active bisection session.
func (w *Worktree) BisectMark(ctx context.Context, opts BisectMarkOptions) (BisectStepResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.BisectMark is misuse")
	}
	if !opts.Verdict.Valid() {
		return BisectStepResult{}, &InvalidOptionsError{Option: "Verdict", Reason: "unknown BisectVerdict"}
	}
	if err := ctx.Err(); err != nil {
		return BisectStepResult{}, err
	}

	unlockOp, err := w.acquireOpLock(ctx, opts.LockWaitBound)
	if err != nil {
		return BisectStepResult{}, err
	}
	defer unlockOp()

	if err := w.checkBisectReadyLocked("marking bisect commit"); err != nil {
		return BisectStepResult{}, err
	}
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return BisectStepResult{}, err
	}

	commits := slices.Clone(opts.Commits)
	if len(commits) == 0 {
		natSt, _, rErr := w.readNativeState(ctx)
		if rErr != nil {
			return BisectStepResult{}, rErr
		}
		if natSt.Bisect != nil && natSt.Bisect.BisectHead.IsSet() {
			commits = []object.ID{natSt.Bisect.BisectHead}
		} else {
			_, _, _, headID, _, hErr := w.resolveHeadState(ctx)
			if hErr != nil {
				return BisectStepResult{}, hErr
			}
			commits = []object.ID{headID}
		}
	}
	if opts.Verdict == BisectMarkBad && len(commits) > 1 {
		return BisectStepResult{}, &InvalidOptionsError{Option: "Commits", Reason: "at most one bad commit may be classified per transition"}
	}

	noCheckout, err := w.bisectRecordVerdictLocked(ctx, commits, opts.Operands, opts.Verdict, opts.Terms, opts.EstablishTerms, opts.LockWaitBound)
	if err != nil {
		return BisectStepResult{}, err
	}
	if opts.RecordOnly {
		return BisectStepResult{}, nil
	}
	return w.bisectAdvanceLocked(ctx, BisectNextOptions{
		NoCheckout:       opts.NoCheckout || noCheckout,
		AppendWaitingLog: true,
		PathSelector:     opts.PathSelector,
		AllowEmptyGood:   opts.AllowEmptyGood,
		Actor:            opts.Actor,
		Filter:           opts.Filter,
		ReadOnly:         opts.ReadOnly,
		PathValidator:    opts.PathValidator,
		LockWaitBound:    opts.LockWaitBound,
	})
}

// BisectNext computes the next bisection choice and checks out the candidate
// commit (or updates `BISECT_HEAD` in no-checkout mode).
func (w *Worktree) BisectNext(ctx context.Context, opts BisectNextOptions) (BisectStepResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.BisectNext is misuse")
	}
	if !opts.ResetWhenFound.Valid() {
		return BisectStepResult{}, &InvalidOptionsError{
			Option: "ResetWhenFound",
			Value:  opts.ResetWhenFound.String(),
			Reason: "ResetWhenFound must be BisectResetNone, BisectResetOriginal, or BisectResetFound",
		}
	}
	if err := ctx.Err(); err != nil {
		return BisectStepResult{}, err
	}
	unlockOp, err := w.acquireOpLock(ctx, opts.LockWaitBound)
	if err != nil {
		return BisectStepResult{}, err
	}
	defer unlockOp()
	if err := w.checkBisectReadyLocked("advancing bisect"); err != nil {
		return BisectStepResult{}, err
	}
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return BisectStepResult{}, err
	}
	return w.bisectAdvanceLocked(ctx, opts)
}

func (w *Worktree) bisectRecordVerdictLocked(
	ctx context.Context,
	commits []object.ID,
	operands []string,
	verdict BisectVerdict,
	overrideTerms bisect.Terms,
	establishTerms bool,
	waitBound time.Duration,
) (bool, error) {
	natSt, _, err := w.readNativeState(ctx)
	if err != nil {
		return false, err
	}
	if natSt.Bisect == nil {
		return false, &OperationPreconditionError{
			Operation:    OpBisect,
			Precondition: "active-bisect",
			Reason:       "no bisection is in progress",
		}
	}
	bs := natSt.Bisect
	badTerm := bs.BadTerm
	goodTerm := bs.GoodTerm
	if establishTerms && !bs.HasTerms {
		eff := overrideTerms.Effective()
		badTerm = eff.Bad
		goodTerm = eff.Good
	}
	if badTerm == "" {
		badTerm = "bad"
	}
	if goodTerm == "" {
		goodTerm = "good"
	}

	type resolvedMark struct {
		cid     object.ID
		operand string
		subject string
		refName string
		term    string
	}
	marks := make([]resolvedMark, 0, len(commits))
	refItems := make([]bisectRefItem, 0, len(commits))
	for i, rawID := range commits {
		co, oErr := w.objs.Object(ctx, rawID)
		if oErr != nil {
			return false, oErr
		}
		peeled, pErr := revision.PeelToKind(ctx, object.BindReader(co, w.objs), object.KindCommit)
		if pErr != nil {
			return false, pErr
		}
		c := object.BindReader(peeled, w.objs).(object.Commit)
		cid := c.ID()
		subj, sErr := bisect.ReadCommitSubject(ctx, c)
		if sErr != nil {
			return false, sErr
		}
		var refName string
		var termWord string
		switch verdict {
		case BisectMarkBad:
			refName = "refs/bisect/" + badTerm
			termWord = badTerm
		case BisectMarkGood:
			refName = "refs/bisect/" + goodTerm + "-" + strings.ToLower(cid.String())
			termWord = goodTerm
		case BisectMarkSkip:
			refName = "refs/bisect/skip-" + strings.ToLower(cid.String())
			termWord = "skip"
		}
		op := strings.ToLower(cid.String())
		if i < len(operands) && operands[i] != "" {
			op = operands[i]
		}
		marks = append(marks, resolvedMark{
			cid:     cid,
			operand: op,
			subject: subj,
			refName: refName,
			term:    termWord,
		})
		refItems = append(refItems, bisectRefItem{name: refName, id: cid})
	}

	stTree, closer, _, err := w.openWritableState(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = closer.Close() }()

	if !bs.HasTerms {
		if err := stTree.WriteFileAtomic(ctx, "BISECT_TERMS", []byte(badTerm+"\n"+goodTerm+"\n")); err != nil {
			return false, err
		}
	}

	if err := w.writeBisectRefBatchLocked(ctx, stTree, refItems, waitBound); err != nil {
		return false, err
	}

	// if any classified commit differs from the recorded expected commit,
	// invalidate BISECT_ANCESTORS_OK and BISECT_EXPECTED_REV!
	if bs.ExpectedRev.IsSet() {
		for _, m := range marks {
			if m.cid != bs.ExpectedRev {
				_ = stTree.RemoveFile(ctx, "BISECT_ANCESTORS_OK")
				if dErr := statefiles.DeleteRootRef(WithOwnUpdate(ctx, w), w.refs, "BISECT_EXPECTED_REV"); dErr != nil {
					return false, dErr
				}
				break
			}
		}
	}

	var logBuf bytes.Buffer
	logBuf.Write(bs.Log)
	var classifyLogs []bisect.LogRecord
	for _, m := range marks {
		classifyLogs = append(classifyLogs, bisect.LogRecord{
			Kind:     bisect.LogKindClassify,
			Term:     m.term,
			CommitID: m.cid,
			Operand:  m.operand,
			Subject:  m.subject,
		})
	}
	logBuf.Write(bisect.FormatLog(classifyLogs))

	if err := stTree.WriteFileAtomic(ctx, "BISECT_LOG", logBuf.Bytes()); err != nil {
		return false, err
	}
	return bs.BisectHead.IsSet(), nil
}

func (w *Worktree) bisectAdvanceLocked(ctx context.Context, opts BisectNextOptions) (BisectStepResult, error) {
	natSt, hasWritable, err := w.readNativeState(ctx)
	if err != nil {
		return BisectStepResult{}, err
	}
	if !hasWritable {
		return BisectStepResult{}, w.requireWritableState(ctx)
	}
	if natSt.Bisect == nil {
		return BisectStepResult{}, &OperationPreconditionError{
			Operation:    OpBisect,
			Precondition: "active-bisect",
			Reason:       "no bisection is in progress",
		}
	}
	bs := natSt.Bisect
	badTerm := bs.BadTerm
	goodTerm := bs.GoodTerm
	if badTerm == "" {
		badTerm = "bad"
	}
	if goodTerm == "" {
		goodTerm = "good"
	}

	// Scan refs/bisect/* to assemble pure bisect.State.
	var badID object.ID
	var goodIDs []object.ID
	var skipIDs []object.ID
	rawRefs := reference.RawView(w.refs)
	if rawRefs != nil {
		if err := rawRefs.Each(ctx, "refs/bisect/", func(r reference.Ref) error {
			if !r.Value.IsDirect() {
				return nil
			}
			short := strings.TrimPrefix(r.Name, "refs/bisect/")
			switch {
			case short == badTerm:
				badID = r.Value.TargetID()
			case strings.HasPrefix(short, goodTerm+"-"):
				goodIDs = append(goodIDs, r.Value.TargetID())
			case strings.HasPrefix(short, "skip-"):
				skipIDs = append(skipIDs, r.Value.TargetID())
			}
			return nil
		}); err != nil {
			return BisectStepResult{}, err
		}
	}

	bState := bisect.State{
		Bad:                badID,
		Good:               goodIDs,
		Skipped:            skipIDs,
		ExpectedTest:       bs.ExpectedRev,
		AncestorsValidated: bs.AncestorsOK,
		FirstParent:        bs.FirstParent,
		Terms:              bisect.Terms{Bad: badTerm, Good: goodTerm},
	}
	choice, err := bisect.Choose(ctx, w.objs, bState, bisect.Options{
		PathSelector:   opts.PathSelector,
		AllowEmptyGood: opts.AllowEmptyGood,
	})
	if err != nil {
		return BisectStepResult{}, err
	}

	var out BisectStepResult
	out.Choice = choice
	noCheckout := opts.NoCheckout || bs.BisectHead.IsSet()
	if opts.ResetWhenFound != BisectResetNone && noCheckout {
		return out, &InvalidOptionsError{
			Option: "ResetWhenFound",
			Reason: "ResetWhenFound cannot be combined with NoCheckout",
		}
	}
	writeResetWhenFound := func() error {
		if opts.ResetWhenFound == BisectResetNone || choice.Kind == bisect.ChoiceWaiting {
			return nil
		}
		stTree, closer, _, oErr := w.openWritableState(ctx)
		if oErr != nil {
			return oErr
		}
		wErr := stTree.WriteFileAtomic(ctx, "BISECT_RESET_WHEN_FOUND", []byte(opts.ResetWhenFound.WireName()+"\n"))
		_ = closer.Close()
		if wErr != nil {
			return wErr
		}
		return nil
	}

	if (choice.Kind == bisect.ChoiceNext || choice.Kind == bisect.ChoiceMergeBaseTest) && choice.Candidate != nil {
		candID := choice.Candidate.ID()
		if noCheckout {
			stTree, closer, _, err := w.openWritableState(ctx)
			if err != nil {
				return out, err
			}
			if choice.AncestorsValidated && !bs.AncestorsOK {
				_ = stTree.WriteFileAtomic(ctx, "BISECT_ANCESTORS_OK", nil)
			}
			// Record BISECT_EXPECTED_REV BEFORE BISECT_HEAD advancement.
			if err := statefiles.SetRootRef(WithOwnUpdate(ctx, w), w.refs, "BISECT_EXPECTED_REV", candID, statefiles.WriteOptions{Format: w.format, LockWaitBound: opts.LockWaitBound}); err != nil {
				_ = closer.Close()
				return out, err
			}
			if err := statefiles.SetRootRef(WithOwnUpdate(ctx, w), w.refs, "BISECT_HEAD", candID, statefiles.WriteOptions{Format: w.format, LockWaitBound: opts.LockWaitBound}); err != nil {
				_ = closer.Close()
				return out, err
			}
			_ = closer.Close()
			out.CheckedOutID = candID
			return out, nil
		}

		headRef := w.effectiveHeadRef()
		rawRefs := reference.RawView(w.refs)
		if rawRefs == nil {
			rawRefs = w.refs
		}
		var oldHeadExp reference.Expectation
		var oldHeadVal reference.Value
		hadOldHead := false
		if curRaw, lErr := rawRefs.Lookup(ctx, headRef); lErr == nil {
			oldHeadExp = reference.ExpectValue(curRaw)
			oldHeadVal = curRaw
			hadOldHead = true
		} else if errors.Is(lErr, reference.ErrNotExist) {
			oldHeadExp = reference.ExpectNoRef()
		} else {
			return out, lErr
		}

		candC := object.BindReader(choice.Candidate, w.objs).(object.Commit)
		candTree, tErr := candC.Tree(ctx)
		if tErr != nil {
			return out, tErr
		}
		plan, pErr := w.PlanCheckout(ctx, CheckoutOptions{
			Mode:            CheckoutTwoTree,
			TargetTree:      candTree,
			AllowInProgress: false,
			Filter:          opts.Filter,
			ReadOnly:        opts.ReadOnly,
			PathValidator:   opts.PathValidator,
			LockWaitBound:   opts.LockWaitBound,
		})
		if pErr != nil {
			return out, pErr
		}
		if len(plan.Conflicts) > 0 {
			return out, &CheckoutConflictError{
				Conflicts: slices.Clone(plan.Conflicts),
				Operation: OpBisect,
			}
		}

		// Record BISECT_EXPECTED_REV AFTER preflight conflict checks and BEFORE
		// checkout.
		stTree, closer, _, err := w.openWritableState(ctx)
		if err != nil {
			return out, err
		}
		if choice.AncestorsValidated && !bs.AncestorsOK {
			_ = stTree.WriteFileAtomic(ctx, "BISECT_ANCESTORS_OK", nil)
		}
		if err := statefiles.SetRootRef(WithOwnUpdate(ctx, w), w.refs, "BISECT_EXPECTED_REV", candID, statefiles.WriteOptions{Format: w.format, LockWaitBound: opts.LockWaitBound}); err != nil {
			_ = closer.Close()
			return out, err
		}
		_ = closer.Close()

		newHeadVal := reference.MustDirect(candID)
		updCtx := w.bisectReflogContext(ctx, opts.Actor, fmt.Sprintf("checkout: moving to %s", candID))
		if _, uErr := w.refs.Update(updCtx, reference.Batch{
			Updates: []reference.Update{{
				Name:    headRef,
				Old:     oldHeadExp,
				New:     reference.SetDirect(candID),
				NoDeref: true,
			}},
		}); uErr != nil {
			return out, uErr
		}
		coRes, aErr := w.applyCheckoutPlanLocked(ctx, plan, ApplyPlanOptions{
			LockWaitBound: opts.LockWaitBound,
			SwitchedHead:  opt.Of(newHeadVal),
		})
		if aErr != nil {
			canUndo := (len(coRes.CompletedPaths) == 0 || plan.Guarantee == GuaranteeAtomic) &&
				!errors.Is(aErr, ErrOutcomeUnknown)
			headAtTarget := true
			if canUndo {
				undoCtx := WithOwnUpdate(context.WithoutCancel(ctx), w)
				undoNew := reference.Delete()
				if hadOldHead {
					undoNew = reference.SetValue(oldHeadVal)
				}
				if _, uErr := w.refs.Update(undoCtx, reference.Batch{
					Updates: []reference.Update{{
						Name:    headRef,
						Old:     reference.ExpectValue(newHeadVal),
						New:     undoNew,
						NoDeref: true,
					}},
				}); uErr == nil {
					headAtTarget = false
				}
			}
			var spErr *StalePlanError
			if errors.As(aErr, &spErr) && spErr != nil {
				spErr.HeadMoved = headAtTarget
			}
			return out, aErr
		}
		if err := writeResetWhenFound(); err != nil {
			return out, err
		}
		out.CheckedOutID = candID
		out.WrittenPaths = coRes.WrittenPaths
		out.RemovedPaths = coRes.RemovedPaths
		return out, nil
	}

	needAncestorsOK := choice.AncestorsValidated && !bs.AncestorsOK
	var postLogBytes []byte
	if choice.Kind == bisect.ChoiceFirstBad || choice.Kind == bisect.ChoiceAmbiguousSkipped ||
		(choice.Kind == bisect.ChoiceWaiting && opts.AppendWaitingLog) {
		postLogs, lErr := bisect.ChoiceLogRecords(ctx, w.objs, bState, choice, bisect.Options{
			PathSelector:   opts.PathSelector,
			AllowEmptyGood: opts.AllowEmptyGood,
		})
		if lErr != nil {
			return out, lErr
		}
		postLogBytes = bisect.FormatLog(postLogs)
	}
	if needAncestorsOK || len(postLogBytes) > 0 {
		stTree, closer, _, err := w.openWritableState(ctx)
		if err != nil {
			return out, err
		}
		if needAncestorsOK {
			_ = stTree.WriteFileAtomic(ctx, "BISECT_ANCESTORS_OK", nil)
		}
		if len(postLogBytes) > 0 {
			var logBuf bytes.Buffer
			logBuf.Write(bs.Log)
			logBuf.Write(postLogBytes)
			if wErr := stTree.WriteFileAtomic(ctx, "BISECT_LOG", logBuf.Bytes()); wErr != nil {
				_ = closer.Close()
				return out, wErr
			}
		}
		_ = closer.Close()
	}
	if err := writeResetWhenFound(); err != nil {
		return out, err
	}
	return out, nil
}

// BisectReset restores the bisection session's original (or caller-specified)
// branch/commit BEFORE removing bisection-owned `BISECT_*` files and
// `refs/bisect/*` references while leaving any concurrent merge or sequence
// record untouched.
func (w *Worktree) BisectReset(ctx context.Context, opts BisectResetOptions) error {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.BisectReset is misuse")
	}
	_, err := w.BisectResetDetailed(ctx, opts)
	return err
}

// BisectResetDetailed restores the bisection session's original (or
// caller-specified) branch/commit before clearing bisection-owned state and
// returns structured restoration and checkout details.
func (w *Worktree) BisectResetDetailed(ctx context.Context, opts BisectResetOptions) (BisectResetResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.BisectResetDetailed is misuse")
	}
	if err := ctx.Err(); err != nil {
		return BisectResetResult{}, err
	}
	unlockOp, err := w.acquireOpLock(ctx, opts.LockWaitBound)
	if err != nil {
		return BisectResetResult{}, err
	}
	defer unlockOp()
	if err := w.checkBisectReadyLocked("resetting bisect"); err != nil {
		return BisectResetResult{}, err
	}
	return w.bisectResetLocked(ctx, opts)
}

func (w *Worktree) bisectResetLocked(ctx context.Context, opts BisectResetOptions) (BisectResetResult, error) {
	var resOut BisectResetResult
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return resOut, err
	}
	natSt, hasWritable, err := w.readNativeState(ctx)
	if err != nil {
		return resOut, err
	}
	if !hasWritable {
		return resOut, w.requireWritableState(ctx)
	}
	if natSt.Bisect == nil {
		return resOut, &OperationPreconditionError{
			Operation:    OpBisect,
			Precondition: "active-bisect",
			Reason:       "no bisection is in progress",
		}
	}
	bs := natSt.Bisect
	resOut.NoCheckout = bs.BisectHead.IsSet()
	if bs.BisectHead.IsSet() && (!opts.TargetBranch.IsZero() || opts.TargetCommit.IsSet()) {
		targetCommitID := opts.TargetCommit
		if !opts.TargetBranch.IsZero() && !targetCommitID.IsSet() {
			res, rErr := reference.Resolve(ctx, w.refs, opts.TargetBranch)
			if rErr != nil {
				return resOut, rErr
			}
			resOut.RestoredBranch = opts.TargetBranch
			targetCommitID = res.ID
		}
		if targetCommitID.IsSet() {
			co, oErr := w.objs.Object(ctx, targetCommitID)
			if oErr != nil {
				return resOut, oErr
			}
			peeled, pErr := revision.PeelToKind(ctx, object.BindReader(co, w.objs), object.KindCommit)
			if pErr != nil {
				return resOut, pErr
			}
			resOut.RestoredCommit = peeled.ID()
		}
	}

	// If not in no-checkout (`BISECT_HEAD`) mode, restore return position BEFORE
	// deleting BISECT_*.
	if !bs.BisectHead.IsSet() {
		targetBranch := opts.TargetBranch
		targetCommitID := opts.TargetCommit
		if targetBranch.IsZero() && !targetCommitID.IsSet() {
			if !bs.StartBranch.IsZero() {
				targetBranch = bs.StartBranch
			} else if bs.StartCommit.IsSet() {
				targetCommitID = bs.StartCommit
			} else if bs.Start != "" {
				if rn, nErr := reference.NewName("refs/heads/" + bs.Start); nErr == nil {
					if res, rErr := reference.Resolve(ctx, w.refs, rn); rErr == nil && !res.Unborn && res.ID.IsSet() {
						targetBranch = rn
						targetCommitID = res.ID
					}
				}
				if !targetCommitID.IsSet() {
					if pid, pErr := object.ParseID(w.format, bs.Start); pErr == nil {
						targetCommitID = pid
					}
				}
			}
		}
		if !targetBranch.IsZero() && !targetCommitID.IsSet() {
			res, rErr := reference.Resolve(ctx, w.refs, targetBranch)
			if rErr != nil {
				return resOut, rErr
			}
			targetCommitID = res.ID
		}
		if targetCommitID.IsSet() {
			co, oErr := w.objs.Object(ctx, targetCommitID)
			if oErr != nil {
				return resOut, oErr
			}
			peeled, pErr := revision.PeelToKind(ctx, object.BindReader(co, w.objs), object.KindCommit)
			if pErr != nil {
				return resOut, pErr
			}
			tc := peeled.(object.Commit)
			tTree, tErr := tc.Tree(ctx)
			if tErr != nil {
				return resOut, tErr
			}
			headRef := w.effectiveHeadRef()
			rawRefs := reference.RawView(w.refs)
			if rawRefs == nil {
				rawRefs = w.refs
			}
			var oldHeadExp reference.Expectation
			var oldHeadVal reference.Value
			hadOldHead := false
			if curRaw, lErr := rawRefs.Lookup(ctx, headRef); lErr == nil {
				oldHeadExp = reference.ExpectValue(curRaw)
				oldHeadVal = curRaw
				hadOldHead = true
			} else if errors.Is(lErr, reference.ErrNotExist) {
				oldHeadExp = reference.ExpectNoRef()
			} else {
				return resOut, lErr
			}
			plan, pErr := w.PlanCheckout(ctx, CheckoutOptions{
				Mode:            CheckoutTwoTree,
				TargetTree:      tTree,
				AllowInProgress: true,
				Filter:          opts.Filter,
				ReadOnly:        opts.ReadOnly,
				PathValidator:   opts.PathValidator,
				LockWaitBound:   opts.LockWaitBound,
			})
			if pErr != nil {
				return resOut, pErr
			}
			if len(plan.Conflicts) > 0 {
				return resOut, &CheckoutConflictError{
					Conflicts: slices.Clone(plan.Conflicts),
					Operation: OpBisect,
				}
			}
			var newState reference.NewState
			var newHeadVal reference.Value
			if !targetBranch.IsZero() {
				newState = reference.SetSymbolic(targetBranch)
				newHeadVal = reference.MustSymbolic(targetBranch)
				resOut.RestoredBranch = targetBranch
			} else {
				newState = reference.SetDirect(tc.ID())
				newHeadVal = reference.MustDirect(tc.ID())
			}
			resOut.RestoredCommit = tc.ID()
			updCtx := w.bisectReflogContext(ctx, opts.Actor, "bisect reset")
			_, uErr := w.refs.Update(updCtx, reference.Batch{
				Updates: []reference.Update{{
					Name:    headRef,
					Old:     oldHeadExp,
					New:     newState,
					NoDeref: true,
				}},
			})
			if uErr != nil {
				return resOut, uErr
			}
			coRes, aErr := w.applyCheckoutPlanLocked(ctx, plan, ApplyPlanOptions{
				LockWaitBound: opts.LockWaitBound,
				SwitchedHead:  opt.Of(newHeadVal),
			})
			if aErr != nil {
				canUndo := (len(coRes.CompletedPaths) == 0 || plan.Guarantee == GuaranteeAtomic) &&
					!errors.Is(aErr, ErrOutcomeUnknown)
				headAtTarget := true
				if canUndo {
					undoCtx := WithOwnUpdate(context.WithoutCancel(ctx), w)
					undoNew := reference.Delete()
					if hadOldHead {
						undoNew = reference.SetValue(oldHeadVal)
					}
					if _, rErr := w.refs.Update(undoCtx, reference.Batch{
						Updates: []reference.Update{{
							Name:    headRef,
							Old:     reference.ExpectValue(newHeadVal),
							New:     undoNew,
							NoDeref: true,
						}},
					}); rErr == nil {
						headAtTarget = false
					}
				}
				var spErr *StalePlanError
				if errors.As(aErr, &spErr) && spErr != nil {
					spErr.HeadMoved = headAtTarget
				}
				return resOut, aErr
			}
			resOut.WrittenPaths = coRes.WrittenPaths
			resOut.RemovedPaths = coRes.RemovedPaths
		}
	}

	stTree, closer, _, err := w.openWritableState(ctx)
	if err != nil {
		return resOut, err
	}
	cErr := statefiles.ClearBisectState(WithOwnUpdate(ctx, w), stTree, w.refs)
	_ = closer.Close()
	if cErr != nil {
		return resOut, cErr
	}
	return resOut, nil
}

// NotesMergeOptions configures [Worktree.NotesMerge].
type NotesMergeOptions struct {
	DestinationRef reference.Name
	RemoteRef      reference.Name
	RemoteCommit   object.ID
	RemoteLabel    string
	Strategy       notes.MergeStrategy
	Content        mergetext.Options
	Prepare        merge.PrepareCommitRequest
	LockWaitBound  time.Duration
}

// DefaultNotesMergeOptions returns standard options (`StrategyManual` and
// `refs/notes/commits`).
func DefaultNotesMergeOptions() NotesMergeOptions {
	return NotesMergeOptions{
		DestinationRef: reference.MustNewName("refs/notes/commits"),
		Strategy:       notes.StrategyManual,
		Content:        mergetext.DefaultOptions(),
		Prepare:        merge.DefaultPrepareCommitRequest(),
	}
}

// NotesMergeResult reports the clean or conflicted outcome of
// [Worktree.NotesMerge] or [Worktree.NotesMergeCommit].
type NotesMergeResult struct {
	Clean             bool
	FastForward       bool
	UpToDate          bool
	Stopped           bool
	CommitID          object.ID
	PartialCommitID   object.ID
	SelectedMergeBase object.ID
	MergeBases        []object.ID
	MergeResult       *notes.MergeResult
	NoteConflicts     []notes.NoteConflict
	NonNoteConflicts  []notes.NonNoteConflict
	PersistedIDs      []object.ID
}

// NotesMergeCommitOptions configures [Worktree.NotesMergeCommit].
type NotesMergeCommitOptions struct {
	Author           *merge.Actor
	Committer        *merge.Actor
	IdentityResolver merge.IdentityResolver
	Clock            object.Clock
	LockWaitBound    time.Duration
}

// DefaultNotesMergeCommitOptions returns zero-value [NotesMergeCommitOptions].
func DefaultNotesMergeCommitOptions() NotesMergeCommitOptions {
	return NotesMergeCommitOptions{}
}

// NotesMergeAbortOptions configures [Worktree.NotesMergeAbort].
type NotesMergeAbortOptions struct {
	LockWaitBound time.Duration
}

// DefaultNotesMergeAbortOptions returns zero-value [NotesMergeAbortOptions].
func DefaultNotesMergeAbortOptions() NotesMergeAbortOptions {
	return NotesMergeAbortOptions{}
}

// NotesMerge merges RemoteCommit/RemoteRef into DestinationRef without touching
// `HEAD`, the index, or working files.
func (w *Worktree) NotesMerge(ctx context.Context, opts NotesMergeOptions) (NotesMergeResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.NotesMerge is misuse")
	}
	destRef := opts.DestinationRef
	if destRef.IsZero() {
		destRef = reference.MustNewName("refs/notes/commits")
	}
	if !strings.HasPrefix(destRef.String(), "refs/") {
		return NotesMergeResult{}, &InvalidOptionsError{Option: "DestinationRef", Value: destRef.String(), Reason: "DestinationRef must start with refs/"}
	}
	if !opts.Strategy.Valid() {
		return NotesMergeResult{}, &InvalidOptionsError{Option: "Strategy", Reason: "unknown notes.MergeStrategy"}
	}
	if opts.RemoteRef.IsZero() && !opts.RemoteCommit.IsSet() {
		return NotesMergeResult{}, &InvalidOptionsError{Option: "RemoteCommit", Reason: "RemoteRef or RemoteCommit is required"}
	}
	if err := ctx.Err(); err != nil {
		return NotesMergeResult{}, err
	}

	unlockOp, err := w.acquireOpLock(ctx, opts.LockWaitBound)
	if err != nil {
		return NotesMergeResult{}, err
	}
	defer unlockOp()

	w.coord.frameMu.RLock()
	tr := w.coord.activeTransition.Clone()
	w.coord.frameMu.RUnlock()
	if tr != nil && tr.Phase != PhaseReady {
		return NotesMergeResult{}, &OperationNotReadyError{
			Operation: tr.Operation,
			Phase:     tr.Phase,
			Reason:    "pending transition requires recovery before starting notes merge",
		}
	}
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return NotesMergeResult{}, err
	}
	if err := w.requireWritableState(ctx); err != nil {
		return NotesMergeResult{}, err
	}

	remoteID := opts.RemoteCommit
	remoteLabel := strings.TrimSpace(opts.RemoteLabel)
	if !remoteID.IsSet() {
		res, rErr := reference.Resolve(ctx, w.refs, opts.RemoteRef)
		if rErr != nil {
			if !errors.Is(rErr, reference.ErrNotExist) {
				return NotesMergeResult{}, rErr
			}
		} else if !res.Unborn {
			remoteID = res.ID
		}
	}
	if remoteLabel == "" {
		if !opts.RemoteRef.IsZero() {
			remoteLabel = opts.RemoteRef.String()
		} else if opts.RemoteCommit.IsSet() {
			remoteLabel = opts.RemoteCommit.String()
		} else {
			remoteLabel = "refs/notes/remote"
		}
	}

	var remoteCommit object.Commit
	if remoteID.IsSet() {
		ro, oErr := w.objs.Object(ctx, remoteID)
		if oErr != nil {
			return NotesMergeResult{}, oErr
		}
		peeledRemote, pErr := revision.PeelToKind(ctx, object.BindReader(ro, w.objs), object.KindCommit)
		if pErr != nil {
			return NotesMergeResult{}, pErr
		}
		remoteCommit = peeledRemote.(object.Commit)
	}

	var localCommit object.Commit
	localRes, lErr := reference.Resolve(ctx, w.refs, destRef)
	if lErr != nil {
		if !errors.Is(lErr, reference.ErrNotExist) {
			return NotesMergeResult{}, lErr
		}
	} else if !localRes.Unborn && localRes.ID.IsSet() {
		lo, oErr := w.objs.Object(ctx, localRes.ID)
		if oErr != nil {
			return NotesMergeResult{}, oErr
		}
		peeledLocal, pErr := revision.PeelToKind(ctx, object.BindReader(lo, w.objs), object.KindCommit)
		if pErr != nil {
			return NotesMergeResult{}, pErr
		}
		localCommit = peeledLocal.(object.Commit)
	}

	if localCommit == nil && remoteCommit == nil {
		return NotesMergeResult{}, &OperationPreconditionError{
			Operation:    OpNotesMerge,
			Precondition: "notes-refs",
			Reason:       "both local and remote notes references are absent",
		}
	}
	if remoteCommit == nil {
		return NotesMergeResult{Clean: true, UpToDate: true, CommitID: localCommit.ID()}, nil
	}

	actor, aErr := resolveWorktreeActor(ctx, opts.Prepare.Committer, merge.IdentityCommitter, opts.Prepare.IdentityResolver, opts.Prepare.Clock)
	if aErr != nil {
		actor = w.fallbackStashActor(opts.Prepare)
	}
	ffHistMsg := merge.NormalizeHistoryMessage(fmt.Sprintf("notes: Merged notes from %s into %s", remoteLabel, destRef))

	// Unborn destination -> fast-forward directly to remoteCommit!
	if localCommit == nil {
		_, err := w.refs.Update(reflog.WithLogMetadata(WithOwnUpdate(ctx, w), actor, ffHistMsg), reference.Batch{
			Updates: []reference.Update{{
				Name: destRef,
				Old:  reference.ExpectNoRef(),
				New:  reference.SetDirect(remoteCommit.ID()),
			}},
		})
		if err != nil {
			return NotesMergeResult{}, err
		}
		return NotesMergeResult{Clean: true, FastForward: true, CommitID: remoteCommit.ID()}, nil
	}

	if localCommit.ID() == remoteCommit.ID() {
		return NotesMergeResult{Clean: true, UpToDate: true, CommitID: localCommit.ID()}, nil
	}
	ancLocal, err := revision.IsAncestor(ctx, remoteCommit, localCommit)
	if err != nil {
		return NotesMergeResult{}, err
	}
	if ancLocal.IsAncestor {
		return NotesMergeResult{Clean: true, UpToDate: true, CommitID: localCommit.ID()}, nil
	}
	ancRemote, err := revision.IsAncestor(ctx, localCommit, remoteCommit)
	if err != nil {
		return NotesMergeResult{}, err
	}
	if ancRemote.IsAncestor {
		_, err := w.refs.Update(reflog.WithLogMetadata(WithOwnUpdate(ctx, w), actor, ffHistMsg), reference.Batch{
			Updates: []reference.Update{{
				Name: destRef,
				Old:  reference.ExpectID(localCommit.ID()),
				New:  reference.SetDirect(remoteCommit.ID()),
			}},
		})
		if err != nil {
			return NotesMergeResult{}, err
		}
		return NotesMergeResult{Clean: true, FastForward: true, CommitID: remoteCommit.ID()}, nil
	}

	mbRes, err := revision.MergeBases(ctx, localCommit, remoteCommit)
	if err != nil {
		return NotesMergeResult{}, err
	}
	var baseTree object.Tree
	var selectedBaseID object.ID
	baseIDs := make([]object.ID, 0, len(mbRes.Bases))
	for _, b := range mbRes.Bases {
		baseIDs = append(baseIDs, b.ID())
	}
	if len(mbRes.Bases) > 0 {
		selectedBaseID = mbRes.Bases[0].ID()
		bc := object.BindReader(mbRes.Bases[0], w.objs).(object.Commit)
		baseTree, err = bc.Tree(ctx)
		if err != nil {
			return NotesMergeResult{}, err
		}
	}
	oursTree, err := localCommit.Tree(ctx)
	if err != nil {
		return NotesMergeResult{}, err
	}
	theirsTree, err := remoteCommit.Tree(ctx)
	if err != nil {
		return NotesMergeResult{}, err
	}

	nRes, err := notes.MergeTrees(ctx, w.format, baseTree, oursTree, theirsTree, notes.MergeOptions{Strategy: opts.Strategy})
	if err != nil {
		return NotesMergeResult{}, err
	}

	// refuse ONLY when installing a conflict while a notes-merge (complete or
	// incomplete) is already present!
	if nRes.HasConflicts() {
		natSt, _, rErr := w.readNativeState(ctx)
		if rErr != nil {
			return NotesMergeResult{}, rErr
		}
		if natSt.NotesMerge != nil {
			rawKinds := natSt.Kinds()
			active := make([]OperationKind, len(rawKinds))
			for i, k := range rawKinds {
				active[i] = OperationKind(k)
			}
			return NotesMergeResult{}, &OperationBusyError{
				Requested:   OpNotesMerge,
				ActiveKinds: active,
				Obstructing: OpNotesMerge,
				Reason:      "a notes merge is already in progress",
			}
		}
	}

	var conflictIDs []object.ID
	for _, nc := range nRes.NoteConflicts() {
		conflictIDs = append(conflictIDs, nc.AnnotatedID)
	}
	msgBytes, err := statefiles.FormatNotesMergeCommitMessage(destRef, remoteLabel, conflictIDs)
	if err != nil {
		return NotesMergeResult{}, err
	}

	partialNotesTree := nRes.Tree()
	rootTree, err := partialNotesTree.Persist(ctx, w.objs)
	if err != nil {
		return NotesMergeResult{}, err
	}
	var persisted []object.ID
	if rootTree != nil {
		persisted = append(persisted, rootTree.ID())
	}

	prepReq := opts.Prepare
	prepReq.Format = w.format
	prepReq.Tree = rootTree
	prepReq.Parents = []object.Commit{localCommit, remoteCommit}
	prepReq.Message = msgBytes
	prepReq.Provenance = merge.ProvenanceMerge
	prepReq.CleanupMode = merge.CleanupVerbatim
	prepReq.AllowEmpty = true
	prepReq.Context = merge.CommitContextMerge
	prepared, err := merge.PrepareCommit(ctx, w.objs, prepReq)
	if err != nil {
		return NotesMergeResult{}, err
	}
	if err := w.objs.Persist(ctx, prepared.Commit); err != nil {
		return NotesMergeResult{}, err
	}
	persisted = append(persisted, prepared.ID())

	if !nRes.HasConflicts() {
		histMsg := merge.NormalizeHistoryMessage("notes: " + formatOnelineSubject(msgBytes))
		_, err := w.refs.Update(reflog.WithLogMetadata(WithOwnUpdate(ctx, w), prepared.Committer, histMsg), reference.Batch{
			Updates: []reference.Update{{
				Name: destRef,
				Old:  reference.ExpectID(localCommit.ID()),
				New:  reference.SetDirect(prepared.ID()),
			}},
		})
		if err != nil {
			return NotesMergeResult{PersistedIDs: persisted}, err
		}
		return NotesMergeResult{
			Clean:             true,
			CommitID:          prepared.ID(),
			SelectedMergeBase: selectedBaseID,
			MergeBases:        baseIDs,
			MergeResult:       nRes,
			PersistedIDs:      persisted,
		}, nil
	}

	// Conflicted manual notes merge:
	conflictFiles := make(map[object.ID][]byte, len(nRes.NoteConflicts()))
	for _, nc := range nRes.NoteConflicts() {
		bBlob, oBlob, tBlob, _ := nRes.NoteConflictBlobs(nc.AnnotatedID)
		readB := func(bl object.Blob) ([]byte, error) {
			if bl == nil {
				return nil, nil
			}
			rc, rErr := bl.Open(ctx)
			if rErr != nil {
				return nil, object.AttachSourceErrorID(bl.ID(), rErr)
			}
			data, dErr := io.ReadAll(rc)
			cErr := rc.Close()
			if jErr := errors.Join(dErr, cErr); jErr != nil {
				return nil, object.AttachSourceErrorID(bl.ID(), jErr)
			}
			return data, nil
		}
		bBytes, bErr := readB(bBlob)
		if bErr != nil {
			return NotesMergeResult{PersistedIDs: persisted}, bErr
		}
		oBytes, oErr := readB(oBlob)
		if oErr != nil {
			return NotesMergeResult{PersistedIDs: persisted}, oErr
		}
		tBytes, tErr := readB(tBlob)
		if tErr != nil {
			return NotesMergeResult{PersistedIDs: persisted}, tErr
		}
		switch {
		case oBlob != nil && tBlob != nil:
			cOpts := fillUnsetMergeTextDefaults(opts.Content)
			mRes, mErr := mergetext.Merge(ctx, cOpts, mergetext.Request{
				Path:        nc.AnnotatedID.String(),
				Base:        bBytes,
				Ours:        oBytes,
				Theirs:      tBytes,
				OursLabel:   destRef.String(),
				TheirsLabel: remoteLabel,
			})
			if mErr != nil {
				return NotesMergeResult{PersistedIDs: persisted}, mErr
			}
			conflictFiles[nc.AnnotatedID] = mRes.Content
		case oBlob != nil:
			conflictFiles[nc.AnnotatedID] = oBytes
		case tBlob != nil:
			conflictFiles[nc.AnnotatedID] = tBytes
		}
	}

	w.coord.frameMu.Lock()
	w.coord.activeTransition = &TransitionRecord{
		Operation:          OpNotesMerge,
		Phase:              PhaseInstalling,
		ConcludingCommitID: prepared.ID(),
	}
	w.coord.frameMu.Unlock()

	stTree, closer, _, err := w.openWritableState(ctx)
	if err != nil {
		return NotesMergeResult{PersistedIDs: persisted}, err
	}
	wErr := statefiles.WriteNotesMergeState(
		WithOwnUpdate(ctx, w),
		stTree,
		w.refs,
		statefiles.NotesMergeState{
			Destination: destRef,
			Partial:     prepared.ID(),
		},
		conflictFiles,
		statefiles.WriteOptions{Format: w.format, LockWaitBound: opts.LockWaitBound},
	)
	_ = closer.Close()
	if wErr != nil {
		return NotesMergeResult{PersistedIDs: persisted}, wErr
	}

	w.coord.frameMu.Lock()
	w.coord.activeTransition = nil
	w.coord.frameMu.Unlock()

	return NotesMergeResult{
		Stopped:           true,
		PartialCommitID:   prepared.ID(),
		SelectedMergeBase: selectedBaseID,
		MergeBases:        baseIDs,
		MergeResult:       nRes,
		NoteConflicts:     nRes.NoteConflicts(),
		NonNoteConflicts:  nRes.NonNoteConflicts(),
		PersistedIDs:      persisted,
	}, nil
}

// NotesMergeCommit concludes an active conflicted notes merge from
// `NOTES_MERGE_WORKTREE`, `NOTES_MERGE_PARTIAL`, and `NOTES_MERGE_REF`.
func (w *Worktree) NotesMergeCommit(ctx context.Context, opts NotesMergeCommitOptions) (NotesMergeResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.NotesMergeCommit is misuse")
	}
	if err := ctx.Err(); err != nil {
		return NotesMergeResult{}, err
	}
	unlockOp, err := w.acquireOpLock(ctx, opts.LockWaitBound)
	if err != nil {
		return NotesMergeResult{}, err
	}
	defer unlockOp()

	w.coord.frameMu.RLock()
	tr := w.coord.activeTransition.Clone()
	w.coord.frameMu.RUnlock()
	if tr != nil && tr.Phase != PhaseReady {
		return NotesMergeResult{}, &OperationNotReadyError{
			Operation: tr.Operation,
			Phase:     tr.Phase,
			Reason:    "pending transition requires recovery before concluding notes merge",
		}
	}
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return NotesMergeResult{}, err
	}

	natSt, hasWritable, err := w.readNativeState(ctx)
	if err != nil {
		return NotesMergeResult{}, err
	}
	if !hasWritable {
		return NotesMergeResult{}, w.requireWritableState(ctx)
	}
	if natSt.NotesMerge == nil || natSt.NotesMerge.Incomplete {
		return NotesMergeResult{}, &OperationPreconditionError{
			Operation:    OpNotesMerge,
			Precondition: "active-notes-merge",
			Reason:       "no ready notes merge is in progress",
		}
	}
	nm := natSt.NotesMerge
	po, err := w.objs.Object(ctx, nm.Partial)
	if err != nil {
		return NotesMergeResult{}, err
	}
	partialCommit := object.BindReader(po.(object.Commit), w.objs).(object.Commit)
	partialParents, err := partialCommit.Parents(ctx)
	if err != nil || len(partialParents) == 0 {
		return NotesMergeResult{}, &CorruptStateError{
			Operation: OpNotesMerge,
			Path:      "NOTES_MERGE_PARTIAL",
			Reason:    "partial notes merge commit has no parents",
			Cause:     err,
		}
	}
	var boundParents []object.Commit
	for _, p := range partialParents {
		boundParents = append(boundParents, object.BindReader(p, w.objs).(object.Commit))
	}
	partialTree, err := partialCommit.Tree(ctx)
	if err != nil {
		return NotesMergeResult{}, err
	}
	partialMsg, err := readCommitMessageBytes(ctx, partialCommit)
	if err != nil {
		return NotesMergeResult{}, err
	}

	notesTree, err := notes.Open(ctx, w.format, partialTree)
	if err != nil {
		return NotesMergeResult{}, err
	}

	stTree, closer, _, err := w.openWritableState(ctx)
	if err != nil {
		return NotesMergeResult{}, err
	}
	var persisted []object.ID
	wtInfo, lErr := stTree.Lstat(ctx, "NOTES_MERGE_WORKTREE")
	if lErr != nil {
		_ = closer.Close()
		if errors.Is(lErr, statefiles.ErrNoEntry) {
			return NotesMergeResult{}, &CorruptStateError{
				Operation: OpNotesMerge,
				Path:      "NOTES_MERGE_WORKTREE",
				Reason:    "missing NOTES_MERGE_WORKTREE directory",
				Cause:     lErr,
			}
		}
		return NotesMergeResult{}, lErr
	}
	if wtInfo.Kind != statefiles.EntryDir {
		_ = closer.Close()
		return NotesMergeResult{}, &CorruptStateError{
			Operation: OpNotesMerge,
			Path:      "NOTES_MERGE_WORKTREE",
			Reason:    "NOTES_MERGE_WORKTREE is not a directory",
		}
	}
	entries, rErr := stTree.ReadDir(ctx, "NOTES_MERGE_WORKTREE")
	if rErr != nil {
		_ = closer.Close()
		return NotesMergeResult{}, rErr
	}
	for _, ent := range entries {
		if ent.Kind != statefiles.EntryRegular {
			continue
		}
		annID, pErr := object.ParseID(w.format, ent.Name)
		if pErr != nil || annID.Format() != w.format || annID.IsNull() {
			// ignore non-id filenames!
			continue
		}
		data, fErr := stTree.ReadFile(ctx, "NOTES_MERGE_WORKTREE/"+ent.Name)
		if fErr != nil {
			_ = closer.Close()
			return NotesMergeResult{}, fErr
		}
		noteBlob, bErr := object.NewBlob(ctx, w.format, object.NewBytesContent(data))
		if bErr != nil {
			_ = closer.Close()
			return NotesMergeResult{}, bErr
		}
		if err := w.objs.Persist(ctx, noteBlob); err != nil {
			_ = closer.Close()
			return NotesMergeResult{}, err
		}
		persisted = append(persisted, noteBlob.ID())
		if err := notesTree.Set(ctx, annID, noteBlob, notes.CombineOverwrite); err != nil {
			_ = closer.Close()
			return NotesMergeResult{}, err
		}
	}
	_ = closer.Close()

	finalRootTree, err := notesTree.Persist(ctx, w.objs)
	if err != nil {
		return NotesMergeResult{}, err
	}
	if finalRootTree != nil {
		persisted = append(persisted, finalRootTree.ID())
	}

	// Keep exact partialMsg (without stripping `#` lines or Conflicts: section).
	prepared, err := merge.PrepareCommit(ctx, w.objs, merge.PrepareCommitRequest{
		Format:           w.format,
		Tree:             finalRootTree,
		Parents:          boundParents,
		Author:           opts.Author,
		Committer:        opts.Committer,
		IdentityResolver: opts.IdentityResolver,
		Clock:            opts.Clock,
		Message:          partialMsg,
		Provenance:       merge.ProvenanceMessage,
		CleanupMode:      merge.CleanupVerbatim,
		AllowEmpty:       true,
		Context:          merge.CommitContextMerge,
	})
	if err != nil {
		return NotesMergeResult{}, err
	}
	if err := w.objs.Persist(ctx, prepared.Commit); err != nil {
		return NotesMergeResult{}, err
	}
	persisted = append(persisted, prepared.ID())

	batch := reference.Batch{
		Updates: []reference.Update{{
			Name: nm.Destination,
			Old:  reference.ExpectID(boundParents[0].ID()),
			New:  reference.SetDirect(prepared.ID()),
		}},
	}
	w.coord.frameMu.Lock()
	w.coord.activeTransition = &TransitionRecord{
		Operation:          OpNotesMerge,
		Phase:              PhaseConcluding,
		ConcludingCommitID: prepared.ID(),
		PendingBatches:     []reference.Batch{batch},
	}
	w.coord.frameMu.Unlock()

	histMsg := merge.NormalizeHistoryMessage("notes: " + formatOnelineSubject(partialMsg))
	if _, err := w.refs.Update(reflog.WithLogMetadata(WithOwnUpdate(ctx, w), prepared.Committer, histMsg), batch); err != nil {
		// Retain notes merge state when destination expectation fails!
		w.coord.frameMu.Lock()
		w.coord.activeTransition = nil
		w.coord.frameMu.Unlock()
		return NotesMergeResult{PersistedIDs: persisted}, err
	}

	stTree2, closer2, _, err := w.openWritableState(ctx)
	if err != nil {
		return NotesMergeResult{CommitID: prepared.ID(), PersistedIDs: persisted}, err
	}
	cErr := statefiles.ClearNotesMergeState(WithOwnUpdate(ctx, w), stTree2, w.refs)
	_ = closer2.Close()
	if cErr != nil {
		return NotesMergeResult{CommitID: prepared.ID(), PersistedIDs: persisted}, cErr
	}

	w.coord.frameMu.Lock()
	w.coord.activeTransition = nil
	w.coord.frameMu.Unlock()

	return NotesMergeResult{
		Clean:        true,
		CommitID:     prepared.ID(),
		PersistedIDs: persisted,
	}, nil
}

// NotesMergeAbort abandons a ready or incomplete notes merge, leaving the
// destination reference and any coexisting operations untouched.
func (w *Worktree) NotesMergeAbort(ctx context.Context, opts NotesMergeAbortOptions) error {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.NotesMergeAbort is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	unlockOp, err := w.acquireOpLock(ctx, opts.LockWaitBound)
	if err != nil {
		return err
	}
	defer unlockOp()

	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return err
	}

	natSt, hasWritable, err := w.readNativeState(ctx)
	if err != nil {
		return err
	}
	if !hasWritable {
		return w.requireWritableState(ctx)
	}
	if natSt.NotesMerge == nil {
		return &OperationPreconditionError{
			Operation:    OpNotesMerge,
			Precondition: "active-notes-merge",
			Reason:       "no notes merge is in progress",
		}
	}

	w.coord.frameMu.Lock()
	w.coord.activeTransition = &TransitionRecord{
		Operation: OpNotesMerge,
		Phase:     PhaseAbandoning,
	}
	w.coord.frameMu.Unlock()

	stTree, closer, _, err := w.openWritableState(ctx)
	if err != nil {
		return err
	}
	cErr := statefiles.ClearNotesMergeState(WithOwnUpdate(ctx, w), stTree, w.refs)
	_ = closer.Close()
	if cErr != nil {
		return cErr
	}

	w.coord.frameMu.Lock()
	w.coord.activeTransition = nil
	w.coord.frameMu.Unlock()
	return nil
}

// ContinueOptions configures [Worktree.Continue] across stopped `rebase`,
// `cherry-pick`, `revert`, `am`, or `merge` operations.
type ContinueOptions struct {
	Operation                 OperationKind
	Message                   []byte
	AllowEmpty                bool
	EmptyPolicy               AMEmptyPolicy
	IgnoreDate                bool
	CommitterDateIsAuthorDate bool
	NoVerify                  bool
	Author                    *merge.Actor
	Committer                 *merge.Actor
	IdentityResolver          merge.IdentityResolver
	Clock                     object.Clock
	Signer                    signature.Signer
	SignatureFormats          []signature.Format
	Hooks                     merge.CommitHooks
	AMHooks                   merge.AMHooks
	MailDecoder               AMMailDecoder
	GlobCompiler              pattern.GlobCompiler
	ProgramPermission         merge.ProgramPermissionChecker
	ReflogAction              string
	ExplicitHistoryMessage    string
	Merge                     opt.Val[merge.TreeOptions]
	ExecRunner                merge.ExecRunner
	Filter                    Filter
	Ignore                    Ignore
	ReadOnly                  ReadOnlyRule
	PathValidator             index.EntryValidator
	ConflictRecorder          ConflictRecorder
	AutoUpdateRerere          opt.Toggle
	LockWaitBound             time.Duration
}

// DefaultContinueOptions returns standard [ContinueOptions].
func DefaultContinueOptions() ContinueOptions {
	return ContinueOptions{
		EmptyPolicy: AMEmptyStop,
	}
}

// SkipOptions configures [Worktree.Skip] across stopped `rebase`,
// `cherry-pick`, `revert`, or `am` operations.
type SkipOptions struct {
	Operation                 OperationKind
	EmptyPolicy               AMEmptyPolicy
	IgnoreDate                bool
	CommitterDateIsAuthorDate bool
	NoVerify                  bool
	Author                    *merge.Actor
	Committer                 *merge.Actor
	IdentityResolver          merge.IdentityResolver
	Clock                     object.Clock
	Signer                    signature.Signer
	SignatureFormats          []signature.Format
	Hooks                     merge.CommitHooks
	AMHooks                   merge.AMHooks
	MailDecoder               AMMailDecoder
	GlobCompiler              pattern.GlobCompiler
	ProgramPermission         merge.ProgramPermissionChecker
	ReflogAction              string
	ExplicitHistoryMessage    string
	Merge                     opt.Val[merge.TreeOptions]
	ExecRunner                merge.ExecRunner
	Filter                    Filter
	Ignore                    Ignore
	ReadOnly                  ReadOnlyRule
	PathValidator             index.EntryValidator
	ConflictRecorder          ConflictRecorder
	AutoUpdateRerere          opt.Toggle
	LockWaitBound             time.Duration
}

// DefaultSkipOptions returns standard [SkipOptions].
func DefaultSkipOptions() SkipOptions {
	return SkipOptions{
		EmptyPolicy: AMEmptyStop,
	}
}

func resolveAMMergeOptions(explicit opt.Val[merge.TreeOptions]) merge.TreeOptions {
	if mt, ok := explicit.Get(); ok {
		return mt
	}
	return merge.DefaultAMTreeOptions()
}

func (w *Worktree) recordResolvedAndReleaseMergeRR(
	ctx context.Context,
	recorder ConflictRecorder,
	op OperationKind,
	curIdx *index.Index,
	fl Filter,
	lockWaitBound time.Duration,
) error {
	if recorder == nil {
		return nil
	}
	rrSess := w.newMergeRRSession(lockWaitBound)
	defer rrSess.close()
	rrRes, err := recorder.RecordResolved(ctx, ResolvedRecordRequest{
		Operation:      op,
		Index:          curIdx,
		Workspace:      w.ws,
		Objects:        w.objs,
		Filter:         w.effectiveFilter(fl),
		LockWaitBound:  lockWaitBound,
		AcquireMergeRR: rrSess.acquire,
	})
	if err != nil {
		return err
	}
	if rrRes.HasMergeRR {
		return rrSess.publish(ctx, rrRes.MergeRRBytes)
	}
	return nil
}

func toggleFromBoolState(val, has bool) opt.Toggle {
	if !has {
		return opt.ToggleUnset
	}
	return opt.ToggleOf(val)
}

// AbortOptions configures [Worktree.Abort].
type AbortOptions struct {
	Operation        OperationKind
	NativeStyle      bool
	Filter           Filter
	Ignore           Ignore
	ReadOnly         ReadOnlyRule
	PathValidator    index.EntryValidator
	ConflictRecorder ConflictRecorder
	LockWaitBound    time.Duration
}

// DefaultAbortOptions returns zero-value [AbortOptions].
func DefaultAbortOptions() AbortOptions {
	return AbortOptions{}
}

// QuitOptions configures [Worktree.Quit] and [Worktree.QuitAll].
type QuitOptions struct {
	Operation        OperationKind
	IncludeAM        bool
	IncludeRebase    bool
	IncludeBisect    bool
	IncludeNotes     bool
	Committer        *merge.Actor
	ConflictRecorder ConflictRecorder
	LockWaitBound    time.Duration
}

// DefaultQuitOptions returns zero-value [QuitOptions].
func DefaultQuitOptions() QuitOptions {
	return QuitOptions{}
}

// RecoverDirection selects whether [Worktree.Recover] completes or undoes an
// interrupted `PhaseInstalling` transition.
type RecoverDirection uint8

const (
	// RecoverComplete finishes the recorded transition forward.
	RecoverComplete RecoverDirection = 0
	// RecoverUndo rolls an interrupted `PhaseInstalling` transition back to its
	// recorded before-states.
	RecoverUndo RecoverDirection = 1
)

// Valid reports whether d is [RecoverComplete] or [RecoverUndo].
func (d RecoverDirection) Valid() bool {
	return d <= RecoverUndo
}

// RecoverOptions configures [Worktree.Recover].
type RecoverOptions struct {
	Direction        RecoverDirection
	Filter           Filter
	ConflictRecorder ConflictRecorder
	LockWaitBound    time.Duration
}

// DefaultRecoverOptions returns zero-value [RecoverOptions] ([RecoverComplete]).
func DefaultRecoverOptions() RecoverOptions {
	return RecoverOptions{}
}

func selectActiveOperation(requested OperationKind, natSt statefiles.State) (OperationKind, error) {
	if requested != "" {
		switch requested {
		case OpMerge:
			if natSt.Merge != nil {
				return OpMerge, nil
			}
		case OpRebase:
			if natSt.Rebase != nil {
				return OpRebase, nil
			}
		case OpCherryPick:
			if natSt.CherryPickHead.IsSet() || (natSt.Sequencer != nil && natSt.Sequencer.Action == statefiles.SequencerPick) {
				return OpCherryPick, nil
			}
		case OpRevert:
			if natSt.RevertHead.IsSet() || (natSt.Sequencer != nil && natSt.Sequencer.Action == statefiles.SequencerRevert) {
				return OpRevert, nil
			}
		case OpAM:
			if natSt.AM != nil {
				return OpAM, nil
			}
		case OpBisect:
			if natSt.Bisect != nil {
				return OpBisect, nil
			}
		case OpNotesMerge:
			if natSt.NotesMerge != nil {
				return OpNotesMerge, nil
			}
		}
		return "", &OperationPreconditionError{
			Operation:    requested,
			Precondition: "in-progress",
			Reason:       fmt.Sprintf("no %s operation is in progress", requested),
		}
	}
	if natSt.DisplayKind != "" {
		return OperationKind(natSt.DisplayKind), nil
	}
	if natSt.HasIncompleteNotesMerge() {
		return OpNotesMerge, nil
	}
	return "", &OperationPreconditionError{
		Precondition: "in-progress",
		Reason:       "no operation is in progress",
	}
}

// Continue resumes a stopped `merge`, `cherry-pick`, `revert`, `rebase`, or
// `am` operation.
func (w *Worktree) Continue(ctx context.Context, opts ContinueOptions) (SequenceOpResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.Continue is misuse")
	}
	if !opts.EmptyPolicy.Valid() {
		return SequenceOpResult{}, &InvalidOptionsError{Option: "EmptyPolicy", Value: opts.EmptyPolicy.String(), Reason: "invalid AMEmptyPolicy"}
	}
	if !opts.AutoUpdateRerere.Valid() {
		return SequenceOpResult{}, &InvalidOptionsError{Option: "AutoUpdateRerere", Value: opts.AutoUpdateRerere.String(), Reason: "invalid opt.Toggle"}
	}
	if err := merge.ValidateAMHooks(opts.AMHooks); err != nil {
		return SequenceOpResult{}, &InvalidOptionsError{Option: "AMHooks", Reason: err.Error(), Cause: err}
	}
	if fn, ok := opts.ProgramPermission.(merge.ProgramPermissionCheckerFunc); ok && fn == nil {
		return SequenceOpResult{}, &InvalidOptionsError{Option: "ProgramPermission", Reason: "nil ProgramPermissionCheckerFunc"}
	}
	if fn, ok := opts.IdentityResolver.(merge.IdentityResolverFunc); ok && fn == nil {
		return SequenceOpResult{}, &InvalidOptionsError{Option: "IdentityResolver", Reason: "nil IdentityResolverFunc"}
	}
	if fn, ok := opts.Signer.(signature.SignerFunc); ok && fn == nil {
		return SequenceOpResult{}, &InvalidOptionsError{Option: "Signer", Reason: "nil SignerFunc"}
	}
	if fn, ok := opts.MailDecoder.(AMMailDecoderFunc); ok && fn == nil {
		return SequenceOpResult{}, &InvalidOptionsError{Option: "MailDecoder", Reason: "nil AMMailDecoderFunc"}
	}
	if fn, ok := opts.GlobCompiler.(pattern.GlobCompilerFunc); ok && fn == nil {
		return SequenceOpResult{}, &InvalidOptionsError{Option: "GlobCompiler", Reason: "nil GlobCompilerFunc"}
	}
	if err := ctx.Err(); err != nil {
		return SequenceOpResult{}, err
	}

	unlockOp, err := w.acquireOpLock(ctx, opts.LockWaitBound)
	if err != nil {
		return SequenceOpResult{}, err
	}
	defer unlockOp()

	w.coord.frameMu.RLock()
	tr := w.coord.activeTransition.Clone()
	w.coord.frameMu.RUnlock()
	if tr != nil && tr.Phase != PhaseReady {
		return SequenceOpResult{}, &OperationNotReadyError{
			Operation: tr.Operation,
			Phase:     tr.Phase,
			Reason:    "pending transition requires recovery before continuing",
		}
	}
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return SequenceOpResult{}, err
	}

	natSt, hasWritable, err := w.readNativeState(ctx)
	if err != nil {
		return SequenceOpResult{}, err
	}
	if !hasWritable {
		return SequenceOpResult{}, w.requireWritableState(ctx)
	}
	op, err := selectActiveOperation(opts.Operation, natSt)
	if err != nil {
		return SequenceOpResult{}, err
	}

	_, curIdx, err := w.readCurrentIndexSnapshot(ctx)
	if err != nil {
		return SequenceOpResult{}, err
	}
	if uErr := checkIndexUnmerged(curIdx); uErr != nil {
		return SequenceOpResult{}, uErr
	}

	switch op {
	case OpMerge:
		unlockOp()
		cRes, cErr := w.Commit(ctx, CommitOptions{
			Prepare: merge.PrepareCommitRequest{
				Message:           opts.Message,
				Author:            opts.Author,
				Committer:         opts.Committer,
				IdentityResolver:  opts.IdentityResolver,
				Clock:             opts.Clock,
				Signer:            opts.Signer,
				SignatureFormats:  slices.Clone(opts.SignatureFormats),
				Hooks:             opts.Hooks,
				ProgramPermission: opts.ProgramPermission,
				AllowEmpty:        true,
			},
			Filter:           opts.Filter,
			ConflictRecorder: opts.ConflictRecorder,
			LockWaitBound:    opts.LockWaitBound,
		})
		if cErr != nil {
			return SequenceOpResult{}, cErr
		}
		return SequenceOpResult{
			Clean:        true,
			TipCommitID:  cRes.ID(),
			PersistedIDs: cRes.PersistedIDs,
		}, nil

	case OpCherryPick, OpRevert:
		branch, detached, _, curTipID, curHeadTree, hErr := w.resolveHeadState(ctx)
		if hErr != nil {
			return SequenceOpResult{}, hErr
		}
		stepID := natSt.CherryPickHead
		if op == OpRevert {
			stepID = natSt.RevertHead
		}
		// Conclude current stopped step if `CHERRY_PICK_HEAD` / `REVERT_HEAD` is still present.
		var persisted []object.ID
		if stepID.IsSet() {
			builtTree, bErr := curIdx.BuildTree(ctx, w.objs)
			if bErr != nil {
				return SequenceOpResult{}, bErr
			}
			var headTreeID object.ID
			if curHeadTree != nil {
				headTreeID = curHeadTree.ID()
			}
			allowEmp := opts.AllowEmpty || (natSt.Sequencer != nil && natSt.Sequencer.Opts.AllowEmpty)
			if curHeadTree != nil && builtTree.ID() == headTreeID && !allowEmp {
				return SequenceOpResult{}, &EmptyContinuationError{
					Operation: op,
					CommitID:  stepID,
					Reason:    "continuing stopped step would create an empty commit",
				}
			}
			var parents []object.Commit
			if curTipID.IsSet() {
				co, oErr := w.objs.Object(ctx, curTipID)
				if oErr != nil {
					return SequenceOpResult{}, oErr
				}
				parents = []object.Commit{object.BindReader(co.(object.Commit), w.objs).(object.Commit)}
			}
			authOverride := opts.Author
			if authOverride == nil && op == OpCherryPick {
				if so, oErr := w.objs.Object(ctx, stepID); oErr == nil {
					if sc, ok := so.(object.Commit); ok {
						if sa, aErr := object.BindReader(sc, w.objs).(object.Commit).Author(ctx); aErr == nil {
							authOverride = &merge.Actor{Name: sa.Name, Email: sa.Email, When: &sa.When}
						}
					}
				}
			}
			msg := opts.Message
			prov := merge.ProvenanceMessage
			if msg == nil && natSt.Sequencer != nil && len(natSt.Sequencer.MergeMsg) > 0 {
				msg = natSt.Sequencer.MergeMsg
				prov = merge.ProvenanceMerge
			}
			commitCtx := merge.CommitContextCherryPick
			if op == OpRevert {
				commitCtx = merge.CommitContextOrdinary
			}
			prepared, pErr := merge.PrepareCommit(ctx, w.objs, merge.PrepareCommitRequest{
				Format:            w.format,
				Tree:              builtTree,
				Parents:           parents,
				Author:            authOverride,
				Committer:         opts.Committer,
				IdentityResolver:  opts.IdentityResolver,
				Clock:             opts.Clock,
				Signer:            opts.Signer,
				SignatureFormats:  slices.Clone(opts.SignatureFormats),
				ProgramPermission: opts.ProgramPermission,
				Message:           msg,
				Provenance:        prov,
				Hooks:             opts.Hooks,
				AllowEmpty:        true,
				AllowEmptyMessage: natSt.Sequencer != nil && natSt.Sequencer.Opts.AllowEmptyMessage,
				Context:           commitCtx,
			})
			if pErr != nil {
				return SequenceOpResult{}, pErr
			}
			if err := w.objs.Persist(ctx, prepared.Commit); err != nil {
				return SequenceOpResult{}, err
			}
			persisted = append(persisted, builtTree.ID(), prepared.ID())
			if err := w.recordResolvedAndReleaseMergeRR(ctx, opts.ConflictRecorder, op, curIdx, opts.Filter, opts.LockWaitBound); err != nil {
				return SequenceOpResult{}, err
			}
			word := "cherry-pick"
			act := statefiles.SequencerPick
			if op == OpRevert {
				word = "revert"
				act = statefiles.SequencerRevert
			}
			histMsg := merge.NormalizeHistoryMessage(fmt.Sprintf("%s: %s", word, formatOnelineSubject(prepared.FinalMessage)))
			if err := w.advanceHeadOrBranchLocked(ctx, branch, detached, curTipID, prepared.ID(), prepared.Committer, histMsg); err != nil {
				return SequenceOpResult{}, err
			}
			curTipID = prepared.ID()
			stTree, closer, _, oErr := w.openWritableState(ctx)
			if oErr != nil {
				return SequenceOpResult{}, oErr
			}
			cErr := statefiles.ConcludeSequencerStep(WithOwnUpdate(ctx, w), stTree, w.refs, act)
			if cErr == nil && natSt.Sequencer != nil && natSt.Sequencer.HasDir {
				// Advance sequencer/todo past the stopped step if remaining lines exist!
				if _, lErr := stTree.Lstat(ctx, "sequencer/todo"); lErr == nil {
					cErr = statefiles.AdvanceSequencerState(ctx, stTree, curTipID, statefiles.WriteOptions{Format: w.format})
				}
			}
			_ = closer.Close()
			if cErr != nil {
				return SequenceOpResult{}, cErr
			}
		}

		// Re-read to see if `sequencer/todo` still has remaining steps!
		natSt2, _, err := w.readNativeState(ctx)
		if err != nil {
			return SequenceOpResult{}, err
		}
		if natSt2.Sequencer == nil || !natSt2.Sequencer.HasDir || len(natSt2.Sequencer.Todo) == 0 {
			w.coord.frameMu.Lock()
			w.coord.activeTransition = nil
			w.coord.sequenceImages = nil
			w.coord.sequenceStartIndex = nil
			w.coord.frameMu.Unlock()
			return SequenceOpResult{
				Clean:        true,
				TipCommitID:  curTipID,
				PersistedIDs: persisted,
			}, nil
		}
		act := statefiles.SequencerPick
		seqKind := merge.SequenceCherryPick
		if op == OpRevert {
			act = statefiles.SequencerRevert
			seqKind = merge.SequenceRevert
		}
		sheet, err := merge.ParseTodo(ctx, natSt2.Sequencer.Todo, merge.ParseTodoOptions{
			Kind:     seqKind,
			Resolver: merge.CommitResolverFunc(w.resolveRebaseTodoCommit),
		})
		if err != nil {
			return SequenceOpResult{}, err
		}
		cfg, err := restorePickOrRevertCfgFromState(
			act,
			natSt2.Sequencer.Opts,
			opts.AllowEmpty,
			opts.Merge,
			opts.Author,
			opts.Committer,
			opts.IdentityResolver,
			opts.Clock,
			opts.Signer,
			opts.SignatureFormats,
			opts.ProgramPermission,
			opts.Hooks,
			opts.Filter,
			opts.Ignore,
			opts.ReadOnly,
			opts.PathValidator,
			opts.ConflictRecorder,
			opts.AutoUpdateRerere,
			opts.LockWaitBound,
		)
		if err != nil {
			return SequenceOpResult{}, err
		}
		var out SequenceOpResult
		out.TipCommitID = curTipID
		out.PersistedIDs = persisted
		for idx, ins := range sheet.Instructions {
			stepRes, stopped, sErr := w.executeSinglePickOrRevertLocked(ctx, act, object.BindReader(ins.Commit, w.objs).(object.Commit), branch, detached, !out.TipCommitID.IsSet(), out.TipCommitID, true, cfg)
			if sErr != nil {
				return out, sErr
			}
			out.WrittenPaths = append(out.WrittenPaths, stepRes.WrittenPaths...)
			out.RemovedPaths = append(out.RemovedPaths, stepRes.RemovedPaths...)
			out.PersistedIDs = append(out.PersistedIDs, stepRes.PersistedIDs...)
			if stopped {
				out.Stopped = true
				out.StopReason = stepRes.StopReason
				out.StoppedCommit = ins.Commit.ID()
				out.AutoMergeID = stepRes.AutoMergeID
				out.MergeMessage = stepRes.MergeMessage
				out.Conflicts = stepRes.Conflicts
				return out, nil
			}
			out.TipCommitID = stepRes.TipCommitID
			out.CompletedSteps = append(out.CompletedSteps, ins.Commit.ID())
			stTree, closer, _, oErr := w.openWritableState(ctx)
			if oErr != nil {
				return out, oErr
			}
			if idx == len(sheet.Instructions)-1 {
				err = statefiles.ClearSequencerState(WithOwnUpdate(ctx, w), stTree, w.refs)
			} else {
				err = statefiles.AdvanceSequencerState(ctx, stTree, out.TipCommitID, statefiles.WriteOptions{Format: w.format})
			}
			_ = closer.Close()
			if err != nil {
				return out, err
			}
		}
		w.coord.frameMu.Lock()
		w.coord.sequenceImages = nil
		w.coord.sequenceStartIndex = nil
		w.coord.frameMu.Unlock()
		out.Clean = true
		return out, nil

	case OpRebase:
		rb := natSt.Rebase
		_, _, _, curTipID, curHeadTree, hErr := w.resolveHeadState(ctx)
		if hErr != nil {
			return SequenceOpResult{}, hErr
		}
		var persisted []object.ID

		// Check if stopped at a conflict/empty/edit step (`REBASE_HEAD` or `stopped-sha` or `MERGE_HEAD` present).
		hasPendingStep := rb.RebaseHead.IsSet() || rb.StoppedSHA.IsSet() || (natSt.Merge != nil && len(natSt.Merge.Heads) > 0)
		if hasPendingStep {
			builtTree, bErr := curIdx.BuildTree(ctx, w.objs)
			if bErr != nil {
				return SequenceOpResult{}, bErr
			}
			trackedDirty, dErr := w.findTrackedUnstagedPaths(ctx, curIdx, opts.Filter)
			if dErr != nil {
				return SequenceOpResult{}, dErr
			}

			if rb.Amend.IsSet() && rb.Amend == curTipID {
				// Stopped at `edit` (or squash/fixup amending HEAD): Only rewrite/amend HEAD if
				// index differs from HEAD or caller supplied an explicit Message!
				if len(trackedDirty) > 0 {
					return SequenceOpResult{}, &OperationPreconditionError{
						Operation:    OpRebase,
						Precondition: "unstaged-changes",
						Paths:        trackedDirty,
						Reason:       "you have unstaged changes; stage or stash them before rebase --continue",
					}
				}
				indexChanged := curHeadTree == nil || builtTree.ID() != curHeadTree.ID()
				if indexChanged || opts.Message != nil {
					co, oErr := w.objs.Object(ctx, curTipID)
					if oErr != nil {
						return SequenceOpResult{}, oErr
					}
					tipC := object.BindReader(co.(object.Commit), w.objs).(object.Commit)
					rawP, pErr := tipC.Parents(ctx)
					if pErr != nil {
						return SequenceOpResult{}, pErr
					}
					var parents []object.Commit
					for _, p := range rawP {
						parents = append(parents, object.BindReader(p, w.objs).(object.Commit))
					}
					tipAuth, _ := tipC.Author(ctx)
					authAct := opts.Author
					if authAct == nil {
						authAct = &merge.Actor{Name: tipAuth.Name, Email: tipAuth.Email, When: &tipAuth.When}
					}
					msg := opts.Message
					if msg == nil {
						if len(rb.Message) > 0 {
							msg = rb.Message
						} else {
							msg, _ = readCommitMessageBytes(ctx, tipC)
						}
					}
					prepared, cErr := merge.PrepareCommit(ctx, w.objs, merge.PrepareCommitRequest{
						Format:            w.format,
						Tree:              builtTree,
						Parents:           parents,
						Author:            authAct,
						Committer:         opts.Committer,
						IdentityResolver:  opts.IdentityResolver,
						Clock:             opts.Clock,
						Signer:            opts.Signer,
						SignatureFormats:  slices.Clone(opts.SignatureFormats),
						ProgramPermission: opts.ProgramPermission,
						Message:           msg,
						Provenance:        merge.ProvenanceCommit,
						Hooks:             opts.Hooks,
						AllowEmpty:        true,
						Context:           merge.CommitContextRebasePick,
					})
					if cErr != nil {
						return SequenceOpResult{}, cErr
					}
					if err := w.objs.Persist(ctx, prepared.Commit); err != nil {
						return SequenceOpResult{}, err
					}
					persisted = append(persisted, builtTree.ID(), prepared.ID())
					histMsg := merge.NormalizeHistoryMessage(fmt.Sprintf("rebase (continue): %s", formatOnelineSubject(prepared.FinalMessage)))
					if err := w.advanceHeadOrBranchLocked(ctx, reference.Name{}, true, curTipID, prepared.ID(), prepared.Committer, histMsg); err != nil {
						return SequenceOpResult{}, err
					}
					curTipID = prepared.ID()
					if rb.StoppedSHA.IsSet() {
						stTree, closer, _, oErr := w.openWritableState(ctx)
						if oErr == nil {
							rwList := append(slices.Clone(rb.RewrittenList), statefiles.RewrittenPair{OldID: rb.StoppedSHA, NewID: curTipID})
							_ = w.writeRebaseFixupTracking(ctx, stTree, rb.CurrentFixups, rb.RewrittenPending, rwList)
							_ = closer.Close()
						}
					}
				}
			} else {
				// Conflicted or empty pick/reword/merge stop:
				if curHeadTree != nil && builtTree.ID() == curHeadTree.ID() && !opts.AllowEmpty && !rb.Options.KeepRedundantCommits {
					return SequenceOpResult{}, &EmptyContinuationError{
						Operation: OpRebase,
						CommitID:  rb.StoppedSHA,
						Reason:    "continuing stopped rebase step would create an empty commit",
					}
				}
				var parents []object.Commit
				if curTipID.IsSet() && (!rb.SquashOnto.IsSet() || curTipID != rb.SquashOnto) {
					co, oErr := w.objs.Object(ctx, curTipID)
					if oErr != nil {
						return SequenceOpResult{}, oErr
					}
					parents = append(parents, object.BindReader(co.(object.Commit), w.objs).(object.Commit))
				}
				if natSt.Merge != nil && len(natSt.Merge.Heads) > 0 {
					for _, mh := range natSt.Merge.Heads {
						mo, oErr := w.objs.Object(ctx, mh)
						if oErr != nil {
							return SequenceOpResult{}, oErr
						}
						peeled, pErr := revision.PeelToKind(ctx, object.BindReader(mo, w.objs), object.KindCommit)
						if pErr != nil {
							return SequenceOpResult{}, pErr
						}
						parents = append(parents, peeled.(object.Commit))
					}
				}
				authAct := opts.Author
				if authAct == nil && rb.StoppedSHA.IsSet() {
					if so, oErr := w.objs.Object(ctx, rb.StoppedSHA); oErr == nil {
						if sc, ok := so.(object.Commit); ok {
							if sa, aErr := object.BindReader(sc, w.objs).(object.Commit).Author(ctx); aErr == nil {
								authAct = &merge.Actor{Name: sa.Name, Email: sa.Email, When: &sa.When}
							}
						}
					}
				}
				msg := opts.Message
				prov := merge.ProvenanceMessage
				if msg == nil {
					if natSt.Merge != nil && len(natSt.Merge.Message) > 0 {
						msg = natSt.Merge.Message
						prov = merge.ProvenanceMerge
					} else if len(rb.Message) > 0 {
						msg = rb.Message
						prov = merge.ProvenanceCommit
					}
				}
				prepared, cErr := merge.PrepareCommit(ctx, w.objs, merge.PrepareCommitRequest{
					Format:            w.format,
					Tree:              builtTree,
					Parents:           parents,
					Author:            authAct,
					Committer:         opts.Committer,
					IdentityResolver:  opts.IdentityResolver,
					Clock:             opts.Clock,
					Signer:            opts.Signer,
					SignatureFormats:  slices.Clone(opts.SignatureFormats),
					ProgramPermission: opts.ProgramPermission,
					Message:           msg,
					Provenance:        prov,
					Hooks:             opts.Hooks,
					AllowEmpty:        true,
					Context:           merge.CommitContextRebasePick,
				})
				if cErr != nil {
					return SequenceOpResult{}, cErr
				}
				if err := w.objs.Persist(ctx, prepared.Commit); err != nil {
					return SequenceOpResult{}, err
				}
				persisted = append(persisted, builtTree.ID(), prepared.ID())
				if err := w.recordResolvedAndReleaseMergeRR(ctx, opts.ConflictRecorder, OpRebase, curIdx, opts.Filter, opts.LockWaitBound); err != nil {
					return SequenceOpResult{}, err
				}
				histMsg := merge.NormalizeHistoryMessage(fmt.Sprintf("rebase (continue): %s", formatOnelineSubject(prepared.FinalMessage)))
				if err := w.advanceHeadOrBranchLocked(ctx, reference.Name{}, true, curTipID, prepared.ID(), prepared.Committer, histMsg); err != nil {
					return SequenceOpResult{}, err
				}
				curTipID = prepared.ID()
				stTree, closer, _, oErr := w.openWritableState(ctx)
				if oErr == nil {
					if rb.StoppedSHA.IsSet() {
						rwList := append(slices.Clone(rb.RewrittenList), statefiles.RewrittenPair{OldID: rb.StoppedSHA, NewID: curTipID})
						_ = w.writeRebaseFixupTracking(ctx, stTree, rb.CurrentFixups, rb.RewrittenPending, rwList)
					}
					_ = statefiles.ConcludeMergeState(WithOwnUpdate(ctx, w), stTree, w.refs)
					_ = closer.Close()
				}
			}

			stTreeC, closerC, _, oErr := w.openWritableState(ctx)
			if oErr != nil {
				return SequenceOpResult{}, oErr
			}
			cErr := statefiles.ClearRebaseStoppedStep(WithOwnUpdate(ctx, w), stTreeC, w.refs)
			_ = closerC.Close()
			if cErr != nil {
				return SequenceOpResult{}, cErr
			}
		}

		seqOpts, sErr := restoreRebaseSequenceOptionsFromState(
			rb,
			opts.AllowEmpty,
			opts.Merge,
			opts.Author,
			opts.Committer,
			opts.IdentityResolver,
			opts.Clock,
			opts.Signer,
			opts.SignatureFormats,
			opts.ProgramPermission,
			opts.Hooks,
		)
		if sErr != nil {
			return SequenceOpResult{}, sErr
		}

		rbRes, rErr := w.executeRebaseLoopLocked(ctx, curTipID, max(1, rb.MsgNum), max(1, rb.End), rebaseLoopCfg{
			seqOpts:          seqOpts,
			execRunner:       opts.ExecRunner,
			filter:           opts.Filter,
			ignore:           opts.Ignore,
			readOnly:         opts.ReadOnly,
			pathValidator:    opts.PathValidator,
			conflictRecorder: opts.ConflictRecorder,
			autoUpdateRerere: opts.AutoUpdateRerere.Resolve(rb.Options.AllowRerereAutoUpdate),
			lockWaitBound:    opts.LockWaitBound,
		})
		return SequenceOpResult{
			Clean:          rbRes.Clean,
			Stopped:        rbRes.Stopped,
			StopReason:     rbRes.StopReason,
			StoppedCommit:  rbRes.StoppedCommit,
			TipCommitID:    rbRes.TipCommitID,
			CompletedSteps: rbRes.CompletedSteps,
			AutoMergeID:    rbRes.AutoMergeID,
			MergeMessage:   rbRes.MergeMessage,
			Conflicts:      rbRes.Conflicts,
			Notices:        rbRes.Notices,
			WrittenPaths:   rbRes.WrittenPaths,
			RemovedPaths:   rbRes.RemovedPaths,
			PersistedIDs:   append(persisted, rbRes.PersistedIDs...),
		}, rErr

	case OpAM:
		am := natSt.AM
		branch, detached, _, curTipID, curHeadTree, hErr := w.resolveHeadState(ctx)
		if hErr != nil {
			return SequenceOpResult{}, hErr
		}
		builtTree, bErr := curIdx.BuildTree(ctx, w.objs)
		if bErr != nil {
			return SequenceOpResult{}, bErr
		}
		var emptyTreeID object.ID
		if curHeadTree == nil {
			if emptyT, eErr := object.NewTree(ctx, w.format, nil); eErr == nil {
				emptyTreeID = emptyT.ID()
			}
		}
		if ((curHeadTree != nil && builtTree.ID() == curHeadTree.ID()) ||
			(curHeadTree == nil && emptyTreeID.IsSet() && builtTree.ID() == emptyTreeID)) && !opts.AllowEmpty {
			return SequenceOpResult{}, &EmptyContinuationError{
				Operation: OpAM,
				Reason:    "continuing stopped am patch would create an empty commit",
			}
		}

		var parents []object.Commit
		if curTipID.IsSet() {
			co, oErr := w.objs.Object(ctx, curTipID)
			if oErr != nil {
				return SequenceOpResult{}, oErr
			}
			parents = []object.Commit{object.BindReader(co.(object.Commit), w.objs).(object.Commit)}
		}

		var storedAuthor object.Identity
		if asAct := parseAuthorScriptActor(am.Author); asAct != nil {
			storedAuthor.Name = asAct.Name
			storedAuthor.Email = asAct.Email
			if asAct.When != nil {
				storedAuthor.When = *asAct.When
			}
		}
		authIdent, commIdent, idErr := resolveAMIdentities(
			ctx,
			storedAuthor,
			opts.Author,
			opts.Committer,
			opts.IdentityResolver,
			opts.Clock,
			opts.IgnoreDate,
			opts.CommitterDateIsAuthorDate,
		)
		if idErr != nil {
			return SequenceOpResult{}, idErr
		}

		var msgBytes []byte
		switch {
		case opts.Message != nil:
			msgBytes, _ = merge.CleanMessageBytes(opts.Message, merge.CleanupWhitespace, "")
			if am.Sign {
				msgBytes = merge.AppendSignoff(msgBytes, commIdent, "#")
			}
		case len(am.FinalCommit) > 0:
			msgBytes = bytes.Clone(am.FinalCommit)
		default:
			msgBytes, _ = merge.CleanMessageBytes(am.Msg, merge.CleanupWhitespace, "")
			if am.Sign {
				msgBytes = merge.AppendSignoff(msgBytes, commIdent, "#")
			}
		}

		targetRef := branch
		if detached {
			targetRef = reference.Name{}
		}
		hctx := merge.AMHookContext{
			Ordinal:      am.Next,
			StepPosition: max(0, am.Next-1),
			Author:       authIdent,
			Subject:      formatOnelineSubject(msgBytes),
			Tree:         builtTree.ID(),
			ParentID:     curTipID,
			Ref:          targetRef,
		}
		var stepHooks []merge.HookReport
		var postHooks []merge.HookReport

		if opts.AMHooks.PreApplypatch != nil {
			if opts.NoVerify || opts.AMHooks.SkipPreApplypatch {
				stepHooks = append(stepHooks, merge.HookReport{Role: merge.HookPreApplypatch, Skipped: true})
			} else {
				if ext, ok := opts.AMHooks.PreApplypatch.(merge.ExternalProgramHook); ok {
					if pErr := merge.CheckExternalProgramPermission(ctx, opts.ProgramPermission, ext, merge.HookPreApplypatch); pErr != nil {
						return SequenceOpResult{}, pErr
					}
				}
				preOut, preErr := opts.AMHooks.PreApplypatch.RunPreApplypatch(ctx, hctx)
				if preErr != nil {
					if errors.Is(preErr, context.Canceled) || errors.Is(preErr, context.DeadlineExceeded) || errors.Is(preErr, merge.ErrProgramRefused) || errors.Is(preErr, merge.ErrStorageFailure) {
						return SequenceOpResult{}, preErr
					}
					return SequenceOpResult{}, &merge.HookRefusedError{
						Role:           merge.HookPreApplypatch,
						MessageOrdinal: am.Next,
						Output:         bytes.Clone(preOut),
						Cause:          preErr,
					}
				}
				stepHooks = append(stepHooks, merge.HookReport{
					Role:   merge.HookPreApplypatch,
					Ran:    true,
					Output: bytes.Clone(preOut),
				})
			}
		} else if opts.AMHooks.SkipPreApplypatch {
			stepHooks = append(stepHooks, merge.HookReport{Role: merge.HookPreApplypatch, Skipped: true})
		}

		if opts.AMHooks.PostApplypatch != nil && !opts.AMHooks.SkipPostApplypatch {
			if ext, ok := opts.AMHooks.PostApplypatch.(merge.ExternalProgramHook); ok {
				if pErr := merge.CheckExternalProgramPermission(ctx, opts.ProgramPermission, ext, merge.HookPostApplypatch); pErr != nil {
					return SequenceOpResult{}, pErr
				}
			}
		}

		prepReq := merge.DefaultPrepareCommitRequest()
		prepReq.Format = w.format
		prepReq.Tree = builtTree
		prepReq.Parents = parents
		prepReq.Author = merge.ActorFromIdentity(authIdent)
		prepReq.Committer = merge.ActorFromIdentity(commIdent)
		prepReq.IdentityResolver = opts.IdentityResolver
		prepReq.Clock = opts.Clock
		prepReq.Signer = opts.Signer
		prepReq.SignatureFormats = slices.Clone(opts.SignatureFormats)
		prepReq.ProgramPermission = opts.ProgramPermission
		prepReq.Message = msgBytes
		prepReq.Provenance = merge.ProvenanceMessage
		prepReq.CleanupMode = merge.CleanupVerbatim
		prepReq.Signoff = false
		prepReq.Hooks = merge.CommitHooks{}
		prepReq.AllowEmpty = true
		prepReq.Context = merge.CommitContextOrdinary

		prepared, cErr := merge.PrepareCommit(ctx, w.objs, prepReq)
		if cErr != nil {
			return SequenceOpResult{}, cErr
		}
		if err := w.objs.Persist(ctx, prepared.Commit); err != nil {
			return SequenceOpResult{}, err
		}
		if err := w.recordResolvedAndReleaseMergeRR(ctx, opts.ConflictRecorder, OpAM, curIdx, opts.Filter, opts.LockWaitBound); err != nil {
			return SequenceOpResult{}, err
		}
		histMsg := formatAMHistoryMessage(prepared.FinalMessage, opts.ReflogAction, opts.ExplicitHistoryMessage)
		hctx.HistoryMessage = histMsg
		if err := w.advanceHeadOrBranchLocked(ctx, branch, detached, curTipID, prepared.ID(), prepared.Committer, histMsg); err != nil {
			return SequenceOpResult{}, err
		}
		curTipID = prepared.ID()
		persisted := []object.ID{builtTree.ID(), prepared.ID()}

		if opts.AMHooks.PostApplypatch != nil {
			if opts.AMHooks.SkipPostApplypatch {
				rep := merge.HookReport{Role: merge.HookPostApplypatch, Skipped: true}
				stepHooks = append(stepHooks, rep)
				postHooks = append(postHooks, rep)
			} else {
				postOut, postErr := opts.AMHooks.PostApplypatch.RunPostApplypatch(ctx, hctx, prepared.ID())
				rep := merge.HookReport{
					Role:   merge.HookPostApplypatch,
					Ran:    true,
					Output: bytes.Clone(postOut),
					Err:    postErr,
				}
				stepHooks = append(stepHooks, rep)
				postHooks = append(postHooks, rep)
			}
		} else if opts.AMHooks.SkipPostApplypatch {
			rep := merge.HookReport{Role: merge.HookPostApplypatch, Skipped: true}
			stepHooks = append(stepHooks, rep)
			postHooks = append(postHooks, rep)
		}

		resumedOutcome := AMStepOutcome{
			Ordinal:        am.Next,
			Disposition:    merge.DispositionRewritten,
			CommitID:       prepared.ID(),
			TreeID:         builtTree.ID(),
			HistoryMessage: histMsg,
			HookReports:    stepHooks,
		}

		stTree, closer, _, oErr := w.openWritableState(ctx)
		if oErr != nil {
			return SequenceOpResult{}, oErr
		}
		if am.Next >= am.Last {
			err = statefiles.ClearAMState(ctx, stTree)
			_ = closer.Close()
			if err != nil {
				return SequenceOpResult{}, err
			}
			w.coord.frameMu.Lock()
			w.coord.activeTransition = nil
			w.coord.sequenceImages = nil
			w.coord.sequenceStartIndex = nil
			w.coord.frameMu.Unlock()
			return SequenceOpResult{
				Clean:           true,
				TipCommitID:     curTipID,
				CompletedSteps:  []object.ID{curTipID},
				AMStepOutcomes:  []AMStepOutcome{resumedOutcome},
				PostHookReports: postHooks,
				PersistedIDs:    persisted,
			}, nil
		}
		err = statefiles.AdvanceAMState(WithOwnUpdate(ctx, w), stTree, w.refs, curTipID, am.Next+1, statefiles.WriteOptions{Format: w.format})
		_ = closer.Close()
		if err != nil {
			return SequenceOpResult{}, err
		}

		remItems, dErr := w.decodeQueuedAMMails(ctx, am, am.Next+1, opts.MailDecoder)
		if dErr != nil {
			return SequenceOpResult{
				TipCommitID:     curTipID,
				CompletedSteps:  []object.ID{curTipID},
				AMStepOutcomes:  []AMStepOutcome{resumedOutcome},
				PostHookReports: postHooks,
				PersistedIDs:    persisted,
			}, dErr
		}
		patchParseOpts := patch.DefaultParseOptions()
		patchApplyOpts := patch.DefaultApplyOptions()
		patchApplyOpts.GlobCompiler = opts.GlobCompiler
		restoreAMApplyOptTokens(am.ApplyOpt, &patchParseOpts, &patchApplyOpts)
		if am.ThreeWay {
			patchApplyOpts.ThreeWay.Policy = patch.ThreeWayFallbackAfterFailure
		}
		remKeep, _ := ParseAMKeepMode(am.Keep)
		remScissors, _ := ParseAMScissorsMode(am.Scissors)
		remQuotedCR, _ := ParseAMQuotedCRMode(am.QuotedCR)
		remPrep := prepReq
		remPrep.Author = opts.Author
		remPrep.Committer = opts.Committer
		remPrep.Signoff = am.Sign
		remPrep.ProgramPermission = opts.ProgramPermission
		amRes, aErr := w.executeAMLoopLocked(ctx, remItems, am.Next+1, curTipID, AMStartOptions{
			Quiet:                     am.Quiet,
			UTF8:                      am.UTF8,
			MessageID:                 am.MessageID,
			Keep:                      remKeep,
			Scissors:                  remScissors,
			QuotedCR:                  remQuotedCR,
			EmptyPolicy:               opts.EmptyPolicy,
			IgnoreDate:                opts.IgnoreDate,
			CommitterDateIsAuthorDate: opts.CommitterDateIsAuthorDate,
			NoVerify:                  opts.NoVerify,
			AMHooks:                   opts.AMHooks,
			MailDecoder:               opts.MailDecoder,
			ReflogAction:              opts.ReflogAction,
			ExplicitHistoryMessage:    opts.ExplicitHistoryMessage,
			Prepare:                   remPrep,
			PatchParse:                patchParseOpts,
			PatchApply:                patchApplyOpts,
			Merge:                     resolveAMMergeOptions(opts.Merge),
			Filter:                    opts.Filter,
			Ignore:                    opts.Ignore,
			ReadOnly:                  opts.ReadOnly,
			PathValidator:             opts.PathValidator,
			ConflictRecorder:          opts.ConflictRecorder,
			AutoUpdateRerere:          opt.ToggleOf(opts.AutoUpdateRerere.Resolve(am.RerereAutoUpdate)),
			LockWaitBound:             opts.LockWaitBound,
		})
		return SequenceOpResult{
			Clean:           amRes.Clean,
			Stopped:         amRes.Stopped,
			StopReason:      amRes.StopReason,
			StoppedPatch:    amRes.StoppedPatch,
			MergeMessage:    amRes.PendingMessage,
			Conflicts:       amRes.Conflicts,
			TipCommitID:     amRes.TipCommitID,
			CompletedSteps:  append([]object.ID{curTipID}, amRes.CompletedCommits...),
			AMStepOutcomes:  append([]AMStepOutcome{resumedOutcome}, amRes.StepOutcomes...),
			PostHookReports: append(postHooks, amRes.PostHookReports...),
			WrittenPaths:    amRes.WrittenPaths,
			RemovedPaths:    amRes.RemovedPaths,
			PersistedIDs:    append(persisted, amRes.PersistedIDs...),
		}, aErr

	default:
		return SequenceOpResult{}, &OperationPreconditionError{
			Operation:    op,
			Precondition: "continuable",
			Reason:       fmt.Sprintf("%s does not support Continue", op),
		}
	}
}

// Skip skips the currently stopped step of a `rebase`, `cherry-pick`, `revert`,
// or `am` sequence, resetting the index and tracked files to `HEAD`, clearing
// recorded conflict state when configured, and advancing the sequence cursor.
func (w *Worktree) Skip(ctx context.Context, opts SkipOptions) (SequenceOpResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.Skip is misuse")
	}
	if !opts.EmptyPolicy.Valid() {
		return SequenceOpResult{}, &InvalidOptionsError{Option: "EmptyPolicy", Value: opts.EmptyPolicy.String(), Reason: "invalid AMEmptyPolicy"}
	}
	if !opts.AutoUpdateRerere.Valid() {
		return SequenceOpResult{}, &InvalidOptionsError{Option: "AutoUpdateRerere", Value: opts.AutoUpdateRerere.String(), Reason: "invalid opt.Toggle"}
	}
	if err := merge.ValidateAMHooks(opts.AMHooks); err != nil {
		return SequenceOpResult{}, &InvalidOptionsError{Option: "AMHooks", Reason: err.Error(), Cause: err}
	}
	if fn, ok := opts.ProgramPermission.(merge.ProgramPermissionCheckerFunc); ok && fn == nil {
		return SequenceOpResult{}, &InvalidOptionsError{Option: "ProgramPermission", Reason: "nil ProgramPermissionCheckerFunc"}
	}
	if fn, ok := opts.IdentityResolver.(merge.IdentityResolverFunc); ok && fn == nil {
		return SequenceOpResult{}, &InvalidOptionsError{Option: "IdentityResolver", Reason: "nil IdentityResolverFunc"}
	}
	if fn, ok := opts.Signer.(signature.SignerFunc); ok && fn == nil {
		return SequenceOpResult{}, &InvalidOptionsError{Option: "Signer", Reason: "nil SignerFunc"}
	}
	if fn, ok := opts.MailDecoder.(AMMailDecoderFunc); ok && fn == nil {
		return SequenceOpResult{}, &InvalidOptionsError{Option: "MailDecoder", Reason: "nil AMMailDecoderFunc"}
	}
	if fn, ok := opts.GlobCompiler.(pattern.GlobCompilerFunc); ok && fn == nil {
		return SequenceOpResult{}, &InvalidOptionsError{Option: "GlobCompiler", Reason: "nil GlobCompilerFunc"}
	}
	if err := ctx.Err(); err != nil {
		return SequenceOpResult{}, err
	}

	unlockOp, err := w.acquireOpLock(ctx, opts.LockWaitBound)
	if err != nil {
		return SequenceOpResult{}, err
	}
	defer unlockOp()

	w.coord.frameMu.RLock()
	tr := w.coord.activeTransition.Clone()
	w.coord.frameMu.RUnlock()
	if tr != nil && tr.Phase != PhaseReady {
		return SequenceOpResult{}, &OperationNotReadyError{
			Operation: tr.Operation,
			Phase:     tr.Phase,
			Reason:    "pending transition requires recovery before skipping",
		}
	}
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return SequenceOpResult{}, err
	}

	natSt, hasWritable, err := w.readNativeState(ctx)
	if err != nil {
		return SequenceOpResult{}, err
	}
	if !hasWritable {
		return SequenceOpResult{}, w.requireWritableState(ctx)
	}
	op, err := selectActiveOperation(opts.Operation, natSt)
	if err != nil {
		return SequenceOpResult{}, err
	}
	if op != OpRebase && op != OpCherryPick && op != OpRevert && op != OpAM {
		return SequenceOpResult{}, &OperationPreconditionError{
			Operation:    op,
			Precondition: "skippable",
			Reason:       fmt.Sprintf("%s does not support Skip", op),
		}
	}

	branch, detached, _, curTipID, curHeadTree, err := w.resolveHeadState(ctx)
	if err != nil {
		return SequenceOpResult{}, err
	}

	resetTargetTree := curHeadTree
	var rewindParentID object.ID
	if op == OpRebase && natSt.Rebase != nil && natSt.Rebase.Amend.IsSet() && natSt.Rebase.Amend == curTipID {
		if co, oErr := w.objs.Object(ctx, curTipID); oErr == nil {
			tipC := object.BindReader(co.(object.Commit), w.objs).(object.Commit)
			if parents, pErr := tipC.Parents(ctx); pErr == nil && len(parents) > 0 {
				p0 := object.BindReader(parents[0], w.objs).(object.Commit)
				if pTree, tErr := p0.Tree(ctx); tErr == nil {
					resetTargetTree = pTree
					rewindParentID = p0.ID()
				}
			}
		}
	}

	// 1. Validate reset admission (`PlanCheckout`) before acquiring `MERGE_RR.lock`
	//    or clearing `rr-cache` preimages.
	resetPlan, err := w.PlanCheckout(ctx, CheckoutOptions{
		Mode:            CheckoutReset,
		TargetTree:      resetTargetTree,
		AllowInProgress: true,
		Filter:          opts.Filter,
		ReadOnly:        opts.ReadOnly,
		PathValidator:   opts.PathValidator,
		LockWaitBound:   opts.LockWaitBound,
	})
	if err != nil {
		return SequenceOpResult{}, err
	}
	if len(resetPlan.Conflicts) > 0 {
		return SequenceOpResult{}, &CheckoutConflictError{
			Conflicts: slices.Clone(resetPlan.Conflicts),
			Operation: op,
		}
	}

	// 2. Acquire `index.lock` and complete checkout preflight (`ctx.Err`,
	//    `StalePlanError`, and `promisor.Prefetch`) before `ClearConflicts`
	//    acquires `MERGE_RR.lock` or mutates `rr-cache`, and before installing
	//    `PhaseAbandoning`.
	var skipIdxLease index.Lease
	var skipCurSnap index.Snapshot
	curIdx := index.New(w.format)
	if w.indexStore != nil {
		skipIdxLease, err = w.indexStore.LockIndex(ctx, opts.LockWaitBound)
		if err != nil {
			return SequenceOpResult{}, err
		}
		defer func() {
			if skipIdxLease != nil {
				_ = skipIdxLease.Rollback()
			}
		}()
		skipCurSnap = skipIdxLease.Snapshot()
		if skipCurSnap.Index != nil {
			curIdx = skipCurSnap.Index.Clone()
		}
	}
	if err := w.preflightApplyCheckoutPlanLocked(ctx, resetPlan, skipCurSnap, ApplyPlanOptions{
		LockWaitBound: opts.LockWaitBound,
		preheldLease:  skipIdxLease,
	}); err != nil {
		return SequenceOpResult{}, err
	}

	effFl := w.effectiveFilter(opts.Filter)
	roRule := normReadOnlyRule(opts.ReadOnly)
	validator := normEntryValidator(opts.PathValidator)
	if validator == nil {
		validator = w.PathValidator()
	}
	var wsProps WorkspaceProperties
	if w.ws != nil {
		wsProps = w.ws.Properties()
	}
	skipBeforePaths := make(map[string]SavedPathState)
	skipAfterPaths := make(map[string]SavedPathState)
	skipAfterIdx := curIdx.Clone()
	for _, act := range resetPlan.Actions {
		if act.Action == ActionKeep {
			continue
		}
		if w.ws != nil {
			bp, bErr := w.captureSavedPathState(ctx, act.Path, effFl)
			if bErr != nil {
				return SequenceOpResult{}, bErr
			}
			skipBeforePaths[act.Path] = bp
			if act.Action == ActionRemove || act.SparseSkipped || !act.TargetPresent {
				skipAfterPaths[act.Path] = SavedPathState{Present: false}
			} else {
				ap, aErr := w.savedPathStateFromTreeEntry(ctx, StagedEntryView{
					Path: act.Path,
					Mode: act.TargetMode,
					ID:   act.TargetID,
				}, wsProps, roRule, effFl, validator)
				if aErr != nil {
					return SequenceOpResult{}, aErr
				}
				skipAfterPaths[act.Path] = ap
			}
		}
		_, _ = skipAfterIdx.Remove(act.Path)
		if act.TargetPresent {
			_, _ = skipAfterIdx.SetWithOptions(index.Entry{
				Path:  act.Path,
				Mode:  act.TargetMode,
				ID:    act.TargetID,
				Stage: index.StageMerged,
				Flags: index.Flags{SkipWorktree: act.SparseSkipped},
			}, index.SetOptions{ReplaceDirectoryFile: true})
		}
	}

	// 3. Only `rebase` and `am` skip invoke rerere clear; `cherry-pick` and
	//    `revert` skip withdraw `MERGE_RR` without deleting `rr-cache` preimages.
	var skipRRSess *mergeRRSession
	var skipRRRes ConflictRecordResult
	skipClearSelected := (op == OpRebase || op == OpAM) && opts.ConflictRecorder != nil
	if skipClearSelected {
		skipRRSess = w.newMergeRRSession(opts.LockWaitBound)
		defer skipRRSess.close()
		var rErr error
		skipRRRes, rErr = opts.ConflictRecorder.ClearConflicts(ctx, ConflictClearRequest{
			Operation:      op,
			LockWaitBound:  opts.LockWaitBound,
			AcquireMergeRR: skipRRSess.acquire,
		})
		if rErr != nil {
			return SequenceOpResult{}, rErr
		}
	}

	var skipBatches []reference.Batch
	targetHeadID := curTipID
	if rewindParentID.IsSet() {
		targetHeadID = rewindParentID
		skipBatches = append(skipBatches, w.buildHeadAdvanceBatch(reference.Name{}, true, curTipID, rewindParentID))
	}

	completeSkippedStep := func(cCtx context.Context) error {
		stTree, closer, _, oErr := w.openWritableState(cCtx)
		if oErr != nil {
			return oErr
		}
		var cErr error
		switch op {
		case OpCherryPick, OpRevert:
			act := statefiles.SequencerPick
			if op == OpRevert {
				act = statefiles.SequencerRevert
			}
			cErr = statefiles.ConcludeSequencerStep(WithOwnUpdate(cCtx, w), stTree, w.refs, act)
			if cErr == nil && natSt.Sequencer != nil && natSt.Sequencer.HasDir {
				if _, lErr := stTree.Lstat(cCtx, "sequencer/todo"); lErr == nil {
					cErr = statefiles.AdvanceSequencerState(cCtx, stTree, targetHeadID, statefiles.WriteOptions{Format: w.format})
				}
			}
		case OpRebase:
			_ = statefiles.ConcludeMergeState(WithOwnUpdate(cCtx, w), stTree, w.refs)
			cErr = statefiles.ClearRebaseStoppedStep(WithOwnUpdate(cCtx, w), stTree, w.refs)
		default: // OpAM
			am := natSt.AM
			if am.Next >= am.Last {
				cErr = statefiles.ClearAMState(cCtx, stTree)
			} else {
				cErr = statefiles.AdvanceAMState(WithOwnUpdate(cCtx, w), stTree, w.refs, targetHeadID, am.Next+1, statefiles.WriteOptions{Format: w.format})
			}
		}
		_ = closer.Close()
		if cErr != nil {
			return cErr
		}
		return nil
	}

	// Record recoverable control transition.
	w.coord.frameMu.Lock()
	priorSkipTr := w.coord.activeTransition.Clone()
	w.coord.activeTransition = &TransitionRecord{
		Operation:           op,
		Phase:               PhaseAbandoning,
		ExpectedHeadID:      curTipID,
		TargetHeadID:        targetHeadID,
		BeforeIndex:         curIdx.Clone(),
		AfterIndex:          skipAfterIdx,
		BeforePaths:         skipBeforePaths,
		AfterPaths:          skipAfterPaths,
		PendingBatches:      skipBatches,
		RerereClearSelected: skipClearSelected,
		HasMergeRR:          skipRRRes.HasMergeRR,
		MergeRRBytes:        bytes.Clone(skipRRRes.MergeRRBytes),
		clearRecorder:       opts.ConflictRecorder,
		completeHook:        completeSkippedStep,
	}
	w.coord.frameMu.Unlock()

	coRes, err := w.applyCheckoutPlanLocked(ctx, resetPlan, ApplyPlanOptions{
		LockWaitBound: opts.LockWaitBound,
		preheldLease:  skipIdxLease,
		preflightDone: true,
	})
	if err != nil {
		if !skipClearSelected && len(coRes.CompletedPaths) == 0 && !coRes.IndexUpdated && !errors.Is(err, ErrOutcomeUnknown) {
			w.coord.frameMu.Lock()
			w.coord.activeTransition = priorSkipTr
			w.coord.frameMu.Unlock()
		}
		return SequenceOpResult{}, err
	}
	skipIdxLease = nil

	if rewindParentID.IsSet() {
		actor := w.fallbackStashActor(merge.PrepareCommitRequest{Committer: opts.Committer})
		if err := w.advanceHeadOrBranchLocked(ctx, reference.Name{}, true, curTipID, rewindParentID, actor, "rebase (skip)"); err != nil {
			return SequenceOpResult{}, err
		}
		curTipID = rewindParentID
		w.coord.frameMu.Lock()
		if w.coord.activeTransition != nil {
			w.coord.activeTransition.AppliedBatchCount = len(skipBatches)
		}
		w.coord.frameMu.Unlock()
	}

	if skipRRSess != nil && skipRRRes.HasMergeRR {
		if mErr := skipRRSess.publish(ctx, skipRRRes.MergeRRBytes); mErr != nil {
			return SequenceOpResult{}, mErr
		}
		skipRRSess.close()
	} else if skipRRSess != nil {
		if mErr := skipRRSess.publish(ctx, nil); mErr != nil {
			return SequenceOpResult{}, mErr
		}
		skipRRSess.close()
	} else {
		if mErr := w.writeMergeRR(ctx, nil, opts.LockWaitBound); mErr != nil {
			return SequenceOpResult{}, mErr
		}
	}

	if err := completeSkippedStep(ctx); err != nil {
		return SequenceOpResult{}, err
	}

	w.coord.frameMu.Lock()
	w.coord.activeTransition = nil
	w.coord.frameMu.Unlock()

	switch op {
	case OpCherryPick, OpRevert:
		act := statefiles.SequencerPick
		seqKind := merge.SequenceCherryPick
		if op == OpRevert {
			act = statefiles.SequencerRevert
			seqKind = merge.SequenceRevert
		}

		natSt2, _, rErr := w.readNativeState(ctx)
		if rErr != nil {
			return SequenceOpResult{}, rErr
		}
		if natSt2.Sequencer == nil || !natSt2.Sequencer.HasDir || len(natSt2.Sequencer.Todo) == 0 {
			w.coord.frameMu.Lock()
			w.coord.activeTransition = nil
			w.coord.sequenceImages = nil
			w.coord.sequenceStartIndex = nil
			w.coord.frameMu.Unlock()
			return SequenceOpResult{
				Clean:        true,
				TipCommitID:  curTipID,
				WrittenPaths: coRes.WrittenPaths,
				RemovedPaths: coRes.RemovedPaths,
			}, nil
		}
		sheet, pErr := merge.ParseTodo(ctx, natSt2.Sequencer.Todo, merge.ParseTodoOptions{
			Kind:     seqKind,
			Resolver: merge.CommitResolverFunc(w.resolveRebaseTodoCommit),
		})
		if pErr != nil {
			return SequenceOpResult{}, pErr
		}
		cfg, cfgErr := restorePickOrRevertCfgFromState(
			act,
			natSt2.Sequencer.Opts,
			false,
			opts.Merge,
			opts.Author,
			opts.Committer,
			opts.IdentityResolver,
			opts.Clock,
			opts.Signer,
			opts.SignatureFormats,
			opts.ProgramPermission,
			opts.Hooks,
			opts.Filter,
			opts.Ignore,
			opts.ReadOnly,
			opts.PathValidator,
			opts.ConflictRecorder,
			opts.AutoUpdateRerere,
			opts.LockWaitBound,
		)
		if cfgErr != nil {
			return SequenceOpResult{}, cfgErr
		}
		out := SequenceOpResult{
			TipCommitID:  curTipID,
			WrittenPaths: coRes.WrittenPaths,
			RemovedPaths: coRes.RemovedPaths,
		}
		for idx, ins := range sheet.Instructions {
			stepRes, stopped, sErr := w.executeSinglePickOrRevertLocked(ctx, act, object.BindReader(ins.Commit, w.objs).(object.Commit), branch, detached, !out.TipCommitID.IsSet(), out.TipCommitID, true, cfg)
			if sErr != nil {
				return out, sErr
			}
			out.WrittenPaths = append(out.WrittenPaths, stepRes.WrittenPaths...)
			out.RemovedPaths = append(out.RemovedPaths, stepRes.RemovedPaths...)
			out.PersistedIDs = append(out.PersistedIDs, stepRes.PersistedIDs...)
			if stopped {
				out.Stopped = true
				out.StopReason = stepRes.StopReason
				out.StoppedCommit = ins.Commit.ID()
				out.AutoMergeID = stepRes.AutoMergeID
				out.MergeMessage = stepRes.MergeMessage
				out.Conflicts = stepRes.Conflicts
				return out, nil
			}
			out.TipCommitID = stepRes.TipCommitID
			out.CompletedSteps = append(out.CompletedSteps, ins.Commit.ID())
			stTree2, closer2, _, oErr := w.openWritableState(ctx)
			if oErr != nil {
				return out, oErr
			}
			if idx == len(sheet.Instructions)-1 {
				err = statefiles.ClearSequencerState(WithOwnUpdate(ctx, w), stTree2, w.refs)
			} else {
				err = statefiles.AdvanceSequencerState(ctx, stTree2, out.TipCommitID, statefiles.WriteOptions{Format: w.format})
			}
			_ = closer2.Close()
			if err != nil {
				return out, err
			}
		}
		w.coord.frameMu.Lock()
		w.coord.sequenceImages = nil
		w.coord.sequenceStartIndex = nil
		w.coord.frameMu.Unlock()
		out.Clean = true
		return out, nil

	case OpRebase:
		rb := natSt.Rebase
		seqOpts, sErr := restoreRebaseSequenceOptionsFromState(
			rb,
			false,
			opts.Merge,
			opts.Author,
			opts.Committer,
			opts.IdentityResolver,
			opts.Clock,
			opts.Signer,
			opts.SignatureFormats,
			opts.ProgramPermission,
			opts.Hooks,
		)
		if sErr != nil {
			return SequenceOpResult{}, sErr
		}
		rbRes, rErr := w.executeRebaseLoopLocked(ctx, curTipID, max(1, rb.MsgNum), max(1, rb.End), rebaseLoopCfg{
			seqOpts:          seqOpts,
			execRunner:       opts.ExecRunner,
			filter:           opts.Filter,
			ignore:           opts.Ignore,
			readOnly:         opts.ReadOnly,
			pathValidator:    opts.PathValidator,
			conflictRecorder: opts.ConflictRecorder,
			autoUpdateRerere: opts.AutoUpdateRerere.Resolve(rb.Options.AllowRerereAutoUpdate),
			lockWaitBound:    opts.LockWaitBound,
		})
		return SequenceOpResult{
			Clean:          rbRes.Clean,
			Stopped:        rbRes.Stopped,
			StopReason:     rbRes.StopReason,
			StoppedCommit:  rbRes.StoppedCommit,
			TipCommitID:    rbRes.TipCommitID,
			CompletedSteps: rbRes.CompletedSteps,
			AutoMergeID:    rbRes.AutoMergeID,
			MergeMessage:   rbRes.MergeMessage,
			Conflicts:      rbRes.Conflicts,
			Notices:        rbRes.Notices,
			WrittenPaths:   append(slices.Clone(coRes.WrittenPaths), rbRes.WrittenPaths...),
			RemovedPaths:   append(slices.Clone(coRes.RemovedPaths), rbRes.RemovedPaths...),
			PersistedIDs:   rbRes.PersistedIDs,
		}, rErr

	default: // OpAM
		am := natSt.AM
		skippedOutcome := AMStepOutcome{
			Ordinal:     am.Next,
			Disposition: merge.DispositionEmptyDropped,
		}
		if am.Next >= am.Last {
			w.coord.frameMu.Lock()
			w.coord.sequenceImages = nil
			w.coord.sequenceStartIndex = nil
			w.coord.frameMu.Unlock()
			return SequenceOpResult{
				Clean:          true,
				TipCommitID:    curTipID,
				AMStepOutcomes: []AMStepOutcome{skippedOutcome},
				WrittenPaths:   coRes.WrittenPaths,
				RemovedPaths:   coRes.RemovedPaths,
			}, nil
		}
		remItems, dErr := w.decodeQueuedAMMails(ctx, am, am.Next+1, opts.MailDecoder)
		if dErr != nil {
			return SequenceOpResult{
				TipCommitID:    curTipID,
				AMStepOutcomes: []AMStepOutcome{skippedOutcome},
				WrittenPaths:   coRes.WrittenPaths,
				RemovedPaths:   coRes.RemovedPaths,
			}, dErr
		}
		patchParseOpts := patch.DefaultParseOptions()
		patchApplyOpts := patch.DefaultApplyOptions()
		patchApplyOpts.GlobCompiler = opts.GlobCompiler
		restoreAMApplyOptTokens(am.ApplyOpt, &patchParseOpts, &patchApplyOpts)
		if am.ThreeWay {
			patchApplyOpts.ThreeWay.Policy = patch.ThreeWayFallbackAfterFailure
		}
		remKeep, _ := ParseAMKeepMode(am.Keep)
		remScissors, _ := ParseAMScissorsMode(am.Scissors)
		remQuotedCR, _ := ParseAMQuotedCRMode(am.QuotedCR)
		amRes, aErr := w.executeAMLoopLocked(ctx, remItems, am.Next+1, curTipID, AMStartOptions{
			Quiet:                     am.Quiet,
			UTF8:                      am.UTF8,
			MessageID:                 am.MessageID,
			Keep:                      remKeep,
			Scissors:                  remScissors,
			QuotedCR:                  remQuotedCR,
			EmptyPolicy:               opts.EmptyPolicy,
			IgnoreDate:                opts.IgnoreDate,
			CommitterDateIsAuthorDate: opts.CommitterDateIsAuthorDate,
			NoVerify:                  opts.NoVerify,
			AMHooks:                   opts.AMHooks,
			MailDecoder:               opts.MailDecoder,
			ReflogAction:              opts.ReflogAction,
			ExplicitHistoryMessage:    opts.ExplicitHistoryMessage,
			Prepare: merge.PrepareCommitRequest{
				Author:            opts.Author,
				Committer:         opts.Committer,
				IdentityResolver:  opts.IdentityResolver,
				Clock:             opts.Clock,
				Signer:            opts.Signer,
				SignatureFormats:  slices.Clone(opts.SignatureFormats),
				Hooks:             opts.Hooks,
				Signoff:           am.Sign,
				ProgramPermission: opts.ProgramPermission,
			},
			PatchParse:       patchParseOpts,
			PatchApply:       patchApplyOpts,
			Merge:            resolveAMMergeOptions(opts.Merge),
			Filter:           opts.Filter,
			Ignore:           opts.Ignore,
			ReadOnly:         opts.ReadOnly,
			PathValidator:    opts.PathValidator,
			ConflictRecorder: opts.ConflictRecorder,
			AutoUpdateRerere: opt.ToggleOf(opts.AutoUpdateRerere.Resolve(am.RerereAutoUpdate)),
			LockWaitBound:    opts.LockWaitBound,
		})
		return SequenceOpResult{
			Clean:           amRes.Clean,
			Stopped:         amRes.Stopped,
			StopReason:      amRes.StopReason,
			StoppedPatch:    amRes.StoppedPatch,
			MergeMessage:    amRes.PendingMessage,
			Conflicts:       amRes.Conflicts,
			TipCommitID:     amRes.TipCommitID,
			CompletedSteps:  amRes.CompletedCommits,
			AMStepOutcomes:  append([]AMStepOutcome{skippedOutcome}, amRes.StepOutcomes...),
			PostHookReports: amRes.PostHookReports,
			WrittenPaths:    append(slices.Clone(coRes.WrittenPaths), amRes.WrittenPaths...),
			RemovedPaths:    append(slices.Clone(coRes.RemovedPaths), amRes.RemovedPaths...),
			PersistedIDs:    amRes.PersistedIDs,
		}, aErr
	}
}

func (w *Worktree) decodeQueuedAMMails(
	ctx context.Context,
	am *statefiles.AMState,
	startPatch int,
	decoder AMMailDecoder,
) ([]AMMailItem, error) {
	if am == nil || am.Last <= 0 {
		return nil, nil
	}
	useDecoder := decoder != nil
	if fn, ok := decoder.(AMMailDecoderFunc); ok && fn == nil {
		useDecoder = false
	}
	items := make([]AMMailItem, am.Last)
	keepMode, _ := ParseAMKeepMode(am.Keep)
	scissorsMode, _ := ParseAMScissorsMode(am.Scissors)
	quotedCRMode, _ := ParseAMQuotedCRMode(am.QuotedCR)
	for n := 1; n <= am.Last; n++ {
		if n < startPatch {
			items[n-1] = AMMailItem{RawMail: bytes.Clone(am.Mails[n])}
			continue
		}
		if useDecoder {
			item, err := decoder.DecodeAMMail(ctx, AMMailDecodeRequest{
				Ordinal:   n,
				RawMail:   bytes.Clone(am.Mails[n]),
				Keep:      keepMode,
				Scissors:  scissorsMode,
				QuotedCR:  quotedCRMode,
				UTF8:      toggleFromBoolState(am.UTF8, am.HasUTF8),
				MessageID: am.MessageID,
			})
			if err != nil {
				return nil, err
			}
			items[n-1] = item
		} else {
			items[n-1] = decodeAMMailItem(am.Mails[n], keepMode, w.format, object.Identity{})
		}
	}
	return items, nil
}

// Abort abandons an active `merge`, `rebase`, `cherry-pick`, `revert`, `am`,
// `notes-merge`, or `stash-apply` operation using saved-image restoration when
// a library frame covers the operation (and NativeStyle is false) or native
// operation-specific abandonment otherwise.
func (w *Worktree) Abort(ctx context.Context, opts AbortOptions) error {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.Abort is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if opts.Operation == OpStashApply {
		return w.AbandonStash(ctx, opts.LockWaitBound)
	}
	if opts.Operation == OpNotesMerge {
		return w.NotesMergeAbort(ctx, NotesMergeAbortOptions{LockWaitBound: opts.LockWaitBound})
	}

	unlockOp, err := w.acquireOpLock(ctx, opts.LockWaitBound)
	if err != nil {
		return err
	}
	defer unlockOp()

	w.coord.frameMu.RLock()
	tr := w.coord.activeTransition.Clone()
	seqImgs := make(map[string]SavedPathState, len(w.coord.sequenceImages))
	for k, v := range w.coord.sequenceImages {
		seqImgs[k] = v.Clone()
	}
	var seqStartIdx *index.Index
	if w.coord.sequenceStartIndex != nil {
		seqStartIdx = w.coord.sequenceStartIndex.Clone()
	}
	w.coord.frameMu.RUnlock()

	if tr != nil && tr.Phase != PhaseReady {
		return &OperationNotReadyError{
			Operation: tr.Operation,
			Phase:     tr.Phase,
			Reason:    "pending transition requires Recover before Abort",
		}
	}
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return err
	}

	natSt, hasWritable, err := w.readNativeState(ctx)
	if err != nil {
		return err
	}
	if !hasWritable {
		return w.requireWritableState(ctx)
	}
	op, err := selectActiveOperation(opts.Operation, natSt)
	if err != nil {
		return err
	}
	if op == OpNotesMerge {
		unlockOp()
		return w.NotesMergeAbort(ctx, NotesMergeAbortOptions{LockWaitBound: opts.LockWaitBound})
	}
	isSequenceOp := op == OpRebase || op == OpCherryPick || op == OpRevert || op == OpAM
	if !isSequenceOp {
		seqImgs = nil
		seqStartIdx = nil
	}

	branch, detached, _, curHeadID, _, err := w.resolveHeadState(ctx)
	if err != nil {
		return err
	}

	// Check native progress beyond retained ready frame.
	hasLibraryFrame := tr != nil && tr.Operation == op && tr.Phase == PhaseReady
	if hasLibraryFrame && !opts.NativeStyle {
		observedStep := ""
		switch op {
		case OpCherryPick:
			observedStep = natSt.CherryPickHead.String()
		case OpRevert:
			observedStep = natSt.RevertHead.String()
		case OpRebase:
			if natSt.Rebase != nil {
				observedStep = natSt.Rebase.StoppedSHA.String()
			}
		}
		if tr.ExpectedHeadID.IsSet() && curHeadID != tr.ExpectedHeadID ||
			(tr.LastReadyMarker != "" && observedStep != "" && observedStep != tr.LastReadyMarker) {
			return &NativeProgressError{
				Operation:     op,
				LastReadyStep: tr.LastReadyMarker,
				ObservedState: curHeadID.String(),
				Reason:        "native Git progressed past the retained recovery frame; pass NativeStyle: true for native-style abort",
			}
		}
	}

	// Determine target reset commit & branch per operation.
	var resetCommitID object.ID
	var restoreBranch reference.Name
	var autostashID object.ID

	switch op {
	case OpMerge:
		if natSt.Merge != nil {
			autostashID = natSt.Merge.AutoStash
			if natSt.Merge.OrigHead.IsSet() {
				resetCommitID = natSt.Merge.OrigHead
			}
		}
		if !resetCommitID.IsSet() {
			resetCommitID = curHeadID
		}

	case OpRebase:
		if natSt.Rebase == nil || !natSt.Rebase.OrigHead.IsSet() {
			return &OperationPreconditionError{
				Operation:    OpRebase,
				Precondition: "orig-head",
				Reason:       "rebase state is missing orig-head",
			}
		}
		resetCommitID = natSt.Rebase.OrigHead
		autostashID = natSt.Rebase.AutoStash
		if !natSt.Rebase.DetachedHead && strings.HasPrefix(natSt.Rebase.HeadName, "refs/") {
			restoreBranch = reference.MustNewName(natSt.Rebase.HeadName)
		}

	case OpCherryPick, OpRevert:
		if natSt.Sequencer != nil && natSt.Sequencer.HasDir {
			if natSt.Sequencer.HasAbortSafety && natSt.Sequencer.AbortSafety.IsSet() && natSt.Sequencer.AbortSafety != curHeadID {
				return &OperationPreconditionError{
					Operation:    op,
					Precondition: "abort-safety",
					Reason:       "HEAD moved since sequence stopped; refusing to roll back past new commits",
				}
			}
			resetCommitID = natSt.Sequencer.Head
		} else {
			resetCommitID = curHeadID
		}

	case OpAM:
		if natSt.AM == nil {
			return &OperationPreconditionError{Operation: OpAM, Precondition: "rebase-apply", Reason: "no am session is in progress"}
		}
		if natSt.AM.DirtyIndex {
			stTree, closer, _, oErr := w.openWritableState(ctx)
			if oErr != nil {
				return oErr
			}
			cErr := statefiles.ClearAMState(ctx, stTree)
			_ = closer.Close()
			if cErr != nil {
				return cErr
			}
			w.coord.frameMu.Lock()
			w.coord.activeTransition = nil
			w.coord.sequenceImages = nil
			w.coord.sequenceStartIndex = nil
			w.coord.frameMu.Unlock()
			return nil
		}
		if natSt.AM.AbortSafety.IsSet() && natSt.AM.AbortSafety != curHeadID {
			return &OperationPreconditionError{
				Operation:    OpAM,
				Precondition: "abort-safety",
				Reason:       "HEAD moved since am stopped; refusing to roll back past new commits",
			}
		}
		resetCommitID = natSt.OrigHead
	}

	var resetTree object.Tree
	if resetCommitID.IsSet() && !resetCommitID.IsNull() {
		ro, oErr := w.objs.Object(ctx, resetCommitID)
		if oErr != nil {
			return oErr
		}
		rc := object.BindReader(ro.(object.Commit), w.objs).(object.Commit)
		resetTree, err = rc.Tree(ctx)
		if err != nil {
			return err
		}
	}

	idxSnap, curIdx, err := w.readCurrentIndexSnapshot(ctx)
	if err != nil {
		return err
	}

	var resetFlat []StagedEntryView
	if resetTree != nil {
		if err := collectFlatTreeEntries(ctx, w.objs, resetTree, "", nil, &resetFlat); err != nil {
			return err
		}
	}
	resetEntries := make(map[string]StagedEntryView, len(resetFlat))
	for _, e := range resetFlat {
		resetEntries[e.Path] = e
	}

	// Merge-reset overwrite checks: Applies to `OpMerge`, `OpCherryPick`,
	// `OpRevert`, and saved-image `OpRebase` (whereas native-style `OpRebase`
	// performs a hard reset!).
	hardReset := op == OpRebase && (opts.NativeStyle || !hasLibraryFrame)
	effFl := w.effectiveFilter(opts.Filter)

	if !hardReset && w.ws != nil {
		var refusedPaths []string
		// 1. Check stage-0 entries where curIdx differs from resetTree: unstaged edits must not be overwritten!
		for _, ie := range curIdx.Entries() {
			if ie.Stage != index.StageMerged || ie.Flags.SkipWorktree {
				continue
			}
			te, inTarget := resetEntries[ie.Path]
			sameAsReset := inTarget && te.Mode == ie.Mode && te.ID == ie.ID && !ie.Flags.IntentToAdd
			if !sameAsReset {
				clean, cErr := w.isWorkspacePathCleanToIndex(ctx, ie, effFl)
				if cErr != nil {
					return cErr
				}
				if !clean {
					refusedPaths = append(refusedPaths, ie.Path)
				}
			}
		}
		// 2. Check untracked files obstructing target paths not currently tracked in
		// curIdx!
		curTracked := make(map[string]bool, len(curIdx.Entries()))
		for _, ie := range curIdx.Entries() {
			curTracked[ie.Path] = true
		}
		for p := range resetEntries {
			if curTracked[p] {
				continue
			}
			if info, lErr := w.ws.Lstat(ctx, p); lErr == nil && info.Kind != KindDirectory {
				refusedPaths = append(refusedPaths, p)
			}
		}
		if hasLibraryFrame {
			for p, ps := range tr.BeforePaths {
				if ps.Present && !curTracked[p] {
					if info, lErr := w.ws.Lstat(ctx, p); lErr == nil && info.Kind != KindDirectory {
						refusedPaths = append(refusedPaths, p)
					}
				}
			}
			for p, ps := range seqImgs {
				if ps.Present && !curTracked[p] {
					if info, lErr := w.ws.Lstat(ctx, p); lErr == nil && info.Kind != KindDirectory {
						refusedPaths = append(refusedPaths, p)
					}
				}
			}
		}
		if len(refusedPaths) > 0 {
			slices.Sort(refusedPaths)
			return &MergeAbandonmentRefusedError{
				Operation: op,
				Paths:     slices.Compact(refusedPaths),
				Reason:    "unstaged changes or untracked files would be overwritten by abort",
			}
		}
	}

	actor := w.fallbackStashActor(merge.PrepareCommitRequest{})
	headRef := w.effectiveHeadRef()

	var abortBatches []reference.Batch
	if !restoreBranch.IsZero() {
		branchOldExp := reference.ExpectAny()
		if natSt.Rebase != nil && natSt.Rebase.OrigHead.IsSet() {
			branchOldExp = reference.ExpectID(natSt.Rebase.OrigHead)
		}
		headOldExp := reference.ExpectAny()
		if curHeadID.IsSet() {
			headOldExp = reference.ExpectID(curHeadID)
		}
		abortBatches = append(abortBatches, reference.Batch{
			Updates: []reference.Update{
				{
					Name: restoreBranch,
					Old:  branchOldExp,
					New:  reference.SetDirect(resetCommitID),
				},
				{
					Name:    headRef,
					Old:     headOldExp,
					New:     reference.SetSymbolic(restoreBranch),
					NoDeref: true,
				},
			},
		})
	} else if resetCommitID != curHeadID {
		if !resetCommitID.IsSet() || resetCommitID.IsNull() {
			if !detached && !branch.IsZero() {
				oldExp := reference.ExpectAny()
				if curHeadID.IsSet() {
					oldExp = reference.ExpectID(curHeadID)
				}
				abortBatches = append(abortBatches, reference.Batch{
					Updates: []reference.Update{{
						Name: branch,
						Old:  oldExp,
						New:  reference.Delete(),
					}},
				})
			}
		} else {
			abortBatches = append(abortBatches, w.buildHeadAdvanceBatch(branch, detached, curHeadID, resetCommitID))
		}
	}

	var combinedBefore map[string]SavedPathState
	var abortBeforePaths map[string]SavedPathState
	var savedTargetIdx *index.Index
	var wsProps WorkspaceProperties
	if w.ws != nil {
		wsProps = w.ws.Properties()
	}
	roRule := normReadOnlyRule(opts.ReadOnly)
	validator := normEntryValidator(opts.PathValidator)
	if validator == nil {
		validator = w.PathValidator()
	}

	if hasLibraryFrame && !opts.NativeStyle {
		// Saved-image restoration: merge `seqImgs` (earliest before-states) +
		// `tr.BeforePaths`, plus reset stage-0 paths where `curIdx` differs from
		// `resetTree`.
		combinedBefore = make(map[string]SavedPathState, len(seqImgs)+len(tr.BeforePaths))
		for k, v := range tr.BeforePaths {
			combinedBefore[k] = v.Clone()
		}
		for k, v := range seqImgs {
			combinedBefore[k] = v.Clone()
		}
		for _, ie := range curIdx.Entries() {
			if ie.Stage != index.StageMerged || ie.Flags.SkipWorktree {
				continue
			}
			te, inTarget := resetEntries[ie.Path]
			if !inTarget {
				if _, exists := combinedBefore[ie.Path]; !exists {
					combinedBefore[ie.Path] = SavedPathState{Present: false}
				}
			} else if te.Mode != ie.Mode || te.ID != ie.ID {
				if _, exists := combinedBefore[ie.Path]; !exists {
					ps, pErr := w.savedPathStateFromTreeEntry(ctx, te, wsProps, roRule, effFl, validator)
					if pErr != nil {
						return pErr
					}
					combinedBefore[ie.Path] = ps
				}
			}
		}
		for p, te := range resetEntries {
			if _, exists := combinedBefore[p]; exists {
				continue
			}
			if ie, ok := curIdx.Entry(p); ok && (ie.Flags.SkipWorktree || (ie.Mode == te.Mode && ie.ID == te.ID && !curIdx.IsPathConflicted(p))) {
				continue
			}
			ps, pErr := w.savedPathStateFromTreeEntry(ctx, te, wsProps, roRule, effFl, validator)
			if pErr != nil {
				return pErr
			}
			combinedBefore[p] = ps
		}
		if w.ws != nil {
			abortBeforePaths = make(map[string]SavedPathState, len(combinedBefore))
			for p := range combinedBefore {
				ps, sErr := captureWorkspacePathStateFromWS(ctx, w.ws, w.format, p, effFl)
				if sErr != nil {
					return sErr
				}
				abortBeforePaths[p] = ps
			}
		}
		switch {
		case seqStartIdx != nil:
			savedTargetIdx = seqStartIdx.Clone()
		case tr.BeforeIndex != nil:
			savedTargetIdx = tr.BeforeIndex.Clone()
		default:
			var bErr error
			savedTargetIdx, bErr = buildIndexFromFlatTree(w.format, resetEntries, nil, ctx)
			if bErr != nil {
				return bErr
			}
		}
	} else {
		var bErr error
		savedTargetIdx, bErr = buildIndexFromFlatTree(w.format, resetEntries, nil, ctx)
		if bErr != nil {
			return bErr
		}
		if hardReset {
			for _, ie := range curIdx.Entries() {
				if ie.Stage == index.StageMerged && ie.Flags.SkipWorktree {
					if te, ok := savedTargetIdx.Entry(ie.Path); ok {
						te.Flags.SkipWorktree = true
						_ = savedTargetIdx.Set(te)
					}
				}
			}
			combinedBefore = make(map[string]SavedPathState, len(curIdx.Entries())+len(resetEntries))
			for _, ie := range curIdx.Entries() {
				if ie.Flags.SkipWorktree {
					continue
				}
				if _, keep := resetEntries[ie.Path]; !keep {
					combinedBefore[ie.Path] = SavedPathState{Present: false}
				}
			}
			for p, te := range resetEntries {
				if ie, ok := curIdx.Entry(p); ok && ie.Flags.SkipWorktree {
					continue
				}
				ps, pErr := w.savedPathStateFromTreeEntry(ctx, te, wsProps, roRule, effFl, validator)
				if pErr != nil {
					return pErr
				}
				combinedBefore[p] = ps
			}
		} else {
			curStage0 := make(map[string]index.Entry, len(curIdx.Entries()))
			unmergedPaths := make(map[string]bool)
			for _, ie := range curIdx.Entries() {
				if ie.Stage.IsConflict() {
					unmergedPaths[ie.Path] = true
				} else {
					curStage0[ie.Path] = ie
				}
			}
			combinedBefore = make(map[string]SavedPathState)
			for p := range curStage0 {
				if _, keep := resetEntries[p]; !keep {
					combinedBefore[p] = SavedPathState{Present: false}
				}
			}
			for p := range unmergedPaths {
				if _, keep := resetEntries[p]; !keep {
					combinedBefore[p] = SavedPathState{Present: false}
				}
			}
			for p, te := range resetEntries {
				ie, hadStage0 := curStage0[p]
				needWrite := unmergedPaths[p] || !hadStage0 || ie.Mode != te.Mode || ie.ID != te.ID
				if !needWrite {
					continue
				}
				ps, pErr := w.savedPathStateFromTreeEntry(ctx, te, wsProps, roRule, effFl, validator)
				if pErr != nil {
					return pErr
				}
				combinedBefore[p] = ps
			}
		}
		if w.ws != nil && len(combinedBefore) > 0 {
			abortBeforePaths = make(map[string]SavedPathState, len(combinedBefore))
			for p := range combinedBefore {
				ps, sErr := captureWorkspacePathStateFromWS(ctx, w.ws, w.format, p, effFl)
				if sErr != nil {
					return sErr
				}
				abortBeforePaths[p] = ps
			}
		}
	}

	// Acquire `index.lock` BEFORE `ClearConflicts` acquires `MERGE_RR.lock` to
	// preserve `opLock` -> `index.lock` -> `MERGE_RR.lock` ->
	// `rr-cache/<hex>.lock`.
	var abortIdxLease index.Lease
	if w.indexStore != nil && savedTargetIdx != nil {
		var lErr error
		abortIdxLease, lErr = w.indexStore.LockIndex(ctx, opts.LockWaitBound)
		if lErr != nil {
			return lErr
		}
		defer func() {
			if abortIdxLease != nil {
				_ = abortIdxLease.Rollback()
			}
		}()
		if !index.SnapshotEqualValue(abortIdxLease.Snapshot(), idxSnap) {
			return &index.ReplacedError{Reason: "index changed before abort"}
		}
	}

	// Only `rebase` and `am` abandonment invoke rerere clear; `merge`,
	// `cherry-pick`, and `revert` abort withdraw `MERGE_RR` alone without deleting
	// `rr-cache` preimages!
	var abortRRSess *mergeRRSession
	var abortRRRes ConflictRecordResult
	clearSelected := (op == OpRebase || op == OpAM) && opts.ConflictRecorder != nil
	if clearSelected {
		abortRRSess = w.newMergeRRSession(opts.LockWaitBound)
		defer abortRRSess.close()
		var rErr error
		abortRRRes, rErr = opts.ConflictRecorder.ClearConflicts(ctx, ConflictClearRequest{
			Operation:      op,
			LockWaitBound:  opts.LockWaitBound,
			AcquireMergeRR: abortRRSess.acquire,
		})
		if rErr != nil {
			return rErr
		}
	}

	clearAbortedState := func(cCtx context.Context) error {
		stTree, closer, _, oErr := w.openWritableState(cCtx)
		if oErr != nil {
			return oErr
		}
		var cErr error
		switch op {
		case OpMerge:
			cErr = statefiles.ClearMergeState(WithOwnUpdate(cCtx, w), stTree, w.refs, true)
		case OpRebase:
			cErr = statefiles.ClearRebaseState(WithOwnUpdate(cCtx, w), stTree, w.refs, true)
		case OpCherryPick, OpRevert:
			if natSt.Sequencer != nil && natSt.Sequencer.HasDir {
				cErr = statefiles.ClearSequencerState(WithOwnUpdate(cCtx, w), stTree, w.refs)
			} else {
				act := statefiles.SequencerPick
				if op == OpRevert {
					act = statefiles.SequencerRevert
				}
				cErr = statefiles.ConcludeSequencerStep(WithOwnUpdate(cCtx, w), stTree, w.refs, act)
			}
		case OpAM:
			cErr = statefiles.ClearAMState(cCtx, stTree)
		}
		_ = closer.Close()
		if cErr != nil {
			return cErr
		}
		w.coord.frameMu.Lock()
		if op == OpRebase || op == OpCherryPick || op == OpRevert || op == OpAM {
			w.coord.sequenceImages = nil
			w.coord.sequenceStartIndex = nil
		}
		w.coord.frameMu.Unlock()
		return nil
	}

	// Record `PhaseAbandoning` transition intent.
	w.coord.frameMu.Lock()
	w.coord.activeTransition = &TransitionRecord{
		Operation:           op,
		Phase:               PhaseAbandoning,
		ExpectedHeadID:      curHeadID,
		TargetHeadID:        resetCommitID,
		BeforeIndex:         curIdx.Clone(),
		AfterIndex:          savedTargetIdx.Clone(),
		BeforePaths:         abortBeforePaths,
		AfterPaths:          combinedBefore,
		PendingBatches:      abortBatches,
		RerereClearSelected: clearSelected,
		HasMergeRR:          abortRRRes.HasMergeRR,
		MergeRRBytes:        bytes.Clone(abortRRRes.MergeRRBytes),
		clearRecorder:       opts.ConflictRecorder,
		completeHook:        clearAbortedState,
	}
	w.coord.frameMu.Unlock()

	if w.ws != nil && len(combinedBefore) > 0 {
		if err := w.restoreSavedPathStates(ctx, combinedBefore); err != nil {
			return err
		}
	}
	if w.indexStore != nil && savedTargetIdx != nil {
		installIdx := savedTargetIdx.Clone()
		if (!hasLibraryFrame || opts.NativeStyle) && w.ws != nil {
			for _, ie := range installIdx.Entries() {
				if ie.Stage != index.StageMerged || ie.Flags.SkipWorktree {
					continue
				}
				if info, lErr := w.ws.Lstat(ctx, ie.Path); lErr == nil && (info.Stat.MTimeNsec != 0 || info.Stat.MTimeSec != 0 || info.Size != 0) {
					ie.Stat = index.StatFromObserved(info.Stat)
					_ = installIdx.Set(ie)
				}
			}
		}
		if _, err := abortIdxLease.Commit(ctx, installIdx); err != nil {
			return err
		}
		abortIdxLease = nil
	}

	// Move HEAD / reattach branch when resetCommitID differs or rebase restores branch.
	for i, b := range abortBatches {
		histMsg := fmt.Sprintf("%s (abort): updating HEAD", op)
		if !restoreBranch.IsZero() {
			histMsg = "rebase (abort): returning to " + restoreBranch.String()
		}
		updCtx := reflog.WithLogMetadata(WithOwnUpdate(ctx, w), actor, merge.NormalizeHistoryMessage(histMsg))
		if _, err := w.refs.Update(updCtx, b); err != nil {
			return err
		}
		w.coord.frameMu.Lock()
		if w.coord.activeTransition != nil {
			w.coord.activeTransition.AppliedBatchCount = i + 1
		}
		w.coord.frameMu.Unlock()
	}

	// Make `MERGE_RR` withdrawal durable BEFORE removing `MERGE_HEAD` or
	// sequencer/rebase/AM state.
	if abortRRSess != nil && abortRRRes.HasMergeRR {
		if mErr := abortRRSess.publish(ctx, abortRRRes.MergeRRBytes); mErr != nil {
			return mErr
		}
	} else if abortRRSess != nil {
		if mErr := abortRRSess.publish(ctx, nil); mErr != nil {
			return mErr
		}
	} else if op == OpMerge || op == OpRebase || op == OpCherryPick || op == OpRevert || op == OpAM {
		if mErr := w.writeMergeRR(ctx, nil, opts.LockWaitBound); mErr != nil {
			return mErr
		}
	}

	if err := clearAbortedState(ctx); err != nil {
		return err
	}

	w.coord.frameMu.Lock()
	w.coord.activeTransition = nil
	w.coord.frameMu.Unlock()

	if autostashID.IsSet() {
		asRes, asErr := w.applyStashLocked(ctx, ApplyStashOptions{
			StashID:        autostashID,
			AutostashOwner: op,
			Merge:          merge.DefaultTreeOptions(),
			Filter:         opts.Filter,
			Ignore:         opts.Ignore,
			LockWaitBound:  opts.LockWaitBound,
		}, false)
		if asErr != nil || !asRes.Clean {
			_ = w.saveStashCommitToStackLocked(ctx, autostashID, actor, string(op)+" autostash")
		}
	}
	return nil
}

func buildIndexFromFlatTree(format object.Format, entries map[string]StagedEntryView, ws Workspace, ctx context.Context) (*index.Index, error) {
	idx := index.New(format)
	paths := make([]string, 0, len(entries))
	for p := range entries {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	for _, p := range paths {
		te := entries[p]
		var fp index.Stat
		if ws != nil {
			if info, err := ws.Lstat(ctx, p); err == nil && (info.Stat.MTimeNsec != 0 || info.Stat.MTimeSec != 0 || info.Size != 0) {
				fp = index.StatFromObserved(info.Stat)
			}
		}
		if err := idx.Set(index.Entry{
			Path:  p,
			Stage: index.StageMerged,
			Mode:  te.Mode,
			ID:    te.ID,
			Stat:  fp,
		}); err != nil {
			return nil, err
		}
	}
	return idx, nil
}

func (w *Worktree) savedPathStateFromTreeEntry(
	ctx context.Context,
	te StagedEntryView,
	props WorkspaceProperties,
	roRule ReadOnlyRule,
	fl Filter,
	validator index.EntryValidator,
) (SavedPathState, error) {
	if err := CheckWorktreePath(te.Path, te.Mode, validator); err != nil {
		return SavedPathState{}, err
	}
	ro := false
	if roRule != nil && te.Mode != object.ModeSymlink && te.Mode != object.ModeGitlink {
		var rErr error
		ro, rErr = roRule.IsReadOnly(ctx, te.Path)
		if rErr != nil {
			return SavedPathState{}, rErr
		}
	}
	if te.Mode == object.ModeGitlink {
		return SavedPathState{Present: true, Kind: KindDirectory, Mode: object.ModeDir}, nil
	}
	if te.Mode == object.ModeSymlink && props.SupportsSymlinks {
		symRaw, sErr := diff.ReaderContentSource(w.objs).Read(ctx, diff.Side{
			Present: true,
			Path:    te.Path,
			Mode:    te.Mode,
			ID:      te.ID,
		})
		if sErr != nil {
			return SavedPathState{}, sErr
		}
		return SavedPathState{
			Present:       true,
			Kind:          KindSymlink,
			Mode:          object.ModeSymlink,
			BlobID:        te.ID,
			SymlinkTarget: string(symRaw),
		}, nil
	}
	if fl != nil && te.Mode != object.ModeSymlink {
		rawBlob, rErr := diff.ReaderContentSource(w.objs).Read(ctx, diff.Side{
			Present: true,
			Path:    te.Path,
			Mode:    te.Mode,
			ID:      te.ID,
		})
		if rErr != nil {
			return SavedPathState{}, rErr
		}
		rc, cErr := fl.Convert(ctx, FilterRequest{
			Path:       te.Path,
			Direction:  FilterSmudge,
			TreeBlobID: te.ID,
		}, bytes.NewReader(rawBlob))
		if cErr != nil {
			return SavedPathState{}, cErr
		}
		smudgedBytes, rdErr := io.ReadAll(rc)
		clErr := rc.Close()
		if jErr := errors.Join(rdErr, clErr); jErr != nil {
			return SavedPathState{}, jErr
		}
		return SavedPathState{
			Present:       true,
			Kind:          KindRegular,
			Mode:          te.Mode,
			BlobID:        te.ID,
			ReadOnly:      ro,
			HasExactBytes: true,
			ExactBytes:    smudgedBytes,
		}, nil
	}
	return SavedPathState{
		Present:              true,
		Kind:                 KindRegular,
		Mode:                 te.Mode,
		BlobID:               te.ID,
		ReadOnly:             ro,
		ReproducibleFromBlob: true,
	}, nil
}

func (w *Worktree) isWorkspacePathCleanToIndex(ctx context.Context, ie index.Entry, fl Filter) (bool, error) {
	if w.ws == nil {
		return true, nil
	}
	props := w.ws.Properties()
	obs, err := w.observeFileForBinding(ctx, ie.Path, props, fl, ie.Mode)
	if err != nil {
		return false, err
	}
	if !obs.present {
		return false, nil
	}
	return w.workspaceFileMatchesIndexEntry(ctx, ie, obs, props, true, index.DefaultStatOptions(), true)
}

func (w *Worktree) effectiveFilter(fl Filter) Filter {
	if fl != nil {
		if fn, ok := fl.(FilterFunc); ok && fn == nil {
			fl = nil
		}
	}
	if fl != nil {
		return fl
	}
	if w.filter != nil {
		if fn, ok := w.filter.(FilterFunc); ok && fn == nil {
			return nil
		}
	}
	return w.filter
}

func (w *Worktree) findTrackedUnstagedPaths(ctx context.Context, curIdx *index.Index, fl Filter) ([]string, error) {
	if w.ws == nil || curIdx == nil {
		return nil, nil
	}
	effFl := w.effectiveFilter(fl)
	var dirty []string
	for _, ie := range curIdx.Entries() {
		if ie.Stage != index.StageMerged || ie.Flags.SkipWorktree {
			continue
		}
		if ie.Flags.IntentToAdd {
			dirty = append(dirty, ie.Path)
			continue
		}
		clean, err := w.isWorkspacePathCleanToIndex(ctx, ie, effFl)
		if err != nil {
			return nil, err
		}
		if !clean {
			dirty = append(dirty, ie.Path)
		}
	}
	slices.Sort(dirty)
	return slices.Compact(dirty), nil
}

// Quit withdraws the operation state of a ready operation (other than
// `notes-merge`) without changing `HEAD`, the index, or working files, saving
// any pending autostash to `refs/stash` before deleting its reference.
func (w *Worktree) Quit(ctx context.Context, opts QuitOptions) error {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.Quit is misuse")
	}
	if opts.Operation == OpNotesMerge {
		return &InvalidOptionsError{Option: "Operation", Value: string(OpNotesMerge), Reason: "notes-merge does not have a quit form"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	unlockOp, err := w.acquireOpLock(ctx, opts.LockWaitBound)
	if err != nil {
		return err
	}
	defer unlockOp()

	w.coord.frameMu.RLock()
	tr := w.coord.activeTransition.Clone()
	sf := w.coord.stashFrame.Clone()
	w.coord.frameMu.RUnlock()
	if tr != nil && tr.Phase != PhaseReady {
		return &OperationNotReadyError{
			Operation: tr.Operation,
			Phase:     tr.Phase,
			Reason:    "pending transition requires Recover before Quit",
		}
	}

	if opts.Operation == OpStashApply || (opts.Operation == "" && sf != nil) {
		if idx, idxErr := w.Index(ctx); idxErr == nil && stashFrameIsLive(sf, idx) && opts.Operation == OpStashApply {
			w.coord.frameMu.Lock()
			w.coord.stashFrame = nil
			w.coord.frameMu.Unlock()
			return nil
		}
		if opts.Operation == OpStashApply {
			return &OperationPreconditionError{
				Operation:    OpStashApply,
				Precondition: "in-progress",
				Reason:       "no stash-apply frame is in progress",
			}
		}
	}
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return err
	}

	natSt, hasWritable, err := w.readNativeState(ctx)
	if err != nil {
		return err
	}
	if !hasWritable {
		return w.requireWritableState(ctx)
	}
	op, err := selectActiveOperation(opts.Operation, natSt)
	if err != nil {
		return err
	}
	if op == OpNotesMerge {
		return &InvalidOptionsError{Option: "Operation", Value: string(OpNotesMerge), Reason: "notes-merge does not have a quit form"}
	}

	// Only `am --quit` invokes rerere clear; `rebase --quit`, `cherry-pick --quit`,
	// `revert --quit`, and `merge --quit` do not.
	var quitRRSess *mergeRRSession
	var quitRRRes ConflictRecordResult
	quitClearSelected := op == OpAM && opts.ConflictRecorder != nil
	if quitClearSelected {
		quitRRSess = w.newMergeRRSession(opts.LockWaitBound)
		defer quitRRSess.close()
		var rErr error
		quitRRRes, rErr = opts.ConflictRecorder.ClearConflicts(ctx, ConflictClearRequest{
			Operation:      OpAM,
			LockWaitBound:  opts.LockWaitBound,
			AcquireMergeRR: quitRRSess.acquire,
		})
		if rErr != nil {
			return rErr
		}
	}

	w.coord.frameMu.Lock()
	w.coord.activeTransition = &TransitionRecord{
		Operation:           op,
		Phase:               PhaseQuitting,
		RerereClearSelected: quitClearSelected,
		HasMergeRR:          quitRRRes.HasMergeRR,
		MergeRRBytes:        bytes.Clone(quitRRRes.MergeRRBytes),
		clearRecorder:       opts.ConflictRecorder,
	}
	w.coord.frameMu.Unlock()

	actor := w.fallbackStashActor(merge.PrepareCommitRequest{Committer: opts.Committer})
	if op == OpMerge && natSt.Merge != nil && natSt.Merge.AutoStash.IsSet() {
		if err := w.saveStashCommitToStackLocked(ctx, natSt.Merge.AutoStash, actor, "merge autostash"); err != nil {
			return err
		}
	}
	if op == OpRebase && natSt.Rebase != nil && natSt.Rebase.AutoStash.IsSet() {
		if err := w.saveStashCommitToStackLocked(ctx, natSt.Rebase.AutoStash, actor, "rebase autostash"); err != nil {
			return err
		}
	}
	if quitRRSess != nil && quitRRRes.HasMergeRR {
		if err := quitRRSess.publish(ctx, quitRRRes.MergeRRBytes); err != nil {
			return err
		}
		quitRRSess = nil
	} else if op == OpMerge || op == OpCherryPick || op == OpRevert || op == OpAM {
		if quitRRSess != nil {
			quitRRSess.close()
			quitRRSess = nil
		}
		if err := w.writeMergeRR(ctx, nil, opts.LockWaitBound); err != nil {
			return err
		}
	}

	stTree, closer, _, err := w.openWritableState(ctx)
	if err != nil {
		return err
	}
	switch op {
	case OpMerge:
		err = statefiles.ClearMergeState(WithOwnUpdate(ctx, w), stTree, w.refs, true)
	case OpRebase:
		// Quit removes rebase-merge/rebase-apply, refs-to-delete, MERGE_MSG, and
		// AUTO_MERGE while retaining REBASE_HEAD.
		err = statefiles.ClearRebaseState(WithOwnUpdate(ctx, w), stTree, w.refs, false)
	case OpCherryPick, OpRevert:
		if natSt.Sequencer != nil && natSt.Sequencer.HasDir {
			err = statefiles.ClearSequencerState(WithOwnUpdate(ctx, w), stTree, w.refs)
		} else {
			act := statefiles.SequencerPick
			if op == OpRevert {
				act = statefiles.SequencerRevert
			}
			err = statefiles.ConcludeSequencerStep(WithOwnUpdate(ctx, w), stTree, w.refs, act)
		}
	case OpAM:
		err = statefiles.ClearAMState(ctx, stTree)
	case OpBisect:
		err = statefiles.ClearBisectState(WithOwnUpdate(ctx, w), stTree, w.refs)
	}
	_ = closer.Close()
	if err != nil {
		return err
	}

	w.coord.frameMu.Lock()
	w.coord.activeTransition = nil
	if op == OpRebase || op == OpCherryPick || op == OpRevert || op == OpAM {
		w.coord.sequenceImages = nil
		w.coord.sequenceStartIndex = nil
	}
	w.coord.frameMu.Unlock()
	return nil
}

// QuitAll withdraws merge, standalone cherry-pick/revert, sequencer, squash,
// stash-application, and `AUTO_MERGE` state at once (leaving `am`, `rebase`,
// `bisect`, and `notes-merge` intact unless explicitly included in opts).
func (w *Worktree) QuitAll(ctx context.Context, opts QuitOptions) error {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.QuitAll is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	unlockOp, err := w.acquireOpLock(ctx, opts.LockWaitBound)
	if err != nil {
		return err
	}
	defer unlockOp()

	return w.quitAllLocked(ctx, opts)
}

func (w *Worktree) quitAllLocked(ctx context.Context, opts QuitOptions) error {
	w.coord.frameMu.RLock()
	tr := w.coord.activeTransition.Clone()
	w.coord.frameMu.RUnlock()
	if tr != nil && tr.Phase != PhaseReady {
		return &OperationNotReadyError{
			Operation: tr.Operation,
			Phase:     tr.Phase,
			Reason:    "pending transition requires Recover before QuitAll",
		}
	}
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return err
	}

	natSt, hasWritable, err := w.readNativeState(ctx)
	if err != nil {
		return err
	}
	if !hasWritable {
		return w.requireWritableState(ctx)
	}

	var amClearSess *mergeRRSession
	var amClearRes ConflictRecordResult
	amClearSelected := opts.IncludeAM && natSt.AM != nil && opts.ConflictRecorder != nil
	if amClearSelected {
		amClearSess = w.newMergeRRSession(opts.LockWaitBound)
		defer amClearSess.close()
		var rErr error
		amClearRes, rErr = opts.ConflictRecorder.ClearConflicts(ctx, ConflictClearRequest{
			Operation:      OpAM,
			LockWaitBound:  opts.LockWaitBound,
			AcquireMergeRR: amClearSess.acquire,
		})
		if rErr != nil {
			return rErr
		}
	}

	w.coord.frameMu.Lock()
	w.coord.activeTransition = &TransitionRecord{
		Operation:           OpMerge,
		Phase:               PhaseQuitting,
		RerereClearSelected: amClearSelected,
		HasMergeRR:          amClearRes.HasMergeRR,
		MergeRRBytes:        bytes.Clone(amClearRes.MergeRRBytes),
		clearRecorder:       opts.ConflictRecorder,
	}
	w.coord.frameMu.Unlock()

	actor := w.fallbackStashActor(merge.PrepareCommitRequest{Committer: opts.Committer})
	if natSt.Merge != nil && natSt.Merge.AutoStash.IsSet() {
		if sErr := w.saveStashCommitToStackLocked(ctx, natSt.Merge.AutoStash, actor, "merge autostash"); sErr != nil {
			return sErr
		}
	}
	if opts.IncludeRebase && natSt.Rebase != nil && natSt.Rebase.AutoStash.IsSet() {
		if sErr := w.saveStashCommitToStackLocked(ctx, natSt.Rebase.AutoStash, actor, "rebase autostash"); sErr != nil {
			return sErr
		}
	}
	if amClearSess != nil && amClearRes.HasMergeRR {
		if err := amClearSess.publish(ctx, amClearRes.MergeRRBytes); err != nil {
			return err
		}
		amClearSess = nil
	} else {
		if amClearSess != nil {
			amClearSess.close()
			amClearSess = nil
		}
		if err := w.writeMergeRR(ctx, nil, opts.LockWaitBound); err != nil {
			return err
		}
	}

	stTree, closer, _, err := w.openWritableState(ctx)
	if err != nil {
		return err
	}
	if err := statefiles.ClearMergeState(WithOwnUpdate(ctx, w), stTree, w.refs, true); err != nil {
		_ = closer.Close()
		return err
	}
	if err := statefiles.ClearSequencerState(WithOwnUpdate(ctx, w), stTree, w.refs); err != nil {
		_ = closer.Close()
		return err
	}

	if opts.IncludeRebase && natSt.Rebase != nil {
		if err := statefiles.ClearRebaseState(WithOwnUpdate(ctx, w), stTree, w.refs, false); err != nil {
			_ = closer.Close()
			return err
		}
	}
	if opts.IncludeAM && natSt.AM != nil {
		if err := statefiles.ClearAMState(ctx, stTree); err != nil {
			_ = closer.Close()
			return err
		}
	}
	if opts.IncludeBisect && natSt.Bisect != nil {
		if err := statefiles.ClearBisectState(WithOwnUpdate(ctx, w), stTree, w.refs); err != nil {
			_ = closer.Close()
			return err
		}
	}
	if opts.IncludeNotes && natSt.NotesMerge != nil {
		if err := statefiles.ClearNotesMergeState(WithOwnUpdate(ctx, w), stTree, w.refs); err != nil {
			_ = closer.Close()
			return err
		}
	}
	_ = closer.Close()

	w.coord.frameMu.Lock()
	w.coord.activeTransition = nil
	w.coord.stashFrame = nil
	w.coord.sequenceImages = nil
	w.coord.sequenceStartIndex = nil
	w.coord.frameMu.Unlock()
	return nil
}

// Recover completes or undoes an interrupted in-process transition record
// (`PhaseInstalling`, `PhaseConcluding`, `PhaseAbandoning`, `PhaseQuitting`)
// after validating that `HEAD`, the logical index digest, and touched workspace
// paths match recorded before- or after-states, without re-running filters,
// hooks, or conflict recorders.
func (w *Worktree) Recover(ctx context.Context, opts RecoverOptions) error {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.Recover is misuse")
	}
	if !opts.Direction.Valid() {
		return &InvalidOptionsError{Option: "Direction", Reason: "unknown RecoverDirection"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	unlockOp, err := w.acquireOpLock(ctx, opts.LockWaitBound)
	if err != nil {
		return err
	}
	defer unlockOp()

	w.coord.frameMu.RLock()
	tr := w.coord.activeTransition.Clone()
	w.coord.frameMu.RUnlock()
	if tr == nil || tr.Phase == PhaseReady {
		return nil
	}
	if err := w.requireWritableState(ctx); err != nil {
		return err
	}
	if opts.Direction == RecoverUndo && tr.Phase != PhaseInstalling {
		return &InvalidOptionsError{
			Option: "Direction",
			Reason: fmt.Sprintf("RecoverUndo is supported only for PhaseInstalling, got %s", tr.Phase),
		}
	}

	_, _, _, curHeadID, _, err := w.resolveHeadState(ctx)
	if err != nil {
		return err
	}
	idxSnap, curIdx, err := w.readCurrentIndexSnapshot(ctx)
	if err != nil {
		return err
	}

	// Validate HEAD against ExpectedHeadID / TargetHeadID / ConcludingCommitID.
	if tr.ExpectedHeadID.IsSet() || tr.TargetHeadID.IsSet() || tr.ConcludingCommitID.IsSet() {
		okHead := (tr.ExpectedHeadID.IsSet() && curHeadID == tr.ExpectedHeadID) ||
			(tr.TargetHeadID.IsSet() && curHeadID == tr.TargetHeadID) ||
			(tr.ConcludingCommitID.IsSet() && curHeadID == tr.ConcludingCommitID)
		if !okHead {
			return &RecoveryStateChangedError{
				Operation: tr.Operation,
				Phase:     tr.Phase,
				Part:      "HEAD",
				Expected:  tr.ExpectedHeadID.String(),
				Observed:  curHeadID.String(),
				Reason:    "HEAD diverged from recorded transition endpoints",
			}
		}
	}

	// Validate logical index digest against BeforeIndex / AfterIndex.
	curDigest := computeIndexLogicalDigest(w.format, curIdx)
	if tr.BeforeIndex != nil || tr.AfterIndex != nil {
		okIdx := false
		if tr.BeforeIndex != nil && curDigest == computeIndexLogicalDigest(w.format, tr.BeforeIndex) {
			okIdx = true
		}
		if tr.AfterIndex != nil && curDigest == computeIndexLogicalDigest(w.format, tr.AfterIndex) {
			okIdx = true
		}
		if !okIdx {
			return &RecoveryStateChangedError{
				Operation: tr.Operation,
				Phase:     tr.Phase,
				Part:      "index",
				Observed:  curDigest.String(),
				Reason:    "index logical entries diverged from recorded before/after states",
			}
		}
	}

	effFl := w.effectiveFilter(opts.Filter)

	// Validate touched workspace paths against BeforePaths / AfterPaths.
	if w.ws != nil && (len(tr.BeforePaths) > 0 || len(tr.AfterPaths) > 0) {
		touched := make(map[string]struct{}, len(tr.BeforePaths)+len(tr.AfterPaths))
		for p := range tr.BeforePaths {
			touched[p] = struct{}{}
		}
		for p := range tr.AfterPaths {
			touched[p] = struct{}{}
		}
		for p := range touched {
			matchesBefore := false
			if bp, ok := tr.BeforePaths[p]; ok {
				m, mErr := w.workspaceMatchesSavedPathState(ctx, p, bp, effFl)
				if mErr != nil {
					return mErr
				}
				matchesBefore = m
			}
			matchesAfter := false
			if ap, ok := tr.AfterPaths[p]; ok {
				m, mErr := w.workspaceMatchesSavedPathState(ctx, p, ap, effFl)
				if mErr != nil {
					return mErr
				}
				matchesAfter = m
			}
			if !matchesBefore && !matchesAfter {
				return &RecoveryStateChangedError{
					Operation: tr.Operation,
					Phase:     tr.Phase,
					Part:      "workspace",
					Paths:     []string{p},
					Reason:    fmt.Sprintf("workspace path %q diverged from recorded before/after images", p),
				}
			}
		}
	}

	// Reconcile pending reference batches.
	if opts.Direction == RecoverComplete && len(tr.PendingBatches) > 0 {
		for i := tr.AppliedBatchCount; i < len(tr.PendingBatches); i++ {
			b := tr.PendingBatches[i]
			if !w.batchAlreadyApplied(ctx, b) {
				if _, uErr := w.refs.Update(WithOwnUpdate(ctx, w), b); uErr != nil {
					return &RecoveryStateChangedError{
						Operation: tr.Operation,
						Phase:     tr.Phase,
						Part:      "references",
						Reason:    uErr.Error(),
					}
				}
			}
			w.coord.frameMu.Lock()
			if w.coord.activeTransition != nil {
				w.coord.activeTransition.AppliedBatchCount = i + 1
			}
			w.coord.frameMu.Unlock()
		}
	}

	// Reconcile workspace paths and index in the chosen direction!
	targetPaths := tr.AfterPaths
	targetIndex := tr.AfterIndex
	if opts.Direction == RecoverUndo {
		targetPaths = tr.BeforePaths
		targetIndex = tr.BeforeIndex
	}
	if w.ws != nil && len(targetPaths) > 0 {
		if err := w.restoreSavedPathStates(ctx, targetPaths); err != nil {
			return err
		}
	}
	if targetIndex != nil && w.indexStore != nil {
		if curDigest != computeIndexLogicalDigest(w.format, targetIndex) {
			if _, err := w.indexStore.ReplaceIndex(ctx, idxSnap, targetIndex.Clone()); err != nil {
				return err
			}
		}
	}

	if opts.Direction == RecoverUndo {
		if tr.undoHook != nil {
			if err := tr.undoHook(ctx); err != nil {
				return err
			}
		}
	} else {
		if tr.RerereClearSelected && (tr.Phase == PhaseAbandoning || tr.Phase == PhaseQuitting) {
			clearRec := opts.ConflictRecorder
			if clearRec == nil {
				clearRec = tr.clearRecorder
			}
			if clearRec != nil {
				rrSess := w.newMergeRRSession(opts.LockWaitBound)
				rrRes, cErr := clearRec.ClearConflicts(ctx, ConflictClearRequest{
					Operation:      tr.Operation,
					LockWaitBound:  opts.LockWaitBound,
					AcquireMergeRR: rrSess.acquire,
				})
				if cErr != nil {
					rrSess.close()
					return cErr
				}
				var mErr error
				if rrRes.HasMergeRR {
					mErr = rrSess.publish(ctx, rrRes.MergeRRBytes)
				} else if tr.HasMergeRR {
					mErr = rrSess.publish(ctx, tr.MergeRRBytes)
				} else {
					mErr = rrSess.publish(ctx, nil)
				}
				rrSess.close()
				if mErr != nil {
					return mErr
				}
			} else if tr.HasMergeRR {
				if mErr := w.writeMergeRR(ctx, tr.MergeRRBytes, opts.LockWaitBound); mErr != nil {
					return mErr
				}
			} else {
				if mErr := w.writeMergeRR(ctx, nil, opts.LockWaitBound); mErr != nil {
					return mErr
				}
			}
		} else if tr.Phase == PhaseInstalling && tr.HasMergeRR {
			if err := w.writeMergeRR(ctx, tr.MergeRRBytes, opts.LockWaitBound); err != nil {
				return err
			}
		} else if !tr.RerereClearSelected {
			withdrawMergeRR := false
			switch tr.Phase {
			case PhaseAbandoning:
				withdrawMergeRR = tr.Operation == OpMerge || tr.Operation == OpRebase || tr.Operation == OpCherryPick || tr.Operation == OpRevert || tr.Operation == OpAM
			case PhaseQuitting:
				withdrawMergeRR = tr.Operation == OpMerge || tr.Operation == OpCherryPick || tr.Operation == OpRevert || tr.Operation == OpAM
			}
			if withdrawMergeRR {
				if err := w.writeMergeRR(ctx, nil, opts.LockWaitBound); err != nil {
					return err
				}
			}
		}
		if tr.completeHook != nil {
			if err := tr.completeHook(ctx); err != nil {
				return err
			}
		} else {
			stTree, closer, _, oErr := w.openWritableState(ctx)
			if oErr != nil {
				return oErr
			}
			var cErr error
			switch tr.Phase {
			case PhaseConcluding:
				switch tr.Operation {
				case OpMerge:
					cErr = statefiles.ConcludeMergeState(WithOwnUpdate(ctx, w), stTree, w.refs)
				case OpCherryPick:
					cErr = statefiles.ConcludeSequencerStep(WithOwnUpdate(ctx, w), stTree, w.refs, statefiles.SequencerPick)
				case OpRevert:
					cErr = statefiles.ConcludeSequencerStep(WithOwnUpdate(ctx, w), stTree, w.refs, statefiles.SequencerRevert)
				case OpRebase:
					cErr = statefiles.ClearRebaseState(WithOwnUpdate(ctx, w), stTree, w.refs, true)
				case OpNotesMerge:
					cErr = statefiles.ClearNotesMergeState(WithOwnUpdate(ctx, w), stTree, w.refs)
				}
			case PhaseAbandoning, PhaseQuitting:
				switch tr.Operation {
				case OpMerge:
					cErr = statefiles.ClearMergeState(WithOwnUpdate(ctx, w), stTree, w.refs, true)
				case OpRebase:
					cErr = statefiles.ClearRebaseState(WithOwnUpdate(ctx, w), stTree, w.refs, tr.Phase == PhaseAbandoning)
				case OpCherryPick, OpRevert:
					cErr = statefiles.ClearSequencerState(WithOwnUpdate(ctx, w), stTree, w.refs)
				case OpAM:
					cErr = statefiles.ClearAMState(ctx, stTree)
				case OpNotesMerge:
					cErr = statefiles.ClearNotesMergeState(WithOwnUpdate(ctx, w), stTree, w.refs)
				}
			}
			_ = closer.Close()
			if cErr != nil {
				return cErr
			}
		}
	}

	w.coord.frameMu.Lock()
	switch {
	case tr.resumeReady != nil && opts.Direction == RecoverUndo:
		resumed := tr.resumeReady.Clone()
		resumed.Phase = PhaseReady
		w.coord.activeTransition = resumed
	case tr.resumeReady != nil && opts.Direction == RecoverComplete:
		resumed := tr.resumeReady.Clone()
		if tr.AfterIndex != nil {
			resumed.AfterIndex = tr.AfterIndex.Clone()
		}
		if len(tr.AfterPaths) > 0 {
			if resumed.AfterPaths == nil {
				resumed.AfterPaths = make(map[string]SavedPathState, len(tr.AfterPaths))
			}
			for k, v := range tr.AfterPaths {
				resumed.AfterPaths[k] = v.Clone()
			}
		}
		resumed.RerereRan = true
		if tr.HasMergeRR {
			resumed.HasMergeRR = true
			resumed.MergeRRBytes = bytes.Clone(tr.MergeRRBytes)
		}
		resumed.Phase = PhaseReady
		w.coord.activeTransition = resumed
	case tr.Phase == PhaseInstalling && opts.Direction == RecoverComplete &&
		(tr.Operation == OpMerge || tr.Operation == OpCherryPick || tr.Operation == OpRevert || tr.Operation == OpRebase || tr.Operation == OpAM):
		trCopy := tr.Clone()
		trCopy.Phase = PhaseReady
		w.coord.activeTransition = trCopy
	default:
		w.coord.activeTransition = nil
	}
	w.coord.frameMu.Unlock()
	if opts.Direction == RecoverComplete {
		if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (w *Worktree) workspaceMatchesSavedPathState(
	ctx context.Context,
	path string,
	ps SavedPathState,
	fl Filter,
) (bool, error) {
	info, err := w.ws.Lstat(ctx, path)
	if err != nil {
		if errors.Is(err, ErrNoEntry) {
			return !ps.Present, nil
		}
		return false, err
	}
	if !ps.Present {
		return false, nil
	}
	if info.Kind != ps.Kind {
		return false, nil
	}
	if ps.Kind == KindSymlink {
		target, lErr := w.ws.Readlink(ctx, path)
		if lErr != nil {
			return false, lErr
		}
		return target == ps.SymlinkTarget, nil
	}
	if ps.Kind == KindDirectory {
		return true, nil
	}
	actualBytes, err := w.ws.ReadFile(ctx, path)
	if err != nil {
		return false, err
	}
	expectedBytes, err := w.expectedSavedPathBytes(ctx, path, ps, fl)
	if err != nil {
		return false, err
	}
	return bytes.Equal(actualBytes, expectedBytes), nil
}

func (w *Worktree) expectedSavedPathBytes(
	ctx context.Context,
	path string,
	ps SavedPathState,
	fl Filter,
) ([]byte, error) {
	if ps.HasExactBytes {
		return ps.ExactBytes, nil
	}
	if !ps.ReproducibleFromBlob || !ps.BlobID.IsSet() {
		return nil, nil
	}
	raw, err := diff.ReaderContentSource(w.objs).Read(ctx, diff.Side{
		Present: true,
		Path:    path,
		Mode:    ps.Mode,
		ID:      ps.BlobID,
	})
	if err != nil {
		return nil, err
	}
	if ps.Smudged && fl != nil {
		rc, cErr := fl.Convert(ctx, FilterRequest{
			Path:       path,
			Direction:  FilterSmudge,
			TreeBlobID: ps.BlobID,
		}, bytes.NewReader(raw))
		if cErr != nil {
			return nil, cErr
		}
		smudged, rErr := io.ReadAll(rc)
		clErr := rc.Close()
		if jErr := errors.Join(rErr, clErr); jErr != nil {
			return nil, jErr
		}
		return smudged, nil
	}
	return raw, nil
}

func (w *Worktree) batchAlreadyApplied(ctx context.Context, b reference.Batch) bool {
	rawRefs := reference.RawView(w.refs)
	reader := reference.Reader(w.refs)
	if rawRefs != nil {
		reader = rawRefs
	}
	for _, u := range b.Updates {
		val, err := reader.Lookup(ctx, u.Name)
		if u.New == reference.Delete() {
			if err == nil {
				return false
			}
			continue
		}
		if err != nil {
			return false
		}
		if u.New.Kind() == reference.UpdateUnchanged {
			continue
		}
		if u.New.Value() != val {
			return false
		}
	}
	return true
}
