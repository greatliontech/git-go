package ewah

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"math/bits"

	"github.com/greatliontech/git-go/lib/opt"
)

// DefaultMaxDecodedWords bounds the maximum total uncompressed 64-bit words
// (`runLen + litWords` across all RLWs) permitted during [Decode] when
// [DecodeOptions.MaxDecodedWords] is 0 (64M words = 4G bits, matching uint32
// bit space without unbounded expansion from a malicious run count).
const DefaultMaxDecodedWords = uint64(1) << 26

// DecodeOptions configures bounds validation when decoding an EWAH bitmap from
// wire bytes.
type DecodeOptions struct {
	// MaxBits, when set (including 0 for an empty covered space), rejects any
	// set bit at position >= MaxBits (and < BitSize) as *CorruptError.
	MaxBits opt.Val[uint64]
	// MaxDecodedWords bounds total uncompressed words across all RLWs. When 0,
	// DefaultMaxDecodedWords is used.
	MaxDecodedWords uint64
}

// DefaultDecodeOptions returns [DecodeOptions] initialized with default
// decoded-word bounds ([DefaultMaxDecodedWords]) and no covered-space bit cap.
func DefaultDecodeOptions() DecodeOptions {
	return DecodeOptions{
		MaxDecodedWords: DefaultMaxDecodedWords,
	}
}

// Encode serializes b into big-endian EWAH wire format:
// 4-byte bit length, 4-byte word count W, W 8-byte words, and 4-byte RLW index.
func (b *Bitmap) Encode() []byte {
	if b == nil {
		b = New()
	}
	b.ensureInitialized()
	wordCount := len(b.words)
	out := make([]byte, 12+wordCount*8)
	binary.BigEndian.PutUint32(out[0:4], b.bitSize)
	binary.BigEndian.PutUint32(out[4:8], uint32(wordCount))
	off := 8
	for _, w := range b.words {
		binary.BigEndian.PutUint64(out[off:off+8], w)
		off += 8
	}
	binary.BigEndian.PutUint32(out[off:off+4], b.rlwIdx)
	return out
}

// WriteTo writes the encoded EWAH wire bytes of b to w (implementing
// [io.WriterTo]).
func (b *Bitmap) WriteTo(w io.Writer) (int64, error) {
	encoded := b.Encode()
	n, err := w.Write(encoded)
	return int64(n), err
}

// Decode parses a single EWAH bitmap from the beginning of data using default
// bounds, returning the decoded [Bitmap] and the number of bytes consumed.
func Decode(data []byte) (*Bitmap, int, error) {
	return DecodeBounded(data, DecodeOptions{})
}

// DecodeBounded parses and validates a single EWAH bitmap from the beginning of
// data under opts, enforcing structural framing, RLW chain integrity, final RLW
// index agreement, decoded-word sufficiency for [Bitmap.BitSize], arithmetic
// overflow checks, and covered-space bit bounds without unbounded expansion.
func DecodeBounded(data []byte, opts DecodeOptions) (*Bitmap, int, error) {
	if len(data) < 4 {
		return nil, 0, &CorruptError{
			Offset: 0,
			Reason: "truncated EWAH bitmap: EOF before bit size",
		}
	}
	bitSize := binary.BigEndian.Uint32(data[0:4])

	if len(data) < 8 {
		return nil, 0, &CorruptError{
			Offset: 4,
			Reason: "truncated EWAH bitmap: EOF before word count",
		}
	}
	wordCount := binary.BigEndian.Uint32(data[4:8])
	if wordCount == 0 {
		return nil, 0, &CorruptError{
			Offset: 4,
			Reason: "invalid EWAH word count 0 (at least one RLW is required)",
		}
	}

	wordsByteLen := uint64(wordCount) * 8
	totalByteLen := 12 + wordsByteLen
	if totalByteLen > uint64(len(data)) {
		return nil, 0, &CorruptError{
			Offset: 8,
			Reason: fmt.Sprintf("truncated EWAH bitmap data: need %d word bytes, have %d", wordsByteLen, max(0, len(data)-8)),
		}
	}

	words := make([]uint64, wordCount)
	off := 8
	for i := uint32(0); i < wordCount; i++ {
		words[i] = binary.BigEndian.Uint64(data[off : off+8])
		off += 8
	}
	rlwPos := binary.BigEndian.Uint32(data[off : off+4])
	consumed := off + 4

	if rlwPos >= wordCount {
		return nil, 0, &CorruptError{
			Offset: off,
			Reason: fmt.Sprintf("RLW index %d out of bounds for word count %d", rlwPos, wordCount),
		}
	}

	maxWords := opts.MaxDecodedWords
	if maxWords == 0 {
		maxWords = DefaultMaxDecodedWords
	}

	maxBits, checkCovered := opts.MaxBits.Get()
	limitBits := uint64(bitSize)

	var pointer uint64
	var lastRLW uint64
	var totalDecodedWords uint64
	var bitPos uint64

	for pointer < uint64(wordCount) {
		lastRLW = pointer
		rlwByteOff := 8 + int(pointer*8)
		rlw := words[pointer]
		runBit := RLWGetRunBit(rlw)
		runLen := RLWGetRunningLen(rlw)
		litWords := RLWGetLiteralWords(rlw)

		if litWords > uint64(wordCount)-1-pointer {
			return nil, 0, &CorruptError{
				Offset: rlwByteOff,
				Reason: fmt.Sprintf("RLW literal count %d at word %d exceeds remaining compressed words %d", litWords, pointer, uint64(wordCount)-1-pointer),
			}
		}

		// Guard against arithmetic overflow and unbounded expansion.
		rlwDecodedWords, carry := bits.Add64(runLen, litWords, 0)
		if carry != 0 {
			return nil, 0, &CorruptError{
				Offset: rlwByteOff,
				Reason: "arithmetic overflow in RLW decoded word count",
			}
		}
		var carry2 uint64
		totalDecodedWords, carry2 = bits.Add64(totalDecodedWords, rlwDecodedWords, 0)
		if carry2 != 0 || totalDecodedWords > maxWords {
			return nil, 0, &CorruptError{
				Offset: rlwByteOff,
				Reason: fmt.Sprintf("decoded word count %d exceeds bound %d", totalDecodedWords, maxWords),
			}
		}

		// Validate set bits in 1-run against covered space [0, maxBits) within declared BitSize.
		runBits := runLen * BitsInWord
		if runBit && bitPos < limitBits {
			runEnd := min(bitPos+runBits, limitBits)
			if checkCovered && runEnd > maxBits {
				badBit := max(bitPos, maxBits)
				return nil, 0, &CorruptError{
					Offset: rlwByteOff,
					Reason: fmt.Sprintf("set bit %d in 1-run exceeds covered space %d", badBit, maxBits),
				}
			}
		}
		bitPos += runBits

		// Validate set bits in literal words against covered space [0, maxBits) within declared BitSize.
		for k := uint64(0); k < litWords; k++ {
			litIdx := pointer + 1 + k
			w := words[litIdx]
			if bitPos < limitBits {
				masked := w
				if rem := limitBits - bitPos; rem < BitsInWord {
					masked &= (uint64(1) << rem) - 1
				}
				if checkCovered && masked != 0 {
					highestBitInWord := uint64(63 - bits.LeadingZeros64(masked))
					if bitPos+highestBitInWord >= maxBits {
						// Find the first offending bit >= maxBits.
						bad := masked
						if maxBits > bitPos {
							bad &^= (uint64(1) << (maxBits - bitPos)) - 1
						}
						offBit := bitPos + uint64(bits.TrailingZeros64(bad))
						return nil, 0, &CorruptError{
							Offset: 8 + int(litIdx*8),
							Reason: fmt.Sprintf("set bit %d in literal word exceeds covered space %d", offBit, maxBits),
						}
					}
				}
			}
			bitPos += BitsInWord
		}

		pointer += 1 + litWords
	}

	if uint64(rlwPos) != lastRLW {
		return nil, 0, &CorruptError{
			Offset: off,
			Reason: fmt.Sprintf("RLW index %d does not name the final RLW at word %d", rlwPos, lastRLW),
		}
	}

	requiredWords := (uint64(bitSize) + BitsInWord - 1) / BitsInWord
	if totalDecodedWords < requiredWords {
		return nil, 0, &CorruptError{
			Offset: 0,
			Reason: fmt.Sprintf("insufficient decoded words %d (%d bits) for declared bit size %d", totalDecodedWords, totalDecodedWords*BitsInWord, bitSize),
		}
	}

	if totalDecodedWords > math.MaxUint32 {
		return nil, 0, &CorruptError{
			Offset: 0,
			Reason: fmt.Sprintf("total decoded words %d overflows uint32 range", totalDecodedWords),
		}
	}

	return &Bitmap{
		words:   words,
		bitSize: bitSize,
		rlwIdx:  rlwPos,
	}, consumed, nil
}
