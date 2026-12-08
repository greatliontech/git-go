package merge_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"pgregory.net/rapid"
)

func TestApplyAMPatchToTreeDirectThreeWayAndAlreadyApplied(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newMemObjStore(object.SHA1)

	baseTree := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"f.txt": regFile("line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8\n"),
	})
	baseEnt, err := baseTree.Entry(ctx, "f.txt")
	if err != nil {
		t.Fatal(err)
	}

	// Ours renamed f.txt -> moved.txt and edited line1 -> line1-ours!
	oursTree := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"moved.txt": regFile("line1-ours\nline2\nline3\nline4\nline5\nline6\nline7\nline8\n"),
	})

	// Patch edits line8 -> line8-theirs against baseTree's f.txt (with abbreviated index header).
	patchedTree := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"f.txt": regFile("line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8-theirs\n"),
	})
	patchedEnt, err := patchedTree.Entry(ctx, "f.txt")
	if err != nil {
		t.Fatal(err)
	}

	patchWire := []byte(fmt.Sprintf(
		"diff --git a/f.txt b/f.txt\nindex %s..%s 100644\n--- a/f.txt\n+++ b/f.txt\n@@ -6,3 +6,3 @@\n line6\n line7\n-line8\n+line8-theirs\n",
		baseEnt.TargetID().String()[:7],
		patchedEnt.TargetID().String()[:7],
	))
	parsed, err := patch.Parse(ctx, patchWire, patch.DefaultParseOptions())
	if err != nil {
		t.Fatal(err)
	}

	// 1. Without 3-way enabled, applying against renamed oursTree fails with ErrPatchNotApplicable.
	no3Opts := patch.DefaultApplyOptions()
	if _, err := merge.ApplyAMPatchToTree(ctx, s, object.SHA1, oursTree, parsed, no3Opts, merge.DefaultAMTreeOptions(), "test"); !errors.Is(err, patch.ErrPatchNotApplicable) {
		t.Fatalf("ApplyAMPatchToTree(no 3way) = %v, want ErrPatchNotApplicable", err)
	}

	// 2. With 3-way enabled, reconstructed fake-ancestor merge follows rename into moved.txt cleanly without mutating s!
	writesBefore := s.writes()
	threeOpts := patch.DefaultApplyOptions()
	threeOpts.ThreeWay.Policy = patch.ThreeWayFallbackAfterFailure
	res3, err := merge.ApplyAMPatchToTree(ctx, s, object.SHA1, oursTree, parsed, threeOpts, merge.DefaultAMTreeOptions(), "test")
	if err != nil || !res3.Clean || !res3.ThreeWayUsed || res3.AlreadyApplied {
		t.Fatalf("ApplyAMPatchToTree(3way rename) = (%+v, %v)", res3, err)
	}
	if s.writes() != writesBefore {
		t.Fatalf("ApplyAMPatchToTree mutated store in memory (%d -> %d)", writesBefore, s.writes())
	}
	movedEnt, err := res3.Tree.Entry(ctx, "moved.txt")
	if err != nil {
		t.Fatalf("expected moved.txt in merged tree: %v", err)
	}
	movedObj, err := res3.Reader.Object(ctx, movedEnt.TargetID())
	if err != nil {
		t.Fatal(err)
	}
	movedBytes, err := object.ReadAll(ctx, movedObj)
	if err != nil || string(movedBytes) != "line1-ours\nline2\nline3\nline4\nline5\nline6\nline7\nline8-theirs\n" {
		t.Fatalf("moved.txt content = (%q, %v)", movedBytes, err)
	}

	// 3. Re-applying the same patch onto res3.Tree via 3-way reports AlreadyApplied == true!
	resDup, err := merge.ApplyAMPatchToTree(ctx, res3.Reader, object.SHA1, res3.Tree, parsed, threeOpts, merge.DefaultAMTreeOptions(), "test")
	if err != nil || !resDup.Clean || !resDup.AlreadyApplied || !resDup.ThreeWayUsed {
		t.Fatalf("ApplyAMPatchToTree(already applied) = (%+v, %v)", resDup, err)
	}

	// 4. Conflicting 3-way merge returns Clean == false with structured MergeResult conflicts and BaseTree!
	conflictOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"f.txt": regFile("line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8-conflict\n"),
	})
	resConf, err := merge.ApplyAMPatchToTree(ctx, s, object.SHA1, conflictOurs, parsed, threeOpts, merge.DefaultAMTreeOptions(), "test")
	if err != nil || resConf.Clean || resConf.MergeResult == nil || len(resConf.MergeResult.Conflicts) != 1 || resConf.BaseTree == nil {
		t.Fatalf("ApplyAMPatchToTree(conflict) = (%+v, %v)", resConf, err)
	}

	// 5. Explicit TreeOptions{DetectRenames: false} is honored literally without being overwritten by DefaultAMTreeOptions!
	noRenameMerge := merge.TreeOptions{DetectRenames: false}
	resNoRename, err := merge.ApplyAMPatchToTree(ctx, s, object.SHA1, oursTree, parsed, threeOpts, noRenameMerge, "test")
	if err != nil || resNoRename.Clean {
		t.Fatalf("ApplyAMPatchToTree(DetectRenames=false on renamed target) = (%+v, %v), want modify/delete conflict", resNoRename, err)
	}
}

func TestPropertyApplyAMPatchToTreeRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		s := newMemObjStore(object.SHA1)
		line1 := rapid.StringMatching(`[a-z]{1,6}`).Draw(rt, "line1")
		line2Old := rapid.StringMatching(`[a-z]{1,6}`).Draw(rt, "line2Old")
		line2New := rapid.StringMatching(`[a-z]{1,6}`).Draw(rt, "line2New")
		if line2Old == line2New {
			return
		}
		before := line1 + "\n" + line2Old + "\n"
		after := line1 + "\n" + line2New + "\n"
		tBefore := mustTreeFromFiles(ctx, s, map[string]fileSpec{"p.txt": regFile(before)})
		tAfter := mustTreeFromFiles(ctx, s, map[string]fileSpec{"p.txt": regFile(after)})
		eBefore, _ := tBefore.Entry(ctx, "p.txt")
		eAfter, _ := tAfter.Entry(ctx, "p.txt")

		wire := []byte(strings.Join([]string{
			"diff --git a/p.txt b/p.txt",
			fmt.Sprintf("index %s..%s 100644", eBefore.TargetID().String()[:7], eAfter.TargetID().String()[:7]),
			"--- a/p.txt",
			"+++ b/p.txt",
			"@@ -1,2 +1,2 @@",
			" " + line1,
			"-" + line2Old,
			"+" + line2New,
			"",
		}, "\n"))
		parsed, err := patch.Parse(ctx, wire, patch.DefaultParseOptions())
		if err != nil {
			rt.Fatal(err)
		}

		res, err := merge.ApplyAMPatchToTree(ctx, s, object.SHA1, tBefore, parsed, patch.DefaultApplyOptions(), merge.DefaultAMTreeOptions(), "prop")
		if err != nil || !res.Clean || res.Tree.ID() != tAfter.ID() {
			rt.Fatalf("direct ApplyAMPatchToTree = (%+v, %v), want tree %s (ids %s..%s)", res, err, tAfter.ID(), eBefore.TargetID(), eAfter.TargetID())
		}

		threeOpts := patch.DefaultApplyOptions()
		threeOpts.ThreeWay.Policy = patch.ThreeWayFallbackAfterFailure
		dup, err := merge.ApplyAMPatchToTree(ctx, s, object.SHA1, tAfter, parsed, threeOpts, merge.DefaultAMTreeOptions(), "prop")
		if err != nil || !dup.Clean || !dup.AlreadyApplied {
			rt.Fatalf("already-applied ApplyAMPatchToTree = (%+v, %v), want AlreadyApplied", dup, err)
		}
	})
}
