package object

import (
	"cmp"
	"context"
	"errors"
	"strings"

	"github.com/greatliontech/git-go/lib/opt"
)

// PathEntry describes a non-directory leaf tree entry to write at Path in [PutPaths].
type PathEntry struct {
	Path  string
	Entry Entry
}

// NewPathEntry constructs a [PathEntry] for a non-directory, non-gitlink leaf
// object at path, deriving the leaf entry name from path's final slash-separated
// component.
func NewPathEntry(path string, mode Mode, target Object) (PathEntry, error) {
	if target != nil {
		if !target.Format().Valid() {
			return PathEntry{}, &InvalidIDError{Format: target.Format()}
		}
		if err := checkFormatMatch(target.Format(), target.ID().Format(), target.ID()); err != nil {
			return PathEntry{}, err
		}
	}
	parts, err := validateTreePathComponents(path)
	if err != nil {
		return PathEntry{}, err
	}
	if !mode.Valid() || mode == ModeDir || mode == ModeGitlink {
		return PathEntry{}, newSingleInvalidError("badFilemode", "mode")
	}
	ent, err := NewEntry(parts[len(parts)-1], mode, target)
	if err != nil {
		return PathEntry{}, err
	}
	return PathEntry{Path: path, Entry: ent}, nil
}

// MustNewPathEntry is like [NewPathEntry] but panics if construction fails.
func MustNewPathEntry(path string, mode Mode, target Object) PathEntry {
	pe, err := NewPathEntry(path, mode, target)
	if err != nil {
		panic(err)
	}
	return pe
}

// NewGitlinkPathEntry constructs a [PathEntry] for a submodule gitlink (`160000`)
// at path, deriving the leaf entry name from path's final slash-separated component.
func NewGitlinkPathEntry(format Format, path string, target ID) (PathEntry, error) {
	if !format.Valid() {
		return PathEntry{}, &InvalidIDError{Format: format}
	}
	if err := checkFormatMatch(format, target.Format(), target); err != nil {
		return PathEntry{}, err
	}
	parts, err := validateTreePathComponents(path)
	if err != nil {
		return PathEntry{}, err
	}
	ent, err := NewGitlink(format, parts[len(parts)-1], target)
	if err != nil {
		return PathEntry{}, err
	}
	return PathEntry{Path: path, Entry: ent}, nil
}

// MustNewGitlinkPathEntry is like [NewGitlinkPathEntry] but panics if construction fails.
func MustNewGitlinkPathEntry(format Format, path string, target ID) PathEntry {
	pe, err := NewGitlinkPathEntry(format, path, target)
	if err != nil {
		panic(err)
	}
	return pe
}

// TreeEdit describes a single path addition, replacement, or deletion in [ModifyTree].
type TreeEdit struct {
	Path   string
	Delete bool
	Entry  Entry
}

// NewTreeEdit constructs a non-deleting [TreeEdit] for a leaf object (or a
// non-empty [Tree] when mode is [ModeDir]) at path.
func NewTreeEdit(path string, mode Mode, target Object) (TreeEdit, error) {
	if mode == ModeDir {
		if target != nil {
			if !target.Format().Valid() {
				return TreeEdit{}, &InvalidIDError{Format: target.Format()}
			}
			if err := checkFormatMatch(target.Format(), target.ID().Format(), target.ID()); err != nil {
				return TreeEdit{}, err
			}
		}
		parts, err := validateTreePathComponents(path)
		if err != nil {
			return TreeEdit{}, err
		}
		if target == nil {
			return TreeEdit{}, newSingleInvalidError("badTree", parts[len(parts)-1])
		}
		subTree, err := asTree(target)
		if err != nil {
			return TreeEdit{}, err
		}
		return NewSubtreeEdit(path, subTree)
	}
	pe, err := NewPathEntry(path, mode, target)
	if err != nil {
		return TreeEdit{}, err
	}
	return TreeEdit{Path: pe.Path, Entry: pe.Entry}, nil
}

// MustNewTreeEdit is like [NewTreeEdit] but panics if construction fails.
func MustNewTreeEdit(path string, mode Mode, target Object) TreeEdit {
	te, err := NewTreeEdit(path, mode, target)
	if err != nil {
		panic(err)
	}
	return te
}

// NewSubtreeEdit constructs a non-deleting [TreeEdit] splicing a non-empty
// [Tree] directly at path (`040000`) without reading or rebuilding target's
// entries during [ModifyTree]. Empty subtrees are rejected as invalid non-root
// directory entries.
func NewSubtreeEdit(path string, target Tree) (TreeEdit, error) {
	if target != nil {
		if !target.Format().Valid() {
			return TreeEdit{}, &InvalidIDError{Format: target.Format()}
		}
		if err := checkFormatMatch(target.Format(), target.ID().Format(), target.ID()); err != nil {
			return TreeEdit{}, err
		}
		if _, err := asTree(target); err != nil {
			return TreeEdit{}, err
		}
	}
	parts, err := validateTreePathComponents(path)
	if err != nil {
		return TreeEdit{}, err
	}
	comp := parts[len(parts)-1]
	if target == nil {
		return TreeEdit{}, newSingleInvalidError("badTree", comp)
	}
	ent, err := NewEntry(comp, ModeDir, target)
	if err != nil {
		return TreeEdit{}, err
	}
	if IsEmptyTree(ent.TargetID()) {
		return TreeEdit{}, newSingleInvalidError("badTree", comp)
	}
	return TreeEdit{Path: path, Entry: ent}, nil
}

// MustNewSubtreeEdit is like [NewSubtreeEdit] but panics if construction fails.
func MustNewSubtreeEdit(path string, target Tree) TreeEdit {
	te, err := NewSubtreeEdit(path, target)
	if err != nil {
		panic(err)
	}
	return te
}

// NewGitlinkTreeEdit constructs a non-deleting [TreeEdit] for a submodule
// gitlink (`160000`) at path.
func NewGitlinkTreeEdit(format Format, path string, target ID) (TreeEdit, error) {
	pe, err := NewGitlinkPathEntry(format, path, target)
	if err != nil {
		return TreeEdit{}, err
	}
	return TreeEdit{Path: pe.Path, Entry: pe.Entry}, nil
}

// MustNewGitlinkTreeEdit is like [NewGitlinkTreeEdit] but panics if construction fails.
func MustNewGitlinkTreeEdit(format Format, path string, target ID) TreeEdit {
	te, err := NewGitlinkTreeEdit(format, path, target)
	if err != nil {
		panic(err)
	}
	return te
}

// DeleteTreeEdit constructs a deleting [TreeEdit] for path.
func DeleteTreeEdit(path string) TreeEdit {
	return TreeEdit{Path: path, Delete: true}
}

// LookupPath resolves a slash-separated relative path from root and returns the matching [Entry].
func LookupPath(ctx context.Context, root Tree, path string) (Entry, error) {
	_, entry, err := lookupPathWithParent(ctx, root, path)
	return entry, err
}

func lookupPathWithParent(ctx context.Context, root Tree, path string) (Tree, Entry, error) {
	if root == nil {
		panic("object: nil Tree is misuse")
	}
	components := strings.Split(path, "/")
	for i, comp := range components {
		if comp == "" || comp == "." || comp == ".." || strings.ContainsAny(comp, "/\x00") {
			return nil, nil, &OutsideRootError{Component: comp, Position: i}
		}
	}
	cur := root
	for i, comp := range components {
		entry, err := cur.Entry(ctx, comp)
		if errors.Is(err, ErrMissingField) {
			return nil, nil, &MissingFieldError{Field: path}
		}
		if err != nil || i+1 == len(components) {
			return cur, entry, err
		}
		if entry.Mode() != ModeDir {
			return nil, nil, &MissingFieldError{Field: path}
		}
		nextTree, err := resolveEntrySubtree(cur, entry)
		if err != nil {
			return nil, nil, err
		}
		cur = nextTree
	}
	return nil, nil, &MissingFieldError{Field: path}
}

func resolveEntrySubtree(parent Tree, entry Entry) (Tree, error) {
	obj, ok := entry.Object()
	if !ok || obj == nil {
		return nil, &CapabilityUnavailableError{Capability: "object.Tree"}
	}
	if obj.Kind() != KindTree {
		return nil, &UnexpectedObjectTypeError{ID: obj.ID(), Expected: KindTree, Actual: obj.Kind()}
	}
	if nextTree, ok := obj.(Tree); ok {
		return nextTree, nil
	}
	r := BoundReader(parent)
	lazyObj, err := NewLazyObject(obj.ID(), KindTree, obj, r)
	if err != nil {
		return nil, err
	}
	return lazyObj.(Tree), nil
}

func validateTreePathComponents(path string) ([]string, error) {
	if path == "" {
		return nil, newSingleInvalidError("emptyName", "name")
	}
	parts := strings.Split(path, "/")
	for _, comp := range parts {
		if err := validateEntryName(comp); err != nil {
			return nil, err
		}
	}
	return parts, nil
}

type editTrieNode struct {
	seenEdit    bool
	deleteSelf  bool
	putLeaf     Entry
	hasPutBelow bool
	children    map[string]*editTrieNode
}

func (n *editTrieNode) child(name string) *editTrieNode {
	if n.children == nil {
		n.children = make(map[string]*editTrieNode)
	}
	c, ok := n.children[name]
	if !ok {
		c = &editTrieNode{}
		n.children[name] = c
	}
	return c
}

// ModifyTree applies edits to base in a single copy-on-write pass over a path-component
// trie, reading and rebuilding each affected subtree in base at most once while leaving
// untouched sibling subtrees unopened.
func ModifyTree(ctx context.Context, format Format, base Tree, edits ...TreeEdit) (Tree, error) {
	if !format.Valid() {
		return nil, &InvalidIDError{Format: format}
	}
	if base != nil {
		if _, err := asTree(base); err != nil {
			return nil, err
		}
		if err := checkFormatMatch(format, base.Format(), base.ID()); err != nil {
			return nil, err
		}
	}
	for _, e := range edits {
		if e.Delete {
			if e.Entry != nil {
				if err := checkEntryFormat(format, e.Entry); err != nil {
					return nil, err
				}
			}
			continue
		}
		if err := checkEntryFormat(format, e.Entry); err != nil {
			return nil, err
		}
	}

	rootNode := &editTrieNode{}
	for _, e := range edits {
		parts, err := validateTreePathComponents(e.Path)
		if err != nil {
			return nil, err
		}
		var leaf Entry
		if e.Delete {
			if e.Entry != nil {
				return nil, newSingleInvalidError("badTree", e.Path)
			}
		} else {
			if e.Entry == nil {
				return nil, newSingleInvalidError("badFilemode", "mode")
			}
			mode, tid := e.Entry.Mode(), e.Entry.TargetID()
			target, hasObj := e.Entry.Object()
			comp := parts[len(parts)-1]
			if e.Entry.Name() != "" && e.Entry.Name() != comp {
				return nil, newSingleInvalidError("unencodableName", e.Entry.Name())
			}
			if !mode.Valid() {
				return nil, newSingleInvalidError("badFilemode", "mode")
			}
			switch mode {
			case ModeGitlink:
				if hasObj {
					return nil, newSingleInvalidError("badFilemode", "mode")
				}
				leaf, err = NewGitlink(format, comp, tid)
			case ModeDir:
				if !hasObj || target == nil {
					return nil, newSingleInvalidError("badTree", comp)
				}
				if target.ID() != tid {
					return nil, newSingleInvalidError("badTree", comp)
				}
				subTree, tErr := asTree(target)
				if tErr != nil {
					return nil, tErr
				}
				if tid == format.EmptyTreeID() {
					return nil, newSingleInvalidError("badTree", comp)
				}
				leaf, err = NewEntry(comp, ModeDir, subTree)
			default:
				if target != nil && target.ID() != tid {
					return nil, newSingleInvalidError("badTree", comp)
				}
				leaf, err = NewEntry(comp, mode, target)
			}
			if err != nil {
				return nil, err
			}
		}

		cur := rootNode
		for _, comp := range parts[:len(parts)-1] {
			if !e.Delete {
				cur.hasPutBelow = true
			}
			cur = cur.child(comp)
			if !e.Delete && cur.putLeaf != nil {
				return nil, newSingleInvalidError("duplicateEntries", e.Path)
			}
		}
		if !e.Delete {
			cur.hasPutBelow = true
		}
		targetNode := cur.child(parts[len(parts)-1])
		if targetNode.seenEdit {
			return nil, newSingleInvalidError("duplicateEntries", e.Path)
		}
		if !e.Delete && targetNode.hasPutBelow {
			return nil, newSingleInvalidError("duplicateEntries", e.Path)
		}
		targetNode.seenEdit = true
		if e.Delete {
			targetNode.deleteSelf = true
		} else {
			targetNode.putLeaf = leaf
		}
	}

	if len(edits) == 0 {
		if base == nil {
			return NewTree(ctx, format, nil)
		}
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		return base, nil
	}

	updated, _, err := modifySubtree(ctx, format, base, rootNode)
	if err != nil {
		return nil, err
	}
	if updated == nil {
		return NewTree(ctx, format, nil)
	}
	return updated, nil
}

func modifySubtree(ctx context.Context, format Format, cur Tree, node *editTrieNode) (Tree, bool, error) {
	var existing []Entry
	if cur != nil {
		var err error
		existing, err = cur.Entries(ctx)
		if err != nil {
			return nil, false, err
		}
	}

	nextEntries := make([]Entry, 0, len(existing)+len(node.children))
	var visited map[string]struct{}
	if len(existing) > 0 && len(node.children) > 0 {
		visited = make(map[string]struct{}, min(len(existing), len(node.children)))
	}
	changed := false

	for _, e := range existing {
		child, ok := node.children[e.Name()]
		if !ok {
			nextEntries = append(nextEntries, e)
			continue
		}
		visited[e.Name()] = struct{}{}
		updatedEntry, keep, entryChanged, err := applyTrieChild(ctx, format, cur, e.Name(), e, child)
		if err != nil {
			return nil, false, err
		}
		if !keep {
			changed = true
			continue
		}
		if entryChanged {
			changed = true
		}
		nextEntries = append(nextEntries, updatedEntry)
	}

	for name, child := range node.children {
		if _, seen := visited[name]; seen {
			continue
		}
		updatedEntry, keep, _, err := applyTrieChild(ctx, format, cur, name, nil, child)
		if err != nil {
			return nil, false, err
		}
		if keep {
			changed = true
			nextEntries = append(nextEntries, updatedEntry)
		}
	}

	if len(nextEntries) == 0 {
		return nil, cur != nil && len(existing) > 0, nil
	}
	if cur != nil && !changed {
		return cur, false, nil
	}
	rebuilt, err := NewTree(ctx, format, nextEntries)
	if err != nil {
		return nil, false, err
	}
	return rebuilt, true, nil
}

func canShortCircuitPutEntry(existing, replacement Entry) bool {
	if existing == nil || replacement == nil {
		return false
	}
	if existing.Mode() != replacement.Mode() || existing.TargetID() != replacement.TargetID() {
		return false
	}
	if existing.Mode() == ModeGitlink {
		return true
	}
	exObj, exOK := existing.Object()
	repObj, repOK := replacement.Object()
	if !exOK || !repOK || exObj == nil || repObj == nil {
		return false
	}
	if !HasInMemoryPayload(repObj) {
		return sameComparableValue(BoundReader(exObj), BoundReader(repObj))
	}
	return existing.Mode() != ModeDir && HasInMemoryPayload(exObj) && sameComparableValue(BoundReader(exObj), BoundReader(repObj))
}

func applyTrieChild(ctx context.Context, format Format, parent Tree, comp string, existing Entry, node *editTrieNode) (Entry, bool, bool, error) {
	if node.putLeaf != nil {
		if node.putLeaf.Mode() == ModeDir && len(node.children) > 0 {
			subObj, _ := node.putLeaf.Object()
			updatedSub, _, err := modifySubtree(ctx, format, subObj.(Tree), node)
			if err != nil {
				return nil, false, false, err
			}
			if updatedSub == nil {
				return nil, false, existing != nil, nil
			}
			dirEntry, err := NewEntry(comp, ModeDir, updatedSub)
			if err != nil {
				return nil, false, false, err
			}
			if canShortCircuitPutEntry(existing, dirEntry) {
				return existing, true, false, nil
			}
			return dirEntry, true, true, nil
		}
		if canShortCircuitPutEntry(existing, node.putLeaf) {
			return existing, true, false, nil
		}
		return node.putLeaf, true, true, nil
	}
	if !node.hasPutBelow {
		if node.deleteSelf || existing == nil {
			return nil, false, existing != nil, nil
		}
		if existing.Mode() != ModeDir {
			return existing, true, false, nil
		}
		subTree, err := resolveEntrySubtree(parent, existing)
		if err != nil {
			return nil, false, false, err
		}
		updatedSub, subChanged, err := modifySubtree(ctx, format, subTree, node)
		if err != nil {
			return nil, false, false, err
		}
		if !subChanged {
			return existing, true, false, nil
		}
		if updatedSub == nil {
			return nil, false, true, nil
		}
		dirEntry, err := NewEntry(comp, ModeDir, updatedSub)
		if err != nil {
			return nil, false, false, err
		}
		return dirEntry, true, true, nil
	}

	var subBase Tree
	if !node.deleteSelf && existing != nil && existing.Mode() == ModeDir {
		var err error
		subBase, err = resolveEntrySubtree(parent, existing)
		if err != nil {
			return nil, false, false, err
		}
	}
	updatedSub, subChanged, err := modifySubtree(ctx, format, subBase, node)
	if err != nil {
		return nil, false, false, err
	}
	if !node.deleteSelf && existing != nil && existing.Mode() == ModeDir && !subChanged {
		return existing, true, false, nil
	}
	dirEntry, err := NewEntry(comp, ModeDir, updatedSub)
	if err != nil {
		return nil, false, false, err
	}
	return dirEntry, true, true, nil
}

// PutPaths writes non-directory leaf entries at slash-separated paths in base.
func PutPaths(ctx context.Context, format Format, base Tree, updates ...PathEntry) (Tree, error) {
	if !format.Valid() {
		return nil, &InvalidIDError{Format: format}
	}
	if base != nil {
		if _, err := asTree(base); err != nil {
			return nil, err
		}
		if err := checkFormatMatch(format, base.Format(), base.ID()); err != nil {
			return nil, err
		}
	}
	for _, u := range updates {
		if u.Entry != nil {
			if err := checkEntryFormat(format, u.Entry); err != nil {
				return nil, err
			}
		}
	}
	edits := make([]TreeEdit, len(updates))
	for i, u := range updates {
		if _, err := validateTreePathComponents(u.Path); err != nil {
			return nil, err
		}
		if u.Entry == nil || u.Entry.Mode() == ModeDir {
			return nil, newSingleInvalidError("badFilemode", "mode")
		}
		edits[i] = TreeEdit{
			Path:  u.Path,
			Entry: u.Entry,
		}
	}
	if len(edits) == 0 && base == nil {
		return ModifyTree(ctx, format, nil)
	}
	return ModifyTree(ctx, format, base, edits...)
}

// DeletePaths removes entries at slash-separated paths from base, pruning empty intermediate directories.
func DeletePaths(ctx context.Context, base Tree, paths ...string) (Tree, error) {
	for _, p := range paths {
		if _, err := validateTreePathComponents(p); err != nil {
			return nil, err
		}
	}
	if base == nil {
		return nil, nil
	}
	if _, err := asTree(base); err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return base, nil
	}
	seen := make(map[string]struct{}, len(paths))
	edits := make([]TreeEdit, 0, len(paths))
	for _, p := range paths {
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		edits = append(edits, TreeEdit{Path: p, Delete: true})
	}
	return ModifyTree(ctx, base.Format(), base, edits...)
}

// CommitSpecOf extracts a mutable [CommitSpec] populated with all fields of c.
func CommitSpecOf(ctx context.Context, c Commit) (CommitSpec, error) {
	if c == nil {
		panic("object: nil Commit is misuse")
	}
	if _, err := asCommit(c); err != nil {
		return CommitSpec{}, err
	}
	tree, e1 := c.Tree(ctx)
	parents, e2 := c.Parents(ctx)
	author, e3 := c.Author(ctx)
	committer, e4 := c.Committer(ctx)
	encVal, hasEnc, e5 := c.Encoding(ctx)
	extra, e6 := c.ExtraHeaders(ctx)
	msg, e7 := c.Message(ctx)
	if err := cmp.Or(e1, e2, e3, e4, e5, e6, e7); err != nil {
		return CommitSpec{}, err
	}
	return CommitSpec{Tree: tree, Parents: parents, Author: author, Committer: committer, Encoding: opt.FromCond(encVal, hasEnc), ExtraHeaders: extra, Message: msg}, nil
}

// ModifyCommit extracts base into a [CommitSpec], applies fn when non-nil, and
// constructs a new [Commit] in base's hash format.
func ModifyCommit(ctx context.Context, base Commit, fn func(*CommitSpec)) (Commit, error) {
	spec, err := CommitSpecOf(ctx, base)
	if err != nil {
		return nil, err
	}
	if fn != nil {
		fn(&spec)
	}
	return NewCommit(ctx, base.Format(), spec)
}

// TagSpecOf extracts a mutable [TagSpec] populated with all fields of t.
func TagSpecOf(ctx context.Context, t Tag) (TagSpec, error) {
	if t == nil {
		panic("object: nil Tag is misuse")
	}
	if _, err := asTag(t); err != nil {
		return TagSpec{}, err
	}
	target, e1 := t.Target(ctx)
	name, e2 := t.Name(ctx)
	taggerVal, hasTagger, e3 := t.Tagger(ctx)
	extra, e4 := t.ExtraHeaders(ctx)
	msg, e5 := t.Message(ctx)
	if err := cmp.Or(e1, e2, e3, e4, e5); err != nil {
		return TagSpec{}, err
	}
	return TagSpec{Target: target, Name: name, Tagger: opt.FromCond(taggerVal, hasTagger), ExtraHeaders: extra, Message: msg}, nil
}

// ModifyTag extracts base into a [TagSpec], applies fn when non-nil, and
// constructs a new [Tag] in base's hash format.
func ModifyTag(ctx context.Context, base Tag, fn func(*TagSpec)) (Tag, error) {
	spec, err := TagSpecOf(ctx, base)
	if err != nil {
		return nil, err
	}
	if fn != nil {
		fn(&spec)
	}
	return NewTag(ctx, base.Format(), spec)
}
