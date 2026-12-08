package zlibstream_test

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/lib/zlibstream"
)

var benchZlibBytesSink []byte

func buildBenchSourcePayload(targetBytes int) []byte {
	var buf bytes.Buffer
	buf.Grow(targetBytes + 128)
	for line := 0; buf.Len() < targetBytes; line++ {
		fmt.Fprintf(&buf, "func computeBlockHash%04d(seed uint64) uint64 { return seed*%d ^ 0x%08x }\n",
			line, 31+line%97, uint32(line+1)*0x9e3779b9)
	}
	return bytes.Clone(buf.Bytes()[:targetBytes])
}

func BenchmarkDeflate4KiB(b *testing.B) {
	payload := buildBenchSourcePayload(4096)
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		out, err := zlibstream.Deflate(payload, zlibstream.DefaultCompression)
		if err != nil || len(out) == 0 {
			b.Fatalf("Deflate: %v", err)
		}
		benchZlibBytesSink = out
	}
}

func BenchmarkDeflate64KiB(b *testing.B) {
	payload := buildBenchSourcePayload(65536)
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		out, err := zlibstream.Deflate(payload, zlibstream.DefaultCompression)
		if err != nil || len(out) == 0 {
			b.Fatalf("Deflate: %v", err)
		}
		benchZlibBytesSink = out
	}
}

func BenchmarkInflateBytesExact4KiB(b *testing.B) {
	payload := buildBenchSourcePayload(4096)
	compressed, err := zlibstream.Deflate(payload, zlibstream.DefaultCompression)
	if err != nil {
		b.Fatalf("Deflate: %v", err)
	}
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		out, err := zlibstream.InflateBytesExact(compressed, uint64(len(payload)))
		if err != nil || len(out) != len(payload) {
			b.Fatalf("InflateBytesExact: %v", err)
		}
		benchZlibBytesSink = out
	}
}

func BenchmarkInflateBytesExact64KiB(b *testing.B) {
	payload := buildBenchSourcePayload(65536)
	compressed, err := zlibstream.Deflate(payload, zlibstream.DefaultCompression)
	if err != nil {
		b.Fatalf("Deflate: %v", err)
	}
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		out, err := zlibstream.InflateBytesExact(compressed, uint64(len(payload)))
		if err != nil || len(out) != len(payload) {
			b.Fatalf("InflateBytesExact: %v", err)
		}
		benchZlibBytesSink = out
	}
}
