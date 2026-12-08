package object_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
)

var (
	benchWalkCountSink    int
	benchPersistBatchSink []object.PersistEntry
)

type benchCheckerFunc func(context.Context, object.ID) (bool, error)

func (f benchCheckerFunc) Has(ctx context.Context, id object.ID) (bool, error) {
	return f(ctx, id)
}

func buildBenchUnpersistedSubgraph(b *testing.B) (object.Tag, int) {
	b.Helper()
	ctx := context.Background()
	ident := object.Identity{
		Name:  "Ada Lovelace",
		Email: "ada@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}

	const (
		numFiles   = 16
		numCommits = 20
	)
	entries := make([]object.Entry, numFiles)
	seen := make(map[object.ID]struct{}, 128)
	for f := range numFiles {
		blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(fmt.Sprintf("initial file %02d\n", f)))
		if err != nil {
			b.Fatal(err)
		}
		seen[blob.ID()] = struct{}{}
		ent, err := object.NewEntry(fmt.Sprintf("file_%02d.go", f), object.ModeRegular, blob)
		if err != nil {
			b.Fatal(err)
		}
		entries[f] = ent
	}

	var prev object.Commit
	for c := range numCommits {
		if c > 0 {
			f := c % numFiles
			blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(fmt.Sprintf("updated file %02d at rev %02d\n", f, c)))
			if err != nil {
				b.Fatal(err)
			}
			seen[blob.ID()] = struct{}{}
			ent, err := object.NewEntry(fmt.Sprintf("file_%02d.go", f), object.ModeRegular, blob)
			if err != nil {
				b.Fatal(err)
			}
			entries[f] = ent
		}
		tree, err := object.NewTree(ctx, object.SHA1, entries)
		if err != nil {
			b.Fatal(err)
		}
		seen[tree.ID()] = struct{}{}
		var parents []object.Commit
		if prev != nil {
			parents = []object.Commit{prev}
		}
		commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree:      tree,
			Parents:   parents,
			Author:    ident,
			Committer: ident,
			Message:   object.NewStringContent(fmt.Sprintf("commit %02d\n", c)),
		})
		if err != nil {
			b.Fatal(err)
		}
		seen[commit.ID()] = struct{}{}
		prev = commit
	}

	tag, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  prev,
		Name:    "v1.0.0",
		Tagger:  opt.Of(ident),
		Message: object.NewStringContent("release v1.0.0\n"),
	})
	if err != nil {
		b.Fatal(err)
	}
	seen[tag.ID()] = struct{}{}
	return tag, len(seen)
}

//gofresh:pure
func BenchmarkWalkUnpersistedSubgraph(b *testing.B) {
	ctx := context.Background()
	rootTag, wantCount := buildBenchUnpersistedSubgraph(b)
	neverPersisted := benchCheckerFunc(func(context.Context, object.ID) (bool, error) {
		return false, nil
	})

	b.Run("WalkUnpersisted", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			count := 0
			err := object.WalkUnpersisted(ctx, neverPersisted, func(object.Object) error {
				count++
				return nil
			}, rootTag)
			if err != nil || count != wantCount {
				b.Fatalf("WalkUnpersisted = (%d, %v), want (%d, nil)", count, err, wantCount)
			}
			benchWalkCountSink = count
		}
	})

	b.Run("CollectPersistBatch", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			batch, err := object.CollectPersistBatch(ctx, object.SHA1, neverPersisted, nil, rootTag)
			if err != nil || len(batch) != wantCount {
				b.Fatalf("CollectPersistBatch = (%d, %v), want (%d, nil)", len(batch), err, wantCount)
			}
			benchPersistBatchSink = batch
		}
	})
}
