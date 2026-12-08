package stdlib_test

import (
	"context"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/regex/stdlib"
)

var benchStdlibRegexMatchSink regex.Match

func buildBenchStdlibMatcherSubject() string {
	line := "package sample // identifier alpha_beta_42 value=12345 status=committed\n"
	return strings.Repeat(line, 32) + "func TargetSymbol_99(ctx context.Context) error { return nil }\n"
}

func BenchmarkMatcherSearchSequential(b *testing.B) {
	ctx := context.Background()
	comp := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
	subject := buildBenchStdlibMatcherSubject()
	req := regex.NewRequest(subject)
	req.MaxGroups = 2

	for _, tc := range []struct {
		name    string
		dialect regex.Dialect
		pattern string
	}{
		{name: "GoRE2", dialect: regex.DialectGo, pattern: `func\s+([A-Za-z0-9_]+)\(`},
		{name: "POSIXERE", dialect: regex.DialectERE, pattern: `func[[:space:]]+([[:alnum:]_]+)\(`},
	} {
		b.Run(tc.name, func(b *testing.B) {
			m, err := comp.Compile(ctx, tc.pattern, regex.CompileOptions{
				Dialect: tc.dialect,
				Locale:  regex.LocaleC,
			})
			if err != nil {
				b.Fatalf("Compile(%s): %v", tc.name, err)
			}
			b.SetBytes(int64(len(subject)))
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				got, sErr := m.Search(ctx, req)
				if sErr != nil || !got.Matched {
					b.Fatalf("Search(%s) = (%+v, %v), want match", tc.name, got, sErr)
				}
				benchStdlibRegexMatchSink = got
			}
		})
	}
}

func BenchmarkMatcherSearchParallel(b *testing.B) {
	ctx := context.Background()
	comp := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
	m, err := comp.Compile(ctx, `func[[:space:]]+([[:alnum:]_]+)\(`, regex.CompileOptions{
		Dialect: regex.DialectERE,
		Locale:  regex.LocaleC,
	})
	if err != nil {
		b.Fatalf("Compile: %v", err)
	}
	subject := buildBenchStdlibMatcherSubject()
	req := regex.NewRequest(subject)
	req.MaxGroups = 2

	b.SetBytes(int64(len(subject)))
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		var matchedCount int
		for pb.Next() {
			got, sErr := m.Search(ctx, req)
			if sErr != nil || !got.Matched {
				b.Fatalf("Search = (%+v, %v), want match", got, sErr)
			}
			matchedCount++
		}
		if matchedCount < 0 {
			b.Fatal("unreachable negative match count")
		}
	})
}
