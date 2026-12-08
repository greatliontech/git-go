package multi

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
)

func TestStagingOverlayQuarantineLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	base := newTestMemStore(object.SHA1)
	bBase, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("base-blob")))
	_ = base.Persist(ctx, bBase)

	var nilOverlay *StagingOverlay
	if nilOverlay.View() != nil || nilOverlay.StagingStore() != nil {
		t.Fatalf("nil StagingOverlay guards failed: View=%v StagingStore=%v", nilOverlay.View(), nilOverlay.StagingStore())
	}

	// 1. Test Discard isolation: staged objects are visible in View(), invisible in base, and dropped on Discard().
	ov1, err := NewStagingOverlay(base, newTestMemStore(object.SHA1))
	if err != nil {
		t.Fatal(err)
	}
	bStaged, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("staged-blob")))
	if err := ov1.View().Persist(ctx, bStaged); err != nil {
		t.Fatalf("ov1.View().Persist failed: %v", err)
	}
	if hasInView, _ := ov1.View().Has(ctx, bStaged.ID()); !hasInView {
		t.Fatalf("expected staged blob to be visible in ov1.View()")
	}
	if hasInBase, _ := base.Has(ctx, bStaged.ID()); hasInBase {
		t.Fatalf("staged blob must NOT be visible in base before Commit (REQ-object-store-membership, REQ-object-store-provider-staging)")
	}
	cachedDel1, hasDel1 := object.UnwrapAs[object.Deleter](ov1.View())
	if !hasDel1 || cachedDel1 == nil {
		t.Fatal("expected active ov1.View() to expose object.Deleter when staging implements Deleter")
	}
	ov1.Discard()
	if delAfter, ok := object.UnwrapAs[object.Deleter](ov1.View()); ok || delAfter != nil {
		t.Fatalf("expected object.UnwrapAs[object.Deleter](ov1.View()) == (nil, false) after Discard, got (%v, %v)", delAfter, ok)
	}
	if err := cachedDel1.Delete(ctx, bBase.ID()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("cached Deleter.Delete after Discard = %v, want ErrCapabilityUnavailable", err)
	}
	if err := ov1.View().Persist(ctx); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("ov1.View().Persist() empty after Discard = %v, want ErrCapabilityUnavailable", err)
	}
	if err := ov1.View().Persist(ctx, bBase); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("ov1.View().Persist(bBase) after Discard = %v, want ErrCapabilityUnavailable", err)
	}
	if hasInView, _ := ov1.View().Has(ctx, bStaged.ID()); hasInView {
		t.Fatalf("expected staged blob to be removed from overlay after Discard()")
	}
	if err := ov1.Commit(ctx); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Commit after Discard got %v, want ErrCapabilityUnavailable", err)
	}

	// 2. Test corrupt object rejection during staging Persist:
	ov2, err := NewStagingOverlay(base, newTestMemStore(object.SHA1))
	if err != nil {
		t.Fatal(err)
	}
	fakeID, _ := object.ParseID(object.SHA1, "9999999999999999999999999999999999999999")
	badLazy, _ := object.NewLazyObject(fakeID, object.KindBlob, object.NewBytesContent([]byte("payload whose SHA-1 does not match fakeID")), nil)
	if err := ov2.StagingStore().Persist(ctx, badLazy); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("ov2.StagingStore().Persist with mismatched digest got %v, want ErrCorrupt", err)
	}
	if hasInStaging, _ := ov2.StagingStore().Has(ctx, fakeID); hasInStaging {
		t.Fatalf("corrupt staged object must not be stored in staging")
	}
	if hasInBase, _ := base.Has(ctx, fakeID); hasInBase {
		t.Fatalf("corrupt staged object must not be migrated to base")
	}

	// 3. Test successful Commit migration:
	ov3, err := NewStagingOverlay(base, newTestMemStore(object.SHA1))
	if err != nil {
		t.Fatal(err)
	}
	if err := ov3.View().Persist(ctx, bStaged); err != nil {
		t.Fatal(err)
	}
	if err := ov3.Commit(ctx); err != nil {
		t.Fatalf("ov3.Commit failed: %v", err)
	}
	if hasInBase, _ := base.Has(ctx, bStaged.ID()); !hasInBase {
		t.Fatalf("expected bStaged to be published in base after Commit()")
	}
	if delAfterCommit, ok := object.UnwrapAs[object.Deleter](ov3.View()); ok || delAfterCommit != nil {
		t.Fatalf("expected object.UnwrapAs[object.Deleter](ov3.View()) == (nil, false) after Commit, got (%v, %v)", delAfterCommit, ok)
	}
	if err := ov3.View().Persist(ctx); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("ov3.View().Persist() empty after Commit = %v, want ErrCapabilityUnavailable", err)
	}
	if err := ov3.View().Persist(ctx, bBase); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("ov3.View().Persist(bBase) after Commit = %v, want ErrCapabilityUnavailable", err)
	}

	// 4. Test NewStagingOverlay format validation, self-aliasing rejection, nil panics, and non-Deleter custom staging store:
	if _, err := NewStagingOverlay(base, base); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("NewStagingOverlay(base, base) = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := NewStagingOverlay(base, newTestMemStore(object.SHA256)); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("NewStagingOverlay(SHA1, SHA256) = %v, want ErrFormatMismatch", err)
	}
	customStore := nonDeletableStore{base: newTestMemStore(object.SHA1)}
	ov4, err := NewStagingOverlay(base, customStore)
	if err != nil {
		t.Fatalf("NewStagingOverlay(nonDeletable): %v", err)
	}
	bCustom, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("custom-staged")))
	if err := ov4.View().Persist(ctx, bCustom); err != nil {
		t.Fatal(err)
	}
	ov4.Discard()
	if hasAfterDiscard, _ := ov4.View().Has(ctx, bCustom.ID()); hasAfterDiscard {
		t.Fatal("ov4.View().Has(bCustom) = true after Discard on non-Deleter staging store, want false")
	}
	if _, err := ov4.View().Object(ctx, bCustom.ID()); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("ov4.View().Object(bCustom) after Discard = %v, want ErrNotFound", err)
	}
	if err := ov4.View().Persist(ctx, bCustom); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("ov4.View().Persist after Discard = %v, want ErrCapabilityUnavailable", err)
	}
	if err := ov4.Commit(ctx); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("ov4.Commit after Discard = %v, want ErrCapabilityUnavailable", err)
	}
	for _, fn := range []func(){
		func() { _, _ = NewStagingOverlay(nil, newTestMemStore(object.SHA1)) },
		func() { _, _ = NewStagingOverlay(base, nil) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("expected nil argument to NewStagingOverlay to panic")
				}
			}()
			fn()
		}()
	}

	// Mixed comparable and dynamically uncomparable same-type Store wrappers never panic in sameUnderlyingStore.
	dynStoreComp := dynStagingMetaStore{Store: newTestMemStore(object.SHA1), v: "ok"}
	dynStoreUncomp := dynStagingMetaStore{Store: newTestMemStore(object.SHA1), v: []string{"uncomp"}}
	dynStoreUncomp2 := dynStagingMetaStore{Store: newTestMemStore(object.SHA1), v: []string{"other-uncomp"}}
	if _, err := NewStagingOverlay(dynStoreUncomp, dynStoreUncomp2); err != nil {
		t.Fatalf("NewStagingOverlay(uncomp, uncomp2) = %v, want nil", err)
	}
	if _, err := NewStagingOverlay(dynStoreComp, dynStoreUncomp); err != nil {
		t.Fatalf("NewStagingOverlay(comp, uncomp) = %v, want nil", err)
	}
	if _, err := NewStagingOverlay(dynStoreUncomp, dynStoreComp); err != nil {
		t.Fatalf("NewStagingOverlay(uncomp, comp) = %v, want nil", err)
	}
	if _, err := NewStagingOverlay(dynStoreComp, dynStoreComp); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("NewStagingOverlay(comp, comp) = %v, want ErrCapabilityUnavailable", err)
	}
}

type dynStagingMetaStore struct {
	object.Store
	v any
}

func TestUnionOptionsMinPrefixHexLenAndNarrowStagingBase(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s1 := newTestMemStore(object.SHA1)
	s2 := newTestMemStore(object.SHA1)

	b1, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("alpha-tier1")))
	if err != nil {
		t.Fatal(err)
	}
	b2, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("beta-tier2")))
	if err != nil {
		t.Fatal(err)
	}
	if err := s1.Persist(ctx, b1); err != nil {
		t.Fatal(err)
	}
	if err := s2.Persist(ctx, b2); err != nil {
		t.Fatal(err)
	}

	// Default MinPrefixHexLen == 0 allows full and short prefixes when unique.
	uDefault := mustNewStore(s1, s2)
	got1, err := uDefault.ResolvePrefix(ctx, b1.ID().String())
	if err != nil || got1 != b1.ID() {
		t.Fatalf("uDefault.ResolvePrefix(full) = (%s, %v), want (%s, nil)", got1, err, b1.ID())
	}

	// Explicit MinPrefixHexLen == 4 rejects prefixes shorter than 4 hex chars.
	uMin4, err := NewStoreWithOptions(s1, UnionOptions{MinPrefixHexLen: 4}, s2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := uMin4.ResolvePrefix(ctx, b1.ID().String()[:3]); !errors.Is(err, object.ErrInvalidPrefix) {
		t.Fatalf("uMin4.ResolvePrefix(3 chars) = %v, want ErrInvalidPrefix", err)
	}
	got2, err := uMin4.ResolvePrefix(ctx, b2.ID().String()[:8])
	if err != nil || got2 != b2.ID() {
		t.Fatalf("uMin4.ResolvePrefix(8 chars) = (%s, %v), want (%s, nil)", got2, err, b2.ID())
	}

	// StagingOverlay accepts a narrow StagingBase (Formatter + Checker + Reader + Persister),
	// including when its Reader is wrapped in verify.NewVerifyingReader (which must not
	// falsely advertise PrefixResolver or Scanner and break full-hex Has fallback).
	var narrow StagingBase = struct {
		object.Formatter
		object.Checker
		object.Reader
		object.Persister
	}{
		Formatter: s1,
		Checker:   s1,
		Reader:    object.NewVerifyingReader(onlyObjectReader{r: s1}),
		Persister: s1,
	}
	ov, err := NewStagingOverlay(narrow, newTestMemStore(object.SHA1))
	if err != nil {
		t.Fatalf("NewStagingOverlay(narrow): %v", err)
	}
	if resolvedBase, err := ov.View().ResolvePrefix(ctx, b1.ID().String()); err != nil || resolvedBase != b1.ID() {
		t.Fatalf("ov.View().ResolvePrefix(full b1) = (%s, %v), want (%s, nil)", resolvedBase, err, b1.ID())
	}
	if _, err := ov.View().ResolvePrefix(ctx, b1.ID().String()[:8]); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("ov.View().ResolvePrefix(short prefix on narrow base) = %v, want ErrCapabilityUnavailable", err)
	}
	b3, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("gamma-staged")))
	if err != nil {
		t.Fatal(err)
	}
	if err := ov.View().Persist(ctx, b3); err != nil {
		t.Fatalf("ov.View().Persist: %v", err)
	}
	if err := ov.Commit(ctx); err != nil {
		t.Fatalf("ov.Commit: %v", err)
	}
	if ok, err := s1.Has(ctx, b3.ID()); err != nil || !ok {
		t.Fatalf("s1.Has(b3) after Commit = (%v, %v), want (true, nil)", ok, err)
	}
}

type onlyObjectReader struct {
	r object.Reader
}

func (o onlyObjectReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return o.r.Object(ctx, id)
}

func FuzzMultiStoreUnionAndOverlay(f *testing.F) {
	f.Add([]byte("tier1"), []byte("tier2"), true)
	f.Add([]byte("same"), []byte("same"), false)

	f.Fuzz(func(t *testing.T, d1, d2 []byte, commitOverlay bool) {
		ctx := context.Background()
		base := newTestMemStore(object.SHA1)
		alt := newTestMemStore(object.SHA1)
		b1, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(d1))
		if err != nil {
			t.Fatal(err)
		}
		b2, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(d2))
		if err != nil {
			t.Fatal(err)
		}
		if err := alt.Persist(ctx, b1); err != nil {
			t.Fatal(err)
		}
		u := mustNewStore(base, alt)
		ov, err := NewStagingOverlay(u, newTestMemStore(object.SHA1))
		if err != nil {
			t.Fatal(err)
		}
		if err := ov.View().Persist(ctx, b2); err != nil {
			t.Fatal(err)
		}
		if commitOverlay {
			if err := ov.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			var ids []object.ID
			if err := u.Each(ctx, func(id object.ID) error {
				ids = append(ids, id)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(ids, b1.ID()) || !slices.Contains(ids, b2.ID()) {
				t.Fatalf("expected union to contain both b1 and b2 after Commit, got %v", ids)
			}
		} else {
			ov.Discard()
			if b1.ID() != b2.ID() {
				if has, _ := base.Has(ctx, b2.ID()); has {
					t.Fatalf("expected base not to hold b2 after Discard")
				}
			}
		}
	})
}

type stagingCapableBase struct {
	*testMemStore
	shallowBounds []object.ID
	promisorIDs   []object.ID
	promisedIDs   []object.ID
	storedSizes   map[object.ID]uint64
}

func (b *stagingCapableBase) ShallowBoundary(_ context.Context) ([]object.ID, error) {
	return slices.Clone(b.shallowBounds), nil
}

func (b *stagingCapableBase) ChangeShallow(_ context.Context, _ shallow.ChangeOptions) (shallow.ChangeResult, error) {
	return shallow.ChangeResult{}, nil
}

func (b *stagingCapableBase) PromisorObjects(_ context.Context) ([]object.ID, error) {
	return slices.Clone(b.promisorIDs), nil
}

func (b *stagingCapableBase) PromisedIDs(_ context.Context) ([]object.ID, error) {
	return slices.Clone(b.promisedIDs), nil
}

func (b *stagingCapableBase) IsPromised(_ context.Context, id object.ID) (object.ID, bool, error) {
	if slices.Contains(b.promisedIDs, id) {
		return b.promisorIDs[0], true, nil
	}
	return object.ID{}, false, nil
}

func (b *stagingCapableBase) PersistPromisor(ctx context.Context, objs ...object.Object) error {
	return b.Persist(ctx, objs...)
}

func (b *stagingCapableBase) HasPromisorEvidence(_ context.Context) (string, bool, error) {
	return "pack-test.promisor", len(b.promisorIDs) > 0, nil
}

func (b *stagingCapableBase) PromisorConfigured() bool {
	return len(b.promisorIDs) > 0
}

func (b *stagingCapableBase) StoredSize(_ context.Context, id object.ID) (uint64, error) {
	sz, ok := b.storedSizes[id]
	if !ok {
		return 0, &object.MissingObjectError{ID: id}
	}
	return sz, nil
}

func TestStagingOverlayForwardsReadOnlyShallowAndPromisorCapabilities(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	idShallow, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	idPromisor, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	idPromised, _ := object.ParseID(object.SHA1, "3333333333333333333333333333333333333333")

	memBase := newTestMemStore(object.SHA1)
	bHeld, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("held-in-base")))
	_ = memBase.Persist(ctx, bHeld)

	capBase := &stagingCapableBase{
		testMemStore:  memBase,
		shallowBounds: []object.ID{idShallow},
		promisorIDs:   []object.ID{idPromisor},
		promisedIDs:   []object.ID{idPromised},
		storedSizes:   map[object.ID]uint64{bHeld.ID(): 77},
	}

	// Wrap capBase as a narrow StagingBase (without ReadTier methods) so stagingBaseTier.UnwrapStore() is also exercised.
	var narrowBase StagingBase = struct {
		object.Formatter
		object.Checker
		object.Reader
		object.Persister
		object.StoreUnwrapper
	}{
		Formatter:      capBase,
		Checker:        capBase,
		Reader:         capBase,
		Persister:      capBase,
		StoreUnwrapper: object.ReaderDecorator{Base: capBase},
	}

	ov, err := NewStagingOverlay(narrowBase, newTestMemStore(object.SHA1))
	if err != nil {
		t.Fatal(err)
	}

	if ss, ok := object.UnwrapAs[shallow.Source](ov.View()); !ok {
		t.Fatal("expected UnwrapAs[shallow.Source](ov.View()) == true")
	} else if got, err := ss.ShallowBoundary(ctx); err != nil || !slices.Equal(got, []object.ID{idShallow}) {
		t.Fatalf("ShallowBoundary = (%v, %v), want [%s]", got, err, idShallow)
	}
	if _, ok := object.UnwrapAs[shallow.Store](ov.View()); ok {
		t.Fatal("ov.View() must NOT leak mutating base shallow.Store")
	}

	if ps, ok := object.UnwrapAs[promisor.Source](ov.View()); !ok {
		t.Fatal("expected UnwrapAs[promisor.Source](ov.View()) == true")
	} else if got, err := ps.PromisedIDs(ctx); err != nil || !slices.Equal(got, []object.ID{idPromised}) {
		t.Fatalf("PromisedIDs = (%v, %v), want [%s]", got, err, idPromised)
	}
	if pc, ok := object.UnwrapAs[promisor.Checker](ov.View()); !ok {
		t.Fatal("expected UnwrapAs[promisor.Checker](ov.View()) == true")
	} else if srcID, promised, err := pc.IsPromised(ctx, idPromised); err != nil || !promised || srcID != idPromisor {
		t.Fatalf("IsPromised = (%s, %v, %v), want (%s, true, nil)", srcID, promised, err, idPromisor)
	}
	if pec, ok := object.UnwrapAs[promisor.EvidenceProvider](ov.View()); !ok {
		t.Fatal("expected UnwrapAs[promisor.EvidenceProvider](ov.View()) == true")
	} else if ev, present, err := pec.HasPromisorEvidence(ctx); err != nil || !present || ev != "pack-test.promisor" {
		t.Fatalf("HasPromisorEvidence = (%q, %v, %v)", ev, present, err)
	}
	if pcr, ok := object.UnwrapAs[promisor.ConfiguredReporter](ov.View()); !ok {
		t.Fatal("expected UnwrapAs[promisor.ConfiguredReporter](ov.View()) == true")
	} else if !pcr.PromisorConfigured() {
		t.Fatal("expected PromisorConfigured() == true")
	}
	if _, ok := object.UnwrapAs[promisor.Persister](ov.View()); ok {
		t.Fatal("ov.View() must NOT leak mutating base promisor.Persister")
	}

	// StoredSize walks stagingBaseTier.UnwrapStore() to capBase.
	if sz, err := object.StoredSize(ctx, ov.View(), bHeld.ID()); err != nil || sz != 77 {
		t.Fatalf("StoredSize(ov.View(), bHeld) = (%d, %v), want (77, nil)", sz, err)
	}

	// After Discard, forwarded capabilities are withdrawn.
	ov.Discard()
	if _, ok := object.UnwrapAs[shallow.Source](ov.View()); ok {
		t.Fatal("expected ShallowSource withdrawn after Discard")
	}
	if _, ok := object.UnwrapAs[promisor.Source](ov.View()); ok {
		t.Fatal("expected PromisorSource withdrawn after Discard")
	}
}
