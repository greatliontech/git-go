package objpack_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/repack"
	"github.com/greatliontech/git-go/stores/object/pack"
)

func TestPackStoreRefDeltaExternalBaseReader(t *testing.T) {
	ctx := context.Background()
	baseStore, err := objpack.Open(context.Background(), t.TempDir(), object.SHA1, objpack.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = baseStore.Close() }()
	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(bytes.Repeat([]byte("external base line\n"), 32)))
	b2, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(append(bytes.Repeat([]byte("external base line\n"), 32), []byte("thin delta child\n")...)))
	if err := baseStore.Persist(ctx, b1, b2); err != nil {
		t.Fatal(err)
	}

	wOpts := pack.DefaultWriteOptions()
	wOpts.AllowThin = true
	wOpts.ReceiverHasIDs = []object.ID{b1.ID()}
	wr, err := pack.Write(ctx, baseStore, []object.ID{b2.ID()}, wOpts)
	if err != nil {
		t.Fatalf("Write thin pack: %v", err)
	}
	idxEntries := make([]pack.IndexEntry, len(wr.Entries))
	for i, e := range wr.Entries {
		idxEntries[i] = pack.IndexEntry{
			ID:       e.ID,
			Offset:   e.Offset,
			CRC32:    e.CRC32,
			HasCRC32: true,
		}
	}
	idxBytes, err := pack.EncodeIndexV2(object.SHA1, idxEntries, wr.PackChecksum)
	if err != nil {
		t.Fatal(err)
	}

	packDir := t.TempDir()
	packPath := filepath.Join(packDir, "pack-"+wr.PackChecksum.String()+".pack")
	idxPath := filepath.Join(packDir, "pack-"+wr.PackChecksum.String()+".idx")
	if err := os.WriteFile(packPath, wr.PackBytes, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(idxPath, idxBytes, 0o444); err != nil {
		t.Fatal(err)
	}

	pf1, err := objpack.OpenPackfile(context.Background(), packPath, idxPath, object.SHA1, objpack.DefaultPackfileOptions())
	if err != nil {
		t.Fatalf("OpenPackfile: %v", err)
	}
	defer func() { _ = pf1.Close() }()

	psNoBase, _ := objpack.NewEmpty(object.SHA1, objpack.Options{})
	_ = psNoBase.AddPackfile(pf1)
	if _, err := psNoBase.Object(ctx, b2.ID()); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt when external REF_DELTA base is missing, got %v", err)
	}

	pf2, err := objpack.OpenPackfile(context.Background(), packPath, idxPath, object.SHA1, objpack.DefaultPackfileOptions())
	if err != nil {
		t.Fatalf("OpenPackfile: %v", err)
	}
	defer func() { _ = pf2.Close() }()

	psWithBase, _ := objpack.NewEmpty(object.SHA1, objpack.Options{BaseReader: baseStore})
	_ = psWithBase.AddPackfile(pf2)
	got, err := psWithBase.Object(ctx, b2.ID())
	if err != nil {
		t.Fatalf("Object(b2) with BaseReader: %v", err)
	}
	gotBytes, err := object.ReadAll(ctx, got)
	if err != nil {
		t.Fatal(err)
	}
	wantBytes, _ := object.ReadAll(ctx, b2)
	if !bytes.Equal(gotBytes, wantBytes) {
		t.Fatalf("resolved thin REF_DELTA payload mismatch")
	}

	pfNoRev, err := objpack.OpenPackfile(context.Background(), packPath, idxPath, object.SHA1, objpack.PackfileOptions{
		ReadReverseIndex: false,
	})
	if err != nil {
		t.Fatalf("OpenPackfileWithOptions: %v", err)
	}
	defer func() { _ = pfNoRev.Close() }()
	if pfNoRev.ReverseIndexLoaded() {
		t.Fatalf("expected ReverseIndexLoaded() == false when ReadReverseIndex=false")
	}
}

func TestPackStoreEachInPackOrderAutoRescanPackLossAndV1StoredEntry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. EachInPackOrder visits entries in ascending pack byte-offset order and deduplicates across packs.
	packDir := t.TempDir()
	ps, err := objpack.Open(context.Background(), packDir, object.SHA1, objpack.Options{
		RequirePackForIdx: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ps.Close() }()

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected EachInPackOrder(nil) to panic")
			}
		}()
		_ = ps.EachInPackOrder(ctx, nil)
	}()

	var objs []object.Object
	for i := range 5 {
		b, bErr := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte{byte('A' + i), '\n'}))
		if bErr != nil {
			t.Fatal(bErr)
		}
		objs = append(objs, b)
	}
	// Construct a pack whose offset order intentionally differs from sorted OID order.
	sortedByID := slices.Clone(objs)
	slices.SortFunc(sortedByID, func(a, b object.Object) int { return object.CompareID(a.ID(), b.ID()) })
	reverseIDOrder := slices.Clone(sortedByID)
	slices.Reverse(reverseIDOrder)

	srcMem, err := objpack.Open(context.Background(), t.TempDir(), object.SHA1, objpack.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srcMem.Close() }()
	if err := srcMem.Persist(ctx, objs...); err != nil {
		t.Fatal(err)
	}
	noDelta := pack.DefaultWriteOptions()
	noDelta.Window = 0
	reverseIDs := make([]object.ID, len(reverseIDOrder))
	for i, o := range reverseIDOrder {
		reverseIDs[i] = o.ID()
	}
	wr1, err := pack.Write(ctx, srcMem, reverseIDs, noDelta)
	if err != nil {
		t.Fatal(err)
	}
	pf1, err := ps.PublishPackBytes(ctx, wr1.PackBytes, objpack.PackPublishOptions{})
	if err != nil {
		t.Fatal(err)
	}
	wantPackOrder := make([]object.ID, len(wr1.Entries))
	for i, e := range wr1.Entries {
		wantPackOrder[i] = e.ID
	}

	// Add a second pack sharing one duplicate object plus a new object.
	extraBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("extra-pack-order-blob\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := srcMem.Persist(ctx, extraBlob); err != nil {
		t.Fatal(err)
	}
	wr2, err := pack.Write(ctx, srcMem, []object.ID{reverseIDs[0], extraBlob.ID()}, noDelta)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ps.PublishPackBytes(ctx, wr2.PackBytes, objpack.PackPublishOptions{}); err != nil {
		t.Fatal(err)
	}

	var gotPackOrder []object.ID
	if err := ps.EachInPackOrder(ctx, func(id object.ID) error {
		gotPackOrder = append(gotPackOrder, id)
		return nil
	}); err != nil {
		t.Fatalf("EachInPackOrder: %v", err)
	}
	if len(gotPackOrder) != len(objs)+1 {
		t.Fatalf("EachInPackOrder count = %d, want %d", len(gotPackOrder), len(objs)+1)
	}
	// Verify within pf1 that entries came out in pf1's offset order rather than sorted OID order.
	singleDir := t.TempDir()
	psSingle, err := objpack.Open(context.Background(), singleDir, object.SHA1, objpack.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = psSingle.Close() }()
	if _, err := psSingle.PublishPackBytes(ctx, wr1.PackBytes, objpack.PackPublishOptions{}); err != nil {
		t.Fatal(err)
	}
	var gotSingleOrder []object.ID
	if err := psSingle.EachInPackOrder(ctx, func(id object.ID) error {
		gotSingleOrder = append(gotSingleOrder, id)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(gotSingleOrder, wantPackOrder) {
		t.Fatalf("EachInPackOrder single = %v, want %v", gotSingleOrder, wantPackOrder)
	}
	_ = pf1

	// 2. Automatic rescan on external pack written into packDir for Has, Object, and ReadStoredEntry.
	extDir := t.TempDir()
	reader1, err := objpack.Open(context.Background(), extDir, object.SHA1, objpack.Options{RequirePackForIdx: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader1.Close() }()
	reader2, err := objpack.Open(context.Background(), extDir, object.SHA1, objpack.Options{RequirePackForIdx: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader2.Close() }()
	reader3, err := objpack.Open(context.Background(), extDir, object.SHA1, objpack.Options{RequirePackForIdx: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader3.Close() }()

	writer, err := objpack.Open(context.Background(), extDir, object.SHA1, objpack.Options{RequirePackForIdx: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	extBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("external-pack-arrival\n"))
	if err := writer.Persist(ctx, extBlob); err != nil {
		t.Fatal(err)
	}

	if ok, err := reader1.Has(ctx, extBlob.ID()); err != nil || !ok {
		t.Fatalf("reader1.Has auto-rescan = (%v, %v), want (true, nil)", ok, err)
	}
	if gotObj, err := reader2.Object(ctx, extBlob.ID()); err != nil || gotObj.ID() != extBlob.ID() {
		t.Fatalf("reader2.Object auto-rescan = (%v, %v)", gotObj, err)
	}
	se, avail, err := reader3.ReadStoredEntry(ctx, extBlob.ID())
	if err != nil || !avail {
		t.Fatalf("reader3.ReadStoredEntry auto-rescan = (avail=%v, err=%v)", avail, err)
	}
	_ = se.Close()

	// 3. Pack loss (.pack deleted while .idx remains listed) reports ErrStorageFailure on fresh Open, Rescan, and subsequent ReadStoredEntry.
	wPf := writer.Packfiles()[0]
	_ = os.Chmod(wPf.PackPath(), 0o644)
	if err := os.Remove(wPf.PackPath()); err != nil {
		t.Fatal(err)
	}
	if _, err := objpack.Open(ctx, extDir, object.SHA1, objpack.Options{RequirePackForIdx: true}); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("Open after .pack loss with .idx listed = %v, want ErrStorageFailure", err)
	}
	if err := reader3.Rescan(ctx); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("Rescan after .pack loss with .idx listed = %v, want ErrStorageFailure", err)
	}
	if _, _, err := reader3.ReadStoredEntry(ctx, extBlob.ID()); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("ReadStoredEntry after .pack loss with .idx listed = %v, want ErrStorageFailure", err)
	}

	// 4. Version-1 index ReadStoredEntry validates entry header: answers (unavailable, nil) when intact, ErrCorrupt when damaged.
	v1Dir := t.TempDir()
	psV1, err := objpack.Open(context.Background(), v1Dir, object.SHA1, objpack.Options{
		IndexVersion: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = psV1.Close() }()
	v1Blob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("v1-index-stored-entry\n"))
	if err := psV1.Persist(ctx, v1Blob); err != nil {
		t.Fatal(err)
	}
	if _, avail, err := psV1.ReadStoredEntry(ctx, v1Blob.ID()); err != nil || avail {
		t.Fatalf("v1 ReadStoredEntry(intact) = (avail=%v, err=%v), want (false, nil)", avail, err)
	}
	v1Pf := psV1.Packfiles()[0]
	v1Entry, _, ok := v1Pf.Index().Lookup(v1Blob.ID())
	if !ok {
		t.Fatal("missing v1Blob in v1Pf index")
	}
	if _, avail, err := psV1.ReadStoredEntryFromPack(ctx, v1Pf, v1Entry); err != nil || avail {
		t.Fatalf("v1 ReadStoredEntryFromPack(intact) = (avail=%v, err=%v), want (false, nil)", avail, err)
	}

	// Corrupt the entry header byte at offset 12 in the v1 packfile (wire type 5 is invalid).
	packRaw, err := os.ReadFile(v1Pf.PackPath())
	if err != nil {
		t.Fatal(err)
	}
	packRaw[12] = 0x50 // invalid wire entry type 5
	_ = os.Chmod(v1Pf.PackPath(), 0o644)
	if err := os.WriteFile(v1Pf.PackPath(), packRaw, 0o444); err != nil {
		t.Fatal(err)
	}
	if _, avail, err := psV1.ReadStoredEntry(ctx, v1Blob.ID()); !errors.Is(err, object.ErrCorrupt) || avail {
		t.Fatalf("v1 ReadStoredEntry(corrupt header) = (avail=%v, err=%v), want ErrCorrupt", avail, err)
	}

	// 5. ReadStoredEntryFromPack returns (unavailable, nil) when the pack is marked deferred.
	defDir := t.TempDir()
	psDef, err := objpack.Open(context.Background(), defDir, object.SHA1, objpack.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = psDef.Close() }()
	defBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("deferred-stored-entry\n"))
	if err := psDef.Persist(ctx, defBlob); err != nil {
		t.Fatal(err)
	}
	defPf := psDef.Packfiles()[0]
	defEntry, _, ok := defPf.Index().Lookup(defBlob.ID())
	if !ok {
		t.Fatal("missing defBlob in defPf index")
	}
	if se, avail, err := psDef.ReadStoredEntryFromPack(ctx, defPf, defEntry); err != nil || !avail {
		t.Fatalf("ReadStoredEntryFromPack(non-deferred) = (avail=%v, err=%v), want (true, nil)", avail, err)
	} else {
		_ = se.Close()
	}
	psDef.Pins().MarkDeferred(defPf.Name())
	if _, avail, err := psDef.ReadStoredEntryFromPack(ctx, defPf, defEntry); err != nil || avail {
		t.Fatalf("ReadStoredEntryFromPack(deferred) = (avail=%v, err=%v), want (false, nil)", avail, err)
	}
}

func TestPackStoreStreamPinningDefersRetirementAndRescanOnMiss(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1a. Object().Open() acquires a pin in Store.Pins(), defers RetirePackfile
	// across Rescan (without resurrecting a ghost handle), and auto-releases its
	// pin & handle on terminal io.EOF before explicit Close().
	t.Run("RetirePackfile_EOFAndNoGhostRescan", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		ps, err := objpack.Open(ctx, dir, object.SHA1, objpack.DefaultOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ps.Close() }()

		wantPayload := bytes.Repeat([]byte("pinned-stream-body\n"), 256)
		blob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(wantPayload))
		if err != nil {
			t.Fatal(err)
		}
		if err := ps.Persist(ctx, blob); err != nil {
			t.Fatal(err)
		}
		pf := ps.Packfiles()[0]
		packPath, idxPath := pf.PackPath(), pf.IndexPath()

		obj, err := ps.Object(ctx, blob.ID())
		if err != nil {
			t.Fatal(err)
		}
		if ps.Pins().HasActivePins(pf.Name()) {
			t.Fatal("Object() without Open() must not hold an active pin")
		}
		rc, err := obj.Open(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !ps.Pins().HasActivePins(pf.Name()) {
			_ = rc.Close()
			t.Fatal("expected active pin while Object().Open() stream is open")
		}

		// Partial read keeps pin active.
		prefix := make([]byte, 32)
		if _, err := io.ReadFull(rc, prefix); err != nil {
			_ = rc.Close()
			t.Fatalf("partial ReadFull: %v", err)
		}
		if !ps.Pins().HasActivePins(pf.Name()) {
			_ = rc.Close()
			t.Fatal("pin released prematurely before io.EOF")
		}

		retiredNow, err := ps.RetirePackfile(pf.Name(), true)
		if err != nil || retiredNow {
			_ = rc.Close()
			t.Fatalf("RetirePackfile while pinned = (%v, %v), want (false, nil)", retiredNow, err)
		}
		// Rescan while deferred must NOT resurrect the retiring pack into Packfiles().
		if err := ps.Rescan(ctx); err != nil {
			_ = rc.Close()
			t.Fatalf("Rescan during deferred RetirePackfile: %v", err)
		}
		if len(ps.Packfiles()) != 0 {
			_ = rc.Close()
			t.Fatalf("Rescan resurrected retiring pack into Packfiles(): %v", ps.Packfiles())
		}
		if _, err := os.Stat(packPath); err != nil {
			_ = rc.Close()
			t.Fatalf("pack file unlinked while stream pin active: %v", err)
		}

		// Draining to io.EOF must release the pin and unlink the deferred pack BEFORE Close().
		rest, err := io.ReadAll(rc)
		if err != nil {
			_ = rc.Close()
			t.Fatalf("ReadAll remainder: %v", err)
		}
		if !bytes.Equal(append(prefix, rest...), wantPayload) {
			_ = rc.Close()
			t.Fatalf("payload mismatch")
		}
		if ps.Pins().HasActivePins(pf.Name()) {
			_ = rc.Close()
			t.Fatal("expected pin released automatically on terminal io.EOF before Close()")
		}
		if _, err := os.Stat(idxPath); !errors.Is(err, os.ErrNotExist) {
			_ = rc.Close()
			t.Fatalf("expected .idx unlinked upon io.EOF, stat err=%v", err)
		}
		if _, err := os.Stat(packPath); !errors.Is(err, os.ErrNotExist) {
			_ = rc.Close()
			t.Fatalf("expected .pack unlinked upon io.EOF, stat err=%v", err)
		}
		// Repeated Read after io.EOF returns (0, io.EOF), and Close() is idempotent.
		if n, rErr := rc.Read(make([]byte, 8)); n != 0 || rErr != io.EOF {
			t.Fatalf("Read after io.EOF = (%d, %v), want (0, io.EOF)", n, rErr)
		}
		if err := rc.Close(); err != nil {
			t.Fatalf("stream Close: %v", err)
		}
		if err := rc.Close(); err != nil {
			t.Fatalf("second stream Close: %v", err)
		}
		if len(ps.Packfiles()) != 0 {
			t.Fatalf("ghost pack remained in Packfiles(): %v", ps.Packfiles())
		}
		if has, err := ps.Has(ctx, blob.ID()); err != nil || has {
			t.Fatalf("Has after deferred retirement = (%v, %v), want (false, nil)", has, err)
		}
	})

	// 1b. Early Close() without draining releases pin and unlinks deferred pack.
	t.Run("RetirePackfile_EarlyClose", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		ps, err := objpack.Open(ctx, dir, object.SHA1, objpack.DefaultOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ps.Close() }()
		blob, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(bytes.Repeat([]byte("early-close\n"), 256)))
		if err := ps.Persist(ctx, blob); err != nil {
			t.Fatal(err)
		}
		pf := ps.Packfiles()[0]
		obj, err := ps.Object(ctx, blob.ID())
		if err != nil {
			t.Fatal(err)
		}
		rc, err := obj.Open(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if retiredNow, err := ps.RetirePackfile(pf.Name(), true); err != nil || retiredNow {
			_ = rc.Close()
			t.Fatalf("RetirePackfile = (%v, %v), want (false, nil)", retiredNow, err)
		}
		if err := rc.Close(); err != nil {
			t.Fatalf("early Close: %v", err)
		}
		if _, err := os.Stat(pf.PackPath()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected .pack unlinked after early Close, stat err=%v", err)
		}
	})

	// 1b2. Non-EOF read error (e.g. context cancellation) releases pin immediately
	// before Close() AND keeps returning the error (never io.EOF) on repeated Read().
	t.Run("ReadErrorReleasesPinAndPreservesErrorBeforeClose", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		ps, err := objpack.Open(ctx, dir, object.SHA1, objpack.DefaultOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ps.Close() }()
		blob, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(bytes.Repeat([]byte("cancel-stream\n"), 256)))
		if err := ps.Persist(ctx, blob); err != nil {
			t.Fatal(err)
		}
		pf := ps.Packfiles()[0]
		obj, err := ps.Object(ctx, blob.ID())
		if err != nil {
			t.Fatal(err)
		}
		streamCtx, cancelStream := context.WithCancel(ctx)
		rc, err := obj.Open(streamCtx)
		if err != nil {
			cancelStream()
			t.Fatal(err)
		}
		if !ps.Pins().HasActivePins(pf.Name()) {
			cancelStream()
			_ = rc.Close()
			t.Fatal("expected active pin on open stream")
		}
		buf := make([]byte, 16)
		if _, err := io.ReadFull(rc, buf); err != nil {
			cancelStream()
			_ = rc.Close()
			t.Fatalf("initial partial ReadFull: %v", err)
		}
		cancelStream()
		if _, err := rc.Read(buf); !errors.Is(err, context.Canceled) {
			_ = rc.Close()
			t.Fatalf("first Read after cancel = %v, want context.Canceled", err)
		}
		if ps.Pins().HasActivePins(pf.Name()) {
			_ = rc.Close()
			t.Fatal("expected pin released automatically on read error before Close()")
		}
		if n, err := rc.Read(buf); n != 0 || !errors.Is(err, context.Canceled) || err == io.EOF {
			_ = rc.Close()
			t.Fatalf("second Read after error before Close() = (%d, %v), want (0, context.Canceled)", n, err)
		}
		if err := rc.Close(); err != nil {
			t.Fatalf("Close after read error: %v", err)
		}
	})

	// 1c. RetirePack while pinned marks deferred, returns repack.ErrPackPinned,
	// schedules ZERO post-lock async unlink, and succeeds once the stream closes.
	t.Run("RetirePack_ReturnsErrPackPinnedWithoutAsyncUnlink", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		ps, err := objpack.Open(ctx, dir, object.SHA1, objpack.DefaultOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ps.Close() }()
		wantPayload := bytes.Repeat([]byte("sync-retire-pack\n"), 128)
		blob, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(wantPayload))
		if err := ps.Persist(ctx, blob); err != nil {
			t.Fatal(err)
		}
		pf := ps.Packfiles()[0]
		obj, err := ps.Object(ctx, blob.ID())
		if err != nil {
			t.Fatal(err)
		}
		rc, err := obj.Open(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ps.RetirePack(ctx, pf.Name()); !errors.Is(err, repack.ErrPackPinned) {
			_ = rc.Close()
			t.Fatalf("RetirePack while pinned = %v, want repack.ErrPackPinned", err)
		}
		if !ps.Pins().IsDeferred(pf.Name()) {
			_ = rc.Close()
			t.Fatal("expected pack marked deferred after pinned RetirePack")
		}
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || !bytes.Equal(got, wantPayload) {
			t.Fatalf("ReadAll = (%d bytes, %v)", len(got), err)
		}
		// Crucial: pack MUST STILL EXIST on disk after stream close (no post-lock async unlink!).
		if _, err := os.Stat(pf.PackPath()); err != nil {
			t.Fatalf("RetirePack asynchronously unlinked pack after pin release: %v", err)
		}
		if _, err := os.Stat(pf.IndexPath()); err != nil {
			t.Fatalf("RetirePack asynchronously unlinked index after pin release: %v", err)
		}
		// Now a subsequent RetirePack unlinks synchronously.
		if _, err := ps.RetirePack(ctx, pf.Name()); err != nil {
			t.Fatalf("RetirePack after pin release: %v", err)
		}
		if _, err := os.Stat(pf.PackPath()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected .pack unlinked after unpinned RetirePack, stat err=%v", err)
		}
	})

	// 2. midxPackHandle.OpenAtOffsetForID acquires a pin and defers retirement until EOF/Close.
	midxDir := t.TempDir()
	psMidx, err := objpack.Open(ctx, midxDir, object.SHA1, objpack.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = psMidx.Close() }()
	midxBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("midx-handle-stream-payload\n"))
	if err := psMidx.Persist(ctx, midxBlob); err != nil {
		t.Fatal(err)
	}
	mpf := psMidx.Packfiles()[0]
	_, mEntry, ok := mpf.Lookup(midxBlob.ID())
	if !ok {
		t.Fatal("missing midxBlob in pack index")
	}
	handle := psMidx.MIDXPacks()[0]
	_, _, mrc, err := handle.OpenAtOffsetForID(ctx, mEntry.Offset, midxBlob.ID())
	if err != nil {
		t.Fatal(err)
	}
	if !psMidx.Pins().HasActivePins(mpf.Name()) {
		_ = mrc.Close()
		t.Fatal("expected MIDX handle stream to hold an active pack pin")
	}
	if retiredNow, err := psMidx.RetirePackfile(mpf.Name(), true); err != nil || retiredNow {
		_ = mrc.Close()
		t.Fatalf("RetirePackfile during MIDX stream = (%v, %v), want (false, nil)", retiredNow, err)
	}
	mRaw, err := io.ReadAll(mrc)
	if err != nil || string(mRaw) != "midx-handle-stream-payload\n" {
		_ = mrc.Close()
		t.Fatalf("MIDX stream ReadAll = (%q, %v)", mRaw, err)
	}
	if err := mrc.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(mpf.PackPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected MIDX pack unlinked after stream EOF/Close, stat err=%v", err)
	}

	// 3. ResolvePrefix and Age observe externally published packs (opening both readers
	// BEFORE writer publishes) and newer ages across multiple packs.
	missDir := t.TempDir()
	reader, err := objpack.Open(ctx, missDir, object.SHA1, objpack.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	ageReader, err := objpack.Open(ctx, missDir, object.SHA1, objpack.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ageReader.Close() }()
	writer, err := objpack.Open(ctx, missDir, object.SHA1, objpack.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	cruftBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("late-arrival-cruft-blob\n"))
	memSrc, _ := objpack.Open(ctx, t.TempDir(), object.SHA1, objpack.DefaultOptions())
	defer func() { _ = memSrc.Close() }()
	if err := memSrc.Persist(ctx, cruftBlob); err != nil {
		t.Fatal(err)
	}
	wantEpoch := uint32(1700001234)
	if _, err := writer.WriteAndPublishPackWithOptions(ctx, memSrc, []object.ID{cruftBlob.ID()}, pack.DefaultWriteOptions(), objpack.PackPublishOptions{
		CruftMtimes: map[object.ID]uint32{cruftBlob.ID(): wantEpoch},
	}); err != nil {
		t.Fatal(err)
	}
	resolved, err := reader.ResolvePrefix(ctx, cruftBlob.ID().String()[:10])
	if err != nil || resolved != cruftBlob.ID() {
		t.Fatalf("ResolvePrefix after external publish = (%s, %v), want (%s, nil)", resolved, err, cruftBlob.ID())
	}
	if gotAge, err := ageReader.Age(ctx, cruftBlob.ID()); err != nil || !gotAge.Equal(time.Unix(int64(wantEpoch), 0).UTC()) {
		t.Fatalf("Age after external publish = (%v, %v), want %v", gotAge, err, time.Unix(int64(wantEpoch), 0).UTC())
	}
	// Publish a second pack containing cruftBlob + companion with a newer mtime; ageReader
	// already cached the older pack, and Age must still return the newer age.
	companionBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("newer-pack-companion\n"))
	if err := memSrc.Persist(ctx, companionBlob); err != nil {
		t.Fatal(err)
	}
	newerTime := time.Unix(1700009999, 0).UTC()
	if _, err := writer.WriteAndPublishPackWithOptions(ctx, memSrc, []object.ID{cruftBlob.ID(), companionBlob.ID()}, pack.DefaultWriteOptions(), objpack.PackPublishOptions{
		ModTime: newerTime,
	}); err != nil {
		t.Fatal(err)
	}
	if gotAge, err := ageReader.Age(ctx, cruftBlob.ID()); err != nil || !gotAge.Equal(newerTime) {
		t.Fatalf("Age after newer external pack = (%v, %v), want %v", gotAge, err, newerTime)
	}

	// 4. Concurrent streaming readers racing with RetirePackfile under -race never hit os.ErrClosed,
	// and post-retirement state is completely clean (empty Packfiles and unlinked files).
	raceDir := t.TempDir()
	psRace, err := objpack.Open(ctx, raceDir, object.SHA1, objpack.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = psRace.Close() }()
	raceBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(bytes.Repeat([]byte("concurrent-stream\n"), 128)))
	if err := psRace.Persist(ctx, raceBlob); err != nil {
		t.Fatal(err)
	}
	racePf := psRace.Packfiles()[0]
	raceStem := racePf.Name()
	racePackPath := racePf.PackPath()
	obj, err := psRace.Object(ctx, raceBlob.ID())
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 25 {
				rc, oErr := obj.Open(ctx)
				if oErr != nil {
					if errors.Is(oErr, object.ErrStale) || errors.Is(oErr, object.ErrNotFound) {
						return
					}
					errCh <- oErr
					return
				}
				raw, rErr := io.ReadAll(rc)
				cErr := rc.Close()
				if rErr != nil {
					errCh <- rErr
					return
				}
				if cErr != nil {
					errCh <- cErr
					return
				}
				if len(raw) != len("concurrent-stream\n")*128 {
					errCh <- errors.New("short read from concurrent pinned stream")
					return
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		if _, err := psRace.RetirePackfile(raceStem, true); err != nil {
			errCh <- err
		}
	}()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent stream/retire error: %v", err)
	}
	if len(psRace.Packfiles()) != 0 {
		t.Fatalf("expected 0 active packs post-retirement, got %d", len(psRace.Packfiles()))
	}
	if _, err := os.Stat(racePackPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected retired pack unlinked post-race, stat err=%v", err)
	}

	// 5. Cancellation precedence ahead of ErrStale on closed packfiles.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := psMidx.ResolveEntryInPack(canceledCtx, mpf, midxBlob.ID(), mEntry.Offset); !errors.Is(err, context.Canceled) {
		t.Fatalf("ResolveEntryInPack(canceled, closed) = %v, want context.Canceled", err)
	}
	if _, err := mpf.OpenPinnedStoredEntry(canceledCtx, 0, mEntry.Offset, midxBlob.ID(), nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenPinnedStoredEntry(canceled, closed) = %v, want context.Canceled", err)
	}
	if _, _, err := psMidx.ReadStoredEntryFromPack(canceledCtx, mpf, mEntry); !errors.Is(err, context.Canceled) {
		t.Fatalf("ReadStoredEntryFromPack(canceled, closed) = %v, want context.Canceled", err)
	}
	if _, _, err := handle.HeaderAtOffsetForID(canceledCtx, mEntry.Offset, midxBlob.ID()); !errors.Is(err, context.Canceled) {
		t.Fatalf("midxPackHandle.HeaderAtOffsetForID(canceled, closed) = %v, want context.Canceled", err)
	}
	if _, _, _, err := handle.OpenAtOffsetForID(canceledCtx, mEntry.Offset, midxBlob.ID()); !errors.Is(err, context.Canceled) {
		t.Fatalf("midxPackHandle.OpenAtOffsetForID(canceled, closed) = %v, want context.Canceled", err)
	}

	// 6. Closed/retired packfile in ReadStoredEntryFromPack / midxPackHandle.ReadStoredEntryAtOffset
	// returns ErrStale rather than masking as (StoredEntry{}, false, nil).
	if _, avail, err := psMidx.ReadStoredEntryFromPack(ctx, mpf, mEntry); !errors.Is(err, object.ErrStale) || avail {
		t.Fatalf("ReadStoredEntryFromPack(closed) = (avail=%v, err=%v), want (false, ErrStale)", avail, err)
	}

	// 7. Streams opened on a deferred pack (both via Object.Open fallback and via
	// midxPackHandle.OpenAtOffsetForID) hold active pins in PackPinRegistry so
	// RetirePack refuses to unlink the pack mid-stream.
	defDir := t.TempDir()
	psDef, err := objpack.Open(ctx, defDir, object.SHA1, objpack.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = psDef.Close() }()
	defBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(bytes.Repeat([]byte("deferred-pinned-stream\n"), 64)))
	if err := psDef.Persist(ctx, defBlob); err != nil {
		t.Fatal(err)
	}
	defPF := psDef.Packfiles()[0]
	defStem := defPF.Name()
	defHandle := psDef.MIDXPacks()[0]
	_, defEntry, ok := defPF.Lookup(defBlob.ID())
	if !ok {
		t.Fatal("expected defBlob in defPF")
	}

	psDef.DeferPack(defStem)
	defObj, err := psDef.Object(ctx, defBlob.ID())
	if err != nil {
		t.Fatalf("Object on deferred pack: %v", err)
	}
	rcFallback, err := defObj.Open(ctx)
	if err != nil {
		t.Fatalf("Open on sole deferred pack: %v", err)
	}
	if !psDef.HasActivePins(defStem) || !slices.Equal(psDef.Pins().PinnedObjects(defStem), []object.ID{defBlob.ID()}) {
		_ = rcFallback.Close()
		t.Fatalf("expected active fallback pin on %s for %s", defStem, defBlob.ID())
	}
	if _, err := psDef.RetirePack(ctx, defStem); !errors.Is(err, repack.ErrPackPinned) {
		_ = rcFallback.Close()
		t.Fatalf("RetirePack during active deferred fallback stream = %v, want ErrPackPinned", err)
	}
	if err := rcFallback.Close(); err != nil {
		t.Fatal(err)
	}
	if psDef.HasActivePins(defStem) {
		t.Fatal("expected fallback pin to release on stream Close")
	}

	// Same guarantee for midxPackHandle.OpenAtOffsetForID on a deferred pack.
	_, _, rcMIDX, err := defHandle.OpenAtOffsetForID(ctx, defEntry.Offset, defBlob.ID())
	if err != nil {
		t.Fatalf("midxPackHandle.OpenAtOffsetForID on deferred pack: %v", err)
	}
	if !psDef.HasActivePins(defStem) {
		_ = rcMIDX.Close()
		t.Fatal("expected midxPackHandle stream on deferred pack to hold an active pin")
	}
	if _, err := psDef.RetirePack(ctx, defStem); !errors.Is(err, repack.ErrPackPinned) {
		_ = rcMIDX.Close()
		t.Fatalf("RetirePack during active MIDX deferred stream = %v, want ErrPackPinned", err)
	}
	_ = rcMIDX.Close()
	if _, err := psDef.RetirePack(ctx, defStem); err != nil {
		t.Fatalf("RetirePack after MIDX deferred stream closed: %v", err)
	}

	// 8. When both a new valid pack and an unrelated corrupt sibling .idx appear
	// after Open, point reads (Has, Object, ReadStoredEntry) succeed for objects
	// present in the valid pack and report ErrCorrupt only when id is absent from
	// all valid packs (REQ-object-directory-index-damage).
	sibDir := t.TempDir()
	psReader, err := objpack.Open(ctx, sibDir, object.SHA1, objpack.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = psReader.Close() }()
	psWriter, err := objpack.Open(ctx, sibDir, object.SHA1, objpack.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = psWriter.Close() }()
	goodBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("good-pack-with-corrupt-sibling\n"))
	absentBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("absent-from-good-pack\n"))
	if err := psWriter.Persist(ctx, goodBlob); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sibDir, "pack-1111111111111111111111111111111111111111.pack"), []byte("corrupt-pack-placeholder-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sibDir, "pack-1111111111111111111111111111111111111111.idx"), []byte("corrupt-idx"), 0o644); err != nil {
		t.Fatal(err)
	}
	if ok, err := psReader.Has(ctx, goodBlob.ID()); err != nil || !ok {
		t.Fatalf("Has(goodBlob) with corrupt sibling .idx = (%v, %v), want (true, nil)", ok, err)
	}
	sibDir2 := t.TempDir()
	psStoredReader, err := objpack.Open(ctx, sibDir2, object.SHA1, objpack.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = psStoredReader.Close() }()
	psStoredWriter, err := objpack.Open(ctx, sibDir2, object.SHA1, objpack.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = psStoredWriter.Close() }()
	if err := psStoredWriter.Persist(ctx, goodBlob); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sibDir2, "pack-1111111111111111111111111111111111111111.pack"), []byte("corrupt-pack-placeholder-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sibDir2, "pack-1111111111111111111111111111111111111111.idx"), []byte("corrupt-idx"), 0o644); err != nil {
		t.Fatal(err)
	}
	se, avail, err := psStoredReader.ReadStoredEntry(ctx, goodBlob.ID())
	if err != nil || !avail {
		t.Fatalf("ReadStoredEntry(goodBlob) with corrupt sibling .idx = (avail=%v, err=%v), want (true, nil)", avail, err)
	}
	_ = se.Close()
	if _, err := psReader.Has(ctx, absentBlob.ID()); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("Has(absentBlob) with corrupt sibling .idx = %v, want ErrCorrupt", err)
	}
	if _, _, err := psStoredReader.ReadStoredEntry(ctx, absentBlob.ID()); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("ReadStoredEntry(absentBlob) with corrupt sibling .idx = %v, want ErrCorrupt", err)
	}
}

func TestStorePlanPackChunksAndOpenPackChunkPinDeferral(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	ps, err := objpack.Open(ctx, dir, object.SHA1, objpack.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ps.Close() }()

	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(bytes.Repeat([]byte("chunk-pin-1\n"), 64)))
	b2, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(bytes.Repeat([]byte("chunk-pin-2\n"), 64)))
	if err := ps.Persist(ctx, b1, b2); err != nil {
		t.Fatal(err)
	}
	pf := ps.Packfiles()[0]

	spans, rem, err := ps.PlanPackChunks(ctx, []object.ID{b1.ID(), b2.ID()}, pack.DefaultChunkOptions())
	if err != nil || len(rem) != 0 || len(spans) != 1 || spans[0].PackID != pf.Name() {
		t.Fatalf("PlanPackChunks = (spans=%+v, rem=%v, err=%v)", spans, rem, err)
	}
	ch, err := ps.OpenPackChunk(ctx, spans[0])
	if err != nil {
		t.Fatalf("OpenPackChunk: %v", err)
	}
	if !ps.Pins().HasActivePins(pf.Name()) {
		_ = ch.Close()
		t.Fatal("expected active pin while chunk stream is open")
	}
	if retiredNow, err := ps.RetirePackfile(pf.Name(), true); err != nil || retiredNow {
		_ = ch.Close()
		t.Fatalf("RetirePackfile while chunk open = (%v, %v), want (false, nil)", retiredNow, err)
	}
	raw, err := io.ReadAll(ch.Stream)
	if err != nil || uint64(len(raw)) != spans[0].ByteLen() {
		_ = ch.Close()
		t.Fatalf("ReadAll(ch.Stream) len=%d want=%d err=%v", len(raw), spans[0].ByteLen(), err)
	}
	if err := ch.Close(); err != nil {
		t.Fatalf("ch.Close: %v", err)
	}
	if _, err := os.Stat(pf.PackPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected deferred pack unlinked once chunk pin released, stat err=%v", err)
	}
}

func TestPackStoreReadHeaderAndOpenObjectSizedRescanPinAndClose(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()

	readerStore, err := objpack.Open(ctx, dir, object.SHA1, objpack.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	writerStore, err := objpack.Open(ctx, dir, object.SHA1, objpack.DefaultOptions())
	if err != nil {
		_ = readerStore.Close()
		t.Fatal(err)
	}
	defer func() { _ = writerStore.Close() }()

	payload := bytes.Repeat([]byte("pack-open-object-sized-pin\n"), 32)
	b1, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(payload))
	if err != nil {
		_ = readerStore.Close()
		t.Fatal(err)
	}
	missing, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("pack-missing\n"))
	wrongFmt, _ := object.NewBlob(ctx, object.SHA256, object.NewStringContent("pack-sha256\n"))

	// Persist via writerStore so readerStore exercises automatic rescan-on-miss on ReadHeader.
	if err := writerStore.Persist(ctx, b1); err != nil {
		_ = readerStore.Close()
		t.Fatal(err)
	}
	kind, sz, err := readerStore.ReadHeader(ctx, b1.ID())
	if err != nil || kind != object.KindBlob || sz != uint64(len(payload)) {
		_ = readerStore.Close()
		t.Fatalf("ReadHeader(rescan-on-miss) = (%v, %d, %v)", kind, sz, err)
	}

	pf := readerStore.Packfiles()[0]
	oKind, oSz, rc, err := readerStore.OpenObjectSized(ctx, b1.ID())
	if err != nil || oKind != object.KindBlob || oSz != uint64(len(payload)) {
		_ = readerStore.Close()
		t.Fatalf("OpenObjectSized = (%v, %d, %v)", oKind, oSz, err)
	}
	if !readerStore.Pins().HasActivePins(pf.Name()) {
		_ = rc.Close()
		_ = readerStore.Close()
		t.Fatal("expected active pack pin while OpenObjectSized stream is open")
	}
	if retiredNow, rErr := readerStore.RetirePackfile(pf.Name(), true); rErr != nil || retiredNow {
		_ = rc.Close()
		_ = readerStore.Close()
		t.Fatalf("RetirePackfile while OpenObjectSized stream open = (%v, %v), want (false, nil)", retiredNow, rErr)
	}
	got, err := io.ReadAll(rc)
	if err != nil || !bytes.Equal(got, payload) {
		_ = rc.Close()
		_ = readerStore.Close()
		t.Fatalf("OpenObjectSized ReadAll len=%d err=%v", len(got), err)
	}
	if err := rc.Close(); err != nil {
		_ = readerStore.Close()
		t.Fatalf("rc.Close: %v", err)
	}
	if _, stErr := os.Stat(pf.PackPath()); !errors.Is(stErr, os.ErrNotExist) {
		_ = readerStore.Close()
		t.Fatalf("expected retired pack unlinked once OpenObjectSized stream closed, stat=%v", stErr)
	}

	if _, _, err := readerStore.ReadHeader(ctx, missing.ID()); !errors.Is(err, object.ErrNotFound) {
		_ = readerStore.Close()
		t.Fatalf("ReadHeader(missing) = %v, want ErrNotFound", err)
	}
	if _, _, _, err := readerStore.OpenObjectSized(ctx, wrongFmt.ID()); !errors.Is(err, object.ErrFormatMismatch) {
		_ = readerStore.Close()
		t.Fatalf("OpenObjectSized(wrongFmt) = %v, want ErrFormatMismatch", err)
	}
	if err := readerStore.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := readerStore.OpenObjectSized(ctx, b1.ID()); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("OpenObjectSized(after Close) = %v, want ErrStorageFailure", err)
	}
}
