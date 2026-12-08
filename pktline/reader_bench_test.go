package pktline_test

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/pktline"
)

var benchPktReaderPacketSink pktline.Packet

func BenchmarkReaderReadPackets500(b *testing.B) {
	ctx := context.Background()
	var buf bytes.Buffer
	wr := pktline.NewWriter(&buf)
	for i := range 500 {
		line := fmt.Sprintf("want %040x refs/heads/branch_%04d\n", i+1, i)
		if _, err := wr.WriteData(ctx, []byte(line)); err != nil {
			b.Fatalf("WriteData: %v", err)
		}
	}
	if err := wr.WriteFlush(ctx); err != nil {
		b.Fatalf("WriteFlush: %v", err)
	}
	wire := bytes.Clone(buf.Bytes())

	b.SetBytes(int64(len(wire)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		rd := pktline.NewReader(bytes.NewReader(wire))
		count := 0
		for {
			pkt, err := rd.ReadPacket(ctx)
			if err != nil {
				b.Fatalf("ReadPacket: %v", err)
			}
			benchPktReaderPacketSink = pkt
			if pkt.Kind == pktline.KindFlush {
				break
			}
			count++
		}
		if count != 500 {
			b.Fatalf("count=%d, want 500", count)
		}
	}
}
