// Command hybrid-repo-assembly demonstrates assembling a repository.Repository
// from heterogeneous storage backends: a custom SQLite reference.Store, tiered
// loose/pack object stores, an in-memory index, and a confined filesystem
// workspace with no .git directory anywhere on disk.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/clone"
	porclog "github.com/greatliontech/git-go/porcelain/log"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/worktree"
)

func main() {
	if err := run(context.Background(), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "hybrid-repo-assembly: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, out io.Writer) error {
	const format = object.SHA256

	// 1. Seed a pure in-memory upstream repository to clone from.
	upObjs, upRefs, err := seedUpstream(ctx, format)
	if err != nil {
		return fmt.Errorf("seed upstream: %w", err)
	}

	// 2. Assemble the .git-free hybrid workspace: SQLite refs, pack + loose
	// object tiers, an in-memory index, and a confined checkout directory.
	hw, err := openHybridWorkspace(ctx, format)
	if err != nil {
		return err
	}
	defer hw.Close()

	// 3. CloneInto the hybrid stores and materialize files into checkoutDir.
	cloneTarget, err := clone.ForWorktree(hw.repo, hw.wt)
	if err != nil {
		return err
	}
	cloneOpts := git.DefaultCloneIntoOptions()
	cloneOpts.InitialBranch = reference.MustNewName("refs/heads/main")
	if _, err := git.CloneInto(ctx, clone.FromStores(upObjs, upRefs), cloneTarget, cloneOpts); err != nil {
		return fmt.Errorf("CloneInto: %w", err)
	}

	// Verify prefix-conflict protection via reference.PlanBatch in SQLite.
	conflictErr := reference.Apply(ctx, hw.repo.References(), reference.Update{
		Name: reference.MustNewName("refs/heads/main/nested"),
		Old:  reference.ExpectNoRef(),
		New:  reference.SetSymbolic(reference.MustNewName("refs/heads/main")),
	})
	if !errors.Is(conflictErr, reference.ErrNameConflict) {
		return fmt.Errorf("expected ErrNameConflict on prefix collision, got %v", conflictErr)
	}

	// 4. Stage and commit a new file on refs/heads/main.
	mainCommitID, err := commitFile(ctx, hw.wt, hw.ws,
		"service/health.go",
		"package service\n\nfunc Healthy() bool { return true }\n",
		"add health endpoint\n",
		1700000120,
	)
	if err != nil {
		return fmt.Errorf("commit on main: %w", err)
	}

	// 5. Switch to a new feature branch, commit there, then switch back to main.
	featureBranch := reference.MustNewName("refs/heads/feature/sqlite-metrics")
	swFeature := worktree.DefaultSwitchOptions()
	swFeature.TargetBranch = featureBranch
	swFeature.CreateBranch = true
	if _, err := hw.wt.Switch(ctx, swFeature); err != nil {
		return fmt.Errorf("switch to feature branch: %w", err)
	}

	if _, err := commitFile(ctx, hw.wt, hw.ws,
		"service/metrics.go",
		"package service\n\nconst MetricsEnabled = true\n",
		"add sqlite metrics collector\n",
		1700000180,
	); err != nil {
		return fmt.Errorf("commit on feature: %w", err)
	}

	swBack := worktree.DefaultSwitchOptions()
	swBack.TargetBranch = reference.MustNewName("refs/heads/main")
	if _, err := hw.wt.Switch(ctx, swBack); err != nil {
		return fmt.Errorf("switch back to main: %w", err)
	}

	if _, err := os.Stat(filepath.Join(hw.checkoutDir, "service", "metrics.go")); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("expected service/metrics.go absent after switching back to main, got err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(hw.checkoutDir, "service", "health.go")); err != nil {
		return fmt.Errorf("expected service/health.go present on main: %w", err)
	}

	// 6. Confirm zero .git entries exist anywhere under rootDir and inspect stores.
	dotGitFound, err := hasDotGitDir(hw.rootDir)
	if err != nil {
		return err
	}
	if dotGitFound {
		return errors.New("unexpected .git entry found in hybrid layout")
	}

	looseCount, err := countObjects(ctx, hw.looseStore)
	if err != nil {
		return err
	}
	sqlRefNames, err := listRefNames(ctx, hw.sqlRefs)
	if err != nil {
		return err
	}

	// 7. Query history across both branches via porcelain/log.
	logTarget, err := porclog.ForWorktree(hw.wt)
	if err != nil {
		return err
	}
	logOpts := porclog.DefaultOptions()
	logOpts.Operands = []string{"refs/heads/main", "refs/heads/feature/sqlite-metrics"}
	logOpts.Decorate = porclog.DecorateShort
	logOpts.IncludeTreeDiff = true
	logRes, err := porclog.Log(ctx, logTarget, logOpts)
	if err != nil {
		return fmt.Errorf("porcelain/log: %w", err)
	}

	printHybridSummary(out, dotGitFound, len(hw.packStore.Packfiles()), looseCount, sqlRefNames, mainCommitID, logRes.Commits)
	return nil
}
