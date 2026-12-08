package revision_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestWalkOptionValidationAndPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-revision-walk-inputs",
		"REQ-revision-walk-options-first",
		"REQ-revision-walk-id-first",
		"REQ-revision-walk-cancel",
		"REQ-revision-walk-outcomes",
		"REQ-revision-walk-read-failure",
	)

	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	store := newMemObjectStore(object.SHA1)
	c1 := makeCommit(t, store, 100, nil, commitOpts{})
	refMain, _ := reference.NewName("refs/heads/main")
	logs := &memReflogReader{}

	// 1. Invalid walk options fail BEFORE nil-commit checks and BEFORE context cancellation!
	badDefs := []struct {
		name string
		def  revision.WalkDefinition
	}{
		{"unknown order", revision.WalkDefinition{Starts: []object.Commit{nil}, Options: revision.WalkOptions{Order: 99}}},
		{"unknown simp", revision.WalkDefinition{Starts: []object.Commit{nil}, Options: revision.WalkOptions{Simplification: 99}}},
		{"unknown nowalk", revision.WalkDefinition{Starts: []object.Commit{nil}, Options: revision.WalkOptions{NoWalk: 99}}},
		{"neg skip", revision.WalkDefinition{Starts: []object.Commit{nil}, Options: revision.WalkOptions{Skip: -1}}},
		{"neg max", revision.WalkDefinition{Starts: []object.Commit{nil}, Options: revision.WalkOptions{MaxCount: opt.Of(-1)}}},
		{"neg oldest", revision.WalkDefinition{Starts: []object.Commit{nil}, Options: revision.WalkOptions{OldestCount: opt.Of(-1)}}},
		{"neg minparents", revision.WalkDefinition{Starts: []object.Commit{nil}, Options: revision.WalkOptions{MinParents: -1}}},
		{"neg maxparents", revision.WalkDefinition{Starts: []object.Commit{nil}, Options: revision.WalkOptions{MaxParents: opt.Of(-1)}}},
		{"prunemintime without MinTime", revision.WalkDefinition{Starts: []object.Commit{nil}, Options: revision.WalkOptions{PruneMinTime: true}}},
		{"decoration IDs without SimplifyByDecoration", revision.WalkDefinition{Starts: []object.Commit{nil}, Options: revision.WalkOptions{DecorationIDs: []object.ID{c1.ID()}}}},
		{"ancestry anchors without AncestryPath", revision.WalkDefinition{Starts: []object.Commit{nil}, Options: revision.WalkOptions{AncestryAnchors: []object.Commit{c1}}}},
		{"both side filters", revision.WalkDefinition{Starts: []object.Commit{nil}, Options: revision.WalkOptions{SideFilter: revision.SideFilterLeftOnly | revision.SideFilterRightOnly}}},
		{"both patch equiv", revision.WalkDefinition{Starts: []object.Commit{nil}, Options: revision.WalkOptions{PatchEquivalence: revision.PatchEquivMark | revision.PatchEquivOmit}}},
		{"oldest + skip", revision.WalkDefinition{Starts: []object.Commit{nil}, Options: revision.WalkOptions{OldestCount: opt.Of(1), Skip: 1}}},
		{"oldest + max", revision.WalkDefinition{Starts: []object.Commit{nil}, Options: revision.WalkOptions{OldestCount: opt.Of(1), MaxCount: opt.Of(1)}}},
		{"maximal + boundary", revision.WalkDefinition{Starts: []object.Commit{nil}, Options: revision.WalkOptions{MaximalOnly: true, Boundary: true}}},
		{"tracksides without sym", revision.WalkDefinition{Starts: []object.Commit{nil}, Options: revision.WalkOptions{TrackSides: true}}},
		{"implicit ancestry-path without bottom", revision.WalkDefinition{Starts: []object.Commit{nil}, Options: revision.WalkOptions{AncestryPath: true}}},
		{"follow empty path", revision.WalkDefinition{Starts: []object.Commit{nil}, Options: revision.WalkOptions{Follow: &revision.FollowOptions{}}}},
		{"follow neg score", revision.WalkDefinition{Starts: []object.Commit{nil}, Options: revision.WalkOptions{Follow: &revision.FollowOptions{Path: "a.txt", MinimumScore: -1}}}},
		{"unknown grep engine", revision.WalkDefinition{Starts: []object.Commit{nil}, Options: revision.WalkOptions{MessageFilter: &revision.MessageFilter{Engine: 99}}}},
		{"reflog grep without reflog walk", revision.WalkDefinition{Starts: []object.Commit{nil}, Options: revision.WalkOptions{MessageFilter: &revision.MessageFilter{ReflogPatterns: []string{"x"}}}}},
		{"reflog + excludes", revision.WalkDefinition{Reflog: &revision.ReflogWalk{Starts: []revision.ReflogStart{{Name: refMain}}, Reflogs: logs, Objects: store}, Excludes: []object.Commit{c1}}},
		{"reflog + reverse", revision.WalkDefinition{Reflog: &revision.ReflogWalk{Starts: []revision.ReflogStart{{Name: refMain}}, Reflogs: logs, Objects: store}, Options: revision.WalkOptions{Reverse: true}}},
		{"reflog + side filter", revision.WalkDefinition{Reflog: &revision.ReflogWalk{Starts: []revision.ReflogStart{{Name: refMain}}, Reflogs: logs, Objects: store}, Options: revision.WalkOptions{SideFilter: revision.SideFilterRightOnly}}},
		{"reflog + patch equiv", revision.WalkDefinition{Reflog: &revision.ReflogWalk{Starts: []revision.ReflogStart{{Name: refMain}}, Reflogs: logs, Objects: store}, Options: revision.WalkOptions{PatchEquivalence: revision.PatchEquivMark}}},
		{"reflog + ancestry-path", revision.WalkDefinition{Reflog: &revision.ReflogWalk{Starts: []revision.ReflogStart{{Name: refMain}}, Reflogs: logs, Objects: store}, Options: revision.WalkOptions{AncestryPath: true, AncestryAnchors: []object.Commit{c1}}}},
		{"retaintreesame + sparse", revision.WalkDefinition{Starts: []object.Commit{nil}, Options: revision.WalkOptions{RetainTreeSame: true, Sparse: true}}},
		{"retaintreesame + rewriteparents", revision.WalkDefinition{Starts: []object.Commit{nil}, Options: revision.WalkOptions{RetainTreeSame: true, RewriteParents: true}}},
		{"retaintreesame + simplifymerges", revision.WalkDefinition{Starts: []object.Commit{nil}, Options: revision.WalkOptions{RetainTreeSame: true, Simplification: revision.SimplifyMerges}}},
		{"retaintreesame + simplifybydecoration", revision.WalkDefinition{Starts: []object.Commit{nil}, Options: revision.WalkOptions{RetainTreeSame: true, Simplification: revision.SimplifyByDecoration}}},
		{"retaintreesame + follow", revision.WalkDefinition{Starts: []object.Commit{nil}, Options: revision.WalkOptions{RetainTreeSame: true, Follow: &revision.FollowOptions{Path: "a.txt"}}}},
	}

	for _, tc := range badDefs {
		if _, _, err := revision.Collect(canceledCtx, tc.def); !errors.Is(err, revision.ErrInvalidWalkOptions) {
			t.Fatalf("%s: Collect = %v, want ErrInvalidWalkOptions ahead of nil commit & cancel", tc.name, err)
		}
	}

	// 2. With valid options, nil / mismatched-format commit fails BEFORE cancellation!
	if _, _, err := revision.Collect(canceledCtx, revision.WalkDefinition{Starts: []object.Commit{nil}}); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("nil start commit = %v, want ErrInvalidLookupArgument ahead of cancel", err)
	}
	c256 := &topologyOnlyCommit{id: mustHexID(t, object.SHA256, 0x33)}
	if _, _, err := revision.Collect(canceledCtx, revision.WalkDefinition{
		Starts:   []object.Commit{c1},
		Excludes: []object.Commit{c256},
	}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("SHA1/SHA256 mismatch = %v, want ErrFormatMismatch ahead of cancel", err)
	}

	// 3. With valid options & commits, cancellation fails BEFORE graph reads!
	exploding := &topologyOnlyCommit{id: mustHexID(t, object.SHA1, 0x44), failErr: errors.New("boom")}
	if _, _, err := revision.Collect(canceledCtx, revision.WalkDefinition{
		Starts:  []object.Commit{exploding},
		Options: revision.WalkOptions{Order: revision.OrderTopologyOnly},
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled walk = %v, want context.Canceled", err)
	}

	// 4. Non-promised read failure fails the walk with error kind and commit ID (REQ-revision-walk-read-failure).
	badID := mustHexID(t, object.SHA1, 0x55)
	store.injectFailure(badID, &object.CorruptError{ID: badID, Detail: "bad commit"})
	lazyBad, _ := revision.LazyCommit(badID, store)
	if _, _, err := revision.Collect(ctx, revision.WalkDefinition{Starts: []object.Commit{lazyBad}}); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("corrupt commit walk = %v, want ErrCorrupt", err)
	}
}

func TestStreamingDefaultReadBoundAndRelease(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-revision-walk-streaming",
		"REQ-revision-walk-count-streaming",
		"REQ-revision-walk-terminal",
		"REQ-revision-walk-complete",
		"REQ-revision-walk-release",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	// Build chain c0 (oldest) <- c1 <- c2 <- c3 <- c4 (newest tip), where c0 & c1
	// would PANIC if ever touched during a MaxCount=2 walk from c4!
	c0 := makeCommit(t, store, 100, nil, commitOpts{message: "c0\n"})
	c1 := makeCommit(t, store, 200, []object.Commit{c0}, commitOpts{message: "c1\n"})
	c2 := makeCommit(t, store, 300, []object.Commit{c1}, commitOpts{message: "c2\n"})
	c3 := makeCommit(t, store, 400, []object.Commit{c2}, commitOpts{message: "c3\n"})
	c4 := makeCommit(t, store, 500, []object.Commit{c3}, commitOpts{message: "c4\n"})

	// Inject lethal corruption on c0 and c1 in store so reading c1 or c0's commit
	// headers would immediately fail/explode if streaming read too far!
	store.injectFailure(c0.ID(), &object.CorruptError{ID: c0.ID(), Detail: "deep ancestor c0 must never be read"})
	store.injectFailure(c1.ID(), &object.CorruptError{ID: c1.ID(), Detail: "deep ancestor c1 must never be read"})

	var mu sync.Mutex
	parentsReads := make(map[object.ID]int)
	committerReads := make(map[object.ID]int)
	openStreams := 0

	wrappedTip := &countingCommit{
		Commit:         store.commit(t, c4.ID()),
		mu:             &mu,
		parentsReads:   parentsReads,
		committerReads: committerReads,
		openStreams:    &openStreams,
	}

	// MaxCount=2 must yield c4 BEFORE popping c3, and read Parents ONLY on c4 and c3
	// (plus Committer on c4, c3, and immediate queued parent c2 — NEVER c1 or c0)!
	var yielded []object.ID
	_, err := revision.Walk(ctx, revision.WalkDefinition{
		Starts: []object.Commit{wrappedTip},
		Options: revision.WalkOptions{
			MaxCount: opt.Of(2),
		},
	}, func(entry revision.WalkEntry) error {
		yielded = append(yielded, entry.Commit.ID())
		if len(yielded) == 1 {
			// When c4 is yielded, queued parent c3 has NOT been popped yet so c2 must remain untouched!
			if parentsReads[c2.ID()] != 0 || committerReads[c2.ID()] != 0 {
				t.Errorf("c2 read (%d parents, %d committer) before c4 callback returned!", parentsReads[c2.ID()], committerReads[c2.ID()])
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("streaming MaxCount=2 Walk failed: %v", err)
	}
	if !slices.Equal(yielded, []object.ID{c4.ID(), c3.ID()}) {
		t.Fatalf("yielded = %v, want [c4, c3]", yielded)
	}
	if parentsReads[c1.ID()] != 0 || committerReads[c1.ID()] != 0 || parentsReads[c0.ID()] != 0 || committerReads[c0.ID()] != 0 {
		t.Fatalf("unexpected deep reads beyond queued immediate parent c2: parents=%v committer=%v", parentsReads, committerReads)
	}

	// Callback error stops immediately with zero further yields and closes all streams.
	stopSentinel := errors.New("caller stop")
	countCalls := 0
	_, err = revision.Walk(ctx, revision.WalkDefinition{
		Starts: []object.Commit{wrappedTip},
		Options: revision.WalkOptions{
			MessageFilter: &revision.MessageFilter{
				Patterns: []string{"c"},
				Engine:   revision.PatternFixed,
			},
		},
	}, func(revision.WalkEntry) error {
		countCalls++
		return stopSentinel
	})
	if !errors.Is(err, stopSentinel) || countCalls != 1 {
		t.Fatalf("callback stop = (%v, calls=%d), want (stopSentinel, 1)", err, countCalls)
	}
	if openStreams != 0 {
		t.Fatalf("unclosed internal streams after callback stop: %d", openStreams)
	}
}

func TestOrdersSymmetricPatchEquivAncestryPathBoundariesAndPredicates(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-revision-walk-projection-inputs",
		"REQ-revision-walk-topology-order",
		"REQ-revision-walk-topology-rank",
		"REQ-revision-walk-selection-stage",
		"REQ-revision-walk-selection-callback",
		"REQ-revision-walk-selection-order",
		"REQ-revision-walk-selection-short-circuit",
		"REQ-revision-walk-graph",
		"REQ-revision-walk-reach",
		"REQ-revision-walk-promised-cut",
		"REQ-revision-walk-promised-report",
		"REQ-revision-walk-exact",
		"REQ-revision-walk-first-parent",
		"REQ-revision-walk-symmetric",
		"REQ-revision-walk-sides",
		"REQ-revision-walk-once",
		"REQ-revision-walk-default-order",
		"REQ-revision-walk-date-ties",
		"REQ-revision-walk-date-order",
		"REQ-revision-walk-author-order",
		"REQ-revision-walk-topological-sequence",
		"REQ-revision-walk-collection",
		"REQ-revision-walk-time",
		"REQ-revision-walk-time-traversal",
		"REQ-revision-walk-time-prune",
		"REQ-revision-walk-counts",
		"REQ-revision-walk-boundary",
		"REQ-revision-walk-boundary-order",
		"REQ-revision-walk-reverse",
		"REQ-revision-walk-filter-order",
		"REQ-revision-walk-parent-bounds",
		"REQ-revision-walk-side-filters",
		"REQ-revision-walk-patch-equivalence",
		"REQ-revision-walk-patch-equivalence-effect",
		"REQ-revision-walk-oldest-count",
		"REQ-revision-walk-maximal-only",
		"REQ-revision-walk-no-walk",
		"REQ-revision-walk-ancestry-path",
		"REQ-revision-walk-native",
		"REQ-revision-walk-live",
		"REQ-revision-walk-finite",
		"REQ-revision-walk-state",
	)

	ctx := context.Background()

	// 1. OrderTopologyOnly over pure topologyOnlyCommits (ZERO timestamp/tree reads!):
	// Seed tips [T1, T2] where T1=(B1, B2) and T2=(B2).
	// BFS discovery ranks: T1=0, T2=1, B1=2, B2=3 -> topological order [T1, T2, B1, B2].
	bRoot := &topologyOnlyCommit{id: mustHexID(t, object.SHA1, 0x01)}
	b1 := &topologyOnlyCommit{id: mustHexID(t, object.SHA1, 0x02), parents: []object.Commit{bRoot}}
	b2 := &topologyOnlyCommit{id: mustHexID(t, object.SHA1, 0x03), parents: []object.Commit{bRoot}}
	t1 := &topologyOnlyCommit{id: mustHexID(t, object.SHA1, 0x04), parents: []object.Commit{b1, b2}}
	t2 := &topologyOnlyCommit{id: mustHexID(t, object.SHA1, 0x05), parents: []object.Commit{b2}}

	topoOnlyOut, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{t1, t2, t1}, // repeated tip deduplicated (REQ-revision-walk-once)
		Options: revision.WalkOptions{Order: revision.OrderTopologyOnly},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(entryCommitIDs(topoOnlyOut), []object.ID{t1.ID(), t2.ID(), b1.ID(), b2.ID(), bRoot.ID()}) {
		t.Fatalf("OrderTopologyOnly = %v, want [t1, t2, b1, b2, bRoot]", entryCommitIDs(topoOnlyOut))
	}

	// 2. Clock-skewed DAG comparing OrderDefault, OrderDate, OrderAuthorDate, and OrderTopological:
	store := newMemObjectStore(object.SHA1)
	// Root (cTime=500, aTime=100) -> Child (cTime=100, aTime=500) -> Merge=(Child, Side) where Side (cTime=300, aTime=200) -> Root.
	cRoot := makeCommit(t, store, 500, nil, commitOpts{hasAuthorSec: true, authorSec: 100})
	cChild := makeCommit(t, store, 100, []object.Commit{cRoot}, commitOpts{hasAuthorSec: true, authorSec: 500})
	cSide := makeCommit(t, store, 300, []object.Commit{cRoot}, commitOpts{hasAuthorSec: true, authorSec: 200})
	cMerge := makeCommit(t, store, 400, []object.Commit{cChild, cSide}, commitOpts{hasAuthorSec: true, authorSec: 400})

	// OrderTopological unlocks cChild then cSide in stored parent order -> LIFO pops cSide BEFORE cChild!
	topoOut, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{cMerge},
		Options: revision.WalkOptions{Order: revision.OrderTopological},
	})
	if err != nil || !slices.Equal(entryCommitIDs(topoOut), []object.ID{cMerge.ID(), cSide.ID(), cChild.ID(), cRoot.ID()}) {
		t.Fatalf("OrderTopological = (%v, %v), want [Merge, Side, Child, Root]", entryCommitIDs(topoOut), err)
	}

	// OrderDate chooses greatest committer time among ready (cSide=300 > cChild=100).
	dateOut, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{cMerge},
		Options: revision.WalkOptions{Order: revision.OrderDate},
	})
	if err != nil || !slices.Equal(entryCommitIDs(dateOut), []object.ID{cMerge.ID(), cSide.ID(), cChild.ID(), cRoot.ID()}) {
		t.Fatalf("OrderDate = (%v, %v), want [Merge, Side, Child, Root]", entryCommitIDs(dateOut), err)
	}

	// OrderAuthorDate chooses greatest author time among ready (cChild=500 > cSide=200)!
	authOut, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{cMerge},
		Options: revision.WalkOptions{Order: revision.OrderAuthorDate},
	})
	if err != nil || !slices.Equal(entryCommitIDs(authOut), []object.ID{cMerge.ID(), cChild.ID(), cSide.ID(), cRoot.ID()}) {
		t.Fatalf("OrderAuthorDate = (%v, %v), want [Merge, Child, Side, Root]", entryCommitIDs(authOut), err)
	}

	// 3. Non-pruning MinTime vs PruneMinTime:
	// cChild has cTime=100 < MinTime=250, while its parent cRoot has cTime=500 >= 250!
	nonPruning, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{cChild},
		Options: revision.WalkOptions{MinTime: opt.Of(int64(250))},
	})
	if err != nil || !slices.Equal(entryCommitIDs(nonPruning), []object.ID{cRoot.ID()}) {
		t.Fatalf("non-pruning MinTime = (%v, %v), want [cRoot]", entryCommitIDs(nonPruning), err)
	}
	pruning, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{cChild},
		Options: revision.WalkOptions{MinTime: opt.Of(int64(250)), PruneMinTime: true},
	})
	if err != nil || len(pruning) != 0 {
		t.Fatalf("pruning MinTime = (%v, %v), want empty", entryCommitIDs(pruning), err)
	}

	// 4. Symmetric walk + TrackSides + PatchEquivMark / PatchEquivOmit + SideFilter:
	symBase := makeCommit(t, store, 1000, nil, commitOpts{files: map[string]string{"a.txt": "base\n"}})
	symLeftSame := makeCommit(t, store, 1010, []object.Commit{symBase}, commitOpts{files: map[string]string{"a.txt": "cherry\n"}, message: "left cherry\n"})
	symLeftUnique := makeCommit(t, store, 1020, []object.Commit{symLeftSame}, commitOpts{files: map[string]string{"a.txt": "cherry\n", "l.txt": "left\n"}})
	symRightSame := makeCommit(t, store, 1015, []object.Commit{symBase}, commitOpts{files: map[string]string{"a.txt": "cherry\n"}, message: "right cherry\n"})

	markedSym, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Symmetric: &revision.SymmetricPair{Left: symLeftUnique, Right: symRightSame},
		Options: revision.WalkOptions{
			TrackSides:       true,
			PatchEquivalence: revision.PatchEquivMark,
		},
	})
	if err != nil || len(markedSym) != 3 {
		t.Fatalf("PatchEquivMark symmetric = (%v, %v), want 3 entries", markedSym, err)
	}
	if markedSym[0].Side != revision.SideLeft || markedSym[0].PatchEquivalent {
		t.Fatalf("symLeftUnique entry = %+v", markedSym[0])
	}
	if markedSym[1].Side != revision.SideRight || !markedSym[1].PatchEquivalent {
		t.Fatalf("symRightSame entry = %+v", markedSym[1])
	}
	if markedSym[2].Side != revision.SideLeft || !markedSym[2].PatchEquivalent {
		t.Fatalf("symLeftSame entry = %+v", markedSym[2])
	}

	omittedSym, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Symmetric: &revision.SymmetricPair{Left: symLeftUnique, Right: symRightSame},
		Options: revision.WalkOptions{
			TrackSides:       true,
			PatchEquivalence: revision.PatchEquivOmit,
		},
	})
	if err != nil || !slices.Equal(entryCommitIDs(omittedSym), []object.ID{symLeftUnique.ID()}) {
		t.Fatalf("PatchEquivOmit = (%v, %v), want [symLeftUnique]", entryCommitIDs(omittedSym), err)
	}

	// SideFilter without a symmetric pair: LeftOnly retains nothing, RightOnly retains everything!
	leftNoSym, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{symBase},
		Options: revision.WalkOptions{SideFilter: revision.SideFilterLeftOnly},
	})
	if err != nil || len(leftNoSym) != 0 {
		t.Fatalf("SideFilterLeftOnly without Symmetric = (%v, %v), want empty", leftNoSym, err)
	}
	rightNoSym, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{symBase},
		Options: revision.WalkOptions{SideFilter: revision.SideFilterRightOnly},
	})
	if err != nil || len(rightNoSym) != 1 {
		t.Fatalf("SideFilterRightOnly without Symmetric = (%v, %v), want 1", rightNoSym, err)
	}

	// 5. Exact AncestryPath divergence from walk.md:690-697:
	// G <- P, P <- C & T2, C <- T1, X <- Z, TA=(T1, Z). Anchor=C, Starts=[TA, T2], Excludes=[X].
	// All equal timestamps! Native visit-time marking misses G; exact AncestryPath retains G!
	apG := makeCommit(t, store, 2000, nil, commitOpts{message: "G\n"})
	apP := makeCommit(t, store, 2000, []object.Commit{apG}, commitOpts{message: "P\n"})
	apC := makeCommit(t, store, 2000, []object.Commit{apP}, commitOpts{message: "C\n"})
	apT2 := makeCommit(t, store, 2000, []object.Commit{apP}, commitOpts{message: "T2\n"})
	apT1 := makeCommit(t, store, 2000, []object.Commit{apC}, commitOpts{message: "T1\n"})
	apX := makeCommit(t, store, 2000, nil, commitOpts{message: "X\n"})
	apZ := makeCommit(t, store, 2000, []object.Commit{apX}, commitOpts{message: "Z\n"})
	apTA := makeCommit(t, store, 2000, []object.Commit{apT1, apZ}, commitOpts{message: "TA\n"})

	for _, starts := range [][]object.Commit{{apTA, apT2}, {apT2, apTA}} {
		apOut, _, err := revision.Collect(ctx, revision.WalkDefinition{
			Starts:   starts,
			Excludes: []object.Commit{apX},
			Options: revision.WalkOptions{
				AncestryPath:    true,
				AncestryAnchors: []object.Commit{apC},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		gotSet := entryCommitIDs(apOut)
		if !slices.Contains(gotSet, apG.ID()) {
			t.Fatalf("exact AncestryPath omitted G for starts %v: got %v", commitIDs(starts), gotSet)
		}
	}

	// 6. SelectionPredicate + Boundary + OldestCount + Reverse + MaximalOnly + NoWalk + WalkSeq:
	predCalls := 0
	// MaxCount=0 invokes NO predicate!
	_, _, err = revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{cMerge},
		Options: revision.WalkOptions{
			MaxCount: opt.Of(0),
			Predicate: revision.SelectionPredicateFunc(func(context.Context, revision.SelectionCandidate) (bool, error) {
				predCalls++
				return true, nil
			}),
		},
	})
	if err != nil || predCalls != 0 {
		t.Fatalf("MaxCount=0 Predicate calls = %d (err=%v), want 0", predCalls, err)
	}

	// Predicate rejection excludes cSide from emission without suppressing descent to cRoot,
	// and cSide appears as a boundary parent of emitted cMerge when Boundary=true!
	boundRev, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{cMerge},
		Options: revision.WalkOptions{
			Order:    revision.OrderDate,
			Boundary: true,
			Reverse:  true,
			Predicate: revision.SelectionPredicateFunc(func(_ context.Context, cand revision.SelectionCandidate) (bool, error) {
				return cand.Commit.ID() != cSide.ID(), nil
			}),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Because Reverse=true reverses AFTER boundary collection, boundary cSide comes FIRST!
	if len(boundRev) != 4 || !boundRev[0].Boundary || boundRev[0].Commit.ID() != cSide.ID() {
		t.Fatalf("Boundary + Reverse + Predicate = %+v, want boundary cSide first", boundRev)
	}

	// OldestCount retains last N non-boundary results.
	oldestOut, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{cMerge},
		Options: revision.WalkOptions{Order: revision.OrderDate, OldestCount: opt.Of(1)},
	})
	if err != nil || !slices.Equal(entryCommitIDs(oldestOut), []object.ID{cRoot.ID()}) {
		t.Fatalf("OldestCount=1 = (%v, %v), want [cRoot]", entryCommitIDs(oldestOut), err)
	}

	// MaximalOnly retains only commits not an ancestor of another reached commit.
	maxOnly, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{cMerge, cSide, cRoot},
		Options: revision.WalkOptions{MaximalOnly: true},
	})
	if err != nil || !slices.Equal(entryCommitIDs(maxOnly), []object.ID{cMerge.ID()}) {
		t.Fatalf("MaximalOnly = (%v, %v), want [cMerge]", entryCommitIDs(maxOnly), err)
	}

	// NoWalkSorted vs NoWalkUnsorted (and cancelled when Excludes is non-empty!).
	nwUnsorted, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{cChild, cMerge},
		Options: revision.WalkOptions{NoWalk: revision.NoWalkUnsorted},
	})
	if err != nil || !slices.Equal(entryCommitIDs(nwUnsorted), []object.ID{cChild.ID(), cMerge.ID()}) {
		t.Fatalf("NoWalkUnsorted = (%v, %v), want [cChild, cMerge]", entryCommitIDs(nwUnsorted), err)
	}
	nwSorted, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{cChild, cMerge},
		Options: revision.WalkOptions{NoWalk: revision.NoWalkSorted},
	})
	if err != nil || !slices.Equal(entryCommitIDs(nwSorted), []object.ID{cMerge.ID(), cChild.ID()}) {
		t.Fatalf("NoWalkSorted = (%v, %v), want [cMerge, cChild]", entryCommitIDs(nwSorted), err)
	}

	// WalkSeq early break and full completion report.
	var seqIDs []object.ID
	seq, seqRepFn := revision.WalkSeq(ctx, revision.WalkDefinition{Starts: []object.Commit{cMerge}})
	for e, sErr := range seq {
		if sErr != nil {
			t.Fatal(sErr)
		}
		seqIDs = append(seqIDs, e.Commit.ID())
		if len(seqIDs) == 1 {
			break
		}
	}
	if len(seqIDs) != 1 {
		t.Fatalf("WalkSeq early break = %v", seqIDs)
	}
	_ = seqRepFn()

	var fullSeqIDs []object.ID
	shWalkReader := shallow.WithBoundaries(store, []object.ID{cChild.ID(), cSide.ID()})
	fullSeq, fullSeqRepFn := revision.WalkSeq(ctx, revision.WalkDefinition{
		Starts: []object.Commit{object.BindReader(cMerge, shWalkReader).(object.Commit)},
	})
	for e, sErr := range fullSeq {
		if sErr != nil {
			t.Fatal(sErr)
		}
		fullSeqIDs = append(fullSeqIDs, e.Commit.ID())
	}
	if !fullSeqRepFn().Shallow || len(fullSeqIDs) != 3 {
		t.Fatalf("WalkSeq full report = (%+v, ids=%v), want Shallow=true and 3 commits", fullSeqRepFn(), fullSeqIDs)
	}

	// 7. OrderTopologyOnly with Symmetric over pure topologyOnlyCommits (never calling Committer/Size),
	// and Boundary + MinParents over graphOnlyCommits (proving probeCommitPresent never calls Size).
	symTopoOut, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Symmetric: &revision.SymmetricPair{Left: t1, Right: t2},
		Options: revision.WalkOptions{
			Order:      revision.OrderTopologyOnly,
			TrackSides: true,
		},
	})
	if err != nil || !slices.Equal(entryCommitIDs(symTopoOut), []object.ID{t1.ID(), t2.ID(), b1.ID()}) {
		t.Fatalf("Symmetric OrderTopologyOnly = (%v, %v), want [t1, t2, b1]", entryCommitIDs(symTopoOut), err)
	}
	gRoot := &graphOnlyCommit{topologyOnlyCommit: topologyOnlyCommit{id: bRoot.ID()}, committer: testIdent("G", 100)}
	gChild := &graphOnlyCommit{topologyOnlyCommit: topologyOnlyCommit{id: b1.ID(), parents: []object.Commit{gRoot}}, committer: testIdent("G", 200)}
	gBoundOut, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{gChild},
		Options: revision.WalkOptions{
			MinParents: 1,
			Boundary:   true,
			MaxCount:   opt.Of(1),
		},
	})
	if err != nil || len(gBoundOut) != 2 || !gBoundOut[1].Boundary || gBoundOut[1].Commit.ID() != gRoot.ID() {
		t.Fatalf("graphOnlyCommit Boundary + MinParents = (%+v, %v)", gBoundOut, err)
	}

	// 8. Streaming parent-rewriting sequence under OrderDefault + RewriteParents + Reverse / Boundary / OldestCount:
	// R0 (f=0, T=10) <- R (f=1, T=40) <- Mid (f=1, T=20, TREESAME to R!) <- Top1 (f=2, T=60)
	// R0 (f=0, T=10) <- Side (f=side, T=30) <- Top2 (f=2, T=50)
	// Under OrderDefault + RewriteParents, rewriting Top1 bypasses Mid (T=20) and immediately admits R (T=40)
	// ahead of Side (T=30): forward sequence is [Top1, Top2, R, Side, R0], so Reverse MUST be [R0, Side, R, Top2, Top1]!
	rwR0 := makeCommit(t, store, 10, nil, commitOpts{files: map[string]string{"f": "0"}})
	rwR := makeCommit(t, store, 40, []object.Commit{rwR0}, commitOpts{files: map[string]string{"f": "1"}})
	rwMid := makeCommit(t, store, 20, []object.Commit{rwR}, commitOpts{files: map[string]string{"f": "1"}})
	rwTop1 := makeCommit(t, store, 60, []object.Commit{rwMid}, commitOpts{files: map[string]string{"f": "2"}})
	rwSide := makeCommit(t, store, 30, []object.Commit{rwR0}, commitOpts{files: map[string]string{"f": "side"}})
	rwTop2 := makeCommit(t, store, 50, []object.Commit{rwSide}, commitOpts{files: map[string]string{"f": "2"}})

	rwRevOut, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{rwTop1, rwTop2},
		Options: revision.WalkOptions{
			PathSelector:   literalPathsSelector("f"),
			RewriteParents: true,
			Reverse:        true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	wantRwRev := []object.ID{rwR0.ID(), rwSide.ID(), rwR.ID(), rwTop2.ID(), rwTop1.ID()}
	if !slices.Equal(entryCommitIDs(rwRevOut), wantRwRev) {
		t.Fatalf("OrderDefault + RewriteParents + Reverse = %v, want %v", entryCommitIDs(rwRevOut), wantRwRev)
	}

	// 9. FirstParent + RewriteParents without path pruning retains all non-promised stored parents
	// while omitting absent promised 2nd+ parents and recording PromisedCut!
	fpStore := newMemObjectStore(object.SHA1)
	fpP1 := makeCommit(t, fpStore, 100, nil, commitOpts{message: "p1\n"})
	fpP2 := makeCommit(t, fpStore, 110, nil, commitOpts{message: "p2\n"})
	fpP3Prom := makeCommit(t, fpStore, 120, nil, commitOpts{message: "p3-promised\n"})
	fpMerge := makeCommit(t, fpStore, 200, []object.Commit{fpP1, fpP2, fpP3Prom}, commitOpts{message: "merge\n"})
	fpStore.markPromised(fpP3Prom.ID(), "origin")

	fpEntries, fpRep, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{fpStore.commit(t, fpMerge.ID())},
		Options: revision.WalkOptions{
			FirstParent:    true,
			RewriteParents: true,
			Boundary:       true,
			MaxCount:       opt.Of(1),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(commitIDs(fpEntries[0].Parents), []object.ID{fpP1.ID(), fpP2.ID()}) {
		t.Fatalf("FirstParent + RewriteParents (no pathspec) Parents = %v, want [fpP1, fpP2]", commitIDs(fpEntries[0].Parents))
	}
	if len(fpRep.PromisedCuts) != 1 || fpRep.PromisedCuts[0].ID != fpP3Prom.ID() {
		t.Fatalf("FirstParent raw[1:] PromisedCuts = %+v, want [fpP3Prom]", fpRep.PromisedCuts)
	}
	if len(fpEntries) != 3 { // fpMerge + boundaries fpP1 and fpP2!
		t.Fatalf("FirstParent + RewriteParents + Boundary entries = %v, want 3 (merge + 2 boundaries)", entryCommitIDs(fpEntries))
	}

	// 10. NoWalk with SideFilterLeftOnly (empty), PathSelector pruning, and populated Parents.
	nwLeft, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{cMerge},
		Options: revision.WalkOptions{NoWalk: revision.NoWalkUnsorted, SideFilter: revision.SideFilterLeftOnly},
	})
	if err != nil || len(nwLeft) != 0 {
		t.Fatalf("NoWalk + SideFilterLeftOnly = (%v, %v), want empty", nwLeft, err)
	}
	if len(nwUnsorted[1].Parents) != 2 || len(nwUnsorted[1].OriginalParents) != 2 {
		t.Fatalf("NoWalk cMerge Parents = (%v, %v), want 2 parents", nwUnsorted[1].Parents, nwUnsorted[1].OriginalParents)
	}
	nwPruned, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{rwMid, rwR}, // rwMid is TREESAME on "f", rwR changed "f"!
		Options: revision.WalkOptions{NoWalk: revision.NoWalkUnsorted, PathSelector: literalPathsSelector("f")},
	})
	if err != nil || !slices.Equal(entryCommitIDs(nwPruned), []object.ID{rwR.ID()}) {
		t.Fatalf("NoWalk + PathSelector = (%v, %v), want [rwR]", entryCommitIDs(nwPruned), err)
	}

	// 11. runNoWalk dense RewriteParents across TREESAME ancestors (without adding ancestors to selected),
	// and cycle-refusal discipline on self-loop tips.
	nwDenseRewrite, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{rwTop1},
		Options: revision.WalkOptions{
			NoWalk:         revision.NoWalkUnsorted,
			PathSelector:   literalPathsSelector("f"),
			RewriteParents: true,
		},
	})
	if err != nil || len(nwDenseRewrite) != 1 || nwDenseRewrite[0].Commit.ID() != rwTop1.ID() {
		t.Fatalf("NoWalk dense RewriteParents entries = (%v, %v), want [rwTop1]", entryCommitIDs(nwDenseRewrite), err)
	}
	if !slices.Equal(commitIDs(nwDenseRewrite[0].Parents), []object.ID{rwR.ID()}) ||
		!slices.Equal(commitIDs(nwDenseRewrite[0].OriginalParents), []object.ID{rwMid.ID()}) {
		t.Fatalf("NoWalk dense RewriteParents Parents=%v OriginalParents=%v, want [rwR] / [rwMid]",
			commitIDs(nwDenseRewrite[0].Parents), commitIDs(nwDenseRewrite[0].OriginalParents))
	}

	cycStore := shallow.WithParentOverrides(store, map[object.ID][]object.ID{
		rwTop1.ID(): {rwTop1.ID()},
	})
	rwTop1SelfObj, _ := cycStore.Object(ctx, rwTop1.ID())
	if _, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{rwTop1SelfObj.(object.Commit)},
		Options: revision.WalkOptions{NoWalk: revision.NoWalkUnsorted},
	}); !errors.Is(err, revision.ErrGraphCycle) {
		t.Fatalf("Walk NoWalk on self-loop tip = %v, want ErrGraphCycle", err)
	}

	// Enum Valid/String sanity checks.
	if !revision.OrderDefault.Valid() || revision.OrderTopologyOnly.String() != "topology-only" ||
		!revision.NoWalkSorted.Valid() || revision.NoWalkSorted.String() != "sorted" ||
		!revision.SideLeft.Valid() || revision.SideLeft.String() != "left" ||
		!revision.SideFilterRightOnly.Valid() || revision.SideFilterRightOnly.String() != "right-only" ||
		!revision.PatchEquivOmit.Valid() || revision.PatchEquivOmit.String() != "omit" {
		t.Fatal("unexpected Walk enum Valid/String behavior")
	}
}

func TestWalkRetainTreeSameFlag(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	c0 := makeCommit(t, store, 100, nil, commitOpts{files: map[string]string{"a": "1", "b": "1"}})
	c1 := makeCommit(t, store, 200, []object.Commit{c0}, commitOpts{files: map[string]string{"a": "1", "b": "2"}})
	c2 := makeCommit(t, store, 300, []object.Commit{c1}, commitOpts{files: map[string]string{"a": "2", "b": "2"}})

	// Streaming walk (no exclusions) with RetainTreeSame: true marks c1 TreeSame on path "a".
	streamEntries, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{c2},
		Options: revision.WalkOptions{
			PathSelector:   literalPathsSelector("a"),
			RetainTreeSame: true,
		},
	})
	if err != nil || len(streamEntries) != 3 {
		t.Fatalf("streaming RetainTreeSame walk = (%d, %v), want 3 entries", len(streamEntries), err)
	}
	if streamEntries[0].TreeSame || !streamEntries[1].TreeSame || streamEntries[2].TreeSame {
		t.Fatalf("streaming TreeSame flags = [%v, %v, %v], want [false, true, false]",
			streamEntries[0].TreeSame, streamEntries[1].TreeSame, streamEntries[2].TreeSame)
	}

	// Collected walk (with exclusion) with RetainTreeSame: true marks c1 TreeSame on path "a".
	collEntries, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:   []object.Commit{c2},
		Excludes: []object.Commit{c0},
		Options: revision.WalkOptions{
			PathSelector:   literalPathsSelector("a"),
			RetainTreeSame: true,
		},
	})
	if err != nil || len(collEntries) != 2 {
		t.Fatalf("collected RetainTreeSame walk = (%d, %v), want 2 entries", len(collEntries), err)
	}
	if collEntries[0].TreeSame || !collEntries[1].TreeSame {
		t.Fatalf("collected TreeSame flags = [%v, %v], want [false, true]",
			collEntries[0].TreeSame, collEntries[1].TreeSame)
	}

	badRetainCases := []struct {
		name string
		opts revision.WalkOptions
		sub  string
	}{
		{
			name: "Sparse+RetainTreeSame",
			opts: revision.WalkOptions{RetainTreeSame: true, Sparse: true},
			sub:  "RetainTreeSame cannot be combined with Sparse",
		},
		{
			name: "RewriteParents+RetainTreeSame",
			opts: revision.WalkOptions{RetainTreeSame: true, RewriteParents: true},
			sub:  "RetainTreeSame cannot be combined with RewriteParents",
		},
		{
			name: "SimplifyMerges+RetainTreeSame",
			opts: revision.WalkOptions{RetainTreeSame: true, Simplification: revision.SimplifyMerges},
			sub:  "RetainTreeSame cannot be combined with merge or decoration simplification",
		},
		{
			name: "SimplifyByDecoration+RetainTreeSame",
			opts: revision.WalkOptions{RetainTreeSame: true, Simplification: revision.SimplifyByDecoration},
			sub:  "RetainTreeSame cannot be combined with merge or decoration simplification",
		},
		{
			name: "Follow+RetainTreeSame",
			opts: revision.WalkOptions{RetainTreeSame: true, Follow: &revision.FollowOptions{Path: "a"}},
			sub:  "RetainTreeSame cannot be combined with Follow",
		},
	}
	for _, tc := range badRetainCases {
		err := revision.ValidateWalkOptions(tc.opts)
		var invErr *revision.InvalidWalkOptionsError
		if !errors.Is(err, revision.ErrInvalidWalkOptions) || !errors.As(err, &invErr) || invErr.Option != "RetainTreeSame" || invErr.Reason != tc.sub {
			t.Fatalf("%s: ValidateWalkOptions = (%+v, %v), want Option=RetainTreeSame Reason=%q", tc.name, invErr, err, tc.sub)
		}
	}
}

func TestWalkLazyExclusionAndSymmetricGenerationPruning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	// Deep history r0 -> c0 -> c1 -> c2, then two branches c2 -> c3 -> c4 and c2 -> cSide.
	r0 := makeCommit(t, store, 50, nil, commitOpts{message: "r0\n"})
	c0 := makeCommit(t, store, 100, []object.Commit{r0}, commitOpts{message: "c0\n"})
	c1 := makeCommit(t, store, 200, []object.Commit{c0}, commitOpts{message: "c1\n"})
	c2 := makeCommit(t, store, 300, []object.Commit{c1}, commitOpts{message: "c2\n"})
	c3 := makeCommit(t, store, 400, []object.Commit{c2}, commitOpts{message: "c3\n"})
	c4 := makeCommit(t, store, 500, []object.Commit{c3}, commitOpts{message: "c4\n"})
	cSide := makeCommit(t, store, 450, []object.Commit{c2}, commitOpts{message: "cSide\n"})

	// Poison deep ancestors r0 and c0 (beyond c2's immediate parent c1) so any walk
	// that expands past the excluded frontier c2 -> c1 fails immediately.
	store.injectFailure(r0.ID(), &object.CorruptError{ID: r0.ID(), Detail: "r0 must not be read"})
	store.injectFailure(c0.ID(), &object.CorruptError{ID: c0.ID(), Detail: "c0 must not be read"})

	accel := newMockAccelReader(store)
	accel.generations[r0.ID()] = 1
	accel.generations[c0.ID()] = 2
	accel.generations[c1.ID()] = 3
	accel.generations[c2.ID()] = 4
	accel.generations[c3.ID()] = 5
	accel.generations[c4.ID()] = 6
	accel.generations[cSide.ID()] = 5

	bind := func(c object.Commit) object.Commit {
		return object.BindReader(c, accel).(object.Commit)
	}

	exclOut, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:   []object.Commit{bind(c4)},
		Excludes: []object.Commit{bind(c2)},
	})
	if err != nil || !slices.Equal(entryCommitIDs(exclOut), []object.ID{c4.ID(), c3.ID()}) {
		t.Fatalf("lazy excluded walk = (%v, %v), want [c4, c3]", entryCommitIDs(exclOut), err)
	}

	symOut, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Symmetric: &revision.SymmetricPair{Left: bind(c4), Right: bind(cSide)},
		Options:   revision.WalkOptions{TrackSides: true},
	})
	if err != nil || !slices.Equal(entryCommitIDs(symOut), []object.ID{c4.ID(), cSide.ID(), c3.ID()}) {
		t.Fatalf("lazy symmetric walk = (%v, %v), want [c4, cSide, c3]", entryCommitIDs(symOut), err)
	}
}
