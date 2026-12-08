package revision

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
)

func validateObjectArg(obj object.Object) error {
	if obj == nil {
		return &object.InvalidLookupArgumentError{}
	}
	fmtVal := obj.Format()
	id := obj.ID()
	if !fmtVal.Valid() {
		return &object.InvalidIDError{Format: fmtVal}
	}
	if id.IsSet() && id.Format() != fmtVal {
		return &object.FormatMismatchError{Expected: fmtVal, Actual: id.Format(), ID: id}
	}
	if !id.IsSet() || id.IsNull() {
		return &object.InvalidLookupArgumentError{ID: id}
	}
	return object.ValidateKind(obj.Kind())
}

func ensureObjectMaterialized(ctx context.Context, obj object.Object) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !object.HasInMemoryPayload(obj) {
		if _, err := obj.Size(ctx); err != nil {
			return object.AttachSourceErrorID(obj.ID(), err)
		}
	}
	return nil
}

func upgradeTypedObject(obj object.Object) (object.Object, error) {
	switch obj.Kind() {
	case object.KindBlob:
		if b, ok := obj.(object.Blob); ok {
			return b, nil
		}
	case object.KindTree:
		if t, ok := obj.(object.Tree); ok {
			return t, nil
		}
	case object.KindCommit:
		if c, ok := obj.(object.Commit); ok {
			return c, nil
		}
	case object.KindTag:
		if tg, ok := obj.(object.Tag); ok {
			return tg, nil
		}
	}
	return object.NewLazyObject(obj.ID(), obj.Kind(), obj, object.BoundReader(obj))
}

// CanonicalCycle rotates loop so its minimum [object.ID] comes first and
// appends that minimum ID at the tail (`[min ... min]`), returning nil when
// loop is empty.
func CanonicalCycle(loop []object.ID) []object.ID {
	if len(loop) == 0 {
		return nil
	}
	minIdx := 0
	for i := 1; i < len(loop); i++ {
		if object.CompareID(loop[i], loop[minIdx]) < 0 {
			minIdx = i
		}
	}
	out := make([]object.ID, 0, len(loop)+1)
	out = append(out, loop[minIdx:]...)
	out = append(out, loop[:minIdx]...)
	out = append(out, loop[minIdx])
	return out
}

func canonicalSimpleCycle(loop []object.ID) []object.ID {
	return CanonicalCycle(loop)
}

// PeelObject verifies that obj is a valid, existing [object.Object] without
// dereferencing tags or commits ("R^{object}").
func PeelObject(ctx context.Context, obj object.Object) (object.Object, error) {
	assertContext(ctx)
	if err := validateObjectArg(obj); err != nil {
		return nil, err
	}
	if err := ensureObjectMaterialized(ctx, obj); err != nil {
		return nil, err
	}
	return upgradeTypedObject(obj)
}

// PeelNonTag dereferences zero or more [object.KindTag] layers until the first
// non-tag [object.Object] is reached ("R^{}"), failing with [*GraphCycleError]
// if the tag chain contains a cycle.
func PeelNonTag(ctx context.Context, obj object.Object) (object.Object, error) {
	assertContext(ctx)
	if err := validateObjectArg(obj); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var seenIDs []object.ID
	seenIndex := make(map[object.ID]int)
	cur := obj
	for {
		if err := ensureObjectMaterialized(ctx, cur); err != nil {
			return nil, err
		}
		typed, err := upgradeTypedObject(cur)
		if err != nil {
			return nil, err
		}
		if typed.Kind() != object.KindTag {
			return typed, nil
		}
		id := typed.ID()
		if startIdx, exists := seenIndex[id]; exists {
			return nil, &GraphCycleError{Cycle: canonicalSimpleCycle(seenIDs[startIdx:])}
		}
		seenIndex[id] = len(seenIDs)
		seenIDs = append(seenIDs, id)

		tg := typed.(object.Tag)
		next, err := tg.Target(ctx)
		if err != nil {
			return nil, object.AttachSourceErrorID(id, err)
		}
		if err := validateObjectArg(next); err != nil {
			return nil, err
		}
		if next.Format() != obj.Format() {
			return nil, &object.FormatMismatchError{Expected: obj.Format(), Actual: next.Format(), ID: next.ID()}
		}
		if r := object.BoundReader(cur); r != nil && object.BoundReader(next) == nil {
			next = object.BindReader(next, r)
		}
		cur = next
	}
}

// PeelToKind peels obj to targetKind ("R^{<type>}"), following tag targets and,
// when targetKind is [object.KindTree] or [object.KindBlob], also following a
// commit's root tree link before failing with [*object.UnexpectedObjectTypeError]
// if targetKind cannot be reached.
func PeelToKind(ctx context.Context, obj object.Object, targetKind object.Kind) (object.Object, error) {
	assertContext(ctx)
	if err := validateObjectArg(obj); err != nil {
		return nil, err
	}
	if err := object.ValidateKind(targetKind); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if targetKind == object.KindTag {
		if err := ensureObjectMaterialized(ctx, obj); err != nil {
			return nil, err
		}
		if obj.Kind() != object.KindTag {
			return nil, &object.UnexpectedObjectTypeError{
				ID:       obj.ID(),
				Expected: object.KindTag,
				Actual:   obj.Kind(),
			}
		}
		return upgradeTypedObject(obj)
	}

	untagged, err := PeelNonTag(ctx, obj)
	if err != nil {
		return nil, err
	}
	if untagged.Kind() == targetKind {
		return untagged, nil
	}
	if untagged.Kind() == object.KindCommit && (targetKind == object.KindTree || targetKind == object.KindBlob) {
		c := untagged.(object.Commit)
		tr, err := c.Tree(ctx)
		if err != nil {
			return nil, object.AttachSourceErrorID(c.ID(), err)
		}
		if err := validateObjectArg(tr); err != nil {
			return nil, err
		}
		if tr.Format() != obj.Format() {
			return nil, &object.FormatMismatchError{Expected: obj.Format(), Actual: tr.Format(), ID: tr.ID()}
		}
		if r := object.BoundReader(c); r != nil && object.BoundReader(tr) == nil {
			tr, _ = object.BindReader(tr, r).(object.Tree)
		}
		if err := ensureObjectMaterialized(ctx, tr); err != nil {
			return nil, err
		}
		if targetKind == object.KindTree {
			return tr, nil
		}
		return nil, &object.UnexpectedObjectTypeError{
			ID:       tr.ID(),
			Expected: targetKind,
			Actual:   object.KindTree,
		}
	}
	return nil, &object.UnexpectedObjectTypeError{
		ID:       untagged.ID(),
		Expected: targetKind,
		Actual:   untagged.Kind(),
	}
}

// PeelToCommit peels obj to an [object.Commit] via its bound [object.Reader],
// matching "^{commit}" semantics.
func PeelToCommit(ctx context.Context, obj object.Object) (object.Commit, error) {
	peeled, err := PeelToKind(ctx, obj, object.KindCommit)
	if err != nil {
		return nil, err
	}
	return peeled.(object.Commit), nil
}

// PeelToTree peels obj to an [object.Tree] via its bound [object.Reader],
// matching "^{tree}" semantics.
func PeelToTree(ctx context.Context, obj object.Object) (object.Tree, error) {
	peeled, err := PeelToKind(ctx, obj, object.KindTree)
	if err != nil {
		return nil, err
	}
	return peeled.(object.Tree), nil
}

// PeelToBlob peels obj to an [object.Blob] via its bound [object.Reader],
// matching "^{blob}" semantics.
func PeelToBlob(ctx context.Context, obj object.Object) (object.Blob, error) {
	peeled, err := PeelToKind(ctx, obj, object.KindBlob)
	if err != nil {
		return nil, err
	}
	return peeled.(object.Blob), nil
}

// PeelToTag verifies obj is an [object.Tag] via its bound [object.Reader],
// matching "^{tag}" semantics.
func PeelToTag(ctx context.Context, obj object.Object) (object.Tag, error) {
	peeled, err := PeelToKind(ctx, obj, object.KindTag)
	if err != nil {
		return nil, err
	}
	return peeled.(object.Tag), nil
}

// stepEffectiveParents resolves commit's effective parents (honoring shallow
// boundaries and parent overrides in outermost-first decorator order) while
// surfacing absent promised errors directly rather than converting them into
// walk cuts.
func stepEffectiveParents(ctx context.Context, commit object.Commit, info *readerChainInfo) ([]object.Commit, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id := commit.ID()
	if overrideIDs, matched := info.lookupEffectiveOverlay(id); matched {
		if _, err := unwrapRawCommit(commit).Parents(ctx); err != nil {
			return nil, object.AttachSourceErrorID(id, err)
		}
		if len(overrideIDs) == 0 {
			return nil, nil
		}
		r := object.BoundReader(commit)
		out := make([]object.Commit, len(overrideIDs))
		for i, pid := range overrideIDs {
			if !pid.Format().Valid() {
				return nil, &object.InvalidIDError{Format: pid.Format()}
			}
			if pid.Format() != commit.Format() {
				return nil, &object.FormatMismatchError{Expected: commit.Format(), Actual: pid.Format(), ID: pid}
			}
			if r == nil {
				return nil, &object.MissingObjectError{ID: pid}
			}
			lp, err := LazyCommit(pid, r)
			if err != nil {
				return nil, err
			}
			out[i] = lp
		}
		return out, nil
	}
	ps, err := commit.Parents(ctx)
	if err != nil {
		return nil, object.AttachSourceErrorID(id, err)
	}
	for _, p := range ps {
		if err := validateCommitArg(p, nil); err != nil {
			return nil, err
		}
		if p.Format() != commit.Format() {
			return nil, &object.FormatMismatchError{Expected: commit.Format(), Actual: p.Format(), ID: p.ID()}
		}
	}
	return ps, nil
}

// StepParent returns the 1-indexed nth graph parent of commit ("^n"), or commit
// itself when n is 0 ("^0"). Negative n fails with [*InvalidExpressionError],
// out-of-range n fails with [*UnknownRevisionError], and an absent promised
// commit fails with [*promisor.PromisedError].
func StepParent(ctx context.Context, commit object.Commit, n int) (object.Commit, error) {
	assertContext(ctx)
	var expectedFmt object.Format
	if err := validateCommitArg(commit, &expectedFmt); err != nil {
		return nil, err
	}
	if n < 0 {
		return nil, &InvalidExpressionError{Form: "^", Reason: "negative parent step"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	info, err := inspectReaderChain(ctx, object.BoundReader(commit))
	if err != nil {
		return nil, object.AttachSourceErrorID(commit.ID(), err)
	}
	parents, err := stepEffectiveParents(ctx, commit, info)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return commit, nil
	}
	if n > len(parents) {
		return nil, &UnknownRevisionError{
			Operand: commit.ID().String(),
			Form:    "^",
			Reason:  "parent index out of range",
		}
	}
	selected := parents[n-1]
	// Verify selected parent exists (surfacing MissingObjectError or PromisedError).
	if _, err := stepEffectiveParents(ctx, selected, info); err != nil {
		return nil, err
	}
	return selected, nil
}

// StepAncestor follows n first-parent links starting at commit ("~n"), returning
// commit itself when n is 0 ("~0"). Negative n fails with [*InvalidExpressionError],
// stepping past a root or shallow boundary fails with [*UnknownRevisionError],
// cycles fail with [*GraphCycleError], and absent promised commits fail with
// [*promisor.PromisedError].
func StepAncestor(ctx context.Context, commit object.Commit, n int) (object.Commit, error) {
	assertContext(ctx)
	var expectedFmt object.Format
	if err := validateCommitArg(commit, &expectedFmt); err != nil {
		return nil, err
	}
	if n < 0 {
		return nil, &InvalidExpressionError{Form: "~", Reason: "negative ancestor step"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	info, err := inspectReaderChain(ctx, object.BoundReader(commit))
	if err != nil {
		return nil, object.AttachSourceErrorID(commit.ID(), err)
	}
	parents, err := stepEffectiveParents(ctx, commit, info)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return commit, nil
	}

	cur := commit
	curParents := parents
	seenIDs := []object.ID{cur.ID()}
	seenIndex := map[object.ID]int{cur.ID(): 0}

	for step := 0; step < n; step++ {
		if len(curParents) == 0 {
			return nil, &UnknownRevisionError{
				Operand: commit.ID().String(),
				Form:    "~",
				Reason:  "ancestor step past root",
			}
		}
		next := curParents[0]
		nextParents, err := stepEffectiveParents(ctx, next, info)
		if err != nil {
			return nil, err
		}
		if startIdx, exists := seenIndex[next.ID()]; exists {
			return nil, &GraphCycleError{Cycle: canonicalSimpleCycle(seenIDs[startIdx:])}
		}
		if _, exists := seenIndex[next.ID()]; !exists {
			seenIndex[next.ID()] = len(seenIDs)
			seenIDs = append(seenIDs, next.ID())
		}
		cur = next
		curParents = nextParents
	}
	return cur, nil
}

// TreePathResult holds the resolved entry metadata for a tree-path lookup.
type TreePathResult struct {
	ID     object.ID
	Mode   object.Mode
	Object object.Object
}

// LookupTreeComponents resolves a literal component slice from root without
// colon splitting, command-prefix expansion, or dot-component navigation.
// An empty slice selects root itself.
func LookupTreeComponents(ctx context.Context, root object.Tree, components []string) (TreePathResult, error) {
	assertContext(ctx)
	if root == nil {
		return TreePathResult{}, &object.InvalidLookupArgumentError{}
	}
	if err := validateObjectArg(root); err != nil {
		return TreePathResult{}, err
	}
	if root.Kind() != object.KindTree {
		return TreePathResult{}, &object.UnexpectedObjectTypeError{
			ID:       root.ID(),
			Expected: object.KindTree,
			Actual:   root.Kind(),
		}
	}
	for i, comp := range components {
		if comp == "" || comp == "." || comp == ".." || strings.ContainsAny(comp, "/\x00") {
			return TreePathResult{}, &object.OutsideRootError{Component: comp, Position: i}
		}
	}
	if err := ensureObjectMaterialized(ctx, root); err != nil {
		return TreePathResult{}, err
	}
	if len(components) == 0 {
		return TreePathResult{
			ID:     root.ID(),
			Mode:   object.ModeDir,
			Object: root,
		}, nil
	}
	joined := strings.Join(components, "/")
	entry, err := object.LookupPath(ctx, root, joined)
	if err != nil {
		if errors.Is(err, object.ErrMissingField) {
			return TreePathResult{}, &UnknownRevisionError{
				Operand: joined,
				Form:    ":",
				Reason:  "path not found in tree",
			}
		}
		return TreePathResult{}, err
	}
	obj, _ := entry.Object()
	if obj != nil {
		if r := object.BoundReader(root); r != nil && object.BoundReader(obj) == nil {
			obj = object.BindReader(obj, r)
		}
	}
	return TreePathResult{
		ID:     entry.TargetID(),
		Mode:   entry.Mode(),
		Object: obj,
	}, nil
}

// ResolveTreePrefixPath resolves a revision tree path against commandPrefix
// (defaulting to repository root when empty) when path begins with "./" or
// "../", returning the normalized component slice and whether a trailing slash
// requires a directory target.
func ResolveTreePrefixPath(commandPrefix, path string) (components []string, requireDir bool, err error) {
	if strings.ContainsRune(path, '\x00') {
		return nil, false, &object.OutsideRootError{Component: path, Position: 0}
	}
	if path == "" {
		return nil, false, nil
	}

	isRelPrefix := strings.HasPrefix(path, "./") || strings.HasPrefix(path, "../")
	if isRelPrefix {
		var stack []string
		if commandPrefix != "" {
			cleanPrefix := strings.Trim(commandPrefix, "/")
			if cleanPrefix != "" {
				for i, p := range strings.Split(cleanPrefix, "/") {
					if p == "" || p == "." || p == ".." || strings.ContainsRune(p, '\x00') {
						return nil, false, &object.OutsideRootError{Component: p, Position: i}
					}
					stack = append(stack, p)
				}
			}
		}
		if strings.HasSuffix(path, "//") {
			return nil, false, &UnknownRevisionError{Operand: path, Form: ":", Reason: "repeated trailing slash"}
		}
		hasTrailingSlash := strings.HasSuffix(path, "/")
		trimmed := strings.TrimSuffix(path, "/")
		parts := strings.Split(trimmed, "/")
		for i, part := range parts {
			switch part {
			case ".":
				continue
			case "..":
				if len(stack) == 0 {
					return nil, false, &object.OutsideRootError{Component: "..", Position: i}
				}
				stack = stack[:len(stack)-1]
			case "":
				return nil, false, &UnknownRevisionError{Operand: path, Form: ":", Reason: "empty path component"}
			default:
				stack = append(stack, part)
			}
		}
		if len(stack) == 0 {
			return nil, true, nil
		}
		return stack, hasTrailingSlash, nil
	}

	if path == "/" || strings.HasPrefix(path, "/") || strings.HasSuffix(path, "//") {
		return nil, false, &UnknownRevisionError{Operand: path, Form: ":", Reason: "invalid slash in tree path"}
	}
	requireDir = strings.HasSuffix(path, "/")
	trimmed := strings.TrimSuffix(path, "/")
	rawParts := strings.Split(trimmed, "/")
	if slices.Contains(rawParts, "") {
		return nil, false, &UnknownRevisionError{Operand: path, Form: ":", Reason: "empty path component"}
	}
	for i, part := range rawParts {
		if part == "." || part == ".." {
			return nil, false, &object.OutsideRootError{Component: part, Position: i}
		}
	}
	return rawParts, requireDir, nil
}

// LookupTreePath resolves "R:path" from root using repository-root prefix "".
func LookupTreePath(ctx context.Context, root object.Tree, path string) (TreePathResult, error) {
	return LookupTreePathWithPrefix(ctx, root, "", path)
}

// LookupTreePathWithPrefix resolves "R:path" from root, expanding leading "./"
// and "../" against commandPrefix and enforcing single-trailing-slash directory
// matching.
func LookupTreePathWithPrefix(ctx context.Context, root object.Tree, commandPrefix, path string) (TreePathResult, error) {
	assertContext(ctx)
	if root == nil {
		return TreePathResult{}, &object.InvalidLookupArgumentError{}
	}
	if err := validateObjectArg(root); err != nil {
		return TreePathResult{}, err
	}
	if root.Kind() != object.KindTree {
		return TreePathResult{}, &object.UnexpectedObjectTypeError{
			ID:       root.ID(),
			Expected: object.KindTree,
			Actual:   root.Kind(),
		}
	}
	comps, requireDir, err := ResolveTreePrefixPath(commandPrefix, path)
	if err != nil {
		return TreePathResult{}, err
	}
	res, err := LookupTreeComponents(ctx, root, comps)
	if err != nil {
		if errors.Is(err, ErrUnknownRevision) {
			return TreePathResult{}, &UnknownRevisionError{
				Operand: path,
				Form:    ":",
				Reason:  "path not found in tree",
			}
		}
		return TreePathResult{}, err
	}
	if requireDir && res.Mode != object.ModeDir {
		return TreePathResult{}, &UnknownRevisionError{
			Operand: path,
			Form:    ":",
			Reason:  "path is not a directory",
		}
	}
	return res, nil
}
