package worktree

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	porcsub "github.com/greatliontech/git-go/porcelain/submodule"
	"github.com/greatliontech/git-go/worktree"
)

// MovePair records one planned or applied source-to-destination move.
type MovePair struct {
	Source      string
	Destination string
	Submodule   bool
	SparseOnly  bool
}

// SkippedMove records a move candidate skipped under `SkipErrors: true` (`-k`).
type SkippedMove struct {
	Source      string
	Destination string
	Check       string
	Reason      string
}

// MovePathsOptions configures [MovePaths].
type MovePathsOptions struct {
	Sources       []string
	Destination   string
	Force         bool
	SkipErrors    bool
	DryRun        bool
	IndexOnly     bool
	IncludeSparse bool
	Sparse        worktree.SparseMatcher
	Filter        worktree.Filter
	ReadOnly      worktree.ReadOnlyRule
	PathValidator index.EntryValidator
	LockWaitBound time.Duration
	Events        EventSink
}

// DefaultMovePathsOptions returns default [MovePathsOptions].
func DefaultMovePathsOptions() MovePathsOptions {
	return MovePathsOptions{}
}

// MovePathsResult reports the planned, applied, and skipped moves of
// [MovePaths].
type MovePathsResult struct {
	DryRun            bool
	Unchanged         bool
	PlannedMoves      []MovePair
	AppliedRenames    []MovePair
	IndexMovedEntries []MovePair
	Skipped           []SkippedMove
	SubmoduleMoves    []porcsub.MoveResult
	Notices           []string
	Steps             []StepRecord
}

func normalizeRelArg(raw string) (cleaned string, hadTrailingSlash bool, err error) {
	s := strings.TrimPrefix(raw, "./")
	hadSlash := len(s) > 1 && strings.HasSuffix(s, "/")
	s = strings.TrimSuffix(s, "/")
	if err := worktree.ValidatePath(s, false); err != nil {
		return "", false, err
	}
	return s, hadSlash, nil
}

func parentDirOfRel(rel string) string {
	slash := strings.LastIndexByte(rel, '/')
	if slash < 0 {
		return ""
	}
	return rel[:slash]
}

func baseNameOfRel(rel string) string {
	slash := strings.LastIndexByte(rel, '/')
	if slash < 0 {
		return rel
	}
	return rel[slash+1:]
}

// MovePaths renames or moves tracked files, directories, and/or submodules
// while preserving staged blob IDs in the index and leaving `HEAD` unchanged.
func MovePaths(ctx context.Context, target Target, opts MovePathsOptions) (MovePathsResult, error) {
	if ctx == nil {
		panic("porcelain/worktree: nil context.Context in MovePaths is misuse")
	}
	wt, err := target.requireWorktree("MovePaths", !opts.IndexOnly, true)
	if err != nil {
		return MovePathsResult{}, err
	}
	if len(opts.Sources) == 0 {
		return MovePathsResult{}, &InvalidOptionsError{
			Operation: "MovePaths",
			Option:    "Sources",
			Reason:    "at least one source path is required",
		}
	}
	if opts.Destination == "" {
		return MovePathsResult{}, &InvalidOptionsError{
			Operation: "MovePaths",
			Option:    "Destination",
			Reason:    "Destination must not be empty",
		}
	}
	if opts.LockWaitBound < 0 {
		return MovePathsResult{}, &InvalidOptionsError{
			Operation: "MovePaths",
			Option:    "LockWaitBound",
			Reason:    "LockWaitBound must be non-negative",
		}
	}

	// Path-confinement and `.git` metadata checks are NEVER bypassed by SkipErrors.
	cleanSources := make([]string, len(opts.Sources))
	for i, rawSrc := range opts.Sources {
		cs, _, nErr := normalizeRelArg(rawSrc)
		if nErr != nil {
			return MovePathsResult{}, nErr
		}
		if cs == ".git" || strings.HasPrefix(cs, ".git/") {
			return MovePathsResult{}, &InvalidOptionsError{
				Operation: "MovePaths",
				Option:    "Sources",
				Value:     rawSrc,
				Reason:    "cannot move .git metadata path",
			}
		}
		cleanSources[i] = cs
	}
	cleanDst, dstHadSlash, err := normalizeRelArg(opts.Destination)
	if err != nil {
		return MovePathsResult{}, err
	}
	if cleanDst == ".git" || strings.HasPrefix(cleanDst, ".git/") {
		return MovePathsResult{}, &InvalidOptionsError{
			Operation: "MovePaths",
			Option:    "Destination",
			Value:     opts.Destination,
			Reason:    "cannot move into .git metadata path",
		}
	}
	if err := ctx.Err(); err != nil {
		return MovePathsResult{}, err
	}

	var ws worktree.Workspace
	var renamer worktree.WorkspaceRenamer
	if !opts.IndexOnly {
		ws = wt.Workspace()
		var ok bool
		renamer, ok = worktree.ResolveWorkspaceRenamer(ws)
		if !ok {
			return MovePathsResult{}, &object.CapabilityUnavailableError{
				Capability: "worktree.WorkspaceRenamer",
				Subject:    "MovePaths",
			}
		}
	}

	effSparse := opts.Sparse
	if fn, ok := effSparse.(worktree.SparseMatcherFunc); ok && fn == nil {
		effSparse = nil
	}
	effFilter := opts.Filter
	if effFilter == nil {
		effFilter = wt.Filter()
	}
	if fn, ok := effFilter.(worktree.FilterFunc); ok && fn == nil {
		effFilter = nil
	}
	effValidator := opts.PathValidator
	if effValidator == nil {
		effValidator = wt.PathValidator()
	}
	if fn, ok := effValidator.(index.EntryValidatorFunc); ok && fn == nil {
		effValidator = nil
	}

	curIdx, err := wt.Index(ctx)
	if err != nil {
		return MovePathsResult{}, err
	}
	if curIdx == nil {
		curIdx = index.New(wt.Format())
	}

	mergedByPath := make(map[string]index.Entry)
	conflictedSet := make(map[string]bool)
	trackedDirSet := make(map[string]bool)
	for _, ent := range curIdx.Entries() {
		if ent.Stage == index.StageMerged {
			mergedByPath[ent.Path] = ent
		} else {
			conflictedSet[ent.Path] = true
		}
		p := ent.Path
		for {
			slash := strings.LastIndexByte(p, '/')
			if slash <= 0 {
				break
			}
			p = p[:slash]
			trackedDirSet[p] = true
		}
	}

	// Determine whether `cleanDst` is an existing directory (in workspace or index).
	dstIsDirInWS := false
	if ws != nil {
		if ent, lErr := ws.Lstat(ctx, cleanDst); lErr == nil {
			dstIsDirInWS = ent.Kind == worktree.KindDirectory
		} else if !errors.Is(lErr, worktree.ErrNoEntry) {
			return MovePathsResult{}, lErr
		}
	}
	dstIsDir := dstIsDirInWS || ((opts.IndexOnly || opts.IncludeSparse) && trackedDirSet[cleanDst]) || (opts.IndexOnly && dstHadSlash)
	if len(cleanSources) > 1 && !dstIsDir {
		return MovePathsResult{}, &PreconditionFailedError{
			Operation: "MovePaths",
			Check:     "destination-directory",
			Subject:   cleanDst,
			Reason:    fmt.Sprintf("destination %q is not an existing directory for multiple sources", cleanDst),
		}
	}
	if dstHadSlash && !dstIsDir {
		return MovePathsResult{}, &PreconditionFailedError{
			Operation: "MovePaths",
			Check:     "destination-directory",
			Subject:   cleanDst,
			Reason:    fmt.Sprintf("destination directory %q does not exist", cleanDst),
		}
	}

	type expandedIndexRename struct {
		oldPath       string
		newPath       string
		entry         index.Entry
		srcSparse     bool
		dstInCone     bool
		srcOnDisk     bool
		collapseClean bool
	}
	type checkedMove struct {
		srcPath               string
		dstPath               string
		isDir                 bool
		isSubmodule           bool
		sparseNoFile          bool
		cleanCollapseToSparse bool
		createDstParents      bool
		indexRenames          []expandedIndexRename
	}

	var out MovePathsResult
	out.DryRun = opts.DryRun
	var validMoves []checkedMove
	seenDstTargets := make(map[string]string)

	recordOrFail := func(src, dst, check, reason string) error {
		if opts.SkipErrors {
			out.Skipped = append(out.Skipped, SkippedMove{
				Source:      src,
				Destination: dst,
				Check:       check,
				Reason:      reason,
			})
			emitNotice(ctx, opts.Events, &out.Notices, "MovePaths", "skip", src, reason)
			return nil
		}
		return &PreconditionFailedError{
			Operation: "MovePaths",
			Check:     check,
			Subject:   src,
			Paths:     []string{src, dst},
			Reason:    reason,
		}
	}

	isEntrySparse := func(ent index.Entry) (bool, error) {
		if ent.Flags.SkipWorktree {
			return true, nil
		}
		if effSparse != nil {
			inSparse, sErr := effSparse.InSparseSet(ctx, ent.Path)
			if sErr != nil {
				return false, sErr
			}
			if !inSparse {
				return true, nil
			}
		}
		return false, nil
	}
	isPathInCone := func(path string) (bool, error) {
		if effSparse == nil {
			return true, nil
		}
		return effSparse.InSparseSet(ctx, path)
	}

	for _, src := range cleanSources {
		dst := cleanDst
		if dstIsDir {
			dst = joinPath(cleanDst, baseNameOfRel(src))
		}
		if src == dst {
			if err := recordOrFail(src, dst, "distinct-target", fmt.Sprintf("can not move %q onto itself", src)); err != nil {
				return out, err
			}
			continue
		}
		if prevSrc, dup := seenDstTargets[dst]; dup {
			if err := recordOrFail(src, dst, "unambiguous-target", fmt.Sprintf("multiple sources (%q and %q) map to destination %q", prevSrc, src, dst)); err != nil {
				return out, err
			}
			continue
		}

		// Inspect source in index and workspace.
		exactEnt, hasExact := mergedByPath[src]
		isConflicted := conflictedSet[src]
		isDirSrc := !hasExact && !isConflicted && trackedDirSet[src]

		if isConflicted {
			if err := recordOrFail(src, dst, "source-unconflicted", fmt.Sprintf("conflicted source %q cannot be moved", src)); err != nil {
				return out, err
			}
			continue
		}
		if !hasExact && !isDirSrc {
			if err := recordOrFail(src, dst, "source-tracked", fmt.Sprintf("source %q is not under version control", src)); err != nil {
				return out, err
			}
			continue
		}

		if isDirSrc && (dst == src || strings.HasPrefix(dst, src+"/")) {
			if err := recordOrFail(src, dst, "not-into-self", fmt.Sprintf("can not move directory %q into itself (%q)", src, dst)); err != nil {
				return out, err
			}
			continue
		}

		// Collect expanded index entries for `src`.
		var idxRenames []expandedIndexRename
		hasConflictedDescendant := false
		allSparse := true
		anySparse := false

		if isDirSrc {
			pfx := src + "/"
			for p := range conflictedSet {
				if strings.HasPrefix(p, pfx) {
					hasConflictedDescendant = true
					break
				}
			}
			var keys []string
			for p := range mergedByPath {
				if strings.HasPrefix(p, pfx) {
					keys = append(keys, p)
				}
			}
			slices.Sort(keys)
			for _, p := range keys {
				ent := mergedByPath[p]
				sp, spErr := isEntrySparse(ent)
				if spErr != nil {
					return out, spErr
				}
				relTail := strings.TrimPrefix(p, pfx)
				newP := dst + "/" + relTail
				dstCone, dcErr := isPathInCone(newP)
				if dcErr != nil {
					return out, dcErr
				}
				if sp || !dstCone {
					anySparse = true
				}
				if !sp {
					allSparse = false
				}
				idxRenames = append(idxRenames, expandedIndexRename{
					oldPath:   p,
					newPath:   newP,
					entry:     ent,
					srcSparse: sp,
					dstInCone: dstCone,
				})
			}
		} else {
			sp, spErr := isEntrySparse(exactEnt)
			if spErr != nil {
				return out, spErr
			}
			dstCone, dcErr := isPathInCone(dst)
			if dcErr != nil {
				return out, dcErr
			}
			anySparse = sp || !dstCone
			allSparse = sp
			idxRenames = []expandedIndexRename{{
				oldPath:   src,
				newPath:   dst,
				entry:     exactEnt,
				srcSparse: sp,
				dstInCone: dstCone,
			}}
		}

		// Enforce PathValidator on every planned destination entry BEFORE any workspace
		// mutation and NEVER suppress via SkipErrors.
		for _, ir := range idxRenames {
			if err := worktree.CheckWorktreePath(ir.newPath, ir.entry.Mode, effValidator); err != nil {
				return out, err
			}
		}

		if hasConflictedDescendant {
			if err := recordOrFail(src, dst, "source-unconflicted", fmt.Sprintf("directory %q contains conflicted entries", src)); err != nil {
				return out, err
			}
			continue
		}
		if anySparse && !opts.IncludeSparse {
			if err := recordOrFail(src, dst, "sparse-scope", fmt.Sprintf("move %q -> %q touches paths outside sparse-checkout scope (set IncludeSparse: true)", src, dst)); err != nil {
				return out, err
			}
			continue
		}

		// Check workspace presence of source, per-entry sparse state, and destination
		// parent (unless IndexOnly or sparse-only entry absent on disk).
		srcPresentOnDisk := false
		cleanCollapseToSparse := false
		createDstParents := false
		if !opts.IndexOnly && ws != nil {
			srcWS, sErr := ws.Lstat(ctx, src)
			if sErr == nil {
				srcPresentOnDisk = true
				if isDirSrc && srcWS.Kind != worktree.KindDirectory {
					if err := recordOrFail(src, dst, "source-kind", fmt.Sprintf("source %q is not a directory on disk", src)); err != nil {
						return out, err
					}
					continue
				}
			} else if errors.Is(sErr, worktree.ErrNoEntry) {
				if !allSparse {
					if err := recordOrFail(src, dst, "source-exists", fmt.Sprintf("bad source %q: file does not exist", src)); err != nil {
						return out, err
					}
					continue
				}
			} else {
				return out, sErr
			}

			missingNonSparsePath := ""
			anyOutOfConeDirty := false
			allCollapsedOrSparse := len(idxRenames) > 0
			for idx := range idxRenames {
				ir := &idxRenames[idx]
				if ir.entry.Mode == object.ModeGitlink {
					if _, lErr := ws.Lstat(ctx, ir.oldPath); lErr == nil {
						ir.srcOnDisk = true
					} else if !errors.Is(lErr, worktree.ErrNoEntry) {
						return out, lErr
					}
					if !ir.srcOnDisk && !ir.srcSparse {
						missingNonSparsePath = ir.oldPath
						break
					}
					if ir.srcOnDisk {
						allCollapsedOrSparse = false
					}
					continue
				}
				present, isDirEnt, mode, blobID, iErr := computeWorkspaceFileModeAndBlobID(ctx, wt, ir.oldPath, ir.entry.Mode, effFilter)
				if iErr != nil {
					return out, iErr
				}
				ir.srcOnDisk = present && !isDirEnt
				if !ir.srcOnDisk && !ir.srcSparse {
					missingNonSparsePath = ir.oldPath
					break
				}
				if effSparse != nil && ir.srcOnDisk && !ir.dstInCone {
					if mode == ir.entry.Mode && blobID == ir.entry.ID {
						ir.collapseClean = true
					} else {
						anyOutOfConeDirty = true
						allCollapsedOrSparse = false
					}
				} else if ir.srcOnDisk {
					allCollapsedOrSparse = false
				}
			}
			if missingNonSparsePath != "" {
				if err := recordOrFail(src, dst, "source-exists", fmt.Sprintf("bad source %q: file does not exist", missingNonSparsePath)); err != nil {
					return out, err
				}
				continue
			}

			if srcPresentOnDisk && effSparse != nil && allCollapsedOrSparse {
				cleanCollapseToSparse = true
			} else if srcPresentOnDisk && anyOutOfConeDirty {
				createDstParents = true
			}

			// Destination parent must exist on disk whenever we will rename into an
			// in-cone destination without auto-creating sparse parents!
			if srcPresentOnDisk && !cleanCollapseToSparse && !createDstParents {
				dstParent := parentDirOfRel(dst)
				if dstParent != "" {
					pEnt, pErr := ws.Lstat(ctx, dstParent)
					if pErr != nil || pEnt.Kind != worktree.KindDirectory {
						if err := recordOrFail(src, dst, "destination-parent-exists", fmt.Sprintf("destination directory %q does not exist", dstParent)); err != nil {
							return out, err
						}
						continue
					}
				}
			}

			// Check destination occupation on disk.
			if dstEnt, dErr := ws.Lstat(ctx, dst); dErr == nil {
				if dstEnt.Kind == worktree.KindDirectory || isDirSrc {
					if err := recordOrFail(src, dst, "destination-not-directory", fmt.Sprintf("cannot overwrite directory at %q", dst)); err != nil {
						return out, err
					}
					continue
				}
				if !opts.Force {
					if err := recordOrFail(src, dst, "destination-absent", fmt.Sprintf("destination %q already exists", dst)); err != nil {
						return out, err
					}
					continue
				}
			} else if !errors.Is(dErr, worktree.ErrNoEntry) {
				return out, dErr
			}
		}

		// Also check index occupation at destination (`mergedByPath` / `trackedDirSet` / `conflictedSet`).
		if trackedDirSet[dst] || conflictedSet[dst] {
			if err := recordOrFail(src, dst, "destination-conflict", fmt.Sprintf("destination %q conflicts with existing index entries", dst)); err != nil {
				return out, err
			}
			continue
		}
		if _, dstInIdx := mergedByPath[dst]; dstInIdx {
			if isDirSrc || !opts.Force {
				if err := recordOrFail(src, dst, "destination-absent", fmt.Sprintf("destination %q already exists in index", dst)); err != nil {
					return out, err
				}
				continue
			}
		}

		seenDstTargets[dst] = src
		isSub := hasExact && exactEnt.Mode == object.ModeGitlink && !opts.IndexOnly && target.submodules != nil
		cm := checkedMove{
			srcPath:               src,
			dstPath:               dst,
			isDir:                 isDirSrc,
			isSubmodule:           isSub,
			sparseNoFile:          !opts.IndexOnly && !srcPresentOnDisk,
			cleanCollapseToSparse: cleanCollapseToSparse,
			createDstParents:      createDstParents,
			indexRenames:          idxRenames,
		}
		validMoves = append(validMoves, cm)
		out.PlannedMoves = append(out.PlannedMoves, MovePair{
			Source:      src,
			Destination: dst,
			Submodule:   isSub,
			SparseOnly:  cm.sparseNoFile,
		})
	}

	if len(validMoves) == 0 {
		out.Unchanged = true
		return out, nil
	}
	if opts.DryRun {
		return out, nil
	}

	// Execute submodule moves via `porcelain/submodule.Move` and non-submodule
	// file/directory renames via `WorkspaceRenamer.Rename`, collecting index
	// updates for atomic publication!
	var pendingIdxRenames []expandedIndexRename
	var appliedPaths []string

	for _, mv := range validMoves {
		if err := ctx.Err(); err != nil {
			return out, &PhaseFailureError{
				Operation:    "MovePaths",
				Phase:        "rename-paths",
				AppliedPaths: slices.Clone(appliedPaths),
				Steps:        slices.Clone(out.Steps),
				Notices:      slices.Clone(out.Notices),
				Cause:        err,
			}
		}
		if mv.isSubmodule {
			subOpts := porcsub.DefaultMoveOptions()
			subOpts.OldPath = mv.srcPath
			subOpts.NewPath = mv.dstPath
			subRes, sErr := porcsub.Move(ctx, *target.submodules, subOpts)
			if sErr != nil {
				return out, &PhaseFailureError{
					Operation:    "MovePaths",
					Phase:        "move-submodule",
					AppliedPaths: slices.Clone(appliedPaths),
					Steps:        slices.Clone(out.Steps),
					Notices:      slices.Clone(out.Notices),
					Cause:        sErr,
				}
			}
			out.SubmoduleMoves = append(out.SubmoduleMoves, subRes)
			pair := MovePair{Source: mv.srcPath, Destination: mv.dstPath, Submodule: true}
			out.AppliedRenames = append(out.AppliedRenames, pair)
			out.IndexMovedEntries = append(out.IndexMovedEntries, pair)
			appliedPaths = append(appliedPaths, mv.dstPath)
			recordCompletedStep(ctx, opts.Events, &out.Steps, "MovePaths", "move-submodule", mv.dstPath)
			continue
		}

		if !opts.IndexOnly && mv.cleanCollapseToSparse {
			var rmOutcomes []patch.PathOutcome
			for idx, ir := range mv.indexRenames {
				if !ir.srcOnDisk {
					continue
				}
				rmOutcomes = append(rmOutcomes, patch.PathOutcome{
					PatchOrdinal: idx + 1,
					Status:       diff.StatusDeleted,
					OldPresent:   true,
					OldPath:      ir.oldPath,
					OldMode:      ir.entry.Mode,
					NewPresent:   false,
				})
			}
			if len(rmOutcomes) > 0 {
				if _, rmErr := worktree.InstallPatchBareFiles(ctx, ws, patch.ApplicationReport{Paths: rmOutcomes}, worktree.BarePatchInstallOptions{
					Filter:        effFilter,
					ReadOnly:      opts.ReadOnly,
					PathValidator: effValidator,
				}); rmErr != nil {
					return out, &PhaseFailureError{
						Operation:    "MovePaths",
						Phase:        "rename-workspace",
						AppliedPaths: slices.Clone(appliedPaths),
						Steps:        slices.Clone(out.Steps),
						Notices:      slices.Clone(out.Notices),
						Cause:        rmErr,
					}
				}
			}
			if mv.isDir {
				_ = ws.Remove(ctx, mv.srcPath)
			}
			appliedPaths = append(appliedPaths, mv.dstPath)
		} else if !opts.IndexOnly {
			if !mv.sparseNoFile {
				if mv.createDstParents {
					if dstParent := parentDirOfRel(mv.dstPath); dstParent != "" {
						if mkErr := ws.MkdirAll(ctx, dstParent); mkErr != nil {
							return out, &PhaseFailureError{
								Operation:    "MovePaths",
								Phase:        "rename-workspace",
								AppliedPaths: slices.Clone(appliedPaths),
								Steps:        slices.Clone(out.Steps),
								Notices:      slices.Clone(out.Notices),
								Cause:        mkErr,
							}
						}
					}
				}
				if rErr := renamer.Rename(ctx, mv.srcPath, mv.dstPath, opts.Force); rErr != nil {
					// Under `SkipErrors` (`-k`), a definitely unchanged failed rename can be
					// skipped, whereas ErrOutcomeUnknown, ErrOutsideRoot, and
					// ErrCapabilityUnavailable are never suppressed!
					if opts.SkipErrors &&
						!errors.Is(rErr, worktree.ErrOutcomeUnknown) &&
						!errors.Is(rErr, worktree.ErrOutsideRoot) &&
						!errors.Is(rErr, object.ErrCapabilityUnavailable) {
						out.Skipped = append(out.Skipped, SkippedMove{
							Source:      mv.srcPath,
							Destination: mv.dstPath,
							Check:       "workspace-rename",
							Reason:      rErr.Error(),
						})
						emitNotice(ctx, opts.Events, &out.Notices, "MovePaths", "skip", mv.srcPath, rErr.Error())
						continue
					}
					return out, &PhaseFailureError{
						Operation:    "MovePaths",
						Phase:        "rename-workspace",
						AppliedPaths: slices.Clone(appliedPaths),
						Steps:        slices.Clone(out.Steps),
						Notices:      slices.Clone(out.Notices),
						Cause:        rErr,
					}
				}
				out.AppliedRenames = append(out.AppliedRenames, MovePair{
					Source:      mv.srcPath,
					Destination: mv.dstPath,
				})
				appliedPaths = append(appliedPaths, mv.dstPath)
			}

			// Reconcile per-entry sparse transitions (removing clean collapsed entries
			// inside a partially-dirty directory move and materializing sparse-only
			// entries moving into the cone via InstallPatchBareFiles with Filter,
			// ReadOnly, and PathValidator).
			if effSparse != nil {
				var sparseOutcomes []patch.PathOutcome
				for idx, ir := range mv.indexRenames {
					if ir.collapseClean && ir.srcOnDisk {
						sparseOutcomes = append(sparseOutcomes, patch.PathOutcome{
							PatchOrdinal: idx + 1,
							Status:       diff.StatusDeleted,
							OldPresent:   true,
							OldPath:      ir.newPath,
							OldMode:      ir.entry.Mode,
							NewPresent:   false,
						})
						continue
					}
					if ir.dstInCone && !ir.srcOnDisk && ir.entry.Mode != object.ModeGitlink {
						rawBytes, bErr := readBlobBytesOptional(ctx, wt.Objects(), ir.entry.ID)
						if bErr != nil {
							return out, &PhaseFailureError{
								Operation:    "MovePaths",
								Phase:        "materialize-sparse",
								AppliedPaths: slices.Clone(appliedPaths),
								Steps:        slices.Clone(out.Steps),
								Notices:      slices.Clone(out.Notices),
								Cause:        bErr,
							}
						}
						sparseOutcomes = append(sparseOutcomes, patch.PathOutcome{
							PatchOrdinal:     idx + 1,
							Status:           diff.StatusAdded,
							NewPresent:       true,
							NewPath:          ir.newPath,
							NewMode:          ir.entry.Mode,
							HasResultContent: true,
							ResultContent:    rawBytes,
						})
					}
				}
				if len(sparseOutcomes) > 0 {
					instRes, instErr := worktree.InstallPatchBareFiles(ctx, ws, patch.ApplicationReport{Paths: sparseOutcomes}, worktree.BarePatchInstallOptions{
						Filter:        effFilter,
						ReadOnly:      opts.ReadOnly,
						PathValidator: effValidator,
					})
					if instErr != nil {
						return out, &PhaseFailureError{
							Operation:    "MovePaths",
							Phase:        "materialize-sparse",
							AppliedPaths: slices.Clone(appliedPaths),
							Steps:        slices.Clone(out.Steps),
							Notices:      slices.Clone(out.Notices),
							Cause:        instErr,
						}
					}
					appliedPaths = append(appliedPaths, instRes.WrittenPaths...)
					appliedPaths = append(appliedPaths, instRes.RemovedPaths...)
				}
			}
		}
		pendingIdxRenames = append(pendingIdxRenames, mv.indexRenames...)
	}

	if len(pendingIdxRenames) == 0 {
		if len(out.AppliedRenames) == 0 && len(out.SubmoduleMoves) == 0 {
			out.Unchanged = true
		}
		return out, nil
	}

	// Atomically publish all pending index entry renames under a single index
	// lease, preserving exact staged blob IDs.
	lease, err := wt.IndexStore().LockIndex(ctx, opts.LockWaitBound)
	if err != nil {
		return out, &PhaseFailureError{
			Operation:    "MovePaths",
			Phase:        "lock-index",
			AppliedPaths: slices.Clone(appliedPaths),
			Steps:        slices.Clone(out.Steps),
			Notices:      slices.Clone(out.Notices),
			Cause:        err,
		}
	}
	committed := false
	defer func() {
		if !committed {
			_ = lease.Rollback()
		}
	}()

	workIdx := index.New(wt.Format())
	if snap := lease.Snapshot(); snap.Index != nil {
		workIdx = snap.Index.Clone()
	}

	// Remove all old paths first so directory-to-child/sibling renames never collide
	// transiently inside the index.
	for _, ir := range pendingIdxRenames {
		workIdx.Remove(ir.oldPath)
		if opts.Force {
			workIdx.Remove(ir.newPath)
		}
	}
	for _, ir := range pendingIdxRenames {
		movedEnt := ir.entry
		movedEnt.Path = ir.newPath
		if effSparse != nil {
			if ir.dstInCone {
				if !opts.IndexOnly && ws != nil {
					movedEnt.Flags.SkipWorktree = false
				}
			} else if opts.IndexOnly || ws == nil || !ir.srcOnDisk || ir.collapseClean {
				movedEnt.Flags.SkipWorktree = true
			} else {
				movedEnt.Flags.SkipWorktree = false
			}
		}
		if _, sErr := workIdx.SetWithOptions(movedEnt, index.SetOptions{
			ReplaceDirectoryFile: true,
			KeepStat:             true,
		}); sErr != nil {
			return out, &PhaseFailureError{
				Operation:    "MovePaths",
				Phase:        "update-index",
				AppliedPaths: slices.Clone(appliedPaths),
				Steps:        slices.Clone(out.Steps),
				Notices:      slices.Clone(out.Notices),
				Cause:        sErr,
			}
		}
		out.IndexMovedEntries = append(out.IndexMovedEntries, MovePair{
			Source:      ir.oldPath,
			Destination: ir.newPath,
		})
	}

	if _, err := lease.Commit(ctx, workIdx); err != nil {
		return out, &PhaseFailureError{
			Operation:    "MovePaths",
			Phase:        "commit-index",
			AppliedPaths: slices.Clone(appliedPaths),
			Steps:        slices.Clone(out.Steps),
			Notices:      slices.Clone(out.Notices),
			Cause:        err,
		}
	}
	committed = true
	recordCompletedStep(ctx, opts.Events, &out.Steps, "MovePaths", "update-index", fmt.Sprintf("%d entries", len(pendingIdxRenames)))
	return out, nil
}

func joinPath(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}
