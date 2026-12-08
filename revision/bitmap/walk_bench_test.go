package bitmap_test

import (
	"context"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/bitmap"
)

func BenchmarkBitmapWalkObjects100Commits(b *testing.B) {
	ctx := context.Background()
	store, space, cands, tipID, baseID := buildBenchBitmapFixture(b, 100)
	opts := bitmap.DefaultWriteOptions()
	opts.Candidates = cands
	built, err := bitmap.Build(ctx, store, space, opts)
	if err != nil {
		b.Fatal(err)
	}
	wrapped, err := bitmap.WrapReader(store, built.Family, bitmap.DefaultReaderOptions())
	if err != nil {
		b.Fatal(err)
	}
	tipObj, err := wrapped.Object(ctx, tipID)
	if err != nil {
		b.Fatal(err)
	}
	baseObj, err := wrapped.Object(ctx, baseID)
	if err != nil {
		b.Fatal(err)
	}
	def := revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{
			Starts:   []object.Commit{tipObj.(object.Commit)},
			Excludes: []object.Commit{baseObj.(object.Commit)},
		},
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		seen := 0
		_, err := revision.WalkObjects(ctx, wrapped, def, func(revision.ObjectWalkEntry) error {
			seen++
			return nil
		})
		if err != nil {
			b.Fatalf("WalkObjects: %v", err)
		}
		if seen == 0 {
			b.Fatal("WalkObjects: seen=0")
		}
	}
}
