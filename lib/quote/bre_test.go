package quote_test

import (
	"testing"

	"github.com/greatliontech/git-go/lib/quote"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestBasicRegexQuote(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-tree-compare-search-needle")

	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"plain", "plain"},
		{"^start", `\^start`},
		{"*lead", "*lead"},
		{"^*both", `\^\*both`},
		{"^**two", `\^\*\*two`},
		{"$", `\$`},
		{"$$", `$\$`},
		{"^$", `\^\$`},
		{"^*$", `\^\*\$`},
		{"a*b.c[d]\\e$f$", `a\*b\.c\[d]\\e$f\$`},
	}
	for _, tc := range cases {
		if got := quote.BasicRegexQuote(tc.in); got != tc.want {
			t.Fatalf("BasicRegexQuote(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// decodeBasicRegexQuoted inverts BasicRegexQuote's POSIX BRE literal quoting
// grammar back into the original byte string, verifying that every BRE
// metacharacter is escaped where special and no BRE special escapes (\(, \),
// \{, \}, \1..\9) are emitted.
func decodeBasicRegexQuoted(t *rapid.T, bre string) string {
	var out []byte
	atStart := true
	for i := 0; i < len(bre); i++ {
		c := bre[i]
		if c == '\\' {
			if i+1 >= len(bre) {
				t.Fatalf("dangling trailing backslash in %q", bre)
			}
			i++
			next := bre[i]
			switch next {
			case '(', ')', '{', '}', '1', '2', '3', '4', '5', '6', '7', '8', '9':
				t.Fatalf("unexpected BRE special escape \\%c in %q", next, bre)
			}
			atStart = false
			out = append(out, next)
			continue
		}
		switch c {
		case '^':
			if atStart {
				t.Fatalf("unescaped leading '^' anchor in %q", bre)
			}
		case '$':
			if i == len(bre)-1 {
				t.Fatalf("unescaped trailing '$' anchor in %q", bre)
			}
		case '*':
			if !atStart {
				t.Fatalf("unescaped non-initial '*' at %d in %q", i, bre)
			}
		case '.', '[':
			t.Fatalf("unescaped BRE metacharacter %q at %d in %q", c, i, bre)
		}
		atStart = false
		out = append(out, c)
	}
	return string(out)
}

func TestRapidBasicRegexQuoteRoundTrip(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-tree-compare-search-needle")

	rapid.Check(t, func(rt *rapid.T) {
		raw := string(rapid.SliceOfN(rapid.Byte(), 0, 48).Draw(rt, "raw"))
		quoted := quote.BasicRegexQuote(raw)
		decoded := decodeBasicRegexQuoted(rt, quoted)
		if decoded != raw {
			rt.Fatalf("BasicRegexQuote(%q) = %q decoded to %q", raw, quoted, decoded)
		}
	})
}
