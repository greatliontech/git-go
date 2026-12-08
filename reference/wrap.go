package reference

import (
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/greatliontech/git-go/object"
)

var (
	capHooksMu        sync.RWMutex
	validatorCapHooks []func(base, wrapped Store, v Validator) []any
	updaterCapHooks   []func(base, wrapped Updater, v Validator) []any
)

// RegisterValidatorCapabilities registers an extension hook invoked by
// [WrapValidator] on non-[ValidatorBindable] stores to supply validated
// capability adapters (such as co-committed reflog history capabilities) via
// [CapabilityInterceptor].
func RegisterValidatorCapabilities(fn func(base, wrapped Store, v Validator) []any) {
	if fn == nil {
		panic("reference: nil hook in RegisterValidatorCapabilities is misuse")
	}
	capHooksMu.Lock()
	validatorCapHooks = append(validatorCapHooks, fn)
	capHooksMu.Unlock()
}

// RegisterUpdaterCapabilities registers an extension hook invoked by
// [WrapUpdater] on non-[ValidatorBindable] updaters to supply validated
// capability adapters via [CapabilityInterceptor].
func RegisterUpdaterCapabilities(fn func(base, wrapped Updater, v Validator) []any) {
	if fn == nil {
		panic("reference: nil hook in RegisterUpdaterCapabilities is misuse")
	}
	capHooksMu.Lock()
	updaterCapHooks = append(updaterCapHooks, fn)
	capHooksMu.Unlock()
}

func snapshotValidatorCapHooks() []func(base, wrapped Store, v Validator) []any {
	capHooksMu.RLock()
	out := slices.Clone(validatorCapHooks)
	capHooksMu.RUnlock()
	return out
}

func snapshotUpdaterCapHooks() []func(base, wrapped Updater, v Validator) []any {
	capHooksMu.RLock()
	out := slices.Clone(updaterCapHooks)
	capHooksMu.RUnlock()
	return out
}

// ValidateBatchOperandNames validates batch operand names and symbolic
// expectation targets before cancellation or lock acquisition. Operand names
// are validated first; isBrokenStored is probed lazily only when an
// unconstrained delete carries an otherwise-invalid operand name.
func ValidateBatchOperandNames(ctx context.Context, updates []Update, v Validator, isBrokenStored func(string) (bool, error)) error {
	for i := range updates {
		u := updates[i]
		if err := validateBatchOperandName(ctx, u.Name, v, &u, i); err != nil {
			if errors.Is(err, ErrInvalidName) && u.New.Kind() == UpdateDelete && u.Old.Kind() == ExpectAnything && isBrokenStored != nil {
				broken, probeErr := isBrokenStored(u.Name.String())
				if probeErr != nil {
					return probeErr
				}
				if broken {
					err = nil
				}
			}
			if err != nil {
				return err
			}
		}
		if u.Old.Kind() == ExpectSymbolic {
			if err := validateSymbolicExpectationName(ctx, u.Old.Target(), v, &u, i); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateBatchOperandName(ctx context.Context, n Name, v Validator, u *Update, idx int) error {
	if _, err := NewName(n.String()); err != nil {
		var inv *InvalidNameError
		reason := err.Error()
		if errors.As(err, &inv) {
			reason = inv.Reason
		}
		return &InvalidNameError{Name: n.String(), Reason: reason, Update: CloneUpdatePtr(*u), Index: idx}
	}
	if v != nil {
		err := v.Validate(ctx, ValidationRequest{
			Op:              ValidateOpUpdateOperand,
			OriginalName:    n,
			New:             Unchanged(),
			SkipObjectCheck: true,
		})
		if err != nil {
			var inv *InvalidNameError
			if errors.As(err, &inv) {
				return &InvalidNameError{Name: n.String(), Reason: inv.Reason, Update: CloneUpdatePtr(*u), Index: idx}
			}
			return err
		}
	}
	return nil
}

func validateSymbolicExpectationName(ctx context.Context, target Name, v Validator, u *Update, idx int) error {
	if _, err := NewName(target.String()); err != nil {
		return &InvalidNameError{Name: target.String(), Reason: "invalid symbolic expectation target", Update: CloneUpdatePtr(*u), Index: idx}
	}
	if v != nil {
		err := v.Validate(ctx, ValidationRequest{
			Op:           ValidateOpStoredTarget,
			OriginalName: u.Name,
			StoredTarget: target.String(),
		})
		if err != nil {
			var inv *InvalidNameError
			if errors.As(err, &inv) {
				return &InvalidNameError{Name: target.String(), Reason: inv.Reason, Update: CloneUpdatePtr(*u), Index: idx}
			}
			return err
		}
	}
	return nil
}

// CheckBatchNewValue evaluates Tier 1 new-value and direct-expectation format
// checks for u at batch index idx. When format is unset (for example on a bare
// [Updater] without [Formatter]), format-matching checks are deferred to the
// underlying updater while unset/null IDs, symbolic framing, and validator
// checks still run in exact batch order.
func CheckBatchNewValue(
	ctx context.Context,
	format object.Format,
	u Update,
	targetName Name,
	hasTarget bool,
	skipObjectCheck bool,
	idx int,
	v Validator,
) error {
	uPtr := CloneUpdatePtr(u)
	checkFmt := format.Valid()
	switch u.New.Kind() {
	case UpdateUnset:
		return &InvalidNewValueError{Name: u.Name, Reason: "unset update new state", Update: uPtr, Index: idx}
	case UpdateUnchanged:
		if u.Old.Kind() == ExpectDirect {
			id := u.Old.ID()
			if !id.IsSet() || id.IsNull() || (checkFmt && id.Format() != format) {
				return &InvalidNewValueError{Name: u.Name, Reason: "invalid expected object ID format", Update: uPtr, Index: idx}
			}
		}
		return nil
	case UpdateDelete:
		if u.Old.Kind() == ExpectDirect {
			id := u.Old.ID()
			if !id.IsSet() || id.IsNull() || (checkFmt && id.Format() != format) {
				return &InvalidNewValueError{Name: u.Name, Reason: "invalid expected object ID format", Update: uPtr, Index: idx}
			}
		}
		if v != nil {
			var tName Name
			if hasTarget {
				tName = targetName
			}
			if err := v.Validate(ctx, ValidationRequest{
				Op:              ValidateOpUpdateTarget,
				OriginalName:    u.Name,
				TargetName:      tName,
				Old:             u.Old,
				New:             u.New,
				NoDeref:         u.NoDeref,
				SkipObjectCheck: skipObjectCheck,
			}); err != nil {
				if !(errors.Is(err, ErrInvalidName) && u.Old.Kind() == ExpectAnything) {
					return attachUpdateMeta(err, u, idx)
				}
			}
		}
		return nil
	case UpdateSet:
		val := u.New.Value()
		switch val.Kind() {
		case ValueDirect:
			id := val.TargetID()
			if !id.IsSet() || id.IsNull() || (checkFmt && id.Format() != format) {
				return &InvalidNewValueError{Name: u.Name, Value: val, Reason: "invalid or null direct target ID", Update: uPtr, Index: idx}
			}
			if peeled, ok := val.PeeledID(); ok && (peeled.IsNull() || (checkFmt && peeled.Format() != format)) {
				return &InvalidNewValueError{Name: u.Name, Value: val, Reason: "invalid peeled target ID", Update: uPtr, Index: idx}
			}
		case ValueSymbolic:
			if _, err := NewName(val.Target().String()); err != nil {
				return &InvalidNewValueError{Name: u.Name, Value: val, Reason: "symbolic target fails wire framing", Update: uPtr, Index: idx}
			}
		default:
			return &InvalidNewValueError{Name: u.Name, Value: val, Reason: "unset value kind", Update: uPtr, Index: idx}
		}
		if u.Old.Kind() == ExpectDirect {
			id := u.Old.ID()
			if !id.IsSet() || id.IsNull() || (checkFmt && id.Format() != format) {
				return &InvalidNewValueError{Name: u.Name, Value: val, Reason: "invalid expected object ID format", Update: uPtr, Index: idx}
			}
		}
		if v != nil {
			if err := v.Validate(ctx, ValidationRequest{
				Op:              ValidateOpUpdateOperand,
				OriginalName:    u.Name,
				Old:             u.Old,
				New:             u.New,
				NoDeref:         u.NoDeref,
				SkipObjectCheck: skipObjectCheck,
			}); err != nil {
				return attachUpdateMeta(err, u, idx)
			}
			var tName Name
			if hasTarget {
				tName = targetName
			}
			if err := v.Validate(ctx, ValidationRequest{
				Op:              ValidateOpUpdateTarget,
				OriginalName:    u.Name,
				TargetName:      tName,
				Old:             u.Old,
				New:             u.New,
				NoDeref:         u.NoDeref,
				SkipObjectCheck: skipObjectCheck,
			}); err != nil {
				return attachUpdateMeta(err, u, idx)
			}
		}
		return nil
	default:
		return &InvalidNewValueError{Name: u.Name, Reason: "unknown update kind", Update: uPtr, Index: idx}
	}
}

func attachUpdateMeta(err error, u Update, idx int) error {
	uPtr := CloneUpdatePtr(u)
	var invNew *InvalidNewValueError
	if errors.As(err, &invNew) {
		return &InvalidNewValueError{
			Name:   u.Name,
			Value:  u.New.Value(),
			Reason: invNew.Reason,
			Update: uPtr,
			Index:  idx,
		}
	}
	var invName *InvalidNameError
	if errors.As(err, &invName) {
		return &InvalidNameError{
			Name:   invName.Name,
			Reason: invName.Reason,
			Update: uPtr,
			Index:  idx,
		}
	}
	return err
}

// CheckBatchDuplicates evaluates Tier 4 duplicate target detection across all
// updates in batch order.
func CheckBatchDuplicates(updates []Update, targetNames []Name) error {
	seenTarget := make(map[string]int, len(updates))
	for i := range updates {
		u := updates[i]
		tStr := targetNames[i].String()
		if first, dup := seenTarget[tStr]; dup {
			return &DuplicateUpdateError{
				Target:      targetNames[i],
				FirstIndex:  first,
				SecondIndex: i,
				Update:      CloneUpdatePtr(u),
			}
		}
		seenTarget[tStr] = i
	}
	return nil
}

type validatedScanner struct {
	base Scanner
	v    Validator
}

func (s validatedScanner) Each(ctx context.Context, prefix string, fn func(Ref) error) error {
	return EachValidated(ctx, s.base, s.v, prefix, fn)
}

type wrappedUpdater struct {
	base Updater
	v    Validator
	caps []any
}

var (
	_ Updater               = (*wrappedUpdater)(nil)
	_ ValidatorReporter     = (*wrappedUpdater)(nil)
	_ DecoratorUnwrapper    = (*wrappedUpdater)(nil)
	_ CapabilityInterceptor = (*wrappedUpdater)(nil)
	_ CapabilityRestrictor  = (*wrappedUpdater)(nil)
)

// WrapUpdater decorates base so every batch's operands, targets, and values
// are validated by v before delegating to base.Update. If base implements
// [ValidatorBindable], base's native in-lock validator seam is bound directly.
func WrapUpdater(base Updater, v Validator) Updater {
	if base == nil {
		panic("reference: nil Updater in WrapUpdater is misuse")
	}
	v = NormalizeValidator(v)
	if v == nil {
		return base
	}
	if wu, ok := base.(*wrappedUpdater); ok {
		return WrapUpdater(wu.base, v)
	}
	if vb, ok := base.(ValidatorBindable); ok {
		return vb.WithValidator(v)
	}
	wu := &wrappedUpdater{base: base, v: v}
	if pr, ok := UnwrapAs[PropertyReporter](base); ok {
		wu.caps = append(wu.caps, wrappedUpdaterWithProps{wrappedUpdater: wu, pr: pr})
	}
	for _, hook := range snapshotUpdaterCapHooks() {
		wu.caps = append(wu.caps, hook(base, wu, v)...)
	}
	return wu
}

type wrappedUpdaterWithProps struct {
	*wrappedUpdater
	pr PropertyReporter
}

func (w wrappedUpdaterWithProps) Properties() StoreProperties {
	return w.pr.Properties()
}

func (w *wrappedUpdater) Validator() Validator           { return w.v }
func (w *wrappedUpdater) UnwrapDecorator() any           { return w.base }
func (w *wrappedUpdater) InterceptedCapabilities() []any { return w.caps }
func (w *wrappedUpdater) CapabilityRestrictions() CapabilityRestriction {
	return RestrictConcrete | RestrictMutations
}

func (w *wrappedUpdater) Update(ctx context.Context, batch Batch) (BatchResult, error) {
	if ctx == nil {
		panic("reference: nil context.Context in Update is misuse")
	}
	var rawReader Reader
	if rd, ok := UnwrapAs[Reader](w.base); ok {
		rawReader = rd
	}
	var s Scanner
	if sc, ok := UnwrapAs[Scanner](w.base); ok {
		s = validatedScanner{base: sc, v: w.v}
	}
	return DelegateValidatedBatch(ctx, w.base, rawReader, s, w.v, batch, ValidatedBatchHooks{})
}

type wrappedStore struct {
	StoreDecorator
	v    Validator
	caps []any
}

var (
	_ Store                 = (*wrappedStore)(nil)
	_ ValidatorReporter     = (*wrappedStore)(nil)
	_ ValidatorBindable     = (*wrappedStore)(nil)
	_ CapabilityInterceptor = (*wrappedStore)(nil)
	_ CapabilityRestrictor  = (*wrappedStore)(nil)
)

// WrapValidator attaches v to store while preserving underlying store
// capabilities via [UnwrapAs]. If store implements [ValidatorBindable], store's
// native validator seam is bound directly so locked post-resolution checks and
// broken-reference deletions operate inside the store's transaction.
func WrapValidator(store Store, v Validator) Store {
	if store == nil {
		panic("reference: nil Store in WrapValidator is misuse")
	}
	v = NormalizeValidator(v)
	if v == nil {
		return store
	}
	if vb, ok := store.(ValidatorBindable); ok {
		return vb.WithValidator(v)
	}
	ws := &wrappedStore{
		StoreDecorator: StoreDecorator{Base: store},
		v:              v,
	}
	ws.caps = buildWrappedStoreCapabilities(ws, store, v)
	return ws
}

func (s *wrappedStore) Validator() Validator { return s.v }

func (s *wrappedStore) WithValidator(v Validator) Store {
	v = NormalizeValidator(v)
	if v == nil {
		return s.Base
	}
	return WrapValidator(s.Base, v)
}

func (s *wrappedStore) InterceptedCapabilities() []any { return s.caps }
func (s *wrappedStore) CapabilityRestrictions() CapabilityRestriction {
	return RestrictConcrete | RestrictMutations | RestrictReads
}

func (s *wrappedStore) Lookup(ctx context.Context, name Name) (Value, error) {
	return LookupValidated(ctx, s.Base, s.v, name)
}

func (s *wrappedStore) Each(ctx context.Context, prefix string, fn func(Ref) error) error {
	return EachValidated(ctx, s.Base, s.v, prefix, fn)
}

func (s *wrappedStore) Update(ctx context.Context, batch Batch) (BatchResult, error) {
	if ctx == nil {
		panic("reference: nil context.Context in Update is misuse")
	}
	return DelegateValidatedBatch(ctx, s.Base, s.Base, s, s.v, batch, ValidatedBatchHooks{})
}

type wrappedRawViewProvider struct {
	rv RawViewProvider
}

func (w wrappedRawViewProvider) RawStore() Store {
	return w.rv.RawStore()
}

type wrappedPeeledScanner struct {
	ps PeeledScanner
	v  Validator
}

func (w wrappedPeeledScanner) EachPeeled(ctx context.Context, prefix string, fn func(Ref) error) error {
	if ctx == nil {
		panic("reference: nil context.Context in EachPeeled is misuse")
	}
	return EachPeeledValidated(ctx, w.v, prefix, func(visit func(Ref) error) error {
		return w.ps.EachPeeled(ctx, prefix, visit)
	}, fn)
}

type wrappedObjectIndexReader struct {
	ws *wrappedStore
	oi ObjectIndexReader
}

func (w wrappedObjectIndexReader) RefsForObject(ctx context.Context, id object.ID) ([]Name, error) {
	return RefsForObjectValidated(ctx, w.ws.Format(), w.oi, w.ws.v, id)
}

type wrappedStoreWithProps struct {
	*wrappedStore
	pr PropertyReporter
}

func (w wrappedStoreWithProps) Properties() StoreProperties {
	return w.pr.Properties()
}

func buildWrappedStoreCapabilities(ws *wrappedStore, base Store, v Validator) []any {
	var caps []any
	if pr, ok := UnwrapAs[PropertyReporter](base); ok {
		caps = append(caps, wrappedStoreWithProps{wrappedStore: ws, pr: pr})
	}
	if rv, ok := UnwrapAs[RawViewProvider](base); ok {
		caps = append(caps, wrappedRawViewProvider{rv: rv})
	}
	if ps, ok := UnwrapAs[PeeledScanner](base); ok {
		caps = append(caps, wrappedPeeledScanner{ps: ps, v: v})
	}
	if oi, ok := UnwrapAs[ObjectIndexReader](base); ok {
		caps = append(caps, wrappedObjectIndexReader{ws: ws, oi: oi})
	}
	for _, hook := range snapshotValidatorCapHooks() {
		caps = append(caps, hook(base, ws, v)...)
	}
	return caps
}

// ValidatedBatchHooks supplies optional stage callbacks to
// [DelegateValidatedBatch] so co-committed history decorators (such as
// reference/reflog) share exact batch validation, retry, and callback
// orchestration without coupling package reference to history types.
type ValidatedBatchHooks struct {
	FormatFallback object.Format
	PreCancel      func(ctx context.Context) error
	BeginAttempt   func(ctx context.Context, chase func(sym Name) (Name, bool, error)) error
	ValidateTier2  func(format object.Format) error
	ValidateTier4  func(targetNames []Name) error
	Execute        func(ctx context.Context, delegated Batch, origIdx []int) (BatchResult, error)
}

type observedSymNoDeref struct {
	curVal     Value
	resolvedID object.ID
}

const maxNoDerefSymAttempts = 16

var errRetryNoDerefSym = errors.New("reference: retry symbolic NoDeref race")

// DelegateValidatedBatch validates batch under v against rawReader and scanner
// in exact batch validation priority order before delegating execution to
// updater (or hooks.Execute when non-nil).
func DelegateValidatedBatch(
	ctx context.Context,
	updater Updater,
	rawReader Reader,
	scanner Scanner,
	v Validator,
	batch Batch,
	hooks ValidatedBatchHooks,
) (BatchResult, error) {
	if ctx == nil {
		panic("reference: nil context.Context in DelegateValidatedBatch is misuse")
	}
	var format object.Format
	if fm, ok := UnwrapAs[Formatter](updater); ok {
		format = fm.Format()
	} else {
		format = hooks.FormatFallback
	}
	profileName := ""
	if pr, ok := v.(ValidationProfileReporter); ok {
		profileName = pr.ProfileName()
	}
	useResolvedNoDeref := false
	if nr, ok := v.(NoDerefResolvedExpectationer); ok {
		useResolvedNoDeref = nr.CompareResolvedOnNoDeref()
	}

	var broken map[string]bool
	brokenLoaded := false
	loadBroken := func(scanCtx context.Context, raw string) (bool, error) {
		if scanner == nil {
			if rawReader == nil || !IncludeInScan(v, raw) {
				return false, nil
			}
			nObj, nErr := NewName(raw)
			if nErr != nil {
				return false, nil
			}
			entry, exists, lErr := InspectEffectiveStoreRef(scanCtx, rawReader, v, nObj)
			if lErr != nil {
				return false, lErr
			}
			return exists && entry.Broken, nil
		}
		if !brokenLoaded {
			if err := scanner.Each(scanCtx, "", func(r Ref) error {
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
			brokenLoaded = true
		}
		return broken[raw], nil
	}

	// Tier 0: validate operand names ahead of cancellation and unnecessary scans.
	if err := ValidateBatchOperandNames(ctx, batch.Updates, v, func(raw string) (bool, error) {
		return loadBroken(context.WithoutCancel(ctx), raw)
	}); err != nil {
		return BatchResult{}, err
	}
	if hooks.PreCancel != nil {
		if err := hooks.PreCancel(ctx); err != nil {
			return BatchResult{}, err
		}
	}
	if err := checkContext(ctx); err != nil {
		return BatchResult{}, err
	}

	n := len(batch.Updates)
	hasResolvedNoDerefCandidate := false
	if useResolvedNoDeref && rawReader != nil && format.Valid() {
		for _, u := range batch.Updates {
			if u.NoDeref && u.Old.Kind() == ExpectDirect {
				hasResolvedNoDerefCandidate = true
				break
			}
		}
	}
	maxAttempts := 1
	if hasResolvedNoDerefCandidate {
		maxAttempts = maxNoDerefSymAttempts
	}

	outerSess := txSessionFromContext(ctx)
	preparingSent := outerSess != nil && outerSess.preparingCalled
	var preparingCtx context.Context
	if outerSess != nil && outerSess.preparingRan {
		preparingCtx = ctx
	}
	abortAfterPreparing := func(retErr error) (BatchResult, error) {
		res := BatchResult{Profile: profileName}
		if outerSess != nil && outerSess.preparingRan {
			res.NotificationErr = outerSess.AbortInitial(ctx)
			return res, retErr
		}
		if preparingSent && batch.Callback != nil {
			prep := make([]TransactionUpdate, n)
			for i, u := range batch.Updates {
				prep[i] = TransactionUpdate{Original: CloneUpdate(u)}
			}
			abortCtx := ctx
			if preparingCtx != nil {
				abortCtx = preparingCtx
			}
			res.NotificationErr = batch.Callback.OnTransaction(abortCtx, TransactionEvent{
				Phase:   PhaseAborted,
				Updates: prep,
			})
		}
		return res, retErr
	}

	for attempt := range maxAttempts {
		if attempt > 0 {
			broken = nil
			brokenLoaded = false
			if err := checkContext(ctx); err != nil {
				return abortAfterPreparing(err)
			}
		}

		targetNames := make([]Name, n)
		resErrs := make([]error, n)
		isBrokenDel := make([]bool, n)
		noDerefSym := make([]*observedSymNoDeref, n)
		hasUpdateRewrite := false

		if hooks.BeginAttempt != nil {
			if hErr := hooks.BeginAttempt(ctx, func(sym Name) (Name, bool, error) {
				return resolveTrackedTargetViaReader(ctx, rawReader, v, sym, batch.MaxSymrefDepth)
			}); hErr != nil {
				return abortAfterPreparing(hErr)
			}
		}

		for i := range batch.Updates {
			u := batch.Updates[i]
			if u.New.Kind() == UpdateDelete && u.Old.Kind() == ExpectAnything {
				if broken[u.Name.String()] {
					isBrokenDel[i] = true
				} else if scanner != nil || rawReader != nil {
					b, bErr := loadBroken(ctx, u.Name.String())
					if bErr != nil {
						return abortAfterPreparing(bErr)
					}
					if b {
						isBrokenDel[i] = true
					}
				}
				if isBrokenDel[i] && !u.NoDeref {
					hasUpdateRewrite = true
				}
			}

			if u.NoDeref || isBrokenDel[i] || rawReader == nil {
				targetNames[i] = u.Name
				if u.NoDeref && !isBrokenDel[i] && useResolvedNoDeref && u.Old.Kind() == ExpectDirect && rawReader != nil && format.Valid() {
					curEntry, curExists, lErr := InspectEffectiveStoreRef(ctx, rawReader, v, u.Name)
					if lErr != nil {
						return abortAfterPreparing(lErr)
					}
					if curExists && !curEntry.Broken && curEntry.Value.IsSymbolic() {
						resID, rErr := resolveSymbolicIDViaReader(ctx, format, rawReader, v, u, i, batch.MaxSymrefDepth)
						if rErr != nil {
							if !errors.Is(rErr, ErrUnresolvable) {
								return abortAfterPreparing(rErr)
							}
							resErrs[i] = rErr
						} else {
							noDerefSym[i] = &observedSymNoDeref{curVal: curEntry.Value, resolvedID: resID}
							hasUpdateRewrite = true
						}
					}
				}
				continue
			}
			tName, step0Corrupt, err := resolveTargetViaReader(ctx, rawReader, v, u, i, batch.MaxSymrefDepth)
			if step0Corrupt && u.New.Kind() == UpdateDelete && u.Old.Kind() == ExpectAnything {
				isBrokenDel[i] = true
				hasUpdateRewrite = true
				targetNames[i] = u.Name
				continue
			}
			if err != nil {
				if !errors.Is(err, ErrUnresolvable) {
					return abortAfterPreparing(err)
				}
				resErrs[i] = err
				continue
			}
			targetNames[i] = tName
		}

		// Validate resolved target authority across all UpdateKinds before Tier 1.
		if v != nil {
			for i := range batch.Updates {
				u := batch.Updates[i]
				if resErrs[i] != nil || isBrokenDel[i] {
					continue
				}
				if err := v.Validate(ctx, ValidationRequest{
					Op:              ValidateOpUpdateTarget,
					OriginalName:    u.Name,
					TargetName:      targetNames[i],
					Old:             u.Old,
					New:             Unchanged(),
					NoDeref:         u.NoDeref,
					SkipObjectCheck: true,
				}); err != nil {
					return abortAfterPreparing(attachWrapErrMeta(err, u, i))
				}
			}
		}

		// Tier 1: invalid new value & direct-expectation format across all UpdateKinds.
		rejected := make([]*UpdateOutcome, n)
		rejectedCount := 0
		for i := range batch.Updates {
			u := batch.Updates[i]
			valErr := CheckBatchNewValue(ctx, format, u, targetNames[i], resErrs[i] == nil, batch.SkipObjectCheck, i, v)
			if valErr != nil {
				if !batch.Partial || !errors.Is(valErr, ErrInvalidNewValue) {
					return abortAfterPreparing(valErr)
				}
				rejected[i] = &UpdateOutcome{
					Index:    i,
					Update:   CloneUpdate(u),
					Target:   targetNames[i],
					Rejected: true,
					Kind:     ErrInvalidNewValue,
					Err:      valErr,
				}
				rejectedCount++
			}
		}

		// Tier 2: optional co-committed history entry validation across ALL updates (fails whole even in partial mode).
		if hooks.ValidateTier2 != nil {
			if err := hooks.ValidateTier2(format); err != nil {
				return abortAfterPreparing(err)
			}
		}

		// Tier 3: unresolvable across ALL updates (fails whole even in partial mode).
		for i := range batch.Updates {
			if resErrs[i] != nil {
				return abortAfterPreparing(resErrs[i])
			}
		}

		// Tier 4: duplicate update target across ALL updates.
		if hooks.ValidateTier4 != nil {
			if err := hooks.ValidateTier4(targetNames); err != nil {
				return abortAfterPreparing(err)
			}
		} else {
			if err := CheckBatchDuplicates(batch.Updates, targetNames); err != nil {
				return abortAfterPreparing(err)
			}
		}

		// Tier 5 pre-check for NoDeref updates (CompareResolvedOnNoDeref and stored symbolic-target domain).
		for i := range batch.Updates {
			if rejected[i] != nil {
				continue
			}
			u := batch.Updates[i]
			if noDerefSym[i] != nil {
				if noDerefSym[i].resolvedID != u.Old.ID() {
					wErr := &WrongOldValueError{
						Name:     targetNames[i],
						Expected: u.Old,
						Found:    noDerefSym[i].curVal,
						Update:   CloneUpdatePtr(u),
						Index:    i,
					}
					if !batch.Partial {
						return abortAfterPreparing(wErr)
					}
					rejected[i] = &UpdateOutcome{
						Index:    i,
						Update:   CloneUpdate(u),
						Target:   targetNames[i],
						Rejected: true,
						Kind:     ErrWrongOldValue,
						Found:    noDerefSym[i].curVal,
						HasFound: true,
						Err:      wErr,
					}
					rejectedCount++
				}
				continue
			}
			if u.NoDeref && !isBrokenDel[i] && rawReader != nil {
				switch u.Old.Kind() {
				case ExpectDirect, ExpectSymbolic:
					curEntry, curExists, lErr := InspectEffectiveStoreRef(ctx, rawReader, v, u.Name)
					if lErr != nil {
						return abortAfterPreparing(lErr)
					}
					if curExists && curEntry.Broken {
						return abortAfterPreparing(&CorruptError{Location: u.Name.String(), Detail: curEntry.BrokenDetail})
					}
				case ExpectAbsent:
					curEntry, curExists, lErr := InspectEffectiveStoreRef(ctx, rawReader, v, u.Name)
					if lErr != nil {
						return abortAfterPreparing(lErr)
					}
					if curExists && curEntry.Broken {
						aeErr := &AlreadyExistsError{
							Name:   targetNames[i],
							Update: CloneUpdatePtr(u),
							Index:  i,
						}
						if !batch.Partial {
							return abortAfterPreparing(aeErr)
						}
						rejected[i] = &UpdateOutcome{
							Index:    i,
							Update:   CloneUpdate(u),
							Target:   targetNames[i],
							Rejected: true,
							Kind:     ErrAlreadyExists,
							Err:      aeErr,
						}
						rejectedCount++
					}
				}
			}
		}

		rewriteSingleUpdate := func(i int, u Update) Update {
			if noDerefSym[i] != nil {
				u.Old = ExpectTarget(noDerefSym[i].curVal.Target())
			}
			if isBrokenDel[i] {
				u.NoDeref = true
			}
			return u
		}

		var origIdx []int
		delegated := batch
		if !batch.Partial || rejectedCount == 0 {
			if hasUpdateRewrite {
				rewritten := make([]Update, n)
				for i, u := range batch.Updates {
					rewritten[i] = rewriteSingleUpdate(i, u)
				}
				delegated.Updates = rewritten
			}
		} else {
			subUpdates := make([]Update, 0, n-rejectedCount)
			origIdx = make([]int, 0, n-rejectedCount)
			for i, u := range batch.Updates {
				if rejected[i] == nil {
					subUpdates = append(subUpdates, rewriteSingleUpdate(i, u))
					origIdx = append(origIdx, i)
				}
			}
			delegated.Updates = subUpdates
		}

		var (
			retryFromPrepared   bool
			corruptFromPrepared error
			exhaustedRaceErr    error
			callbackRefused     bool
			pendingAbort        *TransactionEvent
			pendingAbortCtx     context.Context
		)

		needWrappedCallback := batch.Callback != nil || batch.Partial || rawReader == nil
		if needWrappedCallback {
			origCallback := batch.Callback
			wrapInner := origCallback
			if outerSess != nil && outerSess.preparingRan {
				wrapInner = nil
			}
			cb := WrapTransactionHook(wrapInner, func(cbCtx context.Context, ev TransactionEvent) error {
				if ev.Phase == PhasePrepared {
					for subI, rawTU := range ev.Updates {
						origI := subI
						if origIdx != nil {
							if subI >= len(origIdx) {
								break
							}
							origI = origIdx[subI]
						}
						if origI >= n {
							break
						}
						origU := batch.Updates[origI]
						if rawTU.CurrentExists {
							if cErr := CheckEffectiveStoredRefDomain(cbCtx, v, rawTU.TargetName, rawTU.CurrentValue); cErr != nil {
								if !errors.Is(cErr, ErrCorrupt) || origU.Old.Kind() == ExpectDirect || origU.Old.Kind() == ExpectSymbolic {
									corruptFromPrepared = cErr
									return cErr
								}
							}
						}
						if batch.Partial && hasResolvedNoDerefCandidate && origU.NoDeref && origU.Old.Kind() == ExpectDirect && rawTU.Rejected && rawTU.CurrentExists {
							if isNoDerefObservedRace(origU, noDerefSym[origI], rawTU.CurrentValue) {
								if attempt+1 < maxAttempts {
									retryFromPrepared = true
									return errRetryNoDerefSym
								}
								exhaustedRaceErr = &LockHeldError{
									Resource: origU.Name.String(),
									Name:     origU.Name,
									Update:   CloneUpdatePtr(origU),
									Index:    origI,
								}
								return exhaustedRaceErr
							}
						}
					}
				}

				if origCallback == nil {
					return nil
				}

				if origIdx == nil {
					restored := CloneTransactionUpdates(ev.Updates)
					for i := range restored {
						if i < n {
							restored[i].Original = CloneUpdate(batch.Updates[i])
						}
						if restored[i].CurrentExists && CheckEffectiveStoredRefDomain(cbCtx, v, restored[i].TargetName, restored[i].CurrentValue) != nil {
							restored[i].CurrentValue = Value{}
							restored[i].CurrentExists = false
						}
					}
					ev.Updates = restored
				} else {
					merged := make([]TransactionUpdate, n)
					for i, u := range batch.Updates {
						merged[i] = TransactionUpdate{
							Original:   CloneUpdate(u),
							TargetName: targetNames[i],
							Rejected:   rejected[i] != nil && ev.Phase != PhasePreparing,
						}
					}
					for subI, tu := range ev.Updates {
						if subI < len(origIdx) {
							origI := origIdx[subI]
							tu.Original = CloneUpdate(batch.Updates[origI])
							if tu.CurrentExists && CheckEffectiveStoredRefDomain(cbCtx, v, tu.TargetName, tu.CurrentValue) != nil {
								tu.CurrentValue = Value{}
								tu.CurrentExists = false
							}
							merged[origI] = tu
						}
					}
					ev.Updates = merged
					if len(ev.LayoutUnits) > 0 {
						units := make([]TransactionUnit, len(ev.LayoutUnits))
						for uIdx, unit := range ev.LayoutUnits {
							mapped := make([]int, len(unit.UpdateIndices))
							for k, subI := range unit.UpdateIndices {
								if subI >= 0 && subI < len(origIdx) {
									mapped[k] = origIdx[subI]
								} else {
									mapped[k] = subI
								}
							}
							units[uIdx] = TransactionUnit{Kind: unit.Kind, UpdateIndices: mapped}
						}
						ev.LayoutUnits = units
					}
				}

				switch ev.Phase {
				case PhasePreparing:
					if preparingSent {
						return nil
					}
					preparingSent = true
					preparingCtx = cbCtx
					if err := origCallback.OnTransaction(cbCtx, ev); err != nil {
						callbackRefused = true
						return err
					}
					return nil
				case PhasePrepared:
					if err := origCallback.OnTransaction(cbCtx, ev); err != nil {
						callbackRefused = true
						return err
					}
					return nil
				case PhaseAborted:
					if retryFromPrepared {
						return nil
					}
					if callbackRefused || maxAttempts == 1 {
						if outerSess != nil {
							outerSess.aborted = true
						}
						return origCallback.OnTransaction(cbCtx, ev)
					}
					evCopy := ev
					pendingAbort = &evCopy
					pendingAbortCtx = cbCtx
					return nil
				default:
					return origCallback.OnTransaction(cbCtx, ev)
				}
			})
			delegated.Callback = cb
		}

		var subRes BatchResult
		var err error
		subCtx := WithoutTransactionSession(ctx)
		if hooks.Execute != nil {
			subRes, err = hooks.Execute(subCtx, delegated, origIdx)
		} else {
			subRes, err = updater.Update(subCtx, delegated)
		}
		if profileName != "" {
			subRes.Profile = profileName
		}
		for i := range subRes.Effects {
			if IsNonReferenceMetadata(v, subRes.Effects[i].Target.String()) {
				subRes.Effects[i].NonReferenceMetadata = true
			}
		}

		if err != nil {
			if retryFromPrepared {
				continue
			}
			if !batch.Partial && hasResolvedNoDerefCandidate && isRetryableNoDerefRaceErr(err, batch.Updates, origIdx, noDerefSym) {
				if attempt+1 < maxAttempts {
					continue
				}
				err = makeContentionLockHeldErr(err, batch.Updates, origIdx)
				exhaustedRaceErr = err
			}
			if corruptFromPrepared != nil {
				err = corruptFromPrepared
			} else if exhaustedRaceErr != nil {
				err = exhaustedRaceErr
			}
			if pendingAbort != nil && batch.Callback != nil {
				if outerSess != nil {
					outerSess.aborted = true
				}
				if noteErr := batch.Callback.OnTransaction(pendingAbortCtx, *pendingAbort); noteErr != nil {
					subRes.NotificationErr = noteErr
					var hr *HookRefusedError
					if errors.As(err, &hr) {
						cp := *hr
						cp.NotificationErr = noteErr
						err = &cp
					}
				}
			}
			if corruptFromPrepared != nil || exhaustedRaceErr != nil {
				return subRes, err
			}
			return subRes, restoreDelegatedError(ctx, v, err, batch.Updates, origIdx, noDerefSym, hasUpdateRewrite)
		}

		if origIdx == nil {
			for i := range subRes.Outcomes {
				if i < n {
					if hasUpdateRewrite {
						subRes.Outcomes[i].Update = CloneUpdate(batch.Updates[i])
					}
					subRes.Outcomes[i].Err = restoreDelegatedError(ctx, v, subRes.Outcomes[i].Err, batch.Updates, nil, noDerefSym, hasUpdateRewrite)
					if subRes.Outcomes[i].Rejected && errors.Is(subRes.Outcomes[i].Err, ErrWrongOldValue) {
						subRes.Outcomes[i].Kind = ErrWrongOldValue
					}
					if subRes.Outcomes[i].HasFound && CheckEffectiveStoredRefDomain(ctx, v, subRes.Outcomes[i].Target, subRes.Outcomes[i].Found) != nil {
						subRes.Outcomes[i].Found = Value{}
						subRes.Outcomes[i].HasFound = false
					}
				}
			}
			return subRes, nil
		}

		outcomes := make([]UpdateOutcome, n)
		for i, rej := range rejected {
			if rej != nil {
				outcomes[i] = *rej
			}
		}
		for subI, out := range subRes.Outcomes {
			origI := origIdx[subI]
			out.Index = origI
			out.Update = CloneUpdate(batch.Updates[origI])
			out.Err = restoreDelegatedError(ctx, v, out.Err, batch.Updates, origIdx, noDerefSym, hasUpdateRewrite)
			if out.Rejected && errors.Is(out.Err, ErrWrongOldValue) {
				out.Kind = ErrWrongOldValue
			}
			if out.HasFound && CheckEffectiveStoredRefDomain(ctx, v, out.Target, out.Found) != nil {
				out.Found = Value{}
				out.HasFound = false
			}
			outcomes[origI] = out
		}
		subRes.Outcomes = outcomes
		return subRes, nil
	}

	return abortAfterPreparing(&LockHeldError{Resource: "reference-validate-retry"})
}

func isNoDerefObservedRace(origU Update, obs *observedSymNoDeref, curVal Value) bool {
	if !origU.NoDeref || origU.Old.Kind() != ExpectDirect {
		return false
	}
	if obs != nil {
		if curVal.IsDirect() {
			return curVal.TargetID() == origU.Old.ID()
		}
		return curVal.IsSymbolic() && curVal.Target() != obs.curVal.Target()
	}
	return curVal.IsSymbolic()
}

func isRetryableNoDerefRaceErr(
	err error,
	origUpdates []Update,
	origIdx []int,
	noDerefSym []*observedSymNoDeref,
) bool {
	mapIdx := func(i int) int {
		if origIdx != nil && i >= 0 && i < len(origIdx) {
			return origIdx[i]
		}
		return i
	}
	switch e := err.(type) {
	case *ExpectedSymbolicError:
		mapped := mapIdx(e.Index)
		if mapped < 0 || mapped >= len(origUpdates) {
			return false
		}
		return isNoDerefObservedRace(origUpdates[mapped], noDerefSym[mapped], e.Found)
	case *WrongOldValueError:
		mapped := mapIdx(e.Index)
		if mapped < 0 || mapped >= len(origUpdates) {
			return false
		}
		return isNoDerefObservedRace(origUpdates[mapped], noDerefSym[mapped], e.Found)
	default:
		return false
	}
}

func makeContentionLockHeldErr(err error, origUpdates []Update, origIdx []int) error {
	mapIdx := func(i int) int {
		if origIdx != nil && i >= 0 && i < len(origIdx) {
			return origIdx[i]
		}
		return i
	}
	idx := 0
	switch e := err.(type) {
	case *ExpectedSymbolicError:
		idx = mapIdx(e.Index)
	case *WrongOldValueError:
		idx = mapIdx(e.Index)
	}
	if idx >= 0 && idx < len(origUpdates) {
		orig := origUpdates[idx]
		return &LockHeldError{
			Resource: orig.Name.String(),
			Name:     orig.Name,
			Update:   CloneUpdatePtr(orig),
			Index:    idx,
		}
	}
	return &LockHeldError{Resource: "reference-validate-retry"}
}

func chaseViaReader(
	ctx context.Context,
	rawReader Reader,
	v Validator,
	start Name,
	hopLimit int,
) (leaf Name, directID object.ID, hasDirect bool, steps int, step0Corrupt bool, err error) {
	visited := map[string]struct{}{start.String(): {}}
	chain := []Name{start}
	cur := start
	for {
		entry, exists, lErr := InspectEffectiveStoreRef(ctx, rawReader, v, cur)
		if lErr != nil {
			return Name{}, object.ID{}, false, steps, false, lErr
		}
		if !exists {
			return cur, object.ID{}, false, steps, false, nil
		}
		if entry.Broken {
			return Name{}, object.ID{}, false, steps, steps == 0, &CorruptError{
				Location: cur.String(),
				Detail:   entry.BrokenDetail,
			}
		}
		val := entry.Value
		if val.IsDirect() {
			return cur, val.TargetID(), true, steps, false, nil
		}
		next := val.Target()
		chain = append(chain, next)
		steps++
		if _, seen := visited[next.String()]; seen {
			return Name{}, object.ID{}, false, steps, false, &UnresolvableError{
				Start:   start,
				Chain:   slices.Clone(chain),
				IsCycle: true,
			}
		}
		if hopLimit > 0 && steps > hopLimit {
			return Name{}, object.ID{}, false, steps, false, &UnresolvableError{
				Start:    start,
				Chain:    slices.Clone(chain),
				HopLimit: hopLimit,
			}
		}
		visited[next.String()] = struct{}{}
		cur = next
	}
}

func attachUnresolvableWrapMeta(err error, u Update, idx int) error {
	var ur *UnresolvableError
	if errors.As(err, &ur) {
		ur.Update = CloneUpdatePtr(u)
		ur.Index = idx
	}
	return err
}

func resolveTrackedTargetViaReader(
	ctx context.Context,
	rawReader Reader,
	v Validator,
	trackedSymref Name,
	hopLimit int,
) (Name, bool, error) {
	if rawReader == nil {
		return Name{}, false, nil
	}
	leaf, _, _, steps, _, err := chaseViaReader(ctx, rawReader, v, trackedSymref, hopLimit)
	if err != nil {
		if errors.Is(err, ErrUnresolvable) || errors.Is(err, ErrCorrupt) {
			return Name{}, false, nil
		}
		return Name{}, false, err
	}
	if steps == 0 {
		return Name{}, false, nil
	}
	return leaf, true, nil
}

func resolveSymbolicIDViaReader(
	ctx context.Context,
	format object.Format,
	rawReader Reader,
	v Validator,
	u Update,
	idx, hopLimit int,
) (object.ID, error) {
	_, id, hasDirect, _, _, err := chaseViaReader(ctx, rawReader, v, u.Name, hopLimit)
	if err != nil {
		return object.ID{}, attachUnresolvableWrapMeta(err, u, idx)
	}
	if !hasDirect {
		return NullID(format), nil
	}
	return id, nil
}

func resolveTargetViaReader(
	ctx context.Context,
	rawReader Reader,
	v Validator,
	u Update,
	idx, hopLimit int,
) (Name, bool, error) {
	leaf, _, _, _, step0Corrupt, err := chaseViaReader(ctx, rawReader, v, u.Name, hopLimit)
	if err != nil {
		return Name{}, step0Corrupt, attachUnresolvableWrapMeta(err, u, idx)
	}
	return leaf, false, nil
}

func attachWrapErrMeta(err error, u Update, idx int) error {
	var invName *InvalidNameError
	if errors.As(err, &invName) {
		return &InvalidNameError{
			Name:   invName.Name,
			Reason: invName.Reason,
			Update: CloneUpdatePtr(u),
			Index:  idx,
		}
	}
	return err
}

func restoreDelegatedError(
	ctx context.Context,
	v Validator,
	err error,
	origUpdates []Update,
	origIdx []int,
	noDerefSym []*observedSymNoDeref,
	hasRewrite bool,
) error {
	remapped := RemapBatchError(err, func(i int) int {
		if i >= 0 && i < len(origIdx) {
			return origIdx[i]
		}
		return i
	}, func(mapped int, cur *Update) *Update {
		if hasRewrite && mapped >= 0 && mapped < len(origUpdates) {
			return CloneUpdatePtr(origUpdates[mapped])
		}
		return cur
	})

	switch e := remapped.(type) {
	case *AlreadyExistsError:
		if !e.Found.IsZero() {
			if cErr := CheckEffectiveStoredRefDomain(ctx, v, e.Name, e.Found); cErr != nil {
				if !errors.Is(cErr, ErrCorrupt) {
					return cErr
				}
				e.Found = Value{}
			}
		}
		return e
	case *WrongOldValueError:
		if !e.Found.IsZero() {
			if cErr := CheckEffectiveStoredRefDomain(ctx, v, e.Name, e.Found); cErr != nil {
				return cErr
			}
		}
		if e.Index >= 0 && e.Index < len(noDerefSym) && noDerefSym[e.Index] != nil {
			e.Expected = origUpdates[e.Index].Old
		}
		return e
	case *ExpectedSymbolicError:
		if !e.Found.IsZero() {
			if cErr := CheckEffectiveStoredRefDomain(ctx, v, e.Name, e.Found); cErr != nil {
				return cErr
			}
		}
		if e.Index >= 0 && e.Index < len(noDerefSym) && noDerefSym[e.Index] != nil {
			orig := origUpdates[e.Index]
			return &WrongOldValueError{
				Name:     e.Name,
				Expected: orig.Old,
				Found:    e.Found,
				Update:   CloneUpdatePtr(orig),
				Index:    e.Index,
			}
		}
		return e
	default:
		return remapped
	}
}
