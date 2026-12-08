package pktline_test

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/pktline"
)

var benchPktWriterBytesSink []byte

func BenchmarkWriterWritePackets500(b *testing.B) {
	ctx := context.Background()
	lines := make([][]byte, 500)
	totalWireBytes := 4 // trailing 0000 flush packet
	for i := range lines {
		lines[i] = fmt.Appendf(nil, "want %040x refs/heads/branch_%04d\n", i+1, i)
		totalWireBytes += 4 + len(lines[i])
	}
	var buf bytes.Buffer
	buf.Grow(totalWireBytes)

	b.SetBytes(int64(totalWireBytes))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		buf.Reset()
		wr := pktline.NewWriter(&buf)
		for _, line := range lines {
			if _, err := wr.WriteData(ctx, line); err != nil {
				b.Fatalf("WriteData: %v", err)
			}
		}
		if err := wr.WriteFlush(ctx); err != nil {
			b.Fatalf("WriteFlush: %v", err)
		}
		if buf.Len() != totalWireBytes {
			b.Fatalf("buf.Len()=%d, want %d", buf.Len(), totalWireBytes)
		}
		benchPktWriterBytesSink = buf.Bytes()
	}
}
