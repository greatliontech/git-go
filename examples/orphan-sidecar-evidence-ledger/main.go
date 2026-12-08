// Command orphan-sidecar-evidence-ledger demonstrates maintaining sharded
// verification evidence in headless orphan commits under refs/evidence/* via
// object.ModifyTree and object.CollectPersistBatch, reconciling concurrent
// shard writers lock-free via merge.Trees and reference.ExpectID CAS, and
// replicating evidence refs selectively via git.Copy.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

func main() {
	if err := run(context.Background(), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "orphan-sidecar-evidence-ledger: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, out io.Writer) error {
	const format = object.SHA256

	// 1. Seed a normal checked-out application branch on refs/heads/main.
	app, err := seedApplicationRepo(ctx, format)
	if err != nil {
		return err
	}

	// 2. Initialize a headless orphan root commit (Parents: nil) under
	// refs/evidence/ci-runs with three initial package shards.
	ledgerRef := reference.MustNewName("refs/evidence/ci-runs")
	botIdent := object.Identity{
		Name:  "Evidence Bot",
		Email: "evidence@example.com",
		When:  object.RecordedTime{Seconds: 1700000100},
	}
	orphanRoot, orphanTree, err := initOrphanLedger(ctx, app.objs, app.sharedRefs, ledgerRef, botIdent, []string{"auth", "billing", "storage"})
	if err != nil {
		return err
	}
	shardsBefore, err := readPackagesSubtreeEntries(ctx, app.objs, orphanTree)
	if err != nil {
		return err
	}

	// 3. Splice an updated "packages/auth" shard and inspect CollectPersistBatch
	// to prove untouched sibling subtrees deduplicate and prune bottom-up.
	singleUpdate, err := updateSingleShard(ctx, app.objs, app.sharedRefs, ledgerRef, orphanRoot, orphanTree, botIdent, packageEvidence{
		Package:    "auth",
		Passed:     48,
		DurationMs: 95,
		RunID:      "run-002",
	})
	if err != nil {
		return err
	}

	shardsAfterSingle, err := readPackagesSubtreeEntries(ctx, app.objs, singleUpdate.tree)
	if err != nil {
		return err
	}
	siblingsDeduplicated := shardsAfterSingle["billing"] == shardsBefore["billing"] &&
		shardsAfterSingle["storage"] == shardsBefore["storage"] &&
		shardsAfterSingle["auth"] != shardsBefore["auth"]
	if !siblingsDeduplicated {
		return errors.New("expected untouched billing/storage shard Tree IDs to remain identical")
	}

	// 4. Launch 12 concurrent shard writers that converge lock-free via
	// 3-way merge.Trees and compare-and-swap reference updates.
	casRetries, err := runConcurrentShardWriters(ctx, app.objs, app.sharedRefs, ledgerRef)
	if err != nil {
		return err
	}

	// 5. Walk the linear ledger history back to the orphan root and verify
	// zero pollution of HEAD, refs/heads/main, the index, or the workspace.
	finalCommit, finalTree, _, err := loadTipState(ctx, app.objs, app.sharedRefs, ledgerRef)
	if err != nil {
		return err
	}
	finalShards, err := readPackagesSubtreeEntries(ctx, app.objs, finalTree)
	if err != nil {
		return err
	}
	ledgerDepth, rootParentCount, err := countLinearLedgerDepth(ctx, app.objs, finalCommit)
	if err != nil {
		return err
	}
	zeroPollution, err := verifyZeroWorktreePollution(ctx, app)
	if err != nil {
		return err
	}
	if !zeroPollution {
		return errors.New("sidecar evidence writes polluted HEAD, index, or workspace")
	}

	// 6. Selectively replicate refs/evidence/*:refs/evidence/* to an audit
	// store via git.Copy and confirm application blobs are not transferred.
	replicatedRefs, hasAppBlobInAudit, err := replicateEvidenceOnly(ctx, app.objs, app.sharedRefs, app.appBlobID)
	if err != nil {
		return err
	}
	if !slices.Equal(replicatedRefs, []string{"refs/evidence/ci-runs"}) || hasAppBlobInAudit {
		return fmt.Errorf("unexpected audit replication state: refs=%v hasAppBlob=%v", replicatedRefs, hasAppBlobInAudit)
	}

	fmt.Fprintf(out, "orphan_root_parents=%d ledger_commits=%d total_shards=%d\n",
		rootParentCount, ledgerDepth, len(finalShards))
	fmt.Fprintf(out, "single_shard_batch_objects=%d pruned_held_links=%d siblings_deduplicated=%v\n",
		singleUpdate.batchObjects, singleUpdate.prunedHeldLinks, siblingsDeduplicated)
	fmt.Fprintf(out, "cas_retries=%d zero_worktree_pollution=%v audit_refs=%s app_blob_in_audit=%v\n",
		casRetries, zeroPollution, strings.Join(replicatedRefs, ","), hasAppBlobInAudit)
	return nil
}
