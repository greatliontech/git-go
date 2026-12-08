package reference_test

import (
	"context"
	"errors"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"pgregory.net/rapid"
	"strings"
	"testing"
)

func TestMigrateStoreOverlapAndNonComparableStores(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id1 := mustID(t, object.SHA1, '1')
	mainRef := reference.MustNewName("refs/heads/main")

	privA := &fakeDecStore{format: object.SHA1, refs: map[string]reference.Value{}}
	privB := &fakeDecStore{format: object.SHA1, refs: map[string]reference.Value{}}
	shared1 := &fakeDecStore{format: object.SHA1, refs: map[string]reference.Value{"refs/heads/main": reference.MustDirect(id1)}}
	shared2 := &fakeDecStore{format: object.SHA1, refs: map[string]reference.Value{}}
	sha256Store := &fakeDecStore{format: object.SHA256, refs: map[string]reference.Value{}}
	invalidFmtStore := &fakeDecStore{refs: map[string]reference.Value{}}

	// ValidateMigrateEndpoints: nil, same store, invalid/mismatched format, and valid pair.
	if err := reference.ValidateMigrateEndpoints(nil, privA); !errors.Is(err, reference.ErrMigrationRefused) {
		t.Fatalf("ValidateMigrateEndpoints(nil, dst) = %v, want ErrMigrationRefused", err)
	}
	if err := reference.ValidateMigrateEndpoints(privA, nil); !errors.Is(err, reference.ErrMigrationRefused) {
		t.Fatalf("ValidateMigrateEndpoints(src, nil) = %v, want ErrMigrationRefused", err)
	}
	if err := reference.ValidateMigrateEndpoints(privA, privA); !errors.Is(err, reference.ErrMigrationRefused) {
		t.Fatalf("ValidateMigrateEndpoints(same, same) = %v, want ErrMigrationRefused", err)
	}
	if err := reference.ValidateMigrateEndpoints(privA, sha256Store); !errors.Is(err, reference.ErrMigrationRefused) {
		t.Fatalf("ValidateMigrateEndpoints(SHA1, SHA256) = %v, want ErrMigrationRefused", err)
	}
	if err := reference.ValidateMigrateEndpoints(invalidFmtStore, invalidFmtStore); !errors.Is(err, reference.ErrMigrationRefused) {
		t.Fatalf("ValidateMigrateEndpoints(invalid format) = %v, want ErrMigrationRefused", err)
	}
	if err := reference.ValidateMigrateEndpoints(privA, privB); err != nil {
		t.Fatalf("ValidateMigrateEndpoints(disjoint SHA1) = %v, want nil", err)
	}

	multiA := &multiFullStore{format: object.SHA1, children: []reference.Store{privA, shared1}}
	multiBSharingChild := &multiFullStore{format: object.SHA1, children: []reference.Store{privB, shared1}}
	multiDisjoint := &multiFullStore{format: object.SHA1, children: []reference.Store{privB, shared2}}

	// MultiStoreUnwrapper overlapping one of its child stores (both directions, and through StoreDecorator).
	if err := reference.Migrate(ctx, multiA, shared1); !errors.Is(err, reference.ErrMigrationRefused) {
		t.Fatalf("Migrate(multi, child) = %v, want ErrMigrationRefused", err)
	}
	if err := reference.Migrate(ctx, privA, multiA); !errors.Is(err, reference.ErrMigrationRefused) {
		t.Fatalf("Migrate(child, multi) = %v, want ErrMigrationRefused", err)
	}
	if err := reference.Migrate(
		ctx,
		&reference.StoreDecorator{Base: multiA},
		&reference.StoreDecorator{Base: shared1},
	); !errors.Is(err, reference.ErrMigrationRefused) {
		t.Fatalf("Migrate(decorated multi, decorated child) = %v, want ErrMigrationRefused", err)
	}

	// Two MultiStoreUnwrapper views sharing one common child store.
	if err := reference.Migrate(ctx, multiA, multiBSharingChild); !errors.Is(err, reference.ErrMigrationRefused) {
		t.Fatalf("Migrate(multiA, multiBSharingChild) = %v, want ErrMigrationRefused", err)
	}

	// Duplicate MultiStoreUnwrapper handles with distinct child pointers but identical composite StoreIdentity.
	dupID := reference.StoreIDFrom("gitdir:/repo")
	dupHandle1 := &multiFullStore{format: object.SHA1, children: []reference.Store{privA, shared1}, idTok: dupID}
	dupHandle2 := &multiFullStore{format: object.SHA1, children: []reference.Store{privB, shared2}, idTok: dupID}
	if err := reference.Migrate(ctx, dupHandle1, dupHandle2); !errors.Is(err, reference.ErrMigrationRefused) {
		t.Fatalf("Migrate(duplicate composite StoreIdentity handles) = %v, want ErrMigrationRefused", err)
	}

	// Disjoint MultiStoreUnwrapper views succeed.
	if err := reference.Migrate(ctx, multiA, multiDisjoint); err != nil {
		t.Fatalf("Migrate(multiA, multiDisjoint) failed: %v", err)
	}

	// Non-comparable value Stores never panic in Migrate.
	valSrc := nonComparableValueStore{
		format: object.SHA1,
		refs:   map[string]reference.Value{"refs/heads/main": reference.MustDirect(id1)},
		notes:  []string{"src"},
	}
	valDst := nonComparableValueStore{
		format: object.SHA1,
		refs:   map[string]reference.Value{},
		notes:  []string{"dst"},
	}
	if err := reference.Migrate(ctx, valSrc, valDst); err != nil {
		t.Fatalf("Migrate(non-comparable value stores) failed: %v", err)
	}
	if got, lErr := valDst.Lookup(ctx, mainRef); lErr != nil || got.TargetID() != id1 {
		t.Fatalf("valDst Lookup after Migrate = (%v, %v), want %s", got, lErr, id1)
	}
	if err := reference.Migrate(ctx, valSrc, valSrc); err != nil {
		t.Fatalf("Migrate(non-comparable value store without comparable identity) = %v, want nil without panic", err)
	}

	// Non-comparable value Stores reporting a shared StoreID refuse self-migration.
	sharedTok := reference.StoreIDFrom(new(int))
	valView1 := nonComparableValueStore{format: object.SHA1, refs: map[string]reference.Value{}, idTok: sharedTok}
	valView2 := nonComparableValueStore{format: object.SHA1, refs: map[string]reference.Value{}, idTok: sharedTok}
	if err := reference.Migrate(ctx, valView1, valView2); !errors.Is(err, reference.ErrMigrationRefused) {
		t.Fatalf("Migrate(value stores sharing StoreIdentity) = %v, want ErrMigrationRefused", err)
	}

	// Value Store whose static type has only any/pointer fields (struct{ v any }{v: []int{1}})
	// and does NOT implement StoreIdentityReporter never panics in Migrate, SameUnderlyingStore, or ResolveSlotIdentity.
	dynUncomp1 := dynUncomparableRefStore{inner: shared1, payload: []int{1}}
	dynUncomp2 := dynUncomparableRefStore{inner: shared2, payload: []int{1}}
	if err := reference.Migrate(ctx, dynUncomp1, dynUncomp2); err != nil {
		t.Fatalf("Migrate(dynamically uncomparable value store) = %v, want nil without panic", err)
	}
	if reference.SameUnderlyingStore(dynUncomp1, dynUncomp1) {
		t.Fatal("expected dynamically uncomparable store without StoreIdentityReporter to report false in SameUnderlyingStore")
	}
	if slot := reference.ResolveSlotIdentity(dynUncomp1, "HEAD"); slot.Store.IsSet() || slot.FullName != "HEAD" {
		t.Fatalf("ResolveSlotIdentity(dynamically uncomparable store) = %+v, want unset Store and FullName=HEAD", slot)
	}
}

type dynUncomparableRefStore struct {
	inner   reference.Store
	payload any
}

func (s dynUncomparableRefStore) Format() object.Format { return s.inner.Format() }
func (s dynUncomparableRefStore) Lookup(ctx context.Context, n reference.Name) (reference.Value, error) {
	return s.inner.Lookup(ctx, n)
}
func (s dynUncomparableRefStore) Each(ctx context.Context, p string, fn func(reference.Ref) error) error {
	return s.inner.Each(ctx, p, fn)
}
func (s dynUncomparableRefStore) Update(ctx context.Context, b reference.Batch) (reference.BatchResult, error) {
	return s.inner.Update(ctx, b)
}

type peeledOnlyInEachPeeledStore struct {
	format object.Format
	unpeel map[string]reference.Value
	peeled map[string]reference.Value
}

func (s *peeledOnlyInEachPeeledStore) Format() object.Format { return s.format }
func (s *peeledOnlyInEachPeeledStore) Lookup(_ context.Context, n reference.Name) (reference.Value, error) {
	v, ok := s.unpeel[n.String()]
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: n}
	}
	return v, nil
}
func (s *peeledOnlyInEachPeeledStore) Each(_ context.Context, prefix string, fn func(reference.Ref) error) error {
	for k, v := range s.unpeel {
		if strings.HasPrefix(k, prefix) {
			if err := fn(reference.Ref{Name: k, ValidName: reference.RawName(k), Value: v}); err != nil {
				return err
			}
		}
	}
	return nil
}
func (s *peeledOnlyInEachPeeledStore) EachPeeled(_ context.Context, prefix string, fn func(reference.Ref) error) error {
	for k, v := range s.peeled {
		if strings.HasPrefix(k, prefix) {
			if err := fn(reference.Ref{Name: k, ValidName: reference.RawName(k), Value: v}); err != nil {
				return err
			}
		}
	}
	return nil
}
func (s *peeledOnlyInEachPeeledStore) Update(context.Context, reference.Batch) (reference.BatchResult, error) {
	return reference.BatchResult{}, nil
}

func TestMigratePrefersPeeledScanner(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tagID := mustID(t, object.SHA1, 'a')
	commitID := mustID(t, object.SHA1, 'b')
	tagRef := reference.MustNewName("refs/tags/v1.0.0")
	peeledVal, err := reference.NewDirectPeeled(tagID, commitID)
	if err != nil {
		t.Fatalf("NewDirectPeeled: %v", err)
	}

	src := &peeledOnlyInEachPeeledStore{
		format: object.SHA1,
		unpeel: map[string]reference.Value{"refs/tags/v1.0.0": reference.MustDirect(tagID)},
		peeled: map[string]reference.Value{"refs/tags/v1.0.0": peeledVal},
	}
	dst := nonComparableValueStore{
		format: object.SHA1,
		refs:   map[string]reference.Value{},
	}
	if err := reference.Migrate(ctx, &reference.StoreDecorator{Base: src}, dst); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	got, err := dst.Lookup(ctx, tagRef)
	if err != nil {
		t.Fatalf("dst.Lookup: %v", err)
	}
	if got.TargetID() != tagID {
		t.Fatalf("TargetID = %s, want %s", got.TargetID(), tagID)
	}
	if gotPeeled, ok := got.PeeledID(); !ok || gotPeeled != commitID {
		t.Fatalf("PeeledID = (%s, %v), want (%s, true)", gotPeeled, ok, commitID)
	}
}

func TestRenameCopyPropertiesAndRapidProperties(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := mustID(t, object.SHA1, '1')
	c2 := mustID(t, object.SHA1, '2')
	head := reference.MustNewName("HEAD")
	mainRef := reference.MustNewName("refs/heads/main")
	nextRef := reference.MustNewName("refs/heads/next")
	copyRef := reference.MustNewName("refs/heads/copy")

	t1 := reference.TransitionCrossStackSwap
	t2 := reference.RefusedTransition("other")
	ps := &staticPropsStore{props: reference.StoreProperties{
		AtomicScope:        reference.AtomicWholeStore,
		ScanSnapshot:       true,
		RefusedTransitions: []reference.RefusedTransition{t1},
	}}
	gotProps, hasProps := reference.PropertiesOf(ps)
	if !hasProps || gotProps.AtomicScope != reference.AtomicWholeStore || !gotProps.ScanSnapshot || len(gotProps.RefusedTransitions) != 1 {
		t.Fatalf("PropertiesOf = (%+v, %v)", gotProps, hasProps)
	}
	gotProps.RefusedTransitions[0] = t2
	if ps.props.RefusedTransitions[0] != t1 {
		t.Fatal("PropertiesOf did not clone RefusedTransitions")
	}

	s := nonComparableValueStore{
		format: object.SHA1,
		refs: map[string]reference.Value{
			"HEAD":            reference.MustSymbolic(mainRef),
			"refs/heads/main": reference.MustDirect(c1),
		},
	}
	if _, err := reference.Copy(ctx, s, mainRef, copyRef, reference.TransferOptions{
		OldSource:      reference.ExpectID(c1),
		OldDestination: reference.ExpectNoRef(),
	}); err != nil {
		t.Fatalf("Copy: %v", err)
	}
	if v, err := s.Lookup(ctx, copyRef); err != nil || v.TargetID() != c1 {
		t.Fatalf("Lookup copyRef = (%v, %v)", v, err)
	}

	s.refs["refs/heads/main"] = reference.MustDirect(c2)
	if _, err := reference.Rename(ctx, s, mainRef, nextRef, reference.TransferOptions{
		OldSource:      reference.ExpectID(c2),
		OldDestination: reference.ExpectNoRef(),
		RetargetSymref: head,
	}); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if v, err := s.Lookup(ctx, nextRef); err != nil || v.TargetID() != c2 {
		t.Fatalf("Lookup nextRef = (%v, %v)", v, err)
	}
	if v, err := s.Lookup(ctx, head); err != nil || !v.IsSymbolic() || v.Target() != nextRef {
		t.Fatalf("Lookup retargeted HEAD = (%v, %v)", v, err)
	}

	rapid.Check(t, func(rt *rapid.T) {
		a := rapid.String().Draw(rt, "a")
		b := rapid.String().Draw(rt, "b")
		na, nb := reference.RawName(a), reference.RawName(b)
		if got, want := reference.Compare(na, nb), strings.Compare(a, b); got != want {
			rt.Fatalf("Compare(%q, %q) = %d, want %d", a, b, got, want)
		}
		wantWire := a != "" && !strings.ContainsAny(a, "\x00\r\n")
		_, err := reference.NewName(a)
		if (err == nil) != wantWire {
			rt.Fatalf("NewName(%q) err=%v, wantWire=%v", a, err, wantWire)
		}
	})
}
