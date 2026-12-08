package reference_test

import (
	"context"
	"errors"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"pgregory.net/rapid"
	"slices"
	"strings"
	"testing"
)

type wrapTestStore struct {
	format      object.Format
	refs        map[string]reference.Ref
	peeled      map[string]reference.Ref
	objRefs     map[object.ID][]reference.Name
	props       *reference.StoreProperties
	idTok       reference.StoreID
	tag         string
	beforeUpd   func(s *wrapTestStore)
	customUpdFn func(ctx context.Context, batch reference.Batch) (reference.BatchResult, error)
}

func (s *wrapTestStore) Tag() string                      { return s.tag }
func (s *wrapTestStore) Format() object.Format            { return s.format }
func (s *wrapTestStore) StoreIdentity() reference.StoreID { return s.idTok }

func (s *wrapTestStore) Lookup(_ context.Context, n reference.Name) (reference.Value, error) {
	r, ok := s.refs[n.String()]
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: n}
	}
	if r.Broken {
		return reference.Value{}, &reference.CorruptError{Location: n.String(), Detail: r.BrokenDetail}
	}
	return r.Value, nil
}

func (s *wrapTestStore) Each(_ context.Context, prefix string, fn func(reference.Ref) error) error {
	keys := make([]string, 0, len(s.refs))
	for k := range s.refs {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, k := range keys {
		if err := fn(s.refs[k]); err != nil {
			return err
		}
	}
	return nil
}

func (s *wrapTestStore) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	if s.beforeUpd != nil {
		s.beforeUpd(s)
	}
	if s.customUpdFn != nil {
		return s.customUpdFn(ctx, batch)
	}
	n := len(batch.Updates)
	if batch.Callback != nil {
		prep := make([]reference.TransactionUpdate, n)
		for i, u := range batch.Updates {
			prep[i] = reference.TransactionUpdate{Original: reference.CloneUpdate(u)}
		}
		if err := batch.Callback.OnTransaction(ctx, reference.TransactionEvent{
			Phase:   reference.PhasePreparing,
			Updates: prep,
		}); err != nil {
			noteErr := batch.Callback.OnTransaction(ctx, reference.TransactionEvent{
				Phase:   reference.PhaseAborted,
				Updates: prep,
			})
			return reference.BatchResult{NotificationErr: noteErr}, &reference.HookRefusedError{
				Phase:           reference.PhasePreparing,
				Cause:           err,
				NotificationErr: noteErr,
			}
		}
	}

	txUpdates := make([]reference.TransactionUpdate, n)
	outcomes := make([]reference.UpdateOutcome, n)
	var effects []reference.WriteEffect

	for i, u := range batch.Updates {
		target := u.Name
		if !u.NoDeref {
			cur := target
			for range 16 {
				r, ok := s.refs[cur.String()]
				if !ok || r.Broken || r.Value.IsDirect() {
					target = cur
					break
				}
				cur = r.Value.Target()
			}
		}
		r, exists := s.refs[target.String()]
		snap := reference.SnapshotEntry{Value: r.Value, Broken: r.Broken, BrokenDetail: r.BrokenDetail}
		outcomes[i] = reference.UpdateOutcome{
			Index:  i,
			Update: reference.CloneUpdate(u),
			Target: target,
		}
		if err := reference.CheckExpectation(target, u.Old, snap, exists, s.format, &u, i); err != nil {
			if !batch.Partial {
				return reference.BatchResult{}, err
			}
			var kind reference.ErrorKind
			switch {
			case errors.Is(err, reference.ErrNotExist):
				kind = reference.ErrNotExist
			case errors.Is(err, reference.ErrAlreadyExists):
				kind = reference.ErrAlreadyExists
			case errors.Is(err, reference.ErrExpectedSymbolic):
				kind = reference.ErrExpectedSymbolic
			default:
				kind = reference.ErrWrongOldValue
			}
			outcomes[i].Rejected = true
			outcomes[i].Kind = kind
			outcomes[i].Found = r.Value
			outcomes[i].HasFound = exists && !r.Broken
			outcomes[i].Err = err
		} else {
			outcomes[i].Applied = true
		}
		txUpdates[i] = reference.TransactionUpdate{
			Original:      reference.CloneUpdate(u),
			TargetName:    target,
			CurrentValue:  r.Value,
			CurrentExists: exists && !r.Broken,
			Rejected:      outcomes[i].Rejected,
		}
	}

	if batch.Callback != nil {
		indices := make([]int, n)
		for i := range indices {
			indices[i] = i
		}
		if err := batch.Callback.OnTransaction(ctx, reference.TransactionEvent{
			Phase:       reference.PhasePrepared,
			Updates:     reference.CloneTransactionUpdates(txUpdates),
			LayoutUnits: []reference.TransactionUnit{{Kind: "store", UpdateIndices: indices}},
		}); err != nil {
			noteErr := batch.Callback.OnTransaction(ctx, reference.TransactionEvent{
				Phase:   reference.PhaseAborted,
				Updates: reference.CloneTransactionUpdates(txUpdates),
			})
			return reference.BatchResult{NotificationErr: noteErr}, &reference.HookRefusedError{
				Phase:           reference.PhasePrepared,
				Cause:           err,
				NotificationErr: noteErr,
			}
		}
	}

	if s.refs == nil {
		s.refs = make(map[string]reference.Ref)
	}
	for i, u := range batch.Updates {
		if outcomes[i].Rejected {
			continue
		}
		t := outcomes[i].Target
		switch u.New.Kind() {
		case reference.UpdateSet:
			s.refs[t.String()] = reference.Ref{Name: t.String(), ValidName: t, Value: u.New.Value()}
		case reference.UpdateDelete:
			delete(s.refs, t.String())
		}
		effects = append(effects, reference.WriteEffect{
			Original:  u.Name,
			Target:    t,
			Value:     u.New.Value(),
			Deleted:   u.New.Kind() == reference.UpdateDelete,
			Unchanged: u.New.Kind() == reference.UpdateUnchanged,
		})
	}

	var noteErr error
	if batch.Callback != nil && !batch.SuppressCommitNote {
		noteErr = batch.Callback.OnTransaction(ctx, reference.TransactionEvent{
			Phase:   reference.PhaseCommitted,
			Updates: reference.CloneTransactionUpdates(txUpdates),
		})
	}
	return reference.BatchResult{Outcomes: outcomes, Effects: effects, NotificationErr: noteErr}, nil
}

type wrapTestRichStore struct {
	*wrapTestStore
	raw reference.Store
}

func (s *wrapTestRichStore) RawStore() reference.Store { return s.raw }

func (s *wrapTestRichStore) Properties() reference.StoreProperties {
	if s.props != nil {
		return *s.props
	}
	return reference.StoreProperties{AtomicScope: reference.AtomicWholeStore, ScanSnapshot: true}
}

func (s *wrapTestRichStore) EachPeeled(_ context.Context, prefix string, fn func(reference.Ref) error) error {
	keys := make([]string, 0, len(s.peeled))
	for k := range s.peeled {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, k := range keys {
		if err := fn(s.peeled[k]); err != nil {
			return err
		}
	}
	return nil
}

func (s *wrapTestRichStore) RefsForObject(_ context.Context, id object.ID) ([]reference.Name, error) {
	return slices.Clone(s.objRefs[id]), nil
}

func makePrefixPolicyValidator() reference.Validator {
	return profileNoDerefValidator{
		scan: func(raw string) bool {
			return raw == "HEAD" || strings.HasPrefix(raw, "refs/")
		},
		meta: func(raw string) bool {
			return raw == "ORIG_HEAD"
		},
		fn: func(_ context.Context, req reference.ValidationRequest) error {
			checkAllowed := func(raw string) error {
				if raw == "HEAD" || raw == "ORIG_HEAD" || strings.HasPrefix(raw, "refs/heads/") || strings.HasPrefix(raw, "refs/tags/") {
					return nil
				}
				return &reference.InvalidNameError{Name: raw, Reason: "disallowed reference name"}
			}
			switch req.Op {
			case reference.ValidateOpLookup, reference.ValidateOpHistory:
				return checkAllowed(req.OriginalName.String())
			case reference.ValidateOpStoredTarget:
				if !strings.HasPrefix(req.StoredTarget, "refs/") {
					return &reference.InvalidNameError{Name: req.StoredTarget, Reason: "disallowed stored target"}
				}
				return nil
			case reference.ValidateOpUpdateOperand:
				if err := checkAllowed(req.OriginalName.String()); err != nil {
					return err
				}
				if req.New.Kind() == reference.UpdateSet && req.New.Value().IsSymbolic() {
					t := req.New.Value().Target().String()
					if !strings.HasPrefix(t, "refs/") {
						return &reference.InvalidNewValueError{Name: req.OriginalName, Value: req.New.Value(), Reason: "symbolic target outside refs/"}
					}
				}
				return nil
			case reference.ValidateOpUpdateTarget:
				if !req.TargetName.IsZero() {
					return checkAllowed(req.TargetName.String())
				}
				return nil
			default:
				return nil
			}
		},
	}
}

func TestBatchOperandNewValueAndDuplicateHelpers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id1 := mustID(t, object.SHA1, '1')
	sha256ID := mustID(t, object.SHA256, '2')
	mainRef := reference.MustNewName("refs/heads/main")
	badRef := reference.RawName("FOO")
	v := makePrefixPolicyValidator()

	// Lazy isBrokenStored probe is invoked ONLY for unconstrained deletes of invalid names.
	probed := 0
	err := reference.ValidateBatchOperandNames(ctx, []reference.Update{
		{Name: badRef, Old: reference.ExpectAny(), New: reference.Delete()},
	}, v, func(raw string) (bool, error) {
		probed++
		return raw == "FOO", nil
	})
	if err != nil || probed != 1 {
		t.Fatalf("ValidateBatchOperandNames(broken unconstrained delete) = %v, probed=%d", err, probed)
	}

	probed = 0
	err = reference.ValidateBatchOperandNames(ctx, []reference.Update{
		{Name: badRef, Old: reference.ExpectID(id1), New: reference.Delete()},
	}, v, func(string) (bool, error) {
		probed++
		return true, nil
	})
	if !errors.Is(err, reference.ErrInvalidName) || probed != 0 {
		t.Fatalf("ValidateBatchOperandNames(constrained delete) = %v, probed=%d; want ErrInvalidName, 0", err, probed)
	}

	// Symbolic expectation target validation.
	err = reference.ValidateBatchOperandNames(ctx, []reference.Update{
		{Name: mainRef, Old: reference.ExpectTarget(badRef), New: reference.Delete()},
	}, v, nil)
	if !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("ValidateBatchOperandNames(invalid ExpectSymbolic) = %v, want ErrInvalidName", err)
	}

	// CheckBatchNewValue: unset, format mismatch, null ID, and valid SetDirect.
	if err := reference.CheckBatchNewValue(ctx, object.SHA1, reference.Update{Name: mainRef}, mainRef, true, false, 0, v); !errors.Is(err, reference.ErrInvalidNewValue) {
		t.Fatalf("CheckBatchNewValue(unset) = %v, want ErrInvalidNewValue", err)
	}
	if err := reference.CheckBatchNewValue(ctx, object.SHA1, reference.Update{
		Name: mainRef,
		New:  reference.SetDirect(sha256ID),
	}, mainRef, true, false, 0, v); !errors.Is(err, reference.ErrInvalidNewValue) {
		t.Fatalf("CheckBatchNewValue(sha256 on sha1) = %v, want ErrInvalidNewValue", err)
	}
	if err := reference.CheckBatchNewValue(ctx, object.SHA1, reference.Update{
		Name: mainRef,
		Old:  reference.ExpectID(id1),
		New:  reference.SetDirect(id1),
	}, mainRef, true, false, 0, v); err != nil {
		t.Fatalf("CheckBatchNewValue(valid) = %v", err)
	}

	// CheckBatchDuplicates.
	dupErr := reference.CheckBatchDuplicates(
		[]reference.Update{{Name: reference.MustNewName("HEAD")}, {Name: mainRef}},
		[]reference.Name{mainRef, mainRef},
	)
	var dup *reference.DuplicateUpdateError
	if !errors.As(dupErr, &dup) || dup.FirstIndex != 0 || dup.SecondIndex != 1 || dup.Target != mainRef {
		t.Fatalf("CheckBatchDuplicates = %v (%+v)", dupErr, dup)
	}
}

func TestWrapValidatorCapabilitiesRawViewAndPeeledScanner(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id1 := mustID(t, object.SHA1, 'a')
	id2 := mustID(t, object.SHA1, 'b')
	mainRef := reference.MustNewName("refs/heads/main")
	tagRef := reference.MustNewName("refs/tags/v1")
	deniedRef := reference.MustNewName("refs/notes/secret")
	peeledVal, err := reference.NewDirectPeeled(id1, id2)
	if err != nil {
		t.Fatalf("NewDirectPeeled: %v", err)
	}
	v := makePrefixPolicyValidator()

	// Minimal store without RawViewProvider, PeeledScanner, or ObjectIndexReader.
	plainBase := &wrapTestStore{
		format: object.SHA1,
		tag:    "plain",
		refs: map[string]reference.Ref{
			mainRef.String(): {Name: mainRef.String(), ValidName: mainRef, Value: reference.MustDirect(id1)},
		},
	}
	if reference.WrapValidator(plainBase, nil) != plainBase {
		t.Fatal("WrapValidator(base, nil) did not return base unchanged")
	}
	wsPlain := reference.WrapValidator(plainBase, v)
	if _, hasRV := reference.UnwrapAs[reference.RawViewProvider](wsPlain); hasRV {
		t.Fatal("WrapValidator exposed RawViewProvider when base lacked RawViewProvider")
	}
	if _, hasPS := reference.UnwrapAs[reference.PeeledScanner](wsPlain); hasPS {
		t.Fatal("WrapValidator exposed PeeledScanner when base lacked PeeledScanner")
	}
	if _, hasOI := reference.UnwrapAs[reference.ObjectIndexReader](wsPlain); hasOI {
		t.Fatal("WrapValidator exposed ObjectIndexReader when base lacked ObjectIndexReader")
	}
	if gotRaw := reference.RawView(wsPlain); gotRaw != plainBase {
		t.Fatalf("RawView(wsPlain) = %v, want %v", gotRaw, plainBase)
	}

	// ValidatorBindable fast-path.
	unbinds := 0
	bindable := &leafBindableStore{
		fakeDecStore: fakeDecStore{format: object.SHA1},
		unbindCount:  &unbinds,
	}
	wsBindable := reference.WrapValidator(bindable, v)
	if _, isLeaf := wsBindable.(*leafBindableStore); !isLeaf || reference.ValidatorOf(wsBindable) == nil {
		t.Fatalf("WrapValidator did not use ValidatorBindable fast-path: %T", wsBindable)
	}

	// Rich store with RawViewProvider, PeeledScanner, and ObjectIndexReader.
	rawTarget := &wrapTestStore{format: object.SHA1, tag: "raw-underlying"}
	richBase := &wrapTestRichStore{
		wrapTestStore: &wrapTestStore{
			format: object.SHA1,
			tag:    "rich",
			refs: map[string]reference.Ref{
				"FOO":              {Name: "FOO", ValidName: reference.RawName("FOO"), Value: reference.MustDirect(id1)},
				mainRef.String():   {Name: mainRef.String(), ValidName: mainRef, Value: reference.MustDirect(id1)},
				deniedRef.String(): {Name: deniedRef.String(), ValidName: deniedRef, Value: reference.MustDirect(id1)},
			},
			peeled: map[string]reference.Ref{
				"FOO":              {Name: "FOO", ValidName: reference.RawName("FOO"), Value: peeledVal},
				tagRef.String():    {Name: tagRef.String(), ValidName: tagRef, Value: peeledVal},
				deniedRef.String(): {Name: deniedRef.String(), ValidName: deniedRef, Value: peeledVal},
			},
			objRefs: map[object.ID][]reference.Name{
				id1: {reference.RawName("FOO"), mainRef, deniedRef},
			},
		},
		raw: rawTarget,
	}

	wsRich := reference.WrapValidator(richBase, v)
	rv, hasRV := reference.UnwrapAs[reference.RawViewProvider](wsRich)
	if !hasRV || rv.RawStore() != rawTarget || reference.RawView(wsRich) != rawTarget {
		t.Fatalf("RawViewProvider through WrapValidator = (%v, %v), want %v", rv, hasRV, rawTarget)
	}

	ps, hasPS := reference.UnwrapAs[reference.PeeledScanner](wsRich)
	if !hasPS {
		t.Fatal("UnwrapAs[PeeledScanner](wsRich) = false, want true")
	}
	var scanned []reference.Ref
	if err := ps.EachPeeled(ctx, "", func(r reference.Ref) error {
		scanned = append(scanned, r)
		return nil
	}); err != nil {
		t.Fatalf("EachPeeled: %v", err)
	}
	// FOO is filtered out by IncludeInScan; refs/notes/secret is coerced to Broken; refs/tags/v1 keeps PeeledID.
	if len(scanned) != 2 || !scanned[0].Broken || scanned[0].Name != deniedRef.String() || scanned[1].Name != tagRef.String() {
		t.Fatalf("EachPeeled scanned = %+v", scanned)
	}
	if pID, ok := scanned[1].Value.PeeledID(); !ok || pID != id2 {
		t.Fatalf("EachPeeled peeled ID = (%s, %v), want (%s, true)", pID, ok, id2)
	}

	oi, hasOI := reference.UnwrapAs[reference.ObjectIndexReader](wsRich)
	if !hasOI {
		t.Fatal("UnwrapAs[ObjectIndexReader](wsRich) = false, want true")
	}
	names, err := oi.RefsForObject(ctx, id1)
	if err != nil || !slices.Equal(names, []reference.Name{mainRef}) {
		t.Fatalf("RefsForObject = (%v, %v), want [refs/heads/main]", names, err)
	}
}

func TestWrapUpdaterDecoratorUnwrapperAndBatchSemantics(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id1 := mustID(t, object.SHA1, '1')
	id2 := mustID(t, object.SHA1, '2')
	head := reference.MustNewName("HEAD")
	mainRef := reference.MustNewName("refs/heads/main")
	nextRef := reference.MustNewName("refs/heads/next")
	origHead := reference.MustNewName("ORIG_HEAD")
	v := makePrefixPolicyValidator()

	tok := reference.NewStoreID()
	base := &wrapTestRichStore{
		wrapTestStore: &wrapTestStore{
			format: object.SHA1,
			tag:    "updater-cap",
			idTok:  tok,
			refs: map[string]reference.Ref{
				head.String():    {Name: head.String(), ValidName: head, Value: reference.MustSymbolic(mainRef)},
				mainRef.String(): {Name: mainRef.String(), ValidName: mainRef, Value: reference.MustDirect(id1)},
				"FOO":            {Name: "FOO", Broken: true, BrokenDetail: "corrupt loose"},
			},
		},
	}

	// WrapUpdater preserves underlying capabilities via DecoratorUnwrapper.
	wu := reference.WrapUpdater(base, v)
	if fm, ok := reference.UnwrapAs[reference.Formatter](wu); !ok || fm.Format() != object.SHA1 {
		t.Fatalf("UnwrapAs[Formatter](wu) = (%v, %v)", fm, ok)
	}
	if pr, ok := reference.UnwrapAs[reference.PropertyReporter](wu); !ok || pr.Properties().AtomicScope != reference.AtomicWholeStore {
		t.Fatalf("UnwrapAs[PropertyReporter](wu) = (%v, %v)", pr, ok)
	}
	if rd, ok := reference.UnwrapAs[reference.Reader](wu); !ok || rd == nil {
		t.Fatalf("UnwrapAs[Reader](wu) = (%v, %v)", rd, ok)
	}
	if sc, ok := reference.UnwrapAs[reference.Scanner](wu); !ok || sc == nil {
		t.Fatalf("UnwrapAs[Scanner](wu) = (%v, %v)", sc, ok)
	}
	if ir, ok := reference.UnwrapAs[reference.StoreIdentityReporter](wu); !ok || ir.StoreIdentity() != tok {
		t.Fatalf("UnwrapAs[StoreIdentityReporter](wu) = (%v, %v)", ir, ok)
	}
	if tc, ok := reference.UnwrapAs[fakeTagCap](wu); !ok || tc.Tag() != "updater-cap" {
		t.Fatalf("UnwrapAs[fakeTagCap](wu) = (%v, %v)", tc, ok)
	}
	// Re-wrapping WrapUpdater replaces validator without nested wrapper layers.
	wu2 := reference.WrapUpdater(wu, v)
	if reference.ValidatorOf(wu2) == nil {
		t.Fatal("ValidatorOf(wu2) == nil")
	}

	// Partial batch with:
	// [0] Tier-1 invalid new value (rejected before delegation)
	// [1] CompareResolvedOnNoDeref on symbolic HEAD -> ExpectID(id1) detaches HEAD to id2
	// [2] Metadata write to ORIG_HEAD -> Effects marks NonReferenceMetadata = true
	// [3] Unconstrained delete of broken ref FOO -> rewritten to NoDeref and deleted
	var seenPhases []reference.TransactionPhase
	res, err := wu.Update(ctx, reference.Batch{
		Partial: true,
		Updates: []reference.Update{
			{Name: nextRef},
			{Name: head, Old: reference.ExpectID(id1), New: reference.SetDirect(id2), NoDeref: true},
			{Name: origHead, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2), NoDeref: true},
			{Name: reference.RawName("FOO"), Old: reference.ExpectAny(), New: reference.Delete()},
		},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			seenPhases = append(seenPhases, ev.Phase)
			if len(ev.Updates) != 4 {
				t.Errorf("phase %v callback updates len = %d, want 4", ev.Phase, len(ev.Updates))
			}
			// Original NoDeref ExpectID(id1) must be restored for the caller's hook.
			if ev.Updates[1].Original.Old != reference.ExpectID(id1) {
				t.Errorf("phase %v callback leaked rewritten Old: %+v", ev.Phase, ev.Updates[1].Original.Old)
			}
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("wu.Update(partial): %v", err)
	}
	if res.Profile != "custom-profile" || len(res.Outcomes) != 4 {
		t.Fatalf("BatchResult = %+v", res)
	}
	if !res.Outcomes[0].Rejected || res.Outcomes[0].Kind != reference.ErrInvalidNewValue {
		t.Fatalf("Outcomes[0] = %+v, want Rejected ErrInvalidNewValue", res.Outcomes[0])
	}
	if !res.Outcomes[1].Applied || res.Outcomes[1].Update.Old != reference.ExpectID(id1) {
		t.Fatalf("Outcomes[1] = %+v, want Applied with original ExpectID", res.Outcomes[1])
	}
	if !slices.Equal(seenPhases, []reference.TransactionPhase{reference.PhasePreparing, reference.PhasePrepared, reference.PhaseCommitted}) {
		t.Fatalf("seenPhases = %v", seenPhases)
	}
	hasMetaEffect := false
	for _, eff := range res.Effects {
		if eff.Target == origHead && eff.NonReferenceMetadata {
			hasMetaEffect = true
		}
	}
	if !hasMetaEffect {
		t.Fatalf("Effects missing NonReferenceMetadata on ORIG_HEAD: %+v", res.Effects)
	}
	if _, stillHasBroken := base.refs["FOO"]; stillHasBroken {
		t.Fatal("broken ref FOO was not deleted")
	}

	// CompareResolvedOnNoDeref race retry succeeds when symbolic target flips once before lock.
	base.refs[head.String()] = reference.Ref{Name: head.String(), ValidName: head, Value: reference.MustSymbolic(mainRef)}
	base.refs[nextRef.String()] = reference.Ref{Name: nextRef.String(), ValidName: nextRef, Value: reference.MustDirect(id1)}
	raceStep := 0
	base.beforeUpd = func(s *wrapTestStore) {
		raceStep++
		if raceStep == 1 {
			s.refs[head.String()] = reference.Ref{Name: head.String(), ValidName: head, Value: reference.MustSymbolic(nextRef)}
		}
	}
	ws := reference.WrapValidator(base.wrapTestStore, v)
	if _, err := ws.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: head, Old: reference.ExpectID(id1), New: reference.SetDirect(id2), NoDeref: true},
		},
	}); err != nil || raceStep != 2 {
		t.Fatalf("NoDeref symbolic race retry = %v, raceStep=%d; want nil, 2", err, raceStep)
	}
}

func TestWrapValidatorRapidProperties(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id1 := mustID(t, object.SHA1, '1')
	v := makePrefixPolicyValidator()

	rapid.Check(t, func(rt *rapid.T) {
		seg := rapid.StringMatching(`[a-z]{1,6}`).Draw(rt, "seg")
		prefix := rapid.SampledFrom([]string{"refs/heads/", "refs/tags/", "refs/notes/", "custom/"}).Draw(rt, "prefix")
		raw := prefix + seg
		name := reference.MustNewName(raw)

		base := &wrapTestStore{
			format: object.SHA1,
			refs: map[string]reference.Ref{
				raw: {Name: raw, ValidName: name, Value: reference.MustDirect(id1)},
			},
		}
		ws := reference.WrapValidator(base, v)
		_, lookupErr := ws.Lookup(ctx, name)
		wantAllowed := strings.HasPrefix(raw, "refs/heads/") || strings.HasPrefix(raw, "refs/tags/")
		if (lookupErr == nil) != wantAllowed {
			rt.Fatalf("Lookup(%q) err=%v, wantAllowed=%v", raw, lookupErr, wantAllowed)
		}
	})
}

func TestCheckBatchNewValueDeleteInvokesTargetValidator(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	head := reference.MustNewName("HEAD")
	sym := reference.MustNewName("refs/heads/sym")
	id1 := mustID(t, object.SHA1, '1')

	forbidDeleteHead := profileNoDerefValidator{
		fn: func(_ context.Context, req reference.ValidationRequest) error {
			if req.Op == reference.ValidateOpUpdateTarget && req.New.Kind() == reference.UpdateDelete {
				if req.OriginalName == head || req.TargetName == head {
					return &reference.InvalidNewValueError{Name: head, Reason: "deleting HEAD is not allowed"}
				}
			}
			return nil
		},
	}

	base := &wrapTestStore{
		format: object.SHA1,
		refs: map[string]reference.Ref{
			"HEAD":           {Name: "HEAD", ValidName: head, Broken: true},
			"refs/heads/sym": {Name: "refs/heads/sym", ValidName: sym, Value: reference.MustSymbolic(head)},
			"refs/heads/ok":  {Name: "refs/heads/ok", ValidName: reference.MustNewName("refs/heads/ok"), Value: reference.MustDirect(id1)},
		},
	}
	ws := reference.WrapValidator(base, forbidDeleteHead)

	var invNew *reference.InvalidNewValueError
	if _, err := ws.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: head, New: reference.Delete()}},
	}); !errors.As(err, &invNew) || invNew.Index != 0 {
		t.Fatalf("Delete(HEAD) = %v, want *InvalidNewValueError at index 0", err)
	}
	base.refs["HEAD"] = reference.Ref{Name: "HEAD", ValidName: head, Value: reference.MustDirect(id1)}
	if _, err := ws.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: sym, New: reference.Delete()}},
	}); !errors.As(err, &invNew) || invNew.Index != 0 {
		t.Fatalf("Delete(sym -> HEAD) = %v, want *InvalidNewValueError at index 0", err)
	}
}

type wrapPropsTestStore struct {
	*wrapTestStore
	props reference.StoreProperties
}

func (s *wrapPropsTestStore) Properties() reference.StoreProperties { return s.props }

func TestWrapValidatorAndWrapUpdaterCapabilityUnwrapGuards(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id1 := mustID(t, object.SHA1, '1')
	denied := reference.MustNewName("refs/notes/secret")
	v := makePrefixPolicyValidator()

	base := &wrapPropsTestStore{
		wrapTestStore: &wrapTestStore{
			format: object.SHA1,
			refs:   map[string]reference.Ref{},
		},
		props: reference.StoreProperties{AtomicScope: reference.AtomicWholeStore},
	}

	ws := reference.WrapValidator(base, v)
	if _, ok := reference.UnwrapAs[*wrapPropsTestStore](ws); ok {
		t.Fatal("UnwrapAs[*wrapPropsTestStore] bypassed WrapValidator")
	}
	type updaterWithProps interface {
		reference.Updater
		reference.PropertyReporter
	}
	upProps, ok := reference.UnwrapAs[updaterWithProps](ws)
	if !ok {
		t.Fatal("UnwrapAs[updaterWithProps](ws) = false, want validated wrapper")
	}
	if _, err := upProps.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: denied, New: reference.SetDirect(id1)}},
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("upProps.Update(denied) = %v, want ErrInvalidName", err)
	}

	wu := reference.WrapUpdater(base, v)
	if _, ok := reference.UnwrapAs[*wrapPropsTestStore](wu); ok {
		t.Fatal("UnwrapAs[*wrapPropsTestStore] bypassed WrapUpdater")
	}
	if _, ok := reference.UnwrapAs[reference.Store](wu); ok {
		t.Fatal("UnwrapAs[reference.Store] bypassed WrapUpdater onto unvalidated Store")
	}
	if _, ok := reference.UnwrapAs[reference.Source](wu); !ok {
		t.Fatal("UnwrapAs[reference.Source](wu) = false, want read-only Source allowed")
	}
	if props, ok := reference.PropertiesOf(wu); !ok || props.AtomicScope != reference.AtomicWholeStore {
		t.Fatalf("PropertiesOf(wu) = (%+v, %v), want AtomicWholeStore", props, ok)
	}
}
