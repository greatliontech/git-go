package git_test

import (
	"context"
	"testing"

	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/gitdir"
)

var benchRootOpenFormatSink string

func BenchmarkOpen1000CommitRepo(b *testing.B) {
	ctx := context.Background()
	srcDir := buildBenchRoot1000Commit1000FileRepo(b)
	opts := git.DefaultOpenOptions()

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		repo, err := git.Open(ctx, srcDir, opts)
		if err != nil {
			b.Fatalf("git.Open: %v", err)
		}
		fmtName := repo.Format().String()
		if err := gitdir.Close(repo); err != nil {
			b.Fatalf("gitdir.Close: %v", err)
		}
		benchRootOpenFormatSink = fmtName
	}
}
