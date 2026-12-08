package statefiles_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

func TestStateMutationPlannersAndNilUpdaterRefusal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id1 := testID(object.SHA1, 0x11)
	id2 := testID(object.SHA1, 0x22)

	plan, err := statefiles.PlanWriteMergeState(object.SHA1, statefiles.MergeState{
		Heads:      []object.ID{id1},
		AutoMerge:  id2,
		OrigHead:   id1,
		Message:    []byte("merge\n"),
		HasMessage: true,
	})
	if err != nil {
		t.Fatalf("PlanWriteMergeState: %v", err)
	}
	if !plan.HasFileEdits() || !plan.HasRefUpdates() || len(plan.FileEdits()) == 0 || len(plan.RefUpdates()) != 2 {
		t.Fatalf("unexpected plan projections: files=%d refs=%d", len(plan.FileEdits()), len(plan.RefUpdates()))
	}
	for _, fe := range plan.FileEdits() {
		if !fe.Kind.Valid() || fe.Kind.String() == "" {
			t.Fatalf("invalid StateEditKind on %+v", fe)
		}
	}

	// ApplyStateMutationPlan MUST refuse nil reference.Updater when reference updates are emitted,
	// without touching WritableStateTree or writing loose ref files into tree!
	tree := newMemStateTree()
	if err := statefiles.ApplyStateMutationPlan(ctx, tree, nil, plan, 0); !errors.Is(err, statefiles.ErrInvalidOptions) {
		t.Fatalf("ApplyStateMutationPlan(nil refs) = %v, want ErrInvalidOptions", err)
	}
	if len(tree.writeLog) != 0 {
		t.Fatalf("ApplyStateMutationPlan(nil refs) mutated tree: %v", tree.writeLog)
	}

	// WriteRebaseState with RebaseHead set and refs == nil MUST fail with ErrInvalidOptions
	// ahead of context cancellation and ahead of reading rebase-apply mail files!
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	rbApplyWithHead := statefiles.RebaseState{
		Backend:    statefiles.RebaseBackendApply,
		HeadName:   "refs/heads/main",
		Onto:       id1,
		OrigHead:   id2,
		RebaseHead: id1,
		AM: &statefiles.AMState{
			Next: 1,
			Last: 1,
		},
	}
	if err := statefiles.WriteRebaseState(canceledCtx, tree, nil, rbApplyWithHead, statefiles.WriteOptions{Format: object.SHA1}); !errors.Is(err, statefiles.ErrInvalidOptions) {
		t.Fatalf("WriteRebaseState(RebaseHead, nil refs) on canceledCtx = %v, want ErrInvalidOptions", err)
	}
	refs := newMemRefStore(object.SHA1)
	assertLockWaitBoundInvalid := func(name string, err error) {
		t.Helper()
		var ioe *statefiles.InvalidOptionsError
		if !errors.As(err, &ioe) || ioe.Field != "LockWaitBound" {
			t.Fatalf("%s = %v, want InvalidOptionsError{Field: \"LockWaitBound\"}", name, err)
		}
	}
	assertLockWaitBoundInvalid("ApplyStateMutationPlan", statefiles.ApplyStateMutationPlan(canceledCtx, tree, refs, statefiles.PlanClearSequencerState(), -1))
	assertLockWaitBoundInvalid("AdvanceRebaseTodoCursor", statefiles.AdvanceRebaseTodoCursor(canceledCtx, tree, []byte("pick a\n"), []byte("pick b\n"), 1, 2, -1))
	assertLockWaitBoundInvalid("AdvanceSequencerState", statefiles.AdvanceSequencerState(canceledCtx, tree, id1, statefiles.WriteOptions{Format: object.SHA1, LockWaitBound: -1}))
	assertLockWaitBoundInvalid("WriteAMState", statefiles.WriteAMState(canceledCtx, tree, refs, statefiles.AMState{Next: 1, Last: 1}, nil, statefiles.WriteOptions{Format: object.SHA1, LockWaitBound: -1}))
	if len(tree.writeLog) != 0 {
		t.Fatalf("negative waitBound mutated tree: %v", tree.writeLog)
	}

	// SetRootRef, SetSymbolicRootRef, and DeleteRootRef require non-nil reference.Updater!
	if err := statefiles.SetRootRef(ctx, nil, "AUTO_MERGE", id2, statefiles.WriteOptions{Format: object.SHA1}); !errors.Is(err, statefiles.ErrInvalidOptions) {
		t.Fatalf("SetRootRef(nil refs) = %v, want ErrInvalidOptions", err)
	}
	if err := statefiles.SetSymbolicRootRef(ctx, nil, "NOTES_MERGE_REF", reference.MustNewName("refs/notes/commits")); !errors.Is(err, statefiles.ErrInvalidOptions) {
		t.Fatalf("SetSymbolicRootRef(nil refs) = %v, want ErrInvalidOptions", err)
	}
	if err := statefiles.DeleteRootRef(ctx, nil, "AUTO_MERGE"); !errors.Is(err, statefiles.ErrInvalidOptions) {
		t.Fatalf("DeleteRootRef(nil refs) = %v, want ErrInvalidOptions", err)
	}

	// ApplyStateMutationPlan succeeds when both tree and refs are provided!
	if err := statefiles.ApplyStateMutationPlan(ctx, tree, refs, plan, 0); err != nil {
		t.Fatalf("ApplyStateMutationPlan(valid): %v", err)
	}
	if v, err := refs.Lookup(ctx, reference.RawName("AUTO_MERGE")); err != nil || v.TargetID() != id2 {
		t.Fatalf("AUTO_MERGE in refs = (%+v, %v), want %s", v, err, id2)
	}

	// PlanClearRebaseState and ClearRebaseState handle repeated label entries in
	// rebase-merge/refs-to-delete idempotently without ErrDuplicateUpdate!
	lblFoo := reference.MustNewName("refs/rewritten/foo")
	_, _ = refs.Update(ctx, reference.Batch{
		SkipObjectCheck: true,
		Updates: []reference.Update{
			{Name: lblFoo, Old: reference.ExpectAny(), New: reference.SetDirect(id1)},
			{Name: reference.RawName("REBASE_HEAD"), Old: reference.ExpectAny(), New: reference.SetDirect(id2), NoDeref: true},
		},
	})
	_ = tree.MkdirAll(ctx, "rebase-merge")
	_ = tree.WriteFileAtomic(ctx, "rebase-merge/refs-to-delete", []byte("refs/rewritten/foo\nrefs/rewritten/foo\n"))

	clearPlan := statefiles.PlanClearRebaseState([]reference.Name{lblFoo, lblFoo}, true)
	if len(clearPlan.RefUpdates()) != 3 { // refs/rewritten/foo, AUTO_MERGE, REBASE_HEAD
		t.Fatalf("PlanClearRebaseState deduplicated RefUpdates = %d, want 3", len(clearPlan.RefUpdates()))
	}
	if err := statefiles.ClearRebaseState(ctx, tree, refs, true); err != nil {
		t.Fatalf("ClearRebaseState with duplicate refs-to-delete lines: %v", err)
	}
	if _, err := refs.Lookup(ctx, lblFoo); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("refs/rewritten/foo after ClearRebaseState = %v, want ErrNotExist", err)
	}
}
