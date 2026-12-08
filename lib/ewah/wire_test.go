package ewah

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"pgregory.net/rapid"

	"github.com/greatliontech/stipulator/stipulate"
)

func TestEncodeDecodeWireAndBoundsValidation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-ewah-envelope",
		"REQ-bitmap-ewah-rlw",
		"REQ-bitmap-ewah-bits",
		"REQ-bitmap-ewah-bounds",
		"REQ-bitmap-write-ewah-runs",
		"REQ-bitmap-write-ewah-literals",
	)

	// Empty bitmap round-trip.
	empty := New()
	encEmpty := empty.Encode()
	if len(encEmpty) != 20 {
		t.Fatalf("empty Encode len = %d, want 20", len(encEmpty))
	}
	decEmpty, n, err := Decode(encEmpty)
	if err != nil || n != 20 || decEmpty.BitSize() != 0 || decEmpty.Popcount() != 0 {
		t.Fatalf("Decode(empty) = (%+v, %d, %v)", decEmpty, n, err)
	}

	// WriteTo and trailing bytes after EWAH stream.
	bm, err := FromPositions(0, 3, 64, 129, 512)
	if err != nil {
		t.Fatalf("FromPositions: %v", err)
	}
	var buf bytes.Buffer
	written, err := bm.WriteTo(&buf)
	if err != nil || int(written) != buf.Len() {
		t.Fatalf("WriteTo = (%d, %v)", written, err)
	}
	buf.WriteString("TRAILING")
	dec, consumed, err := Decode(buf.Bytes())
	if err != nil || consumed != int(written) {
		t.Fatalf("Decode with trailing bytes = (%d, %v), want %d", consumed, err, written)
	}
	if !dec.Equal(bm) || !slices.Equal(dec.Positions(), bm.Positions()) {
		t.Fatalf("decoded positions = %v, want %v", dec.Positions(), bm.Positions())
	}

	// Padding bits beyond declared BitSize are ignored as padding (REQ-bitmap-ewah-bits).
	padded := make([]byte, 28)
	binary.BigEndian.PutUint32(padded[0:4], 5)                  // bitSize = 5
	binary.BigEndian.PutUint32(padded[4:8], 2)                  // wordCount = 2 (1 RLW + 1 literal)
	binary.BigEndian.PutUint64(padded[8:16], uint64(1)<<33)     // L = 1, K = 0, bit = 0
	binary.BigEndian.PutUint64(padded[16:24], 0b1111_1110_0101) // bits 0, 2, and padding bits >= 5 set
	binary.BigEndian.PutUint32(padded[24:28], 0)                // rlwPos = 0
	decPadded, _, err := DecodeBounded(padded, DecodeOptions{MaxBits: opt.Of[uint64](5)})
	if err != nil {
		t.Fatalf("DecodeBounded with padding bits >= bitSize failed: %v", err)
	}
	if got := decPadded.Positions(); !slices.Equal(got, []uint64{0, 2}) {
		t.Fatalf("decPadded.Positions() = %v, want [0 2]", got)
	}

	// DefaultDecodeOptions + explicit MaxBits == 0 (empty covered space rejects bit 0!).
	if def := DefaultDecodeOptions(); def.MaxBits.IsSet() || def.MaxDecodedWords != DefaultMaxDecodedWords {
		t.Fatalf("unexpected DefaultDecodeOptions: %+v", def)
	}
	if _, _, err := DecodeBounded(padded, DecodeOptions{MaxBits: opt.Of[uint64](0)}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("expected set bit 0 to fail MaxBits=0 with ErrCorrupt, got %v", err)
	}

	// Rounded bit length with trailing zero bits (e.g. 192-bit EWAH for 142 objects, REQ-bitmap-ewah-bounds note).
	rounded := FromWords([]uint64{1, 0, 1 << 10}, 192) // highest set bit is 128+10 = 138 < 142
	if _, _, err := DecodeBounded(rounded.Encode(), DecodeOptions{MaxBits: opt.Of[uint64](142)}); err != nil {
		t.Fatalf("expected 192-bit EWAH with max set bit 138 to pass MaxBits=142: %v", err)
	}
	// If MaxBits is 138, bit 138 is outside [0, 138) and must be rejected as ErrCorrupt!
	if _, _, err := DecodeBounded(rounded.Encode(), DecodeOptions{MaxBits: opt.Of[uint64](138)}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("expected set bit 138 to fail MaxBits=138 with ErrCorrupt, got %v", err)
	}

	// 1-run exceeding MaxBits within BitSize must be rejected as ErrCorrupt.
	onesRun := New()
	onesRun.AddEmptyWords(true, 1) // 64 one-bits, bitSize = 64
	if _, _, err := DecodeBounded(onesRun.Encode(), DecodeOptions{MaxBits: opt.Of[uint64](32)}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("expected 1-run exceeding MaxBits=32 to fail with ErrCorrupt, got %v", err)
	}

	// Malformed wire inputs table (REQ-bitmap-ewah-bounds).
	malformedCases := []struct {
		name string
		data []byte
		opts DecodeOptions
	}{
		{
			name: "truncated before bit size",
			data: []byte{0x00, 0x01},
		},
		{
			name: "truncated before word count",
			data: []byte{0, 0, 0, 1, 0, 0},
		},
		{
			name: "zero word count",
			data: []byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},
		},
		{
			name: "truncated word array",
			data: []byte{0, 0, 0, 1, 0, 0, 0, 2, 0, 0, 0, 0, 0, 0, 0, 0},
		},
		{
			name: "RLW index out of bounds",
			data: func() []byte {
				b := New().Encode()
				binary.BigEndian.PutUint32(b[16:20], 1)
				return b
			}(),
		},
		{
			name: "RLW literal count exceeds word array",
			data: func() []byte {
				b := make([]byte, 20)
				binary.BigEndian.PutUint32(b[0:4], 64)
				binary.BigEndian.PutUint32(b[4:8], 1)
				binary.BigEndian.PutUint64(b[8:16], RLWSetLiteralWords(0, 1))
				binary.BigEndian.PutUint32(b[16:20], 0)
				return b
			}(),
		},
		{
			name: "RLW index does not name final RLW",
			data: func() []byte {
				b := make([]byte, 36)
				binary.BigEndian.PutUint32(b[0:4], 128)
				binary.BigEndian.PutUint32(b[4:8], 3)
				binary.BigEndian.PutUint64(b[8:16], RLWSetLiteralWords(0, 1))
				binary.BigEndian.PutUint64(b[16:24], 1)
				binary.BigEndian.PutUint64(b[24:32], RLWSetRunningLen(0, 1))
				binary.BigEndian.PutUint32(b[32:36], 0) // points to first RLW (0) instead of final RLW (2)
				return b
			}(),
		},
		{
			name: "insufficient decoded words for declared bit size",
			data: func() []byte {
				b := New().Encode()
				binary.BigEndian.PutUint32(b[0:4], 65) // claims 65 bits, but 0 decoded words
				return b
			}(),
		},
		{
			name: "unbounded run count exceeds MaxDecodedWords",
			data: func() []byte {
				b := make([]byte, 20)
				binary.BigEndian.PutUint32(b[0:4], 64)
				binary.BigEndian.PutUint32(b[4:8], 1)
				binary.BigEndian.PutUint64(b[8:16], RLWSetRunningLen(0, MaxRunningCount))
				binary.BigEndian.PutUint32(b[16:20], 0)
				return b
			}(),
			opts: DecodeOptions{MaxDecodedWords: 1024},
		},
	}

	for _, tc := range malformedCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := DecodeBounded(tc.data, tc.opts); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("%s: got %v, want ErrCorrupt", tc.name, err)
			}
		})
	}
}

func TestRapidEWAHWireRoundTrip(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-ewah-envelope",
		"REQ-bitmap-ewah-rlw",
		"REQ-bitmap-ewah-bits",
		"REQ-bitmap-ewah-bounds",
	)

	rapid.Check(t, func(t *rapid.T) {
		positions := rapid.SliceOfDistinct(rapid.Uint64Range(0, 4096), func(v uint64) uint64 { return v }).Draw(t, "positions")
		bm, err := FromPositions(positions...)
		if err != nil {
			t.Fatalf("FromPositions: %v", err)
		}
		wire := bm.Encode()
		dec, consumed, err := DecodeBounded(wire, DecodeOptions{
			MaxBits: opt.Of[uint64](4097),
		})
		if err != nil {
			t.Fatalf("DecodeBounded: %v", err)
		}
		if consumed != len(wire) {
			t.Fatalf("consumed = %d, want %d", consumed, len(wire))
		}
		if !dec.Equal(bm) || dec.BitSize() != bm.BitSize() || dec.RLWIndex() != bm.RLWIndex() {
			t.Fatalf("round-trip mismatch: got bitSize=%d rlw=%d, want bitSize=%d rlw=%d",
				dec.BitSize(), dec.RLWIndex(), bm.BitSize(), bm.RLWIndex())
		}
		if !bytes.Equal(dec.Encode(), wire) {
			t.Fatalf("re-encoded wire bytes differ")
		}
	})
}
