package repository

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
)

type fetchOnMissKey struct{}

// WithFetchOnMiss returns a derived context requesting promised-absence target
// fetching before the held-target check of a repository batch or history
// mutation.
func WithFetchOnMiss(ctx context.Context) context.Context {
	if ctx == nil {
		panic("repository: nil context.Context in WithFetchOnMiss is misuse")
	}
	return context.WithValue(ctx, fetchOnMissKey{}, true)
}

// FetchOnMiss reports whether ctx requests promised-absence target fetching via
// [WithFetchOnMiss].
func FetchOnMiss(ctx context.Context) bool {
	if ctx == nil {
		panic("repository: nil context.Context in FetchOnMiss is misuse")
	}
	v, _ := ctx.Value(fetchOnMissKey{}).(bool)
	return v
}

// WithLogMetadata attaches reflog committer identity (including timestamp) and
// message metadata to ctx for batches evaluated under [reflog.HistoryPolicy] or
// [WithRecordHistory].
func WithLogMetadata(ctx context.Context, committer object.Identity, message string) context.Context {
	if ctx == nil {
		panic("repository: nil context.Context in WithLogMetadata is misuse")
	}
	return reflog.WithLogMetadata(ctx, committer, message)
}

// LogMetadataFromContext extracts the committer identity and message attached
// by [WithLogMetadata], if any.
func LogMetadataFromContext(ctx context.Context) (object.Identity, string, bool) {
	if ctx == nil {
		panic("repository: nil context.Context in LogMetadataFromContext is misuse")
	}
	return reflog.LogMetadataFromContext(ctx)
}

// WithRecordHistory returns a derived context requiring reflog history entries
// on all state-changing updates of a repository batch regardless of default
// [reflog.HistoryPolicy].
func WithRecordHistory(ctx context.Context) context.Context {
	if ctx == nil {
		panic("repository: nil context.Context in WithRecordHistory is misuse")
	}
	return reflog.WithRecordHistory(ctx)
}

// RecordHistoryFromContext reports whether ctx requires reflog recording via
// [WithRecordHistory].
func RecordHistoryFromContext(ctx context.Context) bool {
	if ctx == nil {
		panic("repository: nil context.Context in RecordHistoryFromContext is misuse")
	}
	return reflog.RecordHistoryFromContext(ctx)
}

type repoRefStore struct {
	repo       *Repository
	base       reference.Store
	fallbackID reference.StoreID
}

var (
	_ reference.Store                 = (*repoRefStore)(nil)
	_ reference.StoreUnwrapper        = (*repoRefStore)(nil)
	_ reference.CapabilityInterceptor = (*repoRefStore)(nil)
	_ reference.ValidatorReporter     = (*repoRefStore)(nil)
	_ reference.RawViewProvider       = (*repoRefStore)(nil)
	_ reference.StoreIdentityReporter = (*repoRefStore)(nil)
	_ reference.StoreRegionReporter   = (*repoRefStore)(nil)
	_ reference.SlotIdentityResolver  = (*repoRefStore)(nil)
	_ reflog.HistoryPolicyReporter    = (*repoRefStore)(nil)
)

func (s *repoRefStore) HistoryPolicy() reflog.HistoryPolicy {
	if s == nil || s.repo == nil {
		return nil
	}
	return s.repo.historyPolicy
}

func (s *repoRefStore) Format() object.Format {
	if s == nil || s.base == nil {
		return 0
	}
	return s.base.Format()
}

func (s *repoRefStore) UnwrapStore() reference.Store {
	if s == nil {
		return nil
	}
	return s.base
}

func (s *repoRefStore) RawStore() reference.Store {
	if s == nil {
		return nil
	}
	return reference.RawView(s.base)
}

func (s *repoRefStore) StoreIdentity() reference.StoreID {
	if s == nil || s.base == nil {
		return reference.StoreID{}
	}
	if sir, ok := reference.UnwrapAs[reference.StoreIdentityReporter](s.base); ok {
		if id := sir.StoreIdentity(); id.IsSet() {
			return id
		}
	}
	if id := reference.ResolveSlotIdentity(reference.RawView(s.base), "").Store; id.IsSet() {
		return id
	}
	if id := reference.ResolveSlotIdentity(s.base, "").Store; id.IsSet() {
		return id
	}
	return s.fallbackID
}

func (s *repoRefStore) StoreRegions() []reference.StoreRegion {
	if s == nil || s.base == nil {
		return nil
	}
	regs := reference.CollectStoreRegions(s.base)
	if len(regs) == 0 {
		if s.fallbackID.IsSet() {
			return []reference.StoreRegion{{Store: s.fallbackID}}
		}
		return nil
	}
	out := slices.Clone(regs)
	for i := range out {
		if !out[i].Store.IsSet() {
			out[i].Store = s.fallbackID
		}
	}
	return out
}

func (s *repoRefStore) ResolveSlotIdentity(rawName string) reference.SlotIdentity {
	if s == nil || s.base == nil {
		return reference.SlotIdentity{FullName: rawName}
	}
	slot := reference.ResolveSlotIdentity(reference.RawView(s.base), rawName)
	if !slot.Store.IsSet() {
		slot = reference.ResolveSlotIdentity(s.base, rawName)
	}
	if !slot.Store.IsSet() {
		slot.Store = s.fallbackID
	}
	return slot
}

type repoReportedValidator struct {
	baseVal reference.Validator
	pubVal  reference.Validator
}

func (v repoReportedValidator) Validate(ctx context.Context, req reference.ValidationRequest) error {
	switch req.Op {
	case reference.ValidateOpLookup, reference.ValidateOpStoredTarget:
		if v.baseVal != nil {
			return v.baseVal.Validate(ctx, req)
		}
		return nil
	default:
		if v.pubVal != nil {
			if err := v.pubVal.Validate(ctx, req); err != nil {
				names := []reference.Name{req.OriginalName}
				if !req.TargetName.IsZero() && req.TargetName != req.OriginalName {
					names = append(names, req.TargetName)
				}
				return wrapValidatorError(ctx, "validate", names, err)
			}
		}
		if v.baseVal != nil {
			return v.baseVal.Validate(ctx, req)
		}
		return nil
	}
}

func (s *repoRefStore) Validator() reference.Validator {
	if s == nil || s.repo == nil {
		return nil
	}
	baseVal := reference.ValidatorOf(s.base)
	if s.repo.refValidator == nil {
		return baseVal
	}
	return repoReportedValidator{
		baseVal: baseVal,
		pubVal:  s.repo.refValidator,
	}
}

func (s *repoRefStore) InterceptedCapabilities() []any {
	if s == nil || s.base == nil {
		return nil
	}
	return s.historyCapabilities()
}

func (s *repoRefStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if ctx == nil {
		panic("repository: nil context.Context in Lookup is misuse")
	}
	return s.base.Lookup(ctx, name)
}

func (s *repoRefStore) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if ctx == nil {
		panic("repository: nil context.Context in Each is misuse")
	}
	if fn == nil {
		panic("repository: nil callback in Each is misuse")
	}
	return s.base.Each(ctx, prefix, fn)
}

type targetKindValidator struct {
	base reference.Validator
	objs object.Reader
	rule reference.TargetKindRule
}

func (v *targetKindValidator) ProfileName() string {
	if pr, ok := v.base.(reference.ValidationProfileReporter); ok {
		return pr.ProfileName()
	}
	return ""
}

func (v *targetKindValidator) CompareResolvedOnNoDeref() bool {
	if nr, ok := v.base.(reference.NoDerefResolvedExpectationer); ok {
		return nr.CompareResolvedOnNoDeref()
	}
	return false
}

func (v *targetKindValidator) IncludeInScan(raw string) bool {
	return reference.IncludeInScan(v.base, raw)
}

func (v *targetKindValidator) IsNonReferenceMetadata(raw string) bool {
	return reference.IsNonReferenceMetadata(v.base, raw)
}

func (v *targetKindValidator) AdmitsNonMemberOperands() bool {
	return reference.AdmitsNonMemberOperands(v.base)
}

func (v *targetKindValidator) Validate(ctx context.Context, req reference.ValidationRequest) error {
	if v.base != nil {
		if err := v.base.Validate(ctx, req); err != nil {
			return err
		}
	}
	if req.Op == reference.ValidateOpUpdateTarget && !req.SkipObjectCheck && req.New.Kind() == reference.UpdateSet && req.New.Value().IsDirect() && v.rule != nil {
		tName := req.TargetName
		if tName.IsZero() {
			tName = req.OriginalName
		}
		wantKind, checkKind := v.rule(tName)
		if checkKind {
			id := req.New.Value().TargetID()
			obj, err := v.objs.Object(promisor.WithoutFetch(ctx), id)
			if err != nil {
				return err
			}
			if obj.Kind() != wantKind {
				return &reference.InvalidNewValueError{
					Name:   tName,
					Value:  req.New.Value(),
					Reason: fmt.Sprintf("expected %s object for %q, got %s (%s)", wantKind, tName, obj.Kind(), id),
				}
			}
		}
	}
	return nil
}

func (s *repoRefStore) bindPartialTargetKindValidator(partial, skipObjectCheck bool) reference.Store {
	if !partial || skipObjectCheck || s.repo.targetKindRule == nil {
		return s.base
	}
	tkVal := &targetKindValidator{
		base: reference.ValidatorOf(s.base),
		objs: s.repo.baseObjs,
		rule: s.repo.targetKindRule,
	}
	if vb, ok := s.base.(reference.ValidatorBindable); ok {
		return vb.WithValidator(tkVal)
	}
	return reference.WrapValidator(s.base, tkVal)
}

func (s *repoRefStore) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	if ctx == nil {
		panic("repository: nil context.Context in Update is misuse")
	}
	cb := reference.ChainTransactionHooks(s.repo.txHook, batch.Callback)
	prep, cCtx, releaseCoord, prepRes, err := s.prepareBatch(
		ctx,
		batch.Updates,
		batch.Partial,
		batch.MaxSymrefDepth,
		batch.SkipObjectCheck,
		batch.LockTimeout,
		cb,
		batch.SuppressCommitNote,
		nil,
	)
	if err != nil {
		return prepRes, err
	}
	defer releaseCoord()

	execBase := s.bindPartialTargetKindValidator(batch.Partial, batch.SkipObjectCheck)
	recordAll := RecordHistoryFromContext(cCtx)
	if bu, hasBU := reference.UnwrapAs[reflog.BatchUpdater](execBase); hasBU && (s.repo.historyPolicy != nil || recordAll) {
		committer, msg, _ := LogMetadataFromContext(cCtx)
		logUpdates := make([]reflog.BatchUpdate, len(batch.Updates))
		anyLogged := false
		for i, u := range batch.Updates {
			lu := reflog.BatchUpdate{
				Name:    u.Name,
				Old:     u.Old,
				New:     u.New,
				NoDeref: u.NoDeref,
			}
			if !prep.rejected[i] {
				tName := prep.resolvedTargets[i]
				if tName.IsZero() {
					tName = u.Name
				}
				cur := prep.curStates[i]
				if stateChanges(cur.exists, cur.val, cur.broken, u.New) {
					shouldLog := recordAll
					if !shouldLog && s.repo.historyPolicy != nil {
						var pErr error
						shouldLog, pErr = s.repo.historyPolicy.ShouldLog(cCtx, tName, cur.exists)
						if pErr != nil {
							return reference.BatchResult{}, pErr
						}
					}
					if shouldLog {
						lu.Log = opt.Of(reflog.Input{
							Committer: committer,
							Message:   msg,
						})
						anyLogged = true
					}
				}
			}
			logUpdates[i] = lu
		}
		if anyLogged {
			logRes, uErr := bu.UpdateWithLog(cCtx, reflog.Batch{
				Updates:            logUpdates,
				Partial:            batch.Partial,
				MaxSymrefDepth:     batch.MaxSymrefDepth,
				LockTimeout:        batch.LockTimeout,
				Callback:           cb,
				SuppressCommitNote: batch.SuppressCommitNote,
				SkipObjectCheck:    batch.SkipObjectCheck,
			})
			return reflog.ToRefBatchResult(logRes), uErr
		}
	}

	outBatch := batch
	outBatch.Updates = slices.Clone(batch.Updates)
	outBatch.Callback = cb
	return execBase.Update(cCtx, outBatch)
}

type refCurrentState struct {
	val    reference.Value
	exists bool
	broken bool
}

type preparedRepoBatch struct {
	resolvedTargets []reference.Name
	curStates       []refCurrentState
	rejected        []bool
}

func newBrokenStoredProbe(ctx context.Context, base reference.Store) func(string) (bool, error) {
	probeCtx := context.WithoutCancel(ctx)
	rawView := reference.RawView(base)
	var (
		scanned bool
		broken  map[string]bool
	)
	return func(raw string) (bool, error) {
		if base == nil {
			return false, nil
		}
		if nObj, nErr := reference.NewName(raw); nErr == nil && rawView != nil {
			val, lErr := rawView.Lookup(probeCtx, nObj)
			if lErr != nil {
				if errors.Is(lErr, reference.ErrCorrupt) && reference.IncludeInScan(reference.ValidatorOf(base), raw) {
					return true, nil
				}
				if !errors.Is(lErr, reference.ErrNotExist) && !errors.Is(lErr, reference.ErrCorrupt) {
					return false, lErr
				}
			} else if baseVal := reference.ValidatorOf(base); baseVal != nil {
				if vErr := reference.ValidateName(probeCtx, reference.ValidateOpLookup, nObj, baseVal); vErr != nil {
					if errors.Is(vErr, reference.ErrInvalidName) && reference.IncludeInScan(baseVal, raw) {
						return true, nil
					}
					if !errors.Is(vErr, reference.ErrInvalidName) {
						return false, vErr
					}
				} else if val.IsSymbolic() {
					if sErr := reference.ValidateStoredSymbolicTarget(probeCtx, nObj, val.Target().String(), baseVal); sErr != nil {
						if errors.Is(sErr, reference.ErrCorrupt) && reference.IncludeInScan(baseVal, raw) {
							return true, nil
						}
						if !errors.Is(sErr, reference.ErrCorrupt) {
							return false, sErr
						}
					}
				}
			}
		}
		if !scanned {
			if err := base.Each(probeCtx, "", func(r reference.Ref) error {
				if r.Broken {
					if broken == nil {
						broken = make(map[string]bool)
					}
					broken[r.Name] = true
				}
				return nil
			}); err != nil {
				return false, err
			}
			scanned = true
		}
		return broken[raw], nil
	}
}

func (s *repoRefStore) prepareBatch(
	ctx context.Context,
	updates []reference.Update,
	partial bool,
	maxSymrefDepth int,
	skipObjectCheck bool,
	lockTimeout opt.Val[time.Duration],
	cb reference.TransactionHook,
	suppressCommitNote bool,
	extraPreCancel func(preCtx context.Context, baseVal reference.Validator) error,
) (preparedRepoBatch, context.Context, func(), reference.BatchResult, error) {
	r := s.repo
	baseVal := reference.ValidatorOf(s.base)
	preCtx := context.WithoutCancel(ctx)
	bc, hasBC := reference.UnwrapAs[reference.BatchCoordinator](s.base)

	var (
		earlyCoordCtx  context.Context
		earlyRelease   func()
		keepEarlyCoord bool
	)
	defer func() {
		if !keepEarlyCoord && earlyRelease != nil {
			earlyRelease()
		}
	}()

	rawBrokenProbe := newBrokenStoredProbe(ctx, s.base)
	brokenProbe := func(raw string) (bool, error) {
		if hasBC && earlyRelease == nil {
			probeCoordCtx := ctx
			probeTimeout := lockTimeout
			if ctx.Err() != nil {
				probeCoordCtx = preCtx
				probeTimeout = opt.Of(time.Duration(0))
			}
			cCtx, rel, cErr := bc.AcquireBatchCoordination(probeCoordCtx, probeTimeout)
			if cErr != nil {
				if len(updates) > 0 {
					cErr = reference.AttachBatchError(cErr, updates, 0, nil, "")
				}
				return false, cErr
			}
			earlyCoordCtx = cCtx
			earlyRelease = rel
		}
		return rawBrokenProbe(raw)
	}

	// 1. Structural framing, base-validator name syntax, and hash-format check runs
	// unconditionally ahead of ctx.Err.
	if d, ok := lockTimeout.Get(); ok && d < 0 {
		if hasBC {
			if _, _, err := bc.AcquireBatchCoordination(preCtx, lockTimeout); err != nil {
				return preparedRepoBatch{}, ctx, nil, reference.BatchResult{}, err
			}
		} else {
			res, err := s.base.Update(preCtx, reference.Batch{LockTimeout: lockTimeout})
			if err != nil {
				return preparedRepoBatch{}, ctx, nil, res, err
			}
		}
	}
	if err := reference.ValidateBatchOperandNames(preCtx, updates, baseVal, brokenProbe); err != nil {
		return preparedRepoBatch{}, ctx, nil, reference.BatchResult{}, err
	}
	if extraPreCancel != nil {
		if err := extraPreCancel(preCtx, baseVal); err != nil {
			return preparedRepoBatch{}, ctx, nil, reference.BatchResult{}, err
		}
	}

	rejected := make([]bool, len(updates))
	cancelled := ctx.Err() != nil
	for i, u := range updates {
		valErr := reference.CheckBatchNewValue(preCtx, r.format, u, reference.Name{}, false, true, i, nil)
		if valErr != nil {
			if !partial || cancelled {
				return preparedRepoBatch{}, ctx, nil, reference.BatchResult{}, valErr
			}
			rejected[i] = true
		}
	}

	// 2. Initial cancellation check before reading or mutating any part.
	if err := ctx.Err(); err != nil {
		return preparedRepoBatch{}, ctx, nil, reference.BatchResult{}, err
	}

	// 2b. Authorize and deliver PhasePreparing before acquiring coordination or
	// reading reference/worktree state.
	baseSessionCtx := ctx
	if earlyCoordCtx != nil {
		baseSessionCtx = earlyCoordCtx
	}
	sess, sCtx := reference.EnsureTransactionSession(baseSessionCtx, reference.Batch{
		Updates:            updates,
		Partial:            partial,
		MaxSymrefDepth:     maxSymrefDepth,
		LockTimeout:        lockTimeout,
		Callback:           cb,
		SuppressCommitNote: suppressCommitNote,
		SkipObjectCheck:    skipObjectCheck,
	})
	if prepRes, prepErr := sess.Preparing(sCtx, "repository-update-preparing"); prepErr != nil {
		return preparedRepoBatch{}, sCtx, nil, prepRes, prepErr
	}

	cCtx := sCtx
	releaseSubCoord := func() {}
	if hasBC {
		var acqErr error
		cCtx, releaseSubCoord, acqErr = bc.AcquireBatchCoordination(sCtx, lockTimeout)
		if acqErr != nil {
			if len(updates) > 0 {
				acqErr = reference.AttachBatchError(acqErr, updates, 0, nil, "")
			}
			noteErr := sess.AbortInitial(sCtx)
			return preparedRepoBatch{}, sCtx, nil, reference.BatchResult{NotificationErr: noteErr}, acqErr
		}
	}
	keepEarlyCoord = true
	releaseCoord := func() {
		releaseSubCoord()
		if earlyRelease != nil {
			earlyRelease()
		}
	}
	abortPrep := func(retErr error) (preparedRepoBatch, context.Context, func(), reference.BatchResult, error) {
		releaseCoord()
		noteErr := sess.AbortInitial(cCtx)
		return preparedRepoBatch{}, cCtx, nil, reference.BatchResult{NotificationErr: noteErr}, retErr
	}

	brokenProbe = newBrokenStoredProbe(cCtx, s.base)
	rawView := reference.RawView(s.base)
	resolvedTargets := make([]reference.Name, len(updates))
	curStates := make([]refCurrentState, len(updates))
	resErrs := make([]error, len(updates))

	for i, u := range updates {
		tName, cur, rErr := resolveBatchUpdateTarget(cCtx, rawView, u, i, maxSymrefDepth, brokenProbe)
		if rErr != nil {
			if !errors.Is(rErr, reference.ErrUnresolvable) && !errors.Is(rErr, reference.ErrCorrupt) {
				return abortPrep(rErr)
			}
			resErrs[i] = rErr
			if !tName.IsZero() {
				resolvedTargets[i] = tName
			} else {
				resolvedTargets[i] = u.Name
			}
			continue
		}
		resolvedTargets[i] = tName
		curStates[i] = cur
	}

	// 3. Publication admission via ReferenceValidator.
	if r.refValidator != nil {
		for i, u := range updates {
			if rejected[i] {
				continue
			}
			uCopy := reference.CloneUpdate(u)
			tName := resolvedTargets[i]
			if tName.IsZero() {
				tName = uCopy.Name
			}
			if err := r.refValidator.Validate(cCtx, reference.ValidationRequest{
				Op:              reference.ValidateOpUpdateOperand,
				OriginalName:    uCopy.Name,
				Old:             uCopy.Old,
				New:             uCopy.New,
				NoDeref:         uCopy.NoDeref,
				SkipObjectCheck: skipObjectCheck,
			}); err != nil {
				return abortPrep(wrapValidatorError(cCtx, "update", []reference.Name{uCopy.Name}, err))
			}
			names := []reference.Name{uCopy.Name}
			if tName != uCopy.Name {
				names = append(names, tName)
			}
			if err := r.refValidator.Validate(cCtx, reference.ValidationRequest{
				Op:              reference.ValidateOpUpdateTarget,
				OriginalName:    uCopy.Name,
				TargetName:      tName,
				Old:             uCopy.Old,
				New:             uCopy.New,
				NoDeref:         uCopy.NoDeref,
				SkipObjectCheck: skipObjectCheck,
			}); err != nil {
				return abortPrep(wrapValidatorError(cCtx, "update", names, err))
			}
		}
	}

	localCtx := promisor.WithoutFetch(cCtx)

	// On Partial batches, evaluate non-object baseVal checks before FetchOnMiss/UnheldTarget
	// so per-item Tier 1 rejected updates do not trigger fetches or UnheldTarget failures.
	if partial && baseVal != nil {
		for i, u := range updates {
			if rejected[i] {
				continue
			}
			hasTarget := resErrs[i] == nil && !resolvedTargets[i].IsZero()
			if valErr := reference.CheckBatchNewValue(localCtx, r.format, u, resolvedTargets[i], hasTarget, true, i, baseVal); valErr != nil {
				if errors.Is(valErr, reference.ErrInvalidNewValue) {
					rejected[i] = true
					continue
				}
				return abortPrep(valErr)
			}
		}
	}

	// 4. Explicit batch FetchOnMiss for promised target absences.
	if !skipObjectCheck && FetchOnMiss(cCtx) && r.promisorFetcher != nil {
		var candidateIDs []object.ID
		for i, u := range updates {
			if rejected[i] {
				continue
			}
			if u.New.Kind() == reference.UpdateSet && u.New.Value().IsDirect() {
				candidateIDs = append(candidateIDs, u.New.Value().TargetID())
				if peeled, ok := u.New.Value().PeeledID(); ok {
					candidateIDs = append(candidateIDs, peeled)
				}
			}
		}
		if err := r.fetchMissingPromisedIDs(cCtx, candidateIDs); err != nil {
			return abortPrep(err)
		}
	}

	// 5. Held-target check.
	if !skipObjectCheck {
		for i, u := range updates {
			if rejected[i] || u.New.Kind() != reference.UpdateSet || !u.New.Value().IsDirect() {
				continue
			}
			val := u.New.Value()
			if err := r.checkTargetIDHeld(localCtx, u, val.TargetID()); err != nil {
				return abortPrep(err)
			}
			if peeled, ok := val.PeeledID(); ok {
				if err := r.checkTargetIDHeld(localCtx, u, peeled); err != nil {
					return abortPrep(err)
				}
			}
		}
	}

	// On Partial batches, evaluate object-checking baseVal and TargetKindRule per-item
	// after UnheldTarget and before CheckedOutBranch so Tier 1 rejected items do not
	// fail the whole partial batch with CheckedOutBranch.
	if partial && !skipObjectCheck {
		if baseVal != nil {
			for i, u := range updates {
				if rejected[i] {
					continue
				}
				hasTarget := resErrs[i] == nil && !resolvedTargets[i].IsZero()
				if valErr := reference.CheckBatchNewValue(localCtx, r.format, u, resolvedTargets[i], hasTarget, false, i, baseVal); valErr != nil {
					if errors.Is(valErr, reference.ErrInvalidNewValue) {
						rejected[i] = true
						continue
					}
					return abortPrep(valErr)
				}
			}
		}
		if r.targetKindRule != nil {
			for i, u := range updates {
				if rejected[i] || resErrs[i] != nil || u.New.Kind() != reference.UpdateSet || !u.New.Value().IsDirect() {
					continue
				}
				tName := resolvedTargets[i]
				if tName.IsZero() {
					tName = u.Name
				}
				if err := r.checkTargetObjectKind(localCtx, u, i, tName, u.New.Value().TargetID()); err != nil {
					if errors.Is(err, reference.ErrInvalidNewValue) {
						rejected[i] = true
						continue
					}
					return abortPrep(err)
				}
			}
		}
	}

	// 6. Checked-out branch guard runs immediately after UnheldTarget and ahead of
	// atomic TargetKindRule / resErrs.
	if err := r.checkBatchCheckedOut(cCtx, s, updates, resolvedTargets, curStates, rejected); err != nil {
		return abortPrep(err)
	}

	// 7. Target-kind check on atomic (!partial) batches.
	if !partial && !skipObjectCheck && r.targetKindRule != nil {
		for i, u := range updates {
			if rejected[i] || resErrs[i] != nil || u.New.Kind() != reference.UpdateSet || !u.New.Value().IsDirect() {
				continue
			}
			tName := resolvedTargets[i]
			if tName.IsZero() {
				tName = u.Name
			}
			if err := r.checkTargetObjectKind(localCtx, u, i, tName, u.New.Value().TargetID()); err != nil {
				return abortPrep(err)
			}
		}
	}

	return preparedRepoBatch{
		resolvedTargets: resolvedTargets,
		curStates:       curStates,
		rejected:        rejected,
	}, cCtx, releaseCoord, reference.BatchResult{}, nil
}

func resolveBatchUpdateTarget(
	ctx context.Context,
	rawView reference.Store,
	u reference.Update,
	idx int,
	maxSymrefDepth int,
	brokenProbe func(string) (bool, error),
) (reference.Name, refCurrentState, error) {
	if rawView == nil {
		return u.Name, refCurrentState{}, nil
	}
	isUnconstrainedDelete := u.New.Kind() == reference.UpdateDelete && u.Old.Kind() == reference.ExpectAnything
	if isUnconstrainedDelete {
		if _, nErr := reference.NewName(u.Name.String()); nErr != nil && brokenProbe != nil {
			broken, pErr := brokenProbe(u.Name.String())
			if pErr != nil {
				return u.Name, refCurrentState{}, pErr
			}
			if broken {
				return u.Name, refCurrentState{exists: true, broken: true}, nil
			}
		}
	}

	lookupOne := func(n reference.Name) (refCurrentState, error) {
		v, err := rawView.Lookup(ctx, n)
		if err != nil {
			if errors.Is(err, reference.ErrNotExist) {
				return refCurrentState{}, nil
			}
			if errors.Is(err, reference.ErrCorrupt) && isUnconstrainedDelete && n == u.Name {
				return refCurrentState{exists: true, broken: true}, nil
			}
			return refCurrentState{}, err
		}
		if isUnconstrainedDelete && n == u.Name && brokenProbe != nil {
			broken, pErr := brokenProbe(n.String())
			if pErr != nil {
				return refCurrentState{}, pErr
			}
			if broken {
				return refCurrentState{exists: true, broken: true}, nil
			}
		}
		return refCurrentState{val: v, exists: true}, nil
	}

	if u.NoDeref {
		cur, err := lookupOne(u.Name)
		return u.Name, cur, err
	}

	effMax := maxSymrefDepth
	if effMax <= 0 {
		effMax = defaultMaxSymrefDepth
	}
	visited := map[string]struct{}{u.Name.String(): {}}
	chain := []reference.Name{u.Name}
	curName := u.Name
	steps := 0

	for {
		cur, err := lookupOne(curName)
		if err != nil {
			return curName, refCurrentState{}, err
		}
		if !cur.exists || cur.broken || cur.val.IsDirect() {
			return curName, cur, nil
		}
		next := cur.val.Target()
		if _, wErr := reference.NewName(next.String()); wErr != nil {
			return curName, refCurrentState{}, &reference.CorruptError{
				Location: curName.String(),
				Detail:   wErr.Error(),
			}
		}
		chain = append(chain, next)
		steps++
		if _, cycle := visited[next.String()]; cycle {
			return reference.Name{}, refCurrentState{}, &reference.UnresolvableError{
				Start:   u.Name,
				Chain:   slices.Clone(chain),
				IsCycle: true,
				Update:  reference.CloneUpdatePtr(u),
				Index:   idx,
			}
		}
		if steps > effMax {
			return reference.Name{}, refCurrentState{}, &reference.UnresolvableError{
				Start:    u.Name,
				Chain:    slices.Clone(chain),
				HopLimit: effMax,
				Update:   reference.CloneUpdatePtr(u),
				Index:    idx,
			}
		}
		visited[next.String()] = struct{}{}
		curName = next
	}
}

func (r *Repository) fetchMissingPromisedIDs(ctx context.Context, ids []object.ID) error {
	if len(ids) == 0 || r.promisorFetcher == nil {
		return nil
	}
	localCtx := promisor.WithoutFetch(ctx)
	seen := make(map[object.ID]struct{}, len(ids))
	var toFetch []object.ID
	for _, id := range ids {
		if !id.IsSet() || id.IsNull() {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		held, err := r.baseObjs.Has(localCtx, id)
		if err != nil {
			return err
		}
		if held {
			continue
		}
		promised, pErr := r.isPromisedAbsence(localCtx, id)
		if pErr != nil {
			return pErr
		}
		if promised {
			toFetch = append(toFetch, id)
		}
	}
	if len(toFetch) == 0 {
		return nil
	}
	return r.promisorFetcher.Fetch(ctx, toFetch...)
}

func (r *Repository) isPromisedAbsence(localCtx context.Context, id object.ID) (bool, error) {
	_, promised, err := promisor.IsPromised(localCtx, r.baseObjs, id)
	if err != nil || promised {
		return promised, err
	}
	_, oErr := r.baseObjs.Object(localCtx, id)
	if oErr == nil {
		return false, nil
	}
	if errors.Is(oErr, promisor.ErrPromised) {
		return true, nil
	}
	if errors.Is(oErr, object.ErrNotFound) {
		return false, nil
	}
	return false, oErr
}

func (r *Repository) checkTargetIDHeld(localCtx context.Context, u reference.Update, id object.ID) error {
	held, err := r.baseObjs.Has(localCtx, id)
	if err != nil {
		return err
	}
	if !held {
		return &UnheldTargetError{
			Update: reference.CloneUpdate(u),
			Target: id,
		}
	}
	return nil
}

func (r *Repository) checkTargetObjectKind(
	localCtx context.Context,
	u reference.Update,
	idx int,
	targetName reference.Name,
	id object.ID,
) error {
	if r.targetKindRule == nil {
		return nil
	}
	wantKind, checkKind := r.targetKindRule(targetName)
	if !checkKind {
		return nil
	}
	obj, err := r.baseObjs.Object(localCtx, id)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
			return &UnheldTargetError{
				Update: reference.CloneUpdate(u),
				Target: id,
			}
		}
		return err
	}
	if obj.Kind() != wantKind {
		return &reference.InvalidNewValueError{
			Name:   targetName,
			Value:  u.New.Value(),
			Reason: fmt.Sprintf("expected %s object for %q, got %s (%s)", wantKind, targetName, obj.Kind(), id),
			Update: reference.CloneUpdatePtr(u),
			Index:  idx,
		}
	}
	return nil
}

func stateChanges(curExists bool, curVal reference.Value, curBroken bool, next reference.NewState) bool {
	switch next.Kind() {
	case reference.UpdateUnchanged:
		return false
	case reference.UpdateDelete:
		return curExists
	case reference.UpdateSet:
		if !curExists || curBroken {
			return true
		}
		nv := next.Value()
		if curVal.Kind() != nv.Kind() {
			return true
		}
		if nv.IsDirect() {
			return curVal.TargetID() != nv.TargetID()
		}
		if nv.IsSymbolic() {
			return curVal.Target() != nv.Target()
		}
		return true
	default:
		return false
	}
}

func wrapValidatorError(ctx context.Context, op string, names []reference.Name, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		if cErr := ctx.Err(); cErr != nil {
			return cErr
		}
		return err
	}
	if errors.Is(err, reference.ErrStorageFailure) ||
		errors.Is(err, object.ErrStorageFailure) ||
		errors.Is(err, reference.ErrCorrupt) ||
		errors.Is(err, object.ErrCorrupt) {
		return err
	}
	var pd *PublicationDeniedError
	if errors.As(err, &pd) {
		return err
	}
	return &PublicationDeniedError{
		Operation: op,
		Names:     slices.Clone(names),
		Reason:    err.Error(),
		Cause:     err,
	}
}
