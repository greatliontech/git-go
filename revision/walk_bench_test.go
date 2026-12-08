package revision_test

import (
	"context"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision"
)

func BenchmarkWalkTopoOrder(b *testing.B) {
	ctx := context.Background()
	_, tip := buildBenchHistory(b, 300)
	opts := revision.DefaultWalkOptions()
	opts.Order = revision.OrderTopological

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		seen := 0
		_, err := revision.Walk(ctx, revision.WalkDefinition{
			Starts:  []object.Commit{tip},
			Options: opts,
		}, func(revision.WalkEntry) error {
			seen++
			return nil
		})
		if err != nil {
			b.Fatalf("Walk: %v", err)
		}
		if seen != 300 {
			b.Fatalf("Walk: seen=%d, want 300", seen)
		}
	}
}

func BenchmarkWalkPathPruned(b *testing.B) {
	ctx := context.Background()
	_, tip := buildBenchHistory(b, 300)
	opts := revision.DefaultWalkOptions()
	opts.PathSelector = diff.SelectorFunc(func(_ context.Context, in diff.SelectInput) (diff.Selection, error) {
		if in.Kind == diff.SubjectDirectory {
			return diff.Selection{Descendants: diff.DescendantsInclude}, nil
		}
		return diff.Selection{Select: in.Path == "file_03.txt"}, nil
	})

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		seen := 0
		_, err := revision.Walk(ctx, revision.WalkDefinition{
			Starts:  []object.Commit{tip},
			Options: opts,
		}, func(revision.WalkEntry) error {
			seen++
			return nil
		})
		if err != nil {
			b.Fatalf("Walk path pruned: %v", err)
		}
		if seen == 0 {
			b.Fatal("Walk path pruned: seen=0")
		}
	}
}
