package patch

import (
	"context"
	"testing"

	"github.com/greatliontech/git-go/object"
)

var benchPatchApplyBytesSink []byte

func BenchmarkParseAndApplyMultiHunkPatch(b *testing.B) {
	ctx := context.Background()
	oldBytes, wire, _, _ := buildBenchPatchFixture(b)
	state := FileState{
		Path:    "handlers.go",
		Present: true,
		Mode:    object.ModeRegular,
		Content: oldBytes,
	}
	opts := DefaultApplyOptions()

	b.SetBytes(int64(len(oldBytes) + len(wire)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		out, err := ApplyWireBytes(ctx, state, wire, opts)
		if err != nil {
			b.Fatalf("ApplyWireBytes: %v", err)
		}
		if len(out.ResultContent) == 0 {
			b.Fatal("ApplyWireBytes returned empty ResultContent")
		}
		benchPatchApplyBytesSink = out.ResultContent
	}
}
