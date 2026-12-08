package bitmap

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math/bits"
	"slices"
	"sync"

	"github.com/greatliontech/git-go/lib/ewah"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/delta"
	"github.com/greatliontech/git-go/object/pack"
)

const (
	// Magic is the 4-byte file signature at offset 0 of a version-1 bitmap file.
	Magic = "BITM"
	// Version1 is the supported reachability bitmap wire version.
	Version1 uint16 = 1

	// FlagFullDAG marks a bitmap covering full reachable closures in its target.
	FlagFullDAG uint16 = 0x0001
	// FlagHashCache marks presence of the N*4-byte name-hash cache section.
	FlagHashCache uint16 = 0x0004
	// FlagLookupTable marks presence of the E*16-byte commit lookup table section.
	FlagLookupTable uint16 = 0x0010
	// FlagPseudoMerges marks presence of the pseudo-merge extension section.
	FlagPseudoMerges uint16 = 0x0020

	supportedHeaderFlags = FlagFullDAG | FlagHashCache | FlagLookupTable | FlagPseudoMerges

	// EntryFlagReuse marks an ordinary entry as reusable during bitmap rewriting.
	EntryFlagReuse uint8 = 0x01

	// MaxXOROffset is the maximum backward entry offset permitted in an ordinary entry.
	MaxXOROffset = 160

	// NoXORBaseRow marks a lookup-table row whose ordinary entry has xorOffset == 0.
	NoXORBaseRow uint32 = 0xffffffff

	lookupRowBytes       = 16
	pseudoLookupRowBytes = 12
	pseudoFooterBytes    = 24
	pseudoExtFlag        = uint64(1) << 63
)

// NameHash computes the unsigned 32-bit pathname hash stored in HASH_CACHE.
func NameHash(pathname string) uint32 {
	return delta.NameHashV1(pathname)
}

// OrdinaryEntry describes one ordinary commit entry decoded from a [File].
type OrdinaryEntry struct {
	EntryIndex   uint32
	Offset       uint64
	CommitIdxPos uint32
	CommitBitPos uint32
	CommitID     object.ID
	XOROffset    uint8
	RawFlags     uint8
	Reusable     bool
	Payload      *ewah.Bitmap
}

// LookupRow describes one 16-byte row decoded from LOOKUP_TABLE.
type LookupRow struct {
	CommitIdxPos uint32
	Offset       uint64
	XORRow       uint32
}

// PseudoMergePair holds one decoded pseudo-merge commit-set and object-closure pair.
type PseudoMergePair struct {
	Index         uint32
	Offset        uint64
	CommitsOffset uint64
	ObjectsOffset uint64
	Commits       *ewah.Bitmap
	Objects       *ewah.Bitmap
}

// PseudoMergeLookupRow describes one 12-byte commit lookup entry (and resolved
// pair indices) in PSEUDO_MERGES.
type PseudoMergeLookupRow struct {
	CommitBitPos   uint32
	CommitID       object.ID
	RawOffsetWord  uint64
	Extended       bool
	ExtendedOffset uint64
	PairIndices    []uint32
}

// UndecodableRegion identifies a byte span in an inspected bitmap buffer whose
// framing or bounds failed decoding.
type UndecodableRegion struct {
	Name   string
	Offset uint64
	Length uint64
	Reason string
}

// InspectionReport holds the bounds-safe diagnostic result of [InspectBytes]
// without certifying object-store correspondence.
type InspectionReport struct {
	Signature              string
	Version                uint16
	Flags                  uint16
	DeclaredEntryCount     uint32
	TargetChecksum         object.ID
	ExpectedTargetChecksum object.ID
	AssociationValid       bool
	ClaimedChecksum        object.ID
	ComputedChecksum       object.ID
	ChecksumValid          bool

	CommitsBitmap *ewah.Bitmap
	TreesBitmap   *ewah.Bitmap
	BlobsBitmap   *ewah.Bitmap
	TagsBitmap    *ewah.Bitmap

	Entries               []OrdinaryEntry
	DecodedEntrySets      []*ewah.Bitmap
	LookupRows            []LookupRow
	PseudoMerges          []PseudoMergePair
	PseudoMergeLookupRows []PseudoMergeLookupRow
	HashCache             []uint32

	ClosureUnvalidated bool
	UndecodableRegions []UndecodableRegion
	Diagnostics        []Finding
}

// File is an immutable, checksum- and association-validated single-layer bitmap view.
type File struct {
	format         object.Format
	space          *PositionSpace
	layerIdx       int
	location       string
	data           []byte
	flags          uint16
	targetChecksum object.ID
	checksum       object.ID
	baseObjects    uint32
	localCount     uint32
	totalObjects   uint32

	commits *ewah.Bitmap
	trees   *ewah.Bitmap
	blobs   *ewah.Bitmap
	tags    *ewah.Bitmap

	entries      []OrdinaryEntry
	entryIdxByID map[object.ID]uint32

	decodedMu   sync.Mutex
	decodedSets []*ewah.Bitmap

	hasLookupTable bool
	lookupRows     []LookupRow

	hasPseudoMerges  bool
	pseudoMerges     []PseudoMergePair
	pseudoLookupRows []PseudoMergeLookupRow
	pseudoPairsByBit map[uint32][]uint32

	hasHashCache bool
	hashCache    []byte

	verifiedMu      sync.RWMutex
	verifiedReaders []object.Reader
}

var (
	_ object.Formatter = (*File)(nil)
	_ Source           = (*File)(nil)
)

// OpenFile decodes and validates a single-layer bitmap buffer against space.
func OpenFile(space *PositionSpace, data []byte) (*File, error) {
	return OpenFileAt(space, data, "")
}

// OpenFileAt decodes and validates a single-layer bitmap buffer against the tip
// layer of space, attaching location to any returned [*object.CorruptError].
func OpenFileAt(space *PositionSpace, data []byte, location string) (*File, error) {
	if space == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "bitmap.PositionSpace",
			Subject:    "bitmap.OpenFileAt",
		}
	}
	return OpenLayerFileAt(space, space.NumLayers()-1, data, location)
}

// OpenLayerFileAt decodes and validates a bitmap buffer for layerIdx in space.
func OpenLayerFileAt(space *PositionSpace, layerIdx int, data []byte, location string) (*File, error) {
	if space == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "bitmap.PositionSpace",
			Subject:    "bitmap.OpenLayerFileAt",
		}
	}
	if !space.Format().Valid() {
		return nil, &object.InvalidIDError{Format: space.Format()}
	}
	if layerIdx < 0 || layerIdx >= space.NumLayers() {
		return nil, &InvalidOptionsError{
			Option: "LayerIndex",
			Value:  fmt.Sprintf("%d", layerIdx),
			Reason: fmt.Sprintf("layer index out of range [0, %d)", space.NumLayers()),
		}
	}
	cloned := bytes.Clone(data)
	findings, f, err := decodeAndValidateLayer(space, layerIdx, cloned, location, true)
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

func decodeAndValidateLayer(
	space *PositionSpace,
	layerIdx int,
	data []byte,
	location string,
	stopOnFirst bool,
) ([]Finding, *File, error) {
	format := space.Format()
	rawSize := format.RawSize()
	layerInfo := space.Layer(layerIdx)
	if location == "" {
		location = layerInfo.Location
	}

	var findings []Finding
	addFinding := func(fd Finding) bool {
		fd.Location = location
		if fd.EntryIndex == 0 && !fd.CommitID.IsSet() && fd.Kind != FindingInvalidEntry && fd.Kind != FindingDuplicateEntry && fd.Kind != FindingInvalidXOROffset {
			fd.EntryIndex = -1
		}
		findings = append(findings, fd)
		return stopOnFirst
	}
	addEntryFinding := func(idx int, off uint64, cid object.ID, kind FindingKind, exp, obs, detail string) bool {
		findings = append(findings, Finding{
			Kind:       kind,
			Location:   location,
			Offset:     off,
			HasOffset:  true,
			EntryIndex: idx,
			CommitID:   cid,
			Expected:   exp,
			Observed:   obs,
			Detail:     detail,
		})
		return stopOnFirst
	}

	headerEnd := 12 + rawSize
	minLen := headerEnd + rawSize
	if len(data) < minLen {
		addFinding(Finding{
			Kind:       FindingInvalidHeader,
			Offset:     0,
			HasOffset:  true,
			EntryIndex: -1,
			Expected:   fmt.Sprintf(">= %d bytes", minLen),
			Observed:   fmt.Sprintf("%d bytes", len(data)),
			Detail:     fmt.Sprintf("bitmap file too short (%d < %d)", len(data), minLen),
		})
		return findings, nil, nil
	}

	trailerStart := len(data) - rawSize
	claimedSum, _ := object.IDFromRawBytes(format, data[trailerStart:])
	computedSum, err := pack.ComputeRawStreamDigest(format, data[:trailerStart])
	if err != nil {
		return nil, nil, err
	}
	if claimedSum != computedSum {
		if addFinding(Finding{
			Kind:       FindingChecksumMismatch,
			Offset:     uint64(trailerStart),
			HasOffset:  true,
			EntryIndex: -1,
			Expected:   claimedSum.String(),
			Observed:   computedSum.String(),
			Detail:     "bitmap trailer checksum mismatch",
		}) {
			return findings, nil, nil
		}
	}

	sig := string(data[0:4])
	if sig != Magic {
		if addFinding(Finding{
			Kind:       FindingInvalidHeader,
			Offset:     0,
			HasOffset:  true,
			EntryIndex: -1,
			Expected:   Magic,
			Observed:   fmt.Sprintf("%q", sig),
			Detail:     "invalid bitmap magic signature",
		}) {
			return findings, nil, nil
		}
	}

	version := binary.BigEndian.Uint16(data[4:6])
	if version != Version1 {
		if addFinding(Finding{
			Kind:       FindingInvalidHeader,
			Offset:     4,
			HasOffset:  true,
			EntryIndex: -1,
			Expected:   "1",
			Observed:   fmt.Sprintf("%d", version),
			Detail:     fmt.Sprintf("unsupported bitmap version %d", version),
		}) {
			return findings, nil, nil
		}
	}

	flags := binary.BigEndian.Uint16(data[6:8])
	if (flags & FlagFullDAG) == 0 {
		if addFinding(Finding{
			Kind:       FindingMissingFullDAG,
			Offset:     6,
			HasOffset:  true,
			EntryIndex: -1,
			Expected:   fmt.Sprintf("0x%04x set", FlagFullDAG),
			Observed:   fmt.Sprintf("0x%04x", flags),
			Detail:     "bitmap header flags missing required FULL_DAG (0x0001)",
		}) {
			return findings, nil, nil
		}
	}
	if unknown := flags &^ supportedHeaderFlags; unknown != 0 {
		if addFinding(Finding{
			Kind:       FindingUnsupportedFlags,
			Offset:     6,
			HasOffset:  true,
			EntryIndex: -1,
			Expected:   fmt.Sprintf("subset of 0x%04x", supportedHeaderFlags),
			Observed:   fmt.Sprintf("0x%04x", flags),
			Detail:     fmt.Sprintf("bitmap header carries unsupported option flags 0x%04x", unknown),
		}) {
			return findings, nil, nil
		}
	}

	entryCount := binary.BigEndian.Uint32(data[8:12])
	targetSum, _ := object.IDFromRawBytes(format, data[12:headerEnd])
	if targetSum != layerInfo.TargetChecksum {
		if addFinding(Finding{
			Kind:       FindingAssociationMismatch,
			Offset:     12,
			HasOffset:  true,
			EntryIndex: -1,
			Expected:   layerInfo.TargetChecksum.String(),
			Observed:   targetSum.String(),
			Detail:     "bitmap header checksum does not match target pack or MIDX checksum",
		}) {
			return findings, nil, nil
		}
	}

	baseObjects := layerInfo.BaseObjects
	localCount := layerInfo.LocalCount
	totalObjects := layerInfo.TotalThroughLayer

	// Carve trailing optional sections from trailerStart backward.
	indexEnd := uint64(trailerStart)
	minBodyStart := uint64(headerEnd)

	var (
		hasHashCache bool
		hashCacheRaw []byte

		hasLookup bool
		lookupOff uint64
		lookupRaw []byte

		hasPseudo bool
		pseudoOff uint64
		pseudoRaw []byte
	)

	if (flags & FlagHashCache) != 0 {
		hcBytes := uint64(localCount) * 4
		if hcBytes > indexEnd-minBodyStart {
			addFinding(Finding{
				Kind:       FindingInvalidSectionBounds,
				Offset:     uint64(headerEnd),
				HasOffset:  true,
				EntryIndex: -1,
				Expected:   fmt.Sprintf(">= %d bytes for HASH_CACHE", hcBytes),
				Observed:   fmt.Sprintf("%d bytes available", indexEnd-minBodyStart),
				Detail:     "bitmap file too short to fit HASH_CACHE section",
			})
			return findings, nil, nil
		}
		hasHashCache = true
		hashCacheRaw = data[indexEnd-hcBytes : indexEnd]
		indexEnd -= hcBytes
	}

	if (flags & FlagLookupTable) != 0 {
		ltBytes := uint64(entryCount) * lookupRowBytes
		if ltBytes > indexEnd-minBodyStart {
			addFinding(Finding{
				Kind:       FindingInvalidSectionBounds,
				Offset:     uint64(headerEnd),
				HasOffset:  true,
				EntryIndex: -1,
				Expected:   fmt.Sprintf(">= %d bytes for LOOKUP_TABLE", ltBytes),
				Observed:   fmt.Sprintf("%d bytes available", indexEnd-minBodyStart),
				Detail:     "bitmap file too short to fit LOOKUP_TABLE section",
			})
			return findings, nil, nil
		}
		hasLookup = true
		lookupOff = indexEnd - ltBytes
		lookupRaw = data[lookupOff:indexEnd]
		indexEnd = lookupOff
	}

	if (flags & FlagPseudoMerges) != 0 {
		if pseudoFooterBytes > indexEnd-minBodyStart {
			addFinding(Finding{
				Kind:       FindingInvalidPseudoMerge,
				Offset:     uint64(headerEnd),
				HasOffset:  true,
				EntryIndex: -1,
				Detail:     "bitmap file too short to fit 24-byte PSEUDO_MERGES footer",
			})
			return findings, nil, nil
		}
		pmTableSize := binary.BigEndian.Uint64(data[indexEnd-8 : indexEnd])
		if pmTableSize < pseudoFooterBytes || pmTableSize > indexEnd-minBodyStart {
			addFinding(Finding{
				Kind:       FindingInvalidPseudoMerge,
				Offset:     indexEnd - 8,
				HasOffset:  true,
				EntryIndex: -1,
				Expected:   fmt.Sprintf("in [%d, %d]", pseudoFooterBytes, indexEnd-minBodyStart),
				Observed:   fmt.Sprintf("%d", pmTableSize),
				Detail:     fmt.Sprintf("invalid PSEUDO_MERGES section size %d", pmTableSize),
			})
			return findings, nil, nil
		}
		hasPseudo = true
		pseudoOff = indexEnd - pmTableSize
		pseudoRaw = data[pseudoOff:indexEnd]
		indexEnd = pseudoOff
	}

	// Decode 4 type EWAHs in exact order: commits, trees, blobs, tags.
	pos := uint64(headerEnd)
	ewahOpts := ewah.DecodeOptions{
		MaxBits: opt.Of(uint64(totalObjects)),
	}
	typeNames := [4]string{"commits", "trees", "blobs", "tags"}
	var typeBMs [4]*ewah.Bitmap
	for tIdx := range 4 {
		bm, consumed, dErr := ewah.DecodeBounded(data[pos:indexEnd], ewahOpts)
		if dErr != nil {
			addFinding(Finding{
				Kind:       FindingCorruptEWAH,
				Offset:     pos,
				HasOffset:  true,
				EntryIndex: -1,
				Detail:     fmt.Sprintf("corrupt %s type EWAH: %v", typeNames[tIdx], dErr),
			})
			return findings, nil, nil
		}
		typeBMs[tIdx] = bm
		pos += uint64(consumed)
	}

	commitsBM, treesBM, blobsBM, tagsBM := typeBMs[0], typeBMs[1], typeBMs[2], typeBMs[3]

	// Validate type-bitmap partition across [baseObjects, totalObjects).
	if pFind := checkLayerTypePartition(commitsBM, treesBM, blobsBM, tagsBM, baseObjects, totalObjects); len(pFind) > 0 {
		for _, fd := range pFind {
			if addFinding(fd) {
				return findings, nil, nil
			}
		}
	}

	// Decode E ordinary commit entries.
	initCap := int(min(uint64(entryCount), uint64(indexEnd-pos)/18))
	entries := make([]OrdinaryEntry, 0, initCap)
	entryIdxByCommitPos := make(map[uint32]uint32, initCap)
	entryIdxByID := make(map[object.ID]uint32, initCap)

	for i := uint32(0); i < entryCount; i++ {
		if indexEnd-pos < 6 {
			addEntryFinding(int(i), pos, object.ID{}, FindingInvalidEntry, ">= 6-byte entry header", fmt.Sprintf("%d bytes", indexEnd-pos), fmt.Sprintf("truncated header for ordinary entry %d", i))
			return findings, nil, nil
		}
		entOff := pos
		commitIdxPos := binary.BigEndian.Uint32(data[pos : pos+4])
		xorOff := data[pos+4]
		rawFlags := data[pos+5]
		pos += 6

		cid, hasID := space.IDAtIndex(commitIdxPos)
		bitPos, hasBit := space.BitPositionForIndex(commitIdxPos)

		if !hasID || !hasBit || commitIdxPos >= totalObjects {
			if addEntryFinding(int(i), entOff, object.ID{}, FindingInvalidEntry, fmt.Sprintf("< %d", totalObjects), fmt.Sprintf("%d", commitIdxPos), fmt.Sprintf("ordinary entry %d commit index position %d out of range", i, commitIdxPos)) {
				return findings, nil, nil
			}
		} else {
			if prevIdx, dup := entryIdxByCommitPos[commitIdxPos]; dup {
				if addEntryFinding(int(i), entOff, cid, FindingDuplicateEntry, "unique commit index position", fmt.Sprintf("duplicate of entry %d (pos %d)", prevIdx, commitIdxPos), fmt.Sprintf("duplicate commit index position %d for %s", commitIdxPos, cid)) {
					return findings, nil, nil
				}
			} else {
				entryIdxByCommitPos[commitIdxPos] = i
				entryIdxByID[cid] = i
			}
			if bitPos >= baseObjects && !commitsBM.Get(uint64(bitPos)) {
				if addEntryFinding(int(i), entOff, cid, FindingInvalidEntry, "bit set in commits type bitmap", fmt.Sprintf("bit %d not in commits bitmap", bitPos), fmt.Sprintf("ordinary entry %d (%s) does not name a commit in type bitmap", i, cid)) {
					return findings, nil, nil
				}
			}
		}

		maxAllowedXOR := min(i, uint32(MaxXOROffset))
		if uint32(xorOff) > maxAllowedXOR {
			if addEntryFinding(int(i), entOff+4, cid, FindingInvalidXOROffset, fmt.Sprintf("<= %d", maxAllowedXOR), fmt.Sprintf("%d", xorOff), fmt.Sprintf("ordinary entry %d XOR offset %d exceeds max %d", i, xorOff, maxAllowedXOR)) {
				return findings, nil, nil
			}
		}

		payloadBM, consumed, dErr := ewah.DecodeBounded(data[pos:indexEnd], ewahOpts)
		if dErr != nil {
			addEntryFinding(int(i), pos, cid, FindingCorruptEWAH, "valid EWAH bitmap", dErr.Error(), fmt.Sprintf("corrupt EWAH payload in ordinary entry %d: %v", i, dErr))
			return findings, nil, nil
		}
		pos += uint64(consumed)

		entries = append(entries, OrdinaryEntry{
			EntryIndex:   i,
			Offset:       entOff,
			CommitIdxPos: commitIdxPos,
			CommitBitPos: bitPos,
			CommitID:     cid,
			XOROffset:    xorOff,
			RawFlags:     rawFlags,
			Reusable:     (rawFlags & EntryFlagReuse) != 0,
			Payload:      payloadBM,
		})
	}

	if pos != indexEnd {
		if addFinding(Finding{
			Kind:       FindingInvalidSectionBounds,
			Offset:     pos,
			HasOffset:  true,
			EntryIndex: -1,
			Expected:   fmt.Sprintf("end of ordinary entries at %d", indexEnd),
			Observed:   fmt.Sprintf("stopped at %d", pos),
			Detail:     fmt.Sprintf("%d unparsed trailing bytes after ordinary entries", indexEnd-pos),
		}) {
			return findings, nil, nil
		}
	}

	// Validate PSEUDO_MERGES section if present.
	var (
		pseudoMerges     []PseudoMergePair
		pseudoLookupRows []PseudoMergeLookupRow
		pseudoPairsByBit map[uint32][]uint32
	)
	if hasPseudo {
		pmPairs, pmLookup, pmMap, pmFindings := decodeAndValidatePseudoMerges(
			data,
			pseudoOff,
			uint64(len(pseudoRaw)),
			ewahOpts,
			space,
			baseObjects,
			commitsBM,
			stopOnFirst,
		)
		for _, fd := range pmFindings {
			if addFinding(fd) {
				return findings, nil, nil
			}
		}
		pseudoMerges = pmPairs
		pseudoLookupRows = pmLookup
		pseudoPairsByBit = pmMap
	}

	// Validate LOOKUP_TABLE section if present.
	var lookupRows []LookupRow
	if hasLookup {
		ltRows, ltFindings := decodeAndValidateLookupTable(
			lookupRaw,
			lookupOff,
			entries,
			entryIdxByCommitPos,
			stopOnFirst,
		)
		for _, fd := range ltFindings {
			if addFinding(fd) {
				return findings, nil, nil
			}
		}
		lookupRows = ltRows
	}

	f := &File{
		format:           format,
		space:            space,
		layerIdx:         layerIdx,
		location:         location,
		data:             data,
		flags:            flags,
		targetChecksum:   targetSum,
		checksum:         claimedSum,
		baseObjects:      baseObjects,
		localCount:       localCount,
		totalObjects:     totalObjects,
		commits:          commitsBM,
		trees:            treesBM,
		blobs:            blobsBM,
		tags:             tagsBM,
		entries:          entries,
		entryIdxByID:     entryIdxByID,
		decodedSets:      make([]*ewah.Bitmap, len(entries)),
		hasLookupTable:   hasLookup,
		lookupRows:       lookupRows,
		hasPseudoMerges:  hasPseudo,
		pseudoMerges:     pseudoMerges,
		pseudoLookupRows: pseudoLookupRows,
		pseudoPairsByBit: pseudoPairsByBit,
		hasHashCache:     hasHashCache,
		hashCache:        hashCacheRaw,
	}
	return findings, f, nil
}

func checkLayerTypePartition(commitsBM, treesBM, blobsBM, tagsBM *ewah.Bitmap, baseObjects, totalObjects uint32) []Finding {
	var out []Finding
	numWords := (uint64(totalObjects) + ewah.BitsInWord - 1) / ewah.BitsInWord
	maxWords := max(
		numWords,
		(uint64(commitsBM.BitSize())+ewah.BitsInWord-1)/ewah.BitsInWord,
		(uint64(treesBM.BitSize())+ewah.BitsInWord-1)/ewah.BitsInWord,
		(uint64(blobsBM.BitSize())+ewah.BitsInWord-1)/ewah.BitsInWord,
		(uint64(tagsBM.BitSize())+ewah.BitsInWord-1)/ewah.BitsInWord,
	)

	itC := commitsBM.NewWordIterator()
	itT := treesBM.NewWordIterator()
	itB := blobsBM.NewWordIterator()
	itG := tagsBM.NewWordIterator()

	for wIdx := uint64(0); wIdx < maxWords; wIdx++ {
		wC, _ := itC.Next()
		wT, _ := itT.Next()
		wB, _ := itB.Next()
		wG, _ := itG.Next()

		overlap := (wC & wT) | (wC & wB) | (wC & wG) | (wT & wB) | (wT & wG) | (wB & wG)
		if overlap != 0 {
			bit := wIdx*ewah.BitsInWord + uint64(bits.TrailingZeros64(overlap))
			out = append(out, Finding{
				Kind:       FindingTypePartition,
				EntryIndex: -1,
				Expected:   "at most one type bitmap set per bit",
				Observed:   fmt.Sprintf("multiple type bitmaps set at bit %d", bit),
				Detail:     fmt.Sprintf("object bit %d appears in multiple type bitmaps", bit),
			})
			return out
		}

		wordStart := wIdx * ewah.BitsInWord
		wordEnd := wordStart + ewah.BitsInWord
		lo := max(wordStart, uint64(baseObjects))
		hi := min(wordEnd, uint64(totalObjects))
		var wantMask uint64
		if lo < hi {
			width := hi - lo
			shift := lo - wordStart
			if width == 64 {
				wantMask = ^uint64(0)
			} else {
				wantMask = ((uint64(1) << width) - 1) << shift
			}
		}

		union := wC | wT | wB | wG
		if union != wantMask {
			diff := union ^ wantMask
			bit := wordStart + uint64(bits.TrailingZeros64(diff))
			if bit < uint64(baseObjects) || bit >= uint64(totalObjects) {
				out = append(out, Finding{
					Kind:       FindingTypePartition,
					EntryIndex: -1,
					Expected:   fmt.Sprintf("set bits restricted to [%d, %d)", baseObjects, totalObjects),
					Observed:   fmt.Sprintf("set bit %d outside layer range", bit),
					Detail:     fmt.Sprintf("type bitmap sets bit %d outside layer range [%d, %d)", bit, baseObjects, totalObjects),
				})
			} else {
				out = append(out, Finding{
					Kind:       FindingTypePartition,
					EntryIndex: -1,
					Expected:   fmt.Sprintf("every bit in [%d, %d) assigned to a type", baseObjects, totalObjects),
					Observed:   fmt.Sprintf("bit %d unassigned", bit),
					Detail:     fmt.Sprintf("object bit %d is missing from all four type bitmaps", bit),
				})
			}
			return out
		}
	}
	return out
}

func decodeAndValidateLookupTable(
	lookupRaw []byte,
	lookupOff uint64,
	entries []OrdinaryEntry,
	entryIdxByCommitPos map[uint32]uint32,
	stopOnFirst bool,
) ([]LookupRow, []Finding) {
	count := uint32(len(lookupRaw) / lookupRowBytes)
	rows := make([]LookupRow, count)
	var findings []Finding

	for i := uint32(0); i < count; i++ {
		off := int(i) * lookupRowBytes
		rows[i] = LookupRow{
			CommitIdxPos: binary.BigEndian.Uint32(lookupRaw[off : off+4]),
			Offset:       binary.BigEndian.Uint64(lookupRaw[off+4 : off+12]),
			XORRow:       binary.BigEndian.Uint32(lookupRaw[off+12 : off+16]),
		}
	}

	// 1. Check strict commitIdxPos ordering and 1:1 entry correspondence.
	for i := uint32(0); i < count; i++ {
		rowOff := lookupOff + uint64(i)*lookupRowBytes
		r := rows[i]
		if i > 0 && r.CommitIdxPos <= rows[i-1].CommitIdxPos {
			findings = append(findings, Finding{
				Kind:       FindingInvalidLookupTable,
				Offset:     rowOff,
				HasOffset:  true,
				EntryIndex: int(i),
				Expected:   fmt.Sprintf("commit position > %d", rows[i-1].CommitIdxPos),
				Observed:   fmt.Sprintf("%d", r.CommitIdxPos),
				Detail:     fmt.Sprintf("LOOKUP_TABLE row %d is not strictly sorted by commit position", i),
			})
			if stopOnFirst {
				return nil, findings
			}
		}
		if r.XORRow != NoXORBaseRow && r.XORRow >= count {
			findings = append(findings, Finding{
				Kind:       FindingInvalidLookupTable,
				Offset:     rowOff + 12,
				HasOffset:  true,
				EntryIndex: int(i),
				Expected:   fmt.Sprintf("< %d or 0xffffffff", count),
				Observed:   fmt.Sprintf("%d", r.XORRow),
				Detail:     fmt.Sprintf("LOOKUP_TABLE row %d XOR base row %d out of range", i, r.XORRow),
			})
			if stopOnFirst {
				return nil, findings
			}
		}

		entIdx, ok := entryIdxByCommitPos[r.CommitIdxPos]
		if !ok || int(entIdx) >= len(entries) {
			findings = append(findings, Finding{
				Kind:       FindingInvalidLookupTable,
				Offset:     rowOff,
				HasOffset:  true,
				EntryIndex: int(i),
				Expected:   "commit position of an ordinary entry",
				Observed:   fmt.Sprintf("%d", r.CommitIdxPos),
				Detail:     fmt.Sprintf("LOOKUP_TABLE row %d references unknown commit position %d", i, r.CommitIdxPos),
			})
			if stopOnFirst {
				return nil, findings
			}
			continue
		}
		ent := entries[entIdx]
		if r.Offset != ent.Offset {
			findings = append(findings, Finding{
				Kind:       FindingInvalidLookupTable,
				Offset:     rowOff + 4,
				HasOffset:  true,
				EntryIndex: int(entIdx),
				CommitID:   ent.CommitID,
				Expected:   fmt.Sprintf("%d", ent.Offset),
				Observed:   fmt.Sprintf("%d", r.Offset),
				Detail:     fmt.Sprintf("LOOKUP_TABLE row %d offset %d does not match ordinary entry offset %d", i, r.Offset, ent.Offset),
			})
			if stopOnFirst {
				return nil, findings
			}
		}
	}

	// 2. Check for cycles in lookup-table XOR chains independently of entry order.
	state := make([]uint8, count) // 0=unvisited, 1=visiting, 2=visited
	for i := uint32(0); i < count; i++ {
		if state[i] == 2 {
			continue
		}
		cur := i
		for cur != NoXORBaseRow && cur < count {
			if state[cur] == 1 {
				findings = append(findings, Finding{
					Kind:       FindingInvalidLookupTable,
					Offset:     lookupOff + uint64(i)*lookupRowBytes + 12,
					HasOffset:  true,
					EntryIndex: int(i),
					Detail:     fmt.Sprintf("cycle detected in LOOKUP_TABLE XOR dependency chain starting at row %d", i),
				})
				if stopOnFirst {
					return nil, findings
				}
				break
			}
			if state[cur] == 2 {
				break
			}
			state[cur] = 1
			cur = rows[cur].XORRow
		}
		cur = i
		for cur != NoXORBaseRow && cur < count && state[cur] == 1 {
			state[cur] = 2
			cur = rows[cur].XORRow
		}
	}

	// 3. Check exact XOR dependency match against ordinary entries.
	for i := uint32(0); i < count; i++ {
		r := rows[i]
		entIdx, ok := entryIdxByCommitPos[r.CommitIdxPos]
		if !ok || int(entIdx) >= len(entries) {
			continue
		}
		ent := entries[entIdx]
		rowOff := lookupOff + uint64(i)*lookupRowBytes + 12
		if ent.XOROffset == 0 {
			if r.XORRow != NoXORBaseRow {
				findings = append(findings, Finding{
					Kind:       FindingInvalidLookupTable,
					Offset:     rowOff,
					HasOffset:  true,
					EntryIndex: int(entIdx),
					CommitID:   ent.CommitID,
					Expected:   "0xffffffff",
					Observed:   fmt.Sprintf("%d", r.XORRow),
					Detail:     fmt.Sprintf("LOOKUP_TABLE row %d has XORRow %d for standalone entry %d", i, r.XORRow, entIdx),
				})
				if stopOnFirst {
					return nil, findings
				}
			}
		} else if uint32(ent.XOROffset) <= entIdx {
			wantBaseEnt := entries[entIdx-uint32(ent.XOROffset)]
			if r.XORRow >= count || rows[r.XORRow].CommitIdxPos != wantBaseEnt.CommitIdxPos {
				findings = append(findings, Finding{
					Kind:       FindingInvalidLookupTable,
					Offset:     rowOff,
					HasOffset:  true,
					EntryIndex: int(entIdx),
					CommitID:   ent.CommitID,
					Expected:   fmt.Sprintf("row for commit position %d", wantBaseEnt.CommitIdxPos),
					Observed:   fmt.Sprintf("row %d", r.XORRow),
					Detail:     fmt.Sprintf("LOOKUP_TABLE row %d XOR base disagrees with entry %d XOR offset %d", i, entIdx, ent.XOROffset),
				})
				if stopOnFirst {
					return nil, findings
				}
			}
		}
	}

	return rows, findings
}

func decodeAndValidatePseudoMerges(
	fileData []byte,
	secStart uint64,
	tableSize uint64,
	ewahOpts ewah.DecodeOptions,
	space *PositionSpace,
	baseObjects uint32,
	commitsBM *ewah.Bitmap,
	stopOnFirst bool,
) ([]PseudoMergePair, []PseudoMergeLookupRow, map[uint32][]uint32, []Finding) {
	var findings []Finding
	secEnd := secStart + tableSize
	footerOff := secEnd - pseudoFooterBytes

	numMerges := binary.BigEndian.Uint32(fileData[footerOff : footerOff+4])
	numCommits := binary.BigEndian.Uint32(fileData[footerOff+4 : footerOff+8])
	lookupRelOff := binary.BigEndian.Uint64(fileData[footerOff+8 : footerOff+16])

	pairDirBytes := uint64(numMerges) * 8
	if pseudoFooterBytes+pairDirBytes > tableSize {
		findings = append(findings, Finding{
			Kind:       FindingInvalidPseudoMerge,
			Offset:     footerOff,
			HasOffset:  true,
			EntryIndex: -1,
			Detail:     fmt.Sprintf("PSEUDO_MERGES pair offset directory (%d pairs) exceeds section size %d", numMerges, tableSize),
		})
		return nil, nil, nil, findings
	}
	pairDirStart := footerOff - pairDirBytes

	if lookupRelOff > pairDirStart-secStart {
		findings = append(findings, Finding{
			Kind:       FindingInvalidPseudoMerge,
			Offset:     footerOff + 8,
			HasOffset:  true,
			EntryIndex: -1,
			Detail:     fmt.Sprintf("PSEUDO_MERGES lookup offset %d exceeds pair directory start", lookupRelOff),
		})
		return nil, nil, nil, findings
	}
	lookupAbsStart := secStart + lookupRelOff
	lookupBytes := uint64(numCommits) * pseudoLookupRowBytes
	if lookupBytes > pairDirStart-lookupAbsStart {
		findings = append(findings, Finding{
			Kind:       FindingInvalidPseudoMerge,
			Offset:     lookupAbsStart,
			HasOffset:  true,
			EntryIndex: -1,
			Detail:     fmt.Sprintf("PSEUDO_MERGES commit lookup table (%d rows) exceeds section bounds", numCommits),
		})
		return nil, nil, nil, findings
	}
	extAbsStart := lookupAbsStart + lookupBytes

	// Decode P EWAH pairs and verify footer pair offsets.
	pairs := make([]PseudoMergePair, 0, numMerges)
	pairIdxByAbsOff := make(map[uint64]uint32, numMerges)
	expectedPairsByBit := make(map[uint32][]uint32)

	curAbs := secStart
	for p := uint32(0); p < numMerges; p++ {
		dirEntryOff := pairDirStart + uint64(p)*8
		recordedAbs := binary.BigEndian.Uint64(fileData[dirEntryOff : dirEntryOff+8])
		if recordedAbs != curAbs {
			findings = append(findings, Finding{
				Kind:       FindingInvalidPseudoMerge,
				Offset:     dirEntryOff,
				HasOffset:  true,
				EntryIndex: int(p),
				Expected:   fmt.Sprintf("%d", curAbs),
				Observed:   fmt.Sprintf("%d", recordedAbs),
				Detail:     fmt.Sprintf("PSEUDO_MERGES pair %d offset %d does not match actual pair start %d", p, recordedAbs, curAbs),
			})
			if stopOnFirst {
				return nil, nil, nil, findings
			}
		}

		cOff := curAbs
		cBM, cConsumed, cErr := ewah.DecodeBounded(fileData[curAbs:lookupAbsStart], ewahOpts)
		if cErr != nil {
			findings = append(findings, Finding{
				Kind:       FindingInvalidPseudoMerge,
				Offset:     curAbs,
				HasOffset:  true,
				EntryIndex: int(p),
				Detail:     fmt.Sprintf("corrupt commits EWAH in pseudo-merge %d: %v", p, cErr),
			})
			return nil, nil, nil, findings
		}
		curAbs += uint64(cConsumed)

		oOff := curAbs
		oBM, oConsumed, oErr := ewah.DecodeBounded(fileData[curAbs:lookupAbsStart], ewahOpts)
		if oErr != nil {
			findings = append(findings, Finding{
				Kind:       FindingInvalidPseudoMerge,
				Offset:     curAbs,
				HasOffset:  true,
				EntryIndex: int(p),
				Detail:     fmt.Sprintf("corrupt objects EWAH in pseudo-merge %d: %v", p, oErr),
			})
			return nil, nil, nil, findings
		}
		curAbs += uint64(oConsumed)

		memberCount := 0
		badCommitBit := false
		cBM.EachBit(func(bit uint64) bool {
			memberCount++
			if bit >= uint64(baseObjects) && commitsBM != nil && !commitsBM.Get(bit) {
				badCommitBit = true
				findings = append(findings, Finding{
					Kind:       FindingInvalidPseudoMerge,
					Offset:     cOff,
					HasOffset:  true,
					EntryIndex: int(p),
					Detail:     fmt.Sprintf("pseudo-merge %d commit bitmap sets non-commit bit %d", p, bit),
				})
				if stopOnFirst {
					return false
				}
			}
			expectedPairsByBit[uint32(bit)] = append(expectedPairsByBit[uint32(bit)], p)
			return true
		})
		if badCommitBit && stopOnFirst {
			return nil, nil, nil, findings
		}
		if memberCount == 0 {
			findings = append(findings, Finding{
				Kind:       FindingInvalidPseudoMerge,
				Offset:     cOff,
				HasOffset:  true,
				EntryIndex: int(p),
				Detail:     fmt.Sprintf("pseudo-merge %d has empty member-commit set", p),
			})
			if stopOnFirst {
				return nil, nil, nil, findings
			}
		}

		pairIdxByAbsOff[cOff] = p
		pairs = append(pairs, PseudoMergePair{
			Index:         p,
			Offset:        cOff,
			CommitsOffset: cOff,
			ObjectsOffset: oOff,
			Commits:       cBM,
			Objects:       oBM,
		})
	}

	if curAbs != lookupAbsStart {
		findings = append(findings, Finding{
			Kind:       FindingInvalidPseudoMerge,
			Offset:     curAbs,
			HasOffset:  true,
			EntryIndex: -1,
			Expected:   fmt.Sprintf("%d", lookupAbsStart),
			Observed:   fmt.Sprintf("%d", curAbs),
			Detail:     "PSEUDO_MERGES pairs do not end cleanly at commit lookup table start",
		})
		if stopOnFirst {
			return nil, nil, nil, findings
		}
	}

	// Decode M 12-byte lookup rows and extended rows.
	lookupRows := make([]PseudoMergeLookupRow, 0, numCommits)
	observedPairsByBit := make(map[uint32][]uint32, numCommits)

	for m := uint32(0); m < numCommits; m++ {
		rowAbs := lookupAbsStart + uint64(m)*pseudoLookupRowBytes
		bitPos := binary.BigEndian.Uint32(fileData[rowAbs : rowAbs+4])
		offWord := binary.BigEndian.Uint64(fileData[rowAbs+4 : rowAbs+12])

		if m > 0 && len(lookupRows) > 0 && bitPos <= lookupRows[len(lookupRows)-1].CommitBitPos {
			findings = append(findings, Finding{
				Kind:       FindingInvalidPseudoMerge,
				Offset:     rowAbs,
				HasOffset:  true,
				EntryIndex: int(m),
				Detail:     fmt.Sprintf("PSEUDO_MERGES lookup row %d is not strictly sorted by commit bit position", m),
			})
			if stopOnFirst {
				return nil, nil, nil, findings
			}
		}
		var cid object.ID
		if space != nil {
			cid, _ = space.IDAtBit(bitPos)
		}
		if bitPos >= baseObjects && commitsBM != nil && !commitsBM.Get(uint64(bitPos)) {
			findings = append(findings, Finding{
				Kind:       FindingInvalidPseudoMerge,
				Offset:     rowAbs,
				HasOffset:  true,
				EntryIndex: int(m),
				CommitID:   cid,
				Detail:     fmt.Sprintf("PSEUDO_MERGES lookup row %d bit %d is not a commit", m, bitPos),
			})
			if stopOnFirst {
				return nil, nil, nil, findings
			}
		}

		row := PseudoMergeLookupRow{
			CommitBitPos:  bitPos,
			CommitID:      cid,
			RawOffsetWord: offWord,
		}
		if (offWord & pseudoExtFlag) == 0 {
			pIdx, ok := pairIdxByAbsOff[offWord]
			if !ok {
				findings = append(findings, Finding{
					Kind:       FindingInvalidPseudoMerge,
					Offset:     rowAbs + 4,
					HasOffset:  true,
					EntryIndex: int(m),
					CommitID:   cid,
					Detail:     fmt.Sprintf("PSEUDO_MERGES lookup row %d references invalid pair offset %d", m, offWord),
				})
				if stopOnFirst {
					return nil, nil, nil, findings
				}
			} else {
				row.PairIndices = []uint32{pIdx}
			}
		} else {
			row.Extended = true
			extAbs := offWord &^ pseudoExtFlag
			row.ExtendedOffset = extAbs
			if extAbs < extAbsStart || extAbs+4 > pairDirStart {
				findings = append(findings, Finding{
					Kind:       FindingInvalidPseudoMerge,
					Offset:     rowAbs + 4,
					HasOffset:  true,
					EntryIndex: int(m),
					CommitID:   cid,
					Detail:     fmt.Sprintf("PSEUDO_MERGES extended offset %d out of bounds [%d, %d)", extAbs, extAbsStart, pairDirStart),
				})
				if stopOnFirst {
					return nil, nil, nil, findings
				}
			} else {
				extNr := binary.BigEndian.Uint32(fileData[extAbs : extAbs+4])
				extBytes := 4 + uint64(extNr)*8
				if extNr == 0 || extBytes > pairDirStart-extAbs {
					findings = append(findings, Finding{
						Kind:       FindingInvalidPseudoMerge,
						Offset:     extAbs,
						HasOffset:  true,
						EntryIndex: int(m),
						CommitID:   cid,
						Detail:     fmt.Sprintf("PSEUDO_MERGES extended row at %d has invalid count %d", extAbs, extNr),
					})
					if stopOnFirst {
						return nil, nil, nil, findings
					}
				} else {
					pIndices := make([]uint32, 0, extNr)
					for k := uint32(0); k < extNr; k++ {
						pOffPos := extAbs + 4 + uint64(k)*8
						pairAbs := binary.BigEndian.Uint64(fileData[pOffPos : pOffPos+8])
						pIdx, ok := pairIdxByAbsOff[pairAbs]
						if !ok {
							findings = append(findings, Finding{
								Kind:       FindingInvalidPseudoMerge,
								Offset:     pOffPos,
								HasOffset:  true,
								EntryIndex: int(m),
								CommitID:   cid,
								Detail:     fmt.Sprintf("PSEUDO_MERGES extended row at %d references invalid pair offset %d", extAbs, pairAbs),
							})
							if stopOnFirst {
								return nil, nil, nil, findings
							}
							continue
						}
						pIndices = append(pIndices, pIdx)
					}
					row.PairIndices = pIndices
				}
			}
		}
		observedPairsByBit[bitPos] = row.PairIndices
		lookupRows = append(lookupRows, row)
	}

	// Verify bidirectional consistency between pair commit sets and lookup rows.
	dedupPairsByBit := make(map[uint32][]uint32, len(observedPairsByBit))
	for bitPos, gotPairs := range observedPairsByBit {
		gotSorted := slices.Clone(gotPairs)
		slices.Sort(gotSorted)
		gotSorted = slices.Compact(gotSorted)
		dedupPairsByBit[bitPos] = gotSorted
	}
	if len(expectedPairsByBit) != len(dedupPairsByBit) {
		findings = append(findings, Finding{
			Kind:       FindingInvalidPseudoMerge,
			Offset:     lookupAbsStart,
			HasOffset:  true,
			EntryIndex: -1,
			Expected:   fmt.Sprintf("%d distinct member commits", len(expectedPairsByBit)),
			Observed:   fmt.Sprintf("%d lookup rows", len(dedupPairsByBit)),
			Detail:     "PSEUDO_MERGES lookup row count disagrees with member commits across pseudo-merge pairs",
		})
		if stopOnFirst {
			return nil, nil, nil, findings
		}
	}
	for bitPos, wantPairs := range expectedPairsByBit {
		gotSorted, ok := dedupPairsByBit[bitPos]
		if !ok {
			findings = append(findings, Finding{
				Kind:       FindingInvalidPseudoMerge,
				Offset:     lookupAbsStart,
				HasOffset:  true,
				EntryIndex: -1,
				Detail:     fmt.Sprintf("member commit bit %d missing from PSEUDO_MERGES lookup table", bitPos),
			})
			if stopOnFirst {
				return nil, nil, nil, findings
			}
			continue
		}
		wantSorted := slices.Clone(wantPairs)
		slices.Sort(wantSorted)
		wantSorted = slices.Compact(wantSorted)
		if !slices.Equal(wantSorted, gotSorted) {
			findings = append(findings, Finding{
				Kind:       FindingInvalidPseudoMerge,
				Offset:     lookupAbsStart,
				HasOffset:  true,
				EntryIndex: -1,
				Expected:   fmt.Sprintf("%v", wantSorted),
				Observed:   fmt.Sprintf("%v", gotSorted),
				Detail:     fmt.Sprintf("PSEUDO_MERGES lookup pairs for bit %d disagree with pair commit sets", bitPos),
			})
			if stopOnFirst {
				return nil, nil, nil, findings
			}
		}
	}

	return pairs, lookupRows, dedupPairsByBit, findings
}

// Format returns the hash format of f.
func (f *File) Format() object.Format {
	if f == nil {
		return object.FormatUnset
	}
	return f.format
}

// Location returns the file path or label supplied when opening f.
func (f *File) Location() string {
	if f == nil {
		return ""
	}
	return f.location
}

// Checksum returns the verified H-byte trailer checksum of f.
func (f *File) Checksum() object.ID {
	if f == nil {
		return object.ID{}
	}
	return f.checksum
}

// TargetChecksum returns the H-byte pack or MIDX association checksum in f's header.
func (f *File) TargetChecksum() object.ID {
	if f == nil {
		return object.ID{}
	}
	return f.targetChecksum
}

// Flags returns the 16-bit header option flags of f.
func (f *File) Flags() uint16 {
	if f == nil {
		return 0
	}
	return f.flags
}

// LayerIndex returns f's layer index in [File.Space].
func (f *File) LayerIndex() int {
	if f == nil {
		return 0
	}
	return f.layerIdx
}

// BaseObjects returns the cumulative preceding-layer object count for f.
func (f *File) BaseObjects() uint32 {
	if f == nil {
		return 0
	}
	return f.baseObjects
}

// LocalCount returns the number of objects local to f's pack or MIDX layer.
func (f *File) LocalCount() uint32 {
	if f == nil {
		return 0
	}
	return f.localCount
}

// TotalObjects returns BaseObjects() + LocalCount().
func (f *File) TotalObjects() uint32 {
	if f == nil {
		return 0
	}
	return f.totalObjects
}

// Space returns the [PositionSpace] associated with f.
func (f *File) Space() *PositionSpace {
	if f == nil {
		return nil
	}
	return f.space
}

// Bytes returns a defensive copy of f's raw serialized bytes.
func (f *File) Bytes() []byte {
	if f == nil {
		return nil
	}
	return bytes.Clone(f.data)
}

// CommitsBitmap returns a defensive clone of f's commits type EWAH bitmap.
func (f *File) CommitsBitmap() *ewah.Bitmap {
	if f == nil {
		return nil
	}
	return f.commits.Clone()
}

// TreesBitmap returns a defensive clone of f's trees type EWAH bitmap.
func (f *File) TreesBitmap() *ewah.Bitmap {
	if f == nil {
		return nil
	}
	return f.trees.Clone()
}

// BlobsBitmap returns a defensive clone of f's blobs type EWAH bitmap.
func (f *File) BlobsBitmap() *ewah.Bitmap {
	if f == nil {
		return nil
	}
	return f.blobs.Clone()
}

// TagsBitmap returns a defensive clone of f's tags type EWAH bitmap.
func (f *File) TagsBitmap() *ewah.Bitmap {
	if f == nil {
		return nil
	}
	return f.tags.Clone()
}

// EntryCount returns the number of ordinary commit entries in f.
func (f *File) EntryCount() uint32 {
	if f == nil {
		return 0
	}
	return uint32(len(f.entries))
}

// Entry returns metadata (and a cloned payload bitmap) for ordinary entry i.
func (f *File) Entry(i uint32) (OrdinaryEntry, error) {
	if f == nil || int(i) >= len(f.entries) {
		var loc string
		if f != nil {
			loc = f.location
		}
		return OrdinaryEntry{}, &object.CorruptError{
			Location: loc,
			Detail:   fmt.Sprintf("ordinary bitmap entry %d out of range", i),
		}
	}
	ent := f.entries[i]
	ent.Payload = ent.Payload.Clone()
	return ent, nil
}

func (f *File) resolveEntryBitmap(i uint32) *ewah.Bitmap {
	f.decodedMu.Lock()
	defer f.decodedMu.Unlock()
	if bm := f.decodedSets[i]; bm != nil {
		return bm
	}
	// Resolve iteratively from nearest cached ancestor to avoid deep recursion.
	var chain []uint32
	cur := i
	for f.decodedSets[cur] == nil {
		chain = append(chain, cur)
		xorOff := f.entries[cur].XOROffset
		if xorOff == 0 {
			break
		}
		cur -= uint32(xorOff)
	}
	for idx := len(chain) - 1; idx >= 0; idx-- {
		pos := chain[idx]
		ent := f.entries[pos]
		if ent.XOROffset == 0 {
			f.decodedSets[pos] = ent.Payload
		} else {
			base := f.decodedSets[pos-uint32(ent.XOROffset)]
			f.decodedSets[pos] = ewah.XOR(ent.Payload, base)
		}
	}
	return f.decodedSets[i]
}

// EntryBitmap returns a defensive clone of the XOR-decoded reachability EWAH
// bitmap for ordinary entry i.
func (f *File) EntryBitmap(i uint32) (*ewah.Bitmap, error) {
	if f == nil || int(i) >= len(f.entries) {
		var loc string
		if f != nil {
			loc = f.location
		}
		return nil, &object.CorruptError{
			Location: loc,
			Detail:   fmt.Sprintf("ordinary bitmap entry %d out of range", i),
		}
	}
	return f.resolveEntryBitmap(i).Clone(), nil
}

// CommitBitmap returns a defensive clone of the XOR-decoded ordinary entry
// bitmap for commitID when present in f.
func (f *File) CommitBitmap(commitID object.ID) (*ewah.Bitmap, bool) {
	bm := f.commitBitmapView(commitID)
	if bm == nil {
		return nil, false
	}
	return bm.Clone(), true
}

func (f *File) commitBitmapView(commitID object.ID) *ewah.Bitmap {
	if f == nil || !commitID.IsSet() || commitID.Format() != f.format {
		return nil
	}
	idx, ok := f.entryIdxByID[commitID]
	if !ok {
		return nil
	}
	return f.resolveEntryBitmap(idx)
}

// HasLookupTable reports whether f carries a LOOKUP_TABLE section.
func (f *File) HasLookupTable() bool {
	return f != nil && f.hasLookupTable
}

// LookupRows returns a defensive copy of f's LOOKUP_TABLE rows, or nil if absent.
func (f *File) LookupRows() []LookupRow {
	if f == nil || !f.hasLookupTable {
		return nil
	}
	return slices.Clone(f.lookupRows)
}

// HasPseudoMerges reports whether f carries a PSEUDO_MERGES section.
func (f *File) HasPseudoMerges() bool {
	return f != nil && f.hasPseudoMerges
}

// PseudoMergeCount returns the number of pseudo-merge pairs in f.
func (f *File) PseudoMergeCount() uint32 {
	if f == nil {
		return 0
	}
	return uint32(len(f.pseudoMerges))
}

// PseudoMerge returns a defensive copy of pseudo-merge pair i.
func (f *File) PseudoMerge(i uint32) (PseudoMergePair, error) {
	if f == nil || int(i) >= len(f.pseudoMerges) {
		var loc string
		if f != nil {
			loc = f.location
		}
		return PseudoMergePair{}, &object.CorruptError{
			Location: loc,
			Detail:   fmt.Sprintf("pseudo-merge index %d out of range", i),
		}
	}
	pm := f.pseudoMerges[i]
	pm.Commits = pm.Commits.Clone()
	pm.Objects = pm.Objects.Clone()
	return pm, nil
}

// PseudoMergeLookupRows returns a defensive copy of f's pseudo-merge commit lookup rows.
func (f *File) PseudoMergeLookupRows() []PseudoMergeLookupRow {
	if f == nil || !f.hasPseudoMerges {
		return nil
	}
	out := make([]PseudoMergeLookupRow, len(f.pseudoLookupRows))
	for i, r := range f.pseudoLookupRows {
		r.PairIndices = slices.Clone(r.PairIndices)
		out[i] = r
	}
	return out
}

// HasHashCache reports whether f carries a HASH_CACHE section.
func (f *File) HasHashCache() bool {
	return f != nil && f.hasHashCache
}

// NameHashAtLocalIndex returns the cached 32-bit name hash at localIdxPos in
// [0, f.LocalCount()) when f carries a HASH_CACHE section.
func (f *File) NameHashAtLocalIndex(localIdxPos uint32) (uint32, bool) {
	if f == nil || !f.hasHashCache || localIdxPos >= f.localCount {
		return 0, false
	}
	off := int(localIdxPos) * 4
	return binary.BigEndian.Uint32(f.hashCache[off : off+4]), true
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
		if sameComparableReader(existing, r) {
			return true
		}
	}
	return false
}

// BitmapFamily implements [Source] for a standalone single-layer [File].
// Calling BitmapFamily on an unchained incremental layer (LayerIndex > 0)
// returns [*object.CorruptError] because base bitmap layers are required.
func (f *File) BitmapFamily(ctx context.Context) (*Family, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if f == nil {
		return nil, nil
	}
	if f.space.NumLayers() != 1 || f.layerIdx != 0 {
		return nil, &object.CorruptError{
			Location: f.location,
			Detail:   "incremental MIDX bitmap layer requires its base chain layers",
		}
	}
	return NewFamily(f.space, f)
}

type inventoryBinding struct {
	reader object.Reader
	isLive func() bool
}

// Family composes one or more layer [File] values over a single [PositionSpace]
// (1 file for a pack or non-incremental MIDX, or K oldest-to-newest files for
// an incremental MIDX chain).
type Family struct {
	space  *PositionSpace
	layers []*File

	inventoryMu       sync.RWMutex
	inventoryBindings []inventoryBinding
}

var (
	_ object.Formatter = (*Family)(nil)
	_ Source           = (*Family)(nil)
)

// NewFamily validates and assembles a [Family] from space and its 1:1 ordered
// layer files (oldest base layer first to newest tip layer last).
func NewFamily(space *PositionSpace, files ...*File) (*Family, error) {
	if space == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "bitmap.PositionSpace",
			Subject:    "bitmap.NewFamily",
		}
	}
	if len(files) != space.NumLayers() {
		return nil, &object.CorruptError{
			Detail: fmt.Sprintf("bitmap family has %d layer files, expected %d for position space", len(files), space.NumLayers()),
		}
	}
	cloned := make([]*File, len(files))
	for i, lf := range files {
		if lf == nil {
			return nil, &object.CorruptError{
				Detail: fmt.Sprintf("nil bitmap file at layer %d", i),
			}
		}
		info := space.Layer(i)
		if lf.Format() != space.Format() {
			return nil, &object.FormatMismatchError{
				Expected: space.Format(),
				Actual:   lf.Format(),
			}
		}
		if lf.TargetChecksum() != info.TargetChecksum || lf.BaseObjects() != info.BaseObjects || lf.LocalCount() != info.LocalCount {
			return nil, &object.CorruptError{
				Location: lf.Location(),
				Detail:   fmt.Sprintf("bitmap layer %d does not match position space layer %d", i, i),
			}
		}
		// Verify any cross-layer commit bit references (< BaseObjects) against base layers' commits bitmaps.
		for _, ent := range lf.entries {
			if ent.CommitBitPos < lf.baseObjects {
				baseIdx, _, ok := space.layerForGlobalPos(ent.CommitBitPos)
				if !ok || baseIdx >= i || !cloned[baseIdx].commits.Get(uint64(ent.CommitBitPos)) {
					return nil, &object.CorruptError{
						Location: lf.Location(),
						ID:       ent.CommitID,
						Detail:   fmt.Sprintf("ordinary entry %d references non-commit base bit %d", ent.EntryIndex, ent.CommitBitPos),
					}
				}
			}
		}
		for _, pm := range lf.pseudoMerges {
			badBase := false
			var badBit uint64
			pm.Commits.EachBit(func(bit uint64) bool {
				if bit < uint64(lf.baseObjects) {
					baseIdx, _, ok := space.layerForGlobalPos(uint32(bit))
					if !ok || baseIdx >= i || !cloned[baseIdx].commits.Get(bit) {
						badBase = true
						badBit = bit
						return false
					}
				}
				return true
			})
			if badBase {
				return nil, &object.CorruptError{
					Location: lf.Location(),
					Detail:   fmt.Sprintf("pseudo-merge %d references non-commit base bit %d", pm.Index, badBit),
				}
			}
		}
		cloned[i] = lf
	}
	return &Family{
		space:  space,
		layers: cloned,
	}, nil
}

// OpenChain decodes all raw layer bitmap files (oldest-first) against space and
// returns the composed [Family].
func OpenChain(space *PositionSpace, layerBytes [][]byte, locations []string) (*Family, error) {
	if space == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "bitmap.PositionSpace",
			Subject:    "bitmap.OpenChain",
		}
	}
	if len(layerBytes) != space.NumLayers() {
		return nil, &object.CorruptError{
			Detail: fmt.Sprintf("supplied %d bitmap layers, expected %d", len(layerBytes), space.NumLayers()),
		}
	}
	files := make([]*File, len(layerBytes))
	for i, raw := range layerBytes {
		var loc string
		if i < len(locations) {
			loc = locations[i]
		}
		f, err := OpenLayerFileAt(space, i, raw, loc)
		if err != nil {
			return nil, err
		}
		files[i] = f
	}
	return NewFamily(space, files...)
}

// Format returns the hash format of fam.
func (fam *Family) Format() object.Format {
	if fam == nil {
		return object.FormatUnset
	}
	return fam.space.Format()
}

// Space returns the [PositionSpace] of fam.
func (fam *Family) Space() *PositionSpace {
	if fam == nil {
		return nil
	}
	return fam.space
}

// Layers returns a copy of fam's ordered [File] layers (oldest base first).
func (fam *Family) Layers() []*File {
	if fam == nil {
		return nil
	}
	return slices.Clone(fam.layers)
}

// Location returns the location label of fam's newest tip layer.
func (fam *Family) Location() string {
	if fam == nil || len(fam.layers) == 0 {
		return ""
	}
	return fam.layers[len(fam.layers)-1].Location()
}

// BitmapFamily implements [Source], returning fam after checking ctx.
func (fam *Family) BitmapFamily(ctx context.Context) (*Family, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	return fam, nil
}

// CommitBitmap searches fam newest-layer-first for an ordinary bitmap entry for
// commitID and returns a defensive clone when present.
func (fam *Family) CommitBitmap(commitID object.ID) (*ewah.Bitmap, bool) {
	bm := fam.commitBitmapView(commitID)
	if bm == nil {
		return nil, false
	}
	return bm.Clone(), true
}

func (fam *Family) commitBitmapView(commitID object.ID) *ewah.Bitmap {
	if fam == nil {
		return nil
	}
	for i := len(fam.layers) - 1; i >= 0; i-- {
		if bm := fam.layers[i].commitBitmapView(commitID); bm != nil {
			return bm
		}
	}
	return nil
}

// NameHash returns the cached 32-bit pathname hash for id from the layer in fam
// that indexes id, when that layer carries a HASH_CACHE section.
func (fam *Family) NameHash(id object.ID) (uint32, bool) {
	if fam == nil {
		return 0, false
	}
	layerIdx, localIdx, ok := fam.space.LayerAndLocalIndex(id)
	if !ok || layerIdx < 0 || layerIdx >= len(fam.layers) {
		return 0, false
	}
	return fam.layers[layerIdx].NameHashAtLocalIndex(localIdx)
}

// TypeWordIterator returns an [ORWordIterator] streaming the union of the type
// bitmaps for kind across all layers of fam.
func (fam *Family) TypeWordIterator(kind object.Kind) *ORWordIterator {
	if fam == nil {
		return NewORWordIterator()
	}
	bms := make([]*ewah.Bitmap, len(fam.layers))
	for i, lf := range fam.layers {
		switch kind {
		case object.KindCommit:
			bms[i] = lf.commits
		case object.KindTree:
			bms[i] = lf.trees
		case object.KindBlob:
			bms[i] = lf.blobs
		case object.KindTag:
			bms[i] = lf.tags
		}
	}
	return NewORWordIterator(bms...)
}

func (fam *Family) hasTypeBit(kind object.Kind, bit uint32) bool {
	if fam == nil {
		return false
	}
	layerIdx, _, ok := fam.space.layerForGlobalPos(bit)
	if !ok || layerIdx < 0 || layerIdx >= len(fam.layers) {
		return false
	}
	lf := fam.layers[layerIdx]
	switch kind {
	case object.KindCommit:
		return lf.commits.Get(uint64(bit))
	case object.KindTree:
		return lf.trees.Get(uint64(bit))
	case object.KindBlob:
		return lf.blobs.Get(uint64(bit))
	case object.KindTag:
		return lf.tags.Get(uint64(bit))
	default:
		return false
	}
}

func (fam *Family) isVerifiedForReader(r object.Reader) bool {
	if fam == nil || r == nil || len(fam.layers) == 0 {
		return false
	}
	for _, lf := range fam.layers {
		if !lf.isVerifiedForReader(r) {
			return false
		}
	}
	return true
}

func (fam *Family) markVerifiedForReader(r object.Reader) {
	if fam == nil || r == nil {
		return
	}
	for _, lf := range fam.layers {
		lf.markVerifiedForReader(r)
	}
}

// BindInventoryReader records that r's active immutable pack or MIDX inventory
// contains every object indexed by fam's [PositionSpace] while isLive returns
// true (a nil isLive indicates a permanently immutable inventory), allowing
// checksum-trusted bitmap evaluation to elide per-object membership probes
// against r while automatically revoking the shortcut if packs or MIDX layers
// are retired or replaced.
func (fam *Family) BindInventoryReader(r object.Reader, isLive func() bool) {
	if fam == nil || !object.SameReader(r, r) {
		return
	}
	fam.inventoryMu.Lock()
	defer fam.inventoryMu.Unlock()
	for i, existing := range fam.inventoryBindings {
		if object.SameReader(existing.reader, r) {
			fam.inventoryBindings[i].isLive = isLive
			return
		}
	}
	fam.inventoryBindings = append(fam.inventoryBindings, inventoryBinding{
		reader: r,
		isLive: isLive,
	})
}

// IsInventoryBound reports whether r is currently bound to fam with a live
// inventory covering every object in fam's [PositionSpace].
func (fam *Family) IsInventoryBound(r object.Reader) bool {
	return fam.isInventoryBoundForReader(r)
}

func (fam *Family) isInventoryBoundForReader(r object.Reader) bool {
	if fam == nil || r == nil {
		return false
	}
	var (
		found  bool
		isLive func() bool
	)
	fam.inventoryMu.RLock()
	for _, existing := range fam.inventoryBindings {
		if sameComparableReader(existing.reader, r) {
			found = true
			isLive = existing.isLive
			break
		}
	}
	fam.inventoryMu.RUnlock()
	if !found {
		return false
	}
	if isLive == nil {
		return true
	}
	return isLive()
}

// InspectBytes decodes a raw bitmap v1 buffer for bounds-safe diagnostic
// inspection without requiring checksum/association validity or certifying
// decoded sets as actual object reachability.
func InspectBytes(format object.Format, data []byte, space *PositionSpace) InspectionReport {
	layerIdx := 0
	if space != nil && space.NumLayers() > 0 {
		layerIdx = space.NumLayers() - 1
	}
	return InspectLayerBytes(format, data, space, layerIdx)
}

// InspectLayerBytes decodes a raw bitmap v1 buffer against layerIdx of space
// (when space is non-nil) for bounds-safe diagnostic inspection.
func InspectLayerBytes(format object.Format, data []byte, space *PositionSpace, layerIdx int) InspectionReport {
	rep := InspectionReport{ClosureUnvalidated: true}
	if !format.Valid() && space != nil {
		format = space.Format()
	}
	if !format.Valid() {
		rep.UndecodableRegions = append(rep.UndecodableRegions, UndecodableRegion{
			Name:   "format",
			Offset: 0,
			Length: uint64(len(data)),
			Reason: "invalid object hash format",
		})
		return rep
	}

	rawSize := format.RawSize()
	headerEnd := 12 + rawSize
	minLen := headerEnd + rawSize
	if len(data) < minLen {
		if len(data) >= 4 {
			rep.Signature = string(data[0:4])
		}
		rep.UndecodableRegions = append(rep.UndecodableRegions, UndecodableRegion{
			Name:   "header",
			Offset: 0,
			Length: uint64(len(data)),
			Reason: fmt.Sprintf("buffer shorter than %d-byte minimum bitmap envelope", minLen),
		})
		rep.Diagnostics = append(rep.Diagnostics, Finding{
			Kind:       FindingInvalidHeader,
			Offset:     0,
			HasOffset:  true,
			EntryIndex: -1,
			Detail:     fmt.Sprintf("bitmap file too short (%d < %d)", len(data), minLen),
		})
		return rep
	}

	rep.Signature = string(data[0:4])
	rep.Version = binary.BigEndian.Uint16(data[4:6])
	rep.Flags = binary.BigEndian.Uint16(data[6:8])
	rep.DeclaredEntryCount = binary.BigEndian.Uint32(data[8:12])
	rep.TargetChecksum, _ = object.IDFromRawBytes(format, data[12:headerEnd])

	trailerStart := len(data) - rawSize
	rep.ClaimedChecksum, _ = object.IDFromRawBytes(format, data[trailerStart:])
	if comp, err := pack.ComputeRawStreamDigest(format, data[:trailerStart]); err == nil {
		rep.ComputedChecksum = comp
		rep.ChecksumValid = comp == rep.ClaimedChecksum
	}

	if space != nil && space.Format() == format && layerIdx >= 0 && layerIdx < space.NumLayers() {
		info := space.Layer(layerIdx)
		rep.ExpectedTargetChecksum = info.TargetChecksum
		rep.AssociationValid = rep.TargetChecksum == info.TargetChecksum

		findings, f, _ := decodeAndValidateLayer(space, layerIdx, bytes.Clone(data), info.Location, false)
		rep.Diagnostics = findings
		if f != nil {
			rep.CommitsBitmap = f.CommitsBitmap()
			rep.TreesBitmap = f.TreesBitmap()
			rep.BlobsBitmap = f.BlobsBitmap()
			rep.TagsBitmap = f.TagsBitmap()
			rep.Entries = make([]OrdinaryEntry, len(f.entries))
			rep.DecodedEntrySets = make([]*ewah.Bitmap, len(f.entries))
			for i := range f.entries {
				ent, _ := f.Entry(uint32(i))
				rep.Entries[i] = ent
				if uint32(ent.XOROffset) <= uint32(i) {
					bm, _ := f.EntryBitmap(uint32(i))
					rep.DecodedEntrySets[i] = bm
				}
			}
			rep.LookupRows = f.LookupRows()
			rep.PseudoMerges = make([]PseudoMergePair, len(f.pseudoMerges))
			for i := range f.pseudoMerges {
				pm, _ := f.PseudoMerge(uint32(i))
				rep.PseudoMerges[i] = pm
			}
			rep.PseudoMergeLookupRows = f.PseudoMergeLookupRows()
			if f.hasHashCache {
				rep.HashCache = make([]uint32, f.localCount)
				for i := uint32(0); i < f.localCount; i++ {
					rep.HashCache[i], _ = f.NameHashAtLocalIndex(i)
				}
			}
			return rep
		}
	}

	// Best-effort bounds-checked inspection when space is nil or full layer decode stopped on framing damage.
	if rep.Signature != Magic {
		rep.Diagnostics = appendIfEmptyFinding(rep.Diagnostics, Finding{
			Kind:       FindingInvalidHeader,
			Offset:     0,
			HasOffset:  true,
			EntryIndex: -1,
			Detail:     "invalid bitmap magic signature",
		})
	}
	if rep.Version != Version1 {
		rep.Diagnostics = appendIfEmptyFinding(rep.Diagnostics, Finding{
			Kind:       FindingInvalidHeader,
			Offset:     4,
			HasOffset:  true,
			EntryIndex: -1,
			Detail:     fmt.Sprintf("unsupported bitmap version %d", rep.Version),
		})
	}
	if !rep.ChecksumValid {
		rep.Diagnostics = appendIfEmptyFinding(rep.Diagnostics, Finding{
			Kind:       FindingChecksumMismatch,
			Offset:     uint64(trailerStart),
			HasOffset:  true,
			EntryIndex: -1,
			Detail:     "bitmap trailer checksum mismatch",
		})
	}

	// Safely decode the 4 type EWAHs from headerEnd when possible.
	pos := headerEnd
	var typeBMs [4]*ewah.Bitmap
	typeNames := [4]string{"commits", "trees", "blobs", "tags"}
	for tIdx := range 4 {
		bm, consumed, dErr := ewah.DecodeBounded(data[pos:trailerStart], ewah.DefaultDecodeOptions())
		if dErr != nil {
			rep.UndecodableRegions = append(rep.UndecodableRegions, UndecodableRegion{
				Name:   typeNames[tIdx],
				Offset: uint64(pos),
				Length: uint64(trailerStart - pos),
				Reason: dErr.Error(),
			})
			return rep
		}
		typeBMs[tIdx] = bm
		pos += consumed
	}
	rep.CommitsBitmap = typeBMs[0]
	rep.TreesBitmap = typeBMs[1]
	rep.BlobsBitmap = typeBMs[2]
	rep.TagsBitmap = typeBMs[3]

	// Safely decode up to DeclaredEntryCount ordinary entries within [pos, trailerStart).
	for i := uint32(0); i < rep.DeclaredEntryCount; i++ {
		if trailerStart-pos < 6 {
			rep.UndecodableRegions = append(rep.UndecodableRegions, UndecodableRegion{
				Name:   fmt.Sprintf("entry[%d]", i),
				Offset: uint64(pos),
				Length: uint64(trailerStart - pos),
				Reason: "truncated ordinary entry header",
			})
			return rep
		}
		entOff := uint64(pos)
		cPos := binary.BigEndian.Uint32(data[pos : pos+4])
		xorOff := data[pos+4]
		rawFlags := data[pos+5]
		pos += 6
		bm, consumed, dErr := ewah.DecodeBounded(data[pos:trailerStart], ewah.DefaultDecodeOptions())
		if dErr != nil {
			rep.UndecodableRegions = append(rep.UndecodableRegions, UndecodableRegion{
				Name:   fmt.Sprintf("entry[%d].ewah", i),
				Offset: uint64(pos),
				Length: uint64(trailerStart - pos),
				Reason: dErr.Error(),
			})
			return rep
		}
		pos += consumed
		var cid object.ID
		var bitPos uint32
		if space != nil {
			cid, _ = space.IDAtIndex(cPos)
			bitPos, _ = space.BitPositionForIndex(cPos)
		}
		rep.Entries = append(rep.Entries, OrdinaryEntry{
			EntryIndex:   i,
			Offset:       entOff,
			CommitIdxPos: cPos,
			CommitBitPos: bitPos,
			CommitID:     cid,
			XOROffset:    xorOff,
			RawFlags:     rawFlags,
			Reusable:     (rawFlags & EntryFlagReuse) != 0,
			Payload:      bm,
		})
	}
	return rep
}

func appendIfEmptyFinding(list []Finding, fd Finding) []Finding {
	for _, existing := range list {
		if existing.Kind == fd.Kind {
			return list
		}
	}
	return append(list, fd)
}
