package merge_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestSubtreeExplicitPrefixAndAutoShiftDepthTwo(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-tree-subtree",
		"REQ-merge-tree-strategies",
	)

	ctx := context.Background()
	s := newMemObjStore(object.SHA1)

	// Subproject history (rooted at "") merged into superproject under "vendor/lib".
	subBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"a.go": regFile("package lib\nconst V = 1\n"),
		"b.go": regFile("package lib\nfunc B() {}\n"),
	})
	subTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"a.go": regFile("package lib\nconst V = 2\n"),
		"b.go": regFile("package lib\nfunc B() {}\n"),
		"c.go": regFile("package lib\nfunc C() {}\n"),
	})
	superOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"README.md":       regFile("# Superproject\n"),
		"vendor/lib/a.go": regFile("package lib\nconst V = 1\n"),
		"vendor/lib/b.go": regFile("package lib\nfunc B() {}\n// local doc\n"),
	})

	// 1. Explicit SubtreePrefix = "vendor/lib".
	opts := merge.DefaultTreeOptions()
	opts.SubtreePrefix = "vendor/lib"
	resExplicit, err := merge.Trees(ctx, s, subBase, superOurs, subTheirs, opts)
	if err != nil {
		t.Fatalf("Trees(SubtreePrefix=vendor/lib): %v", err)
	}
	if !resExplicit.Clean() {
		t.Fatalf("expected clean subtree merge, got conflicts %+v", resExplicit.Conflicts)
	}
	flatExplicit, err := readTreeFlat(ctx, resExplicit.Tree)
	if err != nil {
		t.Fatalf("readTreeFlat: %v", err)
	}
	if flatExplicit["vendor/lib/a.go"].content != "package lib\nconst V = 2\n" ||
		flatExplicit["vendor/lib/b.go"].content != "package lib\nfunc B() {}\n// local doc\n" ||
		flatExplicit["vendor/lib/c.go"].content != "package lib\nfunc C() {}\n" ||
		flatExplicit["README.md"].content != "# Superproject\n" {
		t.Fatalf("explicit subtree result = %+v", flatExplicit)
	}

	// 2. Automatic SubtreeAutoShift (depth <= 2) via SubtreeStrategy.
	cSubBase := mustCommit(ctx, s, subBase, nil, "sub base\n", 100)
	cSubTheirs := mustCommit(ctx, s, subTheirs, []object.Commit{cSubBase}, "sub v2\n", 200)
	superBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"README.md":       regFile("# Superproject\n"),
		"vendor/lib/a.go": regFile("package lib\nconst V = 1\n"),
		"vendor/lib/b.go": regFile("package lib\nfunc B() {}\n"),
	})
	cSuperBase := mustCommit(ctx, s, superBase, []object.Commit{cSubBase}, "import vendor/lib\n", 150)
	cSuperOurs := mustCommit(ctx, s, superOurs, []object.Commit{cSuperBase}, "local doc\n", 250)

	stratRes, _, err := merge.RunStrategies(ctx, s, []merge.Strategy{merge.SubtreeStrategy()}, merge.StrategyRequest{
		Ours:  cSuperOurs,
		Heads: []object.Commit{cSubTheirs},
	})
	if err != nil {
		t.Fatalf("SubtreeStrategy: %v", err)
	}
	if stratRes.Status != merge.StrategyClean || stratRes.TreeID() != resExplicit.TreeID() {
		t.Fatalf("SubtreeStrategy tree = %s (status=%v), want %s", stratRes.TreeID(), stratRes.Status, resExplicit.TreeID())
	}

	// 3. Automatic SubtreeAutoShift stripping a prefix (superproject theirs merged into subproject ours).
	stripOpts := merge.DefaultTreeOptions()
	stripOpts.SubtreeAuto = true
	superTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"README.md":       regFile("# Superproject\n"),
		"vendor/lib/a.go": regFile("package lib\nconst V = 2\n"),
		"vendor/lib/b.go": regFile("package lib\nfunc B() {}\n"),
		"vendor/lib/c.go": regFile("package lib\nfunc C() {}\n"),
	})
	subOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"a.go": regFile("package lib\nconst V = 1\n"),
		"b.go": regFile("package lib\nfunc B() {}\n// sub local\n"),
	})
	resStrip, err := merge.Trees(ctx, s, superBase, subOurs, superTheirs, stripOpts)
	if err != nil || !resStrip.Clean() {
		t.Fatalf("auto-strip subtree merge = (clean=%v, conflicts=%+v, err=%v)", resStrip.Clean(), resStrip.Conflicts, err)
	}
	flatStrip, err := readTreeFlat(ctx, resStrip.Tree)
	if err != nil {
		t.Fatalf("readTreeFlat(strip): %v", err)
	}
	if flatStrip["a.go"].content != "package lib\nconst V = 2\n" ||
		flatStrip["b.go"].content != "package lib\nfunc B() {}\n// sub local\n" ||
		flatStrip["c.go"].content != "package lib\nfunc C() {}\n" ||
		len(flatStrip) != 3 {
		t.Fatalf("auto-strip subtree result = %+v", flatStrip)
	}

	// 4. Explicit SubtreePrefix when BOTH ours and theirs already share that prefix
	// keeps them aligned at root rather than shifting redundantly.
	bothPrefixOpts := merge.DefaultTreeOptions()
	bothPrefixOpts.SubtreePrefix = "vendor/lib"
	resBoth, err := merge.Trees(ctx, s, superBase, superOurs, superTheirs, bothPrefixOpts)
	if err != nil || !resBoth.Clean() {
		t.Fatalf("both-prefix subtree merge = (clean=%v, err=%v)", resBoth.Clean(), err)
	}
	flatBoth, _ := readTreeFlat(ctx, resBoth.Tree)
	if flatBoth["vendor/lib/a.go"].content != "package lib\nconst V = 2\n" ||
		flatBoth["vendor/lib/b.go"].content != "package lib\nfunc B() {}\n// local doc\n" ||
		flatBoth["vendor/lib/c.go"].content != "package lib\nfunc C() {}\n" ||
		flatBoth["README.md"].content != "# Superproject\n" {
		t.Fatalf("both-prefix subtree result = %+v", flatBoth)
	}

	// 5. Auto-shift with nil/empty base does not shift empty base into an unrelated empty directory.
	emptyTree, _ := object.NewTree(ctx, object.SHA1, nil)
	_ = s.Persist(ctx, emptyTree)
	emptyDirEnt, _ := object.NewEntry("empty", object.ModeDir, emptyTree)
	oursWithEmpty, _ := object.NewTree(ctx, object.SHA1, []object.Entry{emptyDirEnt})
	_ = s.Persist(ctx, oursWithEmpty)
	resNilBaseAuto, err := merge.Trees(ctx, s, nil, oursWithEmpty, subTheirs, stripOpts)
	if err != nil || !resNilBaseAuto.Clean() {
		t.Fatalf("auto-shift nil base with empty dir = (clean=%v, err=%v)", resNilBaseAuto.Clean(), err)
	}
	flatNilAuto, _ := readTreeFlat(ctx, resNilBaseAuto.Tree)
	if flatNilAuto["a.go"].content != "package lib\nconst V = 2\n" {
		t.Fatalf("auto-shift nil base unexpectedly shifted into empty dir: %+v", flatNilAuto)
	}

	// 6. Depth-3 auto-shift (`a/b/c`) shifts cleanly, while depth-4 (`a/b/c/d`) stays unshifted.
	// Disable rename detection so alignment is proven purely by subtree auto-shifting.
	autoOnlyOpts := merge.DefaultTreeOptions()
	autoOnlyOpts.SubtreeAuto = true
	autoOnlyOpts.DetectRenames = false
	deep3Ours := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"top.txt":    regFile("top\n"),
		"a/b/c/a.go": regFile("package lib\nconst V = 1\n"),
		"a/b/c/b.go": regFile("package lib\nfunc B() {}\n// d3 local\n"),
	})
	resDepth3, err := merge.Trees(ctx, s, subBase, deep3Ours, subTheirs, autoOnlyOpts)
	if err != nil || !resDepth3.Clean() {
		t.Fatalf("depth-3 auto-shift = (clean=%v, err=%v)", resDepth3.Clean(), err)
	}
	flatDepth3, _ := readTreeFlat(ctx, resDepth3.Tree)
	if flatDepth3["a/b/c/a.go"].content != "package lib\nconst V = 2\n" ||
		flatDepth3["a/b/c/c.go"].content != "package lib\nfunc C() {}\n" {
		t.Fatalf("depth-3 auto-shift result = %+v", flatDepth3)
	}

	deep4Ours := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"top.txt":      regFile("top\n"),
		"a/b/c/d/a.go": regFile("package lib\nconst V = 1\n"),
		"a/b/c/d/b.go": regFile("package lib\nfunc B() {}\n"),
	})
	resDepth4, err := merge.Trees(ctx, s, subBase, deep4Ours, subTheirs, autoOnlyOpts)
	if err != nil {
		t.Fatalf("depth-4 auto-shift error: %v", err)
	}
	// Because depth 4 exceeds maxAutoSubtreeDepth=3, a.go stays unshifted and triggers
	// modify/delete while c.go lands at root rather than a/b/c/d/c.go.
	if resDepth4.Clean() || len(resDepth4.Conflicts) != 1 || resDepth4.Conflicts[0].Path != "a.go" {
		t.Fatalf("depth-4 should NOT auto-shift beyond maxAutoSubtreeDepth=3, got clean=%v conflicts=%+v",
			resDepth4.Clean(), resDepth4.Conflicts)
	}
	flatDepth4, _ := readTreeFlat(ctx, resDepth4.Tree)
	if _, shiftedC := flatDepth4["a/b/c/d/c.go"]; shiftedC ||
		flatDepth4["a/b/c/d/a.go"].content != "package lib\nconst V = 1\n" ||
		flatDepth4["c.go"].content != "package lib\nfunc C() {}\n" {
		t.Fatalf("depth-4 flat tree unexpectedly shifted: %+v", flatDepth4)
	}

	// 7. Explicit SubtreePrefix when BOTH ours and theirs contain the prefix AND shifting
	// genuinely improves similarity (both addSim > bestSim and stripSim > bestSim).
	subWithNestedPrefixBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"a.go":                   regFile("package lib\nconst V = 1\n"),
		"b.go":                   regFile("package lib\nfunc B() {}\n"),
		"vendor/lib/unrelated.x": regFile("unrelated\n"),
	})
	subWithNestedPrefixTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"a.go":                    regFile("package lib\nconst V = 2\n"),
		"b.go":                    regFile("package lib\nfunc B() {}\n"),
		"vendor/lib/unrelated.x":  regFile("unrelated\n"),
		"vendor/lib/new_nested.x": regFile("nested-new\n"),
	})
	resBothAdd, err := merge.Trees(ctx, s, subWithNestedPrefixBase, superOurs, subWithNestedPrefixTheirs, bothPrefixOpts)
	if err != nil || !resBothAdd.Clean() {
		t.Fatalf("both-prefix addSim>bestSim = (clean=%v, err=%v)", resBothAdd.Clean(), err)
	}
	flatBothAdd, _ := readTreeFlat(ctx, resBothAdd.Tree)
	if flatBothAdd["vendor/lib/a.go"].content != "package lib\nconst V = 2\n" ||
		flatBothAdd["vendor/lib/vendor/lib/new_nested.x"].content != "nested-new\n" {
		t.Fatalf("both-prefix addSim>bestSim result = %+v", flatBothAdd)
	}
	// Reverse direction (ours = subWithNestedPrefixBase, theirs = superTheirs): stripSim > bestSim strips vendor/lib!
	resBothStrip, err := merge.Trees(ctx, s, superBase, subWithNestedPrefixBase, superTheirs, bothPrefixOpts)
	if err != nil || !resBothStrip.Clean() {
		t.Fatalf("both-prefix stripSim>bestSim = (clean=%v, err=%v)", resBothStrip.Clean(), err)
	}
	flatBothStrip, _ := readTreeFlat(ctx, resBothStrip.Tree)
	if flatBothStrip["a.go"].content != "package lib\nconst V = 2\n" ||
		flatBothStrip["c.go"].content != "package lib\nfunc C() {}\n" {
		t.Fatalf("both-prefix stripSim>bestSim result = %+v", flatBothStrip)
	}

	// 8. Directory vs non-directory entry with the same name earns zero similarity credit
	// (does not falsely trigger auto-shift).
	kindMismatchOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"sub/a.go/nested.txt": regFile("nested\n"),
		"sub/b.go/nested.txt": regFile("nested\n"),
	})
	resKindMismatch, err := merge.Trees(ctx, s, nil, kindMismatchOurs, subTheirs, autoOnlyOpts)
	if err != nil || !resKindMismatch.Clean() {
		t.Fatalf("mode-kind mismatch auto-shift = (clean=%v, err=%v)", resKindMismatch.Clean(), err)
	}
	flatKindMismatch, _ := readTreeFlat(ctx, resKindMismatch.Tree)
	if _, shifted := flatKindMismatch["sub/c.go"]; shifted || flatKindMismatch["c.go"].content != "package lib\nfunc C() {}\n" {
		t.Fatalf("mode-kind mismatch should NOT shift into sub/, got %+v", flatKindMismatch)
	}

	// 9. Trees(ctx, nil, ...) with lazy reader-bound trees and SubtreePrefix preserves
	// one's bound reader across spliceTreeAtPrefix when sibling subtrees are expanded!
	boundStore := newMemObjStore(object.SHA1)
	bSubBase := mustTreeFromFiles(ctx, boundStore, map[string]fileSpec{"a.go": regFile("v1\n")})
	bSuperOurs := mustTreeFromFiles(ctx, boundStore, map[string]fileSpec{
		"app/main.go":     regFile("package main\nfunc main() { println(1) }\n"),
		"vendor/lib/a.go": regFile("v1\n"),
	})
	bSuperTheirs := mustTreeFromFiles(ctx, boundStore, map[string]fileSpec{
		"moved.go":        regFile("package main\nfunc main() { println(1) }\n"),
		"vendor/lib/a.go": regFile("v2\n"),
	})
	lazyBaseObj, _ := boundStore.Object(ctx, bSubBase.ID())
	lazyOursObj, _ := boundStore.Object(ctx, bSuperOurs.ID())
	lazyTheirsObj, _ := boundStore.Object(ctx, bSuperTheirs.ID())
	resNilReader, err := merge.Trees(ctx, nil,
		object.BindReader(lazyBaseObj, boundStore).(object.Tree),
		object.BindReader(lazyOursObj, boundStore).(object.Tree),
		object.BindReader(lazyTheirsObj, boundStore).(object.Tree),
		bothPrefixOpts,
	)
	if err != nil || !resNilReader.Clean() {
		t.Fatalf("Trees(nil reader, SubtreePrefix) = (clean=%v, conflicts=%+v, err=%v)", resNilReader.Clean(), resNilReader.Conflicts, err)
	}
	flatNilReader, err := readTreeFlat(ctx, resNilReader.Tree)
	if err != nil || flatNilReader["vendor/lib/a.go"].content != "v2\n" || flatNilReader["moved.go"].content == "" {
		t.Fatalf("Trees(nil reader, SubtreePrefix) flat = (%+v, err=%v)", flatNilReader, err)
	}

	// 10. Invalid SubtreePrefix components rejected upfront with ErrInvalidMergeOptions.
	for _, bad := range []string{"/", "../evil", "a/../b", "a/./b", "a/\x00b"} {
		badOpts := merge.DefaultTreeOptions()
		badOpts.SubtreePrefix = bad
		if _, err := merge.Trees(ctx, s, subBase, superOurs, subTheirs, badOpts); !errors.Is(err, merge.ErrInvalidMergeOptions) {
			t.Fatalf("SubtreePrefix=%q err = %v, want ErrInvalidMergeOptions", bad, err)
		}
	}
}
