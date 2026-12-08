//go:build gitgo_oracle

package stash_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	porcstash "github.com/greatliontech/git-go/porcelain/stash"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOracleStashCommitBytesStackExportAndImportParity(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-stash-native",
		"REQ-porcelain-oracle",
		"REQ-stash-topology",
		"REQ-stash-message",
		"REQ-stash-parent-messages",
		"REQ-stash-export-root",
		"REQ-stash-export-entry",
		"REQ-stash-import-compose",
	)

	h := testoracle.NewHarness(t)
	ctx := context.Background()

	setupRepo := func(name string) string {
		dir := filepath.Join(t.TempDir(), name)
		h.Run(ctx, filepath.Dir(dir), "init", "--initial-branch=main", dir)
		h.Run(ctx, dir, "config", "user.name", "Stash Author")
		h.Run(ctx, dir, "config", "user.email", "stash@example.com")
		if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("v1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "staged.txt"), []byte("s1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		h.Run(ctx, dir, "add", ".")
		h.RunWith(ctx, testoracle.RunRequest{
			Dir:  dir,
			Args: []string{"commit", "-m", "initial subject\n"},
			Identity: &testoracle.StepIdentity{
				AuthorName:     "Stash Author",
				AuthorEmail:    "stash@example.com",
				AuthorDate:     "1700000100 +0000",
				CommitterName:  "Stash Author",
				CommitterEmail: "stash@example.com",
				CommitterDate:  "1700000100 +0000",
			},
		})
		return dir
	}

	oracleDir := setupRepo("oracle")
	oursDir := setupRepo("ours")

	prepareDirty := func(dir string) {
		if err := os.WriteFile(filepath.Join(dir, "staged.txt"), []byte("s2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		h.Run(ctx, dir, "add", "staged.txt")
		if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("v2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "untracked.txt"), []byte("u1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	prepareDirty(oracleDir)
	prepareDirty(oursDir)

	stepIdent := &testoracle.StepIdentity{
		AuthorName:     "Stash Author",
		AuthorEmail:    "stash@example.com",
		AuthorDate:     "1700000500 +0000",
		CommitterName:  "Stash Author",
		CommitterEmail: "stash@example.com",
		CommitterDate:  "1700000500 +0000",
	}

	// 1. Push 3-parent stash with default message on oracle vs git-go and verify EXACT byte-for-byte commit & tree SHA-1 equality (`REQ-stash-native`)!
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      oracleDir,
		Args:     []string{"stash", "push", "-u"},
		Identity: stepIdent,
	})

	repo, err := gitdir.Open(ctx, filepath.Join(oursDir, ".git"), gitdir.DefaultOpenOptions())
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
	tgt, err := porcstash.ForWorktree(wt)
	if err != nil {
		t.Fatal(err)
	}

	actor := merge.ActorFromIdentity(object.Identity{
		Name:  "Stash Author",
		Email: "stash@example.com",
		When:  object.RecordedTime{Seconds: 1700000500, OffsetMinutes: 0},
	})
	pRes, err := porcstash.Push(ctx, tgt, porcstash.PushOptions{
		UntrackedMode: worktree.StashUntrackedOnly,
		Author:        actor,
		Committer:     actor,
	})
	if err != nil {
		t.Fatalf("porcstash.Push: %v", err)
	}

	oracleW := h.RunTrimmed(ctx, oracleDir, "rev-parse", "refs/stash")
	oursW := h.RunTrimmed(ctx, oursDir, "rev-parse", "refs/stash")
	if oracleW != oursW || pRes.StashCommitID.String() != oracleW {
		oracleCat := string(h.Run(ctx, oracleDir, "cat-file", "-p", "refs/stash"))
		oursCat := string(h.Run(ctx, oursDir, "cat-file", "-p", "refs/stash"))
		t.Fatalf("stash commit W SHA-1 mismatch:\noracle=%s\n%s\nours=%s\n%s", oracleW, oracleCat, oursW, oursCat)
	}

	// 2. Export stash stack on oracle vs git-go (`stash export --to-ref refs/stash-export`) and verify EXACT byte-for-byte export tip SHA-1 equality (`REQ-stash-native`, `REQ-stash-export-root`, `REQ-stash-export-entry`)!
	h.Run(ctx, oracleDir, "stash", "export", "--to-ref", "refs/stash-export")
	expRes, err := porcstash.Export(ctx, tgt, porcstash.ExportOptions{
		TargetRef: reference.MustNewName("refs/stash-export"),
	})
	if err != nil {
		t.Fatalf("porcstash.Export: %v", err)
	}
	oracleExp := h.RunTrimmed(ctx, oracleDir, "rev-parse", "refs/stash-export")
	if expRes.TipCommitID.String() != oracleExp {
		oracleExpCat := string(h.Run(ctx, oracleDir, "cat-file", "-p", "refs/stash-export"))
		oursExpCat := string(h.Run(ctx, oursDir, "cat-file", "-p", expRes.TipCommitID.String()))
		t.Fatalf("stash export tip SHA-1 mismatch:\noracle=%s\n%s\nours=%s\n%s", oracleExp, oracleExpCat, expRes.TipCommitID, oursExpCat)
	}

	// 3. Clear and Import on both sides, then Pop `--index`, verifying identical worktree, index, and empty stack!
	h.Run(ctx, oracleDir, "stash", "clear")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      oracleDir,
		Args:     []string{"stash", "import", "refs/stash-export"},
		Identity: stepIdent,
	})
	h.Run(ctx, oracleDir, "stash", "pop", "--index")

	if _, err := porcstash.Clear(ctx, tgt, porcstash.DefaultClearOptions()); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	if _, err := porcstash.Import(ctx, tgt, porcstash.ImportOptions{
		Revision:  "refs/stash-export",
		Committer: actor,
	}); err != nil {
		t.Fatalf("Import: %v", err)
	}
	popOpts := porcstash.DefaultApplyOptions()
	popOpts.RestoreIndex = true
	if _, err := porcstash.Pop(ctx, tgt, popOpts); err != nil {
		t.Fatalf("Pop: %v", err)
	}

	for _, args := range [][]string{
		{"status", "--porcelain=v1"},
		{"ls-files", "-s"},
		{"stash", "list"},
	} {
		want := strings.Split(h.RunTrimmed(ctx, oracleDir, args...), "\n")
		got := strings.Split(h.RunTrimmed(ctx, oursDir, args...), "\n")
		if !slices.Equal(want, got) {
			t.Fatalf("oracle mismatch for %v:\noracle=%v\nours=%v", args, want, got)
		}
	}
}
