package pathspec

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/rules/attr"
)

// MatchKind classifies the specificity of a subject match against a Pathspec.
type MatchKind uint8

const (
	// MatchNone indicates the subject did not match (or was excluded).
	MatchNone MatchKind = iota
	// MatchRecursive indicates a recursive match through a literal leading
	// directory.
	MatchRecursive
	// MatchWildcard indicates a wildcard match.
	MatchWildcard
	// MatchExact indicates an exact match.
	MatchExact
)

// String returns a human-readable name for k.
func (k MatchKind) String() string {
	switch k {
	case MatchNone:
		return "none"
	case MatchRecursive:
		return "recursive"
	case MatchWildcard:
		return "wildcard"
	case MatchExact:
		return "exact"
	default:
		return fmt.Sprintf("MatchKind(%d)", uint8(k))
	}
}

// Matched reports whether k is a positive match (k != MatchNone).
func (k MatchKind) Matched() bool { return k != MatchNone }

// Match classifies a root-relative tree path of the given [diff.SubjectKind]
// against p, returning the most specific positive MatchKind or MatchNone if no
// positive item matches or any exclude item matches.
func (p Pathspec) Match(
	ctx context.Context,
	path string,
	kind diff.SubjectKind,
	attrs attr.Reader,
) (MatchKind, error) {
	return p.matchWithMaxDepth(ctx, path, kind, -1, attrs)
}

// MatchMaxDepth classifies path against p while bounding intervening directory
// components below each non-wildcard item match to at most maxDepth (with
// maxDepth < 0 unbounded and maxDepth == 0 permitting immediate files only).
// Matches established via wildcard evaluation ignore maxDepth, whereas exact,
// prefix, and literal-mode matches enforce it.
func (p Pathspec) MatchMaxDepth(
	ctx context.Context,
	path string,
	kind diff.SubjectKind,
	maxDepth int,
	attrs attr.Reader,
) (MatchKind, error) {
	if ctx == nil {
		panic("pathspec: nil context.Context in MatchMaxDepth is misuse")
	}
	return p.matchWithMaxDepth(ctx, path, kind, maxDepth, attrs)
}

func (p Pathspec) matchWithMaxDepth(
	ctx context.Context,
	path string,
	kind diff.SubjectKind,
	maxDepth int,
	attrs attr.Reader,
) (MatchKind, error) {
	if ctx == nil {
		panic("pathspec: nil context.Context in Match is misuse")
	}
	if err := ValidateTreePath(path, false); err != nil {
		return MatchNone, err
	}
	if err := ctx.Err(); err != nil {
		return MatchNone, err
	}
	if p.hasAttrs && attrs == nil {
		return MatchNone, &attr.UnavailableError{
			Path:   path,
			Detail: "attribute predicates require a supplied attr.Reader",
		}
	}

	isDir := kind == diff.SubjectDirectory || kind == diff.SubjectSubmodule

	var bestPositive MatchKind
	for _, it := range p.positiveItems() {
		how, err := matchItemDirectMaxDepth(ctx, it, path, isDir, maxDepth, attrs)
		if err != nil {
			return MatchNone, err
		}
		if how > bestPositive {
			bestPositive = how
		}
	}
	if bestPositive == MatchNone || !p.hasExclude {
		return bestPositive, nil
	}

	for _, exc := range p.excludes {
		how, err := matchItemDirectMaxDepth(ctx, exc, path, isDir, maxDepth, attrs)
		if err != nil {
			return MatchNone, err
		}
		if how != MatchNone {
			return MatchNone, nil
		}
	}
	return bestPositive, nil
}

func matchItemDirectMaxDepth(
	ctx context.Context,
	item CompiledItem,
	name string,
	isDir bool,
	maxDepth int,
	attrs attr.Reader,
) (MatchKind, error) {
	// 1. Preserve literal case-sensitivity of the caller's command prefix.
	if item.PrefixLen > 0 {
		switch {
		case len(name) >= item.PrefixLen:
			if name[:item.PrefixLen] != item.Match[:item.PrefixLen] {
				return MatchNone, nil
			}
		case isDir && len(name)+1 == item.PrefixLen && item.Match[item.PrefixLen-1] == '/':
			if name != item.Match[:len(name)] {
				return MatchNone, nil
			}
		default:
			return MatchNone, nil
		}
	}

	// 2. Literal comparison precedes wildcard interpretation.
	how := matchItemLiteral(item, name, isDir)
	if how != MatchNone {
		if maxDepth >= 0 {
			off := len(item.Match)
			if off < len(name) && name[off] == '/' {
				off++
			}
			rem := ""
			if off < len(name) {
				rem = name[off:]
			}
			if !withinPathDepth(rem, 0, maxDepth) {
				return MatchNone, nil
			}
			how = MatchExact
		}
	} else if item.hasWildcard() && len(name) >= item.PrefixLen && item.matcher.Match(name[item.PrefixLen:]) {
		how = MatchWildcard
	}

	if how == MatchNone {
		return MatchNone, nil
	}

	// 3. Conjoin attribute predicates when present.
	if len(item.Attrs) > 0 {
		ok, err := evalAttrPredicates(ctx, attrs, name, item.Attrs)
		if err != nil {
			return MatchNone, err
		}
		if !ok {
			return MatchNone, nil
		}
	}
	return how, nil
}

func matchItemLiteral(item CompiledItem, name string, isDir bool) MatchKind {
	match := item.Match
	if match == "" {
		return MatchRecursive
	}
	if len(match) <= len(name) && equalBytes(item.CaseFold, match, name[:len(match)]) {
		if len(match) == len(name) {
			return MatchExact
		}
		if match[len(match)-1] == '/' || name[len(match)] == '/' {
			return MatchRecursive
		}
	}
	if isDir && match[len(match)-1] == '/' && len(name) == len(match)-1 &&
		equalBytes(item.CaseFold, match[:len(name)], name) {
		return MatchExact
	}
	return MatchNone
}

func withinPathDepth(s string, depth, maxDepth int) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '/' {
			depth++
			if depth > maxDepth {
				return false
			}
		}
	}
	return depth <= maxDepth
}
