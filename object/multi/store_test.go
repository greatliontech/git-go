package multi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"pgregory.net/rapid"
)

func TestMultiStoreListingResolvePrefixAndPersistence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s1 := newTestMemStore(object.SHA1)
	s2 := &faultyTier{testMemStore: newTestMemStore(object.SHA1), corruptIDs: make(map[object.ID]error)}
	u := mustNewStore(s1, s2)

	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("one")))
	b2, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("two")))
	b3, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("three")))

	// b1 in s1, b2 in both s1 and s2, b3 in s2.
	_ = s1.Persist(ctx, b1, b2)
	_ = s2.Persist(ctx, b2, b3)

	// REQ-object-source-union-list: Each yields each held ID once across all members.
	var got []object.ID
	if err := u.Each(ctx, func(id object.ID) error {
		got = append(got, id)
		return nil
	}); err != nil {
		t.Fatalf("u.Each failed: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("u.Each yielded %d IDs (%v), want 3 deduplicated IDs", len(got), got)
	}
	if !slices.IsSortedFunc(got, object.CompareID) {
		t.Fatalf("u.Each did not yield IDs in sorted order: %v", got)
	}

	// ResolvePrefix deduplicates b2 across s1 and s2 (both lowercase and uppercase)!
	for _, pfx := range []string{b2.ID().String()[:8], strings.ToUpper(b2.ID().String()[:8])} {
		resolved, err := u.ResolvePrefix(ctx, pfx)
		if err != nil || resolved != b2.ID() {
			t.Fatalf("u.ResolvePrefix(%q) got (%s, %v), want (%s, nil)", pfx, resolved, err, b2.ID())
		}
	}

	// REQ-object-source-union-list-failure: if a member's iteration fails, the union's iteration fails with that error.
	s2.eachErr = &object.StorageFailureError{Cause: errors.New("s2 disk error")}
	if err := u.Each(ctx, func(object.ID) error { return nil }); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("u.Each when s2 fails got %v, want ErrStorageFailure", err)
	}
	s2.eachErr = nil

	// Persist on u writes only missing objects into s1 (primary) without writing child objects already in s2!
	entry3, _ := object.NewEntry("three.txt", object.ModeRegular, b3) // b3 is only in s2
	tree3, _ := object.NewTree(ctx, object.SHA1, []object.Entry{entry3})
	if err := u.Persist(ctx, tree3); err != nil {
		t.Fatalf("u.Persist(tree3) failed: %v", err)
	}
	if hasTree, _ := s1.Has(ctx, tree3.ID()); !hasTree {
		t.Fatalf("expected tree3 to be persisted in primary store s1")
	}
	if hasB3InS1, _ := s1.Has(ctx, b3.ID()); hasB3InS1 {
		t.Fatalf("expected b3 (already held in fallback s2) not to be duplicated into s1")
	}

	// Persisting an object whose ID is held in fallback s2 with tampered payload fails with ErrIDCollision!
	spoofedB3, _ := object.NewLazyObject(b3.ID(), object.KindBlob, object.NewBytesContent([]byte("tampered-three")), nil)
	if err := u.Persist(ctx, spoofedB3); !errors.Is(err, object.ErrIDCollision) {
		t.Fatalf("u.Persist(spoofedB3 against fallback tier) got %v, want ErrIDCollision", err)
	}

	// Deleter exposed via object.UnwrapAs delegates to s1 for primary-only objects, and refuses deletion when an object remains in read-only fallback s2!
	del, ok := object.UnwrapAs[object.Deleter](u)
	if !ok {
		t.Fatal("expected object.UnwrapAs[object.Deleter](u) to succeed when primary implements Deleter")
	}
	if err := del.Delete(ctx, b3.ID()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("del.Delete(b3 in fallback s2) got %v, want ErrCapabilityUnavailable", err)
	}
	if err := del.Delete(ctx, tree3.ID()); err != nil {
		t.Fatalf("del.Delete(tree3) failed: %v", err)
	}
	if hasTree, _ := s1.Has(ctx, tree3.ID()); hasTree {
		t.Fatalf("expected tree3 to be deleted from s1")
	}

	// Read-only union (*Union from NewUnion) does not implement object.Persister or object.Deleter!
	ro, err := NewUnion(object.SHA1, s1, s2)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := any(ro).(object.Persister); ok {
		t.Fatal("expected *Union not to implement object.Persister")
	}
	if _, ok := any(ro).(object.Deleter); ok {
		t.Fatal("expected *Union not to implement object.Deleter")
	}

	// Nil primary / fallback stores and nil *Func router adapters panic cleanly with an explicit misuse message.
	var nilTierSrc TierSourceFunc
	for _, fn := range []func(){
		func() { _, _ = NewStore(nil) },
		func() { _, _ = NewStoreWithOptions(nil, UnionOptions{}) },
		func() { _, _ = NewStoreWithOptions(s1, UnionOptions{}, nil) },
		func() { _, _ = NewDynamicUnion(object.SHA1, nilTierSrc, UnionOptions{}) },
		func() { _ = RouteToPersister(nil) },
		func() { _ = DeleteAll(nil) },
	} {
		func() {
			defer func() {
				rec := recover()
				if rec == nil || !strings.Contains(fmt.Sprint(rec), "misuse") {
					t.Fatalf("expected explicit misuse panic, got %v", rec)
				}
			}()
			fn()
		}()
	}

	// Primary Persist forwarding on empty batches and already-held primary objects
	// (refreshing primary mtimes / rejecting read-only primary without copying fallback-only objects).
	recPrimary := &persistRecordingStore{testMemStore: newTestMemStore(object.SHA1)}
	if err := recPrimary.testMemStore.Persist(ctx, b1); err != nil {
		t.Fatal(err)
	}
	uRec, err := NewStore(recPrimary, s2)
	if err != nil {
		t.Fatal(err)
	}
	if err := uRec.Persist(ctx); err != nil {
		t.Fatalf("uRec.Persist() empty: %v", err)
	}
	if recPrimary.calls != 1 || len(recPrimary.lastBatch) != 0 {
		t.Fatalf("empty Persist: calls=%d lastBatch=%v, want calls=1 len=0", recPrimary.calls, recPrimary.lastBatch)
	}
	if err := uRec.Persist(ctx, b1); err != nil {
		t.Fatalf("uRec.Persist(already-held primary b1): %v", err)
	}
	if recPrimary.calls != 2 || !slices.Equal(recPrimary.lastBatch, []object.ID{b1.ID()}) {
		t.Fatalf("already-held primary Persist: calls=%d lastBatch=%v, want calls=2 [%s]", recPrimary.calls, recPrimary.lastBatch, b1.ID())
	}
	if err := uRec.Persist(ctx, b2); err != nil {
		t.Fatalf("uRec.Persist(fallback-only b2): %v", err)
	}
	if recPrimary.calls != 3 || len(recPrimary.lastBatch) != 0 {
		t.Fatalf("fallback-only Persist: calls=%d lastBatch=%v, want calls=3 len=0", recPrimary.calls, recPrimary.lastBatch)
	}
	if hasB2InPrimary, _ := recPrimary.Has(ctx, b2.ID()); hasB2InPrimary {
		t.Fatal("fallback-only b2 must NOT be copied into primary on Persist")
	}

	roPrimary := &readOnlyPrimaryStore{testMemStore: recPrimary.testMemStore}
	uROPrimary, err := NewStore(roPrimary, s2)
	if err != nil {
		t.Fatal(err)
	}
	if err := uROPrimary.Persist(ctx); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("uROPrimary.Persist() empty = %v, want ErrCapabilityUnavailable", err)
	}
	if err := uROPrimary.Persist(ctx, b1); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("uROPrimary.Persist(already-held primary) = %v, want ErrCapabilityUnavailable", err)
	}
	if err := uROPrimary.Persist(ctx, b2); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("uROPrimary.Persist(fallback-only) = %v, want ErrCapabilityUnavailable", err)
	}
}

type persistRecordingStore struct {
	*testMemStore
	calls     int
	lastBatch []object.ID
}

func (s *persistRecordingStore) Persist(ctx context.Context, objs ...object.Object) error {
	s.calls++
	s.lastBatch = make([]object.ID, len(objs))
	for i, o := range objs {
		s.lastBatch[i] = o.ID()
	}
	return s.testMemStore.Persist(ctx, objs...)
}

type readOnlyPrimaryStore struct {
	*testMemStore
}

func (*readOnlyPrimaryStore) Persist(context.Context, ...object.Object) error {
	return &object.CapabilityUnavailableError{Capability: "Persist", Subject: "readOnlyPrimaryStore"}
}

type multiStateMachine struct {
	ctx        context.Context
	primary    *testMemStore
	alt        *testMemStore
	union      *Store
	primaryMap map[object.ID][]byte
	altMap     map[object.ID][]byte
	pool       []object.Object
}

func (m *multiStateMachine) expectedIDs() []object.ID {
	seen := make(map[object.ID]bool, len(m.primaryMap)+len(m.altMap))
	for id := range m.primaryMap {
		seen[id] = true
	}
	for id := range m.altMap {
		seen[id] = true
	}
	ids := slices.Collect(maps.Keys(seen))
	object.SortIDs(ids)
	return ids
}

func (m *multiStateMachine) Check(t *rapid.T) {
	var gotIDs []object.ID
	if err := m.union.Each(m.ctx, func(id object.ID) error {
		gotIDs = append(gotIDs, id)
		return nil
	}); err != nil {
		t.Fatalf("Each: %v", err)
	}
	wantIDs := m.expectedIDs()
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("Each = %v, want %v", gotIDs, wantIDs)
	}
	for _, id := range wantIDs {
		ok, err := m.union.Has(m.ctx, id)
		if err != nil || !ok {
			t.Fatalf("Has(%s) = (%v, %v)", id, ok, err)
		}
		obj, err := m.union.Object(m.ctx, id)
		if err != nil {
			t.Fatalf("Object(%s): %v", id, err)
		}
		data, err := object.ReadAll(m.ctx, obj)
		wantData := m.primaryMap[id]
		if wantData == nil {
			wantData = m.altMap[id]
		}
		if err != nil || !bytes.Equal(data, wantData) {
			t.Fatalf("ReadAll(%s) = (%q, %v), want %q", id, data, err, wantData)
		}
		resolved, err := m.union.ResolvePrefix(m.ctx, id.String()[:8])
		if err != nil && !errors.Is(err, object.ErrAmbiguousPrefix) {
			t.Fatalf("ResolvePrefix(%s[:8]): %v", id, err)
		} else if err == nil && resolved != id {
			t.Fatalf("ResolvePrefix(%s[:8]) = %s, want %s", id, resolved, id)
		}
	}
}

func (m *multiStateMachine) PersistPrimary(t *rapid.T) {
	obj := m.pool[rapid.IntRange(0, len(m.pool)-1).Draw(t, "idx")]
	data, _ := object.ReadAll(m.ctx, obj)
	if err := m.union.Persist(m.ctx, obj); err != nil {
		t.Fatalf("Persist: %v", err)
	}
	m.primaryMap[obj.ID()] = data
}

func (m *multiStateMachine) PersistAlt(t *rapid.T) {
	obj := m.pool[rapid.IntRange(0, len(m.pool)-1).Draw(t, "idx")]
	data, _ := object.ReadAll(m.ctx, obj)
	if err := m.alt.Persist(m.ctx, obj); err != nil {
		t.Fatalf("alt.Persist: %v", err)
	}
	m.altMap[obj.ID()] = data
}

func (m *multiStateMachine) StageOverlay(t *rapid.T) {
	obj := m.pool[rapid.IntRange(0, len(m.pool)-1).Draw(t, "idx")]
	commit := rapid.Bool().Draw(t, "commit")
	ov, err := NewStagingOverlay(m.union, newTestMemStore(object.SHA1))
	if err != nil {
		t.Fatal(err)
	}
	if err := ov.View().Persist(m.ctx, obj); err != nil {
		t.Fatal(err)
	}
	if commit {
		if err := ov.Commit(m.ctx); err != nil {
			t.Fatal(err)
		}
		data, _ := object.ReadAll(m.ctx, obj)
		m.primaryMap[obj.ID()] = data
	} else {
		ov.Discard()
	}
}

func (m *multiStateMachine) DeletePrimary(t *rapid.T) {
	obj := m.pool[rapid.IntRange(0, len(m.pool)-1).Draw(t, "idx")]
	del, ok := object.UnwrapAs[object.Deleter](m.union)
	if !ok {
		t.Fatal("expected UnwrapAs[object.Deleter] on union")
	}
	err := del.Delete(m.ctx, obj.ID())
	if m.altMap[obj.ID()] != nil {
		if !errors.Is(err, object.ErrCapabilityUnavailable) {
			t.Fatalf("Delete on fallback-held object = %v, want ErrCapabilityUnavailable", err)
		}
		return
	}
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}
	delete(m.primaryMap, obj.ID())
}

func TestRapidMultiStoreDifferentialStateMachine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var pool []object.Object
	for i := range 6 {
		b, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte(strings.Repeat("multi-blob-", i+1))))
		if err != nil {
			t.Fatal(err)
		}
		pool = append(pool, b)
	}
	rapid.Check(t, func(rt *rapid.T) {
		primary := newTestMemStore(object.SHA1)
		alt := newTestMemStore(object.SHA1)
		sm := &multiStateMachine{
			ctx:        ctx,
			primary:    primary,
			alt:        alt,
			union:      mustNewStore(primary, alt),
			primaryMap: make(map[object.ID][]byte),
			altMap:     make(map[object.ID][]byte),
			pool:       pool,
		}
		rt.Repeat(rapid.StateMachineActions(sm))
	})
}

type orderedWriteRecorder struct {
	label string
	store *testMemStore
	order *[]string
}

func (r *orderedWriteRecorder) Persist(ctx context.Context, objs ...object.Object) error {
	for _, o := range objs {
		*r.order = append(*r.order, r.label+":"+o.ID().String())
	}
	return r.store.Persist(ctx, objs...)
}

func TestCompositeStoreRoutersRefreshAndDeleteAll(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	hot := newTestMemStore(object.SHA1)
	cold := newTestMemStore(object.SHA1)
	alt := newTestMemStore(object.SHA1)

	bAlt, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("alt-held\n")))
	bLocalHeld, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("local-held\n")))
	_ = alt.Persist(ctx, bAlt)
	_ = hot.Persist(ctx, bLocalHeld)

	// Read-only composite store (WriteRouter == nil) validates inputs before returning CapabilityUnavailableError.
	roStore, err := NewCompositeStore(object.SHA1, StaticTiers(LocalTier(hot), ExternalTier(alt)), StoreOptions{
		PrimaryCapabilities: cold,
	})
	if err != nil {
		t.Fatalf("NewCompositeStore(ro): %v", err)
	}
	if roStore.UnwrapStore() != cold {
		t.Fatalf("UnwrapStore = %v, want cold", roStore.UnwrapStore())
	}
	b256, _ := object.NewBlob(ctx, object.SHA256, object.NewBytesContent([]byte("sha256\n")))
	if err := roStore.Persist(ctx, b256); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("roStore.Persist(SHA256) = %v, want ErrFormatMismatch", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := roStore.Persist(cctx, bLocalHeld); !errors.Is(err, context.Canceled) {
		t.Fatalf("roStore.Persist(canceled) = %v, want context.Canceled", err)
	}
	if err := roStore.Persist(ctx, bLocalHeld); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("roStore.Persist(WriteRouter==nil) = %v, want ErrCapabilityUnavailable", err)
	}

	// RouteByBatchSize + Refresher + BeforePublish + DeleteAll:
	// alternate-only objects are NEVER refreshed, while local held objects and local outgoing links ARE refreshed!
	var refreshed, beforePub []object.ID
	comp, err := NewCompositeStore(
		object.SHA1,
		StaticTiers(LocalTier(hot), LocalTier(cold), ExternalTier(alt)),
		StoreOptions{
			WriteRouter: RouteByBatchSize(hot, cold, 1),
			Refresher: AgeRefresherFunc(func(_ context.Context, id object.ID) error {
				refreshed = append(refreshed, id)
				return nil
			}),
			BeforePublish: func(_ context.Context, ids []object.ID) error {
				beforePub = slices.Clone(ids)
				return nil
			},
			Deleter: DeleteAll(hot, cold),
		},
	)
	if err != nil {
		t.Fatalf("NewCompositeStore: %v", err)
	}

	// Persist a single standalone tree referencing bLocalHeld (local) and bAlt (external alternate).
	eLocal, _ := object.NewEntry("local.txt", object.ModeRegular, bLocalHeld)
	eAlt, _ := object.NewEntry("alt.txt", object.ModeRegular, bAlt)
	fullTree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{eAlt, eLocal})
	treeBytes, _ := object.ReadAll(ctx, fullTree)
	standaloneTree, _ := object.NewLazyObject(fullTree.ID(), object.KindTree, object.NewBytesContent(treeBytes), nil)

	if err := comp.Persist(ctx, bAlt, standaloneTree); err != nil {
		t.Fatalf("comp.Persist(single new tree + alt held): %v", err)
	}
	if ok, _ := hot.Has(ctx, standaloneTree.ID()); !ok {
		t.Fatal("expected single new object batch to route to hot store")
	}
	if !slices.Equal(refreshed, []object.ID{bLocalHeld.ID()}) || !slices.Equal(beforePub, []object.ID{bLocalHeld.ID()}) {
		t.Fatalf("refreshed=%v beforePub=%v, want [%s] (bAlt must never be refreshed)", refreshed, beforePub, bLocalHeld.ID())
	}

	// All-already-held local Persist (len(batch) == 0) MUST still invoke BeforePublish with reliedLocalIDs!
	refreshed = nil
	beforePub = nil
	if err := comp.Persist(ctx, bLocalHeld); err != nil {
		t.Fatalf("comp.Persist(already-held local): %v", err)
	}
	if !slices.Equal(refreshed, []object.ID{bLocalHeld.ID()}) || !slices.Equal(beforePub, []object.ID{bLocalHeld.ID()}) {
		t.Fatalf("all-held Persist: refreshed=%v beforePub=%v, want [%s] on both", refreshed, beforePub, bLocalHeld.ID())
	}

	// Batch of 2 new objects routes to cold store.
	bNew1, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("new-1\n")))
	bNew2, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("new-2\n")))
	if err := comp.Persist(ctx, bNew1, bNew2); err != nil {
		t.Fatalf("comp.Persist(2 blobs): %v", err)
	}
	if ok1, _ := cold.Has(ctx, bNew1.ID()); !ok1 {
		t.Fatal("expected multi-object batch to route to cold store")
	}

	// DeleteAll removes across both hot and cold tiers.
	del, ok := object.UnwrapAs[object.Deleter](comp)
	if !ok {
		t.Fatal("expected Deleter capability on comp")
	}
	if err := del.Delete(ctx, standaloneTree.ID(), bNew1.ID()); err != nil {
		t.Fatalf("DeleteAll: %v", err)
	}
	if hasHot, _ := hot.Has(ctx, standaloneTree.ID()); hasHot {
		t.Fatal("expected standaloneTree deleted from hot")
	}
	if hasCold, _ := cold.Has(ctx, bNew1.ID()); hasCold {
		t.Fatal("expected bNew1 deleted from cold")
	}

	// RouteByPredicate preserves bottom-up child-before-parent order across mixed runs.
	var writeOrder []string
	smallStore := newTestMemStore(object.SHA1)
	largeStore := newTestMemStore(object.SHA1)
	predComp, err := NewCompositeStore(
		object.SHA1,
		StaticTiers(LocalTier(smallStore), LocalTier(largeStore)),
		StoreOptions{
			WriteRouter: RouteByPredicate(
				func(e object.PersistEntry) bool { return e.Kind == object.KindBlob && len(e.Data) >= 32 },
				&orderedWriteRecorder{label: "large", store: largeStore, order: &writeOrder},
				&orderedWriteRecorder{label: "small", store: smallStore, order: &writeOrder},
			),
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	smallBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("tiny")))
	largeBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte(strings.Repeat("L", 64))))
	es, _ := object.NewEntry("a-small", object.ModeRegular, smallBlob)
	el, _ := object.NewEntry("b-large", object.ModeRegular, largeBlob)
	parentTree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{es, el})
	if err := predComp.Persist(ctx, parentTree); err != nil {
		t.Fatalf("predComp.Persist: %v", err)
	}
	wantOrder := []string{
		"small:" + smallBlob.ID().String(),
		"large:" + largeBlob.ID().String(),
		"small:" + parentTree.ID().String(),
	}
	if !slices.Equal(writeOrder, wantOrder) {
		t.Fatalf("RouteByPredicate order = %v, want %v", writeOrder, wantOrder)
	}
}

type fakeCompositePartitionOwner struct {
	*testMemStore
	local object.Reader
	alts  []object.Reader
}

func (f *fakeCompositePartitionOwner) LocalObjectSource() object.Reader        { return f.local }
func (f *fakeCompositePartitionOwner) AlternateObjectSources() []object.Reader { return f.alts }

func TestStoreSourcePartitionProviderTopologies(t *testing.T) {
	t.Parallel()

	var nilStore *Store
	if nilStore.LocalObjectSource() != nil || nilStore.AlternateObjectSources() != nil {
		t.Fatal("nil Store partition methods must return nil")
	}

	memA := newTestMemStore(object.SHA1)
	memB := newTestMemStore(object.SHA1)
	memC := newTestMemStore(object.SHA1)

	// Local-only NewStore has no external alternates.
	localOnly := mustNewStore(memA)
	if localOnly.LocalObjectSource() != nil || localOnly.AlternateObjectSources() != nil {
		t.Fatal("local-only NewStore should report nil LocalObjectSource and nil AlternateObjectSources")
	}

	// Chained & diamond NewStore: A -> [B -> C, C] flattens to Local=A, Alternates=[B, C] without duplicates.
	storeBC := mustNewStore(memB, memC)
	chained := mustNewStore(memA, storeBC, memC)
	if chained.LocalObjectSource() != memA {
		t.Fatalf("chained.LocalObjectSource = %v, want memA", chained.LocalObjectSource())
	}
	gotAlts := chained.AlternateObjectSources()
	if len(gotAlts) != 2 || gotAlts[0] != memB || gotAlts[1] != memC {
		t.Fatalf("chained.AlternateObjectSources = %v, want [memB, memC]", gotAlts)
	}

	// NewStore where primary itself already has alternates (primary=storeBC, fallback=memA):
	// Local=memB, Alternates=[memC, memA].
	primaryHasAlt := mustNewStore(storeBC, memA)
	if primaryHasAlt.LocalObjectSource() != memB {
		t.Fatalf("primaryHasAlt.LocalObjectSource = %v, want memB", primaryHasAlt.LocalObjectSource())
	}
	gotPrimaryAlts := primaryHasAlt.AlternateObjectSources()
	if len(gotPrimaryAlts) != 2 || gotPrimaryAlts[0] != memC || gotPrimaryAlts[1] != memA {
		t.Fatalf("primaryHasAlt.AlternateObjectSources = %v, want [memC, memA]", gotPrimaryAlts)
	}

	// NewCompositeStore whole-store PrimaryCapabilities pattern (like gitdir):
	// Union resolves decomposed bricks [Local(brick1), Local(brick2), External(altBrick1), External(altBrick2)],
	// while PrimaryCapabilities is the composite owner exposing Local=localView and Alternates=[altView].
	// AlternateObjectSources MUST return [altView] without appending raw [altBrick1, altBrick2]!
	brick1 := newTestMemStore(object.SHA1)
	brick2 := newTestMemStore(object.SHA1)
	altBrick1 := newTestMemStore(object.SHA1)
	altBrick2 := newTestMemStore(object.SHA1)
	localView := newTestMemStore(object.SHA1)
	altView := newTestMemStore(object.SHA1)
	owner := &fakeCompositePartitionOwner{
		testMemStore: newTestMemStore(object.SHA1),
		local:        localView,
		alts:         []object.Reader{altView},
	}
	comp, err := NewCompositeStore(object.SHA1, StaticTiers(
		LocalTier(brick1),
		LocalTier(brick2),
		ExternalTier(altBrick1),
		ExternalTier(altBrick2),
	), StoreOptions{
		PrimaryCapabilities: owner,
	})
	if err != nil {
		t.Fatal(err)
	}
	if comp.LocalObjectSource() != localView {
		t.Fatalf("comp.LocalObjectSource = %v, want localView", comp.LocalObjectSource())
	}
	compAlts := comp.AlternateObjectSources()
	if len(compAlts) != 1 || compAlts[0] != altView {
		t.Fatalf("comp.AlternateObjectSources = %v, want exact [altView] without brick duplication", compAlts)
	}
}

type readCountingTier struct {
	*testMemStore
	opens map[object.ID]int
}

func (t *readCountingTier) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, err := t.testMemStore.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	return object.NewLazyObject(id, obj.Kind(), &countingOpenContent{base: obj, id: id, opens: t.opens}, t)
}

type countingOpenContent struct {
	base  object.Object
	id    object.ID
	opens map[object.ID]int
}

func (c *countingOpenContent) Size(ctx context.Context) (uint64, error) { return c.base.Size(ctx) }
func (c *countingOpenContent) Open(ctx context.Context) (io.ReadCloser, error) {
	c.opens[c.id]++
	return c.base.Open(ctx)
}

func TestStorePersistSkipsUntouchedBoundSiblingsAndDetectsCollisions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	primary := &readCountingTier{testMemStore: newTestMemStore(object.SHA1), opens: make(map[object.ID]int)}
	s := mustNewStore(primary)

	bigSibling, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("untouched-large-sibling-blob\n"))
	if err != nil {
		t.Fatal(err)
	}
	leaf1, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("v1\n"))
	if err != nil {
		t.Fatal(err)
	}
	subSibling, err := object.PutPaths(ctx, object.SHA1, nil, object.MustNewPathEntry("sub/keep.txt", object.ModeRegular, bigSibling))
	if err != nil {
		t.Fatal(err)
	}
	baseTree, err := object.ModifyTree(ctx, object.SHA1, subSibling, object.MustNewTreeEdit("edit/leaf.txt", object.ModeRegular, leaf1))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Persist(ctx, baseTree); err != nil {
		t.Fatalf("initial Persist: %v", err)
	}

	lazyBaseObj, err := s.Object(ctx, baseTree.ID())
	if err != nil {
		t.Fatal(err)
	}
	subEntry, err := lazyBaseObj.(object.Tree).Entry(ctx, "sub")
	if err != nil {
		t.Fatal(err)
	}
	clear(primary.opens)

	// Modify only edit/leaf.txt and persist via s: untouched sibling subtree "sub" and bigSibling must have 0 Open calls!
	leaf2, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("v2\n"))
	if err != nil {
		t.Fatal(err)
	}
	nextTree, err := object.ModifyTree(ctx, object.SHA1, lazyBaseObj.(object.Tree), object.MustNewTreeEdit("edit/leaf.txt", object.ModeRegular, leaf2))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Persist(ctx, nextTree); err != nil {
		t.Fatalf("second Persist: %v", err)
	}
	if primary.opens[subEntry.TargetID()] != 0 || primary.opens[bigSibling.ID()] != 0 {
		t.Fatalf("untouched bound siblings were opened during Persist: sub=%d blob=%d, want 0/0",
			primary.opens[subEntry.TargetID()], primary.opens[bigSibling.ID()])
	}

	// Colliding in-memory child object with tampered payload under existing ID still fails with ErrIDCollision!
	primary.mu.Lock()
	primary.objects[bigSibling.ID()] = testMemEntry{kind: object.KindBlob, data: []byte("corrupted-held-bytes")}
	primary.mu.Unlock()
	inMemTree, err := object.PutPaths(ctx, object.SHA1, nil,
		object.MustNewPathEntry("a.txt", object.ModeRegular, bigSibling),
		object.MustNewPathEntry("b.txt", object.ModeRegular, leaf2),
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Persist(ctx, inMemTree); !errors.Is(err, object.ErrIDCollision) {
		t.Fatalf("Persist with colliding held child = %v, want ErrIDCollision", err)
	}
}

type substitutingReaderStub struct {
	base object.Store
	subs map[object.ID]object.Object
}

func (r *substitutingReaderStub) Format() object.Format { return r.base.Format() }
func (r *substitutingReaderStub) UnwrapStore() object.Reader {
	return r.base
}
func (r *substitutingReaderStub) CapabilityRestrictions() object.CapabilityRestriction {
	if len(r.subs) > 0 {
		return object.RestrictConcrete | object.RestrictAccelerators
	}
	return object.RestrictNone
}
func (r *substitutingReaderStub) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if sub, ok := r.subs[id]; ok {
		return object.NewLazyObject(id, sub.Kind(), sub, r)
	}
	obj, err := r.base.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	return object.NewLazyObject(id, obj.Kind(), obj, r)
}

func TestStorePersistRejectsSubstitutingDecoratorSiblingCollisionAndHonorsPrimaryCapabilities(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rawPrimary := &readCountingTier{testMemStore: newTestMemStore(object.SHA1), opens: make(map[object.ID]int)}
	capDecorator := object.WrapValidator(rawPrimary, nil)
	s, err := NewCompositeStore(object.SHA1, StaticTiers(LocalTier(rawPrimary)), StoreOptions{
		WriteRouter:         primaryWriteRouter{primary: rawPrimary},
		PrimaryCapabilities: capDecorator,
	})
	if err != nil {
		t.Fatal(err)
	}

	origBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("orig\n"))
	replacementBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("replacement-payload\n"))
	keepBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("keep-sibling\n"))
	baseTree, err := object.PutPaths(ctx, object.SHA1, nil,
		object.MustNewPathEntry("sub/orig.txt", object.ModeRegular, origBlob),
		object.MustNewPathEntry("keep/s.txt", object.ModeRegular, keepBlob),
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Persist(ctx, baseTree); err != nil {
		t.Fatal(err)
	}

	// 1. Objects bound to PrimaryCapabilities decorator still take the O(1) untouched-sibling fast path!
	decTreeObj, err := capDecorator.Object(ctx, baseTree.ID())
	if err != nil {
		t.Fatal(err)
	}
	keepSubEntry, _ := decTreeObj.(object.Tree).Entry(ctx, "keep")
	clear(rawPrimary.opens)
	leaf2, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("v2\n"))
	editedFromDec, err := object.ModifyTree(ctx, object.SHA1, decTreeObj.(object.Tree),
		object.MustNewTreeEdit("sub/orig.txt", object.ModeRegular, leaf2),
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Persist(ctx, editedFromDec); err != nil {
		t.Fatalf("Persist(editedFromDec): %v", err)
	}
	if rawPrimary.opens[keepSubEntry.TargetID()] != 0 || rawPrimary.opens[keepBlob.ID()] != 0 {
		t.Fatalf("PrimaryCapabilities bound siblings were opened: keepSub=%d keepBlob=%d, want 0/0",
			rawPrimary.opens[keepSubEntry.TargetID()], rawPrimary.opens[keepBlob.ID()])
	}

	// 2. Inactive substituting reader (RestrictNone) still preserves authoritative fast-path on untouched siblings!
	inactiveSubReader := &substitutingReaderStub{base: s}
	inactiveRootObj, err := inactiveSubReader.Object(ctx, baseTree.ID())
	if err != nil {
		t.Fatal(err)
	}
	clear(rawPrimary.opens)
	leaf3, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("v3\n"))
	editedFromInactive, err := object.ModifyTree(ctx, object.SHA1, inactiveRootObj.(object.Tree),
		object.MustNewTreeEdit("sub/orig.txt", object.ModeRegular, leaf3),
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Persist(ctx, editedFromInactive); err != nil {
		t.Fatalf("Persist(editedFromInactive): %v", err)
	}
	if rawPrimary.opens[keepSubEntry.TargetID()] != 0 || rawPrimary.opens[keepBlob.ID()] != 0 {
		t.Fatalf("inactive substituting reader opened untouched siblings: keepSub=%d keepBlob=%d, want 0/0",
			rawPrimary.opens[keepSubEntry.TargetID()], rawPrimary.opens[keepBlob.ID()])
	}

	// 3. Objects bound to an active substituting reader (RestrictAccelerators) MUST NOT skip collision detection!
	subReader := &substitutingReaderStub{
		base: s,
		subs: map[object.ID]object.Object{origBlob.ID(): replacementBlob},
	}
	subRootObj, err := subReader.Object(ctx, baseTree.ID())
	if err != nil {
		t.Fatal(err)
	}
	editedFromSub, err := object.ModifyTree(ctx, object.SHA1, subRootObj.(object.Tree),
		object.MustNewTreeEdit("sub/added.txt", object.ModeRegular, leaf2),
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Persist(ctx, editedFromSub); !errors.Is(err, object.ErrIDCollision) {
		t.Fatalf("Persist over active substituting reader sibling = %v, want ErrIDCollision", err)
	}
}
