// Package base85 implements Git's 85-character binary-patch encoding and
// length-prefixed line framing.
//
// Every 1..4 byte group is big-endian packed into a 32-bit unsigned word (with
// low trailing bytes zero-padded) and emitted as five base-85 digits from
// [Alphabet]. Length-prefixed lines ([EncodeLine], [DecodeLine], [FormatLines],
// [ParseLines]) carry between 1 and [MaxLineBytes] (52) raw bytes prefixed by
// 'A'..'Z' (1..26) or 'a'..'z' (27..52).
package base85

import (
	"encoding/binary"
	"fmt"
	"math"
	"strings"
)

// Alphabet is Git's 85-character base85 digit table.
const Alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz!#$%&()*+-;<=>?@^_`{|}~"

// MaxLineBytes is the maximum number of raw bytes encoded on a single
// length-prefixed Git base85 line (52 raw bytes -> 1 length byte + 65 digits).
const MaxLineBytes = 52

var decodeTable = func() [256]uint8 {
	var tbl [256]uint8
	for i := 0; i < len(Alphabet); i++ {
		tbl[Alphabet[i]] = uint8(i + 1)
	}
	return tbl
}()

func appendEncodedChunk(sb *strings.Builder, src []byte) {
	var wordBuf [4]byte
	var digits [5]byte
	for pos := 0; pos < len(src); pos += 4 {
		wordBuf = [4]byte{}
		copy(wordBuf[:], src[pos:])
		val := binary.BigEndian.Uint32(wordBuf[:])
		for i := 4; i >= 0; i-- {
			digits[i] = Alphabet[val%85]
			val /= 85
		}
		sb.Write(digits[:])
	}
}

// EncodeChunk encodes src into ((len(src)+3)/4)*5 base85 characters without a
// length prefix. An empty slice returns "".
func EncodeChunk(src []byte) string {
	if len(src) == 0 {
		return ""
	}
	groups := (len(src)-1)/4 + 1
	var sb strings.Builder
	sb.Grow(groups * 5)
	appendEncodedChunk(&sb, src)
	return sb.String()
}

// DecodeChunk decodes encoded into outLen raw bytes, validating outLen >= 0,
// exact 5-character group count, Alphabet membership, and 32-bit accumulator
// bounds.
func DecodeChunk(encoded string, outLen int) ([]byte, error) {
	if outLen < 0 {
		return nil, &CorruptError{
			Offset: 0,
			Reason: fmt.Sprintf("negative output length %d", outLen),
		}
	}
	if outLen == 0 {
		if len(encoded) != 0 {
			return nil, &CorruptError{
				Offset: 0,
				Reason: fmt.Sprintf("encoded length %d does not match 0 output bytes", len(encoded)),
			}
		}
		return []byte{}, nil
	}
	expectedGroups := (outLen-1)/4 + 1
	if len(encoded)%5 != 0 || len(encoded)/5 != expectedGroups {
		return nil, &CorruptError{
			Offset: 0,
			Reason: fmt.Sprintf("encoded length %d does not match declared %d bytes", len(encoded), outLen),
		}
	}

	dst := make([]byte, 0, outLen)
	var wordBuf [4]byte
	for pos := 0; pos < len(encoded); pos += 5 {
		var val uint64
		for i := range 5 {
			ch := encoded[pos+i]
			digit := decodeTable[ch]
			if digit == 0 {
				return nil, &CorruptError{
					Offset: pos + i,
					Reason: fmt.Sprintf("invalid base85 character %q", ch),
				}
			}
			val = val*85 + uint64(digit-1)
		}
		if val > math.MaxUint32 {
			return nil, &CorruptError{
				Offset: pos,
				Reason: "base85 sequence overflows 32-bit accumulator",
			}
		}
		binary.BigEndian.PutUint32(wordBuf[:], uint32(val))
		take := min(outLen-len(dst), 4)
		dst = append(dst, wordBuf[:take]...)
	}
	return dst, nil
}

// EncodeLine encodes 1..MaxLineBytes bytes into a single length-prefixed base85
// line without a trailing newline.
func EncodeLine(chunk []byte) (string, error) {
	n := len(chunk)
	if n < 1 || n > MaxLineBytes {
		return "", &ChunkLengthError{Length: n}
	}
	groups := (n-1)/4 + 1
	var sb strings.Builder
	sb.Grow(1 + groups*5)
	if n <= 26 {
		sb.WriteByte(byte('A' + n - 1))
	} else {
		sb.WriteByte(byte('a' + n - 27))
	}
	appendEncodedChunk(&sb, chunk)
	return sb.String(), nil
}

// DecodeLine decodes a single length-prefixed base85 line (with any trailing
// CR/LF already stripped) into 1..MaxLineBytes raw bytes.
func DecodeLine(line string) ([]byte, error) {
	if len(line) == 0 {
		return nil, &CorruptError{
			Offset: 0,
			Reason: "empty base85 line",
		}
	}
	lenCh := line[0]
	var outLen int
	switch {
	case lenCh >= 'A' && lenCh <= 'Z':
		outLen = int(lenCh-'A') + 1
	case lenCh >= 'a' && lenCh <= 'z':
		outLen = int(lenCh-'a') + 27
	default:
		return nil, &CorruptError{
			Offset: 0,
			Reason: fmt.Sprintf("invalid base85 length byte %q", lenCh),
		}
	}

	groups := (outLen-1)/4 + 1
	body := line[1:]
	if len(body) != groups*5 {
		return nil, &CorruptError{
			Offset: 0,
			Reason: fmt.Sprintf("base85 line length %d does not match declared %d bytes (expected %d digits)", len(body), outLen, groups*5),
		}
	}

	out, err := DecodeChunk(body, outLen)
	if err != nil {
		if corrErr, ok := err.(*CorruptError); ok {
			corrErr.Offset++
		}
		return nil, err
	}
	return out, nil
}

// FormatLines encodes data into LF-terminated length-prefixed base85 lines of
// at most MaxLineBytes source bytes per line. An empty input returns "".
func FormatLines(data []byte) string {
	if len(data) == 0 {
		return ""
	}
	fullLines := len(data) / MaxLineBytes
	rem := len(data) % MaxLineBytes
	grow := fullLines * (1 + 13*5 + 1)
	if rem > 0 {
		grow += 1 + ((rem-1)/4+1)*5 + 1
	}
	var sb strings.Builder
	sb.Grow(grow)
	for pos := 0; pos < len(data); pos += MaxLineBytes {
		chunk := data[pos:min(pos+MaxLineBytes, len(data))]
		n := len(chunk)
		if n <= 26 {
			sb.WriteByte(byte('A' + n - 1))
		} else {
			sb.WriteByte(byte('a' + n - 27))
		}
		appendEncodedChunk(&sb, chunk)
		sb.WriteByte('\n')
	}
	return sb.String()
}

// ParseLines decodes a sequence of length-prefixed base85 lines sequentially,
// annotating CorruptError.Line with the 1-based line index on failure.
func ParseLines(lines []string) ([]byte, error) {
	if len(lines) == 0 {
		return nil, nil
	}
	var out []byte
	for idx, line := range lines {
		chunk, err := DecodeLine(line)
		if err != nil {
			if corrErr, ok := err.(*CorruptError); ok {
				corrErr.Line = idx + 1
			}
			return nil, err
		}
		out = append(out, chunk...)
	}
	return out, nil
}
