package bitmap

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/greatliontech/git-go/lib/ewah"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
)

// FindingKind classifies structural and object-correspondence bitmap findings.
type FindingKind string

const (
	// FindingInvalidHeader indicates a truncated or malformed bitmap file header.
	FindingInvalidHeader FindingKind = "invalid-header"
	// FindingChecksumMismatch indicates that the trailing checksum does not match the preceding file bytes.
	FindingChecksumMismatch FindingKind = "checksum-mismatch"
	// FindingMissingFullDAG indicates that the required BITMAP_OPT_FULL_DAG flag is unset.
	FindingMissingFullDAG FindingKind = "missing-full-dag"
	// FindingUnsupportedFlags indicates unknown or unsupported bitmap header option flags.
	FindingUnsupportedFlags FindingKind = "unsupported-flags"
	// FindingAssociationMismatch indicates that the embedded pack or MIDX checksum disagrees with the bound target.
	FindingAssociationMismatch FindingKind = "association-mismatch"
	// FindingInvalidSectionBounds indicates truncated, overlapping, or misaligned bitmap sections.
	FindingInvalidSectionBounds FindingKind = "invalid-section-bounds"
	// FindingInvalidPseudoMerge indicates a malformed pseudo-merge table or entry.
	FindingInvalidPseudoMerge FindingKind = "invalid-pseudo-merge"
	// FindingCorruptEWAH indicates an unreadable or out-of-range EWAH bitmap stream.
	FindingCorruptEWAH FindingKind = "corrupt-ewah"
	// FindingTypePartition indicates overlapping or incomplete commit/tree/blob/tag type bitmaps.
	FindingTypePartition FindingKind = "type-partition"
	// FindingInvalidEntry indicates a commit bitmap entry with an out-of-range bit position or invalid flags.
	FindingInvalidEntry FindingKind = "invalid-entry"
	// FindingDuplicateEntry indicates multiple bitmap entries targeting the same commit position.
	FindingDuplicateEntry FindingKind = "duplicate-entry"
	// FindingInvalidXOROffset indicates an out-of-bounds or cyclic XOR base offset.
	FindingInvalidXOROffset FindingKind = "invalid-xor-offset"
	// FindingInvalidLookupTable indicates a malformed or misordered optional commit lookup table.
	FindingInvalidLookupTable FindingKind = "invalid-lookup-table"
	// FindingObjectMissing indicates that a bitmapped position's object is absent from the object store.
	FindingObjectMissing FindingKind = "object-missing"
	// FindingObjectUnreadable indicates an operational or corruption error reading an object during verification.
	FindingObjectUnreadable FindingKind = "object-unreadable"
	// FindingObjectTypeMismatch indicates that an object's actual kind disagrees with its type-partition bitmap.
	FindingObjectTypeMismatch FindingKind = "object-type-mismatch"
	// FindingReachabilityMismatch indicates that a decoded commit bitmap disagrees with authoritative object reachability.
	FindingReachabilityMismatch FindingKind = "reachability-mismatch"
	// FindingPseudoMergeSetMismatch indicates that a pseudo-merge bitmap disagrees with the union of its member commits.
	FindingPseudoMergeSetMismatch FindingKind = "pseudo-merge-set-mismatch"
)

// Finding describes one structural, association, type-partition, lookup,
// pseudo-merge, or object-reachability inconsistency in a bitmap file.
type Finding struct {
	Kind        FindingKind
	Location    string
	Offset      uint64
	HasOffset   bool
	EntryIndex  int
	CommitID    object.ID
	MissingIDs  []object.ID
	SpuriousIDs []object.ID
	Expected    string
	Observed    string
	Detail      string
}

// VerifyReport holds the result of bitmap structural and/or object-closure
// verification.
type VerifyReport struct {
	Absent        bool
	ExaminedFiles []string
	Findings      []Finding
}

// StoreVerifier is implemented by object stores that support read-only bitmap
// verification against authoritative objects.
type StoreVerifier interface {
	VerifyBitmaps(ctx context.Context) (VerifyReport, error)
}

// Clean reports whether verification found zero inconsistencies.
func (r VerifyReport) Clean() bool {
	return len(r.Findings) == 0
}

// VerifyBytes checks all structural, envelope, checksum, association, EWAH,
// type-partition, lookup-table, and pseudo-merge invariants on data against the
// tip layer of space, returning findings as data rather than failing on bitmap
// corruption.
func VerifyBytes(space *PositionSpace, data []byte, location string) (VerifyReport, error) {
	if space == nil {
		return VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "bitmap.PositionSpace",
			Subject:    "bitmap.VerifyBytes",
		}
	}
	return VerifyLayerBytes(space, space.NumLayers()-1, data, location)
}

// VerifyLayerBytes checks all structural and wire invariants on data against
// layerIdx of space, returning findings as data.
func VerifyLayerBytes(space *PositionSpace, layerIdx int, data []byte, location string) (VerifyReport, error) {
	if space == nil {
		return VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "bitmap.PositionSpace",
			Subject:    "bitmap.VerifyLayerBytes",
		}
	}
	if !space.Format().Valid() {
		return VerifyReport{}, &object.InvalidIDError{Format: space.Format()}
	}
	if layerIdx < 0 || layerIdx >= space.NumLayers() {
		return VerifyReport{}, &InvalidOptionsError{
			Option: "LayerIndex",
			Value:  fmt.Sprintf("%d", layerIdx),
			Reason: fmt.Sprintf("layer index out of range [0, %d)", space.NumLayers()),
		}
	}
	if location == "" {
		location = space.Layer(layerIdx).Location
	}
	var examined []string
	if location != "" {
		examined = []string{location}
	}
	findings, _, err := decodeAndValidateLayer(space, layerIdx, bytes.Clone(data), location, false)
	if err != nil {
		return VerifyReport{}, err
	}
	return VerifyReport{
		ExaminedFiles: examined,
		Findings:      findings,
	}, nil
}

// VerifyFile runs structural verification over an already-opened [File].
func VerifyFile(f *File) (VerifyReport, error) {
	if f == nil {
		return VerifyReport{Absent: true}, nil
	}
	return VerifyLayerBytes(f.space, f.layerIdx, f.data, f.location)
}

// VerifyFamily runs structural verification across all layers of fam.
func VerifyFamily(fam *Family) (VerifyReport, error) {
	if fam == nil || len(fam.layers) == 0 {
		return VerifyReport{Absent: true}, nil
	}
	var rep VerifyReport
	for i, lf := range fam.layers {
		sub, err := VerifyLayerBytes(fam.space, i, lf.data, lf.location)
		if err != nil {
			return VerifyReport{}, err
		}
		rep.ExaminedFiles = append(rep.ExaminedFiles, sub.ExaminedFiles...)
		rep.Findings = append(rep.Findings, sub.Findings...)
	}
	return rep, nil
}

// VerifyBytesAgainstObjects runs full structural verification on data against
// the tip layer of space and, when the layer's bitsets are structurally
// decodable, also verifies type bitmaps, ordinary entries, and pseudo-merges
// against authoritative object reachability in objs.
func VerifyBytesAgainstObjects(
	ctx context.Context,
	space *PositionSpace,
	data []byte,
	location string,
	objs object.Reader,
) (VerifyReport, error) {
	if ctx == nil {
		panic("bitmap: nil context.Context is misuse")
	}
	if space == nil {
		return VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "bitmap.PositionSpace",
			Subject:    "bitmap.VerifyBytesAgainstObjects",
		}
	}
	if objs == nil {
		return VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "bitmap.VerifyBytesAgainstObjects",
		}
	}
	format := space.Format()
	if !format.Valid() {
		return VerifyReport{}, &object.InvalidIDError{Format: format}
	}
	if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format().Valid() && f.Format() != format {
		return VerifyReport{}, &object.FormatMismatchError{
			Expected: format,
			Actual:   f.Format(),
		}
	}
	if err := ctx.Err(); err != nil {
		return VerifyReport{}, err
	}

	tipLayer := space.NumLayers() - 1
	if location == "" {
		location = space.Layer(tipLayer).Location
	}
	var examined []string
	if location != "" {
		examined = []string{location}
	}

	findings, f, err := decodeAndValidateLayer(space, tipLayer, bytes.Clone(data), location, false)
	if err != nil {
		return VerifyReport{}, err
	}
	rep := VerifyReport{
		ExaminedFiles: examined,
		Findings:      findings,
	}
	if f == nil {
		return rep, nil
	}
	fam := &Family{
		space:  space,
		layers: []*File{f},
	}
	setFindings, err := verifyFamilyAgainstAuthoritative(ctx, fam, objs, len(rep.Findings) == 0 && space.NumLayers() == 1)
	if err != nil {
		return VerifyReport{}, err
	}
	rep.Findings = append(rep.Findings, setFindings...)
	return rep, nil
}

// VerifyChainBytes checks all structural, envelope, checksum, association,
// cross-layer commit-bit, EWAH, type-partition, lookup-table, and pseudo-merge
// invariants across layerBytes (ordered oldest base layer first to newest tip
// layer last) against space, returning findings as data.
func VerifyChainBytes(
	space *PositionSpace,
	layerBytes [][]byte,
	locations []string,
) (VerifyReport, error) {
	rep, _, _, err := verifyChainStructural(space, "bitmap.VerifyChainBytes", layerBytes, locations)
	return rep, err
}

// VerifyChainBytesAgainstObjects runs full structural verification across all
// layers in layerBytes against space and, for all layers whose bitsets safely
// decoded, also verifies type bitmaps, ordinary entries, and pseudo-merges
// against authoritative object reachability in objs even when non-framing
// structural findings are present.
func VerifyChainBytesAgainstObjects(
	ctx context.Context,
	space *PositionSpace,
	layerBytes [][]byte,
	locations []string,
	objs object.Reader,
) (VerifyReport, error) {
	if ctx == nil {
		panic("bitmap: nil context.Context is misuse")
	}
	if space == nil {
		return VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "bitmap.PositionSpace",
			Subject:    "bitmap.VerifyChainBytesAgainstObjects",
		}
	}
	if objs == nil {
		return VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "bitmap.VerifyChainBytesAgainstObjects",
		}
	}
	format := space.Format()
	if !format.Valid() {
		return VerifyReport{}, &object.InvalidIDError{Format: format}
	}
	if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format().Valid() && f.Format() != format {
		return VerifyReport{}, &object.FormatMismatchError{
			Expected: format,
			Actual:   f.Format(),
		}
	}
	if len(layerBytes) != space.NumLayers() {
		return VerifyReport{}, &InvalidOptionsError{
			Option: "LayerBytes",
			Value:  fmt.Sprintf("%d", len(layerBytes)),
			Reason: fmt.Sprintf("supplied %d bitmap layers, expected %d", len(layerBytes), space.NumLayers()),
		}
	}
	if err := ctx.Err(); err != nil {
		return VerifyReport{}, err
	}

	rep, decodedFiles, allDecoded, err := verifyChainStructural(space, "bitmap.VerifyChainBytesAgainstObjects", layerBytes, locations)
	if err != nil {
		return VerifyReport{}, err
	}
	var usable []*File
	for _, lf := range decodedFiles {
		if lf != nil {
			usable = append(usable, lf)
		}
	}
	if len(usable) == 0 {
		return rep, nil
	}
	fam := &Family{
		space:  space,
		layers: usable,
	}
	allowMark := allDecoded && len(usable) == space.NumLayers() && len(rep.Findings) == 0
	setFindings, err := verifyFamilyAgainstAuthoritative(ctx, fam, objs, allowMark)
	if err != nil {
		return VerifyReport{}, err
	}
	rep.Findings = append(rep.Findings, setFindings...)
	return rep, nil
}

func verifyChainStructural(
	space *PositionSpace,
	subject string,
	layerBytes [][]byte,
	locations []string,
) (VerifyReport, []*File, bool, error) {
	if space == nil {
		return VerifyReport{}, nil, false, &object.CapabilityUnavailableError{
			Capability: "bitmap.PositionSpace",
			Subject:    subject,
		}
	}
	if !space.Format().Valid() {
		return VerifyReport{}, nil, false, &object.InvalidIDError{Format: space.Format()}
	}
	if len(layerBytes) != space.NumLayers() {
		return VerifyReport{}, nil, false, &InvalidOptionsError{
			Option: "LayerBytes",
			Value:  fmt.Sprintf("%d", len(layerBytes)),
			Reason: fmt.Sprintf("supplied %d bitmap layers, expected %d", len(layerBytes), space.NumLayers()),
		}
	}

	var rep VerifyReport
	decoded := make([]*File, len(layerBytes))
	allDecoded := true
	for i, raw := range layerBytes {
		var loc string
		if i < len(locations) {
			loc = locations[i]
		}
		if loc == "" {
			loc = space.Layer(i).Location
		}
		if loc != "" {
			rep.ExaminedFiles = append(rep.ExaminedFiles, loc)
		}
		findings, f, err := decodeAndValidateLayer(space, i, bytes.Clone(raw), loc, false)
		if err != nil {
			return VerifyReport{}, nil, false, err
		}
		rep.Findings = append(rep.Findings, findings...)
		decoded[i] = f
		if f == nil {
			allDecoded = false
		}
	}

	// Check cross-layer commit-bit references (< baseObjects) wherever both layers decoded.
	for i, lf := range decoded {
		if lf == nil || i == 0 {
			continue
		}
		for _, ent := range lf.entries {
			if ent.CommitBitPos < lf.baseObjects {
				baseIdx, _, ok := space.layerForGlobalPos(ent.CommitBitPos)
				if !ok || baseIdx >= i || (decoded[baseIdx] != nil && !decoded[baseIdx].commits.Get(uint64(ent.CommitBitPos))) {
					rep.Findings = append(rep.Findings, Finding{
						Kind:       FindingInvalidEntry,
						Location:   lf.location,
						Offset:     ent.Offset,
						HasOffset:  true,
						EntryIndex: int(ent.EntryIndex),
						CommitID:   ent.CommitID,
						Detail:     fmt.Sprintf("ordinary entry %d references non-commit base bit %d", ent.EntryIndex, ent.CommitBitPos),
					})
				}
			}
		}
		for pIdx, pm := range lf.pseudoMerges {
			pm.Commits.EachBit(func(bit uint64) bool {
				if bit < uint64(lf.baseObjects) {
					baseIdx, _, ok := space.layerForGlobalPos(uint32(bit))
					if !ok || baseIdx >= i || (decoded[baseIdx] != nil && !decoded[baseIdx].commits.Get(bit)) {
						rep.Findings = append(rep.Findings, Finding{
							Kind:       FindingInvalidPseudoMerge,
							Location:   lf.location,
							Offset:     pm.CommitsOffset,
							HasOffset:  true,
							EntryIndex: pIdx,
							Detail:     fmt.Sprintf("pseudo-merge %d references non-commit base bit %d", pm.Index, bit),
						})
						return false
					}
				}
				return true
			})
		}
	}

	return rep, decoded, allDecoded, nil
}

// VerifySets verifies that every type bitmap, ordinary commit entry, and
// pseudo-merge pair in src matches full object-link reachability in the
// authoritative reader beneath objs.
func VerifySets(
	ctx context.Context,
	src Source,
	objs object.Reader,
) (VerifyReport, error) {
	if ctx == nil {
		panic("bitmap: nil context.Context is misuse")
	}
	if fn, ok := src.(SourceFunc); ok && fn == nil {
		src = nil
	}
	if src == nil {
		return VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "bitmap.Source",
			Subject:    "bitmap.VerifySets",
		}
	}
	if objs == nil {
		return VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "bitmap.VerifySets",
		}
	}
	var objsFmt object.Format
	if f, ok := object.UnwrapAs[object.Formatter](objs); ok {
		objsFmt = f.Format()
		if objsFmt != object.FormatUnset && !objsFmt.Valid() {
			return VerifyReport{}, &object.InvalidIDError{Format: objsFmt}
		}
	}
	if sf, ok := src.(object.Formatter); ok && sf.Format().Valid() && objsFmt.Valid() && sf.Format() != objsFmt {
		return VerifyReport{}, &object.FormatMismatchError{
			Expected: objsFmt,
			Actual:   sf.Format(),
		}
	}
	if err := ctx.Err(); err != nil {
		return VerifyReport{}, err
	}

	fam, err := src.BitmapFamily(ctx)
	if err != nil {
		return VerifyReport{}, err
	}
	if fam == nil || len(fam.layers) == 0 {
		return VerifyReport{Absent: true}, nil
	}
	if objsFmt.Valid() && fam.Format() != objsFmt {
		return VerifyReport{}, &object.FormatMismatchError{
			Expected: objsFmt,
			Actual:   fam.Format(),
		}
	}

	var rep VerifyReport
	for _, lf := range fam.layers {
		if lf.location != "" {
			rep.ExaminedFiles = append(rep.ExaminedFiles, lf.location)
		}
	}
	structRep, err := VerifyFamily(fam)
	if err != nil {
		return VerifyReport{}, err
	}
	rep.Findings = append(rep.Findings, structRep.Findings...)

	setFindings, err := verifyFamilyAgainstAuthoritative(ctx, fam, objs, len(rep.Findings) == 0)
	if err != nil {
		return VerifyReport{}, err
	}
	rep.Findings = append(rep.Findings, setFindings...)
	return rep, nil
}

func verifyFamilyAgainstAuthoritative(
	ctx context.Context,
	fam *Family,
	objs object.Reader,
	allowMarkVerified bool,
) ([]Finding, error) {
	auth := unwrapAuthoritativeReader(objs)
	space := fam.space
	var findings []Finding
	missingReported := make(map[object.ID]bool)

	// 1. Verify every indexed object's presence and kind against the layer's type bitmaps.
	for _, lf := range fam.layers {
		for localBit := uint32(0); localBit < lf.localCount; localBit++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			globalBit := lf.baseObjects + localBit
			id, ok := space.IDAtBit(globalBit)
			if !ok {
				continue
			}
			var wantKind object.Kind
			switch {
			case lf.commits.Get(uint64(globalBit)):
				wantKind = object.KindCommit
			case lf.trees.Get(uint64(globalBit)):
				wantKind = object.KindTree
			case lf.blobs.Get(uint64(globalBit)):
				wantKind = object.KindBlob
			case lf.tags.Get(uint64(globalBit)):
				wantKind = object.KindTag
			default:
				continue
			}

			obj, oErr := auth.Object(ctx, id)
			if oErr != nil {
				if errors.Is(oErr, context.Canceled) || errors.Is(oErr, context.DeadlineExceeded) {
					return nil, oErr
				}
				if errors.Is(oErr, object.ErrNotFound) || errors.Is(oErr, promisor.ErrPromised) {
					missingReported[id] = true
					findings = append(findings, Finding{
						Kind:       FindingObjectMissing,
						Location:   lf.location,
						EntryIndex: -1,
						CommitID:   id,
						MissingIDs: []object.ID{id},
						Expected:   wantKind.String(),
						Observed:   "missing",
						Detail:     fmt.Sprintf("bitmapped %s object %s (bit %d) is missing from authoritative object source", wantKind, id, globalBit),
					})
					continue
				}
				var corrErr *object.CorruptError
				if errors.As(oErr, &corrErr) {
					findings = append(findings, Finding{
						Kind:       FindingObjectUnreadable,
						Location:   lf.location,
						EntryIndex: -1,
						CommitID:   id,
						Expected:   wantKind.String(),
						Observed:   oErr.Error(),
						Detail:     fmt.Sprintf("bitmapped object %s is corrupt in object source: %v", id, oErr),
					})
					continue
				}
				return nil, object.AttachSourceErrorID(id, oErr)
			}

			if obj.Kind() != wantKind {
				findings = append(findings, Finding{
					Kind:       FindingObjectTypeMismatch,
					Location:   lf.location,
					EntryIndex: -1,
					CommitID:   id,
					Expected:   wantKind.String(),
					Observed:   obj.Kind().String(),
					Detail:     fmt.Sprintf("object %s at bit %d has kind %s in store, %s in type bitmap", id, globalBit, obj.Kind(), wantKind),
				})
			}
		}
	}

	// 2. Compute authoritative closures and compare every ordinary entry and pseudo-merge pair.
	acc := newAuthoritativeClosureCache(auth, missingReported)

	for _, lf := range fam.layers {
		for idx, ent := range lf.entries {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			wantSet, extraFindings, cErr := acc.commitReachableIDs(ctx, lf.location, idx, ent.CommitID)
			if cErr != nil {
				return nil, cErr
			}
			findings = append(findings, extraFindings...)

			gotBM := lf.resolveEntryBitmap(uint32(idx))
			missingIDs, spuriousIDs := diffReachabilityBitmap(space, gotBM, wantSet)
			if len(missingIDs) > 0 || len(spuriousIDs) > 0 {
				findings = append(findings, Finding{
					Kind:        FindingReachabilityMismatch,
					Location:    lf.location,
					Offset:      ent.Offset,
					HasOffset:   true,
					EntryIndex:  idx,
					CommitID:    ent.CommitID,
					MissingIDs:  missingIDs,
					SpuriousIDs: spuriousIDs,
					Detail: fmt.Sprintf(
						"ordinary entry %d (%s) reachability mismatch: %d missing, %d spurious",
						idx, ent.CommitID, len(missingIDs), len(spuriousIDs),
					),
				})
			}
		}

		for pIdx, pm := range lf.pseudoMerges {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			unionWant := make(map[object.ID]struct{})
			var firstMember object.ID
			var pmErr error
			pm.Commits.EachBit(func(bit uint64) bool {
				mcid, ok := space.IDAtBit(uint32(bit))
				if !ok {
					return true
				}
				if !firstMember.IsSet() {
					firstMember = mcid
				}
				cSet, extraFindings, cErr := acc.commitReachableIDs(ctx, lf.location, pIdx, mcid)
				if cErr != nil {
					pmErr = cErr
					return false
				}
				findings = append(findings, extraFindings...)
				for id := range cSet {
					unionWant[id] = struct{}{}
				}
				return true
			})
			if pmErr != nil {
				return nil, pmErr
			}
			missingIDs, spuriousIDs := diffReachabilityBitmap(space, pm.Objects, unionWant)
			if len(missingIDs) > 0 || len(spuriousIDs) > 0 {
				findings = append(findings, Finding{
					Kind:        FindingPseudoMergeSetMismatch,
					Location:    lf.location,
					Offset:      pm.Offset,
					HasOffset:   true,
					EntryIndex:  pIdx,
					CommitID:    firstMember,
					MissingIDs:  missingIDs,
					SpuriousIDs: spuriousIDs,
					Detail: fmt.Sprintf(
						"pseudo-merge %d object union mismatch: %d missing, %d spurious",
						pIdx, len(missingIDs), len(spuriousIDs),
					),
				})
			}
		}
	}

	if allowMarkVerified && len(findings) == 0 {
		authRoot, hasOverlay, err := inspectProvenanceRoot(ctx, fam.Format(), auth)
		if err != nil {
			return nil, err
		}
		if !hasOverlay && authRoot != nil {
			fam.markVerifiedForReader(authRoot)
		}
	}

	return findings, nil
}

func diffReachabilityBitmap(
	space *PositionSpace,
	gotBM *ewah.Bitmap,
	wantSet map[object.ID]struct{},
) (missing []object.ID, spurious []object.ID) {
	seenInBM := make(map[object.ID]struct{}, len(wantSet))
	gotBM.EachBit(func(bit uint64) bool {
		id, ok := space.IDAtBit(uint32(bit))
		if !ok {
			return true
		}
		seenInBM[id] = struct{}{}
		if _, wanted := wantSet[id]; !wanted {
			spurious = append(spurious, id)
		}
		return true
	})
	for id := range wantSet {
		if _, present := seenInBM[id]; !present {
			missing = append(missing, id)
		}
	}
	object.SortIDs(missing)
	object.SortIDs(spurious)
	return missing, spurious
}

type authoritativeClosureCache struct {
	auth            object.Reader
	missingReported map[object.ID]bool
	commitSets      map[object.ID]map[object.ID]struct{}
	treeSets        map[object.ID]map[object.ID]struct{}
}

func newAuthoritativeClosureCache(auth object.Reader, missingReported map[object.ID]bool) *authoritativeClosureCache {
	return &authoritativeClosureCache{
		auth:            auth,
		missingReported: missingReported,
		commitSets:      make(map[object.ID]map[object.ID]struct{}),
		treeSets:        make(map[object.ID]map[object.ID]struct{}),
	}
}

func (c *authoritativeClosureCache) commitReachableIDs(
	ctx context.Context,
	location string,
	entryIdx int,
	commitID object.ID,
) (map[object.ID]struct{}, []Finding, error) {
	if cached, ok := c.commitSets[commitID]; ok {
		return cached, nil, nil
	}

	var findings []Finding
	type frame struct {
		id       object.ID
		commit   object.Commit
		parents  []object.Commit
		expanded bool
	}

	stack := []frame{{id: commitID}}
	inStack := make(map[object.ID]bool)

	for len(stack) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		top := &stack[len(stack)-1]
		if _, ok := c.commitSets[top.id]; ok {
			delete(inStack, top.id)
			stack = stack[:len(stack)-1]
			continue
		}

		if !top.expanded {
			if inStack[top.id] {
				stack = stack[:len(stack)-1]
				continue
			}
			obj, err := c.auth.Object(ctx, top.id)
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return nil, nil, err
				}
				if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
					if !c.missingReported[top.id] {
						c.missingReported[top.id] = true
						findings = append(findings, Finding{
							Kind:       FindingObjectMissing,
							Location:   location,
							EntryIndex: entryIdx,
							CommitID:   top.id,
							MissingIDs: []object.ID{top.id},
							Expected:   object.KindCommit.String(),
							Observed:   "missing",
							Detail:     fmt.Sprintf("reachable commit %s is missing from object source", top.id),
						})
					}
					c.commitSets[top.id] = map[object.ID]struct{}{top.id: {}}
					stack = stack[:len(stack)-1]
					continue
				}
				var corrErr *object.CorruptError
				if errors.As(err, &corrErr) {
					findings = append(findings, Finding{
						Kind:       FindingObjectUnreadable,
						Location:   location,
						EntryIndex: entryIdx,
						CommitID:   top.id,
						Expected:   object.KindCommit.String(),
						Observed:   err.Error(),
						Detail:     err.Error(),
					})
					c.commitSets[top.id] = map[object.ID]struct{}{top.id: {}}
					stack = stack[:len(stack)-1]
					continue
				}
				return nil, nil, object.AttachSourceErrorID(top.id, err)
			}
			if obj.Kind() != object.KindCommit {
				findings = append(findings, Finding{
					Kind:       FindingObjectTypeMismatch,
					Location:   location,
					EntryIndex: entryIdx,
					CommitID:   top.id,
					Expected:   object.KindCommit.String(),
					Observed:   obj.Kind().String(),
					Detail:     fmt.Sprintf("expected commit %s, found %s", top.id, obj.Kind()),
				})
				c.commitSets[top.id] = map[object.ID]struct{}{top.id: {}}
				stack = stack[:len(stack)-1]
				continue
			}
			cm := object.BindReader(obj, c.auth).(object.Commit)
			parents, pErr := cm.Parents(ctx)
			if pErr != nil {
				var corrErr *object.CorruptError
				if errors.As(pErr, &corrErr) {
					findings = append(findings, Finding{
						Kind:       FindingObjectUnreadable,
						Location:   location,
						EntryIndex: entryIdx,
						CommitID:   top.id,
						Detail:     pErr.Error(),
					})
					c.commitSets[top.id] = map[object.ID]struct{}{top.id: {}}
					stack = stack[:len(stack)-1]
					continue
				}
				return nil, nil, object.AttachSourceErrorID(top.id, pErr)
			}
			top.commit = cm
			top.parents = parents
			top.expanded = true
			inStack[top.id] = true

			for _, p := range parents {
				pid := p.ID()
				if _, done := c.commitSets[pid]; done {
					continue
				}
				if inStack[pid] {
					continue
				}
				stack = append(stack, frame{id: pid})
			}
			continue
		}

		res := map[object.ID]struct{}{top.id: {}}
		for _, p := range top.parents {
			for id := range c.commitSets[p.ID()] {
				res[id] = struct{}{}
			}
		}

		rootTree, tErr := top.commit.Tree(ctx)
		if tErr != nil {
			if errors.Is(tErr, context.Canceled) || errors.Is(tErr, context.DeadlineExceeded) {
				return nil, nil, tErr
			}
			findings = append(findings, Finding{
				Kind:       FindingObjectUnreadable,
				Location:   location,
				EntryIndex: entryIdx,
				CommitID:   top.id,
				Detail:     fmt.Sprintf("failed reading root tree of commit %s: %v", top.id, tErr),
			})
		} else {
			tSet, tFind, treeErr := c.treeReachableIDs(ctx, location, entryIdx, rootTree.ID(), make(map[object.ID]bool))
			if treeErr != nil {
				return nil, nil, treeErr
			}
			findings = append(findings, tFind...)
			for id := range tSet {
				res[id] = struct{}{}
			}
		}

		c.commitSets[top.id] = res
		delete(inStack, top.id)
		stack = stack[:len(stack)-1]
	}

	return c.commitSets[commitID], findings, nil
}

func (c *authoritativeClosureCache) treeReachableIDs(
	ctx context.Context,
	location string,
	entryIdx int,
	treeID object.ID,
	activeTrees map[object.ID]bool,
) (map[object.ID]struct{}, []Finding, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if cached, ok := c.treeSets[treeID]; ok {
		return cached, nil, nil
	}
	if activeTrees[treeID] {
		return map[object.ID]struct{}{treeID: {}}, nil, nil
	}

	var findings []Finding
	obj, err := c.auth.Object(ctx, treeID)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, err
		}
		if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
			if !c.missingReported[treeID] {
				c.missingReported[treeID] = true
				findings = append(findings, Finding{
					Kind:       FindingObjectMissing,
					Location:   location,
					EntryIndex: entryIdx,
					CommitID:   treeID,
					MissingIDs: []object.ID{treeID},
					Expected:   object.KindTree.String(),
					Observed:   "missing",
					Detail:     fmt.Sprintf("reachable tree %s is missing from object source", treeID),
				})
			}
			return map[object.ID]struct{}{treeID: {}}, findings, nil
		}
		return nil, nil, object.AttachSourceErrorID(treeID, err)
	}
	if obj.Kind() != object.KindTree {
		findings = append(findings, Finding{
			Kind:       FindingObjectTypeMismatch,
			Location:   location,
			EntryIndex: entryIdx,
			CommitID:   treeID,
			Expected:   object.KindTree.String(),
			Observed:   obj.Kind().String(),
			Detail:     fmt.Sprintf("expected tree %s, found %s", treeID, obj.Kind()),
		})
		return map[object.ID]struct{}{treeID: {}}, findings, nil
	}

	entries, eErr := object.BindReader(obj, c.auth).(object.Tree).Entries(ctx)
	if eErr != nil {
		var corrErr *object.CorruptError
		if errors.As(eErr, &corrErr) {
			findings = append(findings, Finding{
				Kind:       FindingObjectUnreadable,
				Location:   location,
				EntryIndex: entryIdx,
				CommitID:   treeID,
				Detail:     eErr.Error(),
			})
			return map[object.ID]struct{}{treeID: {}}, findings, nil
		}
		return nil, nil, object.AttachSourceErrorID(treeID, eErr)
	}

	activeTrees[treeID] = true
	res := map[object.ID]struct{}{treeID: {}}

	for _, entry := range entries {
		if entry.Mode() == object.ModeGitlink {
			continue
		}
		childID := entry.TargetID()
		if entry.Mode() == object.ModeDir {
			subSet, subFind, subErr := c.treeReachableIDs(ctx, location, entryIdx, childID, activeTrees)
			if subErr != nil {
				delete(activeTrees, treeID)
				return nil, nil, subErr
			}
			findings = append(findings, subFind...)
			for id := range subSet {
				res[id] = struct{}{}
			}
			continue
		}

		res[childID] = struct{}{}
		bObj, bErr := c.auth.Object(ctx, childID)
		if bErr != nil {
			if errors.Is(bErr, context.Canceled) || errors.Is(bErr, context.DeadlineExceeded) {
				delete(activeTrees, treeID)
				return nil, nil, bErr
			}
			if errors.Is(bErr, object.ErrNotFound) || errors.Is(bErr, promisor.ErrPromised) {
				if !c.missingReported[childID] {
					c.missingReported[childID] = true
					findings = append(findings, Finding{
						Kind:       FindingObjectMissing,
						Location:   location,
						EntryIndex: entryIdx,
						CommitID:   childID,
						MissingIDs: []object.ID{childID},
						Expected:   object.KindBlob.String(),
						Observed:   "missing",
						Detail:     fmt.Sprintf("reachable blob %s is missing from object source", childID),
					})
				}
				continue
			}
			delete(activeTrees, treeID)
			return nil, nil, object.AttachSourceErrorID(childID, bErr)
		}
		if bObj.Kind() != object.KindBlob {
			findings = append(findings, Finding{
				Kind:       FindingObjectTypeMismatch,
				Location:   location,
				EntryIndex: entryIdx,
				CommitID:   childID,
				Expected:   object.KindBlob.String(),
				Observed:   bObj.Kind().String(),
				Detail:     fmt.Sprintf("expected blob %s, found %s", childID, bObj.Kind()),
			})
		}
	}

	delete(activeTrees, treeID)
	c.treeSets[treeID] = res
	return res, findings, nil
}
