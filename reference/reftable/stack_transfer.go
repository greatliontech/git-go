package reftable

import (
	"cmp"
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

// StackTransferOptions configures optional worktree-composition hooks for
// [StackStore.Transfer].
type StackTransferOptions struct {
	// DestStore is the stack receiving req.Destination when transferring across
	// linked-worktree and common stacks. Nil defaults to s.
	DestStore *StackStore
	// SymrefStore is the stack holding the view's RetargetSymref when routed to
	// a separate linked-worktree stack. Nil defaults to s.
	SymrefStore *StackStore
	// OtherViewStore supplies the sibling stack in a linked-worktree view when
	// Source and Destination live in the same stack so prefix conflicts against
	// the sibling stack are checked under coordinated stack locks.
	OtherViewStore *StackStore
}

// DefaultStackTransferOptions returns standard [StackTransferOptions].
func DefaultStackTransferOptions() StackTransferOptions {
	return StackTransferOptions{}
}

func checkStackCoordHolds(ctx context.Context, stores ...*StackStore) error {
	owners := make([]reference.StoreID, 0, len(stores))
	for _, st := range stores {
		if st != nil && st.shared.coordOwner.IsSet() {
			owners = append(owners, st.shared.coordOwner)
		}
	}
	return reference.CheckCoordinationHolds(ctx, false, owners...)
}

func findTransferPrefixConflict(
	ctx context.Context,
	locks []*stackWriteLock,
	dstStr, srcStr string,
	isCopy bool,
) (string, bool, error) {
	unique := make([]*stackWriteLock, 0, len(locks))
	for _, lk := range locks {
		if lk != nil && !slices.Contains(unique, lk) {
			unique = append(unique, lk)
		}
	}

	// Ancestors in shortest-first order (matching reference.FindPrefixConflictForName).
	for j := 0; j < len(dstStr); j++ {
		if dstStr[j] != '/' {
			continue
		}
		anc := dstStr[:j]
		if !isCopy && anc == srcStr {
			continue
		}
		for _, lk := range unique {
			_, ok, err := lk.LookupSnapshotEntry(ctx, anc)
			if err != nil {
				return "", false, err
			}
			if ok {
				return anc, true, nil
			}
		}
	}

	// Lexicographically first surviving descendant across all locked stacks.
	ignored := map[string]struct{}{dstStr: {}}
	if !isCopy {
		ignored[srcStr] = struct{}{}
	}
	descSnap := make(map[string]reference.SnapshotEntry, len(unique))
	for _, lk := range unique {
		if err := lk.loadFirstSurvivingDescendant(ctx, dstStr, ignored, descSnap); err != nil {
			return "", false, err
		}
	}
	delete(descSnap, dstStr)
	if !isCopy {
		delete(descSnap, srcStr)
	}
	other, ok := reference.FindPrefixConflictForName(descSnap, dstStr)
	return other, ok, nil
}

// TransferHistory renames or copies a direct reference together with its history
// in s (implementing [reflog.Store]).
func (s *StackStore) TransferHistory(ctx context.Context, req reflog.TransferRequest) (reflog.Result, error) {
	return s.Transfer(ctx, req, StackTransferOptions{})
}

// Transfer renames or copies a direct reference together with its surviving log
// records, publishing native two-index rename or one-index copy tables and
// ordered RetargetSymref retargeting when configured.
func (s *StackStore) Transfer(ctx context.Context, req reflog.TransferRequest, opts StackTransferOptions) (reflog.Result, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in TransferHistory is misuse")
	}
	dstStore := opts.DestStore
	if dstStore == nil {
		dstStore = s
	}
	symrefStore := opts.SymrefStore
	if symrefStore == nil {
		symrefStore = s
	}
	otherStore := opts.OtherViewStore

	if _, err := ResolveLockTimeoutOverride(req.LockTimeout, s.shared.lockTimeout); err != nil {
		return reflog.Result{}, err
	}
	srcVal := s.mutationValidator()
	dstVal := dstStore.mutationValidator()
	symVal := symrefStore.mutationValidator()
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Source, srcVal); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Destination, dstVal); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationSyntax(ctx, req.Source, req.OldSource, srcVal); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationSyntax(ctx, req.Destination, req.OldDestination, dstVal); err != nil {
		return reflog.Result{}, err
	}
	retargetProps := symrefStore.ReflogProperties()
	retargetSymref, hasRetarget, rErr := reflog.AdmitRetargetSymref(ctx, req, retargetProps, symVal)
	if rErr != nil {
		return reflog.Result{}, rErr
	}
	if err := checkStackContext(ctx); err != nil {
		return reflog.Result{}, err
	}
	for _, st := range []*StackStore{s, dstStore, symrefStore, otherStore} {
		if st != nil {
			if err := st.checkClosed("transfer-history"); err != nil {
				return reflog.Result{}, err
			}
		}
	}
	symrefStr := retargetSymref.String()
	checkSymref := !req.Copy && hasRetarget && retargetSymref != req.Destination && !symrefStore.isExcludedRaw(symrefStr)
	var coordSymrefStore *StackStore
	if checkSymref {
		coordSymrefStore = symrefStore
	}
	if err := checkStackCoordHolds(ctx, s, dstStore, coordSymrefStore, otherStore); err != nil {
		return reflog.Result{}, err
	}

	if req.Source == req.Destination {
		preRes := reflog.Result{Source: req.Source, Destination: req.Destination}
		val, lErr := s.Lookup(ctx, req.Source)
		if lErr != nil {
			if !errors.Is(lErr, reference.ErrNotExist) && !errors.Is(lErr, reference.ErrCorrupt) && !errors.Is(lErr, reference.ErrInvalidName) {
				return reflog.Result{}, lErr
			}
		} else {
			preRes.OldSourceRef = val
			preRes.HadSourceRef = true
			preRes.NewSourceRef = val
			preRes.HasSourceRef = true
			preRes.OldDestRef = val
			preRes.HadDestRef = true
			preRes.NewDestRef = val
			preRes.HasDestRef = true
		}
		has, hErr := s.HasHistory(ctx, req.Source)
		if hErr != nil {
			if !errors.Is(hErr, reference.ErrInvalidName) {
				return reflog.Result{}, hErr
			}
		} else {
			preRes.LogExists = has
		}
		return reflog.Result{}, &reflog.InvalidHistoryOpError{
			Name:   req.Source,
			Reason: "source and destination names are equal",
			Result: &preRes,
		}
	}
	if err := reference.ValidateExpectationDirectID(s.shared.format, req.Source, req.OldSource); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationDirectID(dstStore.shared.format, req.Destination, req.OldDestination); err != nil {
		return reflog.Result{}, err
	}

	msg := req.Message
	nullID := reference.NullID(s.shared.format)
	sampleEntry := reflog.Entry{
		OldID:     nullID,
		NewID:     nullID,
		Committer: req.Committer,
		Message:   msg,
	}
	if err := reflog.ValidateTransferSampleEntry(dstStore.shared.format, 0, symrefStore.shared.format, 0, req, retargetSymref, checkSymref, false, func(name reference.Name, entry reflog.Entry) error {
		return ValidateHistoryEntry(dstStore.shared.format, name, entry)
	}); err != nil {
		return reflog.Result{}, err
	}

	lockReqStores := []*StackStore{s, dstStore, otherStore}
	if checkSymref {
		lockReqStores = append(lockReqStores, symrefStore)
	}
	lockFor, releaseAllLocks, err := acquireOrderedStackWriteLocks(ctx, lockReqStores, req.LockTimeout)
	if err != nil {
		if lh, ok := err.(*reference.LockHeldError); ok && lh.Name.IsZero() {
			cp := *lh
			cp.Name = req.Source
			return reflog.Result{}, &cp
		}
		return reflog.Result{}, err
	}
	defer releaseAllLocks()

	srcLock := lockFor(s)
	dstLock := lockFor(dstStore)
	var symrefLock *stackWriteLock
	if checkSymref {
		symrefLock = lockFor(symrefStore)
	}
	var otherLock *stackWriteLock
	if otherStore != nil {
		otherLock = lockFor(otherStore)
	}

	srcStr := req.Source.String()
	dstStr := req.Destination.String()

	srcRef, srcExists, err := srcLock.LookupSnapshotEntry(ctx, srcStr)
	if err != nil {
		return reflog.Result{}, err
	}
	if srcExists {
		var effErr error
		srcRef, effErr = reference.EffectiveSnapshotEntry(ctx, srcStr, srcRef, s.validator)
		if effErr != nil {
			return reflog.Result{}, effErr
		}
	}
	dstRef, dstExists, err := dstLock.LookupSnapshotEntry(ctx, dstStr)
	if err != nil {
		return reflog.Result{}, err
	}
	if dstExists {
		var effErr error
		dstRef, effErr = reference.EffectiveSnapshotEntry(ctx, dstStr, dstRef, dstStore.validator)
		if effErr != nil {
			return reflog.Result{}, effErr
		}
	}
	dstPriorLogs, err := dstLock.SurvivingLogRecords(ctx, dstStr)
	if err != nil {
		return reflog.Result{}, err
	}
	dstHadLog := len(dstPriorLogs) > 0

	baseRes := reflog.Result{
		Source:       req.Source,
		Destination:  req.Destination,
		OldSourceRef: srcRef.Value,
		HadSourceRef: srcExists && !srcRef.Broken,
		NewSourceRef: srcRef.Value,
		HasSourceRef: srcExists && !srcRef.Broken,
		OldDestRef:   dstRef.Value,
		HadDestRef:   dstExists && !dstRef.Broken,
		NewDestRef:   dstRef.Value,
		HasDestRef:   dstExists && !dstRef.Broken,
		LogExists:    dstHadLog,
	}

	if !srcExists {
		return reflog.Result{}, &reference.NotExistError{Name: req.Source}
	}
	if srcRef.Broken {
		return reflog.Result{}, &reference.CorruptError{Location: srcStr, Detail: srcRef.BrokenDetail}
	}
	if srcRef.Value.IsSymbolic() {
		resCopy := baseRes
		return reflog.Result{}, &reflog.InvalidHistoryOpError{
			Name:   req.Source,
			Reason: "cannot transfer symbolic reference",
			Result: &resCopy,
		}
	}
	if err := reference.CheckExpectation(req.Source, req.OldSource, srcRef, true, s.shared.format, nil, 0); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.CheckExpectation(req.Destination, req.OldDestination, dstRef, dstExists, dstStore.shared.format, nil, 0); err != nil {
		return reflog.Result{}, err
	}
	if dstVal != nil {
		if vErr := dstVal.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpUpdateTarget,
			OriginalName: req.Destination,
			TargetName:   req.Destination,
			Old:          req.OldDestination,
			New:          reference.SetValue(srcRef.Value),
			NoDeref:      true,
		}); vErr != nil {
			return reflog.Result{}, vErr
		}
	}

	other, conflict, err := findTransferPrefixConflict(ctx, []*stackWriteLock{srcLock, dstLock, symrefLock, otherLock}, dstStr, srcStr, req.Copy)
	if err != nil {
		return reflog.Result{}, err
	}
	if conflict {
		return reflog.Result{}, &reference.NameConflictError{
			Name:        req.Destination,
			Conflicting: reference.RawName(other),
		}
	}

	srcLogs, err := srcLock.SurvivingLogRecords(ctx, srcStr)
	if err != nil {
		return reflog.Result{}, err
	}
	srcHasLog := len(srcLogs) > 0
	if req.ExpectedSourceHistory.IsSet() {
		var curEntries []reflog.Entry
		for _, sr := range srcLogs {
			if !sr.IsExistenceMarker {
				curEntries = append(curEntries, sr.Entry)
			}
		}
		if err := reflog.CheckHistoryExpectation(req.Source, req.ExpectedSourceHistory, srcHasLog, curEntries, baseRes); err != nil {
			return reflog.Result{}, err
		}
	}
	var maxSrcLogIdx uint64
	if len(srcLogs) > 0 {
		maxSrcLogIdx = srcLogs[0].UpdateIndex
	}

	needSymrefRetarget := false
	symrefHasLog := false
	if checkSymref {
		rawSym, ok, symErr := symrefLock.LookupSnapshotEntry(ctx, symrefStr)
		if symErr != nil {
			return reflog.Result{}, symErr
		}
		if ok {
			symEntry, effErr := reference.EffectiveSnapshotEntry(ctx, symrefStr, rawSym, symrefStore.validator)
			if effErr != nil {
				return reflog.Result{}, effErr
			}
			if !symEntry.Broken && symEntry.Value.IsSymbolic() && symEntry.Value.Target() == req.Source {
				needSymrefRetarget = true
				symRecs, hErr := symrefLock.SurvivingLogRecords(ctx, symrefStr)
				if hErr != nil {
					return reflog.Result{}, hErr
				}
				symrefHasLog = len(symRecs) > 0
			}
		}
	}
	if srcHasLog || req.RecordLog {
		if err := ValidateHistoryEntry(dstStore.shared.format, req.Destination, sampleEntry); err != nil {
			return reflog.Result{}, err
		}
	}
	writeSymrefLog := needSymrefRetarget && (symrefHasLog || req.RecordSymrefLog)
	if writeSymrefLog {
		if err := ValidateHistoryEntry(symrefStore.shared.format, retargetSymref, sampleEntry); err != nil {
			return reflog.Result{}, err
		}
	}

	neededByLock := make(map[*stackWriteLock]uint64, 3)
	if srcLock == dstLock {
		if req.Copy {
			neededByLock[srcLock] += 1
		} else {
			neededByLock[srcLock] += 2
		}
	} else {
		if req.Copy {
			neededByLock[dstLock] += 1
		} else {
			neededByLock[dstLock] += 2
			neededByLock[srcLock] += 1
		}
	}
	if needSymrefRetarget {
		if writeSymrefLog && symrefLock != srcLock {
			neededByLock[symrefLock] += 1
		}
		neededByLock[symrefLock] += 1
	}
	for lk, cnt := range neededByLock {
		baseIdx := lk.MaxUpdateIndex()
		if lk == dstLock && srcLock != dstLock && maxSrcLogIdx > baseIdx {
			baseIdx = maxSrcLogIdx
		}
		if math.MaxUint64-baseIdx < cnt {
			return reflog.Result{}, &reference.StorageFailureError{
				Path: hostTablesListPath(lk.store.shared.host),
				Op:   "alloc-transfer-index",
				Err:  errors.New("reftable 64-bit update index space exhausted"),
			}
		}
	}

	tipID := srcRef.Value.TargetID()
	writeDstTransferEntries := srcHasLog || req.RecordLog
	copiedKeySet := make(map[uint64]struct{}, len(srcLogs)+2)

	var dstRefs []RefRecord
	var dstLogs []LogRecord
	var steps []reflog.Step
	dstLogExists := dstHadLog || srcHasLog || writeDstTransferEntries
	symrefLockPublished := false

	if srcLock == dstLock {
		var minIdx, maxIdx, delIdx, createIdx uint64
		if req.Copy {
			createIdx, _, _ = srcLock.NextUpdateIndex(1)
			minIdx, maxIdx = createIdx, createIdx
		} else {
			delIdx, createIdx, _ = srcLock.NextUpdateIndex(2)
			minIdx, maxIdx = delIdx, createIdx
		}

		if !req.Copy {
			dstRefs = append(dstRefs, RefRecord{
				Name:        srcStr,
				UpdateIndex: delIdx,
				Type:        RefTypeDelete,
			})
		}
		dstRefs = append(dstRefs, buildDestRefRecord(dstStr, createIdx, tipID, srcRef.Value))

		for _, sr := range srcLogs {
			if !req.Copy {
				dstLogs = append(dstLogs, LogRecord{
					Name:        srcStr,
					UpdateIndex: sr.UpdateIndex,
					Type:        LogTypeDelete,
				})
			}
			copiedKeySet[sr.UpdateIndex] = struct{}{}
			dstLogs = append(dstLogs, LogRecord{
				Name:              dstStr,
				UpdateIndex:       sr.UpdateIndex,
				Type:              LogTypeEntry,
				Entry:             sr.Entry,
				IsExistenceMarker: sr.IsExistenceMarker,
			})
		}

		if writeDstTransferEntries {
			if !req.Copy {
				copiedKeySet[delIdx] = struct{}{}
				dstLogs = append(dstLogs, LogRecord{
					Name:        dstStr,
					UpdateIndex: delIdx,
					Type:        LogTypeEntry,
					Entry: reflog.Entry{
						OldID:     tipID,
						NewID:     nullID,
						Committer: req.Committer,
						Message:   msg,
					},
				})
			}
			copiedKeySet[createIdx] = struct{}{}
			dstLogs = append(dstLogs, LogRecord{
				Name:        dstStr,
				UpdateIndex: createIdx,
				Type:        LogTypeEntry,
				Entry: reflog.Entry{
					OldID:     nullID,
					NewID:     tipID,
					Committer: req.Committer,
					Message:   msg,
				},
			})
		}

		if writeSymrefLog && symrefLock == srcLock {
			dstLogs = append(dstLogs, LogRecord{
				Name:        symrefStr,
				UpdateIndex: delIdx,
				Type:        LogTypeEntry,
				Entry: reflog.Entry{
					OldID:     tipID,
					NewID:     nullID,
					Committer: req.Committer,
					Message:   msg,
				},
			})
		}

		if _, pubErr := srcLock.PublishTable(ctx, minIdx, maxIdx, dstRefs, dstLogs); pubErr != nil {
			return reflog.Result{}, pubErr
		}
		if symrefLock == srcLock {
			symrefLockPublished = true
		}

		if srcHasLog || writeDstTransferEntries {
			steps = append(steps, reflog.Step{Kind: "install-destination-log", Name: req.Destination, Applied: true})
		}
		steps = append(steps, reflog.Step{Kind: "install-destination-ref", Name: req.Destination, Applied: true})
		if !req.Copy {
			steps = append(steps, reflog.Step{Kind: "delete-source-ref", Name: req.Source, Applied: true})
			if srcHasLog {
				steps = append(steps, reflog.Step{Kind: "delete-source-log", Name: req.Source, Applied: true})
			}
		}
	} else {
		dstBase := max(dstLock.MaxUpdateIndex(), maxSrcLogIdx)
		var dstMin, dstMax, delIdx, createIdx uint64
		if req.Copy {
			createIdx = dstBase + 1
			dstMin, dstMax = createIdx, createIdx
		} else {
			delIdx = dstBase + 1
			createIdx = dstBase + 2
			dstMin, dstMax = delIdx, createIdx
		}
		dstRefs = append(dstRefs, buildDestRefRecord(dstStr, createIdx, tipID, srcRef.Value))
		for _, sr := range srcLogs {
			copiedKeySet[sr.UpdateIndex] = struct{}{}
			dstLogs = append(dstLogs, LogRecord{
				Name:              dstStr,
				UpdateIndex:       sr.UpdateIndex,
				Type:              LogTypeEntry,
				Entry:             sr.Entry,
				IsExistenceMarker: sr.IsExistenceMarker,
			})
		}
		if writeDstTransferEntries {
			if !req.Copy {
				copiedKeySet[delIdx] = struct{}{}
				dstLogs = append(dstLogs, LogRecord{
					Name:        dstStr,
					UpdateIndex: delIdx,
					Type:        LogTypeEntry,
					Entry: reflog.Entry{
						OldID:     tipID,
						NewID:     nullID,
						Committer: req.Committer,
						Message:   msg,
					},
				})
			}
			copiedKeySet[createIdx] = struct{}{}
			dstLogs = append(dstLogs, LogRecord{
				Name:        dstStr,
				UpdateIndex: createIdx,
				Type:        LogTypeEntry,
				Entry: reflog.Entry{
					OldID:     nullID,
					NewID:     tipID,
					Committer: req.Committer,
					Message:   msg,
				},
			})
		}

		publishDst := func() error {
			if _, pubErr := dstLock.PublishTable(ctx, dstMin, dstMax, dstRefs, dstLogs); pubErr != nil {
				return pubErr
			}
			if symrefLock == dstLock {
				symrefLockPublished = true
			}
			if srcHasLog || writeDstTransferEntries {
				steps = append(steps, reflog.Step{Kind: "install-destination-log", Name: req.Destination, Applied: true})
			}
			steps = append(steps, reflog.Step{Kind: "install-destination-ref", Name: req.Destination, Applied: true})
			return nil
		}

		publishSrcDelete := func() error {
			sDelIdx, _, idxErr := srcLock.NextUpdateIndex(1)
			if idxErr != nil {
				return idxErr
			}
			srcDelRefs := []RefRecord{{
				Name:        srcStr,
				UpdateIndex: sDelIdx,
				Type:        RefTypeDelete,
			}}
			var srcDelLogs []LogRecord
			for _, sr := range srcLogs {
				srcDelLogs = append(srcDelLogs, LogRecord{
					Name:        srcStr,
					UpdateIndex: sr.UpdateIndex,
					Type:        LogTypeDelete,
				})
			}
			if writeSymrefLog && symrefLock == srcLock {
				srcDelLogs = append(srcDelLogs, LogRecord{
					Name:        symrefStr,
					UpdateIndex: sDelIdx,
					Type:        LogTypeEntry,
					Entry: reflog.Entry{
						OldID:     tipID,
						NewID:     nullID,
						Committer: req.Committer,
						Message:   msg,
					},
				})
			}
			if _, pubErr := srcLock.PublishTable(ctx, sDelIdx, sDelIdx, srcDelRefs, srcDelLogs); pubErr != nil {
				return pubErr
			}
			if symrefLock == srcLock {
				symrefLockPublished = true
			}
			steps = append(steps, reflog.Step{Kind: "delete-source-ref", Name: req.Source, Applied: true})
			if srcHasLog {
				steps = append(steps, reflog.Step{Kind: "delete-source-log", Name: req.Source, Applied: true})
			}
			return nil
		}

		if !req.Copy && reference.HasPrefixPair(srcStr, dstStr) {
			if sErr := publishSrcDelete(); sErr != nil {
				return reflog.Result{}, sErr
			}
			if dErr := publishDst(); dErr != nil {
				return reflog.Result{
					Source:         req.Source,
					Destination:    req.Destination,
					OldSourceRef:   srcRef.Value,
					HadSourceRef:   true,
					HasSourceRef:   false,
					OldDestRef:     dstRef.Value,
					HadDestRef:     dstExists && !dstRef.Broken,
					NewDestRef:     dstRef.Value,
					HasDestRef:     dstExists && !dstRef.Broken,
					LogExists:      dstHadLog,
					CompletedSteps: steps,
				}, dErr
			}
		} else {
			if dErr := publishDst(); dErr != nil {
				return reflog.Result{}, dErr
			}
			if !req.Copy {
				if sErr := publishSrcDelete(); sErr != nil {
					mergedSoFar := mergeTransferredDestLogs(dstPriorLogs, dstLogs, dstStr, copiedKeySet)
					return reflog.Result{
						Source:         req.Source,
						Destination:    req.Destination,
						Rewritten:      mergedSoFar,
						OldSourceRef:   srcRef.Value,
						HadSourceRef:   true,
						NewSourceRef:   srcRef.Value,
						HasSourceRef:   true,
						OldDestRef:     dstRef.Value,
						HadDestRef:     dstExists && !dstRef.Broken,
						NewDestRef:     srcRef.Value,
						HasDestRef:     true,
						LogExists:      dstLogExists,
						CompletedSteps: steps,
					}, sErr
				}
			}
		}
	}

	mergedDstLogs := mergeTransferredDestLogs(dstPriorLogs, dstLogs, dstStr, copiedKeySet)

	if needSymrefRetarget {
		symrefName := retargetSymref
		if symrefLockPublished {
			if rErr := symrefLock.ReacquireAndReload(ctx, req.LockTimeout); rErr != nil {
				return partialTransferFailureResult(req, srcRef, dstRef, dstExists, mergedDstLogs, dstLogExists, steps), rErr
			}
		}
		if writeSymrefLog && symrefLock != srcLock {
			hDelIdx, _, iErr := symrefLock.NextUpdateIndex(1)
			if iErr != nil {
				return partialTransferFailureResult(req, srcRef, dstRef, dstExists, mergedDstLogs, dstLogExists, steps), iErr
			}
			delLogs := []LogRecord{{
				Name:        symrefStr,
				UpdateIndex: hDelIdx,
				Type:        LogTypeEntry,
				Entry: reflog.Entry{
					OldID:     tipID,
					NewID:     nullID,
					Committer: req.Committer,
					Message:   msg,
				},
			}}
			if _, pubErr := symrefLock.PublishTable(ctx, hDelIdx, hDelIdx, nil, delLogs); pubErr != nil {
				return partialTransferFailureResult(req, srcRef, dstRef, dstExists, mergedDstLogs, dstLogExists, steps), pubErr
			}
			if rErr := symrefLock.ReacquireAndReload(ctx, req.LockTimeout); rErr != nil {
				return partialTransferFailureResult(req, srcRef, dstRef, dstExists, mergedDstLogs, dstLogExists, steps), rErr
			}
		}
		hSetIdx, _, iErr := symrefLock.NextUpdateIndex(1)
		if iErr != nil {
			return partialTransferFailureResult(req, srcRef, dstRef, dstExists, mergedDstLogs, dstLogExists, steps), iErr
		}
		symrefRefs := []RefRecord{{
			Name:        symrefStr,
			UpdateIndex: hSetIdx,
			Type:        RefTypeSymbolic,
			Target:      dstStr,
		}}
		var symrefLogs []LogRecord
		if writeSymrefLog {
			symrefLogs = append(symrefLogs, LogRecord{
				Name:        symrefStr,
				UpdateIndex: hSetIdx,
				Type:        LogTypeEntry,
				Entry: reflog.Entry{
					OldID:     nullID,
					NewID:     tipID,
					Committer: req.Committer,
					Message:   msg,
				},
			})
		}
		if _, pubErr := symrefLock.PublishTable(ctx, hSetIdx, hSetIdx, symrefRefs, symrefLogs); pubErr != nil {
			return partialTransferFailureResult(req, srcRef, dstRef, dstExists, mergedDstLogs, dstLogExists, steps), pubErr
		}
		if writeSymrefLog {
			steps = append(steps, reflog.Step{Kind: "append-symref-log", Name: symrefName, Applied: true})
		}
		steps = append(steps, reflog.Step{Kind: "retarget-symref", Name: symrefName, Applied: true})
	}

	var newSrcVal reference.Value
	if req.Copy {
		newSrcVal = srcRef.Value
	}
	return reflog.Result{
		Source:         req.Source,
		Destination:    req.Destination,
		Rewritten:      mergedDstLogs,
		OldSourceRef:   srcRef.Value,
		HadSourceRef:   true,
		NewSourceRef:   newSrcVal,
		HasSourceRef:   req.Copy,
		OldDestRef:     dstRef.Value,
		HadDestRef:     dstExists && !dstRef.Broken,
		NewDestRef:     srcRef.Value,
		HasDestRef:     true,
		LogExists:      dstLogExists,
		CompletedSteps: steps,
	}, nil
}

func buildDestRefRecord(dstStr string, updateIdx uint64, tipID object.ID, srcVal reference.Value) RefRecord {
	if peeled, hasPeeled := srcVal.PeeledID(); hasPeeled {
		return RefRecord{
			Name:        dstStr,
			UpdateIndex: updateIdx,
			Type:        RefTypePeeled,
			ID:          tipID,
			PeeledID:    peeled,
		}
	}
	return RefRecord{
		Name:        dstStr,
		UpdateIndex: updateIdx,
		Type:        RefTypeDirect,
		ID:          tipID,
	}
}

func stackIdentityKey(st *StackStore) reference.StoreID {
	return st.StoreIdentity()
}

func stackOrderKey(st *StackStore) string {
	if okr, ok := st.shared.host.(StackOrderKeyer); ok {
		return okr.StackOrderKey()
	}
	return st.StackPath()
}

func acquireOrderedStackWriteLocks(
	ctx context.Context,
	stores []*StackStore,
	lockTimeout opt.Val[time.Duration],
) (func(*StackStore) *stackWriteLock, func(), error) {
	var uniq []*StackStore
	seen := make(map[reference.StoreID]bool, len(stores))
	for _, st := range stores {
		if st == nil {
			continue
		}
		key := stackIdentityKey(st)
		if seen[key] {
			continue
		}
		seen[key] = true
		uniq = append(uniq, st)
	}
	slices.SortFunc(uniq, func(a, b *StackStore) int {
		if c := strings.Compare(stackOrderKey(a), stackOrderKey(b)); c != 0 {
			return c
		}
		return cmp.Compare(a.shared.orderID, b.shared.orderID)
	})
	byKey := make(map[reference.StoreID]*stackWriteLock, len(uniq))
	var acquired []*stackWriteLock
	releaseAll := func() {
		for i := len(acquired) - 1; i >= 0; i-- {
			acquired[i].Release()
		}
		acquired = nil
	}
	for _, st := range uniq {
		lk, err := st.acquireStackWriteLock(ctx, lockTimeout)
		if err != nil {
			releaseAll()
			return nil, nil, err
		}
		byKey[stackIdentityKey(st)] = lk
		acquired = append(acquired, lk)
	}
	lookup := func(st *StackStore) *stackWriteLock {
		if st == nil {
			return nil
		}
		return byKey[stackIdentityKey(st)]
	}
	return lookup, releaseAll, nil
}

func mergeTransferredDestLogs(
	dstPrior []LogRecord,
	newTableLogs []LogRecord,
	dstStr string,
	overwrittenKeys map[uint64]struct{},
) []reflog.Entry {
	var all []LogRecord
	for _, r := range dstPrior {
		if _, replaced := overwrittenKeys[r.UpdateIndex]; replaced {
			continue
		}
		all = append(all, r)
	}
	for _, r := range newTableLogs {
		if r.Name == dstStr && r.Type == LogTypeEntry {
			all = append(all, r)
		}
	}
	slices.SortFunc(all, func(a, b LogRecord) int {
		if a.UpdateIndex > b.UpdateIndex {
			return -1
		}
		if a.UpdateIndex < b.UpdateIndex {
			return 1
		}
		return 0
	})
	var out []reflog.Entry
	for _, r := range all {
		if r.IsExistenceMarker || (r.Entry.OldID.IsNull() && r.Entry.NewID.IsNull()) {
			continue
		}
		out = append(out, r.Entry)
	}
	return out
}

func partialTransferFailureResult(
	req reflog.TransferRequest,
	srcRef, dstRef reference.SnapshotEntry,
	dstExists bool,
	rewritten []reflog.Entry,
	dstLogExists bool,
	steps []reflog.Step,
) reflog.Result {
	var newSrcVal reference.Value
	if req.Copy {
		newSrcVal = srcRef.Value
	}
	return reflog.Result{
		Source:         req.Source,
		Destination:    req.Destination,
		Rewritten:      rewritten,
		OldSourceRef:   srcRef.Value,
		HadSourceRef:   true,
		NewSourceRef:   newSrcVal,
		HasSourceRef:   req.Copy,
		OldDestRef:     dstRef.Value,
		HadDestRef:     dstExists && !dstRef.Broken,
		NewDestRef:     srcRef.Value,
		HasDestRef:     true,
		LogExists:      dstLogExists,
		CompletedSteps: steps,
	}
}
