package repository

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/worktree"
)

const (
	maxGuardedHistoryRetries = 16
	maxRepoUnwrapDepth       = 64
)

type (
	repoHistoryProps struct {
		pr reflog.PropertyReporter
	}
	repoLogReader struct {
		lr reflog.Reader
	}
	repoLogChecker struct {
		lc reflog.Checker
	}
	repoLogLister struct {
		ll reflog.Lister
	}
	repoHistoryReader struct {
		repoLogReader
		repoLogChecker
		repoLogLister
	}
	repoBatchUpdater struct {
		s  *repoRefStore
		bu reflog.BatchUpdater
	}
	repoLogAppender struct {
		s  *repoRefStore
		la reflog.Appender
	}
	repoLogDeleter struct {
		s  *repoRefStore
		ld reflog.Deleter
	}
	repoLogTransferrer struct {
		s  *repoRefStore
		lt reflog.Transferrer
	}
	repoLogImporter struct {
		s  *repoRefStore
		li reflog.Importer
	}
	repoHistoryStore struct {
		repoHistoryReader
		repoBatchUpdater
		repoLogAppender
		repoLogDeleter
		repoLogTransferrer
		repoLogImporter
	}
)

var _ reflog.Store = (*repoHistoryStore)(nil)

func (s *repoRefStore) historyCapabilities() []any {
	pr, hasPR := reference.UnwrapAs[reflog.PropertyReporter](s.base)
	lr, hasLR := reference.UnwrapAs[reflog.Reader](s.base)
	lc, hasLC := reference.UnwrapAs[reflog.Checker](s.base)
	ll, hasLL := reference.UnwrapAs[reflog.Lister](s.base)
	bu, hasBU := reference.UnwrapAs[reflog.BatchUpdater](s.base)
	la, hasLA := reference.UnwrapAs[reflog.Appender](s.base)
	ld, hasLD := reference.UnwrapAs[reflog.Deleter](s.base)
	lt, hasLT := reference.UnwrapAs[reflog.Transferrer](s.base)
	li, hasLI := reference.UnwrapAs[reflog.Importer](s.base)

	var caps []any
	if hasPR {
		caps = append(caps, repoHistoryProps{pr: pr})
	}
	if hasLR && hasLC && hasLL && hasBU && hasLA && hasLD && hasLT && hasLI {
		caps = append(caps, &repoHistoryStore{
			repoHistoryReader: repoHistoryReader{
				repoLogReader:  repoLogReader{lr: lr},
				repoLogChecker: repoLogChecker{lc: lc},
				repoLogLister:  repoLogLister{ll: ll},
			},
			repoBatchUpdater:   repoBatchUpdater{s: s, bu: bu},
			repoLogAppender:    repoLogAppender{s: s, la: la},
			repoLogDeleter:     repoLogDeleter{s: s, ld: ld},
			repoLogTransferrer: repoLogTransferrer{s: s, lt: lt},
			repoLogImporter:    repoLogImporter{s: s, li: li},
		})
		return caps
	}
	if hasLR && hasLC && hasLL {
		caps = append(caps, &repoHistoryReader{
			repoLogReader:  repoLogReader{lr: lr},
			repoLogChecker: repoLogChecker{lc: lc},
			repoLogLister:  repoLogLister{ll: ll},
		})
	} else {
		if hasLR {
			caps = append(caps, &repoLogReader{lr: lr})
		}
		if hasLC {
			caps = append(caps, &repoLogChecker{lc: lc})
		}
		if hasLL {
			caps = append(caps, &repoLogLister{ll: ll})
		}
	}
	if hasBU {
		caps = append(caps, &repoBatchUpdater{s: s, bu: bu})
	}
	if hasLA {
		caps = append(caps, &repoLogAppender{s: s, la: la})
	}
	if hasLD {
		caps = append(caps, &repoLogDeleter{s: s, ld: ld})
	}
	if hasLT {
		caps = append(caps, &repoLogTransferrer{s: s, lt: lt})
	}
	if hasLI {
		caps = append(caps, &repoLogImporter{s: s, li: li})
	}
	return caps
}

func (p repoHistoryProps) ReflogProperties() reflog.Properties {
	return p.pr.ReflogProperties()
}

func (r repoLogReader) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	if ctx == nil {
		panic("repository: nil context.Context in History is misuse")
	}
	return r.lr.History(ctx, name)
}

func (c repoLogChecker) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	if ctx == nil {
		panic("repository: nil context.Context in HasHistory is misuse")
	}
	return c.lc.HasHistory(ctx, name)
}

func (l repoLogLister) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	if ctx == nil {
		panic("repository: nil context.Context in HistoryNames is misuse")
	}
	return l.ll.HistoryNames(ctx)
}

func (u repoBatchUpdater) UpdateWithLog(ctx context.Context, batch reflog.Batch) (reflog.BatchResult, error) {
	if ctx == nil {
		panic("repository: nil context.Context in UpdateWithLog is misuse")
	}
	refUpdates := make([]reference.Update, len(batch.Updates))
	for i, bu := range batch.Updates {
		refUpdates[i] = reflog.ToRefUpdate(bu)
	}

	cb := reference.ChainTransactionHooks(u.s.repo.txHook, batch.Callback)
	props, _ := reflog.PropertiesOf(u.s.base)
	var (
		trackedSymref reference.Name
		hasTracked    bool
	)
	prep, cCtx, releaseCoord, prepRes, err := u.s.prepareBatch(
		ctx,
		refUpdates,
		batch.Partial,
		batch.MaxSymrefDepth,
		batch.SkipObjectCheck,
		batch.LockTimeout,
		cb,
		batch.SuppressCommitNote,
		func(preCtx context.Context, baseVal reference.Validator) error {
			var tErr error
			trackedSymref, hasTracked, tErr = reflog.AdmitTrackedSymref(preCtx, batch, props, baseVal)
			return tErr
		},
	)
	if err != nil {
		return reflog.FromRefBatchResult(prepRes), err
	}
	defer releaseCoord()

	nullID := reference.NullID(u.s.repo.format)
	recordAll := RecordHistoryFromContext(cCtx)
	committer, msg, _ := LogMetadataFromContext(cCtx)

	outUpdates := make([]reflog.BatchUpdate, len(batch.Updates))
	for i, bu := range batch.Updates {
		cloned := reflog.CloneBatchUpdate(bu)
		tName := prep.resolvedTargets[i]
		if tName.IsZero() {
			tName = bu.Name
		}
		cur := prep.curStates[i]
		changed := stateChanges(cur.exists, cur.val, cur.broken, bu.New)
		if logIn, hasLog := cloned.Log.Get(); hasLog {
			sample := reflog.Entry{
				OldID:     nullID,
				NewID:     nullID,
				Committer: logIn.Committer,
				Message:   logIn.Message,
			}
			symMsgValid := true
			if symMsg, hasSym := reflog.EffectiveSymrefMessage(logIn); hasSym {
				symSample := sample
				symSample.Message = symMsg
				symName := bu.Name
				if hasTracked {
					symName = trackedSymref
				}
				symMsgValid = reflog.ValidateEntry(u.s.repo.format, symName, symSample, props.MaxEntryBytes) == nil
			}
			if !changed && symMsgValid && reflog.ValidateEntry(u.s.repo.format, bu.Name, sample, props.MaxEntryBytes) == nil {
				cloned.Log = opt.Unset[reflog.Input]()
			}
		} else if changed && !prep.rejected[i] {
			shouldLog := recordAll
			if !shouldLog && u.s.repo.historyPolicy != nil {
				var pErr error
				shouldLog, pErr = u.s.repo.historyPolicy.ShouldLog(cCtx, tName, cur.exists)
				if pErr != nil {
					return reflog.BatchResult{}, pErr
				}
			}
			if shouldLog {
				cloned.Log = opt.Of(reflog.Input{
					Committer: committer,
					Message:   msg,
				})
			}
		}
		outUpdates[i] = cloned
	}

	execBU := u.bu
	if batch.Partial && !batch.SkipObjectCheck && u.s.repo.targetKindRule != nil {
		execBase := u.s.bindPartialTargetKindValidator(batch.Partial, batch.SkipObjectCheck)
		if boundBU, ok := reference.UnwrapAs[reflog.BatchUpdater](execBase); ok {
			execBU = boundBU
		}
	}

	outBatch := batch
	outBatch.Updates = outUpdates
	outBatch.Callback = cb
	return execBU.UpdateWithLog(cCtx, outBatch)
}

func (a repoLogAppender) AppendHistory(ctx context.Context, req reflog.AppendRequest) error {
	if ctx == nil {
		panic("repository: nil context.Context in AppendHistory is misuse")
	}
	r := a.s.repo
	baseVal := reference.ValidatorOf(a.s.base)
	preCtx := context.WithoutCancel(ctx)
	bc, hasBC := reference.UnwrapAs[reference.BatchCoordinator](a.s.base)
	if d, ok := req.LockTimeout.Get(); ok && d < 0 && hasBC {
		if _, _, err := bc.AcquireBatchCoordination(preCtx, req.LockTimeout); err != nil {
			return err
		}
	}
	if err := reference.ValidateName(preCtx, reference.ValidateOpHistory, req.Name, baseVal); err != nil {
		return err
	}
	if req.OldID.IsSet() && req.OldID.Format() != r.format {
		return &reflog.InvalidHistoryEntryError{
			Name:   req.Name,
			Reason: "old ID hash format mismatch",
		}
	}
	if req.NewID.IsSet() && req.NewID.Format() != r.format {
		return &reflog.InvalidHistoryEntryError{
			Name:   req.Name,
			Reason: "new ID hash format mismatch",
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if hasBC {
		var release func()
		var acqErr error
		ctx, release, acqErr = bc.AcquireBatchCoordination(ctx, req.LockTimeout)
		if acqErr != nil {
			return acqErr
		}
		defer release()
	}
	if r.refValidator != nil {
		var newState reference.NewState
		if req.NewID.IsSet() && !req.NewID.IsNull() {
			newState = reference.SetDirect(req.NewID)
		} else {
			newState = reference.Unchanged()
		}
		if err := r.refValidator.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpHistory,
			OriginalName: req.Name,
			TargetName:   req.Name,
			New:          newState,
			NoDeref:      true,
		}); err != nil {
			return wrapValidatorError(ctx, "append-history", []reference.Name{req.Name}, err)
		}
	}

	var checkIDs []object.ID
	if req.OldID.IsSet() && !req.OldID.IsNull() {
		checkIDs = append(checkIDs, req.OldID)
	}
	if req.NewID.IsSet() && !req.NewID.IsNull() {
		checkIDs = append(checkIDs, req.NewID)
	}
	if len(checkIDs) > 0 {
		if FetchOnMiss(ctx) && r.promisorFetcher != nil {
			if err := r.fetchMissingPromisedIDs(ctx, checkIDs); err != nil {
				return err
			}
		}
		localCtx := promisor.WithoutFetch(ctx)
		for _, id := range checkIDs {
			u := reference.Update{Name: req.Name, New: reference.SetDirect(id), NoDeref: true}
			if err := r.checkTargetIDHeld(localCtx, u, id); err != nil {
				return err
			}
		}
	}
	return a.la.AppendHistory(ctx, req)
}

func (im repoLogImporter) ImportHistory(ctx context.Context, name reference.Name, oldestFirst []reflog.Entry) error {
	if ctx == nil {
		panic("repository: nil context.Context in ImportHistory is misuse")
	}
	r := im.s.repo
	baseVal := reference.ValidatorOf(im.s.base)
	if err := reference.ValidateName(context.WithoutCancel(ctx), reference.ValidateOpHistory, name, baseVal); err != nil {
		return err
	}
	for _, e := range oldestFirst {
		if e.OldID.IsSet() && e.OldID.Format() != r.format {
			return &reflog.InvalidHistoryEntryError{
				Name:   name,
				Entry:  e,
				Reason: "old ID hash format mismatch",
			}
		}
		if e.NewID.IsSet() && e.NewID.Format() != r.format {
			return &reflog.InvalidHistoryEntryError{
				Name:   name,
				Entry:  e,
				Reason: "new ID hash format mismatch",
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if bc, ok := reference.UnwrapAs[reference.BatchCoordinator](im.s.base); ok {
		var release func()
		var acqErr error
		ctx, release, acqErr = bc.AcquireBatchCoordination(ctx, opt.Val[time.Duration]{})
		if acqErr != nil {
			return acqErr
		}
		defer release()
	}
	if r.refValidator != nil {
		if err := r.refValidator.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpHistory,
			OriginalName: name,
			TargetName:   name,
			New:          reference.Unchanged(),
			NoDeref:      true,
		}); err != nil {
			return wrapValidatorError(ctx, "import-history", []reference.Name{name}, err)
		}
	}

	var checkIDs []object.ID
	for _, e := range oldestFirst {
		if e.OldID.IsSet() && !e.OldID.IsNull() {
			checkIDs = append(checkIDs, e.OldID)
		}
		if e.NewID.IsSet() && !e.NewID.IsNull() {
			checkIDs = append(checkIDs, e.NewID)
		}
	}
	if len(checkIDs) > 0 {
		if FetchOnMiss(ctx) && r.promisorFetcher != nil {
			if err := r.fetchMissingPromisedIDs(ctx, checkIDs); err != nil {
				return err
			}
		}
		localCtx := promisor.WithoutFetch(ctx)
		for _, id := range checkIDs {
			u := reference.Update{Name: name, New: reference.SetDirect(id), NoDeref: true}
			if err := r.checkTargetIDHeld(localCtx, u, id); err != nil {
				return err
			}
		}
	}
	return im.li.ImportHistory(ctx, name, slices.Clone(oldestFirst))
}

func (d repoLogDeleter) DeleteHistory(ctx context.Context, req reflog.DeleteRequest) (reflog.Result, error) {
	if ctx == nil {
		panic("repository: nil context.Context in DeleteHistory is misuse")
	}
	r := d.s.repo
	baseVal := reference.ValidatorOf(d.s.base)
	preCtx := context.WithoutCancel(ctx)
	bc, hasBC := reference.UnwrapAs[reference.BatchCoordinator](d.s.base)
	if dVal, ok := req.LockTimeout.Get(); ok && dVal < 0 && hasBC {
		if _, _, err := bc.AcquireBatchCoordination(preCtx, req.LockTimeout); err != nil {
			return reflog.Result{}, err
		}
	}
	if err := reference.ValidateName(preCtx, reference.ValidateOpHistory, req.Name, baseVal); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationSyntax(preCtx, req.Name, req.ExpectedRef, baseVal); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationDirectID(r.format, req.Name, req.ExpectedRef); err != nil {
		return reflog.Result{}, err
	}
	if req.ExpectedHistory.IsSet() {
		for _, e := range req.ExpectedHistory.Entries() {
			if (e.OldID.IsSet() && e.OldID.Format() != r.format) || (e.NewID.IsSet() && e.NewID.Format() != r.format) {
				return reflog.Result{}, &reflog.InvalidHistoryEntryError{
					Name:   req.Name,
					Entry:  e,
					Reason: "expected history entry ID hash format mismatch",
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return reflog.Result{}, err
	}
	if hasBC {
		var release func()
		var acqErr error
		ctx, release, acqErr = bc.AcquireBatchCoordination(ctx, req.LockTimeout)
		if acqErr != nil {
			return reflog.Result{}, acqErr
		}
		defer release()
	}

	mutatesRef := req.UpdateTip || req.DeleteRef || req.DeleteRefIfEmpty
	// When no reference.Validator is configured and the delete operation neither
	// updates the tip nor deletes the reference, evaluate predicates directly under
	// the reference store's per-ref lock.
	if r.refValidator == nil && !mutatesRef {
		return d.ld.DeleteHistory(ctx, req)
	}

	rawView := reference.RawView(d.s.base)
	lr, hasLR := reference.UnwrapAs[reflog.Reader](rawView)
	lc, hasLC := reference.UnwrapAs[reflog.Checker](rawView)

	makeLazyBaseRes := func(curRef refCurrentState) func() (*reflog.Result, error) {
		return func() (*reflog.Result, error) {
			var logExists bool
			if hasLC {
				has, hErr := lc.HasHistory(ctx, req.Name)
				if hErr != nil && !errors.Is(hErr, reference.ErrInvalidName) {
					return nil, hErr
				}
				logExists = has
			}
			return &reflog.Result{
				Source:       req.Name,
				OldSourceRef: curRef.val,
				HadSourceRef: curRef.exists && !curRef.broken,
				NewSourceRef: curRef.val,
				HasSourceRef: curRef.exists && !curRef.broken,
				LogExists:    logExists,
			}, nil
		}
	}

	if r.refValidator == nil && req.RemoveAll && req.DeleteRef {
		cur, err := inspectRawRefState(ctx, rawView, req.Name)
		if err != nil {
			return reflog.Result{}, err
		}
		if err := reflog.ValidateDeleteRequest(req, makeLazyBaseRes(cur)); err != nil {
			return reflog.Result{}, err
		}
		if cur.exists {
			delUpdate := reference.Update{Name: req.Name, New: reference.Delete(), NoDeref: true}
			if err := r.checkBatchCheckedOut(ctx, d.s, []reference.Update{delUpdate}, []reference.Name{req.Name}, []refCurrentState{cur}, nil); err != nil {
				return reflog.Result{}, err
			}
		}
		return d.ld.DeleteHistory(ctx, req)
	}

	if !hasLR || !hasLC {
		cur, err := inspectRawRefState(ctx, rawView, req.Name)
		if err != nil {
			return reflog.Result{}, err
		}
		if err := reflog.ValidateDeleteRequest(req, makeLazyBaseRes(cur)); err != nil {
			return reflog.Result{}, err
		}
		return reflog.Result{}, &reference.CapabilityUnavailableError{
			Capability: "reflog.HistoryReader",
			Subject:    "DeleteHistory",
		}
	}

	maxAttempts := 1
	if req.Predicate != nil {
		maxAttempts = maxGuardedHistoryRetries
	}

	for attempt := range maxAttempts {
		curRef, err := inspectRawRefState(ctx, rawView, req.Name)
		if err != nil {
			return reflog.Result{}, err
		}
		logExists, err := lc.HasHistory(ctx, req.Name)
		if err != nil {
			return reflog.Result{}, err
		}
		var entries []reflog.Entry
		if logExists {
			entries, err = lr.History(ctx, req.Name)
			if err != nil {
				return reflog.Result{}, err
			}
		}

		makeBaseRes := func() (*reflog.Result, error) {
			return &reflog.Result{
				Source:       req.Name,
				OldSourceRef: curRef.val,
				HadSourceRef: curRef.exists && !curRef.broken,
				NewSourceRef: curRef.val,
				HasSourceRef: curRef.exists && !curRef.broken,
				LogExists:    logExists,
			}, nil
		}
		if err := reflog.ValidateDeleteRequest(req, makeBaseRes); err != nil {
			return reflog.Result{}, err
		}

		var (
			selectedOrdinals []int
			retained         []reflog.Entry
			willDeleteRef    bool
			willUpdateTip    bool
			newTip           reference.Value
		)
		if req.RemoveAll {
			willDeleteRef = req.DeleteRef && curRef.exists
		} else {
			baseEntries := entries
			if req.Predicate == nil && req.ExpectedHistory.IsSet() {
				baseEntries = req.ExpectedHistory.Entries()
			}
			selectedSet := make(map[int]struct{})
			if req.Predicate != nil {
				for ord, entry := range baseEntries {
					if req.Predicate(ord, entry) {
						selectedSet[ord] = struct{}{}
					}
				}
			} else {
				for _, ord := range req.Ordinals {
					selectedSet[ord] = struct{}{}
				}
			}
			for ord, entry := range baseEntries {
				if _, sel := selectedSet[ord]; sel {
					selectedOrdinals = append(selectedOrdinals, ord)
				} else {
					retained = append(retained, entry)
				}
			}
			if len(selectedOrdinals) > 0 {
				if len(retained) == 0 && req.DeleteRefIfEmpty {
					willDeleteRef = curRef.exists
				} else if req.UpdateTip && len(retained) > 0 && curRef.exists && !curRef.broken && curRef.val.IsDirect() && !retained[0].NewID.IsNull() {
					willUpdateTip = true
					newTip = reference.MustDirect(retained[0].NewID)
				}
			}
		}

		if r.refValidator != nil {
			var oldExp reference.Expectation
			switch {
			case req.ExpectedRef.Kind() != reference.ExpectAnything:
				oldExp = req.ExpectedRef
			case !curRef.exists:
				oldExp = reference.ExpectNoRef()
			case !curRef.broken:
				oldExp = reference.ExpectValue(curRef.val)
			default:
				oldExp = reference.ExpectAny()
			}
			newState := reference.Unchanged()
			if willDeleteRef || req.DeleteRef {
				newState = reference.Delete()
			} else if willUpdateTip {
				newState = reference.SetValue(newTip)
			}
			if err := r.refValidator.Validate(ctx, reference.ValidationRequest{
				Op:           reference.ValidateOpHistory,
				OriginalName: req.Name,
				TargetName:   req.Name,
				Old:          oldExp,
				New:          newState,
				NoDeref:      true,
			}); err != nil {
				return reflog.Result{}, wrapValidatorError(ctx, "delete-history", []reference.Name{req.Name}, err)
			}
			if willDeleteRef || willUpdateTip {
				if err := r.refValidator.Validate(ctx, reference.ValidationRequest{
					Op:           reference.ValidateOpUpdateTarget,
					OriginalName: req.Name,
					TargetName:   req.Name,
					Old:          oldExp,
					New:          newState,
					NoDeref:      true,
				}); err != nil {
					return reflog.Result{}, wrapValidatorError(ctx, "delete-history", []reference.Name{req.Name}, err)
				}
			}
		}

		if willUpdateTip {
			tipID := newTip.TargetID()
			tipUpdate := reference.Update{
				Name:    req.Name,
				New:     reference.SetValue(newTip),
				NoDeref: true,
			}
			if FetchOnMiss(ctx) && r.promisorFetcher != nil {
				if err := r.fetchMissingPromisedIDs(ctx, []object.ID{tipID}); err != nil {
					return reflog.Result{}, err
				}
			}
			localCtx := promisor.WithoutFetch(ctx)
			if err := r.checkTargetIDHeld(localCtx, tipUpdate, tipID); err != nil {
				return reflog.Result{}, err
			}
			if err := r.checkBatchCheckedOut(ctx, d.s, []reference.Update{tipUpdate}, []reference.Name{req.Name}, []refCurrentState{curRef}, nil); err != nil {
				return reflog.Result{}, err
			}
			if err := r.checkTargetObjectKind(localCtx, tipUpdate, 0, req.Name, tipID); err != nil {
				return reflog.Result{}, err
			}
		} else if willDeleteRef {
			delUpdate := reference.Update{
				Name:    req.Name,
				New:     reference.Delete(),
				NoDeref: true,
			}
			if err := r.checkBatchCheckedOut(ctx, d.s, []reference.Update{delUpdate}, []reference.Name{req.Name}, []refCurrentState{curRef}, nil); err != nil {
				return reflog.Result{}, err
			}
		}

		execReq := req
		callerPinnedRef := req.ExpectedRef.Kind() != reference.ExpectAnything
		if req.Predicate != nil {
			execReq.Predicate = nil
			execReq.Ordinals = selectedOrdinals
			execReq.ExpectedHistory = reflog.ExpectState(logExists, entries)
			if execReq.ExpectedRef.Kind() == reference.ExpectAnything {
				switch {
				case !curRef.exists:
					execReq.ExpectedRef = reference.ExpectNoRef()
				case !curRef.broken:
					execReq.ExpectedRef = reference.ExpectValue(curRef.val)
				default:
					execReq.ExpectedRef = reference.ExpectAny()
				}
			}
		}

		res, execErr := d.ld.DeleteHistory(ctx, execReq)
		if execErr == nil {
			return res, nil
		}
		if req.Predicate != nil && attempt+1 < maxAttempts && isRetryableHistoryConflict(execErr, callerPinnedRef) {
			if cErr := ctx.Err(); cErr != nil {
				return reflog.Result{}, cErr
			}
			continue
		}
		return res, execErr
	}

	return reflog.Result{}, &reflog.HistorySelectionChangedError{Name: req.Name}
}

func isRetryableHistoryConflict(err error, callerPinnedRef bool) bool {
	if errors.Is(err, reflog.ErrHistorySelectionChanged) {
		return true
	}
	if !callerPinnedRef {
		if errors.Is(err, reference.ErrWrongOldValue) || errors.Is(err, reference.ErrAlreadyExists) || errors.Is(err, reference.ErrNotExist) {
			return true
		}
	}
	return false
}

func sameRefStoreToken(a, b reference.Store) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return reflect.ValueOf(a).Comparable() && reflect.ValueOf(b).Comparable() && any(a) == any(b)
}

func stripRepoRefStore(s reference.Store, r *Repository, depth int) reference.Store {
	if s == nil || depth > maxRepoUnwrapDepth {
		return s
	}
	if rs, ok := s.(*repoRefStore); ok && rs.repo == r {
		return stripRepoRefStore(rs.base, r, depth+1)
	}
	if su, ok := s.(reference.StoreUnwrapper); ok {
		if inner := su.UnwrapStore(); inner != nil && !sameRefStoreToken(inner, s) {
			stripped := stripRepoRefStore(inner, r, depth+1)
			if !sameRefStoreToken(stripped, inner) {
				if vr, hasVR := s.(reference.ValidatorReporter); hasVR {
					if v := vr.Validator(); v != nil {
						return reference.WrapValidator(stripped, v)
					}
				}
				return stripped
			}
		}
	}
	if du, ok := s.(reference.DecoratorUnwrapper); ok {
		if inner, ok := du.UnwrapDecorator().(reference.Store); ok && inner != nil && !sameRefStoreToken(inner, s) {
			stripped := stripRepoRefStore(inner, r, depth+1)
			if !sameRefStoreToken(stripped, inner) {
				if vr, hasVR := s.(reference.ValidatorReporter); hasVR {
					if v := vr.Validator(); v != nil {
						return reference.WrapValidator(stripped, v)
					}
				}
				return stripped
			}
		}
	}
	return s
}

type activeTransferRepoKey struct{}

func withActiveTransferRepo(ctx context.Context, r *Repository) context.Context {
	return context.WithValue(ctx, activeTransferRepoKey{}, r)
}

func isActiveTransferForRepo(ctx context.Context, r *Repository) bool {
	cur, _ := ctx.Value(activeTransferRepoKey{}).(*Repository)
	return cur != nil && cur == r
}

func (t repoLogTransferrer) TransferHistory(ctx context.Context, req reflog.TransferRequest) (reflog.Result, error) {
	if ctx == nil {
		panic("repository: nil context.Context in TransferHistory is misuse")
	}
	r := t.s.repo
	if isActiveTransferForRepo(ctx, r) {
		return t.lt.TransferHistory(ctx, req)
	}
	baseVal := reference.ValidatorOf(t.s.base)
	preCtx := context.WithoutCancel(ctx)
	bc, hasBC := reference.UnwrapAs[reference.BatchCoordinator](t.s.base)
	if d, ok := req.LockTimeout.Get(); ok && d < 0 && hasBC {
		if _, _, err := bc.AcquireBatchCoordination(preCtx, req.LockTimeout); err != nil {
			return reflog.Result{}, err
		}
	}
	if err := reference.ValidateName(preCtx, reference.ValidateOpHistory, req.Source, baseVal); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateName(preCtx, reference.ValidateOpHistory, req.Destination, baseVal); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationSyntax(preCtx, req.Source, req.OldSource, baseVal); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationDirectID(r.format, req.Source, req.OldSource); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationSyntax(preCtx, req.Destination, req.OldDestination, baseVal); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationDirectID(r.format, req.Destination, req.OldDestination); err != nil {
		return reflog.Result{}, err
	}
	baseProps, _ := reflog.PropertiesOf(t.s.base)
	if _, _, err := reflog.AdmitRetargetSymref(preCtx, req, baseProps, baseVal); err != nil {
		return reflog.Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return reflog.Result{}, err
	}
	if hasBC {
		var release func()
		var acqErr error
		ctx, release, acqErr = bc.AcquireBatchCoordination(ctx, req.LockTimeout)
		if acqErr != nil {
			return reflog.Result{}, acqErr
		}
		defer release()
	}

	execView := reference.Store(t.s)
	execStore := t.s.base
	execTransferrer := t.lt

	ownWT := worktree.OwnUpdateWorktree(ctx)
	if !req.Copy && ownWT != nil && !ownWT.HeadRef().IsZero() {
		wtHead := ownWT.HeadRef()
		wtRefs := ownWT.References()
		if wtRefs != nil {
			tSlot := resolveStoreSlot(t.s, reference.StoreID{}, wtHead.String())
			wtSlot := resolveStoreSlot(wtRefs, reference.StoreID{}, wtHead.String())
			if !wtSlot.Store.IsSet() || tSlot != wtSlot {
				baseWTStore := stripRepoRefStore(wtRefs, r, 0)
				if wtTR, ok := reference.UnwrapAs[reflog.Transferrer](baseWTStore); ok {
					execView = wtRefs
					execStore = baseWTStore
					execTransferrer = wtTR
				}
			}
		}
		props, _ := reflog.PropertiesOf(execStore)
		if !req.RetargetSymref.IsSet() && props.RetargetSymref.IsZero() {
			req.RetargetSymref = opt.Of(wtHead)
		}
	}

	rawView := reference.RawView(execStore)
	srcState, err := inspectRawRefState(ctx, rawView, req.Source)
	if err != nil {
		return reflog.Result{}, err
	}

	props, _ := reflog.PropertiesOf(execStore)
	effRetarget, hasRetarget := reflog.EffectiveRetargetSymref(req, props)
	var symState refCurrentState
	if !req.Copy && hasRetarget {
		symState, err = inspectRawRefState(ctx, rawView, effRetarget)
		if err != nil {
			return reflog.Result{}, err
		}
	}
	willRetargetSymref := !req.Copy &&
		hasRetarget &&
		symState.exists &&
		!symState.broken &&
		symState.val.IsSymbolic() &&
		symState.val.Target() == req.Source

	if r.refValidator != nil {
		if err := r.refValidator.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpHistory,
			OriginalName: req.Source,
			TargetName:   req.Source,
			Old:          req.OldSource,
			New:          reference.Unchanged(),
			NoDeref:      true,
		}); err != nil {
			return reflog.Result{}, wrapValidatorError(ctx, "transfer-history", []reference.Name{req.Source}, err)
		}
		if err := r.refValidator.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpHistory,
			OriginalName: req.Destination,
			TargetName:   req.Destination,
			Old:          req.OldDestination,
			New:          reference.Unchanged(),
			NoDeref:      true,
		}); err != nil {
			return reflog.Result{}, wrapValidatorError(ctx, "transfer-history", []reference.Name{req.Destination}, err)
		}
		if !req.Copy {
			oldExp := req.OldSource
			if oldExp.Kind() == reference.ExpectAnything && srcState.exists && !srcState.broken {
				oldExp = reference.ExpectValue(srcState.val)
			}
			if err := r.refValidator.Validate(ctx, reference.ValidationRequest{
				Op:           reference.ValidateOpUpdateTarget,
				OriginalName: req.Source,
				TargetName:   req.Source,
				Old:          oldExp,
				New:          reference.Delete(),
				NoDeref:      true,
			}); err != nil {
				return reflog.Result{}, wrapValidatorError(ctx, "transfer-history", []reference.Name{req.Source}, err)
			}
		}
		if srcState.exists && !srcState.broken && srcState.val.IsDirect() {
			dstNew := reference.SetValue(srcState.val)
			if err := r.refValidator.Validate(ctx, reference.ValidationRequest{
				Op:           reference.ValidateOpUpdateOperand,
				OriginalName: req.Destination,
				Old:          req.OldDestination,
				New:          dstNew,
				NoDeref:      true,
			}); err != nil {
				return reflog.Result{}, wrapValidatorError(ctx, "transfer-history", []reference.Name{req.Destination}, err)
			}
			if err := r.refValidator.Validate(ctx, reference.ValidationRequest{
				Op:           reference.ValidateOpUpdateTarget,
				OriginalName: req.Destination,
				TargetName:   req.Destination,
				Old:          req.OldDestination,
				New:          dstNew,
				NoDeref:      true,
			}); err != nil {
				return reflog.Result{}, wrapValidatorError(ctx, "transfer-history", []reference.Name{req.Destination}, err)
			}
		}
		if willRetargetSymref {
			symNew := reference.SetSymbolic(req.Destination)
			if err := r.refValidator.Validate(ctx, reference.ValidationRequest{
				Op:           reference.ValidateOpUpdateOperand,
				OriginalName: effRetarget,
				Old:          reference.ExpectTarget(req.Source),
				New:          symNew,
				NoDeref:      true,
			}); err != nil {
				return reflog.Result{}, wrapValidatorError(ctx, "transfer-history", []reference.Name{effRetarget}, err)
			}
			if err := r.refValidator.Validate(ctx, reference.ValidationRequest{
				Op:           reference.ValidateOpUpdateTarget,
				OriginalName: effRetarget,
				TargetName:   effRetarget,
				Old:          reference.ExpectTarget(req.Source),
				New:          symNew,
				NoDeref:      true,
			}); err != nil {
				return reflog.Result{}, wrapValidatorError(ctx, "transfer-history", []reference.Name{effRetarget}, err)
			}
		}
	}

	localCtx := promisor.WithoutFetch(ctx)
	var dstUpdate reference.Update
	var tipID object.ID
	hasDirectSrc := srcState.exists && !srcState.broken && srcState.val.IsDirect()
	if hasDirectSrc {
		tipID = srcState.val.TargetID()
		checkIDs := []object.ID{tipID}
		if lr, hasLR := reference.UnwrapAs[reflog.Reader](rawView); hasLR {
			if lc, hasLC := reference.UnwrapAs[reflog.Checker](rawView); !hasLC {
				entries, hErr := lr.History(ctx, req.Source)
				if hErr != nil {
					return reflog.Result{}, hErr
				}
				for _, e := range entries {
					if e.OldID.IsSet() && !e.OldID.IsNull() {
						checkIDs = append(checkIDs, e.OldID)
					}
					if e.NewID.IsSet() && !e.NewID.IsNull() {
						checkIDs = append(checkIDs, e.NewID)
					}
				}
			} else {
				hasLog, hErr := lc.HasHistory(ctx, req.Source)
				if hErr != nil {
					return reflog.Result{}, hErr
				}
				if hasLog {
					entries, rErr := lr.History(ctx, req.Source)
					if rErr != nil {
						return reflog.Result{}, rErr
					}
					for _, e := range entries {
						if e.OldID.IsSet() && !e.OldID.IsNull() {
							checkIDs = append(checkIDs, e.OldID)
						}
						if e.NewID.IsSet() && !e.NewID.IsNull() {
							checkIDs = append(checkIDs, e.NewID)
						}
					}
				}
			}
		}

		if FetchOnMiss(ctx) && r.promisorFetcher != nil {
			if err := r.fetchMissingPromisedIDs(ctx, checkIDs); err != nil {
				return reflog.Result{}, err
			}
		}
		dstUpdate = reference.Update{
			Name:    req.Destination,
			Old:     req.OldDestination,
			New:     reference.SetValue(srcState.val),
			NoDeref: true,
		}
		for _, id := range checkIDs {
			u := dstUpdate
			if id != tipID {
				u = reference.Update{Name: req.Destination, New: reference.SetDirect(id), NoDeref: true}
			}
			if err := r.checkTargetIDHeld(localCtx, u, id); err != nil {
				return reflog.Result{}, err
			}
		}
	}

	isSymbolicSrc := srcState.exists && !srcState.broken && srcState.val.IsSymbolic()
	if req.Source != req.Destination && !isSymbolicSrc {
		if err := r.checkTransferCheckedOut(ctx, execView, req, srcState, effRetarget, willRetargetSymref); err != nil {
			return reflog.Result{}, err
		}
	}

	if hasDirectSrc {
		if err := r.checkTargetObjectKind(localCtx, dstUpdate, 0, req.Destination, tipID); err != nil {
			return reflog.Result{}, err
		}
	}

	return execTransferrer.TransferHistory(withActiveTransferRepo(ctx, r), req)
}

func (r *Repository) checkTransferCheckedOut(
	ctx context.Context,
	execView reference.Store,
	req reflog.TransferRequest,
	srcState refCurrentState,
	effRetarget reference.Name,
	willRetargetSymref bool,
) error {
	if reference.AllowCheckedOut(ctx) || r.registry == nil {
		return nil
	}
	snap, err := r.snapshotCheckedOut(ctx)
	if err != nil || len(snap.worktrees) == 0 {
		return err
	}

	viewFB := viewFallbackIDForSnapshot(ctx, execView, snap)
	srcKey := resolveStoreSlot(execView, viewFB, req.Source.String())
	dstKey := resolveStoreSlot(execView, viewFB, req.Destination.String())
	var symKey reference.SlotIdentity
	if willRetargetSymref {
		symKey = resolveStoreSlot(execView, viewFB, effRetarget.String())
	}

	// 1. Removing Source on rename (!req.Copy).
	if !req.Copy && srcState.exists {
		srcDelUpdate := reference.Update{
			Name:    req.Source,
			Old:     req.OldSource,
			New:     reference.Delete(),
			NoDeref: true,
		}
		for _, wp := range snap.worktrees {
			reason, protected := wp.protectedKeys[srcKey]
			if !protected {
				continue
			}
			if !isOwnUpdateForProtection(ctx, wp) {
				return &CheckedOutBranchError{
					Update:       srcDelUpdate,
					WorktreeID:   wp.wt.ID(),
					WorktreePath: wp.wt.Path(),
					Reason:       reason,
				}
			}
			// Own rename of a HEAD-chain leaf must retarget the immediate symbolic
			// reference pointing to Source.
			if wp.hasHeadLeaf && srcKey == wp.headLeafKey {
				if !willRetargetSymref || symKey != wp.headLeafPredKey {
					return &CheckedOutBranchError{
						Update:       srcDelUpdate,
						WorktreeID:   wp.wt.ID(),
						WorktreePath: wp.wt.Path(),
						Reason:       fmt.Sprintf("own rename of checked-out branch %q must retarget %q", req.Source, wp.headLeafPredKey.FullName),
					}
				}
			}
		}
	}

	// 2. Installing Destination (and cross-worktree HEAD-chain collision when own rename retargets a chain member).
	if srcState.exists && !srcState.broken && srcState.val.IsDirect() {
		dstSetUpdate := reference.Update{
			Name:    req.Destination,
			Old:     req.OldDestination,
			New:     reference.SetValue(srcState.val),
			NoDeref: true,
		}
		for wpIdx, wp := range snap.worktrees {
			if willRetargetSymref {
				if _, inChain := wp.headChainKeys[symKey]; inChain {
					for otherIdx, otherWP := range snap.worktrees {
						if otherIdx == wpIdx {
							continue
						}
						if _, taken := otherWP.checkedOutLeaves[dstKey]; taken {
							return &CheckedOutBranchError{
								Update:       dstSetUpdate,
								WorktreeID:   otherWP.wt.ID(),
								WorktreePath: otherWP.wt.Path(),
								Reason:       fmt.Sprintf("branch %q is already checked out in another worktree", req.Destination),
							}
						}
					}
				}
			}
			if reason, protected := wp.protectedKeys[dstKey]; protected {
				if !isOwnUpdateForProtection(ctx, wp) || req.Source != req.Destination {
					return &CheckedOutBranchError{
						Update:       dstSetUpdate,
						WorktreeID:   wp.wt.ID(),
						WorktreePath: wp.wt.Path(),
						Reason:       reason,
					}
				}
			}
		}
	}
	return nil
}

func inspectRawRefState(ctx context.Context, rawView reference.Store, name reference.Name) (refCurrentState, error) {
	if rawView == nil {
		return refCurrentState{}, nil
	}
	val, err := rawView.Lookup(ctx, name)
	if err != nil {
		if errors.Is(err, reference.ErrNotExist) {
			return refCurrentState{}, nil
		}
		if errors.Is(err, reference.ErrCorrupt) {
			return refCurrentState{exists: true, broken: true}, nil
		}
		return refCurrentState{}, err
	}
	return refCurrentState{val: val, exists: true}, nil
}
