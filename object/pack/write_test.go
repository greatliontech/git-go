package pack_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/lib/zlibstream"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/delta"
	"github.com/greatliontech/git-go/object/pack"
	"pgregory.net/rapid"
)

func TestPackWriterOptionsIslandsReuseSplitAndStore(t *testing.T) {
	ctx := context.Background()
	srcStore, ids := buildSampleGraph(t, object.SHA1)

	// 1. Opening precedence (REQ-pack-write-format -> REQ-pack-write-absent -> REQ-pack-write-invalid-options -> REQ-pack-write-cancel -> REQ-pack-write-preflight -> REQ-pack-write-overflow).
	sha256Blob, _ := object.NewBlob(ctx, object.SHA256, object.NewBytesContent([]byte("sha256")))
	nullSHA1, _ := object.SHA1.NullID()
	cancCtx, cancel := context.WithCancel(ctx)
	cancel()

	// Wrong format beats absent ID, invalid options, and cancellation.
	badOpts := pack.DefaultWriteOptions()
	badOpts.Window = -5
	if _, err := pack.Write(cancCtx, srcStore, []object.ID{sha256Blob.ID(), nullSHA1}, badOpts); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("expected ErrFormatMismatch first, got %v", err)
	}
	// Absent ID beats invalid options and cancellation (REQ-pack-write-absent -> ErrNotFound).
	if _, err := pack.Write(cancCtx, srcStore, []object.ID{nullSHA1}, badOpts); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("expected ErrNotFound second, got %v", err)
	}
	// Absent ID in ReceiverHasIDs -> ErrInvalidOptions (REQ-pack-write-invalid-options).
	badReceiverOpts := pack.DefaultWriteOptions()
	badReceiverOpts.AllowThin = true
	badReceiverOpts.ReceiverHasIDs = []object.ID{nullSHA1}
	if _, err := pack.Write(cancCtx, srcStore, ids[:1], badReceiverOpts); !errors.Is(err, pack.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions for null ReceiverHasID, got %v", err)
	}
	// Thin pack combined with MaxPackSize > 0 -> ErrInvalidOptions.
	thinSplitOpts := pack.DefaultWriteOptions()
	thinSplitOpts.AllowThin = true
	thinSplitOpts.MaxPackSize = 4096
	if _, err := pack.Write(cancCtx, srcStore, ids[:1], thinSplitOpts); !errors.Is(err, pack.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions for AllowThin + MaxPackSize, got %v", err)
	}
	// Format mismatch in IslandMarks or IslandRefs -> ErrFormatMismatch ahead of invalid options and cancellation.
	badFmtMarksOpts := badOpts
	badFmtMarksOpts.IslandMarks = map[object.ID][]string{sha256Blob.ID(): {"core"}}
	if _, err := pack.Write(cancCtx, srcStore, ids[:1], badFmtMarksOpts); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("expected ErrFormatMismatch for IslandMarks format mismatch, got %v", err)
	}
	badFmtRefsOpts := badOpts
	badFmtRefsOpts.IslandRefs = map[string]object.ID{"refs/heads/main": sha256Blob.ID()}
	if _, err := pack.Write(cancCtx, srcStore, ids[:1], badFmtRefsOpts); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("expected ErrFormatMismatch for IslandRefs format mismatch, got %v", err)
	}
	// Absent ID in IslandMarks -> ErrInvalidOptions ahead of cancellation.
	badIslandMarksOpts := pack.DefaultWriteOptions()
	badIslandMarksOpts.IslandMarks = map[object.ID][]string{nullSHA1: {"isl"}}
	if _, err := pack.Write(cancCtx, srcStore, ids[:1], badIslandMarksOpts); !errors.Is(err, pack.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions for null IslandMarks key, got %v", err)
	}
	// IslandRefs without IslandClassifier -> ErrCapabilityUnavailable ahead of cancellation.
	missingClassifierOpts := pack.DefaultWriteOptions()
	missingClassifierOpts.IslandRefs = map[string]object.ID{"refs/heads/main": ids[0]}
	if _, err := pack.Write(cancCtx, srcStore, ids[:1], missingClassifierOpts); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("expected ErrCapabilityUnavailable for missing IslandClassifier, got %v", err)
	}
	if _, err := pack.ComputeIslandMarks(cancCtx, srcStore, nil, missingClassifierOpts.IslandRefs, nil); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("expected ErrCapabilityUnavailable from ComputeIslandMarks, got %v", err)
	}
	// Classifier failure and cancellation propagate without turning into "no match".
	errClassifierBoom := errors.New("classifier backend failure")
	failingClassifierOpts := pack.DefaultWriteOptions()
	failingClassifierOpts.IslandRefs = map[string]object.ID{"refs/heads/main": ids[0]}
	failingClassifierOpts.IslandClassifier = pack.IslandClassifierFunc(func(_ context.Context, _ string) ([]string, error) {
		return nil, errClassifierBoom
	})
	_, clfErr := pack.Write(ctx, srcStore, ids[:1], failingClassifierOpts)
	if !errors.Is(clfErr, object.ErrCallbackFailed) {
		t.Fatalf("expected ErrCallbackFailed from IslandClassifier, got %v", clfErr)
	}
	var cbErr *object.CallbackFailedError
	if !errors.As(clfErr, &cbErr) || cbErr.Cause != errClassifierBoom {
		t.Fatalf("expected CallbackFailedError preserving Cause, got %+v", clfErr)
	}
	cancellingClassifierOpts := failingClassifierOpts
	cancellingClassifierOpts.IslandClassifier = pack.IslandClassifierFunc(func(_ context.Context, _ string) ([]string, error) {
		return nil, context.Canceled
	})
	if _, err := pack.Write(ctx, srcStore, ids[:1], cancellingClassifierOpts); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from cancelling IslandClassifier, got %v", err)
	}
	postCbCtx, postCbCancel := context.WithCancel(ctx)
	postCbClassifier := pack.IslandClassifierFunc(func(_ context.Context, _ string) ([]string, error) {
		postCbCancel()
		return nil, nil
	})
	if _, err := pack.ComputeIslandMarks(postCbCtx, srcStore, nil, failingClassifierOpts.IslandRefs, postCbClassifier); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from ComputeIslandMarks post-callback cancel with nil islands, got %v", err)
	}
	// Valid options + cancelled context -> context.Canceled.
	if _, err := pack.Write(cancCtx, srcStore, ids[:1], pack.DefaultWriteOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled fourth, got %v", err)
	}
	// Object content size > 2^60-1 -> ErrWritingOverflow.
	oversizedReader := &oversizedObjectReader{Reader: srcStore, targetID: ids[0], reportedSize: pack.MaxEntryUncompressedSize + 1}
	noReuseOpts := pack.DefaultWriteOptions()
	noReuseOpts.ReuseObjects = false
	if _, err := pack.Write(ctx, oversizedReader, ids[:1], noReuseOpts); !errors.Is(err, pack.ErrWritingOverflow) {
		t.Fatalf("expected ErrWritingOverflow, got %v", err)
	}

	// 2. NameHashV1, PathNameHash, custom NameHasher seam, and PathWalk + programmatic Delta Islands + CoreIsland.
	h1a := delta.NameHashV1("dir/file.txt\n")
	h1b := delta.NameHashV1("dir/file.txt")
	if h1a != h1b || h1a == 0 {
		t.Fatalf("NameHashV1 should ignore trailing whitespace: %d vs %d", h1a, h1b)
	}
	if pack.PathNameHash("") != 0 || pack.PathNameHash("  / \n") != 0 {
		t.Fatalf("expected PathNameHash on empty/whitespace paths to be 0")
	}
	if pack.PathNameHash("dir/file.go") != pack.PathNameHash("dir/ file.go \t\n\r") {
		t.Fatalf("PathNameHash did not normalize whitespace")
	}
	if pack.PathNameHash("   /file.go") != pack.PathNameHash("/file.go") || pack.PathNameHash("/file.go") != pack.PathNameHash("file.go") {
		t.Fatalf("PathNameHash whitespace-only parent mismatch: %#x vs %#x vs %#x",
			pack.PathNameHash("   /file.go"), pack.PathNameHash("/file.go"), pack.PathNameHash("file.go"))
	}
	h2a := pack.PathNameHash("dir/sub/file.txt")
	h2b := pack.PathNameHash("other/sub/file.txt")
	h2c := pack.PathNameHash("dir/sub/other.txt")
	if h2a == 0 || h2b == 0 || h2a == h2b || (h2a>>12) != (h2b>>12) || (h2a>>12) == (h2c>>12) {
		t.Fatalf("unexpected PathNameHash values: %#x vs %#x vs %#x", h2a, h2b, h2c)
	}
	if delta.NameHashV1("a/b/c.go") == pack.PathNameHash("a/b/c.go") {
		t.Fatalf("expected NameHashV1 and PathNameHash to differ on path with slashes")
	}
	var nilHasher pack.NameHasherFunc
	if nilHasher.HashName("dir/file.txt") != 0 {
		t.Fatalf("nil NameHasherFunc should return 0")
	}

	var hashedPaths int
	islOpts := pack.DefaultWriteOptions()
	islOpts.PathWalk = true
	islOpts.NameHasher = pack.NameHasherFunc(func(pathname string) uint32 {
		hashedPaths++
		return pack.PathNameHash(pathname)
	})
	islOpts.Threads = 2
	islOpts.WindowMemory = 1024 * 1024
	islOpts.CoreIsland = opt.Of("core")
	islOpts.IslandMarks = map[object.ID][]string{
		ids[0]: {"explicit"},
	}
	islOpts.IslandRefs = map[string]object.ID{
		"refs/heads/zeta":            ids[0],
		"refs/heads/main-1234567890": ids[len(ids)-1],
		"refs/heads/alpha":           ids[0],
		"refs/heads/unborn":          {},
		"refs/heads/null":            nullSHA1,
	}
	var classifiedRefs []string
	islOpts.IslandClassifier = pack.IslandClassifierFunc(func(_ context.Context, refName string) ([]string, error) {
		classifiedRefs = append(classifiedRefs, refName)
		if strings.HasPrefix(refName, "refs/heads/main") {
			return []string{"core"}, nil
		}
		return nil, nil
	})
	islRes, err := pack.Write(ctx, srcStore, ids, islOpts)
	if err != nil {
		t.Fatalf("pack.Write with islands and PathWalk: %v", err)
	}
	if hashedPaths != len(ids) {
		t.Fatalf("custom NameHasher called %d times, want %d", hashedPaths, len(ids))
	}
	wantClassified := []string{"refs/heads/alpha", "refs/heads/main-1234567890", "refs/heads/zeta"}
	if !slices.Equal(classifiedRefs, wantClassified) {
		t.Fatalf("ClassifyRef call order = %v, want %v (unborn and null skipped)", classifiedRefs, wantClassified)
	}
	if _, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(islRes.PackBytes), pack.DefaultIngestOptions()); err != nil {
		t.Fatalf("Ingest island pack: %v", err)
	}

	// Empty-string CoreIsland (opt.Of("")) orders entries in island "" ahead of non-core entries.
	bNonCore, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("non-core-blob-payload")))
	bEmptyCore, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("empty-core-blob-payload")))
	_ = srcStore.Persist(ctx, bNonCore, bEmptyCore)
	emptyCoreOpts := pack.DefaultWriteOptions()
	emptyCoreOpts.CoreIsland = opt.Of("")
	emptyCoreOpts.IslandMarks = map[object.ID][]string{
		bEmptyCore.ID(): {""},
	}
	emptyCoreRes, err := pack.Write(ctx, srcStore, []object.ID{bNonCore.ID(), bEmptyCore.ID()}, emptyCoreOpts)
	if err != nil {
		t.Fatalf("pack.Write(CoreIsland=opt.Of(\"\")): %v", err)
	}
	if len(emptyCoreRes.Entries) != 2 || emptyCoreRes.Entries[0].ID != bEmptyCore.ID() {
		t.Fatalf("empty CoreIsland emission order = [%s, %s], want %s first", emptyCoreRes.Entries[0].ID, emptyCoreRes.Entries[1].ID, bEmptyCore.ID())
	}

	// Nil IslandClassifierFunc with IslandRefs fails cleanly with ErrCapabilityUnavailable;
	// nil src panics as misuse.
	var nilClassifier pack.IslandClassifierFunc
	badIslOpts := islOpts
	badIslOpts.IslandClassifier = nilClassifier
	if _, err := pack.Write(ctx, srcStore, ids, badIslOpts); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Write(nil IslandClassifierFunc) = %v, want ErrCapabilityUnavailable", err)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected nil object.Reader to panic in pack.Write")
			}
		}()
		_, _ = pack.Write(ctx, nil, ids, pack.DefaultWriteOptions())
	}()

	// 3. Size-split pack writing (WriteSplit) produces self-contained split packs (REQ-pack-write-size-split, REQ-pack-write-split-bases, REQ-pack-write-split-results).
	splitOpts := pack.DefaultWriteOptions()
	splitOpts.MaxPackSize = 150 // small bound to force multiple split packs
	splitRes, err := pack.WriteSplit(ctx, srcStore, ids, splitOpts)
	if err != nil {
		t.Fatalf("WriteSplit: %v", err)
	}
	if len(splitRes.Packs) < 2 {
		t.Fatalf("expected multiple split packs, got %d", len(splitRes.Packs))
	}
	seenFromSplits := make(map[object.ID]bool)
	for i, sp := range splitRes.Packs {
		if !sp.Completed || sp.Ordinal != i {
			t.Fatalf("split pack %d incomplete or wrong ordinal: %+v", i, sp)
		}
		ing, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(sp.PackBytes), pack.IngestOptions{
			AllowThin:     false, // every split pack must be self-contained!
			RecordEntries: true,
		})
		if err != nil {
			t.Fatalf("split pack %d not self-contained: %v", i, err)
		}
		for _, e := range ing.Entries {
			seenFromSplits[e.ID] = true
		}
	}
	if len(seenFromSplits) != len(ids) {
		t.Fatalf("expected %d unique objects across split packs, got %d", len(ids), len(seenFromSplits))
	}
}

func FuzzPackWriteAndReuse(f *testing.F) {
	f.Add([]byte("base blob content 0123456789abcdef"), []byte("base blob content 0123456789abcdef plus tail"), true, uint8(0))
	f.Add([]byte("short"), []byte("other"), false, uint8(1))
	f.Add([]byte("shared island content 0123456789abcdef"), []byte("shared island content 0123456789abcdef fork"), true, uint8(2))
	f.Add([]byte("empty core island content 0123456789"), []byte("empty core island content 0123456789 fork"), true, uint8(3))
	f.Fuzz(func(t *testing.T, d1, d2 []byte, useOFS bool, islandMode uint8) {
		if len(d1) > 8192 || len(d2) > 8192 {
			return
		}
		ctx := context.Background()
		st := newStubPackStore(object.SHA1)
		b1, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(d1))
		if err != nil {
			t.Fatalf("NewBlob b1: %v", err)
		}
		b2, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(d2))
		if err != nil {
			t.Fatalf("NewBlob b2: %v", err)
		}
		if err := st.Persist(ctx, b1, b2); err != nil {
			t.Fatalf("Persist: %v", err)
		}
		opts := pack.DefaultWriteOptions()
		opts.AllowOFSDelta = useOFS
		ids := []object.ID{b1.ID()}
		if b2.ID() != b1.ID() {
			ids = append(ids, b2.ID())
		}
		switch islandMode % 4 {
		case 1:
			opts.CoreIsland = opt.Of("core")
			opts.IslandMarks = map[object.ID][]string{b1.ID(): {"fork"}, b2.ID(): {"core"}}
		case 2:
			opts.CoreIsland = opt.Of("core")
			opts.IslandMarks = map[object.ID][]string{b1.ID(): {"core", "fork"}, b2.ID(): {"fork"}}
		case 3:
			opts.CoreIsland = opt.Of("")
			opts.IslandMarks = map[object.ID][]string{b2.ID(): {""}}
		}
		marks, err := pack.ComputeIslandMarks(ctx, st, opts.IslandMarks, opts.IslandRefs, opts.IslandClassifier)
		if err != nil {
			t.Fatalf("ComputeIslandMarks: %v", err)
		}
		wRes, err := pack.Write(ctx, st, ids, opts)
		if err != nil {
			t.Fatalf("Write: %v", err)
		}
		seenNonCore := false
		for _, e := range wRes.Entries {
			if coreName, ok := opts.CoreIsland.Get(); ok {
				isCore := marks.Has(e.ID, coreName)
				if isCore && seenNonCore {
					t.Fatalf("core-island entry %s emitted after non-core entry", e.ID)
				}
				if !isCore {
					seenNonCore = true
				}
			}
			if e.IsDelta && !marks.IsEmpty() {
				if !marks.SetFor(e.ID).SubsetOf(marks.SetFor(e.BaseID)) {
					t.Fatalf("entry %s (marks=%v) deltified against non-superset base %s (marks=%v)", e.ID, marks.Islands(e.ID), e.BaseID, marks.Islands(e.BaseID))
				}
			}
		}
		dest := newStubPackStore(object.SHA1)
		ingRes, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(wRes.PackBytes), pack.IngestOptions{
			Store:         dest,
			RecordEntries: true,
		})
		if err != nil {
			t.Fatalf("Ingest: %v", err)
		}
		if ingRes.PackChecksum != wRes.PackChecksum || len(ingRes.Entries) != len(ids) {
			t.Fatalf("Ingest mismatch: got %d entries, want %d", len(ingRes.Entries), len(ids))
		}
	})
}

func TestCrossPackDeltaSelectionDepthRestoreAndPlainCompressionLevel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. DefaultWriteOptions populates explicit defaults (including Threads=1 and DefaultCompression),
	//    while CompressionLevel=0 emits valid uncompressed RFC 1950 blocks.
	defOpts := pack.DefaultWriteOptions()
	if defOpts.Version != pack.Version2 || !defOpts.ReuseObjects || !defOpts.ReuseDeltas ||
		defOpts.Depth != 50 || defOpts.Window != 10 || defOpts.Threads != 1 ||
		defOpts.SearchSize != 512*1024*1024 || defOpts.CompressionLevel != zlibstream.DefaultCompression ||
		!defOpts.AllowOFSDelta || defOpts.NameHasher != nil {
		t.Fatalf("unexpected DefaultWriteOptions: %+v", defOpts)
	}

	repPayload := bytes.Repeat([]byte("highly-compressible-repeating-pack-line-0123456789abcdef\n"), 64)
	repBlob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(repPayload))
	if err != nil {
		t.Fatal(err)
	}
	plainStore := newStubPackStore(object.SHA1)
	if err := plainStore.Persist(ctx, repBlob); err != nil {
		t.Fatal(err)
	}

	zeroRes, err := pack.Write(ctx, plainStore, []object.ID{repBlob.ID()}, pack.WriteOptions{})
	if err != nil {
		t.Fatalf("Write(WriteOptions{}): %v", err)
	}
	defRes, err := pack.Write(ctx, plainStore, []object.ID{repBlob.ID()}, defOpts)
	if err != nil {
		t.Fatalf("Write(DefaultWriteOptions): %v", err)
	}
	if len(zeroRes.Entries) != 1 || zeroRes.Entries[0].CompressedSize <= uint64(len(repPayload)) {
		t.Fatalf("expected CompressionLevel=0 stored zlib frame > payload size (%d), got %d", len(repPayload), zeroRes.Entries[0].CompressedSize)
	}
	if defRes.Entries[0].CompressedSize >= zeroRes.Entries[0].CompressedSize/4 {
		t.Fatalf("expected DefaultWriteOptions compressed size (%d) << level-0 size (%d)", defRes.Entries[0].CompressedSize, zeroRes.Entries[0].CompressedSize)
	}
	ingZero, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(zeroRes.PackBytes), pack.IngestOptions{RecordEntries: true})
	if err != nil || len(ingZero.Entries) != 1 || ingZero.Entries[0].ID != repBlob.ID() {
		t.Fatalf("Ingest level-0 pack: err=%v entries=%+v", err, ingZero)
	}
	// RFC 1950 stored block has BTYPE bits (bits 2..1 of first deflate byte after 2-byte zlib header) equal to 00.
	if len(ingZero.Entries[0].CompressedBytes) < 3 || (ingZero.Entries[0].CompressedBytes[2]&0x06) != 0 {
		t.Fatalf("expected BTYPE=00 stored deflate block at CompressionLevel=0, got %x", ingZero.Entries[0].CompressedBytes[:min(8, len(ingZero.Entries[0].CompressedBytes))])
	}

	// 2. Cross-pack vs same-pack whole-entry delta search using real IndexedPacks.
	sharedCore := bytes.Repeat([]byte("cross-pack-delta-search-shared-payload-0123456789abcdef\n"), 48)
	b0, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(append(slices.Clone(sharedCore), []byte("v0\n")...)))
	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(append(slices.Clone(sharedCore), []byte("v1-longer\n")...)))
	b2, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(append(slices.Clone(sharedCore), []byte("v2-longest-tail\n")...)))

	buildIndexedSingleOrMulti := func(packName string, level int, blobs ...object.Blob) *pack.IndexedPack {
		t.Helper()
		st := newStubPackStore(object.SHA1)
		ids := make([]object.ID, len(blobs))
		for i, b := range blobs {
			_ = st.Persist(ctx, b)
			ids[i] = b.ID()
		}
		wOpts := pack.DefaultWriteOptions()
		wOpts.Window = 0 // store whole entries in source pack
		wOpts.CompressionLevel = level
		wr, wErr := pack.Write(ctx, st, ids, wOpts)
		if wErr != nil {
			t.Fatalf("Write(%s): %v", packName, wErr)
		}
		ie := make([]pack.IndexEntry, len(wr.Entries))
		for i, e := range wr.Entries {
			ie[i] = pack.IndexEntry{ID: e.ID, Offset: e.Offset, CRC32: e.CRC32, HasCRC32: true}
		}
		idxBytes, iErr := pack.EncodeIndexV2(object.SHA1, ie, wr.PackChecksum)
		if iErr != nil {
			t.Fatalf("EncodeIndexV2(%s): %v", packName, iErr)
		}
		idxView, iErr := pack.OpenIndexView(object.SHA1, idxBytes)
		if iErr != nil {
			t.Fatalf("OpenIndexView(%s): %v", packName, iErr)
		}
		ipOpts := pack.DefaultIndexedPackOptions()
		ipOpts.PackName = packName
		ip, oErr := pack.OpenIndexedPack(bytes.NewReader(wr.PackBytes), int64(len(wr.PackBytes)), idxView, ipOpts)
		if oErr != nil {
			t.Fatalf("OpenIndexedPack(%s): %v", packName, oErr)
		}
		return ip
	}

	// Same non-empty SourcePackID ("pack-same" vs "pack-same"): whole entries must NOT deltify when ReuseDeltas=true,
	// whereas ReuseDeltas=false (--no-reuse-delta) MUST recompute deltas across same-pack whole entries!
	samePack := buildIndexedSingleOrMulti("pack-same", zlibstream.DefaultCompression, b0, b1)
	sameRes, err := pack.Write(ctx, samePack, []object.ID{b0.ID(), b1.ID()}, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("Write(samePack, ReuseDeltas=true): %v", err)
	}
	for _, e := range sameRes.Entries {
		if e.IsDelta {
			t.Fatalf("expected same-pack whole entries not to re-deltify when ReuseDeltas=true, got delta for %s -> %s", e.ID, e.BaseID)
		}
	}
	noReuseDeltaOpts := pack.DefaultWriteOptions()
	noReuseDeltaOpts.ReuseDeltas = false
	sameRecomputedRes, err := pack.Write(ctx, samePack, []object.ID{b0.ID(), b1.ID()}, noReuseDeltaOpts)
	if err != nil {
		t.Fatalf("Write(samePack, ReuseDeltas=false): %v", err)
	}
	sawRecomputedDelta := false
	for _, e := range sameRecomputedRes.Entries {
		if e.IsDelta {
			sawRecomputedDelta = true
		}
	}
	if !sawRecomputedDelta {
		t.Fatalf("expected ReuseObjects=true, ReuseDeltas=false to compute fresh delta across same-pack whole entries: %+v", sameRecomputedRes.Entries)
	}

	// Distinct SourcePackIDs ("pack-a" vs "pack-b"): whole entries MUST deltify across packs!
	packA := buildIndexedSingleOrMulti("pack-a", zlibstream.DefaultCompression, b0)
	packB := buildIndexedSingleOrMulti("pack-b", zlibstream.DefaultCompression, b1)
	packC := buildIndexedSingleOrMulti("pack-c", zlibstream.NoCompression, b2) // level 0 so raw reuse is distinguishable from level 9!
	seC, availC, err := packC.ReadStoredEntry(ctx, b2.ID())
	if err != nil || !availC || seC.SourcePackID != "pack-c" {
		t.Fatalf("packC.ReadStoredEntry: avail=%v src=%q err=%v", availC, seC.SourcePackID, err)
	}
	wantLevel0CompSize := seC.CompressedSize
	_ = seC.Close()

	crossUnion := &testMultiStore{format: object.SHA1, members: []object.Reader{packA, packB, packC}}
	crossRes, err := pack.Write(ctx, crossUnion, []object.ID{b0.ID(), b1.ID(), b2.ID()}, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("Write(crossUnion): %v", err)
	}
	byID := make(map[object.ID]pack.WrittenEntry, len(crossRes.Entries))
	for _, e := range crossRes.Entries {
		byID[e.ID] = e
	}
	if byID[b0.ID()].IsDelta {
		t.Fatalf("expected b0 to remain whole base, got %+v", byID[b0.ID()])
	}
	if !byID[b1.ID()].IsDelta || !byID[b2.ID()].IsDelta {
		t.Fatalf("expected cross-pack deltas for b1 and b2, got b1=%+v b2=%+v", byID[b1.ID()], byID[b2.ID()])
	}
	if _, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(crossRes.PackBytes), pack.DefaultIngestOptions()); err != nil {
		t.Fatalf("Ingest(crossRes): %v", err)
	}

	// 3. Depth=1 rejects the 2nd hop (b2 -> b1 -> b0) in sanitizeDeltaChains and MUST restore
	//    useStoredWhole=true on b2 so pack-c's level-0 zlib stream is reused verbatim instead of
	//    re-encoding at CompressionLevel=9, while pack-b's pin is released when b1's delta wins!
	depth1Opts := pack.DefaultWriteOptions()
	depth1Opts.Depth = 1
	depth1Opts.CompressionLevel = zlibstream.BestCompression
	depth1Res, err := pack.Write(ctx, crossUnion, []object.ID{b0.ID(), b1.ID(), b2.ID()}, depth1Opts)
	if err != nil {
		t.Fatalf("Write(depth=1): %v", err)
	}
	d1ByID := make(map[object.ID]pack.WrittenEntry, len(depth1Res.Entries))
	for _, e := range depth1Res.Entries {
		d1ByID[e.ID] = e
	}
	if !d1ByID[b1.ID()].IsDelta || d1ByID[b1.ID()].BaseID != b0.ID() {
		t.Fatalf("expected b1 to remain depth-1 delta against b0, got %+v", d1ByID[b1.ID()])
	}
	if d1ByID[b2.ID()].IsDelta {
		t.Fatalf("expected b2's depth-2 delta to be cleared under Depth=1, got %+v", d1ByID[b2.ID()])
	}
	if d1ByID[b2.ID()].CompressedSize != wantLevel0CompSize {
		t.Fatalf("expected restored useStoredWhole to reuse level-0 stored stream (%d bytes), got %d bytes", wantLevel0CompSize, d1ByID[b2.ID()].CompressedSize)
	}
	if _, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(depth1Res.PackBytes), pack.DefaultIngestOptions()); err != nil {
		t.Fatalf("Ingest(depth1Res): %v", err)
	}

	// 4. Pin release on winning cross-pack delta + anonymous ("") SourcePackID admission.
	b0Raw, _ := object.ReadAll(ctx, b0)
	b1Raw, _ := object.ReadAll(ctx, b1)
	pinStore := &stubStoredEntryReader{
		format: object.SHA1,
		pins:   newTestPackPinRegistry(),
		objs:   map[object.ID]object.Object{b0.ID(): b0, b1.ID(): b1},
		packed: map[object.ID]stubPackedEntry{
			b0.ID(): {packID: "", kind: object.KindBlob, size: uint64(len(b0Raw)), compressed: compressZlibTest(t, b0Raw)},
			b1.ID(): {packID: "", kind: object.KindBlob, size: uint64(len(b1Raw)), compressed: compressZlibTest(t, b1Raw)},
		},
	}
	anonRes, err := pack.Write(ctx, pinStore, []object.ID{b0.ID(), b1.ID()}, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("Write(anon pinStore): %v", err)
	}
	if pinStore.pins.HasActivePins("") {
		t.Fatalf("expected all pins released after Write with cross-pack delta")
	}
	sawAnonDelta := false
	for _, e := range anonRes.Entries {
		if e.IsDelta {
			sawAnonDelta = true
		}
	}
	if !sawAnonDelta {
		t.Fatalf("expected anonymous (empty SourcePackID) whole entries to admit delta search")
	}

	// 5. StoredEntry exceeding MaxEntryUncompressedSize closes stream and releases pin on WritingOverflowError.
	overflowStore := &stubStoredEntryReader{
		format: object.SHA1,
		pins:   newTestPackPinRegistry(),
		objs:   map[object.ID]object.Object{b0.ID(): b0},
		packed: map[object.ID]stubPackedEntry{
			b0.ID(): {packID: "pack-overflow", kind: object.KindBlob, size: pack.MaxEntryUncompressedSize + 1, compressed: compressZlibTest(t, b0Raw)},
		},
	}
	if _, err := pack.Write(ctx, overflowStore, []object.ID{b0.ID()}, pack.DefaultWriteOptions()); !errors.Is(err, pack.ErrWritingOverflow) {
		t.Fatalf("Write(overflow StoredEntry) = %v, want ErrWritingOverflow", err)
	}
	if overflowStore.pins.HasActivePins("pack-overflow") {
		t.Fatalf("expected pin on pack-overflow released when StoredEntry exceeds MaxEntryUncompressedSize")
	}
}

func TestRapidCrossPackDeltaSelection(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		baseChunk := rapid.SliceOfN(rapid.Byte(), 128, 256).Draw(rt, "baseChunk")
		tail1 := rapid.SliceOfN(rapid.Byte(), 1, 24).Draw(rt, "tail1")
		tail2 := rapid.SliceOfN(rapid.Byte(), 25, 48).Draw(rt, "tail2")
		p1 := append(slices.Clone(baseChunk), tail1...)
		p2 := append(slices.Clone(baseChunk), tail2...)

		b1, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(p1))
		b2, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(p2))
		if b1.ID() == b2.ID() {
			return
		}

		samePack := rapid.Bool().Draw(rt, "samePack")
		packID2 := "pack-2"
		if samePack {
			packID2 = "pack-1"
		}
		pinStore := &stubStoredEntryReader{
			format: object.SHA1,
			pins:   newTestPackPinRegistry(),
			objs:   map[object.ID]object.Object{b1.ID(): b1, b2.ID(): b2},
			packed: map[object.ID]stubPackedEntry{
				b1.ID(): {packID: "pack-1", kind: object.KindBlob, size: uint64(len(p1)), compressed: compressZlibTest(t, p1)},
				b2.ID(): {packID: packID2, kind: object.KindBlob, size: uint64(len(p2)), compressed: compressZlibTest(t, p2)},
			},
		}

		opts := pack.DefaultWriteOptions()
		opts.CompressionLevel = rapid.IntRange(-1, 9).Draw(rt, "level")
		wRes, err := pack.Write(ctx, pinStore, []object.ID{b1.ID(), b2.ID()}, opts)
		if err != nil {
			rt.Fatalf("Write: %v", err)
		}
		if pinStore.pins.HasActivePins("pack-1") || pinStore.pins.HasActivePins("pack-2") {
			rt.Fatalf("leaked active pins after Write")
		}
		anyDelta := false
		for _, e := range wRes.Entries {
			if e.IsDelta {
				anyDelta = true
			}
		}
		if samePack && anyDelta {
			rt.Fatalf("samePack=true unexpectedly emitted a delta: %+v", wRes.Entries)
		}
		if !samePack && !anyDelta {
			rt.Fatalf("samePack=false failed to deltify cross-pack pair: %+v", wRes.Entries)
		}
		dst := newStubPackStore(object.SHA1)
		if _, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(wRes.PackBytes), pack.IngestOptions{Store: dst}); err != nil {
			rt.Fatalf("Ingest: %v", err)
		}
	})
}

// cursorScramblingRandomAccessSink simulates Windows os.File behavior where
// ReadAt/WriteAt alters the sequential Write cursor, proving WriteSplitTo
// never relies on sequential Write after random-access header/hash operations.
type cursorScramblingRandomAccessSink struct {
	memRandomAccessStorage
	cursor int64
	closed bool
}

func (s *cursorScramblingRandomAccessSink) Write(p []byte) (int, error) {
	if s.closed {
		return 0, fs.ErrClosed
	}
	n, err := s.memRandomAccessStorage.WriteAt(p, s.cursor)
	s.cursor += int64(n)
	return n, err
}

func (s *cursorScramblingRandomAccessSink) WriteAt(p []byte, off int64) (int, error) {
	if s.closed {
		return 0, fs.ErrClosed
	}
	s.cursor = 0 // clobber sequential cursor like Windows ReadFile/WriteFile OVERLAPPED
	return s.memRandomAccessStorage.WriteAt(p, off)
}

func (s *cursorScramblingRandomAccessSink) ReadAt(p []byte, off int64) (int, error) {
	s.cursor = 0 // clobber sequential cursor
	return s.memRandomAccessStorage.ReadAt(p, off)
}

func (s *cursorScramblingRandomAccessSink) Close() error {
	s.closed = true
	return nil
}

type nopCloseBuffer struct {
	bytes.Buffer
}

func (*nopCloseBuffer) Close() error { return nil }

func TestOpenWriterWriteToAndWriteSplitToSinks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	src, ids := buildSampleGraph(t, object.SHA1)

	// 1. OpenWriter returns WrittenPackStream with EntryCount, WrittenEntries, PackChecksum, and fs.ErrClosed after Close.
	ws, err := pack.OpenWriter(ctx, src, ids, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("OpenWriter: %v", err)
	}
	streamedBytes, err := io.ReadAll(ws)
	if err != nil {
		t.Fatalf("ReadAll(OpenWriter): %v", err)
	}
	if len(ws.WrittenEntries()) != len(ids) {
		t.Fatalf("len(ws.WrittenEntries()) = %d, want %d", len(ws.WrittenEntries()), len(ids))
	}
	if err := ws.Close(); err != nil {
		t.Fatalf("ws.Close: %v", err)
	}
	var b [1]byte
	if _, err := ws.Read(b[:]); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("ws.Read after Close = %v, want fs.ErrClosed", err)
	}

	// 2. WriteTo streams identical pack bytes and metadata to an io.Writer.
	var outBuf bytes.Buffer
	wtRes, err := pack.WriteTo(ctx, &outBuf, src, ids, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	if !bytes.Equal(outBuf.Bytes(), streamedBytes) || wtRes.PackChecksum != ws.PackChecksum() || wtRes.ByteCount != uint64(len(streamedBytes)) {
		t.Fatalf("WriteTo mismatch: bytesEqual=%v sum=%s wantSum=%s", bytes.Equal(outBuf.Bytes(), streamedBytes), wtRes.PackChecksum, ws.PackChecksum())
	}

	// 3. WriteSplitTo over both cursor-scrambling random-access sinks and plain non-seekable sinks.
	splitOpts := pack.DefaultWriteOptions()
	splitOpts.MaxPackSize = 150
	memSplit, err := pack.WriteSplit(ctx, src, ids, splitOpts)
	if err != nil || len(memSplit.Packs) < 2 {
		t.Fatalf("WriteSplit: err=%v count=%d", err, len(memSplit.Packs))
	}

	var raSinks []*cursorScramblingRandomAccessSink
	raResults, err := pack.WriteSplitTo(ctx, func(_ int) (io.WriteCloser, error) {
		sk := &cursorScramblingRandomAccessSink{}
		raSinks = append(raSinks, sk)
		return sk, nil
	}, src, ids, splitOpts)
	if err != nil {
		t.Fatalf("WriteSplitTo(random-access): %v", err)
	}
	if len(raResults) != len(memSplit.Packs) {
		t.Fatalf("WriteSplitTo(random-access) count = %d, want %d", len(raResults), len(memSplit.Packs))
	}
	for i, sr := range raResults {
		if !bytes.Equal(raSinks[i].data, memSplit.Packs[i].PackBytes) || sr.PackChecksum != memSplit.Packs[i].PackChecksum {
			t.Fatalf("split %d random-access sink mismatch", i)
		}
		if _, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(raSinks[i].data), pack.DefaultIngestOptions()); err != nil {
			t.Fatalf("Ingest(raSinks[%d]): %v", i, err)
		}
	}

	var bufSinks []*nopCloseBuffer
	bufResults, err := pack.WriteSplitTo(ctx, func(_ int) (io.WriteCloser, error) {
		sk := &nopCloseBuffer{}
		bufSinks = append(bufSinks, sk)
		return sk, nil
	}, src, ids, splitOpts)
	if err != nil {
		t.Fatalf("WriteSplitTo(non-seekable): %v", err)
	}
	if len(bufResults) != len(memSplit.Packs) {
		t.Fatalf("WriteSplitTo(non-seekable) count = %d, want %d", len(bufResults), len(memSplit.Packs))
	}
	for i, sr := range bufResults {
		if !bytes.Equal(bufSinks[i].Bytes(), memSplit.Packs[i].PackBytes) || sr.PackChecksum != memSplit.Packs[i].PackChecksum {
			t.Fatalf("split %d non-seekable sink mismatch", i)
		}
	}
}

func TestWriteRejectsCorruptCustomStoredEntryStream(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	baseData := bytes.Repeat([]byte("base-line-content\n"), 8)
	childData := append(bytes.Clone(baseData), []byte("child-tail\n")...)
	baseBlob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(baseData))
	if err != nil {
		t.Fatal(err)
	}
	childBlob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(childData))
	if err != nil {
		t.Fatal(err)
	}
	validDelta := delta.Encode(baseData, childData)
	_, _, hdrLen, err := delta.InspectSizes(validDelta, 0)
	if err != nil {
		t.Fatal(err)
	}
	wrongTargetDelta := delta.Encode(baseData, []byte("wrong-target-size"))
	wrongBaseDelta := delta.Encode([]byte("wrong-base"), childData)
	badOpcodeDelta := append(slices.Clone(validDelta[:hdrLen]), 0x00)

	cases := []struct {
		name  string
		ids   []object.ID
		entry stubPackedEntry
	}{
		{
			name: "non-zlib compressed bytes",
			ids:  []object.ID{baseBlob.ID()},
			entry: stubPackedEntry{
				packID:     "pack-custom",
				kind:       object.KindBlob,
				size:       uint64(len(baseData)),
				uncompSize: uint64(len(baseData)),
				compressed: []byte("not-a-valid-zlib-stream"),
			},
		},
		{
			name: "valid zlib inflated length disagrees with UncompressedSize",
			ids:  []object.ID{baseBlob.ID()},
			entry: stubPackedEntry{
				packID:     "pack-custom",
				kind:       object.KindBlob,
				size:       uint64(len(baseData)),
				uncompSize: uint64(len(baseData)),
				compressed: compressZlibTest(t, []byte("short-inflated")),
			},
		},
		{
			name: "valid zlib delta target size disagrees with ObjectSize",
			ids:  []object.ID{baseBlob.ID(), childBlob.ID()},
			entry: stubPackedEntry{
				packID:     "pack-custom",
				kind:       object.KindBlob,
				size:       uint64(len(childData)),
				uncompSize: uint64(len(wrongTargetDelta)),
				isDelta:    true,
				baseID:     baseBlob.ID(),
				compressed: compressZlibTest(t, wrongTargetDelta),
			},
		},
		{
			name: "valid zlib delta source size disagrees with base object size",
			ids:  []object.ID{baseBlob.ID(), childBlob.ID()},
			entry: stubPackedEntry{
				packID:     "pack-custom",
				kind:       object.KindBlob,
				size:       uint64(len(childData)),
				uncompSize: uint64(len(wrongBaseDelta)),
				isDelta:    true,
				baseID:     baseBlob.ID(),
				compressed: compressZlibTest(t, wrongBaseDelta),
			},
		},
		{
			name: "valid zlib delta reserved 0x00 opcode with matching header sizes",
			ids:  []object.ID{baseBlob.ID(), childBlob.ID()},
			entry: stubPackedEntry{
				packID:     "pack-custom",
				kind:       object.KindBlob,
				size:       uint64(len(childData)),
				uncompSize: uint64(len(badOpcodeDelta)),
				isDelta:    true,
				baseID:     baseBlob.ID(),
				compressed: compressZlibTest(t, badOpcodeDelta),
			},
		},
		{
			name: "valid zlib delta instructions truncated",
			ids:  []object.ID{baseBlob.ID(), childBlob.ID()},
			entry: stubPackedEntry{
				packID:     "pack-custom",
				kind:       object.KindBlob,
				size:       uint64(len(childData)),
				uncompSize: 1,
				isDelta:    true,
				baseID:     baseBlob.ID(),
				compressed: compressZlibTest(t, []byte{0x01}),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			targetID := tc.ids[len(tc.ids)-1]
			reader := &stubStoredEntryReader{
				format: object.SHA1,
				pins:   newTestPackPinRegistry(),
				objs: map[object.ID]object.Object{
					baseBlob.ID():  baseBlob,
					childBlob.ID(): childBlob,
				},
				packed: map[object.ID]stubPackedEntry{
					targetID: tc.entry,
				},
			}

			if _, err := pack.Write(ctx, reader, tc.ids, pack.DefaultWriteOptions()); !errors.Is(err, object.ErrCorrupt) {
				t.Fatalf("pack.Write(%s) = %v, want ErrCorrupt", tc.name, err)
			}

			ws, err := pack.OpenWriter(ctx, reader, tc.ids, pack.DefaultWriteOptions())
			if err != nil {
				if !errors.Is(err, object.ErrCorrupt) {
					t.Fatalf("pack.OpenWriter(%s) = %v, want ErrCorrupt", tc.name, err)
				}
				return
			}
			defer func() { _ = ws.Close() }()
			if _, err := io.ReadAll(ws); !errors.Is(err, object.ErrCorrupt) {
				t.Fatalf("ReadAll(OpenWriter(%s)) = %v, want ErrCorrupt", tc.name, err)
			}
		})
	}
}

type failingWriteSink struct {
	writeErr   error
	closeErr   error
	shortWrite bool
}

func (s *failingWriteSink) Write(p []byte) (int, error) {
	if s.writeErr != nil {
		return 0, s.writeErr
	}
	if s.shortWrite && len(p) > 0 {
		return len(p) - 1, nil
	}
	return len(p), nil
}

func (s *failingWriteSink) Close() error { return s.closeErr }

type failingRandomAccessSink struct {
	memRandomAccessStorage
	pos      int64
	writeErr error
	closeErr error
}

func (s *failingRandomAccessSink) Write(p []byte) (int, error) {
	if s.writeErr != nil {
		return 0, s.writeErr
	}
	n, err := s.memRandomAccessStorage.WriteAt(p, s.pos)
	s.pos += int64(n)
	return n, err
}

func (s *failingRandomAccessSink) WriteAt(p []byte, off int64) (int, error) {
	if s.writeErr != nil {
		return 0, s.writeErr
	}
	return s.memRandomAccessStorage.WriteAt(p, off)
}

func (s *failingRandomAccessSink) Close() error { return s.closeErr }

func TestWriteToAndWriteSplitToSinkErrorClassificationAndCancellation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srcStore, ids := buildSampleGraph(t, object.SHA1)

	diskBoom := errors.New("disk full")

	// 1. WriteTo classifies sink write errors and short writes as StorageFailureError while preserving context.Canceled.
	if _, err := pack.WriteTo(ctx, &failingWriteSink{writeErr: diskBoom}, srcStore, ids, pack.DefaultWriteOptions()); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("WriteTo(diskBoom) = %v, want ErrStorageFailure", err)
	}
	if _, err := pack.WriteTo(ctx, &failingWriteSink{shortWrite: true}, srcStore, ids, pack.DefaultWriteOptions()); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("WriteTo(shortWrite) = %v, want ErrStorageFailure", err)
	}
	if _, err := pack.WriteTo(ctx, &failingWriteSink{writeErr: context.Canceled}, srcStore, ids, pack.DefaultWriteOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("WriteTo(context.Canceled) = %v, want context.Canceled", err)
	}

	// 2. WriteSplitTo classifies sink write/close errors and preserves context.Canceled identically across MaxPackSize == 0 and > 0.
	for _, maxSize := range []int64{0, 1 << 20} {
		opts := pack.DefaultWriteOptions()
		opts.MaxPackSize = maxSize

		if _, err := pack.WriteSplitTo(ctx, func(int) (io.WriteCloser, error) {
			return &failingWriteSink{writeErr: diskBoom}, nil
		}, srcStore, ids, opts); !errors.Is(err, object.ErrStorageFailure) {
			t.Fatalf("WriteSplitTo(max=%d, write diskBoom) = %v, want ErrStorageFailure", maxSize, err)
		}
		if _, err := pack.WriteSplitTo(ctx, func(int) (io.WriteCloser, error) {
			return &failingWriteSink{closeErr: diskBoom}, nil
		}, srcStore, ids, opts); !errors.Is(err, object.ErrStorageFailure) {
			t.Fatalf("WriteSplitTo(max=%d, close diskBoom) = %v, want ErrStorageFailure", maxSize, err)
		}
		if _, err := pack.WriteSplitTo(ctx, func(int) (io.WriteCloser, error) {
			return &failingWriteSink{writeErr: context.Canceled}, nil
		}, srcStore, ids, opts); !errors.Is(err, context.Canceled) {
			t.Fatalf("WriteSplitTo(max=%d, write context.Canceled) = %v, want context.Canceled", maxSize, err)
		}
		if _, err := pack.WriteSplitTo(ctx, func(int) (io.WriteCloser, error) {
			return &failingWriteSink{closeErr: context.DeadlineExceeded}, nil
		}, srcStore, ids, opts); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("WriteSplitTo(max=%d, close DeadlineExceeded) = %v, want DeadlineExceeded", maxSize, err)
		}
	}

	// 3. Random-access sink path (MaxPackSize > 0) also preserves context.Canceled on WriteAt/Close.
	raOpts := pack.DefaultWriteOptions()
	raOpts.MaxPackSize = 1 << 20
	if _, err := pack.WriteSplitTo(ctx, func(int) (io.WriteCloser, error) {
		return &failingRandomAccessSink{writeErr: context.Canceled}, nil
	}, srcStore, ids, raOpts); !errors.Is(err, context.Canceled) {
		t.Fatalf("WriteSplitTo(randomAccess write context.Canceled) = %v, want context.Canceled", err)
	}
	if _, err := pack.WriteSplitTo(ctx, func(int) (io.WriteCloser, error) {
		return &failingRandomAccessSink{closeErr: context.Canceled}, nil
	}, srcStore, ids, raOpts); !errors.Is(err, context.Canceled) {
		t.Fatalf("WriteSplitTo(randomAccess close context.Canceled) = %v, want context.Canceled", err)
	}
}

func TestWriteSinglePackReuseShortCircuitAndMultiPackPathWalkPartitioning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	b1, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(strings.Repeat("shared-prefix-line\n", 40)+"version-1\n"))
	if err != nil {
		t.Fatal(err)
	}
	b2, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(strings.Repeat("shared-prefix-line\n", 40)+"version-2\n"))
	if err != nil {
		t.Fatal(err)
	}
	bOther, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(strings.Repeat("shared-prefix-line\n", 40)+"other-path\n"))
	if err != nil {
		t.Fatal(err)
	}

	// 1. Single-pack full reuse (same non-empty SourcePackID on whole stored entries):
	// delta search must short-circuit without decompressing/re-deltifying same-pack whole entries.
	comp1 := compressZlibTest(t, []byte(strings.Repeat("shared-prefix-line\n", 40)+"version-1\n"))
	comp2 := compressZlibTest(t, []byte(strings.Repeat("shared-prefix-line\n", 40)+"version-2\n"))
	samePackReader := &stubStoredEntryReader{
		format: object.SHA1,
		pins:   newTestPackPinRegistry(),
		objs: map[object.ID]object.Object{
			b1.ID(): b1,
			b2.ID(): b2,
		},
		packed: map[object.ID]stubPackedEntry{
			b1.ID(): {packID: "pack-single", kind: object.KindBlob, size: uint64(len(strings.Repeat("shared-prefix-line\n", 40) + "version-1\n")), compressed: comp1},
			b2.ID(): {packID: "pack-single", kind: object.KindBlob, size: uint64(len(strings.Repeat("shared-prefix-line\n", 40) + "version-2\n")), compressed: comp2},
		},
	}
	opts := pack.DefaultWriteOptions()
	opts.ReuseObjects = true
	opts.ReuseDeltas = true
	opts.PathWalk = true
	opts.PathHints = map[object.ID]string{
		b1.ID(): "pkg/a.txt",
		b2.ID(): "pkg/a.txt",
	}
	resSame, err := pack.Write(ctx, samePackReader, []object.ID{b1.ID(), b2.ID()}, opts)
	if err != nil {
		t.Fatalf("pack.Write(single-pack reuse): %v", err)
	}
	for _, we := range resSame.Entries {
		if we.IsDelta {
			t.Fatalf("expected zero deltas across same-pack reused whole entries, got %+v", we)
		}
	}

	// 2. Multi-pack PathWalk reuse: b1 in pack-A and b2 in pack-B at the same path deltify,
	// while bOther at a distinct path remains whole without cross-path deltification.
	compOther := compressZlibTest(t, []byte(strings.Repeat("shared-prefix-line\n", 40)+"other-path\n"))
	multiPackReader := &stubStoredEntryReader{
		format: object.SHA1,
		pins:   newTestPackPinRegistry(),
		objs: map[object.ID]object.Object{
			b1.ID():     b1,
			b2.ID():     b2,
			bOther.ID(): bOther,
		},
		packed: map[object.ID]stubPackedEntry{
			b1.ID():     {packID: "pack-A", kind: object.KindBlob, size: uint64(len(strings.Repeat("shared-prefix-line\n", 40) + "version-1\n")), compressed: comp1},
			b2.ID():     {packID: "pack-B", kind: object.KindBlob, size: uint64(len(strings.Repeat("shared-prefix-line\n", 40) + "version-2\n")), compressed: comp2},
			bOther.ID(): {packID: "pack-C", kind: object.KindBlob, size: uint64(len(strings.Repeat("shared-prefix-line\n", 40) + "other-path\n")), compressed: compOther},
		},
	}
	optsMulti := opts
	optsMulti.PathHints = map[object.ID]string{
		b1.ID():     "pkg/a.txt",
		b2.ID():     "pkg/a.txt",
		bOther.ID(): "pkg/other.txt",
	}
	resMulti, err := pack.Write(ctx, multiPackReader, []object.ID{b1.ID(), b2.ID(), bOther.ID()}, optsMulti)
	if err != nil {
		t.Fatalf("pack.Write(multi-pack pathWalk): %v", err)
	}
	deltaCount := 0
	for _, we := range resMulti.Entries {
		if we.ID == bOther.ID() && we.IsDelta {
			t.Fatalf("bOther at distinct path must not deltify under PathWalk: %+v", we)
		}
		if we.IsDelta {
			deltaCount++
		}
	}
	if deltaCount != 1 {
		t.Fatalf("multi-pack same-path deltaCount = %d, want 1", deltaCount)
	}
}
