package objpack_test

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/repack"
	"github.com/greatliontech/git-go/stores/object/pack"
)

func TestPackStoreMtimesPromisorAndKeepSidecars(t *testing.T) {
	ctx := context.Background()
	packDir := t.TempDir()

	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("blob 1")))
	b2, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("blob 2")))

	ps, err := objpack.Open(context.Background(), packDir, object.SHA1, objpack.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ps.Close() }()

	if err := ps.Persist(ctx, b1, b2); err != nil {
		t.Fatalf("Persist: %v", err)
	}
	if err := ps.Persist(ctx, b1); err != nil {
		t.Fatalf("idempotent Persist(b1): %v", err)
	}
	spoofB1, _ := object.NewLazyObject(b1.ID(), object.KindBlob, object.NewStringContent("spoofed"), nil)
	if err := ps.Persist(ctx, spoofB1); !errors.Is(err, object.ErrIDCollision) {
		t.Fatalf("Persist(spoofB1) = %v, want ErrIDCollision", err)
	}

	packs := ps.Packfiles()
	if len(packs) != 1 {
		t.Fatalf("expected 1 pack, got %d", len(packs))
	}
	pf := packs[0]

	mtimesBytes, err := pack.EncodeMtimes(pf.Index(), map[object.ID]time.Time{
		b1.ID(): time.Unix(1700000500, 0),
	}, time.Unix(1700000100, 0))
	if err != nil {
		t.Fatalf("EncodeMtimes: %v", err)
	}
	if err := os.WriteFile(pf.MtimesPath(), mtimesBytes, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pf.PromisorPath(), nil, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pf.KeepPath(), nil, 0o444); err != nil {
		t.Fatal(err)
	}

	if err := ps.ScanDir(packDir); err != nil {
		t.Fatalf("ScanDir: %v", err)
	}
	reloaded := ps.Packfiles()[0]
	if !reloaded.Promisor() || !reloaded.Cruft() || !reloaded.Keep() {
		t.Fatalf("expected Promisor, Keep, and Cruft on reloaded pack")
	}
	isProm, err := ps.IsPromisorObject(ctx, b1.ID())
	if err != nil || !isProm {
		t.Fatalf("IsPromisorObject = (%v, %v), want (true, nil)", isProm, err)
	}
	_, pos, ok := reloaded.Index().Lookup(b1.ID())
	if err == nil && !ok {
		t.Fatal("b1 not in index")
	}
	if gotAge := reloaded.EntryAge(pos); !gotAge.Equal(time.Unix(1700000500, 0).UTC()) {
		t.Fatalf("EntryAge = %v, want 1700000500", gotAge)
	}

	if err := os.RemoveAll(packDir); err != nil {
		t.Fatal(err)
	}
	if err := ps.ScanDir(packDir); err != nil {
		t.Fatalf("ScanDir on removed dir: %v", err)
	}
	if len(ps.Packfiles()) != 0 {
		t.Fatalf("expected Packfiles() to be cleared when packDir is removed, got %d", len(ps.Packfiles()))
	}
}

func TestIngestPackStreamingThinCompletionAndInvalidStream(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	ps, err := objpack.Open(context.Background(), t.TempDir(), object.SHA1, objpack.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ps.Close() }()

	basePayload := bytes.Repeat([]byte("streaming-thin-base-line\n"), 40)
	childPayload := append(bytes.Clone(basePayload), []byte("delta-extension\n")...)
	bBase, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(basePayload))
	if err != nil {
		t.Fatal(err)
	}
	bChild, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(childPayload))
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.Persist(ctx, bBase); err != nil {
		t.Fatalf("Persist base: %v", err)
	}

	// Build a thin pack containing only bChild as a reference delta against bBase.
	srcStore, err := objpack.Open(context.Background(), t.TempDir(), object.SHA1, objpack.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srcStore.Close() }()
	if err := srcStore.Persist(ctx, bBase, bChild); err != nil {
		t.Fatal(err)
	}
	wOpts := pack.DefaultWriteOptions()
	wOpts.AllowThin = true
	wOpts.ReceiverHasIDs = []object.ID{bBase.ID()}
	thinPack, err := pack.Write(ctx, srcStore, []object.ID{bChild.ID()}, wOpts)
	if err != nil {
		t.Fatalf("Write thin pack: %v", err)
	}

	// Corrupt/invalid pack stream returns ErrInvalid without nil-pointer panic.
	if _, err := ps.IngestPack(ctx, bytes.NewReader([]byte("PACK\x00\x00\x00\x02\x00\x00\x00\x01bad")), objpack.PackPublishOptions{}); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("IngestPack(corrupt) = %v, want ErrInvalid", err)
	}

	// Disallowing thin packs rejects external base.
	if _, err := ps.IngestPack(ctx, bytes.NewReader(thinPack.PackBytes), objpack.PackPublishOptions{AllowThin: false}); !errors.Is(err, pack.ErrBaseRefused) {
		t.Fatalf("IngestPack(AllowThin=false) = %v, want ErrBaseRefused", err)
	}

	// Streaming thin pack completion via FixedThinDest produces a self-contained 2-entry pack.
	pf, err := ps.IngestPack(ctx, bytes.NewReader(thinPack.PackBytes), objpack.PackPublishOptions{
		AllowThin:         true,
		WriteReverseIndex: true,
	})
	if err != nil {
		t.Fatalf("IngestPack(AllowThin=true): %v", err)
	}
	if pf.Count() != 2 {
		t.Fatalf("completed thin pack Count() = %d, want 2", pf.Count())
	}
	gotObj, err := ps.Object(ctx, bChild.ID())
	if err != nil {
		t.Fatalf("Object(bChild): %v", err)
	}
	gotData, err := object.ReadAll(ctx, gotObj)
	if err != nil || !bytes.Equal(gotData, childPayload) {
		t.Fatalf("ReadAll(bChild) mismatch: err=%v", err)
	}
	rep, err := ps.VerifyPhysical(ctx)
	if err != nil || !rep.OK() {
		t.Fatalf("VerifyPhysical after thin IngestPack = (%+v, %v)", rep, err)
	}
}

func TestPackStorePublishAndRetireWithUnreadableParentDir(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root bypasses 0o111 parent directory permission check")
	}
	ctx := context.Background()

	parentDir := filepath.Join(t.TempDir(), "parent")
	packDir := filepath.Join(parentDir, "packs")
	if err := os.MkdirAll(packDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parentDir, 0o111); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parentDir, 0o755) })

	// Sanity check: opening parentDir directly fails with EACCES, so any attempt
	// by objpack.Store to fsync filepath.Dir(packDir) would fail with OutcomeUnknownError.
	if f, err := os.Open(parentDir); err == nil {
		_ = f.Close()
		t.Skip("filesystem does not enforce 0o111 directory read restriction")
	}

	ps, err := objpack.Open(context.Background(), packDir, object.SHA1, objpack.Options{})
	if err != nil {
		t.Fatalf("NewStore inside 0o111 parent failed: %v", err)
	}
	defer func() { _ = ps.Close() }()

	b, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("standalone-pack-dir\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.Persist(ctx, b); err != nil {
		t.Fatalf("Persist inside 0o111 parent failed: %v", err)
	}
	pfs := ps.Packfiles()
	if len(pfs) != 1 {
		t.Fatalf("expected 1 packfile, got %d", len(pfs))
	}
	tBump := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	if err := ps.BumpPackModTime(ctx, pfs[0].Name(), tBump); err != nil {
		t.Fatalf("BumpPackModTime failed: %v", err)
	}
	age, err := ps.Age(ctx, b.ID())
	if err != nil || age.Before(tBump) {
		t.Fatalf("Age() = %v (err=%v), want >= %v", age, err, tBump)
	}
	if _, err := ps.RetirePack(ctx, pfs[0].Name()); err != nil {
		t.Fatalf("RetirePack inside 0o111 parent failed: %v", err)
	}
}

func TestSyncAndRescanPackOutcomeUnknownRenameCompleted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	srcStore, err := objpack.Open(context.Background(), t.TempDir(), object.SHA1, objpack.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srcStore.Close() }()

	b, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("pack-sync-rename-completed\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := srcStore.Persist(ctx, b); err != nil {
		t.Fatal(err)
	}
	written, err := pack.Write(ctx, srcStore, []object.ID{b.ID()}, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}

	// 1. Fresh pack publication renames .idx into place -> post-rename sync failure sets RenameCompleted == true.
	psNew, err := objpack.Open(context.Background(), t.TempDir(), object.SHA1, objpack.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = psNew.Close() }()
	objpack.SetSyncDirForTest(psNew, func(string) error {
		return errors.New("injected post-idx syncDir failure")
	})
	_, errNew := psNew.IngestPack(ctx, bytes.NewReader(written.PackBytes), objpack.PackPublishOptions{})
	var ouNew *object.OutcomeUnknownError
	if !errors.Is(errNew, object.ErrOutcomeUnknown) || !errors.As(errNew, &ouNew) || !ouNew.RenameCompleted {
		t.Fatalf("new pack IngestPack sync failure = %+v (%v), want OutcomeUnknownError{RenameCompleted: true}", ouNew, errNew)
	}

	// 2. Re-ingesting an already-listed pack (installAlreadyListedPack) never renames idxPath -> RenameCompleted == false.
	objpack.SetSyncDirForTest(psNew, func(string) error {
		return errors.New("injected already-listed syncDir failure")
	})
	_, errExisting := psNew.IngestPack(ctx, bytes.NewReader(written.PackBytes), objpack.PackPublishOptions{})
	var ouExisting *object.OutcomeUnknownError
	if !errors.Is(errExisting, object.ErrOutcomeUnknown) || !errors.As(errExisting, &ouExisting) || ouExisting.RenameCompleted {
		t.Fatalf("already-listed pack IngestPack sync failure = %+v (%v), want OutcomeUnknownError{RenameCompleted: false}", ouExisting, errExisting)
	}
}

type panicOnObjectReader struct {
	format object.Format
}

func (r panicOnObjectReader) Format() object.Format { return r.format }
func (r panicOnObjectReader) Object(context.Context, object.ID) (object.Object, error) {
	panic("unexpected Object read on closed destination store")
}

type countingSeekablePackReader struct {
	*bytes.Reader
	reads int
}

func (r *countingSeekablePackReader) Read(p []byte) (int, error) {
	r.reads++
	return r.Reader.Read(p)
}

type failingObjPackReader struct {
	prefix []byte
	err    error
}

func (r *failingObjPackReader) Read(p []byte) (int, error) {
	if len(r.prefix) > 0 {
		n := copy(p, r.prefix)
		r.prefix = r.prefix[n:]
		return n, nil
	}
	return 0, r.err
}

func TestWriteAndPublishPackMaxPackSizeDedupMaxObjectsAndStreamErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	ps, err := objpack.Open(ctx, t.TempDir(), object.SHA1, objpack.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ps.Close() }()

	b1, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("dedup-max-objects-blob\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.Persist(ctx, b1); err != nil {
		t.Fatal(err)
	}

	// Single-pack WriteAndPublishPackWithOptions rejects MaxPackSize > 0 with ErrInvalidOptions.
	splitWOpts := pack.DefaultWriteOptions()
	splitWOpts.MaxPackSize = 4096
	if _, err := ps.WriteAndPublishPackWithOptions(ctx, ps, []object.ID{b1.ID()}, splitWOpts, objpack.DefaultPackPublishOptions()); !errors.Is(err, pack.ErrInvalidOptions) {
		t.Fatalf("WriteAndPublishPackWithOptions(MaxPackSize > 0) = %v, want ErrInvalidOptions", err)
	}

	// Duplicate IDs [b1, b1] deduplicate to 1 object and therefore succeed when MaxObjects == 1.
	pubOpts := objpack.DefaultPackPublishOptions()
	pubOpts.MaxObjects = 1
	pf, err := ps.WriteAndPublishPackWithOptions(ctx, ps, []object.ID{b1.ID(), b1.ID()}, pack.DefaultWriteOptions(), pubOpts)
	if err != nil || pf.Count() != 1 {
		t.Fatalf("WriteAndPublishPackWithOptions([b1, b1], MaxObjects=1) = (%v, %v), want 1-object pack", pf, err)
	}

	// Raw I/O errors during IngestPack and PublishIndexedPackStream classify as ErrStorageFailure (not ErrInvalid).
	written, err := pack.Write(ctx, ps, []object.ID{b1.ID()}, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	ioBoom := errors.New("stream disk failure")
	var sfErr *object.StorageFailureError
	_, err = ps.IngestPack(ctx, &failingObjPackReader{
		prefix: written.PackBytes[:pack.HeaderSize],
		err:    ioBoom,
	}, objpack.DefaultPackPublishOptions())
	if !errors.Is(err, object.ErrStorageFailure) || !errors.As(err, &sfErr) || !errors.Is(sfErr.Cause, ioBoom) || errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("IngestPack(raw I/O error) = %v, want StorageFailureError with Cause=ioBoom", err)
	}

	idx := []pack.IndexEntry{{
		ID:       written.Entries[0].ID,
		Offset:   written.Entries[0].Offset,
		CRC32:    written.Entries[0].CRC32,
		HasCRC32: true,
	}}
	sfErr = nil
	_, err = ps.PublishIndexedPackStream(ctx, &failingObjPackReader{
		prefix: written.PackBytes[:pack.HeaderSize],
		err:    ioBoom,
	}, idx, written.PackChecksum, objpack.DefaultPackPublishOptions())
	if !errors.Is(err, object.ErrStorageFailure) || !errors.As(err, &sfErr) || !errors.Is(sfErr.Cause, ioBoom) || errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("PublishIndexedPackStream(raw I/O error) = %v, want StorageFailureError with Cause=ioBoom", err)
	}

	// Validator-wrapped seekable PublishPackStream uses buffered reads (never 1-byte reads per pack byte).
	bigBlob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(bytes.Repeat([]byte("buffered-stream-publish\n"), 200)))
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.Persist(ctx, bigBlob); err != nil {
		t.Fatal(err)
	}
	bigWritten, err := pack.Write(ctx, ps, []object.ID{bigBlob.ID()}, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	bigIdx := []pack.IndexEntry{{
		ID:       bigWritten.Entries[0].ID,
		Offset:   bigWritten.Entries[0].Offset,
		CRC32:    bigWritten.Entries[0].CRC32,
		HasCRC32: true,
	}}
	psFresh, err := objpack.Open(ctx, t.TempDir(), object.SHA1, objpack.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	wrappedFresh := object.WrapValidator(psFresh, object.ValidatorFunc(func(context.Context, object.Object) error { return nil }))
	spub, ok := object.UnwrapAs[pack.PackStreamPublisher](wrappedFresh)
	if !ok {
		t.Fatal("expected PackStreamPublisher on WrapValidator(objpack.Store)")
	}
	counted := &countingSeekablePackReader{Reader: bytes.NewReader(bigWritten.PackBytes)}
	if _, err := spub.PublishPackStream(ctx, counted, bigIdx, bigWritten.PackChecksum, pack.DefaultPublishOptions()); err != nil {
		t.Fatalf("wrapped PublishPackStream: %v", err)
	}
	if counted.reads > 12 {
		t.Fatalf("expected buffered reads on seekable PublishPackStream, got %d Read calls for %d-byte pack", counted.reads, len(bigWritten.PackBytes))
	}

	// Closed store fails fast in WriteAndPublishPackWithOptions and WriteSplitPacks before touching src.
	if err := psFresh.Close(); err != nil {
		t.Fatal(err)
	}
	panicSrc := panicOnObjectReader{format: object.SHA1}
	if _, err := psFresh.WriteAndPublishPackWithOptions(ctx, panicSrc, []object.ID{b1.ID()}, pack.DefaultWriteOptions(), objpack.DefaultPackPublishOptions()); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("closed WriteAndPublishPackWithOptions = %v, want ErrStorageFailure", err)
	}
	if _, err := psFresh.WriteSplitPacks(ctx, panicSrc, []object.ID{b1.ID()}, pack.DefaultWriteOptions(), repack.PackPublishSpec{}); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("closed WriteSplitPacks = %v, want ErrStorageFailure", err)
	}
}

type faultPackTree struct {
	filetree.Tree
	cancelOnReadDir bool
	cancel          func()
	failRemove      bool
}

func (t *faultPackTree) ReadDir(ctx context.Context, rel string) ([]filetree.EntryInfo, error) {
	if t.cancelOnReadDir && t.cancel != nil {
		t.cancel()
	}
	return t.Tree.ReadDir(ctx, rel)
}

func (t *faultPackTree) Remove(ctx context.Context, rel string) error {
	if t.failRemove {
		return &filetree.StorageFailureError{Path: rel, Op: "remove", Err: os.ErrPermission}
	}
	return t.Tree.Remove(ctx, rel)
}

func TestPackTreeDuplicateSidecarPreservationClosedGuardsAndMidFlightCancel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("dup-tree-pack-blob")))
	tree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{
		mustNewPackTestEntry(t, "f.txt", object.ModeRegular, b1),
	})
	ident := object.Identity{Name: "T", Email: "t@e.com", When: object.RecordedTime{Seconds: 1700000000}}
	commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("msg\n"),
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. OpenTree re-publishing an already-listed pack with unset options preserves .keep, .promisor, .mtimes, and .bitmap!
	mem := filetree.NewMem(filetree.MemOptions{})
	stTree, err := objpack.OpenTree(ctx, mem, object.SHA1, objpack.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stTree.Close() }()
	if err := stTree.Persist(ctx, b1, tree, commit); err != nil {
		t.Fatal(err)
	}
	// Republish all 3 objects into one pack with Keep, Promisor, CruftMtimes, and Bitmap!
	ids := []object.ID{b1.ID(), tree.ID(), commit.ID()}
	pubOpts := objpack.DefaultPackPublishOptions()
	pubOpts.Keep = true
	pubOpts.KeepReason = "pinned"
	pubOpts.Promisor = true
	pubOpts.CruftMtimes = map[object.ID]uint32{
		b1.ID():     1700000100,
		tree.ID():   1700000100,
		commit.ID(): 1700000100,
	}
	pf1, err := stTree.WriteAndPublishPackWithOptions(ctx, stTree, ids, pack.DefaultWriteOptions(), pubOpts)
	if err != nil {
		t.Fatalf("first WriteAndPublishPackWithOptions: %v", err)
	}
	stem := pf1.Name()
	if _, err := stTree.WritePackBitmap(ctx, stTree, stem, objpack.DefaultBitmapWriteOptions()); err != nil {
		t.Fatalf("WritePackBitmap on OpenTree: %v", err)
	}

	// Re-publish the exact same pack with default unset options (Keep=false, Promisor=false, CruftMtimes=nil).
	pf2, err := stTree.WriteAndPublishPackWithOptions(ctx, stTree, ids, pack.DefaultWriteOptions(), objpack.DefaultPackPublishOptions())
	if err != nil {
		t.Fatalf("duplicate WriteAndPublishPackWithOptions: %v", err)
	}
	if !pf2.Keep() || !pf2.Promisor() || !pf2.Cruft() {
		t.Fatalf("duplicate publish lost sidecars: Keep=%v Promisor=%v Cruft=%v, want true/true/true", pf2.Keep(), pf2.Promisor(), pf2.Cruft())
	}
	for _, ext := range []string{".keep", ".promisor", ".mtimes", ".bitmap"} {
		if _, err := mem.Lstat(ctx, stem+ext); err != nil {
			t.Fatalf("expected %s preserved on duplicate OpenTree publish, Lstat = %v", stem+ext, err)
		}
	}

	// 2. Closed Store rejects OpenPackBitmap, WritePackBitmap, VerifyPackBitmap, VerifyAllBitmaps,
	// ExportPacks, VerifyPhysicalWithOptions, and IsPromisorObject with ErrStorageFailure wrapping fs.ErrClosed!
	closedDir := filepath.Join(t.TempDir(), "pack")
	stClosed, err := objpack.Open(ctx, closedDir, object.SHA1, objpack.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := stClosed.Close(); err != nil {
		t.Fatal(err)
	}
	assertClosedErr := func(name string, got error) {
		t.Helper()
		if !errors.Is(got, object.ErrStorageFailure) || !errors.Is(got, fs.ErrClosed) {
			t.Fatalf("closed %s = %v, want ErrStorageFailure wrapping fs.ErrClosed", name, got)
		}
	}
	_, err = stClosed.OpenPackBitmap(ctx, stem, objpack.BitmapOpenOptions{})
	assertClosedErr("OpenPackBitmap", err)
	_, err = stClosed.WritePackBitmap(ctx, stTree, stem, objpack.BitmapWriteOptions{})
	assertClosedErr("WritePackBitmap", err)
	_, err = stClosed.VerifyPackBitmap(ctx, stem, nil, objpack.BitmapVerifyOptions{})
	assertClosedErr("VerifyPackBitmap", err)
	_, err = stClosed.VerifyAllBitmaps(ctx, nil, objpack.BitmapVerifyOptions{})
	assertClosedErr("VerifyAllBitmaps", err)
	_, err = stClosed.ExportPacks(ctx, stTree, repack.PackExportSpec{DestPrefix: filepath.Join(t.TempDir(), "exp")})
	assertClosedErr("ExportPacks", err)
	_, err = stClosed.VerifyPhysicalWithOptions(ctx, object.VerifyOptions{})
	assertClosedErr("VerifyPhysicalWithOptions", err)
	_, err = stClosed.IsPromisorObject(ctx, b1.ID())
	assertClosedErr("IsPromisorObject", err)

	// 3. DeleteUnlistedPack propagates Remove errors, and mid-flight ctx cancellation omits ErrStorageFailure!
	unlistedMem := filetree.NewMem(filetree.MemOptions{})
	_ = unlistedMem.PublishFile(ctx, "pack-1111111111111111111111111111111111111111.pack", []byte("x"), filetree.WriteOptions{ReadOnly: true})
	fpt := &faultPackTree{Tree: unlistedMem, failRemove: true}
	stFault, err := objpack.OpenTree(ctx, fpt, object.SHA1, objpack.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stFault.Close() }()
	if err := stFault.DeleteUnlistedPack(ctx, "pack-1111111111111111111111111111111111111111"); !errors.Is(err, object.ErrStorageFailure) || errors.Is(err, filetree.ErrStorageFailure) {
		t.Fatalf("DeleteUnlistedPack with Remove error = %v, want ErrStorageFailure without filetree.ErrStorageFailure", err)
	}
	// Publishing an unlisted pack when stale sidecar removal fails aborts before installing .idx!
	_ = unlistedMem.PublishFile(ctx, stem+".keep", []byte("stale\n"), filetree.WriteOptions{})
	if _, err := stFault.WriteAndPublishPackWithOptions(ctx, stTree, ids, pack.DefaultWriteOptions(), objpack.DefaultPackPublishOptions()); !errors.Is(err, object.ErrStorageFailure) || errors.Is(err, filetree.ErrStorageFailure) {
		t.Fatalf("WriteAndPublishPackWithOptions with failing stale sidecar Remove = %v, want ErrStorageFailure without filetree.ErrStorageFailure", err)
	}
	if _, err := unlistedMem.Lstat(ctx, stem+".idx"); !errors.Is(err, filetree.ErrNoEntry) {
		t.Fatalf("unlisted pack .idx installed despite stale sidecar Remove failure: %v", err)
	}

	cctx, cancel := context.WithCancel(ctx)
	fpt.failRemove = false
	fpt.cancelOnReadDir = true
	fpt.cancel = cancel
	if err := stFault.Rescan(cctx); !errors.Is(err, context.Canceled) || errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("Rescan mid-flight cancel = %v, want context.Canceled without ErrStorageFailure", err)
	}
}

func mustNewPackTestEntry(t testing.TB, name string, mode object.Mode, obj object.Object) object.Entry {
	t.Helper()
	ent, err := object.NewEntry(name, mode, obj)
	if err != nil {
		t.Fatal(err)
	}
	return ent
}
