package whitespace_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/whitespace"
	"pgregory.net/rapid"
)

func TestStripspaceAndComments(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		in      string
		comment string
		want    string
	}{
		{"empty", "", "", ""},
		{"all spaces and newlines", "  \t\r\n\n \t \r\n", "", ""},
		{"single line without trailing newline", "subject", "", "subject\n"},
		{"leading and trailing blank lines stripped", "\n\n  \nfirst  \t\r\nsecond\t\n\n  \n", "", "first\nsecond\n"},
		{"interior blank lines collapsed to one", "para 1\n\n\n  \t\r\npara 2\n", "", "para 1\n\npara 2\n"},
		{"comment lines dropped without fabricating blank separator", "title\n# comment 1\n# comment 2\nbody\n", "#", "title\nbody\n"},
		{"comment between blank lines preserves single blank line", "title\n\n# comment\n\nbody\n", "#", "title\n\nbody\n"},
		{"multi-byte comment prefix", "// header\nkeep\n// drop\n", "//", "keep\n"},
		{"comment-only input becomes empty", "# only\n# comments\n", "#", ""},
		{"non-ASCII vertical tab and form feed preserved as content", "a\vb\fc \t\n", "", "a\vb\fc\n"},
	}

	for _, tc := range cases {
		var got []byte
		if tc.comment == "" {
			got = whitespace.Stripspace([]byte(tc.in))
		} else {
			got = whitespace.StripspaceComments([]byte(tc.in), tc.comment)
		}
		if string(got) != tc.want {
			t.Fatalf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}

	rapid.Check(t, func(rt *rapid.T) {
		raw := rapid.SliceOfN(rapid.SampledFrom([]byte{'a', 'b', '#', ' ', '\t', '\r', '\n'}), 0, 128).Draw(rt, "raw")
		comment := rapid.SampledFrom([]string{"", "#", "//"}).Draw(rt, "comment")

		once := whitespace.StripspaceComments(raw, comment)
		twice := whitespace.StripspaceComments(once, comment)
		if !bytes.Equal(once, twice) {
			rt.Fatalf("StripspaceComments not idempotent: once=%q twice=%q", once, twice)
		}
		if len(once) > 0 {
			if once[0] == '\n' {
				rt.Fatalf("leading blank line retained: %q", once)
			}
			if once[len(once)-1] != '\n' {
				rt.Fatalf("missing trailing newline: %q", once)
			}
			if len(once) >= 2 && once[len(once)-2] == '\n' {
				rt.Fatalf("trailing blank line retained: %q", once)
			}
			if bytes.Contains(once, []byte("\n\n\n")) {
				rt.Fatalf("consecutive blank lines retained: %q", once)
			}
			for _, line := range strings.Split(strings.TrimSuffix(string(once), "\n"), "\n") {
				if strings.HasSuffix(line, " ") || strings.HasSuffix(line, "\t") || strings.HasSuffix(line, "\r") {
					rt.Fatalf("trailing line whitespace retained: %q", line)
				}
				if comment != "" && strings.HasPrefix(line, comment) {
					rt.Fatalf("comment line retained: %q", line)
				}
			}
		}
	})
}
