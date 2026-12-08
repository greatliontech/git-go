package reffiles

import (
	"context"
	"errors"
	"os"
	"slices"
	"time"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"github.com/greatliontech/git-go/reference/reflog"
)

type batchRouter struct {
	overlay      *Store
	base         *Store
	routeOverlay func(rawName string) bool
	validator    reference.Validator
	effValidator reference.Validator
}

func (r *batchRouter) rawOwner(rawName string) *Store {
	if r.overlay != nil && r.routeOverlay != nil && r.routeOverlay(rawName) {
		return r.overlay
	}
	return r.base
}

func (r *batchRouter) owner(rawName string) *Store {
	return r.rawOwner(rawName).withBatchContext(r.validator, r.rawOwner)
}

func (r *batchRouter) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return r.owner(name.String()).Lookup(ctx, name)
}

func (r *batchRouter) properties() reference.StoreProperties {
	p := r.base.Properties()
	if r.overlay != nil {
		ovProps := r.overlay.Properties()
		if ovProps.CaseConflictsPossible {
			p.CaseConflictsPossible = true
		}
	}
	return p
}

func (r *batchRouter) reflogProperties() reflog.Properties {
	p := r.base.ReflogProperties()
	if r.overlay != nil {
		ovProps := r.overlay.ReflogProperties()
		if !p.TrackedSymref.IsZero() && r.routeOverlay != nil && r.routeOverlay(p.TrackedSymref.String()) {
			p.TrackedSymref = reference.Name{}
		}
		if !ovProps.TrackedSymref.IsZero() && r.routeOverlay != nil && r.routeOverlay(ovProps.TrackedSymref.String()) {
			p.TrackedSymref = ovProps.TrackedSymref
		}
		if !p.RetargetSymref.IsZero() && r.routeOverlay != nil && r.routeOverlay(p.RetargetSymref.String()) {
			p.RetargetSymref = reference.Name{}
		}
		if !ovProps.RetargetSymref.IsZero() && r.routeOverlay != nil && r.routeOverlay(ovProps.RetargetSymref.String()) {
			p.RetargetSymref = ovProps.RetargetSymref
		}
	}
	return p
}

func (r *batchRouter) checkCoordinationHold(ctx context.Context) error {
	return checkCoordHolds(ctx, r.base, r.overlay)
}

func (r *batchRouter) isBrokenStoredForDelete(ctx context.Context, rawName string) (bool, error) {
	return r.owner(rawName).isBrokenStoredForDelete(ctx, rawName)
}

func isTier3PlusBatchError(err error) bool {
	return errors.Is(err, reference.ErrUnresolvable) ||
		errors.Is(err, reference.ErrDuplicateUpdate) ||
		errors.Is(err, reference.ErrNotExist) ||
		errors.Is(err, reference.ErrAlreadyExists) ||
		errors.Is(err, reference.ErrExpectedSymbolic) ||
		errors.Is(err, reference.ErrWrongOldValue) ||
		errors.Is(err, reference.ErrCorrupt) ||
		errors.Is(err, reference.ErrNameConflict) ||
		errors.Is(err, reference.ErrCaseConflict)
}

func (r *batchRouter) acquireCoords(ctx context.Context, lockTimeout opt.Val[time.Duration]) (func(), error) {
	if r.overlay == nil || r.overlay.shared == r.base.shared {
		return r.base.acquireCoordOverride(ctx, "reffiles-update", lockTimeout)
	}
	first, second := r.base, r.overlay
	if r.overlay.shared.host.orderKey() < r.base.shared.host.orderKey() {
		first, second = r.overlay, r.base
	}
	rel1, err := first.acquireCoordOverride(ctx, "reffiles-update", lockTimeout)
	if err != nil {
		return nil, err
	}
	rel2, err := second.acquireCoordOverride(ctx, "reffiles-update", lockTimeout)
	if err != nil {
		rel1()
		return nil, err
	}
	return func() {
		rel2()
		rel1()
	}, nil
}

func (r *batchRouter) snapshotForUpdate(ctx context.Context, extraOperands []string) (map[string]reference.SnapshotEntry, map[string]files.PackedRecord, error) {
	baseView := r.base.withBatchContext(r.validator, r.rawOwner)
	if r.overlay == nil {
		return baseView.snapshotForUpdate(ctx, extraOperands)
	}
	baseSnap, basePacked, err := baseView.snapshotBase(ctx)
	if err != nil {
		return nil, nil, err
	}
	overView := r.overlay.withBatchContext(r.validator, r.rawOwner)
	overSnap, _, err := overView.snapshotBase(ctx)
	if err != nil {
		return nil, nil, err
	}
	for k, v := range overSnap {
		baseSnap[k] = v
	}
	if err := expandNonMemberSnapshot(ctx, baseSnap, extraOperands, r.owner); err != nil {
		return nil, nil, err
	}
	return baseSnap, basePacked, nil
}

// ApplyOverlayBatch executes batch across base and an optional overlay [*Store]
// (used by reference/partition and gitdir when composing a linked worktree's
// loose overlay store with a repository's shared store), acquiring native .lock
// files across both stores in deterministic lexicographical Name order before
// packed-refs.lock.
func ApplyOverlayBatch(
	ctx context.Context,
	overlay *Store,
	base *Store,
	routeOverlay func(rawName string) bool,
	validator reference.Validator,
	batch reference.Batch,
) (reference.BatchResult, error) {
	if ctx == nil {
		panic("reffiles: nil context.Context in Update is misuse")
	}
	res, err := ApplyOverlayBatchWithLog(ctx, overlay, base, routeOverlay, validator, reflog.FromRefBatch(batch))
	return reflog.ToRefBatchResult(res), err
}

// ApplyOverlayBatchWithLog executes a reflog-capable batch across base and an
// optional overlay [*Store], co-committing reference values and their reflog
// entries under native .lock files.
func ApplyOverlayBatchWithLog(
	ctx context.Context,
	overlay *Store,
	base *Store,
	routeOverlay func(rawName string) bool,
	validator reference.Validator,
	batch reflog.Batch,
) (reflog.BatchResult, error) {
	if ctx == nil {
		panic("reffiles: nil context.Context in UpdateWithLog is misuse")
	}
	if base == nil || base.shared == nil {
		panic("reffiles: nil base *Store in ApplyOverlayBatchWithLog is misuse")
	}
	ownerFor := func(raw string) *Store {
		if overlay != nil && routeOverlay != nil && routeOverlay(raw) {
			return overlay
		}
		return base
	}
	baseValidator := validator
	if (overlay != nil && overlay.hasExclusionFilter()) || base.hasExclusionFilter() {
		baseValidator = reference.NewExcludeValidator(validator, func(n reference.Name) bool {
			return ownerFor(n.String()).isExcludedRaw(n.String())
		})
	}
	effValidator := newFilesLayoutValidator(ownerFor, baseValidator)
	r := &batchRouter{
		overlay:      overlay,
		base:         base,
		routeOverlay: routeOverlay,
		validator:    validator,
		effValidator: effValidator,
	}
	if err := r.checkCoordinationHold(ctx); err != nil {
		return reflog.BatchResult{}, err
	}
	refBatch := reflog.ToRefBatch(batch)
	if err := reference.ValidateBatchOperandNames(ctx, refBatch.Updates, effValidator, func(raw string) (bool, error) {
		return r.isBrokenStoredForDelete(ctx, raw)
	}); err != nil {
		return reflog.BatchResult{}, err
	}
	trackedSymref, hasTracked, tErr := reflog.AdmitTrackedSymref(ctx, batch, r.reflogProperties(), effValidator)
	if tErr != nil {
		return reflog.BatchResult{}, tErr
	}
	looseTimeout := base.shared.looseTimeout
	packedTimeout := base.shared.packedTimeout
	if d, ok := batch.LockTimeout.Get(); ok {
		if d < 0 {
			return reflog.BatchResult{}, &reference.StorageFailureError{
				Path: base.errRootPath(),
				Op:   "validate-lock-timeout",
				Err:  errors.New("negative lock timeout"),
			}
		}
		looseTimeout = d
		packedTimeout = d
	}
	if err := checkContext(ctx); err != nil {
		return reflog.BatchResult{}, err
	}

	var extraOperands []string
	if hasTracked {
		symStr := trackedSymref.String()
		if !reference.IncludeInScan(effValidator, symStr) {
			extraOperands = append(extraOperands, symStr)
		}
	}
	for _, u := range batch.Updates {
		uStr := u.Name.String()
		if !reference.IncludeInScan(effValidator, uStr) {
			extraOperands = append(extraOperands, uStr)
		}
		if u.New.Kind() == reference.UpdateSet && u.New.Value().IsSymbolic() {
			tStr := u.New.Value().Target().String()
			if !reference.IncludeInScan(effValidator, tStr) {
				extraOperands = append(extraOperands, tStr)
			}
		}
	}

	var sess *reference.TransactionSession
	sess, ctx = reference.EnsureTransactionSession(ctx, refBatch)
	if res, err := sess.Preparing(ctx, "reffiles-update-after-preparing"); err != nil {
		return reflog.BatchResult{NotificationErr: res.NotificationErr}, err
	}

	releaseCoord, err := r.acquireCoords(ctx, batch.LockTimeout)
	if err != nil {
		if lh, ok := err.(*reference.LockHeldError); ok && len(refBatch.Updates) > 0 {
			lh.Name = refBatch.Updates[0].Name
			lh.Update = reference.CloneUpdatePtr(refBatch.Updates[0])
			lh.Index = 0
		}
		noteErr := sess.AbortInitial(ctx)
		return reflog.BatchResult{NotificationErr: noteErr}, err
	}
	defer releaseCoord()

	var (
		heldRefLocks    = make(map[string]hostLock)
		deferredLocks   = make(map[string]bool)
		packedLock      hostLock
		syncDirs        = make(map[hostDirKey]struct{})
		createdPreApply []hostDirKey
	)
	rollbackAllLocks := func() {
		if packedLock != nil {
			_ = packedLock.Rollback()
			packedLock = nil
		}
		for k, lk := range heldRefLocks {
			_ = lk.Rollback()
			delete(heldRefLocks, k)
		}
	}
	releaseAllLocks := func() {
		rollbackAllLocks()
		if len(createdPreApply) > 0 {
			cleanupSync := make(map[hostDirKey]struct{})
			_ = removeEmptyCreatedDirs(createdPreApply, cleanupSync)
			createdPreApply = nil
			if len(cleanupSync) > 0 {
				_, _ = syncTrackedDirs(cleanupSync)
			}
		}
	}
	defer releaseAllLocks()

	var (
		snap       map[string]reference.SnapshotEntry
		packedMap  map[string]files.PackedRecord
		planned    reflog.PlannedBatch
		lockedPack files.PackedFile
	)

	// Acquire native locks in deterministic lexicographical Name order before
	// packed-refs.lock, retrying within the caller's lock wait bound if an
	// external writer changed the resolved lock target set between unlocked
	// discovery and locked snapshot reading.
	discoveryWait := max(looseTimeout, packedTimeout)
	discoveryDeadline := time.Now().Add(discoveryWait)
	for pass := 0; ; pass++ {
		releaseAllLocks()
		clear(deferredLocks)
		clear(syncDirs)

		preSnap, prePacked, sErr := r.snapshotForUpdate(ctx, extraOperands)
		if sErr != nil {
			noteErr := sess.AbortInitial(ctx)
			return reflog.BatchResult{NotificationErr: noteErr}, sErr
		}
		if _, pErr := reflog.PlanBatchLogs(ctx, base.shared.format, r.properties(), r.reflogProperties(), preSnap, batch, effValidator, nil); pErr != nil {
			if !isTier3PlusBatchError(pErr) {
				noteErr := sess.AbortInitial(ctx)
				return reflog.BatchResult{NotificationErr: noteErr}, pErr
			}
		}

		neededRefs, needPacked, discErr := r.discoverLockTargets(ctx, preSnap, prePacked, batch, trackedSymref, hasTracked)
		if discErr != nil {
			noteErr := sess.AbortInitial(ctx)
			return reflog.BatchResult{NotificationErr: noteErr}, discErr
		}
		firstUpdateByTarget, mapErr := mapTargetToFirstUpdate(ctx, refBatch, preSnap, effValidator)
		if mapErr != nil {
			noteErr := sess.AbortInitial(ctx)
			return reflog.BatchResult{NotificationErr: noteErr}, mapErr
		}
		remainingDiscoveryWait := func(def time.Duration) time.Duration {
			if pass == 0 || def == 0 {
				return def
			}
			rem := time.Until(discoveryDeadline)
			if rem <= 0 {
				return 0
			}
			return min(def, rem)
		}

		attachLockUpdate := func(lh *reference.LockHeldError, refName string) {
			if idx, hasIdx := firstUpdateByTarget[refName]; hasIdx {
				lh.Update = reference.CloneUpdatePtr(refBatch.Updates[idx])
				lh.Index = idx
			} else if len(refBatch.Updates) > 0 {
				lh.Update = reference.CloneUpdatePtr(refBatch.Updates[0])
				lh.Index = 0
			}
		}

		deleteTargets := make(map[string]bool)
		for targetName, idx := range firstUpdateByTarget {
			if refBatch.Updates[idx].New.Kind() == reference.UpdateDelete {
				deleteTargets[targetName] = true
			}
		}
		// Identify deletion targets on the same physical store that case-conflict
		// with a non-delete TrackedSymref secondary-log target: both must defer so
		// neither holds a case-aliased lock across the other's step in deleteSteps.
		symrefConflictDeletes := make(map[string]bool)
		if hasTracked {
			symStr := trackedSymref.String()
			if !deleteTargets[symStr] && slices.Contains(neededRefs, symStr) {
				symRaw := r.rawOwner(symStr)
				if symRaw.shared.caseInsensitive {
					for delName := range deleteTargets {
						if symRaw.samePhysicalStore(r.rawOwner(delName)) && reference.HasCaseConflict(symStr, delName) {
							symrefConflictDeletes[delName] = true
						}
					}
				}
			}
		}
		hasCaseLockConflict := func(ts *Store, refName string) bool {
			if !ts.shared.caseInsensitive {
				return false
			}
			if symrefConflictDeletes[refName] {
				return true
			}
			// Defer non-deletion targets that case-conflict with a deletion target
			// on the same physical store so deletions lock, run, and release first
			// before creations acquire case-aliased paths on case-insensitive filesystems.
			if !deleteTargets[refName] {
				for delName := range deleteTargets {
					if ts.samePhysicalStore(r.rawOwner(delName)) && reference.HasCaseConflict(refName, delName) {
						return true
					}
				}
			}
			// Defer any ref that case-conflicts with a lock already held by this
			// batch on the same physical store so case-insensitive filesystems do
			// not self-collide with ErrLockHeld before locked planning reports
			// ErrCaseConflict.
			for heldName := range heldRefLocks {
				if ts.samePhysicalStore(r.rawOwner(heldName)) && reference.HasCaseConflict(heldName, refName) {
					return true
				}
			}
			return false
		}

		for _, refName := range neededRefs {
			ts := r.owner(refName)
			lRel, ok := looseRel(refName)
			if !ok || ts.isExcludedRaw(refName) {
				continue
			}
			if hasCaseLockConflict(ts, refName) {
				deferredLocks[refName] = true
				continue
			}
			parentRel := relParent(lRel)
			if _, obstructed := ts.hasNonDirAncestorBelow(parentRel); obstructed {
				deferredLocks[refName] = true
				continue
			}
			remWait := remainingDiscoveryWait(looseTimeout)
			if mkErr := ts.ensureDirTrackingCreated(ctx, parentRel, syncDirs, &createdPreApply); mkErr != nil {
				if fsio.IsNotDir(mkErr) || errors.Is(mkErr, os.ErrExist) {
					deferredLocks[refName] = true
					continue
				}
				releaseAllLocks()
				noteErr := sess.AbortInitial(ctx)
				return reflog.BatchResult{NotificationErr: noteErr}, mkErr
			}
			lLockDisp := ts.displayLockPath(lRel)
			lk, acqErr := ts.acquireLockRel(ctx, lRel, remWait)
			if acqErr != nil {
				tErr := translateAcquireError(acqErr, lLockDisp, reference.RawName(refName))
				if lh, ok := tErr.(*reference.LockHeldError); ok {
					attachLockUpdate(lh, refName)
				}
				noteErr := sess.AbortInitial(ctx)
				return reflog.BatchResult{NotificationErr: noteErr}, tErr
			}
			heldRefLocks[refName] = lk
		}

		if needPacked && !base.shared.disablePackedRefs {
			pLockDisp := base.displayLockPath("packed-refs")
			lk, acqErr := base.acquireLockRel(ctx, "packed-refs", remainingDiscoveryWait(packedTimeout))
			if acqErr != nil {
				tErr := translateAcquireError(acqErr, pLockDisp, reference.Name{})
				if lh, ok := tErr.(*reference.LockHeldError); ok && len(refBatch.Updates) > 0 {
					for i, u := range refBatch.Updates {
						if u.New.Kind() == reference.UpdateDelete {
							lh.Name = u.Name
							lh.Update = reference.CloneUpdatePtr(u)
							lh.Index = i
							break
						}
					}
					if lh.Update == nil {
						lh.Update = reference.CloneUpdatePtr(refBatch.Updates[0])
					}
				}
				noteErr := sess.AbortInitial(ctx)
				return reflog.BatchResult{NotificationErr: noteErr}, tErr
			}
			packedLock = lk
		}

		// Re-read fresh values under the acquired locks.
		if packedLock != nil {
			var pkErr error
			lockedPack, _, pkErr = base.readLockedPackedFile(ctx)
			if pkErr != nil {
				noteErr := sess.AbortInitial(ctx)
				return reflog.BatchResult{NotificationErr: noteErr}, pkErr
			}
			base.invalidatePackedCache()
		}
		var snapErr error
		snap, packedMap, snapErr = r.snapshotForUpdate(ctx, extraOperands)
		if snapErr != nil {
			noteErr := sess.AbortInitial(ctx)
			return reflog.BatchResult{NotificationErr: noteErr}, snapErr
		}

		// Verify lock coverage matches the freshly read locked snapshot.
		recheckRefs, recheckPacked, recErr := r.discoverLockTargets(ctx, snap, packedMap, batch, trackedSymref, hasTracked)
		if recErr != nil {
			releaseAllLocks()
			noteErr := sess.AbortInitial(ctx)
			return reflog.BatchResult{NotificationErr: noteErr}, recErr
		}
		missingPacked := recheckPacked && !base.shared.disablePackedRefs && packedLock == nil
		var missingRef string
		for _, rn := range recheckRefs {
			if _, held := heldRefLocks[rn]; !held && !deferredLocks[rn] {
				missingRef = rn
				break
			}
		}
		if missingRef != "" || missingPacked {
			if pass == 0 || time.Now().Before(discoveryDeadline) {
				if pass >= 2 {
					select {
					case <-ctx.Done():
						releaseAllLocks()
						cErr := ctx.Err()
						noteErr := sess.AbortInitial(ctx)
						return reflog.BatchResult{NotificationErr: noteErr}, cErr
					case <-time.After(time.Millisecond):
					}
				}
				continue
			}
			lockedTargetMap, mErr := mapTargetToFirstUpdate(ctx, refBatch, snap, effValidator)
			if mErr != nil {
				releaseAllLocks()
				noteErr := sess.AbortInitial(ctx)
				return reflog.BatchResult{NotificationErr: noteErr}, mErr
			}
			releaseAllLocks()
			var lh *reference.LockHeldError
			if missingRef != "" {
				ts := r.owner(missingRef)
				lkPath := ts.displayLockPath(missingRef)
				lh = &reference.LockHeldError{
					Resource: lkPath,
					Path:     lkPath,
					Name:     reference.RawName(missingRef),
				}
				if idx, hasIdx := lockedTargetMap[missingRef]; hasIdx {
					lh.Update = reference.CloneUpdatePtr(refBatch.Updates[idx])
					lh.Index = idx
				} else if len(refBatch.Updates) > 0 {
					lh.Update = reference.CloneUpdatePtr(refBatch.Updates[0])
				}
			} else {
				lkPath := base.displayLockPath("packed-refs")
				lh = &reference.LockHeldError{
					Resource: lkPath,
					Path:     lkPath,
				}
				for i, u := range refBatch.Updates {
					if u.New.Kind() == reference.UpdateDelete {
						lh.Name = u.Name
						lh.Update = reference.CloneUpdatePtr(u)
						lh.Index = i
						break
					}
				}
				if lh.Update == nil && len(refBatch.Updates) > 0 {
					lh.Name = refBatch.Updates[0].Name
					lh.Update = reference.CloneUpdatePtr(refBatch.Updates[0])
				}
			}
			noteErr := sess.AbortInitial(ctx)
			return reflog.BatchResult{NotificationErr: noteErr}, lh
		}

		planned, err = reflog.PlanBatchLogs(ctx, base.shared.format, r.properties(), r.reflogProperties(), snap, batch, effValidator, nil)
		if err != nil {
			releaseAllLocks()
			noteErr := sess.AbortInitial(ctx)
			return reflog.BatchResult{NotificationErr: noteErr}, err
		}
		break
	}

	// Annotate DeferredLock on prepared TransactionUpdates.
	for i := range planned.TxUpdates {
		if !planned.TxUpdates[i].Rejected && deferredLocks[planned.TxUpdates[i].TargetName.String()] {
			planned.TxUpdates[i].DeferredLock = true
		}
	}

	var heldLockPaths []string
	for _, lk := range heldRefLocks {
		heldLockPaths = append(heldLockPaths, lk.LockPath())
	}
	slices.Sort(heldLockPaths)
	if packedLock != nil {
		heldLockPaths = append(heldLockPaths, packedLock.LockPath())
	}

	var layoutUnits []reference.TransactionUnit
	if packedLock != nil {
		var packIdx []int
		for i, out := range planned.Outcomes {
			if out.Applied && out.Update.New.Kind() == reference.UpdateDelete {
				if _, inPacked := packedMap[out.Target.String()]; inPacked {
					packIdx = append(packIdx, i)
				}
			}
		}
		if len(packIdx) > 0 {
			layoutUnits = append(layoutUnits, reference.TransactionUnit{Kind: "packed-refs", UpdateIndices: packIdx})
		}
	}

	if res, err := sess.Prepared(ctx, planned.TxUpdates, heldLockPaths, layoutUnits, "reffiles-update-before-apply", releaseAllLocks); err != nil {
		return reflog.BatchResult{NotificationErr: res.NotificationErr}, err
	}
	if err := r.checkCoordinationHold(ctx); err != nil {
		releaseAllLocks()
		noteErr := sess.Abort(ctx, planned.TxUpdates)
		return reflog.BatchResult{NotificationErr: noteErr}, err
	}

	// Group planned log writes by batch update index.
	logsByIdx := make(map[int][]reflog.PlannedLogWrite)
	for _, lw := range planned.LogWrites {
		logsByIdx[lw.UpdateIndex] = append(logsByIdx[lw.UpdateIndex], lw)
	}

	// Partition mutating steps into deletions first, then creations/updates,
	// each sorted by unsigned-byte TargetName.
	var deleteSteps, setSteps []int
	for i, out := range planned.Outcomes {
		if !out.Applied {
			continue
		}
		switch out.Update.New.Kind() {
		case reference.UpdateDelete:
			deleteSteps = append(deleteSteps, i)
		case reference.UpdateSet:
			setSteps = append(setSteps, i)
		}
	}
	sortStepsByTarget := func(indices []int) {
		slices.SortFunc(indices, func(a, b int) int {
			return reference.Compare(planned.Outcomes[a].Target, planned.Outcomes[b].Target)
		})
	}
	sortStepsByTarget(deleteSteps)
	sortStepsByTarget(setSteps)

	// Release verify-only locks before running mutating steps so verify-only
	// ancestor/descendant checks don't hold locks past their own step.
	mutatingTargets := make(map[string]bool, len(deleteSteps)+len(setSteps)+1)
	for _, idx := range deleteSteps {
		mutatingTargets[planned.Outcomes[idx].Target.String()] = true
		for _, lw := range logsByIdx[idx] {
			mutatingTargets[lw.Name.String()] = true
		}
	}
	for _, idx := range setSteps {
		mutatingTargets[planned.Outcomes[idx].Target.String()] = true
		for _, lw := range logsByIdx[idx] {
			mutatingTargets[lw.Name.String()] = true
		}
	}
	for rn, lk := range heldRefLocks {
		if !mutatingTargets[rn] {
			_ = lk.Rollback()
			delete(heldRefLocks, rn)
		}
	}
	// Immediately remove empty directories created solely for verify-only or
	// Partial-rejected lock targets before mutating steps run, dropping removed
	// paths from syncDirs while retaining surviving parent directories for sync.
	createdPreApply = removeEmptyCreatedDirs(createdPreApply, syncDirs)

	var appliedUpdates []reference.Update
	curOutcomes := slices.Clone(planned.Outcomes)
	for i := range curOutcomes {
		if !curOutcomes[i].Rejected && curOutcomes[i].Update.New.Kind() != reference.UpdateUnchanged {
			curOutcomes[i].Applied = false
		}
	}

	failStepwise := func(stepErr error) (reflog.BatchResult, error) {
		releaseAllLocks()
		noteErr := sess.Abort(ctx, planned.TxUpdates)
		return reflog.BatchResult{
			Profile:         planned.Profile,
			Outcomes:        curOutcomes,
			Effects:         planned.Effects,
			NotificationErr: noteErr,
		}, stepErr
	}

	// Execute deletion steps in ascending TargetName order.
	for dPos, idx := range deleteSteps {
		if err := r.checkCoordinationHold(ctx); err != nil {
			return failStepwise(err)
		}
		u := refBatch.Updates[idx]
		tName := planned.Outcomes[idx].Target
		tStr := tName.String()
		ts := r.owner(tStr)
		lRel, ok := looseRel(tStr)
		if !ok {
			return failStepwise(&reference.BatchStorageFailureError{
				Path:    tStr,
				Update:  reference.CloneUpdatePtr(u),
				Index:   idx,
				Applied: slices.Clone(appliedUpdates),
				Cause:   os.ErrInvalid,
			})
		}
		lDisp := ts.displayPath(lRel)

		wasDeferred := deferredLocks[tStr]
		refLock := heldRefLocks[tStr]
		if refLock == nil {
			parentRel := relParent(lRel)
			if _, obstructed := ts.hasNonDirAncestorBelow(parentRel); !obstructed {
				stepSync := make(map[hostDirKey]struct{})
				if mkErr := ts.ensureDirTrackingCreated(ctx, parentRel, stepSync, &createdPreApply); mkErr != nil {
					return failStepwise(&reference.BatchStorageFailureError{
						Path:    lDisp,
						Update:  reference.CloneUpdatePtr(u),
						Index:   idx,
						Applied: slices.Clone(appliedUpdates),
						Cause:   mkErr,
					})
				}
				for k := range stepSync {
					syncDirs[k] = struct{}{}
				}
				lLockDisp := ts.displayLockPath(lRel)
				lk, acqErr := ts.acquireLockRel(ctx, lRel, looseTimeout)
				if acqErr != nil {
					return failStepwise(attachStepBatchErr(translateAcquireError(acqErr, lLockDisp, tName), u, idx, appliedUpdates, lLockDisp))
				}
				refLock = lk
				heldRefLocks[tStr] = lk
			}
		}

		var secondaryLogs []reflog.PlannedLogWrite
		for _, lw := range logsByIdx[idx] {
			if lw.Name != tName {
				secondaryLogs = append(secondaryLogs, lw)
			}
		}
		hasSecondaryLog := len(secondaryLogs) > 0

		curEntry, curExists, hadLoose, prevLooseBytes, rErr := ts.readCurrentAndRawUnderLock(ctx, tStr, lRel)
		if rErr != nil {
			return failStepwise(attachStepBatchErr(rErr, u, idx, appliedUpdates, lDisp))
		}
		if wasDeferred {
			effCur := curEntry
			if curExists {
				var effErr error
				effCur, effErr = reference.EffectiveSnapshotEntry(ctx, tStr, curEntry, r.effValidator)
				if effErr != nil {
					return failStepwise(attachStepBatchErr(effErr, u, idx, appliedUpdates, lDisp))
				}
			}
			if expErr := r.recheckStepExpectation(ctx, tName, u, idx, batch.MaxSymrefDepth, effCur, curExists, appliedUpdates); expErr != nil {
				return failStepwise(expErr)
			}
		}

		lgRel, lgOK := logRel(tStr)
		lgDisp := ts.displayPath(lgRel)
		hadPrevOwnLog := false
		var prevOwnLogBytes []byte
		if lgOK && hasSecondaryLog && !ts.isExcludedRaw(tStr) {
			if lfi, exists, stErr := ts.shared.host.lstat(ctx, lgRel); stErr == nil && exists && lfi.isRegular() {
				b, rExists, readErr := ts.shared.host.readFile(ctx, lgRel)
				if readErr != nil {
					return failStepwise(&reference.BatchStorageFailureError{
						Path:    lgDisp,
						Update:  reference.CloneUpdatePtr(u),
						Index:   idx,
						Applied: slices.Clone(appliedUpdates),
						Cause:   readErr,
					})
				}
				if rExists {
					hadPrevOwnLog = true
					prevOwnLogBytes = b
				}
			}
		}

		var secStore *Store
		var secStr, secLogRel, secLogDisp string
		hadPrevSecLog := false
		var prevSecLogBytes []byte
		if hasSecondaryLog {
			secName := secondaryLogs[0].Name
			secStr = secName.String()
			secStore = r.owner(secStr)
			secLogRel, _ = logRel(secStr)
			secLogDisp = secStore.displayPath(secLogRel)
			if heldRefLocks[secStr] == nil && !secStore.isExcludedRaw(secStr) {
				if secLooseRel, secOK := looseRel(secStr); secOK {
					secParentRel := relParent(secLooseRel)
					if _, obstructed := secStore.hasNonDirAncestorBelow(secParentRel); !obstructed {
						secDirSync := make(map[hostDirKey]struct{})
						if mkErr := secStore.ensureDirTrackingCreated(ctx, secParentRel, secDirSync, &createdPreApply); mkErr != nil {
							return failStepwise(&reference.BatchStorageFailureError{
								Path:    secStore.displayPath(secLooseRel),
								Update:  reference.CloneUpdatePtr(u),
								Index:   idx,
								Applied: slices.Clone(appliedUpdates),
								Cause:   mkErr,
							})
						}
						for k := range secDirSync {
							syncDirs[k] = struct{}{}
						}
						secLockDisp := secStore.displayLockPath(secLooseRel)
						lk, acqErr := secStore.acquireLockRel(ctx, secLooseRel, looseTimeout)
						if acqErr != nil {
							return failStepwise(attachStepBatchErr(translateAcquireError(acqErr, secLockDisp, secName), u, idx, appliedUpdates, secLockDisp))
						}
						heldRefLocks[secStr] = lk
					}
				}
			}
			if secLogRel != "" && !secStore.isExcludedRaw(secStr) {
				if lfi, exists, stErr := secStore.shared.host.lstat(ctx, secLogRel); stErr == nil && exists && lfi.isRegular() {
					b, rExists, readErr := secStore.shared.host.readFile(ctx, secLogRel)
					if readErr != nil {
						return failStepwise(&reference.BatchStorageFailureError{
							Path:    secLogDisp,
							Update:  reference.CloneUpdatePtr(u),
							Index:   idx,
							Applied: slices.Clone(appliedUpdates),
							Cause:   readErr,
						})
					}
					if rExists {
						hadPrevSecLog = true
						prevSecLogBytes = b
					}
				}
			}
		}

		// 1. Remove from packed-refs first if present.
		inPackedIdx := -1
		if !ts.shared.disablePackedRefs && !ts.isExcludedRaw(tStr) {
			for pi, rec := range lockedPack.Records {
				if rec.Name == tName {
					inPackedIdx = pi
					break
				}
			}
		}
		prevPackRecs := lockedPack.Records
		removedFromPack := false
		if inPackedIdx >= 0 && packedLock != nil {
			nextRecs := make([]files.PackedRecord, 0, len(lockedPack.Records)-1)
			nextRecs = append(nextRecs, lockedPack.Records[:inPackedIdx]...)
			nextRecs = append(nextRecs, lockedPack.Records[inPackedIdx+1:]...)
			renamed, repErr := base.replacePackedRefsLocked(ctx, nextRecs, lockedPack.Traits.Peeled, lockedPack.Traits.FullyPeeled)
			if repErr != nil {
				if renamed || errors.Is(repErr, reference.ErrOutcomeUnknown) {
					return failStepwise(&reference.BatchOutcomeUnknownError{
						Subject: tStr,
						Update:  reference.CloneUpdatePtr(u),
						Index:   idx,
						Applied: slices.Clone(appliedUpdates),
						Cause:   repErr,
					})
				}
				return failStepwise(attachStepBatchErr(repErr, u, idx, appliedUpdates, base.displayPath("packed-refs")))
			}
			lockedPack.Records = nextRecs
			removedFromPack = true
		}

		restoreDeleted := func() error {
			if removedFromPack {
				if _, pErr := base.replacePackedRefsLocked(context.WithoutCancel(ctx), prevPackRecs, lockedPack.Traits.Peeled, lockedPack.Traits.FullyPeeled); pErr != nil {
					return pErr
				}
				lockedPack.Records = prevPackRecs
			}
			return restoreStepStateAcrossStores(
				ctx,
				ts,
				secStore,
				lRel,
				hadLoose,
				prevLooseBytes,
				lgRel,
				hadPrevOwnLog,
				prevOwnLogBytes,
				hasSecondaryLog,
				secLogRel,
				hadPrevSecLog,
				prevSecLogBytes,
			)
		}

		// 2. Unlink loose file if present.
		stepSync := make(map[hostDirKey]struct{})
		if hadLoose {
			if _, rmErr := ts.shared.host.removeFile(ctx, lRel); rmErr != nil {
				mapped := mapTreeErrorToReference(rmErr, lDisp, "unlink-loose")
				if errors.Is(mapped, reference.ErrOutcomeUnknown) {
					return failStepwise(&reference.BatchOutcomeUnknownError{
						Subject: tStr,
						Update:  reference.CloneUpdatePtr(u),
						Index:   idx,
						Applied: slices.Clone(appliedUpdates),
						Cause:   mapped,
					})
				}
				if removedFromPack {
					if _, pErr := base.replacePackedRefsLocked(context.WithoutCancel(ctx), prevPackRecs, lockedPack.Traits.Peeled, lockedPack.Traits.FullyPeeled); pErr != nil {
						return failStepwise(&reference.BatchOutcomeUnknownError{
							Subject: tStr,
							Update:  reference.CloneUpdatePtr(u),
							Index:   idx,
							Applied: slices.Clone(appliedUpdates),
							Cause:   pErr,
						})
					}
					lockedPack.Records = prevPackRecs
				}
				return failStepwise(&reference.BatchStorageFailureError{
					Path:    lDisp,
					Update:  reference.CloneUpdatePtr(u),
					Index:   idx,
					Applied: slices.Clone(appliedUpdates),
					Cause:   mapped,
				})
			}
			stepSync[hostDirKey{host: ts.shared.host, relDir: relParent(lRel)}] = struct{}{}
		}

		// 3. Remove own logs/<name> before releasing reference lock.
		if lgOK && !ts.isExcludedRaw(tStr) {
			if lfi, exists, stErr := ts.shared.host.lstat(ctx, lgRel); stErr == nil && exists && !lfi.isDir() {
				if _, rmErr := ts.shared.host.removeFile(ctx, lgRel); rmErr != nil {
					return failStepwise(&reference.BatchOutcomeUnknownError{
						Subject: tStr,
						Update:  reference.CloneUpdatePtr(u),
						Index:   idx,
						Applied: slices.Clone(appliedUpdates),
						Cause:   mapTreeErrorToReference(rmErr, lgDisp, "unlink-log"),
					})
				}
				stepSync[hostDirKey{host: ts.shared.host, relDir: relParent(lgRel)}] = struct{}{}
			}
		}

		for d := range syncDirs {
			stepSync[d] = struct{}{}
		}
		clear(syncDirs)
		if _, sErr := syncTrackedDirs(stepSync); sErr != nil {
			return failStepwise(&reference.BatchOutcomeUnknownError{
				Subject: tStr,
				Update:  reference.CloneUpdatePtr(u),
				Index:   idx,
				Applied: slices.Clone(appliedUpdates),
				Cause:   sErr,
			})
		}
		clear(stepSync)

		// 4. Append TrackedSymref history if deleting the reference it pointed to,
		// restoring the deleted reference and history under retained locks on failure.
		if hasSecondaryLog {
			failPath, logErr := r.installStepLogsAfterValue(ctx, ts, tName, lgRel, nil, hadPrevSecLog, prevSecLogBytes, secondaryLogs, stepSync)
			if logErr != nil {
				if restErr := restoreDeleted(); restErr != nil {
					return failStepwise(&reference.BatchOutcomeUnknownError{
						Subject: tStr,
						Update:  reference.CloneUpdatePtr(u),
						Index:   idx,
						Applied: slices.Clone(appliedUpdates),
						Cause:   restErr,
					})
				}
				if !errors.Is(logErr, reference.ErrStorageFailure) && !errors.Is(logErr, reference.ErrOutcomeUnknown) &&
					(errors.Is(logErr, context.Canceled) || errors.Is(logErr, context.DeadlineExceeded)) {
					return failStepwise(logErr)
				}
				if failPath == "" {
					failPath = secLogDisp
				}
				return failStepwise(&reference.BatchStorageFailureError{
					Path:    failPath,
					Update:  reference.CloneUpdatePtr(u),
					Index:   idx,
					Applied: slices.Clone(appliedUpdates),
					Cause:   logErr,
				})
			}
			if fDir, sErr := syncTrackedDirs(stepSync); sErr != nil {
				if restErr := restoreDeleted(); restErr != nil {
					return failStepwise(&reference.BatchOutcomeUnknownError{
						Subject: tStr,
						Update:  reference.CloneUpdatePtr(u),
						Index:   idx,
						Applied: slices.Clone(appliedUpdates),
						Cause:   restErr,
					})
				}
				return failStepwise(&reference.BatchStorageFailureError{
					Path:    fDir,
					Update:  reference.CloneUpdatePtr(u),
					Index:   idx,
					Applied: slices.Clone(appliedUpdates),
					Cause:   sErr,
				})
			}
		}

		// Release completed deletion step's lock and prune empty directories so
		// subsequent parent-path creations can remove emptied directories.
		remainingSteps := append(slices.Clone(deleteSteps[dPos+1:]), setSteps...)
		if refLock != nil && !nameNeededInLaterSetSteps(tStr, remainingSteps, planned, logsByIdx) {
			_ = refLock.Rollback()
			delete(heldRefLocks, tStr)
		}
		if hasSecondaryLog && heldRefLocks[secStr] != nil && !nameNeededInLaterSetSteps(secStr, remainingSteps, planned, logsByIdx) {
			_ = heldRefLocks[secStr].Rollback()
			delete(heldRefLocks, secStr)
		}

		pruneSync := make(map[hostDirKey]struct{})
		ts.pruneEmptyLooseDirs(relParent(lRel), pruneSync)
		if lgOK {
			ts.pruneEmptyLogDirs(relParent(lgRel), pruneSync)
		}
		if _, sErr := syncTrackedDirs(pruneSync); sErr != nil {
			return failStepwise(&reference.BatchOutcomeUnknownError{
				Subject: tStr,
				Update:  reference.CloneUpdatePtr(u),
				Index:   idx,
				Applied: slices.Clone(appliedUpdates),
				Cause:   sErr,
			})
		}

		curOutcomes[idx].Applied = true
		appliedUpdates = append(appliedUpdates, reference.CloneUpdate(u))
	}

	// Release packed-refs.lock once all deletions have completed.
	if packedLock != nil {
		_ = packedLock.Rollback()
		packedLock = nil
	}

	// Execute creation / set steps in ascending TargetName order.
	for pos, idx := range setSteps {
		if err := r.checkCoordinationHold(ctx); err != nil {
			return failStepwise(err)
		}
		if stepErr := r.executeSetStep(
			ctx,
			refBatch,
			idx,
			planned.Outcomes[idx].Target,
			logsByIdx[idx],
			looseTimeout,
			heldRefLocks,
			deferredLocks[planned.Outcomes[idx].Target.String()],
			syncDirs,
			&createdPreApply,
			appliedUpdates,
			setSteps[pos+1:],
			planned,
			logsByIdx,
		); stepErr != nil {
			return failStepwise(stepErr)
		}
		clear(syncDirs)
		curOutcomes[idx].Applied = true
		appliedUpdates = append(appliedUpdates, reference.CloneUpdate(refBatch.Updates[idx]))
	}

	// Release any remaining locks and clean up empty lock-scaffolding
	// directories before the final checked directory sync so surviving
	// parent-directory sync failures are never swallowed on success.
	rollbackAllLocks()
	if len(createdPreApply) > 0 {
		_ = removeEmptyCreatedDirs(createdPreApply, syncDirs)
		createdPreApply = nil
	}
	if _, sErr := syncTrackedDirs(syncDirs); sErr != nil {
		return failStepwise(&reference.BatchOutcomeUnknownError{
			Subject: base.errRootPath(),
			Applied: slices.Clone(appliedUpdates),
			Cause:   sErr,
		})
	}

	noteErr := sess.Commit(ctx, planned.TxUpdates)
	return reflog.BatchResult{
		Profile:         planned.Profile,
		Outcomes:        curOutcomes,
		Effects:         planned.Effects,
		NotificationErr: noteErr,
	}, nil
}
