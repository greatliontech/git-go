// Command stacked-branches-and-in-memory-rebase demonstrates rebasing and
// cherry-picking a stacked feature branch series purely in memory via
// worktree.OpenTreeSession with porcelain/rerere conflict replay while keeping
// a dirty checked-out working tree untouched.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

type stackedOutcome struct {
	MainTipID            object.ID
	RestackedAuthID      object.ID
	RestackedAuthParent  object.ID
	FinalStackUITipID    object.ID
	RerereAutoUpdated    []string
	StackUIFiles         map[string]string
	DirtyWorktreeAppBody string
	DirtyStagedPresent   bool
	DirtyHeadBranch      reference.Name
}

func main() {
	if err := run(context.Background(), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, out io.Writer) error {
	_, err := runStackedShowcase(ctx, out)
	return err
}

func runStackedShowcase(ctx context.Context, out io.Writer) (stackedOutcome, error) {
	tmpDir, err := os.MkdirTemp("", "gitgo-stacked-rebase-*")
	if err != nil {
		return stackedOutcome{}, err
	}
	defer os.RemoveAll(tmpDir)

	// 1. Seed an on-disk repository with stacked branches (stack/auth -> stack/ui),
	//    a side hotfix branch, a conflicting advance on main, and uncommitted staged
	//    and unstaged WIP edits in the primary working tree.
	f, err := seedStackedRepo(ctx, filepath.Join(tmpDir, "repo"))
	if err != nil {
		return stackedOutcome{}, err
	}
	defer f.repo.Close()

	// 2. Create an in-memory rerere recorder and train it once on the config.txt
	//    conflict inside a throwaway detached TreeSession.
	recorder, err := newMemRerereRecorder(f.fixedClock)
	if err != nil {
		return stackedOutcome{}, err
	}
	if err := trainRerereConflict(ctx, f.repo, recorder, f.mainTipID, f.s1Commit.ID(), f.fixedClock); err != nil {
		return stackedOutcome{}, err
	}

	// 3. Restack stack/auth and stack/ui onto main purely in memory using
	//    interactive instructions (pick + fixup + update-ref + pick) with
	//    automatic rerere replay, then cherry-pick hotfix onto stack/ui.
	rebaseWS, autoUpdated, err := restackAndCherryPick(ctx, f, recorder)
	if err != nil {
		return stackedOutcome{}, err
	}

	// 4. Inspect the restacked refs, materialized in-memory files, and confirm
	//    the primary on-disk working tree still holds its exact local WIP state.
	outcome, err := collectOutcome(ctx, f, rebaseWS, autoUpdated)
	if err != nil {
		return stackedOutcome{}, err
	}

	fmt.Fprintf(out, "rerere auto-updated conflict paths in TreeWorkspace: %v\n", outcome.RerereAutoUpdated)
	fmt.Fprintf(out, "restacked stack/auth=%s (parent main=%s)\n",
		outcome.RestackedAuthID.String()[:12], outcome.RestackedAuthParent.String()[:12])
	fmt.Fprintf(out, "restacked + cherry-picked stack/ui=%s (files=%d)\n",
		outcome.FinalStackUITipID.String()[:12], len(outcome.StackUIFiles))
	fmt.Fprintf(out, "primary on-disk worktree untouched: HEAD=%s stagedWIP=%v unstagedPreserved=%v\n",
		outcome.DirtyHeadBranch, outcome.DirtyStagedPresent, outcome.DirtyWorktreeAppBody == unstagedWIP)

	return outcome, nil
}
