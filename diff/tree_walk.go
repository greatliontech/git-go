package diff

import (
	"context"
	"iter"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
)

// WalkTrees streams structural differences between oldTree and newTree (either
// of which may be nil for an empty tree) under opts in Git's tree traversal
// order without reading identical subtrees or non-tree objects.
func WalkTrees(ctx context.Context, oldTree, newTree object.Tree, opts TreeWalkOptions) iter.Seq2[TreeDifference, error] {
	if ctx == nil {
		panic("diff: nil context.Context in WalkTrees is misuse")
	}
	opts.Selector = normSelector(opts.Selector)
	return func(yield func(TreeDifference, error) bool) {
		// 1. Validate options first.
		if err := ValidateTreeWalkOptions(opts); err != nil {
			yield(TreeDifference{}, err)
			return
		}

		// 2. Check hash format mismatch between non-nil roots before zero/invalid ID
		// checks or cancellation.
		if err := validateRootTreeFormats(oldTree, newTree); err != nil {
			yield(TreeDifference{}, err)
			return
		}

		// 3. Check zero/invalid root IDs before cancellation.
		if err := validateRootTreeID(oldTree); err != nil {
			yield(TreeDifference{}, err)
			return
		}
		if err := validateRootTreeID(newTree); err != nil {
			yield(TreeDifference{}, err)
			return
		}

		// 4. Check already-raised cancellation before any object reads.
		if err := ctx.Err(); err != nil {
			yield(TreeDifference{}, err)
			return
		}

		// 5. Verify root object kinds if non-nil.
		if oldTree != nil && oldTree.Kind() != object.KindTree {
			yield(TreeDifference{}, &object.UnexpectedObjectTypeError{
				ID:       oldTree.ID(),
				Expected: object.KindTree,
				Actual:   oldTree.Kind(),
			})
			return
		}
		if newTree != nil && newTree.Kind() != object.KindTree {
			yield(TreeDifference{}, &object.UnexpectedObjectTypeError{
				ID:       newTree.ID(),
				Expected: object.KindTree,
				Actual:   newTree.Kind(),
			})
			return
		}

		// 6. Skip reading entries when both roots are nil or have equal IDs.
		if oldTree == nil && newTree == nil {
			return
		}
		if oldTree != nil && newTree != nil && oldTree.ID() == newTree.ID() {
			return
		}

		w := &treeWalker{
			opts:  opts,
			yield: yield,
		}
		if opts.Selector != nil {
			_, w.structuralOnly = UnwrapSelectorAs[structuralOnlyMarker](opts.Selector)
			w.structuralSel, _ = UnwrapSelectorAs[StructuralSelector](opts.Selector)
			w.allowsStop = allowsStopSiblingScan(opts.Selector)
		}
		if _, hasDepth := opts.MaxDepth.Get(); hasDepth {
			if p, ok := resolveDepthAnchorProvider(opts); ok {
				_, posMatches := p.MaxDepthAnchors()
				if len(posMatches) > 0 {
					w.sortedPosMatches = slices.Clone(posMatches)
					slices.Sort(w.sortedPosMatches)
				}
			}
		}

		if err := w.diffTrees(ctx, oldTree, newTree, "", nil, "", true, true); err != nil && !w.stopped {
			w.stopped = true
			yield(TreeDifference{}, err)
		}
	}
}

// Trees compares oldTree and newTree (either of which may be nil for an empty
// tree) under opts, returning the collected structural differences in Git's
// tree traversal order.
func Trees(ctx context.Context, oldTree, newTree object.Tree, opts TreeWalkOptions) ([]TreeDifference, error) {
	if ctx == nil {
		panic("diff: nil context.Context in Trees is misuse")
	}
	var diffs []TreeDifference
	for d, err := range WalkTrees(ctx, oldTree, newTree, opts) {
		if err != nil {
			return nil, err
		}
		diffs = append(diffs, d)
	}
	return diffs, nil
}

// CollectCopySources enumerates all selected old-side entries in oldTree for
// opts.Shape, opts.Selector, opts.RelativePrefix, and opts.MaxDepth in the
// native tree walk's emission order, for use as the CopySources inventory in
// harder copy detection (-C -C / --find-copies-harder).
func CollectCopySources(ctx context.Context, oldTree object.Tree, opts TreeWalkOptions) ([]Side, error) {
	if ctx == nil {
		panic("diff: nil context.Context in CollectCopySources is misuse")
	}
	opts.Selector = normSelector(opts.Selector)
	if err := ValidateTreeWalkOptions(opts); err != nil {
		return nil, err
	}
	if err := validateRootTreeFormats(oldTree, nil); err != nil {
		return nil, err
	}
	if err := validateRootTreeID(oldTree); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if oldTree == nil {
		return []Side{}, nil
	}
	if oldTree.Kind() != object.KindTree {
		return nil, &object.UnexpectedObjectTypeError{
			ID:       oldTree.ID(),
			Expected: object.KindTree,
			Actual:   oldTree.Kind(),
		}
	}

	sources := []Side{}
	for d, err := range WalkTrees(ctx, oldTree, nil, opts) {
		if err != nil {
			return nil, err
		}
		if d.Old.Present {
			sources = append(sources, d.Old)
		}
	}
	return sources, nil
}

func validateRootTreeFormats(oldTree, newTree object.Tree) error {
	oldFmt, oldID, err := singleRootFormat(oldTree)
	if err != nil {
		return err
	}
	newFmt, newID, err := singleRootFormat(newTree)
	if err != nil {
		return err
	}
	if oldFmt.Valid() && newFmt.Valid() && oldFmt != newFmt {
		return &object.FormatMismatchError{
			Expected: oldFmt,
			Actual:   newFmt,
			ID:       newID,
		}
	}
	_ = oldID
	return nil
}

func singleRootFormat(t object.Tree) (object.Format, object.ID, error) {
	if t == nil {
		return object.FormatUnset, object.ID{}, nil
	}
	f := t.Format()
	id := t.ID()
	if f.Valid() && id.Format().Valid() && f != id.Format() {
		return object.FormatUnset, id, &object.FormatMismatchError{
			Expected: f,
			Actual:   id.Format(),
			ID:       id,
		}
	}
	if f.Valid() {
		return f, id, nil
	}
	return id.Format(), id, nil
}

func validateRootTreeID(t object.Tree) error {
	if t == nil {
		return nil
	}
	if !t.Format().Valid() {
		return &object.InvalidIDError{Format: t.Format()}
	}
	id := t.ID()
	if !id.IsSet() || id.IsNull() {
		return &object.InvalidLookupArgumentError{ID: id}
	}
	return nil
}

type treeWalker struct {
	opts             TreeWalkOptions
	structuralOnly   bool
	structuralSel    StructuralSelector
	allowsStop       bool
	sortedPosMatches []string
	yield            func(TreeDifference, error) bool
	stopped          bool
}

func (w *treeWalker) emit(d TreeDifference) bool {
	if w.stopped {
		return false
	}
	if !w.yield(d, nil) {
		w.stopped = true
		return false
	}
	return true
}

func (w *treeWalker) diffTrees(
	ctx context.Context,
	oldTree, newTree object.Tree,
	base string,
	components []string,
	replacementRoot string,
	parentValidPath bool,
	parentValidStruct bool,
) error {
	if w.stopped {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var oldEntries, newEntries []object.Entry
	var err error
	if oldTree != nil {
		oldEntries, err = oldTree.Entries(ctx)
		if err != nil {
			return object.AttachSourceErrorID(oldTree.ID(), err)
		}
	}
	if newTree != nil {
		newEntries, err = newTree.Entries(ctx)
		if err != nil {
			return object.AttachSourceErrorID(newTree.ID(), err)
		}
	}

	// Lazily detect same-name directory/non-directory replacements in this tree
	// only when a one-sided entry is actually encountered outside an existing
	// replacement subtree.
	var (
		replacements         map[string]bool
		replacementsComputed bool
	)
	lookupReplacement := func(name string) bool {
		if !replacementsComputed {
			replacements = detectDirNonDirReplacements(oldEntries, newEntries)
			replacementsComputed = true
		}
		return replacements[name]
	}

	hasSelector := w.opts.Selector != nil
	i, j := 0, 0
	for !w.stopped {
		if err := ctx.Err(); err != nil {
			return err
		}

		var oldSel, newSel Selection
		matchedPair := false
		if hasSelector {
			for i < len(oldEntries) && j < len(newEntries) {
				oldE := oldEntries[i]
				newE := newEntries[j]
				if oldE.Name() != newE.Name() || entrySubjectKind(oldE.Mode()) != entrySubjectKind(newE.Mode()) {
					break
				}
				sel, sErr := w.selectEntry(ctx, oldE, base, components, parentValidPath, parentValidStruct)
				if sErr != nil {
					return sErr
				}
				if sel.StopSiblingScan {
					i = len(oldEntries)
					j = len(newEntries)
					break
				}
				if isSelectionInteresting(sel, oldE.Mode() == object.ModeDir, w.opts.Shape) {
					oldSel = sel
					newSel = sel
					matchedPair = true
					break
				}
				i++
				j++
			}
			if !matchedPair {
				i, oldSel, err = w.skipUninteresting(ctx, oldEntries, i, base, components, parentValidPath, parentValidStruct)
				if err != nil {
					return err
				}
				j, newSel, err = w.skipUninteresting(ctx, newEntries, j, base, components, parentValidPath, parentValidStruct)
				if err != nil {
					return err
				}
			}
		}

		if i >= len(oldEntries) && j >= len(newEntries) {
			break
		}

		var cmp int
		if matchedPair {
			cmp = 0
		} else if i >= len(oldEntries) {
			cmp = 1
		} else if j >= len(newEntries) {
			cmp = -1
		} else {
			cmp = CompareTreeEntryNames(
				oldEntries[i].Name(), oldEntries[i].Mode(),
				newEntries[j].Name(), newEntries[j].Mode(),
			)
		}

		switch {
		case cmp == 0:
			oldE := oldEntries[i]
			newE := newEntries[j]
			i++
			j++

			oldInterp, ok1 := InterpretedMode(oldE.Mode())
			newInterp, ok2 := InterpretedMode(newE.Mode())
			if !ok1 {
				oldInterp = oldE.Mode()
			}
			if !ok2 {
				newInterp = newE.Mode()
			}

			// O(1) skip for equal IDs and equal interpreted modes.
			if oldE.TargetID() == newE.TargetID() && oldInterp == newInterp {
				continue
			}

			if !hasSelector {
				oldSel = defaultUnrestrictedSelection(entrySubjectKind(oldE.Mode()), w.opts.Shape)
				newSel = defaultUnrestrictedSelection(entrySubjectKind(newE.Mode()), w.opts.Shape)
			}
			if err := w.emitPairedChange(ctx, oldE, newE, oldSel, newSel, base, components, replacementRoot, parentValidPath, parentValidStruct); err != nil {
				return err
			}

		case cmp < 0:
			oldE := oldEntries[i]
			i++
			if !hasSelector {
				oldSel = defaultUnrestrictedSelection(entrySubjectKind(oldE.Mode()), w.opts.Shape)
			}
			repRoot := replacementRoot
			if repRoot == "" && lookupReplacement(oldE.Name()) {
				repRoot = base + oldE.Name()
			}
			if err := w.emitOneSided(ctx, oldE, true, oldSel, base, components, repRoot, parentValidPath, parentValidStruct); err != nil {
				return err
			}

		default:
			newE := newEntries[j]
			j++
			if !hasSelector {
				newSel = defaultUnrestrictedSelection(entrySubjectKind(newE.Mode()), w.opts.Shape)
			}
			repRoot := replacementRoot
			if repRoot == "" && lookupReplacement(newE.Name()) {
				repRoot = base + newE.Name()
			}
			if err := w.emitOneSided(ctx, newE, false, newSel, base, components, repRoot, parentValidPath, parentValidStruct); err != nil {
				return err
			}
		}
	}
	return nil
}

func detectDirNonDirReplacements(oldEntries, newEntries []object.Entry) map[string]bool {
	if len(oldEntries) == 0 || len(newEntries) == 0 {
		return nil
	}
	const (
		maskNonDir = 1 << 0
		maskDir    = 1 << 1
	)
	seen := make(map[string]uint8, len(oldEntries))
	for _, e := range oldEntries {
		if e.Mode() == object.ModeDir {
			seen[e.Name()] |= maskDir
		} else {
			seen[e.Name()] |= maskNonDir
		}
	}
	var out map[string]bool
	for _, e := range newEntries {
		prev, ok := seen[e.Name()]
		if !ok {
			continue
		}
		var cur uint8
		if e.Mode() == object.ModeDir {
			cur = maskDir
		} else {
			cur = maskNonDir
		}
		if (prev | cur) == (maskDir | maskNonDir) {
			if out == nil {
				out = make(map[string]bool)
			}
			out[e.Name()] = true
		}
	}
	return out
}

func (w *treeWalker) skipUninteresting(
	ctx context.Context,
	entries []object.Entry,
	idx int,
	base string,
	components []string,
	parentValidPath bool,
	parentValidStruct bool,
) (int, Selection, error) {
	for idx < len(entries) {
		e := entries[idx]
		sel, err := w.selectEntry(ctx, e, base, components, parentValidPath, parentValidStruct)
		if err != nil {
			return len(entries), Selection{}, err
		}
		if sel.StopSiblingScan {
			return len(entries), Selection{}, nil
		}
		if isSelectionInteresting(sel, e.Mode() == object.ModeDir, w.opts.Shape) {
			return idx, sel, nil
		}
		idx++
	}
	return len(entries), Selection{}, nil
}

func isSelectionInteresting(sel Selection, isDir bool, shape Shape) bool {
	if !isDir || shape == ShapeTopLevel {
		return sel.Select
	}
	return sel.Select || sel.Descendants.PermitsTraversal()
}

func isValidComponentName(name string) bool {
	return name != "" && name != "." && name != ".." &&
		strings.IndexByte(name, '/') < 0 &&
		strings.IndexByte(name, 0) < 0
}

func isValidStructuralName(name string) bool {
	return name != "" && strings.IndexByte(name, 0) < 0
}

func validateAllComponents(parentComponents []string, name, fullPath string, parentValidPath bool) error {
	if parentValidPath {
		return ValidateComponentName(name, fullPath)
	}
	for _, comp := range parentComponents {
		if err := ValidateComponentName(comp, fullPath); err != nil {
			return err
		}
	}
	return ValidateComponentName(name, fullPath)
}

func (w *treeWalker) selectEntry(
	ctx context.Context,
	e object.Entry,
	base string,
	parentComponents []string,
	parentValidPath bool,
	parentValidStruct bool,
) (Selection, error) {
	kind := entrySubjectKind(e.Mode())
	name := e.Name()

	if w.opts.Selector != nil {
		if !w.structuralOnly && parentValidPath && isValidComponentName(name) {
			if err := ctx.Err(); err != nil {
				return Selection{}, err
			}
			res, err := w.opts.Selector.Select(ctx, SelectInput{
				Path:  base + name,
				Kind:  kind,
				Shape: w.opts.Shape,
			})
			if err != nil {
				return Selection{}, err
			}
			return normalizeSelectionForShape(res, kind, w.opts.Shape, w.allowsStop), nil
		}
		if w.structuralSel != nil && parentValidStruct && isValidStructuralName(name) {
			comps := make([]string, len(parentComponents)+1)
			copy(comps, parentComponents)
			comps[len(parentComponents)] = name
			return applyStructuralWithStop(ctx, w.structuralSel, StructuralSelectInput{
				Components: comps,
				Kind:       kind,
				Shape:      w.opts.Shape,
			}, w.allowsStop)
		}
		// Defer unusable component rejection until the entry is determined to be
		// changed or used as a candidate.
	}

	return defaultUnrestrictedSelection(kind, w.opts.Shape), nil
}

func (w *treeWalker) emitPairedChange(
	ctx context.Context,
	oldE, newE object.Entry,
	oldSel, newSel Selection,
	base string,
	parentComponents []string,
	replacementRoot string,
	parentValidPath bool,
	parentValidStruct bool,
) error {
	name := newE.Name()
	fullPath := base + name

	isDir := newE.Mode() == object.ModeDir
	recurse := false
	emitThis := true
	if isDir {
		combinedDesc := oldSel.Descendants.PermitsTraversal() || newSel.Descendants.PermitsTraversal()
		combinedSelect := oldSel.Select || newSel.Select
		if w.opts.Shape == ShapeTopLevel {
			recurse = false
			emitThis = combinedSelect
		} else if !w.checkRecursionDepth(fullPath) {
			recurse = false
			emitThis = true
		} else {
			recurse = combinedDesc
			emitThis = w.opts.Shape == ShapeDirectories && combinedSelect
		}
	}

	willEmit := emitThis && w.matchesRelativePrefix(fullPath)
	willRecurse := recurse && (w.opts.RelativePrefix == "" || w.canOverlapRelativePrefix(fullPath+"/"))
	if !willEmit && !willRecurse {
		return nil
	}

	if willEmit {
		if err := validateAllComponents(parentComponents, name, fullPath, parentValidPath); err != nil {
			return err
		}
		oldSide := makePresentSide(fullPath, oldE, replacementRoot)
		newSide := makePresentSide(fullPath, newE, replacementRoot)
		d := TreeDifference{
			Path: fullPath,
			Old:  oldSide,
			New:  newSide,
		}
		d.Status = ComputeStructuralStatus(d)
		if !w.emit(d) {
			return nil
		}
	}

	if willRecurse && !w.stopped {
		oldChild, err := resolveChildTree(ctx, oldE)
		if err != nil {
			return err
		}
		newChild, err := resolveChildTree(ctx, newE)
		if err != nil {
			return err
		}
		childValidPath := parentValidPath && isValidComponentName(name)
		childValidStruct := parentValidStruct && isValidStructuralName(name)
		var childComps []string
		if !childValidPath || w.structuralSel != nil {
			childComps = make([]string, len(parentComponents)+1)
			copy(childComps, parentComponents)
			childComps[len(parentComponents)] = name
		}
		return w.diffTrees(ctx, oldChild, newChild, fullPath+"/", childComps, replacementRoot, childValidPath, childValidStruct)
	}
	return nil
}

func (w *treeWalker) emitOneSided(
	ctx context.Context,
	e object.Entry,
	isOld bool,
	sel Selection,
	base string,
	parentComponents []string,
	replacementRoot string,
	parentValidPath bool,
	parentValidStruct bool,
) error {
	name := e.Name()
	fullPath := base + name

	isDir := e.Mode() == object.ModeDir
	recurse := false
	emitThis := true
	if isDir {
		if w.opts.Shape == ShapeTopLevel {
			recurse = false
			emitThis = sel.Select
		} else if !w.checkRecursionDepth(fullPath) {
			recurse = false
			emitThis = true
		} else {
			recurse = sel.Descendants.PermitsTraversal()
			emitThis = w.opts.Shape == ShapeDirectories && sel.Select
		}
	}

	willEmit := emitThis && w.matchesRelativePrefix(fullPath)
	willRecurse := recurse && (w.opts.RelativePrefix == "" || w.canOverlapRelativePrefix(fullPath+"/"))
	if !willEmit && !willRecurse {
		return nil
	}

	if willEmit {
		if err := validateAllComponents(parentComponents, name, fullPath, parentValidPath); err != nil {
			return err
		}
		presentSide := makePresentSide(fullPath, e, replacementRoot)
		absentSide := Side{
			Present: false,
			Path:    fullPath,
			Provenance: EntryProvenance{
				Available:           true,
				FromReplacement:     replacementRoot != "",
				ReplacementRootPath: replacementRoot,
			},
		}
		var d TreeDifference
		if isOld {
			d = TreeDifference{
				Path:   fullPath,
				Old:    presentSide,
				New:    absentSide,
				Status: StatusDeleted,
			}
		} else {
			d = TreeDifference{
				Path:   fullPath,
				Old:    absentSide,
				New:    presentSide,
				Status: StatusAdded,
			}
		}
		if !w.emit(d) {
			return nil
		}
	}

	if willRecurse && !w.stopped {
		childTree, err := resolveChildTree(ctx, e)
		if err != nil {
			return err
		}
		childValidPath := parentValidPath && isValidComponentName(name)
		childValidStruct := parentValidStruct && isValidStructuralName(name)
		var childComps []string
		if !childValidPath || w.structuralSel != nil {
			childComps = make([]string, len(parentComponents)+1)
			copy(childComps, parentComponents)
			childComps[len(parentComponents)] = name
		}
		if isOld {
			return w.diffTrees(ctx, childTree, nil, fullPath+"/", childComps, replacementRoot, childValidPath, childValidStruct)
		}
		return w.diffTrees(ctx, nil, childTree, fullPath+"/", childComps, replacementRoot, childValidPath, childValidStruct)
	}
	return nil
}

func makePresentSide(fullPath string, e object.Entry, replacementRoot string) Side {
	interpMode, ok := InterpretedMode(e.Mode())
	if !ok {
		interpMode = e.Mode()
	}
	return Side{
		Present: true,
		Path:    fullPath,
		Mode:    interpMode,
		ID:      e.TargetID(),
		Entry:   e,
		Provenance: EntryProvenance{
			Available:           true,
			EntryName:           e.Name(),
			StoredMode:          e.Mode(),
			FromReplacement:     replacementRoot != "",
			ReplacementRootPath: replacementRoot,
		},
	}
}

func resolveChildTree(ctx context.Context, e object.Entry) (object.Tree, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	obj, ok := e.Object()
	if !ok || obj == nil {
		return nil, &object.UnexpectedObjectTypeError{
			ID:       e.TargetID(),
			Expected: object.KindTree,
		}
	}
	if obj.Kind() != object.KindTree {
		return nil, &object.UnexpectedObjectTypeError{
			ID:       e.TargetID(),
			Expected: object.KindTree,
			Actual:   obj.Kind(),
		}
	}
	tree, ok := obj.(object.Tree)
	if !ok {
		return nil, &object.UnexpectedObjectTypeError{
			ID:       e.TargetID(),
			Expected: object.KindTree,
			Actual:   obj.Kind(),
		}
	}
	return tree, nil
}

func (w *treeWalker) matchesRelativePrefix(fullPath string) bool {
	if w.opts.RelativePrefix == "" {
		return true
	}
	return strings.HasPrefix(fullPath, w.opts.RelativePrefix)
}

func (w *treeWalker) canOverlapRelativePrefix(dirWithSlash string) bool {
	if w.opts.RelativePrefix == "" {
		return true
	}
	return strings.HasPrefix(dirWithSlash, w.opts.RelativePrefix) ||
		strings.HasPrefix(w.opts.RelativePrefix, dirWithSlash)
}

// checkRecursionDepth checks whether dirPath lies within MaxDepth directory
// levels of at least one sorted positive match anchor when MaxDepth is set.
func (w *treeWalker) checkRecursionDepth(dirPath string) bool {
	maxDepth, ok := w.opts.MaxDepth.Get()
	if !ok {
		return true
	}
	if len(w.sortedPosMatches) == 0 {
		return withinDepth(dirPath, 1, maxDepth)
	}
	for i := len(w.sortedPosMatches) - 1; i >= 0; i-- {
		match := w.sortedPosMatches[i]
		if len(dirPath) >= len(match) {
			if !isDirPrefixStr(dirPath, match) {
				continue
			}
			return withinDepth(dirPath[len(match):], 1, maxDepth)
		}
		if isDirPrefixStr(match, dirPath) {
			return true
		}
	}
	return false
}

func isDirPrefixStr(path, dir string) bool {
	if dir == "" {
		return true
	}
	if !strings.HasPrefix(path, dir) {
		return false
	}
	return len(path) == len(dir) || path[len(dir)] == '/'
}

func withinDepth(name string, depth, maxDepth int) bool {
	for i := 0; i < len(name); i++ {
		if name[i] != '/' {
			continue
		}
		depth++
		if depth > maxDepth {
			return false
		}
	}
	return depth <= maxDepth
}

func entrySubjectKind(mode object.Mode) SubjectKind {
	switch mode {
	case object.ModeDir:
		return SubjectDirectory
	case object.ModeGitlink:
		return SubjectSubmodule
	default:
		return SubjectRegular
	}
}
