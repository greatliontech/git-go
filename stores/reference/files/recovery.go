package reffiles

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"github.com/greatliontech/git-go/reference/reflog"
)

type parsedTransferTemp struct {
	format         object.Format
	copyRef        bool
	prefixConflict bool
	source         reference.Name
	destination    reference.Name
	sourceRoot     string
	destRoot       string
	tip            object.ID
	hadSourceLog   bool
	hasAdoptedAt   bool
	adoptedAtNanos int64
	capturedOldest []reflog.Entry
	capturedBytes  []byte
}

func encodeTransferTemp(t parsedTransferTemp) ([]byte, error) {
	logBytes, err := reflog.FormatLog(t.format, t.destination, t.capturedOldest)
	if err != nil {
		return nil, err
	}
	var adopted opt.Val[int64]
	if t.hasAdoptedAt {
		adopted = opt.Of(t.adoptedAtNanos)
	}
	return files.EncodeTransferTemp(files.TransferTempRecord{
		Format:          t.format,
		Copy:            t.copyRef,
		PrefixConflict:  t.prefixConflict,
		Source:          t.source,
		Destination:     t.destination,
		SourceRoot:      t.sourceRoot,
		DestinationRoot: t.destRoot,
		Tip:             t.tip,
		HadSourceLog:    t.hadSourceLog,
		AdoptedAtNanos:  adopted,
		LogPayload:      logBytes,
	})
}

func decodeTransferTemp(expectedFormat object.Format, location string, data []byte) (parsedTransferTemp, error) {
	rec, err := files.DecodeTransferTemp(expectedFormat, location, data)
	if err != nil {
		return parsedTransferTemp{}, err
	}
	entries, err := reflog.ParseLogOldestFirst(expectedFormat, location, rec.LogPayload)
	if err != nil {
		return parsedTransferTemp{}, err
	}
	srcRoot := rec.SourceRoot
	if srcRoot != "" && !strings.HasPrefix(srcRoot, "//tree-") {
		srcRoot = filepath.Clean(srcRoot)
	}
	dstRoot := rec.DestinationRoot
	if dstRoot != "" && !strings.HasPrefix(dstRoot, "//tree-") {
		dstRoot = filepath.Clean(dstRoot)
	}
	adoptedNanos, hasAdopted := rec.AdoptedAtNanos.Get()
	return parsedTransferTemp{
		format:         rec.Format,
		copyRef:        rec.Copy,
		prefixConflict: rec.PrefixConflict,
		source:         rec.Source,
		destination:    rec.Destination,
		sourceRoot:     srcRoot,
		destRoot:       dstRoot,
		tip:            rec.Tip,
		hadSourceLog:   rec.HadSourceLog,
		hasAdoptedAt:   hasAdopted,
		adoptedAtNanos: adoptedNanos,
		capturedOldest: entries,
		capturedBytes:  rec.LogPayload,
	}, nil
}

// ExtraRoots returns all non-null object IDs held in active transfer temporaries
// under logs/refs/.tmp-renamed-log* and in any unreferenced reflog files whose
// references do not currently exist.
func (s *Store) ExtraRoots(ctx context.Context) ([]object.ID, error) {
	if ctx == nil {
		panic("reffiles: nil context.Context in ExtraRoots is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	seen := make(map[object.ID]struct{})
	var roots []object.ID
	add := func(id object.ID) {
		if id.IsSet() && !id.IsNull() {
			if _, ok := seen[id]; !ok {
				seen[id] = struct{}{}
				roots = append(roots, id)
			}
		}
	}

	// 1. Scan logs/refs/.tmp-renamed-log* (and logs/.tmp-renamed-log* when a custom
	// reference literally named "refs" collided with logs/refs) without removing or
	// rewriting any file.
	for _, dirRel := range []string{"logs/refs", "logs"} {
		dirDisp := s.displayPath(dirRel)
		entries, exists, err := s.shared.host.readDir(ctx, dirRel)
		if err != nil {
			return nil, mapTreeErrorToReference(err, dirDisp, "readdir-logs-refs")
		}
		if !exists {
			continue
		}
		for _, de := range entries {
			if de.isDir() {
				continue
			}
			base := de.name
			if !files.IsTransferTempName(base) {
				continue
			}
			if err := checkContext(ctx); err != nil {
				return nil, err
			}
			fullRel := dirRel + "/" + base
			fullDisp := s.displayPath(fullRel)
			data, rExists, rErr := s.shared.host.readFile(ctx, fullRel)
			if rErr != nil {
				return nil, mapTreeErrorToReference(rErr, fullDisp, "read-transfer-temp")
			}
			if !rExists {
				continue
			}
			if bytes.HasPrefix(data, []byte(files.TransferTempMagic)) {
				parsed, pErr := decodeTransferTemp(s.shared.format, fullDisp, data)
				if pErr != nil {
					return nil, pErr
				}
				add(parsed.tip)
				for _, e := range parsed.capturedOldest {
					add(e.OldID)
					add(e.NewID)
				}
			} else {
				lines, pErr := reflog.ParseLogOldestFirst(s.shared.format, fullDisp, data)
				if pErr != nil {
					return nil, pErr
				}
				for _, e := range lines {
					add(e.OldID)
					add(e.NewID)
				}
			}
		}
	}

	// 2. Scan regular log files whose reference is currently absent (e.g. written by
	// AppendHistory on an unborn/absent reference).
	histNames, err := s.HistoryNames(ctx)
	if err != nil {
		return nil, err
	}
	for _, name := range histNames {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		refExists, exErr := s.refCurrentlyExists(ctx, name.String())
		if exErr != nil {
			return nil, exErr
		}
		if refExists {
			continue
		}
		lgRel, ok := logRel(name.String())
		if !ok {
			continue
		}
		data, rExists, rErr := s.shared.host.readFile(ctx, lgRel)
		if rErr != nil {
			return nil, mapTreeErrorToReference(rErr, s.displayPath(lgRel), "read-log")
		}
		if !rExists {
			continue
		}
		lines, pErr := reflog.ParseLogOldestFirst(s.shared.format, name.String(), data)
		if pErr != nil {
			return nil, pErr
		}
		for _, e := range lines {
			add(e.OldID)
			add(e.NewID)
		}
	}

	return roots, nil
}

func unwrapBatchStepErr(err error) error {
	var bsf *reference.BatchStorageFailureError
	if errors.As(err, &bsf) {
		if errors.Is(bsf.Cause, reference.ErrStorageFailure) {
			return bsf.Cause
		}
		return &reference.StorageFailureError{Path: bsf.Path, Op: "transfer-step", Err: bsf.Cause}
	}
	var bou *reference.BatchOutcomeUnknownError
	if errors.As(err, &bou) {
		if errors.Is(bou.Cause, reference.ErrOutcomeUnknown) {
			return bou.Cause
		}
		return &reference.OutcomeUnknownError{Subject: bou.Subject, Cause: bou.Cause}
	}
	var lh *reference.LockHeldError
	if errors.As(err, &lh) && lh.Update != nil {
		cp := *lh
		cp.Update = nil
		cp.Index = 0
		cp.Applied = nil
		return &cp
	}
	var nc *reference.NameConflictError
	if errors.As(err, &nc) && nc.Update != nil {
		cp := *nc
		cp.Update = nil
		cp.Index = 0
		cp.Applied = nil
		return &cp
	}
	var cc *reference.CaseConflictError
	if errors.As(err, &cc) && cc.Update != nil {
		cp := *cc
		cp.Update = nil
		cp.Index = 0
		cp.Applied = nil
		return &cp
	}
	return err
}

// cleanupTransferTemporariesAcross runs [Store.cleanupTransferTemporaries]
// across every distinct brick in stores ordered by host orderKey.
func cleanupTransferTemporariesAcross(
	ctx context.Context,
	stores []*Store,
	now time.Time,
	grace, looseTimeout, packedTimeout time.Duration,
) (TransferCleanupResult, error) {
	var unique []*Store
	seen := make(map[reference.StoreID]struct{}, len(stores))
	for _, st := range stores {
		if st == nil || st.shared == nil {
			continue
		}
		sid := st.StoreIdentity()
		if _, ok := seen[sid]; ok {
			continue
		}
		seen[sid] = struct{}{}
		unique = append(unique, st)
	}
	slices.SortFunc(unique, func(a, b *Store) int {
		return strings.Compare(a.shared.host.orderKey(), b.shared.host.orderKey())
	})
	var out TransferCleanupResult
	for _, st := range unique {
		part, err := st.cleanupTransferTemporaries(ctx, unique, now, grace, looseTimeout, packedTimeout)
		out = mergeTransferCleanup(out, part)
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

// cleanupTransferTemporaries examines retained transfer temporaries under
// whole-operation exclusion and each temporary's recorded reference locks.
func (s *Store) cleanupTransferTemporaries(
	ctx context.Context,
	participating []*Store,
	now time.Time,
	grace, looseTimeout, packedTimeout time.Duration,
) (TransferCleanupResult, error) {
	_ = packedTimeout
	var res TransferCleanupResult
	if len(participating) == 0 {
		participating = []*Store{s}
	}

	for _, tempDirRel := range []string{"logs/refs", "logs"} {
		entries, exists, err := s.shared.host.readDir(ctx, tempDirRel)
		if err != nil {
			return res, mapTreeErrorToReference(err, s.displayPath(tempDirRel), "readdir-transfer-temps")
		}
		if !exists {
			continue
		}

		var tempNames []string
		for _, de := range entries {
			if de.isDir() {
				continue
			}
			base := de.name
			if files.IsManagedTransferTempName(base) {
				tempNames = append(tempNames, base)
			}
		}
		if len(tempNames) == 0 {
			continue
		}
		slices.Sort(tempNames)

		for _, base := range tempNames {
			if err := checkCoordHolds(ctx, participating...); err != nil {
				return res, err
			}
			if err := checkContext(ctx); err != nil {
				return res, err
			}
			if stepErr := s.cleanupSingleTransferTemp(ctx, participating, tempDirRel, base, now, grace, looseTimeout, &res); stepErr != nil {
				return res, stepErr
			}
		}
	}
	return res, nil
}

func (s *Store) cleanupSingleTransferTemp(
	ctx context.Context,
	participating []*Store,
	logsRefsRel, base string,
	now time.Time,
	grace, looseTimeout time.Duration,
	res *TransferCleanupResult,
) error {
	fullTempRel := logsRefsRel + "/" + base
	fullTempDisp := s.displayPath(fullTempRel)
	rawBytes, rExists, rErr := s.shared.host.readFile(ctx, fullTempRel)
	if rErr != nil {
		return mapTreeErrorToReference(rErr, fullTempDisp, "read-transfer-temp")
	}
	if !rExists {
		return nil
	}
	tmp, decErr := decodeTransferTemp(s.shared.format, fullTempDisp, rawBytes)
	if decErr != nil {
		return decErr
	}

	srcStr := tmp.source.String()
	dstStr := tmp.destination.String()
	var srcOwner, dstOwner *Store
	if tmp.sourceRoot != "" || tmp.destRoot != "" {
		for _, st := range participating {
			if st == nil {
				continue
			}
			ep := st.transferEndpointKey()
			if srcOwner == nil && ep != "" && ep == tmp.sourceRoot {
				srcOwner = st
			}
			if dstOwner == nil && ep != "" && ep == tmp.destRoot {
				dstOwner = st
			}
		}
		if srcOwner == nil || dstOwner == nil || srcOwner.isExcludedRaw(srcStr) || dstOwner.isExcludedRaw(dstStr) {
			res.RetainedTemporaries = append(res.RetainedTemporaries, base)
			return nil
		}
	} else {
		srcOwner = s
		if s.isExcludedRaw(srcStr) {
			if s.peer == nil || s.peer.isExcludedRaw(srcStr) {
				res.RetainedTemporaries = append(res.RetainedTemporaries, base)
				return nil
			}
			srcOwner = s.peer
		}
		dstOwner = s
		if s.isExcludedRaw(dstStr) {
			if s.peer == nil || s.peer.isExcludedRaw(dstStr) {
				res.RetainedTemporaries = append(res.RetainedTemporaries, base)
				return nil
			}
			dstOwner = s.peer
		}
	}
	if !srcOwner.samePhysicalStore(dstOwner) && (srcOwner.peer == nil || dstOwner.peer == nil) {
		srcOwner, dstOwner = BindPeerPair(srcOwner, dstOwner)
	}
	srcLooseRel, ok1 := looseRel(srcStr)
	srcLogRel, ok2 := logRel(srcStr)
	dstLooseRel, ok3 := looseRel(dstStr)
	dstLogRel, ok4 := logRel(dstStr)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		res.RetainedTemporaries = append(res.RetainedTemporaries, base)
		return nil
	}

	// Acquire recorded reference locks in deterministic lexicographical (Name, orderKey)
	// order, deferring destination locking on same-store case-conflicting renames so
	// case-insensitive filesystems do not self-deadlock on case-aliased .lock paths.
	fsCaseConflict := isSameStoreCaseConflictRename(tmp.copyRef, srcOwner, dstOwner, srcStr, dstStr)
	lockOrder := []transferLockTarget{
		{store: srcOwner, name: srcStr},
	}
	if !fsCaseConflict && !(srcOwner.samePhysicalStore(dstOwner) && srcStr == dstStr) {
		lockOrder = append(lockOrder, transferLockTarget{store: dstOwner, name: dstStr})
	}
	slices.SortFunc(lockOrder, func(a, b transferLockTarget) int {
		if c := strings.Compare(a.name, b.name); c != 0 {
			return c
		}
		return strings.Compare(a.store.shared.host.orderKey(), b.store.shared.host.orderKey())
	})
	var acquired []hostLock
	srcLockIdx := -1
	var srcLock, dstLock hostLock
	createdLockSync := make(map[hostDirKey]struct{})
	var createdLockDirList []hostDirKey
	rollbackAcquired := func() {
		for i, lk := range acquired {
			if lk != nil {
				_ = lk.Rollback()
				acquired[i] = nil
			}
		}
		acquired = nil
		srcLock = nil
		dstLock = nil
		srcLockIdx = -1
	}
	finishSuccess := func() error {
		rollbackAcquired()
		_ = removeEmptyCreatedDirs(createdLockDirList, createdLockSync)
		createdLockDirList = nil
		srcOwner.pruneEmptyLooseDirs(relParent(srcLooseRel), createdLockSync)
		dstOwner.pruneEmptyLooseDirs(relParent(dstLooseRel), createdLockSync)
		if fDir, sErr := syncTrackedDirs(createdLockSync); sErr != nil {
			return &reference.OutcomeUnknownError{Subject: fDir, Cause: sErr}
		}
		clear(createdLockSync)
		return nil
	}
	releaseAll := func() {
		if len(acquired) == 0 && len(createdLockDirList) == 0 && len(createdLockSync) == 0 {
			return
		}
		rollbackAcquired()
		_ = removeEmptyCreatedDirs(createdLockDirList, createdLockSync)
		createdLockDirList = nil
		srcOwner.pruneEmptyLooseDirs(relParent(srcLooseRel), createdLockSync)
		dstOwner.pruneEmptyLooseDirs(relParent(dstLooseRel), createdLockSync)
		_, _ = syncTrackedDirs(createdLockSync)
		clear(createdLockSync)
	}
	defer releaseAll()

	for _, lt := range lockOrder {
		lpRel, _ := looseRel(lt.name)
		parentRel := relParent(lpRel)
		if _, obstructed := lt.store.hasNonDirAncestorBelow(parentRel); obstructed {
			continue
		}
		if mkErr := lt.store.ensureDirTrackingCreated(ctx, parentRel, createdLockSync, &createdLockDirList); mkErr != nil {
			res.RetainedTemporaries = append(res.RetainedTemporaries, base)
			return mkErr
		}
		lk, acqErr := lt.store.acquireLockRel(ctx, lpRel, looseTimeout)
		if acqErr != nil {
			res.RetainedTemporaries = append(res.RetainedTemporaries, base)
			return translateAcquireError(acqErr, lt.store.displayLockPath(lpRel), reference.RawName(lt.name))
		}
		acquired = append(acquired, lk)
		if lt.store == srcOwner && lt.name == srcStr {
			srcLockIdx = len(acquired) - 1
			srcLock = lk
		}
		if lt.store == dstOwner && lt.name == dstStr {
			dstLock = lk
		}
	}

	var srcCur reference.SnapshotEntry
	var srcExists bool
	var err error
	if srcOwner.shared.caseInsensitive {
		srcCur, srcExists, _, _, err = srcOwner.readCurrentAndRawExactCaseUnderLock(ctx, srcStr, srcLooseRel)
	} else {
		srcCur, srcExists, _, _, err = srcOwner.readCurrentAndRawUnderLock(ctx, srcStr, srcLooseRel)
	}
	if err != nil {
		res.RetainedTemporaries = append(res.RetainedTemporaries, base)
		return err
	}
	if srcExists {
		var effErr error
		srcCur, effErr = reference.EffectiveSnapshotEntry(ctx, srcStr, srcCur, srcOwner.readValidator())
		if effErr != nil {
			res.RetainedTemporaries = append(res.RetainedTemporaries, base)
			return effErr
		}
	}
	srcProtectsRef := srcExists && !srcCur.Broken && !srcCur.ExcludedFromEach
	srcHistListed, hErr := srcOwner.isListedHistoryName(ctx, srcStr)
	if hErr != nil {
		res.RetainedTemporaries = append(res.RetainedTemporaries, base)
		return hErr
	}

	var srcOldest []reflog.Entry
	if srcProtectsRef && srcHistListed {
		checkSrcLog := true
		if srcOwner.shared.caseInsensitive {
			var exactErr error
			checkSrcLog, exactErr = hasExactCasePath(ctx, srcOwner.shared.host, srcLogRel)
			if exactErr != nil {
				res.RetainedTemporaries = append(res.RetainedTemporaries, base)
				return mapTreeErrorToReference(exactErr, srcOwner.displayPath(srcLogRel), "readdir-source-log")
			}
		}
		if checkSrcLog {
			if b, lExists, lErr := srcOwner.shared.host.readFile(ctx, srcLogRel); lErr == nil {
				if lExists {
					parsed, pErr := reflog.ParseLogOldestFirst(srcOwner.shared.format, srcStr, b)
					if pErr != nil {
						res.RetainedTemporaries = append(res.RetainedTemporaries, base)
						return pErr
					}
					srcOldest = parsed
				}
			} else {
				res.RetainedTemporaries = append(res.RetainedTemporaries, base)
				return mapTreeErrorToReference(lErr, srcOwner.displayPath(srcLogRel), "read-source-log")
			}
		}
	}

	dstLogDisp := dstOwner.displayPath(dstLogRel)
	var (
		dstCur           reference.SnapshotEntry
		dstExists        bool
		dstProtectsRef   bool
		dstHistListed    bool
		dstLogFileExists bool
		dstLogBytes      []byte
		dstOldest        []reflog.Entry
	)
	readDstState := func() error {
		dstCur = reference.SnapshotEntry{}
		dstExists = false
		dstProtectsRef = false
		dstHistListed = false
		dstLogFileExists = false
		dstLogBytes = nil
		dstOldest = nil

		var dErr error
		if dstOwner.shared.caseInsensitive {
			dstCur, dstExists, _, _, dErr = dstOwner.readCurrentAndRawExactCaseUnderLock(ctx, dstStr, dstLooseRel)
		} else {
			dstCur, dstExists, _, _, dErr = dstOwner.readCurrentAndRawUnderLock(ctx, dstStr, dstLooseRel)
		}
		if dErr != nil {
			return dErr
		}
		if dstExists {
			var effErr error
			dstCur, effErr = reference.EffectiveSnapshotEntry(ctx, dstStr, dstCur, dstOwner.readValidator())
			if effErr != nil {
				return effErr
			}
		}
		dstProtectsRef = dstExists && !dstCur.Broken && !dstCur.ExcludedFromEach
		var hlErr error
		dstHistListed, hlErr = dstOwner.isListedHistoryName(ctx, dstStr)
		if hlErr != nil {
			return hlErr
		}
		if !dstOwner.isExcludedRaw(dstStr) {
			checkDstLog := true
			if dstOwner.shared.caseInsensitive {
				var exactErr error
				checkDstLog, exactErr = hasExactCasePath(ctx, dstOwner.shared.host, dstLogRel)
				if exactErr != nil {
					return mapTreeErrorToReference(exactErr, dstLogDisp, "readdir-dest-log")
				}
			}
			if checkDstLog {
				if lfi, exists, stErr := dstOwner.shared.host.lstat(ctx, dstLogRel); stErr == nil && exists && lfi.isRegular() {
					b, lExists, lErr := dstOwner.shared.host.readFile(ctx, dstLogRel)
					if lErr != nil {
						return mapTreeErrorToReference(lErr, dstLogDisp, "read-dest-log")
					}
					if lExists {
						parsed, pErr := reflog.ParseLogOldestFirst(dstOwner.shared.format, dstStr, b)
						if pErr != nil {
							return pErr
						}
						dstLogFileExists = true
						dstLogBytes = b
						if dstProtectsRef && dstHistListed {
							dstOldest = parsed
						}
					}
				}
			}
		}
		return nil
	}
	if dErr := readDstState(); dErr != nil {
		res.RetainedTemporaries = append(res.RetainedTemporaries, base)
		return dErr
	}

	removeThisTemp := func() error {
		if tmp.prefixConflict || fsCaseConflict {
			nativeRel := logsRefsRel + "/" + files.NativeTransferTempName
			if nb, nExists, nrErr := s.shared.host.readFile(ctx, nativeRel); nrErr == nil && nExists && bytes.Equal(nb, tmp.capturedBytes) {
				_, _ = s.shared.host.removeFile(ctx, nativeRel)
			}
		}
		return s.removeTempFileDurably(ctx, fullTempRel, logsRefsRel)
	}

	// 1. Both recorded names absent after a prefix- or case-conflicting rename ->
	// roll forward captured history before protected tip.
	if (tmp.prefixConflict || fsCaseConflict) && !tmp.copyRef && !srcExists && !dstExists {
		dstOwnerVal := dstOwner.mutationValidator()
		if vErr := dstOwnerVal.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpUpdateOperand,
			OriginalName: tmp.destination,
			TargetName:   tmp.destination,
			Old:          reference.ExpectNoRef(),
			New:          reference.SetDirect(tmp.tip),
			NoDeref:      true,
		}); vErr != nil {
			res.RetainedTemporaries = append(res.RetainedTemporaries, base)
			return vErr
		}
		if vErr := dstOwnerVal.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpUpdateTarget,
			OriginalName: tmp.destination,
			TargetName:   tmp.destination,
			Old:          reference.ExpectNoRef(),
			New:          reference.SetDirect(tmp.tip),
			NoDeref:      true,
		}); vErr != nil {
			res.RetainedTemporaries = append(res.RetainedTemporaries, base)
			return vErr
		}
		if tmp.hadSourceLog || len(tmp.capturedOldest) > 0 {
			if vErr := reference.ValidateName(ctx, reference.ValidateOpHistory, tmp.destination, dstOwnerVal); vErr != nil {
				res.RetainedTemporaries = append(res.RetainedTemporaries, base)
				return vErr
			}
		}

		rfSync := make(map[hostDirKey]struct{}, len(createdLockSync)+4)
		for d := range createdLockSync {
			rfSync[d] = struct{}{}
		}
		clear(createdLockSync)
		if srcOwner.samePhysicalStore(dstOwner) && (strings.HasPrefix(srcStr, dstStr+"/") || fsCaseConflict) {
			if srcLock != nil {
				_ = srcLock.Rollback()
				if srcLockIdx >= 0 && srcLockIdx < len(acquired) {
					acquired[srcLockIdx] = nil
				}
				srcLock = nil
			}
			createdLockDirList = removeEmptyCreatedDirs(createdLockDirList, rfSync)
			if fsCaseConflict {
				pruneCaseConflictingSourceDirs(ctx, srcOwner, srcLooseRel, dstLooseRel, srcLogRel, dstLogRel, rfSync)
			} else {
				srcOwner.pruneEmptyLooseDirs(relParent(srcLooseRel), rfSync)
				srcOwner.pruneEmptyLogDirs(relParent(srcLogRel), rfSync)
			}
			if fDir, sErr := syncTrackedDirs(rfSync); sErr != nil {
				res.RetainedTemporaries = append(res.RetainedTemporaries, base)
				return &reference.OutcomeUnknownError{Subject: fDir, Cause: sErr}
			}
			clear(rfSync)
		}

		deadline := time.Now().Add(looseTimeout)
		backoff := time.Millisecond
		uDummy := reference.Update{Name: tmp.destination, Old: reference.ExpectNoRef(), New: reference.SetDirect(tmp.tip), NoDeref: true}
		// Acquire dstLock before checking conflicts or mutating destination paths.
		if dstLock == nil {
			dstParentRel := relParent(dstLooseRel)
			if ancRel, obstructed := dstOwner.hasNonDirAncestorBelow(dstParentRel); obstructed {
				if dstOwner.shared.caseInsensitive {
					exactAnc, exactErr := hasExactCasePath(ctx, dstOwner.shared.host, ancRel)
					if exactErr != nil {
						res.RetainedTemporaries = append(res.RetainedTemporaries, base)
						return mapTreeErrorToReference(exactErr, dstOwner.displayPath(ancRel), "readdir-ancestor")
					}
					if !exactAnc {
						if confErr := dstOwner.recheckCreationConflictsUnderLock(ctx, tmp.destination, uDummy, 0, nil); confErr != nil {
							res.RetainedTemporaries = append(res.RetainedTemporaries, base)
							return unwrapBatchStepErr(confErr)
						}
						res.RetainedTemporaries = append(res.RetainedTemporaries, base)
						lpDisp := dstOwner.displayPath(dstLooseRel)
						return &reference.StorageFailureError{Path: lpDisp, Op: "mkdir", Err: fsio.NotDirError("mkdir", lpDisp)}
					}
				}
				res.RetainedTemporaries = append(res.RetainedTemporaries, base)
				if dstOwner.isMemberPath(ancRel, false) && !dstOwner.isExcludedRaw(ancRel) {
					return &reference.NameConflictError{
						Name:        tmp.destination,
						Conflicting: reference.RawName(ancRel),
					}
				}
				lpDisp := dstOwner.displayPath(dstLooseRel)
				return &reference.StorageFailureError{Path: lpDisp, Op: "mkdir", Err: fsio.NotDirError("mkdir", lpDisp)}
			}
			if mkErr := dstOwner.ensureDirTrackingCreated(ctx, dstParentRel, rfSync, &createdLockDirList); mkErr != nil {
				res.RetainedTemporaries = append(res.RetainedTemporaries, base)
				return mkErr
			}
			lk, acqErr := dstOwner.acquireLockRel(ctx, dstLooseRel, max(time.Until(deadline), 0))
			if acqErr != nil {
				res.RetainedTemporaries = append(res.RetainedTemporaries, base)
				return translateAcquireError(acqErr, dstOwner.displayLockPath(dstLooseRel), tmp.destination)
			}
			acquired = append(acquired, lk)
			dstLock = lk

			// Re-read destination under dstLock before rolling forward so a concurrent
			// writer that created dst in the unlocked window is never clobbered.
			if dErr := readDstState(); dErr != nil {
				res.RetainedTemporaries = append(res.RetainedTemporaries, base)
				return dErr
			}
			if dstExists {
				for d := range rfSync {
					createdLockSync[d] = struct{}{}
				}
				clear(rfSync)
				res.RetainedTemporaries = append(res.RetainedTemporaries, base)
				return finishSuccess()
			}
		}

		if confErr := dstOwner.recheckCreationConflictsUnderLock(ctx, tmp.destination, uDummy, 0, nil); confErr != nil {
			res.RetainedTemporaries = append(res.RetainedTemporaries, base)
			return unwrapBatchStepErr(confErr)
		}

		// After lock acquisition and conflict checks (preserving ErrLockHeld and
		// ErrCaseConflict precedence), refuse roll-forward rather than silently
		// installing into an old-cased directory obstructed by a leftover reflog
		// or non-member file.
		if fsCaseConflict {
			var allowedLoose []string
			foldAllowedLoose := false
			if dstLock != nil {
				dstParentRel := relParent(dstLooseRel)
				dstParentExact, pErr := hasExactCasePath(ctx, dstOwner.shared.host, dstParentRel)
				if pErr != nil {
					res.RetainedTemporaries = append(res.RetainedTemporaries, base)
					return mapTreeErrorToReference(pErr, dstOwner.displayPath(dstParentRel), "readdir-case-dir")
				}
				if !dstParentExact {
					// On a case-insensitive filesystem, dstLock landed inside the
					// pre-existing old-cased directory; allow our own lock & companion
					// sidecar so the real obstructing entry is reported.
					foldAllowedLoose = true
					lockRel := dstLooseRel + ".lock"
					allowedLoose = append(allowedLoose, lockRel)
					if dstOwner.shared.openOpts.CompanionPID > 0 {
						if compRel, ok := lockfile.CompanionLockPath(lockRel); ok {
							allowedLoose = append(allowedLoose, compRel)
						}
					}
				}
			}
			if obsErr := checkCaseChangingDirsUnobstructed(
				ctx, srcOwner, srcLooseRel, dstLooseRel, srcLogRel, dstLogRel,
				tmp.hadSourceLog || len(tmp.capturedOldest) > 0, foldAllowedLoose, allowedLoose, nil,
			); obsErr != nil {
				res.RetainedTemporaries = append(res.RetainedTemporaries, base)
				return obsErr
			}
		}

		preserveExistingCopy := dstLogFileExists && bytes.Equal(dstLogBytes, tmp.capturedBytes)
		if prepErr := dstOwner.prepareLooseAndLogPathsBeforeInstall(ctx, tmp.destination, dstLooseRel, dstLogRel, preserveExistingCopy, uDummy, 0, deadline, &backoff, rfSync, nil); prepErr != nil {
			res.RetainedTemporaries = append(res.RetainedTemporaries, base)
			return unwrapBatchStepErr(prepErr)
		}

		if tmp.hadSourceLog || len(tmp.capturedOldest) > 0 {
			if !preserveExistingCopy {
				if mkErr := dstOwner.ensureLogParentDirs(dstLogRel, rfSync); mkErr != nil {
					res.RetainedTemporaries = append(res.RetainedTemporaries, base)
					return mkErr
				}
				if _, wErr := dstOwner.writeStagedAtomicNoDirSync(ctx, dstLogRel, tmp.capturedBytes); wErr != nil {
					res.RetainedTemporaries = append(res.RetainedTemporaries, base)
					return wErr
				}
			}
			rfSync[hostDirKey{host: dstOwner.shared.host, relDir: relParent(dstLogRel)}] = struct{}{}
			if fDir, sErr := syncTrackedDirs(rfSync); sErr != nil {
				res.RetainedTemporaries = append(res.RetainedTemporaries, base)
				return &reference.OutcomeUnknownError{Subject: fDir, Cause: sErr}
			}
			clear(rfSync)
			res.RestoredHistories = append(res.RestoredHistories, tmp.destination)
		}

		payload, fErr := files.FormatLoose(dstOwner.shared.format, reference.MustDirect(tmp.tip))
		if fErr != nil {
			res.RetainedTemporaries = append(res.RetainedTemporaries, base)
			return fErr
		}
		if _, wErr := dstOwner.writeStagedAtomicNoDirSync(ctx, dstLooseRel, payload); wErr != nil {
			res.RetainedTemporaries = append(res.RetainedTemporaries, base)
			return wErr
		}
		rfSync[hostDirKey{host: dstOwner.shared.host, relDir: relParent(dstLooseRel)}] = struct{}{}
		if fDir, sErr := syncTrackedDirs(rfSync); sErr != nil {
			res.RetainedTemporaries = append(res.RetainedTemporaries, base)
			return &reference.OutcomeUnknownError{Subject: fDir, Cause: sErr}
		}
		clear(rfSync)
		res.InstalledValues = append(res.InstalledValues, tmp.destination)

		dstNowProtectsRef, dstNowProtectsHist, pErr := dstOwner.protectsInstalledRefAndHistory(ctx, dstStr, tmp.tip)
		if pErr != nil {
			res.RetainedTemporaries = append(res.RetainedTemporaries, base)
			return pErr
		}
		if len(tmp.capturedOldest) > 0 && !dstNowProtectsHist {
			res.RetainedTemporaries = append(res.RetainedTemporaries, base)
			return finishSuccess()
		}
		if dstNowProtectsRef {
			if rmErr := removeThisTemp(); rmErr != nil {
				return rmErr
			}
			res.RemovedTemporaries = append(res.RemovedTemporaries, base)
			return finishSuccess()
		}
	} else {
		ensureDstLock := func() (bool, error) {
			if dstLock != nil {
				return false, nil
			}
			releasedSrc := false
			if fsCaseConflict && srcLock != nil && !srcExists {
				_ = srcLock.Rollback()
				if srcLockIdx >= 0 && srcLockIdx < len(acquired) {
					acquired[srcLockIdx] = nil
				}
				srcLock = nil
				releasedSrc = true
			}
			if fsCaseConflict && srcLock != nil && strings.EqualFold(srcLooseRel, dstLooseRel) {
				aliased, aErr := lockAliasesHeldLock(ctx, dstOwner.shared.host, srcLooseRel, dstLooseRel)
				if aErr != nil {
					return false, mapTreeErrorToReference(aErr, dstOwner.displayLockPath(dstLooseRel), "lstat-dest-lock")
				}
				if aliased {
					// On a case-insensitive filesystem, srcLock already holds the
					// case-aliased lock file for dstLooseRel.
					return false, nil
				}
			}
			parentRel := relParent(dstLooseRel)
			if _, obstructed := dstOwner.hasNonDirAncestorBelow(parentRel); obstructed {
				return releasedSrc, nil
			}
			if mkErr := dstOwner.ensureDirTrackingCreated(ctx, parentRel, createdLockSync, &createdLockDirList); mkErr != nil {
				return releasedSrc, mkErr
			}
			lk, acqErr := dstOwner.acquireLockRel(ctx, dstLooseRel, looseTimeout)
			if acqErr != nil {
				return releasedSrc, translateAcquireError(acqErr, dstOwner.displayLockPath(dstLooseRel), tmp.destination)
			}
			acquired = append(acquired, lk)
			dstLock = lk
			return true, nil
		}

		inSource := srcProtectsRef && srcHistListed && hasOldestFirstSubsequence(srcOldest, tmp.capturedOldest)
		inDest := dstProtectsRef && dstHistListed && hasOldestFirstSubsequence(dstOldest, tmp.capturedOldest)

		if !dstExists && dstLogFileExists && bytes.Equal(dstLogBytes, tmp.capturedBytes) {
			if !inSource && len(tmp.capturedOldest) > 0 {
				res.RetainedTemporaries = append(res.RetainedTemporaries, base)
				return finishSuccess()
			}
			acquiredNew, lkErr := ensureDstLock()
			if lkErr != nil {
				res.RetainedTemporaries = append(res.RetainedTemporaries, base)
				return lkErr
			}
			if acquiredNew {
				if dErr := readDstState(); dErr != nil {
					res.RetainedTemporaries = append(res.RetainedTemporaries, base)
					return dErr
				}
				inDest = dstProtectsRef && dstHistListed && hasOldestFirstSubsequence(dstOldest, tmp.capturedOldest)
			}
			if !dstExists && dstLogFileExists && bytes.Equal(dstLogBytes, tmp.capturedBytes) {
				if !inSource && len(tmp.capturedOldest) > 0 {
					res.RetainedTemporaries = append(res.RetainedTemporaries, base)
					return finishSuccess()
				}
				if _, rmErr := dstOwner.shared.host.removeFile(ctx, dstLogRel); rmErr != nil {
					res.RetainedTemporaries = append(res.RetainedTemporaries, base)
					return mapTreeErrorToReference(rmErr, dstLogDisp, "unlink-orphan-log")
				}
				unlinkSync := make(map[hostDirKey]struct{}, len(createdLockSync)+1)
				for d := range createdLockSync {
					unlinkSync[d] = struct{}{}
				}
				clear(createdLockSync)
				unlinkSync[hostDirKey{host: dstOwner.shared.host, relDir: relParent(dstLogRel)}] = struct{}{}
				if fDir, sErr := syncTrackedDirs(unlinkSync); sErr != nil {
					return &reference.OutcomeUnknownError{Subject: fDir, Cause: sErr}
				}
				dstLogFileExists = false
				dstLogBytes = nil
			}
		}

		removeSafe := len(tmp.capturedOldest) == 0 || inSource || inDest
		if !removeSafe {
			if dstProtectsRef && dstHistListed && dstCur.Value.IsDirect() && dstCur.Value.TargetID() == tmp.tip {
				acquiredNew, lkErr := ensureDstLock()
				if lkErr != nil {
					res.RetainedTemporaries = append(res.RetainedTemporaries, base)
					return lkErr
				}
				if acquiredNew {
					if dErr := readDstState(); dErr != nil {
						res.RetainedTemporaries = append(res.RetainedTemporaries, base)
						return dErr
					}
					inDest = dstProtectsRef && dstHistListed && hasOldestFirstSubsequence(dstOldest, tmp.capturedOldest)
					if inDest {
						removeSafe = true
					}
				}
				if !removeSafe {
					if !(dstProtectsRef && dstHistListed && dstCur.Value.IsDirect() && dstCur.Value.TargetID() == tmp.tip) {
						res.RetainedTemporaries = append(res.RetainedTemporaries, base)
						return finishSuccess()
					}
					combinedOldest := make([]reflog.Entry, 0, len(tmp.capturedOldest)+len(dstOldest))
					combinedOldest = append(combinedOldest, tmp.capturedOldest...)
					combinedOldest = append(combinedOldest, dstOldest...)
					encoded, encErr := reflog.FormatLog(dstOwner.shared.format, tmp.destination, combinedOldest)
					if encErr != nil {
						res.RetainedTemporaries = append(res.RetainedTemporaries, base)
						return encErr
					}
					restSync := make(map[hostDirKey]struct{}, len(createdLockSync)+2)
					for d := range createdLockSync {
						restSync[d] = struct{}{}
					}
					clear(createdLockSync)
					if mkErr := dstOwner.ensureLogParentDirs(dstLogRel, restSync); mkErr != nil {
						res.RetainedTemporaries = append(res.RetainedTemporaries, base)
						return mkErr
					}
					if _, wErr := dstOwner.writeStagedAtomicNoDirSync(ctx, dstLogRel, encoded); wErr != nil {
						res.RetainedTemporaries = append(res.RetainedTemporaries, base)
						return wErr
					}
					restSync[hostDirKey{host: dstOwner.shared.host, relDir: relParent(dstLogRel)}] = struct{}{}
					if fDir, sErr := syncTrackedDirs(restSync); sErr != nil {
						res.RetainedTemporaries = append(res.RetainedTemporaries, base)
						return &reference.OutcomeUnknownError{Subject: fDir, Cause: sErr}
					}
					res.RestoredHistories = append(res.RestoredHistories, tmp.destination)
					dstOldest = combinedOldest
					inDest = true
					removeSafe = true
				}
			} else {
				res.RetainedTemporaries = append(res.RetainedTemporaries, base)
				return finishSuccess()
			}
		}

		tipProtected := (srcProtectsRef && srcCur.Value.IsDirect() && srcCur.Value.TargetID() == tmp.tip) ||
			(dstProtectsRef && dstCur.Value.IsDirect() && dstCur.Value.TargetID() == tmp.tip) ||
			entriesMentionID(srcOldest, tmp.tip) ||
			entriesMentionID(dstOldest, tmp.tip)

		if tipProtected {
			if rmErr := removeThisTemp(); rmErr != nil {
				return rmErr
			}
			res.RemovedTemporaries = append(res.RemovedTemporaries, base)
			return finishSuccess()
		}
	}

	if !tmp.hasAdoptedAt {
		tmp.hasAdoptedAt = true
		tmp.adoptedAtNanos = now.UnixNano()
		updatedBytes, uErr := encodeTransferTemp(tmp)
		if uErr != nil {
			res.RetainedTemporaries = append(res.RetainedTemporaries, base)
			return uErr
		}
		if _, wErr := s.writeStagedAtomicNoDirSync(ctx, fullTempRel, updatedBytes); wErr != nil {
			res.RetainedTemporaries = append(res.RetainedTemporaries, base)
			return wErr
		}
		if sErr := s.shared.host.syncDir(logsRefsRel); sErr != nil {
			return &reference.OutcomeUnknownError{Subject: s.displayPath(logsRefsRel), Cause: sErr}
		}
		res.AdoptedTemporaries = append(res.AdoptedTemporaries, base)
	}

	adoptedTime := time.Unix(0, tmp.adoptedAtNanos)
	cutoff := now.Add(-grace)
	if !adoptedTime.After(cutoff) {
		if rmErr := removeThisTemp(); rmErr != nil {
			return rmErr
		}
		res.RemovedTemporaries = append(res.RemovedTemporaries, base)
		return finishSuccess()
	}

	res.RetainedTemporaries = append(res.RetainedTemporaries, base)
	return finishSuccess()
}

func (s *Store) removeTempFileDurably(ctx context.Context, fullTempRel, logsRefsRel string) error {
	if _, rmErr := s.shared.host.removeFile(ctx, fullTempRel); rmErr != nil {
		return mapTreeErrorToReference(rmErr, s.displayPath(fullTempRel), "unlink-transfer-temp")
	}
	if sErr := s.shared.host.syncDir(logsRefsRel); sErr != nil {
		return &reference.OutcomeUnknownError{Subject: s.displayPath(logsRefsRel), Cause: sErr}
	}
	return nil
}
