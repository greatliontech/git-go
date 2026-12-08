package pack_test

import (
	"context"
	"testing"

	"github.com/greatliontech/git-go/object/pack"
)

var benchPackWriteBytesSink []byte

func BenchmarkPackWriteDelta(b *testing.B) {
	ctx := context.Background()
	src, ids := buildBenchPackObjects(b)
	opts := pack.DefaultWriteOptions()
	opts.PathWalk = true

	sample, err := pack.Write(ctx, src, ids, opts)
	if err != nil || len(sample.PackBytes) == 0 {
		b.Fatalf("pack.Write(sample): %v", err)
	}

	b.SetBytes(int64(len(sample.PackBytes)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		res, err := pack.Write(ctx, src, ids, opts)
		if err != nil {
			b.Fatalf("pack.Write: %v", err)
		}
		if len(res.PackBytes) == 0 {
			b.Fatal("pack.Write returned empty PackBytes")
		}
		benchPackWriteBytesSink = res.PackBytes
	}
}
