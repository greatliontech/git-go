package worktree

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/gitignore"
	"github.com/greatliontech/git-go/worktree"
)

// CandidateSelector filters the pre-validated [CleanCandidate] list before
// deletion.
type CandidateSelector interface {
	SelectCleanCandidates(ctx context.Context, candidates []CleanCandidate) ([]string, error)
}

// CandidateSelectorFunc adapts an ordinary function to [CandidateSelector].
type CandidateSelectorFunc func(ctx context.Context, candidates []CleanCandidate) ([]string, error)

// SelectCleanCandidates invokes f(ctx, candidates), panicking on a nil ctx.
func (f CandidateSelectorFunc) SelectCleanCandidates(ctx context.Context, candidates []CleanCandidate) ([]string, error) {
	if ctx == nil {
		panic("porcelain/worktree: nil context.Context in CandidateSelectorFunc.SelectCleanCandidates is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f == nil {
		return nil, nil
	}
	return f(ctx, candidates)
}

func hasCandidateSelector(s CandidateSelector) bool {
	if s == nil {
		return false
	}
	if fn, ok := s.(CandidateSelectorFunc); ok && fn == nil {
		return false
	}
	return true
}

// CleanCandidate describes one untracked file or directory eligible for removal
// by [Clean].
type CleanCandidate struct {
	Path         string
	IsDir        bool
	IsNestedRepo bool
	Ignored      bool
}

// CleanOptions configures [Clean].
type CleanOptions struct {
	RequireForce       bool
	Force              bool
	ForceSubmodules    bool
	DryRun             bool
	Directories        bool
	IncludeIgnored     bool
	OnlyIgnored        bool
	ExcludePatterns    []string
	Ignore             worktree.Ignore
	NestedRepoResolver worktree.NestedRepoResolver
	SelectCandidates   CandidateSelector
	CommandPrefix      string
	Pathspecs          []string
	Selector           diff.Selector
	GlobCompiler       pattern.GlobCompiler
	Attrs              attr.Reader
	Events             EventSink
}

// DefaultCleanOptions returns Git's default [CleanOptions]
// (`RequireForce: true` matching `clean.requireForce = true`).
func DefaultCleanOptions() CleanOptions {
	return CleanOptions{
		RequireForce: true,
	}
}

// CleanResult reports the candidates, removed paths, retained paths, and any
// failed removals of [Clean].
type CleanResult struct {
	DryRun        bool
	Unchanged     bool
	Candidates    []CleanCandidate
	RemovedPaths  []string
	RetainedPaths []string
	FailedPaths   []string
	Notices       []string
	Steps         []StepRecord
}

func isPathExplicitlySelectedByPathspecs(path string, rawSpecs []string, prefix string) bool {
	for _, raw := range rawSpecs {
		clean := strings.TrimSuffix(strings.TrimPrefix(raw, "./"), "/")
		if prefix != "" && !strings.HasPrefix(clean, ":") {
			clean = strings.TrimSuffix(prefix, "/") + "/" + clean
		}
		if clean == path || strings.HasPrefix(path, clean+"/") {
			return true
		}
	}
	return false
}

// Clean enumerates and removes unrecorded working-tree files and (when
// selected) directories under ignore, exclude, nested-repository, force, and
// callback rules.
func Clean(ctx context.Context, target Target, opts CleanOptions) (CleanResult, error) {
	if ctx == nil {
		panic("porcelain/worktree: nil context.Context in Clean is misuse")
	}
	if err := target.validateHeadRef("Clean"); err != nil {
		return CleanResult{}, err
	}
	if err := target.checkWorkspaceFormat(); err != nil {
		return CleanResult{}, err
	}
	var wt *worktree.Worktree
	var ws worktree.Workspace
	defaultIgnore := target.ignore
	if opts.DryRun && target.wt == nil && target.ws != nil {
		ws = target.ws
	} else {
		var err error
		wt, err = target.requireWorktree("Clean", true, true)
		if err != nil {
			return CleanResult{}, err
		}
		ws = wt.Workspace()
	}
	if opts.IncludeIgnored && opts.OnlyIgnored {
		return CleanResult{}, &InvalidOptionsError{
			Operation: "Clean",
			Option:    "OnlyIgnored",
			Reason:    "IncludeIgnored and OnlyIgnored are mutually exclusive",
		}
	}
	sel, _, err := compilePathspecs(ctx, "Clean", opts.CommandPrefix, opts.Pathspecs, opts.Selector, opts.GlobCompiler, opts.Attrs)
	if err != nil {
		return CleanResult{}, err
	}
	hasCallback := hasCandidateSelector(opts.SelectCandidates)
	if opts.RequireForce && !opts.Force && !opts.DryRun && !hasCallback {
		return CleanResult{}, &PreconditionFailedError{
			Operation: "Clean",
			Check:     "clean-require-force",
			Reason:    "clean.requireForce is true and neither Force, DryRun, nor SelectCandidates was supplied",
		}
	}
	if err := ctx.Err(); err != nil {
		return CleanResult{}, err
	}

	caseFold := ws.Properties().CaseInsensitive

	var explicitExcludes *gitignore.Matcher
	if len(opts.ExcludePatterns) > 0 {
		m, mErr := gitignore.NewMatcher(ctx, gitignore.Options{
			InlineSources: []gitignore.InlineSource{{
				Name:     "clean.exclude",
				Patterns: slices.Clone(opts.ExcludePatterns),
			}},
			CaseFold: caseFold,
		})
		if mErr != nil {
			return CleanResult{}, &InvalidOptionsError{
				Operation: "Clean",
				Option:    "ExcludePatterns",
				Reason:    mErr.Error(),
				Cause:     mErr,
			}
		}
		explicitExcludes = m
	}

	baseIgnore := opts.Ignore
	if baseIgnore == nil {
		baseIgnore = defaultIgnore
	}
	if fn, ok := baseIgnore.(worktree.IgnoreFunc); ok && fn == nil {
		baseIgnore = nil
	}

	nestedResolver := opts.NestedRepoResolver
	if fn, ok := nestedResolver.(worktree.NestedRepoResolverFunc); ok && fn == nil {
		nestedResolver = nil
	}

	checkIgnored := func(relPath string, isDir bool) (ignored bool, matchedExplicitExclude bool, err error) {
		if explicitExcludes != nil {
			res, cErr := explicitExcludes.Check(ctx, relPath, isDir)
			if cErr != nil {
				return false, false, cErr
			}
			if res.HasOrigin {
				return res.Ignored, res.Ignored, nil
			}
		}
		if opts.IncludeIgnored || baseIgnore == nil {
			return false, false, nil
		}
		ig, iErr := baseIgnore.IsIgnored(ctx, relPath, isDir)
		return ig, false, iErr
	}

	var curIdx *index.Index
	if wt != nil {
		curIdx, err = wt.Index(ctx)
		if err != nil {
			return CleanResult{}, err
		}
	} else if target.idx != nil {
		snap, iErr := target.idx.ReadIndex(ctx)
		if iErr != nil {
			return CleanResult{}, iErr
		}
		curIdx = snap.Index
	}
	trackedFiles := make(map[string]bool)
	trackedAncestors := make(map[string]bool)
	if curIdx != nil {
		for _, ent := range curIdx.Entries() {
			// Every index stage (`0..3`) counts as recorded.
			trackedFiles[ent.Path] = true
			p := ent.Path
			for {
				slash := strings.LastIndexByte(p, '/')
				if slash <= 0 {
					break
				}
				p = p[:slash]
				trackedAncestors[p] = true
			}
		}
	}

	isCandidateByIgnore := func(ignored, matchedExplicit bool) bool {
		if matchedExplicit && !opts.OnlyIgnored {
			// Explicit `-e` exclude patterns prevent removal in default and `-x` modes,
			// whereas in `-X` (`OnlyIgnored`) mode an `-e` match makes the path ignored and
			// therefore eligible.
			return false
		}
		if opts.OnlyIgnored {
			return ignored
		}
		if opts.IncludeIgnored {
			return true
		}
		return !ignored
	}

	var candidates []CleanCandidate
	var retainedPaths []string
	var notices []string

	// Recursive walk returning whether ALL contents inside `dirPath` were selected
	// for removal (so an untracked containing directory may also be removed when
	// emptied).
	var walkDir func(dirPath string, parentIgnored bool) (allRemoved bool, err error)
	walkDir = func(dirPath string, parentIgnored bool) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		entries, rErr := ws.ReadDir(ctx, dirPath)
		if rErr != nil {
			return false, rErr
		}
		allChildrenSelected := true
		for _, ent := range entries {
			if dirPath == "" && ent.Name == ".git" {
				allChildrenSelected = false
				continue
			}
			childPath := ent.Name
			if dirPath != "" {
				childPath = dirPath + "/" + ent.Name
			}

			if trackedFiles[childPath] {
				allChildrenSelected = false
				continue
			}

			if ent.Kind == worktree.KindDirectory {
				hasTrackedInside := trackedAncestors[childPath]
				dirIgnored := parentIgnored
				matchedExplicit := false
				if !hasTrackedInside {
					var iErr error
					dirIgnored, matchedExplicit, iErr = checkIgnored(childPath, true)
					if iErr != nil {
						return false, iErr
					}
					if parentIgnored && !matchedExplicit {
						dirIgnored = true
					}
				}

				if hasTrackedInside {
					subAll, wErr := walkDir(childPath, false)
					if wErr != nil {
						return false, wErr
					}
					if !subAll {
						allChildrenSelected = false
					}
					continue
				}

				// Untracked directory! Check if it is a nested git repository.
				isNestedRepo, nErr := isNestedRepoDir(ctx, ws, nestedResolver, childPath)
				if nErr != nil {
					return false, nErr
				}

				dirSelectedBySpec := opts.Directories || isPathExplicitlySelectedByPathspecs(childPath, opts.Pathspecs, opts.CommandPrefix)
				if sel != nil {
					m, mErr := sel.Select(ctx, diff.SelectInput{
						Path:  childPath,
						Kind:  diff.SubjectDirectory,
						Shape: diff.ShapeFilesOnly,
					})
					if mErr != nil {
						return false, mErr
					}
					if !m.Select && !m.Descendants.PermitsTraversal() {
						allChildrenSelected = false
						continue
					}
				}

				if !dirSelectedBySpec {
					allChildrenSelected = false
					retainedPaths = append(retainedPaths, childPath)
					continue
				}

				if isNestedRepo && !opts.ForceSubmodules {
					allChildrenSelected = false
					retainedPaths = append(retainedPaths, childPath)
					emitNotice(
						ctx,
						opts.Events,
						&notices,
						"Clean",
						"select",
						childPath,
						fmt.Sprintf("skipping nested git repository %q (set ForceSubmodules to remove)", childPath),
					)
					continue
				}

				// If OnlyIgnored is set and the directory itself is not ignored, we still
				// descend inside in case individual children are ignored!
				if opts.OnlyIgnored && !dirIgnored {
					subAll, wErr := walkDir(childPath, false)
					if wErr != nil {
						return false, wErr
					}
					if subAll {
						candidates = append(candidates, CleanCandidate{
							Path:         childPath,
							IsDir:        true,
							IsNestedRepo: isNestedRepo,
							Ignored:      false,
						})
					} else {
						allChildrenSelected = false
					}
					continue
				}

				if !isCandidateByIgnore(dirIgnored, matchedExplicit) {
					allChildrenSelected = false
					retainedPaths = append(retainedPaths, childPath)
					continue
				}

				// Descend into the selected untracked directory (skipping `.git` check
				// inside a nested repo when ForceSubmodules is true).
				subAll, wErr := walkUntrackedSubtree(ctx, ws, nestedResolver, childPath, dirIgnored, isNestedRepo && opts.ForceSubmodules, sel, checkIgnored, isCandidateByIgnore, &candidates, &retainedPaths)
				if wErr != nil {
					return false, wErr
				}
				if subAll {
					candidates = append(candidates, CleanCandidate{
						Path:         childPath,
						IsDir:        true,
						IsNestedRepo: isNestedRepo,
						Ignored:      dirIgnored,
					})
				} else {
					allChildrenSelected = false
					retainedPaths = append(retainedPaths, childPath)
				}
				continue
			}

			// File or symlink not in index.
			if sel != nil {
				m, mErr := sel.Select(ctx, diff.SelectInput{
					Path:  childPath,
					Kind:  diff.SubjectRegular,
					Shape: diff.ShapeFilesOnly,
				})
				if mErr != nil {
					return false, mErr
				}
				if !m.Select {
					allChildrenSelected = false
					continue
				}
			}
			fIgnored, fExplicit, iErr := checkIgnored(childPath, false)
			if iErr != nil {
				return false, iErr
			}
			if parentIgnored && !fExplicit {
				fIgnored = true
			}
			if !isCandidateByIgnore(fIgnored, fExplicit) {
				allChildrenSelected = false
				retainedPaths = append(retainedPaths, childPath)
				continue
			}
			candidates = append(candidates, CleanCandidate{
				Path:    childPath,
				IsDir:   false,
				Ignored: fIgnored,
			})
		}
		return allChildrenSelected, nil
	}

	if _, err := walkDir("", false); err != nil {
		return CleanResult{}, err
	}

	out := CleanResult{
		DryRun:        opts.DryRun,
		Candidates:    slices.Clone(candidates),
		RetainedPaths: retainedPaths,
		Notices:       notices,
	}

	// Optional candidate-selection callback.
	selectedForRemoval := candidates
	if hasCallback {
		chosen, cErr := opts.SelectCandidates.SelectCleanCandidates(ctx, slices.Clone(candidates))
		if cErr != nil {
			return out, cErr
		}
		candByPath := make(map[string]CleanCandidate, len(candidates))
		for _, c := range candidates {
			candByPath[c.Path] = c
		}
		chosenSet := make(map[string]bool, len(chosen))
		for _, p := range chosen {
			cand, ok := candByPath[p]
			if !ok {
				return out, &InvalidOptionsError{
					Operation: "Clean",
					Option:    "SelectCandidates",
					Value:     p,
					Reason:    fmt.Sprintf("callback returned non-candidate path %q", p),
				}
			}
			if cand.IsNestedRepo && !opts.ForceSubmodules {
				out.RetainedPaths = append(out.RetainedPaths, p)
				continue
			}
			chosenSet[p] = true
		}
		// Selecting a directory candidate also authorizes removing its selected
		// descendant candidates; omitting a child prevents removing its parent dir!
		filtered := make([]CleanCandidate, 0, len(chosen))
		for _, c := range candidates {
			if chosenSet[c.Path] {
				filtered = append(filtered, c)
				continue
			}
			// Check if an ancestor directory was explicitly chosen.
			pickedViaDir := false
			for p := range chosenSet {
				if candByPath[p].IsDir && strings.HasPrefix(c.Path, p+"/") {
					pickedViaDir = true
					break
				}
			}
			if pickedViaDir {
				filtered = append(filtered, c)
			} else {
				out.RetainedPaths = append(out.RetainedPaths, c.Path)
			}
		}
		selectedForRemoval = filtered
	}

	if len(selectedForRemoval) == 0 {
		out.Unchanged = true
		return out, nil
	}
	if opts.DryRun {
		return out, nil
	}

	// Phase 1: Remove selected non-directory entries first.
	var dirCandidates []CleanCandidate
	var firstRemoveErr error
	for _, c := range selectedForRemoval {
		if err := ctx.Err(); err != nil {
			return out, &PhaseFailureError{
				Operation:    "Clean",
				Phase:        "remove-files",
				AppliedPaths: slices.Clone(out.RemovedPaths),
				Steps:        slices.Clone(out.Steps),
				Notices:      slices.Clone(out.Notices),
				Cause:        err,
			}
		}
		if c.IsDir {
			dirCandidates = append(dirCandidates, c)
			continue
		}
		if rErr := ws.Remove(ctx, c.Path); rErr != nil {
			if errors.Is(rErr, worktree.ErrNoEntry) {
				continue
			}
			out.FailedPaths = append(out.FailedPaths, c.Path)
			if firstRemoveErr == nil {
				firstRemoveErr = rErr
			}
			continue
		}
		out.RemovedPaths = append(out.RemovedPaths, c.Path)
	}

	// Phase 2: Remove selected directories deepest-first so emptied parents unlink
	// cleanly without unlinking directories that still retain excluded children.
	slices.SortFunc(dirCandidates, func(a, b CleanCandidate) int {
		da := strings.Count(a.Path, "/")
		db := strings.Count(b.Path, "/")
		if da != db {
			return db - da
		}
		return strings.Compare(b.Path, a.Path)
	})
	for _, dc := range dirCandidates {
		if err := ctx.Err(); err != nil {
			return out, &PhaseFailureError{
				Operation:    "Clean",
				Phase:        "remove-directories",
				AppliedPaths: slices.Clone(out.RemovedPaths),
				Steps:        slices.Clone(out.Steps),
				Notices:      slices.Clone(out.Notices),
				Cause:        err,
			}
		}
		if rErr := ws.Remove(ctx, dc.Path); rErr != nil {
			if errors.Is(rErr, worktree.ErrNoEntry) {
				continue
			}
			if errors.Is(rErr, worktree.ErrEntryExists) {
				// Directory still holds a retained/unselected child.
				out.RetainedPaths = append(out.RetainedPaths, dc.Path)
				continue
			}
			out.FailedPaths = append(out.FailedPaths, dc.Path)
			if firstRemoveErr == nil {
				firstRemoveErr = rErr
			}
			continue
		}
		out.RemovedPaths = append(out.RemovedPaths, dc.Path)
	}

	if len(out.RemovedPaths) > 0 {
		recordCompletedStep(ctx, opts.Events, &out.Steps, "Clean", "remove-untracked", fmt.Sprintf("%d removed", len(out.RemovedPaths)))
	}
	if firstRemoveErr != nil {
		return out, &PhaseFailureError{
			Operation:    "Clean",
			Phase:        "remove-untracked",
			AppliedPaths: slices.Clone(out.RemovedPaths),
			Steps:        slices.Clone(out.Steps),
			Notices:      slices.Clone(out.Notices),
			Cause:        firstRemoveErr,
		}
	}
	return out, nil
}

func isNestedRepoDir(
	ctx context.Context,
	ws worktree.Workspace,
	resolver worktree.NestedRepoResolver,
	childPath string,
) (bool, error) {
	if resolver != nil {
		if fn, ok := resolver.(worktree.NestedRepoResolverFunc); !ok || fn != nil {
			_, isNested, err := resolver.ResolveNestedRepo(ctx, ws, childPath)
			return isNested, err
		}
	}
	ent, err := ws.Lstat(ctx, childPath+"/.git")
	if err != nil {
		if errors.Is(err, worktree.ErrNoEntry) {
			return false, nil
		}
		return false, err
	}
	return ent.Kind == worktree.KindRegular || ent.Kind == worktree.KindDirectory, nil
}

func walkUntrackedSubtree(
	ctx context.Context,
	ws worktree.Workspace,
	nestedResolver worktree.NestedRepoResolver,
	dirPath string,
	parentIgnored bool,
	forceInsideNestedRepo bool,
	sel diff.Selector,
	checkIgnored func(relPath string, isDir bool) (bool, bool, error),
	isCandidateByIgnore func(ignored, matchedExplicit bool) bool,
	candidates *[]CleanCandidate,
	retained *[]string,
) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	entries, err := ws.ReadDir(ctx, dirPath)
	if err != nil {
		return false, err
	}
	allSelected := true
	for _, ent := range entries {
		childPath := dirPath + "/" + ent.Name
		if ent.Kind == worktree.KindDirectory {
			isNested := false
			if !forceInsideNestedRepo && ent.Name != ".git" {
				var nErr error
				isNested, nErr = isNestedRepoDir(ctx, ws, nestedResolver, childPath)
				if nErr != nil {
					return false, nErr
				}
			}
			if isNested {
				allSelected = false
				*retained = append(*retained, childPath)
				continue
			}
			cIgnored := parentIgnored
			cExplicit := false
			if !forceInsideNestedRepo {
				var iErr error
				cIgnored, cExplicit, iErr = checkIgnored(childPath, true)
				if iErr != nil {
					return false, iErr
				}
				if parentIgnored && !cExplicit {
					cIgnored = true
				}
				if !isCandidateByIgnore(cIgnored, cExplicit) {
					allSelected = false
					*retained = append(*retained, childPath)
					continue
				}
			}
			subAll, wErr := walkUntrackedSubtree(ctx, ws, nestedResolver, childPath, cIgnored, forceInsideNestedRepo || ent.Name == ".git", sel, checkIgnored, isCandidateByIgnore, candidates, retained)
			if wErr != nil {
				return false, wErr
			}
			if subAll {
				*candidates = append(*candidates, CleanCandidate{
					Path:    childPath,
					IsDir:   true,
					Ignored: cIgnored,
				})
			} else {
				allSelected = false
				*retained = append(*retained, childPath)
			}
			continue
		}

		if !forceInsideNestedRepo {
			if sel != nil {
				m, mErr := sel.Select(ctx, diff.SelectInput{
					Path:  childPath,
					Kind:  diff.SubjectRegular,
					Shape: diff.ShapeFilesOnly,
				})
				if mErr != nil {
					return false, mErr
				}
				if !m.Select {
					allSelected = false
					continue
				}
			}
			fIgnored, fExplicit, iErr := checkIgnored(childPath, false)
			if iErr != nil {
				return false, iErr
			}
			if parentIgnored && !fExplicit {
				fIgnored = true
			}
			if !isCandidateByIgnore(fIgnored, fExplicit) {
				allSelected = false
				*retained = append(*retained, childPath)
				continue
			}
			*candidates = append(*candidates, CleanCandidate{
				Path:    childPath,
				IsDir:   false,
				Ignored: fIgnored,
			})
		} else {
			*candidates = append(*candidates, CleanCandidate{
				Path:    childPath,
				IsDir:   false,
				Ignored: parentIgnored,
			})
		}
	}
	return allSelected, nil
}
