package quote_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/quote"
	"pgregory.net/rapid"
)

func TestSQQuoteDeterministicCases(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in     string
		quoted string
		pretty string
	}{
		{"", "''", "''"},
		{"name", "'name'", "name"},
		{"a b", "'a b'", "'a b'"},
		{"a'b", `'a'\''b'`, `'a'\''b'`},
		{"a!b", `'a'\!'b'`, `'a'\!'b'`},
		{"'!", `''\'''\!''`, `''\'''\!''`},
		{"AZaz09+,-./:=@_^", "'AZaz09+,-./:=@_^'", "AZaz09+,-./:=@_^"},
		{"~user", "'~user'", "'~user'"},
	}

	for _, tc := range cases {
		if got := quote.SQQuote(tc.in); got != tc.quoted {
			t.Fatalf("SQQuote(%q) = %q, want %q", tc.in, got, tc.quoted)
		}
		if got := quote.SQQuotePretty(tc.in); got != tc.pretty {
			t.Fatalf("SQQuotePretty(%q) = %q, want %q", tc.in, got, tc.pretty)
		}
		deq, err := quote.SQDequote(tc.quoted)
		if err != nil || deq != tc.in {
			t.Fatalf("SQDequote(%q) = (%q, %v), want (%q, nil)", tc.quoted, deq, err, tc.in)
		}
	}

	if got := quote.SQQuoteArgvPretty(nil); got != "" {
		t.Fatalf("SQQuoteArgvPretty(nil) = %q, want empty", got)
	}
	argv := []string{"git", "", "--ref=refs/heads/main@^_1.0+a,b", "--pretty=format:%H", "hello world", "a!b'c"}
	wantArgv := "git '' --ref=refs/heads/main@^_1.0+a,b '--pretty=format:%H' 'hello world' 'a'\\!'b'\\''c'"
	if got := quote.SQQuoteArgvPretty(argv); got != wantArgv {
		t.Fatalf("SQQuoteArgvPretty = %q, want %q", got, wantArgv)
	}
}

func TestSQDequoteStepSplitAndErrors(t *testing.T) {
	t.Parallel()

	// Empty input to SQDequoteSplit returns (nil, nil).
	splitEmpty, err := quote.SQDequoteSplit("")
	if err != nil || splitEmpty != nil {
		t.Fatalf("SQDequoteSplit(\"\") = (%v, %v), want (nil, nil)", splitEmpty, err)
	}

	// Mixed ASCII whitespace separators (' ', '\t', '\n', '\r', '\v', '\f').
	joined := "'one' \t\n\r\v\f 'two'\\''s'\t'three'\\!'!'"
	gotTokens, err := quote.SQDequoteSplit(joined)
	if err != nil {
		t.Fatalf("SQDequoteSplit(%q): %v", joined, err)
	}
	wantTokens := []string{"one", "two's", "three!!"}
	if !slices.Equal(gotTokens, wantTokens) {
		t.Fatalf("SQDequoteSplit = %q, want %q", gotTokens, wantTokens)
	}

	// SQDequoteStep stops at closing quote when followed by non-\'/\! escape or text.
	stepVal, stepRest, err := quote.SQDequoteStep(`'alpha'\a'beta'`)
	if err != nil || stepVal != "alpha" || stepRest != `\a'beta'` {
		t.Fatalf("SQDequoteStep('alpha'\\a'beta') = (%q, %q, %v)", stepVal, stepRest, err)
	}

	badSingle := []struct {
		name  string
		input string
	}{
		{"empty", ""},
		{"unquoted", "plain"},
		{"unterminated", "'abc"},
		{"unterminated_after_escaped_sq", `'abc'\''`},
		{"backslash_a_outside_sq", `''\a''`},
		{"dangling_backslash_outside_sq", `'abc'\'`},
		{"adjacent_quotes_without_bs", `'abc''def'`},
		{"trailing_space", `'abc' `},
		{"trailing_text", `'abc'def`},
	}
	for _, tc := range badSingle {
		if _, err := quote.SQDequote(tc.input); !errors.Is(err, quote.ErrInvalidQuoted) {
			t.Fatalf("SQDequote %s (%q) err = %v, want ErrInvalidQuoted", tc.name, tc.input, err)
		}
	}

	badSplit := []struct {
		name       string
		input      string
		wantOffset int
	}{
		{"leading_space", " 'one'", 0},
		{"only_whitespace", " \t\n", 0},
		{"trailing_space", "'one' ", 6},
		{"trailing_tabs_newlines", "'one' 'two'\t\n", 13},
		{"missing_space_between_tokens", "'one''two'", 5},
		{"invalid_escape_outside_quotes", `'one'\a'two'`, 5},
		{"second_token_unquoted", "'one' two", 6},
		{"second_token_unterminated", "'one' 'two", 10},
	}
	for _, tc := range badSplit {
		tokens, err := quote.SQDequoteSplit(tc.input)
		if !errors.Is(err, quote.ErrInvalidQuoted) {
			t.Fatalf("SQDequoteSplit %s (%q) = (%v, %v), want ErrInvalidQuoted", tc.name, tc.input, tokens, err)
		}
		var synErr *quote.SyntaxError
		if !errors.As(err, &synErr) || synErr.Offset != tc.wantOffset {
			t.Fatalf("SQDequoteSplit %s (%q) SyntaxError = %+v, want Offset=%d", tc.name, tc.input, synErr, tc.wantOffset)
		}
	}
}

func TestRapidSQQuoteRoundTrip(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		s := string(rapid.SliceOf(rapid.Byte()).Draw(t, "s"))
		q := quote.SQQuote(s)

		got, err := quote.SQDequote(q)
		if err != nil {
			t.Fatalf("SQDequote(SQQuote(%x)): %v (quoted=%q)", s, err, q)
		}
		if got != s {
			t.Fatalf("SQDequote(SQQuote(%x)) = %x", s, got)
		}

		// SQQuotePretty either equals SQQuote(s) or returns s verbatim when non-empty safe ASCII.
		pretty := quote.SQQuotePretty(s)
		if pretty != q {
			if s == "" || pretty != s {
				t.Fatalf("SQQuotePretty(%x) = %q, expected %q or verbatim", s, pretty, q)
			}
		}
	})

	wsGen := rapid.SliceOfN(rapid.SampledFrom([]byte{' ', '\t', '\n', '\r', '\v', '\f'}), 1, 4)
	rapid.Check(t, func(t *rapid.T) {
		items := rapid.SliceOfN(rapid.SliceOf(rapid.Byte()), 1, 8).Draw(t, "items")
		want := make([]string, len(items))
		var sb strings.Builder
		for i, item := range items {
			if i > 0 {
				sb.Write(wsGen.Draw(t, "sep"))
			}
			want[i] = string(item)
			sb.WriteString(quote.SQQuote(want[i]))
		}

		got, err := quote.SQDequoteSplit(sb.String())
		if err != nil {
			t.Fatalf("SQDequoteSplit(%q): %v", sb.String(), err)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("SQDequoteSplit = %q, want %q", got, want)
		}
	})
}
