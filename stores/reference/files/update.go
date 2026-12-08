package reffiles

import (
	"context"
	"errors"
	"os"
	"slices"
	"time"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"github.com/greatliontech/git-go/reference/reflog"
)

// readLockedPackedFile reads and parses packed-refs directly from storage while
// the caller holds packed-refs.lock.
func (s *Store) readLockedPackedFile(ctx context.Context) (files.PackedFile, bool, error) {
	if s.shared.disablePackedRefs {
		return files.PackedFile{}, false, nil
	}
	data, exists, err := s.shared.host.readLockedPackedBytes(ctx)
	if err != nil || !exists {
		return files.PackedFile{}, false, err
	}
	pf, pErr := files.ParsePackedRefs(ctx, s.shared.format, data, nil)
	if pErr != nil {
		return files.PackedFile{}, false, pErr
	}
	if err := validatePackedRecordPaths(s.displayPath("packed-refs"), pf.Records); err != nil {
		return files.PackedFile{}, false, err
	}
	return pf, true, nil
}

// replacePackedRefsLocked writes complete replacement bytes to packed-refs.new,
// syncs it, atomically renames packed-refs.new to packed-refs while retaining
// packed-refs.lock, and syncs rootDir.
func (s *Store) replacePackedRefsLocked(
	ctx context.Context,
	records []files.PackedRecord,
	peeled, fullyPeeled bool,
) (renamed bool, err error) {
	encoded, err := files.FormatPackedRefs(s.shared.format, records, peeled, fullyPeeled)
	if err != nil {
		return false, err
	}
	return s.shared.host.replacePackedRefsLocked(ctx, &s.shared.packed, encoded)
}

// Update validates and applies batch in stepwise order (deletions before
// creations, ascending unsigned-byte Name order within each class), holding
// native .lock files and making every step crash-durable before returning.
func (s *Store) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	return ApplyOverlayBatch(ctx, nil, s, nil, s.validator, batch)
}

// UpdateWithLog validates and applies a reflog-capable batch in stepwise order,
// co-committing reference values and their reflog entries under native .lock files.
func (s *Store) UpdateWithLog(ctx context.Context, batch reflog.Batch) (reflog.BatchResult, error) {
	return ApplyOverlayBatchWithLog(ctx, nil, s, nil, s.validator, batch)
}

func nameNeededInLaterSetSteps(
	name string,
	laterSetSteps []int,
	planned reflog.PlannedBatch,
	logsByIdx map[int][]reflog.PlannedLogWrite,
) bool {
	for _, idx := range laterSetSteps {
		if planned.Outcomes[idx].Target.String() == name {
			return true
		}
		for _, lw := range logsByIdx[idx] {
			if lw.Name.String() == name {
				return true
			}
		}
	}
	return false
}

func (r *batchRouter) discoverLockTargets(
	ctx context.Context,
	snap map[string]reference.SnapshotEntry,
	packedMap map[string]files.PackedRecord,
	batch reflog.Batch,
	trackedSymref reference.Name,
	hasTracked bool,
) ([]string, bool, error) {
	eff := make(map[string]reference.SnapshotEntry, len(snap))
	for k, e := range snap {
		proj, err := reference.EffectiveSnapshotEntry(ctx, k, e, r.effValidator)
		if err != nil {
			return nil, false, err
		}
		eff[k] = proj
	}
	var trackedTarget string
	var hasTrackedTarget bool
	if hasTracked {
		trackedTarget, hasTrackedTarget = chaseSymrefLeaf(eff, trackedSymref.String(), batch.MaxSymrefDepth, true)
	}

	lockSet := make(map[string]struct{}, len(batch.Updates)+1)
	needPacked := false

	for _, u := range batch.Updates {
		var tStr string
		if u.NoDeref || (u.New.Kind() == reference.UpdateDelete && u.Old.Kind() == reference.ExpectAnything && eff[u.Name.String()].Broken) {
			tStr = u.Name.String()
		} else {
			leaf, ok := chaseSymrefLeaf(eff, u.Name.String(), batch.MaxSymrefDepth, false)
			if ok {
				tStr = leaf
			} else {
				tStr = u.Name.String()
			}
		}
		ts := r.owner(tStr)
		if files.IsSafeRelativeRefPath(tStr) && !ts.isExcludedRaw(tStr) {
			lockSet[tStr] = struct{}{}
			if u.New.Kind() == reference.UpdateDelete {
				if lRel, ok := looseRel(tStr); ok {
					if ancRel, obstructed := ts.hasNonDirAncestorBelow(relParent(lRel)); obstructed && files.IsSafeRelativeRefPath(ancRel) && !ts.isExcludedRaw(ancRel) {
						lockSet[ancRel] = struct{}{}
					}
				}
			}
		}
		if u.New.Kind() == reference.UpdateDelete && !ts.isExcludedRaw(tStr) {
			if _, inPacked := packedMap[tStr]; inPacked {
				needPacked = true
			}
		}
		if hasTracked && u.Log.IsSet() && u.New.Kind() != reference.UpdateUnchanged {
			symStr := trackedSymref.String()
			if tStr != symStr && (u.Name == trackedSymref || (hasTrackedTarget && tStr == trackedTarget)) {
				hs := r.owner(symStr)
				if files.IsSafeRelativeRefPath(symStr) && !hs.isExcludedRaw(symStr) {
					lockSet[symStr] = struct{}{}
				}
			}
		}
	}

	names := make([]string, 0, len(lockSet))
	for k := range lockSet {
		names = append(names, k)
	}
	slices.Sort(names)
	return names, needPacked, nil
}

func mapTargetToFirstUpdate(
	ctx context.Context,
	batch reference.Batch,
	snap map[string]reference.SnapshotEntry,
	v reference.Validator,
) (map[string]int, error) {
	eff := make(map[string]reference.SnapshotEntry, len(snap))
	for k, e := range snap {
		proj, err := reference.EffectiveSnapshotEntry(ctx, k, e, v)
		if err != nil {
			return nil, err
		}
		eff[k] = proj
	}
	out := make(map[string]int, len(batch.Updates))
	for i, u := range batch.Updates {
		tStr := u.Name.String()
		if !u.NoDeref {
			if leaf, ok := chaseSymrefLeaf(eff, tStr, batch.MaxSymrefDepth, false); ok {
				tStr = leaf
			}
		}
		if _, exists := out[tStr]; !exists {
			out[tStr] = i
		}
	}
	return out, nil
}

func chaseSymrefLeaf(eff map[string]reference.SnapshotEntry, start string, hopLimit int, requireSymStep bool) (string, bool) {
	leaf, _, _, steps, err := reference.ChaseSnapshot(eff, reference.RawName(start), hopLimit)
	if err != nil {
		return "", false
	}
	if requireSymStep && steps == 0 {
		return "", false
	}
	return leaf.String(), true
}

func (r *batchRouter) executeSetStep(
	ctx context.Context,
	batch reference.Batch,
	idx int,
	tName reference.Name,
	stepLogs []reflog.PlannedLogWrite,
	looseTimeout time.Duration,
	heldRefLocks map[string]hostLock,
	wasDeferred bool,
	initialSyncDirs map[hostDirKey]struct{},
	createdDirs *[]hostDirKey,
	appliedUpdates []reference.Update,
	laterSetSteps []int,
	planned reflog.PlannedBatch,
	logsByIdx map[int][]reflog.PlannedLogWrite,
) error {
	u := batch.Updates[idx]
	tStr := tName.String()
	ts := r.owner(tStr)
	lRel, ok := looseRel(tStr)
	if !ok {
		return &reference.BatchStorageFailureError{
			Path:    tStr,
			Update:  reference.CloneUpdatePtr(u),
			Index:   idx,
			Applied: slices.Clone(appliedUpdates),
			Cause:   os.ErrInvalid,
		}
	}
	lDisp := ts.displayPath(lRel)
	lgRel, _ := logRel(tStr)
	lgDisp := ts.displayPath(lgRel)

	deadline := time.Now().Add(looseTimeout)
	remainingWait := func() time.Duration {
		if looseTimeout == 0 {
			return 0
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			return 0
		}
		return rem
	}

	stepSync := make(map[hostDirKey]struct{})
	for d := range initialSyncDirs {
		stepSync[d] = struct{}{}
	}

	// Acquire <loose-path>.lock if it was deferred until earlier deletions ran.
	refLock := heldRefLocks[tStr]
	if refLock == nil {
		parentRel := relParent(lRel)
		if ancRel, obstructed := ts.hasNonDirAncestorBelow(parentRel); obstructed {
			if ts.isMemberPath(ancRel, false) && !ts.isExcludedRaw(ancRel) {
				return &reference.NameConflictError{
					Name:        tName,
					Conflicting: reference.RawName(ancRel),
					Update:      reference.CloneUpdatePtr(u),
					Index:       idx,
					Applied:     slices.Clone(appliedUpdates),
				}
			}
			ancDisp := ts.displayPath(ancRel)
			return &reference.BatchStorageFailureError{
				Path:    ancDisp,
				Update:  reference.CloneUpdatePtr(u),
				Index:   idx,
				Applied: slices.Clone(appliedUpdates),
				Cause:   fsio.NotDirError("mkdir", ancDisp),
			}
		}
		if mkErr := ts.ensureDirTrackingCreated(ctx, parentRel, stepSync, createdDirs); mkErr != nil {
			if ancRel, obstructed := ts.hasNonDirAncestorBelow(parentRel); obstructed && ts.isMemberPath(ancRel, false) && !ts.isExcludedRaw(ancRel) {
				return &reference.NameConflictError{
					Name:        tName,
					Conflicting: reference.RawName(ancRel),
					Update:      reference.CloneUpdatePtr(u),
					Index:       idx,
					Applied:     slices.Clone(appliedUpdates),
				}
			}
			return attachStepBatchErr(mkErr, u, idx, appliedUpdates, ts.displayPath(parentRel))
		}
		lLockDisp := ts.displayLockPath(lRel)
		lk, acqErr := ts.acquireLockRel(ctx, lRel, remainingWait())
		if acqErr != nil {
			return attachStepBatchErr(translateAcquireError(acqErr, lLockDisp, tName), u, idx, appliedUpdates, lLockDisp)
		}
		refLock = lk
		heldRefLocks[tStr] = lk
	}

	// Ensure any secondary TrackedSymref .lock is held if this step dual-logs.
	var secStore *Store
	var secName reference.Name
	var secStr, secLogRel, secLogDisp string
	hasSecondaryLog := false
	for _, lw := range stepLogs {
		if lw.Name != tName {
			secName = lw.Name
			secStr = secName.String()
			secStore = r.owner(secStr)
			secLogRel, _ = logRel(secStr)
			secLogDisp = secStore.displayPath(secLogRel)
			hasSecondaryLog = true
			if heldRefLocks[secStr] == nil && !secStore.isExcludedRaw(secStr) {
				secLooseRel, secOK := looseRel(secStr)
				if !secOK {
					return &reference.BatchStorageFailureError{
						Path:    secStr,
						Update:  reference.CloneUpdatePtr(u),
						Index:   idx,
						Applied: slices.Clone(appliedUpdates),
						Cause:   os.ErrInvalid,
					}
				}
				secParentRel := relParent(secLooseRel)
				if mkErr := secStore.ensureDirTrackingCreated(ctx, secParentRel, stepSync, createdDirs); mkErr != nil {
					return attachStepBatchErr(mkErr, u, idx, appliedUpdates, secStore.displayPath(secParentRel))
				}
				secLockDisp := secStore.displayLockPath(secLooseRel)
				lk, acqErr := secStore.acquireLockRel(ctx, secLooseRel, remainingWait())
				if acqErr != nil {
					return attachStepBatchErr(translateAcquireError(acqErr, secLockDisp, secName), u, idx, appliedUpdates, secLockDisp)
				}
				heldRefLocks[secStr] = lk
			}
			break
		}
	}

	// Recheck current value and conflicts under <loose-path>.lock.
	curEntry, curExists, hadPrevLoose, prevLooseBytes, rErr := ts.readCurrentAndRawUnderLock(ctx, tStr, lRel)
	if rErr != nil {
		return attachStepBatchErr(rErr, u, idx, appliedUpdates, lDisp)
	}
	if wasDeferred || !curExists || u.Old.Kind() == reference.ExpectAbsent {
		effCur := curEntry
		if curExists {
			var effErr error
			effCur, effErr = reference.EffectiveSnapshotEntry(ctx, tStr, curEntry, r.effValidator)
			if effErr != nil {
				return attachStepBatchErr(effErr, u, idx, appliedUpdates, lDisp)
			}
		}
		if expErr := r.recheckStepExpectation(ctx, tName, u, idx, batch.MaxSymrefDepth, effCur, curExists, appliedUpdates); expErr != nil {
			return expErr
		}
	}
	if !curExists {
		if confErr := r.recheckCreationConflictsUnderLock(ctx, ts, tName, u, idx, appliedUpdates); confErr != nil {
			return confErr
		}
	}

	// Capture prior log state before touching logs/<name>.
	hadPrevLog := false
	var prevLogBytes []byte
	if curExists && lgRel != "" && !ts.isExcludedRaw(tStr) {
		if lfi, exists, stErr := ts.shared.host.lstat(ctx, lgRel); stErr == nil && exists && lfi.isRegular() {
			b, rExists, readErr := ts.shared.host.readFile(ctx, lgRel)
			if readErr != nil {
				return &reference.BatchStorageFailureError{
					Path:    lgDisp,
					Update:  reference.CloneUpdatePtr(u),
					Index:   idx,
					Applied: slices.Clone(appliedUpdates),
					Cause:   readErr,
				}
			}
			if rExists {
				hadPrevLog = true
				prevLogBytes = b
			}
		}
	}
	hadPrevSecLog := false
	var prevSecLogBytes []byte
	if hasSecondaryLog && secLogRel != "" && !secStore.isExcludedRaw(secStr) {
		if lfi, exists, stErr := secStore.shared.host.lstat(ctx, secLogRel); stErr == nil && exists && lfi.isRegular() {
			b, rExists, readErr := secStore.shared.host.readFile(ctx, secLogRel)
			if readErr != nil {
				return &reference.BatchStorageFailureError{
					Path:    secLogDisp,
					Update:  reference.CloneUpdatePtr(u),
					Index:   idx,
					Applied: slices.Clone(appliedUpdates),
					Cause:   readErr,
				}
			}
			if rExists {
				hadPrevSecLog = true
				prevSecLogBytes = b
			}
		}
	}

	// Format textual loose payload ("<id>\n" or "ref: <target>\n", never symlink).
	payload, fErr := files.FormatLoose(ts.shared.format, u.New.Value())
	if fErr != nil {
		return fErr
	}

	// Preparation & atomic loose installation loop.
	backoff := time.Millisecond
	for {
		if err := ts.prepareLooseAndLogPathsBeforeInstall(
			ctx,
			tName,
			lRel,
			lgRel,
			curExists,
			u,
			idx,
			deadline,
			&backoff,
			stepSync,
			appliedUpdates,
		); err != nil {
			return err
		}

		// Stage loose file and attempt atomic rename to lRel while retaining refLock.
		renamed, wErr := ts.writeStagedAtomicNoDirSync(ctx, lRel, payload)
		if renamed && wErr == nil {
			stepSync[hostDirKey{host: ts.shared.host, relDir: relParent(lRel)}] = struct{}{}
			break
		}
		if renamed && wErr != nil {
			return attachStepBatchErr(wErr, u, idx, appliedUpdates, lDisp)
		}

		// Check if lRel was re-made as a directory concurrently.
		if lfi, exists, stErr := ts.shared.host.lstat(ctx, lRel); stErr == nil && exists && lfi.isDir() {
			if obsErr := ts.classifyDirectoryObstruction(ctx, tName, lRel, lgRel, u, idx, deadline, &backoff, true, appliedUpdates); obsErr != nil {
				return obsErr
			}
			continue
		}
		parentRel := relParent(lRel)
		if ancRel, obstructed := ts.hasNonDirAncestorBelow(parentRel); obstructed && ts.isMemberPath(ancRel, false) && !ts.isExcludedRaw(ancRel) {
			return &reference.NameConflictError{
				Name:        tName,
				Conflicting: reference.RawName(ancRel),
				Update:      reference.CloneUpdatePtr(u),
				Index:       idx,
				Applied:     slices.Clone(appliedUpdates),
			}
		}
		return attachStepBatchErr(wErr, u, idx, appliedUpdates, lDisp)
	}

	// Make loose value durable before installing history.
	if _, sErr := syncTrackedDirs(stepSync); sErr != nil {
		return &reference.BatchOutcomeUnknownError{
			Subject: tStr,
			Update:  reference.CloneUpdatePtr(u),
			Index:   idx,
			Applied: slices.Clone(appliedUpdates),
			Cause:   sErr,
		}
	}
	clear(stepSync)

	// Install required history entries after value change under retained locks;
	// on any failure, durably restore previous value and history.
	if len(stepLogs) > 0 {
		failPath, logErr := r.installStepLogsAfterValue(ctx, ts, tName, lgRel, prevLogBytes, hadPrevSecLog, prevSecLogBytes, stepLogs, stepSync)
		if logErr != nil {
			if restErr := restoreStepStateAcrossStores(
				ctx,
				ts,
				secStore,
				lRel,
				hadPrevLoose,
				prevLooseBytes,
				lgRel,
				hadPrevLog,
				prevLogBytes,
				hasSecondaryLog,
				secLogRel,
				hadPrevSecLog,
				prevSecLogBytes,
			); restErr != nil {
				return &reference.BatchOutcomeUnknownError{
					Subject: tStr,
					Update:  reference.CloneUpdatePtr(u),
					Index:   idx,
					Applied: slices.Clone(appliedUpdates),
					Cause:   restErr,
				}
			}
			if !errors.Is(logErr, reference.ErrStorageFailure) && !errors.Is(logErr, reference.ErrOutcomeUnknown) &&
				(errors.Is(logErr, context.Canceled) || errors.Is(logErr, context.DeadlineExceeded)) {
				return logErr
			}
			if failPath == "" {
				failPath = lgDisp
			}
			return &reference.BatchStorageFailureError{
				Path:    failPath,
				Update:  reference.CloneUpdatePtr(u),
				Index:   idx,
				Applied: slices.Clone(appliedUpdates),
				Cause:   logErr,
			}
		}
		if fDir, sErr := syncTrackedDirs(stepSync); sErr != nil {
			if restErr := restoreStepStateAcrossStores(
				ctx,
				ts,
				secStore,
				lRel,
				hadPrevLoose,
				prevLooseBytes,
				lgRel,
				hadPrevLog,
				prevLogBytes,
				hasSecondaryLog,
				secLogRel,
				hadPrevSecLog,
				prevSecLogBytes,
			); restErr != nil {
				return &reference.BatchOutcomeUnknownError{
					Subject: tStr,
					Update:  reference.CloneUpdatePtr(u),
					Index:   idx,
					Applied: slices.Clone(appliedUpdates),
					Cause:   restErr,
				}
			}
			return &reference.BatchStorageFailureError{
				Path:    fDir,
				Update:  reference.CloneUpdatePtr(u),
				Index:   idx,
				Applied: slices.Clone(appliedUpdates),
				Cause:   sErr,
			}
		}
	}

	// Release native lock(s) once this step's value and history are durable,
	// unless a later step in the batch writes to the same log.
	if !nameNeededInLaterSetSteps(tStr, laterSetSteps, planned, logsByIdx) {
		_ = refLock.Rollback()
		delete(heldRefLocks, tStr)
	}
	if hasSecondaryLog && heldRefLocks[secStr] != nil && !nameNeededInLaterSetSteps(secStr, laterSetSteps, planned, logsByIdx) {
		_ = heldRefLocks[secStr].Rollback()
		delete(heldRefLocks, secStr)
	}
	return nil
}

func attachStepBatchErr(
	err error,
	u reference.Update,
	idx int,
	applied []reference.Update,
	defaultPath string,
) error {
	if err == nil {
		return nil
	}
	var lh *reference.LockHeldError
	if errors.As(err, &lh) {
		cp := *lh
		if cp.Update == nil {
			cp.Update = reference.CloneUpdatePtr(u)
			cp.Index = idx
			if cp.Name.IsZero() {
				cp.Name = u.Name
			}
		}
		if len(applied) > 0 && len(cp.Applied) == 0 {
			cp.Applied = slices.Clone(applied)
		}
		return &cp
	}
	if errors.Is(err, reference.ErrOutcomeUnknown) {
		var bou *reference.BatchOutcomeUnknownError
		if errors.As(err, &bou) {
			return err
		}
		return &reference.BatchOutcomeUnknownError{
			Subject: defaultPath,
			Update:  reference.CloneUpdatePtr(u),
			Index:   idx,
			Applied: slices.Clone(applied),
			Cause:   err,
		}
	}
	if errors.Is(err, reference.ErrStorageFailure) {
		var bsf *reference.BatchStorageFailureError
		if errors.As(err, &bsf) {
			return err
		}
		path := defaultPath
		var rsf *reference.StorageFailureError
		if errors.As(err, &rsf) && rsf.Path != "" {
			path = rsf.Path
		}
		return &reference.BatchStorageFailureError{
			Path:    path,
			Update:  reference.CloneUpdatePtr(u),
			Index:   idx,
			Applied: slices.Clone(applied),
			Cause:   err,
		}
	}
	return err
}

func (s *Store) readCurrentAndRawUnderLock(
	ctx context.Context,
	rawName, lRel string,
) (cur reference.SnapshotEntry, exists, hadLoose bool, rawLoose []byte, err error) {
	if s.isExcludedRaw(rawName) {
		return reference.SnapshotEntry{}, false, false, nil, nil
	}
	lDisp := s.displayPath(lRel)
	lfi, stExists, stErr := s.shared.host.lstat(ctx, lRel)
	if stErr != nil {
		return reference.SnapshotEntry{}, false, false, nil, mapTreeErrorToReference(stErr, lDisp, "lstat-loose")
	}
	if stExists && !lfi.isDir() {
		if lfi.isRegular() {
			b, rExists, rErr := s.shared.host.readFile(ctx, lRel)
			if rErr != nil {
				return reference.SnapshotEntry{}, false, false, nil, mapTreeErrorToReference(rErr, lDisp, "read-loose")
			}
			if rExists {
				se, dErr := s.decodeLooseBytes(ctx, rawName, b)
				if dErr != nil {
					return reference.SnapshotEntry{}, false, false, nil, dErr
				}
				se, pErr := s.projectLooseEntry(ctx, rawName, se)
				if pErr != nil {
					return reference.SnapshotEntry{}, false, false, nil, pErr
				}
				return se, true, true, b, nil
			}
		} else {
			se, state, rErr := s.readLooseEntry(ctx, rawName)
			if rErr != nil {
				return reference.SnapshotEntry{}, false, false, nil, rErr
			}
			if state == loosePresent {
				raw := se.RawBytes
				if !se.Broken {
					if formatted, fErr := files.FormatLoose(s.shared.format, se.Value); fErr == nil {
						raw = formatted
					}
				}
				se, pErr := s.projectLooseEntry(ctx, rawName, se)
				if pErr != nil {
					return reference.SnapshotEntry{}, false, false, nil, pErr
				}
				return se, true, true, raw, nil
			}
		}
	}
	rec, ok, pErr := s.lookupPackedRef(ctx, rawName)
	if pErr != nil {
		return reference.SnapshotEntry{}, false, false, nil, pErr
	}
	if ok {
		se, sErr := s.packedSnapshotEntry(ctx, rec)
		if sErr != nil {
			return reference.SnapshotEntry{}, false, false, nil, sErr
		}
		return se, true, false, nil, nil
	}
	return reference.SnapshotEntry{}, false, false, nil, nil
}

// readCurrentAndRawExactCaseUnderLock behaves like readCurrentAndRawUnderLock,
// except it verifies exact bytewise on-disk casing before reading loose storage
// so case-insensitive filesystems do not alias a differently-cased loose sibling.
func (s *Store) readCurrentAndRawExactCaseUnderLock(
	ctx context.Context,
	rawName, lRel string,
) (cur reference.SnapshotEntry, exists, hadLoose bool, rawLoose []byte, err error) {
	if s.isExcludedRaw(rawName) {
		return reference.SnapshotEntry{}, false, false, nil, nil
	}
	exactLoose, exactErr := hasExactCasePath(ctx, s.shared.host, lRel)
	if exactErr != nil {
		return reference.SnapshotEntry{}, false, false, nil, mapTreeErrorToReference(exactErr, s.displayPath(lRel), "readdir-loose")
	}
	if exactLoose {
		return s.readCurrentAndRawUnderLock(ctx, rawName, lRel)
	}
	rec, ok, pErr := s.lookupPackedRef(ctx, rawName)
	if pErr != nil {
		return reference.SnapshotEntry{}, false, false, nil, pErr
	}
	if ok {
		se, sErr := s.packedSnapshotEntry(ctx, rec)
		if sErr != nil {
			return reference.SnapshotEntry{}, false, false, nil, sErr
		}
		return se, true, false, nil, nil
	}
	return reference.SnapshotEntry{}, false, false, nil, nil
}

func (r *batchRouter) recheckStepExpectation(
	ctx context.Context,
	tName reference.Name,
	u reference.Update,
	idx int,
	maxSymrefDepth int,
	effCur reference.SnapshotEntry,
	curExists bool,
	appliedUpdates []reference.Update,
) error {
	if u.NoDeref && u.Old.Kind() == reference.ExpectDirect && curExists && !effCur.Broken && effCur.Value.IsSymbolic() {
		if nr, ok := r.effValidator.(reference.NoDerefResolvedExpectationer); ok && nr.CompareResolvedOnNoDeref() {
			val := r.effValidator
			if val == nil {
				val = reference.AllowAllValidator()
			}
			res, rErr := reference.ResolveWithOptions(ctx, r, tName, reference.ResolveOptions{
				MaxSymrefDepth: maxSymrefDepth,
				Validator:      val,
			})
			if rErr != nil && !errors.Is(rErr, reference.ErrNotExist) {
				var ur *reference.UnresolvableError
				if errors.As(rErr, &ur) {
					ur.Update = reference.CloneUpdatePtr(u)
					ur.Index = idx
				}
				return attachStepBatchErr(rErr, u, idx, appliedUpdates, tName.String())
			}
			var gotID object.ID
			if rErr == nil && !res.Unborn {
				gotID = res.ID
			} else {
				gotID = reference.NullID(r.base.shared.format)
			}
			if gotID != u.Old.ID() {
				return &reference.WrongOldValueError{
					Name:     tName,
					Expected: u.Old,
					Found:    effCur.Value,
					Update:   reference.CloneUpdatePtr(u),
					Index:    idx,
				}
			}
			return nil
		}
	}
	err := reference.CheckExpectation(tName, u.Old, effCur, curExists, r.base.shared.format, &u, idx)
	if ae, ok := err.(*reference.AlreadyExistsError); ok {
		ae.Applied = slices.Clone(appliedUpdates)
	}
	return err
}

func (r *batchRouter) recheckCreationConflictsUnderLock(
	ctx context.Context,
	ts *Store,
	tName reference.Name,
	u reference.Update,
	idx int,
	appliedUpdates []reference.Update,
) error {
	if err := ts.recheckCreationConflictsUnderLock(ctx, tName, u, idx, appliedUpdates); err != nil {
		return err
	}
	if r.overlay == nil {
		return nil
	}
	tStr := tName.String()
	snap, _, sErr := r.snapshotForUpdate(ctx, nil)
	if sErr != nil {
		return attachStepBatchErr(sErr, u, idx, appliedUpdates, tStr)
	}
	delete(snap, tStr)
	if other, conflict := reference.FindPrefixConflictForName(snap, tStr); conflict {
		return &reference.NameConflictError{
			Name:        tName,
			Conflicting: reference.RawName(other),
			Update:      reference.CloneUpdatePtr(u),
			Index:       idx,
			Applied:     slices.Clone(appliedUpdates),
		}
	}
	if r.properties().CaseConflictsPossible {
		if other, conflict := reference.FindCaseConflictForName(snap, tStr); conflict {
			return &reference.CaseConflictError{
				Name:        tName,
				Conflicting: reference.RawName(other),
				Update:      reference.CloneUpdatePtr(u),
				Index:       idx,
				Applied:     slices.Clone(appliedUpdates),
			}
		}
	}
	return nil
}

func (s *Store) recheckCreationConflictsUnderLock(
	ctx context.Context,
	tName reference.Name,
	u reference.Update,
	idx int,
	appliedUpdates []reference.Update,
) error {
	tStr := tName.String()
	otherPacked, conflictPacked, err := s.findPackedPrefixConflict(ctx, tStr)
	if err != nil {
		return attachStepBatchErr(err, u, idx, appliedUpdates, s.displayPath("packed-refs"))
	}
	if conflictPacked {
		return &reference.NameConflictError{
			Name:        tName,
			Conflicting: reference.RawName(otherPacked),
			Update:      reference.CloneUpdatePtr(u),
			Index:       idx,
			Applied:     slices.Clone(appliedUpdates),
		}
	}
	if s.shared.caseInsensitive {
		snap, _, sErr := s.snapshotForUpdate(ctx, nil)
		if sErr != nil {
			return attachStepBatchErr(sErr, u, idx, appliedUpdates, tStr)
		}
		delete(snap, tStr)
		if other, conflict := reference.FindCaseConflictForName(snap, tStr); conflict {
			return &reference.CaseConflictError{
				Name:        tName,
				Conflicting: reference.RawName(other),
				Update:      reference.CloneUpdatePtr(u),
				Index:       idx,
				Applied:     slices.Clone(appliedUpdates),
			}
		}
	}
	// Check loose ancestor prefix conflicts.
	for i := 0; i < len(tStr); i++ {
		if tStr[i] == '/' {
			anc := tStr[:i]
			if !s.isMemberPath(anc, false) || s.isExcludedRaw(anc) {
				continue
			}
			if ancRel, ok := looseRel(anc); ok {
				if fi, exists, stErr := s.shared.host.lstat(ctx, ancRel); stErr == nil && exists && !fi.isDir() {
					return &reference.NameConflictError{
						Name:        tName,
						Conflicting: reference.RawName(anc),
						Update:      reference.CloneUpdatePtr(u),
						Index:       idx,
						Applied:     slices.Clone(appliedUpdates),
					}
				}
			}
		}
	}
	if s.peer != nil {
		peerSnap, _, pErr := s.peer.snapshotForUpdate(ctx, nil)
		if pErr != nil {
			return attachStepBatchErr(pErr, u, idx, appliedUpdates, tStr)
		}
		delete(peerSnap, tStr)
		if other, conflict := reference.FindPrefixConflictForName(peerSnap, tStr); conflict {
			return &reference.NameConflictError{
				Name:        tName,
				Conflicting: reference.RawName(other),
				Update:      reference.CloneUpdatePtr(u),
				Index:       idx,
				Applied:     slices.Clone(appliedUpdates),
			}
		}
		if s.shared.caseInsensitive || s.peer.shared.caseInsensitive {
			if other, conflict := reference.FindCaseConflictForName(peerSnap, tStr); conflict {
				return &reference.CaseConflictError{
					Name:        tName,
					Conflicting: reference.RawName(other),
					Update:      reference.CloneUpdatePtr(u),
					Index:       idx,
					Applied:     slices.Clone(appliedUpdates),
				}
			}
		}
	}
	return nil
}

// installStepLogsAfterValue writes the step's reflog entries after the loose
// value has been installed, handling post-installation leftover log directories
// without descendant locks.
func (r *batchRouter) installStepLogsAfterValue(
	ctx context.Context,
	ts *Store,
	tName reference.Name,
	tLogRel string,
	prevTargetLog []byte,
	hadPrevSecLog bool,
	prevSecLog []byte,
	stepLogs []reflog.PlannedLogWrite,
	stepSync map[hostDirKey]struct{},
) (failPath string, err error) {
	for _, lw := range stepLogs {
		if lw.Name == tName {
			lgRel := tLogRel
			if lgRel == "" {
				var ok bool
				lgRel, ok = logRel(lw.Name.String())
				if !ok {
					return lw.Name.String(), os.ErrInvalid
				}
			}
			lgDisp := ts.displayPath(lgRel)
			if obsPath, cErr := ts.clearLogPathForInstalledRef(lgRel, lw.Name.String(), stepSync); cErr != nil {
				return obsPath, cErr
			}
			line, fErr := reflog.FormatLogEntry(ts.shared.format, lw.Name, lw.Entry)
			if fErr != nil {
				return lgDisp, fErr
			}
			combined := make([]byte, 0, len(prevTargetLog)+len(line))
			combined = append(combined, prevTargetLog...)
			combined = append(combined, line...)
			if mkErr := ts.ensureLogParentDirs(lgRel, stepSync); mkErr != nil {
				return ts.displayPath(relParent(lgRel)), mkErr
			}
			if _, wErr := ts.writeStagedAtomicNoDirSync(ctx, lgRel, combined); wErr != nil {
				return lgDisp, wErr
			}
			stepSync[hostDirKey{host: ts.shared.host, relDir: relParent(lgRel)}] = struct{}{}
			continue
		}

		// Secondary log target (TrackedSymref).
		ls := r.owner(lw.Name.String())
		lgRel, ok := logRel(lw.Name.String())
		if !ok {
			return lw.Name.String(), os.ErrInvalid
		}
		lgDisp := ls.displayPath(lgRel)
		if obsPath, cErr := ls.clearLogPathForInstalledRef(lgRel, lw.Name.String(), stepSync); cErr != nil {
			return obsPath, cErr
		}
		var baseBytes []byte
		if hadPrevSecLog {
			baseBytes = prevSecLog
		} else if b, rExists, rErr := ls.shared.host.readFile(ctx, lgRel); rErr == nil {
			if rExists {
				baseBytes = b
			}
		} else {
			return lgDisp, rErr
		}
		line, fErr := reflog.FormatLogEntry(ls.shared.format, lw.Name, lw.Entry)
		if fErr != nil {
			return lgDisp, fErr
		}
		combined := make([]byte, 0, len(baseBytes)+len(line))
		combined = append(combined, baseBytes...)
		combined = append(combined, line...)
		if mkErr := ls.ensureLogParentDirs(lgRel, stepSync); mkErr != nil {
			return ls.displayPath(relParent(lgRel)), mkErr
		}
		if _, wErr := ls.writeStagedAtomicNoDirSync(ctx, lgRel, combined); wErr != nil {
			return lgDisp, wErr
		}
		stepSync[hostDirKey{host: ls.shared.host, relDir: relParent(lgRel)}] = struct{}{}
	}
	return "", nil
}

// restoreStepStateAcrossStores restores both the previous loose value and previous
// reflog bytes across target and HEAD stores and syncs all affected directories
// before reporting the update as unapplied.
func restoreStepStateAcrossStores(
	ctx context.Context,
	ts, hs *Store,
	lRel string,
	hadPrevLoose bool,
	prevLoose []byte,
	lgRel string,
	hadPrevLog bool,
	prevLog []byte,
	restoreHead bool,
	headLogRel string,
	hadPrevHeadLog bool,
	prevHeadLog []byte,
) error {
	if hs == nil {
		hs = ts
	}
	bg := context.WithoutCancel(ctx)
	restSync := make(map[hostDirKey]struct{})

	if hadPrevLoose {
		if mkErr := ts.ensureDirTracking(bg, relParent(lRel), restSync); mkErr != nil {
			return mkErr
		}
		if _, wErr := ts.writeStagedAtomicNoDirSync(bg, lRel, prevLoose); wErr != nil {
			return wErr
		}
		restSync[hostDirKey{host: ts.shared.host, relDir: relParent(lRel)}] = struct{}{}
	} else {
		if _, rmErr := ts.shared.host.removeFile(bg, lRel); rmErr != nil {
			return rmErr
		}
		restSync[hostDirKey{host: ts.shared.host, relDir: relParent(lRel)}] = struct{}{}
	}

	if lgRel != "" {
		if hadPrevLog {
			if mkErr := ts.ensureDirTracking(bg, relParent(lgRel), restSync); mkErr != nil {
				return mkErr
			}
			if _, wErr := ts.writeStagedAtomicNoDirSync(bg, lgRel, prevLog); wErr != nil {
				return wErr
			}
			restSync[hostDirKey{host: ts.shared.host, relDir: relParent(lgRel)}] = struct{}{}
		} else {
			if lfi, exists, stErr := ts.shared.host.lstat(bg, lgRel); stErr == nil && exists && !lfi.isDir() {
				if _, rmErr := ts.shared.host.removeFile(bg, lgRel); rmErr != nil {
					return rmErr
				}
				restSync[hostDirKey{host: ts.shared.host, relDir: relParent(lgRel)}] = struct{}{}
			}
		}
	}

	if restoreHead && headLogRel != "" {
		if hadPrevHeadLog {
			if mkErr := hs.ensureDirTracking(bg, relParent(headLogRel), restSync); mkErr != nil {
				return mkErr
			}
			if _, wErr := hs.writeStagedAtomicNoDirSync(bg, headLogRel, prevHeadLog); wErr != nil {
				return wErr
			}
			restSync[hostDirKey{host: hs.shared.host, relDir: relParent(headLogRel)}] = struct{}{}
		} else {
			if lfi, exists, stErr := hs.shared.host.lstat(bg, headLogRel); stErr == nil && exists && !lfi.isDir() {
				if _, rmErr := hs.shared.host.removeFile(bg, headLogRel); rmErr != nil {
					return rmErr
				}
				restSync[hostDirKey{host: hs.shared.host, relDir: relParent(headLogRel)}] = struct{}{}
			}
		}
	}

	if _, sErr := syncTrackedDirs(restSync); sErr != nil {
		return sErr
	}
	return nil
}
