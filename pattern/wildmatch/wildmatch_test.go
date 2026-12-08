package wildmatch_test

import (
	"strings"
	"testing"

	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type globCase struct {
	pathname     bool // Pathname: true, CaseFold: false
	pathnameFold bool // Pathname: true, CaseFold: true
	flat         bool // Pathname: false, CaseFold: false
	flatFold     bool // Pathname: false, CaseFold: true
	subject      string
	pattern      string
}

func TestWildmatchBehaviorMatrix(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-pathspec-byte-unit",
		"REQ-pathspec-star",
		"REQ-pathspec-question",
		"REQ-pathspec-brackets",
		"REQ-pathspec-named-classes",
		"REQ-pathspec-escape",
		"REQ-pathspec-double-star",
		"REQ-pathspec-other-stars",
		"REQ-pathspec-malformed-pattern",
		"REQ-pathspec-wildmatch-native",
		"REQ-pathspec-compiled-reuse",
	)

	cases := []globCase{
		// Exact literals and anchoring
		{true, true, true, true, "", ""},
		{false, false, false, false, "a", ""},
		{false, false, false, false, "", "a"},
		{true, true, true, true, "alpha", "alpha"},
		{false, false, false, false, "alpha", "beta"},
		{false, true, false, true, "Alpha", "alpha"},
		{false, true, false, true, "alpha", "ALPHA"},

		// Question mark and single star across slash boundaries
		{true, true, true, true, "abc", "???"},
		{false, false, false, false, "abc", "??"},
		{false, false, true, true, "a/b", "a?b"},
		{false, false, true, true, "a/b", "*"},
		{false, false, true, true, "a/b/c", "a*c"},
		{true, true, true, true, "a/b/c", "a/*/c"},
		{false, false, true, true, "a/x/y/c", "a/*/c"},
		{true, true, true, true, "", "*"},
		{true, true, true, true, "abc", "***"},
		{false, false, true, true, "a/b", "a***b"},

		// Component-bounded double star under Pathname
		{true, true, false, false, "file.go", "**/file.go"},
		{true, true, true, true, "dir/file.go", "**/file.go"},
		{true, true, true, true, "a/b/c/file.go", "**/file.go"},
		{false, false, false, false, "xfile.go", "**/file.go"},
		{true, true, false, false, "a/b", "a/**/b"},
		{true, true, true, true, "a/x/b", "a/**/b"},
		{true, true, true, true, "a/x/y/b", "a/**/b"},
		{true, true, true, true, "a//b", "a/**/b"},
		{false, false, false, false, "a/xb", "a/**/b"},
		{false, false, false, false, "ab", "a/**/b"},
		{true, true, true, true, "a/", "a/**"},
		{true, true, true, true, "a/b/c", "a/**"},
		{false, false, false, false, "a", "a/**"},
		{true, true, false, false, "", "**/"},
		{true, true, true, true, "dir/", "**/"},
		{false, false, false, false, "dir", "**/"},
		{true, true, true, true, "a/b", "**/**"},
		{false, false, true, true, "dir/sub/b", "di**/b"},

		// Escapes inside and outside brackets
		{true, true, true, true, "*", `\*`},
		{false, false, false, false, "x", `\*`},
		{true, true, true, true, "?", `\?`},
		{true, true, true, true, "[", `\[`},
		{true, true, true, true, `\`, `\\`},
		{true, true, true, true, "a/b", `a\/b`},
		{true, true, true, true, "-", `[\-]`},
		{true, true, true, true, "]", `[\]]`},
		{false, false, false, false, "a", `a\`},
		{false, false, false, false, "", `*\`},

		// Bracket expressions: negation, initial ']', literal '-', ranges, inverted ranges
		{true, true, true, true, "b", "[abc]"},
		{false, false, false, false, "d", "[abc]"},
		{false, false, false, false, "b", "[!abc]"},
		{false, false, false, false, "b", "[^abc]"},
		{true, true, true, true, "d", "[!abc]"},
		{true, true, true, true, "]", "[]]"},
		{false, false, false, false, "]", "[!]]"},
		{true, true, true, true, "^", "[]-a]"},
		{false, false, false, false, "^", "[!]-a]"},
		{true, true, true, true, "-", "[-a]"},
		{true, true, true, true, "-", "[a-]"},
		{true, true, true, true, "-", "[a-z-0]"},
		{true, true, true, true, "m", "[a-z]"},
		{false, false, false, false, "m", "[z-a]"},
		{false, false, false, false, "z", "[z-a]"},
		{false, false, false, false, "a", "[z-a]"},
		{true, true, true, true, "z", "[!z-a]"},
		{false, false, false, false, "a", `[a-\]]`},
		{false, false, true, true, "/", "[.-0]"},
		{false, false, true, true, "/", "[!a]"},
		{false, true, false, true, "a", "[A-Z]"},
		{false, true, false, true, "A", "[a-z]"},
		{false, true, false, true, "B", "[C-Zb]"},
		{true, true, true, true, "b", "[C-Zb]"},
		{false, true, false, true, "B", "[C-b]"},
		{true, true, true, true, "b", "[C-b]"},
		{false, true, false, true, "y", "[Y-x]"},
		{true, true, true, true, "Y", "[Y-x]"},
		{true, true, true, true, "\x00", "[\x00]"},

		// POSIX character classes and bracket edge cases
		{true, true, true, true, "x7Q", "[[:alpha:]][[:digit:]][[:upper:]]"},
		{false, true, false, true, "a", "[[:upper:]]"},
		{true, true, true, true, "A", "[[:upper:]]"},
		{false, true, false, true, "A", "[[:lower:]]"},
		{true, true, true, true, "a", "[[:lower:]]"},
		{true, true, true, true, "[", "[[:a]"},
		{true, true, true, true, ":", "[[:a]"},
		{true, true, true, true, "a", "[[:a]"},
		{true, true, true, true, ":", "[::]"},
		{true, true, true, true, "[", "[[:]"},
		{true, true, true, true, ":", "[[:]"},

		// Malformed bracket expressions never match
		{false, false, false, false, "[", "["},
		{false, false, false, false, "a", "[a"},
		{false, false, false, false, "a", "[!"},
		{false, false, false, false, "a", "[a-"},
		{false, false, false, false, "a", `[a\`},
		{false, false, false, false, "1", "[[:unknown:]]"},
		{false, false, false, false, "1", "[[:digit:]"},
		{false, false, false, false, ":", "[[::]]"},
	}

	modes := []struct {
		name string
		opts wildmatch.Options
		want func(globCase) bool
	}{
		{"pathname", wildmatch.Options{Pathname: true, CaseFold: false}, func(c globCase) bool { return c.pathname }},
		{"pathname+fold", wildmatch.Options{Pathname: true, CaseFold: true}, func(c globCase) bool { return c.pathnameFold }},
		{"flat", wildmatch.Options{Pathname: false, CaseFold: false}, func(c globCase) bool { return c.flat }},
		{"flat+fold", wildmatch.Options{Pathname: false, CaseFold: true}, func(c globCase) bool { return c.flatFold }},
	}

	for idx, tc := range cases {
		for _, m := range modes {
			compiled := wildmatch.Compile(tc.pattern, m.opts)
			want := m.want(tc)
			for pass := range 2 {
				if got := compiled.Match(tc.subject); got != want {
					t.Fatalf("case #%d [%s] pass=%d pattern=%q subject=%q: got %v, want %v",
						idx, m.name, pass, tc.pattern, tc.subject, got, want)
				}
			}
			if got := wildmatch.Match(tc.pattern, tc.subject, m.opts); got != want {
				t.Fatalf("case #%d [%s] Match() pattern=%q subject=%q: got %v, want %v",
					idx, m.name, tc.pattern, tc.subject, got, want)
			}
		}
	}
}

func TestWildmatchLinearTimeAndLargeTokenBitset(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-pathspec-wildmatch-native", "REQ-pathspec-star", "REQ-pathspec-double-star")

	// Pathological alternating-star pattern that triggers exponential backtracking
	// in recursive matchers must complete immediately in linear time.
	pathoPat := strings.Repeat("*a", 28) + "*b"
	pathoSubj := strings.Repeat("a", 120)
	for _, opts := range []wildmatch.Options{{}, {Pathname: true}} {
		if wildmatch.Match(pathoPat, pathoSubj, opts) {
			t.Fatalf("pathological pattern unexpectedly matched under %+v", opts)
		}
		if !wildmatch.Match(pathoPat, pathoSubj+"b", opts) {
			t.Fatalf("pathological pattern with trailing 'b' failed to match under %+v", opts)
		}
	}

	// Patterns with > 63 tokens exercise the multi-word bitset NFA path.
	longPrefix := strings.Repeat("a/", 35) // 70 literal tokens
	longPat := longPrefix + "**/target_?_*.go"
	longCompiled := wildmatch.Compile(longPat, wildmatch.Options{Pathname: true, CaseFold: true})
	if !longCompiled.Match(longPrefix + "target_1_main.GO") {
		t.Fatal("large-token pattern failed zero-component '**/' match")
	}
	if !longCompiled.Match(longPrefix + "x/y/target_9_util.go") {
		t.Fatal("large-token pattern failed multi-component '**/' match")
	}
	if longCompiled.Match(longPrefix + "xtarget_1_main.go") {
		t.Fatal("large-token pattern falsely matched non-slash-bounded prefix after '**/'")
	}
	if longCompiled.Match(longPrefix + "x/y/target_1_sub/main.go") {
		t.Fatal("large-token pattern single '*' falsely crossed '/'")
	}

	// Pathological multi-word (> 63 tokens) star chain verifying O(|tokens| * |subject|).
	longPatho := strings.Repeat("*a", 80) + "*b"
	if wildmatch.Match(longPatho, strings.Repeat("a", 200), wildmatch.Options{}) {
		t.Fatal("large-token pathological star chain unexpectedly matched")
	}
	if !wildmatch.Match(longPatho, strings.Repeat("a", 200)+"b", wildmatch.Options{}) {
		t.Fatal("large-token pathological star chain with 'b' failed to match")
	}

	// Cross-check exact uint64 word boundaries (63, 64, 65, 127, 128 tokens)
	// against the independent DP reference across Pathname/CaseFold combinations.
	for _, totalTokens := range []int{63, 64, 65, 127, 128} {
		// Build prefix ending in "/**/**/z" (6 tokens: "/", "**", "/", "**", "/", "z").
		litLen := totalTokens - 6
		base := strings.Repeat("a", litLen)
		pat := base + "/**/**/z"
		subjects := []string{
			base + "/z",
			base + "/Z",
			base + "/x/z",
			base + "/x/y/z",
			base + "/xz",
			base + "z",
		}
		for _, pathname := range []bool{false, true} {
			for _, caseFold := range []bool{false, true} {
				opts := wildmatch.Options{Pathname: pathname, CaseFold: caseFold}
				compiled := wildmatch.Compile(pat, opts)
				for _, subj := range subjects {
					got := compiled.Match(subj)
					want := dpWildmatchReference(pat, subj, opts)
					if got != want {
						t.Fatalf("boundary tokens=%d opts=%+v subj=%q: got %v, want %v",
							totalTokens, opts, subj, got, want)
					}
				}
			}
		}
	}
}

func TestWildmatchByteSemanticsAndEdgeCases(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-pathspec-byte-unit",
		"REQ-pathspec-star",
		"REQ-pathspec-question",
		"REQ-pathspec-brackets",
		"REQ-pathspec-named-classes",
		"REQ-pathspec-escape",
		"REQ-pathspec-double-star",
		"REQ-pathspec-other-stars",
		"REQ-pathspec-malformed-pattern",
		"REQ-pathspec-wildmatch-native",
		"REQ-pathspec-compiled-reuse",
	)

	// Nil pattern never matches.
	var nilPat *wildmatch.Pattern
	if nilPat.Match("") || nilPat.Match("a") {
		t.Fatal("nil Pattern must return false")
	}

	// Non-UTF-8 raw bytes: '?' matches exactly 1 byte, not 1 rune.
	if wildmatch.Match("?", "é", wildmatch.Options{}) {
		t.Fatal("'?' must match 1 byte, not 2-byte UTF-8 rune 'é'")
	}
	if !wildmatch.Match("??", "é", wildmatch.Options{}) {
		t.Fatal("'??' must match 2-byte UTF-8 rune 'é'")
	}
	if !wildmatch.Match("[\x80-\xff]", "\xfe", wildmatch.Options{}) {
		t.Fatal("byte range [\\x80-\\xff] must match \\xfe")
	}

	// Escaped slash after '**': 'a/**\/b' allows '**' to cross '/' (matches 'a/x/b'),
	// but does not take the zero-component '**/' branch (does not match 'a/b').
	opts := wildmatch.Options{Pathname: true}
	if wildmatch.Match(`a/**\/b`, "a/b", opts) {
		t.Fatal(`a/**\/b must not match zero-component a/b under Pathname`)
	}
	if !wildmatch.Match(`a/**\/b`, "a/x/b", opts) {
		t.Fatal(`a/**\/b must match one-component a/x/b under Pathname`)
	}

	// Non-literal star lookahead slash-stop under Pathname:
	// '*' followed by '?', '[class]', or '\c' must stop at '/' under Pathname=true,
	// and cross '/' under Pathname=false.
	for _, pat := range []string{"*[b]", "*?b", `*\b`} {
		if wildmatch.Match(pat, "a/b", wildmatch.Options{Pathname: true}) {
			t.Fatalf("%q must not cross '/' against \"a/b\" under Pathname=true", pat)
		}
		if wildmatch.Match(pat, "a/bb", wildmatch.Options{Pathname: true}) {
			t.Fatalf("%q must not cross '/' against \"a/bb\" under Pathname=true", pat)
		}
		if !wildmatch.Match(pat, "a/bb", wildmatch.Options{Pathname: false}) {
			t.Fatalf("%q must cross '/' against \"a/bb\" under Pathname=false", pat)
		}
	}

	// Prefix removal example: '**/b.txt' matches 'r/sub/b.txt',
	// whereas '*r**/b.txt' does not.
	if !wildmatch.Match("**/b.txt", "r/sub/b.txt", opts) {
		t.Fatal("**/b.txt must match r/sub/b.txt")
	}
	if wildmatch.Match("*r**/b.txt", "r/sub/b.txt", opts) {
		t.Fatal("*r**/b.txt must not match r/sub/b.txt under Pathname")
	}

	// Exhaustive 256-byte verification of all 12 ASCII POSIX character classes.
	const (
		digits = "0123456789"
		lower  = "abcdefghijklmnopqrstuvwxyz"
		upper  = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
		punct  = "!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~"
		cntrl  = "\x00\x01\x02\x03\x04\x05\x06\x07\x08\x09\x0a\x0b\x0c\x0d\x0e\x0f" +
			"\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f\x7f"
	)
	posixSpecs := []struct {
		class         string
		members       string
		caseFoldExtra string
	}{
		{"alnum", lower + upper + digits, ""},
		{"alpha", lower + upper, ""},
		{"blank", " \t", ""},
		{"cntrl", cntrl, ""},
		{"digit", digits, ""},
		{"graph", lower + upper + digits + punct, ""},
		{"lower", lower, upper},
		{"print", lower + upper + digits + punct + " ", ""},
		{"punct", punct, ""},
		{"space", " \n\r\t", ""},
		{"upper", upper, lower},
		{"xdigit", digits + "abcdefABCDEF", ""},
	}
	for _, spec := range posixSpecs {
		memberSet := make(map[byte]bool, len(spec.members))
		for i := range len(spec.members) {
			memberSet[spec.members[i]] = true
		}
		foldSet := make(map[byte]bool, len(spec.members)+len(spec.caseFoldExtra))
		for k, v := range memberSet {
			foldSet[k] = v
		}
		for i := range len(spec.caseFoldExtra) {
			foldSet[spec.caseFoldExtra[i]] = true
		}

		posPat := "[:" + spec.class + ":]"
		posBrack := "[" + posPat + "]"
		negBrack := "[^" + posPat + "]"
		for _, caseFold := range []bool{false, true} {
			for _, pathname := range []bool{false, true} {
				mOpts := wildmatch.Options{Pathname: pathname, CaseFold: caseFold}
				cPos := wildmatch.Compile(posBrack, mOpts)
				cNeg := wildmatch.Compile(negBrack, mOpts)
				for b := range 256 {
					ch := byte(b)
					inClass := memberSet[ch]
					if caseFold {
						if spec.class == "upper" {
							inClass = foldSet[ch]
						} else {
							folded := ch
							if folded >= 'A' && folded <= 'Z' {
								folded += 'a' - 'A'
							}
							inClass = memberSet[folded]
						}
					}
					wantPos := inClass && !(pathname && ch == '/')
					wantNeg := !inClass && !(pathname && ch == '/')
					inStr := string([]byte{ch})
					if got := cPos.Match(inStr); got != wantPos {
						t.Fatalf("class %s byte 0x%02x (pathname=%v caseFold=%v): got %v, want %v",
							posBrack, b, pathname, caseFold, got, wantPos)
					}
					if got := cNeg.Match(inStr); got != wantNeg {
						t.Fatalf("class %s byte 0x%02x (pathname=%v caseFold=%v): got %v, want %v",
							negBrack, b, pathname, caseFold, got, wantNeg)
					}
				}
			}
		}
	}

	// Under CaseFold, wildmatch folds subject bytes and unescaped pattern
	// letters, but not escaped letters or individual bracket members.
	if wildmatch.Match(`\A`, "a", wildmatch.Options{CaseFold: true}) ||
		wildmatch.Match(`\A`, "A", wildmatch.Options{CaseFold: true}) {
		t.Fatal("escaped uppercase \\A must not fold or match under CaseFold=true")
	}
	if !wildmatch.Match(`\a`, "A", wildmatch.Options{CaseFold: true}) {
		t.Fatal("escaped lowercase \\a must match folded uppercase subject 'A' under CaseFold=true")
	}
}

func TestCanMatchInSubtree(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-pathspec-compiled-reuse",
		"REQ-pathspec-pruning",
		"REQ-pathspec-pruning-sound",
	)

	var nilPat *wildmatch.Pattern
	if nilPat.CanMatchInSubtree("") || nilPat.CanMatchInSubtree("a/") {
		t.Fatal("nil Pattern must return false from CanMatchInSubtree")
	}
	var zeroPat wildmatch.Pattern
	if zeroPat.CanMatchInSubtree("") || zeroPat.CanMatchInSubtree("a/") {
		t.Fatal("zero-value Pattern must return false from CanMatchInSubtree")
	}
	if wildmatch.DefaultOptions() != (wildmatch.Options{}) {
		t.Fatalf("DefaultOptions() = %+v, want zero", wildmatch.DefaultOptions())
	}

	cases := []struct {
		name        string
		pat         string
		opts        wildmatch.Options
		childPrefix string
		want        bool
	}{
		{name: "empty pattern", pat: "", opts: wildmatch.Options{Pathname: true}, childPrefix: "", want: false},
		{name: "malformed bracket", pat: "[unclosed", opts: wildmatch.Options{}, childPrefix: "a/", want: false},
		{name: "malformed posix class", pat: "[[:bogus:]]*", opts: wildmatch.Options{}, childPrefix: "a/", want: false},
		{name: "trailing backslash", pat: `*\`, opts: wildmatch.Options{}, childPrefix: "a/", want: false},
		{name: "empty byte range at root", pat: "[z-a]*", opts: wildmatch.Options{}, childPrefix: "", want: false},
		{name: "empty byte range matching lo", pat: "[z-a]*", opts: wildmatch.Options{}, childPrefix: "z/", want: false},
		{name: "empty byte range other prefix", pat: "[z-a]*", opts: wildmatch.Options{}, childPrefix: "a/", want: false},
		{name: "slash class under pathname", pat: "[/]*", opts: wildmatch.Options{Pathname: true}, childPrefix: "", want: false},
		{name: "escaped uppercase under casefold", pat: `\A/*`, opts: wildmatch.Options{Pathname: true, CaseFold: true}, childPrefix: "a/", want: false},
		{name: "pathname component match", pat: "a*b/*.txt", opts: wildmatch.Options{Pathname: true}, childPrefix: "axb/", want: true},
		{name: "pathname component mismatch", pat: "a*b/*.txt", opts: wildmatch.Options{Pathname: true}, childPrefix: "axc/", want: false},
		{name: "pathname single star depth exceeded", pat: "a/*.txt", opts: wildmatch.Options{Pathname: true}, childPrefix: "a/sub/", want: false},
		{name: "pathname double star depth", pat: "a/**/*.txt", opts: wildmatch.Options{Pathname: true}, childPrefix: "a/sub/deep/", want: true},
		{name: "pathname leading slash at root", pat: "/**", opts: wildmatch.Options{Pathname: true}, childPrefix: "", want: false},
		{name: "pathname leading slash under slash prefix", pat: "/**", opts: wildmatch.Options{Pathname: true}, childPrefix: "/", want: true},
		{name: "pathname empty component before starstar", pat: "a//**", opts: wildmatch.Options{Pathname: true}, childPrefix: "a/", want: false},
		{name: "pathname trailing slash after starstar", pat: "**/a/", opts: wildmatch.Options{Pathname: true}, childPrefix: "a/", want: false},
		{name: "pathname starstar slash slash under slash prefix", pat: "**//foo", opts: wildmatch.Options{Pathname: true}, childPrefix: "/", want: true},
		{name: "pathname starstar slash slash under deep slash prefix", pat: "**//foo", opts: wildmatch.Options{Pathname: true}, childPrefix: "/bar/", want: false},
		{name: "pathname escaped slash starstar", pat: `**\/*.txt`, opts: wildmatch.Options{Pathname: true}, childPrefix: "a/b/", want: true},
		{name: "default consecutive forced slashes", pat: "a//b*", opts: wildmatch.Options{Pathname: false}, childPrefix: "a/", want: false},
		{name: "default consecutive bracket forced slashes", pat: "a[/]/b*", opts: wildmatch.Options{Pathname: false}, childPrefix: "a/", want: false},
		{name: "default trailing forced slash", pat: "a*b/", opts: wildmatch.Options{Pathname: false}, childPrefix: "a/", want: false},
		{name: "default leading slash at root", pat: "/*", opts: wildmatch.Options{Pathname: false}, childPrefix: "", want: false},
		{name: "default leading slash under slash prefix", pat: "/*", opts: wildmatch.Options{Pathname: false}, childPrefix: "/", want: true},
		{name: "default fixed length exhausted", pat: "a/b", opts: wildmatch.Options{Pathname: false}, childPrefix: "a/b/", want: false},
		{name: "default fixed length remaining", pat: "a/b", opts: wildmatch.Options{Pathname: false}, childPrefix: "a/", want: true},
		{name: "non-slash-terminated conservative matchable", pat: "a/*.txt", opts: wildmatch.Options{Pathname: true}, childPrefix: "non/term", want: true},
		{name: "non-slash-terminated unmatchable", pat: "[unclosed", opts: wildmatch.Options{Pathname: true}, childPrefix: "non/term", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := wildmatch.Compile(tc.pat, tc.opts)
			if got := p.CanMatchInSubtree(tc.childPrefix); got != tc.want {
				t.Fatalf("Compile(%q, %+v).CanMatchInSubtree(%q) = %v, want %v",
					tc.pat, tc.opts, tc.childPrefix, got, tc.want)
			}
		})
	}
}

func TestCanMatchInSubtreeSoundnessRapidProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-pathspec-compiled-reuse",
		"REQ-pathspec-pruning",
		"REQ-pathspec-pruning-sound",
	)

	rapid.Check(t, func(rt *rapid.T) {
		opts := wildmatch.Options{
			Pathname: rapid.Bool().Draw(rt, "pathname"),
			CaseFold: rapid.Bool().Draw(rt, "caseFold"),
		}
		patTokens := rapid.SliceOfN(rapid.SampledFrom([]string{
			"*", "**", "**/", "/**", `**\/`, "?", "/", "//", "a", "A", "b", "c.txt",
			"[a-z]", "[!0-9]", "[/]", "[z-a]", "[[:alpha:]]", "[[:upper:]]",
			`\*`, `\/`, `\A`, `\a`, `[`, `\`,
		}), 0, 6).Draw(rt, "patTokens")
		patStr := strings.Join(patTokens, "")
		p := wildmatch.Compile(patStr, opts)

		childPrefix := rapid.SampledFrom([]string{
			"",
			"/",
			"a/",
			"A/",
			"b/",
			"a/b/",
			"/a/",
			"non/term",
			"a//b/",
		}).Draw(rt, "dirPrefix")

		canMatch := p.CanMatchInSubtree(childPrefix)

		for range 8 {
			comps := rapid.SliceOfN(
				rapid.SampledFrom([]string{"a", "A", "b", "c.txt", "x", "*"}),
				1, 3,
			).Draw(rt, "relComps")
			rel := strings.Join(comps, "/")
			if p.Match(childPrefix+rel) && !canMatch {
				rt.Fatalf("unsound pruning: Compile(%q, %+v).Match(%q + %q) = true, but CanMatchInSubtree(%q) = false",
					patStr, opts, childPrefix, rel, childPrefix)
			}
		}
	})
}

func TestWildmatchRapidProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-pathspec-byte-unit",
		"REQ-pathspec-star",
		"REQ-pathspec-question",
		"REQ-pathspec-brackets",
		"REQ-pathspec-named-classes",
		"REQ-pathspec-escape",
		"REQ-pathspec-double-star",
		"REQ-pathspec-other-stars",
		"REQ-pathspec-malformed-pattern",
		"REQ-pathspec-wildmatch-native",
		"REQ-pathspec-compiled-reuse",
	)

	rapid.Check(t, func(rt *rapid.T) {
		rawBytes := rapid.SliceOfN(rapid.ByteRange(0, 255), 0, 24).Draw(rt, "rawBytes")
		text := string(rawBytes)
		opts := wildmatch.Options{
			Pathname: rapid.Bool().Draw(rt, "pathname"),
			CaseFold: rapid.Bool().Draw(rt, "caseFold"),
		}

		// Property 1: Escaping every special byte in text produces a pattern that matches text
		// (when CaseFold is false, or when text has no ASCII uppercase bytes whose escapes do not fold).
		var escaped []byte
		hasUpper := false
		for _, b := range rawBytes {
			if b >= 'A' && b <= 'Z' {
				hasUpper = true
			}
			switch b {
			case '\\', '*', '?', '[':
				escaped = append(escaped, '\\', b)
			default:
				escaped = append(escaped, b)
			}
		}
		if !opts.CaseFold || !hasUpper {
			escPat := wildmatch.Compile(string(escaped), opts)
			if !escPat.Match(text) {
				rt.Fatalf("escaped literal pattern %q failed to match %q (opts=%+v)", string(escaped), text, opts)
			}
		}

		// Property 2: Differential equivalence between compiled Pattern.Match,
		// one-shot Match, and an independent memoized dynamic-programming oracle.
		patTokens := rapid.SliceOfN(rapid.SampledFrom([]string{
			"*", "**", "**/", "/**", `**\/`, "?", "/", "a", "A", "b", "\v", "\f", " ", "\t",
			"[a-z]", "[z-a]", "[!0-9]", "[^a]", "[C-b]", "[[:alnum:]]", "[[:alpha:]]",
			"[[:blank:]]", "[[:cntrl:]]", "[[:digit:]]", "[[:graph:]]",
			"[[:lower:]]", "[[:print:]]", "[[:punct:]]", "[[:space:]]",
			"[[:upper:]]", "[[:xdigit:]]", `\*`, `\/`, `[`, `\`,
		}), 0, 6).Draw(rt, "patTokens")
		patStr := strings.Join(patTokens, "")
		compiled := wildmatch.Compile(patStr, opts)
		got1 := compiled.Match(text)
		got2 := compiled.Match(text)
		gotOneShot := wildmatch.Match(patStr, text, opts)
		wantRef := dpWildmatchReference(patStr, text, opts)
		if got1 != got2 || got1 != gotOneShot || got1 != wantRef {
			rt.Fatalf("mismatch for pattern=%q text=%q opts=%+v: compiled=(%v,%v) oneShot=%v ref=%v",
				patStr, text, opts, got1, got2, gotOneShot, wantRef)
		}
	})
}

func TestCompiler(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-pathspec-compiled-reuse",
		"REQ-pathspec-pruning",
		"REQ-pathspec-pruning-sound",
	)

	compiler := wildmatch.Compiler()
	if compiler == nil {
		t.Fatal("Compiler() returned nil")
	}

	expressions := []string{
		"",
		"a/*.txt",
		"a/**/*.txt",
		"Foo/[A-Z]*.go",
		"[[:upper:]]/*",
		"[unclosed",
		`*\`,
	}
	subjects := []string{
		"",
		"a/file.txt",
		"a/sub/file.txt",
		"foo/bar.go",
		"Foo/Bar.go",
		"x/y",
	}
	prefixes := []string{
		"",
		"/",
		"a/",
		"a/sub/",
		"foo/",
		"Foo/",
		"other/",
	}

	for _, pathname := range []bool{false, true} {
		for _, caseFold := range []bool{false, true} {
			globOpts := pattern.GlobOptions{Pathname: pathname, CaseFold: caseFold}
			wmOpts := wildmatch.Options{Pathname: pathname, CaseFold: caseFold}
			for _, expr := range expressions {
				gotMatcher, cErr := compiler.CompileGlob(expr, globOpts)
				if cErr != nil || gotMatcher == nil {
					t.Fatalf("CompileGlob(%q, %+v) = (%v, %v), want non-nil Matcher and nil err", expr, globOpts, gotMatcher, cErr)
				}
				gotSubtree, ok := gotMatcher.(pattern.SubtreeMatcher)
				if !ok {
					t.Fatalf("CompileGlob(%q, %+v) returned %T, want pattern.SubtreeMatcher", expr, globOpts, gotMatcher)
				}
				direct := wildmatch.Compile(expr, wmOpts)

				for _, subj := range subjects {
					if got, want := gotMatcher.Match(subj), direct.Match(subj); got != want {
						t.Fatalf("CompileGlob(%q, %+v).Match(%q) = %v, want %v", expr, globOpts, subj, got, want)
					}
				}
				for _, pfx := range prefixes {
					if got, want := gotSubtree.CanMatchInSubtree(pfx), direct.CanMatchInSubtree(pfx); got != want {
						t.Fatalf("CompileGlob(%q, %+v).CanMatchInSubtree(%q) = %v, want %v", expr, globOpts, pfx, got, want)
					}
				}
			}
		}
	}
}

func TestCompilerRapidProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-pathspec-compiled-reuse",
		"REQ-pathspec-pruning",
		"REQ-pathspec-pruning-sound",
	)

	compiler := wildmatch.Compiler()
	rapid.Check(t, func(rt *rapid.T) {
		pathname := rapid.Bool().Draw(rt, "pathname")
		caseFold := rapid.Bool().Draw(rt, "caseFold")
		globOpts := pattern.GlobOptions{Pathname: pathname, CaseFold: caseFold}
		wmOpts := wildmatch.Options{Pathname: pathname, CaseFold: caseFold}

		patTokens := rapid.SliceOfN(rapid.SampledFrom([]string{
			"*", "**", "**/", "/**", `**\/`, "?", "/", "//", "a", "A", "b", "c.txt",
			"[a-z]", "[!0-9]", "[/]", "[z-a]", "[[:alpha:]]", "[[:upper:]]",
			`\*`, `\/`, `\A`, `\a`, `[`, `\`,
		}), 0, 6).Draw(rt, "patTokens")
		expr := strings.Join(patTokens, "")

		m, cErr := compiler.CompileGlob(expr, globOpts)
		if cErr != nil || m == nil {
			rt.Fatalf("CompileGlob(%q, %+v) = (%v, %v), want non-nil Matcher and nil err", expr, globOpts, m, cErr)
		}
		sm, ok := m.(pattern.SubtreeMatcher)
		if !ok {
			rt.Fatalf("CompileGlob(%q, %+v) = %T does not satisfy pattern.SubtreeMatcher", expr, globOpts, m)
		}
		direct := wildmatch.Compile(expr, wmOpts)

		for range 6 {
			subjBytes := rapid.SliceOfN(rapid.ByteRange(1, 255), 0, 24).Draw(rt, "subject")
			subj := string(subjBytes)
			if got, want := m.Match(subj), direct.Match(subj); got != want {
				rt.Fatalf("CompileGlob(%q, %+v).Match(%q) = %v, Compile = %v", expr, globOpts, subj, got, want)
			}
		}

		dirPrefix := rapid.SampledFrom([]string{
			"",
			"/",
			"a/",
			"A/",
			"b/",
			"a/b/",
			"/a/",
			"non/term",
			"a//b/",
		}).Draw(rt, "dirPrefix")
		if got, want := sm.CanMatchInSubtree(dirPrefix), direct.CanMatchInSubtree(dirPrefix); got != want {
			rt.Fatalf("CompileGlob(%q, %+v).CanMatchInSubtree(%q) = %v, Compile = %v",
				expr, globOpts, dirPrefix, got, want)
		}
	})
}

// dpWildmatchReference is an independent bottom-up dynamic-programming
// reference evaluator over parsed glob elements used to cross-check the NFA.
func dpWildmatchReference(expr, text string, opts wildmatch.Options) bool {
	type elemKind int
	const (
		elByte elemKind = iota
		elAny
		elSet
		elStar
		elDoubleStarSlash // "**/" matching zero or more slash-terminated components
	)
	type elem struct {
		kind       elemKind
		want       byte
		matchSlash bool
		allowed    [256]bool
	}

	fold := func(b byte) byte {
		if opts.CaseFold && b >= 'A' && b <= 'Z' {
			return b + ('a' - 'A')
		}
		return b
	}

	var elems []elem
	for i := 0; i < len(expr); {
		switch expr[i] {
		case '\\':
			if i+1 >= len(expr) {
				return false
			}
			elems = append(elems, elem{kind: elByte, want: expr[i+1]})
			i += 2
		case '?':
			elems = append(elems, elem{kind: elAny})
			i++
		case '*':
			start := i
			for i < len(expr) && expr[i] == '*' {
				i++
			}
			if !opts.Pathname {
				elems = append(elems, elem{kind: elStar, matchSlash: true})
				continue
			}
			if i-start >= 2 && (start == 0 || expr[start-1] == '/') {
				if i < len(expr) && expr[i] == '/' {
					elems = append(elems, elem{kind: elDoubleStarSlash})
					i++ // consume the paired '/'
					continue
				}
				if i == len(expr) || (i+1 < len(expr) && expr[i] == '\\' && expr[i+1] == '/') {
					elems = append(elems, elem{kind: elStar, matchSlash: true})
					continue
				}
			}
			elems = append(elems, elem{kind: elStar, matchSlash: false})
		case '[':
			allowed, nextPos, ok := parseRefBracket(expr, i+1, opts)
			if !ok {
				return false
			}
			elems = append(elems, elem{kind: elSet, allowed: allowed})
			i = nextPos
		default:
			elems = append(elems, elem{kind: elByte, want: fold(expr[i])})
			i++
		}
	}

	// dp[pi][ti] = whether elems[pi:] matches text[ti:].
	pN, tN := len(elems), len(text)
	dp := make([][]bool, pN+1)
	for pi := range dp {
		dp[pi] = make([]bool, tN+1)
	}
	dp[pN][tN] = true

	for pi := pN - 1; pi >= 0; pi-- {
		el := elems[pi]
		for ti := tN; ti >= 0; ti-- {
			switch el.kind {
			case elByte:
				if ti < tN && fold(text[ti]) == el.want {
					dp[pi][ti] = dp[pi+1][ti+1]
				}
			case elAny:
				if ti < tN && (!opts.Pathname || text[ti] != '/') {
					dp[pi][ti] = dp[pi+1][ti+1]
				}
			case elSet:
				if ti < tN && el.allowed[text[ti]] {
					dp[pi][ti] = dp[pi+1][ti+1]
				}
			case elStar:
				if dp[pi+1][ti] {
					dp[pi][ti] = true
				} else if ti < tN && (el.matchSlash || text[ti] != '/') {
					dp[pi][ti] = dp[pi][ti+1]
				}
			case elDoubleStarSlash:
				// Matches zero components (empty) or any prefix ending at a '/'.
				if dp[pi+1][ti] {
					dp[pi][ti] = true
				} else {
					for end := ti; end < tN; end++ {
						if text[end] == '/' && dp[pi+1][end+1] {
							dp[pi][ti] = true
							break
						}
					}
				}
			}
		}
	}
	return dp[0][0]
}

func parseRefBracket(expr string, start int, opts wildmatch.Options) ([256]bool, int, bool) {
	var allowed [256]bool
	if start >= len(expr) {
		return allowed, len(expr), false
	}
	pos := start
	neg := false
	if expr[pos] == '!' || expr[pos] == '^' {
		neg = true
		pos++
		if pos >= len(expr) {
			return allowed, len(expr), false
		}
	}
	type part struct {
		isRange bool
		isClass bool
		lo, hi  byte
		cls     string
	}
	var parts []part
	first := true
	hasPrev := false
	var prev byte
	for pos < len(expr) {
		if !first && expr[pos] == ']' {
			for b := range 256 {
				raw := byte(b)
				if opts.Pathname && raw == '/' {
					continue
				}
				ch := raw
				if opts.CaseFold && ch >= 'A' && ch <= 'Z' {
					ch += 'a' - 'A'
				}
				hit := false
				for _, pt := range parts {
					if pt.isClass {
						if refInClass(pt.cls, ch, opts.CaseFold) {
							hit = true
							break
						}
					} else if pt.isRange {
						if (ch >= pt.lo && ch <= pt.hi) ||
							(opts.CaseFold && ch >= 'a' && ch <= 'z' && ch-('a'-'A') >= pt.lo && ch-('a'-'A') <= pt.hi) {
							hit = true
							break
						}
					} else if ch == pt.lo {
						hit = true
						break
					}
				}
				allowed[b] = hit != neg
			}
			return allowed, pos + 1, true
		}
		first = false
		if expr[pos] == '-' && hasPrev && pos+1 < len(expr) && expr[pos+1] != ']' {
			pos++
			hi := expr[pos]
			if hi == '\\' {
				pos++
				if pos >= len(expr) {
					return allowed, len(expr), false
				}
				hi = expr[pos]
			}
			parts[len(parts)-1] = part{isRange: true, lo: prev, hi: hi}
			hasPrev = false
			pos++
			continue
		}
		if expr[pos] == '\\' {
			pos++
			if pos >= len(expr) {
				return allowed, len(expr), false
			}
			parts = append(parts, part{lo: expr[pos]})
			prev = expr[pos]
			hasPrev = true
			pos++
			continue
		}
		if expr[pos] == '[' && pos+1 < len(expr) && expr[pos+1] == ':' {
			rel := strings.IndexByte(expr[pos+2:], ']')
			if rel < 0 {
				return allowed, len(expr), false
			}
			end := pos + 2 + rel
			if end > pos+2 && expr[end-1] == ':' {
				name := expr[pos+2 : end-1]
				if !refValidClass(name) {
					return allowed, len(expr), false
				}
				parts = append(parts, part{isClass: true, cls: name})
				hasPrev = false
				pos = end + 1
				continue
			}
		}
		parts = append(parts, part{lo: expr[pos]})
		prev = expr[pos]
		hasPrev = true
		pos++
	}
	return allowed, len(expr), false
}

func refValidClass(name string) bool {
	switch name {
	case "alnum", "alpha", "blank", "cntrl", "digit", "graph", "lower", "print", "punct", "space", "upper", "xdigit":
		return true
	default:
		return false
	}
}

func refInClass(name string, c byte, caseFold bool) bool {
	isLower := c >= 'a' && c <= 'z'
	isUpper := c >= 'A' && c <= 'Z'
	isDigit := c >= '0' && c <= '9'
	isSpace := c == ' ' || c == '\t' || c == '\n' || c == '\r'
	switch name {
	case "alnum":
		return isLower || isUpper || isDigit
	case "alpha":
		return isLower || isUpper
	case "blank":
		return c == ' ' || c == '\t'
	case "cntrl":
		return c < 0x20 || c == 0x7f
	case "digit":
		return isDigit
	case "graph":
		return c >= 0x21 && c <= 0x7e
	case "lower":
		return isLower
	case "print":
		return c >= 0x20 && c <= 0x7e
	case "punct":
		return c >= 0x20 && c <= 0x7e && !isLower && !isUpper && !isDigit && !isSpace
	case "space":
		return isSpace
	case "upper":
		return isUpper || (caseFold && isLower)
	case "xdigit":
		return isDigit || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
	default:
		return false
	}
}
