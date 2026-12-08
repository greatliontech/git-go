package multi_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object/multi"
	"pgregory.net/rapid"
)

func TestAlternatesCodecDeterministicCases(t *testing.T) {
	t.Parallel()

	if got := multi.ParseAlternates(nil); got != nil {
		t.Fatalf("ParseAlternates(nil) = %v, want nil", got)
	}
	if got := multi.FormatAlternates(nil); got != nil {
		t.Fatalf("FormatAlternates(nil) = %q, want nil", got)
	}
	if got := multi.FormatAlternates([]string{"", ""}); got != nil {
		t.Fatalf("FormatAlternates(all empty) = %q, want nil", got)
	}

	input := strings.Join([]string{
		"",
		"# leading comment",
		"/srv/git/shared.git/objects",
		"../../other/objects\r",
		"\"/srv/git/#hash-dir/objects\"",
		"\"/srv/git/with\\\"quote\\\"and\\nnewline\" \t # trailing comment",
		"\"/srv/git/unterminated-quote",
		"\"/srv/git/bad\\xescape\"",
		"\"/srv/git/quoted\" trailing-literal",
		"\"\"",
		"\"\\001\\177\\tpath\"",
	}, "\n") + "\n"

	got := multi.ParseAlternates([]byte(input))
	want := []string{
		"/srv/git/shared.git/objects",
		"../../other/objects",
		"/srv/git/#hash-dir/objects",
		"/srv/git/with\"quote\"and\nnewline",
		"\"/srv/git/unterminated-quote",
		"\"/srv/git/bad\\xescape\"",
		"\"/srv/git/quoted\" trailing-literal",
		"\x01\x7f\tpath",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ParseAlternates =\n%#v\nwant:\n%#v", got, want)
	}

	if q := multi.QuoteAlternatePath("/plain/utf8-αβγ/objects"); q != "/plain/utf8-αβγ/objects" {
		t.Fatalf("QuoteAlternatePath(plain/utf8) = %q, want unquoted", q)
	}
	if q := multi.QuoteAlternatePath("#comment-like/objects"); q != "\"#comment-like/objects\"" {
		t.Fatalf("QuoteAlternatePath(#-prefix) = %q, want %q", q, "\"#comment-like/objects\"")
	}
	if u := multi.UnquoteAlternatePath("plain/no-quote"); u != "plain/no-quote" {
		t.Fatalf("UnquoteAlternatePath(plain) = %q, want plain/no-quote", u)
	}
}

func TestAlternatesCodecRoundTripProperty(t *testing.T) {
	t.Parallel()

	entryGen := rapid.Custom(func(rt *rapid.T) string {
		b := rapid.SliceOfBytesMatching(".").Draw(rt, "raw")
		prefix := rapid.SampledFrom([]string{"", "#", "\"", "\\", "\r", "\n", "\x00", "\x7f", " "}).Draw(rt, "prefix")
		return prefix + string(b)
	})

	rapid.Check(t, func(rt *rapid.T) {
		rawEntries := rapid.SliceOfN(entryGen, 0, 12).Draw(rt, "entries")
		var nonEmpty []string
		for _, e := range rawEntries {
			if e != "" {
				nonEmpty = append(nonEmpty, e)
			}
		}

		encoded := multi.FormatAlternates(rawEntries)
		decoded := multi.ParseAlternates(encoded)
		if !slices.Equal(decoded, nonEmpty) {
			rt.Fatalf("ParseAlternates(FormatAlternates(%#v)) = %#v, want %#v (encoded=%q)", rawEntries, decoded, nonEmpty, encoded)
		}
	})
}
