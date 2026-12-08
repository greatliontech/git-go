package namespace

import (
	"context"
	"errors"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"slices"
)

func (ns *namespacedStore) tenantReflogProperties() reflog.Properties {
	p, ok := reflog.PropertiesOf(ns.rawBase)
	if !ok {
		return reflog.Properties{}
	}
	if !p.TrackedSymref.IsZero() {
		if rel, ok := ns.stripValidName(p.TrackedSymref.String()); ok {
			p.TrackedSymref = rel
		} else {
			p.TrackedSymref = reference.Name{}
		}
	}
	if !p.RetargetSymref.IsZero() {
		if rel, ok := ns.stripValidName(p.RetargetSymref.String()); ok {
			p.RetargetSymref = rel
		} else {
			p.RetargetSymref = reference.Name{}
		}
	}
	return p
}

type namespacedReflogPropertyReporter struct {
	ns *namespacedStore
}

func (p namespacedReflogPropertyReporter) ReflogProperties() reflog.Properties {
	return p.ns.tenantReflogProperties()
}

func appendHistoryCapabilities(caps []any, ns *namespacedStore) []any {
	if _, hasPR := reference.UnwrapAs[reflog.PropertyReporter](ns.rawBase); hasPR {
		caps = append(caps, namespacedReflogPropertyReporter{ns: ns})
	}
	lr, hasLR := reference.UnwrapAs[reflog.Reader](ns.rawBase)
	lc, hasLC := reference.UnwrapAs[reflog.Checker](ns.rawBase)
	ll, hasLL := reference.UnwrapAs[reflog.Lister](ns.rawBase)
	bu, hasBU := reference.UnwrapAs[reflog.BatchUpdater](ns.rawBase)
	la, hasLA := reference.UnwrapAs[reflog.Appender](ns.rawBase)
	ld, hasLD := reference.UnwrapAs[reflog.Deleter](ns.rawBase)
	lt, hasLT := reference.UnwrapAs[reflog.Transferrer](ns.rawBase)
	li, hasLI := reference.UnwrapAs[reflog.Importer](ns.rawBase)

	if hasLR && hasLC && hasLL && hasBU && hasLA && hasLD && hasLT && hasLI {
		return append(caps, &namespacedHistoryStore{
			namespacedHistoryReader: namespacedHistoryReader{
				namespacedLogReader:  namespacedLogReader{ns: ns, lr: lr},
				namespacedLogChecker: namespacedLogChecker{ns: ns, lc: lc},
				namespacedLogLister:  namespacedLogLister{ns: ns, ll: ll},
			},
			namespacedBatchUpdater:   namespacedBatchUpdater{ns: ns, bu: bu},
			namespacedLogAppender:    namespacedLogAppender{ns: ns, la: la},
			namespacedLogDeleter:     namespacedLogDeleter{ns: ns, ld: ld},
			namespacedLogTransferrer: namespacedLogTransferrer{ns: ns, lt: lt},
			namespacedLogImporter:    namespacedLogImporter{ns: ns, li: li},
		})
	}
	if hasLR && hasLC && hasLL {
		caps = append(caps, &namespacedHistoryReader{
			namespacedLogReader:  namespacedLogReader{ns: ns, lr: lr},
			namespacedLogChecker: namespacedLogChecker{ns: ns, lc: lc},
			namespacedLogLister:  namespacedLogLister{ns: ns, ll: ll},
		})
	} else {
		if hasLR {
			caps = append(caps, namespacedLogReader{ns: ns, lr: lr})
		}
		if hasLC {
			caps = append(caps, namespacedLogChecker{ns: ns, lc: lc})
		}
		if hasLL {
			caps = append(caps, namespacedLogLister{ns: ns, ll: ll})
		}
	}
	if hasBU {
		caps = append(caps, namespacedBatchUpdater{ns: ns, bu: bu})
	}
	if hasLA {
		caps = append(caps, namespacedLogAppender{ns: ns, la: la})
	}
	if hasLD {
		caps = append(caps, namespacedLogDeleter{ns: ns, ld: ld})
	}
	if hasLT {
		caps = append(caps, namespacedLogTransferrer{ns: ns, lt: lt})
	}
	if hasLI {
		caps = append(caps, namespacedLogImporter{ns: ns, li: li})
	}
	return caps
}

type namespacedHistoryReader struct {
	namespacedLogReader
	namespacedLogChecker
	namespacedLogLister
}

type namespacedHistoryStore struct {
	namespacedHistoryReader
	namespacedBatchUpdater
	namespacedLogAppender
	namespacedLogDeleter
	namespacedLogTransferrer
	namespacedLogImporter
}

var _ reflog.Store = (*namespacedHistoryStore)(nil)

type namespacedBatchUpdater struct {
	ns *namespacedStore
	bu reflog.BatchUpdater
}

func (a namespacedBatchUpdater) UpdateWithLog(ctx context.Context, batch reflog.Batch) (reflog.BatchResult, error) {
	if ctx == nil {
		panic("namespace: nil context.Context in UpdateWithLog is misuse")
	}
	props := a.ns.tenantProperties()
	reflogProps := a.ns.tenantReflogProperties()
	if vb, ok := a.ns.rawBase.(reference.ValidatorBindable); ok {
		bound := vb.WithValidator(&namespaceBackingValidator{ns: a.ns})
		if boundBU, ok := reference.UnwrapAs[reflog.BatchUpdater](bound); ok {
			return a.updateWithLogViaBoundValidator(ctx, boundBU, batch, reflogProps)
		}
	}
	plainUpdates := make([]reference.Update, len(batch.Updates))
	for i, u := range batch.Updates {
		plainUpdates[i] = reflog.ToRefUpdate(u)
	}
	probeCtx := context.WithoutCancel(ctx)
	if err := reference.ValidateBatchOperandNames(ctx, plainUpdates, a.ns.v, func(raw string) (bool, error) {
		return a.ns.isBrokenStored(probeCtx, raw)
	}); err != nil {
		return reflog.BatchResult{}, err
	}
	trackedSymref, hasTracked, err := reflog.AdmitTrackedSymref(ctx, batch, reflogProps, a.ns.v)
	if err != nil {
		return reflog.BatchResult{}, err
	}
	return a.updateWithLogViaSnapshot(ctx, batch, plainUpdates, props, reflogProps, trackedSymref, hasTracked)
}

func (a namespacedBatchUpdater) updateWithLogViaBoundValidator(
	ctx context.Context,
	boundBU reflog.BatchUpdater,
	batch reflog.Batch,
	reflogProps reflog.Properties,
) (reflog.BatchResult, error) {
	origPlain := make([]reference.Update, len(batch.Updates))
	prefPlain := make([]reference.Update, len(batch.Updates))
	prefUpdates := make([]reflog.BatchUpdate, len(batch.Updates))
	for i, u := range batch.Updates {
		origPlain[i] = reflog.ToRefUpdate(u)
		pu := reference.CloneUpdate(reflog.ToRefUpdate(u))
		pu.Name = a.ns.prefixRaw(u.Name.String())
		pu.Old = a.ns.prefixExpectationPreservingWireInvalid(u.Old)
		pu.New = a.ns.prefixNewStatePreservingWireInvalid(u.New)
		prefPlain[i] = pu
		prefUpdates[i] = reflog.BatchUpdate{
			Name:    pu.Name,
			Old:     pu.Old,
			New:     pu.New,
			NoDeref: pu.NoDeref,
			Log:     u.Log,
		}
	}

	backingBatch := batch
	backingBatch.Updates = prefUpdates
	if symOverride, hasSymOverride := batch.TrackedSymref.Get(); hasSymOverride {
		if symOverride.IsZero() {
			backingBatch.TrackedSymref = opt.Of(reference.Name{})
		} else if _, wErr := reference.NewName(symOverride.String()); wErr != nil {
			backingBatch.TrackedSymref = opt.Of(symOverride)
		} else {
			backingBatch.TrackedSymref = opt.Of(a.ns.prefixRaw(symOverride.String()))
		}
	} else if reflogProps.TrackedSymref.IsZero() {
		backingBatch.TrackedSymref = opt.Of(reference.Name{})
	} else {
		backingBatch.TrackedSymref = opt.Unset[reference.Name]()
	}
	if batch.Callback != nil {
		backingBatch.Callback = reference.WrapTransactionHook(batch.Callback, func(cbCtx context.Context, ev reference.TransactionEvent) error {
			scrubbedEv, sErr := a.ns.scrubTransactionEvent(cbCtx, ev, origPlain, prefPlain)
			if sErr != nil {
				return sErr
			}
			return batch.Callback.OnTransaction(cbCtx, scrubbedEv)
		})
	}

	res, err := boundBU.UpdateWithLog(ctx, backingBatch)
	if sErr := a.ns.scrubReflogBatchResult(ctx, &res, origPlain, prefPlain); sErr != nil && err == nil {
		return res, sErr
	}
	if err != nil {
		return res, a.ns.scrubBatchError(ctx, err, origPlain, prefPlain, nil)
	}
	return res, nil
}

func (a namespacedBatchUpdater) updateWithLogViaSnapshot(
	ctx context.Context,
	batch reflog.Batch,
	plainUpdates []reference.Update,
	props reference.StoreProperties,
	reflogProps reflog.Properties,
	trackedSymref reference.Name,
	hasTracked bool,
) (reflog.BatchResult, error) {
	if err := checkContext(ctx); err != nil {
		return reflog.BatchResult{}, err
	}
	var sess *reference.TransactionSession
	sess, ctx = reference.EnsureTransactionSession(ctx, reflog.ToRefBatch(batch))
	if res, err := sess.Preparing(ctx, "namespace-update-preparing"); err != nil {
		return reflog.BatchResult{NotificationErr: res.NotificationErr}, err
	}

	for attempt := range maxCASRetryAttempts {
		existing, rawRecs, sErr := a.ns.snapshotTenantForPlan(ctx, plainUpdates, trackedSymref)
		if sErr != nil {
			noteErr := sess.AbortInitial(ctx)
			return reflog.BatchResult{NotificationErr: noteErr}, sErr
		}

		planned, planErr := reflog.PlanBatchLogs(ctx, a.ns.Format(), props, reflogProps, existing, batch, a.ns.v, nil)
		if planErr != nil {
			noteErr := sess.AbortInitial(ctx)
			return reflog.BatchResult{NotificationErr: noteErr}, planErr
		}

		var subUpdates []reflog.BatchUpdate
		var subPlain []reference.Update
		var subOrigIdx []int
		for i, u := range batch.Updates {
			if planned.Outcomes[i].Rejected {
				continue
			}
			tStr := planned.Outcomes[i].Target.String()
			var pinnedOld reference.Expectation
			if rec, exists := rawRecs[tStr]; exists {
				switch {
				case rec.rawBroken || rec.rawValue.IsZero():
					pinnedOld = reference.ExpectAny()
				case rec.rawValue.IsDirect():
					pinnedOld = reference.ExpectID(rec.rawValue.TargetID())
				default:
					pinnedOld = reference.ExpectTarget(rec.rawValue.Target())
				}
			} else {
				pinnedOld = reference.ExpectNoRef()
			}
			subName := a.ns.prefixRaw(tStr)
			noDeref := true
			if u.New.Kind() == reference.UpdateUnchanged && !u.NoDeref {
				subName = a.ns.prefixRaw(u.Name.String())
				noDeref = false
			}
			su := reference.Update{
				Name:    subName,
				Old:     pinnedOld,
				New:     a.ns.prefixNewStatePreservingWireInvalid(u.New),
				NoDeref: noDeref,
			}
			subPlain = append(subPlain, su)
			subUpdates = append(subUpdates, reflog.BatchUpdate{
				Name:    su.Name,
				Old:     su.Old,
				New:     su.New,
				NoDeref: su.NoDeref,
				Log:     u.Log,
			})
			subOrigIdx = append(subOrigIdx, i)
		}

		if len(subUpdates) == 0 {
			if res, err := sess.Prepared(ctx, planned.TxUpdates, nil, nil, "namespace-update-prepared", nil); err != nil {
				return reflog.BatchResult{NotificationErr: res.NotificationErr}, err
			}
			noteErr := sess.Commit(ctx, planned.TxUpdates)
			return reflog.BatchResult{
				Profile:         planned.Profile,
				Outcomes:        planned.Outcomes,
				Effects:         planned.Effects,
				NotificationErr: noteErr,
			}, nil
		}

		var prefTracked reference.Name
		if hasTracked {
			prefTracked = a.ns.prefixRaw(trackedSymref.String())
		}
		var prepNoteErr error
		subBatch := reflog.Batch{
			Updates:            subUpdates,
			MaxSymrefDepth:     batch.MaxSymrefDepth,
			TrackedSymref:      opt.Of(prefTracked),
			LockTimeout:        batch.LockTimeout,
			SkipObjectCheck:    batch.SkipObjectCheck,
			SuppressCommitNote: true,
		}
		if batch.Callback != nil {
			subBatch.Callback = reference.TransactionHookFunc(func(cbCtx context.Context, ev reference.TransactionEvent) error {
				if ev.Phase != reference.PhasePrepared {
					return nil
				}
				held := make([]string, len(ev.HeldLocks))
				for i, h := range ev.HeldLocks {
					held[i] = a.ns.scrubPathOrSubject(h)
				}
				if err := batch.Callback.OnTransaction(cbCtx, reference.TransactionEvent{
					Phase:       reference.PhasePrepared,
					Updates:     reference.CloneTransactionUpdates(planned.TxUpdates),
					HeldLocks:   held,
					LayoutUnits: ev.LayoutUnits,
				}); err != nil {
					prepNoteErr = sess.Abort(cbCtx, planned.TxUpdates)
					return err
				}
				if err := checkContext(cbCtx); err != nil {
					prepNoteErr = sess.Abort(cbCtx, planned.TxUpdates)
					return err
				}
				return nil
			})
		}

		subRes, subErr := a.bu.UpdateWithLog(reference.WithoutTransactionSession(ctx), subBatch)
		if subErr != nil {
			var hr *reference.HookRefusedError
			if errors.As(subErr, &hr) && hr.Phase == reference.PhasePrepared {
				cp := *hr
				if prepNoteErr != nil && cp.NotificationErr == nil {
					cp.NotificationErr = prepNoteErr
				}
				return reflog.BatchResult{NotificationErr: cp.NotificationErr}, &cp
			}
			committedSub := make([]bool, len(subUpdates))
			anyCommitted := false
			for k := range subUpdates {
				if k < len(subRes.Outcomes) && subRes.Outcomes[k].Applied {
					committedSub[k] = true
					anyCommitted = true
				}
			}
			for _, au := range rawAppliedFromError(subErr) {
				for k := range subPlain {
					if subPlain[k].Name == au.Name {
						committedSub[k] = true
						anyCommitted = true
						break
					}
				}
			}
			if !anyCommitted && isPinnedSnapshotCASRace(subErr) {
				if attempt+1 < maxCASRetryAttempts {
					continue
				}
				noteErr := sess.Abort(ctx, planned.TxUpdates)
				return reflog.BatchResult{NotificationErr: noteErr}, a.ns.makeCASExhaustedError(subErr, plainUpdates, subOrigIdx)
			}
			scrubbed := a.ns.scrubBatchError(ctx, subErr, plainUpdates, subPlain, subOrigIdx)
			noteErr := sess.Abort(ctx, planned.TxUpdates)
			if prepNoteErr != nil && noteErr == nil {
				noteErr = prepNoteErr
			}
			if anyCommitted {
				curOutcomes := slices.Clone(planned.Outcomes)
				for i := range curOutcomes {
					curOutcomes[i].Applied = false
				}
				for k, ok := range committedSub {
					if ok && k < len(subOrigIdx) {
						curOutcomes[subOrigIdx[k]].Applied = true
					}
				}
				return reflog.BatchResult{
					Profile:         planned.Profile,
					Outcomes:        curOutcomes,
					Effects:         planned.Effects,
					NotificationErr: noteErr,
				}, scrubbed
			}
			return reflog.BatchResult{NotificationErr: noteErr}, scrubbed
		}

		noteErr := sess.Commit(ctx, planned.TxUpdates)
		return reflog.BatchResult{
			Profile:         planned.Profile,
			Outcomes:        planned.Outcomes,
			Effects:         planned.Effects,
			NotificationErr: noteErr,
		}, nil
	}

	noteErr := sess.AbortInitial(ctx)
	return reflog.BatchResult{NotificationErr: noteErr}, &reference.LockHeldError{Resource: "namespace-cas-retry"}
}

type namespacedLogReader struct {
	ns *namespacedStore
	lr reflog.Reader
}

func (a namespacedLogReader) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	if ctx == nil {
		panic("namespace: nil context.Context in History is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, name, a.ns.v); err != nil {
		return nil, err
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	entries, err := a.lr.History(ctx, a.ns.prefixRaw(name.String()))
	if err != nil {
		return nil, a.ns.scrubError(err)
	}
	return entries, nil
}

type namespacedLogChecker struct {
	ns *namespacedStore
	lc reflog.Checker
}

func (a namespacedLogChecker) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	if ctx == nil {
		panic("namespace: nil context.Context in HasHistory is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, name, a.ns.v); err != nil {
		return false, err
	}
	if err := checkContext(ctx); err != nil {
		return false, err
	}
	exists, err := a.lc.HasHistory(ctx, a.ns.prefixRaw(name.String()))
	if err != nil {
		return false, a.ns.scrubError(err)
	}
	return exists, nil
}

type namespacedLogLister struct {
	ns *namespacedStore
	ll reflog.Lister
}

func (a namespacedLogLister) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	if ctx == nil {
		panic("namespace: nil context.Context in HistoryNames is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	names, err := a.ll.HistoryNames(ctx)
	if err != nil {
		return nil, a.ns.scrubError(err)
	}
	var out []reference.Name
	for _, full := range names {
		relName, ok := a.ns.stripValidName(full.String())
		if !ok {
			continue
		}
		inc, iErr := reflog.IncludeInHistoryNames(ctx, relName, a.ns.v)
		if iErr != nil {
			return nil, iErr
		}
		if inc {
			out = append(out, relName)
		}
	}
	return out, nil
}

type namespacedLogAppender struct {
	ns *namespacedStore
	la reflog.Appender
}

func (a namespacedLogAppender) AppendHistory(ctx context.Context, req reflog.AppendRequest) error {
	if ctx == nil {
		panic("namespace: nil context.Context in AppendHistory is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Name, a.ns.v); err != nil {
		return err
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	la := a.la
	if vb, ok := a.ns.rawBase.(reference.ValidatorBindable); ok {
		if boundLA, ok := reference.UnwrapAs[reflog.Appender](vb.WithValidator(&namespaceBackingValidator{ns: a.ns})); ok {
			la = boundLA
		}
	}
	backingReq := req
	backingReq.Name = a.ns.prefixRaw(req.Name.String())
	return a.ns.scrubError(la.AppendHistory(ctx, backingReq))
}

type namespacedLogImporter struct {
	ns *namespacedStore
	li reflog.Importer
}

func (a namespacedLogImporter) ImportHistory(ctx context.Context, name reference.Name, oldestFirst []reflog.Entry) error {
	if ctx == nil {
		panic("namespace: nil context.Context in ImportHistory is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, name, a.ns.v); err != nil {
		return err
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	li := a.li
	if vb, ok := a.ns.rawBase.(reference.ValidatorBindable); ok {
		if boundLI, ok := reference.UnwrapAs[reflog.Importer](vb.WithValidator(&namespaceBackingValidator{ns: a.ns})); ok {
			li = boundLI
		}
	}
	return a.ns.scrubError(li.ImportHistory(ctx, a.ns.prefixRaw(name.String()), oldestFirst))
}

type namespacedLogDeleter struct {
	ns *namespacedStore
	ld reflog.Deleter
}

func (a namespacedLogDeleter) DeleteHistory(ctx context.Context, req reflog.DeleteRequest) (reflog.Result, error) {
	if ctx == nil {
		panic("namespace: nil context.Context in DeleteHistory is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Name, a.ns.v); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationSyntax(ctx, req.Name, req.ExpectedRef, a.ns.v); err != nil {
		return reflog.Result{}, err
	}

	if vb, ok := a.ns.rawBase.(reference.ValidatorBindable); ok {
		bound := vb.WithValidator(&namespaceBackingValidator{ns: a.ns})
		if boundLD, ok := reference.UnwrapAs[reflog.Deleter](bound); ok {
			backingReq := req
			backingReq.Name = a.ns.prefixRaw(req.Name.String())
			backingReq.ExpectedRef = a.ns.prefixExpectationPreservingWireInvalid(req.ExpectedRef)
			res, err := boundLD.DeleteHistory(ctx, backingReq)
			a.ns.scrubHistoryResult(ctx, &res)
			if err != nil {
				return res, a.ns.scrubBatchError(ctx, err, nil, nil, nil)
			}
			return res, nil
		}
	}

	return a.deleteHistoryViaCustomProvider(ctx, req)
}

func (a namespacedLogDeleter) deleteHistoryViaCustomProvider(ctx context.Context, req reflog.DeleteRequest) (reflog.Result, error) {
	if err := checkContext(ctx); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationDirectID(a.ns.Format(), req.Name, req.ExpectedRef); err != nil {
		return reflog.Result{}, err
	}
	curEntry, curExists, rawVal, iErr := a.ns.inspectTenantHistoryRef(ctx, req.Name)
	if iErr != nil {
		return reflog.Result{}, iErr
	}
	makeBaseResult := func() (*reflog.Result, error) {
		var logExists bool
		if lc, ok := reference.UnwrapAs[reflog.Checker](a.ns.rawBase); ok {
			has, hErr := lc.HasHistory(ctx, a.ns.prefixRaw(req.Name.String()))
			if hErr != nil && !errors.Is(hErr, reference.ErrInvalidName) {
				return nil, a.ns.scrubError(hErr)
			}
			logExists = has
		}
		return &reflog.Result{
			Source:       req.Name,
			OldSourceRef: curEntry.Value,
			HadSourceRef: curExists && !curEntry.Broken,
			NewSourceRef: curEntry.Value,
			HasSourceRef: curExists && !curEntry.Broken,
			LogExists:    logExists,
		}, nil
	}
	if err := reflog.ValidateDeleteRequest(req, makeBaseResult); err != nil {
		return reflog.Result{}, err
	}

	for attempt := range maxCASRetryAttempts {
		if attempt > 0 {
			var rErr error
			curEntry, curExists, rawVal, rErr = a.ns.inspectTenantHistoryRef(ctx, req.Name)
			if rErr != nil {
				return reflog.Result{}, rErr
			}
		}
		if err := reference.CheckExpectation(req.Name, req.ExpectedRef, curEntry, curExists, a.ns.Format(), nil, 0); err != nil {
			if !req.ExpectedHistory.IsSet() || errors.Is(err, reference.ErrInvalidNewValue) || errors.Is(err, reference.ErrCorrupt) {
				return reflog.Result{}, err
			}
		}
		if a.ns.v != nil && ((req.RemoveAll && req.DeleteRef) || req.DeleteRefIfEmpty || req.UpdateTip) {
			exp := req.ExpectedRef
			newState := reference.Unchanged()
			if (req.RemoveAll && req.DeleteRef) || req.DeleteRefIfEmpty {
				newState = reference.Delete()
			} else if req.UpdateTip && curExists && !curEntry.Broken && curEntry.Value.IsDirect() {
				newState = reference.SetValue(curEntry.Value)
			}
			if vErr := a.ns.v.Validate(ctx, reference.ValidationRequest{
				Op:              reference.ValidateOpUpdateTarget,
				OriginalName:    req.Name,
				TargetName:      req.Name,
				Old:             exp,
				New:             newState,
				NoDeref:         true,
				SkipObjectCheck: true,
			}); vErr != nil {
				return reflog.Result{}, vErr
			}
		}

		backingReq := req
		backingReq.Name = a.ns.prefixRaw(req.Name.String())
		backingReq.ExpectedRef = a.ns.prefixExpectationPreservingWireInvalid(req.ExpectedRef)
		if backingReq.UpdateTip && curExists && curEntry.Broken {
			backingReq.UpdateTip = false
		}
		pinned := false
		if backingReq.ExpectedRef.Kind() == reference.ExpectAnything && curExists && !rawVal.IsZero() {
			if rawVal.IsDirect() {
				backingReq.ExpectedRef = reference.ExpectID(rawVal.TargetID())
			} else {
				backingReq.ExpectedRef = reference.ExpectTarget(rawVal.Target())
			}
			pinned = true
		}

		res, err := a.ld.DeleteHistory(ctx, backingReq)
		a.ns.scrubHistoryResult(ctx, &res)
		if err != nil {
			if pinned && isPinnedSnapshotCASRace(err) {
				if attempt+1 < maxCASRetryAttempts {
					continue
				}
				return res, &reference.LockHeldError{
					Resource: req.Name.String(),
					Name:     req.Name,
				}
			}
			return res, a.ns.scrubBatchError(ctx, err, nil, nil, nil)
		}
		return res, nil
	}
	return reflog.Result{}, &reference.LockHeldError{
		Resource: req.Name.String(),
		Name:     req.Name,
	}
}

type namespacedLogTransferrer struct {
	ns *namespacedStore
	lt reflog.Transferrer
}

func (a namespacedLogTransferrer) TransferHistory(ctx context.Context, req reflog.TransferRequest) (reflog.Result, error) {
	if ctx == nil {
		panic("namespace: nil context.Context in TransferHistory is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Source, a.ns.v); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Destination, a.ns.v); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationSyntax(ctx, req.Source, req.OldSource, a.ns.v); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationSyntax(ctx, req.Destination, req.OldDestination, a.ns.v); err != nil {
		return reflog.Result{}, err
	}
	reflogProps := a.ns.tenantReflogProperties()
	retargetSymref, hasRetarget, err := reflog.AdmitRetargetSymref(ctx, req, reflogProps, a.ns.v)
	if err != nil {
		return reflog.Result{}, err
	}

	var prefRetarget reference.Name
	if hasRetarget {
		prefRetarget = a.ns.prefixRaw(retargetSymref.String())
	}
	backingReq := req
	backingReq.Source = a.ns.prefixRaw(req.Source.String())
	backingReq.Destination = a.ns.prefixRaw(req.Destination.String())
	backingReq.OldSource = a.ns.prefixExpectationPreservingWireInvalid(req.OldSource)
	backingReq.OldDestination = a.ns.prefixExpectationPreservingWireInvalid(req.OldDestination)
	backingReq.RetargetSymref = opt.Of(prefRetarget)

	if vb, ok := a.ns.rawBase.(reference.ValidatorBindable); ok {
		bound := vb.WithValidator(&namespaceBackingValidator{ns: a.ns})
		if boundLT, ok := reference.UnwrapAs[reflog.Transferrer](bound); ok {
			res, tErr := boundLT.TransferHistory(ctx, backingReq)
			a.ns.scrubHistoryResult(ctx, &res)
			if tErr != nil {
				return res, a.ns.scrubTransferError(ctx, tErr, req)
			}
			return res, nil
		}
	}

	return a.transferHistoryViaCustomProvider(ctx, req, backingReq, reflogProps, retargetSymref, hasRetarget)
}

func (a namespacedLogTransferrer) transferHistoryViaCustomProvider(
	ctx context.Context,
	origReq, backingReq reflog.TransferRequest,
	reflogProps reflog.Properties,
	retargetSymref reference.Name,
	hasRetarget bool,
) (reflog.Result, error) {
	if err := checkContext(ctx); err != nil {
		return reflog.Result{}, err
	}
	if origReq.Source == origReq.Destination {
		preCur, preExists, _, pErr := a.ns.inspectTenantHistoryRef(ctx, origReq.Source)
		if pErr != nil {
			return reflog.Result{}, pErr
		}
		var preLog bool
		if lc, ok := reference.UnwrapAs[reflog.Checker](a.ns.rawBase); ok {
			has, hErr := lc.HasHistory(ctx, backingReq.Source)
			if hErr != nil && !errors.Is(hErr, reference.ErrInvalidName) {
				return reflog.Result{}, a.ns.scrubError(hErr)
			}
			preLog = has
		}
		preRes := reflog.Result{
			Source:       origReq.Source,
			Destination:  origReq.Destination,
			OldSourceRef: preCur.Value,
			HadSourceRef: preExists && !preCur.Broken,
			NewSourceRef: preCur.Value,
			HasSourceRef: preExists && !preCur.Broken,
			OldDestRef:   preCur.Value,
			HadDestRef:   preExists && !preCur.Broken,
			NewDestRef:   preCur.Value,
			HasDestRef:   preExists && !preCur.Broken,
			LogExists:    preLog,
		}
		return reflog.Result{}, &reflog.InvalidHistoryOpError{
			Name:   origReq.Source,
			Reason: "source and destination names are equal",
			Result: &preRes,
		}
	}
	format := a.ns.Format()
	if err := reference.ValidateExpectationDirectID(format, origReq.Source, origReq.OldSource); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationDirectID(format, origReq.Destination, origReq.OldDestination); err != nil {
		return reflog.Result{}, err
	}
	checkSymref := !origReq.Copy && hasRetarget && retargetSymref != origReq.Destination
	if err := reflog.ValidateTransferSampleEntry(format, reflogProps.MaxEntryBytes, format, reflogProps.MaxEntryBytes, origReq, retargetSymref, checkSymref, false, nil); err != nil {
		return reflog.Result{}, err
	}

	for attempt := range maxCASRetryAttempts {
		if err := checkContext(ctx); err != nil {
			return reflog.Result{}, err
		}
		srcEntry, srcExists, _, sErr := a.ns.inspectTenantHistoryRef(ctx, origReq.Source)
		if sErr != nil {
			return reflog.Result{}, sErr
		}
		dstEntry, dstExists, _, dErr := a.ns.inspectTenantHistoryRef(ctx, origReq.Destination)
		if dErr != nil {
			return reflog.Result{}, dErr
		}
		if !srcExists {
			return reflog.Result{}, &reference.NotExistError{Name: origReq.Source}
		}
		if srcEntry.Broken {
			return reflog.Result{}, &reference.CorruptError{
				Location: origReq.Source.String(),
				Detail:   srcEntry.BrokenDetail,
			}
		}
		if srcEntry.Value.IsSymbolic() {
			var dstHadLog bool
			if lc, ok := reference.UnwrapAs[reflog.Checker](a.ns.rawBase); ok {
				has, hErr := lc.HasHistory(ctx, backingReq.Destination)
				if hErr != nil && !errors.Is(hErr, reference.ErrInvalidName) {
					return reflog.Result{}, a.ns.scrubError(hErr)
				}
				dstHadLog = has
			}
			baseRes := reflog.Result{
				Source:       origReq.Source,
				Destination:  origReq.Destination,
				OldSourceRef: srcEntry.Value,
				HadSourceRef: true,
				NewSourceRef: srcEntry.Value,
				HasSourceRef: true,
				OldDestRef:   dstEntry.Value,
				HadDestRef:   dstExists && !dstEntry.Broken,
				NewDestRef:   dstEntry.Value,
				HasDestRef:   dstExists && !dstEntry.Broken,
				LogExists:    dstHadLog,
			}
			return reflog.Result{}, &reflog.InvalidHistoryOpError{
				Name:   origReq.Source,
				Reason: "cannot transfer symbolic reference",
				Result: &baseRes,
			}
		}
		if err := reference.CheckExpectation(origReq.Source, origReq.OldSource, srcEntry, true, format, nil, 0); err != nil {
			return reflog.Result{}, err
		}
		if err := reference.CheckExpectation(origReq.Destination, origReq.OldDestination, dstEntry, dstExists, format, nil, 0); err != nil {
			return reflog.Result{}, err
		}
		if a.ns.v != nil {
			if vErr := a.ns.v.Validate(ctx, reference.ValidationRequest{
				Op:           reference.ValidateOpUpdateTarget,
				OriginalName: origReq.Destination,
				TargetName:   origReq.Destination,
				Old:          origReq.OldDestination,
				New:          reference.SetValue(srcEntry.Value),
				NoDeref:      true,
			}); vErr != nil {
				return reflog.Result{}, vErr
			}
		}

		callReq := backingReq
		pinned := false
		if origReq.OldSource.Kind() == reference.ExpectAnything {
			callReq.OldSource = reference.ExpectID(srcEntry.Value.TargetID())
			pinned = true
		}

		res, tErr := a.lt.TransferHistory(ctx, callReq)
		a.ns.scrubHistoryResult(ctx, &res)
		if tErr != nil {
			if pinned {
				var rawWOV *reference.WrongOldValueError
				if errors.As(tErr, &rawWOV) && rawWOV.Name == backingReq.Source {
					if attempt+1 < maxCASRetryAttempts {
						continue
					}
					return res, &reference.LockHeldError{
						Resource: origReq.Source.String(),
						Name:     origReq.Source,
					}
				}
			}
			return res, a.ns.scrubTransferError(ctx, tErr, origReq)
		}
		return res, nil
	}
	return reflog.Result{}, &reference.LockHeldError{
		Resource: origReq.Source.String(),
		Name:     origReq.Source,
	}
}

func (ns *namespacedStore) inspectTenantHistoryRef(ctx context.Context, name reference.Name) (reference.SnapshotEntry, bool, reference.Value, error) {
	rawVal, err := ns.rawBase.Lookup(ctx, ns.prefixRaw(name.String()))
	if err != nil {
		if errors.Is(err, reference.ErrNotExist) {
			return reference.SnapshotEntry{}, false, reference.Value{}, nil
		}
		if errors.Is(err, reference.ErrCorrupt) {
			return reference.SnapshotEntry{
				Broken:       true,
				BrokenDetail: ns.scrubString(err.Error()),
			}, true, reference.Value{}, nil
		}
		return reference.SnapshotEntry{}, false, reference.Value{}, ns.scrubError(err)
	}
	if vErr := reference.ValidateName(ctx, reference.ValidateOpLookup, name, ns.v); vErr != nil {
		if !errors.Is(vErr, reference.ErrInvalidName) {
			return reference.SnapshotEntry{}, false, reference.Value{}, vErr
		}
		return reference.SnapshotEntry{
			Broken:       true,
			BrokenDetail: vErr.Error(),
		}, true, rawVal, nil
	}
	if rawVal.IsSymbolic() {
		relTarget, ok := ns.stripValidName(rawVal.Target().String())
		if !ok {
			return reference.SnapshotEntry{
				Broken:       true,
				BrokenDetail: "symbolic target outside namespace",
			}, true, rawVal, nil
		}
		if cErr := reference.ValidateStoredSymbolicTarget(ctx, name, relTarget.String(), ns.v); cErr != nil {
			if !errors.Is(cErr, reference.ErrCorrupt) {
				return reference.SnapshotEntry{}, false, reference.Value{}, cErr
			}
			return reference.SnapshotEntry{
				Broken:       true,
				BrokenDetail: cErr.Error(),
			}, true, rawVal, nil
		}
		return reference.SnapshotEntry{Value: reference.MustSymbolic(relTarget)}, true, rawVal, nil
	}
	return reference.SnapshotEntry{Value: rawVal}, true, rawVal, nil
}
