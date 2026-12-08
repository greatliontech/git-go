package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/revision"
)

// StashUntrackedMode selects whether [Worktree.CaptureStash] omits untracked
// files (`H, I`), captures untracked non-ignored files (`H, I, U`), or captures
// all unrecorded files including ignored files (`H, I, U`).
type StashUntrackedMode uint8

const (
	// StashUntrackedNone captures tracked content only (2-parent stash `H, I`).
	StashUntrackedNone StashUntrackedMode = 0
	// StashUntrackedOnly captures untracked non-ignored files in a 3rd parent `U`.
	StashUntrackedOnly StashUntrackedMode = 1
	// StashUntrackedAll captures untracked and ignored files in a 3rd parent `U`.
	StashUntrackedAll StashUntrackedMode = 2
)

// Valid reports whether m is a defined [StashUntrackedMode].
func (m StashUntrackedMode) Valid() bool {
	return m <= StashUntrackedAll
}

// CaptureStashOptions configures pure Tier 1 [Worktree.CaptureStash].
type CaptureStashOptions struct {
	Message            string
	StagedOnly         bool
	UntrackedMode      StashUntrackedMode
	Items              []AddItem
	HunkSelector       patch.HunkSelector
	Author             *merge.Actor
	Committer          *merge.Actor
	IdentityResolver   merge.IdentityResolver
	Clock              object.Clock
	Encoding           string
	RepairUTF8         bool
	AbbrevLen          int
	Abbreviator        object.IDAbbreviator
	Filter             Filter
	Ignore             Ignore
	PathValidator      index.EntryValidator
	NestedRepoResolver NestedRepoResolver
	LockWaitBound      time.Duration
}

// DefaultCaptureStashOptions returns standard [CaptureStashOptions] with
// [DotGitNestedRepoResolver].
func DefaultCaptureStashOptions() CaptureStashOptions {
	return CaptureStashOptions{
		NestedRepoResolver: DotGitNestedRepoResolver(),
	}
}

// CaptureStashResult holds the built and persisted 2/3-parent stash commits and
// trees (or `NoChanges: true` when nothing matched eligible changes) without
// modifying `refs/stash`, `HEAD`, the index, or workspace files.
type CaptureStashResult struct {
	NoChanges       bool
	StashCommit     object.Commit
	HeadCommit      object.Commit
	IndexCommit     object.Commit
	UntrackedCommit object.Commit
	WorktreeTree    object.Tree
	IndexTree       object.Tree
	UntrackedTree   object.Tree
	Message         []byte
	PersistedIDs    []object.ID
	CapturedPaths   []string
	UntrackedPaths  []string
}

func isASCIISpaceStash(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\v', '\f', '\r':
		return true
	default:
		return false
	}
}

// formatOnelineSubject formats a commit message's first non-blank paragraph as
// a single-line subject by skipping leading blank lines, joining consecutive
// non-blank lines with single spaces, and stripping trailing ASCII whitespace.
func formatOnelineSubject(msg []byte) string {
	s := msg
	// 1. Skip leading blank lines.
	for len(s) > 0 {
		nl := bytes.IndexByte(s, '\n')
		var line []byte
		var lineLen int
		if nl >= 0 {
			line = s[:nl+1]
			lineLen = nl + 1
		} else {
			line = s
			lineLen = len(s)
		}
		trimmed := line
		for len(trimmed) > 0 && isASCIISpaceStash(trimmed[len(trimmed)-1]) {
			trimmed = trimmed[:len(trimmed)-1]
		}
		if len(trimmed) > 0 {
			break
		}
		s = s[lineLen:]
	}
	// 2. Join consecutive non-blank lines with single space, stripping trailing isspace.
	var sb strings.Builder
	first := true
	for len(s) > 0 {
		nl := bytes.IndexByte(s, '\n')
		var line []byte
		var advance int
		if nl >= 0 {
			line = s[:nl+1]
			advance = nl + 1
		} else {
			line = s
			advance = len(s)
		}
		s = s[advance:]
		end := len(line)
		for end > 0 && isASCIISpaceStash(line[end-1]) {
			end--
		}
		if end == 0 {
			break
		}
		if !first {
			sb.WriteByte(' ')
		}
		sb.Write(line[:end])
		first = false
	}
	return sb.String()
}

// CaptureStash captures tracked (and optional untracked/ignored) changes from w
// into a persisted 2-parent (`H, I`) or 3-parent (`H, I, U`) stash commit `W`
// without modifying `refs/stash`, `HEAD`, the live index, or workspace files.
func (w *Worktree) CaptureStash(ctx context.Context, opts CaptureStashOptions) (CaptureStashResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.CaptureStash is misuse")
	}
	if !opts.UntrackedMode.Valid() {
		return CaptureStashResult{}, &InvalidOptionsError{
			Option: "UntrackedMode",
			Value:  fmt.Sprintf("%d", opts.UntrackedMode),
			Reason: "unrecognized StashUntrackedMode",
		}
	}
	if fn, ok := opts.HunkSelector.(patch.HunkSelectorFunc); ok && fn == nil {
		return CaptureStashResult{}, &InvalidOptionsError{
			Option: "HunkSelector",
			Reason: "nil HunkSelectorFunc",
		}
	}
	// staged-only or patch mode combined with untracked/ignored inclusion is
	// refused upfront!
	if opts.HunkSelector != nil && opts.UntrackedMode != StashUntrackedNone {
		return CaptureStashResult{}, &InvalidOptionsError{
			Option: "UntrackedMode",
			Reason: "hunk-filtered stash capture cannot be combined with untracked or ignored file inclusion",
		}
	}
	if opts.StagedOnly && opts.HunkSelector == nil && opts.UntrackedMode != StashUntrackedNone {
		return CaptureStashResult{}, &InvalidOptionsError{
			Option: "UntrackedMode",
			Reason: "staged-only stash capture cannot be combined with untracked or ignored file inclusion",
		}
	}
	if err := ctx.Err(); err != nil {
		return CaptureStashResult{}, err
	}
	return w.captureStashInternal(ctx, opts, false)
}

func (w *Worktree) captureStashInternal(
	ctx context.Context,
	opts CaptureStashOptions,
	opAlreadyLocked bool,
) (CaptureStashResult, error) {
	if !opAlreadyLocked {
		unlockOp, err := w.acquireOpLock(ctx, opts.LockWaitBound)
		if err != nil {
			return CaptureStashResult{}, err
		}
		defer unlockOp()
	}

	branch, detached, unborn, headID, headTree, err := w.resolveHeadState(ctx)
	if err != nil {
		return CaptureStashResult{}, err
	}
	if unborn || !headID.IsSet() || headTree == nil {
		return CaptureStashResult{}, &StashPreconditionError{
			Operation: "capture",
			Reason:    "cannot capture stash without an initial HEAD commit",
		}
	}
	hObj, err := w.objs.Object(ctx, headID)
	if err != nil {
		return CaptureStashResult{}, err
	}
	headCommit, ok := hObj.(object.Commit)
	if !ok {
		return CaptureStashResult{}, &object.UnexpectedObjectTypeError{ID: headID, Expected: object.KindCommit, Actual: hObj.Kind()}
	}
	headCommit = object.BindReader(headCommit, w.objs).(object.Commit)

	curIdx, err := w.Index(ctx)
	if err != nil {
		return CaptureStashResult{}, err
	}
	if err := checkIndexUnmerged(curIdx); err != nil {
		return CaptureStashResult{}, &StashPreconditionError{
			Operation: "capture",
			Reason:    "cannot capture stash with unmerged index entries",
			Cause:     err,
		}
	}

	fl := opts.Filter
	if fl == nil {
		fl = w.filter
	}
	if fn, ok := fl.(FilterFunc); ok && fn == nil {
		fl = nil
	}
	ig := opts.Ignore
	if ig == nil {
		ig = w.ignore
	}
	if fn, ok := ig.(IgnoreFunc); ok && fn == nil {
		ig = nil
	}
	validator := normEntryValidator(opts.PathValidator)
	if validator == nil {
		validator = w.PathValidator()
	}
	nestedRes := normNestedRepoResolver(opts.NestedRepoResolver)

	// Validate explicit pathspec matches tracked entries when untracked inclusion
	// is disabled.
	if len(opts.Items) > 0 && opts.UntrackedMode == StashUntrackedNone {
		var unmatched []string
		for _, it := range opts.Items {
			matched := false
			for _, e := range curIdx.Entries() {
				if e.Mode == object.ModeDir {
					continue
				}
				m, mErr := matchAddItem(ctx, it, e.Path, subjectKindForMode(e.Mode))
				if mErr != nil {
					return CaptureStashResult{}, mErr
				}
				if m {
					matched = true
					break
				}
			}
			if !matched && headTree != nil {
				var hFlat []StagedEntryView
				if cErr := collectFlatTreeEntries(ctx, w.objs, headTree, "", nil, &hFlat); cErr == nil {
					for _, he := range hFlat {
						m, mErr := matchAddItem(ctx, it, he.Path, subjectKindForMode(he.Mode))
						if mErr != nil {
							return CaptureStashResult{}, mErr
						}
						if m {
							matched = true
							break
						}
					}
				}
			}
			if !matched {
				unmatched = append(unmatched, it.displayString())
			}
		}
		if len(unmatched) > 0 {
			return CaptureStashResult{}, &StashPreconditionError{
				Operation: "capture",
				Items:     unmatched,
				Reason:    fmt.Sprintf("pathspec %v did not match any tracked files", unmatched),
			}
		}
	}

	memCollector := newInMemoryObjectCollector(w.format, w.objs)
	iTree, err := curIdx.BuildTree(ctx, memCollector)
	if err != nil {
		return CaptureStashResult{}, err
	}

	// Build `W` tree according to patch mode, staged-only mode, or ordinary mode!
	var wTree object.Tree
	var capturedPaths []string

	if opts.HunkSelector != nil {
		// Hunk-filtered capture: Compare H to selected tracked worktree content after
		// inbound conversion, apply selected hunks to H to construct W's tree, and fail
		// with `StashSelectionEmptyError` when zero changes are selected!
		wCandIdx := index.New(w.format)
		if err := wCandIdx.LoadTree(ctx, bindTree(headTree, w.objs)); err != nil {
			return CaptureStashResult{}, err
		}
		// Build a candidate workspace-tracked index from curIdx + workspace edits
		// on tracked paths so we can diff H -> tracked worktree!
		wtTrackedIdx := curIdx.Clone()
		stagedBlobs, sErr := w.stageSelectedPathsIntoIndex(ctx, wtTrackedIdx, opts.Items, true, nil, fl, validator)
		if sErr != nil {
			return CaptureStashResult{}, sErr
		}
		if len(stagedBlobs) > 0 {
			if err := memCollector.Persist(ctx, stagedBlobs...); err != nil {
				return CaptureStashResult{}, err
			}
		}
		wtTrackedTree, tErr := wtTrackedIdx.BuildTree(ctx, memCollector)
		if tErr != nil {
			return CaptureStashResult{}, tErr
		}
		rawDiffs, dErr := diff.Trees(ctx, bindTree(headTree, memCollector), bindTree(wtTrackedTree, memCollector), diff.DefaultTreeWalkOptions())
		if dErr != nil {
			return CaptureStashResult{}, dErr
		}
		// Filter rawDiffs by opts.Items if provided:
		var filteredDiffs []diff.TreeDifference
		for _, td := range rawDiffs {
			p := td.Path
			if len(opts.Items) > 0 {
				okItem := false
				for _, it := range opts.Items {
					m, mErr := matchAddItem(ctx, it, p, diff.SubjectRegular)
					if mErr != nil {
						return CaptureStashResult{}, mErr
					}
					if m {
						okItem = true
						break
					}
				}
				if !okItem {
					continue
				}
			}
			filteredDiffs = append(filteredDiffs, td)
		}
		if len(filteredDiffs) == 0 {
			return CaptureStashResult{}, &StashSelectionEmptyError{Reason: "no tracked changes available for hunk selection"}
		}
		buildOpts := patch.DefaultBuildOptions()
		buildOpts.Render.Format = w.format
		buildOpts.Source = diff.ReaderContentSource(memCollector)
		buildOpts.Render.BinaryPayload = true
		builtPatch, bErr := patch.Build(ctx, filteredDiffs, buildOpts)
		if bErr != nil {
			return CaptureStashResult{}, bErr
		}
		applyOpts := patch.DefaultApplyOptions()
		applyOpts.Format = w.format
		applyOpts.AllowEmpty = true
		applyOpts.HunkSelector = opts.HunkSelector
		rep, aErr := patch.Apply(ctx, patch.TreeTargetSource(bindTree(headTree, memCollector), memCollector), memCollector, builtPatch, applyOpts)
		if aErr != nil {
			return CaptureStashResult{}, aErr
		}
		if rep.SelectedCount == 0 || len(rep.Paths) == 0 {
			return CaptureStashResult{}, &StashSelectionEmptyError{Reason: "hunk selector selected zero changes"}
		}
		treeInst, iErr := patch.InstallTree(ctx, w.format, bindTree(headTree, memCollector), memCollector, memCollector, rep)
		if iErr != nil {
			return CaptureStashResult{}, iErr
		}
		if treeInst.RootID == headTree.ID() {
			return CaptureStashResult{}, &StashSelectionEmptyError{Reason: "selected hunks produced no change relative to HEAD"}
		}
		wTree = treeInst.Tree
		for _, po := range rep.Paths {
			capturedPaths = append(capturedPaths, po.EffectivePath())
		}
	} else if opts.StagedOnly {
		// Staged-only capture: W uses I's tree!
		if iTree.ID() == headTree.ID() {
			return CaptureStashResult{NoChanges: true}, nil
		}
		wTree = iTree
	} else {
		// Ordinary capture: save entire index tree as I, derive W from I with selected
		// tracked file changes and deletions applied!
		wIdx := curIdx.Clone()
		stagedBlobs, sErr := w.stageSelectedPathsIntoIndexOpts(
			ctx,
			wIdx,
			opts.Items,
			true,
			opts.UntrackedMode == StashUntrackedNone,
			nil,
			fl,
			validator,
		)
		if sErr != nil {
			return CaptureStashResult{}, sErr
		}
		if len(stagedBlobs) > 0 {
			if err := memCollector.Persist(ctx, stagedBlobs...); err != nil {
				return CaptureStashResult{}, err
			}
		}
		wTree, err = wIdx.BuildTree(ctx, memCollector)
		if err != nil {
			return CaptureStashResult{}, err
		}
	}

	// Collect untracked/ignored files for `U` when `UntrackedMode !=
	// StashUntrackedNone`.
	var uTree object.Tree
	var untrackedPaths []string
	if opts.UntrackedMode != StashUntrackedNone {
		trackedPaths := make(map[string]struct{})
		submodulePaths := make(map[string]struct{})
		for _, e := range curIdx.Entries() {
			if e.Mode == object.ModeDir {
				continue
			}
			trackedPaths[e.Path] = struct{}{}
			if e.Mode == object.ModeGitlink {
				submodulePaths[e.Path] = struct{}{}
			}
		}
		uIdx := index.New(w.format)
		if validator != nil {
			uIdx.SetValidator(validator)
		}
		if w.ws != nil {
			props := w.ws.Properties()
			var walkU func(dir string, ancIgnored bool) error
			walkU = func(dir string, ancIgnored bool) error {
				entries, rErr := w.ws.ReadDir(ctx, dir)
				if rErr != nil {
					if errors.Is(rErr, ErrNoEntry) {
						return nil
					}
					return rErr
				}
				for _, ent := range entries {
					rel := joinRelPath(dir, ent.Name)
					if ent.Kind == KindDirectory {
						if _, isSub := submodulePaths[rel]; isSub {
							continue
						}
						// Do not descend into nested repositories.
						var isNested bool
						if nestedRes != nil {
							_, isNested, err = nestedRes.ResolveNestedRepo(ctx, w.ws, rel)
							if err != nil {
								return err
							}
						}
						if isNested {
							continue
						}
						dIgn := ancIgnored
						if !dIgn && ig != nil {
							dIgn, err = ig.IsIgnored(ctx, rel, true)
							if err != nil {
								return err
							}
						}
						if err := walkU(rel, dIgn); err != nil {
							return err
						}
						continue
					}
					if _, isTr := trackedPaths[rel]; isTr {
						continue
					}
					fIgn := ancIgnored
					if !fIgn && ig != nil {
						fIgn, err = ig.IsIgnored(ctx, rel, false)
						if err != nil {
							return err
						}
					}
					if fIgn && opts.UntrackedMode == StashUntrackedOnly {
						continue
					}
					if len(opts.Items) > 0 {
						matched := false
						for _, it := range opts.Items {
							m, mErr := matchAddItem(ctx, it, rel, diff.SubjectRegular)
							if mErr != nil {
								return mErr
							}
							if m {
								matched = true
								break
							}
						}
						if !matched {
							continue
						}
					}
					var mode object.Mode
					var raw []byte
					switch ent.Kind {
					case KindSymlink:
						mode = object.ModeSymlink
						t, lErr := w.ws.Readlink(ctx, rel)
						if lErr != nil {
							return lErr
						}
						raw = []byte(t)
					case KindRegular:
						if props.SupportsExecutable && ent.Executable {
							mode = object.ModeExecutable
						} else {
							mode = object.ModeRegular
						}
						raw, err = w.ws.ReadFile(ctx, rel)
						if err != nil {
							return err
						}
						if fl != nil {
							rc, cErr := fl.Convert(ctx, FilterRequest{Path: rel, Direction: FilterClean}, bytes.NewReader(raw))
							if cErr != nil {
								return cErr
							}
							conv, crErr := io.ReadAll(rc)
							ccErr := rc.Close()
							if jErr := errors.Join(crErr, ccErr); jErr != nil {
								return jErr
							}
							raw = conv
						}
					default:
						continue
					}
					if err := CheckWorktreePath(rel, mode, validator); err != nil {
						return err
					}
					bObj, bErr := object.NewBlob(ctx, w.format, object.NewBytesContent(raw))
					if bErr != nil {
						return bErr
					}
					if err := memCollector.Persist(ctx, bObj); err != nil {
						return err
					}
					if _, err := uIdx.SetWithOptions(index.Entry{
						Path:  rel,
						Mode:  mode,
						ID:    bObj.ID(),
						Stage: index.StageMerged,
					}, index.SetOptions{ReplaceDirectoryFile: true}); err != nil {
						return err
					}
					untrackedPaths = append(untrackedPaths, rel)
				}
				return nil
			}
			if err := walkU("", false); err != nil {
				return CaptureStashResult{}, err
			}
		}
		uTree, err = uIdx.BuildTree(ctx, memCollector)
		if err != nil {
			return CaptureStashResult{}, err
		}
	}

	// Check no-change rule:
	if opts.HunkSelector == nil {
		hasTrackedChange := false
		if len(opts.Items) > 0 {
			// Check whether selected paths differ between H and W:
			diffs, dErr := diff.Trees(ctx, bindTree(headTree, memCollector), bindTree(wTree, memCollector), diff.DefaultTreeWalkOptions())
			if dErr != nil {
				return CaptureStashResult{}, dErr
			}
			for _, td := range diffs {
				for _, it := range opts.Items {
					m, mErr := matchAddItem(ctx, it, td.Path, diff.SubjectRegular)
					if mErr != nil {
						return CaptureStashResult{}, mErr
					}
					if m {
						hasTrackedChange = true
						capturedPaths = append(capturedPaths, td.Path)
						break
					}
				}
			}
		} else {
			hasTrackedChange = wTree.ID() != headTree.ID() || iTree.ID() != headTree.ID()
		}
		if !hasTrackedChange && len(untrackedPaths) == 0 {
			return CaptureStashResult{NoChanges: true}, nil
		}
	}

	// Format B, A, S and exact `I`, `U`, and `W` messages.
	branchLabel := "(no branch)"
	if !detached && !branch.IsZero() {
		branchLabel = strings.TrimPrefix(branch.String(), "refs/heads/")
	}
	abbrevFn := opts.Abbreviator
	if abbrevFn == nil {
		minLen := opts.AbbrevLen
		if minLen == 0 {
			minLen = -1
		}
		var aErr error
		abbrevFn, aErr = object.NewIDAbbreviator(w.objs, minLen, 0, w.format)
		if aErr != nil {
			return CaptureStashResult{}, aErr
		}
	}
	shortHead, err := abbrevFn.AbbreviateID(ctx, headCommit.ID())
	if err != nil {
		return CaptureStashResult{}, err
	}
	headMsgBytes, err := readCommitMessageBytes(ctx, headCommit)
	if err != nil {
		return CaptureStashResult{}, err
	}
	headSubject := formatOnelineSubject(headMsgBytes)
	baseLabelLine := fmt.Sprintf("%s: %s", branchLabel, shortHead)
	if headSubject != "" {
		baseLabelLine += " " + headSubject
	}

	iMsg := []byte("index on " + baseLabelLine + "\n")
	uMsg := []byte("untracked files on " + baseLabelLine + "\n")
	var wMsg []byte
	if opts.Message == "" {
		// Default W message has NO trailing LF!
		wMsg = []byte("WIP on " + baseLabelLine)
	} else {
		// Custom message M preserves M's final-LF fact!
		wMsg = []byte("On " + branchLabel + ": " + opts.Message)
	}

	buildStashCommit := func(tree object.Tree, parents []object.Commit, msg []byte) (object.Commit, error) {
		prep, pErr := merge.PrepareCommit(ctx, memCollector, merge.PrepareCommitRequest{
			Format:            w.format,
			Tree:              tree,
			Parents:           parents,
			Author:            opts.Author,
			Committer:         opts.Committer,
			IdentityResolver:  opts.IdentityResolver,
			Clock:             opts.Clock,
			Message:           msg,
			CleanupMode:       merge.CleanupVerbatim,
			Encoding:          opts.Encoding,
			RepairUTF8:        opts.RepairUTF8,
			AllowEmpty:        true,
			AllowEmptyMessage: true,
		})
		if pErr != nil {
			return nil, pErr
		}
		if err := memCollector.Persist(ctx, prep.Commit); err != nil {
			return nil, err
		}
		return prep.Commit, nil
	}

	iCommit, err := buildStashCommit(iTree, []object.Commit{headCommit}, iMsg)
	if err != nil {
		return CaptureStashResult{}, err
	}
	wParents := []object.Commit{headCommit, iCommit}
	var uCommit object.Commit
	if opts.UntrackedMode != StashUntrackedNone {
		uCommit, err = buildStashCommit(uTree, nil, uMsg)
		if err != nil {
			return CaptureStashResult{}, err
		}
		wParents = append(wParents, uCommit)
	}
	wCommit, err := buildStashCommit(wTree, wParents, wMsg)
	if err != nil {
		return CaptureStashResult{}, err
	}

	// Persist all trees, blobs, and stash commits.
	allObjs := memCollector.objects()
	if err := w.objs.Persist(ctx, allObjs...); err != nil {
		return CaptureStashResult{}, err
	}
	persistedIDs := make([]object.ID, 0, len(allObjs))
	for _, o := range allObjs {
		persistedIDs = append(persistedIDs, o.ID())
	}

	return CaptureStashResult{
		StashCommit:     object.BindReader(wCommit, w.objs).(object.Commit),
		HeadCommit:      headCommit,
		IndexCommit:     object.BindReader(iCommit, w.objs).(object.Commit),
		UntrackedCommit: bindCommitOrNil(uCommit, w.objs),
		WorktreeTree:    bindTree(wTree, w.objs),
		IndexTree:       bindTree(iTree, w.objs),
		UntrackedTree:   bindTree(uTree, w.objs),
		Message:         wMsg,
		PersistedIDs:    persistedIDs,
		CapturedPaths:   capturedPaths,
		UntrackedPaths:  untrackedPaths,
	}, nil
}

func bindCommitOrNil(c object.Commit, r object.Reader) object.Commit {
	if c == nil || r == nil {
		return c
	}
	return object.BindReader(c, r).(object.Commit)
}

// ApplyStashOptions configures Tier 1 [Worktree.ApplyStash].
type ApplyStashOptions struct {
	StashID          object.ID
	RestoreIndex     bool
	OursLabel        string
	TheirsLabel      string
	BaseLabel        string
	AutostashOwner   OperationKind
	Merge            merge.TreeOptions
	Filter           Filter
	Ignore           Ignore
	ReadOnly         ReadOnlyRule
	PathValidator    index.EntryValidator
	UseStatCache     bool
	Stat             index.StatOptions
	ConflictRecorder ConflictRecorder
	AutoUpdateRerere bool
	LockWaitBound    time.Duration
}

// DefaultApplyStashOptions returns standard stash-application options
// initialized with [merge.DefaultTreeOptions] and stat-cache checks enabled.
func DefaultApplyStashOptions() ApplyStashOptions {
	return ApplyStashOptions{
		Merge:        merge.DefaultTreeOptions(),
		UseStatCache: true,
		Stat:         index.DefaultStatOptions(),
	}
}

// ApplyStashResult reports the outcome of [Worktree.ApplyStash].
type ApplyStashResult struct {
	StashCommitID       object.ID
	Clean               bool
	IndexRestored       bool
	IndexIncomplete     bool
	UntrackedRestored   bool
	UntrackedIncomplete bool
	SkippedUntracked    []UntrackedRestoreSkip
	AppliedTracked      []string
	RemovedTracked      []string
	AppliedUntracked    []string
	Conflicts           []merge.Conflict
	Notices             []merge.Notice
	AutoMergeID         object.ID
	PersistedIDs        []object.ID
}

type parsedStashCommits struct {
	wCommit object.Commit
	hCommit object.Commit
	iCommit object.Commit
	uCommit object.Commit
	wTree   object.Tree
	hTree   object.Tree
	iTree   object.Tree
	uTree   object.Tree
}

// InspectStashCommit validates and loads a 2- or 3-parent stash-like commit
// (`W` with parents `H`, `I`, and optional `U`), failing with
// [*InvalidStashError] if required stash fields or trees are absent.
func (w *Worktree) inspectStashCommit(ctx context.Context, id object.ID, strictTopology bool) (parsedStashCommits, error) {
	var out parsedStashCommits
	if !id.IsSet() || id.Format() != w.format || id.IsNull() {
		return out, &InvalidStashError{ID: id, Check: "id", Reason: "valid non-null stash commit ID is required"}
	}
	obj, err := w.objs.Object(ctx, id)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) {
			return out, &InvalidStashError{ID: id, Check: "lookup", Reason: "stash commit not found", Cause: err}
		}
		return out, err
	}
	peeled, err := revision.PeelNonTag(ctx, object.BindReader(obj, w.objs))
	if err != nil {
		return out, err
	}
	wc, ok := peeled.(object.Commit)
	if !ok {
		return out, &InvalidStashError{ID: id, Check: "kind", Reason: fmt.Sprintf("expected commit, got %s", peeled.Kind())}
	}
	parents, err := wc.Parents(ctx)
	if err != nil {
		return out, err
	}
	if len(parents) < 2 || len(parents) > 3 {
		return out, &InvalidStashError{
			ID:     wc.ID(),
			Check:  "parents",
			Reason: fmt.Sprintf("stash commit must have 2 or 3 parents, got %d", len(parents)),
		}
	}
	hc := object.BindReader(parents[0], w.objs).(object.Commit)
	ic := object.BindReader(parents[1], w.objs).(object.Commit)
	if strictTopology {
		iParents, pErr := ic.Parents(ctx)
		if pErr != nil {
			return out, pErr
		}
		if len(iParents) != 1 || iParents[0].ID() != hc.ID() {
			return out, &InvalidStashError{
				ID:     wc.ID(),
				Check:  "index-parent",
				Reason: "index parent I must have H as its sole parent",
			}
		}
	}
	wt, err := wc.Tree(ctx)
	if err != nil {
		return out, err
	}
	ht, err := hc.Tree(ctx)
	if err != nil {
		return out, err
	}
	it, err := ic.Tree(ctx)
	if err != nil {
		return out, err
	}
	out.wCommit = wc
	out.hCommit = hc
	out.iCommit = ic
	out.wTree = bindTree(wt, w.objs)
	out.hTree = bindTree(ht, w.objs)
	out.iTree = bindTree(it, w.objs)
	if len(parents) == 3 {
		uc := object.BindReader(parents[2], w.objs).(object.Commit)
		if strictTopology {
			uParents, uErr := uc.Parents(ctx)
			if uErr != nil {
				return out, uErr
			}
			if len(uParents) != 0 {
				return out, &InvalidStashError{
					ID:     wc.ID(),
					Check:  "untracked-parent",
					Reason: "untracked parent U must be parentless",
				}
			}
		}
		ut, uErr := uc.Tree(ctx)
		if uErr != nil {
			return out, uErr
		}
		out.uCommit = uc
		out.uTree = bindTree(ut, w.objs)
	}
	return out, nil
}

// ApplyStash applies a 2- or 3-parent stash commit onto w's index and workspace
// without moving HEAD or creating `MERGE_HEAD` — supporting optional H-to-I
// index restoration, 3rd-parent `U` untracked restoration, `AUTO_MERGE`
// save/restore, `ConflictRecorder` post-install replay, and in-memory
// [StashFrame] liveness and retirement.
func (w *Worktree) ApplyStash(ctx context.Context, opts ApplyStashOptions) (ApplyStashResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.ApplyStash is misuse")
	}
	if opts.UseStatCache {
		if err := index.ValidateStatOptions(opts.Stat); err != nil {
			return ApplyStashResult{}, &InvalidOptionsError{Option: "Stat", Reason: err.Error(), Cause: err}
		}
	}
	if err := ctx.Err(); err != nil {
		return ApplyStashResult{}, err
	}
	unlockOp, err := w.acquireOpLock(ctx, opts.LockWaitBound)
	if err != nil {
		return ApplyStashResult{}, err
	}
	defer unlockOp()
	return w.applyStashLocked(ctx, opts, false)
}

func (w *Worktree) applyStashLocked(
	ctx context.Context,
	opts ApplyStashOptions,
	forSwitchAutostash bool,
) (ApplyStashResult, error) {
	if w.ws == nil {
		return ApplyStashResult{}, &WorkspaceError{Kind: ErrNoEntry, Op: "apply-stash"}
	}
	if w.indexStore == nil {
		return ApplyStashResult{}, &InvalidOptionsError{Option: "IndexStore", Reason: "Worktree has no configured index.Store"}
	}

	// Check pending transition.
	w.coord.frameMu.RLock()
	tr := w.coord.activeTransition.Clone()
	w.coord.frameMu.RUnlock()
	if tr != nil && tr.Phase != PhaseReady {
		return ApplyStashResult{}, &OperationNotReadyError{
			Operation: tr.Operation,
			Phase:     tr.Phase,
			Step:      tr.Step,
			Reason:    "pending transition requires recovery before applying stash",
		}
	}
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return ApplyStashResult{}, err
	}

	sc, err := w.inspectStashCommit(ctx, opts.StashID, false)
	if err != nil {
		return ApplyStashResult{}, err
	}

	lease, err := w.indexStore.LockIndex(ctx, opts.LockWaitBound)
	if err != nil {
		return ApplyStashResult{}, err
	}
	committedLease := false
	defer func() {
		if !committedLease {
			_ = lease.Rollback()
		}
	}()

	curSnap := lease.Snapshot()
	curIdx := index.New(w.format)
	if curSnap.Index != nil {
		if curSnap.Index.Format() != w.format {
			return ApplyStashResult{}, &object.FormatMismatchError{Expected: w.format, Actual: curSnap.Index.Format()}
		}
		curIdx = curSnap.Index.Clone()
	}

	// refuse unmerged index as `ErrOperationPreconditionFailed` BEFORE changing
	// anything!
	if uErr := checkIndexUnmerged(curIdx); uErr != nil {
		return ApplyStashResult{}, &OperationPreconditionError{
			Operation:    OpStashApply,
			Precondition: "unmerged-index",
			Reason:       "cannot apply stash when index contains unmerged entries",
			Cause:        uErr,
		}
	}

	fl := opts.Filter
	if fl == nil {
		fl = w.filter
	}
	if fn, ok := fl.(FilterFunc); ok && fn == nil {
		fl = nil
	}
	ig := opts.Ignore
	if ig == nil {
		ig = w.ignore
	}
	if fn, ok := ig.(IgnoreFunc); ok && fn == nil {
		ig = nil
	}
	validator := normEntryValidator(opts.PathValidator)
	if validator == nil {
		validator = w.PathValidator()
	}
	roRule := normReadOnlyRule(opts.ReadOnly)
	props := w.ws.Properties()
	effStat := opts.Stat
	if opts.UseStatCache {
		effStat.CheckExecutable = effStat.CheckExecutable && props.SupportsExecutable
		effStat.SupportSymlinks = effStat.SupportSymlinks && props.SupportsSymlinks
		if curSnap.HasMTime {
			effStat.IndexMTimeSec = curSnap.MTimeSec
			effStat.IndexMTimeNsec = curSnap.MTimeNsec
		}
	}

	// Build `oursTree` from current index.
	memCollector := newInMemoryObjectCollector(w.format, w.objs)
	oursTree, err := curIdx.BuildTree(ctx, memCollector)
	if err != nil {
		return ApplyStashResult{}, err
	}

	// Candidate index restoration preflight:
	var restoredCandidateIdx *index.Index
	indexRestored := false
	if opts.RestoreIndex {
		if sc.hTree.ID() == sc.iTree.ID() || oursTree.ID() == sc.iTree.ID() {
			restoredCandidateIdx = curIdx.Clone()
			indexRestored = true
		} else {
			diffs, dErr := diff.Trees(ctx, sc.hTree, sc.iTree, diff.DefaultTreeWalkOptions())
			if dErr != nil {
				return ApplyStashResult{}, dErr
			}
			bOpts := patch.DefaultBuildOptions()
			bOpts.Render.Format = w.format
			bOpts.Source = diff.ReaderContentSource(w.objs)
			bOpts.Render.FullIndex = true
			bOpts.Render.BinaryPayload = true
			hiPatch, bErr := patch.Build(ctx, diffs, bOpts)
			if bErr != nil {
				return ApplyStashResult{}, bErr
			}
			aOpts := patch.DefaultApplyOptions()
			aOpts.Format = w.format
			aOpts.TargetProfile = patch.TargetCached
			aOpts.AllowEmpty = true
			idxRep, aErr := patch.Apply(ctx, NewIndexTargetSource(curIdx, w.objs), w.objs, hiPatch, aOpts)
			if aErr != nil {
				return ApplyStashResult{}, &StashPreconditionError{
					Operation: "apply-index",
					Reason:    "conflicts in index; try without --index",
					Cause:     aErr,
				}
			}
			// Build restoredCandidateIdx in memory without touching live index yet!
			restoredCandidateIdx = curIdx.Clone()
			if validator != nil && restoredCandidateIdx.Validator() == nil {
				restoredCandidateIdx.SetValidator(validator)
			}
			for _, po := range idxRep.Paths {
				if po.OldPresent && (!po.NewPresent || (po.Status != diff.StatusCopied && po.OldPath != po.NewPath)) {
					if _, rErr := restoredCandidateIdx.Remove(po.OldPath); rErr != nil {
						return ApplyStashResult{}, rErr
					}
				}
				if !po.NewPresent {
					continue
				}
				if po.NewMode == object.ModeGitlink {
					_, _ = restoredCandidateIdx.SetWithOptions(index.Entry{
						Path: po.NewPath, Mode: object.ModeGitlink, ID: po.ResultGitlinkID, Stage: index.StageMerged,
					}, index.SetOptions{ReplaceDirectoryFile: true})
					continue
				}
				bObj, oErr := object.NewBlob(ctx, w.format, object.NewBytesContent(po.ResultContent))
				if oErr != nil {
					return ApplyStashResult{}, oErr
				}
				if err := memCollector.Persist(ctx, bObj); err != nil {
					return ApplyStashResult{}, err
				}
				_, _ = restoredCandidateIdx.SetWithOptions(index.Entry{
					Path: po.NewPath, Mode: po.NewMode, ID: bObj.ID(), Stage: index.StageMerged,
				}, index.SetOptions{ReplaceDirectoryFile: true})
			}
			indexRestored = true
		}

		// check whether native's intermediate reset to HEAD would expose local/staged
		// differences that the merge would overwrite!
		_, _, headUnborn, _, liveHeadTree, hErr := w.resolveHeadState(ctx)
		if hErr != nil {
			return ApplyStashResult{}, hErr
		}
		if !headUnborn && liveHeadTree != nil {
			headMap := make(map[string]StagedEntryView)
			var hFlat []StagedEntryView
			if err := collectFlatTreeEntries(ctx, w.objs, liveHeadTree, "", nil, &hFlat); err != nil {
				return ApplyStashResult{}, err
			}
			for _, he := range hFlat {
				headMap[he.Path] = he
			}
			wMap := make(map[string]StagedEntryView)
			var wFlat []StagedEntryView
			if err := collectFlatTreeEntries(ctx, w.objs, sc.wTree, "", nil, &wFlat); err != nil {
				return ApplyStashResult{}, err
			}
			for _, we := range wFlat {
				wMap[we.Path] = we
			}
			var preflightConflicts []CheckoutConflict
			for _, ie := range curIdx.Entries() {
				if ie.Mode == object.ModeDir {
					continue
				}
				he, inHead := headMap[ie.Path]
				stagedDiffersFromHead := !inHead || he.Mode != ie.Mode || he.ID != ie.ID
				if !stagedDiffersFromHead {
					continue
				}
				we, inW := wMap[ie.Path]
				stashTouches := (!inHead && inW) || (inHead && !inW) || (inHead && inW && (we.Mode != he.Mode || we.ID != he.ID))
				if stashTouches {
					obs, oErr := w.observeFileForBinding(ctx, ie.Path, props, fl, ie.Mode)
					if oErr != nil {
						return ApplyStashResult{}, oErr
					}
					if obs.present {
						preflightConflicts = append(preflightConflicts, CheckoutConflict{
							Path:   ie.Path,
							Cause:  ConflictLocalChange,
							Detail: "index-restoring stash apply would overwrite local/staged changes after intermediate reset",
						})
					}
				}
			}
			if len(preflightConflicts) > 0 {
				return ApplyStashResult{}, &CheckoutConflictError{Conflicts: preflightConflicts}
			}
		}
	}

	// Resolve effective labels:
	oursLabel := opts.OursLabel
	if oursLabel == "" {
		if oursTree.ID() == sc.hTree.ID() {
			oursLabel = "Version stash was based on"
		} else {
			oursLabel = "Updated upstream"
		}
	}
	theirsLabel := opts.TheirsLabel
	if theirsLabel == "" {
		theirsLabel = "Stashed changes"
	}
	baseLabel := opts.BaseLabel
	if baseLabel == "" {
		baseLabel = "Stash base"
	}

	treeOpts := opts.Merge
	treeOpts.MaterializeConflicts = true
	treeOpts.BaseLabel = baseLabel
	treeOpts.OursLabel = oursLabel
	treeOpts.TheirsLabel = theirsLabel

	mergeRes, err := merge.Trees(ctx, memCollector, sc.hTree, oursTree, sc.wTree, treeOpts)
	if err != nil {
		return ApplyStashResult{}, err
	}

	// Preflight local-change & untracked obstruction checks on tracked merge.
	oursEntries := make(map[string]index.Entry)
	trackedSet := make(map[string]struct{})
	for _, e := range curIdx.Entries() {
		if e.Mode != object.ModeDir {
			oursEntries[e.Path] = e
			trackedSet[e.Path] = struct{}{}
		}
	}
	resultEntries := make(map[string]StagedEntryView)
	if mergeRes.Tree != nil {
		var rFlat []StagedEntryView
		if err := collectFlatTreeEntries(ctx, memCollector, mergeRes.Tree, "", nil, &rFlat); err != nil {
			return ApplyStashResult{}, err
		}
		for _, re := range rFlat {
			resultEntries[re.Path] = re
		}
	}
	higherByPath := make(map[string][]merge.HigherStageEntry)
	for _, hs := range mergeRes.HigherStages() {
		higherByPath[hs.Path] = append(higherByPath[hs.Path], hs)
	}

	allMergePaths := make(map[string]struct{})
	for p := range oursEntries {
		allMergePaths[p] = struct{}{}
	}
	for p := range resultEntries {
		allMergePaths[p] = struct{}{}
	}
	for p := range higherByPath {
		allMergePaths[p] = struct{}{}
	}
	sortedMergePaths := make([]string, 0, len(allMergePaths))
	for p := range allMergePaths {
		sortedMergePaths = append(sortedMergePaths, p)
	}
	slices.Sort(sortedMergePaths)

	var activeResultPaths []string
	plannedRemovals := make(map[string]struct{})
	var conflicts []CheckoutConflict

	for _, p := range sortedMergePaths {
		re, inR := resultEntries[p]
		_, inHigher := higherByPath[p]
		_, inO := oursEntries[p]

		var checkMode object.Mode
		if inR {
			checkMode = re.Mode
		}
		if err := CheckWorktreePath(p, checkMode, validator); err != nil {
			return ApplyStashResult{}, err
		}
		if inR || inHigher {
			activeResultPaths = append(activeResultPaths, p)
		}
		if inO && !inR && !inHigher {
			plannedRemovals[p] = struct{}{}
		}
	}
	if err := checkRepresentablePaths(activeResultPaths, props); err != nil {
		return ApplyStashResult{}, err
	}

	for _, p := range sortedMergePaths {
		re, inR := resultEntries[p]
		_, inHigher := higherByPath[p]
		oe, inO := oursEntries[p]

		// Untouched path (`inO && inR && !inHigher && oe == re`): preserve local work!
		if inO && inR && !inHigher && oe.Mode == re.Mode && oe.ID == re.ID {
			continue
		}
		obs, oErr := w.observeFileForBinding(ctx, p, props, fl, re.Mode)
		if oErr != nil {
			return ApplyStashResult{}, oErr
		}
		if inO {
			matches, mErr := w.workspaceFileMatchesIndexEntry(ctx, oe, obs, props, opts.UseStatCache, effStat, true)
			if mErr != nil {
				return ApplyStashResult{}, mErr
			}
			if !matches {
				conflicts = append(conflicts, CheckoutConflict{
					Path:   p,
					Cause:  ConflictLocalChange,
					Detail: "your local changes to tracked files would be overwritten by stash merge",
				})
			}
		} else if inR || inHigher {
			conf, _, cErr := w.checkWriteObstruction(ctx, p, obs, trackedSet, plannedRemovals, ig, false, false)
			if cErr != nil {
				return ApplyStashResult{}, cErr
			}
			if conf != nil {
				conflicts = append(conflicts, *conf)
			}
		}
	}
	if len(conflicts) > 0 {
		return ApplyStashResult{}, &CheckoutConflictError{Conflicts: conflicts}
	}

	// Capture prior `AUTO_MERGE`.
	var priorAutoMerge object.ID
	rawRefs := reference.RawView(w.refs)
	if rawRefs != nil {
		if av, aErr := rawRefs.Lookup(ctx, reference.MustNewName("AUTO_MERGE")); aErr == nil && av.IsDirect() {
			priorAutoMerge = av.TargetID()
		}
	}

	// Materialize conflicted path marker bytes and collect objects to persist
	// BEFORE first write.
	conflictMarkerContent := make(map[string]markerFileSpec)
	if !mergeRes.MaterializedMarkers {
		for _, c := range mergeRes.Conflicts {
			ms, hasFile, mErr := w.renderConflictMarkerSpec(ctx, memCollector, c, treeOpts.Content, baseLabel, oursLabel, theirsLabel)
			if mErr != nil {
				return ApplyStashResult{}, mErr
			}
			if hasFile {
				conflictMarkerContent[c.Path] = ms
			}
		}
	}

	// Persist merge result tree & stage blobs.
	seenPersist := make(map[object.ID]struct{})
	var objsToPersist []object.Object
	for _, o := range memCollector.objects() {
		if _, dup := seenPersist[o.ID()]; !dup {
			seenPersist[o.ID()] = struct{}{}
			objsToPersist = append(objsToPersist, o)
		}
	}
	var trReader object.Reader
	if mergeRes.Tree != nil {
		trReader = object.BoundReader(mergeRes.Tree)
	}
	if trReader == nil {
		trReader = memCollector
	}
	if mergeRes.Tree != nil {
		if err := collectUnpersistedSubtreeObjects(ctx, w.objs, trReader, mergeRes.Tree, seenPersist, &objsToPersist); err != nil {
			return ApplyStashResult{}, err
		}
	}
	for _, hs := range mergeRes.HigherStages() {
		if hs.Mode == object.ModeGitlink || hs.Mode == object.ModeDir {
			continue
		}
		if _, dup := seenPersist[hs.ID]; dup {
			continue
		}
		has, hErr := w.objs.Has(ctx, hs.ID)
		if hErr != nil {
			return ApplyStashResult{}, hErr
		}
		if has {
			seenPersist[hs.ID] = struct{}{}
			continue
		}
		obj, oErr := trReader.Object(ctx, hs.ID)
		if oErr != nil {
			return ApplyStashResult{}, oErr
		}
		if obj == nil {
			return ApplyStashResult{}, &object.MissingObjectError{ID: hs.ID}
		}
		seenPersist[hs.ID] = struct{}{}
		objsToPersist = append(objsToPersist, obj)
	}
	var persistedIDs []object.ID
	if len(objsToPersist) > 0 {
		if err := w.objs.Persist(ctx, objsToPersist...); err != nil {
			return ApplyStashResult{}, err
		}
		for _, o := range objsToPersist {
			persistedIDs = append(persistedIDs, o.ID())
		}
	}

	// Collect `U` untracked entries to restore.
	var uLeaves []StagedEntryView
	if sc.uTree != nil {
		if err := collectFlatTreeEntries(ctx, w.objs, sc.uTree, "", nil, &uLeaves); err != nil {
			return ApplyStashResult{}, err
		}
	}

	// Capture `BeforePaths` across all touched tracked and untracked paths and
	// record durable `PhaseInstalling`.
	beforePaths := make(map[string]SavedPathState)
	recordBeforePath := func(p string) error {
		if _, exists := beforePaths[p]; exists {
			return nil
		}
		ps, sErr := w.captureSavedPathState(ctx, p, fl)
		if sErr != nil {
			return sErr
		}
		beforePaths[p] = ps
		return nil
	}
	for _, p := range sortedMergePaths {
		re, inR := resultEntries[p]
		_, inHigher := higherByPath[p]
		oe, inO := oursEntries[p]
		if inO && inR && !inHigher && oe.Mode == re.Mode && oe.ID == re.ID {
			continue
		}
		if err := recordBeforePath(p); err != nil {
			return ApplyStashResult{}, err
		}
	}
	for _, ue := range uLeaves {
		if err := CheckWorktreePath(ue.Path, ue.Mode, validator); err != nil {
			return ApplyStashResult{}, err
		}
		if err := recordBeforePath(ue.Path); err != nil {
			return ApplyStashResult{}, err
		}
	}

	// Precompute `plannedAfterIdx` and `plannedAfterPaths` across all touched
	// tracked and untracked paths BEFORE recording durable `PhaseInstalling` and
	// BEFORE the first removal or file write.
	plannedAfterIdx := curIdx.Clone()
	if validator != nil && plannedAfterIdx.Validator() == nil {
		plannedAfterIdx.SetValidator(validator)
	}
	if mergeRes.Clean() {
		if opts.RestoreIndex && restoredCandidateIdx != nil {
			plannedAfterIdx = restoredCandidateIdx.Clone()
		} else {
			for _, p := range sortedMergePaths {
				re, inR := resultEntries[p]
				_, inHigher := higherByPath[p]
				_, hasMarker := conflictMarkerContent[p]
				_, inO := oursEntries[p]
				if inO && !inR && !inHigher && !hasMarker {
					_, _ = plannedAfterIdx.Remove(p)
					continue
				}
				if inR && !inO {
					_, _ = plannedAfterIdx.SetWithOptions(index.Entry{
						Path: p, Mode: re.Mode, ID: re.ID, Stage: index.StageMerged,
					}, index.SetOptions{ReplaceDirectoryFile: true})
				}
			}
		}
	} else {
		for _, p := range sortedMergePaths {
			re, inR := resultEntries[p]
			hsList, inHigher := higherByPath[p]
			oe, inO := oursEntries[p]
			if inO && inR && !inHigher && oe.Mode == re.Mode && oe.ID == re.ID {
				continue
			}
			_, _ = plannedAfterIdx.Remove(p)
			if inHigher {
				for _, hs := range hsList {
					_, _ = plannedAfterIdx.SetWithOptions(index.Entry{
						Path: hs.Path, Mode: hs.Mode, ID: hs.ID, Stage: index.Stage(hs.Stage),
					}, index.SetOptions{ReplaceDirectoryFile: true})
				}
			} else if inR {
				_, _ = plannedAfterIdx.SetWithOptions(index.Entry{
					Path: p, Mode: re.Mode, ID: re.ID, Stage: index.StageMerged,
				}, index.SetOptions{ReplaceDirectoryFile: true})
			}
		}
	}

	plannedAfterPaths := make(map[string]SavedPathState, len(beforePaths))
	buildPlannedBlobPathState := func(p string, mode object.Mode, id object.ID) (SavedPathState, error) {
		ro := false
		if roRule != nil && mode != object.ModeSymlink && mode != object.ModeGitlink {
			var rErr error
			ro, rErr = roRule.IsReadOnly(ctx, p)
			if rErr != nil {
				return SavedPathState{}, rErr
			}
		}
		if mode == object.ModeGitlink {
			return SavedPathState{Present: true, Kind: KindDirectory, Mode: object.ModeDir}, nil
		}
		if mode == object.ModeSymlink && props.SupportsSymlinks {
			symRaw, sErr := diff.ReaderContentSource(w.objs).Read(ctx, diff.Side{Present: true, Path: p, Mode: mode, ID: id})
			if sErr != nil {
				return SavedPathState{}, sErr
			}
			return SavedPathState{
				Present: true, Kind: KindSymlink, Mode: object.ModeSymlink, BlobID: id, SymlinkTarget: string(symRaw),
			}, nil
		}
		if fl != nil && mode != object.ModeSymlink {
			rawBlob, rErr := diff.ReaderContentSource(w.objs).Read(ctx, diff.Side{Present: true, Path: p, Mode: mode, ID: id})
			if rErr != nil {
				return SavedPathState{}, rErr
			}
			rc, cErr := fl.Convert(ctx, FilterRequest{Path: p, Direction: FilterSmudge, TreeBlobID: id}, bytes.NewReader(rawBlob))
			if cErr != nil {
				return SavedPathState{}, cErr
			}
			smudgedBytes, rdErr := io.ReadAll(rc)
			clErr := rc.Close()
			if jErr := errors.Join(rdErr, clErr); jErr != nil {
				return SavedPathState{}, jErr
			}
			return SavedPathState{
				Present: true, Kind: KindRegular, Mode: mode, BlobID: id, ReadOnly: ro, HasExactBytes: true, ExactBytes: smudgedBytes,
			}, nil
		}
		return SavedPathState{
			Present: true, Kind: KindRegular, Mode: mode, BlobID: id, ReadOnly: ro, ReproducibleFromBlob: true,
		}, nil
	}
	for _, p := range sortedMergePaths {
		re, inR := resultEntries[p]
		_, inHigher := higherByPath[p]
		ms, hasMarker := conflictMarkerContent[p]
		oe, inO := oursEntries[p]
		if inO && inR && !inHigher && !hasMarker && oe.Mode == re.Mode && oe.ID == re.ID {
			continue
		}
		switch {
		case hasMarker:
			plannedAfterPaths[p] = SavedPathState{
				Present: true, Kind: KindRegular, Mode: ms.mode, HasExactBytes: true, ExactBytes: bytes.Clone(ms.content),
			}
		case inR:
			ps, pErr := buildPlannedBlobPathState(p, re.Mode, re.ID)
			if pErr != nil {
				return ApplyStashResult{}, pErr
			}
			plannedAfterPaths[p] = ps
		default:
			plannedAfterPaths[p] = SavedPathState{Present: false}
		}
	}
	for _, ue := range uLeaves {
		if _, inAfterIdx := plannedAfterIdx.EntryStage(ue.Path, index.StageMerged); inAfterIdx || plannedAfterIdx.IsPathConflicted(ue.Path) {
			if _, recorded := plannedAfterPaths[ue.Path]; !recorded {
				plannedAfterPaths[ue.Path] = beforePaths[ue.Path].Clone()
			}
			continue
		}
		if prevPS, hasPrev := plannedAfterPaths[ue.Path]; hasPrev && prevPS.Present {
			continue
		}
		if !hasKey(plannedAfterPaths, ue.Path) && beforePaths[ue.Path].Present {
			plannedAfterPaths[ue.Path] = beforePaths[ue.Path].Clone()
			continue
		}
		ps, pErr := buildPlannedBlobPathState(ue.Path, ue.Mode, ue.ID)
		if pErr != nil {
			return ApplyStashResult{}, pErr
		}
		plannedAfterPaths[ue.Path] = ps
	}

	var plannedInstalledAutoMerge object.ID
	if !mergeRes.Clean() && mergeRes.Tree != nil && !forSwitchAutostash {
		plannedInstalledAutoMerge = mergeRes.Tree.ID()
	}

	finalizeStashFrame := func(rCtx context.Context, committedIdx *index.Index) error {
		if plannedInstalledAutoMerge.IsSet() {
			if sErr := statefiles.SetRootRef(WithOwnUpdate(rCtx, w), w.refs, "AUTO_MERGE", plannedInstalledAutoMerge, statefiles.WriteOptions{
				Format:        w.format,
				LockWaitBound: opts.LockWaitBound,
			}); sErr != nil {
				return sErr
			}
		}
		var installedConflicts []index.Entry
		for _, e := range committedIdx.Entries() {
			if e.Stage.IsConflict() {
				installedConflicts = append(installedConflicts, e)
			}
		}
		afterDigest := computeIndexLogicalDigest(w.format, committedIdx)
		sf := &StashFrame{
			StashCommitID:      sc.wCommit.ID(),
			BaseTreeID:         sc.hTree.ID(),
			RestoreIndex:       opts.RestoreIndex,
			IndexRestored:      opts.RestoreIndex && mergeRes.Clean(),
			IndexIncomplete:    opts.RestoreIndex && !mergeRes.Clean(),
			RestoreUntracked:   sc.uTree != nil,
			OursLabel:          oursLabel,
			TheirsLabel:        theirsLabel,
			BaseLabel:          baseLabel,
			RerereSelected:     !mergeRes.Clean() && opts.ConflictRecorder != nil,
			RerereRan:          !mergeRes.Clean() && opts.ConflictRecorder != nil,
			AutostashOwner:     opts.AutostashOwner,
			PriorAutoMerge:     priorAutoMerge,
			InstalledAutoMerge: plannedInstalledAutoMerge,
			BeforeIndex:        curIdx.Clone(),
			AfterIndexDigest:   afterDigest,
			InstalledConflicts: installedConflicts,
			BeforePaths:        beforePaths,
		}
		w.coord.frameMu.Lock()
		if stashFrameIsLive(sf, committedIdx) {
			w.coord.stashFrame = sf
		} else {
			w.coord.stashFrame = nil
		}
		w.coord.frameMu.Unlock()
		return nil
	}

	w.coord.frameMu.Lock()
	w.coord.activeTransition = &TransitionRecord{
		Operation:      OpStashApply,
		Phase:          PhaseInstalling,
		BeforeIndex:    curIdx.Clone(),
		AfterIndex:     plannedAfterIdx.Clone(),
		BeforePaths:    beforePaths,
		AfterPaths:     plannedAfterPaths,
		RerereSelected: !mergeRes.Clean() && opts.ConflictRecorder != nil,
		completeHook: func(rCtx context.Context) error {
			return finalizeStashFrame(rCtx, plannedAfterIdx)
		},
	}
	w.coord.frameMu.Unlock()

	targetWS := w.ws
	var stagedTreeWS *TreeWorkspace
	if origTreeWS, isTree := w.ws.(*TreeWorkspace); isTree {
		stagedTreeWS = origTreeWS.Clone()
		targetWS = stagedTreeWS
	}

	var appliedTracked []string
	var removedTracked []string
	writtenStats := make(map[string]index.Stat)

	// 1. Removals first:
	for _, p := range sortedMergePaths {
		_, inR := resultEntries[p]
		_, inHigher := higherByPath[p]
		_, hasMarker := conflictMarkerContent[p]
		_, inO := oursEntries[p]
		if inO && !inR && !inHigher && !hasMarker {
			if err := targetWS.Remove(ctx, p); err != nil && !errors.Is(err, ErrNoEntry) {
				return ApplyStashResult{}, err
			}
			pruneEmptyAncestorDirs(ctx, targetWS, p)
			removedTracked = append(removedTracked, p)
		}
	}

	// 2. Clean writes + conflict marker writes:
	for _, p := range sortedMergePaths {
		re, inR := resultEntries[p]
		_, inHigher := higherByPath[p]
		ms, hasMarker := conflictMarkerContent[p]
		oe, inO := oursEntries[p]
		if inO && inR && !inHigher && !hasMarker && oe.Mode == re.Mode && oe.ID == re.ID {
			continue
		}
		if hasMarker {
			if err := writeRawOrConvertedFile(ctx, targetWS, props, nil, p, ms.mode, ms.content, object.ID{}, false); err != nil {
				return ApplyStashResult{}, err
			}
			appliedTracked = append(appliedTracked, p)
			continue
		}
		if inR {
			ro := false
			if roRule != nil && re.Mode != object.ModeSymlink && re.Mode != object.ModeGitlink {
				var rErr error
				ro, rErr = roRule.IsReadOnly(ctx, p)
				if rErr != nil {
					return ApplyStashResult{}, rErr
				}
			}
			st, mErr := materializeTargetEntry(ctx, w.objs, targetWS, props, fl, p, re.Mode, re.ID, ro, true, true, nil)
			if mErr != nil {
				return ApplyStashResult{}, mErr
			}
			writtenStats[p] = st
			appliedTracked = append(appliedTracked, p)
		}
	}

	// 3. Construct candidate `afterIdx`:
	var afterIdx *index.Index
	indexIncomplete := false
	if mergeRes.Clean() {
		if opts.RestoreIndex && restoredCandidateIdx != nil {
			afterIdx = restoredCandidateIdx.Clone()
			for p, st := range writtenStats {
				if e, ok := afterIdx.EntryStage(p, index.StageMerged); ok {
					e.Stat = st
					_, _ = afterIdx.SetWithOptions(e, index.SetOptions{KeepStat: true})
				}
			}
		} else {
			// Without `--index`: restore pre-application index entries for previously
			// tracked paths while retaining newly added paths from `wTree` (and removing
			// deleted paths) in the index!
			afterIdx = curIdx.Clone()
			for _, p := range removedTracked {
				_, _ = afterIdx.Remove(p)
			}
			for _, p := range sortedMergePaths {
				re, inR := resultEntries[p]
				if !inR {
					continue
				}
				if _, wasTracked := oursEntries[p]; wasTracked {
					continue
				}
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
	} else {
		if opts.RestoreIndex {
			indexIncomplete = true
			indexRestored = false
		}
		afterIdx = curIdx.Clone()
		if validator != nil && afterIdx.Validator() == nil {
			afterIdx.SetValidator(validator)
		}
		for _, p := range sortedMergePaths {
			re, inR := resultEntries[p]
			hsList, inHigher := higherByPath[p]
			oe, inO := oursEntries[p]
			if inO && inR && !inHigher && oe.Mode == re.Mode && oe.ID == re.ID {
				continue
			}
			_, _ = afterIdx.Remove(p)
			if inHigher {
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
	}

	// 4. Post-installation `ConflictRecorder` phase BEFORE index commit.
	rrSess := w.newMergeRRSession(opts.LockWaitBound)
	defer rrSess.close()
	var rrRes ConflictRecordResult
	if !mergeRes.Clean() && opts.ConflictRecorder != nil {
		confPaths := collectConflictPaths(mergeRes)
		var rErr error
		rrRes, rErr = opts.ConflictRecorder.RecordConflicts(ctx, ConflictRecordRequest{
			Operation:       OpStashApply,
			ConflictedPaths: confPaths,
			Index:           afterIdx.Clone(),
			Workspace:       targetWS,
			Objects:         w.objs,
			Filter:          fl,
			AutoUpdate:      opts.AutoUpdateRerere,
			LockWaitBound:   opts.LockWaitBound,
			AcquireMergeRR:  rrSess.acquire,
		})
		if rErr != nil {
			return ApplyStashResult{}, rErr
		}
		if err := w.stageRecorderAutoUpdates(ctx, targetWS, props, fl, afterIdx, &rrRes, &persistedIDs); err != nil {
			return ApplyStashResult{}, err
		}
	}

	// 5. Restore 3rd-parent `U` untracked files AFTER tracked merge result,
	//    leaving occupied destinations untouched and reporting skipped paths.
	var appliedUntracked []string
	var skippedUntracked []UntrackedRestoreSkip
	untrackedRestored := false
	untrackedIncomplete := false
	if sc.uTree != nil {
		for _, ue := range uLeaves {
			if _, inAfterIdx := afterIdx.EntryStage(ue.Path, index.StageMerged); inAfterIdx || afterIdx.IsPathConflicted(ue.Path) {
				skippedUntracked = append(skippedUntracked, UntrackedRestoreSkip{
					Path:   ue.Path,
					Reason: "already exists in index",
				})
				untrackedIncomplete = true
				continue
			}
			if ent, lErr := targetWS.Lstat(ctx, ue.Path); lErr == nil {
				_ = ent
				skippedUntracked = append(skippedUntracked, UntrackedRestoreSkip{
					Path:   ue.Path,
					Reason: "already exists in working tree",
				})
				untrackedIncomplete = true
				continue
			}
			ro := false
			if roRule != nil && ue.Mode != object.ModeSymlink && ue.Mode != object.ModeGitlink {
				var rErr error
				ro, rErr = roRule.IsReadOnly(ctx, ue.Path)
				if rErr != nil {
					return ApplyStashResult{}, rErr
				}
			}
			if _, mErr := materializeTargetEntry(ctx, w.objs, targetWS, props, fl, ue.Path, ue.Mode, ue.ID, ro, false, false, nil); mErr != nil {
				if errors.Is(mErr, ErrEntryExists) {
					skippedUntracked = append(skippedUntracked, UntrackedRestoreSkip{
						Path:   ue.Path,
						Reason: "already exists in working tree",
					})
					untrackedIncomplete = true
					continue
				}
				return ApplyStashResult{}, mErr
			}
			appliedUntracked = append(appliedUntracked, ue.Path)
		}
		untrackedRestored = !untrackedIncomplete
	}

	// Capture `AfterPaths` into `TransitionRecord` BEFORE publishing!
	afterPaths := make(map[string]SavedPathState, len(beforePaths))
	for p := range beforePaths {
		ps, sErr := captureWorkspacePathStateFromWS(ctx, targetWS, w.format, p, fl)
		if sErr != nil {
			return ApplyStashResult{}, sErr
		}
		afterPaths[p] = ps
	}
	w.coord.frameMu.Lock()
	if w.coord.activeTransition != nil {
		afterClone := afterIdx.Clone()
		w.coord.activeTransition.AfterIndex = afterClone
		w.coord.activeTransition.AfterPaths = afterPaths
		w.coord.activeTransition.RerereRan = !mergeRes.Clean() && opts.ConflictRecorder != nil
		w.coord.activeTransition.HasMergeRR = rrRes.HasMergeRR
		w.coord.activeTransition.MergeRRBytes = bytes.Clone(rrRes.MergeRRBytes)
		w.coord.activeTransition.completeHook = func(rCtx context.Context) error {
			return finalizeStashFrame(rCtx, afterClone)
		}
	}
	w.coord.frameMu.Unlock()

	if stagedTreeWS != nil {
		w.ws.(*TreeWorkspace).replaceStateFrom(stagedTreeWS)
	}

	// Publish `AUTO_MERGE` when ort produced conflicts.
	var installedAutoMerge object.ID
	if !mergeRes.Clean() && mergeRes.Tree != nil && !forSwitchAutostash {
		installedAutoMerge = mergeRes.Tree.ID()
		if sErr := statefiles.SetRootRef(WithOwnUpdate(ctx, w), w.refs, "AUTO_MERGE", installedAutoMerge, statefiles.WriteOptions{
			Format:        w.format,
			LockWaitBound: opts.LockWaitBound,
		}); sErr != nil {
			return ApplyStashResult{}, sErr
		}
	}
	if rrRes.HasMergeRR && !forSwitchAutostash {
		if err := rrSess.publish(ctx, rrRes.MergeRRBytes); err != nil {
			return ApplyStashResult{}, err
		}
	}

	if _, err := lease.Commit(ctx, afterIdx); err != nil {
		return ApplyStashResult{}, err
	}
	committedLease = true

	var installedConflicts []index.Entry
	for _, e := range afterIdx.Entries() {
		if e.Stage.IsConflict() {
			installedConflicts = append(installedConflicts, e)
		}
	}
	afterDigest := computeIndexLogicalDigest(w.format, afterIdx)

	sf := &StashFrame{
		StashCommitID:       sc.wCommit.ID(),
		BaseTreeID:          sc.hTree.ID(),
		RestoreIndex:        opts.RestoreIndex,
		IndexRestored:       indexRestored,
		IndexIncomplete:     indexIncomplete,
		RestoreUntracked:    sc.uTree != nil,
		UntrackedRestored:   untrackedRestored,
		UntrackedIncomplete: untrackedIncomplete,
		SkippedUntracked:    skippedUntracked,
		OursLabel:           oursLabel,
		TheirsLabel:         theirsLabel,
		BaseLabel:           baseLabel,
		RerereSelected:      !mergeRes.Clean() && opts.ConflictRecorder != nil,
		RerereRan:           !mergeRes.Clean() && opts.ConflictRecorder != nil,
		AutostashOwner:      opts.AutostashOwner,
		PriorAutoMerge:      priorAutoMerge,
		InstalledAutoMerge:  installedAutoMerge,
		BeforeIndex:         curIdx.Clone(),
		AfterIndexDigest:    afterDigest,
		InstalledConflicts:  installedConflicts,
		BeforePaths:         beforePaths,
	}

	// if liveness predicate is already false (clean apply or rerere autoupdate
	// resolved all conflicts), retire immediately and restore/remove `AUTO_MERGE`
	// if needed!
	w.coord.frameMu.Lock()
	w.coord.activeTransition = nil
	if stashFrameIsLive(sf, afterIdx) {
		w.coord.stashFrame = sf
	} else {
		w.coord.stashFrame = nil
	}
	w.coord.frameMu.Unlock()

	if !stashFrameIsLive(sf, afterIdx) && installedAutoMerge.IsSet() {
		natSt, _, _ := w.readNativeState(ctx)
		if priorAutoMerge.IsSet() && natSt.InProgress() {
			_ = statefiles.SetRootRef(WithOwnUpdate(ctx, w), w.refs, "AUTO_MERGE", priorAutoMerge, statefiles.WriteOptions{Format: w.format})
		} else {
			_ = statefiles.DeleteRootRef(WithOwnUpdate(ctx, w), w.refs, "AUTO_MERGE")
		}
	}

	return ApplyStashResult{
		StashCommitID:       sc.wCommit.ID(),
		Clean:               len(installedConflicts) == 0 && mergeRes.Clean(),
		IndexRestored:       indexRestored,
		IndexIncomplete:     indexIncomplete,
		UntrackedRestored:   untrackedRestored,
		UntrackedIncomplete: untrackedIncomplete,
		SkippedUntracked:    skippedUntracked,
		AppliedTracked:      appliedTracked,
		RemovedTracked:      removedTracked,
		AppliedUntracked:    appliedUntracked,
		Conflicts:           slices.Clone(mergeRes.Conflicts),
		Notices:             slices.Clone(mergeRes.Notices),
		AutoMergeID:         installedAutoMerge,
		PersistedIDs:        persistedIDs,
	}, nil
}

// AbandonStash aborts an active in-memory conflicted stash application before
// retirement, verifying that the current index's logical entry checksum still
// equals `AfterIndexDigest` and `AUTO_MERGE` was not replaced, checking for
// obstructing untracked files, and restoring the saved pre-application index,
// workspace files, and `AUTO_MERGE` while preserving any enclosing native
// operation.
func (w *Worktree) AbandonStash(ctx context.Context, lockWait time.Duration) error {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.AbandonStash is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	unlockOp, err := w.acquireOpLock(ctx, lockWait)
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
			Reason:    "pending transition requires recovery before abandoning stash",
		}
	}
	if sf == nil {
		return &OperationPreconditionError{
			Operation:    OpStashApply,
			Precondition: "active-stash",
			Reason:       "no active stash application in progress",
		}
	}
	if w.indexStore == nil || w.ws == nil {
		return &InvalidOptionsError{Option: "Worktree", Reason: "Workspace and index.Store are required"}
	}

	lease, err := w.indexStore.LockIndex(ctx, lockWait)
	if err != nil {
		return err
	}
	committedLease := false
	defer func() {
		if !committedLease {
			_ = lease.Rollback()
		}
	}()

	curIdx := index.New(w.format)
	if snap := lease.Snapshot(); snap.Index != nil {
		curIdx = snap.Index.Clone()
	}
	if !stashFrameIsLive(sf, curIdx) {
		return &OperationPreconditionError{
			Operation:    OpStashApply,
			Precondition: "live-stash-frame",
			Reason:       "stash application frame is already retired",
		}
	}

	// compare logical index checksum (expanded path, stage, mode, ID, flags —
	// ignoring stat cache and bytes)!
	curDigest := computeIndexLogicalDigest(w.format, curIdx)
	if curDigest != sf.AfterIndexDigest {
		return &RecoveryStateChangedError{
			Operation: OpStashApply,
			Part:      "index",
			Expected:  sf.AfterIndexDigest.String(),
			Observed:  curDigest.String(),
			Reason:    "index entries changed after conflicted stash installation",
		}
	}

	// verify `AUTO_MERGE` has not been replaced by a different value!
	if sf.InstalledAutoMerge.IsSet() {
		curAuto, _, aErr := w.readAutoMergeLocked(ctx)
		if aErr != nil {
			return aErr
		}
		if curAuto != sf.InstalledAutoMerge {
			obsStr := "absent"
			if curAuto.IsSet() {
				obsStr = curAuto.String()
			}
			return &RecoveryStateChangedError{
				Operation: OpStashApply,
				Part:      "AUTO_MERGE",
				Expected:  sf.InstalledAutoMerge.String(),
				Observed:  obsStr,
				Reason:    "AUTO_MERGE changed after stash installation",
			}
		}
	}

	// check untracked obstructions!
	trackedBefore := make(map[string]struct{})
	if sf.BeforeIndex != nil {
		for _, e := range sf.BeforeIndex.Entries() {
			trackedBefore[e.Path] = struct{}{}
		}
	}
	trackedNow := make(map[string]struct{})
	for _, e := range curIdx.Entries() {
		trackedNow[e.Path] = struct{}{}
	}
	var obstructed []string
	bKeys := make([]string, 0, len(sf.BeforePaths))
	for k := range sf.BeforePaths {
		bKeys = append(bKeys, k)
	}
	slices.Sort(bKeys)
	for _, p := range bKeys {
		bp := sf.BeforePaths[p]
		_, isTrackedNow := trackedNow[p]
		_, wasTracked := trackedBefore[p]
		if !isTrackedNow && bp.Present && wasTracked {
			if ent, lErr := w.ws.Lstat(ctx, p); lErr == nil {
				_ = ent
				obstructed = append(obstructed, p)
			}
		}
	}
	if len(obstructed) > 0 {
		return &MergeAbandonmentRefusedError{
			Operation: OpStashApply,
			Paths:     obstructed,
			Reason:    "untracked working tree file would be overwritten by stash abandonment",
		}
	}

	// Record `PhaseAbandoning` transition!
	curPaths := make(map[string]SavedPathState, len(sf.BeforePaths))
	for _, p := range bKeys {
		ps, sErr := w.captureSavedPathState(ctx, p, w.filter)
		if sErr != nil {
			return sErr
		}
		curPaths[p] = ps
	}
	w.coord.frameMu.Lock()
	w.coord.activeTransition = &TransitionRecord{
		Operation:   OpStashApply,
		Phase:       PhaseAbandoning,
		BeforeIndex: curIdx.Clone(),
		AfterIndex:  sf.BeforeIndex.Clone(),
		BeforePaths: curPaths,
		AfterPaths:  sf.BeforePaths,
	}
	w.coord.frameMu.Unlock()

	if err := w.restoreSavedPathStates(ctx, sf.BeforePaths); err != nil {
		return err
	}
	if _, err := lease.Commit(ctx, sf.BeforeIndex); err != nil {
		return err
	}
	committedLease = true

	if sf.InstalledAutoMerge.IsSet() {
		natSt, _, _ := w.readNativeState(ctx)
		var uErr error
		if sf.PriorAutoMerge.IsSet() && natSt.InProgress() {
			uErr = statefiles.SetRootRef(WithOwnUpdate(ctx, w), w.refs, "AUTO_MERGE", sf.PriorAutoMerge, statefiles.WriteOptions{Format: w.format})
		} else {
			uErr = statefiles.DeleteRootRef(WithOwnUpdate(ctx, w), w.refs, "AUTO_MERGE")
		}
		if uErr != nil {
			return uErr
		}
	}
	if sf.RerereRan {
		_ = w.writeMergeRR(ctx, nil)
	}

	w.coord.frameMu.Lock()
	w.coord.activeTransition = nil
	w.coord.stashFrame = nil
	w.coord.frameMu.Unlock()
	return nil
}

func (w *Worktree) saveStashCommitToStackLocked(
	ctx context.Context,
	stashID object.ID,
	actor object.Identity,
	historyMsg string,
) error {
	stashRef := reference.MustNewName("refs/stash")
	// if `refs/stash` exists with no history, delete it first expecting its
	// observed value so the first log entry has zero old-ID!
	if curVal, lErr := w.refs.Lookup(ctx, stashRef); lErr == nil {
		if hr, ok := reference.UnwrapAs[reflog.HistoryReader](w.refs); ok {
			hasHist, hErr := hr.HasHistory(ctx, stashRef)
			if hErr == nil && !hasHist {
				_, _ = w.refs.Update(WithOwnUpdate(ctx, w), reference.Batch{
					Updates: []reference.Update{{
						Name: stashRef,
						Old:  reference.ExpectValue(curVal),
						New:  reference.Delete(),
					}},
				})
			}
		}
	}
	if historyMsg == "" {
		historyMsg = `Created via "git stash store".`
	}
	updCtx := WithOwnUpdate(ctx, w)
	updCtx = reflog.WithRecordHistory(updCtx)
	updCtx = reflog.WithLogMetadata(updCtx, actor, merge.NormalizeHistoryMessage(historyMsg))
	_, err := w.refs.Update(updCtx, reference.Batch{
		Updates: []reference.Update{{
			Name: stashRef,
			Old:  reference.ExpectAny(),
			New:  reference.SetDirect(stashID),
		}},
	})
	return err
}

func hasKey[K comparable, V any](m map[K]V, k K) bool {
	_, ok := m[k]
	return ok
}

func (w *Worktree) switchWithAutostashLocked(ctx context.Context, opts SwitchOptions) (SwitchResult, error) {
	// Resolve old HEAD state first under the caller's held opLock.
	oldBranch, oldDetached, oldUnborn, oldCommitID, oldTree, err := w.resolveHeadState(ctx)
	if err != nil {
		return SwitchResult{}, err
	}
	if oldUnborn || !oldCommitID.IsSet() || oldTree == nil {
		plain := opts
		plain.Autostash = false
		return w.switchLocked(ctx, plain)
	}

	// Resolve target commit & tree BEFORE capturing stash or mutating workspace!
	var targetCommitID object.ID
	var targetTree object.Tree
	var newHeadVal reference.Value
	var extraUpdates []reference.Update
	if opts.Orphan {
		newHeadVal = reference.MustSymbolic(opts.TargetBranch)
		if opts.ForceCreateBranch {
			extraUpdates = append(extraUpdates, reference.Update{
				Name: opts.TargetBranch, Old: reference.ExpectAny(), New: reference.Delete(),
			})
		} else if _, bErr := w.refs.Lookup(ctx, opts.TargetBranch); bErr == nil {
			return SwitchResult{}, &reference.AlreadyExistsError{Name: opts.TargetBranch}
		}
		targetTree = opts.Checkout.TargetTree
	} else if opts.Detach {
		targetCommitID = opts.TargetCommit
		newHeadVal = reference.MustDirect(targetCommitID)
	} else if opts.CreateBranch || opts.ForceCreateBranch {
		if opts.TargetCommit.IsSet() {
			targetCommitID = opts.TargetCommit
		} else {
			targetCommitID = oldCommitID
		}
		oldExp := reference.ExpectNoRef()
		if opts.ForceCreateBranch {
			oldExp = reference.ExpectAny()
		}
		extraUpdates = append(extraUpdates, reference.Update{
			Name: opts.TargetBranch, Old: oldExp, New: reference.SetDirect(targetCommitID),
		})
		newHeadVal = reference.MustSymbolic(opts.TargetBranch)
	} else {
		res, rErr := reference.Resolve(ctx, w.refs, opts.TargetBranch)
		if rErr != nil {
			return SwitchResult{}, rErr
		}
		targetCommitID = res.ID
		newHeadVal = reference.MustSymbolic(opts.TargetBranch)
	}
	if targetCommitID.IsSet() {
		cObj, oErr := w.objs.Object(ctx, targetCommitID)
		if oErr != nil {
			return SwitchResult{}, oErr
		}
		tc, ok := cObj.(object.Commit)
		if !ok {
			return SwitchResult{}, &object.UnexpectedObjectTypeError{ID: targetCommitID, Expected: object.KindCommit, Actual: cObj.Kind()}
		}
		targetTree, err = tc.Tree(ctx)
		if err != nil {
			return SwitchResult{}, err
		}
	}

	// Preflight target checkout BEFORE stashing or resetting dirty workspace/index
	// files: `AllowOverwriteLocal: true` accounts for tracked local/staged edits
	// that autostash will stash and clean, while still rejecting untracked/ignored
	// collisions, active incompatible operations, and unsafe/unrepresentable paths!
	preflightCo := opts.Checkout
	preflightCo.Mode = CheckoutTwoTree
	preflightCo.TargetTree = targetTree
	preflightCo.TargetEmpty = opts.Orphan && targetTree == nil
	preflightCo.AllowOverwriteLocal = true
	preflightPlan, err := w.PlanCheckout(ctx, preflightCo)
	if err != nil {
		return SwitchResult{}, err
	}
	if len(preflightPlan.Conflicts) > 0 {
		return SwitchResult{}, &CheckoutConflictError{Conflicts: slices.Clone(preflightPlan.Conflicts)}
	}

	actor, hasCommitter := opts.Committer.Get()
	if !hasCommitter || actor.Name == "" {
		actor = object.Identity{
			Name:  "git stash",
			Email: "git@stash",
			When:  object.RecordedTime{Seconds: 0, OffsetMinutes: 0},
		}
	}
	capRes, err := w.captureStashInternal(ctx, CaptureStashOptions{
		Author:        merge.ActorFromIdentity(actor),
		Committer:     merge.ActorFromIdentity(actor),
		Filter:        opts.Checkout.Filter,
		Ignore:        opts.Checkout.Ignore,
		PathValidator: opts.Checkout.PathValidator,
		LockWaitBound: opts.Checkout.LockWaitBound,
	}, true)
	if err != nil {
		return SwitchResult{}, err
	}
	if capRes.NoChanges {
		plain := opts
		plain.Autostash = false
		return w.switchLocked(ctx, plain)
	}
	stashID := capRes.StashCommit.ID()

	rawRefs := reference.RawView(w.refs)
	if rawRefs == nil {
		rawRefs = w.refs
	}
	headRef := w.effectiveHeadRef()
	oldHeadVal, hErr := rawRefs.Lookup(ctx, headRef)
	hadOldHead := hErr == nil

	// 1. Install `CHECKOUT_AUTOSTASH_HEAD` before cleaning tracked state so an
	//    interrupted switch retains a reachability root for the autostash commit.
	if err := statefiles.SetRootRef(WithOwnUpdate(ctx, w), w.refs, "CHECKOUT_AUTOSTASH_HEAD", stashID, statefiles.WriteOptions{
		Format:        w.format,
		LockWaitBound: opts.Checkout.LockWaitBound,
	}); err != nil {
		return SwitchResult{}, err
	}

	// 2. Clean tracked index/files back to `oldTree`, then checkout `targetTree`
	//    WITHOUT moving HEAD yet.
	resetCo := opts.Checkout
	resetCo.Mode = CheckoutReset
	resetCo.TargetTree = oldTree
	resetCo.AllowInProgress = true
	if _, err := w.checkoutLocked(ctx, resetCo); err != nil {
		return SwitchResult{AutostashID: stashID}, err
	}

	targetCo := opts.Checkout
	targetCo.Mode = CheckoutTwoTree
	targetCo.TargetTree = targetTree
	targetCo.TargetEmpty = opts.Orphan && targetTree == nil
	coRes, err := w.checkoutLocked(ctx, targetCo)
	if err != nil {
		// Restore dirty pre-switch state from autostash if target installation failed
		// before stash intent.
		_, _ = w.checkoutLocked(context.WithoutCancel(ctx), resetCo)
		_, _ = w.applyStashLocked(context.WithoutCancel(ctx), ApplyStashOptions{
			StashID:       stashID,
			RestoreIndex:  true,
			Merge:         merge.DefaultTreeOptions(),
			Filter:        opts.Checkout.Filter,
			Ignore:        opts.Checkout.Ignore,
			ReadOnly:      opts.Checkout.ReadOnly,
			PathValidator: opts.Checkout.PathValidator,
			LockWaitBound: opts.Checkout.LockWaitBound,
		}, true)
		_ = statefiles.DeleteRootRef(WithOwnUpdate(context.WithoutCancel(ctx), w), w.refs, "CHECKOUT_AUTOSTASH_HEAD")
		return SwitchResult{AutostashID: stashID}, err
	}

	// 3. Apply autostash BEFORE moving HEAD with target/`local`/old-branch labels!
	destSpelling := opts.DestinationSpelling
	if destSpelling == "" {
		if !opts.Detach && !opts.TargetBranch.IsZero() {
			destSpelling = strings.TrimPrefix(opts.TargetBranch.String(), "refs/heads/")
		} else if targetCommitID.IsSet() {
			destSpelling = targetCommitID.String()
		}
	}
	var baseLabel string
	if !oldDetached && !oldBranch.IsZero() {
		baseLabel = strings.TrimPrefix(oldBranch.String(), "refs/heads/")
	} else {
		abbrevFn := object.UniqueIDAbbreviator(w.objs, object.DefaultFallbackAbbrevLen, 0, w.format)
		baseLabel, _ = abbrevFn.AbbreviateID(ctx, oldCommitID)
	}

	applyRes, applyErr := w.applyStashLocked(ctx, ApplyStashOptions{
		StashID:        stashID,
		OursLabel:      destSpelling,
		TheirsLabel:    "local",
		BaseLabel:      baseLabel,
		AutostashOwner: "switch",
		Merge:          merge.DefaultTreeOptions(),
		Filter:         opts.Checkout.Filter,
		Ignore:         opts.Checkout.Ignore,
		ReadOnly:       opts.Checkout.ReadOnly,
		PathValidator:  opts.Checkout.PathValidator,
		LockWaitBound:  opts.Checkout.LockWaitBound,
	}, true)
	if applyErr != nil {
		return SwitchResult{AutostashID: stashID}, applyErr
	}

	// 4. On conflict, save autostash to `refs/stash` with
	//    `autostash while switching to 'B'` BEFORE deleting `CHECKOUT_AUTOSTASH_HEAD`!
	if !applyRes.Clean {
		stackMsg := fmt.Sprintf("autostash while switching to '%s'", destSpelling)
		if err := w.saveStashCommitToStackLocked(ctx, stashID, actor, stackMsg); err != nil {
			return SwitchResult{AutostashID: stashID, AutostashConflicted: true}, err
		}
	}
	stTree2, closer2, _, err := w.openWritableState(ctx)
	if err != nil {
		return SwitchResult{AutostashID: stashID, AutostashConflicted: !applyRes.Clean}, err
	}
	if err := statefiles.DeleteRootRef(WithOwnUpdate(ctx, w), w.refs, "CHECKOUT_AUTOSTASH_HEAD"); err != nil {
		_ = closer2.Close()
		return SwitchResult{AutostashID: stashID, AutostashConflicted: !applyRes.Clean}, err
	}

	// 5. Move HEAD to target.
	var headOldExp reference.Expectation
	if hadOldHead {
		headOldExp = reference.ExpectValue(oldHeadVal)
	} else {
		headOldExp = reference.ExpectNoRef()
	}
	updates := append(slices.Clone(extraUpdates), reference.Update{
		Name:    headRef,
		Old:     headOldExp,
		New:     reference.SetValue(newHeadVal),
		NoDeref: true,
	})
	updCtx := WithOwnUpdate(ctx, w)
	if committer, ok := opts.Committer.Get(); ok {
		msg := opts.HistoryMessage
		if msg == "" {
			fromDesc := "unborn"
			if hadOldHead {
				if oldHeadVal.IsSymbolic() {
					fromDesc = strings.TrimPrefix(oldHeadVal.Target().String(), "refs/heads/")
				} else {
					fromDesc = oldHeadVal.TargetID().String()
				}
			}
			msg = fmt.Sprintf("checkout: moving from %s to %s", fromDesc, destSpelling)
		}
		updCtx = reflog.WithLogMetadata(updCtx, committer, msg)
	}
	if _, uErr := w.refs.Update(updCtx, reference.Batch{Updates: updates}); uErr != nil {
		_ = closer2.Close()
		return SwitchResult{AutostashID: stashID, AutostashConflicted: !applyRes.Clean}, uErr
	}

	// 6. Remove `AUTO_MERGE` and `MERGE_RR` as native post-switch branch-state
	//    cleanup does!
	_ = statefiles.DeleteRootRef(WithOwnUpdate(ctx, w), w.refs, "AUTO_MERGE")
	_ = stTree2.RemoveFile(ctx, "MERGE_RR")
	_ = stTree2.SyncDir(ctx, ".")
	_ = closer2.Close()

	return SwitchResult{
		OldHead:             oldHeadVal,
		HadOldHead:          hadOldHead,
		NewHead:             newHeadVal,
		Checkout:            coRes,
		AutostashID:         stashID,
		AutostashConflicted: !applyRes.Clean,
	}, nil
}
