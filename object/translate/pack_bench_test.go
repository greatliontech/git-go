package translate

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
)

var benchTranslatePackResultSink PackPublishResult

func buildBenchSHA1PackStream(b *testing.B, numCommits int) []byte {
	b.Helper()
	ctx := context.Background()
	src := newFakeMemStore(object.SHA1)

	const numFiles = 20
	entries := make([]object.Entry, numFiles)
	var ids []object.ID
	for f := range numFiles {
		blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(fmt.Sprintf("package xlat\n\nconst File%02d = %d\n", f, f)))
		if err != nil {
			b.Fatalf("NewBlob: %v", err)
		}
		if err := src.Persist(ctx, blob); err != nil {
			b.Fatalf("Persist(blob): %v", err)
		}
		ids = append(ids, blob.ID())
		ent, err := object.NewEntry(fmt.Sprintf("file_%02d.go", f), object.ModeRegular, blob)
		if err != nil {
			b.Fatalf("NewEntry: %v", err)
		}
		entries[f] = ent
	}

	var prev object.Commit
	for c := range numCommits {
		f := c % numFiles
		blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(fmt.Sprintf("package xlat\n\nconst File%02d = %d\n", f, 1000+c)))
		if err != nil {
			b.Fatalf("NewBlob(%d): %v", c, err)
		}
		if err := src.Persist(ctx, blob); err != nil {
			b.Fatalf("Persist(blob %d): %v", c, err)
		}
		ids = append(ids, blob.ID())
		ent, err := object.NewEntry(fmt.Sprintf("file_%02d.go", f), object.ModeRegular, blob)
		if err != nil {
			b.Fatalf("NewEntry(%d): %v", c, err)
		}
		entries[f] = ent
		tr, err := object.NewTree(ctx, object.SHA1, entries)
		if err != nil {
			b.Fatalf("NewTree(%d): %v", c, err)
		}
		if err := src.Persist(ctx, tr); err != nil {
			b.Fatalf("Persist(tree %d): %v", c, err)
		}
		ids = append(ids, tr.ID())

		var parents []object.Commit
		if prev != nil {
			parents = []object.Commit{prev}
		}
		actor := testIdent()
		actor.When.Seconds += int64(c)
		cm, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree:      tr,
			Parents:   parents,
			Author:    actor,
			Committer: actor,
			Message:   object.NewStringContent(fmt.Sprintf("translate commit %d\n", c)),
		})
		if err != nil {
			b.Fatalf("NewCommit(%d): %v", c, err)
		}
		if err := src.Persist(ctx, cm); err != nil {
			b.Fatalf("Persist(commit %d): %v", c, err)
		}
		ids = append(ids, cm.ID())
		prev = cm
	}

	ids = object.NormalizeIDSet(ids)
	wRes, err := pack.Write(ctx, src, ids, pack.DefaultWriteOptions())
	if err != nil {
		b.Fatalf("pack.Write: %v", err)
	}
	return wRes.PackBytes
}

func BenchmarkIngestPackSHA1ToSHA256Compat(b *testing.B) {
	ctx := context.Background()
	packBytes := buildBenchSHA1PackStream(b, 100)
	opts := DefaultPackIngestOptions()

	base := newFakeMemStore(object.SHA1)
	tbl, err := NewMemoryTable(object.SHA1, "mem://idx")
	if err != nil {
		b.Fatalf("NewMemoryTable: %v", err)
	}
	openOpts := DefaultOpenOptions()
	openOpts.Table = tbl
	ts, err := OpenTranslatingStore(ctx, base, openOpts)
	if err != nil {
		b.Fatalf("OpenTranslatingStore: %v", err)
	}

	b.SetBytes(int64(len(packBytes)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		clear(base.objs)
		if err := tbl.ReplaceAll(ctx); err != nil {
			b.Fatalf("ReplaceAll: %v", err)
		}
		res, err := IngestPack(ctx, ts, bytes.NewReader(packBytes), opts)
		if err != nil {
			b.Fatalf("IngestPack: %v", err)
		}
		benchTranslatePackResultSink = res
	}
}
