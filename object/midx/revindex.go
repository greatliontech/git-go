package midx

import (
	"cmp"
	"encoding/binary"
	"math"
	"slices"
	"strconv"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
)

// ComputeReverseOrder computes the pseudo-pack-ordered entry permutation for a MIDX layer.
func ComputeReverseOrder(entries []Entry, preferredPackIndex int) []uint32 {
	order := make([]uint32, len(entries))
	for i := range entries {
		order[i] = uint32(i)
	}
	slices.SortFunc(order, func(a, b uint32) int {
		ea, eb := entries[a], entries[b]
		aPref := preferredPackIndex >= 0 && int(ea.PackIndex) == preferredPackIndex
		bPref := preferredPackIndex >= 0 && int(eb.PackIndex) == preferredPackIndex
		if aPref != bPref {
			if aPref {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(ea.PackIndex, eb.PackIndex), cmp.Compare(ea.Offset, eb.Offset), cmp.Compare(a, b))
	})
	return order
}

// EncodeReverseIndex encodes a RIDX v1 reverse-index sidecar (.rev) for a MIDX layer.
func EncodeReverseIndex(format object.Format, entries []Entry, preferredPackIndex int, precedingObjectCount uint32, midxChecksum object.ID) ([]byte, error) {
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	if !midxChecksum.IsSet() || midxChecksum.Format() != format {
		return nil, &InvalidOptionsError{Field: "MIDXChecksum", Value: midxChecksum.String(), Reason: "MIDX checksum must match format"}
	}
	if uint64(len(entries))+uint64(precedingObjectCount) > math.MaxUint32 {
		return nil, &InvalidOptionsError{Field: "PrecedingObjectCount", Value: strconv.FormatUint(uint64(len(entries))+uint64(precedingObjectCount), 10), Reason: "cumulative MIDX reverse index object count exceeds 2^32 - 1"}
	}
	return pack.EncodeTableSidecar(
		format,
		pack.ReverseIndexMagic,
		pack.ReverseIndexVersion1,
		ComputeReverseOrder(entries, preferredPackIndex),
		precedingObjectCount,
		midxChecksum,
	)
}

// DecodeReverseIndex decodes and validates a RIDX v1 reverse-index sidecar (.rev) for a MIDX layer.
func DecodeReverseIndex(expectedFormat object.Format, data []byte, numObjects, precedingObjectCount uint32, expectedMIDXChecksum object.ID) ([]uint32, error) {
	if err := pack.VerifyTableSidecar(
		expectedFormat,
		data,
		int(numObjects),
		pack.ReverseIndexVersion1,
		expectedMIDXChecksum,
		pack.ReverseIndexMagic,
		"MIDX .rev",
	); err != nil {
		return nil, err
	}
	seen, localPositions := make([]bool, numObjects), make([]uint32, numObjects)
	for i := range int(numObjects) {
		pos := binary.BigEndian.Uint32(data[12+i*4 : 12+(i+1)*4])
		if pos < precedingObjectCount || pos-precedingObjectCount >= numObjects {
			return nil, &pack.InvalidError{Offset: uint64(12 + i*4), Reason: "MIDX reverse index position out of layer range"}
		}
		local := pos - precedingObjectCount
		if seen[local] {
			return nil, &pack.InvalidError{Offset: uint64(12 + i*4), Reason: "duplicate position in MIDX reverse index"}
		}
		seen[local], localPositions[i] = true, local
	}
	return localPositions, nil
}
