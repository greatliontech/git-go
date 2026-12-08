package reffiles

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
)

func (s *Store) enumerateLoose(ctx context.Context, prefix string) (map[string]reference.SnapshotEntry, error) {
	loose := make(map[string]reference.SnapshotEntry)
	if err := s.walkLooseDir(ctx, "", prefix, loose); err != nil {
		return nil, err
	}
	return loose, nil
}

func (s *Store) projectLooseEntry(ctx context.Context, rawName string, se reference.SnapshotEntry) (reference.SnapshotEntry, error) {
	if !s.isMemberPath(rawName, false) || !reference.IncludeInScan(s.validator, rawName) {
		se.ExcludedFromEach = true
	}
	nObj, nErr := reference.NewName(rawName)
	if nErr != nil {
		se.Broken = true
		if se.BrokenDetail == "" {
			se.BrokenDetail = "invalid loose reference name"
		}
		se.Value = reference.Value{}
		return se, nil
	}
	if vErr := reference.ValidateName(ctx, reference.ValidateOpLookup, nObj, s.readValidator()); vErr != nil {
		if !errors.Is(vErr, reference.ErrInvalidName) {
			return reference.SnapshotEntry{}, vErr
		}
		se.Broken = true
		if se.BrokenDetail == "" {
			se.BrokenDetail = vErr.Error()
		}
		se.Value = reference.Value{}
	}
	return se, nil
}

func (s *Store) walkLooseDir(
	ctx context.Context,
	relPrefix, filterPrefix string,
	dst map[string]reference.SnapshotEntry,
) error {
	if relPrefix != "" {
		if err := checkContext(ctx); err != nil {
			return err
		}
	}
	entries, exists, err := s.shared.host.readDir(ctx, relPrefix)
	if err != nil {
		return mapTreeErrorToReference(err, s.displayPath(relPrefix), "readdir")
	}
	if !exists {
		return nil
	}
	for _, de := range entries {
		base := de.name
		if base == "" || base[0] == '.' || strings.HasSuffix(base, ".lock") {
			continue
		}
		if relPrefix == "" && (base == "packed-refs" || base == "packed-refs.new" || base == "logs") {
			continue
		}
		childRel := base
		if relPrefix != "" {
			childRel = relPrefix + "/" + base
		}
		if de.isDir() {
			if !s.isMemberPath(childRel, true) {
				continue
			}
			dirSlash := childRel + "/"
			if filterPrefix != "" && !strings.HasPrefix(filterPrefix, dirSlash) && !strings.HasPrefix(dirSlash, filterPrefix) {
				continue
			}
			if err := s.walkLooseDir(ctx, childRel, filterPrefix, dst); err != nil {
				return err
			}
			continue
		}
		if !s.isMemberPath(childRel, false) || (filterPrefix != "" && !strings.HasPrefix(childRel, filterPrefix)) || s.isExcludedRaw(childRel) {
			continue
		}
		if relPrefix == "" {
			if err := checkContext(ctx); err != nil {
				return err
			}
		}
		se, state, rErr := s.readLooseEntry(ctx, childRel)
		if rErr != nil {
			return rErr
		}
		if state != loosePresent {
			continue
		}
		se, pErr := s.projectLooseEntry(ctx, childRel, se)
		if pErr != nil {
			return pErr
		}
		dst[childRel] = se
	}
	return nil
}

// Each enumerates all references matching prefix in unsigned-byte Name order,
// completing loose enumeration before reading packed-refs so concurrent reference
// packing never omits a continuously present reference.
func (s *Store) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if ctx == nil {
		panic("reffiles: nil context.Context in Each is misuse")
	}
	if fn == nil {
		panic("reffiles: nil callback in Each is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if strings.IndexByte(prefix, 0) >= 0 {
		return nil
	}

	// Complete loose enumeration before reading packed-refs.
	loose, err := s.enumerateLoose(ctx, prefix)
	if err != nil {
		return err
	}
	packedSnap, err := s.loadPackedSnapshot(ctx)
	if err != nil {
		return err
	}

	var mergedNames []string
	if packedSnap.present && packedSnap.file.Traits.Sorted && prefix != "" {
		startIdx, _ := slices.BinarySearchFunc(packedSnap.file.Records, prefix, func(r files.PackedRecord, target string) int {
			return strings.Compare(r.Name.String(), target)
		})
		mergedNames = make([]string, 0, len(loose))
		for k := range loose {
			mergedNames = append(mergedNames, k)
		}
		prevPacked := ""
		for j := startIdx; j < len(packedSnap.file.Records); j++ {
			k := packedSnap.file.Records[j].Name.String()
			if !strings.HasPrefix(k, prefix) {
				break
			}
			if k == prevPacked {
				continue
			}
			prevPacked = k
			if _, ok := packedSnap.records[k]; !ok || s.isExcludedRaw(k) {
				continue
			}
			if _, shadowed := loose[k]; !shadowed {
				mergedNames = append(mergedNames, k)
			}
		}
	} else {
		mergedNames = make([]string, 0, len(loose)+len(packedSnap.records))
		for k := range loose {
			mergedNames = append(mergedNames, k)
		}
		if packedSnap.present {
			for k := range packedSnap.records {
				if !strings.HasPrefix(k, prefix) || s.isExcludedRaw(k) {
					continue
				}
				if _, shadowed := loose[k]; !shadowed {
					mergedNames = append(mergedNames, k)
				}
			}
		}
	}
	slices.Sort(mergedNames)

	packedTraits := packedSnap.file.Traits
	for _, k := range mergedNames {
		if err := checkContext(ctx); err != nil {
			return err
		}
		if se, isLoose := loose[k]; isLoose {
			if se.ExcludedFromEach {
				continue
			}
			var vName reference.Name
			if nObj, nErr := reference.NewName(k); nErr == nil {
				vErr := reference.ValidateName(ctx, reference.ValidateOpLookup, nObj, s.readValidator())
				if vErr == nil {
					vName = nObj
				} else if !errors.Is(vErr, reference.ErrInvalidName) {
					return vErr
				}
			}
			ref := reference.Ref{
				Name:         k,
				ValidName:    vName,
				Value:        se.Value,
				Broken:       se.Broken,
				BrokenDetail: se.BrokenDetail,
				RawBytes:     se.RawBytes,
			}
			if err := fn(ref); err != nil {
				return err
			}
			continue
		}
		if !s.isMemberPath(k, false) || !reference.IncludeInScan(s.validator, k) {
			continue
		}
		rec := packedSnap.records[k]
		se, vName, sErr := s.packedEntry(ctx, rec)
		if sErr != nil {
			return sErr
		}
		if se.Broken {
			if err := fn(reference.Ref{
				Name:         k,
				ValidName:    vName,
				Broken:       true,
				BrokenDetail: se.BrokenDetail,
			}); err != nil {
				return err
			}
			continue
		}
		if err := fn(reference.Ref{
			Name:          k,
			ValidName:     vName,
			Value:         se.Value,
			PeelCertified: rec.PeeledID.IsSet() || packedTraits.FullyPeeled,
		}); err != nil {
			return err
		}
	}
	return nil
}

// EachPeeled enumerates references matching prefix in unsigned-byte Name order,
// preserving peeled tag object IDs recorded on unshadowed packed-refs entries
// while applying any bound [reference.Validator] via [reference.EachPeeledValidated].
func (s *Store) EachPeeled(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if ctx == nil {
		panic("reffiles: nil context.Context in EachPeeled is misuse")
	}
	if fn == nil {
		panic("reffiles: nil callback in EachPeeled is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if strings.IndexByte(prefix, 0) >= 0 {
		return nil
	}
	if s.validator == nil {
		return s.Each(ctx, prefix, fn)
	}
	unval := s.BindValidator(nil)
	return reference.EachPeeledValidated(ctx, s.readValidator(), prefix, func(emit func(reference.Ref) error) error {
		return unval.Each(ctx, prefix, func(r reference.Ref) error {
			if !s.isMemberPath(r.Name, false) || !reference.IncludeInScan(s.validator, r.Name) {
				return nil
			}
			return emit(r)
		})
	}, fn)
}

func (s *Store) packedEntry(ctx context.Context, rec files.PackedRecord) (reference.SnapshotEntry, reference.Name, error) {
	raw := rec.Name.String()
	excluded := !s.isMemberPath(raw, false) || !reference.IncludeInScan(s.validator, raw)
	if vErr := reference.ValidateName(ctx, reference.ValidateOpLookup, rec.Name, s.readValidator()); vErr != nil {
		if !errors.Is(vErr, reference.ErrInvalidName) {
			return reference.SnapshotEntry{}, reference.Name{}, vErr
		}
		return reference.SnapshotEntry{Broken: true, BrokenDetail: vErr.Error(), ExcludedFromEach: excluded}, reference.Name{}, nil
	}
	val, vErr := rec.Value()
	if vErr != nil {
		return reference.SnapshotEntry{Broken: true, BrokenDetail: vErr.Error(), ExcludedFromEach: excluded}, rec.Name, nil
	}
	return reference.SnapshotEntry{Value: val, ExcludedFromEach: excluded}, rec.Name, nil
}

func (s *Store) packedSnapshotEntry(ctx context.Context, rec files.PackedRecord) (reference.SnapshotEntry, error) {
	se, _, err := s.packedEntry(ctx, rec)
	return se, err
}

// RefsForObject returns all current direct references whose TargetID or PeeledID
// equals id in unsigned-byte Name order.
func (s *Store) RefsForObject(ctx context.Context, id object.ID) ([]reference.Name, error) {
	if ctx == nil {
		panic("reffiles: nil context.Context in RefsForObject is misuse")
	}
	if err := object.AdmitLookup(ctx, s.shared.format, id); err != nil {
		return nil, err
	}
	var out []reference.Name
	err := s.Each(ctx, "", func(ref reference.Ref) error {
		if ref.Broken || !ref.Value.IsDirect() || ref.ValidName.IsZero() {
			return nil
		}
		peeled, hasPeeled := ref.Value.PeeledID()
		if ref.Value.TargetID() == id || (hasPeeled && peeled == id) {
			out = append(out, ref.ValidName)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) probeLooseIfPresent(ctx context.Context, raw string) (reference.SnapshotEntry, bool, error) {
	if !files.IsSafeRelativeRefPath(raw) || s.isIgnoredPath(raw, false) || s.isExcludedRaw(raw) {
		return reference.SnapshotEntry{}, false, nil
	}
	for attempt := 0; attempt < 8; attempt++ {
		if err := checkContext(ctx); err != nil {
			return reference.SnapshotEntry{}, false, err
		}
		se, state, err := s.readLooseEntry(ctx, raw)
		if err != nil {
			return reference.SnapshotEntry{}, false, err
		}
		if state == looseRaceRetry {
			continue
		}
		if state != loosePresent {
			return reference.SnapshotEntry{}, false, nil
		}
		se, pErr := s.projectLooseEntry(ctx, raw, se)
		if pErr != nil {
			return reference.SnapshotEntry{}, false, pErr
		}
		return se, true, nil
	}
	return reference.SnapshotEntry{}, false, nil
}

func (s *Store) probeNonMemberSnapshotEntry(ctx context.Context, raw string) (reference.SnapshotEntry, bool, error) {
	if !files.IsSafeRelativeRefPath(raw) || s.isIgnoredPath(raw, false) || s.isExcludedRaw(raw) {
		return reference.SnapshotEntry{}, false, nil
	}
	se, present, err := s.probeLooseIfPresent(ctx, raw)
	if err != nil || present {
		return se, present, err
	}
	rec, ok, pErr := s.lookupPackedRef(ctx, raw)
	if pErr != nil || !ok {
		return reference.SnapshotEntry{}, false, pErr
	}
	pse, sErr := s.packedSnapshotEntry(ctx, rec)
	if sErr != nil {
		return reference.SnapshotEntry{}, false, sErr
	}
	return pse, true, nil
}

func (s *Store) snapshotBase(ctx context.Context) (map[string]reference.SnapshotEntry, map[string]files.PackedRecord, error) {
	loose, err := s.enumerateLoose(ctx, "")
	if err != nil {
		return nil, nil, err
	}
	packedSnap, err := s.loadPackedSnapshot(ctx)
	if err != nil {
		return nil, nil, err
	}
	var packed map[string]files.PackedRecord
	if packedSnap.present {
		if !s.hasExclusionFilter() {
			packed = packedSnap.records
		} else {
			packed = make(map[string]files.PackedRecord, len(packedSnap.records))
			for k, rec := range packedSnap.records {
				if !s.isExcludedName(rec.Name) {
					packed[k] = rec
				}
			}
		}
	}
	snap := make(map[string]reference.SnapshotEntry, len(loose)+len(packed))
	for k, rec := range packed {
		if s.isIgnoredPath(k, false) {
			continue
		}
		se, sErr := s.packedSnapshotEntry(ctx, rec)
		if sErr != nil {
			return nil, nil, sErr
		}
		snap[k] = se
	}
	for k, se := range loose {
		snap[k] = se
	}
	return snap, packed, nil
}

// expandNonMemberSnapshot probes explicit non-member batch operands/targets and
// transitively follows symbolic chains through non-member paths (admitted by
// compatibility profiles such as ProfileNativeUpdateRef) across ownerFor.
func expandNonMemberSnapshot(
	ctx context.Context,
	snap map[string]reference.SnapshotEntry,
	extraOperands []string,
	ownerFor func(raw string) *Store,
) error {
	var queue []string
	if len(extraOperands) > 0 {
		queue = append(queue, extraOperands...)
	}
	for _, se := range snap {
		if !se.Broken && se.Value.IsSymbolic() {
			queue = append(queue, se.Value.Target().String())
		}
	}
	if len(queue) == 0 {
		return nil
	}
	probed := make(map[string]bool, len(queue))
	for head := 0; head < len(queue); head++ {
		cand := queue[head]
		if probed[cand] {
			continue
		}
		probed[cand] = true
		owner := ownerFor(cand)
		if owner == nil || owner.isMemberPath(cand, false) {
			continue
		}
		se, present, err := owner.probeNonMemberSnapshotEntry(ctx, cand)
		if err != nil {
			return err
		}
		if !present {
			delete(snap, cand)
			continue
		}
		snap[cand] = se
		if !se.Broken && se.Value.IsSymbolic() {
			queue = append(queue, se.Value.Target().String())
		}
	}
	return nil
}

func (s *Store) snapshotForUpdate(ctx context.Context, extraOperands []string) (map[string]reference.SnapshotEntry, map[string]files.PackedRecord, error) {
	snap, packed, err := s.snapshotBase(ctx)
	if err != nil {
		return nil, nil, err
	}
	if err := expandNonMemberSnapshot(ctx, snap, extraOperands, func(string) *Store { return s }); err != nil {
		return nil, nil, err
	}
	return snap, packed, nil
}

func (s *Store) isBrokenStoredForDelete(ctx context.Context, rawName string) (bool, error) {
	if !s.isMemberPath(rawName, false) || !reference.IncludeInScan(s.validator, rawName) || s.isExcludedRaw(rawName) {
		return false, nil
	}
	noCancel := context.WithoutCancel(ctx)
	se, state, err := s.readLooseEntry(noCancel, rawName)
	if err != nil {
		return false, err
	}
	if state == loosePresent {
		nObj, nErr := reference.NewName(rawName)
		if nErr != nil {
			return true, nil
		}
		if vErr := reference.ValidateName(noCancel, reference.ValidateOpLookup, nObj, s.readValidator()); vErr != nil {
			if !errors.Is(vErr, reference.ErrInvalidName) {
				return false, vErr
			}
			return true, nil
		}
		return se.Broken, nil
	}
	rec, ok, pErr := s.lookupPackedRef(noCancel, rawName)
	if pErr != nil || !ok {
		return false, pErr
	}
	pse, psErr := s.packedSnapshotEntry(noCancel, rec)
	if psErr != nil {
		return false, psErr
	}
	return pse.Broken, nil
}
