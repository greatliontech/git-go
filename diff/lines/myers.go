package lines

import (
	"context"
	"math"
)

type myersAlgorithm struct {
	exact bool
}

// Myers returns the default Myers O(ND) line-diff Algorithm.
func Myers() Algorithm {
	return myersAlgorithm{exact: false}
}

// Minimal returns the minimal (--minimal) Myers line-diff Algorithm guaranteed
// to compute a shortest edit script.
func Minimal() Algorithm {
	return myersAlgorithm{exact: true}
}

func (a myersAlgorithm) Name() string {
	if a.exact {
		return "minimal"
	}
	return "myers"
}

func (a myersAlgorithm) Diff(ctx context.Context, old, new []Line) ([]RangePair, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	old, new = ensureClassified(old, new)
	buf := make([]bool, len(old)+len(new))
	changedOld := buf[:len(old):len(old)]
	changedNew := buf[len(old):]
	if err := myersDiffInto(ctx, old, new, a.exact, changedOld, changedNew); err != nil {
		return nil, err
	}
	return changeVectorsToPairs(changedOld, changedNew), nil
}

func ensureClassified(old, new []Line) ([]Line, []Line) {
	if len(old)+len(new) == 0 || linesAreClassified(old, new) {
		return old, new
	}
	return cloneAndClassify(old, new, ExactIdentity())
}

func cloneAndClassify(old, new []Line, rule IdentityRule) ([]Line, []Line) {
	if len(old)+len(new) == 0 {
		return old, new
	}
	oldCopy := make([]Line, len(old))
	copy(oldCopy, old)
	newCopy := make([]Line, len(new))
	copy(newCopy, new)
	ClassifyLines(oldCopy, newCopy, rule)
	return oldCopy, newCopy
}

// myersDiffInto computes a line-level edit script over old and new using
// Eugene Myers' (1986) linear-space divide-and-conquer bidirectional search.
// When exact is true, every subproblem runs to guaranteed minimum edit distance;
// when exact is false, large high-edit-distance subproblems split at the
// furthest-reaching frontier once a square-root edit budget is reached.
func myersDiffInto(ctx context.Context, old, new []Line, exact bool, changedOld, changedNew []bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	nOld := len(old)
	nNew := len(new)
	if nOld == 0 && nNew == 0 {
		return nil
	}

	// Trim common matching leading and trailing lines.
	prefix := 0
	for prefix < nOld && prefix < nNew && old[prefix].Class == new[prefix].Class {
		prefix++
	}
	oldEnd := nOld
	newEnd := nNew
	for oldEnd > prefix && newEnd > prefix && old[oldEnd-1].Class == new[newEnd-1].Class {
		oldEnd--
		newEnd--
	}
	if oldEnd == prefix {
		for j := prefix; j < newEnd; j++ {
			changedNew[j] = true
		}
		return nil
	}
	if newEnd == prefix {
		for i := prefix; i < oldEnd; i++ {
			changedOld[i] = true
		}
		return nil
	}

	// Filter out lines whose class never occurs on the opposite side.
	// Such lines cannot belong to any common subsequence, so removing them up
	// front preserves exact minimal edit distance while shrinking the core box.
	// Use a shifted dense slice when the window's class span is compact, and a
	// map when called on a small subrange whose classes are sparse in a larger
	// file so every call stays O(windowLen) in time and space.
	minClass := old[prefix].Class
	maxClass := minClass
	for i := prefix + 1; i < oldEnd; i++ {
		if c := old[i].Class; c < minClass {
			minClass = c
		} else if c > maxClass {
			maxClass = c
		}
	}
	for j := prefix; j < newEnd; j++ {
		if c := new[j].Class; c < minClass {
			minClass = c
		} else if c > maxClass {
			maxClass = c
		}
	}

	windowLen := (oldEnd - prefix) + (newEnd - prefix)
	span := maxClass - minClass + 1
	oldIdx := make([]int, 0, oldEnd-prefix)
	newIdx := make([]int, 0, newEnd-prefix)

	if span <= 4*windowLen {
		seen := make([]uint8, span)
		const (
			inOld uint8 = 1 << 0
			inNew uint8 = 1 << 1
		)
		for i := prefix; i < oldEnd; i++ {
			seen[old[i].Class-minClass] |= inOld
		}
		for j := prefix; j < newEnd; j++ {
			seen[new[j].Class-minClass] |= inNew
		}
		for i := prefix; i < oldEnd; i++ {
			if seen[old[i].Class-minClass]&inNew != 0 {
				oldIdx = append(oldIdx, i)
			} else {
				changedOld[i] = true
			}
		}
		for j := prefix; j < newEnd; j++ {
			if seen[new[j].Class-minClass]&inOld != 0 {
				newIdx = append(newIdx, j)
			} else {
				changedNew[j] = true
			}
		}
	} else {
		seen := make(map[int]uint8, windowLen)
		const (
			inOld uint8 = 1 << 0
			inNew uint8 = 1 << 1
		)
		for i := prefix; i < oldEnd; i++ {
			seen[old[i].Class] |= inOld
		}
		for j := prefix; j < newEnd; j++ {
			seen[new[j].Class] |= inNew
		}
		for i := prefix; i < oldEnd; i++ {
			if seen[old[i].Class]&inNew != 0 {
				oldIdx = append(oldIdx, i)
			} else {
				changedOld[i] = true
			}
		}
		for j := prefix; j < newEnd; j++ {
			if seen[new[j].Class]&inOld != 0 {
				newIdx = append(newIdx, j)
			} else {
				changedNew[j] = true
			}
		}
	}
	if len(oldIdx) == 0 {
		for _, j := range newIdx {
			changedNew[j] = true
		}
		return nil
	}
	if len(newIdx) == 0 {
		for _, i := range oldIdx {
			changedOld[i] = true
		}
		return nil
	}

	maxD := (len(oldIdx) + len(newIdx) + 1) / 2
	bufLen := 2*maxD + 5
	solver := &myersSolver{
		ctx:        ctx,
		old:        old,
		new:        new,
		oldIdx:     oldIdx,
		newIdx:     newIdx,
		changedOld: changedOld,
		changedNew: changedNew,
		exact:      exact,
		vf:         make([]int, bufLen),
		vb:         make([]int, bufLen),
	}
	return solver.solve(0, len(oldIdx), 0, len(newIdx))
}

type myersSnake struct {
	startX int
	startY int
	endX   int
	endY   int
}

type myersSolver struct {
	ctx        context.Context
	old        []Line
	new        []Line
	oldIdx     []int
	newIdx     []int
	changedOld []bool
	changedNew []bool
	exact      bool
	vf         []int
	vb         []int
}

func (s *myersSolver) equalAt(a, b int) bool {
	return s.old[s.oldIdx[a]].Class == s.new[s.newIdx[b]].Class
}

func (s *myersSolver) solve(a0, a1, b0, b1 int) error {
	for {
		if err := s.ctx.Err(); err != nil {
			return err
		}

		// Shrink along identical leading and trailing diagonals.
		for a0 < a1 && b0 < b1 && s.equalAt(a0, b0) {
			a0++
			b0++
		}
		for a0 < a1 && b0 < b1 && s.equalAt(a1-1, b1-1) {
			a1--
			b1--
		}

		if a0 == a1 {
			for j := b0; j < b1; j++ {
				s.changedNew[s.newIdx[j]] = true
			}
			return nil
		}
		if b0 == b1 {
			for i := a0; i < a1; i++ {
				s.changedOld[s.oldIdx[i]] = true
			}
			return nil
		}

		snake, err := s.findMiddleSnake(a0, a1, b0, b1)
		if err != nil {
			return err
		}

		leftLen := snake.startX + snake.startY
		rightLen := (a1 - (a0 + snake.endX)) + (b1 - (b0 + snake.endY))
		// Recurse on the smaller subproblem and loop on the larger half to keep
		// stack depth logarithmic.
		if leftLen <= rightLen {
			if err := s.solve(a0, a0+snake.startX, b0, b0+snake.startY); err != nil {
				return err
			}
			a0 += snake.endX
			b0 += snake.endY
		} else {
			if err := s.solve(a0+snake.endX, a1, b0+snake.endY, b1); err != nil {
				return err
			}
			a1 = a0 + snake.startX
			b1 = b0 + snake.startY
		}
	}
}

func (s *myersSolver) findMiddleSnake(a0, a1, b0, b1 int) (myersSnake, error) {
	n := a1 - a0
	m := b1 - b0
	delta := n - m
	odd := (delta & 1) != 0
	maxD := (n + m + 1) / 2
	dLimit := maxD
	if !s.exact {
		budget := max(512, 2*int(math.Sqrt(float64(n+m))))
		if budget < dLimit {
			dLimit = budget
		}
	}

	off := dLimit + 2
	vf := s.vf
	vb := s.vb

	// Because leading and trailing equal elements were stripped before calling
	// findMiddleSnake, d = 0 reaches (0, 0) forward and (n, m) backward with
	// zero-length snakes.
	vf[off] = 0
	vb[off] = n

	for d := 1; d <= dLimit; d++ {
		if d&63 == 0 {
			if err := s.ctx.Err(); err != nil {
				return myersSnake{}, err
			}
		}

		// Forward frontier: diagonal k = x - y from +d down to -d (preferring
		// deletions before insertions on equal-cost ties), keeping all points
		// strictly inside the [0..n] x [0..m] edit graph box.
		for k := d; k >= -d; k -= 2 {
			downX := -1
			if k < d {
				px := vf[off+k+1]
				if px >= 0 && px-k <= m {
					downX = px
				}
			}
			rightX := -1
			if k > -d {
				px := vf[off+k-1]
				if px >= 0 && px+1 <= n {
					rightX = px + 1
				}
			}
			x := max(downX, rightX)
			if x < 0 {
				vf[off+k] = -1
				continue
			}
			y := x - k
			sx, sy := x, y
			for x < n && y < m && s.equalAt(a0+x, b0+y) {
				x++
				y++
			}
			vf[off+k] = x

			if odd {
				c := k - delta
				if c >= -(d-1) && c <= d-1 {
					bx := vb[off+c]
					if bx <= n && x >= bx {
						return myersSnake{
							startX: sx,
							startY: sy,
							endX:   x,
							endY:   y,
						}, nil
					}
				}
			}
		}

		// Backward frontier: reverse diagonal c = (x - y) - delta from +d down
		// to -d so equal-cost ties consistently favor deletions before insertions.
		for c := d; c >= -d; c -= 2 {
			k := c + delta
			upX := n + 1
			if c > -d {
				px := vb[off+c-1]
				if px <= n && px-k >= 0 {
					upX = px
				}
			}
			leftX := n + 1
			if c < d {
				px := vb[off+c+1]
				if px <= n && px-1 >= 0 {
					leftX = px - 1
				}
			}
			x := min(upX, leftX)
			if x > n {
				vb[off+c] = n + 1
				continue
			}
			y := x - k
			ex, ey := x, y
			for x > 0 && y > 0 && s.equalAt(a0+x-1, b0+y-1) {
				x--
				y--
			}
			vb[off+c] = x

			if !odd && k >= -d && k <= d {
				fx := vf[off+k]
				if fx >= 0 && fx >= x {
					return myersSnake{
						startX: x,
						startY: y,
						endX:   ex,
						endY:   ey,
					}, nil
				}
			}
		}
	}

	// Non-minimal budget reached before frontiers met: split at whichever
	// frontier advanced furthest strictly inside the box.
	bestFwdProgress := -1
	bestFwdX, bestFwdY := 0, 0
	for k := -dLimit; k <= dLimit; k += 2 {
		x := vf[off+k]
		if x < 0 {
			continue
		}
		y := x - k
		progress := x + y
		if progress > 0 && progress < n+m && progress > bestFwdProgress {
			bestFwdProgress = progress
			bestFwdX = x
			bestFwdY = y
		}
	}

	bestBwdProgress := -1
	bestBwdX, bestBwdY := n, m
	for c := -dLimit; c <= dLimit; c += 2 {
		x := vb[off+c]
		if x > n {
			continue
		}
		y := x - (c + delta)
		progress := (n - x) + (m - y)
		if progress > 0 && progress < n+m && progress > bestBwdProgress {
			bestBwdProgress = progress
			bestBwdX = x
			bestBwdY = y
		}
	}

	if bestFwdProgress >= bestBwdProgress && bestFwdProgress > 0 {
		return myersSnake{startX: bestFwdX, startY: bestFwdY, endX: bestFwdX, endY: bestFwdY}, nil
	}
	if bestBwdProgress > 0 {
		return myersSnake{startX: bestBwdX, startY: bestBwdY, endX: bestBwdX, endY: bestBwdY}, nil
	}
	// Guaranteed interior fallback (n >= 1, m >= 1).
	return myersSnake{startX: n / 2, startY: m / 2, endX: n / 2, endY: m / 2}, nil
}
