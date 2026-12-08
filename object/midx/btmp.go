package midx

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"strconv"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
)

// BitmappedPackSpan records the starting pseudo-pack bit position and selected
// object count for one local pack in PNAM order, as stored in an optional BTMP chunk.
type BitmappedPackSpan struct {
	BitmapPos   uint32
	BitmapCount uint32
}

func validateRawBTMPChunk(btmpData []byte, packCount uint32, baseOffset uint64) error {
	if uint64(len(btmpData)) != uint64(packCount)*8 {
		return &pack.InvalidError{
			Offset: baseOffset,
			Reason: "multi-pack-index BTMP chunk size mismatch",
		}
	}
	for p := range packCount {
		recOff := int(p) * 8
		pos := binary.BigEndian.Uint32(btmpData[recOff : recOff+4])
		nr := binary.BigEndian.Uint32(btmpData[recOff+4 : recOff+8])
		if nr == 0 && pos != 0 {
			return &pack.InvalidError{
				Offset: baseOffset + uint64(recOff),
				Reason: "multi-pack-index BTMP record with zero count has non-zero start position",
			}
		}
		if uint64(pos)+uint64(nr) > math.MaxUint32 {
			return &pack.InvalidError{
				Offset: baseOffset + uint64(recOff),
				Reason: "multi-pack-index BTMP record range overflows uint32",
			}
		}
	}
	return nil
}

// BitmappedPacks returns the decoded BTMP spans (one per local pack in PNAM
// order), or nil when m is nil or has no BTMP chunk.
func (m *Decoded) BitmappedPacks() []BitmappedPackSpan {
	if m == nil || !m.HasBTMP || len(m.btmpView) != len(m.PackNames)*8 {
		return nil
	}
	out := make([]BitmappedPackSpan, len(m.PackNames))
	for i := range out {
		out[i] = BitmappedPackSpan{
			BitmapPos:   binary.BigEndian.Uint32(m.btmpView[i*8 : i*8+4]),
			BitmapCount: binary.BigEndian.Uint32(m.btmpView[i*8+4 : i*8+8]),
		}
	}
	return out
}

// EmbeddedReverseOrder decodes and validates the embedded RIDX chunk of m,
// subtracting precedingObjects from each stored 32-bit global entry index and
// returning the local [0, m.Count()) permutation in pseudo-pack order.
func (m *Decoded) EmbeddedReverseOrder(precedingObjects uint32) ([]uint32, error) {
	if m == nil {
		return nil, &pack.InvalidError{Reason: "nil Decoded"}
	}
	if !m.HasRIDX {
		return nil, &pack.InvalidError{Reason: "multi-pack-index does not contain RIDX chunk"}
	}
	numObjects := uint32(m.Count())
	if uint64(precedingObjects)+uint64(numObjects) > math.MaxUint32 {
		return nil, &pack.InvalidError{Reason: "cumulative MIDX object count overflows uint32"}
	}
	if uint64(len(m.ridxView)) != uint64(numObjects)*4 {
		return nil, &pack.InvalidError{Reason: "multi-pack-index RIDX chunk size mismatch"}
	}
	seen := make([]bool, numObjects)
	localPositions := make([]uint32, numObjects)
	for i := range int(numObjects) {
		pos := binary.BigEndian.Uint32(m.ridxView[i*4 : (i+1)*4])
		if pos < precedingObjects || pos-precedingObjects >= numObjects {
			return nil, &pack.InvalidError{
				Offset: uint64(i * 4),
				Reason: "MIDX embedded RIDX position out of layer range",
			}
		}
		local := pos - precedingObjects
		if seen[local] {
			return nil, &pack.InvalidError{
				Offset: uint64(i * 4),
				Reason: "duplicate position in MIDX embedded RIDX",
			}
		}
		seen[local] = true
		localPositions[i] = local
	}
	return localPositions, nil
}

// ValidateReverseOrder verifies that revOrder is a bijection over
// [0, layer.Count()) ordering objects in valid pseudo-pack order (preferred pack
// first, remaining packs in increasing local pack-index order, and strictly
// increasing pack offsets within each pack), and, when layer carries a BTMP
// chunk, also validates BTMP consistency via [ValidateBitmappedPacks].
func ValidateReverseOrder(layer *Decoded, precedingObjects uint32, revOrder []uint32) error {
	if layer == nil {
		return &pack.InvalidError{Reason: "nil MIDX layer"}
	}
	count := layer.Count()
	if uint64(precedingObjects)+uint64(count) > math.MaxUint32 {
		return &pack.InvalidError{Reason: "cumulative MIDX object count overflows uint32"}
	}
	if len(revOrder) != count {
		return &pack.InvalidError{
			Reason: fmt.Sprintf("MIDX reverse order length %d does not match object count %d", len(revOrder), count),
		}
	}
	if count > 0 {
		seen := make([]bool, count)
		firstIdx := revOrder[0]
		if uint64(firstIdx) >= uint64(count) {
			return &pack.InvalidError{Reason: "MIDX reverse order index out of range"}
		}
		firstPackPos := layer.Entry(int(firstIdx)).PackIndex
		seenPacks := map[uint32]bool{firstPackPos: true}
		currPack := firstPackPos
		var prevOff uint64
		for row, midxIdxPos := range revOrder {
			if uint64(midxIdxPos) >= uint64(count) {
				return &pack.InvalidError{
					Offset: uint64(row * 4),
					Reason: "MIDX reverse order index out of range",
				}
			}
			if seen[midxIdxPos] {
				return &pack.InvalidError{
					Offset: uint64(row * 4),
					Reason: "duplicate index in MIDX reverse order",
				}
			}
			seen[midxIdxPos] = true
			entry := layer.Entry(int(midxIdxPos))
			if entry.PackIndex != currPack {
				if seenPacks[entry.PackIndex] || (currPack != firstPackPos && entry.PackIndex < currPack) {
					return &pack.InvalidError{
						Offset: uint64(row * 4),
						Reason: fmt.Sprintf("non-contiguous or out-of-order pack %d after pack %d in MIDX reverse order", entry.PackIndex, currPack),
					}
				}
				seenPacks[entry.PackIndex] = true
				currPack = entry.PackIndex
				prevOff = entry.Offset
			} else if row > 0 && entry.Offset <= prevOff {
				return &pack.InvalidError{
					Offset: uint64(row * 4),
					Reason: fmt.Sprintf("non-increasing pack offset %d after %d in MIDX reverse order", entry.Offset, prevOff),
				}
			} else {
				prevOff = entry.Offset
			}
		}
	}
	if layer.HasBTMP {
		return ValidateBitmappedPacks(layer, precedingObjects, revOrder)
	}
	return nil
}

// ValidateBitmappedPacks verifies that layer's BTMP chunk partitions
// [precedingObjects, precedingObjects + uint32(layer.Count())) into contiguous
// non-overlapping pack ranges matching revOrder and increasing pack offsets.
func ValidateBitmappedPacks(layer *Decoded, precedingObjects uint32, revOrder []uint32) error {
	if layer == nil {
		return &pack.InvalidError{Reason: "nil MIDX layer"}
	}
	if !layer.HasBTMP {
		return &pack.InvalidError{Reason: "multi-pack-index does not contain BTMP chunk"}
	}
	count := layer.Count()
	if uint64(precedingObjects)+uint64(count) > math.MaxUint32 {
		return &pack.InvalidError{Reason: "cumulative MIDX object count overflows uint32"}
	}
	if len(revOrder) != count {
		return &pack.InvalidError{
			Reason: fmt.Sprintf("reverse order length %d does not match MIDX object count %d", len(revOrder), count),
		}
	}
	spans := layer.BitmappedPacks()
	if len(spans) != len(layer.PackNames) {
		return &pack.InvalidError{Reason: "multi-pack-index BTMP record count does not match pack count"}
	}

	type indexedSpan struct {
		packIdx uint32
		span    BitmappedPackSpan
	}
	var nonEmpty []indexedSpan
	for p, sp := range spans {
		if sp.BitmapCount == 0 {
			if sp.BitmapPos != 0 {
				return &pack.InvalidError{
					Reason: fmt.Sprintf("BTMP pack %d has zero count with non-zero position %d", p, sp.BitmapPos),
				}
			}
			continue
		}
		if uint64(sp.BitmapPos)+uint64(sp.BitmapCount) > math.MaxUint32 {
			return &pack.InvalidError{
				Reason: fmt.Sprintf("BTMP pack %d range [%d, +%d) overflows uint32", p, sp.BitmapPos, sp.BitmapCount),
			}
		}
		nonEmpty = append(nonEmpty, indexedSpan{packIdx: uint32(p), span: sp})
	}

	if count == 0 {
		if len(nonEmpty) != 0 {
			return &pack.InvalidError{Reason: "BTMP has non-empty pack span for empty MIDX layer"}
		}
		return nil
	}
	if len(nonEmpty) == 0 {
		return &pack.InvalidError{Reason: "BTMP has zero selected objects for non-empty MIDX layer"}
	}

	slices.SortFunc(nonEmpty, func(a, b indexedSpan) int {
		return cmp.Or(cmp.Compare(a.span.BitmapPos, b.span.BitmapPos), cmp.Compare(a.packIdx, b.packIdx))
	})
	for i := 2; i < len(nonEmpty); i++ {
		if nonEmpty[i].packIdx <= nonEmpty[i-1].packIdx {
			return &pack.InvalidError{
				Reason: fmt.Sprintf("BTMP pack %d is out of pseudo-pack order after pack %d", nonEmpty[i].packIdx, nonEmpty[i-1].packIdx),
			}
		}
	}

	expectedPos := precedingObjects
	seenRev := make([]bool, count)
	for _, item := range nonEmpty {
		if item.span.BitmapPos != expectedPos {
			return &pack.InvalidError{
				Reason: fmt.Sprintf("BTMP pack %d starts at %d, expected contiguous start %d", item.packIdx, item.span.BitmapPos, expectedPos),
			}
		}
		var prevOff uint64
		for j := range item.span.BitmapCount {
			rel := int(item.span.BitmapPos - precedingObjects + j)
			if rel < 0 || rel >= count {
				return &pack.InvalidError{
					Reason: fmt.Sprintf("BTMP bit offset %d outside layer range [0, %d)", rel, count),
				}
			}
			midxIdx := revOrder[rel]
			if uint64(midxIdx) >= uint64(count) {
				return &pack.InvalidError{Reason: "reverse order index out of range during BTMP check"}
			}
			if seenRev[midxIdx] {
				return &pack.InvalidError{Reason: "duplicate reverse order index during BTMP check"}
			}
			seenRev[midxIdx] = true
			ent := layer.Entry(int(midxIdx))
			if ent.PackIndex != item.packIdx {
				return &pack.InvalidError{
					Reason: fmt.Sprintf("BTMP pack %d claims bit %d, but reverse order maps to pack %d", item.packIdx, item.span.BitmapPos+j, ent.PackIndex),
				}
			}
			if j > 0 && ent.Offset <= prevOff {
				return &pack.InvalidError{
					Reason: fmt.Sprintf("BTMP pack %d entries not in strictly increasing offset order (%d <= %d)", item.packIdx, ent.Offset, prevOff),
				}
			}
			prevOff = ent.Offset
		}
		expectedPos += item.span.BitmapCount
	}
	if expectedPos != precedingObjects+uint32(count) {
		return &pack.InvalidError{
			Reason: fmt.Sprintf("BTMP spans end at %d, expected %d", expectedPos, precedingObjects+uint32(count)),
		}
	}
	return nil
}

func validateBitmappedPacksWithoutRevOrder(layer *Decoded, precedingObjects uint32) error {
	if layer == nil {
		return &pack.InvalidError{Reason: "nil MIDX layer"}
	}
	if !layer.HasBTMP {
		return &pack.InvalidError{Reason: "multi-pack-index does not contain BTMP chunk"}
	}
	count := layer.Count()
	if uint64(precedingObjects)+uint64(count) > math.MaxUint32 {
		return &pack.InvalidError{Reason: "cumulative MIDX object count overflows uint32"}
	}
	spans := layer.BitmappedPacks()
	if len(spans) != len(layer.PackNames) {
		return &pack.InvalidError{Reason: "multi-pack-index BTMP record count does not match pack count"}
	}

	actualCounts := make([]uint32, len(layer.PackNames))
	for row := range count {
		ent := layer.Entry(row)
		if int(ent.PackIndex) < len(actualCounts) {
			actualCounts[ent.PackIndex]++
		}
	}

	type indexedSpan struct {
		packIdx uint32
		span    BitmappedPackSpan
	}
	var nonEmpty []indexedSpan
	for p, sp := range spans {
		if sp.BitmapCount != actualCounts[p] {
			return &pack.InvalidError{
				Reason: fmt.Sprintf("BTMP pack %d count %d does not match selected MIDX entry count %d", p, sp.BitmapCount, actualCounts[p]),
			}
		}
		if sp.BitmapCount == 0 {
			if sp.BitmapPos != 0 {
				return &pack.InvalidError{
					Reason: fmt.Sprintf("BTMP pack %d has zero count with non-zero position %d", p, sp.BitmapPos),
				}
			}
			continue
		}
		if uint64(sp.BitmapPos)+uint64(sp.BitmapCount) > math.MaxUint32 {
			return &pack.InvalidError{
				Reason: fmt.Sprintf("BTMP pack %d range [%d, +%d) overflows uint32", p, sp.BitmapPos, sp.BitmapCount),
			}
		}
		nonEmpty = append(nonEmpty, indexedSpan{packIdx: uint32(p), span: sp})
	}

	if count == 0 {
		if len(nonEmpty) != 0 {
			return &pack.InvalidError{Reason: "BTMP has non-empty pack span for empty MIDX layer"}
		}
		return nil
	}
	if len(nonEmpty) == 0 {
		return &pack.InvalidError{Reason: "BTMP has zero selected objects for non-empty MIDX layer"}
	}

	slices.SortFunc(nonEmpty, func(a, b indexedSpan) int {
		return cmp.Or(cmp.Compare(a.span.BitmapPos, b.span.BitmapPos), cmp.Compare(a.packIdx, b.packIdx))
	})
	for i := 2; i < len(nonEmpty); i++ {
		if nonEmpty[i].packIdx <= nonEmpty[i-1].packIdx {
			return &pack.InvalidError{
				Reason: fmt.Sprintf("BTMP pack %d is out of pseudo-pack order after pack %d", nonEmpty[i].packIdx, nonEmpty[i-1].packIdx),
			}
		}
	}

	expectedPos := precedingObjects
	for _, item := range nonEmpty {
		if item.span.BitmapPos != expectedPos {
			return &pack.InvalidError{
				Reason: fmt.Sprintf("BTMP pack %d starts at %d, expected contiguous start %d", item.packIdx, item.span.BitmapPos, expectedPos),
			}
		}
		expectedPos += item.span.BitmapCount
	}
	if expectedPos != precedingObjects+uint32(count) {
		return &pack.InvalidError{
			Reason: fmt.Sprintf("BTMP spans end at %d, expected %d", expectedPos, precedingObjects+uint32(count)),
		}
	}
	return nil
}

// ComputeBitmappedPacks derives the PNAM-ordered BTMP spans for entries ordered
// by revOrder with cumulative base count precedingObjects.
func ComputeBitmappedPacks(packCount int, entries []Entry, revOrder []uint32, precedingObjects uint32) ([]BitmappedPackSpan, error) {
	if packCount <= 0 {
		return nil, &InvalidOptionsError{Field: "PackCount", Value: strconv.Itoa(packCount), Reason: "pack count must be positive"}
	}
	if len(revOrder) != len(entries) {
		return nil, &InvalidOptionsError{Field: "ReverseOrder", Value: strconv.Itoa(len(revOrder)), Reason: "reverse order length must match entry count"}
	}
	if uint64(precedingObjects)+uint64(len(entries)) > math.MaxUint32 {
		return nil, &InvalidOptionsError{Field: "PrecedingObjects", Value: strconv.FormatUint(uint64(precedingObjects)+uint64(len(entries)), 10), Reason: "cumulative MIDX object count exceeds 2^32 - 1"}
	}
	spans := make([]BitmappedPackSpan, packCount)
	started := make([]bool, packCount)
	for rank, midxIdx := range revOrder {
		if uint64(midxIdx) >= uint64(len(entries)) {
			return nil, &pack.InvalidError{Reason: "reverse order index out of range"}
		}
		pIdx := entries[midxIdx].PackIndex
		if uint64(pIdx) >= uint64(packCount) {
			return nil, &pack.InvalidError{Reason: "entry pack index out of range"}
		}
		bitPos := precedingObjects + uint32(rank)
		if !started[pIdx] {
			started[pIdx] = true
			spans[pIdx].BitmapPos = bitPos
			spans[pIdx].BitmapCount = 1
		} else {
			if spans[pIdx].BitmapPos+spans[pIdx].BitmapCount != bitPos {
				return nil, &pack.InvalidError{Reason: "non-contiguous pack entries in reverse order"}
			}
			spans[pIdx].BitmapCount++
		}
	}
	return spans, nil
}

// EncodeBitmappedPacks encodes spans as a raw BTMP chunk payload (8 bytes per pack).
func EncodeBitmappedPacks(spans []BitmappedPackSpan) []byte {
	out := make([]byte, len(spans)*8)
	for i, sp := range spans {
		binary.BigEndian.PutUint32(out[i*8:i*8+4], sp.BitmapPos)
		binary.BigEndian.PutUint32(out[i*8+4:i*8+8], sp.BitmapCount)
	}
	return out
}

// EncodeEmbeddedReverseOrder encodes local revOrder positions (adding
// precedingObjects to each word) as a raw embedded RIDX chunk payload.
func EncodeEmbeddedReverseOrder(revOrder []uint32, precedingObjects uint32) ([]byte, error) {
	out := make([]byte, len(revOrder)*4)
	for i, localPos := range revOrder {
		if uint64(localPos)+uint64(precedingObjects) > math.MaxUint32 {
			return nil, &InvalidOptionsError{
				Field:  "PrecedingObjects",
				Value:  strconv.FormatUint(uint64(localPos)+uint64(precedingObjects), 10),
				Reason: "embedded RIDX position exceeds 2^32 - 1",
			}
		}
		binary.BigEndian.PutUint32(out[i*4:(i+1)*4], localPos+precedingObjects)
	}
	return out, nil
}

// ExtraChunk describes an additional chunk to splice into an encoded MIDX.
type ExtraChunk struct {
	ID   string
	Data []byte
}

// AppendChunks returns a copy of baseMIDX with extra chunks appended to its
// table of contents and body and its trailing checksum recomputed.
func AppendChunks(format object.Format, baseMIDX []byte, extra ...ExtraChunk) ([]byte, object.ID, error) {
	if !format.Valid() {
		return nil, object.ID{}, &object.InvalidIDError{Format: format}
	}
	if _, err := OpenView(format, baseMIDX); err != nil {
		return nil, object.ID{}, err
	}
	if len(extra) == 0 {
		rawSize := format.RawSize()
		sum, err := object.IDFromRawBytes(format, baseMIDX[len(baseMIDX)-rawSize:])
		return bytes.Clone(baseMIDX), sum, err
	}
	rawSize := format.RawSize()
	body := baseMIDX[:len(baseMIDX)-rawSize]
	oldChunkCount := int(body[6])
	if oldChunkCount+len(extra) > math.MaxUint8 {
		return nil, object.ID{}, &InvalidOptionsError{Field: "Chunks", Value: strconv.Itoa(oldChunkCount + len(extra)), Reason: "chunk count exceeds 255"}
	}
	seenChunks := make(map[string]bool, oldChunkCount+len(extra))
	for i := range oldChunkCount {
		existingID := string(body[HeaderLen+i*ChunkEntryLen : HeaderLen+i*ChunkEntryLen+4])
		seenChunks[existingID] = true
	}
	for _, ch := range extra {
		if len(ch.ID) != 4 || ch.ID == "\x00\x00\x00\x00" {
			return nil, object.ID{}, &InvalidOptionsError{Field: "ChunkID", Value: ch.ID, Reason: "chunk ID must be 4 non-zero bytes"}
		}
		if seenChunks[ch.ID] {
			return nil, object.ID{}, &InvalidOptionsError{Field: "ChunkID", Value: ch.ID, Reason: fmt.Sprintf("duplicate MIDX chunk ID %q", ch.ID)}
		}
		seenChunks[ch.ID] = true
	}
	newChunkCount := uint8(oldChunkCount + len(extra))
	oldTableEnd := HeaderLen + (oldChunkCount+1)*ChunkEntryLen
	shift := uint64(len(extra) * ChunkEntryLen)

	var out bytes.Buffer
	hdr := bytes.Clone(body[:HeaderLen])
	hdr[6] = newChunkCount
	out.Write(hdr)

	for i := range oldChunkCount {
		row := body[HeaderLen+i*ChunkEntryLen : HeaderLen+(i+1)*ChunkEntryLen]
		off := binary.BigEndian.Uint64(row[4:12]) + shift
		out.Write(row[:4])
		var offBuf [8]byte
		binary.BigEndian.PutUint64(offBuf[:], off)
		out.Write(offBuf[:])
	}

	curOff := uint64(len(body)) + shift
	for _, ch := range extra {
		out.WriteString(ch.ID)
		var offBuf [8]byte
		binary.BigEndian.PutUint64(offBuf[:], curOff)
		out.Write(offBuf[:])
		curOff += uint64(len(ch.Data))
	}
	out.Write([]byte{0, 0, 0, 0})
	var termBuf [8]byte
	binary.BigEndian.PutUint64(termBuf[:], curOff)
	out.Write(termBuf[:])

	out.Write(body[oldTableEnd:])
	for _, ch := range extra {
		out.Write(ch.Data)
	}
	sum, err := pack.ComputeRawStreamDigest(format, out.Bytes())
	if err != nil {
		return nil, object.ID{}, err
	}
	out.Write(sum.RawBytes())
	return out.Bytes(), sum, nil
}
