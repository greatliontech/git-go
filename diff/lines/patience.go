package lines

import (
	"context"
	"slices"
	"sort"
	"strings"
)

type patienceAlgorithm struct {
	anchors []string
}

// Patience returns the Patience line-diff Algorithm with optional new-side line
// anchor prefixes (--anchored=<text>).
func Patience(anchors ...string) Algorithm {
	return patienceAlgorithm{
		anchors: slices.Clone(anchors),
	}
}

func (a patienceAlgorithm) Name() string {
	return "patience"
}

// Anchors returns a copy of the configured new-side anchor prefixes.
func (a patienceAlgorithm) Anchors() []string {
	return slices.Clone(a.anchors)
}

func (a patienceAlgorithm) Diff(ctx context.Context, old, new []Line) ([]RangePair, error) {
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

	solver := &patienceSolver{
		ctx:        ctx,
		old:        old,
		new:        new,
		anchors:    a.anchors,
		changedOld: changedOld,
		changedNew: changedNew,
		slots:      make([]patienceSlot, maxClass+1),
	}
	if err := solver.solve(0, len(old), 0, len(new)); err != nil {
		return nil, err
	}
	return changeVectorsToPairs(changedOld, changedNew), nil
}

type patienceSlot struct {
	gen      uint32
	oldCount int
	newCount int
	oldIdx   int
	newIdx   int
}

type uniqueMatch struct {
	oldIdx int
	newIdx int
}

type patienceSolver struct {
	ctx        context.Context
	old        []Line
	new        []Line
	anchors    []string
	changedOld []bool
	changedNew []bool
	slots      []patienceSlot
	gen        uint32
}

func (s *patienceSolver) nextGen() uint32 {
	s.gen++
	if s.gen == 0 {
		clear(s.slots)
		s.gen = 1
	}
	return s.gen
}

func (s *patienceSolver) isAnchored(line string) bool {
	for _, prefix := range s.anchors {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

func (s *patienceSolver) solve(a0, a1, b0, b1 int) error {
	for {
		if err := s.ctx.Err(); err != nil {
			return err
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

		// Count line occurrences over the full subrange BEFORE trimming matching
		// edges so repeated boundary lines do not become spuriously unique.
		gen := s.nextGen()
		for i := a0; i < a1; i++ {
			c := s.old[i].Class
			slot := &s.slots[c]
			if slot.gen != gen {
				*slot = patienceSlot{gen: gen, oldCount: 1, oldIdx: i}
			} else {
				slot.oldCount++
			}
		}

		hasAnyCommon := false
		for j := b0; j < b1; j++ {
			c := s.new[j].Class
			slot := &s.slots[c]
			if slot.gen != gen {
				continue
			}
			hasAnyCommon = true
			slot.newCount++
			slot.newIdx = j
		}

		if !hasAnyCommon {
			for i := a0; i < a1; i++ {
				s.changedOld[i] = true
			}
			for j := b0; j < b1; j++ {
				s.changedNew[j] = true
			}
			return nil
		}

		// Collect unique common line pairs in ascending old-index order.
		var unique []uniqueMatch
		var anchored []uniqueMatch
		for i := a0; i < a1; i++ {
			slot := &s.slots[s.old[i].Class]
			if slot.gen == gen && slot.oldCount == 1 && slot.newCount == 1 {
				m := uniqueMatch{oldIdx: slot.oldIdx, newIdx: slot.newIdx}
				unique = append(unique, m)
				if len(s.anchors) > 0 && s.isAnchored(s.new[slot.newIdx].Raw) {
					anchored = append(anchored, m)
				}
			}
		}

		// Prefer an LIS of anchored unique lines when any exist; otherwise compute
		// the LIS over all unique common lines.
		var chain []uniqueMatch
		if len(anchored) > 0 {
			chain = longestIncreasingMatches(anchored)
		} else if len(unique) > 0 {
			chain = longestIncreasingMatches(unique)
		}

		if len(chain) == 0 {
			return myersDiffInto(
				s.ctx,
				s.old[a0:a1],
				s.new[b0:b1],
				false,
				s.changedOld[a0:a1],
				s.changedNew[b0:b1],
			)
		}

		curA, curB := a0, b0
		for idx, m := range chain {
			if m.oldIdx < curA || m.newIdx < curB {
				continue
			}
			// Expand backward from the anchor and forward from the gap start along
			// matching lines before recursing into the unmatched interior.
			nextA, nextB := m.oldIdx, m.newIdx
			for nextA > curA && nextB > curB && s.old[nextA-1].Class == s.new[nextB-1].Class {
				nextA--
				nextB--
			}
			for curA < nextA && curB < nextB && s.old[curA].Class == s.new[curB].Class {
				curA++
				curB++
			}
			if curA < nextA || curB < nextB {
				if err := s.solve(curA, nextA, curB, nextB); err != nil {
					return err
				}
			}
			limitA, limitB := a1, b1
			if idx+1 < len(chain) {
				limitA = chain[idx+1].oldIdx
				limitB = chain[idx+1].newIdx
			}
			curA = m.oldIdx + 1
			curB = m.newIdx + 1
			for curA < limitA && curB < limitB && s.old[curA].Class == s.new[curB].Class {
				curA++
				curB++
			}
		}

		endA, endB := a1, b1
		for curA < endA && curB < endB && s.old[endA-1].Class == s.new[endB-1].Class {
			endA--
			endB--
		}
		if curA == endA && curB == endB {
			return nil
		}
		// Tail-iterate on the trailing gap to bound recursion depth on right-skewed inputs.
		a0, a1, b0, b1 = curA, endA, curB, endB
	}
}

// longestIncreasingMatches returns the longest strictly increasing subsequence
// of matches ordered by newIdx using patience sorting piles.
func longestIncreasingMatches(matches []uniqueMatch) []uniqueMatch {
	if len(matches) == 0 {
		return nil
	}
	tails := make([]int, 0, len(matches))
	prev := make([]int, len(matches))

	for i, m := range matches {
		pos := sort.Search(len(tails), func(k int) bool {
			return matches[tails[k]].newIdx >= m.newIdx
		})
		if pos > 0 {
			prev[i] = tails[pos-1]
		} else {
			prev[i] = -1
		}
		if pos == len(tails) {
			tails = append(tails, i)
		} else {
			tails[pos] = i
		}
	}

	result := make([]uniqueMatch, len(tails))
	idx := tails[len(tails)-1]
	for k := len(tails) - 1; k >= 0; k-- {
		result[k] = matches[idx]
		idx = prev[idx]
	}
	return result
}
