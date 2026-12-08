package static_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport/static"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type panicOnReadReader struct{}

func (panicOnReadReader) Read([]byte) (int, error) {
	panic("unexpected Read after preflight failure or cancellation")
}

func TestDecodeInfoPacksGrammarBoundsAndPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-info-packs-decode",
		"REQ-repository-directory-static-decode-endings",
	)

	ctx := context.Background()
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	// Invalid format and negative bounds fail ahead of cancellation without reading r.
	if _, err := static.DecodeInfoPacks(cancelledCtx, object.FormatUnset, panicOnReadReader{}, static.DefaultDecodeBounds()); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("DecodeInfoPacks(FormatUnset) = %v, want ErrInvalidID", err)
	}
	for _, bad := range []static.DecodeBounds{
		{MaxBytes: -1, MaxLines: 10, MaxRecords: 10},
		{MaxBytes: 10, MaxLines: -1, MaxRecords: 10},
		{MaxBytes: 10, MaxLines: 10, MaxRecords: -1},
	} {
		if _, err := static.DecodeInfoPacks(cancelledCtx, object.SHA1, panicOnReadReader{}, bad); !errors.Is(err, static.ErrInvalidOptions) {
			t.Fatalf("DecodeInfoPacks(%+v) = %v, want ErrInvalidOptions ahead of cancellation", bad, err)
		}
	}

	// Valid options with cancelled context return ctx.Err() without reading r.
	if _, err := static.DecodeInfoPacks(cancelledCtx, object.SHA1, panicOnReadReader{}, static.DefaultDecodeBounds()); !errors.Is(err, context.Canceled) {
		t.Fatalf("DecodeInfoPacks(cancelledCtx) = %v, want context.Canceled", err)
	}

	// Empty input succeeds even under zero bounds.
	zeroPacks, err := static.DecodeInfoPacks(ctx, object.SHA1, bytes.NewReader(nil), static.DecodeBounds{})
	if err != nil || len(zeroPacks) != 0 {
		t.Fatalf("DecodeInfoPacks(empty, zero bounds) = (%v, %v), want ([], nil)", zeroPacks, err)
	}

	// Mixed hex case, unrecognized lines ignored, null checksum ignored,
	// first-seen distinct order retained, writer's final blank line and
	// unterminated final record accepted.
	idA, _ := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{0x1a}, 20))
	idB, _ := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{0x2b}, 20))
	idC, _ := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{0x3c}, 20))
	nullID, _ := object.SHA1.NullID()
	sha256ID, _ := object.IDFromRawBytes(object.SHA256, bytes.Repeat([]byte{0x4d}, 32))

	wire := strings.Join([]string{
		"",
		"D 0",
		"T 0 deadbeef",
		"# comment line",
		"P pack-" + strings.ToUpper(idB.String()) + ".pack",
		"P pack-" + nullID.String() + ".pack",
		"P pack-" + sha256ID.String() + ".pack",
		"P pack-short.pack",
		"P pack-" + idA.String() + ".pack",
		"P pack-" + idB.String() + ".pack",                  // duplicate: first-seen position retained
		"P pack-" + strings.ToUpper(idC.String()) + ".pack", // no trailing LF!
	}, "\n")

	got, err := static.DecodeInfoPacks(ctx, object.SHA1, strings.NewReader(wire), static.DefaultDecodeBounds())
	if err != nil {
		t.Fatalf("DecodeInfoPacks: %v", err)
	}
	want := []string{
		"pack-" + idB.String() + ".pack",
		"pack-" + idA.String() + ".pack",
		"pack-" + idC.String() + ".pack",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("DecodeInfoPacks = %v, want %v", got, want)
	}

	// Writer's trailing blank line from FormatInfoPacks is accepted.
	formatted := static.FormatInfoPacks(want)
	gotFormatted, err := static.DecodeInfoPacks(ctx, object.SHA1, bytes.NewReader(formatted), static.DefaultDecodeBounds())
	if err != nil || !slices.Equal(gotFormatted, want) {
		t.Fatalf("DecodeInfoPacks(FormatInfoPacks) = (%v, %v), want (%v, nil)", gotFormatted, err, want)
	}

	// Bound exhaustion -> ErrCorrupt.
	if _, err := static.DecodeInfoPacks(ctx, object.SHA1, bytes.NewReader(formatted), static.DecodeBounds{MaxBytes: int64(len(formatted) - 1), MaxLines: 100, MaxRecords: 100}); !errors.Is(err, static.ErrCorrupt) {
		t.Fatalf("expected MaxBytes exhaustion ErrCorrupt, got %v", err)
	}
	if _, err := static.DecodeInfoPacks(ctx, object.SHA1, bytes.NewReader(formatted), static.DecodeBounds{MaxBytes: 4096, MaxLines: 2, MaxRecords: 100}); !errors.Is(err, static.ErrCorrupt) {
		t.Fatalf("expected MaxLines exhaustion ErrCorrupt, got %v", err)
	}
	if _, err := static.DecodeInfoPacks(ctx, object.SHA1, bytes.NewReader(formatted), static.DecodeBounds{MaxBytes: 4096, MaxLines: 100, MaxRecords: 2}); !errors.Is(err, static.ErrCorrupt) {
		t.Fatalf("expected MaxRecords exhaustion ErrCorrupt, got %v", err)
	}

	// Reader error propagated.
	if _, err := static.DecodeInfoPacks(ctx, object.SHA1, errReader{err: io.ErrUnexpectedEOF}, static.DefaultDecodeBounds()); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("DecodeInfoPacks(errReader) = %v, want io.ErrUnexpectedEOF", err)
	}
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

func TestLocalInfoPacksParseOrderAndFormat(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-repository-directory-info-packs-decode")

	raw := []byte("P sub\\pack-2222.pack\r\nP dir/pack-1111.pack\nP pack-2222.pack\n\n")
	names, preserve := static.ParseLocalInfoPacks(raw)
	if !preserve || !slices.Equal(names, []string{"pack-1111.pack", "pack-2222.pack"}) {
		t.Fatalf("ParseLocalInfoPacks = (%v, %v), want ([pack-1111.pack pack-2222.pack], true)", names, preserve)
	}

	for _, legacy := range []string{"D 0\nP pack-zzzz.pack\n", "T 0 1111\nP pack-zzzz.pack\n"} {
		if _, ok := static.ParseLocalInfoPacks([]byte(legacy)); ok {
			t.Fatalf("expected preserveOrder=false for %q", legacy)
		}
		got := static.OrderInfoPacks([]byte(legacy), true, []string{"pack-zzzz.pack", "pack-aaaa.pack"})
		if !slices.Equal(got, []string{"pack-aaaa.pack", "pack-zzzz.pack"}) {
			t.Fatalf("OrderInfoPacks(legacy) = %v, want lexical order", got)
		}
	}

	oldFormatted := static.FormatInfoPacks([]string{"pack-cccc.pack", "pack-aaaa.pack"})
	ordered := static.OrderInfoPacks(oldFormatted, true, []string{"pack-bbbb.pack", "pack-cccc.pack", "pack-dddd.pack"})
	if !slices.Equal(ordered, []string{"pack-cccc.pack", "pack-bbbb.pack", "pack-dddd.pack"}) {
		t.Fatalf("OrderInfoPacks = %v, want [pack-cccc.pack pack-bbbb.pack pack-dddd.pack]", ordered)
	}
}

func TestRapidDecodeAndFormatInfoPacksRoundTrip(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-info-packs-decode",
		"REQ-repository-directory-static-decode-endings",
	)

	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		n := rapid.IntRange(0, 12).Draw(rt, "n")

		var (
			lines     []string
			wantFirst []string
			seen      = make(map[string]bool)
		)
		for i := range n {
			if rapid.Bool().Draw(rt, fmt.Sprintf("noise_%d", i)) {
				noise := rapid.SampledFrom([]string{"", "D 0", "T 0 1234", "# ignored", "P not-a-pack"}).Draw(rt, fmt.Sprintf("noise_line_%d", i))
				lines = append(lines, noise)
			}
			raw := rapid.SliceOfN(rapid.Byte(), format.RawSize(), format.RawSize()).Draw(rt, fmt.Sprintf("id_%d", i))
			raw[0] |= 1
			id, err := object.IDFromRawBytes(format, raw)
			if err != nil {
				rt.Fatal(err)
			}
			hexStr := id.String()
			if rapid.Bool().Draw(rt, fmt.Sprintf("upper_%d", i)) {
				hexStr = strings.ToUpper(hexStr)
			}
			lines = append(lines, "P pack-"+hexStr+".pack")
			norm := "pack-" + id.String() + ".pack"
			if !seen[norm] {
				seen[norm] = true
				wantFirst = append(wantFirst, norm)
			}
		}

		payload := strings.Join(lines, "\n")
		if rapid.Bool().Draw(rt, "trailing_lf") && len(lines) > 0 {
			payload += "\n"
		}
		if rapid.Bool().Draw(rt, "writer_blank_line") {
			payload += "\n"
		}

		got, err := static.DecodeInfoPacks(ctx, format, strings.NewReader(payload), static.DefaultDecodeBounds())
		if err != nil {
			rt.Fatalf("DecodeInfoPacks failed: %v", err)
		}
		if !slices.Equal(got, wantFirst) {
			rt.Fatalf("DecodeInfoPacks = %v, want %v", got, wantFirst)
		}

		// Round-trip through FormatInfoPacks -> DecodeInfoPacks and OrderInfoPacks.
		formatted := static.FormatInfoPacks(wantFirst)
		roundTripped, err := static.DecodeInfoPacks(ctx, format, bytes.NewReader(formatted), static.DefaultDecodeBounds())
		if err != nil || !slices.Equal(roundTripped, wantFirst) {
			rt.Fatalf("FormatInfoPacks -> DecodeInfoPacks = (%v, %v), want (%v, nil)", roundTripped, err, wantFirst)
		}
		reordered := static.OrderInfoPacks(formatted, true, wantFirst)
		if !slices.Equal(reordered, wantFirst) {
			rt.Fatalf("OrderInfoPacks idempotence = %v, want %v", reordered, wantFirst)
		}
	})
}
