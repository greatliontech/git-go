package base85_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/base85"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestAllLineLengths1Through52(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-patch-base85", "REQ-patch-base85-alphabet", "REQ-patch-read-binary")

	if len(base85.Alphabet) != 85 {
		t.Fatalf("len(Alphabet) = %d, want 85", len(base85.Alphabet))
	}

	for n := 1; n <= base85.MaxLineBytes; n++ {
		chunk := make([]byte, n)
		for i := range chunk {
			chunk[i] = byte((i*37 + n*13) & 0xff)
		}

		line, err := base85.EncodeLine(chunk)
		if err != nil {
			t.Fatalf("EncodeLine(len=%d): %v", n, err)
		}

		var wantPrefix byte
		if n <= 26 {
			wantPrefix = byte('A' + n - 1)
		} else {
			wantPrefix = byte('a' + n - 27)
		}
		if line[0] != wantPrefix {
			t.Fatalf("len=%d: prefix = %q, want %q", n, line[0], wantPrefix)
		}
		wantDigits := ((n + 3) / 4) * 5
		if len(line) != 1+wantDigits {
			t.Fatalf("len=%d: len(line) = %d, want %d", n, len(line), 1+wantDigits)
		}

		decoded, err := base85.DecodeLine(line)
		if err != nil {
			t.Fatalf("DecodeLine(len=%d): %v", n, err)
		}
		if !bytes.Equal(decoded, chunk) {
			t.Fatalf("len=%d: DecodeLine = %x, want %x", n, decoded, chunk)
		}
	}

	// Out-of-range chunk lengths must fail with ChunkLengthError.
	for _, badLen := range []int{0, 53, 100} {
		_, err := base85.EncodeLine(make([]byte, badLen))
		if !errors.Is(err, base85.ErrInvalidChunkLength) {
			t.Fatalf("EncodeLine(len=%d) err = %v, want ErrInvalidChunkLength", badLen, err)
		}
		var lenErr *base85.ChunkLengthError
		if !errors.As(err, &lenErr) || lenErr.Length != badLen {
			t.Fatalf("EncodeLine(len=%d) ChunkLengthError = %+v", badLen, lenErr)
		}
	}
}

func TestAccumulatorBoundaryAndOverflowCases(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-patch-base85", "REQ-patch-base85-alphabet", "REQ-patch-read-binary", "REQ-patch-read-invalid")

	// Empty chunk round-trip.
	if got := base85.EncodeChunk(nil); got != "" {
		t.Fatalf("EncodeChunk(nil) = %q, want empty", got)
	}
	emptyDec, err := base85.DecodeChunk("", 0)
	if err != nil || len(emptyDec) != 0 {
		t.Fatalf("DecodeChunk(\"\", 0) = (%x, %v)", emptyDec, err)
	}

	// Zero 32-bit group: [0x00, 0x00, 0x00, 0x00] <-> "00000".
	if got := base85.EncodeChunk([]byte{0, 0, 0, 0}); got != "00000" {
		t.Fatalf("EncodeChunk(0x00000000) = %q, want \"00000\"", got)
	}

	// Exact maximum valid 32-bit group: 0xffffffff = 82*85^4 + 23*85^3 + 54*85^2 + 12*85 + 0 = "|NsC0".
	maxWord := []byte{0xff, 0xff, 0xff, 0xff}
	if got := base85.EncodeChunk(maxWord); got != "|NsC0" {
		t.Fatalf("EncodeChunk(0xffffffff) = %q, want \"|NsC0\"", got)
	}
	decMax, err := base85.DecodeChunk("|NsC0", 4)
	if err != nil || !bytes.Equal(decMax, maxWord) {
		t.Fatalf("DecodeChunk(\"|NsC0\", 4) = (%x, %v), want ffffffff", decMax, err)
	}
	decLineMax, err := base85.DecodeLine("D|NsC0")
	if err != nil || !bytes.Equal(decLineMax, maxWord) {
		t.Fatalf("DecodeLine(\"D|NsC0\") = (%x, %v), want ffffffff", decLineMax, err)
	}

	// Also verify "0390-" round-trips cleanly as an ordinary valid 32-bit value (0x001d1aff).
	decValid, err := base85.DecodeChunk("0390-", 4)
	if err != nil || base85.EncodeChunk(decValid) != "0390-" {
		t.Fatalf("DecodeChunk(\"0390-\", 4) = (%x, %v)", decValid, err)
	}

	// Overflow cases:
	// - "|NsC1" = 0x100000000 (minimal 32-bit overflow: acc*85 == 0xffffffff, de == 1)
	// - "|NsD0" = 4-digit prefix * 85 exceeds 0xffffffff (0xffffffff/85 < acc)
	// - "~~~~~" = maximum 5-digit sequence (85^5 - 1)
	for _, ovfChunk := range []string{"|NsC1", "|NsD0", "~~~~~"} {
		if _, err := base85.DecodeChunk(ovfChunk, 4); !errors.Is(err, base85.ErrInvalidBase85) {
			t.Fatalf("DecodeChunk(%q, 4) err = %v, want ErrInvalidBase85", ovfChunk, err)
		}
		line := "D" + ovfChunk
		_, err := base85.DecodeLine(line)
		if !errors.Is(err, base85.ErrInvalidBase85) {
			t.Fatalf("DecodeLine(%q) err = %v, want ErrInvalidBase85", line, err)
		}
		var corrErr *base85.CorruptError
		if !errors.As(err, &corrErr) || corrErr.Offset != 1 {
			t.Fatalf("DecodeLine(%q) CorruptError = %+v, want Offset=1", line, corrErr)
		}
	}
}

func TestInvalidInputsAndParseLinesLineNumbers(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-patch-base85", "REQ-patch-read-binary", "REQ-patch-read-invalid")

	// Invalid DecodeChunk inputs.
	badChunks := []struct {
		name       string
		encoded    string
		outLen     int
		wantOffset int
	}{
		{"negative_outlen", "", -1, 0},
		{"nonzero_encoded_for_zero_outlen", "00000", 0, 0},
		{"not_multiple_of_5", "0000", 1, 0},
		{"too_many_groups_for_outlen", "0000000000", 4, 0},
		{"too_few_groups_for_outlen", "00000", 5, 0},
		{"invalid_char_first_four", "00\"00", 4, 2},
		{"invalid_char_fifth", "0000 ", 4, 4},
		{"non_ascii_char", "0000\x80", 4, 4},
	}
	for _, tc := range badChunks {
		_, err := base85.DecodeChunk(tc.encoded, tc.outLen)
		if !errors.Is(err, base85.ErrInvalidBase85) {
			t.Fatalf("%s: DecodeChunk(%q, %d) err = %v, want ErrInvalidBase85", tc.name, tc.encoded, tc.outLen, err)
		}
		var corrErr *base85.CorruptError
		if !errors.As(err, &corrErr) || corrErr.Offset != tc.wantOffset {
			t.Fatalf("%s: CorruptError = %+v, want Offset=%d", tc.name, corrErr, tc.wantOffset)
		}
	}

	// Invalid DecodeLine inputs.
	badLines := []struct {
		name       string
		line       string
		wantOffset int
	}{
		{"empty_line", "", 0},
		{"bad_length_digit", "000000", 0},
		{"bad_length_punct", "[00000", 0},
		{"short_digits", "D0000", 0},
		{"extra_digits", "A0000000000", 0},
		{"bad_alphabet_char_in_line", "D00,00", 3},
	}
	for _, tc := range badLines {
		_, err := base85.DecodeLine(tc.line)
		if !errors.Is(err, base85.ErrInvalidBase85) {
			t.Fatalf("%s: DecodeLine(%q) err = %v, want ErrInvalidBase85", tc.name, tc.line, err)
		}
		var corrErr *base85.CorruptError
		if !errors.As(err, &corrErr) || corrErr.Offset != tc.wantOffset {
			t.Fatalf("%s: CorruptError = %+v, want Offset=%d", tc.name, corrErr, tc.wantOffset)
		}
	}

	// FormatLines / ParseLines empty behavior and 1-based line reporting on error.
	if got := base85.FormatLines(nil); got != "" {
		t.Fatalf("FormatLines(nil) = %q, want empty", got)
	}
	parsedNil, err := base85.ParseLines(nil)
	if err != nil || len(parsedNil) != 0 {
		t.Fatalf("ParseLines(nil) = (%x, %v)", parsedNil, err)
	}

	// Exact 52-byte, 53-byte, and 104-byte FormatLines/ParseLines boundaries.
	for _, size := range []int{52, 53, 104} {
		src := make([]byte, size)
		for i := range src {
			src[i] = byte(i * 7)
		}
		formatted := base85.FormatLines(src)
		lines := strings.Split(strings.TrimSuffix(formatted, "\n"), "\n")
		got, err := base85.ParseLines(lines)
		if err != nil || !bytes.Equal(got, src) {
			t.Fatalf("FormatLines/ParseLines(size=%d) = (%x, %v)", size, got, err)
		}
	}

	valid1, _ := base85.EncodeLine([]byte("hello"))
	valid2, _ := base85.EncodeLine([]byte("world"))
	_, err = base85.ParseLines([]string{valid1, valid2, "D~~~~~"})
	if !errors.Is(err, base85.ErrInvalidBase85) {
		t.Fatalf("ParseLines err = %v, want ErrInvalidBase85", err)
	}
	var corrErr *base85.CorruptError
	if !errors.As(err, &corrErr) || corrErr.Line != 3 || corrErr.Offset != 1 {
		t.Fatalf("ParseLines CorruptError = %+v, want Line=3 Offset=1", corrErr)
	}
}

func TestRapidRoundTripProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-patch-base85", "REQ-patch-base85-alphabet", "REQ-patch-read-binary")

	rapid.Check(t, func(t *rapid.T) {
		data := rapid.SliceOf(rapid.Byte()).Draw(t, "data")

		chunkEnc := base85.EncodeChunk(data)
		wantChunkLen := ((len(data) + 3) / 4) * 5
		if len(chunkEnc) != wantChunkLen {
			t.Fatalf("len(EncodeChunk) = %d, want %d", len(chunkEnc), wantChunkLen)
		}
		chunkDec, err := base85.DecodeChunk(chunkEnc, len(data))
		if err != nil || !bytes.Equal(chunkDec, data) {
			t.Fatalf("DecodeChunk(EncodeChunk(%x)) = (%x, %v)", data, chunkDec, err)
		}

		formatted := base85.FormatLines(data)
		if len(data) == 0 {
			if formatted != "" {
				t.Fatalf("FormatLines(empty) = %q", formatted)
			}
			return
		}
		if !strings.HasSuffix(formatted, "\n") {
			t.Fatalf("FormatLines output missing trailing LF: %q", formatted)
		}
		lines := strings.Split(strings.TrimSuffix(formatted, "\n"), "\n")
		wantLines := (len(data)-1)/base85.MaxLineBytes + 1
		if len(lines) != wantLines {
			t.Fatalf("len(lines) = %d, want %d", len(lines), wantLines)
		}
		parsed, err := base85.ParseLines(lines)
		if err != nil || !bytes.Equal(parsed, data) {
			t.Fatalf("ParseLines(FormatLines(%x)) = (%x, %v)", data, parsed, err)
		}
	})
}
