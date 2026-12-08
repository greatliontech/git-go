//go:build gitgo_oracle

package archive_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	parchive "github.com/greatliontech/git-go/porcelain/archive"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOracleArchiveDefaultRulesAndWorktreeAttributesByteParity(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-archive-rules",
		"REQ-archive-worktree-rules",
		"REQ-archive-tar-identity",
	)
	ctx := context.Background()
	h := testoracle.NewHarness(t)

	repoDir := t.TempDir()
	h.Run(ctx, repoDir, "init", "--initial-branch=main")
	h.Run(ctx, repoDir, "config", "user.name", "Oracle User")
	h.Run(ctx, repoDir, "config", "user.email", "oracle@example.com")

	write := func(rel, content string) {
		full := filepath.Join(repoDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write(".gitattributes", "ignored.txt export-ignore\n")
	write("ignored.txt", "secret\n")
	write("kept.txt", "committed-kept\n")
	write("sub/file.txt", "sub-committed\n")
	h.Run(ctx, repoDir, "add", ".")
	h.Run(ctx, repoDir, "commit", "-m", "initial")

	// Modify root `.gitattributes`, add `sub/.gitattributes`, and modify `kept.txt` in working tree (without committing) so `--worktree-attributes` uses working-tree rules while archiving committed `HEAD` content!
	write("sub/.gitattributes", "file.txt export-ignore\n")
	write(".gitattributes", "kept.txt export-ignore\n")
	write("kept.txt", "dirty-worktree-bytes\n")

	oracleDefaultTar := h.Run(ctx, repoDir, "archive", "--format=tar", "HEAD")
	oracleWorktreeTar := h.Run(ctx, repoDir, "archive", "--format=tar", "--worktree-attributes", "HEAD")

	repo, err := gitdir.Open(ctx, filepath.Join(repoDir, ".git"), gitdir.DefaultOpenOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gitdir.Close(repo) }()
	wt, err := repo.Worktree(ctx)
	if err != nil {
		t.Fatal(err)
	}

	headRes, err := reference.Resolve(ctx, repo.References(), reference.MustNewName("HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	co, err := repo.Objects().Object(ctx, headRes.ID)
	if err != nil {
		t.Fatal(err)
	}
	pc, err := revision.PeelToCommit(ctx, object.BindReader(co, repo.Objects()))
	if err != nil {
		t.Fatal(err)
	}
	headCommit := object.BindReader(pc, repo.Objects()).(object.Commit)
	headTree, err := headCommit.Tree(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Default rules (`WorktreeAttributes == false`) -> byte-identical tar with `git archive --format=tar HEAD`!
	var gotDefault bytes.Buffer
	defOpts := parchive.DefaultOptions()
	defOpts.Commit = headCommit
	defOpts.Tree = headTree
	defOpts.Objects = repo.Objects()
	defOpts.Output = &gotDefault
	defOpts.Workspace = wt.Workspace()
	defOpts.Index = wt.IndexStore()
	if _, err := parchive.Generate(ctx, defOpts); err != nil {
		t.Fatalf("Generate(default): %v", err)
	}
	if !bytes.Equal(gotDefault.Bytes(), oracleDefaultTar) {
		t.Fatalf("default tar byte mismatch (got %d bytes, oracle %d bytes)", gotDefault.Len(), len(oracleDefaultTar))
	}

	// 2. `--worktree-attributes` (`WorktreeAttributes == true`) -> byte-identical tar with `git archive --format=tar --worktree-attributes HEAD`!
	var gotWorktree bytes.Buffer
	wtOpts := defOpts
	wtOpts.Output = &gotWorktree
	wtOpts.WorktreeAttributes = true
	if _, err := parchive.Generate(ctx, wtOpts); err != nil {
		t.Fatalf("Generate(WorktreeAttributes): %v", err)
	}
	if !bytes.Equal(gotWorktree.Bytes(), oracleWorktreeTar) {
		t.Fatalf("worktree-attributes tar byte mismatch (got %d bytes, oracle %d bytes)", gotWorktree.Len(), len(oracleWorktreeTar))
	}
}
