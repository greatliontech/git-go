package stores_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/config"
	cfgstores "github.com/greatliontech/git-go/config/stores"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestAdaptTrustCheckerAndTranslateDiscoverOptions(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-path-inputs",
		"REQ-repository-directory-ceiling-environment",
		"REQ-repository-directory-filesystem-stop",
		"REQ-repository-directory-implicit-worktree",
		"REQ-repository-directory-ownership",
		"REQ-repository-directory-safe-directory",
		"REQ-repository-directory-safe-bare",
		"REQ-repository-directory-safe-bare-invalid",
	)

	ctx := context.Background()
	if cfgstores.AdaptTrustChecker(nil) != nil {
		t.Fatal("AdaptTrustChecker(nil) != nil")
	}

	var observed host.CandidateRepo
	tf := cfgstores.AdaptTrustChecker(host.TrustCheckerFunc(func(_ context.Context, c host.CandidateRepo) error {
		observed = c
		return nil
	}))
	if err := tf(ctx, gitdir.Candidate{
		Path:             "/repo",
		GitDir:           "/repo/.git",
		WorktreeRoot:     "/repo",
		GitFile:          "/repo/.gitfile",
		StartingDir:      "/repo/sub",
		IsBare:           false,
		InPlaceDiscovery: true,
	}); err != nil {
		t.Fatalf("adapted TrustFunc: %v", err)
	}
	if observed.Path != "/repo" || observed.GitDir != "/repo/.git" || !observed.InPlaceDiscovery {
		t.Fatalf("adapted CandidateRepo = %+v", observed)
	}

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on nil ctx in TranslateDiscoverOptions")
			}
		}()
		//nolint:staticcheck // Deliberate nil context check.
		_, _ = cfgstores.TranslateDiscoverOptions(nil, host.Environment{}, nil)
	}()

	// Real filesystem discovery with GIT_TEST_ASSUME_DIFFERENT_OWNER, safe.directory, and safe.bareRepository=explicit!
	root := realTempDir(t)
	workRepoDir := filepath.Join(root, "work")
	subDir := filepath.Join(workRepoDir, "nested")
	repo, err := gitdir.Init(ctx, workRepoDir, gitdir.DefaultInitOptions())
	if err != nil {
		t.Fatalf("gitdir.Init(work): %v", err)
	}
	_ = gitdir.Close(repo)
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	dubiousEnv := host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{
			"GIT_TEST_ASSUME_DIFFERENT_OWNER": "1",
		},
	})
	discOptsUntrusted, err := cfgstores.TranslateDiscoverOptions(ctx, dubiousEnv, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gitdir.Discover(ctx, subDir, discOptsUntrusted); !errors.Is(err, host.ErrUntrusted) {
		t.Fatalf("Discover(dubious owner without safe.directory) = %v, want env.ErrUntrusted", err)
	}

	safeView := makeConfigView(t, config.Entry{
		Key:    config.MustNewKey("safe", "", "directory"),
		Value:  workRepoDir,
		Origin: config.Origin{Scope: config.ScopeGlobal, Kind: config.OriginKindFile, Name: "gitconfig"},
	})
	discOptsTrusted, err := cfgstores.TranslateDiscoverOptions(ctx, dubiousEnv, safeView)
	if err != nil {
		t.Fatal(err)
	}
	layout, err := gitdir.Discover(ctx, subDir, discOptsTrusted)
	if err != nil {
		t.Fatalf("Discover(with safe.directory): %v", err)
	}
	if layout.WorktreeRoot != workRepoDir {
		t.Fatalf("layout.WorktreeRoot = %q, want %q", layout.WorktreeRoot, workRepoDir)
	}

	// Bare in-place discovery refused by safe.bareRepository=explicit and malformed safe.bareRepository rejected!
	bareDir := filepath.Join(root, "bare.git")
	bareInit := gitdir.DefaultInitOptions()
	bareInit.Bare = true
	bareRepo, err := gitdir.Init(ctx, bareDir, bareInit)
	if err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(bareRepo)

	explicitBareView := makeConfigView(t, config.Entry{
		Key:    config.MustNewKey("safe", "", "bareRepository"),
		Value:  "explicit",
		Origin: config.Origin{Scope: config.ScopeGlobal, Kind: config.OriginKindFile, Name: "gitconfig"},
	})
	discBareOpts, err := cfgstores.TranslateDiscoverOptions(ctx, host.NewEnvironment(host.EnvironmentOptions{}), explicitBareView)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gitdir.Discover(ctx, bareDir, discBareOpts); !errors.Is(err, host.ErrUntrusted) {
		t.Fatalf("Discover(bare, safe.bareRepository=explicit) = %v, want env.ErrUntrusted", err)
	}

	invalidBareView := makeConfigView(t, config.Entry{
		Key:    config.MustNewKey("safe", "", "bareRepository"),
		Value:  "invalid-mode",
		Origin: config.Origin{Scope: config.ScopeGlobal, Kind: config.OriginKindFile, Name: "gitconfig"},
	})
	discBadBareOpts, err := cfgstores.TranslateDiscoverOptions(ctx, host.NewEnvironment(host.EnvironmentOptions{}), invalidBareView)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gitdir.Discover(ctx, bareDir, discBadBareOpts); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("Discover(bare, safe.bareRepository=invalid-mode) = %v, want config.ErrInvalidConfig", err)
	}
}

func TestTranslateOpenOptionsDurabilityHeadTrackingAndBackendOverride(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-ref-environment",
		"REQ-repository-durability-translation",
	)

	ctx := context.Background()
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on nil ctx in TranslateOpenOptions")
			}
		}()
		//nolint:staticcheck // Deliberate nil context check.
		_, _ = cfgstores.TranslateOpenOptions(nil, nil, host.Environment{}, lockfile.PIDLockOptions{})
	}()

	view := makeConfigView(t,
		config.Entry{Key: config.MustNewKey("core", "", "lockfilePid"), Value: "true", Origin: config.Origin{Scope: config.ScopeGlobal}},
		config.Entry{Key: config.MustNewKey("core", "", "sharedRepository"), Value: "group", Origin: config.Origin{Scope: config.ScopeGlobal}},
		config.Entry{Key: config.MustNewKey("core", "", "fsync"), Value: "objects,reference", Origin: config.Origin{Scope: config.ScopeGlobal}},
		config.Entry{Key: config.MustNewKey("core", "", "fsyncMethod"), Value: "fsync", Origin: config.Origin{Scope: config.ScopeGlobal}},
	)
	e := host.NewEnvironment(host.EnvironmentOptions{
		PID: 4242,
		Env: map[string]string{
			"GIT_REFERENCE_BACKEND": "reftable:///tmp/ext-refs",
		},
	})
	openOpts, err := cfgstores.TranslateOpenOptions(ctx, view, e, e.PIDLockOptions())
	if err != nil {
		t.Fatalf("TranslateOpenOptions: %v", err)
	}
	if openOpts.RefBackend != gitdir.RefBackendReftable || openOpts.RefStoragePayload != opt.Of("/tmp/ext-refs") {
		t.Fatalf("RefBackend/RefStoragePayload = (%v, %v)", openOpts.RefBackend, openOpts.RefStoragePayload)
	}
	if openOpts.RefStorageOrigin != (urlpolicy.Origin{Kind: urlpolicy.OriginEnvironment, Key: "GIT_REFERENCE_BACKEND"}) {
		t.Fatalf("RefStorageOrigin = %+v", openOpts.RefStorageOrigin)
	}
	if openOpts.References.Files.TrackedSymref.String() != "HEAD" ||
		openOpts.References.Files.RetargetSymref.String() != "HEAD" ||
		openOpts.References.Reftable.TrackedSymref.String() != "HEAD" ||
		openOpts.References.Reftable.RetargetSymref.String() != "HEAD" {
		t.Fatalf("TrackedSymref/RetargetSymref = (files=%v/%v, reftable=%v/%v), want HEAD",
			openOpts.References.Files.TrackedSymref, openOpts.References.Files.RetargetSymref,
			openOpts.References.Reftable.TrackedSymref, openOpts.References.Reftable.RetargetSymref)
	}
	if openOpts.References.Files.CompanionPID != 4242 ||
		openOpts.References.Reftable.CompanionPID != 4242 ||
		openOpts.Objects.CompanionPID != 4242 {
		t.Fatalf("CompanionPID = (files=%d, reftable=%d, objs=%d), want 4242",
			openOpts.References.Files.CompanionPID, openOpts.References.Reftable.CompanionPID, openOpts.Objects.CompanionPID)
	}
	if openOpts.TreeSupplier == nil || openOpts.Trust == nil {
		t.Fatal("TreeSupplier and Trust must be populated")
	}

	// Unknown GIT_REFERENCE_BACKEND fails with *repository.UnsupportedFormatError naming GIT_REFERENCE_BACKEND.
	badEnv := host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{"GIT_REFERENCE_BACKEND": "sqlite:///db"},
	})
	_, badErr := cfgstores.TranslateOpenOptions(ctx, nil, badEnv, lockfile.PIDLockOptions{})
	var ufErr *repository.UnsupportedFormatError
	if !errors.Is(badErr, repository.ErrUnsupportedFormat) || !errors.As(badErr, &ufErr) || ufErr.Declaration != "GIT_REFERENCE_BACKEND" {
		t.Fatalf("TranslateOpenOptions(bad GIT_REFERENCE_BACKEND) = %v (%+v), want UnsupportedFormatError(GIT_REFERENCE_BACKEND)", badErr, ufErr)
	}
}

func TestTranslateInitOptionsPrecedenceWarningsAndSubmoduleConfig(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-create-defaults",
		"REQ-repository-directory-create-default-config",
		"REQ-repository-directory-create-default-invalid",
		"REQ-repository-directory-create-submodule-config",
	)

	ctx := context.Background()

	// 1. Source-order config evaluation + local/worktree scope filtering + unknown-format warnings!
	sysOrigin := config.Origin{Scope: config.ScopeSystem, Kind: config.OriginKindFile, Name: "/etc/gitconfig", Line: 2}
	globOrigin := config.Origin{Scope: config.ScopeGlobal, Kind: config.OriginKindFile, Name: "/home/u/.gitconfig", Line: 7}
	localOrigin := config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: ".git/config", Line: 1}

	mixedView := makeConfigView(t,
		config.Entry{Key: config.MustNewKey("init", "", "defaultObjectFormat"), Value: "sha256", Origin: sysOrigin},
		config.Entry{Key: config.MustNewKey("init", "", "defaultObjectFormat"), Value: "blake3", Origin: globOrigin}, // clears sha256 -> warns -> falls back to sha1!
		config.Entry{Key: config.MustNewKey("init", "", "defaultRefFormat"), Value: "files", Origin: sysOrigin},
		config.Entry{Key: config.MustNewKey("feature", "", "experimental"), Value: "true", Origin: sysOrigin},                          // ignored while files is set!
		config.Entry{Key: config.MustNewKey("init", "", "defaultRefFormat"), Value: "reftable:///uri-not-allowed", Origin: globOrigin}, // clears files -> warns!
		config.Entry{Key: config.MustNewKey("feature", "", "experimental"), Value: "true", Origin: globOrigin},                         // now sets reftable because default was cleared!
		config.Entry{Key: config.MustNewKey("init", "", "defaultSubmodulePathConfig"), Value: "true", Origin: globOrigin},
		config.Entry{Key: config.MustNewKey("init", "", "defaultBranch"), Value: "trunk", Origin: globOrigin},
		// Local scope entries MUST be ignored!
		config.Entry{Key: config.MustNewKey("init", "", "defaultObjectFormat"), Value: "sha256", Origin: localOrigin},
		config.Entry{Key: config.MustNewKey("init", "", "defaultRefFormat"), Value: "files", Origin: localOrigin},
		config.Entry{Key: config.MustNewKey("init", "", "defaultBranch"), Value: "ignored-local", Origin: localOrigin},
	)

	initOpts, warnings, err := cfgstores.TranslateInitOptions(ctx, mixedView, host.Environment{}, lockfile.PIDLockOptions{}, cfgstores.InitFormatOverrides{})
	if err != nil {
		t.Fatalf("TranslateInitOptions(mixedView): %v", err)
	}
	if len(warnings) != 2 || warnings[0].Value != "blake3" || warnings[1].Value != "reftable:///uri-not-allowed" {
		t.Fatalf("warnings = %+v, want 2 warnings (blake3, reftable:///uri-not-allowed)", warnings)
	}
	if initOpts.Format != object.SHA1 {
		t.Fatalf("Format = %v, want SHA1 after unknown warning fallback", initOpts.Format)
	}
	if initOpts.RefBackend != gitdir.RefBackendReftable {
		t.Fatalf("RefBackend = %v, want RefBackendReftable from post-clear feature.experimental", initOpts.RefBackend)
	}
	if !initOpts.SubmodulePathConfig {
		t.Fatal("SubmodulePathConfig = false, want true")
	}
	if initOpts.InitialBranch.String() != "refs/heads/trunk" {
		t.Fatalf("InitialBranch = %q, want refs/heads/trunk", initOpts.InitialBranch)
	}

	// Explicit init.defaultRefFormat=files is NOT overridden by a subsequent feature.experimental=true!
	filesPlusExpView := makeConfigView(t,
		config.Entry{Key: config.MustNewKey("init", "", "defaultRefFormat"), Value: "files", Origin: sysOrigin},
		config.Entry{Key: config.MustNewKey("feature", "", "experimental"), Value: "true", Origin: globOrigin},
	)
	filesPlusExpOpts, _, err := cfgstores.TranslateInitOptions(ctx, filesPlusExpView, host.Environment{}, lockfile.PIDLockOptions{}, cfgstores.InitFormatOverrides{})
	if err != nil || filesPlusExpOpts.RefBackend != gitdir.RefBackendFiles {
		t.Fatalf("TranslateInitOptions(files + experimental=true) = (%v, %v), want RefBackendFiles", filesPlusExpOpts.RefBackend, err)
	}

	// 2. GIT_DEFAULT_REF_FORMAT is validated BEFORE GIT_REFERENCE_BACKEND unless explicit RefBackend override is set!
	envBoth := host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{
			"GIT_DEFAULT_REF_FORMAT": "reftable:///uri-forbidden-here",
			"GIT_REFERENCE_BACKEND":  "reftable",
		},
	})
	_, _, bothErr := cfgstores.TranslateInitOptions(ctx, nil, envBoth, lockfile.PIDLockOptions{}, cfgstores.InitFormatOverrides{})
	var ufErr *repository.UnsupportedFormatError
	if !errors.Is(bothErr, repository.ErrUnsupportedFormat) || !errors.As(bothErr, &ufErr) || ufErr.Declaration != "GIT_DEFAULT_REF_FORMAT" {
		t.Fatalf("expected GIT_DEFAULT_REF_FORMAT UnsupportedFormatError before GIT_REFERENCE_BACKEND, got %v (%+v)", bothErr, ufErr)
	}

	// Explicit caller RefBackend override bypasses invalid GIT_DEFAULT_REF_FORMAT and GIT_REFERENCE_BACKEND!
	bypassOpts, _, bypassErr := cfgstores.TranslateInitOptions(ctx, nil, envBoth, lockfile.PIDLockOptions{}, cfgstores.InitFormatOverrides{
		RefBackend: gitdir.RefBackendFiles,
	})
	if bypassErr != nil || bypassOpts.RefBackend != gitdir.RefBackendFiles {
		t.Fatalf("explicit RefBackend override failed to bypass env: (%+v, %v)", bypassOpts, bypassErr)
	}

	// Valid GIT_DEFAULT_REF_FORMAT + GIT_REFERENCE_BACKEND URI selects GIT_REFERENCE_BACKEND with payload!
	envValidBoth := host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{
			"GIT_DEFAULT_REF_FORMAT": "files",
			"GIT_REFERENCE_BACKEND":  "reftable:///ext/payload",
			"GIT_DEFAULT_HASH":       "sha256",
		},
	})
	uriOpts, _, uriErr := cfgstores.TranslateInitOptions(ctx, nil, envValidBoth, lockfile.PIDLockOptions{}, cfgstores.InitFormatOverrides{})
	if uriErr != nil {
		t.Fatalf("TranslateInitOptions(valid env URI): %v", uriErr)
	}
	if uriOpts.Format != object.SHA256 || uriOpts.RefBackend != gitdir.RefBackendReftable ||
		uriOpts.RefStoragePayload != opt.Of("/ext/payload") ||
		uriOpts.RefStorageOrigin != (urlpolicy.Origin{Kind: urlpolicy.OriginEnvironment, Key: "GIT_REFERENCE_BACKEND"}) {
		t.Fatalf("uriOpts = %+v", uriOpts)
	}

	// 3. Invalid config (valueless init.defaultObjectFormat, bad feature.experimental bool) and invalid branch!
	valuelessView := makeConfigView(t, config.Entry{
		Key:       config.MustNewKey("init", "", "defaultObjectFormat"),
		Valueless: true,
		Origin:    globOrigin,
	})
	if _, _, err := cfgstores.TranslateInitOptions(ctx, valuelessView, host.Environment{}, lockfile.PIDLockOptions{}, cfgstores.InitFormatOverrides{}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("valueless init.defaultObjectFormat = %v, want config.ErrInvalidConfig", err)
	}

	badBranchView := makeConfigView(t, config.Entry{
		Key:    config.MustNewKey("init", "", "defaultBranch"),
		Value:  "bad..branch",
		Origin: globOrigin,
	})
	if _, _, err := cfgstores.TranslateInitOptions(ctx, badBranchView, host.Environment{}, lockfile.PIDLockOptions{}, cfgstores.InitFormatOverrides{}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("invalid init.defaultBranch = %v, want reference.ErrInvalidName", err)
	}
}

func TestTranslateInitOptionsRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-create-defaults",
		"REQ-repository-directory-create-default-config",
	)
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		cfgHashChoice := rapid.SampledFrom([]string{"", "sha1", "sha256", "unknown-hash"}).Draw(rt, "cfgHash")
		cfgRefChoice := rapid.SampledFrom([]string{"", "files", "reftable", "unknown-ref"}).Draw(rt, "cfgRef")
		expFlag := rapid.Bool().Draw(rt, "experimental")
		envHash := rapid.SampledFrom([]string{"", "sha1", "sha256"}).Draw(rt, "envHash")
		envDefRef := rapid.SampledFrom([]string{"", "files", "reftable"}).Draw(rt, "envDefRef")
		overrideHash := rapid.SampledFrom([]object.Format{object.FormatUnset, object.SHA1, object.SHA256}).Draw(rt, "overrideHash")

		var entries []config.Entry
		origin := config.Origin{Scope: config.ScopeGlobal, Kind: config.OriginKindFile, Name: "gitconfig"}
		wantWarnings := 0
		if cfgHashChoice != "" {
			entries = append(entries, config.Entry{Key: config.MustNewKey("init", "", "defaultObjectFormat"), Value: cfgHashChoice, Origin: origin})
			if cfgHashChoice == "unknown-hash" {
				wantWarnings++
			}
		}
		if cfgRefChoice != "" {
			entries = append(entries, config.Entry{Key: config.MustNewKey("init", "", "defaultRefFormat"), Value: cfgRefChoice, Origin: origin})
			if cfgRefChoice == "unknown-ref" {
				wantWarnings++
			}
		}
		if expFlag {
			entries = append(entries, config.Entry{Key: config.MustNewKey("feature", "", "experimental"), Value: "true", Origin: origin})
		}

		envMap := make(map[string]string)
		if envHash != "" {
			envMap["GIT_DEFAULT_HASH"] = envHash
		}
		if envDefRef != "" {
			envMap["GIT_DEFAULT_REF_FORMAT"] = envDefRef
		}

		opts, warnings, err := cfgstores.TranslateInitOptions(
			ctx,
			makeConfigView(t, entries...),
			host.NewEnvironment(host.EnvironmentOptions{Env: envMap}),
			lockfile.PIDLockOptions{},
			cfgstores.InitFormatOverrides{Format: overrideHash},
		)
		if err != nil {
			rt.Fatalf("TranslateInitOptions: %v", err)
		}
		if len(warnings) != wantWarnings {
			rt.Fatalf("len(warnings) = %d, want %d", len(warnings), wantWarnings)
		}

		wantFmt := object.SHA1
		if overrideHash.Valid() {
			wantFmt = overrideHash
		} else if envHash == "sha256" {
			wantFmt = object.SHA256
		} else if envHash == "" && cfgHashChoice == "sha256" {
			wantFmt = object.SHA256
		}
		if opts.Format != wantFmt {
			rt.Fatalf("Format = %v, want %v", opts.Format, wantFmt)
		}

		wantRef := gitdir.RefBackendFiles
		if envDefRef == "reftable" {
			wantRef = gitdir.RefBackendReftable
		} else if envDefRef == "" {
			if cfgRefChoice == "reftable" || (cfgRefChoice != "files" && expFlag) {
				wantRef = gitdir.RefBackendReftable
			}
		}
		if !slices.Contains([]gitdir.RefBackend{gitdir.RefBackendFiles, gitdir.RefBackendReftable}, opts.RefBackend) || opts.RefBackend != wantRef {
			rt.Fatalf("RefBackend = %v, want %v", opts.RefBackend, wantRef)
		}
	})
}

func TestTranslateGitdirEmptyEnvSingleSourceAndOverrideValidation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-path-inputs",
		"REQ-repository-directory-git-dir",
		"REQ-repository-directory-object-override",
		"REQ-repository-directory-common-override",
		"REQ-repository-directory-worktree-location",
		"REQ-repository-directory-create-defaults",
		"REQ-repository-directory-create-submodule-config",
		"REQ-repository-durability-translation",
	)
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	// 1. Upfront InitFormatOverrides validation runs BEFORE ctx.Err()!
	badOverrides := []cfgstores.InitFormatOverrides{
		{RefStoragePayload: opt.Of("")},
		{RefStoragePayload: opt.Of("/tmp/payload")},
		{SubmodulePathConfig: opt.Toggle(99)},
	}
	for i, ov := range badOverrides {
		_, _, err := cfgstores.TranslateInitOptions(canceledCtx, nil, host.Environment{}, lockfile.PIDLockOptions{}, ov)
		if !errors.Is(err, gitdir.ErrInvalidRepositoryInput) {
			t.Fatalf("badOverrides[%d] (%+v): got %v, want gitdir.ErrInvalidRepositoryInput", i, ov, err)
		}
	}
	plainPayloadOpts, _, err := cfgstores.TranslateInitOptions(ctx, nil, host.Environment{}, lockfile.PIDLockOptions{}, cfgstores.InitFormatOverrides{
		RefBackend:        gitdir.RefBackendReftable,
		RefStoragePayload: opt.Of("/tmp/payload"),
	})
	if err != nil || plainPayloadOpts.RefStoragePayload != opt.Of("/tmp/payload") {
		t.Fatalf("TranslateInitOptions(RefStoragePayload) = (%+v, %v)", plainPayloadOpts, err)
	}

	// 2. Single-source TrackedSymref/RetargetSymref/CompanionPID on Files and Reftable and Index.File.CompanionPID from pidLock.PID.
	lockPIDView := makeConfigView(t, config.Entry{
		Key:    config.MustNewKey("core", "", "lockfilePid"),
		Value:  "true",
		Origin: config.Origin{Scope: config.ScopeGlobal, Kind: config.OriginKindFile, Name: "gitconfig"},
	})
	envDiffPID := host.NewEnvironment(host.EnvironmentOptions{
		PID: 9999,
	})
	openOpts, err := cfgstores.TranslateOpenOptions(ctx, lockPIDView, envDiffPID, lockfile.PIDLockOptions{PID: 4321})
	if err != nil {
		t.Fatalf("TranslateOpenOptions: %v", err)
	}
	if openOpts.References.Files.TrackedSymref.String() != "HEAD" ||
		openOpts.References.Files.RetargetSymref.String() != "HEAD" ||
		openOpts.References.Reftable.TrackedSymref.String() != "HEAD" ||
		openOpts.References.Reftable.RetargetSymref.String() != "HEAD" {
		t.Fatalf("expected TrackedSymref/RetargetSymref=HEAD on Files/Reftable, got %+v", openOpts.References)
	}
	if openOpts.References.Files.CompanionPID != 4321 ||
		openOpts.References.Reftable.CompanionPID != 4321 ||
		openOpts.Index.File.CompanionPID != 4321 {
		t.Fatalf("CompanionPID = (files=%d, reftable=%d, index=%d), want (4321, 4321, 4321)",
			openOpts.References.Files.CompanionPID, openOpts.References.Reftable.CompanionPID, openOpts.Index.File.CompanionPID)
	}
	openOptsZeroPID, err := cfgstores.TranslateOpenOptions(ctx, lockPIDView, envDiffPID, lockfile.PIDLockOptions{PID: 0})
	if err != nil {
		t.Fatalf("TranslateOpenOptions(PID=0): %v", err)
	}
	if openOptsZeroPID.References.Files.CompanionPID != 0 ||
		openOptsZeroPID.References.Reftable.CompanionPID != 0 ||
		openOptsZeroPID.Index.File.CompanionPID != 0 {
		t.Fatalf("CompanionPID with pidLock.PID=0 = (files=%d, reftable=%d, index=%d), want (0, 0, 0)",
			openOptsZeroPID.References.Files.CompanionPID, openOptsZeroPID.References.Reftable.CompanionPID, openOptsZeroPID.Index.File.CompanionPID)
	}

	// 3. Explicit-empty GIT_DIR="", GIT_OBJECT_DIRECTORY="", GIT_COMMON_DIR="", and GIT_WORK_TREE="".
	root := realTempDir(t)
	repoDir := filepath.Join(root, "repo")
	subDir := filepath.Join(repoDir, "sub")
	r, err := gitdir.Init(ctx, repoDir, gitdir.DefaultInitOptions())
	if err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(r)
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	trustAllView := makeConfigView(t, config.Entry{
		Key:    config.MustNewKey("safe", "", "directory"),
		Value:  "*",
		Origin: config.Origin{Scope: config.ScopeGlobal, Kind: config.OriginKindFile, Name: "gitconfig"},
	})
	for _, envKey := range []string{"GIT_DIR", "GIT_OBJECT_DIRECTORY", "GIT_COMMON_DIR"} {
		dOpts, tErr := cfgstores.TranslateDiscoverOptions(ctx, host.NewEnvironment(host.EnvironmentOptions{
			Env: map[string]string{envKey: ""},
		}), trustAllView)
		if tErr != nil {
			t.Fatalf("TranslateDiscoverOptions(%s=\"\"): %v", envKey, tErr)
		}
		if _, dErr := gitdir.Discover(ctx, subDir, dOpts); !errors.Is(dErr, repository.ErrNoRepository) {
			t.Fatalf("Discover(%s=\"\") = %v, want ErrNoRepository", envKey, dErr)
		}
	}
	wtEmptyOpts, err := cfgstores.TranslateDiscoverOptions(ctx, host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{"GIT_WORK_TREE": ""},
	}), trustAllView)
	if err != nil {
		t.Fatal(err)
	}
	if wtEmptyOpts.WorktreeDir != opt.Of("") {
		t.Fatalf("expected WorktreeDir=opt.Of(\"\") for GIT_WORK_TREE=\"\", got %v", wtEmptyOpts.WorktreeDir)
	}
	if _, err := gitdir.Discover(ctx, subDir, wtEmptyOpts); !errors.Is(err, gitdir.ErrInvalidRepositoryInput) {
		t.Fatalf("Discover(GIT_WORK_TREE=\"\") = %v, want gitdir.ErrInvalidRepositoryInput", err)
	}

	// 4. TranslateOpenOptions + MigrateRefFormat preserves Files.MemberFilter so non-member
	//    <gitDir>/GITGUI_EDITMSG and <gitDir>/unrelated_temp stay untouched across files <-> reftable!
	migOpenOpts, err := cfgstores.TranslateOpenOptions(ctx, nil, host.Environment{}, lockfile.PIDLockOptions{})
	if err != nil {
		t.Fatal(err)
	}
	migRepo, err := gitdir.Open(ctx, filepath.Join(repoDir, ".git"), migOpenOpts)
	if err != nil {
		t.Fatalf("Open(migRepo): %v", err)
	}
	defer func() { _ = gitdir.Close(migRepo) }()

	bObj, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("translated-migrate\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := migRepo.Objects().Persist(ctx, bObj); err != nil {
		t.Fatal(err)
	}
	if err := reference.Apply(reference.WithAllowCheckedOut(ctx), migRepo.References(), reference.Update{
		Name: reference.MustNewName("refs/heads/master"),
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(bObj.ID()),
	}); err != nil {
		t.Fatal(err)
	}
	gitGuiMsg := filepath.Join(repoDir, ".git", "GITGUI_EDITMSG")
	unrelatedTmp := filepath.Join(repoDir, ".git", "unrelated_temp")
	if err := os.WriteFile(gitGuiMsg, []byte("gui commit msg\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unrelatedTmp, []byte("temp bytes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitdir.MigrateRefFormat(ctx, migRepo, gitdir.RefBackendReftable, gitdir.DefaultMigrateRefFormatOptions()); err != nil {
		t.Fatalf("MigrateRefFormat(TranslateOpenOptions, files->reftable): %v", err)
	}
	for _, p := range []string{gitGuiMsg, unrelatedTmp} {
		if _, sErr := os.Stat(p); sErr != nil {
			t.Fatalf("TranslateOpenOptions MigrateRefFormat deleted non-member file %s: %v", p, sErr)
		}
	}
	if _, err := gitdir.MigrateRefFormat(ctx, migRepo, gitdir.RefBackendFiles, gitdir.DefaultMigrateRefFormatOptions()); err != nil {
		t.Fatalf("MigrateRefFormat(TranslateOpenOptions, reftable->files): %v", err)
	}
	for _, p := range []string{gitGuiMsg, unrelatedTmp} {
		if _, sErr := os.Stat(p); sErr != nil {
			t.Fatalf("TranslateOpenOptions MigrateRefFormat(reftable->files) disturbed %s: %v", p, sErr)
		}
	}
}

func TestResolveUseReplacementsAndApplyReplacementConfig(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-replace-disable",
		"REQ-replace-opt-in",
	)
	ctx := context.Background()

	// 1. Default TranslateOpenOptions leaves EnableReplacements=false (REQ-replace-opt-in),
	//    while still validating core.useReplaceRefs in view!
	trueView := makeConfigView(t, config.Entry{
		Key:    config.MustNewKey("core", "", "useReplaceRefs"),
		Value:  "true",
		Origin: config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: ".git/config"},
	})
	baseOpen, err := cfgstores.TranslateOpenOptions(ctx, trueView, host.Environment{}, lockfile.PIDLockOptions{})
	if err != nil {
		t.Fatalf("TranslateOpenOptions(useReplaceRefs=true): %v", err)
	}
	if baseOpen.EnableReplacements {
		t.Fatal("TranslateOpenOptions must keep EnableReplacements=false until explicitly opted in")
	}

	badReplaceView := makeConfigView(t, config.Entry{
		Key:    config.MustNewKey("core", "", "useReplaceRefs"),
		Value:  "not-a-bool",
		Origin: config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: ".git/config"},
	})
	if _, err := cfgstores.TranslateOpenOptions(ctx, badReplaceView, host.Environment{}, lockfile.PIDLockOptions{}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("TranslateOpenOptions(bad useReplaceRefs) = %v, want ErrInvalidConfig", err)
	}
	if _, err := cfgstores.ResolveUseReplacements(badReplaceView, host.Environment{}, true); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("ResolveUseReplacements(bad useReplaceRefs, disable=true) = %v, want ErrInvalidConfig", err)
	}
	if _, err := cfgstores.ApplyReplacementConfig(gitdir.DefaultOpenOptions(), badReplaceView, host.Environment{}, false); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("ApplyReplacementConfig(bad useReplaceRefs) = %v, want ErrInvalidConfig", err)
	}

	// 2. Precedence matrix across explicit disable, GIT_NO_REPLACE_OBJECTS (including "" and "0"), and core.useReplaceRefs.
	falseView := makeConfigView(t, config.Entry{
		Key:    config.MustNewKey("core", "", "useReplaceRefs"),
		Value:  "false",
		Origin: config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: ".git/config"},
	})
	for _, tc := range []struct {
		name    string
		view    *config.View
		envMap  map[string]string
		disable bool
		want    bool
	}{
		{name: "default-nil-view", view: nil, envMap: nil, disable: false, want: true},
		{name: "useReplaceRefs-true", view: trueView, envMap: nil, disable: false, want: true},
		{name: "explicit-disable", view: trueView, envMap: nil, disable: true, want: false},
		{name: "env-no-replace-1", view: trueView, envMap: map[string]string{"GIT_NO_REPLACE_OBJECTS": "1"}, disable: false, want: false},
		{name: "env-no-replace-0", view: trueView, envMap: map[string]string{"GIT_NO_REPLACE_OBJECTS": "0"}, disable: false, want: false},
		{name: "env-no-replace-empty", view: trueView, envMap: map[string]string{"GIT_NO_REPLACE_OBJECTS": ""}, disable: false, want: false},
		{name: "config-useReplaceRefs-false", view: falseView, envMap: nil, disable: false, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := host.NewEnvironment(host.EnvironmentOptions{Env: tc.envMap})
			got, err := cfgstores.ResolveUseReplacements(tc.view, e, tc.disable)
			if err != nil || got != tc.want {
				t.Fatalf("ResolveUseReplacements = (%v, %v), want (%v, nil)", got, err, tc.want)
			}
			applied, err := cfgstores.ApplyReplacementConfig(baseOpen, tc.view, e, tc.disable)
			if err != nil || applied.EnableReplacements != tc.want {
				t.Fatalf("ApplyReplacementConfig.EnableReplacements = (%v, %v), want (%v, nil)", applied.EnableReplacements, err, tc.want)
			}
		})
	}

	// 3. End-to-end repository check: disabling replacements uses the unwrapped object.Reader
	//    and leaves stored refs/replace/* untouched!
	repoDir := filepath.Join(realTempDir(t), "repl.git")
	initOpts := gitdir.DefaultInitOptions()
	initOpts.Bare = true
	r, err := gitdir.Init(ctx, repoDir, initOpts)
	if err != nil {
		t.Fatal(err)
	}
	origBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("original-payload\n"))
	replBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("replacement-payload\n"))
	if err := r.Objects().Persist(ctx, origBlob, replBlob); err != nil {
		t.Fatal(err)
	}
	replRef := reference.MustNewName("refs/replace/" + origBlob.ID().String())
	if err := reference.Apply(ctx, r.References(), reference.Update{
		Name: replRef,
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(replBlob.ID()),
	}); err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(r)

	for _, tc := range []struct {
		name        string
		view        *config.View
		envMap      map[string]string
		disable     bool
		wantContent string
	}{
		{name: "enabled", view: trueView, wantContent: "replacement-payload\n"},
		{name: "disabled-by-flag", view: trueView, disable: true, wantContent: "original-payload\n"},
		{name: "disabled-by-empty-env", view: trueView, envMap: map[string]string{"GIT_NO_REPLACE_OBJECTS": ""}, wantContent: "original-payload\n"},
		{name: "disabled-by-config", view: falseView, wantContent: "original-payload\n"},
	} {
		t.Run("repo_"+tc.name, func(t *testing.T) {
			e := host.NewEnvironment(host.EnvironmentOptions{Env: tc.envMap})
			openOpts, err := cfgstores.TranslateOpenOptions(ctx, tc.view, e, lockfile.PIDLockOptions{})
			if err != nil {
				t.Fatal(err)
			}
			openOpts, err = cfgstores.ApplyReplacementConfig(openOpts, tc.view, e, tc.disable)
			if err != nil {
				t.Fatal(err)
			}
			opened, err := gitdir.Open(ctx, repoDir, openOpts)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = gitdir.Close(opened) }()

			gotObj, err := opened.Objects().Object(ctx, origBlob.ID())
			if err != nil {
				t.Fatal(err)
			}
			gotBytes, err := object.ReadAll(ctx, gotObj)
			if err != nil || string(gotBytes) != tc.wantContent {
				t.Fatalf("Object(origBlob) = (%q, %v), want %q", gotBytes, err, tc.wantContent)
			}
			// Stored refs/replace/* must remain intact!
			refVal, err := opened.References().Lookup(ctx, replRef)
			if err != nil || refVal.TargetID() != replBlob.ID() {
				t.Fatalf("refs/replace entry altered: (%v, %v)", refVal, err)
			}
		})
	}
}

func TestDiscoverOptionsFromEnvPureMapping(t *testing.T) {
	t.Parallel()
	discEnv := host.DiscoveryEnv{
		GitDir:             "/repo/.git",
		HasGitDir:          true,
		WorktreeDir:        "/repo",
		HasWorktreeDir:     true,
		CommonDir:          "/common/.git",
		HasCommonDir:       true,
		ObjectsDir:         "/objs",
		HasObjectsDir:      true,
		CeilingDirs:        []string{"/ceil"},
		LiteralCeilingDirs: []string{"/lit"},
		AcrossFilesystem:   true,
		NoImplicitWorktree: true,
	}
	trustCalled := false
	trust := gitdir.TrustFunc(func(_ context.Context, _ gitdir.Candidate) error {
		trustCalled = true
		return nil
	})
	got := cfgstores.DiscoverOptionsFromEnv(discEnv, trust)
	discEnv.CeilingDirs[0] = "mutated"
	discEnv.LiteralCeilingDirs[0] = "mutated"

	if got.GitDir != opt.Of("/repo/.git") || got.WorktreeDir != opt.Of("/repo") || got.CommonDir != opt.Of("/common/.git") || got.ObjectsDir != opt.Of("/objs") ||
		!got.AcrossFilesystem || !got.NoImplicitWorktree || got.CeilingDirs[0] != "/ceil" || got.LiteralCeilingDirs[0] != "/lit" {
		t.Fatalf("DiscoverOptionsFromEnv = %+v", got)
	}
	if err := got.Trust(context.Background(), gitdir.Candidate{Path: "/repo"}); err != nil || !trustCalled {
		t.Fatalf("TrustFunc not wired: (%v, %v)", err, trustCalled)
	}
}

func TestTranslateInitAndOpenOptionsPreserveProtectedViewExclusions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Build an expanded View where global config has a repository-conditioned [includeIf "gitdir:..."]
	// entry setting safe.directory = *: ProtectedView() excludes repository-conditioned entries!
	globalOrigin := config.Origin{Scope: config.ScopeGlobal, Kind: config.OriginKindFile, Name: "/home/alice/.gitconfig"}
	incOrigin := config.Origin{
		Scope: config.ScopeGlobal,
		Kind:  config.OriginKindFile,
		Name:  "/home/alice/repo-cond.inc",
	}
	condSafeEntry := config.Entry{
		Key:    config.MustNewKey("safe", "", "directory"),
		Value:  "*",
		Origin: incOrigin,
	}
	globalInitBranch := config.Entry{
		Key:    config.MustNewKey("init", "", "defaultBranch"),
		Value:  "trunk",
		Origin: globalOrigin,
	}
	expanded := config.NewExpandedView(
		[]config.Entry{globalInitBranch, condSafeEntry},
		nil,
		[]config.Entry{globalInitBranch}, // ProtectedView excludes condSafeEntry!
		nil,
		true,
	)

	root := realTempDir(t)
	workRepoDir := filepath.Join(root, "untrusted-work")
	r, err := gitdir.Init(ctx, workRepoDir, gitdir.DefaultInitOptions())
	if err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(r)

	untrustedEnv := host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{"GIT_TEST_ASSUME_DIFFERENT_OWNER": "1"},
	})
	cand := gitdir.Candidate{
		Path:         workRepoDir,
		GitDir:       filepath.Join(workRepoDir, ".git"),
		CommonDir:    filepath.Join(workRepoDir, ".git"),
		WorktreeRoot: workRepoDir,
	}

	// Both TranslateOpenOptions and TranslateInitOptions (which filters through filterNonRepositoryView)
	// must honor ProtectedView() rather than promoting repository-conditioned entries into safe.directory!
	openOpts, err := cfgstores.TranslateOpenOptions(ctx, &expanded, untrustedEnv, lockfile.PIDLockOptions{})
	if err != nil {
		t.Fatalf("TranslateOpenOptions: %v", err)
	}
	if tErr := openOpts.Trust(ctx, cand); !errors.Is(tErr, host.ErrUntrusted) {
		t.Fatalf("TranslateOpenOptions Trust = %v, want host.ErrUntrusted", tErr)
	}

	initOpts, _, err := cfgstores.TranslateInitOptions(ctx, &expanded, untrustedEnv, lockfile.PIDLockOptions{}, cfgstores.InitFormatOverrides{})
	if err != nil {
		t.Fatalf("TranslateInitOptions: %v", err)
	}
	if initOpts.InitialBranch.String() != "refs/heads/trunk" {
		t.Fatalf("TranslateInitOptions InitialBranch = %q, want refs/heads/trunk", initOpts.InitialBranch)
	}
	if tErr := initOpts.Open.Trust(ctx, cand); !errors.Is(tErr, host.ErrUntrusted) {
		t.Fatalf("TranslateInitOptions Open.Trust = %v, want host.ErrUntrusted", tErr)
	}
}
