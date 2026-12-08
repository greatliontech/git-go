package patch

import (
	"context"
	"testing"
)

var benchPatchFormatBytesSink []byte

func BenchmarkFormatMultiHunkPatch(b *testing.B) {
	ctx := context.Background()
	_, _, _, built := buildBenchPatchFixture(b)
	renderOpts := DefaultRenderOptions()
	sample, err := Format(ctx, built, renderOpts)
	if err != nil || len(sample) == 0 {
		b.Fatalf("Format(sample): %v", err)
	}

	b.SetBytes(int64(len(sample)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		wire, err := Format(ctx, built, renderOpts)
		if err != nil {
			b.Fatalf("Format: %v", err)
		}
		if len(wire) != len(sample) {
			b.Fatalf("Format len=%d, want %d", len(wire), len(sample))
		}
		benchPatchFormatBytesSink = wire
	}
}
