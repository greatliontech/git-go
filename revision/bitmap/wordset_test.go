package bitmap_test

import (
	"slices"
	"testing"

	"github.com/greatliontech/git-go/lib/ewah"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestWordSetCanonicalEWAHAndOperations(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-write-ewah",
		"REQ-bitmap-write-ewah-runs",
		"REQ-bitmap-write-ewah-literals",
	)

	// Nil receiver safety.
	var nilSet *bitmap.WordSet
	if !nilSet.IsEmpty() || nilSet.PopCount() != 0 || nilSet.Get(0) || nilSet.Clone() != nil || nilSet.Words() != nil {
		t.Fatal("nil WordSet did not behave as empty")
	}
	nilSet.Unset(5)
	nilSet.Reset()

	// Empty WordSet -> canonical ToEWAH has 1 zero word (BitSize == 64, RLWIndex == 0).
	empty := bitmap.NewWordSet(0)
	emptyBM, err := empty.ToEWAH()
	if err != nil {
		t.Fatalf("empty.ToEWAH: %v", err)
	}
	if emptyBM.BitSize() != 64 {
		t.Fatalf("empty ToEWAH BitSize = %d, want 64", emptyBM.BitSize())
	}
	if emptyBM.WordCount() != 1 || emptyBM.RLWIndex() != 0 {
		t.Fatalf("empty ToEWAH words=%d rlw=%d, want 1 and 0", emptyBM.WordCount(), emptyBM.RLWIndex())
	}

	// Trailing zero words are trimmed on full ToEWAH, whereas XOREWAH retains max(a.BitSize, b.BitSize).
	wsA := bitmap.NewWordSet(256)
	wsA.Set(3)
	wsA.Set(200)
	wsA.Unset(200) // leaves trailing zero words in wsA
	bmA, err := wsA.ToEWAH()
	if err != nil {
		t.Fatal(err)
	}
	if bmA.BitSize() != 64 {
		t.Fatalf("trimmed ToEWAH BitSize = %d, want 64", bmA.BitSize())
	}

	wsB := bitmap.NewWordSet(256)
	wsB.Set(3)
	wsB.Set(195) // word index 3 -> BitSize 256
	bmB, err := wsB.ToEWAH()
	if err != nil {
		t.Fatal(err)
	}
	if bmB.BitSize() != 256 {
		t.Fatalf("bmB BitSize = %d, want 256", bmB.BitSize())
	}

	// XOR of two equal 256-bit bitmaps retains BitSize 256 with trailing zero words!
	xorSame := bitmap.XOREWAH(bmB, bmB)
	if xorSame.BitSize() != 256 {
		t.Fatalf("XOREWAH(bmB, bmB) BitSize = %d, want 256", xorSame.BitSize())
	}
	xorDiff := bitmap.XOREWAH(bmA, bmB)
	if xorDiff.BitSize() != 256 {
		t.Fatalf("XOREWAH(bmA, bmB) BitSize = %d, want 256", xorDiff.BitSize())
	}
	reconstructed := bitmap.XOREWAH(xorDiff, bmA)
	if !wsB.EqualsEWAH(reconstructed) {
		t.Fatal("XOREWAH(XOREWAH(bmA, bmB), bmA) did not reconstruct wsB")
	}

	// All-ones run + literal run + zero run round-trip.
	wsAllOnes := bitmap.NewWordSet(256)
	for bit := uint32(64); bit < 192; bit++ {
		wsAllOnes.Set(bit)
	}
	wsAllOnes.Set(200)
	bmRuns, err := wsAllOnes.ToEWAH()
	if err != nil {
		t.Fatal(err)
	}
	expanded := bitmap.FromEWAH(bmRuns)
	if !expanded.Equals(wsAllOnes) {
		t.Fatal("FromEWAH(ToEWAH) mismatch on mixed zero/all-one/literal words")
	}

	// Early-stopping ForEachSetBit.
	var visited []uint32
	stopped := wsAllOnes.ForEachSetBit(func(pos uint32) bool {
		visited = append(visited, pos)
		return len(visited) < 3
	})
	if stopped || !slices.Equal(visited, []uint32{64, 65, 66}) {
		t.Fatalf("ForEachSetBit early stop: ok=%v visited=%v", stopped, visited)
	}
}

func TestWordSetAndORWordIteratorProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-write-ewah",
		"REQ-bitmap-midx-layer-order",
	)

	rapid.Check(t, func(rt *rapid.T) {
		aBits := rapid.SliceOfDistinct(rapid.Uint32Range(0, 512), func(v uint32) uint32 { return v }).Draw(rt, "aBits")
		bBits := rapid.SliceOfDistinct(rapid.Uint32Range(0, 512), func(v uint32) uint32 { return v }).Draw(rt, "bBits")

		a := bitmap.NewWordSet(64)
		b := bitmap.NewWordSet(64)
		mapA := make(map[uint32]bool, len(aBits))
		mapB := make(map[uint32]bool, len(bBits))

		for _, pos := range aBits {
			a.Set(pos)
			mapA[pos] = true
		}
		for _, pos := range bBits {
			b.Set(pos)
			mapB[pos] = true
		}

		if a.PopCount() != len(mapA) {
			rt.Fatalf("PopCount = %d, want %d", a.PopCount(), len(mapA))
		}

		bmA, err := a.ToEWAH()
		if err != nil {
			rt.Fatal(err)
		}
		bmB, err := b.ToEWAH()
		if err != nil {
			rt.Fatal(err)
		}
		if bmA.BitSize()%64 != 0 {
			rt.Fatalf("BitSize %d not whole-word multiple", bmA.BitSize())
		}
		if !a.EqualsEWAH(bmA) || !bitmap.FromEWAH(bmA).Equals(a) {
			rt.Fatal("ToEWAH / FromEWAH mismatch")
		}

		// Union via Or, OrEWAH, and ORWordIterator must all match mapA ∪ mapB.
		orWS := a.Clone()
		orWS.Or(b)

		orEWAHWS := a.Clone()
		orEWAHWS.OrEWAH(bmB)
		if !orWS.Equals(orEWAHWS) {
			rt.Fatal("Or vs OrEWAH mismatch")
		}

		it := bitmap.NewORWordIterator(bmA, bmB)
		iterWS := bitmap.NewWordSet(512)
		for wIdx := uint32(0); ; wIdx++ {
			w, ok := it.Next()
			if !ok {
				break
			}
			for bit := uint32(0); bit < 64; bit++ {
				if (w & (uint64(1) << bit)) != 0 {
					iterWS.Set(wIdx*64 + bit)
				}
			}
		}
		if !iterWS.Equals(orWS) {
			rt.Fatal("ORWordIterator union mismatch")
		}

		// Difference AndNot vs AndNotEWAH.
		diff1 := a.Clone()
		diff1.AndNot(b)
		diff2 := a.Clone()
		diff2.AndNotEWAH(bmB)
		if !diff1.Equals(diff2) {
			rt.Fatal("AndNot vs AndNotEWAH mismatch")
		}
		for pos := uint32(0); pos <= 512; pos++ {
			want := mapA[pos] && !mapB[pos]
			if diff1.Get(pos) != want {
				rt.Fatalf("diff Get(%d) = %v, want %v", pos, diff1.Get(pos), want)
			}
		}

		// Subset & Intersection.
		inter := a.Clone()
		inter.And(b)
		if !inter.IsSubsetOf(a) || !inter.IsSubsetOf(b) {
			rt.Fatal("intersection must be subset of both operands")
		}
		if bitmap.IsEWAHSubset(bmA, orWS) != true {
			rt.Fatal("bmA must be subset of a|b")
		}
		if a.IsSubsetOf(b) != bitmap.IsEWAHSubset(bmA, b) {
			rt.Fatal("IsSubsetOf disagreed with IsEWAHSubset")
		}

		// Encode/decode round-trip of canonical EWAH.
		decoded, consumed, err := ewah.Decode(bmA.Encode())
		if err != nil || consumed != len(bmA.Encode()) {
			rt.Fatalf("ewah.Decode: consumed=%d err=%v", consumed, err)
		}
		if !a.EqualsEWAH(decoded) {
			rt.Fatal("decoded EWAH set mismatch")
		}
	})
}
