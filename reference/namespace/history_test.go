package namespace_test

import (
	"context"
	"errors"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/namespace"
	"github.com/greatliontech/git-go/reference/reflog"
	"slices"
	"strings"
	"testing"
)

func TestTenantValidatorRawStoreCapabilitiesAndRetry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id1 := testSHA1ID(0x21)
	id2 := testSHA1ID(0x22)
	id3 := testSHA1ID(0x23)

	// 1. Capability fidelity: reflog.Reader-only store exposes reflog.Reader but NOT
	// reflog.Store, reflog.Appender, PropertyReporter, or ObjectIndexReader.
	roCore := newTestFakeCore(object.SHA1, reference.StoreProperties{})
	roNS := namespace.Wrap(&historyReaderOnlyStore{core: roCore}, namespace.MustNewPrefix("tenants/ro"))
	if _, ok := reference.UnwrapAs[reflog.Reader](roNS); !ok {
		t.Fatalf("reflog.Reader missing on historyReaderOnlyStore")
	}
	if _, ok := reference.UnwrapAs[reflog.Store](roNS); ok {
		t.Fatalf("reflog.Store unexpectedly exposed on historyReaderOnlyStore")
	}
	if _, ok := reference.UnwrapAs[reflog.Appender](roNS); ok {
		t.Fatalf("reflog.Appender unexpectedly exposed on historyReaderOnlyStore")
	}
	if _, ok := reference.UnwrapAs[reference.PropertyReporter](roNS); ok {
		t.Fatalf("PropertyReporter unexpectedly exposed on historyReaderOnlyStore")
	}
	if _, ok := reference.UnwrapAs[reference.ObjectIndexReader](roNS); ok {
		t.Fatalf("ObjectIndexReader unexpectedly exposed on historyReaderOnlyStore")
	}

	// 2. Tenant-space Validator, WithValidator(nil) retaining prefix, CompareResolvedOnNoDeref,
	// NonReferenceMetadata, and RawStore().
	inTenantHead := reference.MustNewName("tenants/acme/HEAD")
	core := newTestFakeCore(object.SHA1, reference.StoreProperties{}, reflog.Properties{
		TrackedSymref:  inTenantHead,
		RetargetSymref: inTenantHead,
	})
	nsBase := namespace.Wrap(&bindableStore{core: core}, namespace.MustNewPrefix("tenants/acme"))

	// In-namespace TrackedSymref & RetargetSymref are projected to tenant-relative "HEAD".
	logProps, ok := reflog.PropertiesOf(nsBase)
	if !ok || logProps.TrackedSymref != reference.MustNewName("HEAD") || logProps.RetargetSymref != reference.MustNewName("HEAD") {
		t.Fatalf("unexpected projected ReflogProperties: %+v", logProps)
	}

	valNative := tenantPolicyValidator{allowOneLevel: true, compareNoDeref: true, profile: "tenant-native"}
	valStrict := tenantPolicyValidator{allowOneLevel: false, compareNoDeref: false, profile: "tenant-strict"}

	nsNative := nsBase.(reference.ValidatorBindable).WithValidator(valNative)
	if reference.ValidatorOf(nsNative) == nil {
		t.Fatalf("ValidatorOf(nsNative) = nil")
	}
	// WithValidator(nil) clears validator WITHOUT stripping namespace prefix!
	nsCleared := nsNative.(reference.ValidatorBindable).WithValidator(nil)
	if reference.ValidatorOf(nsCleared) != nil {
		t.Fatalf("ValidatorOf(nsCleared) != nil")
	}
	if err := reference.Apply(ctx, nsCleared, reference.Update{
		Name: reference.MustNewName("unrestricted/custom"),
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(id1),
	}); err != nil {
		t.Fatalf("nsCleared Update: %v", err)
	}
	if _, exists := core.refs["tenants/acme/unrestricted/custom"]; !exists {
		t.Fatalf("WithValidator(nil) stripped namespace prefix! refs=%v", core.refs)
	}

	// Write "FOO_META" (non-enumerated metadata) and "HEAD" -> "refs/heads/main" under nsNative.
	mainRef := reference.MustNewName("refs/heads/main")
	headRef := reference.MustNewName("HEAD")
	fooMeta := reference.MustNewName("FOO_META")
	resMeta, err := nsNative.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(id1)},
			{Name: headRef, Old: reference.ExpectNoRef(), New: reference.SetSymbolic(mainRef), NoDeref: true},
			{Name: fooMeta, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
		},
	})
	if err != nil {
		t.Fatalf("nsNative Update: %v", err)
	}
	if resMeta.Profile != "tenant-native" || !resMeta.Effects[2].NonReferenceMetadata {
		t.Fatalf("unexpected Profile/Effects: profile=%q effects=%+v", resMeta.Profile, resMeta.Effects)
	}

	// CompareResolvedOnNoDeref compares ExpectID(id1) against HEAD's resolved target ID!
	if err := reference.Apply(ctx, nsNative, reference.Update{
		Name:    headRef,
		NoDeref: true,
		Old:     reference.ExpectID(id1),
		New:     reference.SetDirect(id3),
	}); err != nil {
		t.Fatalf("CompareResolvedOnNoDeref matching ExpectID failed: %v", err)
	}

	// Under nsStrict, "FOO_META" is omitted from Each and rejected on Lookup, while
	// RawStore() exposes all raw tenant entries without leaking other tenants!
	core.setRaw("tenants/other/refs/heads/secret", reference.SnapshotEntry{Value: reference.MustDirect(id2)})
	nsStrict := nsBase.(reference.ValidatorBindable).WithValidator(valStrict)
	if _, err := nsStrict.Lookup(ctx, fooMeta); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("nsStrict.Lookup(FOO_META) = %v, want ErrInvalidName", err)
	}
	rawView := nsStrict.(reference.RawViewProvider).RawStore()
	var rawNames []string
	if err := rawView.Each(ctx, "", func(r reference.Ref) error {
		rawNames = append(rawNames, r.Name)
		return nil
	}); err != nil {
		t.Fatalf("rawView.Each: %v", err)
	}
	if !slices.Contains(rawNames, "FOO_META") || slices.Contains(rawNames, "tenants/other/refs/heads/secret") {
		t.Fatalf("unexpected rawView.Each names: %v", rawNames)
	}

	// 3. Concurrent CAS retry on custom non-ValidatorBindable provider succeeds when
	// another writer mutates the ref once between snapshot and Update.
	raceCore := newTestFakeCore(object.SHA1, reference.StoreProperties{})
	raceCore.setRaw("tenants/race/refs/heads/main", reference.SnapshotEntry{Value: reference.MustDirect(id1)})
	raceCore.onLock = func(attempt int) {
		if attempt == 1 {
			raceCore.setRaw("tenants/race/refs/heads/main", reference.SnapshotEntry{Value: reference.MustDirect(id2)})
		}
	}
	nsRace := namespace.Wrap(customNonBindableStore{core: raceCore}, namespace.MustNewPrefix("tenants/race"))
	if err := reference.Apply(ctx, nsRace, reference.Update{
		Name: mainRef,
		Old:  reference.ExpectAny(),
		New:  reference.SetDirect(id3),
	}); err != nil {
		t.Fatalf("concurrent CAS retry on custom provider failed: %v", err)
	}
	if v, err := nsRace.Lookup(ctx, mainRef); err != nil || v.TargetID() != id3 {
		t.Fatalf("Lookup after CAS retry = (%v, %v), want %s", v, err, id3)
	}

	// 4. RawStore() preserves StoreIdentity/StoreRegions for self-migration refusal even on
	// pointer stores that allocate fresh instances without StoreIdentityReporter, and never
	// drops sibling bricks on MultiStoreUnwrapper composites!
	ptrCore := newTestFakeCore(object.SHA1, reference.StoreProperties{})
	ptrNS := namespace.Wrap(&pointerStoreWithoutIdentity{core: ptrCore, v: valStrict}, namespace.MustNewPrefix("tenants/ptr"))
	ptrRawNS := ptrNS.(reference.RawViewProvider).RawStore()
	if err := reference.Migrate(ctx, ptrNS, ptrRawNS); !errors.Is(err, reference.ErrMigrationRefused) {
		t.Fatalf("Migrate(ptrNS -> ptrNS.RawStore()) = %v, want ErrMigrationRefused", err)
	}

	privCore := newTestFakeCore(object.SHA1, reference.StoreProperties{})
	sharedCore := newTestFakeCore(object.SHA1, reference.StoreProperties{})
	privCore.setRaw("tenants/comp/refs/heads/priv", reference.SnapshotEntry{Value: reference.MustDirect(id1)})
	sharedCore.setRaw("tenants/comp/refs/heads/shared", reference.SnapshotEntry{Value: reference.MustDirect(id2)})
	compNS := namespace.Wrap(&compositeMultiStore{
		priv:   &bindableStore{core: privCore},
		shared: &bindableStore{core: sharedCore},
	}, namespace.MustNewPrefix("tenants/comp"))
	compRaw := compNS.(reference.RawViewProvider).RawStore()
	var compNames []string
	if err := compRaw.Each(ctx, "", func(r reference.Ref) error {
		compNames = append(compNames, r.Name)
		return nil
	}); err != nil {
		t.Fatalf("compRaw.Each: %v", err)
	}
	if !slices.Equal(compNames, []string{"refs/heads/priv", "refs/heads/shared"}) {
		t.Fatalf("MultiStoreUnwrapper RawStore() dropped child brick! got %v", compNames)
	}

	// 5. Stepwise AtomicPerRef custom provider: no retry after partial commit, caller's
	// original Update preserved in Applied, Outcomes[k].Applied populated, and filesystem-rooted
	// HeldLocks & LockHeldError.Path/Resource scrubbed of namespace prefix!
	stepCore := newTestFakeCore(object.SHA1, reference.StoreProperties{AtomicScope: reference.AtomicPerRef})
	stepCore.setRaw("tenants/step/HEAD", reference.SnapshotEntry{Value: reference.MustSymbolic(reference.MustNewName("tenants/step/refs/heads/main"))})
	stepCore.setRaw("tenants/step/refs/heads/main", reference.SnapshotEntry{Value: reference.MustDirect(id1)})
	stepStore := &stepwiseAtomicPerRefStore{core: stepCore, rootDir: "/srv/repo.git"}
	nsStep := namespace.Wrap(stepStore, namespace.MustNewPrefix("tenants/step"))

	var observedHeld []string
	origU0 := reference.Update{Name: headRef, Old: reference.ExpectID(id1), New: reference.SetDirect(id2)}
	origU1 := reference.Update{Name: reference.MustNewName("refs/heads/second"), Old: reference.ExpectNoRef(), New: reference.SetDirect(id3)}
	stepRes, stepErr := nsStep.Update(ctx, reference.Batch{
		Updates: []reference.Update{origU0, origU1},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			if ev.Phase == reference.PhasePrepared {
				observedHeld = slices.Clone(ev.HeldLocks)
			}
			return nil
		}),
	})
	if stepStore.updateRuns != 1 {
		t.Fatalf("stepwise partial commit retried! updateRuns = %d, want 1", stepStore.updateRuns)
	}
	var stepAE *reference.AlreadyExistsError
	if !errors.As(stepErr, &stepAE) || len(stepAE.Applied) != 1 || stepAE.Applied[0].Name != headRef || stepAE.Applied[0].NoDeref {
		t.Fatalf("stepwise AlreadyExistsError Applied = %+v (%v), want original caller HEAD update", stepAE, stepErr)
	}
	if len(stepRes.Outcomes) != 2 || !stepRes.Outcomes[0].Applied || stepRes.Outcomes[1].Applied {
		t.Fatalf("stepwise BatchResult.Outcomes = %+v, want [Applied=true, Applied=false]", stepRes.Outcomes)
	}
	if len(observedHeld) != 2 || observedHeld[0] != "/srv/repo.git/refs/heads/main.lock" || strings.Contains(observedHeld[0], "tenants/step") {
		t.Fatalf("filesystem-rooted HeldLocks not scrubbed: %v", observedHeld)
	}

	stepStore.failWith = "lock"
	_, lkErr := nsStep.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: mainRef, Old: reference.ExpectAny(), New: reference.SetDirect(id3)}},
	})
	var lhe *reference.LockHeldError
	if !errors.As(lkErr, &lhe) || lhe.Path != "/srv/repo.git/refs/heads/main.lock" || lhe.Resource != "/srv/repo.git/refs/heads/main" || strings.Contains(lhe.Error(), "tenants/step") {
		t.Fatalf("filesystem-rooted LockHeldError not scrubbed: %+v (%v)", lhe, lkErr)
	}

	// 6. Concurrent CAS transition to an out-of-domain symbolic target on custom provider retries
	// unconstrained Delete and DeleteHistory(ExpectedRef: nil) instead of aborting with ErrCorrupt,
	// and maps subOrigIdx on Partial CAS retry exhaustion.
	raceSymCore := newTestFakeCore(object.SHA1, reference.StoreProperties{})
	raceSymCore.setRaw("tenants/racesym/refs/heads/main", reference.SnapshotEntry{Value: reference.MustDirect(id1)})
	raceSymCore.logs["tenants/racesym/refs/heads/main"] = []reflog.Entry{{OldID: reference.NullID(object.SHA1), NewID: id1, Committer: testCommitter(1700000200), Message: "seed"}}
	raceSymCore.onLock = func(attempt int) {
		if attempt == 1 {
			raceSymCore.setRaw("tenants/racesym/refs/heads/main", reference.SnapshotEntry{
				Value: reference.MustSymbolic(reference.MustNewName("tenants/racesym/FOO_META")),
			})
		}
	}
	nsRaceSym := namespace.Wrap(customNonBindableStore{core: raceSymCore}, namespace.MustNewPrefix("tenants/racesym")).(reference.ValidatorBindable).WithValidator(valStrict)
	hsRaceSym, _ := reference.UnwrapAs[reflog.Deleter](nsRaceSym)
	if _, err := hsRaceSym.DeleteHistory(ctx, reflog.DeleteRequest{
		Name:      mainRef,
		RemoveAll: true,
	}); err != nil {
		t.Fatalf("DeleteHistory after concurrent transition to out-of-domain symref = %v, want nil", err)
	}

	raceSymCore.lockTry = 0
	raceSymCore.setRaw("tenants/racesym/refs/heads/main", reference.SnapshotEntry{Value: reference.MustDirect(id1)})
	if err := reference.Apply(ctx, nsRaceSym, reference.Update{
		Name: mainRef,
		Old:  reference.ExpectAny(),
		New:  reference.Delete(),
	}); err != nil {
		t.Fatalf("unconstrained Delete after concurrent transition to out-of-domain symref = %v, want nil", err)
	}

	exhaustCore := newTestFakeCore(object.SHA1, reference.StoreProperties{})
	exhaustCore.setRaw("tenants/exhaust/refs/heads/main", reference.SnapshotEntry{Value: reference.MustDirect(id1)})
	exhaustCore.onLock = func(attempt int) {
		if attempt%2 == 1 {
			exhaustCore.setRaw("tenants/exhaust/refs/heads/main", reference.SnapshotEntry{Value: reference.MustDirect(id2)})
		} else {
			exhaustCore.setRaw("tenants/exhaust/refs/heads/main", reference.SnapshotEntry{
				Value: reference.MustSymbolic(reference.MustNewName("outside/escaped")),
			})
		}
	}
	nsExhaust := namespace.Wrap(customNonBindableStore{core: exhaustCore}, namespace.MustNewPrefix("tenants/exhaust"))
	_, exErr := nsExhaust.Update(ctx, reference.Batch{
		Partial: true,
		Updates: []reference.Update{
			{Name: reference.MustNewName("refs/heads/bad"), Old: reference.ExpectNoRef(), New: reference.SetSymbolic(reference.RawName(""))},
			{Name: mainRef, Old: reference.ExpectAny(), New: reference.SetDirect(id3), NoDeref: true},
		},
	})
	var exLHE *reference.LockHeldError
	if !errors.As(exErr, &exLHE) || exLHE.Index != 1 || exLHE.Name != mainRef {
		t.Fatalf("Partial CAS retry exhaustion LockHeldError = %+v (%v), want Index=1 Name=%q", exLHE, exErr, mainRef)
	}

	// 7. In-namespace symbolic target rejected by tenant Validator preserves validator CorruptError.Detail
	// rather than misreporting "symbolic target outside namespace".
	inDomainBadSym := reference.MustNewName("refs/heads/in-domain-bad-sym")
	core.setRaw("tenants/acme/refs/heads/in-domain-bad-sym", reference.SnapshotEntry{
		Value: reference.MustSymbolic(reference.MustNewName("tenants/acme/FOO_META")),
	})
	_, wovDetailErr := nsStrict.Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name:    inDomainBadSym,
			Old:     reference.ExpectID(id1),
			New:     reference.SetDirect(id2),
			NoDeref: true,
		}},
	})
	var ceWOV *reference.CorruptError
	if !errors.As(wovDetailErr, &ceWOV) || !strings.Contains(ceWOV.Detail, "outside tenant reference domain") || strings.Contains(ceWOV.Detail, "outside namespace") {
		t.Fatalf("WrongOldValue CorruptError detail = %+v (%v), want validator detail", ceWOV, wovDetailErr)
	}
	ltStrict, _ := reference.UnwrapAs[reflog.Transferrer](nsStrict)
	_, trDetailErr := ltStrict.TransferHistory(ctx, reflog.TransferRequest{
		Source:      inDomainBadSym,
		Destination: reference.MustNewName("refs/heads/moved-strict"),
		Committer:   testCommitter(1700000201),
	})
	var ceTr *reference.CorruptError
	if !errors.As(trDetailErr, &ceTr) || !strings.Contains(ceTr.Detail, "outside tenant reference domain") || strings.Contains(ceTr.Detail, "outside namespace") {
		t.Fatalf("TransferHistory CorruptError detail = %+v (%v), want validator detail", ceTr, trDetailErr)
	}

	// 8. ValidatorBindable namespaced BatchUpdater reports ErrInvalidName when TrackedSymref is validator-invalid,
	// and opt.Of(reference.Name{}) disables store-inherited TrackedSymref cleanly!
	buStrict, _ := reference.UnwrapAs[reflog.BatchUpdater](nsStrict)
	if _, err := buStrict.UpdateWithLog(ctx, reflog.Batch{
		TrackedSymref: opt.Of(reference.MustNewName("FOO_META")),
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("nsStrict.UpdateWithLog(validator-invalid TrackedSymref) = %v, want ErrInvalidName", err)
	}
	if _, err := buStrict.UpdateWithLog(ctx, reflog.Batch{
		TrackedSymref: opt.Of(reference.Name{}),
	}); err != nil {
		t.Fatalf("nsStrict.UpdateWithLog(disabled TrackedSymref) = %v, want nil", err)
	}
}
