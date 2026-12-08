package submodule

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	rulesub "github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/git-go/worktree"
)

// UpdateOptions configures [Update].
type UpdateOptions struct {
	Paths          []string
	Selector       diff.Selector
	Init           bool
	Force          bool
	Mode           rulesub.UpdateStrategy
	Remote         bool
	Nofetch        bool
	Recursive      bool
	Depth          int
	Jobs           int
	RefBackend     gitdir.RefBackend
	SingleBranch   bool
	Filter         revision.ObjectFilter
	FilterSpec     string
	ReferenceRepos []string
	Dissociate     bool
	Dial           transport.DialOptions
	Committer      object.Identity
	WorktreeScope  bool
	Declarations   DeclarationSource
}

// DefaultUpdateOptions returns standard [UpdateOptions].
func DefaultUpdateOptions() UpdateOptions {
	return UpdateOptions{
		Dial:         transport.DefaultDialOptions(),
		Declarations: SourceAuto,
	}
}

// UpdateRecord describes the update outcome for one submodule processed by
// [Update].
type UpdateRecord struct {
	Submodule   string
	Path        string
	DisplayPath string
	Relation    CommitRelation
	Active      bool
	JustCreated bool
	Fetched     bool
	Strategy    rulesub.UpdateKind
	TargetID    object.ID
	PreviousID  object.ID
	NewHeadID   object.ID
}

// UpdateResult reports all records and ordered steps of [Update].
type UpdateResult struct {
	Records []UpdateRecord
	Steps   []StepRecord
}

func resolveChildDefaultRemoteName(
	remotes map[string][]string,
	branchRemote map[string]string,
	childBranch reference.Name,
	hasBranch bool,
) (string, string, bool) {
	rName := ""
	if hasBranch && !childBranch.IsZero() {
		short, _ := strings.CutPrefix(childBranch.String(), "refs/heads/")
		if cfgRem, ok := branchRemote[short]; ok && cfgRem != "" {
			rName = cfgRem
		}
	}
	if rName == "" {
		if len(remotes) == 1 {
			for only := range remotes {
				rName = only
			}
		} else {
			rName = "origin"
		}
	}
	urls := remotes[rName]
	if len(urls) == 0 {
		return rName, "", false
	}
	return rName, urls[0], true
}

func fetchInChildSubmodule(
	ctx context.Context,
	t Target,
	handle ChildHandle,
	childRepo *repository.Repository,
	childWT *worktree.Worktree,
	targetID object.ID,
	requireTarget bool,
	opts UpdateOptions,
) (remoteName string, listing transport.ListResult, err error) {
	var (
		childBr    reference.Name
		hasChildBr bool
	)
	childHeadRef := effectiveChildHeadRef(childRepo, childWT)
	if hVal, lErr := childRepo.References().Lookup(ctx, childHeadRef); lErr == nil && hVal.IsSymbolic() {
		childBr = hVal.Target()
		hasChildBr = true
	}
	remMap, brMap, err := handle.ReadRemotes(ctx)
	if err != nil {
		return "", transport.ListResult{}, err
	}
	defRem, remURL, hasURL := resolveChildDefaultRemoteName(remMap, brMap, childBr, hasChildBr)
	if !hasURL || remURL == "" {
		return "", transport.ListResult{}, &rulesub.LifecycleRefusedError{
			Submodule: handle.SubmoduleName(),
			Check:     "child-default-remote",
			Path:      handle.SubmodulePath(),
			Value:     defRem,
			Detail:    fmt.Sprintf("submodule remote %q has no configured URL", defRem),
		}
	}
	remOrig := urlpolicy.Origin{
		Kind:   urlpolicy.OriginRemoteConfig,
		Key:    "remote." + defRem + ".url",
		Source: ".git/config",
	}
	if err := t.checkURLAllowed(ctx, remURL, remOrig); err != nil {
		return "", transport.ListResult{}, err
	}

	rawObjs := childRepo.RawObjects()
	if rawObjs == nil {
		rawObjs = childRepo.Objects()
	}
	var pub pack.IndexedPackPublisher
	if p, ok := object.UnwrapAs[pack.IndexedPackPublisher](rawObjs); ok {
		pub = p
	}
	var shStore shallow.Store
	if ss, ok := object.UnwrapAs[shallow.Store](rawObjs); ok {
		shStore = ss
	}
	var promStore promisor.Persister
	if ps, ok := object.UnwrapAs[promisor.Persister](rawObjs); ok {
		promStore = ps
	}

	dialOpts := opts.Dial
	if dialOpts.URLPolicy == nil {
		dialOpts.URLPolicy = t.urlPolicy
	}
	dialOpts.SchemePolicy = t.resolveEffectiveSchemePolicy(dialOpts)
	dialOpts.Origin = remOrig
	dialOpts.Format = childRepo.Format()

	effFilter, fltErr := resolveSubmoduleFilterSpec(opts.Filter, opts.FilterSpec, handle.SubmoduleName(), handle.SubmodulePath())
	if fltErr != nil {
		return "", transport.ListResult{}, fltErr
	}
	xfer := remote.DefaultFetchTransferOptions()
	if opts.Depth > 0 {
		xfer.Depth = transport.DepthSpec{Deepen: opts.Depth}
	}
	if effFilter != "" {
		xfer.FilterSpec = effFilter
	}

	specStr := "+refs/heads/*:refs/remotes/" + defRem + "/*"
	fetchSpec, sErr := refspec.Parse(specStr, refspec.ModeFetch, childRepo.Format())
	if sErr != nil {
		return "", transport.ListResult{}, sErr
	}
	remCfg := remote.Default()
	remCfg.Name = defRem
	remCfg.FetchURLs = []string{remURL}
	remCfg.FetchSpecs = []refspec.Spec{fetchSpec}
	remCfg.Origin = remOrig

	localPeer, closePeer, lpErr := openLocalPeerForHandle(ctx, remURL, cmp.Or(childWorktreePath(handle), childGitDirPath(handle)), dialOpts, handle)
	if lpErr != nil {
		return defRem, transport.ListResult{}, lpErr
	}
	defer closePeer()

	fOpts := remote.DefaultFetchOptions()
	fOpts.Format = childRepo.Format()
	fOpts.Remote = remCfg
	fOpts.RemoteURL = remURL
	fOpts.Peer = localPeer
	fOpts.Dial = dialOpts
	fOpts.Transfer = xfer
	fOpts.Objects = rawObjs
	fOpts.Persister = rawObjs
	fOpts.Publisher = pub
	fOpts.LocalReferences = childRepo.References()
	fOpts.Updater = childRepo.References()
	fOpts.HeadRef = childHeadRef
	fOpts.Shallow = shStore
	fOpts.Promisor = promStore
	fOpts.ReflogActionPrefix = "submodule update"
	if hasCommitterIdentity(opts.Committer) {
		fOpts.Committer = opts.Committer
	}

	fRes, fErr := remote.ExecuteFetch(ctx, fOpts)
	if fErr != nil {
		return defRem, transport.ListResult{}, fErr
	}
	listing = fRes.Plan.Listing

	if !requireTarget || targetID.IsAbsent() {
		return defRem, listing, nil
	}
	hasNow, hErr := childRepo.Objects().Has(ctx, targetID)
	if hErr != nil {
		return defRem, listing, hErr
	}
	if hasNow {
		return defRem, listing, nil
	}

	// Target commit was not reachable from advertised refs; fetch directly by
	// object ID where the remote allows.
	directOpts := fOpts
	directOpts.MappingPolicy = remote.MappingPolicyDirect
	directOpts.Remote.FetchSpecs = nil
	directOpts.DirectIntents = []remote.DirectFetchIntent{
		{
			SourceID: targetID,
			ForMerge: true,
		},
	}
	if _, dErr := remote.ExecuteFetch(ctx, directOpts); dErr != nil {
		return defRem, listing, dErr
	}
	hasAfterDirect, hErr2 := childRepo.Objects().Has(ctx, targetID)
	if hErr2 != nil {
		return defRem, listing, hErr2
	}
	if !hasAfterDirect {
		return defRem, listing, &object.MissingObjectError{ID: targetID}
	}
	return defRem, listing, nil
}

// Update updates active submodules to their target commits (cloning unpopulated
// active submodules, fetching unavailable commits unless `opts.Nofetch` is set,
// applying checkout/merge/rebase/none/authorized-command strategies, and
// recursing when `opts.Recursive` is set).
func Update(ctx context.Context, t Target, opts UpdateOptions) (UpdateResult, error) {
	if ctx == nil {
		panic("porcelain/submodule: nil context.Context in Update is misuse")
	}
	if !opts.Declarations.Valid() {
		return UpdateResult{}, &rulesub.LifecycleRefusedError{
			Check:  "declaration-source",
			Value:  opts.Declarations.String(),
			Detail: "invalid DeclarationSource",
		}
	}
	if err := validateSubmodulePathSelection(opts.Paths, opts.Selector); err != nil {
		return UpdateResult{}, err
	}
	if opts.Mode != (rulesub.UpdateStrategy{}) {
		if !opts.Mode.Valid() || (opts.Mode.Kind == rulesub.UpdateCommand && opts.Mode.Command == "") {
			return UpdateResult{}, &rulesub.LifecycleRefusedError{
				Check:  "update-strategy",
				Value:  opts.Mode.String(),
				Detail: "invalid UpdateOptions.Mode",
			}
		}
	}
	if opts.RefBackend != gitdir.RefBackendUnset && !opts.RefBackend.Valid() {
		return UpdateResult{}, &rulesub.LifecycleRefusedError{
			Check:  "ref-storage",
			Value:  opts.RefBackend.String(),
			Detail: "invalid RefBackend",
		}
	}
	if _, fltErr := resolveSubmoduleFilterSpec(opts.Filter, opts.FilterSpec, "", ""); fltErr != nil {
		return UpdateResult{}, fltErr
	}
	if opts.Jobs < 0 {
		return UpdateResult{}, &rulesub.LifecycleRefusedError{
			Check:  "jobs",
			Value:  strconv.Itoa(opts.Jobs),
			Detail: "Jobs must not be negative",
		}
	}
	if opts.Depth < 0 {
		return UpdateResult{}, &rulesub.LifecycleRefusedError{
			Check:  "depth",
			Value:  strconv.Itoa(opts.Depth),
			Detail: "Depth must not be negative",
		}
	}
	if err := t.checkValid("Update", true); err != nil {
		return UpdateResult{}, err
	}
	if t.resolver == nil {
		return UpdateResult{}, &object.CapabilityUnavailableError{
			Capability: "submodule.Resolver",
			Subject:    "submodule.Update",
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
						return UpdateResult{}, checkDeclarationSafety(d)
					}
				}
				if sErr := t.checkWorkspaceSymlinkSafety(subName, gl.Path); sErr != nil {
					return UpdateResult{}, sErr
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return UpdateResult{}, err
	}

	ctx, releaseOp, err := t.holdParentOperation(ctx)
	if err != nil {
		return UpdateResult{}, err
	}
	defer releaseOp()

	return updateInternal(ctx, t, opts, "")
}

func updateInternal(ctx context.Context, t Target, opts UpdateOptions, superPrefix string) (UpdateResult, error) {
	var res UpdateResult

	if opts.Init {
		needInit := true
		if superPrefix != "" && len(opts.Paths) == 0 && !hasPathSelector(opts.Selector) {
			if idxPre, iErr := t.readIndex(ctx); iErr == nil && len(collectIndexGitlinks(idxPre)) == 0 {
				needInit = false
			}
		}
		if needInit {
			initRes, iErr := Init(ctx, t, InitOptions{
				Paths:         opts.Paths,
				Selector:      opts.Selector,
				WorktreeScope: opts.WorktreeScope,
				Declarations:  opts.Declarations,
			})
			res.Steps = append(res.Steps, initRes.Steps...)
			if iErr != nil {
				return res, iErr
			}
		}
	}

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

	// Precheck declarations & symlink safety on all selected non-conflicted
	// gitlinks.
	for _, gl := range selected {
		if gl.Conflicted {
			continue
		}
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

	// Pre-clone unpopulated active submodules concurrently when Jobs > 1.
	preCreatedByPath := make(map[string]bool)
	if opts.Jobs > 1 && len(selected) > 1 && t.cloner != nil {
		type pendingSubClone struct {
			decl   rulesub.Declaration
			handle ChildHandle
			req    CloneRequest
		}
		var tasks []pendingSubClone
		for _, gl := range selected {
			if gl.Conflicted {
				continue
			}
			decl, _ := declSet.ByPath(gl.Path)
			choice, cErr := t.resolveChoice(ctx, decl, gl.Path)
			if cErr != nil {
				return res, cErr
			}
			if !choice.Active {
				continue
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
			if subPathCfg && t.cfg != nil {
				mVal, mOrig, hasMap, lErr := t.lookupConfiguredGitDir(ctx, decl.Name, true, allMappings, false)
				if lErr != nil {
					return res, lErr
				}
				if hasMap {
					req.ConfiguredMapping = opt.Of(mVal)
					req.MappingOrigin = mOrig
				} else {
					popProbe, pErr := t.resolver.ResolveSubmodule(ctx, ResolveRequest{
						Path:     gl.Path,
						ForWrite: false,
						CaseFold: caseFold,
					})
					if pErr != nil {
						return res, pErr
					}
					if popProbe == nil || !popProbe.Populated() {
						_, _, _, reqErr := t.lookupConfiguredGitDir(ctx, decl.Name, true, allMappings, true)
						if reqErr != nil {
							return res, reqErr
						}
					} else {
						continue
					}
				}
			}
			handle, rErr := t.resolver.ResolveSubmodule(ctx, req)
			if rErr != nil {
				return res, rErr
			}
			if err := handle.CheckForeign(ctx); err != nil {
				return res, err
			}
			if handle.Populated() || handle.RetainedGitDirExists() {
				continue
			}
			if err := handle.CheckCreationOverlap(ctx); err != nil {
				return res, err
			}
			var (
				cloneURL       string
				childRemoteURL string
				cloneOrigin    urlpolicy.Origin
			)
			if choice.HasConfiguredURL && choice.URL != "" {
				if rulesub.IsRelativeURL(choice.URL) {
					var uErr error
					cloneURL, cloneOrigin, uErr = t.resolveEffectiveSubmoduleURL(ctx, choice.URL, gl.Path, false)
					if uErr != nil {
						return res, uErr
					}
					childRemoteURL, _, uErr = t.resolveEffectiveSubmoduleURL(ctx, choice.URL, gl.Path, true)
					if uErr != nil {
						return res, uErr
					}
				} else {
					cloneURL = choice.URL
					childRemoteURL = choice.URL
					cloneOrigin = urlpolicy.Origin{
						Kind:   urlpolicy.OriginSubmodule,
						Key:    "submodule." + decl.Name + ".url",
						Source: ".git/config",
					}
				}
			} else {
				if !decl.HasURL || decl.URL == "" {
					return res, &rulesub.LifecycleRefusedError{
						Submodule: decl.Name,
						Check:     "missing-url",
						Path:      gl.Path,
						Detail:    fmt.Sprintf("cannot clone submodule %q without a URL", decl.Name),
					}
				}
				var uErr error
				cloneURL, cloneOrigin, uErr = t.resolveEffectiveSubmoduleURL(ctx, decl.URL, gl.Path, false)
				if uErr != nil {
					return res, uErr
				}
				childRemoteURL, _, uErr = t.resolveEffectiveSubmoduleURL(ctx, decl.URL, gl.Path, true)
				if uErr != nil {
					return res, uErr
				}
			}
			if err := t.checkURLAllowed(ctx, cloneURL, cloneOrigin); err != nil {
				return res, err
			}
			cloneBranch := choice.Branch
			if cloneBranch == "." {
				pBr, bErr := t.currentBranch(ctx)
				if bErr != nil {
					return res, bErr
				}
				if !pBr.IsZero() {
					cloneBranch, _ = strings.CutPrefix(pBr.String(), "refs/heads/")
				} else if opts.Remote {
					return res, &rulesub.LifecycleRefusedError{
						Submodule: decl.Name,
						Check:     "remote-branch-dot",
						Path:      gl.Path,
						Detail:    "submodule branch is '.' while superproject HEAD is detached",
					}
				} else {
					cloneBranch = ""
				}
			}
			tasks = append(tasks, pendingSubClone{
				decl:   decl,
				handle: handle,
				req: CloneRequest{
					Submodule:      decl.Name,
					Path:           gl.Path,
					Child:          handle,
					URL:            cloneURL,
					ChildRemoteURL: childRemoteURL,
					URLOrigin:      cloneOrigin,
					URLPolicy:      t.resolveEffectiveURLPolicy(opts.Dial),
					SchemePolicy:   t.resolveEffectiveSchemePolicy(opts.Dial),
					GitDir:         childGitDirPath(handle),
					WorktreeDir:    childWorktreePath(handle),
					Branch:         cloneBranch,
					ReferenceRepos: slices.Clone(opts.ReferenceRepos),
					Dissociate:     opts.Dissociate,
					Format:         t.format(),
					RefBackend:     opts.RefBackend,
					Depth:          opts.Depth,
					SingleBranch:   opts.SingleBranch,
					Filter:         opts.Filter,
					FilterSpec:     opts.FilterSpec,
					NoCheckout:     true,
					LockWaitBound:  opt.Of(t.effectiveWaitBound()),
				},
			})
		}
		if len(tasks) > 1 {
			type taskOutcome struct {
				step StepRecord
				err  error
			}
			outcomes := make([]taskOutcome, len(tasks))
			taskCh := make(chan int, len(tasks))
			for ti := range tasks {
				taskCh <- ti
			}
			close(taskCh)
			workers := min(opts.Jobs, len(tasks))
			var wg sync.WaitGroup
			wg.Add(workers)
			for range workers {
				go func() {
					defer wg.Done()
					for ti := range taskCh {
						tk := tasks[ti]
						if cErr := ctx.Err(); cErr != nil {
							outcomes[ti] = taskOutcome{err: cErr}
							continue
						}
						clonedRepo, closeCloned, clErr := t.cloner.CloneSubmodule(ctx, tk.req)
						if clErr == nil && clonedRepo != nil && clonedRepo.Format() != t.format() {
							callCloser(closeCloned)
							outcomes[ti] = taskOutcome{
								err: &object.FormatMismatchError{
									Expected: t.format(),
									Actual:   clonedRepo.Format(),
								},
							}
							continue
						}
						callCloser(closeCloned)
						if clErr != nil {
							outcomes[ti] = taskOutcome{
								step: StepRecord{Submodule: tk.decl.Name, Path: tk.req.Path, Step: "clone", Status: StepFailed, Detail: clErr.Error()},
								err:  clErr,
							}
							continue
						}
						if lErr := childWriteAbsorbedLinks(ctx, tk.handle, tk.req.Path, waitBound); lErr != nil {
							outcomes[ti] = taskOutcome{
								step: StepRecord{Submodule: tk.decl.Name, Path: tk.req.Path, Step: "write-links", Status: StepFailed, Detail: lErr.Error()},
								err:  lErr,
							}
							continue
						}
						outcomes[ti] = taskOutcome{
							step: StepRecord{Submodule: tk.decl.Name, Path: tk.req.Path, Step: "clone", Status: StepApplied},
						}
					}
				}()
			}
			wg.Wait()
			var firstPreCloneErr error
			for ti, out := range outcomes {
				if out.step.Step != "" {
					res.Steps = append(res.Steps, out.step)
				}
				if out.err != nil {
					if firstPreCloneErr == nil {
						firstPreCloneErr = out.err
					}
					continue
				}
				preCreatedByPath[tasks[ti].req.Path] = true
			}
			if firstPreCloneErr != nil {
				return res, firstPreCloneErr
			}
		}
	}

	for i, gl := range selected {
		if cErr := ctx.Err(); cErr != nil {
			for _, rem := range selected[i:] {
				res.Steps = append(res.Steps, StepRecord{
					Path:   rem.Path,
					Step:   "update",
					Status: StepUnattempted,
				})
			}
			return res, cErr
		}
		displayPath := gl.Path
		if superPrefix != "" {
			displayPath = superPrefix + gl.Path
		}
		if gl.Conflicted {
			res.Records = append(res.Records, UpdateRecord{
				Path:        gl.Path,
				DisplayPath: displayPath,
				Relation:    RelationConflicted,
			})
			continue
		}

		decl, _ := declSet.ByPath(gl.Path)
		choice, cErr := t.resolveChoice(ctx, decl, gl.Path)
		if cErr != nil {
			return res, cErr
		}
		if !choice.Active {
			res.Records = append(res.Records, UpdateRecord{
				Submodule:   decl.Name,
				Path:        gl.Path,
				DisplayPath: displayPath,
				Relation:    RelationUninitialized,
				Active:      false,
			})
			continue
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
		if subPathCfg && t.cfg != nil {
			mVal, mOrig, hasMap, lErr := t.lookupConfiguredGitDir(ctx, decl.Name, true, allMappings, false)
			if lErr != nil {
				return res, lErr
			}
			if hasMap {
				req.ConfiguredMapping = opt.Of(mVal)
				req.MappingOrigin = mOrig
			} else {
				// Populated-first rule: if already populated, read/open works from
				// `<subPath>/.git`; if unpopulated, plain update requires a configured mapping.
				popProbe, pErr := t.resolver.ResolveSubmodule(ctx, ResolveRequest{
					Path:     gl.Path,
					ForWrite: false,
					CaseFold: caseFold,
				})
				if pErr != nil {
					return res, pErr
				}
				if popProbe == nil || !popProbe.Populated() {
					_, _, _, reqErr := t.lookupConfiguredGitDir(ctx, decl.Name, true, allMappings, true)
					if reqErr != nil {
						return res, reqErr
					}
				} else {
					req.ForWrite = false
				}
			}
		}

		handle, rErr := t.resolver.ResolveSubmodule(ctx, req)
		if rErr != nil {
			return res, rErr
		}
		if err := handle.CheckForeign(ctx); err != nil {
			return res, err
		}

		justCreated := preCreatedByPath[gl.Path]
		if !handle.Populated() {
			justCreated = true
			if handle.RetainedGitDirExists() {
				if _, dpErr := handle.DepopulateWorktree(ctx, true); dpErr != nil {
					res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "reactivate-gitdir", Status: StepFailed, Detail: dpErr.Error()})
					return res, dpErr
				}
				if lErr := childWriteAbsorbedLinks(ctx, handle, gl.Path, waitBound); lErr != nil {
					res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "write-links", Status: StepFailed, Detail: lErr.Error()})
					return res, lErr
				}
				res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "reactivate-gitdir", Status: StepApplied})
			} else {
				if err := handle.CheckCreationOverlap(ctx); err != nil {
					return res, err
				}
				if t.cloner == nil {
					return res, &object.CapabilityUnavailableError{
						Capability: "submodule.Cloner",
						Subject:    decl.Name,
					}
				}
				var (
					cloneURL       string
					childRemoteURL string
					cloneOrigin    urlpolicy.Origin
				)
				if choice.HasConfiguredURL && choice.URL != "" {
					if rulesub.IsRelativeURL(choice.URL) {
						var uErr error
						cloneURL, cloneOrigin, uErr = t.resolveEffectiveSubmoduleURL(ctx, choice.URL, gl.Path, false)
						if uErr != nil {
							return res, uErr
						}
						childRemoteURL, _, uErr = t.resolveEffectiveSubmoduleURL(ctx, choice.URL, gl.Path, true)
						if uErr != nil {
							return res, uErr
						}
					} else {
						cloneURL = choice.URL
						childRemoteURL = choice.URL
						cloneOrigin = urlpolicy.Origin{
							Kind:   urlpolicy.OriginSubmodule,
							Key:    "submodule." + decl.Name + ".url",
							Source: ".git/config",
						}
					}
				} else {
					if !decl.HasURL || decl.URL == "" {
						return res, &rulesub.LifecycleRefusedError{
							Submodule: decl.Name,
							Check:     "missing-url",
							Path:      gl.Path,
							Detail:    fmt.Sprintf("cannot clone submodule %q without a URL", decl.Name),
						}
					}
					var uErr error
					cloneURL, cloneOrigin, uErr = t.resolveEffectiveSubmoduleURL(ctx, decl.URL, gl.Path, false)
					if uErr != nil {
						return res, uErr
					}
					childRemoteURL, _, uErr = t.resolveEffectiveSubmoduleURL(ctx, decl.URL, gl.Path, true)
					if uErr != nil {
						return res, uErr
					}
				}
				if err := t.checkURLAllowed(ctx, cloneURL, cloneOrigin); err != nil {
					return res, err
				}

				cloneBranch := choice.Branch
				if cloneBranch == "." {
					pBr, bErr := t.currentBranch(ctx)
					if bErr != nil {
						return res, bErr
					}
					if !pBr.IsZero() {
						cloneBranch, _ = strings.CutPrefix(pBr.String(), "refs/heads/")
					} else if opts.Remote {
						return res, &rulesub.LifecycleRefusedError{
							Submodule: decl.Name,
							Check:     "remote-branch-dot",
							Path:      gl.Path,
							Detail:    "submodule branch is '.' while superproject HEAD is detached",
						}
					} else {
						cloneBranch = ""
					}
				}

				clonedRepo, closeCloned, clErr := t.cloner.CloneSubmodule(ctx, CloneRequest{
					Submodule:      decl.Name,
					Path:           gl.Path,
					Child:          handle,
					URL:            cloneURL,
					ChildRemoteURL: childRemoteURL,
					URLOrigin:      cloneOrigin,
					URLPolicy:      t.resolveEffectiveURLPolicy(opts.Dial),
					SchemePolicy:   t.resolveEffectiveSchemePolicy(opts.Dial),
					GitDir:         childGitDirPath(handle),
					WorktreeDir:    childWorktreePath(handle),
					Branch:         cloneBranch,
					ReferenceRepos: slices.Clone(opts.ReferenceRepos),
					Dissociate:     opts.Dissociate,
					Format:         t.format(),
					RefBackend:     opts.RefBackend,
					Depth:          opts.Depth,
					SingleBranch:   opts.SingleBranch,
					Filter:         opts.Filter,
					FilterSpec:     opts.FilterSpec,
					NoCheckout:     true,
					LockWaitBound:  opt.Of(t.effectiveWaitBound()),
				})
				if clErr == nil && clonedRepo != nil && clonedRepo.Format() != t.format() {
					callCloser(closeCloned)
					return res, &object.FormatMismatchError{
						Expected: t.format(),
						Actual:   clonedRepo.Format(),
					}
				}
				callCloser(closeCloned)
				if clErr != nil {
					res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "clone", Status: StepFailed, Detail: clErr.Error()})
					return res, clErr
				}

				if lErr := childWriteAbsorbedLinks(ctx, handle, gl.Path, waitBound); lErr != nil {
					res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "write-links", Status: StepFailed, Detail: lErr.Error()})
					return res, lErr
				}
				res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "clone", Status: StepApplied})
			}

			reReq := req
			reReq.ForWrite = false
			handle, rErr = t.resolver.ResolveSubmodule(ctx, reReq)
			if rErr != nil {
				return res, rErr
			}
		}

		cRepo, cWT, closeChild, oErr := handle.Open(ctx)
		if oErr != nil {
			return res, oErr
		}
		if cWT == nil {
			callCloser(closeChild)
			return res, &object.CapabilityUnavailableError{
				Capability: "worktree.Worktree",
				Subject:    gl.Path,
			}
		}
		childCtx, releaseChildOp, holdErr := cWT.HoldOperation(ctx, waitBound)
		if holdErr != nil {
			callCloser(closeChild)
			return res, holdErr
		}

		closeCurrentChild := func() {
			releaseChildOp()
			callCloser(closeChild)
		}

		var prevHeadID object.ID
		if !justCreated {
			hRef := effectiveChildHeadRef(cRepo, cWT)
			if hRes, hErr := reference.Resolve(childCtx, cRepo.References(), hRef); hErr == nil && !hRes.Unborn {
				prevHeadID = hRes.ID
			}
		}

		targetID := gl.RecordedID
		fetched := false
		if opts.Remote {
			var listing transport.ListResult
			var defRem string
			if !opts.Nofetch {
				var fErr error
				defRem, listing, fErr = fetchInChildSubmodule(childCtx, t, handle, cRepo, cWT, object.ID{}, false, opts)
				if fErr != nil {
					closeCurrentChild()
					res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "fetch", Status: StepFailed, Detail: fErr.Error()})
					return res, fErr
				}
				fetched = true
				res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "fetch", Status: StepApplied})
			} else {
				var childBr reference.Name
				var hasChildBr bool
				if hVal, lErr := cRepo.References().Lookup(childCtx, effectiveChildHeadRef(cRepo, cWT)); lErr == nil && hVal.IsSymbolic() {
					childBr = hVal.Target()
					hasChildBr = true
				}
				remMap, brMap, rErr := handle.ReadRemotes(childCtx)
				if rErr != nil {
					closeCurrentChild()
					return res, rErr
				}
				defRem, _, _ = resolveChildDefaultRemoteName(remMap, brMap, childBr, hasChildBr)
			}

			branchName := choice.Branch
			if branchName == "." {
				pBr, bErr := t.currentBranch(childCtx)
				if bErr != nil {
					closeCurrentChild()
					return res, bErr
				}
				if pBr.IsZero() {
					closeCurrentChild()
					return res, &rulesub.LifecycleRefusedError{
						Submodule: decl.Name,
						Check:     "remote-branch-dot",
						Path:      gl.Path,
						Detail:    "submodule branch is '.' while superproject HEAD is detached",
					}
				}
				branchName, _ = strings.CutPrefix(pBr.String(), "refs/heads/")
			}
			directRemoteHead := false
			if branchName == "" && !opts.Nofetch {
				for _, adv := range listing.Refs {
					if adv.Name.String() == "HEAD" {
						if !adv.SymrefTarget.IsZero() {
							branchName, _ = strings.CutPrefix(adv.SymrefTarget.String(), "refs/heads/")
						} else if !adv.ID.IsAbsent() {
							targetID = adv.ID
							directRemoteHead = true
						}
						break
					}
				}
			}
			if !directRemoteHead {
				if branchName == "" {
					branchName = "HEAD"
				}
				remRefStr := "refs/remotes/" + defRem + "/" + branchName
				remRefName, nErr := reference.NewName(remRefStr)
				if nErr != nil {
					closeCurrentChild()
					return res, nErr
				}
				remRes, lErr := reference.Resolve(childCtx, cRepo.References(), remRefName)
				if lErr != nil || remRes.Unborn || remRes.ID.IsAbsent() {
					closeCurrentChild()
					return res, &rulesub.LifecycleRefusedError{
						Submodule: decl.Name,
						Check:     "remote-ref-missing",
						Path:      gl.Path,
						Value:     remRefStr,
						Detail:    fmt.Sprintf("unable to find %s revision in submodule %q", remRefStr, gl.Path),
					}
				}
				targetID = remRes.ID
			} else {
				hasDirect, hErr := cRepo.Objects().Has(childCtx, targetID)
				if hErr != nil {
					closeCurrentChild()
					return res, hErr
				}
				if !hasDirect {
					if _, _, fErr := fetchInChildSubmodule(childCtx, t, handle, cRepo, cWT, targetID, true, opts); fErr != nil {
						closeCurrentChild()
						res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "fetch", Status: StepFailed, Detail: fErr.Error()})
						return res, fErr
					}
				}
			}
		} else {
			hasTarget, hErr := cRepo.Objects().Has(childCtx, targetID)
			if hErr != nil {
				closeCurrentChild()
				return res, hErr
			}
			if !hasTarget {
				if opts.Nofetch {
					closeCurrentChild()
					return res, &object.MissingObjectError{ID: targetID}
				}
				if _, _, fErr := fetchInChildSubmodule(childCtx, t, handle, cRepo, cWT, targetID, true, opts); fErr != nil {
					closeCurrentChild()
					res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "fetch", Status: StepFailed, Detail: fErr.Error()})
					return res, fErr
				}
				fetched = true
				res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "fetch", Status: StepApplied})
			}
		}

		// Select effective strategy.
		var effStrat rulesub.UpdateStrategy
		switch {
		case opts.Mode != (rulesub.UpdateStrategy{}):
			effStrat = opts.Mode
		case choice.Update.Valid():
			if choice.Update.Kind == rulesub.UpdateCommand && !choice.HasConfiguredUpdate {
				closeCurrentChild()
				return res, &rulesub.UnsafeDeclarationError{
					Submodule: decl.Name,
					Path:      gl.Path,
					Cause:     rulesub.UnsafeCommandUpdate,
					Detail:    "custom update command is never honoured from a declaration",
				}
			}
			effStrat = choice.Update
		default:
			effStrat = rulesub.UpdateStrategy{Kind: rulesub.UpdateCheckout}
		}

		if justCreated && (effStrat.Kind == rulesub.UpdateMerge || effStrat.Kind == rulesub.UpdateRebase || effStrat.Kind == rulesub.UpdateNone) {
			effStrat = rulesub.UpdateStrategy{Kind: rulesub.UpdateCheckout}
		}

		if justCreated || prevHeadID != targetID || opts.Force {
			switch effStrat.Kind {
			case rulesub.UpdateNone:
				res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "none", Status: StepApplied})

			case rulesub.UpdateCheckout:
				swOpts := worktree.DefaultSwitchOptions()
				swOpts.Detach = true
				swOpts.TargetCommit = targetID
				swOpts.Committer = opt.FromCond(opts.Committer, hasCommitterIdentity(opts.Committer))
				if justCreated || opts.Force {
					swOpts.Checkout.Mode = worktree.CheckoutReset
					swOpts.Checkout.AllowOverwriteLocal = true
					swOpts.Checkout.AllowOverwriteAll = justCreated
				}
				if _, sErr := cWT.Switch(childCtx, swOpts); sErr != nil {
					closeCurrentChild()
					res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "checkout", Status: StepFailed, Detail: sErr.Error()})
					return res, sErr
				}
				res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "checkout", Status: StepApplied})

			case rulesub.UpdateMerge:
				mOpts := worktree.DefaultMergeOptions()
				mOpts.Heads = []object.ID{targetID}
				mOpts.PrimaryBranches = []reference.Name{
					reference.MustNewName("refs/heads/main"),
					reference.MustNewName("refs/heads/master"),
				}
				if hasCommitterIdentity(opts.Committer) {
					act := merge.ActorFromIdentity(opts.Committer)
					mOpts.Prepare.Author = act
					mOpts.Prepare.Committer = act
				}
				mRes, mErr := cWT.Merge(childCtx, mOpts)
				if mErr != nil {
					closeCurrentChild()
					res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "merge", Status: StepFailed, Detail: mErr.Error()})
					return res, mErr
				}
				if mRes.Stopped {
					closeCurrentChild()
					cErr := &rulesub.LifecycleRefusedError{
						Submodule: decl.Name,
						Check:     "merge-conflict",
						Path:      gl.Path,
						Value:     targetID.String(),
						Detail:    "unable to merge target commit cleanly in submodule",
					}
					res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "merge", Status: StepFailed, Detail: cErr.Error()})
					return res, cErr
				}
				res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "merge", Status: StepApplied})

			case rulesub.UpdateRebase:
				rbOpts := worktree.DefaultRebaseOptions()
				rbOpts.Upstream = targetID
				if hasCommitterIdentity(opts.Committer) {
					act := merge.ActorFromIdentity(opts.Committer)
					rbOpts.Sequence.Prepare.Committer = act
					rbOpts.Sequence.HistoryActor = act
				}
				rbRes, rbErr := cWT.Rebase(childCtx, rbOpts)
				if rbErr != nil {
					closeCurrentChild()
					res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "rebase", Status: StepFailed, Detail: rbErr.Error()})
					return res, rbErr
				}
				if rbRes.Stopped {
					closeCurrentChild()
					cErr := &rulesub.LifecycleRefusedError{
						Submodule: decl.Name,
						Check:     "rebase-conflict",
						Path:      gl.Path,
						Value:     targetID.String(),
						Detail:    "unable to rebase onto target commit cleanly in submodule",
					}
					res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "rebase", Status: StepFailed, Detail: cErr.Error()})
					return res, cErr
				}
				res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "rebase", Status: StepApplied})

			case rulesub.UpdateCommand:
				if justCreated {
					// A repository just created is always checked out before running the configured
					// command.
					swOpts := worktree.DefaultSwitchOptions()
					swOpts.Detach = true
					swOpts.TargetCommit = targetID
					swOpts.Committer = opt.FromCond(opts.Committer, hasCommitterIdentity(opts.Committer))
					swOpts.Checkout.Mode = worktree.CheckoutReset
					swOpts.Checkout.AllowOverwriteAll = true
					if _, sErr := cWT.Switch(childCtx, swOpts); sErr != nil {
						closeCurrentChild()
						res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "checkout", Status: StepFailed, Detail: sErr.Error()})
						return res, sErr
					}
				}
				if t.cmdRunner == nil {
					closeCurrentChild()
					return res, &object.CapabilityUnavailableError{
						Capability: "submodule.CommandRunner",
						Subject:    decl.Name,
					}
				}
				if cmdErr := t.cmdRunner.RunUpdateCommand(
					childCtx,
					decl.Name,
					gl.Path,
					cmp.Or(childWorktreePath(handle), cWT.Path()),
					effStrat.Command,
					targetID.String(),
				); cmdErr != nil {
					closeCurrentChild()
					res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "command", Status: StepFailed, Detail: cmdErr.Error()})
					return res, cmdErr
				}
				res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "command", Status: StepApplied})
			}
		}

		var newHeadID object.ID
		hRef := effectiveChildHeadRef(cRepo, cWT)
		if hRes, hErr := reference.Resolve(childCtx, cRepo.References(), hRef); hErr == nil && !hRes.Unborn {
			newHeadID = hRes.ID
		}
		rel := RelationCheckoutMismatch
		if !newHeadID.IsAbsent() && newHeadID == gl.RecordedID {
			rel = RelationRecordedMatch
		}

		res.Records = append(res.Records, UpdateRecord{
			Submodule:   decl.Name,
			Path:        gl.Path,
			DisplayPath: displayPath,
			Relation:    rel,
			Active:      true,
			JustCreated: justCreated,
			Fetched:     fetched,
			Strategy:    effStrat.Kind,
			TargetID:    targetID,
			PreviousID:  prevHeadID,
			NewHeadID:   newHeadID,
		})

		if opts.Recursive {
			childTarget, tErr := handle.ChildTarget(childCtx, cRepo, cWT, t)
			if tErr != nil {
				closeCurrentChild()
				return res, tErr
			}
			childOpts := opts
			childOpts.Paths = nil
			childOpts.Selector = nil
			subRes, subErr := updateInternal(childCtx, childTarget, childOpts, displayPath+"/")
			closeCurrentChild()
			res.Records = append(res.Records, subRes.Records...)
			res.Steps = append(res.Steps, subRes.Steps...)
			if subErr != nil {
				return res, subErr
			}
			continue
		}
		closeCurrentChild()
	}
	return res, nil
}

// SyncOptions configures [Sync].
type SyncOptions struct {
	Paths         []string
	Selector      diff.Selector
	Recursive     bool
	WorktreeScope bool
	Declarations  DeclarationSource
}

// DefaultSyncOptions returns standard [SyncOptions].
func DefaultSyncOptions() SyncOptions {
	return SyncOptions{
		Declarations: SourceAuto,
	}
}

// SyncRecord describes one submodule synchronized by [Sync].
type SyncRecord struct {
	Submodule      string
	Path           string
	DisplayPath    string
	Active         bool
	ParentURL      string
	ChildRemote    string
	ChildRemoteURL string
	UpdatedChild   bool
}

// SyncResult reports all records and ordered steps of [Sync].
type SyncResult struct {
	Records []SyncRecord
	Steps   []StepRecord
}

// Sync updates `submodule.<name>.url` in parent local configuration and (when
// populated) `remote.<default>.url` in the child repository for active
// submodules, leaving inactive submodules unchanged.
func Sync(ctx context.Context, t Target, opts SyncOptions) (SyncResult, error) {
	if ctx == nil {
		panic("porcelain/submodule: nil context.Context in Sync is misuse")
	}
	if !opts.Declarations.Valid() {
		return SyncResult{}, &rulesub.LifecycleRefusedError{
			Check:  "declaration-source",
			Value:  opts.Declarations.String(),
			Detail: "invalid DeclarationSource",
		}
	}
	if err := validateSubmodulePathSelection(opts.Paths, opts.Selector); err != nil {
		return SyncResult{}, err
	}
	if err := t.checkValid("Sync", true); err != nil {
		return SyncResult{}, err
	}
	if _, err := t.requireConfigStore("submodule.Sync"); err != nil {
		return SyncResult{}, err
	}

	// Safety-first declaration and workspace symlink check BEFORE cancellation.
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
						return SyncResult{}, checkDeclarationSafety(d)
					}
				}
				if sErr := t.checkWorkspaceSymlinkSafety(subName, gl.Path); sErr != nil {
					return SyncResult{}, sErr
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return SyncResult{}, err
	}

	ctx, releaseOp, err := t.holdParentOperation(ctx)
	if err != nil {
		return SyncResult{}, err
	}
	defer releaseOp()

	return syncInternal(ctx, t, opts, "")
}

func syncInternal(ctx context.Context, t Target, opts SyncOptions, superPrefix string) (SyncResult, error) {
	var res SyncResult
	idx, err := t.readIndex(ctx)
	if err != nil {
		return res, err
	}
	allGitlinks := collectIndexGitlinks(idx)
	selected, err := selectGitlinks(ctx, allGitlinks, opts.Paths, opts.Selector, t.attrs)
	if err != nil {
		return res, err
	}
	if len(selected) == 0 {
		return res, nil
	}
	cfgStore, err := t.requireConfigStore("submodule.Sync")
	if err != nil {
		return res, err
	}
	declSet, err := t.readDeclarations(ctx, opts.Declarations)
	if err != nil {
		return res, err
	}

	flags, err := cfgStore.ReadLayoutFlags(ctx)
	if err != nil {
		return res, err
	}
	subPathCfg := flags.SubmodulePathConfig
	caseFold := t.caseFold || flags.IgnoreCase
	var allMappings map[string]string
	if subPathCfg {
		allMappings, err = cfgStore.ListGitDirs(ctx)
		if err != nil {
			return res, err
		}
	}
	waitBound := t.effectiveWaitBound()

	// Precheck declarations & symlink safety on all selected gitlinks BEFORE any
	// write.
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
				res.Steps = append(res.Steps, StepRecord{Path: rem.Path, Step: "sync", Status: StepUnattempted})
			}
			return res, cErr
		}
		displayPath := gl.Path
		if superPrefix != "" {
			displayPath = superPrefix + gl.Path
		}
		decl, _ := declSet.ByPath(gl.Path)
		choice, cErr := t.resolveChoice(ctx, decl, gl.Path)
		if cErr != nil {
			return res, cErr
		}
		if !choice.Active {
			res.Records = append(res.Records, SyncRecord{
				Submodule:   decl.Name,
				Path:        gl.Path,
				DisplayPath: displayPath,
				Active:      false,
			})
			continue
		}
		if !decl.HasURL || decl.URL == "" {
			return res, &rulesub.LifecycleRefusedError{
				Submodule: decl.Name,
				Check:     "missing-url",
				Path:      gl.Path,
				Detail:    "submodule declaration lacks a URL",
			}
		}

		parentSuperURL, _, uErr := t.resolveEffectiveSubmoduleURL(ctx, decl.URL, gl.Path, false)
		if uErr != nil {
			return res, uErr
		}
		childRemoteURL, _, uErr := t.resolveEffectiveSubmoduleURL(ctx, decl.URL, gl.Path, true)
		if uErr != nil {
			return res, uErr
		}

		// Pre-resolve child handle BEFORE mutating parent config so symlink or
		// configured-gitdir validation errors never leave partial parent config writes!
		var handle ChildHandle
		if t.resolver != nil {
			req := ResolveRequest{
				Name:                decl.Name,
				HasDeclaration:      true,
				Path:                gl.Path,
				ForWrite:            false,
				SubmodulePathConfig: subPathCfg,
				AllMappings:         allMappings,
				CaseFold:            caseFold,
			}
			if subPathCfg {
				m, orig, hasMap, mErr := t.lookupConfiguredGitDir(ctx, decl.Name, true, allMappings, false)
				if mErr != nil {
					return res, mErr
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
						return res, pErr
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
				return res, rErr
			}
		}

		// Step 1: Set parent `submodule.<name>.url`.
		if sErr := cfgStore.SetSubmoduleValues(ctx, rulesub.ValuesPatch{
			Name:          decl.Name,
			WorktreeScope: opts.WorktreeScope,
			URL:           opt.Of(parentSuperURL),
			WaitBound:     waitBound,
		}); sErr != nil {
			res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "sync-parent-config", Status: StepFailed, Detail: sErr.Error()})
			return res, sErr
		}
		res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "sync-parent-config", Status: StepApplied})

		rec := SyncRecord{
			Submodule:   decl.Name,
			Path:        gl.Path,
			DisplayPath: displayPath,
			Active:      true,
			ParentURL:   parentSuperURL,
		}

		// Step 2: If populated, update child default remote URL.
		if handle != nil && handle.Populated() {
			cRepo, cWT, closeChild, oErr := handle.Open(ctx)
			if oErr != nil {
				return res, oErr
			}
			var childBr reference.Name
			var hasChildBr bool
			if hVal, lErr := cRepo.References().Lookup(ctx, effectiveChildHeadRef(cRepo, cWT)); lErr == nil && hVal.IsSymbolic() {
				childBr = hVal.Target()
				hasChildBr = true
			}
			remMap, brMap, rmErr := handle.ReadRemotes(ctx)
			if rmErr != nil {
				callCloser(closeChild)
				return res, rmErr
			}
			defRem, _, _ := resolveChildDefaultRemoteName(remMap, brMap, childBr, hasChildBr)
			if srErr := handle.SetRemoteURL(ctx, defRem, childRemoteURL, waitBound); srErr != nil {
				callCloser(closeChild)
				res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "sync-child-remote", Status: StepFailed, Detail: srErr.Error()})
				return res, srErr
			}
			rec.ChildRemote = defRem
			rec.ChildRemoteURL = childRemoteURL
			rec.UpdatedChild = true
			res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: gl.Path, Step: "sync-child-remote", Status: StepApplied})
			res.Records = append(res.Records, rec)

			if opts.Recursive && cWT != nil {
				childCtx, releaseChildOp, holdErr := cWT.HoldOperation(ctx, waitBound)
				if holdErr != nil {
					callCloser(closeChild)
					return res, holdErr
				}
				childTarget, tErr := handle.ChildTarget(childCtx, cRepo, cWT, t)
				if tErr != nil {
					releaseChildOp()
					callCloser(closeChild)
					return res, tErr
				}
				childOpts := opts
				childOpts.Paths = nil
				childOpts.Selector = nil
				subRes, subErr := syncInternal(childCtx, childTarget, childOpts, displayPath+"/")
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
			continue
		}
		res.Records = append(res.Records, rec)
	}
	return res, nil
}
