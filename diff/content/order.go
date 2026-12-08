package content

import (
	"bytes"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/pattern"
)

// Ranker assigns an integer rank key to each TreeDifference for stable
// ordering; equal ranks preserve incoming order.
type Ranker interface {
	Rank(d diff.TreeDifference) int
}

// RankerFunc adapts an ordinary function to Ranker.
type RankerFunc func(d diff.TreeDifference) int

// Rank implements Ranker.
func (f RankerFunc) Rank(d diff.TreeDifference) int {
	if f == nil {
		return 0
	}
	return f(d)
}

// OrderByRanker stably sorts diffs by ascending ranker.Rank(d), retaining
// incoming order for equal ranks.
func OrderByRanker(diffs []diff.TreeDifference, ranker Ranker) []diff.TreeDifference {
	if len(diffs) == 0 {
		return nil
	}
	out := slices.Clone(diffs)
	if fn, ok := ranker.(RankerFunc); ok && fn == nil {
		ranker = nil
	}
	if ranker == nil || len(out) <= 1 {
		return out
	}
	type rankedItem struct {
		diff diff.TreeDifference
		rank int
		orig int
	}
	items := make([]rankedItem, len(out))
	for i, d := range out {
		items[i] = rankedItem{
			diff: d,
			rank: ranker.Rank(d),
			orig: i,
		}
	}
	slices.SortStableFunc(items, func(a, b rankedItem) int {
		if a.rank < b.rank {
			return -1
		}
		if a.rank > b.rank {
			return 1
		}
		if a.orig < b.orig {
			return -1
		}
		if a.orig > b.orig {
			return 1
		}
		return 0
	})
	for i, item := range items {
		out[i] = item.diff
	}
	return out
}

// PatternRanker constructs a Ranker from pre-compiled pattern.Matcher values:
// each difference is ranked by the first patterns[i] matching EffectivePath(d)
// or any ancestor prefix obtained by removing trailing '/'-separated
// components, or len(patterns) when unmatched.
func PatternRanker(patterns []pattern.Matcher) Ranker {
	cloned := slices.Clone(patterns)
	return RankerFunc(func(d diff.TreeDifference) int {
		path := diff.EffectivePath(d)
		for i, pat := range cloned {
			if pat != nil && matchOrderPattern(pat, path) {
				return i
			}
		}
		return len(cloned)
	})
}

// OrderfileRanker constructs a Ranker from raw orderfile contents (-O) using
// compiler: patterns are non-empty LF-separated lines not beginning with '#',
// compiled with Pathname: false and CaseFold: false and matched against
// EffectivePath(d) or any '/'-separated ancestor prefix; unmatched differences
// receive rank len(patterns).
func OrderfileRanker(orderfile []byte, compiler pattern.GlobCompiler) (Ranker, error) {
	var activeLines []string
	rem := orderfile
	for len(rem) > 0 {
		var line []byte
		if idx := bytes.IndexByte(rem, '\n'); idx >= 0 {
			line = rem[:idx]
			rem = rem[idx+1:]
		} else {
			line = rem
			rem = nil
		}
		if len(line) == 0 || line[0] == '#' {
			continue
		}
		activeLines = append(activeLines, string(line))
	}
	if len(activeLines) == 0 {
		return PatternRanker(nil), nil
	}
	if compiler == nil {
		return nil, &diff.CapabilityUnavailableError{
			Capability: "glob_compiler",
			Role:       "orderfile",
			Reason:     "no pattern.GlobCompiler provided",
		}
	}
	compiled := make([]pattern.Matcher, 0, len(activeLines))
	globOpts := pattern.GlobOptions{Pathname: false, CaseFold: false}
	for _, line := range activeLines {
		m, err := compiler.CompileGlob(line, globOpts)
		if err != nil {
			return nil, &InvalidPatternError{
				Role:    "orderfile",
				Pattern: line,
				Reason:  err.Error(),
				Cause:   err,
			}
		}
		if m == nil {
			return nil, &diff.CapabilityUnavailableError{
				Capability: "glob_compiler",
				Role:       "orderfile",
				Reason:     "GlobCompiler returned nil matcher",
			}
		}
		compiled = append(compiled, m)
	}
	return PatternRanker(compiled), nil
}

func matchOrderPattern(pat pattern.Matcher, path string) bool {
	p := path
	for len(p) > 0 {
		if pat.Match(p) {
			return true
		}
		slash := strings.LastIndexByte(p, '/')
		if slash <= 0 {
			break
		}
		p = p[:slash]
	}
	return false
}

// OrderByOrderfile stably ranks diffs by the first matching pattern in
// orderfile compiled via compiler, placing unmatched differences last.
func OrderByOrderfile(diffs []diff.TreeDifference, orderfile []byte, compiler pattern.GlobCompiler) ([]diff.TreeDifference, error) {
	ranker, err := OrderfileRanker(orderfile, compiler)
	if err != nil {
		return nil, err
	}
	return OrderByRanker(diffs, ranker), nil
}
