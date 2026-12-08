package submodule

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	rulesub "github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/worktree"
)

// checkSubmoduleCleanForRemoval enforces clean-state preconditions before
// submodule removal or deinitialization independently of `submodule.<name>.ignore`
// suppression:
//   - `stagedChanged`: parent HEAD lacks the entry, is not a gitlink, or has a
//     different commit ID (or parent index is conflicted).
//   - `localChanged`: populated child HEAD differs from `gl.RecordedID`, or
//     child worktree has tracked changes or non-ignored untracked files.
//
// Noncached removal (`!cached`) refuses when `stagedChanged || localChanged`.
// Cached removal (`cached`) refuses only when `stagedChanged && localChanged`.
func checkSubmoduleCleanForRemoval(
	ctx context.Context,
	gl indexGitlink,
	headTreeMap map[string]flatTreeEntry,
	handle ChildHandle,
	cached bool,
) error {
	subName := ""
	if handle != nil {
		subName = handle.SubmoduleName()
	}

	headEnt, inHead := headTreeMap[gl.Path]
	stagedChanged := gl.Conflicted || !inHead || headEnt.mode != object.ModeGitlink || headEnt.id != gl.RecordedID

	localChanged := false
	if handle != nil && handle.Populated() {
		cRepo, cWT, closeChild, oErr := handle.Open(ctx)
		if oErr != nil {
			return oErr
		}
		hRef := effectiveChildHeadRef(cRepo, cWT)
		hRes, hErr := reference.Resolve(ctx, cRepo.References(), hRef)
		if hErr != nil || hRes.Unborn || hRes.ID != gl.RecordedID {
			localChanged = true
		} else if cWT != nil && cWT.Workspace() != nil {
			stRep, stErr := cWT.Status(ctx, worktree.StatusOptions{
				Untracked:          worktree.UntrackedNormal,
				NestedRepoDetector: worktree.DotGitNestedRepoDetector(),
			})
			if stErr != nil {
				callCloser(closeChild)
				return stErr
			}
			if len(stRep.Staged) > 0 || len(stRep.Unstaged) > 0 || len(stRep.Conflicts) > 0 || len(stRep.Untracked) > 0 {
				localChanged = true
			}
		}
		callCloser(closeChild)
	}

	if cached {
		if stagedChanged && localChanged {
			return &rulesub.LifecycleRefusedError{
				Submodule: subName,
				Check:     "dirty-submodule-cached",
				Path:      gl.Path,
				Detail:    "submodule has both staged gitlink changes and local modifications; pass Force to remove",
			}
		}
		return nil
	}
	if stagedChanged || localChanged {
		return &rulesub.LifecycleRefusedError{
			Submodule: subName,
			Check:     "dirty-submodule",
			Path:      gl.Path,
			Detail:    "submodule has staged gitlink or local working-tree modifications; pass Force to proceed",
		}
	}
	return nil
}

func cloneLeaseIndex(t Target, lease index.Lease) *index.Index {
	workIdx := index.New(t.format())
	if snap := lease.Snapshot(); snap.Index != nil {
		workIdx = snap.Index.Clone()
	}
	if t.wt != nil {
		if validator := t.wt.PathValidator(); validator != nil && workIdx.Validator() == nil {
			workIdx.SetValidator(validator)
		}
	}
	return workIdx
}

// AbsorbOptions configures [Absorb].
type AbsorbOptions struct {
	Paths        []string
	Selector     diff.Selector
	Recursive    bool
	Declarations DeclarationSource
}

// DefaultAbsorbOptions returns standard [AbsorbOptions].
func DefaultAbsorbOptions() AbsorbOptions {
	return AbsorbOptions{
		Declarations: SourceAuto,
	}
}

// AbsorbRecord describes one submodule absorbed or repaired by [Absorb].
type AbsorbRecord struct {
	Submodule           string
	Path                string
	DisplayPath         string
	Relocated           bool
	RepairedLinks       bool
	OldGitDir           string
	NewGitDir           string
	RepairedDescendants []string
	UnrepairedLinks     []string
}

// AbsorbResult reports all records and ordered execution steps of [Absorb].
type AbsorbResult struct {
	Records []AbsorbRecord
	Steps   []StepRecord
}

// Absorb relocates in-place submodule `.git` directories into the resolver's
// module area (and repairs missing/dangling `.git` or stale `core.worktree` and
// affected descendant links and `submodule.<desc>.gitdir` mappings) without
// moving `HEAD` or changing the parent gitlink.
func Absorb(ctx context.Context, t Target, opts AbsorbOptions) (AbsorbResult, error) {
	if ctx == nil {
		panic("porcelain/submodule: nil context.Context in Absorb is misuse")
	}
	if !opts.Declarations.Valid() {
		return AbsorbResult{}, &rulesub.LifecycleRefusedError{
			Check:  "declaration-source",
			Value:  opts.Declarations.String(),
			Detail: "invalid DeclarationSource",
		}
	}
	if err := validateSubmodulePathSelection(opts.Paths, opts.Selector); err != nil {
		return AbsorbResult{}, err
	}
	if err := t.checkValid("Absorb", true); err != nil {
		return AbsorbResult{}, err
	}
	if t.resolver == nil {
		return AbsorbResult{}, &object.CapabilityUnavailableError{
			Capability: "submodule.Resolver",
			Subject:    "submodule.Absorb",
		}
	}

	// Safety-first declaration and path symlink checks BEFORE cancellation.
	bg := context.Background()
	if dsPre, dErr := t.readDeclarations(bg, opts.Declarations); dErr == nil {
		if idxPre, iErr := t.readIndex(bg); iErr == nil {
			allGL := collectIndexGitlinks(idxPre)
			checkGL := allGL
			if len(opts.Paths) > 0 || hasPathSelector(opts.Selector) {
				if sel, sErr := selectGitlinks(bg, allGL, opts.Paths, opts.Selector, t.attrs); sErr == nil {
					checkGL = sel
				}
			}
			for _, gl := range checkGL {
				subName := ""
				if d, ok := dsPre.ByPath(gl.Path); ok {
					subName = d.Name
					if !d.Safe() {
						return AbsorbResult{}, checkDeclarationSafety(d)
					}
				}
				if sErr := t.checkWorkspaceSymlinkSafety(subName, gl.Path); sErr != nil {
					return AbsorbResult{}, sErr
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return AbsorbResult{}, err
	}

	ctx, releaseOp, err := t.holdParentOperation(ctx)
	if err != nil {
		return AbsorbResult{}, err
	}
	defer releaseOp()

	return absorbInternal(ctx, t, opts, "")
}

func openChildTargetForRepair(ctx context.Context, t Target, subName, subPath string, caseFold bool) (Target, func()) {
	if t.resolver == nil {
		return Target{}, func() {}
	}
	reH, err := t.resolver.ResolveSubmodule(ctx, ResolveRequest{
		Name:           subName,
		HasDeclaration: subName != "",
		Path:           subPath,
		ForWrite:       false,
		CaseFold:       caseFold,
	})
	if err != nil || reH == nil || !reH.Populated() {
		return Target{}, func() {}
	}
	cRepo, cWT, closeFn, oErr := reH.Open(ctx)
	if oErr != nil || cWT == nil {
		callCloser(closeFn)
		return Target{}, func() {}
	}
	ct, tErr := reH.ChildTarget(ctx, cRepo, cWT, t)
	if tErr != nil {
		callCloser(closeFn)
		return Target{}, func() {}
	}
	return ct, func() { callCloser(closeFn) }
}

func absorbInternal(ctx context.Context, t Target, opts AbsorbOptions, superPrefix string) (AbsorbResult, error) {
	var res AbsorbResult
	idx, err := t.readIndex(ctx)
	if err != nil {
		return res, err
	}
	allGitlinks := collectIndexGitlinks(idx)
	selected, err := selectGitlinks(ctx, allGitlinks, opts.Paths, opts.Selector, t.attrs)
	if err != nil {
		return res, err
	}
	declSet, err := t.readDeclarations(ctx, opts.Declarations)
	if err != nil {
		return res, err
	}

	var (
		subPathCfg  bool
		ignoreCase  bool
		allMappings map[string]string
	)
	if t.cfg != nil {
		flags, fErr := t.cfg.ReadLayoutFlags(ctx)
		if fErr != nil {
			return res, fErr
		}
		subPathCfg = flags.SubmodulePathConfig
		ignoreCase = flags.IgnoreCase
		if subPathCfg {
			allMappings, err = t.cfg.ListGitDirs(ctx)
			if err != nil {
				return res, err
			}
		}
	}
	caseFold := t.caseFold || ignoreCase
	waitBound := t.effectiveWaitBound()

	// Precheck declarations & symlink safety on all selected gitlinks.
	for _, gl := range selected {
		decl, ok := declSet.ByPath(gl.Path)
		if !ok {
			return res, &rulesub.UndeclaredError{Path: gl.Path}
		}
		if err := checkDeclarationSafety(decl); err != nil {
			return res, err
		}
		if err := t.checkWorkspaceSymlinkSafety(decl.Name, gl.Path); err != nil {
			return res, err
		}
	}

	for i, gl := range selected {
		if cErr := ctx.Err(); cErr != nil {
			for _, rem := range selected[i:] {
				res.Steps = append(res.Steps, StepRecord{Path: rem.Path, Step: "absorb", Status: StepUnattempted})
			}
			return res, cErr
		}
		displayPath := gl.Path
		if superPrefix != "" {
			displayPath = superPrefix + gl.Path
		}
		decl, _ := declSet.ByPath(gl.Path)
		if err := t.checkWorkspaceSymlinkSafety(decl.Name, gl.Path); err != nil {
			return res, err
		}

		req := ResolveRequest{
			Name:                decl.Name,
			HasDeclaration:      true,
			Path:                gl.Path,
			ForWrite:            true,
			SubmodulePathConfig: subPathCfg,
			AllMappings:         allMappings,
			CaseFold:            caseFold,
		}
		if subPathCfg {
			if t.cfg == nil {
				return res, &object.CapabilityUnavailableError{
					Capability: "submodule.ConfigStore",
					Subject:    decl.Name,
				}
			}
			mVal, mOrig, _, lErr := t.lookupConfiguredGitDir(ctx, decl.Name, true, allMappings, true)
			if lErr != nil {
				return res, lErr
			}
			req.ConfiguredMapping = opt.Of(mVal)
			req.MappingOrigin = mOrig
		}

		handle, rErr := t.resolver.ResolveSubmodule(ctx, req)
		if rErr != nil {
			return res, rErr
		}
		if err := handle.CheckForeign(ctx); err != nil {
			return res, err
		}
		absHandle, ok := handle.(AbsorbableChild)
		if !ok || absHandle == nil {
			return res, &object.CapabilityUnavailableError{
				Capability: "submodule.AbsorbableChild",
				Subject:    decl.Name,
			}
		}

		rec := AbsorbRecord{
			Submodule:   decl.Name,
			Path:        gl.Path,
			DisplayPath: displayPath,
			NewGitDir:   absHandle.GitDirPath(),
		}

		switch {
		case absHandle.InPlaceGitDir():
			hasLinked, lErr := absHandle.HasLinkedWorktrees(ctx)
			if lErr != nil {
				return res, lErr
			}
			if hasLinked {
				return res, &rulesub.LifecycleRefusedError{
					Submodule: decl.Name,
					Check:     "linked-worktrees",
					Path:      gl.Path,
					Detail:    "submodule repository with linked worktrees cannot be absorbed",
				}
			}

			if err := absHandle.CheckCreationOverlap(ctx); err != nil {
				return res, err
			}
			if absHandle.RetainedGitDirExists() {
				return res, &rulesub.LifecycleRefusedError{
					Submodule:      decl.Name,
					Check:          "destination-occupied",
					Path:           gl.Path,
					RepositoryPath: absHandle.GitDirPath(),
					Detail:         "absorption destination already holds an existing repository",
				}
			}

			oldInPlaceGitDir := absHandle.ExpectedInPlaceGitDir()
			rec.OldGitDir = oldInPlaceGitDir

			// Revalidate observed path right before Step 1.
			if err := t.checkWorkspaceSymlinkSafety(decl.Name, gl.Path); err != nil {
				return res, err
			}

			// Step 1: Atomic durable rename of `<worktree>/.git` -> `<gitDirPath>`.
			if err := absHandle.RelocateInPlaceToGitDir(ctx); err != nil {
				res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "relocate-gitdir", Status: StepFailed, Detail: err.Error()})
				return res, err
			}
			rec.Relocated = true
			res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "relocate-gitdir", Status: StepApplied})

			// Step 2: Publish `.git` file and `core.worktree`.
			if err := t.checkWorkspaceSymlinkSafety(decl.Name, gl.Path); err != nil {
				rec.UnrepairedLinks = append(rec.UnrepairedLinks, gl.Path)
				res.Records = append(res.Records, rec)
				return res, err
			}
			if _, _, lErr := absHandle.WriteAbsorbedLinks(ctx, gl.Path, waitBound); lErr != nil {
				rec.UnrepairedLinks = append(rec.UnrepairedLinks, gl.Path)
				res.Records = append(res.Records, rec)
				res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "write-links", Status: StepFailed, Detail: lErr.Error()})
				return res, lErr
			}
			rec.RepairedLinks = true
			res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "write-links", Status: StepApplied})

			// Step 3: Rewrite any relocated `submodule.<desc>.gitdir` mappings and repair
			// affected descendant `.git` + `core.worktree` links.
			if oldInPlaceGitDir != "" && absHandle.GitDirPath() != "" {
				childTarget, closeRepairChild := openChildTargetForRepair(ctx, t, decl.Name, gl.Path, caseFold)
				repDesc, rDescErr := absHandle.RepairRelocatedDescendants(
					ctx,
					oldInPlaceGitDir,
					absHandle.GitDirPath(),
					childTarget,
					t,
					waitBound,
				)
				closeRepairChild()
				rec.RepairedDescendants = repDesc
				if rDescErr != nil {
					res.Records = append(res.Records, rec)
					res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "repair-descendants", Status: StepFailed, Detail: rDescErr.Error()})
					return res, rDescErr
				}
				if len(repDesc) > 0 {
					res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "repair-descendants", Status: StepApplied})
				}
			}

		case absHandle.PathExists() && absHandle.PathIsDir() && absHandle.RetainedGitDirExists():
			needsLinkRepair, nrErr := absHandle.NeedsAbsorbedLinkRepair(ctx, gl.Path)
			if nrErr != nil {
				return res, nrErr
			}
			if !needsLinkRepair {
				popH, pErr := t.resolver.ResolveSubmodule(ctx, ResolveRequest{
					Name:           decl.Name,
					HasDeclaration: true,
					Path:           gl.Path,
					ForWrite:       false,
					CaseFold:       caseFold,
				})
				if pErr == nil && popH != nil && childCanonicalGitDir(popH) != "" && childCanonicalGitDir(popH) != absHandle.CanonicalGitDir() {
					return res, &rulesub.LifecycleRefusedError{
						Submodule:      decl.Name,
						Check:          "destination-mismatch",
						Path:           gl.Path,
						RepositoryPath: absHandle.GitDirPath(),
						Detail:         "populated submodule points to a different repository than its configured/module destination",
					}
				}
			}

			if needsLinkRepair {
				if err := t.checkWorkspaceSymlinkSafety(decl.Name, gl.Path); err != nil {
					rec.UnrepairedLinks = append(rec.UnrepairedLinks, gl.Path)
					res.Records = append(res.Records, rec)
					return res, err
				}
				if _, _, lErr := absHandle.WriteAbsorbedLinks(ctx, gl.Path, waitBound); lErr != nil {
					rec.UnrepairedLinks = append(rec.UnrepairedLinks, gl.Path)
					res.Records = append(res.Records, rec)
					res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "repair-links", Status: StepFailed, Detail: lErr.Error()})
					return res, lErr
				}
				rec.RepairedLinks = true
				res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "repair-links", Status: StepApplied})
			}

			if oldInPlace := absHandle.ExpectedInPlaceGitDir(); oldInPlace != "" && absHandle.GitDirPath() != "" {
				childTarget, closeRepairChild := openChildTargetForRepair(ctx, t, decl.Name, gl.Path, caseFold)
				repDesc, rDescErr := absHandle.RepairRelocatedDescendants(
					ctx,
					oldInPlace,
					absHandle.GitDirPath(),
					childTarget,
					t,
					waitBound,
				)
				closeRepairChild()
				rec.RepairedDescendants = append(rec.RepairedDescendants, repDesc...)
				if rDescErr != nil {
					res.Records = append(res.Records, rec)
					res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "repair-descendants", Status: StepFailed, Detail: rDescErr.Error()})
					return res, rDescErr
				}
				if len(repDesc) > 0 {
					res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "repair-descendants", Status: StepApplied})
				}
			}
		}

		res.Records = append(res.Records, rec)

		if opts.Recursive {
			reH, reErr := t.resolver.ResolveSubmodule(ctx, ResolveRequest{
				Name:           decl.Name,
				HasDeclaration: true,
				Path:           gl.Path,
				ForWrite:       false,
				CaseFold:       caseFold,
			})
			if reErr != nil {
				return res, reErr
			}
			if reH != nil && reH.Populated() {
				cRepo, cWT, closeChild, oErr := reH.Open(ctx)
				if oErr != nil {
					return res, oErr
				}
				if cWT != nil {
					childCtx, releaseChildOp, holdErr := cWT.HoldOperation(ctx, waitBound)
					if holdErr != nil {
						callCloser(closeChild)
						return res, holdErr
					}
					childTarget, tErr := reH.ChildTarget(childCtx, cRepo, cWT, t)
					if tErr != nil {
						releaseChildOp()
						callCloser(closeChild)
						return res, tErr
					}
					subRes, subErr := absorbInternal(childCtx, childTarget, AbsorbOptions{
						Recursive:    true,
						Declarations: opts.Declarations,
					}, displayPath+"/")
					releaseChildOp()
					callCloser(closeChild)
					res.Records = append(res.Records, subRes.Records...)
					res.Steps = append(res.Steps, subRes.Steps...)
					if subErr != nil {
						return res, subErr
					}
					continue
				}
				callCloser(closeChild)
			}
		}
	}
	return res, nil
}

// RemoveOptions configures [Remove].
type RemoveOptions struct {
	Paths        []string
	Selector     diff.Selector
	Force        bool
	Cached       bool
	Declarations DeclarationSource
}

// DefaultRemoveOptions returns standard [RemoveOptions].
func DefaultRemoveOptions() RemoveOptions {
	return RemoveOptions{
		Declarations: SourceAuto,
	}
}

// RemoveRecord describes one submodule removed by [Remove].
type RemoveRecord struct {
	Submodule        string
	Path             string
	Declared         bool
	Cached           bool
	RemovedPaths     []string
	EditedGitmodules bool
	RetainedGitDir   string
	RemovedGitlinkID object.ID
}

// RemoveResult reports all records and ordered steps of [Remove].
type RemoveResult struct {
	Records []RemoveRecord
	Steps   []StepRecord
}

// Remove removes selected submodule gitlinks (and in noncached mode depopulates
// their absorbed worktrees and removes their `.gitmodules` sections while
// retaining absorbed repository storage and `submodule.<name>.gitdir`
// mappings).
func Remove(ctx context.Context, t Target, opts RemoveOptions) (RemoveResult, error) {
	if ctx == nil {
		panic("porcelain/submodule: nil context.Context in Remove is misuse")
	}
	if !opts.Declarations.Valid() {
		return RemoveResult{}, &rulesub.LifecycleRefusedError{
			Check:  "declaration-source",
			Value:  opts.Declarations.String(),
			Detail: "invalid DeclarationSource",
		}
	}
	if err := validateSubmodulePathSelection(opts.Paths, opts.Selector); err != nil {
		return RemoveResult{}, err
	}
	if len(opts.Paths) == 0 && !hasPathSelector(opts.Selector) {
		return RemoveResult{}, &rulesub.LifecycleRefusedError{
			Check:  "remove-paths",
			Detail: "Remove requires explicit Paths or Selector",
		}
	}
	if err := t.checkValid("Remove", true); err != nil {
		return RemoveResult{}, err
	}
	if t.wt.IndexStore() == nil {
		return RemoveResult{}, &object.CapabilityUnavailableError{
			Capability: "index.Store",
			Subject:    "submodule.Remove",
		}
	}
	var persister object.Persister
	if !opts.Cached {
		var pErr error
		persister, pErr = t.requireObjectPersister("submodule.Remove")
		if pErr != nil {
			return RemoveResult{}, pErr
		}
	}

	// Safety-first on any present declarations and symlink paths BEFORE
	// cancellation.
	bg := context.Background()
	if dsPre, dErr := t.readDeclarations(bg, opts.Declarations); dErr == nil {
		if idxPre, iErr := t.readIndex(bg); iErr == nil {
			allGL := collectIndexGitlinks(idxPre)
			if sel, sErr := selectGitlinks(bg, allGL, opts.Paths, opts.Selector, t.attrs); sErr == nil {
				for _, gl := range sel {
					if cause, ok := rulesub.CheckPath(gl.Path); !ok {
						return RemoveResult{}, &rulesub.UnsafeDeclarationError{Path: gl.Path, Cause: cause}
					}
					subName := ""
					if d, ok := dsPre.ByPath(gl.Path); ok {
						subName = d.Name
						if !d.Safe() {
							return RemoveResult{}, checkDeclarationSafety(d)
						}
					}
					if sErr := t.checkWorkspaceSymlinkSafety(subName, gl.Path); sErr != nil {
						return RemoveResult{}, sErr
					}
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return RemoveResult{}, err
	}

	ctx, releaseOp, err := t.holdParentOperation(ctx)
	if err != nil {
		return RemoveResult{}, err
	}
	defer releaseOp()

	waitBound := t.effectiveWaitBound()

	// Hold `index.lock` across precondition verification and index updates.
	lease, err := t.wt.IndexStore().LockIndex(ctx, waitBound)
	if err != nil {
		return RemoveResult{}, err
	}
	leaseActive := true
	defer func() {
		if leaseActive {
			_ = lease.Rollback()
		}
	}()

	idx := cloneLeaseIndex(t, lease)
	allGitlinks := collectIndexGitlinks(idx)
	selected, err := selectGitlinks(ctx, allGitlinks, opts.Paths, opts.Selector, t.attrs)
	if err != nil {
		return RemoveResult{}, err
	}

	// `.gitmodules` unstaged/unmerged checks:
	//   - Both cached and noncached refuse unstaged edits against stage-0 `.gitmodules`.
	//   - Noncached also refuses unmerged `.gitmodules`, while cached admits it.
	if err := checkUnstagedGitmodules(ctx, t, idx); err != nil {
		return RemoveResult{}, err
	}
	if !opts.Cached && hasUnmergedGitmodules(idx) {
		return RemoveResult{}, &rulesub.LifecycleRefusedError{
			Check:  "gitmodules-unmerged",
			Path:   ".gitmodules",
			Detail: "cannot edit unmerged .gitmodules during non-cached removal",
		}
	}

	declSet, err := t.readDeclarations(ctx, opts.Declarations)
	if err != nil {
		return RemoveResult{}, err
	}
	_, headTree, hasHead, err := t.headCommitAndTree(ctx)
	if err != nil {
		return RemoveResult{}, err
	}
	headTreeMap := make(map[string]flatTreeEntry)
	if hasHead && headTree != nil {
		if err := flattenTreeEntries(ctx, t.objs, headTree, "", headTreeMap); err != nil {
			return RemoveResult{}, err
		}
	}

	var (
		subPathCfg  bool
		ignoreCase  bool
		allMappings map[string]string
	)
	if t.cfg != nil {
		flags, fErr := t.cfg.ReadLayoutFlags(ctx)
		if fErr != nil {
			return RemoveResult{}, fErr
		}
		subPathCfg = flags.SubmodulePathConfig
		ignoreCase = flags.IgnoreCase
		if subPathCfg {
			allMappings, err = t.cfg.ListGitDirs(ctx)
			if err != nil {
				return RemoveResult{}, err
			}
		}
	}
	caseFold := t.caseFold || ignoreCase

	type removePlan struct {
		gl     indexGitlink
		decl   *rulesub.Declaration
		handle ChildHandle
	}
	plans := make([]removePlan, 0, len(selected))
	for _, gl := range selected {
		var decl *rulesub.Declaration
		subName := ""
		if d, ok := declSet.ByPath(gl.Path); ok {
			if err := checkDeclarationSafety(d); err != nil {
				return RemoveResult{}, err
			}
			dCopy := d
			decl = &dCopy
			subName = d.Name
		}
		if err := t.checkWorkspaceSymlinkSafety(subName, gl.Path); err != nil {
			return RemoveResult{}, err
		}

		var handle ChildHandle
		if t.resolver != nil {
			req := ResolveRequest{
				Name:                subName,
				HasDeclaration:      decl != nil,
				Path:                gl.Path,
				ForWrite:            false,
				SubmodulePathConfig: subPathCfg,
				AllMappings:         allMappings,
				CaseFold:            caseFold,
			}
			if subPathCfg && t.cfg != nil && subName != "" {
				m, orig, hasMap, mErr := t.lookupConfiguredGitDir(ctx, subName, true, allMappings, false)
				if mErr != nil {
					return RemoveResult{}, mErr
				}
				if hasMap {
					req.ConfiguredMapping = opt.Of(m)
					req.MappingOrigin = orig
				} else {
					popProbe, pErr := t.resolver.ResolveSubmodule(ctx, ResolveRequest{
						Path:     gl.Path,
						ForWrite: false,
						CaseFold: caseFold,
					})
					if pErr != nil {
						return RemoveResult{}, pErr
					}
					if popProbe == nil || !popProbe.Populated() {
						req.Name = ""
						req.HasDeclaration = false
						req.SubmodulePathConfig = false
					}
				}
			}
			var rErr error
			handle, rErr = t.resolver.ResolveSubmodule(ctx, req)
			if rErr != nil {
				return RemoveResult{}, rErr
			}
		}

		// Noncached storage check BEFORE dirtiness check and independently of Force.
		if !opts.Cached && handle != nil && handle.Populated() {
			if childInPlaceGitDir(handle) {
				return RemoveResult{}, &rulesub.UsesGitDirectoryError{
					Submodule: subName,
					Path:      gl.Path,
					GitDir:    childExpectedInPlaceGitDir(handle),
				}
			}
			descs, dErr := childFindDescendants(ctx, handle)
			if dErr != nil {
				return RemoveResult{}, dErr
			}
			for _, d := range descs {
				if d.InPlaceGitDir {
					return RemoveResult{}, &rulesub.UsesGitDirectoryError{
						Submodule: subName,
						Path:      gl.Path + "/" + d.RelPath,
						GitDir:    d.ResolvedGitDir,
					}
				}
			}
		}

		if !opts.Force {
			if dErr := checkSubmoduleCleanForRemoval(ctx, gl, headTreeMap, handle, opts.Cached); dErr != nil {
				return RemoveResult{}, dErr
			}
		}
		plans = append(plans, removePlan{gl: gl, decl: decl, handle: handle})
	}

	var res RemoveResult

	// Cached removal: atomic over the held parent `index.lock` alone!
	if opts.Cached {
		rmPaths := make([]string, 0, len(plans))
		for _, p := range plans {
			rmPaths = append(rmPaths, p.gl.Path)
		}
		if len(rmPaths) > 0 {
			if _, err := idx.Remove(rmPaths...); err != nil {
				res.Steps = append(res.Steps, StepRecord{Step: "remove-index-cached", Status: StepFailed, Detail: err.Error()})
				return res, err
			}
			if _, err := lease.Commit(ctx, idx); err != nil {
				res.Steps = append(res.Steps, StepRecord{Step: "remove-index-cached", Status: StepFailed, Detail: err.Error()})
				return res, err
			}
			leaseActive = false
		}
		for _, p := range plans {
			subName := ""
			if p.decl != nil {
				subName = p.decl.Name
			}
			res.Records = append(res.Records, RemoveRecord{
				Submodule:        subName,
				Path:             p.gl.Path,
				Declared:         p.decl != nil,
				Cached:           true,
				RemovedGitlinkID: p.gl.RecordedID,
			})
		}
		res.Steps = append(res.Steps, StepRecord{Step: "remove-index-cached", Status: StepApplied})
		return res, nil
	}

	// Noncached removal: keep `index.lock` held across each submodule's steps,
	// committing per submodule and re-acquiring immediately for the next submodule
	// under the held parent operation exclusion!
	for i, p := range plans {
		if i > 0 && !leaseActive {
			var lErr error
			lease, lErr = t.wt.IndexStore().LockIndex(ctx, waitBound)
			if lErr != nil {
				for _, rem := range plans[i:] {
					res.Steps = append(res.Steps, StepRecord{Path: rem.gl.Path, Step: "remove", Status: StepUnattempted})
				}
				return res, lErr
			}
			leaseActive = true
			idx = cloneLeaseIndex(t, lease)
		}
		if cErr := ctx.Err(); cErr != nil {
			for _, rem := range plans[i:] {
				res.Steps = append(res.Steps, StepRecord{Path: rem.gl.Path, Step: "remove", Status: StepUnattempted})
			}
			return res, cErr
		}
		subName := ""
		if p.decl != nil {
			subName = p.decl.Name
		}
		if err := t.checkWorkspaceSymlinkSafety(subName, p.gl.Path); err != nil {
			return res, err
		}

		rec := RemoveRecord{
			Submodule:        subName,
			Path:             p.gl.Path,
			Declared:         p.decl != nil,
			RemovedGitlinkID: p.gl.RecordedID,
		}
		if p.handle != nil {
			rec.RetainedGitDir = childGitDirPath(p.handle)
		}

		// Step 1: Depopulate child worktree without deleting absorbed gitdir.
		if p.handle != nil && p.handle.PathExists() {
			removedPaths, dpErr := p.handle.DepopulateWorktree(ctx, false)
			if dpErr != nil {
				res.Records = append(res.Records, rec)
				res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: p.gl.Path, Step: "depopulate", Status: StepFailed, Detail: dpErr.Error()})
				return res, dpErr
			}
			rec.RemovedPaths = removedPaths
			res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: p.gl.Path, Step: "depopulate", Status: StepApplied})
		}

		// Step 2: Remove `[submodule "<name>"]` from `.gitmodules` when declared.
		var gmSetEntries []index.Entry
		if p.decl != nil && t.wt.Workspace() != nil {
			rawGM, gmExists, rErr := readWorkspaceGitmodules(ctx, t.wt.Workspace())
			if rErr != nil {
				res.Records = append(res.Records, rec)
				return res, rErr
			}
			if gmExists {
				editedGM, changed, eErr := rulesub.RemoveDeclaration(ctx, rawGM, p.decl.Name)
				if eErr != nil {
					res.Records = append(res.Records, rec)
					res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: p.gl.Path, Step: "edit-gitmodules", Status: StepFailed, Detail: eErr.Error()})
					return res, eErr
				}
				if changed {
					if wErr := writeWorkspaceGitmodules(ctx, t.wt.Workspace(), editedGM); wErr != nil {
						res.Records = append(res.Records, rec)
						res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: p.gl.Path, Step: "edit-gitmodules", Status: StepFailed, Detail: wErr.Error()})
						return res, wErr
					}
					gmBlob, bErr := object.NewBlob(ctx, t.format(), object.NewBytesContent(editedGM))
					if bErr != nil {
						res.Records = append(res.Records, rec)
						return res, bErr
					}
					if pErr := persister.Persist(ctx, gmBlob); pErr != nil {
						res.Records = append(res.Records, rec)
						return res, pErr
					}
					gmMode := object.ModeRegular
					if curGM, ok := idx.EntryStage(".gitmodules", index.StageMerged); ok && curGM.Mode.Valid() {
						gmMode = curGM.Mode
					}
					gmSetEntries = append(gmSetEntries, index.Entry{
						Path:  ".gitmodules",
						Mode:  gmMode,
						ID:    gmBlob.ID(),
						Stage: index.StageMerged,
					})
					rec.EditedGitmodules = true
					res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: p.gl.Path, Step: "edit-gitmodules", Status: StepApplied})
				}
			}
		}

		// Step 3: Atomically remove gitlink and stage `.gitmodules` (only when edited).
		if _, err := idx.Remove(p.gl.Path); err != nil {
			res.Records = append(res.Records, rec)
			res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: p.gl.Path, Step: "update-index", Status: StepFailed, Detail: err.Error()})
			return res, err
		}
		for _, e := range gmSetEntries {
			if _, err := idx.SetWithOptions(e, index.SetOptions{KeepStat: false}); err != nil {
				res.Records = append(res.Records, rec)
				res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: p.gl.Path, Step: "update-index", Status: StepFailed, Detail: err.Error()})
				return res, err
			}
		}
		if _, err := lease.Commit(ctx, idx); err != nil {
			res.Records = append(res.Records, rec)
			res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: p.gl.Path, Step: "update-index", Status: StepFailed, Detail: err.Error()})
			return res, err
		}
		leaseActive = false
		res.Records = append(res.Records, rec)
		res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: p.gl.Path, Step: "update-index", Status: StepApplied})
	}
	return res, nil
}

// MoveOptions configures [Move].
type MoveOptions struct {
	OldPath      string
	NewPath      string
	Declarations DeclarationSource
}

// DefaultMoveOptions returns standard [MoveOptions].
func DefaultMoveOptions() MoveOptions {
	return MoveOptions{
		Declarations: SourceAuto,
	}
}

// MoveResult reports the completed or stopped relocation of [Move].
type MoveResult struct {
	Submodule           string
	Declared            bool
	OldPath             string
	NewPath             string
	StagedID            object.ID
	GitDir              string
	InPlace             bool
	EditedGitmodules    bool
	RepairedDescendants []string
	UnrepairedLinks     []string
	Steps               []StepRecord
}

// Move relocates a submodule worktree from `opts.OldPath` to `opts.NewPath`,
// updates `.gitmodules` `path` when declared, repairs absorbed `.git` and
// `core.worktree` links (preserving unabsorbed in-place `.git` directories in
// place), and atomically updates the parent index while preserving the staged
// gitlink object ID and submodule name.
func Move(ctx context.Context, t Target, opts MoveOptions) (MoveResult, error) {
	if ctx == nil {
		panic("porcelain/submodule: nil context.Context in Move is misuse")
	}
	if !opts.Declarations.Valid() {
		return MoveResult{}, &rulesub.LifecycleRefusedError{
			Check:  "declaration-source",
			Value:  opts.Declarations.String(),
			Detail: "invalid DeclarationSource",
		}
	}
	oldRaw := strings.TrimSuffix(opts.OldPath, "/")
	newRaw := strings.TrimSuffix(opts.NewPath, "/")
	if cause, ok := rulesub.CheckPath(oldRaw); !ok {
		return MoveResult{}, &rulesub.UnsafeDeclarationError{
			Path:   oldRaw,
			Cause:  cause,
			Detail: fmt.Sprintf("unsafe source submodule path (%s)", cause),
		}
	}
	if cause, ok := rulesub.CheckPath(newRaw); !ok {
		return MoveResult{}, &rulesub.UnsafeDeclarationError{
			Path:   newRaw,
			Cause:  cause,
			Detail: fmt.Sprintf("unsafe destination submodule path (%s)", cause),
		}
	}
	if oldRaw == "" || newRaw == "" {
		return MoveResult{}, &rulesub.LifecycleRefusedError{
			Check:  "move-paths",
			Path:   cmp.Or(oldRaw, newRaw),
			Detail: "OldPath and NewPath must be non-empty",
		}
	}
	oldPath, err := normalizeRelativeSubmodulePath(oldRaw, "submodule-move", "", "")
	if err != nil {
		return MoveResult{}, err
	}
	newPath, err := normalizeRelativeSubmodulePath(newRaw, "submodule-move", "", "")
	if err != nil {
		return MoveResult{}, err
	}
	if err := t.checkValid("Move", true); err != nil {
		return MoveResult{}, err
	}
	if t.resolver == nil {
		return MoveResult{}, &object.CapabilityUnavailableError{
			Capability: "submodule.Resolver",
			Subject:    "submodule.Move",
		}
	}
	if t.wt.Workspace() == nil {
		return MoveResult{}, &object.CapabilityUnavailableError{
			Capability: "worktree.Workspace",
			Subject:    "submodule.Move",
		}
	}
	if t.wt.IndexStore() == nil {
		return MoveResult{}, &object.CapabilityUnavailableError{
			Capability: "index.Store",
			Subject:    "submodule.Move",
		}
	}
	persister, err := t.requireObjectPersister("submodule.Move")
	if err != nil {
		return MoveResult{}, err
	}

	// Safety-first on declaration and source/destination workspace symlink checks
	// BEFORE cancellation.
	bg := context.Background()
	subNamePre := ""
	if dsPre, dErr := t.readDeclarations(bg, opts.Declarations); dErr == nil {
		if d, ok := dsPre.ByPath(oldPath); ok {
			subNamePre = d.Name
			if !d.Safe() {
				return MoveResult{}, checkDeclarationSafety(d)
			}
		}
	}
	if err := t.checkWorkspaceSymlinkSafety(subNamePre, oldPath); err != nil {
		return MoveResult{}, err
	}
	if err := t.checkWorkspaceSymlinkSafety(subNamePre, newPath); err != nil {
		return MoveResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return MoveResult{}, err
	}

	if oldPath == newPath || strings.HasPrefix(newPath, oldPath+"/") {
		return MoveResult{}, &rulesub.LifecycleRefusedError{
			Check:  "move-into-self",
			Path:   oldPath,
			Value:  newPath,
			Detail: "cannot move submodule into itself",
		}
	}

	ctx, releaseOp, err := t.holdParentOperation(ctx)
	if err != nil {
		return MoveResult{}, err
	}
	defer releaseOp()

	waitBound := t.effectiveWaitBound()
	lease, err := t.wt.IndexStore().LockIndex(ctx, waitBound)
	if err != nil {
		return MoveResult{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = lease.Rollback()
		}
	}()

	idx := cloneLeaseIndex(t, lease)
	if err := checkUnstagedGitmodules(ctx, t, idx); err != nil {
		return MoveResult{}, err
	}
	if hasUnmergedGitmodules(idx) {
		return MoveResult{}, &rulesub.LifecycleRefusedError{
			Check:  "gitmodules-unmerged",
			Path:   ".gitmodules",
			Detail: "cannot move submodule with unmerged .gitmodules",
		}
	}

	// Verify source gitlink exists at stage 0 without conflict stages, and
	// destination is unoccupied in index.
	var srcEntry index.Entry
	hasSrc := false
	for _, ent := range idx.Entries() {
		if ent.Path == oldPath {
			if ent.Stage != index.StageMerged || ent.Mode != object.ModeGitlink {
				return MoveResult{}, &rulesub.LifecycleRefusedError{
					Check:  "source-conflicted-or-non-gitlink",
					Path:   oldPath,
					Detail: "source path is conflicted or not a stage-0 gitlink",
				}
			}
			srcEntry = ent
			hasSrc = true
			continue
		}
		if ent.Path == newPath || strings.HasPrefix(ent.Path, newPath+"/") || strings.HasPrefix(newPath, ent.Path+"/") {
			return MoveResult{}, &rulesub.LifecycleRefusedError{
				Check:  "destination-occupied-index",
				Path:   newPath,
				Value:  ent.Path,
				Detail: fmt.Sprintf("destination %q conflicts with indexed path %q", newPath, ent.Path),
			}
		}
	}
	if !hasSrc {
		return MoveResult{}, &rulesub.LifecycleRefusedError{
			Check:  "source-missing",
			Path:   oldPath,
			Detail: "source submodule gitlink not found in index",
		}
	}

	// Check destination parent exists and destination itself is unoccupied in
	// workspace.
	if slash := strings.LastIndexByte(newPath, '/'); slash > 0 {
		parentRel := newPath[:slash]
		pSt, pErr := t.wt.Workspace().Lstat(ctx, parentRel)
		if pErr != nil {
			if errors.Is(pErr, worktree.ErrNoEntry) {
				return MoveResult{}, &rulesub.LifecycleRefusedError{
					Check:  "destination-parent-missing",
					Path:   newPath,
					Value:  parentRel,
					Detail: fmt.Sprintf("destination directory %q does not exist", parentRel),
				}
			}
			return MoveResult{}, pErr
		}
		if pSt.Kind != worktree.KindDirectory {
			return MoveResult{}, &rulesub.LifecycleRefusedError{
				Check:  "destination-parent-not-dir",
				Path:   newPath,
				Value:  parentRel,
				Detail: fmt.Sprintf("destination parent %q is not a directory", parentRel),
			}
		}
	}
	if _, dstErr := t.wt.Workspace().Lstat(ctx, newPath); dstErr == nil {
		return MoveResult{}, &rulesub.LifecycleRefusedError{
			Check:  "destination-occupied",
			Path:   newPath,
			Detail: fmt.Sprintf("destination %q already exists", newPath),
		}
	} else if !errors.Is(dstErr, worktree.ErrNoEntry) {
		return MoveResult{}, dstErr
	}

	declSet, err := t.readDeclarations(ctx, opts.Declarations)
	if err != nil {
		return MoveResult{}, err
	}
	var decl *rulesub.Declaration
	subName := ""
	if d, ok := declSet.ByPath(oldPath); ok {
		if err := checkDeclarationSafety(d); err != nil {
			return MoveResult{}, err
		}
		dCopy := d
		decl = &dCopy
		subName = d.Name
	}

	var (
		subPathCfg  bool
		ignoreCase  bool
		allMappings map[string]string
	)
	if t.cfg != nil {
		flags, fErr := t.cfg.ReadLayoutFlags(ctx)
		if fErr != nil {
			return MoveResult{}, fErr
		}
		subPathCfg = flags.SubmodulePathConfig
		ignoreCase = flags.IgnoreCase
		if subPathCfg {
			allMappings, err = t.cfg.ListGitDirs(ctx)
			if err != nil {
				return MoveResult{}, err
			}
		}
	}
	caseFold := t.caseFold || ignoreCase

	req := ResolveRequest{
		Name:                subName,
		HasDeclaration:      decl != nil,
		Path:                oldPath,
		ForWrite:            false,
		SubmodulePathConfig: subPathCfg,
		AllMappings:         allMappings,
		CaseFold:            caseFold,
	}
	if subPathCfg && t.cfg != nil && subName != "" {
		m, orig, hasMap, mErr := t.lookupConfiguredGitDir(ctx, subName, true, allMappings, false)
		if mErr != nil {
			return MoveResult{}, mErr
		}
		if hasMap {
			req.ConfiguredMapping = opt.Of(m)
			req.MappingOrigin = orig
		} else {
			popProbe, pErr := t.resolver.ResolveSubmodule(ctx, ResolveRequest{
				Path:     oldPath,
				ForWrite: false,
				CaseFold: caseFold,
			})
			if pErr != nil {
				return MoveResult{}, pErr
			}
			if popProbe == nil || !popProbe.Populated() {
				req.Name = ""
				req.HasDeclaration = false
				req.SubmodulePathConfig = false
			}
		}
	}
	handle, err := t.resolver.ResolveSubmodule(ctx, req)
	if err != nil {
		return MoveResult{}, err
	}
	if err := handle.CheckForeign(ctx); err != nil {
		return MoveResult{}, err
	}
	var relHandle RelocatableChild
	if handle.Populated() || handle.PathExists() {
		var ok bool
		relHandle, ok = handle.(RelocatableChild)
		if !ok || relHandle == nil {
			return MoveResult{}, &object.CapabilityUnavailableError{
				Capability: "submodule.RelocatableChild",
				Subject:    cmp.Or(subName, oldPath),
			}
		}
	}

	// Prevalidate `.gitmodules` edit in memory when declared BEFORE moving the directory!
	var editedGM []byte
	var shouldEditGM bool
	if decl != nil {
		rawGM, gmExists, rErr := readWorkspaceGitmodules(ctx, t.wt.Workspace())
		if rErr != nil {
			return MoveResult{}, rErr
		}
		if !gmExists {
			return MoveResult{}, &rulesub.LifecycleRefusedError{
				Submodule: subName,
				Check:     "gitmodules-absent",
				Path:      ".gitmodules",
				Detail:    "tracked .gitmodules is missing from workspace",
			}
		}
		editedGM, err = rulesub.SetDeclarationPath(ctx, rawGM, decl.Name, newPath)
		if err != nil {
			return MoveResult{}, err
		}
		shouldEditGM = true
	}

	wasPopulated := handle.Populated()
	wasInPlace := childInPlaceGitDir(handle)
	if wasPopulated {
		// Check child has no pending transition installation under child operation
		// exclusion.
		_, cWT, closeChild, oErr := handle.Open(ctx)
		if oErr != nil {
			return MoveResult{}, oErr
		}
		if cWT != nil {
			childCtx, releaseChildOp, holdErr := cWT.HoldOperation(ctx, waitBound)
			if holdErr != nil {
				callCloser(closeChild)
				return MoveResult{}, holdErr
			}
			opSum, sErr := cWT.OperationState(childCtx)
			releaseChildOp()
			if sErr == nil && opSum.BlocksCheckout {
				callCloser(closeChild)
				return MoveResult{}, &rulesub.LifecycleRefusedError{
					Submodule: subName,
					Check:     "child-pending-installation",
					Path:      oldPath,
					Detail:    "submodule has a pending worktree installation requiring recovery",
				}
			}
		}
		callCloser(closeChild)
	}

	res := MoveResult{
		Submodule: subName,
		Declared:  decl != nil,
		OldPath:   oldPath,
		NewPath:   newPath,
		StagedID:  srcEntry.ID,
		GitDir:    childGitDirPath(handle),
		InPlace:   wasInPlace,
	}

	// Step 1: Relocate child worktree directory when present.
	if handle.PathExists() {
		if err := t.checkWorkspaceSymlinkSafety(subName, oldPath); err != nil {
			return res, err
		}
		if err := t.checkWorkspaceSymlinkSafety(subName, newPath); err != nil {
			return res, err
		}
		if err := relHandle.MoveWorktree(ctx, newPath); err != nil {
			res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: oldPath, Step: "move-worktree", Status: StepFailed, Detail: err.Error()})
			return res, err
		}
		res.GitDir = childGitDirPath(handle)
		res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: newPath, Step: "move-worktree", Status: StepApplied})
	}

	// Step 2: Edit `.gitmodules` `path` when declared.
	var setEntries []index.Entry
	setEntries = append(setEntries, index.Entry{
		Path:  newPath,
		Mode:  object.ModeGitlink,
		ID:    srcEntry.ID,
		Stage: index.StageMerged,
	})
	if shouldEditGM {
		if err := writeWorkspaceGitmodules(ctx, t.wt.Workspace(), editedGM); err != nil {
			res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: newPath, Step: "edit-gitmodules", Status: StepFailed, Detail: err.Error()})
			return res, err
		}
		gmBlob, bErr := object.NewBlob(ctx, t.format(), object.NewBytesContent(editedGM))
		if bErr != nil {
			return res, bErr
		}
		if pErr := persister.Persist(ctx, gmBlob); pErr != nil {
			return res, pErr
		}
		gmMode := object.ModeRegular
		if curGM, ok := idx.EntryStage(".gitmodules", index.StageMerged); ok && curGM.Mode.Valid() {
			gmMode = curGM.Mode
		}
		setEntries = append(setEntries, index.Entry{
			Path:  ".gitmodules",
			Mode:  gmMode,
			ID:    gmBlob.ID(),
			Stage: index.StageMerged,
		})
		res.EditedGitmodules = true
		res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: newPath, Step: "edit-gitmodules", Status: StepApplied})
	}

	// Step 3: Repair absorbed `.git` + `core.worktree` (or explicit
	// location-dependent `core.worktree` on an in-place child) + affected
	// descendants.
	if wasPopulated {
		if err := t.checkWorkspaceSymlinkSafety(subName, newPath); err != nil {
			res.UnrepairedLinks = append(res.UnrepairedLinks, newPath)
			return res, err
		}
		if wasInPlace {
			if wc, ok := handle.(WorktreeConfigChild); ok && wc != nil {
				cwVal, hasCW, cwErr := wc.ReadCoreWorktree(ctx)
				if cwErr != nil {
					res.UnrepairedLinks = append(res.UnrepairedLinks, newPath)
					res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: newPath, Step: "repair-inplace-config", Status: StepFailed, Detail: cwErr.Error()})
					return res, cwErr
				}
				if hasCW && cwVal != ".." {
					if sErr := wc.SetCoreWorktree(ctx, "..", false, waitBound); sErr != nil {
						res.UnrepairedLinks = append(res.UnrepairedLinks, newPath)
						res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: newPath, Step: "repair-inplace-config", Status: StepFailed, Detail: sErr.Error()})
						return res, sErr
					}
					res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: newPath, Step: "repair-inplace-config", Status: StepApplied})
				}
			}
		} else if ac, ok := handle.(AbsorbableChild); ok && ac != nil {
			if _, _, lErr := ac.WriteAbsorbedLinks(ctx, newPath, waitBound); lErr != nil {
				res.UnrepairedLinks = append(res.UnrepairedLinks, newPath)
				res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: newPath, Step: "repair-links", Status: StepFailed, Detail: lErr.Error()})
				return res, lErr
			}
			res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: newPath, Step: "repair-links", Status: StepApplied})
		}

		repDesc, rDescErr := relHandle.RepairMovedDescendants(ctx, newPath, waitBound)
		res.RepairedDescendants = repDesc
		if rDescErr != nil {
			res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: newPath, Step: "repair-descendants", Status: StepFailed, Detail: rDescErr.Error()})
			return res, rDescErr
		}
		if len(repDesc) > 0 {
			res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: newPath, Step: "repair-descendants", Status: StepApplied})
		}
	}

	// Step 4: Atomically rename parent gitlink (and stage `.gitmodules` when
	// edited).
	if _, err := idx.Remove(oldPath); err != nil {
		res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: newPath, Step: "update-index", Status: StepFailed, Detail: err.Error()})
		return res, err
	}
	for _, e := range setEntries {
		if _, err := idx.SetWithOptions(e, index.SetOptions{KeepStat: false}); err != nil {
			res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: newPath, Step: "update-index", Status: StepFailed, Detail: err.Error()})
			return res, err
		}
	}
	if _, err := lease.Commit(ctx, idx); err != nil {
		res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: newPath, Step: "update-index", Status: StepFailed, Detail: err.Error()})
		return res, err
	}
	committed = true
	res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: newPath, Step: "update-index", Status: StepApplied})
	return res, nil
}
