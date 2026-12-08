package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/reference"
	idxmem "github.com/greatliontech/git-go/stores/index/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
)

// computeRenameAwarePRDiff diffs two trees directly from the object store,
// pairs moved files via rename detection, computes diffstats, and renders a
// unified patch containing rename headers.
func computeRenameAwarePRDiff(
	ctx context.Context,
	objs object.Reader,
	baseTree object.Tree,
	prTree object.Tree,
) (content.StatSummary, error) {
	rawDiffs, err := diff.Trees(ctx, baseTree, prTree, diff.DefaultTreeWalkOptions())
	if err != nil {
		return content.StatSummary{}, err
	}

	contentSrc := diff.ReaderContentSource(objs)
	gitDetOpts := diff.DefaultGitDetectionOptions()
	gitDetOpts.Mode = diff.DetectRenames

	pipeOpts := content.DefaultPipelineOptions()
	pipeOpts.Detection.Policy = diff.GitDetectionPolicy(gitDetOpts)
	pipeOpts.Detection.Content = contentSrc
	pipeRes, err := content.RunPipeline(ctx, rawDiffs, pipeOpts)
	if err != nil {
		return content.StatSummary{}, err
	}

	statOpts := content.DefaultStatOptions()
	statOpts.Source = contentSrc
	statSummary, err := content.ComputeStat(ctx, pipeRes.Diffs, statOpts)
	if err != nil {
		return content.StatSummary{}, err
	}

	buildOpts := patch.DefaultBuildOptions()
	buildOpts.Source = contentSrc
	builtPatch, err := patch.Build(ctx, pipeRes.Diffs, buildOpts)
	if err != nil {
		return content.StatSummary{}, err
	}
	patchBytes, err := patch.Format(ctx, builtPatch, patch.DefaultRenderOptions())
	if err != nil {
		return content.StatSummary{}, err
	}
	patchText := string(patchBytes)
	if !strings.Contains(patchText, "rename from pkg/router.go\nrename to internal/router/router.go\n") {
		return content.StatSummary{}, fmt.Errorf("expected rename headers in formatted patch:\n%s", patchText)
	}
	return statSummary, nil
}

// landSignedMergeCommit constructs an SSH-signed 2-parent merge commit over a
// pre-merged tree and advances targetRef only if it still points to mainTip.
func landSignedMergeCommit(
	ctx context.Context,
	objs object.Store,
	refs reference.Store,
	targetRef reference.Name,
	mainTip object.Commit,
	prTip object.Commit,
	mergedTree object.Tree,
	author object.Identity,
	committer object.Identity,
	signer signature.Signer,
) (object.ID, error) {
	unsignedCommit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      mergedTree,
		Parents:   []object.Commit{mainTip, prTip},
		Author:    author,
		Committer: committer,
		Message:   object.NewStringContent("Merge pull request #42 from alice/router-refactor\n"),
	})
	if err != nil {
		return object.ID{}, err
	}
	signedCommit, err := signature.SignCommit(ctx, unsignedCommit, signer, signature.SSH)
	if err != nil {
		return object.ID{}, err
	}
	if err := objs.Persist(ctx, signedCommit); err != nil {
		return object.ID{}, err
	}
	// ExpectID prevents silently overwriting concurrent pushes to targetRef.
	if err := reference.Apply(ctx, refs, reference.Update{
		Name: targetRef,
		Old:  reference.ExpectID(mainTip.ID()),
		New:  reference.SetDirect(signedCommit.ID()),
	}); err != nil {
		return object.ID{}, err
	}
	return signedCommit.ID(), nil
}

// runSquashSession performs a server-side squash merge entirely in memory by
// giving the session its own ephemeral private ref store and index while sharing
// the repository's object store and publishing via CAS at the end.
func runSquashSession(
	ctx context.Context,
	objs object.Store,
	sharedRefs reference.Store,
	targetRef reference.Name,
	expectedTargetTip object.ID,
	prTip object.ID,
	author object.Identity,
	committer object.Identity,
	signer signature.Signer,
) (object.ID, error) {
	privRefs, err := refmem.New(objs.Format(), refmem.DefaultOptions())
	if err != nil {
		return object.ID{}, err
	}
	memIdx, err := idxmem.New(objs.Format(), idxmem.DefaultOptions())
	if err != nil {
		return object.ID{}, err
	}
	defer func() { _ = memIdx.Close() }()

	sessOpts := worktree.DefaultTreeSessionOptions()
	sessOpts.Commit = expectedTargetTip
	wt, _, err := worktree.OpenTreeSession(ctx, objs, sharedRefs, privRefs, memIdx, sessOpts)
	if err != nil {
		return object.ID{}, err
	}

	sqOpts := worktree.DefaultSquashMergeOptions()
	sqOpts.Heads = []object.ID{prTip}
	sqRes, err := wt.SquashMerge(ctx, sqOpts)
	if err != nil {
		return object.ID{}, err
	}
	if !sqRes.Clean {
		return object.ID{}, fmt.Errorf("squash merge had %d conflict(s)", len(sqRes.Conflicts))
	}

	cmOpts := worktree.DefaultCommitOptions()
	cmOpts.Prepare.Author = merge.ActorFromIdentity(author)
	cmOpts.Prepare.Committer = merge.ActorFromIdentity(committer)
	cmOpts.Prepare.Message = []byte("Move router into internal/router (#42)\n")
	cmOpts.Prepare.Signer = signer
	cmOpts.Prepare.SignatureFormats = []signature.Format{signature.SSH}
	squashCommit, err := wt.Commit(ctx, cmOpts)
	if err != nil {
		return object.ID{}, err
	}

	if err := reference.Apply(ctx, sharedRefs, reference.Update{
		Name: targetRef,
		Old:  reference.ExpectID(expectedTargetTip),
		New:  reference.SetDirect(squashCommit.ID()),
	}); err != nil {
		return object.ID{}, err
	}
	return squashCommit.ID(), nil
}

// runRebaseSession replays a PR commit stack onto expectedTargetTip inside an
// isolated in-memory tree session, signing each replayed commit with the forge key.
func runRebaseSession(
	ctx context.Context,
	objs object.Store,
	sharedRefs reference.Store,
	targetRef reference.Name,
	expectedTargetTip object.ID,
	prTip object.ID,
	committer object.Identity,
	signer signature.Signer,
) (object.ID, error) {
	privRefs, err := refmem.New(objs.Format(), refmem.DefaultOptions())
	if err != nil {
		return object.ID{}, err
	}
	memIdx, err := idxmem.New(objs.Format(), idxmem.DefaultOptions())
	if err != nil {
		return object.ID{}, err
	}
	defer func() { _ = memIdx.Close() }()

	sessOpts := worktree.DefaultTreeSessionOptions()
	sessOpts.Commit = prTip
	wt, _, err := worktree.OpenTreeSession(ctx, objs, sharedRefs, privRefs, memIdx, sessOpts)
	if err != nil {
		return object.ID{}, err
	}

	rbOpts := worktree.DefaultRebaseOptions()
	rbOpts.Upstream = expectedTargetTip
	rbOpts.Sequence.Prepare.Committer = merge.ActorFromIdentity(committer)
	rbOpts.Sequence.Prepare.Signer = signer
	rbOpts.Sequence.Prepare.SignatureFormats = []signature.Format{signature.SSH}
	rbRes, err := wt.Rebase(ctx, rbOpts)
	if err != nil {
		return object.ID{}, err
	}
	if !rbRes.Clean {
		return object.ID{}, fmt.Errorf("rebase stopped with %d conflict(s)", len(rbRes.Conflicts))
	}

	if err := reference.Apply(ctx, sharedRefs, reference.Update{
		Name: targetRef,
		Old:  reference.ExpectID(expectedTargetTip),
		New:  reference.SetDirect(rbRes.TipCommitID),
	}); err != nil {
		return object.ID{}, err
	}
	return rbRes.TipCommitID, nil
}

func verifySignedTips(
	ctx context.Context,
	objs object.Reader,
	verifier signature.Verifier,
	tips map[string]object.ID,
) error {
	for label, tipID := range tips {
		rawObj, err := objs.Object(ctx, tipID)
		if err != nil {
			return err
		}
		verdict, err := signature.Verify(ctx, rawObj, verifier, signature.SSH)
		if err != nil || !verdict.Signed || !verdict.Valid {
			return fmt.Errorf("%s commit %s failed SSHSIG verification: verdict=%+v err=%v", label, tipID, verdict, err)
		}
	}
	return nil
}
