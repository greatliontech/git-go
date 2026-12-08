package pack_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
)

var (
	benchIngestResultSink *pack.IngestResult
	benchIngestObjSink    int
)

type benchCountingPersister struct{}

func (benchCountingPersister) Persist(_ context.Context, objs ...object.Object) error {
	benchIngestObjSink += len(objs)
	return nil
}

func BenchmarkPackIngestDelta(b *testing.B) {
	ctx := context.Background()
	src, ids := buildBenchPackObjects(b)
	wOpts := pack.DefaultWriteOptions()
	wOpts.PathWalk = true
	written, err := pack.Write(ctx, src, ids, wOpts)
	if err != nil {
		b.Fatal(err)
	}
	packBytes := written.PackBytes
	ingOpts := pack.DefaultIngestOptions()
	ingOpts.Store = benchCountingPersister{}
	ingOpts.RecordEntries = true

	b.ReportAllocs()
	b.SetBytes(int64(len(packBytes)))
	b.ResetTimer()
	for range b.N {
		res, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(packBytes), ingOpts)
		if err != nil {
			b.Fatalf("pack.Ingest: %v", err)
		}
		if len(res.Entries) != len(ids) {
			b.Fatalf("pack.Ingest: got %d entries, want %d", len(res.Entries), len(ids))
		}
		benchIngestResultSink = res
	}
}
