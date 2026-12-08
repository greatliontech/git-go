package promisor_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"pgregory.net/rapid"
)

type memPromisorBackingStore struct {
	mu      sync.RWMutex
	format  object.Format
	objects map[object.ID]memPromisorEntry
}

type memPromisorEntry struct {
	kind object.Kind
	data []byte
}

func newMemPromisorBackingStore(format object.Format) *memPromisorBackingStore {
	return &memPromisorBackingStore{
		format:  format,
		objects: make(map[object.ID]memPromisorEntry),
	}
}

func (s *memPromisorBackingStore) Format() object.Format { return s.format }

func (s *memPromisorBackingStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return false, err
	}
	s.mu.RLock()
	_, ok := s.objects[id]
	s.mu.RUnlock()
	return ok, nil
}

func (s *memPromisorBackingStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	s.mu.RLock()
	rec, ok := s.objects[id]
	s.mu.RUnlock()
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return object.NewLazyObject(id, rec.kind, object.NewBytesContent(rec.data), s)
}

func (s *memPromisorBackingStore) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	norm, err := object.AdmitResolvePrefix(ctx, s.format, 0, hexPrefix)
	if err != nil {
		return object.ID{}, err
	}
	s.mu.RLock()
	var matches []object.ID
	for id := range s.objects {
		if object.MatchesPrefix(id, norm) {
			matches = append(matches, id)
		}
	}
	s.mu.RUnlock()
	object.SortIDs(matches)
	if len(matches) == 0 {
		return object.ID{}, &object.MissingObjectError{}
	}
	if len(matches) > 1 {
		return object.ID{}, &object.AmbiguousPrefixError{Prefix: hexPrefix, Candidates: matches}
	}
	return matches[0], nil
}

func (s *memPromisorBackingStore) Each(ctx context.Context, fn func(object.ID) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.RLock()
	ids := make([]object.ID, 0, len(s.objects))
	for id := range s.objects {
		ids = append(ids, id)
	}
	s.mu.RUnlock()
	object.SortIDs(ids)
	for _, id := range ids {
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

func (s *memPromisorBackingStore) Persist(ctx context.Context, objs ...object.Object) error {
	batch, err := object.CollectPersistBatch(ctx, s.format, s, nil, objs...)
	if err != nil || len(objs) == 0 {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range batch {
		id := e.Object.ID()
		if held, ok := s.objects[id]; ok {
			if held.kind != e.Kind || !bytes.Equal(held.data, e.Data) {
				return &object.IDCollisionError{ID: id, ExpectedKind: held.kind, ActualKind: e.Kind}
			}
			continue
		}
		s.objects[id] = memPromisorEntry{kind: e.Kind, data: bytes.Clone(e.Data)}
	}
	return nil
}

func (s *memPromisorBackingStore) Delete(ctx context.Context, ids ...object.ID) error {
	for _, id := range ids {
		if err := object.AdmitLookup(ctx, s.format, id); err != nil {
			return err
		}
	}
	s.mu.Lock()
	for _, id := range ids {
		delete(s.objects, id)
	}
	s.mu.Unlock()
	return nil
}

type nonDeletablePromisorBase struct {
	inner *memPromisorBackingStore
}

func (n nonDeletablePromisorBase) Format() object.Format { return n.inner.Format() }
func (n nonDeletablePromisorBase) Has(ctx context.Context, id object.ID) (bool, error) {
	return n.inner.Has(ctx, id)
}
func (n nonDeletablePromisorBase) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return n.inner.Object(ctx, id)
}
func (n nonDeletablePromisorBase) ResolvePrefix(ctx context.Context, pfx string) (object.ID, error) {
	return n.inner.ResolvePrefix(ctx, pfx)
}
func (n nonDeletablePromisorBase) Each(ctx context.Context, fn func(object.ID) error) error {
	return n.inner.Each(ctx, fn)
}
func (n nonDeletablePromisorBase) Persist(ctx context.Context, objs ...object.Object) error {
	return n.inner.Persist(ctx, objs...)
}

func TestWrapStoreLifecycleProvenanceDeleteAndHydration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected WrapStore(nil) to panic")
			}
		}()
		_ = promisor.WrapStore(nil)
	}()

	backing := newMemPromisorBackingStore(object.SHA1)
	ws := promisor.WrapStore(backing)
	if object.UnwrapStore(ws) != backing {
		t.Fatal("UnwrapStore(ws) != backing")
	}

	// Build commit -> tree -> {localBlob, omittedBlob}
	localBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("local-payload\n"))
	omittedBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("omitted-remote-payload\n"))
	omittedStub, _ := object.NewLazyObject(omittedBlob.ID(), object.KindBlob, nil, backing)

	eLocal, _ := object.NewEntry("local.txt", object.ModeRegular, localBlob)
	eOmitted, _ := object.NewEntry("omitted.txt", object.ModeRegular, omittedStub)
	tree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{eLocal, eOmitted})
	ident := object.Identity{Name: "A", Email: "a@b", When: object.RecordedTime{Seconds: 1700000000}}
	commit, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("partial clone commit\n"),
	})

	if err := ws.PersistPromisor(ctx, commit); err != nil {
		t.Fatalf("PersistPromisor: %v", err)
	}

	// Local membership Has reports false for unhydrated promised objects.
	if has, err := ws.Has(ctx, omittedBlob.ID()); err != nil || has {
		t.Fatalf("ws.Has(omittedBlob) = (%v, %v), want (false, nil)", has, err)
	}
	if has, err := ws.Has(ctx, localBlob.ID()); err != nil || !has {
		t.Fatalf("ws.Has(localBlob) = (%v, %v), want (true, nil)", has, err)
	}

	// PromisorObjects reports sorted held promisor objects; PromisedIDs reports only absent promised targets.
	promObjs, err := ws.PromisorObjects(ctx)
	if err != nil {
		t.Fatalf("PromisorObjects: %v", err)
	}
	wantPromObjs := object.NormalizeIDSet([]object.ID{commit.ID(), tree.ID(), localBlob.ID()})
	if !slices.Equal(promObjs, wantPromObjs) {
		t.Fatalf("PromisorObjects = %v, want %v", promObjs, wantPromObjs)
	}
	promIDs, err := ws.PromisedIDs(ctx)
	if err != nil || !slices.Equal(promIDs, []object.ID{omittedBlob.ID()}) {
		t.Fatalf("PromisedIDs = (%v, %v), want [%s]", promIDs, err, omittedBlob.ID())
	}
	if srcID, ok, err := ws.IsPromised(ctx, omittedBlob.ID()); err != nil || !ok || srcID != tree.ID() {
		t.Fatalf("IsPromised(omittedBlob) = (%s, %v, %v), want (%s, true, nil)", srcID, ok, err, tree.ID())
	}
	if _, ok, err := ws.IsPromised(ctx, localBlob.ID()); err != nil || ok {
		t.Fatalf("IsPromised(localBlob) = (%v, %v), want (false, nil)", ok, err)
	}

	// Unpromised missing ID still returns MissingObjectError, whereas promised absent ID returns PromisedError.
	unknownID, _ := object.ParseID(object.SHA1, strings.Repeat("f", 40))
	if _, err := ws.Object(ctx, unknownID); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("ws.Object(unknown) = %v, want ErrMissing", err)
	}
	_, pErr := ws.Object(ctx, omittedBlob.ID())
	var gotPE *promisor.PromisedError
	if !errors.As(pErr, &gotPE) || gotPE.ID != omittedBlob.ID() || gotPE.SourceID != tree.ID() {
		t.Fatalf("ws.Object(omittedBlob) = %v, want PromisedError(ID=%s, SourceID=%s)", pErr, omittedBlob.ID(), tree.ID())
	}

	// Wrapping in NewPromisorReader lazily hydrates omittedBlob into backing store with zero disk files.
	pr := promisor.NewReader(ws, promisor.FetcherFunc(func(ctx context.Context, ids ...object.ID) error {
		for _, id := range ids {
			if id == omittedBlob.ID() {
				if err := ws.Persist(ctx, omittedBlob); err != nil {
					return err
				}
			}
		}
		return nil
	}))
	hydrated, err := pr.Object(ctx, omittedBlob.ID())
	if err != nil {
		t.Fatalf("pr.Object(omittedBlob): %v", err)
	}
	if data, err := object.ReadAll(ctx, hydrated); err != nil || string(data) != "omitted-remote-payload\n" {
		t.Fatalf("ReadAll(hydrated) = (%q, %v)", data, err)
	}
	if has, _ := ws.Has(ctx, omittedBlob.ID()); !has {
		t.Fatal("expected omittedBlob to be held locally after hydration")
	}
	if promIDsAfter, _ := ws.PromisedIDs(ctx); len(promIDsAfter) != 0 {
		t.Fatalf("expected PromisedIDs empty after hydration, got %v", promIDsAfter)
	}

	// Deleting omittedBlob makes it promised again while tree remains held; deleting tree prunes provenance.
	del, ok := object.UnwrapAs[object.Deleter](ws)
	if !ok {
		t.Fatal("expected UnwrapAs[object.Deleter](ws) == true")
	}
	if err := del.Delete(ctx, omittedBlob.ID()); err != nil {
		t.Fatalf("Delete(omittedBlob): %v", err)
	}
	if _, isProm, _ := ws.IsPromised(ctx, omittedBlob.ID()); !isProm {
		t.Fatal("expected omittedBlob to become promised again while promisor tree remains held")
	}
	if err := del.Delete(ctx, tree.ID()); err != nil {
		t.Fatalf("Delete(tree): %v", err)
	}
	if _, isProm, _ := ws.IsPromised(ctx, omittedBlob.ID()); isProm {
		t.Fatal("expected omittedBlob provenance pruned once promisor tree is deleted")
	}

	// Non-deletable base does not expose Deleter through UnwrapAs.
	nonDelWS := promisor.WrapStore(nonDeletablePromisorBase{inner: newMemPromisorBackingStore(object.SHA1)})
	if _, ok := object.UnwrapAs[object.Deleter](nonDelWS); ok {
		t.Fatal("WrapStore over non-Deleter base falsely exposed object.Deleter")
	}

	// Regression: PersistPromisor on treeless/partial clone with omitted KindTree, KindCommit, and KindTag links,
	// and partial Delete error clearing deleted IDs' promisor provenance.
	treelessBacking := newMemPromisorBackingStore(object.SHA1)
	treelessWS := promisor.WrapStore(treelessBacking)
	omittedSubTreeID, _ := object.ParseID(object.SHA1, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	omittedParentID, _ := object.ParseID(object.SHA1, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	omittedSubTree, _ := object.NewLazyObject(omittedSubTreeID, object.KindTree, nil, treelessWS)
	omittedParent, _ := object.NewLazyObject(omittedParentID, object.KindCommit, nil, treelessWS)
	subEnt, _ := object.NewEntry("omitted-dir", object.ModeDir, omittedSubTree)
	rootPromTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{subEnt})
	if err != nil {
		t.Fatalf("NewTree(omittedSubTree): %v", err)
	}
	ident2 := object.Identity{Name: "A", Email: "a@b", When: object.RecordedTime{Seconds: 1700000000}}
	promCommit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      rootPromTree,
		Parents:   []object.Commit{omittedParent.(object.Commit)},
		Author:    ident2,
		Committer: ident2,
		Message:   object.NewStringContent("treeless commit\n"),
	})
	if err != nil {
		t.Fatalf("NewCommit: %v", err)
	}
	if err := treelessWS.PersistPromisor(ctx, promCommit); err != nil {
		t.Fatalf("PersistPromisor(treeless commit with omitted subtree & parent): %v", err)
	}
	if _, promised, err := treelessWS.IsPromised(ctx, omittedSubTreeID); err != nil || !promised {
		t.Fatalf("IsPromised(omittedSubTreeID) = (%v, %v), want true", promised, err)
	}
	if _, promised, err := treelessWS.IsPromised(ctx, omittedParentID); err != nil || !promised {
		t.Fatalf("IsPromised(omittedParentID) = (%v, %v), want true", promised, err)
	}

	// Partial Delete failure where rootPromTree is deleted before failing on a second ID must clear rootPromTree provenance.
	partialDelBase := &partialFailDeleteStore{memPromisorBackingStore: treelessBacking, failOn: promCommit.ID()}
	partialWS := promisor.WrapStore(partialDelBase)
	_ = partialWS.PersistPromisor(ctx, promCommit)
	partialDel, _ := object.UnwrapAs[object.Deleter](partialWS)
	if err := partialDel.Delete(ctx, rootPromTree.ID(), promCommit.ID()); err == nil {
		t.Fatal("expected partial Delete error")
	}
	_ = partialWS.Persist(ctx, rootPromTree)
	promHeldAfter, err := partialWS.PromisorObjects(ctx)
	if err != nil || slices.Contains(promHeldAfter, rootPromTree.ID()) {
		t.Fatalf("expected rootPromTree provenance cleared after partial Delete + non-promisor Persist, got %v (err=%v)", promHeldAfter, err)
	}
}

type partialFailDeleteStore struct {
	*memPromisorBackingStore
	failOn object.ID
}

func (s *partialFailDeleteStore) Delete(ctx context.Context, ids ...object.ID) error {
	for _, id := range ids {
		if id == s.failOn {
			return errors.New("simulated delete error")
		}
		if err := s.memPromisorBackingStore.Delete(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

func TestWrapStoreRapidProperties(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		backing := newMemPromisorBackingStore(object.SHA1)
		ws := promisor.WrapStore(backing)

		nEntries := rapid.IntRange(1, 5).Draw(rt, "nEntries")
		var entries []object.Entry
		expectedAbsent := make(map[object.ID]bool)
		for i := range nEntries {
			blob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte{byte(i + 1), 'x'}))
			if err != nil {
				rt.Fatal(err)
			}
			omit := rapid.Bool().Draw(rt, "omit")
			target := object.Object(blob)
			if omit {
				target, _ = object.NewLazyObject(blob.ID(), object.KindBlob, nil, backing)
				expectedAbsent[blob.ID()] = true
			}
			ent, err := object.NewEntry(string(rune('a'+i)), object.ModeRegular, target)
			if err != nil {
				rt.Fatal(err)
			}
			entries = append(entries, ent)
		}
		tree, err := object.NewTree(ctx, object.SHA1, entries)
		if err != nil {
			rt.Fatal(err)
		}
		if err := ws.PersistPromisor(ctx, tree); err != nil {
			rt.Fatal(err)
		}
		promIDs, err := ws.PromisedIDs(ctx)
		if err != nil {
			rt.Fatal(err)
		}
		var want []object.ID
		for id := range expectedAbsent {
			want = append(want, id)
		}
		want = object.NormalizeIDSet(want)
		if !slices.Equal(promIDs, want) {
			rt.Fatalf("PromisedIDs = %v, want %v", promIDs, want)
		}
	})
}

type sizedMemPromisorStore struct {
	*memPromisorBackingStore
}

func (s *sizedMemPromisorStore) StoredSize(ctx context.Context, id object.ID) (uint64, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return 0, err
	}
	s.mu.RLock()
	rec, ok := s.objects[id]
	s.mu.RUnlock()
	if !ok {
		return 0, &object.MissingObjectError{ID: id}
	}
	return uint64(len(rec.data)) + 16, nil
}

func TestWrapStoreStoredSizeClassificationAndCapabilityGate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	bHeld, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("held"))
	bAbsentPromised, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("promised"))
	bPlainMissing, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("missing"))

	// 1. Base lacking StoredSizeReader does not advertise StoredSizeReader.
	plainBacking := newMemPromisorBackingStore(object.SHA1)
	plainWS := promisor.WrapStore(plainBacking)
	if _, ok := object.UnwrapAs[object.StoredSizeReader](plainWS); ok {
		t.Fatal("UnwrapAs[StoredSizeReader](plainWS) = true, want false")
	}
	if _, err := object.StoredSize(ctx, plainWS, bHeld.ID()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("StoredSize(plainWS) = %v, want ErrCapabilityUnavailable", err)
	}

	// 2. Base implementing StoredSizeReader intercepts StoredSize and upgrades absent promised misses to *PromisedError.
	sizedBacking := &sizedMemPromisorStore{memPromisorBackingStore: newMemPromisorBackingStore(object.SHA1)}
	ws := promisor.WrapStore(sizedBacking)
	if _, ok := object.UnwrapAs[object.StoredSizeReader](ws); !ok {
		t.Fatal("UnwrapAs[StoredSizeReader](ws) = false, want true")
	}

	lazyPromised, _ := object.NewLazyObject(bAbsentPromised.ID(), object.KindBlob, nil, sizedBacking)
	eHeld, _ := object.NewEntry("held.txt", object.ModeRegular, bHeld)
	eProm, _ := object.NewEntry("prom.txt", object.ModeRegular, lazyPromised)
	promTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{eHeld, eProm})
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.PersistPromisor(ctx, promTree); err != nil {
		t.Fatalf("PersistPromisor: %v", err)
	}

	szHeld, err := object.StoredSize(ctx, ws, bHeld.ID())
	if err != nil || szHeld != uint64(len("held"))+16 {
		t.Fatalf("StoredSize(held) = (%d, %v), want (%d, nil)", szHeld, err, len("held")+16)
	}
	_, promErr := object.StoredSize(ctx, ws, bAbsentPromised.ID())
	var pe *promisor.PromisedError
	if !errors.Is(promErr, promisor.ErrPromised) || !errors.As(promErr, &pe) || pe.SourceID != promTree.ID() {
		t.Fatalf("StoredSize(absentPromised) = %v, want *PromisedError from %s", promErr, promTree.ID())
	}
	if _, err := object.StoredSize(ctx, ws, bPlainMissing.ID()); !errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
		t.Fatalf("StoredSize(plainMissing) = %v, want ErrNotFound", err)
	}
}
