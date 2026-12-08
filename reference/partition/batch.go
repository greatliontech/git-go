package partition

import (
	"context"
	"errors"
	"slices"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
)

// Update applies batch across s's partitions.
func (s *Store) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	if ctx == nil {
		panic("reference/partition: nil context.Context in Update is misuse")
	}
	if s.private == nil && !s.needsOwnValidation(s.shared) {
		return s.shared.Update(ctx, batch)
	}
	if s.private != nil {
		if s.batchHook != nil {
			return s.batchHook(ctx, s.private, s.shared, s.IsPrivateRaw, s.validator, batch)
		}
		if s.peerCoord != nil {
			return s.peerCoord.OverlayBatch(ctx, s.private, s.shared, s.IsPrivateRaw, s.validator, batch)
		}
	}
	return s.genericUpdate(ctx, batch)
}

func (s *Store) genericUpdate(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	noCancelCtx := context.WithoutCancel(ctx)
	var preSnap map[string]reference.SnapshotEntry
	isBrokenProbe := func(raw string) (bool, error) {
		if preSnap == nil {
			var err error
			preSnap, err = s.snapshotMerged(noCancelCtx)
			if err != nil {
				return false, err
			}
		}
		e, ok := preSnap[raw]
		return ok && e.Broken && !e.ExcludedFromEach, nil
	}
	if err := reference.ValidateBatchOperandNames(ctx, batch.Updates, s.validator, isBrokenProbe); err != nil {
		return reference.BatchResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return reference.BatchResult{}, err
	}
	var sess *reference.TransactionSession
	sess, ctx = reference.EnsureTransactionSession(ctx, batch)
	if res, err := sess.Preparing(ctx, "partition-update-preparing"); err != nil {
		return res, err
	}
	snap, err := s.snapshotMerged(ctx)
	if err != nil {
		noteErr := sess.AbortInitial(ctx)
		return reference.BatchResult{NotificationErr: noteErr}, err
	}
	props := s.properties()
	canSplitPerRef := props.AtomicScope == reference.AtomicPerRef
	refusesSwap := s.private != nil && (!canSplitPerRef || slices.Contains(props.RefusedTransitions, reference.TransitionCrossStackSwap))
	planned, sharedFirst, splitPerRef, err := planGenericBatch(ctx, s.Format(), props, snap, batch, s.validator, s.IsPrivateRaw, s.private != nil, refusesSwap)
	if err != nil {
		noteErr := sess.AbortInitial(ctx)
		return reference.BatchResult{Profile: planned.Profile, NotificationErr: noteErr}, err
	}
	if res, err := sess.Prepared(ctx, planned.TxUpdates, nil, nil, "partition-update-prepared", nil); err != nil {
		return res, err
	}

	var privUpdates, sharedUpdates []reference.Update
	var privIdx, sharedIdx []int
	for i, out := range planned.Outcomes {
		if out.Rejected || out.Update.New.Kind() == reference.UpdateUnchanged {
			continue
		}
		u := reference.Update{
			Name:    out.Target,
			Old:     reference.ExpectAny(),
			New:     out.Update.New,
			NoDeref: true,
		}
		if s.IsPrivate(out.Target) {
			privUpdates = append(privUpdates, u)
			privIdx = append(privIdx, i)
		} else {
			sharedUpdates = append(sharedUpdates, u)
			sharedIdx = append(sharedIdx, i)
		}
	}

	committedOrig := make([]bool, len(batch.Updates))
	curOutcomes := initStepwiseOutcomes(planned.Outcomes, privIdx, sharedIdx)

	rawPriv := reference.RawView(s.private)
	rawShared := reference.RawView(s.shared)
	runSubset := func(st reference.Store, updates []reference.Update, idxMap []int) (reference.BatchResult, error) {
		if len(updates) == 0 {
			return reference.BatchResult{}, nil
		}
		subRes, uErr := st.Update(reference.WithoutTransactionSession(ctx), reference.Batch{
			Updates:            updates,
			LockTimeout:        batch.LockTimeout,
			SuppressCommitNote: true,
			SkipObjectCheck:    true,
		})
		if uErr != nil {
			recordSubBatchPartial(updates, idxMap, subRes.Outcomes, uErr, committedOrig, curOutcomes)
			applied := collectCommittedCallerUpdates(batch.Updates, committedOrig)
			mappedErr := remapSubBatchErrorWithApplied(uErr, batch.Updates, idxMap, applied, updates[0].Name.String())
			noteErr := sess.Abort(ctx, planned.TxUpdates)
			if len(applied) > 0 {
				return reference.BatchResult{
					Profile:         planned.Profile,
					Outcomes:        curOutcomes,
					Effects:         planned.Effects,
					NotificationErr: noteErr,
				}, mappedErr
			}
			return reference.BatchResult{NotificationErr: noteErr}, mappedErr
		}
		markSubsetCommitted(idxMap, committedOrig, curOutcomes)
		return reference.BatchResult{}, nil
	}
	if splitPerRef {
		if propertiesOf(s.private).AtomicScope == reference.AtomicPerRef {
			delU, delI, restU, restI := splitRefUpdatesDeletesFirst(privUpdates, privIdx)
			if res, pErr := runSubset(rawPriv, delU, delI); pErr != nil {
				return res, pErr
			}
			if res, sErr := runSubset(rawShared, sharedUpdates, sharedIdx); sErr != nil {
				return res, sErr
			}
			if res, pErr := runSubset(rawPriv, restU, restI); pErr != nil {
				return res, pErr
			}
		} else {
			delU, delI, restU, restI := splitRefUpdatesDeletesFirst(sharedUpdates, sharedIdx)
			if res, sErr := runSubset(rawShared, delU, delI); sErr != nil {
				return res, sErr
			}
			if res, pErr := runSubset(rawPriv, privUpdates, privIdx); pErr != nil {
				return res, pErr
			}
			if res, sErr := runSubset(rawShared, restU, restI); sErr != nil {
				return res, sErr
			}
		}
	} else if sharedFirst {
		if res, sErr := runSubset(rawShared, sharedUpdates, sharedIdx); sErr != nil {
			return res, sErr
		}
		if res, pErr := runSubset(rawPriv, privUpdates, privIdx); pErr != nil {
			return res, pErr
		}
	} else {
		if res, pErr := runSubset(rawPriv, privUpdates, privIdx); pErr != nil {
			return res, pErr
		}
		if res, sErr := runSubset(rawShared, sharedUpdates, sharedIdx); sErr != nil {
			return res, sErr
		}
	}

	noteErr := sess.Commit(ctx, planned.TxUpdates)
	return reference.BatchResult{
		Profile:         planned.Profile,
		Outcomes:        planned.Outcomes,
		Effects:         planned.Effects,
		NotificationErr: noteErr,
	}, nil
}

func (s *Store) snapshotMerged(ctx context.Context) (map[string]reference.SnapshotEntry, error) {
	snap := make(map[string]reference.SnapshotEntry)
	rawShared := reference.RawView(s.shared)
	if err := rawShared.Each(ctx, "", func(r reference.Ref) error {
		if s.IsPrivateRaw(r.Name) {
			return nil
		}
		entry, eErr := refToSnapshotEntry(ctx, r, s.validator)
		if eErr != nil {
			return eErr
		}
		snap[r.Name] = entry
		return nil
	}); err != nil {
		return nil, err
	}
	if s.private != nil {
		rawPriv := reference.RawView(s.private)
		if err := rawPriv.Each(ctx, "", func(r reference.Ref) error {
			if !s.IsPrivateRaw(r.Name) {
				return nil
			}
			entry, eErr := refToSnapshotEntry(ctx, r, s.validator)
			if eErr != nil {
				return eErr
			}
			snap[r.Name] = entry
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return snap, nil
}

func refToSnapshotEntry(ctx context.Context, r reference.Ref, v reference.Validator) (reference.SnapshotEntry, error) {
	excluded := !reference.IncludeInScan(v, r.Name)
	if r.Broken {
		return reference.SnapshotEntry{
			Broken:           true,
			ExcludedFromEach: excluded,
			BrokenDetail:     r.BrokenDetail,
			RawBytes:         slices.Clone(r.RawBytes),
		}, nil
	}
	vName := r.ValidName
	if vName.IsZero() {
		parsed, err := reference.NewName(r.Name)
		if err != nil {
			return reference.SnapshotEntry{
				Broken:           true,
				ExcludedFromEach: excluded,
				BrokenDetail:     err.Error(),
				RawBytes:         slices.Clone(r.RawBytes),
			}, nil
		}
		vName = parsed
	}
	if v != nil {
		if vErr := reference.ValidateName(ctx, reference.ValidateOpLookup, vName, v); vErr != nil {
			if !errors.Is(vErr, reference.ErrInvalidName) {
				return reference.SnapshotEntry{}, vErr
			}
			return reference.SnapshotEntry{
				Broken:           true,
				ExcludedFromEach: excluded,
				BrokenDetail:     vErr.Error(),
				RawBytes:         slices.Clone(r.RawBytes),
			}, nil
		}
	}
	base := reference.SnapshotEntry{
		Value:            r.Value,
		ExcludedFromEach: excluded,
		RawBytes:         slices.Clone(r.RawBytes),
	}
	return reference.EffectiveSnapshotEntry(ctx, r.Name, base, v)
}

func (s *Store) updateWithLog(ctx context.Context, batch reflog.Batch) (reflog.BatchResult, error) {
	if ctx == nil {
		panic("reference/partition: nil context.Context in UpdateWithLog is misuse")
	}
	if s.private == nil && !s.needsOwnValidation(s.shared) {
		return reflog.Update(ctx, s.shared, batch)
	}
	if s.private != nil {
		if s.batchLogHook != nil {
			return s.batchLogHook(ctx, s.private, s.shared, s.IsPrivateRaw, s.validator, batch)
		}
		if s.peerCoord != nil {
			return s.peerCoord.OverlayBatchWithLog(ctx, s.private, s.shared, s.IsPrivateRaw, s.validator, batch)
		}
	}
	return s.genericUpdateWithLog(ctx, batch)
}

func (s *Store) genericUpdateWithLog(ctx context.Context, batch reflog.Batch) (reflog.BatchResult, error) {
	if !s.bothSupport(hasCap[reflog.BatchUpdater]) {
		return reflog.BatchResult{}, &reference.CapabilityUnavailableError{Capability: "reflog.BatchUpdater"}
	}
	if s.private != nil && !s.bothSupport(hasCap[reflog.Appender]) {
		return reflog.BatchResult{}, &reference.CapabilityUnavailableError{Capability: "reflog.Appender"}
	}
	refBatch := reflog.ToRefBatch(batch)
	logProps := s.reflogProperties()
	noCancelCtx := context.WithoutCancel(ctx)
	var preSnap map[string]reference.SnapshotEntry
	isBrokenProbe := func(raw string) (bool, error) {
		if preSnap == nil {
			var err error
			preSnap, err = s.snapshotMerged(noCancelCtx)
			if err != nil {
				return false, err
			}
		}
		e, ok := preSnap[raw]
		return ok && e.Broken && !e.ExcludedFromEach, nil
	}
	if err := reference.ValidateBatchOperandNames(ctx, refBatch.Updates, s.validator, isBrokenProbe); err != nil {
		return reflog.BatchResult{}, err
	}
	if _, _, err := reflog.AdmitTrackedSymref(ctx, batch, logProps, s.validator); err != nil {
		return reflog.BatchResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return reflog.BatchResult{}, err
	}
	var sess *reference.TransactionSession
	sess, ctx = reference.EnsureTransactionSession(ctx, refBatch)
	if res, err := sess.Preparing(ctx, "partition-update-preparing"); err != nil {
		return reflog.BatchResult{NotificationErr: res.NotificationErr}, err
	}
	snap, err := s.snapshotMerged(ctx)
	if err != nil {
		noteErr := sess.AbortInitial(ctx)
		return reflog.BatchResult{NotificationErr: noteErr}, err
	}
	props := s.properties()
	canSplitPerRef := props.AtomicScope == reference.AtomicPerRef
	refusesSwap := s.private != nil && (!canSplitPerRef || slices.Contains(props.RefusedTransitions, reference.TransitionCrossStackSwap))
	planned, sharedFirst, splitPerRef, err := planGenericLogBatch(ctx, s.Format(), props, logProps, snap, batch, s.validator, s.IsPrivateRaw, s.private != nil, refusesSwap)
	if err != nil {
		noteErr := sess.AbortInitial(ctx)
		return reflog.BatchResult{Profile: planned.Profile, NotificationErr: noteErr}, err
	}
	if res, err := sess.Prepared(ctx, planned.TxUpdates, nil, nil, "partition-update-prepared", nil); err != nil {
		return reflog.BatchResult{NotificationErr: res.NotificationErr}, err
	}

	rawPriv := reference.RawView(s.private)
	rawShared := reference.RawView(s.shared)
	delegateSymrefToShared := s.private == nil && !hasCap[reflog.Appender](rawShared)
	if planned.HasTrackedSymref && !delegateSymrefToShared {
		for _, lw := range planned.LogWrites {
			if !lw.IsSymrefLog {
				continue
			}
			owner := rawShared
			if s.IsPrivate(lw.Name) {
				owner = rawPriv
			}
			if _, ok := reference.UnwrapAs[reflog.Appender](owner); !ok {
				noteErr := sess.Abort(ctx, planned.TxUpdates)
				return reflog.BatchResult{NotificationErr: noteErr}, &reference.CapabilityUnavailableError{Capability: "reflog.Appender"}
			}
		}
	}

	var privUpdates, sharedUpdates []reflog.BatchUpdate
	var privIdx, sharedIdx []int
	for i, out := range planned.Outcomes {
		if out.Rejected {
			continue
		}
		target := out.Target
		if out.Update.New.Kind() == reference.UpdateUnchanged {
			if !batch.Updates[i].Log.IsSet() {
				continue
			}
			target = batch.Updates[i].Name
		}
		var logIn opt.Val[reflog.Input]
		if cp, hasLog := batch.Updates[i].Log.Get(); hasLog {
			if symMsg, hasSym := reflog.EffectiveSymrefMessage(cp); planned.HasTrackedSymref && target == planned.TrackedSymref && hasSym {
				cp.Message = symMsg
				cp.SymrefMessage = opt.Val[string]{}
			}
			logIn = opt.Of(cp)
		}
		bu := reflog.BatchUpdate{
			Name:    target,
			Old:     reference.ExpectAny(),
			New:     out.Update.New,
			NoDeref: true,
			Log:     logIn,
		}
		if s.IsPrivate(target) {
			privUpdates = append(privUpdates, bu)
			privIdx = append(privIdx, i)
		} else {
			sharedUpdates = append(sharedUpdates, bu)
			sharedIdx = append(sharedIdx, i)
		}
	}

	committedOrig := make([]bool, len(refBatch.Updates))
	curOutcomes := initStepwiseOutcomes(planned.Outcomes, privIdx, sharedIdx)

	var sharedSymref reference.Name
	if delegateSymrefToShared && planned.HasTrackedSymref {
		sharedSymref = planned.TrackedSymref
	}
	runLogSubset := func(st reference.Store, symref reference.Name, updates []reflog.BatchUpdate, idxMap []int) (reflog.BatchResult, error) {
		if len(updates) == 0 {
			return reflog.BatchResult{}, nil
		}
		subRefUpdates := make([]reference.Update, len(updates))
		for k, u := range updates {
			subRefUpdates[k] = reference.Update{
				Name:    u.Name,
				Old:     u.Old,
				New:     u.New,
				NoDeref: u.NoDeref,
			}
		}
		subRes, uErr := reflog.Update(reference.WithoutTransactionSession(ctx), st, reflog.Batch{
			Updates:            updates,
			TrackedSymref:      opt.Of(symref),
			LockTimeout:        batch.LockTimeout,
			SuppressCommitNote: true,
			SkipObjectCheck:    true,
		})
		if uErr != nil {
			recordSubBatchPartial(subRefUpdates, idxMap, subRes.Outcomes, uErr, committedOrig, curOutcomes)
			applied := collectCommittedCallerUpdates(refBatch.Updates, committedOrig)
			mappedErr := remapSubBatchErrorWithApplied(uErr, refBatch.Updates, idxMap, applied, updates[0].Name.String())
			noteErr := sess.Abort(ctx, planned.TxUpdates)
			if len(applied) > 0 {
				return reflog.BatchResult{
					Profile:         planned.Profile,
					Outcomes:        curOutcomes,
					Effects:         planned.Effects,
					NotificationErr: noteErr,
				}, mappedErr
			}
			return reflog.BatchResult{NotificationErr: noteErr}, mappedErr
		}
		markSubsetCommitted(idxMap, committedOrig, curOutcomes)
		return reflog.BatchResult{}, nil
	}
	if splitPerRef {
		if propertiesOf(s.private).AtomicScope == reference.AtomicPerRef {
			delU, delI, restU, restI := splitLogUpdatesDeletesFirst(privUpdates, privIdx)
			if res, pErr := runLogSubset(rawPriv, reference.Name{}, delU, delI); pErr != nil {
				return res, pErr
			}
			if res, sErr := runLogSubset(rawShared, sharedSymref, sharedUpdates, sharedIdx); sErr != nil {
				return res, sErr
			}
			if res, pErr := runLogSubset(rawPriv, reference.Name{}, restU, restI); pErr != nil {
				return res, pErr
			}
		} else {
			delU, delI, restU, restI := splitLogUpdatesDeletesFirst(sharedUpdates, sharedIdx)
			if res, sErr := runLogSubset(rawShared, sharedSymref, delU, delI); sErr != nil {
				return res, sErr
			}
			if res, pErr := runLogSubset(rawPriv, reference.Name{}, privUpdates, privIdx); pErr != nil {
				return res, pErr
			}
			if res, sErr := runLogSubset(rawShared, sharedSymref, restU, restI); sErr != nil {
				return res, sErr
			}
		}
	} else if sharedFirst {
		if res, sErr := runLogSubset(rawShared, sharedSymref, sharedUpdates, sharedIdx); sErr != nil {
			return res, sErr
		}
		if res, pErr := runLogSubset(rawPriv, reference.Name{}, privUpdates, privIdx); pErr != nil {
			return res, pErr
		}
	} else {
		if res, pErr := runLogSubset(rawPriv, reference.Name{}, privUpdates, privIdx); pErr != nil {
			return res, pErr
		}
		if res, sErr := runLogSubset(rawShared, sharedSymref, sharedUpdates, sharedIdx); sErr != nil {
			return res, sErr
		}
	}

	if planned.HasTrackedSymref && !delegateSymrefToShared {
		for _, lw := range planned.LogWrites {
			if !lw.IsSymrefLog {
				continue
			}
			owner := rawShared
			if s.IsPrivate(lw.Name) {
				owner = rawPriv
			}
			app, _ := reference.UnwrapAs[reflog.Appender](owner)
			if aErr := app.AppendHistory(ctx, reflog.AppendRequest{
				Name:        lw.Name,
				OldID:       lw.Entry.OldID,
				NewID:       lw.Entry.NewID,
				Committer:   lw.Entry.Committer,
				Message:     lw.Entry.Message,
				LockTimeout: batch.LockTimeout,
			}); aErr != nil {
				applied := collectCommittedCallerUpdates(refBatch.Updates, committedOrig)
				mappedErr := remapSubBatchErrorWithApplied(aErr, refBatch.Updates, []int{lw.UpdateIndex}, applied, lw.Name.String())
				noteErr := sess.Abort(ctx, planned.TxUpdates)
				if len(applied) > 0 {
					return reflog.BatchResult{
						Profile:         planned.Profile,
						Outcomes:        curOutcomes,
						Effects:         planned.Effects,
						NotificationErr: noteErr,
					}, mappedErr
				}
				return reflog.BatchResult{NotificationErr: noteErr}, mappedErr
			}
		}
	}

	noteErr := sess.Commit(ctx, planned.TxUpdates)
	return reflog.BatchResult{
		Profile:         planned.Profile,
		Outcomes:        planned.Outcomes,
		Effects:         planned.Effects,
		NotificationErr: noteErr,
	}, nil
}

func initStepwiseOutcomes(planned []reference.UpdateOutcome, privIdx, sharedIdx []int) []reference.UpdateOutcome {
	out := slices.Clone(planned)
	for _, idx := range privIdx {
		if idx >= 0 && idx < len(out) && !out[idx].Rejected && out[idx].Update.New.Kind() != reference.UpdateUnchanged {
			out[idx].Applied = false
		}
	}
	for _, idx := range sharedIdx {
		if idx >= 0 && idx < len(out) && !out[idx].Rejected && out[idx].Update.New.Kind() != reference.UpdateUnchanged {
			out[idx].Applied = false
		}
	}
	return out
}

func markSubsetCommitted(idxMap []int, committedOrig []bool, curOutcomes []reference.UpdateOutcome) {
	for _, origIdx := range idxMap {
		if origIdx >= 0 && origIdx < len(committedOrig) {
			committedOrig[origIdx] = true
		}
		if origIdx >= 0 && origIdx < len(curOutcomes) {
			curOutcomes[origIdx].Applied = true
		}
	}
}

func recordSubBatchPartial(
	sent []reference.Update,
	idxMap []int,
	subOutcomes []reference.UpdateOutcome,
	subErr error,
	committedOrig []bool,
	curOutcomes []reference.UpdateOutcome,
) {
	for k := range sent {
		if k < len(subOutcomes) && subOutcomes[k].Applied && k < len(idxMap) {
			origIdx := idxMap[k]
			if origIdx >= 0 && origIdx < len(committedOrig) {
				committedOrig[origIdx] = true
			}
			if origIdx >= 0 && origIdx < len(curOutcomes) {
				curOutcomes[origIdx].Applied = true
			}
		}
	}
	used := make([]bool, len(sent))
	for _, au := range rawAppliedFromBatchError(subErr) {
		for k := range sent {
			if used[k] || sent[k].Name != au.Name {
				continue
			}
			used[k] = true
			if k < len(idxMap) {
				origIdx := idxMap[k]
				if origIdx >= 0 && origIdx < len(committedOrig) {
					committedOrig[origIdx] = true
				}
				if origIdx >= 0 && origIdx < len(curOutcomes) {
					curOutcomes[origIdx].Applied = true
				}
			}
			break
		}
	}
}

func rawAppliedFromBatchError(err error) []reference.Update {
	var (
		ae  *reference.AlreadyExistsError
		nc  *reference.NameConflictError
		cc  *reference.CaseConflictError
		lh  *reference.LockHeldError
		bou *reference.BatchOutcomeUnknownError
		bsf *reference.BatchStorageFailureError
	)
	switch {
	case errors.As(err, &ae):
		return ae.Applied
	case errors.As(err, &nc):
		return nc.Applied
	case errors.As(err, &cc):
		return cc.Applied
	case errors.As(err, &lh):
		return lh.Applied
	case errors.As(err, &bou):
		return bou.Applied
	case errors.As(err, &bsf):
		return bsf.Applied
	default:
		return nil
	}
}

func collectCommittedCallerUpdates(callerUpdates []reference.Update, committedOrig []bool) []reference.Update {
	var applied []reference.Update
	for idx, ok := range committedOrig {
		if ok && idx < len(callerUpdates) && callerUpdates[idx].New.Kind() != reference.UpdateUnchanged {
			applied = append(applied, reference.CloneUpdate(callerUpdates[idx]))
		}
	}
	return applied
}

func remapSubBatchErrorWithApplied(
	err error,
	callerUpdates []reference.Update,
	idxMap []int,
	applied []reference.Update,
	defaultPath string,
) error {
	mapped := reference.RemapBatchError(err, func(i int) int {
		if i >= 0 && i < len(idxMap) {
			return idxMap[i]
		}
		return i
	}, func(m int, cur *reference.Update) *reference.Update {
		if m >= 0 && m < len(callerUpdates) {
			return reference.CloneUpdatePtr(callerUpdates[m])
		}
		return cur
	})
	failIdx := -1
	if len(idxMap) > 0 {
		failIdx = idxMap[0]
	}
	switch e := mapped.(type) {
	case *reference.AlreadyExistsError:
		cp := *e
		cp.Applied = slices.Clone(applied)
		return &cp
	case *reference.NameConflictError:
		cp := *e
		cp.Applied = slices.Clone(applied)
		return &cp
	case *reference.CaseConflictError:
		cp := *e
		cp.Applied = slices.Clone(applied)
		return &cp
	case *reference.LockHeldError:
		cp := *e
		if cp.Name.IsZero() && cp.Update != nil {
			cp.Name = cp.Update.Name
		}
		cp.Applied = slices.Clone(applied)
		return &cp
	case *reference.BatchOutcomeUnknownError:
		cp := *e
		cp.Applied = slices.Clone(applied)
		return &cp
	case *reference.BatchStorageFailureError:
		cp := *e
		cp.Applied = slices.Clone(applied)
		return &cp
	}
	var lh *reference.LockHeldError
	if errors.As(mapped, &lh) {
		cp := *lh
		if cp.Update != nil && cp.Index >= 0 && cp.Index < len(idxMap) {
			cp.Index = idxMap[cp.Index]
			if cp.Index >= 0 && cp.Index < len(callerUpdates) {
				cp.Update = reference.CloneUpdatePtr(callerUpdates[cp.Index])
			}
		} else if cp.Update == nil && failIdx >= 0 && failIdx < len(callerUpdates) {
			cp.Index = failIdx
			cp.Update = reference.CloneUpdatePtr(callerUpdates[failIdx])
		}
		if cp.Name.IsZero() && cp.Update != nil {
			cp.Name = cp.Update.Name
		}
		cp.Applied = slices.Clone(applied)
		return &cp
	}
	return reference.AttachBatchError(mapped, callerUpdates, failIdx, applied, defaultPath)
}

func splitRefUpdatesDeletesFirst(updates []reference.Update, idxs []int) (delU []reference.Update, delI []int, restU []reference.Update, restI []int) {
	for i, u := range updates {
		if u.New.Kind() == reference.UpdateDelete {
			delU = append(delU, u)
			delI = append(delI, idxs[i])
		} else {
			restU = append(restU, u)
			restI = append(restI, idxs[i])
		}
	}
	return delU, delI, restU, restI
}

func splitLogUpdatesDeletesFirst(updates []reflog.BatchUpdate, idxs []int) (delU []reflog.BatchUpdate, delI []int, restU []reflog.BatchUpdate, restI []int) {
	for i, u := range updates {
		if u.New.Kind() == reference.UpdateDelete {
			delU = append(delU, u)
			delI = append(delI, idxs[i])
		} else {
			restU = append(restU, u)
			restI = append(restI, idxs[i])
		}
	}
	return delU, delI, restU, restI
}

func planGenericBatch(
	ctx context.Context,
	format object.Format,
	props reference.StoreProperties,
	snap map[string]reference.SnapshotEntry,
	batch reference.Batch,
	validator reference.Validator,
	isPrivate func(string) bool,
	hasPrivate bool,
	refusesSwap bool,
) (reference.PlannedBatch, bool, bool, error) {
	planned, err := reference.PlanBatch(ctx, format, props, snap, batch, validator)
	if err != nil || !hasPrivate {
		return planned, false, false, err
	}
	if !refusesSwap {
		sharedFirst, swapErr := reference.ChooseCrossStackOrder(snap, planned.Outcomes, isPrivate)
		if swapErr != nil {
			return planned, false, true, nil
		}
		return planned, sharedFirst, false, nil
	}
	if !batch.Partial {
		sharedFirst, swapErr := reference.ChooseCrossStackOrder(snap, planned.Outcomes, isPrivate)
		if swapErr != nil {
			return reference.PlannedBatch{Profile: planned.Profile}, false, false, swapErr
		}
		return planned, sharedFirst, false, nil
	}
	rejected := make(map[int]reference.UpdateOutcome)
	rejectedTx := make(map[int]reference.TransactionUpdate)
	for {
		sharedFirst, swapConflict := reference.FindPartialSwapRejection(snap, planned.Outcomes, isPrivate)
		if swapConflict == nil {
			return planned, sharedFirst, false, nil
		}
		rejected[swapConflict.Index] = *swapConflict
		txRej := planned.TxUpdates[swapConflict.Index]
		txRej.Rejected = true
		rejectedTx[swapConflict.Index] = txRej

		subUpdates := make([]reference.Update, 0, len(batch.Updates)-len(rejected))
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
		subPlanned, subErr := reference.PlanBatch(ctx, format, props, snap, subBatch, validator)
		if subErr != nil {
			return reference.PlannedBatch{Profile: subPlanned.Profile}, false, false, subErr
		}
		outcomes := make([]reference.UpdateOutcome, len(batch.Updates))
		txUpdates := make([]reference.TransactionUpdate, len(batch.Updates))
		for idx, rej := range rejected {
			outcomes[idx] = rej
			txUpdates[idx] = rejectedTx[idx]
		}
		for subIdx, origIdx := range origIndices {
			o := subPlanned.Outcomes[subIdx]
			o.Index = origIdx
			outcomes[origIdx] = o
			txUpdates[origIdx] = subPlanned.TxUpdates[subIdx]
		}
		subPlanned.Outcomes = outcomes
		subPlanned.TxUpdates = txUpdates
		planned = subPlanned
	}
}

func planGenericLogBatch(
	ctx context.Context,
	format object.Format,
	props reference.StoreProperties,
	logProps reflog.Properties,
	snap map[string]reference.SnapshotEntry,
	batch reflog.Batch,
	validator reference.Validator,
	isPrivate func(string) bool,
	hasPrivate bool,
	refusesSwap bool,
) (reflog.PlannedBatch, bool, bool, error) {
	planned, err := reflog.PlanBatchLogs(ctx, format, props, logProps, snap, batch, validator, nil)
	if err != nil || !hasPrivate {
		return planned, false, false, err
	}
	if !refusesSwap {
		sharedFirst, swapErr := reference.ChooseCrossStackOrder(snap, planned.Outcomes, isPrivate)
		if swapErr != nil {
			return planned, false, true, nil
		}
		return planned, sharedFirst, false, nil
	}
	if !batch.Partial {
		sharedFirst, swapErr := reference.ChooseCrossStackOrder(snap, planned.Outcomes, isPrivate)
		if swapErr != nil {
			return reflog.PlannedBatch{Profile: planned.Profile}, false, false, swapErr
		}
		return planned, sharedFirst, false, nil
	}
	rejected := make(map[int]reference.UpdateOutcome)
	rejectedTx := make(map[int]reference.TransactionUpdate)
	for {
		sharedFirst, swapConflict := reference.FindPartialSwapRejection(snap, planned.Outcomes, isPrivate)
		if swapConflict == nil {
			return planned, sharedFirst, false, nil
		}
		rejected[swapConflict.Index] = *swapConflict
		txRej := planned.TxUpdates[swapConflict.Index]
		txRej.Rejected = true
		rejectedTx[swapConflict.Index] = txRej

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
		subPlanned, subErr := reflog.PlanBatchLogs(ctx, format, props, logProps, snap, subBatch, validator, nil)
		if subErr != nil {
			return reflog.PlannedBatch{Profile: subPlanned.Profile}, false, false, subErr
		}
		outcomes := make([]reference.UpdateOutcome, len(batch.Updates))
		txUpdates := make([]reference.TransactionUpdate, len(batch.Updates))
		for idx, rej := range rejected {
			outcomes[idx] = rej
			txUpdates[idx] = rejectedTx[idx]
		}
		for subIdx, origIdx := range origIndices {
			o := subPlanned.Outcomes[subIdx]
			o.Index = origIdx
			outcomes[origIdx] = o
			txUpdates[origIdx] = subPlanned.TxUpdates[subIdx]
		}
		logWrites := make([]reflog.PlannedLogWrite, len(subPlanned.LogWrites))
		for i, lw := range subPlanned.LogWrites {
			lw.UpdateIndex = origIndices[lw.UpdateIndex]
			logWrites[i] = lw
		}
		subPlanned.Outcomes = outcomes
		subPlanned.TxUpdates = txUpdates
		subPlanned.LogWrites = logWrites
		planned = subPlanned
	}
}
