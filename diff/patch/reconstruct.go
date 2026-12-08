package patch

import (
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
)

// ReconstructionStatus describes whether patch data suffices for byte-exact
// content reconstruction or represents a normalized, lossy, or review-only
// projection.
type ReconstructionStatus uint8

const (
	// ReconstructionUnknown indicates that byte-exact reconstruction is not
	// established (e.g., wire-only parsed patch without provenance metadata).
	ReconstructionUnknown ReconstructionStatus = iota
	// ReconstructionByteExact indicates that all text hunks and binary payloads
	// were constructed from exact unnormalized content with complete byte/line
	// mappings and zero suppressed edits.
	ReconstructionByteExact
	// ReconstructionLossyOrNormalized indicates that whitespace normalization,
	// suppressed edits, text conversion, inbound worktree conversion, binary
	// notice omission, or uncompared sequence gaps prevent an unestablished
	// byte-exact claim.
	ReconstructionLossyOrNormalized
	// ReconstructionReviewOnly indicates review-only entries (such as unmerged
	// path notices).
	ReconstructionReviewOnly
)

// ReconstructionFileMetadata supplies original non-wire semantic provenance for
// a single FilePatch during Parse so that lossy or non-injective wire
// projections (abbreviated IDs, rounded percentages, omitted modes/IDs on exact
// renames, and split type-change sections) can be restored.
type ReconstructionFileMetadata struct {
	Diff           diff.TreeDifference
	Stage          StageProvenance
	Reconstruction ReconstructionStatus
	OldSize        uint64
	NewSize        uint64
	HasSizes       bool
	Hunks          []Hunk
	Binary         BinaryPatch
	HasBinary      bool
}

// ReconstructionMetadata supplies non-wire provenance and resolved options to
// Parse for full semantic round-tripping.
type ReconstructionMetadata struct {
	Format          object.Format
	ResolvedOptions ResolvedPatchOptions
	Stage           StageProvenance
	Reconstruction  ReconstructionStatus
	Files           []ReconstructionFileMetadata
}

// ExtractReconstructionMetadata extracts the non-wire semantic provenance and
// resolved options from p so that Parse(ctx, wireBytes,
// ParseOptions{Reconstruction: &meta}) can restore full semantic equivalence
// across lossy or non-injective wire projections.
func ExtractReconstructionMetadata(p Patch) ReconstructionMetadata {
	files := make([]ReconstructionFileMetadata, len(p.Files))
	for i, fp := range p.Files {
		files[i] = ReconstructionFileMetadata{
			Diff:           fp.Diff,
			Stage:          fp.Stage,
			Reconstruction: fp.Reconstruction,
			OldSize:        fp.OldSize,
			NewSize:        fp.NewSize,
			HasSizes:       fp.HasSizes,
			Hunks:          cloneFilePatch(fp).Hunks,
			Binary:         fp.Binary,
			HasBinary:      fp.HasBinaryPayload,
		}
	}
	return ReconstructionMetadata{
		Format:          p.Format,
		ResolvedOptions: p.ResolvedOptions,
		Stage:           p.Stage,
		Reconstruction:  p.Reconstruction,
		Files:           files,
	}
}

func applyReconstructionMetadata(p Patch, meta ReconstructionMetadata) (Patch, error) {
	if meta.Format.Valid() && p.Format.Valid() && meta.Format != p.Format {
		return Patch{}, &InvalidPatchOptionsError{
			Option: "Reconstruction.Format",
			Role:   "reconstruction_metadata",
			Value:  meta.Format.String(),
			Reason: fmt.Sprintf("reconstruction format %s conflicts with parse format %s", meta.Format, p.Format),
		}
	}
	if !p.Format.Valid() && meta.Format.Valid() {
		p.Format = meta.Format
	}

	// Check if split type-change sections in p.Files correspond to single
	// StatusTypeChanged entries in meta.Files.
	if len(meta.Files) > 0 {
		mergedFiles, err := mergeAndValidateReconstructionFiles(p.Files, meta.Files)
		if err != nil {
			return Patch{}, err
		}
		p.Files = mergedFiles
	}

	if meta.ResolvedOptions.Known {
		p.OptionsKnown = true
		p.ResolvedOptions = meta.ResolvedOptions
	}
	if meta.Stage.Available {
		p.Stage = meta.Stage
	}
	if meta.Reconstruction != ReconstructionUnknown {
		p.Reconstruction = meta.Reconstruction
	}
	return p, nil
}

func mergeAndValidateReconstructionFiles(
	parsed []FilePatch,
	metaFiles []ReconstructionFileMetadata,
) ([]FilePatch, error) {
	out := make([]FilePatch, 0, len(metaFiles))
	pIdx := 0
	for mIdx, mf := range metaFiles {
		// A content-only change whose hunks were all suppressed emits no section on the
		// wire.
		if pIdx >= len(parsed) {
			if canOmitOnWire(mf) {
				out = append(out, restoreOmittedFilePatch(mf))
				continue
			}
			return nil, &InvalidPatchOptionsError{
				Option: fmt.Sprintf("Reconstruction.Files[%d]", mIdx),
				Role:   "reconstruction_metadata",
				Value:  diff.EffectivePath(mf.Diff),
				Reason: "parsed wire patch has fewer sections than supplied reconstruction metadata",
			}
		}

		// Handle StatusTypeChanged split into two sections (deletion + addition) on the
		// wire.
		if mf.Diff.Status == diff.StatusTypeChanged &&
			pIdx+1 < len(parsed) &&
			parsed[pIdx].Diff.Status == diff.StatusDeleted &&
			parsed[pIdx+1].Diff.Status == diff.StatusAdded &&
			parsed[pIdx].Diff.Old.Path == mf.Diff.Old.Path &&
			parsed[pIdx+1].Diff.New.Path == mf.Diff.New.Path {
			delHalf := parsed[pIdx]
			addHalf := parsed[pIdx+1]
			if err := verifySideCompatible("Old", delHalf.Diff.Old, mf.Diff.Old); err != nil {
				return nil, err
			}
			if err := verifySideCompatible("New", addHalf.Diff.New, mf.Diff.New); err != nil {
				return nil, err
			}
			fp := FilePatch{
				Diff:            mf.Diff,
				Stage:           mf.Stage,
				Reconstruction:  mf.Reconstruction,
				TypeChangeSplit: true,
				SplitHalves:     []FilePatch{delHalf, addHalf},
				OldAbbrev:       delHalf.OldAbbrev,
				NewAbbrev:       addHalf.NewAbbrev,
				OldAbbrevLen:    delHalf.OldAbbrevLen,
				NewAbbrevLen:    addHalf.NewAbbrevLen,
			}
			out = append(out, fp)
			pIdx += 2
			continue
		}

		cur := parsed[pIdx]
		if !pathsMatchForReconstruction(cur.Diff, mf.Diff) && canOmitOnWire(mf) {
			out = append(out, restoreOmittedFilePatch(mf))
			continue
		}
		if err := validateAndMergeSingleFileMeta(&cur, mf, mIdx); err != nil {
			return nil, err
		}
		out = append(out, cur)
		pIdx++
	}

	if pIdx != len(parsed) {
		return nil, &InvalidPatchOptionsError{
			Option: "Reconstruction.Files",
			Role:   "reconstruction_metadata",
			Value:  fmt.Sprintf("parsed=%d,consumed=%d", len(parsed), pIdx),
			Reason: "parsed wire patch has more sections than supplied reconstruction metadata",
		}
	}
	return out, nil
}

func canOmitOnWire(mf ReconstructionFileMetadata) bool {
	td := mf.Diff
	if td.Status != diff.StatusModified {
		return false
	}
	if td.Old.Mode != td.New.Mode {
		return false
	}
	return len(mf.Hunks) == 0 && !mf.HasBinary
}

func restoreOmittedFilePatch(mf ReconstructionFileMetadata) FilePatch {
	return FilePatch{
		Diff:           mf.Diff,
		Stage:          mf.Stage,
		Reconstruction: mf.Reconstruction,
		OldSize:        mf.OldSize,
		NewSize:        mf.NewSize,
		HasSizes:       mf.HasSizes,
	}
}

func pathsMatchForReconstruction(wireDiff, metaDiff diff.TreeDifference) bool {
	if wireDiff.Old.Present != metaDiff.Old.Present || wireDiff.New.Present != metaDiff.New.Present {
		return false
	}
	if wireDiff.Old.Present && wireDiff.Old.Path != metaDiff.Old.Path {
		return false
	}
	if wireDiff.New.Present && wireDiff.New.Path != metaDiff.New.Path {
		return false
	}
	return true
}

func verifySideCompatible(sideName string, wireSide, metaSide diff.Side) error {
	if wireSide.Present != metaSide.Present {
		return &InvalidPatchOptionsError{
			Option: "Reconstruction." + sideName + ".Present",
			Role:   "reconstruction_metadata",
			Value:  metaSide.Path,
			Reason: "side presence conflicts with parsed wire section",
		}
	}
	if !wireSide.Present {
		return nil
	}
	if wireSide.Path != metaSide.Path {
		return &InvalidPatchOptionsError{
			Option: "Reconstruction." + sideName + ".Path",
			Role:   "reconstruction_metadata",
			Value:  metaSide.Path,
			Reason: fmt.Sprintf("reconstruction path %q conflicts with parsed wire path %q", metaSide.Path, wireSide.Path),
		}
	}
	if wireSide.Mode != 0 && metaSide.Mode != 0 && wireSide.Mode != metaSide.Mode {
		return &InvalidPatchOptionsError{
			Option: "Reconstruction." + sideName + ".Mode",
			Role:   "reconstruction_metadata",
			Value:  fmt.Sprintf("%06o", uint32(metaSide.Mode)),
			Reason: fmt.Sprintf("reconstruction mode %06o conflicts with parsed wire mode %06o", uint32(metaSide.Mode), uint32(wireSide.Mode)),
		}
	}
	if wireSide.ID.IsSet() && metaSide.ID.IsSet() && wireSide.ID != metaSide.ID {
		return &InvalidPatchOptionsError{
			Option: "Reconstruction." + sideName + ".ID",
			Role:   "reconstruction_metadata",
			Value:  metaSide.ID.String(),
			Reason: fmt.Sprintf("reconstruction ID %s conflicts with parsed wire ID %s", metaSide.ID, wireSide.ID),
		}
	}
	return nil
}

func validateAndMergeSingleFileMeta(
	fp *FilePatch,
	mf ReconstructionFileMetadata,
	mIdx int,
) error {
	if err := verifySideCompatible("Old", fp.Diff.Old, mf.Diff.Old); err != nil {
		return err
	}
	if err := verifySideCompatible("New", fp.Diff.New, mf.Diff.New); err != nil {
		return err
	}
	if fp.OldAbbrev != "" && mf.Diff.Old.ID.IsSet() && !strings.HasPrefix(mf.Diff.Old.ID.String(), fp.OldAbbrev) {
		return &InvalidPatchOptionsError{
			Option: fmt.Sprintf("Reconstruction.Files[%d].Diff.Old.ID", mIdx),
			Role:   "reconstruction_metadata",
			Value:  mf.Diff.Old.ID.String(),
			Reason: fmt.Sprintf("reconstruction old ID %s does not match wire prefix %q", mf.Diff.Old.ID, fp.OldAbbrev),
		}
	}
	if fp.NewAbbrev != "" && mf.Diff.New.ID.IsSet() && !strings.HasPrefix(mf.Diff.New.ID.String(), fp.NewAbbrev) {
		return &InvalidPatchOptionsError{
			Option: fmt.Sprintf("Reconstruction.Files[%d].Diff.New.ID", mIdx),
			Role:   "reconstruction_metadata",
			Value:  mf.Diff.New.ID.String(),
			Reason: fmt.Sprintf("reconstruction new ID %s does not match wire prefix %q", mf.Diff.New.ID, fp.NewAbbrev),
		}
	}

	fp.Diff = mf.Diff
	if mf.Stage.Available {
		fp.Stage = mf.Stage
	}
	if mf.Reconstruction != ReconstructionUnknown {
		fp.Reconstruction = mf.Reconstruction
	}
	if mf.HasSizes {
		fp.OldSize = mf.OldSize
		fp.NewSize = mf.NewSize
		fp.HasSizes = true
	}
	// Restore intentionally omitted binary payload on binary notices when provided
	// in reconstruction metadata.
	if fp.IsBinary && !fp.HasBinaryPayload && mf.HasBinary {
		fp.Binary = mf.Binary
		fp.HasBinaryPayload = true
	}
	return nil
}
