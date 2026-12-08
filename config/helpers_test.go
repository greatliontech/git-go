package config_test

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/regex/stdlib"
	"pgregory.net/rapid"
)

func newPOSIXTestCompiler() regex.Compiler {
	return stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
}

func drawConfigSectionKey(t *rapid.T, label string) config.SectionKey {
	sec := rapid.SampledFrom([]string{"core", "remote"}).Draw(t, label+".sec")
	subMode := rapid.IntRange(0, 3).Draw(t, label+".subMode")
	switch subMode {
	case 0, 1:
		sk, err := config.NewSection(sec, "")
		if err != nil {
			t.Fatalf("NewSection: %v", err)
		}
		return sk
	case 2:
		sk, err := config.NewSectionWithEmptySubsection(sec)
		if err != nil {
			t.Fatalf("NewSectionWithEmptySubsection: %v", err)
		}
		return sk
	default:
		sub := rapid.SampledFrom([]string{"origin", "sub \"quote\""}).Draw(t, label+".sub")
		sk, err := config.NewSection(sec, sub)
		if err != nil {
			t.Fatalf("NewSection: %v", err)
		}
		return sk
	}
}

func drawConfigKey(t *rapid.T, label string) config.Key {
	sk := drawConfigSectionKey(t, label)
	name := rapid.SampledFrom([]string{"bare", "url"}).Draw(t, label+".name")
	if sk.Subsection() == "" && sk.HasSubsection() {
		k, err := config.NewKeyWithEmptySubsection(sk.Section(), name)
		if err != nil {
			t.Fatalf("NewKeyWithEmptySubsection: %v", err)
		}
		return k
	}
	k, err := config.NewKey(sk.Section(), sk.Subsection(), name)
	if err != nil {
		t.Fatalf("NewKey: %v", err)
	}
	return k
}

func drawConfigValue(t *rapid.T, label string) string {
	return rapid.SampledFrom([]string{
		"true",
		"false",
		"origin",
		"  leading and trailing  ",
		"value # with hash and ; semi",
		"multi\nline\tval\"quote\\slash",
		"",
	}).Draw(t, label)
}

type fatalfTB interface {
	Helper()
	Fatalf(format string, args ...any)
}

func assertEntriesMatch(tb fatalfTB, got, want []config.Entry) {
	tb.Helper()
	if len(got) != len(want) {
		tb.Fatalf("entry count = %d, want %d\ngot:  %+v\nwant: %+v", len(got), len(want), got, want)
	}
	for i := range want {
		if got[i].Key != want[i].Key || got[i].Value != want[i].Value || got[i].Valueless != want[i].Valueless {
			tb.Fatalf("entry[%d] = (%s, %q, valueless=%v), want (%s, %q, valueless=%v)",
				i,
				got[i].Key, got[i].Value, got[i].Valueless,
				want[i].Key, want[i].Value, want[i].Valueless,
			)
		}
	}
}

func drawValueSelector(t *rapid.T, label string) config.ValueSelector {
	mode := rapid.IntRange(0, 3).Draw(t, label+".mode")
	switch mode {
	case 0:
		return config.SelectAllValues()
	case 1:
		return config.SelectFixedValue(drawConfigValue(t, label+".fixed"))
	case 2:
		return config.SelectValueless()
	default:
		pat := rapid.SampledFrom([]string{"^true$", "!^true$", "origin", "!origin", "line", ".*"}).Draw(t, label+".pat")
		sel, err := config.CompileValueSelector(context.Background(), pat, false, newPOSIXTestCompiler())
		if err != nil {
			panic(fmt.Sprintf("CompileValueSelector(%q): %v", pat, err))
		}
		return sel
	}
}

func buildBenchConfigINI() ([]byte, config.Origin) {
	var buf bytes.Buffer
	buf.WriteString("[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = false\n")
	for i := range 40 {
		fmt.Fprintf(&buf, "[remote \"origin-%02d\"]\n\turl = https://example.com/org/repo-%02d.git\n\tfetch = +refs/heads/*:refs/remotes/origin-%02d/*\n", i, i, i)
		fmt.Fprintf(&buf, "[branch \"feature-%02d\"]\n\tremote = origin-%02d\n\tmerge = refs/heads/feature-%02d # tracked branch\n", i, i, i)
	}
	return bytes.Clone(buf.Bytes()), config.Origin{Scope: config.ScopeLocal, Name: ".git/config"}
}

func mustParseSource(tb fatalfTB, origin config.Origin, raw string) config.Source {
	tb.Helper()
	src, err := config.Parse([]byte(raw), origin)
	if err != nil {
		tb.Fatalf("config.Parse(%s): %v", origin.Name, err)
	}
	return src
}

var testCompileGlob pattern.GlobCompiler = pattern.GlobCompilerFunc(func(pat string, opts pattern.GlobOptions) (pattern.Matcher, error) {
	for i := 0; i < len(pat); i++ {
		if pat[i] == '\\' {
			if i+1 >= len(pat) {
				return nil, nil
			}
			i++
		}
	}
	return simpleGlobMatcher{
		pat:      pat,
		pathname: opts.Pathname,
		caseFold: opts.CaseFold,
	}, nil
})

type simpleGlobMatcher struct {
	pat      string
	pathname bool
	caseFold bool
}

func (m simpleGlobMatcher) Match(input string) bool {
	return globMatchAt(m.pat, 0, input, 0, m.pathname, m.caseFold)
}

func globMatchAt(pat string, pi int, text string, ti int, pathname, caseFold bool) bool {
	for pi < len(pat) {
		if pathname && (pi == 0 || pat[pi-1] == '/') {
			if strings.HasPrefix(pat[pi:], "**/") {
				if globMatchAt(pat, pi+3, text, ti, pathname, caseFold) {
					return true
				}
				for s := ti; s < len(text); s++ {
					if text[s] == '/' && globMatchAt(pat, pi+3, text, s+1, pathname, caseFold) {
						return true
					}
				}
				return false
			}
			if pat[pi:] == "**" {
				return true
			}
		}

		switch pat[pi] {
		case '\\':
			pi++
			if ti >= len(text) || !globBytesMatch(pat[pi], text[ti], caseFold) {
				return false
			}
			pi++
			ti++
		case '*':
			if globMatchAt(pat, pi+1, text, ti, pathname, caseFold) {
				return true
			}
			if ti < len(text) && (!pathname || text[ti] != '/') {
				return globMatchAt(pat, pi, text, ti+1, pathname, caseFold)
			}
			return false
		case '?':
			if ti >= len(text) || (pathname && text[ti] == '/') {
				return false
			}
			pi++
			ti++
		default:
			if ti >= len(text) || !globBytesMatch(pat[pi], text[ti], caseFold) {
				return false
			}
			pi++
			ti++
		}
	}
	return ti == len(text)
}

func globBytesMatch(a, b byte, caseFold bool) bool {
	if caseFold {
		if a >= 'A' && a <= 'Z' {
			a += 'a' - 'A'
		}
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}
	}
	return a == b
}
