package pack_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"pgregory.net/rapid"
)

func TestReverseIndexAndSidecarHelpers(t *testing.T) {
	t.Parallel()

	if _, err := pack.EncodeReverseIndex(nil); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("expected ErrInvalidPack for nil PackIndex, got %v", err)
	}
	if _, err := pack.DecodeReverseIndex(nil, nil); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("expected ErrInvalidPack for nil PackIndex, got %v", err)
	}

	idA, _ := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{0x10}, 20))
	idB, _ := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{0x20}, 20))
	packSum, _ := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{0xaa}, 20))

	idxBytes, err := pack.EncodeIndexV2(object.SHA1, []pack.IndexEntry{
		{ID: idA, Offset: 100, CRC32: 1, HasCRC32: true},
		{ID: idB, Offset: 20, CRC32: 2, HasCRC32: true},
	}, packSum)
	if err != nil {
		t.Fatalf("EncodeIndexV2: %v", err)
	}
	idx, err := pack.DecodeIndex(object.SHA1, idxBytes)
	if err != nil {
		t.Fatalf("DecodeIndex: %v", err)
	}

	revBytes, err := pack.EncodeReverseIndex(idx)
	if err != nil {
		t.Fatalf("EncodeReverseIndex: %v", err)
	}
	order, err := pack.DecodeReverseIndex(idx, revBytes)
	if err != nil || !slices.Equal(order, []uint32{1, 0}) {
		t.Fatalf("DecodeReverseIndex = (%v, %v), want ([1 0], nil)", order, err)
	}

	// Bad magic, bad version, bad hash ID, bad trailer, swapped non-monotonic offsets, duplicate entry.
	badMagic := slices.Clone(revBytes)
	copy(badMagic[:4], "NOPE")
	if _, err := pack.DecodeReverseIndex(idx, badMagic); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("expected ErrInvalidPack for bad magic, got %v", err)
	}

	badVersion := slices.Clone(revBytes)
	binary.BigEndian.PutUint32(badVersion[4:8], 2)
	if _, err := pack.DecodeReverseIndex(idx, badVersion); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("expected ErrInvalidPack for bad version, got %v", err)
	}

	badTrailer := slices.Clone(revBytes)
	badTrailer[len(badTrailer)-1] ^= 0xff
	if _, err := pack.DecodeReverseIndex(idx, badTrailer); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("expected ErrInvalidPack for bad trailer, got %v", err)
	}

	nonMonotonic, err := pack.EncodeTableSidecar(object.SHA1, pack.ReverseIndexMagic, pack.ReverseIndexVersion1, []uint32{0, 1}, 0, packSum)
	if err != nil {
		t.Fatalf("EncodeTableSidecar: %v", err)
	}
	if _, err := pack.DecodeReverseIndex(idx, nonMonotonic); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("expected ErrInvalidPack for non-monotonic .rev order, got %v", err)
	}

	dupSidecar, err := pack.EncodeTableSidecar(object.SHA1, pack.ReverseIndexMagic, pack.ReverseIndexVersion1, []uint32{1, 1}, 0, packSum)
	if err != nil {
		t.Fatalf("EncodeTableSidecar: %v", err)
	}
	if _, err := pack.DecodeReverseIndex(idx, dupSidecar); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("expected ErrInvalidPack for duplicate .rev entry, got %v", err)
	}
}

func TestRapidReverseIndexRoundTrip(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		n := rapid.IntRange(0, 12).Draw(rt, "n")
		entries := make([]pack.IndexEntry, 0, n)
		seen := make(map[object.ID]bool, n)
		for i := range n {
			raw := rapid.SliceOfN(rapid.Byte(), format.RawSize(), format.RawSize()).Draw(rt, "raw")
			raw[0] |= 1
			id, _ := object.IDFromRawBytes(format, raw)
			if seen[id] {
				continue
			}
			seen[id] = true
			entries = append(entries, pack.IndexEntry{ID: id, Offset: uint64(12 + (n-i)*16), HasCRC32: true})
		}
		packSum, _ := object.IDFromRawBytes(format, bytes.Repeat([]byte{0xcd}, format.RawSize()))
		idxBytes, err := pack.EncodeIndexV2(format, entries, packSum)
		if err != nil {
			rt.Fatal(err)
		}
		idx, err := pack.DecodeIndex(format, idxBytes)
		if err != nil {
			rt.Fatal(err)
		}
		revBytes, err := pack.EncodeReverseIndex(idx)
		if err != nil {
			rt.Fatal(err)
		}
		got, err := pack.DecodeReverseIndex(idx, revBytes)
		if err != nil || !slices.Equal(got, idx.OffsetOrder) {
			rt.Fatalf("DecodeReverseIndex mismatch: got=%v want=%v err=%v", got, idx.OffsetOrder, err)
		}
	})
}

func TestAttachReverseIndexViewMultiWordBitsetAndValidation(t *testing.T) {
	t.Parallel()

	// Construct > 64 entries (100 entries) to exercise multiple uint64 bitset words in AttachReverseIndexView.
	const count = 100
	entries := make([]pack.IndexEntry, count)
	for i := range count {
		var raw [20]byte
		raw[0] = byte(i + 1)
		raw[19] = byte(count - i)
		id, err := object.IDFromRawBytes(object.SHA1, raw[:])
		if err != nil {
			t.Fatal(err)
		}
		// Reverse offsets so OID order != offset order.
		entries[i] = pack.IndexEntry{
			ID:       id,
			Offset:   uint64(12 + (count-i)*32),
			CRC32:    uint32(i + 10),
			HasCRC32: true,
		}
	}
	packSum, _ := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{0x77}, 20))
	idxBytes, err := pack.EncodeIndexV2(object.SHA1, entries, packSum)
	if err != nil {
		t.Fatalf("EncodeIndexV2: %v", err)
	}
	decIdx, err := pack.DecodeIndex(object.SHA1, idxBytes)
	if err != nil {
		t.Fatalf("DecodeIndex: %v", err)
	}
	viewIdx, err := pack.OpenIndexView(object.SHA1, idxBytes)
	if err != nil {
		t.Fatalf("OpenIndexView: %v", err)
	}

	revBytes, err := pack.EncodeReverseIndex(decIdx)
	if err != nil {
		t.Fatalf("EncodeReverseIndex: %v", err)
	}
	if err := viewIdx.AttachReverseIndexView(revBytes); err != nil {
		t.Fatalf("AttachReverseIndexView: %v", err)
	}
	if viewIdx.OffsetOrder != nil || viewIdx.Entries != nil {
		t.Fatalf("AttachReverseIndexView allocated OffsetOrder or Entries")
	}

	for rank := range count {
		if got, want := viewIdx.EntryIndexAtOffsetRank(rank), decIdx.OffsetOrder[rank]; got != want {
			t.Fatalf("rank %d: got %d, want %d", rank, got, want)
		}
	}

	// Duplicate position in the second uint64 word (index >= 64) must fail with ErrInvalidPack.
	dupWords := slices.Clone(decIdx.OffsetOrder)
	dupWords[10] = 75
	dupWords[20] = 75
	dupRev, err := pack.EncodeTableSidecar(object.SHA1, pack.ReverseIndexMagic, pack.ReverseIndexVersion1, dupWords, 0, packSum)
	if err != nil {
		t.Fatal(err)
	}
	freshView, _ := pack.OpenIndexView(object.SHA1, idxBytes)
	if err := freshView.AttachReverseIndexView(dupRev); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("expected ErrInvalidPack for duplicate position 75 in second bitset word, got %v", err)
	}

	// Out-of-range index position == count must fail with ErrInvalidPack.
	oobWords := slices.Clone(decIdx.OffsetOrder)
	oobWords[count-1] = count
	oobRev, _ := pack.EncodeTableSidecar(object.SHA1, pack.ReverseIndexMagic, pack.ReverseIndexVersion1, oobWords, 0, packSum)
	if err := freshView.AttachReverseIndexView(oobRev); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("expected ErrInvalidPack for out-of-bounds position %d, got %v", count, err)
	}

	// Non-monotonic offsets across bitset words must fail with ErrInvalidPack.
	swappedWords := slices.Clone(decIdx.OffsetOrder)
	swappedWords[0], swappedWords[1] = swappedWords[1], swappedWords[0]
	swappedRev, _ := pack.EncodeTableSidecar(object.SHA1, pack.ReverseIndexMagic, pack.ReverseIndexVersion1, swappedWords, 0, packSum)
	if err := freshView.AttachReverseIndexView(swappedRev); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("expected ErrInvalidPack for swapped non-monotonic .rev entries, got %v", err)
	}

	// 32-bit overflow guard: numEntries = 0x40000000 must not wrap 12 + numEntries*4 + 2*rawSize to 52
	// and falsely accept a valid 0-entry 52-byte .rev table as having 2^30 entries!
	validEmpty52, err := pack.EncodeTableSidecar(object.SHA1, pack.ReverseIndexMagic, pack.ReverseIndexVersion1, nil, 0, packSum)
	if err != nil || len(validEmpty52) != 52 {
		t.Fatalf("EncodeTableSidecar(0 entries) = (len=%d, err=%v), want len=52", len(validEmpty52), err)
	}
	if err := pack.VerifyTableSidecar(object.SHA1, validEmpty52, 0x40000000, pack.ReverseIndexVersion1, packSum, pack.ReverseIndexMagic, ".rev"); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("expected ErrInvalidPack on 0x40000000 entry count overflow probe, got %v", err)
	}
}

func TestRapidAttachReverseIndexViewDifferential(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		n := rapid.IntRange(0, 140).Draw(rt, "n")
		seen := make(map[object.ID]bool, n)
		entries := make([]pack.IndexEntry, 0, n)
		for i := range n {
			raw := rapid.SliceOfN(rapid.Byte(), format.RawSize(), format.RawSize()).Draw(rt, "raw")
			raw[0] |= 1
			id, _ := object.IDFromRawBytes(format, raw)
			if seen[id] {
				continue
			}
			seen[id] = true
			entries = append(entries, pack.IndexEntry{ID: id, Offset: uint64(12 + (n-i)*24), HasCRC32: true})
		}
		packSum, _ := object.IDFromRawBytes(format, bytes.Repeat([]byte{0xab}, format.RawSize()))
		idxBytes, err := pack.EncodeIndexV2(format, entries, packSum)
		if err != nil {
			rt.Fatal(err)
		}
		decIdx, err := pack.DecodeIndex(format, idxBytes)
		if err != nil {
			rt.Fatal(err)
		}
		viewIdx, err := pack.OpenIndexView(format, idxBytes)
		if err != nil {
			rt.Fatal(err)
		}
		revBytes, err := pack.EncodeReverseIndex(viewIdx)
		if err != nil {
			rt.Fatal(err)
		}
		viewIdx2, err := pack.OpenIndexView(format, idxBytes)
		if err != nil {
			rt.Fatal(err)
		}
		if err := viewIdx2.AttachReverseIndexView(revBytes); err != nil {
			rt.Fatalf("AttachReverseIndexView: %v", err)
		}
		if viewIdx2.OffsetOrder != nil {
			rt.Fatalf("AttachReverseIndexView allocated OffsetOrder")
		}
		decRev, err := pack.DecodeReverseIndex(viewIdx2, revBytes)
		if err != nil || !slices.Equal(decRev, decIdx.OffsetOrder) {
			rt.Fatalf("DecodeReverseIndex(viewIdx2) = (%v, %v), want %v", decRev, err, decIdx.OffsetOrder)
		}
		for rank := range viewIdx2.OffsetRankCount() {
			if viewIdx2.EntryIndexAtOffsetRank(rank) != decIdx.OffsetOrder[rank] {
				rt.Fatalf("rank %d mismatch", rank)
			}
		}
	})
}
