package reference_test

import (
	"context"
	"errors"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestValidatorCapabilitiesAndDefaults(t *testing.T) {
	t.Parallel()
	if !reference.IncludeInScan(nil, "channels/stable") || !reference.IncludeInScan(nil, "FOO") {
		t.Fatal("IncludeInScan(nil, ...) must return true")
	}
	if reference.IsNonReferenceMetadata(nil, "config") || reference.IsNonReferenceMetadata(nil, "objects/info/alternates") {
		t.Fatal("IsNonReferenceMetadata(nil, ...) must return false")
	}
	plainV := reference.ValidatorFunc(func(context.Context, reference.ValidationRequest) error { return nil })
	if !reference.IncludeInScan(plainV, "FOO") || reference.IsNonReferenceMetadata(plainV, "config") {
		t.Fatal("plain Validator without optional interfaces must default to IncludeInScan=true and IsNonReferenceMetadata=false")
	}
	smv := scanMetaValidator{
		scan:      func(raw string) bool { return strings.HasPrefix(raw, "channels/") },
		meta:      func(raw string) bool { return raw == "config" },
		nonMember: true,
		fn: func(_ context.Context, req reference.ValidationRequest) error {
			if req.Op == reference.ValidateOpHistory && req.OriginalName.String() == "channels/denied" {
				return &reference.InvalidNameError{Name: req.OriginalName.String(), Reason: "denied"}
			}
			if req.Op == reference.ValidateOpHistory && req.OriginalName.String() == "channels/boom" {
				return context.Canceled
			}
			return nil
		},
	}
	if !reference.IncludeInScan(smv, "channels/stable") || reference.IncludeInScan(smv, "FOO") {
		t.Fatal("IncludeInScan did not delegate to EnumerationFilter")
	}
	if !reference.IsNonReferenceMetadata(smv, "config") || reference.IsNonReferenceMetadata(smv, "channels/stable") {
		t.Fatal("IsNonReferenceMetadata did not delegate to MetadataClassifier")
	}
	if reference.AdmitsNonMemberOperands(nil) || reference.AdmitsNonMemberOperands(plainV) {
		t.Fatal("AdmitsNonMemberOperands must default to false")
	}
	evWrapped := reference.NewExcludeValidator(smv, func(n reference.Name) bool { return n.String() == "channels/excluded" })
	if !reference.AdmitsNonMemberOperands(smv) || !reference.AdmitsNonMemberOperands(evWrapped) {
		t.Fatal("AdmitsNonMemberOperands did not delegate through NewExcludeValidator")
	}
}

func TestCoordinationHoldAndExtraRoots(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	owner := reference.NewStoreID()
	otherOwner := reference.NewStoreID()

	if err := reference.CheckCoordinationHold(ctx, owner, false); err != nil {
		t.Fatalf("optional absent hold failed: %v", err)
	}
	if err := reference.CheckCoordinationHold(ctx, owner, true); !errors.Is(err, reference.ErrCapabilityUnavailable) {
		t.Fatalf("required absent hold: got %v, want ErrCapabilityUnavailable", err)
	}

	hold := &fakeCoordHold{active: true, owner: owner}
	hCtx := reference.WithCoordinationHold(ctx, hold)
	if got, ok := reference.CoordinationHoldFromContext(hCtx); !ok || got != hold {
		t.Fatalf("CoordinationHoldFromContext mismatch: %v %v", got, ok)
	}
	if err := reference.CheckCoordinationHold(hCtx, owner, true); err != nil {
		t.Fatalf("valid hold failed: %v", err)
	}
	if err := reference.CheckCoordinationHold(hCtx, otherOwner, true); !errors.Is(err, reference.ErrCapabilityUnavailable) {
		t.Fatalf("mismatched owner: got %v", err)
	}

	// Object-store fence expiry translates to reference.ErrLockHeld without matching object.ErrLockHeld.
	fenceHold := &fakeCoordHold{active: false, err: &object.LockHeldError{Lock: "gc"}}
	fErr := reference.CheckCoordinationHold(reference.WithCoordinationHold(ctx, fenceHold), owner, true)
	if !errors.Is(fErr, reference.ErrLockHeld) || errors.Is(fErr, object.ErrLockHeld) {
		t.Fatalf("fence expiry error kind mismatch: %v", fErr)
	}

	inactiveHold := &fakeCoordHold{active: false}
	if err := reference.CheckCoordinationHold(reference.WithCoordinationHold(ctx, inactiveHold), reference.StoreID{}, false); !errors.Is(err, reference.ErrLockHeld) {
		t.Fatalf("inactive hold: got %v, want ErrLockHeld", err)
	}

	idA := mustID(t, object.SHA1, 'a')
	nullID := reference.NullID(object.SHA1)
	rs := reference.NewRootSource(&extraRootsStubStore{extra: []object.ID{idA, nullID, idA}})
	roots, err := rs.Roots(ctx)
	if err != nil {
		t.Fatalf("Roots: %v", err)
	}
	if len(roots) != 1 || roots[0] != idA {
		t.Fatalf("ExtraRoots mismatch: got %v, want [%s]", roots, idA)
	}
}

func TestCapabilityInterceptorPrecedence(t *testing.T) {
	t.Parallel()
	base := &baseWithBothCaps{
		fakeDecStore: fakeDecStore{format: object.SHA1, tag: "passthrough-tag"},
	}
	dec := &interceptingDecorator{
		StoreDecorator: reference.StoreDecorator{Base: base},
		caps:           []any{nil, customInterceptAdapter{label: "validated-adapter"}, nil},
	}

	gotCap, ok := reference.UnwrapAs[customInterceptCap](dec)
	if !ok || gotCap.InterceptLabel() != "validated-adapter" {
		t.Fatalf("UnwrapAs[customInterceptCap](dec) = (%v, %v), want validated-adapter", gotCap, ok)
	}
	// Outer StoreDecorator wrapping an intercepting decorator also resolves the intercepted adapter.
	outer := &reference.StoreDecorator{Base: dec}
	gotOuter, ok := reference.UnwrapAs[customInterceptCap](outer)
	if !ok || gotOuter.InterceptLabel() != "validated-adapter" {
		t.Fatalf("UnwrapAs[customInterceptCap](outer) = (%v, %v), want validated-adapter", gotOuter, ok)
	}
	// Non-intercepted capability falls through to Base via StoreUnwrapper.
	gotTag, ok := reference.UnwrapAs[fakeTagCap](outer)
	if !ok || gotTag.Tag() != "passthrough-tag" {
		t.Fatalf("UnwrapAs[fakeTagCap](outer) = (%v, %v), want passthrough-tag", gotTag, ok)
	}
}

func TestConsolidatedHelpersChannelLockAndCoordinationHolds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id1 := mustID(t, object.SHA1, 'a')
	id2 := mustID(t, object.SHA1, 'b')
	id3 := mustID(t, object.SHA1, 'c')

	// AppendEachRoots and AppendExtraRoots deduplication and ordering.
	peeledVal, err := reference.NewDirectPeeled(id1, id2)
	if err != nil {
		t.Fatalf("NewDirectPeeled: %v", err)
	}
	scanStore := &fakeDecStore{
		format: object.SHA1,
		refs: map[string]reference.Value{
			"refs/tags/v1": peeledVal,
			"HEAD":         reference.MustSymbolic(reference.MustNewName("refs/tags/v1")),
		},
	}
	seen := make(map[object.ID]struct{})
	roots, err := reference.AppendEachRoots(ctx, scanStore, seen, nil)
	if err != nil || len(roots) != 2 || roots[0] != id1 || roots[1] != id2 {
		t.Fatalf("AppendEachRoots = (%v, %v), want [%s %s]", roots, err, id1, id2)
	}
	extraStub := &extraRootsStubStore{extra: []object.ID{id2, object.ID{}, reference.NullID(object.SHA1), id3}}
	roots, err = reference.AppendExtraRoots(ctx, extraStub, seen, roots)
	if err != nil || len(roots) != 3 || roots[2] != id3 {
		t.Fatalf("AppendExtraRoots = (%v, %v), want [%s %s %s]", roots, err, id1, id2, id3)
	}

	// ValidateName: wire-only when v == nil; delegates to v when present.
	if err := reference.ValidateName(ctx, reference.ValidateOpLookup, reference.MustNewName("refs/heads/main"), nil); err != nil {
		t.Fatalf("ValidateName(valid, nil) = %v", err)
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpLookup, reference.RawName("FOO"), nil); err != nil {
		t.Fatalf("ValidateName(FOO, nil) = %v, want nil under wire-only framing", err)
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpLookup, reference.RawName("bad\nwire"), nil); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("ValidateName(bad\\nwire, nil) = %v, want ErrInvalidName", err)
	}
	customV := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.Op != reference.ValidateOpHistory || req.OriginalName.String() != "FOO" {
			return &reference.InvalidNameError{Name: req.OriginalName.String(), Reason: "unexpected"}
		}
		return nil
	})
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, reference.RawName("FOO"), customV); err != nil {
		t.Fatalf("ValidateName(FOO, customV) = %v", err)
	}

	// ValidateStoredSymbolicTarget: wire-only when v == nil; delegates to v when present.
	head := reference.MustNewName("HEAD")
	allowAllV := reference.ValidatorFunc(func(context.Context, reference.ValidationRequest) error { return nil })
	for _, badWire := range []string{"", "refs/heads/a\nb", "refs/heads/a\x00b"} {
		if err := reference.ValidateStoredSymbolicTarget(ctx, head, badWire, allowAllV); !errors.Is(err, reference.ErrCorrupt) {
			t.Fatalf("ValidateStoredSymbolicTarget(%q) = %v, want ErrCorrupt", badWire, err)
		}
	}
	if err := reference.ValidateStoredSymbolicTarget(ctx, head, "refs/heads/main", nil); err != nil {
		t.Fatalf("ValidateStoredSymbolicTarget(refs/heads/main, nil) = %v", err)
	}
	if err := reference.ValidateStoredSymbolicTarget(ctx, head, "FOO", nil); err != nil {
		t.Fatalf("ValidateStoredSymbolicTarget(FOO, nil) = %v, want nil under wire-only framing", err)
	}
	if err := reference.ValidateStoredSymbolicTarget(ctx, head, "FOO", allowAllV); err != nil {
		t.Fatalf("ValidateStoredSymbolicTarget(FOO, allowAllV) = %v", err)
	}
	denyV := reference.ValidatorFunc(func(context.Context, reference.ValidationRequest) error {
		return &reference.InvalidNameError{Name: "FOO", Reason: "denied"}
	})
	if err := reference.ValidateStoredSymbolicTarget(ctx, head, "FOO", denyV); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("ValidateStoredSymbolicTarget(FOO, denyV) = %v, want ErrCorrupt", err)
	}

	// AcquireChannelLock
	ch := make(chan struct{}, 1)
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := reference.AcquireChannelLock(cancelledCtx, ch, time.Second, "res", "p"); !errors.Is(err, context.Canceled) {
		t.Fatalf("AcquireChannelLock(cancelled up front) = %v, want context.Canceled", err)
	}
	rel, err := reference.AcquireChannelLock(ctx, ch, 0, "res", "p")
	if err != nil || len(ch) != 1 {
		t.Fatalf("AcquireChannelLock(fast path) = %v, len=%d", err, len(ch))
	}
	// Immediate zero-wait contention.
	var gotLH *reference.LockHeldError
	_, zErr := reference.AcquireChannelLock(ctx, ch, 0, "res", "path0")
	if !errors.As(zErr, &gotLH) || gotLH.Resource != "res" || gotLH.Path != "path0" {
		t.Fatalf("AcquireChannelLock(waitBound=0 contended) = %v (%+v)", zErr, gotLH)
	}
	// Timed-out contention.
	if _, tErr := reference.AcquireChannelLock(ctx, ch, 5*time.Millisecond, "res", "pathT"); !errors.Is(tErr, reference.ErrLockHeld) {
		t.Fatalf("AcquireChannelLock(timeout) = %v, want ErrLockHeld", tErr)
	}
	// Context cancellation while waiting.
	var wg sync.WaitGroup
	defer wg.Wait()
	waitCtx, waitCancel := context.WithCancel(ctx)
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(5 * time.Millisecond)
		waitCancel()
	}()
	_, cErr := reference.AcquireChannelLock(waitCtx, ch, 5*time.Second, "res", "pathC")
	waitCancel()
	wg.Wait()
	if !errors.Is(cErr, context.Canceled) {
		t.Fatalf("AcquireChannelLock(cancel while waiting) = %v, want context.Canceled", cErr)
	}
	// Contended acquire succeeds when holder releases before waitBound, and release is idempotent.
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(5 * time.Millisecond)
		rel()
		rel() // idempotent second call
	}()
	rel2, wErr := reference.AcquireChannelLock(ctx, ch, 5*time.Second, "res", "pathW")
	wg.Wait()
	if wErr != nil {
		t.Fatalf("AcquireChannelLock(unblocked wait) = %v", wErr)
	}
	rel2()
	rel2()
	if len(ch) != 0 {
		t.Fatalf("channel still occupied after release: len=%d", len(ch))
	}

	// CheckCoordinationHolds
	ownerA := reference.StoreIDFrom("ownerA")
	ownerB := reference.StoreIDFrom("ownerB")
	chHold := &countingCoordHold{active: true}
	hCtx := reference.WithCoordinationHold(ctx, chHold)
	if err := reference.CheckCoordinationHolds(hCtx, true, ownerA, reference.StoreID{}, ownerA, ownerB); err != nil {
		t.Fatalf("CheckCoordinationHolds(dedup) = %v", err)
	}
	if !slices.Equal(chHold.validateCalls, []reference.StoreID{ownerA, ownerB}) {
		t.Fatalf("CheckCoordinationHolds validateCalls = %v, want [ownerA ownerB]", chHold.validateCalls)
	}
	// Zero StoreID checks Active() without invoking ValidateForStore.
	if err := reference.CheckCoordinationHolds(hCtx, false, reference.StoreID{}); err != nil {
		t.Fatalf("CheckCoordinationHolds(zero StoreID) = %v", err)
	}
	if len(chHold.validateCalls) != 2 {
		t.Fatalf("CheckCoordinationHolds(zero StoreID) invoked ValidateForStore: %v", chHold.validateCalls)
	}
	// All-zero or empty owners still enforce maintenance hold requirement and active check.
	if err := reference.CheckCoordinationHolds(ctx, true, reference.StoreID{}, reference.StoreID{}); !errors.Is(err, reference.ErrCapabilityUnavailable) {
		t.Fatalf("CheckCoordinationHolds(zero owners, maintenance=true) = %v, want ErrCapabilityUnavailable", err)
	}
	if err := reference.CheckCoordinationHolds(reference.WithCoordinationHold(ctx, &countingCoordHold{active: false}), false); !errors.Is(err, reference.ErrLockHeld) {
		t.Fatalf("CheckCoordinationHolds(inactive, no owners) = %v, want ErrLockHeld", err)
	}
}

func TestLookupEachAndRefsForObjectValidated(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id1 := mustID(t, object.SHA1, '1')
	mainName := reference.MustNewName("refs/heads/main")
	headName := reference.MustNewName("HEAD")
	fooName := reference.MustNewName("FOO")

	v := scanMetaValidator{
		scan: func(raw string) bool { return raw == "HEAD" || strings.HasPrefix(raw, "refs/") },
		fn: func(_ context.Context, req reference.ValidationRequest) error {
			switch req.Op {
			case reference.ValidateOpLookup:
				raw := req.OriginalName.String()
				if raw != "HEAD" && !strings.HasPrefix(raw, "refs/heads/") {
					return &reference.InvalidNameError{Name: raw, Reason: "denied"}
				}
			case reference.ValidateOpStoredTarget:
				if !strings.HasPrefix(req.StoredTarget, "refs/heads/") {
					return &reference.InvalidNameError{Name: req.StoredTarget, Reason: "bad stored target"}
				}
			}
			return nil
		},
	}

	rd := mapReader{
		"refs/heads/main": reference.MustDirect(id1),
		"HEAD":            reference.MustSymbolic(fooName),
	}
	if val, err := reference.LookupValidated(ctx, rd, v, mainName); err != nil || val.TargetID() != id1 {
		t.Fatalf("LookupValidated(main) = (%v, %v), want %s", val, err, id1)
	}
	if _, err := reference.LookupValidated(ctx, rd, v, fooName); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("LookupValidated(FOO) = %v, want ErrInvalidName", err)
	}
	if _, err := reference.LookupValidated(ctx, rd, v, headName); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("LookupValidated(HEAD -> FOO) = %v, want ErrCorrupt", err)
	}

	sc := sliceRefScanner{
		{Name: "FOO", Value: reference.MustDirect(id1)},
		{Name: "HEAD", Value: reference.MustSymbolic(fooName)},
		{Name: "refs/heads/main", Value: reference.MustDirect(id1)},
		{Name: "refs/tags/v1", Value: reference.MustDirect(id1)},
		{Name: "refs/bad\nwire", Value: reference.MustDirect(id1)},
	}
	var got []reference.Ref
	if err := reference.EachValidated(ctx, sc, v, "", func(r reference.Ref) error {
		got = append(got, r)
		return nil
	}); err != nil {
		t.Fatalf("EachValidated: %v", err)
	}
	// FOO is filtered by IncludeInScan; HEAD (forbidden stored target), refs/tags/v1 (invalid lookup name),
	// and refs/bad\nwire (invalid wire name) are coerced to Broken; refs/heads/main passes intact.
	if len(got) != 4 {
		t.Fatalf("EachValidated count = %d, want 4: %+v", len(got), got)
	}
	if !got[0].Broken || got[0].Name != "HEAD" {
		t.Fatalf("got[0] = %+v, want Broken HEAD", got[0])
	}
	if got[1].Broken || got[1].Name != "refs/heads/main" || got[1].ValidName != mainName {
		t.Fatalf("got[1] = %+v, want valid refs/heads/main", got[1])
	}
	if !got[2].Broken || got[2].Name != "refs/tags/v1" {
		t.Fatalf("got[2] = %+v, want Broken refs/tags/v1", got[2])
	}
	if !got[3].Broken || got[3].Name != "refs/bad\nwire" {
		t.Fatalf("got[3] = %+v, want Broken wire name", got[3])
	}

	oi := fakeObjIndexReader{
		names: []reference.Name{
			fooName,
			mainName,
			reference.MustNewName("refs/tags/v1"),
		},
	}
	names, err := reference.RefsForObjectValidated(ctx, object.SHA1, oi, v, id1)
	if err != nil || !slices.Equal(names, []reference.Name{mainName}) {
		t.Fatalf("RefsForObjectValidated = (%v, %v), want [refs/heads/main]", names, err)
	}
	allNames, err := reference.RefsForObjectValidated(ctx, object.SHA1, oi, nil, id1)
	if err != nil || len(allNames) != 3 {
		t.Fatalf("RefsForObjectValidated(nil validator) = (%v, %v), want 3 names", allNames, err)
	}

	// EachPeeledValidated preserves peeled IDs and enforces prefix + validator rules.
	id2 := mustID(t, object.SHA1, '2')
	peeledVal, err := reference.NewDirectPeeled(id1, id2)
	if err != nil {
		t.Fatalf("NewDirectPeeled: %v", err)
	}
	rawPeeledRefs := []reference.Ref{
		{Name: "FOO", Value: peeledVal},
		{Name: "HEAD", Value: reference.MustSymbolic(fooName)},
		{Name: "refs/heads/annotated", Value: peeledVal},
		{Name: "refs/tags/v1", Value: peeledVal},
	}
	var gotPeeled []reference.Ref
	err = reference.EachPeeledValidated(ctx, v, "refs/", func(visit func(reference.Ref) error) error {
		for _, r := range rawPeeledRefs {
			if err := visit(r); err != nil {
				return err
			}
		}
		return nil
	}, func(r reference.Ref) error {
		gotPeeled = append(gotPeeled, r)
		return nil
	})
	if err != nil {
		t.Fatalf("EachPeeledValidated: %v", err)
	}
	if len(gotPeeled) != 2 {
		t.Fatalf("EachPeeledValidated count = %d, want 2: %+v", len(gotPeeled), gotPeeled)
	}
	if gotPeeled[0].Broken || gotPeeled[0].Name != "refs/heads/annotated" {
		t.Fatalf("gotPeeled[0] = %+v, want valid refs/heads/annotated", gotPeeled[0])
	}
	if pID, ok := gotPeeled[0].Value.PeeledID(); !ok || pID != id2 {
		t.Fatalf("gotPeeled[0] peeled ID = (%v, %v), want (%s, true)", pID, ok, id2)
	}
	if !gotPeeled[1].Broken || gotPeeled[1].Name != "refs/tags/v1" {
		t.Fatalf("gotPeeled[1] = %+v, want Broken refs/tags/v1", gotPeeled[1])
	}
}

type decUnwrapUpdater struct {
	base any
	v    reference.Validator
}

func (u *decUnwrapUpdater) UnwrapDecorator() any           { return u.base }
func (u *decUnwrapUpdater) Validator() reference.Validator { return u.v }
func (u *decUnwrapUpdater) Update(context.Context, reference.Batch) (reference.BatchResult, error) {
	return reference.BatchResult{}, nil
}

type leafBindableStore struct {
	fakeDecStore
	unbindCount *int
}

func (s *leafBindableStore) WithValidator(v reference.Validator) reference.Store {
	if v == nil && s.unbindCount != nil {
		*s.unbindCount++
	}
	cp := *s
	cp.v = v
	return &cp
}

type wrapBindableStore struct {
	reference.StoreDecorator
	v reference.Validator
}

func (w *wrapBindableStore) Validator() reference.Validator { return w.v }
func (w *wrapBindableStore) WithValidator(v reference.Validator) reference.Store {
	if v == nil {
		return w.Base
	}
	return &wrapBindableStore{StoreDecorator: w.StoreDecorator, v: v}
}

type rawProviderStore struct {
	fakeDecStore
	raw reference.Store
}

func (r *rawProviderStore) RawStore() reference.Store { return r.raw }

type nonComparableBindableStore struct {
	nonComparableValueStore
	v reference.Validator
}

func (s nonComparableBindableStore) Validator() reference.Validator { return s.v }
func (s nonComparableBindableStore) WithValidator(v reference.Validator) reference.Store {
	s.v = v
	return s
}

func TestDecoratorUnwrapperAndRawView(t *testing.T) {
	t.Parallel()
	v1 := reference.ValidatorFunc(func(context.Context, reference.ValidationRequest) error { return nil })
	v2 := reference.ValidatorFunc(func(context.Context, reference.ValidationRequest) error { return nil })

	base := &fakeDecStore{format: object.SHA1, tag: "through-updater", v: v1}
	upd := &decUnwrapUpdater{base: base}
	if tagCap, ok := reference.UnwrapAs[fakeTagCap](upd); !ok || tagCap.Tag() != "through-updater" {
		t.Fatalf("UnwrapAs[fakeTagCap] through DecoratorUnwrapper = (%v, %v)", tagCap, ok)
	}
	if fmtCap, ok := reference.UnwrapAs[reference.Formatter](upd); !ok || fmtCap.Format() != object.SHA1 {
		t.Fatalf("UnwrapAs[Formatter] through DecoratorUnwrapper = (%v, %v)", fmtCap, ok)
	}
	if reference.ValidatorOf(upd) == nil {
		t.Fatal("ValidatorOf did not traverse DecoratorUnwrapper")
	}
	outerUpd := &decUnwrapUpdater{base: upd, v: v2}
	if reference.ValidatorOf(outerUpd) == nil {
		t.Fatal("ValidatorOf did not return outermost DecoratorUnwrapper validator")
	}

	// Cyclic DecoratorUnwrapper terminates cleanly within max depth.
	cyc := &decUnwrapUpdater{}
	cyc.base = cyc
	if _, ok := reference.UnwrapAs[fakeTagCap](cyc); ok {
		t.Fatal("cyclic DecoratorUnwrapper unexpectedly matched")
	}
	if reference.ValidatorOf(cyc) != nil {
		t.Fatal("cyclic DecoratorUnwrapper unexpectedly returned validator")
	}

	// RawView: nil, RawViewProvider, single-unbind leaf vs multi-layer wrapper unbind, non-comparable Store.
	if reference.RawView(nil) != nil {
		t.Fatal("RawView(nil) != nil")
	}
	rawTarget := &fakeDecStore{format: object.SHA1, tag: "raw-view"}
	withRV := &rawProviderStore{fakeDecStore: fakeDecStore{format: object.SHA1, v: v1}, raw: rawTarget}
	if got := reference.RawView(withRV); got != rawTarget {
		t.Fatalf("RawView(RawViewProvider) = %v, want %v", got, rawTarget)
	}

	unbinds := 0
	leaf := &leafBindableStore{
		fakeDecStore: fakeDecStore{format: object.SHA1, v: v1},
		unbindCount:  &unbinds,
	}
	rawLeaf := reference.RawView(leaf)
	if unbinds != 1 || reference.ValidatorOf(rawLeaf) != nil {
		t.Fatalf("RawView(leaf) unbinds=%d, validator=%v; want unbinds=1, validator=nil", unbinds, reference.ValidatorOf(rawLeaf))
	}

	unbinds = 0
	stacked := &wrapBindableStore{
		StoreDecorator: reference.StoreDecorator{
			Base: &wrapBindableStore{
				StoreDecorator: reference.StoreDecorator{Base: leaf},
				v:              v1,
			},
		},
		v: v2,
	}
	rawStacked := reference.RawView(stacked)
	if unbinds != 1 || reference.ValidatorOf(rawStacked) != nil {
		t.Fatalf("RawView(stacked) unbinds=%d, validator=%v; want unbinds=1, validator=nil", unbinds, reference.ValidatorOf(rawStacked))
	}

	// Nil-returning RawViewProvider falls back to ValidatorBindable unbinding.
	nilRV := &rawProviderStore{fakeDecStore: fakeDecStore{format: object.SHA1}, raw: nil}
	wrappedNilRV := &wrapBindableStore{StoreDecorator: reference.StoreDecorator{Base: nilRV}, v: v1}
	if got := reference.RawView(wrappedNilRV); got != nilRV {
		t.Fatalf("RawView(nil RawStore fallback) = %v, want %v", got, nilRV)
	}

	// Non-comparable Store implementing ValidatorBindable never panics in RawView.
	nc := nonComparableBindableStore{
		nonComparableValueStore: nonComparableValueStore{
			format: object.SHA1,
			notes:  []string{"nc"},
		},
		v: v1,
	}
	rawNC := reference.RawView(nc)
	if reference.ValidatorOf(rawNC) != nil {
		t.Fatalf("RawView(nonComparableBindableStore) left validator non-nil: %v", reference.ValidatorOf(rawNC))
	}

	// Nil ValidatorFunc, RootSourceFunc, and NormalizeValidator behave as unset / no-op without panicking.
	var nilValFunc reference.ValidatorFunc
	if reference.NormalizeValidator(nilValFunc) != nil {
		t.Fatal("NormalizeValidator(ValidatorFunc(nil)) != nil")
	}
	if err := nilValFunc.Validate(context.Background(), reference.ValidationRequest{}); err != nil {
		t.Fatalf("ValidatorFunc(nil).Validate = %v, want nil", err)
	}
	if got := reference.WrapValidator(leaf, nilValFunc); got != leaf {
		t.Fatalf("WrapValidator(leaf, ValidatorFunc(nil)) = %v, want leaf", got)
	}
	plainLeaf := &fakeDecStore{format: object.SHA1, tag: "plain"}
	if got := reference.WrapValidator(plainLeaf, nilValFunc); got != plainLeaf {
		t.Fatalf("WrapValidator(plainLeaf, ValidatorFunc(nil)) = %v, want plainLeaf", got)
	}
	var nilRootFunc reference.RootSourceFunc
	if roots, err := nilRootFunc.Roots(context.Background()); err != nil || len(roots) != 0 {
		t.Fatalf("RootSourceFunc(nil).Roots = (%v, %v), want (nil, nil)", roots, err)
	}
}

type readOnlyRefSource struct {
	format object.Format
	id     reference.StoreID
	refs   []reference.Ref
}

func (s *readOnlyRefSource) Format() object.Format            { return s.format }
func (s *readOnlyRefSource) StoreIdentity() reference.StoreID { return s.id }
func (s *readOnlyRefSource) Lookup(_ context.Context, name reference.Name) (reference.Value, error) {
	for _, r := range s.refs {
		if r.Name == name.String() {
			return r.Value, nil
		}
	}
	return reference.Value{}, reference.ErrNotExist
}
func (s *readOnlyRefSource) Each(_ context.Context, prefix string, visit func(reference.Ref) error) error {
	for _, r := range s.refs {
		if strings.HasPrefix(r.Name, prefix) {
			if err := visit(r); err != nil {
				return err
			}
		}
	}
	return nil
}

type readOnlySourceWrapper struct {
	reference.Source
	raw reference.Source
}

func (w *readOnlySourceWrapper) RawSource() reference.Source { return w.raw }
func (w *readOnlySourceWrapper) UnwrapDecorator() any        { return w.Source }

type readOnlyDecoratorOnly struct {
	reference.Source
}

func (d *readOnlyDecoratorOnly) UnwrapDecorator() any { return d.Source }

type regionOnlyRefSource struct {
	readOnlyRefSource
	regions []reference.StoreRegion
}

func (s *regionOnlyRefSource) StoreRegions() []reference.StoreRegion {
	return slices.Clone(s.regions)
}

func TestReadOnlySourceCapabilities(t *testing.T) {
	t.Parallel()
	if reference.RawSource(nil) != nil {
		t.Fatal("RawSource(nil) != nil")
	}

	idA := reference.StoreIDFrom("readonly-a")
	idB := reference.StoreIDFrom("readonly-b")
	baseA := &readOnlyRefSource{format: object.SHA1, id: idA}
	baseB := &readOnlyRefSource{format: object.SHA1, id: idB}
	wrapA := &readOnlySourceWrapper{Source: baseA, raw: baseA}

	if got := reference.RawSource(wrapA); got != baseA {
		t.Fatalf("RawSource(wrapA) = %v, want baseA", got)
	}
	if !reference.SameUnderlyingStore(baseA, wrapA) {
		t.Fatal("SameUnderlyingStore(baseA, wrapA) = false, want true")
	}
	if reference.SameUnderlyingStore(baseA, baseB) {
		t.Fatal("SameUnderlyingStore(baseA, baseB) = true, want false")
	}
	regions := reference.CollectStoreRegions(wrapA)
	if !slices.Equal(regions, []reference.StoreRegion{{Store: idA}}) {
		t.Fatalf("CollectStoreRegions(wrapA) = %+v, want [{Store:%v}]", regions, idA)
	}

	// RawSource unbinds WrapValidator even when wrapped inside a read-only Source DecoratorUnwrapper!
	stubStore := &fakeDecStore{format: object.SHA1, tag: "ro-unwrap"}
	validated := reference.WrapValidator(stubStore, reference.ValidatorFunc(func(context.Context, reference.ValidationRequest) error {
		return errors.New("rejected")
	}))
	roDec := &readOnlyDecoratorOnly{Source: validated}
	if gotRaw := reference.RawSource(roDec); gotRaw != stubStore {
		t.Fatalf("RawSource(readOnlyDecoratorOnly{WrapValidator}) = %T (%v), want underlying stubStore", gotRaw, gotRaw)
	}

	// ResolveSlotIdentity honors StoreRegion.Prefix on read-only Source implementations!
	regSrc := &regionOnlyRefSource{
		readOnlyRefSource: readOnlyRefSource{format: object.SHA1, id: idA},
		regions:           []reference.StoreRegion{{Store: idA, Prefix: "refs/namespaces/ns1/"}},
	}
	roRegWrap := &readOnlySourceWrapper{Source: regSrc, raw: regSrc}
	slotID := reference.ResolveSlotIdentity(roRegWrap, "refs/heads/main")
	if slotID.Store != idA || slotID.FullName != "refs/namespaces/ns1/refs/heads/main" {
		t.Fatalf("ResolveSlotIdentity(read-only Source with Prefix) = %+v", slotID)
	}

	// RawView unbinds both an outer re-wrapping ValidatorBindable decorator and an inner ValidatorBindable behind StoreDecorator!
	innerRaw := &fakeDecStore{format: object.SHA1, tag: "inner-raw"}
	innerBindable := &rewrapBindableLeaf{raw: innerRaw, cur: &fakeDecStore{format: object.SHA1, tag: "inner-filtered"}}
	outerRewrap := &rewrapBindableDecorator{
		StoreDecorator: reference.StoreDecorator{Base: &reference.StoreDecorator{Base: innerBindable}},
		hasVal:         true,
	}
	if got := reference.RawView(outerRewrap); got != innerRaw || innerBindable.unbindCalls != 1 || outerRewrap.unbindCalls != 1 {
		t.Fatalf("RawView(outerRewrap -> StoreDecorator -> innerBindable) = (%v, innerCalls=%d, outerCalls=%d), want (innerRaw, 1, 1)",
			got, innerBindable.unbindCalls, outerRewrap.unbindCalls)
	}
}

type rewrapBindableLeaf struct {
	raw         reference.Store
	cur         reference.Store
	unbindCalls int
}

func (l *rewrapBindableLeaf) Format() object.Format { return l.cur.Format() }
func (l *rewrapBindableLeaf) Lookup(ctx context.Context, n reference.Name) (reference.Value, error) {
	return l.cur.Lookup(ctx, n)
}
func (l *rewrapBindableLeaf) Each(ctx context.Context, p string, fn func(reference.Ref) error) error {
	return l.cur.Each(ctx, p, fn)
}
func (l *rewrapBindableLeaf) Update(ctx context.Context, b reference.Batch) (reference.BatchResult, error) {
	return l.cur.Update(ctx, b)
}
func (l *rewrapBindableLeaf) WithValidator(v reference.Validator) reference.Store {
	if v == nil {
		l.unbindCalls++
		return l.raw
	}
	return l
}

type rewrapBindableDecorator struct {
	reference.StoreDecorator
	hasVal      bool
	unbindCalls int
}

func (d *rewrapBindableDecorator) WithValidator(v reference.Validator) reference.Store {
	if v == nil {
		d.unbindCalls++
		return &rewrapBindableDecorator{StoreDecorator: d.StoreDecorator, hasVal: false}
	}
	return &rewrapBindableDecorator{StoreDecorator: d.StoreDecorator, hasVal: true}
}

type restrictedRefBase struct {
	fakeDecStore
}

func (*restrictedRefBase) History(context.Context, reference.Name) ([]any, error) { return nil, nil }
func (*restrictedRefBase) HasHistory(context.Context, reference.Name) (bool, error) {
	return false, nil
}
func (*restrictedRefBase) HistoryNames(context.Context) ([]reference.Name, error) { return nil, nil }
func (*restrictedRefBase) AppendHistory(context.Context) error                    { return nil }
func (*restrictedRefBase) SetHistory(context.Context) error                       { return nil }
func (*restrictedRefBase) OverlayBatch(context.Context) error                     { return nil }
func (*restrictedRefBase) PackRefs(context.Context) error                         { return nil }
func (*restrictedRefBase) RawStore() reference.Store                              { return nil }

type restrictedRefDecorator struct {
	base any
	mask reference.CapabilityRestriction
}

func (d restrictedRefDecorator) UnwrapDecorator() any { return d.base }
func (d restrictedRefDecorator) CapabilityRestrictions() reference.CapabilityRestriction {
	return d.mask
}

type validatorReportingRefBase struct {
	fakeDecStore
	v reference.Validator
}

func (b *validatorReportingRefBase) Validator() reference.Validator { return b.v }

func TestReferenceCapabilityRestrictor(t *testing.T) {
	t.Parallel()

	type historyProbe interface {
		History(context.Context, reference.Name) ([]any, error)
	}
	type historyNamesProbe interface {
		HistoryNames(context.Context) ([]reference.Name, error)
	}
	type appendHistoryProbe interface {
		AppendHistory(context.Context) error
	}
	type setHistoryProbe interface {
		SetHistory(context.Context) error
	}
	type overlayBatchProbe interface {
		OverlayBatch(context.Context) error
	}
	type packRefsProbe interface {
		PackRefs(context.Context) error
	}

	if reference.RestrictNone.String() != "none" || reference.RestrictAll.String() != "all" {
		t.Fatalf("unexpected String(): none=%q all=%q", reference.RestrictNone.String(), reference.RestrictAll.String())
	}
	refCombo := reference.RestrictConcrete | reference.RestrictMutations | reference.RestrictRawUnwrap
	if !refCombo.Has(reference.RestrictMutations) || !refCombo.Has(reference.RestrictMutations|reference.RestrictRawUnwrap) || refCombo.Has(reference.RestrictNone) {
		t.Fatalf("unexpected Has behavior on %s", refCombo)
	}
	if got := refCombo.String(); got != "concrete|mutations|raw-unwrap" {
		t.Fatalf("refCombo.String() = %q", got)
	}

	base := &restrictedRefBase{fakeDecStore: fakeDecStore{format: object.SHA1, tag: "ref-tag"}}

	// RestrictConcrete blocks concrete pointer, allows interfaces.
	conc := restrictedRefDecorator{base: base, mask: reference.RestrictConcrete}
	if _, ok := reference.UnwrapAs[*restrictedRefBase](conc); ok {
		t.Fatal("RestrictConcrete must block concrete *restrictedRefBase")
	}
	if _, ok := reference.UnwrapAs[reference.Updater](conc); !ok {
		t.Fatal("RestrictConcrete alone must allow Updater")
	}

	// RestrictMutations blocks Update, AppendHistory, SetHistory, OverlayBatch, PackRefs; allows Lookup, Each, and custom tags.
	mut := restrictedRefDecorator{base: base, mask: reference.RestrictMutations}
	if _, ok := reference.UnwrapAs[*restrictedRefBase](mut); ok {
		t.Fatal("RestrictMutations must also block concrete backing type")
	}
	if _, ok := reference.UnwrapAs[reference.Updater](mut); ok {
		t.Fatal("RestrictMutations must block Updater")
	}
	if _, ok := reference.UnwrapAs[appendHistoryProbe](mut); ok {
		t.Fatal("RestrictMutations must block AppendHistory")
	}
	if _, ok := reference.UnwrapAs[setHistoryProbe](mut); ok {
		t.Fatal("RestrictMutations must block SetHistory")
	}
	if _, ok := reference.UnwrapAs[overlayBatchProbe](mut); ok {
		t.Fatal("RestrictMutations must block OverlayBatch")
	}
	if _, ok := reference.UnwrapAs[packRefsProbe](mut); ok {
		t.Fatal("RestrictMutations must block PackRefs")
	}
	if _, ok := reference.UnwrapAs[reference.Reader](mut); !ok {
		t.Fatal("RestrictMutations must allow Reader")
	}
	if tag, ok := reference.UnwrapAs[fakeTagCap](mut); !ok || tag.Tag() != "ref-tag" {
		t.Fatalf("RestrictMutations must allow custom tag, got (%v, %v)", tag, ok)
	}

	// RestrictReads blocks Lookup, Each, History, HistoryNames; allows Formatter and custom tags.
	rd := restrictedRefDecorator{base: base, mask: reference.RestrictReads}
	if _, ok := reference.UnwrapAs[reference.Reader](rd); ok {
		t.Fatal("RestrictReads must block Reader")
	}
	if _, ok := reference.UnwrapAs[reference.Scanner](rd); ok {
		t.Fatal("RestrictReads must block Scanner")
	}
	if _, ok := reference.UnwrapAs[historyProbe](rd); ok {
		t.Fatal("RestrictReads must block History")
	}
	if _, ok := reference.UnwrapAs[historyNamesProbe](rd); ok {
		t.Fatal("RestrictReads must block HistoryNames")
	}
	if _, ok := reference.UnwrapAs[reference.Formatter](rd); !ok {
		t.Fatal("RestrictReads must allow Formatter")
	}

	// RestrictLookupAndHistory blocks Lookup and History while allowing Scanner and HistoryNames.
	lh := restrictedRefDecorator{base: base, mask: reference.RestrictLookupAndHistory}
	if _, ok := reference.UnwrapAs[reference.Reader](lh); ok {
		t.Fatal("RestrictLookupAndHistory must block Reader/Lookup")
	}
	if _, ok := reference.UnwrapAs[historyProbe](lh); ok {
		t.Fatal("RestrictLookupAndHistory must block History")
	}
	if _, ok := reference.UnwrapAs[reference.Scanner](lh); !ok {
		t.Fatal("RestrictLookupAndHistory must allow Scanner/Each")
	}
	if _, ok := reference.UnwrapAs[historyNamesProbe](lh); !ok {
		t.Fatal("RestrictLookupAndHistory must allow HistoryNames")
	}

	// RestrictRawUnwrap blocks RawViewProvider, prevents RawView from unbinding, and stops ValidatorOf.
	rawGuard := restrictedRefDecorator{base: base, mask: reference.RestrictRawUnwrap}
	if _, ok := reference.UnwrapAs[reference.RawViewProvider](rawGuard); ok {
		t.Fatal("RestrictRawUnwrap must block RawViewProvider")
	}
	if _, ok := reference.UnwrapAs[reference.Scanner](rawGuard); !ok {
		t.Fatal("RestrictRawUnwrap must allow Scanner")
	}
	valBase := &validatorReportingRefBase{
		fakeDecStore: fakeDecStore{format: object.SHA1},
		v:            reference.ValidatorFunc(func(context.Context, reference.ValidationRequest) error { return nil }),
	}
	if reference.ValidatorOf(restrictedRefDecorator{base: valBase, mask: reference.RestrictRawUnwrap}) != nil {
		t.Fatal("ValidatorOf must stop at RestrictRawUnwrap")
	}
	if reference.ValidatorOf(restrictedRefDecorator{base: valBase, mask: reference.RestrictAll}) != nil {
		t.Fatal("ValidatorOf must stop at RestrictAll")
	}
	if reference.ValidatorOf(restrictedRefDecorator{base: valBase, mask: reference.RestrictMutations}) == nil {
		t.Fatal("ValidatorOf must unwrap across RestrictMutations")
	}

	rawLeaf := &fakeDecStore{format: object.SHA1, tag: "inner-raw"}
	bindableLeaf := &rewrapBindableLeaf{raw: rawLeaf, cur: &fakeDecStore{format: object.SHA1, tag: "bound"}}
	blockedStore := &rawUnwrapBlockedStore{
		StoreDecorator: reference.StoreDecorator{Base: bindableLeaf},
	}
	if got := reference.RawView(blockedStore); got != blockedStore || bindableLeaf.unbindCalls != 0 {
		t.Fatalf("RawView across RestrictRawUnwrap = (%v, calls=%d), want (blockedStore, 0)", got, bindableLeaf.unbindCalls)
	}

	// RestrictAll blocks everything including Formatter and custom tags.
	all := restrictedRefDecorator{base: base, mask: reference.RestrictAll}
	if _, ok := reference.UnwrapAs[reference.Formatter](all); ok {
		t.Fatal("RestrictAll must block Formatter")
	}
	if _, ok := reference.UnwrapAs[fakeTagCap](all); ok {
		t.Fatal("RestrictAll must block custom tag")
	}
}

type rawUnwrapBlockedStore struct {
	reference.StoreDecorator
}

func (*rawUnwrapBlockedStore) CapabilityRestrictions() reference.CapabilityRestriction {
	return reference.RestrictRawUnwrap
}
