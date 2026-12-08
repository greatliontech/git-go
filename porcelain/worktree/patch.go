package worktree

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	porcdiff "github.com/greatliontech/git-go/porcelain/diff"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/driver"
	"github.com/greatliontech/git-go/syntax/revparse"
	"github.com/greatliontech/git-go/worktree"
)

func hasHunkSelector(sel patch.HunkSelector) bool {
	if sel == nil {
		return false
	}
	if fn, ok := sel.(patch.HunkSelectorFunc); ok && fn == nil {
		return false
	}
	return true
}

type staticIndexReaderAdapter struct {
	fmt object.Format
	idx *index.Index
}

func (a staticIndexReaderAdapter) Format() object.Format { return a.fmt }
func (a staticIndexReaderAdapter) ReadIndex(ctx context.Context) (index.Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return index.Snapshot{}, err
	}
	return index.Snapshot{Index: a.idx}, nil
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

func basePatchDiffOptions(
	op string,
	events EventSink,
	commandPrefix string,
	pathspecs []string,
	sel diff.Selector,
	glob pattern.GlobCompiler,
	attrs attr.Reader,
	fl worktree.Filter,
	drivers map[string]driver.Driver,
	contextLines int,
) porcdiff.Options {
	dOpts := porcdiff.DefaultOptions()
	dOpts.AutoRefreshIndex = false
	dOpts.IncludeStat = false
	dOpts.IncludeDirstat = false
	dOpts.CheckWhitespace = false
	dOpts.IncludePatch = true
	// Disable rename detection so hunk-selected patches address exact paths.
	pipeOpts := content.DefaultPipelineOptions()
	det := diff.DefaultGitDetectionOptions()
	det.Mode = diff.DetectNone
	pipeOpts.Detection.Policy = diff.GitDetectionPolicy(det)
	dOpts.Pipeline = pipeOpts
	dOpts.Content = content.DefaultOptions()
	dOpts.Content.Lines.ContextLines = contextLines
	dOpts.CommandPrefix = commandPrefix
	dOpts.Pathspecs = slices.Clone(pathspecs)
	dOpts.Selector = sel
	dOpts.GlobCompiler = glob
	dOpts.Attrs = attrs
	dOpts.Filter = fl
	dOpts.Drivers = drivers
	dOpts.Events = diffEventSinkAdapter(op, events)
	return dOpts
}

// AddPatchOptions configures [AddPatch].
type AddPatchOptions struct {
	HunkSelector  patch.HunkSelector
	ContextLines  int
	CommandPrefix string
	Pathspecs     []string
	Selector      diff.Selector
	GlobCompiler  pattern.GlobCompiler
	Attrs         attr.Reader
	Filter        worktree.Filter
	Drivers       map[string]driver.Driver
	LockWaitBound time.Duration
	Events        EventSink
}

// DefaultAddPatchOptions returns default [AddPatchOptions].
func DefaultAddPatchOptions() AddPatchOptions {
	return AddPatchOptions{
		ContextLines: 3,
	}
}

// AddPatchResult reports the outcome of [AddPatch].
type AddPatchResult struct {
	Unchanged   bool
	Generated   patch.Patch
	StageResult worktree.PartialStageResult
	Notices     []string
	Steps       []StepRecord
}

// AddPatch compares the index (including `intent-to-add` entries, excluding
// untracked paths without `intent-to-add`) against tracked worktree files and
// partially stages hunks selected by `opts.HunkSelector`.
func AddPatch(ctx context.Context, target Target, opts AddPatchOptions) (AddPatchResult, error) {
	if ctx == nil {
		panic("porcelain/worktree: nil context.Context in AddPatch is misuse")
	}
	wt, err := target.requireWorktree("AddPatch", true, true)
	if err != nil {
		return AddPatchResult{}, err
	}
	if !hasHunkSelector(opts.HunkSelector) {
		return AddPatchResult{}, &InvalidOptionsError{
			Operation: "AddPatch",
			Option:    "HunkSelector",
			Reason:    "non-nil HunkSelector is required",
		}
	}
	if opts.ContextLines < 0 {
		return AddPatchResult{}, &InvalidOptionsError{
			Operation: "AddPatch",
			Option:    "ContextLines",
			Value:     fmt.Sprintf("%d", opts.ContextLines),
			Reason:    "ContextLines must be non-negative",
		}
	}
	if opts.LockWaitBound < 0 {
		return AddPatchResult{}, &InvalidOptionsError{
			Operation: "AddPatch",
			Option:    "LockWaitBound",
			Reason:    "LockWaitBound must be non-negative",
		}
	}
	if _, _, err := compilePathspecs(ctx, "AddPatch", opts.CommandPrefix, opts.Pathspecs, opts.Selector, opts.GlobCompiler, opts.Attrs); err != nil {
		return AddPatchResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return AddPatchResult{}, err
	}

	diffTgt, err := porcdiff.ForWorktree(wt)
	if err != nil {
		return AddPatchResult{}, err
	}
	dOpts := basePatchDiffOptions("AddPatch", opts.Events, opts.CommandPrefix, opts.Pathspecs, opts.Selector, opts.GlobCompiler, opts.Attrs, opts.Filter, opts.Drivers, opts.ContextLines)
	dOpts.Mode = porcdiff.ModeIndexToWorktree
	dOpts.IntentToAddVisible = true

	dRes, err := porcdiff.Diff(ctx, diffTgt, dOpts)
	if err != nil {
		return AddPatchResult{}, err
	}
	if dRes.Patch == nil || len(dRes.Patch.Files) == 0 {
		return AddPatchResult{Unchanged: true, Notices: slices.Clone(dRes.Notices)}, nil
	}

	psOpts := worktree.DefaultPartialStageOptions()
	psOpts.Patch = *dRes.Patch
	psOpts.Apply.HunkSelector = opts.HunkSelector
	psOpts.Apply.AllowZeroContext = dOpts.Content.Lines.ContextLines == 0
	psOpts.Filter = opts.Filter
	psOpts.LockWaitBound = opts.LockWaitBound

	stRes, err := wt.PartialStage(ctx, psOpts)
	if err != nil {
		return AddPatchResult{Generated: *dRes.Patch, Notices: slices.Clone(dRes.Notices)}, err
	}

	changed := len(stRes.Mutations.Added)+len(stRes.Mutations.Updated)+len(stRes.Mutations.Removed) > 0
	out := AddPatchResult{
		Unchanged:   !changed,
		Generated:   *dRes.Patch,
		StageResult: stRes,
		Notices:     slices.Clone(dRes.Notices),
	}
	if changed {
		recordCompletedStep(ctx, opts.Events, &out.Steps, "AddPatch", "partial-stage", fmt.Sprintf("%d paths", len(stRes.Mutations.Added)+len(stRes.Mutations.Updated)+len(stRes.Mutations.Removed)))
	}
	return out, nil
}

// ResetPatchOptions configures [ResetPatch].
type ResetPatchOptions struct {
	Source             string
	SourceTree         object.Tree
	HunkSelector       patch.HunkSelector
	ContextLines       int
	CommandPrefix      string
	Pathspecs          []string
	Selector           diff.Selector
	GlobCompiler       pattern.GlobCompiler
	Attrs              attr.Reader
	Filter             worktree.Filter
	Drivers            map[string]driver.Driver
	DateParser         revparse.DateParser
	AllowPromisorFetch bool
	LockWaitBound      time.Duration
	Events             EventSink
}

// DefaultResetPatchOptions returns default [ResetPatchOptions].
func DefaultResetPatchOptions() ResetPatchOptions {
	return ResetPatchOptions{
		ContextLines: 3,
	}
}

// ResetPatchResult reports the outcome of [ResetPatch].
type ResetPatchResult struct {
	Unchanged   bool
	Reverse     bool
	Generated   patch.Patch
	StageResult worktree.PartialStageResult
	Notices     []string
	Steps       []StepRecord
}

func resolvePatchSourceTree(
	ctx context.Context,
	target Target,
	op string,
	source string,
	sourceTree object.Tree,
	dateParser revparse.DateParser,
	allowFetch bool,
) (tree object.Tree, isExplicitNonHead bool, err error) {
	wt := target.wt
	if sourceTree != nil {
		if sourceTree.Format() != wt.Format() {
			return nil, false, &object.FormatMismatchError{Expected: wt.Format(), Actual: sourceTree.Format()}
		}
		return object.BindReader(sourceTree, wt.Objects()).(object.Tree), true, nil
	}
	if source == "" || source == "HEAD" || source == target.headRefName().String() {
		_, _, unborn, _, ht, hErr := inspectHeadState(ctx, target)
		if hErr != nil {
			return nil, false, hErr
		}
		if unborn {
			emptyTr, eErr := object.NewTree(ctx, wt.Format(), nil)
			if eErr != nil {
				return nil, false, eErr
			}
			return object.BindReader(emptyTr, wt.Objects()).(object.Tree), false, nil
		}
		return ht, false, nil
	}
	objRes, rErr := resolveSingleRevision(ctx, target, op, "Source", source, revision.HintTreeish, dateParser, allowFetch)
	if rErr != nil {
		return nil, false, rErr
	}
	tr, tErr := peelObjectIDToTree(ctx, wt.Objects(), objRes.ID)
	if tErr != nil {
		return nil, false, &PreconditionFailedError{
			Operation: op,
			Check:     "source-tree",
			Subject:   source,
			Reason:    "source does not peel to a tree",
			Cause:     tErr,
		}
	}
	return tr, true, nil
}

// ResetPatch compares the source tree (default `HEAD`, or empty tree when
// unborn) against the index — presenting the equivalent forward
// index-to-source patch when an explicit non-`HEAD` source is supplied — and
// applies selected hunks to the index alone through
// [worktree.Worktree.PartialStage], leaving `HEAD`, `ORIG_HEAD`, worktree
// files, and operation state untouched.
func ResetPatch(ctx context.Context, target Target, opts ResetPatchOptions) (ResetPatchResult, error) {
	if ctx == nil {
		panic("porcelain/worktree: nil context.Context in ResetPatch is misuse")
	}
	wt, err := target.requireWorktree("ResetPatch", false, true)
	if err != nil {
		return ResetPatchResult{}, err
	}
	if !hasHunkSelector(opts.HunkSelector) {
		return ResetPatchResult{}, &InvalidOptionsError{
			Operation: "ResetPatch",
			Option:    "HunkSelector",
			Reason:    "non-nil HunkSelector is required",
		}
	}
	if opts.ContextLines < 0 {
		return ResetPatchResult{}, &InvalidOptionsError{
			Operation: "ResetPatch",
			Option:    "ContextLines",
			Value:     fmt.Sprintf("%d", opts.ContextLines),
			Reason:    "ContextLines must be non-negative",
		}
	}
	if opts.LockWaitBound < 0 {
		return ResetPatchResult{}, &InvalidOptionsError{
			Operation: "ResetPatch",
			Option:    "LockWaitBound",
			Reason:    "LockWaitBound must be non-negative",
		}
	}
	if opts.Source != "" && opts.SourceTree != nil {
		return ResetPatchResult{}, &InvalidOptionsError{
			Operation: "ResetPatch",
			Option:    "Source",
			Reason:    "Source and SourceTree cannot both be set",
		}
	}
	if opts.SourceTree != nil && opts.SourceTree.Format() != wt.Format() {
		return ResetPatchResult{}, &object.FormatMismatchError{Expected: wt.Format(), Actual: opts.SourceTree.Format()}
	}
	if _, _, err := compilePathspecs(ctx, "ResetPatch", opts.CommandPrefix, opts.Pathspecs, opts.Selector, opts.GlobCompiler, opts.Attrs); err != nil {
		return ResetPatchResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return ResetPatchResult{}, err
	}

	srcTree, explicitNonHead, err := resolvePatchSourceTree(ctx, target, "ResetPatch", opts.Source, opts.SourceTree, opts.DateParser, opts.AllowPromisorFetch)
	if err != nil {
		return ResetPatchResult{}, err
	}

	diffTgt, err := porcdiff.ForWorktree(wt)
	if err != nil {
		return ResetPatchResult{}, err
	}
	dOpts := basePatchDiffOptions("ResetPatch", opts.Events, opts.CommandPrefix, opts.Pathspecs, opts.Selector, opts.GlobCompiler, opts.Attrs, opts.Filter, opts.Drivers, opts.ContextLines)
	dOpts.Mode = porcdiff.ModeTreeToIndex
	dOpts.Old = porcdiff.TreeEndpoint(srcTree)
	reverse := true
	if explicitNonHead {
		// Present equivalent forward `index -> source` patch (`Swap: true`) and apply
		// selected hunks forward.
		dOpts.Swap = true
		reverse = false
	}

	dRes, err := porcdiff.Diff(ctx, diffTgt, dOpts)
	if err != nil {
		return ResetPatchResult{}, err
	}
	if dRes.Patch == nil || len(dRes.Patch.Files) == 0 {
		return ResetPatchResult{Unchanged: true, Reverse: reverse, Notices: slices.Clone(dRes.Notices)}, nil
	}

	psOpts := worktree.DefaultPartialStageOptions()
	psOpts.Patch = *dRes.Patch
	psOpts.Apply.Reverse = reverse
	psOpts.Apply.HunkSelector = opts.HunkSelector
	psOpts.Apply.AllowZeroContext = dOpts.Content.Lines.ContextLines == 0
	psOpts.Filter = opts.Filter
	psOpts.LockWaitBound = opts.LockWaitBound

	stRes, err := wt.PartialStage(ctx, psOpts)
	if err != nil {
		return ResetPatchResult{Generated: *dRes.Patch, Reverse: reverse, Notices: slices.Clone(dRes.Notices)}, err
	}

	changed := len(stRes.Mutations.Added)+len(stRes.Mutations.Updated)+len(stRes.Mutations.Removed) > 0
	out := ResetPatchResult{
		Unchanged:   !changed,
		Reverse:     reverse,
		Generated:   *dRes.Patch,
		StageResult: stRes,
		Notices:     slices.Clone(dRes.Notices),
	}
	if changed {
		recordCompletedStep(ctx, opts.Events, &out.Steps, "ResetPatch", "partial-reset", fmt.Sprintf("%d paths", len(stRes.Mutations.Added)+len(stRes.Mutations.Updated)+len(stRes.Mutations.Removed)))
	}
	return out, nil
}

// RestorePatchOptions configures [RestorePatch].
type RestorePatchOptions struct {
	Source               string
	SourceTree           object.Tree
	Staged               bool
	Worktree             bool
	WorktreeOnlyFallback bool
	HunkSelector         patch.HunkSelector
	ContextLines         int
	CommandPrefix        string
	Pathspecs            []string
	Selector             diff.Selector
	GlobCompiler         pattern.GlobCompiler
	Attrs                attr.Reader
	Filter               worktree.Filter
	ReadOnly             worktree.ReadOnlyRule
	PathValidator        index.EntryValidator
	Drivers              map[string]driver.Driver
	DateParser           revparse.DateParser
	AllowPromisorFetch   bool
	LockWaitBound        time.Duration
	Events               EventSink
}

// DefaultRestorePatchOptions returns default [RestorePatchOptions]
// (`Worktree: true`, `ContextLines: 3`).
func DefaultRestorePatchOptions() RestorePatchOptions {
	return RestorePatchOptions{
		Worktree:     true,
		ContextLines: 3,
	}
}

// RestorePatchResult reports the outcome of [RestorePatch].
type RestorePatchResult struct {
	Unchanged         bool
	Reverse           bool
	Generated         patch.Patch
	IndexCheckFailed  bool
	IndexCheckError   error
	FellBackFilesOnly bool
	IndexResult       *worktree.PartialStageResult
	WorktreeResult    *worktree.ApplyPatchResult
	Notices           []string
	Steps             []StepRecord
}

// RestorePatch applies hunk-selected restoration to the index, working tree, or
// both.
func RestorePatch(ctx context.Context, target Target, opts RestorePatchOptions) (RestorePatchResult, error) {
	if ctx == nil {
		panic("porcelain/worktree: nil context.Context in RestorePatch is misuse")
	}
	updateWorktree := opts.Worktree
	updateIndex := opts.Staged
	if !updateWorktree && !updateIndex {
		updateWorktree = true
	}
	wt, err := target.requireWorktree("RestorePatch", updateWorktree, true)
	if err != nil {
		return RestorePatchResult{}, err
	}
	if !hasHunkSelector(opts.HunkSelector) {
		return RestorePatchResult{}, &InvalidOptionsError{
			Operation: "RestorePatch",
			Option:    "HunkSelector",
			Reason:    "non-nil HunkSelector is required",
		}
	}
	if opts.ContextLines < 0 {
		return RestorePatchResult{}, &InvalidOptionsError{
			Operation: "RestorePatch",
			Option:    "ContextLines",
			Value:     fmt.Sprintf("%d", opts.ContextLines),
			Reason:    "ContextLines must be non-negative",
		}
	}
	if opts.LockWaitBound < 0 {
		return RestorePatchResult{}, &InvalidOptionsError{
			Operation: "RestorePatch",
			Option:    "LockWaitBound",
			Reason:    "LockWaitBound must be non-negative",
		}
	}
	if opts.Source != "" && opts.SourceTree != nil {
		return RestorePatchResult{}, &InvalidOptionsError{
			Operation: "RestorePatch",
			Option:    "Source",
			Reason:    "Source and SourceTree cannot both be set",
		}
	}
	if opts.SourceTree != nil && opts.SourceTree.Format() != wt.Format() {
		return RestorePatchResult{}, &object.FormatMismatchError{Expected: wt.Format(), Actual: opts.SourceTree.Format()}
	}
	if _, _, err := compilePathspecs(ctx, "RestorePatch", opts.CommandPrefix, opts.Pathspecs, opts.Selector, opts.GlobCompiler, opts.Attrs); err != nil {
		return RestorePatchResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return RestorePatchResult{}, err
	}

	diffTgt, err := porcdiff.ForWorktree(wt)
	if err != nil {
		return RestorePatchResult{}, err
	}
	dOpts := basePatchDiffOptions("RestorePatch", opts.Events, opts.CommandPrefix, opts.Pathspecs, opts.Selector, opts.GlobCompiler, opts.Attrs, opts.Filter, opts.Drivers, opts.ContextLines)

	var reverse bool
	hasExplicitSource := opts.Source != "" || opts.SourceTree != nil

	if !updateIndex && !hasExplicitSource {
		// Index-source file restoration: `index -> files` applied in reverse.
		dOpts.Mode = porcdiff.ModeIndexToWorktree
		reverse = true
	} else {
		srcTree, explicitNonHead, sErr := resolvePatchSourceTree(ctx, target, "RestorePatch", opts.Source, opts.SourceTree, opts.DateParser, opts.AllowPromisorFetch)
		if sErr != nil {
			return RestorePatchResult{}, sErr
		}
		dOpts.Old = porcdiff.TreeEndpoint(srcTree)
		if updateWorktree {
			dOpts.Mode = porcdiff.ModeTreeToWorktree
		} else {
			dOpts.Mode = porcdiff.ModeTreeToIndex
		}
		if explicitNonHead {
			// Present equivalent forward `destination -> source` change.
			dOpts.Swap = true
			reverse = false
		} else {
			reverse = true
		}
	}

	dRes, err := porcdiff.Diff(ctx, diffTgt, dOpts)
	if err != nil {
		return RestorePatchResult{}, err
	}
	if dRes.Patch == nil || len(dRes.Patch.Files) == 0 {
		return RestorePatchResult{Unchanged: true, Reverse: reverse, Notices: slices.Clone(dRes.Notices)}, nil
	}

	out := RestorePatchResult{
		Reverse:   reverse,
		Generated: *dRes.Patch,
		Notices:   slices.Clone(dRes.Notices),
	}

	allowZeroCtx := dOpts.Content.Lines.ContextLines == 0

	// Case 1: Index-only restore (`Staged && !Worktree`).
	if updateIndex && !updateWorktree {
		psOpts := worktree.DefaultPartialStageOptions()
		psOpts.Patch = *dRes.Patch
		psOpts.Apply.Reverse = reverse
		psOpts.Apply.HunkSelector = opts.HunkSelector
		psOpts.Apply.AllowZeroContext = allowZeroCtx
		psOpts.Filter = opts.Filter
		psOpts.LockWaitBound = opts.LockWaitBound

		stRes, sErr := wt.PartialStage(ctx, psOpts)
		if sErr != nil {
			return out, sErr
		}
		out.IndexResult = &stRes
		changed := len(stRes.Mutations.Added)+len(stRes.Mutations.Updated)+len(stRes.Mutations.Removed) > 0
		out.Unchanged = !changed
		if changed {
			recordCompletedStep(ctx, opts.Events, &out.Steps, "RestorePatch", "restore-index-patch", fmt.Sprintf("%d paths", len(stRes.Mutations.Added)+len(stRes.Mutations.Updated)+len(stRes.Mutations.Removed)))
		}
		return out, nil
	}

	// Case 2: Worktree-only restore (`Worktree && !Staged`).
	if updateWorktree && !updateIndex {
		apOpts := worktree.DefaultApplyPatchOptions()
		apOpts.Patch = *dRes.Patch
		apOpts.Apply.TargetProfile = patch.TargetFiles
		apOpts.Apply.Reverse = reverse
		apOpts.Apply.HunkSelector = opts.HunkSelector
		apOpts.Apply.AllowZeroContext = allowZeroCtx
		apOpts.Filter = opts.Filter
		apOpts.ReadOnly = opts.ReadOnly
		apOpts.PathValidator = opts.PathValidator
		apOpts.LockWaitBound = opts.LockWaitBound

		apRes, aErr := wt.ApplyPatch(ctx, apOpts)
		if aErr != nil {
			return out, aErr
		}
		out.WorktreeResult = &apRes
		changed := len(apRes.FileInstall.WrittenPaths)+len(apRes.FileInstall.RemovedPaths) > 0
		out.Unchanged = !changed
		if changed {
			recordCompletedStep(ctx, opts.Events, &out.Steps, "RestorePatch", "restore-worktree-patch", fmt.Sprintf("%d paths", len(apRes.FileInstall.WrittenPaths)+len(apRes.FileInstall.RemovedPaths)))
		}
		return out, nil
	}

	// Case 3: Both Staged and Worktree selected: Invoke `HunkSelector` once while
	// checking against worktree files (`CheckOnly: true`), recording exact per-file
	// hunk selections so we replay the identical selection against the cached index
	// (`CheckOnly: true`) separately without requiring whole-file index/file
	// equality!
	recorded := make(map[int]patch.HunkSelection)
	recordingSel := patch.HunkSelectorFunc(func(sCtx context.Context, req patch.HunkSelectionRequest) (patch.HunkSelection, error) {
		ans, sErr := opts.HunkSelector.SelectPatchHunks(sCtx, req)
		if sErr == nil {
			recorded[req.PatchOrdinal] = ans
		}
		return ans, sErr
	})
	replaySel := patch.HunkSelectorFunc(func(_ context.Context, req patch.HunkSelectionRequest) (patch.HunkSelection, error) {
		if ans, ok := recorded[req.PatchOrdinal]; ok {
			return ans, nil
		}
		return patch.HunkSelection{Selected: false}, nil
	})

	fileCheckOpts := worktree.DefaultApplyPatchOptions()
	fileCheckOpts.Patch = *dRes.Patch
	fileCheckOpts.Apply.TargetProfile = patch.TargetFiles
	fileCheckOpts.Apply.Reverse = reverse
	fileCheckOpts.Apply.CheckOnly = true
	fileCheckOpts.Apply.HunkSelector = recordingSel
	fileCheckOpts.Apply.AllowZeroContext = allowZeroCtx
	fileCheckOpts.Filter = opts.Filter
	fileCheckOpts.ReadOnly = opts.ReadOnly
	fileCheckOpts.PathValidator = opts.PathValidator
	fileCheckOpts.LockWaitBound = opts.LockWaitBound

	if _, fErr := wt.ApplyPatch(ctx, fileCheckOpts); fErr != nil {
		return out, fErr
	}

	idxCheckOpts := worktree.DefaultApplyPatchOptions()
	idxCheckOpts.Patch = *dRes.Patch
	idxCheckOpts.Apply.TargetProfile = patch.TargetCached
	idxCheckOpts.Apply.Reverse = reverse
	idxCheckOpts.Apply.CheckOnly = true
	idxCheckOpts.Apply.HunkSelector = replaySel
	idxCheckOpts.Apply.AllowZeroContext = allowZeroCtx
	idxCheckOpts.Filter = opts.Filter
	idxCheckOpts.PathValidator = opts.PathValidator
	idxCheckOpts.LockWaitBound = opts.LockWaitBound

	_, idxCheckErr := wt.ApplyPatch(ctx, idxCheckOpts)
	if idxCheckErr != nil {
		out.IndexCheckFailed = true
		out.IndexCheckError = idxCheckErr
		if !opts.WorktreeOnlyFallback {
			return out, idxCheckErr
		}
		out.FellBackFilesOnly = true
		emitNotice(ctx, opts.Events, &out.Notices, "RestorePatch", "check-index", "", "selected hunks do not apply cleanly to index; applying to worktree files only")
	}

	// Both checks passed (or WorktreeOnlyFallback authorized files-only install)!
	if !out.IndexCheckFailed {
		psOpts := worktree.DefaultPartialStageOptions()
		psOpts.Patch = *dRes.Patch
		psOpts.Apply.Reverse = reverse
		psOpts.Apply.HunkSelector = replaySel
		psOpts.Apply.AllowZeroContext = allowZeroCtx
		psOpts.Filter = opts.Filter
		psOpts.LockWaitBound = opts.LockWaitBound

		stRes, sErr := wt.PartialStage(ctx, psOpts)
		if sErr != nil {
			return out, sErr
		}
		out.IndexResult = &stRes
		recordCompletedStep(ctx, opts.Events, &out.Steps, "RestorePatch", "restore-index-patch", fmt.Sprintf("%d paths", len(stRes.Mutations.Added)+len(stRes.Mutations.Updated)+len(stRes.Mutations.Removed)))
	}

	apOpts := worktree.DefaultApplyPatchOptions()
	apOpts.Patch = *dRes.Patch
	apOpts.Apply.TargetProfile = patch.TargetFiles
	apOpts.Apply.Reverse = reverse
	apOpts.Apply.HunkSelector = replaySel
	apOpts.Apply.AllowZeroContext = allowZeroCtx
	apOpts.Filter = opts.Filter
	apOpts.ReadOnly = opts.ReadOnly
	apOpts.PathValidator = opts.PathValidator
	apOpts.LockWaitBound = opts.LockWaitBound

	apRes, aErr := wt.ApplyPatch(ctx, apOpts)
	if aErr != nil {
		var applied []string
		if out.IndexResult != nil {
			applied = append(applied, out.IndexResult.Mutations.Updated...)
		}
		return out, &PhaseFailureError{
			Operation:    "RestorePatch",
			Phase:        "restore-worktree-patch",
			AppliedPaths: applied,
			Steps:        slices.Clone(out.Steps),
			Notices:      slices.Clone(out.Notices),
			Cause:        aErr,
		}
	}
	out.WorktreeResult = &apRes
	changed := len(apRes.FileInstall.WrittenPaths)+len(apRes.FileInstall.RemovedPaths) > 0 ||
		(out.IndexResult != nil && len(out.IndexResult.Mutations.Added)+len(out.IndexResult.Mutations.Updated)+len(out.IndexResult.Mutations.Removed) > 0)
	out.Unchanged = !changed
	if len(apRes.FileInstall.WrittenPaths)+len(apRes.FileInstall.RemovedPaths) > 0 {
		recordCompletedStep(ctx, opts.Events, &out.Steps, "RestorePatch", "restore-worktree-patch", fmt.Sprintf("%d paths", len(apRes.FileInstall.WrittenPaths)+len(apRes.FileInstall.RemovedPaths)))
	}
	return out, nil
}

// CommitPatchOptions configures [CommitPatch].
type CommitPatchOptions struct {
	HunkSelector  patch.HunkSelector
	Commit        worktree.CommitOptions
	ContextLines  int
	CommandPrefix string
	Pathspecs     []string
	Selector      diff.Selector
	GlobCompiler  pattern.GlobCompiler
	Attrs         attr.Reader
	Drivers       map[string]driver.Driver
	Events        EventSink
}

// DefaultCommitPatchOptions returns default [CommitPatchOptions] initialized
// with [worktree.DefaultCommitOptions] (`Mode: worktree.PrepExclusiveHeldIndex`).
func DefaultCommitPatchOptions() CommitPatchOptions {
	co := worktree.DefaultCommitOptions()
	co.Mode = worktree.PrepExclusiveHeldIndex
	return CommitPatchOptions{
		Commit:       co,
		ContextLines: 3,
	}
}

// CommitPatchResult reports the outcome of [CommitPatch].
type CommitPatchResult struct {
	Generated    patch.Patch
	PatchReport  patch.ApplicationReport
	CommitResult worktree.CommitResult
	Notices      []string
	Steps        []StepRecord
}

// CommitPatch computes hunk-selected forward index-to-worktree changes inside
// the held, unpublished candidate index of [worktree.PrepExclusiveHeldIndex]
// (preserving previously staged changes and leaving the live index untouched on
// refusal or commit failure), commits from that candidate, and installs the
// candidate index only upon successful commitment.
func CommitPatch(ctx context.Context, target Target, opts CommitPatchOptions) (CommitPatchResult, error) {
	if ctx == nil {
		panic("porcelain/worktree: nil context.Context in CommitPatch is misuse")
	}
	wt, err := target.requireWorktree("CommitPatch", true, true)
	if err != nil {
		return CommitPatchResult{}, err
	}
	if !hasHunkSelector(opts.HunkSelector) {
		return CommitPatchResult{}, &InvalidOptionsError{
			Operation: "CommitPatch",
			Option:    "HunkSelector",
			Reason:    "non-nil HunkSelector is required",
		}
	}
	if opts.ContextLines < 0 {
		return CommitPatchResult{}, &InvalidOptionsError{
			Operation: "CommitPatch",
			Option:    "ContextLines",
			Value:     fmt.Sprintf("%d", opts.ContextLines),
			Reason:    "ContextLines must be non-negative",
		}
	}
	if _, _, err := compilePathspecs(ctx, "CommitPatch", opts.CommandPrefix, opts.Pathspecs, opts.Selector, opts.GlobCompiler, opts.Attrs); err != nil {
		return CommitPatchResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return CommitPatchResult{}, err
	}

	var capturedPatch patch.Patch
	var capturedRep patch.ApplicationReport
	var capturedNotices []string

	coOpts := opts.Commit
	coOpts.Mode = worktree.PrepExclusiveHeldIndex
	coOpts.CandidateStager = worktree.CandidateStagerFunc(func(
		sCtx context.Context,
		candidate *index.Index,
		ws worktree.Workspace,
		objs object.Reader,
	) ([]object.Object, error) {
		diffTgt, dErr := porcdiff.ForStores(objs, wt.References(), wt.Format())
		if dErr != nil {
			return nil, dErr
		}
		diffTgt = diffTgt.WithHeadRef(wt.HeadRef()).WithIndex(staticIndexReaderAdapter{fmt: wt.Format(), idx: candidate}).WithWorkspace(ws)

		fl := coOpts.Filter
		if fl == nil {
			fl = wt.Filter()
		}
		dOpts := basePatchDiffOptions("CommitPatch", opts.Events, opts.CommandPrefix, opts.Pathspecs, opts.Selector, opts.GlobCompiler, opts.Attrs, fl, opts.Drivers, opts.ContextLines)
		dOpts.Mode = porcdiff.ModeIndexToWorktree
		dOpts.IntentToAddVisible = true

		dRes, dErr := porcdiff.Diff(sCtx, diffTgt, dOpts)
		if dErr != nil {
			return nil, dErr
		}
		capturedNotices = slices.Clone(dRes.Notices)
		if dRes.Patch == nil || len(dRes.Patch.Files) == 0 {
			return nil, nil
		}
		capturedPatch = *dRes.Patch

		apOpts := patch.DefaultApplyOptions()
		apOpts.Format = wt.Format()
		apOpts.TargetProfile = patch.TargetCached
		apOpts.HunkSelector = opts.HunkSelector
		apOpts.AllowZeroContext = dOpts.Content.Lines.ContextLines == 0

		p := *dRes.Patch
		if !p.Format.Valid() {
			p.Format = wt.Format()
		}
		rep, aErr := patch.Apply(sCtx, worktree.NewIndexTargetSource(candidate, objs), objs, p, apOpts)
		if aErr != nil {
			return nil, aErr
		}
		capturedRep = rep

		var newObjs []object.Object
		for _, po := range rep.Paths {
			if !po.NewPresent {
				candidate.Remove(po.OldPath)
				continue
			}
			dstPath := po.EffectivePath()
			if po.OldPresent && po.OldPath != "" && po.OldPath != dstPath {
				candidate.Remove(po.OldPath)
			}
			var targetID object.ID
			mode := po.NewMode
			if mode == 0 {
				mode = object.ModeRegular
			}
			if mode == object.ModeGitlink {
				targetID = po.ResultGitlinkID
			} else if po.HasResultContent {
				bObj, bErr := object.NewBlob(sCtx, wt.Format(), object.NewBytesContent(po.ResultContent))
				if bErr != nil {
					return nil, bErr
				}
				newObjs = append(newObjs, bObj)
				targetID = bObj.ID()
			} else if oldEnt, ok := candidate.Entry(dstPath); ok {
				targetID = oldEnt.ID
			}
			if _, sErr := candidate.SetWithOptions(index.Entry{
				Path:  dstPath,
				Mode:  mode,
				ID:    targetID,
				Stage: index.StageMerged,
				Flags: index.Flags{IntentToAdd: po.IntentToAdd},
			}, index.SetOptions{ReplaceDirectoryFile: true, KeepStat: true}); sErr != nil {
				return nil, sErr
			}
		}
		return newObjs, nil
	})

	cRes, err := wt.Commit(ctx, coOpts)
	if err != nil {
		return CommitPatchResult{
			Generated:   capturedPatch,
			PatchReport: capturedRep,
			Notices:     capturedNotices,
		}, err
	}

	out := CommitPatchResult{
		Generated:    capturedPatch,
		PatchReport:  capturedRep,
		CommitResult: cRes,
		Notices:      capturedNotices,
	}
	recordCompletedStep(ctx, opts.Events, &out.Steps, "CommitPatch", "commit-held-index", cRes.ID().String())
	return out, nil
}
