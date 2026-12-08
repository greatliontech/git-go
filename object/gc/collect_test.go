package gc_test

import (
	"context"
	"errors"
	"io"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
)

type readerWithoutFormatter struct {
	r object.Reader
}

func (w readerWithoutFormatter) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return w.r.Object(ctx, id)
}

type readerWithoutScanner struct {
	format object.Format
	r      object.Reader
}

func (w readerWithoutScanner) Format() object.Format { return w.format }
func (w readerWithoutScanner) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return w.r.Object(ctx, id)
}

type plainNoShallowStore struct {
	format object.Format
	objs   map[object.ID]object.Object
}

func (s *plainNoShallowStore) Format() object.Format { return s.format }

func (s *plainNoShallowStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	obj, ok := s.objs[id]
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return obj, nil
}

func (s *plainNoShallowStore) Each(ctx context.Context, fn func(object.ID) error) error {
	ids := slices.Collect(maps.Keys(s.objs))
	object.SortIDs(ids)
	for _, id := range ids {
		if err := fn(id); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (s *plainNoShallowStore) Delete(_ context.Context, ids ...object.ID) error {
	for _, id := range ids {
		delete(s.objs, id)
	}
	return nil
}

func TestCollectAndReachabilityClosure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	defOpts := gc.DefaultCollectOptions()
	if defOpts.Retention != gc.RetentionRemoveRemovable || !defOpts.Cutoff.IsZero() || defOpts.Precious {
		t.Fatalf("unexpected DefaultCollectOptions(): %+v", defOpts)
	}

	store := newMemGCStore(object.SHA1)
	bReach, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("reachable blob")))
	bUnreachOld, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("unreachable old blob")))
	bUnreachRecent, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("unreachable recent blob")))
	fEntry, _ := object.NewEntry("f.txt", object.ModeRegular, bReach)
	tree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{fEntry})
	ident := object.Identity{Name: "A", Email: "a@b.c", When: object.RecordedTime{Seconds: 1700000000}}
	missingParent, _ := object.ParseID(object.SHA1, "9999999999999999999999999999999999999999")
	missingParentStub, _ := object.NewLazyObject(missingParent, object.KindCommit, object.NewBytesContent(nil), nil)
	commit, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Parents:   []object.Commit{missingParentStub.(object.Commit)},
		Author:    ident,
		Committer: ident,
		Message:   object.NewBytesContent([]byte("shallow commit\n")),
	})

	t0 := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	for _, o := range []object.Object{bReach, bUnreachOld, bUnreachRecent, tree, commit} {
		store.objs[o.ID()] = o
		store.ages[o.ID()] = t0.Add(-1 * time.Hour)
	}
	store.ages[bUnreachRecent.ID()] = t0.Add(-1 * time.Minute)

	// Without shallow boundary, missingParent causes Collect to refuse removal with ErrRemovalRefused.
	_, err := gc.Collect(ctx, store, gc.CollectOptions{
		RootSources: []gc.RootSource{gc.StaticRoots(commit.ID())},
		Cutoff:      t0.Add(-10 * time.Minute),
	})
	if !errors.Is(err, gc.ErrRemovalRefused) {
		t.Fatalf("Collect with unexcused missing parent = %v, want ErrRemovalRefused", err)
	}

	// Mark commit as shallow boundary on store; Precious=true refuses deletion.
	store.shallow = []object.ID{commit.ID()}
	_, err = gc.Collect(ctx, store, gc.CollectOptions{
		RootSources: []gc.RootSource{gc.StaticRoots(commit.ID())},
		Cutoff:      t0.Add(-10 * time.Minute),
		Precious:    true,
	})
	if !errors.Is(err, gc.ErrRemovalRefused) {
		t.Fatalf("Collect with Precious=true = %v, want ErrRemovalRefused", err)
	}

	// Normal Collect prunes bUnreachOld while retaining reachable objects and bUnreachRecent.
	res, err := gc.Collect(ctx, store, gc.CollectOptions{
		RootSources: []gc.RootSource{gc.StaticRoots(commit.ID())},
		Cutoff:      t0.Add(-10 * time.Minute),
	})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if !slices.Equal(res.RemovedIDs, []object.ID{bUnreachOld.ID()}) {
		t.Fatalf("RemovedIDs = %v, want [%s]", res.RemovedIDs, bUnreachOld.ID())
	}
	if _, stillHasOld := store.objs[bUnreachOld.ID()]; stillHasOld {
		t.Fatalf("expected bUnreachOld to be deleted from store")
	}
	if _, hasRecent := store.objs[bUnreachRecent.ID()]; !hasRecent {
		t.Fatalf("expected bUnreachRecent within grace cutoff to be retained")
	}

	// Regression: stacked verify + shallow + promisor decorators unwrap Formatter, Scanner, Deleter, and ShallowSource via UnwrapAs.
	plain := &plainNoShallowStore{
		format: object.SHA1,
		objs: map[object.ID]object.Object{
			bReach.ID():      bReach,
			bUnreachOld.ID(): bUnreachOld,
			tree.ID():        tree,
			commit.ID():      commit,
		},
	}
	stacked := object.NewVerifyingReader(
		promisor.NewReader(
			shallow.WithBoundaries(plain, []object.ID{commit.ID()}),
			nil,
		),
	)
	shallowRes, err := gc.Collect(ctx, stacked, gc.CollectOptions{
		RootSources: []gc.RootSource{gc.StaticRoots(commit.ID())},
	})
	if err != nil {
		t.Fatalf("Collect over stacked decorators failed: %v", err)
	}
	if !slices.Equal(shallowRes.RemovedIDs, []object.ID{bUnreachOld.ID()}) {
		t.Fatalf("Collect over stacked decorators RemovedIDs = %v, want [%s]", shallowRes.RemovedIDs, bUnreachOld.ID())
	}

	// Missing Formatter or Scanner returns ErrCapabilityUnavailable.
	if _, err := gc.Collect(ctx, readerWithoutFormatter{r: plain}, gc.CollectOptions{}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Collect without Formatter = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := gc.Collect(ctx, readerWithoutScanner{format: object.SHA1, r: plain}, gc.CollectOptions{}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Collect without Scanner = %v, want ErrCapabilityUnavailable", err)
	}

	// Test invalid RetentionMode and ID admission precedence (FormatMismatch > InvalidLookupArgument > ctx.Err).
	if _, err := gc.Collect(ctx, store, gc.CollectOptions{Retention: gc.RetentionMode(99)}); !errors.Is(err, gc.ErrInvalidOptions) {
		t.Fatalf("Collect with invalid Retention = %v, want ErrInvalidOptions", err)
	}
	if _, err := gc.ComputeReachabilityClosure(ctx, gc.ClosureInput{Reader: store, Retention: gc.RetentionMode(99)}); !errors.Is(err, gc.ErrInvalidOptions) {
		t.Fatalf("ComputeReachabilityClosure with invalid Retention = %v, want ErrInvalidOptions", err)
	}
	sha256ID, _ := object.ParseID(object.SHA256, "1111111111111111111111111111111111111111111111111111111111111111")
	nullSHA1, _ := object.SHA1.NullID()
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := gc.ComputeReachabilityClosure(cctx, gc.ClosureInput{
		Reader:       store,
		LiveRoots:    []object.ID{nullSHA1},
		RecentWrites: []object.ID{sha256ID},
	}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ComputeReachabilityClosure FormatMismatch precedence got %v, want ErrFormatMismatch", err)
	}
	if _, err := gc.ComputeReachabilityClosure(cctx, gc.ClosureInput{
		Reader:       store,
		RecentWrites: []object.ID{nullSHA1},
	}); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("ComputeReachabilityClosure InvalidLookupArgument precedence got %v, want ErrInvalidLookupArgument", err)
	}

	// RetentionEvictPromisor does not treat PromisorObjects as protected roots.
	bPromUnreach, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("promisor unreachable")))
	store.objs[bPromUnreach.ID()] = bPromUnreach
	store.ages[bPromUnreach.ID()] = t0.Add(-1 * time.Hour)
	store.promObj = []object.ID{bPromUnreach.ID()}
	evictRes, err := gc.Collect(ctx, store, gc.CollectOptions{
		RootSources: []gc.RootSource{gc.StaticRoots(commit.ID())},
		Retention:   gc.RetentionEvictPromisor,
		Cutoff:      t0.Add(-10 * time.Minute),
	})
	if err != nil {
		t.Fatalf("Collect(RetentionEvictPromisor): %v", err)
	}
	if !slices.Contains(evictRes.RemovedIDs, bPromUnreach.ID()) {
		t.Fatalf("expected bPromUnreach removed under RetentionEvictPromisor, got %v", evictRes.RemovedIDs)
	}

	// Regression: gc.Collect over promisor.NewReader with a non-nil Fetcher must NOT trigger remote hydration!
	partialBacking := newMemGCStore(object.SHA1)
	omittedID, _ := object.ParseID(object.SHA1, "cccccccccccccccccccccccccccccccccccccccc")
	omittedStub, _ := object.NewLazyObject(omittedID, object.KindBlob, nil, partialBacking)
	promEnt, _ := object.NewEntry("omitted.bin", object.ModeRegular, omittedStub)
	promTree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{promEnt})
	partialBacking.objs[promTree.ID()] = promTree
	partialBacking.promObj = []object.ID{promTree.ID()}
	partialBacking.promIDs = []object.ID{omittedID}
	fetchInvoked := false
	fetchingPromReader := promisor.NewReader(partialBacking, promisor.FetcherFunc(func(context.Context, ...object.ID) error {
		fetchInvoked = true
		return errors.New("unexpected remote fetch during local GC")
	}))
	gcPromRes, err := gc.Collect(ctx, fetchingPromReader, gc.CollectOptions{
		RootSources: []gc.RootSource{gc.StaticRoots(promTree.ID())},
	})
	if err != nil {
		t.Fatalf("Collect(fetchingPromReader) failed: %v", err)
	}
	if fetchInvoked {
		t.Fatal("gc.Collect triggered remote Fetcher hydration during local reachability walk")
	}
	if !slices.Equal(gcPromRes.RetainedIDs, []object.ID{promTree.ID()}) {
		t.Fatalf("gcPromRes.RetainedIDs = %v, want [%s]", gcPromRes.RetainedIDs, promTree.ID())
	}
	closurePromRes, err := gc.ComputeReachabilityClosure(ctx, gc.ClosureInput{
		Reader:            fetchingPromReader,
		LiveRoots:         []object.ID{promTree.ID()},
		PromisorProtected: []object.ID{promTree.ID()},
		StoredObjects:     []gc.ObjectRecord{{ID: promTree.ID()}},
	})
	if err != nil {
		t.Fatalf("ComputeReachabilityClosure(fetchingPromReader) failed: %v", err)
	}
	if fetchInvoked {
		t.Fatal("ComputeReachabilityClosure triggered remote Fetcher hydration during local reachability walk")
	}
	if len(closurePromRes.AbsentEdges) != 0 || !slices.Equal(closurePromRes.RetainedIDs, []object.ID{promTree.ID()}) {
		t.Fatalf("closurePromRes = %+v, want Retained=[%s] AbsentEdges=0", closurePromRes, promTree.ID())
	}

	// Verify ComputeReachabilityClosure never opens/inflates KindBlob payloads (only header Size(ctx)).
	blobOpenErr := errors.New("unexpected Open() on KindBlob during GC reachability")
	noOpenBlob, err := object.NewLazyObject(bReach.ID(), object.KindBlob, &forbidOpenBlobContent{size: 14, openErr: blobOpenErr}, store)
	if err != nil {
		t.Fatal(err)
	}
	noOpenStore := newMemGCStore(object.SHA1)
	noOpenStore.objs[noOpenBlob.ID()] = noOpenBlob
	noOpenStore.objs[tree.ID()] = tree
	if _, err := gc.ComputeReachabilityClosure(ctx, gc.ClosureInput{
		Reader:        noOpenStore,
		LiveRoots:     []object.ID{tree.ID()},
		StoredObjects: []gc.ObjectRecord{{ID: tree.ID()}, {ID: noOpenBlob.ID()}},
	}); err != nil {
		t.Fatalf("ComputeReachabilityClosure opened KindBlob payload: %v", err)
	}
}

type forbidOpenBlobContent struct {
	size    uint64
	openErr error
}

func (c *forbidOpenBlobContent) Size(context.Context) (uint64, error)        { return c.size, nil }
func (c *forbidOpenBlobContent) Open(context.Context) (io.ReadCloser, error) { return nil, c.openErr }

type compositeMemberGCStore struct {
	localA *memGCStore
	localB *memGCStore
	alt    *memGCStore
}

func (s *compositeMemberGCStore) Format() object.Format { return s.localA.Format() }

func (s *compositeMemberGCStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	for _, tier := range []*memGCStore{s.localA, s.localB, s.alt} {
		if tier == nil {
			continue
		}
		obj, err := tier.Object(ctx, id)
		if err == nil || errors.Is(err, promisor.ErrPromised) {
			return obj, err
		}
	}
	return nil, &object.MissingObjectError{ID: id}
}

func (s *compositeMemberGCStore) Each(ctx context.Context, fn func(object.ID) error) error {
	seen := make(map[object.ID]bool)
	for _, tier := range []*memGCStore{s.localA, s.localB} {
		if tier == nil {
			continue
		}
		if err := tier.Each(ctx, func(id object.ID) error {
			if seen[id] {
				return nil
			}
			seen[id] = true
			return fn(id)
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *compositeMemberGCStore) Delete(ctx context.Context, ids ...object.ID) error {
	if err := s.localA.Delete(ctx, ids...); err != nil {
		return err
	}
	return s.localB.Delete(ctx, ids...)
}

func (s *compositeMemberGCStore) MemberReadersContext(context.Context) ([]object.Reader, error) {
	out := []object.Reader{s.localA, s.localB}
	if s.alt != nil {
		out = append(out, s.alt)
	}
	return out, nil
}

func (s *compositeMemberGCStore) LocalObjectSource() object.Reader {
	return &compositeMemberGCStore{localA: s.localA, localB: s.localB}
}

func TestCollectMultiLayerShallowMemberPromisorAndExplicitEmptyShallowSlice(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	ident := object.Identity{Name: "A", Email: "a@b", When: object.RecordedTime{Seconds: 1700000000}}
	emptyTree, err := object.NewTree(ctx, object.SHA1, nil)
	if err != nil {
		t.Fatal(err)
	}
	absentParent1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	absentParent2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	pStub1, _ := object.NewLazyObject(absentParent1, object.KindCommit, object.NewBytesContent(nil), nil)
	pStub2, _ := object.NewLazyObject(absentParent2, object.KindCommit, object.NewBytesContent(nil), nil)
	c1, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: emptyTree, Parents: []object.Commit{pStub1.(object.Commit)}, Author: ident, Committer: ident, Message: object.NewStringContent("c1\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	c2, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: emptyTree, Parents: []object.Commit{pStub2.(object.Commit)}, Author: ident, Committer: ident, Message: object.NewStringContent("c2\n"),
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Multi-layer shallow boundary: base store declares {c1} and outer WithBoundaries adds {c2}.
	baseShallow := newMemGCStore(object.SHA1)
	baseShallow.objs[emptyTree.ID()] = emptyTree
	baseShallow.objs[c1.ID()] = c1
	baseShallow.objs[c2.ID()] = c2
	baseShallow.shallow = []object.ID{c1.ID()}
	layeredShallow := shallow.WithBoundaries(baseShallow, []object.ID{c2.ID()})

	res, err := gc.Collect(ctx, layeredShallow, gc.CollectOptions{
		RootSources: []gc.RootSource{gc.StaticRoots(c1.ID(), c2.ID())},
	})
	if err != nil {
		t.Fatalf("Collect(multi-layer shallow) = %v", err)
	}
	if len(res.RemovedIDs) != 0 {
		t.Fatalf("RemovedIDs = %v, want empty", res.RemovedIDs)
	}

	// 2. Explicit empty opt.SliceOf[object.ID](nil) overrides store shallow boundaries, surfacing absentParent1.
	_, err = gc.Collect(ctx, layeredShallow, gc.CollectOptions{
		RootSources:       []gc.RootSource{gc.StaticRoots(c1.ID(), c2.ID())},
		ShallowBoundaries: opt.SliceOf[object.ID](nil),
	})
	if !errors.Is(err, gc.ErrRemovalRefused) {
		t.Fatalf("Collect(explicit empty ShallowBoundaries) = %v, want ErrRemovalRefused", err)
	}

	// 3. Composite store discovers promisor.Source across member tiers without top-level promisor.Source implementation.
	promisedBlobID, _ := object.ParseID(object.SHA1, "3333333333333333333333333333333333333333")
	promBlobStub, err := object.NewLazyObject(promisedBlobID, object.KindBlob, object.NewBytesContent(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	ent, err := object.NewEntry("promised.bin", object.ModeRegular, promBlobStub)
	if err != nil {
		t.Fatal(err)
	}
	treeWithPromised, err := object.NewTree(ctx, object.SHA1, []object.Entry{ent})
	if err != nil {
		t.Fatal(err)
	}
	unreferencedPromObj, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("local-promisor-held\n"))
	if err != nil {
		t.Fatal(err)
	}
	looseTier := newMemGCStore(object.SHA1)
	looseTier.objs[treeWithPromised.ID()] = treeWithPromised
	promPackTier := newMemGCStore(object.SHA1)
	promPackTier.objs[unreferencedPromObj.ID()] = unreferencedPromObj
	promPackTier.promObj = []object.ID{unreferencedPromObj.ID()}
	promPackTier.promIDs = []object.ID{promisedBlobID}

	comp := &compositeMemberGCStore{localA: looseTier, localB: promPackTier}
	compRes, err := gc.Collect(ctx, comp, gc.CollectOptions{
		RootSources: []gc.RootSource{gc.StaticRoots(treeWithPromised.ID())},
	})
	if err != nil {
		t.Fatalf("Collect(composite promisor tiers) = %v", err)
	}
	if !slices.Contains(compRes.RetainedIDs, unreferencedPromObj.ID()) || len(compRes.RemovedIDs) != 0 {
		t.Fatalf("compRes = %+v, want unreferencedPromObj retained and 0 removed", compRes)
	}
}
