package revision_test

import (
	"context"
	"errors"
	"github.com/greatliontech/git-go/lib/opt"
	"io"
	"slices"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type customReplaceSourceReader struct {
	object.ReaderDecorator
	active bool
}

func (r *customReplaceSourceReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, err := r.Base.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	return object.BindReader(obj, r), nil
}

func (r *customReplaceSourceReader) HasActiveReplacements() bool { return r.active }

type stubStructuralSelector struct {
	diff.Selector
}

func (s stubStructuralSelector) SelectComponents(_ context.Context, in diff.StructuralSelectInput) (diff.Selection, error) {
	return diff.Selection{Select: len(in.Components) > 0, Descendants: diff.DescendantsInclude}, nil
}

type liveStoreContent struct {
	store *memObjectStore
	id    object.ID
	raw   object.Content
}

func (c liveStoreContent) Size(ctx context.Context) (uint64, error) {
	if _, err := c.store.Object(ctx, c.id); err != nil {
		return 0, err
	}
	return c.raw.Size(ctx)
}

func (c liveStoreContent) Open(ctx context.Context) (io.ReadCloser, error) {
	if _, err := c.store.Object(ctx, c.id); err != nil {
		return nil, err
	}
	return c.raw.Open(ctx)
}

func TestReaderChainOverlayAndAcceleratorBypass(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-ancestry-accelerators",
		"REQ-ancestry-shallow",
		"REQ-ancestry-shallow-report",
		"REQ-revision-walk-accelerators",
		"REQ-revision-walk-path-acceleration",
		"REQ-revision-walk-shallow",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	c1 := makeCommit(t, store, 100, nil, commitOpts{files: map[string]string{"a.txt": "v1"}})
	c2 := makeCommit(t, store, 200, []object.Commit{c1}, commitOpts{files: map[string]string{"a.txt": "v1", "b.txt": "v1"}})
	c2Alt := makeCommit(t, store, 200, []object.Commit{c1}, commitOpts{files: map[string]string{"a.txt": "replaced", "b.txt": "v1"}})

	// Configure a mock accelerator that claims "a.txt" did NOT change on c2 and
	// gives generation numbers.
	accel := newMockAccelReader(store)
	accel.generations[c1.ID()] = 1
	accel.generations[c2.ID()] = 2
	accel.bloom[c2.ID()] = map[string]bool{"a.txt": false}

	// 1. Without replacement/shallow/overrides, Bloom filter is consulted on c2.
	sel := revision.WithBloomPaths(literalPathsSelector("a.txt"), "a.txt")
	c2AccelObj, err := accel.Object(ctx, c2.ID())
	if err != nil {
		t.Fatal(err)
	}
	entriesPlain, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{c2AccelObj.(object.Commit)},
		Options: revision.WalkOptions{PathSelector: sel},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(entriesPlain) != 1 || entriesPlain[0].Commit.ID() != c1.ID() {
		t.Fatalf("accelerated walk = %v, want [c1]", entriesPlain)
	}
	if accel.bloomCalls == 0 {
		t.Fatal("expected MayContainChangedPath to be called when no overlay disables Bloom")
	}

	// 2. Active *replace.Reader (Mapping().Len() > 0) MUST disable both generation cutoffs and Bloom filters!
	accel.bloomCalls = 0
	accel.genCalls = 0
	repMap, err := replace.NewMap(object.SHA1, replace.Entry{
		OriginalID: c2.ID(),
		TargetID:   c2Alt.ID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	repReader := replace.MustNewReader(accel, repMap)
	c2ReplacedObj, err := repReader.Object(ctx, c2.ID())
	if err != nil {
		t.Fatal(err)
	}
	entriesRep, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{c2ReplacedObj.(object.Commit)},
		Options: revision.WalkOptions{PathSelector: sel},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Because c2 is replaced by c2Alt (which DID modify "a.txt"!), disabling
	// the stale Bloom filter for c2 ensures c2 IS emitted!
	if len(entriesRep) != 2 || entriesRep[0].Commit.ID() != c2.ID() || entriesRep[1].Commit.ID() != c1.ID() {
		t.Fatalf("replaced walk = %v, want [c2, c1]", entriesRep)
	}
	if accel.bloomCalls != 0 {
		t.Fatalf("Bloom filter was called %d times under active *replace.Reader, want 0", accel.bloomCalls)
	}

	c1ReplacedObj, err := repReader.Object(ctx, c1.ID())
	if err != nil {
		t.Fatal(err)
	}
	ancRes, err := revision.IsAncestor(ctx, c1ReplacedObj.(object.Commit), c2ReplacedObj.(object.Commit))
	if err != nil || !ancRes.IsAncestor {
		t.Fatalf("IsAncestor under replace = (%+v, %v), want true", ancRes, err)
	}
	if accel.genCalls != 0 {
		t.Fatalf("CommitGeneration was called %d times under active *replace.Reader, want 0", accel.genCalls)
	}

	// 3. Shallow boundary commit MUST skip Bloom (comparing against empty tree rather than stored first parent)
	// and disable generation cutoffs!
	shallowOverAccel := shallow.WithBoundaries(accel, []object.ID{c2.ID()})
	c2ShallowObj, err := shallowOverAccel.Object(ctx, c2.ID())
	if err != nil {
		t.Fatal(err)
	}
	accel.bloomCalls = 0
	entriesShallow, repShallow, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{c2ShallowObj.(object.Commit)},
		Options: revision.WalkOptions{PathSelector: sel},
	})
	if err != nil {
		t.Fatal(err)
	}
	// As a shallow root, c2 has "a.txt" relative to empty tree, so c2 MUST be shown even though Bloom(c2, "a.txt") was false!
	if !repShallow.Shallow || len(entriesShallow) != 1 || entriesShallow[0].Commit.ID() != c2.ID() {
		t.Fatalf("shallow boundary walk = (%v, %+v), want ([c2], Shallow=true)", entriesShallow, repShallow)
	}
	if accel.bloomCalls != 0 {
		t.Fatalf("Bloom called %d times on shallow boundary commit, want 0", accel.bloomCalls)
	}

	// 4. ParentOverrideSource skips Bloom on overridden commits and disables generation cutoffs.
	overrideOverAccel := shallow.WithParentOverrides(accel, map[object.ID][]object.ID{
		c2.ID(): nil, // graft c2 to be a root!
	})
	c2GraftObj, err := overrideOverAccel.Object(ctx, c2.ID())
	if err != nil {
		t.Fatal(err)
	}
	accel.bloomCalls = 0
	entriesGraft, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{c2GraftObj.(object.Commit)},
		Options: revision.WalkOptions{PathSelector: sel},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(entriesGraft) != 1 || entriesGraft[0].Commit.ID() != c2.ID() {
		t.Fatalf("grafted root walk = %v, want [c2]", entriesGraft)
	}
	if accel.bloomCalls != 0 {
		t.Fatalf("Bloom called %d times on grafted commit, want 0", accel.bloomCalls)
	}

	// 5. Uncomparable custom Reader struct (holding a map) must never panic in reader inspection caching!
	uncompR := uncomparableReader{base: store, extra: map[string]int{"k": 1}}
	c2Uncomp, err := uncompR.Object(ctx, c2.ID())
	if err != nil {
		t.Fatal(err)
	}
	c1Uncomp, err := uncompR.Object(ctx, c1.ID())
	if err != nil {
		t.Fatal(err)
	}
	if res, err := revision.IsAncestor(ctx, c1Uncomp.(object.Commit), c2Uncomp.(object.Commit)); err != nil || !res.IsAncestor {
		t.Fatalf("IsAncestor with uncomparableReader = (%+v, %v), want true", res, err)
	}

	// 6. Custom replace.Source implementation (without *replace.Reader) disables accelerators.
	accel.bloomCalls = 0
	customRep := &customReplaceSourceReader{ReaderDecorator: object.ReaderDecorator{Base: accel}, active: true}
	c2CustomRep, err := customRep.Object(ctx, c2.ID())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{c2CustomRep.(object.Commit)},
		Options: revision.WalkOptions{PathSelector: sel},
	}); err != nil {
		t.Fatal(err)
	}
	if accel.bloomCalls != 0 {
		t.Fatalf("Bloom called %d times under custom replace.Source, want 0", accel.bloomCalls)
	}

	// 7. Decorator stacking order: outer WithParentOverrides overrides inner ShallowBoundary,
	// and outer WithBoundaries overrides inner WithParentOverrides.
	innerShallow := shallow.WithBoundaries(store, []object.ID{c2.ID()})
	outerGraft := shallow.WithParentOverrides(innerShallow, map[object.ID][]object.ID{
		c2.ID(): {c1.ID()},
	})
	c2OuterGraftObj, err := outerGraft.Object(ctx, c2.ID())
	if err != nil {
		t.Fatal(err)
	}
	steppedP, err := revision.StepParent(ctx, c2OuterGraftObj.(object.Commit), 1)
	if err != nil || steppedP.ID() != c1.ID() {
		t.Fatalf("StepParent(outer WithParentOverrides over ShallowBoundary) = (%v, %v), want c1", steppedP, err)
	}
	walkOuterGraft, repOuterGraft, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{c2OuterGraftObj.(object.Commit)},
	})
	if err != nil || !repOuterGraft.Shallow || len(walkOuterGraft) != 2 {
		t.Fatalf("Walk(outer WithParentOverrides over ShallowBoundary) = (%v, %+v, %v), want 2 commits & Shallow=true", walkOuterGraft, repOuterGraft, err)
	}

	innerGraft := shallow.WithParentOverrides(store, map[object.ID][]object.ID{
		c2.ID(): {c1.ID()},
	})
	outerShallow := shallow.WithBoundaries(innerGraft, []object.ID{c2.ID()})
	c2OuterShallowObj, err := outerShallow.Object(ctx, c2.ID())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := revision.StepParent(ctx, c2OuterShallowObj.(object.Commit), 1); !errors.Is(err, revision.ErrUnknownRevision) {
		t.Fatalf("StepParent(outer WithBoundaries over WithParentOverrides) = %v, want ErrUnknownRevision", err)
	}
	walkOuterShallow, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{c2OuterShallowObj.(object.Commit)},
	})
	if err != nil || len(walkOuterShallow) != 1 {
		t.Fatalf("Walk(outer WithBoundaries over WithParentOverrides) = (%v, %v), want 1 commit", walkOuterShallow, err)
	}

	// 8. Missing or absent-promised shallow-boundary commit is NOT masked by overriddenCommit.Parents.
	missingBoundaryID := mustHexID(t, object.SHA1, 0xd1)
	promisedBoundaryID := mustHexID(t, object.SHA1, 0xd2)
	store.markPromised(promisedBoundaryID, "origin")
	c3OverMissing := makeCommit(t, store, 300, nil, commitOpts{message: "c3\n"})
	shMissing := shallow.WithBoundaries(
		shallow.WithParentOverrides(store, map[object.ID][]object.ID{
			c3OverMissing.ID(): {missingBoundaryID},
		}),
		[]object.ID{missingBoundaryID, promisedBoundaryID},
	)
	c3MissingBoundObj, _ := shMissing.Object(ctx, c3OverMissing.ID())
	if _, err := revision.StepParent(ctx, c3MissingBoundObj.(object.Commit), 1); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("StepParent onto missing shallow-boundary commit = %v, want ErrNotFound", err)
	}
	if _, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{c3MissingBoundObj.(object.Commit)},
	}); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("Walk onto missing shallow-boundary commit = %v, want ErrNotFound", err)
	}

	shPromised := shallow.WithBoundaries(
		shallow.WithParentOverrides(store, map[object.ID][]object.ID{
			c3OverMissing.ID(): {promisedBoundaryID},
		}),
		[]object.ID{promisedBoundaryID},
	)
	c3PromBoundObj, _ := shPromised.Object(ctx, c3OverMissing.ID())
	if _, err := revision.StepParent(ctx, c3PromBoundObj.(object.Commit), 1); !errors.Is(err, promisor.ErrPromised) {
		t.Fatalf("StepParent onto promised shallow-boundary commit = %v, want ErrPromised", err)
	}
	promWalkEntries, promWalkRep, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{c3PromBoundObj.(object.Commit)},
	})
	if err != nil || len(promWalkEntries) != 1 || len(promWalkRep.PromisedCuts) != 1 || promWalkRep.PromisedCuts[0].ID != promisedBoundaryID {
		t.Fatalf("Walk onto promised shallow-boundary commit = (%v, %+v, %v)", promWalkEntries, promWalkRep, err)
	}

	// Direct *overriddenCommit handle acquired before backing-store eviction/promised-eviction
	// must still check backing-store presence via unwrapRawCommit rather than returning cached nil parents!
	evictableBoundary := makeCommit(t, store, 310, []object.Commit{c1}, commitOpts{message: "evict-b\n"})
	rawEvictBytes, err := object.ReadAll(ctx, evictableBoundary)
	if err != nil {
		t.Fatal(err)
	}
	liveEvictObj, err := object.NewLazyObject(
		evictableBoundary.ID(),
		object.KindCommit,
		liveStoreContent{store: store, id: evictableBoundary.ID(), raw: object.NewBytesContent(rawEvictBytes)},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	store.put(liveEvictObj)
	shEvict := shallow.WithBoundaries(store, []object.ID{evictableBoundary.ID()})
	evictBoundObj, err := shEvict.Object(ctx, evictableBoundary.ID())
	if err != nil {
		t.Fatal(err)
	}
	delete(store.objects, evictableBoundary.ID())
	if _, err := revision.IsAncestor(ctx, c1, evictBoundObj.(object.Commit)); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("IsAncestor starting at evicted *overriddenCommit boundary = %v, want ErrNotFound", err)
	}
	if _, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{evictBoundObj.(object.Commit)},
		Options: revision.WalkOptions{Order: revision.OrderTopologyOnly},
	}); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("Walk(OrderTopologyOnly) starting at evicted *overriddenCommit boundary = %v, want ErrNotFound", err)
	}
	if _, err := revision.StepParent(ctx, evictBoundObj.(object.Commit), 1); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("StepParent on evicted *overriddenCommit boundary = %v, want ErrNotFound", err)
	}

	// 9. signature.SignCommit over *promisor.classifiedCommit and *shallow.overriddenCommit preserves BoundReader!
	testSigner := signature.SignerFunc(func(context.Context, []byte) ([]byte, error) {
		return []byte("-----BEGIN PGP SIGNATURE-----\n\niQEzBAABCAAdFiEE\n=abcd\n-----END PGP SIGNATURE-----\n"), nil
	})
	clfReader := promisor.NewClassifierReader(store)
	clfC2Obj, err := clfReader.Object(ctx, c2.ID())
	if err != nil {
		t.Fatal(err)
	}
	signedClf, err := signature.SignCommit(ctx, clfC2Obj.(object.Commit), testSigner)
	if err != nil {
		t.Fatalf("SignCommit(classifiedCommit): %v", err)
	}
	if p1, err := revision.StepParent(ctx, signedClf, 1); err != nil || p1.ID() != c1.ID() {
		t.Fatalf("StepParent(SignCommit(classifiedCommit)) = (%v, %v), want c1", p1, err)
	}
	signedOv, err := signature.SignCommit(ctx, c2OuterGraftObj.(object.Commit), testSigner)
	if err != nil {
		t.Fatalf("SignCommit(overriddenCommit): %v", err)
	}
	if p1, err := revision.StepParent(ctx, signedOv, 1); err != nil || p1.ID() != c1.ID() {
		t.Fatalf("StepParent(SignCommit(overriddenCommit)) = (%v, %v), want c1", p1, err)
	}
}

func TestWithBloomPathsAndLazyCommit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	if revision.WithBloomPaths(nil, "a.txt") != nil {
		t.Fatal("WithBloomPaths(nil) != nil")
	}
	var nilFn diff.SelectorFunc
	if revision.WithBloomPaths(nilFn, "a.txt") != nil {
		t.Fatal("WithBloomPaths(nil SelectorFunc) != nil")
	}

	baseSS := stubStructuralSelector{Selector: literalPathsSelector("dir/file.txt")}
	wrapped := revision.WithBloomPaths(baseSS, "/dir/file.txt/")
	if _, ok := diff.UnwrapSelectorAs[diff.StructuralSelector](wrapped); !ok {
		t.Fatal("WithBloomPaths stripped StructuralSelector capability")
	}
	ss := wrapped.(diff.StructuralSelector)
	if selOut, err := ss.SelectComponents(ctx, diff.StructuralSelectInput{
		Components: []string{"dir"},
		Kind:       diff.SubjectDirectory,
		Shape:      diff.ShapeFilesOnly,
	}); err != nil || !selOut.Select {
		t.Fatalf("SelectComponents = (%+v, %v)", selOut, err)
	}

	store := newMemObjectStore(object.SHA1)
	c := makeCommit(t, store, 100, nil, commitOpts{})
	if _, err := revision.LazyCommit(c.ID(), nil); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("LazyCommit(nil reader) = %v, want ErrInvalidLookupArgument", err)
	}
	lc, err := revision.LazyCommit(c.ID(), store)
	if err != nil || lc.ID() != c.ID() {
		t.Fatalf("LazyCommit = (%v, %v)", lc, err)
	}
}

type failingTimeAccelReader struct {
	object.ReaderDecorator
	errs map[object.ID]error
}

func (r *failingTimeAccelReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, err := r.Base.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	return object.BindReader(obj, r), nil
}

func (r *failingTimeAccelReader) CommitterTime(ctx context.Context, id object.ID) (int64, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	if err, ok := r.errs[id]; ok {
		return 0, false, err
	}
	return 0, false, nil
}

func (r *failingTimeAccelReader) CommitGeneration(context.Context, object.ID) (uint32, uint64, bool, error) {
	return 0, 0, false, nil
}

func (r *failingTimeAccelReader) MayContainChangedPath(context.Context, object.ID, string) (bool, error) {
	return true, nil
}

type boundCountingCommit struct {
	*countingCommit
}

func (c boundCountingCommit) BoundReader() object.Reader {
	return object.BoundReader(c.countingCommit.Commit)
}

func (c boundCountingCommit) Parents(ctx context.Context) ([]object.Commit, error) {
	ps, err := c.countingCommit.Parents(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]object.Commit, len(ps))
	for i, p := range ps {
		if cc, ok := p.(*countingCommit); ok {
			out[i] = boundCountingCommit{countingCommit: cc}
		} else {
			out[i] = p
		}
	}
	return out, nil
}

type promisorSeedReader struct {
	object.ReaderDecorator
	promisorIDs []object.ID
	promisedIDs []object.ID
}

func (r promisorSeedReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return r.Base.Object(ctx, id)
}

func (r promisorSeedReader) PromisorObjects(context.Context) ([]object.ID, error) {
	return slices.Clone(r.promisorIDs), nil
}

func (r promisorSeedReader) PromisedIDs(context.Context) ([]object.ID, error) {
	return slices.Clone(r.promisedIDs), nil
}

func TestGraphAcceleratorCommitterTime(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-ancestry-accelerators",
		"REQ-revision-walk-accelerators",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	cRoot := makeCommit(t, store, 100, nil, commitOpts{message: "root\n"})
	cLeft := makeCommit(t, store, 200, []object.Commit{cRoot}, commitOpts{message: "left\n"})
	cRight := makeCommit(t, store, 300, []object.Commit{cRoot}, commitOpts{message: "right\n"})
	cRightReplaced := makeCommit(t, store, 50, []object.Commit{cRoot}, commitOpts{message: "right-replaced\n"})

	// 1. Accelerated CommitterTime satisfies walk and merge-base priority queues
	// without reading raw Commit.Committer headers, while falling back cleanly
	// when ok == false for uncovered commits.
	accel := newMockAccelReader(store)
	accel.committerTimes[cRoot.ID()] = 100
	accel.committerTimes[cLeft.ID()] = 200
	// Omit cRight from committerTimes so ok == false exercises authoritative fallback.

	var mu sync.Mutex
	parentsReads := make(map[object.ID]int)
	committerReads := make(map[object.ID]int)
	wrapCounting := func(id object.ID) object.Commit {
		obj, err := accel.Object(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return boundCountingCommit{
			countingCommit: &countingCommit{
				Commit:         obj.(object.Commit),
				mu:             &mu,
				parentsReads:   parentsReads,
				committerReads: committerReads,
			},
		}
	}

	leftCounted := wrapCounting(cLeft.ID())
	rightCounted := wrapCounting(cRight.ID())
	walkEntries, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{leftCounted, rightCounted},
		Options: revision.WalkOptions{Order: revision.OrderDate},
	})
	if err != nil || len(walkEntries) != 3 || walkEntries[0].Commit.ID() != cRight.ID() || walkEntries[1].Commit.ID() != cLeft.ID() || walkEntries[2].Commit.ID() != cRoot.ID() {
		t.Fatalf("Collect(OrderDate) = (%v, %v), want [cRight, cLeft, cRoot]", walkEntries, err)
	}
	if accel.timeCalls == 0 {
		t.Fatal("expected GraphAccelerator.CommitterTime to be consulted")
	}
	if committerReads[cLeft.ID()] != 0 || committerReads[cRoot.ID()] != 0 {
		t.Fatalf("Committer() read unexpectedly on accelerated commits: %v", committerReads)
	}
	if committerReads[cRight.ID()] != 1 {
		t.Fatalf("Committer() fallback read count on uncovered commit = %d, want 1", committerReads[cRight.ID()])
	}

	// 2. Shallow and parent-override overlays still permit CommitterTime acceleration.
	accel.timeCalls = 0
	accel.committerTimes[cRight.ID()] = 300
	shWrapped := shallow.WithBoundaries(accel, []object.ID{cLeft.ID()})
	leftShObj, err := shWrapped.Object(ctx, cLeft.ID())
	if err != nil {
		t.Fatal(err)
	}
	entriesSh, repSh, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{leftShObj.(object.Commit)},
	})
	if err != nil || !repSh.Shallow || len(entriesSh) != 1 || accel.timeCalls == 0 {
		t.Fatalf("shallow walk with CommitterTime accel = (%v, %+v, %v), timeCalls=%d", entriesSh, repSh, err, accel.timeCalls)
	}

	// 3. Active replacement decorator bypasses GraphAccelerator.CommitterTime so the
	// replacement commit's committer timestamp governs ordering.
	accel.timeCalls = 0
	repMap, err := replace.NewMap(object.SHA1, replace.Entry{
		OriginalID: cRight.ID(),
		TargetID:   cRightReplaced.ID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	repReader := replace.MustNewReader(accel, repMap)
	leftRepObj, _ := repReader.Object(ctx, cLeft.ID())
	rightRepObj, _ := repReader.Object(ctx, cRight.ID())
	entriesRep, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{rightRepObj.(object.Commit), leftRepObj.(object.Commit)},
		Options: revision.WalkOptions{Order: revision.OrderDate},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Under topological date-order, cLeft (200) precedes replaced cRight (50), and parent cRoot (100) comes last.
	if len(entriesRep) != 3 || entriesRep[0].Commit.ID() != cLeft.ID() || entriesRep[1].Commit.ID() != cRight.ID() || entriesRep[2].Commit.ID() != cRoot.ID() {
		t.Fatalf("OrderDate under replacement = %v, want [cLeft, cRight, cRoot]", entryCommitIDs(entriesRep))
	}
	if accel.timeCalls != 0 {
		t.Fatalf("CommitterTime called %d times under active replacement, want 0", accel.timeCalls)
	}

	// 4. Promised and corrupt errors from GraphAccelerator.CommitterTime are classified and attributed.
	failAccel := &failingTimeAccelReader{
		ReaderDecorator: object.ReaderDecorator{Base: store},
		errs: map[object.ID]error{
			cLeft.ID():  &promisor.PromisedError{ID: cLeft.ID(), Reason: "origin"},
			cRight.ID(): &object.CorruptError{Detail: "damaged graph record"},
		},
	}
	leftPromObj, _ := failAccel.Object(ctx, cLeft.ID())
	promEntries, promRep, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{leftPromObj.(object.Commit)},
	})
	if err != nil || len(promEntries) != 0 || len(promRep.PromisedCuts) != 1 || promRep.PromisedCuts[0].ID != cLeft.ID() {
		t.Fatalf("Walk with promised CommitterTime = (%v, %+v, %v)", promEntries, promRep, err)
	}

	rightCorruptObj, _ := failAccel.Object(ctx, cRight.ID())
	_, _, corruptErr := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{rightCorruptObj.(object.Commit)},
	})
	var ce *object.CorruptError
	if !errors.As(corruptErr, &ce) || ce.ID != cRight.ID() {
		t.Fatalf("Walk with corrupt CommitterTime = %v, want *object.CorruptError with ID %s", corruptErr, cRight.ID())
	}

	// 5. Non-promised ErrNotFound from inner GraphAccelerator.CommitterTime MUST fall
	// through to c.Committer(ctx) so outer ClassifierReader / PromisorReader decorators
	// classify promised cuts or hydrate missing commits identically to unaccelerated walks.
	partialStore := newMemObjectStore(object.SHA1)
	leftTree, _ := cLeft.Tree(ctx)
	rootTree, _ := cRoot.Tree(ctx)
	partialStore.put(cLeft, leftTree) // cRoot is absent from partialStore!

	missAccel := &failingTimeAccelReader{
		ReaderDecorator: object.ReaderDecorator{
			Base: promisorSeedReader{
				ReaderDecorator: object.ReaderDecorator{Base: partialStore},
				promisorIDs:     []object.ID{cLeft.ID()},
				promisedIDs:     []object.ID{cRoot.ID()},
			},
		},
		errs: map[object.ID]error{
			cRoot.ID(): &object.MissingObjectError{ID: cRoot.ID()},
		},
	}

	classified := promisor.NewClassifierReader(missAccel)
	cLeftClass, err := classified.Object(ctx, cLeft.ID())
	if err != nil {
		t.Fatalf("classified.Object(cLeft): %v", err)
	}
	classEntries, classRep, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{cLeftClass.(object.Commit)},
		Options: revision.WalkOptions{Order: revision.OrderDate},
	})
	if err != nil || len(classEntries) != 1 || classEntries[0].Commit.ID() != cLeft.ID() {
		t.Fatalf("ClassifierReader walk over missing inner accel commit = (%v, %+v, %v), want [cLeft]", classEntries, classRep, err)
	}
	if len(classRep.PromisedCuts) != 1 || classRep.PromisedCuts[0].ID != cRoot.ID() {
		t.Fatalf("ClassifierReader PromisedCuts = %+v, want [{ID: %s}]", classRep.PromisedCuts, cRoot.ID())
	}

	fetched := false
	hydrating := promisor.NewReader(classified, promisor.FetcherFunc(func(_ context.Context, ids ...object.ID) error {
		if slices.Contains(ids, cRoot.ID()) {
			fetched = true
			partialStore.put(cRoot, rootTree)
		}
		return nil
	}))
	cLeftHydrate, err := hydrating.Object(ctx, cLeft.ID())
	if err != nil {
		t.Fatalf("hydrating.Object(cLeft): %v", err)
	}
	hydEntries, hydRep, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{cLeftHydrate.(object.Commit)},
		Options: revision.WalkOptions{Order: revision.OrderDate},
	})
	if err != nil || !fetched || len(hydRep.PromisedCuts) != 0 || len(hydEntries) != 2 || hydEntries[0].Commit.ID() != cLeft.ID() || hydEntries[1].Commit.ID() != cRoot.ID() {
		t.Fatalf("PromisorReader hydrating walk = (fetched=%v, entries=%v, rep=%+v, err=%v), want [cLeft, cRoot]", fetched, entryCommitIDs(hydEntries), hydRep, err)
	}
}

func TestCanonicalCycleDetectionVisitOrderInvarianceRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-ancestry-cycle",
		"REQ-revision-walk-cycle",
	)

	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		// Construct a 3-cycle A -> B -> C -> A over topologyOnlyCommits with
		// randomized IDs and verify every entry point reports the exact same
		// canonical Cycle slice!
		s1 := rapid.ByteRange(1, 80).Draw(rt, "s1")
		s2 := rapid.ByteRange(81, 160).Draw(rt, "s2")
		s3 := rapid.ByteRange(161, 240).Draw(rt, "s3")
		idA := mustHexID(t, object.SHA1, s1)
		idB := mustHexID(t, object.SHA1, s2)
		idC := mustHexID(t, object.SHA1, s3)

		nA := &topologyOnlyCommit{id: idA}
		nB := &topologyOnlyCommit{id: idB}
		nC := &topologyOnlyCommit{id: idC}
		nOther := &topologyOnlyCommit{id: mustHexID(t, object.SHA1, 250)}
		nA.parents = []object.Commit{nB}
		nB.parents = []object.Commit{nC}
		nC.parents = []object.Commit{nA}

		var refCycle []object.ID
		for _, start := range []*topologyOnlyCommit{nA, nB, nC} {
			_, err := revision.AheadBehind(ctx, start, nOther)
			var cycErr *revision.GraphCycleError
			if !errors.As(err, &cycErr) {
				rt.Fatalf("expected GraphCycleError starting from %s, got %v", start.ID(), err)
			}
			if len(cycErr.Cycle) != 4 || cycErr.Cycle[0] != cycErr.Cycle[3] {
				rt.Fatalf("unexpected cycle shape: %v", cycErr.Cycle)
			}
			if refCycle == nil {
				refCycle = cycErr.Cycle
			} else if !slices.Equal(refCycle, cycErr.Cycle) {
				rt.Fatalf("cycle depended on visit order: %v vs %v", refCycle, cycErr.Cycle)
			}
		}
	})
}

func TestGraphTrackerAndStoredParents(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	c0 := makeCommit(t, store, 100, nil, commitOpts{files: map[string]string{"a": "1"}})
	c1 := makeCommit(t, store, 200, []object.Commit{c0}, commitOpts{files: map[string]string{"a": "2"}})
	cAltParent := makeCommit(t, store, 150, nil, commitOpts{files: map[string]string{"a": "alt-parent"}})
	cReplacedTarget := makeCommit(t, store, 210, []object.Commit{cAltParent}, commitOpts{files: map[string]string{"a": "replaced"}})
	c2 := makeCommit(t, store, 300, []object.Commit{c1}, commitOpts{files: map[string]string{"a": "3"}})

	shallowReader := shallow.WithBoundaries(store, []object.ID{c1.ID(), c2.ID()})
	graftReader := shallow.WithParentOverrides(store, map[object.ID][]object.ID{
		c1.ID(): nil,
		c2.ID(): {c0.ID()},
	})

	c1ShallowObj, err := shallowReader.Object(ctx, c1.ID())
	if err != nil {
		t.Fatal(err)
	}
	c1Shallow := c1ShallowObj.(object.Commit)

	effParents, err := c1Shallow.Parents(ctx)
	if err != nil || len(effParents) != 0 {
		t.Fatalf("c1Shallow.Parents = (%v, %v), want empty", effParents, err)
	}
	stored, err := revision.StoredParents(ctx, c1Shallow)
	if err != nil || len(stored) != 1 || stored[0].ID() != c0.ID() || object.BoundReader(stored[0]) != shallowReader {
		t.Fatalf("StoredParents(c1Shallow) = (%v, %v), want [c0] bound to shallowReader", stored, err)
	}

	// (a) Zero-value var gt revision.GraphTracker (and nil *GraphTracker misuse panic).
	var zeroGT revision.GraphTracker
	if zeroGT.Shallow() {
		t.Fatal("zero GraphTracker.Shallow() = true, want false")
	}
	if cuts := zeroGT.PromisedCuts(); cuts != nil {
		t.Fatalf("zero GraphTracker.PromisedCuts() = %v, want nil", cuts)
	}
	if err := zeroGT.InspectCommits(ctx, c1Shallow); err != nil {
		t.Fatalf("zeroGT.InspectCommits: %v", err)
	}
	if !zeroGT.Shallow() {
		t.Fatal("expected zeroGT.Shallow() == true after inspecting shallow commit")
	}

	var zeroGTExpand revision.GraphTracker
	psZero, presZero, err := zeroGTExpand.ExpandParents(ctx, c1Shallow, revision.ExpandParentsOptions{
		Started:     true,
		CheckCycles: true,
	})
	if err != nil || !presZero || len(psZero) != 0 || !zeroGTExpand.Shallow() {
		t.Fatalf("zeroGTExpand.ExpandParents = (%v, %v, %v), shallow=%v", psZero, presZero, err, zeroGTExpand.Shallow())
	}

	var zeroGTProbe revision.GraphTracker
	okZero, err := zeroGTProbe.ProbePresent(ctx, c1Shallow, true, false)
	if err != nil || !okZero {
		t.Fatalf("zeroGTProbe.ProbePresent = (%v, %v), want (true, nil)", okZero, err)
	}

	var zeroGTTime revision.GraphTracker
	tsZero, presTimeZero, err := zeroGTTime.CommitterTime(ctx, c1Shallow, true, false)
	if err != nil || !presTimeZero || tsZero != 200 {
		t.Fatalf("zeroGTTime.CommitterTime = (%d, %v, %v), want (200, true, nil)", tsZero, presTimeZero, err)
	}

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on nil *GraphTracker")
			}
		}()
		var nilGT *revision.GraphTracker
		_ = nilGT.Shallow()
	}()

	// (b) StoredParents over nil-content LazyCommit and annotated tag peeled via
	// PeelToCommit over both WithBoundaries and WithParentOverrides!
	tagIdent := testIdent("Tagger", 500)
	tagOnC1, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  c1,
		Name:    "v-c1",
		Tagger:  opt.Of(tagIdent),
		Message: object.NewStringContent("tag c1\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	store.put(tagOnC1)

	for _, overlay := range []struct {
		name   string
		reader object.Reader
	}{
		{name: "WithBoundaries", reader: shallowReader},
		{name: "WithParentOverrides", reader: graftReader},
	} {
		lazyC1, lErr := revision.LazyCommit(c1.ID(), overlay.reader)
		if lErr != nil {
			t.Fatal(lErr)
		}
		gotLazyStored, sErr := revision.StoredParents(ctx, lazyC1)
		if sErr != nil || len(gotLazyStored) != 1 || gotLazyStored[0].ID() != c0.ID() || object.BoundReader(gotLazyStored[0]) != overlay.reader {
			t.Fatalf("%s: StoredParents(LazyCommit) = (%v, %v), want [c0] bound to %T", overlay.name, gotLazyStored, sErr, overlay.reader)
		}

		tagObj, tErr := overlay.reader.Object(ctx, tagOnC1.ID())
		if tErr != nil {
			t.Fatal(tErr)
		}
		peeledC1, pErr := revision.PeelToCommit(ctx, tagObj)
		if pErr != nil {
			t.Fatal(pErr)
		}
		gotPeeledStored, sErr := revision.StoredParents(ctx, peeledC1)
		if sErr != nil || len(gotPeeledStored) != 1 || gotPeeledStored[0].ID() != c0.ID() || object.BoundReader(gotPeeledStored[0]) != overlay.reader {
			t.Fatalf("%s: StoredParents(PeelToCommit(tag)) = (%v, %v), want [c0] bound to %T", overlay.name, gotPeeledStored, sErr, overlay.reader)
		}
	}

	// Non-commit object behind nil-content LazyCommit fails with ErrUnexpectedObjectType.
	blobObj, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("not a commit\n"))
	if err != nil {
		t.Fatal(err)
	}
	store.put(blobObj)
	lazyWrongKind, err := revision.LazyCommit(blobObj.ID(), shallowReader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := revision.StoredParents(ctx, lazyWrongKind); !errors.Is(err, object.ErrUnexpectedObjectType) {
		t.Fatalf("StoredParents(LazyCommit(blob)) = %v, want ErrUnexpectedObjectType", err)
	}

	// (c) replace.NewReader wrapping WithBoundaries and WithParentOverrides
	// (testing both replaced c1 -> cReplacedTarget AND unreplaced c2!).
	repMap, err := replace.NewMap(object.SHA1, replace.Entry{
		OriginalID: c1.ID(),
		TargetID:   cReplacedTarget.ID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, overlay := range []struct {
		name   string
		reader object.Reader
	}{
		{name: "replace(WithBoundaries)", reader: replace.MustNewReader(shallowReader, repMap)},
		{name: "replace(WithParentOverrides)", reader: replace.MustNewReader(graftReader, repMap)},
	} {
		// Replaced commit c1 (shallow boundary / grafted nil in base, replaced by cReplacedTarget whose stored parent is cAltParent):
		// Effective Parents(ctx) is empty/overridden, while StoredParents returns [cAltParent] bound to overlay.reader!
		repC1Obj, oErr := overlay.reader.Object(ctx, c1.ID())
		if oErr != nil {
			t.Fatal(oErr)
		}
		repC1 := repC1Obj.(object.Commit)
		if eff, eErr := repC1.Parents(ctx); eErr != nil || len(eff) != 0 {
			t.Fatalf("%s: replaced c1 effective Parents = (%v, %v), want empty", overlay.name, eff, eErr)
		}
		gotRepStored, sErr := revision.StoredParents(ctx, repC1)
		if sErr != nil || len(gotRepStored) != 1 || gotRepStored[0].ID() != cAltParent.ID() || object.BoundReader(gotRepStored[0]) != overlay.reader {
			t.Fatalf("%s: StoredParents(replaced c1) = (%v, %v), want [cAltParent]", overlay.name, gotRepStored, sErr)
		}

		// Unreplaced commit c2 (shallow boundary / grafted [c0] in base, stored parent is [c1]):
		// StoredParents must bypass inner shallow/graft truncation and return [c1] bound to overlay.reader!
		unrepC2Obj, oErr := overlay.reader.Object(ctx, c2.ID())
		if oErr != nil {
			t.Fatal(oErr)
		}
		unrepC2 := unrepC2Obj.(object.Commit)
		gotUnrepStored, sErr := revision.StoredParents(ctx, unrepC2)
		if sErr != nil || len(gotUnrepStored) != 1 || gotUnrepStored[0].ID() != c1.ID() || object.BoundReader(gotUnrepStored[0]) != overlay.reader {
			t.Fatalf("%s: StoredParents(unreplaced c2) = (%v, %v), want [c1]", overlay.name, gotUnrepStored, sErr)
		}
	}

	gt := revision.NewGraphTracker()
	if err := gt.InspectCommits(ctx, c1Shallow); err != nil {
		t.Fatalf("InspectCommits: %v", err)
	}
	if !gt.Shallow() {
		t.Fatal("expected gt.Shallow() == true")
	}
	ts, pres, err := gt.CommitterTime(ctx, c1Shallow, true, false)
	if err != nil || !pres || ts != 200 {
		t.Fatalf("CommitterTime = (%d, %v, %v), want (200, true, nil)", ts, pres, err)
	}
	ps, pres, err := gt.ExpandParents(ctx, c1Shallow, revision.ExpandParentsOptions{
		Started:     true,
		CheckCycles: true,
	})
	if err != nil || !pres || len(ps) != 0 {
		t.Fatalf("ExpandParents(c1Shallow) = (%v, %v, %v), want empty", ps, pres, err)
	}
	ok, err := gt.ProbePresent(ctx, c1Shallow, true, false)
	if err != nil || !ok {
		t.Fatalf("ProbePresent(c1Shallow) = (%v, %v), want (true, nil)", ok, err)
	}
	if len(gt.PromisedCuts()) != 0 {
		t.Fatalf("PromisedCuts = %v, want empty", gt.PromisedCuts())
	}
}

func TestGraphTrackerMixedCheckCyclesAndSimplifiedCycles(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	c0 := makeCommit(t, store, 100, nil, commitOpts{files: map[string]string{"a.txt": "v0", "b.txt": "x"}})
	c1 := makeCommit(t, store, 200, []object.Commit{c0}, commitOpts{files: map[string]string{"a.txt": "v0", "b.txt": "y"}})
	c2 := makeCommit(t, store, 300, nil, commitOpts{files: map[string]string{"c.txt": "independent"}})

	cyclicReader := shallow.WithParentOverrides(store, map[object.ID][]object.ID{
		c0.ID(): {c1.ID()},
	})
	mustCommit := func(id object.ID) object.Commit {
		obj, err := cyclicReader.Object(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return obj.(object.Commit)
	}
	cyc0, cyc1, cyc2 := mustCommit(c0.ID()), mustCommit(c1.ID()), mustCommit(c2.ID())

	// 1. Expanding c0 and c1 with CheckCycles=false records unchecked edges; a
	// subsequent CheckCycles=true call on disconnected c2 must still detect the
	// latent c0 <-> c1 cycle in the read subgraph.
	gt := revision.NewGraphTracker()
	if _, _, err := gt.ExpandParents(ctx, cyc0, revision.ExpandParentsOptions{Started: true, CheckCycles: false}); err != nil {
		t.Fatalf("ExpandParents(cyc0, CheckCycles=false): %v", err)
	}
	if _, _, err := gt.ExpandParents(ctx, cyc1, revision.ExpandParentsOptions{Started: true, CheckCycles: false}); err != nil {
		t.Fatalf("ExpandParents(cyc1, CheckCycles=false): %v", err)
	}
	if _, _, err := gt.ExpandParents(ctx, cyc2, revision.ExpandParentsOptions{Started: true, CheckCycles: true}); !errors.Is(err, revision.ErrGraphCycle) {
		t.Fatalf("ExpandParents(cyc2, CheckCycles=true) = %v, want ErrGraphCycle", err)
	}

	// 2. Path-pruned walk rewriting TREESAME parents on a cyclic graph still
	// reports ErrGraphCycle deterministically.
	opts := revision.DefaultWalkOptions()
	opts.PathSelector = diff.SelectorFunc(func(_ context.Context, in diff.SelectInput) (diff.Selection, error) {
		if in.Kind == diff.SubjectDirectory {
			return diff.Selection{Descendants: diff.DescendantsInclude}, nil
		}
		return diff.Selection{Select: in.Path == "a.txt"}, nil
	})
	_, walkErr := revision.Walk(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{cyc1},
		Options: opts,
	}, func(revision.WalkEntry) error {
		return nil
	})
	if !errors.Is(walkErr, revision.ErrGraphCycle) {
		t.Fatalf("path-pruned Walk on cyclic graph = %v, want ErrGraphCycle", walkErr)
	}

	// 3. DefaultExpandParentsOptions and MayContainChangedPathFirstParent.
	defOpts := revision.DefaultExpandParentsOptions()
	if defOpts != (revision.ExpandParentsOptions{}) {
		t.Fatalf("DefaultExpandParentsOptions() = %+v, want zero value", defOpts)
	}
	accel := newMockAccelReader(store)
	accel.bloom[c1.ID()] = map[string]bool{"a.txt": false, "b.txt": true}
	gtBloom := revision.NewGraphTracker()
	c1Bloom := object.BindReader(c1, accel).(object.Commit)
	if may, err := gtBloom.MayContainChangedPathFirstParent(ctx, c1Bloom, c0.ID(), "a.txt"); err != nil || may {
		t.Fatalf("MayContainChangedPathFirstParent(a.txt) = (%v, %v), want false", may, err)
	}
	if may, err := gtBloom.MayContainChangedPathFirstParent(ctx, c1Bloom, c0.ID(), "b.txt"); err != nil || !may {
		t.Fatalf("MayContainChangedPathFirstParent(b.txt) = (%v, %v), want true", may, err)
	}
}
