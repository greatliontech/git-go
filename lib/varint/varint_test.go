package varint_test

import (
	"bytes"
	"errors"
	"io"
	"math"
	"testing"

	"github.com/greatliontech/git-go/lib/varint"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type sliceByteReader struct {
	data   []byte
	pos    int
	eofErr error
}

func (r *sliceByteReader) ReadByte() (byte, error) {
	if r.pos >= len(r.data) {
		if r.eofErr != nil {
			return 0, r.eofErr
		}
		return 0, io.EOF
	}
	b := r.data[r.pos]
	r.pos++
	return b, nil
}

func TestBoundaryTable(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-index-file-varint", "REQ-reftable-varint")

	cases := []struct {
		val  uint64
		wire []byte
	}{
		{0, []byte{0x00}},
		{1, []byte{0x01}},
		{127, []byte{0x7f}},
		{128, []byte{0x80, 0x00}},
		{129, []byte{0x80, 0x01}},
		{255, []byte{0x80, 0x7f}},
		{256, []byte{0x81, 0x00}},
		{16383, []byte{0xfe, 0x7f}},
		{16384, []byte{0xff, 0x00}},
		{16511, []byte{0xff, 0x7f}},
		{16512, []byte{0x80, 0x80, 0x00}},
		{math.MaxUint64 - 1, []byte{0x80, 0xfe, 0xfe, 0xfe, 0xfe, 0xfe, 0xfe, 0xfe, 0xfe, 0x7e}},
		{math.MaxUint64, []byte{0x80, 0xfe, 0xfe, 0xfe, 0xfe, 0xfe, 0xfe, 0xfe, 0xfe, 0x7f}},
	}

	for _, tc := range cases {
		if gotLen := varint.Len(tc.val); gotLen != len(tc.wire) {
			t.Fatalf("Len(%d) = %d, want %d", tc.val, gotLen, len(tc.wire))
		}
		if len(tc.wire) > varint.MaxLen {
			t.Fatalf("encoded length %d exceeds MaxLen %d", len(tc.wire), varint.MaxLen)
		}

		enc := varint.Encode(tc.val)
		if !bytes.Equal(enc, tc.wire) {
			t.Fatalf("Encode(%d) = %x, want %x", tc.val, enc, tc.wire)
		}

		prefix := []byte("hdr:")
		appended := varint.Append(bytes.Clone(prefix), tc.val)
		if !bytes.Equal(appended[:len(prefix)], prefix) || !bytes.Equal(appended[len(prefix):], tc.wire) {
			t.Fatalf("Append(%d) = %x, want prefix %x + %x", tc.val, appended, prefix, tc.wire)
		}

		// Decode with trailing bytes to ensure exact consumption.
		withTail := append(bytes.Clone(tc.wire), 0xaa, 0x55)
		decVal, n, err := varint.Decode(withTail)
		if err != nil {
			t.Fatalf("Decode(%x): %v", withTail, err)
		}
		if decVal != tc.val || n != len(tc.wire) {
			t.Fatalf("Decode(%x) = (%d, %d), want (%d, %d)", withTail, decVal, n, tc.val, len(tc.wire))
		}

		// Read and AppendRead must not overread into the trailing bytes.
		br := &sliceByteReader{data: withTail}
		rVal, rn, err := varint.Read(br)
		if err != nil {
			t.Fatalf("Read(%x): %v", withTail, err)
		}
		if rVal != tc.val || rn != len(tc.wire) || br.pos != len(tc.wire) {
			t.Fatalf("Read(%x) = (%d, %d) pos=%d, want (%d, %d) pos=%d",
				withTail, rVal, rn, br.pos, tc.val, len(tc.wire), len(tc.wire))
		}

		br2 := &sliceByteReader{data: withTail}
		arVal, raw, err := varint.AppendRead([]byte{0xcc}, br2)
		if err != nil {
			t.Fatalf("AppendRead(%x): %v", withTail, err)
		}
		if arVal != tc.val || br2.pos != len(tc.wire) {
			t.Fatalf("AppendRead(%x) = %d pos=%d, want %d pos=%d",
				withTail, arVal, br2.pos, tc.val, len(tc.wire))
		}
		if raw[0] != 0xcc || !bytes.Equal(raw[1:], tc.wire) {
			t.Fatalf("AppendRead raw = %x, want cc + %x", raw, tc.wire)
		}
	}
}

func TestTruncationAtEveryByteIndex(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-index-file-varint", "REQ-reftable-varint")

	maxEnc := varint.Encode(math.MaxUint64)
	if len(maxEnc) != varint.MaxLen {
		t.Fatalf("len(Encode(MaxUint64)) = %d, want %d", len(maxEnc), varint.MaxLen)
	}

	for cut := 0; cut < len(maxEnc); cut++ {
		prefix := maxEnc[:cut]
		val, n, err := varint.Decode(prefix)
		if !errors.Is(err, varint.ErrTruncated) {
			t.Fatalf("Decode(cut=%d) err = %v, want ErrTruncated", cut, err)
		}
		if val != 0 || n != cut {
			t.Fatalf("Decode(cut=%d) = (%d, %d), want (0, %d)", cut, val, n, cut)
		}
		var decErr *varint.DecodeError
		if !errors.As(err, &decErr) || decErr.Offset != cut {
			t.Fatalf("Decode(cut=%d) DecodeError = %+v, want Offset=%d", cut, decErr, cut)
		}

		for _, eofKind := range []error{io.EOF, io.ErrUnexpectedEOF} {
			br := &sliceByteReader{data: prefix, eofErr: eofKind}
			rVal, raw, rErr := varint.AppendRead([]byte{0xee}, br)
			if !errors.Is(rErr, varint.ErrTruncated) {
				t.Fatalf("AppendRead(cut=%d, %v) err = %v, want ErrTruncated", cut, eofKind, rErr)
			}
			if rVal != 0 || len(raw) != 1+cut {
				t.Fatalf("AppendRead(cut=%d, %v) = (%d, len=%d), want (0, %d)", cut, eofKind, rVal, len(raw), 1+cut)
			}
			var rDecErr *varint.DecodeError
			if !errors.As(rErr, &rDecErr) || rDecErr.Offset != cut {
				t.Fatalf("AppendRead(cut=%d, %v) DecodeError = %+v, want Offset=%d", cut, eofKind, rDecErr, cut)
			}
		}
	}
}

func TestOverflowCases(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-index-file-varint", "REQ-reftable-varint")

	overflowInputs := []struct {
		name         string
		wire         []byte
		wantConsumed int
	}{
		{
			name:         "minimal_10_byte_overflow_max_plus_1",
			wire:         []byte{0x80, 0xfe, 0xfe, 0xfe, 0xfe, 0xfe, 0xfe, 0xfe, 0xff, 0x00},
			wantConsumed: 10,
		},
		{
			name:         "high_first_byte_10_byte_overflow",
			wire:         []byte{0x81, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x00},
			wantConsumed: 10,
		},
		{
			name:         "11_byte_continuation_overflow",
			wire:         []byte{0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x00},
			wantConsumed: 11,
		},
	}

	for _, tc := range overflowInputs {
		withTail := append(bytes.Clone(tc.wire), 0x42)
		val, n, err := varint.Decode(withTail)
		if !errors.Is(err, varint.ErrOverflow) {
			t.Fatalf("%s: Decode err = %v, want ErrOverflow", tc.name, err)
		}
		if val != 0 || n != tc.wantConsumed {
			t.Fatalf("%s: Decode = (%d, %d), want (0, %d)", tc.name, val, n, tc.wantConsumed)
		}
		var decErr *varint.DecodeError
		if !errors.As(err, &decErr) || decErr.Offset != 0 {
			t.Fatalf("%s: DecodeError = %+v, want Offset=0", tc.name, decErr)
		}

		br := &sliceByteReader{data: withTail}
		rVal, rn, rErr := varint.Read(br)
		if !errors.Is(rErr, varint.ErrOverflow) {
			t.Fatalf("%s: Read err = %v, want ErrOverflow", tc.name, rErr)
		}
		if rVal != 0 || rn != tc.wantConsumed || br.pos != tc.wantConsumed {
			t.Fatalf("%s: Read = (%d, %d) pos=%d, want (0, %d) pos=%d",
				tc.name, rVal, rn, br.pos, tc.wantConsumed, tc.wantConsumed)
		}
	}
}

func TestReaderErrorPassthroughAndNilPanic(t *testing.T) {
	t.Parallel()

	customErr := errors.New("disk I/O failure")

	// Immediate failure on first byte.
	br0 := &sliceByteReader{data: nil, eofErr: customErr}
	val, raw, err := varint.AppendRead([]byte{0xaa}, br0)
	if err != customErr {
		t.Fatalf("AppendRead immediate custom err = %v, want exact customErr", err)
	}
	if val != 0 || !bytes.Equal(raw, []byte{0xaa}) {
		t.Fatalf("AppendRead immediate custom = (%d, %x)", val, raw)
	}

	// Failure mid-varint after consuming continuation prefix.
	brMid := &sliceByteReader{data: []byte{0x80, 0x81}, eofErr: customErr}
	val, raw, err = varint.AppendRead([]byte{0xbb}, brMid)
	if err != customErr {
		t.Fatalf("AppendRead mid-varint custom err = %v, want exact customErr", err)
	}
	if val != 0 || !bytes.Equal(raw, []byte{0xbb, 0x80, 0x81}) {
		t.Fatalf("AppendRead mid-varint = (%d, %x)", val, raw)
	}

	// Nil reader panics with documented message.
	defer func() {
		rec := recover()
		msg, ok := rec.(string)
		if !ok || msg != "varint: nil io.ByteReader in AppendRead is misuse" {
			t.Fatalf("AppendRead(nil) panic = %#v, want misuse message", rec)
		}
	}()
	_, _, _ = varint.AppendRead(nil, nil)
}

func TestRapidBijectionProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-index-file-varint", "REQ-reftable-varint")

	rapid.Check(t, func(t *rapid.T) {
		a := rapid.Uint64().Draw(t, "a")
		b := rapid.Uint64().Draw(t, "b")

		encA := varint.Encode(a)
		encB := varint.Encode(b)

		if len(encA) != varint.Len(a) {
			t.Fatalf("len(Encode(%d)) = %d != Len(%d) = %d", a, len(encA), a, varint.Len(a))
		}
		if len(encA) < 1 || len(encA) > varint.MaxLen {
			t.Fatalf("encoded length %d out of 1..MaxLen", len(encA))
		}

		decA, nA, err := varint.Decode(encA)
		if err != nil || decA != a || nA != len(encA) {
			t.Fatalf("Decode(Encode(%d)) = (%d, %d, %v)", a, decA, nA, err)
		}

		rVal, rN, err := varint.Read(bytes.NewReader(encA))
		if err != nil || rVal != a || rN != len(encA) {
			t.Fatalf("Read(Encode(%d)) = (%d, %d, %v)", a, rVal, rN, err)
		}

		// Shortlex / bijective ordering: shorter encodings represent strictly
		// smaller integers, and equal-length encodings preserve lexicographic order.
		switch {
		case a == b:
			if !bytes.Equal(encA, encB) {
				t.Fatalf("equal values %d encoded differently: %x vs %x", a, encA, encB)
			}
		case a < b:
			if len(encA) > len(encB) || (len(encA) == len(encB) && bytes.Compare(encA, encB) >= 0) {
				t.Fatalf("order violation for %d < %d: %x vs %x", a, b, encA, encB)
			}
		default:
			if len(encA) < len(encB) || (len(encA) == len(encB) && bytes.Compare(encA, encB) <= 0) {
				t.Fatalf("order violation for %d > %d: %x vs %x", a, b, encA, encB)
			}
		}
	})

	// Every valid 1..9 byte varint sequence (leading bytes with 0x80 set, final
	// byte without 0x80) decodes without overflow and re-encodes to the exact
	// same byte sequence, proving zero redundant encodings.
	rapid.Check(t, func(t *rapid.T) {
		k := rapid.IntRange(1, 9).Draw(t, "k")
		seq := make([]byte, k)
		for i := 0; i < k-1; i++ {
			seq[i] = 0x80 | rapid.ByteRange(0x00, 0x7f).Draw(t, "cont")
		}
		seq[k-1] = rapid.ByteRange(0x00, 0x7f).Draw(t, "last")

		val, n, err := varint.Decode(seq)
		if err != nil {
			t.Fatalf("Decode(%x) unexpected error: %v", seq, err)
		}
		if n != k {
			t.Fatalf("Decode(%x) consumed %d bytes, want %d", seq, n, k)
		}
		reEnc := varint.Encode(val)
		if !bytes.Equal(reEnc, seq) {
			t.Fatalf("Encode(Decode(%x)) = %x (val=%d), bijection broken", seq, reEnc, val)
		}
	})
}
