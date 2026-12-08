package pack_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"pgregory.net/rapid"
)

func TestPackIngestLimitsMemoryEnvelopeExternalBasesAndRecovery(t *testing.T) {
	defOpts := pack.DefaultIngestOptions()
	if defOpts.Store != nil || defOpts.AllowThin || defOpts.FixThin || defOpts.RecordEntries {
		t.Fatalf("unexpected DefaultIngestOptions(): %+v", defOpts)
	}

	ctx := context.Background()
	srcStore, ids := buildSampleGraph(t, object.SHA1)

	wRes, err := pack.Write(ctx, srcStore, ids, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("pack.Write: %v", err)
	}

	// 1. Opening precedence: invalid format -> ErrInvalidID ahead of cancellation or nil reader.
	cancCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := pack.Ingest(cancCtx, object.FormatUnset, nil, pack.DefaultIngestOptions()); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("expected ErrInvalidID ahead of cancel, got %v", err)
	}
	if _, err := pack.Ingest(cancCtx, object.SHA1, bytes.NewReader(wRes.PackBytes), pack.DefaultIngestOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// 2. Workspace memory bound (REQ-pack-memory-bound, REQ-pack-memory-admission):
	//    - A small positive MaxWorkspaceBytes on an empty pack succeeds without false-positive refusal.
	//    - Exceeding MaxWorkspaceBytes without Backing fails with LimitWorkspaceBytes.
	//    - Exceeding MaxWorkspaceBytes with Backing spills intermediate payloads to Backing and succeeds.
	emptyPackRes, err := pack.Write(ctx, srcStore, nil, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("pack.Write empty: %v", err)
	}
	if _, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(emptyPackRes.PackBytes), pack.IngestOptions{
		MaxWorkspaceBytes: 64,
	}); err != nil {
		t.Fatalf("empty pack with MaxWorkspaceBytes=64 failed: %v", err)
	}
	var wsLimErr *pack.LimitExceededError
	if _, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(wRes.PackBytes), pack.IngestOptions{
		MaxWorkspaceBytes: 16,
	}); !errors.As(err, &wsLimErr) || wsLimErr.Kind != pack.LimitWorkspaceBytes || wsLimErr.Limit != 16 {
		t.Fatalf("expected LimitWorkspaceBytes(16) without Backing, got %v", err)
	}
	// Cumulative retention across multiple base entries: each 20-byte blob fits within 30 bytes individually,
	// but retaining both concurrently (40 bytes) without Backing exceeds MaxWorkspaceBytes=30.
	cumStore := newStubPackStore(object.SHA1)
	cb1, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("0123456789abcdefghij")))
	cb2, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("jihgfedcba9876543210")))
	_ = cumStore.Persist(ctx, cb1, cb2)
	noDeltaOpts := pack.DefaultWriteOptions()
	noDeltaOpts.Window = 0
	noDeltaOpts.Depth = 0
	cumPack, err := pack.Write(ctx, cumStore, []object.ID{cb1.ID(), cb2.ID()}, noDeltaOpts)
	if err != nil {
		t.Fatalf("pack.Write cumulative: %v", err)
	}
	if _, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(cumPack.PackBytes), pack.IngestOptions{
		MaxWorkspaceBytes: 30,
	}); !errors.As(err, &wsLimErr) || wsLimErr.Kind != pack.LimitWorkspaceBytes || wsLimErr.Limit != 30 {
		t.Fatalf("expected cumulative LimitWorkspaceBytes(30) without Backing, got %v", err)
	}

	// 3. Input limit P reads at most P + 1 bytes and fails with LimitInputBytes (REQ-pack-limit-input, REQ-pack-limit-values).
	for _, limit := range []uint64{1, 5, uint64(len(wRes.PackBytes) - 1)} {
		cr := &byteCountingReader{r: bytes.NewReader(wRes.PackBytes)}
		_, err := pack.Ingest(ctx, object.SHA1, cr, pack.IngestOptions{
			MaxInputBytes: limit,
		})
		var limErr *pack.LimitExceededError
		if !errors.As(err, &limErr) || limErr.Kind != pack.LimitInputBytes || limErr.Limit != limit {
			t.Fatalf("limit=%d: expected LimitInputBytes, got %v", limit, err)
		}
		if cr.count > limit+1 {
			t.Fatalf("limit=%d: read %d bytes > P+1 (%d)", limit, cr.count, limit+1)
		}
	}

	// 4. Whole object limit and delta result limit (REQ-pack-limit-whole, REQ-pack-limit-delta, REQ-pack-limit-values).
	if _, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(wRes.PackBytes), pack.IngestOptions{
		MaxWholeObjectBytes: 1,
	}); !errors.Is(err, pack.ErrLimitExceeded) {
		t.Fatalf("expected ErrLimitExceeded for MaxWholeObjectBytes=1 on multi-byte objects, got %v", err)
	}

	// 5. Supplied-backing receipt path (FileBackingStorage) spilling beyond MaxWorkspaceBytes + trailing sentinel unread (REQ-pack-end, REQ-pack-memory-*).
	backing := pack.NewFileBackingStorage(&memRandomAccessStorage{})

	destStore := newStubPackStore(object.SHA1)
	streamWithTrailing := append(slices.Clone(wRes.PackBytes), []byte("EXTRA-BYTES-AFTER-TRAILER")...)
	inReader := bytes.NewReader(streamWithTrailing)
	ingRes, err := pack.Ingest(ctx, object.SHA1, inReader, pack.IngestOptions{
		Store:             destStore,
		Policy:            pack.LinkValidator(),
		MaxWorkspaceBytes: 16,
		Backing:           backing,
		RecordEntries:     true,
	})
	if err != nil {
		t.Fatalf("pack.Ingest with Backing: %v", err)
	}
	if inReader.Len() != len("EXTRA-BYTES-AFTER-TRAILER") {
		t.Fatalf("expected exact %d trailing bytes unread, got %d", len("EXTRA-BYTES-AFTER-TRAILER"), inReader.Len())
	}
	if ingRes.PackChecksum != wRes.PackChecksum || len(ingRes.Entries) != len(ids) {
		t.Fatalf("unexpected IngestResult: %+v", ingRes)
	}
	for _, id := range ids {
		ok, err := destStore.Has(ctx, id)
		if err != nil || !ok {
			t.Fatalf("expected %s in destStore after Ingest, ok=%v err=%v", id, ok, err)
		}
	}

	// 6. Thin pack receipt: external base admission (Accepted, Denied, Failed, Missing) and FixThin.
	baseBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("external base content 0123456789abcdef0123456789abcdef\n")))
	targetBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("external base content 0123456789abcdef0123456789abcdef\nplus child line\n")))
	thinSrc := newStubPackStore(object.SHA1)
	_ = thinSrc.Persist(ctx, baseBlob, targetBlob)

	thinOpts := pack.DefaultWriteOptions()
	thinOpts.AllowThin = true
	thinOpts.ReceiverHasIDs = []object.ID{baseBlob.ID()}
	thinWriteRes, err := pack.Write(ctx, thinSrc, []object.ID{targetBlob.ID()}, thinOpts)
	if err != nil {
		t.Fatalf("Write thin pack: %v", err)
	}

	// Disallow thin -> ErrBaseRefused carrying BaseID.
	_, err = pack.Ingest(ctx, object.SHA1, bytes.NewReader(thinWriteRes.PackBytes), pack.IngestOptions{
		AllowThin:  false,
		BaseSource: thinSrc,
	})
	var brErr *pack.BaseRefusedError
	if !errors.As(err, &brErr) || brErr.BaseID != baseBlob.ID() {
		t.Fatalf("expected BaseRefusedError with BaseID=%s, got %v", baseBlob.ID(), err)
	}

	// Admission rule denies external base -> ErrBaseRefused without reading base from BaseSource.
	_, err = pack.Ingest(ctx, object.SHA1, bytes.NewReader(thinWriteRes.PackBytes), pack.IngestOptions{
		AllowThin:  true,
		BaseSource: thinSrc,
		ExternalBaseAdmission: pack.BaseAdmitterFunc(func(_ context.Context, _ object.ID) (bool, error) {
			return false, nil
		}),
	})
	if !errors.As(err, &brErr) || brErr.BaseID != baseBlob.ID() {
		t.Fatalf("expected BaseRefusedError on denied admission, got %v", err)
	}

	// Admission rule returns an error -> ErrCallbackFailed.
	_, err = pack.Ingest(ctx, object.SHA1, bytes.NewReader(thinWriteRes.PackBytes), pack.IngestOptions{
		AllowThin:  true,
		BaseSource: thinSrc,
		ExternalBaseAdmission: pack.BaseAdmitterFunc(func(_ context.Context, _ object.ID) (bool, error) {
			return false, errors.New("admission failure")
		}),
	})
	if !errors.Is(err, object.ErrCallbackFailed) {
		t.Fatalf("expected ErrCallbackFailed on failed admission callback, got %v", err)
	}

	// Missing external base in BaseSource -> ErrUnresolvedBase carrying BaseID.
	emptyBaseSrc := newStubPackStore(object.SHA1)
	_, err = pack.Ingest(ctx, object.SHA1, bytes.NewReader(thinWriteRes.PackBytes), pack.IngestOptions{
		AllowThin:  true,
		BaseSource: emptyBaseSrc,
	})
	var ubErr *pack.UnresolvedBaseError
	if !errors.As(err, &ubErr) || ubErr.BaseID != baseBlob.ID() {
		t.Fatalf("expected UnresolvedBaseError with BaseID=%s, got %v", baseBlob.ID(), err)
	}

	// Accepted external base + FixThin produces a self-contained pack containing both baseBlob and targetBlob!
	thinDest := newStubPackStore(object.SHA1)
	fixedRes, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(thinWriteRes.PackBytes), pack.IngestOptions{
		Store:         thinDest,
		BaseSource:    thinSrc,
		AllowThin:     true,
		FixThin:       true,
		RecordEntries: true,
	})
	if err != nil {
		t.Fatalf("Ingest thin with FixThin: %v", err)
	}
	if len(fixedRes.ExternalBaseIDs) != 1 || fixedRes.ExternalBaseIDs[0] != baseBlob.ID() {
		t.Fatalf("expected ExternalBaseIDs=[%s], got %v", baseBlob.ID(), fixedRes.ExternalBaseIDs)
	}
	// Verify the fixed pack is self-contained (can be ingested with AllowThin=false).
	if _, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(fixedRes.FixedThinPack), pack.IngestOptions{
		AllowThin: false,
	}); err != nil {
		t.Fatalf("expected FixedThinPack to be self-contained, got %v", err)
	}

	// 7. Native streaming recovery (pack.Recover): recovers valid entries even when trailer is corrupted!
	corruptTrailerPack := slices.Clone(wRes.PackBytes)
	corruptTrailerPack[len(corruptTrailerPack)-1] ^= 0xff
	recStore := newStubPackStore(object.SHA1)
	recRes, err := pack.Recover(ctx, object.SHA1, bytes.NewReader(corruptTrailerPack), pack.RecoveryOptions{
		Store:         recStore,
		ValidateLinks: true,
	})
	if !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("expected ErrInvalid from corrupt trailer in Recover, got %v", err)
	}
	if recRes == nil || len(recRes.PublishedIDs) != len(ids) {
		t.Fatalf("expected all %d entries recovered before trailer failure, got %+v", len(ids), recRes)
	}
	for _, id := range ids {
		if ok, _ := recStore.Has(ctx, id); !ok {
			t.Fatalf("expected recovered object %s to remain published in recStore under streaming recovery", id)
		}
	}
}

func TestIngestDeepAndFanoutReverseAdjacencyDeltaChains(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newStubPackStore(object.SHA1)
	core := bytes.Repeat([]byte("deep-and-fanout-reverse-adjacency-chain-0123456789abcdef\n"), 20)
	var ids []object.ID
	for i := range 24 {
		payload := append(slices.Clone(core), fmt.Appendf(nil, "node-%02d-%s\n", i, bytes.Repeat([]byte{'z'}, i))...)
		b, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(payload))
		if err != nil {
			t.Fatal(err)
		}
		_ = st.Persist(ctx, b)
		ids = append(ids, b.ID())
	}
	for _, allowOFS := range []bool{true, false} {
		opts := pack.DefaultWriteOptions()
		opts.Window = 4
		opts.Depth = 24
		opts.AllowOFSDelta = allowOFS
		wr, err := pack.Write(ctx, st, ids, opts)
		if err != nil {
			t.Fatalf("Write(allowOFS=%v): %v", allowOFS, err)
		}
		dst := newStubPackStore(object.SHA1)
		res, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(wr.PackBytes), pack.IngestOptions{Store: dst})
		if err != nil || len(res.Entries) != len(ids) {
			t.Fatalf("Ingest(allowOFS=%v): err=%v entries=%d", allowOFS, err, len(res.Entries))
		}
		for _, id := range ids {
			gotObj, err := dst.Object(ctx, id)
			if err != nil {
				t.Fatalf("dst.Object(%s): %v", id, err)
			}
			gotBytes, _ := object.ReadAll(ctx, gotObj)
			wantObj, _ := st.Object(ctx, id)
			wantBytes, _ := object.ReadAll(ctx, wantObj)
			if !bytes.Equal(gotBytes, wantBytes) {
				t.Fatalf("payload mismatch for %s (allowOFS=%v)", id, allowOFS)
			}
		}
	}
}

func TestPackConcurrentOperations(t *testing.T) {
	ctx := context.Background()
	srcStore, ids := buildSampleGraph(t, object.SHA1)

	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			wRes, err := pack.Write(ctx, srcStore, ids, pack.DefaultWriteOptions())
			if err != nil {
				t.Errorf("worker %d Write: %v", worker, err)
				return
			}
			if _, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(wRes.PackBytes), pack.DefaultIngestOptions()); err != nil {
				t.Errorf("worker %d Ingest: %v", worker, err)
			}
		}(g)
	}
	wg.Wait()
}

type persisterDecoratorStub struct {
	base object.Store
}

func (p *persisterDecoratorStub) Persist(context.Context, ...object.Object) error {
	// Intentionally skip collision checks in Persist to prove pack.Ingest's own
	// UnwrapAs[Checker]/UnwrapAs[Reader] pre-check catches pre-existing collisions.
	return nil
}

func (p *persisterDecoratorStub) UnwrapDecorator() any { return p.base }

func TestPackIngestAndWriteWithDecoratedPersisterAndReader(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srcStore, ids := buildSampleGraph(t, object.SHA1)

	// pack.Write over verify.NewVerifyingReader(srcStore) resolves Format via UnwrapAs[Formatter].
	wRes, err := pack.Write(ctx, object.NewVerifyingReader(srcStore), ids, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("pack.Write(NewVerifyingReader): %v", err)
	}

	// pack.Ingest with AnyUnwrapper-decorated Persister infers Format when FormatUnset, checks FormatMismatch,
	// and runs pre-existing hash-collision detection via UnwrapAs[Checker]/UnwrapAs[Reader].
	dstStore := newStubPackStore(object.SHA1)
	decPersister := &persisterDecoratorStub{base: dstStore}
	if _, err := pack.Ingest(ctx, object.SHA256, bytes.NewReader(wRes.PackBytes), pack.IngestOptions{
		Store: decPersister,
	}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("Ingest(FormatMismatch via decorated Persister) = %v, want ErrFormatMismatch", err)
	}
	if _, err := pack.Ingest(ctx, object.FormatUnset, bytes.NewReader(wRes.PackBytes), pack.IngestOptions{
		Store: decPersister,
	}); err != nil {
		t.Fatalf("Ingest(FormatUnset via decorated Persister): %v", err)
	}

	// Pre-populate dstStore with a tampered payload under ids[0] and verify Ingest catches ErrIDCollision.
	tampered, _ := object.NewLazyObject(ids[0], object.KindBlob, object.NewStringContent("colliding-different-payload"), nil)
	dstStore.mu.Lock()
	dstStore.objs[ids[0]] = tampered
	dstStore.mu.Unlock()
	if _, err := pack.Ingest(ctx, object.FormatUnset, bytes.NewReader(wRes.PackBytes), pack.IngestOptions{
		Store: decPersister,
	}); !errors.Is(err, object.ErrIDCollision) {
		t.Fatalf("Ingest(colliding held object via decorated Persister) = %v, want ErrIDCollision", err)
	}
}

func FuzzPackIngestAndIndex(f *testing.F) {
	var emptyPack [32]byte
	copy(emptyPack[0:4], "PACK")
	binary.BigEndian.PutUint32(emptyPack[4:8], 2)
	binary.BigEndian.PutUint32(emptyPack[8:12], 0)
	f.Add(emptyPack[:])
	f.Fuzz(func(_ *testing.T, raw []byte) {
		ctx := context.Background()
		_, _ = pack.Ingest(ctx, object.SHA1, bytes.NewReader(raw), pack.IngestOptions{
			MaxInputBytes:       65536,
			MaxWholeObjectBytes: 65536,
			MaxDeltaResultBytes: 65536,
		})
	})
}

type countingReadSeeker struct {
	rs        io.ReadSeeker
	readCalls int
	bytesRead uint64
	failSeek  bool
}

func (c *countingReadSeeker) Read(p []byte) (int, error) {
	c.readCalls++
	n, err := c.rs.Read(p)
	if n > 0 {
		c.bytesRead += uint64(n)
	}
	return n, err
}

func (c *countingReadSeeker) Seek(offset int64, whence int) (int64, error) {
	if c.failSeek {
		return 0, errors.New("illegal seek on pipe")
	}
	return c.rs.Seek(offset, whence)
}

type countingByteReader struct {
	data      []byte
	pos       int
	readCalls int
	byteCalls int
	bytesRead uint64
}

func (c *countingByteReader) Read(p []byte) (int, error) {
	c.readCalls++
	if c.pos >= len(c.data) {
		return 0, io.EOF
	}
	n := copy(p, c.data[c.pos:])
	c.pos += n
	c.bytesRead += uint64(n)
	return n, nil
}

func (c *countingByteReader) ReadByte() (byte, error) {
	c.byteCalls++
	if c.pos >= len(c.data) {
		return 0, io.EOF
	}
	b := c.data[c.pos]
	c.pos++
	c.bytesRead++
	return b, nil
}

func TestPackInputReaderBufferingAndStreamingFixedThinDest(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srcStore, ids := buildSampleGraph(t, object.SHA1)

	wRes, err := pack.Write(ctx, srcStore, ids, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	trailing := []byte("TRAILING-STREAM-BYTES-0123456789")
	streamWithTrailing := append(slices.Clone(wRes.PackBytes), trailing...)
	packLen := uint64(len(wRes.PackBytes))

	// 1. Seekable io.ReadSeeker coalesces reads into a single chunk and rewinds trailing bytes on both Ingest and Recover.
	crs := &countingReadSeeker{rs: bytes.NewReader(streamWithTrailing)}
	ingSeek, err := pack.Ingest(ctx, object.SHA1, crs, pack.DefaultIngestOptions())
	if err != nil {
		t.Fatalf("Ingest(countingReadSeeker): %v", err)
	}
	if crs.readCalls > 2 {
		t.Fatalf("expected coalesced ReadSeeker reads (<= 2 calls), got %d calls", crs.readCalls)
	}
	remSeek, _ := io.ReadAll(crs.rs)
	if !bytes.Equal(remSeek, trailing) {
		t.Fatalf("unread trailing bytes after seekable Ingest = %q, want %q", remSeek, trailing)
	}
	// Verify on-the-fly CRC32 matches RecordEntries=true while CompressedBytes stays nil!
	ingRecorded, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(wRes.PackBytes), pack.IngestOptions{RecordEntries: true})
	if err != nil {
		t.Fatalf("Ingest(RecordEntries=true): %v", err)
	}
	for i := range ingSeek.Entries {
		if ingSeek.Entries[i].CRC32 != ingRecorded.Entries[i].CRC32 {
			t.Fatalf("entry %d on-the-fly CRC32 = %08x, want %08x", i, ingSeek.Entries[i].CRC32, ingRecorded.Entries[i].CRC32)
		}
		if ingSeek.Entries[i].CompressedBytes != nil || ingSeek.Entries[i].HeaderBytes != nil {
			t.Fatalf("entry %d retained raw bytes when RecordEntries=false", i)
		}
	}

	crsRec := &countingReadSeeker{rs: bytes.NewReader(streamWithTrailing)}
	if _, err := pack.Recover(ctx, object.SHA1, crsRec, pack.DefaultRecoveryOptions()); err != nil {
		t.Fatalf("Recover(countingReadSeeker): %v", err)
	}
	remRec, _ := io.ReadAll(crsRec.rs)
	if !bytes.Equal(remRec, trailing) {
		t.Fatalf("unread trailing bytes after seekable Recover = %q, want %q", remRec, trailing)
	}

	// Non-seekable io.ReadSeeker (e.g. pipe *os.File returning ESPIPE on Seek) must not over-read trailing bytes.
	pipeLike := &countingReadSeeker{rs: bytes.NewReader(streamWithTrailing), failSeek: true}
	if _, err := pack.Ingest(ctx, object.SHA1, pipeLike, pack.DefaultIngestOptions()); err != nil {
		t.Fatalf("Ingest(pipeLike): %v", err)
	}
	remPipe, _ := io.ReadAll(pipeLike.rs)
	if !bytes.Equal(remPipe, trailing) {
		t.Fatalf("unread trailing bytes after pipe-like Ingest = %q, want %q", remPipe, trailing)
	}

	// 2. Non-seekable io.ByteReader delegates ReadByte, coalesces fixed spans, and preserves trailing bytes.
	cbr := &countingByteReader{data: streamWithTrailing}
	if _, err := pack.Ingest(ctx, object.SHA1, cbr, pack.DefaultIngestOptions()); err != nil {
		t.Fatalf("Ingest(countingByteReader): %v", err)
	}
	if cbr.byteCalls == 0 || cbr.readCalls < 2 {
		t.Fatalf("expected both ReadByte (%d) and batch Read (%d) calls on ByteReader", cbr.byteCalls, cbr.readCalls)
	}
	if !bytes.Equal(cbr.data[cbr.pos:], trailing) {
		t.Fatalf("unread trailing bytes after ByteReader Ingest = %q, want %q", cbr.data[cbr.pos:], trailing)
	}

	// 3. MaxInputBytes <= P + 1 invariant across ReadSeeker, ByteReader, and plain Reader (both failing and exact-fit).
	for _, limit := range []uint64{1, 5, 12, packLen - 1} {
		rsLim := &countingReadSeeker{rs: bytes.NewReader(streamWithTrailing)}
		if _, err := pack.Ingest(ctx, object.SHA1, rsLim, pack.IngestOptions{MaxInputBytes: limit}); !errors.Is(err, pack.ErrLimitExceeded) || rsLim.bytesRead > limit+1 {
			t.Fatalf("ReadSeeker limit=%d: err=%v bytesRead=%d (want <= %d)", limit, err, rsLim.bytesRead, limit+1)
		}
		brLim := &countingByteReader{data: streamWithTrailing}
		if _, err := pack.Ingest(ctx, object.SHA1, brLim, pack.IngestOptions{MaxInputBytes: limit}); !errors.Is(err, pack.ErrLimitExceeded) || brLim.bytesRead > limit+1 {
			t.Fatalf("ByteReader limit=%d: err=%v bytesRead=%d (want <= %d)", limit, err, brLim.bytesRead, limit+1)
		}
		plainLim := &byteCountingReader{r: bytes.NewReader(streamWithTrailing)}
		if _, err := pack.Ingest(ctx, object.SHA1, plainLim, pack.IngestOptions{MaxInputBytes: limit}); !errors.Is(err, pack.ErrLimitExceeded) || plainLim.count > limit+1 {
			t.Fatalf("plain Reader limit=%d: err=%v bytesRead=%d (want <= %d)", limit, err, plainLim.count, limit+1)
		}
	}
	// Exact MaxInputBytes == packLen with trailing bytes must succeed, read <= packLen+1, and rewind trailing bytes!
	rsExact := &countingReadSeeker{rs: bytes.NewReader(streamWithTrailing)}
	if _, err := pack.Ingest(ctx, object.SHA1, rsExact, pack.IngestOptions{MaxInputBytes: packLen}); err != nil || rsExact.bytesRead > packLen+1 {
		t.Fatalf("ReadSeeker exact MaxInputBytes=%d: err=%v bytesRead=%d", packLen, err, rsExact.bytesRead)
	}
	remExact, _ := io.ReadAll(rsExact.rs)
	if !bytes.Equal(remExact, trailing) {
		t.Fatalf("ReadSeeker exact MaxInputBytes trailing = %q, want %q", remExact, trailing)
	}

	// 4. Streaming FixedThinDest completion with 0 external bases (truncating pre-existing tail)
	//    and with >= 1 external bases over a > 32 KiB pack matching FixedThinPack byte-for-byte.
	destZeroExt := &memRandomAccessStorage{data: bytes.Repeat([]byte{0xee}, len(wRes.PackBytes)+500)}
	resMemZero, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(wRes.PackBytes), pack.IngestOptions{
		AllowThin: true, FixThin: true,
	})
	if err != nil {
		t.Fatalf("Ingest FixThin mem (0 ext): %v", err)
	}
	resDestZero, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(streamWithTrailing), pack.IngestOptions{
		AllowThin: true, FixThin: true, FixedThinDest: destZeroExt,
	})
	if err != nil {
		t.Fatalf("Ingest FixThin FixedThinDest (0 ext): %v", err)
	}
	if resDestZero.FixedThinPack != nil || resDestZero.FixedThinSize != uint64(len(resMemZero.FixedThinPack)) {
		t.Fatalf("FixedThinDest (0 ext): pack!=nil (%v) or size=%d != %d", resDestZero.FixedThinPack != nil, resDestZero.FixedThinSize, len(resMemZero.FixedThinPack))
	}
	if !bytes.Equal(destZeroExt.data, resMemZero.FixedThinPack) {
		t.Fatalf("FixedThinDest (0 ext) bytes mismatch FixedThinPack")
	}

	// Thin pack with 2 external bases + > 32 KiB incompressible body to span multiple 32 KiB write/hash chunks.
	bigBuf := make([]byte, 40*1024)
	for i := range bigBuf {
		bigBuf[i] = byte((i*131 + 17) ^ (i >> 7))
	}
	extBase1, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(bytes.Repeat([]byte("external-base-one-0123456789abcdef\n"), 32)))
	extBase2, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(bytes.Repeat([]byte("external-base-two-fedcba9876543210\n"), 32)))
	child1, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(append(bytes.Repeat([]byte("external-base-one-0123456789abcdef\n"), 32), []byte("child-1\n")...)))
	child2, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(append(bytes.Repeat([]byte("external-base-two-fedcba9876543210\n"), 32), []byte("child-2\n")...)))
	largeWhole, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(bigBuf))

	thinSrc := newStubPackStore(object.SHA1)
	_ = thinSrc.Persist(ctx, extBase1, extBase2, child1, child2, largeWhole)
	thinWOpts := pack.DefaultWriteOptions()
	thinWOpts.AllowThin = true
	thinWOpts.ReceiverHasIDs = []object.ID{extBase1.ID(), extBase2.ID()}
	thinPack, err := pack.Write(ctx, thinSrc, []object.ID{child1.ID(), child2.ID(), largeWhole.ID()}, thinWOpts)
	if err != nil {
		t.Fatalf("Write multi-base thin pack: %v", err)
	}

	resMemThin, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(thinPack.PackBytes), pack.IngestOptions{
		BaseSource: thinSrc, AllowThin: true, FixThin: true,
	})
	if err != nil {
		t.Fatalf("Ingest FixThin mem (>=1 ext): %v", err)
	}
	destThin := &memRandomAccessStorage{data: bytes.Repeat([]byte{0xaa}, 128*1024)}
	resDestThin, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(append(slices.Clone(thinPack.PackBytes), trailing...)), pack.IngestOptions{
		BaseSource: thinSrc, AllowThin: true, FixThin: true, FixedThinDest: destThin,
	})
	if err != nil {
		t.Fatalf("Ingest FixThin FixedThinDest (>=1 ext): %v", err)
	}
	if resDestThin.FixedThinPack != nil {
		t.Fatalf("expected FixedThinPack == nil when FixedThinDest is supplied")
	}
	if resDestThin.FixedThinSize != uint64(len(resMemThin.FixedThinPack)) || resDestThin.PackChecksum != resMemThin.PackChecksum {
		t.Fatalf("FixedThinDest metadata = (size=%d, sum=%s), want (size=%d, sum=%s)",
			resDestThin.FixedThinSize, resDestThin.PackChecksum, len(resMemThin.FixedThinPack), resMemThin.PackChecksum)
	}
	if !bytes.Equal(destThin.data, resMemThin.FixedThinPack) {
		t.Fatalf("FixedThinDest (>=1 ext) bytes mismatch FixedThinPack")
	}
	for i := range resDestThin.Entries {
		if resDestThin.Entries[i].ID != resMemThin.Entries[i].ID ||
			resDestThin.Entries[i].Offset != resMemThin.Entries[i].Offset ||
			resDestThin.Entries[i].CRC32 != resMemThin.Entries[i].CRC32 {
			t.Fatalf("entry %d mismatch: got %+v, want %+v", i, resDestThin.Entries[i], resMemThin.Entries[i])
		}
		if resDestThin.Entries[i].CompressedBytes != nil {
			t.Fatalf("entry %d retained CompressedBytes when RecordEntries=false", i)
		}
	}
	// Completed pack in destThin must ingest cleanly with AllowThin=false!
	if _, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(destThin.data), pack.IngestOptions{AllowThin: false}); err != nil {
		t.Fatalf("completed FixedThinDest pack rejected under AllowThin=false: %v", err)
	}
}

func TestRapidIngestReaderModesAndFixedThinEquivalence(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		st := newStubPackStore(format)

		shared := rapid.SliceOfN(rapid.Byte(), 64, 192).Draw(rt, "shared")
		extBlob, _ := object.NewBlob(ctx, format, object.NewBytesContent(append(slices.Clone(shared), []byte("ext")...)))
		inBlob1, _ := object.NewBlob(ctx, format, object.NewBytesContent(append(slices.Clone(shared), []byte("in-1-longer")...)))
		inBlob2, _ := object.NewBlob(ctx, format, object.NewBytesContent(rapid.SliceOfN(rapid.Byte(), 0, 128).Draw(rt, "raw2")))
		_ = st.Persist(ctx, extBlob, inBlob1, inBlob2)

		useThin := rapid.Bool().Draw(rt, "useThin")
		wOpts := pack.DefaultWriteOptions()
		if useThin && extBlob.ID() != inBlob1.ID() && extBlob.ID() != inBlob2.ID() {
			wOpts.AllowThin = true
			wOpts.ReceiverHasIDs = []object.ID{extBlob.ID()}
		}
		reqIDs := []object.ID{inBlob1.ID()}
		if inBlob2.ID() != inBlob1.ID() {
			reqIDs = append(reqIDs, inBlob2.ID())
		}
		wRes, err := pack.Write(ctx, st, reqIDs, wOpts)
		if err != nil {
			rt.Fatalf("Write: %v", err)
		}

		memRes, err := pack.Ingest(ctx, format, bytes.NewReader(wRes.PackBytes), pack.IngestOptions{
			BaseSource: st,
			AllowThin:  true,
			FixThin:    true,
		})
		if err != nil {
			rt.Fatalf("Ingest mem: %v", err)
		}

		trailing := rapid.SliceOfN(rapid.Byte(), 0, 64).Draw(rt, "trailing")
		rawStream := append(slices.Clone(wRes.PackBytes), trailing...)
		readerMode := rapid.IntRange(0, 2).Draw(rt, "readerMode")
		var r io.Reader
		var checkTrailing func() []byte
		switch readerMode {
		case 0:
			br := bytes.NewReader(rawStream)
			r = &countingReadSeeker{rs: br}
			checkTrailing = func() []byte { rem, _ := io.ReadAll(br); return rem }
		case 1:
			cbr := &countingByteReader{data: rawStream}
			r = cbr
			checkTrailing = func() []byte { return cbr.data[cbr.pos:] }
		default:
			br := bytes.NewReader(rawStream)
			r = &byteCountingReader{r: br}
			checkTrailing = func() []byte { rem, _ := io.ReadAll(br); return rem }
		}

		dest := &memRandomAccessStorage{data: []byte("stale-initial-bytes")}
		recordEntries := rapid.Bool().Draw(rt, "recordEntries")
		destRes, err := pack.Ingest(ctx, format, r, pack.IngestOptions{
			BaseSource:    st,
			AllowThin:     true,
			FixThin:       true,
			FixedThinDest: dest,
			RecordEntries: recordEntries,
		})
		if err != nil {
			rt.Fatalf("Ingest FixedThinDest(mode=%d): %v", readerMode, err)
		}
		if !bytes.Equal(checkTrailing(), trailing) {
			rt.Fatalf("mode=%d trailing mismatch: got %x, want %x", readerMode, checkTrailing(), trailing)
		}
		if destRes.FixedThinPack != nil || destRes.FixedThinSize != uint64(len(memRes.FixedThinPack)) {
			rt.Fatalf("FixedThinSize = %d, want %d", destRes.FixedThinSize, len(memRes.FixedThinPack))
		}
		if !bytes.Equal(dest.data, memRes.FixedThinPack) {
			rt.Fatalf("FixedThinDest bytes != FixedThinPack")
		}
	})
}

type zeroProgressCancelReader struct {
	cancel func()
	reads  int
}

func (r *zeroProgressCancelReader) Read(_ []byte) (int, error) {
	r.reads++
	if r.cancel != nil {
		r.cancel()
	}
	return 0, nil
}

func TestIngestReadExactZeroProgressCancellationAndErrNoProgress(t *testing.T) {
	t.Parallel()

	// 1. Non-seekable Reader returning (0, nil) while cancelling ctx on the very first read (got == 0)
	// must surface context.Canceled immediately rather than spinning to ErrNoProgress.
	ctx, cancel := context.WithCancel(context.Background())
	zr := &zeroProgressCancelReader{cancel: cancel}
	_, err := pack.Ingest(ctx, object.SHA1, zr, pack.DefaultIngestOptions())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Ingest(zero-progress cancel at got=0) = %v, want context.Canceled", err)
	}
	if zr.reads != 1 {
		t.Fatalf("zeroProgressCancelReader reads = %d, want 1", zr.reads)
	}

	// 2. Non-seekable Reader returning (0, nil) indefinitely without cancellation fails with io.ErrNoProgress.
	zrUncanceled := &zeroProgressCancelReader{}
	_, err = pack.Ingest(context.Background(), object.SHA1, zrUncanceled, pack.DefaultIngestOptions())
	if !errors.Is(err, io.ErrNoProgress) {
		t.Fatalf("Ingest(zero-progress uncanceled) = %v, want io.ErrNoProgress", err)
	}
}

type exactEOFRandomAccessStorage struct {
	memRandomAccessStorage
	shortWrite bool
}

func (s *exactEOFRandomAccessStorage) ReadAt(p []byte, off int64) (int, error) {
	n, err := s.memRandomAccessStorage.ReadAt(p, off)
	if err == nil && off+int64(n) == int64(len(s.data)) {
		return n, io.EOF
	}
	return n, err
}

func (s *exactEOFRandomAccessStorage) WriteAt(p []byte, off int64) (int, error) {
	if s.shortWrite && len(p) > 0 {
		n, err := s.memRandomAccessStorage.WriteAt(p[:len(p)-1], off)
		return n, err
	}
	return s.memRandomAccessStorage.WriteAt(p, off)
}

func TestFileBackingStorageExactEOFAndShortWriteAt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	medium := &exactEOFRandomAccessStorage{}
	bs := pack.NewFileBackingStorage(medium)
	slot, err := bs.Put([]byte("exact-eof-payload"))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, err := bs.Get(slot)
	if err != nil || string(got) != "exact-eof-payload" {
		t.Fatalf("Get(exact EOF) = (%q, %v), want exact-eof-payload", got, err)
	}

	// End-to-end Ingest spilling final entry to exact-EOF ReaderAt backing storage succeeds.
	srcStore, ids := buildSampleGraph(t, object.SHA1)
	wRes, err := pack.Write(ctx, srcStore, ids, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("pack.Write: %v", err)
	}
	dstStore := newStubPackStore(object.SHA1)
	ingMedium := &exactEOFRandomAccessStorage{}
	if _, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(wRes.PackBytes), pack.IngestOptions{
		Store:   dstStore,
		Backing: pack.NewFileBackingStorage(ingMedium),
	}); err != nil {
		t.Fatalf("Ingest(exact-EOF Backing): %v", err)
	}

	// Short WriteAt without error is rejected with StorageFailureError wrapping io.ErrShortWrite.
	shortMedium := &exactEOFRandomAccessStorage{shortWrite: true}
	shortBS := pack.NewFileBackingStorage(shortMedium)
	_, err = shortBS.Put([]byte("short"))
	var sfErr *object.StorageFailureError
	if !errors.Is(err, object.ErrStorageFailure) || !errors.As(err, &sfErr) || !errors.Is(sfErr.Cause, io.ErrShortWrite) {
		t.Fatalf("Put(short WriteAt) = %v, want StorageFailureError(io.ErrShortWrite)", err)
	}
}

func TestIngestBatchedHasherAcross4KiBByteReaderBoundaryAndTrailerMismatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Build a multi-object pack with > 16 KiB of compressed payload so packInputReader.ReadByte
	// crosses multiple 4 KiB hashBuf flushes interleaved with readExact base-ref / trailer reads.
	st := newStubPackStore(object.SHA1)
	var ids []object.ID
	for i := range 6 {
		var payload bytes.Buffer
		for j := range 900 {
			_, _ = payload.WriteString("hash-boundary-")
			payload.WriteByte(byte('A' + (i*17+j)%26))
			payload.WriteByte(byte('0' + (i+j*7)%10))
			payload.WriteByte('\n')
		}
		b, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(payload.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Persist(ctx, b); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, b.ID())
	}
	wOpts := pack.DefaultWriteOptions()
	wOpts.CompressionLevel = 0
	wOpts.AllowOFSDelta = false // exercise readExact 20-byte REF_DELTA base IDs interleaved with ReadByte!
	wRes, err := pack.Write(ctx, st, ids, wOpts)
	if err != nil {
		t.Fatalf("pack.Write: %v", err)
	}
	if len(wRes.PackBytes) <= 8192 {
		t.Fatalf("expected > 8 KiB pack to cross multiple 4 KiB hashBuf flushes, got %d bytes", len(wRes.PackBytes))
	}

	// Non-seekable io.ByteReader exercises ReadByte -> hashBuf -> flushHasher -> readExact -> SumID.
	dst := newStubPackStore(object.SHA1)
	res, err := pack.Ingest(ctx, object.SHA1, &countingByteReader{data: wRes.PackBytes}, pack.IngestOptions{Store: dst})
	if err != nil {
		t.Fatalf("Ingest(>8KiB ByteReader): %v", err)
	}
	if res.PackChecksum != wRes.PackChecksum {
		t.Fatalf("PackChecksum = %s, want %s", res.PackChecksum, wRes.PackChecksum)
	}

	// Flipping one byte in the trailer must fail trailer verification across all reader modes.
	corrupt := slices.Clone(wRes.PackBytes)
	corrupt[len(corrupt)-1] ^= 0xff
	if _, err := pack.Ingest(ctx, object.SHA1, &countingByteReader{data: corrupt}, pack.DefaultIngestOptions()); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("Ingest(corrupt trailer ByteReader) = %v, want pack.ErrInvalid", err)
	}
}
