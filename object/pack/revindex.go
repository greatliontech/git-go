package pack

import (
	"encoding/binary"
	"fmt"

	"github.com/greatliontech/git-go/object"
)

// Wire framing constants for pack reverse-index (.rev) sidecars.
const (
	ReverseIndexMagic           = "RIDX"
	ReverseIndexVersion1 uint32 = 1
)

// EncodeTableSidecar encodes a 12-byte-headed uint32 table sidecar (such as .rev or .mtimes)
// with magic, version, hash algorithm ID, words[i]+add entries, and dual trailing checksums.
func EncodeTableSidecar(format object.Format, magic string, version uint32, words []uint32, add uint32, checksum object.ID) ([]byte, error) {
	algoID, err := object.HashAlgorithmID(format)
	if err != nil {
		return nil, err
	}
	if len(magic) != 4 {
		return nil, &InvalidError{Reason: fmt.Sprintf("sidecar magic %q must be 4 bytes", magic)}
	}
	if !checksum.IsSet() || checksum.Format() != format {
		return nil, &object.FormatMismatchError{Expected: format, Actual: checksum.Format(), ID: checksum}
	}
	buf := make([]byte, 0, 12+len(words)*4+2*format.RawSize())
	buf = binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(append(buf, magic...), version), algoID)
	for _, w := range words {
		buf = binary.BigEndian.AppendUint32(buf, w+add)
	}
	return appendTrailerChecksum(format, buf, checksum)
}

// VerifyTableSidecar validates the 12-byte header, byte length, and dual trailing checksums
// of a uint32 table sidecar (such as .rev or .mtimes).
func VerifyTableSidecar(format object.Format, data []byte, numEntries int, expectedVersion uint32, expectedChecksum object.ID, magic, label string) error {
	algoID, err := object.HashAlgorithmID(format)
	if err != nil {
		return err
	}
	if numEntries < 0 {
		return &InvalidError{Reason: fmt.Sprintf("negative %s entry count %d", label, numEntries)}
	}
	expectedLen := 12 + uint64(numEntries)*4 + 2*uint64(format.RawSize())
	if uint64(len(data)) != expectedLen {
		return &InvalidError{Reason: fmt.Sprintf("%s length %d does not match expected %d", label, len(data), expectedLen)}
	}
	if string(data[:4]) != magic {
		return &InvalidError{Reason: "invalid " + label + " magic"}
	}
	if v := binary.BigEndian.Uint32(data[4:8]); v != expectedVersion {
		return &InvalidError{Reason: fmt.Sprintf("unsupported %s version %d", label, v)}
	}
	if h := binary.BigEndian.Uint32(data[8:12]); h != algoID {
		return &InvalidError{Reason: fmt.Sprintf("%s hash algorithm %d does not match %s", label, h, format)}
	}
	trailerStart := 12 + uint64(numEntries)*4
	firstSum, _, err := verifyDualTrailer(format, data, trailerStart, label+" trailer checksum mismatch")
	if err != nil {
		return err
	}
	if firstSum != expectedChecksum {
		return &InvalidError{Offset: trailerStart, Reason: label + " pack checksum does not match expected checksum"}
	}
	return nil
}

func verifySidecarFrame(idx *Index, data []byte, magic, label string, version uint32) error {
	if idx == nil {
		return &InvalidError{Reason: "nil Index"}
	}
	return VerifyTableSidecar(idx.Format, data, idx.Count(), version, idx.PackChecksum, magic, label)
}

// EncodeReverseIndex encodes a RIDX v1 pack reverse index (.rev) for idx.
func EncodeReverseIndex(idx *Index) ([]byte, error) {
	if idx == nil {
		return nil, &InvalidError{Reason: "nil Index"}
	}
	n := idx.Count()
	order := idx.OffsetOrder
	if len(order) != n {
		order = make([]uint32, n)
		for rank := range n {
			order[rank] = idx.EntryIndexAtOffsetRank(rank)
		}
	}
	return EncodeTableSidecar(idx.Format, ReverseIndexMagic, ReverseIndexVersion1, order, 0, idx.PackChecksum)
}

// AttachReverseIndexView validates a RIDX v1 pack reverse index (.rev) against idx
// using a compact bitset without allocating an OffsetOrder slice, and attaches a
// read-only view of data to idx for offset-rank lookups.
//
// AttachReverseIndexView retains a read-only view of data; callers must not mutate
// data for the lifetime of idx.
func (idx *Index) AttachReverseIndexView(data []byte) error {
	if err := verifySidecarFrame(idx, data, ReverseIndexMagic, ".rev", ReverseIndexVersion1); err != nil {
		return err
	}
	n := idx.Count()
	seen := make([]uint64, (n+63)/64)
	var prevOffset uint64
	for i := range n {
		pos := binary.BigEndian.Uint32(data[12+i*4 : 12+(i+1)*4])
		if uint64(pos) >= uint64(n) {
			return &InvalidError{Offset: uint64(12 + i*4), Reason: "invalid or duplicate index position in .rev table"}
		}
		wordIdx, bitMask := pos/64, uint64(1)<<(pos%64)
		if (seen[wordIdx] & bitMask) != 0 {
			return &InvalidError{Offset: uint64(12 + i*4), Reason: "invalid or duplicate index position in .rev table"}
		}
		seen[wordIdx] |= bitMask
		curOffset := idx.Entry(int(pos)).Offset
		if i > 0 && prevOffset > curOffset {
			return &InvalidError{Offset: uint64(12 + i*4), Reason: ".rev entries are not ordered by nondecreasing pack offset"}
		}
		prevOffset = curOffset
	}
	if idx.view == nil {
		idx.view = &packIndexView{}
	}
	revSlice := data
	idx.view.revView.Store(&revSlice)
	return nil
}

// DecodeReverseIndex decodes and validates a RIDX v1 pack reverse index (.rev) against idx.
func DecodeReverseIndex(idx *Index, data []byte) ([]uint32, error) {
	if err := verifySidecarFrame(idx, data, ReverseIndexMagic, ".rev", ReverseIndexVersion1); err != nil {
		return nil, err
	}
	n := idx.Count()
	order, seen := make([]uint32, n), make([]uint64, (n+63)/64)
	var prevOffset uint64
	for i := range n {
		pos := binary.BigEndian.Uint32(data[12+i*4 : 12+(i+1)*4])
		if uint64(pos) >= uint64(n) {
			return nil, &InvalidError{Offset: uint64(12 + i*4), Reason: "invalid or duplicate index position in .rev table"}
		}
		wordIdx, bitMask := pos/64, uint64(1)<<(pos%64)
		if (seen[wordIdx] & bitMask) != 0 {
			return nil, &InvalidError{Offset: uint64(12 + i*4), Reason: "invalid or duplicate index position in .rev table"}
		}
		seen[wordIdx] |= bitMask
		curOffset := idx.entryOffset(int(pos))
		if i > 0 && prevOffset > curOffset {
			return nil, &InvalidError{Offset: uint64(12 + i*4), Reason: ".rev entries are not ordered by nondecreasing pack offset"}
		}
		prevOffset = curOffset
		order[i] = pos
	}
	return order, nil
}
