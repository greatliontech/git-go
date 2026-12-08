package pattern

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

type stubSubtreeMatcher struct {
	prefix string
}

func (s stubSubtreeMatcher) Match(input string) bool {
	return strings.HasPrefix(input, s.prefix)
}

func (s stubSubtreeMatcher) CanMatchInSubtree(childPrefix string) bool {
	return strings.HasPrefix(childPrefix, s.prefix) || strings.HasPrefix(s.prefix, childPrefix)
}

func TestFuncMatcher(t *testing.T) {
	t.Parallel()

	var nilFn Func
	for _, input := range []string{"", "refs/tags/v1.0.0", "nul\x00byte", "\xff\xfe"} {
		if nilFn.Match(input) {
			t.Fatalf("nil Func matched %q", input)
		}
	}

	var prefixMatcher Matcher = Func(func(s string) bool {
		return strings.HasPrefix(s, "refs/tags/")
	})

	cases := []struct {
		input string
		want  bool
	}{
		{"", false},
		{"refs/tags", false},
		{"refs/tags/", true},
		{"refs/tags/v1.0.0", true},
		{"refs/tags/bin-\x00-\xff", true},
		{"refs/heads/main", false},
	}
	for _, tc := range cases {
		if got := prefixMatcher.Match(tc.input); got != tc.want {
			t.Errorf("Match(%q) = %v, want %v", tc.input, got, tc.want)
		}
	}
}

func TestGlobCompilerFuncAndSubtreeMatcher(t *testing.T) {
	t.Parallel()

	var nilCompiler GlobCompilerFunc
	if got, err := nilCompiler.CompileGlob("*.go", GlobOptions{Pathname: true, CaseFold: true}); got != nil || err != nil {
		t.Fatalf("nil GlobCompilerFunc returned (%v, %v), want (nil, nil)", got, err)
	}

	var seenPat string
	var seenOpts GlobOptions
	errBad := errors.New("bad glob")
	compiler := GlobCompilerFunc(func(pat string, opts GlobOptions) (Matcher, error) {
		seenPat = pat
		seenOpts = opts
		if pat == "[invalid" {
			return nil, errBad
		}
		return stubSubtreeMatcher{prefix: pat}, nil
	})

	if _, err := compiler.CompileGlob("[invalid", GlobOptions{}); !errors.Is(err, errBad) {
		t.Fatalf("CompileGlob(invalid) err = %v, want %v", err, errBad)
	}

	m, err := compiler.CompileGlob("a/b/", GlobOptions{Pathname: true, CaseFold: true})
	if err != nil {
		t.Fatalf("CompileGlob(a/b/) err = %v", err)
	}
	if seenPat != "a/b/" || !seenOpts.Pathname || !seenOpts.CaseFold {
		t.Fatalf("CompileGlob received (%q, %+v)", seenPat, seenOpts)
	}
	sm, ok := m.(SubtreeMatcher)
	if !ok {
		t.Fatalf("expected SubtreeMatcher, got %T", m)
	}
	if !sm.CanMatchInSubtree("a/") || !sm.CanMatchInSubtree("a/b/c/") || sm.CanMatchInSubtree("other/") {
		t.Fatalf("SubtreeMatcher pruning mismatch")
	}
	if !sm.Match("a/b/file.go") || sm.Match("other/file.go") {
		t.Fatalf("SubtreeMatcher.Match mismatch")
	}
}

func TestPatternDecisionAndPathPatternAdapters(t *testing.T) {
	t.Parallel()

	if !DecisionUndecided.Valid() || !DecisionInclude.Valid() || !DecisionExclude.Valid() {
		t.Fatal("defined PatternDecision values must be valid")
	}
	if PatternDecision(2).Valid() || PatternDecision(-2).Valid() {
		t.Fatal("out-of-range PatternDecision must be invalid")
	}
	if DecisionUndecided.String() != "undecided" || DecisionInclude.String() != "include" || DecisionExclude.String() != "exclude" || PatternDecision(9).String() != "PatternDecision(9)" {
		t.Fatalf("PatternDecision.String mismatch")
	}
	if MaxPatternFileSize != 100*1024*1024 {
		t.Fatalf("MaxPatternFileSize = %d, want 100 MiB", MaxPatternFileSize)
	}

	var nilMatcher PathPatternMatcherFunc
	if got := nilMatcher.Match("a/b", false); got != DecisionUndecided {
		t.Fatalf("nil PathPatternMatcherFunc.Match = %v, want DecisionUndecided", got)
	}
	mf := PathPatternMatcherFunc(func(path string, isDir bool) PatternDecision {
		if isDir {
			return DecisionExclude
		}
		if strings.HasSuffix(path, ".go") {
			return DecisionInclude
		}
		return DecisionUndecided
	})
	if mf.Match("a/b", true) != DecisionExclude || mf.Match("a/b.go", false) != DecisionInclude || mf.Match("a/b.txt", false) != DecisionUndecided {
		t.Fatal("PathPatternMatcherFunc returned unexpected decision")
	}

	var nilParser PathPatternParserFunc
	if got, err := nilParser.ParsePathPatterns([]byte("*.go\n")); got != nil || err != nil {
		t.Fatalf("nil PathPatternParserFunc.ParsePathPatterns = (%v, %v), want (nil, nil)", got, err)
	}
	errParse := errors.New("parse error")
	pf := PathPatternParserFunc(func(data []byte) (PathPatternMatcher, error) {
		if len(data) == 0 {
			return nil, errParse
		}
		return mf, nil
	})
	if _, err := pf.ParsePathPatterns(nil); !errors.Is(err, errParse) {
		t.Fatalf("PathPatternParserFunc(nil) err = %v, want %v", err, errParse)
	}
	parsed, err := pf.ParsePathPatterns([]byte("*.go\n"))
	if err != nil || parsed.Match("x.go", false) != DecisionInclude {
		t.Fatalf("PathPatternParserFunc valid = (%v, %v)", parsed, err)
	}
}

func TestRapidFuncMatcherAndGlobCompilerArbitraryByteStrings(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		prefix := rapid.SliceOf(rapid.Byte()).Draw(t, "prefix")
		rawInput := rapid.SliceOf(rapid.Byte()).Draw(t, "input")
		input := string(rawInput)
		opts := GlobOptions{
			Pathname: rapid.Bool().Draw(t, "pathname"),
			CaseFold: rapid.Bool().Draw(t, "caseFold"),
		}

		var nilFn Func
		if nilFn.Match(input) {
			t.Fatalf("nil Func matched arbitrary bytes %x", rawInput)
		}
		var nilComp GlobCompilerFunc
		if m, err := nilComp.CompileGlob(string(prefix), opts); m != nil || err != nil {
			t.Fatal("nil GlobCompilerFunc returned non-nil Matcher or error")
		}

		var gotSeen string
		called := false
		comp := GlobCompilerFunc(func(pat string, gotOpts GlobOptions) (Matcher, error) {
			if gotOpts != opts {
				t.Fatalf("GlobOptions mismatch: got %+v, want %+v", gotOpts, opts)
			}
			return Func(func(s string) bool {
				called = true
				gotSeen = s
				return strings.HasPrefix(s, pat)
			}), nil
		})

		m, err := comp.CompileGlob(string(prefix), opts)
		if err != nil {
			t.Fatalf("CompileGlob err = %v", err)
		}
		got := m.Match(input)
		want := bytes.HasPrefix(rawInput, prefix)
		if !called {
			t.Fatal("compiled Func was not invoked")
		}
		if gotSeen != input {
			t.Fatalf("Func received %x, want exact byte-preserving %x", []byte(gotSeen), rawInput)
		}
		if got != want {
			t.Fatalf("Func.Match(%x) = %v, want %v", rawInput, got, want)
		}
	})
}
