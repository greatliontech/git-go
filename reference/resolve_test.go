package reference_test

import (
	"context"
	"errors"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"strings"
	"testing"
)

func TestResolveChainsCyclesAndPrecedence(t *testing.T) {
	t.Parallel()

	c1 := mustID(t, object.SHA1, '1')
	// 6-hop chain (> Git's historical 4-hop cap) resolves cleanly via visited set.
	r := mapReader{
		"HEAD":                reference.MustSymbolic(reference.MustNewName("refs/heads/h1")),
		"refs/heads/h1":       reference.MustSymbolic(reference.MustNewName("refs/heads/h2")),
		"refs/heads/h2":       reference.MustSymbolic(reference.MustNewName("refs/heads/h3")),
		"refs/heads/h3":       reference.MustSymbolic(reference.MustNewName("refs/heads/h4")),
		"refs/heads/h4":       reference.MustSymbolic(reference.MustNewName("refs/heads/h5")),
		"refs/heads/h5":       reference.MustSymbolic(reference.MustNewName("refs/heads/main")),
		"refs/heads/main":     reference.MustDirect(c1),
		"refs/heads/loop1":    reference.MustSymbolic(reference.MustNewName("refs/heads/loop2")),
		"refs/heads/loop2":    reference.MustSymbolic(reference.MustNewName("refs/heads/loop1")),
		"refs/heads/dangling": reference.MustSymbolic(reference.MustNewName("refs/heads/unborn")),
	}

	res, err := reference.Resolve(context.Background(), r, reference.MustNewName("HEAD"))
	if err != nil || res.Unborn || res.ID != c1 || res.Name.String() != "refs/heads/main" || len(res.Chain) != 7 {
		t.Fatalf("Resolve 6-hop chain = (%+v, %v)", res, err)
	}

	// Optional hop limit triggers ErrUnresolvable.
	if _, err := reference.ResolveWithOptions(context.Background(), r, reference.MustNewName("HEAD"), reference.ResolveOptions{MaxSymrefDepth: 4}); !errors.Is(err, reference.ErrUnresolvable) {
		t.Fatalf("ResolveWithOptions with hop limit 4 = %v, want ErrUnresolvable", err)
	}

	// Cycle triggers ErrCycle / ErrUnresolvable.
	if _, err := reference.Resolve(context.Background(), r, reference.MustNewName("refs/heads/loop1")); !errors.Is(err, reference.ErrCycle) {
		t.Fatalf("Resolve cycle = %v, want ErrCycle", err)
	}

	// Dangling symbolic chain yields Unborn=true at terminal target name.
	unborn, err := reference.Resolve(context.Background(), r, reference.MustNewName("refs/heads/dangling"))
	if err != nil || !unborn.Unborn || unborn.Name.String() != "refs/heads/unborn" {
		t.Fatalf("Resolve dangling = (%+v, %v)", unborn, err)
	}

	// Missing starting reference fails with ErrNotExist.
	if _, err := reference.Resolve(context.Background(), r, reference.MustNewName("refs/heads/missing")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("Resolve missing = %v, want ErrNotExist", err)
	}

	// REQ-reference-invalid-first: invalid options and invalid names beat already-cancelled context.
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if defOpts := reference.DefaultResolveOptions(); defOpts != (reference.ResolveOptions{}) {
		t.Fatalf("DefaultResolveOptions() = %+v, want zero ResolveOptions", defOpts)
	}
	if _, err := reference.Resolve(cancelledCtx, r, reference.RawName("bad\nname")); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("Resolve wire-invalid name with cancelled ctx = %v, want ErrInvalidName", err)
	}
	noSpacesV := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if strings.Contains(req.OriginalName.String(), " ") {
			return &reference.InvalidNameError{Name: req.OriginalName.String(), Reason: "space"}
		}
		return nil
	})
	if _, err := reference.ResolveWithOptions(cancelledCtx, r, reference.RawName("bad name"), reference.ResolveOptions{Validator: noSpacesV}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("ResolveWithOptions validator-invalid name with cancelled ctx = %v, want ErrInvalidName", err)
	}
	if _, err := reference.ResolveWithOptions(cancelledCtx, r, reference.RawName("bad name"), reference.ResolveOptions{Validator: reference.AllowAllValidator()}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ResolveWithOptions(AllowAllValidator) on cancelled ctx = %v, want context.Canceled", err)
	}
	if _, err := reference.Resolve(cancelledCtx, r, reference.MustNewName("HEAD")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Resolve valid name with cancelled ctx = %v, want context.Canceled", err)
	}
}

func TestExcludeValidatorAndOperationalValidatorErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	headRef := reference.MustNewName("HEAD")
	mainRef := reference.MustNewName("refs/heads/main")
	privRef := reference.MustNewName("refs/worktree/private")
	c1 := mustID(t, object.SHA1, '1')
	isPrivate := func(n reference.Name) bool {
		return n.String() == "HEAD" || strings.HasPrefix(n.String(), "refs/worktree/")
	}

	// Nil predicate returns base unchanged; nil base enforces wire framing plus exclusion.
	base := &profileNoDerefValidator{
		scan: func(raw string) bool { return strings.HasPrefix(raw, "refs/") || raw == "HEAD" },
		meta: func(raw string) bool { return raw == "config" },
	}
	if got := reference.NewExcludeValidator(base, nil); got != base {
		t.Fatalf("NewExcludeValidator(base, nil) did not return base")
	}
	evNilBase := reference.NewExcludeValidator(nil, isPrivate)
	if pr, ok := evNilBase.(reference.ValidationProfileReporter); !ok || pr.ProfileName() != "" {
		t.Fatalf("nil-base ExcludeValidator ProfileName = (%v, %v), want empty string", pr, ok)
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpLookup, privRef, evNilBase); err != nil {
		t.Fatalf("ExcludeValidator Lookup(privRef) = %v, want nil", err)
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpUpdateOperand, privRef, evNilBase); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("ExcludeValidator UpdateOperand(privRef) = %v, want ErrInvalidName", err)
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, headRef, evNilBase); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("ExcludeValidator History(HEAD) = %v, want ErrInvalidName", err)
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpLookup, reference.RawName("foo"), evNilBase); err != nil {
		t.Fatalf("ExcludeValidator nil-base Lookup(foo) = %v, want nil under wire-only framing", err)
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpLookup, reference.RawName("bad\nwire"), evNilBase); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("ExcludeValidator nil-base Lookup(bad\\nwire) = %v, want ErrInvalidName", err)
	}

	// ExcludeValidator preserves ProfileName, CompareResolvedOnNoDeref, EnumerationFilter, MetadataClassifier,
	// and symbolic New.Value().Target() admission while rejecting dereferenced excluded targets on ValidateOpUpdateTarget.
	wtEv := reference.NewExcludeValidator(base, func(n reference.Name) bool { return !isPrivate(n) })
	if pr, ok := wtEv.(reference.ValidationProfileReporter); !ok || pr.ProfileName() != "custom-profile" {
		t.Fatalf("ProfileName lost on ExcludeValidator: %T %v", wtEv, ok)
	}
	if nr, ok := wtEv.(reference.NoDerefResolvedExpectationer); !ok || !nr.CompareResolvedOnNoDeref() {
		t.Fatalf("CompareResolvedOnNoDeref lost on ExcludeValidator")
	}
	if !reference.IncludeInScan(wtEv, "refs/heads/main") || reference.IncludeInScan(wtEv, "FOO") {
		t.Fatalf("EnumerationFilter lost on ExcludeValidator")
	}
	if !reference.IsNonReferenceMetadata(wtEv, "config") || reference.IsNonReferenceMetadata(wtEv, "HEAD") {
		t.Fatalf("MetadataClassifier lost on ExcludeValidator")
	}
	snap := map[string]reference.SnapshotEntry{
		"HEAD": {Value: reference.MustSymbolic(mainRef)},
	}
	// NoDeref update of HEAD to Symbolic(refs/heads/main) succeeds on worktree validator.
	if err := wtEv.Validate(ctx, reference.ValidationRequest{
		Op:           reference.ValidateOpUpdateOperand,
		OriginalName: headRef,
		NoDeref:      true,
		New:          reference.SetSymbolic(mainRef),
	}); err != nil {
		t.Fatalf("wtEv Validate NoDeref HEAD -> Symbolic(main) = %v, want nil", err)
	}
	// Dereferenced target refs/heads/main is rejected with ErrInvalidName on worktree validator.
	if err := wtEv.Validate(ctx, reference.ValidationRequest{
		Op:           reference.ValidateOpUpdateTarget,
		OriginalName: headRef,
		TargetName:   mainRef,
		New:          reference.SetDirect(c1),
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("wtEv Validate dereferenced HEAD -> excluded main = %v, want ErrInvalidName", err)
	}

	// Operational errors from ValidateOpStoredTarget propagate unchanged
	// without fabricating InvalidNameError or CorruptError.
	opBoom := errors.New("validator backend unavailable")
	faulty := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.Op == reference.ValidateOpStoredTarget || req.Op == reference.ValidateOpUpdateOperand {
			return opBoom
		}
		return nil
	})
	if err := reference.ValidateExpectationSyntax(ctx, headRef, reference.ExpectTarget(mainRef), faulty); !errors.Is(err, opBoom) || errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("ValidateExpectationSyntax operational err = %v, want %v without ErrInvalidName", err, opBoom)
	}
	if err := reference.ValidateStoredSymbolicTarget(ctx, headRef, mainRef.String(), faulty); !errors.Is(err, opBoom) || errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("ValidateStoredSymbolicTarget operational err = %v, want %v without ErrCorrupt", err, opBoom)
	}
	if _, err := reference.EffectiveSnapshotEntry(ctx, "HEAD", snap["HEAD"], faulty); !errors.Is(err, opBoom) || errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("EffectiveSnapshotEntry operational err = %v, want %v without ErrCorrupt", err, opBoom)
	}

	// Nil ValidatorFunc normalizes to wire-framing admission in NewExcludeValidator,
	// ResolveWithOptions, and ValidatorOf.
	if got := reference.NewExcludeValidator(reference.ValidatorFunc(nil), nil); got != nil {
		t.Fatalf("NewExcludeValidator(ValidatorFunc(nil), nil) = %#v, want nil", got)
	}
	nilFuncEv := reference.NewExcludeValidator(reference.ValidatorFunc(nil), isPrivate)
	if err := nilFuncEv.Validate(ctx, reference.ValidationRequest{
		Op:           reference.ValidateOpLookup,
		OriginalName: reference.RawName("refs/heads/bad\nname"),
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("NewExcludeValidator(ValidatorFunc(nil), ...).Validate(bad LF) = %v, want ErrInvalidName", err)
	}
	if got := reference.ValidatorOf(nilFuncReporterStub{}); got != nil {
		t.Fatalf("ValidatorOf(ValidatorFunc(nil) reporter) = %#v, want nil", got)
	}

	// Wire-invalid name beats AllowAllValidator and cancelled context!
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := reference.ResolveWithOptions(canceledCtx, mapReader{}, reference.RawName("bad\nname"), reference.ResolveOptions{
		Validator: reference.AllowAllValidator(),
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("ResolveWithOptions(wire-invalid + AllowAllValidator) = %v, want ErrInvalidName", err)
	}
	if _, err := reference.ResolveWithOptions(canceledCtx, mapReader{}, headRef, reference.ResolveOptions{
		Validator: reference.AllowAllValidator(),
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ResolveWithOptions(valid name + AllowAllValidator on cancelled ctx) = %v, want context.Canceled", err)
	}

	// AllowAllValidator and explicit override validators supersede store-bound policy validators on live Lookup hops!
	customStart := reference.MustNewName("CUSTOM_SYM")
	customLeaf := reference.MustNewName("custom/leaf")
	strictBound := reference.WrapValidator(&wrapTestStore{
		format: object.SHA1,
		refs: map[string]reference.Ref{
			customStart.String(): {Name: customStart.String(), ValidName: customStart, Value: reference.MustSymbolic(customLeaf)},
			customLeaf.String():  {Name: customLeaf.String(), ValidName: customLeaf, Value: reference.MustDirect(c1)},
		},
	}, makePrefixPolicyValidator())
	if _, err := reference.Resolve(ctx, strictBound, customStart); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("Resolve(strictBound, CUSTOM_SYM) = %v, want ErrInvalidName", err)
	}
	resAllow, err := reference.ResolveWithOptions(ctx, strictBound, customStart, reference.ResolveOptions{
		Validator: reference.AllowAllValidator(),
	})
	if err != nil || resAllow.ID != c1 || resAllow.Name != customLeaf {
		t.Fatalf("ResolveWithOptions(strictBound, AllowAllValidator) = (%+v, %v), want (%s, %s)", resAllow, err, customLeaf, c1)
	}
}

type nilFuncReporterStub struct{}

func (nilFuncReporterStub) Validator() reference.Validator {
	return reference.ValidatorFunc(nil)
}
