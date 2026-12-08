package midx_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/pack"
	"pgregory.net/rapid"
)

func TestMIDXCodecV1V2AndLargeOffsets(t *testing.T) {
	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			mkID := func(prefixByte byte, fill byte) object.ID {
				raw := make([]byte, format.RawSize())
				raw[0] = prefixByte
				for i := 1; i < len(raw); i++ {
					raw[i] = fill
				}
				id, err := object.IDFromRawBytes(format, raw)
				if err != nil {
					t.Fatalf("IDFromRawBytes: %v", err)
				}
				return id
			}

			idA := mkID(0x0a, 0x11)
			idB := mkID(0x7f, 0x22)
			idC := mkID(0xf0, 0x33)

			packsV1 := []string{"pack-aaaa.idx", "pack-bbbb.idx"}
			entriesNoLOFF := []midx.Entry{
				{ID: idC, PackIndex: 1, Offset: 0x90000000},
				{ID: idA, PackIndex: 0, Offset: 12},
				{ID: idB, PackIndex: 1, Offset: 4096},
			}
			encodedV1, sumV1, err := midx.Encode(format, midx.Version1, packsV1, entriesNoLOFF)
			if err != nil {
				t.Fatalf("EncodeMIDX v1: %v", err)
			}
			decV1, err := midx.Decode(format, encodedV1)
			if err != nil {
				t.Fatalf("DecodeMIDX v1: %v", err)
			}
			if decV1.Version != midx.Version1 || decV1.HasLOFF || decV1.Checksum != sumV1 {
				t.Fatalf("unexpected v1 header/trailer: %+v", decV1)
			}
			if !slices.Equal(decV1.PackNames, packsV1) {
				t.Fatalf("PackNames = %v, want %v", decV1.PackNames, packsV1)
			}
			gotC, posC, ok := decV1.Find(idC)
			if !ok || posC != 2 || gotC.Offset != 0x90000000 || gotC.PackIndex != 1 {
				t.Fatalf("Find(idC) = (%+v, %d, %v)", gotC, posC, ok)
			}
			if matches := decV1.MatchPrefix("0a"); !slices.Equal(matches, []object.ID{idA}) {
				t.Fatalf("MatchPrefix(0a) = %v, want [%s]", matches, idA)
			}

			packsV2 := []string{"pack-zzzz.idx", "pack-aaaa.idx"}
			if _, _, err := midx.Encode(format, midx.Version1, packsV2, entriesNoLOFF); !errors.Is(err, midx.ErrInvalidOptions) {
				t.Fatalf("EncodeMIDX v1 with unsorted PNAM = %v, want ErrInvalidMIDXOptions", err)
			}
			entriesWithLOFF := []midx.Entry{
				{ID: idA, PackIndex: 0, Offset: 128},
				{ID: idB, PackIndex: 1, Offset: 0x90000000},
				{ID: idC, PackIndex: 0, Offset: 0x1_2345_6780},
			}
			encodedV2, sumV2, err := midx.Encode(format, midx.Version2, packsV2, entriesWithLOFF)
			if err != nil {
				t.Fatalf("EncodeMIDX v2 with LOFF: %v", err)
			}
			decV2, err := midx.Decode(format, encodedV2)
			if err != nil {
				t.Fatalf("DecodeMIDX v2 with LOFF: %v", err)
			}
			if decV2.Version != midx.Version2 || !decV2.HasLOFF || decV2.Checksum != sumV2 {
				t.Fatalf("unexpected v2 LOFF decode: %+v", decV2)
			}
			if !slices.Equal(decV2.PackNames, packsV2) {
				t.Fatalf("v2 PackNames = %v, want %v", decV2.PackNames, packsV2)
			}
			for _, want := range entriesWithLOFF {
				got, _, found := decV2.Find(want.ID)
				if !found || got != want {
					t.Fatalf("Find(%s) = (%+v, %v), want %+v", want.ID, got, found, want)
				}
			}

			corrupt := slices.Clone(encodedV2)
			corrupt[len(corrupt)-1] ^= 0xff
			if _, err := midx.Decode(format, corrupt); !errors.Is(err, pack.ErrInvalid) {
				t.Fatalf("DecodeMIDX with corrupt trailer = %v, want ErrInvalidPack", err)
			}

			otherFormat := object.SHA256
			if format == object.SHA256 {
				otherFormat = object.SHA1
			}
			if _, err := midx.Decode(otherFormat, encodedV1); !errors.Is(err, pack.ErrInvalid) {
				t.Fatalf("DecodeMIDX with wrong format = %v, want ErrInvalidPack", err)
			}
		})
	}

	rawID := make([]byte, 20)
	rawID[0] = 0x42
	id1, _ := object.IDFromRawBytes(object.SHA1, rawID)
	baseMIDX, _, err := midx.Encode(object.SHA1, midx.Version1, []string{"pack-1111.idx"}, []midx.Entry{
		{ID: id1, PackIndex: 0, Offset: 32},
	})
	if err != nil {
		t.Fatal(err)
	}
	body := baseMIDX[:len(baseMIDX)-20]
	oldChunkCount := body[6]
	newChunkCount := oldChunkCount + 1
	oldTableEnd := 12 + int(oldChunkCount+1)*12
	var rebuilt bytes.Buffer
	hdr := slices.Clone(body[:12])
	hdr[6] = newChunkCount
	rebuilt.Write(hdr)
	for i := 0; i <= int(oldChunkCount); i++ {
		row := slices.Clone(body[12+i*12 : 12+(i+1)*12])
		off := binary.BigEndian.Uint64(row[4:12]) + 12
		if i == int(oldChunkCount) {
			var zRow [12]byte
			copy(zRow[0:4], "ZZZZ")
			binary.BigEndian.PutUint64(zRow[4:12], off)
			rebuilt.Write(zRow[:])
			var term [12]byte
			binary.BigEndian.PutUint64(term[4:12], off+4)
			rebuilt.Write(term[:])
		} else {
			binary.BigEndian.PutUint64(row[4:12], off)
			rebuilt.Write(row)
		}
	}
	rebuilt.Write(body[oldTableEnd:])
	rebuilt.Write([]byte("extra"[:4]))
	rawHasher, err := object.NewRawHasher(object.SHA1)
	if err != nil {
		t.Fatalf("NewRawHasher: %v", err)
	}
	_, _ = rawHasher.Write(rebuilt.Bytes())
	sumID, err := rawHasher.SumID()
	if err != nil {
		t.Fatalf("SumID: %v", err)
	}
	rebuilt.Write(sumID.RawBytes())

	decWithUnknown, err := midx.Decode(object.SHA1, rebuilt.Bytes())
	if err != nil {
		t.Fatalf("DecodeMIDX with unknown chunk ZZZZ failed: %v", err)
	}
	if got, _, ok := decWithUnknown.Find(id1); !ok || got.Offset != 32 {
		t.Fatalf("Find after unknown chunk = (%+v, %v)", got, ok)
	}
	viewWithUnknown, err := midx.OpenView(object.SHA1, rebuilt.Bytes())
	if err != nil {
		t.Fatalf("OpenMIDXView with unknown chunk ZZZZ failed: %v", err)
	}
	if viewWithUnknown.Entries != nil || viewWithUnknown.Count() != 1 || viewWithUnknown.Entry(0) != decWithUnknown.Entry(0) {
		t.Fatalf("OpenMIDXView unknown chunk = (%+v, count=%d)", viewWithUnknown, viewWithUnknown.Count())
	}
}

func TestOpenMIDXViewEquivalenceBoundsAndCorruptions(t *testing.T) {
	t.Parallel()

	var nilMIDX *midx.Decoded
	if nilMIDX.Count() != 0 {
		t.Fatalf("nil Count() = %d, want 0", nilMIDX.Count())
	}
	if _, pos, ok := nilMIDX.Find(object.SHA1.EmptyBlobID()); ok || pos != -1 {
		t.Fatalf("nil Find() = (%d, %v)", pos, ok)
	}
	if got := nilMIDX.MatchPrefix("e6"); got != nil {
		t.Fatalf("nil MatchPrefix() = %v, want nil", got)
	}
	if fp, order := midx.InferPreferredPackOrder(object.SHA1, nil, 0, nil); fp != 0 || order != nil {
		t.Fatalf("nil InferMIDXPreferredPackOrder = (%d, %v), want (0, nil)", fp, order)
	}
	assertPanics := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("%s: expected panic", name)
			}
		}()
		fn()
	}
	assertPanics("nil Entry(0)", func() { _ = nilMIDX.Entry(0) })

	recomputeTrailer := func(format object.Format, raw []byte) []byte {
		cp := slices.Clone(raw)
		bodyEnd := len(cp) - format.RawSize()
		sum, err := pack.ComputeRawStreamDigest(format, cp[:bodyEnd])
		if err != nil {
			t.Fatalf("ComputeRawStreamDigest: %v", err)
		}
		copy(cp[bodyEnd:], sum.RawBytes())
		return cp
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

			// Empty entry table (0 indexed objects).
			emptyBytes, _, err := midx.Encode(format, midx.Version1, []string{"pack-empty.idx"}, nil)
			if err != nil {
				t.Fatalf("EncodeMIDX(empty): %v", err)
			}
			emptyDec, err := midx.Decode(format, emptyBytes)
			if err != nil {
				t.Fatalf("DecodeMIDX(empty): %v", err)
			}
			emptyView, err := midx.OpenView(format, emptyBytes)
			if err != nil {
				t.Fatalf("OpenMIDXView(empty): %v", err)
			}
			if emptyDec.Count() != 0 || emptyView.Count() != 0 || emptyView.Entries != nil {
				t.Fatalf("empty Count/Entries mismatch: dec=%d view=%d viewEntries=%v", emptyDec.Count(), emptyView.Count(), emptyView.Entries)
			}
			assertPanics("empty Entry(0)", func() { _ = emptyView.Entry(0) })

			idA := mkID(0x10, 0x11)
			idB := mkID(0x10, 0x22)
			idC := mkID(0xfe, 0x33)
			packs := []string{"pack-bbbb.idx", "pack-aaaa.idx"}
			entries := []midx.Entry{
				{ID: idA, PackIndex: 0, Offset: 64},
				{ID: idB, PackIndex: 1, Offset: 0x80000010},
				{ID: idC, PackIndex: 0, Offset: 0x2_0000_0040},
			}
			encoded, sum, err := midx.Encode(format, midx.Version2, packs, entries)
			if err != nil {
				t.Fatalf("EncodeMIDX: %v", err)
			}

			// Verify DecodeMIDX detaches from input slice.
			mutableBuf := slices.Clone(encoded)
			dec, err := midx.Decode(format, mutableBuf)
			if err != nil {
				t.Fatalf("DecodeMIDX: %v", err)
			}
			clear(mutableBuf)
			if dec.Count() != 3 || dec.Entry(2) != entries[2] {
				t.Fatalf("DecodeMIDX retained slice view into mutated buffer: %+v", dec.Entry(2))
			}

			view, err := midx.OpenView(format, encoded)
			if err != nil {
				t.Fatalf("OpenMIDXView: %v", err)
			}
			if view.Entries != nil {
				t.Fatalf("OpenMIDXView allocated Entries slice: %v", view.Entries)
			}
			if view.Count() != dec.Count() || view.Checksum != sum || !view.HasLOFF {
				t.Fatalf("OpenMIDXView metadata = %+v", view)
			}
			for i := range view.Count() {
				if view.Entry(i) != dec.Entry(i) {
					t.Fatalf("Entry(%d): view=%+v dec=%+v", i, view.Entry(i), dec.Entry(i))
				}
			}
			assertPanics("view Entry(-1)", func() { _ = view.Entry(-1) })
			assertPanics("view Entry(Count)", func() { _ = view.Entry(view.Count()) })
			assertPanics("dec Entry(-1)", func() { _ = dec.Entry(-1) })
			assertPanics("dec Entry(Count)", func() { _ = dec.Entry(dec.Count()) })

			for _, want := range entries {
				ge, gp, gok := view.Find(want.ID)
				de, dp, dok := dec.Find(want.ID)
				if !gok || !dok || ge != de || gp != dp {
					t.Fatalf("Find(%s): view=(%+v,%d,%v) dec=(%+v,%d,%v)", want.ID, ge, gp, gok, de, dp, dok)
				}
			}
			if got := view.MatchPrefix("10"); !slices.Equal(got, []object.ID{idA, idB}) {
				t.Fatalf("view.MatchPrefix(10) = %v, want [%s %s]", got, idA, idB)
			}

			// Verify VerifyMIDXLayer works identically over OpenMIDXView.
			revBytes, err := midx.EncodeReverseIndex(format, entries, 1, 0, sum)
			if err != nil {
				t.Fatalf("EncodeMIDXReverseIndex: %v", err)
			}
			idx0Bytes, err := pack.EncodeIndexV2(format, []pack.IndexEntry{
				{ID: idA, Offset: 64, CRC32: 1, HasCRC32: true},
				{ID: idC, Offset: 0x2_0000_0040, CRC32: 2, HasCRC32: true},
			}, mkID(0xaa, 0x01))
			if err != nil {
				t.Fatal(err)
			}
			idx0, err := pack.OpenIndexView(format, idx0Bytes)
			if err != nil {
				t.Fatal(err)
			}
			idx1Bytes, err := pack.EncodeIndexV2(format, []pack.IndexEntry{
				{ID: idB, Offset: 0x80000010, CRC32: 3, HasCRC32: true},
			}, mkID(0xbb, 0x02))
			if err != nil {
				t.Fatal(err)
			}
			idx1, err := pack.OpenIndexView(format, idx1Bytes)
			if err != nil {
				t.Fatal(err)
			}
			var rep object.VerifyReport
			if err := midx.VerifyLayer(t.Context(), format, "multi-pack-index", "multi-pack-index.rev", view, sum, 0, []*pack.Index{idx0, idx1}, revBytes, make(map[object.ID]string), false, &rep); err != nil {
				t.Fatalf("VerifyMIDXLayer(view): %v", err)
			}
			if !rep.OK() {
				t.Fatalf("VerifyMIDXLayer(view) findings = %+v", rep.Findings)
			}

			// Structural corruption cases rejected identically by OpenMIDXView and DecodeMIDX.
			if _, err := midx.OpenView(object.FormatUnset, encoded); !errors.Is(err, object.ErrInvalidID) {
				t.Fatalf("OpenMIDXView(FormatUnset) = %v, want ErrInvalidID", err)
			}

			chunkOffset := func(raw []byte, wantCID string) int {
				cnt := int(raw[6])
				for i := range cnt {
					row := 12 + i*12
					if string(raw[row:row+4]) == wantCID {
						return int(binary.BigEndian.Uint64(raw[row+4 : row+12]))
					}
				}
				t.Fatalf("chunk %s not found", wantCID)
				return 0
			}

			var badCases []struct {
				name string
				data []byte
			}
			badCases = append(badCases, struct {
				name string
				data []byte
			}{"too-short", []byte("MIDX")})

			mut := func(name string, edit func([]byte)) {
				cp := slices.Clone(encoded)
				edit(cp)
				badCases = append(badCases, struct {
					name string
					data []byte
				}{name, recomputeTrailer(format, cp)})
			}
			mut("bad-magic", func(b []byte) { copy(b[0:4], "BAD!") })
			mut("bad-version", func(b []byte) { b[4] = 99 })
			mut("bad-byte7", func(b []byte) { b[7] = 1 })
			mut("zero-packs", func(b []byte) { binary.BigEndian.PutUint32(b[8:12], 0) })
			mut("huge-pack-count", func(b []byte) { binary.BigEndian.PutUint32(b[8:12], 0xffffffff) })
			mut("first-chunk-bad-start", func(b []byte) {
				off := binary.BigEndian.Uint64(b[16:24])
				binary.BigEndian.PutUint64(b[16:24], off+4)
			})
			mut("zero-chunk-id", func(b []byte) { copy(b[12:16], "\x00\x00\x00\x00") })
			mut("duplicate-chunk-id", func(b []byte) { copy(b[24:28], b[12:16]) })
			mut("missing-required-chunk", func(b []byte) { copy(b[12:16], "ZZZZ") })
			mut("bad-terminator", func(b []byte) {
				termOff := 12 + int(b[6])*12
				b[termOff] = 'X'
			})
			mut("pnam-nonzero-padding", func(b []byte) {
				oidfOff := chunkOffset(b, midx.ChunkOIDF)
				b[oidfOff-1] = 'x'
			})
			mut("pnam-unsorted-v1", func(b []byte) { b[4] = midx.Version1 })
			mut("oidf-non-monotonic", func(b []byte) {
				oidfOff := chunkOffset(b, midx.ChunkOIDF)
				binary.BigEndian.PutUint32(b[oidfOff+0x10*4:oidfOff+0x11*4], 5)
				binary.BigEndian.PutUint32(b[oidfOff+0x11*4:oidfOff+0x12*4], 1)
			})
			mut("oidl-duplicate-id", func(b []byte) {
				oidlOff := chunkOffset(b, midx.ChunkOIDL)
				rs := format.RawSize()
				copy(b[oidlOff+rs:oidlOff+2*rs], b[oidlOff:oidlOff+rs])
			})
			mut("oidl-fanout-disagreement", func(b []byte) {
				oidlOff := chunkOffset(b, midx.ChunkOIDL)
				b[oidlOff] = 0x05
			})
			mut("ooff-pack-out-of-range", func(b []byte) {
				ooffOff := chunkOffset(b, midx.ChunkOOFF)
				binary.BigEndian.PutUint32(b[ooffOff:ooffOff+4], 99)
			})
			mut("loff-index-out-of-range", func(b []byte) {
				ooffOff := chunkOffset(b, midx.ChunkOOFF)
				binary.BigEndian.PutUint32(b[ooffOff+4:ooffOff+8], (uint32(1)<<31)|999)
			})

			for _, tc := range badCases {
				_, vErr := midx.OpenView(format, tc.data)
				_, dErr := midx.Decode(format, tc.data)
				if !errors.Is(vErr, pack.ErrInvalid) || !errors.Is(dErr, pack.ErrInvalid) {
					t.Fatalf("%s: OpenMIDXView=%v DecodeMIDX=%v, want ErrInvalidPack", tc.name, vErr, dErr)
				}
			}
		})
	}
}

func TestInferAndMergeMIDXLayers(t *testing.T) {
	t.Parallel()

	mkID := func(b byte) object.ID {
		id, err := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{b}, 20))
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	l0Bytes, l0Sum, err := midx.Encode(object.SHA1, midx.Version1, []string{"pack-aaaa.idx", "pack-bbbb.idx"}, []midx.Entry{
		{ID: mkID(0x01), PackIndex: 0, Offset: 100},
		{ID: mkID(0x02), PackIndex: 1, Offset: 200},
	})
	if err != nil {
		t.Fatal(err)
	}
	l0, err := midx.Decode(object.SHA1, l0Bytes)
	if err != nil {
		t.Fatal(err)
	}
	l0Rev, err := midx.EncodeReverseIndex(object.SHA1, l0.Entries, 1, 0, l0Sum)
	if err != nil {
		t.Fatal(err)
	}

	l1Bytes, _, err := midx.Encode(object.SHA1, midx.Version2, []string{"pack-cccc.idx"}, []midx.Entry{
		{ID: mkID(0x03), PackIndex: 0, Offset: 300},
	})
	if err != nil {
		t.Fatal(err)
	}
	l1, err := midx.Decode(object.SHA1, l1Bytes)
	if err != nil {
		t.Fatal(err)
	}

	prefIdx, pseudoOrder := midx.InferPreferredPackOrder(object.SHA1, l0, 0, l0Rev)
	if prefIdx != 1 || !slices.Equal(pseudoOrder, []int{1, 0}) {
		t.Fatalf("InferMIDXPreferredPackOrder = (%d, %v), want (1, [1 0])", prefIdx, pseudoOrder)
	}

	packNames, merged, oldPreceding, err := midx.MergeLayers(object.SHA1, []*midx.Decoded{l0, l1}, 0, 1, true, func(m *midx.Decoded) []byte {
		if m == l0 {
			return l0Rev
		}
		return nil
	})
	if err != nil {
		t.Fatalf("MergeMIDXLayers: %v", err)
	}
	if !slices.Equal(oldPreceding, []uint32{0, 2}) {
		t.Fatalf("oldPreceding = %v, want [0 2]", oldPreceding)
	}
	if !slices.Equal(packNames, []string{"pack-bbbb.idx", "pack-aaaa.idx", "pack-cccc.idx"}) {
		t.Fatalf("merged packNames = %v", packNames)
	}
	if len(merged) != 3 {
		t.Fatalf("merged len = %d, want 3", len(merged))
	}

	// Verify InferMIDXPreferredPackOrder and MergeMIDXLayers produce identical results over OpenMIDXView layers.
	l0View, err := midx.OpenView(object.SHA1, l0Bytes)
	if err != nil {
		t.Fatal(err)
	}
	l1View, err := midx.OpenView(object.SHA1, l1Bytes)
	if err != nil {
		t.Fatal(err)
	}
	vPrefIdx, vPseudoOrder := midx.InferPreferredPackOrder(object.SHA1, l0View, 0, l0Rev)
	if vPrefIdx != prefIdx || !slices.Equal(vPseudoOrder, pseudoOrder) {
		t.Fatalf("InferMIDXPreferredPackOrder(view) = (%d, %v), want (%d, %v)", vPrefIdx, vPseudoOrder, prefIdx, pseudoOrder)
	}
	vPackNames, vMerged, vOldPreceding, err := midx.MergeLayers(object.SHA1, []*midx.Decoded{l0View, l1View}, 0, 1, true, func(m *midx.Decoded) []byte {
		if m == l0View {
			return l0Rev
		}
		return nil
	})
	if err != nil {
		t.Fatalf("MergeMIDXLayers(view): %v", err)
	}
	if !slices.Equal(vPackNames, packNames) || !slices.Equal(vMerged, merged) || !slices.Equal(vOldPreceding, oldPreceding) {
		t.Fatalf("MergeMIDXLayers(view) = (%v, %v, %v), want (%v, %v, %v)", vPackNames, vMerged, vOldPreceding, packNames, merged, oldPreceding)
	}
}

func TestMIDXCodecRoundTripProperty(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		version := rapid.SampledFrom([]uint8{midx.Version1, midx.Version2}).Draw(rt, "version")
		packCount := rapid.IntRange(1, 5).Draw(rt, "packCount")
		packNames := make([]string, packCount)
		for i := range packCount {
			packNames[i] = fmt.Sprintf("pack-%04d.idx", i)
		}
		if version == midx.Version2 && packCount > 1 {
			slices.Reverse(packNames)
		}
		entryCount := rapid.IntRange(0, 16).Draw(rt, "entryCount")
		seen := make(map[object.ID]bool, entryCount)
		var entries []midx.Entry
		rawSize := format.RawSize()
		for i := range entryCount {
			raw := rapid.SliceOfN(rapid.Byte(), rawSize, rawSize).Draw(rt, fmt.Sprintf("oid-%d", i))
			id, err := object.IDFromRawBytes(format, raw)
			if err != nil || seen[id] || id.IsNull() {
				continue
			}
			seen[id] = true
			off := rapid.Uint64Range(12, 1<<34).Draw(rt, fmt.Sprintf("off-%d", i))
			pIdx := uint32(rapid.IntRange(0, packCount-1).Draw(rt, fmt.Sprintf("pidx-%d", i)))
			entries = append(entries, midx.Entry{ID: id, PackIndex: pIdx, Offset: off})
		}

		encoded, sum, err := midx.Encode(format, version, packNames, entries)
		if err != nil {
			rt.Fatalf("EncodeMIDX: %v", err)
		}
		dec, err := midx.Decode(format, encoded)
		if err != nil {
			rt.Fatalf("DecodeMIDX: %v", err)
		}
		view, err := midx.OpenView(format, encoded)
		if err != nil {
			rt.Fatalf("OpenMIDXView: %v", err)
		}
		if view.Entries != nil {
			rt.Fatalf("OpenMIDXView unexpectedly populated Entries")
		}
		if dec.Checksum != sum || view.Checksum != sum || !slices.Equal(dec.PackNames, packNames) || !slices.Equal(view.PackNames, packNames) || dec.Count() != len(entries) || view.Count() != len(entries) {
			rt.Fatalf("decoded metadata mismatch: dec=%+v view=%+v", dec, view)
		}
		for i := range view.Count() {
			if view.Entry(i) != dec.Entry(i) {
				rt.Fatalf("Entry(%d): view=%+v dec=%+v", i, view.Entry(i), dec.Entry(i))
			}
		}
		for _, want := range entries {
			gotDec, posDec, okDec := dec.Find(want.ID)
			gotView, posView, okView := view.Find(want.ID)
			if !okDec || !okView || gotDec != want || gotView != want || posDec != posView {
				rt.Fatalf("Find(%s): dec=(%+v,%d,%v) view=(%+v,%d,%v), want %+v", want.ID, gotDec, posDec, okDec, gotView, posView, okView, want)
			}
			prefix := want.ID.String()[:4]
			if !slices.Equal(view.MatchPrefix(prefix), dec.MatchPrefix(prefix)) {
				rt.Fatalf("MatchPrefix(%s) mismatch", prefix)
			}
		}
	})
}

func FuzzDecodeMIDXAndChain(f *testing.F) {
	rawID := bytes.Repeat([]byte{0x42}, 20)
	id1, err := object.IDFromRawBytes(object.SHA1, rawID)
	if err == nil {
		if midxBytes, sum, mErr := midx.Encode(object.SHA1, midx.Version1, []string{"pack-1111.idx"}, []midx.Entry{{ID: id1, PackIndex: 0, Offset: 16}}); mErr == nil {
			f.Add(midxBytes)
			if revBytes, rErr := midx.EncodeReverseIndex(object.SHA1, []midx.Entry{{ID: id1, PackIndex: 0, Offset: 16}}, 0, 0, sum); rErr == nil {
				f.Add(revBytes)
			}
		}
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		for _, format := range []object.Format{object.SHA1, object.SHA256} {
			m, dErr := midx.Decode(format, data)
			v, vErr := midx.OpenView(format, data)
			if (dErr == nil) != (vErr == nil) {
				t.Fatalf("DecodeMIDX err=%v vs OpenMIDXView err=%v", dErr, vErr)
			}
			if dErr == nil {
				if v.Count() != m.Count() {
					t.Fatalf("Count mismatch: view=%d dec=%d", v.Count(), m.Count())
				}
				if v.Count() > 0 {
					e0 := v.Entry(0)
					if e0 != m.Entry(0) {
						t.Fatalf("Entry(0) mismatch: %+v vs %+v", e0, m.Entry(0))
					}
					_, _, _ = v.Find(e0.ID)
				}
			}
		}
	})
}

func TestMIDXCodecChainVerificationAndBitmaps(t *testing.T) {
	TestMIDXCodecV1V2AndLargeOffsets(t)
	TestMIDXReverseIndexAndChainCodec(t)
}

func FuzzMIDXDecode(f *testing.F) {
	FuzzDecodeMIDXAndChain(f)
}
