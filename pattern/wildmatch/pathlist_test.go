package wildmatch_test

import (
	"strings"
	"testing"

	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestPatternDecisionMethods(t *testing.T) {
	t.Parallel()

	cases := []struct {
		d     pattern.PatternDecision
		valid bool
		str   string
	}{
		{pattern.DecisionUndecided, true, "undecided"},
		{pattern.DecisionInclude, true, "include"},
		{pattern.DecisionExclude, true, "exclude"},
		{pattern.PatternDecision(7), false, "PatternDecision(7)"},
	}
	for _, tc := range cases {
		if got := tc.d.Valid(); got != tc.valid {
			t.Errorf("%v.Valid() = %v, want %v", tc.d, got, tc.valid)
		}
		if got := tc.d.String(); got != tc.str {
			t.Errorf("%v.String() = %q, want %q", tc.d, got, tc.str)
		}
	}

	if wildmatch.DefaultPathPatternOptions() != (wildmatch.PathPatternOptions{}) {
		t.Fatalf("DefaultPathPatternOptions() = %+v, want zero", wildmatch.DefaultPathPatternOptions())
	}

	var nilList *wildmatch.PathPatternList
	if nilList.Len() != 0 {
		t.Fatalf("nil Len() = %d, want 0", nilList.Len())
	}
	if got := nilList.Match("a.txt", false); got != pattern.DecisionUndecided {
		t.Fatalf("nil Match = %v, want DecisionUndecided", got)
	}
	if detail := nilList.MatchDetail("a.txt", false); detail != (wildmatch.PathRuleMatch{}) {
		t.Fatalf("nil MatchDetail = %+v, want zero", detail)
	}
	if nilList.MatchSparsePath("a.txt", false) {
		t.Fatalf("nil MatchSparsePath = true, want false")
	}

	parser := wildmatch.PathPatternParser(wildmatch.PathPatternOptions{CaseFold: true})
	m, err := parser.ParsePathPatterns([]byte("*.GO\n!skip.go\n"))
	if err != nil || m == nil {
		t.Fatalf("PathPatternParser.ParsePathPatterns = (%v, %v)", m, err)
	}
	if m.Match("main.go", false) != pattern.DecisionInclude || m.Match("SKIP.GO", false) != pattern.DecisionExclude || m.Match("readme.md", false) != pattern.DecisionUndecided {
		t.Fatalf("PathPatternParser decisions mismatch")
	}
}

func TestParsePathPatternsSyntaxAndEscapes(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-object-walk-sparse",
		"REQ-worktree-rules-ignore-lines",
		"REQ-worktree-rules-ignore-comments",
		"REQ-worktree-rules-ignore-spaces",
		"REQ-worktree-rules-negation",
		"REQ-worktree-rules-escapes",
		"REQ-worktree-rules-directory-pattern",
		"REQ-worktree-rules-basename",
		"REQ-worktree-rules-anchored",
		"REQ-worktree-rules-prefix-match",
		"REQ-worktree-rules-malformed-glob",
		"REQ-worktree-rules-ignore-zero",
	)

	raw := strings.Join([]string{
		"\xef\xbb\xbf# leading comment after UTF-8 BOM",
		"",
		`\#literal-hash.txt`,
		`\!literal-bang.txt`,
		`trailing-spaces.txt   `,
		`escaped-space.txt\   `,
		`escaped-backslash.txt\\   `,
		"tab-kept.txt\t",
		"crlf-file.txt\r",
		"build/",
		"/root-only.txt",
		"sub/nested.txt",
		"*.log",
		"!important.log",
		"**/deep/*.dat",
		"final-no-lf.txt",
	}, "\n")

	pl := wildmatch.ParsePathPatterns([]byte(raw), wildmatch.PathPatternOptions{})
	if pl.Len() != 14 {
		t.Fatalf("Len() = %d, want 14", pl.Len())
	}

	checks := []struct {
		path    string
		isDir   bool
		want    pattern.PatternDecision
		wantLn  int
		wantPat string
	}{
		{"#leading comment after UTF-8 BOM", false, pattern.DecisionUndecided, 0, ""},
		{"#literal-hash.txt", false, pattern.DecisionInclude, 3, `\#literal-hash.txt`},
		{"dir/#literal-hash.txt", false, pattern.DecisionInclude, 3, `\#literal-hash.txt`},
		{"!literal-bang.txt", false, pattern.DecisionInclude, 4, `\!literal-bang.txt`},
		{"trailing-spaces.txt", false, pattern.DecisionInclude, 5, "trailing-spaces.txt"},
		{"trailing-spaces.txt   ", false, pattern.DecisionUndecided, 0, ""},
		{"escaped-space.txt ", false, pattern.DecisionInclude, 6, `escaped-space.txt\ `},
		{"escaped-space.txt", false, pattern.DecisionUndecided, 0, ""},
		{`escaped-backslash.txt\`, false, pattern.DecisionInclude, 7, `escaped-backslash.txt\\`},
		{`escaped-backslash.txt\ `, false, pattern.DecisionUndecided, 0, ""},
		{"tab-kept.txt\t", false, pattern.DecisionInclude, 8, "tab-kept.txt\t"},
		{"tab-kept.txt", false, pattern.DecisionUndecided, 0, ""},
		{"crlf-file.txt", false, pattern.DecisionInclude, 9, "crlf-file.txt"},
		{"build", true, pattern.DecisionInclude, 10, "build/"},
		{"a/b/build", true, pattern.DecisionInclude, 10, "build/"},
		{"build", false, pattern.DecisionUndecided, 0, ""},
		{"root-only.txt", false, pattern.DecisionInclude, 11, "/root-only.txt"},
		{"a/root-only.txt", false, pattern.DecisionUndecided, 0, ""},
		{"sub/nested.txt", false, pattern.DecisionInclude, 12, "sub/nested.txt"},
		{"x/sub/nested.txt", false, pattern.DecisionUndecided, 0, ""},
		{"app.log", false, pattern.DecisionInclude, 13, "*.log"},
		{"dir/app.log", false, pattern.DecisionInclude, 13, "*.log"},
		{"important.log", false, pattern.DecisionExclude, 14, "!important.log"},
		{"dir/important.log", false, pattern.DecisionExclude, 14, "!important.log"},
		{"deep/item.dat", false, pattern.DecisionInclude, 15, "**/deep/*.dat"},
		{"a/b/deep/item.dat", false, pattern.DecisionInclude, 15, "**/deep/*.dat"},
		{"final-no-lf.txt", false, pattern.DecisionInclude, 16, "final-no-lf.txt"},
	}

	for _, tc := range checks {
		got := pl.MatchDetail(tc.path, tc.isDir)
		want := wildmatch.PathRuleMatch{
			Decision: tc.want,
			Line:     tc.wantLn,
			Pattern:  tc.wantPat,
		}
		if got != want {
			t.Errorf("MatchDetail(%q, isDir=%v) = %+v, want %+v", tc.path, tc.isDir, got, want)
		}
		if m := pl.Match(tc.path, tc.isDir); m != tc.want {
			t.Errorf("Match(%q, isDir=%v) = %v, want %v", tc.path, tc.isDir, m, tc.want)
		}
	}
}

func TestPathPatternWhitespaceOnlyDegenerateAndPrefixBoundary(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-ignore-lines",
		"REQ-worktree-rules-ignore-comments",
		"REQ-worktree-rules-ignore-spaces",
		"REQ-worktree-rules-prefix-match",
		"REQ-worktree-rules-malformed-glob",
		"REQ-worktree-rules-ignore-zero",
	)

	// Whitespace-only, CRLF-empty, NUL-only, and degenerate "!" / "/" / "//" lines
	// preserve subsequent 1-based physical line numbers without matching root or files.
	raw := "   \r\n\r\n\x00ignored\n!\n/\n//\nfoo**/bar\ndata/**\n!data/**/\n!data/**/*.txt\n[unclosed\nvalid.txt\n"
	pl := wildmatch.ParsePathPatterns([]byte(raw), wildmatch.PathPatternOptions{})
	if pl.Match("", true) != pattern.DecisionUndecided {
		t.Fatalf("degenerate rules matched empty root")
	}
	if pl.Match("[unclosed", false) != pattern.DecisionUndecided {
		t.Fatalf("malformed glob [unclosed should fail to match without failing parse")
	}
	if got := pl.MatchDetail("valid.txt", false); got.Decision != pattern.DecisionInclude || got.Line != 12 || got.Pattern != "valid.txt" {
		t.Fatalf("valid.txt detail = %+v, want Include at line 12", got)
	}

	// Retained prefix byte before '**': foo**/bar matches foo/bar, not foobar or foo/x/bar.
	if pl.Match("foobar", false) != pattern.DecisionUndecided {
		t.Fatalf("foo**/bar matched foobar")
	}
	if pl.Match("foo/bar", false) != pattern.DecisionInclude {
		t.Fatalf("foo**/bar did not match foo/bar")
	}
	if pl.Match("foo/x/bar", false) != pattern.DecisionUndecided {
		t.Fatalf("foo**/bar matched foo/x/bar across slash despite non-slash prefix byte")
	}

	// Component-boundary data/** with slash-preceded wildcard.
	if pl.Match("data/file", false) != pattern.DecisionInclude {
		t.Fatalf("data/** did not match data/file")
	}
	if pl.Match("data/data1/file1", false) != pattern.DecisionInclude {
		t.Fatalf("data/** did not match data/data1/file1")
	}
	if pl.Match("data/data1", true) != pattern.DecisionExclude {
		t.Fatalf("!data/**/ did not exclude directory data/data1")
	}
	if pl.Match("data/data1/file1.txt", false) != pattern.DecisionExclude {
		t.Fatalf("!data/**/*.txt did not exclude data/data1/file1.txt")
	}
}

func TestParseInlinePatternsAndCompileAttributePattern(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-ignore-comments",
		"REQ-worktree-rules-ignore-origin",
		"REQ-worktree-rules-prefix-match",
		"REQ-worktree-rules-case",
	)

	inline := wildmatch.ParseInlinePatterns([]string{
		"",
		"#hash-inline",
		"keep-space ",
		"trunc\x00tail",
		"!neg.txt",
	}, wildmatch.PathPatternOptions{})
	if inline.Len() != 4 {
		t.Fatalf("inline.Len() = %d, want 4", inline.Len())
	}
	if got := inline.MatchDetail("#hash-inline", false); got != (wildmatch.PathRuleMatch{
		Decision: pattern.DecisionInclude,
		Line:     2,
		Pattern:  "#hash-inline",
	}) {
		t.Fatalf("inline #hash-inline = %+v", got)
	}
	if got := inline.MatchDetail("keep-space ", false); got.Line != 3 || got.Decision != pattern.DecisionInclude {
		t.Fatalf("inline trailing space = %+v", got)
	}
	if got := inline.MatchDetail("trunc", false); got.Line != 4 || got.Pattern != "trunc" {
		t.Fatalf("inline NUL truncation = %+v", got)
	}
	if got := inline.MatchDetail("neg.txt", false); got.Line != 5 || got.Decision != pattern.DecisionExclude {
		t.Fatalf("inline !neg.txt = %+v", got)
	}

	var zeroAttr wildmatch.AttributePattern
	if zeroAttr.Match("a", false) {
		t.Fatal("zero AttributePattern matched")
	}
	if _, ok := wildmatch.CompileAttributePattern("", "", false); ok {
		t.Fatal("empty attribute pattern accepted")
	}
	if _, ok := wildmatch.CompileAttributePattern("!neg", "", false); ok {
		t.Fatal("negative attribute pattern accepted")
	}
	escBang, ok := wildmatch.CompileAttributePattern(`\!lit`, "", false)
	if !ok || !escBang.Match("!lit", false) || escBang.Match(`\!lit`, false) {
		t.Fatal(`\!lit attribute pattern failed literal '!' match`)
	}
	subDirPat, ok := wildmatch.CompileAttributePattern("d/*", "a/b", true)
	if !ok || !subDirPat.Match("A/B/D/file", false) || subDirPat.Match("a/b_extra/d/file", false) {
		t.Fatal("scoped case-folded AttributePattern match failed")
	}
}

func TestPathPatternListBasePrefixAndCaseFold(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-worktree-rules-case", "REQ-worktree-rules-prefix-match")

	pl := wildmatch.ParsePathPatterns(
		[]byte("*.TXT\n/OnlyHere.md\nSubDir/\n!Keep.txt\n"),
		wildmatch.PathPatternOptions{
			BasePrefix: "/pkg/sub/",
			CaseFold:   true,
		},
	)

	cases := []struct {
		path  string
		isDir bool
		want  pattern.PatternDecision
	}{
		{"readme.txt", false, pattern.DecisionUndecided},
		{"pkg/sub", true, pattern.DecisionUndecided},
		{"PKG/SUB/notes.txt", false, pattern.DecisionInclude},
		{"pkg/sub/deep/NOTES.txt", false, pattern.DecisionInclude},
		{"pkg/sub/keep.TXT", false, pattern.DecisionExclude},
		{"pkg/sub/onlyhere.MD", false, pattern.DecisionInclude},
		{"pkg/sub/nested/onlyhere.MD", false, pattern.DecisionUndecided},
		{"pkg/sub/subdir", true, pattern.DecisionInclude},
		{"pkg/sub/subdir", false, pattern.DecisionUndecided},
	}
	for _, tc := range cases {
		if got := pl.Match(tc.path, tc.isDir); got != tc.want {
			t.Errorf("Match(%q, %v) = %v, want %v", tc.path, tc.isDir, got, tc.want)
		}
	}
}

func TestPathPatternListSparseInheritance(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-object-walk-sparse")

	// Cone-like non-cone rules: include root files, exclude subdirectories except /src/
	coneLike := wildmatch.ParsePathPatterns([]byte("/*\n!/*/\n/src/\n!/src/secret/\n"), wildmatch.PathPatternOptions{})
	cases := []struct {
		path  string
		isDir bool
		want  bool
	}{
		{"README.md", false, true},
		{"docs/guide.md", false, false},
		{"src/main.go", false, true},
		{"src/pkg/util.go", false, true},
		{"src/secret/key.pem", false, false},
	}
	for _, tc := range cases {
		if got := coneLike.MatchSparsePath(tc.path, tc.isDir); got != tc.want {
			t.Errorf("MatchSparsePath(%q, %v) = %v, want %v", tc.path, tc.isDir, got, tc.want)
		}
	}

	// Basename '*' with directory negation '!dir1/': dir1/sub matches '*' directly!
	starAndNegDir := wildmatch.ParsePathPatterns([]byte("*\n!dir1/\n"), wildmatch.PathPatternOptions{})
	if !starAndNegDir.MatchSparsePath("dir1/sub", false) {
		t.Fatalf("expected '*' to re-include 'dir1/sub' despite '!dir1/' on parent dir")
	}

	// Trailing lone backslash and embedded NUL byte do not panic or corrupt later lines.
	weird := wildmatch.ParsePathPatterns([]byte("foo   \\\nbar\x00ignored\nbaz\n"), wildmatch.PathPatternOptions{})
	if weird.Match("bar", false) != pattern.DecisionInclude || weird.Match("baz", false) != pattern.DecisionInclude {
		t.Fatalf("unexpected match result on NUL/backslash input")
	}
}

func TestExceedsMaxPatternSize(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-worktree-rules-ignore-size")

	if wildmatch.ExceedsMaxPatternSize(nil) {
		t.Fatal("empty slice exceeded max size")
	}
	exact := make([]byte, wildmatch.MaxPatternFileSize)
	exact[len(exact)-1] = 'a'
	if wildmatch.ExceedsMaxPatternSize(exact) {
		t.Fatal("exact MaxPatternFileSize slice should be admitted")
	}
	over := make([]byte, wildmatch.MaxPatternFileSize+1)
	over[len(over)-1] = '\n'
	if !wildmatch.ExceedsMaxPatternSize(over) {
		t.Fatal("MaxPatternFileSize+1 slice must exceed limit")
	}
}

func TestPathPatternPrefixShortcutEquivalenceRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-worktree-rules-prefix-match", "REQ-worktree-rules-case")

	rapid.Check(t, func(rt *rapid.T) {
		caseFold := rapid.Bool().Draw(rt, "caseFold")
		base := rapid.SampledFrom([]string{"", "a", "a/b"}).Draw(rt, "base")
		pat := rapid.SampledFrom([]string{
			"foo", "*.txt", "*a*b", "/foo", "a/b", "di**/b", "data/**",
			"a/**/b", `a\*/b`, "dir/", "/dir/", "FOO.txt", "/A/B*",
		}).Draw(rt, "pat")
		path := rapid.SampledFrom([]string{
			"foo", "FOO", "x.txt", "X.TXT", "a/foo", "a/b/foo", "a/b/FOO.TXT",
			"di/b", "dia/b", "di/x/b", "data/x", "data/x/y", "a/x/b", "a/*/b",
			"dir", "a/dir", "a/b/dir", "a/b_other/foo",
		}).Draw(rt, "path")
		isDir := rapid.Bool().Draw(rt, "isDir")

		ap, ok := wildmatch.CompileAttributePattern(pat, base, caseFold)
		if !ok {
			rt.Fatalf("CompileAttributePattern(%q) unexpectedly failed", pat)
		}
		pl := wildmatch.ParseInlinePatterns([]string{pat}, wildmatch.PathPatternOptions{
			BasePrefix: base,
			CaseFold:   caseFold,
		})
		gotAttr := ap.Match(path, isDir)
		gotList := pl.Match(path, isDir) == pattern.DecisionInclude
		if gotAttr != gotList {
			rt.Fatalf("AttributePattern.Match=%v != PathPatternList.Match=%v for pat=%q base=%q path=%q isDir=%v caseFold=%v",
				gotAttr, gotList, pat, base, path, isDir, caseFold)
		}
	})
}

func TestPathPatternListStepDirEquivalenceRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-object-walk-sparse")

	rapid.Check(t, func(rt *rapid.T) {
		numRules := rapid.IntRange(0, 6).Draw(rt, "numRules")
		var b strings.Builder
		tokens := []string{"a", "b", "c", "*", "a/b", "/a", "b/", "a/**"}
		for range numRules {
			if rapid.Bool().Draw(rt, "neg") {
				b.WriteByte('!')
			}
			b.WriteString(rapid.SampledFrom(tokens).Draw(rt, "tok"))
			if rapid.Bool().Draw(rt, "dirSuffix") {
				b.WriteByte('/')
			}
			b.WriteByte('\n')
		}
		pl := wildmatch.ParsePathPatterns([]byte(b.String()), wildmatch.PathPatternOptions{})

		depth := rapid.IntRange(1, 4).Draw(rt, "depth")
		comps := make([]string, depth)
		for i := range comps {
			comps[i] = rapid.SampledFrom([]string{"a", "b", "c", "d"}).Draw(rt, "comp")
		}

		// Step manually from root "" down through parent directories and compare to MatchSparsePath.
		inc := pl.StepDir("", false)
		for i := 0; i < len(comps)-1; i++ {
			dirPath := strings.Join(comps[:i+1], "/")
			inc = pl.StepDir(dirPath, inc)
		}
		fullPath := strings.Join(comps, "/")
		var manual bool
		switch pl.Match(fullPath, false) {
		case pattern.DecisionInclude:
			manual = true
		case pattern.DecisionExclude:
			manual = false
		default:
			manual = inc
		}
		if got := pl.MatchSparsePath(fullPath, false); got != manual {
			rt.Fatalf("MatchSparsePath(%q) = %v, manual StepDir = %v (rules:\n%s)", fullPath, got, manual, b.String())
		}
	})
}
