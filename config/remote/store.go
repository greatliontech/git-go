package remote

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/file"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/config/settings"
	cfgstores "github.com/greatliontech/git-go/config/stores"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/transport"
)

// RepositoryConfigStoreOptions configures [NewRepositoryConfigStore] over a
// repository's `<CommonDir>/config`, optional `<GitDir>/config.worktree`,
// legacy `.git/remotes/` and `.git/branches/` files, optional base/extra
// [config.Source] layers, and optional template-directory fallbacks.
type RepositoryConfigStoreOptions struct {
	CommonDir          string
	GitDir             string
	RealHomeDir        string
	SourceLoader       config.SourceLoader
	Editor             config.Editor
	IncludeLoader      config.IncludeLoader
	IncludeAuthorizer  file.IncludeAuthorizer
	ConditionEvaluator config.ConditionEvaluator
	PathContext        config.PathContext
	HostFiles          config.HostFileReader
	LegacyTree         filetree.Reader
	BaseSources        []config.Source
	ExtraSources       []config.Source
	Edit               file.EditOptions
	EnvTemplateDir     string
	DefaultTemplateDir string
}

// DefaultRepositoryConfigStoreOptions returns zero-initialized
// [RepositoryConfigStoreOptions].
func DefaultRepositoryConfigStoreOptions() RepositoryConfigStoreOptions {
	return RepositoryConfigStoreOptions{}
}

// RepositoryConfigStore adapts `.gitconfig` files, legacy `.git/remotes/` and
// `.git/branches/` files, and [config.Source] layers to the consumer-owned
// configuration store contracts of `porcelain/remotesync` and `porcelain/clone`
// without importing `porcelain/*`.
type RepositoryConfigStore struct {
	opts RepositoryConfigStoreOptions
}

// NewRepositoryConfigStore constructs a [*RepositoryConfigStore].
func NewRepositoryConfigStore(opts RepositoryConfigStoreOptions) *RepositoryConfigStore {
	cloned := opts
	cloned.BaseSources = slices.Clone(opts.BaseSources)
	cloned.ExtraSources = slices.Clone(opts.ExtraSources)
	return &RepositoryConfigStore{opts: cloned}
}

// WithDirectories returns a [*RepositoryConfigStore] bound to commonDir and
// gitDir while inheriting s's `BaseSources`, `ExtraSources`, `PathContext`,
// `HostFiles`, include settings, and `Edit` options.
func (s *RepositoryConfigStore) WithDirectories(commonDir, gitDir string) *RepositoryConfigStore {
	var base RepositoryConfigStoreOptions
	if s != nil {
		base = s.opts
	}
	base.CommonDir = commonDir
	base.GitDir = cmp.Or(gitDir, commonDir)
	if commonDir != "" || gitDir != "" {
		base.SourceLoader = nil
		base.Editor = nil
	}
	return NewRepositoryConfigStore(base)
}

// WithBackend returns a [*RepositoryConfigStore] bound to loader and editor
// (clearing `CommonDir` and `GitDir`) while inheriting s's `BaseSources`,
// `ExtraSources`, `PathContext`, `HostFiles`, include settings, and `Edit`
// options.
func (s *RepositoryConfigStore) WithBackend(loader config.SourceLoader, editor config.Editor) *RepositoryConfigStore {
	var base RepositoryConfigStoreOptions
	if s != nil {
		base = s.opts
	}
	base.CommonDir = ""
	base.GitDir = ""
	base.SourceLoader = loader
	base.Editor = editor
	return NewRepositoryConfigStore(base)
}

// OpenCloneSession returns a [settings.CloneConfigSession] bound to commonDir
// and gitDir while preserving s's `BaseSources`, `ExtraSources`, and options,
// or returns s unchanged when s is configured with a custom `SourceLoader` or
// `Editor` backend.
func (s *RepositoryConfigStore) OpenCloneSession(commonDir, gitDir string) settings.CloneConfigSession {
	if s != nil && (s.customLoader() != nil || s.customEditor() != nil) {
		return s
	}
	return s.WithDirectories(commonDir, gitDir)
}

func (s *RepositoryConfigStore) checkReady(ctx context.Context, subject string) error {
	if ctx == nil {
		panic("config/remote: nil context.Context in " + subject + " is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil {
		return &object.CapabilityUnavailableError{
			Capability: "config/remote.RepositoryConfigStore",
			Subject:    subject,
		}
	}
	return nil
}

func (s *RepositoryConfigStore) commonDir() string {
	return cmp.Or(s.opts.CommonDir, s.opts.GitDir)
}

func (s *RepositoryConfigStore) gitDir() string {
	return cmp.Or(s.opts.GitDir, s.opts.CommonDir)
}

func (s *RepositoryConfigStore) commonConfigPathFor(commonDir string) string {
	if commonDir == "" {
		return ""
	}
	return filepath.Join(filepath.Clean(commonDir), "config")
}

func (s *RepositoryConfigStore) customLoader() config.SourceLoader {
	if s == nil {
		return nil
	}
	l := s.opts.SourceLoader
	if fn, ok := l.(config.SourceLoaderFunc); ok && fn == nil {
		return nil
	}
	return l
}

func (s *RepositoryConfigStore) customEditor() config.Editor {
	if s == nil {
		return nil
	}
	ed := s.opts.Editor
	if fn, ok := ed.(config.EditorFunc); ok && fn == nil {
		return nil
	}
	return ed
}

func (s *RepositoryConfigStore) includeAuthorizer(commonDir, gitDir string) file.IncludeAuthorizer {
	incAuth := s.opts.IncludeAuthorizer
	if fn, ok := incAuth.(file.IncludeAuthorizerFunc); ok && fn == nil {
		incAuth = nil
	}
	if incAuth == nil && (commonDir != "" || gitDir != "") {
		incAuth = file.AllowRepoDirs(cmp.Or(gitDir, commonDir), commonDir)
	}
	return incAuth
}

func (s *RepositoryConfigStore) hostFiles(commonDir, gitDir string) config.HostFileReader {
	if s != nil && s.opts.HostFiles != nil {
		return s.opts.HostFiles
	}
	if incAuth := s.includeAuthorizer(commonDir, gitDir); incAuth != nil {
		return file.NewHostFileReader(incAuth)
	}
	return nil
}

func (s *RepositoryConfigStore) pathEnv() host.Environment {
	if s == nil {
		return host.Environment{}
	}
	pctx := s.opts.PathContext
	return host.NewEnvironment(host.EnvironmentOptions{
		HomeDir:        pctx.Home,
		PrefixDir:      pctx.Prefix,
		LookupUserHome: pctx.UserHome,
		StatOptional:   pctx.PathExists,
	})
}

func (s *RepositoryConfigStore) expandSources(ctx context.Context, sources []config.Source, commonDir, gitDir string) (config.View, error) {
	return file.ExpandRepositorySources(ctx, sources, file.RepositoryExpandOptions{
		CommonDir:          commonDir,
		GitDir:             cmp.Or(gitDir, commonDir),
		RealHomeDir:        s.opts.RealHomeDir,
		IncludeLoader:      s.opts.IncludeLoader,
		IncludeAuthorizer:  s.includeAuthorizer(commonDir, gitDir),
		ConditionEvaluator: s.opts.ConditionEvaluator,
		PathContext:        s.opts.PathContext,
	})
}

func (s *RepositoryConfigStore) loadMergedView(ctx context.Context) (*config.View, *config.Source, error) {
	commonDir := s.commonDir()
	gitDir := cmp.Or(s.gitDir(), commonDir)
	loader := s.customLoader()
	commonCfg := s.commonConfigPathFor(commonDir)
	wtMode := file.WorktreeConfigAuto

	if loader == nil && commonCfg != "" {
		if f, fErr := gitdir.ReadRepositoryFormat(commonCfg); fErr == nil {
			if f.WorktreeConfig {
				wtMode = file.WorktreeConfigEnabled
			} else {
				wtMode = file.WorktreeConfigDisabled
			}
		} else {
			wtMode = file.WorktreeConfigDisabled
		}
	}

	loaded, err := file.LoadRepositorySources(ctx, file.RepositorySourceLoadOptions{
		CommonDir:      commonDir,
		GitDir:         gitDir,
		LocalPath:      commonCfg,
		SourceLoader:   loader,
		WorktreeConfig: wtMode,
		BaseSources:    s.opts.BaseSources,
		ExtraSources:   s.opts.ExtraSources,
	})
	if err != nil {
		if loader == nil && commonCfg == "" {
			// Preserve tolerance for malformed extensions.worktreeConfig in ExtraSources
			// when neither SourceLoader nor CommonDir is configured.
			loaded, err = file.LoadRepositorySources(ctx, file.RepositorySourceLoadOptions{
				CommonDir:      commonDir,
				GitDir:         gitDir,
				WorktreeConfig: file.WorktreeConfigDisabled,
				BaseSources:    s.opts.BaseSources,
				ExtraSources:   s.opts.ExtraSources,
			})
		}
		if err != nil {
			return nil, nil, err
		}
	}

	view, err := s.expandSources(ctx, loaded.Sources, commonDir, gitDir)
	if err != nil {
		return nil, nil, err
	}
	return &view, loaded.LocalSource, nil
}

func (s *RepositoryConfigStore) loadDirectLocalSource(ctx context.Context) (config.Source, bool, error) {
	if loader := s.customLoader(); loader != nil {
		return loader.LoadSource(ctx, config.ScopeLocal)
	}
	cfgPath := s.commonConfigPathFor(s.commonDir())
	if cfgPath == "" {
		return config.Source{}, false, nil
	}
	return file.Load(ctx, cfgPath, config.ScopeLocal, false)
}

func (s *RepositoryConfigStore) editLocalConfig(ctx context.Context, waitBound time.Duration, ops ...config.EditOp) error {
	if waitBound < 0 {
		return &config.InvalidEditError{Reason: fmt.Sprintf("negative lock wait bound %v", waitBound)}
	}
	for _, op := range ops {
		if err := config.ValidateEditOp(op); err != nil {
			return err
		}
	}
	if ed := s.customEditor(); ed != nil {
		if len(ops) == 0 {
			return nil
		}
		_, err := ed.Edit(ctx, config.ScopeLocal, ops...)
		return err
	}
	cfgPath := s.commonConfigPathFor(s.commonDir())
	if cfgPath == "" {
		return &object.CapabilityUnavailableError{
			Capability: "local-config-file",
			Subject:    "RepositoryConfigStore",
		}
	}
	if len(ops) == 0 {
		return nil
	}
	editOpts := s.opts.Edit
	editOpts.Scope = config.ScopeLocal
	editOpts.WaitBound = waitBound
	editOpts.CreateParents = true
	_, err := file.EditFile(ctx, cfgPath, editOpts, ops...)
	return err
}

func (s *RepositoryConfigStore) resolveRemoteOpts(format object.Format) ResolveOptions {
	ro := DefaultResolveOptions()
	ro.Format = cmp.Or(format, object.SHA1)
	ro.CommonDir = s.commonDir()
	ro.GitDir = s.gitDir()
	ro.LegacyTree = s.opts.LegacyTree
	ro.HasRepository = ro.CommonDir != "" || ro.GitDir != "" || ro.LegacyTree != nil || s.customLoader() != nil
	return ro
}

// ListRemotes enumerates all configured remotes in bytewise name order along
// with their rewritten fetch URLs, rewritten push URLs, partial-clone filter,
// and `skipFetchAll` flags.
func (s *RepositoryConfigStore) ListRemotes(
	ctx context.Context,
	format object.Format,
) ([]settings.RemoteSummary, error) {
	if err := s.checkReady(ctx, "RepositoryConfigStore.ListRemotes"); err != nil {
		return nil, err
	}
	view, _, err := s.loadMergedView(ctx)
	if err != nil {
		return nil, err
	}
	remotes, err := TranslateRemotes(ctx, view, s.resolveRemoteOpts(format))
	if err != nil {
		return nil, err
	}

	// Also include legacy `.git/remotes/*` and `.git/branches/*` files when not shadowed by config.
	byName := make(map[string]Config, len(remotes))
	for _, r := range remotes {
		byName[r.Name] = r
	}
	if s.opts.LegacyTree != nil {
		fmtUse := cmp.Or(format, object.SHA1)
		if ents, rErr := s.opts.LegacyTree.ReadDir(ctx, "remotes"); rErr == nil {
			for _, de := range ents {
				if de.Mode.IsDir() || byName[de.Name].Name != "" {
					continue
				}
				if rc, rErr2 := ResolveOperand(ctx, view, de.Name, s.resolveRemoteOpts(fmtUse)); rErr2 == nil && rc.Source == settings.OperandLegacyRemotesFile {
					byName[rc.Name] = rc
				}
			}
		}
		if ents, rErr := s.opts.LegacyTree.ReadDir(ctx, "branches"); rErr == nil {
			for _, de := range ents {
				if de.Mode.IsDir() || byName[de.Name].Name != "" {
					continue
				}
				if rc, rErr2 := ResolveOperand(ctx, view, de.Name, s.resolveRemoteOpts(fmtUse)); rErr2 == nil && rc.Source == settings.OperandLegacyBranchesFile {
					byName[rc.Name] = rc
				}
			}
		}
	} else if cDir := s.commonDir(); cDir != "" {
		fmtUse := cmp.Or(format, object.SHA1)
		if ents, rErr := os.ReadDir(filepath.Join(cDir, "remotes")); rErr == nil {
			for _, de := range ents {
				if de.IsDir() || byName[de.Name()].Name != "" {
					continue
				}
				if rc, rErr2 := ResolveOperand(ctx, view, de.Name(), s.resolveRemoteOpts(fmtUse)); rErr2 == nil && rc.Source == settings.OperandLegacyRemotesFile {
					byName[rc.Name] = rc
				}
			}
		}
		if ents, rErr := os.ReadDir(filepath.Join(cDir, "branches")); rErr == nil {
			for _, de := range ents {
				if de.IsDir() || byName[de.Name()].Name != "" {
					continue
				}
				if rc, rErr2 := ResolveOperand(ctx, view, de.Name(), s.resolveRemoteOpts(fmtUse)); rErr2 == nil && rc.Source == settings.OperandLegacyBranchesFile {
					byName[rc.Name] = rc
				}
			}
		}
	}

	names := slices.Collect(maps.Keys(byName))
	slices.Sort(names)
	summaries := make([]settings.RemoteSummary, 0, len(names))
	for _, name := range names {
		rc := byName[name]
		fURLs := make([]string, 0, len(rc.FetchURLs))
		for _, u := range rc.FetchURLs {
			fURLs = append(fURLs, u.Effective)
		}
		effPush := rc.EffectivePushURLs()
		pURLs := make([]string, 0, len(effPush))
		for _, u := range effPush {
			pURLs = append(pURLs, u.Effective)
		}
		var partialFilter string
		if rc.HasPartialCloneFilter {
			partialFilter = rc.PartialCloneFilter
		}
		summaries = append(summaries, settings.RemoteSummary{
			Name:               name,
			FetchURLs:          fURLs,
			PushURLs:           pURLs,
			PartialCloneFilter: partialFilter,
			SkipFetchAll:       rc.SkipFetchAll,
		})
	}
	return summaries, nil
}

// HasConfiguredRemote reports whether name is configured in repository
// configuration or as a legacy `.git/remotes/<name>` or `.git/branches/<name>`
// file.
func (s *RepositoryConfigStore) HasConfiguredRemote(
	ctx context.Context,
	name string,
	format object.Format,
) (exists bool, isLegacyFile bool, err error) {
	if err := s.checkReady(ctx, "RepositoryConfigStore.HasConfiguredRemote"); err != nil {
		return false, false, err
	}
	if name == "" {
		return false, false, nil
	}
	view, _, err := s.loadMergedView(ctx)
	if err != nil {
		return false, false, err
	}
	remotes, err := TranslateRemotes(ctx, view, s.resolveRemoteOpts(format))
	if err != nil {
		return false, false, err
	}
	for _, r := range remotes {
		if r.Name == name {
			return true, false, nil
		}
	}
	if !strings.ContainsAny(name, "/\\") && name != "." && name != ".." {
		if s.opts.LegacyTree != nil {
			if fi, stErr := s.opts.LegacyTree.Lstat(ctx, "remotes/"+name); stErr == nil && fi.Mode.IsRegular() {
				return true, true, nil
			}
			if fi, stErr := s.opts.LegacyTree.Lstat(ctx, "branches/"+name); stErr == nil && fi.Mode.IsRegular() {
				return true, true, nil
			}
		} else if cDir := s.commonDir(); cDir != "" {
			if fi, stErr := os.Stat(filepath.Join(cDir, "remotes", name)); stErr == nil && fi.Mode().IsRegular() {
				return true, true, nil
			}
			if fi, stErr := os.Stat(filepath.Join(cDir, "branches", name)); stErr == nil && fi.Mode().IsRegular() {
				return true, true, nil
			}
		}
	}
	return false, false, nil
}

// LookupRemoteGroup resolves `remotes.<group>` into its whitespace-separated
// remote names in configuration order.
func (s *RepositoryConfigStore) LookupRemoteGroup(
	ctx context.Context,
	group string,
) (members []string, exists bool, err error) {
	if err := s.checkReady(ctx, "RepositoryConfigStore.LookupRemoteGroup"); err != nil {
		return nil, false, err
	}
	if group == "" {
		return nil, false, nil
	}
	view, _, err := s.loadMergedView(ctx)
	if err != nil {
		return nil, false, err
	}
	entries, _ := view.Entries()
	for _, ent := range entries {
		if ent.Key.Section() == "remotes" && !ent.Key.HasSubsection() && ent.Key.Name() == strings.ToLower(group) {
			val, vErr := ent.StringValue()
			if vErr != nil {
				return nil, false, wrapConversionErr(ent.Key.String(), ent.Value, ent.Origin, vErr.Error(), vErr)
			}
			exists = true
			members = append(members, strings.Fields(val)...)
		}
	}
	return members, exists, nil
}

// SelectDefaultRemote selects the default fetch or push remote name for
// currentBranch.
func (s *RepositoryConfigStore) SelectDefaultRemote(
	ctx context.Context,
	currentBranch string,
	forPush bool,
) (string, error) {
	if err := s.checkReady(ctx, "RepositoryConfigStore.SelectDefaultRemote"); err != nil {
		return "", err
	}
	view, _, err := s.loadMergedView(ctx)
	if err != nil {
		return "", err
	}
	selOpts := DefaultSelectRemoteOptions()
	selOpts.ForPush = forPush
	if currentBranch != "" {
		selOpts.CurrentBranch = strings.TrimPrefix(currentBranch, "refs/heads/")
	}
	return SelectRemoteName(view, selOpts)
}

// ResolveOperand resolves a remote name, legacy file, or raw URL into a
// [settings.ResolvedRemoteOperand].
func (s *RepositoryConfigStore) ResolveOperand(
	ctx context.Context,
	operand string,
	format object.Format,
) (settings.ResolvedRemoteOperand, error) {
	if err := s.checkReady(ctx, "RepositoryConfigStore.ResolveOperand"); err != nil {
		return settings.ResolvedRemoteOperand{}, err
	}
	view, _, err := s.loadMergedView(ctx)
	if err != nil {
		return settings.ResolvedRemoteOperand{}, err
	}
	rc, err := ResolveOperand(ctx, view, operand, s.resolveRemoteOpts(format))
	if err != nil {
		return settings.ResolvedRemoteOperand{}, err
	}
	var out settings.ResolvedRemoteOperand
	out.Name = rc.Name
	out.SourceKind = rc.Source
	for _, u := range rc.FetchURLs {
		out.RawFetchURLs = append(out.RawFetchURLs, u.Raw)
		out.EffectiveFetchURLs = append(out.EffectiveFetchURLs, rc.EffectiveAddressForCarrier(u))
		if out.URLOrigin.Kind == "" && u.URLOrigin.Kind != "" {
			out.URLOrigin = u.URLOrigin
		}
	}
	for _, u := range rc.EffectivePushURLs() {
		out.EffectivePushURLs = append(out.EffectivePushURLs, rc.EffectiveAddressForCarrier(u))
	}
	out.FetchSpecs = slices.Clone(rc.FetchSpecs)
	out.PushSpecs = slices.Clone(rc.PushSpecs)
	out.TagMode = rc.TagMode
	out.HasTagMode = rc.HasTagMode
	out.Prune = rc.Prune
	out.HasPrune = rc.HasPrune
	out.PruneTags = rc.PruneTags
	out.HasPruneTags = rc.HasPruneTags
	out.Mirror = rc.Mirror
	out.Promisor = rc.Promisor
	out.PartialFilter = rc.PartialCloneFilter
	out.FollowRemoteHead = rc.FollowRemoteHEAD.Mode
	out.FollowWarnBranch = rc.FollowRemoteHEAD.WarnExemptedBranch
	out.HasFollowRemoteHead = rc.HasFollowRemoteHEAD
	out.ServerOptions = slices.Clone(rc.ServerOptions)
	return out, nil
}

// ResolveFetchTransferConfig translates repository-level wire-transfer fetch
// settings (`fetch.negotiationAlgorithm`, `fetch.negotiationTip`,
// `fetch.unpackLimit`, `transfer.unpackLimit`, `fetch.showForcedUpdates`,
// `fetch.fsckObjects`, `transfer.fsckObjects`, `fetch.fsck.*`, and
// `serverOption`).
func (s *RepositoryConfigStore) ResolveFetchTransferConfig(
	ctx context.Context,
	format object.Format,
	events transport.EventSink,
) (settings.FetchTransferConfigSnapshot, error) {
	if err := s.checkReady(ctx, "RepositoryConfigStore.ResolveFetchTransferConfig"); err != nil {
		return settings.FetchTransferConfigSnapshot{}, err
	}
	view, _, err := s.loadMergedView(ctx)
	if err != nil {
		return settings.FetchTransferConfigSnapshot{}, err
	}
	tf, err := TranslateFetchSettings(ctx, view, s.pathEnv(), nil, FetchRequestOverrides{
		HostFiles: s.hostFiles(s.commonDir(), s.gitDir()),
	}, cmp.Or(format, object.SHA1), events)
	if err != nil {
		return settings.FetchTransferConfigSnapshot{}, err
	}
	return settings.FetchTransferConfigSnapshot{
		Negotiation:         tf.Negotiation,
		ServerOptions:       slices.Clone(tf.ServerOptions),
		NegotiationRestrict: slices.Clone(tf.NegotiationRestrict),
		NegotiationInclude:  slices.Clone(tf.NegotiationInclude),
		KeepPack:            tf.KeepPack,
		UnpackLimit:         tf.UnpackLimit,
		ShowForcedUpdates:   tf.ShowForcedUpdates,
		EnableObjectCheck:   tf.EnableObjectCheck,
		ObjectCheck:         tf.ObjectCheck,
	}, nil
}

// ResolveFetchConfig translates repository-level `fetch.*`,
// `submodule.recurse`, `transfer.bundleURI`, `promisor.*`, and maintenance
// refetch flags.
func (s *RepositoryConfigStore) ResolveFetchConfig(
	ctx context.Context,
	format object.Format,
	events transport.EventSink,
) (settings.FetchConfigSnapshot, error) {
	if err := s.checkReady(ctx, "RepositoryConfigStore.ResolveFetchConfig"); err != nil {
		return settings.FetchConfigSnapshot{}, err
	}
	view, _, err := s.loadMergedView(ctx)
	if err != nil {
		return settings.FetchConfigSnapshot{}, err
	}
	tf, err := TranslateFetchSettings(ctx, view, s.pathEnv(), nil, FetchRequestOverrides{
		HostFiles: s.hostFiles(s.commonDir(), s.gitDir()),
	}, cmp.Or(format, object.SHA1), events)
	if err != nil {
		return settings.FetchConfigSnapshot{}, err
	}
	var out settings.FetchConfigSnapshot
	out.Prune = tf.Prune
	out.PruneTags = tf.PruneTags
	out.BundleURIEnabled = tf.AdvertiseBundleURI
	out.ConfiguredBundleURI = tf.ConfiguredBundleURI
	out.SavedBundleToken = tf.SavedBundleCreationToken
	out.HasSavedBundleToken = tf.HasSavedBundleCreationToken

	promSettings, err := TranslatePromisorSettings(ctx, view, cmp.Or(format, object.SHA1), events)
	if err != nil {
		return settings.FetchConfigSnapshot{}, err
	}
	out.PromisorAccept = promSettings.AcceptOptions
	out.ConfiguredPromisors = promSettings.ConfiguredRemotes

	var subRecurse bool
	var hasSubRecurse bool
	entries, _ := view.Entries()
	for _, entry := range entries {
		sec := entry.Key.Section()
		sub := entry.Key.Subsection()
		hasSub := entry.Key.HasSubsection()
		name := entry.Key.Name()
		keyStr := entry.Key.String()

		switch {
		case sec == "fetch" && !hasSub && name == "all":
			b, bErr := entry.Bool()
			if bErr != nil {
				return settings.FetchConfigSnapshot{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
			}
			out.FetchAll = b
		case sec == "fetch" && !hasSub && name == "parallel":
			n, iErr := entry.Int()
			if iErr != nil || n < 0 {
				return settings.FetchConfigSnapshot{}, &InvalidConfigError{
					Key:    keyStr,
					Value:  entry.Value,
					Origin: entry.Origin,
					Reason: fmt.Sprintf("invalid non-negative integer for fetch.parallel: %q", entry.Value),
					Cause:  iErr,
				}
			}
			out.Parallel = n
			out.HasParallel = true
		case sec == "fetch" && !hasSub && name == "prune":
			out.HasPrune = true
		case sec == "fetch" && !hasSub && name == "prunetags":
			out.HasPruneTags = true
		case sec == "fetch" && !hasSub && name == "writecommitgraph":
			b, bErr := entry.Bool()
			if bErr != nil {
				return settings.FetchConfigSnapshot{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
			}
			out.WriteCommitGraph = b
		case sec == "fetch" && !hasSub && name == "recursesubmodules":
			m, ok := submodule.ParseFetchRecurseMode(entry.Value, entry.Valueless)
			if !ok {
				return settings.FetchConfigSnapshot{}, &InvalidConfigError{
					Key:    keyStr,
					Value:  entry.Value,
					Origin: entry.Origin,
					Reason: fmt.Sprintf("invalid fetch.recurseSubmodules %q", entry.Value),
				}
			}
			switch m {
			case submodule.FetchRecurseOff:
				out.RecurseSubmodules = settings.FetchRecurseOff
			case submodule.FetchRecurseOnDemand:
				out.RecurseSubmodules = settings.FetchRecurseOnDemand
			case submodule.FetchRecurseOn:
				out.RecurseSubmodules = settings.FetchRecurseOn
			}
			out.HasRecurseSubmodules = true
		case sec == "submodule" && !hasSub && name == "recurse":
			b, bErr := entry.Bool()
			if bErr != nil {
				return settings.FetchConfigSnapshot{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
			}
			subRecurse = b
			hasSubRecurse = true
		case sec == "gc" && !hasSub && name == "autopacklimit":
			if n, iErr := entry.Int(); iErr == nil {
				out.GCAutoPackLimitZero = (n == 0)
			}
		case sec == "maintenance" && hasSub && sub == "incremental-repack" && name == "auto":
			if n, iErr := entry.Int(); iErr == nil {
				out.MaintIncrRepackZero = (n == 0)
			} else if b, bErr := entry.Bool(); bErr == nil && !b {
				out.MaintIncrRepackZero = true
			}
		}
	}

	if !out.HasRecurseSubmodules && hasSubRecurse {
		if subRecurse {
			out.RecurseSubmodules = settings.FetchRecurseOn
		} else {
			out.RecurseSubmodules = settings.FetchRecurseOff
		}
		out.HasRecurseSubmodules = true
	}
	return out, nil
}

// ResolvePullConfig resolves `pull.rebase`, `branch.<B>.rebase`, `pull.ff`,
// `merge.ff`, `branch.<B>.mergeOptions`, `pull.autostash`, `merge.autoStash`,
// `rebase.autoStash`, `pull.twohead`, `pull.octopus`, `merge.log`, and
// `merge.verifySignatures`.
func (s *RepositoryConfigStore) ResolvePullConfig(
	ctx context.Context,
	currentBranchShort string,
) (settings.PullConfigSnapshot, error) {
	if err := s.checkReady(ctx, "RepositoryConfigStore.ResolvePullConfig"); err != nil {
		return settings.PullConfigSnapshot{}, err
	}
	view, _, err := s.loadMergedView(ctx)
	if err != nil {
		return settings.PullConfigSnapshot{}, err
	}

	var (
		out             settings.PullConfigSnapshot
		pullRebase      settings.PullRebaseMode
		hasPullRebase   bool
		brRebase        settings.PullRebaseMode
		hasBrRebase     bool
		pullFF          settings.FastForwardMode
		hasPullFF       bool
		mergeFF         settings.FastForwardMode
		hasMergeFF      bool
		brFF            settings.FastForwardMode
		hasBrFF         bool
		brAutostash     bool
		hasBrAutostash  bool
		brLog           int
		hasBrLog        bool
		brVerifySig     bool
		hasBrVerifySig  bool
		seenPullTwohead bool
	)

	entries, _ := view.Entries()
	for _, entry := range entries {
		sec := entry.Key.Section()
		sub := entry.Key.Subsection()
		hasSub := entry.Key.HasSubsection()
		name := entry.Key.Name()
		keyStr := entry.Key.String()

		switch {
		case sec == "pull" && !hasSub:
			switch name {
			case "rebase":
				m, mErr := parsePullRebaseValue(entry)
				if mErr != nil {
					return settings.PullConfigSnapshot{}, mErr
				}
				pullRebase = m
				hasPullRebase = true
			case "ff":
				m, mErr := parseFFValue(entry)
				if mErr != nil {
					return settings.PullConfigSnapshot{}, mErr
				}
				pullFF = m
				hasPullFF = true
			case "autostash":
				b, bErr := entry.Bool()
				if bErr != nil {
					return settings.PullConfigSnapshot{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
				}
				out.Autostash = b
				out.HasAutostash = true
			case "twohead":
				v, sErr := entry.StringValue()
				if sErr != nil {
					return settings.PullConfigSnapshot{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, sErr.Error(), sErr)
				}
				out.TwoheadStrategies = strings.Fields(v)
				if !seenPullTwohead {
					seenPullTwohead = true
					first := v
					if sp := strings.IndexByte(first, ' '); sp >= 0 {
						first = first[:sp]
					}
					first = strings.TrimSpace(first)
					if first != "" {
						out.SequenceTwoheadStrategy = first
					}
				}
			case "octopus":
				v, sErr := entry.StringValue()
				if sErr != nil {
					return settings.PullConfigSnapshot{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, sErr.Error(), sErr)
				}
				out.OctopusStrategies = strings.Fields(v)
			}

		case sec == "branch" && hasSub && currentBranchShort != "" && sub == currentBranchShort:
			switch name {
			case "rebase":
				m, mErr := parsePullRebaseValue(entry)
				if mErr != nil {
					return settings.PullConfigSnapshot{}, mErr
				}
				brRebase = m
				hasBrRebase = true
			case "mergeoptions":
				v, sErr := entry.StringValue()
				if sErr != nil {
					return settings.PullConfigSnapshot{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, sErr.Error(), sErr)
				}
				tokens, spErr := repo.SplitBranchMergeOptions(v)
				if spErr != nil {
					return settings.PullConfigSnapshot{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, spErr.Error(), spErr)
				}
				// Each occurrence of `branch.<B>.mergeOptions` resets prior `mergeOptions` state on that branch.
				brFF, hasBrFF = 0, false
				brAutostash, hasBrAutostash = false, false
				brLog, hasBrLog = 0, false
				brVerifySig, hasBrVerifySig = false, false
				out.Squash, out.HasSquash = false, false
				out.Commit, out.HasCommit = false, false
				out.AllowUnrelated = false
				out.Signoff, out.HasSignoff = false, false
				out.NoVerify, out.HasNoVerify = false, false
				out.BranchStrategies = nil
				out.BranchStrategyOptions = nil
				for i := 0; i < len(tokens); i++ {
					tok := tokens[i]
					switch {
					case tok == "--ff":
						brFF, hasBrFF = settings.FFAllow, true
					case tok == "--no-ff":
						brFF, hasBrFF = settings.FFNo, true
					case tok == "--ff-only":
						brFF, hasBrFF = settings.FFOnly, true
					case tok == "--squash":
						out.Squash, out.HasSquash = true, true
					case tok == "--no-squash":
						out.Squash, out.HasSquash = false, true
					case tok == "--commit":
						out.Commit, out.HasCommit = true, true
					case tok == "--no-commit", tok == "-n":
						out.Commit, out.HasCommit = false, true
					case tok == "--log":
						brLog, hasBrLog = 20, true
					case tok == "--no-log":
						brLog, hasBrLog = 0, true
					case strings.HasPrefix(tok, "--log="):
						n, aErr := strconv.Atoi(strings.TrimPrefix(tok, "--log="))
						if aErr != nil || n < 0 {
							return settings.PullConfigSnapshot{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, fmt.Sprintf("invalid %q in %s", tok, keyStr), aErr)
						}
						brLog, hasBrLog = n, true
					case tok == "--verify-signatures":
						brVerifySig, hasBrVerifySig = true, true
					case tok == "--no-verify-signatures":
						brVerifySig, hasBrVerifySig = false, true
					case tok == "--allow-unrelated-histories":
						out.AllowUnrelated = true
					case tok == "--no-allow-unrelated-histories":
						out.AllowUnrelated = false
					case tok == "--autostash":
						brAutostash, hasBrAutostash = true, true
					case tok == "--no-autostash":
						brAutostash, hasBrAutostash = false, true
					case tok == "--signoff":
						out.Signoff, out.HasSignoff = true, true
					case tok == "--no-signoff":
						out.Signoff, out.HasSignoff = false, true
					case tok == "--no-verify":
						out.NoVerify, out.HasNoVerify = true, true
					case tok == "--verify":
						out.NoVerify, out.HasNoVerify = false, true
					case tok == "-X" || tok == "--strategy-option":
						if i+1 >= len(tokens) {
							return settings.PullConfigSnapshot{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, fmt.Sprintf("option %q requires a value", tok), nil)
						}
						i++
						out.BranchStrategyOptions = append(out.BranchStrategyOptions, tokens[i])
					case strings.HasPrefix(tok, "-X"):
						out.BranchStrategyOptions = append(out.BranchStrategyOptions, strings.TrimPrefix(tok, "-X"))
					case strings.HasPrefix(tok, "--strategy-option="):
						out.BranchStrategyOptions = append(out.BranchStrategyOptions, strings.TrimPrefix(tok, "--strategy-option="))
					case tok == "-s" || tok == "--strategy":
						if i+1 >= len(tokens) {
							return settings.PullConfigSnapshot{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, fmt.Sprintf("option %q requires a value", tok), nil)
						}
						i++
						out.BranchStrategies = append(out.BranchStrategies, tokens[i])
					case strings.HasPrefix(tok, "-s") && !strings.HasPrefix(tok, "--"):
						out.BranchStrategies = append(out.BranchStrategies, strings.TrimPrefix(tok, "-s"))
					case strings.HasPrefix(tok, "--strategy="):
						out.BranchStrategies = append(out.BranchStrategies, strings.TrimPrefix(tok, "--strategy="))
					default:
						return settings.PullConfigSnapshot{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, fmt.Sprintf("unknown option %q in %s", tok, keyStr), nil)
					}
				}
			}

		case sec == "merge" && !hasSub:
			switch name {
			case "ff":
				m, mErr := parseFFValue(entry)
				if mErr != nil {
					return settings.PullConfigSnapshot{}, mErr
				}
				mergeFF = m
				hasMergeFF = true
			case "autostash":
				b, bErr := entry.Bool()
				if bErr != nil {
					return settings.PullConfigSnapshot{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
				}
				out.MergeAutostash = b
			case "log":
				if entry.Valueless {
					out.LogCount = 20
				} else if b, bErr := entry.Bool(); bErr == nil {
					if b {
						out.LogCount = 20
					} else {
						out.LogCount = 0
					}
				} else if n, iErr := entry.Int(); iErr == nil && n >= 0 {
					out.LogCount = n
				} else {
					return settings.PullConfigSnapshot{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, "invalid merge.log", cmp.Or(bErr, iErr))
				}
			case "verifysignatures":
				b, bErr := entry.Bool()
				if bErr != nil {
					return settings.PullConfigSnapshot{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
				}
				out.VerifySignatures = b
			}

		case sec == "rebase" && !hasSub && name == "autostash":
			b, bErr := entry.Bool()
			if bErr != nil {
				return settings.PullConfigSnapshot{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
			}
			out.RebaseAutostash = b

		case sec == "submodule" && !hasSub && name == "recurse":
			b, bErr := entry.Bool()
			if bErr != nil {
				return settings.PullConfigSnapshot{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
			}
			out.RecurseSubmodules = b
		}
	}

	if hasBrRebase {
		out.RebaseMode = brRebase
		out.HasRebaseMode = true
	} else if hasPullRebase {
		out.RebaseMode = pullRebase
		out.HasRebaseMode = true
	}
	if hasPullFF {
		out.PullFastForward = pullFF
		out.HasPullFastForward = true
	}
	if hasBrFF {
		out.MergeFastForward = brFF
		out.HasMergeFastForward = true
	} else if hasMergeFF {
		out.MergeFastForward = mergeFF
		out.HasMergeFastForward = true
	}
	if hasBrAutostash {
		out.MergeAutostash = brAutostash
	}
	if hasBrLog {
		out.LogCount = brLog
	}
	if hasBrVerifySig {
		out.VerifySignatures = brVerifySig
	}
	return out, nil
}

func parsePullRebaseValue(entry config.Entry) (settings.PullRebaseMode, error) {
	m, ok := settings.ParsePullRebaseMode(entry.Value, entry.Valueless)
	if !ok {
		return 0, &InvalidConfigError{
			Key:    entry.Key.String(),
			Value:  entry.Value,
			Origin: entry.Origin,
			Reason: fmt.Sprintf("invalid pull.rebase value %q", entry.Value),
		}
	}
	return m, nil
}

func parseFFValue(entry config.Entry) (settings.FastForwardMode, error) {
	if !entry.Valueless && strings.EqualFold(strings.TrimSpace(entry.Value), "only") {
		return settings.FFOnly, nil
	}
	b, err := entry.Bool()
	if err != nil {
		return 0, &InvalidConfigError{
			Key:    entry.Key.String(),
			Value:  entry.Value,
			Origin: entry.Origin,
			Reason: fmt.Sprintf("invalid fast-forward value %q", entry.Value),
			Cause:  err,
		}
	}
	if b {
		return settings.FFAllow, nil
	}
	return settings.FFNo, nil
}

// ResolvePushConfig translates `push.*` and `submodule.recurse` for remoteName.
func (s *RepositoryConfigStore) ResolvePushConfig(
	ctx context.Context,
	remoteName string,
	format object.Format,
) (settings.PushConfigSnapshot, error) {
	if err := s.checkReady(ctx, "RepositoryConfigStore.ResolvePushConfig"); err != nil {
		return settings.PushConfigSnapshot{}, err
	}
	view, _, err := s.loadMergedView(ctx)
	if err != nil {
		return settings.PushConfigSnapshot{}, err
	}
	var remPtr *Config
	if remoteName != "" {
		if rc, rErr := ResolveOperand(ctx, view, remoteName, s.resolveRemoteOpts(format)); rErr == nil {
			remPtr = &rc
		}
	}
	tp, err := TranslatePushSettings(ctx, view, remPtr, PushRequestOverrides{})
	if err != nil {
		return settings.PushConfigSnapshot{}, err
	}
	var signMode transport.PushCertSignMode
	switch tp.SignMode {
	case PushSignTrue:
		signMode = transport.PushSignRequired
	case PushSignIfAsked:
		signMode = transport.PushSignIfAsked
	default:
		signMode = transport.PushSignDisabled
	}
	return settings.PushConfigSnapshot{
		PushDefault:         tp.PushDefault,
		FollowTags:          tp.FollowTags,
		SignMode:            signMode,
		PushOptions:         slices.Clone(tp.PushOptions),
		ForceIfIncludes:     tp.ForceIfIncludes,
		UseBitmaps:          tp.UseBitmaps,
		RecurseSubmodules:   tp.SubmoduleMode,
		Negotiate:           tp.Negotiate,
		NegotiationRestrict: slices.Clone(tp.NegotiationRestrict),
		NegotiationInclude:  slices.Clone(tp.NegotiationInclude),
		AutoSetupRemote:     tp.AutoSetupRemote,
	}, nil
}

// ResolveBranchTracking reads per-branch `remote`, `pushRemote`, `merge`, and
// `rebase` configuration together with `remote.pushDefault` and its winning
// scope.
func (s *RepositoryConfigStore) ResolveBranchTracking(
	ctx context.Context,
) (settings.BranchTrackingMapSnapshot, error) {
	if err := s.checkReady(ctx, "RepositoryConfigStore.ResolveBranchTracking"); err != nil {
		return settings.BranchTrackingMapSnapshot{}, err
	}
	view, _, err := s.loadMergedView(ctx)
	if err != nil {
		return settings.BranchTrackingMapSnapshot{}, err
	}
	out := settings.BranchTrackingMapSnapshot{
		BranchRemote:     make(map[string]string),
		BranchPushRemote: make(map[string]string),
		BranchMerge:      make(map[string][]reference.Name),
		BranchRebase:     make(map[string]settings.PullRebaseMode),
	}

	entries, _ := view.Entries()
	for _, entry := range entries {
		sec := entry.Key.Section()
		sub := entry.Key.Subsection()
		hasSub := entry.Key.HasSubsection()
		name := entry.Key.Name()

		if sec == "branch" && hasSub && sub != "" {
			switch name {
			case "remote":
				if v, sErr := entry.StringValue(); sErr == nil {
					out.BranchRemote[sub] = v
				}
			case "pushremote":
				if v, sErr := entry.StringValue(); sErr == nil {
					out.BranchPushRemote[sub] = v
				}
			case "merge":
				if v, sErr := entry.StringValue(); sErr == nil {
					if v == "" {
						out.BranchMerge[sub] = nil
					} else if mName, nErr := reference.NewName(v); nErr == nil {
						out.BranchMerge[sub] = append(out.BranchMerge[sub], mName)
					}
				}
			case "rebase":
				if m, mErr := parsePullRebaseValue(entry); mErr == nil {
					out.BranchRebase[sub] = m
				} else {
					delete(out.BranchRebase, sub)
				}
			}
		} else if sec == "remote" && !hasSub && name == "pushdefault" {
			if v, sErr := entry.StringValue(); sErr == nil {
				out.PushDefaultRemote = v
				out.PushDefaultScope = entry.Origin.Scope
			}
		}
	}
	return out, nil
}

// ReadRawRemoteURLs returns the raw un-rewritten `remote.<name>.url` (or
// `remote.<name>.pushurl` when pushMode is true) entries directly from the
// repository's local configuration file.
func (s *RepositoryConfigStore) ReadRawRemoteURLs(
	ctx context.Context,
	remoteName string,
	pushMode bool,
) ([]string, error) {
	if err := s.checkReady(ctx, "RepositoryConfigStore.ReadRawRemoteURLs"); err != nil {
		return nil, err
	}
	localSrc, ok, err := s.loadDirectLocalSource(ctx)
	if err != nil || !ok {
		return nil, err
	}
	wantKey := "url"
	if pushMode {
		wantKey = "pushurl"
	}
	var out []string
	for _, ent := range localSrc.Entries {
		if ent.Key.Section() == "remote" && ent.Key.HasSubsection() && ent.Key.Subsection() == remoteName && ent.Key.Name() == wantKey {
			v, sErr := ent.StringValue()
			if sErr != nil {
				return nil, wrapConversionErr(ent.Key.String(), ent.Value, ent.Origin, sErr.Error(), sErr)
			}
			out = append(out, v)
		}
	}
	return out, nil
}

// WriteRawRemoteURLs atomically updates `remote.<RemoteName>.url` or
// `remote.<RemoteName>.pushurl` in the repository's local configuration file.
func (s *RepositoryConfigStore) WriteRawRemoteURLs(
	ctx context.Context,
	req settings.WriteRemoteURLsRequest,
) error {
	if err := s.checkReady(ctx, "RepositoryConfigStore.WriteRawRemoteURLs"); err != nil {
		return err
	}
	keyName := "url"
	if req.PushMode {
		keyName = "pushurl"
	}
	k, err := config.NewKey("remote", req.RemoteName, keyName)
	if err != nil {
		return err
	}
	var ops []config.EditOp
	if req.ReplaceAll {
		localSrc, ok, lErr := s.loadDirectLocalSource(ctx)
		if lErr != nil {
			return lErr
		}
		hasExisting := false
		if ok {
			for _, ent := range localSrc.Entries {
				if ent.Key == k {
					hasExisting = true
					break
				}
			}
		}
		if hasExisting {
			ops = append(ops, config.EditOp{
				Kind:     config.EditUnsetAll,
				Key:      k,
				Selector: config.SelectAllValues(),
			})
		}
	}
	for _, u := range req.URLs {
		ops = append(ops, config.EditOp{
			Kind:  config.EditAdd,
			Key:   k,
			Value: u,
		})
	}
	return s.editLocalConfig(ctx, req.WaitBound, ops...)
}

// AddRemoteConfig atomically writes `[remote "<Name>"]` configuration entries.
func (s *RepositoryConfigStore) AddRemoteConfig(
	ctx context.Context,
	req settings.AddRemoteConfigRequest,
) error {
	if err := s.checkReady(ctx, "RepositoryConfigStore.AddRemoteConfig"); err != nil {
		return err
	}
	urlKey, err := config.NewKey("remote", req.Name, "url")
	if err != nil {
		return err
	}
	ops := []config.EditOp{
		{Kind: config.EditAdd, Key: urlKey, Value: req.URL},
	}
	if len(req.FetchSpecs) > 0 {
		fKey, kErr := config.NewKey("remote", req.Name, "fetch")
		if kErr != nil {
			return kErr
		}
		for _, sp := range req.FetchSpecs {
			ops = append(ops, config.EditOp{Kind: config.EditAdd, Key: fKey, Value: sp.String()})
		}
	}
	if req.PushMirror {
		mKey, kErr := config.NewKey("remote", req.Name, "mirror")
		if kErr != nil {
			return kErr
		}
		ops = append(ops, config.EditOp{Kind: config.EditReplaceAll, Key: mKey, Value: "true"})
	}
	var tagOpt string
	if tm, ok := req.TagMode.Get(); ok {
		switch tm {
		case settings.TagsNone:
			tagOpt = "--no-tags"
		case settings.TagsAll:
			tagOpt = "--tags"
		}
	}
	if tagOpt != "" {
		tKey, kErr := config.NewKey("remote", req.Name, "tagOpt")
		if kErr != nil {
			return kErr
		}
		ops = append(ops, config.EditOp{Kind: config.EditReplaceAll, Key: tKey, Value: tagOpt})
	}
	return s.editLocalConfig(ctx, req.WaitBound, ops...)
}

func (s *RepositoryConfigStore) removeLegacyRemoteFiles(ctx context.Context, name string) {
	if wt, ok := s.opts.LegacyTree.(filetree.Tree); ok && wt != nil {
		_ = wt.Remove(ctx, "remotes/"+name)
		_ = wt.Remove(ctx, "branches/"+name)
		return
	}
	if cDir := s.commonDir(); cDir != "" {
		_ = os.Remove(filepath.Join(cDir, "remotes", name))
		_ = os.Remove(filepath.Join(cDir, "branches", name))
	}
}

// RenameRemoteConfig atomically renames `[remote "<OldName>"]` to `[remote
// "<NewName>"]` (or migrates a legacy `.git/remotes/<OldName>` or
// `.git/branches/<OldName>` file when `req.IsLegacySelf` is true), rewrites
// fetch refspecs, updates `branch.*.remote`, `branch.*.pushRemote`, and
// repository-local `remote.pushDefault`.
func (s *RepositoryConfigStore) RenameRemoteConfig(
	ctx context.Context,
	req settings.RenameRemoteConfigRequest,
) error {
	if err := s.checkReady(ctx, "RepositoryConfigStore.RenameRemoteConfig"); err != nil {
		return err
	}
	if req.IsLegacySelf {
		urlKey, kErr := config.NewKey("remote", req.NewName, "url")
		if kErr != nil {
			return kErr
		}
		pushKey, _ := config.NewKey("remote", req.NewName, "push")
		fetchKey, _ := config.NewKey("remote", req.NewName, "fetch")
		var ops []config.EditOp
		for _, u := range req.LegacyURLs {
			ops = append(ops, config.EditOp{Kind: config.EditAdd, Key: urlKey, Value: u})
		}
		for _, p := range req.LegacyPushSpecs {
			ops = append(ops, config.EditOp{Kind: config.EditAdd, Key: pushKey, Value: p.String()})
		}
		for _, f := range req.LegacyFetchSpecs {
			ops = append(ops, config.EditOp{Kind: config.EditAdd, Key: fetchKey, Value: f.String()})
		}
		if err := s.editLocalConfig(ctx, req.WaitBound, ops...); err != nil {
			return err
		}
		s.removeLegacyRemoteFiles(ctx, req.OldName)
		return nil
	}

	oldSec, err := config.NewSection("remote", req.OldName)
	if err != nil {
		return err
	}
	newSec, err := config.NewSection("remote", req.NewName)
	if err != nil {
		return err
	}
	localSrc, ok, err := s.loadDirectLocalSource(ctx)
	if err != nil {
		return err
	}
	hasOldSec := false
	hasFetchInOld := false
	if ok {
		for _, ent := range localSrc.Entries {
			if ent.Key.SectionKey() == oldSec {
				hasOldSec = true
				if ent.Key.Name() == "fetch" {
					hasFetchInOld = true
				}
			}
		}
	}

	var ops []config.EditOp
	if hasOldSec {
		ops = append(ops, config.EditOp{
			Kind:       config.EditRenameSection,
			OldSection: oldSec,
			NewSection: newSec,
		})
	}
	if req.ReplaceFetch {
		fKey, kErr := config.NewKey("remote", req.NewName, "fetch")
		if kErr != nil {
			return kErr
		}
		if hasFetchInOld {
			ops = append(ops, config.EditOp{
				Kind:     config.EditUnsetAll,
				Key:      fKey,
				Selector: config.SelectAllValues(),
			})
		}
		for _, sp := range req.RewrittenFetchSpecs {
			ops = append(ops, config.EditOp{
				Kind:  config.EditAdd,
				Key:   fKey,
				Value: sp.String(),
			})
		}
	}
	for _, br := range req.UpdatedBranchRemotes {
		k, kErr := config.NewKey("branch", br, "remote")
		if kErr != nil {
			return kErr
		}
		ops = append(ops, config.EditOp{Kind: config.EditReplaceAll, Key: k, Value: req.NewName})
	}
	for _, br := range req.UpdatedBranchPushRemotes {
		k, kErr := config.NewKey("branch", br, "pushRemote")
		if kErr != nil {
			return kErr
		}
		ops = append(ops, config.EditOp{Kind: config.EditReplaceAll, Key: k, Value: req.NewName})
	}
	if req.UpdateLocalPushDefault {
		k := config.MustNewKey("remote", "", "pushDefault")
		ops = append(ops, config.EditOp{Kind: config.EditReplaceAll, Key: k, Value: req.NewName})
	}
	if err := s.editLocalConfig(ctx, req.WaitBound, ops...); err != nil {
		return err
	}
	if !hasOldSec {
		s.removeLegacyRemoteFiles(ctx, req.OldName)
	}
	return nil
}

// RemoveRemoteConfig atomically removes `[remote "<Name>"]` (or its legacy
// file), unsets matching `branch.*.remote`, `branch.*.merge`,
// `branch.*.pushRemote`, and unsets repository-local `remote.pushDefault`.
func (s *RepositoryConfigStore) RemoveRemoteConfig(
	ctx context.Context,
	req settings.RemoveRemoteConfigRequest,
) error {
	if err := s.checkReady(ctx, "RepositoryConfigStore.RemoveRemoteConfig"); err != nil {
		return err
	}
	localSrc, ok, err := s.loadDirectLocalSource(ctx)
	if err != nil {
		return err
	}
	presentKeys := make(map[config.Key]bool)
	presentSecs := make(map[config.SectionKey]bool)
	if ok {
		for _, ent := range localSrc.Entries {
			presentKeys[ent.Key] = true
			presentSecs[ent.Key.SectionKey()] = true
		}
	}

	var ops []config.EditOp
	for _, br := range req.ClearBranchRemotes {
		rk, kErr := config.NewKey("branch", br, "remote")
		if kErr != nil {
			return kErr
		}
		mk, _ := config.NewKey("branch", br, "merge")
		if presentKeys[rk] {
			ops = append(ops, config.EditOp{Kind: config.EditUnsetAll, Key: rk, Selector: config.SelectAllValues()})
		}
		if presentKeys[mk] {
			ops = append(ops, config.EditOp{Kind: config.EditUnsetAll, Key: mk, Selector: config.SelectAllValues()})
		}
	}
	for _, br := range req.ClearBranchPushRemotes {
		pk, kErr := config.NewKey("branch", br, "pushRemote")
		if kErr != nil {
			return kErr
		}
		if presentKeys[pk] {
			ops = append(ops, config.EditOp{Kind: config.EditUnsetAll, Key: pk, Selector: config.SelectAllValues()})
		}
	}
	if req.UnsetLocalPushDefault {
		pdk := config.MustNewKey("remote", "", "pushDefault")
		if presentKeys[pdk] {
			ops = append(ops, config.EditOp{Kind: config.EditUnsetAll, Key: pdk, Selector: config.SelectAllValues()})
		}
	}
	remSec, sErr := config.NewSection("remote", req.Name)
	if sErr != nil {
		return sErr
	}
	if presentSecs[remSec] {
		ops = append(ops, config.EditOp{Kind: config.EditRemoveSection, OldSection: remSec})
	}
	if len(ops) > 0 {
		if err := s.editLocalConfig(ctx, req.WaitBound, ops...); err != nil {
			return err
		}
	}
	if req.IsLegacyFile {
		s.removeLegacyRemoteFiles(ctx, req.Name)
	}
	return nil
}

// DowngradeFollowRemoteHEAD rewrites `remote.<remoteName>.followRemoteHEAD`
// from `"always"` to `"warn"` when currently set to `"always"`.
func (s *RepositoryConfigStore) DowngradeFollowRemoteHEAD(
	ctx context.Context,
	remoteName string,
	waitBound time.Duration,
) (bool, error) {
	if err := s.checkReady(ctx, "RepositoryConfigStore.DowngradeFollowRemoteHEAD"); err != nil {
		return false, err
	}
	view, _, err := s.loadMergedView(ctx)
	if err != nil {
		return false, err
	}
	k, err := config.NewKey("remote", remoteName, "followRemoteHEAD")
	if err != nil {
		return false, err
	}
	isAlways := false
	entries, _ := view.Entries()
	for _, ent := range entries {
		if ent.Key == k {
			if v, vErr := ent.StringValue(); vErr == nil {
				isAlways = strings.EqualFold(strings.TrimSpace(v), "always")
			}
		}
	}
	if !isAlways {
		return false, nil
	}
	if err := s.editLocalConfig(ctx, waitBound, config.EditOp{
		Kind:     config.EditReplaceAll,
		Key:      k,
		Value:    "warn",
		Selector: config.SelectAllValues(),
	}); err != nil {
		return false, err
	}
	return true, nil
}

// SetRemoteBranchesConfig replaces or appends `remote.<RemoteName>.fetch`
// refspecs.
func (s *RepositoryConfigStore) SetRemoteBranchesConfig(
	ctx context.Context,
	req settings.SetRemoteBranchesRequest,
) error {
	if err := s.checkReady(ctx, "RepositoryConfigStore.SetRemoteBranchesConfig"); err != nil {
		return err
	}
	fKey, err := config.NewKey("remote", req.RemoteName, "fetch")
	if err != nil {
		return err
	}
	var ops []config.EditOp
	if !req.AppendMode {
		localSrc, ok, lErr := s.loadDirectLocalSource(ctx)
		if lErr != nil {
			return lErr
		}
		if ok {
			for _, ent := range localSrc.Entries {
				if ent.Key == fKey {
					ops = append(ops, config.EditOp{
						Kind:     config.EditUnsetAll,
						Key:      fKey,
						Selector: config.SelectAllValues(),
					})
					break
				}
			}
		}
	}
	for _, sp := range req.Specs {
		ops = append(ops, config.EditOp{
			Kind:  config.EditAdd,
			Key:   fKey,
			Value: sp.String(),
		})
	}
	return s.editLocalConfig(ctx, req.WaitBound, ops...)
}

// SetBranchUpstreamConfig atomically sets `branch.<Branch>.remote` and
// `branch.<Branch>.merge`.
func (s *RepositoryConfigStore) SetBranchUpstreamConfig(
	ctx context.Context,
	req settings.SetBranchUpstreamRequest,
) error {
	if err := s.checkReady(ctx, "RepositoryConfigStore.SetBranchUpstreamConfig"); err != nil {
		return err
	}
	rKey, err := config.NewKey("branch", req.Branch, "remote")
	if err != nil {
		return err
	}
	mKey, err := config.NewKey("branch", req.Branch, "merge")
	if err != nil {
		return err
	}
	return s.editLocalConfig(
		ctx,
		req.WaitBound,
		config.EditOp{Kind: config.EditReplaceAll, Key: rKey, Value: req.RemoteName},
		config.EditOp{Kind: config.EditReplaceAll, Key: mKey, Value: req.MergeRef.String()},
	)
}

// ApplyPromisorAndBundleEdits atomically persists promisor acceptance edits,
// partial-clone registration, and bundle-URI token configuration.
func (s *RepositoryConfigStore) ApplyPromisorAndBundleEdits(
	ctx context.Context,
	req settings.PromisorAndBundleEditRequest,
) ([]string, error) {
	if err := s.checkReady(ctx, "RepositoryConfigStore.ApplyPromisorAndBundleEdits"); err != nil {
		return nil, err
	}
	view, _, err := s.loadMergedView(ctx)
	if err != nil {
		return nil, err
	}
	var ops []config.EditOp
	var edited []string

	promOps, pErr := ProposePromisorEdits(req.PromisorEdits)
	if pErr != nil {
		return nil, pErr
	}
	for _, op := range promOps {
		ops = append(ops, op)
		edited = append(edited, op.Key.String())
	}

	if req.RegisterPartialRemote != "" && req.PartialFilter != "" {
		var existingRem Config
		existingRem.Name = req.RegisterPartialRemote
		if rc, rErr := ResolveOperand(ctx, view, req.RegisterPartialRemote, s.resolveRemoteOpts(object.SHA1)); rErr == nil {
			existingRem = rc
		}
		reg := ProposePartialCloneRegistration(existingRem, req.PartialFilter)
		for _, op := range reg.Edits {
			ops = append(ops, op)
			edited = append(edited, op.Key.String())
		}
	}

	if req.BundleURI != "" {
		k := config.MustNewKey("fetch", "", "bundleURI")
		ops = append(ops, config.EditOp{Kind: config.EditReplaceAll, Key: k, Value: req.BundleURI})
		edited = append(edited, k.String())
	}
	if tok, ok := req.BundleCreationToken.Get(); ok {
		k := config.MustNewKey("fetch", "", "bundleCreationToken")
		ops = append(ops, config.EditOp{Kind: config.EditReplaceAll, Key: k, Value: strconv.FormatUint(tok, 10)})
		edited = append(edited, k.String())
	}

	if len(ops) == 0 {
		return nil, nil
	}
	if err := s.editLocalConfig(ctx, req.WaitBound, ops...); err != nil {
		return nil, err
	}
	return edited, nil
}

// DefaultTemplateDir resolves the fallback template directory from
// `EnvTemplateDir`, protected `init.templateDir` configuration (system and
// global scopes only, expanded via `PathContext`), or `DefaultTemplateDir`.
func (s *RepositoryConfigStore) DefaultTemplateDir(ctx context.Context) (string, error) {
	if err := s.checkReady(ctx, "RepositoryConfigStore.DefaultTemplateDir"); err != nil {
		return "", err
	}
	if s.opts.EnvTemplateDir != "" {
		return s.opts.EnvTemplateDir, nil
	}
	view, _, err := s.loadMergedView(ctx)
	if err != nil {
		return "", err
	}
	var usedDir string
	if view != nil {
		ent, ok, _, lErr := view.ProtectedView().GetContext(
			ctx,
			config.MustNewKey("init", "", "templatedir"),
			config.SelectAllValues(),
		)
		if lErr != nil {
			return "", lErr
		}
		if ok {
			expanded, present, pErr := ent.Path(ctx, s.opts.PathContext)
			if pErr != nil {
				return "", wrapConversionErr(ent.Key.String(), ent.Value, ent.Origin, pErr.Error(), pErr)
			}
			if present {
				usedDir = expanded
			}
		}
	}
	if usedDir == "" {
		usedDir = s.opts.DefaultTemplateDir
	}
	return usedDir, nil
}

func isInitOwnedLayoutKey(k config.Key) bool {
	if !k.HasSubsection() {
		switch k.Section() {
		case "core":
			switch k.Name() {
			case "repositoryformatversion", "bare", "worktree":
				return true
			}
		case "extensions":
			return true
		}
	}
	return false
}

// ApplyInitialCloneConfig applies non-layout template configuration entries
// parsed from `req.TemplateConfig` followed by caller-supplied initial
// configuration entries (`req.InitialEntries`) to s's local configuration
// before clone population reads repository configuration.
func (s *RepositoryConfigStore) ApplyInitialCloneConfig(
	ctx context.Context,
	req settings.InitialCloneConfigRequest,
) error {
	if err := s.checkReady(ctx, "RepositoryConfigStore.ApplyInitialCloneConfig"); err != nil {
		return err
	}
	var ops []config.EditOp
	if len(req.TemplateConfig) > 0 {
		parsed, pErr := config.Parse(req.TemplateConfig, config.Origin{
			Scope: config.ScopeLocal,
			Kind:  config.OriginKindFile,
			Name:  "template/config",
		})
		if pErr != nil {
			return pErr
		}
		for _, ent := range parsed.Entries {
			if isInitOwnedLayoutKey(ent.Key) {
				continue
			}
			ops = append(ops, config.EditOp{
				Kind:      config.EditAdd,
				Key:       ent.Key,
				Value:     ent.Value,
				Valueless: ent.Valueless,
			})
		}
	}
	for _, ent := range req.InitialEntries {
		if ent.Key.IsZero() {
			return &config.InvalidKeyError{Reason: "empty initial clone configuration key"}
		}
		ops = append(ops, config.EditOp{
			Kind:      config.EditAdd,
			Key:       ent.Key,
			Value:     ent.Value,
			Valueless: ent.Valueless,
		})
	}
	if len(ops) == 0 {
		return nil
	}
	return s.editLocalConfig(ctx, req.WaitBound, ops...)
}

// ReadCloneConfig resolves `clone.*`, `init.defaultBranch`,
// `submodule.fetchJobs`, `submodule.stickyRecursiveClone`,
// `transfer.bundleURI`, URL rewrites, and promisor acceptance settings from s
// merged with optional pre-stage `req.TemplateConfig` and `req.InitialEntries`.
func (s *RepositoryConfigStore) ReadCloneConfig(
	ctx context.Context,
	req settings.ReadCloneConfigRequest,
) (settings.CloneConfigSnapshot, error) {
	if err := s.checkReady(ctx, "RepositoryConfigStore.ReadCloneConfig"); err != nil {
		return settings.CloneConfigSnapshot{}, err
	}
	var view *config.View
	if len(req.TemplateConfig) > 0 || len(req.InitialEntries) > 0 || (s.commonDir() == "" && s.customLoader() == nil) {
		var sources []config.Source
		sources = append(sources, s.opts.BaseSources...)
		if loader := s.customLoader(); loader != nil {
			if localSrc, ok, lErr := loader.LoadSource(ctx, config.ScopeLocal); lErr != nil {
				return settings.CloneConfigSnapshot{}, lErr
			} else if ok {
				sources = append(sources, localSrc)
			}
		} else if commonCfg := s.commonConfigPathFor(s.commonDir()); commonCfg != "" {
			if localSrc, ok, lErr := file.Load(ctx, commonCfg, config.ScopeLocal, true); lErr != nil {
				return settings.CloneConfigSnapshot{}, lErr
			} else if ok {
				sources = append(sources, localSrc)
			}
		}
		if len(req.TemplateConfig) > 0 {
			tmplOrigin := config.Origin{
				Scope: config.ScopeLocal,
				Kind:  config.OriginKindFile,
				Name:  "template/config",
			}
			parsed, pErr := config.Parse(req.TemplateConfig, tmplOrigin)
			if pErr != nil {
				return settings.CloneConfigSnapshot{}, pErr
			}
			var tmplEntries []config.Entry
			for _, ent := range parsed.Entries {
				if !isInitOwnedLayoutKey(ent.Key) {
					tmplEntries = append(tmplEntries, ent)
				}
			}
			if len(tmplEntries) > 0 {
				sources = append(sources, config.Source{Origin: tmplOrigin, Entries: tmplEntries})
			}
		}
		if len(req.InitialEntries) > 0 {
			initSrc, sErr := config.NewValueSource(config.ScopeLocal, "clone.initialConfig", req.InitialEntries...)
			if sErr != nil {
				return settings.CloneConfigSnapshot{}, sErr
			}
			sources = append(sources, initSrc)
		}
		sources = append(sources, s.opts.ExtraSources...)
		v, nErr := s.expandSources(ctx, sources, s.commonDir(), s.gitDir())
		if nErr != nil {
			return settings.CloneConfigSnapshot{}, nErr
		}
		view = &v
	} else {
		var vErr error
		view, _, vErr = s.loadMergedView(ctx)
		if vErr != nil {
			return settings.CloneConfigSnapshot{}, vErr
		}
	}

	out := settings.CloneConfigSnapshot{
		DefaultRemoteName:  "origin",
		EffectiveSourceURL: req.RawSourceURL,
	}

	promSettings, pErr := TranslatePromisorSettings(ctx, view, cmp.Or(req.Format, object.SHA1), req.Events)
	if pErr != nil {
		return settings.CloneConfigSnapshot{}, pErr
	}
	out.PromisorAccept = promSettings.AcceptOptions

	entries, _ := view.Entries()
	for _, entry := range entries {
		sec := entry.Key.Section()
		hasSub := entry.Key.HasSubsection()
		name := entry.Key.Name()
		keyStr := entry.Key.String()

		switch {
		case sec == "clone" && !hasSub:
			switch name {
			case "defaultremotename":
				v, sErr := entry.StringValue()
				if sErr != nil {
					return settings.CloneConfigSnapshot{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, sErr.Error(), sErr)
				}
				if v != "" {
					out.DefaultRemoteName = v
				}
			case "rejectshallow":
				b, bErr := entry.Bool()
				if bErr != nil {
					return settings.CloneConfigSnapshot{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
				}
				out.RejectShallow = b
				out.HasRejectShallow = true
			case "filtersubmodules":
				b, bErr := entry.Bool()
				if bErr != nil {
					return settings.CloneConfigSnapshot{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
				}
				out.FilterSubmodules = b
				out.HasFilterSubmodules = true
			}

		case sec == "init" && !hasSub && name == "defaultbranch":
			v, sErr := entry.StringValue()
			if sErr != nil {
				return settings.CloneConfigSnapshot{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, sErr.Error(), sErr)
			}
			if v != "" {
				bFull := v
				if !strings.HasPrefix(bFull, "refs/heads/") {
					bFull = "refs/heads/" + bFull
				}
				if bn, bErr := reference.NewName(bFull); bErr == nil {
					out.DefaultBranch = bn
				} else {
					out.DefaultBranch = reference.Name{}
				}
			}

		case sec == "submodule" && !hasSub:
			switch name {
			case "fetchjobs":
				n, iErr := entry.Int()
				if iErr != nil || n < 0 {
					return settings.CloneConfigSnapshot{}, &InvalidConfigError{
						Key:    keyStr,
						Value:  entry.Value,
						Origin: entry.Origin,
						Reason: fmt.Sprintf("invalid non-negative submodule.fetchJobs %q", entry.Value),
						Cause:  iErr,
					}
				}
				out.SubmoduleJobs = n
				out.HasSubmoduleJobs = true
			case "stickyrecursiveclone":
				b, bErr := entry.Bool()
				if bErr != nil {
					return settings.CloneConfigSnapshot{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
				}
				out.StickyRecursiveClone = b
			}

		case sec == "transfer" && !hasSub && name == "bundleuri":
			b, bErr := entry.Bool()
			if bErr != nil {
				return settings.CloneConfigSnapshot{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
			}
			out.BundleURIEnabled = b
		}
	}

	if req.RawSourceURL != "" {
		ro := ResolveOptions{
			Format: cmp.Or(req.Format, object.SHA1),
			Events: req.Events,
		}
		anonRem, rErr := ResolveOperand(ctx, view, req.RawSourceURL, ro)
		if rErr != nil {
			return settings.CloneConfigSnapshot{}, rErr
		}
		if u, ok := anonRem.EffectiveFetchURL(); ok {
			out.EffectiveSourceURL = anonRem.EffectiveAddressForCarrier(u)
			out.SourceURLOrigin = u.URLOrigin
		}
	}
	return out, nil
}

// ApplyFinalCloneConfig persists the populated clone's remote, promisor,
// bundle-URI, branch-tracking, submodule-active/recurse, and optional cone
// sparse-checkout configuration.
func (s *RepositoryConfigStore) ApplyFinalCloneConfig(
	ctx context.Context,
	req settings.FinalCloneConfigRequest,
) ([]string, error) {
	if err := s.checkReady(ctx, "RepositoryConfigStore.ApplyFinalCloneConfig"); err != nil {
		return nil, err
	}
	var ops []config.EditOp
	var edited []string

	if req.RemoteName != "" && req.RemoteURL != "" {
		uk, err := config.NewKey("remote", req.RemoteName, "url")
		if err != nil {
			return nil, err
		}
		ops = append(ops, config.EditOp{Kind: config.EditReplaceAll, Key: uk, Value: req.RemoteURL})
		edited = append(edited, uk.String())

		if len(req.FetchSpecs) > 0 {
			fk, kErr := config.NewKey("remote", req.RemoteName, "fetch")
			if kErr != nil {
				return nil, kErr
			}
			for _, sp := range req.FetchSpecs {
				ops = append(ops, config.EditOp{Kind: config.EditAdd, Key: fk, Value: sp.String()})
			}
			edited = append(edited, fk.String())
		}
		if req.Mirror {
			mk, kErr := config.NewKey("remote", req.RemoteName, "mirror")
			if kErr != nil {
				return nil, kErr
			}
			ops = append(ops, config.EditOp{Kind: config.EditReplaceAll, Key: mk, Value: "true"})
			edited = append(edited, mk.String())
		}
		var tagOpt string
		if tm, ok := req.TagMode.Get(); ok {
			switch tm {
			case settings.TagsNone:
				tagOpt = "--no-tags"
			case settings.TagsAll:
				tagOpt = "--tags"
			}
		}
		if tagOpt != "" {
			tk, kErr := config.NewKey("remote", req.RemoteName, "tagOpt")
			if kErr != nil {
				return nil, kErr
			}
			ops = append(ops, config.EditOp{Kind: config.EditReplaceAll, Key: tk, Value: tagOpt})
			edited = append(edited, tk.String())
		}
	}

	promOps, pErr := ProposePromisorEdits(req.PromisorEdits)
	if pErr != nil {
		return nil, pErr
	}
	for _, op := range promOps {
		ops = append(ops, op)
		edited = append(edited, op.Key.String())
	}

	if req.Promisor && req.RemoteName != "" {
		reg := ProposePartialCloneRegistration(Config{Name: req.RemoteName}, req.PartialFilter)
		for _, op := range reg.Edits {
			ops = append(ops, op)
			edited = append(edited, op.Key.String())
		}
	}

	if req.BundleURI != "" {
		k := config.MustNewKey("fetch", "", "bundleURI")
		ops = append(ops, config.EditOp{Kind: config.EditReplaceAll, Key: k, Value: req.BundleURI})
		edited = append(edited, k.String())
	}
	if tok, ok := req.BundleCreationToken.Get(); ok {
		k := config.MustNewKey("fetch", "", "bundleCreationToken")
		ops = append(ops, config.EditOp{Kind: config.EditReplaceAll, Key: k, Value: strconv.FormatUint(tok, 10)})
		edited = append(edited, k.String())
	}

	branchShort := ""
	if !req.Branch.IsZero() {
		branchShort = strings.TrimPrefix(req.Branch.String(), "refs/heads/")
	}
	if branchShort != "" && req.BranchRemote != "" && !req.BranchMerge.IsZero() {
		rk, kErr := config.NewKey("branch", branchShort, "remote")
		if kErr != nil {
			return nil, kErr
		}
		mk, kErr := config.NewKey("branch", branchShort, "merge")
		if kErr != nil {
			return nil, kErr
		}
		ops = append(ops,
			config.EditOp{Kind: config.EditReplaceAll, Key: rk, Value: req.BranchRemote},
			config.EditOp{Kind: config.EditReplaceAll, Key: mk, Value: req.BranchMerge.String()},
		)
		edited = append(edited, rk.String(), mk.String())
	}

	if len(req.SubmoduleActive) > 0 {
		ak := config.MustNewKey("submodule", "", "active")
		for _, pat := range req.SubmoduleActive {
			ops = append(ops, config.EditOp{Kind: config.EditAdd, Key: ak, Value: pat})
		}
		edited = append(edited, ak.String())
	}
	if req.SubmoduleRecurse {
		rk := config.MustNewKey("submodule", "", "recurse")
		ops = append(ops, config.EditOp{Kind: config.EditReplaceAll, Key: rk, Value: "true"})
		edited = append(edited, rk.String())
	}

	if len(ops) > 0 {
		if err := s.editLocalConfig(ctx, req.WaitBound, ops...); err != nil {
			return nil, err
		}
	}

	if req.EnableSparseCone {
		if ed := s.customEditor(); ed != nil {
			localOps, wtOps := cfgstores.ProposeConeSparseCheckoutEdits()
			if _, err := ed.Edit(ctx, config.ScopeLocal, localOps...); err != nil {
				return nil, err
			}
			if _, err := ed.Edit(ctx, config.ScopeWorktree, wtOps...); err != nil {
				return nil, err
			}
		} else {
			targetCommon := s.commonDir()
			targetWTGit := cmp.Or(s.gitDir(), targetCommon)
			if targetCommon == "" || targetWTGit == "" {
				return nil, &object.CapabilityUnavailableError{
					Capability: "local-config-file",
					Subject:    "RepositoryConfigStore.ApplyFinalCloneConfig",
				}
			}
			var companionPID int
			if s.opts.Edit.LockfilePID {
				companionPID = s.opts.Edit.PID
			}
			writeOpts := gitdir.ConfigWriteOptions{
				WaitBound:    req.WaitBound,
				Perm:         s.opts.Edit.Perm,
				CompanionPID: companionPID,
			}
			if err := gitdir.EnableWorktreeConfig(ctx, targetCommon, writeOpts); err != nil {
				return nil, err
			}
			_, wtOps := cfgstores.ProposeConeSparseCheckoutEdits()
			wtEditOpts := s.opts.Edit
			wtEditOpts.Scope = config.ScopeWorktree
			wtEditOpts.WaitBound = req.WaitBound
			wtEditOpts.CreateParents = true
			wtConfigPath := filepath.Join(filepath.Clean(targetWTGit), "config.worktree")
			if _, err := file.EditFile(ctx, wtConfigPath, wtEditOpts, wtOps...); err != nil {
				return nil, err
			}
		}
		edited = append(edited, "extensions.worktreeconfig", "core.sparsecheckout", "core.sparsecheckoutcone")
	}

	return edited, nil
}
