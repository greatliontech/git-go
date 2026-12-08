// Package varint implements Git's bijective 7-bit continuation variable-width
// uint64 encoding.
//
// Unlike standard LEB128, each continuation step adds 1 before shifting left by
// 7 bits (val = ((val + 1) << 7) | (b & 0x7f)), eliminating redundant encodings
// so every uint64 maps one-to-one to a unique 1..10 byte sequence.
package varint

import (
	"errors"
	"io"
	"math"
)

// MaxLen is the maximum encoded byte length of a uint64 value (math.MaxUint64
// encodes to 10 bytes).
const MaxLen = 10

// Len returns the exact encoded byte length (in 1..MaxLen) of v.
func Len(v uint64) int {
	n := 1
	for v >>= 7; v != 0; v >>= 7 {
		v--
		n++
	}
	return n
}

// Append appends the canonical bijective varint encoding of v to dst and
// returns the extended slice.
func Append(dst []byte, v uint64) []byte {
	var buf [MaxLen]byte
	pos := MaxLen - 1
	buf[pos] = byte(v & 0x7f)
	for v >>= 7; v != 0; v >>= 7 {
		v--
		pos--
		buf[pos] = 0x80 | byte(v&0x7f)
	}
	return append(dst, buf[pos:]...)
}

// Encode returns a newly allocated slice holding the canonical bijective varint
// encoding of v.
func Encode(v uint64) []byte {
	return Append(nil, v)
}

// Decode decodes a varint prefix from src, returning the decoded value and the
// number of consumed bytes.
func Decode(src []byte) (val uint64, n int, err error) {
	if len(src) == 0 {
		return 0, 0, &DecodeError{
			Offset: 0,
			Kind:   ErrTruncated,
			Reason: "empty varint input",
		}
	}
	b := src[0]
	pos := 1
	val = uint64(b & 0x7f)
	for (b & 0x80) != 0 {
		if pos >= len(src) {
			return 0, pos, &DecodeError{
				Offset: pos,
				Kind:   ErrTruncated,
				Reason: "truncated varint continuation",
			}
		}
		b = src[pos]
		if val >= math.MaxUint64>>7 {
			return 0, pos + 1, &DecodeError{
				Offset: 0,
				Kind:   ErrOverflow,
				Reason: "varint overflows uint64",
			}
		}
		pos++
		val = ((val + 1) << 7) | uint64(b&0x7f)
	}
	return val, pos, nil
}

// AppendRead reads a single varint byte-by-byte from r without overreading,
// appending every consumed byte to dst and returning the decoded value and
// extended slice.
//
// Passing a nil io.ByteReader panics as caller misuse. EOF or unexpected EOF
// before termination returns *DecodeError matching ErrTruncated; any other
// reader error is returned directly without wrapping.
func AppendRead(dst []byte, r io.ByteReader) (val uint64, raw []byte, err error) {
	if r == nil {
		panic("varint: nil io.ByteReader in AppendRead is misuse")
	}
	b, rErr := r.ReadByte()
	if rErr != nil {
		if errors.Is(rErr, io.EOF) || errors.Is(rErr, io.ErrUnexpectedEOF) {
			return 0, dst, &DecodeError{
				Offset: 0,
				Kind:   ErrTruncated,
				Reason: "empty varint input",
			}
		}
		return 0, dst, rErr
	}
	dst = append(dst, b)
	bytesRead := 1
	val = uint64(b & 0x7f)
	for (b & 0x80) != 0 {
		b, rErr = r.ReadByte()
		if rErr != nil {
			if errors.Is(rErr, io.EOF) || errors.Is(rErr, io.ErrUnexpectedEOF) {
				return 0, dst, &DecodeError{
					Offset: bytesRead,
					Kind:   ErrTruncated,
					Reason: "truncated varint continuation",
				}
			}
			return 0, dst, rErr
		}
		dst = append(dst, b)
		bytesRead++
		if val >= math.MaxUint64>>7 {
			return 0, dst, &DecodeError{
				Offset: 0,
				Kind:   ErrOverflow,
				Reason: "varint overflows uint64",
			}
		}
		val = ((val + 1) << 7) | uint64(b&0x7f)
	}
	return val, dst, nil
}

// Read reads a single varint from r without overreading, returning the decoded
// value and the number of consumed bytes.
func Read(r io.ByteReader) (val uint64, n int, err error) {
	var buf [MaxLen]byte
	val, raw, err := AppendRead(buf[:0], r)
	return val, len(raw), err
}
