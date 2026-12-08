package file

import (
	"cmp"
	"context"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern/wildmatch"
)

// ProfileMode distinguishes [IsolatedProfile] from [LikeGitProfile].
type ProfileMode uint8

const (
	// ModeIsolated selects the hermetic isolated configuration profile.
	ModeIsolated ProfileMode = iota
	// ModeLikeGit selects the host-compatible Git configuration profile.
	ModeLikeGit
)

// IsolatedOptions configures [IsolatedProfile].
type IsolatedOptions struct {
	Clock           host.Clock
	DefaultIdentity opt.Val[object.Identity]
	ExtraSources    []config.Source
}

// DefaultIsolatedOptions returns baseline [IsolatedOptions].
func DefaultIsolatedOptions() IsolatedOptions {
	return IsolatedOptions{}
}

// LikeGitOptions configures [LikeGitProfile].
type LikeGitOptions struct {
	Environment       host.Environment
	SystemConfigPath  string
	ExtraSources      []config.Source
	ProgramAuthorizer host.ProgramAuthorizer
	ProgramRunner     host.ProgramRunner
	IncludeAuthorizer IncludeAuthorizer
	TrustChecker      host.TrustChecker
}

// DefaultLikeGitOptions returns baseline [LikeGitOptions].
func DefaultLikeGitOptions() LikeGitOptions {
	return LikeGitOptions{}
}

// Profile is an immutable configuration profile (either [IsolatedProfile] or [LikeGitProfile]).
type Profile struct {
	mode             ProfileMode
	env              host.Environment
	systemConfigPath string
	extraSources     []config.Source
	defaultIdentity  opt.Val[object.Identity]
	programAuth      host.ProgramAuthorizer
	programRunner    host.ProgramRunner
	includeAuth      IncludeAuthorizer
	trustChecker     host.TrustChecker
}

// IsolatedProfile constructs an isolated configuration profile that reads
// nothing from the host environment or filesystem outside the repository,
// trusts discovered repositories, confines config includes to the repository's
// own directories, and refuses all external subprocess execution without
// probing live host process IDs.
func IsolatedProfile(opts IsolatedOptions) Profile {
	clock := opts.Clock
	if clock == nil {
		clock = func() time.Time { return time.Unix(0, 0).UTC() }
	}
	e := host.NewEnvironment(host.EnvironmentOptions{
		Clock: clock,
	})
	extra := make([]config.Source, len(opts.ExtraSources))
	for i, src := range opts.ExtraSources {
		extra[i] = src.Clone()
	}
	return Profile{
		mode:            ModeIsolated,
		env:             e,
		extraSources:    extra,
		defaultIdentity: opts.DefaultIdentity,
		programAuth:     host.DenyAllPrograms(),
		programRunner:   host.RefuseProgramRunner(),
		trustChecker:    host.TrustAll(),
	}
}

// LikeGitProfile constructs a like-git configuration profile over
// opts.Environment, enabling ownership trust checking, unrestricted include
// permissions, and external program execution unless overridden in opts.
func LikeGitProfile(opts LikeGitOptions) Profile {
	progAuth := opts.ProgramAuthorizer
	if progAuth == nil {
		progAuth = host.AllowAllPrograms()
	}
	progRunner := opts.ProgramRunner
	if progRunner == nil {
		progRunner = host.ExecProgramRunner()
	}
	incAuth := opts.IncludeAuthorizer
	if incAuth == nil {
		incAuth = AllowAnyPath()
	}
	extra := make([]config.Source, len(opts.ExtraSources))
	for i, src := range opts.ExtraSources {
		extra[i] = src.Clone()
	}
	return Profile{
		mode:             ModeLikeGit,
		env:              opts.Environment,
		systemConfigPath: opts.SystemConfigPath,
		extraSources:     extra,
		programAuth:      progAuth,
		programRunner:    progRunner,
		includeAuth:      incAuth,
		trustChecker:     opts.TrustChecker,
	}
}

// Mode returns p's [ProfileMode].
func (p Profile) Mode() ProfileMode { return p.mode }

// Environment returns p's immutable [host.Environment] snapshot.
func (p Profile) Environment() host.Environment { return p.env }

// Clock returns p's [host.Clock].
func (p Profile) Clock() host.Clock { return p.env.Clock() }

// ObjectClock returns p's [object.Clock].
func (p Profile) ObjectClock() object.Clock { return p.env.ObjectClock() }

// ExtraSources returns a deep copy of p's extra [config.Source] layers.
func (p Profile) ExtraSources() []config.Source {
	out := make([]config.Source, len(p.extraSources))
	for i, src := range p.extraSources {
		out[i] = src.Clone()
	}
	return out
}

// DefaultIdentity returns the explicit default [object.Identity] configured on p, if any.
func (p Profile) DefaultIdentity() (object.Identity, bool) {
	return p.defaultIdentity.Get()
}

// ProgramAuthorizer returns p's [host.ProgramAuthorizer].
func (p Profile) ProgramAuthorizer() host.ProgramAuthorizer {
	if p.programAuth != nil {
		return p.programAuth
	}
	return host.DenyAllPrograms()
}

// ProgramRunner returns p's [host.ProgramRunner], or
// [host.RefuseProgramRunner] when nil.
func (p Profile) ProgramRunner() host.ProgramRunner {
	if p.programRunner != nil {
		return p.programRunner
	}
	return host.RefuseProgramRunner()
}

// PIDLockOptions returns [lockfile.PIDLockOptions] derived solely from p's
// recorded [host.Environment] without probing live host process state.
func (p Profile) PIDLockOptions() lockfile.PIDLockOptions {
	return p.env.PIDLockOptions()
}

// IncludeAuthorizerForRepo returns the [IncludeAuthorizer] for a
// repository with gitDir and commonDir.
func (p Profile) IncludeAuthorizerForRepo(gitDir, commonDir string) IncludeAuthorizer {
	if p.includeAuth != nil {
		return p.includeAuth
	}
	if p.mode == ModeLikeGit {
		return AllowAnyPath()
	}
	return AllowRepoDirs(gitDir, commonDir)
}

// HostFileReaderForRepo returns a path-authorizing [config.HostFileReader]
// governed by `p.IncludeAuthorizerForRepo(gitDir, commonDir)`.
func (p Profile) HostFileReaderForRepo(gitDir, commonDir string) config.HostFileReader {
	return NewHostFileReader(p.IncludeAuthorizerForRepo(gitDir, commonDir))
}

// TrustChecker returns p's [host.TrustChecker], constructing an
// [host.LikeGitOwnershipTrust] checker over protectedView when p is a
// [ModeLikeGit] profile without a custom checker.
func (p Profile) TrustChecker(protectedView *config.View) host.TrustChecker {
	if p.trustChecker != nil {
		return p.trustChecker
	}
	if p.mode == ModeIsolated {
		return host.TrustAll()
	}
	return host.LikeGitOwnershipTrust(host.OwnershipTrustOptions{
		Environment:   p.env,
		ProtectedView: protectedView,
	})
}

// LoadAmbientSources loads the optional system and global configuration sources
// configured by e and fallbackSystemPath.
func LoadAmbientSources(
	ctx context.Context,
	e host.Environment,
	fallbackSystemPath string,
) ([]config.Source, error) {
	if ctx == nil {
		panic("config/file: nil context.Context in LoadAmbientSources is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var out []config.Source
	sysPath, sysEnabled, err := host.ResolveSystemConfigPath(e, fallbackSystemPath)
	if err != nil {
		return nil, err
	}
	if sysEnabled && sysPath != "" && sysPath != os.DevNull {
		src, found, lErr := Load(ctx, sysPath, config.ScopeSystem, true)
		if lErr != nil {
			return nil, lErr
		}
		if found {
			out = append(out, src)
		}
	}
	for _, gPath := range host.ResolveGlobalConfigPaths(e) {
		src, found, lErr := Load(ctx, gPath, config.ScopeGlobal, true)
		if lErr != nil {
			return nil, lErr
		}
		if found {
			out = append(out, src)
		}
	}
	return out, nil
}

// LoadProtectedView loads and expands only the protected configuration sources
// (system and global) for profile without consulting any candidate repository
// state.
func LoadProtectedView(ctx context.Context, profile Profile) (*config.View, error) {
	if ctx == nil {
		panic("config/file: nil context.Context in LoadProtectedView is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var sources []config.Source
	if profile.Mode() == ModeLikeGit {
		ambient, err := LoadAmbientSources(ctx, profile.env, profile.systemConfigPath)
		if err != nil {
			return nil, err
		}
		sources = append(sources, ambient...)
	}
	for _, extra := range profile.extraSources {
		sources = append(sources, extra.Clone())
	}
	pathCtx := profile.env.PathContext()
	incLoader := NewIncludeLoader(profile.IncludeAuthorizerForRepo("", ""))
	view, err := config.ExpandProtectedView(ctx, sources, incLoader, config.StandardConditionContext{
		PathContext: pathCtx,
		CompileGlob: wildmatch.Compiler(),
	})
	if err != nil {
		return nil, err
	}
	pv := view.ProtectedView()
	return &pv, nil
}

// WorktreeConfigMode controls whether [LoadRepositoryView] includes
// [config.ScopeWorktree] sources (`config.worktree` or `SourceLoader`/`ExtraSources`).
type WorktreeConfigMode uint8

const (
	// WorktreeConfigAuto inspects the repository's [config.ScopeLocal] sources for
	// `extensions.worktreeConfig` (zero-value default).
	WorktreeConfigAuto WorktreeConfigMode = iota
	// WorktreeConfigDisabled skips [config.ScopeWorktree] sources even if `extensions.worktreeConfig` is set.
	WorktreeConfigDisabled
	// WorktreeConfigEnabled includes [config.ScopeWorktree] sources even if `extensions.worktreeConfig` is unset.
	WorktreeConfigEnabled
)

// RepositorySourceOptions configures loading and expanding a repository's
// configuration [config.View].
type RepositorySourceOptions struct {
	CommonDir      string
	GitDir         string
	WorktreeRoot   string
	SourceLoader   config.SourceLoader
	IncludeLoader  config.IncludeLoader
	WorktreeConfig WorktreeConfigMode
	HeadBranch     func() (string, bool)
	ExtraSources   []config.Source
}

// DefaultRepositorySourceOptions returns the default [RepositorySourceOptions]
// with [WorktreeConfigAuto].
func DefaultRepositorySourceOptions() RepositorySourceOptions {
	return RepositorySourceOptions{
		WorktreeConfig: WorktreeConfigAuto,
	}
}

// RepositorySourceLoadOptions configures [LoadRepositorySources].
type RepositorySourceLoadOptions struct {
	CommonDir                      string
	GitDir                         string
	LocalPath                      string
	SourceLoader                   config.SourceLoader
	IncludeAmbientScopesFromLoader bool
	WorktreeConfig                 WorktreeConfigMode
	BaseSources                    []config.Source
	ExtraSources                   []config.Source
}

// DefaultRepositorySourceLoadOptions returns zero-initialized
// [RepositorySourceLoadOptions] (`WorktreeConfig: WorktreeConfigAuto`).
func DefaultRepositorySourceLoadOptions() RepositorySourceLoadOptions {
	return RepositorySourceLoadOptions{
		WorktreeConfig: WorktreeConfigAuto,
	}
}

// RepositorySources holds the ordered [config.Source] slice and local/worktree
// metadata loaded by [LoadRepositorySources].
type RepositorySources struct {
	Sources         []config.Source
	LocalSource     *config.Source
	LocalSlice      []config.Source
	WorktreeEnabled bool
}

// LoadRepositorySources loads a repository's `<CommonDir>/config` (or
// `LocalPath` / `SourceLoader` local scope), evaluates `WorktreeConfig`, loads
// `<GitDir>/config.worktree` when enabled, and appends `ExtraSources` (skipping
// `ScopeWorktree` extras when `WorktreeEnabled` is false).
func LoadRepositorySources(ctx context.Context, opts RepositorySourceLoadOptions) (RepositorySources, error) {
	if ctx == nil {
		panic("config/file: nil context.Context in LoadRepositorySources is misuse")
	}
	if err := ctx.Err(); err != nil {
		return RepositorySources{}, err
	}
	commonDir := cmp.Or(opts.CommonDir, opts.GitDir)
	gitDir := cmp.Or(opts.GitDir, commonDir)

	loader := opts.SourceLoader
	if fn, ok := loader.(config.SourceLoaderFunc); ok && fn == nil {
		loader = nil
	}

	var sources []config.Source
	sources = append(sources, opts.BaseSources...)

	if loader != nil && opts.IncludeAmbientScopesFromLoader {
		for _, sc := range [...]config.Scope{config.ScopeSystem, config.ScopeGlobal} {
			src, found, err := loader.LoadSource(ctx, sc)
			if err != nil {
				return RepositorySources{}, err
			}
			if found {
				sources = append(sources, src)
			}
		}
	}

	var localPtr *config.Source
	var localSlice []config.Source
	if loader != nil {
		localSrc, found, err := loader.LoadSource(ctx, config.ScopeLocal)
		if err != nil {
			return RepositorySources{}, err
		}
		if found {
			sources = append(sources, localSrc)
			cp := localSrc
			localPtr = &cp
			localSlice = append(localSlice, localSrc)
		}
	} else {
		localPath := opts.LocalPath
		if localPath == "" && commonDir != "" {
			localPath = filepath.Join(filepath.Clean(commonDir), "config")
		}
		if localPath != "" {
			localSrc, found, err := Load(ctx, localPath, config.ScopeLocal, true)
			if err != nil {
				return RepositorySources{}, err
			}
			if found {
				sources = append(sources, localSrc)
				cp := localSrc
				localPtr = &cp
				localSlice = append(localSlice, localSrc)
			}
		}
	}

	for _, extra := range opts.ExtraSources {
		if extra.Origin.Scope == config.ScopeLocal || extra.Origin.Scope == config.ScopeUnknown {
			localSlice = append(localSlice, extra)
		}
	}

	var worktreeEnabled bool
	switch opts.WorktreeConfig {
	case WorktreeConfigEnabled:
		worktreeEnabled = true
	case WorktreeConfigDisabled:
		worktreeEnabled = false
	default:
		wtEnabled, wtErr := DetectWorktreeConfigEnabled(localSlice...)
		if wtErr != nil {
			return RepositorySources{}, wtErr
		}
		worktreeEnabled = wtEnabled
	}

	if worktreeEnabled {
		if loader != nil {
			wtSrc, found, err := loader.LoadSource(ctx, config.ScopeWorktree)
			if err != nil {
				return RepositorySources{}, err
			}
			if found {
				sources = append(sources, wtSrc)
			}
		} else if gitDir != "" {
			wtPath := filepath.Join(filepath.Clean(gitDir), "config.worktree")
			wtSrc, found, err := Load(ctx, wtPath, config.ScopeWorktree, true)
			if err != nil {
				return RepositorySources{}, err
			}
			if found {
				sources = append(sources, wtSrc)
			}
		}
	}

	for _, extra := range opts.ExtraSources {
		if extra.Origin.Scope == config.ScopeWorktree && !worktreeEnabled {
			continue
		}
		sources = append(sources, extra.Clone())
	}

	return RepositorySources{
		Sources:         sources,
		LocalSource:     localPtr,
		LocalSlice:      localSlice,
		WorktreeEnabled: worktreeEnabled,
	}, nil
}

// RepositoryExpandOptions configures [ExpandRepositorySources].
type RepositoryExpandOptions struct {
	CommonDir          string
	GitDir             string
	WorktreeRoot       string
	RealHomeDir        string
	Profile            Profile
	IncludeLoader      config.IncludeLoader
	IncludeAuthorizer  IncludeAuthorizer
	ConditionEvaluator config.ConditionEvaluator
	PathContext        config.PathContext
	HeadBranch         func() (string, bool)
}

// DefaultRepositoryExpandOptions returns zero-initialized
// [RepositoryExpandOptions].
func DefaultRepositoryExpandOptions() RepositoryExpandOptions {
	return RepositoryExpandOptions{}
}

// ExpandRepositorySources expands `[include]` and `[includeIf]` directives over
// sources for a repository view, confining includes to `<GitDir>` and
// `<CommonDir>` by default in isolated mode and preserving explicit
// `RealHomeDir` when building the standard condition context.
func ExpandRepositorySources(
	ctx context.Context,
	sources []config.Source,
	opts RepositoryExpandOptions,
) (config.View, error) {
	if ctx == nil {
		panic("config/file: nil context.Context in ExpandRepositorySources is misuse")
	}
	effCommonDir := cmp.Or(opts.CommonDir, opts.GitDir)
	effGitDir := cmp.Or(opts.GitDir, effCommonDir)

	incLoader := opts.IncludeLoader
	if fn, ok := incLoader.(config.IncludeLoaderFunc); ok && fn == nil {
		incLoader = nil
	}
	if incLoader == nil {
		incAuth := opts.IncludeAuthorizer
		if fn, ok := incAuth.(IncludeAuthorizerFunc); ok && fn == nil {
			incAuth = nil
		}
		if incAuth == nil {
			if opts.Profile.Mode() == ModeLikeGit {
				incAuth = opts.Profile.IncludeAuthorizerForRepo(effGitDir, effCommonDir)
			} else if effCommonDir != "" || effGitDir != "" {
				incAuth = AllowRepoDirs(effGitDir, effCommonDir)
			}
		}
		if incAuth != nil {
			incLoader = NewIncludeLoader(incAuth)
		}
	}
	if incLoader == nil {
		return config.NewView(sources...)
	}

	condEval := opts.ConditionEvaluator
	if fn, ok := condEval.(config.ConditionEvaluatorFunc); ok && fn == nil {
		condEval = nil
	}
	if condEval == nil {
		headBranch := opts.HeadBranch
		if headBranch == nil && effGitDir != "" {
			headBranch = GitDirHEADBranch(effGitDir)
		}
		stdCtx, err := BuildStandardConditionContext(
			ctx,
			opts.Profile,
			opts.PathContext,
			effGitDir,
			effCommonDir,
			opts.WorktreeRoot,
			headBranch,
		)
		if err != nil {
			return config.View{}, err
		}
		if opts.RealHomeDir != "" && stdCtx.RealHomeDir == "" {
			stdCtx.RealHomeDir = filepath.ToSlash(opts.RealHomeDir)
		}
		condEval = config.StandardConditions(stdCtx)
	}
	return config.ExpandView(ctx, sources, incLoader, condEval, opts.PathContext)
}

// LoadRepositoryView assembles and expands a repository's configuration
// [config.View] according to profile (combining ambient system/global sources
// with repository local and enabled worktree sources under [ModeLikeGit], or
// reading only repository sources and repository-confined includes under
// [ModeIsolated]).
func LoadRepositoryView(
	ctx context.Context,
	profile Profile,
	opts RepositorySourceOptions,
) (*config.View, error) {
	if ctx == nil {
		panic("config/file: nil context.Context in LoadRepositoryView is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	commonDir := cmp.Or(opts.CommonDir, opts.GitDir)
	gitDir := cmp.Or(opts.GitDir, commonDir)

	loader := opts.SourceLoader
	if fn, ok := loader.(config.SourceLoaderFunc); ok && fn == nil {
		loader = nil
	}

	var baseSources []config.Source
	if profile.Mode() == ModeLikeGit {
		if loader != nil {
			sysSrc, hasSys, err := loader.LoadSource(ctx, config.ScopeSystem)
			if err != nil {
				return nil, err
			}
			glbSrc, hasGlb, err := loader.LoadSource(ctx, config.ScopeGlobal)
			if err != nil {
				return nil, err
			}
			var ambient []config.Source
			if !hasSys || !hasGlb {
				ambient, err = LoadAmbientSources(ctx, profile.env, profile.systemConfigPath)
				if err != nil {
					return nil, err
				}
			}
			if hasSys {
				baseSources = append(baseSources, sysSrc)
			} else {
				for _, src := range ambient {
					if src.Origin.Scope == config.ScopeSystem {
						baseSources = append(baseSources, src)
					}
				}
			}
			if hasGlb {
				baseSources = append(baseSources, glbSrc)
			} else {
				for _, src := range ambient {
					if src.Origin.Scope == config.ScopeGlobal {
						baseSources = append(baseSources, src)
					}
				}
			}
		} else {
			ambient, err := LoadAmbientSources(ctx, profile.env, profile.systemConfigPath)
			if err != nil {
				return nil, err
			}
			baseSources = append(baseSources, ambient...)
		}
	}

	loaded, err := LoadRepositorySources(ctx, RepositorySourceLoadOptions{
		CommonDir:      commonDir,
		GitDir:         gitDir,
		SourceLoader:   loader,
		WorktreeConfig: opts.WorktreeConfig,
		BaseSources:    baseSources,
		ExtraSources:   slices.Concat(profile.extraSources, opts.ExtraSources),
	})
	if err != nil {
		return nil, err
	}

	pathCtx := profile.env.PathContext()
	incLoader := opts.IncludeLoader
	if fn, ok := incLoader.(config.IncludeLoaderFunc); ok && fn == nil {
		incLoader = nil
	}
	if incLoader == nil {
		incLoader = NewIncludeLoader(profile.IncludeAuthorizerForRepo(gitDir, commonDir))
	}
	headBranch := opts.HeadBranch
	if headBranch == nil {
		// LoadRepositoryView historically leaves HeadBranch nil unless explicitly
		// supplied by the caller (e.g. GitDirHEADBranch(gitDir)).
	}
	stdCtx, err := BuildStandardConditionContext(ctx, profile, pathCtx, gitDir, commonDir, opts.WorktreeRoot, headBranch)
	if err != nil {
		return nil, err
	}
	v, err := ExpandRepositorySources(ctx, loaded.Sources, RepositoryExpandOptions{
		CommonDir:          commonDir,
		GitDir:             gitDir,
		WorktreeRoot:       opts.WorktreeRoot,
		Profile:            profile,
		IncludeLoader:      incLoader,
		ConditionEvaluator: config.StandardConditions(stdCtx),
		PathContext:        pathCtx,
	})
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// BuildStandardConditionContext constructs the [config.StandardConditionContext]
// for profile, pathCtx, and optional repository paths.
func BuildStandardConditionContext(
	ctx context.Context,
	profile Profile,
	pathCtx config.PathContext,
	gitDir, commonDir, worktreeRoot string,
	headBranch func() (string, bool),
) (config.StandardConditionContext, error) {
	stdCtx := config.StandardConditionContext{
		GitDir:      filepath.ToSlash(gitDir),
		WorktreeDir: filepath.ToSlash(worktreeRoot),
		HeadBranch:  headBranch,
		PathContext: pathCtx,
		CompileGlob: wildmatch.Compiler(),
	}

	if profile.Mode() == ModeLikeGit {
		resolveLikeGit := func(p string) (string, error) {
			if strings.TrimSpace(p) == "" {
				return "", nil
			}
			if profile.env.HasSymlinkCallbacks() {
				canon, ok, err := profile.env.CanonicalizePath(ctx, p, true)
				if err != nil {
					return "", err
				}
				if ok && canon != "" {
					return canon, nil
				}
			}
			return filepath.ToSlash(fsio.CanonicalizeBestEffort(filepath.FromSlash(p))), nil
		}

		if profile.env.HasExplicitRealHomeDir() {
			if rh, ok := profile.env.RealHomeDir(); ok && rh != "" {
				stdCtx.RealHomeDir = filepath.ToSlash(rh)
			}
		} else if home, ok := profile.env.HomeDir(); ok && home != "" {
			rh, err := resolveLikeGit(home)
			if err != nil {
				return config.StandardConditionContext{}, err
			}
			stdCtx.RealHomeDir = rh
		}

		if gitDir != "" {
			cg, err := resolveLikeGit(gitDir)
			if err != nil {
				return config.StandardConditionContext{}, err
			}
			stdCtx.CanonicalGitDir = cg
		}
		if worktreeRoot != "" {
			cw, err := resolveLikeGit(worktreeRoot)
			if err != nil {
				return config.StandardConditionContext{}, err
			}
			stdCtx.CanonicalWorktreeDir = cw
		}
		stdCtx.ResolveFileRealDir = func(filePath string) (string, error) {
			cf, err := resolveLikeGit(filePath)
			if err != nil {
				return "", err
			}
			if cf == "" {
				return "", nil
			}
			return path.Dir(cf), nil
		}
		return stdCtx, nil
	}

	// ModeIsolated: never read or probe any path outside the explicitly supplied
	// repository directories.
	var rawRoots, canonRoots []string
	addRoot := func(r string) {
		r = strings.TrimSpace(r)
		if r == "" {
			return
		}
		clean := filepath.Clean(r)
		for _, existing := range rawRoots {
			if existing == clean {
				return
			}
		}
		rawRoots = append(rawRoots, clean)
		canonRoots = append(canonRoots, fsio.CanonicalizeBestEffort(clean))
	}
	addRoot(gitDir)
	addRoot(commonDir)
	addRoot(worktreeRoot)

	if gitDir != "" {
		stdCtx.CanonicalGitDir = filepath.ToSlash(fsio.CanonicalizeBestEffort(gitDir))
	}
	if worktreeRoot != "" {
		stdCtx.CanonicalWorktreeDir = filepath.ToSlash(fsio.CanonicalizeBestEffort(worktreeRoot))
	}
	if len(canonRoots) > 0 {
		stdCtx.ResolveFileRealDir = func(filePath string) (string, error) {
			raw := filepath.FromSlash(filePath)
			if !filepath.IsAbs(raw) {
				return path.Dir(filepath.ToSlash(filepath.Clean(raw))), nil
			}
			resolved, within, err := fsio.ResolveWithinRoots(raw, rawRoots, canonRoots)
			if err != nil {
				return "", err
			}
			if within && resolved != "" {
				return path.Dir(filepath.ToSlash(resolved)), nil
			}
			return path.Dir(filepath.ToSlash(filepath.Clean(raw))), nil
		}
	}
	return stdCtx, nil
}

// GitDirHEADBranch returns a lazy branch-name lookup callback reading
// `<gitDir>/HEAD` without blocking concurrent renames or unlinks, returning nil
// when gitDir is empty.
func GitDirHEADBranch(gitDir string) func() (string, bool) {
	if gitDir == "" {
		return nil
	}
	return func() (string, bool) {
		_, raw, err := fsio.ReadNonDir(filepath.Join(gitDir, "HEAD"))
		if err != nil {
			return "", false
		}
		line := strings.TrimSpace(string(raw))
		if branch, ok := strings.CutPrefix(line, "ref: refs/heads/"); ok && branch != "" {
			return branch, true
		}
		return "", false
	}
}

// DetectWorktreeConfigEnabled inspects localSources in precedence order for the
// effective `extensions.worktreeConfig` boolean.
func DetectWorktreeConfigEnabled(localSources ...config.Source) (bool, error) {
	wtKey := config.MustNewKey("extensions", "", "worktreeConfig")
	var last *config.Entry
	for sIdx := range localSources {
		for eIdx := range localSources[sIdx].Entries {
			if localSources[sIdx].Entries[eIdx].Key.Equal(wtKey) {
				last = &localSources[sIdx].Entries[eIdx]
			}
		}
	}
	if last == nil {
		return false, nil
	}
	return last.Bool()
}
