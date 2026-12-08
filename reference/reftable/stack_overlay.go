package reftable

import (
	"context"
	"errors"
	"slices"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
)

func combineOverlayExclude(a, b func(reference.Name) bool) func(reference.Name) bool {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return func(n reference.Name) bool {
		return a(n) || b(n)
	}
}

// ApplyOverlayBatch executes batch across a linked-worktree private reftable
// stack and a repository-wide shared reftable stack, holding both stack locks in
// deterministic path order while publishing each stack's table atomically and
// sequencing cross-stack updates via [reference.ChooseCrossStackOrder] and
// [reference.FindPartialSwapRejection] to avoid intermediate prefix conflicts.
func ApplyOverlayBatch(
	ctx context.Context,
	priv, shared *StackStore,
	isPrivate func(string) bool,
	validator reference.Validator,
	batch reference.Batch,
) (reference.BatchResult, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in ApplyOverlayBatch is misuse")
	}
	if shared == nil {
		panic("reftable: nil shared StackStore in ApplyOverlayBatch is misuse")
	}
	res, err := ApplyOverlayBatchWithLog(ctx, priv, shared, isPrivate, validator, reflog.FromRefBatch(batch))
	return reflog.ToRefBatchResult(res), err
}

// ApplyOverlayBatchWithLog executes a reflog-aware batch across a
// linked-worktree private reftable stack and a repository-wide shared reftable
// stack, holding both stack locks in deterministic path order while publishing
// each stack's table atomically and sequencing cross-stack updates to avoid
// intermediate prefix conflicts.
func ApplyOverlayBatchWithLog(
	ctx context.Context,
	priv, shared *StackStore,
	isPrivate func(string) bool,
	validator reference.Validator,
	batch reflog.Batch,
) (reflog.BatchResult, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in ApplyOverlayBatchWithLog is misuse")
	}
	if shared == nil {
		panic("reftable: nil shared StackStore in ApplyOverlayBatchWithLog is misuse")
	}
	if priv == nil {
		return shared.BindValidator(validator).UpdateWithLog(ctx, batch)
	}
	if isPrivate == nil {
		isPrivate = func(string) bool { return false }
	}

	privOrigExclude := priv.excludeNames
	sharedOrigExclude := shared.excludeNames
	effValidator := validator
	if privOrigExclude != nil || sharedOrigExclude != nil {
		effValidator = reference.NewExcludeValidator(validator, func(n reference.Name) bool {
			if isPrivate(n.String()) {
				return privOrigExclude != nil && privOrigExclude(n)
			}
			return sharedOrigExclude != nil && sharedOrigExclude(n)
		})
	}

	priv = priv.BindValidator(validator).WithExcludeNames(combineOverlayExclude(privOrigExclude, func(n reference.Name) bool {
		return !isPrivate(n.String())
	}))
	shared = shared.BindValidator(validator).WithExcludeNames(combineOverlayExclude(sharedOrigExclude, func(n reference.Name) bool {
		return isPrivate(n.String())
	}))

	if _, err := ResolveLockTimeoutOverride(batch.LockTimeout, shared.shared.lockTimeout); err != nil {
		return reflog.BatchResult{}, err
	}
	refBatch := reflog.ToRefBatch(batch)
	refUpdates := refBatch.Updates
	isBroken := func(rawName string) (bool, error) {
		if isPrivate(rawName) {
			return priv.isBrokenStoredForDelete(ctx, rawName)
		}
		return shared.isBrokenStoredForDelete(ctx, rawName)
	}
	if err := reference.ValidateBatchOperandNames(ctx, refUpdates, effValidator, isBroken); err != nil {
		return reflog.BatchResult{}, err
	}

	sharedReflogProps := shared.ReflogProperties()
	privReflogProps := priv.ReflogProperties()
	var trackedProp reference.Name
	if !privReflogProps.TrackedSymref.IsZero() && isPrivate(privReflogProps.TrackedSymref.String()) {
		trackedProp = privReflogProps.TrackedSymref
	} else if !sharedReflogProps.TrackedSymref.IsZero() && !isPrivate(sharedReflogProps.TrackedSymref.String()) {
		trackedProp = sharedReflogProps.TrackedSymref
	}
	var retargetProp reference.Name
	if !privReflogProps.RetargetSymref.IsZero() && isPrivate(privReflogProps.RetargetSymref.String()) {
		retargetProp = privReflogProps.RetargetSymref
	} else if !sharedReflogProps.RetargetSymref.IsZero() && !isPrivate(sharedReflogProps.RetargetSymref.String()) {
		retargetProp = sharedReflogProps.RetargetSymref
	}
	overlayProps := reference.StoreProperties{
		AtomicScope:           reference.AtomicPerStack,
		ScanSnapshot:          false,
		CaseConflictsPossible: false,
		RefusedTransitions:    []reference.RefusedTransition{reference.TransitionCrossStackSwap},
	}
	overlayReflogProps := reflog.Properties{
		Retention:      reflog.RetentionSurvivesSymbolicDelete,
		MaxRecordBytes: sharedReflogProps.MaxRecordBytes,
		TrackedSymref:  trackedProp,
		RetargetSymref: retargetProp,
	}
	trackedSymref, hasTracked, tErr := reflog.AdmitTrackedSymref(ctx, batch, overlayReflogProps, effValidator)
	if tErr != nil {
		return reflog.BatchResult{}, tErr
	}
	if err := checkStackContext(ctx); err != nil {
		return reflog.BatchResult{}, err
	}
	if err := priv.checkClosed("overlay-batch"); err != nil {
		return reflog.BatchResult{}, reference.AttachBatchError(err, refUpdates, 0, nil, hostTablesListPath(priv.shared.host))
	}
	if err := shared.checkClosed("overlay-batch"); err != nil {
		return reflog.BatchResult{}, reference.AttachBatchError(err, refUpdates, 0, nil, hostTablesListPath(shared.shared.host))
	}
	if stackIdentityKey(priv) == stackIdentityKey(shared) {
		sfErr := &reference.StorageFailureError{
			Path: priv.StackPath(),
			Op:   "overlay-batch",
			Err:  errors.New("private and shared reftable stacks must be distinct"),
		}
		return reflog.BatchResult{}, reference.AttachBatchError(sfErr, refUpdates, 0, nil, hostTablesListPath(priv.shared.host))
	}
	if err := checkStackCoordHolds(ctx, priv, shared); err != nil {
		return reflog.BatchResult{}, err
	}

	var txSession *reference.TransactionSession
	txSession, ctx = reference.EnsureTransactionSession(ctx, refBatch)
	if res, err := txSession.Preparing(ctx, "refreftable-overlay-update-after-preparing"); err != nil {
		return reflog.BatchResult{NotificationErr: res.NotificationErr}, err
	}

	privListPath := hostTablesListPath(priv.shared.host)
	sharedListPath := hostTablesListPath(shared.shared.host)
	lockFor, releaseBoth, err := acquireOrderedStackWriteLocks(ctx, []*StackStore{priv, shared}, batch.LockTimeout)
	if err != nil {
		err = reference.AttachBatchError(err, refUpdates, 0, nil, sharedListPath)
		noteErr := txSession.AbortInitial(ctx)
		return reflog.BatchResult{NotificationErr: noteErr}, err
	}
	defer releaseBoth()

	privLock := lockFor(priv)
	sharedLock := lockFor(shared)

	mergedSnap, errLk, err := buildSparseBatchSnapshot(ctx, []*stackWriteLock{privLock, sharedLock}, batch, trackedSymref, hasTracked)
	if err != nil {
		errListPath := sharedListPath
		if errLk == privLock {
			errListPath = privListPath
		}
		err = reference.AttachBatchError(err, refUpdates, 0, nil, errListPath)
		releaseBoth()
		noteErr := txSession.AbortInitial(ctx)
		return reflog.BatchResult{NotificationErr: noteErr}, err
	}

	planned, sharedFirst, planErr := planCrossStackReftableBatch(ctx, shared.Format(), overlayProps, overlayReflogProps, effValidator, isPrivate, mergedSnap, batch)
	if planErr != nil {
		releaseBoth()
		noteErr := txSession.AbortInitial(ctx)
		return reflog.BatchResult{NotificationErr: noteErr}, planErr
	}

	heldLocks := []string{privLock.LockPath()}
	if sharedLock != privLock {
		heldLocks = append(heldLocks, sharedLock.LockPath())
		slices.Sort(heldLocks)
	}

	if res, err := txSession.Prepared(ctx, planned.TxUpdates, heldLocks, nil, "refreftable-overlay-update-before-commit", releaseBoth); err != nil {
		return reflog.BatchResult{NotificationErr: res.NotificationErr}, err
	}

	privIncludeRef := func(n reference.Name) bool { return isPrivate(n.String()) }
	sharedIncludeRef := func(n reference.Name) bool { return !isPrivate(n.String()) }

	var privStep1LogFilter, privTrailingLogFilter func(reflog.PlannedLogWrite) bool
	var sharedStep1LogFilter, sharedTrailingLogFilter func(reflog.PlannedLogWrite) bool
	if sharedFirst {
		sharedStep1LogFilter = func(lw reflog.PlannedLogWrite) bool {
			if isPrivate(lw.Name.String()) {
				return false
			}
			out := planned.Outcomes[lw.UpdateIndex]
			return !isPrivate(out.Target.String())
		}
		sharedTrailingLogFilter = func(lw reflog.PlannedLogWrite) bool {
			if isPrivate(lw.Name.String()) {
				return false
			}
			out := planned.Outcomes[lw.UpdateIndex]
			return isPrivate(out.Target.String())
		}
		privStep1LogFilter = func(lw reflog.PlannedLogWrite) bool {
			return isPrivate(lw.Name.String())
		}
	} else {
		privStep1LogFilter = func(lw reflog.PlannedLogWrite) bool {
			if !isPrivate(lw.Name.String()) {
				return false
			}
			out := planned.Outcomes[lw.UpdateIndex]
			return isPrivate(out.Target.String())
		}
		privTrailingLogFilter = func(lw reflog.PlannedLogWrite) bool {
			if !isPrivate(lw.Name.String()) {
				return false
			}
			out := planned.Outcomes[lw.UpdateIndex]
			return !isPrivate(out.Target.String())
		}
		sharedStep1LogFilter = func(lw reflog.PlannedLogWrite) bool {
			return !isPrivate(lw.Name.String())
		}
	}

	privStep1Refs, privStep1Logs, err := buildStackStepRecords(ctx, privLock, 1, planned, privIncludeRef, privStep1LogFilter)
	if err != nil {
		err = reference.AttachBatchError(err, refUpdates, 0, nil, privListPath)
		releaseBoth()
		noteErr := txSession.Abort(ctx, planned.TxUpdates)
		return reflog.BatchResult{NotificationErr: noteErr}, err
	}
	sharedRefs, sharedLogs, err := buildStackStepRecords(ctx, sharedLock, 1, planned, sharedIncludeRef, sharedStep1LogFilter)
	if err != nil {
		err = reference.AttachBatchError(err, refUpdates, 0, nil, sharedListPath)
		releaseBoth()
		noteErr := txSession.Abort(ctx, planned.TxUpdates)
		return reflog.BatchResult{NotificationErr: noteErr}, err
	}
	var privTrailingLogs []LogRecord
	if privTrailingLogFilter != nil {
		privTrailingLogs = buildStackTrailingLogs(privLock, 1, planned, privTrailingLogFilter)
	}
	var sharedTrailingLogs []LogRecord
	if sharedTrailingLogFilter != nil {
		sharedTrailingLogs = buildStackTrailingLogs(sharedLock, 1, planned, sharedTrailingLogFilter)
	}

	needPrivStep1 := len(privStep1Refs) > 0 || len(privStep1Logs) > 0
	needSharedStep := len(sharedRefs) > 0 || len(sharedLogs) > 0
	needPrivTrailing := len(privTrailingLogs) > 0
	needSharedTrailing := len(sharedTrailingLogs) > 0

	var privNeedCount, sharedNeedCount uint64
	if needPrivStep1 {
		privNeedCount++
	}
	if needPrivTrailing {
		privNeedCount++
	}
	if needSharedStep {
		sharedNeedCount++
	}
	if needSharedTrailing {
		sharedNeedCount++
	}

	var privIdx1, privIdx2, sharedIdx1, sharedIdx2 uint64
	if privNeedCount > 0 {
		minIdx, maxIdx, idxErr := privLock.NextUpdateIndex(privNeedCount)
		if idxErr != nil {
			idxErr = reference.AttachBatchError(idxErr, refUpdates, firstStackUpdateIdx(planned, isPrivate, true), nil, privListPath)
			releaseBoth()
			noteErr := txSession.Abort(ctx, planned.TxUpdates)
			return reflog.BatchResult{NotificationErr: noteErr}, idxErr
		}
		if needPrivStep1 {
			privIdx1 = minIdx
			privIdx2 = maxIdx
		} else {
			privIdx2 = minIdx
		}
	}
	if sharedNeedCount > 0 {
		minIdx, maxIdx, idxErr := sharedLock.NextUpdateIndex(sharedNeedCount)
		if idxErr != nil {
			idxErr = reference.AttachBatchError(idxErr, refUpdates, firstStackUpdateIdx(planned, isPrivate, false), nil, sharedListPath)
			releaseBoth()
			noteErr := txSession.Abort(ctx, planned.TxUpdates)
			return reflog.BatchResult{NotificationErr: noteErr}, idxErr
		}
		if needSharedStep {
			sharedIdx1 = minIdx
			sharedIdx2 = maxIdx
		} else {
			sharedIdx2 = minIdx
		}
	}

	setRecordIndices(privStep1Refs, privStep1Logs, privIdx1)
	setRecordIndices(sharedRefs, sharedLogs, sharedIdx1)
	setRecordIndices(nil, privTrailingLogs, privIdx2)
	setRecordIndices(nil, sharedTrailingLogs, sharedIdx2)

	var applied []reference.Update
	if sharedFirst {
		if needSharedStep {
			if _, pubErr := sharedLock.PublishTable(ctx, sharedIdx1, sharedIdx1, sharedRefs, sharedLogs); pubErr != nil {
				pubErr = reference.AttachBatchError(pubErr, refUpdates, firstStackUpdateIdx(planned, isPrivate, false), applied, sharedListPath)
				releaseBoth()
				noteErr := txSession.Abort(ctx, planned.TxUpdates)
				return reflog.BatchResult{NotificationErr: noteErr}, pubErr
			}
			applied = completedAppliedUpdates(planned, isPrivate, false, true, false, false)
		}
		if needPrivStep1 {
			if _, pubErr := privLock.PublishTable(ctx, privIdx1, privIdx1, privStep1Refs, privStep1Logs); pubErr != nil {
				failIdx := firstStackUpdateIdx(planned, isPrivate, true)
				pubErr = reference.AttachBatchError(pubErr, refUpdates, failIdx, applied, privListPath)
				releaseBoth()
				noteErr := txSession.Abort(ctx, planned.TxUpdates)
				return reflog.BatchResult{NotificationErr: noteErr}, pubErr
			}
			applied = completedAppliedUpdates(planned, isPrivate, true, true, true, false)
		}
		if needSharedTrailing {
			if needSharedStep {
				if reErr := sharedLock.ReacquireAndReload(ctx, batch.LockTimeout); reErr != nil {
					failIdx := firstTrailingLogUpdateIdx(planned, isPrivate, false)
					reErr = reference.AttachBatchError(reErr, refUpdates, failIdx, applied, sharedListPath)
					releaseBoth()
					noteErr := txSession.Abort(ctx, planned.TxUpdates)
					return reflog.BatchResult{NotificationErr: noteErr}, reErr
				}
			}
			trailIdx, _, idxErr := sharedLock.NextUpdateIndex(1)
			if idxErr != nil {
				failIdx := firstTrailingLogUpdateIdx(planned, isPrivate, false)
				idxErr = reference.AttachBatchError(idxErr, refUpdates, failIdx, applied, sharedListPath)
				releaseBoth()
				noteErr := txSession.Abort(ctx, planned.TxUpdates)
				return reflog.BatchResult{NotificationErr: noteErr}, idxErr
			}
			setRecordIndices(nil, sharedTrailingLogs, trailIdx)
			if _, pubErr := sharedLock.PublishTable(ctx, trailIdx, trailIdx, nil, sharedTrailingLogs); pubErr != nil {
				failIdx := firstTrailingLogUpdateIdx(planned, isPrivate, false)
				pubErr = reference.AttachBatchError(pubErr, refUpdates, failIdx, applied, sharedListPath)
				releaseBoth()
				noteErr := txSession.Abort(ctx, planned.TxUpdates)
				return reflog.BatchResult{NotificationErr: noteErr}, pubErr
			}
		}
	} else {
		if needPrivStep1 {
			if _, pubErr := privLock.PublishTable(ctx, privIdx1, privIdx1, privStep1Refs, privStep1Logs); pubErr != nil {
				pubErr = reference.AttachBatchError(pubErr, refUpdates, firstStackUpdateIdx(planned, isPrivate, true), applied, privListPath)
				releaseBoth()
				noteErr := txSession.Abort(ctx, planned.TxUpdates)
				return reflog.BatchResult{NotificationErr: noteErr}, pubErr
			}
			applied = completedAppliedUpdates(planned, isPrivate, true, false, false, false)
		}
		if needSharedStep {
			if _, pubErr := sharedLock.PublishTable(ctx, sharedIdx1, sharedIdx1, sharedRefs, sharedLogs); pubErr != nil {
				pubErr = reference.AttachBatchError(pubErr, refUpdates, firstStackUpdateIdx(planned, isPrivate, false), applied, sharedListPath)
				releaseBoth()
				noteErr := txSession.Abort(ctx, planned.TxUpdates)
				return reflog.BatchResult{NotificationErr: noteErr}, pubErr
			}
			applied = completedAppliedUpdates(planned, isPrivate, true, true, false, true)
		}
		if needPrivTrailing {
			if needPrivStep1 {
				if reErr := privLock.ReacquireAndReload(ctx, batch.LockTimeout); reErr != nil {
					failIdx := firstTrailingLogUpdateIdx(planned, isPrivate, true)
					reErr = reference.AttachBatchError(reErr, refUpdates, failIdx, applied, privListPath)
					releaseBoth()
					noteErr := txSession.Abort(ctx, planned.TxUpdates)
					return reflog.BatchResult{NotificationErr: noteErr}, reErr
				}
			}
			trailIdx, _, idxErr := privLock.NextUpdateIndex(1)
			if idxErr != nil {
				failIdx := firstTrailingLogUpdateIdx(planned, isPrivate, true)
				idxErr = reference.AttachBatchError(idxErr, refUpdates, failIdx, applied, privListPath)
				releaseBoth()
				noteErr := txSession.Abort(ctx, planned.TxUpdates)
				return reflog.BatchResult{NotificationErr: noteErr}, idxErr
			}
			setRecordIndices(nil, privTrailingLogs, trailIdx)
			if _, pubErr := privLock.PublishTable(ctx, trailIdx, trailIdx, nil, privTrailingLogs); pubErr != nil {
				failIdx := firstTrailingLogUpdateIdx(planned, isPrivate, true)
				pubErr = reference.AttachBatchError(pubErr, refUpdates, failIdx, applied, privListPath)
				releaseBoth()
				noteErr := txSession.Abort(ctx, planned.TxUpdates)
				return reflog.BatchResult{NotificationErr: noteErr}, pubErr
			}
		}
	}

	releaseBoth()

	noteErr := txSession.Commit(ctx, planned.TxUpdates)
	return reflog.BatchResult{
		Profile:         planned.Profile,
		Outcomes:        planned.Outcomes,
		Effects:         planned.Effects,
		NotificationErr: noteErr,
	}, nil
}

func planCrossStackReftableBatch(
	ctx context.Context,
	format object.Format,
	props reference.StoreProperties,
	reflogProps reflog.Properties,
	validator reference.Validator,
	isPrivate func(string) bool,
	mergedSnap map[string]reference.SnapshotEntry,
	batch reflog.Batch,
) (reflog.PlannedBatch, bool, error) {
	logVal := reftableLogEntryValidator(format)
	if !batch.Partial {
		planned, planErr := reflog.PlanBatchLogs(ctx, format, props, reflogProps, mergedSnap, batch, validator, logVal)
		if planErr != nil {
			return reflog.PlannedBatch{}, false, planErr
		}
		sharedFirst, swapErr := reference.ChooseCrossStackOrder(mergedSnap, planned.Outcomes, isPrivate)
		if swapErr != nil {
			return reflog.PlannedBatch{}, false, swapErr
		}
		return planned, sharedFirst, nil
	}

	planned, planErr := reflog.PlanBatchLogs(ctx, format, props, reflogProps, mergedSnap, batch, validator, logVal)
	if planErr != nil {
		return reflog.PlannedBatch{}, false, planErr
	}

	rejected := make(map[int]reference.UpdateOutcome)
	for {
		sharedFirst, swapConflict := reference.FindPartialSwapRejection(mergedSnap, planned.Outcomes, isPrivate)
		if swapConflict == nil {
			return planned, sharedFirst, nil
		}
		rejected[swapConflict.Index] = *swapConflict

		subUpdates := make([]reflog.BatchUpdate, 0, len(batch.Updates)-len(rejected))
		origIndices := make([]int, 0, len(batch.Updates)-len(rejected))
		for i, u := range batch.Updates {
			if _, isRej := rejected[i]; isRej {
				continue
			}
			subUpdates = append(subUpdates, u)
			origIndices = append(origIndices, i)
		}
		subBatch := batch
		subBatch.Updates = subUpdates
		subPlanned, subErr := reflog.PlanBatchLogs(ctx, format, props, reflogProps, mergedSnap, subBatch, validator, logVal)
		if subErr != nil {
			return reflog.PlannedBatch{}, false, subErr
		}
		planned = remapSubPlannedBatch(batch.Updates, origIndices, rejected, subPlanned)
	}
}

func remapSubPlannedBatch(
	allUpdates []reflog.BatchUpdate,
	origIndices []int,
	rejected map[int]reference.UpdateOutcome,
	sub reflog.PlannedBatch,
) reflog.PlannedBatch {
	out := reflog.PlannedBatch{
		Profile:   sub.Profile,
		Outcomes:  make([]reference.UpdateOutcome, len(allUpdates)),
		TxUpdates: make([]reference.TransactionUpdate, 0, len(sub.TxUpdates)),
		LogWrites: make([]reflog.PlannedLogWrite, len(sub.LogWrites)),
		Effects:   sub.Effects,
	}
	for idx, rej := range rejected {
		out.Outcomes[idx] = rej
	}
	for subIdx, origIdx := range origIndices {
		o := sub.Outcomes[subIdx]
		o.Index = origIdx
		out.Outcomes[origIdx] = o
	}
	out.TxUpdates = append(out.TxUpdates, sub.TxUpdates...)
	for i, lw := range sub.LogWrites {
		lw.UpdateIndex = origIndices[lw.UpdateIndex]
		out.LogWrites[i] = lw
	}
	return out
}

func setRecordIndices(refs []RefRecord, logs []LogRecord, stepIdx uint64) {
	for i := range refs {
		refs[i].UpdateIndex = stepIdx
	}
	for i := range logs {
		if logs[i].Type == LogTypeEntry {
			logs[i].UpdateIndex = stepIdx
		}
	}
}

func firstStackUpdateIdx(planned reflog.PlannedBatch, isPrivate func(string) bool, privateStack bool) int {
	for _, out := range planned.Outcomes {
		if out.Applied && isPrivate(out.Target.String()) == privateStack {
			return out.Index
		}
	}
	for _, lw := range planned.LogWrites {
		if isPrivate(lw.Name.String()) == privateStack {
			return lw.UpdateIndex
		}
	}
	return 0
}

func firstTrailingLogUpdateIdx(planned reflog.PlannedBatch, isPrivate func(string) bool, trailingPrivate bool) int {
	for _, lw := range planned.LogWrites {
		if isPrivate(lw.Name.String()) == trailingPrivate {
			out := planned.Outcomes[lw.UpdateIndex]
			if isPrivate(out.Target.String()) != trailingPrivate {
				return lw.UpdateIndex
			}
		}
	}
	return 0
}

func completedAppliedUpdates(
	planned reflog.PlannedBatch,
	isPrivate func(string) bool,
	privStep1Done bool,
	sharedStepDone bool,
	privLogsForSharedDone bool,
	sharedLogsForPrivDone bool,
) []reference.Update {
	var outUpdates []reference.Update
	for _, out := range planned.Outcomes {
		if !out.Applied {
			continue
		}
		targetPriv := isPrivate(out.Target.String())
		if targetPriv && !privStep1Done {
			continue
		}
		if !targetPriv && !sharedStepDone {
			continue
		}
		allLogsDone := true
		for _, lw := range planned.LogWrites {
			if lw.UpdateIndex != out.Index {
				continue
			}
			lwPriv := isPrivate(lw.Name.String())
			if lwPriv == targetPriv {
				continue
			}
			if lwPriv && !privLogsForSharedDone {
				allLogsDone = false
				break
			}
			if !lwPriv && !sharedLogsForPrivDone {
				allLogsDone = false
				break
			}
		}
		if allLogsDone {
			outUpdates = append(outUpdates, reference.CloneUpdate(out.Update))
		}
	}
	return outUpdates
}
