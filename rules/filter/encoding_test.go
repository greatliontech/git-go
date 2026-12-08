package filter_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/filter"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestUTFNameMatchingAndConverterOptions(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-encoding-selection",
		"REQ-content-filter-codec-names",
		"REQ-content-filter-codec-tables",
	)

	for _, u8 := range []string{"UTF-8", "utf-8", "UTF8", "utf8", "UtF-8"} {
		if !filter.IsUTF8Encoding(u8) {
			t.Fatalf("expected IsUTF8Encoding(%q) == true", u8)
		}
	}
	for _, nonU8 := range []string{"", "UTF--8", "UTF-16", "SHIFT-JIS", "ASCII"} {
		if filter.IsUTF8Encoding(nonU8) {
			t.Fatalf("expected IsUTF8Encoding(%q) == false", nonU8)
		}
	}
	if !filter.SameUTFEncoding("UTF-16BE", "utf16be") || !filter.SameUTFEncoding("utf-32le", "UTF32LE") {
		t.Fatal("SameUTFEncoding failed on valid hyphenless aliases")
	}
	if filter.SameUTFEncoding("SHIFT-JIS", "shift-jis") || filter.SameUTFEncoding("UTF-16", "UTF--16") {
		t.Fatal("SameUTFEncoding falsely matched non-UTF or double-hyphen names")
	}

	if filter.ByteOrderUnset.Valid() || filter.ByteOrder(9).Valid() {
		t.Fatal("ByteOrderUnset and out-of-domain ByteOrder must be invalid")
	}
	if filter.ByteOrderUnset.String() != "unset" ||
		filter.ByteOrderLittle.String() != "little-endian" ||
		filter.ByteOrderBig.String() != "big-endian" ||
		filter.ByteOrder(9).String() == "" {
		t.Fatal("unexpected ByteOrder.String() values")
	}
	if !filter.EncodeToUTF8.Valid() || filter.EncodeToUTF8.String() != "to-utf8" ||
		!filter.EncodeFromUTF8.Valid() || filter.EncodeFromUTF8.String() != "from-utf8" ||
		filter.EncodingDirection(0).Valid() || filter.EncodingDirection(9).String() == "" {
		t.Fatal("unexpected EncodingDirection Valid/String values")
	}
	if _, err := filter.NewUnicodeConverter(filter.ByteOrderUnset); !errors.Is(err, filter.ErrInvalidOptions) {
		t.Fatalf("NewUnicodeConverter(ByteOrderUnset) = %v, want ErrInvalidOptions", err)
	}
	var nilUnicode *filter.UnicodeConverter
	if nilUnicode.ByteOrder() != filter.ByteOrderUnset || nilUnicode.SupportsEncoding("UTF-8", filter.EncodeToUTF8) {
		t.Fatal("nil *UnicodeConverter should report unset ByteOrder and false SupportsEncoding")
	}
	if _, err := nilUnicode.ConvertEncoding(context.Background(), "UTF-8", filter.EncodeToUTF8, strings.NewReader("x")); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("nil *UnicodeConverter.ConvertEncoding = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := filter.DefaultUnicodeConverter().ConvertEncoding(context.Background(), "UTF-8", filter.EncodingDirection(0), strings.NewReader("x")); !errors.Is(err, filter.ErrInvalidOptions) {
		t.Fatalf("invalid EncodingDirection ConvertEncoding = %v, want ErrInvalidOptions", err)
	}
	if _, err := filter.DefaultUnicodeConverter().ConvertEncoding(context.Background(), "UTF-8", filter.EncodeToUTF8, nil); !errors.Is(err, filter.ErrInvalidOptions) {
		t.Fatalf("nil src ConvertEncoding = %v, want ErrInvalidOptions", err)
	}

	leConv := filter.DefaultUnicodeConverter()
	if leConv.ByteOrder() != filter.ByteOrderLittle {
		t.Fatalf("DefaultUnicodeConverter().ByteOrder() = %v, want little-endian", leConv.ByteOrder())
	}
	beConv, err := filter.NewUnicodeConverter(filter.ByteOrderBig)
	if err != nil || beConv.ByteOrder() != filter.ByteOrderBig {
		t.Fatalf("NewUnicodeConverter(Big) = (%v, %v)", beConv, err)
	}

	inNames := leConv.AcceptedNames(filter.EncodeToUTF8)
	outNames := leConv.AcceptedNames(filter.EncodeFromUTF8)
	wantInNames := []string{
		"UTF-8",
		"UTF-16",
		"UTF-16LE",
		"UTF-16BE",
		"UTF-16LE-BOM",
		"UTF-32",
		"UTF-32LE",
		"UTF-32BE",
	}
	wantOutNames := []string{
		"UTF-8",
		"UTF-16",
		"UTF-16LE",
		"UTF-16BE",
		"UTF-16LE-BOM",
		"UTF-16BE-BOM",
		"UTF-32",
		"UTF-32LE",
		"UTF-32BE",
	}
	if !slices.Equal(inNames, wantInNames) {
		t.Fatalf("AcceptedNames(EncodeToUTF8) = %v, want %v", inNames, wantInNames)
	}
	if !slices.Equal(outNames, wantOutNames) {
		t.Fatalf("AcceptedNames(EncodeFromUTF8) = %v, want %v", outNames, wantOutNames)
	}
	if badNames := leConv.AcceptedNames(filter.EncodingDirection(0)); badNames != nil {
		t.Fatalf("AcceptedNames(0) = %v, want nil", badNames)
	}
	if leConv.SupportsEncoding("UTF-16BE-BOM", filter.EncodeToUTF8) {
		t.Fatal("inbound UTF-16BE-BOM must not be supported")
	}
	if !leConv.SupportsEncoding("utf16be-bom", filter.EncodeFromUTF8) {
		t.Fatal("outbound utf16be-bom must be supported")
	}

	var nilChecker filter.RoundTripCheckerFunc
	if nilChecker.CheckRoundTrip("UTF-16") {
		t.Fatal("nil RoundTripCheckerFunc must return false")
	}
}

func TestUnicodeConverterCodecsAndBOMRules(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-codecs",
		"REQ-content-filter-encoding-inbound",
		"REQ-content-filter-encoding-outbound",
		"REQ-content-filter-encoding-empty",
		"REQ-content-filter-bom-required",
		"REQ-content-filter-bom-prohibited",
		"REQ-content-filter-bom-output",
		"REQ-content-filter-bom-explicit",
		"REQ-content-filter-bom-alias-input",
		"REQ-content-filter-encoding-error",
		"REQ-content-filter-codec-lifecycle",
	)

	ctx := context.Background()
	leConv := filter.DefaultUnicodeConverter()
	beConv, err := filter.NewUnicodeConverter(filter.ByteOrderBig)
	if err != nil {
		t.Fatal(err)
	}

	// Empty input produces empty output with no BOM check and no output BOM across all codecs.
	for _, codec := range leConv.AcceptedNames(filter.EncodeToUTF8) {
		rc, err := leConv.ConvertEncoding(ctx, codec, filter.EncodeToUTF8, bytes.NewReader(nil))
		if err != nil {
			t.Fatalf("empty inbound %s: %v", codec, err)
		}
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || len(got) != 0 {
			t.Fatalf("empty inbound %s = (%x, %v)", codec, got, err)
		}
	}
	for _, codec := range leConv.AcceptedNames(filter.EncodeFromUTF8) {
		rc, err := leConv.ConvertEncoding(ctx, codec, filter.EncodeFromUTF8, bytes.NewReader(nil))
		if err != nil {
			t.Fatalf("empty outbound %s: %v", codec, err)
		}
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || len(got) != 0 {
			t.Fatalf("empty outbound %s = (%x, %v)", codec, got, err)
		}
	}

	// Unavailable codec returns object.ErrCapabilityUnavailable.
	if _, err := leConv.ConvertEncoding(ctx, "UTF-16BE-BOM", filter.EncodeToUTF8, strings.NewReader("x")); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("inbound UTF-16BE-BOM = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := leConv.ConvertEncoding(ctx, "SHIFT-JIS", filter.EncodeToUTF8, strings.NewReader("x")); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("inbound SHIFT-JIS on UnicodeConverter = %v, want ErrCapabilityUnavailable", err)
	}

	// UTF-16LE-BOM inbound accepts BOM-less LE, BOM-prefixed LE, and BOM-prefixed BE!
	u16LEBOMCases := []struct {
		name string
		conv *filter.UnicodeConverter
		in   []byte
		want string
	}{
		{
			name: "no BOM on LE converter",
			conv: leConv,
			in:   []byte{0x41, 0x00, 0x3d, 0xd8, 0x80, 0xde}, // "A🚀"
			want: "A🚀",
		},
		{
			name: "no BOM on BE converter",
			conv: beConv,
			in:   []byte{0x00, 0x41},
			want: "A",
		},
		{
			name: "LE BOM stripped",
			conv: beConv,
			in:   []byte{0xff, 0xfe, 0x41, 0x00},
			want: "A",
		},
		{
			name: "BE BOM stripped",
			conv: leConv,
			in:   []byte{0xfe, 0xff, 0x00, 0x41},
			want: "A",
		},
	}
	for _, tc := range u16LEBOMCases {
		rc, err := tc.conv.ConvertEncoding(ctx, "UTF-16LE-BOM", filter.EncodeToUTF8, bytes.NewReader(tc.in))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || string(got) != tc.want {
			t.Fatalf("%s: got (%q, %v), want %q", tc.name, got, err, tc.want)
		}
	}

	// Outbound BOM rules:
	// - UTF-16 uses converter's ByteOrder with BOM
	// - UTF-16LE / UTF-16BE omit BOM
	// - UTF-16LE-BOM / UTF-16BE-BOM emit matching BOM
	// - UTF-32 uses converter's ByteOrder with 4-byte BOM
	// - UTF-32LE / UTF-32BE omit BOM
	sampleText := "A\ufffd𐍈"
	outExpect := []struct {
		conv  *filter.UnicodeConverter
		codec string
		want  []byte
	}{
		{leConv, "UTF-16", []byte{0xff, 0xfe, 0x41, 0x00, 0xfd, 0xff, 0x00, 0xd8, 0x48, 0xdf}},
		{beConv, "UTF-16", []byte{0xfe, 0xff, 0x00, 0x41, 0xff, 0xfd, 0xd8, 0x00, 0xdf, 0x48}},
		{leConv, "UTF-16LE", []byte{0x41, 0x00, 0xfd, 0xff, 0x00, 0xd8, 0x48, 0xdf}},
		{leConv, "UTF-16BE", []byte{0x00, 0x41, 0xff, 0xfd, 0xd8, 0x00, 0xdf, 0x48}},
		{beConv, "UTF-16LE-BOM", []byte{0xff, 0xfe, 0x41, 0x00, 0xfd, 0xff, 0x00, 0xd8, 0x48, 0xdf}},
		{leConv, "UTF-16BE-BOM", []byte{0xfe, 0xff, 0x00, 0x41, 0xff, 0xfd, 0xd8, 0x00, 0xdf, 0x48}},
		{leConv, "UTF-32", []byte{0xff, 0xfe, 0x00, 0x00, 0x41, 0x00, 0x00, 0x00, 0xfd, 0xff, 0x00, 0x00, 0x48, 0x03, 0x01, 0x00}},
		{beConv, "UTF-32", []byte{0x00, 0x00, 0xfe, 0xff, 0x00, 0x00, 0x00, 0x41, 0x00, 0x00, 0xff, 0xfd, 0x00, 0x01, 0x03, 0x48}},
		{leConv, "UTF-32LE", []byte{0x41, 0x00, 0x00, 0x00, 0xfd, 0xff, 0x00, 0x00, 0x48, 0x03, 0x01, 0x00}},
		{leConv, "UTF-32BE", []byte{0x00, 0x00, 0x00, 0x41, 0x00, 0x00, 0xff, 0xfd, 0x00, 0x01, 0x03, 0x48}},
	}
	for _, tc := range outExpect {
		rc, err := tc.conv.ConvertEncoding(ctx, tc.codec, filter.EncodeFromUTF8, strings.NewReader(sampleText))
		if err != nil {
			t.Fatalf("outbound %s: %v", tc.codec, err)
		}
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || !bytes.Equal(got, tc.want) {
			t.Fatalf("outbound %s = (%x, %v), want %x", tc.codec, got, err, tc.want)
		}
	}

	// Required BOM, prohibited BOM, surrogate, alignment, and invalid UTF-8 failures.
	errCases := []struct {
		name  string
		codec string
		dir   filter.EncodingDirection
		data  []byte
	}{
		{"UTF-16 missing BOM", "UTF-16", filter.EncodeToUTF8, []byte{0x41, 0x00}},
		{"UTF-32 missing BOM (only 2-byte UTF-16 BOM)", "UTF-32", filter.EncodeToUTF8, []byte{0xff, 0xfe}},
		{"UTF-32 missing BOM (4 non-BOM bytes)", "UTF-32", filter.EncodeToUTF8, []byte{0x41, 0x00, 0x00, 0x00}},
		{"UTF-16LE prohibited LE BOM", "UTF-16LE", filter.EncodeToUTF8, []byte{0xff, 0xfe, 0x41, 0x00}},
		{"UTF-16LE prohibited BE BOM", "UTF-16LE", filter.EncodeToUTF8, []byte{0xfe, 0xff, 0x00, 0x41}},
		{"UTF-16BE prohibited LE BOM", "UTF-16BE", filter.EncodeToUTF8, []byte{0xff, 0xfe, 0x41, 0x00}},
		{"UTF-32LE prohibited LE BOM", "UTF-32LE", filter.EncodeToUTF8, []byte{0xff, 0xfe, 0x00, 0x00, 0x41, 0x00, 0x00, 0x00}},
		{"UTF-32BE prohibited BE BOM", "UTF-32BE", filter.EncodeToUTF8, []byte{0x00, 0x00, 0xfe, 0xff, 0x00, 0x00, 0x00, 0x41}},
		{"UTF-16 odd byte count", "UTF-16LE", filter.EncodeToUTF8, []byte{0x41, 0x00, 0x42}},
		{"UTF-16 unpaired high surrogate at end", "UTF-16LE", filter.EncodeToUTF8, []byte{0x00, 0xd8}},
		{"UTF-16 unpaired high surrogate before BMP", "UTF-16LE", filter.EncodeToUTF8, []byte{0x00, 0xd8, 0x41, 0x00}},
		{"UTF-16 unpaired low surrogate", "UTF-16LE", filter.EncodeToUTF8, []byte{0x00, 0xdc}},
		{"UTF-32 non-multiple of 4", "UTF-32LE", filter.EncodeToUTF8, []byte{0x41, 0x00, 0x00}},
		{"UTF-32 surrogate scalar", "UTF-32LE", filter.EncodeToUTF8, []byte{0x00, 0xd8, 0x00, 0x00}},
		{"UTF-32 scalar above 0x10FFFF", "UTF-32LE", filter.EncodeToUTF8, []byte{0x00, 0x00, 0x11, 0x00}},
		{"UTF-8 inbound invalid byte", "UTF-8", filter.EncodeToUTF8, []byte{0xff}},
		{"UTF-8 inbound UTF-8 surrogate", "UTF-8", filter.EncodeToUTF8, []byte{0xed, 0xa0, 0x80}},
		{"UTF-16 outbound invalid UTF-8 input", "UTF-16", filter.EncodeFromUTF8, []byte{0xc0, 0x80}},
	}
	for _, tc := range errCases {
		_, err := leConv.ConvertEncoding(ctx, tc.codec, tc.dir, bytes.NewReader(tc.data))
		if !errors.Is(err, filter.ErrEncodingFailure) {
			t.Fatalf("%s: got %v, want ErrEncodingFailure", tc.name, err)
		}
	}
}

func TestUnicodeConverterRoundTripRapid(t *testing.T) {
	t.Parallel()
	conv := filter.DefaultUnicodeConverter()
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		text := rapid.String().Draw(rt, "text")
		if !utf8.ValidString(text) {
			return
		}
		codec := rapid.SampledFrom([]string{
			"UTF-8", "utf16", "UTF-16LE", "UTF-16BE", "UTF-16LE-BOM", "UTF-32", "UTF-32LE", "UTF-32BE",
		}).Draw(rt, "codec")
		inChunk := rapid.IntRange(1, 13).Draw(rt, "inChunk")
		outChunk := rapid.IntRange(1, 13).Draw(rt, "outChunk")

		encRC, err := conv.ConvertEncoding(ctx, codec, filter.EncodeFromUTF8, newChunkedReader([]byte(text), inChunk))
		if err != nil {
			rt.Fatalf("EncodeFromUTF8(%s): %v", codec, err)
		}
		encoded, err := readInChunks(encRC, outChunk)
		if err != nil {
			rt.Fatalf("read encoded(%s): %v", codec, err)
		}
		_ = encRC.Close()

		decRC, err := conv.ConvertEncoding(ctx, codec, filter.EncodeToUTF8, newChunkedReader(encoded, outChunk))
		// Explicit-endian BOM-prohibited codecs (UTF-16LE/BE, UTF-32LE/BE) reject
		// inputs whose first encoded code unit equals a BOM (U+FEFF, or U+FFFE in UTF-16).
		firstRune, _ := utf8.DecodeRuneInString(text)
		prohibitedLeadingRune := len(text) > 0 && (((codec == "UTF-16LE" || codec == "UTF-16BE") && (firstRune == '\ufeff' || firstRune == '\ufffe')) ||
			((codec == "UTF-32LE" || codec == "UTF-32BE") && firstRune == '\ufeff'))
		if prohibitedLeadingRune {
			if !errors.Is(err, filter.ErrEncodingFailure) {
				rt.Fatalf("expected ErrEncodingFailure for leading %U in %s, got %v", firstRune, codec, err)
			}
			return
		}
		if err != nil {
			rt.Fatalf("EncodeToUTF8(%s): %v", codec, err)
		}
		decoded, err := readInChunks(decRC, inChunk)
		if err != nil {
			rt.Fatalf("read decoded(%s): %v", codec, err)
		}
		_ = decRC.Close()

		if string(decoded) != text {
			rt.Fatalf("codec %s roundtrip mismatch: got %q, want %q", codec, decoded, text)
		}
	})
}
