package repack_test

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/repack"
	"pgregory.net/rapid"
)

func TestPackSelectorsAndGeometricSplit(t *testing.T) {
	t.Parallel()

	var nilFunc repack.PackSelectorFunc
	if got, err := nilFunc.SelectPacks([]repack.PackCandidate{{Stem: "pack-a", ObjectCount: 1}}); err != nil || got != nil {
		t.Fatalf("nil PackSelectorFunc = (%v, %v), want (nil, nil)", got, err)
	}

	tOld := time.Unix(1700000000, 0).UTC()
	tNew := time.Unix(1700000100, 0).UTC()
	cands := []repack.PackCandidate{
		{Stem: "pack-keep", ObjectCount: 2, ModTime: tOld, Keep: true},
		{Stem: "pack-prom", ObjectCount: 2, ModTime: tOld, Promisor: true},
		{Stem: "pack-cruft", ObjectCount: 3, ModTime: tOld, Cruft: true},
		{Stem: "pack-a", ObjectCount: 2, ModTime: tOld, InMIDX: true, SelectedCount: 2, PackBytes: 2000},
		{Stem: "pack-b", ObjectCount: 3, ModTime: tNew, InMIDX: false, SelectedCount: 3, PackBytes: 3000},
		{Stem: "pack-c", ObjectCount: 10, ModTime: tNew, InMIDX: true, SelectedCount: 5, PackBytes: 4000},
	}

	allNoCruft, err := repack.AllIntoOneSelector(false).SelectPacks(cands)
	if err != nil || !slices.Equal(allNoCruft, []string{"pack-a", "pack-b", "pack-c"}) {
		t.Fatalf("AllIntoOneSelector(false) = (%v, %v)", allNoCruft, err)
	}
	allWithCruft, err := repack.AllIntoOneSelector(true).SelectPacks(cands)
	if err != nil || !slices.Equal(allWithCruft, []string{"pack-cruft", "pack-a", "pack-b", "pack-c"}) {
		t.Fatalf("AllIntoOneSelector(true) = (%v, %v)", allWithCruft, err)
	}
	geom, err := repack.GeometricSelector(2).SelectPacks(cands)
	if err != nil || !slices.Equal(geom, []string{"pack-a", "pack-b"}) {
		t.Fatalf("GeometricSelector(2) = (%v, %v), want [pack-a pack-b]", geom, err)
	}
	uncov, err := repack.UncoveredSelector().SelectPacks(cands)
	if err != nil || !slices.Equal(uncov, []string{"pack-b"}) {
		t.Fatalf("UncoveredSelector = (%v, %v), want [pack-b]", uncov, err)
	}
	midxBatch, err := repack.MIDXBatchSelector(5000).SelectPacks(cands)
	if err != nil || !slices.Equal(midxBatch, []string{"pack-a", "pack-c"}) {
		t.Fatalf("MIDXBatchSelector(5000) = (%v, %v), want [pack-a pack-c]", midxBatch, err)
	}

	if _, err := repack.SelectGeometricSplit(nil, 1); !errors.Is(err, pack.ErrInvalidOptions) {
		t.Fatalf("SelectGeometricSplit(f=1) = %v, want ErrInvalidPackOptions", err)
	}
	if _, err := repack.SelectGeometricSplit(nil, 0); !errors.Is(err, pack.ErrInvalidOptions) {
		t.Fatalf("SelectGeometricSplit(f=0) = %v, want ErrInvalidPackOptions", err)
	}

	stems, err := repack.SelectGeometricSplit([]repack.PackCandidate{
		{Stem: "pack-c", ObjectCount: 10},
		{Stem: "pack-a", ObjectCount: 2},
		{Stem: "pack-b", ObjectCount: 3},
		{Stem: "pack-keep", ObjectCount: 1, Keep: true},
	}, 2)
	if err != nil || !slices.Equal(stems, []string{"pack-a", "pack-b"}) {
		t.Fatalf("SelectGeometricSplit = (%v, %v), want [pack-a pack-b]", stems, err)
	}

	// Overflow boundary: huge object counts near MaxUint64 must not overflow factor multiplication.
	overflowStems, err := repack.SelectGeometricSplit([]repack.PackCandidate{
		{Stem: "pack-large-1", ObjectCount: math.MaxUint64/2 + 10},
		{Stem: "pack-large-2", ObjectCount: math.MaxUint64 - 1},
	}, 2)
	if err != nil || !slices.Equal(overflowStems, []string{"pack-large-1", "pack-large-2"}) {
		t.Fatalf("SelectGeometricSplit overflow boundary = (%v, %v), want [pack-large-1 pack-large-2]", overflowStems, err)
	}
}

func TestSelectGeometricSplitProperty(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		factor := rapid.IntRange(2, 6).Draw(rt, "factor")
		n := rapid.IntRange(0, 10).Draw(rt, "n")
		cands := make([]repack.PackCandidate, n)
		for i := range n {
			cands[i] = repack.PackCandidate{
				Stem:        fmt.Sprintf("pack-%02d", i),
				ObjectCount: rapid.Uint64Range(1, 200).Draw(rt, fmt.Sprintf("count-%d", i)),
				ModTime:     time.Unix(1700000000+rapid.Int64Range(0, 60).Draw(rt, fmt.Sprintf("mt-%d", i)), 0).UTC(),
				Keep:        rapid.Bool().Draw(rt, fmt.Sprintf("keep-%d", i)),
				Cruft:       rapid.Bool().Draw(rt, fmt.Sprintf("cruft-%d", i)),
				Promisor:    rapid.Bool().Draw(rt, fmt.Sprintf("prom-%d", i)),
			}
		}
		selected, err := repack.SelectGeometricSplit(cands, factor)
		if err != nil {
			rt.Fatalf("SelectGeometricSplit: %v", err)
		}
		selSet := make(map[string]bool, len(selected))
		for _, s := range selected {
			if selSet[s] {
				rt.Fatalf("duplicate selected stem %q in %v", s, selected)
			}
			selSet[s] = true
		}

		var postMerge []repack.PackCandidate
		var combined uint64
		for _, c := range cands {
			if c.Keep || c.Cruft || c.Promisor {
				if selSet[c.Stem] {
					rt.Fatalf("ineligible candidate %+v selected", c)
				}
				continue
			}
			if selSet[c.Stem] {
				combined += c.ObjectCount
			} else {
				postMerge = append(postMerge, c)
			}
		}
		if len(selected) > 0 {
			if len(selected) < 2 {
				rt.Fatalf("geometric split selected fewer than 2 packs: %v", selected)
			}
			postMerge = append(postMerge, repack.PackCandidate{Stem: "pack-merged", ObjectCount: combined})
		}
		slices.SortFunc(postMerge, func(a, b repack.PackCandidate) int {
			return cmp.Compare(a.ObjectCount, b.ObjectCount)
		})
		for i := 0; i < len(postMerge)-1; i++ {
			if postMerge[i+1].ObjectCount < postMerge[i].ObjectCount*uint64(factor) {
				rt.Fatalf("post-merge geometric progression violated at %d: %d < %d * %d (selected=%v)",
					i, postMerge[i+1].ObjectCount, factor, postMerge[i].ObjectCount, selected)
			}
		}
	})
}
