package bitmap_test

import (
	"context"
	"testing"

	"github.com/greatliontech/git-go/revision/bitmap"
)

func BenchmarkBitmapBuild100Commits(b *testing.B) {
	ctx := context.Background()
	store, space, cands, _, _ := buildBenchBitmapFixture(b, 100)
	opts := bitmap.DefaultWriteOptions()
	opts.Candidates = cands

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		built, err := bitmap.Build(ctx, store, space, opts)
		if err != nil {
			b.Fatalf("Build: %v", err)
		}
		if built.File.EntryCount() == 0 {
			b.Fatal("Build returned 0 entries")
		}
	}
}
