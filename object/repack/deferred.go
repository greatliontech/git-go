package repack

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
)

func findPackCover(packs []HostPack, candStem string, promisorOnly bool, id object.ID, candSec time.Time, canBump bool, skip func(HostPack) bool) (string, bool, bool) {
	var bump string
	for _, pf := range packs {
		if pf.Name == "" || pf.Name == candStem || (promisorOnly && !pf.Promisor) || (skip != nil && skip(pf)) {
			continue
		}
		if pos, _, ok := pf.Lookup(id); ok {
			if !pf.EntryAge(int(pos)).Before(candSec) {
				return pf.Name, true, false
			}
			if canBump && !pf.Cruft && bump == "" {
				bump = pf.Name
			}
		}
	}
	return bump, bump != "", bump != ""
}

func arePromisorRefsCovered(packs []HostPack, cand HostPack, retiringMap map[string]HostPack) bool {
	coveredRefIDs := make(map[object.ID]bool)
	for _, pf := range packs {
		_, ret := retiringMap[pf.Name]
		if pf.Name != cand.Name && !ret && pf.Promisor {
			for _, r := range pf.PromisorRefs {
				coveredRefIDs[r.ID] = true
			}
		}
	}
	return !cand.Promisor || !slices.ContainsFunc(cand.PromisorRefs, func(r promisor.Ref) bool { return !coveredRefIDs[r.ID] })
}

func isPackCoveredByOtherForms(host PackHost, candidate HostPack, retiringMap map[string]HostPack, loosened map[object.ID]bool) bool {
	packs := host.Packs()
	canBump := hostCanBumpPackModTime(host)
	skip := func(pf HostPack) bool {
		_, r := retiringMap[pf.Name]
		return r
	}
	if !arePromisorRefsCovered(packs, candidate, retiringMap) {
		return false
	}
	return !packContainsEntry(candidate, func(e pack.IndexEntry) bool {
		_, ok, _ := findPackCover(packs, candidate.Name, candidate.Promisor, e.ID, time.Time{}, canBump, skip)
		return !loosened[e.ID] && !ok
	})
}

func isHeldInListedPackWithAgePreserved(host PackHost, id object.ID, origAge time.Time, requireExactAge bool) bool {
	return slices.ContainsFunc(host.Packs(), func(pf HostPack) bool {
		idxPos, _, ok := pf.Lookup(id)
		return ok && (!requireExactAge ||
			(int(idxPos) < len(pf.Mtimes) && pf.Mtimes[idxPos] >= pack.ClampMtimeSeconds(origAge)) ||
			(int(idxPos) >= len(pf.Mtimes) && !pf.ModTime.Before(origAge.Truncate(time.Second))))
	})
}

func (s *roundState) unlinkOrDeferPack(pf HostPack, deferIfPinned bool, onDefer func(HostPack)) (bool, error) {
	handleDefer := func() (bool, error) {
		if deferIfPinned {
			s.deferPack(pf)
			if onDefer != nil {
				onDefer(pf)
			}
		}
		return false, nil
	}
	if hostHasActivePins(s.host, pf.Name) {
		return handleDefer()
	}
	retiredID, err := s.host.RetirePack(s.ctx, pf.Name)
	if errors.Is(err, ErrPackPinned) {
		return handleDefer()
	}
	if err != nil {
		return false, err
	}
	s.res.RetiredPacks = append(s.res.RetiredPacks, cmp.Or(retiredID, pf.PackIdentifier()))
	return true, nil
}

func (s *roundState) retireVerifiedPacks(candidates []HostPack, bumpsByCand map[string]map[string]time.Time, deferIfPinned bool) (bool, error) {
	var toUnlink []HostPack
	unlinkStems := make(map[string]bool, len(candidates))
	requiredBumps := make(map[string]time.Time)
	for _, pf := range candidates {
		if hostHasActivePins(s.host, pf.Name) {
			if deferIfPinned {
				s.deferPack(pf)
			}
			continue
		}
		toUnlink = append(toUnlink, pf)
		unlinkStems[pf.Name] = true
		for cs, t := range bumpsByCand[pf.Name] {
			if t.After(requiredBumps[cs]) {
				requiredBumps[cs] = t
			}
		}
	}
	if len(toUnlink) == 0 {
		return false, nil
	}
	for cs, t := range requiredBumps {
		if err := hostBumpPackModTime(s.ctx, s.host, cs, t); err != nil {
			return false, err
		}
	}
	if err := s.retireMIDXForStems(unlinkStems); err != nil {
		return false, err
	}
	s.host.BumpRoundGen()
	var retiredAny bool
	for _, pf := range toUnlink {
		ok, err := s.unlinkOrDeferPack(pf, deferIfPinned, nil)
		retiredAny = retiredAny || ok
		if err != nil {
			return retiredAny, err
		}
	}
	return retiredAny, nil
}

func (s *roundState) retireCoveredLoose(skip, requireExactAge func(object.ID) bool, checkFence bool, alreadyBumped *bool) error {
	if len(s.looseIDs) == 0 {
		return nil
	}
	if err := s.host.RescanPacks(context.WithoutCancel(s.ctx)); err != nil {
		return err
	}
	for _, id := range s.looseIDs {
		if (skip != nil && skip(id)) || !isHeldInListedPackWithAgePreserved(s.host, id, s.origAges[id], requireExactAge != nil && requireExactAge(id)) {
			continue
		}
		if !*alreadyBumped && !s.res.Switched {
			if checkFence {
				if err := s.checkFence(); err != nil {
					return err
				}
			}
			s.host.BumpRoundGen()
		}
		*alreadyBumped = true
		if _, err := hostDeleteLoose(s.ctx, s.host, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *roundState) retireEligibleDeferredPacks() error {
	var candidates []HostPack
	for _, pf := range hostDeferredPacks(s.host) {
		if s.preDeferredIDs[pf.Name] && !hostHasActivePins(s.host, pf.Name) && !pf.Keep {
			candidates = append(candidates, pf)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	slices.SortFunc(candidates, func(a, b HostPack) int { return strings.Compare(a.Name, b.Name) })
	if err := s.checkFence(); err != nil {
		return err
	}
	now := s.host.Clock().Now()
	canBump := hostCanBumpPackModTime(s.host)
	looseAges, _ := hostScanLoose(s.ctx, s.host)
	var toUnlink []HostPack
	for _, pf := range candidates {
		if hostHasActivePins(s.host, pf.Name) || pf.Keep {
			continue
		}
		packs := s.host.Packs()
		var uncoveredIDs []object.ID
		entryCount := pf.Index.Count()
		pfAges := make(map[object.ID]time.Time, entryCount)
		candPackBumps := make(map[string]time.Time)
		candLooseBumps := make(map[object.ID]time.Time)
		for idxPos := range entryCount {
			e := pf.Index.Entry(idxPos)
			id, age := e.ID, pf.EntryAge(idxPos)
			pfAges[id] = age
			candSec := age.Truncate(time.Second)
			covStem, covered, needBump := findPackCover(packs, pf.Name, pf.Promisor, id, candSec, canBump, func(o HostPack) bool {
				return hostHasActivePins(s.host, o.Name)
			})
			if (!covered || needBump) && !pf.Promisor {
				if lMod, isLoose := looseAges[id]; isLoose {
					if lMod.Before(candSec) && age.After(candLooseBumps[id]) {
						candLooseBumps[id] = age
					}
					covered = true
					needBump = false
				}
			}
			if needBump && age.After(candPackBumps[covStem]) {
				candPackBumps[covStem] = age
			}
			if !covered {
				uncoveredIDs = append(uncoveredIDs, id)
			}
		}
		for st, t := range candPackBumps {
			if err := hostBumpPackModTime(s.ctx, s.host, st, t); err != nil {
				return err
			}
		}
		for id, t := range candLooseBumps {
			if err := hostUpdateLooseAge(s.ctx, s.host, id, t); err != nil {
				return err
			}
		}
		var written []HostPack
		var err error
		defRound := &roundState{
			ctx:      s.ctx,
			host:     s.host,
			opts:     DefaultRemovalRoundOptions(),
			origAges: pfAges,
		}
		if len(uncoveredIDs) > 0 {
			written, err = defRound.writeGroup(uncoveredIDs, PackPublishSpec{
				Promisor:     pf.Promisor,
				PromisorRefs: pf.PromisorRefs,
				CruftMtimes:  buildCruftMtimes(pfAges, uncoveredIDs, now),
				ModTime:      now,
			})
		} else if pf.Promisor && len(pf.PromisorRefs) > 0 && !isPackCoveredByOtherForms(s.host, pf, nil, nil) {
			written, err = defRound.writeEmptyPromisor(pf.PromisorRefs, now)
		}
		if err != nil {
			return err
		}
		reusedSelf := false
		for _, wpf := range written {
			if wpf.Name == pf.Name {
				reusedSelf = true
				hostClearDeferredPack(s.host, pf.Name)
			} else {
				s.res.WrittenPacks = append(s.res.WrittenPacks, wpf.PackIdentifier())
			}
		}
		if !reusedSelf {
			toUnlink = append(toUnlink, pf)
		}
	}
	if len(toUnlink) == 0 {
		return nil
	}
	if err := s.ensureMIDX(); err != nil {
		return err
	}
	retiredAny, err := s.retireVerifiedPacks(toUnlink, nil, false)
	s.res.Switched = s.res.Switched || retiredAny
	return cmp.Or(err, s.host.RescanPacks(context.WithoutCancel(s.ctx)))
}

func (s *roundState) recomputeKeptUnreachable(gatheredPack *HostPack, cruftOutIDs []object.ID) ([]object.ID, error) {
	heldOutside := make(map[object.ID]bool)
	seedSet := make(map[object.ID]bool)
	deferred := hostDeferredPacks(s.host)
	defSet := packStemSet(deferred)
	for _, pf := range append(s.host.Packs(), deferred...) {
		if gatheredPack != nil && pf.Name == gatheredPack.Name {
			continue
		}
		n := pf.Index.Count()
		if n == 0 {
			continue
		}
		isDef := defSet[pf.Name] || hostHasActivePins(s.host, pf.Name)
		for i := range n {
			e := pf.Index.Entry(i)
			heldOutside[e.ID] = true
			if isDef && s.removedSet[e.ID] {
				seedSet[e.ID] = true
			}
		}
	}
	if len(seedSet) == 0 {
		return cruftOutIDs, nil
	}
	newlyKept, err := s.walkLateProtected(seedSet)
	for id := range newlyKept {
		if !heldOutside[id] {
			cruftOutIDs = append(cruftOutIDs, id)
		}
	}
	return object.NormalizeIDSet(cruftOutIDs), err
}

func (s *roundState) runRetireCovered() error {
	packByStem := packByStemMap(s.currentPacks)
	retiringMap := make(map[string]HostPack)
	var candidatePacks, verifiedPacks []HostPack
	for _, rawName := range s.opts.RetirementCandidates {
		stem := pack.TrimStem(rawName)
		if pf, ok := packByStem[stem]; ok && !pf.Keep && !s.excludedStems[stem] {
			candidatePacks = append(candidatePacks, pf)
			retiringMap[stem] = pf
		}
	}
	bumpsByCand := make(map[string]map[string]time.Time, len(candidatePacks))
	canBump := hostCanBumpPackModTime(s.host)
	skip := func(tp HostPack) bool {
		_, ret := retiringMap[tp.Name]
		return ret
	}
	for _, cand := range candidatePacks {
		covered := arePromisorRefsCovered(s.currentPacks, cand, retiringMap)
		candBumps := make(map[string]time.Time)
		for idxPos := range cand.Index.Count() {
			if !covered {
				break
			}
			e := cand.Index.Entry(idxPos)
			id, candAge := e.ID, cand.EntryAge(idxPos)
			pool := s.currentPacks
			if len(s.opts.CoverageMap) > 0 {
				pool = []HostPack{packByStem[s.opts.CoverageMap[id]]}
			}
			coveringName, covOK, needBump := findPackCover(pool, cand.Name, cand.Promisor, id, candAge.Truncate(time.Second), canBump, skip)
			covered = covOK
			if covOK && needBump && candAge.After(candBumps[coveringName]) {
				candBumps[coveringName] = candAge
			}
		}
		if !covered {
			delete(retiringMap, cand.Name)
			continue
		}
		verifiedPacks = append(verifiedPacks, cand)
		if len(candBumps) > 0 {
			bumpsByCand[cand.Name] = candBumps
		}
	}
	if err := s.checkHoldBound(); err != nil {
		return err
	}
	if len(verifiedPacks) > 0 {
		if err := cmp.Or(s.ensureMIDX(), s.checkFence()); err != nil {
			return err
		}
		retiredAny, err := s.retireVerifiedPacks(verifiedPacks, bumpsByCand, true)
		s.res.Switched = s.res.Switched || (err == nil && retiredAny)
		if err != nil {
			return err
		}
	}
	if len(s.opts.RetirementCandidates) == 0 {
		if err := s.retireCoveredLoose(nil, nil, true, &s.res.Switched); err != nil {
			return err
		}
	}
	return s.finishPhysical()
}
