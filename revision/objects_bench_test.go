package revision_test

import (
	"context"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision"
)

func BenchmarkWalkObjectsReachable(b *testing.B) {
	ctx := context.Background()
	store, tip := buildBenchHistory(b, 200)
	def := revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{
			Starts: []object.Commit{tip},
		},
		Options: revision.DefaultObjectWalkOptions(),
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		seen := 0
		_, err := revision.WalkObjects(ctx, store, def, func(revision.ObjectWalkEntry) error {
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
