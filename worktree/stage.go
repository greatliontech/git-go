package worktree

import (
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
	"github.com/greatliontech/git-go/object"
)

// AddItem describes one pathspec item supplied to [Worktree.Add].
//
// When Matcher is nil, Path is matched literally (exact path or directory
// prefix, with "" or "." matching all paths). Set Pattern to true when the item
// represents a wildcard, case-folded, or attribute-filtered pattern so ignored
// untracked matches are skipped rather than triggering [ErrIgnoredPathRefused].
type AddItem struct {
	Path     string
	Original string
	Pattern  bool
	Matcher  diff.Selector
}

func (it AddItem) displayString() string {
	if it.Original != "" {
		return it.Original
	}
	return it.Path
}

// LiteralAddItems constructs literal [AddItem] values for each given path.
func LiteralAddItems(paths ...string) []AddItem {
	out := make([]AddItem, len(paths))
	for i, p := range paths {
		out[i] = AddItem{Path: p, Original: p}
	}
	return out
}

// NestedRepoResolver resolves the `HEAD` commit ID of a nested Git repository
// encountered during [Worktree.Add] without Tier 1 `worktree` importing
// `gitdir` or host filesystem packages. When nil, nested-repository detection
// is disabled; pass [DotGitNestedRepoResolver] (included in
// [DefaultAddOptions]) to classify untracked directories containing a `.git`
// file or directory as nested repositories.
type NestedRepoResolver interface {
	ResolveNestedRepo(ctx context.Context, ws Workspace, dirPath string) (commitID object.ID, isNested bool, err error)
}

// NestedRepoResolverFunc adapts an ordinary function to [NestedRepoResolver].
type NestedRepoResolverFunc func(ctx context.Context, ws Workspace, dirPath string) (object.ID, bool, error)

// ResolveNestedRepo invokes f(ctx, ws, dirPath), returning (object.ID{}, false, nil)
// when f is nil.
func (f NestedRepoResolverFunc) ResolveNestedRepo(ctx context.Context, ws Workspace, dirPath string) (object.ID, bool, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in NestedRepoResolverFunc.ResolveNestedRepo is misuse")
	}
	if err := ctx.Err(); err != nil {
		return object.ID{}, false, err
	}
	if f == nil {
		return object.ID{}, false, nil
	}
	return f(ctx, ws, dirPath)
}

// DotGitNestedRepoResolver returns a [NestedRepoResolver] that classifies any
// directory containing a regular file or subdirectory named `.git` as a nested
// repository (reporting a zero commit ID unless wrapped with a resolver that
// opens the nested repository).
func DotGitNestedRepoResolver() NestedRepoResolver {
	return NestedRepoResolverFunc(func(ctx context.Context, ws Workspace, dirPath string) (object.ID, bool, error) {
		isN, err := defaultIsNestedRepository(ctx, ws, dirPath)
		return object.ID{}, isN, err
	})
}

func normNestedRepoResolver(r NestedRepoResolver) NestedRepoResolver {
	if fn, ok := r.(NestedRepoResolverFunc); ok && fn == nil {
		return nil
	}
	return r
}

// AddOptions configures [Worktree.Add] using plain scalar fields whose zero
// values mean literal off/unset.
type AddOptions struct {
	Items              []AddItem
	All                bool
	UpdateTrackedOnly  bool
	IntentToAdd        bool
	Force              bool
	AllowSkipped       bool
	Filter             Filter
	Ignore             Ignore
	PathValidator      index.EntryValidator
	NestedRepoResolver NestedRepoResolver
	LockWaitBound      time.Duration
}

// DefaultAddOptions returns standard [AddOptions] with [DotGitNestedRepoResolver].
func DefaultAddOptions() AddOptions {
	return AddOptions{
		NestedRepoResolver: DotGitNestedRepoResolver(),
	}
}

// AddResult reports the paths added, updated, removed, skipped as ignored, and
// recorded as nested-repository submodules by [Worktree.Add].
type AddResult struct {
	Added           []string
	Updated         []string
	Removed         []string
	Skipped         []string
	AddedSubmodules []string
}

func matchAddItem(ctx context.Context, it AddItem, path string, kind diff.SubjectKind) (bool, error) {
	if it.Matcher != nil {
		sel, err := diff.ApplySelector(ctx, it.Matcher, diff.SelectInput{
			Path:  path,
			Kind:  kind,
			Shape: diff.ShapeFilesOnly,
		})
		if err != nil {
			return false, err
		}
		if kind == diff.SubjectDirectory {
			return sel.Descendants.PermitsTraversal() || sel.Select, nil
		}
		return sel.Select, nil
	}
	p := strings.TrimSuffix(it.Path, "/")
	if p == "" || p == "." {
		return true, nil
	}
	if path == p {
		return true, nil
	}
	return strings.HasPrefix(path, p+"/"), nil
}

// Add stages workspace changes and removals selected by opts into w's index,
// converting regular files via [FilterClean], persisting all added blobs to w's
// object store before replacing the index once atomically, and leaving HEAD
// unchanged.
func (w *Worktree) Add(ctx context.Context, opts AddOptions) (AddResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.Add is misuse")
	}
	validator := normEntryValidator(opts.PathValidator)
	if validator == nil {
		validator = w.PathValidator()
	}

	// 1. Validate pathspec items and named paths BEFORE cancellation or reading
	//    the workspace or store.
	items := opts.Items
	if len(items) == 0 && (opts.All || opts.UpdateTrackedOnly) {
		items = []AddItem{{Path: ".", Original: ".", Pattern: true}}
	}
	if len(items) == 0 {
		return AddResult{}, &NothingMatchedError{}
	}
	for _, it := range items {
		if it.Matcher != nil {
			if sv, ok := diff.UnwrapSelectorAs[selectorValidator](it.Matcher); ok {
				if err := sv.ValidateSelector(); err != nil {
					return AddResult{}, err
				}
			}
		}
		if !it.Pattern && it.Path != "." {
			trimmed := strings.TrimSuffix(it.Path, "/")
			if err := CheckWorktreePath(trimmed, object.ModeRegular, validator); err != nil {
				return AddResult{}, err
			}
		}
	}

	// 2. Check already-raised cancellation before mutating or reading.
	if err := ctx.Err(); err != nil {
		return AddResult{}, err
	}
	if w.ws == nil {
		return AddResult{}, &WorkspaceError{Kind: ErrNoEntry, Op: "add"}
	}
	if w.indexStore == nil {
		return AddResult{}, &InvalidOptionsError{Option: "IndexStore", Reason: "Worktree has no configured index.Store"}
	}

	unlockOp, err := w.acquireOpLock(ctx, opts.LockWaitBound)
	if err != nil {
		return AddResult{}, err
	}
	defer unlockOp()

	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return AddResult{}, err
	}

	lease, err := w.indexStore.LockIndex(ctx, opts.LockWaitBound)
	if err != nil {
		return AddResult{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = lease.Rollback()
		}
	}()

	snap := lease.Snapshot()
	workIdx := index.New(w.format)
	if snap.Index != nil {
		if snap.Index.Format() != w.format {
			return AddResult{}, &object.FormatMismatchError{Expected: w.format, Actual: snap.Index.Format()}
		}
		workIdx = snap.Index.Clone()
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
	nestedRes := normNestedRepoResolver(opts.NestedRepoResolver)
	props := w.ws.Properties()

	// Collect current index knowledge: tracked paths, skip-worktree paths, and
	// recorded submodule paths.
	trackedAnyStage := make(map[string]struct{})
	stage0ByPath := make(map[string]index.Entry)
	skipPaths := make(map[string]struct{})
	submodulePaths := make(map[string]struct{})
	for _, e := range workIdx.Entries() {
		if e.Mode == object.ModeDir {
			skipPaths[strings.TrimSuffix(e.Path, "/")] = struct{}{}
			continue
		}
		trackedAnyStage[e.Path] = struct{}{}
		if e.Stage == index.StageMerged {
			stage0ByPath[e.Path] = e
			if e.Flags.SkipWorktree {
				skipPaths[e.Path] = struct{}{}
			}
		}
		if e.Mode == object.ModeGitlink {
			submodulePaths[e.Path] = struct{}{}
		}
	}

	// Reject explicit items that name a path inside a recorded submodule.
	for _, it := range items {
		if it.Pattern || it.Path == "" || it.Path == "." {
			continue
		}
		trimmed := strings.TrimSuffix(it.Path, "/")
		for subPath := range submodulePaths {
			if strings.HasPrefix(trimmed, subPath+"/") {
				return AddResult{}, &index.InvalidEntryError{
					Path:   trimmed,
					Reason: fmt.Sprintf("path %q is in submodule %q", trimmed, subPath),
				}
			}
		}
	}

	// Walk workspace to collect all candidate files, directories, and nested repos.
	type wsCandidate struct {
		path          string
		entry         WorkspaceEntry
		isDir         bool
		isNestedRepo  bool
		nestedHeadID  object.ID
		hasNestedHead bool
		ignored       bool
	}
	var wsFiles []wsCandidate
	wsFileSet := make(map[string]wsCandidate)
	wsDirs := make(map[string]bool) // dirPath -> ignored

	var walkAddDir func(dir string, ancIgnored bool) error
	walkAddDir = func(dir string, ancIgnored bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, rErr := w.ws.ReadDir(ctx, dir)
		if rErr != nil {
			if errors.Is(rErr, ErrNoEntry) {
				return nil
			}
			if errors.Is(rErr, ErrOutsideRoot) {
				return &UnsafePathError{Path: dir, Rule: "symlink-traversal", Cause: rErr}
			}
			return rErr
		}
		for _, ent := range entries {
			rel := joinRelPath(dir, ent.Name)
			if ent.Kind != KindDirectory {
				isIgn := ancIgnored
				if !isIgn && ig != nil {
					var iErr error
					isIgn, iErr = ig.IsIgnored(ctx, rel, false)
					if iErr != nil {
						return iErr
					}
				}
				c := wsCandidate{path: rel, entry: ent, ignored: isIgn}
				wsFiles = append(wsFiles, c)
				wsFileSet[rel] = c
				continue
			}

			// Do not descend into recorded submodules.
			if _, isSub := submodulePaths[rel]; isSub {
				wsDirs[rel] = false
				continue
			}

			// Check if rel has any tracked descendants; if not, check whether rel is a
			// nested repository.
			hasTrackedDesc := false
			pfx := rel + "/"
			for tp := range trackedAnyStage {
				if strings.HasPrefix(tp, pfx) {
					hasTrackedDesc = true
					break
				}
			}
			if !hasTrackedDesc {
				var nCommit object.ID
				var isNested bool
				if nestedRes != nil {
					var nErr error
					nCommit, isNested, nErr = nestedRes.ResolveNestedRepo(ctx, w.ws, rel)
					if nErr != nil {
						return nErr
					}
				}
				if isNested {
					var nErr error
					dirIgn := ancIgnored
					if !dirIgn && ig != nil {
						dirIgn, nErr = ig.IsIgnored(ctx, rel, true)
						if nErr != nil {
							return nErr
						}
					}
					c := wsCandidate{
						path:          rel,
						entry:         ent,
						isNestedRepo:  true,
						nestedHeadID:  nCommit,
						hasNestedHead: nCommit.IsSet() && !nCommit.IsNull(),
						ignored:       dirIgn,
					}
					wsFiles = append(wsFiles, c)
					wsFileSet[rel] = c
					continue
				}
			}

			dirIgn := ancIgnored
			if !dirIgn && ig != nil {
				var iErr error
				dirIgn, iErr = ig.IsIgnored(ctx, rel, true)
				if iErr != nil {
					return iErr
				}
			}
			wsDirs[rel] = dirIgn
			if err := walkAddDir(rel, dirIgn); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walkAddDir("", false); err != nil {
		return AddResult{}, err
	}

	// Evaluate per-item matching, ignored refusals, skipped-path refusals, and
	// nothing-matched checks.
	selectedAddPaths := make(map[string]wsCandidate)
	selectedRemovePaths := make(map[string]struct{})
	skippedIgnoredSet := make(map[string]struct{})
	var explicitIgnoredRefused []string
	var skippedRefusedPaths []string
	var skippedRefusedItems []string
	var unmatchedItems []string

	for _, it := range items {
		trimmed := strings.TrimSuffix(it.Path, "/")
		isExplicit := !it.Pattern && trimmed != "" && trimmed != "."

		// Explicit check for exact skip-worktree path.
		if isExplicit && !opts.AllowSkipped {
			if _, isSkip := skipPaths[trimmed]; isSkip {
				skippedRefusedPaths = append(skippedRefusedPaths, trimmed)
				continue
			}
		}
		// Explicit check for ignored untracked path or directory.
		if isExplicit && !opts.Force && !opts.UpdateTrackedOnly {
			_, isTracked := trackedAnyStage[trimmed]
			if !isTracked {
				if fc, ok := wsFileSet[trimmed]; ok && fc.ignored {
					explicitIgnoredRefused = append(explicitIgnoredRefused, trimmed)
					continue
				}
				if dirIgn, ok := wsDirs[trimmed]; ok && dirIgn {
					// Check if any tracked entry exists beneath trimmed:
					hasTrackedUnder := false
					for tp := range trackedAnyStage {
						if strings.HasPrefix(tp, trimmed+"/") {
							hasTrackedUnder = true
							break
						}
					}
					if !hasTrackedUnder {
						explicitIgnoredRefused = append(explicitIgnoredRefused, trimmed)
						continue
					}
				}
			}
		}

		matchedNonSkipped := false
		matchedOnlySkipped := false

		// Check workspace directories (a directory counts as a match in the file tree
		// when non-ignored or forced).
		for dPath, dIgn := range wsDirs {
			m, mErr := matchAddItem(ctx, it, dPath, diff.SubjectDirectory)
			if mErr != nil {
				return AddResult{}, mErr
			}
			if m && (!dIgn || opts.Force) && !opts.UpdateTrackedOnly {
				matchedNonSkipped = true
			}
		}

		// Check workspace files and nested repos.
		for _, cand := range wsFiles {
			kind := diff.SubjectRegular
			if cand.isNestedRepo {
				kind = diff.SubjectSubmodule
			}
			m, mErr := matchAddItem(ctx, it, cand.path, kind)
			if mErr != nil {
				return AddResult{}, mErr
			}
			if !m {
				continue
			}
			_, isTracked := trackedAnyStage[cand.path]
			_, isSkip := skipPaths[cand.path]
			if isSkip && !opts.AllowSkipped {
				matchedOnlySkipped = true
				continue
			}
			if !isTracked {
				if opts.UpdateTrackedOnly {
					continue
				}
				// Untracked path: check ignore rule (tracked paths are never
				// skipped as ignored).
				if cand.ignored && !opts.Force {
					skippedIgnoredSet[cand.path] = struct{}{}
					continue
				}
			}
			matchedNonSkipped = true
			selectedAddPaths[cand.path] = cand
		}

		// Check tracked index entries (for removals of deleted workspace files and
		// item-match accounting).
		for tp := range trackedAnyStage {
			e0, has0 := stage0ByPath[tp]
			kind := diff.SubjectRegular
			if has0 && e0.Mode == object.ModeGitlink {
				kind = diff.SubjectSubmodule
			}
			m, mErr := matchAddItem(ctx, it, tp, kind)
			if mErr != nil {
				return AddResult{}, mErr
			}
			if !m {
				continue
			}
			if _, isSkip := skipPaths[tp]; isSkip && !opts.AllowSkipped {
				matchedOnlySkipped = true
				continue
			}
			matchedNonSkipped = true
			if _, onDisk := wsFileSet[tp]; !onDisk {
				if has0 && e0.Mode == object.ModeGitlink {
					// Check whether submodule directory still exists on disk:
					if _, dirExists := wsDirs[tp]; dirExists {
						continue
					}
				}
				selectedRemovePaths[tp] = struct{}{}
			}
		}

		if !matchedNonSkipped {
			if matchedOnlySkipped && !opts.AllowSkipped {
				skippedRefusedItems = append(skippedRefusedItems, it.displayString())
			} else if !(opts.All && len(opts.Items) == 0) && !(opts.UpdateTrackedOnly && len(opts.Items) == 0) {
				unmatchedItems = append(unmatchedItems, it.displayString())
			}
		}
	}

	// Precedence: IgnoredPathError -> SkippedPathError -> NothingMatchedError.
	if len(explicitIgnoredRefused) > 0 {
		slices.Sort(explicitIgnoredRefused)
		return AddResult{}, &IgnoredPathError{Paths: slices.Compact(explicitIgnoredRefused)}
	}
	if len(skippedRefusedPaths) > 0 || len(skippedRefusedItems) > 0 {
		slices.Sort(skippedRefusedPaths)
		slices.Sort(skippedRefusedItems)
		return AddResult{}, &SkippedPathError{
			Paths: slices.Compact(skippedRefusedPaths),
			Items: slices.Compact(skippedRefusedItems),
		}
	}
	if len(unmatchedItems) > 0 {
		return AddResult{}, &NothingMatchedError{Items: unmatchedItems}
	}

	// Sort selected paths deterministically and convert/validate all entries BEFORE
	// persisting or mutating the index.
	addKeys := make([]string, 0, len(selectedAddPaths))
	for p := range selectedAddPaths {
		addKeys = append(addKeys, p)
	}
	slices.Sort(addKeys)

	type stagedCandidate struct {
		entry    index.Entry
		keepStat bool
		isNested bool
	}
	var stagedList []stagedCandidate
	var blobsToPersist []object.Object

	for _, p := range addKeys {
		if err := ctx.Err(); err != nil {
			return AddResult{}, err
		}
		cand := selectedAddPaths[p]

		// Nested repository:
		if cand.isNestedRepo {
			if err := CheckWorktreePath(p, object.ModeGitlink, validator); err != nil {
				return AddResult{}, err
			}
			if !cand.hasNestedHead || cand.nestedHeadID.Format() != w.format {
				return AddResult{}, &index.InvalidEntryError{
					Path:   p,
					Reason: "nested repository HEAD does not resolve to a valid commit",
				}
			}
			stagedList = append(stagedList, stagedCandidate{
				entry: index.Entry{
					Path:  p,
					Mode:  object.ModeGitlink,
					ID:    cand.nestedHeadID,
					Stage: index.StageMerged,
				},
				isNested: true,
			})
			continue
		}

		// Determine mode:
		var mode object.Mode
		prevEnt, hadPrev := stage0ByPath[p]
		switch cand.entry.Kind {
		case KindSymlink:
			mode = object.ModeSymlink
		case KindRegular:
			if hadPrev && prevEnt.Mode == object.ModeSymlink && !props.SupportsSymlinks {
				mode = object.ModeSymlink
			} else if props.SupportsExecutable {
				if cand.entry.Executable {
					mode = object.ModeExecutable
				} else {
					mode = object.ModeRegular
				}
			} else if hadPrev && (prevEnt.Mode == object.ModeExecutable || prevEnt.Mode == object.ModeRegular) {
				mode = prevEnt.Mode
			} else {
				mode = object.ModeRegular
			}
		default:
			return AddResult{}, &index.InvalidEntryError{
				Path:   p,
				Reason: fmt.Sprintf("unsupported workspace entry kind %s", cand.entry.Kind),
			}
		}

		// Mode-aware unsafe path check (for example, `.gitmodules` as
		// `ModeSymlink` must fail with `ErrUnsafePath` rather than
		// `ErrInvalidEntry`).
		if err := CheckWorktreePath(p, mode, validator); err != nil {
			return AddResult{}, err
		}

		if opts.IntentToAdd && !hadPrev && !workIdx.IsPathConflicted(p) {
			stagedList = append(stagedList, stagedCandidate{
				entry: index.Entry{
					Path:  p,
					Mode:  mode,
					ID:    w.format.EmptyBlobID(),
					Stage: index.StageMerged,
					Flags: index.Flags{IntentToAdd: true},
				},
				keepStat: false,
			})
			continue
		}

		// Convert content.
		var blobData []byte
		if cand.entry.Kind == KindSymlink {
			target, lErr := w.ws.Readlink(ctx, p)
			if lErr != nil {
				if errors.Is(lErr, ErrOutsideRoot) {
					return AddResult{}, &UnsafePathError{Path: p, Rule: "symlink-traversal", Cause: lErr}
				}
				return AddResult{}, lErr
			}
			blobData = []byte(target)
		} else if mode == object.ModeSymlink && !props.SupportsSymlinks {
			raw, rErr := w.ws.ReadFile(ctx, p)
			if rErr != nil {
				return AddResult{}, rErr
			}
			blobData = raw
		} else {
			rc, oErr := w.ws.Open(ctx, p)
			if oErr != nil {
				if errors.Is(oErr, ErrOutsideRoot) {
					return AddResult{}, &UnsafePathError{Path: p, Rule: "symlink-traversal", Cause: oErr}
				}
				return AddResult{}, oErr
			}
			var reader io.Reader = rc
			var fCloser io.Closer
			if fl != nil {
				converted, cErr := fl.Convert(ctx, FilterRequest{
					Path:      p,
					Direction: FilterClean,
				}, rc)
				if cErr != nil {
					_ = rc.Close()
					return AddResult{}, cErr
				}
				reader = converted
				fCloser = converted
			}
			var rErr error
			blobData, rErr = io.ReadAll(reader)
			if fCloser != nil {
				rErr = errors.Join(rErr, fCloser.Close())
			}
			rErr = errors.Join(rErr, rc.Close())
			if rErr != nil {
				return AddResult{}, rErr
			}
		}

		blobObj, bErr := object.NewBlob(ctx, w.format, object.NewBytesContent(blobData))
		if bErr != nil {
			return AddResult{}, bErr
		}
		blobsToPersist = append(blobsToPersist, blobObj)

		// Staging clears IntentToAdd and AssumeValid while retaining SkipWorktree on a
		// forced sparse entry.
		var nextFlags index.Flags
		if hadPrev && prevEnt.Flags.SkipWorktree {
			nextFlags.SkipWorktree = true
		}
		stagedList = append(stagedList, stagedCandidate{
			entry: index.Entry{
				Path:  p,
				Mode:  mode,
				ID:    blobObj.ID(),
				Stage: index.StageMerged,
				Flags: nextFlags,
				Stat:  index.StatFromObserved(cand.entry.Stat),
			},
			keepStat: true,
		})
	}

	// Persist all blob objects BEFORE replacing the index.
	if len(blobsToPersist) > 0 {
		if err := w.objs.Persist(ctx, blobsToPersist...); err != nil {
			return AddResult{}, err
		}
	}

	var out AddResult
	removeKeys := make([]string, 0, len(selectedRemovePaths))
	for rp := range selectedRemovePaths {
		if _, beingAdded := selectedAddPaths[rp]; !beingAdded {
			removeKeys = append(removeKeys, rp)
		}
	}
	slices.Sort(removeKeys)
	if len(removeKeys) > 0 {
		rmRes, rErr := workIdx.Remove(removeKeys...)
		if rErr != nil {
			return AddResult{}, rErr
		}
		out.Removed = append(out.Removed, rmRes.Removed...)
	}

	for _, sc := range stagedList {
		mRes, sErr := workIdx.SetWithOptions(sc.entry, index.SetOptions{
			ReplaceDirectoryFile: true,
			KeepStat:             sc.keepStat,
		})
		if sErr != nil {
			return AddResult{}, sErr
		}
		out.Added = append(out.Added, mRes.Added...)
		out.Updated = append(out.Updated, mRes.Updated...)
		out.Removed = append(out.Removed, mRes.Removed...)
		if sc.isNested {
			out.AddedSubmodules = append(out.AddedSubmodules, sc.entry.Path)
		}
	}

	for sp := range skippedIgnoredSet {
		out.Skipped = append(out.Skipped, sp)
	}
	slices.Sort(out.Added)
	out.Added = slices.Compact(out.Added)
	slices.Sort(out.Updated)
	out.Updated = slices.Compact(out.Updated)
	slices.Sort(out.Removed)
	out.Removed = slices.Compact(out.Removed)
	slices.Sort(out.Skipped)

	// Single atomic index replacement.
	if _, err := lease.Commit(ctx, workIdx); err != nil {
		return AddResult{}, err
	}
	committed = true
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return out, err
	}
	return out, nil
}

// DirectSetOptions configures [Worktree.SetEntries].
type DirectSetOptions struct {
	ReplaceDirectoryFile bool
	LockWaitBound        time.Duration
}

// DefaultDirectSetOptions returns zero-value [DirectSetOptions].
func DefaultDirectSetOptions() DirectSetOptions {
	return DirectSetOptions{}
}

// SetEntries places entries directly into w's index without reading the object
// store or workspace and replaces the index once atomically.
func (w *Worktree) SetEntries(ctx context.Context, entries []index.Entry, opts DirectSetOptions) (index.MutationResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.SetEntries is misuse")
	}
	// Validate entries upfront before cancellation.
	validator := w.PathValidator()
	for _, e := range entries {
		if err := index.ValidateEntry(e, w.format, false, validator); err != nil {
			return index.MutationResult{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return index.MutationResult{}, err
	}
	if w.indexStore == nil {
		return index.MutationResult{}, &InvalidOptionsError{Option: "IndexStore", Reason: "Worktree has no configured index.Store"}
	}

	unlockOp, err := w.acquireOpLock(ctx, opts.LockWaitBound)
	if err != nil {
		return index.MutationResult{}, err
	}
	defer unlockOp()

	lease, err := w.indexStore.LockIndex(ctx, opts.LockWaitBound)
	if err != nil {
		return index.MutationResult{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = lease.Rollback()
		}
	}()

	workIdx := index.New(w.format)
	if snap := lease.Snapshot(); snap.Index != nil {
		workIdx = snap.Index.Clone()
	}
	if validator != nil && workIdx.Validator() == nil {
		workIdx.SetValidator(validator)
	}

	var res index.MutationResult
	for _, e := range entries {
		sub, sErr := workIdx.SetWithOptions(e, index.SetOptions{
			ReplaceDirectoryFile: opts.ReplaceDirectoryFile,
			KeepStat:             false,
		})
		if sErr != nil {
			return index.MutationResult{}, sErr
		}
		res.Added = append(res.Added, sub.Added...)
		res.Updated = append(res.Updated, sub.Updated...)
		res.Removed = append(res.Removed, sub.Removed...)
	}
	if _, err := lease.Commit(ctx, workIdx); err != nil {
		return index.MutationResult{}, err
	}
	committed = true
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return res, err
	}
	return res, nil
}

// RemoveEntries deletes all stages for each named path from w's index, saving
// any removed conflict stages in `REUC` while leaving workspace files and HEAD
// untouched.
func (w *Worktree) RemoveEntries(ctx context.Context, paths []string, lockWait time.Duration) (index.MutationResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.RemoveEntries is misuse")
	}
	for _, p := range paths {
		if err := index.ValidateEntryPath(p, false); err != nil {
			return index.MutationResult{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return index.MutationResult{}, err
	}
	if w.indexStore == nil {
		return index.MutationResult{}, &InvalidOptionsError{Option: "IndexStore", Reason: "Worktree has no configured index.Store"}
	}

	unlockOp, err := w.acquireOpLock(ctx, lockWait)
	if err != nil {
		return index.MutationResult{}, err
	}
	defer unlockOp()

	lease, err := w.indexStore.LockIndex(ctx, lockWait)
	if err != nil {
		return index.MutationResult{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = lease.Rollback()
		}
	}()

	workIdx := index.New(w.format)
	if snap := lease.Snapshot(); snap.Index != nil {
		workIdx = snap.Index.Clone()
	}
	res, err := workIdx.Remove(paths...)
	if err != nil {
		return index.MutationResult{}, err
	}
	if _, err := lease.Commit(ctx, workIdx); err != nil {
		return index.MutationResult{}, err
	}
	committed = true
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return res, err
	}
	return res, nil
}

// SetEntryFlags updates the flags of `(path, stage)` in w's index atomically
// while leaving Mode, ID, Stat, workspace files, and HEAD unchanged.
func (w *Worktree) SetEntryFlags(ctx context.Context, path string, stage index.Stage, flags index.Flags, lockWait time.Duration) (index.MutationResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.SetEntryFlags is misuse")
	}
	if !stage.Valid() {
		return index.MutationResult{}, &index.InvalidEntryError{Path: path, Stage: stage, Reason: "invalid stage"}
	}
	if err := index.ValidateEntryPath(path, true); err != nil {
		return index.MutationResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return index.MutationResult{}, err
	}
	if w.indexStore == nil {
		return index.MutationResult{}, &InvalidOptionsError{Option: "IndexStore", Reason: "Worktree has no configured index.Store"}
	}

	unlockOp, err := w.acquireOpLock(ctx, lockWait)
	if err != nil {
		return index.MutationResult{}, err
	}
	defer unlockOp()

	lease, err := w.indexStore.LockIndex(ctx, lockWait)
	if err != nil {
		return index.MutationResult{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = lease.Rollback()
		}
	}()

	workIdx := index.New(w.format)
	if snap := lease.Snapshot(); snap.Index != nil {
		workIdx = snap.Index.Clone()
	}
	res, err := workIdx.SetFlags(path, stage, flags)
	if err != nil {
		return index.MutationResult{}, err
	}
	if _, err := lease.Commit(ctx, workIdx); err != nil {
		return index.MutationResult{}, err
	}
	committed = true
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return res, err
	}
	return res, nil
}

// ResolveConflict replaces conflicted stages (1..3) at path with a single
// settled stage-0 entry holding mode and id, recording the former conflict
// stages in `REUC` without changing HEAD or advancing any sequence.
func (w *Worktree) ResolveConflict(ctx context.Context, path string, mode object.Mode, id object.ID, lockWait time.Duration) (index.MutationResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.ResolveConflict is misuse")
	}
	validator := w.PathValidator()
	if err := index.ValidateEntry(index.Entry{Path: path, Mode: mode, ID: id, Stage: index.StageMerged}, w.format, false, validator); err != nil {
		return index.MutationResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return index.MutationResult{}, err
	}
	if w.indexStore == nil {
		return index.MutationResult{}, &InvalidOptionsError{Option: "IndexStore", Reason: "Worktree has no configured index.Store"}
	}

	unlockOp, err := w.acquireOpLock(ctx, lockWait)
	if err != nil {
		return index.MutationResult{}, err
	}
	defer unlockOp()

	lease, err := w.indexStore.LockIndex(ctx, lockWait)
	if err != nil {
		return index.MutationResult{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = lease.Rollback()
		}
	}()

	workIdx := index.New(w.format)
	if snap := lease.Snapshot(); snap.Index != nil {
		workIdx = snap.Index.Clone()
	}
	res, err := workIdx.Resolve(path, mode, id)
	if err != nil {
		return index.MutationResult{}, err
	}
	if _, err := lease.Commit(ctx, workIdx); err != nil {
		return index.MutationResult{}, err
	}
	committed = true
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return res, err
	}
	return res, nil
}

// ResetPaths resets index entries matched by sel to their entries in tree (or
// removes them when absent from tree), keeping fingerprints on unchanged and
// unselected entries and leaving workspace files and HEAD unchanged.
func (w *Worktree) ResetPaths(ctx context.Context, tree object.Tree, sel diff.Selector, lockWait time.Duration) (index.MutationResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.ResetPaths is misuse")
	}
	if sel != nil {
		if sv, ok := diff.UnwrapSelectorAs[selectorValidator](sel); ok {
			if err := sv.ValidateSelector(); err != nil {
				return index.MutationResult{}, err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return index.MutationResult{}, err
	}
	if w.indexStore == nil {
		return index.MutationResult{}, &InvalidOptionsError{Option: "IndexStore", Reason: "Worktree has no configured index.Store"}
	}

	unlockOp, err := w.acquireOpLock(ctx, lockWait)
	if err != nil {
		return index.MutationResult{}, err
	}
	defer unlockOp()

	lease, err := w.indexStore.LockIndex(ctx, lockWait)
	if err != nil {
		return index.MutationResult{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = lease.Rollback()
		}
	}()

	workIdx := index.New(w.format)
	if snap := lease.Snapshot(); snap.Index != nil {
		workIdx = snap.Index.Clone()
	}
	var boundTree object.Tree
	if tree != nil {
		boundTree = bindTree(tree, w.objs)
	}

	var evalErr error
	res, err := workIdx.ResetPaths(ctx, boundTree, func(p string) bool {
		if evalErr != nil || sel == nil {
			return evalErr == nil
		}
		m, mErr := matchPathSelector(ctx, sel, p, diff.SubjectRegular)
		if mErr != nil {
			evalErr = mErr
			return false
		}
		return m.Select
	})
	if evalErr != nil {
		return index.MutationResult{}, evalErr
	}
	if err != nil {
		return index.MutationResult{}, err
	}
	if _, err := lease.Commit(ctx, workIdx); err != nil {
		return index.MutationResult{}, err
	}
	committed = true
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return res, err
	}
	return res, nil
}

// PartialStageOptions configures [Worktree.PartialStage].
type PartialStageOptions struct {
	Patch         patch.Patch
	WirePatch     []byte
	Apply         patch.ApplyOptions
	Filter        Filter
	BaseSnapshot  *index.Snapshot
	LockWaitBound time.Duration
}

// DefaultPartialStageOptions returns standard partial-staging options
// initialized with [patch.DefaultApplyOptions].
func DefaultPartialStageOptions() PartialStageOptions {
	return PartialStageOptions{
		Apply: patch.DefaultApplyOptions(),
	}
}

// PartialStageResult reports the application report, index mutation paths, and
// persisted blob IDs of [Worktree.PartialStage].
type PartialStageResult struct {
	Report       patch.ApplicationReport
	Mutations    index.MutationResult
	PersistedIDs []object.ID
}

// PartialStage applies selected, split, or edited patch hunks to w's index
// without mutating workspace files or HEAD, finishing all selection and
// applicability checks before persisting blobs or replacing the index.
func (w *Worktree) PartialStage(ctx context.Context, opts PartialStageOptions) (PartialStageResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.PartialStage is misuse")
	}
	if len(opts.WirePatch) > 0 && len(opts.Patch.Files) > 0 {
		return PartialStageResult{}, &InvalidOptionsError{
			Option: "WirePatch",
			Reason: "Patch and WirePatch are mutually exclusive",
		}
	}
	applyOpts := opts.Apply
	applyOpts.Format = w.format
	applyOpts.TargetProfile = patch.TargetCached
	if err := patch.ValidateApplyOptions(applyOpts); err != nil {
		return PartialStageResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return PartialStageResult{}, err
	}
	if w.indexStore == nil {
		return PartialStageResult{}, &InvalidOptionsError{Option: "IndexStore", Reason: "Worktree has no configured index.Store"}
	}

	unlockOp, err := w.acquireOpLock(ctx, opts.LockWaitBound)
	if err != nil {
		return PartialStageResult{}, err
	}
	defer unlockOp()

	var baseSnap index.Snapshot
	if opts.BaseSnapshot != nil {
		baseSnap = *opts.BaseSnapshot
	} else {
		baseSnap, err = w.indexStore.ReadIndex(ctx)
		if err != nil {
			return PartialStageResult{}, err
		}
	}
	baseIdx := index.New(w.format)
	if baseSnap.Index != nil {
		baseIdx = baseSnap.Index.Clone()
	}

	targetSrc := NewIndexTargetSource(baseIdx, w.objs)
	var rep patch.ApplicationReport
	if len(opts.WirePatch) > 0 {
		rep, err = patch.ApplyWire(ctx, targetSrc, w.objs, opts.WirePatch, applyOpts)
	} else {
		p := opts.Patch
		if !p.Format.Valid() {
			p.Format = w.format
		}
		rep, err = patch.Apply(ctx, targetSrc, w.objs, p, applyOpts)
	}
	if err != nil {
		return PartialStageResult{}, err
	}

	fl := opts.Filter
	if fl == nil {
		fl = w.filter
	}
	if fn, ok := fl.(FilterFunc); ok && fn == nil {
		fl = nil
	}

	instRes, err := w.installReportIntoIndex(ctx, baseSnap, rep, fl, true, opts.LockWaitBound)
	return PartialStageResult{
		Report:       rep,
		Mutations:    instRes.Mutations,
		PersistedIDs: instRes.PersistedIDs,
	}, err
}

// WriteTree builds and persists the root and subtree objects of w's index to
// w's object store, failing with [index.ErrUnmerged] if any conflict stage
// remains, and updates the index's `TREE` cache-tree extension.
func (w *Worktree) WriteTree(ctx context.Context, lockWait time.Duration) (object.Tree, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.WriteTree is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if w.indexStore == nil {
		idx := index.New(w.format)
		return idx.BuildTree(ctx, w.objs)
	}

	unlockOp, err := w.acquireOpLock(ctx, lockWait)
	if err != nil {
		return nil, err
	}
	defer unlockOp()

	lease, err := w.indexStore.LockIndex(ctx, lockWait)
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = lease.Rollback()
		}
	}()

	workIdx := index.New(w.format)
	if snap := lease.Snapshot(); snap.Index != nil {
		if snap.Index.Format() != w.format {
			return nil, &object.FormatMismatchError{Expected: w.format, Actual: snap.Index.Format()}
		}
		workIdx = snap.Index.Clone()
	}
	rootTree, err := workIdx.BuildTree(ctx, w.objs)
	if err != nil {
		return nil, err
	}
	if _, err := lease.Commit(ctx, workIdx); err != nil {
		return nil, err
	}
	committed = true
	return rootTree, nil
}
