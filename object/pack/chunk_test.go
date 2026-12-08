package pack_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/delta"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/replace"
)

type errCloseReader struct {
	closeErr error
}

func (e errCloseReader) Read([]byte) (int, error) { return 0, io.EOF }
func (e errCloseReader) Close() error             { return e.closeErr }

type errReleasePin struct {
	id         object.ID
	releaseErr error
	released   bool
}

func (p *errReleasePin) PackID() string      { return "pack-err" }
func (p *errReleasePin) ObjectID() object.ID { return p.id }
func (p *errReleasePin) Valid() bool         { return !p.released }
func (p *errReleasePin) Release() error {
	p.released = true
	return p.releaseErr
}

type chunkDelegateReader struct {
	object.Reader
	delegate object.Reader
	allow    bool
}

func (d chunkDelegateReader) ResolveChunkSourceDelegate() (object.Reader, bool) {
	return d.delegate, d.allow
}

type filteredMemberReader struct {
	*testMultiStore
	allow bool
}

func (f filteredMemberReader) CapabilityRestrictions() object.CapabilityRestriction {
	if !f.allow {
		return object.RestrictAll
	}
	return object.RestrictNone
}

func openTestIndexedPack(t *testing.T, format object.Format, packBytes []byte, idxVer uint32, packName string) *pack.IndexedPack {
	t.Helper()
	ctx := context.Background()
	ing, err := pack.Ingest(ctx, format, bytes.NewReader(packBytes), pack.IngestOptions{RecordEntries: true})
	if err != nil {
		t.Fatalf("pack.Ingest: %v", err)
	}
	idxEntries := make([]pack.IndexEntry, len(ing.Entries))
	for i, e := range ing.Entries {
		idxEntries[i] = pack.IndexEntry{
			ID:       e.ID,
			Offset:   e.Offset,
			CRC32:    e.CRC32,
			HasCRC32: idxVer == 2,
		}
	}
	var idxBytes []byte
	if idxVer == 1 {
		idxBytes, err = pack.EncodeIndexV1(format, idxEntries, ing.PackChecksum)
	} else {
		idxBytes, err = pack.EncodeIndexV2(format, idxEntries, ing.PackChecksum)
	}
	if err != nil {
		t.Fatalf("EncodeIndex(v%d): %v", idxVer, err)
	}
	idx, err := pack.OpenIndexView(format, idxBytes)
	if err != nil {
		t.Fatalf("pack.OpenIndexView: %v", err)
	}
	opts := pack.DefaultIndexedPackOptions()
	opts.PackName = packName
	ip, err := pack.OpenIndexedPack(bytes.NewReader(packBytes), int64(len(packBytes)), idx, opts)
	if err != nil {
		t.Fatalf("pack.OpenIndexedPack: %v", err)
	}
	return ip
}

func TestChunkValueTypesAndClose(t *testing.T) {
	def := pack.DefaultChunkOptions()
	if def.AllowThin || len(def.ReceiverHasIDs) != 0 {
		t.Fatalf("DefaultChunkOptions() = %+v, want zero value", def)
	}

	span := pack.ChunkSpan{StartOffset: 12, EndOffset: 112, StartRank: 2, EndRank: 5}
	if span.ByteLen() != 100 || span.EntryCount() != 3 {
		t.Fatalf("ChunkSpan ByteLen=%d EntryCount=%d, want 100 and 3", span.ByteLen(), span.EntryCount())
	}
	empty := pack.ChunkSpan{StartOffset: 50, EndOffset: 40, StartRank: 4, EndRank: 2}
	if empty.ByteLen() != 0 || empty.EntryCount() != 0 {
		t.Fatalf("degenerate ChunkSpan ByteLen=%d EntryCount=%d, want 0 and 0", empty.ByteLen(), empty.EntryCount())
	}

	var nilChunk *pack.Chunk
	if err := nilChunk.Close(); err != nil {
		t.Fatalf("(*Chunk)(nil).Close() = %v", err)
	}
	zeroChunk := &pack.Chunk{}
	if err := zeroChunk.Close(); err != nil {
		t.Fatalf("zero Chunk.Close() = %v", err)
	}

	errStream := errors.New("stream close boom")
	errPin := errors.New("pin release boom")
	pin := &errReleasePin{releaseErr: errPin}
	c := &pack.Chunk{
		Stream: errCloseReader{closeErr: errStream},
		Pin:    pin,
	}
	closeErr := c.Close()
	if !pin.released || !errors.Is(closeErr, errStream) || !errors.Is(closeErr, errPin) {
		t.Fatalf("Chunk.Close() error = %v (released=%v), want joined stream+pin errors", closeErr, pin.released)
	}
}

func TestIndexedPackChunkValidationAndCRCVerification(t *testing.T) {
	ctx := context.Background()
	st, ids := buildSampleGraph(t, object.SHA1)
	wRes, err := pack.Write(ctx, st, ids, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("pack.Write: %v", err)
	}
	ip := openTestIndexedPack(t, object.SHA1, wRes.PackBytes, 2, "pack-sample")
	defer func() { _ = ip.Close() }()

	// Empty wanted returns nil spans and nil remaining.
	spans, rem, err := ip.PlanPackChunks(ctx, nil, pack.DefaultChunkOptions())
	if err != nil || len(spans) != 0 || len(rem) != 0 {
		t.Fatalf("PlanPackChunks(nil) = (%v, %v, %v)", spans, rem, err)
	}

	// Format mismatch and null ID validation precede or report structured errors.
	sha256Blob, err := object.NewBlob(ctx, object.SHA256, object.NewBytesContent([]byte("sha256\n")))
	if err != nil {
		t.Fatalf("NewBlob(SHA256): %v", err)
	}
	if _, _, err := ip.PlanPackChunks(ctx, []object.ID{sha256Blob.ID()}, pack.DefaultChunkOptions()); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("PlanPackChunks(SHA256 wanted) = %v, want ErrFormatMismatch", err)
	}
	nullSHA1, _ := object.SHA1.NullID()
	if _, _, err := ip.PlanPackChunks(ctx, []object.ID{nullSHA1}, pack.DefaultChunkOptions()); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("PlanPackChunks(null ID) = %v, want ErrNotFound", err)
	}
	if _, _, err := ip.PlanPackChunks(ctx, ids[:1], pack.ChunkOptions{
		AllowThin:      true,
		ReceiverHasIDs: []object.ID{{}},
	}); !errors.Is(err, pack.ErrInvalidOptions) {
		t.Fatalf("PlanPackChunks(unset ReceiverHasIDs) = %v, want ErrInvalidOptions", err)
	}

	// Version-1 index declines chunk planning cleanly and rejects OpenPackChunk.
	ipV1 := openTestIndexedPack(t, object.SHA1, wRes.PackBytes, 1, "pack-v1")
	defer func() { _ = ipV1.Close() }()
	v1Spans, v1Rem, err := ipV1.PlanPackChunks(ctx, ids, pack.DefaultChunkOptions())
	if err != nil || len(v1Spans) != 0 || !slices.Equal(v1Rem, ids) {
		t.Fatalf("v1 PlanPackChunks = (%v, %v, %v), want empty spans and all remaining", v1Spans, v1Rem, err)
	}
	if _, err := ipV1.OpenPackChunk(ctx, pack.ChunkSpan{PackID: "pack-v1", StartRank: 0, EndRank: 1}); !errors.Is(err, pack.ErrInvalidOptions) {
		t.Fatalf("v1 OpenPackChunk = %v, want ErrInvalidOptions", err)
	}

	// Full-pack single-span planning and streaming read.
	spans, rem, err = ip.PlanPackChunks(ctx, ids, pack.DefaultChunkOptions())
	if err != nil || len(rem) != 0 || len(spans) != 1 {
		t.Fatalf("PlanPackChunks(all) = (spans=%d, rem=%v, err=%v), want 1 span and 0 remaining", len(spans), rem, err)
	}
	if spans[0].EntryCount() != len(ids) {
		t.Fatalf("span EntryCount = %d, want %d", spans[0].EntryCount(), len(ids))
	}

	// OpenPackChunk validation checks.
	badID := spans[0]
	badID.PackID = "other-pack"
	if _, err := ip.OpenPackChunk(ctx, badID); !errors.Is(err, pack.ErrInvalidOptions) {
		t.Fatalf("OpenPackChunk(wrong PackID) = %v, want ErrInvalidOptions", err)
	}
	badRank := spans[0]
	badRank.EndRank = len(ids) + 1
	if _, err := ip.OpenPackChunk(ctx, badRank); !errors.Is(err, pack.ErrInvalidOptions) {
		t.Fatalf("OpenPackChunk(out-of-bounds rank) = %v, want ErrInvalidOptions", err)
	}
	badOff := spans[0]
	badOff.EndOffset--
	if _, err := ip.OpenPackChunk(ctx, badOff); !errors.Is(err, pack.ErrInvalidOptions) {
		t.Fatalf("OpenPackChunk(mismatched EndOffset) = %v, want ErrInvalidOptions", err)
	}

	chunk, err := ip.OpenPackChunk(ctx, spans[0])
	if err != nil {
		t.Fatalf("OpenPackChunk: %v", err)
	}
	rawSlice, err := io.ReadAll(chunk.Stream)
	if err != nil {
		t.Fatalf("ReadAll(chunk.Stream): %v", err)
	}
	wantSlice := wRes.PackBytes[pack.HeaderSize : len(wRes.PackBytes)-object.SHA1.RawSize()]
	if !bytes.Equal(rawSlice, wantSlice) {
		t.Fatalf("chunk bytes mismatch: got %d bytes, want %d bytes", len(rawSlice), len(wantSlice))
	}
	if err := chunk.Close(); err != nil {
		t.Fatalf("chunk.Close: %v", err)
	}
	var one [1]byte
	if _, err := chunk.Stream.Read(one[:]); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("Read after Close = %v, want fs.ErrClosed", err)
	}

	// Corrupting a byte inside the pack body causes OpenPackChunk.Stream.Read to fail with *object.CorruptError!
	corruptedPack := slices.Clone(wRes.PackBytes)
	corruptedPack[pack.HeaderSize+4] ^= 0xff
	opts := pack.DefaultIndexedPackOptions()
	opts.PackName = "pack-sample"
	corruptIP, err := pack.OpenIndexedPack(bytes.NewReader(corruptedPack), int64(len(corruptedPack)), ip.Index(), opts)
	if err != nil {
		t.Fatalf("OpenIndexedPack(corrupted): %v", err)
	}
	defer func() { _ = corruptIP.Close() }()
	corruptChunk, err := corruptIP.OpenPackChunk(ctx, spans[0])
	if err != nil {
		t.Fatalf("corruptIP.OpenPackChunk: %v", err)
	}
	defer func() { _ = corruptChunk.Close() }()
	_, readErr := io.ReadAll(corruptChunk.Stream)
	var corrErr *object.CorruptError
	if !errors.As(readErr, &corrErr) || !corrErr.ID.IsSet() {
		t.Fatalf("ReadAll(corruptChunk) = %v, want *object.CorruptError with entry ID", readErr)
	}
}

func TestPlanPackChunksOFSDeltaGapExclusionAndRefDeltaAdmissibility(t *testing.T) {
	ctx := context.Background()
	st := newStubPackStore(object.SHA1)

	b0Bytes := bytes.Repeat([]byte("chunk-zero-base-line-0123456789abcdef\n"), 8)
	u1Bytes := bytes.Repeat([]byte("unwanted-middle-gap-payload!\n"), 6)
	dCrossBytes := append(slices.Clone(b0Bytes), []byte("cross-gap-tail\n")...)
	b3Bytes := bytes.Repeat([]byte("chunk-two-independent-base-9876543210\n"), 8)
	dLocalBytes := append(slices.Clone(b3Bytes), []byte("in-chunk-local-tail\n")...)

	b0, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(b0Bytes))
	u1, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(u1Bytes))
	dCross, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(dCrossBytes))
	b3, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(b3Bytes))
	dLocal, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(dLocalBytes))

	for _, b := range []object.Object{b0, u1, dCross, b3, dLocal} {
		if err := st.Persist(ctx, b); err != nil {
			t.Fatalf("st.Persist: %v", err)
		}
	}

	writeWholeEntry := func(buf *bytes.Buffer, payload []byte) uint64 {
		off := uint64(buf.Len())
		eh, err := pack.EncodeEntryHeader(pack.EntryBlob, uint64(len(payload)))
		if err != nil {
			t.Fatalf("EncodeEntryHeader: %v", err)
		}
		buf.Write(eh)
		buf.Write(compressZlibTest(t, payload))
		return off
	}
	writeOFSDeltaEntry := func(buf *bytes.Buffer, baseOff uint64, basePayload, targetPayload []byte) {
		off := uint64(buf.Len())
		rawDelta := delta.Encode(basePayload, targetPayload)
		eh, err := pack.EncodeEntryHeader(pack.EntryOFSDelta, uint64(len(rawDelta)))
		if err != nil {
			t.Fatalf("EncodeEntryHeader(OFS): %v", err)
		}
		ofsBytes, err := pack.EncodeOFSDeltaOffset(off - baseOff)
		if err != nil {
			t.Fatalf("EncodeOFSDeltaOffset: %v", err)
		}
		buf.Write(eh)
		buf.Write(ofsBytes)
		buf.Write(compressZlibTest(t, rawDelta))
	}

	// Assemble 5-entry pack: [b0, u1, dCross(OFS -> b0 across u1!), b3, dLocal(OFS -> b3)].
	var customPack bytes.Buffer
	hdr5, err := pack.EncodeHeader(2, 5)
	if err != nil {
		t.Fatalf("EncodeHeader: %v", err)
	}
	customPack.Write(hdr5[:])
	b0Off := writeWholeEntry(&customPack, b0Bytes)
	_ = writeWholeEntry(&customPack, u1Bytes)
	writeOFSDeltaEntry(&customPack, b0Off, b0Bytes, dCrossBytes)
	b3Off := writeWholeEntry(&customPack, b3Bytes)
	writeOFSDeltaEntry(&customPack, b3Off, b3Bytes, dLocalBytes)
	sum, err := pack.ComputeRawStreamDigest(object.SHA1, customPack.Bytes())
	if err != nil {
		t.Fatalf("ComputeRawStreamDigest: %v", err)
	}
	customPack.Write(sum.RawBytes())

	ip := openTestIndexedPack(t, object.SHA1, customPack.Bytes(), 2, "pack-gap")
	defer func() { _ = ip.Close() }()

	wanted := []object.ID{b0.ID(), dCross.ID(), b3.ID(), dLocal.ID()}
	spans, rem, err := ip.PlanPackChunks(ctx, wanted, pack.DefaultChunkOptions())
	if err != nil {
		t.Fatalf("PlanPackChunks(gap): %v", err)
	}
	if len(spans) != 2 {
		t.Fatalf("expected 2 spans around unwanted u1 and cross-gap dCross, got %d (%+v)", len(spans), spans)
	}
	if !slices.Equal(spans[0].ObjectIDs, []object.ID{b0.ID()}) {
		t.Fatalf("span[0].ObjectIDs = %v, want [%s]", spans[0].ObjectIDs, b0.ID())
	}
	if !slices.Equal(spans[1].ObjectIDs, []object.ID{b3.ID(), dLocal.ID()}) {
		t.Fatalf("span[1].ObjectIDs = %v, want [%s, %s]", spans[1].ObjectIDs, b3.ID(), dLocal.ID())
	}
	if !slices.Equal(rem, []object.ID{dCross.ID()}) {
		t.Fatalf("remaining = %v, want [%s]", rem, dCross.ID())
	}

	// Splice the 2 raw chunks + OpenWriter(rem) into a brand-new 4-object pack and verify Ingest succeeds!
	remStream, err := pack.OpenWriter(ctx, ip, rem, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("OpenWriter(rem): %v", err)
	}
	defer func() { _ = remStream.Close() }()
	remPackBytes, err := io.ReadAll(remStream)
	if err != nil {
		t.Fatalf("ReadAll(remStream): %v", err)
	}
	var hybrid bytes.Buffer
	totalCount := uint32(spans[0].EntryCount() + spans[1].EntryCount() + len(remStream.WrittenEntries()))
	hybridHdr, _ := pack.EncodeHeader(2, totalCount)
	hybrid.Write(hybridHdr[:])
	for _, sp := range spans {
		ch, err := ip.OpenPackChunk(ctx, sp)
		if err != nil {
			t.Fatalf("OpenPackChunk(%+v): %v", sp, err)
		}
		if _, err := io.Copy(&hybrid, ch.Stream); err != nil {
			_ = ch.Close()
			t.Fatalf("Copy(chunk): %v", err)
		}
		_ = ch.Close()
	}
	hybrid.Write(remPackBytes[pack.HeaderSize : len(remPackBytes)-object.SHA1.RawSize()])
	hybridSum, err := pack.ComputeRawStreamDigest(object.SHA1, hybrid.Bytes())
	if err != nil {
		t.Fatalf("ComputeRawStreamDigest(hybrid): %v", err)
	}
	hybrid.Write(hybridSum.RawBytes())

	dst := newStubPackStore(object.SHA1)
	if _, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(hybrid.Bytes()), pack.IngestOptions{Store: dst}); err != nil {
		t.Fatalf("Ingest(hybrid spliced pack): %v", err)
	}
	for _, id := range wanted {
		gotObj, err := dst.Object(ctx, id)
		if err != nil {
			t.Fatalf("dst.Object(%s): %v", id, err)
		}
		gotBytes, _ := object.ReadAll(ctx, gotObj)
		wantObj, _ := st.Object(ctx, id)
		wantBytes, _ := object.ReadAll(ctx, wantObj)
		if !bytes.Equal(gotBytes, wantBytes) {
			t.Fatalf("hybrid object %s content mismatch", id)
		}
	}

	// Also verify REF_DELTA admissibility with thin-pack ReceiverHasIDs!
	refOpts := pack.DefaultWriteOptions()
	refOpts.AllowThin = true
	refOpts.AllowOFSDelta = false
	refOpts.ReceiverHasIDs = []object.ID{b0.ID()}
	refOpts.PathHints = map[object.ID]string{b0.ID(): "a.txt", dCross.ID(): "a.txt"}
	refPack, err := pack.Write(ctx, st, []object.ID{dCross.ID()}, refOpts)
	if err != nil || len(refPack.Entries) != 1 || !refPack.Entries[0].IsDelta || refPack.Entries[0].BaseOffset != 0 {
		t.Fatalf("Write(thin REF_DELTA): err=%v entries=%+v", err, refPack.Entries)
	}
	ingThin, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(refPack.PackBytes), pack.IngestOptions{
		AllowThin:     true,
		BaseSource:    st,
		RecordEntries: true,
	})
	if err != nil {
		t.Fatalf("Ingest(thin): %v", err)
	}
	thinIdxBytes, err := pack.EncodeIndexV2(object.SHA1, []pack.IndexEntry{{
		ID:       ingThin.Entries[0].ID,
		Offset:   ingThin.Entries[0].Offset,
		CRC32:    ingThin.Entries[0].CRC32,
		HasCRC32: true,
	}}, ingThin.PackChecksum)
	if err != nil {
		t.Fatalf("EncodeIndexV2(thin): %v", err)
	}
	thinIdx, _ := pack.OpenIndexView(object.SHA1, thinIdxBytes)
	thinOpts := pack.DefaultIndexedPackOptions()
	thinOpts.PackName = "pack-thin"
	thinOpts.ExternalBaseReader = st
	thinIP, err := pack.OpenIndexedPack(bytes.NewReader(refPack.PackBytes), int64(len(refPack.PackBytes)), thinIdx, thinOpts)
	if err != nil {
		t.Fatalf("OpenIndexedPack(thin): %v", err)
	}
	defer func() { _ = thinIP.Close() }()

	// Without AllowThin, external-base REF_DELTA is excluded into remaining.
	noThinSpans, noThinRem, err := thinIP.PlanPackChunks(ctx, []object.ID{dCross.ID()}, pack.DefaultChunkOptions())
	if err != nil || len(noThinSpans) != 0 || !slices.Equal(noThinRem, []object.ID{dCross.ID()}) {
		t.Fatalf("PlanPackChunks(AllowThin=false) = (%v, %v, %v)", noThinSpans, noThinRem, err)
	}
	// With AllowThin + ReceiverHasIDs containing b0, REF_DELTA is admitted!
	thinSpans, thinRem, err := thinIP.PlanPackChunks(ctx, []object.ID{dCross.ID()}, pack.ChunkOptions{
		AllowThin:      true,
		ReceiverHasIDs: []object.ID{b0.ID()},
	})
	if err != nil || len(thinSpans) != 1 || len(thinRem) != 0 {
		t.Fatalf("PlanPackChunks(AllowThin=true) = (%v, %v, %v), want 1 span", thinSpans, thinRem, err)
	}
}

func TestResolveChunkSourceDecoratorsAndGuards(t *testing.T) {
	ctx := context.Background()
	defer func() {
		if recover() == nil {
			t.Fatalf("expected ResolveChunkSource(nil) to panic")
		}
	}()
	st, ids := buildSampleGraph(t, object.SHA1)
	wRes, err := pack.Write(ctx, st, ids, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("pack.Write: %v", err)
	}
	ip := openTestIndexedPack(t, object.SHA1, wRes.PackBytes, 2, "pack-resolve")
	defer func() { _ = ip.Close() }()

	cancCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := pack.ResolveChunkSource(cancCtx, ip); !errors.Is(err, context.Canceled) {
		t.Fatalf("ResolveChunkSource(canceled) = %v, want context.Canceled", err)
	}

	// Direct + ReaderDecorator + AnyUnwrapper + MultiStore + ResolveChunkSourceDelegate(allow=true).
	wrapped := &testAnyUnwrapperReader{inner: &testWrappedStore{ReaderDecorator: object.ReaderDecorator{Base: ip}}}
	multi := &testMultiStore{format: object.SHA1, members: []object.Reader{st, wrapped}}
	delegated := chunkDelegateReader{Reader: st, delegate: multi, allow: true}
	cs, ok, err := pack.ResolveChunkSource(ctx, delegated)
	if err != nil || !ok || cs != ip {
		t.Fatalf("ResolveChunkSource(delegated->multi->wrapped) = (%v, %v, %v), want ip", cs, ok, err)
	}

	// Disallowed delegate stops unwrapping.
	blockedDelegate := chunkDelegateReader{Reader: st, delegate: ip, allow: false}
	if _, ok, err := pack.ResolveChunkSource(ctx, blockedDelegate); err != nil || ok {
		t.Fatalf("ResolveChunkSource(allow=false) = (ok=%v, err=%v), want ok=false", ok, err)
	}

	// Composite MemberReaderProvider that also implements CapabilityRestrictor(RestrictAll) blocks member probing.
	blockedMulti := filteredMemberReader{
		testMultiStore: &testMultiStore{format: object.SHA1, members: []object.Reader{ip}},
		allow:          false,
	}
	if _, ok, err := pack.ResolveChunkSource(ctx, blockedMulti); err != nil || ok {
		t.Fatalf("ResolveChunkSource(filteredMemberReader allow=false) = (ok=%v, err=%v), want ok=false", ok, err)
	}
	allowedMulti := filteredMemberReader{
		testMultiStore: &testMultiStore{format: object.SHA1, members: []object.Reader{ip}},
		allow:          true,
	}
	if cs, ok, err := pack.ResolveChunkSource(ctx, allowedMulti); err != nil || !ok || cs != ip {
		t.Fatalf("ResolveChunkSource(filteredMemberReader allow=true) = (%v, %v, %v), want ip", cs, ok, err)
	}

	// VerifyingReader blocks raw pack chunk reuse.
	if _, ok, err := pack.ResolveChunkSource(ctx, object.NewVerifyingReader(ip)); err != nil || ok {
		t.Fatalf("ResolveChunkSource(VerifyingReader) = (ok=%v, err=%v), want ok=false", ok, err)
	}

	// Empty replace.Reader permits chunk reuse; active replace.Reader blocks chunk reuse!
	emptyMap, err := replace.NewMap(object.SHA1)
	if err != nil {
		t.Fatalf("replace.NewMap(empty): %v", err)
	}
	inactiveRep, err := replace.NewReader(ip, emptyMap)
	if err != nil {
		t.Fatalf("replace.NewReader(empty): %v", err)
	}
	if cs, ok, err := pack.ResolveChunkSource(ctx, inactiveRep); err != nil || !ok || cs != ip {
		t.Fatalf("ResolveChunkSource(inactive replace.Reader) = (%v, %v, %v), want ip", cs, ok, err)
	}

	altBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("replacement\n")))
	activeMap, err := replace.NewMap(object.SHA1, replace.Entry{OriginalID: ids[0], TargetID: altBlob.ID()})
	if err != nil {
		t.Fatalf("replace.NewMap(active): %v", err)
	}
	activeRep, err := replace.NewReader(ip, activeMap)
	if err != nil {
		t.Fatalf("replace.NewReader(active): %v", err)
	}
	if _, ok, err := pack.ResolveChunkSource(ctx, activeRep); err != nil || ok {
		t.Fatalf("ResolveChunkSource(active replace.Reader) = (ok=%v, err=%v), want ok=false", ok, err)
	}

	// Trigger panic assertion at the end of the test.
	_, _, _ = pack.ResolveChunkSource(ctx, nil)
}
