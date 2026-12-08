package bitmap

import (
	"math"
	"math/bits"
	"slices"

	"github.com/greatliontech/git-go/lib/ewah"
)

// WordSet is an uncompressed, dynamically growable 64-bit word bitset over
// non-negative bit positions.
type WordSet struct {
	words []uint64
}

// NewWordSet allocates an empty [WordSet] pre-sized for bitCapacity bits.
func NewWordSet(bitCapacity int) *WordSet {
	if bitCapacity <= 0 {
		return &WordSet{}
	}
	wordCap := (bitCapacity + ewah.BitsInWord - 1) / ewah.BitsInWord
	return &WordSet{
		words: make([]uint64, 0, wordCap),
	}
}

// FromEWAH expands bm into a new uncompressed [WordSet].
func FromEWAH(bm *ewah.Bitmap) *WordSet {
	if bm == nil || bm.BitSize() == 0 {
		return &WordSet{}
	}
	wordCap := (int(bm.BitSize()) + ewah.BitsInWord - 1) / ewah.BitsInWord
	words := make([]uint64, 0, wordCap)
	it := bm.NewWordIterator()
	for {
		w, ok := it.Next()
		if !ok {
			break
		}
		words = append(words, w)
	}
	return &WordSet{words: words}
}

// Clone returns an independent deep copy of s.
func (s *WordSet) Clone() *WordSet {
	if s == nil {
		return nil
	}
	return &WordSet{words: slices.Clone(s.words)}
}

// Reset clears all bits in s while retaining underlying slice capacity.
func (s *WordSet) Reset() {
	if s == nil {
		return
	}
	clear(s.words)
	s.words = s.words[:0]
}

// Words returns a defensive copy of s's uncompressed 64-bit words.
func (s *WordSet) Words() []uint64 {
	if s == nil {
		return nil
	}
	return slices.Clone(s.words)
}

func (s *WordSet) ensureWords(n int) {
	if n <= len(s.words) {
		return
	}
	if n <= cap(s.words) {
		prev := len(s.words)
		s.words = s.words[:n]
		clear(s.words[prev:])
		return
	}
	grown := make([]uint64, n, max(n, cap(s.words)*2))
	copy(grown, s.words)
	s.words = grown
}

// Set marks bit position pos in s.
func (s *WordSet) Set(pos uint32) {
	wIdx := int(uint64(pos) / ewah.BitsInWord)
	s.ensureWords(wIdx + 1)
	s.words[wIdx] |= uint64(1) << (pos % ewah.BitsInWord)
}

// Unset clears bit position pos in s.
func (s *WordSet) Unset(pos uint32) {
	if s == nil {
		return
	}
	wIdx := int(uint64(pos) / ewah.BitsInWord)
	if wIdx < len(s.words) {
		s.words[wIdx] &^= uint64(1) << (pos % ewah.BitsInWord)
	}
}

// Get reports whether bit position pos is set in s.
func (s *WordSet) Get(pos uint32) bool {
	if s == nil {
		return false
	}
	wIdx := int(uint64(pos) / ewah.BitsInWord)
	if wIdx >= len(s.words) {
		return false
	}
	return (s.words[wIdx] & (uint64(1) << (pos % ewah.BitsInWord))) != 0
}

// IsEmpty reports whether zero bits are set in s.
func (s *WordSet) IsEmpty() bool {
	if s == nil {
		return true
	}
	for _, w := range s.words {
		if w != 0 {
			return false
		}
	}
	return true
}

// PopCount returns the total number of set bits in s.
func (s *WordSet) PopCount() int {
	if s == nil {
		return 0
	}
	var total int
	for _, w := range s.words {
		total += bits.OnesCount64(w)
	}
	return total
}

// Or unions all set bits of other into s.
func (s *WordSet) Or(other *WordSet) {
	if s == nil || other == nil || len(other.words) == 0 {
		return
	}
	s.ensureWords(len(other.words))
	for i, w := range other.words {
		s.words[i] |= w
	}
}

// OrEWAH unions all set bits of bm into s without allocating an intermediate bitset.
func (s *WordSet) OrEWAH(bm *ewah.Bitmap) {
	if s == nil || bm == nil || bm.BitSize() == 0 {
		return
	}
	need := int((uint64(bm.BitSize()) + ewah.BitsInWord - 1) / ewah.BitsInWord)
	s.ensureWords(need)
	it := bm.NewWordIterator()
	for i := 0; ; i++ {
		w, ok := it.Next()
		if !ok {
			break
		}
		if w == 0 {
			continue
		}
		s.ensureWords(i + 1)
		s.words[i] |= w
	}
}

// And intersects s in place with other.
func (s *WordSet) And(other *WordSet) {
	if s == nil {
		return
	}
	if other == nil || len(other.words) == 0 {
		clear(s.words)
		s.words = s.words[:0]
		return
	}
	common := min(len(s.words), len(other.words))
	for i := range common {
		s.words[i] &= other.words[i]
	}
	if len(s.words) > common {
		clear(s.words[common:])
		s.words = s.words[:common]
	}
}

// AndNot clears from s every bit that is set in other.
func (s *WordSet) AndNot(other *WordSet) {
	if s == nil || other == nil {
		return
	}
	common := min(len(s.words), len(other.words))
	for i := range common {
		s.words[i] &^= other.words[i]
	}
}

// AndNotEWAH clears from s every bit that is set in bm.
func (s *WordSet) AndNotEWAH(bm *ewah.Bitmap) {
	if s == nil || bm == nil || len(s.words) == 0 || bm.BitSize() == 0 {
		return
	}
	it := bm.NewWordIterator()
	for i := 0; i < len(s.words); i++ {
		w, ok := it.Next()
		if !ok {
			break
		}
		s.words[i] &^= w
	}
}

// IsSubsetOf reports whether every set bit in s is also set in super.
func (s *WordSet) IsSubsetOf(super *WordSet) bool {
	if s == nil {
		return true
	}
	var superWords []uint64
	if super != nil {
		superWords = super.words
	}
	common := min(len(s.words), len(superWords))
	for i := range common {
		if (s.words[i] &^ superWords[i]) != 0 {
			return false
		}
	}
	for i := common; i < len(s.words); i++ {
		if s.words[i] != 0 {
			return false
		}
	}
	return true
}

// Equals reports whether s and other contain the exact same set bits.
func (s *WordSet) Equals(other *WordSet) bool {
	var a, b []uint64
	if s != nil {
		a = s.words
	}
	if other != nil {
		b = other.words
	}
	common := min(len(a), len(b))
	for i := range common {
		if a[i] != b[i] {
			return false
		}
	}
	for i := common; i < len(a); i++ {
		if a[i] != 0 {
			return false
		}
	}
	for i := common; i < len(b); i++ {
		if b[i] != 0 {
			return false
		}
	}
	return true
}

// EqualsEWAH reports whether s and bm contain the exact same set bits.
func (s *WordSet) EqualsEWAH(bm *ewah.Bitmap) bool {
	var words []uint64
	if s != nil {
		words = s.words
	}
	it := bm.NewWordIterator()
	i := 0
	for {
		w, ok := it.Next()
		if !ok {
			break
		}
		var sw uint64
		if i < len(words) {
			sw = words[i]
		}
		if sw != w {
			return false
		}
		i++
	}
	for ; i < len(words); i++ {
		if words[i] != 0 {
			return false
		}
	}
	return true
}

// IsEWAHSubset reports whether every set bit in bm is set in super.
func IsEWAHSubset(bm *ewah.Bitmap, super *WordSet) bool {
	if bm == nil || bm.BitSize() == 0 {
		return true
	}
	var superWords []uint64
	if super != nil {
		superWords = super.words
	}
	it := bm.NewWordIterator()
	for i := 0; ; i++ {
		w, ok := it.Next()
		if !ok {
			return true
		}
		if w == 0 {
			continue
		}
		if i >= len(superWords) || (w&^superWords[i]) != 0 {
			return false
		}
	}
}

// ForEachSetBit calls fn for every set bit position in s in strictly ascending
// order, stopping early and returning false if fn returns false.
func (s *WordSet) ForEachSetBit(fn func(pos uint32) bool) bool {
	if s == nil {
		return true
	}
	for wIdx, w := range s.words {
		base := uint64(wIdx) * ewah.BitsInWord
		for w != 0 {
			tz := uint64(bits.TrailingZeros64(w))
			pos := base + tz
			if pos > math.MaxUint32 {
				return true
			}
			if !fn(uint32(pos)) {
				return false
			}
			w &= w - 1
		}
	}
	return true
}

// ToEWAH encodes s into canonical reachability EWAH form: starting with one zero
// RLW, consuming 64-bit words through the last nonzero word (or one zero word
// when s is empty) with a whole-word bit length.
func (s *WordSet) ToEWAH() (*ewah.Bitmap, error) {
	var words []uint64
	if s != nil {
		words = s.words
	}
	lastNonZero := len(words) - 1
	for lastNonZero >= 0 && words[lastNonZero] == 0 {
		lastNonZero--
	}
	b := ewah.New()
	if lastNonZero < 0 {
		b.AddWord(0)
		return b, nil
	}
	trimmed := words[:lastNonZero+1]
	bitLen := uint64(len(trimmed)) * ewah.BitsInWord
	if bitLen > math.MaxUint32 {
		return nil, &WritingRefusedError{
			Field:  "BitSize",
			Value:  bitLen,
			Max:    math.MaxUint32,
			Reason: "canonical reachability EWAH bit length overflows uint32",
		}
	}
	var runningZeros uint64
	for _, w := range trimmed {
		if w == 0 {
			runningZeros++
			continue
		}
		if runningZeros > 0 {
			b.AddEmptyWords(false, runningZeros)
			runningZeros = 0
		}
		b.AddWord(w)
	}
	return b, nil
}

// XOREWAH computes the canonical reachability EWAH symmetric difference of a
// and b, retaining max(a.BitSize(), b.BitSize()) including any resulting
// trailing zero words.
func XOREWAH(a, b *ewah.Bitmap) *ewah.Bitmap {
	return ewah.XOR(a, b)
}

// ORWordIterator streams the bitwise OR of uncompressed 64-bit words across
// zero or more [ewah.Bitmap] layers.
type ORWordIterator struct {
	iters []*ewah.WordIterator
}

// NewORWordIterator creates an [ORWordIterator] over bitmaps.
func NewORWordIterator(bitmaps ...*ewah.Bitmap) *ORWordIterator {
	iters := make([]*ewah.WordIterator, 0, len(bitmaps))
	for _, bm := range bitmaps {
		if bm != nil && bm.BitSize() > 0 {
			iters = append(iters, bm.NewWordIterator())
		}
	}
	return &ORWordIterator{iters: iters}
}

// Next returns the bitwise OR of the next uncompressed 64-bit word across all
// remaining iterators, or (0, false) when every iterator is exhausted.
func (it *ORWordIterator) Next() (uint64, bool) {
	if it == nil || len(it.iters) == 0 {
		return 0, false
	}
	var acc uint64
	anyActive := false
	dst := 0
	for _, sub := range it.iters {
		w, ok := sub.Next()
		if ok {
			acc |= w
			anyActive = true
			it.iters[dst] = sub
			dst++
		}
	}
	it.iters = it.iters[:dst]
	return acc, anyActive
}
