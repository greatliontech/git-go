// Command basic-init-commit-log demonstrates the core everyday workflow:
// initializing an on-disk repository, writing and committing files, reopening
// the repository, walking commit history with porcelain/log, and reading a
// file at a revision with porcelain/log.Show.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	gitlog "github.com/greatliontech/git-go/porcelain/log"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/worktree"
)

func main() {
	if err := run(context.Background(), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, out io.Writer) error {
	dir, err := os.MkdirTemp("", "gitgo-basic-init-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	// 1. Initialize an on-disk repository on refs/heads/main.
	initOpts := git.DefaultInitOptions()
	initOpts.InitialBranch = reference.MustNewName("refs/heads/main")
	repo, err := git.Init(ctx, dir, initOpts)
	if err != nil {
		return err
	}

	wt, err := repo.RequireWorktree(ctx, "init")
	if err != nil {
		_ = repo.Close()
		return err
	}

	// 2. Write, stage, and commit two files through the worktree session.
	author := merge.ActorFromIdentity(object.Identity{
		Name:  "Ada Lovelace",
		Email: "ada@example.com",
		When:  object.RecordedTime{Seconds: 1_700_000_000},
	})
	if err := commitFile(ctx, wt, "README.md", "# Demo\n", "initial commit\n", author); err != nil {
		_ = repo.Close()
		return err
	}
	if err := commitFile(ctx, wt, "cmd/app/main.go", "package main\n\nfunc main() {}\n", "add app entry point\n", author); err != nil {
		_ = repo.Close()
		return err
	}
	if err := repo.Close(); err != nil {
		return err
	}

	// 3. Reopen the repository from disk and inspect history with porcelain/log.
	// git.Open takes an exact .git path or bare repository; use git.Discover to search upward.
	reopened, err := git.Open(ctx, filepath.Join(dir, ".git"), git.DefaultOpenOptions())
	if err != nil {
		return err
	}
	defer reopened.Close()

	target, err := gitlog.ForRepository(reopened)
	if err != nil {
		return err
	}

	logOpts := gitlog.DefaultOptions()
	logOpts.MaxCount = 10
	history, err := gitlog.Log(ctx, target, logOpts)
	if err != nil {
		return err
	}

	fmt.Fprintln(out, "Commits:")
	for _, c := range history.Commits {
		subject, _, _ := strings.Cut(string(c.Message), "\n")
		fmt.Fprintf(out, "  %s %s\n", c.ID.String()[:7], subject)
	}

	// 4. Read a file directly from HEAD without touching the working tree.
	showOpts := gitlog.DefaultShowOptions()
	showOpts.Operands = []string{"HEAD:README.md"}
	shown, err := gitlog.Show(ctx, target, showOpts)
	if err != nil {
		return err
	}
	if len(shown.Records) == 0 || shown.Records[0].Blob == nil {
		return fmt.Errorf("expected blob record for HEAD:README.md")
	}
	fmt.Fprintf(out, "HEAD:README.md => %q\n", string(shown.Records[0].Blob.Bytes))
	return nil
}

func commitFile(ctx context.Context, wt *worktree.Worktree, relPath, body, msg string, author *merge.Actor) error {
	writeOpts := worktree.DefaultWriteOptions()
	writeOpts.CreateParents = true
	if err := wt.Workspace().WriteFile(ctx, relPath, strings.NewReader(body), writeOpts); err != nil {
		return err
	}
	addOpts := worktree.DefaultAddOptions()
	addOpts.Items = worktree.LiteralAddItems(relPath)
	if _, err := wt.Add(ctx, addOpts); err != nil {
		return err
	}
	commitOpts := worktree.DefaultCommitOptions()
	commitOpts.Prepare.Author = author
	commitOpts.Prepare.Committer = author
	commitOpts.Prepare.Message = []byte(msg)
	_, err := wt.Commit(ctx, commitOpts)
	return err
}
