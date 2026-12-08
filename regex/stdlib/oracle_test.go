//go:build gitgo_oracle

package stdlib_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestPOSIXBREAndEREAgainstPinnedGitOracle(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-regex-posix-oracle",
		"REQ-regex-posix-dialect",
		"REQ-regex-posix-grammar",
		"REQ-regex-posix-escapes",
		"REQ-regex-posix-brackets",
		"REQ-regex-posix-case",
		"REQ-regex-posix-selection",
	)
	ctx := context.Background()
	h := testoracle.NewHarness(t)

	repo := filepath.Join(t.TempDir(), "regex-oracle")
	h.Run(ctx, filepath.Dir(repo), "init", repo)
	_, stderr, pErr := h.Execute(ctx, testoracle.RunRequest{
		Dir:  repo,
		Args: []string{"grep", "--threads=1", "-P", "a+"},
	})
	if pErr == nil || !strings.Contains(string(stderr), "cannot use Perl-compatible regexes") {
		t.Fatalf("REFUSED: non-PCRE git oracle required; stderr=%q err=%v", stderr, pErr)
	}

	subjectLines := []string{
		"aa",
		"aab",
		"a+b",
		"*star",
		"foo_bar",
		"123-abc",
		"[[a]]",
		"HeLLo",
		"kelvin:\u212A",
	}
	corpus := strings.Join(subjectLines, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(repo, "corpus.txt"), []byte(corpus), 0o644); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, repo, "add", "corpus.txt")
	h.Run(ctx, repo, "commit", "-m", "corpus")

	comp := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})

	cases := []struct {
		flag            string
		dialect         regex.Dialect
		pattern         string
		caseInsensitive bool
	}{
		{"-G", regex.DialectBRE, `a+b`, false},
		{"-G", regex.DialectBRE, `a\+b`, false},
		{"-G", regex.DialectBRE, `^\*star$`, false},
		{"-G", regex.DialectBRE, `\([0-9]\{3\}\)-[[:alpha:]]\+`, false},
		{"-E", regex.DialectERE, `a|aa`, false},
		{"-E", regex.DialectERE, `(a|aa)*`, false},
		{"-E", regex.DialectERE, `(a|aa){2}`, false},
		{"-E", regex.DialectERE, `^[[:digit:]]{3}-[[:lower:]]+$`, false},
		{"-E", regex.DialectERE, `\bfoo_bar\b`, false},
		{"-E", regex.DialectERE, `\<foo_bar\>`, false},
		{"-G", regex.DialectBRE, `\<foo_bar\>`, false},
		{"-E", regex.DialectERE, `[[=a=]]+b`, false},
		{"-E", regex.DialectERE, `hello`, true},
		{"-E", regex.DialectERE, `k$`, true},
	}

	for _, tc := range cases {
		args := []string{"grep", "-n", "-o", "--column", tc.flag}
		if tc.caseInsensitive {
			args = append(args, "-i")
		}
		args = append(args, "-e", tc.pattern, "HEAD", "--", "corpus.txt")
		stdout, _, gErr := h.Execute(ctx, testoracle.RunRequest{Dir: repo, Args: args})
		gitOut := ""
		if gErr == nil {
			gitOut = string(stdout)
		}

		m, err := comp.Compile(ctx, tc.pattern, regex.CompileOptions{
			Dialect:         tc.dialect,
			CaseInsensitive: tc.caseInsensitive,
			Newline:         true,
			Locale:          regex.LocaleC,
		})
		if err != nil {
			t.Fatalf("Compile(%s %q): %v", tc.dialect, tc.pattern, err)
		}

		var got strings.Builder
		for i, line := range subjectLines {
			offset := 0
			notBOL := false
			for offset < len(line) {
				res, sErr := m.Search(ctx, regex.Request{
					Subject: line[offset:],
					NotBOL:  notBOL,
				})
				if sErr != nil {
					t.Fatalf("Search(%s %q): %v", tc.dialect, tc.pattern, sErr)
				}
				if !res.Matched || res.Range.Start == res.Range.End {
					break
				}
				so := offset + res.Range.Start
				eo := offset + res.Range.End
				fmt.Fprintf(&got, "HEAD:corpus.txt:%d:%d:%s\n", i+1, so+1, line[so:eo])
				offset = eo
				notBOL = true
			}
		}

		if got.String() != gitOut {
			t.Fatalf("(%s %q ci=%v) mismatch:\ngot:\n%s\nwant:\n%s", tc.flag, tc.pattern, tc.caseInsensitive, got.String(), gitOut)
		}
	}
}
