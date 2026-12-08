package clone

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"sync"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/porcelain/submodule"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	rulesub "github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/git-go/worktree"
)

func isPlainLocalSourceSyntax(raw string) bool {
	if raw == "" || strings.Contains(raw, "://") || hasHelperPrefix(raw) {
		return false
	}
	// SCP-like `host:path` (without leading `/`, `./`, or `../`, and not a Windows drive `C:\`).
	colon := strings.IndexByte(raw, ':')
	if colon > 0 {
		slash := strings.IndexByte(raw, '/')
		if (slash < 0 || colon < slash) && !(colon == 1 && ((raw[0] >= 'a' && raw[0] <= 'z') || (raw[0] >= 'A' && raw[0] <= 'Z'))) {
			return false
		}
	}
	return true
}

func hasHelperPrefix(raw string) bool {
	idx := strings.Index(raw, "::")
	if idx <= 0 {
		return false
	}
	return !strings.ContainsAny(raw[:idx], "/\\@:")
}

func inspectLocalRepository(ctx context.Context, path string, opts Options) (layout gitdir.Layout, format object.Format, isShallow bool, ok bool, err error) {
	trimmed := strings.TrimRight(path, "/")
	if trimmed == "" {
		trimmed = path
	}
	var lay gitdir.Layout
	var found bool
	for _, cand := range []string{
		trimmed,
		trimmed + "/.git",
		trimmed + ".git",
		trimmed + ".git/.git",
	} {
		l, rErr := gitdir.Resolve(ctx, cand, gitdir.DefaultResolveOptions())
		if rErr == nil {
			lay = l
			found = true
			break
		}
	}
	if !found {
		return gitdir.Layout{}, object.FormatUnset, false, false, nil
	}
	openOpts := gitdir.DefaultOpenOptions()
	openOpts.Trust = opts.Trust
	openOpts.URLPolicy = opts.Dial.URLPolicy
	openOpts.TreeSupplier = opts.TreeSupplier
	repo, oErr := lay.Open(ctx, openOpts)
	if oErr != nil {
		return gitdir.Layout{}, object.FormatUnset, false, false, oErr
	}
	defer func() { _ = gitdir.Close(repo) }()
	fmtFound := repo.Format()
	if sh, hasSh := object.UnwrapAs[shallow.Source](repo.Objects()); hasSh {
		if bounds, bErr := sh.ShallowBoundary(ctx); bErr == nil && len(bounds) > 0 {
			isShallow = true
		}
	}
	return lay, fmtFound, isShallow, true, nil
}

func executeDirectoryClone(ctx context.Context, opts Options) (Result, error) {
	effBare := opts.Bare || opts.Mirror
	format := cmp.Or(opts.Format, object.SHA1)
	effFilter, fErr := resolveCloneEffectiveFilterSpec("Clone", opts.Transfer)
	if fErr != nil {
		return Result{}, fErr
	}

	res := Result{
		Profile: opts.Profile,
	}
	if opts.RecurseSubmodules && !effBare && !opts.NoCheckout && opts.Submodule.ParentConfigOpener == nil {
		return res, &object.CapabilityUnavailableError{
			Capability: "clone.SubmoduleHooks.ParentConfigOpener",
			Subject:    "clone.Clone",
		}
	}
	var eventsMu sync.Mutex

	addNotice := func(phase, msg string) {
		eventsMu.Lock()
		res.Notices = append(res.Notices, msg)
		emitCloneEvent(ctx, opts.Events, Event{Kind: EventNotice, Operation: "Clone", Phase: phase, Message: msg})
		eventsMu.Unlock()
	}

	// 1. Resolve `--reference` and `--reference-if-able` repositories BEFORE
	// creation.
	var alternateDirs []string
	for _, rr := range opts.ReferenceRepositories {
		if rr.Path == "" {
			return res, &InvalidOptionsError{Operation: "Clone", Option: "ReferenceRepositories.Path", Reason: "reference repository path must not be empty"}
		}
		if pErr := remote.CheckLocalRepoDialPolicy(ctx, rr.Path, opts.Dial, true); pErr != nil {
			if rr.Optional {
				note := fmt.Sprintf("reference repository %q denied by policy; skipping", rr.Path)
				res.SkippedReferences = append(res.SkippedReferences, rr.Path)
				addNotice("alternates", note)
				continue
			}
			return res, pErr
		}
		lay, refFmt, _, ok, iErr := inspectLocalRepository(ctx, rr.Path, opts)
		if iErr != nil || !ok || (opts.Format != object.FormatUnset && refFmt.Valid() && refFmt != opts.Format) {
			if rr.Optional {
				note := fmt.Sprintf("reference repository %q is unusable; skipping", rr.Path)
				res.SkippedReferences = append(res.SkippedReferences, rr.Path)
				addNotice("alternates", note)
				continue
			}
			return res, &PreconditionFailedError{
				Operation: "Clone",
				Check:     "reference-repository-usable",
				Subject:   rr.Path,
				Reason:    fmt.Sprintf("reference repository %q is not a usable local repository", rr.Path),
				Cause:     iErr,
			}
		}
		if opts.Format == object.FormatUnset && refFmt.Valid() {
			format = refFmt
		}
		if !slices.Contains(alternateDirs, lay.ObjectsDir) {
			alternateDirs = append(alternateDirs, lay.ObjectsDir)
		}
	}

	// 2. Load template directory and early config defaults.
	var (
		extraFiles       []gitdir.ExtraFile
		tmplCfgBytes     []byte
		initEntries      []config.Entry
		cfgRejectShallow bool
		hasCfgRejShallow bool
		earlySourceURL   = opts.Source
		earlySrcOrigin   urlpolicy.Origin
	)
	initEntries = slices.Clone(opts.InitialConfig)
	var usedTmplDir string
	switch {
	case opts.NoTemplate:
		usedTmplDir = ""
	case opts.TemplateDir != "":
		usedTmplDir = opts.TemplateDir
	case opts.Config != nil:
		var dtErr error
		usedTmplDir, dtErr = opts.Config.DefaultTemplateDir(ctx)
		if dtErr != nil {
			return res, dtErr
		}
	}
	if usedTmplDir != "" {
		ef, tc, lErr := gitdir.LoadTemplateDir(ctx, usedTmplDir)
		if lErr != nil {
			return res, lErr
		}
		res.TemplateDirUsed = usedTmplDir
		extraFiles = ef
		tmplCfgBytes = tc
	}
	if opts.Config == nil && ((opts.Sparse && !effBare) || len(opts.InitialConfig) > 0 || len(tmplCfgBytes) > 0) {
		return res, &object.CapabilityUnavailableError{
			Capability: "clone.ConfigStore",
			Subject:    "clone.Clone",
		}
	}
	if opts.Config != nil {
		// Pre-read merged base + template + `-c` initial config for
		// `clone.rejectShallow` and `url.<base>.insteadOf` before local adoption.
		preSnap, rErr := opts.Config.ReadCloneConfig(ctx, settings.ReadCloneConfigRequest{
			TemplateConfig: tmplCfgBytes,
			InitialEntries: initEntries,
			RawSourceURL:   opts.Source,
			Format:         format,
			Events:         adaptCloneTransportEventsSync(ctx, "Clone", "config", opts.Events, &eventsMu, &res.Notices),
		})
		if rErr != nil {
			return res, rErr
		}
		cfgRejectShallow = preSnap.RejectShallow
		hasCfgRejShallow = preSnap.HasRejectShallow
		if preSnap.EffectiveSourceURL != "" {
			earlySourceURL = preSnap.EffectiveSourceURL
			earlySrcOrigin = preSnap.SourceURLOrigin
		}
	}

	var effRejectShallow bool
	switch opts.ShallowSource {
	case ShallowSourceAllow:
		effRejectShallow = false
	case ShallowSourceReject:
		effRejectShallow = true
	default:
		if opts.Transfer.RejectShallowRemote {
			effRejectShallow = true
		} else if hasCfgRejShallow {
			effRejectShallow = cfgRejectShallow
		}
	}

	// 3. Determine effective local mode, shallow local fallback, adoption, and
	// shared alternates.
	var (
		localLay          gitdir.Layout
		isLocalRepo       bool
		localIsShallow    bool
		effectiveLocal    bool
		adoption          gitdir.AdoptionOptions
		localSourcePeer   transport.Peer
		closeLocalSrcPeer func()
	)
	if opts.LocalMode != LocalTransport && isPlainLocalSourceSyntax(earlySourceURL) {
		localDial := opts.Dial
		if earlySrcOrigin.Kind != "" {
			localDial.Origin = earlySrcOrigin
		}
		if pErr := remote.CheckLocalRepoDialPolicy(ctx, earlySourceURL, localDial, true); pErr != nil {
			return res, pErr
		}
		lay, srcFmt, isSh, ok, iErr := inspectLocalRepository(ctx, earlySourceURL, opts)
		if iErr != nil {
			return res, iErr
		}
		if ok {
			localLay = lay
			isLocalRepo = true
			localIsShallow = isSh
			if opts.Format == object.FormatUnset && srcFmt.Valid() {
				format = srcFmt
			}
		}
	}

	hasExplicitDepth := opts.Transfer.Depth.Deepen > 0 || opts.Transfer.Depth.DeepenSince.IsSet() || len(opts.Transfer.Depth.DeepenNot) > 0
	if isLocalRepo && localIsShallow && effRejectShallow && !hasExplicitDepth {
		return res, &PreconditionFailedError{
			Operation: "Clone",
			Check:     "reject-shallow",
			Subject:   opts.Source,
			Reason:    "source repository is shallow and reject-shallow is enabled",
		}
	}

	if isLocalRepo {
		if localIsShallow {
			// disable local adoption and shared alternates!
			effectiveLocal = false
			if opts.LocalMode == LocalExplicit || opts.LocalMode == LocalNoHardlinks || opts.LocalMode == LocalShared {
				addNotice("local-shallow", "--local is ignored because the source repository is shallow")
			}
		} else {
			effectiveLocal = true
			switch opts.LocalMode {
			case LocalShared:
				if !slices.Contains(alternateDirs, localLay.ObjectsDir) {
					alternateDirs = append(alternateDirs, localLay.ObjectsDir)
				}
			case LocalExplicit:
				adoption = gitdir.AdoptionOptions{
					SourceDir:    localLay.GitDir,
					HardLinkMode: gitdir.HardLinkRequire,
				}
			case LocalNoHardlinks:
				adoption = gitdir.AdoptionOptions{
					SourceDir:    localLay.GitDir,
					HardLinkMode: gitdir.HardLinkNever,
				}
			default: // LocalAuto
				adoption = gitdir.AdoptionOptions{
					SourceDir:    localLay.GitDir,
					HardLinkMode: gitdir.HardLinkFallback,
				}
			}
			// Report depth and filter choices as ignored while effective local mode remains
			// on!
			if hasExplicitDepth {
				addNotice("local-depth-ignored", "--depth/shallow options are ignored in local clone; pass LocalTransport (--no-local) to shallow-fetch")
			}
			if effFilter != "" {
				addNotice("local-filter-ignored", "--filter is ignored in local clone; pass LocalTransport (--no-local) to filter")
			}
		}
	} else if opts.LocalMode == LocalShared {
		// ignore shared mode outside effective local mode.
	}

	res.EffectiveLocal = effectiveLocal
	res.UsedObjectAdoption = adoption.SourceDir != ""
	res.Alternates = slices.Clone(alternateDirs)

	// Open an in-process local `transport.Peer` over local source when
	// `isLocalRepo` is true so both local reference listing and shallow local
	// transport fetch work hermetically without requiring an external subprocess!
	if isLocalRepo {
		openSrcOpts := gitdir.DefaultOpenOptions()
		openSrcOpts.Trust = opts.Trust
		openSrcOpts.URLPolicy = opts.Dial.URLPolicy
		openSrcOpts.TreeSupplier = opts.TreeSupplier
		srcRepo, sErr := localLay.Open(ctx, openSrcOpts)
		if sErr != nil {
			return res, sErr
		}
		closeLocalSrcPeer = func() { _ = gitdir.Close(srcRepo) }
		defer func() {
			if closeLocalSrcPeer != nil {
				closeLocalSrcPeer()
			}
		}()
		lpOpts := transport.DefaultLocalPeerOptions()
		lpOpts.Format = srcRepo.Format()
		lpOpts.Objects = srcRepo.Objects()
		lpOpts.References = srcRepo.References()
		lpOpts.AllReferences = srcRepo.References()
		if sh, ok := object.UnwrapAs[shallow.Store](srcRepo.Objects()); ok {
			lpOpts.Shallow = sh
		}
		lpOpts.SparsePatternParser = opts.SparsePatternParser
		p, pErr := transport.Local(lpOpts)
		if pErr != nil {
			return res, pErr
		}
		closeLocalSrcPeer = func() {
			_ = p.Close()
			_ = gitdir.Close(srcRepo)
		}
		localSourcePeer = p
	}

	// 4. Configure `gitdir.InitOptions` and staged `PopulateFunc`.
	initOpts := gitdir.DefaultInitOptions()
	initOpts.Bare = effBare
	initOpts.SeparateGitDir = opts.SeparateGitDir
	initOpts.Format = format
	if opts.RefBackend == gitdir.RefBackendUnset {
		initOpts.RefBackend = gitdir.RefBackendFiles
	} else {
		initOpts.RefBackend = opts.RefBackend
	}
	if !opts.InitialBranch.IsZero() {
		initOpts.InitialBranch = opts.InitialBranch
	}
	initOpts.Capabilities = opts.Capabilities
	initOpts.ExtraFiles = extraFiles
	initOpts.Alternates = alternateDirs
	initOpts.Adoption = adoption
	initOpts.Open.Trust = opts.Trust
	initOpts.Open.URLPolicy = opts.Dial.URLPolicy
	initOpts.Open.TreeSupplier = opts.TreeSupplier
	initOpts.Open.Workspace = opts.Workspace
	initOpts.Open.Ignore = opts.Ignore
	initOpts.Open.Filter = opts.Filter
	initOpts.Open.Repository.Object.Validator = opts.ObjectValidator
	initOpts.Open.References.Files.Validator = opts.Validator
	initOpts.Open.References.Reftable.Validator = opts.Validator

	var (
		resolvedSubJobs      = 1
		resolvedFilterSub    bool
		resolvedFilterString string
	)

	initOpts.Populate = func(pCtx context.Context, staged gitdir.StagedRepository) error {
		stagedCommonDir := staged.Layout.CommonDir
		stagedGitDir := staged.Layout.GitDir
		var stagedCfg settings.CloneConfigSession = opts.Config
		if opener, ok := opts.Config.(DirectoryConfigOpener); ok && opener != nil {
			stagedCfg = opener.OpenCloneSession(stagedCommonDir, stagedGitDir)
		}

		// Phase A: Apply template config + `-c` initial config BEFORE reading repo
		// config.
		var (
			cfgDefaultRem    = "origin"
			cfgDefaultBranch reference.Name
			cfgRejSh         bool
			hasCfgRejSh      bool
			cfgFilterSub     bool
			hasCfgFilterSub  bool
			cfgSubJobs       int
			hasCfgSubJobs    bool
			cfgStickyRec     bool
			cfgBundleEnabled bool
			effSourceURL     = earlySourceURL
			srcOrigin        = earlySrcOrigin
			promAccept       = transport.DefaultPromisorAcceptOptions()
			hasPromAccept    bool
		)
		if stagedCfg != nil {
			if err := stagedCfg.ApplyInitialCloneConfig(pCtx, settings.InitialCloneConfigRequest{
				TemplateConfig: tmplCfgBytes,
				InitialEntries: initEntries,
				WaitBound:      opts.LockWaitBound,
			}); err != nil {
				return err
			}
			res.Steps = append(res.Steps, StepRecord{Phase: "initial-config", Status: StepCompleted})

			snap, rcErr := stagedCfg.ReadCloneConfig(pCtx, settings.ReadCloneConfigRequest{
				RawSourceURL: opts.Source,
				Format:       staged.Repository.Format(),
				Events:       adaptCloneTransportEventsSync(pCtx, "Clone", "read-config", opts.Events, &eventsMu, &res.Notices),
			})
			if rcErr != nil {
				return rcErr
			}
			cfgDefaultRem = snap.DefaultRemoteName
			cfgDefaultBranch = snap.DefaultBranch
			cfgRejSh = snap.RejectShallow
			hasCfgRejSh = snap.HasRejectShallow
			cfgFilterSub = snap.FilterSubmodules
			hasCfgFilterSub = snap.HasFilterSubmodules
			cfgSubJobs = snap.SubmoduleJobs
			hasCfgSubJobs = snap.HasSubmoduleJobs
			cfgStickyRec = snap.StickyRecursiveClone
			cfgBundleEnabled = snap.BundleURIEnabled
			if snap.EffectiveSourceURL != "" {
				effSourceURL = snap.EffectiveSourceURL
				srcOrigin = snap.SourceURLOrigin
			}
			promAccept = snap.PromisorAccept
			hasPromAccept = true
		}

		// Validate post-config submodule options.
		hasExplicitSubJobs := opts.SubmoduleJobs > 0 || opts.SubmoduleJobsHostCPUs
		if hasCfgSubJobs && cfgSubJobs < 0 && !hasExplicitSubJobs {
			return &InvalidOptionsError{
				Operation: "Clone",
				Option:    "submodule.fetchJobs",
				Value:     fmt.Sprintf("%d", cfgSubJobs),
				Reason:    "submodule.fetchJobs must be non-negative",
			}
		}
		switch {
		case opts.SubmoduleJobsHostCPUs:
			resolvedSubJobs = max(1, opts.HostCPUs)
		case opts.SubmoduleJobs > 0:
			resolvedSubJobs = opts.SubmoduleJobs
		case hasCfgSubJobs:
			resolvedSubJobs = cfgSubJobs
			if resolvedSubJobs == 0 {
				resolvedSubJobs = max(1, opts.HostCPUs)
			}
		default:
			resolvedSubJobs = 1
		}
		switch opts.SubmoduleFilter {
		case SubmoduleFilterDisabled:
			resolvedFilterSub = false
		case SubmoduleFilterInherit:
			resolvedFilterSub = true
		default:
			if hasCfgFilterSub {
				resolvedFilterSub = cfgFilterSub
			}
		}
		resolvedFilterString = effFilter

		effRemName := cmp.Or(opts.RemoteName, cfgDefaultRem, "origin")
		effInitBranch := opts.InitialBranch
		if effInitBranch.IsZero() {
			if !cfgDefaultBranch.IsZero() {
				effInitBranch = cfgDefaultBranch
			} else {
				effInitBranch = reference.MustNewName("refs/heads/master")
			}
		}

		effRejShallow := effRejectShallow
		if opts.ShallowSource == ShallowSourceDefault && !opts.Transfer.RejectShallowRemote && hasCfgRejSh {
			effRejShallow = cfgRejSh
		}

		var stagedWT *worktree.Worktree
		if !effBare {
			var wtErr error
			stagedWT, wtErr = staged.Repository.Worktree(pCtx)
			if wtErr != nil {
				return wtErr
			}
		}

		var popTarget PopulateTarget
		var ptErr error
		if stagedWT != nil {
			popTarget, ptErr = ForWorktree(staged.Repository, stagedWT)
		} else {
			popTarget, ptErr = ForRepository(staged.Repository)
		}
		if ptErr != nil {
			return ptErr
		}

		var effPopPeer transport.Peer
		effPopAdopted := effectiveLocal
		if effSourceURL != earlySourceURL {
			effPopAdopted = false
			res.EffectiveLocal = false
		} else {
			effPopPeer = localSourcePeer
		}
		var popSrc Source
		if effPopPeer != nil {
			popSrc = FromPeer(effPopPeer)
		} else {
			popSrc = FromURL(cmp.Or(effSourceURL, earlySourceURL, opts.Source))
		}

		popOpts := DefaultPopulateOptions()
		popOpts.DisplaySourceURL = opts.Source
		popOpts.Dial = opts.Dial
		if popOpts.Dial.Origin.Kind == "" && srcOrigin.Kind != "" {
			popOpts.Dial.Origin = srcOrigin
		}
		popOpts.Transfer = opts.Transfer
		popOpts.Transfer.RejectShallowRemote = effRejShallow
		if popOpts.Transfer.BundleURI == "" && cfgBundleEnabled {
			popOpts.Transfer.EnableBundleURI = true
		}
		if !popOpts.Transfer.PromisorAcceptance.IsSet() && hasPromAccept {
			popOpts.Transfer.PromisorAcceptance = opt.Of(promAccept)
		}
		if effPopAdopted {
			popOpts.Transfer.Depth = transport.DepthSpec{}
			if !resolvedFilterSub {
				popOpts.Transfer.Filter = revision.ObjectFilter{}
				popOpts.Transfer.FilterSpec = ""
			}
		}
		popOpts.RemoteName = effRemName
		popOpts.InitialBranch = effInitBranch
		popOpts.Branch = opts.Branch
		popOpts.BranchRef = opts.BranchRef
		popOpts.Revision = opts.Revision
		popOpts.RevisionID = opts.RevisionID
		popOpts.Bare = opts.Bare
		popOpts.Mirror = opts.Mirror
		// Under ProfileExactGit, defer initial checkout until AFTER gitdir.Init
		// publishes the repository!
		popOpts.NoCheckout = opts.NoCheckout || (opts.Profile == ProfileExactGit)
		popOpts.BranchScope = opts.BranchScope
		popOpts.TagMode = opts.TagMode
		popOpts.Sparse = opts.Sparse
		popOpts.ObjectsAlreadyAdopted = effPopAdopted
		popOpts.RecurseSubmodules = opts.RecurseSubmodules
		popOpts.RecursePathspecs = slices.Clone(opts.RecursePathspecs)
		popOpts.StickyRecursiveClone = cfgStickyRec
		if opts.RecurseSubmodules {
			if !effBare && !opts.NoCheckout && opts.Profile != ProfileExactGit {
				subCfg, subRes, subCloner := buildCloneSubmoduleCapabilities(staged.Repository, stagedWT, staged.Layout, opts)
				popOpts.SubmoduleConfig = subCfg
				popOpts.SubmoduleResolver = subRes
				popOpts.SubmoduleCloner = subCloner
			}
			popOpts.SubmoduleJobs = resolvedSubJobs
			popOpts.RemoteSubmodules = opts.RemoteSubmodules
			popOpts.ShallowSubmodules = opts.ShallowSubmodules
			popOpts.FilterSubmodules = resolvedFilterSub
		}
		popOpts.Validator = opts.Validator
		popOpts.GlobCompiler = opts.GlobCompiler
		popOpts.SparsePatternParser = opts.SparsePatternParser
		popOpts.Committer = opts.Committer
		popOpts.HistoryMessage = opts.HistoryMessage
		popOpts.CheckoutLockWaitBound = opts.LockWaitBound
		popOpts.Events = opts.Events

		// BeforeCheckout runs Dissociate and persists final `.gitconfig` + cone
		// sparse-checkout.
		popOpts.BeforeCheckout = func(bcCtx context.Context, proposed ProposedConfig) error {
			if opts.Dissociate {
				type objectDissociator interface {
					Dissociate(ctx context.Context, opts gitdir.DissociateOptions) (gitdir.DissociateResult, error)
				}
				if gdObjs, ok := object.UnwrapAs[objectDissociator](staged.Repository.Objects()); ok && gdObjs != nil {
					dRes, dErr := gdObjs.Dissociate(bcCtx, gitdir.DissociateOptions{
						RootSources:    []gc.RootSource{staged.Repository.RootSource()},
						MaintWaitBound: opts.LockWaitBound,
						LockWaitBound:  opts.LockWaitBound,
					})
					if dErr != nil {
						return dErr
					}
					res.DissociatedObjects = len(dRes.ImportedObjects)
					res.Steps = append(res.Steps, StepRecord{Phase: "dissociate", Status: StepCompleted})
				}
			}
			if stagedCfg != nil {
				parsedSpecs := make([]refspec.Spec, 0, len(proposed.FetchSpecs))
				for _, raw := range proposed.FetchSpecs {
					sp, pErr := refspec.Parse(raw, refspec.ModeFetch, staged.Repository.Format())
					if pErr != nil {
						return pErr
					}
					parsedSpecs = append(parsedSpecs, sp)
				}
				var cfgTagMode settings.TagFollowMode
				hasCfgTagMode := proposed.TagMode == settings.TagsNone || proposed.TagMode == settings.TagsAll
				if hasCfgTagMode {
					cfgTagMode = proposed.TagMode
				}
				var branchRef, mergeRef reference.Name
				if proposed.BranchShortName != "" {
					branchRef, _ = reference.NewName("refs/heads/" + strings.TrimPrefix(proposed.BranchShortName, "refs/heads/"))
				}
				if proposed.BranchMerge != "" {
					mergeRef, _ = reference.NewName(proposed.BranchMerge)
				}
				edited, cErr := stagedCfg.ApplyFinalCloneConfig(bcCtx, settings.FinalCloneConfigRequest{
					EnableSparseCone:    opts.Sparse && !effBare,
					RemoteName:          proposed.RemoteName,
					RemoteURL:           proposed.RemoteURL,
					FetchSpecs:          parsedSpecs,
					Mirror:              proposed.Mirror,
					TagMode:             opt.FromCond(cfgTagMode, hasCfgTagMode),
					Promisor:            proposed.Promisor,
					PartialFilter:       proposed.PartialCloneFilter,
					PromisorEdits:       slices.Clone(proposed.PromisorEdits),
					BundleURI:           proposed.BundleURI,
					BundleCreationToken: opt.FromCond(proposed.BundleCreationToken, proposed.HasBundleCreationToken),
					Branch:              branchRef,
					BranchRemote:        proposed.BranchRemote,
					BranchMerge:         mergeRef,
					SubmoduleActive:     slices.Clone(proposed.SubmoduleActive),
					SubmoduleRecurse:    proposed.SubmoduleRecurse,
					WaitBound:           opts.LockWaitBound,
				})
				if cErr != nil {
					return cErr
				}
				res.EditedConfigKeys = append(res.EditedConfigKeys, edited...)
				res.Steps = append(res.Steps, StepRecord{Phase: "config", Status: StepCompleted})
			}
			if opts.Sparse && !effBare {
				if spErr := gitdir.PublishSparseCheckoutPatterns(
					bcCtx,
					cmp.Or(stagedGitDir, stagedCommonDir),
					[]byte("/*\n!/*/\n"),
					gitdir.ConfigWriteOptions{WaitBound: opts.LockWaitBound},
				); spErr != nil {
					return spErr
				}
			}
			return nil
		}

		pRes, pErr := Populate(pCtx, popSrc, popTarget, popOpts)
		res.Populate = pRes
		res.SubmoduleInit = pRes.SubmoduleInit
		res.SubmoduleUpdate = pRes.SubmoduleUpdate
		res.Notices = append(res.Notices, pRes.Notices...)
		if pErr != nil {
			return pErr
		}
		res.Steps = append(res.Steps, StepRecord{Phase: "populate", Status: StepCompleted})
		if pRes.Checkout != nil {
			res.Steps = append(res.Steps, StepRecord{Phase: "checkout", Status: StepCompleted})
		}
		if pRes.SubmoduleUpdate != nil {
			res.Steps = append(res.Steps, StepRecord{Phase: "submodules", Status: StepCompleted})
			if rtErr := retargetStagedSubmoduleLinks(pCtx, staged, res.SubmoduleUpdate, opts); rtErr != nil {
				return rtErr
			}
		}

		return nil
	}

	_, _, preDestErr := fsio.LstatWithIdentity(opts.Destination)
	destCreatedByClone := errors.Is(preDestErr, fs.ErrNotExist)
	var (
		preSepErr         error
		sepCreatedByClone bool
	)
	if opts.SeparateGitDir != "" {
		_, _, preSepErr = fsio.LstatWithIdentity(opts.SeparateGitDir)
		sepCreatedByClone = errors.Is(preSepErr, fs.ErrNotExist)
	}

	repo, initErr := gitdir.Init(ctx, opts.Destination, initOpts)
	if initErr != nil {
		return res, initErr
	}
	res.Repository = repo
	if !effBare {
		wt, wErr := repo.Worktree(ctx)
		if wErr != nil {
			if opts.Profile == ProfileExactGit {
				phase := "checkout"
				if opts.NoCheckout {
					phase = "worktree"
				}
				res.Steps = append(res.Steps, StepRecord{Phase: phase, Status: StepFailed, Detail: wErr.Error()})
				return res, &CompatibleCheckoutError{
					Repository: repo,
					Phase:      phase,
					Result:     res,
					Cause:      wErr,
				}
			}
			lay, hasLay := gitdir.LayoutOf(repo)
			_ = gitdir.Close(repo)
			cleanCtx := context.WithoutCancel(ctx)
			if opts.SeparateGitDir != "" {
				if sepCreatedByClone {
					_ = fsio.RemoveTreeNoFollow(cleanCtx, opts.SeparateGitDir, nil)
				} else if preSepErr == nil {
					_ = fsio.RemoveDirChildrenNoFollow(cleanCtx, opts.SeparateGitDir, nil)
				}
			} else if hasLay && lay.GitDir != "" && !destCreatedByClone && preDestErr != nil {
				_ = fsio.RemoveTreeNoFollow(cleanCtx, lay.GitDir, nil)
			}
			if hasLay && lay.GitFile != "" && !destCreatedByClone && preDestErr != nil {
				_ = fsio.RemoveTreeNoFollow(cleanCtx, lay.GitFile, nil)
			}
			if destCreatedByClone {
				_ = fsio.RemoveTreeNoFollow(cleanCtx, opts.Destination, nil)
			} else if preDestErr == nil {
				_ = fsio.RemoveDirChildrenNoFollow(cleanCtx, opts.Destination, nil)
			}
			return Result{}, wErr
		}
		res.Worktree = wt
	}

	// Under ProfileExactGit, repository publication is now complete; run checkout
	// and recursive submodules as separate phases, retaining the openable
	// repository if either fails!
	if opts.Profile == ProfileExactGit && !effBare && !opts.NoCheckout && !res.Populate.HeadUnborn && !res.Populate.RemoteHeadUnavailable && res.Worktree != nil {
		chkRes, chkErr := performInitialCloneCheckout(ctx, repo.Objects(), repo.References(), res.Worktree, res.Worktree.HeadRef(), opts.Sparse, opts.LockWaitBound)
		if chkErr != nil {
			res.Steps = append(res.Steps, StepRecord{Phase: "checkout", Status: StepFailed, Detail: chkErr.Error()})
			return res, &CompatibleCheckoutError{
				Repository: repo,
				Phase:      "checkout",
				Result:     res,
				Cause:      chkErr,
			}
		}
		res.Populate.Checkout = &chkRes
		res.Steps = append(res.Steps, StepRecord{Phase: "checkout", Status: StepCompleted})

		if opts.RecurseSubmodules {
			lay, _ := gitdir.LayoutOf(repo)
			subCfg, subRes, subCloner := buildCloneSubmoduleCapabilities(repo, res.Worktree, lay, opts)
			exactPopOpts := DefaultPopulateOptions()
			exactPopOpts.Dial = opts.Dial
			exactPopOpts.Transfer = opts.Transfer
			if resolvedFilterString != "" && exactPopOpts.Transfer.Filter.IsZero() {
				exactPopOpts.Transfer.FilterSpec = resolvedFilterString
			}
			exactPopOpts.RecurseSubmodules = true
			exactPopOpts.RecursePathspecs = slices.Clone(opts.RecursePathspecs)
			exactPopOpts.SubmoduleConfig = subCfg
			exactPopOpts.SubmoduleResolver = subRes
			exactPopOpts.SubmoduleCloner = subCloner
			exactPopOpts.SubmoduleJobs = resolvedSubJobs
			exactPopOpts.RemoteSubmodules = opts.RemoteSubmodules
			exactPopOpts.ShallowSubmodules = opts.ShallowSubmodules
			exactPopOpts.FilterSubmodules = resolvedFilterSub
			exactPopOpts.BranchScope = opts.BranchScope
			exactPopOpts.Committer = opts.Committer
			exactPopOpts.CheckoutLockWaitBound = opts.LockWaitBound
			initRes, updRes, subErr := runPopulateSubmodules(ctx, res.Worktree, exactPopOpts)
			res.SubmoduleInit = initRes
			res.SubmoduleUpdate = updRes
			res.Populate.SubmoduleInit = initRes
			res.Populate.SubmoduleUpdate = updRes
			if subErr != nil {
				res.Steps = append(res.Steps, StepRecord{Phase: "submodules", Status: StepFailed, Detail: subErr.Error()})
				return res, &CompatibleCheckoutError{
					Repository: repo,
					Phase:      "submodules",
					Result:     res,
					Cause:      subErr,
				}
			}
			res.Steps = append(res.Steps, StepRecord{Phase: "submodules", Status: StepCompleted})
		}
	}

	return res, nil
}

func buildCloneSubmoduleCapabilities(
	repo *repository.Repository,
	wt *worktree.Worktree,
	lay gitdir.Layout,
	opts Options,
) (submodule.ConfigStore, submodule.Resolver, submodule.Cloner) {
	parentCfg := opts.Submodule.ParentConfigOpener(lay.CommonDir, lay.GitDir)
	childCfgOpener := opts.Submodule.ChildConfigOpener
	if childCfgOpener == nil {
		childCfgOpener = submodule.ChildConfigOpenerFunc(func(commonDir, gitDir string) submodule.ConfigReader {
			return opts.Submodule.ParentConfigOpener(commonDir, gitDir)
		})
	}

	drOpts := submodule.DefaultDirectoryResolverOptions()
	drOpts.ParentGitDir = lay.GitDir
	drOpts.ParentCommonDir = lay.CommonDir
	drOpts.ParentWorktreeRoot = lay.WorktreeRoot
	if wt != nil {
		drOpts.ParentWorktreeID = wt.ID()
	}
	if wReg, rErr := repo.RequireRegistry("CloneSubmodules"); rErr == nil && wReg != nil {
		drOpts.ParentRegistry = wReg
	} else if reg, ok := gitdir.RegistryOf(repo); ok && reg != nil {
		drOpts.ParentRegistry = reg
	}
	drOpts.ChildConfig = childCfgOpener
	drOpts.URLPolicy = opts.Dial.URLPolicy
	drOpts.TreeSupplier = opts.TreeSupplier
	drOpts.Open.Trust = opts.Trust
	drOpts.Open.URLPolicy = opts.Dial.URLPolicy
	drOpts.Open.TreeSupplier = opts.TreeSupplier
	drOpts.Open.Workspace = opts.Workspace
	drOpts.Open.Ignore = opts.Ignore
	drOpts.Open.Filter = opts.Filter
	drOpts.Open.Repository.Object.Validator = opts.ObjectValidator
	drOpts.Open.References.Files.Validator = opts.Validator
	drOpts.Open.References.Reftable.Validator = opts.Validator
	resolver := submodule.NewDirectoryResolver(drOpts)

	subDial := opts.Dial
	if subDial.Events != nil {
		origEv := subDial.Events
		var subEvMu sync.Mutex
		subDial.Events = transport.EventSinkFunc(func(ev transport.Event) {
			subEvMu.Lock()
			origEv.OnEvent(ev)
			subEvMu.Unlock()
		})
	}

	effBackend := opts.RefBackend
	if effBackend == gitdir.RefBackendUnset {
		effBackend = gitdir.RefBackendFiles
	}

	cloner := opts.Submodule.Cloner
	if cloner == nil {
		tcOpts := submodule.DefaultTransportClonerOptions()
		tcOpts.Dial = subDial
		tcOpts.Transfer = opts.Transfer
		tcOpts.Init.Format = repo.Format()
		tcOpts.Init.RefBackend = effBackend
		tcOpts.Init.Capabilities = opts.Capabilities
		tcOpts.Init.Open.Trust = opts.Trust
		tcOpts.Init.Open.URLPolicy = opts.Dial.URLPolicy
		tcOpts.Init.Open.TreeSupplier = opts.TreeSupplier
		tcOpts.Init.Open.Workspace = opts.Workspace
		tcOpts.Init.Open.Ignore = opts.Ignore
		tcOpts.Init.Open.Filter = opts.Filter
		tcOpts.Init.Open.Repository.Object.Validator = opts.ObjectValidator
		tcOpts.Init.Open.References.Files.Validator = opts.Validator
		tcOpts.Init.Open.References.Reftable.Validator = opts.Validator
		tcOpts.ChildConfig = childCfgOpener
		tcOpts.Committer = opts.Committer
		cloner = submodule.NewTransportCloner(tcOpts)
	} else {
		baseCloner := cloner
		cloner = submodule.ClonerFunc(func(ctx context.Context, req submodule.CloneRequest) (*repository.Repository, func() error, error) {
			if req.RefBackend == gitdir.RefBackendUnset {
				req.RefBackend = effBackend
			}
			return baseCloner.CloneSubmodule(ctx, req)
		})
	}
	return parentCfg, resolver, cloner
}

func retargetStagedSubmoduleLinks(
	ctx context.Context,
	staged gitdir.StagedRepository,
	upd *submodule.UpdateResult,
	opts Options,
) error {
	if upd == nil || staged.FinalGitDir == "" || staged.FinalWorktreeDir == "" {
		return nil
	}
	if staged.FinalGitDir == staged.StagedGitDir && staged.FinalWorktreeDir == staged.StagedWorktreeDir {
		return nil
	}
	stagedGitPOSIX, err := gitdir.ToPOSIXAbsPath(gitdir.CanonicalizeSubmodulePath(staged.StagedGitDir))
	if err != nil {
		return err
	}
	finalGitPOSIX, err := gitdir.ToPOSIXAbsPath(gitdir.CanonicalizeSubmodulePath(staged.FinalGitDir))
	if err != nil {
		return err
	}
	finalWTPOSIX, err := gitdir.ToPOSIXAbsPath(gitdir.CanonicalizeSubmodulePath(staged.FinalWorktreeDir))
	if err != nil {
		return err
	}
	for _, rec := range upd.Records {
		relPath := cmp.Or(rec.DisplayPath, rec.Path)
		if relPath == "" {
			continue
		}
		insp, iErr := gitdir.InspectSubmoduleWorktreePath(ctx, staged.StagedWorktreeDir, relPath)
		if iErr != nil {
			return iErr
		}
		if !insp.GitFile || insp.ResolvedGitDir == "" {
			continue
		}
		resolvedPOSIX, pErr := gitdir.ToPOSIXAbsPath(gitdir.CanonicalizeSubmodulePath(insp.ResolvedGitDir))
		if pErr != nil {
			return pErr
		}
		finalChildGitPOSIX := resolvedPOSIX
		if resolvedPOSIX == stagedGitPOSIX {
			finalChildGitPOSIX = finalGitPOSIX
		} else if after, ok := strings.CutPrefix(resolvedPOSIX, stagedGitPOSIX+"/"); ok {
			finalChildGitPOSIX = finalGitPOSIX + "/" + after
		}
		gfBytes, coreWT, fErr := rulesub.FormatAbsorbedLinks(finalWTPOSIX, relPath, finalChildGitPOSIX)
		if fErr != nil {
			return fErr
		}
		if wErr := gitdir.WriteSubmoduleGitFile(ctx, staged.StagedWorktreeDir, relPath, gfBytes, opts.LockWaitBound, fsio.SharedPerm{}); wErr != nil {
			return wErr
		}
		if sErr := gitdir.SetRepoCoreWorktree(ctx, insp.ResolvedGitDir, coreWT, false, opts.LockWaitBound, fsio.SharedPerm{}); sErr != nil {
			return sErr
		}
	}
	return nil
}
