package repo

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/gitignore"
	"github.com/greatliontech/git-go/worktree"
)

// RuleProfile selects whether rule assembly excludes ambient host user/system
// sources ([ProfileIsolated]) or includes Git-compatible user and system
// sources ([ProfileGit]).
type RuleProfile uint8

const (
	// ProfileIsolated adds no ambient user or system rule sources, even when
	// repository configuration sets `core.excludesFile` or `core.attributesFile`.
	ProfileIsolated RuleProfile = 0
	// ProfileGit resolves user and system rule sources from supplied
	// configuration and host environment values.
	ProfileGit RuleProfile = 1
)

// Valid reports whether p is [ProfileIsolated] or [ProfileGit].
func (p RuleProfile) Valid() bool {
	return p <= ProfileGit
}

// String returns the canonical name of p.
func (p RuleProfile) String() string {
	switch p {
	case ProfileIsolated:
		return "isolated"
	case ProfileGit:
		return "git"
	default:
		return fmt.Sprintf("RuleProfile(%d)", uint8(p))
	}
}

// AttrSelectionMode selects how compatibility attribute assembly orders in-tree
// `.gitattributes` sources and `builtin_objectmode` inspection.
type AttrSelectionMode uint8

const (
	// AttrSelectDefault reads in-tree `.gitattributes` from the working tree
	// with index fallback and inspects working-tree `builtin_objectmode`.
	AttrSelectDefault AttrSelectionMode = 0
	// AttrSelectCheckout reads in-tree `.gitattributes` from the index with
	// working-tree fallback and inspects index `builtin_objectmode`.
	AttrSelectCheckout AttrSelectionMode = 1
	// AttrSelectCached reads in-tree `.gitattributes` from the index alone and
	// inspects index `builtin_objectmode`.
	AttrSelectCached AttrSelectionMode = 2
)

// Valid reports whether m is a defined [AttrSelectionMode].
func (m AttrSelectionMode) Valid() bool {
	return m <= AttrSelectCached
}

// String returns the canonical name of m.
func (m AttrSelectionMode) String() string {
	switch m {
	case AttrSelectDefault:
		return "default"
	case AttrSelectCheckout:
		return "checkout"
	case AttrSelectCached:
		return "cached"
	default:
		return fmt.Sprintf("AttrSelectionMode(%d)", uint8(m))
	}
}

// TreeResolver resolves a tree-ish revision specification (such as from an
// explicit attribute tree option, `GIT_ATTR_SOURCE`, or `attr.tree`) to an
// [object.Tree].
type TreeResolver interface {
	ResolveTree(ctx context.Context, spec string) (object.Tree, error)
}

// TreeResolverFunc adapts an ordinary function to [TreeResolver].
type TreeResolverFunc func(ctx context.Context, spec string) (object.Tree, error)

// ResolveTree implements [TreeResolver].
func (f TreeResolverFunc) ResolveTree(ctx context.Context, spec string) (object.Tree, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in TreeResolverFunc.ResolveTree is misuse")
	}
	if f == nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, &attr.UnavailableError{
			Source: spec,
			Detail: "nil TreeResolverFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, spec)
}

func invalidRuleProfileError(profile RuleProfile) error {
	return &config.ConversionError{
		Type:   "RuleProfile",
		Value:  profile.String(),
		Detail: "invalid rule profile",
	}
}

func invalidAttrSelectionModeError(mode AttrSelectionMode) error {
	return &config.ConversionError{
		Type:   "AttrSelectionMode",
		Value:  mode.String(),
		Detail: "invalid attribute selection mode",
	}
}

// ResolveUserExcludesPath resolves the user-level ignore file path from
// `core.excludesFile` in view or XDG/HOME defaults in envSnap under profile.
func ResolveUserExcludesPath(
	ctx context.Context,
	view *config.View,
	pctx config.PathContext,
	envSnap host.Environment,
	profile RuleProfile,
) (string, bool, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in ResolveUserExcludesPath is misuse")
	}
	return resolveUserRulePath(ctx, view, "excludesfile", "ignore", pctx, envSnap, profile)
}

// ResolveUserAttributesPath resolves the user-level attributes file path from
// `core.attributesFile` in view or XDG/HOME defaults in envSnap under profile.
func ResolveUserAttributesPath(
	ctx context.Context,
	view *config.View,
	pctx config.PathContext,
	envSnap host.Environment,
	profile RuleProfile,
) (string, bool, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in ResolveUserAttributesPath is misuse")
	}
	return resolveUserRulePath(ctx, view, "attributesfile", "attributes", pctx, envSnap, profile)
}

func resolveUserRulePath(
	ctx context.Context,
	view *config.View,
	coreKeyName string,
	xdgLeaf string,
	pctx config.PathContext,
	envSnap host.Environment,
	profile RuleProfile,
) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	if !profile.Valid() {
		return "", false, invalidRuleProfileError(profile)
	}
	if profile == ProfileIsolated {
		return "", false, nil
	}
	if view != nil {
		entry, ok, _, err := config.LookupEffectiveContext(ctx, *view, config.MustNewKey("core", "", coreKeyName), config.SelectAllValues())
		if err != nil {
			return "", false, err
		}
		if ok {
			resolved, present, pErr := entry.Path(ctx, pctx)
			if pErr != nil {
				return "", false, pErr
			}
			if !present || resolved == "" {
				return "", false, nil
			}
			return resolved, true, nil
		}
	}
	if xdg, ok := envSnap.LookupEnv("XDG_CONFIG_HOME"); ok && xdg != "" {
		return filepath.Join(xdg, "git", xdgLeaf), true, nil
	}
	if home, ok := envSnap.HomeDir(); ok && home != "" {
		return filepath.Join(home, ".config", "git", xdgLeaf), true, nil
	}
	return "", false, nil
}

// ResolveSystemAttributesPath resolves the system-level `etc/gitattributes`
// path from envSnap under profile, honoring `GIT_ATTR_NOSYSTEM`.
func ResolveSystemAttributesPath(envSnap host.Environment, profile RuleProfile) (string, bool, error) {
	if !profile.Valid() {
		return "", false, invalidRuleProfileError(profile)
	}
	if profile == ProfileIsolated {
		return "", false, nil
	}
	if rawNoSys, ok := envSnap.LookupEnv("GIT_ATTR_NOSYSTEM"); ok && rawNoSys != "" {
		entry := config.Entry{
			Key:   config.MustNewKey("env", "", "bool"),
			Value: rawNoSys,
			Origin: config.Origin{
				Kind: config.OriginKindValue,
				Name: "GIT_ATTR_NOSYSTEM",
			},
		}
		noSys, err := entry.Bool()
		if err != nil {
			return "", false, err
		}
		if noSys {
			return "", false, nil
		}
	}
	if prefix, ok := envSnap.PrefixDir(); ok && prefix != "" {
		if filepath.Base(prefix) == "etc" {
			return filepath.Join(prefix, "gitattributes"), true, nil
		}
		return filepath.Join(prefix, "etc", "gitattributes"), true, nil
	}
	if sysCfg := envSnap.SystemConfigPath(); sysCfg != "" {
		return filepath.Join(filepath.Dir(filepath.Clean(sysCfg)), "gitattributes"), true, nil
	}
	return "", false, nil
}

// ResolveDefaultAttrTree resolves the default attribute tree in exact
// precedence order: (1) explicitSpec when set, (2) `GIT_ATTR_SOURCE` when
// present in envSnap (including an empty string), and (3) `attr.tree` in view.
func ResolveDefaultAttrTree(
	ctx context.Context,
	explicitSpec opt.Val[string],
	envSnap host.Environment,
	view *config.View,
	resolver TreeResolver,
) (object.Tree, bool, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in ResolveDefaultAttrTree is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}

	var spec string
	var chosen bool
	var ignoreBadTree bool

	if exp, ok := explicitSpec.Get(); ok {
		spec = exp
		chosen = true
	} else if envSpec, ok := envSnap.LookupEnv("GIT_ATTR_SOURCE"); ok {
		spec = envSpec
		chosen = true
	} else if view != nil {
		entry, ok, _, err := config.LookupEffectiveContext(ctx, *view, config.MustNewKey("attr", "", "tree"), config.SelectAllValues())
		if err != nil {
			return nil, false, err
		}
		if ok {
			val, convErr := entry.StringValue()
			if convErr != nil {
				return nil, false, convErr
			}
			spec = val
			chosen = true
			ignoreBadTree = true
		}
	}

	if !chosen {
		return nil, false, nil
	}

	if spec == "" {
		if ignoreBadTree {
			return nil, false, nil
		}
		return nil, false, &attr.UnavailableError{
			Source: spec,
			Detail: "empty default attribute tree specification",
		}
	}
	if resolver == nil {
		if ignoreBadTree {
			return nil, false, nil
		}
		return nil, false, &attr.UnavailableError{
			Source: spec,
			Detail: "default attribute tree resolution requires a non-nil TreeResolver",
		}
	}

	treeObj, err := resolver.ResolveTree(ctx, spec)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return nil, false, ctxErr
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, false, err
		}
		if ignoreBadTree {
			return nil, false, nil
		}
		var unavail *attr.UnavailableError
		if errors.As(err, &unavail) && unavail != nil {
			cp := *unavail
			if cp.Source == "" {
				cp.Source = spec
			}
			return nil, false, &cp
		}
		return nil, false, &attr.UnavailableError{
			Source: spec,
			Detail: "failed to resolve default attribute tree",
			Err:    err,
		}
	}
	if treeObj == nil {
		if ignoreBadTree {
			return nil, false, nil
		}
		return nil, false, &attr.UnavailableError{
			Source: spec,
			Detail: "TreeResolver returned nil object.Tree",
		}
	}
	return treeObj, true, nil
}

// AttrAssemblyOptions configures [AssembleAttrRuleSet].
type AttrAssemblyOptions struct {
	Profile        RuleProfile
	Selection      AttrSelectionMode
	View           *config.View
	PathContext    config.PathContext
	Env            host.Environment
	DefaultTree    object.Tree
	ExplicitTree   opt.Val[string]
	TreeResolver   TreeResolver
	Workspace      worktree.Workspace
	Index          index.Reader
	Objects        object.Reader
	SubmoduleProbe attr.SubmoduleHEADProbe
	LocalSources   []attr.Source
	HostFiles      config.HostFileReader
	CacheSources   bool
}

// DefaultAttrAssemblyOptions returns baseline [AttrAssemblyOptions] using
// [ProfileIsolated] and [AttrSelectDefault].
func DefaultAttrAssemblyOptions() AttrAssemblyOptions {
	return AttrAssemblyOptions{}
}

// AssembleAttrRuleSet assembles an [*attr.RuleSet] from opts.
func AssembleAttrRuleSet(ctx context.Context, opts AttrAssemblyOptions) (*attr.RuleSet, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in AssembleAttrRuleSet is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !opts.Profile.Valid() {
		return nil, invalidRuleProfileError(opts.Profile)
	}
	if !opts.Selection.Valid() {
		return nil, invalidAttrSelectionModeError(opts.Selection)
	}

	caseFold, err := lookupIgnoreCase(ctx, opts.View)
	if err != nil {
		return nil, err
	}

	effEnv := opts.Env
	if opts.Profile == ProfileIsolated {
		effEnv = host.Environment{}
	}

	var defaultTree object.Tree
	var hasDefaultTree bool
	if opts.DefaultTree != nil {
		defaultTree = opts.DefaultTree
		hasDefaultTree = true
	} else {
		var err error
		defaultTree, hasDefaultTree, err = ResolveDefaultAttrTree(
			ctx,
			opts.ExplicitTree,
			effEnv,
			opts.View,
			opts.TreeResolver,
		)
		if err != nil {
			return nil, err
		}
	}

	var wsTree attr.TreeSource
	if opts.Workspace != nil {
		wsTree = attr.WorkspaceTreeSource(opts.Workspace)
	}
	var idxTree attr.TreeSource
	if opts.Index != nil {
		idxTree = attr.IndexTreeSource(opts.Index, opts.Objects)
	}

	var treeSrc attr.TreeSource
	switch {
	case opts.Selection == AttrSelectCached:
		treeSrc = idxTree
	case hasDefaultTree:
		treeSrc = attr.ObjectTreeSource(defaultTree, opts.Objects)
	case opts.Selection == AttrSelectCheckout:
		treeSrc = attr.FallbackTreeSource(idxTree, wsTree)
	default:
		treeSrc = attr.FallbackTreeSource(wsTree, idxTree)
	}

	var userSources []attr.Source
	var systemSources []attr.Source
	if opts.Profile == ProfileGit {
		pctx := opts.PathContext
		if pctx.PathExists == nil && opts.HostFiles != nil {
			hostFiles := opts.HostFiles
			pctx.PathExists = func(pCtx context.Context, p string) (bool, error) {
				_, found, rErr := hostFiles.ReadHostFile(pCtx, p)
				return found, rErr
			}
		}
		userPath, hasUser, uErr := resolveUserRulePath(ctx, opts.View, "attributesfile", "attributes", pctx, opts.Env, opts.Profile)
		if uErr != nil {
			return nil, uErr
		}
		if hasUser && opts.HostFiles != nil {
			userSources = append(userSources, hostAttrSource(attr.SourceUser, userPath, opts.HostFiles))
		}
		sysPath, hasSys, sErr := ResolveSystemAttributesPath(opts.Env, opts.Profile)
		if sErr != nil {
			return nil, sErr
		}
		if hasSys && opts.HostFiles != nil {
			systemSources = append(systemSources, hostAttrSource(attr.SourceSystem, sysPath, opts.HostFiles))
		}
	}

	modeDir := attr.ModeWorkingTree
	if opts.Selection == AttrSelectCheckout || opts.Selection == AttrSelectCached {
		modeDir = attr.ModeIndex
	}

	return attr.NewRuleSet(ctx, attr.Options{
		Tree:           treeSrc,
		LocalSources:   slices.Clone(opts.LocalSources),
		UserSources:    userSources,
		SystemSources:  systemSources,
		CaseFold:       caseFold,
		CacheSources:   opts.CacheSources,
		ModeDirection:  modeDir,
		Workspace:      opts.Workspace,
		Index:          opts.Index,
		SubmoduleProbe: opts.SubmoduleProbe,
	})
}

func hostAttrSource(kind attr.SourceKind, path string, reader config.HostFileReader) attr.Source {
	return attr.NewSource(kind, path, func(ctx context.Context) (attr.SourceData, error) {
		data, found, err := reader.ReadHostFile(ctx, path)
		if err != nil {
			return attr.SourceData{}, err
		}
		if !found {
			return attr.SourceData{Present: false}, nil
		}
		return attr.SourceData{
			Present: true,
			Data:    slices.Clone(data),
		}, nil
	})
}

// IgnoreAssemblyOptions configures [AssembleIgnoreMatcher].
type IgnoreAssemblyOptions struct {
	Profile         RuleProfile
	View            *config.View
	PathContext     config.PathContext
	Env             host.Environment
	Workspace       worktree.Workspace
	Index           index.Reader
	Objects         object.Reader
	HostFiles       config.HostFileReader
	InlineSources   []gitignore.InlineSource
	LocalSource     gitignore.Source
	ExternalEntries []gitignore.ExternalEntry
	CacheSources    bool
}

// DefaultIgnoreAssemblyOptions returns baseline [IgnoreAssemblyOptions] using
// [ProfileIsolated].
func DefaultIgnoreAssemblyOptions() IgnoreAssemblyOptions {
	return IgnoreAssemblyOptions{}
}

// AssembleIgnoreMatcher assembles a [*gitignore.Matcher] from opts, reading
// in-tree `.gitignore` files from Workspace first with skip-worktree Index
// fallback when both are supplied.
func AssembleIgnoreMatcher(ctx context.Context, opts IgnoreAssemblyOptions) (*gitignore.Matcher, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in AssembleIgnoreMatcher is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !opts.Profile.Valid() {
		return nil, invalidRuleProfileError(opts.Profile)
	}

	caseFold, err := lookupIgnoreCase(ctx, opts.View)
	if err != nil {
		return nil, err
	}

	var wsSrc gitignore.TreeSource
	if opts.Workspace != nil {
		wsSrc = gitignore.WorkspaceTreeSource(opts.Workspace)
	}
	var idxSkipSrc gitignore.TreeSource
	if opts.Index != nil {
		idxSkipSrc = gitignore.IndexSkipWorktreeSource(opts.Index, opts.Objects)
	}

	var treeSrc gitignore.TreeSource
	switch {
	case wsSrc != nil && idxSkipSrc != nil:
		treeSrc = gitignore.FallbackTreeSource(wsSrc, idxSkipSrc)
	case wsSrc != nil:
		treeSrc = wsSrc
	case idxSkipSrc != nil:
		treeSrc = idxSkipSrc
	}

	var userSrc gitignore.Source
	if opts.Profile == ProfileGit {
		pctx := opts.PathContext
		if pctx.PathExists == nil && opts.HostFiles != nil {
			hostFiles := opts.HostFiles
			pctx.PathExists = func(pCtx context.Context, p string) (bool, error) {
				_, found, rErr := hostFiles.ReadHostFile(pCtx, p)
				return found, rErr
			}
		}
		userPath, hasUser, uErr := resolveUserRulePath(ctx, opts.View, "excludesfile", "ignore", pctx, opts.Env, opts.Profile)
		if uErr != nil {
			return nil, uErr
		}
		if hasUser && opts.HostFiles != nil {
			userSrc = hostIgnoreSource(userPath, opts.HostFiles)
		}
	}

	var extSources []gitignore.Source
	if len(opts.ExternalEntries) > 0 {
		extSources = gitignore.ExpandExternalEntries(opts.ExternalEntries, userSrc, opts.LocalSource)
	} else {
		extSources = gitignore.ExpandExternalEntries([]gitignore.ExternalEntry{gitignore.StandardExcludes()}, userSrc, opts.LocalSource)
	}

	return gitignore.NewMatcher(ctx, gitignore.Options{
		Tree:            treeSrc,
		InlineSources:   slices.Clone(opts.InlineSources),
		ExternalSources: extSources,
		CaseFold:        caseFold,
		CacheSources:    opts.CacheSources,
	})
}

func hostIgnoreSource(path string, reader config.HostFileReader) gitignore.Source {
	return gitignore.NewSource(gitignore.SourceUser, path, func(ctx context.Context) (gitignore.SourceData, error) {
		data, found, err := reader.ReadHostFile(ctx, path)
		if err != nil {
			return gitignore.SourceData{}, err
		}
		if !found {
			return gitignore.SourceData{Present: false}, nil
		}
		cp := slices.Clone(data)
		return gitignore.SourceData{
			Present:    true,
			Data:       cp,
			ActualSize: int64(len(cp)),
		}, nil
	})
}

func lookupIgnoreCase(ctx context.Context, view *config.View) (bool, error) {
	if view == nil {
		return false, nil
	}
	entry, ok, _, err := config.LookupEffectiveContext(ctx, *view, config.MustNewKey("core", "", "ignorecase"), config.SelectAllValues())
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	return entry.Bool()
}
