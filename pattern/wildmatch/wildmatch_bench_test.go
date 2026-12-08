package wildmatch_test

import (
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/pattern/wildmatch"
)

func BenchmarkWildmatchPathnameAndDoubleStar(b *testing.B) {
	rawPatterns := []string{
		"*.go",
		"vendor/**/testdata/*.[ch]",
		"pkg_[0-9][0-9]/**/file_*[02468].go",
		"pkg_03/sub_01/file_0076.go",
		"docs/**/*.md",
		"build/[a-z]*-linux-amd64",
	}
	compiled := make([]*wildmatch.Pattern, len(rawPatterns))
	for i, raw := range rawPatterns {
		compiled[i] = wildmatch.Compile(raw, wildmatch.Options{Pathname: true})
	}

	paths := make([]string, 200)
	for i := range paths {
		paths[i] = fmt.Sprintf("pkg_%02d/sub_%02d/deep/file_%04d.go", i/20, (i/4)%5, i)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		hits := 0
		for _, path := range paths {
			for _, pat := range compiled {
				if pat.Match(path) {
					hits++
				}
			}
		}
		if hits == 0 {
			b.Fatal("expected matches")
		}
	}
}
