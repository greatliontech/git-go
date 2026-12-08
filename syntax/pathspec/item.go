package pathspec

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
)

// Scope selects the candidate scope when a Pathspec has no positive items
// (either an empty pathspec or an exclude-only pathspec).
type Scope uint8

const (
	// ScopeWholeTree selects the entire tree from its root when no positive
	// item is present (the default scope).
	ScopeWholeTree Scope = iota
	// ScopePrefix selects the subtree under the command prefix when no positive
	// item is present.
	ScopePrefix
)

// String returns a human-readable name for s.
func (s Scope) String() string {
	switch s {
	case ScopeWholeTree:
		return "whole-tree"
	case ScopePrefix:
		return "prefix"
	default:
		return fmt.Sprintf("Scope(%d)", uint8(s))
	}
}

// PatternMode selects how a pathspec item interprets wildcard and escape bytes.
type PatternMode uint8

const (
	// PatternDefault matches the item's full relative pattern (after the literal
	// command prefix) with byte wildmatch without its pathname flag, so '*',
	// '?', and '[...]' can match '/'.
	PatternDefault PatternMode = iota
	// PatternLiteral disables wildcard and backslash interpretation while retaining
	// literal equality and directory-prefix matching.
	PatternLiteral
	// PatternGlob matches the item's full relative pattern (after the literal
	// command prefix) with byte wildmatch in pathname mode, so '*', '?', and
	// '[...]' do not match '/' and component-boundary '**' spans directories.
	PatternGlob
)

// String returns a human-readable name for m.
func (m PatternMode) String() string {
	switch m {
	case PatternDefault:
		return "default"
	case PatternLiteral:
		return "literal"
	case PatternGlob:
		return "glob"
	default:
		return fmt.Sprintf("PatternMode(%d)", uint8(m))
	}
}

// ItemSpec describes a single pathspec item for direct construction without
// magic strings or escaping.
type ItemSpec struct {
	// Path is the item's path or byte pattern, interpreted relative to Spec.Prefix
	// unless FromTop is true.
	Path string
	// Original optionally records the raw caller or magic-prefixed item string
	// (such as ":(top,glob)src/*.go") for CompiledItem.Original and diagnostic
	// reporting on InvalidPathspecError.Item. When empty, Path is used.
	Original string
	// FromTop disregards Spec.Prefix and interprets Path from the tree root
	// (corresponds to `:(top)` or `:/`).
	FromTop bool
	// Mode selects default, literal, or glob pattern matching.
	Mode PatternMode
	// CaseFold enables ASCII case-insensitive matching outside the literal
	// command prefix (corresponds to `:(icase)`).
	CaseFold bool
	// Exclude marks the item as an exclusion (corresponds to `:(exclude)`, `:!`, or `:^`).
	Exclude bool
	// Attrs holds conjoined attribute requirements for the item (corresponds
	// to `:(attr:...)`).
	Attrs []AttrPredicate
}

// Spec configures direct construction of a Pathspec via New.
type Spec struct {
	// Prefix is the explicit command prefix from the tree root (such as "" or "sub/dir").
	Prefix string
	// EmptyScope is the candidate scope when Items contains no positive item.
	EmptyScope Scope
	// Items holds the positive and negative item specifications in order.
	Items []ItemSpec
	// GlobCompiler optionally compiles wildcard patterns in Items.
	// When nil, New defaults to [wildmatch.Compiler].
	GlobCompiler pattern.GlobCompiler
}

// CompiledItem is an immutable compiled pathspec item within a Pathspec.
type CompiledItem struct {
	// Original records the raw pathspec string supplied to Parse or ItemSpec.Original.
	Original string
	// Match is the normalized root-relative pattern combining any active command
	// prefix with the item's relative path.
	Match string
	// PrefixLen is the byte length of the literal, case-sensitive command prefix
	// at the start of Match (always ending at a '/' boundary when non-zero).
	PrefixLen int
	// NoWildcardLen is the byte length of Match preceding the first wildmatch
	// metacharacter ('*', '?', '[', or '\\') at or after PrefixLen (equal to
	// len(Match) for literal items and items without wildmatch metacharacters).
	NoWildcardLen int
	// FromTop reports whether the item ignored the command prefix (`:(top)` / `:/`).
	FromTop bool
	// Mode records the item's pattern matching mode (default, literal, or glob).
	Mode PatternMode
	// CaseFold reports whether ASCII case-insensitive matching is enabled outside
	// the literal command prefix.
	CaseFold bool
	// Exclude reports whether the item is a negative exclusion rule.
	Exclude bool
	// Attrs holds the item's conjoined attribute predicates.
	Attrs   []AttrPredicate
	matcher pattern.Matcher
}

func (it CompiledItem) hasWildcard() bool {
	return it.NoWildcardLen < len(it.Match)
}

// Pathspec is an immutable, reusable compiled pathspec value safe for
// concurrent use across goroutines.
type Pathspec struct {
	prefix         string
	emptyScope     Scope
	globCompiler   pattern.GlobCompiler
	items          []CompiledItem
	effectivePos   []CompiledItem
	excludes       []CompiledItem
	hasWildcard    bool
	hasExclude     bool
	hasAttrs       bool
	hasExplicitPos bool
}

var zeroWholeTreePos = []CompiledItem{{
	Mode: PatternLiteral,
}}

func (p Pathspec) positiveItems() []CompiledItem {
	if len(p.effectivePos) > 0 {
		return p.effectivePos
	}
	return zeroWholeTreePos
}

// New constructs a Pathspec directly from spec without parsing magic strings.
func New(spec Spec) (Pathspec, error) {
	if spec.EmptyScope > ScopePrefix {
		return Pathspec{}, &InvalidPathspecError{
			Item:   spec.EmptyScope.String(),
			Value:  spec.EmptyScope.String(),
			Detail: "unknown empty-positive scope",
		}
	}
	normPrefix, err := NormalizePrefix(spec.Prefix)
	if err != nil {
		return Pathspec{}, err
	}

	effCompiler, err := resolveGlobCompiler(spec.GlobCompiler)
	if err != nil {
		return Pathspec{}, err
	}

	compiled := make([]CompiledItem, 0, len(spec.Items))
	for _, it := range spec.Items {
		orig := it.Original
		if orig == "" {
			orig = it.Path
		}
		ci, cErr := compileItemSpec(it, orig, normPrefix, effCompiler)
		if cErr != nil {
			return Pathspec{}, cErr
		}
		compiled = append(compiled, ci)
	}
	return assemblePathspec(normPrefix, spec.EmptyScope, spec.GlobCompiler, compiled), nil
}

func resolveGlobCompiler(c pattern.GlobCompiler) (pattern.GlobCompiler, error) {
	if c == nil {
		return wildmatch.Compiler(), nil
	}
	if fn, ok := c.(pattern.GlobCompilerFunc); ok && fn == nil {
		return nil, &InvalidPathspecError{
			Item:   "GlobCompiler",
			Detail: "nil pattern.GlobCompilerFunc",
		}
	}
	return c, nil
}

// Prefix returns p's normalized command prefix (empty at the tree root, or
// slash-terminated such as "sub/dir/").
func (p Pathspec) Prefix() string { return p.prefix }

// EmptyScope returns p's configured no-positive scope.
func (p Pathspec) EmptyScope() Scope { return p.emptyScope }

// HasWildcard reports whether any item in p contains wildcard characters.
func (p Pathspec) HasWildcard() bool { return p.hasWildcard }

// HasExclude reports whether p contains any exclude items.
func (p Pathspec) HasExclude() bool { return p.hasExclude }

// HasAttrPredicates reports whether any item in p carries attribute predicates.
func (p Pathspec) HasAttrPredicates() bool { return p.hasAttrs }

// Items returns a deep copy of p's compiled items.
func (p Pathspec) Items() []CompiledItem {
	out := make([]CompiledItem, len(p.items))
	for i, it := range p.items {
		it.Attrs = slices.Clone(it.Attrs)
		out[i] = it
	}
	return out
}

// ToSpec returns a Spec that reconstructs an equivalent Pathspec when passed to
// New.
func (p Pathspec) ToSpec() Spec {
	items := make([]ItemSpec, len(p.items))
	for i, it := range p.items {
		if it.FromTop || p.prefix == "" {
			items[i] = ItemSpec{
				Original: it.Original,
				Path:     it.Match,
				FromTop:  it.FromTop,
				Mode:     it.Mode,
				CaseFold: it.CaseFold,
				Exclude:  it.Exclude,
				Attrs:    slices.Clone(it.Attrs),
			}
			continue
		}
		upCount := strings.Count(p.prefix[it.PrefixLen:], "/")
		rest := it.Match[it.PrefixLen:]
		var relPath string
		if upCount == 0 {
			if rest == "" {
				relPath = "."
			} else {
				relPath = rest
			}
		} else {
			if rest == "" {
				relPath = strings.TrimSuffix(strings.Repeat("../", upCount), "/")
			} else {
				relPath = strings.Repeat("../", upCount) + rest
			}
		}
		items[i] = ItemSpec{
			Original: it.Original,
			Path:     relPath,
			Mode:     it.Mode,
			CaseFold: it.CaseFold,
			Exclude:  it.Exclude,
			Attrs:    slices.Clone(it.Attrs),
		}
	}
	return Spec{
		Prefix:       p.prefix,
		EmptyScope:   p.emptyScope,
		Items:        items,
		GlobCompiler: p.globCompiler,
	}
}

func assemblePathspec(
	normPrefix string,
	emptyScope Scope,
	globCompiler pattern.GlobCompiler,
	items []CompiledItem,
) Pathspec {
	clonedItems := make([]CompiledItem, len(items))
	var pos []CompiledItem
	var exc []CompiledItem
	hasWildcard := false
	hasAttrs := false
	for i, it := range items {
		it.Attrs = slices.Clone(it.Attrs)
		clonedItems[i] = it
		if it.hasWildcard() {
			hasWildcard = true
		}
		if len(it.Attrs) > 0 {
			hasAttrs = true
		}
		if it.Exclude {
			exc = append(exc, it)
		} else {
			pos = append(pos, it)
		}
	}
	hasExplicitPos := len(pos) > 0
	if !hasExplicitPos {
		// Populate the implicit positive scope item when there are no positive items
		// (empty or exclude-only pathspec).
		scopeMatch := ""
		if emptyScope == ScopePrefix && normPrefix != "" {
			scopeMatch = normPrefix
		}
		pos = []CompiledItem{{
			Original:      scopeMatch,
			Match:         scopeMatch,
			PrefixLen:     len(scopeMatch),
			NoWildcardLen: len(scopeMatch),
			Mode:          PatternLiteral,
		}}
	}
	return Pathspec{
		prefix:         normPrefix,
		emptyScope:     emptyScope,
		globCompiler:   globCompiler,
		items:          clonedItems,
		effectivePos:   pos,
		excludes:       exc,
		hasWildcard:    hasWildcard,
		hasExclude:     len(exc) > 0,
		hasAttrs:       hasAttrs,
		hasExplicitPos: hasExplicitPos,
	}
}

func compileItemSpec(
	spec ItemSpec,
	original, normPrefix string,
	compiler pattern.GlobCompiler,
) (CompiledItem, error) {
	if strings.IndexByte(spec.Path, 0) >= 0 {
		return CompiledItem{}, &InvalidPathspecError{
			Item:   original,
			Value:  "\x00",
			Detail: "pathspec item contains NUL byte",
		}
	}
	if spec.Mode > PatternGlob {
		return CompiledItem{}, &InvalidPathspecError{
			Item:   original,
			Value:  spec.Mode.String(),
			Detail: "invalid pattern mode",
		}
	}
	var attrs []AttrPredicate
	if len(spec.Attrs) > 0 {
		attrs = slices.Clone(spec.Attrs)
		for _, a := range attrs {
			if err := a.Validate(); err != nil {
				var inv *InvalidPathspecError
				if errors.As(err, &inv) {
					inv.Item = original
					return CompiledItem{}, inv
				}
				return CompiledItem{}, err
			}
		}
	}

	if strings.HasPrefix(spec.Path, "/") {
		return CompiledItem{}, &InvalidPathspecError{
			Item:   original,
			Value:  spec.Path,
			Detail: "absolute host path is not a valid pathspec",
		}
	}
	effPrefix := normPrefix
	if spec.FromTop {
		effPrefix = ""
	}
	match, prefixLen, ok := normalizeRelativePath(effPrefix, spec.Path)
	if !ok {
		return CompiledItem{}, &InvalidPathspecError{
			Item:   original,
			Value:  spec.Path,
			Detail: "pathspec escapes tree root",
		}
	}

	noWildcardLen := len(match)
	if spec.Mode != PatternLiteral {
		rel := match[prefixLen:]
		noWildcardLen = prefixLen + firstWildcardIndex(rel)
	}

	var compiledMatcher pattern.Matcher
	if noWildcardLen < len(match) {
		relPattern := match[prefixLen:]
		globOpts := pattern.GlobOptions{
			Pathname: spec.Mode == PatternGlob,
			CaseFold: spec.CaseFold,
		}
		var err error
		compiledMatcher, err = compiler.CompileGlob(relPattern, globOpts)
		if err != nil {
			return CompiledItem{}, &InvalidPathspecError{
				Item:   original,
				Value:  relPattern,
				Detail: err.Error(),
				Err:    err,
			}
		}
		if isNilPatternMatcher(compiledMatcher) {
			return CompiledItem{}, &InvalidPathspecError{
				Item:   original,
				Value:  relPattern,
				Detail: "glob compiler returned nil matcher",
			}
		}
	}

	return CompiledItem{
		Original:      original,
		Match:         match,
		PrefixLen:     prefixLen,
		NoWildcardLen: noWildcardLen,
		FromTop:       spec.FromTop,
		Mode:          spec.Mode,
		CaseFold:      spec.CaseFold,
		Exclude:       spec.Exclude,
		Attrs:         attrs,
		matcher:       compiledMatcher,
	}, nil
}

func firstWildcardIndex(s string) int {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '*', '?', '[', '\\':
			return i
		}
	}
	return len(s)
}

func isNilPatternMatcher(m pattern.Matcher) bool {
	if m == nil {
		return true
	}
	fn, ok := m.(pattern.Func)
	return ok && fn == nil
}
