package repack

import (
	"cmp"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/pack"
)

// PackCandidate describes a listed packfile candidate for pack selection.
type PackCandidate struct {
	Stem          string
	ObjectCount   uint64
	SelectedCount uint64
	PackBytes     uint64
	ModTime       time.Time
	Keep          bool
	Cruft         bool
	Promisor      bool
	InMIDX        bool
}

// PackSelector selects a subset of pack stems from candidates for a repack or MIDX operation.
type PackSelector interface {
	SelectPacks(candidates []PackCandidate) ([]string, error)
}

// PackSelectorFunc adapts a function to [PackSelector].
type PackSelectorFunc func(candidates []PackCandidate) ([]string, error)

// SelectPacks calls f(candidates).
func (f PackSelectorFunc) SelectPacks(candidates []PackCandidate) ([]string, error) {
	if f == nil {
		return nil, nil
	}
	return f(candidates)
}

// AllIntoOneSelector returns a [PackSelector] that selects all non-Keep, non-Promisor
// pack stems, including Cruft packs only when includeCruft is true.
func AllIntoOneSelector(includeCruft bool) PackSelector {
	return PackSelectorFunc(func(candidates []PackCandidate) ([]string, error) {
		var stems []string
		for _, c := range candidates {
			if c.Keep || c.Promisor || (c.Cruft && !includeCruft) {
				continue
			}
			stems = append(stems, c.Stem)
		}
		return stems, nil
	})
}

// GeometricSelector returns a [PackSelector] that selects a geometric split with factor f
// over non-Keep, non-Cruft, non-Promisor candidates.
func GeometricSelector(f int) PackSelector {
	return PackSelectorFunc(func(candidates []PackCandidate) ([]string, error) {
		return SelectGeometricSplit(candidates, f)
	})
}

// UncoveredSelector returns a [PackSelector] that selects all non-Keep, non-Cruft,
// non-Promisor candidates that are not covered by the active multi-pack-index (!c.InMIDX).
func UncoveredSelector() PackSelector {
	return PackSelectorFunc(func(candidates []PackCandidate) ([]string, error) {
		var stems []string
		for _, c := range candidates {
			if c.Keep || c.Cruft || c.Promisor || c.InMIDX {
				continue
			}
			stems = append(stems, c.Stem)
		}
		return stems, nil
	})
}

// MIDXBatchSelector returns a [PackSelector] that selects MIDX-covered non-Keep,
// non-Cruft, non-Promisor packs for a batch repack within budgetBytes.
func MIDXBatchSelector(budgetBytes uint64) PackSelector {
	return PackSelectorFunc(func(candidates []PackCandidate) ([]string, error) {
		anyInMIDX := slices.ContainsFunc(candidates, func(c PackCandidate) bool { return c.InMIDX })
		midxCands := make([]midx.RepackCandidate, 0, len(candidates))
		for _, c := range candidates {
			if anyInMIDX && !c.InMIDX {
				continue
			}
			midxCands = append(midxCands, midx.RepackCandidate{
				IdxName:       c.Stem,
				Mtime:         c.ModTime,
				EntryCount:    c.ObjectCount,
				SelectedCount: c.SelectedCount,
				PackBytes:     c.PackBytes,
				Cruft:         c.Cruft,
				Keep:          c.Keep,
				Excluded:      c.Promisor,
			})
		}
		return midx.SelectRepackBatch(midxCands, budgetBytes), nil
	})
}

// SelectGeometricSplit returns the pack stems selected for a geometric repack with factor f.
func SelectGeometricSplit(candidates []PackCandidate, f int) ([]string, error) {
	if f <= 1 {
		return nil, &pack.InvalidOptionsError{
			Field:  "GeometricFactor",
			Value:  strconv.Itoa(f),
			Reason: "geometric factor must be an integer greater than 1",
		}
	}
	var eligible []PackCandidate
	for _, c := range candidates {
		if !c.Keep && !c.Cruft && !c.Promisor {
			eligible = append(eligible, c)
		}
	}
	slices.SortFunc(eligible, func(a, b PackCandidate) int {
		return cmp.Or(cmp.Compare(a.ObjectCount, b.ObjectCount), a.ModTime.Compare(b.ModTime), cmp.Compare(a.Stem, b.Stem))
	})
	uf := uint64(f)
	mul := func(v uint64) uint64 {
		if v <= math.MaxUint64/uf {
			return v * uf
		}
		return math.MaxUint64
	}
	splitIdx := -1
	for i := 0; i < len(eligible)-1; i++ {
		if eligible[i+1].ObjectCount < mul(eligible[i].ObjectCount) {
			splitIdx = i + 1
		}
	}
	if len(eligible) <= 1 || splitIdx < 0 {
		return nil, nil
	}
	var combined uint64
	for _, c := range eligible[:splitIdx+1] {
		combined += c.ObjectCount
	}
	for splitIdx+1 < len(eligible) && eligible[splitIdx+1].ObjectCount < mul(combined) {
		splitIdx++
		combined += eligible[splitIdx].ObjectCount
	}
	stems := make([]string, splitIdx+1)
	for i, c := range eligible[:splitIdx+1] {
		stems[i] = c.Stem
	}
	return stems, nil
}
