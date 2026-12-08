package delta_test

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/object/delta"
)

var (
	benchDeltaEncodedSink []byte
	benchDeltaAppliedSink []byte
)

func buildBenchDeltaPayloads() ([]byte, []byte) {
	var baseBuf, targetBuf bytes.Buffer
	for i := range 256 {
		line := fmt.Sprintf("func handleRequest%03d(id int) int { return id*%d + %d }\n", i, i+3, i*17)
		baseBuf.WriteString(line)
		switch {
		case i == 64:
			targetBuf.WriteString("// inserted comment block at 64\n")
			targetBuf.WriteString(line)
		case i%32 == 15:
			fmt.Fprintf(&targetBuf, "func handleRequest%03d(id int) int { return id*%d + %d }\n", i, i+5, i*31)
		default:
			targetBuf.WriteString(line)
		}
	}
	return bytes.Clone(baseBuf.Bytes()), bytes.Clone(targetBuf.Bytes())
}

//gofresh:pure
func BenchmarkDeltaEncode(b *testing.B) {
	base, target := buildBenchDeltaPayloads()
	b.ReportAllocs()
	b.SetBytes(int64(len(target)))
	b.ResetTimer()
	for b.Loop() {
		d := delta.Encode(base, target)
		if len(d) == 0 {
			b.Fatal("empty delta")
		}
		benchDeltaEncodedSink = d
	}
}

//gofresh:pure
func BenchmarkDeltaApply(b *testing.B) {
	base, target := buildBenchDeltaPayloads()
	encoded := delta.Encode(base, target)
	b.ReportAllocs()
	b.SetBytes(int64(len(target)))
	b.ResetTimer()
	for b.Loop() {
		out, err := delta.Apply(base, encoded, 0, 0)
		if err != nil || len(out) != len(target) {
			b.Fatalf("Apply: len=%d want=%d err=%v", len(out), len(target), err)
		}
		benchDeltaAppliedSink = out
	}
}
