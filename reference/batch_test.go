package reference_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"pgregory.net/rapid"
)

func TestExpectationNewStateCloneAndApply(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := mustID(t, object.SHA1, '1')
	c2 := mustID(t, object.SHA1, '2')
	mainRef := reference.MustNewName("refs/heads/main")
	headRef := reference.MustNewName("HEAD")

	// Expectation constructors, Kind, ID, Target, String, and ExpectValue.
	if e := reference.ExpectAny(); e.Kind() != reference.ExpectAnything || e.String() != "<any>" || e.ID().IsSet() || !e.Target().IsZero() {
		t.Fatalf("ExpectAny = %+v (%q)", e, e.String())
	}
	if e := reference.ExpectNoRef(); e.Kind() != reference.ExpectAbsent || e.String() != "<absent>" {
		t.Fatalf("ExpectNoRef = %+v (%q)", e, e.String())
	}
	if e := reference.ExpectID(c1); e.Kind() != reference.ExpectDirect || e.ID() != c1 || e.String() != c1.String() {
		t.Fatalf("ExpectID = %+v (%q)", e, e.String())
	}
	if e := reference.ExpectTarget(mainRef); e.Kind() != reference.ExpectSymbolic || e.Target() != mainRef || e.String() != "ref: refs/heads/main" {
		t.Fatalf("ExpectTarget = %+v (%q)", e, e.String())
	}
	if e := reference.ExpectValue(reference.MustDirect(c1)); e != reference.ExpectID(c1) {
		t.Fatalf("ExpectValue(Direct) = %+v, want ExpectID", e)
	}
	if e := reference.ExpectValue(reference.MustSymbolic(mainRef)); e != reference.ExpectTarget(mainRef) {
		t.Fatalf("ExpectValue(Symbolic) = %+v, want ExpectTarget", e)
	}
	if e := reference.ExpectValue(reference.Value{}); e.Kind() != reference.ExpectDirect || e.ID().IsSet() {
		t.Fatalf("ExpectValue(zero) = %+v, want unset ExpectDirect", e)
	}

	// NewState constructors.
	var unset reference.NewState
	if unset.Kind() != reference.UpdateUnset || !unset.Value().IsZero() {
		t.Fatalf("zero NewState = %+v", unset)
	}
	if s := reference.SetDirect(c1); s.Kind() != reference.UpdateSet || !s.Value().IsDirect() || s.Value().TargetID() != c1 {
		t.Fatalf("SetDirect = %+v", s)
	}
	if s := reference.SetSymbolic(mainRef); s.Kind() != reference.UpdateSet || !s.Value().IsSymbolic() || s.Value().Target() != mainRef {
		t.Fatalf("SetSymbolic = %+v", s)
	}
	if s := reference.SetValue(reference.MustDirect(c2)); s.Kind() != reference.UpdateSet || s.Value().TargetID() != c2 {
		t.Fatalf("SetValue = %+v", s)
	}
	if s := reference.Delete(); s.Kind() != reference.UpdateDelete || !s.Value().IsZero() {
		t.Fatalf("Delete = %+v", s)
	}
	if s := reference.Unchanged(); s.Kind() != reference.UpdateUnchanged || !s.Value().IsZero() {
		t.Fatalf("Unchanged = %+v", s)
	}

	// Clone helpers.
	u := reference.Update{Name: headRef, Old: reference.ExpectNoRef(), New: reference.SetSymbolic(mainRef), NoDeref: true}
	if cu := reference.CloneUpdate(u); cu != u {
		t.Fatalf("CloneUpdate = %+v, want %+v", cu, u)
	}
	if cup := reference.CloneUpdatePtr(u); cup == nil || *cup != u {
		t.Fatalf("CloneUpdatePtr = %+v", cup)
	}

	// Apply delegates non-partial batch to Updater.
	store := nonComparableValueStore{
		format: object.SHA1,
		refs:   map[string]reference.Value{},
	}
	if err := reference.Apply(ctx, store, reference.Update{Name: mainRef, New: reference.SetDirect(c1)}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if got := store.refs[mainRef.String()]; got.TargetID() != c1 {
		t.Fatalf("Apply stored %v, want %s", got, c1)
	}
}

func TestExpectationValidationAndEffectiveSnapshotEntry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := mustID(t, object.SHA1, '1')
	c2 := mustID(t, object.SHA1, '2')
	sha256ID := mustID(t, object.SHA256, 'a')
	mainRef := reference.MustNewName("refs/heads/main")
	devRef := reference.MustNewName("refs/heads/dev")
	headRef := reference.MustNewName("HEAD")

	// ValidateExpectationSyntax: non-symbolic, wire-invalid symbolic, validator-invalid symbolic.
	if err := reference.ValidateExpectationSyntax(ctx, headRef, reference.ExpectAny(), nil); err != nil {
		t.Fatalf("ValidateExpectationSyntax(ExpectAny) = %v", err)
	}
	if err := reference.ValidateExpectationSyntax(ctx, headRef, reference.ExpectTarget(reference.RawName("bad\nwire")), nil); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("ValidateExpectationSyntax(wire-invalid) = %v, want ErrInvalidName", err)
	}
	onlyRefsV := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.Op == reference.ValidateOpLookup && req.OriginalName.String() == "FOO" {
			return &reference.InvalidNameError{Name: req.OriginalName.String(), Reason: "outside refs/"}
		}
		if req.Op == reference.ValidateOpStoredTarget && req.StoredTarget == "FOO" {
			return &reference.InvalidNameError{Name: req.StoredTarget, Reason: "outside refs/"}
		}
		return nil
	})
	if err := reference.ValidateExpectationSyntax(ctx, headRef, reference.ExpectTarget(reference.RawName("FOO")), onlyRefsV); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("ValidateExpectationSyntax(FOO) = %v, want ErrInvalidName", err)
	}

	// ValidateExpectationDirectID.
	if err := reference.ValidateExpectationDirectID(object.SHA1, mainRef, reference.ExpectNoRef()); err != nil {
		t.Fatalf("ValidateExpectationDirectID(ExpectNoRef) = %v", err)
	}
	if err := reference.ValidateExpectationDirectID(object.SHA1, mainRef, reference.ExpectID(c1)); err != nil {
		t.Fatalf("ValidateExpectationDirectID(valid) = %v", err)
	}
	for _, badExp := range []reference.Expectation{
		reference.ExpectID(object.ID{}),
		reference.ExpectID(reference.NullID(object.SHA1)),
		reference.ExpectID(sha256ID),
	} {
		if err := reference.ValidateExpectationDirectID(object.SHA1, mainRef, badExp); !errors.Is(err, reference.ErrInvalidNewValue) {
			t.Fatalf("ValidateExpectationDirectID(%v) = %v, want ErrInvalidNewValue", badExp, err)
		}
	}

	// CheckExpectation matrix.
	uMeta := reference.Update{Name: mainRef, New: reference.SetDirect(c2)}
	directSnap := reference.SnapshotEntry{Value: reference.MustDirect(c1)}
	symSnap := reference.SnapshotEntry{Value: reference.MustSymbolic(mainRef)}
	brokenSnap := reference.SnapshotEntry{Broken: true, BrokenDetail: "bad payload", Value: reference.MustDirect(c1)}

	if err := reference.CheckExpectation(mainRef, reference.ExpectNoRef(), directSnap, true, object.SHA1, &uMeta, 3); !errors.Is(err, reference.ErrAlreadyExists) {
		t.Fatalf("CheckExpectation(ExpectNoRef, exists) = %v, want ErrAlreadyExists", err)
	}
	var ae *reference.AlreadyExistsError
	if err := reference.CheckExpectation(mainRef, reference.ExpectNoRef(), brokenSnap, true, object.SHA1, &uMeta, 3); !errors.As(err, &ae) || !ae.Found.IsZero() || ae.Index != 3 {
		t.Fatalf("CheckExpectation(ExpectNoRef, broken) = %v (%+v), want zero Found and Index=3", err, ae)
	}
	if err := reference.CheckExpectation(mainRef, reference.ExpectID(c1), reference.SnapshotEntry{}, false, object.SHA1, &uMeta, 1); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("CheckExpectation(ExpectID, absent) = %v, want ErrNotExist", err)
	}
	if err := reference.CheckExpectation(mainRef, reference.ExpectID(c1), brokenSnap, true, object.SHA1, &uMeta, 1); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("CheckExpectation(ExpectID, broken) = %v, want ErrCorrupt", err)
	}
	if err := reference.CheckExpectation(mainRef, reference.ExpectID(c2), directSnap, true, object.SHA1, &uMeta, 1); !errors.Is(err, reference.ErrWrongOldValue) {
		t.Fatalf("CheckExpectation(ExpectID mismatch) = %v, want ErrWrongOldValue", err)
	}
	if err := reference.CheckExpectation(mainRef, reference.ExpectTarget(devRef), directSnap, true, object.SHA1, &uMeta, 1); !errors.Is(err, reference.ErrExpectedSymbolic) {
		t.Fatalf("CheckExpectation(ExpectTarget on direct) = %v, want ErrExpectedSymbolic", err)
	}
	if err := reference.CheckExpectation(headRef, reference.ExpectTarget(devRef), symSnap, true, object.SHA1, &uMeta, 1); !errors.Is(err, reference.ErrWrongOldValue) {
		t.Fatalf("CheckExpectation(ExpectTarget mismatch) = %v, want ErrWrongOldValue", err)
	}
	if err := reference.CheckExpectation(headRef, reference.ExpectTarget(mainRef), symSnap, true, object.SHA1, nil, 0); err != nil {
		t.Fatalf("CheckExpectation(ExpectTarget match) = %v, want nil", err)
	}

	// EffectiveSnapshotEntry scrubs broken entries and projects out-of-domain symbolic targets as Broken.
	projBroken, err := reference.EffectiveSnapshotEntry(ctx, "refs/heads/main", brokenSnap, onlyRefsV)
	if err != nil || !projBroken.Broken || !projBroken.Value.IsZero() {
		t.Fatalf("EffectiveSnapshotEntry(broken) = (%+v, %v), want Broken with zero Value", projBroken, err)
	}
	outSym := reference.SnapshotEntry{Value: reference.MustSymbolic(reference.RawName("FOO")), ExcludedFromEach: true}
	projSym, err := reference.EffectiveSnapshotEntry(ctx, "HEAD", outSym, onlyRefsV)
	if err != nil || !projSym.Broken || !projSym.ExcludedFromEach || !projSym.Value.IsZero() || string(projSym.RawBytes) != "FOO" {
		t.Fatalf("EffectiveSnapshotEntry(out-of-domain symref) = (%+v, %v)", projSym, err)
	}

	// CheckEffectiveStoredRefDomain and InspectEffectiveStoreRef project raw stored refs cleanly.
	if err := reference.CheckEffectiveStoredRefDomain(ctx, onlyRefsV, mainRef, reference.MustDirect(c1)); err != nil {
		t.Fatalf("CheckEffectiveStoredRefDomain(valid direct) = %v, want nil", err)
	}
	if err := reference.CheckEffectiveStoredRefDomain(ctx, onlyRefsV, reference.MustNewName("FOO"), reference.MustDirect(c1)); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("CheckEffectiveStoredRefDomain(out-of-domain name) = %v, want ErrCorrupt", err)
	}
	if err := reference.CheckEffectiveStoredRefDomain(ctx, onlyRefsV, mainRef, reference.MustSymbolic(reference.MustNewName("FOO"))); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("CheckEffectiveStoredRefDomain(out-of-domain sym target) = %v, want ErrCorrupt", err)
	}
	rawMap := mapReader{
		"refs/heads/main": reference.MustDirect(c1),
		"refs/heads/sym":  reference.MustSymbolic(reference.MustNewName("FOO")),
		"FOO":             reference.MustDirect(c1),
	}
	if _, exists, err := reference.InspectEffectiveStoreRef(ctx, rawMap, onlyRefsV, devRef); err != nil || exists {
		t.Fatalf("InspectEffectiveStoreRef(absent) = (%v, %v), want (false, nil)", exists, err)
	}
	effSym, exists, err := reference.InspectEffectiveStoreRef(ctx, rawMap, onlyRefsV, reference.MustNewName("refs/heads/sym"))
	if err != nil || !exists || !effSym.Broken || !effSym.Value.IsZero() {
		t.Fatalf("InspectEffectiveStoreRef(out-of-domain sym) = (%+v, %v, %v)", effSym, exists, err)
	}
	effBadName, exists, err := reference.InspectEffectiveStoreRef(ctx, rawMap, onlyRefsV, reference.MustNewName("FOO"))
	if err != nil || !exists || !effBadName.Broken || !effBadName.Value.IsZero() {
		t.Fatalf("InspectEffectiveStoreRef(out-of-domain name) = (%+v, %v, %v)", effBadName, exists, err)
	}
}

func TestCheckExpectationProperties(t *testing.T) {
	t.Parallel()
	c1 := mustID(t, object.SHA1, '1')
	c2 := mustID(t, object.SHA1, '2')
	nA := reference.MustNewName("refs/heads/a")
	nB := reference.MustNewName("refs/heads/b")

	rapid.Check(t, func(rt *rapid.T) {
		exists := rapid.Bool().Draw(rt, "exists")
		broken := exists && rapid.Bool().Draw(rt, "broken")
		var cur reference.SnapshotEntry
		if exists {
			if broken {
				cur = reference.SnapshotEntry{Broken: true, BrokenDetail: "corrupt"}
			} else if rapid.Bool().Draw(rt, "isDirect") {
				id := c1
				if rapid.Bool().Draw(rt, "altID") {
					id = c2
				}
				cur = reference.SnapshotEntry{Value: reference.MustDirect(id)}
			} else {
				tgt := nA
				if rapid.Bool().Draw(rt, "altTarget") {
					tgt = nB
				}
				cur = reference.SnapshotEntry{Value: reference.MustSymbolic(tgt)}
			}
		}

		// ExpectAny always succeeds regardless of current state.
		if err := reference.CheckExpectation(nA, reference.ExpectAny(), cur, exists, object.SHA1, nil, 0); err != nil {
			rt.Fatalf("CheckExpectation(ExpectAny) = %v, want nil", err)
		}

		// ExpectNoRef succeeds iff !exists.
		errNoRef := reference.CheckExpectation(nA, reference.ExpectNoRef(), cur, exists, object.SHA1, nil, 0)
		if (errNoRef == nil) != !exists {
			rt.Fatalf("CheckExpectation(ExpectNoRef, exists=%v) = %v", exists, errNoRef)
		}

		// ExpectValue(cur.Value) succeeds iff exists && !broken.
		if exists && !broken {
			if err := reference.CheckExpectation(nA, reference.ExpectValue(cur.Value), cur, true, object.SHA1, nil, 0); err != nil {
				rt.Fatalf("CheckExpectation(ExpectValue(cur)) = %v, want nil", err)
			}
		}
	})
}
