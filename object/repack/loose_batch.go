package repack

import (
	"cmp"
	"context"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
)

func (s *roundState) loosenObjects(ids []object.ID, now time.Time) error {
	if len(ids) == 0 {
		return nil
	}
	lh, ok := UnwrapAs[LooseHost](s.host)
	if !ok {
		return &object.CapabilityUnavailableError{Capability: "LooseHost", Subject: s.host.Subject()}
	}
	for _, id := range ids {
		obj, err := s.host.Reader().Object(s.ctx, id)
		if err != nil {
			object.SortIDs(s.res.LoosenedIDs)
			return err
		}
		b, err := object.ReadAll(s.ctx, obj)
		s.res.LoosenedIDs = append(s.res.LoosenedIDs, id)
		if err != nil {
			object.SortIDs(s.res.LoosenedIDs)
			return err
		}
		keptAge := gc.KeptAge(cmp.Or(s.origAges[id], now), now, s.rootReachable[id], s.host.Clock().Step())
		if err := lh.WriteLooseObject(s.ctx, id, obj.Kind(), b, keptAge); err != nil {
			object.SortIDs(s.res.LoosenedIDs)
			return err
		}
	}
	object.SortIDs(s.res.LoosenedIDs)
	return nil
}

func (s *roundState) runLoosePack(batchMode, unreachableOnly bool) error {
	packedSet := make(map[object.ID]bool)
	addPackIDs(packedSet, s.currentPacks...)
	var toPack []object.ID
	for _, id := range s.looseIDs {
		if packedSet[id] {
			continue
		}
		switch {
		case batchMode:
			if s.opts.BatchBound <= 0 || len(toPack) < s.opts.BatchBound {
				toPack = append(toPack, id)
			}
		case unreachableOnly:
			if !s.rootReachable[id] {
				toPack = append(toPack, id)
			}
		default:
			if s.rootReachable[id] {
				toPack = append(toPack, id)
			}
		}
	}
	if err := s.checkHoldBound(); err != nil {
		return err
	}
	if (batchMode || unreachableOnly) && len(toPack) == 0 {
		if unreachableOnly && !s.opts.KeepRedundant {
			if err := s.retireCoveredLoose(
				func(id object.ID) bool { return !packedSet[id] || s.rootReachable[id] },
				func(id object.ID) bool { return true },
				true,
				&s.res.Switched,
			); err != nil {
				return err
			}
		}
		return s.retireEligibleDeferredPacks()
	}
	if len(toPack) > 0 {
		if err := s.checkFence(); err != nil {
			return err
		}
		s.host.BumpRoundGen()
		now := s.host.Clock().Now()
		var cruftMtimes map[object.ID]uint32
		if batchMode || unreachableOnly {
			cruftMtimes = buildCruftMtimes(s.origAges, toPack, now)
		}
		pfs, err := s.writeGroup(toPack, PackPublishSpec{ModTime: now, CruftMtimes: cruftMtimes})
		s.recordWritten(pfs)
		addPackIDs(packedSet, pfs...)
		s.res.Switched = err == nil || s.res.Switched
		if err != nil {
			return err
		}
	}
	if !s.opts.KeepRedundant {
		if len(toPack) > 0 {
			if err := hostSyncPriorDurable(context.WithoutCancel(s.ctx), s.host); err != nil {
				return &object.OutcomeUnknownError{Subject: s.host.Subject(), Cause: err}
			}
		}
		switch {
		case batchMode:
			for _, id := range toPack {
				if _, err := hostDeleteLoose(s.ctx, s.host, id); err != nil {
					return err
				}
			}
		case unreachableOnly:
			if err := s.retireCoveredLoose(
				func(id object.ID) bool { return !packedSet[id] || s.rootReachable[id] },
				func(id object.ID) bool { return true },
				true,
				&s.res.Switched,
			); err != nil {
				return err
			}
		default:
			if err := s.retireCoveredLoose(
				func(id object.ID) bool { return !packedSet[id] },
				func(id object.ID) bool { return !s.rootReachable[id] },
				true,
				&s.res.Switched,
			); err != nil {
				return err
			}
		}
	}
	return s.retireEligibleDeferredPacks()
}
