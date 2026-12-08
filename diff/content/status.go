package content

import (
	"fmt"
	"slices"

	"github.com/greatliontech/git-go/diff"
)

// ResolveStatus returns a copy of diffs with each element's Status computed
// from its old/new side presence, modes, object IDs, and pairing state via
// [diff.ComputeStructuralStatus].
func ResolveStatus(diffs []diff.TreeDifference) []diff.TreeDifference {
	if len(diffs) == 0 {
		return nil
	}
	out := slices.Clone(diffs)
	for i := range out {
		out[i].Status = diff.ComputeStructuralStatus(out[i])
	}
	return out
}

// StatusFilter represents a typed status filter over TreeDifference values.
type StatusFilter struct {
	// Included holds the set of included status values ('A', 'C', 'D', 'M',
	// 'R', 'T', 'X', 'U', 'B').
	Included map[diff.Status]bool
	// Excluded holds the set of explicitly excluded status values. When Included
	// has no active entries and Excluded has at least one active entry, every
	// status value not in Excluded is matched.
	Excluded map[diff.Status]bool
	// AllOrNone retains the entire difference slice when at least one difference
	// matches the filter, and none otherwise.
	AllOrNone bool
}

func hasActiveStatusSet(m map[diff.Status]bool) bool {
	for _, ok := range m {
		if ok {
			return true
		}
	}
	return false
}

// ValidateStatusFilter validates that every status key in f.Included and
// f.Excluded belongs to the defined Status set, failing with
// *diff.InvalidComparisonOptionsError otherwise.
func ValidateStatusFilter(f StatusFilter) error {
	var bad diff.Status
	hasBad := false
	for st := range f.Included {
		if !diff.ValidStatusLetter(st) && (!hasBad || st < bad) {
			bad = st
			hasBad = true
		}
	}
	for st := range f.Excluded {
		if !diff.ValidStatusLetter(st) && (!hasBad || st < bad) {
			bad = st
			hasBad = true
		}
	}
	if hasBad {
		return &diff.InvalidComparisonOptionsError{
			Option: "StatusFilter",
			Value:  fmt.Sprintf("%q", byte(bad)),
			Reason: fmt.Sprintf("unknown status value %q in status filter", byte(bad)),
		}
	}
	return nil
}

// StatusFilterActive reports whether f has any active inclusions, exclusions,
// or AllOrNone set.
func StatusFilterActive(f StatusFilter) bool {
	return hasActiveStatusSet(f.Included) || hasActiveStatusSet(f.Excluded) || f.AllOrNone
}

// StatusFilterMatches reports whether d matches f under [diff.FilterStatusLetter],
// where a modified pair with a non-zero rewrite score matches filter status
// [diff.StatusBroken] ('B') rather than [diff.StatusModified] ('M').
func StatusFilterMatches(f StatusFilter, d diff.TreeDifference) bool {
	if !StatusFilterActive(f) {
		return true
	}
	st := diff.FilterStatusLetter(d)
	if !diff.ValidStatusLetter(st) {
		return false
	}
	if hasActiveStatusSet(f.Included) {
		if !f.Included[st] {
			return false
		}
		return !f.Excluded[st]
	}
	if hasActiveStatusSet(f.Excluded) {
		return !f.Excluded[st]
	}
	// AllOrNone alone without any active status values matches nothing.
	return false
}

// FilterByStatus filters diffs using filter, preserving incoming order.
func FilterByStatus(diffs []diff.TreeDifference, filter StatusFilter) []diff.TreeDifference {
	if !StatusFilterActive(filter) {
		return slices.Clone(diffs)
	}
	if len(diffs) == 0 {
		return nil
	}
	if filter.AllOrNone {
		for _, d := range diffs {
			if StatusFilterMatches(filter, d) {
				return slices.Clone(diffs)
			}
		}
		return nil
	}
	out := make([]diff.TreeDifference, 0, len(diffs))
	for _, d := range diffs {
		if StatusFilterMatches(filter, d) {
			out = append(out, d)
		}
	}
	return out
}
