package gitdir_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func createMinimalGitDir(t testing.TB, dir, configBody string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "objects", "pack"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "objects", "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "refs", "heads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if configBody != "" {
		if err := os.WriteFile(filepath.Join(dir, "config"), []byte(configBody), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestResolveExactOverridesWorktreeSettingsAndHelpers(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-exact",
		"REQ-repository-directory-path-inputs",
		"REQ-repository-directory-git-dir",
		"REQ-repository-directory-common-override",
		"REQ-repository-directory-object-override",
		"REQ-repository-directory-worktree-location",
		"REQ-repository-directory-implicit-worktree",
		"REQ-repository-directory-bare-report",
		"REQ-repository-directory-worktree-settings",
		"REQ-repository-directory-report",
		"REQ-repository-directory-config-part",
		"REQ-repository-directory-ref-root",
	)

	ctx := context.Background()

	// Cancellation checked first.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := gitdir.Resolve(cancelledCtx, "/does-not-matter", gitdir.DefaultResolveOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("Resolve(cancelled) = %v, want context.Canceled", err)
	}

	root := realTempDir(t)
	parentRepo := filepath.Join(root, ".git")
	createMinimalGitDir(t, parentRepo, "[core]\n\trepositoryformatversion = 0\n\tbare = false\n")

	// Exact resolution does NOT walk upward to parentRepo when pointing at a child directory.
	childDir := filepath.Join(root, "subdir")
	if err := os.MkdirAll(childDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := gitdir.Resolve(ctx, childDir, gitdir.DefaultResolveOptions()); !errors.Is(err, repository.ErrNoRepository) {
		t.Fatalf("Resolve(subdir without .git) = %v, want ErrNoRepository", err)
	}

	// Exact resolution on explicit .git directory:
	// - Without StartingDir: WorktreeRoot == "", Bare == false (because core.bare = false).
	// - With StartingDir and NoImplicitWorktree == false: WorktreeRoot == StartingDir.
	// - With StartingDir and NoImplicitWorktree == true: WorktreeRoot == "".
	lNoStart, err := gitdir.Resolve(ctx, parentRepo, gitdir.DefaultResolveOptions())
	if err != nil {
		t.Fatalf("Resolve(parentRepo): %v", err)
	}
	if lNoStart.GitDir != parentRepo || lNoStart.CommonDir != parentRepo || lNoStart.WorktreeRoot != "" || lNoStart.Bare || lNoStart.Provenance != gitdir.ProvenanceExact {
		t.Fatalf("unexpected layout without StartingDir: %+v", lNoStart)
	}
	if lNoStart.LocalConfigPath() != filepath.Join(parentRepo, "config") {
		t.Fatalf("LocalConfigPath = %q", lNoStart.LocalConfigPath())
	}
	if p, ok := lNoStart.WorktreeConfigPath(); ok || p != "" {
		t.Fatalf("WorktreeConfigPath(disabled) = (%q, %v), want (\"\", false)", p, ok)
	}

	lImplicitWT, err := gitdir.Resolve(ctx, ".git", gitdir.ResolveOptions{
		StartingDir: root,
	})
	if err != nil {
		t.Fatalf("Resolve(relative .git with StartingDir): %v", err)
	}
	if lImplicitWT.WorktreeRoot != root || lImplicitWT.Bare {
		t.Fatalf("implicit worktree layout = %+v, want WorktreeRoot=%q", lImplicitWT, root)
	}

	lSuppressedWT, err := gitdir.Resolve(ctx, ".git", gitdir.ResolveOptions{
		StartingDir:        root,
		NoImplicitWorktree: true,
	})
	if err != nil {
		t.Fatalf("Resolve(NoImplicitWorktree): %v", err)
	}
	if lSuppressedWT.WorktreeRoot != "" || lSuppressedWT.Bare {
		t.Fatalf("NoImplicitWorktree layout = %+v, want empty WorktreeRoot and Bare=false", lSuppressedWT)
	}

	// Absent core.bare on explicit GIT_DIR defaults effective bare to true when no worktree is selected.
	bareDefaultDir := filepath.Join(root, "bare-default.git")
	createMinimalGitDir(t, bareDefaultDir, "[core]\n\trepositoryformatversion = 0\n")
	lBareDef, err := gitdir.Resolve(ctx, bareDefaultDir, gitdir.DefaultResolveOptions())
	if err != nil {
		t.Fatalf("Resolve(bareDefaultDir): %v", err)
	}
	if !lBareDef.Bare || lBareDef.WorktreeRoot != "" {
		t.Fatalf("expected Bare=true on explicit GIT_DIR without core.bare, got %+v", lBareDef)
	}

	// Explicit WorktreeDir wins even when core.bare = true, making Bare = false (`REQ-repository-directory-worktree-location`, `REQ-repository-directory-bare-report`).
	explicitWT := filepath.Join(root, "explicit-wt")
	if err := os.MkdirAll(explicitWT, 0o755); err != nil {
		t.Fatal(err)
	}
	bareCfgDir := filepath.Join(root, "bare-cfg.git")
	createMinimalGitDir(t, bareCfgDir, "[core]\n\trepositoryformatversion = 0\n\tbare = true\n")
	lOverrideWT, err := gitdir.Resolve(ctx, bareCfgDir, gitdir.ResolveOptions{
		WorktreeDir: opt.Of(explicitWT),
	})
	if err != nil {
		t.Fatalf("Resolve(WorktreeDir override): %v", err)
	}
	if lOverrideWT.WorktreeRoot != explicitWT || lOverrideWT.Bare {
		t.Fatalf("WorktreeDir override layout = %+v", lOverrideWT)
	}

	// CommonDir and ObjectsDir overrides replace commondir and <common>/objects for recognition and layout.
	privGitDir := filepath.Join(root, "priv-only")
	if err := os.MkdirAll(privGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(privGitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	altCommon := filepath.Join(root, "alt-common")
	if err := os.MkdirAll(filepath.Join(altCommon, "refs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(altCommon, "config"), []byte("[core]\n\trepositoryformatversion = 0\n\tbare = true\n\tworktree = /ignored-without-wtconfig\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	altObjects := filepath.Join(root, "alt-objects")
	if err := os.MkdirAll(altObjects, 0o755); err != nil {
		t.Fatal(err)
	}

	lOverrides, err := gitdir.Resolve(ctx, privGitDir, gitdir.ResolveOptions{
		CommonDir:   opt.Of(altCommon),
		ObjectsDir:  opt.Of(altObjects),
		StartingDir: explicitWT,
	})
	if err != nil {
		t.Fatalf("Resolve(CommonDir+ObjectsDir overrides): %v", err)
	}
	// With distinct CommonDir and worktreeConfig=false, common core.bare & core.worktree are ignored!
	if lOverrides.CommonDir != altCommon || lOverrides.ObjectsDir != altObjects || lOverrides.WorktreeRoot != explicitWT || !lOverrides.IsLinkedWorktree() {
		t.Fatalf("unexpected override layout: %+v", lOverrides)
	}

	// With extensions.worktreeConfig = true, <gitDir>/config.worktree overlays common core.bare / core.worktree.
	if err := os.WriteFile(filepath.Join(altCommon, "config"), []byte("[core]\n\trepositoryformatversion = 0\n\tbare = true\n[extensions]\n\tworktreeConfig = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wtConfiguredRoot := filepath.Join(root, "wt-from-config-worktree")
	if err := os.MkdirAll(wtConfiguredRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(privGitDir, "config.worktree"), []byte("[core]\n\tbare = false\n\tworktree = "+strings.ReplaceAll(wtConfiguredRoot, `\`, `\\`)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	lWTConfig, err := gitdir.Resolve(ctx, privGitDir, gitdir.ResolveOptions{
		CommonDir:  opt.Of(altCommon),
		ObjectsDir: opt.Of(altObjects),
	})
	if err != nil {
		t.Fatalf("Resolve(worktreeConfig overlay): %v", err)
	}
	if lWTConfig.WorktreeRoot != wtConfiguredRoot || lWTConfig.Bare {
		t.Fatalf("worktreeConfig overlay layout = %+v, want WorktreeRoot=%q", lWTConfig, wtConfiguredRoot)
	}
	if wtCfgPath, ok := lWTConfig.WorktreeConfigPath(); !ok || wtCfgPath != filepath.Join(privGitDir, "config.worktree") {
		t.Fatalf("WorktreeConfigPath(enabled) = (%q, %v)", wtCfgPath, ok)
	}
}

func TestLayoutReferenceStorageRootProperty(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		commonDir := "/repo/common"
		gitDir := "/repo/common/worktrees/wt1"
		absPrefix := "/ext/"
		if runtime.GOOS == "windows" {
			commonDir = `C:\repo\common`
			gitDir = `C:\repo\common\worktrees\wt1`
			absPrefix = `C:\ext\`
		}
		hasPayload := rapid.Bool().Draw(rt, "hasPayload")
		isAbs := rapid.Bool().Draw(rt, "isAbs")
		seg := rapid.StringMatching(`[a-z0-9_-]{0,12}`).Draw(rt, "seg")

		var payload string
		if isAbs && seg != "" {
			payload = absPrefix + seg
		} else {
			payload = seg
		}

		l := gitdir.Layout{
			GitDir:    gitDir,
			CommonDir: commonDir,
			Format: gitdir.RepositoryFormat{
				HasRefStoragePayload: hasPayload,
				RefStoragePayload:    payload,
			},
		}
		got := l.ReferenceStorageRoot()
		switch {
		case !hasPayload || payload == "":
			if got != filepath.Clean(commonDir) {
				rt.Fatalf("ReferenceStorageRoot(%+v) = %q, want %q", l.Format, got, filepath.Clean(commonDir))
			}
		case filepath.IsAbs(payload):
			if got != filepath.Clean(payload) {
				rt.Fatalf("ReferenceStorageRoot(abs %q) = %q", payload, got)
			}
		default:
			want := filepath.Clean(filepath.Join(commonDir, payload))
			if got != want {
				rt.Fatalf("ReferenceStorageRoot(rel %q) = %q, want %q", payload, got, want)
			}
		}
	})
}
