package ewah

import (
	"errors"
	"math"
	"slices"
	"testing"

	"pgregory.net/rapid"

	"github.com/greatliontech/stipulator/stipulate"
)

func TestBitmapSetGetPositionsAndCompression(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-ewah-rlw",
		"REQ-bitmap-ewah-bits",
		"REQ-bitmap-write-ewah-runs",
		"REQ-bitmap-write-ewah-literals",
	)

	b := New()
	if b.BitSize() != 0 || b.WordCount() != 1 || b.RLWIndex() != 0 || b.Popcount() != 0 {
		t.Fatalf("unexpected empty bitmap state: bitSize=%d words=%d rlw=%d pop=%d",
			b.BitSize(), b.WordCount(), b.RLWIndex(), b.Popcount())
	}

	// Set all 64 bits of word 0 to verify literal-to-all-ones run promotion.
	for i := uint64(0); i < 64; i++ {
		if err := b.Set(i); err != nil {
			t.Fatalf("Set(%d): %v", i, err)
		}
	}
	if b.WordCount() != 1 {
		t.Fatalf("expected 64 consecutive 1-bits to collapse into 1 RLW word, got %d words", b.WordCount())
	}
	rlw0 := b.Words()[0]
	if !RLWGetRunBit(rlw0) || RLWGetRunningLen(rlw0) != 1 || RLWGetLiteralWords(rlw0) != 0 {
		t.Fatalf("expected 1-run of length 1, got runBit=%v runLen=%d lit=%d",
			RLWGetRunBit(rlw0), RLWGetRunningLen(rlw0), RLWGetLiteralWords(rlw0))
	}

	// Set a distant bit across multiple empty words.
	if err := b.Set(300); err != nil {
		t.Fatalf("Set(300): %v", err)
	}
	// Idempotent set of the current final bit succeeds.
	if err := b.Set(300); err != nil {
		t.Fatalf("idempotent Set(300): %v", err)
	}
	// Decreasing bit position is rejected with ErrCorrupt.
	if err := b.Set(100); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Set(100) after 300 = %v, want ErrCorrupt", err)
	}
	// Overflowing uint32 bit size is rejected with ErrCorrupt.
	if err := b.Set(math.MaxUint32); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Set(MaxUint32) = %v, want ErrCorrupt", err)
	}

	if b.Popcount() != 65 {
		t.Fatalf("Popcount() = %d, want 65", b.Popcount())
	}
	for i := uint64(0); i < 64; i++ {
		if !b.Get(i) {
			t.Fatalf("expected bit %d to be set", i)
		}
	}
	if b.Get(64) || b.Get(299) || !b.Get(300) || b.Get(301) {
		t.Fatalf("unexpected Get results around gap/boundary")
	}

	// Early termination in EachBit.
	var visited []uint64
	stopped := b.EachBit(func(pos uint64) bool {
		visited = append(visited, pos)
		return len(visited) < 5
	})
	if stopped || len(visited) != 5 {
		t.Fatalf("EachBit early stop: stopped=%v visited=%v", stopped, visited)
	}

	clone := b.Clone()
	if !b.Equal(clone) || !slices.Equal(b.Words(), clone.Words()) || b.BitSize() != clone.BitSize() {
		t.Fatalf("Clone mismatch")
	}
	clone.Clear()
	if clone.Popcount() != 0 || b.Popcount() != 65 {
		t.Fatalf("Clear mutated original or failed to reset clone")
	}
}

func TestFromPositionsFromWordsAndXOR(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-xor",
		"REQ-bitmap-ewah-bits",
		"REQ-bitmap-write-ewah-runs",
		"REQ-bitmap-write-ewah-literals",
	)

	a, err := FromPositions(195, 2, 0, 64, 64, 130)
	if err != nil {
		t.Fatalf("FromPositions(a): %v", err)
	}
	b, err := FromPositions(1, 2, 65, 130, 260)
	if err != nil {
		t.Fatalf("FromPositions(b): %v", err)
	}

	x := XOR(a, b)
	want := []uint64{0, 1, 64, 65, 195, 260}
	if got := x.Positions(); !slices.Equal(got, want) {
		t.Fatalf("XOR positions = %v, want %v", got, want)
	}

	// Verify FromWords round-trips uncompressed words and trailing bitSize padding.
	words := []uint64{0, 0, 0b1011, 0, ^uint64(0), 0b11, 0, 0}
	fw := FromWords(words, 0)
	if fw.BitSize() != uint32(len(words)*64) {
		t.Fatalf("FromWords(bitSize=0).BitSize() = %d, want %d", fw.BitSize(), len(words)*64)
	}
	var unpacked []uint64
	it := fw.NewWordIterator()
	for {
		w, ok := it.Next()
		if !ok {
			break
		}
		unpacked = append(unpacked, w)
	}
	if !slices.Equal(unpacked, words) {
		t.Fatalf("FromWords unpacked = %v, want %v", unpacked, words)
	}
	if _, _, err := Decode(fw.Encode()); err != nil {
		t.Fatalf("Decode(FromWords with trailing zero words): %v", err)
	}

	// SetBitSize followed by Set in the same word must not underflow RLW running len.
	sb := New()
	sb.SetBitSize(10)
	if err := sb.Set(12); err != nil {
		t.Fatalf("Set(12) after SetBitSize(10): %v", err)
	}
	if !slices.Equal(sb.Positions(), []uint64{12}) {
		t.Fatalf("sb.Positions() = %v, want [12]", sb.Positions())
	}
	if _, _, err := Decode(sb.Encode()); err != nil {
		t.Fatalf("Decode(sb): %v", err)
	}

	// XOR with leading zero-size RLW and padding bits beyond bitSize.
	zeroRLW := &Bitmap{
		words:   []uint64{0, RLWSetRunningLen(RLWSetRunBit(0, true), 1)},
		bitSize: 5,
		rlwIdx:  1,
	}
	tenZero := FromWords(nil, 10)
	xorPadded := XOR(zeroRLW, tenZero)
	if !slices.Equal(xorPadded.Positions(), []uint64{0, 1, 2, 3, 4}) {
		t.Fatalf("XOR with padded 1-run positions = %v, want [0 1 2 3 4]", xorPadded.Positions())
	}
}

func TestRapidEWAHBitmapOperations(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-xor",
		"REQ-bitmap-ewah-rlw",
		"REQ-bitmap-ewah-bits",
	)

	rapid.Check(t, func(t *rapid.T) {
		posA := rapid.SliceOfDistinct(rapid.Uint64Range(0, 2048), func(v uint64) uint64 { return v }).Draw(t, "posA")
		posB := rapid.SliceOfDistinct(rapid.Uint64Range(0, 2048), func(v uint64) uint64 { return v }).Draw(t, "posB")

		bmA, err := FromPositions(posA...)
		if err != nil {
			t.Fatalf("FromPositions(A): %v", err)
		}
		bmB, err := FromPositions(posB...)
		if err != nil {
			t.Fatalf("FromPositions(B): %v", err)
		}

		slices.Sort(posA)
		slices.Sort(posB)
		if got := bmA.Positions(); !slices.Equal(got, posA) {
			t.Fatalf("bmA.Positions() = %v, want %v", got, posA)
		}
		if bmA.Popcount() != len(posA) {
			t.Fatalf("bmA.Popcount() = %d, want %d", bmA.Popcount(), len(posA))
		}
		for _, p := range posA {
			if !bmA.Get(p) {
				t.Fatalf("bmA.Get(%d) = false, want true", p)
			}
		}

		// XOR property: symmetric difference of sets A and B.
		bmXOR := XOR(bmA, bmB)
		setA := make(map[uint64]bool, len(posA))
		for _, p := range posA {
			setA[p] = true
		}
		setB := make(map[uint64]bool, len(posB))
		for _, p := range posB {
			setB[p] = true
		}
		var wantXOR []uint64
		for p := uint64(0); p <= 2048; p++ {
			if setA[p] != setB[p] {
				wantXOR = append(wantXOR, p)
			}
		}
		if got := bmXOR.Positions(); !slices.Equal(got, wantXOR) {
			t.Fatalf("XOR positions = %v, want %v", got, wantXOR)
		}
		if gotEq, wantEq := bmA.Equal(bmB), slices.Equal(posA, posB); gotEq != wantEq {
			t.Fatalf("bmA.Equal(bmB) = %v, want %v", gotEq, wantEq)
		}
		// Trailing empty words beyond BitSize do not change active bit equality or Popcount.
		paddedA := bmA.Clone()
		paddedA.AddEmptyWords(false, 5)
		if !bmA.Equal(paddedA) || !paddedA.Equal(bmA) || paddedA.Popcount() != len(posA) {
			t.Fatalf("paddedA equality/popcount mismatch")
		}
	})
}

func TestCompressedPopcountAndEqualOnHugeRunsAndPartialBoundaries(t *testing.T) {
	t.Parallel()

	// Million-word 1-run with partial final word (bitSize = 1_000_000*64 - 19).
	const runWords = 1_000_000
	const bitSize = runWords*64 - 19
	b1 := &Bitmap{
		words:   []uint64{RLWSetRunningLen(RLWSetRunBit(0, true), runWords)},
		bitSize: bitSize,
		rlwIdx:  0,
	}
	if got := b1.Popcount(); got != bitSize {
		t.Fatalf("b1.Popcount() = %d, want %d", got, bitSize)
	}
	// Equivalent representation split into two RLWs (500k + 500k 1-words).
	b2 := &Bitmap{
		words: []uint64{
			RLWSetRunningLen(RLWSetRunBit(0, true), runWords/2),
			RLWSetRunningLen(RLWSetRunBit(0, true), runWords/2),
		},
		bitSize: bitSize,
		rlwIdx:  1,
	}
	if !b1.Equal(b2) || !b2.Equal(b1) {
		t.Fatal("expected split 1-run bitmaps with partial boundary word to be Equal")
	}
	// Differing by 1 bit at bitSize-1 must return Equal == false!
	bShort := &Bitmap{
		words:   []uint64{RLWSetRunningLen(RLWSetRunBit(0, true), runWords)},
		bitSize: bitSize - 1,
		rlwIdx:  0,
	}
	if b1.Equal(bShort) || bShort.Equal(b1) {
		t.Fatal("expected differing partial boundary 1-runs to not be Equal")
	}

	// Compressed XOR on million-word partial-boundary 1-runs must run in O(1)
	// compressed spans and produce the exact single differing bit.
	xorSame := XOR(b1, b2)
	if xorSame.Popcount() != 0 || xorSame.BitSize() != bitSize {
		t.Fatalf("XOR(b1, b2) = (pop=%d, bitSize=%d), want (0, %d)", xorSame.Popcount(), xorSame.BitSize(), bitSize)
	}
	xorDiff := XOR(b1, bShort)
	if got := xorDiff.Positions(); !slices.Equal(got, []uint64{bitSize - 1}) {
		t.Fatalf("XOR(b1, bShort).Positions() = %v, want [%d]", got, bitSize-1)
	}
}

func TestSetAfterSetBitSizeShrinkPaddingAndWordIterator(t *testing.T) {
	t.Parallel()

	// 1. Set(curBits-1) must set bit curBits-1 when it is currently zero.
	bZero := New()
	bZero.SetBitSize(10)
	if err := bZero.Set(9); err != nil {
		t.Fatalf("Set(9) after SetBitSize(10): %v", err)
	}
	if got := bZero.Positions(); !slices.Equal(got, []uint64{9}) {
		t.Fatalf("Set(9) after SetBitSize(10) = %v, want [9]", got)
	}

	bWord0 := New()
	bWord0.AddWord(0)
	if err := bWord0.Set(63); err != nil {
		t.Fatalf("Set(63) after AddWord(0): %v", err)
	}
	if got := bWord0.Positions(); !slices.Equal(got, []uint64{63}) {
		t.Fatalf("Set(63) after AddWord(0) = %v, want [63]", got)
	}

	// 2. Shrinking a 1-run with SetBitSize then calling Set preserves low active bits.
	bOnes := New()
	bOnes.AddEmptyWords(true, 1)
	bOnes.SetBitSize(10)
	if err := bOnes.Set(12); err != nil {
		t.Fatalf("Set(12) after shrinking 1-run: %v", err)
	}
	wantOnes := []uint64{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 12}
	if got := bOnes.Positions(); !slices.Equal(got, wantOnes) {
		t.Fatalf("1-run shrink + Set(12) = %v, want %v", got, wantOnes)
	}

	// 3. FromWords with smaller bitSize truncates trailing words before Set.
	bTruncSame := FromWords([]uint64{1, 0, 0}, 10)
	if err := bTruncSame.Set(12); err != nil {
		t.Fatalf("bTruncSame.Set(12): %v", err)
	}
	if got := bTruncSame.Positions(); !slices.Equal(got, []uint64{0, 12}) {
		t.Fatalf("bTruncSame.Positions() = %v, want [0 12]", got)
	}
	bTruncNext := FromWords([]uint64{1, 0, 0}, 10)
	if err := bTruncNext.Set(70); err != nil {
		t.Fatalf("bTruncNext.Set(70): %v", err)
	}
	if got := bTruncNext.Positions(); !slices.Equal(got, []uint64{0, 70}) {
		t.Fatalf("bTruncNext.Positions() = %v, want [0 70]", got)
	}

	// 4. Shrinking clears bits >= bitSize so subsequent Set or SetBitSize never resurrects them.
	bMask := FromWords([]uint64{0xff}, 4)
	if err := bMask.Set(10); err != nil {
		t.Fatalf("bMask.Set(10): %v", err)
	}
	if got := bMask.Positions(); !slices.Equal(got, []uint64{0, 1, 2, 3, 10}) {
		t.Fatalf("bMask.Positions() = %v, want [0 1 2 3 10]", got)
	}
	bShrinkGrow := FromWords([]uint64{0xff}, 8)
	bShrinkGrow.SetBitSize(4)
	bShrinkGrow.SetBitSize(8)
	if got := bShrinkGrow.Positions(); !slices.Equal(got, []uint64{0, 1, 2, 3}) {
		t.Fatalf("bShrinkGrow.Positions() = %v, want [0 1 2 3]", got)
	}

	// 5. Set(63) on a full 64-bit 1-run stays idempotent without corrupting the run.
	bFullOnes := New()
	bFullOnes.AddEmptyWords(true, 1)
	if err := bFullOnes.Set(63); err != nil {
		t.Fatalf("bFullOnes.Set(63): %v", err)
	}
	if bFullOnes.Popcount() != 64 || bFullOnes.WordCount() != 1 {
		t.Fatalf("bFullOnes after Set(63): pop=%d words=%d, want 64, 1", bFullOnes.Popcount(), bFullOnes.WordCount())
	}

	// 6. Nil receiver safety.
	var nilBM *Bitmap
	if nilBM.AddEmptyWords(false, 2) != 0 || nilBM.AddWord(1) != 0 {
		t.Fatal("nil Bitmap AddEmptyWords/AddWord should return 0")
	}
	if err := nilBM.Set(0); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("nil Bitmap Set(0) = %v, want ErrCorrupt", err)
	}

	// 7. WordIterator stops at ceil(BitSize/64) and masks padding bits >= BitSize.
	rawPadded := &Bitmap{
		words: []uint64{
			RLWSetRunningLen(RLWSetRunBit(0, true), 1),
			RLWSetRunningLen(0, 4), // trailing zero words beyond bitSize
		},
		bitSize: 5,
		rlwIdx:  1,
	}
	var gotWords []uint64
	it := rawPadded.NewWordIterator()
	for {
		w, ok := it.Next()
		if !ok {
			break
		}
		gotWords = append(gotWords, w)
	}
	if !slices.Equal(gotWords, []uint64{0x1f}) {
		t.Fatalf("WordIterator on padded 1-run = %#x, want [0x1f]", gotWords)
	}

	// 8. MaxUint32 BitSize boundary: XOR and SetBitSize must not wrap uint32 bit counts.
	const maxBitSize = math.MaxUint32
	maxWords := (uint64(maxBitSize) + BitsInWord - 1) / BitsInWord
	bMaxA := &Bitmap{
		words:   []uint64{RLWSetRunningLen(RLWSetRunBit(0, true), maxWords)},
		bitSize: maxBitSize,
		rlwIdx:  0,
	}
	bMaxB := &Bitmap{
		words:   []uint64{RLWSetRunningLen(RLWSetRunBit(0, true), maxWords)},
		bitSize: maxBitSize - 1,
		rlwIdx:  0,
	}
	xMax := XOR(bMaxA, bMaxB)
	if xMax.BitSize() != maxBitSize {
		t.Fatalf("XOR(MaxUint32).BitSize() = %d, want %d", xMax.BitSize(), maxBitSize)
	}
	if testDecodedWordCount(xMax) != maxWords {
		t.Fatalf("XOR(MaxUint32).decodedWordCount = %d, want %d", testDecodedWordCount(xMax), maxWords)
	}
	if got := xMax.Positions(); !slices.Equal(got, []uint64{maxBitSize - 1}) {
		t.Fatalf("XOR(MaxUint32).Positions() = %v, want [%d]", got, maxBitSize-1)
	}
	bMaxA.SetBitSize(maxBitSize)
	if testDecodedWordCount(bMaxA) != maxWords || bMaxA.Popcount() != maxBitSize {
		t.Fatalf("SetBitSize(MaxUint32): decodedWords=%d pop=%d, want %d, %d", testDecodedWordCount(bMaxA), bMaxA.Popcount(), maxWords, maxBitSize)
	}

	// 9. Growing a non-normalized bitmap via SetBitSize must zero-pad [oldBitSize, newBitSize)
	// rather than resurrecting padding bits beyond oldBitSize.
	paddedWire := (&Bitmap{
		words:   []uint64{RLWSetRunningLen(RLWSetRunBit(0, true), 2)},
		bitSize: 5,
		rlwIdx:  0,
	}).Encode()
	decPadded, _, err := Decode(paddedWire)
	if err != nil {
		t.Fatalf("Decode(paddedWire): %v", err)
	}
	decPadded.SetBitSize(100)
	if got := decPadded.Positions(); !slices.Equal(got, []uint64{0, 1, 2, 3, 4}) {
		t.Fatalf("Decode(padded) + SetBitSize(100) = %v, want [0 1 2 3 4]", got)
	}

	bMixed := New()
	if err := bMixed.Set(0); err != nil {
		t.Fatalf("bMixed.Set(0): %v", err)
	}
	bMixed.AddWord(0xff)
	bMixed.SetBitSize(80)
	if got := bMixed.Positions(); !slices.Equal(got, []uint64{0, 64}) {
		t.Fatalf("Set(0)+AddWord(0xff)+SetBitSize(80) = %v, want [0 64]", got)
	}
}

func testDecodedWordCount(b *Bitmap) uint64 {
	var total uint64
	for idx := 0; idx < len(b.words); {
		rlw := b.words[idx]
		runLen := RLWGetRunningLen(rlw)
		litCount := RLWGetLiteralWords(rlw)
		total += runLen + litCount
		idx += 1 + int(litCount)
	}
	return total
}
