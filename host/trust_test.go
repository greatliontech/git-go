package host_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestLikeGitOwnershipAndSafeDirectoryTrust(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-host-trust",
		"REQ-host-trust-refused",
		"REQ-host-trust-exact",
		"REQ-host-like-git-trust",
		"REQ-host-kinds",
		"REQ-host-truthful",
		"REQ-host-error-data",
		"REQ-repository-directory-ownership",
		"REQ-repository-directory-safe-directory",
		"REQ-repository-directory-safe-bare",
		"REQ-repository-directory-safe-bare-invalid",
	)

	ctx := context.Background()
	root := t.TempDir()
	repoWorktree := filepath.Join(root, "projects", "app")
	repoGitDir := filepath.Join(repoWorktree, ".git")

	safeDirKey := config.MustNewKey("safe", "", "directory")
	safeBareKey := config.MustNewKey("safe", "", "bareRepository")

	cand := host.CandidateRepo{
		Path:             repoWorktree,
		GitDir:           repoGitDir,
		WorktreeRoot:     repoWorktree,
		StartingDir:      repoWorktree,
		IsBare:           false,
		InPlaceDiscovery: true,
	}

	// 1. Opening at an exact caller-chosen location skips discovery trust checking (REQ-host-trust-exact),
	// whereas discovery (exact=false) consults the checker or refuses when checker is nil.
	alwaysRefuse := host.TrustCheckerFunc(func(_ context.Context, c host.CandidateRepo) error {
		return &host.UntrustedError{Path: c.Path, Reason: "refused"}
	})
	if err := host.CheckDiscoveryTrust(ctx, true, cand, alwaysRefuse); err != nil {
		t.Fatalf("CheckDiscoveryTrust(exact=true) = %v, want nil", err)
	}
	if err := host.CheckDiscoveryTrust(ctx, true, cand, nil); err != nil {
		t.Fatalf("CheckDiscoveryTrust(exact=true, nil) = %v, want nil", err)
	}
	if err := host.CheckDiscoveryTrust(ctx, false, cand, alwaysRefuse); !errors.Is(err, host.ErrUntrusted) {
		t.Fatalf("CheckDiscoveryTrust(exact=false) = %v, want ErrUntrusted", err)
	}
	if err := host.CheckDiscoveryTrust(ctx, false, cand, nil); !errors.Is(err, host.ErrUntrusted) {
		t.Fatalf("CheckDiscoveryTrust(exact=false, nil) = %v, want ErrUntrusted", err)
	}
	if err := host.TrustAll().CheckTrust(ctx, cand); err != nil {
		t.Fatalf("TrustAll().CheckTrust = %v, want nil", err)
	}

	// Nil context panics with "host:" prefix; canceled context returns ctx.Err() without ErrUntrusted.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := host.TrustAll().CheckTrust(cancelCtx, cand); !errors.Is(err, context.Canceled) || errors.Is(err, host.ErrUntrusted) {
		t.Fatalf("TrustAll(canceled) = %v, want context.Canceled", err)
	}
	if err := host.CheckDiscoveryTrust(cancelCtx, true, cand, host.TrustAll()); !errors.Is(err, context.Canceled) {
		t.Fatalf("CheckDiscoveryTrust(canceled) = %v, want context.Canceled", err)
	}
	assertPanicsWithPrefix(t, "host:", func() {
		//nolint:staticcheck // Deliberate nil context test.
		_ = host.TrustAll().CheckTrust(nil, cand)
	})
	assertPanicsWithPrefix(t, "host:", func() {
		//nolint:staticcheck // Deliberate nil context test.
		_ = host.CheckDiscoveryTrust(nil, false, cand, host.TrustAll())
	})
	assertPanicsWithPrefix(t, "host:", func() {
		//nolint:staticcheck // Deliberate nil context test.
		_ = host.LikeGitOwnershipTrust(host.OwnershipTrustOptions{}).CheckTrust(nil, cand)
	})
	assertPanicsWithPrefix(t, "host:", func() {
		//nolint:staticcheck // Deliberate nil context test.
		_, _ = (host.Environment{}).StatOptional(nil, "/path")
	})

	// 2. Owned by EffectiveUID -> trusted without needing safe.directory.
	envOwned := host.NewEnvironment(host.EnvironmentOptions{
		EffectiveUID: opt.Of[uint32](1000),
		FileOwnerUID: func(string) (uint32, bool, error) { return 1000, true, nil },
	})
	trustOwned := host.LikeGitOwnershipTrust(host.OwnershipTrustOptions{
		Environment: envOwned,
	})
	if err := trustOwned.CheckTrust(ctx, cand); err != nil {
		t.Fatalf("CheckTrust owned by EffectiveUID: %v", err)
	}

	// 3. Root EffectiveUID (0) with matching numeric SUDO_UID -> trusted.
	envSudo := host.NewEnvironment(host.EnvironmentOptions{
		Env:          map[string]string{"SUDO_UID": "1000"},
		EffectiveUID: opt.Of[uint32](0),
		FileOwnerUID: func(string) (uint32, bool, error) { return 1000, true, nil },
	})
	trustSudo := host.LikeGitOwnershipTrust(host.OwnershipTrustOptions{
		Environment: envSudo,
	})
	if err := trustSudo.CheckTrust(ctx, cand); err != nil {
		t.Fatalf("CheckTrust owned by SUDO_UID: %v", err)
	}

	// 4. Different owner or GIT_TEST_ASSUME_DIFFERENT_OWNER=1 without safe.directory -> ErrUntrusted.
	envForeign := host.NewEnvironment(host.EnvironmentOptions{
		EffectiveUID: opt.Of[uint32](1000),
		WorkingDir:   repoWorktree,
		FileOwnerUID: func(string) (uint32, bool, error) { return 2000, true, nil },
	})
	trustForeign := host.LikeGitOwnershipTrust(host.OwnershipTrustOptions{
		Environment: envForeign,
	})
	err := trustForeign.CheckTrust(ctx, cand)
	if !errors.Is(err, host.ErrUntrusted) {
		t.Fatalf("CheckTrust foreign owner err = %v, want ErrUntrusted", err)
	}
	var untrusted *host.UntrustedError
	if !errors.As(err, &untrusted) || untrusted.Path != repoWorktree {
		t.Fatalf("UntrustedError = %+v, want Path=%q", untrusted, repoWorktree)
	}

	// 5. Protected safe.directory exception list:
	// - local scope safe.directory = * MUST BE IGNORED (REQ-config-protected)
	// - empty / valueless resets previous exceptions
	// - prefix/* allows subdirectories
	// - "." allows StartingDir
	localOnlyView := mustBuildConfigView(t, config.ScopeLocal,
		config.Entry{Key: safeDirKey, Value: "*"},
	)
	trustWithLocalWhitelist := host.LikeGitOwnershipTrust(host.OwnershipTrustOptions{
		Environment:   envForeign,
		ProtectedView: localOnlyView,
	})
	if err := trustWithLocalWhitelist.CheckTrust(ctx, cand); !errors.Is(err, host.ErrUntrusted) {
		t.Fatalf("local safe.directory=* must not whitelist repository, got %v", err)
	}

	// Reset followed by prefix/* in global scope allows repoWorktree, while rejecting
	// the prefix directory itself (repositories *below* prefix).
	projectsDir := filepath.Join(root, "projects")
	globalPrefixView := mustBuildConfigView(t, config.ScopeGlobal,
		config.Entry{Key: safeDirKey, Value: "*"},
		config.Entry{Key: safeDirKey, Value: ""},
		config.Entry{Key: safeDirKey, Value: filepath.ToSlash(projectsDir) + "/*"},
	)
	trustPrefix := host.LikeGitOwnershipTrust(host.OwnershipTrustOptions{
		Environment:   envForeign,
		ProtectedView: globalPrefixView,
	})
	if err := trustPrefix.CheckTrust(ctx, cand); err != nil {
		t.Fatalf("CheckTrust with prefix/* exception: %v", err)
	}
	prefixSelfCand := host.CandidateRepo{
		Path:         projectsDir,
		GitDir:       filepath.Join(projectsDir, ".git"),
		WorktreeRoot: projectsDir,
	}
	if err := trustPrefix.CheckTrust(ctx, prefixSelfCand); !errors.Is(err, host.ErrUntrusted) {
		t.Fatalf("CheckTrust on prefix directory itself with prefix/* = %v, want ErrUntrusted", err)
	}

	// Root wildcard "/*" (or "<vol>/*" on Windows) allows any path rooted on that volume.
	rootWildcard := "/*"
	if vol := filepath.VolumeName(root); vol != "" {
		rootWildcard = vol + "/*"
	}
	rootSlashStarView := mustBuildConfigView(t, config.ScopeGlobal,
		config.Entry{Key: safeDirKey, Value: rootWildcard},
	)
	trustRootSlashStar := host.LikeGitOwnershipTrust(host.OwnershipTrustOptions{
		Environment:   envForeign,
		ProtectedView: rootSlashStarView,
	})
	if err := trustRootSlashStar.CheckTrust(ctx, cand); err != nil {
		t.Fatalf("CheckTrust with %s exception: %v", rootWildcard, err)
	}

	// Valueless reset after prefix/* revokes it again.
	globalClearedView := mustBuildConfigView(t, config.ScopeGlobal,
		config.Entry{Key: safeDirKey, Value: filepath.ToSlash(projectsDir) + "/*"},
		config.Entry{Key: safeDirKey, Valueless: true},
	)
	trustCleared := host.LikeGitOwnershipTrust(host.OwnershipTrustOptions{
		Environment:   envForeign,
		ProtectedView: globalClearedView,
	})
	if err := trustCleared.CheckTrust(ctx, cand); !errors.Is(err, host.ErrUntrusted) {
		t.Fatalf("CheckTrust after valueless safe.directory reset = %v, want ErrUntrusted", err)
	}

	// safe.directory = . matches StartingDir.
	globalDotView := mustBuildConfigView(t, config.ScopeGlobal,
		config.Entry{Key: safeDirKey, Value: "."},
	)
	trustDot := host.LikeGitOwnershipTrust(host.OwnershipTrustOptions{
		Environment:   envForeign,
		ProtectedView: globalDotView,
	})
	if err := trustDot.CheckTrust(ctx, cand); err != nil {
		t.Fatalf("CheckTrust with safe.directory = .: %v", err)
	}

	// 6. safe.bareRepository = explicit refuses in-place bare discovery unless path ends in .git
	// or contains /.git/worktrees/ or /.git/modules/.
	bareExplicitView := mustBuildConfigView(t, config.ScopeGlobal,
		config.Entry{Key: safeBareKey, Value: "explicit"},
	)
	trustBareExplicit := host.LikeGitOwnershipTrust(host.OwnershipTrustOptions{
		Environment:   envOwned,
		ProtectedView: bareExplicitView,
	})
	bareCand := host.CandidateRepo{
		Path:             filepath.Join(root, "bare-repo"),
		GitDir:           filepath.Join(root, "bare-repo"),
		IsBare:           true,
		InPlaceDiscovery: true,
	}
	if err := trustBareExplicit.CheckTrust(ctx, bareCand); !errors.Is(err, host.ErrUntrusted) {
		t.Fatalf("safe.bareRepository=explicit on bare-repo = %v, want ErrUntrusted", err)
	}
	dotGitCand := host.CandidateRepo{
		Path:             filepath.Join(root, "work", ".git"),
		GitDir:           filepath.Join(root, "work", ".git"),
		IsBare:           true,
		InPlaceDiscovery: true,
	}
	if err := trustBareExplicit.CheckTrust(ctx, dotGitCand); err != nil {
		t.Fatalf("safe.bareRepository=explicit on .git = %v, want nil", err)
	}

	// Invalid or valueless safe.bareRepository fails with ErrInvalidConfig only when consulted for an in-place bare candidate.
	for _, badBareEntry := range []config.Entry{
		{Key: safeBareKey, Value: "bogus"},
		{Key: safeBareKey, Valueless: true},
	} {
		bareInvalidView := mustBuildConfigView(t, config.ScopeGlobal, badBareEntry)
		trustBareInvalid := host.LikeGitOwnershipTrust(host.OwnershipTrustOptions{
			Environment:   envOwned,
			ProtectedView: bareInvalidView,
		})
		if err := trustBareInvalid.CheckTrust(ctx, cand); err != nil {
			t.Fatalf("non-bare candidate should not fail on invalid safe.bareRepository: %v", err)
		}
		if err := trustBareInvalid.CheckTrust(ctx, bareCand); !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("in-place bare candidate with invalid safe.bareRepository = %v, want ErrInvalidConfig", err)
		}
	}
}

type fakeFileInfo struct {
	name string
	mode fs.FileMode
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return 0 }
func (f fakeFileInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeFileInfo) Sys() any           { return nil }

func TestHermeticSymlinkCanonicalizationAndContextPropagation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-host-like-git-trust",
		"REQ-host-nothing-ambient",
		"REQ-host-truthful",
	)

	ctx := context.Background()
	safeDirKey := config.MustNewKey("safe", "", "directory")

	// Pure virtual paths that do NOT exist on disk.
	virtualSymlinkRoot := filepath.FromSlash("/virtual-hermetic/symlink-projects")
	virtualRealRoot := filepath.FromSlash("/virtual-hermetic/real-projects")
	candViaSymlink := host.CandidateRepo{
		Path:             filepath.Join(virtualSymlinkRoot, "sub", "app"),
		GitDir:           filepath.Join(virtualSymlinkRoot, "sub", "app", ".git"),
		WorktreeRoot:     filepath.Join(virtualSymlinkRoot, "sub", "app"),
		IsBare:           false,
		InPlaceDiscovery: true,
	}

	// 1. Without symlink hooks, NewEnvironment performs pure lexical path cleaning (no OS syscalls),
	// so symlink-projects/sub/app does NOT match real-projects/*.
	realAllowView := mustBuildConfigView(t, config.ScopeGlobal,
		config.Entry{Key: safeDirKey, Value: filepath.ToSlash(virtualRealRoot) + "/*"},
	)
	lexicalEnv := host.NewEnvironment(host.EnvironmentOptions{
		EffectiveUID: opt.Of[uint32](1000),
		FileOwnerUID: func(string) (uint32, bool, error) { return 2000, true, nil },
	})
	lexicalTrust := host.LikeGitOwnershipTrust(host.OwnershipTrustOptions{
		Environment:   lexicalEnv,
		ProtectedView: realAllowView,
	})
	if err := lexicalTrust.CheckTrust(ctx, candViaSymlink); !errors.Is(err, host.ErrUntrusted) {
		t.Fatalf("lexicalCheckTrust without symlink hooks = %v, want ErrUntrusted", err)
	}

	// 2. With injected Lstat / Readlink / EvalSymlinks hooks (still touching zero host files),
	// ancestor symlink resolution maps /virtual-hermetic/symlink-projects/sub/app ->
	// /virtual-hermetic/real-projects/sub/app and matches safe.directory = /virtual-hermetic/real-projects/*.
	hookEnv := host.NewEnvironment(host.EnvironmentOptions{
		EffectiveUID: opt.Of[uint32](1000),
		FileOwnerUID: func(string) (uint32, bool, error) { return 2000, true, nil },
		EvalSymlinks: func(callCtx context.Context, p string) (string, error) {
			if err := callCtx.Err(); err != nil {
				return "", err
			}
			clean := filepath.Clean(p)
			switch clean {
			case filepath.Clean(virtualSymlinkRoot), filepath.Clean(virtualRealRoot):
				return filepath.Clean(virtualRealRoot), nil
			case filepath.FromSlash("/virtual-hermetic"):
				return filepath.FromSlash("/virtual-hermetic"), nil
			default:
				return "", os.ErrNotExist
			}
		},
		Lstat: func(callCtx context.Context, p string) (os.FileInfo, error) {
			if err := callCtx.Err(); err != nil {
				return nil, err
			}
			if filepath.Clean(p) == filepath.Clean(virtualSymlinkRoot) {
				return fakeFileInfo{name: "symlink-projects", mode: fs.ModeSymlink}, nil
			}
			return fakeFileInfo{name: filepath.Base(p), mode: fs.ModeDir}, nil
		},
		Readlink: func(callCtx context.Context, p string) (string, error) {
			if err := callCtx.Err(); err != nil {
				return "", err
			}
			if filepath.Clean(p) == filepath.Clean(virtualSymlinkRoot) {
				return "real-projects", nil
			}
			return "", os.ErrInvalid
		},
	})
	hookTrust := host.LikeGitOwnershipTrust(host.OwnershipTrustOptions{
		Environment:   hookEnv,
		ProtectedView: realAllowView,
	})
	if err := hookTrust.CheckTrust(ctx, candViaSymlink); err != nil {
		t.Fatalf("CheckTrust with injected symlink hooks failed: %v", err)
	}

	// Also verify ancestor symlink resolution when EvalSymlinks is nil and only Lstat + Readlink are supplied.
	lstatOnlyEnv := host.NewEnvironment(host.EnvironmentOptions{
		EffectiveUID: opt.Of[uint32](1000),
		FileOwnerUID: func(string) (uint32, bool, error) { return 2000, true, nil },
		Lstat: func(callCtx context.Context, p string) (os.FileInfo, error) {
			if err := callCtx.Err(); err != nil {
				return nil, err
			}
			if filepath.Clean(p) == filepath.Clean(virtualSymlinkRoot) {
				return fakeFileInfo{name: "symlink-projects", mode: fs.ModeSymlink}, nil
			}
			return fakeFileInfo{name: filepath.Base(p), mode: fs.ModeDir}, nil
		},
		Readlink: func(callCtx context.Context, p string) (string, error) {
			if err := callCtx.Err(); err != nil {
				return "", err
			}
			if filepath.Clean(p) == filepath.Clean(virtualSymlinkRoot) {
				return "real-projects", nil
			}
			return "", os.ErrInvalid
		},
	})
	lstatOnlyTrust := host.LikeGitOwnershipTrust(host.OwnershipTrustOptions{
		Environment:   lstatOnlyEnv,
		ProtectedView: realAllowView,
	})
	if err := lstatOnlyTrust.CheckTrust(ctx, candViaSymlink); err != nil {
		t.Fatalf("CheckTrust with Lstat/Readlink hooks failed: %v", err)
	}

	// 3. Context cancellation propagates through entry.Path(ctx, pathCtx) on :(optional) safe.directory entries.
	optSafeView := mustBuildConfigView(t, config.ScopeGlobal,
		config.Entry{Key: safeDirKey, Value: ":(optional)~/trusted-app"},
	)
	cancelDuringStat, cancel := context.WithCancel(ctx)
	statEnv := host.NewEnvironment(host.EnvironmentOptions{
		HomeDir:      opt.Of(filepath.FromSlash("/virtual-hermetic/home")),
		EffectiveUID: opt.Of[uint32](1000),
		FileOwnerUID: func(string) (uint32, bool, error) { return 2000, true, nil },
		StatOptional: func(callCtx context.Context, _ string) (bool, error) {
			cancel()
			return false, callCtx.Err()
		},
	})
	statTrust := host.LikeGitOwnershipTrust(host.OwnershipTrustOptions{
		Environment:   statEnv,
		ProtectedView: optSafeView,
	})
	if err := statTrust.CheckTrust(cancelDuringStat, candViaSymlink); !errors.Is(err, context.Canceled) {
		t.Fatalf("CheckTrust context cancellation through entry.Path = %v, want context.Canceled", err)
	}

	// 4. Symlink loops (>40 hops) or Readlink errors fail closed:
	//    - Candidate repo with symlink loop -> ErrUntrusted (even if safe.directory has the unexpanded path).
	//    - safe.directory entry with symlink loop or Readlink error -> ignored (cOK == false).
	loopEnv := host.NewEnvironment(host.EnvironmentOptions{
		EffectiveUID: opt.Of[uint32](1000),
		FileOwnerUID: func(string) (uint32, bool, error) { return 2000, true, nil },
		Lstat: func(callCtx context.Context, p string) (os.FileInfo, error) {
			if err := callCtx.Err(); err != nil {
				return nil, err
			}
			clean := filepath.Clean(p)
			if clean == filepath.FromSlash("/virtual-hermetic/loop-a") || clean == filepath.FromSlash("/virtual-hermetic/loop-b") {
				return fakeFileInfo{name: filepath.Base(clean), mode: fs.ModeSymlink}, nil
			}
			if clean == filepath.FromSlash("/virtual-hermetic/broken-link") {
				return fakeFileInfo{name: "broken-link", mode: fs.ModeSymlink}, nil
			}
			return fakeFileInfo{name: filepath.Base(clean), mode: fs.ModeDir}, nil
		},
		Readlink: func(callCtx context.Context, p string) (string, error) {
			if err := callCtx.Err(); err != nil {
				return "", err
			}
			clean := filepath.Clean(p)
			switch clean {
			case filepath.FromSlash("/virtual-hermetic/loop-a"):
				return "loop-b", nil
			case filepath.FromSlash("/virtual-hermetic/loop-b"):
				return "loop-a", nil
			default:
				return "", os.ErrPermission
			}
		},
	})
	loopAllowView := mustBuildConfigView(t, config.ScopeGlobal,
		config.Entry{Key: safeDirKey, Value: "/virtual-hermetic/loop-a/app"},
		config.Entry{Key: safeDirKey, Value: "/virtual-hermetic/broken-link/*"},
	)
	loopTrust := host.LikeGitOwnershipTrust(host.OwnershipTrustOptions{
		Environment:   loopEnv,
		ProtectedView: loopAllowView,
	})
	loopCand := host.CandidateRepo{
		Path:         filepath.FromSlash("/virtual-hermetic/loop-a/app"),
		GitDir:       filepath.FromSlash("/virtual-hermetic/loop-a/app/.git"),
		WorktreeRoot: filepath.FromSlash("/virtual-hermetic/loop-a/app"),
	}
	if err := loopTrust.CheckTrust(ctx, loopCand); !errors.Is(err, host.ErrUntrusted) {
		t.Fatalf("CheckTrust on symlink-loop candidate = %v, want ErrUntrusted", err)
	}
	normalCand := host.CandidateRepo{
		Path:         filepath.FromSlash("/virtual-hermetic/normal-app"),
		GitDir:       filepath.FromSlash("/virtual-hermetic/normal-app/.git"),
		WorktreeRoot: filepath.FromSlash("/virtual-hermetic/normal-app"),
	}
	if err := loopTrust.CheckTrust(ctx, normalCand); !errors.Is(err, host.ErrUntrusted) {
		t.Fatalf("CheckTrust with unresolvable safe.directory entries = %v, want ErrUntrusted", err)
	}

	// 5. Non-ErrNotExist Lstat errors (e.g. os.ErrPermission), missing intermediate
	//    components, and missing /* prefixes fail closed, while a missing final leaf
	//    component under an existing parent directory succeeds.
	lstatGuardEnv := host.NewEnvironment(host.EnvironmentOptions{
		EffectiveUID: opt.Of[uint32](1000),
		FileOwnerUID: func(string) (uint32, bool, error) { return 2000, true, nil },
		Lstat: func(callCtx context.Context, p string) (os.FileInfo, error) {
			if err := callCtx.Err(); err != nil {
				return nil, err
			}
			clean := filepath.Clean(p)
			switch clean {
			case filepath.FromSlash("/virtual-hermetic/restricted/link"):
				return nil, os.ErrPermission
			case filepath.FromSlash("/virtual-hermetic/missing-mid"),
				filepath.FromSlash("/virtual-hermetic/existing-parent/missing-leaf"):
				return nil, os.ErrNotExist
			default:
				return fakeFileInfo{name: filepath.Base(clean), mode: fs.ModeDir}, nil
			}
		},
		Readlink: func(callCtx context.Context, _ string) (string, error) {
			if err := callCtx.Err(); err != nil {
				return "", err
			}
			return "", os.ErrInvalid
		},
	})
	lstatGuardView := mustBuildConfigView(t, config.ScopeGlobal,
		config.Entry{Key: safeDirKey, Value: "/virtual-hermetic/*"},
	)
	lstatGuardTrust := host.LikeGitOwnershipTrust(host.OwnershipTrustOptions{
		Environment:   lstatGuardEnv,
		ProtectedView: lstatGuardView,
	})
	permCand := host.CandidateRepo{
		Path:         filepath.FromSlash("/virtual-hermetic/restricted/link"),
		GitDir:       filepath.FromSlash("/virtual-hermetic/restricted/link/.git"),
		WorktreeRoot: filepath.FromSlash("/virtual-hermetic/restricted/link"),
	}
	if err := lstatGuardTrust.CheckTrust(ctx, permCand); !errors.Is(err, host.ErrUntrusted) {
		t.Fatalf("CheckTrust on Lstat-permission-denied candidate = %v, want ErrUntrusted", err)
	}
	missingMidCand := host.CandidateRepo{
		Path:         filepath.FromSlash("/virtual-hermetic/missing-mid/app"),
		GitDir:       filepath.FromSlash("/virtual-hermetic/missing-mid/app/.git"),
		WorktreeRoot: filepath.FromSlash("/virtual-hermetic/missing-mid/app"),
	}
	if err := lstatGuardTrust.CheckTrust(ctx, missingMidCand); !errors.Is(err, host.ErrUntrusted) {
		t.Fatalf("CheckTrust on missing-intermediate-dir candidate = %v, want ErrUntrusted", err)
	}
	missingLeafCand := host.CandidateRepo{
		Path:         filepath.FromSlash("/virtual-hermetic/existing-parent/missing-leaf"),
		GitDir:       filepath.FromSlash("/virtual-hermetic/existing-parent/missing-leaf/.git"),
		WorktreeRoot: filepath.FromSlash("/virtual-hermetic/existing-parent/missing-leaf"),
	}
	if err := lstatGuardTrust.CheckTrust(ctx, missingLeafCand); err != nil {
		t.Fatalf("CheckTrust on missing final leaf under existing whitelisted parent = %v, want nil", err)
	}

	missingPrefixApp := filepath.FromSlash("/virtual-hermetic/missing-prefix/app")
	missingPrefixChildEnv := host.NewEnvironment(host.EnvironmentOptions{
		EffectiveUID: opt.Of[uint32](1000),
		FileOwnerUID: func(string) (uint32, bool, error) { return 2000, true, nil },
		EvalSymlinks: func(callCtx context.Context, p string) (string, error) {
			if err := callCtx.Err(); err != nil {
				return "", err
			}
			if filepath.Clean(p) == filepath.Clean(missingPrefixApp) {
				return filepath.Clean(missingPrefixApp), nil
			}
			return "", os.ErrNotExist
		},
		Lstat: func(callCtx context.Context, p string) (os.FileInfo, error) {
			if err := callCtx.Err(); err != nil {
				return nil, err
			}
			if filepath.Clean(p) == filepath.FromSlash("/virtual-hermetic/missing-prefix") {
				return nil, os.ErrNotExist
			}
			return fakeFileInfo{name: filepath.Base(p), mode: fs.ModeDir}, nil
		},
		Readlink: func(context.Context, string) (string, error) { return "", os.ErrInvalid },
	})
	missingPrefixTrust := host.LikeGitOwnershipTrust(host.OwnershipTrustOptions{
		Environment: missingPrefixChildEnv,
		ProtectedView: mustBuildConfigView(t, config.ScopeGlobal,
			config.Entry{Key: safeDirKey, Value: "/virtual-hermetic/missing-prefix/*"},
		),
	})
	underMissingPrefixCand := host.CandidateRepo{
		Path:         missingPrefixApp,
		GitDir:       filepath.Join(missingPrefixApp, ".git"),
		WorktreeRoot: missingPrefixApp,
	}
	if err := missingPrefixTrust.CheckTrust(ctx, underMissingPrefixCand); !errors.Is(err, host.ErrUntrusted) {
		t.Fatalf("CheckTrust with missing /* prefix = %v, want ErrUntrusted", err)
	}
}

func TestSafeDirectorySequentialResetAndPrefixRapidProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-host-like-git-trust",
		"REQ-host-trust-refused",
		"REQ-host-truthful",
		"REQ-repository-directory-safe-directory",
	)

	ctx := context.Background()
	targetRepo := "/srv/repos/team-a/service"
	cand := host.CandidateRepo{
		Path:         targetRepo,
		GitDir:       targetRepo + "/.git",
		WorktreeRoot: targetRepo,
	}
	snap := host.NewEnvironment(host.EnvironmentOptions{
		EffectiveUID: opt.Of[uint32](1000),
		FileOwnerUID: func(string) (uint32, bool, error) { return 2000, true, nil },
	})

	ruleTokens := []string{
		"*",
		"",
		targetRepo,
		"/srv/repos/team-a/*",
		"/srv/repos/team-b/*",
		"/other/repo",
	}

	rapid.Check(t, func(rt *rapid.T) {
		seq := rapid.SliceOfN(rapid.SampledFrom(ruleTokens), 0, 8).Draw(rt, "rules")
		entries := make([]config.Entry, 0, len(seq))
		key := config.MustNewKey("safe", "", "directory")
		wantTrusted := false
		for _, tok := range seq {
			entries = append(entries, config.Entry{Key: key, Value: tok})
			switch tok {
			case "":
				wantTrusted = false
			case "*", targetRepo, "/srv/repos/team-a/*":
				wantTrusted = true
			}
		}
		src, err := config.NewValueSource(config.ScopeGlobal, "global-mem", entries...)
		if err != nil {
			rt.Fatalf("NewValueSource: %v", err)
		}
		view, err := config.NewView(src)
		if err != nil {
			rt.Fatalf("NewView: %v", err)
		}
		checker := host.LikeGitOwnershipTrust(host.OwnershipTrustOptions{
			Environment:   snap,
			ProtectedView: &view,
		})
		gotErr := checker.CheckTrust(ctx, cand)
		if wantTrusted && gotErr != nil {
			rt.Fatalf("seq=%v: CheckTrust = %v, want trusted", seq, gotErr)
		}
		if !wantTrusted && !errors.Is(gotErr, host.ErrUntrusted) {
			rt.Fatalf("seq=%v: CheckTrust = %v, want ErrUntrusted", seq, gotErr)
		}
	})
}
