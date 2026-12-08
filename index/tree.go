package index

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
)

type formatStubReader struct {
	format object.Format
}

func (r formatStubReader) Format() object.Format {
	return r.format
}

func (r formatStubReader) Object(_ context.Context, id object.ID) (object.Object, error) {
	return nil, &object.MissingObjectError{ID: id}
}

// LoadTree replaces all entries of idx with the stage-0 leaf entries of t
// (carrying no cached stat fingerprints), clears `REUC`, and primes the `TREE`
// cache-tree hierarchy from t. If t is nil, idx is cleared to an empty index.
func (idx *Index) LoadTree(ctx context.Context, t object.Tree) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if idx == nil || !idx.format.Valid() {
		return &InvalidEntryError{Reason: "index has unset or invalid object format"}
	}
	if t == nil {
		idx.entries = nil
		idx.resolveUndo = nil
		idx.cacheTree = nil
		return nil
	}
	if t.Format() != idx.Format() {
		return &InvalidEntryError{
			Reason: fmt.Sprintf("tree format %v does not match index format %v", t.Format(), idx.Format()),
		}
	}

	var entries []Entry
	cacheRoot, err := collectTreeEntriesAndCache(ctx, t, "", idx.Format(), idx.validator, &entries)
	if err != nil {
		return err
	}
	slices.SortFunc(entries, func(a, b Entry) int {
		return CompareEntryKey(a.Path, a.Stage, b.Path, b.Stage)
	})
	idx.entries = entries
	idx.resolveUndo = nil
	idx.cacheTree = cacheRoot
	return nil
}

func collectTreeEntriesAndCache(
	ctx context.Context,
	t object.Tree,
	prefix string,
	format object.Format,
	validator EntryValidator,
	out *[]Entry,
) (*CacheTree, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	treeEntries, err := t.Entries(ctx)
	if err != nil {
		return nil, err
	}
	startCount := len(*out)
	node := &CacheTree{
		ID: t.ID(),
	}
	allChildrenVerified := true
	canonEntries := make([]object.Entry, 0, len(treeEntries))
	for _, te := range treeEntries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		fullPath := te.Name()
		if prefix != "" {
			fullPath = prefix + "/" + te.Name()
		}
		if te.Mode() == object.ModeDir {
			obj, ok := te.Object()
			if !ok || obj == nil {
				return nil, &InvalidEntryError{
					Path:   fullPath,
					Reason: "subtree entry has no bound object.Tree",
				}
			}
			subTree, ok := obj.(object.Tree)
			if !ok {
				return nil, &InvalidEntryError{
					Path:   fullPath,
					Reason: fmt.Sprintf("subtree entry target is %s, want tree", obj.Kind()),
				}
			}
			subCache, err := collectTreeEntriesAndCache(ctx, subTree, fullPath, format, validator, out)
			if err != nil {
				return nil, err
			}
			if !subCache.verified {
				allChildrenVerified = false
			}
			canonEntries = append(canonEntries, te)
			pos, _ := slices.BinarySearchFunc(node.Subtrees, te.Name(), func(s CacheTreeSubtree, target string) int {
				return CompareSubtreeName(s.Name, target)
			})
			node.Subtrees = slices.Insert(node.Subtrees, pos, CacheTreeSubtree{
				Name: te.Name(),
				Tree: subCache,
			})
			continue
		}

		e := Entry{
			Path:  fullPath,
			Mode:  te.Mode(),
			ID:    te.TargetID(),
			Stage: StageMerged,
		}
		if err := ValidateEntry(e, format, false, validator); err != nil {
			return nil, err
		}
		if te.Mode() == object.ModeGitlink {
			ge, gErr := object.NewGitlink(format, te.Name(), te.TargetID())
			if gErr == nil {
				canonEntries = append(canonEntries, ge)
			} else {
				allChildrenVerified = false
			}
		} else if _, hasObj := te.Object(); hasObj {
			canonEntries = append(canonEntries, te)
		} else if lazyLeaf, lErr := object.NewLazyObject(te.TargetID(), object.KindBlob, nil, formatStubReader{format: format}); lErr == nil {
			if le, eErr := object.NewEntry(te.Name(), te.Mode(), lazyLeaf); eErr == nil {
				canonEntries = append(canonEntries, le)
			} else {
				allChildrenVerified = false
			}
		} else {
			allChildrenVerified = false
		}
		*out = append(*out, e)
	}
	node.EntryCount = len(*out) - startCount
	if allChildrenVerified && (prefix == "" || node.EntryCount > 0) && len(canonEntries) == len(treeEntries) {
		ordered := true
		for i := 1; i < len(canonEntries); i++ {
			a, b := canonEntries[i-1], canonEntries[i]
			aKey, bKey := a.Name(), b.Name()
			if a.Mode() == object.ModeDir {
				aKey += "/"
			}
			if b.Mode() == object.ModeDir {
				bKey += "/"
			}
			if aKey >= bKey {
				ordered = false
				break
			}
		}
		if ordered {
			if canonTree, cErr := object.NewTree(ctx, format, canonEntries); cErr == nil && canonTree.ID() == t.ID() {
				node.verified = true
			}
		}
	}
	return node, nil
}

// ResetPaths resets all paths in idx selected by match (or all paths when match
// is nil) to their entries in t (or removes them when absent from t), clearing
// fingerprints only on entries that changed while preserving fingerprints on
// unchanged entries and entries outside match.
func (idx *Index) ResetPaths(ctx context.Context, t object.Tree, match func(path string) bool) (MutationResult, error) {
	if err := ctx.Err(); err != nil {
		return MutationResult{}, err
	}
	if idx == nil || !idx.format.Valid() {
		return MutationResult{}, &InvalidEntryError{Reason: "index has unset or invalid object format"}
	}
	if match == nil {
		match = func(string) bool { return true }
	}
	var treeEntries []Entry
	if t != nil {
		if t.Format() != idx.Format() {
			return MutationResult{}, &InvalidEntryError{
				Reason: fmt.Sprintf("tree format %v does not match index format %v", t.Format(), idx.Format()),
			}
		}
		if _, err := collectTreeEntriesAndCache(ctx, t, "", idx.Format(), idx.validator, &treeEntries); err != nil {
			return MutationResult{}, err
		}
	}
	treeByPath := make(map[string]Entry, len(treeEntries))
	for _, te := range treeEntries {
		treeByPath[te.Path] = te
	}

	work := idx.Clone()

	// Collect all existing index paths selected by match that are absent from t.
	var toRemove []string
	var lastPath string
	for _, existing := range work.entries {
		if existing.Path == lastPath {
			continue
		}
		lastPath = existing.Path
		if !match(existing.Path) {
			continue
		}
		if _, inTree := treeByPath[existing.Path]; !inTree {
			toRemove = append(toRemove, existing.Path)
		}
	}

	var res MutationResult
	for _, p := range toRemove {
		if work.removeAllAtPath(p, true) {
			res.Removed = append(res.Removed, p)
		}
	}

	var toSet []Entry
	for _, te := range treeEntries {
		if !match(te.Path) {
			continue
		}
		existingAtPath := work.PathEntries(te.Path)
		if len(existingAtPath) == 1 &&
			existingAtPath[0].Stage == StageMerged &&
			existingAtPath[0].Mode == te.Mode &&
			existingAtPath[0].ID == te.ID &&
			!existingAtPath[0].Flags.IntentToAdd {
			// Unchanged entry: keep existing Stat fingerprint and flags.
			continue
		}
		toSet = append(toSet, te)
	}
	if len(toSet) > 0 {
		subRes, err := work.SetBatch(toSet, SetOptions{ReplaceDirectoryFile: false})
		if err != nil {
			return MutationResult{}, err
		}
		res.Added = append(res.Added, subRes.Added...)
		res.Updated = append(res.Updated, subRes.Updated...)
		res.Removed = append(res.Removed, subRes.Removed...)
	}

	*idx = *work
	slices.Sort(res.Added)
	res.Added = slices.Compact(res.Added)
	slices.Sort(res.Updated)
	res.Updated = slices.Compact(res.Updated)
	slices.Sort(res.Removed)
	res.Removed = slices.Compact(res.Removed)
	return res, nil
}

func spanHasITA(itaIndices []int, start, end int) bool {
	if len(itaIndices) == 0 || start >= end {
		return false
	}
	pos, _ := slices.BinarySearch(itaIndices, start)
	return pos < len(itaIndices) && itaIndices[pos] < end
}

// BuildTree builds the index tree from all settled stage-0 entries that do not
// carry `IntentToAdd`, persists the root tree and all subtrees to p via
// `p.Persist(ctx, rootTree)`, updates the index's `TREE` cache-tree extension,
// and returns the root [object.Tree].
//
// If idx contains any conflicted path (stages 1..3), BuildTree fails with
// [ErrUnmerged] carrying the conflicted paths.
func (idx *Index) BuildTree(ctx context.Context, p object.Persister) (object.Tree, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p == nil {
		return nil, &InvalidOptionError{Field: "Persister", Reason: "nil object.Persister"}
	}
	if idx == nil || !idx.format.Valid() {
		return nil, &InvalidEntryError{Reason: "index has unset or invalid object format"}
	}
	format := idx.Format()
	if f, ok := object.UnwrapAs[object.Formatter](p); ok && f.Format().Valid() && f.Format() != format {
		return nil, &object.FormatMismatchError{
			Expected: format,
			Actual:   f.Format(),
		}
	}

	var conflicted []string
	var lastConflicted string
	var itaIndices []int
	for i, e := range idx.entries {
		if e.Stage != StageMerged {
			if e.Path != lastConflicted {
				conflicted = append(conflicted, e.Path)
				lastConflicted = e.Path
			}
			continue
		}
		if e.Flags.IntentToAdd {
			itaIndices = append(itaIndices, i)
		}
	}
	if len(conflicted) > 0 {
		return nil, &UnmergedError{
			Path:   conflicted[0],
			Reason: fmt.Sprintf("unmerged paths: %s", strings.Join(conflicted, ", ")),
		}
	}

	reader, hasReader := object.UnwrapAs[object.Reader](p)
	if !hasReader {
		reader = formatStubReader{format: format}
	}
	checker, hasChecker := object.UnwrapAs[object.Checker](p)
	canReuseCached := hasReader && hasChecker
	emptyTreeID := format.EmptyTreeID()

	var buildSubtree func(start, end, prefixOffset int, oldCache *CacheTree, isRoot bool) (object.Tree, *CacheTree, error)
	buildSubtree = func(start, end, prefixOffset int, oldCache *CacheTree, isRoot bool) (object.Tree, *CacheTree, error) {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		hasDirectOrDescendantITA := spanHasITA(itaIndices, start, end)
		if !hasDirectOrDescendantITA &&
			canReuseCached &&
			oldCache != nil &&
			oldCache.verified &&
			oldCache.EntryCount == (end-start) &&
			oldCache.ID.IsSet() &&
			!oldCache.ID.IsAbsent() {
			held, err := checker.Has(ctx, oldCache.ID)
			if err != nil {
				return nil, nil, err
			}
			if held {
				if isRoot {
					rootObj, err := reader.Object(ctx, oldCache.ID)
					if err != nil {
						return nil, nil, err
					}
					rootTree, ok := rootObj.(object.Tree)
					if !ok {
						return nil, nil, &object.UnexpectedObjectTypeError{
							ID:       oldCache.ID,
							Expected: object.KindTree,
							Actual:   rootObj.Kind(),
						}
					}
					return rootTree, CloneCacheTree(oldCache), nil
				}
				lazyObj, err := object.NewLazyObject(oldCache.ID, object.KindTree, nil, reader)
				if err != nil {
					return nil, nil, err
				}
				return lazyObj.(object.Tree), CloneCacheTree(oldCache), nil
			}
		}

		var treeEntries []object.Entry
		var subtrees []CacheTreeSubtree
		totalEntryCount := 0
		hasAnyITA := false

		for i := start; i < end; {
			e := idx.entries[i]
			rel := e.Path[prefixOffset:]
			slash := strings.IndexByte(rel, '/')

			if slash < 0 || slash == len(rel)-1 {
				i++
				if e.Flags.IntentToAdd {
					hasAnyITA = true
					continue
				}
				comp := rel
				if slash >= 0 {
					comp = rel[:slash]
				}
				if e.Mode == object.ModeDir {
					if e.ID == emptyTreeID {
						return nil, nil, &object.InvalidObjectError{
							ID:     e.ID,
							Check:  "badTree",
							Field:  e.Path,
							Detail: "empty subtree entry is not permitted",
						}
					}
					var subTree object.Tree
					if hasReader {
						subObj, err := reader.Object(ctx, e.ID)
						if err != nil {
							return nil, nil, err
						}
						var ok bool
						subTree, ok = subObj.(object.Tree)
						if !ok {
							return nil, nil, &object.UnexpectedObjectTypeError{
								ID:       e.ID,
								Expected: object.KindTree,
								Actual:   subObj.Kind(),
							}
						}
					} else {
						lazySub, err := object.NewLazyObject(e.ID, object.KindTree, nil, reader)
						if err != nil {
							return nil, nil, err
						}
						subTree = lazySub.(object.Tree)
					}
					te, err := object.NewEntry(comp, object.ModeDir, subTree)
					if err != nil {
						return nil, nil, err
					}
					treeEntries = append(treeEntries, te)
					subtrees = append(subtrees, CacheTreeSubtree{
						Name: comp,
						Tree: &CacheTree{
							EntryCount: 1,
							ID:         e.ID,
							verified:   true,
						},
					})
					totalEntryCount++
					continue
				}

				te, err := indexLeafEntryToTreeEntry(e, comp, format, reader)
				if err != nil {
					return nil, nil, err
				}
				treeEntries = append(treeEntries, te)
				totalEntryCount++
				continue
			}

			comp := rel[:slash]
			nextOffset := prefixOffset + slash + 1
			subPrefix := e.Path[:nextOffset]
			j := i + 1
			for j < end && strings.HasPrefix(idx.entries[j].Path, subPrefix) {
				j++
			}

			var oldSubCache *CacheTree
			if oldCache != nil {
				if pos, found := findCacheSubtree(oldCache.Subtrees, comp); found {
					oldSubCache = oldCache.Subtrees[pos].Tree
				}
			}

			subTree, subCache, err := buildSubtree(i, j, nextOffset, oldSubCache, false)
			if err != nil {
				return nil, nil, err
			}
			i = j

			if subTree == nil {
				hasAnyITA = true
				continue
			}
			te, err := object.NewEntry(comp, object.ModeDir, subTree)
			if err != nil {
				return nil, nil, err
			}
			treeEntries = append(treeEntries, te)
			if subCache != nil {
				subtrees = append(subtrees, CacheTreeSubtree{
					Name: comp,
					Tree: subCache,
				})
				if subCache.EntryCount < 0 {
					hasAnyITA = true
				} else {
					totalEntryCount += subCache.EntryCount
				}
			}
		}

		if len(treeEntries) == 0 && !isRoot {
			return nil, nil, nil
		}
		if len(subtrees) > 1 {
			slices.SortFunc(subtrees, func(a, b CacheTreeSubtree) int {
				return CompareSubtreeName(a.Name, b.Name)
			})
		}

		builtTree, err := object.NewTree(ctx, format, treeEntries)
		if err != nil {
			return nil, nil, err
		}
		var cacheNode *CacheTree
		if hasAnyITA {
			cacheNode = &CacheTree{
				EntryCount: -1,
				Subtrees:   subtrees,
			}
		} else {
			cacheNode = &CacheTree{
				EntryCount: totalEntryCount,
				ID:         builtTree.ID(),
				Subtrees:   subtrees,
				verified:   true,
			}
		}
		return builtTree, cacheNode, nil
	}

	rootTree, cacheRoot, err := buildSubtree(0, len(idx.entries), 0, idx.cacheTree, true)
	if err != nil {
		return nil, err
	}
	if err := p.Persist(ctx, rootTree); err != nil {
		return nil, err
	}
	idx.cacheTree = cacheRoot
	return rootTree, nil
}

func indexLeafEntryToTreeEntry(e Entry, name string, format object.Format, reader object.Reader) (object.Entry, error) {
	if e.Mode == object.ModeGitlink {
		return object.NewGitlink(format, name, e.ID)
	}
	lazyBlob, err := object.NewLazyObject(e.ID, object.KindBlob, nil, reader)
	if err != nil {
		return nil, err
	}
	return object.NewEntry(name, e.Mode, lazyBlob)
}
