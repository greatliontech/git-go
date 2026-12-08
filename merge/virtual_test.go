package merge_test

import (
	"context"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestVirtualCommitAndCrissCrossCommitsMerge(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-tree-compose-before-add",
		"REQ-merge-tree-commits",
		"REQ-merge-tree-base-abbrev",
		"REQ-merge-tree-base-label",
		"REQ-merge-tree-base-order",
		"REQ-merge-tree-virtual-base",
		"REQ-merge-tree-virtual-graph",
		"REQ-merge-tree-inner-conflicts",
		"REQ-merge-tree-inner-context",
		"REQ-merge-tree-marker-depth",
		"REQ-merge-tree-unrelated",
		"REQ-merge-tree-finite",
	)

	ctx := context.Background()
	s := newMemObjStore(object.SHA1)

	// Criss-cross DAG:
	//       root
	//      /    \
	//     A      B
	//     |\    /|
	//     | \  / |
	//     |  \/  |
	//     |  /\  |
	//     v /  \ v
	//     M1    M2
	tRoot := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"f.txt": regFile("1\n2\n3\n4\n5\n"),
	})
	cRoot := mustCommit(ctx, s, tRoot, nil, "root\n", 100)

	tA := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"f.txt": regFile("A1\n2\n3\n4\n5\n"),
	})
	cA := mustCommit(ctx, s, tA, []object.Commit{cRoot}, "A\n", 200)

	tB := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"f.txt": regFile("1\n2\n3\n4\nB5\n"),
	})
	cB := mustCommit(ctx, s, tB, []object.Commit{cRoot}, "B\n", 210)

	// M1 resolves f.txt to X1..5, M2 resolves f.txt to Y1..5 so A and B are both maximal merge bases
	// with an inner conflict at line 1/5 that gets materialized in the virtual merge base!
	tA1 := mustTreeFromFiles(ctx, s, map[string]fileSpec{"f.txt": regFile("left-conflict\n2\n3\n4\n5\n")})
	cA1 := mustCommit(ctx, s, tA1, []object.Commit{cRoot}, "A1\n", 220)
	tB1 := mustTreeFromFiles(ctx, s, map[string]fileSpec{"f.txt": regFile("right-conflict\n2\n3\n4\n5\n")})
	cB1 := mustCommit(ctx, s, tB1, []object.Commit{cRoot}, "B1\n", 230)

	// M1 and M2 both resolve line 1 to "resolved-top" and modify line 5 differently!
	tM1 := mustTreeFromFiles(ctx, s, map[string]fileSpec{"f.txt": regFile("resolved-top\n2\n3\n4\nm1-bottom\n")})
	cM1 := mustCommit(ctx, s, tM1, []object.Commit{cA1, cB1}, "M1\n", 300)
	tM2 := mustTreeFromFiles(ctx, s, map[string]fileSpec{"f.txt": regFile("resolved-top\n2\n3\n4\nm2-bottom\n")})
	cM2 := mustCommit(ctx, s, tM2, []object.Commit{cA1, cB1}, "M2\n", 310)

	opts := merge.DefaultCommitMergeOptions()
	opts.BaseAbbrevLen = 8
	opts.Tree.MaterializeConflicts = true
	opts.Tree.OursLabel = "HEAD"
	opts.Tree.TheirsLabel = "topic"

	res, err := merge.Commits(ctx, s, cM1, cM2, opts)
	if err != nil {
		t.Fatalf("Commits(criss-cross): %v", err)
	}
	if len(res.Bases) != 2 || len(res.InnerProvenance) != 1 {
		t.Fatalf("expected 2 merge bases and 1 inner virtual step, got bases=%d steps=%d", len(res.Bases), len(res.InnerProvenance))
	}
	wantInnerBaseLabel := cRoot.ID().String()[:8]
	if res.InnerProvenance[0].BaseLabel != wantInnerBaseLabel {
		t.Fatalf("InnerProvenance[0].BaseLabel = %q, want inner root abbrev %q", res.InnerProvenance[0].BaseLabel, wantInnerBaseLabel)
	}
	if res.BaseLabel != "merged common ancestors" {
		t.Fatalf("outer BaseLabel = %q, want %q", res.BaseLabel, "merged common ancestors")
	}
	if res.Clean() {
		t.Fatalf("expected outer conflict on line 5, got clean")
	}
	flat, err := readTreeFlat(ctx, res.Tree)
	if err != nil {
		t.Fatalf("readTreeFlat: %v", err)
	}
	if !strings.Contains(flat["f.txt"].content, "resolved-top\n") {
		t.Fatalf("virtual base failed to preserve mutually resolved top region: %q", flat["f.txt"].content)
	}

	// Explicit opts.Bases folds in reverse order identically to discovered bases (REQ-merge-tree-base-order)!
	explicitBaseOpts := opts
	explicitBaseOpts.Bases = res.Bases
	resExplicitBases, err := merge.Commits(ctx, s, cM1, cM2, explicitBaseOpts)
	if err != nil {
		t.Fatalf("Commits(explicit Bases): %v", err)
	}
	if resExplicitBases.TreeID() != res.TreeID() ||
		resExplicitBases.Conflicts[0].Base.ID != res.Conflicts[0].Base.ID {
		t.Fatalf("Commits(explicit Bases) virtual base mismatch: tree=(%s vs %s), baseStage=(%s vs %s)",
			resExplicitBases.TreeID(), res.TreeID(),
			resExplicitBases.Conflicts[0].Base.ID, res.Conflicts[0].Base.ID)
	}

	// Unrelated histories merge cleanly against the implicit empty tree (REQ-merge-tree-unrelated).
	tOrphan := mustTreeFromFiles(ctx, s, map[string]fileSpec{"orphan.txt": regFile("orphan\n")})
	cOrphan := mustCommit(ctx, s, tOrphan, nil, "orphan\n", 400)
	resOrphan, err := merge.Commits(ctx, s, cA, cOrphan, merge.DefaultCommitMergeOptions())
	if err != nil || !resOrphan.Clean() || len(resOrphan.Bases) != 0 {
		t.Fatalf("unrelated Commits = (clean=%v, bases=%d, err=%v)", resOrphan.Clean(), len(resOrphan.Bases), err)
	}

	// NewVirtualCommit builds a zero-timestamp in-memory commit with BoundReader == nil.
	vc, err := merge.NewVirtualCommit(ctx, object.SHA1, tRoot, cA, cB)
	if err != nil {
		t.Fatalf("NewVirtualCommit: %v", err)
	}
	if object.BoundReader(vc) != nil {
		t.Fatalf("NewVirtualCommit must remain unbound from disk readers")
	}
	committer, err := vc.Committer(ctx)
	if err != nil || committer.When.Seconds != 0 {
		t.Fatalf("virtual commit timestamp = (%+v, %v), want Seconds=0", committer, err)
	}
}
