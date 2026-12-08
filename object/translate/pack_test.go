package translate

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"pgregory.net/rapid"
)

type fakePackPublisherStore struct {
	*fakeMemStore
	publishedPacks [][]byte
	publishedIdxs  [][]pack.IndexEntry
	publishErr     error
}

func (s *fakePackPublisherStore) PublishPack(
	ctx context.Context,
	packBytes []byte,
	idxEntries []pack.IndexEntry,
	_ object.ID,
	_ pack.PublishOptions,
) (string, error) {
	if s.publishErr != nil {
		return "", s.publishErr
	}
	if _, err := pack.Ingest(ctx, s.Format(), bytes.NewReader(packBytes), pack.IngestOptions{
		Store: s.fakeMemStore,
	}); err != nil {
		return "", err
	}
	s.publishedPacks = append(s.publishedPacks, bytes.Clone(packBytes))
	s.publishedIdxs = append(s.publishedIdxs, slices.Clone(idxEntries))
	return "pack-inmem-test", nil
}

func (s *fakePackPublisherStore) PublishPackStream(
	ctx context.Context,
	r io.Reader,
	idxEntries []pack.IndexEntry,
	checksum object.ID,
	opts pack.PublishOptions,
) (string, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return "", err
	}
	return s.PublishPack(ctx, raw, idxEntries, checksum, opts)
}

func TestIngestTranslatedPackPublisherFallbackAndInterception(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	defOpts := DefaultPackIngestOptions()
	if defOpts.Publish.MaxObjects == 0 || defOpts.Publish.Promisor || defOpts.Publish.Keep || defOpts.Publish.WriteReverseIndex {
		t.Fatalf("unexpected DefaultPackIngestOptions: %+v", defOpts)
	}

	src := newFakeMemStore(object.SHA1)
	blobBase, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("shared base line 0123456789abcdef\nbase tail\n"))
	if err != nil {
		t.Fatalf("NewBlob base: %v", err)
	}
	blobDelta, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("shared base line 0123456789abcdef\ndelta tail\n"))
	if err != nil {
		t.Fatalf("NewBlob delta: %v", err)
	}
	entry, err := object.NewEntry("file.txt", object.ModeRegular, blobDelta)
	if err != nil {
		t.Fatalf("NewEntry: %v", err)
	}
	tree, err := object.NewTree(ctx, object.SHA1, []object.Entry{entry})
	if err != nil {
		t.Fatalf("NewTree: %v", err)
	}
	commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    testIdent(),
		Committer: testIdent(),
		Message:   object.NewStringContent("pack translation test\n"),
	})
	if err != nil {
		t.Fatalf("NewCommit: %v", err)
	}
	if err := src.Persist(ctx, blobBase, blobDelta, tree, commit); err != nil {
		t.Fatalf("src.Persist: %v", err)
	}

	// Build a thin pack containing blobDelta + tree + commit with external base blobBase.
	thinOpts := pack.DefaultWriteOptions()
	thinOpts.AllowThin = true
	thinOpts.ReceiverHasIDs = []object.ID{blobBase.ID()}
	thinPack, err := pack.Write(ctx, src, []object.ID{blobDelta.ID(), tree.ID(), commit.ID()}, thinOpts)
	if err != nil {
		t.Fatalf("pack.Write(thin): %v", err)
	}

	// 1. IndexedPackPublisher store with pre-held external base (not yet in MappingTable).
	pubStore := &fakePackPublisherStore{fakeMemStore: newFakeMemStore(object.SHA1)}
	if err := pubStore.Persist(ctx, blobBase); err != nil {
		t.Fatalf("pubStore.Persist(blobBase): %v", err)
	}
	tsPub, err := OpenTranslatingStore(ctx, pubStore, OpenOptions{})
	if err != nil {
		t.Fatalf("OpenTranslatingStore(pubStore): %v", err)
	}

	// Promisor flag and PromisorRefs are refused before publishing.
	if _, err := IngestPack(ctx, tsPub, bytes.NewReader(thinPack.PackBytes), PackIngestOptions{
		Publish: pack.PublishOptions{Promisor: true},
	}); !errors.Is(err, ErrTranslationUnavailable) {
		t.Fatalf("Promisor=true err = %v, want ErrTranslationUnavailable", err)
	}
	if _, err := IngestPack(ctx, tsPub, bytes.NewReader(thinPack.PackBytes), PackIngestOptions{
		Publish: pack.PublishOptions{
			PromisorRefs: []promisor.Ref{{ID: commit.ID(), RefName: "refs/heads/main"}},
		},
	}); !errors.Is(err, ErrTranslationUnavailable) {
		t.Fatalf("PromisorRefs err = %v, want ErrTranslationUnavailable", err)
	}
	if len(pubStore.publishedPacks) != 0 {
		t.Fatalf("refused promisor pack must not publish")
	}

	// MaxObjects overflow refuses before mutating store or table.
	if _, err := IngestPack(ctx, tsPub, bytes.NewReader(thinPack.PackBytes), PackIngestOptions{
		Ingest:  pack.IngestOptions{AllowThin: true},
		Publish: pack.PublishOptions{MaxObjects: 1},
	}); !errors.Is(err, pack.ErrWritingOverflow) {
		t.Fatalf("MaxObjects=1 err = %v, want ErrWritingOverflow", err)
	}

	// Thin pack ingestion fixes thin pack, derives all 4 pairs (including external base), and publishes.
	res, err := IngestPack(ctx, tsPub, bytes.NewReader(thinPack.PackBytes), PackIngestOptions{
		Ingest: pack.IngestOptions{AllowThin: true},
	})
	if err != nil || res.PackName != "pack-inmem-test" || len(pubStore.publishedPacks) != 1 {
		t.Fatalf("IngestPack(thin) = (%+v, %v)", res, err)
	}
	compatCommitID, err := tsPub.MapID(ctx, commit.ID(), object.SHA256)
	if err != nil {
		t.Fatalf("MapID(commit): %v", err)
	}
	compatCommit, err := tsPub.Commit(ctx, compatCommitID)
	if err != nil {
		t.Fatalf("tsPub.Commit(compat): %v", err)
	}
	compatTree, err := compatCommit.Tree(ctx)
	if err != nil {
		t.Fatalf("compatCommit.Tree: %v", err)
	}
	entries, err := compatTree.Entries(ctx)
	if err != nil || len(entries) != 1 {
		t.Fatalf("compatTree.Entries = (%v, %v)", entries, err)
	}

	// 2. Direct UnwrapAs[pack.IndexedPackPublisher] on TranslatingStore translates objects and refuses promisor;
	// on TranslatingReader it refuses write with ErrCapabilityUnavailable.
	pub2 := &fakePackPublisherStore{fakeMemStore: newFakeMemStore(object.SHA1)}
	tsPub2, err := OpenTranslatingStore(ctx, pub2, OpenOptions{})
	if err != nil {
		t.Fatalf("OpenTranslatingStore(pub2): %v", err)
	}
	interceptedPub, ok := object.UnwrapAs[pack.IndexedPackPublisher](tsPub2)
	if !ok {
		t.Fatalf("expected UnwrapAs[pack.IndexedPackPublisher](tsPub2) == true")
	}
	fullPack, err := pack.Write(ctx, src, []object.ID{blobBase.ID()}, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("pack.Write(full): %v", err)
	}
	if _, err := interceptedPub.PublishPack(ctx, fullPack.PackBytes, nil, fullPack.PackChecksum, pack.PublishOptions{
		Promisor: true,
	}); !errors.Is(err, ErrTranslationUnavailable) {
		t.Fatalf("intercepted PublishPack(Promisor) = %v, want ErrTranslationUnavailable", err)
	}
	idx := []pack.IndexEntry{{
		ID:       fullPack.Entries[0].ID,
		Offset:   fullPack.Entries[0].Offset,
		CRC32:    fullPack.Entries[0].CRC32,
		HasCRC32: true,
	}}
	if name, err := interceptedPub.PublishPack(ctx, fullPack.PackBytes, idx, fullPack.PackChecksum, pack.PublishOptions{}); err != nil || name != "pack-inmem-test" {
		t.Fatalf("intercepted PublishPack = (%q, %v)", name, err)
	}
	if _, err := tsPub2.MapID(ctx, blobBase.ID(), object.SHA256); err != nil {
		t.Fatalf("expected intercepted PublishPack to record translation mapping, got %v", err)
	}

	roPub, ok := object.UnwrapAs[pack.IndexedPackPublisher](tsPub2.TranslatingReader)
	if !ok {
		t.Fatalf("expected TranslatingReader to intercept IndexedPackPublisher")
	}
	if _, err := roPub.PublishPack(ctx, fullPack.PackBytes, idx, fullPack.PackChecksum, pack.PublishOptions{}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("read-only PublishPack = %v, want ErrCapabilityUnavailable", err)
	}
	roStreamPub, ok := object.UnwrapAs[pack.PackStreamPublisher](tsPub2.TranslatingReader)
	if !ok {
		t.Fatalf("expected TranslatingReader to intercept PackStreamPublisher")
	}
	if _, err := roStreamPub.PublishPackStream(ctx, bytes.NewReader(fullPack.PackBytes), idx, fullPack.PackChecksum, pack.PublishOptions{}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("read-only PublishPackStream = %v, want ErrCapabilityUnavailable", err)
	}
	if _, ok, err := pack.ResolveChunkSource(ctx, tsPub2); err != nil || ok {
		t.Fatalf("expected TranslatingStore to block ResolveChunkSource, got ok=%v err=%v", ok, err)
	}
	streamPub2, ok := object.UnwrapAs[pack.PackStreamPublisher](tsPub2)
	if !ok {
		t.Fatalf("expected TranslatingStore to expose PackStreamPublisher")
	}
	fullPack2, err := pack.Write(ctx, src, []object.ID{blobDelta.ID()}, pack.WriteOptions{})
	if err != nil {
		t.Fatalf("pack.Write(fullPack2): %v", err)
	}
	idx2 := []pack.IndexEntry{{ID: fullPack2.Entries[0].ID, Offset: fullPack2.Entries[0].Offset, CRC32: fullPack2.Entries[0].CRC32, HasCRC32: true}}
	if name, err := streamPub2.PublishPackStream(ctx, bytes.NewReader(fullPack2.PackBytes), idx2, fullPack2.PackChecksum, pack.DefaultPublishOptions()); err != nil || name != "pack-inmem-test" {
		t.Fatalf("intercepted PublishPackStream = (%q, %v)", name, err)
	}
	if _, err := tsPub2.MapID(ctx, blobDelta.ID(), object.SHA256); err != nil {
		t.Fatalf("expected PublishPackStream to record translation mapping, got %v", err)
	}

	// 3. Plain store without IndexedPackPublisher falls back to Persist.
	plain := newPlainFakeStore(object.SHA1)
	tsPlain, err := OpenTranslatingStore(ctx, plain, OpenOptions{})
	if err != nil {
		t.Fatalf("OpenTranslatingStore(plain): %v", err)
	}
	plainRes, err := IngestPack(ctx, tsPlain, bytes.NewReader(fullPack.PackBytes), PackIngestOptions{})
	if err != nil || plainRes.PackName != "" {
		t.Fatalf("IngestPack(plain) = (%+v, %v), want empty PackName", plainRes, err)
	}
	if _, err := tsPlain.MapID(ctx, blobBase.ID(), object.SHA256); err != nil {
		t.Fatalf("tsPlain.MapID: %v", err)
	}

	// 4. Regression: intercepted IndexedPackPublisher enforces MaxObjects, packChecksum, and self-contained pack/index integrity BEFORE writing MappingTable.
	freshPubStore := &fakePackPublisherStore{fakeMemStore: newFakeMemStore(object.SHA1)}
	tsFresh, err := OpenTranslatingStore(ctx, freshPubStore, OpenOptions{})
	if err != nil {
		t.Fatalf("OpenTranslatingStore: %v", err)
	}
	interceptedPub2, ok := object.UnwrapAs[pack.IndexedPackPublisher](tsFresh)
	if !ok {
		t.Fatal("expected UnwrapAs[pack.IndexedPackPublisher](tsFresh) == true")
	}
	twoObjPack, err := pack.Write(ctx, src, []object.ID{blobBase.ID(), blobDelta.ID()}, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("pack.Write(twoObj): %v", err)
	}
	var twoIdx []pack.IndexEntry
	for _, e := range twoObjPack.Entries {
		twoIdx = append(twoIdx, pack.IndexEntry{ID: e.ID, Offset: e.Offset, CRC32: e.CRC32, HasCRC32: true})
	}
	if _, err := interceptedPub2.PublishPack(ctx, twoObjPack.PackBytes, twoIdx, twoObjPack.PackChecksum, pack.PublishOptions{MaxObjects: 1}); !errors.Is(err, pack.ErrWritingOverflow) {
		t.Fatalf("PublishPack(MaxObjects=1) = %v, want ErrWritingOverflow", err)
	}
	if _, err := tsFresh.MapID(ctx, blobBase.ID(), object.SHA256); !errors.Is(err, ErrUnmappedID) {
		t.Fatalf("expected MappingTable untouched after MaxObjects rejection, got %v", err)
	}
	if _, err := interceptedPub2.PublishPack(ctx, twoObjPack.PackBytes, twoIdx, object.ID{}, pack.PublishOptions{}); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("PublishPack(unset checksum) = %v, want ErrInvalidID", err)
	}
	if _, err := interceptedPub2.PublishPack(ctx, twoObjPack.PackBytes, nil, twoObjPack.PackChecksum, pack.PublishOptions{}); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("PublishPack(nil idxEntries) = %v, want ErrInvalid", err)
	}
	badChecksum, _ := object.ParseID(object.SHA1, "ffffffffffffffffffffffffffffffffffffffff")
	if _, err := interceptedPub2.PublishPack(ctx, twoObjPack.PackBytes, twoIdx, badChecksum, pack.PublishOptions{}); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("PublishPack(badChecksum) = %v, want ErrInvalid", err)
	}
	if _, err := tsFresh.MapID(ctx, blobBase.ID(), object.SHA256); !errors.Is(err, ErrUnmappedID) {
		t.Fatalf("expected MappingTable untouched after badChecksum rejection, got %v", err)
	}
	// Direct IndexedPackPublisher refuses non-self-contained thin packs with ErrBaseRefused.
	if err := freshPubStore.Persist(ctx, blobBase); err != nil {
		t.Fatal(err)
	}
	var thinIdx []pack.IndexEntry
	for _, e := range thinPack.Entries {
		thinIdx = append(thinIdx, pack.IndexEntry{ID: e.ID, Offset: e.Offset, CRC32: e.CRC32, HasCRC32: true})
	}
	if _, err := interceptedPub2.PublishPack(ctx, thinPack.PackBytes, thinIdx, thinPack.PackChecksum, pack.PublishOptions{}); !errors.Is(err, pack.ErrBaseRefused) {
		t.Fatalf("interceptedPub2.PublishPack(thinPack) = %v, want ErrBaseRefused", err)
	}
}

func TestTranslatingStoreValidatorGuardPreventsTablePollution(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rejectBad := object.ValidatorFunc(func(vCtx context.Context, obj object.Object) error {
		raw, err := object.ReadAll(vCtx, obj)
		if err != nil {
			return err
		}
		if strings.Contains(string(raw), "REJECT_ME") {
			return &object.InvalidObjectError{ID: obj.ID(), Field: "payload"}
		}
		return nil
	})

	base := &fakePackPublisherStore{fakeMemStore: newFakeMemStore(object.SHA1)}
	guardedBase := object.WrapValidator(base, rejectBad)
	ts, err := OpenTranslatingStore(ctx, guardedBase, OpenOptions{})
	if err != nil {
		t.Fatalf("OpenTranslatingStore: %v", err)
	}

	badBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("payload REJECT_ME\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := ts.Persist(ctx, badBlob); !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("ts.Persist(badBlob) = %v, want ErrInvalidObject", err)
	}
	if _, err := ts.MapID(ctx, badBlob.ID(), object.SHA256); !errors.Is(err, ErrUnmappedID) {
		t.Fatalf("MappingTable was polluted by rejected Persist object: %v", err)
	}

	ss, ok := object.UnwrapAs[shallow.Store](ts)
	if !ok {
		t.Fatal("expected UnwrapAs[shallow.Store](ts)")
	}
	if _, err := ss.ChangeShallow(ctx, shallow.ChangeOptions{Objects: []object.Object{badBlob}}); !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("ChangeShallow(badBlob) = %v, want ErrInvalidObject", err)
	}
	if _, err := ts.MapID(ctx, badBlob.ID(), object.SHA256); !errors.Is(err, ErrUnmappedID) {
		t.Fatalf("MappingTable was polluted by rejected ChangeShallow object: %v", err)
	}

	stage := newFakeMemStore(object.SHA1)
	_ = stage.Persist(ctx, badBlob)
	badPack, err := pack.Write(ctx, stage, []object.ID{badBlob.ID()}, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := IngestPack(ctx, ts, bytes.NewReader(badPack.PackBytes), DefaultPackIngestOptions()); !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("IngestPack(badPack) = %v, want ErrInvalidObject", err)
	}
	if _, err := ts.MapID(ctx, badBlob.ID(), object.SHA256); !errors.Is(err, ErrUnmappedID) {
		t.Fatalf("MappingTable was polluted by rejected IngestPack object: %v", err)
	}

	// Historical unmapped policy-violating object already present in raw base BEFORE WrapValidator
	// must NOT pollute MappingTable for co-bundled goodBlob during PublishPack or IngestPack!
	preHeldRaw := &fakePackPublisherStore{fakeMemStore: newFakeMemStore(object.SHA1)}
	_ = preHeldRaw.Persist(ctx, badBlob)
	tsPreHeld, err := OpenTranslatingStore(ctx, object.WrapValidator(preHeldRaw, rejectBad), OpenOptions{})
	if err != nil {
		t.Fatalf("OpenTranslatingStore(preHeld): %v", err)
	}
	goodBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("good payload\n"))
	if err != nil {
		t.Fatal(err)
	}
	_ = stage.Persist(ctx, goodBlob)
	mixedPack, err := pack.Write(ctx, stage, []object.ID{badBlob.ID(), goodBlob.ID()}, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	mixedIdx := make([]pack.IndexEntry, len(mixedPack.Entries))
	for i, e := range mixedPack.Entries {
		mixedIdx[i] = pack.IndexEntry{ID: e.ID, Offset: e.Offset, CRC32: e.CRC32, HasCRC32: true}
	}
	preHeldPub, ok := object.UnwrapAs[pack.IndexedPackPublisher](tsPreHeld)
	if !ok {
		t.Fatal("expected IndexedPackPublisher on tsPreHeld")
	}
	if _, err := preHeldPub.PublishPack(ctx, mixedPack.PackBytes, mixedIdx, mixedPack.PackChecksum, pack.DefaultPublishOptions()); !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("PublishPack(pre-held badBlob + goodBlob) = %v, want ErrInvalidObject", err)
	}
	if _, err := tsPreHeld.MapID(ctx, goodBlob.ID(), object.SHA256); !errors.Is(err, ErrUnmappedID) {
		t.Fatalf("PublishPack polluted MappingTable with goodBlob on rejected mixed pack: %v", err)
	}
	if _, err := IngestPack(ctx, tsPreHeld, bytes.NewReader(mixedPack.PackBytes), DefaultPackIngestOptions()); !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("IngestPack(pre-held badBlob + goodBlob) = %v, want ErrInvalidObject", err)
	}
	if _, err := tsPreHeld.MapID(ctx, goodBlob.ID(), object.SHA256); !errors.Is(err, ErrUnmappedID) {
		t.Fatalf("IngestPack polluted MappingTable with goodBlob on rejected mixed pack: %v", err)
	}
}

func TestIngestTranslatedPackRapidProperties(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		storageFmt := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "storageFmt")
		compatFmt, _ := OppositeFormat(storageFmt)
		usePublisher := rapid.Bool().Draw(rt, "usePublisher")
		payload := rapid.SliceOfBytesMatching(".*").Draw(rt, "payload")

		src := newFakeMemStore(storageFmt)
		blob, err := object.NewBlob(ctx, storageFmt, object.NewBytesContent(payload))
		if err != nil {
			rt.Fatalf("NewBlob: %v", err)
		}
		if err := src.Persist(ctx, blob); err != nil {
			rt.Fatalf("src.Persist: %v", err)
		}
		written, err := pack.Write(ctx, src, []object.ID{blob.ID()}, pack.DefaultWriteOptions())
		if err != nil {
			rt.Fatalf("pack.Write: %v", err)
		}

		var dst object.Store = newPlainFakeStore(storageFmt)
		if usePublisher {
			dst = &fakePackPublisherStore{fakeMemStore: newFakeMemStore(storageFmt)}
		}
		ts, err := OpenTranslatingStore(ctx, dst, OpenOptions{})
		if err != nil {
			rt.Fatalf("OpenTranslatingStore: %v", err)
		}
		res, err := IngestPack(ctx, ts, bytes.NewReader(written.PackBytes), PackIngestOptions{})
		if err != nil {
			rt.Fatalf("IngestPack: %v", err)
		}
		if usePublisher && res.PackName == "" {
			rt.Fatalf("expected non-empty PackName from publisher store")
		}
		if !usePublisher && res.PackName != "" {
			rt.Fatalf("expected empty PackName on plain store, got %q", res.PackName)
		}
		compatID, err := ts.MapID(ctx, blob.ID(), compatFmt)
		if err != nil {
			rt.Fatalf("MapID: %v", err)
		}
		compatObj, err := ts.Object(ctx, compatID)
		if err != nil {
			rt.Fatalf("Object(compatID): %v", err)
		}
		got, err := object.ReadAll(ctx, compatObj)
		if err != nil || !bytes.Equal(got, payload) {
			rt.Fatalf("ReadAll(compatID) mismatch: err=%v", err)
		}
	})
}

type failingTranslateReader struct {
	prefix []byte
	err    error
}

func (r *failingTranslateReader) Read(p []byte) (int, error) {
	if len(r.prefix) > 0 {
		n := copy(p, r.prefix)
		r.prefix = r.prefix[n:]
		return n, nil
	}
	if r.err != nil {
		return 0, r.err
	}
	return 0, io.EOF
}

type failingSeekableTranslateReader struct {
	failingTranslateReader
	seekErr error
}

func (r *failingSeekableTranslateReader) Seek(_ int64, whence int) (int64, error) {
	if whence == io.SeekStart && r.seekErr != nil {
		return 0, r.seekErr
	}
	return 0, nil
}

func TestPublishPackStreamAndIngestPackClassifyReaderErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	src := newFakeMemStore(object.SHA1)
	b, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("translate stream error\n"))
	if err != nil {
		t.Fatal(err)
	}
	_ = src.Persist(ctx, b)
	written, err := pack.Write(ctx, src, []object.ID{b.ID()}, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	idx := []pack.IndexEntry{{
		ID:       written.Entries[0].ID,
		Offset:   written.Entries[0].Offset,
		CRC32:    written.Entries[0].CRC32,
		HasCRC32: true,
	}}

	dst := &fakePackPublisherStore{fakeMemStore: newFakeMemStore(object.SHA1)}
	ts, err := OpenTranslatingStore(ctx, dst, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	spub, ok := object.UnwrapAs[pack.PackStreamPublisher](ts)
	if !ok {
		t.Fatal("expected PackStreamPublisher on TranslatingStore")
	}

	// Cancellation stays context.Canceled.
	_, err = spub.PublishPackStream(ctx, &failingTranslateReader{
		prefix: written.PackBytes[:pack.HeaderSize],
		err:    context.Canceled,
	}, idx, written.PackChecksum, pack.DefaultPublishOptions())
	if !errors.Is(err, context.Canceled) || errors.Is(err, object.ErrStorageFailure) || errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("PublishPackStream(context.Canceled) = %v, want plain context.Canceled", err)
	}

	// Raw I/O errors on non-seekable and seekable streams classify as StorageFailureError.
	ioBoom := errors.New("socket read error")
	var sfErr *object.StorageFailureError
	_, err = spub.PublishPackStream(ctx, &failingTranslateReader{
		prefix: written.PackBytes[:pack.HeaderSize],
		err:    ioBoom,
	}, idx, written.PackChecksum, pack.DefaultPublishOptions())
	if !errors.Is(err, object.ErrStorageFailure) || !errors.As(err, &sfErr) || !errors.Is(sfErr.Cause, ioBoom) || errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("PublishPackStream(non-seekable I/O) = %v, want StorageFailureError", err)
	}
	sfErr = nil
	_, err = spub.PublishPackStream(ctx, &failingSeekableTranslateReader{
		failingTranslateReader: failingTranslateReader{
			prefix: written.PackBytes[:pack.HeaderSize],
			err:    ioBoom,
		},
	}, idx, written.PackChecksum, pack.DefaultPublishOptions())
	if !errors.Is(err, object.ErrStorageFailure) || !errors.As(err, &sfErr) || !errors.Is(sfErr.Cause, ioBoom) || errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("PublishPackStream(seekable I/O) = %v, want StorageFailureError", err)
	}
	sfErr = nil
	seekBoom := errors.New("seek io error")
	_, err = spub.PublishPackStream(ctx, &failingSeekableTranslateReader{
		failingTranslateReader: failingTranslateReader{
			prefix: bytes.Clone(written.PackBytes),
		},
		seekErr: seekBoom,
	}, idx, written.PackChecksum, pack.DefaultPublishOptions())
	if !errors.Is(err, object.ErrStorageFailure) || !errors.As(err, &sfErr) || !errors.Is(sfErr.Cause, seekBoom) || errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("PublishPackStream(seek error) = %v, want StorageFailureError", err)
	}

	// IngestPack also classifies non-seekable and seekable stream I/O errors as StorageFailureError.
	sfErr = nil
	_, err = IngestPack(ctx, ts, &failingTranslateReader{
		prefix: written.PackBytes[:pack.HeaderSize],
		err:    ioBoom,
	}, DefaultPackIngestOptions())
	if !errors.Is(err, object.ErrStorageFailure) || !errors.As(err, &sfErr) || !errors.Is(sfErr.Cause, ioBoom) || errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("IngestPack(non-seekable I/O) = %v, want StorageFailureError", err)
	}
	sfErr = nil
	_, err = IngestPack(ctx, ts, &failingSeekableTranslateReader{
		failingTranslateReader: failingTranslateReader{
			prefix: written.PackBytes[:pack.HeaderSize],
			err:    ioBoom,
		},
	}, DefaultPackIngestOptions())
	if !errors.Is(err, object.ErrStorageFailure) || !errors.As(err, &sfErr) || !errors.Is(sfErr.Cause, ioBoom) || errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("IngestPack(seekable I/O) = %v, want StorageFailureError", err)
	}
}

type translateMemRandomAccess struct {
	data []byte
}

func (m *translateMemRandomAccess) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off >= int64(len(m.data)) {
		return 0, io.EOF
	}
	n := copy(p, m.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (m *translateMemRandomAccess) WriteAt(p []byte, off int64) (int, error) {
	end := int(off) + len(p)
	if end > len(m.data) {
		grown := make([]byte, end)
		copy(grown, m.data)
		m.data = grown
	}
	return copy(m.data[off:end], p), nil
}

func (m *translateMemRandomAccess) Truncate(size int64) error {
	if int(size) <= len(m.data) {
		m.data = m.data[:size]
		return nil
	}
	grown := make([]byte, size)
	copy(grown, m.data)
	m.data = grown
	return nil
}

type indexedOnlyPublisherStore struct {
	*fakeMemStore
	publishedPacks [][]byte
	publishedIdxs  [][]pack.IndexEntry
}

func (s *indexedOnlyPublisherStore) PublishPack(
	ctx context.Context,
	packBytes []byte,
	idxEntries []pack.IndexEntry,
	checksum object.ID,
	_ pack.PublishOptions,
) (string, error) {
	ingRes, err := pack.Ingest(ctx, s.Format(), bytes.NewReader(packBytes), pack.IngestOptions{
		Store: s.fakeMemStore,
	})
	if err != nil {
		return "", err
	}
	if ingRes.PackChecksum != checksum || !pack.IndexEntriesMatchReceived(idxEntries, ingRes.Entries) {
		return "", &pack.InvalidError{Reason: "published pack disagreed with index entries or checksum"}
	}
	s.publishedPacks = append(s.publishedPacks, bytes.Clone(packBytes))
	s.publishedIdxs = append(s.publishedIdxs, slices.Clone(idxEntries))
	return "pack-indexed-only", nil
}

func TestIngestPackWithFileBackingStorageAndFixedThinDest(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	src := newFakeMemStore(object.SHA1)
	blobBase, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("backing-base-line-0123456789abcdef\nalpha\n"))
	if err != nil {
		t.Fatal(err)
	}
	blobDelta, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("backing-base-line-0123456789abcdef\nbeta\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := src.Persist(ctx, blobBase, blobDelta); err != nil {
		t.Fatal(err)
	}

	thinOpts := pack.DefaultWriteOptions()
	thinOpts.AllowThin = true
	thinOpts.ReceiverHasIDs = []object.ID{blobBase.ID()}
	thinPack, err := pack.Write(ctx, src, []object.ID{blobDelta.ID()}, thinOpts)
	if err != nil {
		t.Fatalf("pack.Write(thin): %v", err)
	}
	fullPack, err := pack.Write(ctx, src, []object.ID{blobBase.ID(), blobDelta.ID()}, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("pack.Write(full): %v", err)
	}

	// 1. Plain store + FileBackingStorage: lazy staged objects remain readable during TranslateObjects + Persist,
	// and Backing.Reset() truncates scratch storage to 0 bytes before IngestPack returns.
	plainScratch := &translateMemRandomAccess{}
	plainDst := newPlainFakeStore(object.SHA1)
	tsPlain, err := OpenTranslatingStore(ctx, plainDst, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := IngestPack(ctx, tsPlain, bytes.NewReader(fullPack.PackBytes), PackIngestOptions{
		Ingest: pack.IngestOptions{
			Backing: pack.NewFileBackingStorage(plainScratch),
		},
	}); err != nil {
		t.Fatalf("IngestPack(plain + FileBackingStorage): %v", err)
	}
	if len(plainScratch.data) != 0 {
		t.Fatalf("Backing storage not reset after IngestPack: len=%d, want 0", len(plainScratch.data))
	}
	compatDeltaID, err := tsPlain.MapID(ctx, blobDelta.ID(), object.SHA256)
	if err != nil {
		t.Fatalf("tsPlain.MapID(blobDelta): %v", err)
	}
	gotObj, err := tsPlain.Object(ctx, compatDeltaID)
	if err != nil {
		t.Fatalf("tsPlain.Object(compatDeltaID): %v", err)
	}
	gotBytes, err := object.ReadAll(ctx, gotObj)
	if err != nil || string(gotBytes) != "backing-base-line-0123456789abcdef\nbeta\n" {
		t.Fatalf("ReadAll(compatDeltaID) = (%q, %v)", gotBytes, err)
	}

	// 2. PackStreamPublisher store + AllowThin + Backing + FixedThinDest publishes completed self-contained pack.
	for _, useStreamPub := range []bool{true, false} {
		var baseStore object.Store
		if useStreamPub {
			ps := &fakePackPublisherStore{fakeMemStore: newFakeMemStore(object.SHA1)}
			_ = ps.Persist(ctx, blobBase)
			baseStore = ps
		} else {
			ps := &indexedOnlyPublisherStore{fakeMemStore: newFakeMemStore(object.SHA1)}
			_ = ps.Persist(ctx, blobBase)
			baseStore = ps
		}
		tsPub, err := OpenTranslatingStore(ctx, baseStore, OpenOptions{})
		if err != nil {
			t.Fatal(err)
		}
		backingScratch := &translateMemRandomAccess{}
		fixedDest := &translateMemRandomAccess{}
		res, err := IngestPack(ctx, tsPub, bytes.NewReader(thinPack.PackBytes), PackIngestOptions{
			Ingest: pack.IngestOptions{
				AllowThin:     true,
				Backing:       pack.NewFileBackingStorage(backingScratch),
				FixedThinDest: fixedDest,
			},
			Publish: pack.DefaultPublishOptions(),
		})
		if err != nil {
			t.Fatalf("IngestPack(streamPub=%v, Backing + FixedThinDest): %v", useStreamPub, err)
		}
		if res.PackName == "" || res.Ingest.FixedThinSize == 0 {
			t.Fatalf("unexpected PackPublishResult(streamPub=%v): %+v", useStreamPub, res)
		}
		if len(backingScratch.data) != 0 {
			t.Fatalf("backingScratch not reset(streamPub=%v): len=%d", useStreamPub, len(backingScratch.data))
		}
		if _, err := tsPub.MapID(ctx, blobBase.ID(), object.SHA256); err != nil {
			t.Fatalf("external base not mapped(streamPub=%v): %v", useStreamPub, err)
		}
		if _, err := tsPub.MapID(ctx, blobDelta.ID(), object.SHA256); err != nil {
			t.Fatalf("delta child not mapped(streamPub=%v): %v", useStreamPub, err)
		}
	}

	// 3. Self-contained pack with AllowThin=false, FixThin=false, and FixedThinDest != nil publishes ConsumedBytes from FixedThinDest.
	selfStage := newFakeMemStore(object.SHA1)
	_ = selfStage.Persist(ctx, blobBase, blobDelta)
	selfPack, err := pack.Write(ctx, selfStage, []object.ID{blobBase.ID(), blobDelta.ID()}, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	for _, useStreamPub := range []bool{true, false} {
		var baseStore object.Store
		if useStreamPub {
			baseStore = &fakePackPublisherStore{fakeMemStore: newFakeMemStore(object.SHA1)}
		} else {
			baseStore = &indexedOnlyPublisherStore{fakeMemStore: newFakeMemStore(object.SHA1)}
		}
		tsSelf, err := OpenTranslatingStore(ctx, baseStore, OpenOptions{})
		if err != nil {
			t.Fatal(err)
		}
		fixedSelf := &translateMemRandomAccess{}
		resSelf, err := IngestPack(ctx, tsSelf, bytes.NewReader(selfPack.PackBytes), PackIngestOptions{
			Ingest: pack.IngestOptions{
				FixedThinDest: fixedSelf,
			},
			Publish: pack.DefaultPublishOptions(),
		})
		if err != nil {
			t.Fatalf("IngestPack(FixThin=false + FixedThinDest, streamPub=%v): %v", useStreamPub, err)
		}
		if resSelf.PackName == "" || resSelf.Ingest.FixedThinSize != 0 || resSelf.Ingest.ConsumedBytes == 0 {
			t.Fatalf("unexpected self-contained FixedThinDest result(streamPub=%v): %+v", useStreamPub, resSelf)
		}
	}
}
