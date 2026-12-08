//go:build gitgo_oracle

package worktree_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	cfgremote "github.com/greatliontech/git-go/config/remote"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	porcwt "github.com/greatliontech/git-go/porcelain/worktree"
	"github.com/greatliontech/git-go/rules/gitignore"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOracleWorktreePorcelainParity(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-oracle",
		"REQ-porcelain-switch-resolve",
		"REQ-porcelain-switch-guess",
		"REQ-porcelain-restore-source",
		"REQ-porcelain-reset-plan",
		"REQ-porcelain-clean-compose",
		"REQ-porcelain-rm-compose",
		"REQ-porcelain-mv-compose",
		"REQ-porcelain-add-patch",
	)

	h := testoracle.NewHarness(t)
	ctx := context.Background()

	setupRepo := func(name string) string {
		dir := filepath.Join(t.TempDir(), name)
		h.Run(ctx, filepath.Dir(dir), "init", "--initial-branch=main", dir)
		h.Run(ctx, dir, "config", "user.name", "Oracle Author")
		h.Run(ctx, dir, "config", "user.email", "oracle@example.com")
		if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("line1\nc1\nc2\nc3\nc4\nc5\nline2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "rm-me.txt"), []byte("bye\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "mv-me.txt"), []byte("move\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		h.Run(ctx, dir, "add", ".")
		h.Run(ctx, dir, "commit", "-m", "c1")
		h.Run(ctx, dir, "config", "remote.origin.url", "https://example.com/repo.git")
		h.Run(ctx, dir, "config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*")
		headID := h.RunTrimmed(ctx, dir, "rev-parse", "HEAD")
		h.Run(ctx, dir, "update-ref", "refs/remotes/origin/feat", headID)
		return dir
	}

	oracleDir := setupRepo("oracle")
	oursDir := setupRepo("ours")

	// Execute switch (with remote DWIM guess), rm, mv, clean, restore, and reset on oracle:
	h.Run(ctx, oracleDir, "switch", "feat")
	h.Run(ctx, oracleDir, "rm", "rm-me.txt")
	h.Run(ctx, oracleDir, "mv", "mv-me.txt", "moved.txt")
	if err := os.WriteFile(filepath.Join(oracleDir, ".gitignore"), []byte("*.ignored\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oracleDir, "keep.ignored"), []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oracleDir, "junk.tmp"), []byte("junk\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(oracleDir, "junk-dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oracleDir, "junk-dir", "x.tmp"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, oracleDir, "clean", "-fd")
	if err := os.WriteFile(filepath.Join(oracleDir, "a.txt"), []byte("corrupted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, oracleDir, "restore", "a.txt")

	// Execute identical sequence on `oursDir` using `porcelain/worktree`:
	gitDir := filepath.Join(oursDir, ".git")
	repo, err := gitdir.Open(ctx, gitDir, gitdir.DefaultOpenOptions())
	if err != nil {
		t.Fatalf("gitdir.Open: %v", err)
	}
	defer func() { _ = gitdir.Close(repo) }()
	reg, err := repo.RequireRegistry("oracle")
	if err != nil {
		t.Fatal(err)
	}
	wt, err := reg.MainWorktree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfgStore := cfgremote.NewRepositoryConfigStore(cfgremote.RepositoryConfigStoreOptions{
		CommonDir: gitDir,
		GitDir:    gitDir,
	})
	tgt, err := porcwt.ForWorktree(wt)
	if err != nil {
		t.Fatal(err)
	}
	tgt = tgt.WithConfig(cfgStore)

	committer := merge.ActorFromIdentity(object.Identity{
		Name:  "Oracle Author",
		Email: "oracle@example.com",
		When:  object.RecordedTime{Seconds: 1700000900},
	})
	if _, err := porcwt.Switch(ctx, tgt, porcwt.SwitchOptions{
		Target:    porcwt.SwitchTo("feat"),
		Committer: committer,
	}); err != nil {
		t.Fatalf("Switch(feat): %v", err)
	}
	if _, err := porcwt.RemovePaths(ctx, tgt, porcwt.RemovePathsOptions{
		Pathspecs: []string{"rm-me.txt"},
	}); err != nil {
		t.Fatalf("RemovePaths: %v", err)
	}
	if _, err := porcwt.MovePaths(ctx, tgt, porcwt.MovePathsOptions{
		Sources:     []string{"mv-me.txt"},
		Destination: "moved.txt",
	}); err != nil {
		t.Fatalf("MovePaths: %v", err)
	}
	if err := os.WriteFile(filepath.Join(oursDir, ".gitignore"), []byte("*.ignored\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oursDir, "keep.ignored"), []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oursDir, "junk.tmp"), []byte("junk\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(oursDir, "junk-dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oursDir, "junk-dir", "x.tmp"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	igMatcher, err := gitignore.NewMatcher(ctx, gitignore.Options{
		Tree: gitignore.WorkspaceTreeSource(wt.Workspace()),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := porcwt.Clean(ctx, tgt, porcwt.CleanOptions{
		Force:       true,
		Directories: true,
		Ignore:      igMatcher,
	}); err != nil {
		t.Fatalf("Clean: %v", err)
	}
	if err := os.WriteFile(filepath.Join(oursDir, "a.txt"), []byte("corrupted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := porcwt.Restore(ctx, tgt, porcwt.RestoreOptions{
		Pathspecs: []string{"a.txt"},
	}); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	// Compare HEAD, refs, staged index (`ls-files -s`), and `status --porcelain=v1` against oracle!
	for _, args := range [][]string{
		{"symbolic-ref", "HEAD"},
		{"show-ref"},
		{"ls-files", "-s"},
		{"status", "--porcelain=v1"},
		{"config", "--get", "branch.feat.remote"},
		{"config", "--get", "branch.feat.merge"},
	} {
		want := h.RunTrimmed(ctx, oracleDir, args...)
		got := h.RunTrimmed(ctx, oursDir, args...)
		if want != got {
			t.Fatalf("oracle mismatch for %v:\noracle:\n%s\nours:\n%s", args, want, got)
		}
	}

	// Also verify AddPatch + Reset --hard parity against oracle!
	edited := []byte("line1-new\nc1\nc2\nc3\nc4\nc5\nline2\n")
	if err := os.WriteFile(filepath.Join(oracleDir, "a.txt"), edited, 0o644); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, oracleDir, "add", "a.txt")

	if err := os.WriteFile(filepath.Join(oursDir, "a.txt"), edited, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := porcwt.AddPatch(ctx, tgt, porcwt.AddPatchOptions{
		HunkSelector: patch.HunkSelectorFunc(func(_ context.Context, req patch.HunkSelectionRequest) (patch.HunkSelection, error) {
			return patch.HunkSelection{Selected: true, Replacement: req.File}, nil
		}),
		Pathspecs: []string{"a.txt"},
	}); err != nil {
		t.Fatalf("AddPatch: %v", err)
	}

	if want, got := h.RunTrimmed(ctx, oracleDir, "ls-files", "-s"), h.RunTrimmed(ctx, oursDir, "ls-files", "-s"); want != got {
		t.Fatalf("ls-files -s after AddPatch mismatch:\noracle:\n%s\nours:\n%s", want, got)
	}

	h.Run(ctx, oracleDir, "reset", "--hard", "HEAD")
	if _, err := porcwt.Reset(ctx, tgt, porcwt.ResetOptions{
		Mode:      worktree.ResetHard,
		Target:    "HEAD",
		Committer: committer,
	}); err != nil {
		t.Fatalf("Reset(Hard): %v", err)
	}
	if want, got := h.RunTrimmed(ctx, oracleDir, "status", "--porcelain=v1"), h.RunTrimmed(ctx, oursDir, "status", "--porcelain=v1"); want != got {
		t.Fatalf("status after Reset(Hard) mismatch:\noracle:\n%s\nours:\n%s", want, got)
	}
}
