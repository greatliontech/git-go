package namespace

import (
	"context"
	"errors"
	"github.com/greatliontech/git-go/reference"
	"slices"
)

func (ns *namespacedStore) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	if ctx == nil {
		panic("namespace: nil context.Context in Update is misuse")
	}
	props := ns.tenantProperties()
	if vb, ok := ns.rawBase.(reference.ValidatorBindable); ok {
		return ns.updateViaBoundValidator(ctx, vb, batch)
	}
	probeCtx := context.WithoutCancel(ctx)
	if err := reference.ValidateBatchOperandNames(ctx, batch.Updates, ns.v, func(raw string) (bool, error) {
		return ns.isBrokenStored(probeCtx, raw)
	}); err != nil {
		return reference.BatchResult{}, err
	}
	return ns.updateViaSnapshot(ctx, batch, props)
}

func (ns *namespacedStore) updateViaBoundValidator(
	ctx context.Context,
	vb reference.ValidatorBindable,
	batch reference.Batch,
) (reference.BatchResult, error) {
	prefUpdates := make([]reference.Update, len(batch.Updates))
	for i, u := range batch.Updates {
		pu := reference.CloneUpdate(u)
		pu.Name = ns.prefixRaw(u.Name.String())
		pu.Old = ns.prefixExpectationPreservingWireInvalid(u.Old)
		pu.New = ns.prefixNewStatePreservingWireInvalid(u.New)
		prefUpdates[i] = pu
	}

	backingBatch := batch
	backingBatch.Updates = prefUpdates
	if batch.Callback != nil {
		backingBatch.Callback = reference.WrapTransactionHook(batch.Callback, func(cbCtx context.Context, ev reference.TransactionEvent) error {
			scrubbedEv, sErr := ns.scrubTransactionEvent(cbCtx, ev, batch.Updates, prefUpdates)
			if sErr != nil {
				return sErr
			}
			return batch.Callback.OnTransaction(cbCtx, scrubbedEv)
		})
	}

	bound := vb.WithValidator(&namespaceBackingValidator{ns: ns})
	res, err := bound.Update(ctx, backingBatch)
	if sErr := ns.scrubBatchResult(ctx, &res, batch.Updates, prefUpdates); sErr != nil && err == nil {
		return res, sErr
	}
	if err != nil {
		return res, ns.scrubBatchError(ctx, err, batch.Updates, prefUpdates, nil)
	}
	return res, nil
}

type rawSnapRecord struct {
	entry     reference.SnapshotEntry
	rawValue  reference.Value
	rawBroken bool
}

func (ns *namespacedStore) snapshotTenantForPlan(
	ctx context.Context,
	updates []reference.Update,
	extraProbe ...reference.Name,
) (map[string]reference.SnapshotEntry, map[string]rawSnapRecord, error) {
	existing := make(map[string]reference.SnapshotEntry)
	rawRecs := make(map[string]rawSnapRecord)

	err := ns.rawBase.Each(ctx, ns.prefix.slash, func(r reference.Ref) error {
		rel, inNS := ns.stripPrefixRaw(r.Name)
		if !inNS {
			return nil
		}
		rec, pErr := ns.projectRawRefForSnapshot(ctx, rel, r)
		if pErr != nil {
			return pErr
		}
		existing[rel] = rec.entry
		rawRecs[rel] = rec
		return nil
	})
	if err != nil {
		return nil, nil, ns.scrubError(err)
	}

	probeExplicit := func(rel string) error {
		if _, seen := existing[rel]; seen {
			return nil
		}
		if _, nErr := reference.NewName(rel); nErr != nil {
			return nil
		}
		rawVal, lErr := ns.rawBase.Lookup(ctx, ns.prefixRaw(rel))
		if lErr != nil {
			if errors.Is(lErr, reference.ErrNotExist) {
				return nil
			}
			if errors.Is(lErr, reference.ErrCorrupt) {
				se := reference.SnapshotEntry{
					Broken:           true,
					ExcludedFromEach: true,
					BrokenDetail:     ns.scrubString(lErr.Error()),
				}
				existing[rel] = se
				rawRecs[rel] = rawSnapRecord{entry: se, rawBroken: true}
				return nil
			}
			return ns.scrubError(lErr)
		}
		rec, pErr := ns.projectRawRefForSnapshot(ctx, rel, reference.Ref{
			Name:  ns.prefix.slash + rel,
			Value: rawVal,
		})
		if pErr != nil {
			return pErr
		}
		rec.entry.ExcludedFromEach = true
		existing[rel] = rec.entry
		rawRecs[rel] = rec
		return nil
	}

	for _, u := range updates {
		if err := probeExplicit(u.Name.String()); err != nil {
			return nil, nil, err
		}
	}
	for _, n := range extraProbe {
		if !n.IsZero() {
			if err := probeExplicit(n.String()); err != nil {
				return nil, nil, err
			}
		}
	}
	return existing, rawRecs, nil
}

func (ns *namespacedStore) projectRawRefForSnapshot(ctx context.Context, rel string, r reference.Ref) (rawSnapRecord, error) {
	if r.Broken {
		se := reference.SnapshotEntry{
			Broken:       true,
			BrokenDetail: ns.scrubString(r.BrokenDetail),
			RawBytes:     slices.Clone(r.RawBytes),
		}
		return rawSnapRecord{entry: se, rawBroken: true}, nil
	}
	nObj, nErr := reference.NewName(rel)
	if nErr != nil {
		se := reference.SnapshotEntry{
			Broken:       true,
			BrokenDetail: nErr.Error(),
			RawBytes:     slices.Clone(r.RawBytes),
		}
		return rawSnapRecord{entry: se, rawBroken: true}, nil
	}
	excluded := !reference.IncludeInScan(ns.v, rel)
	if vErr := reference.ValidateName(ctx, reference.ValidateOpLookup, nObj, ns.v); vErr != nil {
		if !errors.Is(vErr, reference.ErrInvalidName) {
			return rawSnapRecord{}, vErr
		}
		se := reference.SnapshotEntry{
			Broken:           true,
			ExcludedFromEach: excluded,
			BrokenDetail:     vErr.Error(),
			RawBytes:         slices.Clone(r.RawBytes),
		}
		return rawSnapRecord{entry: se, rawValue: r.Value}, nil
	}
	val := r.Value
	if val.IsSymbolic() {
		relTarget, ok := ns.stripValidName(val.Target().String())
		if !ok {
			se := reference.SnapshotEntry{
				Broken:           true,
				ExcludedFromEach: excluded,
				BrokenDetail:     "symbolic target outside namespace",
			}
			return rawSnapRecord{entry: se, rawValue: r.Value}, nil
		}
		if cErr := reference.ValidateStoredSymbolicTarget(ctx, nObj, relTarget.String(), ns.v); cErr != nil {
			if !errors.Is(cErr, reference.ErrCorrupt) {
				return rawSnapRecord{}, cErr
			}
			se := reference.SnapshotEntry{
				Broken:           true,
				ExcludedFromEach: excluded,
				BrokenDetail:     cErr.Error(),
				RawBytes:         []byte(relTarget.String()),
			}
			return rawSnapRecord{entry: se, rawValue: r.Value}, nil
		}
		val = reference.MustSymbolic(relTarget)
	}
	se := reference.SnapshotEntry{
		Value:            val,
		ExcludedFromEach: excluded,
	}
	return rawSnapRecord{entry: se, rawValue: r.Value}, nil
}

func (ns *namespacedStore) updateViaSnapshot(
	ctx context.Context,
	batch reference.Batch,
	props reference.StoreProperties,
) (reference.BatchResult, error) {
	if err := checkContext(ctx); err != nil {
		return reference.BatchResult{}, err
	}
	var sess *reference.TransactionSession
	sess, ctx = reference.EnsureTransactionSession(ctx, batch)
	if res, err := sess.Preparing(ctx, "namespace-update-preparing"); err != nil {
		return res, err
	}

	for attempt := range maxCASRetryAttempts {
		existing, rawRecs, sErr := ns.snapshotTenantForPlan(ctx, batch.Updates)
		if sErr != nil {
			noteErr := sess.AbortInitial(ctx)
			return reference.BatchResult{NotificationErr: noteErr}, sErr
		}

		planned, planErr := reference.PlanBatch(ctx, ns.Format(), props, existing, batch, ns.v)
		if planErr != nil {
			noteErr := sess.AbortInitial(ctx)
			return reference.BatchResult{NotificationErr: noteErr}, planErr
		}

		var subUpdates []reference.Update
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
			subUpdates = append(subUpdates, reference.Update{
				Name:    ns.prefixRaw(tStr),
				Old:     pinnedOld,
				New:     ns.prefixNewStatePreservingWireInvalid(u.New),
				NoDeref: true,
			})
			subOrigIdx = append(subOrigIdx, i)
		}

		if len(subUpdates) == 0 {
			if res, err := sess.Prepared(ctx, planned.TxUpdates, nil, nil, "namespace-update-prepared", nil); err != nil {
				return res, err
			}
			noteErr := sess.Commit(ctx, planned.TxUpdates)
			return reference.BatchResult{
				Profile:         planned.Profile,
				Outcomes:        planned.Outcomes,
				Effects:         planned.Effects,
				NotificationErr: noteErr,
			}, nil
		}

		var prepNoteErr error
		subBatch := reference.Batch{
			Updates:            subUpdates,
			MaxSymrefDepth:     batch.MaxSymrefDepth,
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
					held[i] = ns.scrubPathOrSubject(h)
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

		subRes, subErr := ns.rawBase.Update(reference.WithoutTransactionSession(ctx), subBatch)
		if subErr != nil {
			var hr *reference.HookRefusedError
			if errors.As(subErr, &hr) && hr.Phase == reference.PhasePrepared {
				cp := *hr
				if prepNoteErr != nil && cp.NotificationErr == nil {
					cp.NotificationErr = prepNoteErr
				}
				return reference.BatchResult{NotificationErr: cp.NotificationErr}, &cp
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
				for k := range subUpdates {
					if subUpdates[k].Name == au.Name {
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
				return reference.BatchResult{NotificationErr: noteErr}, ns.makeCASExhaustedError(subErr, batch.Updates, subOrigIdx)
			}
			scrubbed := ns.scrubBatchError(ctx, subErr, batch.Updates, subUpdates, subOrigIdx)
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
				return reference.BatchResult{
					Profile:         planned.Profile,
					Outcomes:        curOutcomes,
					Effects:         planned.Effects,
					NotificationErr: noteErr,
				}, scrubbed
			}
			return reference.BatchResult{NotificationErr: noteErr}, scrubbed
		}

		noteErr := sess.Commit(ctx, planned.TxUpdates)
		return reference.BatchResult{
			Profile:         planned.Profile,
			Outcomes:        planned.Outcomes,
			Effects:         planned.Effects,
			NotificationErr: noteErr,
		}, nil
	}

	noteErr := sess.AbortInitial(ctx)
	return reference.BatchResult{NotificationErr: noteErr}, &reference.LockHeldError{Resource: "namespace-cas-retry"}
}

func isPinnedSnapshotCASRace(err error) bool {
	return errors.Is(err, reference.ErrNotExist) ||
		errors.Is(err, reference.ErrAlreadyExists) ||
		errors.Is(err, reference.ErrWrongOldValue) ||
		errors.Is(err, reference.ErrExpectedSymbolic)
}

func (ns *namespacedStore) makeCASExhaustedError(rawErr error, updates []reference.Update, subOrigIdx []int) error {
	rawIdx := 0
	var ne *reference.NotExistError
	var ae *reference.AlreadyExistsError
	var wov *reference.WrongOldValueError
	var es *reference.ExpectedSymbolicError
	switch {
	case errors.As(rawErr, &ne):
		rawIdx = ne.Index
	case errors.As(rawErr, &ae):
		rawIdx = ae.Index
	case errors.As(rawErr, &wov):
		rawIdx = wov.Index
	case errors.As(rawErr, &es):
		rawIdx = es.Index
	}
	idx := rawIdx
	if subOrigIdx != nil && rawIdx >= 0 && rawIdx < len(subOrigIdx) {
		idx = subOrigIdx[rawIdx]
	}
	if idx >= 0 && idx < len(updates) {
		u := updates[idx]
		return &reference.LockHeldError{
			Resource: u.Name.String(),
			Name:     u.Name,
			Update:   reference.CloneUpdatePtr(u),
			Index:    idx,
		}
	}
	return &reference.LockHeldError{Resource: "namespace-cas-retry"}
}
