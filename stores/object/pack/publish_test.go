package objpack_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/translate"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/object/pack"
	"pgregory.net/rapid"
)

type customPublisherStore struct {
	*objmem.Store
	publishedPacks [][]byte
	publishedIdxs  [][]pack.IndexEntry
}

func (s *customPublisherStore) PublishPack(ctx context.Context, packBytes []byte, idxEntries []pack.IndexEntry, _ object.ID, _ pack.PublishOptions) (string, error) {
	if _, err := pack.Ingest(ctx, s.Format(), bytes.NewReader(packBytes), pack.IngestOptions{
		Store: s.Store,
	}); err != nil {
		return "", err
	}
	s.publishedPacks = append(s.publishedPacks, bytes.Clone(packBytes))
	s.publishedIdxs = append(s.publishedIdxs, slices.Clone(idxEntries))
	return "pack-custom", nil
}

type minimalExternalTable struct {
	mu      sync.RWMutex
	storage object.Format
	compat  object.Format
	forward map[object.ID]object.ID
	reverse map[object.ID]object.ID
}

func newMinimalExternalTable(storage object.Format) *minimalExternalTable {
	compat, _ := translate.OppositeFormat(storage)
	return &minimalExternalTable{
		storage: storage,
		compat:  compat,
		forward: make(map[object.ID]object.ID),
		reverse: make(map[object.ID]object.ID),
	}
}

func (m *minimalExternalTable) Location() string             { return "sql://external-mappings" }
func (m *minimalExternalTable) StorageFormat() object.Format { return m.storage }
func (m *minimalExternalTable) CompatFormat() object.Format  { return m.compat }

func (m *minimalExternalTable) LookupStorage(ctx context.Context, id object.ID) (object.ID, error) {
	if err := ctx.Err(); err != nil {
		return object.ID{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if c, ok := m.forward[id]; ok {
		return c, nil
	}
	return object.ID{}, &translate.UnmappedIDError{ID: id, TargetFormat: m.compat, Location: m.Location()}
}

func (m *minimalExternalTable) LookupCompat(ctx context.Context, id object.ID) (object.ID, error) {
	if err := ctx.Err(); err != nil {
		return object.ID{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if s, ok := m.reverse[id]; ok {
		return s, nil
	}
	return object.ID{}, &translate.UnmappedIDError{ID: id, TargetFormat: m.storage, Location: m.Location()}
}

func (m *minimalExternalTable) MatchCompatPrefix(ctx context.Context, hexPrefix string) ([]translate.Pair, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []translate.Pair
	for s, c := range m.forward {
		if object.MatchesPrefix(c, hexPrefix) {
			out = append(out, translate.Pair{StorageID: s, CompatID: c})
		}
	}
	return out, nil
}

func (m *minimalExternalTable) PutPairs(ctx context.Context, pairs ...translate.Pair) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range pairs {
		if cur, ok := m.forward[p.StorageID]; ok && cur != p.CompatID {
			return &translate.TranslationConflictError{ID: p.StorageID, ExistingCompatID: cur, ConflictingCompatID: p.CompatID, Location: m.Location()}
		}
		if cur, ok := m.reverse[p.CompatID]; ok && cur != p.StorageID {
			return &translate.TranslationConflictError{ID: p.CompatID, ExistingStorageID: cur, ConflictingStorageID: p.StorageID, Location: m.Location()}
		}
		m.forward[p.StorageID] = p.CompatID
		m.reverse[p.CompatID] = p.StorageID
	}
	return nil
}

func TestPackIngestAndRetry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Direct *objpack.Store ingestion, dependency derivation, retry repair, promisor refusal, and MaxObjects overflow.
	packDir := t.TempDir()
	ps, err := objpack.Open(context.Background(), packDir, object.SHA1, objpack.Options{WriteReverseIndex: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = ps.Close() }()

	ts, err := translate.OpenTranslatingStore(ctx, ps, translate.OpenOptions{})
	if err != nil {
		t.Fatalf("OpenTranslatingStore: %v", err)
	}

	ident := object.Identity{
		Name:  "Pack Tester",
		Email: "pack@example.com",
		When:  object.RecordedTime{Seconds: 1700000100},
	}
	blobA, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("alpha\n"))
	entryA, _ := object.NewEntry("a.txt", object.ModeRegular, blobA)
	tree1, _ := object.NewTree(ctx, object.SHA1, []object.Entry{entryA})
	c1, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree1,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("c1\n"),
	})
	c2, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree1,
		Parents:   []object.Commit{c1},
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("c2\n"),
	})

	// Put c1/tree1/blobA directly in ps without table entries, then ingest a pack containing only c2!
	if err := ps.Persist(ctx, blobA, tree1, c1); err != nil {
		t.Fatalf("ps.Persist(c1): %v", err)
	}
	srcMem, storeErr := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("objmem.New: %v", storeErr)
	}
	if err := srcMem.Persist(ctx, blobA, tree1, c1, c2); err != nil {
		t.Fatalf("srcMem.Persist: %v", err)
	}
	wRC, err := pack.OpenWriter(ctx, srcMem, []object.ID{c2.ID()}, pack.WriteOptions{})
	if err != nil {
		t.Fatalf("pack.OpenWriter: %v", err)
	}
	packBytes, err := pack.Write(ctx, srcMem, []object.ID{c2.ID()}, pack.WriteOptions{})
	_ = wRC.Close()
	if err != nil {
		t.Fatalf("pack.Write: %v", err)
	}

	// Refuses Promisor ingestion with ErrTranslationUnavailable.
	if _, err := translate.IngestPack(ctx, ts, bytes.NewReader(packBytes.PackBytes), translate.PackIngestOptions{
		Publish: pack.PublishOptions{Promisor: true},
	}); !errors.Is(err, translate.ErrTranslationUnavailable) {
		t.Fatalf("promisor IngestTranslatedPack = %v, want ErrTranslationUnavailable", err)
	}

	// Ingests pack containing c2 and derives all 4 pairs (blobA, tree1, c1, c2).
	ingRes, err := translate.IngestPack(ctx, ts, bytes.NewReader(packBytes.PackBytes), translate.PackIngestOptions{})
	if err != nil || ingRes.PackName == "" {
		t.Fatalf("IngestTranslatedPack = (%+v, %v)", ingRes, err)
	}
	pairs, err := ts.Table().(*translate.MemoryTable).Pairs(ctx)
	if err != nil || len(pairs) != 4 {
		t.Fatalf("expected 4 pairs, got (%v, %v)", pairs, err)
	}

	// Retry after clearing table repairs pairs even when pack already exists on disk!
	compatC2, _ := ts.MapID(ctx, c2.ID(), object.SHA256)
	_ = ts.Table().(translate.TableReplacer).ReplaceAll(ctx)
	if _, err := translate.IngestPack(ctx, ts, bytes.NewReader(packBytes.PackBytes), translate.PackIngestOptions{}); err != nil {
		t.Fatalf("IngestTranslatedPack retry: %v", err)
	}
	if got, err := ts.MapID(ctx, c2.ID(), object.SHA256); err != nil || got != compatC2 {
		t.Fatalf("retry MapID = (%v, %v), want %v", got, err, compatC2)
	}

	// 2. IndexedPackPublisher + 7-method external MappingTable + MaxObjects overflow check.
	extTable := newMinimalExternalTable(object.SHA1)
	rawPubMem, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	pubStore := &customPublisherStore{Store: rawPubMem}
	tsExt, err := translate.OpenTranslatingStore(ctx, pubStore, translate.OpenOptions{Table: extTable})
	if err != nil {
		t.Fatalf("OpenTranslatingStore(extTable): %v", err)
	}
	fullPack, err := pack.Write(ctx, srcMem, []object.ID{blobA.ID(), tree1.ID()}, pack.WriteOptions{})
	if err != nil {
		t.Fatalf("pack.Write(full): %v", err)
	}
	if _, err := translate.IngestPack(ctx, tsExt, bytes.NewReader(fullPack.PackBytes), translate.PackIngestOptions{
		Publish: pack.PublishOptions{MaxObjects: 1},
	}); !errors.Is(err, pack.ErrWritingOverflow) {
		t.Fatalf("MaxObjects=1 err = %v, want ErrWritingOverflow", err)
	}
	extRes, err := translate.IngestPack(ctx, tsExt, bytes.NewReader(fullPack.PackBytes), translate.PackIngestOptions{})
	if err != nil || extRes.PackName != "pack-custom" || len(pubStore.publishedPacks) != 1 {
		t.Fatalf("IngestTranslatedPack(customPublisher) = (%+v, %v)", extRes, err)
	}
	compatTree1, err := tsExt.MapID(ctx, tree1.ID(), object.SHA256)
	if err != nil {
		t.Fatalf("tsExt.MapID(tree1): %v", err)
	}
	if _, err := tsExt.Object(ctx, compatTree1); err != nil {
		t.Fatalf("tsExt.Object(compatTree1): %v", err)
	}

	// 3. Plain object.Store fallback (without IndexedPackPublisher or *objpack.Store).
	plainMem, storeErr2 := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("objmem.New: %v", storeErr2)
	}
	tsPlain, err := translate.OpenTranslatingStore(ctx, plainMem, translate.OpenOptions{})
	if err != nil {
		t.Fatalf("OpenTranslatingStore(plainMem): %v", err)
	}
	plainRes, err := translate.IngestPack(ctx, tsPlain, bytes.NewReader(fullPack.PackBytes), translate.PackIngestOptions{})
	if err != nil || plainRes.PackName != "" {
		t.Fatalf("IngestTranslatedPack(plainMem) = (%+v, %v), want empty PackName", plainRes, err)
	}
	if held, _ := tsPlain.Has(ctx, tree1.ID()); !held {
		t.Fatalf("expected tree1 persisted into plainMem")
	}
}

func indexEntriesFromWritten(entries []pack.WrittenEntry) []pack.IndexEntry {
	out := make([]pack.IndexEntry, len(entries))
	for i, e := range entries {
		out[i] = pack.IndexEntry{ID: e.ID, Offset: e.Offset, CRC32: e.CRC32, HasCRC32: true}
	}
	return out
}

func TestUnwrappedStorePublishPackValidatesBeforeTouchingDisk(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	packDir := t.TempDir()
	ps, err := objpack.Open(context.Background(), packDir, object.SHA1, objpack.Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = ps.Close() }()

	src, storeErr3 := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr3 != nil {
		t.Fatalf("objmem.New: %v", storeErr3)
	}
	sharedPrefix := strings.Repeat("shared line content for thin delta compression\n", 16)
	blob1, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent(sharedPrefix+"tail-1\n"))
	blob2, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent(sharedPrefix+"tail-2\n"))
	if err := src.Persist(ctx, blob1, blob2); err != nil {
		t.Fatal(err)
	}

	goodRes, err := pack.Write(ctx, src, []object.ID{blob1.ID()}, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	goodIdx := indexEntriesFromWritten(goodRes.Entries)

	// Unset / wrong-format / wrong-value checksum must fail in memory without poisoning packDir!
	if _, err := ps.PublishPack(ctx, goodRes.PackBytes, goodIdx, object.ID{}, pack.DefaultPublishOptions()); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("PublishPack(unset checksum) = %v, want ErrInvalidID", err)
	}
	wrongFmtSum, _ := object.ParseID(object.SHA256, "1111111111111111111111111111111111111111111111111111111111111111")
	if _, err := ps.PublishPack(ctx, goodRes.PackBytes, goodIdx, wrongFmtSum, pack.DefaultPublishOptions()); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("PublishPack(wrong-format checksum) = %v, want ErrFormatMismatch", err)
	}
	wrongValSum, _ := object.ParseID(object.SHA1, "ffffffffffffffffffffffffffffffffffffffff")
	if _, err := ps.PublishPack(ctx, goodRes.PackBytes, goodIdx, wrongValSum, pack.DefaultPublishOptions()); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("PublishPack(wrong checksum) = %v, want ErrInvalid", err)
	}

	// nil idxEntries, forged ID, forged CRC32, and trailing bytes must fail without writing .pack/.idx!
	if _, err := ps.PublishPack(ctx, goodRes.PackBytes, nil, goodRes.PackChecksum, pack.DefaultPublishOptions()); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("PublishPack(nil idxEntries) = %v, want ErrInvalid", err)
	}
	forgedIDIdx := slices.Clone(goodIdx)
	forgedIDIdx[0].ID = blob2.ID()
	if _, err := ps.PublishPack(ctx, goodRes.PackBytes, forgedIDIdx, goodRes.PackChecksum, pack.DefaultPublishOptions()); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("PublishPack(forged ID) = %v, want ErrInvalid", err)
	}
	forgedCRCIdx := slices.Clone(goodIdx)
	forgedCRCIdx[0].CRC32 ^= 0xffffffff
	forgedCRCIdx[0].HasCRC32 = true
	if _, err := ps.PublishPack(ctx, goodRes.PackBytes, forgedCRCIdx, goodRes.PackChecksum, pack.DefaultPublishOptions()); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("PublishPack(forged CRC32) = %v, want ErrInvalid", err)
	}
	withTrailing := append(bytes.Clone(goodRes.PackBytes), 0x00)
	if _, err := ps.PublishPack(ctx, withTrailing, goodIdx, goodRes.PackChecksum, pack.DefaultPublishOptions()); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("PublishPack(trailing bytes) = %v, want ErrInvalid", err)
	}
	if _, err := ps.PublishPackStream(ctx, bytes.NewReader(withTrailing), goodIdx, goodRes.PackChecksum, pack.DefaultPublishOptions()); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("PublishPackStream(trailing bytes) = %v, want ErrInvalid", err)
	}

	// Non-self-contained thin REF_DELTA pack must be refused even when ps holds the external base!
	if err := ps.Persist(ctx, blob1); err != nil {
		t.Fatalf("ps.Persist(blob1) after rejected PublishPack calls: %v", err)
	}
	thinOpts := pack.DefaultWriteOptions()
	thinOpts.AllowThin = true
	thinOpts.ReceiverHasIDs = []object.ID{blob1.ID()}
	thinRes, err := pack.Write(ctx, src, []object.ID{blob2.ID()}, thinOpts)
	if err != nil {
		t.Fatal(err)
	}
	thinIdx := indexEntriesFromWritten(thinRes.Entries)
	if _, err := ps.PublishPack(ctx, thinRes.PackBytes, thinIdx, thinRes.PackChecksum, pack.DefaultPublishOptions()); !errors.Is(err, pack.ErrBaseRefused) {
		t.Fatalf("PublishPack(thin REF_DELTA pack) = %v, want ErrBaseRefused", err)
	}

	// Store remains completely healthy: Rescan and valid PublishPack succeed!
	if err := ps.Rescan(ctx); err != nil {
		t.Fatalf("ps.Rescan after rejected PublishPack calls failed (packDir poisoned!): %v", err)
	}
	good2Res, err := pack.Write(ctx, src, []object.ID{blob2.ID()}, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	if name, err := ps.PublishPack(ctx, good2Res.PackBytes, indexEntriesFromWritten(good2Res.Entries), good2Res.PackChecksum, pack.DefaultPublishOptions()); err != nil || name == "" {
		t.Fatalf("PublishPack(valid good2Res) = (%q, %v)", name, err)
	}

	blob3, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("streamed-publish-blob-3\n"))
	if err := src.Persist(ctx, blob3); err != nil {
		t.Fatal(err)
	}
	good3Res, err := pack.Write(ctx, src, []object.ID{blob3.ID()}, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	if name, err := ps.PublishPackStream(ctx, bytes.NewReader(good3Res.PackBytes), indexEntriesFromWritten(good3Res.Entries), good3Res.PackChecksum, pack.DefaultPublishOptions()); err != nil || name == "" {
		t.Fatalf("PublishPackStream(valid good3Res) = (%q, %v)", name, err)
	}
	if ok, err := ps.Has(ctx, blob3.ID()); err != nil || !ok {
		t.Fatalf("ps.Has(blob3) after PublishPackStream = (%v, %v)", ok, err)
	}
}

func TestIngestTranslatedPackRapidProperties(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		storageFmt := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "storageFmt")
		compatFmt, _ := translate.OppositeFormat(storageFmt)
		payload := rapid.SliceOfBytesMatching(".*").Draw(rt, "payload")

		src, storeErr4 := objmem.New(storageFmt, objmem.DefaultOptions())
		if storeErr4 != nil {
			rt.Fatalf("objmem.New: %v", storeErr4)
		}
		blob, err := object.NewBlob(ctx, storageFmt, object.NewBytesContent(payload))
		if err != nil {
			rt.Fatalf("NewBlob: %v", err)
		}
		if err := src.Persist(ctx, blob); err != nil {
			rt.Fatalf("src.Persist: %v", err)
		}
		written, err := pack.Write(ctx, src, []object.ID{blob.ID()}, pack.WriteOptions{})
		if err != nil {
			rt.Fatalf("pack.Write: %v", err)
		}

		dst, storeErr5 := objmem.New(storageFmt, objmem.DefaultOptions())
		if storeErr5 != nil {
			rt.Fatalf("objmem.New: %v", storeErr5)
		}
		ts, err := translate.OpenTranslatingStore(ctx, dst, translate.OpenOptions{})
		if err != nil {
			rt.Fatalf("OpenTranslatingStore: %v", err)
		}
		if _, err := translate.IngestPack(ctx, ts, bytes.NewReader(written.PackBytes), translate.PackIngestOptions{}); err != nil {
			rt.Fatalf("IngestTranslatedPack: %v", err)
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
