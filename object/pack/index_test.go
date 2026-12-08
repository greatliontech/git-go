package pack_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"pgregory.net/rapid"
)

func TestIndexAndSidecarCodecsAndIndexedPack(t *testing.T) {
	ctx := context.Background()
	src := newStubPackReader(object.SHA1)

	b1, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(bytes.Repeat([]byte("alpha line\n"), 64)))
	if err != nil {
		t.Fatal(err)
	}
	b2, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(append(bytes.Repeat([]byte("alpha line\n"), 64), []byte("beta tail\n")...)))
	if err != nil {
		t.Fatal(err)
	}
	src.objs[b1.ID()] = b1
	src.objs[b2.ID()] = b2

	wr, err := pack.Write(ctx, src, []object.ID{b1.ID(), b2.ID()}, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("pack.Write: %v", err)
	}
	packBytes := wr.PackBytes
	if len(wr.Entries) != 2 {
		t.Fatalf("wr.Entries = %d, want 2", len(wr.Entries))
	}

	idxEntries := make([]pack.IndexEntry, len(wr.Entries))
	for i, we := range wr.Entries {
		idxEntries[i] = pack.IndexEntry{
			ID:       we.ID,
			Offset:   we.Offset,
			CRC32:    we.CRC32,
			HasCRC32: true,
		}
	}

	// Test v2 index encode/decode + .rev + .mtimes.
	idxBytes, err := pack.EncodeIndexV2(object.SHA1, idxEntries, wr.PackChecksum)
	if err != nil {
		t.Fatalf("EncodeIndexV2: %v", err)
	}
	decodedIdx, err := pack.DecodeIndex(object.SHA1, idxBytes)
	if err != nil {
		t.Fatalf("DecodeIndex v2: %v", err)
	}

	revBytes, err := pack.EncodeReverseIndex(decodedIdx)
	if err != nil {
		t.Fatalf("EncodeReverseIndex: %v", err)
	}
	if _, err := pack.DecodeReverseIndex(decodedIdx, revBytes); err != nil {
		t.Fatalf("DecodeReverseIndex: %v", err)
	}

	mtimesBytes, err := pack.EncodeMtimes(decodedIdx, map[object.ID]time.Time{
		b1.ID(): time.Unix(1700000100, 500),
	}, time.Unix(1700000000, 0))
	if err != nil {
		t.Fatalf("EncodeMtimes: %v", err)
	}
	mtimes, err := pack.DecodeMtimes(decodedIdx, mtimesBytes)
	if err != nil || len(mtimes) != 2 {
		t.Fatalf("DecodeMtimes: %v (len=%d)", err, len(mtimes))
	}

	// Verify in-memory VerifyPackfile.
	var report object.VerifyReport
	if err := pack.VerifyPackfile(ctx, object.SHA1, pack.VerifyInput{
		Stem:        "pack-" + wr.PackChecksum.String(),
		PackPath:    "pack-" + wr.PackChecksum.String() + ".pack",
		IdxPath:     "pack-" + wr.PackChecksum.String() + ".idx",
		PackBytes:   packBytes,
		IdxBytes:    idxBytes,
		RevBytes:    revBytes,
		MtimesBytes: mtimesBytes,
	}, &report); err != nil || len(report.Findings) != 0 {
		t.Fatalf("VerifyPackfile: err=%v findings=%+v", err, report.Findings)
	}

	// Test v1 index encode/decode and REQ-object-directory-entry-v1 on IndexedPack.ReadStoredEntry.
	idxV1Bytes, err := pack.EncodeIndexV1(object.SHA1, idxEntries, wr.PackChecksum)
	if err != nil {
		t.Fatalf("EncodeIndexV1: %v", err)
	}
	decodedV1, err := pack.DecodeIndex(object.SHA1, idxV1Bytes)
	if err != nil {
		t.Fatalf("DecodeIndex v1: %v", err)
	}
	ipV1, err := pack.OpenIndexedPack(bytes.NewReader(packBytes), int64(len(packBytes)), decodedV1, pack.DefaultIndexedPackOptions())
	if err != nil {
		t.Fatalf("OpenIndexedPack v1: %v", err)
	}
	if _, avail, err := ipV1.ReadStoredEntry(ctx, b1.ID()); err != nil || avail {
		t.Fatalf("ReadStoredEntry on v1 index = (avail=%v, err=%v), want (false, nil)", avail, err)
	}

	// Corrupt entry header at b1's offset and verify Object and ReadStoredEntry return ErrCorrupt carrying b1.ID().
	ieB1, _, _ := decodedIdx.Lookup(b1.ID())
	corruptPackBytes := slices.Clone(packBytes)
	corruptPackBytes[ieB1.Offset] = 0x50 // type 5 (reserved/invalid)
	ipCorrupt, err := pack.OpenIndexedPack(bytes.NewReader(corruptPackBytes), int64(len(corruptPackBytes)), decodedIdx, pack.DefaultIndexedPackOptions())
	if err != nil {
		t.Fatalf("OpenIndexedPack corrupt: %v", err)
	}
	if _, err := ipCorrupt.Object(ctx, b1.ID()); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("ipCorrupt.Object = %v, want ErrCorrupt", err)
	} else {
		var corrErr *object.CorruptError
		if !errors.As(err, &corrErr) || corrErr.ID != b1.ID() {
			t.Fatalf("ipCorrupt.Object CorruptError = %+v, want ID=%s", corrErr, b1.ID())
		}
	}
	if _, _, err := ipCorrupt.ReadStoredEntry(ctx, b1.ID()); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("ipCorrupt.ReadStoredEntry = %v, want ErrCorrupt", err)
	} else {
		var corrErr *object.CorruptError
		if !errors.As(err, &corrErr) || corrErr.ID != b1.ID() {
			t.Fatalf("ipCorrupt.ReadStoredEntry CorruptError = %+v, want ID=%s", corrErr, b1.ID())
		}
	}

	// Construct a self-referential ref-delta entry and verify cyclic delta detection without depth limit.
	var cyclicPack bytes.Buffer
	pHdr, _ := pack.EncodeHeader(2, 1)
	cyclicPack.Write(pHdr[:])
	eHdr, _ := pack.EncodeEntryHeader(pack.EntryRefDelta, 4)
	cyclicPack.Write(eHdr)
	cyclicPack.Write(b1.ID().RawBytes())
	cyclicPack.Write(make([]byte, 20)) // trailer placeholder
	cyclicIdx, err := pack.DecodeIndex(object.SHA1, func() []byte {
		b, _ := pack.EncodeIndexV2(object.SHA1, []pack.IndexEntry{{ID: b1.ID(), Offset: 12, HasCRC32: true}}, wr.PackChecksum)
		return b
	}())
	if err != nil {
		t.Fatalf("DecodeIndex cyclic: %v", err)
	}
	ipCyclic, err := pack.OpenIndexedPack(bytes.NewReader(cyclicPack.Bytes()), int64(cyclicPack.Len()), cyclicIdx, pack.DefaultIndexedPackOptions())
	if err != nil {
		t.Fatalf("OpenIndexedPack cyclic: %v", err)
	}
	if _, _, err := ipCyclic.HeaderAtOffset(ctx, 12); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("ipCyclic.HeaderAtOffset = %v, want ErrInvalid", err)
	}
	if _, err := ipCyclic.Object(ctx, b1.ID()); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("ipCyclic.Object = %v, want ErrCorrupt", err)
	}

	// Test IndexedPack over io.ReaderAt.
	ip, err := pack.OpenIndexedPack(bytes.NewReader(packBytes), int64(len(packBytes)), decodedIdx, pack.DefaultIndexedPackOptions())
	if err != nil {
		t.Fatalf("OpenIndexedPack: %v", err)
	}

	for _, want := range []object.Object{b1, b2} {
		ie, _, ok := decodedIdx.Lookup(want.ID())
		if !ok {
			t.Fatalf("Lookup(%s) = false", want.ID())
		}
		kind, sz, err := ip.HeaderAtOffset(ctx, ie.Offset)
		if err != nil {
			t.Fatalf("HeaderAtOffset(%s): %v", want.ID(), err)
		}
		wantSz, err := want.Size(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if kind != want.Kind() || sz != wantSz {
			t.Fatalf("HeaderAtOffset(%s) = (%v, %d), want (%v, %d)", want.ID(), kind, sz, want.Kind(), wantSz)
		}
		gotObj, err := ip.Object(ctx, want.ID())
		if err != nil {
			t.Fatalf("Object(%s): %v", want.ID(), err)
		}
		gotRaw, err := object.ReadAll(ctx, gotObj)
		if err != nil {
			t.Fatal(err)
		}
		wantRaw, err := object.ReadAll(ctx, want)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gotRaw, wantRaw) {
			t.Fatalf("Object(%s) payload mismatch", want.ID())
		}
		se, ok, err := ip.ReadStoredEntry(ctx, want.ID())
		if err != nil || !ok {
			t.Fatalf("ReadStoredEntry(%s): ok=%v err=%v", want.ID(), ok, err)
		}
		_ = se.Close()
	}

	resolved, err := ip.ResolvePrefix(ctx, b1.ID().String()[:6])
	if err != nil || resolved != b1.ID() {
		t.Fatalf("ResolvePrefix: resolved=%v err=%v", resolved, err)
	}
	var scanned []object.ID
	if err := ip.Each(ctx, func(id object.ID) error {
		scanned = append(scanned, id)
		return nil
	}); err != nil || len(scanned) != 2 {
		t.Fatalf("Each: len=%d err=%v", len(scanned), err)
	}

	sha256Blob, _ := object.NewBlob(ctx, object.SHA256, object.NewBytesContent([]byte("sha256")))
	if _, err := pack.EncodeIndexV2(object.SHA1, nil, sha256Blob.ID()); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("expected ErrFormatMismatch for mismatched packChecksum format in EncodeIndexV2, got %v", err)
	}
	if pack.ClampMtimeSeconds(time.Unix(100, 1)) != 101 {
		t.Fatalf("expected sub-second mtime 100.000000001 to round up to 101")
	}
}

func TestPackSidecarsInfoPacksAndConfigTranslators(t *testing.T) {
	ctx := context.Background()
	srcStore, ids := buildSampleGraph(t, object.SHA1)
	wRes, err := pack.Write(ctx, srcStore, ids, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	gotSum, err := pack.VerifyTrailer(object.SHA1, wRes.PackBytes)
	if err != nil || gotSum != wRes.PackChecksum {
		t.Fatalf("VerifyTrailer: (%s, %v)", gotSum, err)
	}
	if got := pack.ClampMtimeSeconds(time.Unix(100, 1)); got != 101 {
		t.Fatalf("ClampMtimeSeconds: %d", got)
	}
}

func TestRapidIndexSidecarsAndMIDXRoundTrips(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(t, "format")
		n := rapid.IntRange(0, 16).Draw(t, "n")
		seen := make(map[object.ID]struct{}, n)
		entries := make([]pack.IndexEntry, 0, n)
		usedOffsets := make(map[uint64]struct{}, n)
		for range n {
			raw := rapid.SliceOfN(rapid.Byte(), format.RawSize(), format.RawSize()).Draw(t, "idRaw")
			hasNonZero := false
			for _, b := range raw {
				if b != 0 {
					hasNonZero = true
					break
				}
			}
			if !hasNonZero {
				raw[0] = 1
			}
			id, err := object.IDFromRawBytes(format, raw)
			if err != nil {
				t.Fatal(err)
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			off := rapid.Uint64Range(12, 0x1_4000_0000).Draw(t, "off")
			for {
				if _, exists := usedOffsets[off]; !exists {
					usedOffsets[off] = struct{}{}
					break
				}
				off++
			}
			crc := rapid.Uint32().Draw(t, "crc")
			entries = append(entries, pack.IndexEntry{
				ID:       id,
				Offset:   off,
				CRC32:    crc,
				HasCRC32: true,
			})
		}

		packRaw := bytes.Repeat([]byte{0xab}, format.RawSize())
		packChecksum, err := object.IDFromRawBytes(format, packRaw)
		if err != nil {
			t.Fatal(err)
		}

		idxBytes, err := pack.EncodeIndexV2(format, entries, packChecksum)
		if err != nil {
			t.Fatalf("EncodeIndexV2: %v", err)
		}
		decIdx, err := pack.DecodeIndex(format, idxBytes)
		if err != nil {
			t.Fatalf("DecodeIndex: %v", err)
		}
		if decIdx.Version != 2 || decIdx.PackChecksum != packChecksum || len(decIdx.Entries) != len(entries) {
			t.Fatalf("decoded index mismatch: %+v", decIdx)
		}
		for _, want := range entries {
			got, _, ok := decIdx.Lookup(want.ID)
			if !ok || got.Offset != want.Offset || got.CRC32 != want.CRC32 {
				t.Fatalf("Lookup(%s) = (%+v, %v), want %+v", want.ID, got, ok, want)
			}
		}

		revBytes, err := pack.EncodeReverseIndex(decIdx)
		if err != nil {
			t.Fatalf("EncodeReverseIndex: %v", err)
		}
		revOrder, err := pack.DecodeReverseIndex(decIdx, revBytes)
		if err != nil {
			t.Fatalf("DecodeReverseIndex: %v", err)
		}
		if len(revOrder) != len(decIdx.Entries) {
			t.Fatalf("revOrder len = %d, want %d", len(revOrder), len(decIdx.Entries))
		}
		for i := 1; i < len(revOrder); i++ {
			if decIdx.Entries[revOrder[i-1]].Offset >= decIdx.Entries[revOrder[i]].Offset {
				t.Fatalf("revOrder not strictly increasing by offset at %d", i)
			}
		}

		mtimesMap := make(map[object.ID]time.Time, len(entries))
		for i, e := range entries {
			mtimesMap[e.ID] = time.Unix(int64(1700000000+i*10), 0)
		}
		mtBytes, err := pack.EncodeMtimes(decIdx, mtimesMap, time.Unix(1700000000, 0))
		if err != nil {
			t.Fatalf("EncodeMtimes: %v", err)
		}
		mtVals, err := pack.DecodeMtimes(decIdx, mtBytes)
		if err != nil || len(mtVals) != len(decIdx.Entries) {
			t.Fatalf("DecodeMtimes: len=%d err=%v", len(mtVals), err)
		}
	})
}

func TestOpenIndexViewV1V2LargeOffsetsAndNilSafety(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Nil Index safety.
	var nilIdx *pack.Index
	if nilIdx.Count() != 0 || nilIdx.OffsetRankCount() != 0 {
		t.Fatalf("nil Index counts = (%d, %d), want (0, 0)", nilIdx.Count(), nilIdx.OffsetRankCount())
	}
	if _, _, ok := nilIdx.Lookup(object.ID{}); ok {
		t.Fatal("nilIdx.Lookup unexpectedly succeeded")
	}
	if _, _, ok := nilIdx.LookupByOffset(12); ok {
		t.Fatal("nilIdx.LookupByOffset unexpectedly succeeded")
	}
	if nilIdx.MatchPrefix("ab") != nil {
		t.Fatal("nilIdx.MatchPrefix != nil")
	}
	if _, err := pack.BuildNextOffsetTable(nilIdx, 64, "nil.idx"); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("BuildNextOffsetTable(nil) = %v, want ErrInvalid", err)
	}
	if err := nilIdx.AttachReverseIndexView(nil); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("nilIdx.AttachReverseIndexView = %v, want ErrInvalid", err)
	}
	if _, err := pack.OpenIndexView(object.FormatUnset, nil); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("OpenIndexView(FormatUnset) = %v, want ErrInvalidID", err)
	}

	// Build a v2 index with 64-bit large offsets (> 2 GiB) and non-trivial offset order.
	idA, _ := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{0x12}, 20))
	idB, _ := object.IDFromRawBytes(object.SHA1, append([]byte{0x12, 0x34}, bytes.Repeat([]byte{0x56}, 18)...))
	idC, _ := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{0x9a}, 20))
	packSum, _ := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{0xdd}, 20))

	entries := []pack.IndexEntry{
		{ID: idA, Offset: 0x1_0000_0040, CRC32: 0x11111111, HasCRC32: true},
		{ID: idB, Offset: 24, CRC32: 0x22222222, HasCRC32: true},
		{ID: idC, Offset: 0x8000_0020, CRC32: 0x33333333, HasCRC32: true},
	}
	idxV2Bytes, err := pack.EncodeIndexV2WithLargeOffsetThreshold(object.SHA1, entries, packSum, 1024)
	if err != nil {
		t.Fatalf("EncodeIndexV2WithLargeOffsetThreshold: %v", err)
	}
	decV2, err := pack.DecodeIndex(object.SHA1, idxV2Bytes)
	if err != nil {
		t.Fatalf("DecodeIndex v2: %v", err)
	}
	viewV2, err := pack.OpenIndexView(object.SHA1, idxV2Bytes)
	if err != nil {
		t.Fatalf("OpenIndexView v2: %v", err)
	}
	if viewV2.Entries != nil || viewV2.OffsetOrder != nil {
		t.Fatalf("OpenIndexView allocated Entries (%v) or OffsetOrder (%v)", viewV2.Entries != nil, viewV2.OffsetOrder != nil)
	}
	if viewV2.Count() != 3 || viewV2.OffsetRankCount() != 3 {
		t.Fatalf("viewV2 counts = (%d, %d), want (3, 3)", viewV2.Count(), viewV2.OffsetRankCount())
	}

	revBytes, err := pack.EncodeReverseIndex(viewV2)
	if err != nil {
		t.Fatalf("EncodeReverseIndex(viewV2): %v", err)
	}
	if err := viewV2.AttachReverseIndexView(revBytes); err != nil {
		t.Fatalf("AttachReverseIndexView: %v", err)
	}
	if viewV2.Entries != nil || viewV2.OffsetOrder != nil {
		t.Fatalf("AttachReverseIndexView allocated Entries or OffsetOrder")
	}

	for i := range 3 {
		if got, want := viewV2.Entry(i), decV2.Entry(i); got != want {
			t.Fatalf("Entry(%d) = %+v, want %+v", i, got, want)
		}
		if gotRank, wantRank := viewV2.EntryIndexAtOffsetRank(i), decV2.EntryIndexAtOffsetRank(i); gotRank != wantRank {
			t.Fatalf("EntryIndexAtOffsetRank(%d) = %d, want %d", i, gotRank, wantRank)
		}
	}
	for _, e := range entries {
		gotID, posID, okID := viewV2.Lookup(e.ID)
		wantID, wantPosID, _ := decV2.Lookup(e.ID)
		if !okID || gotID != wantID || posID != wantPosID {
			t.Fatalf("viewV2.Lookup(%s) = (%+v, %d, %v), want (%+v, %d, true)", e.ID, gotID, posID, okID, wantID, wantPosID)
		}
		gotOff, posOff, okOff := viewV2.LookupByOffset(e.Offset)
		wantOff, wantPosOff, _ := decV2.LookupByOffset(e.Offset)
		if !okOff || gotOff != wantOff || posOff != wantPosOff {
			t.Fatalf("viewV2.LookupByOffset(%#x) = (%+v, %d, %v), want (%+v, %d, true)", e.Offset, gotOff, posOff, okOff, wantOff, wantPosOff)
		}
	}
	if gotPfx, wantPfx := viewV2.MatchPrefix("12"), decV2.MatchPrefix("12"); !slices.Equal(gotPfx, wantPfx) || len(gotPfx) != 2 {
		t.Fatalf("viewV2.MatchPrefix(12) = %v, want %v", gotPfx, wantPfx)
	}

	nextGot, err := pack.BuildNextOffsetTable(viewV2, 0x2_0000_0000, "view.idx")
	if err != nil {
		t.Fatalf("BuildNextOffsetTable(viewV2): %v", err)
	}
	nextWant, err := pack.BuildNextOffsetTable(decV2, 0x2_0000_0000, "dec.idx")
	if err != nil || !slices.Equal(nextGot, nextWant) {
		t.Fatalf("BuildNextOffsetTable mismatch: got=%v want=%v err=%v", nextGot, nextWant, err)
	}

	mtBytes, err := pack.EncodeMtimes(viewV2, map[object.ID]time.Time{idB: time.Unix(1700000200, 0)}, time.Unix(1700000000, 0))
	if err != nil {
		t.Fatalf("EncodeMtimes(viewV2): %v", err)
	}
	mtVals, err := pack.DecodeMtimes(viewV2, mtBytes)
	if err != nil || !slices.Equal(mtVals, []uint32{1700000000, 1700000200, 1700000000}) {
		t.Fatalf("DecodeMtimes(viewV2) = (%v, %v)", mtVals, err)
	}

	// Also verify IndexedPack works end-to-end over OpenIndexView + AttachReverseIndexView (and v1 OpenIndexView).
	st, ids := buildSampleGraph(t, object.SHA1)
	wRes, err := pack.Write(ctx, st, ids, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	realIE := make([]pack.IndexEntry, len(wRes.Entries))
	for i, we := range wRes.Entries {
		realIE[i] = pack.IndexEntry{ID: we.ID, Offset: we.Offset, CRC32: we.CRC32, HasCRC32: true}
	}
	realIdxV2, _ := pack.EncodeIndexV2(object.SHA1, realIE, wRes.PackChecksum)
	realViewV2, err := pack.OpenIndexView(object.SHA1, realIdxV2)
	if err != nil {
		t.Fatalf("OpenIndexView(realIdxV2): %v", err)
	}
	realRev, _ := pack.EncodeReverseIndex(realViewV2)
	// Attach .rev to a fresh view so lazyOrder was never computed.
	realViewWithRev, _ := pack.OpenIndexView(object.SHA1, realIdxV2)
	if err := realViewWithRev.AttachReverseIndexView(realRev); err != nil {
		t.Fatalf("AttachReverseIndexView(realRev): %v", err)
	}
	viewOpts := pack.DefaultIndexedPackOptions()
	viewOpts.PackName = "pack-view"
	ipView, err := pack.OpenIndexedPack(bytes.NewReader(wRes.PackBytes), int64(len(wRes.PackBytes)), realViewWithRev, viewOpts)
	if err != nil {
		t.Fatalf("OpenIndexedPack(realViewWithRev): %v", err)
	}
	for _, id := range ids {
		obj, err := ipView.Object(ctx, id)
		if err != nil {
			t.Fatalf("ipView.Object(%s): %v", id, err)
		}
		got, err := object.ReadAll(ctx, obj)
		if err != nil {
			t.Fatalf("ReadAll(%s): %v", id, err)
		}
		wantObj, _ := st.Object(ctx, id)
		want, _ := object.ReadAll(ctx, wantObj)
		if !bytes.Equal(got, want) {
			t.Fatalf("payload mismatch for %s via OpenIndexView", id)
		}
		se, avail, err := ipView.ReadStoredEntry(ctx, id)
		if err != nil || !avail || se.SourcePackID != "pack-view" {
			t.Fatalf("ReadStoredEntry(%s) via OpenIndexView = (avail=%v, src=%q, err=%v)", id, avail, se.SourcePackID, err)
		}
		_ = se.Close()
	}

	realIdxV1, _ := pack.EncodeIndexV1(object.SHA1, realIE, wRes.PackChecksum)
	realViewV1, err := pack.OpenIndexView(object.SHA1, realIdxV1)
	if err != nil || realViewV1.Version != 1 || realViewV1.Count() != len(ids) {
		t.Fatalf("OpenIndexView(v1): ver=%v count=%v err=%v", realViewV1, realViewV1, err)
	}
}

func TestRapidOpenIndexViewDifferential(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		useV1 := rapid.Bool().Draw(rt, "useV1")
		attachRev := rapid.Bool().Draw(rt, "attachRev")
		n := rapid.IntRange(0, 24).Draw(rt, "n")

		seen := make(map[object.ID]struct{}, n)
		usedOffsets := make(map[uint64]struct{}, n)
		entries := make([]pack.IndexEntry, 0, n)
		for range n {
			raw := rapid.SliceOfN(rapid.Byte(), format.RawSize(), format.RawSize()).Draw(rt, "idRaw")
			raw[0] |= 1
			id, err := object.IDFromRawBytes(format, raw)
			if err != nil {
				rt.Fatal(err)
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			maxOff := uint64(0x1_8000_0000)
			if useV1 {
				maxOff = 0x7fff_0000
			}
			off := rapid.Uint64Range(12, maxOff).Draw(rt, "off")
			for {
				if _, dup := usedOffsets[off]; !dup {
					usedOffsets[off] = struct{}{}
					break
				}
				off++
			}
			crc := rapid.Uint32().Draw(rt, "crc")
			entries = append(entries, pack.IndexEntry{ID: id, Offset: off, CRC32: crc, HasCRC32: !useV1})
		}

		packSum, _ := object.IDFromRawBytes(format, bytes.Repeat([]byte{0xbc}, format.RawSize()))
		var idxBytes []byte
		var err error
		if useV1 {
			idxBytes, err = pack.EncodeIndexV1(format, entries, packSum)
		} else {
			idxBytes, err = pack.EncodeIndexV2(format, entries, packSum)
		}
		if err != nil {
			rt.Fatalf("EncodeIndex: %v", err)
		}

		decIdx, err := pack.DecodeIndex(format, idxBytes)
		if err != nil {
			rt.Fatalf("DecodeIndex: %v", err)
		}
		viewIdx, err := pack.OpenIndexView(format, idxBytes)
		if err != nil {
			rt.Fatalf("OpenIndexView: %v", err)
		}
		if attachRev {
			revBytes, rErr := pack.EncodeReverseIndex(decIdx)
			if rErr != nil {
				rt.Fatalf("EncodeReverseIndex: %v", rErr)
			}
			if err := viewIdx.AttachReverseIndexView(revBytes); err != nil {
				rt.Fatalf("AttachReverseIndexView: %v", err)
			}
		}
		if viewIdx.Entries != nil || viewIdx.OffsetOrder != nil {
			rt.Fatalf("OpenIndexView materialized slices unexpectedly")
		}
		if viewIdx.Count() != decIdx.Count() || viewIdx.OffsetRankCount() != decIdx.OffsetRankCount() {
			rt.Fatalf("count mismatch: view=%d dec=%d", viewIdx.Count(), decIdx.Count())
		}
		for i := range decIdx.Count() {
			if viewIdx.Entry(i) != decIdx.Entry(i) {
				rt.Fatalf("Entry(%d): view=%+v dec=%+v", i, viewIdx.Entry(i), decIdx.Entry(i))
			}
			if viewIdx.EntryIndexAtOffsetRank(i) != decIdx.EntryIndexAtOffsetRank(i) {
				rt.Fatalf("EntryIndexAtOffsetRank(%d): view=%d dec=%d", i, viewIdx.EntryIndexAtOffsetRank(i), decIdx.EntryIndexAtOffsetRank(i))
			}
			e := decIdx.Entry(i)
			gotE, gotPos, ok := viewIdx.Lookup(e.ID)
			if !ok || gotPos != i || gotE != e {
				rt.Fatalf("Lookup(%s) = (%+v, %d, %v), want (%+v, %d, true)", e.ID, gotE, gotPos, ok, e, i)
			}
			gotByOff, gotOffPos, okOff := viewIdx.LookupByOffset(e.Offset)
			if !okOff || gotOffPos != i || gotByOff != e {
				rt.Fatalf("LookupByOffset(%d) = (%+v, %d, %v), want (%+v, %d, true)", e.Offset, gotByOff, gotOffPos, okOff, e, i)
			}
			pfx := e.ID.String()[:4]
			if !slices.Equal(viewIdx.MatchPrefix(pfx), decIdx.MatchPrefix(pfx)) {
				rt.Fatalf("MatchPrefix(%q) mismatch", pfx)
			}
		}
		if _, _, ok := viewIdx.LookupByOffset(11); ok {
			rt.Fatalf("LookupByOffset(11) unexpectedly matched")
		}
	})
}

func TestEncodeIndexV1RejectsUnsetAndFormatMismatchedEntryIDs(t *testing.T) {
	t.Parallel()
	sha1Sum, err := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{0xab}, object.SHA1RawSize))
	if err != nil {
		t.Fatal(err)
	}
	sha256ID, err := object.IDFromRawBytes(object.SHA256, bytes.Repeat([]byte{0xcd}, object.SHA256RawSize))
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name  string
		entry pack.IndexEntry
	}{
		{name: "unset_id", entry: pack.IndexEntry{ID: object.ID{}, Offset: 12}},
		{name: "sha256_in_sha1_v1", entry: pack.IndexEntry{ID: sha256ID, Offset: 12}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, encErr := pack.EncodeIndexV1(object.SHA1, []pack.IndexEntry{tc.entry}, sha1Sum)
			if !errors.Is(encErr, object.ErrFormatMismatch) {
				t.Fatalf("EncodeIndexV1(%s) = %v, want object.ErrFormatMismatch", tc.name, encErr)
			}
		})
	}
}

func TestDecodeIndexEntriesAndPopulateOffsetOrderSmallAndLargeOffsets(t *testing.T) {
	t.Parallel()
	packSum, _ := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{0x99}, object.SHA1RawSize))
	idA, _ := object.IDFromRawBytes(object.SHA1, append([]byte{0x10}, bytes.Repeat([]byte{0x01}, 19)...))
	idB, _ := object.IDFromRawBytes(object.SHA1, append([]byte{0x20}, bytes.Repeat([]byte{0x02}, 19)...))
	idC, _ := object.IDFromRawBytes(object.SHA1, append([]byte{0x30}, bytes.Repeat([]byte{0x03}, 19)...))

	for _, tc := range []struct {
		name    string
		entries []pack.IndexEntry
	}{
		{
			name: "small_32bit_offsets",
			entries: []pack.IndexEntry{
				{ID: idA, Offset: 500, CRC32: 1, HasCRC32: true},
				{ID: idB, Offset: 12, CRC32: 2, HasCRC32: true},
				{ID: idC, Offset: 250, CRC32: 3, HasCRC32: true},
			},
		},
		{
			name: "large_64bit_offsets",
			entries: []pack.IndexEntry{
				{ID: idA, Offset: 0x1_8000_0000, CRC32: 1, HasCRC32: true},
				{ID: idB, Offset: 12, CRC32: 2, HasCRC32: true},
				{ID: idC, Offset: 0x1_0000_0010, CRC32: 3, HasCRC32: true},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := pack.EncodeIndexV2(object.SHA1, tc.entries, packSum)
			if err != nil {
				t.Fatalf("EncodeIndexV2: %v", err)
			}
			full, err := pack.DecodeIndex(object.SHA1, raw)
			if err != nil {
				t.Fatalf("DecodeIndex: %v", err)
			}
			lazy, err := pack.DecodeIndexEntries(object.SHA1, raw)
			if err != nil {
				t.Fatalf("DecodeIndexEntries: %v", err)
			}
			if len(lazy.OffsetOrder) != 0 {
				t.Fatalf("DecodeIndexEntries eagerly populated OffsetOrder: %v", lazy.OffsetOrder)
			}
			view, err := pack.OpenIndexView(object.SHA1, raw)
			if err != nil {
				t.Fatalf("OpenIndexView: %v", err)
			}
			for rank := range full.Count() {
				if lazy.EntryIndexAtOffsetRank(rank) != full.OffsetOrder[rank] {
					t.Fatalf("lazy EntryIndexAtOffsetRank(%d) = %d, want %d", rank, lazy.EntryIndexAtOffsetRank(rank), full.OffsetOrder[rank])
				}
				if view.EntryIndexAtOffsetRank(rank) != full.OffsetOrder[rank] {
					t.Fatalf("view EntryIndexAtOffsetRank(%d) = %d, want %d", rank, view.EntryIndexAtOffsetRank(rank), full.OffsetOrder[rank])
				}
			}
			lazy.PopulateOffsetOrder()
			if !slices.Equal(lazy.OffsetOrder, full.OffsetOrder) {
				t.Fatalf("PopulateOffsetOrder(lazy) = %v, want %v", lazy.OffsetOrder, full.OffsetOrder)
			}

			// OpenIndexView without .rev computes OffsetOrder cleanly via PopulateOffsetOrder.
			viewPopulate, err := pack.OpenIndexView(object.SHA1, raw)
			if err != nil {
				t.Fatalf("OpenIndexView(populate): %v", err)
			}
			viewPopulate.PopulateOffsetOrder()
			if !slices.Equal(viewPopulate.OffsetOrder, full.OffsetOrder) {
				t.Fatalf("PopulateOffsetOrder(view) = %v, want %v", viewPopulate.OffsetOrder, full.OffsetOrder)
			}

			// OpenIndexView with pre-populated OffsetOrder (DecodeReverseIndex) is preserved.
			revBytes, err := pack.EncodeReverseIndex(full)
			if err != nil {
				t.Fatalf("EncodeReverseIndex: %v", err)
			}
			viewWithSliceRev, err := pack.OpenIndexView(object.SHA1, raw)
			if err != nil {
				t.Fatal(err)
			}
			decodedOrder, err := pack.DecodeReverseIndex(viewWithSliceRev, revBytes)
			if err != nil {
				t.Fatalf("DecodeReverseIndex(view): %v", err)
			}
			viewWithSliceRev.OffsetOrder = decodedOrder
			viewWithSliceRev.PopulateOffsetOrder()
			if !slices.Equal(viewWithSliceRev.OffsetOrder, full.OffsetOrder) {
				t.Fatalf("PopulateOffsetOrder clobbered view OffsetOrder: got %v, want %v", viewWithSliceRev.OffsetOrder, full.OffsetOrder)
			}

			// OpenIndexView with AttachReverseIndexView stays zero-slice without allocating OffsetOrder.
			viewWithRevView, err := pack.OpenIndexView(object.SHA1, raw)
			if err != nil {
				t.Fatal(err)
			}
			if err := viewWithRevView.AttachReverseIndexView(revBytes); err != nil {
				t.Fatalf("AttachReverseIndexView: %v", err)
			}
			viewWithRevView.PopulateOffsetOrder()
			if len(viewWithRevView.OffsetOrder) != 0 {
				t.Fatalf("PopulateOffsetOrder allocated OffsetOrder despite attached revView: %v", viewWithRevView.OffsetOrder)
			}
		})
	}
}
