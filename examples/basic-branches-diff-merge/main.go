// Command basic-branches-diff-merge demonstrates everyday branch, diff, merge,
// and tag workflows using porcelain/refs, porcelain/worktree, porcelain/diff,
// and worktree.Merge.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	gitdiff "github.com/greatliontech/git-go/porcelain/diff"
	gitrefs "github.com/greatliontech/git-go/porcelain/refs"
	gitwt "github.com/greatliontech/git-go/porcelain/worktree"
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
	dir, err := os.MkdirTemp("", "gitgo-basic-branch-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	initOpts := git.DefaultInitOptions()
	initOpts.InitialBranch = reference.MustNewName("refs/heads/main")
	repo, err := git.Init(ctx, dir, initOpts)
	if err != nil {
		return err
	}
	defer repo.Close()

	wt, err := repo.RequireWorktree(ctx, "demo")
	if err != nil {
		return err
	}
	author := merge.ActorFromIdentity(object.Identity{
		Name:  "Ada Lovelace",
		Email: "ada@example.com",
		When:  object.RecordedTime{Seconds: 1_700_000_000},
	})

	// 1. Seed main with an initial commit.
	if _, err := commitFile(ctx, wt, "hello.txt", "line 1\n", "initial commit\n", author); err != nil {
		return err
	}

	// 2. Create and switch to a feature branch with porcelain/worktree.Switch.
	wtTarget, err := gitwt.ForWorktree(wt)
	if err != nil {
		return err
	}
	swOpts := gitwt.DefaultSwitchOptions()
	swOpts.Target = gitwt.SwitchCreateBranch("feature")
	swOpts.Committer = author
	if _, err := gitwt.Switch(ctx, wtTarget, swOpts); err != nil {
		return err
	}

	featureCommit, err := commitFile(ctx, wt, "hello.txt", "line 1\nline 2 from feature\n", "add greeting line\n", author)
	if err != nil {
		return err
	}

	// 3. Diff main..feature with stat + unified patch via porcelain/diff.
	diffTarget, err := gitdiff.ForRepository(repo)
	if err != nil {
		return err
	}
	diffOpts := gitdiff.DefaultOptions()
	diffOpts.Operands = []string{"main", "feature"}
	diffOpts.IncludeStat = true
	diffOpts.IncludePatch = true
	diffRes, err := gitdiff.Diff(ctx, diffTarget, diffOpts)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Diff main..feature (%d file changed):\n%s", diffRes.Stat.FilesChanged, string(diffRes.PatchBytes))

	// 4. Switch back to main, make a non-conflicting commit, and merge feature.
	backOpts := gitwt.DefaultSwitchOptions()
	backOpts.Target = gitwt.SwitchTo("main")
	backOpts.Committer = author
	if _, err := gitwt.Switch(ctx, wtTarget, backOpts); err != nil {
		return err
	}
	if _, err := commitFile(ctx, wt, "notes.txt", "release notes\n", "add release notes\n", author); err != nil {
		return err
	}

	mergeOpts := worktree.DefaultMergeOptions()
	mergeOpts.Heads = []object.ID{featureCommit}
	mergeOpts.Prepare.Author = author
	mergeOpts.Prepare.Committer = author
	mergeOpts.Prepare.Message = []byte("merge feature into main\n")
	mergeRes, err := wt.Merge(ctx, mergeOpts)
	if err != nil {
		return err
	}
	if !mergeRes.Clean {
		return fmt.Errorf("merge had %d conflict(s)", len(mergeRes.Conflicts))
	}
	fmt.Fprintf(out, "Merged feature -> %s (clean=%v)\n", mergeRes.CommitID.String()[:7], mergeRes.Clean)

	// 5. Tag the merged commit and list branches with porcelain/refs.
	refTarget, err := gitrefs.ForRepository(repo)
	if err != nil {
		return err
	}
	tagOpts := gitrefs.DefaultCreateTagOptions()
	tagOpts.Name = "v0.1.0"
	tagOpts.Annotated = true
	tagOpts.Tagger = author
	tagOpts.Message = []byte("first release\n")
	tagRes, err := gitrefs.CreateTag(ctx, refTarget, tagOpts)
	if err != nil {
		return err
	}

	listOpts := gitrefs.DefaultListReferencesOptions()
	listOpts.Namespace = gitrefs.ListNamespaceBranches
	branches, err := gitrefs.ListReferences(ctx, refTarget, listOpts)
	if err != nil {
		return err
	}
	names := make([]string, 0, len(branches.Records))
	for _, r := range branches.Records {
		names = append(names, r.ShortName)
	}
	fmt.Fprintf(out, "Branches: %s | Tag: %s (%s)\n",
		strings.Join(names, ", "), tagRes.TagResult.Ref, tagRes.TagResult.RefTargetID().String()[:7])
	return nil
}

func commitFile(ctx context.Context, wt *worktree.Worktree, relPath, body, msg string, author *merge.Actor) (object.ID, error) {
	if err := wt.Workspace().WriteFile(ctx, relPath, strings.NewReader(body), worktree.DefaultWriteOptions()); err != nil {
		return object.ID{}, err
	}
	addOpts := worktree.DefaultAddOptions()
	addOpts.Items = worktree.LiteralAddItems(relPath)
	if _, err := wt.Add(ctx, addOpts); err != nil {
		return object.ID{}, err
	}
	commitOpts := worktree.DefaultCommitOptions()
	commitOpts.Prepare.Author = author
	commitOpts.Prepare.Committer = author
	commitOpts.Prepare.Message = []byte(msg)
	res, err := wt.Commit(ctx, commitOpts)
	if err != nil {
		return object.ID{}, err
	}
	return res.ID(), nil
}
