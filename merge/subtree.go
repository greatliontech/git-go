package merge

import (
	"context"
	"errors"
	"math/bits"
	"strings"

	"github.com/greatliontech/git-go/object"
)

const maxAutoSubtreeDepth = 3

type similarityRatio struct {
	num uint64
	den uint64
}

func (a similarityRatio) greaterThan(b similarityRatio) bool {
	aHi, aLo := bits.Mul64(a.num, b.den)
	bHi, bLo := bits.Mul64(b.num, a.den)
	if aHi != bHi {
		return aHi > bHi
	}
	return aLo > bLo
}

type shiftDirection uint8

const (
	shiftNone shiftDirection = iota
	shiftAddPrefix
	shiftStripPrefix
)

type subtreeCandidate struct {
	prefix string
	ratio  similarityRatio
}

func resolveSubtreeFromEntry(ctx context.Context, r object.Reader, parent object.Tree, e object.Entry) (object.Tree, error) {
	if obj, ok := e.Object(); ok && obj != nil {
		if obj.Kind() != object.KindTree {
			return nil, &object.UnexpectedObjectTypeError{
				ID:       obj.ID(),
				Expected: object.KindTree,
				Actual:   obj.Kind(),
			}
		}
		if t, isTree := obj.(object.Tree); isTree {
			if object.BoundReader(t) != nil {
				return t, nil
			}
			effR := object.BoundReader(parent)
			if effR == nil {
				effR = r
			}
			if effR == nil {
				return t, nil
			}
			return object.BindReader(t, effR).(object.Tree), nil
		}
	}
	effR := object.BoundReader(parent)
	if effR == nil {
		effR = r
	}
	if effR == nil {
		return nil, &object.CapabilityUnavailableError{Capability: "object.Reader"}
	}
	obj, err := effR.Object(ctx, e.TargetID())
	if err != nil {
		return nil, object.AttachSourceErrorID(e.TargetID(), err)
	}
	if obj.Kind() != object.KindTree {
		return nil, &object.UnexpectedObjectTypeError{
			ID:       e.TargetID(),
			Expected: object.KindTree,
			Actual:   obj.Kind(),
		}
	}
	if t, ok := obj.(object.Tree); ok {
		return object.BindReader(t, effR).(object.Tree), nil
	}
	lazy, err := object.NewLazyObject(obj.ID(), object.KindTree, obj, effR)
	if err != nil {
		return nil, err
	}
	return lazy.(object.Tree), nil
}

// treeEntrySimilarity computes a rational Sørensen-Dice similarity ratio in
// [0, 1] over direct entries of two trees: matching entry names with compatible
// entry kind (both directories or both non-directories) earn full credit when
// their target IDs match and half credit when only name and kind match.
func treeEntrySimilarity(ctx context.Context, one, two object.Tree) (similarityRatio, error) {
	if err := ctx.Err(); err != nil {
		return similarityRatio{}, err
	}
	var e1, e2 []object.Entry
	var err error
	if one != nil {
		e1, err = one.Entries(ctx)
		if err != nil {
			return similarityRatio{}, object.AttachSourceErrorID(one.ID(), err)
		}
	}
	if two != nil {
		e2, err = two.Entries(ctx)
		if err != nil {
			return similarityRatio{}, object.AttachSourceErrorID(two.ID(), err)
		}
	}
	if len(e1) == 0 || len(e2) == 0 {
		return similarityRatio{num: 0, den: 1}, nil
	}

	byName := make(map[string]object.Entry, len(e2))
	for _, ent := range e2 {
		byName[ent.Name()] = ent
	}

	var matched uint64
	seen := make(map[string]struct{}, len(e1))
	for _, a := range e1 {
		name := a.Name()
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		b, ok := byName[name]
		if !ok {
			continue
		}
		if (a.Mode() == object.ModeDir) != (b.Mode() == object.ModeDir) {
			continue
		}
		if a.TargetID() == b.TargetID() {
			matched += 4
		} else {
			matched += 2
		}
	}
	den := 2 * (uint64(len(seen)) + uint64(len(byName)))
	return similarityRatio{num: matched, den: den}, nil
}

func findBestSubtreePrefix(
	ctx context.Context,
	r object.Reader,
	container, target object.Tree,
	basePrefix string,
	depth int,
	best *subtreeCandidate,
) error {
	if container == nil || depth > maxAutoSubtreeDepth {
		return nil
	}
	entries, err := container.Entries(ctx)
	if err != nil {
		return object.AttachSourceErrorID(container.ID(), err)
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if e.Mode() != object.ModeDir {
			continue
		}
		sub, err := resolveSubtreeFromEntry(ctx, r, container, e)
		if err != nil {
			return err
		}
		ratio, err := treeEntrySimilarity(ctx, sub, target)
		if err != nil {
			return err
		}
		candPath := basePrefix + e.Name()
		if ratio.greaterThan(best.ratio) {
			best.ratio = ratio
			best.prefix = candPath
		}
		if depth < maxAutoSubtreeDepth {
			if err := findBestSubtreePrefix(ctx, r, sub, target, candPath+"/", depth+1, best); err != nil {
				return err
			}
		}
	}
	return nil
}

func lookupSubtreeAtPrefix(ctx context.Context, r object.Reader, root object.Tree, prefix string) (object.Tree, bool, error) {
	if root == nil || prefix == "" {
		return nil, false, nil
	}
	parts := strings.Split(prefix, "/")
	cur := root
	for _, comp := range parts {
		e, err := cur.Entry(ctx, comp)
		if err != nil {
			if errors.Is(err, object.ErrMissingField) {
				return nil, false, nil
			}
			return nil, false, object.AttachSourceErrorID(cur.ID(), err)
		}
		if e.Mode() != object.ModeDir {
			return nil, false, nil
		}
		next, err := resolveSubtreeFromEntry(ctx, r, cur, e)
		if err != nil {
			return nil, false, err
		}
		cur = next
	}
	return cur, true, nil
}

func spliceTreeAtPrefix(
	ctx context.Context,
	format object.Format,
	r object.Reader,
	one object.Tree,
	prefix string,
	two object.Tree,
) (object.Tree, error) {
	top, rest, hasSlash := strings.Cut(prefix, "/")
	entries, err := one.Entries(ctx)
	if err != nil {
		return nil, object.AttachSourceErrorID(one.ID(), err)
	}
	nextEntries := make([]object.Entry, 0, len(entries))
	found := false
	for _, e := range entries {
		if e.Name() != top {
			nextEntries = append(nextEntries, e)
			continue
		}
		found = true
		var replacement object.Tree
		if hasSlash {
			sub, err := resolveSubtreeFromEntry(ctx, r, one, e)
			if err != nil {
				return nil, err
			}
			replacement, err = spliceTreeAtPrefix(ctx, format, r, sub, rest, two)
			if err != nil {
				return nil, err
			}
		} else {
			replacement = two
		}
		dirEntry, err := object.NewEntry(top, object.ModeDir, replacement)
		if err != nil {
			return nil, wrapBuilderTreeError(prefix, err)
		}
		nextEntries = append(nextEntries, dirEntry)
	}
	if !found {
		return two, nil
	}
	rebuilt, err := object.NewTree(ctx, format, nextEntries)
	if err != nil {
		return nil, wrapBuilderTreeError(prefix, err)
	}
	effR := object.BoundReader(one)
	if effR == nil {
		effR = r
	}
	if effR != nil {
		rebuilt = object.BindReader(rebuilt, effR).(object.Tree)
	}
	return rebuilt, nil
}

func normalizeSubtreePrefix(raw string) (string, error) {
	trimmed := strings.Trim(raw, "/")
	if trimmed == "" {
		if raw != "" {
			return "", &InvalidMergeOptionsError{
				Option: "SubtreePrefix",
				Value:  raw,
				Reason: "subtree prefix must contain at least one path component",
			}
		}
		return "", nil
	}
	for _, comp := range strings.Split(trimmed, "/") {
		if comp == "" || comp == "." || comp == ".." || strings.IndexByte(comp, 0) >= 0 {
			return "", &InvalidMergeOptionsError{
				Option: "SubtreePrefix",
				Value:  raw,
				Reason: "invalid subtree path component",
			}
		}
	}
	return trimmed, nil
}

func shiftTreeObject(
	ctx context.Context,
	format object.Format,
	r object.Reader,
	one, two object.Tree,
	autoShift bool,
	prefix string,
) (object.Tree, error) {
	if two == nil {
		var err error
		two, err = object.NewTree(ctx, format, nil)
		if err != nil {
			return nil, err
		}
		if r != nil {
			two = object.BindReader(two, r).(object.Tree)
		}
	}
	if one == nil {
		return two, nil
	}

	if prefix == "" && autoShift {
		baseSim, err := treeEntrySimilarity(ctx, one, two)
		if err != nil {
			return nil, err
		}
		addBest := subtreeCandidate{ratio: baseSim}
		stripBest := subtreeCandidate{ratio: baseSim}
		if err := findBestSubtreePrefix(ctx, r, one, two, "", 1, &addBest); err != nil {
			return nil, err
		}
		if err := findBestSubtreePrefix(ctx, r, two, one, "", 1, &stripBest); err != nil {
			return nil, err
		}
		if stripBest.ratio.greaterThan(addBest.ratio) {
			if stripBest.prefix == "" {
				return two, nil
			}
			sub, ok, err := lookupSubtreeAtPrefix(ctx, r, two, stripBest.prefix)
			if err != nil || !ok {
				return two, err
			}
			return sub, nil
		}
		if addBest.prefix == "" {
			return two, nil
		}
		return spliceTreeAtPrefix(ctx, format, r, one, addBest.prefix, two)
	}

	sub1, ok1, err := lookupSubtreeAtPrefix(ctx, r, one, prefix)
	if err != nil {
		return nil, err
	}
	sub2, ok2, err := lookupSubtreeAtPrefix(ctx, r, two, prefix)
	if err != nil {
		return nil, err
	}

	dir := shiftNone
	switch {
	case ok1 && !ok2:
		dir = shiftAddPrefix
	case !ok1 && ok2:
		dir = shiftStripPrefix
	case ok1 && ok2:
		bestSim, err := treeEntrySimilarity(ctx, one, two)
		if err != nil {
			return nil, err
		}
		addSim, err := treeEntrySimilarity(ctx, sub1, two)
		if err != nil {
			return nil, err
		}
		if addSim.greaterThan(bestSim) {
			dir = shiftAddPrefix
			bestSim = addSim
		}
		stripSim, err := treeEntrySimilarity(ctx, sub2, one)
		if err != nil {
			return nil, err
		}
		if stripSim.greaterThan(bestSim) {
			dir = shiftStripPrefix
		}
	}

	switch dir {
	case shiftAddPrefix:
		return spliceTreeAtPrefix(ctx, format, r, one, prefix, two)
	case shiftStripPrefix:
		return sub2, nil
	default:
		return two, nil
	}
}
