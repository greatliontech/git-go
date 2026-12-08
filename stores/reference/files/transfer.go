package reffiles

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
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

// TransferOptions configures [Store.Transfer] with explicit grace-period and
// clock inputs for stale transfer-temporary cleanup.
type TransferOptions struct {
	reflog.TransferRequest
	GracePeriod       opt.Val[time.Duration]
	Now               time.Time
	PackedLockTimeout opt.Val[time.Duration]
	// DestStore overrides which files store receives Destination when a
	// linked-worktree view transfers across private and shared bricks. Nil defaults to s.
	DestStore *Store
	// SymrefStore overrides which files store holds the calling view's
	// RetargetSymref (used by reference/partition and gitdir linked worktree
	// views so renaming a shared branch updates the linked worktree's private
	// symref rather than the main worktree's symref). Nil defaults to s.
	SymrefStore *Store
	// OtherViewStore supplies the sibling brick in a linked-worktree view when
	// Source and Destination live in the same brick so prefix and case conflicts
	// against the sibling brick are checked under coordinated locks.
	OtherViewStore *Store
}

// DefaultTransferOptions returns standard [TransferOptions].
func DefaultTransferOptions() TransferOptions {
	return TransferOptions{}
}

// TransferCleanupResult reports recovery and reclamation actions taken on
// retained transfer temporaries during [Store.Transfer] or [Store.Expire].
type TransferCleanupResult struct {
	RestoredHistories   []reference.Name
	InstalledValues     []reference.Name
	AdoptedTemporaries  []string
	RetainedTemporaries []string
	RemovedTemporaries  []string
}

// TransferResult reports both stale-temporary cleanup and the transfer's own
// history/reference result.
type TransferResult struct {
	Cleanup TransferCleanupResult
	History reflog.Result
}

// TransferHistory renames or copies a direct reference together with its reflog
// using the store's configured clock and transfer grace period (implementing
// [reflog.Transferrer]).
func (s *Store) TransferHistory(ctx context.Context, req reflog.TransferRequest) (reflog.Result, error) {
	res, err := s.Transfer(ctx, TransferOptions{TransferRequest: req})
	return res.History, err
}

type lockTargetKey struct {
	storeID reference.StoreID
	name    string
}

type transferLockTarget struct {
	store *Store
	name  string
}

func checkCoordHolds(ctx context.Context, stores ...*Store) error {
	owners := make([]reference.StoreID, 0, len(stores))
	for _, st := range stores {
		if st != nil && st.shared.coordOwner.IsSet() {
			owners = append(owners, st.shared.coordOwner)
		}
	}
	return reference.CheckCoordinationHolds(ctx, false, owners...)
}

func acquireOrderedCoords(
	ctx context.Context,
	stores []*Store,
	name string,
	override opt.Val[time.Duration],
) (func(), error) {
	var uniq []*Store
	seen := make(map[*sharedState]bool, len(stores))
	for _, st := range stores {
		if st == nil || seen[st.shared] {
			continue
		}
		seen[st.shared] = true
		uniq = append(uniq, st)
	}
	slices.SortFunc(uniq, func(a, b *Store) int {
		return strings.Compare(a.shared.host.orderKey(), b.shared.host.orderKey())
	})
	var releases []func()
	releaseAll := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
		releases = nil
	}
	for _, st := range uniq {
		rel, err := st.acquireCoordOverride(ctx, name, override)
		if err != nil {
			releaseAll()
			return nil, err
		}
		releases = append(releases, rel)
	}
	return releaseAll, nil
}

func mergeTransferCleanup(a, b TransferCleanupResult) TransferCleanupResult {
	return TransferCleanupResult{
		RestoredHistories:   append(append([]reference.Name(nil), a.RestoredHistories...), b.RestoredHistories...),
		InstalledValues:     append(append([]reference.Name(nil), a.InstalledValues...), b.InstalledValues...),
		AdoptedTemporaries:  append(append([]string(nil), a.AdoptedTemporaries...), b.AdoptedTemporaries...),
		RetainedTemporaries: append(append([]string(nil), a.RetainedTemporaries...), b.RetainedTemporaries...),
		RemovedTemporaries:  append(append([]string(nil), a.RemovedTemporaries...), b.RemovedTemporaries...),
	}
}

// Transfer executes a files-layout reference rename or copy in ordered crash-durable
// phases, running stale transfer-temporary cleanup first.
func (s *Store) Transfer(ctx context.Context, opts TransferOptions) (TransferResult, error) {
	if ctx == nil {
		panic("reffiles: nil context.Context in Transfer is misuse")
	}
	for _, peerSt := range []*Store{opts.DestStore, opts.SymrefStore, opts.OtherViewStore} {
		if peerSt == nil || peerSt.samePhysicalStore(s) {
			continue
		}
		if s.RootDir() != "" && peerSt.RootDir() != "" {
			continue
		}
		if s.RootDir() == "" && peerSt.RootDir() == "" && s.peer != nil && s.peer.samePhysicalStore(peerSt) && s.hasExclusionFilter() && peerSt.hasExclusionFilter() {
			continue
		}
		return TransferResult{}, &reference.CapabilityUnavailableError{
			Capability: "cross-brick-files-transfer",
			Subject:    "Transfer",
		}
	}

	req := opts.TransferRequest
	dstStore := opts.DestStore
	if dstStore == nil {
		dstStore = s
	}
	symrefStore := opts.SymrefStore
	if symrefStore == nil {
		symrefStore = s
	}
	otherStore := opts.OtherViewStore

	srcVal := s.mutationValidator()
	dstVal := dstStore.mutationValidator()
	symVal := symrefStore.mutationValidator()
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Source, srcVal); err != nil {
		return TransferResult{}, err
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Destination, dstVal); err != nil {
		return TransferResult{}, err
	}
	if err := reference.ValidateExpectationSyntax(ctx, req.Source, req.OldSource, srcVal); err != nil {
		return TransferResult{}, err
	}
	if err := reference.ValidateExpectationSyntax(ctx, req.Destination, req.OldDestination, dstVal); err != nil {
		return TransferResult{}, err
	}
	retargetProps := symrefStore.ReflogProperties()
	retargetSymref, hasRetarget, rErr := reflog.AdmitRetargetSymref(ctx, req, retargetProps, symVal)
	if rErr != nil {
		return TransferResult{}, rErr
	}
	symrefStr := retargetSymref.String()
	checkSymref := !req.Copy && hasRetarget && retargetSymref != req.Destination && !symrefStore.isExcludedRaw(symrefStr)
	var coordSymrefStore *Store
	if checkSymref {
		coordSymrefStore = symrefStore
	}

	errRoot := s.errRootPath()
	looseTimeout, err := resolveOverrideTimeout(req.LockTimeout, s.shared.looseTimeout, errRoot, "loose-lock-timeout")
	if err != nil {
		return TransferResult{}, err
	}
	packedOverride := opts.PackedLockTimeout
	if !packedOverride.IsSet() && req.LockTimeout.IsSet() {
		packedOverride = req.LockTimeout
	}
	packedTimeout, err := resolveOverrideTimeout(packedOverride, s.shared.packedTimeout, errRoot, "packed-lock-timeout")
	if err != nil {
		return TransferResult{}, err
	}
	grace := s.shared.transferGrace
	if g, ok := opts.GracePeriod.Get(); ok {
		if g < 0 {
			return TransferResult{}, &reference.StorageFailureError{
				Path: errRoot,
				Op:   "validate-grace-period",
				Err:  errors.New("negative grace period"),
			}
		}
		grace = g
	}
	if err := checkCoordHolds(ctx, s, dstStore, coordSymrefStore, otherStore); err != nil {
		return TransferResult{}, err
	}
	if err := checkContext(ctx); err != nil {
		return TransferResult{}, err
	}

	if req.Source == req.Destination {
		var preRes reflog.Result
		preRes.Source = req.Source
		preRes.Destination = req.Destination
		if v, lErr := s.Lookup(ctx, req.Source); lErr == nil {
			preRes.OldSourceRef = v
			preRes.HadSourceRef = true
			preRes.NewSourceRef = v
			preRes.HasSourceRef = true
			preRes.OldDestRef = v
			preRes.HadDestRef = true
			preRes.NewDestRef = v
			preRes.HasDestRef = true
		} else if !errors.Is(lErr, reference.ErrNotExist) && !errors.Is(lErr, reference.ErrCorrupt) && !errors.Is(lErr, reference.ErrInvalidName) {
			return TransferResult{}, lErr
		}
		if hasLog, hErr := s.HasHistory(ctx, req.Source); hErr == nil {
			preRes.LogExists = hasLog
		} else if !errors.Is(hErr, reference.ErrInvalidName) {
			return TransferResult{}, hErr
		}
		return TransferResult{}, &reflog.InvalidHistoryOpError{
			Name:   req.Source,
			Reason: "source and destination names are equal",
			Result: &preRes,
		}
	}

	if err := reference.ValidateExpectationDirectID(s.shared.format, req.Source, req.OldSource); err != nil {
		return TransferResult{}, err
	}
	if err := reference.ValidateExpectationDirectID(dstStore.shared.format, req.Destination, req.OldDestination); err != nil {
		return TransferResult{}, err
	}

	msg := req.Message
	sampleEntry := reflog.Entry{
		OldID:     reference.NullID(s.shared.format),
		NewID:     reference.NullID(s.shared.format),
		Committer: req.Committer,
		Message:   msg,
	}
	_ = sampleEntry
	if err := reflog.ValidateTransferSampleEntry(dstStore.shared.format, reflog.MaxHistoryEntryBytes, symrefStore.shared.format, reflog.MaxHistoryEntryBytes, req, retargetSymref, checkSymref, false, nil); err != nil {
		return TransferResult{}, err
	}

	srcStr := req.Source.String()
	dstStr := req.Destination.String()
	anyCaseInsensitive := s.shared.caseInsensitive ||
		dstStore.shared.caseInsensitive ||
		(otherStore != nil && otherStore.shared.caseInsensitive)

	// Refuse a copy that would retain conflicting names before any mutation.
	if req.Copy {
		if reference.HasPrefixPair(srcStr, dstStr) {
			return TransferResult{}, &reference.NameConflictError{
				Name:        req.Destination,
				Conflicting: req.Source,
			}
		}
		if anyCaseInsensitive && reference.HasCaseConflict(srcStr, dstStr) {
			return TransferResult{}, &reference.CaseConflictError{
				Name:        req.Destination,
				Conflicting: req.Source,
			}
		}
	}

	now := opts.Now
	if now.IsZero() {
		now = s.shared.now()
	}

	coordList := []*Store{s, dstStore, otherStore, s.peer, dstStore.peer}
	if checkSymref {
		coordList = append(coordList, symrefStore)
	}
	releaseCoord, err := acquireOrderedCoords(ctx, coordList, srcStr, req.LockTimeout)
	if err != nil {
		return TransferResult{}, err
	}
	defer releaseCoord()

	var out TransferResult
	// Phase 1: Cleanup stale transfer temporaries across participating bricks.
	cleanupRes, cErr := cleanupTransferTemporariesAcross(ctx, []*Store{s, dstStore, otherStore, s.peer, dstStore.peer}, now, grace, looseTimeout, packedTimeout)
	out.Cleanup = cleanupRes
	if cErr != nil {
		return out, cErr
	}
	if err := checkCoordHolds(ctx, s, dstStore, coordSymrefStore, otherStore, s.peer, dstStore.peer); err != nil {
		return out, err
	}

	// Phase 2: Acquire source, destination, and (on rename) RetargetSymref .lock files in
	// deterministic lexicographical (Name, orderKey) order.
	srcLooseRel, ok1 := looseRel(srcStr)
	srcLogRel, ok2 := logRel(srcStr)
	dstLooseRel, ok3 := looseRel(dstStr)
	dstLogRel, ok4 := logRel(dstStr)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return out, &reference.StorageFailureError{Path: dstStr, Op: "transfer-path", Err: os.ErrInvalid}
	}
	var symrefLooseRel, symrefLogRel string
	if checkSymref {
		var ok5, ok6 bool
		symrefLooseRel, ok5 = looseRel(symrefStr)
		symrefLogRel, ok6 = logRel(symrefStr)
		if !ok5 || !ok6 {
			return out, &reference.StorageFailureError{Path: symrefStr, Op: "transfer-path", Err: os.ErrInvalid}
		}
	}

	syncSet := make(map[hostDirKey]struct{})
	var createdPreTransferDirs []hostDirKey
	var createdSymrefDirs []hostDirKey
	heldLocks := make(map[lockTargetKey]hostLock)
	rollbackLocks := func() {
		for k, lk := range heldLocks {
			_ = lk.Rollback()
			delete(heldLocks, k)
		}
	}
	releaseLocks := func() {
		rollbackLocks()
		if len(createdSymrefDirs) > 0 || len(createdPreTransferDirs) > 0 {
			cleanupSync := make(map[hostDirKey]struct{})
			_ = removeEmptyCreatedDirs(createdSymrefDirs, cleanupSync)
			createdSymrefDirs = nil
			_ = removeEmptyCreatedDirs(createdPreTransferDirs, cleanupSync)
			createdPreTransferDirs = nil
			if len(cleanupSync) > 0 {
				_, _ = syncTrackedDirs(cleanupSync)
			}
		}
	}
	defer releaseLocks()

	rawTargets := []transferLockTarget{
		{store: s, name: srcStr},
		{store: dstStore, name: dstStr},
	}
	if checkSymref {
		rawTargets = append(rawTargets, transferLockTarget{store: symrefStore, name: symrefStr})
	}
	var lockTargets []transferLockTarget
	seenLockTarget := make(map[lockTargetKey]bool, len(rawTargets))
	for _, rt := range rawTargets {
		k := lockTargetKey{storeID: rt.store.StoreIdentity(), name: rt.name}
		if seenLockTarget[k] {
			continue
		}
		seenLockTarget[k] = true
		lockTargets = append(lockTargets, rt)
	}
	slices.SortFunc(lockTargets, func(a, b transferLockTarget) int {
		if c := strings.Compare(a.name, b.name); c != 0 {
			return c
		}
		return strings.Compare(a.store.shared.host.orderKey(), b.store.shared.host.orderKey())
	})

	sameStore := dstStore.samePhysicalStore(s)
	fsCaseConflict := isSameStoreCaseConflictRename(req.Copy, s, dstStore, srcStr, dstStr)
	dstKey := lockTargetKey{storeID: dstStore.StoreIdentity(), name: dstStr}
	srcKey := lockTargetKey{storeID: s.StoreIdentity(), name: srcStr}
	var symrefKey lockTargetKey
	if checkSymref {
		symrefKey = lockTargetKey{storeID: symrefStore.StoreIdentity(), name: symrefStr}
	}
	symrefOnlyLock := checkSymref && symrefKey != srcKey && symrefKey != dstKey
	dstLockDeferred := false
	symrefDeferredForSrcAlias := false
	symrefAliasedSrcLock := false
	acquireDeferredSymrefLock := func() error {
		if !symrefDeferredForSrcAlias || !checkSymref {
			return nil
		}
		symrefDeferredForSrcAlias = false
		if heldLocks[srcKey] != nil {
			aliased, aErr := lockAliasesHeldLock(ctx, symrefStore.shared.host, srcLooseRel, symrefLooseRel)
			if aErr != nil {
				return mapTreeErrorToReference(aErr, symrefStore.displayLockPath(symrefLooseRel), "lstat-symref-lock")
			}
			symrefAliasedSrcLock = aliased
		}
		if !symrefAliasedSrcLock {
			symParentRel := relParent(symrefLooseRel)
			if _, obstructed := symrefStore.hasNonDirAncestorBelow(symParentRel); obstructed {
				checkSymref = false
				return nil
			}
			if mkErr := symrefStore.ensureDirTrackingCreated(ctx, symParentRel, syncSet, &createdSymrefDirs); mkErr != nil {
				return mkErr
			}
			lk, acqErr := symrefStore.acquireLockRel(ctx, symrefLooseRel, looseTimeout)
			if acqErr != nil {
				return translateAcquireError(acqErr, symrefStore.displayLockPath(symrefLooseRel), retargetSymref)
			}
			heldLocks[symrefKey] = lk
		}
		return nil
	}
	for _, lt := range lockTargets {
		ltKey := lockTargetKey{storeID: lt.store.StoreIdentity(), name: lt.name}
		if ltKey == dstKey && fsCaseConflict {
			dstLockDeferred = true
			continue
		}
		if ltKey == dstKey && symrefOnlyLock && dstStore.samePhysicalStore(symrefStore) && dstStore.shared.caseInsensitive && reference.HasCaseConflict(dstStr, symrefStr) {
			dstLockDeferred = true
			continue
		}
		if symrefOnlyLock && ltKey == symrefKey && symrefStore.samePhysicalStore(s) && symrefStore.shared.caseInsensitive && strings.EqualFold(symrefStr, srcStr) {
			if heldLocks[srcKey] != nil {
				aliased, aErr := lockAliasesHeldLock(ctx, symrefStore.shared.host, srcLooseRel, symrefLooseRel)
				if aErr != nil {
					return out, mapTreeErrorToReference(aErr, symrefStore.displayLockPath(symrefLooseRel), "lstat-symref-lock")
				}
				if aliased {
					symrefAliasedSrcLock = true
					continue
				}
			} else {
				symrefDeferredForSrcAlias = true
				continue
			}
		}
		lpRel, _ := looseRel(lt.name)
		parentRel := relParent(lpRel)
		if ancRel, obstructed := lt.store.hasNonDirAncestorBelow(parentRel); obstructed {
			if lt.store.shared.caseInsensitive {
				exactAnc, exactErr := hasExactCasePath(ctx, lt.store.shared.host, ancRel)
				if exactErr != nil {
					return out, mapTreeErrorToReference(exactErr, lt.store.displayPath(ancRel), "readdir-ancestor")
				}
				if !exactAnc {
					// Case-aliased non-directory ancestor: defer/skip locking so exact-case
					// reads and conflict checks report ErrNotExist or ErrCaseConflict rather
					// than a bogus ErrNameConflict naming a non-existent case spelling.
					if symrefOnlyLock && ltKey == symrefKey {
						checkSymref = false
						continue
					}
					if ltKey == dstKey {
						dstLockDeferred = true
						continue
					}
					if ltKey == srcKey {
						if err := acquireDeferredSymrefLock(); err != nil {
							return out, err
						}
						continue
					}
				}
			}
			if symrefOnlyLock && ltKey == symrefKey {
				checkSymref = false
				continue
			}
			if ltKey == dstKey && sameStore && !req.Copy && ancRel == srcStr {
				dstLockDeferred = true
				continue
			}
			if lt.store.isMemberPath(ancRel, false) && !lt.store.isExcludedRaw(ancRel) {
				return out, &reference.NameConflictError{
					Name:        reference.RawName(lt.name),
					Conflicting: reference.RawName(ancRel),
				}
			}
			lpDisp := lt.store.displayPath(lpRel)
			return out, &reference.StorageFailureError{Path: lpDisp, Op: "mkdir", Err: fsio.NotDirError("mkdir", lpDisp)}
		}
		dirTracker := &createdPreTransferDirs
		if symrefOnlyLock && ltKey == symrefKey {
			dirTracker = &createdSymrefDirs
		}
		if mkErr := lt.store.ensureDirTrackingCreated(ctx, parentRel, syncSet, dirTracker); mkErr != nil {
			return out, mkErr
		}
		lk, acqErr := lt.store.acquireLockRel(ctx, lpRel, looseTimeout)
		if acqErr != nil {
			return out, translateAcquireError(acqErr, lt.store.displayLockPath(lpRel), reference.RawName(lt.name))
		}
		heldLocks[ltKey] = lk
		if ltKey == srcKey {
			if err := acquireDeferredSymrefLock(); err != nil {
				return out, err
			}
		}
	}
	if err := acquireDeferredSymrefLock(); err != nil {
		return out, err
	}

	// Read and check Source and Destination under locks.
	var srcCur, effSrc reference.SnapshotEntry
	var srcExists, srcHadLoose bool
	if !s.isExcludedRaw(srcStr) {
		var rErr error
		if s.shared.caseInsensitive {
			srcCur, srcExists, srcHadLoose, _, rErr = s.readCurrentAndRawExactCaseUnderLock(ctx, srcStr, srcLooseRel)
		} else {
			srcCur, srcExists, srcHadLoose, _, rErr = s.readCurrentAndRawUnderLock(ctx, srcStr, srcLooseRel)
		}
		if rErr != nil {
			return out, rErr
		}
		effSrc = srcCur
		if srcExists {
			var effErr error
			effSrc, effErr = reference.EffectiveSnapshotEntry(ctx, srcStr, srcCur, s.readValidator())
			if effErr != nil {
				return out, effErr
			}
		}
	}

	var dstCur, effDst reference.SnapshotEntry
	dstExists := false
	dstHadLogFile := false
	readDstAndLog := func() error {
		dstCur, effDst = reference.SnapshotEntry{}, reference.SnapshotEntry{}
		dstExists = false
		dstHadLogFile = false
		if dstStore.isExcludedRaw(dstStr) {
			return nil
		}
		if dstStore.shared.caseInsensitive {
			var dErr error
			dstCur, dstExists, _, _, dErr = dstStore.readCurrentAndRawExactCaseUnderLock(ctx, dstStr, dstLooseRel)
			if dErr != nil {
				return dErr
			}
			effDst = dstCur
			if dstExists {
				var effErr error
				effDst, effErr = reference.EffectiveSnapshotEntry(ctx, dstStr, dstCur, dstStore.readValidator())
				if effErr != nil {
					return effErr
				}
			}
		} else if !dstLockDeferred {
			var dErr error
			dstCur, dstExists, _, _, dErr = dstStore.readCurrentAndRawUnderLock(ctx, dstStr, dstLooseRel)
			if dErr != nil {
				return dErr
			}
			effDst = dstCur
			if dstExists {
				var effErr error
				effDst, effErr = reference.EffectiveSnapshotEntry(ctx, dstStr, dstCur, dstStore.readValidator())
				if effErr != nil {
					return effErr
				}
			}
		} else {
			// Even when loose dst path is deferred (below loose src or obstructed by dir), check packed-refs for dst!
			rec, ok, pErr := dstStore.lookupPackedRef(ctx, dstStr)
			if pErr != nil {
				return pErr
			}
			if ok {
				se, sErr := dstStore.packedSnapshotEntry(ctx, rec)
				if sErr != nil {
					return sErr
				}
				effDst = se
				dstExists = true
			}
		}

		checkDstLog := true
		if dstStore.shared.caseInsensitive {
			var exactErr error
			checkDstLog, exactErr = hasExactCasePath(ctx, dstStore.shared.host, dstLogRel)
			if exactErr != nil {
				return mapTreeErrorToReference(exactErr, dstStore.displayPath(dstLogRel), "readdir-dest-log")
			}
		}
		if checkDstLog {
			if lfi, exists, stErr := dstStore.shared.host.lstat(ctx, dstLogRel); stErr == nil && exists && lfi.isRegular() {
				dstHadLogFile = true
			}
		}
		return nil
	}
	if err := readDstAndLog(); err != nil {
		return out, err
	}

	baseRes := reflog.Result{
		Source:       req.Source,
		Destination:  req.Destination,
		OldSourceRef: effSrc.Value,
		HadSourceRef: srcExists && !effSrc.Broken,
		NewSourceRef: effSrc.Value,
		HasSourceRef: srcExists && !effSrc.Broken,
		OldDestRef:   effDst.Value,
		HadDestRef:   dstExists && !effDst.Broken,
		NewDestRef:   effDst.Value,
		HasDestRef:   dstExists && !effDst.Broken,
		LogExists:    dstHadLogFile,
	}

	if !srcExists {
		return out, &reference.NotExistError{Name: req.Source}
	}
	if effSrc.Broken {
		return out, &reference.CorruptError{Location: srcStr, Detail: effSrc.BrokenDetail}
	}
	if effSrc.Value.IsSymbolic() {
		resCopy := baseRes
		return out, &reflog.InvalidHistoryOpError{
			Name:   req.Source,
			Reason: "cannot transfer symbolic reference",
			Result: &resCopy,
		}
	}
	if err := reference.CheckExpectation(req.Source, req.OldSource, effSrc, true, s.shared.format, nil, 0); err != nil {
		return out, err
	}
	if err := reference.CheckExpectation(req.Destination, req.OldDestination, effDst, dstExists, dstStore.shared.format, nil, 0); err != nil {
		return out, err
	}
	if dstVal != nil {
		if vErr := dstVal.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpUpdateTarget,
			OriginalName: req.Destination,
			TargetName:   req.Destination,
			Old:          req.OldDestination,
			New:          reference.SetValue(effSrc.Value),
			NoDeref:      true,
		}); vErr != nil {
			return out, vErr
		}
	}

	// Check proposed post-transfer state for prefix and case conflicts across the
	// participating view bricks under locks.
	checkDstConflicts := func() error {
		extraOperands := []string{srcStr, dstStr}
		if checkSymref {
			extraOperands = append(extraOperands, symrefStr)
		}
		snap := make(map[string]reference.SnapshotEntry)
		seenViewStores := make(map[reference.StoreID]bool, 4)
		for _, vst := range []*Store{s, dstStore, coordSymrefStore, otherStore} {
			if vst == nil {
				continue
			}
			sid := vst.StoreIdentity()
			if seenViewStores[sid] {
				continue
			}
			seenViewStores[sid] = true
			partSnap, _, snapErr := vst.snapshotForUpdate(ctx, extraOperands)
			if snapErr != nil {
				return snapErr
			}
			for k, v := range partSnap {
				snap[k] = v
			}
		}
		if !req.Copy {
			delete(snap, srcStr)
		}
		delete(snap, dstStr)
		if other, conflict := reference.FindPrefixConflictForName(snap, dstStr); conflict {
			return &reference.NameConflictError{
				Name:        req.Destination,
				Conflicting: reference.RawName(other),
			}
		}
		if anyCaseInsensitive {
			if other, conflict := reference.FindCaseConflictForName(snap, dstStr); conflict {
				return &reference.CaseConflictError{
					Name:        req.Destination,
					Conflicting: reference.RawName(other),
				}
			}
		}
		return nil
	}
	if err := checkDstConflicts(); err != nil {
		return out, err
	}

	// Capture checked source history before any mutation.
	srcLogDisp := s.displayPath(srcLogRel)
	srcHadLog := false
	var capturedOldest []reflog.Entry
	checkSrcLog := true
	if s.shared.caseInsensitive {
		var exactErr error
		checkSrcLog, exactErr = hasExactCasePath(ctx, s.shared.host, srcLogRel)
		if exactErr != nil {
			return out, mapTreeErrorToReference(exactErr, srcLogDisp, "readdir-source-log")
		}
	}
	if checkSrcLog {
		if lfi, exists, stErr := s.shared.host.lstat(ctx, srcLogRel); stErr == nil {
			if exists {
				if lfi.isRegular() {
					rawLog, rExists, readErr := s.shared.host.readFile(ctx, srcLogRel)
					if readErr != nil {
						return out, mapTreeErrorToReference(readErr, srcLogDisp, "read-source-log")
					}
					if rExists {
						parsed, pErr := reflog.ParseLogOldestFirst(s.shared.format, srcStr, rawLog)
						if pErr != nil {
							return out, pErr
						}
						srcHadLog = true
						capturedOldest = parsed
					}
				} else if !lfi.isDir() {
					return out, &reference.StorageFailureError{Path: srcLogDisp, Op: "lstat-source-log", Err: errors.New("source reflog path is not a regular file")}
				}
			}
		} else {
			return out, mapTreeErrorToReference(stErr, srcLogDisp, "lstat-source-log")
		}
	}
	if req.ExpectedSourceHistory.IsSet() {
		newestFirst := slices.Clone(capturedOldest)
		slices.Reverse(newestFirst)
		if err := reflog.CheckHistoryExpectation(req.Source, req.ExpectedSourceHistory, srcHadLog, newestFirst, baseRes); err != nil {
			return out, err
		}
	}

	// Inspect configured RetargetSymref under lock if renaming.
	ownSymrefMatches := false
	symrefHadLog := false
	var prevSymrefLog []byte
	if checkSymref {
		var symCur reference.SnapshotEntry
		var symExists bool
		var hErr error
		if symrefStore.shared.caseInsensitive {
			symCur, symExists, _, _, hErr = symrefStore.readCurrentAndRawExactCaseUnderLock(ctx, symrefStr, symrefLooseRel)
		} else {
			symCur, symExists, _, _, hErr = symrefStore.readCurrentAndRawUnderLock(ctx, symrefStr, symrefLooseRel)
		}
		if hErr != nil {
			return out, hErr
		}
		if symExists {
			effSym, effErr := reference.EffectiveSnapshotEntry(ctx, symrefStr, symCur, symrefStore.readValidator())
			if effErr != nil {
				return out, effErr
			}
			if !effSym.Broken && effSym.Value.IsSymbolic() && effSym.Value.Target() == req.Source {
				ownSymrefMatches = true
				checkSymLog := true
				if symrefStore.shared.caseInsensitive {
					var exactErr error
					checkSymLog, exactErr = hasExactCasePath(ctx, symrefStore.shared.host, symrefLogRel)
					if exactErr != nil {
						return out, mapTreeErrorToReference(exactErr, symrefStore.displayPath(symrefLogRel), "readdir-symref-log")
					}
				}
				if checkSymLog {
					if lfi, exists, stErr := symrefStore.shared.host.lstat(ctx, symrefLogRel); stErr == nil && exists && lfi.isRegular() {
						hb, rExists, hrErr := symrefStore.shared.host.readFile(ctx, symrefLogRel)
						if hrErr != nil {
							return out, mapTreeErrorToReference(hrErr, symrefStore.displayPath(symrefLogRel), "read-symref-log")
						}
						if rExists {
							if _, hpErr := reflog.ParseLogOldestFirst(symrefStore.shared.format, symrefStr, hb); hpErr != nil {
								return out, hpErr
							}
							symrefHadLog = true
							prevSymrefLog = hb
						}
					}
				}
			}
		}
		if !ownSymrefMatches {
			if symrefOnlyLock {
				if symLk := heldLocks[symrefKey]; symLk != nil {
					_ = symLk.Rollback()
					delete(heldLocks, symrefKey)
				}
				createdSymrefDirs = removeEmptyCreatedDirs(createdSymrefDirs, syncSet)
				symrefStore.pruneEmptyLooseDirs(relParent(symrefLooseRel), syncSet)
			}
			checkSymref = false
		}
	}

	if srcHadLog || req.RecordLog {
		if err := reflog.ValidateEntry(dstStore.shared.format, req.Destination, sampleEntry, reflog.MaxHistoryEntryBytes); err != nil {
			return out, err
		}
	}
	if ownSymrefMatches && (symrefHadLog || req.RecordSymrefLog) {
		if err := reflog.ValidateEntry(symrefStore.shared.format, retargetSymref, sampleEntry, reflog.MaxHistoryEntryBytes); err != nil {
			return out, err
		}
	}

	tipID := effSrc.Value.TargetID()
	logicalPrefixConflict := !req.Copy && reference.HasPrefixPair(srcStr, dstStr)
	fsPrefixConflict := logicalPrefixConflict && sameStore
	deleteSourceFirst := logicalPrefixConflict || fsCaseConflict

	acquireDeferredDstLock := func() error {
		if heldLocks[dstKey] != nil {
			return nil
		}
		if mkErr := dstStore.ensureDirTrackingCreated(ctx, relParent(dstLooseRel), syncSet, &createdPreTransferDirs); mkErr != nil {
			return mkErr
		}
		lk, acqErr := dstStore.acquireLockRel(ctx, dstLooseRel, looseTimeout)
		if acqErr != nil {
			return translateAcquireError(acqErr, dstStore.displayLockPath(dstLooseRel), req.Destination)
		}
		heldLocks[dstKey] = lk
		return nil
	}

	// If destination locking was deferred solely because of an absent RetargetSymref
	// or case-aliased non-source obstruction (not a source-first conflict), acquire
	// dstLock and re-verify destination state now before Phase 3 writes any temporary.
	if dstLockDeferred && !deleteSourceFirst {
		if acqErr := acquireDeferredDstLock(); acqErr != nil {
			return out, acqErr
		}
		dstLockDeferred = false
		if err := readDstAndLog(); err != nil {
			return out, err
		}
		baseRes.OldDestRef = effDst.Value
		baseRes.HadDestRef = dstExists && !effDst.Broken
		baseRes.NewDestRef = effDst.Value
		baseRes.HasDestRef = dstExists && !effDst.Broken
		baseRes.LogExists = dstHadLogFile
		if err := reference.CheckExpectation(req.Destination, req.OldDestination, effDst, dstExists, dstStore.shared.format, nil, 0); err != nil {
			return out, err
		}
		if dstVal != nil {
			if vErr := dstVal.Validate(ctx, reference.ValidationRequest{
				Op:           reference.ValidateOpUpdateTarget,
				OriginalName: req.Destination,
				TargetName:   req.Destination,
				Old:          req.OldDestination,
				New:          reference.SetValue(effSrc.Value),
				NoDeref:      true,
			}); vErr != nil {
				return out, vErr
			}
		}
		if err := checkDstConflicts(); err != nil {
			return out, err
		}
	}

	// Before deleting source in a directory-case-changing rename, refuse upfront if
	// a non-source entry (leftover reflog, outside file, etc.) occupies the old-cased
	// loose or log ancestor directory and would prevent rematerializing destination casing.
	if fsCaseConflict {
		allowedLoose := []string{srcLooseRel}
		if heldLocks[srcKey] != nil {
			lockRel := srcLooseRel + ".lock"
			allowedLoose = append(allowedLoose, lockRel)
			if s.shared.openOpts.CompanionPID > 0 {
				if compRel, ok := lockfile.CompanionLockPath(lockRel); ok {
					allowedLoose = append(allowedLoose, compRel)
				}
			}
		}
		if obsErr := checkCaseChangingDirsUnobstructed(
			ctx, s, srcLooseRel, dstLooseRel, srcLogRel, dstLogRel,
			srcHadLog || req.RecordLog, false, allowedLoose, []string{srcLogRel},
		); obsErr != nil {
			return out, obsErr
		}
	}

	// Phase 3: Durably publish per-transfer recovery temporary in dstStore's logs/refs
	// (falling back to logs/ when a reference named "refs" or a case-changing top-level
	// "refs" path would conflict with logs/refs) and logs/refs/.tmp-renamed-log on
	// same-filesystem prefix- or case-conflicting rename.
	dstLogsRefsRel := "logs/refs"
	allowNativeTemp := true
	if !canUseLogsRefsForTransfer(dstStore, srcStr, dstStr, symrefStr, checkSymref, fsCaseConflict) {
		dstLogsRefsRel = "logs"
		allowNativeTemp = false
	}
	useNativeTemp := (fsPrefixConflict || fsCaseConflict) && allowNativeTemp
	dstLogsRefsDisp := dstStore.displayPath(dstLogsRefsRel)
	if mkErr := dstStore.ensureDirTracking(ctx, dstLogsRefsRel, syncSet); mkErr != nil {
		return out, mkErr
	}
	tempRec := parsedTransferTemp{
		format:         dstStore.shared.format,
		copyRef:        req.Copy,
		prefixConflict: logicalPrefixConflict,
		source:         req.Source,
		destination:    req.Destination,
		tip:            tipID,
		hadSourceLog:   srcHadLog,
		capturedOldest: capturedOldest,
	}
	if !sameStore {
		tempRec.sourceRoot = s.transferEndpointKey()
		tempRec.destRoot = dstStore.transferEndpointKey()
	}
	tempEncoded, encErr := encodeTransferTemp(tempRec)
	if encErr != nil {
		return out, encErr
	}
	var rnd [8]byte
	if _, rErr := rand.Read(rnd[:]); rErr != nil {
		return out, &reference.StorageFailureError{Path: dstLogsRefsDisp, Op: "rand-transfer-temp", Err: rErr}
	}
	tempRel := dstLogsRefsRel + "/" + files.TransferTempPrefix + hex.EncodeToString(rnd[:])
	tempDisp := dstStore.displayPath(tempRel)
	if _, wErr := dstStore.writeStagedAtomicNoDirSync(ctx, tempRel, tempEncoded); wErr != nil {
		return out, wErr
	}
	syncSet[hostDirKey{host: dstStore.shared.host, relDir: dstLogsRefsRel}] = struct{}{}

	capturedFormatted, err := reflog.FormatLog(dstStore.shared.format, req.Destination, capturedOldest)
	if err != nil {
		return out, err
	}
	nativeTempRel := dstLogsRefsRel + "/" + files.NativeTransferTempName
	nativeTempActive := false
	if useNativeTemp {
		if _, wErr := dstStore.writeStagedAtomicNoDirSync(ctx, nativeTempRel, capturedFormatted); wErr != nil {
			_, _ = dstStore.shared.host.removeFile(context.WithoutCancel(ctx), tempRel)
			return out, wErr
		}
		nativeTempActive = true
		syncSet[hostDirKey{host: dstStore.shared.host, relDir: dstLogsRefsRel}] = struct{}{}
	}
	defer func() {
		if nativeTempActive {
			if removed, rmErr := dstStore.shared.host.removeFile(context.Background(), nativeTempRel); rmErr == nil && removed {
				_ = dstStore.shared.host.syncDir(dstLogsRefsRel)
			}
		}
	}()
	if fDir, sErr := syncTrackedDirs(syncSet); sErr != nil {
		return out, &reference.OutcomeUnknownError{Subject: fDir, Cause: sErr}
	}
	clear(syncSet)

	res := baseRes
	out.History = res

	deleteSourcePhase := func() error {
		if err := checkCoordHolds(ctx, s, dstStore, coordSymrefStore, otherStore, s.peer, dstStore.peer); err != nil {
			return err
		}
		if delErr := s.deleteRefUnderLooseLock(ctx, req.Source, srcLooseRel, srcHadLoose, packedTimeout, syncSet); delErr != nil {
			return delErr
		}
		res.NewSourceRef = reference.Value{}
		res.HasSourceRef = false
		res.CompletedSteps = append(res.CompletedSteps, reflog.Step{Kind: "delete-source-ref", Name: req.Source, Applied: true})

		removeSrcLog := true
		if s.shared.caseInsensitive {
			var exactErr error
			removeSrcLog, exactErr = hasExactCasePath(ctx, s.shared.host, srcLogRel)
			if exactErr != nil {
				return &reference.OutcomeUnknownError{Subject: srcLogDisp, Cause: exactErr}
			}
		}
		if removeSrcLog {
			if lfi, exists, stErr := s.shared.host.lstat(ctx, srcLogRel); stErr == nil && exists && !lfi.isDir() {
				if _, rmErr := s.shared.host.removeFile(ctx, srcLogRel); rmErr != nil {
					return &reference.OutcomeUnknownError{Subject: srcLogDisp, Cause: rmErr}
				}
				syncSet[hostDirKey{host: s.shared.host, relDir: relParent(srcLogRel)}] = struct{}{}
				if srcHadLog {
					res.CompletedSteps = append(res.CompletedSteps, reflog.Step{Kind: "delete-source-log", Name: req.Source, Applied: true})
				}
			}
		}
		if fDir, sErr := syncTrackedDirs(syncSet); sErr != nil {
			return &reference.OutcomeUnknownError{Subject: fDir, Cause: sErr}
		}
		clear(syncSet)
		return nil
	}

	dstLogDisp := dstStore.displayPath(dstLogRel)

	installDestinationHistoryPhase := func(fromNativeTemp bool) error {
		if err := checkCoordHolds(ctx, s, dstStore, coordSymrefStore, otherStore, s.peer, dstStore.peer); err != nil {
			return err
		}
		deadline := time.Now().Add(looseTimeout)
		backoff := time.Millisecond
		uDummy := reference.Update{Name: req.Destination, Old: req.OldDestination, New: reference.SetValue(effSrc.Value), NoDeref: true}
		if prepErr := dstStore.prepareLooseAndLogPathsBeforeInstall(ctx, req.Destination, dstLooseRel, dstLogRel, dstExists, uDummy, 0, deadline, &backoff, syncSet, nil); prepErr != nil {
			return unwrapBatchStepErr(prepErr)
		}
		if srcHadLog {
			if mkErr := dstStore.ensureLogParentDirs(dstLogRel, syncSet); mkErr != nil {
				return mkErr
			}
			if fromNativeTemp {
				if renErr := dstStore.shared.host.renameFile(ctx, nativeTempRel, dstLogRel); renErr != nil {
					if errors.Is(renErr, reference.ErrStorageFailure) || errors.Is(renErr, reference.ErrOutcomeUnknown) {
						return renErr
					}
					return &reference.StorageFailureError{Path: dstLogDisp, Op: "rename-transfer-log", Err: renErr}
				}
				nativeTempActive = false
				syncSet[hostDirKey{host: dstStore.shared.host, relDir: dstLogsRefsRel}] = struct{}{}
				syncSet[hostDirKey{host: dstStore.shared.host, relDir: relParent(dstLogRel)}] = struct{}{}
			} else {
				if _, wErr := dstStore.writeStagedAtomicNoDirSync(ctx, dstLogRel, capturedFormatted); wErr != nil {
					return wErr
				}
				syncSet[hostDirKey{host: dstStore.shared.host, relDir: relParent(dstLogRel)}] = struct{}{}
			}
			if fDir, sErr := syncTrackedDirs(syncSet); sErr != nil {
				return &reference.OutcomeUnknownError{Subject: fDir, Cause: sErr}
			}
			clear(syncSet)
			res.LogExists = true
			res.CompletedSteps = append(res.CompletedSteps, reflog.Step{Kind: "install-destination-log", Name: req.Destination, Applied: true})
			return nil
		}

		// Source had no log: ensure prior destination log (if replacing an existing ref) is removed.
		if fromNativeTemp {
			if removed, rmErr := dstStore.shared.host.removeFile(ctx, nativeTempRel); rmErr == nil && removed {
				syncSet[hostDirKey{host: dstStore.shared.host, relDir: dstLogsRefsRel}] = struct{}{}
			}
			nativeTempActive = false
		}
		if lfi, exists, stErr := dstStore.shared.host.lstat(ctx, dstLogRel); stErr == nil && exists && lfi.isRegular() {
			if _, rmErr := dstStore.shared.host.removeFile(ctx, dstLogRel); rmErr != nil {
				return mapTreeErrorToReference(rmErr, dstLogDisp, "remove-prior-dest-log")
			}
			syncSet[hostDirKey{host: dstStore.shared.host, relDir: relParent(dstLogRel)}] = struct{}{}
		}
		res.LogExists = false
		if fDir, sErr := syncTrackedDirs(syncSet); sErr != nil {
			return &reference.OutcomeUnknownError{Subject: fDir, Cause: sErr}
		}
		clear(syncSet)
		return nil
	}

	installDestinationValuePhase := func() error {
		if err := checkCoordHolds(ctx, s, dstStore, coordSymrefStore, otherStore, s.peer, dstStore.peer); err != nil {
			return err
		}
		payload, fErr := files.FormatLoose(dstStore.shared.format, reference.MustDirect(tipID))
		if fErr != nil {
			return fErr
		}
		deadline := time.Now().Add(looseTimeout)
		backoff := time.Millisecond
		uDummy := reference.Update{Name: req.Destination, Old: req.OldDestination, New: reference.SetDirect(tipID), NoDeref: true}
		for {
			// Pass curExists=true here so prepareLooseAndLogPathsBeforeInstall preserves
			// the inherited log we just installed at dstLogRel.
			if prepErr := dstStore.prepareLooseAndLogPathsBeforeInstall(ctx, req.Destination, dstLooseRel, dstLogRel, true, uDummy, 0, deadline, &backoff, syncSet, nil); prepErr != nil {
				return unwrapBatchStepErr(prepErr)
			}
			renamed, wErr := dstStore.writeStagedAtomicNoDirSync(ctx, dstLooseRel, payload)
			if renamed && wErr == nil {
				syncSet[hostDirKey{host: dstStore.shared.host, relDir: relParent(dstLooseRel)}] = struct{}{}
				break
			}
			if renamed && wErr != nil {
				return wErr
			}
			if lfi, exists, stErr := dstStore.shared.host.lstat(ctx, dstLooseRel); stErr == nil && exists && lfi.isDir() {
				if obsErr := dstStore.classifyDirectoryObstruction(ctx, req.Destination, dstLooseRel, dstLogRel, uDummy, 0, deadline, &backoff, true, nil); obsErr != nil {
					return unwrapBatchStepErr(obsErr)
				}
				continue
			}
			return wErr
		}
		if fDir, sErr := syncTrackedDirs(syncSet); sErr != nil {
			return &reference.OutcomeUnknownError{Subject: fDir, Cause: sErr}
		}
		clear(syncSet)
		res.NewDestRef = reference.MustDirect(tipID)
		res.HasDestRef = true
		res.CompletedSteps = append(res.CompletedSteps, reflog.Step{Kind: "install-destination-ref", Name: req.Destination, Applied: true})
		return nil
	}

	// Execute ordered phases according to whether source and destination names conflict.
	if deleteSourceFirst {
		if stepErr := deleteSourcePhase(); stepErr != nil {
			out.History = res
			return out, stepErr
		}

		if fsPrefixConflict && !strings.HasPrefix(srcStr, dstStr+"/") && dstLockDeferred {
			// Forward direction (a -> a/b): acquire a/b.lock immediately while still holding a.lock.
			if acqErr := acquireDeferredDstLock(); acqErr != nil {
				out.History = res
				return out, acqErr
			}
			if srcLk := heldLocks[srcKey]; srcLk != nil {
				_ = srcLk.Rollback()
				delete(heldLocks, srcKey)
			}
		} else {
			// Reverse prefix (a/b -> a), cross-store prefix, or same-store case-conflicting
			// rename: release source lock and prune emptied source directories (including
			// case-differing ancestor directories) before acquiring any deferred dst lock.
			if srcLk := heldLocks[srcKey]; srcLk != nil {
				_ = srcLk.Rollback()
				delete(heldLocks, srcKey)
			}
			createdPreTransferDirs = removeEmptyCreatedDirs(createdPreTransferDirs, syncSet)
			if fsCaseConflict {
				pruneCaseConflictingSourceDirs(ctx, s, srcLooseRel, dstLooseRel, srcLogRel, dstLogRel, syncSet)
			} else {
				s.pruneEmptyLooseDirs(relParent(srcLooseRel), syncSet)
				s.pruneEmptyLogDirs(relParent(srcLogRel), syncSet)
			}
			if fDir, sErr := syncTrackedDirs(syncSet); sErr != nil {
				out.History = res
				return out, &reference.OutcomeUnknownError{Subject: fDir, Cause: sErr}
			}
			clear(syncSet)
			if dstLockDeferred {
				if acqErr := acquireDeferredDstLock(); acqErr != nil {
					out.History = res
					return out, acqErr
				}
			}
		}

		if stepErr := installDestinationHistoryPhase(useNativeTemp); stepErr != nil {
			out.History = res
			return out, stepErr
		}
		if stepErr := installDestinationValuePhase(); stepErr != nil {
			out.History = res
			return out, stepErr
		}
	} else {
		if dstLockDeferred {
			if acqErr := acquireDeferredDstLock(); acqErr != nil {
				out.History = res
				return out, acqErr
			}
		}
		if stepErr := installDestinationHistoryPhase(false); stepErr != nil {
			out.History = res
			return out, stepErr
		}
		if stepErr := installDestinationValuePhase(); stepErr != nil {
			out.History = res
			return out, stepErr
		}
		if !req.Copy {
			if stepErr := deleteSourcePhase(); stepErr != nil {
				out.History = res
				return out, stepErr
			}
			if !(ownSymrefMatches && symrefAliasedSrcLock) {
				if srcLk := heldLocks[srcKey]; srcLk != nil {
					_ = srcLk.Rollback()
					delete(heldLocks, srcKey)
				}
				createdPreTransferDirs = removeEmptyCreatedDirs(createdPreTransferDirs, syncSet)
				s.pruneEmptyLooseDirs(relParent(srcLooseRel), syncSet)
			}
			s.pruneEmptyLogDirs(relParent(srcLogRel), syncSet)
			if fDir, sErr := syncTrackedDirs(syncSet); sErr != nil {
				out.History = res
				return out, &reference.OutcomeUnknownError{Subject: fDir, Cause: sErr}
			}
			clear(syncSet)
		}
	}

	// Phase 4: Append transfer entry (tip -> tip) when source history existed or RecordLog is selected.
	var finalNewest []reflog.Entry
	if srcHadLog || req.RecordLog {
		tEntry := reflog.Entry{
			OldID:     tipID,
			NewID:     tipID,
			Committer: req.Committer,
			Message:   msg,
		}
		allOldest := make([]reflog.Entry, 0, len(capturedOldest)+1)
		allOldest = append(allOldest, capturedOldest...)
		allOldest = append(allOldest, tEntry)
		fullBytes, fErr := reflog.FormatLog(dstStore.shared.format, req.Destination, allOldest)
		if fErr != nil {
			out.History = res
			return out, fErr
		}
		if mkErr := dstStore.ensureLogParentDirs(dstLogRel, syncSet); mkErr != nil {
			out.History = res
			return out, mkErr
		}
		if _, wErr := dstStore.writeStagedAtomicNoDirSync(ctx, dstLogRel, fullBytes); wErr != nil {
			out.History = res
			return out, wErr
		}
		syncSet[hostDirKey{host: dstStore.shared.host, relDir: relParent(dstLogRel)}] = struct{}{}
		if fDir, sErr := syncTrackedDirs(syncSet); sErr != nil {
			out.History = res
			return out, &reference.OutcomeUnknownError{Subject: fDir, Cause: sErr}
		}
		clear(syncSet)
		res.LogExists = true
		res.CompletedSteps = append(res.CompletedSteps, reflog.Step{Kind: "append-transfer-log", Name: req.Destination, Applied: true})

		finalNewest = slices.Clone(allOldest)
		slices.Reverse(finalNewest)
	}
	res.Rewritten = finalNewest

	// Phase 5: Configured RetargetSymref history (tip->0, 0->tip) and retargeting.
	if checkSymref && ownSymrefMatches {
		symrefName := retargetSymref
		symrefSync := make(map[hostDirKey]struct{})
		if symrefHadLog || req.RecordSymrefLog {
			nullID := reference.NullID(symrefStore.shared.format)
			delLine, err1 := reflog.FormatLogEntry(symrefStore.shared.format, symrefName, reflog.Entry{
				OldID:     tipID,
				NewID:     nullID,
				Committer: req.Committer,
				Message:   msg,
			})
			setLine, err2 := reflog.FormatLogEntry(symrefStore.shared.format, symrefName, reflog.Entry{
				OldID:     nullID,
				NewID:     tipID,
				Committer: req.Committer,
				Message:   msg,
			})
			if err1 != nil {
				out.History = res
				return out, err1
			}
			if err2 != nil {
				out.History = res
				return out, err2
			}
			combinedSym := make([]byte, 0, len(prevSymrefLog)+len(delLine)+len(setLine))
			combinedSym = append(combinedSym, prevSymrefLog...)
			combinedSym = append(combinedSym, delLine...)
			combinedSym = append(combinedSym, setLine...)
			if mkErr := symrefStore.ensureLogParentDirs(symrefLogRel, symrefSync); mkErr != nil {
				out.History = res
				return out, mkErr
			}
			if _, wErr := symrefStore.writeStagedAtomicNoDirSync(ctx, symrefLogRel, combinedSym); wErr != nil {
				out.History = res
				return out, wErr
			}
			symrefSync[hostDirKey{host: symrefStore.shared.host, relDir: relParent(symrefLogRel)}] = struct{}{}
			if fDir, sErr := syncTrackedDirs(symrefSync); sErr != nil {
				out.History = res
				return out, &reference.OutcomeUnknownError{Subject: fDir, Cause: sErr}
			}
			clear(symrefSync)
			res.CompletedSteps = append(res.CompletedSteps, reflog.Step{Kind: "append-symref-log", Name: symrefName, Applied: true})
		}

		symrefPayload, fErr := files.FormatLoose(symrefStore.shared.format, reference.MustSymbolic(req.Destination))
		if fErr != nil {
			out.History = res
			return out, fErr
		}
		if mkErr := symrefStore.ensureDirTracking(ctx, relParent(symrefLooseRel), symrefSync); mkErr != nil {
			out.History = res
			return out, mkErr
		}
		if _, wErr := symrefStore.writeStagedAtomicNoDirSync(ctx, symrefLooseRel, symrefPayload); wErr != nil {
			out.History = res
			return out, wErr
		}
		symrefSync[hostDirKey{host: symrefStore.shared.host, relDir: relParent(symrefLooseRel)}] = struct{}{}
		if fDir, sErr := syncTrackedDirs(symrefSync); sErr != nil {
			out.History = res
			return out, &reference.OutcomeUnknownError{Subject: fDir, Cause: sErr}
		}
		res.CompletedSteps = append(res.CompletedSteps, reflog.Step{Kind: "retarget-symref", Name: symrefName, Applied: true})
	}

	// Phase 6: Safe temporary removal once captured history and tip are durably
	// protected by listed references/histories, or adoption/retention otherwise.
	dstProtectsRef, dstProtectsHist, pErr := dstStore.protectsInstalledRefAndHistory(ctx, dstStr, tipID)
	if pErr != nil {
		out.History = res
		return out, pErr
	}
	srcProtectsRef := req.Copy && srcExists && !effSrc.Broken && !effSrc.ExcludedFromEach
	srcProtectsHist := false
	if srcProtectsRef {
		srcListed, hErr := s.isListedHistoryName(ctx, srcStr)
		if hErr != nil {
			out.History = res
			return out, hErr
		}
		srcProtectsHist = srcListed && srcHadLog
	}
	histSafe := len(capturedOldest) == 0 || (dstProtectsHist && (srcHadLog || req.RecordLog)) || srcProtectsHist
	tipSafe := dstProtectsRef || srcProtectsRef
	if histSafe && tipSafe {
		if _, rmErr := dstStore.shared.host.removeFile(ctx, tempRel); rmErr != nil {
			out.History = res
			return out, mapTreeErrorToReference(rmErr, tempDisp, "unlink-transfer-temp")
		}
		if sErr := dstStore.shared.host.syncDir(dstLogsRefsRel); sErr != nil {
			out.History = res
			return out, &reference.OutcomeUnknownError{Subject: dstLogsRefsDisp, Cause: sErr}
		}
	} else if histSafe {
		if grace == 0 {
			if _, rmErr := dstStore.shared.host.removeFile(ctx, tempRel); rmErr != nil {
				out.History = res
				return out, mapTreeErrorToReference(rmErr, tempDisp, "unlink-transfer-temp")
			}
		} else {
			tempRec.hasAdoptedAt = true
			tempRec.adoptedAtNanos = now.UnixNano()
			if updatedBytes, uErr := encodeTransferTemp(tempRec); uErr == nil {
				_, _ = dstStore.writeStagedAtomicNoDirSync(ctx, tempRel, updatedBytes)
			}
		}
		if sErr := dstStore.shared.host.syncDir(dstLogsRefsRel); sErr != nil {
			out.History = res
			return out, &reference.OutcomeUnknownError{Subject: dstLogsRefsDisp, Cause: sErr}
		}
	}

	// Release locks and clean up any empty lock-scaffolding directories with a
	// checked parent-directory sync before returning success.
	rollbackLocks()
	if len(createdSymrefDirs) > 0 {
		_ = removeEmptyCreatedDirs(createdSymrefDirs, syncSet)
		createdSymrefDirs = nil
	}
	if len(createdPreTransferDirs) > 0 {
		_ = removeEmptyCreatedDirs(createdPreTransferDirs, syncSet)
		createdPreTransferDirs = nil
	}
	if fDir, sErr := syncTrackedDirs(syncSet); sErr != nil {
		out.History = res
		return out, &reference.OutcomeUnknownError{Subject: fDir, Cause: sErr}
	}

	out.History = res
	return out, nil
}

func isSameStoreCaseConflictRename(copyRef bool, srcStore, dstStore *Store, srcStr, dstStr string) bool {
	return !copyRef &&
		srcStore.samePhysicalStore(dstStore) &&
		srcStore.shared.caseInsensitive &&
		reference.HasCaseConflict(srcStr, dstStr)
}

func canUseLogsRefsForTransfer(dstStore *Store, srcStr, dstStr, symrefStr string, checkSymref, fsCaseConflict bool) bool {
	if srcStr == "refs" || dstStr == "refs" || (checkSymref && symrefStr == "refs") {
		return false
	}
	if dstStore.shared.caseInsensitive {
		if strings.EqualFold(srcStr, "refs") || strings.EqualFold(dstStr, "refs") || (checkSymref && strings.EqualFold(symrefStr, "refs")) {
			return false
		}
		if fsCaseConflict {
			sf, df := firstPathComp(srcStr), firstPathComp(dstStr)
			if sf != df && (strings.EqualFold(sf, "refs") || strings.EqualFold(df, "refs")) {
				return false
			}
		}
	}
	return dstStore.canUseLogsRefsTempDir()
}

func checkCaseChangingDirsUnobstructed(
	ctx context.Context,
	s *Store,
	srcLooseRel, dstLooseRel, srcLogRel, dstLogRel string,
	checkLog, foldAllowedLoose bool,
	allowedLooseRels, allowedLogRels []string,
) error {
	srcLooseParent, dstLooseParent := relParent(srcLooseRel), relParent(dstLooseRel)
	commonLoose := commonExactRelDirPrefix(srcLooseParent, dstLooseParent)
	if isStrictRelDescendant(srcLooseParent, commonLoose) && isStrictRelDescendant(dstLooseParent, commonLoose) {
		changingLooseDir := childDirUnder(commonLoose, srcLooseParent)
		obstructRel, oErr := firstNonSourceEntryInDir(ctx, s.shared.host, changingLooseDir, foldAllowedLoose, allowedLooseRels...)
		if oErr != nil {
			return mapTreeErrorToReference(oErr, s.displayPath(changingLooseDir), "readdir-case-dir")
		}
		if obstructRel != "" {
			return &reference.StorageFailureError{Path: s.displayPath(obstructRel), Op: "rename-case-dir", Err: os.ErrExist}
		}
	}
	if checkLog {
		srcLogParent, dstLogParent := relParent(srcLogRel), relParent(dstLogRel)
		commonLog := commonExactRelDirPrefix(srcLogParent, dstLogParent)
		if isStrictRelDescendant(srcLogParent, commonLog) && isStrictRelDescendant(dstLogParent, commonLog) {
			changingLogDir := childDirUnder(commonLog, srcLogParent)
			obstructRel, oErr := firstNonSourceEntryInDir(ctx, s.shared.host, changingLogDir, false, allowedLogRels...)
			if oErr != nil {
				return mapTreeErrorToReference(oErr, s.displayPath(changingLogDir), "readdir-case-log-dir")
			}
			if obstructRel != "" {
				return &reference.StorageFailureError{Path: s.displayPath(obstructRel), Op: "rename-case-log-dir", Err: os.ErrExist}
			}
		}
	}
	return nil
}

func pruneCaseConflictingSourceDirs(
	ctx context.Context,
	srcStore *Store,
	srcLooseRel, dstLooseRel, srcLogRel, dstLogRel string,
	syncSet map[hostDirKey]struct{},
) {
	srcLooseParent := relParent(srcLooseRel)
	dstLooseParent := relParent(dstLooseRel)
	srcLogParent := relParent(srcLogRel)
	dstLogParent := relParent(dstLogRel)

	srcStore.pruneEmptyLooseDirs(srcLooseParent, syncSet)
	srcStore.pruneEmptyLogDirs(srcLogParent, syncSet)

	// When an ancestor directory component changes case (e.g. refs/heads/a ->
	// refs/HEADS/a or refs/heads/foo/bar -> refs/heads/Foo), remove emptied
	// source directories below the common exact-case prefix even if matched by
	// RetainEmptyDir so case-insensitive filesystems materialize the destination's
	// requested directory casing.
	if srcLooseParent != dstLooseParent {
		commonLoose := commonExactRelDirPrefix(srcLooseParent, dstLooseParent)
		if isStrictRelDescendant(srcLooseParent, commonLoose) {
			changingLoose := childDirUnder(commonLoose, srcLooseParent)
			if exact, err := hasExactCasePath(ctx, srcStore.shared.host, changingLoose); err == nil && exact {
				_ = removeEmptyDirTreeHost(srcStore.shared.host, changingLoose, syncSet)
			}
		}
		pruneEmptySubdirsBelowHost(srcStore.shared.host, commonLoose, srcLooseParent, syncSet)

		commonLog := commonExactRelDirPrefix(srcLogParent, dstLogParent)
		if isStrictRelDescendant(srcLogParent, commonLog) {
			changingLog := childDirUnder(commonLog, srcLogParent)
			if exact, err := hasExactCasePath(ctx, srcStore.shared.host, changingLog); err == nil && exact {
				_ = removeEmptyDirTreeHost(srcStore.shared.host, changingLog, syncSet)
			}
		}
		pruneEmptySubdirsBelowHost(srcStore.shared.host, commonLog, srcLogParent, syncSet)
	}
}

func (s *Store) canUseLogsRefsTempDir() bool {
	bg := context.Background()
	if fi, exists, err := s.shared.host.lstat(bg, "refs"); err == nil && exists && !fi.isDir() {
		return false
	}
	if fi, exists, err := s.shared.host.lstat(bg, "logs/refs"); err == nil && exists && !fi.isDir() {
		return false
	}
	return true
}

func (s *Store) protectsInstalledRefAndHistory(ctx context.Context, rawName string, tip object.ID) (protectsRef, protectsHist bool, err error) {
	if s.isExcludedRaw(rawName) {
		return false, false, nil
	}
	proj, pErr := s.projectLooseEntry(ctx, rawName, reference.SnapshotEntry{Value: reference.MustDirect(tip)})
	if pErr != nil {
		return false, false, pErr
	}
	eff, effErr := reference.EffectiveSnapshotEntry(ctx, rawName, proj, s.readValidator())
	if effErr != nil {
		return false, false, effErr
	}
	if eff.Broken || eff.ExcludedFromEach {
		return false, false, nil
	}
	listed, hErr := s.isListedHistoryName(ctx, rawName)
	if hErr != nil {
		return false, false, hErr
	}
	return true, listed, nil
}

func entriesMentionID(entries []reflog.Entry, id object.ID) bool {
	for _, e := range entries {
		if e.OldID == id || e.NewID == id {
			return true
		}
	}
	return false
}

// hasOldestFirstSubsequence reports whether candidate appears in order (with
// full multiplicity and exact field equality) inside haystack.
func hasOldestFirstSubsequence(haystack, candidate []reflog.Entry) bool {
	if len(candidate) == 0 {
		return true
	}
	if len(haystack) < len(candidate) {
		return false
	}
	ci := 0
	for hi := 0; hi < len(haystack) && ci < len(candidate); hi++ {
		if haystack[hi] == candidate[ci] {
			ci++
		}
	}
	return ci == len(candidate)
}
