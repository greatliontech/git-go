package revision_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/revision"
	"pgregory.net/rapid"
)

type wildcardTestSelector struct {
	diff.Selector
}

func (wildcardTestSelector) MaxDepthAnchors() (bool, []string) {
	return true, nil
}

func TestLastModifiedInputValidationAndCancel(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	id1 := mustHexID(t, object.SHA1, 0x10)
	id256 := mustHexID(t, object.SHA256, 0x20)
	c1 := &topologyOnlyCommit{id: id1, failErr: errors.New("must not read commit ahead of validation/cancel")}
	c256 := &topologyOnlyCommit{id: id256}

	// 1. Option validation precedes commit & cancel checks.
	for _, badOpts := range []revision.LastModifiedOptions{
		{Recursive: true, MaxDepth: 1},
		{MaxDepth: -1},
		{MaxCount: opt.Of(-1)},
	} {
		if _, _, err := revision.LastModified(canceledCtx, revision.LastModifiedRequest{
			Start:   nil,
			Options: badOpts,
		}); !errors.Is(err, revision.ErrInvalidWalkOptions) {
			t.Fatalf("bad options %+v = %v, want ErrInvalidWalkOptions", badOpts, err)
		}
	}

	// Wildcard selector with bounded MaxDepth (default 0) fails via difftree.ValidateOptions ahead of commit/cancel.
	if _, _, err := revision.LastModified(canceledCtx, revision.LastModifiedRequest{
		Start: nil,
		Options: revision.LastModifiedOptions{
			Selector: wildcardTestSelector{Selector: literalPathsSelector("a")},
		},
	}); !errors.Is(err, diff.ErrInvalidComparisonOptions) {
		t.Fatalf("wildcard + depth 0 = %v, want ErrInvalidComparisonOptions", err)
	}

	// 2. Nil / cross-format commits fail ahead of cancel.
	if _, _, err := revision.LastModified(canceledCtx, revision.LastModifiedRequest{Start: nil}); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("nil Start = %v, want ErrInvalidLookupArgument", err)
	}
	if _, _, err := revision.LastModified(canceledCtx, revision.LastModifiedRequest{
		Start:    c1,
		Excludes: []object.Commit{c256},
	}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("SHA1/SHA256 mismatch = %v, want ErrFormatMismatch", err)
	}

	// 3. Valid inputs on canceled context fail with context.Canceled before commit reads.
	if _, _, err := revision.LastModified(canceledCtx, revision.LastModifiedRequest{Start: c1}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled LastModified = %v, want context.Canceled", err)
	}
}

func TestLastModifiedShapesBoundariesMergesAndAccelerators(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	// Linear nested-directory history:
	// c1: file
	// c2: file, a/file
	// c3: file, a/file, a/b/file
	c1 := makeCommit(t, store, 100, nil, commitOpts{
		files: map[string]string{"file": "1"},
	})
	c2 := makeCommit(t, store, 200, []object.Commit{c1}, commitOpts{
		files: map[string]string{"file": "1", "a/file": "2"},
	})
	c3 := makeCommit(t, store, 300, []object.Commit{c2}, commitOpts{
		files: map[string]string{"file": "1", "a/file": "2", "a/b/file": "3"},
	})

	formatGot := func(entries []revision.LastModifiedEntry, names map[object.ID]string) []string {
		out := make([]string, len(entries))
		for i, e := range entries {
			prefix := ""
			if e.Boundary {
				prefix = "^"
			}
			out[i] = fmt.Sprintf("%s%s %s", prefix, names[e.CommitID], e.Path)
		}
		return out
	}
	names := map[object.ID]string{c1.ID(): "1", c2.ID(): "2", c3.ID(): "3"}

	// 1. Default depth 0 (non-recursive): [3 a, 1 file].
	got0, _, err := revision.LastModified(ctx, revision.LastModifiedRequest{
		Start:   c3,
		Options: revision.DefaultLastModifiedOptions(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(formatGot(got0, names), []string{"3 a", "1 file"}) {
		t.Fatalf("default depth 0 = %v, want [3 a, 1 file]", formatGot(got0, names))
	}

	// 2. Unbounded recursive descent: [3 a/b/file, 2 a/file, 1 file].
	gotR, _, err := revision.LastModified(ctx, revision.LastModifiedRequest{
		Start:   c3,
		Options: revision.LastModifiedOptions{Recursive: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(formatGot(gotR, names), []string{"3 a/b/file", "2 a/file", "1 file"}) {
		t.Fatalf("recursive = %v", formatGot(gotR, names))
	}

	// 3. Recursive + IncludeTrees: canonical path order within c3 ("a", "a/b", "a/b/file")!
	gotRT, _, err := revision.LastModified(ctx, revision.LastModifiedRequest{
		Start:   c3,
		Options: revision.LastModifiedOptions{Recursive: true, IncludeTrees: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(formatGot(gotRT, names), []string{"3 a", "3 a/b", "3 a/b/file", "2 a/file", "1 file"}) {
		t.Fatalf("recursive + IncludeTrees = %v", formatGot(gotRT, names))
	}

	// 4. MaxDepth = 1: [3 a/b, 2 a/file, 1 file].
	gotD1, _, err := revision.LastModified(ctx, revision.LastModifiedRequest{
		Start:   c3,
		Options: revision.LastModifiedOptions{MaxDepth: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(formatGot(gotD1, names), []string{"3 a/b", "2 a/file", "1 file"}) {
		t.Fatalf("MaxDepth=1 = %v", formatGot(gotD1, names))
	}

	// 5. MaxCount = 1: [3 a, ^2 file]; MaxCount = 0: [^3 a, ^3 file].
	gotN1, _, err := revision.LastModified(ctx, revision.LastModifiedRequest{
		Start:   c3,
		Options: revision.LastModifiedOptions{MaxCount: opt.Of(1)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(formatGot(gotN1, names), []string{"3 a", "^2 file"}) {
		t.Fatalf("MaxCount=1 = %v, want [3 a, ^2 file]", formatGot(gotN1, names))
	}
	gotN0, _, err := revision.LastModified(ctx, revision.LastModifiedRequest{
		Start:   c3,
		Options: revision.LastModifiedOptions{MaxCount: opt.Of(0)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(formatGot(gotN0, names), []string{"^3 a", "^3 file"}) {
		t.Fatalf("MaxCount=0 = %v, want [^3 a, ^3 file]", formatGot(gotN0, names))
	}

	// 6. Excludes = [c1] (c1..c3): [3 a, ^1 file]; Start in Excludes (c3 ^c3): [].
	gotExc, _, err := revision.LastModified(ctx, revision.LastModifiedRequest{
		Start:    c3,
		Excludes: []object.Commit{c1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(formatGot(gotExc, names), []string{"3 a", "^1 file"}) {
		t.Fatalf("c1..c3 = %v, want [3 a, ^1 file]", formatGot(gotExc, names))
	}
	gotSelfExc, _, err := revision.LastModified(ctx, revision.LastModifiedRequest{
		Start:    c3,
		Excludes: []object.Commit{c3},
	})
	if err != nil || len(gotSelfExc) != 0 {
		t.Fatalf("c3 ^c3 = (%+v, %v), want empty", gotSelfExc, err)
	}

	// 7. Merge scenarios:
	// (a) Both parents independently introduce identical content for "dup" (cherry-pick merge):
	//     MUST pass "dup" to FIRST parent in stored parent order (pLeft, NOT pRight, even if pRight has newer committer timestamp!).
	mStore := newMemObjectStore(object.SHA1)
	mBase := makeCommit(t, mStore, 100, nil, commitOpts{files: map[string]string{"base": "b"}})
	pLeft := makeCommit(t, mStore, 200, []object.Commit{mBase}, commitOpts{
		files: map[string]string{"base": "b", "dup": "same", "left": "L"},
	})
	pRight := makeCommit(t, mStore, 300, []object.Commit{mBase}, commitOpts{
		files: map[string]string{"base": "b", "dup": "same", "right": "R"},
	})
	mCherry := makeCommit(t, mStore, 400, []object.Commit{pLeft, pRight}, commitOpts{
		files: map[string]string{"base": "b", "dup": "same", "left": "L", "right": "R"},
	})
	mNames := map[object.ID]string{mBase.ID(): "base", pLeft.ID(): "left", pRight.ID(): "right", mCherry.ID(): "merge"}
	gotCherry, _, err := revision.LastModified(ctx, revision.LastModifiedRequest{Start: mCherry})
	if err != nil {
		t.Fatal(err)
	}
	// pRight (t=300) pops before pLeft (t=200), attributing "right", while "dup" & "left" were passed to pLeft (parent 0) and "base" to mBase!
	if !slices.Equal(formatGot(gotCherry, mNames), []string{"right right", "left dup", "left left", "base base"}) {
		t.Fatalf("cherry-pick merge first-TREESAME-parent = %v", formatGot(gotCherry, mNames))
	}

	// (b) Merge undoing changes (A -> B -> C -> D merged with side branch holding B, resolving to B -> attributes to b2!).
	uStore := newMemObjectStore(object.SHA1)
	b1 := makeCommit(t, uStore, 100, nil, commitOpts{files: map[string]string{"file": "A"}})
	b2 := makeCommit(t, uStore, 200, []object.Commit{b1}, commitOpts{files: map[string]string{"file": "B"}})
	b3 := makeCommit(t, uStore, 300, []object.Commit{b2}, commitOpts{files: map[string]string{"file": "C"}})
	b4 := makeCommit(t, uStore, 400, []object.Commit{b3}, commitOpts{files: map[string]string{"file": "D"}})
	b5 := makeCommit(t, uStore, 500, []object.Commit{b2}, commitOpts{files: map[string]string{"file": "B", "file2": "2"}})
	bMerge := makeCommit(t, uStore, 600, []object.Commit{b4, b5}, commitOpts{files: map[string]string{"file": "B", "file2": "2"}})
	uNames := map[object.ID]string{b1.ID(): "b1", b2.ID(): "b2", b3.ID(): "b3", b4.ID(): "b4", b5.ID(): "b5", bMerge.ID(): "merge"}
	gotUndo, _, err := revision.LastModified(ctx, revision.LastModifiedRequest{Start: bMerge})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(formatGot(gotUndo, uNames), []string{"b5 file2", "b2 file"}) {
		t.Fatalf("merge undoes changes = %v, want [b5 file2, b2 file]", formatGot(gotUndo, uNames))
	}

	// 8. GraphAccelerator: topological generations + MayContainChangedPath queried ONLY on parentIdx == 0!
	accel := newMockAccelReader(uStore)
	accel.generations[b1.ID()] = 1
	accel.generations[b2.ID()] = 2
	accel.generations[b3.ID()] = 3
	accel.generations[b4.ID()] = 4
	accel.generations[b5.ID()] = 3
	accel.generations[bMerge.ID()] = 5
	// At b5 -> b2 (parentIdx == 0), "file" was NOT changed while "file2" WAS changed.
	accel.bloom[b5.ID()] = map[string]bool{"file": false, "file2": true}
	accel.bloom[bMerge.ID()] = map[string]bool{"file": true, "file2": true}
	accel.bloom[b2.ID()] = map[string]bool{"file": true}

	gotAccel, _, err := revision.LastModified(ctx, revision.LastModifiedRequest{
		Start: object.BindReader(bMerge, accel).(object.Commit),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(formatGot(gotAccel, uNames), []string{"b5 file2", "b2 file"}) {
		t.Fatalf("accelerated LastModified = %v", formatGot(gotAccel, uNames))
	}
	if accel.genCalls == 0 || accel.bloomCalls == 0 {
		t.Fatalf("GraphAccelerator was not consulted: genCalls=%d, bloomCalls=%d", accel.genCalls, accel.bloomCalls)
	}

	// Active replace.Source disables GraphAccelerator generation/Bloom shortcuts safely.
	repMap, err := replace.NewMap(object.SHA1, replace.Entry{
		OriginalID: mustHexID(t, object.SHA1, 0xaa),
		TargetID:   mustHexID(t, object.SHA1, 0xab),
	})
	if err != nil {
		t.Fatal(err)
	}
	repWrap := replace.MustNewReader(accel, repMap)
	prevBloom := accel.bloomCalls
	gotRep, _, err := revision.LastModified(ctx, revision.LastModifiedRequest{
		Start: object.BindReader(bMerge, repWrap).(object.Commit),
	})
	if err != nil || !slices.Equal(formatGot(gotRep, uNames), []string{"b5 file2", "b2 file"}) {
		t.Fatalf("LastModified under replace.Source = (%v, %v)", formatGot(gotRep, uNames), err)
	}
	if accel.bloomCalls != prevBloom {
		t.Fatalf("Bloom accelerator must be disabled when replace.Source has active replacements")
	}

	// 9. Shallow boundary & promised parent cut:
	shWrap := shallow.WithBoundaries(store, []object.ID{c2.ID()})
	gotSh, shRep, err := revision.LastModified(ctx, revision.LastModifiedRequest{
		Start:   object.BindReader(c3, shWrap).(object.Commit),
		Options: revision.LastModifiedOptions{Recursive: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !shRep.Shallow || !slices.Equal(formatGot(gotSh, names), []string{"3 a/b/file", "2 a/file", "2 file"}) {
		t.Fatalf("shallow LastModified = (%v, Shallow=%v)", formatGot(gotSh, names), shRep.Shallow)
	}

	// Cycle via parent overrides terminates with *GraphCycleError!
	cycWrap := shallow.WithParentOverrides(store, map[object.ID][]object.ID{
		c1.ID(): {c3.ID()},
	})
	if _, _, err := revision.LastModified(ctx, revision.LastModifiedRequest{
		Start: object.BindReader(c3, cycWrap).(object.Commit),
	}); !errors.Is(err, revision.ErrGraphCycle) {
		t.Fatalf("cyclic LastModified = %v, want ErrGraphCycle", err)
	}

	// 10. GraphAccelerator generation notQueue ordering on lower-generation excluded merge parent!
	// 6-commit DAG:
	//   A@gen1 ("f":"v0") <- E2@gen2 <- E3@gen3 <- Ex@gen4 (excluded tip)
	//   R5@gen5 ("f":"different")
	//   Start@gen6 merges [R5@gen5, A@gen1] with {"f":"v0"}.
	// When Start@gen6 pops, notQueue pops Ex@gen4 (< 6) and stops at E3@gen3, and Start
	// passes nothing to R5@gen5 (only enqueueing A@gen1). When A@gen1 pops next, notQueue
	// MUST advance multiple generations (E3@gen3 -> E2@gen2 -> A@gen1) BEFORE excludedSeen[A]
	// is tested, marking A as Boundary=true ("^A f")!
	gStore := newMemObjectStore(object.SHA1)
	gA := makeCommit(t, gStore, 100, nil, commitOpts{files: map[string]string{"f": "v0"}})
	gE2 := makeCommit(t, gStore, 200, []object.Commit{gA}, commitOpts{files: map[string]string{"f": "v0", "e": "2"}})
	gE3 := makeCommit(t, gStore, 300, []object.Commit{gE2}, commitOpts{files: map[string]string{"f": "v0", "e": "3"}})
	gEx := makeCommit(t, gStore, 400, []object.Commit{gE3}, commitOpts{files: map[string]string{"f": "v0", "e": "4"}})
	gR5 := makeCommit(t, gStore, 500, nil, commitOpts{files: map[string]string{"f": "different"}})
	gStart := makeCommit(t, gStore, 600, []object.Commit{gR5, gA}, commitOpts{files: map[string]string{"f": "v0"}})

	gAccel := newMockAccelReader(gStore)
	gAccel.generations[gA.ID()] = 1
	gAccel.generations[gE2.ID()] = 2
	gAccel.generations[gE3.ID()] = 3
	gAccel.generations[gEx.ID()] = 4
	gAccel.generations[gR5.ID()] = 5
	gAccel.generations[gStart.ID()] = 6

	gNames := map[object.ID]string{
		gA.ID():     "A",
		gE2.ID():    "E2",
		gE3.ID():    "E3",
		gEx.ID():    "Ex",
		gR5.ID():    "R5",
		gStart.ID(): "Start",
	}
	gotGenBoundary, _, err := revision.LastModified(ctx, revision.LastModifiedRequest{
		Start:    object.BindReader(gStart, gAccel).(object.Commit),
		Excludes: []object.Commit{object.BindReader(gEx, gAccel).(object.Commit)},
	})
	if err != nil {
		t.Fatalf("6-commit GraphAccelerator boundary LastModified: %v", err)
	}
	if !slices.Equal(formatGot(gotGenBoundary, gNames), []string{"^A f"}) {
		t.Fatalf("6-commit GraphAccelerator boundary = %v, want [^A f]", formatGot(gotGenBoundary, gNames))
	}
}

func TestLastModifiedFirstTreesameParentChainRapid(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	paths := []string{"a/x", "a/y", "b/z", "top"}
	vals := []string{"v0", "v1", "v2"}

	rapid.Check(t, func(rt *rapid.T) {
		store := newMemObjectStore(object.SHA1)
		nCommits := rapid.IntRange(1, 7).Draw(rt, "nCommits")
		commits := make([]object.Commit, nCommits)
		commitFiles := make([]map[string]string, nCommits)

		for i := range nCommits {
			var parents []object.Commit
			if i > 0 {
				p1 := rapid.IntRange(0, i-1).Draw(rt, fmt.Sprintf("p1_%d", i))
				parents = append(parents, commits[p1])
				if i > 1 && rapid.Bool().Draw(rt, fmt.Sprintf("merge_%d", i)) {
					p2 := rapid.IntRange(0, i-1).Draw(rt, fmt.Sprintf("p2_%d", i))
					if p2 != p1 && commits[p2].ID() != commits[p1].ID() {
						parents = append(parents, commits[p2])
					}
				}
			}
			files := make(map[string]string)
			for _, p := range paths {
				if rapid.Bool().Draw(rt, fmt.Sprintf("has_%d_%s", i, p)) {
					files[p] = vals[rapid.IntRange(0, len(vals)-1).Draw(rt, fmt.Sprintf("val_%d_%s", i, p))]
				}
			}
			// Deliberately draw arbitrary (including non-monotonic / skewed!) committer timestamps!
			sec := rapid.Int64Range(10, 500).Draw(rt, fmt.Sprintf("sec_%d", i))
			commits[i] = makeCommit(t, store, sec, parents, commitOpts{
				message: fmt.Sprintf("c%d\n", i),
				files:   files,
			})
			commitFiles[i] = files
		}

		idxByID := make(map[object.ID]int, nCommits)
		for i, c := range commits {
			idxByID[c.ID()] = i
		}

		startIdx := nCommits - 1
		start := commits[startIdx]

		got, _, err := revision.LastModified(ctx, revision.LastModifiedRequest{
			Start:   start,
			Options: revision.LastModifiedOptions{Recursive: true},
		})
		if err != nil {
			rt.Fatalf("LastModified: %v", err)
		}

		// Compute independent ground-truth attribution for each file present in Start
		// by walking the unique first-TREESAME-parent chain!
		wantByPath := make(map[string]object.ID)
		for p, targetContent := range commitFiles[startIdx] {
			cur := start
			for {
				ps, pErr := cur.Parents(ctx)
				if pErr != nil {
					rt.Fatal(pErr)
				}
				var nextParent object.Commit
				for _, par := range ps {
					pIdx := idxByID[par.ID()]
					if v, ok := commitFiles[pIdx][p]; ok && v == targetContent {
						nextParent = par
						break
					}
				}
				if nextParent == nil {
					break
				}
				cur = nextParent
			}
			wantByPath[p] = cur.ID()
		}

		if len(got) != len(wantByPath) {
			rt.Fatalf("got %d entries, want %d", len(got), len(wantByPath))
		}
		seenPaths := make(map[string]bool, len(got))
		for i, e := range got {
			if e.Boundary {
				rt.Fatalf("unexpected Boundary=true without Excludes or MaxCount: %+v", e)
			}
			if seenPaths[e.Path] {
				rt.Fatalf("duplicate path %q in LastModified output", e.Path)
			}
			seenPaths[e.Path] = true
			if wantID, ok := wantByPath[e.Path]; !ok || e.CommitID != wantID {
				rt.Fatalf("path %q attributed to %s, want %s", e.Path, e.CommitID, wantID)
			}
			if i > 0 && got[i-1].CommitID == e.CommitID && strings.Compare(got[i-1].Path, e.Path) >= 0 {
				rt.Fatalf("non-canonical path order within commit %s: %q before %q", e.CommitID, got[i-1].Path, e.Path)
			}
		}
	})
}
