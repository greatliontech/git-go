package lines

import "context"

const maxHeuristicShiftWindow = 128

// CompactChanges applies old-side then new-side edit-boundary compaction to a
// validated partition, optionally using the indent heuristic to prefer clean
// blank-line and outer-indentation boundaries and invoking rediffer (when
// non-nil, as Histogram does) when adjacent change groups merge with an
// opposite-side edit.
func CompactChanges(ctx context.Context, old, new []Line, pairs []RangePair, indentHeuristic bool, rediffer MergedGroupRediffer) ([]RangePair, error) {
	if ctx == nil {
		panic("lines: nil context.Context in CompactChanges is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := ValidatePartition(old, new, pairs); err != nil {
		return nil, err
	}
	if len(old) == 0 && len(new) == 0 {
		return nil, nil
	}
	old, new = ensureClassified(old, new)
	changedOld, changedNew := pairsToChangeVectors(len(old), len(new), pairs)
	if err := compactBothSides(ctx, old, new, changedOld, changedNew, indentHeuristic, rediffer); err != nil {
		return nil, err
	}
	return changeVectorsToPairs(changedOld, changedNew), nil
}

func compactBothSides(ctx context.Context, old, new []Line, changedOld, changedNew []bool, indentHeuristic bool, rediffer MergedGroupRediffer) error {
	if err := compactSide(ctx, old, changedOld, new, changedNew, false, indentHeuristic, rediffer); err != nil {
		return err
	}
	return compactSide(ctx, new, changedNew, old, changedOld, true, indentHeuristic, rediffer)
}

type indexSpan struct {
	start int
	end   int
}

// buildUnchangedGaps maps each unchanged-line slot u in [0..U] to the
// contiguous changed span [start, end) in seq immediately following the u-th
// unchanged line.
func buildUnchangedGaps(changed []bool) []indexSpan {
	unchanged := 0
	for _, c := range changed {
		if !c {
			unchanged++
		}
	}
	gaps := make([]indexSpan, unchanged+1)
	u := 0
	i := 0
	for i < len(changed) {
		if !changed[i] {
			gaps[u] = indexSpan{start: i, end: i}
			u++
			i++
			continue
		}
		s := i
		for i < len(changed) && changed[i] {
			i++
		}
		gaps[u] = indexSpan{start: s, end: i}
		if i < len(changed) {
			u++
			i++
		}
	}
	if u == unchanged && (len(changed) == 0 || !changed[len(changed)-1]) {
		gaps[u] = indexSpan{start: len(changed), end: len(changed)}
	}
	return gaps
}

func compactSide(
	ctx context.Context,
	primary []Line,
	changed []bool,
	other []Line,
	otherChanged []bool,
	swapped bool,
	indentHeuristic bool,
	rediffer MergedGroupRediffer,
) error {
	otherGaps := buildUnchangedGaps(otherChanged)
	n := len(primary)

	u := 0
	for i := 0; i < n; {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !changed[i] {
			u++
			i++
			continue
		}

		start := i
		end := i
		for end < n && changed[end] {
			end++
		}
		origStart, origEnd := start, end

		// Slide the changed run up and down across matching boundary lines,
		// coalescing any adjacent changed runs until the run length stabilizes.
		var minStart, minU int
		for {
			prevSize := end - start

			for start > 0 && primary[start-1].Class == primary[end-1].Class {
				start--
				end--
				changed[start] = true
				changed[end] = false
				u--
				for start > 0 && changed[start-1] {
					start--
				}
			}
			minStart = start
			minU = u

			for end < n && primary[start].Class == primary[end].Class {
				changed[start] = false
				changed[end] = true
				start++
				end++
				u++
				for end < n && changed[end] {
					end++
				}
			}

			if end-start == prevSize {
				break
			}
		}

		maxStart := start
		size := end - start
		targetStart := maxStart

		if minStart < maxStart {
			// Prefer the latest shift position that aligns with a non-empty edit
			// on the opposite side so deletions and insertions form a single hunk.
			matchedOther := -1
			for s := maxStart; s >= minStart; s-- {
				gap := otherGaps[minU+(s-minStart)]
				if gap.end > gap.start {
					matchedOther = s
					break
				}
			}
			if matchedOther >= 0 {
				targetStart = matchedOther
			} else if indentHeuristic {
				windowStart := max(minStart, maxStart-maxHeuristicShiftWindow)
				bestStart := maxStart
				bestScore := scoreEditPlacement(primary, maxStart, size)
				for s := maxStart - 1; s >= windowStart; s-- {
					sc := scoreEditPlacement(primary, s, size)
					if comparePlacementScores(sc, bestScore) < 0 {
						bestScore = sc
						bestStart = s
					}
				}
				targetStart = bestStart
			}
		}

		if targetStart != maxStart {
			for k := maxStart; k < maxStart+size; k++ {
				changed[k] = false
			}
			for k := targetStart; k < targetStart+size; k++ {
				changed[k] = true
			}
		}
		targetEnd := targetStart + size
		targetU := minU + (targetStart - minStart)

		// If the run moved/coalesced onto an opposite-side edit and the caller
		// supplied a MergedGroupRediffer, re-diff the combined replacement block
		// preserving canonical (old, new) argument order even on Pass 2.
		otherSpan := otherGaps[targetU]
		if rediffer != nil && otherSpan.end > otherSpan.start && (targetStart != origStart || targetEnd != origEnd) {
			subPrimary := primary[targetStart:targetEnd]
			subOther := other[otherSpan.start:otherSpan.end]
			subOld, subNew := subPrimary, subOther
			if swapped {
				subOld, subNew = subOther, subPrimary
			}
			subPairs, err := rediffer.RediffMergedGroup(ctx, subOld, subNew)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return &LineAlgorithmFailedError{
					Algorithm: "rediff_merged_group",
					Cause:     err,
				}
			}
			if err := ValidatePartition(subOld, subNew, subPairs); err != nil {
				return err
			}
			subChgOld, subChgNew := pairsToChangeVectors(len(subOld), len(subNew), subPairs)
			if swapped {
				copy(otherChanged[otherSpan.start:otherSpan.end], subChgOld)
				copy(changed[targetStart:targetEnd], subChgNew)
			} else {
				copy(changed[targetStart:targetEnd], subChgOld)
				copy(otherChanged[otherSpan.start:otherSpan.end], subChgNew)
			}

			matchedAny := false
			for _, c := range changed[targetStart:targetEnd] {
				if !c {
					matchedAny = true
					break
				}
			}
			if matchedAny {
				otherGaps = buildUnchangedGaps(otherChanged)
				u = 0
				for k := 0; k < targetEnd; k++ {
					if !changed[k] {
						u++
					}
				}
				i = targetEnd
				continue
			}
		}

		u = targetU
		i = targetEnd
	}

	return nil
}

type placementScore struct {
	indentSum        int
	nonBlankEdges    int
	splitBlockEdges  int
	beforeBlankEdges int
}

func comparePlacementScores(a, b placementScore) int {
	if a.indentSum != b.indentSum {
		return a.indentSum - b.indentSum
	}
	if a.nonBlankEdges != b.nonBlankEdges {
		return a.nonBlankEdges - b.nonBlankEdges
	}
	if a.splitBlockEdges != b.splitBlockEdges {
		return a.splitBlockEdges - b.splitBlockEdges
	}
	return a.beforeBlankEdges - b.beforeBlankEdges
}

func scoreEditPlacement(recs []Line, start, size int) placementScore {
	var total placementScore
	addBoundaryScore(recs, start, &total)
	addBoundaryScore(recs, start+size, &total)
	return total
}

func addBoundaryScore(recs []Line, cut int, score *placementScore) {
	prevBlank := cut > 0 && lineIndentColumn(recs[cut-1].Raw) < 0
	nextBlank := cut < len(recs) && lineIndentColumn(recs[cut].Raw) < 0

	effIndent := nextNonBlankIndent(recs, cut)
	if effIndent < 0 {
		effIndent = 0
	}
	score.indentSum += effIndent

	if !prevBlank && !nextBlank {
		score.nonBlankEdges++
		prevInd := prevNonBlankIndent(recs, cut)
		if prevInd >= 0 && prevInd != effIndent {
			score.splitBlockEdges++
		}
		return
	}
	if !prevBlank && nextBlank {
		score.beforeBlankEdges++
	}
}

func lineIndentColumn(raw string) int {
	const tabWidth = 8
	col := 0
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case ' ':
			col++
		case '\t':
			col += tabWidth - (col % tabWidth)
		case '\r', '\n':
			// Trailing line terminator without non-whitespace content.
		default:
			return col
		}
	}
	return -1
}

func prevNonBlankIndent(recs []Line, cut int) int {
	for i := cut - 1; i >= 0; i-- {
		if ind := lineIndentColumn(recs[i].Raw); ind >= 0 {
			return ind
		}
	}
	return -1
}

func nextNonBlankIndent(recs []Line, cut int) int {
	for i := cut; i < len(recs); i++ {
		if ind := lineIndentColumn(recs[i].Raw); ind >= 0 {
			return ind
		}
	}
	return -1
}
