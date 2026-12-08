package gitdir

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func setupTestGitDir(t testing.TB, dir, cfg string) {
	t.Helper()
	for _, sub := range []string{"objects/pack", "objects/info", "refs/heads"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if cfg != "" {
		if err := os.WriteFile(filepath.Join(dir, "config"), []byte(cfg), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDiscoverWalkPrecedenceCeilingsDevicesAndTrustOrder(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-walk",
		"REQ-repository-directory-gitfile-target",
		"REQ-repository-directory-ceilings",
		"REQ-repository-directory-ceiling-input",
		"REQ-repository-directory-filesystem-stop",
		"REQ-repository-directory-git-dir",
		"REQ-repository-directory-trust-order",
		"REQ-repository-directory-trust-error",
		"REQ-repository-directory-cancel-first",
		"REQ-repository-directory-discover-outcomes",
		"REQ-repository-directory-discover-live",
	)

	ctx := context.Background()

	// 1. Cancellation checked before touching storage.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := Discover(cancelledCtx, "/nonexistent-never-touched", DefaultDiscoverOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("Discover(cancelled) = %v, want context.Canceled", err)
	}

	// 2. Walk upward from deep nested subdirectory finds <root>/.git.
	base := realTempDir(t)
	worktreeRoot := filepath.Join(base, "project")
	dotGitDir := filepath.Join(worktreeRoot, ".git")
	setupTestGitDir(t, dotGitDir, "[core]\n\trepositoryformatversion = 0\n\tbare = false\n")
	nested := filepath.Join(worktreeRoot, "a", "b", "c")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}

	got, err := Discover(ctx, nested, DefaultDiscoverOptions())
	if err != nil {
		t.Fatalf("Discover(nested): %v", err)
	}
	if got.GitDir != dotGitDir || got.CommonDir != dotGitDir || got.WorktreeRoot != worktreeRoot || got.DiscoveredDir != worktreeRoot || got.Bare || got.InPlaceDiscovery || got.Provenance != ProvenanceWalk {
		t.Fatalf("Discover(nested) = %+v", got)
	}

	// Unreadable sub/.git directory (0o000) is skipped cleanly during upward walk
	// to parent worktreeRoot/.git rather than aborting with StorageFailureError!
	if os.Geteuid() != 0 {
		unreadableSub := filepath.Join(worktreeRoot, "unreadable-sub")
		unreadableDotGit := filepath.Join(unreadableSub, ".git")
		if err := os.MkdirAll(filepath.Join(unreadableSub, "child"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(unreadableDotGit, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(unreadableDotGit, 0o755) })
		gotSkip, sErr := Discover(ctx, filepath.Join(unreadableSub, "child"), DefaultDiscoverOptions())
		if sErr != nil {
			t.Fatalf("Discover(below unreadable sub/.git): %v", sErr)
		}
		if gotSkip.GitDir != dotGitDir {
			t.Fatalf("Discover(below unreadable sub/.git) GitDir = %q, want %q", gotSkip.GitDir, dotGitDir)
		}
	}

	// 3. Location file whose target fails recognition stops immediately with NoRepositoryError
	// WITHOUT falling back to parent repository (`REQ-repository-directory-gitfile-target`).
	brokenGitFileDir := filepath.Join(worktreeRoot, "submod-broken")
	if err := os.MkdirAll(filepath.Join(brokenGitFileDir, "empty-target"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(brokenGitFileDir, ".git"), []byte("gitdir: empty-target\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Discover(ctx, brokenGitFileDir, DefaultDiscoverOptions()); !errors.Is(err, repository.ErrNoRepository) {
		t.Fatalf("Discover(broken .git file target inside parent repo) = %v, want ErrNoRepository", err)
	}

	// 4. Ceiling directories:
	// - Listing startDir itself STILL inspects startDir (`REQ-repository-directory-ceilings`).
	if _, err := Discover(ctx, worktreeRoot, DiscoverOptions{
		CeilingDirs: []string{worktreeRoot},
	}); err != nil {
		t.Fatalf("Discover(startDir == ceiling) failed: %v", err)
	}
	// - Listing strict ancestor stops BEFORE inspecting that strict ancestor.
	if _, err := Discover(ctx, nested, DiscoverOptions{
		CeilingDirs: []string{worktreeRoot, "relative/ignored", "/nonexistent/ignored"},
	}); !errors.Is(err, repository.ErrNoRepository) {
		t.Fatalf("Discover(ceiling == worktreeRoot from nested) = %v, want ErrNoRepository", err)
	}
	// - Symlink ceiling: CeilingDirs canonicalizes through symlinks, LiteralCeilingDirs does not.
	symParent := filepath.Join(base, "sym-project")
	if err := os.Symlink(worktreeRoot, symParent); err != nil {
		t.Fatal(err)
	}
	if _, err := Discover(ctx, nested, DiscoverOptions{
		CeilingDirs: []string{symParent},
	}); !errors.Is(err, repository.ErrNoRepository) {
		t.Fatalf("Discover(canonicalized symlink ceiling) = %v, want ErrNoRepository", err)
	}
	// LiteralCeilingDirs compares cleaned paths without symlink resolution: symParent is NOT a lexical prefix of canonical nested!
	if _, err := Discover(ctx, nested, DiscoverOptions{
		LiteralCeilingDirs: []string{symParent},
	}); err != nil {
		t.Fatalf("Discover(literal uncanonicalized symlink ceiling) = %v, want success", err)
	}
	if _, err := Discover(ctx, nested, DiscoverOptions{
		LiteralCeilingDirs: []string{worktreeRoot},
	}); !errors.Is(err, repository.ErrNoRepository) {
		t.Fatalf("Discover(literal canonical ceiling) = %v, want ErrNoRepository", err)
	}

	// 5. Cross-filesystem boundary (`REQ-repository-directory-filesystem-stop`).
	devMap := func(p string) (uint64, bool, error) {
		if p == nested || p == filepath.Dir(nested) {
			return 200, true, nil
		}
		return 100, true, nil
	}
	if _, err := discover(ctx, nested, DiscoverOptions{}, devMap); !errors.Is(err, repository.ErrNoRepository) {
		t.Fatalf("Discover(cross-device, AcrossFilesystem=false) = %v, want ErrNoRepository", err)
	}
	if _, err := discover(ctx, nested, DiscoverOptions{
		AcrossFilesystem: true,
	}, devMap); err != nil {
		t.Fatalf("Discover(cross-device, AcrossFilesystem=true) = %v, want success", err)
	}

	// 6. Trust MUST be applied AFTER recognition and BEFORE reading <commonDir>/config
	// (`REQ-repository-directory-trust-order`, `REQ-repository-directory-trust-error`),
	// and refusal stops immediately without searching parent repositories!
	untrustedChildWT := filepath.Join(worktreeRoot, "untrusted-child")
	untrustedChildGit := filepath.Join(untrustedChildWT, ".git")
	// Write deliberatly broken INI syntax into untrustedChildGit/config: if Discover read
	// config BEFORE Trust, it would return config.ErrInvalidConfig instead of trustErr!
	setupTestGitDir(t, untrustedChildGit, "[broken ini without closing bracket\n")

	sentinelUntrusted := errors.New("untrusted candidate")
	var seenCandidate Candidate
	_, err = Discover(ctx, untrustedChildWT, DiscoverOptions{
		Trust: func(_ context.Context, cand Candidate) error {
			seenCandidate = cand
			return sentinelUntrusted
		},
	})
	if !errors.Is(err, sentinelUntrusted) {
		t.Fatalf("Discover(untrusted with broken config) = %v, want sentinelUntrusted (proving Trust ran before config parse)", err)
	}
	if errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("Discover parsed config before Trust!")
	}
	if seenCandidate.GitDir != untrustedChildGit || seenCandidate.WorktreeRoot != untrustedChildWT || seenCandidate.IsBare || seenCandidate.InPlaceDiscovery {
		t.Fatalf("unexpected Candidate passed to Trust: %+v", seenCandidate)
	}

	// When Trust allows, broken config IS then parsed and fails with config.ErrInvalidConfig.
	_, err = Discover(ctx, untrustedChildWT, DiscoverOptions{
		Trust: func(_ context.Context, _ Candidate) error { return nil },
	})
	if !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("Discover(trusted with broken config) = %v, want config.ErrInvalidConfig", err)
	}

	// 7. Explicit GitDir in DiscoverOptions bypasses walk, ceilings, AND Trust (`REQ-repository-directory-git-dir`).
	trustCalled := false
	exactLayout, err := Discover(ctx, nested, DiscoverOptions{
		GitDir:      opt.Of(dotGitDir),
		CeilingDirs: []string{filepath.Dir(nested)},
		Trust: func(_ context.Context, _ Candidate) error {
			trustCalled = true
			return sentinelUntrusted
		},
	})
	if err != nil {
		t.Fatalf("Discover(explicit GitDir) failed: %v", err)
	}
	if trustCalled {
		t.Fatal("Trust was invoked despite explicit GitDir")
	}
	if exactLayout.Provenance != ProvenanceExact {
		t.Fatalf("Provenance = %v, want ProvenanceExact", exactLayout.Provenance)
	}

	// 8. In-place bare repository sets IsBare=true and InPlaceDiscovery=true on Candidate.
	bareDir := filepath.Join(base, "in-place-bare.git")
	setupTestGitDir(t, bareDir, "[core]\n\trepositoryformatversion = 0\n\tbare = true\n")
	var bareCand Candidate
	bareLayout, err := Discover(ctx, bareDir, DiscoverOptions{
		Trust: func(_ context.Context, cand Candidate) error {
			bareCand = cand
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Discover(in-place bare): %v", err)
	}
	if !bareCand.IsBare || !bareCand.InPlaceDiscovery || !bareLayout.Bare || bareLayout.WorktreeRoot != "" {
		t.Fatalf("in-place bare = (cand=%+v, layout=%+v)", bareCand, bareLayout)
	}

	// 8. Explicit-empty opt.Of("") overrides and literal ceiling `..` non-collapsing.
	if _, err := Discover(ctx, nested, DiscoverOptions{
		GitDir: opt.Of(""),
	}); !errors.Is(err, repository.ErrNoRepository) {
		t.Fatalf("Discover(GitDir=opt.Of(\"\")) = %v, want ErrNoRepository without walking upward", err)
	}
	if _, err := Discover(ctx, nested, DiscoverOptions{
		ObjectsDir: opt.Of(""),
	}); !errors.Is(err, repository.ErrNoRepository) {
		t.Fatalf("Discover(ObjectsDir=opt.Of(\"\")) = %v, want ErrNoRepository", err)
	}
	if _, err := Discover(ctx, nested, DiscoverOptions{
		CommonDir: opt.Of(""),
	}); !errors.Is(err, repository.ErrNoRepository) {
		t.Fatalf("Discover(CommonDir=opt.Of(\"\")) = %v, want ErrNoRepository", err)
	}
	if _, err := Discover(ctx, nested, DiscoverOptions{
		WorktreeDir: opt.Of(""),
	}); !errors.Is(err, ErrInvalidRepositoryInput) {
		t.Fatalf("Discover(WorktreeDir=opt.Of(\"\")) = %v, want ErrInvalidRepositoryInput", err)
	}
	// Literal ceiling containing uncollapsed `..` must NOT collapse to `worktreeRoot/a` and stop discovery!
	canonWorktree, _ := filepath.EvalSymlinks(worktreeRoot)
	if _, err := Discover(ctx, nested, DiscoverOptions{
		LiteralCeilingDirs: []string{filepath.Join(canonWorktree, "a", "nonexistent") + string(filepath.Separator) + ".."},
	}); err != nil {
		t.Fatalf("Discover(literal ceiling with ..) = %v, want walk to succeed without collapsing ..", err)
	}
}

func TestNearestStrictAncestorCeilingProperty(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		depth := rapid.IntRange(1, 5).Draw(rt, "depth")
		root := t.TempDir()
		ancestors := make([]string, depth+1)
		ancestors[0] = root
		cur := root
		for i := 1; i <= depth; i++ {
			cur = filepath.Join(cur, "d"+string(rune('a'+i-1)))
			ancestors[i] = cur
		}
		if err := os.MkdirAll(cur, 0o755); err != nil {
			rt.Fatal(err)
		}

		// Place repository at ancestors[0]/.git and pick a ceiling index in [0..depth].
		setupTestGitDir(t, filepath.Join(root, ".git"), "[core]\n\trepositoryformatversion = 0\n\tbare = false\n")
		ceilIdx := rapid.IntRange(0, depth).Draw(rt, "ceilIdx")
		ceil := ancestors[ceilIdx]

		_, err := Discover(context.Background(), cur, DiscoverOptions{
			CeilingDirs: []string{ceil},
		})
		if ceilIdx == depth {
			// Ceiling equals startDir itself -> not a strict ancestor, so walk proceeds to root!
			if err != nil {
				rt.Fatalf("ceilIdx == startDir (%q): unexpected error %v", ceil, err)
			}
		} else {
			// Strict ancestor ceiling at >= root stops before reaching root!
			if !errors.Is(err, repository.ErrNoRepository) {
				rt.Fatalf("strict ancestor ceiling %q from %q: got %v, want ErrNoRepository", ceil, cur, err)
			}
		}
	})
}
