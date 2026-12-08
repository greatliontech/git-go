package diff_test

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestTreesEmptySidesAndEqualSubtrees(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-profile-scope",
		"REQ-tree-compare-typed-source",
		"REQ-tree-compare-source",
		"REQ-tree-compare-input-values",
		"REQ-tree-compare-no-tree",
		"REQ-tree-compare-added",
		"REQ-tree-compare-deleted",
		"REQ-tree-compare-equal-subtrees",
		"REQ-tree-compare-raw-reads",
		"REQ-tree-compare-success",
		"REQ-tree-compare-live",
		"REQ-tree-compare-ends",
	)
	ctx := context.Background()

	diffs, err := diff.Trees(ctx, nil, nil, diff.DefaultTreeWalkOptions())
	if err != nil || len(diffs) != 0 {
		t.Fatalf("Trees(nil, nil) = (%+v, %v), want empty", diffs, err)
	}

	eA, blobA := makeBlobEntry("a.txt", object.ModeRegular, []byte("hello\n"))
	subEntry, _ := makeBlobEntry("nested.txt", object.ModeRegular, []byte("nested\n"))
	subTree := newTestTree(object.SHA1, subEntry)
	dirSub := makeDirEntry("sub", subTree)
	root := newTestTree(object.SHA1, eA, dirSub)

	diffs, err = diff.Trees(ctx, root, root, diff.DefaultTreeWalkOptions())
	if err != nil || len(diffs) != 0 {
		t.Fatalf("Trees(root, root) = (%+v, %v), want empty", diffs, err)
	}
	if root.entriesCalls.Load() != 0 {
		t.Fatalf("expected 0 Entries calls on equal roots, got %d", root.entriesCalls.Load())
	}

	diffs, err = diff.Trees(ctx, nil, root, diff.DefaultTreeWalkOptions())
	if err != nil {
		t.Fatalf("Trees(nil, root) failed: %v", err)
	}
	if len(diffs) != 2 ||
		diffs[0].Path != "a.txt" || diffs[0].Status != diff.StatusAdded ||
		diffs[1].Path != "sub/nested.txt" || diffs[1].Status != diff.StatusAdded {
		t.Fatalf("unexpected additions: %+v", diffs)
	}
	if blobA.openCalls.Load() != 0 || blobA.sizeCalls.Load() != 0 {
		t.Fatalf("expected structural tree diff not to read blob size/content, got size=%d open=%d",
			blobA.sizeCalls.Load(), blobA.openCalls.Load())
	}

	diffs, err = diff.Trees(ctx, root, nil, diff.DefaultTreeWalkOptions())
	if err != nil {
		t.Fatalf("Trees(root, nil) failed: %v", err)
	}
	if len(diffs) != 2 ||
		diffs[0].Path != "a.txt" || diffs[0].Status != diff.StatusDeleted ||
		diffs[1].Path != "sub/nested.txt" || diffs[1].Status != diff.StatusDeleted {
		t.Fatalf("unexpected deletions: %+v", diffs)
	}

	subUnchanged := newTestTree(object.SHA1, subEntry)
	eA2, _ := makeBlobEntry("a.txt", object.ModeRegular, []byte("changed\n"))
	root1 := newTestTree(object.SHA1, eA, makeDirEntry("sub", subUnchanged))
	root2 := newTestTree(object.SHA1, eA2, makeDirEntry("sub", subUnchanged))

	diffs, err = diff.Trees(ctx, root1, root2, diff.DefaultTreeWalkOptions())
	if err != nil {
		t.Fatalf("Trees(root1, root2) failed: %v", err)
	}
	if len(diffs) != 1 || diffs[0].Path != "a.txt" || diffs[0].Status != diff.StatusModified {
		t.Fatalf("expected only a.txt modified, got %+v", diffs)
	}
	if subUnchanged.entriesCalls.Load() != 0 {
		t.Fatalf("expected 0 Entries calls on unchanged subtree, got %d", subUnchanged.entriesCalls.Load())
	}
}

func TestTreesModeProvenanceShapesAndReplacements(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-provenance",
		"REQ-tree-compare-side",
		"REQ-tree-compare-modified",
		"REQ-tree-compare-unchanged",
		"REQ-tree-compare-files-shape",
		"REQ-tree-compare-top-shape",
		"REQ-tree-compare-directories-shape",
		"REQ-tree-compare-replacement",
		"REQ-tree-compare-order",
	)
	ctx := context.Background()

	bSame := newTestBlob(object.SHA1, []byte("same\n"))
	eGroup := &testEntry{
		format:    object.SHA1,
		name:      "group.txt",
		mode:      object.ModeDeprecatedGroupWritable,
		targetID:  bSame.ID(),
		targetObj: bSame,
	}
	eReg := &testEntry{
		format:    object.SHA1,
		name:      "group.txt",
		mode:      object.ModeRegular,
		targetID:  bSame.ID(),
		targetObj: bSame,
	}
	tGroup := newTestTree(object.SHA1, eGroup)
	tReg := newTestTree(object.SHA1, eReg)

	diffs, err := diff.Trees(ctx, tGroup, tReg, diff.DefaultTreeWalkOptions())
	if err != nil || len(diffs) != 0 {
		t.Fatalf("expected 100664 vs 100644 with same ID to be unchanged, got (%+v, %v)", diffs, err)
	}

	diffsAddedGroup, err := diff.Trees(ctx, nil, tGroup, diff.DefaultTreeWalkOptions())
	if err != nil || len(diffsAddedGroup) != 1 {
		t.Fatalf("Trees(nil, tGroup) = (%+v, %v)", diffsAddedGroup, err)
	}
	gotNew := diffsAddedGroup[0].New
	if gotNew.Mode != object.ModeRegular || gotNew.Provenance.StoredMode != object.ModeDeprecatedGroupWritable {
		t.Fatalf("expected Mode=100644 and StoredMode=100664, got Mode=%#o StoredMode=%#o",
			gotNew.Mode, gotNew.Provenance.StoredMode)
	}

	leafOld, _ := makeBlobEntry("leaf.txt", object.ModeRegular, []byte("v1\n"))
	leafNew, _ := makeBlobEntry("leaf.txt", object.ModeRegular, []byte("v2\n"))
	subOld := newTestTree(object.SHA1, leafOld)
	subNew := newTestTree(object.SHA1, leafNew)
	rootOld := newTestTree(object.SHA1, makeDirEntry("dir", subOld))
	rootNew := newTestTree(object.SHA1, makeDirEntry("dir", subNew))

	topOpts := diff.DefaultTreeWalkOptions()
	topOpts.Shape = diff.ShapeTopLevel
	topDiffs, err := diff.Trees(ctx, rootOld, rootNew, topOpts)
	if err != nil {
		t.Fatalf("ShapeTopLevel failed: %v", err)
	}
	if len(topDiffs) != 1 || topDiffs[0].Path != "dir" || topDiffs[0].New.Mode != object.ModeDir {
		t.Fatalf("unexpected ShapeTopLevel diffs: %+v", topDiffs)
	}
	if subOld.entriesCalls.Load() != 0 || subNew.entriesCalls.Load() != 0 {
		t.Fatalf("ShapeTopLevel must not read child subtrees, got old=%d new=%d",
			subOld.entriesCalls.Load(), subNew.entriesCalls.Load())
	}

	dirOpts := diff.DefaultTreeWalkOptions()
	dirOpts.Shape = diff.ShapeDirectories
	dirDiffs, err := diff.Trees(ctx, rootOld, rootNew, dirOpts)
	if err != nil {
		t.Fatalf("ShapeDirectories failed: %v", err)
	}
	if len(dirDiffs) != 2 || dirDiffs[0].Path != "dir" || dirDiffs[1].Path != "dir/leaf.txt" {
		t.Fatalf("unexpected ShapeDirectories diffs: %+v", dirDiffs)
	}

	fFoo, _ := makeBlobEntry("foo", object.ModeRegular, []byte("file foo\n"))
	fFooBarOld, _ := makeBlobEntry("foo-bar", object.ModeRegular, []byte("old bar\n"))
	fFooBarNew, _ := makeBlobEntry("foo-bar", object.ModeRegular, []byte("new bar\n"))
	fChild, _ := makeBlobEntry("child.txt", object.ModeRegular, []byte("in dir foo\n"))
	dirFooTree := newTestTree(object.SHA1, fChild)
	dFoo := makeDirEntry("foo", dirFooTree)

	repOld := newTestTree(object.SHA1, fFoo, fFooBarOld)
	repNew := newTestTree(object.SHA1, fFooBarNew, dFoo)

	repDiffs, err := diff.Trees(ctx, repOld, repNew, diff.DefaultTreeWalkOptions())
	if err != nil {
		t.Fatalf("replacement Trees failed: %v", err)
	}
	if len(repDiffs) != 3 {
		t.Fatalf("expected 3 differences (D foo, M foo-bar, A foo/child.txt), got %+v", repDiffs)
	}
	if repDiffs[0].Path != "foo" || repDiffs[0].Status != diff.StatusDeleted ||
		!repDiffs[0].Old.Provenance.FromReplacement || repDiffs[0].Old.Provenance.ReplacementRootPath != "foo" {
		t.Fatalf("unexpected diff[0] (D foo): %+v", repDiffs[0])
	}
	if repDiffs[1].Path != "foo-bar" || repDiffs[1].Status != diff.StatusModified ||
		repDiffs[1].Old.Provenance.FromReplacement {
		t.Fatalf("unexpected diff[1] (M foo-bar): %+v", repDiffs[1])
	}
	if repDiffs[2].Path != "foo/child.txt" || repDiffs[2].Status != diff.StatusAdded ||
		!repDiffs[2].New.Provenance.FromReplacement || repDiffs[2].New.Provenance.ReplacementRootPath != "foo" {
		t.Fatalf("unexpected diff[2] (A foo/child.txt): %+v", repDiffs[2])
	}
}

func TestTreesNoncanonicalOrderSelectorsRelativeAndMaxDepth(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-noncanonical-order",
		"REQ-tree-compare-path-selection",
		"REQ-tree-compare-relative-selection",
		"REQ-tree-compare-depth",
		"REQ-pathspec-tree-early-stop",
		"REQ-pathspec-pruning",
	)
	ctx := context.Background()

	// 1. Noncanonical stored entry ordering is walked in stored order without sorting.
	eZ, _ := makeBlobEntry("z.txt", object.ModeRegular, []byte("z\n"))
	eA, _ := makeBlobEntry("a.txt", object.ModeRegular, []byte("a\n"))
	nonCanonTree := newTestTree(object.SHA1, eZ, eA)

	ncDiffs, err := diff.Trees(ctx, nil, nonCanonTree, diff.DefaultTreeWalkOptions())
	if err != nil {
		t.Fatalf("noncanonical Trees failed: %v", err)
	}
	if len(ncDiffs) != 2 || ncDiffs[0].Path != "z.txt" || ncDiffs[1].Path != "a.txt" {
		t.Fatalf("expected stored order [z.txt, a.txt], got %+v", ncDiffs)
	}

	// SiblingStopper early stop discards current entry and remainder of stored sequence.
	stopOpts := diff.DefaultTreeWalkOptions()
	stopOpts.Selector = &anchorSelector{allowStop: true, stopOnName: "z.txt"}
	stopDiffs, err := diff.Trees(ctx, nil, nonCanonTree, stopOpts)
	if err != nil || len(stopDiffs) != 0 {
		t.Fatalf("expected StopSiblingScan on z.txt to discard [z.txt, a.txt], got (%+v, %v)", stopDiffs, err)
	}

	// 2. Selector pruning skips unselected subtrees without reading them.
	keepLeaf, _ := makeBlobEntry("keep.go", object.ModeRegular, []byte("package a\n"))
	skipLeaf, _ := makeBlobEntry("skip.go", object.ModeRegular, []byte("package b\n"))
	keepTree := newTestTree(object.SHA1, keepLeaf)
	skipTree := newTestTree(object.SHA1, skipLeaf)
	root := newTestTree(object.SHA1, makeDirEntry("keep", keepTree), makeDirEntry("skip", skipTree))

	selOpts := diff.DefaultTreeWalkOptions()
	selOpts.Selector = &anchorSelector{prefixes: []string{"keep/"}}
	psDiffs, err := diff.Trees(ctx, nil, root, selOpts)
	if err != nil {
		t.Fatalf("Trees with Selector failed: %v", err)
	}
	if len(psDiffs) != 1 || psDiffs[0].Path != "keep/keep.go" {
		t.Fatalf("expected only keep/keep.go, got %+v", psDiffs)
	}
	if skipTree.entriesCalls.Load() != 0 {
		t.Fatalf("expected unselected subtree skip/ not to be read, got %d calls", skipTree.entriesCalls.Load())
	}

	// 3. RelativePrefix filters out paths outside the prefix while keeping full tree paths.
	relOpts := diff.DefaultTreeWalkOptions()
	relOpts.RelativePrefix = "keep/"
	relDiffs, err := diff.Trees(ctx, nil, root, relOpts)
	if err != nil {
		t.Fatalf("Trees with RelativePrefix failed: %v", err)
	}
	if len(relDiffs) != 1 || relDiffs[0].Path != "keep/keep.go" {
		t.Fatalf("expected only keep/keep.go under RelativePrefix, got %+v", relDiffs)
	}
	if stripped := diff.StripRelativePrefix(relDiffs[0].Path, "keep/"); stripped != "keep.go" {
		t.Fatalf("StripRelativePrefix = %q, want %q", stripped, "keep.go")
	}

	// 4. MaxDepth == 0 at root and with DepthAnchorProvider anchors (foo, foo/bar).
	depthDiffs, err := diff.Trees(ctx, nil, root, diff.TreeWalkOptions{Shape: diff.ShapeFilesOnly, MaxDepth: opt.Of(0)})
	if err != nil {
		t.Fatalf("Trees with MaxDepth=0 failed: %v", err)
	}
	if len(depthDiffs) != 2 || depthDiffs[0].Path != "keep" || depthDiffs[1].Path != "skip" {
		t.Fatalf("expected [keep, skip] at MaxDepth=0, got %+v", depthDiffs)
	}

	bazEntry, _ := makeBlobEntry("baz", object.ModeRegular, []byte("baz\n"))
	barTree := newTestTree(object.SHA1, bazEntry)
	fooTree := newTestTree(object.SHA1, makeDirEntry("bar", barTree))
	deepRoot := newTestTree(object.SHA1, makeDirEntry("foo", fooTree))

	for _, tc := range []struct {
		anchors  []string
		maxDepth int
		wantPath string
	}{
		{[]string{"foo"}, 0, "foo"},
		{[]string{"foo/"}, 0, "foo/bar"},
		{[]string{"foo"}, 1, "foo/bar"},
		{[]string{"foo/bar"}, 1, "foo/bar/baz"},
		{[]string{"foo/bar", "foo"}, 1, "foo/bar/baz"}, // unsorted input sorted lexicographically by Walk
	} {
		got, err := diff.Trees(ctx, nil, deepRoot, diff.TreeWalkOptions{
			Shape:    diff.ShapeFilesOnly,
			Selector: wrappingSelector{inner: &anchorSelector{prefixes: tc.anchors}},
			MaxDepth: opt.Of(tc.maxDepth),
		})
		if err != nil || len(got) != 1 || got[0].Path != tc.wantPath {
			t.Fatalf("anchors=%v maxDepth=%d: got (%+v, %v), want [%s]", tc.anchors, tc.maxDepth, got, err, tc.wantPath)
		}
	}

	if _, err := diff.Trees(ctx, nil, root, diff.TreeWalkOptions{
		Shape:    diff.ShapeFilesOnly,
		Selector: &anchorSelector{prefixes: []string{"*.go"}, hasWildcard: true},
		MaxDepth: opt.Of(0),
	}); !errors.Is(err, diff.ErrInvalidComparisonOptions) {
		t.Fatalf("expected ErrInvalidComparisonOptions for MaxDepth + wildcard selector, got %v", err)
	}
}

func TestWalkStreamingStopFailureAndErrorPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-copy-inventory",
		"REQ-tree-compare-source-order",
		"REQ-tree-compare-outcomes",
		"REQ-tree-compare-read-failure",
		"REQ-tree-compare-malformed",
		"REQ-tree-compare-expected-type",
		"REQ-tree-compare-unusable-path",
		"REQ-tree-compare-failed-stream",
		"REQ-tree-compare-release",
		"REQ-tree-compare-options-first",
		"REQ-tree-compare-format-first",
		"REQ-tree-compare-absent-first",
		"REQ-tree-compare-cancel-first",
	)

	// Nil context panics upfront in Walk, Trees, and CollectCopySources.
	for _, fn := range []func(){
		func() { _ = diff.WalkTrees(nil, nil, nil, diff.DefaultTreeWalkOptions()) },
		func() { _, _ = diff.Trees(nil, nil, nil, diff.DefaultTreeWalkOptions()) },
		func() { _, _ = diff.CollectCopySources(nil, nil, diff.DefaultTreeWalkOptions()) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("expected panic on nil context")
				}
			}()
			fn()
		}()
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	sha1Tree := newTestTree(object.SHA1)
	sha256Tree := newTestTree(object.SHA256)
	zeroIDTree := &testTree{format: object.SHA1, id: object.ID{}}
	wildSel := &anchorSelector{prefixes: []string{"*.go"}, hasWildcard: true}

	// 1. Invalid options beat format mismatch, zero ID, and canceled context.
	_, err := diff.Trees(canceledCtx, sha1Tree, sha256Tree, diff.TreeWalkOptions{
		Shape:    diff.ShapeFilesOnly,
		Selector: wildSel,
		MaxDepth: opt.Of(0),
	})
	if !errors.Is(err, diff.ErrInvalidComparisonOptions) {
		t.Fatalf("precedence 1 (invalid options): got %v, want ErrInvalidComparisonOptions", err)
	}

	// 2. Hash format mismatch beats zero ID and canceled context.
	_, err = diff.Trees(canceledCtx, zeroIDTree, sha256Tree, diff.DefaultTreeWalkOptions())
	if !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("precedence 2 (format mismatch): got %v, want ErrFormatMismatch", err)
	}

	// 3. Zero/invalid root ID beats canceled context.
	_, err = diff.Trees(canceledCtx, zeroIDTree, sha1Tree, diff.DefaultTreeWalkOptions())
	if !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("precedence 3 (zero ID): got %v, want ErrInvalidLookupArgument", err)
	}

	// 4. Canceled context beats tree reads.
	_, err = diff.Trees(canceledCtx, sha1Tree, nil, diff.DefaultTreeWalkOptions())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("precedence 4 (canceled context): got %v, want context.Canceled", err)
	}
	if sha1Tree.entriesCalls.Load() != 0 {
		t.Fatalf("expected 0 Entries calls on pre-canceled context, got %d", sha1Tree.entriesCalls.Load())
	}

	// 5. Early consumer break in Walk stops immediately without opening later subtrees
	// or invoking selectors on remaining siblings (REQ-tree-compare-failed-stream).
	firstLeaf, _ := makeBlobEntry("01.txt", object.ModeRegular, []byte("1\n"))
	laterLeaf, _ := makeBlobEntry("02.txt", object.ModeRegular, []byte("2\n"))
	laterSub := newTestTree(object.SHA1, laterLeaf)
	streamRoot := newTestTree(object.SHA1, firstLeaf, makeDirEntry("later", laterSub))
	var selCalls atomic.Int64
	walkOpts := diff.DefaultTreeWalkOptions()
	walkOpts.Selector = &anchorSelector{calls: &selCalls}
	yielded := 0
	for d, wErr := range diff.WalkTrees(context.Background(), nil, streamRoot, walkOpts) {
		if wErr != nil {
			t.Fatalf("unexpected Walk error: %v", wErr)
		}
		if d.Path != "01.txt" {
			t.Fatalf("expected first yielded path 01.txt, got %q", d.Path)
		}
		yielded++
		break
	}
	if yielded != 1 || laterSub.entriesCalls.Load() != 0 || selCalls.Load() != 1 {
		t.Fatalf("early stop leaked work: yielded=%d laterSubEntries=%d selCalls=%d",
			yielded, laterSub.entriesCalls.Load(), selCalls.Load())
	}

	// Failing subtree mid-stream yields earlier differences, then one error, and stops
	// without visiting subsequent entries (REQ-tree-compare-failed-stream, REQ-tree-compare-malformed).
	failSub := newTestTree(object.SHA1, laterLeaf)
	failSub.entriesErr = io.ErrUnexpectedEOF
	afterSub := newTestTree(object.SHA1, laterLeaf)
	midFailRoot := newTestTree(
		object.SHA1,
		firstLeaf,
		makeDirEntry("mid", failSub),
		makeDirEntry("zzz", afterSub),
	)
	var seenPaths []string
	var seenErrs []error
	for d, wErr := range diff.WalkTrees(context.Background(), nil, midFailRoot, diff.DefaultTreeWalkOptions()) {
		if wErr != nil {
			seenErrs = append(seenErrs, wErr)
		} else {
			seenPaths = append(seenPaths, d.Path)
		}
	}
	if len(seenPaths) != 1 || seenPaths[0] != "01.txt" || len(seenErrs) != 1 || !errors.Is(seenErrs[0], io.ErrUnexpectedEOF) {
		t.Fatalf("unexpected mid-stream failure sequence: paths=%v errs=%v", seenPaths, seenErrs)
	}
	if afterSub.entriesCalls.Load() != 0 {
		t.Fatalf("expected subtree after failure not to be opened, got %d calls", afterSub.entriesCalls.Load())
	}

	// 6. Unusable tree entry component ('', '.', '..', slash, NUL) fails with ErrOutsideRoot
	// when contributing to a yielded difference, while unchanged or outside-prefix entries
	// are not subject to this check (REQ-tree-compare-unusable-path).
	okSel := &anchorSelector{prefixes: []string{"ok.txt"}}
	okOld, _ := makeBlobEntry("ok.txt", object.ModeRegular, []byte("old"))
	okNew, _ := makeBlobEntry("ok.txt", object.ModeRegular, []byte("new"))
	for _, badName := range []string{"", ".", "..", "a/b", "a\x00b"} {
		badEntry, _ := makeBlobEntry(badName, object.ModeRegular, []byte("x"))
		badTree := newTestTree(object.SHA1, badEntry)
		_, err := diff.Trees(context.Background(), nil, badTree, diff.DefaultTreeWalkOptions())
		if !errors.Is(err, diff.ErrOutsideRoot) {
			t.Fatalf("bad entry name %q: got %v, want ErrOutsideRoot", badName, err)
		}

		unchangedOld := newTestTree(object.SHA1, badEntry, okOld)
		unchangedNew := newTestTree(object.SHA1, badEntry, okNew)
		unchangedOpts := diff.DefaultTreeWalkOptions()
		unchangedOpts.Selector = okSel
		gotDiffs, err := diff.Trees(context.Background(), unchangedOld, unchangedNew, unchangedOpts)
		if err != nil || len(gotDiffs) != 1 || gotDiffs[0].Path != "ok.txt" {
			t.Fatalf("unchanged bad entry %q with Selector: got (%+v, %v), want 1 diff on ok.txt", badName, gotDiffs, err)
		}

		relSkipOpts := diff.DefaultTreeWalkOptions()
		relSkipOpts.RelativePrefix = "sub/"
		gotRel, err := diff.Trees(context.Background(), nil, badTree, relSkipOpts)
		if err != nil || len(gotRel) != 0 {
			t.Fatalf("changed bad entry %q outside RelativePrefix: got (%+v, %v), want empty nil", badName, gotRel, err)
		}
	}

	// 7. Unexpected root object kind fails with ErrUnexpectedObjectType.
	notTree := newTestTree(object.SHA1)
	notTree.kindOverride = object.KindCommit
	if _, err := diff.Trees(context.Background(), notTree, nil, diff.DefaultTreeWalkOptions()); !errors.Is(err, object.ErrUnexpectedObjectType) {
		t.Fatalf("expected ErrUnexpectedObjectType for non-tree root, got %v", err)
	}

	// 8. CollectCopySources returns non-nil empty slice on nil oldTree and enumerates
	// selected old-side entries in native tree walk order otherwise.
	emptySources, err := diff.CollectCopySources(context.Background(), nil, diff.DefaultTreeWalkOptions())
	if err != nil || emptySources == nil || len(emptySources) != 0 {
		t.Fatalf("CollectCopySources(nil) = (%#v, %v), want non-nil empty slice", emptySources, err)
	}

	e1, _ := makeBlobEntry("b.txt", object.ModeRegular, []byte("b\n"))
	e2, _ := makeBlobEntry("d.txt", object.ModeRegular, []byte("d\n"))
	srcTree := newTestTree(object.SHA1, e1, e2)
	sources, err := diff.CollectCopySources(context.Background(), srcTree, diff.DefaultTreeWalkOptions())
	if err != nil || len(sources) != 2 || sources[0].Path != "b.txt" || sources[1].Path != "d.txt" {
		t.Fatalf("unexpected copy sources: (%+v, %v)", sources, err)
	}
}

func TestWalkAndTreesEquivalenceProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-added",
		"REQ-tree-compare-deleted",
		"REQ-tree-compare-modified",
		"REQ-tree-compare-unchanged",
		"REQ-tree-compare-order",
		"REQ-tree-compare-success",
	)

	ctx := context.Background()
	shapes := []diff.Shape{diff.ShapeFilesOnly, diff.ShapeTopLevel, diff.ShapeDirectories}
	names := []string{"a", "b", "c", "d"}

	buildSideTree := func(rt *rapid.T, tag string) *testTree {
		var entries []object.Entry
		for _, name := range names {
			present := rapid.Bool().Draw(rt, tag+"_present_"+name)
			if !present {
				continue
			}
			isDir := rapid.Bool().Draw(rt, tag+"_dir_"+name)
			if isDir {
				payload := rapid.SampledFrom([]string{"v1\n", "v2\n"}).Draw(rt, tag+"_sub_"+name)
				leaf, _ := makeBlobEntry("leaf.txt", object.ModeRegular, []byte(payload))
				entries = append(entries, makeDirEntry(name, newTestTree(object.SHA1, leaf)))
			} else {
				payload := rapid.SampledFrom([]string{"v1\n", "v2\n"}).Draw(rt, tag+"_blob_"+name)
				mode := rapid.SampledFrom([]object.Mode{object.ModeRegular, object.ModeExecutable}).Draw(rt, tag+"_mode_"+name)
				e, _ := makeBlobEntry(name, mode, []byte(payload))
				entries = append(entries, e)
			}
		}
		return newTestTree(object.SHA1, entries...)
	}

	rapid.Check(t, func(rt *rapid.T) {
		t1 := buildSideTree(rt, "old")
		t2 := buildSideTree(rt, "new")
		opts := diff.DefaultTreeWalkOptions()
		opts.Shape = rapid.SampledFrom(shapes).Draw(rt, "shape")

		collected, err := diff.Trees(ctx, t1, t2, opts)
		if err != nil {
			rt.Fatalf("Trees failed: %v", err)
		}

		var streamed []diff.TreeDifference
		for d, wErr := range diff.WalkTrees(ctx, t1, t2, opts) {
			if wErr != nil {
				rt.Fatalf("Walk failed: %v", wErr)
			}
			streamed = append(streamed, d)
		}
		if len(collected) != len(streamed) {
			rt.Fatalf("Trees len %d != Walk len %d", len(collected), len(streamed))
		}
		for i := range collected {
			if collected[i].Path != streamed[i].Path ||
				collected[i].Status != streamed[i].Status ||
				collected[i].Old.ID != streamed[i].Old.ID ||
				collected[i].New.ID != streamed[i].New.ID {
				rt.Fatalf("mismatch at %d: %+v vs %+v", i, collected[i], streamed[i])
			}
		}

		// Reversing (old, new) swaps Added <-> Deleted while preserving count.
		reversed, err := diff.Trees(ctx, t2, t1, opts)
		if err != nil {
			rt.Fatalf("reversed Trees failed: %v", err)
		}
		if len(reversed) != len(collected) {
			rt.Fatalf("forward len %d != reverse len %d", len(collected), len(reversed))
		}
	})
}
