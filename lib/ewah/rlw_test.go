package ewah

import (
	"testing"

	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestRLWBitOperations(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-bitmap-ewah-rlw")

	var w uint64
	if RLWGetRunBit(w) || RLWGetRunningLen(w) != 0 || RLWGetLiteralWords(w) != 0 || RLWSize(w) != 0 {
		t.Fatalf("zero RLW should have all-zero fields: %#x", w)
	}

	w = RLWSetRunBit(w, true)
	w = RLWSetRunningLen(w, 42)
	w = RLWSetLiteralWords(w, 7)

	if !RLWGetRunBit(w) {
		t.Fatal("expected run bit to be true")
	}
	if got := RLWGetRunningLen(w); got != 42 {
		t.Fatalf("RLWGetRunningLen = %d, want 42", got)
	}
	if got := RLWGetLiteralWords(w); got != 7 {
		t.Fatalf("RLWGetLiteralWords = %d, want 7", got)
	}
	if got := RLWSize(w); got != 49 {
		t.Fatalf("RLWSize = %d, want 49", got)
	}

	w = RLWSetRunBit(w, false)
	w = RLWSetRunningLen(w, MaxRunningCount)
	w = RLWSetLiteralWords(w, MaxLiteralCount)
	if RLWGetRunBit(w) {
		t.Fatal("expected run bit to be false")
	}
	if got := RLWGetRunningLen(w); got != MaxRunningCount {
		t.Fatalf("RLWGetRunningLen = %d, want %d", got, MaxRunningCount)
	}
	if got := RLWGetLiteralWords(w); got != MaxLiteralCount {
		t.Fatalf("RLWGetLiteralWords = %d, want %d", got, MaxLiteralCount)
	}
}

func TestPropertyRLWFieldOrthogonality(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		initWord := rapid.Uint64().Draw(rt, "init")
		runBit := rapid.Bool().Draw(rt, "runBit")
		runLen := rapid.Uint64Range(0, MaxRunningCount).Draw(rt, "runLen")
		litWords := rapid.Uint64Range(0, MaxLiteralCount).Draw(rt, "litWords")

		w := RLWSetRunBit(initWord, runBit)
		w = RLWSetRunningLen(w, runLen)
		w = RLWSetLiteralWords(w, litWords)

		if got := RLWGetRunBit(w); got != runBit {
			rt.Fatalf("RLWGetRunBit = %v, want %v", got, runBit)
		}
		if got := RLWGetRunningLen(w); got != runLen {
			rt.Fatalf("RLWGetRunningLen = %d, want %d", got, runLen)
		}
		if got := RLWGetLiteralWords(w); got != litWords {
			rt.Fatalf("RLWGetLiteralWords = %d, want %d", got, litWords)
		}
		if got := RLWSize(w); got != runLen+litWords {
			rt.Fatalf("RLWSize = %d, want %d", got, runLen+litWords)
		}
	})
}
