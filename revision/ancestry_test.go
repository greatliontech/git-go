package revision_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/stipulator/stipulate"
)

func commitIDs(cs []object.Commit) []object.ID {
	out := make([]object.ID, len(cs))
	for i, c := range cs {
		out[i] = c.ID()
	}
	return out
}

func TestAncestryInputPrecedenceAndCancel(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-ancestry-inputs",
		"REQ-ancestry-input-first",
		"REQ-ancestry-cancel",
		"REQ-ancestry-outcomes",
		"REQ-ancestry-no-skip",
	)

	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	id1 := mustHexID(t, object.SHA1, 0x10)
	id256 := mustHexID(t, object.SHA256, 0x20)
	nullSHA1, _ := object.SHA1.NullID()

	exploding := &topologyOnlyCommit{
		id:      id1,
		failErr: errors.New("must not be called before input/cancel checks"),
	}
	sha256Commit := &topologyOnlyCommit{id: id256}
	nullCommit := &topologyOnlyCommit{id: nullSHA1}

	// 1. Nil commit, null ID, and cross-format mismatch fail BEFORE cancellation and BEFORE Parents().
	if _, err := revision.IsAncestor(canceledCtx, nil, exploding); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("IsAncestor(nil) = %v, want ErrInvalidLookupArgument ahead of cancel", err)
	}
	if _, err := revision.IsAncestor(canceledCtx, nullCommit, exploding); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("IsAncestor(nullID) = %v, want ErrInvalidLookupArgument ahead of cancel", err)
	}
	if _, err := revision.IsAncestor(canceledCtx, exploding, sha256Commit); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("IsAncestor(SHA1, SHA256) = %v, want ErrFormatMismatch ahead of cancel", err)
	}
	if _, err := revision.MergeBases(canceledCtx, exploding, sha256Commit); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("MergeBases(SHA1, SHA256) = %v, want ErrFormatMismatch ahead of cancel", err)
	}
	if _, err := revision.AheadBehind(canceledCtx, nil, exploding); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("AheadBehind(nil) = %v, want ErrInvalidLookupArgument ahead of cancel", err)
	}
	if _, err := revision.Independent(canceledCtx, exploding, nil); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("Independent(nil) = %v, want ErrInvalidLookupArgument ahead of cancel", err)
	}
	if _, err := revision.OctopusMergeBases(canceledCtx, exploding, sha256Commit); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("OctopusMergeBases(SHA1, SHA256) = %v, want ErrFormatMismatch ahead of cancel", err)
	}

	// 2. With valid inputs, cancelled context fails BEFORE graph access (exploding.failErr not hit!).
	if _, err := revision.IsAncestor(canceledCtx, exploding, exploding); !errors.Is(err, context.Canceled) {
		t.Fatalf("IsAncestor(canceled) = %v, want context.Canceled", err)
	}
	if _, err := revision.AheadBehind(canceledCtx, exploding, exploding); !errors.Is(err, context.Canceled) {
		t.Fatalf("AheadBehind(canceled) = %v, want context.Canceled", err)
	}
	if _, err := revision.MergeBases(canceledCtx, exploding, exploding); !errors.Is(err, context.Canceled) {
		t.Fatalf("MergeBases(canceled) = %v, want context.Canceled", err)
	}

	// 3. Non-promised read failures propagate with error kind and commit ID (REQ-ancestry-no-skip).
	missingErr := &object.MissingObjectError{ID: id1}
	badCommit := &topologyOnlyCommit{id: id1, failErr: missingErr}
	if _, err := revision.IsAncestor(ctx, badCommit, badCommit); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("IsAncestor(missing A=B) = %v, want ErrNotFound", err)
	}
}

func TestTopologyOnlyAndGraphOnlyDiscipline(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-ancestry-topology-inputs",
		"REQ-ancestry-unordered",
		"REQ-ancestry-graph-only",
		"REQ-ancestry-is-ancestor",
		"REQ-ancestry-counts",
		"REQ-ancestry-independent",
		"REQ-ancestry-independent-empty",
		"REQ-ancestry-many",
		"REQ-ancestry-many-empty",
		"REQ-ancestry-octopus-small",
		"REQ-ancestry-live",
		"REQ-ancestry-finite",
	)

	ctx := context.Background()

	// Build a criss-cross DAG purely out of topologyOnlyCommits (which PANIC on Committer/Author/Tree/Size!):
	//     root
	//    /    \
	//   b1    b2
	//   | \  / |
	//   |  \/  |
	//   |  /\  |
	//   t1    t2
	tRoot := &topologyOnlyCommit{id: mustHexID(t, object.SHA1, 0x01)}
	tB1 := &topologyOnlyCommit{id: mustHexID(t, object.SHA1, 0x02), parents: []object.Commit{tRoot}}
	tB2 := &topologyOnlyCommit{id: mustHexID(t, object.SHA1, 0x03), parents: []object.Commit{tRoot}}
	t1 := &topologyOnlyCommit{id: mustHexID(t, object.SHA1, 0x04), parents: []object.Commit{tB1, tB2}}
	t2 := &topologyOnlyCommit{id: mustHexID(t, object.SHA1, 0x05), parents: []object.Commit{tB2, tB1}}

	if res, err := revision.IsAncestor(ctx, tRoot, t1); err != nil || !res.IsAncestor {
		t.Fatalf("IsAncestor(root, t1) = (%+v, %v)", res, err)
	}
	if res, err := revision.IsAncestor(ctx, t1, t1); err != nil || !res.IsAncestor {
		t.Fatalf("IsAncestor(t1, t1) = (%+v, %v)", res, err)
	}
	if res, err := revision.IsAncestor(ctx, t1, t2); err != nil || res.IsAncestor {
		t.Fatalf("IsAncestor(t1, t2) = (%+v, %v), want false", res, err)
	}

	ab, err := revision.AheadBehind(ctx, t1, t2)
	if err != nil || ab.Ahead != 1 || ab.Behind != 1 {
		t.Fatalf("AheadBehind(t1, t2) = (%+v, %v), want (1, 1)", ab, err)
	}

	umb, err := revision.UnorderedMergeBases(ctx, t1, t2)
	if err != nil || !slices.Equal(commitIDs(umb.Bases), []object.ID{tB1.ID(), tB2.ID()}) {
		t.Fatalf("UnorderedMergeBases(t1, t2) = (%v, %v), want [b1, b2]", commitIDs(umb.Bases), err)
	}

	umbEmpty, err := revision.UnorderedMergeBasesMany(ctx, t1)
	if err != nil || !slices.Equal(commitIDs(umbEmpty.Bases), []object.ID{t1.ID()}) {
		t.Fatalf("UnorderedMergeBasesMany(t1) = (%v, %v), want [t1]", commitIDs(umbEmpty.Bases), err)
	}

	uOctZero, err := revision.UnorderedOctopusMergeBases(ctx)
	if err != nil || len(uOctZero.Bases) != 0 {
		t.Fatalf("UnorderedOctopusMergeBases() = (%v, %v), want empty", uOctZero.Bases, err)
	}
	uOctOne, err := revision.UnorderedOctopusMergeBases(ctx, t1)
	if err != nil || !slices.Equal(commitIDs(uOctOne.Bases), []object.ID{t1.ID()}) {
		t.Fatalf("UnorderedOctopusMergeBases(t1) = (%v, %v), want [t1]", commitIDs(uOctOne.Bases), err)
	}
	uOctAll, err := revision.UnorderedOctopusMergeBases(ctx, t1, t2, tB1)
	if err != nil || !slices.Equal(commitIDs(uOctAll.Bases), []object.ID{tB1.ID()}) {
		t.Fatalf("UnorderedOctopusMergeBases(t1, t2, b1) = (%v, %v), want [b1]", commitIDs(uOctAll.Bases), err)
	}

	indEmpty, err := revision.Independent(ctx)
	if err != nil || len(indEmpty.Commits) != 0 {
		t.Fatalf("Independent() = (%v, %v), want empty", indEmpty.Commits, err)
	}
	// First-occurrence input order retained: (t2, tRoot, t1, t2, tB1) -> [t2, t1].
	ind, err := revision.Independent(ctx, t2, tRoot, t1, t2, tB1)
	if err != nil || !slices.Equal(commitIDs(ind.Commits), []object.ID{t2.ID(), t1.ID()}) {
		t.Fatalf("Independent = (%v, %v), want [t2, t1]", commitIDs(ind.Commits), err)
	}

	// Graph-only ordered MergeBases / SingleMergeBase / OctopusMergeBases using
	// graphOnlyCommits (which PANIC on Tree / Author / Size / Open!).
	gRoot := &graphOnlyCommit{
		topologyOnlyCommit: topologyOnlyCommit{id: tRoot.ID()},
		committer:          testIdent("C", 100),
	}
	gB1 := &graphOnlyCommit{
		topologyOnlyCommit: topologyOnlyCommit{id: tB1.ID(), parents: []object.Commit{gRoot}},
		committer:          testIdent("C", 200),
	}
	gB2 := &graphOnlyCommit{
		topologyOnlyCommit: topologyOnlyCommit{id: tB2.ID(), parents: []object.Commit{gRoot}},
		committer:          testIdent("C", 200),
	}
	g1 := &graphOnlyCommit{
		topologyOnlyCommit: topologyOnlyCommit{id: t1.ID(), parents: []object.Commit{gB1, gB2}},
		committer:          testIdent("C", 300),
	}
	g2 := &graphOnlyCommit{
		topologyOnlyCommit: topologyOnlyCommit{id: t2.ID(), parents: []object.Commit{gB2, gB1}},
		committer:          testIdent("C", 300),
	}

	mb12, err := revision.MergeBases(ctx, g1, g2)
	if err != nil {
		t.Fatal(err)
	}
	mb21, err := revision.MergeBases(ctx, g2, g1)
	if err != nil {
		t.Fatal(err)
	}
	// Swapping equal-time criss-cross tips with opposite parent lists reverses the bases (ancestry.md:64-67)!
	if !slices.Equal(commitIDs(mb12.Bases), []object.ID{gB1.ID(), gB2.ID()}) {
		t.Fatalf("MergeBases(g1, g2) = %v, want [b1, b2]", commitIDs(mb12.Bases))
	}
	if !slices.Equal(commitIDs(mb21.Bases), []object.ID{gB2.ID(), gB1.ID()}) {
		t.Fatalf("MergeBases(g2, g1) = %v, want [b2, b1]", commitIDs(mb21.Bases))
	}

	singleRes, err := revision.SingleMergeBase(ctx, g1, g2)
	if err != nil || !singleRes.Found() || !singleRes.Multiple || singleRes.Base.ID() != mb12.Bases[0].ID() {
		t.Fatalf("SingleMergeBase(g1, g2) = (%+v, err=%v)", singleRes, err)
	}

	// Asymmetric tip timestamps (g1Asym@400 > g2Asym@300) over equal-time bases
	// (gB1@200, gB2@200) isolate parent insertion FIFO tie-breaking without
	// tip-order double cancellation: g1Asym always pops first, enqueueing [gB1, gB2].
	g1Asym := &graphOnlyCommit{
		topologyOnlyCommit: topologyOnlyCommit{id: mustHexID(t, object.SHA1, 0x06), parents: []object.Commit{gB1, gB2}},
		committer:          testIdent("C", 400),
	}
	g2Asym := &graphOnlyCommit{
		topologyOnlyCommit: topologyOnlyCommit{id: mustHexID(t, object.SHA1, 0x07), parents: []object.Commit{gB2, gB1}},
		committer:          testIdent("C", 300),
	}
	mbAsym, err := revision.MergeBases(ctx, g1Asym, g2Asym)
	if err != nil || !slices.Equal(commitIDs(mbAsym.Bases), []object.ID{gB1.ID(), gB2.ID()}) {
		t.Fatalf("MergeBases(g1Asym, g2Asym) = (%v, %v), want [b1, b2]", commitIDs(mbAsym.Bases), err)
	}
}

func TestMergeBasesOrderingTiesOctopusAndClockSkewExactness(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-ancestry-bases",
		"REQ-ancestry-order",
		"REQ-ancestry-ties",
		"REQ-ancestry-redundant-order",
		"REQ-ancestry-single",
		"REQ-ancestry-octopus",
		"REQ-ancestry-counts-exact",
		"REQ-ancestry-isolation",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	// Unrelated histories yield empty bases and found=false.
	u1 := makeCommit(t, store, 100, nil, commitOpts{message: "u1\n"})
	u2 := makeCommit(t, store, 200, nil, commitOpts{message: "u2\n"})
	mbUnrel, err := revision.MergeBases(ctx, u1, u2)
	if err != nil || len(mbUnrel.Bases) != 0 {
		t.Fatalf("unrelated MergeBases = (%v, %v), want empty", mbUnrel.Bases, err)
	}
	if singleUnrel, err := revision.SingleMergeBase(ctx, u1, u2); err != nil || singleUnrel.Found() || singleUnrel.Multiple || singleUnrel.Base != nil {
		t.Fatalf("unrelated SingleMergeBase = (%+v, %v)", singleUnrel, err)
	}

	// Construct the clock-skew graph from ancestry.md and walk.md:
	// Common ancestor cCommon has NEWER timestamp (T=500) than a 7-step chain
	// (T=10..70) reaching it from unique merge base mbMid (T=400).
	// tipA (T=600) has parents [mbMid, cCommon]; tipB (T=600) has parent [mbMid].
	// Exact AheadBehind MUST report Ahead=1 (only tipA), Behind=1 (only tipB)!
	cCommon := makeCommit(t, store, 500, nil, commitOpts{message: "common-skewed\n"})
	curChain := cCommon
	for step := 1; step <= 7; step++ {
		curChain = makeCommit(t, store, int64(10*step), []object.Commit{curChain}, commitOpts{message: "chain\n"})
	}
	mbMid := makeCommit(t, store, 400, []object.Commit{curChain}, commitOpts{message: "mbMid\n"})
	tipA := makeCommit(t, store, 600, []object.Commit{mbMid, cCommon}, commitOpts{message: "tipA\n"})
	tipB := makeCommit(t, store, 600, []object.Commit{mbMid}, commitOpts{message: "tipB\n"})

	exactAB, err := revision.AheadBehind(ctx, tipA, tipB)
	if err != nil {
		t.Fatal(err)
	}
	if exactAB.Ahead != 1 || exactAB.Behind != 1 {
		t.Fatalf("exact AheadBehind = (%d, %d), want (1, 1)", exactAB.Ahead, exactAB.Behind)
	}

	// Octopus merge bases over 3 tips sharing cCommon.
	tipC := makeCommit(t, store, 650, []object.Commit{cCommon}, commitOpts{message: "tipC\n"})
	octRes, err := revision.OctopusMergeBases(ctx, tipA, tipB, tipC)
	if err != nil || !slices.Equal(commitIDs(octRes.Bases), []object.ID{cCommon.ID()}) {
		t.Fatalf("OctopusMergeBases = (%v, %v), want [%s]", commitIDs(octRes.Bases), err, cCommon.ID())
	}

	// Concurrent isolation over shared store (REQ-ancestry-isolation).
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := revision.AheadBehind(ctx, tipA, tipB)
			if err != nil || res.Ahead != 1 || res.Behind != 1 {
				t.Errorf("concurrent AheadBehind = (%+v, %v)", res, err)
			}
			mbs, err := revision.MergeBases(ctx, tipA, tipB)
			if err != nil || len(mbs.Bases) != 1 || mbs.Bases[0].ID() != mbMid.ID() {
				t.Errorf("concurrent MergeBases = (%+v, %v)", mbs, err)
			}
		}()
	}
	wg.Wait()

	// Generation-number safety in IsAncestor:
	// 1. topoLevel == 0 (unrecorded) on intermediate commit curChain MUST NOT prune descent!
	accelZero := newMockAccelReader(store)
	accelZero.generations[cCommon.ID()] = 5
	accelZero.generations[mbMid.ID()] = 0 // unrecorded!
	cCommonZ, _ := accelZero.Object(ctx, cCommon.ID())
	mbMidZ, _ := accelZero.Object(ctx, mbMid.ID())
	if zRes, err := revision.IsAncestor(ctx, cCommonZ.(object.Commit), mbMidZ.(object.Commit)); err != nil || !zRes.IsAncestor {
		t.Fatalf("IsAncestor with topoLevel==0 on descendant = (%+v, %v), want true", zRes, err)
	}
	// 2. Saturated 0x3fffffff on both ancestor and descendant does not prune falsely.
	accelSat := newMockAccelReader(store)
	accelSat.generations[cCommon.ID()] = 0x3fffffff
	accelSat.generations[mbMid.ID()] = 0x3fffffff
	cCommonSat, _ := accelSat.Object(ctx, cCommon.ID())
	mbMidSat, _ := accelSat.Object(ctx, mbMid.ID())
	if sRes, err := revision.IsAncestor(ctx, cCommonSat.(object.Commit), mbMidSat.(object.Commit)); err != nil || !sRes.IsAncestor {
		t.Fatalf("IsAncestor with 0x3fffffff saturation = (%+v, %v), want true", sRes, err)
	}
	// 3. Distinct GraphAccelerator instances on ancestor vs descendant must NEVER cross-compare!
	accelOther := newMockAccelReader(store)
	accelOther.generations[mbMid.ID()] = 1 // bogus smaller generation in a different accelerator!
	mbMidOther, _ := accelOther.Object(ctx, mbMid.ID())
	if diffRes, err := revision.IsAncestor(ctx, cCommonZ.(object.Commit), mbMidOther.(object.Commit)); err != nil || !diffRes.IsAncestor {
		t.Fatalf("IsAncestor across distinct accelerators falsely pruned: (%+v, %v)", diffRes, err)
	}
}

func TestAncestryShallowAndPromisedCuts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-ancestry-shallow",
		"REQ-ancestry-shallow-report",
		"REQ-ancestry-promised",
		"REQ-ancestry-promised-report",
		"REQ-ancestry-many-empty",
		"REQ-ancestry-octopus-small",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	c0 := makeCommit(t, store, 100, nil, commitOpts{message: "c0\n"})
	c1 := makeCommit(t, store, 200, []object.Commit{c0}, commitOpts{message: "c1\n"})
	c2 := makeCommit(t, store, 300, []object.Commit{c1}, commitOpts{message: "c2\n"})

	// Shallow boundary at c1 cuts c1 -> c0 even though c0 is held in store, and
	// reports Shallow=true even when querying IsAncestor(c2, c2) where c1 is never visited!
	shStore := shallow.WithBoundaries(store, []object.ID{c1.ID()})
	c0Sh, _ := shStore.Object(ctx, c0.ID())
	c2Sh, _ := shStore.Object(ctx, c2.ID())

	selfRes, err := revision.IsAncestor(ctx, c2Sh.(object.Commit), c2Sh.(object.Commit))
	if err != nil || !selfRes.IsAncestor || !selfRes.Shallow {
		t.Fatalf("IsAncestor(c2, c2) under shallow = (%+v, %v), want IsAncestor=true, Shallow=true", selfRes, err)
	}
	cutRes, err := revision.IsAncestor(ctx, c0Sh.(object.Commit), c2Sh.(object.Commit))
	if err != nil || cutRes.IsAncestor || !cutRes.Shallow {
		t.Fatalf("IsAncestor(c0, c2) across shallow boundary c1 = (%+v, %v), want IsAncestor=false, Shallow=true", cutRes, err)
	}

	// Promised absence on tip and internal parent:
	promStore := newMemObjectStore(object.SHA1)
	pBase := makeCommit(t, promStore, 100, nil, commitOpts{message: "pBase\n"})
	pChild := makeCommit(t, promStore, 200, []object.Commit{pBase}, commitOpts{message: "pChild\n"})
	promTipID := mustHexID(t, object.SHA1, 0x77)
	promStore.markPromised(pBase.ID(), "origin")
	promStore.markPromised(promTipID, "origin")

	lazyPromTip, err := revision.LazyCommit(promTipID, promStore)
	if err != nil {
		t.Fatal(err)
	}
	pChildBound := promStore.commit(t, pChild.ID())

	// Promised A=B returns IsAncestor=false with PromisedCut{ID: promTipID, Started: true}!
	promSelf, err := revision.IsAncestor(ctx, lazyPromTip, lazyPromTip)
	if err != nil || promSelf.IsAncestor || len(promSelf.PromisedCuts) != 1 ||
		promSelf.PromisedCuts[0] != (revision.PromisedCut{ID: promTipID, Started: true}) {
		t.Fatalf("IsAncestor(promised, promised) = (%+v, %v)", promSelf, err)
	}

	// MergeBasesMany with empty twos on promised tip returns empty bases + PromisedCut!
	mbEmptyProm, err := revision.MergeBasesMany(ctx, lazyPromTip)
	if err != nil || len(mbEmptyProm.Bases) != 0 || len(mbEmptyProm.PromisedCuts) != 1 {
		t.Fatalf("MergeBasesMany(promisedTip) = (%+v, %v)", mbEmptyProm, err)
	}
	// OctopusMergeBases singleton promised tip returns empty bases + PromisedCut!
	octProm, err := revision.OctopusMergeBases(ctx, lazyPromTip)
	if err != nil || len(octProm.Bases) != 0 || len(octProm.PromisedCuts) != 1 {
		t.Fatalf("OctopusMergeBases(promisedTip) = (%+v, %v)", octProm, err)
	}
	// AheadBehind on pChild (whose parent pBase is promised-absent) cuts pBase and reports PromisedCut!
	abProm, err := revision.AheadBehind(ctx, pChildBound, lazyPromTip)
	if err != nil || abProm.Ahead != 1 || abProm.Behind != 0 || len(abProm.PromisedCuts) != 2 {
		t.Fatalf("AheadBehind with promised parent & tip = (%+v, %v)", abProm, err)
	}
}

func TestIsAncestorCorrectedDateAndSaturatedGenerationPruning(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-commit-graph-generation-use", "REQ-commit-graph-mixed-generation")

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	// Build chain c0 <- c1 <- c2 <- c3 and unrelated branch u0 <- u1 where
	// u0 would fail if expanded, proving correctedDate prunes u1 before u0 is read.
	c0 := makeCommit(t, store, 100, nil, commitOpts{message: "c0\n"})
	c1 := makeCommit(t, store, 200, []object.Commit{c0}, commitOpts{message: "c1\n"})
	c2 := makeCommit(t, store, 300, []object.Commit{c1}, commitOpts{message: "c2\n"})
	c3 := makeCommit(t, store, 400, []object.Commit{c2}, commitOpts{message: "c3\n"})
	u0 := makeCommit(t, store, 50, nil, commitOpts{message: "u0\n"})
	u1 := makeCommit(t, store, 150, []object.Commit{u0}, commitOpts{message: "u1\n"})

	store.injectFailure(u0.ID(), &object.CorruptError{ID: u0.ID(), Detail: "u0 must be pruned by correctedDate"})

	accel := newMockAccelReader(store)
	accel.hasCorrectedMap = true
	accel.correctedDates[c2.ID()] = 300
	accel.correctedDates[u1.ID()] = 150

	c2Obj, _ := accel.Object(ctx, c2.ID())
	u1Obj, _ := accel.Object(ctx, u1.ID())
	res, err := revision.IsAncestor(ctx, c2Obj.(object.Commit), u1Obj.(object.Commit))
	if err != nil || res.IsAncestor {
		t.Fatalf("IsAncestor(c2, u1) with correctedDate pruning = (%+v, %v), want false, nil", res, err)
	}

	// Mixed generation (correctedDate == 0, nonzero topoLevels): equal saturated
	// levels 0x3fffffff MUST NOT treat c2 as unreachable from c3!
	const sat = uint32(0x3fffffff)
	accel.correctedDates = make(map[object.ID]uint64)
	accel.generations[c0.ID()] = 0
	accel.generations[c1.ID()] = 0
	accel.generations[c2.ID()] = sat
	accel.generations[c3.ID()] = sat

	c0Obj, _ := accel.Object(ctx, c0.ID())
	c3Obj, _ := accel.Object(ctx, c3.ID())
	satRes, err := revision.IsAncestor(ctx, c2Obj.(object.Commit), c3Obj.(object.Commit))
	if err != nil || !satRes.IsAncestor {
		t.Fatalf("IsAncestor(c2, c3) at equal saturated level = (%+v, %v), want true, nil", satRes, err)
	}
	zeroRes, err := revision.IsAncestor(ctx, c0Obj.(object.Commit), c3Obj.(object.Commit))
	if err != nil || !zeroRes.IsAncestor {
		t.Fatalf("IsAncestor(c0, c3) with zero level = (%+v, %v), want true, nil", zeroRes, err)
	}
}

func TestGenerationAcceleratedAncestryAndAncestorSet(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	// Deep trunk r0 -> r1 -> X -> M; bypass branch Y -> X; asymmetric side chain bLeaf -> bSide -> tipB.
	// Poison r0 so any O(|G|) walk below X explodes immediately!
	r0 := makeCommit(t, store, 10, nil, commitOpts{message: "r0\n"})
	r1 := makeCommit(t, store, 20, []object.Commit{r0}, commitOpts{message: "r1\n"})
	cX := makeCommit(t, store, 50, []object.Commit{r1}, commitOpts{message: "X\n"})
	cM := makeCommit(t, store, 100, []object.Commit{cX}, commitOpts{message: "M\n"})
	cY := makeCommit(t, store, 80, []object.Commit{cX}, commitOpts{message: "Y\n"})
	bLeaf := makeCommit(t, store, 60, []object.Commit{cX}, commitOpts{message: "bLeaf\n"})
	bSide := makeCommit(t, store, 70, []object.Commit{bLeaf}, commitOpts{message: "bSide\n"})
	tipA := makeCommit(t, store, 120, []object.Commit{cM, cY}, commitOpts{message: "tipA\n"})
	tipB := makeCommit(t, store, 110, []object.Commit{cM, bSide}, commitOpts{message: "tipB\n"})
	tipC := makeCommit(t, store, 90, []object.Commit{cY}, commitOpts{message: "tipC\n"})

	store.injectFailure(r0.ID(), &object.CorruptError{ID: r0.ID(), Detail: "deep root r0 must not be read"})

	accel := newMockAccelReader(store)
	accel.hasCorrectedMap = true
	accel.correctedDates[r0.ID()] = 10
	accel.correctedDates[r1.ID()] = 20
	accel.correctedDates[cX.ID()] = 50
	accel.correctedDates[bLeaf.ID()] = 60
	accel.correctedDates[bSide.ID()] = 70
	accel.correctedDates[cY.ID()] = 80
	accel.correctedDates[tipC.ID()] = 90
	accel.correctedDates[cM.ID()] = 100
	accel.correctedDates[tipB.ID()] = 110
	accel.correctedDates[tipA.ID()] = 120

	bind := func(c object.Commit) object.Commit {
		return object.BindReader(c, accel).(object.Commit)
	}

	// 1. AheadBehind on bypass + asymmetric side chain: tipA has [tipA, Y] (Ahead=2),
	// tipB has [tipB, bSide, bLeaf] (Behind=3, explored after only1Count hits 0!),
	// and common X is NOT double-counted even though M (100) reaches X (50) before Y (80) & bLeaf (60)!
	ab, err := revision.AheadBehind(ctx, bind(tipA), bind(tipB))
	if err != nil || ab.Ahead != 2 || ab.Behind != 3 {
		t.Fatalf("accelerated AheadBehind bypass = (%+v, %v), want Ahead=2 Behind=3", ab, err)
	}

	// 2. Independent: 1-tip fast path and multi-tip cutoff without reading r0.
	ind1, err := revision.Independent(ctx, bind(tipA))
	if err != nil || !slices.Equal(commitIDs(ind1.Commits), []object.ID{tipA.ID()}) {
		t.Fatalf("accelerated Independent(1 tip) = (%+v, %v)", ind1, err)
	}
	indMulti, err := revision.Independent(ctx, bind(tipA), bind(cM), bind(cY), bind(tipB))
	if err != nil || !slices.Equal(commitIDs(indMulti.Commits), []object.ID{tipA.ID(), tipB.ID()}) {
		t.Fatalf("accelerated Independent(multi) = (%v, %v), want [tipA, tipB]", commitIDs(indMulti.Commits), err)
	}

	// 3. UnorderedMergeBasesMany and UnorderedOctopusMergeBases stop at maximal merge bases without reading r0.
	mb2, err := revision.UnorderedMergeBasesMany(ctx, bind(tipA), bind(tipB))
	if err != nil || !slices.Equal(commitIDs(mb2.Bases), []object.ID{cM.ID()}) {
		t.Fatalf("accelerated UnorderedMergeBasesMany = (%v, %v), want [cM]", commitIDs(mb2.Bases), err)
	}
	oct, err := revision.UnorderedOctopusMergeBases(ctx, bind(tipA), bind(tipB), bind(tipC))
	if err != nil || !slices.Equal(commitIDs(oct.Bases), []object.ID{cX.ID()}) {
		t.Fatalf("accelerated UnorderedOctopusMergeBases = (%v, %v), want [cX]", commitIDs(oct.Bases), err)
	}

	// 4. GraphTracker.NewAncestorSet lazy O(delta) membership without reading r0.
	gt := revision.NewGraphTracker()
	as := gt.NewAncestorSet(true)
	if err := as.Add(ctx, bind(cM)); err != nil {
		t.Fatalf("AncestorSet.Add(cM): %v", err)
	}
	if ok, err := as.Contains(ctx, bind(cX)); err != nil || !ok {
		t.Fatalf("AncestorSet.Contains(cX) = (%v, %v), want true", ok, err)
	}
	if ok, err := as.Contains(ctx, bind(cY)); err != nil || ok {
		t.Fatalf("AncestorSet.Contains(cY) = (%v, %v), want false", ok, err)
	}
}
