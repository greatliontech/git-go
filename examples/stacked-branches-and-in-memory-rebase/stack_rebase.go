package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/rerere"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	idxmem "github.com/greatliontech/git-go/stores/index/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
)

// openMemSession opens an isolated in-memory TreeWorkspace session over repo's
// raw object and shared reference stores. Using fresh private refmem and idxmem
// stores keeps HEAD, staging index, and sequencer state completely isolated from
// the on-disk working tree while still writing commits and branch updates to repo.
func openMemSession(
	ctx context.Context,
	repo *repository.Repository,
	branch reference.Name,
	detached object.ID,
) (*worktree.Worktree, *worktree.TreeWorkspace, error) {
	privRefs, err := refmem.New(object.SHA256, refmem.DefaultOptions())
	if err != nil {
		return nil, nil, err
	}
	memIdx, err := idxmem.New(object.SHA256, idxmem.DefaultOptions())
	if err != nil {
		return nil, nil, err
	}
	sOpts := worktree.DefaultTreeSessionOptions()
	if !branch.IsZero() {
		sOpts.Branch = branch
	} else {
		sOpts.Commit = detached
	}
	return worktree.OpenTreeSession(ctx, repo.RawObjects(), repo.RawReferences(), privRefs, memIdx, sOpts)
}

// newMemRerereRecorder builds a porcelain/rerere recorder backed by an in-memory
// filetree so conflict recordings stay purely in memory with AutoUpdate enabled.
func newMemRerereRecorder(clock object.Clock) (*rerere.Recorder, error) {
	rrStore, err := rerere.NewTreeStore(
		filetree.NewMem(filetree.MemOptions{}),
		rerere.DefaultTreeStoreOptions(object.SHA256),
	)
	if err != nil {
		return nil, err
	}
	recOpts := rerere.DefaultRecorderOptions()
	recOpts.AutoUpdate = true
	recOpts.Clock = clock
	return rerere.NewRecorder(rrStore, recOpts)
}

// trainRerereConflict records the manual conflict resolution for config.txt once
// inside a throwaway detached in-memory session without moving any branch ref.
func trainRerereConflict(
	ctx context.Context,
	repo *repository.Repository,
	recorder *rerere.Recorder,
	ontoID object.ID,
	conflictCommitID object.ID,
	clock object.Clock,
) error {
	trainWT, trainWS, err := openMemSession(ctx, repo, reference.Name{}, ontoID)
	if err != nil {
		return err
	}

	cpTrain := worktree.DefaultCherryPickOptions()
	cpTrain.Commits = []object.ID{conflictCommitID}
	cpTrain.ConflictRecorder = recorder
	cpTrain.AutoUpdateRerere = true
	cpTrain.Prepare.Committer = makeActor(1_700_000_500)
	cpTrain.Prepare.Clock = clock
	trainRes, err := trainWT.CherryPick(ctx, cpTrain)
	if err != nil {
		return err
	}
	if !trainRes.Stopped {
		return fmt.Errorf("expected training cherry-pick to stop on conflict")
	}

	const resolvedConfig = "header=v1\ntimeout=30 // merged with auth stack\nretries=3\n"
	if err := trainWS.WriteFile(ctx, "config.txt", strings.NewReader(resolvedConfig), worktree.DefaultWriteOptions()); err != nil {
		return err
	}
	if _, err := trainWT.Add(ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("config.txt")}); err != nil {
		return err
	}

	contTrain := worktree.DefaultContinueOptions()
	contTrain.ConflictRecorder = recorder
	contTrain.Committer = makeActor(1_700_000_510)
	contTrain.Clock = clock
	_, err = trainWT.Continue(ctx, contTrain)
	return err
}

// restackAndCherryPick rebases the stacked branch series (stack/auth -> stack/ui)
// onto main inside an in-memory TreeSession, replays the config.txt resolution
// via rerere, and cherry-picks the hotfix commit onto the resulting stack/ui tip.
func restackAndCherryPick(
	ctx context.Context,
	f *stackedFixture,
	recorder *rerere.Recorder,
) (*worktree.TreeWorkspace, []string, error) {
	rebaseWT, rebaseWS, err := openMemSession(ctx, f.repo, f.stackUI, object.ID{})
	if err != nil {
		return nil, nil, err
	}

	// Explicit interactive instructions squash the fixup! commit into s1Commit,
	// move refs/heads/stack/auth to the squashed commit via InstUpdateRef, and
	// replay stack/ui on top in one atomic rebase sequence.
	rbOpts := worktree.DefaultRebaseOptions()
	rbOpts.Onto = f.mainTipID
	rbOpts.ConflictRecorder = recorder
	rbOpts.AutoUpdateRerere = opt.ToggleTrue
	rbOpts.Sequence.Prepare.Committer = makeActor(1_700_000_600)
	rbOpts.Sequence.Prepare.Clock = f.fixedClock
	rbOpts.Instructions = []merge.Instruction{
		{Kind: merge.InstPick, Commit: f.s1Commit, Subject: "feat(auth): raise timeout to 20s"},
		{Kind: merge.InstFixup, Commit: f.s1FixCommit, Subject: "fixup! feat(auth): raise timeout to 20s"},
		{Kind: merge.InstUpdateRef, Ref: f.stackAuth},
		{Kind: merge.InstPick, Commit: f.s2Commit, Subject: "feat(ui): add login screen"},
	}

	rbRes, err := rebaseWT.Rebase(ctx, rbOpts)
	if err != nil {
		return nil, nil, err
	}
	if !rbRes.Stopped {
		return nil, nil, fmt.Errorf("expected rebase to pause at rerere-resolved conflict step")
	}
	autoUpdated := recorder.LastSummary().AutoUpdatedPaths

	// Because rerere replayed and auto-staged config.txt into the in-memory index,
	// Continue immediately completes the fixup, updates stack/auth, and picks stack/ui.
	contRebase := worktree.DefaultContinueOptions()
	contRebase.Message = []byte("feat(auth): tune timeout and token verifier\n")
	contRebase.ConflictRecorder = recorder
	contRebase.AutoUpdateRerere = opt.ToggleTrue
	contRebase.Committer = makeActor(1_700_000_610)
	contRebase.Clock = f.fixedClock
	contOut, err := rebaseWT.Continue(ctx, contRebase)
	if err != nil {
		return nil, nil, err
	}
	if contOut.Stopped || !contOut.Clean {
		return nil, nil, fmt.Errorf("expected rebase Continue to complete cleanly, got %+v", contOut)
	}

	// Cherry-pick hotfix onto the restacked stack/ui tip inside the same session.
	cpOpts := worktree.DefaultCherryPickOptions()
	cpOpts.Commits = []object.ID{f.hotfixCommit.ID()}
	cpOpts.Prepare.Committer = makeActor(1_700_000_700)
	cpOpts.Prepare.Clock = f.fixedClock
	cpOut, err := rebaseWT.CherryPick(ctx, cpOpts)
	if err != nil {
		return nil, nil, err
	}
	if cpOut.Stopped || !cpOut.Clean {
		return nil, nil, fmt.Errorf("expected cherry-pick to succeed cleanly, got %+v", cpOut)
	}

	return rebaseWS, autoUpdated, nil
}
