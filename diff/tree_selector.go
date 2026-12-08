package diff

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/pattern"
)

func normSelector(sel Selector) Selector {
	if fn, ok := sel.(SelectorFunc); ok && fn == nil {
		return nil
	}
	return sel
}

func normStructuralSelector(ss StructuralSelector) StructuralSelector {
	if fn, ok := ss.(StructuralSelectorFunc); ok && fn == nil {
		return nil
	}
	return ss
}

// SubjectKind classifies the tree entry kind being matched.
type SubjectKind uint8

const (
	// SubjectRegular is a regular file, executable file, or symbolic link.
	SubjectRegular SubjectKind = iota
	// SubjectDirectory is a tree directory entry.
	SubjectDirectory
	// SubjectSubmodule is a gitlink / submodule tree entry.
	SubjectSubmodule
)

// String returns a human-readable name for k.
func (k SubjectKind) String() string {
	switch k {
	case SubjectRegular:
		return "regular"
	case SubjectDirectory:
		return "directory"
	case SubjectSubmodule:
		return "submodule"
	default:
		return fmt.Sprintf("SubjectKind(%d)", uint8(k))
	}
}

// DescendantInterest classifies whether a directory entry's subtree may contain
// selected descendants.
type DescendantInterest uint8

const (
	// DescendantsUnknown indicates descendant interest is unknown; traversal MUST
	// be permitted.
	DescendantsUnknown DescendantInterest = iota
	// DescendantsInclude indicates descendants may be selected and traversal is
	// permitted.
	DescendantsInclude
	// DescendantsExclude indicates no descendant in the subtree can be selected;
	// traversal MUST be pruned.
	DescendantsExclude
)

// PermitsTraversal reports whether d allows descending into a subtree.
func (d DescendantInterest) PermitsTraversal() bool {
	return d != DescendantsExclude
}

// Selection holds the separate entry-selection and subtree-descent answers for
// a candidate tree entry.
type Selection struct {
	// Select reports whether the entry itself is selected under the requested
	// diff.Shape.
	Select bool
	// Descendants reports whether a directory entry's subtree may contain
	// selected descendants.
	Descendants DescendantInterest
	// StopSiblingScan reports whether the current entry and the remainder of the
	// containing tree's stored entry sequence can be discarded when permitted by
	// SiblingStopper.
	StopSiblingScan bool
}

// ShouldDescend reports whether traversal should descend into the subtree of an
// entry of kind under shape given sel.
func ShouldDescend(sel Selection, kind SubjectKind, shape Shape) bool {
	if kind != SubjectDirectory || shape == ShapeTopLevel {
		return false
	}
	return sel.Descendants.PermitsTraversal()
}

// SelectInput supplies borrowed immutable inputs to a Selector.
type SelectInput struct {
	Path  string
	Kind  SubjectKind
	Shape Shape
}

// Selector selects root-relative paths and entry kinds without requiring Git
// pattern syntax.
type Selector interface {
	Select(ctx context.Context, in SelectInput) (Selection, error)
}

// SelectorFunc adapts an ordinary function to Selector.
type SelectorFunc func(ctx context.Context, in SelectInput) (Selection, error)

// Select implements Selector.
func (f SelectorFunc) Select(ctx context.Context, in SelectInput) (Selection, error) {
	if f == nil {
		return defaultUnrestrictedSelection(in.Kind, in.Shape), nil
	}
	return f(ctx, in)
}

// StructuralSelectInput supplies borrowed immutable component-slice inputs to a
// StructuralSelector without flattening stored slash-containing entry names.
type StructuralSelectInput struct {
	Components []string
	Kind       SubjectKind
	Shape      Shape
}

// StructuralSelector selects tree entries over literal stored component names
// without flattening slash-containing entry names or requiring a
// filesystem-representable path.
type StructuralSelector interface {
	SelectComponents(ctx context.Context, in StructuralSelectInput) (Selection, error)
}

// StructuralSelectorFunc adapts an ordinary function to StructuralSelector.
type StructuralSelectorFunc func(ctx context.Context, in StructuralSelectInput) (Selection, error)

// SelectComponents implements StructuralSelector.
func (f StructuralSelectorFunc) SelectComponents(ctx context.Context, in StructuralSelectInput) (Selection, error) {
	if f == nil {
		return defaultUnrestrictedSelection(in.Kind, in.Shape), nil
	}
	return f(ctx, in)
}

const maxSelectorUnwrapDepth = 64

// SelectorUnwrapper is implemented by Selector decorators that wrap an
// underlying Selector while preserving optional capabilities discoverable via
// UnwrapSelectorAs.
type SelectorUnwrapper interface {
	UnwrapSelector() Selector
}

// UnwrapSelectorAs traverses SelectorUnwrapper decorators up to a bounded depth
// to discover an optional capability T on sel.
func UnwrapSelectorAs[T any](sel Selector) (T, bool) {
	return unwrapSelectorBounded[T](sel, 0)
}

func unwrapSelectorBounded[T any](sel Selector, depth int) (T, bool) {
	var zero T
	sel = normSelector(sel)
	if sel == nil || depth > maxSelectorUnwrapDepth {
		return zero, false
	}
	if matched, ok := sel.(T); ok {
		return matched, true
	}
	if u, ok := sel.(SelectorUnwrapper); ok {
		if next := normSelector(u.UnwrapSelector()); next != nil {
			return unwrapSelectorBounded[T](next, depth+1)
		}
	}
	return zero, false
}

// SiblingStopper is an optional Selector capability reporting whether
// Selection.StopSiblingScan may terminate scanning the remainder of a tree's
// stored entry sequence.
type SiblingStopper interface {
	AllowsStopSiblingScan() bool
}

// DepthAnchorProvider is an optional Selector capability reporting whether the
// selector contains wildcard patterns (disallowed with non-negative MaxDepth)
// and the positive match anchor paths from which MaxDepth directory levels are
// measured.
type DepthAnchorProvider interface {
	MaxDepthAnchors() (hasWildcard bool, positiveMatches []string)
}

type structuralOnlyMarker interface {
	isStructuralOnly()
}

type structuralOnlyBase struct {
	ss StructuralSelector
}

func (structuralOnlyBase) isStructuralOnly() {}

func (s structuralOnlyBase) Select(ctx context.Context, in SelectInput) (Selection, error) {
	if ctx == nil {
		panic("diff: nil context.Context in StructuralOnlySelector.Select is misuse")
	}
	if err := ValidateTreePath(in.Path, false); err != nil {
		return Selection{}, err
	}
	if err := ctx.Err(); err != nil {
		return Selection{}, err
	}
	return s.ss.SelectComponents(ctx, StructuralSelectInput{
		Components: strings.Split(in.Path, "/"),
		Kind:       in.Kind,
		Shape:      in.Shape,
	})
}

func (s structuralOnlyBase) SelectComponents(ctx context.Context, in StructuralSelectInput) (Selection, error) {
	return s.ss.SelectComponents(ctx, in)
}

func unwrapStructuralDepthAnchor(ss StructuralSelector) (DepthAnchorProvider, bool) {
	if s, ok := ss.(Selector); ok {
		return UnwrapSelectorAs[DepthAnchorProvider](s)
	}
	if p, ok := ss.(DepthAnchorProvider); ok {
		return p, true
	}
	if u, ok := ss.(SelectorUnwrapper); ok {
		return UnwrapSelectorAs[DepthAnchorProvider](u.UnwrapSelector())
	}
	return nil, false
}

func unwrapStructuralSiblingStopper(ss StructuralSelector) (SiblingStopper, bool) {
	if s, ok := ss.(Selector); ok {
		return UnwrapSelectorAs[SiblingStopper](s)
	}
	if stopper, ok := ss.(SiblingStopper); ok {
		return stopper, true
	}
	if u, ok := ss.(SelectorUnwrapper); ok {
		return UnwrapSelectorAs[SiblingStopper](u.UnwrapSelector())
	}
	return nil, false
}

// StructuralOnlySelector adapts a [StructuralSelector] into a [Selector] that
// also implements [StructuralSelector] (discoverable via [UnwrapSelectorAs]),
// forwarding [DepthAnchorProvider] and [SiblingStopper] when ss implements
// them. When ss is nil, StructuralOnlySelector returns nil.
func StructuralOnlySelector(ss StructuralSelector) Selector {
	ss = normStructuralSelector(ss)
	if ss == nil {
		return nil
	}
	base := structuralOnlyBase{ss: ss}
	dp, hasDP := unwrapStructuralDepthAnchor(ss)
	st, hasST := unwrapStructuralSiblingStopper(ss)
	switch {
	case hasDP && hasST:
		return struct {
			structuralOnlyBase
			DepthAnchorProvider
			SiblingStopper
		}{structuralOnlyBase: base, DepthAnchorProvider: dp, SiblingStopper: st}
	case hasDP:
		return struct {
			structuralOnlyBase
			DepthAnchorProvider
		}{structuralOnlyBase: base, DepthAnchorProvider: dp}
	case hasST:
		return struct {
			structuralOnlyBase
			SiblingStopper
		}{structuralOnlyBase: base, SiblingStopper: st}
	default:
		return base
	}
}

// ApplySelector evaluates sel on in, enforcing confined tree-path validation,
// context cancellation, shape-aware directory selection/descent guarantees, and
// honoring StopSiblingScan only when permitted by SiblingStopper via
// UnwrapSelectorAs.
func ApplySelector(ctx context.Context, sel Selector, in SelectInput) (Selection, error) {
	if ctx == nil {
		panic("diff: nil context.Context in ApplySelector is misuse")
	}
	if err := ValidateTreePath(in.Path, false); err != nil {
		return Selection{}, err
	}
	if err := ctx.Err(); err != nil {
		return Selection{}, err
	}
	sel = normSelector(sel)
	if sel == nil {
		return defaultUnrestrictedSelection(in.Kind, in.Shape), nil
	}
	res, err := sel.Select(ctx, in)
	if err != nil {
		return Selection{}, err
	}
	var allowsStop bool
	if stopper, ok := UnwrapSelectorAs[SiblingStopper](sel); ok {
		allowsStop = stopper.AllowsStopSiblingScan()
	}
	return normalizeSelectionForShape(res, in.Kind, in.Shape, allowsStop), nil
}

// ApplyStructuralSelector evaluates sel on in (cloning in.Components so the
// callback cannot mutate caller state), preserving literal stored entry
// components even when a stored component contains '/', and honoring
// StopSiblingScan only when permitted by SiblingStopper.
func ApplyStructuralSelector(ctx context.Context, sel StructuralSelector, in StructuralSelectInput) (Selection, error) {
	sel = normStructuralSelector(sel)
	return applyStructuralWithStop(ctx, sel, in, allowsStopSiblingScan(sel))
}

func applyStructuralWithStop(
	ctx context.Context,
	sel StructuralSelector,
	in StructuralSelectInput,
	allowsStop bool,
) (Selection, error) {
	if ctx == nil {
		panic("diff: nil context.Context in ApplyStructuralSelector is misuse")
	}
	if len(in.Components) == 0 {
		return Selection{}, &OutsideRootError{Path: "", Detail: "empty component list"}
	}
	for _, c := range in.Components {
		if c == "" || strings.IndexByte(c, 0) >= 0 {
			return Selection{}, &OutsideRootError{Path: c, Detail: "empty or NUL-containing component"}
		}
	}
	if err := ctx.Err(); err != nil {
		return Selection{}, err
	}
	if sel == nil {
		return defaultUnrestrictedSelection(in.Kind, in.Shape), nil
	}
	clonedIn := in
	clonedIn.Components = slices.Clone(in.Components)
	res, err := sel.SelectComponents(ctx, clonedIn)
	if err != nil {
		return Selection{}, err
	}
	return normalizeSelectionForShape(res, in.Kind, in.Shape, allowsStop), nil
}

func allowsStopSiblingScan(sel any) bool {
	if s, ok := sel.(Selector); ok {
		if stopper, ok := UnwrapSelectorAs[SiblingStopper](s); ok {
			return stopper.AllowsStopSiblingScan()
		}
		return false
	}
	if stopper, ok := sel.(SiblingStopper); ok {
		return stopper.AllowsStopSiblingScan()
	}
	if u, ok := sel.(SelectorUnwrapper); ok {
		if stopper, ok := UnwrapSelectorAs[SiblingStopper](u.UnwrapSelector()); ok {
			return stopper.AllowsStopSiblingScan()
		}
	}
	return false
}

func defaultUnrestrictedSelection(kind SubjectKind, shape Shape) Selection {
	if kind == SubjectDirectory {
		desc := DescendantsInclude
		if shape == ShapeTopLevel {
			desc = DescendantsExclude
		}
		return Selection{
			Select:      shape == ShapeTopLevel || shape == ShapeDirectories,
			Descendants: desc,
		}
	}
	return Selection{
		Select:      true,
		Descendants: DescendantsExclude,
	}
}

func normalizeSelectionForShape(res Selection, kind SubjectKind, shape Shape, allowsStop bool) Selection {
	if !allowsStop {
		res.StopSiblingScan = false
	}
	if kind != SubjectDirectory {
		res.Descendants = DescendantsExclude
		return res
	}
	if shape == ShapeFilesOnly {
		res.Select = false
	}
	if shape == ShapeTopLevel {
		res.Descendants = DescendantsExclude
	}
	return res
}

func normPatternMatcher(m pattern.Matcher) pattern.Matcher {
	if fn, ok := m.(pattern.Func); ok && fn == nil {
		return nil
	}
	return m
}

// MatcherSelector adapts a compiled [pattern.Matcher] into a [Selector],
// automatically querying [pattern.SubtreeMatcher] (`CanMatchInSubtree`) when
// implemented to prune excluded directory subtrees without opening child trees.
// When m is nil, MatcherSelector returns nil.
func MatcherSelector(m pattern.Matcher) Selector {
	m = normPatternMatcher(m)
	if m == nil {
		return nil
	}
	return MatchersSelector([]pattern.Matcher{m}, nil)
}

// MatchersSelector adapts positive include and negative exclude
// [pattern.Matcher] slices into a [Selector], pruning directory subtrees via
// [pattern.SubtreeMatcher] when every positive include matcher rules out
// descendant matches. When both slices are empty, MatchersSelector returns nil.
func MatchersSelector(include, exclude []pattern.Matcher) Selector {
	if len(include) == 0 && len(exclude) == 0 {
		return nil
	}
	inc := slices.Clone(include)
	for i := range inc {
		inc[i] = normPatternMatcher(inc[i])
	}
	exc := slices.Clone(exclude)
	for i := range exc {
		exc[i] = normPatternMatcher(exc[i])
	}
	return matchersSelector{
		include: inc,
		exclude: exc,
	}
}

type matchersSelector struct {
	include []pattern.Matcher
	exclude []pattern.Matcher
}

func (s matchersSelector) matchesPath(path string) bool {
	if len(s.include) > 0 {
		matched := false
		for _, m := range s.include {
			if m != nil && m.Match(path) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	for _, m := range s.exclude {
		if m != nil && m.Match(path) {
			return false
		}
	}
	return true
}

func (s matchersSelector) descendantInterest(dirPath string) DescendantInterest {
	if len(s.include) == 0 {
		return DescendantsInclude
	}
	childPrefix := dirPath + "/"
	anyUnknown := false
	for _, m := range s.include {
		if m == nil {
			continue
		}
		sm, ok := m.(pattern.SubtreeMatcher)
		if !ok {
			anyUnknown = true
			continue
		}
		if sm.CanMatchInSubtree(childPrefix) {
			return DescendantsInclude
		}
	}
	if anyUnknown {
		return DescendantsUnknown
	}
	return DescendantsExclude
}

func (s matchersSelector) Select(ctx context.Context, in SelectInput) (Selection, error) {
	if ctx == nil {
		panic("diff: nil context.Context in MatchersSelector.Select is misuse")
	}
	if err := ValidateTreePath(in.Path, false); err != nil {
		return Selection{}, err
	}
	if err := ctx.Err(); err != nil {
		return Selection{}, err
	}
	if in.Kind != SubjectDirectory {
		return Selection{
			Select:      s.matchesPath(in.Path),
			Descendants: DescendantsExclude,
		}, nil
	}
	selectDir := false
	if in.Shape == ShapeTopLevel || in.Shape == ShapeDirectories {
		selectDir = s.matchesPath(in.Path)
	}
	desc := DescendantsExclude
	if in.Shape != ShapeTopLevel {
		desc = s.descendantInterest(in.Path)
	}
	return Selection{
		Select:      selectDir,
		Descendants: desc,
	}, nil
}
