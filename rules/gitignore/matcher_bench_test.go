package gitignore_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/rules/gitignore"
)

func BenchmarkMatcherCheck500Paths(b *testing.B) {
	ctx := context.Background()
	tree := gitignore.BytesTreeSource(map[string]gitignore.ByteTreeEntry{
		".gitignore":               {Data: []byte("build/\n*.tmp\n*.swp\nvendor/**/cache/\n!keep.tmp\n")},
		"pkg_02/.gitignore":        {Data: []byte("generated/*.pb.go\n!generated/keep.pb.go\n")},
		"pkg_05/sub_02/.gitignore": {Data: []byte("*.local\n")},
	})
	localIgnore := gitignore.NewBytesSource(
		gitignore.SourceLocal,
		"info/exclude",
		[]byte("*.bak\ncoverage.out\n"),
	)
	matcher, err := gitignore.NewMatcher(ctx, gitignore.Options{
		Tree: tree,
		ExternalSources: gitignore.ExpandExternalEntries(
			[]gitignore.ExternalEntry{gitignore.StandardExcludes()},
			nil,
			localIgnore,
		),
	})
	if err != nil {
		b.Fatal(err)
	}

	paths := make([]string, 500)
	for i := range paths {
		switch {
		case i%15 == 0:
			paths[i] = fmt.Sprintf("pkg_%02d/generated/msg_%03d.pb.go", i/50, i)
		case i%11 == 0:
			paths[i] = fmt.Sprintf("pkg_%02d/sub_%02d/scratch_%03d.tmp", i/50, (i/10)%5, i)
		default:
			paths[i] = fmt.Sprintf("pkg_%02d/sub_%02d/file_%04d.go", i/50, (i/10)%5, i)
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		ignoredCount := 0
		for _, p := range paths {
			ok, err := matcher.IsIgnored(ctx, p, false)
			if err != nil {
				b.Fatal(err)
			}
			if ok {
				ignoredCount++
			}
		}
		if ignoredCount == 0 {
			b.Fatal("expected ignored paths")
		}
	}
}
