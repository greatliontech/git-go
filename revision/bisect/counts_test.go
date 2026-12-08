package bisect_test

import (
	"math"
	"testing"

	"github.com/greatliontech/git-go/revision/bisect"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestSkipAwayIndexDeterministicAndBounded(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-bisect-skip-away")

	// Degenerate counts <= 1 map cleanly to 0.
	for _, c := range []int{-5, 0, 1} {
		if got := bisect.SkipAwayIndex(c); got != 0 {
			t.Fatalf("SkipAwayIndex(%d) = %d, want 0", c, got)
		}
	}

	// Deterministic and strictly in [0, c) across small, medium, and > 65536 counts
	// (no 32-bit signed overflow).
	counts := []int{2, 3, 5, 7, 10, 50, 100, 1000, 65535, 65536, 65537, 100000, 1_000_000, math.MaxInt}
	for _, c := range counts {
		first := bisect.SkipAwayIndex(c)
		second := bisect.SkipAwayIndex(c)
		if first != second {
			t.Fatalf("SkipAwayIndex(%d) non-deterministic: %d vs %d", c, first, second)
		}
		if first < 0 || first >= c {
			t.Fatalf("SkipAwayIndex(%d) = %d outside [0, %d)", c, first, c)
		}
	}

	// Spread check: across counts 10..200, skip-away produces multiple distinct
	// non-zero offsets and averages near the lower (higher-distance) half (< 0.5).
	sumFrac := 0.0
	nonZero := 0
	for c := 10; c <= 200; c++ {
		idx := bisect.SkipAwayIndex(c)
		if idx > 0 {
			nonZero++
		}
		sumFrac += float64(idx) / float64(c)
	}
	if nonZero == 0 {
		t.Fatal("SkipAwayIndex returned 0 for every count in [10, 200]")
	}
	meanFrac := sumFrac / 191.0
	if meanFrac <= 0.1 || meanFrac >= 0.6 {
		t.Fatalf("SkipAwayIndex mean normalized index = %.3f, expected bias in (0.1, 0.6)", meanFrac)
	}
}

func TestEstimateStepsAndComputeCounts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-bisect-counts")

	// floor(log2(N) - 0.5) for N >= 3, 0 for N < 3.
	stepCases := []struct {
		total int
		want  int
	}{
		{total: 0, want: 0},
		{total: 1, want: 0},
		{total: 2, want: 0},
		{total: 3, want: 1},
		{total: 4, want: 1},
		{total: 5, want: 1},
		{total: 6, want: 2},
		{total: 7, want: 2},
		{total: 8, want: 2},
		{total: 9, want: 2},
		{total: 10, want: 2},
		{total: 11, want: 2},
		{total: 12, want: 3},
		{total: 16, want: 3},
		{total: 22, want: 3},
		{total: 23, want: 4},
		{total: 32, want: 4},
		{total: 1024, want: 9},
	}
	for _, tc := range stepCases {
		if got := bisect.EstimateSteps(tc.total); got != tc.want {
			t.Errorf("EstimateSteps(%d) = %d, want %d", tc.total, got, tc.want)
		}
	}

	// Large total (MaxInt) must not overflow.
	if got := bisect.EstimateSteps(math.MaxInt); got <= 0 {
		t.Fatalf("EstimateSteps(MaxInt) = %d, want > 0", got)
	}

	// ComputeCounts on 8 candidates with best weight 4, skipped to chosen weight 2.
	counts := bisect.ComputeCounts(8, 2, 4)
	want := bisect.Counts{
		Total:              8,
		ChosenWeight:       2,
		BestWeight:         4,
		GoodHalfCount:      3,
		BadHalfCount:       3,
		RemainingHalfCount: 3,
		EstimatedSteps:     2,
	}
	if counts != want {
		t.Fatalf("ComputeCounts(8, 2, 4) = %+v, want %+v", counts, want)
	}
}

func TestSkipAwayAndCountsRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-bisect-skip-away", "REQ-bisect-counts")

	rapid.Check(t, func(rt *rapid.T) {
		// 1. SkipAwayIndex stays deterministically within [0, C) for all C >= 1,
		// including counts far above 65536.
		c := rapid.IntRange(1, 5_000_000).Draw(rt, "unskippedCount")
		idx := bisect.SkipAwayIndex(c)
		if idx < 0 || idx >= c {
			rt.Fatalf("SkipAwayIndex(%d) = %d outside [0, %d)", c, idx, c)
		}
		if again := bisect.SkipAwayIndex(c); again != idx {
			rt.Fatalf("SkipAwayIndex(%d) non-deterministic: %d vs %d", c, idx, again)
		}

		// 2. EstimateSteps is monotonically non-decreasing in total.
		n1 := rapid.IntRange(0, 1_000_000).Draw(rt, "n1")
		n2 := rapid.IntRange(n1, 1_000_000).Draw(rt, "n2")
		s1 := bisect.EstimateSteps(n1)
		s2 := bisect.EstimateSteps(n2)
		if s1 > s2 {
			rt.Fatalf("EstimateSteps not monotonic: EstimateSteps(%d)=%d > EstimateSteps(%d)=%d", n1, s1, n2, s2)
		}
		if n1 >= 3 {
			wantS1 := int(math.Floor(math.Log2(float64(n1)) - 0.5))
			if s1 != wantS1 {
				rt.Fatalf("EstimateSteps(%d) = %d, want %d", n1, s1, wantS1)
			}
		}

		// 3. ComputeCounts identities hold for all valid (N, chosenW, bestW).
		total := rapid.IntRange(1, 10000).Draw(rt, "total")
		bestW := rapid.IntRange(1, total).Draw(rt, "bestW")
		chosenW := rapid.IntRange(1, total).Draw(rt, "chosenW")
		cnt := bisect.ComputeCounts(total, chosenW, bestW)
		if cnt.GoodHalfCount+cnt.BadHalfCount+2 != total {
			rt.Fatalf("GoodHalfCount(%d)+BadHalfCount(%d)+2 != total(%d)", cnt.GoodHalfCount, cnt.BadHalfCount, total)
		}
		if cnt.RemainingHalfCount != max(cnt.GoodHalfCount, cnt.BadHalfCount) {
			rt.Fatalf("RemainingHalfCount(%d) != max(%d, %d)", cnt.RemainingHalfCount, cnt.GoodHalfCount, cnt.BadHalfCount)
		}
	})
}
