package refpolicy_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestValidatorProfilesAndCommitTargetCheck(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-reference-value-default",
		"REQ-reference-native-operation",
		"REQ-reference-native-name",
		"REQ-reference-native-target",
		"REQ-reference-native-symbolic",
		"REQ-reference-native-endings",
	)

	ctx := context.Background()
	blobObj, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello"))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	treeObj, err := object.NewTree(ctx, object.SHA1, nil)
	if err != nil {
		t.Fatalf("NewTree: %v", err)
	}
	ident := object.Identity{
		Name:  "Test",
		Email: "test@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}
	commitObj, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      treeObj,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("init\n"),
	})
	if err != nil {
		t.Fatalf("NewCommit: %v", err)
	}
	objs := stubObjectReader{
		blobObj.ID():   blobObj,
		treeObj.ID():   treeObj,
		commitObj.ID(): commitObj,
	}

	// Strict validator rejects non-commit on refs/heads/main and HEAD, allows blob on refs/tags/v1.
	defOpts := refpolicy.DefaultOptions()
	defOpts.Objects = objs
	defVal := refpolicy.NewValidator(defOpts)

	if err := defVal.Validate(ctx, reference.ValidationRequest{
		Op:           reference.ValidateOpUpdateTarget,
		OriginalName: refpolicy.MustName("refs/heads/main"),
		TargetName:   refpolicy.MustName("refs/heads/main"),
		New:          reference.SetDirect(blobObj.ID()),
	}); !errors.Is(err, reference.ErrInvalidNewValue) {
		t.Fatalf("branch pointing to blob = %v, want ErrInvalidNewValue", err)
	}
	if err := defVal.Validate(ctx, reference.ValidationRequest{
		Op:           reference.ValidateOpUpdateTarget,
		OriginalName: refpolicy.MustName("HEAD"),
		TargetName:   refpolicy.MustName("HEAD"),
		New:          reference.SetDirect(blobObj.ID()),
	}); !errors.Is(err, reference.ErrInvalidNewValue) {
		t.Fatalf("HEAD pointing to blob = %v, want ErrInvalidNewValue", err)
	}
	if err := defVal.Validate(ctx, reference.ValidationRequest{
		Op:           reference.ValidateOpUpdateTarget,
		OriginalName: refpolicy.MustName("refs/heads/main"),
		TargetName:   refpolicy.MustName("refs/heads/main"),
		New:          reference.SetDirect(commitObj.ID()),
	}); err != nil {
		t.Fatalf("branch pointing to commit: %v", err)
	}
	if err := defVal.Validate(ctx, reference.ValidationRequest{
		Op:           reference.ValidateOpUpdateTarget,
		OriginalName: refpolicy.MustName("refs/tags/blob-tag"),
		TargetName:   refpolicy.MustName("refs/tags/blob-tag"),
		New:          reference.SetDirect(blobObj.ID()),
	}); err != nil {
		t.Fatalf("tag pointing to blob: %v", err)
	}

	// Native update-ref profile admits one-level FOO and HEAD -> foo, but gates metadata paths.
	natVal := refpolicy.NewValidator(refpolicy.NativeUpdateRefOptions())
	foo, _ := reference.NewName("FOO")
	lowerFoo, _ := reference.NewName("foo")
	if err := natVal.Validate(ctx, reference.ValidationRequest{
		Op:           reference.ValidateOpUpdateOperand,
		OriginalName: foo,
		New:          reference.SetDirect(commitObj.ID()),
	}); err != nil {
		t.Fatalf("native update-ref FOO: %v", err)
	}
	if err := defVal.Validate(ctx, reference.ValidationRequest{
		Op:           reference.ValidateOpUpdateOperand,
		OriginalName: refpolicy.MustName("HEAD"),
		New:          reference.SetSymbolic(refpolicy.MustName("refs/heads/main")),
	}); err != nil {
		t.Fatalf("strict HEAD -> refs/heads/main: %v", err)
	}
	if err := natVal.Validate(ctx, reference.ValidationRequest{
		Op:           reference.ValidateOpUpdateOperand,
		OriginalName: refpolicy.MustName("HEAD"),
		New:          reference.SetSymbolic(lowerFoo),
	}); err != nil {
		t.Fatalf("native update-ref HEAD -> foo: %v", err)
	}
	if err := natVal.Validate(ctx, reference.ValidationRequest{
		Op:           reference.ValidateOpUpdateOperand,
		OriginalName: refpolicy.MustName("HEAD"),
		New:          reference.SetSymbolic(reference.RawName("@")),
	}); !errors.Is(err, reference.ErrInvalidNewValue) {
		t.Fatalf("native update-ref HEAD -> @ = %v, want ErrInvalidNewValue", err)
	}
	altPath, _ := reference.NewName("objects/info/alternates")
	if err := natVal.Validate(ctx, reference.ValidationRequest{
		Op:           reference.ValidateOpUpdateOperand,
		OriginalName: altPath,
		New:          reference.SetDirect(commitObj.ID()),
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("metadata path without authority = %v, want ErrInvalidName", err)
	}
	authOpts := refpolicy.NativeUpdateRefOptions()
	authOpts.AllowMetadataPaths = true
	if err := refpolicy.NewValidator(authOpts).Validate(ctx, reference.ValidationRequest{
		Op:           reference.ValidateOpUpdateOperand,
		OriginalName: altPath,
		New:          reference.SetDirect(commitObj.ID()),
	}); err != nil {
		t.Fatalf("metadata path with AllowMetadataPaths: %v", err)
	}

	// WrapValidator preserves optional capabilities via reference.UnwrapAs.
	base := &minimalStore{format: object.SHA1, refs: map[string]reference.Ref{}, extra: "kept"}
	wrapped := reference.WrapValidator(base, natVal)
	if capVal, ok := reference.UnwrapAs[extraCap](wrapped); !ok || capVal.ExtraTag() != "kept" {
		t.Fatalf("UnwrapAs[extraCap] = (%v, %v), want kept", capVal, ok)
	}

	// REQ-reference-native-target:
	// 1. Dereferencing refs/alias -> refs/heads/main to write a non-commit tree succeeds
	//    under ProfileNativeUpdateRef (original-name check) and fails under ProfileStrict.
	// 2. NoDeref update on symbolic HEAD with ExpectID(commitObj.ID()) succeeds under
	//    ProfileNativeUpdateRef (resolved-ID check) and fails under ProfileStrict.
	aliasRef := refpolicy.MustName("refs/alias")
	mainRef := refpolicy.MustName("refs/heads/main")
	headRef := refpolicy.MustName("HEAD")
	baseNative := &minimalStore{
		format: object.SHA1,
		refs: map[string]reference.Ref{
			"HEAD":            {Name: "HEAD", ValidName: headRef, Value: reference.MustSymbolic(mainRef)},
			"refs/alias":      {Name: "refs/alias", ValidName: aliasRef, Value: reference.MustSymbolic(mainRef)},
			"refs/heads/main": {Name: "refs/heads/main", ValidName: mainRef, Value: reference.MustDirect(commitObj.ID())},
		},
	}
	natObjVal := refpolicy.NewValidator(refpolicy.Options{Profile: refpolicy.ProfileNativeUpdateRef, Objects: objs})
	if err := reference.Apply(ctx, reference.WrapValidator(baseNative, natObjVal), reference.Update{
		Name: aliasRef,
		New:  reference.SetDirect(treeObj.ID()),
	}); err != nil {
		t.Fatalf("ProfileNativeUpdateRef alias -> branch non-commit failed: %v", err)
	}
	if err := reference.Apply(ctx, reference.WrapValidator(baseNative, defVal), reference.Update{
		Name: aliasRef,
		New:  reference.SetDirect(treeObj.ID()),
	}); !errors.Is(err, reference.ErrInvalidNewValue) {
		t.Fatalf("ProfileStrict alias -> branch non-commit = %v, want ErrInvalidNewValue", err)
	}
	snap := map[string]reference.SnapshotEntry{
		"HEAD":            {Value: reference.MustSymbolic(mainRef)},
		"refs/heads/main": {Value: reference.MustDirect(commitObj.ID())},
	}
	if _, err := reference.PlanBatch(ctx, object.SHA1, reference.StoreProperties{}, snap, reference.Batch{
		Updates: []reference.Update{{Name: headRef, NoDeref: true, Old: reference.ExpectID(commitObj.ID()), New: reference.SetDirect(commitObj.ID())}},
	}, natObjVal); err != nil {
		t.Fatalf("ProfileNativeUpdateRef NoDeref ExpectID(resolved) failed: %v", err)
	}
	if _, err := reference.PlanBatch(ctx, object.SHA1, reference.StoreProperties{}, snap, reference.Batch{
		Updates: []reference.Update{{Name: headRef, NoDeref: true, Old: reference.ExpectID(commitObj.ID()), New: reference.SetDirect(commitObj.ID())}},
	}, defVal); !errors.Is(err, reference.ErrWrongOldValue) {
		t.Fatalf("ProfileStrict NoDeref ExpectID(resolved) = %v, want ErrWrongOldValue", err)
	}

	// REQ-reference-native-effects: symbolic target to protected metadata requires AllowMetadataPaths,
	// and dereferencing an existing symref to protected metadata on Delete()/Unchanged() fails whole
	// with *InvalidNameError carrying Update and Index.
	if err := natVal.Validate(ctx, reference.ValidationRequest{
		Op:           reference.ValidateOpUpdateOperand,
		OriginalName: foo,
		New:          reference.SetSymbolic(altPath),
	}); !errors.Is(err, reference.ErrInvalidNewValue) {
		t.Fatalf("FOO -> objects/info/alternates without authority = %v, want ErrInvalidNewValue", err)
	}
	metaSnap := map[string]reference.SnapshotEntry{
		"FOO": {Value: reference.MustSymbolic(altPath)},
	}
	_, derefErr := reference.PlanBatch(ctx, object.SHA1, reference.StoreProperties{}, metaSnap, reference.Batch{
		Partial: true,
		Updates: []reference.Update{
			{Name: mainRef, New: reference.SetDirect(commitObj.ID())},
			{Name: foo, New: reference.Delete()},
		},
	}, natVal)
	var invName *reference.InvalidNameError
	if !errors.As(derefErr, &invName) || invName.Update == nil || invName.Index != 1 {
		t.Fatalf("deref Delete() to protected metadata = %v (%+v), want InvalidNameError at Index 1", derefErr, invName)
	}

	// Non-ValidatorBindable WrapValidator & WrapUpdater parity: cancellation order, partial batch
	// isolation, error metadata, and stored out-of-domain symbolic target classification.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	wrappedDef := reference.WrapValidator(&minimalStore{
		format: object.SHA1,
		refs: map[string]reference.Ref{
			"HEAD": {Name: "HEAD", ValidName: headRef, Value: reference.MustSymbolic(foo)},
		},
	}, defVal)
	if _, err := wrappedDef.Update(cancelledCtx, reference.Batch{
		Updates: []reference.Update{{Name: headRef, NoDeref: true, New: reference.SetDirect(blobObj.ID())}},
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("WrapValidator cancelled before New check = %v, want context.Canceled", err)
	}
	if _, err := wrappedDef.Lookup(ctx, headRef); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("WrapValidator Lookup out-of-domain symbolic target = %v, want ErrCorrupt", err)
	}
	if _, err := reference.Resolve(ctx, wrappedDef, headRef); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("Resolve out-of-domain symbolic hop on wrappedDef = %v, want ErrCorrupt", err)
	}
	if unbornFOO, err := reference.Resolve(ctx, &minimalStore{
		format: object.SHA1,
		refs: map[string]reference.Ref{
			"HEAD": {Name: "HEAD", ValidName: headRef, Value: reference.MustSymbolic(foo)},
		},
	}, headRef); err != nil || !unbornFOO.Unborn || unbornFOO.Name != foo {
		t.Fatalf("Resolve zero-validator symbolic hop = (%+v, %v), want Unborn FOO", unbornFOO, err)
	}

	updOnly := reference.WrapUpdater(&minimalStore{format: object.SHA1, refs: map[string]reference.Ref{}}, defVal)
	pRes, pErr := updOnly.Update(ctx, reference.Batch{
		Partial: true,
		Updates: []reference.Update{
			{Name: mainRef, New: reference.SetDirect(blobObj.ID())},
			{Name: aliasRef, New: reference.SetDirect(blobObj.ID())},
		},
	})
	if pErr != nil || pRes.Profile != "strict" || len(pRes.Outcomes) != 2 || !pRes.Outcomes[0].Rejected || pRes.Outcomes[0].Kind != reference.ErrInvalidNewValue || !pRes.Outcomes[1].Applied || pRes.Outcomes[1].Index != 1 {
		t.Fatalf("WrapUpdater partial batch = (%+v, %v)", pRes, pErr)
	}

	// RequireHeldObjects maps missing target objects (on both branches and non-branches)
	// to ErrInvalidNewValue carrying Update and Index, isolated per-update in Partial mode,
	// and maps malformed object decode errors to ErrCorrupt.
	missingID, err := object.ParseID(object.SHA1, strings.Repeat("f", 40))
	if err != nil {
		t.Fatalf("ParseID: %v", err)
	}
	heldVal := refpolicy.NewValidator(refpolicy.Options{
		Profile:            refpolicy.ProfileStrict,
		Objects:            objs,
		RequireHeldObjects: true,
	})
	tagRef := refpolicy.MustName("refs/tags/v1")
	tag2Ref := refpolicy.MustName("refs/tags/v2")
	heldStore := reference.WrapValidator(&minimalStore{format: object.SHA1, refs: map[string]reference.Ref{}}, heldVal)
	heldRes, heldErr := heldStore.Update(ctx, reference.Batch{
		Partial: true,
		Updates: []reference.Update{
			{Name: tagRef, New: reference.SetDirect(missingID)},
			{Name: tag2Ref, New: reference.SetDirect(blobObj.ID())},
		},
	})
	if heldErr != nil || len(heldRes.Outcomes) != 2 || !heldRes.Outcomes[0].Rejected || heldRes.Outcomes[0].Kind != reference.ErrInvalidNewValue || !heldRes.Outcomes[1].Applied {
		t.Fatalf("RequireHeldObjects partial non-branch = (%+v, %v)", heldRes, heldErr)
	}
	var heldInvNew *reference.InvalidNewValueError
	if !errors.As(heldRes.Outcomes[0].Err, &heldInvNew) || heldInvNew.Update == nil || heldInvNew.Index != 0 {
		t.Fatalf("RequireHeldObjects error metadata = %+v (%v)", heldInvNew, heldRes.Outcomes[0].Err)
	}
	corruptVal := refpolicy.NewValidator(refpolicy.Options{
		Objects: errObjectReader{err: &object.MalformedObjectError{Field: "header", Detail: "truncated header"}},
	})
	corruptStore := reference.WrapValidator(&minimalStore{format: object.SHA1, refs: map[string]reference.Ref{}}, corruptVal)
	if _, err := corruptStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: mainRef, New: reference.SetDirect(commitObj.ID())}},
	}); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("corrupt target object decode = %v, want ErrCorrupt", err)
	}

	//REQ-reference-native-endings & line-ending / wire-framing rejection before backend touch:
	failScanStore := reference.WrapValidator(&minimalStore{
		format:  object.SHA1,
		eachErr: &reference.StorageFailureError{Path: "refs", Err: errors.New("io")},
	}, defVal)
	_, scanOrderErr := failScanStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.RawName("refs/heads/bad..0"), New: reference.SetDirect(commitObj.ID())},
			{Name: reference.RawName("refs/heads/bad..1"), New: reference.Delete()},
		},
	})
	if !errors.As(scanOrderErr, &invName) || invName.Index != 0 {
		t.Fatalf("non-delete invalid operand ahead of scan failure = %v (%+v), want InvalidNameError at Index 0", scanOrderErr, invName)
	}
	_, crlfErr := failScanStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.RawName("refs/heads/main\r"), New: reference.SetDirect(commitObj.ID())},
		},
	})
	if !errors.Is(crlfErr, reference.ErrInvalidName) {
		t.Fatalf("CR-bearing operand = %v, want ErrInvalidName", crlfErr)
	}

	natUpdStore := reference.WrapValidator(&minimalStore{format: object.SHA1, refs: map[string]reference.Ref{}}, natVal)
	fastRes, fastErr := natUpdStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: tagRef, New: reference.SetDirect(blobObj.ID())}},
	})
	if fastErr != nil || fastRes.Profile != "native-update-ref" {
		t.Fatalf("fast-path Profile = (%q, %v), want native-update-ref", fastRes.Profile, fastErr)
	}
	_, unsetIdxErr := natUpdStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: tagRef, New: reference.NewState{}},
			{Name: mainRef, New: reference.SetDirect(blobObj.ID())},
		},
	})
	if !errors.As(unsetIdxErr, &heldInvNew) || heldInvNew.Index != 0 {
		t.Fatalf("non-partial unset NewState index = %v (%+v), want Index 0", unsetIdxErr, heldInvNew)
	}

	// Partial batch with Tier-1-rejected Updates[0] still fails whole on invalid Log (Tier 2),
	// beats Tier 3 (ErrUnresolvable) and Tier 4 (ErrDuplicateUpdate), and catches HEAD dual-log duplicates.
	msPartial := &minimalStore{
		format: object.SHA1,
		refs: map[string]reference.Ref{
			"HEAD":            {Name: "HEAD", ValidName: headRef, Value: reference.MustSymbolic(mainRef)},
			"refs/heads/loop": {Name: "refs/heads/loop", ValidName: refpolicy.MustName("refs/heads/loop"), Value: reference.MustSymbolic(refpolicy.MustName("refs/heads/loop"))},
		},
	}
	wrapPartial := reference.WrapValidator(msPartial, defVal)
	if _, err := reflog.Update(ctx, wrapPartial, reflog.Batch{
		Partial: true,
		Updates: []reflog.BatchUpdate{
			{Name: mainRef, New: reference.SetDirect(blobObj.ID()), Log: opt.Of(reflog.Input{Committer: ident, Message: "bad\nline"})},
			{Name: refpolicy.MustName("refs/heads/loop"), New: reference.SetDirect(commitObj.ID())},
		},
	}); !errors.Is(err, reflog.ErrInvalidHistoryEntry) {
		t.Fatalf("partial Tier 2 ahead of Tier 1 strip & Tier 3 cycle = %v, want ErrInvalidHistoryEntry", err)
	}
	if _, err := reflog.Update(ctx, wrapPartial, reflog.Batch{
		TrackedSymref: opt.Of(headRef),
		Partial:       true,
		Updates: []reflog.BatchUpdate{
			{Name: headRef, NoDeref: true, New: reference.SetDirect(blobObj.ID()), Log: opt.Of(reflog.Input{Committer: ident, Message: "h"})},
			{Name: mainRef, New: reference.SetDirect(commitObj.ID()), Log: opt.Of(reflog.Input{Committer: ident, Message: "m"})},
		},
	}); !errors.Is(err, reference.ErrDuplicateUpdate) {
		t.Fatalf("partial HEAD dual-log duplicate across rejected update = %v, want ErrDuplicateUpdate", err)
	}

	// Unconstrained Delete() + ExpectAny() deletes valid-name broken payload and out-of-domain symbolic target cleanly.
	corruptRefName := refpolicy.MustName("refs/heads/corrupt")
	msBrokenValid := &minimalStore{
		format: object.SHA1,
		refs: map[string]reference.Ref{
			"HEAD":               {Name: "HEAD", ValidName: headRef, Value: reference.MustSymbolic(foo)},
			"refs/heads/corrupt": {Name: "refs/heads/corrupt", ValidName: corruptRefName, Broken: true, BrokenDetail: "bad payload"},
		},
	}
	wrapBroken := reference.WrapValidator(msBrokenValid, defVal)
	if _, err := wrapBroken.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: corruptRefName, Old: reference.ExpectAny(), New: reference.Delete()},
			{Name: headRef, Old: reference.ExpectAny(), New: reference.Delete()},
		},
	}); err != nil {
		t.Fatalf("unconstrained delete of valid-name broken ref and out-of-domain symref failed: %v", err)
	}
	if len(msBrokenValid.refs) != 0 {
		t.Fatalf("expected broken entries deleted, got %+v", msBrokenValid.refs)
	}

	// Out-of-domain symbolic target (HEAD -> foo) on a store wrapped with DefaultOptions fails with
	// ErrCorrupt on NoDeref ExpectID/ExpectTarget, scrubs Found on ExpectNoRef, and scrubs CurrentValue in Callback.
	msOutDomain := &minimalStore{
		format:      object.SHA1,
		internalVal: natVal,
		refs: map[string]reference.Ref{
			"HEAD": {Name: "HEAD", ValidName: headRef, Value: reference.MustSymbolic(foo)},
			"foo":  {Name: "foo", ValidName: foo, Value: reference.MustDirect(commitObj.ID())},
		},
	}
	wrapDefOnNat := reference.WrapValidator(msOutDomain, defVal)
	for _, partialMode := range []bool{false, true} {
		if _, err := wrapDefOnNat.Update(ctx, reference.Batch{
			Partial: partialMode,
			Updates: []reference.Update{
				{Name: headRef, NoDeref: true, Old: reference.ExpectID(commitObj.ID()), New: reference.SetDirect(commitObj.ID())},
			},
		}); !errors.Is(err, reference.ErrCorrupt) {
			t.Fatalf("partial=%v WrapValidator NoDeref ExpectID on out-of-domain symref = %v, want ErrCorrupt", partialMode, err)
		}
		if _, err := wrapDefOnNat.Update(ctx, reference.Batch{
			Partial: partialMode,
			Updates: []reference.Update{
				{Name: headRef, NoDeref: true, Old: reference.ExpectTarget(mainRef), New: reference.SetDirect(commitObj.ID())},
			},
		}); !errors.Is(err, reference.ErrCorrupt) {
			t.Fatalf("partial=%v WrapValidator NoDeref ExpectTarget on out-of-domain symref = %v, want ErrCorrupt", partialMode, err)
		}
	}
	_, aeErr := wrapDefOnNat.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: headRef, NoDeref: true, Old: reference.ExpectNoRef(), New: reference.SetDirect(commitObj.ID())},
		},
	})
	var ae *reference.AlreadyExistsError
	if !errors.As(aeErr, &ae) || ae.Found != (reference.Value{}) {
		t.Fatalf("WrapValidator ExpectNoRef on out-of-domain symref leaked Found: err=%v (%+v)", aeErr, ae)
	}
	var sawScrubbedPrepared bool
	if _, err := wrapDefOnNat.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: headRef, NoDeref: true, Old: reference.ExpectAny(), New: reference.SetDirect(commitObj.ID())},
		},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			if ev.Phase == reference.PhasePrepared {
				sawScrubbedPrepared = !ev.Updates[0].CurrentExists && ev.Updates[0].CurrentValue == (reference.Value{})
			}
			return nil
		}),
	}); err != nil || !sawScrubbedPrepared {
		t.Fatalf("WrapValidator ExpectAny overwrite of out-of-domain symref failed or leaked CurrentValue: err=%v scrubbed=%v", err, sawScrubbedPrepared)
	}
}

func FuzzValidatorProfilesAndEffects(f *testing.F) {
	stipulate.Covers(f, "REQ-reference-name-store", "REQ-reference-native-effects", "REQ-reference-batch-commit")

	f.Add("HEAD", "refs/heads/main", true)
	f.Add("FOO", "foo", false)
	f.Add("SYMBOLIC_REF", "foo", false)
	f.Add("objects/info/alternates", "refs/tags/v1", false)
	f.Add("refs/heads/bad..name", "HEAD", true)
	f.Add("worktrees/wt1/HEAD", "FOO", true)

	f.Fuzz(func(t *testing.T, rawSrc, rawTarget string, allowMeta bool) {
		ctx := context.Background()
		blobObj, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("x"))
		if err != nil {
			t.Fatalf("NewBlob: %v", err)
		}
		objs := stubObjectReader{blobObj.ID(): blobObj}

		defVal := refpolicy.NewValidator(refpolicy.Options{Profile: refpolicy.ProfileStrict, Objects: objs})
		srcName := reference.RawName(rawSrc)

		// ParseName matches IsValidRefName.
		parsed, pErr := refpolicy.ParseName(rawSrc)
		if (pErr == nil) != refpolicy.IsValidRefName(rawSrc) {
			t.Fatalf("ParseName(%q) err=%v disagrees with IsValidRefName", rawSrc, pErr)
		}
		if pErr != nil && !errors.Is(pErr, reference.ErrInvalidName) {
			t.Fatalf("ParseName(%q) error = %v, want ErrInvalidName", rawSrc, pErr)
		}
		if pErr == nil && parsed.String() != rawSrc {
			t.Fatalf("ParseName(%q) = %q", rawSrc, parsed)
		}

		// Strict profile never admits names outside IsValidRefName, and rejects non-commit targets on HEAD and refs/heads/*.
		err = defVal.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpUpdateOperand,
			OriginalName: srcName,
			TargetName:   srcName,
			New:          reference.SetDirect(blobObj.ID()),
		})
		if err == nil {
			err = defVal.Validate(ctx, reference.ValidationRequest{
				Op:           reference.ValidateOpUpdateTarget,
				OriginalName: srcName,
				TargetName:   srcName,
				New:          reference.SetDirect(blobObj.ID()),
			})
		}
		if !refpolicy.IsValidRefName(rawSrc) {
			if !errors.Is(err, reference.ErrInvalidName) {
				t.Fatalf("strict validator admitted invalid name %q: %v", rawSrc, err)
			}
		} else if err == nil {
			if rawSrc == "HEAD" || strings.HasPrefix(rawSrc, "refs/heads/") {
				t.Fatalf("strict validator allowed non-commit blob on %q", rawSrc)
			}
		}

		// Native update-ref profile metadata footprint check and authority gate.
		natVal := refpolicy.NewValidator(refpolicy.Options{
			Profile:            refpolicy.ProfileNativeUpdateRef,
			AllowMetadataPaths: allowMeta,
		})
		fp := refpolicy.ComputeFootprint([]reference.Update{{Name: srcName, New: reference.Unchanged()}})
		if len(fp) != 1 || fp[0].NonReferenceMetadata != refpolicy.IsProtectedMetadataPath(rawSrc) {
			t.Fatalf("ComputeFootprint(%q) NonReferenceMetadata mismatch: %+v", rawSrc, fp)
		}
		natErr := natVal.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpUpdateOperand,
			OriginalName: srcName,
			TargetName:   srcName,
			New:          reference.Unchanged(),
		})
		if refpolicy.IsProtectedMetadataPath(rawSrc) && !allowMeta && natErr == nil {
			t.Fatalf("native update-ref validator admitted protected metadata path %q without AllowMetadataPaths", rawSrc)
		}

		tgtName := reference.RawName(rawTarget)
		_ = defVal.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpUpdateOperand,
			OriginalName: srcName,
			New:          reference.SetSymbolic(tgtName),
		})
		natSymErr := natVal.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpUpdateOperand,
			OriginalName: srcName,
			New:          reference.SetSymbolic(tgtName),
		})
		if refpolicy.IsProtectedMetadataPath(rawTarget) && !allowMeta && natSymErr == nil {
			t.Fatalf("native update-ref validator admitted protected symbolic target %q without AllowMetadataPaths", rawTarget)
		}

		// Native symbolic-ref profile invariants: never admits SetDirect, never deletes HEAD,
		// and never points HEAD outside "refs/".
		symVal := refpolicy.NewValidator(refpolicy.Options{
			Profile:            refpolicy.ProfileNativeSymbolicRef,
			AllowMetadataPaths: allowMeta,
		})
		if directErr := symVal.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpUpdateOperand,
			OriginalName: srcName,
			New:          reference.SetDirect(blobObj.ID()),
		}); directErr == nil {
			t.Fatalf("symbolic-ref validator admitted SetDirect on %q", rawSrc)
		}
		_, innerSrc, _ := refpolicy.StripWorktreeQualification(rawSrc)
		if innerSrc == "HEAD" {
			if delErr := symVal.Validate(ctx, reference.ValidationRequest{
				Op:           reference.ValidateOpUpdateOperand,
				OriginalName: srcName,
				New:          reference.Delete(),
			}); delErr == nil {
				t.Fatalf("symbolic-ref validator admitted Delete() on %q", rawSrc)
			}
			if !strings.HasPrefix(rawTarget, "refs/") {
				if symHeadErr := symVal.Validate(ctx, reference.ValidationRequest{
					Op:           reference.ValidateOpUpdateOperand,
					OriginalName: srcName,
					New:          reference.SetSymbolic(tgtName),
				}); symHeadErr == nil {
					t.Fatalf("symbolic-ref validator admitted %q -> %q outside refs/", rawSrc, rawTarget)
				}
			}
		}
	})
}

func TestOptionsProfilesAndValidatorTraits(t *testing.T) {
	t.Parallel()

	if !refpolicy.ProfileStrict.Valid() || !refpolicy.ProfileNativeUpdateRef.Valid() || !refpolicy.ProfileNativeSymbolicRef.Valid() || refpolicy.Profile(99).Valid() {
		t.Fatal("Profile.Valid() mismatch")
	}
	if got := refpolicy.ProfileStrict.String(); got != "strict" {
		t.Fatalf("ProfileStrict.String() = %q, want strict", got)
	}
	if got := refpolicy.ProfileNativeUpdateRef.String(); got != "native-update-ref" {
		t.Fatalf("ProfileNativeUpdateRef.String() = %q, want native-update-ref", got)
	}
	if got := refpolicy.ProfileNativeSymbolicRef.String(); got != "native-symbolic-ref" {
		t.Fatalf("ProfileNativeSymbolicRef.String() = %q, want native-symbolic-ref", got)
	}
	if got := refpolicy.Profile(99).String(); got != "Profile(99)" {
		t.Fatalf("Profile(99).String() = %q, want Profile(99)", got)
	}

	if def := refpolicy.DefaultOptions(); def != (refpolicy.Options{}) {
		t.Fatalf("DefaultOptions() = %+v, want zero-value Options{}", def)
	}
	if nat := refpolicy.NativeUpdateRefOptions(); nat != (refpolicy.Options{Profile: refpolicy.ProfileNativeUpdateRef}) {
		t.Fatalf("NativeUpdateRefOptions() = %+v", nat)
	}
	if sym := refpolicy.NativeSymbolicRefOptions(); sym != (refpolicy.Options{Profile: refpolicy.ProfileNativeSymbolicRef}) {
		t.Fatalf("NativeSymbolicRefOptions() = %+v", sym)
	}

	assertPanics(t, "unknown Profile(99)", func() {
		_ = refpolicy.NewValidator(refpolicy.Options{Profile: refpolicy.Profile(99)})
	})

	for _, tc := range []struct {
		opts            refpolicy.Options
		wantProfile     string
		wantCompareNoD  bool
		wantAdmitsNonMm bool
	}{
		{refpolicy.DefaultOptions(), "strict", false, false},
		{refpolicy.NativeUpdateRefOptions(), "native-update-ref", true, true},
		{refpolicy.NativeSymbolicRefOptions(), "native-symbolic-ref", true, true},
	} {
		v := refpolicy.NewValidator(tc.opts)
		pr, ok := v.(reference.ValidationProfileReporter)
		if !ok || pr.ProfileName() != tc.wantProfile {
			t.Fatalf("%s: ProfileName = (%v, %v), want %q", tc.wantProfile, pr, ok, tc.wantProfile)
		}
		rep, ok := v.(reference.NoDerefResolvedExpectationer)
		if !ok || rep.CompareResolvedOnNoDeref() != tc.wantCompareNoD {
			t.Fatalf("%s: CompareResolvedOnNoDeref = (%v, %v), want %v", tc.wantProfile, rep, ok, tc.wantCompareNoD)
		}
		ef, ok := v.(reference.EnumerationFilter)
		if !ok || !ef.IncludeInScan("HEAD") || !ef.IncludeInScan("ORIG_HEAD") || !ef.IncludeInScan("refs/heads/main") || ef.IncludeInScan("FOO") || ef.IncludeInScan("config") {
			t.Fatalf("%s: IncludeInScan unexpected result", tc.wantProfile)
		}
		mc, ok := v.(reference.MetadataClassifier)
		if !ok || !mc.IsNonReferenceMetadata("config") || mc.IsNonReferenceMetadata("refs/heads/main") {
			t.Fatalf("%s: IsNonReferenceMetadata unexpected result", tc.wantProfile)
		}
		nmp, ok := v.(reference.NonMemberOperandAdmitter)
		if !ok || nmp.AdmitsNonMemberOperands() != tc.wantAdmitsNonMm {
			t.Fatalf("%s: AdmitsNonMemberOperands = (%v, %v), want %v", tc.wantProfile, nmp, ok, tc.wantAdmitsNonMm)
		}
		if err := v.Validate(context.Background(), reference.ValidationRequest{Op: reference.ValidationOp(99)}); err != nil {
			t.Fatalf("%s: unknown ValidationOp(99) = %v, want nil", tc.wantProfile, err)
		}
	}
}

func TestNativeSymbolicRefProfile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	c1, err := object.ParseID(object.SHA1, strings.Repeat("1", 40))
	if err != nil {
		t.Fatalf("ParseID: %v", err)
	}
	symVal := refpolicy.NewValidator(refpolicy.NativeSymbolicRefOptions())
	symMetaVal := refpolicy.NewValidator(refpolicy.Options{
		Profile:            refpolicy.ProfileNativeSymbolicRef,
		AllowMetadataPaths: true,
	})

	head := refpolicy.MustName("HEAD")
	origHead := refpolicy.MustName("ORIG_HEAD")
	mainRef := refpolicy.MustName("refs/heads/main")
	otherRef := refpolicy.MustName("refs/heads/other")
	tagRef := refpolicy.MustName("refs/tags/v1")
	oneLevelRefs := reference.RawName("refs/custom")
	symRoot := reference.RawName("SYMBOLIC_REF")
	lowerFoo := reference.RawName("foo")
	upperFoo := reference.RawName("FOO")
	wtHead := reference.RawName("worktrees/wt1/HEAD")
	mainWtHead := reference.RawName("main-worktree/HEAD")
	wtSym := reference.RawName("worktrees/wt1/SYMBOLIC_REF")
	cfgPath := reference.RawName("config")
	altPath := reference.RawName("objects/info/alternates")

	// Lookup and StoredTarget admit native one-level syntax and reject invalid check-ref-format strings.
	for _, okRaw := range []string{"HEAD", "ORIG_HEAD", "SYMBOLIC_REF", "FOO", "foo", "refs/heads/main", "refs/custom", "config"} {
		if err := symVal.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpLookup,
			OriginalName: reference.RawName(okRaw),
		}); err != nil {
			t.Fatalf("ValidateOpLookup(%q) = %v, want nil", okRaw, err)
		}
		if err := symVal.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpStoredTarget,
			StoredTarget: okRaw,
		}); err != nil {
			t.Fatalf("ValidateOpStoredTarget(%q) = %v, want nil", okRaw, err)
		}
	}
	for _, badRaw := range []string{"", "@", "refs/heads/bad..name", "refs/heads/x.lock", "refs/heads/a@{0}", "/refs/heads/main", "refs/heads/main/"} {
		if err := symVal.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpLookup,
			OriginalName: reference.RawName(badRaw),
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("ValidateOpLookup(%q) = %v, want ErrInvalidName", badRaw, err)
		}
		if err := symVal.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpStoredTarget,
			StoredTarget: badRaw,
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("ValidateOpStoredTarget(%q) = %v, want ErrInvalidName", badRaw, err)
		}
	}

	// SetDirect is always rejected on both ValidateOpUpdateOperand and ValidateOpUpdateTarget (including zero TargetName).
	for _, op := range []reference.ValidationOp{reference.ValidateOpUpdateOperand, reference.ValidateOpUpdateTarget} {
		var invNew *reference.InvalidNewValueError
		err := symVal.Validate(ctx, reference.ValidationRequest{
			Op:           op,
			OriginalName: symRoot,
			New:          reference.SetDirect(c1),
		})
		if !errors.Is(err, reference.ErrInvalidNewValue) || !errors.As(err, &invNew) || invNew.Name != symRoot {
			t.Fatalf("op=%v SetDirect under ProfileNativeSymbolicRef = %v (%+v), want *InvalidNewValueError on %q", op, err, invNew, symRoot)
		}
	}

	// HEAD symbolic writes must target "refs/", while non-HEAD symbolic writes allow one-level targets outside "refs/".
	for _, okTarget := range []reference.Name{mainRef, tagRef, oneLevelRefs} {
		if err := symVal.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpUpdateOperand,
			OriginalName: head,
			New:          reference.SetSymbolic(okTarget),
		}); err != nil {
			t.Fatalf("HEAD -> %q = %v, want nil", okTarget, err)
		}
	}
	for _, badHeadTarget := range []reference.Name{origHead, upperFoo, lowerFoo, head} {
		if err := symVal.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpUpdateOperand,
			OriginalName: head,
			New:          reference.SetSymbolic(badHeadTarget),
		}); !errors.Is(err, reference.ErrInvalidNewValue) {
			t.Fatalf("HEAD -> %q = %v, want ErrInvalidNewValue", badHeadTarget, err)
		}
	}
	// Worktree-qualified HEAD is also confined to "refs/" even when AllowMetadataPaths is true.
	for _, qualHead := range []reference.Name{wtHead, mainWtHead} {
		if err := symMetaVal.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpUpdateOperand,
			OriginalName: qualHead,
			New:          reference.SetSymbolic(mainRef),
		}); err != nil {
			t.Fatalf("%q -> refs/heads/main = %v, want nil", qualHead, err)
		}
		if err := symMetaVal.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpUpdateOperand,
			OriginalName: qualHead,
			New:          reference.SetSymbolic(upperFoo),
		}); !errors.Is(err, reference.ErrInvalidNewValue) {
			t.Fatalf("%q -> FOO = %v, want ErrInvalidNewValue", qualHead, err)
		}
	}
	// Non-HEAD sources allow one-level targets outside "refs/", and worktree-qualified non-HEAD with AllowMetadataPaths does too.
	for _, src := range []reference.Name{symRoot, origHead, mainRef, oneLevelRefs} {
		for _, tgt := range []reference.Name{lowerFoo, upperFoo, origHead, mainRef} {
			if err := symVal.Validate(ctx, reference.ValidationRequest{
				Op:           reference.ValidateOpUpdateOperand,
				OriginalName: src,
				New:          reference.SetSymbolic(tgt),
			}); err != nil {
				t.Fatalf("%q -> %q = %v, want nil", src, tgt, err)
			}
		}
	}
	if err := symMetaVal.Validate(ctx, reference.ValidationRequest{
		Op:           reference.ValidateOpUpdateOperand,
		OriginalName: wtSym,
		New:          reference.SetSymbolic(lowerFoo),
	}); err != nil {
		t.Fatalf("worktrees/wt1/SYMBOLIC_REF -> foo = %v, want nil", err)
	}

	// Invalid check-ref-format symbolic targets and protected metadata targets without AllowMetadataPaths fail.
	for _, badTgt := range []string{"@", "refs/heads/bad..name", "refs/heads/x.lock", "refs/heads/a@{0}"} {
		if err := symVal.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpUpdateOperand,
			OriginalName: symRoot,
			New:          reference.SetSymbolic(reference.RawName(badTgt)),
		}); !errors.Is(err, reference.ErrInvalidNewValue) {
			t.Fatalf("SYMBOLIC_REF -> %q = %v, want ErrInvalidNewValue", badTgt, err)
		}
	}
	for _, metaTgt := range []reference.Name{cfgPath, altPath} {
		if err := symVal.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpUpdateOperand,
			OriginalName: symRoot,
			New:          reference.SetSymbolic(metaTgt),
		}); !errors.Is(err, reference.ErrInvalidNewValue) {
			t.Fatalf("SYMBOLIC_REF -> %q without authority = %v, want ErrInvalidNewValue", metaTgt, err)
		}
		if err := symMetaVal.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpUpdateOperand,
			OriginalName: symRoot,
			New:          reference.SetSymbolic(metaTgt),
		}); err != nil {
			t.Fatalf("SYMBOLIC_REF -> %q with AllowMetadataPaths = %v, want nil", metaTgt, err)
		}
	}

	// UpdateDelete refuses HEAD (and worktree-qualified HEAD, and dereferenced TargetName=HEAD), while admitting non-HEAD refs.
	for _, headVariant := range []struct {
		v    reference.Validator
		name reference.Name
	}{
		{symVal, head},
		{symMetaVal, wtHead},
		{symMetaVal, mainWtHead},
	} {
		if err := headVariant.v.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpUpdateOperand,
			OriginalName: headVariant.name,
			New:          reference.Delete(),
		}); !errors.Is(err, reference.ErrInvalidNewValue) {
			t.Fatalf("ValidateOpUpdateOperand Delete(%q) = %v, want ErrInvalidNewValue", headVariant.name, err)
		}
		if err := headVariant.v.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpUpdateTarget,
			OriginalName: headVariant.name,
			TargetName:   headVariant.name,
			New:          reference.Delete(),
		}); !errors.Is(err, reference.ErrInvalidNewValue) {
			t.Fatalf("ValidateOpUpdateTarget Delete(%q) = %v, want ErrInvalidNewValue", headVariant.name, err)
		}
	}
	if err := symVal.Validate(ctx, reference.ValidationRequest{
		Op:           reference.ValidateOpUpdateTarget,
		OriginalName: symRoot,
		TargetName:   head,
		New:          reference.Delete(),
	}); !errors.Is(err, reference.ErrInvalidNewValue) {
		t.Fatalf("ValidateOpUpdateTarget Delete(SYMBOLIC_REF -> HEAD) = %v, want ErrInvalidNewValue", err)
	}
	for _, deletable := range []reference.Name{symRoot, origHead, mainRef, oneLevelRefs} {
		if err := symVal.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpUpdateOperand,
			OriginalName: deletable,
			New:          reference.Delete(),
		}); err != nil {
			t.Fatalf("ValidateOpUpdateOperand Delete(%q) = %v, want nil", deletable, err)
		}
		if err := symVal.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpUpdateTarget,
			OriginalName: deletable,
			TargetName:   deletable,
			New:          reference.Delete(),
		}); err != nil {
			t.Fatalf("ValidateOpUpdateTarget Delete(%q) = %v, want nil", deletable, err)
		}
	}

	// End-to-end WrapValidator under ProfileNativeSymbolicRef:
	// - SetSymbolic(HEAD -> refs/heads/other) with NoDeref + ExpectID(c1) succeeds and stamps Profile = "native-symbolic-ref"
	// - SetDirect fails with ErrInvalidNewValue
	// - SetSymbolic(HEAD -> FOO) fails with ErrInvalidNewValue
	ws := reference.WrapValidator(&minimalStore{
		format: object.SHA1,
		refs: map[string]reference.Ref{
			"HEAD":            {Name: "HEAD", ValidName: head, Value: reference.MustSymbolic(mainRef)},
			"refs/heads/main": {Name: "refs/heads/main", ValidName: mainRef, Value: reference.MustDirect(c1)},
		},
	}, symVal)
	res, err := ws.Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name:    head,
			NoDeref: true,
			Old:     reference.ExpectID(c1),
			New:     reference.SetSymbolic(otherRef),
		}},
	})
	if err != nil || res.Profile != "native-symbolic-ref" {
		t.Fatalf("WrapValidator symbolic-ref HEAD update = (%+v, %v), want Profile=native-symbolic-ref", res, err)
	}
	if _, err := ws.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: head, NoDeref: true, New: reference.SetDirect(c1)}},
	}); !errors.Is(err, reference.ErrInvalidNewValue) {
		t.Fatalf("WrapValidator symbolic-ref SetDirect = %v, want ErrInvalidNewValue", err)
	}
	if _, err := ws.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: head, NoDeref: true, New: reference.SetSymbolic(upperFoo)}},
	}); !errors.Is(err, reference.ErrInvalidNewValue) {
		t.Fatalf("WrapValidator symbolic-ref HEAD -> FOO = %v, want ErrInvalidNewValue", err)
	}
	if _, err := ws.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: head, NoDeref: true, New: reference.Delete()}},
	}); !errors.Is(err, reference.ErrInvalidNewValue) {
		t.Fatalf("WrapValidator symbolic-ref Delete(HEAD) = %v, want ErrInvalidNewValue", err)
	}
	wsWithSymToHead := reference.WrapValidator(&minimalStore{
		format: object.SHA1,
		refs: map[string]reference.Ref{
			"HEAD":            {Name: "HEAD", ValidName: head, Value: reference.MustDirect(c1)},
			"SYMBOLIC_REF":    {Name: "SYMBOLIC_REF", ValidName: symRoot, Value: reference.MustSymbolic(head)},
			"refs/heads/main": {Name: "refs/heads/main", ValidName: mainRef, Value: reference.MustDirect(c1)},
		},
	}, symVal)
	if _, err := wsWithSymToHead.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: symRoot, NoDeref: false, New: reference.Delete()}},
	}); !errors.Is(err, reference.ErrInvalidNewValue) {
		t.Fatalf("WrapValidator symbolic-ref Delete(SYMBOLIC_REF -> HEAD) = %v, want ErrInvalidNewValue", err)
	}
	if _, err := wsWithSymToHead.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: symRoot, NoDeref: true, New: reference.Delete()}},
	}); err != nil {
		t.Fatalf("WrapValidator symbolic-ref Delete(SYMBOLIC_REF, NoDeref) = %v, want nil", err)
	}
}

func TestRequireHeldObjectsPeeledAndReaderErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	blobObj, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("payload"))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	missingID, err := object.ParseID(object.SHA1, strings.Repeat("a", 40))
	if err != nil {
		t.Fatalf("ParseID: %v", err)
	}
	secondBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("second"))
	if err != nil {
		t.Fatalf("NewBlob second: %v", err)
	}
	objs := stubObjectReader{
		blobObj.ID():    blobObj,
		secondBlob.ID(): secondBlob,
	}

	heldVal := refpolicy.NewValidator(refpolicy.Options{
		Profile:            refpolicy.ProfileStrict,
		Objects:            objs,
		RequireHeldObjects: true,
	})
	unheldNatVal := refpolicy.NewValidator(refpolicy.Options{
		Profile:            refpolicy.ProfileNativeUpdateRef,
		Objects:            objs,
		RequireHeldObjects: false,
	})
	mainBranch := refpolicy.MustName("refs/heads/main")
	// When RequireHeldObjects is false, missing target object is admitted; present non-commit with zero TargetName reports OriginalName.
	if err := unheldNatVal.Validate(ctx, reference.ValidationRequest{
		Op:           reference.ValidateOpUpdateTarget,
		OriginalName: mainBranch,
		New:          reference.SetDirect(missingID),
	}); err != nil {
		t.Fatalf("RequireHeldObjects=false missing object = %v, want nil", err)
	}
	var zeroTgtErr *reference.InvalidNewValueError
	if err := unheldNatVal.Validate(ctx, reference.ValidationRequest{
		Op:           reference.ValidateOpUpdateTarget,
		OriginalName: mainBranch,
		New:          reference.SetDirect(blobObj.ID()),
	}); !errors.As(err, &zeroTgtErr) || zeroTgtErr.Name != mainBranch {
		t.Fatalf("zero TargetName non-commit error = %v (%+v), want InvalidNewValueError on %q", err, zeroTgtErr, mainBranch)
	}
	tagRef := refpolicy.MustName("refs/tags/v1")

	badPeeled, err := reference.NewDirectPeeled(blobObj.ID(), missingID)
	if err != nil {
		t.Fatalf("NewDirectPeeled: %v", err)
	}
	if err := heldVal.Validate(ctx, reference.ValidationRequest{
		Op:           reference.ValidateOpUpdateTarget,
		OriginalName: tagRef,
		TargetName:   tagRef,
		New:          reference.SetValue(badPeeled),
	}); !errors.Is(err, reference.ErrInvalidNewValue) {
		t.Fatalf("missing peeled object = %v, want ErrInvalidNewValue", err)
	}
	if err := heldVal.Validate(ctx, reference.ValidationRequest{
		Op:              reference.ValidateOpUpdateTarget,
		OriginalName:    tagRef,
		TargetName:      tagRef,
		New:             reference.SetValue(badPeeled),
		SkipObjectCheck: true,
	}); err != nil {
		t.Fatalf("SkipObjectCheck with missing peeled object = %v, want nil", err)
	}

	okPeeled, err := reference.NewDirectPeeled(blobObj.ID(), secondBlob.ID())
	if err != nil {
		t.Fatalf("NewDirectPeeled ok: %v", err)
	}
	if err := heldVal.Validate(ctx, reference.ValidationRequest{
		Op:           reference.ValidateOpUpdateTarget,
		OriginalName: tagRef,
		TargetName:   tagRef,
		New:          reference.SetValue(okPeeled),
	}); err != nil {
		t.Fatalf("present peeled object = %v, want nil", err)
	}

	// Reader error mappings: object.ErrStorageFailure -> reference.ErrStorageFailure,
	// context errors & reference errors pass through, other errors -> reference.ErrCorrupt.
	mainRef := refpolicy.MustName("refs/heads/main")
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{
			name: "ObjectStorageFailure",
			err:  &object.StorageFailureError{ID: blobObj.ID(), Location: "pack", Cause: errors.New("disk io")},
			want: reference.ErrStorageFailure,
		},
		{
			name: "ContextCanceled",
			err:  context.Canceled,
			want: context.Canceled,
		},
		{
			name: "ContextDeadlineExceeded",
			err:  context.DeadlineExceeded,
			want: context.DeadlineExceeded,
		},
		{
			name: "ReferenceStorageFailurePassthrough",
			err:  &reference.StorageFailureError{Path: "obj", Op: "read", Err: errors.New("io")},
			want: reference.ErrStorageFailure,
		},
		{
			name: "ReferenceCorruptPassthrough",
			err:  &reference.CorruptError{Location: "obj", Detail: "corrupt"},
			want: reference.ErrCorrupt,
		},
		{
			name: "MalformedObjectMapsToCorrupt",
			err:  &object.MalformedObjectError{ID: blobObj.ID(), Field: "tree", Detail: "bad hex"},
			want: reference.ErrCorrupt,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := refpolicy.NewValidator(refpolicy.Options{
				Profile: refpolicy.ProfileStrict,
				Objects: errObjectReader{err: tc.err},
			})
			got := v.Validate(ctx, reference.ValidationRequest{
				Op:           reference.ValidateOpUpdateTarget,
				OriginalName: mainRef,
				TargetName:   mainRef,
				New:          reference.SetDirect(blobObj.ID()),
			})
			if !errors.Is(got, tc.want) {
				t.Fatalf("Validate() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIsProtectedMetadataPathAndComputeFootprint(t *testing.T) {
	t.Parallel()

	for _, unprotected := range []string{
		"",
		"HEAD",
		"ORIG_HEAD",
		"CHERRY_PICK_HEAD",
		"REVERT_HEAD",
		"AUTO_MERGE",
		"BISECT_EXPECTED_REV",
		"refs/heads/main",
		"refs/tags/v1.0",
		"refs/worktree/foo",
		"FOO",
		"foo",
		"SYMBOLIC_REF",
	} {
		if refpolicy.IsProtectedMetadataPath(unprotected) {
			t.Fatalf("IsProtectedMetadataPath(%q) = true, want false", unprotected)
		}
	}

	for _, protected := range []string{
		"config",
		"packed-refs",
		"index",
		"shallow",
		"FETCH_HEAD",
		"MERGE_HEAD",
		"locked",
		"BISECT_LOG",
		"commondir",
		"gitdir",
		"description",
		"logs",
		"objects",
		"hooks",
		"info",
		"worktrees",
		"objects/info/alternates",
		"worktrees/wt1/HEAD",
		"worktrees/wt1/config",
		"main-worktree/HEAD",
		"heads/main",
	} {
		if !refpolicy.IsProtectedMetadataPath(protected) {
			t.Fatalf("IsProtectedMetadataPath(%q) = false, want true", protected)
		}
	}

	c1, err := object.ParseID(object.SHA1, strings.Repeat("2", 40))
	if err != nil {
		t.Fatalf("ParseID: %v", err)
	}
	mainRef := refpolicy.MustName("refs/heads/main")
	headRef := refpolicy.MustName("HEAD")
	cfgName := reference.RawName("config")
	altName := reference.RawName("objects/info/alternates")

	fp := refpolicy.ComputeFootprint([]reference.Update{
		{Name: mainRef, New: reference.SetDirect(c1)},
		{Name: headRef, New: reference.SetSymbolic(mainRef)},
		{Name: cfgName, New: reference.Delete()},
		{Name: altName, New: reference.Unchanged()},
	})
	if len(fp) != 4 {
		t.Fatalf("len(ComputeFootprint) = %d, want 4", len(fp))
	}
	if fp[0].Original != mainRef || fp[0].Target != mainRef || fp[0].Value != reference.MustDirect(c1) || fp[0].Deleted || fp[0].Unchanged || fp[0].NonReferenceMetadata {
		t.Fatalf("fp[0] = %+v", fp[0])
	}
	if fp[1].Original != headRef || fp[1].Value != reference.MustSymbolic(mainRef) || fp[1].NonReferenceMetadata {
		t.Fatalf("fp[1] = %+v", fp[1])
	}
	if fp[2].Original != cfgName || !fp[2].Deleted || fp[2].Unchanged || !fp[2].NonReferenceMetadata {
		t.Fatalf("fp[2] = %+v", fp[2])
	}
	if fp[3].Original != altName || fp[3].Deleted || !fp[3].Unchanged || !fp[3].NonReferenceMetadata {
		t.Fatalf("fp[3] = %+v", fp[3])
	}
}

func TestValidateOpHistoryMetadataAuthorityAndEachLookupValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	c1, err := object.ParseID(object.SHA1, strings.Repeat("1", 40))
	if err != nil {
		t.Fatalf("ParseID: %v", err)
	}
	ident := object.Identity{
		Name:  "Author",
		Email: "author@example.com",
		When:  object.RecordedTime{Seconds: 1700000300, OffsetMinutes: 0},
	}
	natNoMeta := refpolicy.NewValidator(refpolicy.NativeUpdateRefOptions())
	natWithMeta := refpolicy.NewValidator(refpolicy.Options{
		Profile:            refpolicy.ProfileNativeUpdateRef,
		AllowMetadataPaths: true,
	})

	protected := []string{
		"config",
		"shallow",
		"index",
		"FETCH_HEAD",
		"objects/info/alternates",
	}
	mainRef := refpolicy.MustName("refs/heads/main")
	ext := &externalFullStore{
		minimalStore: &minimalStore{
			format: object.SHA1,
			refs: map[string]reference.Ref{
				mainRef.String():       {Name: mainRef.String(), ValidName: mainRef, Value: reference.MustDirect(c1)},
				"FOO":                  {Name: "FOO", ValidName: reference.RawName("FOO"), Value: reference.MustDirect(c1)},
				"refs/heads/bad..name": {Name: "refs/heads/bad..name", ValidName: reference.RawName("refs/heads/bad..name"), Value: reference.MustDirect(c1)},
			},
		},
		logs: map[string][]reflog.Entry{},
	}
	wsNoMeta := reference.WrapValidator(ext, natNoMeta)
	hsNoMeta, _ := reference.UnwrapAs[reflog.Store](wsNoMeta)

	for _, raw := range protected {
		n := reference.RawName(raw)
		if err := natNoMeta.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpLookup,
			OriginalName: n,
		}); err != nil {
			t.Fatalf("ValidateOpLookup(%q) without AllowMetadataPaths = %v, want nil", raw, err)
		}
		if err := natNoMeta.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpHistory,
			OriginalName: n,
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("ValidateOpHistory(%q) without AllowMetadataPaths = %v, want ErrInvalidName", raw, err)
		}
		if err := natWithMeta.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpHistory,
			OriginalName: n,
		}); err != nil {
			t.Fatalf("ValidateOpHistory(%q) with AllowMetadataPaths = %v, want nil", raw, err)
		}

		if _, err := hsNoMeta.DeleteHistory(ctx, reflog.DeleteRequest{
			Name:      n,
			RemoveAll: true,
			DeleteRef: true,
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("DeleteHistory(%q) without AllowMetadataPaths = %v, want ErrInvalidName", raw, err)
		}
		if _, err := hsNoMeta.TransferHistory(ctx, reflog.TransferRequest{
			Source:      n,
			Destination: mainRef,
			Committer:   ident,
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("TransferHistory(Source=%q) without AllowMetadataPaths = %v, want ErrInvalidName", raw, err)
		}
		if _, err := hsNoMeta.TransferHistory(ctx, reflog.TransferRequest{
			Source:      mainRef,
			Destination: n,
			Committer:   ident,
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("TransferHistory(Destination=%q) without AllowMetadataPaths = %v, want ErrInvalidName", raw, err)
		}
		if err := hsNoMeta.AppendHistory(ctx, reflog.AppendRequest{
			Name:      n,
			NewID:     c1,
			Committer: ident,
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("AppendHistory(%q) without AllowMetadataPaths = %v, want ErrInvalidName", raw, err)
		}
		if err := hsNoMeta.ImportHistory(ctx, n, nil); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("ImportHistory(%q) without AllowMetadataPaths = %v, want ErrInvalidName", raw, err)
		}
	}

	wsStrict := reference.WrapValidator(ext, refpolicy.NewValidator(refpolicy.DefaultOptions()))
	seen := make(map[string]reference.Ref)
	if err := wsStrict.Each(ctx, "", func(r reference.Ref) error {
		seen[r.Name] = r
		return nil
	}); err != nil {
		t.Fatalf("wsStrict.Each: %v", err)
	}
	if _, ok := seen["FOO"]; ok {
		t.Fatalf("wsStrict.Each unexpectedly included non-member FOO: %+v", seen["FOO"])
	}
	badRef, ok := seen["refs/heads/bad..name"]
	if !ok || !badRef.Broken || !badRef.ValidName.IsZero() || !badRef.Value.IsZero() {
		t.Fatalf("wsStrict.Each[refs/heads/bad..name] = %+v (ok=%v), want Broken=true with zero ValidName/Value", badRef, ok)
	}
	mainScanned, ok := seen[mainRef.String()]
	if !ok || mainScanned.Broken || mainScanned.ValidName != mainRef || mainScanned.Value.TargetID() != c1 {
		t.Fatalf("wsStrict.Each[main] = %+v (ok=%v), want valid ref", mainScanned, ok)
	}
}

func TestOptInSymrefDecoratorWithRefpolicy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	src := refpolicy.MustName("refs/heads/main")
	dst := refpolicy.MustName("refs/heads/trunk")
	head := refpolicy.MustName("HEAD")
	badFoo := reference.MustNewName("FOO")
	c1, _ := object.ParseID(object.SHA1, strings.Repeat("1", 40))
	ident := object.Identity{Name: "Ada", Email: "ada@example.com"}
	ident.When.Seconds = 500

	spy := &spySymrefHistoryStore{
		minimalStore: &minimalStore{
			format: object.SHA1,
			refs: map[string]reference.Ref{
				"HEAD":            {Name: "HEAD", ValidName: head, Value: reference.MustSymbolic(src)},
				"refs/heads/main": {Name: "refs/heads/main", ValidName: src, Value: reference.MustDirect(c1)},
			},
		},
		logs: map[string][]reflog.Entry{},
	}
	defVal := refpolicy.NewValidator(refpolicy.DefaultOptions())
	ws := reference.WrapValidator(spy, defVal)
	if _, err := reflog.Update(ctx, ws, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: src,
			Old:  reference.ExpectID(c1),
			New:  reference.SetDirect(c1),
			Log:  opt.Of(reflog.Input{Committer: ident, Message: "commit"}),
		}},
	}); err != nil {
		t.Fatalf("ws.Update(main) zero-option: %v", err)
	}
	if slices.Contains(spy.lookups, "HEAD") {
		t.Fatalf("zero-option WrapValidator unexpectedly looked up HEAD: %v", spy.lookups)
	}

	lt, ok := reference.UnwrapAs[reflog.Transferrer](ws)
	if !ok {
		t.Fatalf("UnwrapAs[Transferrer](ws) = false")
	}
	if _, err := lt.TransferHistory(ctx, reflog.TransferRequest{
		Source:      src,
		Destination: dst,
		Committer:   ident,
		Message:     "",
	}); err != nil {
		t.Fatalf("lt.TransferHistory(empty Message): %v", err)
	}
	if spy.lastTransfer.Message != "" {
		t.Fatalf("delegated TransferRequest.Message = %q, want verbatim empty string", spy.lastTransfer.Message)
	}

	if _, err := reflog.Update(cancelledCtx, ws, reflog.Batch{
		TrackedSymref: opt.Of(badFoo),
		Updates:       []reflog.BatchUpdate{{Name: src, New: reference.SetDirect(c1)}},
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("cancelled Update(bad TrackedSymref) = %v, want ErrInvalidName", err)
	}
	if _, err := lt.TransferHistory(cancelledCtx, reflog.TransferRequest{
		Source:         src,
		Destination:    dst,
		RetargetSymref: opt.Of(badFoo),
		Committer:      ident,
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("cancelled TransferHistory(bad RetargetSymref) = %v, want ErrInvalidName", err)
	}
}

func TestValidatorRapidProperties(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	blobObj, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("rapid"))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	objs := stubObjectReader{blobObj.ID(): blobObj}

	rapid.Check(t, func(t *rapid.T) {
		rawSrc := rapid.OneOf(
			rapid.Just("HEAD"),
			rapid.Just("ORIG_HEAD"),
			rapid.Just("SYMBOLIC_REF"),
			rapid.Just("FOO"),
			rapid.Just("foo"),
			rapid.Just("refs/heads/main"),
			rapid.Just("refs/tags/v1"),
			rapid.Just("refs/custom"),
			rapid.Just("config"),
			rapid.Just("packed-refs"),
			rapid.Just("FETCH_HEAD"),
			rapid.Just("objects/info/alternates"),
			rapid.Just("worktrees/wt1/HEAD"),
			rapid.Just("main-worktree/HEAD"),
			rapid.Just("refs/heads/bad..name"),
			rapid.Just("@"),
			rapid.String(),
		).Draw(t, "rawSrc")
		rawTgt := rapid.OneOf(
			rapid.Just("refs/heads/main"),
			rapid.Just("refs/tags/v1"),
			rapid.Just("refs/custom"),
			rapid.Just("ORIG_HEAD"),
			rapid.Just("FOO"),
			rapid.Just("foo"),
			rapid.Just("config"),
			rapid.Just("objects/info/alternates"),
			rapid.Just("@"),
			rapid.String(),
		).Draw(t, "rawTgt")
		allowMeta := rapid.Bool().Draw(t, "allowMeta")

		srcName := reference.RawName(rawSrc)
		tgtName := reference.RawName(rawTgt)

		// Property 1: IsValidRefName implies !IsProtectedMetadataPath.
		if refpolicy.IsValidRefName(rawSrc) && refpolicy.IsProtectedMetadataPath(rawSrc) {
			t.Fatalf("valid ref name %q classified as protected metadata", rawSrc)
		}

		// Property 2: ComputeFootprint marks NonReferenceMetadata iff IsProtectedMetadataPath.
		fp := refpolicy.ComputeFootprint([]reference.Update{{Name: srcName, New: reference.Delete()}})
		if fp[0].NonReferenceMetadata != refpolicy.IsProtectedMetadataPath(rawSrc) || !fp[0].Deleted {
			t.Fatalf("ComputeFootprint(%q) = %+v", rawSrc, fp[0])
		}

		// Property 3: ProfileStrict lookup admits iff IsValidRefName.
		strictVal := refpolicy.NewValidator(refpolicy.Options{Profile: refpolicy.ProfileStrict, Objects: objs})
		lErr := strictVal.Validate(ctx, reference.ValidationRequest{Op: reference.ValidateOpLookup, OriginalName: srcName})
		if (lErr == nil) != refpolicy.IsValidRefName(rawSrc) {
			t.Fatalf("ProfileStrict Lookup(%q) err=%v != IsValidRefName", rawSrc, lErr)
		}

		// Property 4: Native profiles lookup admit iff IsValidNativeRefSyntax(raw, true).
		for _, prof := range []refpolicy.Profile{refpolicy.ProfileNativeUpdateRef, refpolicy.ProfileNativeSymbolicRef} {
			nv := refpolicy.NewValidator(refpolicy.Options{Profile: prof, AllowMetadataPaths: allowMeta})
			nlErr := nv.Validate(ctx, reference.ValidationRequest{Op: reference.ValidateOpLookup, OriginalName: srcName})
			if (nlErr == nil) != refpolicy.IsValidNativeRefSyntax(rawSrc, true) {
				t.Fatalf("%s Lookup(%q) err=%v != IsValidNativeRefSyntax", prof, rawSrc, nlErr)
			}
			nhErr := nv.Validate(ctx, reference.ValidationRequest{Op: reference.ValidateOpHistory, OriginalName: srcName})
			wantHistOK := refpolicy.IsValidNativeRefSyntax(rawSrc, true) && (allowMeta || !refpolicy.IsProtectedMetadataPath(rawSrc))
			if (nhErr == nil) != wantHistOK {
				t.Fatalf("%s History(%q, allowMeta=%v) err=%v, want ok=%v", prof, rawSrc, allowMeta, nhErr, wantHistOK)
			}
		}

		// Property 5: ProfileNativeSymbolicRef symbolic update admission exact formula.
		symVal := refpolicy.NewValidator(refpolicy.Options{
			Profile:            refpolicy.ProfileNativeSymbolicRef,
			AllowMetadataPaths: allowMeta,
		})
		symErr := symVal.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpUpdateOperand,
			OriginalName: srcName,
			New:          reference.SetSymbolic(tgtName),
		})
		_, innerSrc, _ := refpolicy.StripWorktreeQualification(rawSrc)
		wantSymOK := refpolicy.IsValidNativeRefSyntax(rawSrc, true) &&
			(allowMeta || !refpolicy.IsProtectedMetadataPath(rawSrc)) &&
			(innerSrc != "HEAD" || strings.HasPrefix(rawTgt, "refs/")) &&
			refpolicy.IsValidNativeRefSyntax(rawTgt, true) &&
			(allowMeta || !refpolicy.IsProtectedMetadataPath(rawTgt))
		if (symErr == nil) != wantSymOK {
			t.Fatalf("ProfileNativeSymbolicRef(%q -> %q, allowMeta=%v) err=%v, want ok=%v", rawSrc, rawTgt, allowMeta, symErr, wantSymOK)
		}
	})
}
