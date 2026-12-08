package pack

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/greatliontech/git-go/object"
)

// Wire framing constants for version-2 pack index (.idx) files.
const (
	IndexV2Magic       = "\xfftOc"
	FanoutEntries      = 256
	FanoutTableSize    = FanoutEntries * 4
	MaxSmallPackOffset = 0x7fffffff
)

// IndexEntry describes one object entry in a decoded pack index (.idx).
type IndexEntry struct {
	ID       object.ID
	Offset   uint64
	CRC32    uint32
	HasCRC32 bool
}

type packIndexView struct {
	rawView   []byte
	count     int
	revView   atomic.Pointer[[]byte]
	lazyOrder atomic.Pointer[[]uint32]
}

// Index holds a decoded or byte-view version-1 or version-2 Git pack index (.idx).
type Index struct {
	Format                      object.Format
	Version                     uint32
	Fanout                      [FanoutEntries]uint32
	Entries                     []IndexEntry
	PackChecksum, IndexChecksum object.ID
	OffsetOrder                 []uint32

	view *packIndexView
}

// Count returns the number of object entries in idx.
func (idx *Index) Count() int {
	if idx == nil {
		return 0
	}
	if len(idx.Entries) > 0 || idx.view == nil || idx.view.rawView == nil {
		return len(idx.Entries)
	}
	return idx.view.count
}

func (idx *Index) entryID(i int) object.ID {
	if len(idx.Entries) > 0 || idx.view == nil || idx.view.rawView == nil {
		return idx.Entries[i].ID
	}
	rawSize := idx.Format.RawSize()
	data := idx.view.rawView
	if idx.Version == 1 {
		recSize := 4 + rawSize
		recOff := FanoutTableSize + i*recSize
		id, err := object.IDFromRawBytes(idx.Format, data[recOff+4:recOff+recSize])
		if err != nil {
			panic(err)
		}
		return id
	}
	oidOff := 8 + FanoutTableSize + i*rawSize
	id, err := object.IDFromRawBytes(idx.Format, data[oidOff:oidOff+rawSize])
	if err != nil {
		panic(err)
	}
	return id
}

func (idx *Index) entryOffset(i int) uint64 {
	if len(idx.Entries) > 0 || idx.view == nil || idx.view.rawView == nil {
		return idx.Entries[i].Offset
	}
	rawSize := idx.Format.RawSize()
	data := idx.view.rawView
	if idx.Version == 1 {
		recOff := FanoutTableSize + i*(4+rawSize)
		return uint64(binary.BigEndian.Uint32(data[recOff : recOff+4]))
	}
	n := idx.view.count
	crcTableStart := 8 + FanoutTableSize + n*rawSize
	offTableStart := crcTableStart + n*4
	largeTableStart := offTableStart + n*4
	offWord := binary.BigEndian.Uint32(data[offTableStart+i*4 : offTableStart+i*4+4])
	if (offWord & 0x80000000) != 0 {
		lPos := largeTableStart + int(offWord&0x7fffffff)*8
		return binary.BigEndian.Uint64(data[lPos : lPos+8])
	}
	return uint64(offWord)
}

// Entry returns the i-th sorted object entry in idx, panicking if i is out of range [0, idx.Count()).
func (idx *Index) Entry(i int) IndexEntry {
	n := idx.Count()
	if idx == nil || i < 0 || i >= n {
		panic(fmt.Sprintf("pack: index entry %d out of range [0, %d)", i, n))
	}
	if len(idx.Entries) > 0 || idx.view == nil || idx.view.rawView == nil {
		return idx.Entries[i]
	}
	id := idx.entryID(i)
	off := idx.entryOffset(i)
	if idx.Version == 1 {
		return IndexEntry{ID: id, Offset: off}
	}
	crcTableStart := 8 + FanoutTableSize + n*idx.Format.RawSize()
	crcVal := binary.BigEndian.Uint32(idx.view.rawView[crcTableStart+i*4 : crcTableStart+i*4+4])
	return IndexEntry{ID: id, Offset: off, CRC32: crcVal, HasCRC32: true}
}

// OffsetRankCount returns the number of ascending pack-offset ranks in idx.
func (idx *Index) OffsetRankCount() int {
	return idx.Count()
}

type offsetRankPair struct {
	offset uint64
	idx    uint32
}

func (idx *Index) computeOffsetOrder() []uint32 {
	n := idx.Count()
	if len(idx.Entries) == n {
		return deriveOffsetOrder(idx.Entries)
	}
	order := make([]uint32, n)
	if n <= 1 {
		return order
	}
	packed := make([]uint64, n)
	hasLarge := false
	for i := range n {
		off := idx.entryOffset(i)
		if off > math.MaxUint32 {
			hasLarge = true
			break
		}
		packed[i] = (off << 32) | uint64(uint32(i))
	}
	if !hasLarge {
		slices.Sort(packed)
		for i, v := range packed {
			order[i] = uint32(v)
		}
		return order
	}
	pairs := make([]offsetRankPair, n)
	for i := range n {
		pairs[i] = offsetRankPair{offset: idx.entryOffset(i), idx: uint32(i)}
	}
	slices.SortFunc(pairs, func(a, b offsetRankPair) int {
		return cmp.Or(cmp.Compare(a.offset, b.offset), cmp.Compare(a.idx, b.idx))
	})
	for i, p := range pairs {
		order[i] = p.idx
	}
	return order
}

// PopulateOffsetOrder ensures OffsetOrder is populated on idx when OffsetOrder
// was not already supplied and no reverse-index byte view is attached.
func (idx *Index) PopulateOffsetOrder() {
	if idx == nil {
		return
	}
	n := idx.Count()
	if len(idx.OffsetOrder) == n {
		return
	}
	if idx.view != nil {
		if rev := idx.view.revView.Load(); rev != nil && len(*rev) >= 12+n*4 {
			return
		}
	}
	idx.OffsetOrder = idx.computeOffsetOrder()
}

func (idx *Index) ensureLazyOffsetOrder() []uint32 {
	if p := idx.view.lazyOrder.Load(); p != nil {
		return *p
	}
	computed := idx.computeOffsetOrder()
	if idx.view.lazyOrder.CompareAndSwap(nil, &computed) {
		return computed
	}
	return *idx.view.lazyOrder.Load()
}

// EntryIndexAtOffsetRank returns the sorted-OID entry index at ascending pack-offset rank,
// panicking if rank is out of range [0, idx.OffsetRankCount()).
func (idx *Index) EntryIndexAtOffsetRank(rank int) uint32 {
	n := idx.Count()
	if idx == nil || rank < 0 || rank >= n {
		panic(fmt.Sprintf("pack: offset rank %d out of range [0, %d)", rank, n))
	}
	if len(idx.OffsetOrder) == n {
		return idx.OffsetOrder[rank]
	}
	if idx.view != nil {
		if rev := idx.view.revView.Load(); rev != nil && len(*rev) >= 12+n*4 {
			return binary.BigEndian.Uint32((*rev)[12+rank*4 : 12+(rank+1)*4])
		}
		return idx.ensureLazyOffsetOrder()[rank]
	}
	return idx.computeOffsetOrder()[rank]
}

// FanoutLookup performs a binary search for id within sorted entries using fanout.
func FanoutLookup(fanout [FanoutEntries]uint32, id object.ID, n int, getID func(int) object.ID) (int, bool) {
	var rawBuf [object.SHA256RawSize]byte
	raw := id.AppendRawBytes(rawBuf[:0])
	if len(raw) == 0 || n == 0 {
		return -1, false
	}
	var lo uint32
	if raw[0] > 0 {
		lo = fanout[raw[0]-1]
	}
	for hi := fanout[raw[0]]; lo < hi; {
		mid := lo + (hi-lo)/2
		if c := object.CompareID(getID(int(mid)), id); c == 0 {
			return int(mid), true
		} else if c < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return -1, false
}

// Lookup searches idx for id and returns its entry and sorted position when present.
func (idx *Index) Lookup(id object.ID) (IndexEntry, int, bool) {
	if idx == nil || !id.IsSet() || id.Format() != idx.Format {
		return IndexEntry{}, -1, false
	}
	if pos, ok := FanoutLookup(idx.Fanout, id, idx.Count(), idx.entryID); ok {
		return idx.Entry(pos), pos, true
	}
	return IndexEntry{}, -1, false
}

// LookupByOffset searches idx for the entry starting at packOffset.
func (idx *Index) LookupByOffset(packOffset uint64) (IndexEntry, int, bool) {
	n := idx.OffsetRankCount()
	if n == 0 {
		return IndexEntry{}, -1, false
	}
	lo, hi := 0, n
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		eIdx := int(idx.EntryIndexAtOffsetRank(mid))
		if idx.entryOffset(eIdx) < packOffset {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < n {
		eIdx := int(idx.EntryIndexAtOffsetRank(lo))
		if e := idx.Entry(eIdx); e.Offset == packOffset {
			return e, eIdx, true
		}
	}
	return IndexEntry{}, -1, false
}

func parseHexNibble(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

// FanoutMatchPrefix returns all distinct sorted IDs matching hexadecimal prefix within fanout.
func FanoutMatchPrefix(fanout [FanoutEntries]uint32, prefix string, n int, getID func(int) object.ID) []object.ID {
	if n == 0 {
		return nil
	}
	norm := strings.ToLower(prefix)
	lo, hi := uint32(0), uint32(n)
	if len(norm) >= 1 {
		n0, ok := parseHexNibble(norm[0])
		if !ok {
			return nil
		}
		firstByteLo := int(n0 << 4)
		firstByteHi := firstByteLo | 0x0f
		if len(norm) >= 2 {
			n1, ok1 := parseHexNibble(norm[1])
			if !ok1 {
				return nil
			}
			firstByteLo = int((n0 << 4) | n1)
			firstByteHi = firstByteLo
		}
		if firstByteLo > 0 {
			lo = fanout[firstByteLo-1]
		}
		hi = fanout[firstByteHi]
	}
	for l, r := lo, hi; l < r; {
		mid := l + (r-l)/2
		if getID(int(mid)).String() < norm {
			l = mid + 1
		} else {
			r = mid
		}
		lo = l
	}
	var matches []object.ID
	for i := int(lo); i < int(hi); i++ {
		id := getID(i)
		if i > int(lo) && getID(i-1) == id {
			continue
		}
		if !object.MatchesPrefix(id, norm) {
			break
		}
		matches = append(matches, id)
	}
	return matches
}

// MatchPrefix returns all distinct IDs in idx matching hexadecimal prefix.
func (idx *Index) MatchPrefix(prefix string) []object.ID {
	if idx == nil {
		return nil
	}
	return FanoutMatchPrefix(idx.Fanout, prefix, idx.Count(), idx.entryID)
}

func prepareSortedIndexEntries(format object.Format, entries []IndexEntry, packChecksum object.ID, v1 bool) ([]IndexEntry, [FanoutEntries]uint32, error) {
	var fanout [FanoutEntries]uint32
	if !format.Valid() {
		return nil, fanout, &object.InvalidIDError{Format: format}
	}
	if !packChecksum.IsSet() || packChecksum.Format() != format {
		return nil, fanout, &object.FormatMismatchError{Expected: format, Actual: packChecksum.Format(), ID: packChecksum}
	}
	if uint64(len(entries)) > math.MaxUint32 {
		return nil, fanout, &InvalidError{Reason: "pack index entry count exceeds uint32"}
	}
	sorted := slices.Clone(entries)
	slices.SortFunc(sorted, func(a, b IndexEntry) int {
		return cmp.Or(object.CompareID(a.ID, b.ID), cmp.Compare(a.Offset, b.Offset))
	})
	dedup := sorted[:0]
	var rawBuf [object.SHA256RawSize]byte
	for i, e := range sorted {
		if !e.ID.IsSet() || e.ID.Format() != format {
			return nil, fanout, &object.FormatMismatchError{Expected: format, Actual: e.ID.Format(), ID: e.ID}
		}
		if i > 0 && sorted[i-1].ID == e.ID && sorted[i-1].Offset == e.Offset {
			continue
		}
		if v1 && e.Offset > math.MaxUint32 {
			return nil, fanout, &InvalidError{Reason: "pack offset exceeds 32-bit limit of version-1 pack index"}
		}
		dedup = append(dedup, e)
		raw := e.ID.AppendRawBytes(rawBuf[:0])
		for fb := int(raw[0]); fb < FanoutEntries; fb++ {
			fanout[fb]++
		}
	}
	return dedup, fanout, nil
}

func appendTrailerChecksum(format object.Format, buf []byte, firstChecksum object.ID) ([]byte, error) {
	buf = firstChecksum.AppendRawBytes(buf)
	sum, err := ComputeRawStreamDigest(format, buf)
	if err != nil {
		return nil, err
	}
	return sum.AppendRawBytes(buf), nil
}

// EncodeIndexV2 encodes entries into a version-2 Git pack index (.idx).
func EncodeIndexV2(format object.Format, entries []IndexEntry, packChecksum object.ID) ([]byte, error) {
	return EncodeIndexV2WithLargeOffsetThreshold(format, entries, packChecksum, MaxSmallPackOffset+1)
}

// EncodeIndexV2WithLargeOffsetThreshold encodes entries into a version-2 pack index placing offsets >= largeOffsetThreshold in the 64-bit table.
func EncodeIndexV2WithLargeOffsetThreshold(format object.Format, entries []IndexEntry, packChecksum object.ID, largeOffsetThreshold uint64) ([]byte, error) {
	sorted, fanout, err := prepareSortedIndexEntries(format, entries, packChecksum, false)
	if err != nil {
		return nil, err
	}
	if largeOffsetThreshold == 0 || largeOffsetThreshold > MaxSmallPackOffset+1 {
		largeOffsetThreshold = MaxSmallPackOffset + 1
	}
	rawSize, n := format.RawSize(), len(sorted)
	var largeOffsets []uint64
	offsetWords := make([]uint32, n)
	for i, e := range sorted {
		if e.Offset >= largeOffsetThreshold || e.Offset > MaxSmallPackOffset {
			offsetWords[i] = 0x80000000 | uint32(len(largeOffsets))
			largeOffsets = append(largeOffsets, e.Offset)
		} else {
			offsetWords[i] = uint32(e.Offset)
		}
	}
	buf := make([]byte, 0, 8+FanoutTableSize+n*(rawSize+8)+len(largeOffsets)*8+2*rawSize)
	buf = binary.BigEndian.AppendUint32(append(buf, IndexV2Magic...), 2)
	for i := range FanoutEntries {
		buf = binary.BigEndian.AppendUint32(buf, fanout[i])
	}
	for _, e := range sorted {
		buf = e.ID.AppendRawBytes(buf)
	}
	for _, e := range sorted {
		buf = binary.BigEndian.AppendUint32(buf, e.CRC32)
	}
	for _, w := range offsetWords {
		buf = binary.BigEndian.AppendUint32(buf, w)
	}
	for _, lo := range largeOffsets {
		buf = binary.BigEndian.AppendUint64(buf, lo)
	}
	return appendTrailerChecksum(format, buf, packChecksum)
}

// EncodeIndexV1 encodes entries into a version-1 Git pack index (.idx).
func EncodeIndexV1(format object.Format, entries []IndexEntry, packChecksum object.ID) ([]byte, error) {
	sorted, fanout, err := prepareSortedIndexEntries(format, entries, packChecksum, true)
	if err != nil {
		return nil, err
	}
	rawSize := format.RawSize()
	buf := make([]byte, 0, FanoutTableSize+len(sorted)*(4+rawSize)+2*rawSize)
	for i := range FanoutEntries {
		buf = binary.BigEndian.AppendUint32(buf, fanout[i])
	}
	for _, e := range sorted {
		buf = e.ID.AppendRawBytes(binary.BigEndian.AppendUint32(buf, uint32(e.Offset)))
	}
	return appendTrailerChecksum(format, buf, packChecksum)
}

// OpenIndexView validates a version-1 or version-2 Git pack index (.idx) directly
// over data without allocating []IndexEntry or OffsetOrder slices.
//
// OpenIndexView retains a read-only view of data; callers must not mutate data
// for the lifetime of the returned Index.
func OpenIndexView(format object.Format, data []byte) (*Index, error) {
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	if len(data) >= 4 && string(data[:4]) == IndexV2Magic {
		return openIndexViewV2(format, data)
	}
	return openIndexViewV1(format, data)
}

// DecodeIndexEntries decodes a version-1 or version-2 Git pack index (.idx) and
// populates Entries without eagerly computing OffsetOrder (which is computed on
// demand or via [Index.PopulateOffsetOrder] when not supplied by a reverse index).
func DecodeIndexEntries(format object.Format, data []byte) (*Index, error) {
	idx, err := OpenIndexView(format, data)
	if err != nil {
		return nil, err
	}
	n := idx.Count()
	entries := make([]IndexEntry, n)
	for i := range n {
		entries[i] = idx.Entry(i)
	}
	idx.Entries = entries
	idx.view = &packIndexView{}
	return idx, nil
}

// DecodeIndex decodes a version-1 or version-2 Git pack index (.idx), populating
// Entries and OffsetOrder.
func DecodeIndex(format object.Format, data []byte) (*Index, error) {
	idx, err := DecodeIndexEntries(format, data)
	if err != nil {
		return nil, err
	}
	idx.OffsetOrder = deriveOffsetOrder(idx.Entries)
	return idx, nil
}

// DecodeFanoutTable decodes and validates a 256-entry big-endian fanout table starting at baseOffset in data.
func DecodeFanoutTable(data []byte, baseOffset uint64, reason string) ([FanoutEntries]uint32, error) {
	var fanout [FanoutEntries]uint32
	if uint64(len(data)) < baseOffset || uint64(len(data))-baseOffset < FanoutTableSize {
		return fanout, &InvalidError{Offset: baseOffset, Reason: reason}
	}
	var prev uint32
	for i := range FanoutEntries {
		off := int(baseOffset) + i*4
		val := binary.BigEndian.Uint32(data[off : off+4])
		if val < prev {
			return fanout, &InvalidError{Offset: uint64(off), Reason: reason}
		}
		fanout[i], prev = val, val
	}
	return fanout, nil
}

func verifyDualTrailer(format object.Format, data []byte, trailerOffset uint64, mismatchReason string) (object.ID, object.ID, error) {
	rawSize := uint64(format.RawSize())
	firstSum, err := object.IDFromRawBytes(format, data[trailerOffset:trailerOffset+rawSize])
	if err != nil {
		return object.ID{}, object.ID{}, &InvalidError{Offset: trailerOffset, Reason: err.Error()}
	}
	expectedTrailer, err := object.IDFromRawBytes(format, data[trailerOffset+rawSize:])
	if err != nil {
		return object.ID{}, object.ID{}, &InvalidError{Offset: trailerOffset + rawSize, Reason: err.Error()}
	}
	actualTrailer, err := ComputeRawStreamDigest(format, data[:trailerOffset+rawSize])
	if err != nil {
		return object.ID{}, object.ID{}, err
	}
	if actualTrailer != expectedTrailer {
		return object.ID{}, object.ID{}, &InvalidError{Offset: trailerOffset + rawSize, Reason: mismatchReason}
	}
	return firstSum, expectedTrailer, nil
}

func checkIndexDigestAndBucket(prevID object.ID, i uint64, id object.ID, fanout [FanoutEntries]uint32, off uint64, label string) error {
	if i > 0 && object.CompareID(prevID, id) > 0 {
		return &InvalidError{Offset: off, Reason: label + " digests are not in non-decreasing order"}
	}
	var rawBuf [object.SHA256RawSize]byte
	firstByte := id.AppendRawBytes(rawBuf[:0])[0]
	var bucketLo uint32
	if firstByte > 0 {
		bucketLo = fanout[firstByte-1]
	}
	if uint32(i) < bucketLo || uint32(i) >= fanout[firstByte] {
		return &InvalidError{Offset: off, Reason: label + " digest does not match fanout bucket boundaries"}
	}
	return nil
}

func openIndexViewV2(format object.Format, data []byte) (*Index, error) {
	rawSize := format.RawSize()
	if len(data) < 8+FanoutTableSize+2*rawSize {
		return nil, &InvalidError{Offset: 0, Reason: "truncated version-2 pack index"}
	}
	if version := binary.BigEndian.Uint32(data[4:8]); version != 2 {
		return nil, &InvalidError{Offset: 4, Reason: fmt.Sprintf("unsupported pack index version %d", version)}
	}
	fanout, err := DecodeFanoutTable(data, 8, "non-monotonic pack index fanout table")
	if err != nil {
		return nil, err
	}
	n := uint64(fanout[FanoutEntries-1])
	oidTableStart := uint64(8 + FanoutTableSize)
	crcTableStart := oidTableStart + n*uint64(rawSize)
	offTableStart := crcTableStart + n*4
	largeTableStart := offTableStart + n*4
	trailerSize := uint64(2 * rawSize)
	if uint64(len(data)) < largeTableStart+trailerSize {
		return nil, &InvalidError{Offset: uint64(len(data)), Reason: "pack index shorter than entry tables and trailer"}
	}
	trailerOffset := uint64(len(data)) - trailerSize
	packChecksum, expectedIdxSum, err := verifyDualTrailer(format, data, trailerOffset, "pack index trailer checksum mismatch")
	if err != nil {
		return nil, err
	}
	largeTableBytes := trailerOffset - largeTableStart
	if largeTableBytes%8 != 0 {
		return nil, &InvalidError{Offset: largeTableStart, Reason: "pack index large-offset table is not a multiple of 8 bytes"}
	}
	largeCount := largeTableBytes / 8
	var prevID object.ID
	var expectedLargeIdx uint64
	for i := range n {
		oidOff := oidTableStart + i*uint64(rawSize)
		id, idErr := object.IDFromRawBytes(format, data[oidOff:oidOff+uint64(rawSize)])
		if idErr != nil {
			return nil, &InvalidError{Offset: oidOff, Reason: idErr.Error()}
		}
		if err := checkIndexDigestAndBucket(prevID, i, id, fanout, oidOff, "pack index"); err != nil {
			return nil, err
		}
		prevID = id
		offWordPos := offTableStart + i*4
		offWord := binary.BigEndian.Uint32(data[offWordPos : offWordPos+4])
		packOff := uint64(offWord)
		if (offWord & 0x80000000) != 0 {
			largeIdx := uint64(offWord & 0x7fffffff)
			if largeIdx >= largeCount {
				return nil, &InvalidError{Offset: offWordPos, Reason: fmt.Sprintf("large offset index %d out of bounds %d", largeIdx, largeCount)}
			}
			if largeIdx != expectedLargeIdx {
				return nil, &InvalidError{Offset: offWordPos, Reason: fmt.Sprintf("large offset index %d is not in sequential digest order %d", largeIdx, expectedLargeIdx)}
			}
			expectedLargeIdx++
			lPos := largeTableStart + largeIdx*8
			packOff = binary.BigEndian.Uint64(data[lPos : lPos+8])
		}
		if packOff < HeaderSize {
			return nil, &InvalidError{Offset: offWordPos, Reason: fmt.Sprintf("pack index entry offset %d precedes 12-byte pack header", packOff)}
		}
	}
	if expectedLargeIdx != largeCount {
		return nil, &InvalidError{Offset: largeTableStart, Reason: "unreferenced trailing entries in pack index large-offset table"}
	}
	return &Index{
		Format:        format,
		Version:       2,
		Fanout:        fanout,
		PackChecksum:  packChecksum,
		IndexChecksum: expectedIdxSum,
		view:          &packIndexView{rawView: data, count: int(n)},
	}, nil
}

func openIndexViewV1(format object.Format, data []byte) (*Index, error) {
	rawSize := format.RawSize()
	if len(data) < FanoutTableSize+2*rawSize {
		return nil, &InvalidError{Offset: 0, Reason: "truncated version-1 pack index"}
	}
	fanout, err := DecodeFanoutTable(data, 0, "non-monotonic version-1 pack index fanout table")
	if err != nil {
		return nil, err
	}
	n := uint64(fanout[FanoutEntries-1])
	recSize, trailerSize := uint64(4+rawSize), uint64(2*rawSize)
	expectedLen := uint64(FanoutTableSize) + n*recSize + trailerSize
	if uint64(len(data)) != expectedLen {
		return nil, &InvalidError{Offset: uint64(len(data)), Reason: fmt.Sprintf("version-1 pack index length %d does not match expected %d", len(data), expectedLen)}
	}
	packChecksum, expectedIdxSum, err := verifyDualTrailer(format, data, expectedLen-trailerSize, "version-1 pack index trailer checksum mismatch")
	if err != nil {
		return nil, err
	}
	var prevID object.ID
	for i := range n {
		recOff := uint64(FanoutTableSize) + i*recSize
		packOff := uint64(binary.BigEndian.Uint32(data[recOff : recOff+4]))
		if packOff < HeaderSize {
			return nil, &InvalidError{Offset: recOff, Reason: fmt.Sprintf("version-1 pack index offset %d precedes 12-byte pack header", packOff)}
		}
		id, idErr := object.IDFromRawBytes(format, data[recOff+4:recOff+recSize])
		if idErr != nil {
			return nil, &InvalidError{Offset: recOff + 4, Reason: idErr.Error()}
		}
		if err := checkIndexDigestAndBucket(prevID, i, id, fanout, recOff+4, "version-1 pack index"); err != nil {
			return nil, err
		}
		prevID = id
	}
	return &Index{
		Format:        format,
		Version:       1,
		Fanout:        fanout,
		PackChecksum:  packChecksum,
		IndexChecksum: expectedIdxSum,
		view:          &packIndexView{rawView: data, count: int(n)},
	}, nil
}

func deriveOffsetOrder(entries []IndexEntry) []uint32 {
	n := len(entries)
	order := make([]uint32, n)
	if n <= 1 {
		return order
	}
	packed := make([]uint64, n)
	hasLarge := false
	for i, e := range entries {
		if e.Offset > math.MaxUint32 {
			hasLarge = true
			break
		}
		packed[i] = (e.Offset << 32) | uint64(uint32(i))
	}
	if !hasLarge {
		slices.Sort(packed)
		for i, v := range packed {
			order[i] = uint32(v)
		}
		return order
	}
	pairs := make([]offsetRankPair, n)
	for i, e := range entries {
		pairs[i] = offsetRankPair{offset: e.Offset, idx: uint32(i)}
	}
	slices.SortFunc(pairs, func(a, b offsetRankPair) int {
		return cmp.Or(cmp.Compare(a.offset, b.offset), cmp.Compare(a.idx, b.idx))
	})
	for i, p := range pairs {
		order[i] = p.idx
	}
	return order
}

// BuildNextOffsetTable computes the end offset in the packfile for each entry in idx.
func BuildNextOffsetTable(idx *Index, dataEnd uint64, idxPath string) ([]uint64, error) {
	if idx == nil {
		return nil, &InvalidError{Reason: "nil Index"}
	}
	n := idx.Count()
	nextOffset := make([]uint64, n)
	for rank := range n {
		idxPos := idx.EntryIndexAtOffsetRank(rank)
		entry := idx.Entry(int(idxPos))
		off := entry.Offset
		if off < HeaderSize || off >= dataEnd {
			return nil, &object.CorruptError{ID: entry.ID, Location: idxPath, Detail: "pack entry offset out of bounds"}
		}
		nextOff := dataEnd
		if rank+1 < n {
			nextOff = idx.entryOffset(int(idx.EntryIndexAtOffsetRank(rank + 1)))
			if nextOff <= off || nextOff > dataEnd {
				return nil, &object.CorruptError{ID: entry.ID, Location: idxPath, Detail: "pack entry offsets not strictly increasing"}
			}
		}
		nextOffset[idxPos] = nextOff
	}
	return nextOffset, nil
}
