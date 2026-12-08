package patch

import (
	"bytes"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/base85"
	"github.com/greatliontech/git-go/lib/zlibstream"
	"github.com/greatliontech/git-go/object/delta"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestDecodeBinaryBodyValidationAndErrors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-base85",
		"REQ-patch-base85-alphabet",
		"REQ-patch-read-binary",
		"REQ-patch-read-invalid",
	)

	// Overflow test: "D~~~~~" represents 84*(85^4 + 85^3 + 85^2 + 85 + 1) > 2^32 - 1.
	if _, err := DecodeBinaryBody("literal 4", []string{"D~~~~~"}, 0); !errors.Is(err, ErrMalformedPatch) {
		t.Fatalf("expected ErrMalformedPatch for D~~~~~, got %v", err)
	}
	// Invalid alphabet character.
	if _, err := DecodeBinaryBody("literal 4", []string{"D0000 "}, 0); !errors.Is(err, ErrMalformedPatch) {
		t.Fatalf("expected ErrMalformedPatch for invalid base85 character, got %v", err)
	}
	// Length mismatch.
	if _, err := DecodeBinaryBody("literal 5", []string{"E00000"}, 0); !errors.Is(err, ErrMalformedPatch) {
		t.Fatalf("expected ErrMalformedPatch for base85 length mismatch, got %v", err)
	}
	// Invalid zlib stream header ([0x00, 0x20]).
	badZlibLines := strings.Split(strings.TrimSuffix(base85.FormatLines([]byte{0x00, 0x20, 0x00, 0x00, 0x00, 0x01}), "\n"), "\n")
	if _, err := DecodeBinaryBody("literal 0", badZlibLines, 0); !errors.Is(err, ErrMalformedPatch) || !errors.Is(err, zlibstream.ErrInvalidHeader) {
		t.Fatalf("expected ErrMalformedPatch wrapping zlibstream.ErrInvalidHeader, got %v", err)
	}
	// Trailing bytes after valid zlib stream must be rejected.
	validZlib, err := zlibstream.Deflate([]byte("ok"), DefaultBinaryCompressionLevel)
	if err != nil {
		t.Fatalf("Deflate: %v", err)
	}
	trailingLines := strings.Split(strings.TrimSuffix(base85.FormatLines(append(validZlib, 0x00)), "\n"), "\n")
	if _, err := DecodeBinaryBody("literal 2", trailingLines, 0); !errors.Is(err, ErrMalformedPatch) || !errors.Is(err, zlibstream.ErrTrailingBytes) {
		t.Fatalf("expected ErrMalformedPatch wrapping zlibstream.ErrTrailingBytes, got %v", err)
	}

	// Malformed binary delta payloads must translate *delta.InvalidError to *MalformedPatchError with Section == "binary_delta".
	for _, tc := range []struct {
		name       string
		rawDelta   []byte
		baseOffset int
		wantOffset int
	}{
		{
			name:       "reserved 0x00 opcode",
			rawDelta:   []byte{0x04, 0x01, 0x00, 0x00},
			baseOffset: 50,
			wantOffset: 52,
		},
		{
			name:       "copy out of bounds",
			rawDelta:   []byte{0x04, 0x04, 0x91, 0x02, 0x04},
			baseOffset: 50,
			wantOffset: 52,
		},
		{
			name:       "delta too short",
			rawDelta:   []byte{0x00, 0x00},
			baseOffset: 50,
			wantOffset: 50,
		},
	} {
		z, zErr := zlibstream.Deflate(tc.rawDelta, DefaultBinaryCompressionLevel)
		if zErr != nil {
			t.Fatalf("Deflate(%s): %v", tc.name, zErr)
		}
		lines := strings.Split(strings.TrimSuffix(base85.FormatLines(z), "\n"), "\n")
		hdr := "delta " + strconv.Itoa(len(tc.rawDelta))
		_, dErr := DecodeBinaryBody(hdr, lines, tc.baseOffset)
		var mErr *MalformedPatchError
		if !errors.Is(dErr, ErrMalformedPatch) || !errors.Is(dErr, delta.ErrInvalid) || !errors.As(dErr, &mErr) {
			t.Fatalf("%s: expected *MalformedPatchError wrapping delta.ErrInvalid, got %v", tc.name, dErr)
		}
		if mErr.Section != "binary_delta" || mErr.Offset != tc.wantOffset {
			t.Fatalf("%s: Section=%q Offset=%d, want Section=\"binary_delta\" Offset=%d", tc.name, mErr.Section, mErr.Offset, tc.wantOffset)
		}
	}
}

func TestBinaryPatchLiteralAndDeltaChoice(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-binary-bodies",
		"REQ-patch-binary-choice",
		"REQ-patch-binary-length",
		"REQ-patch-binary-delta",
		"REQ-patch-binary-compression",
		"REQ-patch-compression-config",
		"REQ-patch-read-binary",
	)

	if err := ValidateCompressionLevel(-2); !errors.Is(err, ErrInvalidPatchOptions) {
		t.Fatalf("expected ErrInvalidPatchOptions for level -2, got %v", err)
	}
	if err := ValidateCompressionLevel(10); !errors.Is(err, ErrInvalidPatchOptions) {
		t.Fatalf("expected ErrInvalidPatchOptions for level 10, got %v", err)
	}

	// Small binary change: literal is smaller than delta.
	smallOld := []byte{0x00, 0x01, 0x02, 0x03}
	smallNew := []byte{0x00, 0x01, 0x02, 0x04}
	bpSmall, err := BuildBinaryPatch(smallOld, smallNew, DefaultBinaryCompressionLevel)
	if err != nil {
		t.Fatal(err)
	}
	if bpSmall.Forward.Kind != BinaryKindLiteral || bpSmall.Reverse.Kind != BinaryKindLiteral {
		t.Fatalf("expected literal bodies for small inputs, got %v / %v", bpSmall.Forward.Kind, bpSmall.Reverse.Kind)
	}

	// Large shared binary block with a small modification: delta is smaller than literal.
	largeOld := make([]byte, 4096)
	for i := range largeOld {
		largeOld[i] = byte((i*31 + 7) & 0xff)
	}
	largeNew := bytes.Clone(largeOld)
	copy(largeNew[2000:], []byte("modified-binary-payload\x00"))

	bpLarge, err := BuildBinaryPatch(largeOld, largeNew, DefaultBinaryCompressionLevel)
	if err != nil {
		t.Fatal(err)
	}
	if bpLarge.Forward.Kind != BinaryKindDelta || bpLarge.Reverse.Kind != BinaryKindDelta {
		t.Fatalf("expected delta bodies for large shared inputs, got %v / %v", bpLarge.Forward.Kind, bpLarge.Reverse.Kind)
	}
	if bpLarge.Forward.DeclaredSize != uint64(len(bpLarge.Forward.Data)) {
		t.Fatalf("delta header DeclaredSize %d != len(Data) %d", bpLarge.Forward.DeclaredSize, len(bpLarge.Forward.Data))
	}

	// Verify that applying the forward delta to largeOld reconstructs largeNew,
	// and applying the reverse delta to largeNew reconstructs largeOld.
	reconstructedNew, err := delta.Apply(largeOld, bpLarge.Forward.Data, 0, uint64(len(largeNew)))
	if err != nil || !bytes.Equal(reconstructedNew, largeNew) {
		t.Fatalf("forward delta reconstruction failed: %v", err)
	}
	reconstructedOld, err := delta.Apply(largeNew, bpLarge.Reverse.Data, 0, uint64(len(largeOld)))
	if err != nil || !bytes.Equal(reconstructedOld, largeOld) {
		t.Fatalf("reverse delta reconstruction failed: %v", err)
	}

	formatted, err := FormatBinaryPatch(bpLarge, DefaultBinaryCompressionLevel, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(formatted, "GIT binary patch\ndelta ") {
		t.Fatalf("unexpected formatted binary patch:\n%s", formatted)
	}
}

func TestPropertyBinaryPatchRoundTrip(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-base85",
		"REQ-patch-binary-compression",
		"REQ-patch-read-binary",
	)

	rapid.Check(t, func(rt *rapid.T) {
		oldBytes := rapid.SliceOfN(rapid.Byte(), 0, 512).Draw(rt, "oldBytes")
		newBytes := rapid.SliceOfN(rapid.Byte(), 0, 512).Draw(rt, "newBytes")
		level := rapid.IntRange(-1, 9).Draw(rt, "level")

		bp, err := BuildBinaryPatch(oldBytes, newBytes, level)
		if err != nil {
			rt.Fatalf("BuildBinaryPatch(level=%d): %v", level, err)
		}
		formatted, err := FormatBinaryPatch(bp, level, false)
		if err != nil {
			rt.Fatalf("FormatBinaryPatch: %v", err)
		}
		sections := strings.Split(strings.TrimPrefix(formatted, "GIT binary patch\n"), "\n\n")
		if len(sections) < 2 {
			rt.Fatalf("unexpected formatted sections: %q", formatted)
		}
		fwdLines := strings.Split(sections[0], "\n")
		var fwdB85 []string
		if len(fwdLines) > 1 && fwdLines[1] != "" {
			fwdB85 = fwdLines[1:]
		}
		decodedFwd, err := DecodeBinaryBody(fwdLines[0], fwdB85, 0)
		if err != nil {
			rt.Fatalf("DecodeBinaryBody(forward): %v", err)
		}
		gotNew, err := ApplyBinaryBody(oldBytes, decodedFwd)
		if err != nil || !bytes.Equal(gotNew, newBytes) {
			rt.Fatalf("ApplyBinaryBody(forward) mismatch: err=%v", err)
		}

		revLines := strings.Split(sections[1], "\n")
		var revB85 []string
		if len(revLines) > 1 && revLines[1] != "" {
			revB85 = revLines[1:]
		}
		decodedRev, err := DecodeBinaryBody(revLines[0], revB85, 0)
		if err != nil {
			rt.Fatalf("DecodeBinaryBody(reverse): %v", err)
		}
		gotOld, err := ApplyBinaryBody(newBytes, decodedRev)
		if err != nil || !bytes.Equal(gotOld, oldBytes) {
			rt.Fatalf("ApplyBinaryBody(reverse) mismatch: err=%v", err)
		}
	})
}
