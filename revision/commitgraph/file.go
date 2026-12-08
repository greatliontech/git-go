package commitgraph

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"sync"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision"
)

const (
	graphMagic   uint32 = 0x43475048 // "CGPH"
	graphVersion uint8  = 1

	headerSize     = 8
	tocEntrySize   = 12
	oidFanoutCount = 256
	oidFanoutBytes = oidFanoutCount * 4

	// ChunkOIDFanout ("OIDF") holds 256 cumulative 4-byte commit counts.
	ChunkOIDFanout uint32 = 0x4f494446
	// ChunkOIDLookup ("OIDL") holds N sorted H-byte commit digests.
	ChunkOIDLookup uint32 = 0x4f49444c
	// ChunkCommitData ("CDAT") holds N records of tree digest, parents, level, and time.
	ChunkCommitData uint32 = 0x43444154
	// ChunkGenerationData ("GDA2") holds N 4-byte corrected-date offsets.
	ChunkGenerationData uint32 = 0x47444132
	// ChunkGenerationDataOverflow ("GDO2") holds 8-byte overflow corrected-date offsets.
	ChunkGenerationDataOverflow uint32 = 0x47444f32
	// ChunkExtraEdges ("EDGE") holds 4-byte parent positions for >= 3-parent commits.
	ChunkExtraEdges uint32 = 0x45444745
	// ChunkBloomIndexes ("BIDX") holds N cumulative 4-byte Bloom filter offsets.
	ChunkBloomIndexes uint32 = 0x42494458
	// ChunkBloomData ("BDAT") holds the 12-byte Bloom header and concatenated filters.
	ChunkBloomData uint32 = 0x42444154
	// ChunkBaseGraphs ("BASE") holds B preceding layer trailer digests.
	ChunkBaseGraphs uint32 = 0x42415345

	// ParentNone marks an absent first or second parent slot in CDAT.
	ParentNone uint32 = 0x70000000
	// ExtraEdgesMask marks a CDAT second-parent word whose low 31 bits index EDGE.
	ExtraEdgesMask uint32 = 0x80000000
	// LastEdgeMask marks the terminating word of an extended parent run in EDGE.
	LastEdgeMask uint32 = 0x80000000
	// EdgePositionMask extracts the 31-bit index or parent position from CDAT/EDGE words.
	EdgePositionMask uint32 = 0x7fffffff

	// MaxParentPosition is the maximum valid global parent position in CDAT or EDGE.
	MaxParentPosition uint32 = 0x6fffffff
	// MaxCommitCount is the format ceiling at which commit-graph writing refuses encoding.
	MaxCommitCount uint32 = 0x7fffffff
	// MaxTopologicalLevel is the 30-bit saturation ceiling for CDAT topological levels.
	MaxTopologicalLevel uint32 = 0x3fffffff
	// MaxCommitterTime is the maximum unsigned 34-bit committer timestamp representable in CDAT.
	MaxCommitterTime uint64 = (uint64(1) << 34) - 1

	generationOffsetOverflowBit uint32 = 0x80000000
	maxInlineGenerationOffset   uint64 = (uint64(1) << 31) - 1
)

// ChunkSpan describes one chunk entry decoded from a commit-graph table of contents.
type ChunkSpan struct {
	ID     uint32
	Offset uint64
	Length uint64
}

// Name formats c.ID as a 4-character ASCII string when printable or hex otherwise.
func (c ChunkSpan) Name() string {
	return formatChunkID(c.ID)
}

func formatChunkID(id uint32) string {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], id)
	for _, ch := range b {
		if ch < 0x20 || ch > 0x7e {
			return fmt.Sprintf("0x%08x", id)
		}
	}
	return string(b[:])
}

// CommitRecord holds the decoded fields of a single commit record in a [File].
type CommitRecord struct {
	LocalPosition    uint32
	CommitID         object.ID
	TreeID           object.ID
	ParentPositions  []uint32
	RawCommitterTime uint64
	TopologicalLevel uint32
	CorrectedDate    uint64
	HasCorrectedDate bool
}

// UndecodableRegion identifies a byte span in an inspected commit-graph buffer
// whose bounds, framing, or referenced positions failed validation.
type UndecodableRegion struct {
	Name   string
	Offset uint64
	Length uint64
	Reason string
}

// InspectedCommitRecord holds the safely decoded fields and validity flags of a
// commit record produced by [InspectBytes].
type InspectedCommitRecord struct {
	LocalPosition       uint32
	CommitID            object.ID
	TreeID              object.ID
	ParentPositions     []uint32
	ParentsValid        bool
	RawCommitterTime    uint64
	TopologicalLevel    uint32
	GenerationOffset    uint64
	CorrectedDate       uint64
	HasGenerationOffset bool
	GenerationValid     bool
	BloomFilter         []byte
	HasBloomFilter      bool
}

// InspectionReport holds the diagnostic result of [InspectBytes] without
// certifying object correspondence or admitting damaged data as an accelerator.
type InspectionReport struct {
	Version            uint8
	HashVersionByte    uint8
	Format             object.Format
	DeclaredChunks     uint8
	DeclaredBaseGraphs uint8
	ClaimedChecksum    object.ID
	ComputedChecksum   object.ID
	ChecksumValid      bool
	Chunks             []ChunkSpan
	BaseChecksums      []object.ID
	BloomSettings      BloomSettings
	HasBloomSettings   bool
	Records            []InspectedCommitRecord
	UndecodableRegions []UndecodableRegion
	Diagnostics        []Finding
}

// File is an immutable, trailer-verified single-layer commit-graph v1 view.
type File struct {
	format        object.Format
	rawSize       int
	location      string
	data          []byte
	checksum      object.ID
	numBaseGraphs uint8
	numCommits    uint32
	chunks        []ChunkSpan
	fanout        [oidFanoutCount]uint32

	oidl []byte
	cdat []byte
	edge []byte
	gda2 []byte
	gdo2 []byte
	bidx []byte
	bdat []byte
	base []byte

	hasGDA2       bool
	hasBloomPair  bool
	usableBloom   bool
	bloomSettings BloomSettings
	baseChecksums []object.ID

	verifiedMu      sync.RWMutex
	verifiedReaders []object.Reader
}

var (
	_ object.Formatter = (*File)(nil)
	_ Graph            = (*File)(nil)
	_ Source           = (*File)(nil)
)

func sameComparableReader(a, b object.Reader) bool { return object.SameReader(a, b) }

const maxReaderChainHops = 65

func validateBoundaryIDs(format object.Format, ids []object.ID) error {
	return revision.ValidateBoundaryIDs(format, ids)
}

func inspectNodeAndIntercepted(cur any, fn func(target any) error) error {
	return revision.InspectNodeAndIntercepted(cur, fn)
}

func stepCapabilityChain(cur any, startFmt object.Format) (any, bool) {
	return revision.StepReaderCapabilityChain(cur, startFmt)
}

// UnwrapAuthoritativeReader walks r's single-target decorator chain (stopping
// before multi-reader composites or hash-format boundaries) and returns the
// reader immediately beneath the deepest graph/bitmap accelerator, object
// replacement overlay, parent-override overlay, or shallow-boundary decorator.
func UnwrapAuthoritativeReader(r object.Reader) object.Reader {
	return revision.UnwrapAuthoritativeReader(r)
}

func inspectStaticReaderBase(format object.Format, r object.Reader) (root object.Reader, overlayFree bool) {
	return revision.InspectStaticReaderBase(format, r)
}

func inspectReaderProvenanceRoot(
	ctx context.Context,
	format object.Format,
	r object.Reader,
) (root object.Reader, hasActiveOverlay bool, err error) {
	return revision.InspectReaderProvenanceRoot(ctx, format, r)
}

func allGraphLayersVerifiedForReader(g Graph, root object.Reader) bool {
	if g == nil || root == nil {
		return false
	}
	if isGraphProvenanceVerified(g, root) {
		return true
	}
	layers := g.Layers()
	if len(layers) == 0 {
		return false
	}
	for _, lf := range layers {
		if lf == nil || !lf.isVerifiedForReader(root) {
			return false
		}
	}
	return true
}

func (f *File) markVerifiedForReader(r object.Reader) {
	if f == nil || !object.SameReader(r, r) {
		return
	}
	f.verifiedMu.Lock()
	defer f.verifiedMu.Unlock()
	for _, existing := range f.verifiedReaders {
		if object.SameReader(existing, r) {
			return
		}
	}
	f.verifiedReaders = append(f.verifiedReaders, r)
}

func (f *File) isVerifiedForReader(r object.Reader) bool {
	if f == nil || r == nil {
		return false
	}
	f.verifiedMu.RLock()
	defer f.verifiedMu.RUnlock()
	for _, existing := range f.verifiedReaders {
		if object.SameReader(existing, r) {
			return true
		}
	}
	return false
}

// OpenFile decodes and validates a commit-graph v1 byte buffer against format,
// verifying its header, chunk bounds, trailer digest, and internal record spans.
func OpenFile(format object.Format, data []byte) (*File, error) {
	return OpenFileAt(format, data, "")
}

// OpenFileAt decodes and validates a commit-graph v1 byte buffer against format,
// attaching location to any returned [*object.CorruptError].
func OpenFileAt(format object.Format, data []byte, location string) (*File, error) {
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	cloned := bytes.Clone(data)
	findings, f, err := decodeAndValidateFile(format, cloned, location, true)
	if err != nil {
		return nil, err
	}
	if len(findings) > 0 {
		return nil, &object.CorruptError{
			Location: location,
			Detail:   findings[0].Detail,
		}
	}
	return f, nil
}

// Format returns the hash format of f.
func (f *File) Format() object.Format { return f.format }

// Location returns the file path or label supplied when opening f.
func (f *File) Location() string { return f.location }

// Checksum returns the verified H-byte trailer checksum of f.
func (f *File) Checksum() object.ID { return f.checksum }

// Bytes returns a copy of the raw commit-graph layer bytes.
func (f *File) Bytes() []byte { return bytes.Clone(f.data) }

// NumCommits returns the number of commit records stored in f.
func (f *File) NumCommits() uint32 { return f.numCommits }

// NumBaseGraphs returns the header base-graph count B of f.
func (f *File) NumBaseGraphs() uint8 { return f.numBaseGraphs }

// BaseChecksums returns a copy of the B preceding base-layer trailer checksums.
func (f *File) BaseChecksums() []object.ID { return slices.Clone(f.baseChecksums) }

// Chunks returns a copy of f's table-of-contents chunk spans.
func (f *File) Chunks() []ChunkSpan { return slices.Clone(f.chunks) }

// HasGenerationData reports whether f carries a usable GDA2 chunk.
func (f *File) HasGenerationData() bool { return f.hasGDA2 }

// UsesCorrectedDates reports whether f supplies corrected committer dates.
func (f *File) UsesCorrectedDates() bool { return f.hasGDA2 }

// HasUsableBloom reports whether f carries paired BIDX and BDAT chunks with
// supported [BloomSettings].
func (f *File) HasUsableBloom() bool { return f.usableBloom }

// BloomSettings returns f's BDAT settings and true when f carries usable Bloom data.
func (f *File) BloomSettings() (BloomSettings, bool) {
	if !f.usableBloom {
		return BloomSettings{}, false
	}
	return f.bloomSettings, true
}

// RawBloomSettings returns f's raw BDAT header settings and true whenever paired
// BIDX and BDAT chunks are present, even if their settings are unsupported.
func (f *File) RawBloomSettings() (BloomSettings, bool) {
	if !f.hasBloomPair {
		return BloomSettings{}, false
	}
	return f.bloomSettings, true
}

// Layers returns a single-element slice containing f.
func (f *File) Layers() []*File {
	if f == nil {
		return nil
	}
	return []*File{f}
}

// CommitGraph implements [Source], returning f after checking ctx.
func (f *File) CommitGraph(ctx context.Context) (Graph, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if f == nil {
		return nil, nil
	}
	return f, nil
}

func (f *File) rawCommitDigest(localPos uint32) []byte {
	start := int(localPos) * f.rawSize
	return f.oidl[start : start+f.rawSize]
}

// CommitID returns the commit ID at localPos in [0, f.NumCommits()).
func (f *File) CommitID(localPos uint32) (object.ID, error) {
	if localPos >= f.numCommits {
		return object.ID{}, &object.CorruptError{
			Location: f.location,
			Detail:   fmt.Sprintf("local commit position %d out of range [0, %d)", localPos, f.numCommits),
		}
	}
	return object.IDFromRawBytes(f.format, f.rawCommitDigest(localPos))
}

// Lookup performs fanout-accelerated binary search for id in f's OIDL table.
func (f *File) Lookup(id object.ID) (uint32, bool) {
	if f == nil || !id.IsSet() || id.Format() != f.format || f.numCommits == 0 {
		return 0, false
	}
	target := id.RawBytes()
	first := target[0]
	var lo uint32
	if first > 0 {
		lo = f.fanout[first-1]
	}
	hi := f.fanout[first]
	if hi > f.numCommits {
		return 0, false
	}
	for lo < hi {
		mid := lo + (hi-lo)/2
		cmp := bytes.Compare(f.rawCommitDigest(mid), target)
		switch {
		case cmp < 0:
			lo = mid + 1
		case cmp > 0:
			hi = mid
		default:
			return mid, true
		}
	}
	return 0, false
}

// Record decodes the local commit record at localPos in [0, f.NumCommits()).
func (f *File) Record(localPos uint32) (CommitRecord, error) {
	if localPos >= f.numCommits {
		return CommitRecord{}, &object.CorruptError{
			Location: f.location,
			Detail:   fmt.Sprintf("local commit position %d out of range [0, %d)", localPos, f.numCommits),
		}
	}
	cid, _ := object.IDFromRawBytes(f.format, f.rawCommitDigest(localPos))
	rowWidth := f.rawSize + 16
	row := f.cdat[int(localPos)*rowWidth : (int(localPos)+1)*rowWidth]
	treeID, _ := object.IDFromRawBytes(f.format, row[:f.rawSize])
	p1 := binary.BigEndian.Uint32(row[f.rawSize : f.rawSize+4])
	p2 := binary.BigEndian.Uint32(row[f.rawSize+4 : f.rawSize+8])
	wordA := binary.BigEndian.Uint32(row[f.rawSize+8 : f.rawSize+12])
	wordT := binary.BigEndian.Uint32(row[f.rawSize+12 : f.rawSize+16])

	topoLevel := wordA >> 2
	rawTime := ((uint64(wordA) & 0x3) << 32) | uint64(wordT)
	parents, err := f.decodeParentPositions(p1, p2)
	if err != nil {
		return CommitRecord{}, err
	}

	var corrDate uint64
	var hasCorr bool
	if f.hasGDA2 {
		corrDate, hasCorr = f.decodeCorrectedDate(localPos, rawTime)
	}
	return CommitRecord{
		LocalPosition:    localPos,
		CommitID:         cid,
		TreeID:           treeID,
		ParentPositions:  parents,
		RawCommitterTime: rawTime,
		TopologicalLevel: topoLevel,
		CorrectedDate:    corrDate,
		HasCorrectedDate: hasCorr,
	}, nil
}

func (f *File) decodeParentPositions(p1, p2 uint32) ([]uint32, error) {
	if p1 == ParentNone {
		return nil, nil
	}
	if p2 == ParentNone {
		return []uint32{p1}, nil
	}
	if p2&ExtraEdgesMask == 0 {
		return []uint32{p1, p2}, nil
	}
	edgeIdx := uint64(p2 & EdgePositionMask)
	out := []uint32{p1}
	for {
		if (edgeIdx+1)*4 > uint64(len(f.edge)) {
			return nil, &object.CorruptError{
				Location: f.location,
				Detail:   "extra-edges index out of EDGE chunk bounds",
			}
		}
		word := binary.BigEndian.Uint32(f.edge[edgeIdx*4 : (edgeIdx+1)*4])
		out = append(out, word&EdgePositionMask)
		if word&LastEdgeMask != 0 {
			break
		}
		edgeIdx++
	}
	return out, nil
}

func (f *File) localRawCommitterTime(localPos uint32) (uint64, error) {
	if localPos >= f.numCommits {
		return 0, &object.CorruptError{
			Location: f.location,
			Detail:   fmt.Sprintf("local commit position %d out of range [0, %d)", localPos, f.numCommits),
		}
	}
	rowWidth := f.rawSize + 16
	row := f.cdat[int(localPos)*rowWidth : (int(localPos)+1)*rowWidth]
	wordA := binary.BigEndian.Uint32(row[f.rawSize+8 : f.rawSize+12])
	wordT := binary.BigEndian.Uint32(row[f.rawSize+12 : f.rawSize+16])
	return ((uint64(wordA) & 0x3) << 32) | uint64(wordT), nil
}

func (f *File) decodeCorrectedDate(localPos uint32, rawTime uint64) (uint64, bool) {
	pos := uint64(localPos)
	if (pos+1)*4 > uint64(len(f.gda2)) {
		return 0, false
	}
	word := binary.BigEndian.Uint32(f.gda2[pos*4 : (pos+1)*4])
	var offset uint64
	if word&generationOffsetOverflowBit != 0 {
		idx := uint64(word & EdgePositionMask)
		if (idx+1)*8 > uint64(len(f.gdo2)) {
			return 0, false
		}
		offset = binary.BigEndian.Uint64(f.gdo2[idx*8 : (idx+1)*8])
	} else {
		offset = uint64(word)
	}
	if rawTime > math.MaxUint64-offset {
		return 0, false
	}
	return rawTime + offset, true
}

// CommitDataAt implements [Graph] for a standalone (B == 0) [File]. Calling it
// on an unchained split layer (B > 0) returns [*object.CorruptError] because
// base-layer positions cannot be resolved without the preceding chain layers.
func (f *File) CommitDataAt(globalPos uint32) (CommitData, error) {
	if f.numBaseGraphs > 0 {
		return CommitData{}, &object.CorruptError{
			Location: f.location,
			Detail:   "split commit-graph layer requires its base chain layers",
		}
	}
	rec, err := f.Record(globalPos)
	if err != nil {
		return CommitData{}, err
	}
	parentIDs := make([]object.ID, len(rec.ParentPositions))
	for i, ppos := range rec.ParentPositions {
		pid, err := f.CommitID(ppos)
		if err != nil {
			return CommitData{}, err
		}
		parentIDs[i] = pid
	}
	return CommitData{
		GlobalPosition:   globalPos,
		LayerIndex:       0,
		LocalPosition:    globalPos,
		Location:         f.location,
		CommitID:         rec.CommitID,
		TreeID:           rec.TreeID,
		ParentPositions:  rec.ParentPositions,
		ParentIDs:        parentIDs,
		RawCommitterTime: rec.RawCommitterTime,
		TopologicalLevel: rec.TopologicalLevel,
		CorrectedDate:    rec.CorrectedDate,
		HasCorrectedDate: rec.HasCorrectedDate,
	}, nil
}

// BloomFilterAt returns a copy-safe [BloomFilter] for localPos and true when f
// carries usable Bloom chunks (note: an uncomputed filter has Len() == 0).
func (f *File) BloomFilterAt(localPos uint32) (BloomFilter, bool) {
	raw, settings, ok := f.bloomSliceAt(localPos)
	if !ok {
		return BloomFilter{}, false
	}
	return NewBloomFilter(raw, settings), true
}

// BloomFilterFor implements [Graph], returning a view-backed [BloomFilter] for
// globalPos in a standalone layer.
func (f *File) BloomFilterFor(globalPos uint32) (BloomFilter, bool) {
	if f.numBaseGraphs > 0 {
		return BloomFilter{}, false
	}
	raw, settings, ok := f.bloomSliceAt(globalPos)
	if !ok {
		return BloomFilter{}, false
	}
	return viewBloomFilter(raw, settings), true
}

func (f *File) bloomSliceAt(localPos uint32) ([]byte, BloomSettings, bool) {
	if !f.usableBloom || localPos >= f.numCommits {
		return nil, BloomSettings{}, false
	}
	var start uint32
	if localPos > 0 {
		start = binary.BigEndian.Uint32(f.bidx[int(localPos-1)*4 : int(localPos)*4])
	}
	end := binary.BigEndian.Uint32(f.bidx[int(localPos)*4 : int(localPos+1)*4])
	payload := f.bdat[bloomHeaderBytes:]
	return payload[start:end], f.bloomSettings, true
}

// InspectBytes decodes a raw commit-graph v1 buffer for safe diagnostic record
// inspection without requiring trailer validity or store correspondence. Every
// span and index is bounds-checked before slicing; malformed regions and
// checksum mismatches are recorded in the returned [InspectionReport].
func InspectBytes(data []byte) InspectionReport {
	var rep InspectionReport
	if len(data) < headerSize {
		rep.UndecodableRegions = append(rep.UndecodableRegions, UndecodableRegion{
			Name:   "header",
			Offset: 0,
			Length: uint64(len(data)),
			Reason: "buffer shorter than 8-byte commit-graph header",
		})
		rep.Diagnostics = append(rep.Diagnostics, Finding{
			Kind:   FindingInvalidHeader,
			Record: -1,
			Detail: "commit-graph file shorter than 8-byte header",
		})
		return rep
	}

	sig := binary.BigEndian.Uint32(data[0:4])
	if sig != graphMagic {
		rep.Diagnostics = append(rep.Diagnostics, Finding{
			Kind:     FindingInvalidHeader,
			Record:   -1,
			Expected: "CGPH",
			Observed: fmt.Sprintf("0x%08x", sig),
			Detail:   "invalid commit-graph magic signature",
		})
	}
	rep.Version = data[4]
	if rep.Version != graphVersion {
		rep.Diagnostics = append(rep.Diagnostics, Finding{
			Kind:     FindingInvalidHeader,
			Record:   -1,
			Expected: "1",
			Observed: fmt.Sprintf("%d", rep.Version),
			Detail:   fmt.Sprintf("unsupported commit-graph version %d", rep.Version),
		})
	}
	rep.HashVersionByte = data[5]
	fmtAlg, ok := object.FormatFromHashAlgorithmID(uint32(rep.HashVersionByte))
	if !ok {
		rep.UndecodableRegions = append(rep.UndecodableRegions, UndecodableRegion{
			Name:   "header.hash_version",
			Offset: 5,
			Length: 1,
			Reason: fmt.Sprintf("unrecognized hash identifier %d", rep.HashVersionByte),
		})
		rep.Diagnostics = append(rep.Diagnostics, Finding{
			Kind:     FindingInvalidHeader,
			Record:   -1,
			Observed: fmt.Sprintf("%d", rep.HashVersionByte),
			Detail:   fmt.Sprintf("unrecognized commit-graph hash identifier %d", rep.HashVersionByte),
		})
		return rep
	}
	rep.Format = fmtAlg
	rep.DeclaredChunks = data[6]
	rep.DeclaredBaseGraphs = data[7]

	rawSize := fmtAlg.RawSize()
	tocBytes := uint64(int(rep.DeclaredChunks)+1) * tocEntrySize
	minSize := uint64(headerSize) + tocBytes + uint64(rawSize)
	if uint64(len(data)) < minSize {
		rep.UndecodableRegions = append(rep.UndecodableRegions, UndecodableRegion{
			Name:   "table_of_contents",
			Offset: headerSize,
			Length: uint64(len(data) - headerSize),
			Reason: "buffer too short for declared chunk table and trailer",
		})
		rep.Diagnostics = append(rep.Diagnostics, Finding{
			Kind:   FindingInvalidChunkTable,
			Record: -1,
			Detail: "commit-graph file too short for declared chunk table and trailer",
		})
		return rep
	}

	trailerOff := uint64(len(data)) - uint64(rawSize)
	claimed, _ := object.IDFromRawBytes(fmtAlg, data[trailerOff:])
	rep.ClaimedChecksum = claimed
	if hasher, hErr := object.NewRawHasher(fmtAlg); hErr == nil {
		_, _ = hasher.Write(data[:trailerOff])
		if computed, sErr := hasher.SumID(); sErr == nil {
			rep.ComputedChecksum = computed
			rep.ChecksumValid = (computed == claimed)
			if !rep.ChecksumValid {
				rep.Diagnostics = append(rep.Diagnostics, Finding{
					Kind:     FindingChecksumMismatch,
					Record:   -1,
					Expected: computed.String(),
					Observed: claimed.String(),
					Detail:   "commit-graph trailer checksum mismatch",
				})
			}
		} else {
			rep.Diagnostics = append(rep.Diagnostics, Finding{
				Kind:   FindingChecksumMismatch,
				Record: -1,
				Detail: sErr.Error(),
			})
		}
	}

	// Parse chunk table safely, retaining valid spans while recording damaged ones.
	type rawTOC struct {
		id  uint32
		off uint64
	}
	entries := make([]rawTOC, int(rep.DeclaredChunks)+1)
	for i := range entries {
		pos := headerSize + i*tocEntrySize
		entries[i] = rawTOC{
			id:  binary.BigEndian.Uint32(data[pos : pos+4]),
			off: binary.BigEndian.Uint64(data[pos+4 : pos+12]),
		}
	}

	firstChunkOff := uint64(headerSize) + tocBytes
	if entries[0].off != firstChunkOff {
		rep.Diagnostics = append(rep.Diagnostics, Finding{
			Kind:     FindingInvalidChunkTable,
			Record:   -1,
			Expected: fmt.Sprintf("%d", firstChunkOff),
			Observed: fmt.Sprintf("%d", entries[0].off),
			Detail:   "first chunk offset does not immediately follow table of contents",
		})
	}
	term := entries[len(entries)-1]
	if term.id != 0 || term.off != trailerOff {
		rep.Diagnostics = append(rep.Diagnostics, Finding{
			Kind:     FindingInvalidChunkTable,
			Record:   -1,
			Expected: fmt.Sprintf("id=0 offset=%d", trailerOff),
			Observed: fmt.Sprintf("id=0x%08x offset=%d", term.id, term.off),
			Detail:   "invalid terminating chunk table entry",
		})
	}

	chunkMap := make(map[uint32][]byte)
	seenIDs := make(map[uint32]bool)
	for i := 0; i < int(rep.DeclaredChunks); i++ {
		cid := entries[i].id
		start := entries[i].off
		end := entries[i+1].off
		if cid == 0 {
			rep.Diagnostics = append(rep.Diagnostics, Finding{
				Kind:   FindingInvalidChunkTable,
				Record: -1,
				Detail: "zero chunk identifier before terminator",
			})
			continue
		}
		if seenIDs[cid] {
			rep.Diagnostics = append(rep.Diagnostics, Finding{
				Kind:   FindingInvalidChunkTable,
				Record: -1,
				Detail: fmt.Sprintf("duplicate chunk identifier %s", formatChunkID(cid)),
			})
			continue
		}
		seenIDs[cid] = true
		if start < firstChunkOff || end < start || end > trailerOff {
			rep.UndecodableRegions = append(rep.UndecodableRegions, UndecodableRegion{
				Name:   formatChunkID(cid),
				Offset: start,
				Length: 0,
				Reason: fmt.Sprintf("chunk span [%d, %d) outside valid payload [0x%x, 0x%x]", start, end, firstChunkOff, trailerOff),
			})
			rep.Diagnostics = append(rep.Diagnostics, Finding{
				Kind:   FindingInvalidChunkTable,
				Record: -1,
				Detail: fmt.Sprintf("chunk %s has invalid byte span [%d, %d)", formatChunkID(cid), start, end),
			})
			continue
		}
		span := ChunkSpan{ID: cid, Offset: start, Length: end - start}
		rep.Chunks = append(rep.Chunks, span)
		chunkMap[cid] = bytes.Clone(data[start:end])
	}

	if baseRaw, ok := chunkMap[ChunkBaseGraphs]; ok {
		if len(baseRaw)%rawSize != 0 || len(baseRaw)/rawSize != int(rep.DeclaredBaseGraphs) {
			rep.UndecodableRegions = append(rep.UndecodableRegions, UndecodableRegion{
				Name:   "BASE",
				Length: uint64(len(baseRaw)),
				Reason: "BASE chunk length does not match declared base graph count",
			})
			rep.Diagnostics = append(rep.Diagnostics, Finding{
				Kind:   FindingBaseMismatch,
				Record: -1,
				Detail: "BASE chunk length does not match header base count",
			})
		} else {
			for i := 0; i < int(rep.DeclaredBaseGraphs); i++ {
				bid, _ := object.IDFromRawBytes(fmtAlg, baseRaw[i*rawSize:(i+1)*rawSize])
				rep.BaseChecksums = append(rep.BaseChecksums, bid)
			}
		}
	} else if rep.DeclaredBaseGraphs > 0 {
		rep.Diagnostics = append(rep.Diagnostics, Finding{
			Kind:   FindingMissingRequiredChunk,
			Record: -1,
			Detail: "missing required BASE chunk for non-zero base count",
		})
	}

	oidf, hasOIDF := chunkMap[ChunkOIDFanout]
	oidl, hasOIDL := chunkMap[ChunkOIDLookup]
	cdat, hasCDAT := chunkMap[ChunkCommitData]
	if !hasOIDF || !hasOIDL || !hasCDAT {
		rep.Diagnostics = append(rep.Diagnostics, Finding{
			Kind:   FindingMissingRequiredChunk,
			Record: -1,
			Detail: "missing required OIDF, OIDL, or CDAT chunk",
		})
		return rep
	}
	if len(oidf) != oidFanoutBytes {
		rep.UndecodableRegions = append(rep.UndecodableRegions, UndecodableRegion{
			Name:   "OIDF",
			Length: uint64(len(oidf)),
			Reason: "OIDF chunk must be 1024 bytes",
		})
		rep.Diagnostics = append(rep.Diagnostics, Finding{
			Kind:   FindingInvalidChunkSize,
			Record: -1,
			Detail: fmt.Sprintf("OIDF chunk size %d != 1024", len(oidf)),
		})
		return rep
	}

	var fanout [oidFanoutCount]uint32
	for i := range oidFanoutCount {
		fanout[i] = binary.BigEndian.Uint32(oidf[i*4 : (i+1)*4])
		if i > 0 && fanout[i] < fanout[i-1] {
			rep.Diagnostics = append(rep.Diagnostics, Finding{
				Kind:   FindingFanoutOrder,
				Record: -1,
				Detail: fmt.Sprintf("fanout[%d]=%d < fanout[%d]=%d", i, fanout[i], i-1, fanout[i-1]),
			})
		}
	}
	numCommits := fanout[255]
	rowWidth := rawSize + 16
	if uint64(len(oidl)) != uint64(numCommits)*uint64(rawSize) {
		rep.UndecodableRegions = append(rep.UndecodableRegions, UndecodableRegion{
			Name:   "OIDL",
			Length: uint64(len(oidl)),
			Reason: "OIDL chunk length does not match fanout commit count",
		})
		rep.Diagnostics = append(rep.Diagnostics, Finding{
			Kind:   FindingInvalidChunkSize,
			Record: -1,
			Detail: "OIDL chunk length does not match fanout commit count",
		})
		return rep
	}
	if uint64(len(cdat)) != uint64(numCommits)*uint64(rowWidth) {
		rep.UndecodableRegions = append(rep.UndecodableRegions, UndecodableRegion{
			Name:   "CDAT",
			Length: uint64(len(cdat)),
			Reason: "CDAT chunk length does not match fanout commit count",
		})
		rep.Diagnostics = append(rep.Diagnostics, Finding{
			Kind:   FindingInvalidChunkSize,
			Record: -1,
			Detail: "CDAT chunk length does not match fanout commit count",
		})
		return rep
	}

	edge := chunkMap[ChunkExtraEdges]
	edgeValid := len(edge)%4 == 0
	if !edgeValid {
		rep.UndecodableRegions = append(rep.UndecodableRegions, UndecodableRegion{
			Name:   "EDGE",
			Length: uint64(len(edge)),
			Reason: "EDGE chunk length is not a multiple of 4",
		})
		rep.Diagnostics = append(rep.Diagnostics, Finding{
			Kind:   FindingInvalidChunkSize,
			Record: -1,
			Detail: "EDGE chunk length is not a multiple of 4",
		})
	}

	gda2, hasGDA2 := chunkMap[ChunkGenerationData]
	gdo2, hasGDO2 := chunkMap[ChunkGenerationDataOverflow]
	if hasGDA2 && uint64(len(gda2)) != uint64(numCommits)*4 {
		hasGDA2 = false
		rep.UndecodableRegions = append(rep.UndecodableRegions, UndecodableRegion{
			Name:   "GDA2",
			Length: uint64(len(gda2)),
			Reason: "GDA2 chunk length does not match commit count",
		})
		rep.Diagnostics = append(rep.Diagnostics, Finding{
			Kind:   FindingInvalidGenerationData,
			Record: -1,
			Detail: "GDA2 chunk length does not match commit count",
		})
	}
	if hasGDO2 && len(gdo2)%8 != 0 {
		hasGDO2 = false
		rep.UndecodableRegions = append(rep.UndecodableRegions, UndecodableRegion{
			Name:   "GDO2",
			Length: uint64(len(gdo2)),
			Reason: "GDO2 chunk length is not a multiple of 8",
		})
		rep.Diagnostics = append(rep.Diagnostics, Finding{
			Kind:   FindingInvalidGenerationData,
			Record: -1,
			Detail: "GDO2 chunk length is not a multiple of 8",
		})
	}

	bidx, hasBIDX := chunkMap[ChunkBloomIndexes]
	bdat, hasBDAT := chunkMap[ChunkBloomData]
	bloomSpansValid := false
	if hasBIDX && hasBDAT {
		if uint64(len(bidx)) == uint64(numCommits)*4 && len(bdat) >= bloomHeaderBytes {
			rep.BloomSettings = BloomSettings{
				HashVersion:  binary.BigEndian.Uint32(bdat[0:4]),
				NumHashes:    binary.BigEndian.Uint32(bdat[4:8]),
				BitsPerEntry: binary.BigEndian.Uint32(bdat[8:12]),
			}
			rep.HasBloomSettings = true
			bloomSpansValid = true
		} else {
			rep.UndecodableRegions = append(rep.UndecodableRegions, UndecodableRegion{
				Name:   "BIDX/BDAT",
				Length: uint64(len(bdat)),
				Reason: "BIDX or BDAT chunk size invalid",
			})
			rep.Diagnostics = append(rep.Diagnostics, Finding{
				Kind:   FindingInvalidBloomChunk,
				Record: -1,
				Detail: "BIDX or BDAT chunk size invalid",
			})
		}
	}

	rep.Records = make([]InspectedCommitRecord, numCommits)
	curFanoutIdx := 0
	for i := uint32(0); i < numCommits; i++ {
		rawDigest := oidl[int(i)*rawSize : (int(i)+1)*rawSize]
		cid, _ := object.IDFromRawBytes(fmtAlg, rawDigest)
		if i > 0 {
			prevDigest := oidl[int(i-1)*rawSize : int(i)*rawSize]
			if bytes.Compare(prevDigest, rawDigest) >= 0 {
				rep.Diagnostics = append(rep.Diagnostics, Finding{
					Kind:     FindingIDOrder,
					Record:   int(i),
					CommitID: cid,
					Detail:   "commit IDs in OIDL are not strictly increasing",
				})
			}
		}
		for curFanoutIdx < int(rawDigest[0]) {
			if fanout[curFanoutIdx] != i {
				rep.Diagnostics = append(rep.Diagnostics, Finding{
					Kind:     FindingFanoutMismatch,
					Record:   int(i),
					CommitID: cid,
					Expected: fmt.Sprintf("%d", i),
					Observed: fmt.Sprintf("%d", fanout[curFanoutIdx]),
					Detail:   fmt.Sprintf("fanout[%d] mismatch", curFanoutIdx),
				})
			}
			curFanoutIdx++
		}

		row := cdat[int(i)*rowWidth : (int(i)+1)*rowWidth]
		tid, _ := object.IDFromRawBytes(fmtAlg, row[:rawSize])
		p1 := binary.BigEndian.Uint32(row[rawSize : rawSize+4])
		p2 := binary.BigEndian.Uint32(row[rawSize+4 : rawSize+8])
		wordA := binary.BigEndian.Uint32(row[rawSize+8 : rawSize+12])
		wordT := binary.BigEndian.Uint32(row[rawSize+12 : rawSize+16])
		topo := wordA >> 2
		rawTime := ((uint64(wordA) & 0x3) << 32) | uint64(wordT)

		parents, pValid, pDetail := inspectParentPositions(p1, p2, edge, edgeValid, rep.DeclaredBaseGraphs == 0, numCommits)
		if !pValid {
			rep.Diagnostics = append(rep.Diagnostics, Finding{
				Kind:     FindingInvalidParentPosition,
				Record:   int(i),
				CommitID: cid,
				Detail:   pDetail,
			})
		}

		rec := InspectedCommitRecord{
			LocalPosition:    i,
			CommitID:         cid,
			TreeID:           tid,
			ParentPositions:  parents,
			ParentsValid:     pValid,
			RawCommitterTime: rawTime,
			TopologicalLevel: topo,
			GenerationValid:  true,
		}

		if hasGDA2 {
			gword := binary.BigEndian.Uint32(gda2[int(i)*4 : int(i+1)*4])
			if gword&generationOffsetOverflowBit != 0 {
				gidx := uint64(gword & EdgePositionMask)
				if !hasGDO2 || (gidx+1)*8 > uint64(len(gdo2)) {
					rec.GenerationValid = false
					rep.Diagnostics = append(rep.Diagnostics, Finding{
						Kind:     FindingInvalidGenerationData,
						Record:   int(i),
						CommitID: cid,
						Detail:   "GDA2 overflow index out of GDO2 bounds",
					})
				} else {
					off := binary.BigEndian.Uint64(gdo2[gidx*8 : (gidx+1)*8])
					if rawTime > math.MaxUint64-off {
						rec.GenerationValid = false
						rep.Diagnostics = append(rep.Diagnostics, Finding{
							Kind:     FindingInvalidGenerationData,
							Record:   int(i),
							CommitID: cid,
							Detail:   "corrected committer date overflows uint64",
						})
					} else {
						rec.GenerationOffset = off
						rec.CorrectedDate = rawTime + off
						rec.HasGenerationOffset = true
					}
				}
			} else {
				off := uint64(gword)
				if rawTime > math.MaxUint64-off {
					rec.GenerationValid = false
					rep.Diagnostics = append(rep.Diagnostics, Finding{
						Kind:     FindingInvalidGenerationData,
						Record:   int(i),
						CommitID: cid,
						Detail:   "corrected committer date overflows uint64",
					})
				} else {
					rec.GenerationOffset = off
					rec.CorrectedDate = rawTime + off
					rec.HasGenerationOffset = true
				}
			}
		}

		if bloomSpansValid {
			var bStart uint32
			if i > 0 {
				bStart = binary.BigEndian.Uint32(bidx[int(i-1)*4 : int(i)*4])
			}
			bEnd := binary.BigEndian.Uint32(bidx[int(i)*4 : int(i+1)*4])
			bPayload := bdat[bloomHeaderBytes:]
			if bEnd < bStart || uint64(bEnd) > uint64(len(bPayload)) || uint64(bStart) > uint64(len(bPayload)) {
				rep.Diagnostics = append(rep.Diagnostics, Finding{
					Kind:     FindingInvalidBloomChunk,
					Record:   int(i),
					CommitID: cid,
					Detail:   "BIDX filter offsets out of order or out of BDAT bounds",
				})
			} else if bEnd > bStart {
				rec.BloomFilter = bytes.Clone(bPayload[bStart:bEnd])
				rec.HasBloomFilter = true
			}
		}

		rep.Records[i] = rec
	}
	for curFanoutIdx < oidFanoutCount {
		if fanout[curFanoutIdx] != numCommits {
			rep.Diagnostics = append(rep.Diagnostics, Finding{
				Kind:     FindingFanoutMismatch,
				Record:   -1,
				Expected: fmt.Sprintf("%d", numCommits),
				Observed: fmt.Sprintf("%d", fanout[curFanoutIdx]),
				Detail:   fmt.Sprintf("fanout[%d] mismatch", curFanoutIdx),
			})
		}
		curFanoutIdx++
	}
	return rep
}

func inspectParentPositions(
	p1, p2 uint32,
	edge []byte,
	edgeValid bool,
	isStandalone bool,
	numCommits uint32,
) ([]uint32, bool, string) {
	checkPos := func(pos uint32) (bool, string) {
		if pos > MaxParentPosition {
			return false, fmt.Sprintf("parent position 0x%x exceeds maximum 0x%x", pos, MaxParentPosition)
		}
		if isStandalone && pos >= numCommits {
			return false, fmt.Sprintf("parent position %d >= commit count %d", pos, numCommits)
		}
		return true, ""
	}

	if p1 == ParentNone {
		if p2 != ParentNone {
			return nil, false, "second parent slot populated while first parent slot is absent"
		}
		return nil, true, ""
	}
	if ok, msg := checkPos(p1); !ok {
		return nil, false, msg
	}
	if p2 == ParentNone {
		return []uint32{p1}, true, ""
	}
	if p2&ExtraEdgesMask == 0 {
		if ok, msg := checkPos(p2); !ok {
			return nil, false, msg
		}
		return []uint32{p1, p2}, true, ""
	}
	if !edgeValid || len(edge) == 0 {
		return nil, false, "CDAT references EDGE chunk but EDGE chunk is missing or invalid"
	}
	totalWords := uint64(len(edge) / 4)
	edgeIdx := uint64(p2 & EdgePositionMask)
	if edgeIdx >= totalWords {
		return nil, false, fmt.Sprintf("EDGE start index %d >= word count %d", edgeIdx, totalWords)
	}
	parents := []uint32{p1}
	for cur := edgeIdx; cur < totalWords; cur++ {
		word := binary.BigEndian.Uint32(edge[cur*4 : (cur+1)*4])
		pos := word & EdgePositionMask
		if ok, msg := checkPos(pos); !ok {
			return nil, false, msg
		}
		parents = append(parents, pos)
		if word&LastEdgeMask != 0 {
			if len(parents) < 3 {
				return nil, false, "EDGE parent run encodes fewer than 3 total parents"
			}
			return parents, true, ""
		}
	}
	return nil, false, "unterminated extra-edges parent run in EDGE chunk"
}

// decodeAndValidateFile validates data against expectedFormat, collecting
// structural findings when failFast is false (used by VerifyBytes) or stopping
// at the first structural/format/checksum failure when failFast is true (used by OpenFileAt).
func decodeAndValidateFile(
	expectedFormat object.Format,
	data []byte,
	location string,
	failFast bool,
) ([]Finding, *File, error) {
	var findings []Finding
	addFinding := func(k FindingKind, rec int, cid object.ID, exp, obs, detail string) {
		findings = append(findings, Finding{
			Kind:     k,
			Location: location,
			Record:   rec,
			CommitID: cid,
			Expected: exp,
			Observed: obs,
			Detail:   detail,
		})
	}

	if len(data) < headerSize {
		addFinding(FindingInvalidHeader, -1, object.ID{}, ">= 8 bytes", fmt.Sprintf("%d bytes", len(data)), "commit-graph file shorter than 8-byte header")
		return findings, nil, nil
	}
	if sig := binary.BigEndian.Uint32(data[0:4]); sig != graphMagic {
		addFinding(FindingInvalidHeader, -1, object.ID{}, "CGPH", fmt.Sprintf("0x%08x", sig), "invalid commit-graph signature")
		return findings, nil, nil
	}
	if ver := data[4]; ver != graphVersion {
		addFinding(FindingInvalidHeader, -1, object.ID{}, "1", fmt.Sprintf("%d", ver), fmt.Sprintf("unsupported commit-graph version %d", ver))
		return findings, nil, nil
	}
	fileFormat, ok := object.FormatFromHashAlgorithmID(uint32(data[5]))
	if !ok {
		addFinding(FindingInvalidHeader, -1, object.ID{}, "1 or 2", fmt.Sprintf("%d", data[5]), fmt.Sprintf("unknown commit-graph hash version %d", data[5]))
		return findings, nil, nil
	}
	if fileFormat != expectedFormat {
		if failFast {
			return nil, nil, &object.FormatMismatchError{
				Expected: expectedFormat,
				Actual:   fileFormat,
			}
		}
		addFinding(FindingFormatMismatch, -1, object.ID{}, expectedFormat.String(), fileFormat.String(),
			fmt.Sprintf("commit-graph hash format %s does not match %s", fileFormat, expectedFormat))
		return findings, nil, nil
	}

	numChunks := int(data[6])
	numBaseGraphs := data[7]
	rawSize := expectedFormat.RawSize()
	tocBytes := uint64(numChunks+1) * tocEntrySize
	firstChunkOff := uint64(headerSize) + tocBytes
	if uint64(len(data)) < firstChunkOff+uint64(rawSize) {
		addFinding(FindingInvalidChunkTable, -1, object.ID{},
			fmt.Sprintf(">= %d bytes", firstChunkOff+uint64(rawSize)),
			fmt.Sprintf("%d bytes", len(data)),
			"commit-graph file too small for declared chunk table and trailer")
		return findings, nil, nil
	}
	trailerOff := uint64(len(data)) - uint64(rawSize)

	hasher, err := object.NewRawHasher(expectedFormat)
	if err != nil {
		return nil, nil, err
	}
	_, _ = hasher.Write(data[:trailerOff])
	computedChecksum, sumErr := hasher.SumID()
	if sumErr != nil {
		if failFast {
			return nil, nil, sumErr
		}
		addFinding(FindingChecksumMismatch, -1, object.ID{}, "", "", sumErr.Error())
	}
	claimedChecksum, _ := object.IDFromRawBytes(expectedFormat, data[trailerOff:])
	if sumErr == nil && computedChecksum != claimedChecksum {
		addFinding(FindingChecksumMismatch, -1, object.ID{}, computedChecksum.String(), claimedChecksum.String(),
			"commit-graph trailer checksum mismatch")
		if failFast {
			return findings, nil, nil
		}
	}

	type tocRow struct {
		id  uint32
		off uint64
	}
	toc := make([]tocRow, numChunks+1)
	for i := range toc {
		pos := headerSize + i*tocEntrySize
		toc[i] = tocRow{
			id:  binary.BigEndian.Uint32(data[pos : pos+4]),
			off: binary.BigEndian.Uint64(data[pos+4 : pos+12]),
		}
	}
	if numChunks == 0 {
		addFinding(FindingInvalidChunkTable, -1, object.ID{}, ">= 3 chunks", "0 chunks", "commit-graph has zero chunks")
		return findings, nil, nil
	}
	if toc[0].off != firstChunkOff {
		addFinding(FindingInvalidChunkTable, -1, object.ID{}, fmt.Sprintf("%d", firstChunkOff), fmt.Sprintf("%d", toc[0].off),
			"first chunk does not begin immediately after chunk table")
		return findings, nil, nil
	}
	if toc[numChunks].id != 0 || toc[numChunks].off != trailerOff {
		addFinding(FindingInvalidChunkTable, -1, object.ID{},
			fmt.Sprintf("id=0 offset=%d", trailerOff),
			fmt.Sprintf("id=0x%08x offset=%d", toc[numChunks].id, toc[numChunks].off),
			"invalid terminating chunk table entry")
		return findings, nil, nil
	}

	f := &File{
		format:        expectedFormat,
		rawSize:       rawSize,
		location:      location,
		data:          data,
		checksum:      claimedChecksum,
		numBaseGraphs: numBaseGraphs,
		chunks:        make([]ChunkSpan, 0, numChunks),
	}

	seenChunks := make(map[uint32]bool, numChunks)
	var hasOIDF, hasOIDL, hasCDAT, hasGDA2, hasGDO2, hasEDGE, hasBIDX, hasBDAT, hasBASE bool
	for i := range numChunks {
		cid := toc[i].id
		start := toc[i].off
		end := toc[i+1].off
		if cid == 0 {
			addFinding(FindingInvalidChunkTable, -1, object.ID{}, "non-zero chunk id", "0", "zero chunk id before table terminator")
			return findings, nil, nil
		}
		if seenChunks[cid] {
			addFinding(FindingInvalidChunkTable, -1, object.ID{}, "distinct chunk ids", formatChunkID(cid),
				fmt.Sprintf("duplicate chunk id %s", formatChunkID(cid)))
			return findings, nil, nil
		}
		seenChunks[cid] = true
		if end < start || end > trailerOff {
			addFinding(FindingInvalidChunkTable, -1, object.ID{},
				fmt.Sprintf("[%d, <=%d]", start, trailerOff),
				fmt.Sprintf("[%d, %d)", start, end),
				fmt.Sprintf("chunk %s has invalid span", formatChunkID(cid)))
			return findings, nil, nil
		}
		f.chunks = append(f.chunks, ChunkSpan{ID: cid, Offset: start, Length: end - start})
		slice := data[start:end]
		switch cid {
		case ChunkOIDFanout:
			f.oidfSlice(slice, &hasOIDF)
		case ChunkOIDLookup:
			f.oidl, hasOIDL = slice, true
		case ChunkCommitData:
			f.cdat, hasCDAT = slice, true
		case ChunkGenerationData:
			f.gda2, hasGDA2 = slice, true
		case ChunkGenerationDataOverflow:
			f.gdo2, hasGDO2 = slice, true
		case ChunkExtraEdges:
			f.edge, hasEDGE = slice, true
		case ChunkBloomIndexes:
			f.bidx, hasBIDX = slice, true
		case ChunkBloomData:
			f.bdat, hasBDAT = slice, true
		case ChunkBaseGraphs:
			f.base, hasBASE = slice, true
		default:
			// Unknown chunks (such as reserved BFXL or obsolete GDAT/GDOV) with valid spans are ignored on read.
		}
	}

	if !hasOIDF || !hasOIDL || !hasCDAT {
		addFinding(FindingMissingRequiredChunk, -1, object.ID{}, "OIDF, OIDL, CDAT", "", "missing required OIDF, OIDL, or CDAT chunk")
		return findings, nil, nil
	}
	if numBaseGraphs > 0 && !hasBASE {
		addFinding(FindingMissingRequiredChunk, -1, object.ID{}, "BASE", "absent", "missing required BASE chunk when base graph count > 0")
		return findings, nil, nil
	}
	if numBaseGraphs == 0 && hasBASE {
		addFinding(FindingBaseMismatch, -1, object.ID{}, "no BASE chunk", "present", "unexpected BASE chunk when header base graph count is 0")
		if failFast {
			return findings, nil, nil
		}
	}
	if hasBASE {
		wantBaseLen := int(numBaseGraphs) * rawSize
		if len(f.base) != wantBaseLen {
			addFinding(FindingBaseMismatch, -1, object.ID{}, fmt.Sprintf("%d bytes", wantBaseLen), fmt.Sprintf("%d bytes", len(f.base)),
				"BASE chunk size does not match header base graph count")
			if failFast {
				return findings, nil, nil
			}
		} else {
			f.baseChecksums = make([]object.ID, int(numBaseGraphs))
			for i := 0; i < int(numBaseGraphs); i++ {
				bid, _ := object.IDFromRawBytes(expectedFormat, f.base[i*rawSize:(i+1)*rawSize])
				f.baseChecksums[i] = bid
			}
		}
	}

	// Validate OIDF size and monotonicity.
	oidfRaw := f.findChunkBytes(ChunkOIDFanout)
	if len(oidfRaw) != oidFanoutBytes {
		addFinding(FindingInvalidChunkSize, -1, object.ID{}, "1024", fmt.Sprintf("%d", len(oidfRaw)), "OIDF chunk is wrong size")
		return findings, nil, nil
	}
	for i := range oidFanoutCount {
		f.fanout[i] = binary.BigEndian.Uint32(oidfRaw[i*4 : (i+1)*4])
		if i > 0 && f.fanout[i] < f.fanout[i-1] {
			addFinding(FindingFanoutOrder, -1, object.ID{},
				fmt.Sprintf(">= %d", f.fanout[i-1]),
				fmt.Sprintf("%d", f.fanout[i]),
				fmt.Sprintf("OIDF fanout values out of order at index %d", i))
			if failFast {
				return findings, nil, nil
			}
		}
	}
	f.numCommits = f.fanout[255]
	if f.numCommits >= MaxCommitCount {
		addFinding(FindingInvalidChunkSize, -1, object.ID{},
			fmt.Sprintf("< %d", MaxCommitCount),
			fmt.Sprintf("%d", f.numCommits),
			"commit count exceeds commit-graph format ceiling")
		return findings, nil, nil
	}

	if uint64(len(f.oidl)) != uint64(f.numCommits)*uint64(rawSize) {
		addFinding(FindingInvalidChunkSize, -1, object.ID{},
			fmt.Sprintf("%d", uint64(f.numCommits)*uint64(rawSize)),
			fmt.Sprintf("%d", len(f.oidl)),
			"OIDL chunk size does not match commit count")
		return findings, nil, nil
	}
	rowWidth := rawSize + 16
	if uint64(len(f.cdat)) != uint64(f.numCommits)*uint64(rowWidth) {
		addFinding(FindingInvalidChunkSize, -1, object.ID{},
			fmt.Sprintf("%d", uint64(f.numCommits)*uint64(rowWidth)),
			fmt.Sprintf("%d", len(f.cdat)),
			"CDAT chunk size does not match commit count")
		return findings, nil, nil
	}
	if hasEDGE && len(f.edge)%4 != 0 {
		addFinding(FindingInvalidExtraEdges, -1, object.ID{}, "multiple of 4 bytes", fmt.Sprintf("%d bytes", len(f.edge)),
			"EDGE chunk length is not a multiple of 4")
		return findings, nil, nil
	}

	if hasGDA2 {
		if uint64(len(f.gda2)) != uint64(f.numCommits)*4 {
			addFinding(FindingInvalidGenerationData, -1, object.ID{},
				fmt.Sprintf("%d", uint64(f.numCommits)*4),
				fmt.Sprintf("%d", len(f.gda2)),
				"GDA2 chunk size does not match commit count")
			if failFast {
				return findings, nil, nil
			}
			hasGDA2 = false
		}
	}
	if hasGDO2 && len(f.gdo2)%8 != 0 {
		addFinding(FindingInvalidGenerationData, -1, object.ID{}, "multiple of 8 bytes", fmt.Sprintf("%d bytes", len(f.gdo2)),
			"GDO2 chunk length is not a multiple of 8")
		if failFast {
			return findings, nil, nil
		}
		hasGDO2 = false
	}

	// Validate BIDX / BDAT. Unpaired BIDX or BDAT or unsupported BloomSettings
	// disable Bloom acceleration without failing OpenFile,
	// whereas malformed chunk sizes or out-of-range BIDX spans fail bounds validation.
	if hasBIDX != hasBDAT {
		if hasBIDX && uint64(len(f.bidx)) != uint64(f.numCommits)*4 {
			addFinding(FindingInvalidBloomChunk, -1, object.ID{},
				fmt.Sprintf("%d", uint64(f.numCommits)*4),
				fmt.Sprintf("%d", len(f.bidx)),
				"BIDX chunk size does not match commit count")
			if failFast {
				return findings, nil, nil
			}
		}
		if hasBDAT && len(f.bdat) < bloomHeaderBytes {
			addFinding(FindingInvalidBloomChunk, -1, object.ID{}, ">= 12 bytes", fmt.Sprintf("%d bytes", len(f.bdat)),
				"BDAT chunk shorter than 12-byte header")
			if failFast {
				return findings, nil, nil
			}
		}
		f.bidx, f.bdat = nil, nil
	} else if hasBIDX && hasBDAT {
		if uint64(len(f.bidx)) != uint64(f.numCommits)*4 {
			addFinding(FindingInvalidBloomChunk, -1, object.ID{},
				fmt.Sprintf("%d", uint64(f.numCommits)*4),
				fmt.Sprintf("%d", len(f.bidx)),
				"BIDX chunk size does not match commit count")
			if failFast {
				return findings, nil, nil
			}
		} else if len(f.bdat) < bloomHeaderBytes {
			addFinding(FindingInvalidBloomChunk, -1, object.ID{}, ">= 12 bytes", fmt.Sprintf("%d bytes", len(f.bdat)),
				"BDAT chunk shorter than 12-byte header")
			if failFast {
				return findings, nil, nil
			}
		} else {
			f.hasBloomPair = true
			f.bloomSettings = BloomSettings{
				HashVersion:  binary.BigEndian.Uint32(f.bdat[0:4]),
				NumHashes:    binary.BigEndian.Uint32(f.bdat[4:8]),
				BitsPerEntry: binary.BigEndian.Uint32(f.bdat[8:12]),
			}
			payloadLen := uint64(len(f.bdat) - bloomHeaderBytes)
			var prevEnd uint32
			bidxOK := true
			for i := uint32(0); i < f.numCommits; i++ {
				end := binary.BigEndian.Uint32(f.bidx[int(i)*4 : int(i+1)*4])
				if end < prevEnd || uint64(end) > payloadLen {
					cid, _ := f.CommitID(i)
					addFinding(FindingInvalidBloomChunk, int(i), cid,
						fmt.Sprintf("[%d, %d]", prevEnd, payloadLen),
						fmt.Sprintf("%d", end),
						"BIDX cumulative offset out of order or exceeds BDAT payload")
					bidxOK = false
					if failFast {
						return findings, nil, nil
					}
					break
				}
				prevEnd = end
			}
			if bidxOK && f.bloomSettings.Supported() {
				f.usableBloom = true
			}
		}
	}

	// Validate OIDL ordering, fanout agreement, CDAT/EDGE parent bounds, and GDA2/GDO2 bounds.
	curFanoutPos := 0
	isStandalone := numBaseGraphs == 0
	gda2OK := hasGDA2
	for i := uint32(0); i < f.numCommits; i++ {
		curDigest := f.rawCommitDigest(i)
		cid, _ := object.IDFromRawBytes(expectedFormat, curDigest)
		if i > 0 {
			prevDigest := f.rawCommitDigest(i - 1)
			if bytes.Compare(prevDigest, curDigest) >= 0 {
				prevID, _ := object.IDFromRawBytes(expectedFormat, prevDigest)
				addFinding(FindingIDOrder, int(i), cid,
					fmt.Sprintf("> %s", prevID),
					cid.String(),
					fmt.Sprintf("OIDL commit IDs not strictly increasing at position %d", i))
				if failFast {
					return findings, nil, nil
				}
			}
		}
		for curFanoutPos < int(curDigest[0]) {
			if f.fanout[curFanoutPos] != i {
				addFinding(FindingFanoutMismatch, int(i), cid,
					fmt.Sprintf("%d", i),
					fmt.Sprintf("%d", f.fanout[curFanoutPos]),
					fmt.Sprintf("OIDF fanout[%d] = %d != %d", curFanoutPos, f.fanout[curFanoutPos], i))
				if failFast {
					return findings, nil, nil
				}
			}
			curFanoutPos++
		}

		row := f.cdat[int(i)*rowWidth : (int(i)+1)*rowWidth]
		p1 := binary.BigEndian.Uint32(row[rawSize : rawSize+4])
		p2 := binary.BigEndian.Uint32(row[rawSize+4 : rawSize+8])
		wordA := binary.BigEndian.Uint32(row[rawSize+8 : rawSize+12])
		wordT := binary.BigEndian.Uint32(row[rawSize+12 : rawSize+16])
		rawTime := ((uint64(wordA) & 0x3) << 32) | uint64(wordT)

		if _, pOK, pMsg := inspectParentPositions(p1, p2, f.edge, hasEDGE && len(f.edge)%4 == 0, isStandalone, f.numCommits); !pOK {
			kind := FindingInvalidParentPosition
			if p2 != ParentNone && p2&ExtraEdgesMask != 0 {
				kind = FindingInvalidExtraEdges
			}
			addFinding(kind, int(i), cid, "", "", pMsg)
			if failFast {
				return findings, nil, nil
			}
		}

		if gda2OK {
			gword := binary.BigEndian.Uint32(f.gda2[int(i)*4 : int(i+1)*4])
			var off uint64
			if gword&generationOffsetOverflowBit != 0 {
				gidx := uint64(gword & EdgePositionMask)
				if !hasGDO2 || (gidx+1)*8 > uint64(len(f.gdo2)) {
					addFinding(FindingInvalidGenerationData, int(i), cid,
						"in-bounds GDO2 index",
						fmt.Sprintf("%d", gidx),
						"GDA2 overflow index exceeds GDO2 bounds")
					gda2OK = false
					if failFast {
						return findings, nil, nil
					}
					continue
				}
				off = binary.BigEndian.Uint64(f.gdo2[gidx*8 : (gidx+1)*8])
			} else {
				off = uint64(gword)
			}
			if rawTime > math.MaxUint64-off {
				addFinding(FindingInvalidGenerationData, int(i), cid,
					"<= MaxUint64",
					"overflow",
					"corrected committer date overflows uint64")
				gda2OK = false
				if failFast {
					return findings, nil, nil
				}
			}
		}
	}

	for curFanoutPos < oidFanoutCount {
		if f.fanout[curFanoutPos] != f.numCommits {
			addFinding(FindingFanoutMismatch, -1, object.ID{},
				fmt.Sprintf("%d", f.numCommits),
				fmt.Sprintf("%d", f.fanout[curFanoutPos]),
				fmt.Sprintf("OIDF fanout[%d] = %d != %d", curFanoutPos, f.fanout[curFanoutPos], f.numCommits))
			if failFast {
				return findings, nil, nil
			}
		}
		curFanoutPos++
	}

	f.hasGDA2 = gda2OK
	if len(findings) > 0 {
		onlyChecksum := true
		for _, fd := range findings {
			if fd.Kind != FindingChecksumMismatch {
				onlyChecksum = false
				break
			}
		}
		if onlyChecksum && !failFast {
			return findings, f, nil
		}
		return findings, nil, nil
	}
	return nil, f, nil
}

func (f *File) oidfSlice(_ []byte, present *bool) {
	*present = true
}

func (f *File) findChunkBytes(id uint32) []byte {
	for _, sp := range f.chunks {
		if sp.ID == id {
			return f.data[sp.Offset : sp.Offset+sp.Length]
		}
	}
	return nil
}

// decodeMinimalShallowBaseFile decodes only the header, chunk table spans,
// OIDF commit count (fanout[255]), OIDL/CDAT/BASE/EDGE/GDA2/GDO2 slice bounds,
// and trailer checksum bytes of an unexamined base layer during shallow chain
// verification, without hashing payload contents or checking OIDL/OIDF/BIDX/GDA2
// interior invariants.
func decodeMinimalShallowBaseFile(
	expectedFormat object.Format,
	data []byte,
	location string,
) ([]Finding, *File) {
	var findings []Finding
	addFinding := func(k FindingKind, exp, obs, detail string) {
		findings = append(findings, Finding{
			Kind:     k,
			Location: location,
			Record:   -1,
			Expected: exp,
			Observed: obs,
			Detail:   detail,
		})
	}

	if len(data) < headerSize {
		addFinding(FindingInvalidHeader, ">= 8 bytes", fmt.Sprintf("%d bytes", len(data)), "commit-graph file shorter than 8-byte header")
		return findings, nil
	}
	if sig := binary.BigEndian.Uint32(data[0:4]); sig != graphMagic {
		addFinding(FindingInvalidHeader, "CGPH", fmt.Sprintf("0x%08x", sig), "invalid commit-graph signature")
		return findings, nil
	}
	if ver := data[4]; ver != graphVersion {
		addFinding(FindingInvalidHeader, "1", fmt.Sprintf("%d", ver), fmt.Sprintf("unsupported commit-graph version %d", ver))
		return findings, nil
	}
	fileFormat, ok := object.FormatFromHashAlgorithmID(uint32(data[5]))
	if !ok {
		addFinding(FindingInvalidHeader, "1 or 2", fmt.Sprintf("%d", data[5]), fmt.Sprintf("unknown commit-graph hash version %d", data[5]))
		return findings, nil
	}
	if fileFormat != expectedFormat {
		addFinding(FindingFormatMismatch, expectedFormat.String(), fileFormat.String(),
			fmt.Sprintf("commit-graph hash format %s does not match %s", fileFormat, expectedFormat))
		return findings, nil
	}

	numChunks := int(data[6])
	numBaseGraphs := data[7]
	rawSize := expectedFormat.RawSize()
	tocBytes := uint64(numChunks+1) * tocEntrySize
	firstChunkOff := uint64(headerSize) + tocBytes
	if uint64(len(data)) < firstChunkOff+uint64(rawSize) {
		addFinding(FindingInvalidChunkTable,
			fmt.Sprintf(">= %d bytes", firstChunkOff+uint64(rawSize)),
			fmt.Sprintf("%d bytes", len(data)),
			"commit-graph file too small for declared chunk table and trailer")
		return findings, nil
	}
	if numChunks == 0 {
		addFinding(FindingInvalidChunkTable, ">= 3 chunks", "0 chunks", "commit-graph has zero chunks")
		return findings, nil
	}
	trailerOff := uint64(len(data)) - uint64(rawSize)
	claimedChecksum, _ := object.IDFromRawBytes(expectedFormat, data[trailerOff:])

	type tocRow struct {
		id  uint32
		off uint64
	}
	toc := make([]tocRow, numChunks+1)
	for i := range toc {
		pos := headerSize + i*tocEntrySize
		toc[i] = tocRow{
			id:  binary.BigEndian.Uint32(data[pos : pos+4]),
			off: binary.BigEndian.Uint64(data[pos+4 : pos+12]),
		}
	}
	if toc[0].off != firstChunkOff {
		addFinding(FindingInvalidChunkTable, fmt.Sprintf("%d", firstChunkOff), fmt.Sprintf("%d", toc[0].off),
			"first chunk does not begin immediately after chunk table")
		return findings, nil
	}
	if toc[numChunks].id != 0 || toc[numChunks].off != trailerOff {
		addFinding(FindingInvalidChunkTable,
			fmt.Sprintf("id=0 offset=%d", trailerOff),
			fmt.Sprintf("id=0x%08x offset=%d", toc[numChunks].id, toc[numChunks].off),
			"invalid terminating chunk table entry")
		return findings, nil
	}

	f := &File{
		format:        expectedFormat,
		rawSize:       rawSize,
		location:      location,
		data:          data,
		checksum:      claimedChecksum,
		numBaseGraphs: numBaseGraphs,
		chunks:        make([]ChunkSpan, 0, numChunks),
	}

	seenChunks := make(map[uint32]bool, numChunks)
	var hasOIDF, hasOIDL, hasCDAT, hasGDA2, hasGDO2, hasBASE bool
	var oidfSlice []byte
	for i := range numChunks {
		cid := toc[i].id
		start := toc[i].off
		end := toc[i+1].off
		if cid == 0 {
			addFinding(FindingInvalidChunkTable, "non-zero chunk id", "0", "zero chunk id before table terminator")
			return findings, nil
		}
		if seenChunks[cid] {
			addFinding(FindingInvalidChunkTable, "distinct chunk ids", formatChunkID(cid),
				fmt.Sprintf("duplicate chunk id %s", formatChunkID(cid)))
			return findings, nil
		}
		seenChunks[cid] = true
		if end < start || end > trailerOff {
			addFinding(FindingInvalidChunkTable,
				fmt.Sprintf("[%d, <=%d]", start, trailerOff),
				fmt.Sprintf("[%d, %d)", start, end),
				fmt.Sprintf("chunk %s has invalid span", formatChunkID(cid)))
			return findings, nil
		}
		f.chunks = append(f.chunks, ChunkSpan{ID: cid, Offset: start, Length: end - start})
		slice := data[start:end]
		switch cid {
		case ChunkOIDFanout:
			oidfSlice, hasOIDF = slice, true
		case ChunkOIDLookup:
			f.oidl, hasOIDL = slice, true
		case ChunkCommitData:
			f.cdat, hasCDAT = slice, true
		case ChunkGenerationData:
			f.gda2, hasGDA2 = slice, true
		case ChunkGenerationDataOverflow:
			f.gdo2, hasGDO2 = slice, true
		case ChunkExtraEdges:
			f.edge = slice
		case ChunkBaseGraphs:
			f.base, hasBASE = slice, true
		}
	}

	if !hasOIDF || !hasOIDL || !hasCDAT {
		addFinding(FindingMissingRequiredChunk, "OIDF, OIDL, CDAT", "", "missing required OIDF, OIDL, or CDAT chunk")
		return findings, nil
	}
	if len(oidfSlice) != oidFanoutBytes {
		addFinding(FindingInvalidChunkSize, "1024", fmt.Sprintf("%d", len(oidfSlice)), "OIDF chunk is wrong size")
		return findings, nil
	}
	for i := range oidFanoutCount {
		f.fanout[i] = binary.BigEndian.Uint32(oidfSlice[i*4 : (i+1)*4])
	}
	f.numCommits = f.fanout[oidFanoutCount-1]
	if uint64(len(f.oidl)) != uint64(f.numCommits)*uint64(rawSize) {
		addFinding(FindingInvalidChunkSize,
			fmt.Sprintf("%d", uint64(f.numCommits)*uint64(rawSize)),
			fmt.Sprintf("%d", len(f.oidl)),
			"OIDL chunk length does not match fanout commit count")
		return findings, nil
	}
	rowWidth := uint64(rawSize + 16)
	if uint64(len(f.cdat)) != uint64(f.numCommits)*rowWidth {
		addFinding(FindingInvalidChunkSize,
			fmt.Sprintf("%d", uint64(f.numCommits)*rowWidth),
			fmt.Sprintf("%d", len(f.cdat)),
			"CDAT chunk length does not match fanout commit count")
		return findings, nil
	}
	if numBaseGraphs > 0 {
		if !hasBASE {
			addFinding(FindingMissingRequiredChunk, "BASE", "absent", "missing required BASE chunk when base graph count > 0")
			return findings, nil
		}
		wantBaseLen := int(numBaseGraphs) * rawSize
		if len(f.base) != wantBaseLen {
			addFinding(FindingBaseMismatch, fmt.Sprintf("%d bytes", wantBaseLen), fmt.Sprintf("%d bytes", len(f.base)),
				"BASE chunk size does not match header base graph count")
			return findings, nil
		}
		f.baseChecksums = make([]object.ID, int(numBaseGraphs))
		for i := 0; i < int(numBaseGraphs); i++ {
			bid, _ := object.IDFromRawBytes(expectedFormat, f.base[i*rawSize:(i+1)*rawSize])
			f.baseChecksums[i] = bid
		}
	}
	if hasGDA2 && uint64(len(f.gda2)) == uint64(f.numCommits)*4 && (!hasGDO2 || len(f.gdo2)%8 == 0) {
		f.hasGDA2 = true
	}
	return nil, f
}
