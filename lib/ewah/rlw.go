package ewah

const (
	// BitsInWord is the number of bits per EWAH word (64 bits).
	BitsInWord = 64

	// RLWRunningBits is the bit width of the running-word count K in an RLW
	// (bits 1..32).
	RLWRunningBits = 32

	// RLWLiteralBits is the bit width of the literal-word count L in an RLW
	// (bits 33..63).
	RLWLiteralBits = 64 - 1 - RLWRunningBits

	// MaxRunningCount is the maximum number of repeated 64-bit words K a single
	// RLW can encode ((1 << 32) - 1).
	MaxRunningCount = (uint64(1) << RLWRunningBits) - 1

	// MaxLiteralCount is the maximum number of literal 64-bit words L a single
	// RLW can encode ((1 << 31) - 1).
	MaxLiteralCount = (uint64(1) << RLWLiteralBits) - 1

	runLenShift  = 1
	litShift     = 1 + RLWRunningBits
	runLenMask   = MaxRunningCount << runLenShift
	litCountMask = MaxLiteralCount << litShift
)

func packRLW(runBit bool, runLen, litCount uint64) uint64 {
	var w uint64
	if runBit {
		w = 1
	}
	w |= (runLen & MaxRunningCount) << runLenShift
	w |= (litCount & MaxLiteralCount) << litShift
	return w
}

// RLWGetRunBit returns the repeated bit (bit 0) of an RLW word.
func RLWGetRunBit(word uint64) bool {
	return (word & 1) != 0
}

// RLWSetRunBit returns word with its repeated bit (bit 0) set to b.
func RLWSetRunBit(word uint64, b bool) uint64 {
	if b {
		return word | 1
	}
	return word &^ 1
}

// RLWGetRunningLen returns the count K of repeated 64-bit words in bits 1..32
// of an RLW word.
func RLWGetRunningLen(word uint64) uint64 {
	return (word >> runLenShift) & MaxRunningCount
}

// RLWSetRunningLen returns word with its running-word count K (bits 1..32) set
// to length.
func RLWSetRunningLen(word, length uint64) uint64 {
	return (word &^ runLenMask) | ((length & MaxRunningCount) << runLenShift)
}

// RLWGetLiteralWords returns the literal-word count L in bits 33..63 of an RLW
// word.
func RLWGetLiteralWords(word uint64) uint64 {
	return word >> litShift
}

// RLWSetLiteralWords returns word with its literal-word count L (bits 33..63)
// set to count.
func RLWSetLiteralWords(word, count uint64) uint64 {
	return (word &^ litCountMask) | ((count & MaxLiteralCount) << litShift)
}

// RLWSize returns RLWGetRunningLen(word) + RLWGetLiteralWords(word).
func RLWSize(word uint64) uint64 {
	return RLWGetRunningLen(word) + RLWGetLiteralWords(word)
}
