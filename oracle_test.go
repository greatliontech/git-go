//go:build gitgo_oracle

package git_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOracleRootFacadeCloneOpenAndCopyInterop(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-root-facade",
		"REQ-porcelain-oracle",
		"REQ-porcelain-copy-semantics",
	)

	h := testoracle.NewHarness(t)
	ctx := context.Background()
	root := t.TempDir()

	seedDir := filepath.Join(root, "seed")
	h.Run(ctx, root, "init", "--initial-branch=main", seedDir)
	if err := os.WriteFile(filepath.Join(seedDir, "hello.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, seedDir, "add", "hello.go")
	h.Run(ctx, seedDir, "commit", "-m", "init")

	// 1. `git.Clone` from native Git repository using unmodified DefaultCloneOptions() -> verify `git status` and `git fsck`.
	clonedDir := filepath.Join(root, "cloned")
	cRes, err := git.Clone(ctx, seedDir, clonedDir, git.DefaultCloneOptions())
	if err != nil {
		t.Fatalf("git.Clone: %v", err)
	}
	_ = gitdir.Close(cRes.Repository)

	if st := h.RunTrimmed(ctx, clonedDir, "status", "--porcelain"); st != "" {
		t.Fatalf("expected clean native git status after git.Clone, got %q", st)
	}
	h.Run(ctx, clonedDir, "fsck", "--full")

	// 2. `git.Init` bare mirror + `git.Copy` using unmodified DefaultCopyOptions() -> verify native `git rev-parse`.
	mirrorDir := filepath.Join(root, "mirror.git")
	iOpts := git.DefaultInitOptions()
	iOpts.Bare = true
	mRepo, err := git.Init(ctx, mirrorDir, iOpts)
	if err != nil {
		t.Fatalf("git.Init(bare): %v", err)
	}
	_ = gitdir.Close(mRepo)

	if _, err := git.Copy(ctx, remote.FromURL("file://"+clonedDir), remote.ToURL("file://"+mirrorDir), git.DefaultCopyOptions()); err != nil {
		t.Fatalf("git.Copy: %v", err)
	}

	wantHead := h.RunTrimmed(ctx, seedDir, "rev-parse", "refs/heads/main")
	gotHead := h.RunTrimmed(ctx, mirrorDir, "rev-parse", "refs/heads/main")
	if gotHead != wantHead {
		t.Fatalf("mirror main = %s, want %s", gotHead, wantHead)
	}
}
