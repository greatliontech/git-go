package submodule

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	rulesub "github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/git-go/worktree"
)

// DescendantInfo describes a nested `.git` directory or `.git` location file
// observed inside a populated submodule worktree.
type DescendantInfo struct {
	RelPath          string
	HostWorktreePath string
	InPlaceGitDir    bool
	GitFile          bool
	DanglingGitFile  bool
	GitFileRawTarget string
	ResolvedGitDir   string
}

// ChildHandle represents a resolved submodule location and provides narrow
// storage, configuration, recursion, and worktree depopulation operations for
// that child.
type ChildHandle interface {
	SubmoduleName() string
	SubmodulePath() string
	Populated() bool
	RetainedGitDirExists() bool
	PathExists() bool
	PathIsDir() bool

	CheckForeign(ctx context.Context) error
	CheckCreationOverlap(ctx context.Context) error
	Open(ctx context.Context) (*repository.Repository, *worktree.Worktree, func() error, error)
	ChildTarget(ctx context.Context, childRepo *repository.Repository, childWT *worktree.Worktree, parent Target) (Target, error)
	ReadRemotes(ctx context.Context) (remoteURLs map[string][]string, branchRemote map[string]string, err error)
	SetRemoteURL(ctx context.Context, remoteName, newURL string, waitBound time.Duration) error
	DepopulateWorktree(ctx context.Context, keepEmptyDir bool) ([]string, error)
}

// AbsorbableChild is an optional [ChildHandle] capability exposing physical
// `.git` file / `.git/modules/<name>` layout inspection and absorption.
type AbsorbableChild interface {
	ChildHandle
	GitDirPath() string
	CanonicalGitDir() string
	ExpectedInPlaceGitDir() string
	WorktreePath() string
	InPlaceGitDir() bool
	HasLinkedWorktrees(ctx context.Context) (bool, error)
	NeedsAbsorbedLinkRepair(ctx context.Context, subPath string) (bool, error)
	WriteAbsorbedLinks(ctx context.Context, subPath string, waitBound time.Duration) (gitFileBytes []byte, coreWorktree string, err error)
	RelocateInPlaceToGitDir(ctx context.Context) error
	FindDescendants(ctx context.Context) ([]DescendantInfo, error)
	RepairRelocatedDescendants(
		ctx context.Context,
		oldGitDir string,
		newGitDir string,
		childTarget Target,
		parent Target,
		waitBound time.Duration,
	) ([]string, error)
}

// RelocatableChild is an optional [ChildHandle] capability supporting physical
// or virtual worktree relocation and descendant link repair during [Move].
type RelocatableChild interface {
	ChildHandle
	MoveWorktree(ctx context.Context, newSubPath string) error
	RepairMovedDescendants(ctx context.Context, newSubPath string, waitBound time.Duration) ([]string, error)
}

// WorktreeConfigChild is an optional [ChildHandle] capability for inspecting
// and updating a child repository's `core.worktree` backlink during [Deinit]
// and [Move].
type WorktreeConfigChild interface {
	ChildHandle
	ReadCoreWorktree(ctx context.Context) (string, bool, error)
	SetCoreWorktree(ctx context.Context, value string, unset bool, waitBound time.Duration) error
}

func childGitDirPath(h ChildHandle) string {
	if ac, ok := h.(AbsorbableChild); ok && ac != nil {
		return ac.GitDirPath()
	}
	return ""
}

func childWorktreePath(h ChildHandle) string {
	if ac, ok := h.(AbsorbableChild); ok && ac != nil {
		return ac.WorktreePath()
	}
	return ""
}

func childInPlaceGitDir(h ChildHandle) bool {
	if ac, ok := h.(AbsorbableChild); ok && ac != nil {
		return ac.InPlaceGitDir()
	}
	return false
}

func childExpectedInPlaceGitDir(h ChildHandle) string {
	if ac, ok := h.(AbsorbableChild); ok && ac != nil {
		return ac.ExpectedInPlaceGitDir()
	}
	return ""
}

func childCanonicalGitDir(h ChildHandle) string {
	if ac, ok := h.(AbsorbableChild); ok && ac != nil {
		return ac.CanonicalGitDir()
	}
	return ""
}

func childWriteAbsorbedLinks(ctx context.Context, h ChildHandle, subPath string, waitBound time.Duration) error {
	if ac, ok := h.(AbsorbableChild); ok && ac != nil {
		_, _, err := ac.WriteAbsorbedLinks(ctx, subPath, waitBound)
		return err
	}
	return nil
}

func childFindDescendants(ctx context.Context, h ChildHandle) ([]DescendantInfo, error) {
	if ac, ok := h.(AbsorbableChild); ok && ac != nil {
		return ac.FindDescendants(ctx)
	}
	return nil, nil
}

// ResolveRequest describes a submodule resolution lookup passed to [Resolver].
type ResolveRequest struct {
	Name                string
	HasDeclaration      bool
	Path                string
	ForWrite            bool
	SubmodulePathConfig bool
	ConfiguredMapping   opt.Val[string]
	MappingOrigin       urlpolicy.Origin
	AllMappings         map[string]string
	CaseFold            bool
}

// Resolver maps a submodule's name and path to its [ChildHandle].
type Resolver interface {
	ResolveSubmodule(ctx context.Context, req ResolveRequest) (ChildHandle, error)
}

// DefaultGitDirSelector is an optional [Resolver] capability for choosing the
// first non-conflicting `.git/modules/<leaf>` candidate under
// `extensions.submodulePathConfig`.
type DefaultGitDirSelector interface {
	SelectDefaultGitDirMapping(
		ctx context.Context,
		subName string,
		format object.Format,
		existingMappings map[string]string,
		caseFold bool,
	) (leaf string, mapping string, resolvedGitDir string, err error)
}

// LegacyModuleScanner is an optional [Resolver] capability for inspecting
// legacy `<ParentGitDir>/modules` repositories during [MigrateGitDirs].
type LegacyModuleScanner interface {
	ScanLegacyModules(ctx context.Context) (immediateEntries []string, existingRepos []string, err error)
}

// ResolverFunc adapts a plain function to [Resolver].
type ResolverFunc func(ctx context.Context, req ResolveRequest) (ChildHandle, error)

// ResolveSubmodule invokes f(ctx, req), failing with
// [*object.CapabilityUnavailableError] when f is nil.
func (f ResolverFunc) ResolveSubmodule(ctx context.Context, req ResolveRequest) (ChildHandle, error) {
	if ctx == nil {
		panic("porcelain/submodule: nil context.Context in ResolverFunc.ResolveSubmodule is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "submodule.Resolver",
			Subject:    req.Path,
		}
	}
	return f(ctx, req)
}

// ChildConfigOpener constructs a child [ConfigReader] (or writable
// [ConfigStore]) for recursive directory submodule operations.
type ChildConfigOpener interface {
	OpenChildConfig(commonDir, gitDir string) ConfigReader
}

// ChildConfigOpenerFunc adapts a plain function to [ChildConfigOpener].
type ChildConfigOpenerFunc func(commonDir, gitDir string) ConfigReader

// OpenChildConfig invokes f(commonDir, gitDir), returning nil when f is nil.
func (f ChildConfigOpenerFunc) OpenChildConfig(commonDir, gitDir string) ConfigReader {
	if f == nil {
		return nil
	}
	return f(commonDir, gitDir)
}

// DirectoryResolverOptions configures [NewDirectoryResolver] over an on-disk
// parent `.git` layout.
type DirectoryResolverOptions struct {
	ParentGitDir       string
	ParentCommonDir    string
	ParentWorktreeRoot string
	ParentWorktreeID   string
	StartDir           string
	ParentRegistry     repository.WorktreeRegistry
	ChildConfig        ChildConfigOpener
	Open               gitdir.OpenOptions
	TreeSupplier       gitdir.TreeSupplier
	URLPolicy          urlpolicy.Policy
	CaseFold           bool
}

// DefaultDirectoryResolverOptions returns standard [DirectoryResolverOptions]
// with [gitdir.DefaultOpenOptions].
func DefaultDirectoryResolverOptions() DirectoryResolverOptions {
	return DirectoryResolverOptions{
		Open: gitdir.DefaultOpenOptions(),
	}
}

// DirectoryResolver implements [Resolver] over an on-disk parent `.git`
// directory layout, supporting both absorbed `modules/<name>/` (or
// `extensions.submodulePathConfig` `submodule.<name>.gitdir` locations) and
// unabsorbed in-place `.git` directories.
type DirectoryResolver struct {
	opts DirectoryResolverOptions
}

// NewDirectoryResolver constructs a [*DirectoryResolver].
func NewDirectoryResolver(opts DirectoryResolverOptions) *DirectoryResolver {
	if opts.ParentCommonDir == "" {
		opts.ParentCommonDir = opts.ParentGitDir
	}
	if opts.ParentGitDir == "" {
		opts.ParentGitDir = opts.ParentCommonDir
	}
	return &DirectoryResolver{opts: opts}
}

func (r *DirectoryResolver) searchedConfigPaths() []string {
	var paths []string
	if r.opts.ParentCommonDir != "" {
		if p, err := gitdir.JoinSubmoduleHostPath(r.opts.ParentCommonDir, "config"); err == nil {
			paths = append(paths, p)
		}
	}
	if r.opts.ParentGitDir != "" {
		if p, err := gitdir.JoinSubmoduleHostPath(r.opts.ParentGitDir, "config.worktree"); err == nil && !slices.Contains(paths, p) {
			paths = append(paths, p)
		}
	}
	return paths
}

func (r *DirectoryResolver) viewPaths() (rulesub.ViewPaths, error) {
	if r == nil {
		return rulesub.ViewPaths{}, &object.CapabilityUnavailableError{
			Capability: "submodule.DirectoryResolver",
			Subject:    "viewPaths",
		}
	}
	gitDirPOSIX, err := gitdir.ToPOSIXAbsPath(r.opts.ParentGitDir)
	if err != nil {
		return rulesub.ViewPaths{}, err
	}
	if r.opts.ParentWorktreeRoot != "" {
		wtPOSIX, wErr := gitdir.ToPOSIXAbsPath(r.opts.ParentWorktreeRoot)
		if wErr != nil {
			return rulesub.ViewPaths{}, wErr
		}
		return rulesub.ViewPaths{
			WorktreeRoot: wtPOSIX,
			GitDir:       gitDirPOSIX,
		}, nil
	}
	startPOSIX := gitDirPOSIX
	if r.opts.StartDir != "" {
		sp, sErr := gitdir.ToPOSIXAbsPath(r.opts.StartDir)
		if sErr != nil {
			return rulesub.ViewPaths{}, sErr
		}
		startPOSIX = sp
	}
	return rulesub.ViewPaths{
		GitDir:   gitDirPOSIX,
		StartDir: startPOSIX,
	}, nil
}

func (r *DirectoryResolver) checkExternalGitDirBoundary(
	ctx context.Context,
	subName string,
	resolvedGitDir string,
	origin urlpolicy.Origin,
) error {
	canonTarget := gitdir.CanonicalizeSubmodulePath(resolvedGitDir)
	canonGitDir := gitdir.CanonicalizeSubmodulePath(r.opts.ParentGitDir)
	canonCommon := gitdir.CanonicalizeSubmodulePath(r.opts.ParentCommonDir)
	if isWithinCleanPOSIX(canonTarget, canonGitDir) || isWithinCleanPOSIX(canonTarget, canonCommon) {
		return nil
	}
	orig := origin
	if orig.Kind == "" {
		orig = urlpolicy.Origin{
			Kind:   urlpolicy.OriginSubmodule,
			Key:    "submodule." + subName + ".gitdir",
			Source: ".git/config",
		}
	}
	if r.opts.URLPolicy != nil {
		if err := urlpolicy.Check(ctx, r.opts.URLPolicy, urlpolicy.URLCheckRequest{
			Target: resolvedGitDir,
			Origin: orig,
		}); err != nil {
			return err
		}
	}
	if r.opts.TreeSupplier != nil {
		areaDir := path.Dir(strings.ReplaceAll(resolvedGitDir, "\\", "/"))
		tr, tErr := r.opts.TreeSupplier.OpenTree(ctx, areaDir)
		if tErr != nil {
			parentArea := path.Dir(areaDir)
			tr2, tErr2 := r.opts.TreeSupplier.OpenTree(ctx, parentArea)
			if tErr2 != nil {
				return tErr
			}
			_ = tr2.Close()
			return nil
		}
		_ = tr.Close()
		return nil
	}
	if r.opts.URLPolicy == nil {
		return urlpolicy.Check(ctx, nil, urlpolicy.URLCheckRequest{
			Target: resolvedGitDir,
			Origin: orig,
		})
	}
	return nil
}

func isWithinCleanPOSIX(target, root string) bool {
	if target == "" || root == "" {
		return false
	}
	t := path.Clean(strings.ReplaceAll(target, "\\", "/"))
	r := path.Clean(strings.ReplaceAll(root, "\\", "/"))
	if r == "/" {
		return strings.HasPrefix(t, "/")
	}
	return t == r || strings.HasPrefix(t, r+"/")
}

// ResolveSubmodule resolves req against the on-disk parent layout.
func (r *DirectoryResolver) ResolveSubmodule(ctx context.Context, req ResolveRequest) (ChildHandle, error) {
	if ctx == nil {
		panic("porcelain/submodule: nil context.Context in DirectoryResolver.ResolveSubmodule is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r == nil || r.opts.ParentGitDir == "" {
		return nil, &object.CapabilityUnavailableError{
			Capability: "submodule.DirectoryResolver",
			Subject:    req.Path,
		}
	}
	caseFold := req.CaseFold || r.opts.CaseFold

	var insp gitdir.SubmodulePathInspection
	if r.opts.ParentWorktreeRoot != "" && req.Path != "" {
		var iErr error
		insp, iErr = gitdir.InspectSubmoduleWorktreePath(ctx, r.opts.ParentWorktreeRoot, req.Path)
		if iErr != nil {
			return nil, iErr
		}
		if insp.HasSymlinkComponent {
			return nil, &rulesub.UnsafeDeclarationError{
				Submodule: req.Name,
				Path:      req.Path,
				Cause:     rulesub.UnsafeSymlinkPath,
				Detail:    fmt.Sprintf("submodule path traverses symbolic link %q", insp.SymlinkComponent),
			}
		}
	}

	view, err := r.viewPaths()
	if err != nil {
		return nil, err
	}

	otherCanon := make(map[string]string, len(req.AllMappings))
	for otherName, otherMap := range req.AllMappings {
		if otherName == req.Name || otherMap == "" {
			continue
		}
		if resolvedOther, rErr := rulesub.ResolveGitDirMapping(otherMap, view); rErr == nil {
			otherCanon[otherName] = gitdir.CanonicalizeSubmodulePath(gitdir.FromPOSIXAbsPath(resolvedOther))
		} else {
			otherCanon[otherName] = otherMap
		}
	}

	// Always enforce external-boundary and collision checks on any populated
	// gitfile repository at `<subPath>/.git`, regardless of `req.ForWrite`.
	if insp.Populated && !insp.InPlaceGitDir && insp.ResolvedGitDir != "" {
		gfOrig := urlpolicy.Origin{
			Kind:   urlpolicy.OriginSubmodule,
			Source: req.Path + "/.git",
		}
		if bErr := r.checkExternalGitDirBoundary(ctx, req.Name, insp.ResolvedGitDir, gfOrig); bErr != nil {
			return nil, bErr
		}
		canonActual := gitdir.CanonicalizeSubmodulePath(insp.ResolvedGitDir)
		if cErr := rulesub.CheckMappingCollision(req.Name, canonActual, otherCanon, caseFold); cErr != nil {
			return nil, cErr
		}
	}

	configuredMapping, hasConfiguredMap := req.ConfiguredMapping.Get()

	// Populated-first rule: For read-only inspection (`!req.ForWrite`), a
	// recognized repository at `<subPath>/.git` is used directly without requiring
	// a configured mapping.
	if !req.ForWrite && insp.Populated {
		if req.SubmodulePathConfig && hasConfiguredMap && req.Name != "" {
			key := "submodule." + req.Name + ".gitdir"
			if vErr := rulesub.ValidateConfiguredGitDir(req.Name, key, configuredMapping); vErr != nil {
				return nil, vErr
			}
			resolvedMap, rErr := rulesub.ResolveGitDirMapping(configuredMapping, view)
			if rErr != nil {
				return nil, rErr
			}
			resolvedHost := gitdir.FromPOSIXAbsPath(resolvedMap)
			if bErr := r.checkExternalGitDirBoundary(ctx, req.Name, resolvedHost, req.MappingOrigin); bErr != nil {
				return nil, bErr
			}
			canonMap := gitdir.CanonicalizeSubmodulePath(resolvedHost)
			if cErr := rulesub.CheckMappingCollision(req.Name, canonMap, otherCanon, caseFold); cErr != nil {
				return nil, cErr
			}
		}
		defaultArea, _ := gitdir.JoinSubmoduleHostPath(r.opts.ParentGitDir, "modules")
		return &dirChildHandle{
			resolver:       r,
			subName:        req.Name,
			subPath:        req.Path,
			moduleArea:     defaultArea,
			namePart:       req.Name,
			gitDirPath:     insp.ResolvedGitDir,
			insp:           insp,
			caseFold:       caseFold,
			otherMappings:  otherCanon,
			configuredMap:  configuredMapping,
			retainedExists: true,
		}, nil
	}

	// Name-based resolution.
	var (
		moduleArea    string
		namePart      string
		targetGitDir  string
		retainedExist bool
	)
	if req.Name != "" {
		if cause, ok := rulesub.CheckName(req.Name); !ok {
			return nil, &rulesub.UnsafeDeclarationError{
				Submodule: req.Name,
				Path:      req.Path,
				Cause:     cause,
				Detail:    fmt.Sprintf("unsafe submodule name (%s)", cause),
			}
		}
		if req.SubmodulePathConfig {
			if !hasConfiguredMap {
				return nil, &gitdir.MissingLayoutConfigKeyError{
					Key:      "submodule." + req.Name + ".gitdir",
					Searched: r.searchedConfigPaths(),
				}
			}
			key := "submodule." + req.Name + ".gitdir"
			if vErr := rulesub.ValidateConfiguredGitDir(req.Name, key, configuredMapping); vErr != nil {
				return nil, vErr
			}
			resolvedPOSIX, rErr := rulesub.ResolveGitDirMapping(configuredMapping, view)
			if rErr != nil {
				return nil, rErr
			}
			targetGitDir = gitdir.FromPOSIXAbsPath(resolvedPOSIX)
			moduleArea = gitdir.FromPOSIXAbsPath(path.Dir(resolvedPOSIX))
			namePart = path.Base(resolvedPOSIX)

			if bErr := r.checkExternalGitDirBoundary(ctx, req.Name, targetGitDir, req.MappingOrigin); bErr != nil {
				return nil, bErr
			}
			canonTarget := gitdir.CanonicalizeSubmodulePath(targetGitDir)
			if cErr := rulesub.CheckMappingCollision(req.Name, canonTarget, otherCanon, caseFold); cErr != nil {
				return nil, cErr
			}
		} else {
			var jErr error
			moduleArea, jErr = gitdir.JoinSubmoduleHostPath(r.opts.ParentGitDir, "modules")
			if jErr != nil {
				return nil, jErr
			}
			namePart = req.Name
			targetGitDir, jErr = gitdir.JoinSubmoduleHostPath(moduleArea, req.Name)
			if jErr != nil {
				return nil, jErr
			}
			canonTarget := gitdir.CanonicalizeSubmodulePath(targetGitDir)
			if cErr := rulesub.CheckMappingCollision(req.Name, canonTarget, otherCanon, caseFold); cErr != nil {
				return nil, cErr
			}
		}
		if targetGitDir != "" {
			recOK, recErr := gitdir.IsRecognizedGitDir(targetGitDir, "", "")
			if recErr != nil {
				return nil, recErr
			}
			retainedExist = recOK
		}
	}

	effGitDir := targetGitDir
	if insp.Populated && !req.ForWrite && effGitDir == "" {
		effGitDir = insp.ResolvedGitDir
	}

	return &dirChildHandle{
		resolver:       r,
		subName:        req.Name,
		subPath:        req.Path,
		moduleArea:     moduleArea,
		namePart:       namePart,
		gitDirPath:     effGitDir,
		insp:           insp,
		caseFold:       caseFold,
		otherMappings:  otherCanon,
		configuredMap:  configuredMapping,
		retainedExists: retainedExist,
	}, nil
}

// SelectDefaultGitDirMapping chooses the first non-conflicting
// `.git/modules/<leaf>` candidate for subName.
func (r *DirectoryResolver) SelectDefaultGitDirMapping(
	ctx context.Context,
	subName string,
	format object.Format,
	existingMappings map[string]string,
	caseFold bool,
) (leaf string, mapping string, resolvedGitDir string, err error) {
	if ctx == nil {
		panic("porcelain/submodule: nil context.Context in DirectoryResolver.SelectDefaultGitDirMapping is misuse")
	}
	if err := ctx.Err(); err != nil {
		return "", "", "", err
	}
	if r == nil || r.opts.ParentGitDir == "" {
		return "", "", "", &object.CapabilityUnavailableError{
			Capability: "submodule.DirectoryResolver",
			Subject:    subName,
		}
	}
	view, err := r.viewPaths()
	if err != nil {
		return "", "", "", err
	}
	modulesArea, err := gitdir.JoinSubmoduleHostPath(r.opts.ParentGitDir, "modules")
	if err != nil {
		return "", "", "", err
	}
	snap, err := gitdir.ScanModulesArea(ctx, modulesArea)
	if err != nil {
		return "", "", "", err
	}

	canonExisting := make(map[string]string, len(existingMappings))
	for k, v := range existingMappings {
		if v == "" {
			continue
		}
		if resV, rErr := rulesub.ResolveGitDirMapping(v, view); rErr == nil {
			canonHost := gitdir.CanonicalizeSubmodulePath(gitdir.FromPOSIXAbsPath(resV))
			if p, pErr := gitdir.ToPOSIXAbsPath(canonHost); pErr == nil {
				canonExisting[k] = p
			} else {
				canonExisting[k] = resV
			}
		} else {
			canonExisting[k] = v
		}
	}

	effFold := caseFold || r.opts.CaseFold
	state := rulesub.CandidateState{
		View:                 view,
		SiblingModuleEntries: snap.ImmediateEntries,
		ExistingMappings:     canonExisting,
		ExistingModuleRepos:  snap.RecognizedRepoRels,
		CaseFold:             effFold,
	}
	extraCheck := rulesub.CandidateCheckFunc(func(_ string, candMapping string) error {
		candPOSIX, rErr := rulesub.ResolveGitDirMapping(candMapping, view)
		if rErr != nil {
			return rErr
		}
		candHost := gitdir.FromPOSIXAbsPath(candPOSIX)
		fRep, fErr := gitdir.CheckForeignSubmoduleRepo(
			ctx,
			r.opts.ParentRegistry,
			r.opts.ParentWorktreeID,
			r.opts.ParentWorktreeRoot,
			"",
			candHost,
		)
		if fErr != nil {
			return fErr
		}
		if fRep.Foreign {
			return &rulesub.LifecycleRefusedError{
				Submodule:      subName,
				Check:          "foreign-worktree",
				Key:            "submodule." + subName + ".gitdir",
				Value:          candMapping,
				RepositoryPath: candHost,
				Path:           fRep.OwnerChildPath,
				Detail:         "candidate submodule repository belongs to another parent worktree view",
			}
		}
		canonCandHost := gitdir.CanonicalizeSubmodulePath(candHost)
		canonCandPOSIX := candPOSIX
		if p, pErr := gitdir.ToPOSIXAbsPath(canonCandHost); pErr == nil {
			canonCandPOSIX = p
		}
		return rulesub.CheckMappingCollision(subName, canonCandPOSIX, canonExisting, effFold)
	})

	selLeaf, selMap, err := rulesub.SelectDefaultGitDir(subName, format, state, extraCheck)
	if err != nil {
		return "", "", "", err
	}
	resPOSIX, err := rulesub.ResolveGitDirMapping(selMap, view)
	if err != nil {
		return "", "", "", err
	}
	return selLeaf, selMap, gitdir.FromPOSIXAbsPath(resPOSIX), nil
}

// ScanLegacyModules inspects `<ParentGitDir>/modules` for immediate entries and
// recognized submodule repositories.
func (r *DirectoryResolver) ScanLegacyModules(ctx context.Context) (immediateEntries []string, existingRepos []string, err error) {
	if ctx == nil {
		panic("porcelain/submodule: nil context.Context in DirectoryResolver.ScanLegacyModules is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if r == nil || r.opts.ParentGitDir == "" {
		return nil, nil, &object.CapabilityUnavailableError{
			Capability: "submodule.DirectoryResolver",
			Subject:    "modules",
		}
	}
	modulesArea, err := gitdir.JoinSubmoduleHostPath(r.opts.ParentGitDir, "modules")
	if err != nil {
		return nil, nil, err
	}
	snap, err := gitdir.ScanModulesArea(ctx, modulesArea)
	if err != nil {
		return nil, nil, err
	}
	return snap.ImmediateEntries, snap.RecognizedRepoRels, nil
}

type dirChildHandle struct {
	resolver       *DirectoryResolver
	subName        string
	subPath        string
	prevMovedFrom  string
	moduleArea     string
	namePart       string
	gitDirPath     string
	insp           gitdir.SubmodulePathInspection
	caseFold       bool
	otherMappings  map[string]string
	configuredMap  string
	retainedExists bool
}

func (h *dirChildHandle) SubmoduleName() string { return h.subName }
func (h *dirChildHandle) SubmodulePath() string { return h.subPath }
func (h *dirChildHandle) GitDirPath() string    { return h.gitDirPath }
func (h *dirChildHandle) CanonicalGitDir() string {
	return gitdir.CanonicalizeSubmodulePath(h.gitDirPath)
}
func (h *dirChildHandle) ExpectedInPlaceGitDir() string {
	if h.insp.HostPath == "" {
		return ""
	}
	dg, err := gitdir.JoinSubmoduleHostPath(h.insp.HostPath, ".git")
	if err != nil {
		return h.insp.HostPath + "/.git"
	}
	return dg
}
func (h *dirChildHandle) WorktreePath() string       { return h.insp.HostPath }
func (h *dirChildHandle) PathExists() bool           { return h.insp.Exists }
func (h *dirChildHandle) PathIsDir() bool            { return h.insp.IsDir }
func (h *dirChildHandle) Populated() bool            { return h.insp.Populated }
func (h *dirChildHandle) InPlaceGitDir() bool        { return h.insp.InPlaceGitDir }
func (h *dirChildHandle) gitFile() bool              { return h.insp.GitFile }
func (h *dirChildHandle) danglingGitFile() bool      { return h.insp.DanglingGitFile }
func (h *dirChildHandle) RetainedGitDirExists() bool { return h.retainedExists }

func (h *dirChildHandle) effectiveOpenGitDir() string {
	if h.insp.Populated && h.insp.ResolvedGitDir != "" {
		return h.insp.ResolvedGitDir
	}
	return h.gitDirPath
}

func (h *dirChildHandle) CheckForeign(ctx context.Context) error {
	var candidates []string
	if h.gitDirPath != "" {
		candidates = append(candidates, h.gitDirPath)
	}
	if h.insp.Populated && h.insp.ResolvedGitDir != "" &&
		gitdir.CanonicalizeSubmodulePath(h.insp.ResolvedGitDir) != gitdir.CanonicalizeSubmodulePath(h.gitDirPath) {
		candidates = append(candidates, h.insp.ResolvedGitDir)
	}
	for _, cand := range candidates {
		rep, err := gitdir.CheckForeignSubmoduleRepo(
			ctx,
			h.resolver.opts.ParentRegistry,
			h.resolver.opts.ParentWorktreeID,
			h.resolver.opts.ParentWorktreeRoot,
			h.subPath,
			cand,
		)
		if err != nil {
			return err
		}
		if rep.Foreign {
			key := ""
			if h.subName != "" {
				key = "submodule." + h.subName + ".gitdir"
			}
			return &rulesub.LifecycleRefusedError{
				Submodule:      h.subName,
				Check:          "foreign-worktree",
				Key:            key,
				Value:          h.configuredMap,
				Path:           cmp.Or(rep.OwnerChildPath, h.subPath),
				RepositoryPath: cand,
				Detail:         "mapped submodule repository belongs to another parent worktree view",
			}
		}
	}
	return nil
}

func (h *dirChildHandle) CheckCreationOverlap(ctx context.Context) error {
	if h.gitDirPath == "" {
		return nil
	}
	canonTarget := gitdir.CanonicalizeSubmodulePath(h.gitDirPath)
	if err := rulesub.CheckMappingCollision(h.subName, canonTarget, h.otherMappings, h.caseFold); err != nil {
		return err
	}
	if h.moduleArea != "" && h.namePart != "" {
		snap, err := gitdir.ScanModulesArea(ctx, h.moduleArea)
		if err != nil {
			return err
		}
		if err := rulesub.CheckModuleAreaOverlap(h.subName, h.namePart, snap.RecognizedRepoRels, h.caseFold); err != nil {
			return err
		}
	}
	return nil
}

func (h *dirChildHandle) Open(ctx context.Context) (*repository.Repository, *worktree.Worktree, func() error, error) {
	openTarget := h.insp.HostPath
	if !h.insp.Populated || openTarget == "" {
		openTarget = h.effectiveOpenGitDir()
	}
	if openTarget == "" {
		return nil, nil, nil, &repository.NoRepositoryError{Location: h.subPath}
	}
	openOpts := h.resolver.opts.Open
	if h.resolver.opts.URLPolicy != nil && openOpts.URLPolicy == nil {
		openOpts.URLPolicy = h.resolver.opts.URLPolicy
	}
	if h.resolver.opts.TreeSupplier != nil && openOpts.TreeSupplier == nil {
		openOpts.TreeSupplier = h.resolver.opts.TreeSupplier
	}
	openLoc := openTarget
	if h.insp.Populated && h.insp.HostPath != "" {
		dotGit, jErr := gitdir.JoinSubmoduleHostPath(h.insp.HostPath, ".git")
		if jErr == nil {
			openLoc = dotGit
		}
	}
	repo, err := gitdir.Open(ctx, openLoc, openOpts)
	if err != nil {
		return nil, nil, nil, err
	}
	wt, wErr := repo.Worktree(ctx)
	if wErr != nil {
		_ = gitdir.Close(repo)
		return nil, nil, nil, wErr
	}
	// If the absorbed repository did not yet have `core.worktree` pointing at
	// h.insp.HostPath (e.g. a `.git` file without `core.worktree`), construct a
	// main worktree session rooted at `h.insp.HostPath` when populated and NOT bare!
	if wt == nil && h.insp.Populated && h.insp.HostPath != "" {
		if reg, ok := gitdir.RegistryOf(repo); ok && reg != nil {
			lay := reg.Layout()
			if !lay.Bare {
				lay.WorktreeOverride = h.insp.HostPath
				_ = gitdir.Close(repo)
				reopened, rErr := lay.Open(ctx, openOpts)
				if rErr != nil {
					return nil, nil, nil, rErr
				}
				wt2, wErr2 := reopened.Worktree(ctx)
				if wErr2 != nil {
					_ = gitdir.Close(reopened)
					return nil, nil, nil, wErr2
				}
				return reopened, wt2, func() error { return gitdir.Close(reopened) }, nil
			}
		}
	}
	return repo, wt, func() error { return gitdir.Close(repo) }, nil
}

func (h *dirChildHandle) HasLinkedWorktrees(ctx context.Context) (bool, error) {
	cRepo, _, closeFn, err := h.Open(ctx)
	if err != nil {
		return false, err
	}
	defer func() {
		if closeFn != nil {
			_ = closeFn()
		}
	}()
	wReg, rErr := cRepo.RequireRegistry("HasLinkedWorktrees")
	if rErr != nil || wReg == nil {
		return false, nil
	}
	linked, lErr := wReg.LinkedWorktrees(ctx)
	if lErr != nil {
		return false, lErr
	}
	return len(linked) > 0, nil
}

func (h *dirChildHandle) ChildTarget(_ context.Context, childRepo *repository.Repository, childWT *worktree.Worktree, parent Target) (Target, error) {
	ct, err := ForWorktree(childWT)
	if err != nil {
		return Target{}, err
	}
	ct = ct.
		WithCloner(parent.cloner).
		WithCommandRunner(parent.cmdRunner).
		WithURLPolicy(parent.urlPolicy).
		WithSchemePolicy(parent.schemePolicy).
		WithEvents(parent.events).
		WithCaseFold(parent.caseFold)
	if parent.hasWait {
		ct = ct.WithLockWaitBound(parent.lockWait)
	}
	if reg, ok := gitdir.RegistryOf(childRepo); ok && reg != nil {
		lay := reg.Layout()
		drOpts := DefaultDirectoryResolverOptions()
		drOpts.ParentGitDir = lay.GitDir
		drOpts.ParentCommonDir = lay.CommonDir
		drOpts.ParentWorktreeRoot = cmp.Or(h.WorktreePath(), childWT.Path())
		drOpts.ParentWorktreeID = childWT.ID()
		if wReg, rErr := childRepo.RequireRegistry("ChildTarget"); rErr == nil && wReg != nil {
			drOpts.ParentRegistry = wReg
		} else {
			drOpts.ParentRegistry = reg
		}
		drOpts.ChildConfig = h.resolver.opts.ChildConfig
		drOpts.Open = h.resolver.opts.Open
		drOpts.TreeSupplier = h.resolver.opts.TreeSupplier
		drOpts.URLPolicy = cmp.Or[urlpolicy.Policy](parent.urlPolicy, h.resolver.opts.URLPolicy)
		drOpts.CaseFold = parent.caseFold || h.caseFold
		ct = ct.WithResolver(NewDirectoryResolver(drOpts))
		if h.resolver.opts.ChildConfig != nil {
			if childCfg := h.resolver.opts.ChildConfig.OpenChildConfig(lay.CommonDir, lay.GitDir); childCfg != nil {
				ct = ct.WithConfig(childCfg)
			}
		}
	}
	return ct, nil
}

func (h *dirChildHandle) openChildRemoteConfig(ctx context.Context, gd string) (ChildRemoteConfigStore, error) {
	if h.resolver == nil || h.resolver.opts.ChildConfig == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "submodule.ChildRemoteConfigStore",
			Subject:    h.subName,
		}
	}
	commonDir := gd
	if lay, err := gitdir.Resolve(ctx, gd, gitdir.ResolveOptions{}); err == nil && lay.CommonDir != "" {
		commonDir = lay.CommonDir
		if lay.GitDir != "" {
			gd = lay.GitDir
		}
	}
	cfg := h.resolver.opts.ChildConfig.OpenChildConfig(commonDir, gd)
	rc, ok := cfg.(ChildRemoteConfigStore)
	if !ok || rc == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "submodule.ChildRemoteConfigStore",
			Subject:    h.subName,
		}
	}
	return rc, nil
}

func (h *dirChildHandle) ReadRemotes(ctx context.Context) (map[string][]string, map[string]string, error) {
	gd := h.effectiveOpenGitDir()
	if gd == "" {
		return map[string][]string{}, map[string]string{}, nil
	}
	rc, err := h.openChildRemoteConfig(ctx, gd)
	if err != nil {
		return nil, nil, err
	}
	return rc.ReadLocalRemotes(ctx)
}

func (h *dirChildHandle) SetRemoteURL(ctx context.Context, remoteName, newURL string, waitBound time.Duration) error {
	gd := h.effectiveOpenGitDir()
	if gd == "" {
		return &rulesub.LifecycleRefusedError{
			Submodule: h.subName,
			Check:     "set-remote-url",
			Path:      h.subPath,
			Detail:    "submodule repository gitdir is unset",
		}
	}
	rc, err := h.openChildRemoteConfig(ctx, gd)
	if err != nil {
		return err
	}
	return rc.SetLocalRemoteURL(ctx, remoteName, newURL, waitBound)
}

func (h *dirChildHandle) ReadCoreWorktree(ctx context.Context) (string, bool, error) {
	gd := cmp.Or(h.effectiveOpenGitDir(), h.gitDirPath)
	if gd == "" {
		return "", false, nil
	}
	return gitdir.ReadRepoCoreWorktree(ctx, gd)
}

func (h *dirChildHandle) SetCoreWorktree(ctx context.Context, value string, unset bool, waitBound time.Duration) error {
	gd := cmp.Or(h.effectiveOpenGitDir(), h.gitDirPath)
	if gd == "" {
		return nil
	}
	return gitdir.SetRepoCoreWorktree(ctx, gd, value, unset, waitBound, h.resolver.opts.Open.Objects.SharedPerm)
}

func (h *dirChildHandle) NeedsAbsorbedLinkRepair(ctx context.Context, subPath string) (bool, error) {
	if !h.Populated() || h.danglingGitFile() || !h.gitFile() {
		return true, nil
	}
	if h.resolver.opts.ParentWorktreeRoot == "" || h.gitDirPath == "" {
		return false, nil
	}
	wtPOSIX, err1 := gitdir.ToPOSIXAbsPath(gitdir.CanonicalizeSubmodulePath(h.resolver.opts.ParentWorktreeRoot))
	gdPOSIX, err2 := gitdir.ToPOSIXAbsPath(gitdir.CanonicalizeSubmodulePath(h.gitDirPath))
	if err1 != nil || err2 != nil {
		return false, nil
	}
	_, wantCW, fErr := rulesub.FormatAbsorbedLinks(wtPOSIX, subPath, gdPOSIX)
	if fErr != nil {
		return false, nil
	}
	gotCW, hasCW, cwErr := h.ReadCoreWorktree(ctx)
	if cwErr != nil {
		return false, cwErr
	}
	return !hasCW || gotCW != wantCW, nil
}

func (h *dirChildHandle) WriteAbsorbedLinks(ctx context.Context, subPath string, waitBound time.Duration) ([]byte, string, error) {
	wtPOSIX, err := gitdir.ToPOSIXAbsPath(gitdir.CanonicalizeSubmodulePath(h.resolver.opts.ParentWorktreeRoot))
	if err != nil {
		return nil, "", err
	}
	gdTarget := cmp.Or(h.gitDirPath, h.insp.ResolvedGitDir)
	gdPOSIX, err := gitdir.ToPOSIXAbsPath(gitdir.CanonicalizeSubmodulePath(gdTarget))
	if err != nil {
		return nil, "", err
	}
	gfBytes, coreWT, err := rulesub.FormatAbsorbedLinks(wtPOSIX, subPath, gdPOSIX)
	if err != nil {
		return nil, "", err
	}
	perm := h.resolver.opts.Open.Objects.SharedPerm
	if err := gitdir.WriteSubmoduleGitFile(ctx, h.resolver.opts.ParentWorktreeRoot, subPath, gfBytes, waitBound, perm); err != nil {
		return nil, "", err
	}
	if err := gitdir.SetRepoCoreWorktree(ctx, gdTarget, coreWT, false, waitBound, perm); err != nil {
		return gfBytes, coreWT, err
	}
	return gfBytes, coreWT, nil
}

func (h *dirChildHandle) RelocateInPlaceToGitDir(ctx context.Context) error {
	if !h.insp.InPlaceGitDir {
		return nil
	}
	srcDotGit, err := gitdir.JoinSubmoduleHostPath(h.insp.HostPath, ".git")
	if err != nil {
		return err
	}
	if err := gitdir.RelocateSubmoduleGitDir(ctx, srcDotGit, h.gitDirPath, h.resolver.opts.Open.Objects.SharedPerm); err != nil {
		return err
	}
	h.insp.InPlaceGitDir = false
	h.insp.ResolvedGitDir = gitdir.CanonicalizeSubmodulePath(h.gitDirPath)
	h.retainedExists = true
	return nil
}

func (h *dirChildHandle) FindDescendants(ctx context.Context) ([]DescendantInfo, error) {
	entries, err := gitdir.FindDescendantGitEntries(ctx, h.resolver.opts.ParentWorktreeRoot, h.subPath)
	if err != nil {
		return nil, err
	}
	out := make([]DescendantInfo, len(entries))
	for i, e := range entries {
		out[i] = DescendantInfo{
			RelPath:          e.RelPath,
			HostWorktreePath: e.HostWorktreePath,
			InPlaceGitDir:    e.InPlaceGitDir,
			GitFile:          e.GitFile,
			DanglingGitFile:  e.DanglingGitFile,
			GitFileRawTarget: e.GitFileRawTarget,
			ResolvedGitDir:   e.ResolvedGitDir,
		}
	}
	return out, nil
}

func rewriteRelocatedGitDirMappings(
	ctx context.Context,
	cfg ConfigStore,
	resolver *DirectoryResolver,
	canonOld string,
	canonNew string,
	waitBound time.Duration,
) error {
	if cfg == nil || resolver == nil || canonOld == "" || canonNew == "" {
		return nil
	}
	flags, err := cfg.ReadLayoutFlags(ctx)
	if err != nil || !flags.SubmodulePathConfig {
		return err
	}
	allMaps, err := cfg.ListGitDirs(ctx)
	if err != nil {
		return err
	}
	view, err := resolver.viewPaths()
	if err != nil {
		return err
	}
	oldPOSIX, err := gitdir.ToPOSIXAbsPath(canonOld)
	if err != nil {
		return err
	}
	newPOSIX, err := gitdir.ToPOSIXAbsPath(canonNew)
	if err != nil {
		return err
	}
	for name, rawMap := range allMaps {
		if rawMap == "" {
			continue
		}
		resMap, rErr := rulesub.ResolveGitDirMapping(rawMap, view)
		if rErr != nil {
			continue
		}
		canonMap := gitdir.CanonicalizeSubmodulePath(gitdir.FromPOSIXAbsPath(resMap))
		mapPOSIX, pErr := gitdir.ToPOSIXAbsPath(canonMap)
		if pErr != nil || !isWithinCleanPOSIX(mapPOSIX, oldPOSIX) {
			continue
		}
		suffix := strings.TrimPrefix(mapPOSIX, oldPOSIX)
		relocated := newPOSIX + suffix
		// When relocated lies directly under `<view.GitDir>/modules/<leaf>`, write
		// canonical `.git/modules/<leaf>` when legal; otherwise write relocated path.
		// Delegate OS-aware drive-prefix conversion to gitdir.FromPOSIXAbsPath so
		// Unix absolute paths like "/C:/..." stay verbatim while Windows paths write
		// slash-separated "C:/..." without INI backslash escaping.
		newVal := relocated
		if hostRelocated := gitdir.FromPOSIXAbsPath(relocated); hostRelocated != relocated {
			newVal = strings.ReplaceAll(hostRelocated, `\`, "/")
		}
		if strings.HasPrefix(relocated, view.GitDir+"/modules/") {
			cand := ".git" + strings.TrimPrefix(relocated, view.GitDir)
			if rulesub.ValidateConfiguredGitDir(name, "submodule."+name+".gitdir", cand) == nil {
				newVal = cand
			}
		}
		if newVal != rawMap {
			worktreeScope := false
			if flags.WorktreeConfig {
				if gm, lErr := cfg.LookupGitDir(ctx, name); lErr == nil {
					worktreeScope = strings.HasSuffix(strings.ReplaceAll(gm.URLOrigin.Source, "\\", "/"), "/config.worktree")
				}
			}
			if err := cfg.SetSubmoduleValues(ctx, rulesub.ValuesPatch{
				Name:          name,
				WorktreeScope: worktreeScope,
				GitDir:        opt.Of(newVal),
				WaitBound:     waitBound,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (h *dirChildHandle) RepairRelocatedDescendants(
	ctx context.Context,
	oldGitDir string,
	newGitDir string,
	childTarget Target,
	parent Target,
	waitBound time.Duration,
) ([]string, error) {
	if h.resolver.opts.ParentWorktreeRoot == "" {
		return nil, nil
	}
	descs, err := h.FindDescendants(ctx)
	if err != nil {
		return nil, err
	}
	if len(descs) == 0 {
		return nil, nil
	}
	canonOld := gitdir.CanonicalizeSubmodulePath(oldGitDir)
	canonNew := gitdir.CanonicalizeSubmodulePath(newGitDir)
	oldPOSIX, err := gitdir.ToPOSIXAbsPath(canonOld)
	if err != nil {
		return nil, err
	}
	newPOSIX, err := gitdir.ToPOSIXAbsPath(canonNew)
	if err != nil {
		return nil, err
	}

	// Edit any affected `submodule.<desc>.gitdir` mappings BEFORE publishing
	// repaired links.
	if childCS, ok := childTarget.cfg.(ConfigStore); ok && childCS != nil {
		if childDR, okDR := childTarget.resolver.(*DirectoryResolver); okDR {
			if err := rewriteRelocatedGitDirMappings(ctx, childCS, childDR, canonOld, canonNew, waitBound); err != nil {
				return nil, err
			}
		}
	}
	if parentCS, ok := parent.cfg.(ConfigStore); ok && parentCS != nil {
		if err := rewriteRelocatedGitDirMappings(ctx, parentCS, h.resolver, canonOld, canonNew, waitBound); err != nil {
			return nil, err
		}
	}

	wtPOSIX, err := gitdir.ToPOSIXAbsPath(gitdir.CanonicalizeSubmodulePath(h.resolver.opts.ParentWorktreeRoot))
	if err != nil {
		return nil, err
	}
	perm := h.resolver.opts.Open.Objects.SharedPerm
	var repaired []string
	for _, d := range descs {
		if !d.GitFile {
			continue
		}
		targetCandidate := cmp.Or(d.ResolvedGitDir, d.GitFileRawTarget)
		if targetCandidate == "" {
			continue
		}
		canonDescOld := gitdir.CanonicalizeSubmodulePath(targetCandidate)
		descOldPOSIX, pErr := gitdir.ToPOSIXAbsPath(canonDescOld)
		if pErr != nil {
			continue
		}
		var newDescGitDir string
		switch {
		case isWithinCleanPOSIX(descOldPOSIX, oldPOSIX):
			suffix := strings.TrimPrefix(descOldPOSIX, oldPOSIX)
			newDescGitDir = newPOSIX + suffix
		case d.DanglingGitFile && isWithinCleanPOSIX(descOldPOSIX, newPOSIX):
			newDescGitDir = descOldPOSIX
		default:
			continue
		}
		newDescHost := gitdir.FromPOSIXAbsPath(newDescGitDir)
		recOK, recErr := gitdir.IsRecognizedGitDir(newDescHost, "", "")
		if recErr != nil {
			return repaired, recErr
		}
		if !recOK {
			continue
		}
		fullRel := h.subPath + "/" + d.RelPath
		gfBytes, coreWT, fErr := rulesub.FormatAbsorbedLinks(wtPOSIX, fullRel, newDescGitDir)
		if fErr != nil {
			return repaired, fErr
		}
		if err := gitdir.WriteSubmoduleGitFile(ctx, h.resolver.opts.ParentWorktreeRoot, fullRel, gfBytes, waitBound, perm); err != nil {
			return repaired, err
		}
		if err := gitdir.SetRepoCoreWorktree(ctx, newDescHost, coreWT, false, waitBound, perm); err != nil {
			return repaired, err
		}
		repaired = append(repaired, fullRel)
	}
	return repaired, nil
}

func (h *dirChildHandle) RepairMovedDescendants(ctx context.Context, newSubPath string, waitBound time.Duration) ([]string, error) {
	if h.resolver.opts.ParentWorktreeRoot == "" {
		return nil, nil
	}
	entries, err := gitdir.FindDescendantGitEntries(ctx, h.resolver.opts.ParentWorktreeRoot, newSubPath)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, nil
	}
	wtPOSIX, err := gitdir.ToPOSIXAbsPath(gitdir.CanonicalizeSubmodulePath(h.resolver.opts.ParentWorktreeRoot))
	if err != nil {
		return nil, err
	}
	movedHost, err := gitdir.JoinSubmoduleHostPath(h.resolver.opts.ParentWorktreeRoot, newSubPath)
	if err != nil {
		return nil, err
	}
	canonMoved := gitdir.CanonicalizeSubmodulePath(movedHost)
	movedPOSIX, err := gitdir.ToPOSIXAbsPath(canonMoved)
	if err != nil {
		return nil, err
	}
	perm := h.resolver.opts.Open.Objects.SharedPerm

	var repaired []string
	for _, d := range entries {
		if d.InPlaceGitDir && d.ResolvedGitDir != "" {
			if cwVal, hasCW, cwErr := gitdir.ReadRepoCoreWorktree(ctx, d.ResolvedGitDir); cwErr == nil && hasCW && cwVal != ".." {
				if err := gitdir.SetRepoCoreWorktree(ctx, d.ResolvedGitDir, "..", false, waitBound, perm); err != nil {
					return repaired, err
				}
				repaired = append(repaired, newSubPath+"/"+d.RelPath)
			}
			continue
		}
		if !d.GitFile {
			continue
		}
		descGitDir := d.ResolvedGitDir
		wasDangling := d.DanglingGitFile
		if descGitDir == "" && d.GitFileRawTarget != "" {
			oldChildHost, jErr := gitdir.JoinSubmoduleHostPath(h.resolver.opts.ParentWorktreeRoot, cmp.Or(h.prevMovedFrom, h.subPath))
			if jErr == nil {
				oldChildPOSIX, e0 := gitdir.ToPOSIXAbsPath(gitdir.CanonicalizeSubmodulePath(oldChildHost))
				rawTargetPOSIX, eRaw := gitdir.ToPOSIXAbsPath(gitdir.CanonicalizeSubmodulePath(d.GitFileRawTarget))
				// Case 1: absolute `.git` file that pointed inside `oldChildHost` (e.g., an in-place parent's `.git/modules/<desc>`).
				if e0 == nil && eRaw == nil && isWithinCleanPOSIX(rawTargetPOSIX, oldChildPOSIX) {
					candMoved := gitdir.FromPOSIXAbsPath(movedPOSIX + strings.TrimPrefix(rawTargetPOSIX, oldChildPOSIX))
					if okRec, _ := gitdir.IsRecognizedGitDir(candMoved, "", ""); okRec {
						descGitDir = gitdir.CanonicalizeSubmodulePath(candMoved)
					}
				}
				// Case 2: relative `.git` file whose depth changed when moving `oldSubPath` -> `newSubPath`.
				if descGitDir == "" {
					oldDescHost, jErr2 := gitdir.JoinSubmoduleHostPath(oldChildHost, d.RelPath)
					if jErr2 == nil {
						movedDescPOSIX, e1 := gitdir.ToPOSIXAbsPath(d.HostWorktreePath)
						rawJoinPOSIX, e2 := gitdir.ToPOSIXAbsPath(d.GitFileRawTarget)
						oldDescPOSIX, e3 := gitdir.ToPOSIXAbsPath(oldDescHost)
						if e1 == nil && e2 == nil && e3 == nil {
							if relTarget, rErr := relativePOSIX(movedDescPOSIX, rawJoinPOSIX); rErr == nil {
								candOldTarget := gitdir.FromPOSIXAbsPath(path.Clean(oldDescPOSIX + "/" + relTarget))
								if okRec, _ := gitdir.IsRecognizedGitDir(candOldTarget, "", ""); okRec {
									descGitDir = gitdir.CanonicalizeSubmodulePath(candOldTarget)
								}
							}
						}
					}
				}
			}
		}
		if descGitDir == "" {
			continue
		}
		gdPOSIX, pErr := gitdir.ToPOSIXAbsPath(gitdir.CanonicalizeSubmodulePath(descGitDir))
		if pErr != nil {
			return repaired, pErr
		}
		if !wasDangling && isWithinCleanPOSIX(gdPOSIX, movedPOSIX) {
			continue
		}
		fullNewRel := newSubPath + "/" + d.RelPath
		gfBytes, coreWT, fErr := rulesub.FormatAbsorbedLinks(wtPOSIX, fullNewRel, gdPOSIX)
		if fErr != nil {
			return repaired, fErr
		}
		if err := gitdir.WriteSubmoduleGitFile(ctx, h.resolver.opts.ParentWorktreeRoot, fullNewRel, gfBytes, waitBound, perm); err != nil {
			return repaired, err
		}
		if err := gitdir.SetRepoCoreWorktree(ctx, descGitDir, coreWT, false, waitBound, perm); err != nil {
			return repaired, err
		}
		repaired = append(repaired, fullNewRel)
	}
	return repaired, nil
}

func relativePOSIX(fromAbs, toAbs string) (string, error) {
	f := strings.Split(strings.TrimPrefix(path.Clean(fromAbs), "/"), "/")
	t := strings.Split(strings.TrimPrefix(path.Clean(toAbs), "/"), "/")
	if len(f) == 1 && f[0] == "" {
		f = nil
	}
	if len(t) == 1 && t[0] == "" {
		t = nil
	}
	common := 0
	for common < len(f) && common < len(t) && f[common] == t[common] {
		common++
	}
	var parts []string
	for range len(f) - common {
		parts = append(parts, "..")
	}
	parts = append(parts, t[common:]...)
	if len(parts) == 0 {
		return ".", nil
	}
	return strings.Join(parts, "/"), nil
}

func (h *dirChildHandle) DepopulateWorktree(ctx context.Context, keepEmptyDir bool) ([]string, error) {
	return gitdir.DepopulateSubmoduleWorktree(
		ctx,
		h.resolver.opts.ParentWorktreeRoot,
		h.subPath,
		keepEmptyDir,
		h.resolver.opts.Open.Objects.SharedPerm,
	)
}

func (h *dirChildHandle) MoveWorktree(ctx context.Context, newSubPath string) error {
	oldSubPath := h.subPath
	if err := gitdir.MoveSubmoduleWorktree(ctx, h.resolver.opts.ParentWorktreeRoot, oldSubPath, newSubPath); err != nil {
		return err
	}
	newInsp, err := gitdir.InspectSubmoduleWorktreePath(ctx, h.resolver.opts.ParentWorktreeRoot, newSubPath)
	if err == nil {
		h.insp = newInsp
		// Keep h.prevSubPath implicitly via caller passing oldSubPath or update h.subPath after descendant check:
		if newInsp.InPlaceGitDir && newInsp.ResolvedGitDir != "" {
			h.gitDirPath = newInsp.ResolvedGitDir
		}
		h.prevMovedFrom = oldSubPath
		h.subPath = newSubPath
	}
	return nil
}

// CloneRequest describes a child submodule repository clone request passed to
// [Cloner] during [Add] or [Update].
type CloneRequest struct {
	Submodule      string
	Path           string
	Child          ChildHandle
	URL            string
	ChildRemoteURL string
	URLOrigin      urlpolicy.Origin
	URLPolicy      urlpolicy.Policy
	SchemePolicy   transport.SchemePolicy
	GitDir         string
	WorktreeDir    string
	Branch         string
	ReferenceRepos []string
	Dissociate     bool
	Format         object.Format
	RefBackend     gitdir.RefBackend
	Depth          int
	SingleBranch   bool
	Filter         revision.ObjectFilter
	FilterSpec     string
	NoCheckout     bool
	LockWaitBound  opt.Val[time.Duration]
}

func resolveSubmoduleFilterSpec(f revision.ObjectFilter, spec string, subName, subPath string) (string, error) {
	encoded, err := (remote.FetchTransferOptions{Filter: f, FilterSpec: spec}).EffectiveFilterSpec()
	if err != nil {
		if errors.Is(err, object.ErrCapabilityUnavailable) {
			return "", err
		}
		if remote.IsMutuallyExclusiveFilterSpec(err) {
			return "", &rulesub.LifecycleRefusedError{
				Submodule: subName,
				Path:      subPath,
				Check:     "filter",
				Detail:    "Filter and FilterSpec are mutually exclusive",
			}
		}
		return "", &rulesub.LifecycleRefusedError{
			Submodule: subName,
			Path:      subPath,
			Check:     "filter",
			Detail:    err.Error(),
			Err:       err,
		}
	}
	return encoded, nil
}

// Cloner materializes an uninitialized submodule repository from
// [CloneRequest].
type Cloner interface {
	CloneSubmodule(ctx context.Context, req CloneRequest) (*repository.Repository, func() error, error)
}

// ClonerFunc adapts an ordinary function to [Cloner].
type ClonerFunc func(ctx context.Context, req CloneRequest) (*repository.Repository, func() error, error)

// CloneSubmodule invokes f(ctx, req), failing with
// [*object.CapabilityUnavailableError] when f is nil.
func (f ClonerFunc) CloneSubmodule(ctx context.Context, req CloneRequest) (*repository.Repository, func() error, error) {
	if ctx == nil {
		panic("porcelain/submodule: nil context.Context in ClonerFunc.CloneSubmodule is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if f == nil {
		return nil, nil, &object.CapabilityUnavailableError{
			Capability: "submodule.Cloner",
			Subject:    req.Submodule,
		}
	}
	return f(ctx, req)
}

// TransportClonerOptions configures [NewTransportCloner].
type TransportClonerOptions struct {
	Dial        transport.DialOptions
	Transfer    remote.FetchTransferOptions
	Init        gitdir.InitOptions
	ChildConfig ChildConfigOpener
	Committer   object.Identity
}

// DefaultTransportClonerOptions returns standard [TransportClonerOptions].
func DefaultTransportClonerOptions() TransportClonerOptions {
	return TransportClonerOptions{
		Dial:     transport.DefaultDialOptions(),
		Transfer: remote.DefaultFetchTransferOptions(),
		Init:     gitdir.DefaultInitOptions(),
	}
}

func openLocalRepoCandidate(ctx context.Context, rawPath string, openOpts gitdir.OpenOptions) (*repository.Repository, error) {
	trimmed := strings.TrimRight(rawPath, "/")
	if trimmed == "" {
		trimmed = rawPath
	}
	var firstNoRepo error
	for _, cand := range []string{
		trimmed,
		trimmed + "/.git",
		trimmed + ".git",
		trimmed + ".git/.git",
	} {
		repo, err := gitdir.Open(ctx, cand, openOpts)
		if err == nil {
			return repo, nil
		}
		if errors.Is(err, repository.ErrNoRepository) {
			if firstNoRepo == nil {
				firstNoRepo = err
			}
			continue
		}
		return nil, err
	}
	if firstNoRepo != nil {
		return nil, firstNoRepo
	}
	return nil, &repository.NoRepositoryError{Location: rawPath}
}

func openLocalPeerForHandle(ctx context.Context, rawURL string, baseDir string, dialOpts transport.DialOptions, child ChildHandle) (transport.Peer, func(), error) {
	return openLocalPeerWithOpenOpts(ctx, rawURL, baseDir, dialOpts, child, gitdir.OpenOptions{}, false)
}

func openLocalPeerWithOpenOpts(
	ctx context.Context,
	rawURL string,
	baseDir string,
	dialOpts transport.DialOptions,
	child ChildHandle,
	baseOpen gitdir.OpenOptions,
	hasBaseOpen bool,
) (transport.Peer, func(), error) {
	if _, hasCustomFile := dialOpts.Carriers.Lookup("file"); hasCustomFile {
		return nil, func() {}, nil
	}
	addr, err := transport.ParseAddressWithSyntax(rawURL, dialOpts.PathSyntax)
	if err != nil {
		return nil, func() {}, nil
	}
	if addr.Kind() != transport.AddressLocal && !(addr.Kind() == transport.AddressFile && (addr.Host() == "" || strings.EqualFold(addr.Host(), "localhost"))) {
		return nil, func() {}, nil
	}
	if err := remote.CheckLocalRepoDialPolicy(ctx, rawURL, dialOpts, false); err != nil {
		return nil, func() {}, err
	}
	openOpts := gitdir.DefaultOpenOptions()
	if hasBaseOpen {
		openOpts = baseOpen
	} else if dh, ok := child.(*dirChildHandle); ok && dh != nil && dh.resolver != nil {
		openOpts = dh.resolver.opts.Open
		if openOpts.TreeSupplier == nil {
			openOpts.TreeSupplier = dh.resolver.opts.TreeSupplier
		}
		if openOpts.URLPolicy == nil {
			openOpts.URLPolicy = dh.resolver.opts.URLPolicy
		}
	}
	if dialOpts.URLPolicy != nil {
		openOpts.URLPolicy = dialOpts.URLPolicy
	}
	openPath := addr.Path()
	if addr.Kind() == transport.AddressLocal {
		openPath = gitdir.ResolveRelativeHostPath(baseDir, openPath)
	}
	srcRepo, err := openLocalRepoCandidate(ctx, openPath, openOpts)
	if err != nil {
		return nil, func() {}, err
	}
	lpOpts := transport.DefaultLocalPeerOptions()
	lpOpts.Format = srcRepo.Format()
	lpOpts.Objects = srcRepo.Objects()
	lpOpts.References = srcRepo.References()
	lpOpts.AllReferences = srcRepo.RawReferences()
	if sh, ok := object.UnwrapAs[shallow.Store](srcRepo.Objects()); ok {
		lpOpts.Shallow = sh
	}
	peer, err := transport.Local(lpOpts)
	if err != nil {
		_ = gitdir.Close(srcRepo)
		return nil, func() {}, err
	}
	cleanup := func() {
		_ = peer.Close()
		_ = gitdir.Close(srcRepo)
	}
	return peer, cleanup, nil
}

// NewTransportCloner returns a [Cloner] that initializes the child repository
// via [gitdir.Init], fetches from `req.URL` via [remote.ExecuteFetch], records
// `remote.origin.url`, selects and attaches `HEAD`, and checks out the selected
// branch unless `req.NoCheckout` is true.
func NewTransportCloner(opts TransportClonerOptions) Cloner {
	return ClonerFunc(func(ctx context.Context, req CloneRequest) (*repository.Repository, func() error, error) {
		if opts.ChildConfig == nil {
			return nil, nil, &object.CapabilityUnavailableError{
				Capability: "submodule.ChildRemoteConfigStore",
				Subject:    req.Submodule,
			}
		}
		effFilter, fltErr := resolveSubmoduleFilterSpec(req.Filter, req.FilterSpec, req.Submodule, req.Path)
		if fltErr != nil {
			return nil, nil, fltErr
		}
		initOpts := opts.Init
		initOpts.SeparateGitDir = req.GitDir
		if req.Format.Valid() {
			initOpts.Format = req.Format
		} else if !initOpts.Format.Valid() {
			initOpts.Format = object.SHA1
		}
		if req.RefBackend != gitdir.RefBackendUnset {
			if !req.RefBackend.Valid() {
				return nil, nil, &rulesub.LifecycleRefusedError{
					Submodule: req.Submodule,
					Check:     "ref-storage",
					Path:      req.Path,
					Value:     req.RefBackend.String(),
					Detail:    "invalid RefBackend",
				}
			}
			initOpts.RefBackend = req.RefBackend
		}
		superBaseDir := ""
		if req.WorktreeDir != "" {
			if req.Path != "" {
				if up, upErr := rulesub.UpPath(req.Path); upErr == nil {
					superBaseDir = gitdir.ResolveRelativeHostPath(req.WorktreeDir, up)
				}
			} else {
				superBaseDir = req.WorktreeDir
			}
		}

		refDialOpts := opts.Dial
		if refDialOpts.URLPolicy == nil {
			refDialOpts.URLPolicy = req.URLPolicy
		}
		if req.SchemePolicy != nil && (refDialOpts.SchemePolicy == nil || sameSchemePolicy(refDialOpts.SchemePolicy, transport.DefaultGitSchemePolicy())) {
			refDialOpts.SchemePolicy = req.SchemePolicy
		}
		if initOpts.Open.URLPolicy == nil {
			initOpts.Open.URLPolicy = refDialOpts.URLPolicy
		}

		baseDialOpts := refDialOpts
		baseDialOpts.Origin = req.URLOrigin

		if len(req.ReferenceRepos) > 0 {
			alts := make([]string, 0, len(req.ReferenceRepos))
			for _, refRepo := range req.ReferenceRepos {
				if pErr := remote.CheckLocalRepoDialPolicy(ctx, refRepo, refDialOpts, false); pErr != nil {
					return nil, nil, pErr
				}
				resolvedRef := gitdir.ResolveRelativeHostPath(superBaseDir, refRepo)
				refOpenOpts := initOpts.Open
				if refDialOpts.URLPolicy != nil {
					refOpenOpts.URLPolicy = refDialOpts.URLPolicy
				}
				refOpened, rErr := openLocalRepoCandidate(ctx, resolvedRef, refOpenOpts)
				if rErr != nil {
					if errors.Is(rErr, context.Canceled) || errors.Is(rErr, context.DeadlineExceeded) || errors.Is(rErr, urlpolicy.ErrURLRefused) {
						return nil, nil, rErr
					}
					return nil, nil, &rulesub.LifecycleRefusedError{
						Submodule: req.Submodule,
						Check:     "reference-repository",
						Path:      refRepo,
						Detail:    "unusable reference repository",
						Err:       rErr,
					}
				}
				lay, _ := gitdir.LayoutOf(refOpened)
				refFmt := refOpened.Format()
				_ = gitdir.Close(refOpened)
				if req.Format.Valid() && refFmt.Valid() && refFmt != req.Format {
					return nil, nil, &rulesub.LifecycleRefusedError{
						Submodule: req.Submodule,
						Check:     "reference-repository",
						Path:      refRepo,
						Detail:    "unusable reference repository",
					}
				}
				if lay.ObjectsDir != "" && !slices.Contains(alts, lay.ObjectsDir) {
					alts = append(alts, lay.ObjectsDir)
				}
			}
			initOpts.Alternates = alts
		}

		fetchSpec, err := refspec.Parse("+refs/heads/*:refs/remotes/origin/*", refspec.ModeFetch, initOpts.Format)
		if err != nil {
			return nil, nil, err
		}
		specs := []refspec.Spec{fetchSpec}
		if req.SingleBranch && req.Branch != "" {
			sbSpec, sErr := refspec.Parse("+refs/heads/"+req.Branch+":refs/remotes/origin/"+req.Branch, refspec.ModeFetch, initOpts.Format)
			if sErr != nil {
				return nil, nil, sErr
			}
			specs = []refspec.Spec{sbSpec}
		}

		effWaitBound := req.LockWaitBound.ValueOr(time.Second)

		initOpts.Populate = func(pCtx context.Context, staged gitdir.StagedRepository) error {
			dialOpts := baseDialOpts
			dialOpts.Format = staged.Repository.Format()

			rem := remote.Default()
			rem.Name = "origin"
			rem.FetchURLs = []string{req.URL}
			rem.FetchSpecs = specs
			rem.Origin = req.URLOrigin

			xfer := opts.Transfer
			if req.Depth > 0 {
				xfer.Depth = transport.DepthSpec{Deepen: req.Depth}
			}
			if effFilter != "" {
				xfer.Filter = revision.ObjectFilter{}
				xfer.FilterSpec = effFilter
			}

			rawObjs := staged.Repository.RawObjects()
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

			localPeer, closePeer, pErr := openLocalPeerWithOpenOpts(pCtx, req.URL, superBaseDir, dialOpts, req.Child, initOpts.Open, true)
			if pErr != nil {
				return pErr
			}
			defer closePeer()

			fOpts := remote.DefaultFetchOptions()
			fOpts.Format = staged.Repository.Format()
			fOpts.Remote = rem
			fOpts.RemoteURL = req.URL
			fOpts.Peer = localPeer
			fOpts.Dial = dialOpts
			fOpts.Transfer = xfer
			fOpts.Objects = rawObjs
			fOpts.Persister = rawObjs
			fOpts.Publisher = pub
			fOpts.LocalReferences = staged.Repository.References()
			fOpts.Updater = staged.Repository.References()
			fOpts.Shallow = shStore
			fOpts.Promisor = promStore
			fOpts.ReflogActionPrefix = "clone"
			if hasCommitterIdentity(opts.Committer) {
				fOpts.Committer = opts.Committer
			}

			fRes, fErr := remote.ExecuteFetch(pCtx, fOpts)
			if fErr != nil {
				return fErr
			}
			recURL := cmp.Or(req.ChildRemoteURL, req.URL)
			childCommon := cmp.Or(staged.Layout.CommonDir, staged.StagedGitDir)
			childGit := cmp.Or(staged.Layout.GitDir, staged.StagedGitDir)
			childCfg := opts.ChildConfig.OpenChildConfig(childCommon, childGit)
			rc, ok := childCfg.(ChildRemoteConfigStore)
			if !ok || rc == nil {
				return &object.CapabilityUnavailableError{
					Capability: "submodule.ChildRemoteConfigStore",
					Subject:    req.Submodule,
				}
			}
			if err := rc.SetLocalRemoteURL(pCtx, "origin", recURL, effWaitBound); err != nil {
				return err
			}

			var advHeadSymShort string
			for _, adv := range fRes.Plan.Listing.Refs {
				if adv.Name.String() == "HEAD" && !adv.SymrefTarget.IsZero() {
					if short, ok := strings.CutPrefix(adv.SymrefTarget.String(), "refs/heads/"); ok && short != "" {
						advHeadSymShort = short
					}
					break
				}
			}

			selectedBranch := req.Branch
			var selectedCommit object.ID
			if selectedBranch != "" {
				trName, nErr := reference.NewName("refs/remotes/origin/" + selectedBranch)
				if nErr != nil {
					return nErr
				}
				val, lErr := staged.Repository.References().Lookup(pCtx, trName)
				if lErr != nil {
					return &rulesub.LifecycleRefusedError{
						Submodule: req.Submodule,
						Check:     "remote-branch",
						Value:     selectedBranch,
						Detail:    fmt.Sprintf("remote branch %q not found in upstream origin", selectedBranch),
						Err:       lErr,
					}
				}
				selectedCommit = val.TargetID()
			} else {
				selectedBranch = advHeadSymShort
				for _, adv := range fRes.Plan.Listing.Refs {
					if adv.Name.String() == "HEAD" {
						selectedCommit = adv.ID
						break
					}
				}
				if selectedBranch != "" {
					if trName, nErr := reference.NewName("refs/remotes/origin/" + selectedBranch); nErr == nil {
						if val, lErr := staged.Repository.References().Lookup(pCtx, trName); lErr == nil && !val.IsSymbolic() {
							selectedCommit = val.TargetID()
						}
					}
				} else if !selectedCommit.IsAbsent() {
					guessed := remote.GuessRemoteDefaultBranch(fRes.Plan.Listing.Refs, selectedCommit, initOpts.InitialBranch)
					if !guessed.IsZero() {
						selectedBranch = strings.TrimPrefix(guessed.String(), "refs/heads/")
					}
				}
			}

			var updates []reference.Update
			if advHeadSymShort != "" {
				if originHeadTarget, tErr := reference.NewName("refs/remotes/origin/" + advHeadSymShort); tErr == nil {
					if _, lErr := staged.Repository.References().Lookup(pCtx, originHeadTarget); lErr == nil {
						updates = append(updates, reference.Update{
							Name:    reference.MustNewName("refs/remotes/origin/HEAD"),
							Old:     reference.ExpectAny(),
							New:     reference.SetSymbolic(originHeadTarget),
							NoDeref: true,
						})
					}
				}
			}
			if !selectedCommit.IsAbsent() {
				peeledCm, peelErr := remote.PeelCommitInStore(pCtx, staged.Repository.Objects(), selectedCommit)
				if peelErr != nil {
					if errors.Is(peelErr, object.ErrUnexpectedObjectType) {
						return &rulesub.LifecycleRefusedError{
							Submodule: req.Submodule,
							Check:     "remote-head-commit",
							Value:     selectedCommit.String(),
							Detail:    "selected HEAD object is not a commit",
							Err:       peelErr,
						}
					}
					return peelErr
				}
				selectedCommit = peeledCm.ID()
				if selectedBranch != "" {
					localBr, nErr := reference.NewName("refs/heads/" + selectedBranch)
					if nErr != nil {
						return nErr
					}
					updates = append(updates,
						reference.Update{
							Name: localBr,
							Old:  reference.ExpectAny(),
							New:  reference.SetDirect(selectedCommit),
						},
						reference.Update{
							Name:    reference.MustNewName("HEAD"),
							Old:     reference.ExpectAny(),
							New:     reference.SetSymbolic(localBr),
							NoDeref: true,
						},
					)
				} else {
					updates = append(updates,
						reference.Update{
							Name:    reference.MustNewName("HEAD"),
							Old:     reference.ExpectAny(),
							New:     reference.SetDirect(selectedCommit),
							NoDeref: true,
						},
					)
				}
			}
			wt, wErr := staged.Repository.Worktree(pCtx)
			if wErr != nil {
				return wErr
			}
			if len(updates) > 0 {
				updCtx := pCtx
				if wt != nil {
					updCtx = worktree.WithOwnUpdate(pCtx, wt)
				}
				if opts.Committer.Name != "" || opts.Committer.Email != "" {
					updCtx = reflog.WithLogMetadata(updCtx, opts.Committer, "clone: from "+urlpolicy.RedactURL(req.URL))
				}
				if _, uErr := staged.Repository.References().Update(updCtx, reference.Batch{
					Updates:     updates,
					LockTimeout: opt.Of(effWaitBound),
				}); uErr != nil {
					return uErr
				}
			}
			if req.Dissociate {
				type objectDissociator interface {
					Dissociate(ctx context.Context, opts gitdir.DissociateOptions) (gitdir.DissociateResult, error)
				}
				if objStore, ok := object.UnwrapAs[objectDissociator](rawObjs); ok && objStore != nil {
					if _, dErr := objStore.Dissociate(pCtx, gitdir.DissociateOptions{
						RootSources:    []gc.RootSource{staged.Repository.RootSource()},
						MaintWaitBound: effWaitBound,
						LockWaitBound:  effWaitBound,
					}); dErr != nil {
						return dErr
					}
				}
			}
			if !selectedCommit.IsAbsent() && !req.NoCheckout && wt != nil {
				if _, cErr := remote.CheckoutInitialCloneWorktree(
					pCtx,
					staged.Repository.Objects(),
					staged.Repository.References(),
					wt,
					remote.InitialCheckoutOptions{
						TargetHeadRef:     reference.MustNewName("HEAD"),
						AllowOverwriteAll: true,
						LockWaitBound:     effWaitBound,
					},
				); cErr != nil {
					return cErr
				}
			}
			return nil
		}

		repo, err := gitdir.Init(ctx, req.WorktreeDir, initOpts)
		if err != nil {
			return nil, nil, err
		}
		return repo, func() error { return gitdir.Close(repo) }, nil
	})
}
