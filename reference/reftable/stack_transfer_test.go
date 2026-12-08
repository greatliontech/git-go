package reftable

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"pgregory.net/rapid"
)

func TestStackStoreTransferSingleAndCrossStackWithRetargetAndSiblingPrefixCheck(t *testing.T) {
	ctx := context.Background()
	headName := reference.MustNewName("HEAD")

	// 1. Single-stack prefix-pair rename ("refs/heads/topic" -> "refs/heads/topic/sub") + HEAD retarget.
	singleHost := newMemStackHost("/mem/transfer-single")
	opts := DefaultStackOptions()
	opts.TrackedSymref = headName
	opts.RetargetSymref = headName
	store, err := OpenStackStore(ctx, singleHost, object.SHA1, opts)
	if err != nil {
		t.Fatalf("OpenStackStore: %v", err)
	}

	topicName := reference.MustNewName("refs/heads/topic")
	subName := reference.MustNewName("refs/heads/topic/sub")
	id1 := byteOID(object.SHA1, 0x11)
	ident := testIdent(1700000100, 0)
	if _, err := store.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: headName, NoDeref: true, New: reference.SetSymbolic(topicName)},
			{Name: topicName, New: reference.SetDirect(id1), Log: opt.Of(reflog.Input{Committer: ident, Message: "init"})},
		},
	}); err != nil {
		t.Fatalf("seed single-stack: %v", err)
	}

	res, err := store.TransferHistory(ctx, reflog.TransferRequest{
		Source:      topicName,
		Destination: subName,
		Committer:   ident,
		Message:     "Branch: renamed topic to topic/sub",
	})
	if err != nil {
		t.Fatalf("TransferHistory(topic -> topic/sub): %v", err)
	}
	if !res.HasDestRef || res.HasSourceRef || len(res.Rewritten) == 0 {
		t.Fatalf("unexpected TransferHistory result: %+v", res)
	}
	if _, err := store.Lookup(ctx, topicName); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("Lookup(topic after rename) = %v, want ErrNotExist", err)
	}
	if gotHead, err := store.Lookup(ctx, headName); err != nil || gotHead.Target() != subName {
		t.Fatalf("HEAD after rename = (%v, %v), want -> %s", gotHead, err, subName)
	}

	// 2. Cross-stack transfer with separate SymrefStore and OtherViewStore prefix check.
	privHost := newMemStackHost("/mem/transfer-priv")
	sharedHost := newMemStackHost("/mem/transfer-shared")
	privOpts := DefaultStackOptions()
	privOpts.RetargetSymref = headName
	privStore, err := OpenStackStore(ctx, privHost, object.SHA1, privOpts)
	if err != nil {
		t.Fatalf("OpenStackStore(priv): %v", err)
	}
	sharedStore, err := OpenStackStore(ctx, sharedHost, object.SHA1, DefaultStackOptions())
	if err != nil {
		t.Fatalf("OpenStackStore(shared): %v", err)
	}

	wtOld := reference.MustNewName("refs/worktree/old")
	wtNew := reference.MustNewName("refs/worktree/conflict/leaf")
	sharedConflict := reference.MustNewName("refs/worktree/conflict")
	if _, err := privStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: headName, NoDeref: true, New: reference.SetSymbolic(wtOld)},
			{Name: wtOld, New: reference.SetDirect(id1)},
		},
	}); err != nil {
		t.Fatalf("seed privStore: %v", err)
	}
	if _, err := sharedStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: sharedConflict, New: reference.SetDirect(id1)}},
	}); err != nil {
		t.Fatalf("seed sharedStore: %v", err)
	}

	// OtherViewStore catches prefix conflict in sibling stack!
	if _, err := privStore.Transfer(ctx, reflog.TransferRequest{
		Source:      wtOld,
		Destination: wtNew,
		Committer:   ident,
	}, StackTransferOptions{
		DestStore:      privStore,
		SymrefStore:    privStore,
		OtherViewStore: sharedStore,
	}); !errors.Is(err, reference.ErrNameConflict) {
		t.Fatalf("Transfer with sibling prefix conflict = %v, want ErrNameConflict", err)
	}

	// Cross-stack move from privStore -> sharedStore with HEAD retarget in privStore.
	sharedDest := reference.MustNewName("refs/heads/promoted")
	crossRes, err := privStore.Transfer(ctx, reflog.TransferRequest{
		Source:      wtOld,
		Destination: sharedDest,
		Committer:   ident,
		Message:     "promote worktree ref",
	}, StackTransferOptions{
		DestStore:   sharedStore,
		SymrefStore: privStore,
	})
	if err != nil {
		t.Fatalf("cross-stack Transfer: %v", err)
	}
	if !crossRes.HasDestRef || crossRes.HasSourceRef {
		t.Fatalf("unexpected cross-stack Transfer result: %+v", crossRes)
	}
	if gotPromoted, err := sharedStore.Lookup(ctx, sharedDest); err != nil || gotPromoted.TargetID() != id1 {
		t.Fatalf("sharedStore.Lookup(promoted) = (%v, %v), want %v", gotPromoted, err, id1)
	}
	if gotPrivHead, err := privStore.Lookup(ctx, headName); err != nil || gotPrivHead.Target() != sharedDest {
		t.Fatalf("privStore.Lookup(HEAD) = (%v, %v), want -> %s", gotPrivHead, err, sharedDest)
	}
}

func TestStackStoreTransferCopyVsRenameRapid(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		host := newMemStackHost("/mem/rapid-transfer")
		store, err := OpenStackStore(ctx, host, object.SHA1, DefaultStackOptions())
		if err != nil {
			rt.Fatalf("OpenStackStore: %v", err)
		}
		src := reference.MustNewName("refs/heads/src")
		dst := reference.MustNewName("refs/heads/dst")
		id1 := byteOID(object.SHA1, 0x11)
		ident := testIdent(1700000200, 0)

		if _, err := store.UpdateWithLog(ctx, reflog.Batch{
			Updates: []reflog.BatchUpdate{
				{Name: src, New: reference.SetDirect(id1), Log: opt.Of(reflog.Input{Committer: ident, Message: "seed"})},
			},
		}); err != nil {
			rt.Fatalf("seed src: %v", err)
		}

		isCopy := rapid.Bool().Draw(rt, "copy")
		if _, err := store.TransferHistory(ctx, reflog.TransferRequest{
			Source:      src,
			Destination: dst,
			Copy:        isCopy,
			Committer:   ident,
			Message:     "xfer",
		}); err != nil {
			rt.Fatalf("TransferHistory(copy=%v): %v", isCopy, err)
		}

		if gotDst, err := store.Lookup(ctx, dst); err != nil || gotDst.TargetID() != id1 {
			rt.Fatalf("dst = (%v, %v), want %v", gotDst, err, id1)
		}
		_, srcErr := store.Lookup(ctx, src)
		if isCopy && srcErr != nil {
			rt.Fatalf("copy unexpectedly deleted src: %v", srcErr)
		}
		if !isCopy && !errors.Is(srcErr, reference.ErrNotExist) {
			rt.Fatalf("rename left src alive: %v", srcErr)
		}
	})
}

type orderedMemStackHost struct {
	inner    *memStackHost
	orderKey string
}

var (
	_ StackHost       = (*orderedMemStackHost)(nil)
	_ StackOrderKeyer = (*orderedMemStackHost)(nil)
)

func (h *orderedMemStackHost) StackPath() string                { return h.inner.StackPath() }
func (h *orderedMemStackHost) StackOrderKey() string            { return h.orderKey }
func (h *orderedMemStackHost) TablesListPath() string           { return h.inner.TablesListPath() }
func (h *orderedMemStackHost) TablesListLockPath() string       { return h.inner.TablesListLockPath() }
func (h *orderedMemStackHost) TablePath(n string) string        { return h.inner.TablePath(n) }
func (h *orderedMemStackHost) StoreIdentity() reference.StoreID { return h.inner.StoreIdentity() }
func (h *orderedMemStackHost) ReadTablesList(ctx context.Context) ([]byte, bool, error) {
	return h.inner.ReadTablesList(ctx)
}
func (h *orderedMemStackHost) OpenTableFile(ctx context.Context, name string) (HostTable, error) {
	return h.inner.OpenTableFile(ctx, name)
}
func (h *orderedMemStackHost) ListEntries(ctx context.Context) ([]HostDirEntry, error) {
	return h.inner.ListEntries(ctx)
}
func (h *orderedMemStackHost) StatEntry(ctx context.Context, name string) (HostDirEntry, bool, error) {
	return h.inner.StatEntry(ctx, name)
}
func (h *orderedMemStackHost) HasTableLock(ctx context.Context, tableName string) (bool, error) {
	return h.inner.HasTableLock(ctx, tableName)
}
func (h *orderedMemStackHost) AcquireStackLock(ctx context.Context, waitBound time.Duration) (StackLock, error) {
	return h.inner.AcquireStackLock(ctx, waitBound)
}
func (h *orderedMemStackHost) AcquireTableLock(ctx context.Context, tableName string, waitBound time.Duration) (TableLock, error) {
	return h.inner.AcquireTableLock(ctx, tableName, waitBound)
}
func (h *orderedMemStackHost) StageTable(ctx context.Context, tableBytes []byte) (StagedTable, error) {
	return h.inner.StageTable(ctx, tableBytes)
}
func (h *orderedMemStackHost) UnlinkTable(name string) (bool, error) {
	return h.inner.UnlinkTable(name)
}
func (h *orderedMemStackHost) SyncStackDir() error { return h.inner.SyncStackDir() }

func TestAcquireOrderedStackWriteLocksTieBreakAndOrderKey(t *testing.T) {
	ctx := context.Background()

	// 1. Distinct StackStores with identical StackPath() use monotonic orderID as a total-order tie-breaker.
	var seq []string
	h1 := newMemStackHost("/mem/identical-path")
	h1.onAcquireLock = func() { seq = append(seq, "s1") }
	h2 := newMemStackHost("/mem/identical-path")
	h2.onAcquireLock = func() { seq = append(seq, "s2") }

	s1, err := OpenStackStore(ctx, h1, object.SHA1, DefaultStackOptions())
	if err != nil {
		t.Fatalf("OpenStackStore(s1): %v", err)
	}
	s2, err := OpenStackStore(ctx, h2, object.SHA1, DefaultStackOptions())
	if err != nil {
		t.Fatalf("OpenStackStore(s2): %v", err)
	}

	for _, stores := range [][]*StackStore{{s1, s2}, {s2, s1}} {
		seq = nil
		_, release, err := acquireOrderedStackWriteLocks(ctx, stores, opt.Val[time.Duration]{})
		if err != nil {
			t.Fatalf("acquireOrderedStackWriteLocks: %v", err)
		}
		release()
		if !slices.Equal(seq, []string{"s1", "s2"}) {
			t.Fatalf("identical StackPath lock order = %v, want [s1 s2]", seq)
		}
	}

	// 2. StackOrderKeyer overrides raw StackPath() lexicographic ordering.
	rawA := newMemStackHost("/links/a")
	rawA.onAcquireLock = func() { seq = append(seq, "linkA") }
	rawB := newMemStackHost("/links/b")
	rawB.onAcquireLock = func() { seq = append(seq, "linkB") }

	// linkA has StackPath "/links/a" < "/links/b", but canonical StackOrderKey "/real/stack2" > "/real/stack1".
	skA, err := OpenStackStore(ctx, &orderedMemStackHost{inner: rawA, orderKey: "/real/stack2"}, object.SHA1, DefaultStackOptions())
	if err != nil {
		t.Fatalf("OpenStackStore(skA): %v", err)
	}
	skB, err := OpenStackStore(ctx, &orderedMemStackHost{inner: rawB, orderKey: "/real/stack1"}, object.SHA1, DefaultStackOptions())
	if err != nil {
		t.Fatalf("OpenStackStore(skB): %v", err)
	}

	for _, stores := range [][]*StackStore{{skA, skB}, {skB, skA}} {
		seq = nil
		_, release, err := acquireOrderedStackWriteLocks(ctx, stores, opt.Val[time.Duration]{})
		if err != nil {
			t.Fatalf("acquireOrderedStackWriteLocks(StackOrderKeyer): %v", err)
		}
		release()
		if !slices.Equal(seq, []string{"linkB", "linkA"}) {
			t.Fatalf("StackOrderKeyer lock order = %v, want [linkB linkA]", seq)
		}
	}
}
