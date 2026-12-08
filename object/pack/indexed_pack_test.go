package pack_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/lib/zlibstream"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"pgregory.net/rapid"
)

func TestIndexedPackHeaderLazyObjectAndStreamingOpen(t *testing.T) {
	ctx := context.Background()
	st := newStubPackStore(object.SHA1)
	largePayload := bytes.Repeat([]byte("header-lazy-streaming-pack-entry-line-0123456789abcdef\n"), 2000)
	b1, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(largePayload))
	if err != nil {
		t.Fatal(err)
	}
	b2, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(append(slices.Clone(largePayload), []byte("delta-child-suffix\n")...)))
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Persist(ctx, b1, b2)

	wRes, err := pack.Write(ctx, st, []object.ID{b1.ID(), b2.ID()}, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	idxEntries := make([]pack.IndexEntry, len(wRes.Entries))
	for i, e := range wRes.Entries {
		idxEntries[i] = pack.IndexEntry{ID: e.ID, Offset: e.Offset, CRC32: e.CRC32, HasCRC32: true}
	}
	idxBytes, err := pack.EncodeIndexV2(object.SHA1, idxEntries, wRes.PackChecksum)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := pack.DecodeIndex(object.SHA1, idxBytes)
	if err != nil {
		t.Fatal(err)
	}

	cr := &byteCountingReaderAt{r: bytes.NewReader(wRes.PackBytes)}
	lazyOpts := pack.DefaultIndexedPackOptions()
	if lazyOpts.DeltaBaseCacheBytes != pack.DefaultDeltaBaseCacheBytes {
		t.Fatalf("DefaultIndexedPackOptions().DeltaBaseCacheBytes = %d, want %d", lazyOpts.DeltaBaseCacheBytes, pack.DefaultDeltaBaseCacheBytes)
	}
	lazyOpts.PackName = "lazy.pack"
	ip, err := pack.OpenIndexedPack(cr, int64(len(wRes.PackBytes)), idx, lazyOpts)
	if err != nil {
		t.Fatal(err)
	}

	// Nil io.ReaderAt panics as misuse; nil Closer and ExternalBaseReader work cleanly.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected nil io.ReaderAt to panic in OpenIndexedPack")
			}
		}()
		_, _ = pack.OpenIndexedPack(nil, int64(len(wRes.PackBytes)), idx, pack.DefaultIndexedPackOptions())
	}()
	tnIP, err := pack.OpenIndexedPack(bytes.NewReader(wRes.PackBytes), int64(len(wRes.PackBytes)), idx, pack.IndexedPackOptions{})
	if err != nil {
		t.Fatalf("OpenIndexedPack(zero opts): %v", err)
	}
	if err := tnIP.Close(); err != nil {
		t.Fatalf("Close(nil Closer): %v", err)
	}

	// Object() + Size() must inspect only header bytes without inflating the full payload.
	cr.bytes = 0
	obj1, err := ip.Object(ctx, b1.ID())
	if err != nil {
		t.Fatal(err)
	}
	afterObjectBytes := cr.bytes
	sz1, err := obj1.Size(ctx)
	if err != nil || sz1 != uint64(len(largePayload)) || obj1.Kind() != object.KindBlob {
		t.Fatalf("unexpected header metadata: kind=%v size=%d err=%v", obj1.Kind(), sz1, err)
	}
	if cr.bytes != afterObjectBytes {
		t.Fatalf("expected O(1) obj.Size(ctx) to read 0 extra bytes, read %d extra bytes", cr.bytes-afterObjectBytes)
	}
	if cr.bytes > 256 {
		t.Fatalf("expected header-lazy Object() to read <= 256 bytes, read %d bytes", cr.bytes)
	}

	// Delta entry Object() + Size() also inspects only delta size varints without reconstructing the full delta!
	cr.bytes = 0
	obj2, err := ip.Object(ctx, b2.ID())
	if err != nil {
		t.Fatal(err)
	}
	sz2, err := obj2.Size(ctx)
	wantSz2, _ := b2.Size(ctx)
	if err != nil || sz2 != wantSz2 {
		t.Fatalf("obj2.Size() = (%d, %v), want %d", sz2, err, wantSz2)
	}
	if cr.bytes > 512 {
		t.Fatalf("expected header-lazy delta Object() to read <= 512 bytes, read %d bytes", cr.bytes)
	}

	// Streaming Open() verifies payload and CRC32.
	for _, want := range []object.Object{b1, b2} {
		got, err := ip.Object(ctx, want.ID())
		if err != nil {
			t.Fatal(err)
		}
		gotBytes, err := object.ReadAll(ctx, got)
		if err != nil {
			t.Fatal(err)
		}
		wantBytes, _ := object.ReadAll(ctx, want)
		if !bytes.Equal(gotBytes, wantBytes) {
			t.Fatalf("payload mismatch for %s", want.ID())
		}
		rc, err := got.Open(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := rc.Close(); err != nil {
			t.Fatalf("rc.Close: %v", err)
		}
		var b [1]byte
		if _, err := rc.Read(b[:]); !errors.Is(err, fs.ErrClosed) {
			t.Fatalf("Read after Close = %v, want fs.ErrClosed", err)
		}
	}

	// Zero-inflate ReadStoredEntry streams raw compressed bytes, returns fs.ErrClosed after Close,
	// and catches compressed-byte CRC32 corruption before io.EOF.
	seValid, avail, err := ip.ReadStoredEntry(ctx, b1.ID())
	if err != nil || !avail {
		t.Fatalf("ReadStoredEntry(b1) = (avail=%v, err=%v)", avail, err)
	}
	rawComp, err := io.ReadAll(seValid.Stream)
	if err != nil || uint64(len(rawComp)) != seValid.CompressedSize {
		t.Fatalf("ReadAll(seValid.Stream) len=%d want=%d err=%v", len(rawComp), seValid.CompressedSize, err)
	}
	_ = seValid.Close()
	var bClosed [1]byte
	if _, err := seValid.Stream.Read(bClosed[:]); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("seValid.Stream.Read after Close = %v, want fs.ErrClosed", err)
	}

	badRaw := slices.Clone(wRes.PackBytes)
	// Flip a compressed payload byte inside the first (non-delta) entry so zero-inflate
	// ReadStoredEntry succeeds on open and detects the CRC32 mismatch on stream read!
	badRaw[wRes.Entries[0].Offset+16] ^= 0xff
	badIP, err := pack.OpenIndexedPack(bytes.NewReader(badRaw), int64(len(badRaw)), idx, lazyOpts)
	if err != nil {
		t.Fatalf("OpenIndexedPack(badRaw): %v", err)
	}
	defer func() { _ = badIP.Close() }()
	seBad, avail, err := badIP.ReadStoredEntry(ctx, wRes.Entries[0].ID)
	if err != nil || !avail {
		t.Fatalf("badIP.ReadStoredEntry = (avail=%v, err=%v)", avail, err)
	}
	_, badStreamErr := io.ReadAll(seBad.Stream)
	_ = seBad.Close()
	if !errors.Is(badStreamErr, object.ErrCorrupt) {
		t.Fatalf("ReadAll(seBad.Stream) = %v, want ErrCorrupt", badStreamErr)
	}
}

type ctxMarkerKey struct{}

type recordingReaderAtContext struct {
	mu          sync.Mutex
	r           io.ReaderAt
	calls       int
	bytes       uint64
	lastLen     int
	lastMarker  string
	injectErr   error
	forbidPlain bool
}

func (c *recordingReaderAtContext) ReadAt(p []byte, off int64) (int, error) {
	if c.forbidPlain {
		return 0, errors.New("unexpected plain ReadAt call when ReaderAtContext is implemented")
	}
	return c.r.ReadAt(p, off)
}

func (c *recordingReaderAtContext) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	c.mu.Lock()
	c.calls++
	c.lastLen = len(p)
	if v, ok := ctx.Value(ctxMarkerKey{}).(string); ok {
		c.lastMarker = v
	}
	inj := c.injectErr
	c.mu.Unlock()
	if inj != nil {
		return 0, inj
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	n, err := c.r.ReadAt(p, off)
	c.mu.Lock()
	if n > 0 {
		c.bytes += uint64(n)
	}
	c.mu.Unlock()
	return n, err
}

func (c *recordingReaderAtContext) resetStats() {
	c.mu.Lock()
	c.calls = 0
	c.bytes = 0
	c.lastLen = 0
	c.lastMarker = ""
	c.mu.Unlock()
}

func TestIndexedPackReaderAtContextCoalescingAndEachInPackOrder(t *testing.T) {
	t.Parallel()
	baseCtx := context.Background()
	st := newStubPackStore(object.SHA1)

	// Build an incompressible ~24 KiB blob (> 4 KiB old buffer, < 256 KiB default chunk)
	// plus two smaller blobs so OID order differs from pack offset order.
	incomp := make([]byte, 24*1024)
	for i := range incomp {
		incomp[i] = byte((i*73 + 19) ^ (i >> 5))
	}
	bBig, _ := object.NewBlob(baseCtx, object.SHA1, object.NewBytesContent(incomp))
	bSmall1, _ := object.NewBlob(baseCtx, object.SHA1, object.NewStringContent("small-entry-one\n"))
	bSmall2, _ := object.NewBlob(baseCtx, object.SHA1, object.NewStringContent("small-entry-two\n"))
	_ = st.Persist(baseCtx, bBig, bSmall1, bSmall2)

	// Emit in both orders until we pick a request order that differs from sorted OID order.
	reqOrder := []object.ID{bBig.ID(), bSmall1.ID(), bSmall2.ID()}
	sortedIDs := slices.Clone(reqOrder)
	object.SortIDs(sortedIDs)
	if slices.Equal(reqOrder, sortedIDs) {
		slices.Reverse(reqOrder)
	}

	wOpts := pack.DefaultWriteOptions()
	wOpts.Window = 0
	wOpts.CompressionLevel = zlibstream.NoCompression
	wRes, err := pack.Write(baseCtx, st, reqOrder, wOpts)
	if err != nil {
		t.Fatalf("Write: %v", err)
	}

	idxEntries := make([]pack.IndexEntry, len(wRes.Entries))
	var bigEntry pack.WrittenEntry
	for i, we := range wRes.Entries {
		idxEntries[i] = pack.IndexEntry{ID: we.ID, Offset: we.Offset, CRC32: we.CRC32, HasCRC32: true}
		if we.ID == bBig.ID() {
			bigEntry = we
		}
	}
	idxBytes, err := pack.EncodeIndexV2(object.SHA1, idxEntries, wRes.PackChecksum)
	if err != nil {
		t.Fatal(err)
	}
	viewIdx, err := pack.OpenIndexView(object.SHA1, idxBytes)
	if err != nil {
		t.Fatal(err)
	}
	revBytes, err := pack.EncodeReverseIndex(viewIdx)
	if err != nil {
		t.Fatal(err)
	}
	if err := viewIdx.AttachReverseIndexView(revBytes); err != nil {
		t.Fatal(err)
	}

	rc := &recordingReaderAtContext{r: bytes.NewReader(wRes.PackBytes), forbidPlain: true}
	ip, err := pack.OpenIndexedPack(rc, int64(len(wRes.PackBytes)), viewIdx, pack.IndexedPackOptions{
		PackName:       "pack-cloud",
		ReadChunkBytes: 0,
	})
	if err != nil {
		t.Fatalf("OpenIndexedPack: %v", err)
	}

	// 1. HeaderAtOffset peeks <= 64 bytes in 1 ReadAtContext call while propagating caller context.
	ctxMarked := context.WithValue(baseCtx, ctxMarkerKey{}, "trace-42")
	rc.resetStats()
	gotKind, gotSz, err := ip.HeaderAtOffset(ctxMarked, bigEntry.Offset)
	if err != nil || gotKind != object.KindBlob || gotSz != uint64(len(incomp)) {
		t.Fatalf("HeaderAtOffset = (%v, %d, %v)", gotKind, gotSz, err)
	}
	if rc.calls != 1 || rc.bytes > 64 || rc.lastMarker != "trace-42" {
		t.Fatalf("HeaderAtOffset stats: calls=%d bytes=%d marker=%q (want 1 call, <=64 bytes, trace-42)", rc.calls, rc.bytes, rc.lastMarker)
	}

	// 2. ReadAtOffset coalesces the entire ~24 KiB entry span into 1 single ReadAtContext call!
	rc.resetStats()
	_, gotPayload, err := ip.ReadAtOffset(ctxMarked, bigEntry.Offset)
	if err != nil || !bytes.Equal(gotPayload, incomp) {
		t.Fatalf("ReadAtOffset err=%v match=%v", err, bytes.Equal(gotPayload, incomp))
	}
	if rc.calls != 1 || rc.lastMarker != "trace-42" {
		t.Fatalf("expected 1 coalesced ReadAtContext call for ReadAtOffset, got %d calls (marker=%q)", rc.calls, rc.lastMarker)
	}

	// 3. OpenAtOffsetForID + io.ReadAll also coalesces the entire ~24 KiB entry into 1 single ReadAtContext call!
	rc.resetStats()
	stream, err := ip.OpenAtOffsetForID(ctxMarked, bBig.ID(), bigEntry.Offset, object.KindBlob, uint64(len(incomp)))
	if err != nil {
		t.Fatalf("OpenAtOffsetForID: %v", err)
	}
	streamedBytes, err := io.ReadAll(stream)
	_ = stream.Close()
	if err != nil || !bytes.Equal(streamedBytes, incomp) {
		t.Fatalf("ReadAll(OpenAtOffsetForID) err=%v", err)
	}
	if rc.calls != 1 {
		t.Fatalf("expected 1 coalesced ReadAtContext call for OpenAtOffsetForID, got %d calls", rc.calls)
	}

	// 4. ReadStoredEntry also coalesces the entire ~24 KiB entry into 1 single ReadAtContext call!
	rc.resetStats()
	se, avail, err := ip.ReadStoredEntry(ctxMarked, bBig.ID())
	if err != nil || !avail || se.SourcePackID != "pack-cloud" {
		t.Fatalf("ReadStoredEntry = (avail=%v, src=%q, err=%v)", avail, se.SourcePackID, err)
	}
	_ = se.Close()
	if rc.calls != 1 {
		t.Fatalf("expected 1 coalesced ReadAtContext call for ReadStoredEntry, got %d calls", rc.calls)
	}

	// 5. Explicit smaller ReadChunkBytes: 4096 splits the ~24 KiB entry across multiple 4 KiB calls.
	ipSmallChunk, err := pack.OpenIndexedPack(rc, int64(len(wRes.PackBytes)), viewIdx, pack.IndexedPackOptions{ReadChunkBytes: 4096})
	if err != nil {
		t.Fatal(err)
	}
	rc.resetStats()
	if _, gotP2, err := ipSmallChunk.ReadAtOffset(ctxMarked, bigEntry.Offset); err != nil || !bytes.Equal(gotP2, incomp) {
		t.Fatalf("ipSmallChunk.ReadAtOffset: %v", err)
	}
	if rc.calls < 6 || rc.lastLen > 4096 {
		t.Fatalf("expected >= 6 calls of <= 4096 bytes with ReadChunkBytes=4096, got calls=%d lastLen=%d", rc.calls, rc.lastLen)
	}

	// 6. Context errors from ReadAtContext must propagate unwrapped (never StorageFailureError or CorruptError).
	for _, ctxErr := range []error{context.Canceled, context.DeadlineExceeded} {
		rc.mu.Lock()
		rc.injectErr = ctxErr
		rc.mu.Unlock()

		if _, err := pack.OpenIndexedPack(rc, int64(len(wRes.PackBytes)), viewIdx, pack.DefaultIndexedPackOptions()); !errors.Is(err, ctxErr) || errors.Is(err, pack.ErrInvalid) || errors.Is(err, object.ErrStorageFailure) {
			t.Fatalf("OpenIndexedPack(%v) = %v, want unwrapped %v", ctxErr, err, ctxErr)
		}
		if _, _, err := ip.HeaderAtOffset(baseCtx, bigEntry.Offset); !errors.Is(err, ctxErr) || errors.Is(err, object.ErrStorageFailure) || errors.Is(err, object.ErrCorrupt) {
			t.Fatalf("HeaderAtOffset(%v) = %v, want unwrapped %v", ctxErr, err, ctxErr)
		}
		if _, err := ip.Object(baseCtx, bBig.ID()); !errors.Is(err, ctxErr) || errors.Is(err, object.ErrStorageFailure) || errors.Is(err, object.ErrCorrupt) {
			t.Fatalf("Object(%v) = %v, want unwrapped %v", ctxErr, err, ctxErr)
		}
		if _, _, err := ip.ReadAtOffset(baseCtx, bigEntry.Offset); !errors.Is(err, ctxErr) || errors.Is(err, object.ErrStorageFailure) || errors.Is(err, object.ErrCorrupt) {
			t.Fatalf("ReadAtOffset(%v) = %v, want unwrapped %v", ctxErr, err, ctxErr)
		}
		if _, _, err := ip.ReadStoredEntry(baseCtx, bBig.ID()); !errors.Is(err, ctxErr) || errors.Is(err, object.ErrStorageFailure) || errors.Is(err, object.ErrCorrupt) {
			t.Fatalf("ReadStoredEntry(%v) = %v, want unwrapped %v", ctxErr, err, ctxErr)
		}
	}
	rc.mu.Lock()
	rc.injectErr = nil
	rc.mu.Unlock()

	// 7. EachInPackOrder visits entries in ascending pack byte-offset order (matching reqOrder, not sortedIDs).
	var gotPackOrder []object.ID
	if err := ip.EachInPackOrder(baseCtx, func(id object.ID) error {
		gotPackOrder = append(gotPackOrder, id)
		return nil
	}); err != nil {
		t.Fatalf("EachInPackOrder: %v", err)
	}
	if !slices.Equal(gotPackOrder, reqOrder) {
		t.Fatalf("EachInPackOrder = %v, want %v (sorted=%v)", gotPackOrder, reqOrder, sortedIDs)
	}
	cancCtx, cancel := context.WithCancel(baseCtx)
	cancel()
	if err := ip.EachInPackOrder(cancCtx, func(object.ID) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("EachInPackOrder(cancelled) = %v, want context.Canceled", err)
	}
}

func TestIndexedPackDeltaBaseCacheLRUDepthAndMutationIsolation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newStubPackStore(object.SHA1)

	// Build a strict 4-hop delta chain B0 <- D1 <- D2 <- D3 <- D4 with Window=1.
	core := bytes.Repeat([]byte("delta-base-cache-chain-line-0123456789abcdef\n"), 40)
	chainBlobs := make([]object.Blob, 5)
	chainIDs := make([]object.ID, 5)
	for i := range chainBlobs {
		payload := append(slices.Clone(core), bytes.Repeat([]byte{byte('A' + i)}, (i+1)*12)...)
		b, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(payload))
		if err != nil {
			t.Fatal(err)
		}
		_ = st.Persist(ctx, b)
		chainBlobs[i] = b
		chainIDs[i] = b.ID()
	}

	wOpts := pack.DefaultWriteOptions()
	wOpts.Window = 1 // force strict linear chain B0 <- D1 <- D2 <- D3 <- D4
	wRes, err := pack.Write(ctx, st, chainIDs, wOpts)
	if err != nil {
		t.Fatalf("Write chain: %v", err)
	}
	idxEntries := make([]pack.IndexEntry, len(wRes.Entries))
	offByID := make(map[object.ID]uint64, len(wRes.Entries))
	for i, we := range wRes.Entries {
		idxEntries[i] = pack.IndexEntry{ID: we.ID, Offset: we.Offset, CRC32: we.CRC32, HasCRC32: true}
		offByID[we.ID] = we.Offset
	}
	idxBytes, _ := pack.EncodeIndexV2(object.SHA1, idxEntries, wRes.PackChecksum)
	idx, _ := pack.OpenIndexView(object.SHA1, idxBytes)

	// 1. Hit reduction on deep delta chain + caller output slice mutation isolation.
	rc := &recordingReaderAtContext{r: bytes.NewReader(wRes.PackBytes), forbidPlain: true}
	cacheOpts := pack.DefaultIndexedPackOptions()
	cacheOpts.DeltaBaseCacheBytes = 1 << 20
	ipCached, err := pack.OpenIndexedPack(
		rc,
		int64(len(wRes.PackBytes)),
		idx,
		cacheOpts,
	)
	if err != nil {
		t.Fatal(err)
	}

	// Mutate slice returned on cache MISS of B0, then verify D3/D4 and B0 remain intact!
	_, b0MissSlice, err := ipCached.ReadAtOffset(ctx, offByID[chainIDs[0]])
	if err != nil {
		t.Fatalf("ReadAtOffset(B0 miss): %v", err)
	}
	b0MissSlice[0] ^= 0xff

	// Mutate slice returned on cache HIT of B0, then verify B0 and D3/D4 remain intact!
	rc.resetStats()
	_, b0HitSlice, err := ipCached.ReadAtOffset(ctx, offByID[chainIDs[0]])
	if err != nil {
		t.Fatalf("ReadAtOffset(B0 hit): %v", err)
	}
	if rc.calls != 0 {
		t.Fatalf("expected 0 ReadAtContext calls on B0 cache hit, got %d", rc.calls)
	}
	b0HitSlice[0] ^= 0xff

	// Read D3: B0 is already in cache; D1..D3 populate cache (3 ReadAtContext calls instead of 4).
	rc.resetStats()
	_, d3Got, err := ipCached.ReadAtOffset(ctx, offByID[chainIDs[3]])
	wantD3, _ := object.ReadAll(ctx, chainBlobs[3])
	if err != nil || !bytes.Equal(d3Got, wantD3) || rc.calls != 3 {
		t.Fatalf("ReadAtOffset(D3) after B0 mutations: calls=%d (want 3) match=%v err=%v", rc.calls, bytes.Equal(d3Got, wantD3), err)
	}
	d3Got[0] ^= 0xff

	// Now read leaf D4 (4-hop delta chain D4 -> D3 -> D2 -> D1 -> B0): because D3 is warm in cache,
	// reading D4 requires ONLY 1 ReadAtContext call (for D4 itself) instead of 5!
	rc.resetStats()
	_, d4Got, err := ipCached.ReadAtOffset(ctx, offByID[chainIDs[4]])
	wantD4, _ := object.ReadAll(ctx, chainBlobs[4])
	if err != nil || !bytes.Equal(d4Got, wantD4) || rc.calls != 1 {
		t.Fatalf("ReadAtOffset(D4 -> cached D3): calls=%d (want 1) match=%v err=%v", rc.calls, bytes.Equal(d4Got, wantD4), err)
	}
	d4Got[0] ^= 0xff

	// Second HeaderAtOffset of warm D4 hits baseCache in 0 ReadAtContext calls!
	rc.resetStats()
	if hKind, hSz, err := ipCached.HeaderAtOffset(ctx, offByID[chainIDs[4]]); err != nil || hKind != object.KindBlob || hSz != uint64(len(wantD4)) || rc.calls != 0 {
		t.Fatalf("HeaderAtOffset(warm D4): kind=%v sz=%d calls=%d err=%v", hKind, hSz, rc.calls, err)
	}
	rc.resetStats()
	_, d4Got2, err := ipCached.ReadAtOffset(ctx, offByID[chainIDs[4]])
	if err != nil || !bytes.Equal(d4Got2, wantD4) || rc.calls != 0 {
		t.Fatalf("second ReadAtOffset(D4): calls=%d match=%v err=%v", rc.calls, bytes.Equal(d4Got2, wantD4), err)
	}

	// 2. LRU byte-budget eviction bound & oversized-entry skip.
	const unitSize = 512
	mkFixedWholeBlob := func(tag byte, sz int) object.Blob {
		b, bErr := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(bytes.Repeat([]byte{tag}, sz)))
		if bErr != nil {
			t.Fatal(bErr)
		}
		return b
	}
	lruB1 := mkFixedWholeBlob('1', unitSize)
	lruB2 := mkFixedWholeBlob('2', unitSize)
	lruB3 := mkFixedWholeBlob('3', unitSize)
	lruHuge := mkFixedWholeBlob('H', unitSize*3) // exceeds 2*unitSize budget -> must be skipped without evicting B1/B3!
	lruStore := newStubPackStore(object.SHA1)
	_ = lruStore.Persist(ctx, lruB1, lruB2, lruB3, lruHuge)
	noDelta := pack.DefaultWriteOptions()
	noDelta.Window = 0
	lruPack, err := pack.Write(ctx, lruStore, []object.ID{lruB1.ID(), lruB2.ID(), lruB3.ID(), lruHuge.ID()}, noDelta)
	if err != nil {
		t.Fatal(err)
	}
	lruIE := make([]pack.IndexEntry, len(lruPack.Entries))
	lruOff := make(map[object.ID]uint64, len(lruPack.Entries))
	for i, we := range lruPack.Entries {
		lruIE[i] = pack.IndexEntry{ID: we.ID, Offset: we.Offset, CRC32: we.CRC32, HasCRC32: true}
		lruOff[we.ID] = we.Offset
	}
	lruIdxBytes, _ := pack.EncodeIndexV2(object.SHA1, lruIE, lruPack.PackChecksum)
	lruIdx, _ := pack.OpenIndexView(object.SHA1, lruIdxBytes)
	lruRC := &recordingReaderAtContext{r: bytes.NewReader(lruPack.PackBytes), forbidPlain: true}
	lruOpts := pack.DefaultIndexedPackOptions()
	lruOpts.DeltaBaseCacheBytes = 2 * unitSize
	ipLRU, err := pack.OpenIndexedPack(lruRC, int64(len(lruPack.PackBytes)), lruIdx, lruOpts)
	if err != nil {
		t.Fatal(err)
	}

	// Load B1 and B2 (512 + 512 == 1024 == maxBytes), then touch B1 so B2 is LRU.
	_, _, _ = ipLRU.ReadAtOffset(ctx, lruOff[lruB1.ID()])
	_, _, _ = ipLRU.ReadAtOffset(ctx, lruOff[lruB2.ID()])
	lruRC.resetStats()
	_, _, _ = ipLRU.ReadAtOffset(ctx, lruOff[lruB1.ID()])
	if lruRC.calls != 0 {
		t.Fatalf("expected B1 in cache, got %d calls", lruRC.calls)
	}
	// Load B3 -> evicts B2, keeping B1 and B3.
	_, _, _ = ipLRU.ReadAtOffset(ctx, lruOff[lruB3.ID()])
	// Load oversized lruHuge (1536 > 1024) -> skipped without evicting B1 or B3!
	_, _, _ = ipLRU.ReadAtOffset(ctx, lruOff[lruHuge.ID()])

	lruRC.resetStats()
	_, _, _ = ipLRU.ReadAtOffset(ctx, lruOff[lruB1.ID()])
	_, _, _ = ipLRU.ReadAtOffset(ctx, lruOff[lruB3.ID()])
	if lruRC.calls != 0 {
		t.Fatalf("expected B1 and B3 to remain cached after LRU eviction and oversized skip, got %d calls", lruRC.calls)
	}
	lruRC.resetStats()
	_, _, _ = ipLRU.ReadAtOffset(ctx, lruOff[lruB2.ID()])
	if lruRC.calls != 1 {
		t.Fatalf("expected evicted B2 to require 1 ReadAtContext call, got %d", lruRC.calls)
	}

	// 3. deltaDepthLimit enforcement even when bases are warm in the cache!
	// Build a strict 3-hop chain C0 <- C1 <- C2 <- C3 with Window=1.
	cStore := newStubPackStore(object.SHA1)
	var strictIDs []object.ID
	for i := range 4 {
		p := append(slices.Clone(core), fmt.Appendf(nil, "strict-hop-%d-%s", i, bytes.Repeat([]byte{'x'}, i*16))...)
		b, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(p))
		_ = cStore.Persist(ctx, b)
		strictIDs = append(strictIDs, b.ID())
	}
	strictOpts := pack.DefaultWriteOptions()
	strictOpts.Window = 1
	strictPack, err := pack.Write(ctx, cStore, strictIDs, strictOpts)
	if err != nil {
		t.Fatal(err)
	}
	strictIE := make([]pack.IndexEntry, len(strictPack.Entries))
	strictOff := make(map[object.ID]uint64, len(strictPack.Entries))
	for i, we := range strictPack.Entries {
		strictIE[i] = pack.IndexEntry{ID: we.ID, Offset: we.Offset, CRC32: we.CRC32, HasCRC32: true}
	}
	for _, we := range strictPack.Entries {
		strictOff[we.ID] = we.Offset
	}
	strictIdxBytes, _ := pack.EncodeIndexV2(object.SHA1, strictIE, strictPack.PackChecksum)
	strictIdx, _ := pack.OpenIndexView(object.SHA1, strictIdxBytes)

	ipDepth2, err := pack.OpenIndexedPack(
		bytes.NewReader(strictPack.PackBytes),
		int64(len(strictPack.PackBytes)),
		strictIdx,
		pack.IndexedPackOptions{
			DeltaChainDepthLimit: 2,
			DeltaBaseCacheBytes:  1 << 20,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	// Reading C2 (depth 2 <= 2) succeeds and warms C0, C1, C2 in the cache.
	if _, _, err := ipDepth2.ReadAtOffset(ctx, strictOff[strictIDs[2]]); err != nil {
		t.Fatalf("ReadAtOffset(C2, depth=2) unexpected error: %v", err)
	}
	// Reading C3 (depth 3 > 2, whose immediate base C2 is warm in cache!) MUST still fail with LimitDeltaChainDepth!
	var limErr *pack.LimitExceededError
	if _, _, err := ipDepth2.ReadAtOffset(ctx, strictOff[strictIDs[3]]); !errors.As(err, &limErr) || limErr.Kind != pack.LimitDeltaChainDepth {
		t.Fatalf("ReadAtOffset(C3 -> cached C2) = %v, want LimitDeltaChainDepth", err)
	}
	// Reading warm C2 directly with incoming context depth 1 (1 + 2 = 3 > 2) MUST also fail with LimitDeltaChainDepth!
	if _, _, err := ipDepth2.ReadAtOffset(pack.WithDeltaDepth(ctx, 1), strictOff[strictIDs[2]]); !errors.As(err, &limErr) || limErr.Kind != pack.LimitDeltaChainDepth {
		t.Fatalf("ReadAtOffset(cached C2 with incoming depth=1) = %v, want LimitDeltaChainDepth", err)
	}
	if _, _, err := ipDepth2.HeaderAtOffset(pack.WithDeltaDepth(ctx, 1), strictOff[strictIDs[2]]); !errors.As(err, &limErr) || limErr.Kind != pack.LimitDeltaChainDepth {
		t.Fatalf("HeaderAtOffset(cached C2 with incoming depth=1) = %v, want LimitDeltaChainDepth", err)
	}

	// OpenStoredEntryAtOffset with a caller-supplied ID that disagrees with the reverse-indexed entry ID fails with ErrCorrupt.
	if _, err := ipDepth2.OpenStoredEntryAtOffset(ctx, strictIDs[0], strictOff[strictIDs[1]]); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("OpenStoredEntryAtOffset(mismatched ID) = %v, want ErrCorrupt", err)
	}
}

func TestRapidIndexedPackDeltaBaseCacheAndPackOrder(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		st := newStubPackStore(object.SHA1)
		core := rapid.SliceOfN(rapid.Byte(), 96, 160).Draw(rt, "core")
		count := rapid.IntRange(2, 7).Draw(rt, "count")

		var ids []object.ID
		seen := make(map[object.ID]bool, count)
		for i := range count {
			tail := rapid.SliceOfN(rapid.Byte(), 1, 32).Draw(rt, fmt.Sprintf("tail-%d", i))
			payload := append(slices.Clone(core), tail...)
			b, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(payload))
			if err != nil {
				rt.Fatal(err)
			}
			if !seen[b.ID()] {
				seen[b.ID()] = true
				_ = st.Persist(ctx, b)
				ids = append(ids, b.ID())
			}
		}
		if len(ids) == 0 {
			return
		}

		wRes, err := pack.Write(ctx, st, ids, pack.DefaultWriteOptions())
		if err != nil {
			rt.Fatalf("Write: %v", err)
		}
		ie := make([]pack.IndexEntry, len(wRes.Entries))
		wantPackOrder := make([]object.ID, len(wRes.Entries))
		for i, we := range wRes.Entries {
			ie[i] = pack.IndexEntry{ID: we.ID, Offset: we.Offset, CRC32: we.CRC32, HasCRC32: true}
			wantPackOrder[i] = we.ID
		}
		idxBytes, _ := pack.EncodeIndexV2(object.SHA1, ie, wRes.PackChecksum)
		viewIdx, err := pack.OpenIndexView(object.SHA1, idxBytes)
		if err != nil {
			rt.Fatal(err)
		}
		if rapid.Bool().Draw(rt, "attachRev") {
			revBytes, _ := pack.EncodeReverseIndex(viewIdx)
			viewIdx, _ = pack.OpenIndexView(object.SHA1, idxBytes)
			if err := viewIdx.AttachReverseIndexView(revBytes); err != nil {
				rt.Fatal(err)
			}
		}

		budget := rapid.SampledFrom([]int64{0, 64, 256, 512, 4096}).Draw(rt, "cacheBudget")
		rc := &recordingReaderAtContext{r: bytes.NewReader(wRes.PackBytes), forbidPlain: true}
		cachedOpts := pack.DefaultIndexedPackOptions()
		cachedOpts.DeltaBaseCacheBytes = budget
		ipCached, err := pack.OpenIndexedPack(rc, int64(len(wRes.PackBytes)), viewIdx, cachedOpts)
		if err != nil {
			rt.Fatal(err)
		}
		ipUncached, err := pack.OpenIndexedPack(bytes.NewReader(wRes.PackBytes), int64(len(wRes.PackBytes)), viewIdx, pack.IndexedPackOptions{})
		if err != nil {
			rt.Fatal(err)
		}

		var gotPackOrder []object.ID
		if err := ipCached.EachInPackOrder(ctx, func(id object.ID) error {
			gotPackOrder = append(gotPackOrder, id)
			return nil
		}); err != nil || !slices.Equal(gotPackOrder, wantPackOrder) {
			rt.Fatalf("EachInPackOrder = (%v, %v), want %v", gotPackOrder, err, wantPackOrder)
		}

		reads := rapid.IntRange(1, 16).Draw(rt, "reads")
		for range reads {
			we := wRes.Entries[rapid.IntRange(0, len(wRes.Entries)-1).Draw(rt, "entryIdx")]
			k1, d1, err1 := ipCached.ReadAtOffset(ctx, we.Offset)
			k2, d2, err2 := ipUncached.ReadAtOffset(ctx, we.Offset)
			if err1 != nil || err2 != nil || k1 != k2 || !bytes.Equal(d1, d2) {
				rt.Fatalf("ReadAtOffset(%d) mismatch: cached=(%v,%v) uncached=(%v,%v)", we.Offset, k1, err1, k2, err2)
			}
			if len(d1) > 0 {
				d1[0] ^= 0xff // mutate caller output slice every iteration
			}
		}
	})
}

func TestRawRangeAndPackChunkStreamStickyCorruptError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	st := newStubPackStore(object.SHA1)
	b0, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("chunk-entry-zero-payload\n")))
	if err != nil {
		t.Fatal(err)
	}
	b1, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("chunk-entry-one-corrupt-target\n")))
	if err != nil {
		t.Fatal(err)
	}
	b2, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("chunk-entry-two-trailing\n")))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Persist(ctx, b0, b1, b2); err != nil {
		t.Fatal(err)
	}
	opts := pack.DefaultWriteOptions()
	opts.Depth = 0
	wRes, err := pack.Write(ctx, st, []object.ID{b0.ID(), b1.ID(), b2.ID()}, opts)
	if err != nil {
		t.Fatalf("pack.Write: %v", err)
	}
	ie := make([]pack.IndexEntry, len(wRes.Entries))
	for i, we := range wRes.Entries {
		ie[i] = pack.IndexEntry{ID: we.ID, Offset: we.Offset, CRC32: we.CRC32, HasCRC32: true}
	}
	idxBytes, err := pack.EncodeIndexV2(object.SHA1, ie, wRes.PackChecksum)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := pack.OpenIndexView(object.SHA1, idxBytes)
	if err != nil {
		t.Fatal(err)
	}

	// Flip a byte inside entry 1's compressed span while keeping the index CRC32 original.
	corruptPack := slices.Clone(wRes.PackBytes)
	corruptBytePos := wRes.Entries[1].Offset + 4
	corruptPack[corruptBytePos] ^= 0xff

	ipOpts := pack.DefaultIndexedPackOptions()
	ipOpts.PackName = "pack-corrupt-crc.pack"
	ip, err := pack.OpenIndexedPack(bytes.NewReader(corruptPack), int64(len(corruptPack)), idx, ipOpts)
	if err != nil {
		t.Fatalf("OpenIndexedPack: %v", err)
	}

	// 1. rawRangeEntryStream withholds unverified bytes (n == 0) on CRC mismatch and keeps CorruptError sticky.
	se, err := ip.OpenStoredEntryAtOffset(ctx, wRes.Entries[1].ID, wRes.Entries[1].Offset)
	if err != nil {
		t.Fatalf("OpenStoredEntryAtOffset = %v", err)
	}
	defer func() { _ = se.Close() }()
	buf := make([]byte, 4096)
	n, err := se.Stream.Read(buf)
	if n != 0 || !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("first rawRangeEntryStream.Read = (%d, %v), want (0, ErrCorrupt)", n, err)
	}
	n2, err2 := se.Stream.Read(buf)
	if n2 != 0 || !errors.Is(err2, object.ErrCorrupt) {
		t.Fatalf("second rawRangeEntryStream.Read = (%d, %v), want sticky (0, ErrCorrupt)", n2, err2)
	}

	// 2. packChunkStream returns only verified entry 0 bytes when entry 1 fails CRC32, and keeps CorruptError sticky.
	dataEnd := uint64(len(corruptPack) - object.SHA1.RawSize())
	span := pack.ChunkSpan{
		PackID:      "pack-corrupt-crc.pack",
		StartOffset: wRes.Entries[0].Offset,
		EndOffset:   dataEnd,
		StartRank:   0,
		EndRank:     3,
		ObjectIDs:   []object.ID{wRes.Entries[0].ID, wRes.Entries[1].ID, wRes.Entries[2].ID},
	}
	chunk, err := ip.OpenPackChunk(ctx, span)
	if err != nil {
		t.Fatalf("OpenPackChunk: %v", err)
	}
	defer func() { _ = chunk.Close() }()
	wantVerifiedBytes := int(wRes.Entries[1].Offset - wRes.Entries[0].Offset)
	cn, cerr := chunk.Stream.Read(buf)
	if cn != wantVerifiedBytes || !errors.Is(cerr, object.ErrCorrupt) {
		t.Fatalf("first packChunkStream.Read = (%d, %v), want (%d, ErrCorrupt)", cn, cerr, wantVerifiedBytes)
	}
	cn2, cerr2 := chunk.Stream.Read(buf)
	if cn2 != 0 || !errors.Is(cerr2, object.ErrCorrupt) {
		t.Fatalf("second packChunkStream.Read = (%d, %v), want sticky (0, ErrCorrupt)", cn2, cerr2)
	}
}

func TestIndexedPackHeaderCacheEnforcesDeltaDepthLimitAcrossLookups(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newStubPackStore(object.SHA1)

	base := bytes.Repeat([]byte("delta-depth-cache-probe-0123456789abcdef\n"), 200)
	b0, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(base))
	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(append(slices.Clone(base), []byte("step-1\n")...)))
	b2, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(append(slices.Clone(base), []byte("step-1\nstep-2\n")...)))
	b3, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(append(slices.Clone(base), []byte("step-1\nstep-2\nstep-3\n")...)))
	_ = st.Persist(ctx, b0, b1, b2, b3)

	wOpts := pack.DefaultWriteOptions()
	wOpts.Window = 8
	wOpts.Depth = 8
	wRes, err := pack.Write(ctx, st, []object.ID{b0.ID(), b1.ID(), b2.ID(), b3.ID()}, wOpts)
	if err != nil {
		t.Fatal(err)
	}
	idxEntries := make([]pack.IndexEntry, len(wRes.Entries))
	offByID := make(map[object.ID]uint64, len(wRes.Entries))
	for i, e := range wRes.Entries {
		idxEntries[i] = pack.IndexEntry{ID: e.ID, Offset: e.Offset, CRC32: e.CRC32, HasCRC32: true}
		offByID[e.ID] = e.Offset
	}
	idxBytes, err := pack.EncodeIndexV2(object.SHA1, idxEntries, wRes.PackChecksum)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := pack.OpenIndexView(object.SHA1, idxBytes)
	if err != nil {
		t.Fatal(err)
	}

	ipOpts := pack.DefaultIndexedPackOptions()
	ipOpts.DeltaChainDepthLimit = 2
	ip, err := pack.OpenIndexedPack(bytes.NewReader(wRes.PackBytes), int64(len(wRes.PackBytes)), idx, ipOpts)
	if err != nil {
		t.Fatal(err)
	}

	// Depth-2 chain (b2 -> b1 -> b0) succeeds and populates intra-pack header cache for b1 and b0.
	kind, sz, err := ip.HeaderAtOffset(ctx, offByID[b2.ID()])
	if err != nil || kind != object.KindBlob || sz != uint64(len(base)+len("step-1\nstep-2\n")) {
		t.Fatalf("HeaderAtOffset(b2) = (%v, %d, %v)", kind, sz, err)
	}
	// Depth-3 chain (b3 -> b2 -> b1 -> b0) hits cached base headers and must still enforce DeltaDepthLimit=2.
	_, _, err = ip.HeaderAtOffset(ctx, offByID[b3.ID()])
	var limErr *pack.LimitExceededError
	if !errors.As(err, &limErr) || limErr.Kind != pack.LimitDeltaChainDepth || limErr.Limit != 2 {
		t.Fatalf("HeaderAtOffset(b3) = %v, want LimitDeltaChainDepth(limit=2)", err)
	}
	// Repeat lookup on b2 continues returning exact cached base size and kind.
	kind2, sz2, err := ip.HeaderAtOffset(ctx, offByID[b2.ID()])
	if err != nil || kind2 != object.KindBlob || sz2 != sz {
		t.Fatalf("repeat HeaderAtOffset(b2) = (%v, %d, %v), want (%v, %d, nil)", kind2, sz2, err, kind, sz)
	}
}

func TestIndexedPackOpenAnyAtOffsetForIDDirectWholeDeltaAndErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newStubPackStore(object.SHA1)

	base := bytes.Repeat([]byte("open-any-at-offset-base-line-0123456789\n"), 64)
	deltaBody := append(slices.Clone(base), []byte("delta-tail\n")...)
	bBase, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(base))
	bDelta, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(deltaBody))
	_ = st.Persist(ctx, bBase, bDelta)

	wOpts := pack.DefaultWriteOptions()
	wOpts.Window = 4
	wOpts.Depth = 4
	wRes, err := pack.Write(ctx, st, []object.ID{bBase.ID(), bDelta.ID()}, wOpts)
	if err != nil {
		t.Fatal(err)
	}
	idxEntries := make([]pack.IndexEntry, len(wRes.Entries))
	offByID := make(map[object.ID]uint64, len(wRes.Entries))
	for i, e := range wRes.Entries {
		idxEntries[i] = pack.IndexEntry{ID: e.ID, Offset: e.Offset, CRC32: e.CRC32, HasCRC32: true}
		offByID[e.ID] = e.Offset
	}
	idxBytes, err := pack.EncodeIndexV2(object.SHA1, idxEntries, wRes.PackChecksum)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := pack.DecodeIndexEntries(object.SHA1, idxBytes)
	if err != nil {
		t.Fatal(err)
	}
	idx.PopulateOffsetOrder()
	ip, err := pack.OpenIndexedPack(bytes.NewReader(wRes.PackBytes), int64(len(wRes.PackBytes)), idx, pack.DefaultIndexedPackOptions())
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		id   object.ID
		want []byte
	}{
		{name: "whole_base", id: bBase.ID(), want: base},
		{name: "delta_entry", id: bDelta.ID(), want: deltaBody},
	} {
		kind, sz, rc, oErr := ip.OpenAnyAtOffsetForID(ctx, tc.id, offByID[tc.id])
		if oErr != nil || kind != object.KindBlob || sz != uint64(len(tc.want)) {
			t.Fatalf("OpenAnyAtOffsetForID(%s) = (%v, %d, %v)", tc.name, kind, sz, oErr)
		}
		got, rErr := io.ReadAll(rc)
		_ = rc.Close()
		if rErr != nil || !bytes.Equal(got, tc.want) {
			t.Fatalf("OpenAnyAtOffsetForID(%s) ReadAll len=%d err=%v, want len=%d", tc.name, len(got), rErr, len(tc.want))
		}
	}

	if _, _, _, err := ip.OpenAnyAtOffsetForID(ctx, bBase.ID(), 4); !errors.Is(err, object.ErrCorrupt) || errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("OpenAnyAtOffsetForID(offset < HeaderSize) = %v, want object.ErrCorrupt without leaking pack.ErrInvalid", err)
	}
	if err := ip.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := ip.OpenAnyAtOffsetForID(ctx, bBase.ID(), offByID[bBase.ID()]); !errors.Is(err, object.ErrStale) {
		t.Fatalf("OpenAnyAtOffsetForID(closed) = %v, want ErrStale", err)
	}
}
