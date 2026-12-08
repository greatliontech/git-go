package lines

import "context"

const histogramMaxFreqCap = 128

type histogramAlgorithm struct{}

// Histogram returns the Histogram line-diff Algorithm.
func Histogram() Algorithm {
	return histogramAlgorithm{}
}

func (histogramAlgorithm) Name() string {
	return "histogram"
}

func (histogramAlgorithm) Diff(ctx context.Context, old, new []Line) ([]RangePair, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	old, new = ensureClassified(old, new)
	buf := make([]bool, len(old)+len(new))
	changedOld := buf[:len(old):len(old)]
	changedNew := buf[len(old):]

	maxClass := 0
	for i := range old {
		if old[i].Class > maxClass {
			maxClass = old[i].Class
		}
	}
	for j := range new {
		if new[j].Class > maxClass {
			maxClass = new[j].Class
		}
	}

	solver := &histogramSolver{
		ctx:        ctx,
		old:        old,
		new:        new,
		changedOld: changedOld,
		changedNew: changedNew,
		buckets:    make([]histogramBucket, maxClass+1),
		nextOcc:    make([]int, len(old)),
	}
	if err := solver.solve(0, len(old), 0, len(new)); err != nil {
		return nil, err
	}
	return changeVectorsToPairs(changedOld, changedNew), nil
}

// RediffMergedGroup implements MergedGroupRediffer.
func (histogramAlgorithm) RediffMergedGroup(ctx context.Context, old, new []Line) ([]RangePair, error) {
	return Myers().Diff(ctx, old, new)
}

type histogramBucket struct {
	gen   uint32
	head  int
	count int
}

type matchedBlock struct {
	oldStart int
	oldEnd   int
	newStart int
	newEnd   int
	minFreq  int
}

type histogramSolver struct {
	ctx        context.Context
	old        []Line
	new        []Line
	changedOld []bool
	changedNew []bool
	buckets    []histogramBucket
	nextOcc    []int
	gen        uint32
}

func (s *histogramSolver) nextGen() uint32 {
	s.gen++
	if s.gen == 0 {
		clear(s.buckets)
		s.gen = 1
	}
	return s.gen
}

func (s *histogramSolver) solve(a0, a1, b0, b1 int) error {
	for {
		if err := s.ctx.Err(); err != nil {
			return err
		}

		// Trim matching leading and trailing lines.
		for a0 < a1 && b0 < b1 && s.old[a0].Class == s.new[b0].Class {
			a0++
			b0++
		}
		for a0 < a1 && b0 < b1 && s.old[a1-1].Class == s.new[b1-1].Class {
			a1--
			b1--
		}

		if a0 == a1 {
			for j := b0; j < b1; j++ {
				s.changedNew[j] = true
			}
			return nil
		}
		if b0 == b1 {
			for i := a0; i < a1; i++ {
				s.changedOld[i] = true
			}
			return nil
		}

		best, found, hasCommon := s.findLowestFreqBlock(a0, a1, b0, b1)
		if !hasCommon {
			for i := a0; i < a1; i++ {
				s.changedOld[i] = true
			}
			for j := b0; j < b1; j++ {
				s.changedNew[j] = true
			}
			return nil
		}
		if !found {
			// All common lines exceed the low-frequency cap; fall back to Myers.
			return myersDiffInto(
				s.ctx,
				s.old[a0:a1],
				s.new[b0:b1],
				false,
				s.changedOld[a0:a1],
				s.changedNew[b0:b1],
			)
		}

		leftLen := (best.oldStart - a0) + (best.newStart - b0)
		rightLen := (a1 - best.oldEnd) + (b1 - best.newEnd)
		if leftLen <= rightLen {
			if err := s.solve(a0, best.oldStart, b0, best.newStart); err != nil {
				return err
			}
			a0 = best.oldEnd
			b0 = best.newEnd
		} else {
			if err := s.solve(best.oldEnd, a1, best.newEnd, b1); err != nil {
				return err
			}
			a1 = best.oldStart
			b1 = best.newStart
		}
	}
}

// findLowestFreqBlock indexes old[a0:a1] by line class and scans new[b0:b1] for
// the matching contiguous block containing the rarest line in old[a0:a1] (up to
// histogramMaxFreqCap occurrences), breaking ties by longest block length.
func (s *histogramSolver) findLowestFreqBlock(a0, a1, b0, b1 int) (best matchedBlock, found bool, hasCommon bool) {
	gen := s.nextGen()

	// Build ascending per-class occurrence lists by iterating backwards.
	for i := a1 - 1; i >= a0; i-- {
		c := s.old[i].Class
		b := &s.buckets[c]
		if b.gen != gen {
			s.nextOcc[i] = -1
			*b = histogramBucket{gen: gen, head: i, count: 1}
		} else {
			s.nextOcc[i] = b.head
			b.head = i
			b.count++
		}
	}

	best.minFreq = histogramMaxFreqCap

	for j := b0; j < b1; {
		c := s.new[j].Class
		b := &s.buckets[c]
		if b.gen != gen {
			j++
			continue
		}
		hasCommon = true
		if b.count > best.minFreq {
			j++
			continue
		}

		nextJ := j + 1
		for occ := b.head; occ >= 0; {
			aStart, bStart := occ, j
			aEnd, bEnd := occ+1, j+1
			blockMinFreq := b.count

			for aStart > a0 && bStart > b0 && s.old[aStart-1].Class == s.new[bStart-1].Class {
				aStart--
				bStart--
				if freq := s.buckets[s.old[aStart].Class].count; freq < blockMinFreq {
					blockMinFreq = freq
				}
			}
			for aEnd < a1 && bEnd < b1 && s.old[aEnd].Class == s.new[bEnd].Class {
				if freq := s.buckets[s.old[aEnd].Class].count; freq < blockMinFreq {
					blockMinFreq = freq
				}
				aEnd++
				bEnd++
			}

			if bEnd > nextJ {
				nextJ = bEnd
			}

			blockLen := aEnd - aStart
			bestLen := best.oldEnd - best.oldStart
			if !found || blockMinFreq < best.minFreq || (blockMinFreq == best.minFreq && blockLen > bestLen) {
				best = matchedBlock{
					oldStart: aStart,
					oldEnd:   aEnd,
					newStart: bStart,
					newEnd:   bEnd,
					minFreq:  blockMinFreq,
				}
				found = true
			}

			// Skip occurrences already covered inside [aStart, aEnd).
			occ = s.nextOcc[occ]
			for occ >= 0 && occ < aEnd {
				occ = s.nextOcc[occ]
			}
		}

		j = nextJ
	}

	return best, found, hasCommon
}
