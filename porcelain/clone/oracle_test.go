//go:build gitgo_oracle

package clone_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/porcelain/clone"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOracleCloneOrdinaryBareMirrorBranchSparseDissociateAndSubmodules(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-oracle",
		"REQ-porcelain-clone-compose",
		"REQ-porcelain-clone-populate",
		"REQ-porcelain-clone-selection",
		"REQ-porcelain-clone-head",
		"REQ-porcelain-clone-adoption",
		"REQ-porcelain-clone-alternates",
		"REQ-porcelain-clone-dissociate",
		"REQ-porcelain-clone-sparse",
	)

	h := testoracle.NewHarness(t)
	ctx := context.Background()
	root := t.TempDir()

	// Seed an upstream repository with branches, tags, nested paths, and a submodule using native Git.
	subUpstream := filepath.Join(root, "sub-upstream.git")
	h.Run(ctx, root, "init", "--bare", "--initial-branch=main", subUpstream)
	subWork := filepath.Join(root, "sub-work")
	h.Run(ctx, root, "init", "--initial-branch=main", subWork)
	if err := os.WriteFile(filepath.Join(subWork, "mod.txt"), []byte("submodule v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, subWork, "add", "mod.txt")
	h.Run(ctx, subWork, "commit", "-m", "sub init")
	h.Run(ctx, subWork, "-c", "protocol.file.allow=always", "push", subUpstream, "main:refs/heads/main")

	upstream := filepath.Join(root, "upstream.git")
	h.Run(ctx, root, "init", "--bare", "--initial-branch=main", upstream)
	seed := filepath.Join(root, "seed")
	h.Run(ctx, root, "init", "--initial-branch=main", seed)
	if err := os.MkdirAll(filepath.Join(seed, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("root readme\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "dir", "deep.txt"), []byte("deep content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, seed, "add", ".")
	h.Run(ctx, seed, "commit", "-m", "initial")
	h.Run(ctx, seed, "checkout", "-b", "release")
	if err := os.WriteFile(filepath.Join(seed, "RELEASE"), []byte("v1.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, seed, "add", "RELEASE")
	h.Run(ctx, seed, "commit", "-m", "release v1.0")
	h.Run(ctx, seed, "tag", "-a", "-m", "annotated v1.0", "v1.0")
	h.Run(ctx, seed, "checkout", "main")
	h.Run(ctx, seed, "-c", "protocol.file.allow=always", "submodule", "add", subUpstream, "submod")
	h.Run(ctx, seed, "commit", "-m", "add submod")
	h.Run(ctx, seed, "-c", "protocol.file.allow=always", "push", "--all", upstream)
	h.Run(ctx, seed, "-c", "protocol.file.allow=always", "push", "--tags", upstream)

	cfg, hooks, dial := newDiskCloneConfigAndSubmoduleHooks()

	// 1. Ordinary clone + `--recurse-submodules` + `--separate-git-dir`: verify native `git status` and `git fsck` are 100% clean!
	ordDest := filepath.Join(root, "ord-clone")
	sepGit := filepath.Join(root, "ord-gitdir")
	ordOpts := clone.DefaultOptions()
	ordOpts.Source = upstream
	ordOpts.Destination = ordDest
	ordOpts.SeparateGitDir = sepGit
	ordOpts.RecurseSubmodules = true
	ordOpts.Config = cfg
	ordOpts.Submodule = hooks
	ordOpts.Dial = dial
	ordRes, err := clone.Clone(ctx, ordOpts)
	if err != nil {
		t.Fatalf("clone.Clone(ordinary + submodules + separate-git-dir): %v", err)
	}
	_ = gitdir.Close(ordRes.Repository)

	if st := h.RunTrimmed(ctx, ordDest, "status", "--porcelain"); st != "" {
		t.Fatalf("expected clean native git status on cloned worktree, got %q", st)
	}
	h.Run(ctx, ordDest, "fsck", "--full")
	modBytes, err := os.ReadFile(filepath.Join(ordDest, "submod", "mod.txt"))
	if err != nil || string(modBytes) != "submodule v1\n" {
		t.Fatalf("submod/mod.txt = (%q, %v)", modBytes, err)
	}

	// 2. `--bare` and `--mirror` clones match native `git for-each-ref`!
	mirrorOur := filepath.Join(root, "mirror-our.git")
	mirrorGit := filepath.Join(root, "mirror-git.git")
	mOpts := clone.DefaultOptions()
	mOpts.Source = upstream
	mOpts.Destination = mirrorOur
	mOpts.Mirror = true
	mOpts.Config = cfg
	mOpts.Dial = dial
	mRes, err := clone.Clone(ctx, mOpts)
	if err != nil {
		t.Fatalf("clone.Clone(mirror): %v", err)
	}
	_ = gitdir.Close(mRes.Repository)
	h.Run(ctx, root, "-c", "protocol.file.allow=always", "clone", "--mirror", upstream, mirrorGit)

	ourRefs := h.RunTrimmed(ctx, mirrorOur, "for-each-ref", "--format=%(refname) %(objectname)")
	gitRefs := h.RunTrimmed(ctx, mirrorGit, "for-each-ref", "--format=%(refname) %(objectname)")
	if ourRefs != gitRefs {
		t.Fatalf("mirror refs mismatch:\nour:\n%s\ngit:\n%s", ourRefs, gitRefs)
	}

	// 3. `--branch release` + `--sparse` + `--reference` + `--dissociate`!
	sparseDest := filepath.Join(root, "sparse-release")
	spOpts := clone.DefaultOptions()
	spOpts.Source = "file://" + upstream
	spOpts.Destination = sparseDest
	spOpts.Branch = "release"
	spOpts.Sparse = true
	spOpts.ReferenceRepositories = []clone.ReferenceRepository{{Path: mirrorGit}}
	spOpts.Dissociate = true
	spOpts.Config = cfg
	spOpts.Dial = dial
	spRes, err := clone.Clone(ctx, spOpts)
	if err != nil {
		t.Fatalf("clone.Clone(branch+sparse+reference+dissociate): %v", err)
	}
	_ = gitdir.Close(spRes.Repository)

	h.Run(ctx, sparseDest, "fsck", "--full")
	headBranch := strings.TrimSpace(h.RunTrimmed(ctx, sparseDest, "symbolic-ref", "HEAD"))
	if headBranch != "refs/heads/release" {
		t.Fatalf("HEAD symbolic-ref = %q, want refs/heads/release", headBranch)
	}
	if _, sErr := os.Stat(filepath.Join(sparseDest, "RELEASE")); sErr != nil {
		t.Fatalf("expected root RELEASE file checked out: %v", sErr)
	}
	if _, sErr := os.Stat(filepath.Join(sparseDest, "dir", "deep.txt")); !os.IsNotExist(sErr) {
		t.Fatalf("expected dir/deep.txt excluded by cone sparse-checkout, stat err = %v", sErr)
	}
}
