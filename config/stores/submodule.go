package stores

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/config"
	cfgfile "github.com/greatliontech/git-go/config/file"
	cfgrepo "github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// SubmoduleConfigStoreOptions configures [NewSubmoduleConfigStore] over either
// backend-agnostic [config.SourceLoader] / [config.Editor] capabilities or a
// parent repository's `<CommonDir>/config` and optional
// `<GitDir>/config.worktree`.
type SubmoduleConfigStoreOptions struct {
	CommonDir          string
	GitDir             string
	RealHomeDir        string
	SourceLoader       config.SourceLoader
	Editor             config.Editor
	IncludeLoader      config.IncludeLoader
	IncludeAuthorizer  cfgfile.IncludeAuthorizer
	ConditionEvaluator config.ConditionEvaluator
	PathContext        config.PathContext
	BaseSources        []config.Source
	ExtraSources       []config.Source
	Edit               cfgfile.EditOptions
}

// DefaultSubmoduleConfigStoreOptions returns zero-initialized
// [SubmoduleConfigStoreOptions].
func DefaultSubmoduleConfigStoreOptions() SubmoduleConfigStoreOptions {
	return SubmoduleConfigStoreOptions{}
}

// SubmoduleConfigStore provides live configuration inspection, remote-URL
// config editing, and atomic submodule configuration editing over
// [config.SourceLoader] / [config.Editor] or `.gitconfig` lockfiles.
//
// `*SubmoduleConfigStore` satisfies `porcelain/submodule.ConfigReader`,
// `porcelain/submodule.ConfigStore`, and
// `porcelain/submodule.ChildRemoteConfigStore` implicitly without
// cross-importing `porcelain/submodule`.
type SubmoduleConfigStore struct {
	opts SubmoduleConfigStoreOptions
}

// NewSubmoduleConfigStore constructs a [*SubmoduleConfigStore].
func NewSubmoduleConfigStore(opts SubmoduleConfigStoreOptions) *SubmoduleConfigStore {
	cloned := opts
	cloned.BaseSources = slices.Clone(opts.BaseSources)
	cloned.ExtraSources = slices.Clone(opts.ExtraSources)
	return &SubmoduleConfigStore{opts: cloned}
}

// OpenChildStore constructs a child [*SubmoduleConfigStore] rooted at
// childCommonDir and childGitDir while inheriting s's `BaseSources`,
// `ExtraSources`, include settings, and `Edit` options.
func (s *SubmoduleConfigStore) OpenChildStore(childCommonDir, childGitDir string) *SubmoduleConfigStore {
	var base SubmoduleConfigStoreOptions
	if s != nil {
		base = s.opts
	}
	base.CommonDir = childCommonDir
	base.GitDir = cmp.Or(childGitDir, childCommonDir)
	base.SourceLoader = nil
	base.Editor = nil
	return NewSubmoduleConfigStore(base)
}

// OpenChildConfigStore constructs a child [*SubmoduleConfigStore] backed by
// loader and editor while inheriting s's `BaseSources`, `ExtraSources`, and
// include settings.
func (s *SubmoduleConfigStore) OpenChildConfigStore(loader config.SourceLoader, editor config.Editor) *SubmoduleConfigStore {
	var base SubmoduleConfigStoreOptions
	if s != nil {
		base = s.opts
	}
	base.CommonDir = ""
	base.GitDir = ""
	base.SourceLoader = loader
	base.Editor = editor
	return NewSubmoduleConfigStore(base)
}

func (s *SubmoduleConfigStore) checkReady(ctx context.Context, subject string) error {
	if ctx == nil {
		panic("config/stores: nil context.Context in " + subject + " is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil {
		return &object.CapabilityUnavailableError{
			Capability: "config/stores.SubmoduleConfigStore",
			Subject:    subject,
		}
	}
	return nil
}

func (s *SubmoduleConfigStore) effectiveWaitBound(callWaitBound time.Duration) (time.Duration, error) {
	if callWaitBound < 0 {
		return 0, &submodule.LifecycleRefusedError{
			Check:  "lock-wait-bound",
			Value:  callWaitBound.String(),
			Detail: "LockWaitBound must not be negative",
		}
	}
	if s.opts.Edit.WaitBound < 0 {
		return 0, &submodule.LifecycleRefusedError{
			Check:  "lock-wait-bound",
			Value:  s.opts.Edit.WaitBound.String(),
			Detail: "Edit.WaitBound must not be negative",
		}
	}
	return callWaitBound, nil
}

func (s *SubmoduleConfigStore) commonConfigPath() string {
	if s.opts.CommonDir == "" {
		return ""
	}
	return filepath.Join(filepath.Clean(s.opts.CommonDir), "config")
}

func (s *SubmoduleConfigStore) worktreeConfigPath() string {
	gitDir := s.opts.GitDir
	if gitDir == "" {
		gitDir = s.opts.CommonDir
	}
	if gitDir == "" {
		return ""
	}
	return filepath.Join(filepath.Clean(gitDir), "config.worktree")
}

func (s *SubmoduleConfigStore) customLoader() config.SourceLoader {
	if s == nil {
		return nil
	}
	l := s.opts.SourceLoader
	if fn, ok := l.(config.SourceLoaderFunc); ok && fn == nil {
		return nil
	}
	return l
}

func (s *SubmoduleConfigStore) customEditor() config.Editor {
	if s == nil {
		return nil
	}
	ed := s.opts.Editor
	if fn, ok := ed.(config.EditorFunc); ok && fn == nil {
		return nil
	}
	return ed
}

func detectSubmodulePathConfigEnabled(localSources ...config.Source) (bool, error) {
	subKey := config.MustNewKey("extensions", "", "submodulePathConfig")
	var last *config.Entry
	for sIdx := range localSources {
		for eIdx := range localSources[sIdx].Entries {
			if localSources[sIdx].Entries[eIdx].Key.Equal(subKey) {
				last = &localSources[sIdx].Entries[eIdx]
			}
		}
	}
	if last == nil {
		return false, nil
	}
	return last.Bool()
}

func (s *SubmoduleConfigStore) loadEffectiveView(ctx context.Context) (*config.View, gitdir.RepositoryFormat, error) {
	var repoFmt gitdir.RepositoryFormat
	loader := s.customLoader()
	commonCfg := s.commonConfigPath()
	wtMode := cfgfile.WorktreeConfigAuto

	if loader == nil && commonCfg != "" {
		f, fErr := gitdir.ReadRepositoryFormat(commonCfg)
		if fErr != nil {
			return nil, gitdir.RepositoryFormat{}, fErr
		}
		repoFmt = f
		if f.WorktreeConfig {
			wtMode = cfgfile.WorktreeConfigEnabled
		} else {
			wtMode = cfgfile.WorktreeConfigDisabled
		}
	}

	loaded, err := cfgfile.LoadRepositorySources(ctx, cfgfile.RepositorySourceLoadOptions{
		CommonDir:      s.opts.CommonDir,
		GitDir:         s.opts.GitDir,
		LocalPath:      commonCfg,
		SourceLoader:   loader,
		WorktreeConfig: wtMode,
		BaseSources:    s.opts.BaseSources,
		ExtraSources:   s.opts.ExtraSources,
	})
	if err != nil {
		return nil, gitdir.RepositoryFormat{}, err
	}

	if loader != nil || commonCfg == "" {
		subEnabled, subErr := detectSubmodulePathConfigEnabled(loaded.LocalSlice...)
		if subErr != nil {
			return nil, gitdir.RepositoryFormat{}, subErr
		}
		repoFmt.SubmodulePathConfig = subEnabled
		repoFmt.WorktreeConfig = loaded.WorktreeEnabled
	}

	gitDir := cmp.Or(s.opts.GitDir, s.opts.CommonDir)
	view, err := cfgfile.ExpandRepositorySources(ctx, loaded.Sources, cfgfile.RepositoryExpandOptions{
		CommonDir:          s.opts.CommonDir,
		GitDir:             gitDir,
		RealHomeDir:        s.opts.RealHomeDir,
		IncludeLoader:      s.opts.IncludeLoader,
		IncludeAuthorizer:  s.opts.IncludeAuthorizer,
		ConditionEvaluator: s.opts.ConditionEvaluator,
		PathContext:        s.opts.PathContext,
	})
	if err != nil {
		return nil, gitdir.RepositoryFormat{}, err
	}
	return &view, repoFmt, nil
}

func mapConfigOriginToURLOrigin(orig config.Origin, kind urlpolicy.OriginKind, key string) urlpolicy.Origin {
	return urlpolicy.Origin{
		Kind:   kind,
		Source: orig.Name,
		Key:    key,
	}
}

// ResolveSubmoduleState resolves effective choice and configured per-submodule
// presence flags for decl.
func (s *SubmoduleConfigStore) ResolveSubmoduleState(
	ctx context.Context,
	decl submodule.Declaration,
	subPath string,
	attrs attr.Reader,
) (submodule.Choice, error) {
	if err := s.checkReady(ctx, "SubmoduleConfigStore.ResolveSubmoduleState"); err != nil {
		return submodule.Choice{}, err
	}
	view, _, err := s.loadEffectiveView(ctx)
	if err != nil {
		return submodule.Choice{}, err
	}
	return cfgrepo.ResolveSubmoduleChoice(ctx, view, decl, subPath, attrs)
}

// MatchesAddActive evaluates `submodule.active` entries in the parent's
// effective configuration.
func (s *SubmoduleConfigStore) MatchesAddActive(ctx context.Context, subPath string) (configured bool, matched bool, err error) {
	if err := s.checkReady(ctx, "SubmoduleConfigStore.MatchesAddActive"); err != nil {
		return false, false, err
	}
	view, _, err := s.loadEffectiveView(ctx)
	if err != nil {
		return false, false, err
	}
	return cfgrepo.MatchesAddActivePatterns(view, subPath)
}

// ResolveDefaultRemote resolves the parent repository's default remote name and
// URL.
func (s *SubmoduleConfigStore) ResolveDefaultRemote(
	ctx context.Context,
	currentBranch reference.Name,
) (submodule.DefaultRemoteInfo, error) {
	if err := s.checkReady(ctx, "SubmoduleConfigStore.ResolveDefaultRemote"); err != nil {
		return submodule.DefaultRemoteInfo{}, err
	}
	view, _, err := s.loadEffectiveView(ctx)
	if err != nil {
		return submodule.DefaultRemoteInfo{}, err
	}
	shortBranch := ""
	if !currentBranch.IsZero() {
		shortBranch, _ = strings.CutPrefix(currentBranch.String(), "refs/heads/")
	}
	rName, rURL, _, urlOrig, ok, err := cfgrepo.ResolveDefaultRemoteURL(view, shortBranch)
	if err != nil {
		return submodule.DefaultRemoteInfo{}, err
	}
	var optURL opt.Val[string]
	if ok {
		optURL = opt.Of(rURL)
	}
	return submodule.DefaultRemoteInfo{
		Name:      rName,
		URL:       optURL,
		URLOrigin: urlOrig,
	}, nil
}

// ReadLayoutFlags reports whether `extensions.submodulePathConfig`,
// `extensions.worktreeConfig`, and `core.ignorecase` are enabled on the parent
// repository.
func (s *SubmoduleConfigStore) ReadLayoutFlags(ctx context.Context) (submodule.LayoutFlags, error) {
	if err := s.checkReady(ctx, "SubmoduleConfigStore.ReadLayoutFlags"); err != nil {
		return submodule.LayoutFlags{}, err
	}
	view, repoFmt, err := s.loadEffectiveView(ctx)
	if err != nil {
		return submodule.LayoutFlags{}, err
	}
	flags := submodule.LayoutFlags{
		SubmodulePathConfig: repoFmt.SubmodulePathConfig,
		WorktreeConfig:      repoFmt.WorktreeConfig,
	}
	if view != nil {
		if ent, ok, _, lErr := config.LookupEffective(*view, config.MustNewKey("core", "", "ignorecase"), config.SelectAllValues()); lErr != nil {
			return submodule.LayoutFlags{}, lErr
		} else if ok {
			b, bErr := ent.Bool()
			if bErr != nil {
				return submodule.LayoutFlags{}, bErr
			}
			flags.IgnoreCase = b
		}
	}
	return flags, nil
}

// LookupGitDir resolves and validates `submodule.<subName>.gitdir` from the
// parent's effective configuration.
func (s *SubmoduleConfigStore) LookupGitDir(ctx context.Context, subName string) (submodule.GitDirMapping, error) {
	if err := s.checkReady(ctx, "SubmoduleConfigStore.LookupGitDir"); err != nil {
		return submodule.GitDirMapping{}, err
	}
	view, _, err := s.loadEffectiveView(ctx)
	if err != nil {
		return submodule.GitDirMapping{}, err
	}
	val, orig, err := cfgrepo.LookupSubmoduleGitDir(view, subName)
	key := "submodule." + subName + ".gitdir"
	urlOrig := mapConfigOriginToURLOrigin(orig, urlpolicy.OriginSubmodule, key)
	if err != nil {
		return submodule.GitDirMapping{URLOrigin: urlOrig}, err
	}
	return submodule.GitDirMapping{
		Mapping:   val,
		URLOrigin: urlOrig,
	}, nil
}

// ListGitDirs returns all effective `submodule.<name>.gitdir` mappings keyed by
// submodule name.
func (s *SubmoduleConfigStore) ListGitDirs(ctx context.Context) (map[string]string, error) {
	if err := s.checkReady(ctx, "SubmoduleConfigStore.ListGitDirs"); err != nil {
		return nil, err
	}
	view, _, err := s.loadEffectiveView(ctx)
	if err != nil {
		return nil, err
	}
	return cfgrepo.ListSubmoduleGitDirs(view)
}

func (s *SubmoduleConfigStore) targetPathAndScope(ctx context.Context, worktreeScope bool) (string, config.Scope, error) {
	hasCustomEditor := s.customEditor() != nil
	if worktreeScope {
		flags, err := s.ReadLayoutFlags(ctx)
		if err != nil {
			return "", config.ScopeUnknown, err
		}
		if !flags.WorktreeConfig {
			return "", config.ScopeUnknown, &submodule.LifecycleRefusedError{
				Check:  "worktree-config",
				Detail: "worktree configuration scope requested without extensions.worktreeConfig enabled",
			}
		}
		if hasCustomEditor {
			return "", config.ScopeWorktree, nil
		}
		wtPath := s.worktreeConfigPath()
		if wtPath == "" {
			return "", config.ScopeUnknown, &object.CapabilityUnavailableError{
				Capability: "worktree-config-path",
				Subject:    "SubmoduleConfigStore",
			}
		}
		return wtPath, config.ScopeWorktree, nil
	}
	if hasCustomEditor {
		return "", config.ScopeLocal, nil
	}
	commonCfg := s.commonConfigPath()
	if commonCfg == "" {
		return "", config.ScopeUnknown, &object.CapabilityUnavailableError{
			Capability: "local-config-path",
			Subject:    "SubmoduleConfigStore",
		}
	}
	return commonCfg, config.ScopeLocal, nil
}

// SetSubmoduleValues atomically writes selected `submodule.<Name>.*` keys to
// [config.ScopeLocal] (or [config.ScopeWorktree] when `patch.WorktreeScope` is
// true).
func (s *SubmoduleConfigStore) SetSubmoduleValues(
	ctx context.Context,
	patch submodule.ValuesPatch,
) error {
	if err := s.checkReady(ctx, "SubmoduleConfigStore.SetSubmoduleValues"); err != nil {
		return err
	}
	wb, err := s.effectiveWaitBound(patch.WaitBound)
	if err != nil {
		return err
	}
	targetPath, scope, err := s.targetPathAndScope(ctx, patch.WorktreeScope)
	if err != nil {
		return err
	}
	var ops []config.EditOp
	if rawURL, hasURL := patch.URL.Get(); hasURL {
		k, kErr := config.NewKey("submodule", patch.Name, "url")
		if kErr != nil {
			return kErr
		}
		ops = append(ops, config.EditOp{
			Kind:     config.EditReplaceAll,
			Key:      k,
			Value:    rawURL,
			Selector: config.SelectAllValues(),
		})
	}
	if upd, hasUpdate := patch.Update.Get(); hasUpdate {
		if !upd.Valid() {
			return &submodule.LifecycleRefusedError{
				Submodule: patch.Name,
				Check:     "submodule-update",
				Value:     upd.String(),
				Detail:    "submodule update strategy must be valid",
			}
		}
		k, kErr := config.NewKey("submodule", patch.Name, "update")
		if kErr != nil {
			return kErr
		}
		ops = append(ops, config.EditOp{
			Kind:     config.EditReplaceAll,
			Key:      k,
			Value:    upd.String(),
			Selector: config.SelectAllValues(),
		})
	}
	if !patch.Active.Valid() {
		return &submodule.LifecycleRefusedError{
			Submodule: patch.Name,
			Check:     "submodule-active",
			Value:     patch.Active.String(),
			Detail:    "submodule active toggle must be valid",
		}
	}
	if activeVal, hasActive := patch.Active.Get(); hasActive {
		k, kErr := config.NewKey("submodule", patch.Name, "active")
		if kErr != nil {
			return kErr
		}
		val := "false"
		if activeVal {
			val = "true"
		}
		ops = append(ops, config.EditOp{
			Kind:     config.EditReplaceAll,
			Key:      k,
			Value:    val,
			Selector: config.SelectAllValues(),
		})
	}
	if gitDir, hasGitDir := patch.GitDir.Get(); hasGitDir {
		k, kErr := config.NewKey("submodule", patch.Name, "gitdir")
		if kErr != nil {
			return kErr
		}
		ops = append(ops, config.EditOp{
			Kind:     config.EditReplaceAll,
			Key:      k,
			Value:    gitDir,
			Selector: config.SelectAllValues(),
		})
	}
	if len(ops) == 0 {
		return nil
	}
	if ed := s.customEditor(); ed != nil {
		_, err = ed.Edit(ctx, scope, ops...)
		return err
	}
	editOpts := s.opts.Edit
	editOpts.Scope = scope
	editOpts.WaitBound = wb
	editOpts.CreateParents = true
	_, err = cfgfile.EditFile(ctx, targetPath, editOpts, ops...)
	return err
}

// RemoveSubmoduleSection atomically removes `[submodule "<subName>"]`
// (including any `gitdir` key) from [config.ScopeLocal] or
// [config.ScopeWorktree].
func (s *SubmoduleConfigStore) RemoveSubmoduleSection(ctx context.Context, subName string, worktreeScope bool, waitBound time.Duration) (bool, error) {
	if err := s.checkReady(ctx, "SubmoduleConfigStore.RemoveSubmoduleSection"); err != nil {
		return false, err
	}
	wb, err := s.effectiveWaitBound(waitBound)
	if err != nil {
		return false, err
	}
	targetPath, scope, err := s.targetPathAndScope(ctx, worktreeScope)
	if err != nil {
		return false, err
	}
	sec, kErr := config.NewSection("submodule", subName)
	if kErr != nil {
		return false, kErr
	}
	op := config.EditOp{
		Kind:       config.EditRemoveSection,
		OldSection: sec,
	}
	var changed bool
	var editErr error
	if ed := s.customEditor(); ed != nil {
		changed, editErr = ed.Edit(ctx, scope, op)
	} else {
		if _, stErr := os.Stat(targetPath); errors.Is(stErr, os.ErrNotExist) {
			return false, nil
		}
		editOpts := s.opts.Edit
		editOpts.Scope = scope
		editOpts.WaitBound = wb
		changed, editErr = cfgfile.EditFile(ctx, targetPath, editOpts, op)
	}
	if editErr != nil {
		var ce *config.ConflictError
		if errors.As(editErr, &ce) && ce.Matches == 0 {
			return false, nil
		}
		return false, editErr
	}
	return changed, nil
}

// PrecheckSubmodulePathConfigMigration validates that enabling version 1 and
// `extensions.submodulePathConfig` will not activate an unknown or malformed
// extension.
func (s *SubmoduleConfigStore) PrecheckSubmodulePathConfigMigration(ctx context.Context) error {
	if err := s.checkReady(ctx, "SubmoduleConfigStore.PrecheckSubmodulePathConfigMigration"); err != nil {
		return err
	}
	if s.opts.CommonDir != "" && s.customLoader() == nil && s.customEditor() == nil {
		return gitdir.PrecheckSubmodulePathConfig(ctx, s.opts.CommonDir)
	}
	loader := s.customLoader()
	if loader == nil {
		return &object.CapabilityUnavailableError{
			Capability: "common-dir",
			Subject:    "SubmoduleConfigStore.PrecheckSubmodulePathConfigMigration",
		}
	}
	localSrc, ok, err := loader.LoadSource(ctx, config.ScopeLocal)
	if err != nil || !ok {
		return err
	}
	locName := localSrc.Origin.Name
	for _, ent := range localSrc.Entries {
		if ent.Key.Section() == "core" && !ent.Key.HasSubsection() && ent.Key.Name() == "repositoryformatversion" {
			v, vErr := ent.Int64()
			if vErr != nil {
				return &repository.UnsupportedFormatError{
					Location:    locName,
					Declaration: "core.repositoryformatversion",
					Value:       ent.Value,
					Reason:      vErr.Error(),
				}
			}
			if v < 0 || v > 1 {
				return &repository.UnsupportedFormatError{
					Location:    locName,
					Declaration: "core.repositoryformatversion",
					Value:       ent.Value,
					Version:     int(v),
					HasVersion:  true,
					Reason:      fmt.Sprintf("unsupported core.repositoryformatversion %d", v),
				}
			}
			continue
		}
		if ent.Key.Section() != "extensions" {
			continue
		}
		ext := ent.Key.Name()
		if ent.Key.HasSubsection() {
			ext = ent.Key.Subsection() + "." + ent.Key.Name()
		}
		switch ext {
		case "noop", "noop-v1":
		case "preciousobjects", "worktreeconfig", "relativeworktrees", "submodulepathconfig":
			if _, bOK := config.ParseBool(ent.Value, ent.Valueless); !bOK {
				return &repository.UnsupportedFormatError{
					Location:    locName,
					Declaration: "extensions." + ext,
					Value:       ent.Value,
					Version:     1,
					HasVersion:  true,
					Reason:      "invalid boolean value for extensions." + ext,
				}
			}
		case "partialclone":
			if ent.Valueless {
				return &repository.UnsupportedFormatError{
					Location:    locName,
					Declaration: "extensions.partialClone",
					Version:     1,
					HasVersion:  true,
					Reason:      "extensions.partialClone requires a value",
				}
			}
		case "objectformat", "compatobjectformat":
			if ent.Valueless {
				return &repository.UnsupportedFormatError{
					Location:    locName,
					Declaration: "extensions." + ext,
					Version:     1,
					HasVersion:  true,
					Reason:      "extensions." + ext + " requires a hash format name",
				}
			}
			if f, fErr := object.ParseFormat(ent.Value); fErr != nil || !f.Valid() {
				return &repository.UnsupportedFormatError{
					Location:    locName,
					Declaration: "extensions." + ext,
					Value:       ent.Value,
					Version:     1,
					HasVersion:  true,
					Reason:      fmt.Sprintf("unknown object format %q", ent.Value),
				}
			}
		case "refstorage":
			if ent.Valueless {
				return &repository.UnsupportedFormatError{
					Location:    locName,
					Declaration: "extensions.refStorage",
					Version:     1,
					HasVersion:  true,
					Reason:      "extensions.refStorage requires a value",
				}
			}
			if _, _, _, pErr := gitdir.ParseRefStorageURI(ent.Value); pErr != nil {
				return &repository.UnsupportedFormatError{
					Location:    locName,
					Declaration: "extensions.refStorage",
					Value:       ent.Value,
					Version:     1,
					HasVersion:  true,
					Reason:      pErr.Error(),
				}
			}
		default:
			return &repository.UnsupportedFormatError{
				Location:    locName,
				Declaration: "extensions." + ext,
				Value:       ent.Value,
				Version:     1,
				HasVersion:  true,
				Reason:      "enabling repositoryformatversion=1 would activate unrecognized extension " + ext,
			}
		}
	}
	return nil
}

// EnableSubmodulePathConfigExtension atomically publishes
// `core.repositoryformatversion=1` and `extensions.submodulePathConfig=true` in
// [config.ScopeLocal].
func (s *SubmoduleConfigStore) EnableSubmodulePathConfigExtension(ctx context.Context, waitBound time.Duration) error {
	if err := s.checkReady(ctx, "SubmoduleConfigStore.EnableSubmodulePathConfigExtension"); err != nil {
		return err
	}
	wb, err := s.effectiveWaitBound(waitBound)
	if err != nil {
		return err
	}
	if ed := s.customEditor(); ed != nil {
		_, err = ed.Edit(
			ctx,
			config.ScopeLocal,
			config.EditOp{
				Kind:  config.EditReplaceAll,
				Key:   config.MustNewKey("core", "", "repositoryformatversion"),
				Value: "1",
			},
			config.EditOp{
				Kind:  config.EditReplaceAll,
				Key:   config.MustNewKey("extensions", "", "submodulePathConfig"),
				Value: "true",
			},
		)
		return err
	}
	if s.opts.CommonDir == "" {
		return &object.CapabilityUnavailableError{
			Capability: "common-dir",
			Subject:    "SubmoduleConfigStore.EnableSubmodulePathConfigExtension",
		}
	}
	companionPID := 0
	if s.opts.Edit.LockfilePID && s.opts.Edit.PID > 0 {
		companionPID = s.opts.Edit.PID
	}
	return gitdir.EnableSubmodulePathConfig(ctx, s.opts.CommonDir, gitdir.ConfigWriteOptions{
		WaitBound:    wb,
		Perm:         s.opts.Edit.Perm,
		CompanionPID: companionPID,
	})
}

// ReadLocalRemotes reads configured `remote.<name>.url` lists and
// `branch.<name>.remote` tracking entries from s's own [config.ScopeLocal]
// configuration without requiring an OS directory path.
func (s *SubmoduleConfigStore) ReadLocalRemotes(ctx context.Context) (remoteURLs map[string][]string, branchRemote map[string]string, err error) {
	if err := s.checkReady(ctx, "SubmoduleConfigStore.ReadLocalRemotes"); err != nil {
		return nil, nil, err
	}
	var src config.Source
	var ok bool
	if loader := s.customLoader(); loader != nil {
		src, ok, err = loader.LoadSource(ctx, config.ScopeLocal)
		if err != nil {
			return nil, nil, err
		}
	} else if commonCfg := s.commonConfigPath(); commonCfg != "" {
		src, ok, err = cfgfile.Load(ctx, commonCfg, config.ScopeLocal, true)
		if err != nil {
			return nil, nil, err
		}
	}
	return parseLocalRemoteAndBranchMaps(src, ok)
}

func parseLocalRemoteAndBranchMaps(src config.Source, ok bool) (map[string][]string, map[string]string, error) {
	remoteURLs := make(map[string][]string)
	branchRemote := make(map[string]string)
	if !ok {
		return remoteURLs, branchRemote, nil
	}
	for _, entry := range src.Entries {
		if entry.Key.Section() == "remote" && entry.Key.HasSubsection() && entry.Key.Name() == "url" {
			u, sErr := entry.StringValue()
			if sErr != nil {
				return nil, nil, sErr
			}
			rName := entry.Key.Subsection()
			remoteURLs[rName] = append(remoteURLs[rName], u)
		} else if entry.Key.Section() == "branch" && entry.Key.HasSubsection() && entry.Key.Name() == "remote" {
			r, sErr := entry.StringValue()
			if sErr != nil {
				return nil, nil, sErr
			}
			branchRemote[entry.Key.Subsection()] = r
		}
	}
	return remoteURLs, branchRemote, nil
}

// SetLocalRemoteURL atomically sets `remote.<remoteName>.url` in s's own
// [config.ScopeLocal] configuration without requiring an OS directory path.
func (s *SubmoduleConfigStore) SetLocalRemoteURL(ctx context.Context, remoteName, newURL string, waitBound time.Duration) error {
	if err := s.checkReady(ctx, "SubmoduleConfigStore.SetLocalRemoteURL"); err != nil {
		return err
	}
	wb, err := s.effectiveWaitBound(waitBound)
	if err != nil {
		return err
	}
	if remoteName == "" {
		return &submodule.LifecycleRefusedError{
			Check:  "remote-name",
			Detail: "remote name must not be empty",
		}
	}
	urlKey, kErr := config.NewKey("remote", remoteName, "url")
	if kErr != nil {
		return kErr
	}
	op := config.EditOp{
		Kind:     config.EditReplaceAll,
		Key:      urlKey,
		Value:    newURL,
		Selector: config.SelectAllValues(),
	}
	if ed := s.customEditor(); ed != nil {
		_, err = ed.Edit(ctx, config.ScopeLocal, op)
		return err
	}
	cfgPath := s.commonConfigPath()
	if cfgPath == "" {
		return &object.CapabilityUnavailableError{
			Capability: "local-config-path",
			Subject:    "SubmoduleConfigStore.SetLocalRemoteURL",
		}
	}
	editOpts := s.opts.Edit
	editOpts.Scope = config.ScopeLocal
	editOpts.WaitBound = wb
	editOpts.CreateParents = true
	_, err = cfgfile.EditFile(ctx, cfgPath, editOpts, op)
	return err
}
