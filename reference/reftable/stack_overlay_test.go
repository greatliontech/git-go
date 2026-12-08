package reftable

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"pgregory.net/rapid"
)

func TestApplyOverlayBatchOrderingSwapRejectionAndTrailingLogs(t *testing.T) {
	ctx := context.Background()

	headName := reference.MustNewName("HEAD")
	privHost := newMemStackHost("/mem/overlay-priv")
	sharedHost := newMemStackHost("/mem/overlay-shared")
	privOpts := DefaultStackOptions()
	privOpts.TrackedSymref = headName
	privStore, err := OpenStackStore(ctx, privHost, object.SHA1, privOpts)
	if err != nil {
		t.Fatalf("OpenStackStore(priv): %v", err)
	}
	sharedStore, err := OpenStackStore(ctx, sharedHost, object.SHA1, DefaultStackOptions())
	if err != nil {
		t.Fatalf("OpenStackStore(shared): %v", err)
	}

	id1 := byteOID(object.SHA1, 0x11)
	id2 := byteOID(object.SHA1, 0x22)
	ident := testIdent(1700000300, 0)

	// 1. Delete in private + create child in shared selects private-first cleanly,
	// and dual-logs shared branch update onto private HEAD via trailing log step.
	wtParent := reference.MustNewName("refs/worktree/ns")
	sharedChild := reference.MustNewName("refs/worktree/ns/leaf")
	mainName := reference.MustNewName("refs/heads/main")
	if _, err := privStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: headName, NoDeref: true, New: reference.SetSymbolic(mainName)},
			{Name: wtParent, New: reference.SetDirect(id1)},
		},
	}); err != nil {
		t.Fatalf("seed privStore: %v", err)
	}

	routeFn := func(raw string) bool {
		return raw == "HEAD" || raw == wtParent.String()
	}
	if _, err := ApplyOverlayBatchWithLog(ctx, privStore, sharedStore, routeFn, nil, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: wtParent, New: reference.Delete()},
			{Name: sharedChild, New: reference.SetDirect(id1)},
			{Name: mainName, New: reference.SetDirect(id2), Log: opt.Of(reflog.Input{Committer: ident, Message: "commit on main"})},
		},
	}); err != nil {
		t.Fatalf("ApplyOverlayBatchWithLog(private-first + trailing HEAD log): %v", err)
	}
	if gotLeaf, err := sharedStore.Lookup(ctx, sharedChild); err != nil || gotLeaf.TargetID() != id1 {
		t.Fatalf("sharedStore.Lookup(leaf) = (%v, %v), want %v", gotLeaf, err, id1)
	}
	if headHist, err := privStore.History(ctx, headName); err != nil || len(headHist) != 1 || headHist[0].NewID != id2 {
		t.Fatalf("privStore.History(HEAD) = (%v, %v), want 1 dual-logged entry", headHist, err)
	}

	// 2. Bidirectional cross-stack swap where neither order avoids an intermediate
	// prefix conflict is rejected in both atomic and Partial modes.
	aParent := reference.MustNewName("refs/swap/a")
	aChild := reference.MustNewName("refs/swap/a/sub")
	bParent := reference.MustNewName("refs/swap/b")
	bChild := reference.MustNewName("refs/swap/b/sub")
	swapPrivRoute := func(raw string) bool {
		return raw == aParent.String() || raw == bChild.String()
	}
	if _, err := privStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: aParent, New: reference.SetDirect(id1)}},
	}); err != nil {
		t.Fatalf("seed aParent in priv: %v", err)
	}
	if _, err := sharedStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: bParent, New: reference.SetDirect(id1)}},
	}); err != nil {
		t.Fatalf("seed bParent in shared: %v", err)
	}

	swapUpdates := []reference.Update{
		{Name: aParent, New: reference.Delete()},
		{Name: aChild, New: reference.SetDirect(id2)},
		{Name: bParent, New: reference.Delete()},
		{Name: bChild, New: reference.SetDirect(id2)},
	}
	if _, err := ApplyOverlayBatch(ctx, privStore, sharedStore, swapPrivRoute, nil, reference.Batch{
		Updates: swapUpdates,
	}); !errors.Is(err, reference.ErrNameConflict) {
		t.Fatalf("atomic bidirectional cross-stack swap = %v, want ErrNameConflict", err)
	}

	partialRes, err := ApplyOverlayBatch(ctx, privStore, sharedStore, swapPrivRoute, nil, reference.Batch{
		Partial: true,
		Updates: swapUpdates,
	})
	if err != nil {
		t.Fatalf("Partial bidirectional cross-stack swap returned top-level err: %v", err)
	}
	rejected := 0
	for _, out := range partialRes.Outcomes {
		if !out.Applied && errors.Is(out.Err, reference.ErrNameConflict) {
			rejected++
		}
	}
	if rejected == 0 {
		t.Fatalf("expected at least one ErrNameConflict rejection in Partial swap: %+v", partialRes.Outcomes)
	}

	// 3. Same-stack priv and shared (both identical pointer and separate StackStore
	// over the same StackHost) are rejected upfront with ErrStorageFailure before
	// callback or lock acquisition, without leaving partial writes.
	dupShared, err := OpenStackStore(ctx, sharedHost, object.SHA1, DefaultStackOptions())
	if err != nil {
		t.Fatalf("OpenStackStore(dupShared): %v", err)
	}
	for _, samePriv := range []*StackStore{sharedStore, dupShared} {
		callbackCalled := false
		sameBatch := reference.Batch{
			Updates: []reference.Update{
				{Name: reference.MustNewName("refs/worktree/same"), New: reference.SetDirect(id1)},
				{Name: reference.MustNewName("refs/heads/same"), New: reference.SetDirect(id2)},
			},
			Callback: reference.TransactionHookFunc(func(context.Context, reference.TransactionEvent) error {
				callbackCalled = true
				return nil
			}),
		}
		if _, err := ApplyOverlayBatch(ctx, samePriv, sharedStore, func(raw string) bool {
			return strings.HasPrefix(raw, "refs/worktree/")
		}, nil, sameBatch); !errors.Is(err, reference.ErrStorageFailure) {
			t.Fatalf("ApplyOverlayBatch(same stack) = %v, want ErrStorageFailure", err)
		}
		if callbackCalled {
			t.Fatalf("expected same-stack guard to fail before transaction callback")
		}
		if _, err := sharedStore.Lookup(ctx, reference.MustNewName("refs/heads/same")); !errors.Is(err, reference.ErrNotExist) {
			t.Fatalf("same-stack ApplyOverlayBatch leaked write into sharedStore: %v", err)
		}
	}

	// Cross-stack isolation: main-worktree private refs in sharedStore must neither
	// leak into privStore expectations nor cause false D/F conflicts on shared refs,
	// and non-private refs in privStore must not shadow sharedStore.
	{
		privHost := newMemStackHost("/mem/ov-scope-priv")
		sharedHost := newMemStackHost("/mem/ov-scope-shared")
		privStore, err := OpenStackStore(ctx, privHost, object.SHA1, DefaultStackOptions())
		if err != nil {
			t.Fatal(err)
		}
		sharedStore, err := OpenStackStore(ctx, sharedHost, object.SHA1, DefaultStackOptions())
		if err != nil {
			t.Fatal(err)
		}
		idMain := byteOID(object.SHA1, 0xaa)
		idWT := byteOID(object.SHA1, 0xbb)
		idShared := byteOID(object.SHA1, 0xcc)
		bisectBad := reference.MustNewName("refs/bisect/bad")
		bisectRoot := reference.MustNewName("refs/bisect")
		sharedBr := reference.MustNewName("refs/heads/shared-br")

		// Seed main-worktree refs/bisect/bad directly in sharedStore and a stale
		// non-private record directly in privStore.
		if _, err := sharedStore.Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{Name: bisectBad, New: reference.SetDirect(idMain)},
				{Name: sharedBr, New: reference.SetDirect(idShared)},
			},
		}); err != nil {
			t.Fatalf("seed sharedStore: %v", err)
		}
		if _, err := privStore.Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{Name: sharedBr, New: reference.SetDirect(idWT)},
			},
		}); err != nil {
			t.Fatalf("seed privStore stale sharedBr: %v", err)
		}

		isPriv := func(raw string) bool {
			return strings.HasPrefix(raw, "refs/bisect/")
		}
		// 1) Creating refs/bisect/bad in privStore with ExpectNoRef succeeds despite
		//    main-worktree refs/bisect/bad in sharedStore, and sharedBr CAS checks
		//    sharedStore (idShared), not privStore (idWT).
		if _, err := ApplyOverlayBatch(ctx, privStore, sharedStore, isPriv, nil, reference.Batch{
			Updates: []reference.Update{
				{Name: bisectBad, Old: reference.ExpectNoRef(), New: reference.SetDirect(idWT)},
				{Name: sharedBr, Old: reference.ExpectID(idShared), New: reference.SetDirect(idMain)},
			},
		}); err != nil {
			t.Fatalf("ApplyOverlayBatch cross-stack scoping failed: %v", err)
		}

		// 2) Creating shared refs/bisect (isPriv("refs/bisect") == false) when
		//    privStore has no refs/bisect/* entries must not fail with a false D/F
		//    conflict from main-worktree refs/bisect/bad in sharedStore.
		privHost2 := newMemStackHost("/mem/ov-scope-priv-empty")
		privStore2, err := OpenStackStore(ctx, privHost2, object.SHA1, DefaultStackOptions())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ApplyOverlayBatch(ctx, privStore2, sharedStore, isPriv, nil, reference.Batch{
			Updates: []reference.Update{
				{Name: bisectRoot, Old: reference.ExpectNoRef(), New: reference.SetDirect(idShared)},
			},
		}); err != nil {
			t.Fatalf("ApplyOverlayBatch false D/F conflict from shared private ref: %v", err)
		}

		// 3) Closed privStore or sharedStore fails before firing TransactionHook.
		if err := privStore2.Close(); err != nil {
			t.Fatal(err)
		}
		hookCalled := false
		_, closeErr := ApplyOverlayBatch(ctx, privStore2, sharedStore, isPriv, nil, reference.Batch{
			Callback: reference.TransactionHookFunc(func(context.Context, reference.TransactionEvent) error {
				hookCalled = true
				return nil
			}),
			Updates: []reference.Update{
				{Name: sharedBr, New: reference.SetDirect(idWT)},
			},
		})
		if !errors.Is(closeErr, reference.ErrStorageFailure) {
			t.Fatalf("ApplyOverlayBatch(closed privStore) = %v, want ErrStorageFailure", closeErr)
		}
		if hookCalled {
			t.Fatal("closed ApplyOverlayBatch invoked TransactionHook")
		}
	}
}

func TestApplyOverlayBatchRapid(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		privHost := newMemStackHost("/mem/rapid-ov-priv")
		sharedHost := newMemStackHost("/mem/rapid-ov-shared")
		privStore, err := OpenStackStore(ctx, privHost, object.SHA1, DefaultStackOptions())
		if err != nil {
			rt.Fatalf("OpenStackStore(priv): %v", err)
		}
		sharedStore, err := OpenStackStore(ctx, sharedHost, object.SHA1, DefaultStackOptions())
		if err != nil {
			rt.Fatalf("OpenStackStore(shared): %v", err)
		}
		isPriv := func(raw string) bool {
			return strings.HasPrefix(raw, "refs/worktree/")
		}
		wtName := reference.MustNewName("refs/worktree/w1")
		brName := reference.MustNewName("refs/heads/b1")
		id1 := byteOID(object.SHA1, byte(rapid.IntRange(1, 5).Draw(rt, "id1")))
		id2 := byteOID(object.SHA1, byte(rapid.IntRange(6, 9).Draw(rt, "id2")))

		res, err := ApplyOverlayBatch(ctx, privStore, sharedStore, isPriv, nil, reference.Batch{
			Updates: []reference.Update{
				{Name: wtName, New: reference.SetDirect(id1)},
				{Name: brName, New: reference.SetDirect(id2)},
			},
		})
		if err != nil {
			rt.Fatalf("ApplyOverlayBatch: %v", err)
		}
		if len(res.Outcomes) != 2 || !res.Outcomes[0].Applied || !res.Outcomes[1].Applied {
			rt.Fatalf("unexpected outcomes: %+v", res.Outcomes)
		}
		if got, err := privStore.Lookup(ctx, wtName); err != nil || got.TargetID() != id1 {
			rt.Fatalf("priv Lookup = (%v, %v), want %v", got, err, id1)
		}
		if got, err := sharedStore.Lookup(ctx, brName); err != nil || got.TargetID() != id2 {
			rt.Fatalf("shared Lookup = (%v, %v), want %v", got, err, id2)
		}
	})
}
