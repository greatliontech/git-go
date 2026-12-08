package reference_test

import (
	"context"
	"errors"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"testing"
)

func TestValueExpectationDecoratorAndErrorMethods(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	c1 := mustID(t, object.SHA1, '1')
	c2 := mustID(t, object.SHA1, '2')
	head := reference.MustNewName("HEAD")
	main := reference.MustNewName("refs/heads/main")

	var zeroVal reference.Value
	if !zeroVal.IsZero() || zeroVal.String() != "<unset>" {
		t.Fatalf("zero Value = (%v, %q), want IsZero && <unset>", zeroVal.IsZero(), zeroVal.String())
	}
	dirVal := reference.MustDirect(c1)
	if dirVal.IsZero() || dirVal.String() != c1.String() {
		t.Fatalf("direct Value.String = %q, want %q", dirVal.String(), c1.String())
	}
	peeledVal, err := reference.NewDirectPeeled(c1, c2)
	if err != nil {
		t.Fatalf("NewDirectPeeled: %v", err)
	}
	if pid, ok := peeledVal.PeeledID(); !ok || pid != c2 {
		t.Fatalf("PeeledID = (%v, %v), want (%v, true)", pid, ok, c2)
	}
	symVal := reference.MustSymbolic(main)
	if symVal.IsZero() || symVal.String() != "ref: refs/heads/main" {
		t.Fatalf("symbolic Value.String = %q", symVal.String())
	}

	if reference.ExpectAny().String() != "<any>" ||
		reference.ExpectNoRef().String() != "<absent>" ||
		reference.ExpectID(c1).String() != c1.String() ||
		reference.ExpectTarget(main).String() != "ref: refs/heads/main" {
		t.Fatalf("Expectation.String mismatch")
	}

	// StoreDecorator, UnwrapAs, ValidatorFunc, ValidatorOf, and ResolveWithOptions.
	vCalls := 0
	vf := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		vCalls++
		if req.OriginalName.String() == "DENY_HEAD" {
			return &reference.InvalidNameError{Name: req.OriginalName.String(), Reason: "denied"}
		}
		return nil
	})
	base := &fakeDecStore{
		format: object.SHA1,
		refs: map[string]reference.Value{
			"HEAD":            symVal,
			"refs/heads/main": dirVal,
		},
		v:   vf,
		tag: "leaf-tag",
	}
	dec := &reference.StoreDecorator{Base: base}
	if dec.Format() != object.SHA1 {
		t.Fatalf("StoreDecorator.Format = %v", dec.Format())
	}
	if gotVal, lErr := dec.Lookup(ctx, head); lErr != nil || gotVal != symVal {
		t.Fatalf("StoreDecorator.Lookup = (%v, %v)", gotVal, lErr)
	}
	seen := 0
	if eErr := dec.Each(ctx, "refs/", func(reference.Ref) error { seen++; return nil }); eErr != nil || seen != 1 {
		t.Fatalf("StoreDecorator.Each = (%d, %v)", seen, eErr)
	}
	if bRes, uErr := dec.Update(ctx, reference.Batch{}); uErr != nil || bRes.Profile != "fake" {
		t.Fatalf("StoreDecorator.Update = (%+v, %v)", bRes, uErr)
	}
	if tc, ok := reference.UnwrapAs[fakeTagCap](dec); !ok || tc.Tag() != "leaf-tag" {
		t.Fatalf("UnwrapAs through StoreDecorator failed: ok=%v", ok)
	}
	if gotV := reference.ValidatorOf(dec); gotV == nil {
		t.Fatalf("ValidatorOf(StoreDecorator) returned nil")
	}
	res, rErr := reference.ResolveWithOptions(ctx, dec, head, reference.ResolveOptions{Validator: vf})
	if rErr != nil || res.ID != c1 || vCalls == 0 {
		t.Fatalf("ResolveWithOptions(Validator) = (%+v, %v), vCalls=%d", res, rErr, vCalls)
	}
	if _, dErr := reference.ResolveWithOptions(ctx, dec, reference.RawName("DENY_HEAD"), reference.ResolveOptions{Validator: vf}); !errors.Is(dErr, reference.ErrInvalidName) {
		t.Fatalf("ResolveWithOptions denied name = %v, want ErrInvalidName", dErr)
	}
	vCallsBeforeDisable := vCalls
	if _, disErr := reference.ResolveWithOptions(ctx, dec, reference.RawName("DENY_HEAD"), reference.ResolveOptions{Validator: reference.AllowAllValidator()}); !errors.Is(disErr, reference.ErrNotExist) || vCalls != vCallsBeforeDisable {
		t.Fatalf("ResolveWithOptions(AllowAllValidator) = %v, vCalls=%d (before %d), want ErrNotExist without invoking validator", disErr, vCalls, vCallsBeforeDisable)
	}

	// Error.Error(), Error.Is() (matching and non-matching), and Error.Unwrap().
	sentinel := errors.New("io cause")
	errCases := []struct {
		err     error
		kind    error
		hasWrap bool
	}{
		{&reference.InvalidNameError{Name: "bad", Reason: "dot"}, reference.ErrInvalidName, false},
		{&reference.UnresolvableError{Start: head, IsCycle: true}, reference.ErrUnresolvable, false},
		{&reference.UnresolvableError{Start: head, HopLimit: 5}, reference.ErrUnresolvable, false},
		{&reference.NotExistError{Name: main}, reference.ErrNotExist, false},
		{&reference.AlreadyExistsError{Name: main, Found: dirVal}, reference.ErrAlreadyExists, false},
		{&reference.WrongOldValueError{Name: main, Expected: reference.ExpectID(c1), Found: reference.MustDirect(c2)}, reference.ErrWrongOldValue, false},
		{&reference.InvalidNewValueError{Name: main, Reason: "not commit"}, reference.ErrInvalidNewValue, false},
		{&reference.ExpectedSymbolicError{Name: head, Expected: main, Found: dirVal}, reference.ErrExpectedSymbolic, false},
		{&reference.DuplicateUpdateError{Target: main, FirstIndex: 0, SecondIndex: 1}, reference.ErrDuplicateUpdate, false},
		{&reference.NameConflictError{Name: main, Conflicting: reference.MustNewName("refs/heads/main/sub")}, reference.ErrNameConflict, false},
		{&reference.CaseConflictError{Name: main, Conflicting: reference.MustNewName("refs/heads/Main")}, reference.ErrCaseConflict, false},
		{&reference.LockHeldError{Resource: "HEAD.lock", Name: head, Cause: sentinel}, reference.ErrLockHeld, true},
		{&reference.BatchOutcomeUnknownError{Cause: sentinel}, reference.ErrOutcomeUnknown, true},
		{&reference.MigrationRefusedError{Reason: "same store"}, reference.ErrMigrationRefused, false},
		{&reference.HookRefusedError{Phase: reference.PhasePrepared, Reason: "denied", Cause: sentinel}, reference.ErrHookRefused, true},
	}
	for _, tc := range errCases {
		if tc.err.Error() == "" {
			t.Fatalf("%T.Error() returned empty string", tc.err)
		}
		if !errors.Is(tc.err, tc.kind) {
			t.Fatalf("errors.Is(%T, %v) = false, want true", tc.err, tc.kind)
		}
		if errors.Is(tc.err, reference.ErrorKind("other-kind")) {
			t.Fatalf("errors.Is(%T, other-kind) = true, want false", tc.err)
		}
		if tc.hasWrap && !errors.Is(tc.err, sentinel) {
			t.Fatalf("errors.Is(%T, cause) = false, want Unwrap to expose sentinel", tc.err)
		}
	}
}
