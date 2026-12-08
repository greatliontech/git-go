package stores_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	cfgfile "github.com/greatliontech/git-go/config/file"
	cfgstores "github.com/greatliontech/git-go/config/stores"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/rules/submodule"
	"pgregory.net/rapid"
)

func TestSubmoduleConfigStoreReadWriteWorktreeScopeAndMigrate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	defOpts := cfgstores.DefaultSubmoduleConfigStoreOptions()
	if defOpts.CommonDir != "" || defOpts.GitDir != "" {
		t.Fatalf("unexpected DefaultSubmoduleConfigStoreOptions: %+v", defOpts)
	}

	dir := t.TempDir()
	repo, err := gitdir.Init(ctx, dir, gitdir.DefaultInitOptions())
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	if reg, ok := gitdir.RegistryOf(repo); ok {
		defer func() { _ = reg.Close() }()
	}
	commonDir := filepath.Join(dir, ".git")

	globalSrc, err := config.Parse([]byte(`
[url "https://mirror.example.invalid/"]
	insteadOf = https://upstream.example.invalid/
`), config.Origin{Scope: config.ScopeGlobal, Kind: config.OriginKindFile, Name: "global"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = cfgfile.EditFile(ctx, filepath.Join(commonDir, "config"), cfgfile.EditOptions{
		Scope:     config.ScopeLocal,
		WaitBound: time.Second,
	}, config.EditOp{
		Kind:  config.EditSet,
		Key:   config.MustNewKey("remote", "custom", "url"),
		Value: "https://upstream.example.invalid/parent.git",
	})
	if err != nil {
		t.Fatal(err)
	}

	store := cfgstores.NewSubmoduleConfigStore(cfgstores.SubmoduleConfigStoreOptions{
		CommonDir:   commonDir,
		GitDir:      commonDir,
		BaseSources: []config.Source{globalSrc},
		Edit: cfgfile.EditOptions{
			WaitBound: time.Second,
		},
	})

	// Sole remote + insteadOf rewrite resolution.
	defRem, err := store.ResolveDefaultRemote(ctx, reference.Name{})
	if err != nil || defRem.Name != "custom" || defRem.URL != opt.Of("https://mirror.example.invalid/parent.git") {
		t.Fatalf("ResolveDefaultRemote = (%+v, %v)", defRem, err)
	}

	// Set values in common local config, then enable submodulePathConfig and lookup gitdir.
	if err := store.SetSubmoduleValues(ctx, submodule.ValuesPatch{
		Name:      "subA",
		URL:       opt.Of("https://mirror.example.invalid/subA.git"),
		Update:    opt.Of(submodule.UpdateStrategy{Kind: submodule.UpdateRebase}),
		Active:    opt.ToggleTrue,
		GitDir:    opt.Of(".git/modules/subA"),
		WaitBound: time.Second,
	}); err != nil {
		t.Fatalf("SetSubmoduleValues: %v", err)
	}
	if err := store.PrecheckSubmodulePathConfigMigration(ctx); err != nil {
		t.Fatalf("PrecheckSubmodulePathConfigMigration: %v", err)
	}
	if err := store.EnableSubmodulePathConfigExtension(ctx, time.Second); err != nil {
		t.Fatalf("EnableSubmodulePathConfigExtension: %v", err)
	}
	flags, err := store.ReadLayoutFlags(ctx)
	if err != nil || !flags.SubmodulePathConfig || flags.WorktreeConfig {
		t.Fatalf("ReadLayoutFlags = (%+v, err=%v)", flags, err)
	}

	gotGitDir, err := store.LookupGitDir(ctx, "subA")
	if err != nil || gotGitDir.Mapping != ".git/modules/subA" {
		t.Fatalf("LookupGitDir = %+v, err=%v", gotGitDir, err)
	}
	allDirs, err := store.ListGitDirs(ctx)
	if err != nil || allDirs["subA"] != ".git/modules/subA" {
		t.Fatalf("ListGitDirs = %v, err=%v", allDirs, err)
	}

	decl := submodule.Declaration{
		Name:    "subA",
		Path:    "libs/subA",
		HasPath: true,
		URL:     "../subA.git",
		HasURL:  true,
		Branch:  "main",
	}
	st, err := store.ResolveSubmoduleState(ctx, decl, "libs/subA", nil)
	if err != nil || !st.Active || !st.HasActive || !st.HasURL || !st.HasConfiguredURL || st.URL != "https://mirror.example.invalid/subA.git" ||
		!st.HasConfiguredUpdate || st.Update.Kind != submodule.UpdateRebase || st.HasConfiguredBranch || st.Branch != "" {
		t.Fatalf("ResolveSubmoduleState unexpected: %+v err=%v", st, err)
	}

	// ReadLocalRemotes / SetLocalRemoteURL & OpenChildStore.
	childStore := store.OpenChildStore(commonDir, commonDir)
	if err := childStore.SetLocalRemoteURL(ctx, "origin", "https://example.invalid/origin.git", time.Second); err != nil {
		t.Fatalf("SetLocalRemoteURL: %v", err)
	}
	remMap, _, err := childStore.ReadLocalRemotes(ctx)
	if err != nil || !slices.Equal(remMap["origin"], []string{"https://example.invalid/origin.git"}) {
		t.Fatalf("ReadLocalRemotes = %v, err=%v", remMap, err)
	}
	if _, cErr := childStore.ReadLayoutFlags(ctx); cErr != nil {
		t.Fatalf("childStore.ReadLayoutFlags: %v", cErr)
	}

	// Invalid unset UpdateStrategy with Update set is refused, as is invalid Toggle.
	if uErr := store.SetSubmoduleValues(ctx, submodule.ValuesPatch{
		Name:      "subA",
		Update:    opt.Of(submodule.UpdateStrategy{}),
		WaitBound: time.Second,
	}); !errors.Is(uErr, submodule.ErrLifecycleRefused) {
		t.Fatalf("expected ErrLifecycleRefused on unset UpdateStrategy, got %v", uErr)
	}
	if aErr := store.SetSubmoduleValues(ctx, submodule.ValuesPatch{
		Name:      "subA",
		Active:    opt.Toggle(99),
		WaitBound: time.Second,
	}); !errors.Is(aErr, submodule.ErrLifecycleRefused) {
		t.Fatalf("expected ErrLifecycleRefused on invalid Active toggle, got %v", aErr)
	}

	// Worktree scope refused when extensions.worktreeConfig is false.
	if wErr := store.SetSubmoduleValues(ctx, submodule.ValuesPatch{
		Name:          "subA",
		WorktreeScope: true,
		GitDir:        opt.Of(".git/modules/subA"),
		WaitBound:     time.Second,
	}); !errors.Is(wErr, submodule.ErrLifecycleRefused) {
		t.Fatalf("expected ErrLifecycleRefused without worktreeConfig, got %v", wErr)
	}

	// Enable worktreeConfig and verify worktree-scoped write and removal.
	if err := gitdir.EnableWorktreeConfig(ctx, commonDir, gitdir.ConfigWriteOptions{WaitBound: time.Second}); err != nil {
		t.Fatalf("EnableWorktreeConfig: %v", err)
	}
	if err := store.SetSubmoduleValues(ctx, submodule.ValuesPatch{
		Name:          "subWT",
		WorktreeScope: true,
		GitDir:        opt.Of(".git/modules/subWT"),
		WaitBound:     time.Second,
	}); err != nil {
		t.Fatalf("SetSubmoduleValues(worktreeScope=true): %v", err)
	}
	wtGitDir, err := store.LookupGitDir(ctx, "subWT")
	if err != nil || wtGitDir.Mapping != ".git/modules/subWT" {
		t.Fatalf("LookupGitDir(subWT) = %+v, err=%v", wtGitDir, err)
	}

	removed, err := store.RemoveSubmoduleSection(ctx, "subA", false, time.Second)
	if err != nil || !removed {
		t.Fatalf("RemoveSubmoduleSection = (%v, %v)", removed, err)
	}
	if _, lErr := store.LookupGitDir(ctx, "subA"); !errors.Is(lErr, config.ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig after removing subA section, got %v", lErr)
	}

	// Explicit zero waitBound (`0`) honors non-blocking acquisition even when store.opts.Edit.WaitBound > 0,
	// failing immediately when `config.lock` is already held rather than blocking for 1s.
	lockPath := filepath.Join(commonDir, "config.lock")
	if err := os.WriteFile(lockPath, []byte("held"), 0o644); err != nil {
		t.Fatal(err)
	}
	startZero := time.Now()
	if zErr := store.SetSubmoduleValues(ctx, submodule.ValuesPatch{
		Name:      "subZero",
		URL:       opt.Of("https://example.invalid/z.git"),
		WaitBound: 0,
	}); zErr == nil {
		t.Fatalf("expected non-blocking lock contention error at waitBound=0")
	}
	if elapsed := time.Since(startZero); elapsed >= 500*time.Millisecond {
		t.Fatalf("waitBound=0 blocked for %v instead of failing non-blocking", elapsed)
	}
	_ = os.Remove(lockPath)

	// Format errors in <CommonDir>/config (e.g. version 1 with unknown extension) propagate from ReadLayoutFlags!
	badDir := filepath.Join(t.TempDir(), "bad")
	badRepo, err := gitdir.Init(ctx, badDir, gitdir.DefaultInitOptions())
	if err != nil {
		t.Fatal(err)
	}
	if badReg, ok := gitdir.RegistryOf(badRepo); ok {
		defer func() { _ = badReg.Close() }()
	}
	if err := os.WriteFile(filepath.Join(badDir, ".git", "config"), []byte("[core]\n\trepositoryformatversion = 1\n[extensions]\n\tunknownExt = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	badStore := store.OpenChildStore(filepath.Join(badDir, ".git"), filepath.Join(badDir, ".git"))
	if _, fErr := badStore.ReadLayoutFlags(ctx); !errors.Is(fErr, gitdir.ErrUnknownExtension) {
		t.Fatalf("expected gitdir.ErrUnknownExtension on unknown v1 extension, got %v", fErr)
	}
}

func TestSubmoduleConfigStoreRoundTripProperty(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		dir := t.TempDir()
		repo, err := gitdir.Init(ctx, dir, gitdir.DefaultInitOptions())
		if err != nil {
			rt.Fatal(err)
		}
		if reg, ok := gitdir.RegistryOf(repo); ok {
			defer func() { _ = reg.Close() }()
		}
		commonDir := filepath.Join(dir, ".git")
		store := cfgstores.NewSubmoduleConfigStore(cfgstores.SubmoduleConfigStoreOptions{
			CommonDir: commonDir,
			GitDir:    commonDir,
			Edit:      cfgfile.EditOptions{WaitBound: time.Second},
		})
		name := rapid.StringMatching(`[a-z]{2,6}`).Draw(rt, "subName")
		urlVal := "https://example.invalid/" + name + ".git"
		activeVal := rapid.Bool().Draw(rt, "active")

		if err := store.SetSubmoduleValues(ctx, submodule.ValuesPatch{
			Name:      name,
			URL:       opt.Of(urlVal),
			Active:    opt.ToggleOf(activeVal),
			GitDir:    opt.Of(".git/modules/" + name),
			WaitBound: time.Second,
		}); err != nil {
			rt.Fatalf("SetSubmoduleValues: %v", err)
		}
		decl := submodule.Declaration{Name: name, Path: name, HasPath: true}
		gotSt, err := store.ResolveSubmoduleState(ctx, decl, name, nil)
		if err != nil || gotSt.Active != activeVal || !gotSt.HasActive || !gotSt.HasConfiguredURL || gotSt.URL != urlVal {
			rt.Fatalf("roundtrip mismatch: got=%+v (want active=%v url=%q), err=%v", gotSt, activeVal, urlVal, err)
		}
		rem, err := store.RemoveSubmoduleSection(ctx, name, false, time.Second)
		if err != nil || !rem {
			rt.Fatalf("RemoveSubmoduleSection = (%v, %v)", rem, err)
		}
	})
}

func TestSubmoduleConfigStoreOverPureMemStoreWithIncludesAndChildStore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	localSrc, err := config.Parse([]byte("[include]\n\tpath = /virtual/extra.cfg\n[remote \"origin\"]\n\turl = https://super.example/repo.git\n"), config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindValue,
		Name:  "mem:local",
	})
	if err != nil {
		t.Fatal(err)
	}
	incSrc, err := config.Parse([]byte("[submodule \"sub1\"]\n\tactive = true\n"), config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindValue,
		Name:  "mem:extra",
	})
	if err != nil {
		t.Fatal(err)
	}
	mem, err := config.NewMemStore(localSrc)
	if err != nil {
		t.Fatal(err)
	}
	childMem, err := config.NewMemStore()
	if err != nil {
		t.Fatal(err)
	}

	store := cfgstores.NewSubmoduleConfigStore(cfgstores.SubmoduleConfigStoreOptions{
		SourceLoader: mem,
		Editor:       mem,
		IncludeLoader: config.IncludeLoaderFunc(func(_ context.Context, _ config.Origin, _, targetPath string) (config.IncludeLoadResult, error) {
			if targetPath == "/virtual/extra.cfg" {
				return config.IncludeLoadResult{Entries: incSrc.Entries, Permitted: true, Found: true}, nil
			}
			return config.IncludeLoadResult{Permitted: true, Found: false}, nil
		}),
	})

	// [include] expands on reload over pure MemStore (CommonDir == "").
	decl := submodule.Declaration{Name: "sub1", Path: "sub1", HasPath: true, URL: "./sub1.git", HasURL: true}
	st1, err := store.ResolveSubmoduleState(ctx, decl, "sub1", nil)
	if err != nil || !st1.Active || !st1.HasActive {
		t.Fatalf("ResolveSubmoduleState(MemStore + include) = (%+v, err=%v)", st1, err)
	}
	if err := store.SetSubmoduleValues(ctx, submodule.ValuesPatch{
		Name:      "sub1",
		URL:       opt.Of("https://super.example/sub1.git"),
		WaitBound: time.Second,
	}); err != nil {
		t.Fatalf("SetSubmoduleValues(MemStore): %v", err)
	}

	// OpenChildConfigStore + ReadLocalRemotes / SetLocalRemoteURL work with zero OS paths!
	childStore := store.OpenChildConfigStore(childMem, childMem)
	if err := childStore.SetLocalRemoteURL(ctx, "origin", "https://super.example/sub1.git", time.Second); err != nil {
		t.Fatalf("SetLocalRemoteURL(OpenChildConfigStore): %v", err)
	}
	rems, _, err := childStore.ReadLocalRemotes(ctx)
	if err != nil || !slices.Equal(rems["origin"], []string{"https://super.example/sub1.git"}) {
		t.Fatalf("ReadLocalRemotes = (%v, %v)", rems, err)
	}

	// Split-backend (`CommonDir != ""` + `SourceLoader`/`Editor`) reads/writes `extensions.*` strictly in `ScopeLocal`,
	// evaluates `[includeIf "onbranch:..."]` by default, and rejects unsupported format versions in PrecheckSubmodulePathConfigMigration!
	splitGitDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(splitGitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(splitGitDir, "branch.inc"), []byte("[submodule \"sub1\"]\n\tbranch = release\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	globalBase, err := config.Parse([]byte("[extensions]\n\tsubmodulePathConfig = true\n"), config.Origin{
		Scope: config.ScopeGlobal,
		Kind:  config.OriginKindValue,
		Name:  "mem:global",
	})
	if err != nil {
		t.Fatal(err)
	}
	splitLocalSrc, err := config.Parse([]byte("[includeIf \"onbranch:main\"]\n\tpath = branch.inc\n"), config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindFile,
		Name:  filepath.Join(splitGitDir, "config"),
	})
	if err != nil {
		t.Fatal(err)
	}
	splitMem, err := config.NewMemStore(splitLocalSrc)
	if err != nil {
		t.Fatal(err)
	}
	splitStore := cfgstores.NewSubmoduleConfigStore(cfgstores.SubmoduleConfigStoreOptions{
		CommonDir:    splitGitDir,
		GitDir:       splitGitDir,
		SourceLoader: splitMem,
		Editor:       splitMem,
		BaseSources:  []config.Source{globalBase},
	})
	splitFlags, err := splitStore.ReadLayoutFlags(ctx)
	if err != nil || splitFlags.SubmodulePathConfig {
		t.Fatalf("ReadLayoutFlags must ignore global extensions.submodulePathConfig: got (%+v, %v)", splitFlags, err)
	}
	splitSt, err := splitStore.ResolveSubmoduleState(ctx, decl, "sub1", nil)
	if err != nil || !splitSt.HasConfiguredBranch || splitSt.Branch != "release" {
		t.Fatalf("ResolveSubmoduleState([includeIf onbranch:main]) = (%+v, err=%v)", splitSt, err)
	}
	if err := splitStore.EnableSubmodulePathConfigExtension(ctx, time.Second); err != nil {
		t.Fatalf("EnableSubmodulePathConfigExtension(split): %v", err)
	}
	splitFlagsAfter, err := splitStore.ReadLayoutFlags(ctx)
	if err != nil || !splitFlagsAfter.SubmodulePathConfig {
		t.Fatalf("ReadLayoutFlags after split EnableSubmodulePathConfigExtension = (%+v, %v), want SubmodulePathConfig=true", splitFlagsAfter, err)
	}

	// PrecheckSubmodulePathConfigMigration rejects unsupported core.repositoryformatversion=2 with ErrUnsupportedFormat!
	if _, err := splitMem.Edit(ctx, config.ScopeLocal, config.EditOp{
		Kind:  config.EditReplaceAll,
		Key:   config.MustNewKey("core", "", "repositoryformatversion"),
		Value: "2",
	}); err != nil {
		t.Fatal(err)
	}
	if pErr := splitStore.PrecheckSubmodulePathConfigMigration(ctx); !errors.Is(pErr, repository.ErrUnsupportedFormat) {
		t.Fatalf("PrecheckSubmodulePathConfigMigration(version=2) = %v, want repository.ErrUnsupportedFormat", pErr)
	}
}
