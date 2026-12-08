package reftable

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"pgregory.net/rapid"
)

func TestStackStoreUpdateDualLogRetentionAndHooks(t *testing.T) {
	ctx := context.Background()
	host := newMemStackHost("/mem/update")
	headName := reference.MustNewName("HEAD")
	mainName := reference.MustNewName("refs/heads/main")
	symOnlyName := reference.MustNewName("refs/heads/alias")

	owner := reference.NewStoreID()
	opts := DefaultStackOptions()
	opts.TrackedSymref = headName
	opts.CoordinationOwner = owner
	store, err := OpenStackStore(ctx, host, object.SHA1, opts)
	if err != nil {
		t.Fatalf("OpenStackStore: %v", err)
	}

	id1 := byteOID(object.SHA1, 0x11)
	id2 := byteOID(object.SHA1, 0x22)
	ident := testIdent(1700000000, 120)

	// Expired coordination hold fails with ErrLockHeld; wrong owner fails with ErrLockHeld.
	expiredHold := &testCoordHold{owner: owner}
	expiredCtx := reference.WithCoordinationHold(ctx, expiredHold)
	if _, err := store.Update(expiredCtx, reference.Batch{
		Updates: []reference.Update{{Name: mainName, New: reference.SetDirect(id1)}},
	}); !errors.Is(err, reference.ErrLockHeld) {
		t.Fatalf("Update under expired hold = %v, want ErrLockHeld", err)
	}

	activeHold := &testCoordHold{owner: owner}
	activeHold.active.Store(true)
	holdCtx := reference.WithCoordinationHold(ctx, activeHold)

	var phases []reference.TransactionPhase
	if _, err := store.UpdateWithLog(holdCtx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: headName, NoDeref: true, New: reference.SetSymbolic(mainName)},
			{Name: symOnlyName, NoDeref: true, New: reference.SetSymbolic(mainName), Log: opt.Of(reflog.Input{Committer: ident, Message: "alias init"})},
			{Name: mainName, New: reference.SetDirect(id1), Log: opt.Of(reflog.Input{Committer: ident, Message: "commit: initial"})},
		},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			phases = append(phases, ev.Phase)
			return nil
		}),
	}); err != nil {
		t.Fatalf("seed UpdateWithLog: %v", err)
	}
	if !slices.Equal(phases, []reference.TransactionPhase{reference.PhasePreparing, reference.PhasePrepared, reference.PhaseCommitted}) {
		t.Fatalf("phases = %v, want [Preparing Prepared Committed]", phases)
	}

	// Updating main while HEAD -> main dual-logs to both main and HEAD.
	if _, err := store.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{
				Name: mainName,
				Old:  reference.ExpectID(id1),
				New:  reference.SetDirect(id2),
				Log:  opt.Of(reflog.Input{Committer: ident, Message: "commit: second"}),
			},
		},
	}); err != nil {
		t.Fatalf("dual-log UpdateWithLog: %v", err)
	}
	headHist, err := store.History(ctx, headName)
	if err != nil || len(headHist) != 1 || headHist[0].OldID != id1 || headHist[0].NewID != id2 {
		t.Fatalf("HEAD history = (%v, %v), want 1 dual-logged entry %v -> %v", headHist, err, id1, id2)
	}

	// Deleting a symbolic ref (--no-deref) retains its history; deleting a direct ref purges its history.
	if _, err := store.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: symOnlyName, NoDeref: true, New: reference.Delete()},
			{Name: mainName, New: reference.Delete()},
		},
	}); err != nil {
		t.Fatalf("delete UpdateWithLog: %v", err)
	}
	if hasSymHist, err := store.HasHistory(ctx, symOnlyName); err != nil || !hasSymHist {
		t.Fatalf("HasHistory(symbolic delete) = (%v, %v), want (true, nil)", hasSymHist, err)
	}
	if hasMainHist, err := store.HasHistory(ctx, mainName); err != nil || hasMainHist {
		t.Fatalf("HasHistory(direct delete) = (%v, %v), want (false, nil)", hasMainHist, err)
	}
}

func TestStackStoreUpdateCASAndPartialRapid(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		host := newMemStackHost("/mem/rapid-update")
		store, err := OpenStackStore(ctx, host, object.SHA1, DefaultStackOptions())
		if err != nil {
			rt.Fatalf("OpenStackStore: %v", err)
		}
		aName := reference.MustNewName("refs/heads/a")
		bName := reference.MustNewName("refs/heads/b")
		id1 := byteOID(object.SHA1, 0x11)
		id2 := byteOID(object.SHA1, 0x22)

		if _, err := store.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: aName, New: reference.SetDirect(id1)}},
		}); err != nil {
			rt.Fatalf("seed a: %v", err)
		}

		partial := rapid.Bool().Draw(rt, "partial")
		res, err := store.Update(ctx, reference.Batch{
			Partial: partial,
			Updates: []reference.Update{
				{Name: aName, Old: reference.ExpectID(id2), New: reference.SetDirect(id2)},
				{Name: bName, New: reference.SetDirect(id2)},
			},
		})
		if !partial {
			if !errors.Is(err, reference.ErrWrongOldValue) {
				rt.Fatalf("atomic mismatch err = %v, want ErrWrongOldValue", err)
			}
			if _, lErr := store.Lookup(ctx, bName); !errors.Is(lErr, reference.ErrNotExist) {
				rt.Fatalf("atomic mismatch leaked b: %v", lErr)
			}
		} else {
			if err != nil {
				rt.Fatalf("partial mismatch err = %v, want nil", err)
			}
			if res.Outcomes[0].Applied || !errors.Is(res.Outcomes[0].Err, reference.ErrWrongOldValue) || !res.Outcomes[1].Applied {
				rt.Fatalf("unexpected partial outcomes: %+v", res.Outcomes)
			}
			if got, lErr := store.Lookup(ctx, bName); lErr != nil || got.TargetID() != id2 {
				rt.Fatalf("partial b = (%v, %v), want %v", got, lErr, id2)
			}
		}
	})
}

type readCountingHost struct {
	*memStackHost
	readAtCalls atomic.Int64
}

type readCountingTable struct {
	HostTable
	counter *atomic.Int64
}

func (t *readCountingTable) ReadAt(p []byte, off int64) (int, error) {
	t.counter.Add(1)
	return t.HostTable.ReadAt(p, off)
}

func (t *readCountingTable) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	t.counter.Add(1)
	if rc, ok := t.HostTable.(ReaderAtContext); ok {
		return rc.ReadAtContext(ctx, p, off)
	}
	return t.HostTable.ReadAt(p, off)
}

func (h *readCountingHost) OpenTableFile(ctx context.Context, name string) (HostTable, error) {
	ht, err := h.memStackHost.OpenTableFile(ctx, name)
	if err != nil {
		return nil, err
	}
	return &readCountingTable{HostTable: ht, counter: &h.readAtCalls}, nil
}

func TestStackStoreUpdateUsesPointLookupsAndHandlesSiblingDeleteConflicts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	host := &readCountingHost{memStackHost: newMemStackHost("/mem/point-update")}

	opts := DefaultStackOptions()
	opts.Writer.BlockSize = 512 // Small blocks so 400 refs span many blocks.
	opts.TrackedSymref = reference.MustNewName("HEAD")
	store, err := OpenStackStore(ctx, host, object.SHA1, opts)
	if err != nil {
		t.Fatalf("OpenStackStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	id1 := byteOID(object.SHA1, 0x11)
	id2 := byteOID(object.SHA1, 0x22)
	ident := testIdent(1700000100, 0)

	// Seed 1000 refs in one multi-block table plus sibling descendants under refs/heads/group/.
	const numRefs = 1000
	seedUpdates := make([]reference.Update, 0, numRefs+4)
	for i := range numRefs {
		seedUpdates = append(seedUpdates, reference.Update{
			Name: reference.MustNewName(fmt.Sprintf("refs/heads/b-%04d", i)),
			New:  reference.SetDirect(id1),
		})
	}
	seedUpdates = append(seedUpdates,
		reference.Update{Name: reference.MustNewName("refs/heads/group/b"), New: reference.SetDirect(id1)},
		reference.Update{Name: reference.MustNewName("refs/heads/group/c"), New: reference.SetDirect(id1)},
		reference.Update{Name: reference.MustNewName("refs/heads/sym2"), NoDeref: true, New: reference.SetSymbolic(reference.MustNewName("refs/heads/b-0200"))},
		reference.Update{Name: reference.MustNewName("HEAD"), NoDeref: true, New: reference.SetSymbolic(reference.MustNewName("refs/heads/sym2"))},
	)
	if _, err := store.Update(ctx, reference.Batch{Updates: seedUpdates}); err != nil {
		t.Fatalf("seed Update: %v", err)
	}
	// Measure a full-stack scan on the cached 1000-ref table as our O(N) baseline.
	if _, err := store.Lookup(ctx, reference.MustNewName("refs/heads/b-0200")); err != nil {
		t.Fatalf("prime Lookup: %v", err)
	}
	host.readAtCalls.Store(0)
	if err := store.Each(ctx, "", func(reference.Ref) error { return nil }); err != nil {
		t.Fatalf("baseline Each: %v", err)
	}
	readsForFullScan := host.readAtCalls.Load()

	// Single-ref update with no deletes must perform O(log N) B-tree lookups
	// rather than scanning all blocks of the 1000-ref table.
	host.readAtCalls.Store(0)
	if _, err := store.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: reference.MustNewName("refs/heads/b-0200"),
			Old:  reference.ExpectID(id1),
			New:  reference.SetDirect(id2),
			Log:  opt.Of(reflog.Input{Committer: ident, Message: "point update"}),
		}},
	}); err != nil {
		t.Fatalf("point UpdateWithLog: %v", err)
	}
	readsForUpdate := host.readAtCalls.Load()
	if readsForFullScan < 80 {
		t.Fatalf("expected multi-block full scan >= 80 ReadAt calls (1 per 512B block), got %d", readsForFullScan)
	}
	if readsForUpdate >= readsForFullScan/4 {
		t.Fatalf("point UpdateWithLog executed %d ReadAt calls vs %d for full scan (expected < %d)", readsForUpdate, readsForFullScan, readsForFullScan/4)
	}
	// Multi-hop TrackedSymref (HEAD -> sym2 -> b-0200) must have been dual-logged accurately.
	headHist, err := store.History(ctx, reference.MustNewName("HEAD"))
	if err != nil || len(headHist) != 1 || headHist[0].OldID != id1 || headHist[0].NewID != id2 {
		t.Fatalf("HEAD dual-log via multi-hop symref = (%+v, %v), want 1 entry %v -> %v", headHist, err, id1, id2)
	}

	// Sibling-delete + surviving-descendant prefix conflict: deleting group/b while
	// creating group MUST still detect surviving descendant group/c!
	groupName := reference.MustNewName("refs/heads/group")
	groupB := reference.MustNewName("refs/heads/group/b")
	groupC := reference.MustNewName("refs/heads/group/c")
	_, err = store.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: groupName, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
			{Name: groupB, Old: reference.ExpectID(id1), New: reference.Delete()},
		},
	})
	var nc *reference.NameConflictError
	if !errors.As(err, &nc) || nc.Conflicting != groupC {
		t.Fatalf("Update(create group + delete group/b) = %v (%+v), want NameConflictError conflicting with %s", err, nc, groupC)
	}

	// Partial batch where deleting group/b fails CAS (WrongOldValue) must report
	// the lexicographically smaller surviving descendant group/b (not group/c).
	partRes, err := store.Update(ctx, reference.Batch{
		Partial: true,
		Updates: []reference.Update{
			{Name: groupName, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
			{Name: groupB, Old: reference.ExpectID(id2), New: reference.Delete()},
		},
	})
	if err != nil {
		t.Fatalf("partial Update: %v", err)
	}
	var partNC *reference.NameConflictError
	if !partRes.Outcomes[0].Rejected || !errors.As(partRes.Outcomes[0].Err, &partNC) || partNC.Conflicting != groupB {
		t.Fatalf("partial conflict outcome = %+v, want NameConflictError conflicting with %s", partRes.Outcomes[0], groupB)
	}

	// Deleting BOTH group/b and group/c allows creating group cleanly.
	if _, err := store.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: groupName, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
			{Name: groupB, Old: reference.ExpectID(id1), New: reference.Delete()},
			{Name: groupC, Old: reference.ExpectID(id1), New: reference.Delete()},
		},
	}); err != nil {
		t.Fatalf("Update(create group + delete group/b & group/c): %v", err)
	}

	// Setting a new symbolic ref with a log must chase its target even when the
	// target is completely disjoint from TrackedSymref (HEAD -> sym2 -> b-0200).
	disjointSym := reference.MustNewName("refs/heads/disjoint-sym")
	if _, err := store.Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name:    disjointSym,
			NoDeref: true,
			New:     reference.SetSymbolic(reference.MustNewName("refs/heads/b-0300")),
		}},
	}); err != nil {
		t.Fatalf("seed disjointSym: %v", err)
	}
	newSym := reference.MustNewName("refs/heads/new-sym")
	if _, err := store.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name:    newSym,
			NoDeref: true,
			New:     reference.SetSymbolic(disjointSym),
			Log:     opt.Of(reflog.Input{Committer: ident, Message: "sym log"}),
		}},
	}); err != nil {
		t.Fatalf("newSym UpdateWithLog: %v", err)
	}
	symHist, err := store.History(ctx, newSym)
	if err != nil || len(symHist) != 1 || symHist[0].NewID != id1 {
		t.Fatalf("newSym history = (%+v, %v), want NewID=%v", symHist, err, id1)
	}

	// Closed StackStore fails Update before invoking TransactionHook.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	hookCalled := false
	_, closeErr := store.Update(ctx, reference.Batch{
		Callback: reference.TransactionHookFunc(func(context.Context, reference.TransactionEvent) error {
			hookCalled = true
			return nil
		}),
		Updates: []reference.Update{{Name: newSym, New: reference.SetDirect(id2)}},
	})
	if !errors.Is(closeErr, reference.ErrStorageFailure) {
		t.Fatalf("Update on closed StackStore = %v, want ErrStorageFailure", closeErr)
	}
	if hookCalled {
		t.Fatal("Update on closed StackStore invoked TransactionHook")
	}
}
