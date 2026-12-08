package index

import (
	"cmp"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
)

// CacheTree represents a node in the `TREE` cache-tree extension hierarchy.
//
// An EntryCount < 0 indicates that the node has been invalidated by an index
// entry mutation; when EntryCount >= 0, ID holds the cached tree object ID and
// EntryCount is the number of stage-0 non-intent-to-add index entries covered
// by this subtree.
type CacheTree struct {
	EntryCount int
	ID         object.ID
	Subtrees   []CacheTreeSubtree
	verified   bool
}

// CacheTreeSubtree associates a single path component Name with its child
// [*CacheTree].
type CacheTreeSubtree struct {
	Name string
	Tree *CacheTree
}

// Verified reports whether ct holds a non-invalidated tree ID that was
// computed or verified in-memory rather than decoded unverified from wire bytes.
func (ct *CacheTree) Verified() bool {
	return ct != nil && ct.verified && ct.EntryCount >= 0 && ct.ID.IsSet() && !ct.ID.IsAbsent()
}

// NewCacheTree returns a newly allocated root [CacheTree] in the invalidated
// state (`EntryCount: -1`).
func NewCacheTree() *CacheTree {
	return &CacheTree{EntryCount: -1}
}

// CloneCacheTree returns a deep copy of root.
func CloneCacheTree(root *CacheTree) *CacheTree {
	if root == nil {
		return nil
	}
	cp := &CacheTree{
		EntryCount: root.EntryCount,
		ID:         root.ID,
		verified:   root.verified,
	}
	if len(root.Subtrees) > 0 {
		cp.Subtrees = make([]CacheTreeSubtree, len(root.Subtrees))
		for i, sub := range root.Subtrees {
			cp.Subtrees[i] = CacheTreeSubtree{
				Name: sub.Name,
				Tree: CloneCacheTree(sub.Tree),
			}
		}
	}
	return cp
}

func cloneUnverifiedCacheTree(root *CacheTree) *CacheTree {
	if root == nil {
		return nil
	}
	cp := &CacheTree{
		EntryCount: root.EntryCount,
		ID:         root.ID,
	}
	if len(root.Subtrees) > 0 {
		cp.Subtrees = make([]CacheTreeSubtree, len(root.Subtrees))
		for i, sub := range root.Subtrees {
			cp.Subtrees[i] = CacheTreeSubtree{
				Name: sub.Name,
				Tree: cloneUnverifiedCacheTree(sub.Tree),
			}
		}
	}
	return cp
}

// CompareSubtreeName compares two immediate directory component names in
// cache-tree subtree order: shorter byte length first, then unsigned
// byte-lexicographical order.
func CompareSubtreeName(a, b string) int {
	if len(a) != len(b) {
		return cmp.Compare(len(a), len(b))
	}
	return strings.Compare(a, b)
}

// InvalidateCacheTreePath invalidates root and every ancestor subtree along
// path (`EntryCount = -1`), removing the leaf component's subtree if one
// existed.
func InvalidateCacheTreePath(root *CacheTree, path string) bool {
	if root == nil {
		return false
	}
	path = strings.TrimSuffix(path, "/")
	root.EntryCount = -1
	root.ID = object.ID{}
	root.verified = false

	slashIdx := strings.IndexByte(path, '/')
	if slashIdx < 0 {
		pos, found := slices.BinarySearchFunc(root.Subtrees, path, func(sub CacheTreeSubtree, target string) int {
			return CompareSubtreeName(sub.Name, target)
		})
		if found {
			root.Subtrees = slices.Delete(root.Subtrees, pos, pos+1)
		}
		return true
	}

	comp := path[:slashIdx]
	rest := path[slashIdx+1:]
	pos, found := slices.BinarySearchFunc(root.Subtrees, comp, func(sub CacheTreeSubtree, target string) int {
		return CompareSubtreeName(sub.Name, target)
	})
	if found && root.Subtrees[pos].Tree != nil {
		InvalidateCacheTreePath(root.Subtrees[pos].Tree, rest)
	}
	return true
}

// CacheTreeHasValidNode reports whether root or any of its descendant subtrees
// holds a valid cached tree (`EntryCount >= 0` and non-zero ID).
func CacheTreeHasValidNode(root *CacheTree) bool {
	if root == nil {
		return false
	}
	if root.EntryCount >= 0 && root.ID.IsSet() && !root.ID.IsAbsent() {
		return true
	}
	for _, sub := range root.Subtrees {
		if CacheTreeHasValidNode(sub.Tree) {
			return true
		}
	}
	return false
}

// PruneInvalidCacheTree returns a deep copy of ct retaining valid nodes
// (`EntryCount >= 0` and non-zero ID) and invalidated ancestor containers
// (`EntryCount == -1`) that still hold at least one valid descendant subtree,
// or nil if neither ct nor any descendant is valid.
func PruneInvalidCacheTree(ct *CacheTree) *CacheTree {
	if ct == nil {
		return nil
	}
	var subs []CacheTreeSubtree
	for _, sub := range ct.Subtrees {
		if child := PruneInvalidCacheTree(sub.Tree); child != nil {
			subs = append(subs, CacheTreeSubtree{
				Name: sub.Name,
				Tree: child,
			})
		}
	}
	validSelf := ct.EntryCount >= 0 && ct.ID.IsSet() && !ct.ID.IsAbsent()
	if !validSelf {
		if len(subs) == 0 {
			return nil
		}
		return &CacheTree{
			EntryCount: -1,
			Subtrees:   subs,
		}
	}
	return &CacheTree{
		EntryCount: ct.EntryCount,
		ID:         ct.ID,
		Subtrees:   subs,
		verified:   ct.verified,
	}
}

// PruneCacheTree prunes invalidated or absent [CacheTree] nodes on idx in place
// while preserving internal verification state on surviving nodes.
func (idx *Index) PruneCacheTree() {
	if idx == nil {
		return
	}
	idx.cacheTree = PruneInvalidCacheTree(idx.cacheTree)
}

func findCacheSubtree(subs []CacheTreeSubtree, name string) (int, bool) {
	return slices.BinarySearchFunc(subs, name, func(sub CacheTreeSubtree, target string) int {
		return CompareSubtreeName(sub.Name, target)
	})
}

// expandSparseCacheTree replaces a collapsed 1-entry sparse-directory node at
// prefix (no trailing slash) with its expanded subCache and updates valid
// ancestor EntryCounts by len(expanded)-1.
func expandSparseCacheTree(root *CacheTree, prefix string, subCache *CacheTree) {
	if root == nil || prefix == "" {
		return
	}
	if subCache == nil || subCache.EntryCount <= 0 {
		InvalidateCacheTreePath(root, prefix)
		return
	}

	parts := strings.Split(prefix, "/")
	cur := root
	for i, seg := range parts {
		pos, found := findCacheSubtree(cur.Subtrees, seg)
		if cur.EntryCount >= 0 {
			if !found || cur.Subtrees[pos].Tree == nil {
				InvalidateCacheTreePath(root, prefix)
				break
			}
			child := cur.Subtrees[pos].Tree
			if i < len(parts)-1 {
				if child.EntryCount < 0 {
					InvalidateCacheTreePath(root, prefix)
					break
				}
			} else if child.EntryCount != 1 || child.ID != subCache.ID {
				InvalidateCacheTreePath(root, prefix)
				break
			}
		}
		if !found || cur.Subtrees[pos].Tree == nil {
			break
		}
		cur = cur.Subtrees[pos].Tree
	}

	delta := subCache.EntryCount - 1
	cur = root
	if cur.EntryCount >= 0 {
		cur.EntryCount += delta
	}
	for _, seg := range parts[:len(parts)-1] {
		pos, found := findCacheSubtree(cur.Subtrees, seg)
		if !found {
			cur.Subtrees = slices.Insert(cur.Subtrees, pos, CacheTreeSubtree{
				Name: seg,
				Tree: &CacheTree{EntryCount: -1},
			})
		} else if cur.Subtrees[pos].Tree == nil {
			cur.Subtrees[pos].Tree = &CacheTree{EntryCount: -1}
		}
		cur = cur.Subtrees[pos].Tree
		if cur.EntryCount >= 0 {
			cur.EntryCount += delta
		}
	}
	last := parts[len(parts)-1]
	pos, found := findCacheSubtree(cur.Subtrees, last)
	clonedSub := CloneCacheTree(subCache)
	if found {
		cur.Subtrees[pos].Tree = clonedSub
	} else {
		cur.Subtrees = slices.Insert(cur.Subtrees, pos, CacheTreeSubtree{
			Name: last,
			Tree: clonedSub,
		})
	}
}
