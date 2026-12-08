package quote_test

import (
	"errors"
	"testing"

	"github.com/greatliontech/git-go/lib/quote"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestCStyleDeterministicCases(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-patch-quoting", "REQ-patch-read-ordinary")

	cases := []struct {
		name      string
		in        string
		quotePath bool
		needs     bool
		body      string
		quoted    string
		always    string
	}{
		{
			name:      "empty",
			in:        "",
			quotePath: true,
			needs:     false,
			body:      "",
			quoted:    "",
			always:    `""`,
		},
		{
			name:      "plain_ascii_with_spaces",
			in:        "dir/file name.txt",
			quotePath: true,
			needs:     false,
			body:      "dir/file name.txt",
			quoted:    "dir/file name.txt",
			always:    `"dir/file name.txt"`,
		},
		{
			name:      "named_control_and_punctuation_escapes",
			in:        "\a\b\t\n\v\f\r\"\\",
			quotePath: false,
			needs:     true,
			body:      `\a\b\t\n\v\f\r\"\\`,
			quoted:    `"\a\b\t\n\v\f\r\"\\"`,
			always:    `"\a\b\t\n\v\f\r\"\\"`,
		},
		{
			name:      "octal_low_controls_and_del",
			in:        "\x00\x01\x06\x0e\x1f\x7f",
			quotePath: false,
			needs:     true,
			body:      `\000\001\006\016\037\177`,
			quoted:    `"\000\001\006\016\037\177"`,
			always:    `"\000\001\006\016\037\177"`,
		},
		{
			name:      "utf8_quoted_when_quotePath_true",
			in:        "caf\xc3\xa9",
			quotePath: true,
			needs:     true,
			body:      `caf\303\251`,
			quoted:    `"caf\303\251"`,
			always:    `"caf\303\251"`,
		},
		{
			name:      "utf8_verbatim_when_quotePath_false",
			in:        "caf\xc3\xa9",
			quotePath: false,
			needs:     false,
			body:      "caf\xc3\xa9",
			quoted:    "caf\xc3\xa9",
			always:    "\"caf\xc3\xa9\"",
		},
		{
			name:      "high_byte_0xff",
			in:        "\xff",
			quotePath: true,
			needs:     true,
			body:      `\377`,
			quoted:    `"\377"`,
			always:    `"\377"`,
		},
	}

	for _, tc := range cases {
		if got := quote.NeedsCStyle(tc.in, tc.quotePath); got != tc.needs {
			t.Fatalf("%s: NeedsCStyle = %v, want %v", tc.name, got, tc.needs)
		}
		if got := quote.CStyleBody(tc.in, tc.quotePath); got != tc.body {
			t.Fatalf("%s: CStyleBody = %q, want %q", tc.name, got, tc.body)
		}
		if got := quote.CStyle(tc.in, tc.quotePath); got != tc.quoted {
			t.Fatalf("%s: CStyle = %q, want %q", tc.name, got, tc.quoted)
		}
		if got := quote.CStyleAlways(tc.in, tc.quotePath); got != tc.always {
			t.Fatalf("%s: CStyleAlways = %q, want %q", tc.name, got, tc.always)
		}

		unq, rest, err := quote.UnquoteCStyle(tc.always + "\ttrailing")
		if err != nil {
			t.Fatalf("%s: UnquoteCStyle(%q): %v", tc.name, tc.always, err)
		}
		if unq != tc.in || rest != "\ttrailing" {
			t.Fatalf("%s: UnquoteCStyle = (%q, %q), want (%q, \"\\ttrailing\")", tc.name, unq, rest, tc.in)
		}
	}
}

func TestTwoCStylePreservesLeadingSlashAndQuotesWhenEitherSideNeedsIt(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-patch-quoting", "REQ-patch-prefix")

	// Neither side requires quoting; leading '/' in path is NOT stripped.
	if got := quote.TwoCStyle("a/", "/sub/file.txt", true); got != "a//sub/file.txt" {
		t.Fatalf("TwoCStyle plain with leading slash = %q, want %q", got, "a//sub/file.txt")
	}

	// Prefix requires quoting, path does not.
	if got := quote.TwoCStyle("a\tb/", "file.txt", true); got != `"a\tb/file.txt"` {
		t.Fatalf("TwoCStyle quoted prefix = %q, want %q", got, `"a\tb/file.txt"`)
	}

	// Path requires quoting, prefix does not.
	if got := quote.TwoCStyle("a/", "/line\nbreak", true); got != `"a//line\nbreak"` {
		t.Fatalf("TwoCStyle quoted path = %q, want %q", got, `"a//line\nbreak"`)
	}
}

func TestUnquoteCStyleErrors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-patch-quoting", "REQ-patch-read-ordinary", "REQ-patch-read-invalid")

	badInputs := []struct {
		name       string
		input      string
		wantOffset int
	}{
		{"empty", "", 0},
		{"missing_open_quote", "abc", 0},
		{"unterminated_plain", `"abc`, 4},
		{"unterminated_backslash", `"abc\`, 4},
		{"unknown_escape", `"\x41"`, 1},
		{"octal_overflow_400", `"\400"`, 1},
		{"octal_overflow_777", `"\777"`, 1},
		{"short_octal_closed_after_1_digit", `"\0"`, 3},
		{"short_octal_closed_after_2_digits", `"\01"`, 4},
		{"truncated_octal_eof_after_1_digit", `"\0`, 1},
		{"truncated_octal_eof_after_2_digits", `"\01`, 1},
		{"bad_second_octal_digit", `"\080"`, 3},
		{"bad_third_octal_digit", `"\078"`, 4},
	}

	for _, tc := range badInputs {
		unq, rest, err := quote.UnquoteCStyle(tc.input)
		if !errors.Is(err, quote.ErrInvalidQuoted) {
			t.Fatalf("%s (%q): err = %v, want ErrInvalidQuoted", tc.name, tc.input, err)
		}
		if unq != "" || rest != "" {
			t.Fatalf("%s (%q): got (%q, %q), want empty strings on error", tc.name, tc.input, unq, rest)
		}
		var synErr *quote.SyntaxError
		if !errors.As(err, &synErr) || synErr.Offset != tc.wantOffset {
			t.Fatalf("%s (%q): SyntaxError = %+v, want Offset=%d", tc.name, tc.input, synErr, tc.wantOffset)
		}
	}
}

func TestRapidCStyleRoundTrip(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-patch-quoting", "REQ-patch-read-ordinary")

	rapid.Check(t, func(t *rapid.T) {
		raw := string(rapid.SliceOf(rapid.Byte()).Draw(t, "raw"))
		suffix := string(rapid.SliceOf(rapid.Byte()).Draw(t, "suffix"))
		quotePath := rapid.Bool().Draw(t, "quotePath")

		always := quote.CStyleAlways(raw, quotePath)
		got, rest, err := quote.UnquoteCStyle(always + suffix)
		if err != nil {
			t.Fatalf("UnquoteCStyle(CStyleAlways(%x, %v)): %v", raw, quotePath, err)
		}
		if got != raw || rest != suffix {
			t.Fatalf("round-trip mismatch: got=(%x, %x), want=(%x, %x)", got, rest, raw, suffix)
		}

		cond := quote.CStyle(raw, quotePath)
		if quote.NeedsCStyle(raw, quotePath) {
			if cond != always {
				t.Fatalf("CStyle(%x) = %q != CStyleAlways = %q", raw, cond, always)
			}
			// When quotePath is true, output must be strictly printable 7-bit ASCII.
			if quotePath {
				for i := 0; i < len(cond); i++ {
					if cond[i] < 0x20 || cond[i] >= 0x7f {
						t.Fatalf("non-printable byte 0x%02x at %d in CStyle(%x, true) = %q", cond[i], i, raw, cond)
					}
				}
			}
		} else if cond != raw {
			t.Fatalf("CStyle(%x) modified input not needing quoting: %q", raw, cond)
		}

		prefix := string(rapid.SliceOf(rapid.Byte()).Draw(t, "prefix"))
		two := quote.TwoCStyle(prefix, raw, quotePath)
		if quote.NeedsCStyle(prefix, quotePath) || quote.NeedsCStyle(raw, quotePath) {
			gotTwo, twoRest, err := quote.UnquoteCStyle(two)
			if err != nil || twoRest != "" || gotTwo != prefix+raw {
				t.Fatalf("TwoCStyle round-trip failed: two=%q got=(%x, %q, %v) want=%x", two, gotTwo, twoRest, err, prefix+raw)
			}
		} else if two != prefix+raw {
			t.Fatalf("TwoCStyle plain = %q, want %q", two, prefix+raw)
		}
	})
}
