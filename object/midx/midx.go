package midx

import (
	"bytes"
	"encoding/binary"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
)

// Wire framing constants and chunk identifiers for multi-pack-index files.
const (
	Magic               = "MIDX"
	Version1      uint8 = 1
	Version2      uint8 = 2
	HeaderLen           = 12
	ChunkEntryLen       = 12
	ChunkPNAM           = "PNAM"
	ChunkOIDF           = "OIDF"
	ChunkOIDL           = "OIDL"
	ChunkOOFF           = "OOFF"
	ChunkLOFF           = "LOFF"
	ChunkRIDX           = "RIDX"
	ChunkBTMP           = "BTMP"
)

// Entry describes a single object location entry in a multi-pack-index.
type Entry struct {
	ID        object.ID
	PackIndex uint32
	Offset    uint64
}

// Decoded holds a decoded version-1 or version-2 multi-pack-index.
type Decoded struct {
	Format                    object.Format
	Version                   uint8
	PackNames                 []string
	Fanout                    [pack.FanoutEntries]uint32
	Entries                   []Entry
	HasLOFF, HasRIDX, HasBTMP bool
	Checksum                  object.ID

	oidlView []byte
	ooffView []byte
	loffView []byte
	ridxView []byte
	btmpView []byte
}

// Count returns the number of object entries in m.
func (m *Decoded) Count() int {
	if m == nil {
		return 0
	}
	if len(m.Entries) > 0 {
		return len(m.Entries)
	}
	return int(m.Fanout[255])
}

func (m *Decoded) entryID(i int) object.ID {
	if len(m.Entries) > 0 {
		return m.Entries[i].ID
	}
	rawSize := m.Format.RawSize()
	id, err := object.IDFromRawBytes(m.Format, m.oidlView[i*rawSize:(i+1)*rawSize])
	if err != nil {
		panic(err)
	}
	return id
}

// Entry returns the i-th sorted object entry in m, panicking if i is out of range [0, m.Count()).
func (m *Decoded) Entry(i int) Entry {
	if m == nil || i < 0 || i >= m.Count() {
		panic("midx: entry index out of range")
	}
	if len(m.Entries) > 0 {
		return m.Entries[i]
	}
	id := m.entryID(i)
	ooffRow := m.ooffView[i*8 : i*8+8]
	packIdx := binary.BigEndian.Uint32(ooffRow[0:4])
	offWord := binary.BigEndian.Uint32(ooffRow[4:8])
	offset := uint64(offWord)
	if m.HasLOFF && (offWord&(uint32(1)<<31)) != 0 {
		loffIdx := uint64(offWord & 0x7fffffff)
		offset = binary.BigEndian.Uint64(m.loffView[loffIdx*8 : (loffIdx+1)*8])
	}
	return Entry{ID: id, PackIndex: packIdx, Offset: offset}
}

// Find searches m for id and returns its entry and sorted position when present.
func (m *Decoded) Find(id object.ID) (Entry, int, bool) {
	if m == nil || !id.IsSet() || id.Format() != m.Format {
		return Entry{}, -1, false
	}
	if pos, ok := pack.FanoutLookup(m.Fanout, id, m.Count(), m.entryID); ok {
		return m.Entry(pos), pos, true
	}
	return Entry{}, -1, false
}

// MatchPrefix returns all sorted object IDs in m matching hexadecimal hexPrefix.
func (m *Decoded) MatchPrefix(hexPrefix string) []object.ID {
	if m == nil {
		return nil
	}
	return pack.FanoutMatchPrefix(m.Fanout, hexPrefix, m.Count(), m.entryID)
}

// Encode encodes packNames and entries into a version-1 or version-2 multi-pack-index.
func Encode(format object.Format, version uint8, packNames []string, entries []Entry) ([]byte, object.ID, error) {
	if !format.Valid() {
		return nil, object.ID{}, &object.InvalidIDError{Format: format}
	}
	if version != Version1 && version != Version2 {
		return nil, object.ID{}, &InvalidOptionsError{Field: "Version", Value: strconv.FormatUint(uint64(version), 10), Reason: "multi-pack-index version must be 1 or 2"}
	}
	if len(packNames) == 0 || uint64(len(packNames)) > math.MaxUint32 {
		return nil, object.ID{}, &InvalidOptionsError{Field: "PackNames", Value: strconv.Itoa(len(packNames)), Reason: "invalid multi-pack-index pack count"}
	}
	if uint64(len(entries)) > math.MaxUint32 {
		return nil, object.ID{}, &InvalidOptionsError{Field: "Entries", Value: strconv.FormatUint(uint64(len(entries)), 10), Reason: "multi-pack-index entry count exceeds 2^32 - 1"}
	}
	seenPacks := make(map[string]struct{}, len(packNames))
	var pnam bytes.Buffer
	for i, name := range packNames {
		if name == "" || strings.IndexByte(name, 0) >= 0 {
			return nil, object.ID{}, &InvalidOptionsError{Field: "PackNames", Value: name, Reason: "pack index basename must be non-empty and contain no NUL byte"}
		}
		if _, dup := seenPacks[name]; dup {
			return nil, object.ID{}, &InvalidOptionsError{Field: "PackNames", Value: name, Reason: "duplicate pack index basename in multi-pack-index"}
		}
		seenPacks[name] = struct{}{}
		if version == Version1 && i > 0 && packNames[i-1] >= name {
			return nil, object.ID{}, &InvalidOptionsError{Field: "PackNames", Value: name, Reason: "version 1 multi-pack-index requires strictly lexicographically ordered pack names"}
		}
		pnam.WriteString(name + "\x00")
	}
	for pnam.Len()%4 != 0 {
		pnam.WriteByte(0)
	}
	sorted := slices.Clone(entries)
	slices.SortFunc(sorted, func(a, b Entry) int { return object.CompareID(a.ID, b.ID) })
	needLOFF := false
	for i, e := range sorted {
		if !e.ID.IsSet() || e.ID.Format() != format {
			return nil, object.ID{}, &InvalidOptionsError{Field: "Entries", Value: e.ID.String(), Reason: "entry ID must be set and match MIDX hash format"}
		}
		if i > 0 && sorted[i-1].ID == e.ID {
			return nil, object.ID{}, &InvalidOptionsError{Field: "Entries", Value: e.ID.String(), Reason: "duplicate object ID in multi-pack-index"}
		}
		if e.PackIndex >= uint32(len(packNames)) {
			return nil, object.ID{}, &InvalidOptionsError{Field: "PackIndex", Value: strconv.FormatUint(uint64(e.PackIndex), 10), Reason: "entry pack index out of range"}
		}
		needLOFF = needLOFF || e.Offset >= (uint64(1)<<32)
	}
	rawSize := format.RawSize()
	oidfBytes, oidlBytes, ooffBytes := make([]byte, pack.FanoutTableSize), make([]byte, len(sorted)*rawSize), make([]byte, len(sorted)*8)
	var fanout [pack.FanoutEntries]uint32
	var loffList []uint64
	var rawBuf [object.SHA256RawSize]byte
	for i, e := range sorted {
		raw := e.ID.AppendRawBytes(rawBuf[:0])
		copy(oidlBytes[i*rawSize:(i+1)*rawSize], raw)
		for b := int(raw[0]); b < pack.FanoutEntries; b++ {
			fanout[b]++
		}
		binary.BigEndian.PutUint32(ooffBytes[i*8:i*8+4], e.PackIndex)
		if !needLOFF || e.Offset < (uint64(1)<<31) {
			binary.BigEndian.PutUint32(ooffBytes[i*8+4:i*8+8], uint32(e.Offset))
		} else {
			binary.BigEndian.PutUint32(ooffBytes[i*8+4:i*8+8], (uint32(1)<<31)|uint32(len(loffList)))
			loffList = append(loffList, e.Offset)
		}
	}
	for b := range pack.FanoutEntries {
		binary.BigEndian.PutUint32(oidfBytes[b*4:(b+1)*4], fanout[b])
	}
	type chunkDef struct {
		id   string
		data []byte
	}
	chunks := [5]chunkDef{
		0: {ChunkPNAM, pnam.Bytes()},
		1: {ChunkOIDF, oidfBytes},
		2: {ChunkOIDL, oidlBytes},
		3: {ChunkOOFF, ooffBytes},
	}
	chunkSlice := chunks[:4]
	if needLOFF {
		loffBytes := make([]byte, len(loffList)*8)
		for i, off := range loffList {
			binary.BigEndian.PutUint64(loffBytes[i*8:(i+1)*8], off)
		}
		chunks[4] = chunkDef{ChunkLOFF, loffBytes}
		chunkSlice = chunks[:5]
	}
	chunkCount := uint8(len(chunkSlice))
	headerAndDirLen := HeaderLen + int(chunkCount+1)*ChunkEntryLen
	totalChunkBytes := 0
	for _, c := range chunkSlice {
		totalChunkBytes += len(c.data)
	}
	currOffset := uint64(headerAndDirLen)
	algoID, _ := object.HashAlgorithmID(format)
	out := make([]byte, 0, headerAndDirLen+totalChunkBytes+rawSize)
	out = binary.BigEndian.AppendUint32(append(append(out, Magic...), version, uint8(algoID), chunkCount, 0), uint32(len(packNames)))
	for _, c := range chunkSlice {
		out = binary.BigEndian.AppendUint64(append(out, c.id...), currOffset)
		currOffset += uint64(len(c.data))
	}
	out = binary.BigEndian.AppendUint64(append(out, 0, 0, 0, 0), currOffset)
	for _, c := range chunkSlice {
		out = append(out, c.data...)
	}
	checksum, err := pack.ComputeRawStreamDigest(format, out)
	if err != nil {
		return nil, object.ID{}, err
	}
	return checksum.AppendRawBytes(out), checksum, nil
}

// OpenView validates a version-1 or version-2 multi-pack-index under expectedFormat
// and returns a zero-entry-allocation view over data.
//
// OpenView retains read-only slice views into data for OIDL, OOFF, and optional
// LOFF lookups; callers must not mutate data while the returned Decoded is in use.
func OpenView(expectedFormat object.Format, data []byte) (*Decoded, error) {
	algoID, err := object.HashAlgorithmID(expectedFormat)
	if err != nil {
		return nil, err
	}
	rawSize := expectedFormat.RawSize()
	if len(data) < HeaderLen+ChunkEntryLen+rawSize {
		return nil, &pack.InvalidError{Offset: 0, Reason: "multi-pack-index file too short"}
	}
	if string(data[0:4]) != Magic {
		return nil, &pack.InvalidError{Offset: 0, Reason: "invalid multi-pack-index signature"}
	}
	version, chunkCount, packCount := data[4], int(data[6]), binary.BigEndian.Uint32(data[8:12])
	switch {
	case version != Version1 && version != Version2:
		return nil, &pack.InvalidError{Offset: 4, Reason: "unsupported multi-pack-index version"}
	case data[5] != uint8(algoID):
		return nil, &pack.InvalidError{Offset: 5, Reason: "multi-pack-index hash identifier mismatch"}
	case data[7] != 0:
		return nil, &pack.InvalidError{Offset: 7, Reason: "multi-pack-index header byte 7 must be zero"}
	case packCount == 0:
		return nil, &pack.InvalidError{Offset: 8, Reason: "multi-pack-index pack count must be positive"}
	}
	tableEnd, bodyEnd := HeaderLen+(chunkCount+1)*ChunkEntryLen, len(data)-rawSize
	if tableEnd > bodyEnd {
		return nil, &pack.InvalidError{Offset: uint64(HeaderLen), Reason: "multi-pack-index chunk table exceeds file body"}
	}
	trailerID, err := object.IDFromRawBytes(expectedFormat, data[bodyEnd:])
	if err != nil {
		return nil, err
	}
	if actualSum, err := pack.ComputeRawStreamDigest(expectedFormat, data[:bodyEnd]); err != nil {
		return nil, err
	} else if actualSum != trailerID {
		return nil, &pack.InvalidError{Offset: uint64(bodyEnd), Reason: "multi-pack-index trailer checksum mismatch"}
	}
	type chunkSpan struct{ start, end uint64 }
	spans := make(map[string]chunkSpan, chunkCount)
	var prevOffset uint64
	for i := 0; i <= chunkCount; i++ {
		rowOff := HeaderLen + i*ChunkEntryLen
		cid, off := string(data[rowOff:rowOff+4]), binary.BigEndian.Uint64(data[rowOff+4:rowOff+12])
		if i == 0 && off != uint64(tableEnd) {
			return nil, &pack.InvalidError{Offset: uint64(rowOff), Reason: "first multi-pack-index chunk does not start immediately after chunk table"}
		} else if i > 0 {
			if off < prevOffset || off > uint64(bodyEnd) {
				return nil, &pack.InvalidError{Offset: uint64(rowOff), Reason: "multi-pack-index chunk offsets out of order or out of bounds"}
			}
			prevRowOff := HeaderLen + (i-1)*ChunkEntryLen
			prevID := string(data[prevRowOff : prevRowOff+4])
			if _, dup := spans[prevID]; dup {
				return nil, &pack.InvalidError{Offset: uint64(prevRowOff), Reason: "duplicate chunk ID in multi-pack-index"}
			}
			spans[prevID] = chunkSpan{start: prevOffset, end: off}
		}
		if i == chunkCount && (cid != "\x00\x00\x00\x00" || off != uint64(bodyEnd)) {
			return nil, &pack.InvalidError{Offset: uint64(rowOff), Reason: "invalid multi-pack-index terminating chunk entry"}
		} else if i < chunkCount && cid == "\x00\x00\x00\x00" {
			return nil, &pack.InvalidError{Offset: uint64(rowOff), Reason: "zero chunk ID before terminating entry in multi-pack-index"}
		}
		prevOffset = off
	}
	pnamSpan, hasPNAM := spans[ChunkPNAM]
	oidfSpan, hasOIDF := spans[ChunkOIDF]
	oidlSpan, hasOIDL := spans[ChunkOIDL]
	ooffSpan, hasOOFF := spans[ChunkOOFF]
	if !hasPNAM || !hasOIDF || !hasOIDL || !hasOOFF {
		return nil, &pack.InvalidError{Offset: uint64(HeaderLen), Reason: "multi-pack-index missing required PNAM, OIDF, OIDL, or OOFF chunk"}
	}
	pnamData := data[pnamSpan.start:pnamSpan.end]
	initPackCap := int(min(uint64(packCount), uint64(len(pnamData)/2)))
	packNames, seenPacks, pos := make([]string, 0, initPackCap), make(map[string]struct{}, initPackCap), 0
	for uint32(len(packNames)) < packCount {
		nul := bytes.IndexByte(pnamData[pos:], 0)
		if nul <= 0 {
			return nil, &pack.InvalidError{Offset: pnamSpan.start + uint64(pos), Reason: "unterminated or empty pack name in multi-pack-index PNAM chunk"}
		}
		name := string(pnamData[pos : pos+nul])
		if _, dup := seenPacks[name]; dup {
			return nil, &pack.InvalidError{Offset: pnamSpan.start + uint64(pos), Reason: "duplicate pack name in multi-pack-index PNAM chunk"}
		}
		seenPacks[name] = struct{}{}
		if version == Version1 && len(packNames) > 0 && packNames[len(packNames)-1] >= name {
			return nil, &pack.InvalidError{Offset: pnamSpan.start + uint64(pos), Reason: "unsorted pack names in version 1 multi-pack-index PNAM chunk"}
		}
		packNames, pos = append(packNames, name), pos+nul+1
	}
	for ; pos < len(pnamData); pos++ {
		if pnamData[pos] != 0 {
			return nil, &pack.InvalidError{Offset: pnamSpan.start + uint64(pos), Reason: "non-zero padding byte after pack names in multi-pack-index PNAM chunk"}
		}
	}
	if oidfSpan.end-oidfSpan.start != pack.FanoutTableSize {
		return nil, &pack.InvalidError{Offset: oidfSpan.start, Reason: "multi-pack-index OIDF chunk must be 1024 bytes"}
	}
	fanout, err := pack.DecodeFanoutTable(data, oidfSpan.start, "non-monotonic fanout table in multi-pack-index OIDF chunk")
	if err != nil {
		return nil, err
	}
	totalObjects := fanout[255]
	oidlData, ooffData := data[oidlSpan.start:oidlSpan.end], data[ooffSpan.start:ooffSpan.end]
	if uint64(len(oidlData)) != uint64(totalObjects)*uint64(rawSize) {
		return nil, &pack.InvalidError{Offset: oidlSpan.start, Reason: "multi-pack-index OIDL chunk size mismatch"}
	}
	if uint64(len(ooffData)) != uint64(totalObjects)*8 {
		return nil, &pack.InvalidError{Offset: ooffSpan.start, Reason: "multi-pack-index OOFF chunk size mismatch"}
	}
	loffSpan, hasLOFF := spans[ChunkLOFF]
	var loffData []byte
	if hasLOFF {
		loffData = data[loffSpan.start:loffSpan.end]
		if len(loffData)%8 != 0 {
			return nil, &pack.InvalidError{Offset: loffSpan.start, Reason: "multi-pack-index LOFF chunk size is not a multiple of 8"}
		}
	}
	for i := range totalObjects {
		idOff := int(i) * rawSize
		oidBytes := oidlData[idOff : idOff+rawSize]
		if i > 0 && bytes.Compare(oidlData[idOff-rawSize:idOff], oidBytes) >= 0 {
			return nil, &pack.InvalidError{Offset: oidlSpan.start + uint64(idOff), Reason: "unsorted or duplicate object ID in multi-pack-index OIDL chunk"}
		}
		firstByte := oidBytes[0]
		var lo uint32
		if firstByte > 0 {
			lo = fanout[firstByte-1]
		}
		if i < lo || i >= fanout[firstByte] {
			return nil, &pack.InvalidError{Offset: oidlSpan.start + uint64(idOff), Reason: "multi-pack-index OIDL entry disagrees with OIDF fanout bucket"}
		}
		ooffOff := int(i) * 8
		ooffRow := ooffData[ooffOff : ooffOff+8]
		packIdx, offWord := binary.BigEndian.Uint32(ooffRow[0:4]), binary.BigEndian.Uint32(ooffRow[4:8])
		if packIdx >= packCount {
			return nil, &pack.InvalidError{Offset: ooffSpan.start + uint64(ooffOff), Reason: "multi-pack-index OOFF pack position out of range"}
		}
		if hasLOFF && (offWord&(uint32(1)<<31)) != 0 {
			loffIdx := uint64(offWord & 0x7fffffff)
			if (loffIdx+1)*8 > uint64(len(loffData)) {
				return nil, &pack.InvalidError{Offset: ooffSpan.start + uint64(ooffOff) + 4, Reason: "multi-pack-index LOFF index out of range"}
			}
		}
	}
	ridxSpan, hasRIDX := spans[ChunkRIDX]
	var ridxData []byte
	if hasRIDX {
		ridxData = data[ridxSpan.start:ridxSpan.end]
		if uint64(len(ridxData)) != uint64(totalObjects)*4 {
			return nil, &pack.InvalidError{Offset: ridxSpan.start, Reason: "multi-pack-index RIDX chunk size mismatch"}
		}
	}
	btmpSpan, hasBTMP := spans[ChunkBTMP]
	var btmpData []byte
	if hasBTMP {
		btmpData = data[btmpSpan.start:btmpSpan.end]
		if err := validateRawBTMPChunk(btmpData, packCount, btmpSpan.start); err != nil {
			return nil, err
		}
	}
	return &Decoded{
		Format: expectedFormat, Version: version, PackNames: packNames, Fanout: fanout,
		HasLOFF: hasLOFF, HasRIDX: hasRIDX, HasBTMP: hasBTMP, Checksum: trailerID,
		oidlView: oidlData, ooffView: ooffData, loffView: loffData, ridxView: ridxData, btmpView: btmpData,
	}, nil
}

// Decode decodes and validates a version-1 or version-2 multi-pack-index under expectedFormat.
func Decode(expectedFormat object.Format, data []byte) (*Decoded, error) {
	m, err := OpenView(expectedFormat, data)
	if err != nil {
		return nil, err
	}
	n := int(m.Fanout[255])
	entries := make([]Entry, n)
	for i := range n {
		entries[i] = m.Entry(i)
	}
	m.oidlView, m.ooffView, m.loffView = nil, nil, nil
	m.ridxView = bytes.Clone(m.ridxView)
	m.btmpView = bytes.Clone(m.btmpView)
	m.Entries = entries
	return m, nil
}

// InferPreferredPackOrder infers the preferred pack index and pseudo-pack order
// of layer using its optional reverse-index sidecar revData (or embedded RIDX chunk).
func InferPreferredPackOrder(format object.Format, layer *Decoded, preceding uint32, revData []byte) (int, []int) {
	if layer == nil {
		return 0, nil
	}
	n := len(layer.PackNames)
	order := make([]int, n)
	for i := range n {
		order[i] = i
	}
	count := layer.Count()
	if n > 0 && count > 0 {
		var revOrder []uint32
		var dErr error
		if len(revData) > 0 {
			revOrder, dErr = DecodeReverseIndex(format, revData, uint32(count), preceding, layer.Checksum)
		} else if layer.HasRIDX {
			revOrder, dErr = layer.EmbeddedReverseOrder(preceding)
		}
		if dErr == nil && len(revOrder) > 0 && int(revOrder[0]) < count {
			if fp := int(layer.Entry(int(revOrder[0])).PackIndex); fp > 0 && fp < n {
				hasSmallerPack := false
				for i := range count {
					if int(layer.Entry(i).PackIndex) < fp {
						hasSmallerPack = true
						break
					}
				}
				if hasSmallerPack {
					return fp, append(append([]int{fp}, order[:fp]...), order[fp+1:]...)
				}
			}
		}
	}
	return 0, order
}

// MergeLayers merges layers[from..to] into combined pack names, deduplicated entries,
// and cumulative preceding object counts per layer.
func MergeLayers(format object.Format, layers []*Decoded, from, to int, wantRev bool, readRev func(*Decoded) []byte) ([]string, []Entry, []uint32, error) {
	oldPreceding, accum := make([]uint32, len(layers)), uint64(0)
	for i, l := range layers {
		if accum > math.MaxUint32 {
			return nil, nil, nil, &InvalidOptionsError{Field: "PrecedingObjectCount", Value: strconv.FormatUint(accum, 10), Reason: "cumulative MIDX chain object count exceeds 2^32 - 1"}
		}
		oldPreceding[i], accum = uint32(accum), accum+uint64(l.Count())
	}
	var packNames []string
	packPosByNm, entriesByID := make(map[string]uint32), make(map[object.ID]Entry)
	for i := from; i <= to; i++ {
		l := layers[i]
		var revBytes []byte
		if readRev != nil {
			revBytes = readRev(l)
		}
		_, pseudoOrder := InferPreferredPackOrder(format, l, oldPreceding[i], revBytes)
		localMap := make([]uint32, len(l.PackNames))
		for _, lp := range pseudoOrder {
			pn := l.PackNames[lp]
			pos, exists := packPosByNm[pn]
			if !exists {
				pos = uint32(len(packNames))
				packPosByNm[pn], packNames = pos, append(packNames, pn)
			}
			localMap[lp] = pos
		}
		for j := range l.Count() {
			e := l.Entry(j)
			mappedPack := localMap[e.PackIndex]
			if existing, exists := entriesByID[e.ID]; !(exists && wantRev && existing.PackIndex == 0 && mappedPack != 0) {
				entriesByID[e.ID] = Entry{ID: e.ID, PackIndex: mappedPack, Offset: e.Offset}
			}
		}
	}
	entries := make([]Entry, 0, len(entriesByID))
	for _, e := range entriesByID {
		entries = append(entries, e)
	}
	slices.SortFunc(entries, func(a, b Entry) int { return object.CompareID(a.ID, b.ID) })
	return packNames, entries, oldPreceding, nil
}
