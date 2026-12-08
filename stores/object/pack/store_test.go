package objpack_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/repack"
	"github.com/greatliontech/git-go/stores/object/pack"
)

func TestPackStoreLifecycleStoredEntryAndPinDeferral(t *testing.T) {
	ctx := context.Background()

	b1, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(bytes.Repeat([]byte("pack store base content\n"), 40)))
	if err != nil {
		t.Fatal(err)
	}
	b2, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(append(bytes.Repeat([]byte("pack store base content\n"), 40), []byte("delta tail\n")...)))
	if err != nil {
		t.Fatal(err)
	}
	e1, err := object.NewEntry("a.txt", object.ModeRegular, b1)
	if err != nil {
		t.Fatal(err)
	}
	e2, err := object.NewEntry("b.txt", object.ModeRegular, b2)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := object.NewTree(ctx, object.SHA1, []object.Entry{e1, e2})
	if err != nil {
		t.Fatal(err)
	}

	packDir := t.TempDir()
	opts := objpack.DefaultOptions()
	opts.WriteReverseIndex = true
	ps, err := objpack.Open(context.Background(), packDir, object.SHA1, opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = ps.Close() }()

	if err := ps.Persist(ctx, tree); err != nil {
		t.Fatalf("Persist: %v", err)
	}

	packs := ps.Packfiles()
	if len(packs) != 1 {
		t.Fatalf("Packfiles len = %d, want 1", len(packs))
	}
	pf := packs[0]
	if !pf.ReverseIndexLoaded() {
		t.Fatalf("expected .rev to be written and loaded")
	}
	if pf.PackSize() == 0 {
		t.Fatalf("expected non-zero PackSize()")
	}

	for _, want := range []object.Object{b1, b2, tree} {
		ok, err := ps.Has(ctx, want.ID())
		if err != nil || !ok {
			t.Fatalf("Has(%s) = (%v, %v), want (true, nil)", want.ID(), ok, err)
		}
		got, err := ps.Object(ctx, want.ID())
		if err != nil {
			t.Fatalf("Object(%s): %v", want.ID(), err)
		}
		gotData, err := object.ReadAll(ctx, got)
		if err != nil {
			t.Fatal(err)
		}
		wantData, err := object.ReadAll(ctx, want)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gotData, wantData) {
			t.Fatalf("Object(%s) payload mismatch", want.ID())
		}
	}

	// Case-insensitive ResolvePrefix (both lowercase and uppercase hex prefixes).
	for _, prefix := range []string{b1.ID().String()[:6], strings.ToUpper(b1.ID().String()[:6])} {
		resolved, err := ps.ResolvePrefix(ctx, prefix)
		if err != nil || resolved != b1.ID() {
			t.Fatalf("ResolvePrefix(%q) = (%s, %v), want %s", prefix, resolved, err, b1.ID())
		}
	}

	var listed []object.ID
	if err := ps.Each(ctx, func(id object.ID) error {
		listed = append(listed, id)
		return nil
	}); err != nil || len(listed) != 3 {
		t.Fatalf("Each: len=%d, err=%v", len(listed), err)
	}

	// VerifyPhysical on the pack store.
	rep, err := ps.VerifyPhysical(ctx)
	if err != nil || len(rep.Findings) != 0 || len(rep.CheckedPacks) != 1 {
		t.Fatalf("VerifyPhysical: findings=%+v, checkedPacks=%v, err=%v", rep.Findings, rep.CheckedPacks, err)
	}

	// Acquire a StoredEntry (which holds a pin on pf), then retire pf with deleteFiles=true.
	se, ok, err := ps.ReadStoredEntry(ctx, b2.ID())
	if err != nil || !ok {
		t.Fatalf("ReadStoredEntry: ok=%v, err=%v", ok, err)
	}
	if se.SourcePackID != pf.Name() {
		t.Fatalf("se.SourcePackID = %q, want %q", se.SourcePackID, pf.Name())
	}
	retiredImmediate, err := ps.RetirePackfile(pf.Name(), true)
	if err != nil {
		t.Fatalf("RetirePackfile: %v", err)
	}
	if retiredImmediate {
		t.Fatalf("expected RetirePackfile to defer removal while pin is active")
	}
	if _, err := os.Stat(pf.PackPath()); err != nil {
		t.Fatalf("expected .pack to remain on disk while pinned: %v", err)
	}

	entryData, err := io.ReadAll(se.Stream)
	if err != nil || uint64(len(entryData)) != se.CompressedSize {
		t.Fatalf("ReadAll(se.Stream): len=%d (want %d), err=%v", len(entryData), se.CompressedSize, err)
	}
	if err := se.Close(); err != nil {
		t.Fatalf("se.Close(): %v", err)
	}

	if _, err := os.Stat(pf.PackPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected .pack to be unlinked after last pin released, got %v", err)
	}
}

func FuzzPackStoreOperations(f *testing.F) {
	f.Add([]byte("alpha base payload\n"), []byte("alpha base payload\nchild\n"))
	f.Add([]byte{}, []byte("non-empty"))

	f.Fuzz(func(t *testing.T, p1, p2 []byte) {
		ctx := context.Background()
		ps, err := objpack.Open(context.Background(), t.TempDir(), object.SHA1, objpack.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ps.Close() }()

		b1, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(p1))
		if err != nil {
			t.Fatal(err)
		}
		b2, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(p2))
		if err != nil {
			t.Fatal(err)
		}
		if err := ps.Persist(ctx, b1, b2); err != nil {
			t.Fatalf("Persist: %v", err)
		}
		se, ok, err := ps.ReadStoredEntry(ctx, b2.ID())
		if err != nil || !ok {
			t.Fatalf("ReadStoredEntry: ok=%v, err=%v", ok, err)
		}
		if _, err := io.ReadAll(se.Stream); err != nil {
			t.Fatalf("ReadAll(se.Stream): %v", err)
		}
		if err := se.Close(); err != nil {
			t.Fatalf("se.Close(): %v", err)
		}
	})
}

func TestPackPinRegistryAndPackFilename(t *testing.T) {
	id1, _ := object.ParseID(object.SHA1, "111111111111111111111111111111111111111a")

	reg := objpack.NewPackPinRegistry()
	pin, ok := reg.AcquirePin("pack-1", id1, func() bool { return true })
	if !ok || !pin.Valid() || !reg.HasActivePins("pack-1") {
		t.Fatalf("expected active valid pin")
	}
	if got := reg.PinnedObjects("pack-1"); !slices.Equal(got, []object.ID{id1}) {
		t.Fatalf("PinnedObjects = %v, want [%s]", got, id1)
	}
	retired := false
	if reg.RetireOrDefer("pack-1", func() { retired = true }) {
		t.Fatalf("expected RetireOrDefer to defer while pin active")
	}
	if !reg.IsDeferred("pack-1") || !slices.Equal(reg.DeferredPacks(), []string{"pack-1"}) {
		t.Fatalf("expected pack-1 to be deferred")
	}
	if err := pin.Release(); err != nil || !retired || reg.HasActivePins("pack-1") || reg.IsDeferred("pack-1") {
		t.Fatalf("expected retirement hook after pin release")
	}

	stem, csum, ext, ok := objpack.ParsePackFilename(object.SHA1, "pack-"+id1.String()+".pack")
	if !ok || stem != "pack-"+id1.String() || csum != id1 || ext != ".pack" {
		t.Fatalf("ParsePackFilename valid: (%q, %s, %q, %v)", stem, csum, ext, ok)
	}
}

func TestDefaultVsZeroValueOptionsReverseIndex(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	defOpts := objpack.DefaultOptions()
	if !defOpts.ReadReverseIndex || defOpts.IndexVersion != 2 {
		t.Fatalf("DefaultOptions() = %+v, want ReadReverseIndex=true, IndexVersion=2", defOpts)
	}
	defPfOpts := objpack.DefaultPackfileOptions()
	if !defPfOpts.ReadReverseIndex {
		t.Fatalf("DefaultPackfileOptions() = %+v, want ReadReverseIndex=true", defPfOpts)
	}

	packDir := t.TempDir()
	// Zero-value Options writes .rev when WriteReverseIndex=true, while ReadReverseIndex=false leaves it unloaded.
	psZero, err := objpack.Open(context.Background(), packDir, object.SHA1, objpack.Options{
		WriteReverseIndex: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = psZero.Close() }()

	b, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("rev-options-test\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := psZero.Persist(ctx, b); err != nil {
		t.Fatal(err)
	}
	pfZero := psZero.Packfiles()[0]
	if pfZero.ReverseIndexLoaded() {
		t.Fatal("expected zero-value Options{ReadReverseIndex: false} not to load .rev")
	}

	// OpenPackfile uses DefaultPackfileOptions() (ReadReverseIndex: true) and loads .rev.
	pfDefault, err := objpack.OpenPackfile(context.Background(), pfZero.PackPath(), pfZero.IndexPath(), object.SHA1, objpack.DefaultPackfileOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pfDefault.Close() }()
	if !pfDefault.ReverseIndexLoaded() {
		t.Fatal("expected OpenPackfile (DefaultPackfileOptions) to load .rev")
	}

	// OpenPackfileWithOptions with zero-value PackfileOptions{} leaves .rev unloaded.
	pfExplicitZero, err := objpack.OpenPackfile(context.Background(), pfZero.PackPath(), pfZero.IndexPath(), object.SHA1, objpack.PackfileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pfExplicitZero.Close() }()
	if pfExplicitZero.ReverseIndexLoaded() {
		t.Fatal("expected zero-value PackfileOptions{} not to load .rev")
	}
}

func TestPackStoreMeasurePacksMIDXSourceAndDirectComposeHost(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	packDir := t.TempDir()

	var changeCount int
	ps, err := objpack.Open(context.Background(), packDir, object.SHA1, objpack.Options{
		OnChange: func() { changeCount++ },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ps.Close() }()

	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("mp-1\n"))
	b2, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("mp-2\n"))
	bKeep, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("mp-keep\n"))
	if err := ps.Persist(ctx, b1); err != nil {
		t.Fatal(err)
	}
	if err := ps.Persist(ctx, b2); err != nil {
		t.Fatal(err)
	}

	memSrc, _ := objpack.Open(context.Background(), t.TempDir(), object.SHA1, objpack.Options{})
	defer func() { _ = memSrc.Close() }()
	_ = memSrc.Persist(ctx, bKeep)
	if _, err := ps.WriteAndPublishPackWithOptions(ctx, memSrc, []object.ID{bKeep.ID()}, pack.DefaultWriteOptions(), objpack.PackPublishOptions{
		Keep:       true,
		KeepReason: "pinned",
	}); err != nil {
		t.Fatal(err)
	}
	if changeCount < 3 {
		t.Fatalf("expected OnChange called >= 3 times, got %d", changeCount)
	}

	// MeasurePacks counts non-.keep packs only (2 of 3).
	pm, err := ps.MeasurePacks(ctx)
	if err != nil || pm.Count != 2 || len(pm.PackNames) != 2 {
		t.Fatalf("MeasurePacks = (%+v, %v), want Count=2", pm, err)
	}
	if len(ps.MIDXPacks()) != 3 || len(ps.MIDXPackCandidates()) != 3 {
		t.Fatalf("MIDXPacks=%d MIDXPackCandidates=%d, want 3", len(ps.MIDXPacks()), len(ps.MIDXPackCandidates()))
	}

	// ComposeHost directly over *objpack.Store (pack-only, Loose: nil) consolidates the 2 non-.keep packs into 1!
	hostOwner := object.NewStoreID()
	host := repack.ComposeHost(repack.HostConfig{
		Owner: hostOwner,
		Packs: ps,
	})
	if host.Owner() != hostOwner {
		t.Fatalf("ComposeHost Owner() = %v, want %v", host.Owner(), hostOwner)
	}
	repOpts := repack.DefaultOptions()
	if _, err := repack.Repack(ctx, host, repOpts); err != nil {
		t.Fatalf("Repack(pack-only *objpack.Store) failed: %v", err)
	}
	pmAfter, err := ps.MeasurePacks(ctx)
	if err != nil || pmAfter.Count != 1 {
		t.Fatalf("MeasurePacks after RepackAllIntoOne = (%+v, %v), want Count=1", pmAfter, err)
	}
}

func TestOpenAndNewEmptyStoreValidationAndEmptyPersist(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	if _, err := objpack.Open(context.Background(), t.TempDir(), object.FormatUnset, objpack.DefaultOptions()); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("Open(FormatUnset) = %v, want ErrInvalidID", err)
	}
	// Option validation precedes empty-packDir StorageFailureError.
	if _, err := objpack.Open(context.Background(), "", object.SHA1, objpack.Options{MinPrefixHexLen: -1}); !errors.Is(err, object.ErrInvalidPrefix) {
		t.Fatalf("Open(empty, MinPrefixHexLen=-1) = %v, want ErrInvalidPrefix", err)
	}
	if _, err := objpack.Open(context.Background(), "", object.SHA1, objpack.Options{IndexVersion: 99}); !errors.Is(err, pack.ErrInvalidOptions) {
		t.Fatalf("Open(empty, IndexVersion=99) = %v, want ErrInvalidOptions", err)
	}
	for _, badDir := range []string{"", "   "} {
		if _, err := objpack.Open(context.Background(), badDir, object.SHA1, objpack.DefaultOptions()); !errors.Is(err, object.ErrStorageFailure) {
			t.Fatalf("Open(%q) = %v, want ErrStorageFailure", badDir, err)
		}
	}
	if _, err := objpack.NewEmpty(object.FormatUnset, objpack.DefaultOptions()); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("NewEmptyStore(FormatUnset) = %v, want ErrInvalidID", err)
	}

	var nilClk object.ClockFunc

	// Non-existent packDir opens cleanly without creating directories upfront, and nil *Func adapters work cleanly.
	missingDir := filepath.Join(t.TempDir(), "objects", "pack")
	ps, err := objpack.Open(context.Background(), missingDir, object.SHA1, objpack.Options{
		Clock: nilClk,
	})
	if err != nil {
		t.Fatalf("Open(non-existent packDir): %v", err)
	}
	defer func() { _ = ps.Close() }()
	ps.SetBaseReader(nil)

	b, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("empty-store-add-packfile\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.Persist(ctx, b); err != nil {
		t.Fatalf("Persist on lazily-created packDir: %v", err)
	}

	emptyStore, err := objpack.NewEmpty(object.SHA1, objpack.Options{
		Clock: nilClk,
	})
	if err != nil {
		t.Fatalf("NewEmptyStore: %v", err)
	}
	defer func() { _ = emptyStore.Close() }()

	if err := emptyStore.Persist(ctx); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("emptyStore.Persist() empty = %v, want ErrCapabilityUnavailable", err)
	}
	if err := emptyStore.Persist(ctx, b); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("emptyStore.Persist = %v, want ErrCapabilityUnavailable", err)
	}

	pf := ps.Packfiles()[0]
	openedPf, err := objpack.OpenPackfile(context.Background(), pf.PackPath(), pf.IndexPath(), object.SHA1, objpack.DefaultPackfileOptions())
	if err != nil {
		t.Fatalf("OpenPackfile: %v", err)
	}
	if err := emptyStore.AddPackfile(openedPf); err != nil {
		t.Fatalf("emptyStore.AddPackfile: %v", err)
	}
	if ok, err := emptyStore.Has(ctx, b.ID()); err != nil || !ok {
		t.Fatalf("emptyStore.Has(%s) = (%v, %v), want (true, nil)", b.ID(), ok, err)
	}
}

func TestPackStoreOpenTree(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	memTree := filetree.NewMem(filetree.MemOptions{})
	osTree, err := filetree.OpenOS(t.TempDir(), filetree.OSOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer osTree.Close()

	for _, tr := range []filetree.Tree{memTree, osTree} {
		opts := objpack.DefaultOptions()
		opts.WriteReverseIndex = true
		ps, err := objpack.OpenTree(ctx, tr, object.SHA256, opts)
		if err != nil {
			t.Fatalf("OpenTree: %v", err)
		}
		b1, _ := object.NewBlob(ctx, object.SHA256, object.NewStringContent("tree-pack-1\n"))
		e1, _ := object.NewEntry("a.txt", object.ModeRegular, b1)
		t1, _ := object.NewTree(ctx, object.SHA256, []object.Entry{e1})

		if err := ps.Persist(ctx, t1); err != nil {
			t.Fatalf("Persist(t1): %v", err)
		}
		got, err := ps.Object(ctx, b1.ID())
		if err != nil {
			t.Fatalf("Object(b1): %v", err)
		}
		raw, _ := object.ReadAll(ctx, got)
		if string(raw) != "tree-pack-1\n" {
			t.Fatalf("payload = %q", raw)
		}
		rep, err := ps.VerifyPhysical(ctx)
		if err != nil || len(rep.Findings) != 0 || len(rep.CheckedPacks) != 1 {
			t.Fatalf("VerifyPhysical = (%+v, %v)", rep, err)
		}
		meas, err := ps.MeasurePacks(ctx)
		if err != nil || meas.Count != 1 {
			t.Fatalf("MeasurePacks = (%+v, %v)", meas, err)
		}
		ps2, err := objpack.OpenTree(ctx, tr, object.SHA256, objpack.DefaultOptions())
		if err != nil {
			t.Fatalf("reopen OpenTree: %v", err)
		}
		if ok, err := ps2.Has(ctx, t1.ID()); err != nil || !ok {
			t.Fatalf("reopen Has(t1) = (%v, %v)", ok, err)
		}
		_ = ps2.Close()
		if _, err := ps.RetirePack(ctx, ps.Packfiles()[0].Name()); err != nil {
			t.Fatalf("RetirePack: %v", err)
		}
		_ = ps.Close()
	}
}

func TestPackStoreInjectedPinsNextOffsetCloneAndSupersededHandleClose(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Options.Pins injects a caller-owned PackPinRegistry into Open, OpenTree, and NewEmpty.
	sharedPins := objpack.NewPackPinRegistry()
	dir := t.TempDir()
	opts := objpack.DefaultOptions()
	opts.Pins = sharedPins
	ps, err := objpack.Open(ctx, dir, object.SHA1, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ps.Close() }()
	if ps.Pins() != sharedPins {
		t.Fatal("Open did not retain injected Options.Pins registry")
	}
	emptyStore, err := objpack.NewEmpty(object.SHA1, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = emptyStore.Close() }()
	if emptyStore.Pins() != sharedPins {
		t.Fatal("NewEmpty did not retain injected Options.Pins registry")
	}

	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("next-offset-and-superseded\n"))
	if err := ps.Persist(ctx, b1); err != nil {
		t.Fatal(err)
	}
	pf1 := ps.Packfiles()[0]

	// 2. Packfile.NextOffset() returns a defensive clone and NextOffsetAt validates bounds.
	origOffsets := pf1.NextOffset()
	if len(origOffsets) != 1 || origOffsets[0] == 0 {
		t.Fatalf("NextOffset = %v, want 1 non-zero offset", origOffsets)
	}
	origVal := origOffsets[0]
	origOffsets[0] = 0
	if got, ok := pf1.NextOffsetAt(0); !ok || got != origVal {
		t.Fatalf("NextOffsetAt(0) after caller mutation = (%d, %v), want (%d, true)", got, ok, origVal)
	}
	if _, ok := pf1.NextOffsetAt(1); ok {
		t.Fatal("NextOffsetAt(out of bounds) = true, want false")
	}
	if _, ok := pf1.NextOffsetAt(math.MaxUint32); ok {
		t.Fatal("NextOffsetAt(MaxUint32) = true, want false")
	}
	var nilPf *objpack.Packfile
	if _, ok := nilPf.NextOffsetAt(0); ok {
		t.Fatal("nil Packfile.NextOffsetAt(0) = true, want false")
	}
	if got := pf1.NextOffset(); len(got) != 1 || got[0] != origVal {
		t.Fatalf("NextOffset() after caller mutation = %v, want [%d]", got, origVal)
	}

	// 3. Superseded packfile replacement closes old handle immediately when active stream closes
	// instead of leaking the old FD until Store.Close().
	obj, err := ps.Object(ctx, b1.ID())
	if err != nil {
		t.Fatal(err)
	}
	rc, err := obj.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !sharedPins.HasActivePins(pf1.Name()) {
		_ = rc.Close()
		t.Fatal("expected injected PackPinRegistry to observe active stream pin")
	}
	pf2, err := objpack.OpenPackfile(ctx, pf1.PackPath(), pf1.IndexPath(), object.SHA1, objpack.DefaultPackfileOptions())
	if err != nil {
		_ = rc.Close()
		t.Fatal(err)
	}
	if err := ps.AddPackfile(pf2); err != nil {
		_ = pf2.Close()
		_ = rc.Close()
		t.Fatal(err)
	}
	// Stream on superseded pf1 must still read to completion before Close().
	gotBytes, err := io.ReadAll(rc)
	if err != nil || string(gotBytes) != "next-offset-and-superseded\n" {
		_ = rc.Close()
		t.Fatalf("ReadAll on superseded stream = (%q, %v)", gotBytes, err)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	// Superseded pf1 must now be closed immediately (not retained until ps.Close()).
	if _, err := pf1.IndexedPack().Has(ctx, b1.ID()); !errors.Is(err, object.ErrStale) {
		t.Fatalf("superseded pf1.IndexedPack().Has after stream Close = %v, want ErrStale (closed)", err)
	}
	// Replacement pf2 remains active and readable in ps.
	if ok, err := ps.Has(ctx, b1.ID()); err != nil || !ok {
		t.Fatalf("replacement ps.Has = (%v, %v), want (true, nil)", ok, err)
	}
}

func TestPackStoreConcurrentScanDirMetadataAndReads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	ps, err := objpack.Open(ctx, dir, object.SHA1, objpack.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ps.Close() }()

	blob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("cow-metadata-race-check\n"))
	if err := ps.Persist(ctx, blob); err != nil {
		t.Fatal(err)
	}
	pf0 := ps.Packfiles()[0]
	keepPath := pf0.KeepPath()
	promPath := pf0.PromisorPath()

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				for _, pf := range ps.Packfiles() {
					_ = pf.Keep()
					_ = pf.Promisor()
					_ = pf.CreatedAt()
					_ = pf.IndexModTime()
					_ = pf.EntryAge(0)
				}
				if obj, oErr := ps.Object(ctx, blob.ID()); oErr == nil {
					if raw, rErr := object.ReadAll(ctx, obj); rErr != nil || string(raw) != "cow-metadata-race-check\n" {
						t.Errorf("ReadAll during concurrent ScanDir = (%q, %v)", raw, rErr)
						return
					}
				}
			}
		}()
	}

	for i := range 40 {
		if i%2 == 0 {
			_ = os.WriteFile(keepPath, []byte("keep\n"), 0o644)
			_ = os.WriteFile(promPath, nil, 0o644)
		} else {
			_ = os.Remove(keepPath)
			_ = os.Remove(promPath)
		}
		if err := ps.ScanDirWithOptions(dir, objpack.DefaultPackfileOptions()); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("ScanDirWithOptions(%d): %v", i, err)
		}
	}
	close(stop)
	wg.Wait()

	// Verify metadata CoW update did not close the shared underlying packfile FD.
	obj, err := ps.Object(ctx, blob.ID())
	if err != nil {
		t.Fatalf("Object after metadata CoW updates: %v", err)
	}
	if raw, err := object.ReadAll(ctx, obj); err != nil || string(raw) != "cow-metadata-race-check\n" {
		t.Fatalf("ReadAll after metadata CoW updates = (%q, %v)", raw, err)
	}
}

type countingPackTree struct {
	filetree.Tree
	packReadFileCalls atomic.Int64
	packOpenCalls     atomic.Int64
	stripReaderAt     bool
}

type streamOnlyReadCloser struct {
	io.ReadCloser
}

func (c *countingPackTree) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if strings.HasSuffix(path, ".pack") {
		c.packReadFileCalls.Add(1)
	}
	return c.Tree.ReadFile(ctx, path)
}

func (c *countingPackTree) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	if strings.HasSuffix(path, ".pack") {
		c.packOpenCalls.Add(1)
	}
	rc, err := c.Tree.Open(ctx, path)
	if err != nil || !c.stripReaderAt {
		return rc, err
	}
	return streamOnlyReadCloser{ReadCloser: rc}, nil
}

func TestPackStoreOpenTreeStreamingAndRescanReuse(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	osTree, err := filetree.OpenOS(t.TempDir(), filetree.OSOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer osTree.Close()

	// Seed a packfile inside osTree first.
	seedStore, err := objpack.OpenTree(ctx, osTree, object.SHA1, objpack.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	blob, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(bytes.Repeat([]byte("streamed-tree-pack\n"), 64)))
	if err := seedStore.Persist(ctx, blob); err != nil {
		_ = seedStore.Close()
		t.Fatal(err)
	}
	pfSeed := seedStore.Packfiles()[0]
	_ = seedStore.Close()

	// 1. OSTree fast path: OpenTree streams via Open() -> io.ReaderAt (zero ReadFile calls on .pack),
	// and Rescan reuses the unchanged *Packfile handle without re-opening .pack.
	counted := &countingPackTree{Tree: osTree}
	ps, err := objpack.OpenTree(ctx, counted, object.SHA1, objpack.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ps.Close() }()

	if got := counted.packReadFileCalls.Load(); got != 0 {
		t.Fatalf("OpenTree ReadFile(.pack) calls = %d, want 0 (streaming ReaderAt)", got)
	}
	if got := counted.packOpenCalls.Load(); got != 1 {
		t.Fatalf("OpenTree Open(.pack) calls = %d, want 1", got)
	}
	pfBefore := ps.Packfiles()[0]

	if err := ps.Rescan(ctx); err != nil {
		t.Fatal(err)
	}
	if got := counted.packOpenCalls.Load(); got != 1 {
		t.Fatalf("Rescan unchanged pack Open(.pack) calls = %d, want 1 (reused)", got)
	}
	if ps.Packfiles()[0] != pfBefore {
		t.Fatal("expected unchanged Rescan to reuse existing *Packfile pointer")
	}

	// Adding a .keep sidecar triggers CoW metadata update without re-opening .pack.
	if err := osTree.AddFile(ctx, pfSeed.KeepPath(), []byte("keep\n"), filetree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := ps.Rescan(ctx); err != nil {
		t.Fatal(err)
	}
	if got := counted.packOpenCalls.Load(); got != 1 {
		t.Fatalf("Rescan after .keep sidecar Open(.pack) calls = %d, want 1 (CoW reuse)", got)
	}
	pfAfterKeep := ps.Packfiles()[0]
	if !pfAfterKeep.Keep() || pfBefore.Keep() {
		t.Fatalf("expected CoW Keep update: after=%v before=%v", pfAfterKeep.Keep(), pfBefore.Keep())
	}
	obj, err := ps.Object(ctx, blob.ID())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := object.ReadAll(ctx, obj)
	if err != nil || !bytes.Equal(raw, bytes.Repeat([]byte("streamed-tree-pack\n"), 64)) {
		t.Fatalf("ReadAll from streamed OSTree pack = (%d bytes, %v)", len(raw), err)
	}

	// 2. Fallback path: non-ReaderAt streaming tree.Open still works cleanly.
	streamOnly := &countingPackTree{Tree: osTree, stripReaderAt: true}
	psFallback, err := objpack.OpenTree(ctx, streamOnly, object.SHA1, objpack.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = psFallback.Close() }()
	obj2, err := psFallback.Object(ctx, blob.ID())
	if err != nil {
		t.Fatal(err)
	}
	raw2, err := object.ReadAll(ctx, obj2)
	if err != nil || !bytes.Equal(raw2, bytes.Repeat([]byte("streamed-tree-pack\n"), 64)) {
		t.Fatalf("ReadAll from stream-only fallback tree = (%d bytes, %v)", len(raw2), err)
	}

	// 3. Buggy io.ReaderAt returning out-of-range byte count fails with InvalidContentReadError.
	badTree := &badReaderAtTree{Reader: osTree}
	if _, err := objpack.OpenTreePackfile(ctx, badTree, pfSeed.PackPath(), pfSeed.IndexPath(), object.SHA1, objpack.DefaultPackfileOptions()); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("OpenTreePackfile with buggy ReaderAt = %v, want ErrStorageFailure", err)
	} else {
		var sfErr *object.StorageFailureError
		if !errors.As(err, &sfErr) || !errors.Is(sfErr.Cause, object.ErrInvalidContentRead) {
			t.Fatalf("expected StorageFailureError with ErrInvalidContentRead cause, got %v", err)
		}
	}
}

type badReaderAtTree struct {
	filetree.Reader
}

type badReaderAt struct{}

func (badReaderAt) Read([]byte) (int, error)          { return 0, io.EOF }
func (badReaderAt) ReadAt([]byte, int64) (int, error) { return 999999, nil }
func (badReaderAt) Close() error                      { return nil }

func (b *badReaderAtTree) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	if strings.HasSuffix(path, ".pack") {
		return badReaderAt{}, nil
	}
	return b.Reader.Open(ctx, path)
}

type ctxCancelingReaderAtTree struct {
	filetree.Reader
	cancel context.CancelFunc
}

type ctxCancelingReaderAt struct {
	inner  io.ReaderAt
	closer io.Closer
	cancel context.CancelFunc
}

func (r ctxCancelingReaderAt) Read([]byte) (int, error)                { return 0, io.EOF }
func (r ctxCancelingReaderAt) ReadAt(p []byte, off int64) (int, error) { return r.inner.ReadAt(p, off) }
func (r ctxCancelingReaderAt) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	r.cancel()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return r.inner.ReadAt(p, off)
}
func (r ctxCancelingReaderAt) Close() error {
	if r.closer != nil {
		return r.closer.Close()
	}
	return nil
}

func (t *ctxCancelingReaderAtTree) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	rc, err := t.Reader.Open(ctx, path)
	if err != nil || !strings.HasSuffix(path, ".pack") {
		return rc, err
	}
	return ctxCancelingReaderAt{inner: rc.(io.ReaderAt), closer: rc, cancel: t.cancel}, nil
}

func TestPackStoreCloseGuardModTimeReuseAndReaderAtContext(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. BumpPackModTime refreshes cached stat metadata so a subsequent Rescan
	// reuses the open *Packfile handle without reopening .pack.
	dir := t.TempDir()
	seedStore, err := objpack.Open(ctx, dir, object.SHA1, objpack.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(bytes.Repeat([]byte("mtime-reuse\n"), 32)))
	if err := seedStore.Persist(ctx, b1); err != nil {
		_ = seedStore.Close()
		t.Fatal(err)
	}
	stem := seedStore.Packfiles()[0].Name()
	_ = seedStore.Close()

	osTree, err := filetree.OpenOS(dir, filetree.OSOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = osTree.Close() }()
	counted := &countingPackTree{Tree: osTree}
	psTree, err := objpack.OpenTree(ctx, counted, object.SHA1, objpack.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if got := counted.packOpenCalls.Load(); got != 1 {
		t.Fatalf("initial Open(.pack) calls = %d, want 1", got)
	}
	newAge := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	if err := psTree.BumpPackModTime(ctx, stem, newAge); err != nil {
		t.Fatalf("BumpPackModTime: %v", err)
	}
	if err := psTree.Rescan(ctx); err != nil {
		t.Fatalf("Rescan after BumpPackModTime: %v", err)
	}
	if got := counted.packOpenCalls.Load(); got != 1 {
		t.Fatalf("Open(.pack) calls after BumpPackModTime + Rescan = %d, want 1 (handle reused)", got)
	}
	_ = psTree.Close()

	// 2. OpenTreePackfile honors pack.ReaderAtContext cancellation during header reads.
	cctx, cancel := context.WithCancel(ctx)
	cancelTree := &ctxCancelingReaderAtTree{Reader: osTree, cancel: cancel}
	_, openErr := objpack.OpenTreePackfile(cctx, cancelTree, stem+".pack", stem+".idx", object.SHA1, objpack.DefaultPackfileOptions())
	if !errors.Is(openErr, context.Canceled) {
		t.Fatalf("OpenTreePackfile with ReaderAtContext cancel = %v, want context.Canceled", openErr)
	}

	// 3. Concurrent Rescan vs Close and post-Close operations never resurrect or leak pack handles.
	var removedCalls atomic.Int64
	psClose, err := objpack.Open(ctx, dir, object.SHA1, objpack.Options{
		ReadReverseIndex: true,
		OnPackRemoved:    func() { removedCalls.Add(1) },
	})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				_ = psClose.Rescan(ctx)
			}
		}()
	}
	if err := psClose.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	wg.Wait()

	if len(psClose.Packfiles()) != 0 || len(psClose.MIDXPacks()) != 0 {
		t.Fatalf("expected 0 packs/MIDXPacks after Close, got %d / %d", len(psClose.Packfiles()), len(psClose.MIDXPacks()))
	}
	if _, err := psClose.Has(ctx, b1.ID()); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("Has after Close = %v, want ErrStorageFailure", err)
	}
	if _, err := psClose.Object(ctx, b1.ID()); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("Object after Close = %v, want ErrStorageFailure", err)
	}
	if err := psClose.Rescan(ctx); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("Rescan after Close = %v, want ErrStorageFailure", err)
	}

	// 4. OS-directory store: BumpPackModTime + Rescan reuses the open *Packfile
	// handle, while same-size/same-mtime atomic inode replacement at the same stem
	// invalidates the cached handle and exposes the replacement object.
	osPackDir := t.TempDir()
	osStoreA, err := objpack.Open(ctx, osPackDir, object.SHA1, objpack.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = osStoreA.Close() }()
	blobA, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("0123456789abcdef")))
	if err := osStoreA.Persist(ctx, blobA); err != nil {
		t.Fatal(err)
	}
	pfBefore := osStoreA.Packfiles()[0]
	osStem := pfBefore.Name()
	bumpedAge := time.Now().Add(3 * time.Hour).Truncate(time.Second)
	if err := osStoreA.BumpPackModTime(ctx, osStem, bumpedAge); err != nil {
		t.Fatalf("OS BumpPackModTime: %v", err)
	}
	pfAfterBump := osStoreA.Packfiles()[0]
	if err := osStoreA.Rescan(ctx); err != nil {
		t.Fatalf("OS Rescan after BumpPackModTime: %v", err)
	}
	if osStoreA.Packfiles()[0] != pfAfterBump {
		t.Fatal("OS Rescan after BumpPackModTime reopened Packfile instead of reusing handle")
	}

	altDir := t.TempDir()
	altStore, err := objpack.Open(ctx, altDir, object.SHA1, objpack.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	blobB, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("fedcba9876543210")))
	if err := altStore.Persist(ctx, blobB); err != nil {
		_ = altStore.Close()
		t.Fatal(err)
	}
	altStem := altStore.Packfiles()[0].Name()
	_ = altStore.Close()

	for _, ext := range []string{".pack", ".idx", ".rev"} {
		dstP := filepath.Join(osPackDir, osStem+ext)
		srcP := filepath.Join(altDir, altStem+ext)
		dstFI, dErr := os.Stat(dstP)
		if errors.Is(dErr, os.ErrNotExist) {
			continue
		}
		if dErr != nil {
			t.Fatal(dErr)
		}
		srcFI, sErr := os.Stat(srcP)
		if sErr != nil {
			t.Fatal(sErr)
		}
		if srcFI.Size() != dstFI.Size() {
			t.Fatalf("%s size mismatch (%d vs %d)", ext, srcFI.Size(), dstFI.Size())
		}
		_ = os.Chmod(srcP, 0o644)
		if err := os.Chtimes(srcP, dstFI.ModTime(), dstFI.ModTime()); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(dstP, 0o644)
		if err := fsio.RenameReplace(srcP, dstP); err != nil {
			t.Fatal(err)
		}
	}
	if err := osStoreA.Rescan(ctx); err != nil {
		t.Fatalf("OS Rescan after same-size/same-mtime inode replacement: %v", err)
	}
	if hasB, err := osStoreA.Has(ctx, blobB.ID()); err != nil || !hasB {
		t.Fatalf("OS Has(blobB) after inode replacement = (%v, %v), want (true, nil)", hasB, err)
	}
}
