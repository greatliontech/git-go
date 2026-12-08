package reffiles

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"github.com/greatliontech/git-go/reference/reflog"
)

// ExpireOptions configures [Store.Expire].
type ExpireOptions struct {
	Name              reference.Name
	CutoffSeconds     int64 // used when Predicate == nil: entry.Committer.When.Seconds < CutoffSeconds
	Predicate         reflog.Predicate
	ExpectedRef       reference.Expectation
	Rewrite           bool
	UpdateTip         bool
	DeleteRefIfEmpty  bool
	GracePeriod       opt.Val[time.Duration]
	Now               time.Time
	LooseLockTimeout  opt.Val[time.Duration]
	PackedLockTimeout opt.Val[time.Duration]
}

// DefaultExpireOptions returns standard [ExpireOptions].
func DefaultExpireOptions() ExpireOptions {
	return ExpireOptions{}
}

// ExpireResult reports both transfer-temporary cleanup effects and history-expiry
// effects of [Store.Expire].
type ExpireResult struct {
	Cleanup TransferCleanupResult
	History reflog.Result
}

func (s *Store) refCurrentlyExists(ctx context.Context, rawName string) (bool, error) {
	for attempt := 0; attempt < 8; attempt++ {
		if err := checkContext(ctx); err != nil {
			return false, err
		}
		_, state, err := s.readLooseEntry(ctx, rawName)
		if err != nil {
			return false, err
		}
		if state == looseRaceRetry {
			continue
		}
		if state == loosePresent {
			return true, nil
		}
		_, ok, pErr := s.lookupPackedRef(ctx, rawName)
		if pErr != nil {
			return false, pErr
		}
		if ok {
			return true, nil
		}
		if rel, ok := looseRel(rawName); ok {
			if lfi, exists, stErr := s.shared.host.lstat(ctx, rel); stErr == nil && exists && !lfi.isDir() {
				continue
			}
		}
		return false, nil
	}
	return false, nil
}

// History returns name's reflog entries ordered newest-first, treating any
// leftover logs/<name> file for an absent reference as unreadable/empty.
func (s *Store) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	if ctx == nil {
		panic("reffiles: nil context.Context in History is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, name, s.readValidator()); err != nil {
		return nil, err
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if s.isExcludedRaw(name.String()) {
		return nil, nil
	}

	exists, err := s.refCurrentlyExists(ctx, name.String())
	if err != nil || !exists {
		return nil, err
	}

	lgRel, ok := logRel(name.String())
	if !ok {
		return nil, nil
	}
	lgDisp := s.displayPath(lgRel)
	lfi, stExists, stErr := s.shared.host.lstat(ctx, lgRel)
	if stErr != nil {
		return nil, mapTreeErrorToReference(stErr, lgDisp, "lstat-log")
	}
	if !stExists || lfi.isDir() {
		return nil, nil
	}
	if !lfi.isRegular() {
		return nil, &reference.StorageFailureError{Path: lgDisp, Op: "lstat-log", Err: errors.New("reflog path is not a regular file")}
	}
	data, rExists, rErr := s.shared.host.readFile(ctx, lgRel)
	if rErr != nil {
		return nil, mapTreeErrorToReference(rErr, lgDisp, "read-log")
	}
	if !rExists {
		return nil, nil
	}
	return reflog.ParseLog(s.shared.format, name.String(), data)
}

// HasHistory reports whether a regular file exists at logs/<name>, including a
// zero-byte file and independently of whether the reference currently exists.
func (s *Store) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	if ctx == nil {
		panic("reffiles: nil context.Context in HasHistory is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, name, s.readValidator()); err != nil {
		return false, err
	}
	if err := checkContext(ctx); err != nil {
		return false, err
	}
	if s.isExcludedRaw(name.String()) {
		return false, nil
	}
	lgRel, ok := logRel(name.String())
	if !ok {
		return false, nil
	}
	lfi, exists, err := s.shared.host.lstat(ctx, lgRel)
	if err != nil {
		return false, mapTreeErrorToReference(err, s.displayPath(lgRel), "lstat-log")
	}
	return exists && lfi.isRegular(), nil
}

// HistoryNames yields all admitted reference names with regular files under logs/,
// omitting transfer temporaries and .lock files, in unsigned-byte Name order.
func (s *Store) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	if ctx == nil {
		panic("reffiles: nil context.Context in HistoryNames is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}

	var rawNames []string
	if err := s.walkHistoryNamesDir(ctx, "logs", "", &rawNames); err != nil {
		return nil, err
	}

	slices.Sort(rawNames)
	out := make([]reference.Name, 0, len(rawNames))
	for _, k := range rawNames {
		n, nErr := reference.NewName(k)
		if nErr == nil {
			out = append(out, n)
		}
	}
	return out, nil
}

func (s *Store) isListedHistoryName(ctx context.Context, rawName string) (bool, error) {
	if s.isExcludedRaw(rawName) || !s.isMemberPath(rawName, false) {
		return false, nil
	}
	nObj, nErr := reference.NewName(rawName)
	if nErr != nil {
		return false, nil
	}
	return reflog.IncludeInHistoryNames(ctx, nObj, s.readValidator())
}

func (s *Store) walkHistoryNamesDir(ctx context.Context, logDirRel, refPrefix string, dst *[]string) error {
	if refPrefix != "" {
		if err := checkContext(ctx); err != nil {
			return err
		}
	}
	entries, exists, err := s.shared.host.readDir(ctx, logDirRel)
	if err != nil {
		return mapTreeErrorToReference(err, s.displayPath(logDirRel), "readdir-logs")
	}
	if !exists {
		return nil
	}
	for _, de := range entries {
		base := de.name
		if base == "" || base[0] == '.' || strings.HasSuffix(base, ".lock") {
			continue
		}
		childLogRel := logDirRel + "/" + base
		childRefRel := base
		if refPrefix != "" {
			childRefRel = refPrefix + "/" + base
		}
		if refPrefix == "" {
			if err := checkContext(ctx); err != nil {
				return err
			}
		}
		lfi, stExists, stErr := s.shared.host.lstat(ctx, childLogRel)
		if stErr != nil {
			return mapTreeErrorToReference(stErr, s.displayPath(childLogRel), "lstat-log")
		}
		if !stExists {
			continue
		}
		if lfi.isDir() {
			if !s.isMemberPath(childRefRel, true) {
				continue
			}
			if err := s.walkHistoryNamesDir(ctx, childLogRel, childRefRel, dst); err != nil {
				return err
			}
			continue
		}
		if !lfi.isRegular() {
			continue
		}
		listed, vErr := s.isListedHistoryName(ctx, childRefRel)
		if vErr != nil {
			return vErr
		}
		if !listed {
			continue
		}
		*dst = append(*dst, childRefRel)
	}
	return nil
}

// AppendHistory appends one whitespace-normalized reflog line to logs/<name>
// under <loose-path>.lock without reading, creating, or modifying the reference
// value.
func (s *Store) AppendHistory(ctx context.Context, req reflog.AppendRequest) error {
	if ctx == nil {
		panic("reffiles: nil context.Context in AppendHistory is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Name, s.mutationValidator()); err != nil {
		return err
	}
	looseTimeout, err := resolveOverrideTimeout(req.LockTimeout, s.shared.looseTimeout, s.errRootPath(), "loose-lock-timeout")
	if err != nil {
		return err
	}
	if err := reference.CheckCoordinationHold(ctx, s.shared.coordOwner, false); err != nil {
		return err
	}
	if err := checkContext(ctx); err != nil {
		return err
	}

	normMsg, err := reflog.NormalizeAppendMessage(req.Name, req.Message)
	if err != nil {
		return err
	}
	oldID := req.OldID
	if !oldID.IsSet() {
		oldID = reference.NullID(s.shared.format)
	}
	newID := req.NewID
	if !newID.IsSet() {
		newID = reference.NullID(s.shared.format)
	}
	entry := reflog.Entry{
		OldID:     oldID,
		NewID:     newID,
		Committer: req.Committer,
		Message:   normMsg,
	}
	line, err := reflog.FormatLogEntry(s.shared.format, req.Name, entry)
	if err != nil {
		return err
	}

	rawName := req.Name.String()
	lRel, ok1 := looseRel(rawName)
	lgRel, ok2 := logRel(rawName)
	if !ok1 || !ok2 {
		return &reference.StorageFailureError{Path: rawName, Op: "append-history", Err: os.ErrInvalid}
	}

	releaseCoord, err := s.acquireCoordOverride(ctx, rawName, req.LockTimeout)
	if err != nil {
		return err
	}
	defer releaseCoord()

	syncSet := make(map[hostDirKey]struct{})
	if mkErr := s.ensureDirTracking(ctx, relParent(lRel), syncSet); mkErr != nil {
		return mkErr
	}
	lk, acqErr := s.acquireLockRel(ctx, lRel, looseTimeout)
	if acqErr != nil {
		return translateAcquireError(acqErr, s.displayLockPath(lRel), req.Name)
	}
	locked := true
	defer func() {
		if locked {
			_ = lk.Rollback()
		}
	}()

	var prev []byte
	if b, rExists, rErr := s.shared.host.readFile(ctx, lgRel); rErr == nil {
		if rExists {
			prev = b
		}
	} else {
		return mapTreeErrorToReference(rErr, s.displayPath(lgRel), "read-log")
	}

	if mkErr := s.ensureDirTracking(ctx, relParent(lgRel), syncSet); mkErr != nil {
		return mkErr
	}
	combined := make([]byte, 0, len(prev)+len(line))
	combined = append(combined, prev...)
	combined = append(combined, line...)
	if _, wErr := s.writeStagedAtomicNoDirSync(ctx, lgRel, combined); wErr != nil {
		return wErr
	}
	syncSet[hostDirKey{host: s.shared.host, relDir: relParent(lgRel)}] = struct{}{}

	locked = false
	_ = lk.Rollback()
	s.pruneEmptyLooseDirs(relParent(lRel), syncSet)

	if fDir, sErr := syncTrackedDirs(syncSet); sErr != nil {
		return &reference.OutcomeUnknownError{Subject: fDir, Cause: sErr}
	}
	return nil
}

// ImportHistory writes oldestFirst reflog entries atomically to logs/<name>
// under <loose-path>.lock, creating a zero-byte file when oldestFirst is empty.
func (s *Store) ImportHistory(ctx context.Context, name reference.Name, oldestFirst []reflog.Entry) error {
	if ctx == nil {
		panic("reffiles: nil context.Context in ImportHistory is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, name, s.mutationValidator()); err != nil {
		return err
	}
	if err := reference.CheckCoordinationHold(ctx, s.shared.coordOwner, false); err != nil {
		return err
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	encoded, err := reflog.FormatLog(s.shared.format, name, oldestFirst)
	if err != nil {
		return err
	}

	rawName := name.String()
	lRel, ok1 := looseRel(rawName)
	lgRel, ok2 := logRel(rawName)
	if !ok1 || !ok2 {
		return &reference.StorageFailureError{Path: rawName, Op: "import-history", Err: os.ErrInvalid}
	}

	releaseCoord, err := s.acquireCoord(ctx, rawName, nil)
	if err != nil {
		return err
	}
	defer releaseCoord()

	syncSet := make(map[hostDirKey]struct{})
	if mkErr := s.ensureDirTracking(ctx, relParent(lRel), syncSet); mkErr != nil {
		return mkErr
	}
	lk, acqErr := s.acquireLockRel(ctx, lRel, s.shared.looseTimeout)
	if acqErr != nil {
		return translateAcquireError(acqErr, s.displayLockPath(lRel), name)
	}
	locked := true
	defer func() {
		if locked {
			_ = lk.Rollback()
		}
	}()

	if mkErr := s.ensureDirTracking(ctx, relParent(lgRel), syncSet); mkErr != nil {
		return mkErr
	}
	if _, wErr := s.writeStagedAtomicNoDirSync(ctx, lgRel, encoded); wErr != nil {
		return wErr
	}
	syncSet[hostDirKey{host: s.shared.host, relDir: relParent(lgRel)}] = struct{}{}

	locked = false
	_ = lk.Rollback()
	s.pruneEmptyLooseDirs(relParent(lRel), syncSet)

	if fDir, sErr := syncTrackedDirs(syncSet); sErr != nil {
		return &reference.OutcomeUnknownError{Subject: fDir, Cause: sErr}
	}
	return nil
}

// Expire cleans up retained transfer temporaries under whole-operation exclusion
// and then performs selected-set reflog expiry for opts.Name.
func (s *Store) Expire(ctx context.Context, opts ExpireOptions) (ExpireResult, error) {
	if ctx == nil {
		panic("reffiles: nil context.Context in Expire is misuse")
	}
	mVal := s.mutationValidator()
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, opts.Name, mVal); err != nil {
		return ExpireResult{}, err
	}
	if err := reference.ValidateExpectationSyntax(ctx, opts.Name, opts.ExpectedRef, mVal); err != nil {
		return ExpireResult{}, err
	}
	looseTimeout, err := resolveOverrideTimeout(opts.LooseLockTimeout, s.shared.looseTimeout, s.errRootPath(), "loose-lock-timeout")
	if err != nil {
		return ExpireResult{}, err
	}
	packedTimeout, err := resolveOverrideTimeout(opts.PackedLockTimeout, s.shared.packedTimeout, s.errRootPath(), "packed-lock-timeout")
	if err != nil {
		return ExpireResult{}, err
	}
	grace := s.shared.transferGrace
	if g, ok := opts.GracePeriod.Get(); ok {
		if g < 0 {
			return ExpireResult{}, &reference.StorageFailureError{
				Path: s.errRootPath(),
				Op:   "validate-grace-period",
				Err:  errors.New("negative grace period"),
			}
		}
		grace = g
	}
	if err := reference.CheckCoordinationHold(ctx, s.shared.coordOwner, false); err != nil {
		return ExpireResult{}, err
	}
	if err := checkContext(ctx); err != nil {
		return ExpireResult{}, err
	}
	if err := reference.ValidateExpectationDirectID(s.shared.format, opts.Name, opts.ExpectedRef); err != nil {
		return ExpireResult{}, err
	}

	now := opts.Now
	if now.IsZero() {
		now = s.shared.now()
	}
	pred := opts.Predicate
	if pred == nil {
		cutoff := opts.CutoffSeconds
		pred = func(_ int, entry reflog.Entry) bool {
			return entry.Committer.When.Seconds < cutoff
		}
	}

	coordStores := []*Store{s}
	if s.peer != nil {
		coordStores = append(coordStores, s.peer)
	}
	releaseCoord, err := acquireOrderedCoords(ctx, coordStores, opts.Name.String(), opts.LooseLockTimeout)
	if err != nil {
		return ExpireResult{}, err
	}
	defer releaseCoord()

	var out ExpireResult
	cleanupRes, cErr := cleanupTransferTemporariesAcross(ctx, coordStores, now, grace, looseTimeout, packedTimeout)
	out.Cleanup = cleanupRes
	if cErr != nil {
		return out, cErr
	}

	if err := checkCoordHolds(ctx, coordStores...); err != nil {
		return out, err
	}

	hRes, hErr := s.deleteHistoryUnderCoord(ctx, reflog.DeleteRequest{
		Name:             opts.Name,
		Predicate:        pred,
		ExpectedRef:      opts.ExpectedRef,
		Rewrite:          opts.Rewrite,
		UpdateTip:        opts.UpdateTip,
		DeleteRefIfEmpty: opts.DeleteRefIfEmpty,
	}, looseTimeout, packedTimeout)
	out.History = hRes
	if hErr != nil {
		return out, hErr
	}
	return out, nil
}

// DeleteHistory deletes selected reflog entries (by ordinals or predicate) or
// removes the whole log under <loose-path>.lock and logs/<name>.lock.
func (s *Store) DeleteHistory(ctx context.Context, req reflog.DeleteRequest) (reflog.Result, error) {
	if ctx == nil {
		panic("reffiles: nil context.Context in DeleteHistory is misuse")
	}
	mVal := s.mutationValidator()
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Name, mVal); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationSyntax(ctx, req.Name, req.ExpectedRef, mVal); err != nil {
		return reflog.Result{}, err
	}
	looseTimeout, err := resolveOverrideTimeout(req.LockTimeout, s.shared.looseTimeout, s.errRootPath(), "loose-lock-timeout")
	if err != nil {
		return reflog.Result{}, err
	}
	packedTimeout := s.shared.packedTimeout
	if req.LockTimeout.IsSet() {
		packedTimeout = looseTimeout
	}
	if err := reference.CheckCoordinationHold(ctx, s.shared.coordOwner, false); err != nil {
		return reflog.Result{}, err
	}
	if err := checkContext(ctx); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationDirectID(s.shared.format, req.Name, req.ExpectedRef); err != nil {
		return reflog.Result{}, err
	}

	if err := s.validateDeleteHistoryOptions(ctx, req); err != nil {
		return reflog.Result{}, err
	}

	coordStores := []*Store{s}
	if !req.RemoveAll && req.Predicate != nil && s.peer != nil {
		coordStores = append(coordStores, s.peer)
	}
	releaseCoord, err := acquireOrderedCoords(ctx, coordStores, req.Name.String(), req.LockTimeout)
	if err != nil {
		return reflog.Result{}, err
	}
	defer releaseCoord()

	// Predicate-based expiry examines retained transfer temporaries first under
	// whole-operation exclusion.
	if !req.RemoveAll && req.Predicate != nil {
		if _, cErr := cleanupTransferTemporariesAcross(ctx, coordStores, s.shared.now(), s.shared.transferGrace, looseTimeout, packedTimeout); cErr != nil {
			return reflog.Result{}, cErr
		}
		if err := checkCoordHolds(ctx, coordStores...); err != nil {
			return reflog.Result{}, err
		}
	}

	return s.deleteHistoryUnderCoord(ctx, req, looseTimeout, packedTimeout)
}

func (s *Store) validateDeleteHistoryOptions(ctx context.Context, req reflog.DeleteRequest) error {
	return reflog.ValidateDeleteRequest(req, func() (*reflog.Result, error) {
		var res reflog.Result
		res.Source = req.Name
		if val, err := s.Lookup(ctx, req.Name); err == nil {
			res.OldSourceRef = val
			res.HadSourceRef = true
			res.NewSourceRef = val
			res.HasSourceRef = true
		} else if !errors.Is(err, reference.ErrNotExist) && !errors.Is(err, reference.ErrCorrupt) && !errors.Is(err, reference.ErrInvalidName) {
			return nil, err
		}
		if hasLog, err := s.HasHistory(ctx, req.Name); err == nil {
			res.LogExists = hasLog
		} else if !errors.Is(err, reference.ErrInvalidName) {
			return nil, err
		}
		return &res, nil
	})
}

func (s *Store) deleteHistoryUnderCoord(
	ctx context.Context,
	req reflog.DeleteRequest,
	looseTimeout, packedTimeout time.Duration,
) (reflog.Result, error) {
	rawName := req.Name.String()
	lRel, ok1 := looseRel(rawName)
	lgRel, ok2 := logRel(rawName)
	if !ok1 || !ok2 {
		return reflog.Result{}, &reference.StorageFailureError{Path: rawName, Op: "delete-history", Err: os.ErrInvalid}
	}

	syncSet := make(map[hostDirKey]struct{})
	var createdLockDirs []hostDirKey
	lockTargetRel := lRel
	if ancRel, obstructed := s.hasNonDirAncestorBelow(relParent(lRel)); obstructed && files.IsSafeRelativeRefPath(ancRel) && !s.isExcludedRaw(ancRel) {
		if ancLoose, ok := looseRel(ancRel); ok {
			lockTargetRel = ancLoose
		}
	}

	cleanupCreatedBestEffort := func() {
		if len(createdLockDirs) == 0 {
			return
		}
		cleanupSync := make(map[hostDirKey]struct{})
		_ = removeEmptyCreatedDirs(createdLockDirs, cleanupSync)
		createdLockDirs = nil
		if len(cleanupSync) > 0 {
			_, _ = syncTrackedDirs(cleanupSync)
		}
	}
	if mkErr := s.ensureDirTrackingCreated(ctx, relParent(lockTargetRel), syncSet, &createdLockDirs); mkErr != nil {
		cleanupCreatedBestEffort()
		return reflog.Result{}, mkErr
	}
	refLock, acqErr := s.acquireLockRel(ctx, lockTargetRel, looseTimeout)
	if acqErr != nil {
		cleanupCreatedBestEffort()
		return reflog.Result{}, translateAcquireError(acqErr, s.displayLockPath(lockTargetRel), req.Name)
	}
	refLocked := true
	unlockRefInto := func(syncTarget map[hostDirKey]struct{}) {
		if refLocked {
			refLocked = false
			_ = refLock.Rollback()
		}
		if len(createdLockDirs) > 0 {
			_ = removeEmptyCreatedDirs(createdLockDirs, syncTarget)
			createdLockDirs = nil
		}
	}
	defer func() {
		if !refLocked && len(createdLockDirs) == 0 {
			return
		}
		cleanupSync := make(map[hostDirKey]struct{})
		unlockRefInto(cleanupSync)
		if len(cleanupSync) > 0 {
			_, _ = syncTrackedDirs(cleanupSync)
		}
	}()

	if err := reference.CheckCoordinationHold(ctx, s.shared.coordOwner, false); err != nil {
		return reflog.Result{}, err
	}

	curRef, refExists, hadLoose, _, rErr := s.readCurrentAndRawUnderLock(ctx, rawName, lRel)
	if rErr != nil {
		return reflog.Result{}, rErr
	}
	effRef := curRef
	if refExists {
		var effErr error
		effRef, effErr = reference.EffectiveSnapshotEntry(ctx, rawName, curRef, s.readValidator())
		if effErr != nil {
			return reflog.Result{}, effErr
		}
	}

	logFileExists := false
	lgDisp := s.displayPath(lgRel)
	var curEntries []reflog.Entry
	if !s.isExcludedRaw(rawName) {
		if lfi, exists, stErr := s.shared.host.lstat(ctx, lgRel); stErr == nil {
			if exists {
				if lfi.isRegular() {
					logFileExists = true
					if refExists {
						data, rExists, readErr := s.shared.host.readFile(ctx, lgRel)
						if readErr != nil {
							return reflog.Result{}, mapTreeErrorToReference(readErr, lgDisp, "read-log")
						}
						if rExists {
							parsed, pErr := reflog.ParseLog(s.shared.format, rawName, data)
							if pErr != nil {
								return reflog.Result{}, pErr
							}
							curEntries = parsed
						}
					}
				} else if !lfi.isDir() {
					return reflog.Result{}, &reference.StorageFailureError{Path: lgDisp, Op: "lstat-log", Err: errors.New("reflog path is not a regular file")}
				}
			}
		} else {
			return reflog.Result{}, mapTreeErrorToReference(stErr, lgDisp, "lstat-log")
		}
	}

	res := reflog.Result{
		Source:       req.Name,
		OldSourceRef: effRef.Value,
		HadSourceRef: refExists && !effRef.Broken,
		NewSourceRef: effRef.Value,
		HasSourceRef: refExists && !effRef.Broken,
		LogExists:    logFileExists,
	}

	refExpErr := reference.CheckExpectation(req.Name, req.ExpectedRef, effRef, refExists, s.shared.format, nil, 0)
	if errors.Is(refExpErr, reference.ErrInvalidNewValue) || errors.Is(refExpErr, reference.ErrCorrupt) {
		return res, refExpErr
	}

	if err := reflog.CheckHistoryExpectation(req.Name, req.ExpectedHistory, logFileExists, curEntries, res); err != nil {
		return res, err
	}

	if refExpErr != nil {
		return res, refExpErr
	}

	// Whole-log removal.
	if req.RemoveAll {
		mutatedLogOrRef := false
		if err := reference.CheckCoordinationHold(ctx, s.shared.coordOwner, false); err != nil {
			return res, err
		}
		if req.DeleteRef && refExists {
			mutatedLogOrRef = true
			if delErr := s.deleteRefUnderLooseLock(ctx, req.Name, lRel, hadLoose, packedTimeout, syncSet); delErr != nil {
				return res, delErr
			}
			res.NewSourceRef = reference.Value{}
			res.HasSourceRef = false
			res.CompletedSteps = append(res.CompletedSteps, reflog.Step{Kind: "delete-ref", Name: req.Name, Applied: true})
		}
		if logFileExists {
			mutatedLogOrRef = true
			if _, rmErr := s.shared.host.removeFile(ctx, lgRel); rmErr != nil {
				return res, mapTreeErrorToReference(rmErr, lgDisp, "unlink-log")
			}
			syncSet[hostDirKey{host: s.shared.host, relDir: relParent(lgRel)}] = struct{}{}
			res.RemovedEntries = slices.Clone(curEntries)
			res.LogExists = false
			res.CompletedSteps = append(res.CompletedSteps, reflog.Step{Kind: "remove-log", Name: req.Name, Applied: true})
		}
		unlockRefInto(syncSet)
		if mutatedLogOrRef {
			s.pruneEmptyLooseDirs(relParent(lRel), syncSet)
			s.pruneEmptyLogDirs(relParent(lgRel), syncSet)
		}
		if fDir, sErr := syncTrackedDirs(syncSet); sErr != nil {
			return res, &reference.OutcomeUnknownError{Subject: fDir, Cause: sErr}
		}
		return res, nil
	}

	// Entry-set selection.
	selectedSet := make(map[int]struct{})
	if req.Predicate != nil {
		for ord, entry := range curEntries {
			if req.Predicate(ord, entry) {
				selectedSet[ord] = struct{}{}
			}
		}
	} else {
		for _, ord := range req.Ordinals {
			selectedSet[ord] = struct{}{}
		}
	}

	if len(selectedSet) == 0 {
		unlockRefInto(syncSet)
		if fDir, sErr := syncTrackedDirs(syncSet); sErr != nil {
			return res, &reference.OutcomeUnknownError{Subject: fDir, Cause: sErr}
		}
		res.Rewritten = slices.Clone(curEntries)
		return res, nil
	}

	ordinals := make([]int, 0, len(selectedSet))
	for ord := range selectedSet {
		ordinals = append(ordinals, ord)
	}
	slices.Sort(ordinals)
	res.SelectedOrdinals = ordinals

	var retained, removed []reflog.Entry
	for ord, entry := range curEntries {
		if _, sel := selectedSet[ord]; sel {
			removed = append(removed, entry)
		} else {
			retained = append(retained, entry)
		}
	}
	res.SelectedEntries = slices.Clone(removed)
	res.RemovedEntries = removed

	// Oldest retained entry's OldID becomes NullID on files layout.
	if req.Rewrite && len(retained) > 0 {
		retained = reflog.RewriteRetainedHistory(retained, reference.NullID(s.shared.format))
	}
	res.Rewritten = slices.Clone(retained)

	oldestFirst := slices.Clone(retained)
	slices.Reverse(oldestFirst)
	encodedLog, encErr := reflog.FormatLog(s.shared.format, req.Name, oldestFirst)
	if encErr != nil {
		return res, encErr
	}

	// Phase 1: Publish retained log atomically under <loose-path>.lock and logs/<name>.lock.
	if mkErr := s.ensureDirTracking(ctx, relParent(lgRel), syncSet); mkErr != nil {
		return res, mkErr
	}
	logLockDisp := s.displayLockPath(lgRel)
	logLock, lAcqErr := s.acquireLockRel(ctx, lgRel, looseTimeout)
	if lAcqErr != nil {
		return res, translateAcquireError(lAcqErr, logLockDisp, req.Name)
	}
	if _, wErr := logLock.Write(encodedLog); wErr != nil {
		_ = logLock.Rollback()
		return res, translateHostLockError(wErr, logLockDisp, "write-log", req.Name)
	}
	if err := reference.CheckCoordinationHold(ctx, s.shared.coordOwner, false); err != nil {
		_ = logLock.Rollback()
		return res, err
	}
	if cmErr := logLock.Commit(ctx); cmErr != nil {
		mapped := translateHostLockError(cmErr, lgDisp, "commit-log", req.Name)
		if errors.Is(mapped, reference.ErrOutcomeUnknown) {
			res.LogExists = true
			res.CompletedSteps = append(res.CompletedSteps, reflog.Step{Kind: "rewrite-log", Name: req.Name, Applied: true})
		}
		return res, mapped
	}
	res.LogExists = true
	res.CompletedSteps = append(res.CompletedSteps, reflog.Step{Kind: "rewrite-log", Name: req.Name, Applied: true})

	// Phase 2: Execute separate reference update or delete-if-empty step while retaining
	// <loose-path>.lock.
	if len(retained) == 0 && req.DeleteRefIfEmpty {
		if err := reference.CheckCoordinationHold(ctx, s.shared.coordOwner, false); err != nil {
			unlockRefInto(syncSet)
			if fDir, sErr := syncTrackedDirs(syncSet); sErr != nil {
				return res, &reference.OutcomeUnknownError{Subject: fDir, Cause: sErr}
			}
			return res, err
		}
		if refExists {
			if delErr := s.deleteRefUnderLooseLock(ctx, req.Name, lRel, hadLoose, packedTimeout, syncSet); delErr != nil {
				return res, delErr
			}
			res.NewSourceRef = reference.Value{}
			res.HasSourceRef = false
			res.CompletedSteps = append(res.CompletedSteps, reflog.Step{Kind: "delete-ref", Name: req.Name, Applied: true})
		}
		if _, rmErr := s.shared.host.removeFile(ctx, lgRel); rmErr != nil {
			return res, mapTreeErrorToReference(rmErr, lgDisp, "unlink-log")
		}
		syncSet[hostDirKey{host: s.shared.host, relDir: relParent(lgRel)}] = struct{}{}
		res.LogExists = false
		res.CompletedSteps = append(res.CompletedSteps, reflog.Step{Kind: "delete-log", Name: req.Name, Applied: true})

		unlockRefInto(syncSet)
		s.pruneEmptyLooseDirs(relParent(lRel), syncSet)
		s.pruneEmptyLogDirs(relParent(lgRel), syncSet)
		if fDir, sErr := syncTrackedDirs(syncSet); sErr != nil {
			return res, &reference.OutcomeUnknownError{Subject: fDir, Cause: sErr}
		}
		return res, nil
	}

	if req.UpdateTip && len(retained) > 0 && refExists && !effRef.Broken && effRef.Value.IsDirect() && !retained[0].NewID.IsNull() {
		if err := reference.CheckCoordinationHold(ctx, s.shared.coordOwner, false); err != nil {
			unlockRefInto(syncSet)
			if fDir, sErr := syncTrackedDirs(syncSet); sErr != nil {
				return res, &reference.OutcomeUnknownError{Subject: fDir, Cause: sErr}
			}
			return res, err
		}
		newVal := reference.MustDirect(retained[0].NewID)
		payload, fErr := files.FormatLoose(s.shared.format, newVal)
		if fErr != nil {
			return res, fErr
		}
		if _, wErr := s.writeStagedAtomicNoDirSync(ctx, lRel, payload); wErr != nil {
			return res, wErr
		}
		syncSet[hostDirKey{host: s.shared.host, relDir: relParent(lRel)}] = struct{}{}
		res.NewSourceRef = newVal
		res.HasSourceRef = true
		res.CompletedSteps = append(res.CompletedSteps, reflog.Step{Kind: "update-tip", Name: req.Name, Applied: true})
	}

	unlockRefInto(syncSet)
	s.pruneEmptyLooseDirs(relParent(lRel), syncSet)
	if fDir, sErr := syncTrackedDirs(syncSet); sErr != nil {
		return res, &reference.OutcomeUnknownError{Subject: fDir, Cause: sErr}
	}
	return res, nil
}

// deleteRefUnderLooseLock removes name from packed-refs (if present) and then
// unlinks lRel (if present) while the caller holds <loose-path>.lock.
func (s *Store) deleteRefUnderLooseLock(
	ctx context.Context,
	name reference.Name,
	lRel string,
	hadLoose bool,
	packedTimeout time.Duration,
	syncSet map[hostDirKey]struct{},
) error {
	if !s.shared.disablePackedRefs {
		_, inPacked, pErr := s.lookupPackedRef(ctx, name.String())
		if pErr != nil {
			return pErr
		}
		if inPacked {
			pLockDisp := s.displayLockPath("packed-refs")
			pLock, acqErr := s.acquireLockRel(ctx, "packed-refs", packedTimeout)
			if acqErr != nil {
				return translateAcquireError(acqErr, pLockDisp, name)
			}
			pf, _, rErr := s.readLockedPackedFile(ctx)
			if rErr != nil {
				_ = pLock.Rollback()
				return rErr
			}
			nextRecs := make([]files.PackedRecord, 0, len(pf.Records))
			found := false
			for _, rec := range pf.Records {
				if rec.Name == name {
					found = true
					continue
				}
				nextRecs = append(nextRecs, rec)
			}
			if found {
				renamed, repErr := s.replacePackedRefsLocked(ctx, nextRecs, pf.Traits.Peeled, pf.Traits.FullyPeeled)
				_ = pLock.Rollback()
				if repErr != nil {
					if renamed {
						return &reference.OutcomeUnknownError{Subject: s.displayPath("packed-refs"), Cause: repErr}
					}
					return repErr
				}
			} else {
				_ = pLock.Rollback()
			}
		}
	}
	if hadLoose {
		lDisp := s.displayPath(lRel)
		if _, rmErr := s.shared.host.removeFile(ctx, lRel); rmErr != nil {
			return mapTreeErrorToReference(rmErr, lDisp, "unlink-loose")
		}
		parentRel := relParent(lRel)
		if err := s.shared.host.syncDir(parentRel); err != nil {
			return &reference.OutcomeUnknownError{Subject: lDisp, Cause: err}
		}
		delete(syncSet, hostDirKey{host: s.shared.host, relDir: parentRel})
	}
	return nil
}
