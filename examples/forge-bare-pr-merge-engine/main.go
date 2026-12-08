// Command forge-bare-pr-merge-engine demonstrates zero-worktree pull-request
// diffstats and unified patches, three-way merge conflict previews, in-memory
// squash merges and rebases, server-side SSH commit signing, and atomic CAS
// reference updates over bare stores.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

func main() {
	if err := run(context.Background(), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, out io.Writer) error {
	// Seed bare in-memory object and reference stores with main, a 2-commit
	// rename PR (#42), and a conflicting PR tree — zero files touched on disk.
	env, err := setupPRDemo(ctx)
	if err != nil {
		return err
	}

	// 1. Compute rename-aware diffstat and unified patch directly from trees.
	statSummary, err := computeRenameAwarePRDiff(ctx, env.objs, env.baseTree, env.pr2Tree)
	if err != nil {
		return err
	}

	// 2. Check mergeability with 3-way merge.Trees for both a clean rename merge
	// and a conflicting change to the same header lines.
	ortRes, err := merge.Trees(ctx, env.objs, env.baseTree, env.mainTipTree, env.pr2Tree, merge.DefaultTreeOptions())
	if err != nil {
		return err
	}
	if !ortRes.Clean() {
		return fmt.Errorf("expected clean 3-way rename merge, got %d conflict(s)", len(ortRes.Conflicts))
	}
	conflictCheck, err := merge.Trees(ctx, env.objs, env.baseTree, env.mainTipTree, env.conflictTree, merge.DefaultTreeOptions())
	if err != nil {
		return err
	}
	if conflictCheck.Clean() || len(conflictCheck.Conflicts) != 1 {
		return fmt.Errorf("expected 1 conflict in conflicting PR preview, got clean=%v conflicts=%d",
			conflictCheck.Clean(), len(conflictCheck.Conflicts))
	}

	// 3. Strategy A: Persist a signed 2-parent merge commit and publish via CAS.
	mergeTipID, err := landSignedMergeCommit(
		ctx, env.objs, env.sharedRefs, env.mainRef,
		env.mainTip, env.pr2Commit, ortRes.Tree,
		env.authorAlice, env.forgeWebIdent, env.forgeSigner,
	)
	if err != nil {
		return err
	}

	// Confirm a stale ExpectID(mainTip) update is atomically rejected.
	staleCASErr := reference.Apply(ctx, env.sharedRefs, reference.Update{
		Name: env.mainRef,
		Old:  reference.ExpectID(env.mainTip.ID()),
		New:  reference.SetDirect(mergeTipID),
	})
	if !errors.Is(staleCASErr, reference.ErrWrongOldValue) {
		return fmt.Errorf("expected ErrWrongOldValue on stale CAS update, got %v", staleCASErr)
	}

	// 4. Strategy B: In-memory squash merge via isolated worktree.OpenTreeSession.
	squashTipID, err := runSquashSession(
		ctx, env.objs, env.sharedRefs, env.squashRef,
		env.mainTip.ID(), env.pr2Commit.ID(),
		env.authorAlice, env.forgeWebIdent, env.forgeSigner,
	)
	if err != nil {
		return fmt.Errorf("in-memory squash merge: %w", err)
	}

	// 5. Strategy C: In-memory 2-commit rebase via isolated worktree.OpenTreeSession.
	rebaseTipID, err := runRebaseSession(
		ctx, env.objs, env.sharedRefs, env.rebaseRef,
		env.mainTip.ID(), env.pr2Commit.ID(),
		env.forgeWebIdent, env.forgeSigner,
	)
	if err != nil {
		return fmt.Errorf("in-memory rebase: %w", err)
	}

	// Verify server-side SSH signatures on all three landed commits.
	if err := verifySignedTips(ctx, env.objs, env.forgeVerifier, map[string]object.ID{
		"merge":  mergeTipID,
		"squash": squashTipID,
		"rebase": rebaseTipID,
	}); err != nil {
		return err
	}

	fmt.Fprintf(out, "diffstat_files=%d insertions=%d deletions=%d rename_detected=%v\n",
		statSummary.FilesChanged, statSummary.Insertions, statSummary.Deletions, statSummary.Entries[0].IsRenamed)
	fmt.Fprintf(out, "ort_clean=%v conflict_preview_count=%d stale_cas_rejected=true\n",
		ortRes.Clean(), len(conflictCheck.Conflicts))
	fmt.Fprintf(out, "merge_tip=%s squash_tip=%s rebase_tip=%s all_sshsig_valid=true\n",
		mergeTipID, squashTipID, rebaseTipID)
	return nil
}
