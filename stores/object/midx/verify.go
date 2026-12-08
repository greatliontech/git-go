package objmidx

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/pack"
)

var (
	_ object.PhysicalVerifier          = (*Store)(nil)
	_ object.CompositePhysicalVerifier = (*Store)(nil)
	_ object.MIDXVerifier              = (*Store)(nil)
)

// VerifyPhysical verifies the physical integrity of the active single-file MIDX
// or incremental MIDX chain and its sidecars against pack indexes on disk.
func (s *Store) VerifyPhysical(ctx context.Context) (object.VerifyReport, error) {
	var report object.VerifyReport
	return report, s.verifyActiveDir(ctx, false, &report)
}

// VerifyMIDX verifies the active single-file MIDX or incremental MIDX chain
// against pack indexes in s.packDir, satisfying [object.MIDXVerifier].
func (s *Store) VerifyMIDX(ctx context.Context) (object.VerifyReport, error) {
	return s.VerifyPhysical(ctx)
}

// VerifyCompositePhysical verifies active MIDX reverse-index sidecars without
// reporting an absent multi-pack-index as unavailable, satisfying
// [object.CompositePhysicalVerifier] for composite unions.
func (s *Store) VerifyCompositePhysical(ctx context.Context) (object.VerifyReport, error) {
	var report object.VerifyReport
	return report, s.VerifyActiveReverseIndexesDir(ctx, &report)
}

// VerifyActiveReverseIndexesDir verifies reverse-index sidecars of active MIDX
// layers in s's pack directory, appending findings to report.
func (s *Store) VerifyActiveReverseIndexesDir(ctx context.Context, report *object.VerifyReport) error {
	return s.verifyActiveDir(ctx, true, report)
}

func (s *Store) verifyActiveDir(ctx context.Context, revOnly bool, report *object.VerifyReport) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	addFinding := func(path string, row int, check string, status object.VerificationStatus, exp, obs string) {
		if !revOnly {
			report.Findings = append(report.Findings, object.VerificationFinding{Subject: object.PhysicalSubjectMultiPackIndex, Path: path, IndexRow: row, Check: check, Status: status, Expected: exp, Observed: obs})
		}
	}
	midxPath := s.midxPath()
	if data, err := s.readStorageFile(ctx, midxPath); err == nil {
		return s.verifyLayerDir(ctx, midxPath, data, object.ID{}, 0, nil, revOnly, report)
	} else if isContextErr(err) {
		return err
	} else if !errors.Is(err, os.ErrNotExist) && !revOnly {
		return &object.StorageFailureError{Cause: err}
	}
	chainPath := s.chainPath()
	chainData, err := s.readStorageFile(ctx, chainPath)
	if err != nil {
		if isContextErr(err) {
			return err
		}
		if errors.Is(err, os.ErrNotExist) {
			addFinding(midxPath, -1, "midx-presence", object.StatusUnavailable, "present multi-pack-index or chain", "absent")
			return nil
		}
		if revOnly {
			return nil
		}
		return &object.StorageFailureError{Cause: err}
	}
	cids, pErr := midx.ParseChain(s.format, chainData)
	if pErr != nil {
		addFinding(chainPath, -1, "midx-chain-format", object.StatusDamaged, "valid hexadecimal MIDX chain checksums", pErr.Error())
		return nil
	}
	if len(cids) == 0 {
		addFinding(chainPath, -1, "midx-chain-empty", object.StatusUnavailable, "non-empty MIDX chain", "empty chain")
		return nil
	}
	seenIDs := make(map[object.ID]string)
	var cumObj, cumPacks uint64
	for _, cid := range cids {
		if err := checkContext(ctx); err != nil {
			return err
		}
		lPath := midxLayerPath(s.chainDir(), cid, "midx")
		lBytes, lErr := s.readStorageFile(ctx, lPath)
		if isContextErr(lErr) {
			return lErr
		}
		if errors.Is(lErr, os.ErrNotExist) {
			addFinding(lPath, -1, "midx-layer-presence", object.StatusDamaged, cid.String(), "missing MIDX layer file")
			continue
		} else if lErr != nil {
			if revOnly {
				continue
			}
			return &object.StorageFailureError{Cause: lErr}
		}
		dec, dErr := midx.Decode(s.format, lBytes)
		if err := s.verifyLayerDir(ctx, lPath, lBytes, cid, uint32(cumObj), seenIDs, revOnly, report); err != nil {
			return err
		}
		if dErr == nil {
			if cumObj, cumPacks = cumObj+uint64(dec.Count()), cumPacks+uint64(len(dec.PackNames)); cumObj > math.MaxUint32 || cumPacks > math.MaxUint32 {
				addFinding(lPath, -1, "midx-cumulative-overflow", object.StatusDamaged, "<= 2^32 - 1 cumulative objects and packs", fmt.Sprintf("objects=%d packs=%d", cumObj, cumPacks))
			}
		}
	}
	return nil
}

func (s *Store) verifyLayerDir(ctx context.Context, midxFilePath string, data []byte, expectedChecksum object.ID, precedingObjects uint32, seenCrossLayerIDs map[object.ID]string, revOnly bool, report *object.VerifyReport) error {
	var dec *midx.Decoded
	var err error
	if revOnly {
		dec, err = midx.Decode(s.format, data)
	} else {
		dec, err = midx.VerifyBytes(s.format, data, midxFilePath, report)
	}
	if err != nil {
		return nil
	}
	loadedIndexes := make([]*pack.Index, len(dec.PackNames))
	for pos, pn := range dec.PackNames {
		if err := checkContext(ctx); err != nil {
			return err
		}
		idxName, idxPath := normIdxName(pn), filepath.Join(s.packDir, normIdxName(pn))
		idxBytes, iErr := s.readStorageFile(ctx, idxPath)
		if iErr != nil {
			if isContextErr(iErr) {
				return iErr
			}
			if errors.Is(iErr, os.ErrNotExist) {
				if !revOnly {
					report.Findings = append(report.Findings, object.VerificationFinding{Subject: object.PhysicalSubjectMultiPackIndex, Path: midxFilePath, IndexRow: pos, Check: "midx-pack-presence", Status: object.StatusDamaged, Expected: idxName, Observed: "missing .idx file"})
				}
				continue
			}
			return &object.StorageFailureError{Cause: iErr}
		}
		if idx, decErr := pack.DecodeIndex(s.format, idxBytes); decErr == nil {
			loadedIndexes[pos] = idx
		} else if !revOnly {
			report.Findings = append(report.Findings, object.VerificationFinding{Subject: object.PhysicalSubjectMultiPackIndex, Path: idxPath, IndexRow: pos, Check: "midx-pack-index-decode", Status: object.StatusDamaged, Expected: "valid .idx file", Observed: decErr.Error()})
		}
	}
	revDir := filepath.Dir(midxFilePath)
	if revDir == "." {
		revDir = ""
	}
	revPath := midxLayerPath(revDir, dec.Checksum, "rev")
	revBytes, err := s.readStorageFile(ctx, revPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		if isContextErr(err) {
			return err
		}
		return &object.StorageFailureError{Cause: err}
	}
	return midx.VerifyLayer(ctx, s.format, midxFilePath, revPath, dec, expectedChecksum, precedingObjects, loadedIndexes, revBytes, seenCrossLayerIDs, revOnly, report)
}
