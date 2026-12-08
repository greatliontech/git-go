// Command basic-clone-fetch-push demonstrates cloning an existing repository,
// making a commit in the clone, pushing a branch back to the origin with
// git.Copy, and fetching the new commit into a second clone with
// porcelain/remotesync.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/porcelain/remotesync"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/worktree"
)

func main() {
	if err := run(context.Background(), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, out io.Writer) error {
	root, err := os.MkdirTemp("", "gitgo-basic-clone-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)

	originDir := filepath.Join(root, "origin.git")
	aliceDir := filepath.Join(root, "alice")
	bobDir := filepath.Join(root, "bob")

	// 1. Create a local bare repository to act as the shared remote.
	if err := seedBareOrigin(ctx, originDir); err != nil {
		return err
	}

	// 2. Clone origin into two separate working trees using git.Clone.
	aliceRes, err := git.Clone(ctx, originDir, aliceDir, git.DefaultCloneOptions())
	if err != nil {
		return err
	}
	defer aliceRes.Repository.Close()

	bobRes, err := git.Clone(ctx, originDir, bobDir, git.DefaultCloneOptions())
	if err != nil {
		return err
	}
	defer bobRes.Repository.Close()

	// 3. Alice commits a new file and pushes refs/heads/main back to origin with git.Copy.
	aliceWT, err := aliceRes.Repository.RequireWorktree(ctx, "alice")
	if err != nil {
		return err
	}
	if err := aliceWT.Workspace().WriteFile(ctx, "CHANGELOG.md", strings.NewReader("v1.0\n"), worktree.DefaultWriteOptions()); err != nil {
		return err
	}
	addOpts := worktree.DefaultAddOptions()
	addOpts.Items = worktree.LiteralAddItems("CHANGELOG.md")
	if _, err := aliceWT.Add(ctx, addOpts); err != nil {
		return err
	}
	alice := object.Identity{Name: "Alice", Email: "alice@example.com", When: object.RecordedTime{Seconds: 1_700_000_060}}
	commitOpts := worktree.DefaultCommitOptions()
	commitOpts.Prepare.Author = merge.ActorFromIdentity(alice)
	commitOpts.Prepare.Committer = merge.ActorFromIdentity(alice)
	commitOpts.Prepare.Message = []byte("add changelog\n")
	pushedCommit, err := aliceWT.Commit(ctx, commitOpts)
	if err != nil {
		return err
	}

	pushSpec, err := refspec.Parse("refs/heads/main:refs/heads/main", refspec.ModePush, object.SHA1)
	if err != nil {
		return err
	}
	copyOpts := git.DefaultCopyOptions()
	copyOpts.Specs = []refspec.Spec{pushSpec}
	if _, err := git.Copy(ctx, remote.FromStores(aliceRes.Repository.Objects(), aliceRes.Repository.References()), remote.ToDir(originDir), copyOpts); err != nil {
		return err
	}
	fmt.Fprintf(out, "Alice pushed %s -> origin\n", pushedCommit.ID().String()[:7])

	// 4. Bob fetches the new commit from origin into refs/remotes/origin/main.
	fetchSpec, err := refspec.Parse("+refs/heads/*:refs/remotes/origin/*", refspec.ModeFetch, object.SHA1)
	if err != nil {
		return err
	}
	rem := remote.Default()
	rem.Name = "origin"
	rem.FetchURLs = []string{originDir}
	rem.FetchSpecs = []refspec.Spec{fetchSpec}

	bobTarget, err := remotesync.ForRepository(bobRes.Repository)
	if err != nil {
		return err
	}
	bob := object.Identity{Name: "Bob", Email: "bob@example.com", When: object.RecordedTime{Seconds: 1_700_000_120}}
	fetchOpts := remotesync.DefaultFetchOptions()
	fetchOpts.Target = remotesync.FetchRemote(rem)
	fetchOpts.Dial.UserInitiated = true // local file paths require UserInitiated under the default scheme policy
	fetchOpts.Dial.Carriers = transport.NewCarrierSet(transport.CarrierEntry{
		Name:    "file",
		Carrier: gitdir.NewLocalCarrier(gitdir.DefaultLocalCarrierOptions()),
	})
	fetchOpts.Committer = bob
	if _, err := remotesync.Fetch(ctx, bobTarget, fetchOpts); err != nil {
		return err
	}

	originMain, err := bobRes.Repository.References().Lookup(ctx, reference.MustNewName("refs/remotes/origin/main"))
	if err != nil {
		return err
	}
	if originMain.TargetID() != pushedCommit.ID() {
		return fmt.Errorf("fetched %s, want %s", originMain.TargetID(), pushedCommit.ID())
	}
	fmt.Fprintf(out, "Bob fetched refs/remotes/origin/main = %s (match=true)\n",
		originMain.TargetID().String()[:7])
	return nil
}

func seedBareOrigin(ctx context.Context, bareDir string) error {
	initOpts := git.DefaultInitOptions()
	initOpts.Bare = true
	initOpts.InitialBranch = reference.MustNewName("refs/heads/main")
	repo, err := git.Init(ctx, bareDir, initOpts)
	if err != nil {
		return err
	}
	defer repo.Close()

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("# Upstream\n"))
	if err != nil {
		return err
	}
	tree, err := object.PutPaths(ctx, object.SHA1, nil, object.MustNewPathEntry("README.md", object.ModeRegular, blob))
	if err != nil {
		return err
	}
	ident := object.Identity{Name: "Seed", Email: "seed@example.com", When: object.RecordedTime{Seconds: 1_700_000_000}}
	commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("initial seed\n"),
	})
	if err != nil {
		return err
	}
	if err := repo.Objects().Persist(ctx, commit); err != nil {
		return err
	}
	return reference.Apply(ctx, repo.References(), reference.Update{
		Name: reference.MustNewName("refs/heads/main"),
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(commit.ID()),
	})
}
