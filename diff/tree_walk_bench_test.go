package diff_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
)

func buildNestedBenchTree(b *testing.B, modifyEvery int) (object.Tree, object.Tree) {
	b.Helper()
	ctx := context.Background()

	buildSide := func(isNew bool) object.Tree {
		topEntries := make([]object.Entry, 0, 20)
		for d := range 20 {
			subEntries := make([]object.Entry, 0, 50)
			for f := range 50 {
				idx := d*50 + f
				payload := fmt.Sprintf("blob-%04d-base\n", idx)
				if isNew && idx%modifyEvery == 0 {
					payload = fmt.Sprintf("blob-%04d-modified\n", idx)
				}
				bl, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(payload))
				if err != nil {
					b.Fatal(err)
				}
				ent, err := object.NewEntry(fmt.Sprintf("file_%02d.go", f), object.ModeRegular, bl)
				if err != nil {
					b.Fatal(err)
				}
				subEntries = append(subEntries, ent)
			}
			subTree, err := object.NewTree(ctx, object.SHA1, subEntries)
			if err != nil {
				b.Fatal(err)
			}
			topEnt, err := object.NewEntry(fmt.Sprintf("pkg_%02d", d), object.ModeDir, subTree)
			if err != nil {
				b.Fatal(err)
			}
			topEntries = append(topEntries, topEnt)
		}
		root, err := object.NewTree(ctx, object.SHA1, topEntries)
		if err != nil {
			b.Fatal(err)
		}
		return root
	}

	return buildSide(false), buildSide(true)
}

func BenchmarkWalkSparseChanges1000Files(b *testing.B) {
	ctx := context.Background()
	oldTree, newTree := buildNestedBenchTree(b, 250)
	opts := diff.DefaultTreeWalkOptions()

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		diffs := 0
		for _, err := range diff.WalkTrees(ctx, oldTree, newTree, opts) {
			if err != nil {
				b.Fatal(err)
			}
			diffs++
		}
		if diffs != 4 {
			b.Fatalf("got %d diffs, want 4", diffs)
		}
	}
}

func BenchmarkWalkBroadChanges1000Files(b *testing.B) {
	ctx := context.Background()
	oldTree, newTree := buildNestedBenchTree(b, 5)
	opts := diff.DefaultTreeWalkOptions()

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		diffs := 0
		for _, err := range diff.WalkTrees(ctx, oldTree, newTree, opts) {
			if err != nil {
				b.Fatal(err)
			}
			diffs++
		}
		if diffs != 200 {
			b.Fatalf("got %d diffs, want 200", diffs)
		}
	}
}
