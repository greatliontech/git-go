package pathspec

import (
	"context"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/rules/attr"
)

var (
	_ diff.Selector            = (*Selector)(nil)
	_ diff.StructuralSelector  = (*Selector)(nil)
	_ diff.DepthAnchorProvider = (*Selector)(nil)
)

// Selector adapts a compiled [Pathspec] to [diff.Selector],
// [diff.StructuralSelector], and [diff.DepthAnchorProvider] using shape-aware
// tree-entry selection and subtree pruning semantics.
type Selector struct {
	ps    Pathspec
	attrs attr.Reader
}

// Selector returns a *[Selector] adapting p to [diff.Selector] and
// [diff.StructuralSelector] without an attribute reader.
func (p Pathspec) Selector() *Selector {
	return &Selector{ps: p}
}

// SelectorWithAttrs returns a *[Selector] adapting p to [diff.Selector]
// and [diff.StructuralSelector] using attrs to evaluate attribute predicates.
func (p Pathspec) SelectorWithAttrs(attrs attr.Reader) *Selector {
	return &Selector{ps: p, attrs: attrs}
}

// WithAttrs returns a shallow copy of s configured to evaluate attribute
// predicates using attrs.
func (s *Selector) WithAttrs(attrs attr.Reader) *Selector {
	return &Selector{ps: s.Pathspec(), attrs: attrs}
}

// Pathspec returns the underlying immutable [Pathspec].
func (s *Selector) Pathspec() Pathspec {
	if s == nil {
		return Pathspec{}
	}
	return s.ps
}

// MaxDepthAnchors implements [diff.DepthAnchorProvider].
func (s *Selector) MaxDepthAnchors() (hasWildcard bool, positiveMatches []string) {
	if s == nil {
		return false, nil
	}
	positiveMatches = make([]string, 0, len(s.ps.effectivePos))
	for _, it := range s.ps.effectivePos {
		positiveMatches = append(positiveMatches, it.Match)
	}
	return s.ps.HasWildcard(), positiveMatches
}

// Select implements [diff.Selector].
func (s *Selector) Select(ctx context.Context, in diff.SelectInput) (diff.Selection, error) {
	if ctx == nil {
		panic("pathspec: nil context.Context in Select is misuse")
	}
	if err := ValidateTreePath(in.Path, false); err != nil {
		return diff.Selection{}, err
	}
	if err := ctx.Err(); err != nil {
		return diff.Selection{}, err
	}
	if s == nil {
		return defaultUnrestrictedSelection(in.Kind, in.Shape), nil
	}
	base, entryName := splitBaseAndEntry(in.Path)
	return s.ps.selectTreeEntryVerified(ctx, base, entryName, in.Kind, in.Shape, -1, s.attrs)
}

// SelectComponents implements [diff.StructuralSelector].
func (s *Selector) SelectComponents(ctx context.Context, in diff.StructuralSelectInput) (diff.Selection, error) {
	if ctx == nil {
		panic("pathspec: nil context.Context in SelectComponents is misuse")
	}
	if len(in.Components) == 0 {
		return diff.Selection{}, &diff.OutsideRootError{Path: "", Detail: "empty component list"}
	}
	hasSlashComponent := false
	for _, c := range in.Components {
		if c == "" || strings.IndexByte(c, 0) >= 0 {
			return diff.Selection{}, &diff.OutsideRootError{Path: c, Detail: "empty or NUL-containing component"}
		}
		if strings.IndexByte(c, '/') >= 0 {
			hasSlashComponent = true
		}
	}
	if err := ctx.Err(); err != nil {
		return diff.Selection{}, err
	}
	if s == nil {
		return defaultUnrestrictedSelection(in.Kind, in.Shape), nil
	}
	if hasSlashComponent {
		return s.ps.selectComponentsWithSlash(ctx, in.Components, in.Kind, in.Shape, s.attrs)
	}
	var base string
	if len(in.Components) > 1 {
		base = strings.Join(in.Components[:len(in.Components)-1], "/") + "/"
	}
	entryName := in.Components[len(in.Components)-1]
	return s.ps.selectTreeEntryVerified(ctx, base, entryName, in.Kind, in.Shape, -1, s.attrs)
}

func defaultUnrestrictedSelection(kind diff.SubjectKind, shape diff.Shape) diff.Selection {
	if kind == diff.SubjectDirectory {
		desc := diff.DescendantsInclude
		if shape == diff.ShapeTopLevel {
			desc = diff.DescendantsExclude
		}
		return diff.Selection{
			Select:      shape == diff.ShapeTopLevel || shape == diff.ShapeDirectories,
			Descendants: desc,
		}
	}
	return diff.Selection{
		Select:      true,
		Descendants: diff.DescendantsExclude,
	}
}

// SelectTreeEntry evaluates shape-aware tree-entry interest and subtree pruning
// rules for an entry named entryName inside containing directory base (where
// base is "" at the tree root or ends with '/').
func (p Pathspec) SelectTreeEntry(
	ctx context.Context,
	base string,
	entryName string,
	kind diff.SubjectKind,
	shape diff.Shape,
	attrs attr.Reader,
) (diff.Selection, error) {
	if ctx == nil {
		panic("pathspec: nil context.Context in SelectTreeEntry is misuse")
	}
	return p.selectTreeEntryWithMaxDepth(ctx, base, entryName, kind, shape, -1, attrs)
}

// SelectTreeEntryMaxDepth evaluates tree-entry interest and subtree pruning
// while bounding intervening directory components below each non-wildcard item
// match to at most maxDepth (with maxDepth < 0 unbounded and maxDepth == 0
// permitting immediate entries only).
func (p Pathspec) SelectTreeEntryMaxDepth(
	ctx context.Context,
	base string,
	entryName string,
	kind diff.SubjectKind,
	shape diff.Shape,
	maxDepth int,
	attrs attr.Reader,
) (diff.Selection, error) {
	if ctx == nil {
		panic("pathspec: nil context.Context in SelectTreeEntryMaxDepth is misuse")
	}
	return p.selectTreeEntryWithMaxDepth(ctx, base, entryName, kind, shape, maxDepth, attrs)
}

// CanSubtreeMatchMaxDepth reports whether any file inside the directory or
// submodule rooted at dirPath (a slash-separated root-relative path without
// trailing '/') can match p under maxDepth.
func (p Pathspec) CanSubtreeMatchMaxDepth(dirPath string, maxDepth int) (bool, error) {
	if err := ValidateTreePath(dirPath, false); err != nil {
		return false, err
	}
	return p.canSubtreeHaveSelectedEntries(dirPath+"/", diff.ShapeFilesOnly, maxDepth), nil
}

func (p Pathspec) selectTreeEntryWithMaxDepth(
	ctx context.Context,
	base string,
	entryName string,
	kind diff.SubjectKind,
	shape diff.Shape,
	maxDepth int,
	attrs attr.Reader,
) (diff.Selection, error) {
	if base != "" {
		if !strings.HasSuffix(base, "/") {
			return diff.Selection{}, &diff.OutsideRootError{Path: base, Detail: "containing base must be empty or end with '/'"}
		}
		if err := ValidateTreePath(strings.TrimSuffix(base, "/"), false); err != nil {
			return diff.Selection{}, err
		}
	}
	if err := ValidateTreePath(entryName, false); err != nil || strings.IndexByte(entryName, '/') >= 0 {
		return diff.Selection{}, &diff.OutsideRootError{Path: base + entryName, Detail: "invalid tree entry component"}
	}
	if err := ctx.Err(); err != nil {
		return diff.Selection{}, err
	}
	return p.selectTreeEntryVerified(ctx, base, entryName, kind, shape, maxDepth, attrs)
}

func (p Pathspec) selectTreeEntryVerified(
	ctx context.Context,
	base string,
	entryName string,
	kind diff.SubjectKind,
	shape diff.Shape,
	maxDepth int,
	attrs attr.Reader,
) (diff.Selection, error) {
	recursive := shape != diff.ShapeTopLevel

	if kind != diff.SubjectDirectory {
		if p.hasAttrs && attrs == nil {
			return diff.Selection{Select: false, Descendants: diff.DescendantsExclude}, &attr.UnavailableError{
				Path:   base + entryName,
				Detail: "attribute predicates require a supplied attr.Reader",
			}
		}
		matched, err := p.anyItemMatchesNonDir(ctx, p.positiveItems(), base, entryName, kind, maxDepth, attrs)
		if err != nil || !matched {
			return diff.Selection{Select: false, Descendants: diff.DescendantsExclude}, err
		}
		if p.hasExclude {
			excluded, eErr := p.anyItemMatchesNonDir(ctx, p.excludes, base, entryName, kind, maxDepth, attrs)
			if eErr != nil || excluded {
				return diff.Selection{Select: false, Descendants: diff.DescendantsExclude}, eErr
			}
		}
		return diff.Selection{Select: true, Descendants: diff.DescendantsExclude}, nil
	}

	// Directory entry: check positive interest and verify containing base is not
	// already unconditionally excluded. Attribute predicates never apply to or
	// query directory entries.
	if !p.anyItemInterestedInDir(p.positiveItems(), base, entryName, recursive, maxDepth) {
		return diff.Selection{Select: false, Descendants: diff.DescendantsExclude}, nil
	}
	if p.hasExclude && maxDepth < 0 && p.isDirUnconditionallyExcluded(base) {
		return diff.Selection{Select: false, Descendants: diff.DescendantsExclude}, nil
	}

	selectDir := shape == diff.ShapeTopLevel || shape == diff.ShapeDirectories
	desc := diff.DescendantsExclude
	if shape != diff.ShapeTopLevel {
		childBase := base + entryName + "/"
		if p.canSubtreeHaveSelectedEntries(childBase, shape, maxDepth) {
			desc = diff.DescendantsInclude
		}
	}
	return diff.Selection{
		Select:      selectDir,
		Descendants: desc,
	}, nil
}

func (p Pathspec) anyItemMatchesNonDir(
	ctx context.Context,
	items []CompiledItem,
	base string,
	entryName string,
	kind diff.SubjectKind,
	maxDepth int,
	attrs attr.Reader,
) (bool, error) {
	for _, item := range items {
		matched, err := itemMatchesNonDir(ctx, item, base, entryName, kind, maxDepth, attrs)
		if err != nil {
			return false, err
		}
		if matched {
			return true, nil
		}
	}
	return false, nil
}

func itemMatchesNonDir(
	ctx context.Context,
	item CompiledItem,
	base string,
	entryName string,
	kind diff.SubjectKind,
	maxDepth int,
	attrs attr.Reader,
) (bool, error) {
	// 1. Verify exact case-sensitive command prefix when present.
	if item.PrefixLen > 0 {
		switch {
		case len(base) >= item.PrefixLen:
			if base[:item.PrefixLen] != item.Match[:item.PrefixLen] {
				return false, nil
			}
		case kind == diff.SubjectSubmodule &&
			len(base)+len(entryName)+1 == item.PrefixLen &&
			item.Match[item.PrefixLen-1] == '/':
			if base != item.Match[:len(base)] || entryName != item.Match[len(base):item.PrefixLen-1] {
				return false, nil
			}
		default:
			return false, nil
		}
	}

	// 2. Literal directory-prefix match covering base.
	pathMatched := false
	if len(base) >= len(item.Match) && isDirBoundaryPrefix(item, base, item.Match) {
		if maxDepth >= 0 && !withinPathDepth(dirPrefixRemainder(base, item.Match), 0, maxDepth) {
			// A literal enclosing match exceeding maxDepth must not fall through to
			// wildcard evaluation for the same item.
			return false, nil
		}
		pathMatched = true
	}

	// 3. Literal exact entry match (or submodule trailing-slash match).
	if !pathMatched && len(base) < len(item.Match) && equalPrefixSensitive(item, base, item.Match[:len(base)]) {
		rem := item.Match[len(base):]
		switch {
		case len(entryName) == len(rem) && equalBytes(item.CaseFold, entryName, rem):
			pathMatched = true
		case kind == diff.SubjectSubmodule &&
			len(rem) == len(entryName)+1 &&
			rem[len(rem)-1] == '/' &&
			equalBytes(item.CaseFold, entryName, rem[:len(entryName)]):
			pathMatched = true
		}
	}

	// 4. Wildcard match on the full path after the command prefix.
	fullPath := base + entryName
	if !pathMatched && item.hasWildcard() && len(base) >= item.PrefixLen {
		if item.matcher.Match(fullPath[item.PrefixLen:]) {
			pathMatched = true
		}
	}

	if !pathMatched {
		return false, nil
	}
	if len(item.Attrs) == 0 {
		return true, nil
	}
	return evalAttrPredicates(ctx, attrs, fullPath, item.Attrs)
}

func (p Pathspec) anyItemInterestedInDir(
	items []CompiledItem,
	base string,
	entryName string,
	recursive bool,
	maxDepth int,
) bool {
	customCompiler := p.globCompiler != nil
	for _, item := range items {
		if itemInterestedInDir(item, base, entryName, recursive, maxDepth, customCompiler) {
			return true
		}
	}
	return false
}

func itemInterestedInDir(
	item CompiledItem,
	base string,
	entryName string,
	recursive bool,
	maxDepth int,
	customCompiler bool,
) bool {
	// 1. Enclosing literal directory match covering base.
	if len(base) >= len(item.Match) && isDirBoundaryPrefix(item, base, item.Match) {
		if maxDepth >= 0 {
			return withinPathDepth(dirPrefixRemainder(base, item.Match), 0, maxDepth)
		}
		return true
	}

	// 2. Leading directory prefix or exact directory match (comparing containing
	// base with command-prefix case preserved and entryName with CaseFold).
	if len(base) < len(item.Match) && equalPrefixSensitive(item, base, item.Match[:len(base)]) {
		rem := item.Match[len(base):]
		if len(entryName) <= len(rem) &&
			(len(rem) == len(entryName) || rem[len(entryName)] == '/') &&
			equalBytes(item.CaseFold, entryName, rem[:len(entryName)]) {
			return true
		}
	}

	// 3. Wildcard match or recursive wildcard directory interest.
	if !item.hasWildcard() {
		return false
	}
	if customCompiler {
		if !dirBaseCompatibleWithPrefix(item, base) {
			return false
		}
		if len(base) >= item.PrefixLen && item.matcher.Match((base + entryName)[item.PrefixLen:]) {
			return true
		}
		return recursive
	}
	if !dirBaseCompatibleWithWildcard(item, base) {
		return false
	}
	if len(base) >= item.PrefixLen && item.matcher.Match((base + entryName)[item.PrefixLen:]) {
		return true
	}
	return recursive
}

// isDirUnconditionallyExcluded reports whether an attribute-free exclude item
// literally covers dirBase (which is "" at root or ends with '/').
func (p Pathspec) isDirUnconditionallyExcluded(dirBase string) bool {
	for _, exc := range p.excludes {
		if len(exc.Attrs) > 0 {
			continue
		}
		if len(dirBase) >= len(exc.Match) && isDirBoundaryPrefix(exc, dirBase, exc.Match) {
			return true
		}
	}
	return false
}

// canSubtreeHaveSelectedEntries reports whether any entry inside childBase
// (which ends with '/') can be selected under shape after inclusions and
// exclusions.
func (p Pathspec) canSubtreeHaveSelectedEntries(childBase string, shape diff.Shape, maxDepth int) bool {
	if shape == diff.ShapeTopLevel {
		return false
	}
	if maxDepth < 0 && p.isDirUnconditionallyExcluded(childBase) {
		return false
	}

	customCompiler := p.globCompiler != nil
	for _, item := range p.positiveItems() {
		if maxDepth < 0 && shape == diff.ShapeFilesOnly && isPositiveItemShadowedInFilesOnly(item, p.excludes, customCompiler) {
			continue
		}
		if len(childBase) >= len(item.Match) && isDirBoundaryPrefix(item, childBase, item.Match) {
			if maxDepth < 0 || withinPathDepth(dirPrefixRemainder(childBase, item.Match), 0, maxDepth) {
				return true
			}
			continue
		}
		if len(childBase) < len(item.Match) && equalPrefixSensitive(item, childBase, item.Match[:len(childBase)]) {
			return true
		}
		if !item.hasWildcard() {
			continue
		}
		if customCompiler {
			if !dirBaseCompatibleWithPrefix(item, childBase) {
				continue
			}
			if shape == diff.ShapeDirectories || itemWildcardCanMatchInSubtree(item, childBase) {
				return true
			}
			continue
		}
		if dirBaseCompatibleWithWildcard(item, childBase) {
			if shape == diff.ShapeDirectories || itemWildcardCanMatchInSubtree(item, childBase) {
				return true
			}
		}
	}
	return false
}

func itemWildcardCanMatchInSubtree(item CompiledItem, childBase string) bool {
	if item.PrefixLen > 0 {
		if len(childBase) < item.PrefixLen {
			return strings.HasPrefix(item.Match[:item.PrefixLen], childBase)
		}
		if childBase[:item.PrefixLen] != item.Match[:item.PrefixLen] {
			return false
		}
	}
	if sm, ok := item.matcher.(pattern.SubtreeMatcher); ok {
		return sm.CanMatchInSubtree(childBase[item.PrefixLen:])
	}
	return true
}

func isPositiveItemShadowedInFilesOnly(item CompiledItem, excludes []CompiledItem, customCompiler bool) bool {
	for _, exc := range excludes {
		if len(exc.Attrs) > 0 {
			continue
		}
		if item.CaseFold && !exc.CaseFold {
			continue
		}
		if item.CaseFold && item.PrefixLen < exc.PrefixLen {
			continue
		}
		if !item.hasWildcard() {
			if isDirBoundaryPrefix(exc, item.Match, exc.Match) {
				return true
			}
			if !exc.hasWildcard() && len(item.Match) == len(exc.Match) && equalPrefixSensitive(exc, item.Match, exc.Match) {
				return true
			}
			continue
		}
		if exc.Mode == item.Mode && exc.CaseFold == item.CaseFold && exc.Match == item.Match && exc.PrefixLen == item.PrefixLen {
			return true
		}
		if customCompiler {
			continue
		}
		fixed := item.Match[:item.NoWildcardLen]
		if slash := strings.LastIndexByte(fixed, '/'); slash >= 0 {
			if isDirBoundaryPrefix(exc, fixed[:slash+1], exc.Match) {
				return true
			}
		}
	}
	return false
}

// selectComponentsWithSlash evaluates a structural selection whose stored
// components contain at least one literal '/' byte without flattening that
// component into multiple path segments.
func (p Pathspec) selectComponentsWithSlash(
	ctx context.Context,
	comps []string,
	kind diff.SubjectKind,
	shape diff.Shape,
	attrs attr.Reader,
) (diff.Selection, error) {
	recursive := shape != diff.ShapeTopLevel
	joined := strings.Join(comps, "/")

	if kind != diff.SubjectDirectory {
		if p.hasAttrs && attrs == nil {
			return diff.Selection{Select: false, Descendants: diff.DescendantsExclude}, &attr.UnavailableError{
				Path:   joined,
				Detail: "attribute predicates require a supplied attr.Reader",
			}
		}
		matched, err := p.anyItemMatchesComponents(ctx, p.positiveItems(), comps, joined, kind, attrs)
		if err != nil || !matched {
			return diff.Selection{Select: false, Descendants: diff.DescendantsExclude}, err
		}
		if p.hasExclude {
			excluded, eErr := p.anyItemMatchesComponents(ctx, p.excludes, comps, joined, kind, attrs)
			if eErr != nil || excluded {
				return diff.Selection{Select: false, Descendants: diff.DescendantsExclude}, eErr
			}
		}
		return diff.Selection{Select: true, Descendants: diff.DescendantsExclude}, nil
	}

	parentComps := comps[:len(comps)-1]
	if !p.anyItemInterestedInDirComponents(p.positiveItems(), comps, recursive) {
		return diff.Selection{Select: false, Descendants: diff.DescendantsExclude}, nil
	}
	if p.hasExclude && p.isComponentsUnconditionallyExcluded(parentComps) {
		return diff.Selection{Select: false, Descendants: diff.DescendantsExclude}, nil
	}

	selectDir := shape == diff.ShapeTopLevel || shape == diff.ShapeDirectories
	desc := diff.DescendantsExclude
	if shape != diff.ShapeTopLevel && p.canComponentSubtreeHaveSelectedEntries(comps, shape) {
		desc = diff.DescendantsInclude
	}
	return diff.Selection{Select: selectDir, Descendants: desc}, nil
}

func (p Pathspec) anyItemMatchesComponents(
	ctx context.Context,
	items []CompiledItem,
	comps []string,
	joined string,
	kind diff.SubjectKind,
	attrs attr.Reader,
) (bool, error) {
	for _, item := range items {
		matched, err := itemMatchesComponents(ctx, item, comps, joined, kind, p.globCompiler != nil, attrs)
		if err != nil {
			return false, err
		}
		if matched {
			return true, nil
		}
	}
	return false, nil
}

func itemMatchesComponents(
	ctx context.Context,
	item CompiledItem,
	comps []string,
	joined string,
	kind diff.SubjectKind,
	customCompiler bool,
	attrs attr.Reader,
) (bool, error) {
	prefComps := splitTrimSlash(item.Match[:item.PrefixLen])
	if len(prefComps) > 0 {
		switch {
		case len(comps) > len(prefComps):
			if !componentsPrefixEqual(comps, prefComps, false) {
				return false, nil
			}
		case kind == diff.SubjectSubmodule &&
			len(comps) == len(prefComps) &&
			item.Match[item.PrefixLen-1] == '/':
			if !componentsPrefixEqual(comps, prefComps, false) {
				return false, nil
			}
		default:
			return false, nil
		}
	}

	pathMatched := false
	if item.Match == "" {
		pathMatched = true
	} else {
		matchComps := splitTrimSlash(item.Match)
		hasTrailSlash := strings.HasSuffix(item.Match, "/")
		switch {
		case len(comps) > len(matchComps):
			if componentsMatchWithPrefix(item, comps[:len(matchComps)], matchComps, len(prefComps)) {
				pathMatched = true
			}
		case len(comps) == len(matchComps) && (!hasTrailSlash || kind == diff.SubjectSubmodule):
			if componentsMatchWithPrefix(item, comps, matchComps, len(prefComps)) {
				pathMatched = true
			}
		}
	}

	if !pathMatched && item.hasWildcard() && len(comps) > len(prefComps) {
		relComps := comps[len(prefComps):]
		relPat := item.Match[item.PrefixLen:]
		pathMatched = matchWildcardComponents(item, relPat, relComps, customCompiler)
	}

	if !pathMatched {
		return false, nil
	}
	if len(item.Attrs) == 0 {
		return true, nil
	}
	return evalAttrPredicates(ctx, attrs, joined, item.Attrs)
}

func (p Pathspec) anyItemInterestedInDirComponents(items []CompiledItem, comps []string, recursive bool) bool {
	parentComps := comps[:len(comps)-1]
	customCompiler := p.globCompiler != nil
	for _, item := range items {
		prefComps := splitTrimSlash(item.Match[:item.PrefixLen])
		if item.Match == "" {
			return true
		}
		matchComps := splitTrimSlash(item.Match)
		// Enclosing literal ancestor covering parentComps.
		if len(parentComps) >= len(matchComps) &&
			componentsMatchWithPrefix(item, parentComps[:len(matchComps)], matchComps, len(prefComps)) {
			return true
		}
		// Exact or leading literal directory component prefix.
		if len(comps) <= len(matchComps) &&
			componentsMatchWithPrefix(item, parentComps, matchComps[:len(parentComps)], len(prefComps)) &&
			equalBytes(item.CaseFold, comps[len(comps)-1], matchComps[len(comps)-1]) {
			return true
		}
		if !item.hasWildcard() {
			continue
		}
		if !parentCompsCompatibleWithWildcard(item, parentComps, prefComps, customCompiler) {
			continue
		}
		if len(comps) > len(prefComps) &&
			matchWildcardComponents(item, item.Match[item.PrefixLen:], comps[len(prefComps):], customCompiler) {
			return true
		}
		if recursive {
			return true
		}
	}
	return false
}

func (p Pathspec) isComponentsUnconditionallyExcluded(dirComps []string) bool {
	for _, exc := range p.excludes {
		if len(exc.Attrs) > 0 {
			continue
		}
		if exc.Match == "" {
			return true
		}
		prefComps := splitTrimSlash(exc.Match[:exc.PrefixLen])
		matchComps := splitTrimSlash(exc.Match)
		if len(dirComps) >= len(matchComps) &&
			componentsMatchWithPrefix(exc, dirComps[:len(matchComps)], matchComps, len(prefComps)) {
			return true
		}
	}
	return false
}

func (p Pathspec) canComponentSubtreeHaveSelectedEntries(dirComps []string, shape diff.Shape) bool {
	if shape == diff.ShapeTopLevel {
		return false
	}
	if p.isComponentsUnconditionallyExcluded(dirComps) {
		return false
	}
	customCompiler := p.globCompiler != nil
	for _, item := range p.positiveItems() {
		if shape == diff.ShapeFilesOnly && isPositiveItemShadowedInFilesOnly(item, p.excludes, customCompiler) {
			continue
		}
		if item.Match == "" {
			return true
		}
		prefComps := splitTrimSlash(item.Match[:item.PrefixLen])
		matchComps := splitTrimSlash(item.Match)
		if len(dirComps) >= len(matchComps) &&
			componentsMatchWithPrefix(item, dirComps[:len(matchComps)], matchComps, len(prefComps)) {
			return true
		}
		if len(dirComps) < len(matchComps) &&
			componentsMatchWithPrefix(item, dirComps, matchComps[:len(dirComps)], len(prefComps)) {
			return true
		}
		if !item.hasWildcard() {
			continue
		}
		if parentCompsCompatibleWithWildcard(item, dirComps, prefComps, customCompiler) {
			if shape == diff.ShapeDirectories {
				return true
			}
			if customCompiler {
				if len(dirComps) < len(prefComps) || anyComponentHasSlash(dirComps[len(prefComps):]) {
					return true
				}
				if itemWildcardCanMatchInSubtree(item, strings.Join(dirComps, "/")+"/") {
					return true
				}
				continue
			}
			if item.Mode == PatternGlob {
				if len(dirComps) < len(prefComps) {
					return true
				}
				patComps, okPat := splitGlobComponents(item.Match[item.PrefixLen:])
				if okPat && canGlobComponentsMatchSubtree(patComps, dirComps[len(prefComps):], item.CaseFold) {
					return true
				}
				continue
			}
			return true
		}
	}
	return false
}

func matchWildcardComponents(item CompiledItem, relPat string, relComps []string, customCompiler bool) bool {
	if customCompiler {
		return item.matcher.Match(strings.Join(relComps, "/"))
	}
	if item.Mode == PatternGlob {
		patComps, okPat := splitGlobComponents(relPat)
		if !okPat {
			return false
		}
		return matchGlobComponents(patComps, relComps, item.CaseFold)
	}
	// PatternDefault: literal directory components ahead of the first wildcard
	// component must match relComps element-for-element so a stored '/' in a
	// component cannot satisfy an unsplit literal directory boundary.
	patComps := strings.Split(relPat, "/")
	litComps := leadingLiteralComponentCount(patComps)
	if len(relComps) <= litComps {
		return false
	}
	for i := range litComps {
		if !equalBytes(item.CaseFold, relComps[i], patComps[i]) {
			return false
		}
	}
	return item.matcher.Match(strings.Join(relComps, "/"))
}

// splitGlobComponents splits a pathname-mode wildmatch pattern on unescaped
// '/' and escaped '\/' separators while keeping '[...]' bracket expressions
// (including slashes inside brackets) intact. It returns ok=false on malformed
// trailing backslashes or unclosed bracket expressions.
func splitGlobComponents(pat string) ([]string, bool) {
	var out []string
	var cur strings.Builder

	for i := 0; i < len(pat); {
		switch pat[i] {
		case '\\':
			if i+1 >= len(pat) {
				return nil, false
			}
			if pat[i+1] == '/' {
				out = append(out, cur.String())
				cur.Reset()
				i += 2
				continue
			}
			cur.WriteByte('\\')
			cur.WriteByte(pat[i+1])
			i += 2

		case '/':
			out = append(out, cur.String())
			cur.Reset()
			i++

		case '[':
			cur.WriteByte('[')
			i++
			if i >= len(pat) {
				return nil, false
			}
			if pat[i] == '!' || pat[i] == '^' {
				cur.WriteByte(pat[i])
				i++
				if i >= len(pat) {
					return nil, false
				}
			}
			first := true
			closed := false
			for i < len(pat) {
				if !first && pat[i] == ']' {
					cur.WriteByte(']')
					i++
					closed = true
					break
				}
				first = false
				if pat[i] == '\\' {
					if i+1 >= len(pat) {
						return nil, false
					}
					cur.WriteByte('\\')
					cur.WriteByte(pat[i+1])
					i += 2
					continue
				}
				if pat[i] == '[' && i+1 < len(pat) && pat[i+1] == ':' {
					relEnd := strings.IndexByte(pat[i+2:], ']')
					if relEnd < 0 {
						return nil, false
					}
					if relEnd > 0 && pat[i+2+relEnd-1] == ':' {
						cur.WriteString(pat[i : i+2+relEnd+1])
						i += 2 + relEnd + 1
						continue
					}
				}
				cur.WriteByte(pat[i])
				i++
			}
			if !closed {
				return nil, false
			}

		default:
			cur.WriteByte(pat[i])
			i++
		}
	}
	out = append(out, cur.String())
	return out, true
}

func anyComponentHasSlash(comps []string) bool {
	for _, c := range comps {
		if strings.IndexByte(c, '/') >= 0 {
			return true
		}
	}
	return false
}

func parentCompsCompatibleWithWildcard(item CompiledItem, dirComps, prefComps []string, customCompiler bool) bool {
	prefCheck := min(len(dirComps), len(prefComps))
	if !componentsPrefixEqual(dirComps[:prefCheck], prefComps[:prefCheck], false) {
		return false
	}
	if customCompiler || len(dirComps) <= len(prefComps) {
		return true
	}
	relDirComps := dirComps[len(prefComps):]
	patComps := strings.Split(item.Match[item.PrefixLen:], "/")
	litComps := leadingLiteralComponentCount(patComps)
	limit := min(len(relDirComps), litComps)
	for i := range limit {
		if !equalBytes(item.CaseFold, relDirComps[i], patComps[i]) {
			return false
		}
	}
	return true
}

func matchGlobComponents(patComps, subjComps []string, caseFold bool) bool {
	m, n := len(patComps), len(subjComps)
	dp := make([]bool, n+1)
	next := make([]bool, n+1)
	dp[0] = true

	for i := range m {
		clear(next)
		if isDoubleStarComponent(patComps[i]) {
			seen := false
			for j := 0; j <= n; j++ {
				if dp[j] {
					seen = true
				}
				next[j] = seen
			}
		} else {
			p := wildmatch.Compile(patComps[i], wildmatch.Options{Pathname: true, CaseFold: caseFold})
			for j := range n {
				if dp[j] && p.Match(subjComps[j]) {
					next[j+1] = true
				}
			}
		}
		dp, next = next, dp
	}
	return dp[n]
}

func canGlobComponentsMatchSubtree(patComps, dirComps []string, caseFold bool) bool {
	m, n := len(patComps), len(dirComps)
	dp := make([]bool, n+1)
	next := make([]bool, n+1)
	dp[0] = true

	for i := range m {
		clear(next)
		if isDoubleStarComponent(patComps[i]) {
			seen := false
			for j := 0; j <= n; j++ {
				if dp[j] {
					seen = true
				}
				next[j] = seen
			}
			// A component-bounded '**' reaching the end of dirComps can also
			// consume one or more descendant components inside dirComps.
			if next[n] {
				return true
			}
		} else {
			p := wildmatch.Compile(patComps[i], wildmatch.Options{Pathname: true, CaseFold: caseFold})
			for j := range n {
				if dp[j] && p.Match(dirComps[j]) {
					next[j+1] = true
				}
			}
		}
		dp, next = next, dp
		// If all dirComps are matched and remaining pattern components exist,
		// a descendant inside dirComps may still match.
		if dp[n] && i+1 < m {
			return true
		}
	}
	return false
}

func isDoubleStarComponent(comp string) bool {
	if len(comp) < 2 {
		return false
	}
	for i := 0; i < len(comp); i++ {
		if comp[i] != '*' {
			return false
		}
	}
	return true
}

func leadingLiteralComponentCount(patComps []string) int {
	for i, c := range patComps {
		if firstWildcardIndex(c) < len(c) {
			return i
		}
	}
	return len(patComps)
}

func splitTrimSlash(s string) []string {
	s = strings.TrimSuffix(s, "/")
	if s == "" {
		return nil
	}
	return strings.Split(s, "/")
}

func componentsPrefixEqual(a, b []string, caseFold bool) bool {
	if len(a) < len(b) {
		return false
	}
	for i := range b {
		if !equalBytes(caseFold, a[i], b[i]) {
			return false
		}
	}
	return true
}

func componentsMatchWithPrefix(item CompiledItem, subj, pat []string, prefCount int) bool {
	if len(subj) != len(pat) {
		return false
	}
	for i := range subj {
		fold := item.CaseFold && i >= prefCount
		if !equalBytes(fold, subj[i], pat[i]) {
			return false
		}
	}
	return true
}

// equalPrefixSensitive compares equal-length prefixes a and b, keeping bytes
// within item.PrefixLen case-sensitive even when item.CaseFold is enabled.
func equalPrefixSensitive(item CompiledItem, a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	if !item.CaseFold {
		return a == b
	}
	pref := min(len(a), item.PrefixLen)
	if pref > 0 && a[:pref] != b[:pref] {
		return false
	}
	return equalBytes(true, a[pref:], b[pref:])
}

// isDirBoundaryPrefix reports whether dirBase ("" or ending in '/') lies at or
// beneath the directory boundary named by match.
func isDirBoundaryPrefix(item CompiledItem, dirBase, match string) bool {
	if len(dirBase) < len(match) {
		return false
	}
	if !equalPrefixSensitive(item, dirBase[:len(match)], match) {
		return false
	}
	return len(match) == 0 || match[len(match)-1] == '/' || (len(dirBase) > len(match) && dirBase[len(match)] == '/')
}

// dirBaseCompatibleWithPrefix reports whether containing directory base agrees
// with the literal case-sensitive command prefix of item.
func dirBaseCompatibleWithPrefix(item CompiledItem, base string) bool {
	if base == "" || item.PrefixLen == 0 {
		return true
	}
	n := min(len(base), item.PrefixLen)
	return base[:n] == item.Match[:n]
}

// dirBaseCompatibleWithWildcard reports whether containing directory base
// agrees with the non-wildcard prefix of item.
func dirBaseCompatibleWithWildcard(item CompiledItem, base string) bool {
	if base == "" {
		return true
	}
	n := min(len(base), item.NoWildcardLen)
	return equalPrefixSensitive(item, base[:n], item.Match[:n])
}

func dirPrefixRemainder(base, match string) string {
	if len(match) == 0 {
		return base
	}
	if match[len(match)-1] == '/' {
		return base[len(match):]
	}
	if len(base) > len(match) && base[len(match)] == '/' {
		return base[len(match)+1:]
	}
	return ""
}

func splitBaseAndEntry(path string) (base, entry string) {
	if idx := strings.LastIndexByte(path, '/'); idx >= 0 {
		return path[:idx+1], path[idx+1:]
	}
	return "", path
}
