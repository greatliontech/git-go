package index

import (
	"strings"

	"github.com/greatliontech/git-go/object"
)

// ObjectRoot represents an object root extracted from an [*Index] snapshot's
// entries or cache-tree extension for reachability traversal.
type ObjectRoot struct {
	ID   object.ID
	Kind object.Kind
	Mode object.Mode
	Path string
}

// CollectObjectRoots gathers every non-submodule entry (across all stages 0..3,
// including sparse-directory entries as [object.KindTree]) and every valid
// [CacheTree] node (`EntryCount >= 0` with a non-zero recorded ID) from each
// non-nil snapshot in supplied order.
func CollectObjectRoots(snapshots ...*Index) []ObjectRoot {
	var out []ObjectRoot
	for _, snap := range snapshots {
		if snap == nil {
			continue
		}
		for _, e := range snap.entries {
			if e.Mode == object.ModeGitlink || !e.ID.IsSet() || e.ID.IsNull() {
				continue
			}
			if e.Mode == object.ModeDir {
				out = append(out, ObjectRoot{
					ID:   e.ID,
					Kind: object.KindTree,
					Mode: object.ModeDir,
					Path: strings.TrimSuffix(e.Path, "/"),
				})
				continue
			}
			out = append(out, ObjectRoot{
				ID:   e.ID,
				Kind: object.KindBlob,
				Mode: e.Mode,
				Path: e.Path,
			})
		}
		collectCacheTreeRoots(snap.cacheTree, "", &out)
	}
	return out
}

func collectCacheTreeRoots(node *CacheTree, path string, out *[]ObjectRoot) {
	if node == nil {
		return
	}
	if node.EntryCount >= 0 && node.ID.IsSet() && !node.ID.IsNull() {
		*out = append(*out, ObjectRoot{
			ID:   node.ID,
			Kind: object.KindTree,
			Mode: object.ModeDir,
			Path: path,
		})
	}
	for _, sub := range node.Subtrees {
		if sub.Tree == nil {
			continue
		}
		childPath := sub.Name
		if path != "" {
			childPath = path + "/" + sub.Name
		}
		collectCacheTreeRoots(sub.Tree, childPath, out)
	}
}
