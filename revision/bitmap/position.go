package bitmap

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/revision"
)

// TrustMode selects whether bitmap acceleration requires verified object
// correspondence before serving reachability shortcuts or trusts checksum- and
// association-validated bitmap records directly.
type TrustMode uint8

const (
	// TrustNativeChecksum (the default) trusts trailer- and association-validated
	// bitmap records directly once store membership or inventory binding holds.
	TrustNativeChecksum TrustMode = 0
	// TrustVerified serves bitmap reachability sets only after correspondence
	// with authoritative objects is established.
	TrustVerified TrustMode = 1
)

// Valid reports whether m is a defined [TrustMode].
func (m TrustMode) Valid() bool {
	return m == TrustVerified || m == TrustNativeChecksum
}

// String returns the human-readable name of m.
func (m TrustMode) String() string {
	switch m {
	case TrustVerified:
		return "verified"
	case TrustNativeChecksum:
		return "native-checksum"
	default:
		return fmt.Sprintf("TrustMode(%d)", m)
	}
}

// DamagePolicy selects how bitmap acceleration handles damaged bitmap data or
// correspondence mismatches.
type DamagePolicy uint8

const (
	// DamageFallback (the default) falls back to ordinary path-bearing traversal
	// when bitmap data is damaged or disagrees with authoritative objects.
	DamageFallback DamagePolicy = 0
	// DamageError fails with [*object.CorruptError] when bitmap data is damaged
	// or disagrees with authoritative objects.
	DamageError DamagePolicy = 1
)

// Valid reports whether p is a defined [DamagePolicy].
func (p DamagePolicy) Valid() bool {
	return p == DamageFallback || p == DamageError
}

// String returns the human-readable name of p.
func (p DamagePolicy) String() string {
	switch p {
	case DamageFallback:
		return "fallback"
	case DamageError:
		return "error"
	default:
		return fmt.Sprintf("DamagePolicy(%d)", p)
	}
}

// TargetKind identifies whether a [PositionSpace] belongs to a single pack or a
// multi-pack index.
type TargetKind uint8

const (
	// TargetPack identifies a single-pack offset-ordered position space.
	TargetPack TargetKind = 1
	// TargetMIDX identifies a single-file or incremental-chain MIDX pseudo-pack
	// position space.
	TargetMIDX TargetKind = 2
)

// String returns the human-readable name of k.
func (k TargetKind) String() string {
	switch k {
	case TargetPack:
		return "pack"
	case TargetMIDX:
		return "midx"
	default:
		return fmt.Sprintf("TargetKind(%d)", k)
	}
}

// MIDXLayerInput supplies one decoded MIDX layer (ordered oldest base layer
// first to newest tip layer last) and its optional .rev sidecar bytes.
type MIDXLayerInput struct {
	MIDX     *midx.Decoded
	RevBytes []byte
	Location string
}

// LayerPositionInfo describes one layer's bounds and association checksum
// within a [PositionSpace].
type LayerPositionInfo struct {
	LayerIndex        int
	TargetChecksum    object.ID
	BaseObjects       uint32
	LocalCount        uint32
	TotalThroughLayer uint32
	Location          string
}

type layerSpace struct {
	info      LayerPositionInfo
	packIdx   *pack.Index
	midxLayer *midx.Decoded
	// bitToLocalIdx maps local bit rank [0, LocalCount) -> local lexicographic index [0, LocalCount).
	bitToLocalIdx []uint32
	// localIdxToBit maps local lexicographic index [0, LocalCount) -> local bit rank [0, LocalCount).
	localIdxToBit []uint32
}

func (l *layerSpace) idAtLocalIdx(localIdx uint32) object.ID {
	if l.packIdx != nil {
		return l.packIdx.Entry(int(localIdx)).ID
	}
	return l.midxLayer.Entry(int(localIdx)).ID
}

func (l *layerSpace) lookupLocalIdx(id object.ID) (uint32, bool) {
	if l.packIdx != nil {
		_, pos, ok := l.packIdx.Lookup(id)
		if !ok {
			return 0, false
		}
		return uint32(pos), true
	}
	_, pos, ok := l.midxLayer.Find(id)
	if !ok {
		return 0, false
	}
	return uint32(pos), true
}

// PositionSpace maps between object IDs, lexicographic pack/MIDX index
// positions, and bitmap bit positions across a single pack, a non-incremental
// MIDX, or an incremental MIDX chain.
type PositionSpace struct {
	format     object.Format
	kind       TargetKind
	totalCount uint32
	layers     []layerSpace
}

// NewPackPositionSpace constructs a single-pack [PositionSpace] in increasing
// pack-offset bit order from idx.
func NewPackPositionSpace(idx *pack.Index) (*PositionSpace, error) {
	return NewPackPositionSpaceWithReverse(idx, nil)
}

// NewPackPositionSpaceWithReverse constructs a single-pack [PositionSpace] from
// idx, validating revBytes when non-empty and otherwise deriving increasing
// pack-offset order directly from idx.
func NewPackPositionSpaceWithReverse(idx *pack.Index, revBytes []byte) (*PositionSpace, error) {
	if idx == nil {
		return nil, &WritingRefusedError{Reason: "nil PackIndex"}
	}
	if !idx.Format.Valid() {
		return nil, &object.InvalidIDError{Format: idx.Format}
	}
	if !idx.PackChecksum.IsSet() || idx.PackChecksum.Format() != idx.Format {
		return nil, &object.CorruptError{Detail: "pack index missing valid pack checksum"}
	}
	n64 := uint64(idx.Count())
	if n64 > math.MaxUint32 {
		return nil, &WritingRefusedError{
			Field:  "Count",
			Value:  n64,
			Max:    math.MaxUint32,
			Reason: "pack object count exceeds uint32",
		}
	}
	n := uint32(n64)

	var bitToIdx []uint32
	if len(revBytes) > 0 {
		decoded, err := pack.DecodeReverseIndex(idx, revBytes)
		if err != nil {
			return nil, &object.CorruptError{Detail: err.Error()}
		}
		bitToIdx = decoded
	} else {
		bitToIdx = make([]uint32, n)
		for rank := range int(n) {
			bitToIdx[rank] = idx.EntryIndexAtOffsetRank(rank)
		}
	}
	// Verify strictly increasing pack offsets (rejecting duplicate offsets or damaged permutations).
	idxToBit := make([]uint32, n)
	seen := make([]bool, n)
	var prevOff uint64
	for rank, idxPos := range bitToIdx {
		if idxPos >= n || seen[idxPos] {
			return nil, &object.CorruptError{Detail: "invalid pack offset permutation"}
		}
		seen[idxPos] = true
		off := idx.Entry(int(idxPos)).Offset
		if rank > 0 && off <= prevOff {
			return nil, &object.CorruptError{Detail: "pack index offsets are not strictly increasing"}
		}
		prevOff = off
		idxToBit[idxPos] = uint32(rank)
	}
	// Also verify distinct object IDs in idx.
	for i := uint32(1); i < n; i++ {
		if idx.Entry(int(i-1)).ID == idx.Entry(int(i)).ID {
			return nil, &object.CorruptError{Detail: "duplicate object ID in pack index"}
		}
	}

	ls := layerSpace{
		info: LayerPositionInfo{
			LayerIndex:        0,
			TargetChecksum:    idx.PackChecksum,
			BaseObjects:       0,
			LocalCount:        n,
			TotalThroughLayer: n,
		},
		packIdx:       idx,
		bitToLocalIdx: bitToIdx,
		localIdxToBit: idxToBit,
	}
	return &PositionSpace{
		format:     idx.Format,
		kind:       TargetPack,
		totalCount: n,
		layers:     []layerSpace{ls},
	}, nil
}

// NewMIDXPositionSpace constructs a non-incremental MIDX [PositionSpace] from m
// using revBytes when non-empty or m's embedded RIDX chunk otherwise, and
// validating BTMP consistency when present.
func NewMIDXPositionSpace(m *midx.Decoded, revBytes []byte) (*PositionSpace, error) {
	if m == nil {
		return nil, &WritingRefusedError{Reason: "nil DecodedMIDX"}
	}
	return NewMIDXChainPositionSpace([]MIDXLayerInput{{MIDX: m, RevBytes: revBytes}})
}

// NewMIDXChainPositionSpace constructs a single-layer or incremental-chain MIDX
// [PositionSpace] from layers (ordered oldest base layer first to newest tip
// layer last).
func NewMIDXChainPositionSpace(layers []MIDXLayerInput) (*PositionSpace, error) {
	if len(layers) == 0 {
		return nil, &WritingRefusedError{Reason: "empty MIDX layer list"}
	}
	var format object.Format
	var accum uint64
	built := make([]layerSpace, len(layers))
	seenCrossLayer := make(map[object.ID]int)

	for i, in := range layers {
		m := in.MIDX
		if m == nil {
			return nil, &WritingRefusedError{
				Target: in.Location,
				Reason: fmt.Sprintf("nil MIDX at layer %d", i),
			}
		}
		if !m.Format.Valid() {
			return nil, &object.InvalidIDError{Format: m.Format}
		}
		if i == 0 {
			format = m.Format
		} else if m.Format != format {
			return nil, &object.FormatMismatchError{
				Expected: format,
				Actual:   m.Format,
			}
		}
		if !m.Checksum.IsSet() || m.Checksum.Format() != format {
			return nil, &object.CorruptError{
				Location: in.Location,
				Detail:   "MIDX layer missing valid trailer checksum",
			}
		}

		localCount64 := uint64(m.Count())
		if accum+localCount64 > math.MaxUint32 {
			return nil, &WritingRefusedError{
				Target: in.Location,
				Field:  "TotalObjects",
				Value:  accum + localCount64,
				Max:    math.MaxUint32,
				Reason: "cumulative MIDX chain object count exceeds uint32",
			}
		}
		baseObjects := uint32(accum)
		localCount := uint32(localCount64)

		for row := range int(localCount) {
			id := m.Entry(row).ID
			if prevLayer, dup := seenCrossLayer[id]; dup {
				return nil, &object.CorruptError{
					ID:       id,
					Location: in.Location,
					Detail:   fmt.Sprintf("duplicate object ID across MIDX chain layers %d and %d", prevLayer, i),
				}
			}
			seenCrossLayer[id] = i
		}

		var revOrder []uint32
		switch {
		case len(in.RevBytes) > 0:
			decOrder, err := midx.DecodeReverseIndex(format, in.RevBytes, localCount, baseObjects, m.Checksum)
			if err != nil {
				return nil, &object.CorruptError{Location: in.Location, Detail: err.Error()}
			}
			if m.HasRIDX {
				embOrder, embErr := m.EmbeddedReverseOrder(baseObjects)
				if embErr != nil {
					return nil, &object.CorruptError{Location: in.Location, Detail: embErr.Error()}
				}
				if !slices.Equal(decOrder, embOrder) {
					return nil, &object.CorruptError{
						Location: in.Location,
						Detail:   "MIDX .rev sidecar disagrees with embedded RIDX chunk",
					}
				}
			}
			revOrder = decOrder
		case m.HasRIDX:
			embOrder, err := m.EmbeddedReverseOrder(baseObjects)
			if err != nil {
				return nil, &object.CorruptError{Location: in.Location, Detail: err.Error()}
			}
			revOrder = embOrder
		default:
			return nil, &WritingRefusedError{
				Target: in.Location,
				Reason: "MIDX reverse mapping (RIDX chunk or .rev sidecar) is unavailable",
			}
		}

		if err := midx.ValidateReverseOrder(m, baseObjects, revOrder); err != nil {
			return nil, &object.CorruptError{Location: in.Location, Detail: err.Error()}
		}

		localIdxToBit := make([]uint32, localCount)
		for rank, localIdx := range revOrder {
			localIdxToBit[localIdx] = uint32(rank)
		}

		totalThrough := baseObjects + localCount
		built[i] = layerSpace{
			info: LayerPositionInfo{
				LayerIndex:        i,
				TargetChecksum:    m.Checksum,
				BaseObjects:       baseObjects,
				LocalCount:        localCount,
				TotalThroughLayer: totalThrough,
				Location:          in.Location,
			},
			midxLayer:     m,
			bitToLocalIdx: slices.Clone(revOrder),
			localIdxToBit: localIdxToBit,
		}
		accum += localCount64
	}

	return &PositionSpace{
		format:     format,
		kind:       TargetMIDX,
		totalCount: uint32(accum),
		layers:     built,
	}, nil
}

// Format returns the object hash format of s.
func (s *PositionSpace) Format() object.Format {
	if s == nil {
		return object.FormatUnset
	}
	return s.format
}

// Kind returns whether s is backed by a single pack or a MIDX.
func (s *PositionSpace) Kind() TargetKind {
	if s == nil {
		return 0
	}
	return s.kind
}

// NumLayers returns the number of layers in s (1 for a single pack or
// non-incremental MIDX, >= 1 for an incremental MIDX chain).
func (s *PositionSpace) NumLayers() int {
	if s == nil {
		return 0
	}
	return len(s.layers)
}

// TotalCount returns the total number of covered objects across all layers of s.
func (s *PositionSpace) TotalCount() uint32 {
	if s == nil {
		return 0
	}
	return s.totalCount
}

// TargetChecksum returns the pack or tip-MIDX trailer checksum of s.
func (s *PositionSpace) TargetChecksum() object.ID {
	if s == nil || len(s.layers) == 0 {
		return object.ID{}
	}
	return s.layers[len(s.layers)-1].info.TargetChecksum
}

// Layer returns metadata for layer i in [0, s.NumLayers()), panicking if out of range.
func (s *PositionSpace) Layer(i int) LayerPositionInfo {
	if s == nil || i < 0 || i >= len(s.layers) {
		panic("bitmap: layer index out of range")
	}
	return s.layers[i].info
}

func (s *PositionSpace) layerForGlobalPos(pos uint32) (int, *layerSpace, bool) {
	if s == nil || pos >= s.totalCount {
		return -1, nil, false
	}
	if len(s.layers) == 1 {
		return 0, &s.layers[0], true
	}
	// Search newest-to-oldest or binary search by BaseObjects.
	lo, hi := 0, len(s.layers)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		info := s.layers[mid].info
		if pos < info.BaseObjects {
			hi = mid
		} else if pos >= info.TotalThroughLayer {
			lo = mid + 1
		} else {
			return mid, &s.layers[mid], true
		}
	}
	return -1, nil, false
}

// LayerAndLocalIndex searches s (newest layer first) for id and returns its
// layer index and local lexicographic index position when present.
func (s *PositionSpace) LayerAndLocalIndex(id object.ID) (int, uint32, bool) {
	if s == nil || !id.IsSet() || id.Format() != s.format {
		return -1, 0, false
	}
	for i := len(s.layers) - 1; i >= 0; i-- {
		if localIdx, ok := s.layers[i].lookupLocalIdx(id); ok {
			return i, localIdx, true
		}
	}
	return -1, 0, false
}

// IndexPosition returns the global lexicographic index position of id in s.
func (s *PositionSpace) IndexPosition(id object.ID) (uint32, bool) {
	layerIdx, localIdx, ok := s.LayerAndLocalIndex(id)
	if !ok {
		return 0, false
	}
	return s.layers[layerIdx].info.BaseObjects + localIdx, true
}

// BitPosition returns the global bitmap bit position of id in s.
func (s *PositionSpace) BitPosition(id object.ID) (uint32, bool) {
	layerIdx, localIdx, ok := s.LayerAndLocalIndex(id)
	if !ok {
		return 0, false
	}
	ls := &s.layers[layerIdx]
	return ls.info.BaseObjects + ls.localIdxToBit[localIdx], true
}

// IDAtBit returns the object ID at global bit position bitPos.
func (s *PositionSpace) IDAtBit(bitPos uint32) (object.ID, bool) {
	_, ls, ok := s.layerForGlobalPos(bitPos)
	if !ok {
		return object.ID{}, false
	}
	localBit := bitPos - ls.info.BaseObjects
	localIdx := ls.bitToLocalIdx[localBit]
	return ls.idAtLocalIdx(localIdx), true
}

// IDAtIndex returns the object ID at global lexicographic index position globalIdxPos.
func (s *PositionSpace) IDAtIndex(globalIdxPos uint32) (object.ID, bool) {
	_, ls, ok := s.layerForGlobalPos(globalIdxPos)
	if !ok {
		return object.ID{}, false
	}
	localIdx := globalIdxPos - ls.info.BaseObjects
	return ls.idAtLocalIdx(localIdx), true
}

// IDAtLocalIndex returns the object ID at localIdxPos within layerIdx.
func (s *PositionSpace) IDAtLocalIndex(layerIdx int, localIdxPos uint32) (object.ID, bool) {
	if s == nil || layerIdx < 0 || layerIdx >= len(s.layers) {
		return object.ID{}, false
	}
	ls := &s.layers[layerIdx]
	if localIdxPos >= ls.info.LocalCount {
		return object.ID{}, false
	}
	return ls.idAtLocalIdx(localIdxPos), true
}

// BitPositionForIndex converts a global lexicographic index position to its
// global bitmap bit position.
func (s *PositionSpace) BitPositionForIndex(globalIdxPos uint32) (uint32, bool) {
	_, ls, ok := s.layerForGlobalPos(globalIdxPos)
	if !ok {
		return 0, false
	}
	localIdx := globalIdxPos - ls.info.BaseObjects
	return ls.info.BaseObjects + ls.localIdxToBit[localIdx], true
}

// IndexPositionForBit converts a global bitmap bit position to its global
// lexicographic index position.
func (s *PositionSpace) IndexPositionForBit(bitPos uint32) (uint32, bool) {
	_, ls, ok := s.layerForGlobalPos(bitPos)
	if !ok {
		return 0, false
	}
	localBit := bitPos - ls.info.BaseObjects
	return ls.info.BaseObjects + ls.bitToLocalIdx[localBit], true
}

// ReferencedPackNames returns the deduplicated MIDX pack index basenames across
// all layers when s has kind [TargetMIDX], or nil for [TargetPack].
func (s *PositionSpace) ReferencedPackNames() []string {
	if s == nil || s.kind != TargetMIDX {
		return nil
	}
	seen := make(map[string]struct{})
	var names []string
	for i := range s.layers {
		dec := s.layers[i].midxLayer
		if dec == nil {
			continue
		}
		for _, pn := range dec.PackNames {
			if _, ok := seen[pn]; !ok {
				seen[pn] = struct{}{}
				names = append(names, pn)
			}
		}
	}
	return names
}

// HasAllMIDXPacks reports whether s is a [TargetMIDX] space whose referenced
// pack index basenames across every layer are all present in packs with
// matching pack-<checksum>.idx trailer digests.
func (s *PositionSpace) HasAllMIDXPacks(packs []midx.PackHandle) bool {
	if s == nil || s.kind != TargetMIDX || len(s.layers) == 0 || !s.format.Valid() {
		return false
	}
	type packChecksumProvider interface {
		PackChecksum() object.ID
	}
	activePacks := midx.BuildPackHandleMap(packs)
	for i := range s.layers {
		dec := s.layers[i].midxLayer
		if dec == nil {
			return false
		}
		for _, pn := range dec.PackNames {
			pf, ok := activePacks[pn]
			if !ok || pf == nil {
				return false
			}
			cp, hasSum := any(pf).(packChecksumProvider)
			if !hasSum {
				return false
			}
			stem, hasSuffix := strings.CutSuffix(pn, ".idx")
			if !hasSuffix {
				return false
			}
			hexPart, hasPrefix := strings.CutPrefix(stem, "pack-")
			if !hasPrefix {
				return false
			}
			wantSum, err := object.ParseID(s.format, hexPart)
			if err != nil || !wantSum.IsSet() || cp.PackChecksum() != wantSum {
				return false
			}
		}
	}
	return true
}

// --- Reader-chain provenance and authoritative unwrap helpers ---

const maxReaderChainHops = 65

func sameComparableReader(a, b object.Reader) bool { return object.SameReader(a, b) }

func unwrapAuthoritativeReader(r object.Reader) object.Reader {
	return revision.UnwrapAuthoritativeReader(r)
}

func inspectProvenanceRoot(
	ctx context.Context,
	format object.Format,
	r object.Reader,
) (root object.Reader, hasActiveOverlay bool, err error) {
	return revision.InspectReaderProvenanceRoot(ctx, format, r)
}
