package lines

import (
	"context"
	"fmt"
)

// Range represents a half-open 0-based line interval [Start, Start+Count).
type Range struct {
	Start int
	Count int
}

// End returns Start + Count.
func (r Range) End() int {
	return r.Start + r.Count
}

// Empty reports whether Count == 0.
func (r Range) Empty() bool {
	return r.Count == 0
}

// RangePair represents one contiguous segment in a line-diff partition covering
// Old in the preimage and New in the postimage.
type RangePair struct {
	// Matched is true when Old and New are an unchanged (matched) run of equal
	// length and equal line identities, and false when Old and New form an
	// insertion, deletion, or replacement edit.
	Matched bool
	Old     Range
	New     Range
}

// Algorithm computes an ordered partition of old and new into matched and
// changed range pairs.
type Algorithm interface {
	Diff(ctx context.Context, old, new []Line) ([]RangePair, error)
}

// AlgorithmFunc adapts a function to the Algorithm interface.
type AlgorithmFunc func(ctx context.Context, old, new []Line) ([]RangePair, error)

// Diff calls f(ctx, old, new).
func (f AlgorithmFunc) Diff(ctx context.Context, old, new []Line) ([]RangePair, error) {
	if ctx == nil {
		panic("lines: nil context.Context in Algorithm.Diff is misuse")
	}
	if f == nil {
		return nil, &InvalidLineOptionsError{
			Option: "Algorithm",
			Reason: "nil AlgorithmFunc",
		}
	}
	return f(ctx, old, new)
}

// NamedAlgorithm is an optional interface implemented by Algorithm values that
// report a canonical name (such as "myers", "minimal", "patience", or
// "histogram").
type NamedAlgorithm interface {
	Algorithm
	Name() string
}

// MergedGroupRediffer is an optional capability implemented by algorithms
// (such as Histogram) that re-diff a merged change group using Myers fallback
// when boundary compaction merges adjacent change groups.
type MergedGroupRediffer interface {
	RediffMergedGroup(ctx context.Context, old, new []Line) ([]RangePair, error)
}

// AlgorithmName returns alg.Name() if alg implements NamedAlgorithm, or
// "custom" for unnamed non-nil algorithms and "" for nil.
func AlgorithmName(alg Algorithm) string {
	if alg == nil {
		return ""
	}
	if named, ok := alg.(NamedAlgorithm); ok {
		return named.Name()
	}
	return "custom"
}

// ValidatePartition validates that pairs forms a contiguous, non-overlapping
// cover of old and new in strict precedence order:
//  1. [RuleBounds]
//  2. [RuleOrder]
//  3. [RuleEquality]
//  4. [RuleCoverage]
func ValidatePartition(old, new []Line, pairs []RangePair) error {
	oldLen := len(old)
	newLen := len(new)

	// Pass 1: Bounds.
	for i, p := range pairs {
		if p.Old.Start < 0 || p.Old.Count < 0 || p.Old.Start > oldLen || p.Old.Count > oldLen-p.Old.Start {
			return &InvalidAlgorithmAnswerError{
				Rule:      RuleBounds,
				PairIndex: i,
				Detail:    fmt.Sprintf("old range [%d, +%d) out of bounds for length %d", p.Old.Start, p.Old.Count, oldLen),
			}
		}
		if p.New.Start < 0 || p.New.Count < 0 || p.New.Start > newLen || p.New.Count > newLen-p.New.Start {
			return &InvalidAlgorithmAnswerError{
				Rule:      RuleBounds,
				PairIndex: i,
				Detail:    fmt.Sprintf("new range [%d, +%d) out of bounds for length %d", p.New.Start, p.New.Count, newLen),
			}
		}
		if p.Old.Count == 0 && p.New.Count == 0 {
			return &InvalidAlgorithmAnswerError{
				Rule:      RuleBounds,
				PairIndex: i,
				Detail:    "range pair is empty on both old and new sides",
			}
		}
	}

	// Pass 2: Order.
	oldHigh := 0
	newHigh := 0
	for i, p := range pairs {
		if p.Old.Start < oldHigh {
			return &InvalidAlgorithmAnswerError{
				Rule:      RuleOrder,
				PairIndex: i,
				Detail:    fmt.Sprintf("old range start %d moves backwards before prior end %d", p.Old.Start, oldHigh),
			}
		}
		if p.New.Start < newHigh {
			return &InvalidAlgorithmAnswerError{
				Rule:      RuleOrder,
				PairIndex: i,
				Detail:    fmt.Sprintf("new range start %d moves backwards before prior end %d", p.New.Start, newHigh),
			}
		}
		oldHigh = p.Old.End()
		newHigh = p.New.End()
	}

	// Pass 3: Equality.
	classified := linesAreClassified(old, new)
	for i, p := range pairs {
		if !p.Matched {
			continue
		}
		if p.Old.Count <= 0 || p.New.Count <= 0 || p.Old.Count != p.New.Count {
			return &InvalidAlgorithmAnswerError{
				Rule:      RuleEquality,
				PairIndex: i,
				Detail:    fmt.Sprintf("matched pair has unequal or non-positive lengths (%d vs %d)", p.Old.Count, p.New.Count),
			}
		}
		for k := 0; k < p.Old.Count; k++ {
			a := old[p.Old.Start+k]
			b := new[p.New.Start+k]
			equal := a.Class == b.Class
			if !classified {
				equal = a.Raw == b.Raw
			}
			if !equal {
				return &InvalidAlgorithmAnswerError{
					Rule:      RuleEquality,
					PairIndex: i,
					Detail:    fmt.Sprintf("matched pair differs at offset %d (old line %d vs new line %d)", k, p.Old.Start+k, p.New.Start+k),
				}
			}
		}
	}

	// Pass 4: Coverage.
	expectedOld := 0
	expectedNew := 0
	for i, p := range pairs {
		if p.Old.Start != expectedOld || p.New.Start != expectedNew {
			return &InvalidAlgorithmAnswerError{
				Rule:      RuleCoverage,
				PairIndex: i,
				Detail:    fmt.Sprintf("coverage gap before pair %d: expected (%d, %d), got (%d, %d)", i, expectedOld, expectedNew, p.Old.Start, p.New.Start),
			}
		}
		expectedOld = p.Old.End()
		expectedNew = p.New.End()
	}
	if expectedOld != oldLen || expectedNew != newLen {
		return &InvalidAlgorithmAnswerError{
			Rule:        RuleCoverage,
			PairIndex:   len(pairs),
			EndOfAnswer: true,
			Detail:      fmt.Sprintf("missing suffix coverage at end of answer: covered (%d, %d) of (%d, %d)", expectedOld, expectedNew, oldLen, newLen),
		}
	}

	return nil
}

func linesAreClassified(old, new []Line) bool {
	var digest uint64
	for i := range old {
		if old[i].classifyDigest == 0 || old[i].Class < 0 {
			return false
		}
		if digest == 0 {
			digest = old[i].classifyDigest
		} else if old[i].classifyDigest != digest {
			return false
		}
	}
	for i := range new {
		if new[i].classifyDigest == 0 || new[i].Class < 0 {
			return false
		}
		if digest == 0 {
			digest = new[i].classifyDigest
		} else if new[i].classifyDigest != digest {
			return false
		}
	}
	return digest != 0
}

// pairsToChangeVectors converts a validated partition into 0-indexed boolean
// change slices of lengths oldLen and newLen.
func pairsToChangeVectors(oldLen, newLen int, pairs []RangePair) (changedOld, changedNew []bool) {
	buf := make([]bool, oldLen+newLen)
	changedOld = buf[:oldLen:oldLen]
	changedNew = buf[oldLen:]
	for _, p := range pairs {
		if p.Matched {
			continue
		}
		for i := p.Old.Start; i < p.Old.End(); i++ {
			changedOld[i] = true
		}
		for j := p.New.Start; j < p.New.End(); j++ {
			changedNew[j] = true
		}
	}
	return changedOld, changedNew
}

// changeVectorsToPairs converts 0-indexed boolean change slices of lengths
// oldLen and newLen into an ordered slice of matched and changed RangePairs
// covering [0, oldLen) and [0, newLen).
func changeVectorsToPairs(changedOld, changedNew []bool) []RangePair {
	oldLen, newLen := len(changedOld), len(changedNew)
	if oldLen == 0 && newLen == 0 {
		return nil
	}
	var pairs []RangePair
	i1, i2 := 0, 0
	for i1 < oldLen || i2 < newLen {
		// Changed run on either side.
		if (i1 < oldLen && changedOld[i1]) || (i2 < newLen && changedNew[i2]) {
			s1, s2 := i1, i2
			for i1 < oldLen && changedOld[i1] {
				i1++
			}
			for i2 < newLen && changedNew[i2] {
				i2++
			}
			pairs = append(pairs, RangePair{
				Matched: false,
				Old:     Range{Start: s1, Count: i1 - s1},
				New:     Range{Start: s2, Count: i2 - s2},
			})
		}

		// Matched run on both sides.
		if i1 < oldLen && i2 < newLen && !changedOld[i1] && !changedNew[i2] {
			s1, s2 := i1, i2
			for i1 < oldLen && i2 < newLen && !changedOld[i1] && !changedNew[i2] {
				i1++
				i2++
			}
			pairs = append(pairs, RangePair{
				Matched: true,
				Old:     Range{Start: s1, Count: i1 - s1},
				New:     Range{Start: s2, Count: i2 - s2},
			})
		}
	}
	return pairs
}
