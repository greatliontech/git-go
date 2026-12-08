package reftable

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"pgregory.net/rapid"
)

func TestPhysicalStackSnapshotCloseAndInspect(t *testing.T) {
	ctx := context.Background()

	var nilSnap *PhysicalStackSnapshot
	if err := nilSnap.Close(); err != nil {
		t.Fatalf("nilSnap.Close() = %v, want nil", err)
	}
	zeroSnap := PhysicalStackSnapshot{}
	if err := zeroSnap.Close(); err != nil {
		t.Fatalf("zeroSnap.Close() = %v, want nil", err)
	}

	host := newMemStackHost("/mem/reftable")
	store, err := OpenStackStore(ctx, host, object.SHA1, DefaultStackOptions())
	if err != nil {
		t.Fatalf("OpenStackStore: %v", err)
	}

	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected nil context panic in OpenPhysicalStack")
		}
	}()
	_, _ = store.OpenPhysicalStack(nil) //nolint:staticcheck // intentional nil context test
}

func TestOpenPhysicalStackHealthyCorruptErrorAndUnlisted(t *testing.T) {
	ctx := context.Background()
	host := newMemStackHost("/mem/reftable")
	store, err := OpenStackStore(ctx, host, object.SHA1, DefaultStackOptions())
	if err != nil {
		t.Fatalf("OpenStackStore: %v", err)
	}

	emptySnap, err := store.OpenPhysicalStack(ctx)
	if err != nil {
		t.Fatalf("OpenPhysicalStack(empty): %v", err)
	}
	if len(emptySnap.Tables) != 0 || emptySnap.FailedCorruptTableName != "" || len(emptySnap.UnexaminedPaths) != 0 {
		t.Fatalf("unexpected empty snapshot: %+v", emptySnap)
	}
	if err := emptySnap.Close(); err != nil {
		t.Fatalf("emptySnap.Close: %v", err)
	}

	id1 := byteOID(object.SHA1, 0x11)
	id2 := byteOID(object.SHA1, 0x22)
	id3 := byteOID(object.SHA1, 0x33)
	for i, oid := range []object.ID{id1, id2, id3} {
		name := reference.MustNewName("refs/heads/b" + string(rune('0'+i)))
		if _, err := store.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: name, New: reference.SetDirect(oid)}},
		}); err != nil {
			t.Fatalf("Update %d: %v", i, err)
		}
	}

	host.putEntry("orphan.ref", HostEntryRegular, []byte("unlisted"))
	host.putEntry("dangling.lnk", HostEntrySymlink, []byte("target"))
	host.putEntry("fifo.pipe", HostEntryOther, nil)
	host.putEntry("subdir", HostEntryDir, nil)

	totalOpen := func() int {
		host.mu.Lock()
		defer host.mu.Unlock()
		sum := 0
		for _, n := range host.openCounts {
			sum += n
		}
		return sum
	}
	baseOpen := totalOpen()

	snap, err := store.OpenPhysicalStack(ctx)
	if err != nil {
		t.Fatalf("OpenPhysicalStack(healthy): %v", err)
	}
	if len(snap.Tables) != 3 {
		t.Fatalf("len(Tables) = %d, want 3", len(snap.Tables))
	}
	wantUnexamined := []string{"dangling.lnk", "fifo.pipe", "orphan.ref"}
	if !slices.Equal(snap.UnexaminedPaths, wantUnexamined) {
		t.Fatalf("UnexaminedPaths = %v, want %v", snap.UnexaminedPaths, wantUnexamined)
	}
	if got := totalOpen(); got != baseOpen+3 {
		t.Fatalf("open handle count before snap.Close = %d, want %d", got, baseOpen+3)
	}
	if err := snap.Close(); err != nil {
		t.Fatalf("snap.Close #1: %v", err)
	}
	if err := snap.Close(); err != nil {
		t.Fatalf("snap.Close #2 (idempotent): %v", err)
	}
	if got := totalOpen(); got != baseOpen {
		t.Fatalf("open handle count after snap.Close = %d, want %d", got, baseOpen)
	}

	t0 := snap.Tables[0].Name
	t1 := snap.Tables[1].Name
	t2 := snap.Tables[2].Name

	// Corrupt middle table: prefix [t0] stays open in Tables, FailedCorruptTableName == t1, RemainingNames == [t2].
	host.putEntry(t1, HostEntryRegular, []byte("not-a-valid-reftable"))
	corruptSnap, err := store.OpenPhysicalStack(ctx)
	if err != nil {
		t.Fatalf("OpenPhysicalStack(corrupt middle): %v", err)
	}
	if len(corruptSnap.Tables) != 1 || corruptSnap.Tables[0].Name != t0 {
		t.Fatalf("corruptSnap.Tables = %v, want [%s]", corruptSnap.Tables, t0)
	}
	if corruptSnap.FailedCorruptTableName != t1 || !errors.Is(corruptSnap.FailedCorruptErr, reference.ErrCorrupt) {
		t.Fatalf("FailedCorrupt = (%q, %v), want (%q, ErrCorrupt)", corruptSnap.FailedCorruptTableName, corruptSnap.FailedCorruptErr, t1)
	}
	if !slices.Equal(corruptSnap.RemainingNames, []string{t2}) {
		t.Fatalf("RemainingNames = %v, want [%s]", corruptSnap.RemainingNames, t2)
	}
	if err := corruptSnap.Close(); err != nil {
		t.Fatalf("corruptSnap.Close: %v", err)
	}

	// Storage I/O error on t1 closes already-opened t0 and returns the I/O error directly.
	ioBoom := &reference.StorageFailureError{Path: host.TablePath(t1), Op: "open", Err: errors.New("disk I/O error")}
	host.mu.Lock()
	host.openTableErr[t1] = ioBoom
	host.mu.Unlock()
	_, err = store.OpenPhysicalStack(ctx)
	if !errors.Is(err, ioBoom) {
		t.Fatalf("OpenPhysicalStack(I/O err) = %v, want %v", err, ioBoom)
	}
	if got := totalOpen(); got != baseOpen {
		t.Fatalf("leaked open handles on I/O error = %d, want %d", got, baseOpen)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}
	if got := totalOpen(); got != 0 {
		t.Fatalf("open handles after store.Close = %d, want 0", got)
	}
}

func TestOpenPhysicalStackRapid(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		host := newMemStackHost("/mem/reftable")
		store, err := OpenStackStore(ctx, host, object.SHA1, DefaultStackOptions())
		if err != nil {
			rt.Fatalf("OpenStackStore: %v", err)
		}
		nTables := rapid.IntRange(1, 5).Draw(rt, "nTables")
		for i := range nTables {
			name := reference.MustNewName("refs/heads/r" + string(rune('a'+i)))
			oid := byteOID(object.SHA1, byte(i+1))
			if _, err := store.Update(ctx, reference.Batch{
				Updates: []reference.Update{{Name: name, New: reference.SetDirect(oid)}},
			}); err != nil {
				rt.Fatalf("Update %d: %v", i, err)
			}
		}
		corruptIdx := rapid.IntRange(-1, nTables-1).Draw(rt, "corruptIdx")
		if corruptIdx >= 0 {
			listBytes, _, _ := host.ReadTablesList(ctx)
			names, _ := ParseTablesList(listBytes)
			host.putEntry(names[corruptIdx], HostEntryRegular, []byte("corrupt-bytes"))
		}
		snap, err := store.OpenPhysicalStack(ctx)
		if err != nil {
			rt.Fatalf("OpenPhysicalStack: %v", err)
		}
		defer func() { _ = snap.Close() }()

		if corruptIdx < 0 {
			if len(snap.Tables) != nTables || snap.FailedCorruptTableName != "" {
				rt.Fatalf("got %d tables (failed=%q), want %d healthy", len(snap.Tables), snap.FailedCorruptTableName, nTables)
			}
		} else {
			if len(snap.Tables) != corruptIdx || !errors.Is(snap.FailedCorruptErr, reference.ErrCorrupt) {
				rt.Fatalf("got %d prefix tables and err=%v, want %d and ErrCorrupt", len(snap.Tables), snap.FailedCorruptErr, corruptIdx)
			}
			if len(snap.RemainingNames) != nTables-corruptIdx-1 {
				rt.Fatalf("got %d remaining, want %d", len(snap.RemainingNames), nTables-corruptIdx-1)
			}
		}
	})
}
