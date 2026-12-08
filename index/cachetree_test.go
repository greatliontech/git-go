package index

import (
	"testing"

	"github.com/greatliontech/git-go/object"
)

func TestCacheTreeSubtreeOrderInvalidationAndPrune(t *testing.T) {
	t.Parallel()

	// CompareSubtreeName orders by length first, then byte-lexicographically.
	if CompareSubtreeName("z", "aa") >= 0 {
		t.Fatalf("expected 'z' (len 1) < 'aa' (len 2)")
	}
	if CompareSubtreeName("aa", "z") <= 0 {
		t.Fatalf("expected 'aa' (len 2) > 'z' (len 1)")
	}
	if CompareSubtreeName("ab", "ac") >= 0 {
		t.Fatalf("expected 'ab' < 'ac'")
	}

	idRoot := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	idSubZ := mustID(t, object.SHA1, "2222222222222222222222222222222222222222")
	idSubBB := mustID(t, object.SHA1, "3333333333333333333333333333333333333333")
	idNested := mustID(t, object.SHA1, "4444444444444444444444444444444444444444")

	// Canonical CompareSubtreeName order: "z" (len 1) before "bb" (len 2).
	root := &CacheTree{
		EntryCount: 5,
		ID:         idRoot,
		Subtrees: []CacheTreeSubtree{
			{
				Name: "z",
				Tree: &CacheTree{
					EntryCount: 2,
					ID:         idSubZ,
					Subtrees: []CacheTreeSubtree{
						{
							Name: "sub",
							Tree: &CacheTree{
								EntryCount: 1,
								ID:         idNested,
							},
						},
					},
				},
			},
			{
				Name: "bb",
				Tree: &CacheTree{
					EntryCount: 2,
					ID:         idSubBB,
				},
			},
		},
	}

	if !CacheTreeHasValidNode(root) {
		t.Fatalf("expected CacheTreeHasValidNode(root) == true")
	}

	cloned := CloneCacheTree(root)
	if !InvalidateCacheTreePath(cloned, "z/sub/file.txt") {
		t.Fatalf("InvalidateCacheTreePath returned false")
	}
	if cloned.EntryCount != -1 || cloned.Subtrees[0].Tree.EntryCount != -1 || cloned.Subtrees[0].Tree.Subtrees[0].Tree.EntryCount != -1 {
		t.Fatalf("expected root, 'z', and 'z/sub' to be invalidated: %+v", cloned)
	}
	// Original root must remain unmodified by mutating cloned.
	if root.EntryCount != 5 || root.Subtrees[0].Tree.EntryCount != 2 {
		t.Fatalf("CloneCacheTree was not independent: %+v", root)
	}
	// Sibling "bb" remains valid!
	if cloned.Subtrees[1].Tree.EntryCount != 2 || !CacheTreeHasValidNode(cloned) {
		t.Fatalf("expected sibling 'bb' to remain valid")
	}
	// Invalidated root retains valid sibling subtree "bb" while pruning fully invalidated "z".
	prunedPartial := PruneInvalidCacheTree(cloned)
	if prunedPartial == nil || prunedPartial.EntryCount != -1 || len(prunedPartial.Subtrees) != 1 {
		t.Fatalf("expected PruneInvalidCacheTree on partially invalidated root to retain 1 valid subtree under -1 root, got %+v", prunedPartial)
	}
	if prunedPartial.Subtrees[0].Name != "bb" || prunedPartial.Subtrees[0].Tree.EntryCount != 2 || prunedPartial.Subtrees[0].Tree.ID != idSubBB {
		t.Fatalf("unexpected retained subtree in PruneInvalidCacheTree: %+v", prunedPartial.Subtrees[0])
	}

	// Invalidating a direct child directory name removes that subtree entry.
	InvalidateCacheTreePath(cloned, "bb")
	if len(cloned.Subtrees) != 1 || CacheTreeHasValidNode(cloned) {
		t.Fatalf("expected 'bb' subtree to be removed and no valid nodes remaining: %+v", cloned.Subtrees)
	}
	if got := PruneInvalidCacheTree(cloned); got != nil {
		t.Fatalf("expected PruneInvalidCacheTree with no valid nodes remaining to return nil, got %+v", got)
	}

	// PruneInvalidCacheTree on a valid root with mixed valid, invalidated, zero-OID, and nil children.
	mixed := &CacheTree{
		EntryCount: 4,
		ID:         idRoot,
		Subtrees: []CacheTreeSubtree{
			{Name: "nil", Tree: nil},
			{Name: "inv", Tree: &CacheTree{EntryCount: -1, ID: idSubZ}},
			{Name: "zero", Tree: &CacheTree{EntryCount: 1, ID: object.ID{}}},
			{
				Name: "keep",
				Tree: &CacheTree{
					EntryCount: 2,
					ID:         idSubBB,
					Subtrees: []CacheTreeSubtree{
						{Name: "badchild", Tree: &CacheTree{EntryCount: -1}},
						{Name: "goodchild", Tree: &CacheTree{EntryCount: 1, ID: idNested}},
					},
				},
			},
		},
	}
	pruned := PruneInvalidCacheTree(mixed)
	if pruned == nil || pruned.EntryCount != 4 || pruned.ID != idRoot || len(pruned.Subtrees) != 1 {
		t.Fatalf("PruneInvalidCacheTree(mixed) = %+v", pruned)
	}
	if pruned.Subtrees[0].Name != "keep" || len(pruned.Subtrees[0].Tree.Subtrees) != 1 || pruned.Subtrees[0].Tree.Subtrees[0].Name != "goodchild" {
		t.Fatalf("PruneInvalidCacheTree(mixed) child subtrees = %+v", pruned.Subtrees[0].Tree)
	}
	// Mutating pruned must not mutate mixed.
	pruned.Subtrees[0].Tree.EntryCount = -1
	if mixed.Subtrees[3].Tree.EntryCount != 2 {
		t.Fatalf("PruneInvalidCacheTree did not return an independent copy")
	}

	// Nil / zero-ID root cases.
	if PruneInvalidCacheTree(nil) != nil {
		t.Fatalf("PruneInvalidCacheTree(nil) != nil")
	}
	if PruneInvalidCacheTree(&CacheTree{EntryCount: 0, ID: object.ID{}}) != nil {
		t.Fatalf("PruneInvalidCacheTree(zero ID) != nil")
	}
	if InvalidateCacheTreePath(nil, "a") || CacheTreeHasValidNode(nil) || CloneCacheTree(nil) != nil {
		t.Fatalf("nil CacheTree helpers failed")
	}
	if nt := NewCacheTree(); nt.EntryCount != -1 || nt.Verified() {
		t.Fatalf("NewCacheTree() = (EntryCount=%d, Verified=%v), want (-1, false)", nt.EntryCount, nt.Verified())
	}
	var nilCT *CacheTree
	if nilCT.Verified() {
		t.Fatal("nil *CacheTree must not report Verified()")
	}
	if root.Verified() {
		t.Fatal("hand-constructed CacheTree literal must report Verified() == false")
	}
	verifiedNode := &CacheTree{EntryCount: 1, ID: idRoot, verified: true}
	if !verifiedNode.Verified() || !CloneCacheTree(verifiedNode).Verified() {
		t.Fatal("verified CacheTree and CloneCacheTree must preserve Verified() == true")
	}
	if cloneUnverifiedCacheTree(verifiedNode).Verified() {
		t.Fatal("cloneUnverifiedCacheTree must strip verified bit")
	}
	InvalidateCacheTreePath(verifiedNode, "a.txt")
	if verifiedNode.Verified() {
		t.Fatal("invalidated CacheTree must report Verified() == false")
	}
}
