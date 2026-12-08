package midx_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestBTMPAndEmbeddedRIDXDecodingAndValidation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-btmp",
		"REQ-bitmap-midx-order",
	)

	var nilMIDX *midx.Decoded
	if got := nilMIDX.BitmappedPacks(); got != nil {
		t.Fatalf("nil BitmappedPacks = %v, want nil", got)
	}
	if _, err := nilMIDX.EmbeddedReverseOrder(0); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("nil EmbeddedReverseOrder = %v, want ErrInvalidPack", err)
	}
	if err := midx.ValidateBitmappedPacks(nil, 0, nil); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("ValidateBitmappedPacks(nil) = %v, want ErrInvalidPack", err)
	}
	if err := midx.ValidateReverseOrder(nil, 0, nil); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("ValidateMIDXReverseOrder(nil) = %v, want ErrInvalidPack", err)
	}

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			mkID := func(prefixByte, fill byte) object.ID {
				raw := bytes.Repeat([]byte{fill}, format.RawSize())
				raw[0] = prefixByte
				id, err := object.IDFromRawBytes(format, raw)
				if err != nil {
					t.Fatal(err)
				}
				return id
			}

			// 3 packs in PNAM order: pack 0 has 1 selected object, pack 1 is preferred with 2 objects, pack 2 has 0 selected objects.
			packs := []string{"pack-aaaa.idx", "pack-bbbb.idx", "pack-cccc.idx"}
			entries := []midx.Entry{
				{ID: mkID(0x10, 0x01), PackIndex: 0, Offset: 120},
				{ID: mkID(0x20, 0x02), PackIndex: 1, Offset: 64},
				{ID: mkID(0x30, 0x03), PackIndex: 1, Offset: 256},
			}
			baseBytes, _, err := midx.Encode(format, midx.Version1, packs, entries)
			if err != nil {
				t.Fatalf("EncodeMIDX: %v", err)
			}

			// Without RIDX or BTMP, EmbeddedReverseOrder and ValidateBitmappedPacks reject cleanly.
			plainDec, err := midx.Decode(format, baseBytes)
			if err != nil {
				t.Fatal(err)
			}
			if plainDec.BitmappedPacks() != nil {
				t.Fatalf("plain BitmappedPacks = %v, want nil", plainDec.BitmappedPacks())
			}
			if _, err := plainDec.EmbeddedReverseOrder(0); !errors.Is(err, pack.ErrInvalid) {
				t.Fatalf("plain EmbeddedReverseOrder = %v, want ErrInvalidPack", err)
			}
			if err := midx.ValidateBitmappedPacks(plainDec, 0, nil); !errors.Is(err, pack.ErrInvalid) {
				t.Fatalf("plain ValidateBitmappedPacks = %v, want ErrInvalidPack", err)
			}

			// Incremental layer with precedingObjects = 10, preferredPackIndex = 1.
			const preceding uint32 = 10
			revOrder := midx.ComputeReverseOrder(entries, 1)
			// Preferred pack 1 comes first: entries[1] (off 64), entries[2] (off 256), then pack 0: entries[0] (off 120).
			if !slices.Equal(revOrder, []uint32{1, 2, 0}) {
				t.Fatalf("ComputeMIDXReverseOrder = %v, want [1 2 0]", revOrder)
			}

			spans, err := midx.ComputeBitmappedPacks(len(packs), entries, revOrder, preceding)
			if err != nil {
				t.Fatalf("ComputeBitmappedPacks: %v", err)
			}
			wantSpans := []midx.BitmappedPackSpan{
				{BitmapPos: 12, BitmapCount: 1}, // pack 0 after preferred pack 1
				{BitmapPos: 10, BitmapCount: 2}, // preferred pack 1 starts at preceding=10
				{BitmapPos: 0, BitmapCount: 0},  // pack 2 has 0 selected objects -> BitmapPos=0
			}
			if !slices.Equal(spans, wantSpans) {
				t.Fatalf("ComputeBitmappedPacks = %+v, want %+v", spans, wantSpans)
			}

			ridxPayload, err := midx.EncodeEmbeddedReverseOrder(revOrder, preceding)
			if err != nil {
				t.Fatalf("EncodeEmbeddedReverseOrder: %v", err)
			}
			btmpPayload := midx.EncodeBitmappedPacks(spans)

			fullBytes, fullSum, err := midx.AppendChunks(
				format,
				baseBytes,
				midx.ExtraChunk{ID: midx.ChunkRIDX, Data: ridxPayload},
				midx.ExtraChunk{ID: midx.ChunkBTMP, Data: btmpPayload},
			)
			if err != nil {
				t.Fatalf("AppendMIDXChunks: %v", err)
			}

			// Verify both OpenMIDXView and DecodeMIDX (with mutated input buffer) retain BTMP and RIDX.
			mutBuf := slices.Clone(fullBytes)
			dec, err := midx.Decode(format, mutBuf)
			if err != nil {
				t.Fatalf("DecodeMIDX: %v", err)
			}
			clear(mutBuf)

			view, err := midx.OpenView(format, fullBytes)
			if err != nil {
				t.Fatalf("OpenMIDXView: %v", err)
			}
			if !dec.HasRIDX || !dec.HasBTMP || !view.HasRIDX || !view.HasBTMP || dec.Checksum != fullSum || view.Checksum != fullSum {
				t.Fatalf("unexpected flags/checksum: dec=%+v view=%+v", dec, view)
			}
			if !slices.Equal(dec.BitmappedPacks(), wantSpans) || !slices.Equal(view.BitmappedPacks(), wantSpans) {
				t.Fatalf("BitmappedPacks mismatch: dec=%+v view=%+v", dec.BitmappedPacks(), view.BitmappedPacks())
			}

			decOrder, err := dec.EmbeddedReverseOrder(preceding)
			if err != nil || !slices.Equal(decOrder, revOrder) {
				t.Fatalf("dec.EmbeddedReverseOrder = (%v, %v), want %v", decOrder, err, revOrder)
			}
			viewOrder, err := view.EmbeddedReverseOrder(preceding)
			if err != nil || !slices.Equal(viewOrder, revOrder) {
				t.Fatalf("view.EmbeddedReverseOrder = (%v, %v), want %v", viewOrder, err, revOrder)
			}

			// Wrong precedingObjects fails EmbeddedReverseOrder.
			if _, err := dec.EmbeddedReverseOrder(0); !errors.Is(err, pack.ErrInvalid) {
				t.Fatalf("EmbeddedReverseOrder(wrong preceding=0) = %v, want ErrInvalidPack", err)
			}

			// InferMIDXPreferredPackOrder infers preferred pack 1 from embedded RIDX when revData is nil.
			prefIdx, pseudoOrder := midx.InferPreferredPackOrder(format, dec, preceding, nil)
			if prefIdx != 1 || !slices.Equal(pseudoOrder, []int{1, 0, 2}) {
				t.Fatalf("InferMIDXPreferredPackOrder(embedded RIDX) = (%d, %v), want (1, [1 0 2])", prefIdx, pseudoOrder)
			}

			if err := midx.ValidateReverseOrder(dec, preceding, decOrder); err != nil {
				t.Fatalf("ValidateMIDXReverseOrder(dec): %v", err)
			}
			if err := midx.ValidateBitmappedPacks(view, preceding, viewOrder); err != nil {
				t.Fatalf("ValidateBitmappedPacks(view): %v", err)
			}

			// Corruptions in RIDX and BTMP chunks.
			// 1. Wrong BTMP chunk byte length.
			badBTMPLen, _, err := midx.AppendChunks(format, baseBytes, midx.ExtraChunk{ID: midx.ChunkBTMP, Data: btmpPayload[:12]})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := midx.OpenView(format, badBTMPLen); !errors.Is(err, pack.ErrInvalid) {
				t.Fatalf("OpenMIDXView(wrong BTMP len) = %v, want ErrInvalidPack", err)
			}

			// 2. BTMP zero count with non-zero position rejected at OpenMIDXView.
			badZeroPos := slices.Clone(btmpPayload)
			binary.BigEndian.PutUint32(badZeroPos[16:20], 5) // pack 2 has count=0, pos=5
			badZeroBytes, _, err := midx.AppendChunks(format, baseBytes, midx.ExtraChunk{ID: midx.ChunkBTMP, Data: badZeroPos})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := midx.OpenView(format, badZeroBytes); !errors.Is(err, pack.ErrInvalid) {
				t.Fatalf("OpenMIDXView(zero count non-zero pos) = %v, want ErrInvalidPack", err)
			}

			// 3. BTMP range uint32 overflow rejected at OpenMIDXView.
			badOverflow := slices.Clone(btmpPayload)
			binary.BigEndian.PutUint32(badOverflow[0:4], math.MaxUint32)
			binary.BigEndian.PutUint32(badOverflow[4:8], 2)
			badOverflowBytes, _, err := midx.AppendChunks(format, baseBytes, midx.ExtraChunk{ID: midx.ChunkBTMP, Data: badOverflow})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := midx.OpenView(format, badOverflowBytes); !errors.Is(err, pack.ErrInvalid) {
				t.Fatalf("OpenMIDXView(BTMP overflow) = %v, want ErrInvalidPack", err)
			}

			// 4. Wrong RIDX chunk byte length rejected at OpenMIDXView.
			badRIDXLen, _, err := midx.AppendChunks(format, baseBytes, midx.ExtraChunk{ID: midx.ChunkRIDX, Data: ridxPayload[:8]})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := midx.OpenView(format, badRIDXLen); !errors.Is(err, pack.ErrInvalid) {
				t.Fatalf("OpenMIDXView(wrong RIDX len) = %v, want ErrInvalidPack", err)
			}

			// 5. Duplicate position in embedded RIDX rejected by EmbeddedReverseOrder.
			dupRIDX := slices.Clone(ridxPayload)
			copy(dupRIDX[4:8], dupRIDX[0:4])
			dupRIDXBytes, _, err := midx.AppendChunks(format, baseBytes, midx.ExtraChunk{ID: midx.ChunkRIDX, Data: dupRIDX})
			if err != nil {
				t.Fatal(err)
			}
			dupRIDXDec, err := midx.Decode(format, dupRIDXBytes)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := dupRIDXDec.EmbeddedReverseOrder(preceding); !errors.Is(err, pack.ErrInvalid) {
				t.Fatalf("EmbeddedReverseOrder(duplicate) = %v, want ErrInvalidPack", err)
			}

			// 6. BTMP pack ownership mismatch (single-object span so offset ordering cannot mask it).
			wrongPackSpans := []midx.BitmappedPackSpan{
				{BitmapPos: 0, BitmapCount: 0},
				{BitmapPos: 10, BitmapCount: 2},
				{BitmapPos: 12, BitmapCount: 1}, // pack 2 claims pack 0's single object
			}
			wrongPackBytes, _, err := midx.AppendChunks(format, baseBytes, midx.ExtraChunk{ID: midx.ChunkBTMP, Data: midx.EncodeBitmappedPacks(wrongPackSpans)})
			if err != nil {
				t.Fatal(err)
			}
			wrongPackDec, err := midx.Decode(format, wrongPackBytes)
			if err != nil {
				t.Fatal(err)
			}
			if err := midx.ValidateBitmappedPacks(wrongPackDec, preceding, revOrder); !errors.Is(err, pack.ErrInvalid) {
				t.Fatalf("ValidateBitmappedPacks(wrong pack owner) = %v, want ErrInvalidPack", err)
			}

			// 7. Non-increasing pack offsets within a pack rejected by ValidateBitmappedPacks and ValidateMIDXReverseOrder.
			reversedWithinPack := []uint32{2, 1, 0} // entries[2] (off 256) before entries[1] (off 64) in pack 1
			if err := midx.ValidateBitmappedPacks(dec, preceding, reversedWithinPack); !errors.Is(err, pack.ErrInvalid) {
				t.Fatalf("ValidateBitmappedPacks(non-increasing offset) = %v, want ErrInvalidPack", err)
			}
			if err := midx.ValidateReverseOrder(plainDec, preceding, reversedWithinPack); !errors.Is(err, pack.ErrInvalid) {
				t.Fatalf("ValidateMIDXReverseOrder(non-increasing offset) = %v, want ErrInvalidPack", err)
			}

			// 8. Non-contiguous BTMP span gap rejected by ValidateBitmappedPacks.
			gapSpans := []midx.BitmappedPackSpan{
				{BitmapPos: 14, BitmapCount: 1},
				{BitmapPos: 10, BitmapCount: 2},
				{BitmapPos: 0, BitmapCount: 0},
			}
			gapBytes, _, err := midx.AppendChunks(format, baseBytes, midx.ExtraChunk{ID: midx.ChunkBTMP, Data: midx.EncodeBitmappedPacks(gapSpans)})
			if err != nil {
				t.Fatal(err)
			}
			gapDec, err := midx.Decode(format, gapBytes)
			if err != nil {
				t.Fatal(err)
			}
			if err := midx.ValidateBitmappedPacks(gapDec, preceding, revOrder); !errors.Is(err, pack.ErrInvalid) {
				t.Fatalf("ValidateBitmappedPacks(gap) = %v, want ErrInvalidPack", err)
			}

			// 9. Out-of-pseudo-pack-order BTMP spans ([pack 2 preferred, then pack 1, then pack 0]) rejected by ValidateBitmappedPacks.
			threePacks := []string{"pack-0000.idx", "pack-1111.idx", "pack-2222.idx"}
			threeEntries := []midx.Entry{
				{ID: mkID(0x10, 0x11), PackIndex: 0, Offset: 100},
				{ID: mkID(0x20, 0x22), PackIndex: 1, Offset: 100},
				{ID: mkID(0x30, 0x33), PackIndex: 2, Offset: 100},
			}
			threeBase, _, err := midx.Encode(format, midx.Version1, threePacks, threeEntries)
			if err != nil {
				t.Fatal(err)
			}
			badPseudoSpans := []midx.BitmappedPackSpan{
				{BitmapPos: 2, BitmapCount: 1}, // pack 0 placed after pack 1
				{BitmapPos: 1, BitmapCount: 1}, // pack 1 placed before pack 0
				{BitmapPos: 0, BitmapCount: 1}, // pack 2 preferred first
			}
			badPseudoBytes, _, err := midx.AppendChunks(format, threeBase, midx.ExtraChunk{ID: midx.ChunkBTMP, Data: midx.EncodeBitmappedPacks(badPseudoSpans)})
			if err != nil {
				t.Fatal(err)
			}
			badPseudoDec, err := midx.Decode(format, badPseudoBytes)
			if err != nil {
				t.Fatal(err)
			}
			if err := midx.ValidateBitmappedPacks(badPseudoDec, 0, []uint32{2, 1, 0}); !errors.Is(err, pack.ErrInvalid) {
				t.Fatalf("ValidateBitmappedPacks(out-of-pseudo-pack-order) = %v, want ErrInvalidPack", err)
			}

			// 10. AppendMIDXChunks rejects duplicate chunk IDs in extra or colliding with baseMIDX.
			if _, _, err := midx.AppendChunks(
				format,
				baseBytes,
				midx.ExtraChunk{ID: midx.ChunkBTMP, Data: btmpPayload},
				midx.ExtraChunk{ID: midx.ChunkBTMP, Data: btmpPayload},
			); !errors.Is(err, midx.ErrInvalidOptions) {
				t.Fatalf("AppendMIDXChunks(duplicate extra BTMP) = %v, want ErrInvalidMIDXOptions", err)
			}
			if _, _, err := midx.AppendChunks(
				format,
				fullBytes,
				midx.ExtraChunk{ID: midx.ChunkRIDX, Data: ridxPayload},
			); !errors.Is(err, midx.ErrInvalidOptions) {
				t.Fatalf("AppendMIDXChunks(duplicate existing RIDX) = %v, want ErrInvalidMIDXOptions", err)
			}
		})
	}
}

func TestBTMPRoundTripProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-btmp",
		"REQ-bitmap-midx-order",
	)

	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		packCount := rapid.IntRange(1, 5).Draw(rt, "packCount")
		packNames := make([]string, packCount)
		for i := range packCount {
			packNames[i] = fmt.Sprintf("pack-%04d.idx", i)
		}
		preceding := rapid.Uint32Range(0, 1000).Draw(rt, "preceding")
		prefIdx := rapid.IntRange(-1, packCount-1).Draw(rt, "prefIdx")

		entryCount := rapid.IntRange(0, 20).Draw(rt, "entryCount")
		rawSize := format.RawSize()
		seenID := make(map[object.ID]bool, entryCount)
		usedOff := make(map[uint64]bool, entryCount)
		var entries []midx.Entry
		for i := range entryCount {
			raw := rapid.SliceOfN(rapid.Byte(), rawSize, rawSize).Draw(rt, fmt.Sprintf("id-%d", i))
			id, err := object.IDFromRawBytes(format, raw)
			if err != nil || id.IsNull() || seenID[id] {
				continue
			}
			off := rapid.Uint64Range(12, 100000).Draw(rt, fmt.Sprintf("off-%d", i))
			if usedOff[off] {
				continue
			}
			seenID[id] = true
			usedOff[off] = true
			pIdx := uint32(rapid.IntRange(0, packCount-1).Draw(rt, fmt.Sprintf("pidx-%d", i)))
			entries = append(entries, midx.Entry{ID: id, PackIndex: pIdx, Offset: off})
		}
		slices.SortFunc(entries, func(a, b midx.Entry) int {
			return object.CompareID(a.ID, b.ID)
		})

		baseBytes, _, err := midx.Encode(format, midx.Version1, packNames, entries)
		if err != nil {
			rt.Fatalf("EncodeMIDX: %v", err)
		}
		revOrder := midx.ComputeReverseOrder(entries, prefIdx)
		spans, err := midx.ComputeBitmappedPacks(packCount, entries, revOrder, preceding)
		if err != nil {
			rt.Fatalf("ComputeBitmappedPacks: %v", err)
		}
		ridxPayload, err := midx.EncodeEmbeddedReverseOrder(revOrder, preceding)
		if err != nil {
			rt.Fatalf("EncodeEmbeddedReverseOrder: %v", err)
		}
		fullBytes, _, err := midx.AppendChunks(
			format,
			baseBytes,
			midx.ExtraChunk{ID: midx.ChunkRIDX, Data: ridxPayload},
			midx.ExtraChunk{ID: midx.ChunkBTMP, Data: midx.EncodeBitmappedPacks(spans)},
		)
		if err != nil {
			rt.Fatalf("AppendMIDXChunks: %v", err)
		}

		dec, err := midx.Decode(format, fullBytes)
		if err != nil {
			rt.Fatalf("DecodeMIDX: %v", err)
		}
		gotOrder, err := dec.EmbeddedReverseOrder(preceding)
		if err != nil || !slices.Equal(gotOrder, revOrder) {
			rt.Fatalf("EmbeddedReverseOrder = (%v, %v), want %v", gotOrder, err, revOrder)
		}
		if err := midx.ValidateReverseOrder(dec, preceding, gotOrder); err != nil {
			rt.Fatalf("ValidateMIDXReverseOrder: %v", err)
		}
	})
}
