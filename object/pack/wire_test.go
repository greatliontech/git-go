package pack_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/lib/zlibstream"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/delta"
	"github.com/greatliontech/git-go/object/pack"
	"pgregory.net/rapid"
)

func TestPackWireFramingEntryHeadersAndDeltaCodec(t *testing.T) {
	// Pack header v2 and v3 round-trip and invalid header rejection.
	for _, ver := range []uint32{pack.Version2, pack.Version3} {
		hdr, err := pack.EncodeHeader(ver, 42)
		if err != nil {
			t.Fatalf("EncodeHeader(%d): %v", ver, err)
		}
		gotVer, gotCount, err := pack.DecodeHeader(hdr[:])
		if err != nil || gotVer != ver || gotCount != 42 {
			t.Fatalf("DecodeHeader(%d): ver=%d count=%d err=%v", ver, gotVer, gotCount, err)
		}
	}
	if _, err := pack.EncodeHeader(1, 0); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for version 1, got %v", err)
	}
	if _, _, err := pack.DecodeHeader([]byte("PACK\x00\x00\x00\x04\x00\x00\x00\x00")); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for version 4, got %v", err)
	}
	if _, _, err := pack.DecodeHeader([]byte("NOPE\x00\x00\x00\x02\x00\x00\x00\x00")); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for bad magic, got %v", err)
	}
	if _, _, err := pack.DecodeHeader([]byte("PACK\x00")); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for short header, got %v", err)
	}

	// Entry header round-trip across 1..9 byte lengths up to MaxEntryUncompressedSize (2^60-1).
	sizes := []uint64{0, 1, 15, 16, 127, 2047, 65535, 1 << 32, pack.MaxEntryUncompressedSize}
	types := []pack.WireEntryType{
		pack.EntryCommit,
		pack.EntryTree,
		pack.EntryBlob,
		pack.EntryTag,
		pack.EntryOFSDelta,
		pack.EntryRefDelta,
	}
	for _, typ := range types {
		for _, sz := range sizes {
			enc, err := pack.EncodeEntryHeader(typ, sz)
			if err != nil {
				t.Fatalf("EncodeEntryHeader(%d, %d): %v", typ, sz, err)
			}
			if len(enc) < 1 || len(enc) > pack.MaxEntryHeaderBytes {
				t.Fatalf("entry header length %d out of 1..9 bounds", len(enc))
			}
			gotTyp, gotSz, raw, err := pack.DecodeEntryHeader(bytes.NewReader(enc), 12)
			if err != nil || gotTyp != typ || gotSz != sz || !bytes.Equal(raw, enc) {
				t.Fatalf("DecodeEntryHeader(%d, %d): got (%d, %d) err=%v", typ, sz, gotTyp, gotSz, err)
			}
		}
	}

	// Reject entry types 0 and 5, size > 2^60-1, and >9-byte entry headers.
	for _, badType := range []pack.WireEntryType{pack.EntryInvalid, pack.EntryReserved, 8} {
		if _, err := pack.EncodeEntryHeader(badType, 10); !errors.Is(err, pack.ErrInvalid) {
			t.Fatalf("expected ErrInvalid for type %d, got %v", badType, err)
		}
	}
	if _, err := pack.EncodeEntryHeader(pack.EntryBlob, pack.MaxEntryUncompressedSize+1); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for size > 2^60-1, got %v", err)
	}
	tenByteHdr := []byte{0xb0, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x01}
	if _, _, _, err := pack.DecodeEntryHeader(bytes.NewReader(tenByteHdr), 12); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for 10-byte entry header, got %v", err)
	}
	// Verify redundant trailing zero continuation bytes within 9 bytes are accepted (REQ-pack-entry-header-length).
	paddedNineByteHdr := []byte{0xb5, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x00}
	if gotTyp, gotSz, _, err := pack.DecodeEntryHeader(bytes.NewReader(paddedNineByteHdr), 12); err != nil || gotTyp != pack.EntryBlob || gotSz != 5 {
		t.Fatalf("expected padded 9-byte header to decode to (EntryBlob, 5), got (%d, %d, %v)", gotTyp, gotSz, err)
	}

	// OFS-delta backward offset round-trip and bounds checks.
	for _, dist := range []uint64{1, 127, 128, 255, 16384, 1 << 20} {
		enc, err := pack.EncodeOFSDeltaOffset(dist)
		if err != nil {
			t.Fatalf("EncodeOFSDeltaOffset(%d): %v", dist, err)
		}
		entryOff := uint64(pack.HeaderSize) + dist + 100
		baseOff, gotDist, _, err := pack.DecodeOFSDeltaOffset(bytes.NewReader(enc), entryOff, 2)
		if err != nil || gotDist != dist || baseOff != entryOff-dist {
			t.Fatalf("DecodeOFSDeltaOffset(%d): baseOff=%d gotDist=%d err=%v", dist, baseOff, gotDist, err)
		}
	}
	if _, err := pack.EncodeOFSDeltaOffset(0); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for distance 0, got %v", err)
	}
	// Distance pointing into the 12-byte header must fail.
	encDist10, _ := pack.EncodeOFSDeltaOffset(10)
	if _, _, _, err := pack.DecodeOFSDeltaOffset(bytes.NewReader(encDist10), 15, 1); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("expected ErrInvalid when base offset < 12, got %v", err)
	}

	// Zlib stream exact byte consumption (zero over-read past 4-byte Adler-32 trailer) and preset dictionary rejection.
	payload := []byte("exact zlib payload without reading trailing bytes")
	comp, err := pack.DeflateZlib(payload, zlibstream.DefaultCompression)
	if err != nil {
		t.Fatalf("DeflateZlib: %v", err)
	}
	withTrailing := append(slices.Clone(comp), []byte("TRAILING-SENTINEL")...)
	br := bytes.NewReader(withTrailing)
	inflated, consumed, err := pack.InflateZlibEntry(br, 20, uint64(len(payload)), 0, pack.LimitWholeObjectBytes, true)
	if err != nil {
		t.Fatalf("InflateZlibEntry: %v", err)
	}
	if !bytes.Equal(inflated, payload) || !bytes.Equal(consumed, comp) {
		t.Fatalf("unexpected inflated or consumed bytes")
	}
	if br.Len() != len("TRAILING-SENTINEL") {
		t.Fatalf("expected exact %d trailing bytes unread, got %d", len("TRAILING-SENTINEL"), br.Len())
	}

	// Preset dictionary in zlib header (FDICT bit 0x20 set in FLG: 0x78, 0xbb) -> ErrInvalid.
	dictStream := []byte{0x78, 0xbb, 0x00, 0x00, 0x00, 0x01}
	if _, _, err := pack.InflateZlibEntry(bytes.NewReader(dictStream), 20, 12, 0, pack.LimitWholeObjectBytes, false); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for zlib preset dictionary, got %v", err)
	}

	// Corrupt non-zlib 2-byte header with bit 0x20 set in byte 1 ([0x00, 0x20], failing %31 == 0)
	// must be diagnosed as an invalid RFC 1950 header rather than a preset dictionary.
	_, _, badHdrErr := pack.InflateZlibEntry(bytes.NewReader([]byte{0x00, 0x20}), 20, 12, 0, pack.LimitWholeObjectBytes, false)
	var badHdrPackErr *pack.InvalidError
	if !errors.As(badHdrErr, &badHdrPackErr) || badHdrPackErr.Reason != "invalid RFC 1950 zlib header in pack entry" {
		t.Fatalf("expected invalid RFC 1950 header reason for [0x00, 0x20], got %#v", badHdrErr)
	}

	// Delta codec: 4-byte minimum, redundant zero varints, reserved 0x00, copy range, result size, and Encode/Apply round-trip.
	if _, _, _, err := delta.InspectSizes([]byte{0x00, 0x00, 0x00}, 0); !errors.Is(err, delta.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for 3-byte delta (< 4-byte minimum), got %v", err)
	}
	// Redundant zero continuation bytes in varints (REQ-pack-delta-integers) + result size 0 ending at end of delta (REQ-pack-delta-sizes).
	validZeroResultDelta := []byte{0x80, 0x00, 0x80, 0x80}
	bSz, rSz, _, err := delta.InspectSizes(validZeroResultDelta, 0)
	if err != nil || bSz != 0 || rSz != 0 {
		t.Fatalf("expected (0, 0, nil) for zero-result unterminated varint at EOF, got (%d, %d, %v)", bSz, rSz, err)
	}
	outZero, err := delta.Apply(nil, validZeroResultDelta, 0, 0)
	if err != nil || len(outZero) != 0 {
		t.Fatalf("Apply zero result: out=%v err=%v", outZero, err)
	}
	// Reserved instruction 0x00 must fail (REQ-pack-delta-reserved).
	if _, err := delta.Apply([]byte("abcd"), []byte{0x04, 0x01, 0x00, 0x00}, 0, 0); !errors.Is(err, delta.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for reserved 0x00 delta instruction, got %v", err)
	}
	// Copy size 0 means 0x10000 (65536) bytes (REQ-pack-delta-copy).
	base64k := bytes.Repeat([]byte("A"), 0x10000)
	delta64k := []byte{0x80, 0x80, 0x04, 0x80, 0x80, 0x04, 0x80}
	res64k, err := delta.Apply(base64k, delta64k, 0, 0)
	if err != nil || !bytes.Equal(res64k, base64k) {
		t.Fatalf("expected 0x80 copy instruction to copy 0x10000 bytes, err=%v", err)
	}

	// Encode + Apply round-trip across empty, tiny, and multi-block inputs.
	cases := [][2][]byte{
		{nil, nil},
		{[]byte("a"), []byte("b")},
		{[]byte("0123456789abcdef0123456789abcdef"), []byte("prefix-0123456789abcdef0123456789abcdef-suffix")},
		{bytes.Repeat([]byte("pattern-12345678"), 200), append(bytes.Repeat([]byte("pattern-12345678"), 199), []byte("tail-diff")...)},
	}
	for i, tc := range cases {
		deltaBytes := delta.Encode(tc[0], tc[1])
		if len(deltaBytes) < pack.MinDeltaPayloadBytes {
			t.Fatalf("case %d: delta length %d < 4", i, len(deltaBytes))
		}
		got, err := delta.Apply(tc[0], deltaBytes, 0, 0)
		if err != nil || !bytes.Equal(got, tc[1]) {
			t.Fatalf("case %d: Apply round-trip failed: err=%v", i, err)
		}
	}
}

func FuzzPackCodecAndDelta(f *testing.F) {
	f.Add([]byte("base content 0123456789abcdef"), []byte("base content 0123456789abcdef modified"))
	f.Add([]byte(""), []byte("non-empty"))
	f.Add([]byte("non-empty"), []byte(""))
	f.Fuzz(func(t *testing.T, base, target []byte) {
		if len(base) > 65536 || len(target) > 65536 {
			return
		}
		deltaBytes := delta.Encode(base, target)
		if len(deltaBytes) < pack.MinDeltaPayloadBytes {
			t.Fatalf("delta shorter than 4 bytes: %d", len(deltaBytes))
		}
		got, err := delta.Apply(base, deltaBytes, 0, 0)
		if err != nil {
			t.Fatalf("Apply failed on Encode output: %v", err)
		}
		if !bytes.Equal(got, target) {
			t.Fatalf("Apply output mismatch")
		}
		// Also fuzz arbitrary delta decoding without panicking.
		_, _ = delta.Apply(base, target, 0, 65536)
	})
}

func TestRapidPackWireWriteAndIngestProperties(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		ctx := context.Background()
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(t, "format")

		// 1. ofs-delta negative offset round-trip.
		dist := rapid.Uint64Range(1, 1<<40).Draw(t, "ofsDist")
		encDist, err := pack.EncodeOFSDeltaOffset(dist)
		if err != nil {
			t.Fatalf("EncodeOFSDeltaOffset(%d): %v", dist, err)
		}
		baseOff, gotDist, rawDist, err := pack.DecodeOFSDeltaOffset(bytes.NewReader(encDist), dist+100, 1)
		if err != nil || gotDist != dist || baseOff != 100 || !bytes.Equal(rawDist, encDist) {
			t.Fatalf("DecodeOFSDeltaOffset(%d) = (%d, %d, %x, %v)", dist, baseOff, gotDist, rawDist, err)
		}

		// 2. EntryHeader round-trip.
		wireType := rapid.SampledFrom([]pack.WireEntryType{
			pack.EntryCommit, pack.EntryTree, pack.EntryBlob, pack.EntryTag, pack.EntryOFSDelta, pack.EntryRefDelta,
		}).Draw(t, "wireType")
		sz := rapid.Uint64Range(0, 1<<32).Draw(t, "entrySize")
		hdrBytes, err := pack.EncodeEntryHeader(wireType, sz)
		if err != nil {
			t.Fatalf("EncodeEntryHeader: %v", err)
		}
		gotType, gotSz, gotRaw, err := pack.DecodeEntryHeader(bytes.NewReader(hdrBytes), 12)
		if err != nil || gotType != wireType || gotSz != sz || !bytes.Equal(gotRaw, hdrBytes) {
			t.Fatalf("EntryHeader round-trip: got (%v, %d, %x) err=%v", gotType, gotSz, gotRaw, err)
		}

		// 3. Write -> Ingest round-trip with Workspace memory spill.
		st := newStubPackStore(format)
		blobCount := rapid.IntRange(1, 5).Draw(t, "blobCount")
		ids := make([]object.ID, 0, blobCount)
		seen := make(map[object.ID]struct{}, blobCount)
		for range blobCount {
			payload := rapid.SliceOfN(rapid.Byte(), 0, 256).Draw(t, "payload")
			b, err := object.NewBlob(ctx, format, object.NewBytesContent(payload))
			if err != nil {
				t.Fatal(err)
			}
			if err := st.Persist(ctx, b); err != nil {
				t.Fatal(err)
			}
			if _, ok := seen[b.ID()]; !ok {
				seen[b.ID()] = struct{}{}
				ids = append(ids, b.ID())
			}
		}

		wRes, err := pack.Write(ctx, st, ids, pack.DefaultWriteOptions())
		if err != nil {
			t.Fatalf("pack.Write: %v", err)
		}

		dst := newStubPackStore(format)
		spill := rapid.Bool().Draw(t, "spill")
		ingOpts := pack.IngestOptions{
			Store:         dst,
			RecordEntries: true,
		}
		if spill {
			ingOpts.MaxWorkspaceBytes = 8
			ingOpts.Backing = pack.NewFileBackingStorage(&memRandomAccessStorage{})
		}
		ingRes, err := pack.Ingest(ctx, format, bytes.NewReader(wRes.PackBytes), ingOpts)
		if err != nil {
			t.Fatalf("pack.Ingest(spill=%v): %v", spill, err)
		}
		if ingRes.PackChecksum != wRes.PackChecksum || len(ingRes.Entries) != len(ids) {
			t.Fatalf("IngestResult mismatch: %+v vs %d ids", ingRes, len(ids))
		}
		for _, id := range ids {
			gotObj, err := dst.Object(ctx, id)
			if err != nil {
				t.Fatalf("dst.Object(%s): %v", id, err)
			}
			wantObj, _ := st.Object(ctx, id)
			gotBytes, _ := object.ReadAll(ctx, gotObj)
			wantBytes, _ := object.ReadAll(ctx, wantObj)
			if !bytes.Equal(gotBytes, wantBytes) {
				t.Fatalf("payload mismatch for %s", id)
			}
		}
	})
}
