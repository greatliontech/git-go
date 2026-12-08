package midx

import (
	"context"
	"errors"
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
)

// VerifyBytes decodes and validates raw MIDX bytes, recording a damaged
// midx-format finding on report (when non-nil) if data is structurally corrupt.
func VerifyBytes(format object.Format, data []byte, location string, report *object.VerifyReport) (*Decoded, error) {
	dec, err := Decode(format, data)
	if err != nil {
		if report != nil && (errors.Is(err, pack.ErrInvalid) || errors.Is(err, object.ErrCorrupt)) {
			report.Findings = append(report.Findings, object.VerificationFinding{
				Subject:  object.PhysicalSubjectMultiPackIndex,
				Path:     location,
				IndexRow: -1,
				Check:    "midx-format",
				Status:   object.StatusDamaged,
				Expected: "valid MIDX v1/v2",
				Observed: err.Error(),
			})
		}
		return nil, err
	}
	return dec, nil
}

// VerifyLayer verifies a decoded MIDX layer against its expected layer checksum,
// cross-layer uniqueness map, loaded pack indexes, and optional reverse-index sidecar.
func VerifyLayer(
	ctx context.Context,
	format object.Format,
	midxFilePath, revPath string,
	dec *Decoded,
	expectedChecksum object.ID,
	precedingObjects uint32,
	loadedIndexes []*pack.Index,
	revBytes []byte,
	seenCrossLayerIDs map[object.ID]string,
	revOnly bool,
	report *object.VerifyReport,
) error {
	if dec == nil {
		panic("midx: nil Decoded in VerifyLayer is misuse")
	}
	if !format.Valid() {
		return &object.InvalidIDError{Format: format}
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	addFinding := func(p string, row int, id object.ID, off uint64, check string, status object.VerificationStatus, exp, obs string) {
		if report == nil {
			return
		}
		report.Findings = append(report.Findings, object.VerificationFinding{
			Subject:   object.PhysicalSubjectMultiPackIndex,
			Path:      p,
			Offset:    off,
			IndexRow:  row,
			ClaimedID: id,
			Check:     check,
			Status:    status,
			Expected:  exp,
			Observed:  obs,
		})
	}
	if !revOnly && expectedChecksum.IsSet() && dec.Checksum != expectedChecksum {
		addFinding(midxFilePath, -1, object.ID{}, 0, "midx-layer-checksum-association", object.StatusDamaged, expectedChecksum.String(), dec.Checksum.String())
	}
	count := dec.Count()
	if !revOnly {
		for row := range count {
			entry := dec.Entry(row)
			if err := checkContext(ctx); err != nil {
				return err
			}
			if seenCrossLayerIDs != nil {
				if prevLayer, dup := seenCrossLayerIDs[entry.ID]; dup {
					addFinding(midxFilePath, row, entry.ID, 0, "midx-cross-layer-duplicate", object.StatusDamaged, "id unique across MIDX chain layers", fmt.Sprintf("already indexed in %s", prevLayer))
				} else {
					seenCrossLayerIDs[entry.ID] = midxFilePath
				}
			}
			if int(entry.PackIndex) >= len(loadedIndexes) {
				addFinding(midxFilePath, row, entry.ID, 0, "midx-pack-pos", object.StatusDamaged, fmt.Sprintf("< %d", len(loadedIndexes)), fmt.Sprintf("%d", entry.PackIndex))
			} else if idx := loadedIndexes[entry.PackIndex]; idx == nil {
				addFinding(midxFilePath, row, entry.ID, entry.Offset, "midx-entry-offset", object.StatusUnavailable, "loaded pack index", "pack index missing or damaged")
			} else if idxEntry, _, found := idx.Lookup(entry.ID); !found {
				addFinding(midxFilePath, row, entry.ID, entry.Offset, "midx-entry-presence", object.StatusDamaged, fmt.Sprintf("present in %s", dec.PackNames[entry.PackIndex]), "absent from pack index")
			} else if idxEntry.Offset != entry.Offset {
				addFinding(midxFilePath, row, entry.ID, entry.Offset, "midx-entry-offset", object.StatusDamaged, fmt.Sprintf("%d", idxEntry.Offset), fmt.Sprintf("%d", entry.Offset))
			}
		}
	}
	checkReversePermutation := func(targetPath string, revOrder []uint32) bool {
		if len(revOrder) == 0 {
			return true
		}
		firstPackPos := dec.Entry(int(revOrder[0])).PackIndex
		seenPacks, currPack, firstPackCount, prevOff := map[uint32]bool{firstPackPos: true}, firstPackPos, 0, uint64(0)
		for row, midxIdxPos := range revOrder {
			if err := checkContext(ctx); err != nil {
				return false
			}
			entry := dec.Entry(int(midxIdxPos))
			if entry.PackIndex == firstPackPos {
				firstPackCount++
			}
			if entry.PackIndex != currPack && (seenPacks[entry.PackIndex] || (currPack != firstPackPos && entry.PackIndex < currPack)) {
				addFinding(targetPath, row, entry.ID, 0, "midx-reverse-pack-order", object.StatusDamaged, "contiguous pack blocks in pseudo-pack order", fmt.Sprintf("packPos %d after %d", entry.PackIndex, currPack))
				return false
			}
			if entry.PackIndex != currPack {
				seenPacks[entry.PackIndex], currPack, prevOff = true, entry.PackIndex, entry.Offset
			} else if row > 0 && entry.Offset <= prevOff {
				addFinding(targetPath, row, entry.ID, entry.Offset, "midx-reverse-offset-order", object.StatusDamaged, fmt.Sprintf("offset > %d", prevOff), fmt.Sprintf("offset %d", entry.Offset))
				return false
			} else {
				prevOff = entry.Offset
			}
		}
		if !dec.HasBTMP && precedingObjects == 0 && int(firstPackPos) < len(loadedIndexes) && loadedIndexes[firstPackPos] != nil {
			if expected := loadedIndexes[firstPackPos].Count(); firstPackCount != expected {
				addFinding(targetPath, 0, object.ID{}, 0, "midx-reverse-first-pack-range", object.StatusDamaged, fmt.Sprintf("all %d entries of preferred pack %s selected", expected, dec.PackNames[firstPackPos]), fmt.Sprintf("%d entries selected", firstPackCount))
			}
		}
		return true
	}

	var validRevOrder []uint32
	hasValidRevOrder := false

	if len(revBytes) > 0 {
		revOrder, decErr := DecodeReverseIndex(format, revBytes, uint32(count), precedingObjects, dec.Checksum)
		if decErr != nil {
			addFinding(revPath, -1, object.ID{}, 0, "midx-reverse-index", object.StatusDamaged, "valid MIDX .rev matching checksum and permutation", decErr.Error())
		} else {
			validRevOrder = revOrder
			hasValidRevOrder = checkReversePermutation(revPath, revOrder)
			if err := checkContext(ctx); err != nil {
				return err
			}
		}
	}

	if !revOnly && dec.HasRIDX {
		embOrder, embErr := dec.EmbeddedReverseOrder(precedingObjects)
		if embErr != nil {
			addFinding(midxFilePath, -1, object.ID{}, 0, "midx-embedded-ridx", object.StatusDamaged, "valid embedded RIDX permutation", embErr.Error())
		} else if len(revBytes) > 0 && hasValidRevOrder {
			for row := range embOrder {
				if embOrder[row] != validRevOrder[row] {
					addFinding(midxFilePath, row, object.ID{}, 0, "midx-embedded-ridx", object.StatusDamaged, fmt.Sprintf("%d", validRevOrder[row]), fmt.Sprintf("%d", embOrder[row]))
					break
				}
			}
		} else if len(revBytes) == 0 {
			validRevOrder = embOrder
			hasValidRevOrder = checkReversePermutation(midxFilePath, embOrder)
			if err := checkContext(ctx); err != nil {
				return err
			}
		}
	}

	if !revOnly && dec.HasBTMP {
		if hasValidRevOrder {
			if btmpErr := ValidateBitmappedPacks(dec, precedingObjects, validRevOrder); btmpErr != nil {
				addFinding(midxFilePath, -1, object.ID{}, 0, "midx-btmp", object.StatusDamaged, "BTMP chunk consistent with reverse order", btmpErr.Error())
			}
		} else {
			if btmpErr := validateBitmappedPacksWithoutRevOrder(dec, precedingObjects); btmpErr != nil {
				addFinding(midxFilePath, -1, object.ID{}, 0, "midx-btmp", object.StatusDamaged, "BTMP chunk forms contiguous pseudo-pack partition", btmpErr.Error())
			}
		}
	}
	return nil
}
