// Command on-disk-worktrees-and-reftable demonstrates initializing a SHA-256
// repository backed by the reftable reference store, discovering layouts
// upward, enforcing cross-worktree checked-out branch protection, managing
// linked worktrees and orphan branches, and running porcelain/maintenance.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/maintenance"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/worktree"
)

type reftableWorktreeOutcome struct {
	DiscoveredBackend        gitdir.RefBackend
	DuplicateCheckoutBlocked bool
	CheckedOutDeleteBlocked  bool
	ActiveRegistrations      int
	PostRemoveRegistrations  int
	OrphanWasUnborn          bool
	OrphanCommitParents      int
	OrphanCommitID           object.ID
	CompletedMaintTasks      []maintenance.TaskName
}

func main() {
	if err := run(context.Background(), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, out io.Writer) error {
	_, err := runOnDiskWorktreeShowcase(ctx, out)
	return err
}

func runOnDiskWorktreeShowcase(ctx context.Context, out io.Writer) (reftableWorktreeOutcome, error) {
	baseDir, err := os.MkdirTemp("", "gitgo-worktrees-reftable-*")
	if err != nil {
		return reftableWorktreeOutcome{}, err
	}
	defer os.RemoveAll(baseDir)

	mainDir := filepath.Join(baseDir, "main-wt")
	mainBranch := reference.MustNewName("refs/heads/main")
	featureBranch := reference.MustNewName("refs/heads/feature")
	orphanBranch := reference.MustNewName("refs/heads/docs-orphan")

	// 1. Initialize an on-disk SHA-256 repository backed by gitdir.RefBackendReftable via git.Init.
	initOpts := git.DefaultInitOptions()
	initOpts.Format = object.SHA256
	initOpts.RefBackend = gitdir.RefBackendReftable
	initOpts.InitialBranch = mainBranch

	seeded, err := git.Init(ctx, mainDir, initOpts)
	if err != nil {
		return reftableWorktreeOutcome{}, err
	}
	if err := seeded.Close(); err != nil {
		return reftableWorktreeOutcome{}, err
	}

	// 2. Discover upward from a nested subdirectory and reopen via Layout.Open.
	nestedDir := filepath.Join(mainDir, "internal", "storage")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		return reftableWorktreeOutcome{}, err
	}
	discOpts := git.DefaultDiscoverOptions()
	discOpts.CeilingDirs = []string{baseDir}

	layout, err := git.Discover(ctx, nestedDir, discOpts)
	if err != nil {
		return reftableWorktreeOutcome{}, err
	}
	repo, err := layout.Open(ctx, gitdir.DefaultOpenOptions())
	if err != nil {
		return reftableWorktreeOutcome{}, err
	}
	defer repo.Close()

	// Seed an initial commit on refs/heads/main and create refs/heads/feature.
	mainWT, err := repo.RequireWorktree(ctx, "seed")
	if err != nil {
		return reftableWorktreeOutcome{}, err
	}
	if err := mainWT.Workspace().WriteFile(ctx, "service.go", strings.NewReader("package service\n"), worktree.DefaultWriteOptions()); err != nil {
		return reftableWorktreeOutcome{}, err
	}
	addAll := worktree.DefaultAddOptions()
	addAll.All = true
	if _, err := mainWT.Add(ctx, addAll); err != nil {
		return reftableWorktreeOutcome{}, err
	}
	actor := merge.ActorFromIdentity(object.Identity{
		Name:  "Platform Bot",
		Email: "platform@example.com",
		When:  object.RecordedTime{Seconds: 1_700_000_000},
	})
	cOpts := worktree.DefaultCommitOptions()
	cOpts.Prepare.Author = actor
	cOpts.Prepare.Committer = actor
	cOpts.Prepare.Message = []byte("initial service commit\n")
	mainCommit, err := mainWT.Commit(ctx, cOpts)
	if err != nil {
		return reftableWorktreeOutcome{}, err
	}

	if err := reference.Apply(ctx, repo.References(), reference.Update{
		Name: featureBranch,
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(mainCommit.ID()),
	}); err != nil {
		return reftableWorktreeOutcome{}, err
	}

	// 3. Demonstrate cross-worktree checked-out branch protection (repository.ErrCheckedOutBranch).
	_, _, dupCheckoutErr := repo.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   filepath.Join(baseDir, "dup-main"),
		ID:     "dup-main",
		Branch: mainBranch,
	})
	deleteCheckedOutErr := reference.Apply(ctx, repo.References(), reference.Update{
		Name: mainBranch,
		Old:  reference.ExpectID(mainCommit.ID()),
		New:  reference.Delete(),
	})

	// 4. Add a linked worktree on refs/heads/feature and materialize its checkout.
	linkedDir := filepath.Join(baseDir, "linked-wt")
	linkedWT, regInfo, err := repo.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   linkedDir,
		ID:     "linked-wt",
		Branch: featureBranch,
	})
	if err != nil {
		return reftableWorktreeOutcome{}, err
	}

	cObj, err := repo.Objects().Object(ctx, mainCommit.ID())
	if err != nil {
		return reftableWorktreeOutcome{}, err
	}
	mainTree, err := cObj.(object.Commit).Tree(ctx)
	if err != nil {
		return reftableWorktreeOutcome{}, err
	}
	coOpts := worktree.DefaultCheckoutOptions()
	coOpts.TargetTree = mainTree
	if _, err := linkedWT.Checkout(ctx, coOpts); err != nil {
		return reftableWorktreeOutcome{}, err
	}

	// 5. Switch the linked worktree to an unborn orphan branch and create a parentless root commit.
	swOpts := worktree.DefaultSwitchOptions()
	swOpts.TargetBranch = orphanBranch
	swOpts.Orphan = true
	if _, err := linkedWT.Switch(ctx, swOpts); err != nil {
		return reftableWorktreeOutcome{}, err
	}

	headBeforeCommit, err := reference.Resolve(ctx, linkedWT.References(), reference.MustNewName("HEAD"))
	if err != nil && !errors.Is(err, reference.ErrNotExist) {
		return reftableWorktreeOutcome{}, err
	}
	orphanWasUnborn := headBeforeCommit.Unborn

	if err := linkedWT.Workspace().WriteFile(ctx, "docs/README.md", strings.NewReader("# Standalone Docs Branch\n"), worktree.WriteOptions{CreateParents: true}); err != nil {
		return reftableWorktreeOutcome{}, err
	}
	if _, err := linkedWT.Add(ctx, addAll); err != nil {
		return reftableWorktreeOutcome{}, err
	}
	orphanCommitOpts := worktree.DefaultCommitOptions()
	orphanCommitOpts.Prepare.Author = actor
	orphanCommitOpts.Prepare.Committer = actor
	orphanCommitOpts.Prepare.Message = []byte("docs: bootstrap orphan site history\n")
	orphanRes, err := linkedWT.Commit(ctx, orphanCommitOpts)
	if err != nil {
		return reftableWorktreeOutcome{}, err
	}

	orphanObj, err := repo.Objects().Object(ctx, orphanRes.ID())
	if err != nil {
		return reftableWorktreeOutcome{}, err
	}
	orphanParents, err := orphanObj.(object.Commit).Parents(ctx)
	if err != nil {
		return reftableWorktreeOutcome{}, err
	}

	// 6. Inspect registrations via ListWorktreeRegistrations, then remove the linked worktree cleanly.
	mgr, err := repo.RequireWorktreeManager("inspect-registrations")
	if err != nil {
		return reftableWorktreeOutcome{}, err
	}
	regsDuring, err := mgr.ListWorktreeRegistrations(ctx)
	if err != nil {
		return reftableWorktreeOutcome{}, err
	}

	if err := repo.RemoveWorktree(ctx, worktree.TargetID(regInfo.ID), worktree.DefaultRemoveWorktreeOptions()); err != nil {
		return reftableWorktreeOutcome{}, err
	}
	regsAfter, err := mgr.ListWorktreeRegistrations(ctx)
	if err != nil {
		return reftableWorktreeOutcome{}, err
	}

	// 7. Run porcelain/maintenance (repack, MIDX, reachability bitmaps, commit-graph, reftable compaction).
	maintTarget, err := maintenance.ForRepository(repo)
	if err != nil {
		return reftableWorktreeOutcome{}, err
	}
	runOpts := maintenance.DefaultRunOptions(time.Unix(1_700_000_500, 0).UTC())
	runOpts.Selection.Tasks = []maintenance.TaskName{
		maintenance.TaskRepack,
		maintenance.TaskMIDX,
		maintenance.TaskWriteBitmaps,
		maintenance.TaskCommitGraph,
		maintenance.TaskPackRefs,
	}
	runOpts.Repack.Mode = maintenance.RewriteModeAllIntoOne
	runOpts.Repack.RetireRedundant = true

	maintRes, err := maintenance.Run(ctx, maintTarget, runOpts)
	if err != nil {
		return reftableWorktreeOutcome{}, err
	}

	outcome := reftableWorktreeOutcome{
		DiscoveredBackend:        layout.Format.RefBackend,
		DuplicateCheckoutBlocked: errors.Is(dupCheckoutErr, repository.ErrCheckedOutBranch),
		CheckedOutDeleteBlocked:  errors.Is(deleteCheckedOutErr, repository.ErrCheckedOutBranch),
		ActiveRegistrations:      len(regsDuring),
		PostRemoveRegistrations:  len(regsAfter),
		OrphanWasUnborn:          orphanWasUnborn,
		OrphanCommitParents:      len(orphanParents),
		OrphanCommitID:           orphanRes.ID(),
		CompletedMaintTasks:      maintRes.CompletedTasks,
	}

	fmt.Fprintf(out, "discovered layout backend=%s (gitdir=%s)\n", outcome.DiscoveredBackend, layout.GitDir)
	fmt.Fprintf(out, "checked-out branch protection: dupWorktreeRefused=%v deleteRefused=%v\n",
		outcome.DuplicateCheckoutBlocked, outcome.CheckedOutDeleteBlocked)
	fmt.Fprintf(out, "orphan branch switch: unbornBeforeCommit=%v rootCommit=%s parents=%d\n",
		outcome.OrphanWasUnborn, outcome.OrphanCommitID.String()[:12], outcome.OrphanCommitParents)
	fmt.Fprintf(out, "linked worktree registrations: active=%d afterRemove=%d\n",
		outcome.ActiveRegistrations, outcome.PostRemoveRegistrations)
	fmt.Fprintf(out, "porcelain/maintenance completed tasks: %v\n", outcome.CompletedMaintTasks)

	return outcome, nil
}
