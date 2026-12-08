package main

import (
	"bytes"
	"context"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/porcelain/maintenance"
)

func TestShowcase(t *testing.T) {
	ctx := context.Background()

	var runBuf bytes.Buffer
	if err := run(ctx, &runBuf); err != nil {
		t.Fatalf("run failed: %v", err)
	}
	if runBuf.Len() == 0 {
		t.Fatal("expected non-empty showcase output")
	}

	var detailBuf bytes.Buffer
	got, err := runOnDiskWorktreeShowcase(ctx, &detailBuf)
	if err != nil {
		t.Fatalf("runOnDiskWorktreeShowcase failed: %v", err)
	}
	if got.DiscoveredBackend != gitdir.RefBackendReftable {
		t.Fatalf("DiscoveredBackend = %s, want %s", got.DiscoveredBackend, gitdir.RefBackendReftable)
	}
	if !got.DuplicateCheckoutBlocked || !got.CheckedOutDeleteBlocked {
		t.Fatalf("expected ErrCheckedOutBranch on duplicate checkout (%v) and checked-out delete (%v)",
			got.DuplicateCheckoutBlocked, got.CheckedOutDeleteBlocked)
	}
	if !got.OrphanWasUnborn || got.OrphanCommitParents != 0 || !got.OrphanCommitID.IsSet() {
		t.Fatalf("orphan invariants failed: unborn=%v parents=%d id=%s",
			got.OrphanWasUnborn, got.OrphanCommitParents, got.OrphanCommitID)
	}
	if got.ActiveRegistrations != 2 || got.PostRemoveRegistrations != 1 {
		t.Fatalf("registrations = (during=%d, after=%d), want (2, 1)",
			got.ActiveRegistrations, got.PostRemoveRegistrations)
	}
	wantTasks := []maintenance.TaskName{
		maintenance.TaskRepack,
		maintenance.TaskMIDX,
		maintenance.TaskWriteBitmaps,
		maintenance.TaskCommitGraph,
		maintenance.TaskPackRefs,
	}
	if !slices.Equal(got.CompletedMaintTasks, wantTasks) {
		t.Fatalf("CompletedMaintTasks = %v, want %v", got.CompletedMaintTasks, wantTasks)
	}
}
