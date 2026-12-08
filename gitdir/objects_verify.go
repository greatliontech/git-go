package gitdir

import (
	"context"
	"os"

	"github.com/greatliontech/git-go/object"
	corepack "github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/repack"
	objmidx "github.com/greatliontech/git-go/stores/object/midx"
)

// VerifyPhysical verifies local packs, sidecars, loose objects, and (when
// multi-pack-index lookup is enabled on s) active MIDX reverse indexes via s's
// composite local union.
func (s *ObjectStore) VerifyPhysical(ctx context.Context) (object.VerifyReport, error) {
	return s.VerifyPhysicalWithOptions(ctx, object.VerifyOptions{})
}

// VerifyPhysicalWithOptions verifies local packs, sidecars, loose objects, and
// active MIDX reverse indexes directly across s's store bricks with per-copy
// raw payload callbacks.
func (s *ObjectStore) VerifyPhysicalWithOptions(ctx context.Context, opts object.VerifyOptions) (object.VerifyReport, error) {
	if err := checkContext(ctx); err != nil {
		return object.VerifyReport{}, err
	}
	if s == nil {
		return object.VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "object.PhysicalOptionsVerifier",
			Subject:    "gitdir.ObjectStore.VerifyPhysicalWithOptions",
		}
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return object.VerifyReport{}, err
	}
	if _, err := os.Stat(s.objectsDir); err != nil {
		return object.VerifyReport{}, &object.StorageFailureError{Location: s.objectsDir, Cause: err}
	}
	var report object.VerifyReport
	if !s.disableMultiPackIndex && s.midxStore != nil {
		mSub, mErr := s.midxStore.VerifyCompositePhysical(ctx)
		report.Merge(mSub)
		if mErr != nil {
			return report, mErr
		}
	}
	if s.packStore != nil {
		pSub, pErr := s.packStore.VerifyPhysicalWithOptions(ctx, opts)
		report.Merge(pSub)
		if pErr != nil {
			return report, pErr
		}
	}
	if s.looseStore != nil {
		lSub, lErr := s.looseStore.VerifyPhysicalWithOptions(ctx, opts)
		report.Merge(lSub)
		if lErr != nil {
			return report, lErr
		}
	}
	return report, nil
}

// CountLooseShard counts valid loose object filenames in the caller-selected
// two-hexadecimal-digit fanout shard directory ("00" through "ff") without
// opening object payloads.
func (s *ObjectStore) CountLooseShard(ctx context.Context, shard string) (int, error) {
	if err := checkContext(ctx); err != nil {
		return 0, err
	}
	if s == nil || s.looseStore == nil {
		return 0, &object.CapabilityUnavailableError{
			Capability: "objloose.Store",
			Subject:    "gitdir.ObjectStore.CountLooseShard",
		}
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return 0, err
	}
	return s.looseStore.CountShard(ctx, shard)
}

// PackMeasurement reports the count and sorted names of local non-.keep packs.
type PackMeasurement struct {
	Count     int
	PackNames []string
}

// MeasurePacks counts and lists local non-.keep packfiles in s.
func (s *ObjectStore) MeasurePacks(ctx context.Context) (PackMeasurement, error) {
	if err := checkContext(ctx); err != nil {
		return PackMeasurement{}, err
	}
	if s == nil || s.packStore == nil {
		return PackMeasurement{}, &object.CapabilityUnavailableError{
			Capability: "objpack.Store",
			Subject:    "gitdir.ObjectStore.MeasurePacks",
		}
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return PackMeasurement{}, err
	}
	if _, err := os.Stat(s.objectsDir); err != nil {
		return PackMeasurement{}, &object.StorageFailureError{Cause: err}
	}
	pm, err := s.packStore.MeasurePacks(ctx)
	if err != nil {
		return PackMeasurement{}, err
	}
	return PackMeasurement{Count: pm.Count, PackNames: pm.PackNames}, nil
}

// CountLooseUpTo counts valid local loose object filenames across `00`..`ff`
// without reading object payloads. When limit > 0 and count reaches limit,
// traversal stops early and returns stoppedEarly=true.
func (s *ObjectStore) CountLooseUpTo(ctx context.Context, limit int) (int, bool, error) {
	if err := checkContext(ctx); err != nil {
		return 0, false, err
	}
	if s == nil || s.looseStore == nil {
		return 0, false, &object.CapabilityUnavailableError{
			Capability: "objloose.Store",
			Subject:    "gitdir.ObjectStore.CountLooseUpTo",
		}
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return 0, false, err
	}
	return s.looseStore.CountLooseUpTo(ctx, limit)
}

// UncoveredSourceMeasurement reports the MIDX uncovered-pack measurement for
// one local or alternate object directory.
type UncoveredSourceMeasurement struct {
	SourceDir   string
	Local       bool
	Measurement objmidx.UncoveredDirMeasurement
}

// MeasureUncoveredSources measures packs not covered by the loaded MIDX across
// s and each of its resolved alternate object directories, retaining per-source
// measurements.
func (s *ObjectStore) MeasureUncoveredSources(ctx context.Context) ([]UncoveredSourceMeasurement, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if s == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "gitdir.ObjectStore",
			Subject:    "gitdir.ObjectStore.MeasureUncoveredSources",
		}
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return nil, err
	}
	s.beginAltOp()
	defer s.endAltOp()
	alts := s.alternatesList()
	out := make([]UncoveredSourceMeasurement, 0, 1+len(alts))
	mLocal, err := s.MeasureUncovered(ctx)
	if err != nil {
		return nil, err
	}
	out = append(out, UncoveredSourceMeasurement{
		SourceDir:   s.objectsDir,
		Local:       true,
		Measurement: mLocal,
	})
	for _, alt := range alts {
		if alt == nil {
			continue
		}
		mAlt, aErr := alt.MeasureUncovered(ctx)
		if aErr != nil {
			return nil, aErr
		}
		out = append(out, UncoveredSourceMeasurement{
			SourceDir:   alt.objectsDir,
			Local:       false,
			Measurement: mAlt,
		})
	}
	return out, nil
}

// PackInventoryEntry describes one listed packfile in a local or alternate
// object directory.
type PackInventoryEntry struct {
	SourceDir    string
	Local        bool
	Candidate    repack.PackCandidate
	PromisorRefs []promisor.Ref
}

// InspectPackInventory rescans and lists packfile metadata for s (and, when
// includeAlternates is true, its resolved alternate object stores).
func (s *ObjectStore) InspectPackInventory(ctx context.Context, includeAlternates bool) ([]PackInventoryEntry, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if s == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "gitdir.ObjectStore",
			Subject:    "gitdir.ObjectStore.InspectPackInventory",
		}
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return nil, err
	}
	stores := []*ObjectStore{s}
	if includeAlternates {
		s.beginAltOp()
		defer s.endAltOp()
		for _, alt := range s.alternatesList() {
			if alt != nil {
				stores = append(stores, alt)
			}
		}
	}
	var out []PackInventoryEntry
	for idx, st := range stores {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		if _, stErr := os.Stat(st.objectsDir); stErr != nil {
			return nil, &object.StorageFailureError{Location: st.objectsDir, Cause: stErr}
		}
		if err := st.rescanPacks(ctx); err != nil {
			return nil, err
		}
		var inMIDX map[string]bool
		var selectedCounts map[string]uint64
		if !st.disableMultiPackIndex && st.midxStore != nil {
			if layers := st.midxStore.ActiveLayers(); len(layers) > 0 {
				inMIDX = make(map[string]bool)
				selectedCounts = make(map[string]uint64)
				for _, dec := range layers {
					for _, name := range dec.PackNames {
						inMIDX[corepack.TrimStem(name)] = true
					}
					for i := range dec.Count() {
						e := dec.Entry(i)
						if int(e.PackIndex) < len(dec.PackNames) {
							selectedCounts[corepack.TrimStem(dec.PackNames[e.PackIndex])]++
						}
					}
				}
			}
		}
		for _, hp := range st.repHost.Packs() {
			objCount := uint64(0)
			if hp.Index != nil {
				objCount = uint64(hp.Index.Count())
			}
			selCount := objCount
			if inMIDX[hp.Name] {
				selCount = selectedCounts[hp.Name]
			}
			out = append(out, PackInventoryEntry{
				SourceDir: st.objectsDir,
				Local:     idx == 0,
				Candidate: repack.PackCandidate{
					Stem:          hp.Name,
					ObjectCount:   objCount,
					SelectedCount: selCount,
					PackBytes:     hp.PackSize,
					ModTime:       hp.ModTime,
					Keep:          hp.Keep,
					Cruft:         hp.Cruft,
					Promisor:      hp.Promisor,
					InMIDX:        inMIDX[hp.Name],
				},
				PromisorRefs: hp.PromisorRefs,
			})
		}
	}
	return out, nil
}
