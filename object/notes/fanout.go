package notes

import (
	"encoding/hex"
	"strings"

	"github.com/greatliontech/git-go/object"
)

// FanoutStats summarizes the current contents of a notes [Tree] when selecting
// the target fanout depth during [Tree.Build].
type FanoutStats struct {
	Format           object.Format
	LoadedNotes      int
	UnloadedSubtrees int
	MaxSubtreeDepth  int
}

// FanoutPolicy selects the target fanout directory depth (number of leading
// two-hex-digit path components) when rebuilding a notes tree. Returned values
// outside 0..stats.Format.RawSize()-1 are clamped to that valid range.
type FanoutPolicy interface {
	SelectFanout(stats FanoutStats) int
}

// FanoutPolicyFunc adapts an ordinary function to [FanoutPolicy].
type FanoutPolicyFunc func(stats FanoutStats) int

// SelectFanout implements [FanoutPolicy]. A nil function falls back to
// [DefaultFanoutPolicy].
func (f FanoutPolicyFunc) SelectFanout(stats FanoutStats) int {
	if f == nil {
		return DefaultFanoutPolicy(stats)
	}
	return f(stats)
}

func normFanoutPolicy(p FanoutPolicy) FanoutPolicy {
	if fn, ok := p.(FanoutPolicyFunc); ok && fn == nil {
		return nil
	}
	return p
}

// DefaultFanoutPolicy chooses a fanout depth based on collection size while
// preserving the depth of untouched lazy subtrees:
//   - flat (0) for fewer than 256 loaded notes when no untouched lazy subtrees
//     are preserved,
//   - depth 1 (2/38 or 2/62) for 256..65535 loaded notes,
//   - depth 2 (2/2/36 or 2/2/60) for 65536..16777215 loaded notes, advancing by
//     one level per additional factor of 256 up to Format.RawSize()-1.
//
// When untouched lazy subtrees remain and LoadedNotes + UnloadedSubtrees >= 16,
// their existing MaxSubtreeDepth is preserved unless the loaded note count
// alone calls for a deeper level, avoiding unnecessary unpacking on sparse
// edits while still collapsing tiny collections back to flat layout.
func DefaultFanoutPolicy(stats FanoutStats) int {
	const minPreserveEntries = 16
	depth := 0
	for n := stats.LoadedNotes; n >= 256; n /= 256 {
		depth++
	}
	if stats.UnloadedSubtrees > 0 && stats.LoadedNotes+stats.UnloadedSubtrees >= minPreserveEntries && stats.MaxSubtreeDepth > depth {
		depth = stats.MaxSubtreeDepth
	}
	return clampFanout(depth, stats.Format)
}

func clampFanout(depth int, format object.Format) int {
	if !format.Valid() || depth <= 0 {
		return 0
	}
	maxDepth := format.RawSize() - 1
	if depth > maxDepth {
		return maxDepth
	}
	return depth
}

func decodeHexExact(dst []byte, s string) bool {
	if len(s) != 2*len(dst) {
		return false
	}
	_, err := hex.Decode(dst, []byte(s))
	return err == nil
}

func parseHexByte(s string) (byte, bool) {
	var b [1]byte
	if !decodeHexExact(b[:], s) {
		return 0, false
	}
	return b[0], true
}

// formatFanoutPath formats a lowercase full object ID hex string with fanout
// leading two-hex-digit directory components (e.g. "01/2345..." for fanout=1).
func formatFanoutPath(hexID string, fanout int) string {
	if fanout <= 0 {
		return hexID
	}
	var b strings.Builder
	b.Grow(len(hexID) + fanout)
	for i := range fanout {
		b.WriteString(hexID[2*i : 2*i+2])
		b.WriteByte('/')
	}
	b.WriteString(hexID[2*fanout:])
	return b.String()
}

// formatPrefixHexPath formats an even-length lowercase hex prefix (such as
// "abcd") into its slash-separated fanout directory path ("ab/cd").
func formatPrefixHexPath(prefixHex string) string {
	if len(prefixHex) <= 2 {
		return prefixHex
	}
	depth := len(prefixHex) / 2
	var b strings.Builder
	b.Grow(len(prefixHex) + depth - 1)
	for i := range depth {
		if i > 0 {
			b.WriteByte('/')
		}
		b.WriteString(prefixHex[2*i : 2*i+2])
	}
	return b.String()
}

func formatNonNotePrefixPath(prefixHex, name string) string {
	if prefixHex == "" {
		return name
	}
	return formatPrefixHexPath(prefixHex) + "/" + name
}
