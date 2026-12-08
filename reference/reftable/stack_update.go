package reftable

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
)

type stackWriteLock struct {
	store        *StackStore
	releaseCoord func()
	listLock     StackLock
	lease        stackLease
}

func (s *StackStore) acquireStackWriteLock(ctx context.Context, lockTimeout opt.Val[time.Duration]) (*stackWriteLock, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in acquireStackWriteLock is misuse")
	}
	waitBound, err := ResolveLockTimeoutOverride(lockTimeout, s.shared.lockTimeout)
	if err != nil {
		return nil, err
	}
	if err := s.checkClosed("acquire-write-lock"); err != nil {
		return nil, err
	}
	releaseCoord, err := s.acquireCoord(ctx, lockTimeout)
	if err != nil {
		return nil, err
	}
	lk, err := s.shared.host.AcquireStackLock(ctx, waitBound)
	if err != nil {
		releaseCoord()
		return nil, err
	}
	lease, err := s.openLockedStack(ctx)
	if err != nil {
		_ = lk.Rollback()
		releaseCoord()
		return nil, err
	}
	return &stackWriteLock{
		store:        s,
		releaseCoord: releaseCoord,
		listLock:     lk,
		lease:        lease,
	}, nil
}

func (l *stackWriteLock) LockPath() string {
	if l.listLock != nil {
		return l.listLock.LockPath()
	}
	return hostTablesListLockPath(l.store.shared.host)
}

func (l *stackWriteLock) MaxUpdateIndex() uint64 {
	if l.lease.sr == nil {
		return 0
	}
	return l.lease.sr.MaxUpdateIndex()
}

func (l *stackWriteLock) NextUpdateIndex(count uint64) (minIdx, maxIdx uint64, err error) {
	if count == 0 {
		panic("reftable: zero count in NextUpdateIndex is misuse")
	}
	curMax := l.MaxUpdateIndex()
	if math.MaxUint64-curMax < count {
		return 0, 0, &reference.StorageFailureError{
			Path: hostTablesListPath(l.store.shared.host),
			Op:   "alloc-update-index",
			Err:  errors.New("reftable 64-bit update index space exhausted"),
		}
	}
	return curMax + 1, curMax + count, nil
}

func (l *stackWriteLock) LookupSnapshotEntry(ctx context.Context, name string) (reference.SnapshotEntry, bool, error) {
	if l.store.isExcludedRaw(name) {
		return reference.SnapshotEntry{}, false, nil
	}
	rec, ok, err := l.lease.sr.lookupRawRefRecord(ctx, name)
	if err != nil {
		return reference.SnapshotEntry{}, false, err
	}
	if !ok || rec.Type == RefTypeDelete {
		return reference.SnapshotEntry{}, false, nil
	}
	se, err := rec.ToSnapshotEntry(ctx, l.store.validator)
	if err != nil {
		return reference.SnapshotEntry{}, false, err
	}
	return se, true, nil
}

func (l *stackWriteLock) IsRawDirect(ctx context.Context, name string) (bool, error) {
	if l.store.isExcludedRaw(name) {
		return false, nil
	}
	rec, ok, err := l.lease.sr.lookupRawRefRecord(ctx, name)
	if err != nil {
		return false, err
	}
	return ok && (rec.Type == RefTypeDirect || rec.Type == RefTypePeeled), nil
}

var errStopPrefixProbe = errors.New("reftable: stop prefix probe")

// loadFirstSurvivingDescendant seeks to parentName+"/" and records into snap
// any non-excluded descendants skipped because they appear in deleteTargets,
// stopping immediately at the lexicographically first non-excluded descendant
// absent from deleteTargets.
func (l *stackWriteLock) loadFirstSurvivingDescendant(
	ctx context.Context,
	parentName string,
	deleteTargets map[string]struct{},
	snap map[string]reference.SnapshotEntry,
) error {
	prefix := parentName + "/"
	err := l.lease.sr.EachMergedRefRecord(ctx, prefix, false, func(rec RefRecord) error {
		if l.store.isExcludedRaw(rec.Name) {
			return nil
		}
		if _, exists := snap[rec.Name]; !exists {
			se, sErr := rec.ToSnapshotEntry(ctx, l.store.validator)
			if sErr != nil {
				return sErr
			}
			snap[rec.Name] = se
		}
		if _, deleted := deleteTargets[rec.Name]; !deleted {
			return errStopPrefixProbe
		}
		return nil
	})
	if errors.Is(err, errStopPrefixProbe) {
		return nil
	}
	return err
}

// buildSparseBatchSnapshot materializes the minimal reference snapshot needed
// to validate and plan batch over locks (ordered highest precedence first) using
// B-tree point lookups and bounded prefix seeks instead of scanning the entire
// stack.
func buildSparseBatchSnapshot(
	ctx context.Context,
	locks []*stackWriteLock,
	batch reflog.Batch,
	trackedSymref reference.Name,
	hasTracked bool,
) (map[string]reference.SnapshotEntry, *stackWriteLock, error) {
	snap := make(map[string]reference.SnapshotEntry, len(batch.Updates)*2+4)
	lookedUp := make(map[string]struct{}, len(batch.Updates)*2+4)

	lookupInto := func(name string) (reference.SnapshotEntry, bool, *stackWriteLock, error) {
		if name == "" {
			return reference.SnapshotEntry{}, false, nil, nil
		}
		if _, seen := lookedUp[name]; seen {
			se, ok := snap[name]
			return se, ok, nil, nil
		}
		lookedUp[name] = struct{}{}
		for _, lk := range locks {
			if lk == nil {
				continue
			}
			se, ok, err := lk.LookupSnapshotEntry(ctx, name)
			if err != nil {
				return reference.SnapshotEntry{}, false, lk, err
			}
			if ok {
				snap[name] = se
				return se, true, nil, nil
			}
		}
		return reference.SnapshotEntry{}, false, nil, nil
	}

	// Phase 1: chase all update operands, trackedSymref, and new symbolic
	// targets to a fixed point so every symref chain consulted for target
	// dereferencing, resolved expectations, TrackedSymref, and final-state
	// log ID resolution is present in snap.
	queue := make([]string, 0, len(batch.Updates)*2+1)
	queued := make(map[string]struct{}, len(batch.Updates)*2+1)
	enqueue := func(name string) {
		if name == "" {
			return
		}
		if _, ok := queued[name]; ok {
			return
		}
		queued[name] = struct{}{}
		queue = append(queue, name)
	}
	if hasTracked {
		enqueue(trackedSymref.String())
	}
	for i := range batch.Updates {
		u := batch.Updates[i]
		enqueue(u.Name.String())
		if u.New.Kind() == reference.UpdateSet && u.New.Value().IsSymbolic() {
			enqueue(u.New.Value().Target().String())
		}
	}
	for head := 0; head < len(queue); head++ {
		se, ok, errLk, err := lookupInto(queue[head])
		if err != nil {
			return nil, errLk, err
		}
		if ok && !se.Broken && se.Value.IsSymbolic() {
			enqueue(se.Value.Target().String())
		}
	}

	// Classify resolved delete and set targets for Phase 2 prefix probes.
	deleteTargets := make(map[string]struct{})
	setTargets := make([]string, 0, len(batch.Updates))
	seenSet := make(map[string]struct{}, len(batch.Updates))
	for i := range batch.Updates {
		u := batch.Updates[i]
		nameStr := u.Name.String()
		var targetStr string
		isBrokenDel := u.New.Kind() == reference.UpdateDelete && u.Old.Kind() == reference.ExpectAnything
		if isBrokenDel {
			if se, ok := snap[nameStr]; ok && se.Broken && !se.ExcludedFromEach {
				targetStr = nameStr
			}
		}
		if targetStr == "" {
			if u.NoDeref {
				targetStr = nameStr
			} else {
				leaf, _, _, _, _ := reference.ChaseSnapshot(snap, u.Name, batch.MaxSymrefDepth)
				if !leaf.IsZero() {
					targetStr = leaf.String()
				} else {
					targetStr = nameStr
				}
			}
		}
		switch u.New.Kind() {
		case reference.UpdateDelete:
			deleteTargets[targetStr] = struct{}{}
		case reference.UpdateSet:
			if _, dup := seenSet[targetStr]; !dup {
				seenSet[targetStr] = struct{}{}
				setTargets = append(setTargets, targetStr)
			}
		}
	}

	// Phase 2: for every UpdateSet target, probe its '/'-delimited ancestors via
	// point lookups and seek to its first non-deleted descendant per stack.
	for _, tStr := range setTargets {
		for j := 0; j < len(tStr); j++ {
			if tStr[j] == '/' {
				if _, _, errLk, err := lookupInto(tStr[:j]); err != nil {
					return nil, errLk, err
				}
			}
		}
		for _, lk := range locks {
			if lk == nil {
				continue
			}
			if err := lk.loadFirstSurvivingDescendant(ctx, tStr, deleteTargets, snap); err != nil {
				return nil, lk, err
			}
		}
	}
	return snap, nil, nil
}

func (l *stackWriteLock) SurvivingLogRecords(ctx context.Context, exactName string) ([]LogRecord, error) {
	if l.store.isExcludedRaw(exactName) {
		return nil, nil
	}
	var recs []LogRecord
	err := l.lease.sr.EachMergedLogRecord(ctx, exactName, true, false, func(rec LogRecord) error {
		recs = append(recs, rec)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return recs, nil
}

func (l *stackWriteLock) ReacquireAndReload(ctx context.Context, lockTimeout opt.Val[time.Duration]) error {
	if l.listLock != nil {
		_ = l.listLock.Rollback()
		l.listLock = nil
	}
	l.lease.release()
	waitBound, err := ResolveLockTimeoutOverride(lockTimeout, l.store.shared.lockTimeout)
	if err != nil {
		return err
	}
	lk, err := l.store.shared.host.AcquireStackLock(ctx, waitBound)
	if err != nil {
		return err
	}
	lease, err := l.store.openLockedStack(ctx)
	if err != nil {
		_ = lk.Rollback()
		return err
	}
	l.listLock = lk
	l.lease = lease
	return nil
}

// SortRecordsForTable returns canonically ordered copies of refs (ascending
// unsigned-byte Name) and logs (ascending unsigned-byte Name, descending
// UpdateIndex) suitable for [WriteTable].
func SortRecordsForTable(refs []RefRecord, logs []LogRecord) ([]RefRecord, []LogRecord) {
	sortedRefs := slices.Clone(refs)
	slices.SortFunc(sortedRefs, func(a, b RefRecord) int {
		return strings.Compare(a.Name, b.Name)
	})
	sortedLogs := slices.Clone(logs)
	slices.SortFunc(sortedLogs, func(a, b LogRecord) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		if a.UpdateIndex > b.UpdateIndex {
			return -1
		}
		if a.UpdateIndex < b.UpdateIndex {
			return 1
		}
		return 0
	})
	return sortedRefs, sortedLogs
}

func (l *stackWriteLock) PublishTable(
	ctx context.Context,
	minIdx, maxIdx uint64,
	refs []RefRecord,
	logs []LogRecord,
) (string, error) {
	s := l.store
	if l.listLock == nil {
		return "", &reference.StorageFailureError{
			Path: hostTablesListPath(s.shared.host),
			Op:   "publish-table",
			Err:  errors.New("tables.list.lock is not held"),
		}
	}
	if err := reference.CheckCoordinationHold(ctx, s.shared.coordOwner, false); err != nil {
		return "", err
	}

	sortedRefs, sortedLogs := SortRecordsForTable(refs, logs)
	tableBytes, err := WriteTable(s.shared.format, minIdx, maxIdx, sortedRefs, sortedLogs, s.shared.writerOpts)
	if err != nil {
		return "", err
	}

	tableName, err := l.listLock.PublishTable(ctx, minIdx, maxIdx, l.lease.listNames(), tableBytes, func() error {
		if cErr := checkStackContext(ctx); cErr != nil {
			return cErr
		}
		return reference.CheckCoordinationHold(ctx, s.shared.coordOwner, false)
	})
	if err != nil {
		if errors.Is(err, reference.ErrOutcomeUnknown) {
			s.shared.cache.markStale()
		}
		return "", err
	}
	s.shared.cache.markStale()
	l.listLock = nil
	return tableName, nil
}

func (l *stackWriteLock) Release() {
	if l == nil {
		return
	}
	if l.listLock != nil {
		_ = l.listLock.Rollback()
		l.listLock = nil
	}
	l.lease.release()
	if l.releaseCoord != nil {
		rc := l.releaseCoord
		l.releaseCoord = nil
		rc()
	}
}

func reftableLogEntryValidator(format object.Format) reflog.EntryValidator {
	return func(name reference.Name, entry reflog.Entry) error {
		return ValidateHistoryEntry(format, name, entry)
	}
}

func buildStackStepRecords(
	ctx context.Context,
	lock *stackWriteLock,
	stepIdx uint64,
	planned reflog.PlannedBatch,
	includeName func(reference.Name) bool,
	includeLog func(reflog.PlannedLogWrite) bool,
) ([]RefRecord, []LogRecord, error) {
	var refs []RefRecord
	var logs []LogRecord
	var deletedDirect map[string]bool

	for _, out := range planned.Outcomes {
		if !out.Applied {
			continue
		}
		if includeName != nil && !includeName(out.Target) {
			continue
		}
		tStr := out.Target.String()
		switch out.Update.New.Kind() {
		case reference.UpdateSet:
			val := out.Update.New.Value()
			if val.IsDirect() {
				if peeled, ok := val.PeeledID(); ok {
					refs = append(refs, RefRecord{
						Name:        tStr,
						UpdateIndex: stepIdx,
						Type:        RefTypePeeled,
						ID:          val.TargetID(),
						PeeledID:    peeled,
					})
				} else {
					refs = append(refs, RefRecord{
						Name:        tStr,
						UpdateIndex: stepIdx,
						Type:        RefTypeDirect,
						ID:          val.TargetID(),
					})
				}
			} else if val.IsSymbolic() {
				refs = append(refs, RefRecord{
					Name:        tStr,
					UpdateIndex: stepIdx,
					Type:        RefTypeSymbolic,
					Target:      val.Target().String(),
				})
			}
		case reference.UpdateDelete:
			refs = append(refs, RefRecord{
				Name:        tStr,
				UpdateIndex: stepIdx,
				Type:        RefTypeDelete,
			})
			wasDirect, dErr := lock.IsRawDirect(ctx, tStr)
			if dErr != nil {
				return nil, nil, dErr
			}
			if wasDirect {
				if deletedDirect == nil {
					deletedDirect = make(map[string]bool)
				}
				deletedDirect[tStr] = true
				surviving, sErr := lock.SurvivingLogRecords(ctx, tStr)
				if sErr != nil {
					return nil, nil, sErr
				}
				for _, lr := range surviving {
					logs = append(logs, LogRecord{
						Name:        tStr,
						UpdateIndex: lr.UpdateIndex,
						Type:        LogTypeDelete,
					})
				}
			}
		case reference.UpdateUnchanged:
		}
	}

	for _, lw := range planned.LogWrites {
		if lock.store.isExcludedRaw(lw.Name.String()) {
			continue
		}
		if includeLog != nil && !includeLog(lw) {
			continue
		}
		if includeName != nil && !includeName(lw.Name) {
			continue
		}
		out := planned.Outcomes[lw.UpdateIndex]
		if out.Update.New.Kind() == reference.UpdateDelete && lw.Name == out.Target && deletedDirect[lw.Name.String()] {
			continue
		}
		logs = append(logs, LogRecord{
			Name:        lw.Name.String(),
			UpdateIndex: stepIdx,
			Type:        LogTypeEntry,
			Entry:       lw.Entry,
		})
	}
	return refs, logs, nil
}

func buildStackTrailingLogs(
	lock *stackWriteLock,
	stepIdx uint64,
	planned reflog.PlannedBatch,
	includeLog func(reflog.PlannedLogWrite) bool,
) []LogRecord {
	var logs []LogRecord
	for _, lw := range planned.LogWrites {
		if lock.store.isExcludedRaw(lw.Name.String()) {
			continue
		}
		if includeLog != nil && !includeLog(lw) {
			continue
		}
		logs = append(logs, LogRecord{
			Name:        lw.Name.String(),
			UpdateIndex: stepIdx,
			Type:        LogTypeEntry,
			Entry:       lw.Entry,
		})
	}
	return logs
}

// Update validates and atomically publishes batch in one new reftable appended
// to s's tables.list.
func (s *StackStore) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in Update is misuse")
	}
	res, err := s.UpdateWithLog(ctx, reflog.FromRefBatch(batch))
	return reflog.ToRefBatchResult(res), err
}

// UpdateWithLog validates and atomically publishes a reflog-capable batch in one
// new reftable appended to s's tables.list.
func (s *StackStore) UpdateWithLog(ctx context.Context, batch reflog.Batch) (reflog.BatchResult, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in UpdateWithLog is misuse")
	}
	if _, err := ResolveLockTimeoutOverride(batch.LockTimeout, s.shared.lockTimeout); err != nil {
		return reflog.BatchResult{}, err
	}
	mVal := s.mutationValidator()
	refBatch := reflog.ToRefBatch(batch)
	if err := reference.ValidateBatchOperandNames(ctx, refBatch.Updates, mVal, func(raw string) (bool, error) {
		return s.isBrokenStoredForDelete(ctx, raw)
	}); err != nil {
		return reflog.BatchResult{}, err
	}
	reflogProps := s.ReflogProperties()
	trackedSymref, hasTracked, tErr := reflog.AdmitTrackedSymref(ctx, batch, reflogProps, mVal)
	if tErr != nil {
		return reflog.BatchResult{}, tErr
	}
	if err := checkStackContext(ctx); err != nil {
		return reflog.BatchResult{}, err
	}
	if err := s.checkClosed("update"); err != nil {
		return reflog.BatchResult{}, reference.AttachBatchError(err, refBatch.Updates, 0, nil, hostTablesListPath(s.shared.host))
	}
	if err := reference.CheckCoordinationHold(ctx, s.shared.coordOwner, false); err != nil {
		return reflog.BatchResult{}, err
	}

	var txSession *reference.TransactionSession
	txSession, ctx = reference.EnsureTransactionSession(ctx, refBatch)
	if res, err := txSession.Preparing(ctx, "refreftable-update-after-preparing"); err != nil {
		return reflog.BatchResult{NotificationErr: res.NotificationErr}, err
	}

	listPath := hostTablesListPath(s.shared.host)
	lock, err := s.acquireStackWriteLock(ctx, batch.LockTimeout)
	if err != nil {
		err = reference.AttachBatchError(err, refBatch.Updates, 0, nil, listPath)
		noteErr := txSession.AbortInitial(ctx)
		return reflog.BatchResult{NotificationErr: noteErr}, err
	}
	defer lock.Release()

	curSnap, _, err := buildSparseBatchSnapshot(ctx, []*stackWriteLock{lock}, batch, trackedSymref, hasTracked)
	if err != nil {
		err = reference.AttachBatchError(err, refBatch.Updates, 0, nil, listPath)
		lock.Release()
		noteErr := txSession.AbortInitial(ctx)
		return reflog.BatchResult{NotificationErr: noteErr}, err
	}

	planned, planErr := reflog.PlanBatchLogs(ctx, s.shared.format, s.Properties(), reflogProps, curSnap, batch, mVal, reftableLogEntryValidator(s.shared.format))
	if planErr != nil {
		lock.Release()
		noteErr := txSession.AbortInitial(ctx)
		return reflog.BatchResult{NotificationErr: noteErr}, planErr
	}

	if res, err := txSession.Prepared(ctx, planned.TxUpdates, []string{lock.LockPath()}, nil, "refreftable-update-before-commit", lock.Release); err != nil {
		return reflog.BatchResult{NotificationErr: res.NotificationErr}, err
	}

	hasMutation := false
	for _, out := range planned.Outcomes {
		if out.Applied && out.Update.New.Kind() != reference.UpdateUnchanged {
			hasMutation = true
			break
		}
	}
	if !hasMutation && len(planned.LogWrites) > 0 {
		hasMutation = true
	}

	if hasMutation {
		stepIdx, _, idxErr := lock.NextUpdateIndex(1)
		if idxErr != nil {
			idxErr = reference.AttachBatchError(idxErr, refBatch.Updates, 0, nil, listPath)
			lock.Release()
			noteErr := txSession.Abort(ctx, planned.TxUpdates)
			return reflog.BatchResult{NotificationErr: noteErr}, idxErr
		}

		refs, logs, bErr := buildStackStepRecords(ctx, lock, stepIdx, planned, nil, nil)
		if bErr != nil {
			bErr = reference.AttachBatchError(bErr, refBatch.Updates, 0, nil, listPath)
			lock.Release()
			noteErr := txSession.Abort(ctx, planned.TxUpdates)
			return reflog.BatchResult{NotificationErr: noteErr}, bErr
		}

		if len(refs) > 0 || len(logs) > 0 {
			if _, pubErr := lock.PublishTable(ctx, stepIdx, stepIdx, refs, logs); pubErr != nil {
				pubErr = reference.AttachBatchError(pubErr, refBatch.Updates, 0, nil, listPath)
				lock.Release()
				noteErr := txSession.Abort(ctx, planned.TxUpdates)
				return reflog.BatchResult{NotificationErr: noteErr}, pubErr
			}
		}
	}

	lock.Release()

	noteErr := txSession.Commit(ctx, planned.TxUpdates)
	return reflog.BatchResult{
		Profile:         planned.Profile,
		Outcomes:        planned.Outcomes,
		Effects:         planned.Effects,
		NotificationErr: noteErr,
	}, nil
}
