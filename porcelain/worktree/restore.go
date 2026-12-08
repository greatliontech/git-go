package worktree

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/index"
	mergetext "github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/syntax/revparse"
	"github.com/greatliontech/git-go/worktree"
)

// ConflictStageChoice selects an index stage or three-way conflict-marker
// recreation for index-sourced worktree [Restore].
type ConflictStageChoice uint8

const (
	// ConflictStageNone restores without selecting a conflict stage.
	ConflictStageNone ConflictStageChoice = iota
	// ConflictStageOurs restores index stage 2 (ours) for conflicted entries.
	ConflictStageOurs
	// ConflictStageTheirs restores index stage 3 (theirs) for conflicted entries.
	ConflictStageTheirs
	// ConflictStageMergeRecreate recreates three-way conflict markers from the conflicted index stages.
	ConflictStageMergeRecreate
)

// Valid reports whether c is a defined [ConflictStageChoice].
func (c ConflictStageChoice) Valid() bool {
	return c <= ConflictStageMergeRecreate
}

// String returns the canonical name of c.
func (c ConflictStageChoice) String() string {
	switch c {
	case ConflictStageNone:
		return "none"
	case ConflictStageOurs:
		return "ours"
	case ConflictStageTheirs:
		return "theirs"
	case ConflictStageMergeRecreate:
		return "merge"
	default:
		return fmt.Sprintf("ConflictStageChoice(%d)", uint8(c))
	}
}

// RestoreOptions configures [Restore].
type RestoreOptions struct {
	Source             string
	SourceTree         object.Tree
	Staged             bool
	Worktree           bool
	Overlay            bool
	ConflictStage      ConflictStageChoice
	ConflictStyle      mergetext.ConflictStyle
	IgnoreSkipWorktree bool
	CommandPrefix      string
	Pathspecs          []string
	Selector           diff.Selector
	GlobCompiler       pattern.GlobCompiler
	Attrs              attr.Reader
	Sparse             worktree.SparseMatcher
	Filter             worktree.Filter
	ReadOnly           worktree.ReadOnlyRule
	PathValidator      index.EntryValidator
	DateParser         revparse.DateParser
	AllowPromisorFetch bool
	LockWaitBound      time.Duration
	Events             EventSink
}

// DefaultRestoreOptions returns default [RestoreOptions] (`Worktree: true`,
// `Staged: false`, `Overlay: false` — no-overlay worktree restore from index).
func DefaultRestoreOptions() RestoreOptions {
	return RestoreOptions{
		Worktree: true,
	}
}

// RestoreResult reports the structured outcome of [Restore].
type RestoreResult struct {
	SelectedPaths   []string
	WrittenPaths    []string
	RemovedPaths    []string
	SkippedPaths    []string
	UnresolvedPaths []string
	Checkout        worktree.CheckoutResult
	IndexMutations  index.MutationResult
	Notices         []string
	Steps           []StepRecord
}

func readBlobBytesOptional(ctx context.Context, objs object.Reader, id object.ID) ([]byte, error) {
	if !id.IsSet() || id.IsNull() {
		return nil, nil
	}
	rawObj, err := objs.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	b, ok := object.BindReader(rawObj, objs).(object.Blob)
	if !ok {
		return nil, &object.UnexpectedObjectTypeError{ID: id, Expected: object.KindBlob, Actual: rawObj.Kind()}
	}
	return object.ReadAll(ctx, b)
}

func collectTreeLeafPaths(ctx context.Context, objs object.Reader, tr object.Tree, prefix string, out map[string]bool) error {
	if tr == nil {
		return nil
	}
	bound := object.BindReader(tr, objs).(object.Tree)
	ents, err := bound.Entries(ctx)
	if err != nil {
		return err
	}
	for _, ent := range ents {
		p := ent.Name()
		if prefix != "" {
			p = prefix + "/" + ent.Name()
		}
		if ent.Mode() == object.ModeDir {
			sub, sErr := peelObjectIDToTree(ctx, objs, ent.TargetID())
			if sErr != nil {
				return sErr
			}
			if cErr := collectTreeLeafPaths(ctx, objs, sub, p, out); cErr != nil {
				return cErr
			}
			continue
		}
		out[p] = true
	}
	return nil
}

func pathMatchesSelector(ctx context.Context, sel diff.Selector, p string) (bool, error) {
	if sel == nil {
		return true, nil
	}
	m, err := sel.Select(ctx, diff.SelectInput{
		Path:  p,
		Kind:  diff.SubjectRegular,
		Shape: diff.ShapeFilesOnly,
	})
	if err != nil {
		return false, err
	}
	return m.Select, nil
}

// Restore restores index entries and/or working-tree files from an explicit
// source tree, `HEAD`, an index stage, or three-way conflict recreation without
// moving `HEAD` or `ORIG_HEAD`.
func Restore(ctx context.Context, target Target, opts RestoreOptions) (RestoreResult, error) {
	if ctx == nil {
		panic("porcelain/worktree: nil context.Context in Restore is misuse")
	}
	updateWorktree := opts.Worktree
	updateIndex := opts.Staged
	if !updateWorktree && !updateIndex {
		// Default destination when neither flag is set is worktree alone.
		updateWorktree = true
	}
	wt, err := target.requireWorktree("Restore", updateWorktree, true)
	if err != nil {
		return RestoreResult{}, err
	}
	if !opts.ConflictStage.Valid() {
		return RestoreResult{}, &InvalidOptionsError{
			Operation: "Restore",
			Option:    "ConflictStage",
			Value:     opts.ConflictStage.String(),
			Reason:    "unknown ConflictStageChoice",
		}
	}
	if opts.Source != "" && opts.SourceTree != nil {
		return RestoreResult{}, &InvalidOptionsError{
			Operation: "Restore",
			Option:    "Source",
			Reason:    "Source and SourceTree cannot both be set",
		}
	}
	hasExplicitTreeSource := opts.Source != "" || opts.SourceTree != nil
	if opts.ConflictStage != ConflictStageNone && (hasExplicitTreeSource || updateIndex) {
		return RestoreResult{}, &InvalidOptionsError{
			Operation: "Restore",
			Option:    "ConflictStage",
			Value:     opts.ConflictStage.String(),
			Reason:    "conflict-stage selection requires index-source worktree restore without Source or Staged",
		}
	}
	if opts.LockWaitBound < 0 {
		return RestoreResult{}, &InvalidOptionsError{
			Operation: "Restore",
			Option:    "LockWaitBound",
			Reason:    "LockWaitBound must be non-negative",
		}
	}
	if opts.SourceTree != nil && opts.SourceTree.Format() != wt.Format() {
		return RestoreResult{}, &object.FormatMismatchError{Expected: wt.Format(), Actual: opts.SourceTree.Format()}
	}
	sel, parsedSpec, err := compilePathspecs(ctx, "Restore", opts.CommandPrefix, opts.Pathspecs, opts.Selector, opts.GlobCompiler, opts.Attrs)
	if err != nil {
		return RestoreResult{}, err
	}
	if sel == nil && len(opts.Pathspecs) == 0 {
		return RestoreResult{}, &InvalidOptionsError{
			Operation: "Restore",
			Option:    "Pathspecs",
			Reason:    "Restore requires at least one pathspec or a non-nil Selector",
		}
	}
	if err := ctx.Err(); err != nil {
		return RestoreResult{}, err
	}

	// Resolve source tree when Staged is requested or an explicit Source/SourceTree is supplied.
	var srcTree object.Tree
	hasTreeSource := false
	if opts.SourceTree != nil {
		srcTree = object.BindReader(opts.SourceTree, wt.Objects()).(object.Tree)
		hasTreeSource = true
	} else if opts.Source != "" || updateIndex {
		sp := opts.Source
		if sp == "" {
			sp = "HEAD"
		}
		if sp == "HEAD" || sp == target.headRefName().String() {
			_, _, unborn, _, ht, hErr := inspectHeadState(ctx, target)
			if hErr != nil {
				return RestoreResult{}, hErr
			}
			if unborn && opts.Source != "" {
				return RestoreResult{}, &PreconditionFailedError{
					Operation: "Restore",
					Check:     "source-tree",
					Subject:   sp,
					Reason:    "HEAD is unborn; cannot resolve HEAD source tree",
				}
			}
			srcTree = ht
			hasTreeSource = true
		} else {
			objRes, rErr := resolveSingleRevision(ctx, target, "Restore", "Source", sp, revision.HintTreeish, opts.DateParser, opts.AllowPromisorFetch)
			if rErr != nil {
				return RestoreResult{}, rErr
			}
			tr, tErr := peelObjectIDToTree(ctx, wt.Objects(), objRes.ID)
			if tErr != nil {
				return RestoreResult{}, &PreconditionFailedError{
					Operation: "Restore",
					Check:     "source-tree",
					Subject:   sp,
					Reason:    "source does not peel to a tree",
					Cause:     tErr,
				}
			}
			srcTree = tr
			hasTreeSource = true
		}
	}

	curIdx, err := wt.Index(ctx)
	if err != nil {
		return RestoreResult{}, err
	}
	if curIdx == nil {
		curIdx = index.New(wt.Format())
	}

	srcPathSet := make(map[string]bool)
	if hasTreeSource && srcTree != nil {
		if err := collectTreeLeafPaths(ctx, wt.Objects(), srcTree, "", srcPathSet); err != nil {
			return RestoreResult{}, err
		}
	}

	// Collect candidate universe (index entries + source tree entries) and verify
	// that every pathspec item matches at least one candidate.
	universeMap := make(map[string]bool)
	skipWorktreeMap := make(map[string]bool)
	for _, ent := range curIdx.Entries() {
		universeMap[ent.Path] = true
		if ent.Flags.SkipWorktree {
			skipWorktreeMap[ent.Path] = true
		}
	}
	for p := range srcPathSet {
		universeMap[p] = true
	}

	var matchedUniverse []string
	var selectedPaths []string
	var skippedSparse []string
	for p := range universeMap {
		ok, mErr := pathMatchesSelector(ctx, sel, p)
		if mErr != nil {
			return RestoreResult{}, mErr
		}
		if !ok {
			continue
		}
		matchedUniverse = append(matchedUniverse, p)
		isSparseOut := skipWorktreeMap[p]
		if !isSparseOut && opts.Sparse != nil && !srcPathSet[p] {
			inSparse, sErr := opts.Sparse.InSparseSet(ctx, p)
			if sErr != nil {
				return RestoreResult{}, sErr
			}
			if !inSparse {
				isSparseOut = true
			}
		}
		if isSparseOut && !opts.IgnoreSkipWorktree && updateWorktree && !updateIndex {
			skippedSparse = append(skippedSparse, p)
			continue
		}
		selectedPaths = append(selectedPaths, p)
	}
	slices.Sort(matchedUniverse)
	slices.Sort(selectedPaths)
	slices.Sort(skippedSparse)

	// Verify each individual pathspec item matched at least one candidate in the
	// universe (before sparse filtering, matching Git's unmatched-pathspec check).
	if parsedSpec != nil && len(opts.Pathspecs) > 0 {
		for _, singleRaw := range opts.Pathspecs {
			singleSel, _, cErr := compilePathspecs(ctx, "Restore", opts.CommandPrefix, []string{singleRaw}, nil, opts.GlobCompiler, opts.Attrs)
			if cErr != nil {
				return RestoreResult{}, cErr
			}
			itemMatched := false
			for p := range universeMap {
				if ok, _ := pathMatchesSelector(ctx, singleSel, p); ok {
					itemMatched = true
					break
				}
			}
			if !itemMatched {
				return RestoreResult{}, &PreconditionFailedError{
					Operation: "Restore",
					Check:     "pathspec-matched",
					Subject:   singleRaw,
					Paths:     []string{singleRaw},
					Reason:    fmt.Sprintf("pathspec %q did not match any file(s) known to git", singleRaw),
				}
			}
		}
	} else if len(matchedUniverse) == 0 {
		return RestoreResult{}, &PreconditionFailedError{
			Operation: "Restore",
			Check:     "pathspec-matched",
			Reason:    "selector did not match any known paths",
		}
	}

	selectedSet := make(map[string]bool, len(selectedPaths))
	for _, p := range selectedPaths {
		selectedSet[p] = true
	}
	effectiveSel := diff.SelectorFunc(func(_ context.Context, in diff.SelectInput) (diff.Selection, error) {
		return diff.Selection{
			Select:      selectedSet[in.Path],
			Descendants: diff.DescendantsInclude,
		}, nil
	})

	var out RestoreResult
	out.SelectedPaths = selectedPaths
	out.SkippedPaths = skippedSparse

	if len(selectedPaths) == 0 {
		return out, nil
	}

	// Conflict-stage worktree restore.
	if opts.ConflictStage != ConflictStageNone {
		switch opts.ConflictStage {
		case ConflictStageOurs, ConflictStageTheirs:
			wantStage := index.StageOurs
			if opts.ConflictStage == ConflictStageTheirs {
				wantStage = index.StageTheirs
			}
			// Verify every selected conflicted path actually holds the requested stage!
			for _, p := range selectedPaths {
				stages := curIdx.PathEntries(p)
				hasMerged := false
				hasWant := false
				for _, se := range stages {
					if se.Stage == index.StageMerged {
						hasMerged = true
					}
					if se.Stage == wantStage {
						hasWant = true
					}
				}
				if !hasMerged && !hasWant {
					return out, &PreconditionFailedError{
						Operation: "Restore",
						Check:     "conflict-stage-present",
						Subject:   p,
						Paths:     []string{p},
						Reason:    fmt.Sprintf("path %q does not have %s stage (%d)", p, opts.ConflictStage, wantStage),
					}
				}
			}
			coRes, rErr := wt.Restore(ctx, worktree.RestoreOptions{
				SourceStage:    wantStage,
				UpdateWorktree: true,
				Overlay:        opts.Overlay,
				Selector:       effectiveSel,
				Filter:         opts.Filter,
				ReadOnly:       opts.ReadOnly,
				PathValidator:  opts.PathValidator,
				LockWaitBound:  opts.LockWaitBound,
			})
			if rErr != nil {
				return out, rErr
			}
			out.Checkout = coRes
			out.WrittenPaths = slices.Clone(coRes.WrittenPaths)
			out.RemovedPaths = slices.Clone(coRes.RemovedPaths)
			out.UnresolvedPaths = curIdx.ConflictedPaths()
			recordCompletedStep(ctx, opts.Events, &out.Steps, "Restore", "restore-conflict-stage", opts.ConflictStage.String())
			return out, nil

		case ConflictStageMergeRecreate:
			style := opts.ConflictStyle
			if !style.Valid() {
				style = mergetext.StyleMerge
			}
			mOpts := mergetext.DefaultOptions()
			rOpts := mergetext.DefaultRenderOptions()
			rOpts.Style = style
			rOpts.BaseLabel = "base"
			rOpts.OursLabel = "ours"
			rOpts.TheirsLabel = "theirs"

			var outcomes []patch.PathOutcome
			var unresolved []string
			for i, p := range selectedPaths {
				stages := curIdx.PathEntries(p)
				var baseEnt, oursEnt, theirsEnt, mergedEnt *index.Entry
				for j := range stages {
					switch stages[j].Stage {
					case index.StageMerged:
						mergedEnt = &stages[j]
					case index.StageBase:
						baseEnt = &stages[j]
					case index.StageOurs:
						oursEnt = &stages[j]
					case index.StageTheirs:
						theirsEnt = &stages[j]
					}
				}
				if mergedEnt != nil {
					raw, bErr := readBlobBytesOptional(ctx, wt.Objects(), mergedEnt.ID)
					if bErr != nil {
						return out, bErr
					}
					outcomes = append(outcomes, patch.PathOutcome{
						PatchOrdinal:     i + 1,
						Status:           diff.StatusModified,
						NewPath:          p,
						NewPresent:       true,
						NewMode:          mergedEnt.Mode,
						HasResultContent: true,
						ResultContent:    raw,
					})
					continue
				}
				if oursEnt == nil || theirsEnt == nil {
					return out, &PreconditionFailedError{
						Operation: "Restore",
						Check:     "conflict-recreate-stages",
						Subject:   p,
						Paths:     []string{p},
						Reason:    fmt.Sprintf("cannot recreate conflict at %q without both ours and theirs stages", p),
					}
				}
				var baseBytes []byte
				if baseEnt != nil {
					var bErr error
					baseBytes, bErr = readBlobBytesOptional(ctx, wt.Objects(), baseEnt.ID)
					if bErr != nil {
						return out, bErr
					}
				}
				oursBytes, oErr := readBlobBytesOptional(ctx, wt.Objects(), oursEnt.ID)
				if oErr != nil {
					return out, oErr
				}
				theirsBytes, tErr := readBlobBytesOptional(ctx, wt.Objects(), theirsEnt.ID)
				if tErr != nil {
					return out, tErr
				}
				analysis, aErr := mergetext.Analyze(ctx, mOpts, mergetext.Request{
					Path:   p,
					Base:   baseBytes,
					Ours:   oursBytes,
					Theirs: theirsBytes,
				})
				if aErr != nil {
					return out, aErr
				}
				rendered, rnErr := mergetext.Render(ctx, analysis, rOpts)
				if rnErr != nil {
					return out, rnErr
				}
				outcomes = append(outcomes, patch.PathOutcome{
					PatchOrdinal:     i + 1,
					Status:           diff.StatusModified,
					NewPath:          p,
					NewPresent:       true,
					NewMode:          oursEnt.Mode,
					HasResultContent: true,
					ResultContent:    rendered.Content,
				})
				unresolved = append(unresolved, p)
			}

			instRes, instErr := wt.InstallPatchFiles(
				ctx,
				patch.ApplicationReport{Paths: outcomes},
				worktree.PatchFileInstallOptions{
					Filter:        opts.Filter,
					ReadOnly:      opts.ReadOnly,
					PathValidator: opts.PathValidator,
					LockWaitBound: opts.LockWaitBound,
				},
			)
			if instErr != nil {
				return out, instErr
			}
			out.WrittenPaths = slices.Clone(instRes.WrittenPaths)
			out.RemovedPaths = slices.Clone(instRes.RemovedPaths)
			out.UnresolvedPaths = unresolved
			recordCompletedStep(ctx, opts.Events, &out.Steps, "Restore", "recreate-conflicts", fmt.Sprintf("%d paths", len(out.WrittenPaths)))
			return out, nil
		}
	}

	// Index-only restore (`UpdateIndex && !UpdateWorktree`) gives atomic single
	// index replacement via `ResetPaths`.
	if updateIndex && !updateWorktree {
		idxSel := effectiveSel
		if opts.Overlay {
			idxSel = diff.SelectorFunc(func(_ context.Context, in diff.SelectInput) (diff.Selection, error) {
				return diff.Selection{
					Select:      selectedSet[in.Path] && srcPathSet[in.Path],
					Descendants: diff.DescendantsInclude,
				}, nil
			})
		}
		mut, rErr := wt.ResetPaths(ctx, srcTree, idxSel, opts.LockWaitBound)
		if rErr != nil {
			return out, rErr
		}
		out.IndexMutations = mut
		out.WrittenPaths = slices.Clone(mut.Updated)
		out.RemovedPaths = slices.Clone(mut.Removed)
		if afterIdx, iErr := wt.Index(ctx); iErr == nil && afterIdx != nil {
			out.UnresolvedPaths = afterIdx.ConflictedPaths()
		}
		recordCompletedStep(ctx, opts.Events, &out.Steps, "Restore", "restore-index", fmt.Sprintf("%d paths", len(selectedPaths)))
		return out, nil
	}

	// Worktree (or combined Staged + Worktree) restore.
	coRes, err := wt.Restore(ctx, worktree.RestoreOptions{
		SourceTree:     srcTree,
		FromHEAD:       hasTreeSource && srcTree == nil,
		UpdateWorktree: updateWorktree,
		UpdateIndex:    updateIndex,
		Overlay:        opts.Overlay,
		Selector:       effectiveSel,
		Filter:         opts.Filter,
		ReadOnly:       opts.ReadOnly,
		PathValidator:  opts.PathValidator,
		LockWaitBound:  opts.LockWaitBound,
	})
	if err != nil {
		return out, err
	}
	out.Checkout = coRes
	out.WrittenPaths = slices.Clone(coRes.WrittenPaths)
	out.RemovedPaths = slices.Clone(coRes.RemovedPaths)
	if afterIdx, iErr := wt.Index(ctx); iErr == nil && afterIdx != nil {
		out.UnresolvedPaths = afterIdx.ConflictedPaths()
	}
	recordCompletedStep(ctx, opts.Events, &out.Steps, "Restore", "restore-worktree", fmt.Sprintf("%d paths", len(selectedPaths)))
	return out, nil
}
