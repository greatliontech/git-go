package bisect

import (
	"math"
	"math/rand/v2"
)

// Counts holds the structured progress and partition counts accompanying a
// [ChoiceNext] bisection answer.
type Counts struct {
	// Total is the total number N of non-TREESAME candidate commits in the
	// current search graph.
	Total int
	// ChosenWeight is the actual reachable candidate weight of the selected
	// commit after any skip filtering.
	ChosenWeight int
	// BestWeight is the reachable candidate weight R of the top candidate prior
	// to skip filtering.
	BestWeight int
	// GoodHalfCount is N - R - 1, the remaining candidates if the best
	// candidate is classified as good.
	GoodHalfCount int
	// BadHalfCount is R - 1, the remaining candidates if the best candidate is
	// classified as bad.
	BadHalfCount int
	// RemainingHalfCount is max(R, N - R) - 1, the worst-case remaining
	// candidate count reported for script consumption.
	RemainingHalfCount int
	// EstimatedSteps is the estimated number of remaining bisection steps after
	// testing the current candidate.
	EstimatedSteps int
}

// SkipAwayIndex computes a deterministic zero-based index in [0, unskippedCount)
// seeded solely from unskippedCount when the optimal midpoint candidate was
// skipped. Returns 0 when unskippedCount <= 1.
//
// Candidates are sorted by descending bisection distance, so index 0 sits
// closest to the skipped midpoint. SkipAwayIndex biases selection toward
// higher-distance candidates using an exact u^(3/2) curve while spreading picks
// away from contiguous clusters of skipped commits, with no 32-bit overflow.
func SkipAwayIndex(unskippedCount int) int {
	if unskippedCount <= 1 {
		return 0
	}
	rng := rand.New(rand.NewPCG(uint64(unskippedCount), 0x9e3779b97f4a7c15))
	u := rng.Float64()
	idx := int(float64(unskippedCount) * u * math.Sqrt(u))
	if idx >= unskippedCount {
		return unskippedCount - 1
	}
	return idx
}

// EstimateSteps returns the estimated number of remaining bisection steps after
// testing the current candidate for a search space of total candidates: 0 when
// total < 3, otherwise floor(log2(total) - 0.5).
func EstimateSteps(total int) int {
	if total < 3 {
		return 0
	}
	return int(math.Floor(math.Log2(float64(total)) - 0.5))
}

// ComputeCounts derives the structured [Counts] for total candidate count N,
// the chosen candidate's weight, and the pre-skip first choice's weight R.
func ComputeCounts(total, chosenWeight, preSkipBestWeight int) Counts {
	goodSide := total - preSkipBestWeight
	rem := max(preSkipBestWeight, goodSide)
	return Counts{
		Total:              total,
		ChosenWeight:       chosenWeight,
		BestWeight:         preSkipBestWeight,
		GoodHalfCount:      goodSide - 1,
		BadHalfCount:       preSkipBestWeight - 1,
		RemainingHalfCount: rem - 1,
		EstimatedSteps:     EstimateSteps(total),
	}
}
