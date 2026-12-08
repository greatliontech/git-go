// Command basic-in-memory-repo runs commits, history logs, and unified diffs
// completely in memory with zero filesystem access, showing how the same
// worktree and porcelain packages run unchanged over in-memory stores.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	gitdiff "github.com/greatliontech/git-go/porcelain/diff"
	gitlog "github.com/greatliontech/git-go/porcelain/log"
	"github.com/greatliontech/git-go/reference"
	idxmem "github.com/greatliontech/git-go/stores/index/mem"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
)

func main() {
	if err := run(context.Background(), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, out io.Writer) error {
	// 1. Create pure in-memory stores (SHA-256 here; object.SHA1 works identically).
	// OpenTreeSession separates sharedRefs (branches, tags) from privateRefs
	// (HEAD and per-session state) so multiple sessions can share one repo safely.
	objs, err := objmem.New(object.SHA256, objmem.DefaultOptions())
	if err != nil {
		return err
	}
	sharedRefs, err := refmem.New(object.SHA256, refmem.DefaultOptions())
	if err != nil {
		return err
	}
	privateRefs, err := refmem.New(object.SHA256, refmem.DefaultOptions())
	if err != nil {
		return err
	}
	idx, err := idxmem.New(object.SHA256, idxmem.DefaultOptions())
	if err != nil {
		return err
	}

	sessOpts := worktree.DefaultTreeSessionOptions()
	sessOpts.Branch = reference.MustNewName("refs/heads/main")
	wt, ws, err := worktree.OpenTreeSession(ctx, objs, sharedRefs, privateRefs, idx, sessOpts)
	if err != nil {
		return err
	}

	actor := merge.ActorFromIdentity(object.Identity{
		Name:  "Ada Lovelace",
		Email: "ada@example.com",
		When:  object.RecordedTime{Seconds: 1_700_000_000},
	})

	// 2. Write files into the copy-on-write TreeWorkspace and make two commits.
	if err := ws.WriteFile(ctx, "hello.txt", strings.NewReader("v1\n"), worktree.DefaultWriteOptions()); err != nil {
		return err
	}
	if err := commitAll(ctx, wt, "initial commit\n", actor); err != nil {
		return err
	}

	if err := ws.WriteFile(ctx, "hello.txt", strings.NewReader("v1\nv2\n"), worktree.DefaultWriteOptions()); err != nil {
		return err
	}
	if err := commitAll(ctx, wt, "append v2\n", actor); err != nil {
		return err
	}

	// 3. Run the exact same porcelain/log and porcelain/diff packages over the in-memory session.
	logTarget, err := gitlog.ForWorktree(wt)
	if err != nil {
		return err
	}
	history, err := gitlog.Log(ctx, logTarget, gitlog.DefaultOptions())
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "In-memory commits:")
	for _, c := range history.Commits {
		subject, _, _ := strings.Cut(string(c.Message), "\n")
		fmt.Fprintf(out, "  %s %s\n", c.ID.String()[:7], subject)
	}

	diffTarget, err := gitdiff.ForWorktree(wt)
	if err != nil {
		return err
	}
	diffOpts := gitdiff.DefaultOptions()
	diffOpts.Operands = []string{"HEAD~1", "HEAD"}
	diffOpts.IncludePatch = true
	diffRes, err := gitdiff.Diff(ctx, diffTarget, diffOpts)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Diff HEAD~1..HEAD:\n%s", string(diffRes.PatchBytes))
	return nil
}

func commitAll(ctx context.Context, wt *worktree.Worktree, msg string, actor *merge.Actor) error {
	addOpts := worktree.DefaultAddOptions()
	addOpts.All = true
	if _, err := wt.Add(ctx, addOpts); err != nil {
		return err
	}
	commitOpts := worktree.DefaultCommitOptions()
	commitOpts.Prepare.Author = actor
	commitOpts.Prepare.Committer = actor
	commitOpts.Prepare.Message = []byte(msg)
	_, err := wt.Commit(ctx, commitOpts)
	return err
}
