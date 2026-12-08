package reflog

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// Backend is the minimal log storage primitive paired with a pure
// [reference.Store] by [Attach] and [AttachWithOptions].
type Backend interface {
	HistoryReader
	PropertyReporter
	// SetHistory replaces the stored newest-first entries for name when exists
	// is true, or deletes name's log when exists is false.
	SetHistory(ctx context.Context, name reference.Name, newestFirst []Entry, exists bool) error
}

// AttachOptions configures writer-lock contention behavior for [AttachWithOptions].
type AttachOptions struct {
	// LockTimeout bounds how long writer operations wait for the attached
	// store's serialization lock when no per-call LockTimeout override is given:
	// 0 fails immediately with [*reference.LockHeldError] on contention,
	// > 0 waits up to LockTimeout, and < 0 waits bounded only by ctx.Done().
	LockTimeout time.Duration
}

// DefaultAttachOptions returns standard [AttachOptions] failing immediately on
// contention (`LockTimeout: 0`).
func DefaultAttachOptions() AttachOptions {
	return AttachOptions{}
}

func validateLockTimeoutOverride(override opt.Val[time.Duration]) error {
	if d, ok := override.Get(); ok && d < 0 {
		return &reference.StorageFailureError{Op: "validate-lock-timeout", Err: errors.New("negative lock timeout")}
	}
	return nil
}

type attachedShared struct {
	writeCh     chan struct{}
	lockTimeout time.Duration
	backend     Backend
}

type attachedStore struct {
	reference.StoreDecorator
	shared       *attachedShared
	validator    reference.Validator
	hasOverride  bool
	baseBindable bool
}

var (
	_ reference.Store                 = (*attachedStore)(nil)
	_ reference.StoreUnwrapper        = (*attachedStore)(nil)
	_ reference.CapabilityInterceptor = (*attachedStore)(nil)
	_ reference.CapabilityRestrictor  = (*attachedStore)(nil)
	_ reference.ValidatorReporter     = (*attachedStore)(nil)
	_ reference.ValidatorBindable     = (*attachedStore)(nil)
	_ reference.RawViewProvider       = (*attachedStore)(nil)
	_ reference.StoreIdentityReporter = (*attachedStore)(nil)
	_ reference.StoreRegionReporter   = (*attachedStore)(nil)
	_ PropertyReporter                = (*attachedStore)(nil)
	_ Store                           = (*attachedStore)(nil)
)

// Attach decorates a pure [reference.Store] with a reflog [Backend] using zero
// [AttachOptions], returning a [reference.Store] that also implements [Store]
// and [PropertyReporter].
func Attach(refStore reference.Store, backend Backend) reference.Store {
	return AttachWithOptions(refStore, backend, AttachOptions{})
}

// AttachWithOptions decorates a pure [reference.Store] with a reflog [Backend]
// using opts, returning a [reference.Store] that also implements [Store] and
// [PropertyReporter].
func AttachWithOptions(refStore reference.Store, backend Backend, opts AttachOptions) reference.Store {
	if refStore == nil {
		panic("reflog: nil reference.Store in Attach is misuse")
	}
	if backend == nil {
		panic("reflog: nil Backend in Attach is misuse")
	}
	return &attachedStore{
		StoreDecorator: reference.StoreDecorator{Base: refStore},
		shared: &attachedShared{
			writeCh:     make(chan struct{}, 1),
			lockTimeout: opts.LockTimeout,
			backend:     backend,
		},
	}
}

func (s *attachedStore) needsOwnReadValidation() bool {
	return s.hasOverride && s.validator != nil && !s.baseBindable
}

func (s *attachedStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if s.needsOwnReadValidation() {
		return reference.LookupValidated(ctx, s.Base, s.validator, name)
	}
	return s.Base.Lookup(ctx, name)
}

func (s *attachedStore) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if s.needsOwnReadValidation() {
		return reference.EachValidated(ctx, s.Base, s.validator, prefix, fn)
	}
	return s.Base.Each(ctx, prefix, fn)
}

type attachedObjectIndexReader struct {
	s  *attachedStore
	oi reference.ObjectIndexReader
}

func (a attachedObjectIndexReader) RefsForObject(ctx context.Context, id object.ID) ([]reference.Name, error) {
	return reference.RefsForObjectValidated(ctx, a.s.Format(), a.oi, a.s.validator, id)
}

type attachedPeeledScanner struct {
	s  *attachedStore
	ps reference.PeeledScanner
}

func (a attachedPeeledScanner) EachPeeled(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return reference.EachPeeledValidated(ctx, a.s.validator, prefix, func(cb func(reference.Ref) error) error {
		return a.ps.EachPeeled(ctx, prefix, cb)
	}, fn)
}

type attachedStoreWithProps struct {
	*attachedStore
	pr reference.PropertyReporter
}

func (a attachedStoreWithProps) Properties() reference.StoreProperties {
	return a.pr.Properties()
}

func (s *attachedStore) InterceptedCapabilities() []any {
	var caps []any
	if pr, ok := reference.UnwrapAs[reference.PropertyReporter](s.Base); ok {
		caps = append(caps, attachedStoreWithProps{attachedStore: s, pr: pr})
	}
	if s.needsOwnReadValidation() {
		if oi, ok := reference.UnwrapAs[reference.ObjectIndexReader](s.Base); ok {
			caps = append(caps, attachedObjectIndexReader{s: s, oi: oi})
		}
		if ps, ok := reference.UnwrapAs[reference.PeeledScanner](s.Base); ok {
			caps = append(caps, attachedPeeledScanner{s: s, ps: ps})
		}
	}
	return caps
}

func (s *attachedStore) CapabilityRestrictions() reference.CapabilityRestriction {
	if s.needsOwnReadValidation() {
		return reference.RestrictConcrete | reference.RestrictMutations | reference.RestrictReads
	}
	return reference.RestrictConcrete | reference.RestrictMutations
}

func (s *attachedStore) ReflogProperties() Properties {
	return s.shared.backend.ReflogProperties()
}

func (s *attachedStore) Validator() reference.Validator {
	if s.hasOverride {
		return s.validator
	}
	return reference.ValidatorOf(s.Base)
}

func (s *attachedStore) WithValidator(v reference.Validator) reference.Store {
	v = reference.NormalizeValidator(v)
	if v == nil && s.validator == nil && (s.hasOverride || reference.ValidatorOf(s.Base) == nil) {
		return s
	}
	base := s.Base
	baseBindable := false
	if vb, ok := s.Base.(reference.ValidatorBindable); ok {
		if next := vb.WithValidator(v); next != nil {
			base = next
			baseBindable = true
		}
	}
	return &attachedStore{
		StoreDecorator: reference.StoreDecorator{Base: base},
		shared:         s.shared,
		validator:      v,
		hasOverride:    true,
		baseBindable:   baseBindable,
	}
}

func (s *attachedStore) RawStore() reference.Store {
	rawBase := reference.RawView(s.Base)
	if _, hasRV := reference.UnwrapAs[reference.RawViewProvider](s.Base); !hasRV && reference.ValidatorOf(rawBase) != nil {
		return nil
	}
	return &attachedStore{
		StoreDecorator: reference.StoreDecorator{Base: rawBase},
		shared:         s.shared,
		hasOverride:    true,
	}
}

func (s *attachedStore) StoreIdentity() reference.StoreID {
	if ir, ok := s.Base.(reference.StoreIdentityReporter); ok {
		if id := ir.StoreIdentity(); id.IsSet() {
			return id
		}
	}
	return reference.StoreIDFrom(s.shared)
}

func (s *attachedStore) StoreRegions() []reference.StoreRegion {
	return reference.CollectStoreRegions(s.Base)
}

func (s *attachedStore) acquireLock(ctx context.Context, resource string, override opt.Val[time.Duration]) (func(), error) {
	if d, ok := override.Get(); ok {
		if d < 0 {
			return nil, &reference.StorageFailureError{Op: "validate-lock-timeout", Err: errors.New("negative lock timeout")}
		}
		return reference.AcquireChannelLock(ctx, s.shared.writeCh, d, resource, "")
	}
	if s.shared.lockTimeout >= 0 {
		return reference.AcquireChannelLock(ctx, s.shared.writeCh, s.shared.lockTimeout, resource, "")
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	makeRelease := func() func() {
		var once sync.Once
		return func() {
			once.Do(func() { <-s.shared.writeCh })
		}
	}
	select {
	case s.shared.writeCh <- struct{}{}:
		return makeRelease(), nil
	default:
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case s.shared.writeCh <- struct{}{}:
		return makeRelease(), nil
	}
}

type stagedLogMutation struct {
	name        reference.Name
	prevExists  bool
	prevEntries []Entry
	nextExists  bool
	nextEntries []Entry
}

func (s *attachedStore) snapshotRefs(ctx context.Context) (map[string]reference.SnapshotEntry, error) {
	snap, _, err := s.snapshotRefsWithRaw(ctx)
	return snap, err
}

func (s *attachedStore) snapshotRefsWithRaw(ctx context.Context) (map[string]reference.SnapshotEntry, map[string]reference.Value, error) {
	v := s.Validator()
	raw := reference.RawView(s.Base)
	snap := make(map[string]reference.SnapshotEntry)
	rawValues := make(map[string]reference.Value)
	err := raw.Each(ctx, "", func(ref reference.Ref) error {
		if !ref.Broken {
			rawValues[ref.Name] = ref.Value
		}
		entry := reference.SnapshotEntry{
			Value:            ref.Value,
			Broken:           ref.Broken,
			BrokenDetail:     ref.BrokenDetail,
			ExcludedFromEach: !reference.IncludeInScan(v, ref.Name),
			RawBytes:         slices.Clone(ref.RawBytes),
		}
		if !entry.Broken {
			if _, nErr := reference.NewName(ref.Name); nErr != nil {
				entry.Broken = true
				entry.BrokenDetail = nErr.Error()
			} else if v != nil {
				if vErr := v.Validate(ctx, reference.ValidationRequest{
					Op:           reference.ValidateOpLookup,
					OriginalName: reference.RawName(ref.Name),
					TargetName:   reference.RawName(ref.Name),
				}); vErr != nil {
					if !errors.Is(vErr, reference.ErrInvalidName) {
						return vErr
					}
					entry.Broken = true
					entry.BrokenDetail = vErr.Error()
				} else {
					eff, effErr := reference.EffectiveSnapshotEntry(ctx, ref.Name, entry, v)
					if effErr != nil {
						return effErr
					}
					entry = eff
				}
			}
		}
		snap[ref.Name] = entry
		return nil
	})
	return snap, rawValues, err
}

func (s *attachedStore) stageBatchLogs(
	ctx context.Context,
	logProps Properties,
	curSnap map[string]reference.SnapshotEntry,
	planned PlannedBatch,
) ([]stagedLogMutation, error) {
	if logProps.Retention == RetentionNone {
		return nil, nil
	}
	var order []reference.Name
	states := make(map[string]*stagedLogMutation)
	ensureState := func(name reference.Name) (*stagedLogMutation, error) {
		key := name.String()
		if st, ok := states[key]; ok {
			return st, nil
		}
		prevExists, err := s.shared.backend.HasHistory(ctx, name)
		if err != nil {
			return nil, err
		}
		var prevEntries []Entry
		if prevExists {
			prevEntries, err = s.shared.backend.History(ctx, name)
			if err != nil {
				return nil, err
			}
			prevEntries = slices.Clone(prevEntries)
		}
		st := &stagedLogMutation{
			name:        name,
			prevExists:  prevExists,
			prevEntries: prevEntries,
			nextExists:  prevExists,
			nextEntries: slices.Clone(prevEntries),
		}
		states[key] = st
		order = append(order, name)
		return st, nil
	}

	for _, out := range planned.Outcomes {
		if !out.Applied || out.Update.New.Kind() != reference.UpdateDelete {
			continue
		}
		prev, existed := curSnap[out.Target.String()]
		switch logProps.Retention {
		case RetentionDeletedOnRefDelete:
			st, err := ensureState(out.Target)
			if err != nil {
				return nil, err
			}
			st.nextExists = false
			st.nextEntries = nil
		case RetentionSurvivesSymbolicDelete:
			if existed && !prev.Broken && prev.Value.IsDirect() {
				st, err := ensureState(out.Target)
				if err != nil {
					return nil, err
				}
				st.nextExists = false
				st.nextEntries = nil
			}
		case RetentionSurvivesAllDeletes:
		}
	}

	for _, lw := range planned.LogWrites {
		out := planned.Outcomes[lw.UpdateIndex]
		if out.Update.New.Kind() == reference.UpdateDelete && lw.Name == out.Target {
			prev, existed := curSnap[out.Target.String()]
			if logProps.Retention == RetentionDeletedOnRefDelete ||
				(logProps.Retention == RetentionSurvivesSymbolicDelete && existed && !prev.Broken && prev.Value.IsDirect()) {
				continue
			}
		}
		st, err := ensureState(lw.Name)
		if err != nil {
			return nil, err
		}
		next := make([]Entry, 0, len(st.nextEntries)+1)
		next = append(next, lw.Entry)
		next = append(next, st.nextEntries...)
		st.nextExists = true
		st.nextEntries = next
	}

	var staged []stagedLogMutation
	for _, name := range order {
		st := states[name.String()]
		if !st.prevExists && !st.nextExists {
			continue
		}
		staged = append(staged, *st)
	}
	return staged, nil
}

func (s *attachedStore) rollbackBaseUpdates(
	noCancelCtx context.Context,
	rawBase reference.Store,
	prevSnap map[string]reference.SnapshotEntry,
	rawValues map[string]reference.Value,
	applied []reference.Update,
) {
	seen := make(map[string]struct{}, len(applied))
	var rollback []reference.Update
	for _, u := range applied {
		key := u.Name.String()
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		if val, ok := rawValues[key]; ok {
			rollback = append(rollback, reference.Update{
				Name:    u.Name,
				Old:     reference.ExpectAny(),
				New:     reference.SetValue(val),
				NoDeref: true,
			})
		} else if _, existed := prevSnap[key]; !existed {
			rollback = append(rollback, reference.Update{
				Name:    u.Name,
				Old:     reference.ExpectAny(),
				New:     reference.Delete(),
				NoDeref: true,
			})
		}
	}
	if len(rollback) > 0 {
		_, _ = rawBase.Update(noCancelCtx, reference.Batch{
			Updates:            rollback,
			SuppressCommitNote: true,
			SkipObjectCheck:    true,
		})
	}
}

func (s *attachedStore) applyStagedLogs(
	noCancelCtx context.Context,
	mutations []stagedLogMutation,
	rawBase reference.Store,
	prevSnap map[string]reference.SnapshotEntry,
	rawValues map[string]reference.Value,
	appliedRefUpdates []reference.Update,
) error {
	for i, m := range mutations {
		if err := s.shared.backend.SetHistory(noCancelCtx, m.name, m.nextEntries, m.nextExists); err != nil {
			for j := i - 1; j >= 0; j-- {
				prev := mutations[j]
				_ = s.shared.backend.SetHistory(noCancelCtx, prev.name, prev.prevEntries, prev.prevExists)
			}
			if len(appliedRefUpdates) > 0 {
				s.rollbackBaseUpdates(noCancelCtx, rawBase, prevSnap, rawValues, appliedRefUpdates)
			}
			return err
		}
	}
	return nil
}

func (s *attachedStore) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	res, err := s.UpdateWithLog(ctx, FromRefBatch(batch))
	return ToRefBatchResult(res), err
}

func (s *attachedStore) UpdateWithLog(ctx context.Context, batch Batch) (BatchResult, error) {
	if ctx == nil {
		panic("reflog: nil context.Context in UpdateWithLog is misuse")
	}
	v := s.Validator()
	refProps, _ := reference.PropertiesOf(s.Base)
	logProps := s.ReflogProperties()

	var rawSnap map[string]reference.SnapshotEntry
	var rawSnapLoaded bool
	isBrokenProbe := func(raw string) (bool, error) {
		if !rawSnapLoaded {
			var err error
			rawSnap, err = s.snapshotRefs(context.WithoutCancel(ctx))
			if err != nil {
				return false, err
			}
			rawSnapLoaded = true
		}
		e, ok := rawSnap[raw]
		return ok && e.Broken && !e.ExcludedFromEach, nil
	}
	refBatch := ToRefBatch(batch)
	if err := reference.ValidateBatchOperandNames(ctx, refBatch.Updates, v, isBrokenProbe); err != nil {
		return BatchResult{}, err
	}
	if _, _, err := AdmitTrackedSymref(ctx, batch, logProps, v); err != nil {
		return BatchResult{}, err
	}
	if err := validateLockTimeoutOverride(batch.LockTimeout); err != nil {
		if len(batch.Updates) > 0 {
			return BatchResult{}, reference.AttachBatchError(err, refBatch.Updates, 0, nil, "")
		}
		return BatchResult{}, err
	}
	if err := checkContext(ctx); err != nil {
		return BatchResult{}, err
	}

	var txSession *reference.TransactionSession
	txSession, ctx = reference.EnsureTransactionSession(ctx, refBatch)
	if prepRes, prepErr := txSession.Preparing(ctx, "Update"); prepErr != nil {
		return FromRefBatchResult(prepRes), prepErr
	}

	unlock, err := s.acquireLock(ctx, "attached-batch", batch.LockTimeout)
	if err != nil {
		noteErr := txSession.AbortInitial(ctx)
		if len(batch.Updates) > 0 {
			return BatchResult{NotificationErr: noteErr}, reference.AttachBatchError(err, refBatch.Updates, 0, nil, "")
		}
		return BatchResult{NotificationErr: noteErr}, err
	}
	locked := true
	release := func() {
		if locked {
			locked = false
			unlock()
		}
	}
	defer release()

	curSnap, rawValues, err := s.snapshotRefsWithRaw(ctx)
	if err != nil {
		release()
		noteErr := txSession.AbortInitial(ctx)
		return BatchResult{NotificationErr: noteErr}, err
	}
	planned, err := PlanBatchLogs(ctx, s.Format(), refProps, logProps, curSnap, batch, v, nil)
	if err != nil {
		release()
		noteErr := txSession.AbortInitial(ctx)
		return BatchResult{Profile: planned.Profile, NotificationErr: noteErr}, err
	}
	stagedLogs, err := s.stageBatchLogs(ctx, logProps, curSnap, planned)
	if err != nil {
		release()
		noteErr := txSession.AbortInitial(ctx)
		return BatchResult{Profile: planned.Profile, NotificationErr: noteErr}, err
	}

	var heldLocks []string
	seenLocks := make(map[string]struct{})
	for _, out := range planned.Outcomes {
		if out.Applied {
			tStr := out.Target.String()
			if _, ok := seenLocks[tStr]; !ok {
				seenLocks[tStr] = struct{}{}
				heldLocks = append(heldLocks, tStr)
			}
		}
	}
	if prepRes, prepErr := txSession.Prepared(ctx, planned.TxUpdates, heldLocks, nil, "Update", release); prepErr != nil {
		return FromRefBatchResult(prepRes), prepErr
	}

	// Apply reference updates to underlying refStore (without re-running callback).
	var subUpdates []reference.Update
	for _, out := range planned.Outcomes {
		if out.Applied {
			subUpdates = append(subUpdates, reference.Update{
				Name:    out.Target,
				Old:     reference.ExpectAny(),
				New:     out.Update.New,
				NoDeref: true,
			})
		}
	}
	rawBase := reference.RawView(s.Base)
	if len(subUpdates) > 0 {
		if _, uErr := rawBase.Update(reference.WithoutTransactionSession(ctx), reference.Batch{
			Updates:            subUpdates,
			SuppressCommitNote: true,
			SkipObjectCheck:    true,
		}); uErr != nil {
			release()
			noteErr := txSession.Abort(ctx, planned.TxUpdates)
			return BatchResult{Profile: planned.Profile, NotificationErr: noteErr}, uErr
		}
	} else if len(stagedLogs) > 0 {
		if cErr := checkContext(ctx); cErr != nil {
			release()
			noteErr := txSession.Abort(ctx, planned.TxUpdates)
			return BatchResult{Profile: planned.Profile, NotificationErr: noteErr}, cErr
		}
	}

	if len(stagedLogs) > 0 {
		noCancelCtx := context.WithoutCancel(ctx)
		if sErr := s.applyStagedLogs(noCancelCtx, stagedLogs, rawBase, curSnap, rawValues, subUpdates); sErr != nil {
			release()
			noteErr := txSession.Abort(ctx, planned.TxUpdates)
			return BatchResult{Profile: planned.Profile, NotificationErr: noteErr}, sErr
		}
	}

	release()
	noteErr := txSession.Commit(ctx, planned.TxUpdates)
	return BatchResult{
		Profile:         planned.Profile,
		Outcomes:        planned.Outcomes,
		Effects:         planned.Effects,
		NotificationErr: noteErr,
	}, nil
}

func (s *attachedStore) History(ctx context.Context, name reference.Name) ([]Entry, error) {
	if ctx == nil {
		panic("reflog: nil context.Context in History is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, name, s.Validator()); err != nil {
		return nil, err
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	return s.shared.backend.History(ctx, name)
}

func (s *attachedStore) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	if ctx == nil {
		panic("reflog: nil context.Context in HasHistory is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, name, s.Validator()); err != nil {
		return false, err
	}
	if err := checkContext(ctx); err != nil {
		return false, err
	}
	return s.shared.backend.HasHistory(ctx, name)
}

func (s *attachedStore) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	if ctx == nil {
		panic("reflog: nil context.Context in HistoryNames is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	names, err := s.shared.backend.HistoryNames(ctx)
	if err != nil {
		return nil, err
	}
	v := s.Validator()
	out := make([]reference.Name, 0, len(names))
	for _, n := range names {
		inc, vErr := IncludeInHistoryNames(ctx, n, v)
		if vErr != nil {
			return nil, vErr
		}
		if inc {
			out = append(out, n)
		}
	}
	return out, nil
}

func (s *attachedStore) AppendHistory(ctx context.Context, req AppendRequest) error {
	if ctx == nil {
		panic("reflog: nil context.Context in AppendHistory is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Name, s.Validator()); err != nil {
		return err
	}
	if err := validateLockTimeoutOverride(req.LockTimeout); err != nil {
		return err
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	normMsg, err := NormalizeAppendMessage(req.Name, req.Message)
	if err != nil {
		return err
	}
	oldID := req.OldID
	if !oldID.IsSet() {
		oldID = reference.NullID(s.Format())
	}
	newID := req.NewID
	if !newID.IsSet() {
		newID = reference.NullID(s.Format())
	}
	entry := Entry{
		OldID:     oldID,
		NewID:     newID,
		Committer: req.Committer,
		Message:   normMsg,
	}
	if err := ValidateEntry(s.Format(), req.Name, entry, s.ReflogProperties().MaxEntryBytes); err != nil {
		return err
	}
	unlock, err := s.acquireLock(ctx, req.Name.String(), req.LockTimeout)
	if err != nil {
		return err
	}
	defer unlock()

	prev, err := s.shared.backend.History(ctx, req.Name)
	if err != nil {
		return err
	}
	next := make([]Entry, 0, len(prev)+1)
	next = append(next, entry)
	next = append(next, prev...)
	return s.shared.backend.SetHistory(ctx, req.Name, next, true)
}

func (s *attachedStore) ImportHistory(ctx context.Context, name reference.Name, oldestFirst []Entry) error {
	if ctx == nil {
		panic("reflog: nil context.Context in ImportHistory is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, name, s.Validator()); err != nil {
		return err
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	maxBytes := s.ReflogProperties().MaxEntryBytes
	for _, e := range oldestFirst {
		if err := ValidateEntry(s.Format(), name, e, maxBytes); err != nil {
			return err
		}
	}
	unlock, err := s.acquireLock(ctx, name.String(), opt.Val[time.Duration]{})
	if err != nil {
		return err
	}
	defer unlock()

	newestFirst := slices.Clone(oldestFirst)
	slices.Reverse(newestFirst)
	for i := range newestFirst {
		if !newestFirst[i].OldID.IsSet() {
			newestFirst[i].OldID = reference.NullID(s.Format())
		}
		if !newestFirst[i].NewID.IsSet() {
			newestFirst[i].NewID = reference.NullID(s.Format())
		}
	}
	return s.shared.backend.SetHistory(ctx, name, newestFirst, true)
}

func (s *attachedStore) DeleteHistory(ctx context.Context, req DeleteRequest) (Result, error) {
	if ctx == nil {
		panic("reflog: nil context.Context in DeleteHistory is misuse")
	}
	v := s.Validator()
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Name, v); err != nil {
		return Result{}, err
	}
	if err := reference.ValidateExpectationSyntax(ctx, req.Name, req.ExpectedRef, v); err != nil {
		return Result{}, err
	}
	if err := validateLockTimeoutOverride(req.LockTimeout); err != nil {
		return Result{}, err
	}
	if err := checkContext(ctx); err != nil {
		return Result{}, err
	}
	if err := reference.ValidateExpectationDirectID(s.Format(), req.Name, req.ExpectedRef); err != nil {
		return Result{}, err
	}
	makeBaseResult := func() (*Result, error) {
		snap, sErr := s.snapshotRefs(ctx)
		if sErr != nil {
			return nil, sErr
		}
		curRef, refExists := snap[req.Name.String()]
		if refExists {
			curRef, sErr = reference.EffectiveSnapshotEntry(ctx, req.Name.String(), curRef, v)
			if sErr != nil {
				return nil, sErr
			}
		}
		logExists, hErr := s.shared.backend.HasHistory(ctx, req.Name)
		if hErr != nil {
			return nil, hErr
		}
		return &Result{
			Source:       req.Name,
			OldSourceRef: curRef.Value,
			HadSourceRef: refExists && !curRef.Broken,
			NewSourceRef: curRef.Value,
			HasSourceRef: refExists && !curRef.Broken,
			LogExists:    logExists,
		}, nil
	}
	if err := ValidateDeleteRequest(req, makeBaseResult); err != nil {
		return Result{}, err
	}

	unlock, err := s.acquireLock(ctx, req.Name.String(), req.LockTimeout)
	if err != nil {
		return Result{}, err
	}
	defer unlock()

	snap, rawValues, err := s.snapshotRefsWithRaw(ctx)
	if err != nil {
		return Result{}, err
	}
	curRef, refExists := snap[req.Name.String()]
	if refExists {
		curRef, err = reference.EffectiveSnapshotEntry(ctx, req.Name.String(), curRef, v)
		if err != nil {
			return Result{}, err
		}
	}
	logExists, err := s.shared.backend.HasHistory(ctx, req.Name)
	if err != nil {
		return Result{}, err
	}
	var curEntries []Entry
	if logExists {
		curEntries, err = s.shared.backend.History(ctx, req.Name)
		if err != nil {
			return Result{}, err
		}
	}

	planned, err := PlanDelete(s.Format(), req, curRef, refExists, curEntries, logExists, nil, nil)
	if err != nil {
		return Result{}, err
	}
	if planned.NoOp {
		return planned.Result, nil
	}

	rawBase := reference.RawView(s.Base)
	var appliedRefUpdates []reference.Update
	if planned.DeleteRef {
		appliedRefUpdates = []reference.Update{{Name: req.Name, Old: reference.ExpectAny(), New: reference.Delete(), NoDeref: true}}
	} else if planned.UpdateTip {
		appliedRefUpdates = []reference.Update{{Name: req.Name, Old: reference.ExpectAny(), New: reference.SetValue(planned.NewTip), NoDeref: true}}
	}
	if len(appliedRefUpdates) > 0 {
		if _, err := rawBase.Update(ctx, reference.Batch{
			Updates:            appliedRefUpdates,
			SuppressCommitNote: true,
			SkipObjectCheck:    true,
		}); err != nil {
			return Result{}, err
		}
	} else if err := checkContext(ctx); err != nil {
		return Result{}, err
	}

	var staged []stagedLogMutation
	if planned.RemoveLog {
		if logExists {
			staged = []stagedLogMutation{{
				name:        req.Name,
				prevExists:  true,
				prevEntries: slices.Clone(curEntries),
				nextExists:  false,
			}}
		}
	} else {
		staged = []stagedLogMutation{{
			name:        req.Name,
			prevExists:  logExists,
			prevEntries: slices.Clone(curEntries),
			nextExists:  true,
			nextEntries: planned.Retained,
		}}
	}
	if len(staged) > 0 {
		if err := s.applyStagedLogs(context.WithoutCancel(ctx), staged, rawBase, snap, rawValues, appliedRefUpdates); err != nil {
			return Result{}, err
		}
	}
	return planned.Result, nil
}

func (s *attachedStore) TransferHistory(ctx context.Context, req TransferRequest) (Result, error) {
	if ctx == nil {
		panic("reflog: nil context.Context in TransferHistory is misuse")
	}
	v := s.Validator()
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Source, v); err != nil {
		return Result{}, err
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Destination, v); err != nil {
		return Result{}, err
	}
	if err := reference.ValidateExpectationSyntax(ctx, req.Source, req.OldSource, v); err != nil {
		return Result{}, err
	}
	if err := reference.ValidateExpectationSyntax(ctx, req.Destination, req.OldDestination, v); err != nil {
		return Result{}, err
	}
	logProps := s.ReflogProperties()
	retargetSymref, hasRetarget, rErr := AdmitRetargetSymref(ctx, req, logProps, v)
	if rErr != nil {
		return Result{}, rErr
	}
	if err := validateLockTimeoutOverride(req.LockTimeout); err != nil {
		return Result{}, err
	}
	if err := checkContext(ctx); err != nil {
		return Result{}, err
	}
	if req.Source == req.Destination {
		snap, sErr := s.snapshotRefs(ctx)
		if sErr != nil {
			return Result{}, sErr
		}
		srcRef, srcExists := snap[req.Source.String()]
		if srcExists {
			srcRef, sErr = reference.EffectiveSnapshotEntry(ctx, req.Source.String(), srcRef, v)
			if sErr != nil {
				return Result{}, sErr
			}
		}
		dstHasLog, hErr := s.shared.backend.HasHistory(ctx, req.Destination)
		if hErr != nil {
			return Result{}, hErr
		}
		preRes := Result{
			Source:       req.Source,
			Destination:  req.Destination,
			OldSourceRef: srcRef.Value,
			HadSourceRef: srcExists && !srcRef.Broken,
			NewSourceRef: srcRef.Value,
			HasSourceRef: srcExists && !srcRef.Broken,
			OldDestRef:   srcRef.Value,
			HadDestRef:   srcExists && !srcRef.Broken,
			NewDestRef:   srcRef.Value,
			HasDestRef:   srcExists && !srcRef.Broken,
			LogExists:    dstHasLog,
		}
		return Result{}, &InvalidHistoryOpError{
			Name:   req.Source,
			Reason: "source and destination names are equal",
			Result: &preRes,
		}
	}
	if err := reference.ValidateExpectationDirectID(s.Format(), req.Source, req.OldSource); err != nil {
		return Result{}, err
	}
	if err := reference.ValidateExpectationDirectID(s.Format(), req.Destination, req.OldDestination); err != nil {
		return Result{}, err
	}
	checkSymref := !req.Copy && hasRetarget && retargetSymref != req.Destination
	if err := ValidateTransferSampleEntry(s.Format(), logProps.MaxEntryBytes, s.Format(), logProps.MaxEntryBytes, req, retargetSymref, checkSymref, false, nil); err != nil {
		return Result{}, err
	}

	unlock, err := s.acquireLock(ctx, req.Source.String(), req.LockTimeout)
	if err != nil {
		return Result{}, err
	}
	defer unlock()

	snap, rawValues, err := s.snapshotRefsWithRaw(ctx)
	if err != nil {
		return Result{}, err
	}
	srcStr := req.Source.String()
	dstStr := req.Destination.String()

	srcRef, srcExists := snap[srcStr]
	if srcExists {
		srcRef, err = reference.EffectiveSnapshotEntry(ctx, srcStr, srcRef, v)
		if err != nil {
			return Result{}, err
		}
	}
	dstRef, dstExists := snap[dstStr]
	if dstExists {
		dstRef, err = reference.EffectiveSnapshotEntry(ctx, dstStr, dstRef, v)
		if err != nil {
			return Result{}, err
		}
	}
	dstHasLog, err := s.shared.backend.HasHistory(ctx, req.Destination)
	if err != nil {
		return Result{}, err
	}
	var dstPrevEntries []Entry
	if dstHasLog {
		dstPrevEntries, err = s.shared.backend.History(ctx, req.Destination)
		if err != nil {
			return Result{}, err
		}
	}

	srcHasLog, err := s.shared.backend.HasHistory(ctx, req.Source)
	if err != nil {
		return Result{}, err
	}
	var srcEntries []Entry
	if srcHasLog {
		srcEntries, err = s.shared.backend.History(ctx, req.Source)
		if err != nil {
			return Result{}, err
		}
	}

	var symRef reference.SnapshotEntry
	var symExists, symHasLog bool
	var symEntries []Entry
	if checkSymref {
		if symSnap, ok := snap[retargetSymref.String()]; ok {
			symEff, effErr := reference.EffectiveSnapshotEntry(ctx, retargetSymref.String(), symSnap, v)
			if effErr != nil {
				return Result{}, effErr
			}
			symRef = symEff
			symExists = true
			if !symEff.Broken && symEff.Value.IsSymbolic() && symEff.Value.Target() == req.Source {
				symHasLog, err = s.shared.backend.HasHistory(ctx, retargetSymref)
				if err != nil {
					return Result{}, err
				}
				if symHasLog {
					symEntries, err = s.shared.backend.History(ctx, retargetSymref)
					if err != nil {
						return Result{}, err
					}
				}
			}
		}
	}

	refProps, _ := reference.PropertiesOf(s.Base)
	planned, err := PlanTransfer(ctx, TransferPlanInput{
		Request:          req,
		SrcFormat:        s.Format(),
		DstFormat:        s.Format(),
		SymFormat:        s.Format(),
		MaxDstEntryBytes: logProps.MaxEntryBytes,
		MaxSymEntryBytes: logProps.MaxEntryBytes,
		DstValidator:     v,
		SrcRef:           srcRef,
		SrcExists:        srcExists,
		DstRef:           dstRef,
		DstExists:        dstExists,
		SrcEntries:       srcEntries,
		SrcHasLog:        srcHasLog,
		DstHadLog:        dstHasLog,
		CheckSymref:      checkSymref,
		RetargetSymref:   retargetSymref,
		SymRef:           symRef,
		SymExists:        symExists,
		SymEntries:       symEntries,
		SymHasLog:        symHasLog,
		CombinedSnapshot: snap,
		CaseConflicts:    refProps.CaseConflictsPossible,
	})
	if err != nil {
		return Result{}, err
	}

	var updates []reference.Update
	if !req.Copy {
		updates = append(updates, reference.Update{
			Name:    req.Source,
			Old:     reference.ExpectAny(),
			New:     reference.Delete(),
			NoDeref: true,
		})
	}
	updates = append(updates, reference.Update{
		Name:    req.Destination,
		Old:     reference.ExpectAny(),
		New:     reference.SetValue(srcRef.Value),
		NoDeref: true,
	})
	if planned.NeedSymrefRetarget {
		updates = append(updates, reference.Update{
			Name:    retargetSymref,
			Old:     reference.ExpectAny(),
			New:     reference.SetSymbolic(req.Destination),
			NoDeref: true,
		})
	}

	rawBase := reference.RawView(s.Base)
	if _, err := rawBase.Update(ctx, reference.Batch{
		Updates:            updates,
		SuppressCommitNote: true,
		SkipObjectCheck:    true,
	}); err != nil {
		return Result{}, err
	}

	var staged []stagedLogMutation
	if !req.Copy && srcHasLog {
		staged = append(staged, stagedLogMutation{
			name:        req.Source,
			prevExists:  true,
			prevEntries: slices.Clone(srcEntries),
			nextExists:  false,
		})
	}
	if planned.WriteDstLog {
		staged = append(staged, stagedLogMutation{
			name:        req.Destination,
			prevExists:  dstHasLog,
			prevEntries: slices.Clone(dstPrevEntries),
			nextExists:  true,
			nextEntries: planned.DstEntries,
		})
	} else if dstHasLog {
		staged = append(staged, stagedLogMutation{
			name:        req.Destination,
			prevExists:  true,
			prevEntries: slices.Clone(dstPrevEntries),
			nextExists:  false,
		})
	}
	if planned.WriteSymrefLog {
		staged = append(staged, stagedLogMutation{
			name:        retargetSymref,
			prevExists:  symHasLog,
			prevEntries: slices.Clone(symEntries),
			nextExists:  true,
			nextEntries: planned.SymrefEntries,
		})
	}
	if len(staged) > 0 {
		if err := s.applyStagedLogs(context.WithoutCancel(ctx), staged, rawBase, snap, rawValues, updates); err != nil {
			return Result{}, err
		}
	}
	return planned.Result, nil
}
