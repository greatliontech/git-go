package refs

import (
	"cmp"
	"strings"
)

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func byteAt(s string, i int) int {
	if i < len(s) {
		return int(s[i])
	}
	return -1
}

func firstDiffOffset(a, b string) int {
	n := min(len(a), len(b))
	for i := range n {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}

func digitRunLen(s string, start int) int {
	end := start
	for end < len(s) && isASCIIDigit(s[end]) {
		end++
	}
	return end - start
}

// bestPrereleaseMatch finds the winning configured prerelease suffix in s
// spanning or ending at diffOff. Earlier start indices win; ties at the same
// start index break by longest suffix, then earliest declaration index.
func bestPrereleaseMatch(s string, diffOff int, suffixes []string) (confPos int, matched bool) {
	bestStart := diffOff + 1
	bestLen := -1
	bestIdx := -1
	for idx, suffix := range suffixes {
		minStart := max(0, diffOff-len(suffix))
		maxStart := min(diffOff, bestStart)
		if len(suffix) <= bestLen && maxStart == bestStart {
			maxStart--
		}
		for i := minStart; i <= maxStart; i++ {
			if strings.HasPrefix(s[i:], suffix) {
				bestIdx = idx
				bestStart = i
				bestLen = len(suffix)
				break
			}
		}
	}
	return bestIdx, bestIdx >= 0
}

func comparePrereleaseSuffixes(a, b string, diffOff int, suffixes []string) (int, bool) {
	if len(suffixes) == 0 {
		return 0, false
	}
	posA, okA := bestPrereleaseMatch(a, diffOff, suffixes)
	posB, okB := bestPrereleaseMatch(b, diffOff, suffixes)
	if !okA && !okB {
		return 0, false
	}
	if okA && okB {
		if posA == posB {
			return 0, false
		}
		return cmp.Compare(posA, posB), true
	}
	if okA {
		return -1, true
	}
	return 1, true
}

func compareVersionAtDiff(a, b string, diffOff int) int {
	c1 := byteAt(a, diffOff)
	c2 := byteAt(b, diffOff)
	d1 := c1 >= '0' && c1 <= '9'
	d2 := c2 >= '0' && c2 <= '9'

	// Find the start of any common ASCII digit run immediately preceding diffOff.
	runStart := diffOff
	for runStart > 0 && isASCIIDigit(a[runStart-1]) {
		runStart--
	}

	if runStart == diffOff {
		// No shared digit prefix: two positive integers (starting with '1'..'9')
		// compare by digit-run length first, then first differing digit.
		if c1 >= '1' && c1 <= '9' && c2 >= '1' && c2 <= '9' {
			if d := cmp.Compare(digitRunLen(a, diffOff), digitRunLen(b, diffOff)); d != 0 {
				return d
			}
		}
		return cmp.Compare(c1, c2)
	}

	// Shared digit prefix starting with a non-zero digit: integral comparison.
	if a[runStart] != '0' {
		switch {
		case d1 && d2:
			if d := cmp.Compare(digitRunLen(a, diffOff), digitRunLen(b, diffOff)); d != 0 {
				return d
			}
			return cmp.Compare(c1, c2)
		case d1:
			return 1
		case d2:
			return -1
		default:
			return cmp.Compare(c1, c2)
		}
	}

	// Shared digit prefix starting with '0': if all shared digits are '0', a
	// continuing digit (fractional form like "005" or "09") sorts before a
	// non-digit (integer zero like "0" or "0a"). Once a non-zero digit has
	// appeared in the shared prefix, compare bytes lexicographically.
	allZeros := true
	for i := runStart; i < diffOff; i++ {
		if a[i] != '0' {
			allZeros = false
			break
		}
	}
	if allZeros && d1 != d2 {
		if d1 {
			return -1
		}
		return 1
	}
	return cmp.Compare(c1, c2)
}

// CompareVersion compares `a` and `b` using natural version ordering:
// non-leading-zero digit runs compare as integers (longer run wins, then first
// differing digit), leading-zero digit runs compare fractionally (`005 < 05 <
// 09 < 0 < 1 < 9 < 10`), and optional `suffixes` (`versionsort.suffix`) place
// configured prerelease suffixes spanning or ending at the first differing byte
// ahead of unsuffixed strings or in declaration order.
func CompareVersion(a, b string, suffixes []string) int {
	if a == b {
		return 0
	}
	diffOff := firstDiffOffset(a, b)
	if preDiff, ok := comparePrereleaseSuffixes(a, b, diffOff, suffixes); ok {
		return preDiff
	}
	return compareVersionAtDiff(a, b, diffOff)
}
