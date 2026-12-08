package pktline_test

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/greatliontech/git-go/pktline"
)

func BenchmarkSideband64kMux1MiB(b *testing.B) {
	ctx := context.Background()
	payload := bytes.Repeat([]byte("PACK-STREAM-BENCHMARK-PAYLOAD-64B-0123456789abcdef0123456789abcd"), 16384) // 1 MiB

	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for range b.N {
		mux, err := pktline.NewSidebandMux(pktline.NewWriter(io.Discard), pktline.Sideband64k)
		if err != nil {
			b.Fatal(err)
		}
		for off := 0; off < len(payload); off += 32768 {
			end := min(off+32768, len(payload))
			if _, err := mux.WriteBand(ctx, pktline.BandData, payload[off:end]); err != nil {
				b.Fatal(err)
			}
		}
		if err := mux.Flush(ctx); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSideband64kDemux1MiB(b *testing.B) {
	ctx := context.Background()
	payload := bytes.Repeat([]byte("PACK-STREAM-BENCHMARK-PAYLOAD-64B-0123456789abcdef0123456789abcd"), 16384) // 1 MiB

	var encoded bytes.Buffer
	mux, err := pktline.NewSidebandMux(pktline.NewWriter(&encoded), pktline.Sideband64k)
	if err != nil {
		b.Fatal(err)
	}
	for off := 0; off < len(payload); off += 32768 {
		end := min(off+32768, len(payload))
		if _, err := mux.WriteBand(ctx, pktline.BandData, payload[off:end]); err != nil {
			b.Fatal(err)
		}
	}
	if err := mux.Flush(ctx); err != nil {
		b.Fatal(err)
	}
	wireBytes := encoded.Bytes()

	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	var sink [32768]byte
	for range b.N {
		demux, err := pktline.NewSidebandDemux(pktline.NewReader(bytes.NewReader(wireBytes)), pktline.Sideband64k, nil)
		if err != nil {
			b.Fatal(err)
		}
		total := 0
		for {
			n, rErr := demux.Read(sink[:])
			total += n
			if rErr == io.EOF {
				break
			}
			if rErr != nil {
				b.Fatal(rErr)
			}
		}
		if total != len(payload) {
			b.Fatalf("got %d bytes, want %d", total, len(payload))
		}
	}
}
