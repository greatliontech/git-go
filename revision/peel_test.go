package revision_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestPeelHelpersAndTagCycles(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-revision-peel-helper")

	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	store := newMemObjectStore(object.SHA1)
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello\n"))
	if err != nil {
		t.Fatal(err)
	}
	store.put(blob)
	c1 := makeCommit(t, store, 100, nil, commitOpts{files: map[string]string{"dir/sub/f.txt": "hello\n"}})
	c2 := makeCommit(t, store, 200, []object.Commit{c1}, commitOpts{files: map[string]string{"dir/sub/f.txt": "world\n"}})

	tag1, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  c2,
		Name:    "v1.0",
		Message: object.NewStringContent("tag 1\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	store.put(tag1)
	tag2, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  tag1,
		Name:    "v1.0-nested",
		Message: object.NewStringContent("tag 2\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	store.put(tag2)
	boundTag2, err := store.Object(ctx, tag2.ID())
	if err != nil {
		t.Fatal(err)
	}
	boundBlob, err := store.Object(ctx, blob.ID())
	if err != nil {
		t.Fatal(err)
	}

	// Input validation precedes context cancellation.
	if _, err := revision.PeelToCommit(canceledCtx, nil); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("PeelToCommit(nil) = %v, want ErrInvalidLookupArgument ahead of cancel", err)
	}
	if _, err := revision.PeelToCommit(canceledCtx, boundTag2); !errors.Is(err, context.Canceled) {
		t.Fatalf("PeelToCommit(canceled) = %v, want context.Canceled", err)
	}

	// Nested tag -> commit, tree, tag, non-tag, object.
	gotCommit, err := revision.PeelToCommit(ctx, boundTag2)
	if err != nil || gotCommit.ID() != c2.ID() {
		t.Fatalf("PeelToCommit(tag2) = (%v, %v), want %s", gotCommit, err, c2.ID())
	}
	gotTree, err := revision.PeelToTree(ctx, boundTag2)
	if err != nil {
		t.Fatalf("PeelToTree(tag2): %v", err)
	}
	c2Tree, _ := c2.Tree(ctx)
	if gotTree.ID() != c2Tree.ID() {
		t.Fatalf("PeelToTree(tag2) = %s, want %s", gotTree.ID(), c2Tree.ID())
	}
	gotTag, err := revision.PeelToTag(ctx, boundTag2)
	if err != nil || gotTag.ID() != tag2.ID() {
		t.Fatalf("PeelToTag(tag2) = (%v, %v)", gotTag, err)
	}
	if _, err := revision.PeelToTag(ctx, c2); !errors.Is(err, object.ErrUnexpectedObjectType) {
		t.Fatalf("PeelToTag(commit) = %v, want ErrUnexpectedObjectType", err)
	}
	gotBlob, err := revision.PeelToBlob(ctx, boundBlob)
	if err != nil || gotBlob.ID() != blob.ID() {
		t.Fatalf("PeelToBlob(blob) = (%v, %v)", gotBlob, err)
	}
	gotNonTag, err := revision.PeelNonTag(ctx, boundTag2)
	if err != nil || gotNonTag.ID() != c2.ID() {
		t.Fatalf("PeelNonTag(tag2) = (%v, %v)", gotNonTag, err)
	}
	gotObj, err := revision.PeelObject(ctx, boundTag2)
	if err != nil || gotObj.ID() != tag2.ID() {
		t.Fatalf("PeelObject(tag2) = (%v, %v)", gotObj, err)
	}

	// Peeling commit^{blob} follows commit -> tree first and fails naming tree's KindTree!
	_, err = revision.PeelToBlob(ctx, boundTag2)
	var uot *object.UnexpectedObjectTypeError
	if !errors.As(err, &uot) || uot.ID != c2Tree.ID() || uot.Expected != object.KindBlob || uot.Actual != object.KindTree {
		t.Fatalf("PeelToBlob(tag->commit) = %#v, want UnexpectedObjectType(ID=%s, Expected=blob, Actual=tree)", err, c2Tree.ID())
	}

	// Missing lazy object fails on PeelToCommit / PeelObject.
	missingID := mustHexID(t, object.SHA1, 0xee)
	lazyMissing, err := revision.LazyCommit(missingID, store)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := revision.PeelToCommit(ctx, lazyMissing); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("PeelToCommit(missing lazy) = %v, want ErrNotFound", err)
	}

	// Tag cycle created via replacement overlay terminates with *GraphCycleError!
	tSelfBase, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  boundBlob,
		Name:    "base-tag",
		Message: object.NewStringContent("base\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	store.put(tSelfBase)
	tPointingToBase, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  tSelfBase,
		Name:    "loop-tag",
		Message: object.NewStringContent("loop\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	store.put(tPointingToBase)

	// Replace tSelfBase with tPointingToBase so tSelfBase -> tSelfBase!
	mp, err := replace.NewMap(object.SHA1, replace.Entry{
		OriginalID: tSelfBase.ID(),
		TargetID:   tPointingToBase.ID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	repR := replace.MustNewReader(store, mp)
	cycTagObj, err := repR.Object(ctx, tSelfBase.ID())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := revision.PeelToCommit(ctx, cycTagObj); !errors.Is(err, revision.ErrGraphCycle) {
		t.Fatalf("PeelToCommit(tag cycle) = %v, want ErrGraphCycle", err)
	}
}

func TestStepParentStepAncestorAndTreePaths(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	cRoot := makeCommit(t, store, 100, nil, commitOpts{files: map[string]string{"dir/sub/f.txt": "v1", "top.txt": "t"}})
	cSide := makeCommit(t, store, 150, nil, commitOpts{files: map[string]string{"side.txt": "s"}})
	cMerge := makeCommit(t, store, 200, []object.Commit{cRoot, cSide}, commitOpts{files: map[string]string{"dir/sub/f.txt": "v2"}})

	// StepParent: ^0, ^1, ^2, out-of-range, negative.
	if got, err := revision.StepParent(ctx, cMerge, 0); err != nil || got.ID() != cMerge.ID() {
		t.Fatalf("StepParent(^0) = (%v, %v)", got, err)
	}
	if got, err := revision.StepParent(ctx, cMerge, 1); err != nil || got.ID() != cRoot.ID() {
		t.Fatalf("StepParent(^1) = (%v, %v)", got, err)
	}
	if got, err := revision.StepParent(ctx, cMerge, 2); err != nil || got.ID() != cSide.ID() {
		t.Fatalf("StepParent(^2) = (%v, %v)", got, err)
	}
	if _, err := revision.StepParent(ctx, cMerge, 3); !errors.Is(err, revision.ErrUnknownRevision) {
		t.Fatalf("StepParent(^3) = %v, want ErrUnknownRevision", err)
	}
	if _, err := revision.StepParent(ctx, cMerge, -1); !errors.Is(err, revision.ErrInvalidExpression) {
		t.Fatalf("StepParent(^-1) = %v, want ErrInvalidExpression", err)
	}

	// StepAncestor: ~0, ~1, ~2 past root, negative.
	if got, err := revision.StepAncestor(ctx, cMerge, 0); err != nil || got.ID() != cMerge.ID() {
		t.Fatalf("StepAncestor(~0) = (%v, %v)", got, err)
	}
	if got, err := revision.StepAncestor(ctx, cMerge, 1); err != nil || got.ID() != cRoot.ID() {
		t.Fatalf("StepAncestor(~1) = (%v, %v)", got, err)
	}
	if _, err := revision.StepAncestor(ctx, cMerge, 2); !errors.Is(err, revision.ErrUnknownRevision) {
		t.Fatalf("StepAncestor(~2) = %v, want ErrUnknownRevision", err)
	}
	if _, err := revision.StepAncestor(ctx, cMerge, -1); !errors.Is(err, revision.ErrInvalidExpression) {
		t.Fatalf("StepAncestor(~-1) = %v, want ErrInvalidExpression", err)
	}

	// Shallow boundary cuts parents on StepParent / StepAncestor even when parent is held.
	shR := shallow.WithBoundaries(store, []object.ID{cMerge.ID()})
	cMergeShallow, _ := shR.Object(ctx, cMerge.ID())
	if _, err := revision.StepParent(ctx, cMergeShallow.(object.Commit), 1); !errors.Is(err, revision.ErrUnknownRevision) {
		t.Fatalf("StepParent on shallow boundary = %v, want ErrUnknownRevision", err)
	}
	if _, err := revision.StepAncestor(ctx, cMergeShallow.(object.Commit), 1); !errors.Is(err, revision.ErrUnknownRevision) {
		t.Fatalf("StepAncestor on shallow boundary = %v, want ErrUnknownRevision", err)
	}

	// Absent promised parent returns *promisor.PromisedError rather than a walk cut!
	promID := mustHexID(t, object.SHA1, 0x99)
	store.markPromised(promID, "origin")
	graftProm := shallow.WithParentOverrides(store, map[object.ID][]object.ID{
		cMerge.ID(): {promID},
	})
	cMergeProm, _ := graftProm.Object(ctx, cMerge.ID())
	_, err := revision.StepParent(ctx, cMergeProm.(object.Commit), 1)
	var pe *promisor.PromisedError
	if !errors.As(err, &pe) || pe.ID != promID {
		t.Fatalf("StepParent(promised parent) = %v, want *promisor.PromisedError(%s)", err, promID)
	}
	if _, err := revision.StepAncestor(ctx, cMergeProm.(object.Commit), 1); !errors.As(err, &pe) || pe.ID != promID {
		t.Fatalf("StepAncestor(promised parent) = %v, want *promisor.PromisedError(%s)", err, promID)
	}

	// LookupTreePath & LookupTreePathWithPrefix & LookupTreeComponents.
	rootTree, err := cRoot.Tree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	emptyRes, err := revision.LookupTreePath(ctx, rootTree, "")
	if err != nil || emptyRes.ID != rootTree.ID() || emptyRes.Mode != object.ModeDir {
		t.Fatalf("LookupTreePath(\"\") = (%+v, %v)", emptyRes, err)
	}
	fileRes, err := revision.LookupTreePath(ctx, rootTree, "dir/sub/f.txt")
	if err != nil || fileRes.Mode != object.ModeRegular {
		t.Fatalf("LookupTreePath(file) = (%+v, %v)", fileRes, err)
	}
	dirRes, err := revision.LookupTreePath(ctx, rootTree, "dir/sub/")
	if err != nil || dirRes.Mode != object.ModeDir {
		t.Fatalf("LookupTreePath(dir/) = (%+v, %v)", dirRes, err)
	}
	for _, bad := range []string{"/", "dir//sub", "dir/sub//", "top.txt/", "missing.txt"} {
		if _, err := revision.LookupTreePath(ctx, rootTree, bad); !errors.Is(err, revision.ErrUnknownRevision) {
			t.Fatalf("LookupTreePath(%q) = %v, want ErrUnknownRevision", bad, err)
		}
	}
	// Prefix navigation ./ and ../ and root escape.
	relRes, err := revision.LookupTreePathWithPrefix(ctx, rootTree, "dir/sub", "../sub/./f.txt")
	if err != nil || relRes.ID != fileRes.ID {
		t.Fatalf("LookupTreePathWithPrefix(../sub/./f.txt) = (%+v, %v)", relRes, err)
	}
	relDirRes, err := revision.LookupTreePathWithPrefix(ctx, rootTree, "dir/sub", "./")
	if err != nil || relDirRes.ID != dirRes.ID || relDirRes.Mode != object.ModeDir {
		t.Fatalf("LookupTreePathWithPrefix(./) = (%+v, %v), want (%s, ModeDir)", relDirRes, err, dirRes.ID)
	}
	// Bare "." and ".." do not begin with "./" or "../" and must fail as OutsideRoot
	// even when a non-empty commandPrefix is supplied (REQ-revision-path-prefix).
	for _, prefix := range []string{"", "dir/sub"} {
		for _, dotPath := range []string{".", ".."} {
			if _, _, err := revision.ResolveTreePrefixPath(prefix, dotPath); !errors.Is(err, object.ErrOutsideRoot) {
				t.Fatalf("ResolveTreePrefixPath(%q, %q) = %v, want ErrOutsideRoot", prefix, dotPath, err)
			}
			if _, err := revision.LookupTreePathWithPrefix(ctx, rootTree, prefix, dotPath); !errors.Is(err, object.ErrOutsideRoot) {
				t.Fatalf("LookupTreePathWithPrefix(%q, %q) = %v, want ErrOutsideRoot", prefix, dotPath, err)
			}
		}
	}
	if _, err := revision.LookupTreePathWithPrefix(ctx, rootTree, "dir", "../../top.txt"); !errors.Is(err, object.ErrOutsideRoot) {
		t.Fatalf("LookupTreePathWithPrefix(escape) = %v, want ErrOutsideRoot", err)
	}
	if _, err := revision.LookupTreeComponents(ctx, rootTree, []string{".."}); !errors.Is(err, object.ErrOutsideRoot) {
		t.Fatalf("LookupTreeComponents([..]) = %v, want ErrOutsideRoot", err)
	}
}

func TestCanonicalCycle(t *testing.T) {
	t.Parallel()

	if got := revision.CanonicalCycle(nil); got != nil {
		t.Fatalf("CanonicalCycle(nil) = %v, want nil", got)
	}
	if got := revision.CanonicalCycle([]object.ID{}); got != nil {
		t.Fatalf("CanonicalCycle(empty) = %v, want nil", got)
	}
	id1 := mustParseSHA1(t, "1111111111111111111111111111111111111111")
	if got := revision.CanonicalCycle([]object.ID{id1}); len(got) != 2 || got[0] != id1 || got[1] != id1 {
		t.Fatalf("CanonicalCycle([id1]) = %v, want [id1, id1]", got)
	}
	id2 := mustParseSHA1(t, "2222222222222222222222222222222222222222")
	id3 := mustParseSHA1(t, "3333333333333333333333333333333333333333")
	got := revision.CanonicalCycle([]object.ID{id3, id1, id2})
	want := []object.ID{id1, id2, id3, id1}
	if len(got) != len(want) {
		t.Fatalf("CanonicalCycle len = %d, want %d (%v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("CanonicalCycle[%d] = %s, want %s", i, got[i], want[i])
		}
	}
}
