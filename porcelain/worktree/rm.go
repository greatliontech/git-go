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
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	porcsub "github.com/greatliontech/git-go/porcelain/submodule"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/worktree"
)

// RemovePathsOptions configures [RemovePaths].
type RemovePathsOptions struct {
	CommandPrefix string
	Pathspecs     []string
	Selector      diff.Selector
	GlobCompiler  pattern.GlobCompiler
	Attrs         attr.Reader
	Cached        bool
	Force         bool
	Recursive     bool
	DryRun        bool
	IgnoreUnmatch bool
	IncludeSparse bool
	Sparse        worktree.SparseMatcher
	Filter        worktree.Filter
	LockWaitBound time.Duration
	Events        EventSink
}

// DefaultRemovePathsOptions returns default [RemovePathsOptions].
func DefaultRemovePathsOptions() RemovePathsOptions {
	return RemovePathsOptions{}
}

// RemovePathsResult reports the structured outcome of [RemovePaths].
type RemovePathsResult struct {
	DryRun            bool
	Unchanged         bool
	SelectedPaths     []string
	RemovedFiles      []string
	RemovedIndexPaths []string
	RetainedPaths     []string
	SubmoduleAbsorb   *porcsub.AbsorbResult
	SubmoduleRemove   *porcsub.RemoveResult
	IndexMutations    index.MutationResult
	Notices           []string
	Steps             []StepRecord
}

type treeLeafMeta struct {
	mode object.Mode
	id   object.ID
}

func collectTreeLeafMeta(ctx context.Context, objs object.Reader, tr object.Tree, prefix string, out map[string]treeLeafMeta) error {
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
			if cErr := collectTreeLeafMeta(ctx, objs, sub, p, out); cErr != nil {
				return cErr
			}
			continue
		}
		out[p] = treeLeafMeta{mode: ent.Mode(), id: ent.TargetID()}
	}
	return nil
}

func computeWorkspaceFileModeAndBlobID(
	ctx context.Context,
	wt *worktree.Worktree,
	path string,
	idxMode object.Mode,
	fl worktree.Filter,
) (present bool, isDir bool, mode object.Mode, blobID object.ID, err error) {
	ws := wt.Workspace()
	if ws == nil {
		return false, false, 0, object.ID{}, nil
	}
	ent, lErr := ws.Lstat(ctx, path)
	if lErr != nil {
		if errors.Is(lErr, worktree.ErrNoEntry) {
			return false, false, 0, object.ID{}, nil
		}
		return false, false, 0, object.ID{}, lErr
	}
	switch ent.Kind {
	case worktree.KindDirectory:
		return true, true, object.ModeDir, object.ID{}, nil
	case worktree.KindSymlink:
		lnk, rErr := ws.Readlink(ctx, path)
		if rErr != nil {
			return false, false, 0, object.ID{}, rErr
		}
		b, bErr := object.NewBlob(ctx, wt.Format(), object.NewStringContent(lnk))
		if bErr != nil {
			return false, false, 0, object.ID{}, bErr
		}
		return true, false, object.ModeSymlink, b.ID(), nil
	case worktree.KindRegular:
		raw, rErr := ws.ReadFile(ctx, path)
		if rErr != nil {
			return false, false, 0, object.ID{}, rErr
		}
		if fl != nil {
			rc, cErr := fl.Convert(ctx, worktree.FilterRequest{Path: path, Direction: worktree.FilterClean}, bytes.NewReader(raw))
			if cErr != nil {
				return false, false, 0, object.ID{}, cErr
			}
			conv, rdErr := io.ReadAll(rc)
			clErr := rc.Close()
			if joined := errors.Join(rdErr, clErr); joined != nil {
				return false, false, 0, object.ID{}, joined
			}
			raw = conv
		}
		b, bErr := object.NewBlob(ctx, wt.Format(), object.NewBytesContent(raw))
		if bErr != nil {
			return false, false, 0, object.ID{}, bErr
		}
		effMode := object.ModeRegular
		if ws.Properties().SupportsExecutable {
			if ent.Executable {
				effMode = object.ModeExecutable
			}
		} else if idxMode == object.ModeExecutable {
			effMode = object.ModeExecutable
		}
		return true, false, effMode, b.ID(), nil
	default:
		return true, false, 0, object.ID{}, nil
	}
}

func isDirectoryOnlyMatch(rawSpec, prefix string, trackedExact map[string]bool, trackedDirs map[string]bool) bool {
	if strings.ContainsAny(rawSpec, "*?[") || strings.HasPrefix(rawSpec, ":(") {
		return false
	}
	clean := strings.TrimPrefix(rawSpec, "./")
	hadTrailingSlash := strings.HasSuffix(clean, "/")
	clean = strings.TrimSuffix(clean, "/")
	if prefix != "" && !strings.HasPrefix(clean, ":") {
		clean = strings.TrimSuffix(prefix, "/") + "/" + clean
	}
	if clean == "" || clean == "." {
		return true
	}
	if hadTrailingSlash {
		return trackedDirs[clean]
	}
	return !trackedExact[clean] && trackedDirs[clean]
}

// RemovePaths removes tracked files and/or submodule gitlinks from the working
// tree and index (or from the index alone when `Cached` is true) after
// preflighting all selection, recursive, sparse, local-modification, and
// submodule checks before any mutation.
func RemovePaths(ctx context.Context, target Target, opts RemovePathsOptions) (RemovePathsResult, error) {
	if ctx == nil {
		panic("porcelain/worktree: nil context.Context in RemovePaths is misuse")
	}
	// Even `Cached: true` inspects worktree files unless `Force` is true.
	needWS := !opts.Cached || !opts.Force
	wt, err := target.requireWorktree("RemovePaths", needWS, true)
	if err != nil {
		return RemovePathsResult{}, err
	}
	if opts.LockWaitBound < 0 {
		return RemovePathsResult{}, &InvalidOptionsError{
			Operation: "RemovePaths",
			Option:    "LockWaitBound",
			Reason:    "LockWaitBound must be non-negative",
		}
	}
	sel, _, err := compilePathspecs(ctx, "RemovePaths", opts.CommandPrefix, opts.Pathspecs, opts.Selector, opts.GlobCompiler, opts.Attrs)
	if err != nil {
		return RemovePathsResult{}, err
	}
	if sel == nil && len(opts.Pathspecs) == 0 {
		return RemovePathsResult{}, &InvalidOptionsError{
			Operation: "RemovePaths",
			Option:    "Pathspecs",
			Reason:    "RemovePaths requires at least one pathspec or a non-nil Selector",
		}
	}
	if err := ctx.Err(); err != nil {
		return RemovePathsResult{}, err
	}

	curIdx, err := wt.Index(ctx)
	if err != nil {
		return RemovePathsResult{}, err
	}
	if curIdx == nil {
		curIdx = index.New(wt.Format())
	}

	// Group index entries by path across all stages (`0..3`).
	type indexedPath struct {
		path         string
		merged       *index.Entry
		unmerged     bool
		skipWorktree bool
		isGitlink    bool
	}
	byPath := make(map[string]*indexedPath)
	trackedExact := make(map[string]bool)
	trackedDirs := make(map[string]bool)
	var orderedPaths []string

	for _, ent := range curIdx.Entries() {
		ip, exists := byPath[ent.Path]
		if !exists {
			ip = &indexedPath{path: ent.Path}
			byPath[ent.Path] = ip
			orderedPaths = append(orderedPaths, ent.Path)
			trackedExact[ent.Path] = true
			p := ent.Path
			for {
				slash := strings.LastIndexByte(p, '/')
				if slash <= 0 {
					break
				}
				p = p[:slash]
				trackedDirs[p] = true
			}
		}
		if ent.Flags.SkipWorktree {
			ip.skipWorktree = true
		}
		if ent.Mode == object.ModeGitlink {
			ip.isGitlink = true
		}
		if ent.Stage == index.StageMerged {
			cp := ent
			ip.merged = &cp
		} else {
			ip.unmerged = true
		}
	}

	// Check per-item pathspec matching and recursive directory permission.
	if len(opts.Pathspecs) > 0 {
		for _, raw := range opts.Pathspecs {
			singleSel, _, cErr := compilePathspecs(ctx, "RemovePaths", opts.CommandPrefix, []string{raw}, nil, opts.GlobCompiler, opts.Attrs)
			if cErr != nil {
				return RemovePathsResult{}, cErr
			}
			matchedAny := false
			for _, p := range orderedPaths {
				if ok, _ := pathMatchesSelector(ctx, singleSel, p); ok {
					matchedAny = true
					break
				}
			}
			if !matchedAny {
				if opts.IgnoreUnmatch {
					continue
				}
				return RemovePathsResult{}, &PreconditionFailedError{
					Operation: "RemovePaths",
					Check:     "pathspec-matched",
					Subject:   raw,
					Paths:     []string{raw},
					Reason:    fmt.Sprintf("pathspec %q did not match any tracked files", raw),
				}
			}
			if !opts.Recursive && isDirectoryOnlyMatch(raw, opts.CommandPrefix, trackedExact, trackedDirs) {
				return RemovePathsResult{}, &PreconditionFailedError{
					Operation: "RemovePaths",
					Check:     "recursive-required",
					Subject:   raw,
					Paths:     []string{raw},
					Reason:    fmt.Sprintf("not removing %q recursively without Recursive: true", raw),
				}
			}
		}
	}

	var selected []*indexedPath
	var sparseBlocked []string
	for _, p := range orderedPaths {
		ok, mErr := pathMatchesSelector(ctx, sel, p)
		if mErr != nil {
			return RemovePathsResult{}, mErr
		}
		if !ok {
			continue
		}
		ip := byPath[p]
		outOfSparse := ip.skipWorktree
		if !outOfSparse && opts.Sparse != nil {
			inSparse, sErr := opts.Sparse.InSparseSet(ctx, p)
			if sErr != nil {
				return RemovePathsResult{}, sErr
			}
			if !inSparse {
				outOfSparse = true
			}
		}
		if outOfSparse && !opts.IncludeSparse {
			sparseBlocked = append(sparseBlocked, p)
			continue
		}
		selected = append(selected, ip)
	}

	if len(sparseBlocked) > 0 && len(selected) == 0 {
		return RemovePathsResult{}, &PreconditionFailedError{
			Operation: "RemovePaths",
			Check:     "sparse-scope",
			Paths:     sparseBlocked,
			Reason:    "matched paths lie outside sparse-checkout scope (set IncludeSparse: true to include)",
		}
	}
	if len(selected) == 0 {
		if opts.IgnoreUnmatch {
			return RemovePathsResult{DryRun: opts.DryRun, Unchanged: true}, nil
		}
		return RemovePathsResult{}, &PreconditionFailedError{
			Operation: "RemovePaths",
			Check:     "pathspec-matched",
			Reason:    "selector did not match any tracked files",
		}
	}

	// Inspect HEAD tree for local-change checks when `!opts.Force`.
	headEntries := make(map[string]treeLeafMeta)
	unborn := true
	if !opts.Force {
		var ht object.Tree
		_, _, unborn, _, ht, err = inspectHeadState(ctx, target)
		if err != nil {
			return RemovePathsResult{}, err
		}
		if !unborn && ht != nil {
			if err := collectTreeLeafMeta(ctx, wt.Objects(), ht, "", headEntries); err != nil {
				return RemovePathsResult{}, err
			}
		}
	}

	fl := opts.Filter
	if fl == nil {
		fl = wt.Filter()
	}
	if fn, ok := fl.(worktree.FilterFunc); ok && fn == nil {
		fl = nil
	}

	var submodulePaths []string
	var ordinaryPaths []*indexedPath
	var dirtyBlocked []string

	for _, ip := range selected {
		if ip.isGitlink {
			submodulePaths = append(submodulePaths, ip.path)
			continue
		}
		ordinaryPaths = append(ordinaryPaths, ip)
		if opts.Force || ip.unmerged || ip.merged == nil {
			// Ordinary unmerged entries are admitted.
			continue
		}
		idxEnt := *ip.merged
		present, isDir, wtMode, wtBlobID, wErr := computeWorkspaceFileModeAndBlobID(ctx, wt, ip.path, idxEnt.Mode, fl)
		if wErr != nil {
			return RemovePathsResult{}, wErr
		}
		if !present || isDir {
			// Missing files and non-submodule entries replaced by directories are admitted.
			continue
		}

		headMeta, inHead := headEntries[ip.path]
		diffFromHead := unborn || !inHead || headMeta.mode != idxEnt.Mode || headMeta.id != idxEnt.ID
		diffFromWT := wtMode != idxEnt.Mode || wtBlobID != idxEnt.ID

		if opts.Cached {
			// Index-only (`Cached`) refuses ONLY when index differs from BOTH HEAD and
			// worktree file, exempting intent-to-add entries.
			if !idxEnt.Flags.IntentToAdd && diffFromHead && diffFromWT {
				dirtyBlocked = append(dirtyBlocked, ip.path)
			}
		} else {
			if diffFromHead || diffFromWT {
				dirtyBlocked = append(dirtyBlocked, ip.path)
			}
		}
	}

	// For submodules when no `target.Submodules()` lifecycle target is attached,
	// still enforce staged/HEAD gitlink check unless `Force` is true.
	if len(submodulePaths) > 0 && target.submodules == nil && !opts.Force {
		for _, sp := range submodulePaths {
			ip := byPath[sp]
			if ip.merged == nil {
				continue
			}
			headMeta, inHead := headEntries[sp]
			diffFromHead := unborn || !inHead || headMeta.mode != ip.merged.Mode || headMeta.id != ip.merged.ID
			if !opts.Cached && diffFromHead {
				dirtyBlocked = append(dirtyBlocked, sp)
			}
		}
	}

	if len(dirtyBlocked) > 0 {
		return RemovePathsResult{}, &PreconditionFailedError{
			Operation: "RemovePaths",
			Check:     "local-modifications",
			Subject:   dirtyBlocked[0],
			Paths:     slices.Clone(dirtyBlocked),
			Reason:    fmt.Sprintf("%d path(s) have local modifications (set Force: true to override)", len(dirtyBlocked)),
		}
	}

	out := RemovePathsResult{
		DryRun:        opts.DryRun,
		SelectedPaths: make([]string, 0, len(selected)),
	}
	for _, ip := range selected {
		out.SelectedPaths = append(out.SelectedPaths, ip.path)
	}

	if opts.DryRun {
		return out, nil
	}

	// Phase 1: Submodule removal via `porcelain/submodule`.
	if len(submodulePaths) > 0 {
		if target.submodules != nil {
			if !opts.Cached {
				absOpts := porcsub.DefaultAbsorbOptions()
				absOpts.Paths = slices.Clone(submodulePaths)
				absOpts.Recursive = true
				absRes, aErr := porcsub.Absorb(ctx, *target.submodules, absOpts)
				if aErr != nil {
					return out, aErr
				}
				out.SubmoduleAbsorb = &absRes
				recordCompletedStep(ctx, opts.Events, &out.Steps, "RemovePaths", "absorb-submodules", fmt.Sprintf("%d submodules", len(submodulePaths)))
			}
			rmOpts := porcsub.DefaultRemoveOptions()
			rmOpts.Paths = slices.Clone(submodulePaths)
			rmOpts.Force = opts.Force
			rmOpts.Cached = opts.Cached
			rmRes, rErr := porcsub.Remove(ctx, *target.submodules, rmOpts)
			if rErr != nil {
				return out, &PhaseFailureError{
					Operation:    "RemovePaths",
					Phase:        "remove-submodules",
					AppliedPaths: slices.Clone(out.RemovedFiles),
					Steps:        slices.Clone(out.Steps),
					Cause:        rErr,
				}
			}
			out.SubmoduleRemove = &rmRes
			for _, rec := range rmRes.Records {
				out.RemovedIndexPaths = append(out.RemovedIndexPaths, rec.Path)
				out.RemovedFiles = append(out.RemovedFiles, rec.RemovedPaths...)
			}
			recordCompletedStep(ctx, opts.Events, &out.Steps, "RemovePaths", "remove-submodules", fmt.Sprintf("%d submodules", len(rmRes.Records)))
		} else {
			// Fallback when no submodule lifecycle target is attached: treat gitlink as
			// index entry removal (and empty dir removal when non-cached).
			for _, sp := range submodulePaths {
				ordinaryPaths = append(ordinaryPaths, byPath[sp])
			}
		}
	}

	if len(ordinaryPaths) == 0 {
		return out, nil
	}

	// Phase 2: Remove selected worktree files (unless `Cached` is true) before
	// atomic index removal.
	if !opts.Cached && wt.Workspace() != nil {
		ws := wt.Workspace()
		parentDirs := make(map[string]bool)
		for _, ip := range ordinaryPaths {
			if err := ctx.Err(); err != nil {
				return out, &PhaseFailureError{
					Operation:    "RemovePaths",
					Phase:        "remove-files",
					AppliedPaths: slices.Clone(out.RemovedFiles),
					Steps:        slices.Clone(out.Steps),
					Cause:        err,
				}
			}
			ent, lErr := ws.Lstat(ctx, ip.path)
			if errors.Is(lErr, worktree.ErrNoEntry) {
				continue
			}
			if lErr != nil {
				return out, &PhaseFailureError{
					Operation:    "RemovePaths",
					Phase:        "remove-files",
					AppliedPaths: slices.Clone(out.RemovedFiles),
					Steps:        slices.Clone(out.Steps),
					Cause:        lErr,
				}
			}
			if ent.Kind == worktree.KindDirectory && !ip.isGitlink {
				// Non-submodule entry replaced by directory in worktree is retained on disk
				// while removed from index.
				out.RetainedPaths = append(out.RetainedPaths, ip.path)
				continue
			}
			if rErr := ws.Remove(ctx, ip.path); rErr != nil && !errors.Is(rErr, worktree.ErrNoEntry) {
				return out, &PhaseFailureError{
					Operation:    "RemovePaths",
					Phase:        "remove-files",
					AppliedPaths: slices.Clone(out.RemovedFiles),
					Steps:        slices.Clone(out.Steps),
					Cause:        rErr,
				}
			}
			out.RemovedFiles = append(out.RemovedFiles, ip.path)
			p := ip.path
			for {
				slash := strings.LastIndexByte(p, '/')
				if slash <= 0 {
					break
				}
				p = p[:slash]
				parentDirs[p] = true
			}
		}
		// Best-effort prune of emptied ancestor directories deepest-first.
		if len(parentDirs) > 0 {
			dirs := make([]string, 0, len(parentDirs))
			for d := range parentDirs {
				dirs = append(dirs, d)
			}
			slices.SortFunc(dirs, func(a, b string) int {
				da := strings.Count(a, "/")
				db := strings.Count(b, "/")
				if da != db {
					return db - da
				}
				return strings.Compare(b, a)
			})
			for _, d := range dirs {
				_ = ws.Remove(ctx, d)
			}
		}
		if len(out.RemovedFiles) > 0 {
			recordCompletedStep(ctx, opts.Events, &out.Steps, "RemovePaths", "remove-files", fmt.Sprintf("%d files", len(out.RemovedFiles)))
		}
	} else if opts.Cached {
		for _, ip := range ordinaryPaths {
			out.RetainedPaths = append(out.RetainedPaths, ip.path)
		}
	}

	// Phase 3: Atomic index removal via `wt.RemoveEntries`.
	idxRemoveList := make([]string, 0, len(ordinaryPaths))
	for _, ip := range ordinaryPaths {
		idxRemoveList = append(idxRemoveList, ip.path)
	}
	mut, err := wt.RemoveEntries(ctx, idxRemoveList, opts.LockWaitBound)
	if err != nil {
		return out, &PhaseFailureError{
			Operation:    "RemovePaths",
			Phase:        "remove-index-entries",
			AppliedPaths: slices.Clone(out.RemovedFiles),
			Steps:        slices.Clone(out.Steps),
			Cause:        err,
		}
	}
	out.IndexMutations = mut
	out.RemovedIndexPaths = append(out.RemovedIndexPaths, idxRemoveList...)
	recordCompletedStep(ctx, opts.Events, &out.Steps, "RemovePaths", "remove-index-entries", fmt.Sprintf("%d entries", len(idxRemoveList)))
	return out, nil
}
