package repack

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
)

// DeleteObjects deletes the specified object IDs from host under an exclusive
// maintenance hold, rewriting any non-.keep, unpinned packs containing dropped
// objects and unlinking any matching loose object copies.
func DeleteObjects(ctx context.Context, host PackHost, ids ...object.ID) error {
	if ctx == nil || host == nil {
		panic("repack: nil context or PackHost in DeleteObjects is misuse")
	}
	format := host.Format()
	for _, id := range ids {
		if err := object.ValidateLookupID(format, id); err != nil {
			return err
		}
	}
	if host.Precious() {
		return &gc.RemovalRefusedError{
			Subject: host.Subject(),
			Reason:  "precious objects store forbids object deletion",
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}

	return host.HoldMaintenance(ctx, gc.LockExclusive, time.Minute, func(lockCtx context.Context, hold gc.MaintenanceHold) error {
		if err := host.RescanPacks(lockCtx); err != nil {
			return err
		}
		altReaders, aErr := hostAlternateReaders(lockCtx, host)
		if aErr != nil {
			return aErr
		}
		drop := make(map[object.ID]bool, len(ids))
		for _, id := range ids {
			if drop[id] {
				continue
			}
			drop[id] = true
			if ok, hErr := hasInReaderList(lockCtx, altReaders, id); hErr != nil {
				return hErr
			} else if ok {
				return &gc.RemovalRefusedError{
					Subject: id.String(),
					Reason:  "target object is held in an alternate store",
				}
			}
		}

		var (
			retiringPacks                    []HostPack
			preExistingStems                 = make(map[string]bool)
			keepPromisorIDs, keepOrdinaryIDs []object.ID
			seenProm, seenOrd                = make(map[object.ID]bool), make(map[object.ID]bool)
			keptPromisorRefs                 []promisor.Ref
			origAges                         = make(map[object.ID]time.Time)
			maxPromModTime, maxOrdModTime    time.Time
			hasOrdCruft                      bool
		)
		for _, pf := range host.Packs() {
			preExistingStems[pf.Name] = true
			var matchedID object.ID
			hasMatch := false
			for _, id := range ids {
				if _, _, ok := pf.Lookup(id); ok {
					matchedID, hasMatch = id, true
					break
				}
			}
			if !hasMatch {
				continue
			}
			if pf.Keep {
				return &gc.RemovalRefusedError{
					Subject: matchedID.String(),
					Reason:  fmt.Sprintf("target object is held in .keep pack %s", pf.Name),
				}
			}
			if hostHasActivePins(host, pf.Name) {
				return &gc.RemovalRefusedError{
					Subject: matchedID.String(),
					Reason:  fmt.Sprintf("target object is held in actively pinned pack %s", pf.Name),
				}
			}
			retiringPacks = append(retiringPacks, pf)
			if !pf.Promisor && pf.Cruft {
				hasOrdCruft = true
			}
			if pf.Promisor {
				if pf.ModTime.After(maxPromModTime) {
					maxPromModTime = pf.ModTime
				}
				for _, ref := range pf.PromisorRefs {
					if !drop[ref.ID] {
						keptPromisorRefs = append(keptPromisorRefs, ref)
					}
				}
			} else if pf.ModTime.After(maxOrdModTime) {
				maxOrdModTime = pf.ModTime
			}
			nEntries := pf.Index.Count()
			for idxPos := range nEntries {
				e := pf.Index.Entry(idxPos)
				if drop[e.ID] {
					continue
				}
				age := pf.EntryAge(idxPos)
				if age.After(origAges[e.ID]) {
					origAges[e.ID] = age
				}
				if pf.Promisor {
					if age.After(maxPromModTime) {
						maxPromModTime = age
					}
					if !seenProm[e.ID] {
						seenProm[e.ID] = true
						keepPromisorIDs = append(keepPromisorIDs, e.ID)
					}
				} else {
					if age.After(maxOrdModTime) {
						maxOrdModTime = age
					}
					if !seenOrd[e.ID] {
						seenOrd[e.ID] = true
						keepOrdinaryIDs = append(keepOrdinaryIDs, e.ID)
					}
				}
			}
		}

		looseAges, err := hostScanLoose(lockCtx, host)
		if err != nil {
			return err
		}
		var looseToDelete []object.ID
		seenLoose := make(map[object.ID]bool)
		for _, id := range ids {
			if !seenLoose[id] {
				if _, ok := looseAges[id]; ok {
					seenLoose[id] = true
					looseToDelete = append(looseToDelete, id)
				}
			}
		}
		hasLooseToDelete := len(looseToDelete) > 0
		if len(retiringPacks) == 0 && !hasLooseToDelete {
			return nil
		}
		if err := hostSyncPriorDurable(lockCtx, host); err != nil {
			return err
		}

		writtenStems := make(map[string]bool)
		var newlyPublished []string
		switched := false
		defer func() {
			if !switched {
				cleanupCtx := context.WithoutCancel(lockCtx)
				for _, stem := range newlyPublished {
					_, _ = host.RetirePack(cleanupCtx, stem)
				}
			}
		}()

		if len(retiringPacks) > 0 {
			if mh := host.MIDX(); mh != nil {
				midxLock, mErr := mh.AcquireLock(lockCtx, time.Minute)
				if mErr != nil {
					return mErr
				}
				defer func() { _ = midxLock.Close() }()
			}

			now := host.Clock().Now()
			var ordCruftMtimes map[object.ID]uint32
			if hasOrdCruft && len(keepOrdinaryIDs) > 0 {
				ordCruftMtimes = buildCruftMtimes(origAges, keepOrdinaryIDs, now)
			}
			mergedPromRefs := promisor.UnionRefs(keptPromisorRefs)
			if len(keepPromisorIDs) > 0 || len(mergedPromRefs) > 0 {
				wpf, wErr := host.WriteAndPublishPack(lockCtx, host.Reader(), keepPromisorIDs, pack.DefaultWriteOptions(), PackPublishSpec{
					Promisor:     true,
					PromisorRefs: mergedPromRefs,
					ModTime:      cmp.Or(maxPromModTime, now),
				})
				if wErr != nil {
					return wErr
				}
				if wpf.Name != "" {
					writtenStems[wpf.Name] = true
					if !preExistingStems[wpf.Name] {
						newlyPublished = append(newlyPublished, wpf.Name)
					}
				}
			}
			if len(keepOrdinaryIDs) > 0 {
				wpf, wErr := host.WriteAndPublishPack(lockCtx, host.Reader(), keepOrdinaryIDs, pack.DefaultWriteOptions(), PackPublishSpec{
					CruftMtimes: ordCruftMtimes,
					ModTime:     cmp.Or(maxOrdModTime, now),
				})
				if wErr != nil {
					return wErr
				}
				if wpf.Name != "" {
					writtenStems[wpf.Name] = true
					if !preExistingStems[wpf.Name] {
						newlyPublished = append(newlyPublished, wpf.Name)
					}
				}
			}
			if err := gc.ValidateMaintenanceHold(hold, host.Owner()); err != nil {
				return err
			}
			for _, retired := range retiringPacks {
				if writtenStems[retired.Name] {
					continue
				}
				if hostHasActivePins(host, retired.Name) {
					return &gc.RemovalRefusedError{
						Subject: retired.Name,
						Reason:  fmt.Sprintf("pack %s is actively pinned", retired.Name),
					}
				}
			}
		}

		if err := gc.ValidateMaintenanceHold(hold, host.Owner()); err != nil {
			return err
		}
		switched = true
		host.BumpRoundGen()
		if hasLooseToDelete {
			if lh, ok := UnwrapAs[LooseHost](host); ok {
				for _, id := range looseToDelete {
					if _, err := lh.DeleteLoose(lockCtx, id); err != nil {
						return err
					}
				}
			}
		}
		if len(retiringPacks) > 0 {
			var toRemove []HostPack
			unlinkStems := make(map[string]bool, len(retiringPacks))
			for _, retired := range retiringPacks {
				if writtenStems[retired.Name] {
					continue
				}
				toRemove = append(toRemove, retired)
				unlinkStems[retired.Name] = true
			}
			if len(toRemove) > 0 {
				if mh := host.MIDX(); mh != nil && mh.NeedsRetireForStems(unlinkStems) {
					if _, err := mh.RetireActive(lockCtx, time.Minute); err != nil {
						return err
					}
				}
				for _, retired := range toRemove {
					if _, err := host.RetirePack(lockCtx, retired.Name); err != nil {
						if errors.Is(err, ErrPackPinned) {
							return &gc.RemovalRefusedError{
								Subject: retired.Name,
								Reason:  fmt.Sprintf("target object is held in actively pinned pack %s", retired.Name),
							}
						}
						return err
					}
				}
			}
			if err := hostSyncInfoPacks(lockCtx, host); err != nil {
				return err
			}
		}
		return host.RescanPacks(lockCtx)
	})
}
