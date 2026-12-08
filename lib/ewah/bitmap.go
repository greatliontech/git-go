package ewah

import (
	"fmt"
	"math"
	"math/bits"
	"slices"
)

// Bitmap is a 64-bit word-aligned EWAH compressed bitmap.
type Bitmap struct {
	words   []uint64
	bitSize uint32
	rlwIdx  uint32
	// exactWords tracks whether words encodes exactly wordsForBits(bitSize)
	// logical words with all padding bits >= bitSize cleared to zero.
	exactWords bool
}

// New allocates a new empty EWAH compressed bitmap with a single zero RLW at
// index 0.
func New() *Bitmap {
	return &Bitmap{
		words:      []uint64{0},
		bitSize:    0,
		rlwIdx:     0,
		exactWords: true,
	}
}

// FromPositions constructs a compressed EWAH bitmap with the given sorted (or
// unsorted) bit positions set. Duplicate positions are deduplicated. Returns
// *CorruptError if any position exceeds MaxUint32 - 1.
func FromPositions(positions ...uint64) (*Bitmap, error) {
	b := New()
	if len(positions) == 0 {
		return b, nil
	}
	sorted := slices.Clone(positions)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	for _, pos := range sorted {
		if err := b.Set(pos); err != nil {
			return nil, err
		}
	}
	return b, nil
}

// FromWords compresses an uncompressed 64-bit word slice into an EWAH bitmap.
// When bitSize is 0 and len(words) > 0, BitSize defaults to len(words)*64.
func FromWords(words []uint64, bitSize uint32) *Bitmap {
	b := New()
	if len(words) == 0 {
		b.SetBitSize(bitSize)
		return b
	}
	i := 0
	for i < len(words) {
		w := words[i]
		if w == 0 || w == ^uint64(0) {
			j := i + 1
			for j < len(words) && words[j] == w {
				j++
			}
			b.AddEmptyWords(w != 0, uint64(j-i))
			i = j
			continue
		}
		b.AddWord(w)
		i++
	}
	if bitSize != 0 {
		b.SetBitSize(bitSize)
	}
	return b
}

// Clear resets b to an empty EWAH bitmap with a single zero RLW at index 0.
func (b *Bitmap) Clear() {
	if b == nil {
		return
	}
	b.words = append(b.words[:0], 0)
	b.bitSize = 0
	b.rlwIdx = 0
	b.exactWords = true
}

// Clone returns an independent deep copy of b.
func (b *Bitmap) Clone() *Bitmap {
	if b == nil {
		return nil
	}
	b.ensureInitialized()
	return &Bitmap{
		words:      slices.Clone(b.words),
		bitSize:    b.bitSize,
		rlwIdx:     b.rlwIdx,
		exactWords: b.exactWords,
	}
}

func (b *Bitmap) ensureInitialized() {
	if len(b.words) == 0 {
		b.words = []uint64{0}
		b.rlwIdx = 0
		b.exactWords = b.bitSize == 0
	}
}

// BitSize returns the declared uncompressed bit length of the bitmap.
func (b *Bitmap) BitSize() uint32 {
	if b == nil {
		return 0
	}
	return b.bitSize
}

// normalizeToBitSize rebuilds b.words so that exactly wordsForBits(target)
// uncompressed words are encoded and all bits at or beyond min(b.bitSize, target)
// are zero.
func (b *Bitmap) normalizeToBitSize(target uint32) {
	if target == 0 {
		b.words = append(b.words[:0], 0)
		b.bitSize = 0
		b.rlwIdx = 0
		b.exactWords = true
		return
	}
	view := &Bitmap{
		words:   b.words,
		bitSize: min(b.bitSize, target),
	}
	rebuilt := New()
	var emittedWords uint64
	c := newCompressedSpanCursor(view)
	for c.hasSpan {
		rebuilt.appendWordSpan(c.curWord, c.curCount)
		emittedWords += c.curCount
		c.consume(c.curCount)
	}
	reqWords := wordsForBits(uint64(target))
	if reqWords > emittedWords {
		rebuilt.appendRun(false, reqWords-emittedWords)
	}
	b.words = rebuilt.words
	b.rlwIdx = rebuilt.rlwIdx
	b.bitSize = target
	b.exactWords = true
}

// SetBitSize sets the declared uncompressed bit length of the bitmap, padding
// with zero words when growing and truncating/clearing bits at or beyond
// bitSize when shrinking.
func (b *Bitmap) SetBitSize(bitSize uint32) {
	if b == nil {
		return
	}
	b.ensureInitialized()
	if !b.exactWords || bitSize < b.bitSize {
		b.normalizeToBitSize(bitSize)
		return
	}
	reqWords := wordsForBits(uint64(bitSize))
	if curWords := wordsForBits(uint64(b.bitSize)); reqWords > curWords {
		b.appendRun(false, reqWords-curWords)
	}
	b.bitSize = bitSize
}

// WordCount returns the number of 64-bit words in the compressed buffer.
func (b *Bitmap) WordCount() int {
	if b == nil {
		return 0
	}
	b.ensureInitialized()
	return len(b.words)
}

// Words returns a defensive copy of the compressed 64-bit words buffer.
func (b *Bitmap) Words() []uint64 {
	if b == nil {
		return nil
	}
	b.ensureInitialized()
	return slices.Clone(b.words)
}

// RLWIndex returns the zero-based index of the final run-length word within the
// compressed word array.
func (b *Bitmap) RLWIndex() uint32 {
	if b == nil {
		return 0
	}
	b.ensureInitialized()
	return b.rlwIdx
}

func wordsForBits(bitCount uint64) uint64 {
	return (bitCount + BitsInWord - 1) / BitsInWord
}

func (b *Bitmap) appendRLW(rlw uint64) {
	b.words = append(b.words, rlw)
	b.rlwIdx = uint32(len(b.words) - 1)
}

// appendRun encodes count repeated all-zero (bit=false) or all-one (bit=true)
// 64-bit words without changing b.bitSize, returning the number of new RLWs
// appended.
func (b *Bitmap) appendRun(bit bool, count uint64) int {
	b.ensureInitialized()
	if count == 0 {
		return 0
	}

	addedRLWs := 0
	active := b.words[b.rlwIdx]
	litCount := RLWGetLiteralWords(active)
	runLen := RLWGetRunningLen(active)

	// Reuse the active RLW when it has no literal words yet and either is empty
	// or already tracks the same repeated bit with remaining capacity.
	if litCount == 0 && (runLen == 0 || RLWGetRunBit(active) == bit) {
		room := MaxRunningCount - runLen
		if room > 0 {
			take := min(count, room)
			b.words[b.rlwIdx] = packRLW(bit, runLen+take, 0)
			count -= take
		}
	}

	for count > 0 {
		chunk := min(count, MaxRunningCount)
		b.appendRLW(packRLW(bit, chunk, 0))
		addedRLWs++
		count -= chunk
	}
	return addedRLWs
}

// appendLiteral appends one literal 64-bit word without changing b.bitSize,
// returning the number of words added to b.words (1, or 2 when a fresh RLW is
// needed).
func (b *Bitmap) appendLiteral(word uint64) int {
	b.ensureInitialized()
	active := b.words[b.rlwIdx]
	litCount := RLWGetLiteralWords(active)
	if litCount >= MaxLiteralCount {
		b.appendRLW(packRLW(false, 0, 1))
		b.words = append(b.words, word)
		return 2
	}
	b.words[b.rlwIdx] = RLWSetLiteralWords(active, litCount+1)
	b.words = append(b.words, word)
	return 1
}

// appendWordSpan encodes count repetitions of word without modifying b.bitSize.
func (b *Bitmap) appendWordSpan(word, count uint64) {
	if count == 0 {
		return
	}
	switch word {
	case 0:
		b.appendRun(false, count)
	case ^uint64(0):
		b.appendRun(true, count)
	default:
		for range count {
			b.appendLiteral(word)
		}
	}
}

// AddEmptyWords appends count repeated all-zero (bit=false) or all-one
// (bit=true) 64-bit words to b and advances BitSize by count*64.
func (b *Bitmap) AddEmptyWords(bit bool, count uint64) int {
	if b == nil || count == 0 {
		return 0
	}
	b.ensureInitialized()
	if b.bitSize%BitsInWord != 0 || count > (math.MaxUint32-uint64(b.bitSize))/BitsInWord {
		b.exactWords = false
	}
	b.bitSize += uint32(count * BitsInWord)
	return b.appendRun(bit, count)
}

// AddWord appends a single 64-bit word to b, compressing all-zero and all-one
// words into the active RLW run and advancing BitSize by 64.
func (b *Bitmap) AddWord(word uint64) int {
	if b == nil {
		return 0
	}
	b.ensureInitialized()
	if b.bitSize%BitsInWord != 0 || uint64(b.bitSize)+BitsInWord > math.MaxUint32 {
		b.exactWords = false
	}
	b.bitSize += BitsInWord
	switch word {
	case 0:
		return b.appendRun(false, 1)
	case ^uint64(0):
		return b.appendRun(true, 1)
	default:
		return b.appendLiteral(word)
	}
}

// Set sets the bit at zero-based position pos incrementally. Bits must be set
// in non-decreasing order (`pos >= uint64(b.BitSize())`, or the final bit
// `pos+1 == uint64(b.BitSize())`). Returns *CorruptError if b is nil, pos
// decreases below previously set bits, or pos overflows uint32 BitSize.
func (b *Bitmap) Set(pos uint64) error {
	if b == nil {
		return &CorruptError{
			Offset: 0,
			Reason: "cannot set bit on nil EWAH bitmap",
		}
	}
	b.ensureInitialized()
	if pos >= math.MaxUint32 {
		return &CorruptError{
			Offset: 0,
			Reason: fmt.Sprintf("bit position %d exceeds uint32 EWAH bit-size range", pos),
		}
	}
	curBits := uint64(b.bitSize)
	if pos < curBits && pos+1 != curBits {
		return &CorruptError{
			Offset: 0,
			Reason: fmt.Sprintf("bit position %d is less than current bit size %d (EWAH requires non-decreasing bit order)", pos, b.bitSize),
		}
	}
	if !b.exactWords {
		b.normalizeToBitSize(b.bitSize)
	}

	curWords := wordsForBits(curBits)
	targetWords := wordsForBits(pos + 1)
	b.bitSize = uint32(pos + 1)
	bitMask := uint64(1) << (pos % BitsInWord)

	if targetWords > curWords {
		if gap := targetWords - curWords - 1; gap > 0 {
			b.appendRun(false, gap)
		}
		b.appendLiteral(bitMask)
		return nil
	}

	// Updating the already-allocated final word (same 64-bit word as curBits-1).
	active := b.words[b.rlwIdx]
	litCount := RLWGetLiteralWords(active)
	if litCount == 0 {
		// Because b is normalized, a run at the final word is either a 0-run
		// or a full 64-bit 1-run (curBits%64 == 0, pos == curBits-1).
		if RLWGetRunBit(active) {
			return nil
		}
		if runLen := RLWGetRunningLen(active); runLen > 0 {
			b.words[b.rlwIdx] = RLWSetRunningLen(active, runLen-1)
		}
		b.appendLiteral(bitMask)
		return nil
	}

	lastIdx := len(b.words) - 1
	updated := b.words[lastIdx] | bitMask
	if updated == ^uint64(0) {
		b.words = b.words[:lastIdx]
		b.words[b.rlwIdx] = RLWSetLiteralWords(active, litCount-1)
		b.appendRun(true, 1)
		return nil
	}
	b.words[lastIdx] = updated
	return nil
}

// EachBit invokes fn for every set bit position in ascending order, taking bits
// low-to-high within each 64-bit word and treating positions at or beyond the
// declared [Bitmap.BitSize] as padding rather than set elements. If fn returns
// false, iteration stops early and EachBit returns false.
func (b *Bitmap) EachBit(fn func(pos uint64) bool) bool {
	if b == nil || len(b.words) == 0 || b.bitSize == 0 {
		return true
	}
	limit := uint64(b.bitSize)
	var pos uint64
	idx := 0
	for idx < len(b.words) && pos < limit {
		rlw := b.words[idx]
		runBit := RLWGetRunBit(rlw)
		runLen := RLWGetRunningLen(rlw)
		litCount := RLWGetLiteralWords(rlw)
		idx++

		runBits := runLen * BitsInWord
		if runBit {
			endPos := min(pos+runBits, limit)
			for p := pos; p < endPos; p++ {
				if !fn(p) {
					return false
				}
			}
		}
		pos += runBits
		if pos >= limit {
			break
		}

		for range litCount {
			if idx >= len(b.words) {
				break
			}
			w := b.words[idx]
			idx++
			if pos >= limit {
				pos += BitsInWord
				continue
			}
			if rem := limit - pos; rem < BitsInWord {
				w &= (uint64(1) << rem) - 1
			}
			for w != 0 {
				tz := uint64(bits.TrailingZeros64(w))
				if !fn(pos + tz) {
					return false
				}
				w &= w - 1
			}
			pos += BitsInWord
		}
	}
	return true
}

// Positions returns all set bit positions in ascending order.
func (b *Bitmap) Positions() []uint64 {
	var out []uint64
	b.EachBit(func(pos uint64) bool {
		out = append(out, pos)
		return true
	})
	return out
}

// Get reports whether the bit at pos is set and within [Bitmap.BitSize].
func (b *Bitmap) Get(pos uint64) bool {
	if b == nil || len(b.words) == 0 || pos >= uint64(b.bitSize) {
		return false
	}
	targetWord := pos / BitsInWord
	targetBit := pos % BitsInWord
	var curWord uint64
	idx := 0
	for idx < len(b.words) {
		rlw := b.words[idx]
		runBit := RLWGetRunBit(rlw)
		runLen := RLWGetRunningLen(rlw)
		litCount := RLWGetLiteralWords(rlw)
		idx++

		if targetWord < curWord+runLen {
			return runBit
		}
		curWord += runLen

		if targetWord < curWord+litCount {
			litIdx := idx + int(targetWord-curWord)
			if litIdx >= len(b.words) {
				return false
			}
			return (b.words[litIdx] & (uint64(1) << targetBit)) != 0
		}
		curWord += litCount
		idx += int(litCount)
	}
	return false
}

// Popcount returns the number of set bits within BitSize in O(compressed words).
func (b *Bitmap) Popcount() int {
	if b == nil || len(b.words) == 0 || b.bitSize == 0 {
		return 0
	}
	limit := uint64(b.bitSize)
	var (
		count  int
		curBit uint64
		idx    int
	)
	for idx < len(b.words) && curBit < limit {
		rlw := b.words[idx]
		runBit := RLWGetRunBit(rlw)
		runLen := RLWGetRunningLen(rlw)
		litCount := RLWGetLiteralWords(rlw)
		idx++

		runBits := runLen * BitsInWord
		if runBit {
			runEnd := min(curBit+runBits, limit)
			count += int(runEnd - curBit)
		}
		curBit += runBits
		if curBit >= limit {
			break
		}

		for range litCount {
			if idx >= len(b.words) {
				break
			}
			w := b.words[idx]
			idx++
			if curBit < limit {
				if rem := limit - curBit; rem < BitsInWord {
					w &= (uint64(1) << rem) - 1
				}
				count += bits.OnesCount64(w)
				curBit += BitsInWord
			}
		}
	}
	return count
}

type compressedSpanCursor struct {
	words       []uint64
	bitSize     uint64
	emittedBits uint64
	pointer     int
	remRun      uint64
	remLit      uint64
	runBit      bool
	curWord     uint64
	curCount    uint64
	hasSpan     bool
}

func newCompressedSpanCursor(b *Bitmap) compressedSpanCursor {
	if b == nil || len(b.words) == 0 || b.bitSize == 0 {
		return compressedSpanCursor{}
	}
	c := compressedSpanCursor{
		words:   b.words,
		bitSize: uint64(b.bitSize),
	}
	c.loadRLW()
	c.step()
	return c
}

func (c *compressedSpanCursor) loadRLW() {
	for c.pointer < len(c.words) {
		rlw := c.words[c.pointer]
		c.pointer++
		c.remRun = RLWGetRunningLen(rlw)
		c.remLit = RLWGetLiteralWords(rlw)
		c.runBit = RLWGetRunBit(rlw)
		if c.remRun > 0 || c.remLit > 0 {
			return
		}
	}
}

func (c *compressedSpanCursor) step() {
	for {
		if c.emittedBits >= c.bitSize {
			c.hasSpan = false
			c.curWord = 0
			c.curCount = 0
			return
		}
		if c.remRun == 0 && c.remLit == 0 {
			if c.pointer >= len(c.words) {
				c.hasSpan = false
				c.curWord = 0
				c.curCount = 0
				return
			}
			c.loadRLW()
			if c.remRun == 0 && c.remLit == 0 {
				c.hasSpan = false
				c.curWord = 0
				c.curCount = 0
				return
			}
		}

		remBits := c.bitSize - c.emittedBits
		if c.remRun > 0 {
			if !c.runBit {
				maxWords := wordsForBits(remBits)
				n := min(c.remRun, maxWords)
				c.remRun -= n
				c.emittedBits += n * BitsInWord
				c.curWord = 0
				c.curCount = n
				c.hasSpan = true
				return
			}
			fullWords := remBits / BitsInWord
			if fullWords > 0 {
				n := min(c.remRun, fullWords)
				c.remRun -= n
				c.emittedBits += n * BitsInWord
				c.curWord = ^uint64(0)
				c.curCount = n
				c.hasSpan = true
				return
			}
			// Partial final word inside a 1-run: remBits in [1, 63].
			c.remRun--
			c.emittedBits += BitsInWord
			c.curWord = (uint64(1) << remBits) - 1
			c.curCount = 1
			c.hasSpan = true
			return
		}

		// Literal word.
		if c.pointer >= len(c.words) {
			c.remLit = 0
			continue
		}
		w := c.words[c.pointer]
		c.pointer++
		c.remLit--
		if remBits < BitsInWord {
			w &= (uint64(1) << remBits) - 1
		}
		c.emittedBits += BitsInWord
		c.curWord = w
		c.curCount = 1
		c.hasSpan = true
		return
	}
}

func (c *compressedSpanCursor) consume(n uint64) {
	if n >= c.curCount {
		c.step()
		return
	}
	c.curCount -= n
}

// Equal reports whether b and other have the exact same set of active bit
// positions within their respective BitSize bounds in O(compressed words).
func (b *Bitmap) Equal(other *Bitmap) bool {
	if b == other {
		return true
	}
	cA := newCompressedSpanCursor(b)
	cB := newCompressedSpanCursor(other)
	for cA.hasSpan || cB.hasSpan {
		if cA.hasSpan && cB.hasSpan {
			if cA.curWord != cB.curWord {
				return false
			}
			n := min(cA.curCount, cB.curCount)
			cA.consume(n)
			cB.consume(n)
			continue
		}
		if cA.hasSpan {
			if cA.curWord != 0 {
				return false
			}
			cA.consume(cA.curCount)
			continue
		}
		if cB.curWord != 0 {
			return false
		}
		cB.consume(cB.curCount)
	}
	return true
}

// WordIterator streams uncompressed 64-bit words from a [Bitmap], masking any
// bits at or beyond [Bitmap.BitSize] to zero.
type WordIterator struct {
	cursor compressedSpanCursor
}

// NewWordIterator returns a streaming uncompressed word iterator over b.
func (b *Bitmap) NewWordIterator() *WordIterator {
	return &WordIterator{
		cursor: newCompressedSpanCursor(b),
	}
}

// Next yields the next uncompressed 64-bit word and true, or (0, false) when
// all words in the bitmap have been yielded.
func (it *WordIterator) Next() (uint64, bool) {
	if it == nil || !it.cursor.hasSpan {
		return 0, false
	}
	w := it.cursor.curWord
	it.cursor.consume(1)
	return w, true
}

// XOR computes the compressed EWAH symmetric difference of a and b in
// O(compressed words) without full decompression. Bits beyond each input's
// declared [Bitmap.BitSize] are treated as zero.
func XOR(a, b *Bitmap) *Bitmap {
	if a == nil && b == nil {
		return New()
	}
	targetBitSize := max(a.BitSize(), b.BitSize())
	wordCap := 1
	if a != nil && len(a.words) > wordCap {
		wordCap = len(a.words)
	}
	if b != nil && len(b.words) > wordCap {
		wordCap = len(b.words)
	}
	words := make([]uint64, 1, wordCap)
	out := &Bitmap{words: words, exactWords: true}
	cA := newCompressedSpanCursor(a)
	cB := newCompressedSpanCursor(b)

	var emittedWords uint64
	for cA.hasSpan || cB.hasSpan {
		switch {
		case cA.hasSpan && cB.hasSpan:
			n := min(cA.curCount, cB.curCount)
			out.appendWordSpan(cA.curWord^cB.curWord, n)
			emittedWords += n
			cA.consume(n)
			cB.consume(n)
		case cA.hasSpan:
			out.appendWordSpan(cA.curWord, cA.curCount)
			emittedWords += cA.curCount
			cA.consume(cA.curCount)
		default:
			out.appendWordSpan(cB.curWord, cB.curCount)
			emittedWords += cB.curCount
			cB.consume(cB.curCount)
		}
	}
	// cA and cB have already masked every bit >= targetBitSize to zero and
	// emitted at most wordsForBits(targetBitSize) words; pad only if shorter.
	reqWords := wordsForBits(uint64(targetBitSize))
	if reqWords > emittedWords {
		out.appendRun(false, reqWords-emittedWords)
	}
	out.bitSize = targetBitSize
	return out
}
