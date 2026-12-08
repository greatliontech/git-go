package quote_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/quote"
	"pgregory.net/rapid"
)

func TestSplitCmdlineAndShellArgs(t *testing.T) {
	t.Parallel()

	cmdCases := []struct {
		raw  string
		want []string
	}{
		{"", nil},
		{"   \t\r\n  ", nil},
		{`git -c "core.editor=vim -f" 'single $HOME \x' plain\ arg`, []string{"git", "-c", "core.editor=vim -f", `single $HOME \x`, "plain arg"}},
		{`"" '' a""b`, []string{"", "", "ab"}},
		{`"\z\n\""`, []string{"zn\""}},
	}
	for _, tc := range cmdCases {
		got, err := quote.SplitCmdline(tc.raw)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Fatalf("SplitCmdline(%q) = (%#v, %v), want (%#v, nil)", tc.raw, got, err, tc.want)
		}
	}

	for _, bad := range []string{`'unterminated`, `"unterminated`, `trailing\`, `"trailing\`} {
		_, err := quote.SplitCmdline(bad)
		var synErr *quote.SyntaxError
		if !errors.Is(err, quote.ErrInvalidQuoted) || !errors.As(err, &synErr) {
			t.Fatalf("SplitCmdline(%q) = %v, want *SyntaxError", bad, err)
		}
	}

	shellCases := []struct {
		raw  string
		want []string
	}{
		{"", nil},
		{"  \t\n ", nil},
		// In POSIX double quotes, \z retains its backslash whereas \", \\, \$, \`, and \\\n unescape.
		{"\"\\z\\\"\\\\\\$\\`\\\nx\"", []string{`\z"\$` + "`x"}},
		{"line\\\ncont 'lit\\x' \"\"", []string{"linecont", `lit\x`, ""}},
	}
	for _, tc := range shellCases {
		got, err := quote.SplitShellArgs(tc.raw)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Fatalf("SplitShellArgs(%q) = (%#v, %v), want (%#v, nil)", tc.raw, got, err, tc.want)
		}
	}

	for _, bad := range []string{`'unclosed`, `"unclosed`, `abc\`, `"abc\`} {
		if _, err := quote.SplitShellArgs(bad); !errors.Is(err, quote.ErrInvalidQuoted) {
			t.Fatalf("SplitShellArgs(%q) = %v, want ErrInvalidQuoted", bad, err)
		}
	}
}

func TestSplitSimpleShellCommand(t *testing.T) {
	t.Parallel()

	good := []struct {
		raw  string
		want []string
	}{
		{`ssh -p 2222 -o "BatchMode yes" 'key#mid~tilde'`, []string{"ssh", "-p", "2222", "-o", "BatchMode yes", "key#mid~tilde"}},
		{"cmd\\\narg \"in\\\nquote\" \"\\z\\\"\\$\\`\\\\\"", []string{"cmdarg", "inquote", `\z"$` + "`\\"}},
		{`"" arg`, []string{"", "arg"}},
	}
	for _, tc := range good {
		got, ok := quote.SplitSimpleShellCommand(tc.raw)
		if !ok || !slices.Equal(got, tc.want) {
			t.Fatalf("SplitSimpleShellCommand(%q) = (%#v, %v), want (%#v, true)", tc.raw, got, ok, tc.want)
		}
	}

	reject := []string{
		"",
		"   \t  ",
		"a | b",
		"a && b",
		"a; b",
		"a < in",
		"a > out",
		"(sub)",
		"$VAR",
		"\"$VAR\"",
		"`sub`",
		"\"`sub`\"",
		"*.txt",
		"a?b",
		"[abc]",
		"a\nb",
		"a\rb",
		"#comment",
		"cmd #comment",
		"~/bin/tool",
		"cmd ~/arg",
		"'unterminated",
		"\"unterminated",
		"trailing\\",
		"\"trailing\\",
	}
	for _, raw := range reject {
		if got, ok := quote.SplitSimpleShellCommand(raw); ok {
			t.Fatalf("SplitSimpleShellCommand(%q) = (%#v, true), want false", raw, got)
		}
	}

	rapid.Check(t, func(rt *rapid.T) {
		argv := rapid.SliceOfN(rapid.StringMatching(`[\x20-\x7e]{0,20}`), 1, 6).Draw(rt, "argv")
		var parts []string
		for _, a := range argv {
			parts = append(parts, quote.SQQuote(a))
		}
		joined := strings.Join(parts, " ")
		gotArgs, err := quote.SplitShellArgs(joined)
		if err != nil || !slices.Equal(gotArgs, argv) {
			rt.Fatalf("SQQuote -> SplitShellArgs(%q) = (%#v, %v), want %#v", joined, gotArgs, err, argv)
		}
		gotSimple, ok := quote.SplitSimpleShellCommand(joined)
		if !ok || !slices.Equal(gotSimple, argv) {
			rt.Fatalf("SQQuote -> SplitSimpleShellCommand(%q) = (%#v, %v), want %#v", joined, gotSimple, ok, argv)
		}
	})
}
