package object_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/object"
)

var (
	benchModifyEntrySink  object.Entry
	benchModifyTreeSink   object.Tree
	benchModifyCommitSink object.Commit
)

func buildBench200FileTree(b *testing.B, blob object.Blob) object.Tree {
	b.Helper()
	ctx := context.Background()
	entries := make([]object.PathEntry, 0, 200)
	for i := range 200 {
		p := fmt.Sprintf("src/pkg_%02d/sub_%02d/file_%03d.go", i/20, (i/5)%4, i)
		entries = append(entries, object.MustNewPathEntry(p, object.ModeRegular, blob))
	}
	root, err := object.PutPaths(ctx, object.SHA1, nil, entries...)
	if err != nil {
		b.Fatalf("PutPaths(seed): %v", err)
	}
	return root
}

//gofresh:pure
func BenchmarkPathWalkAndFollowPath(b *testing.B) {
	ctx := context.Background()
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("payload\n"))
	if err != nil {
		b.Fatalf("NewBlob: %v", err)
	}
	root := buildBench200FileTree(b, blob)

	b.Run("LookupPath_Depth4_200Files", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			ent, err := object.LookupPath(ctx, root, "src/pkg_07/sub_02/file_152.go")
			if err != nil {
				b.Fatal(err)
			}
			benchModifyEntrySink = ent
		}
	})
}

//gofresh:pure
func BenchmarkModifiers(b *testing.B) {
	ctx := context.Background()
	b1, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("one\n"))
	if err != nil {
		b.Fatalf("NewBlob(b1): %v", err)
	}
	b2, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("two\n"))
	if err != nil {
		b.Fatalf("NewBlob(b2): %v", err)
	}
	baseTree := buildBench200FileTree(b, b1)
	ident := object.Identity{
		Name:  "Alice Developer",
		Email: "alice@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}
	baseCommit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      baseTree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("Initial commit\n"),
	})
	if err != nil {
		b.Fatalf("NewCommit: %v", err)
	}

	leafEntry := object.MustNewPathEntry("src/pkg_07/sub_02/file_152.go", object.ModeRegular, b2)
	batchEdits := []object.TreeEdit{
		object.MustNewTreeEdit("src/pkg_07/sub_02/file_152.go", object.ModeRegular, b2),
		object.DeleteTreeEdit("src/pkg_03/sub_01/file_067.go"),
		object.MustNewTreeEdit("src/pkg_09/sub_03/new_file.go", object.ModeRegular, b2),
	}
	updatedMsg := object.NewStringContent("Updated\n")

	b.Run("PutPaths_UpdateLeaf", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			tr, err := object.PutPaths(ctx, object.SHA1, baseTree, leafEntry)
			if err != nil {
				b.Fatal(err)
			}
			benchModifyTreeSink = tr
		}
	})

	b.Run("ModifyTree_Batch", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			tr, err := object.ModifyTree(ctx, object.SHA1, baseTree, batchEdits...)
			if err != nil {
				b.Fatal(err)
			}
			benchModifyTreeSink = tr
		}
	})

	b.Run("ModifyCommit", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			cm, err := object.ModifyCommit(ctx, baseCommit, func(spec *object.CommitSpec) {
				spec.Message = updatedMsg
			})
			if err != nil {
				b.Fatal(err)
			}
			benchModifyCommitSink = cm
		}
	})
}
