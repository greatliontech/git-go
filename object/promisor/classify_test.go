package promisor_test

import (
	"context"
	"errors"
	"github.com/greatliontech/git-go/lib/opt"
	"io"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"pgregory.net/rapid"
)

type stubCompositeUnion struct {
	primary object.Store
	members []object.Reader
}

func (u *stubCompositeUnion) Format() object.Format { return u.primary.Format() }
func (u *stubCompositeUnion) UnwrapStore() object.Reader {
	return u.primary
}
func (u *stubCompositeUnion) MemberReaders() []object.Reader { return u.members }

func (u *stubCompositeUnion) Has(ctx context.Context, id object.ID) (bool, error) {
	for _, m := range u.members {
		if c, ok := m.(object.Checker); ok {
			if has, err := c.Has(ctx, id); err != nil || has {
				return has, err
			}
		}
	}
	return false, nil
}

func (u *stubCompositeUnion) Object(ctx context.Context, id object.ID) (object.Object, error) {
	for _, m := range u.members {
		if obj, err := m.Object(ctx, id); err == nil {
			return obj, nil
		} else if !errors.Is(err, object.ErrNotFound) {
			return nil, err
		}
	}
	return nil, &object.MissingObjectError{ID: id}
}

func (u *stubCompositeUnion) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	return u.primary.ResolvePrefix(ctx, hexPrefix)
}

func (u *stubCompositeUnion) Each(ctx context.Context, fn func(object.ID) error) error {
	return u.primary.Each(ctx, fn)
}

func (u *stubCompositeUnion) Persist(ctx context.Context, objs ...object.Object) error {
	return u.primary.Persist(ctx, objs...)
}

type sizedReaderWrap struct {
	object.Reader
	sizes map[object.ID]uint64
}

func (s *sizedReaderWrap) StoredSize(_ context.Context, id object.ID) (uint64, error) {
	sz, ok := s.sizes[id]
	if !ok {
		return 0, &object.MissingObjectError{ID: id}
	}
	return sz, nil
}

type plainPromisorMapMember struct {
	*memPromisorBackingStore
	promised map[object.ID]object.ID
	promObjs []object.ID
}

type lazyMemberContent struct {
	store *memPromisorBackingStore
	id    object.ID
}

func (c lazyMemberContent) Size(ctx context.Context) (uint64, error) {
	obj, err := c.store.Object(ctx, c.id)
	if errors.Is(err, object.ErrNotFound) {
		return 0, &object.StaleError{ID: c.id}
	}
	if err != nil {
		return 0, err
	}
	return obj.Size(ctx)
}

func (c lazyMemberContent) Open(ctx context.Context) (io.ReadCloser, error) {
	obj, err := c.store.Object(ctx, c.id)
	if errors.Is(err, object.ErrNotFound) {
		return nil, &object.StaleError{ID: c.id}
	}
	if err != nil {
		return nil, err
	}
	return obj.Open(ctx)
}

func (m *plainPromisorMapMember) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, err := m.memPromisorBackingStore.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	return object.NewLazyObject(id, obj.Kind(), lazyMemberContent{store: m.memPromisorBackingStore, id: id}, m)
}

func (m *plainPromisorMapMember) PromisorObjects(context.Context) ([]object.ID, error) {
	return slices.Clone(m.promObjs), nil
}

func (m *plainPromisorMapMember) PromisedIDMap(context.Context) (map[object.ID]object.ID, error) {
	out := make(map[object.ID]object.ID, len(m.promised))
	for k, v := range m.promised {
		out[k] = v
	}
	return out, nil
}

func (m *plainPromisorMapMember) PromisedIDs(context.Context) ([]object.ID, error) {
	ids := make([]object.ID, 0, len(m.promised))
	for id := range m.promised {
		ids = append(ids, id)
	}
	object.SortIDs(ids)
	return ids, nil
}

var (
	_ promisor.PromisedIDMapper = (*plainPromisorMapMember)(nil)
	_ promisor.EvidenceProvider = (*promisor.Store)(nil)
	_ promisor.PromisedIDMapper = (*promisor.Store)(nil)
)

func TestWrapClassifierAndNewClassifierReader(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	bHeldInTier0, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("held-in-tier0\n"))
	bAbsentPromised, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("absent-promised\n"))
	bEvictable, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("evictable-promised\n"))
	bPlainMissing, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("plain-missing\n"))
	b256, _ := object.NewBlob(ctx, object.SHA256, object.NewStringContent("sha256\n"))

	e0, _ := object.NewEntry("held.txt", object.ModeRegular, bHeldInTier0)
	e1, _ := object.NewEntry("absent.txt", object.ModeRegular, bAbsentPromised)
	e2, _ := object.NewEntry("evict.txt", object.ModeRegular, bEvictable)
	treeFull, _ := object.NewTree(ctx, object.SHA1, []object.Entry{e0, e1, e2})
	treeRaw, _ := object.ReadAll(ctx, treeFull)
	treeStandalone, _ := object.NewLazyObject(treeFull.ID(), object.KindTree, object.NewBytesContent(treeRaw), nil)

	tier0 := newMemPromisorBackingStore(object.SHA1)
	_ = tier0.Persist(ctx, bHeldInTier0)

	tier1Base := newMemPromisorBackingStore(object.SHA1)
	_ = tier1Base.Persist(ctx, treeStandalone, bEvictable)
	tier1Prom := &plainPromisorMapMember{
		memPromisorBackingStore: tier1Base,
		promObjs:                []object.ID{treeFull.ID(), bEvictable.ID()},
		promised: map[object.ID]object.ID{
			bHeldInTier0.ID():    treeFull.ID(),
			bAbsentPromised.ID(): treeFull.ID(),
			bEvictable.ID():      treeFull.ID(),
		},
	}

	union := &stubCompositeUnion{
		primary: tier0,
		members: []object.Reader{tier0, tier1Prom},
	}
	classified := promisor.WrapClassifier(union)

	// Held in tier0 -> returned directly, NOT reported as absent in PromisedIDs / PromisedIDMap / IsPromised!
	gotHeld, err := classified.Object(ctx, bHeldInTier0.ID())
	if err != nil {
		t.Fatalf("Object(bHeldInTier0): %v", err)
	}
	if data, err := object.ReadAll(ctx, gotHeld); err != nil || string(data) != "held-in-tier0\n" {
		t.Fatalf("ReadAll(bHeldInTier0) = (%q, %v)", data, err)
	}

	pMap, err := promisor.PromisedIDMap(ctx, classified)
	if err != nil {
		t.Fatalf("PromisedIDMap: %v", err)
	}
	if _, ok := pMap[bHeldInTier0.ID()]; ok {
		t.Fatalf("PromisedIDMap falsely included held object %s: %v", bHeldInTier0.ID(), pMap)
	}
	if pMap[bAbsentPromised.ID()] != treeFull.ID() {
		t.Fatalf("PromisedIDMap[bAbsentPromised] = %s, want %s", pMap[bAbsentPromised.ID()], treeFull.ID())
	}

	ps, ok := object.UnwrapAs[promisor.Source](classified)
	if !ok {
		t.Fatal("expected PromisorSource on classified")
	}
	pm, ok := object.UnwrapAs[promisor.PromisedIDMapper](classified)
	if !ok {
		t.Fatal("expected PromisedIDMapper on classified")
	}
	if gotMap, err := pm.PromisedIDMap(ctx); err != nil || gotMap[bAbsentPromised.ID()] != treeFull.ID() {
		t.Fatalf("PromisedIDMapper.PromisedIDMap = (%v, %v)", gotMap, err)
	}
	ep, ok := object.UnwrapAs[promisor.EvidenceProvider](classified)
	if !ok {
		t.Fatal("expected PromisorEvidenceProvider on classified")
	}
	if ev, present, err := ep.HasPromisorEvidence(ctx); err != nil || !present || ev == "" {
		t.Fatalf("PromisorEvidenceProvider.HasPromisorEvidence = (%q, %v, %v), want present", ev, present, err)
	}
	promIDs, err := ps.PromisedIDs(ctx)
	if err != nil || !slices.Equal(promIDs, []object.ID{bAbsentPromised.ID()}) {
		t.Fatalf("PromisedIDs = (%v, %v), want [%s]", promIDs, err, bAbsentPromised.ID())
	}
	if srcID, ok, err := promisor.IsPromised(ctx, classified, bHeldInTier0.ID()); err != nil || ok || srcID.IsSet() {
		t.Fatalf("IsPromised(held) = (%s, %v, %v), want (unset, false, nil)", srcID, ok, err)
	}
	if srcID, ok, err := promisor.IsPromised(ctx, classified, bAbsentPromised.ID()); err != nil || !ok || srcID != treeFull.ID() {
		t.Fatalf("IsPromised(absent) = (%s, %v, %v), want (%s, true, nil)", srcID, ok, err, treeFull.ID())
	}
	if _, _, err := promisor.IsPromised(ctx, classified, b256.ID()); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("IsPromised(SHA256) = %v, want ErrFormatMismatch", err)
	}

	// Absent promised miss -> *PromisedError; plain missing -> ErrNotFound.
	_, err = classified.Object(ctx, bAbsentPromised.ID())
	var promErr *promisor.PromisedError
	if !errors.Is(err, promisor.ErrPromised) || !errors.As(err, &promErr) || promErr.SourceID != treeFull.ID() {
		t.Fatalf("Object(bAbsentPromised) = %v, want *PromisedError from %s", err, treeFull.ID())
	}
	if _, err := classified.Object(ctx, bPlainMissing.ID()); !errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
		t.Fatalf("Object(bPlainMissing) = %v, want ErrNotFound", err)
	}
	// StoredSize without underlying StoredSizeReader preserves ErrCapabilityUnavailable and withholds UnwrapAs[StoredSizeReader].
	if _, ok := object.UnwrapAs[object.StoredSizeReader](classified); ok {
		t.Fatal("UnwrapAs[StoredSizeReader](classified without StoredSizeReader) = true, want false")
	}
	if _, err := object.StoredSize(ctx, classified, bAbsentPromised.ID()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("StoredSize(classified without StoredSizeReader) = %v, want ErrCapabilityUnavailable", err)
	}
	// StoredSize with underlying StoredSizeReader returns size for held, *PromisedError for absent promised, and ErrNotFound for plain missing.
	szUnion := &stubCompositeUnion{
		primary: tier0,
		members: []object.Reader{
			&sizedReaderWrap{Reader: tier0, sizes: map[object.ID]uint64{bHeldInTier0.ID(): 77}},
			tier1Prom,
		},
	}
	szClassified := promisor.NewClassifierReader(szUnion)
	if _, ok := object.UnwrapAs[object.StoredSizeReader](szClassified); !ok {
		t.Fatal("UnwrapAs[StoredSizeReader](szClassified) = false, want true")
	}
	szClassifiedStore := promisor.WrapClassifier(szUnion)
	if _, ok := object.UnwrapAs[object.StoredSizeReader](szClassifiedStore); !ok {
		t.Fatal("UnwrapAs[StoredSizeReader](szClassifiedStore) = false, want true")
	}
	if sz, err := object.StoredSize(ctx, szClassified, bHeldInTier0.ID()); err != nil || sz != 77 {
		t.Fatalf("StoredSize(held) = (%d, %v), want (77, nil)", sz, err)
	}
	if _, err := object.StoredSize(ctx, szClassified, bAbsentPromised.ID()); !errors.Is(err, promisor.ErrPromised) {
		t.Fatalf("StoredSize(absent promised) = %v, want ErrPromised", err)
	}
	if _, err := object.StoredSize(ctx, szClassifiedStore, bAbsentPromised.ID()); !errors.Is(err, promisor.ErrPromised) {
		t.Fatalf("StoredSize(szClassifiedStore absent promised) = %v, want ErrPromised", err)
	}
	if _, err := object.StoredSize(ctx, szClassified, bPlainMissing.ID()); !errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
		t.Fatalf("StoredSize(plain missing) = %v, want ErrNotFound", err)
	}

	// Lazy handle acquired BEFORE eviction upgrades ErrStale on Size and Open to *PromisedError!
	lazyEvict, err := classified.Object(ctx, bEvictable.ID())
	if err != nil {
		t.Fatalf("Object(bEvictable): %v", err)
	}
	if err := tier1Base.Delete(ctx, bEvictable.ID()); err != nil {
		t.Fatalf("tier1Base.Delete: %v", err)
	}
	if _, err := lazyEvict.Size(ctx); !errors.Is(err, promisor.ErrPromised) {
		t.Fatalf("lazyEvict.Size after eviction = %v, want ErrPromised", err)
	}
	if _, err := lazyEvict.Open(ctx); !errors.Is(err, promisor.ErrPromised) {
		t.Fatalf("lazyEvict.Open after eviction = %v, want ErrPromised", err)
	}

	// Composes cleanly with NewPromisorReader without infinite fetch recursion (WithoutFetch).
	var fetched []object.ID
	fetchReader := promisor.NewReader(promisor.NewClassifierReader(union), promisor.FetcherFunc(func(fCtx context.Context, ids ...object.ID) error {
		fetched = append(fetched, ids...)
		for _, id := range ids {
			if id == bAbsentPromised.ID() {
				_ = tier0.Persist(fCtx, bAbsentPromised)
			}
		}
		return nil
	}))
	hydrated, err := fetchReader.Object(ctx, bAbsentPromised.ID())
	if err != nil {
		t.Fatalf("fetchReader.Object(bAbsentPromised): %v", err)
	}
	hBytes, err := object.ReadAll(ctx, hydrated)
	if err != nil || string(hBytes) != "absent-promised\n" || !slices.Equal(fetched, []object.ID{bAbsentPromised.ID()}) {
		t.Fatalf("hydrated = (%q, %v), fetched = %v", hBytes, err, fetched)
	}
}

func TestClassifierRapidProperties(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var pool []object.Object
	for i := range 8 {
		b, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(string(rune('a'+i))+"\n"))
		if err != nil {
			t.Fatal(err)
		}
		pool = append(pool, b)
	}
	anchor, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("anchor\n"))

	rapid.Check(t, func(rt *rapid.T) {
		tier0 := newMemPromisorBackingStore(object.SHA1)
		tier1Base := newMemPromisorBackingStore(object.SHA1)
		_ = tier1Base.Persist(ctx, anchor)
		promised := make(map[object.ID]object.ID)
		heldSet := make(map[object.ID]bool)

		for _, b := range pool {
			inT0 := rapid.Bool().Draw(rt, "inT0")
			inT1 := rapid.Bool().Draw(rt, "inT1")
			isProm := rapid.Bool().Draw(rt, "isProm")
			if inT0 {
				_ = tier0.Persist(ctx, b)
				heldSet[b.ID()] = true
			}
			if inT1 {
				_ = tier1Base.Persist(ctx, b)
				heldSet[b.ID()] = true
			}
			if isProm {
				promised[b.ID()] = anchor.ID()
			}
		}
		tier1 := &plainPromisorMapMember{
			memPromisorBackingStore: tier1Base,
			promObjs:                []object.ID{anchor.ID()},
			promised:                promised,
		}
		u := &stubCompositeUnion{primary: tier0, members: []object.Reader{tier0, tier1}}
		cs := promisor.WrapClassifier(u)

		for _, b := range pool {
			_, err := cs.Object(ctx, b.ID())
			switch {
			case heldSet[b.ID()]:
				if err != nil {
					rt.Fatalf("held %s failed: %v", b.ID(), err)
				}
			case promised[b.ID()].IsSet():
				if !errors.Is(err, promisor.ErrPromised) {
					rt.Fatalf("absent promised %s got %v, want ErrPromised", b.ID(), err)
				}
			default:
				if !errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
					rt.Fatalf("absent unpromised %s got %v, want ErrNotFound", b.ID(), err)
				}
			}
		}
	})
}

type failingPromisorContextUnion struct {
	format object.Format
	err    error
}

func (u *failingPromisorContextUnion) Format() object.Format { return u.format }

func (u *failingPromisorContextUnion) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, u.format, id); err != nil {
		return nil, err
	}
	return nil, &object.MissingObjectError{ID: id}
}

func (u *failingPromisorContextUnion) MemberReaders() []object.Reader { return nil }

func (u *failingPromisorContextUnion) MemberReadersContext(ctx context.Context) ([]object.Reader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, u.err
}

func TestClassifierAndPromisorDiscoveryPropagateContextMemberReaderErrorsAndUnwrapObject(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("probe\n"))

	for _, tc := range []struct {
		err  error
		kind error
	}{
		{err: &object.StorageFailureError{Cause: errors.New("tier discovery I/O error")}, kind: object.ErrStorageFailure},
		{err: &object.CorruptError{Detail: "corrupt index during tier discovery"}, kind: object.ErrCorrupt},
	} {
		u := &failingPromisorContextUnion{format: object.SHA1, err: tc.err}
		cr := promisor.NewClassifierReader(u)

		ps, ok := object.UnwrapAs[promisor.Source](cr)
		if !ok {
			t.Fatal("expected PromisorSource on ClassifierReader")
		}
		if _, err := ps.PromisorObjects(ctx); !errors.Is(err, tc.kind) {
			t.Fatalf("PromisorObjects = %v, want %v", err, tc.kind)
		}
		if _, err := ps.PromisedIDs(ctx); !errors.Is(err, tc.kind) {
			t.Fatalf("PromisedIDs = %v, want %v", err, tc.kind)
		}
		if _, _, err := promisor.IsPromised(ctx, cr, b.ID()); !errors.Is(err, tc.kind) {
			t.Fatalf("IsPromised = %v, want %v", err, tc.kind)
		}
		ep, ok := cr.(interface {
			HasPromisorEvidence(context.Context) (string, bool, error)
		})
		if !ok {
			t.Fatal("expected HasPromisorEvidence on ClassifierReader")
		}
		if _, _, err := ep.HasPromisorEvidence(ctx); !errors.Is(err, tc.kind) {
			t.Fatalf("HasPromisorEvidence = %v, want %v", err, tc.kind)
		}
		if _, err := promisor.PromisedIDMap(ctx, cr); !errors.Is(err, tc.kind) {
			t.Fatalf("PromisedIDMap = %v, want %v", err, tc.kind)
		}
		if _, err := cr.Object(ctx, b.ID()); !errors.Is(err, tc.kind) {
			t.Fatalf("ClassifierReader.Object miss discovery = %v, want %v", err, tc.kind)
		}
	}

	// Verify classified objects preserve UnwrapObject() across Blob, Tree, Commit, and Tag, and Commit.Parents delegates cleanly!
	mem := newMemPromisorBackingStore(object.SHA1)
	e1, _ := object.NewEntry("p.txt", object.ModeRegular, b)
	tr, _ := object.NewTree(ctx, object.SHA1, []object.Entry{e1})
	sig := object.Identity{Name: "P", Email: "p@example.com", When: object.RecordedTime{Seconds: 1700000000}}
	cParent, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: tr, Author: sig, Committer: sig, Message: object.NewStringContent("parent\n"),
	})
	cChild, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: tr, Parents: []object.Commit{cParent}, Author: sig, Committer: sig, Message: object.NewStringContent("child\n"),
	})
	tg, _ := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target: cChild, Name: "v1", Tagger: opt.Of(sig), Message: object.NewStringContent("tag\n"),
	})
	_ = mem.Persist(ctx, b, tr, cParent, cChild, tg)

	cr := promisor.NewClassifierReader(mem)
	for _, id := range []object.ID{b.ID(), tr.ID(), cChild.ID(), tg.ID()} {
		got, err := cr.Object(ctx, id)
		if err != nil {
			t.Fatalf("cr.Object(%s): %v", id, err)
		}
		unw, ok := got.(interface{ UnwrapObject() object.Object })
		if !ok || unw.UnwrapObject() == nil || unw.UnwrapObject().ID() != id {
			t.Fatalf("classified object %T (%s) did not expose UnwrapObject()", got, id)
		}
		rebound := object.BindReader(got, cr)
		if unw2, ok := rebound.(interface{ UnwrapObject() object.Object }); !ok || unw2.UnwrapObject() == nil {
			t.Fatalf("rebound classified object %T lost UnwrapObject()", rebound)
		}
	}
	gotCommit, err := cr.Object(ctx, cChild.ID())
	if err != nil {
		t.Fatal(err)
	}
	parents, err := gotCommit.(object.Commit).Parents(ctx)
	if err != nil || len(parents) != 1 || parents[0].ID() != cParent.ID() {
		t.Fatalf("classified Commit.Parents = (%v, %v), want [%s]", parents, err, cParent.ID())
	}
}

type stubUnwrappedCompositeUnion struct {
	format  object.Format
	primary object.Reader
	members []object.Reader
	err     error
}

func (u *stubUnwrappedCompositeUnion) Format() object.Format      { return u.format }
func (u *stubUnwrappedCompositeUnion) UnwrapStore() object.Reader { return u.primary }
func (u *stubUnwrappedCompositeUnion) MemberReaders() []object.Reader {
	if u.err != nil {
		return nil
	}
	return slices.Clone(u.members)
}
func (u *stubUnwrappedCompositeUnion) MemberReadersContext(ctx context.Context) ([]object.Reader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if u.err != nil {
		return nil, u.err
	}
	return slices.Clone(u.members), nil
}
func (u *stubUnwrappedCompositeUnion) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, u.format, id); err != nil {
		return false, err
	}
	members, err := u.MemberReadersContext(ctx)
	if err != nil {
		return false, err
	}
	for _, m := range members {
		if c, ok := object.UnwrapAs[object.Checker](m); ok {
			ok, hErr := c.Has(ctx, id)
			if hErr != nil || ok {
				return ok, hErr
			}
		}
	}
	return false, nil
}
func (u *stubUnwrappedCompositeUnion) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, u.format, id); err != nil {
		return nil, err
	}
	members, err := u.MemberReadersContext(ctx)
	if err != nil {
		return nil, err
	}
	for _, m := range members {
		obj, oErr := m.Object(ctx, id)
		if oErr == nil {
			return obj, nil
		}
		if !errors.Is(oErr, object.ErrNotFound) && !errors.Is(oErr, promisor.ErrPromised) {
			return nil, oErr
		}
	}
	return nil, &object.MissingObjectError{ID: id}
}

type plainReaderOnly struct {
	r object.Reader
}

func (p plainReaderOnly) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return p.r.Object(ctx, id)
}

func TestIsPromisedAndPrefetchOnUnwrappedCompositeUnion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	bHeldInLoose, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("held-in-loose\n"))
	bPromisedInAlt, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("promised-in-alt\n"))
	bPlainMissing, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("plain-missing\n"))
	anchor, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("alt-promisor-anchor\n"))

	looseTier := newMemPromisorBackingStore(object.SHA1)
	_ = looseTier.Persist(ctx, bHeldInLoose)

	// Tier 1 is the primary PromisorStore (empty, no promises); Tier 2 is an alternate PromisorSource promising bHeldInLoose and bPromisedInAlt.
	emptyLocalPromTier := promisor.WrapStore(newMemPromisorBackingStore(object.SHA1))
	altBase := newMemPromisorBackingStore(object.SHA1)
	_ = altBase.Persist(ctx, anchor)
	altPromTier := &plainPromisorMapMember{
		memPromisorBackingStore: altBase,
		promObjs:                []object.ID{anchor.ID()},
		promised: map[object.ID]object.ID{
			bHeldInLoose.ID():   anchor.ID(),
			bPromisedInAlt.ID(): anchor.ID(),
		},
	}

	unwrappedUnion := &stubUnwrappedCompositeUnion{
		format:  object.SHA1,
		primary: emptyLocalPromTier,
		members: []object.Reader{looseTier, emptyLocalPromTier, altPromTier},
	}

	// 1. FormatMismatchError beats cancelled context on promisor.IsPromised.
	b256, _ := object.NewBlob(ctx, object.SHA256, object.NewStringContent("sha256\n"))
	cancCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := promisor.IsPromised(cancCtx, unwrappedUnion, b256.ID()); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("IsPromised(canceled, SHA256) = %v, want ErrFormatMismatch", err)
	}

	// 2. Held in tier 0 (loose) is NOT reported as promised even though tier 2 promises it!
	if srcID, ok, err := promisor.IsPromised(ctx, unwrappedUnion, bHeldInLoose.ID()); err != nil || ok || srcID.IsSet() {
		t.Fatalf("IsPromised(held in loose) = (%s, %v, %v), want (unset, false, nil)", srcID, ok, err)
	}

	// 3. Promised in tier 2 (altPromTier) IS discovered even though tier 1 (primary) is an empty PromisorChecker!
	if srcID, ok, err := promisor.IsPromised(ctx, unwrappedUnion, bPromisedInAlt.ID()); err != nil || !ok || srcID != anchor.ID() {
		t.Fatalf("IsPromised(promised in alt tier) = (%s, %v, %v), want (%s, true, nil)", srcID, ok, err, anchor.ID())
	}
	if _, ok, err := promisor.IsPromised(ctx, unwrappedUnion, bPlainMissing.ID()); err != nil || ok {
		t.Fatalf("IsPromised(plain missing) = (%v, %v), want (false, nil)", ok, err)
	}

	// 4. Prefetch over NewPromisorReader(unwrappedUnion, fetcher) without WrapClassifier fetches ONLY bPromisedInAlt!
	var fetched []object.ID
	pr := promisor.NewReader(unwrappedUnion, promisor.FetcherFunc(func(fCtx context.Context, ids ...object.ID) error {
		fetched = append(fetched, ids...)
		for _, id := range ids {
			if id == bPromisedInAlt.ID() {
				_ = looseTier.Persist(fCtx, bPromisedInAlt)
			}
		}
		return nil
	}))
	if err := promisor.Prefetch(ctx, pr, bHeldInLoose.ID(), bPromisedInAlt.ID()); err != nil {
		t.Fatalf("Prefetch(unwrappedUnion): %v", err)
	}
	if !slices.Equal(fetched, []object.ID{bPromisedInAlt.ID()}) {
		t.Fatalf("Prefetch fetched = %v, want [%s]", fetched, bPromisedInAlt.ID())
	}
	if err := promisor.Prefetch(ctx, pr, bPlainMissing.ID()); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("Prefetch(plain missing) = %v, want ErrNotFound", err)
	}

	// 5. Erroring MemberReadersContext propagates from both promisor.IsPromised and promisor.Prefetch!
	errUnion := &stubUnwrappedCompositeUnion{
		format:  object.SHA1,
		primary: emptyLocalPromTier,
		err:     &object.CorruptError{Detail: "corrupt tier source"},
	}
	if _, _, err := promisor.IsPromised(ctx, errUnion, bPlainMissing.ID()); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("IsPromised(errUnion) = %v, want ErrCorrupt", err)
	}
	errPR := promisor.NewReader(errUnion, promisor.FetcherFunc(func(context.Context, ...object.ID) error { return nil }))
	if err := promisor.Prefetch(ctx, errPR, bPlainMissing.ID()); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("Prefetch(errUnion) = %v, want ErrCorrupt", err)
	}

	// 6. classified{Blob,Tree,Commit,Tag} preserve outer BoundReader and Formatter, and omit Formatter when base lacks it.
	clfR := promisor.NewClassifierReader(looseTier)
	if f, ok := clfR.(object.Formatter); !ok || f.Format() != object.SHA1 {
		t.Fatalf("NewClassifierReader(formatted) Formatter = (%v, %v), want SHA1", f, ok)
	}
	if _, ok := promisor.NewClassifierReader(plainReaderOnly{r: looseTier}).(object.Formatter); ok {
		t.Fatal("NewClassifierReader(unformatted) unexpectedly implemented object.Formatter")
	}
	clfBlob, err := clfR.Object(ctx, bHeldInLoose.ID())
	if err != nil {
		t.Fatal(err)
	}
	if got := object.BoundReader(clfBlob); got != clfR {
		t.Fatalf("BoundReader(classifiedBlob) = %v, want clfR", got)
	}
	if bor, ok := clfR.(object.BoundObjectReader); !ok {
		t.Fatal("expected BoundObjectReader on formatted NewClassifierReader")
	} else {
		nilBoundObj, bErr := bor.ObjectBoundTo(ctx, bHeldInLoose.ID(), nil)
		if bErr != nil || object.BoundReader(nilBoundObj) != clfR {
			t.Fatalf("ObjectBoundTo(..., nil) BoundReader = (%v, %v), want clfR", object.BoundReader(nilBoundObj), bErr)
		}
	}
	if plainSrcs, dErr := promisor.DiscoverSources(ctx, clfR); dErr != nil || len(plainSrcs) != 0 {
		t.Fatalf("DiscoverSources(NewClassifierReader(plain formatted)) = (%v, %v), want 0 sources", plainSrcs, dErr)
	}
	if promSrcs, dErr := promisor.DiscoverSources(ctx, promisor.NewClassifierReader(altPromTier)); dErr != nil || len(promSrcs) != 1 {
		t.Fatalf("DiscoverSources(NewClassifierReader(promisor formatted)) = (%d, %v), want 1 source", len(promSrcs), dErr)
	}
	reboundBlob := object.BindReader(clfBlob, pr)
	if got := object.BoundReader(reboundBlob); got != pr {
		t.Fatalf("BoundReader(rebound classifiedBlob) = %v, want pr", got)
	}
}

func TestDiscoverSourcesRespectsInterceptionAndWithholdsMutators(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	anchor, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("anchor\n"))
	promised, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("promised\n"))
	base := newMemPromisorBackingStore(object.SHA1)
	_ = base.Persist(ctx, anchor)
	promMember := &plainPromisorMapMember{
		memPromisorBackingStore: base,
		promObjs:                []object.ID{anchor.ID()},
		promised:                map[object.ID]object.ID{promised.ID(): anchor.ID()},
	}

	wrapped := object.WrapValidator(promMember, object.ValidatorFunc(func(context.Context, object.Object) error {
		return errors.New("denied")
	}))
	srcs, err := promisor.DiscoverSources(ctx, wrapped)
	if err != nil {
		t.Fatalf("DiscoverSources(WrapValidator): %v", err)
	}
	if len(srcs) != 1 {
		t.Fatalf("DiscoverSources(WrapValidator) len = %d, want 1 (no duplicate raw store)", len(srcs))
	}
	if _, ok := srcs[0].(object.Persister); ok {
		t.Fatal("DiscoverSources leaked object.Persister")
	}
	if _, ok := srcs[0].(*plainPromisorMapMember); ok {
		t.Fatal("DiscoverSources leaked concrete *plainPromisorMapMember")
	}
	pObjs, err := srcs[0].PromisorObjects(ctx)
	if err != nil || !slices.Equal(pObjs, []object.ID{anchor.ID()}) {
		t.Fatalf("srcs[0].PromisorObjects = (%v, %v), want [%s]", pObjs, err, anchor.ID())
	}

	if nilSrcs, err := promisor.DiscoverSources(ctx, nil); err != nil || len(nilSrcs) != 0 {
		t.Fatalf("DiscoverSources(nil) = (%v, %v), want empty nil", nilSrcs, err)
	}
}

type restrictedPromisorUnion struct {
	*stubUnwrappedCompositeUnion
	mask object.CapabilityRestriction
}

func (u *restrictedPromisorUnion) CapabilityRestrictions() object.CapabilityRestriction {
	return u.mask
}

type guardedPromisorInterceptorReader struct {
	object.Reader
	guarded []object.GuardedCapability
	mask    object.CapabilityRestriction
}

func (r guardedPromisorInterceptorReader) UnwrapStore() object.Reader { return r.Reader }
func (r guardedPromisorInterceptorReader) GuardedInterceptedCapabilities() []object.GuardedCapability {
	return r.guarded
}
func (r guardedPromisorInterceptorReader) CapabilityRestrictions() object.CapabilityRestriction {
	return r.mask
}

func TestPromisorDiscoveryAndLookupHonorRestrictAllAndGuardedInterceptor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	anchor, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("anchor-r\n"))
	promised, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("promised-r\n"))
	base := newMemPromisorBackingStore(object.SHA1)
	_ = base.Persist(ctx, anchor)
	promMember := &plainPromisorMapMember{
		memPromisorBackingStore: base,
		promObjs:                []object.ID{anchor.ID()},
		promised:                map[object.ID]object.ID{promised.ID(): anchor.ID()},
	}

	// Composite MemberReaderProvider implementing CapabilityRestrictor(RestrictAll) blocks member promisor discovery and IsPromised.
	blockedUnion := &restrictedPromisorUnion{
		stubUnwrappedCompositeUnion: &stubUnwrappedCompositeUnion{
			format:  object.SHA1,
			primary: base,
			members: []object.Reader{promMember},
		},
		mask: object.RestrictAll,
	}
	if srcs, err := promisor.DiscoverSources(ctx, blockedUnion); err != nil || len(srcs) != 0 {
		t.Fatalf("DiscoverSources(RestrictAll union) = (%d, %v), want (0, nil)", len(srcs), err)
	}
	if _, ok, err := promisor.IsPromised(ctx, blockedUnion, promised.ID()); err != nil || ok {
		t.Fatalf("IsPromised(RestrictAll union) = (%v, %v), want (false, nil)", ok, err)
	}

	// GuardedCapabilityInterceptor exposes non-RestrictAll promisor capability and withholds RestrictAll candidate.
	plainEmpty := newMemPromisorBackingStore(object.SHA1)
	guardedVisible := guardedPromisorInterceptorReader{
		Reader: plainEmpty,
		guarded: []object.GuardedCapability{
			{Value: promMember, Restrictions: object.RestrictConcrete},
		},
	}
	if srcs, err := promisor.DiscoverSources(ctx, guardedVisible); err != nil || len(srcs) != 1 {
		t.Fatalf("DiscoverSources(GuardedCapabilityInterceptor) = (%d, %v), want (1, nil)", len(srcs), err)
	}
	if _, ok, err := promisor.IsPromised(ctx, guardedVisible, promised.ID()); err != nil || !ok {
		t.Fatalf("IsPromised(GuardedCapabilityInterceptor) = (%v, %v), want (true, nil)", ok, err)
	}
	if pMap, err := promisor.PromisedIDMap(ctx, guardedVisible); err != nil || pMap[promised.ID()] != anchor.ID() {
		t.Fatalf("PromisedIDMap(GuardedCapabilityInterceptor) = (%v, %v), want [%s]=%s", pMap, err, promised.ID(), anchor.ID())
	}

	guardedHidden := guardedPromisorInterceptorReader{
		Reader: promMember,
		guarded: []object.GuardedCapability{
			{Value: promMember, Restrictions: object.RestrictAll},
		},
		mask: object.RestrictAll,
	}
	if srcs, err := promisor.DiscoverSources(ctx, guardedHidden); err != nil || len(srcs) != 0 {
		t.Fatalf("DiscoverSources(RestrictAll guarded) = (%d, %v), want (0, nil)", len(srcs), err)
	}
	if _, ok, err := promisor.IsPromised(ctx, guardedHidden, promised.ID()); err != nil || ok {
		t.Fatalf("IsPromised(RestrictAll guarded) = (%v, %v), want (false, nil)", ok, err)
	}
}
