package reference

import (
	"maps"
)

// ChooseCrossStackOrder selects shared-first (sharedFirst == true) whenever
// applying the shared stack's updates first introduces no intermediate prefix
// conflict in mergedSnap, falls back to private-first (sharedFirst == false)
// when private's updates avoid intermediate conflict, or returns
// [*NameConflictError] for the earlier batch update when both stack
// orders introduce an intermediate prefix conflict.
func ChooseCrossStackOrder(
	mergedSnap map[string]SnapshotEntry,
	outcomes []UpdateOutcome,
	isPrivate func(string) bool,
) (sharedFirst bool, err error) {
	privConflict := FirstIntermediateConflict(mergedSnap, outcomes, isPrivate, true)
	sharedConflict := FirstIntermediateConflict(mergedSnap, outcomes, isPrivate, false)
	if sharedConflict == nil {
		return true, nil
	}
	if privConflict == nil {
		return false, nil
	}
	chosen := sharedConflict
	if privConflict.Index < sharedConflict.Index {
		chosen = privConflict
	}
	return false, chosen
}

// FindPartialSwapRejection selects a conflict-free cross-stack commit order
// when one exists, or returns a rejected [*UpdateOutcome] for the
// later conflicting creation update in batch order so earlier valid updates in
// a partial batch can still proceed.
func FindPartialSwapRejection(
	mergedSnap map[string]SnapshotEntry,
	outcomes []UpdateOutcome,
	isPrivate func(string) bool,
) (sharedFirst bool, reject *UpdateOutcome) {
	privConflict := FirstIntermediateConflict(mergedSnap, outcomes, isPrivate, true)
	sharedConflict := FirstIntermediateConflict(mergedSnap, outcomes, isPrivate, false)
	if sharedConflict == nil {
		return true, nil
	}
	if privConflict == nil {
		return false, nil
	}
	chosen := sharedConflict
	if privConflict.Index > sharedConflict.Index {
		chosen = privConflict
	}
	origOut := lookupOutcomeByIndex(outcomes, chosen.Index)
	return false, &UpdateOutcome{
		Index:    chosen.Index,
		Update:   origOut.Update,
		Target:   origOut.Target,
		Applied:  false,
		Rejected: true,
		Kind:     ErrNameConflict,
		Err:      chosen,
	}
}

// FirstIntermediateConflict returns the first [*NameConflictError]
// introduced in the second stack stage when applying private updates before
// shared updates (privateFirst == true) or shared updates before private
// updates (privateFirst == false) starting from mergedSnap, or nil when that
// stage ordering has no intermediate file/directory prefix conflict.
func FirstIntermediateConflict(
	mergedSnap map[string]SnapshotEntry,
	outcomes []UpdateOutcome,
	isPrivate func(string) bool,
	privateFirst bool,
) *NameConflictError {
	if isPrivate == nil {
		isPrivate = func(string) bool { return false }
	}
	interm := make(map[string]SnapshotEntry, len(mergedSnap))
	maps.Copy(interm, mergedSnap)

	hasFirstChange := false
	hasSecondChange := false
	for _, out := range outcomes {
		if !out.Applied || out.Update.New.Kind() == UpdateUnchanged {
			continue
		}
		if isPrivate(out.Target.String()) == privateFirst {
			hasFirstChange = true
			switch out.Update.New.Kind() {
			case UpdateSet:
				interm[out.Target.String()] = SnapshotEntry{Value: out.Update.New.Value()}
			case UpdateDelete:
				delete(interm, out.Target.String())
			}
		} else {
			hasSecondChange = true
		}
	}
	if !hasFirstChange || !hasSecondChange {
		return nil
	}

	newFirstSets := 0
	for _, out := range outcomes {
		if !out.Applied || out.Update.New.Kind() != UpdateSet {
			continue
		}
		if isPrivate(out.Target.String()) != privateFirst {
			continue
		}
		if _, preExisted := mergedSnap[out.Target.String()]; !preExisted {
			newFirstSets++
		}
	}
	if newFirstSets == 0 {
		return nil
	}

	var pIdx prefixKeyIndex
	if newFirstSets > 1 {
		pIdx = newPrefixKeyIndex(interm)
	}

	for _, out := range outcomes {
		if !out.Applied || out.Update.New.Kind() != UpdateSet {
			continue
		}
		if isPrivate(out.Target.String()) != privateFirst {
			continue
		}
		tStr := out.Target.String()
		if _, preExisted := mergedSnap[tStr]; preExisted {
			continue
		}
		var other string
		var conflict bool
		if newFirstSets > 1 {
			other, conflict = pIdx.findConflict(interm, tStr)
		} else {
			other, conflict = FindPrefixConflictForName(interm, tStr)
		}
		if conflict {
			return &NameConflictError{
				Name:        out.Target,
				Conflicting: RawName(other),
				Update:      CloneUpdatePtr(out.Update),
				Index:       out.Index,
			}
		}
	}
	return nil
}

func lookupOutcomeByIndex(outcomes []UpdateOutcome, idx int) UpdateOutcome {
	if idx >= 0 && idx < len(outcomes) && outcomes[idx].Index == idx {
		return outcomes[idx]
	}
	for _, out := range outcomes {
		if out.Index == idx {
			return out
		}
	}
	return UpdateOutcome{Index: idx}
}
