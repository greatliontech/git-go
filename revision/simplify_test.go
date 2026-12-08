package revision_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/stipulator/stipulate"
)

type stubFollowPathSelector struct {
	diff.Selector
	path       string
	disallowed bool
}

func (s stubFollowPathSelector) FollowPathSpec() (string, bool) {
	return s.path, s.disallowed
}

func entryCommitIDs(entries []revision.WalkEntry) []object.ID {
	out := make([]object.ID, len(entries))
	for i, e := range entries {
		out[i] = e.Commit.ID()
	}
	return out
}

func TestPathSimplificationExactRelevanceAndModes(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-revision-walk-path-stage",
		"REQ-revision-walk-path-comparison",
		"REQ-revision-walk-path-default",
		"REQ-revision-walk-path-density",
		"REQ-revision-walk-path-full",
		"REQ-revision-walk-path-rewrite",
		"REQ-revision-walk-path-sparse-parents",
		"REQ-revision-walk-path-rewrite-sequence",
		"REQ-revision-walk-path-full-rewrite",
		"REQ-revision-walk-path-sparse",
		"REQ-revision-walk-path-simplify-merges",
		"REQ-revision-walk-path-simplify-order",
		"REQ-revision-walk-path-simplify-parents",
		"REQ-revision-walk-path-simplify-collapse",
		"REQ-revision-walk-path-show-pulls",
		"REQ-revision-walk-path-remove-empty",
		"REQ-revision-walk-path-decoration",
		"REQ-revision-walk-path-decoration-input",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)
	selF := literalPathsSelector("f")

	// 1. Exact parent relevance example from walk.md:517-529:
	// R0 (f=0, T=10), P->R0 (f=1, T=30), Q->R0 (f=2, T=35), E1->P (f=1, T=40),
	// E->E1 (f=1, T=50), M=(P,Q) (f=1, T=60).
	// Walking M excluding E on path f: P is reachable from E (and not an excluded tip),
	// so P is irrelevant! Both M excluding E and M excluding E1 emit [M, Q].
	r0 := makeCommit(t, store, 10, nil, commitOpts{files: map[string]string{"f": "0"}})
	p := makeCommit(t, store, 30, []object.Commit{r0}, commitOpts{files: map[string]string{"f": "1"}})
	q := makeCommit(t, store, 35, []object.Commit{r0}, commitOpts{files: map[string]string{"f": "2"}})
	e1 := makeCommit(t, store, 40, []object.Commit{p}, commitOpts{files: map[string]string{"f": "1"}})
	e := makeCommit(t, store, 50, []object.Commit{e1}, commitOpts{files: map[string]string{"f": "1"}})
	m := makeCommit(t, store, 60, []object.Commit{p, q}, commitOpts{files: map[string]string{"f": "1"}})

	for _, excl := range []object.Commit{e, e1} {
		got, _, err := revision.Collect(ctx, revision.WalkDefinition{
			Starts:   []object.Commit{m},
			Excludes: []object.Commit{excl},
			Options:  revision.WalkOptions{PathSelector: selF},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(entryCommitIDs(got), []object.ID{m.ID(), q.ID()}) {
			t.Fatalf("Walk(M ^%s -- f) = %v, want [M, Q]", excl.ID(), entryCommitIDs(got))
		}
	}

	// Excluded-tip exception (walk.md:526-529): M=(A, B) with f=a, walking M excluding A emits nothing!
	ci := makeCommit(t, store, 100, nil, commitOpts{files: map[string]string{"f": "0"}})
	ca := makeCommit(t, store, 110, []object.Commit{ci}, commitOpts{files: map[string]string{"f": "a"}})
	cb := makeCommit(t, store, 120, []object.Commit{ci}, commitOpts{files: map[string]string{"f": "b"}})
	cm := makeCommit(t, store, 130, []object.Commit{ca, cb}, commitOpts{files: map[string]string{"f": "a"}})
	gotExTip, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:   []object.Commit{cm},
		Excludes: []object.Commit{ca},
		Options:  revision.WalkOptions{PathSelector: selF},
	})
	if err != nil || len(gotExTip) != 0 {
		t.Fatalf("Walk(M ^A -- f) = (%v, %v), want empty", entryCommitIDs(gotExTip), err)
	}

	// 2. --simplify-merges "-s ours" TREESAME parent retention:
	// I (f="init") -> A (f="mod") and X=(I, A) (f="init": TREESAME to I, !TREESAME to A).
	// Under SimplifyMerges + RewriteParents, X MUST retain both parents [I, A] (I not dropped as redundant)!
	sI := makeCommit(t, store, 200, nil, commitOpts{files: map[string]string{"f": "init"}})
	sA := makeCommit(t, store, 210, []object.Commit{sI}, commitOpts{files: map[string]string{"f": "mod"}})
	sX := makeCommit(t, store, 220, []object.Commit{sI, sA}, commitOpts{files: map[string]string{"f": "init"}})

	simpOurs, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{sX},
		Options: revision.WalkOptions{
			PathSelector:   selF,
			Simplification: revision.SimplifyMerges,
			RewriteParents: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(entryCommitIDs(simpOurs), []object.ID{sX.ID(), sA.ID(), sI.ID()}) {
		t.Fatalf("SimplifyMerges(-s ours) commits = %v, want [X, A, I]", entryCommitIDs(simpOurs))
	}
	if !slices.Equal(commitIDs(simpOurs[0].Parents), []object.ID{sI.ID(), sA.ID()}) {
		t.Fatalf("SimplifyMerges(-s ours) X.Parents = %v, want [I, A] (retain one tree-same parent)", commitIDs(simpOurs[0].Parents))
	}

	// 3. --show-pulls retains a pull merge (first parent !TREESAME, second parent TREESAME).
	pPull := makeCommit(t, store, 230, []object.Commit{sI, sA}, commitOpts{files: map[string]string{"f": "mod"}})
	defNoPulls, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{pPull},
		Options: revision.WalkOptions{PathSelector: selF},
	})
	if err != nil || !slices.Equal(entryCommitIDs(defNoPulls), []object.ID{sA.ID(), sI.ID()}) {
		t.Fatalf("default without ShowPulls = (%v, %v), want [A, I]", entryCommitIDs(defNoPulls), err)
	}
	defWithPulls, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{pPull},
		Options: revision.WalkOptions{PathSelector: selF, ShowPulls: true},
	})
	if err != nil || !slices.Equal(entryCommitIDs(defWithPulls), []object.ID{pPull.ID(), sA.ID(), sI.ID()}) {
		t.Fatalf("default with ShowPulls = (%v, %v), want [Pull, A, I]", entryCommitIDs(defWithPulls), err)
	}

	// 4. --full-history, --sparse, --parents + --full-diff, and --remove-empty.
	emptyBefore := makeCommit(t, store, 300, nil, commitOpts{files: map[string]string{"other": "1"}})
	emptyMid := makeCommit(t, store, 310, []object.Commit{emptyBefore}, commitOpts{files: map[string]string{"other": "2"}})
	addF := makeCommit(t, store, 320, []object.Commit{emptyMid}, commitOpts{files: map[string]string{"other": "2", "f": "born"}})
	untouchedTop := makeCommit(t, store, 330, []object.Commit{addF}, commitOpts{files: map[string]string{"other": "3", "f": "born"}})

	sparseOut, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{untouchedTop},
		Options: revision.WalkOptions{
			PathSelector:   selF,
			Sparse:         true,
			RewriteParents: true,
		},
	})
	if err != nil || len(sparseOut) != 4 {
		t.Fatalf("Sparse=true len = (%d, %v), want 4", len(sparseOut), err)
	}

	remEmptyOut, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{untouchedTop},
		Options: revision.WalkOptions{
			PathSelector:   selF,
			RemoveEmpty:    true,
			RewriteParents: true,
			FullDiff:       true,
		},
	})
	if err != nil || !slices.Equal(entryCommitIDs(remEmptyOut), []object.ID{addF.ID()}) || len(remEmptyOut[0].Parents) != 0 {
		t.Fatalf("RemoveEmpty + RewriteParents = (%v, parents=%v, err=%v), want [addF] with 0 rewritten parents",
			entryCommitIDs(remEmptyOut), len(remEmptyOut) > 0 && len(remEmptyOut[0].Parents) == 0, err)
	}
	if len(remEmptyOut[0].OriginalParents) != 1 || remEmptyOut[0].OriginalParents[0].ID() != emptyMid.ID() {
		t.Fatalf("FullDiff OriginalParents = %v, want [emptyMid]", commitIDs(remEmptyOut[0].OriginalParents))
	}

	// 5. SimplifyByDecoration uses ONLY DecorationIDs (admitting empty DecorationIDs as well).
	decEmptyRoot := makeCommit(t, store, 400, nil, commitOpts{})
	decMid := makeCommit(t, store, 410, []object.Commit{decEmptyRoot}, commitOpts{files: map[string]string{"x": "1"}})
	decUnmarked := makeCommit(t, store, 420, []object.Commit{decMid}, commitOpts{files: map[string]string{"x": "2"}})
	decTip := makeCommit(t, store, 430, []object.Commit{decUnmarked}, commitOpts{files: map[string]string{"x": "3"}})

	decOut, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{decTip},
		Options: revision.WalkOptions{
			Simplification: revision.SimplifyByDecoration,
			DecorationIDs:  []object.ID{decEmptyRoot.ID(), decMid.ID(), decTip.ID()},
			RewriteParents: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Empty decorated root is TREESAME to empty tree and omitted in dense mode; decUnmarked collapses into decMid!
	if !slices.Equal(entryCommitIDs(decOut), []object.ID{decTip.ID(), decMid.ID()}) {
		t.Fatalf("SimplifyByDecoration = %v, want [decTip, decMid]", entryCommitIDs(decOut))
	}
	// Empty DecorationIDs under SimplifyByDecoration is valid and retains non-empty root!
	decNoneOut, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{decTip},
		Options: revision.WalkOptions{
			Simplification: revision.SimplifyByDecoration,
		},
	})
	if err != nil || len(decNoneOut) != 0 {
		t.Fatalf("SimplifyByDecoration(empty DecorationIDs over empty root) = (%v, %v), want empty", entryCommitIDs(decNoneOut), err)
	}

	// 6. Bloom filter guard when rawParents[0] is cut as an absent promised commit:
	// Merge commit bMerge has stored rawParents [promP0, realP1], where bMerge modified "f"
	// relative to realP1 ("v2" vs "v1"), while Bloom(bMerge, "f") recorded false (relative to promP0!).
	// Cutting promP0 shifts realP1 to st.parents[0], which MUST NOT consult promP0's Bloom filter!
	bStore := newMemObjectStore(object.SHA1)
	promP0 := makeCommit(t, bStore, 500, nil, commitOpts{files: map[string]string{"f": "v2"}})
	realP1 := makeCommit(t, bStore, 510, nil, commitOpts{files: map[string]string{"f": "v1"}})
	bMerge := makeCommit(t, bStore, 520, []object.Commit{promP0, realP1}, commitOpts{files: map[string]string{"f": "v2"}})
	bStore.markPromised(promP0.ID(), "origin")

	bAccel := newMockAccelReader(bStore)
	bAccel.bloom[bMerge.ID()] = map[string]bool{"f": false}
	bMergeObj, err := bAccel.Object(ctx, bMerge.ID())
	if err != nil {
		t.Fatal(err)
	}
	bEntries, bRep, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{bMergeObj.(object.Commit)},
		Options: revision.WalkOptions{
			PathSelector: revision.WithBloomPaths(selF, "f"),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(bRep.PromisedCuts) != 1 || !slices.Equal(entryCommitIDs(bEntries), []object.ID{bMerge.ID(), realP1.ID()}) {
		t.Fatalf("cut rawParents[0] Bloom guard = (%v, %+v), want [bMerge, realP1]", entryCommitIDs(bEntries), bRep)
	}
	if bAccel.bloomCommitCalls[bMerge.ID()] != 0 {
		t.Fatalf("Bloom called %d times on bMerge when rawParents[0] was promised-cut, want 0", bAccel.bloomCommitCalls[bMerge.ID()])
	}
	if bAccel.bloomCommitCalls[realP1.ID()] != 1 {
		t.Fatalf("Bloom called %d times on un-overridden root realP1, want 1", bAccel.bloomCommitCalls[realP1.ID()])
	}

	if !revision.SimplifyDefault.Valid() || revision.SimplifyByDecoration.String() != "simplify-by-decoration" || revision.SimplificationMode(99).Valid() {
		t.Fatal("unexpected SimplificationMode Valid/String behavior")
	}
}

func TestFollowSinglePathRenamesCopiesAndMerges(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-revision-walk-follow-inputs",
		"REQ-revision-walk-follow-pair",
		"REQ-revision-walk-follow-merges",
		"REQ-revision-walk-follow-state",
		"REQ-revision-walk-follow-native",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	content := "line 1\nline 2\nline 3\nline 4\nline 5\n"
	c1 := makeCommit(t, store, 100, nil, commitOpts{
		files: map[string]string{"orig.txt": content},
	})
	cUnrelated := makeCommit(t, store, 150, []object.Commit{c1}, commitOpts{
		files: map[string]string{"orig.txt": content, "other.txt": "noise"},
	})
	// Rename orig.txt -> renamed.txt
	cRename := makeCommit(t, store, 200, []object.Commit{cUnrelated}, commitOpts{
		files: map[string]string{"renamed.txt": content, "other.txt": "noise"},
	})
	// Copy renamed.txt -> copied.txt while keeping renamed.txt unchanged!
	cCopy := makeCommit(t, store, 250, []object.Commit{cRename}, commitOpts{
		files: map[string]string{"renamed.txt": content, "copied.txt": content, "other.txt": "noise"},
	})

	followCfg := revision.DefaultFollowOptions("copied.txt")
	entries, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{cCopy},
		Options: revision.WalkOptions{Follow: &followCfg},
	})
	if err != nil {
		t.Fatal(err)
	}
	// cUnrelated is suppressed; cCopy (copied.txt <- renamed.txt), cRename (renamed.txt <- orig.txt), and c1 (orig.txt) are shown!
	if !slices.Equal(entryCommitIDs(entries), []object.ID{cCopy.ID(), cRename.ID(), c1.ID()}) {
		t.Fatalf("Follow sequence = %v, want [cCopy, cRename, c1]", entryCommitIDs(entries))
	}
	if entries[0].FollowedPath != "copied.txt" || entries[0].FollowSourcePath != "renamed.txt" {
		t.Fatalf("cCopy follow paths = (%q -> %q)", entries[0].FollowedPath, entries[0].FollowSourcePath)
	}
	if entries[1].FollowedPath != "renamed.txt" || entries[1].FollowSourcePath != "orig.txt" {
		t.Fatalf("cRename follow paths = (%q -> %q)", entries[1].FollowedPath, entries[1].FollowSourcePath)
	}
	if entries[2].FollowedPath != "orig.txt" {
		t.Fatalf("c1 follow path = %q, want orig.txt", entries[2].FollowedPath)
	}

	// Merge propagation: side branch renamed old_side.txt -> final.txt, mainline had final.txt from start,
	// merge M=(main, side) omits merge output under FollowMergeOmit while propagating remembered paths per parent!
	mBase := makeCommit(t, store, 300, nil, commitOpts{
		files: map[string]string{"old_side.txt": content},
	})
	mMain := makeCommit(t, store, 310, []object.Commit{mBase}, commitOpts{
		files: map[string]string{"old_side.txt": content, "final.txt": content + "main\n"},
	})
	mSide := makeCommit(t, store, 320, []object.Commit{mBase}, commitOpts{
		files: map[string]string{"final.txt": content},
	})
	mMerge := makeCommit(t, store, 330, []object.Commit{mMain, mSide}, commitOpts{
		files: map[string]string{"final.txt": content + "merged\n"},
	})

	mergeFollow := revision.DefaultFollowOptions("final.txt")
	mEntries, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{mMerge},
		Options: revision.WalkOptions{Follow: &mergeFollow},
	})
	if err != nil {
		t.Fatal(err)
	}
	// M omitted (FollowMergeOmit), mSide (final.txt <- old_side.txt), mMain (final.txt <- old_side.txt), mBase (old_side.txt)!
	if !slices.Equal(entryCommitIDs(mEntries), []object.ID{mSide.ID(), mMain.ID(), mBase.ID()}) {
		t.Fatalf("Follow across merge = %v, want [mSide, mMain, mBase]", entryCommitIDs(mEntries))
	}

	// With FollowMergeCombined (-c) and FollowMergeDenseCombined (--cc), merge commits are included
	// in commit-only follow output (even when TREESAME to a parent!) without mutating currentPath.
	mSameMerge := makeCommit(t, store, 340, []object.Commit{mMain, mSide}, commitOpts{
		files: map[string]string{"final.txt": content}, // matches mSide!
	})
	for _, mode := range []revision.FollowMergeMode{revision.FollowMergeCombined, revision.FollowMergeDenseCombined} {
		combFollow := revision.DefaultFollowOptions("final.txt")
		combFollow.MergeMode = mode
		cEntries, _, err := revision.Collect(ctx, revision.WalkDefinition{
			Starts:  []object.Commit{mSameMerge},
			Options: revision.WalkOptions{Follow: &combFollow},
		})
		if err != nil || len(cEntries) == 0 || cEntries[0].Commit.ID() != mSameMerge.ID() {
			t.Fatalf("%s = (%v, %v), want mSameMerge first", mode, entryCommitIDs(cEntries), err)
		}
	}

	// FollowPathProvider magic & path-mismatch checks (unwrapped through WithBloomPaths)
	// and plain-value MinimumScore=0 (-M0%) semantics.
	badMagicSel := revision.WithBloomPaths(stubFollowPathSelector{
		Selector:   literalPathsSelector("final.txt"),
		path:       "final.txt",
		disallowed: true,
	}, "final.txt")
	fValid := revision.DefaultFollowOptions("final.txt")
	if err := revision.ValidateWalkOptions(revision.WalkOptions{PathSelector: badMagicSel, Follow: &fValid}); !errors.Is(err, revision.ErrInvalidWalkOptions) {
		t.Fatalf("FollowPathProvider disallowedMagic = %v, want ErrInvalidWalkOptions", err)
	}
	mismatchSel := stubFollowPathSelector{
		Selector: literalPathsSelector("other.txt"),
		path:     "other.txt",
	}
	if err := revision.ValidateWalkOptions(revision.WalkOptions{PathSelector: mismatchSel, Follow: &fValid}); !errors.Is(err, revision.ErrInvalidWalkOptions) {
		t.Fatalf("FollowPathProvider mismatched path = %v, want ErrInvalidWalkOptions", err)
	}

	// Plain scalar MinimumScore: 0 (-M0%) pairs completely dissimilar content on rename!
	cDissim1 := makeCommit(t, store, 400, nil, commitOpts{files: map[string]string{"before.txt": "aaaa\n"}})
	cDissim2 := makeCommit(t, store, 410, []object.Commit{cDissim1}, commitOpts{files: map[string]string{"after.txt": "zzzzzzzzzzzzzzzz\n"}})
	zeroScoreFollow := revision.FollowOptions{
		Path:         "after.txt",
		ShowRootDiff: true,
		MinimumScore: 0, // -M0%
		RenameLimit:  0, // unlimited
	}
	dissimEntries, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{cDissim2},
		Options: revision.WalkOptions{Follow: &zeroScoreFollow},
	})
	if err != nil || !slices.Equal(entryCommitIDs(dissimEntries), []object.ID{cDissim2.ID(), cDissim1.ID()}) {
		t.Fatalf("MinimumScore=0 (-M0%%) follow = (%v, %v), want [cDissim2, cDissim1]", entryCommitIDs(dissimEntries), err)
	}
	if !revision.FollowMergeOmit.Valid() || revision.FollowMergeDenseCombined.String() != "dense-combined" || revision.FollowMergeMode(99).Valid() {
		t.Fatal("unexpected FollowMergeMode Valid/String behavior")
	}
}
