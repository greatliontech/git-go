package reftable

import (
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/object"
)

var benchReftableWireSink []byte

func buildBenchRefRecords(count int) []RefRecord {
	recs := make([]RefRecord, count)
	for i := range count {
		recs[i] = RefRecord{
			Name:        fmt.Sprintf("refs/heads/team_%02d/branch_%04d", i/50, i),
			UpdateIndex: 1,
			Type:        RefTypeDirect,
			ID:          byteOID(object.SHA1, byte(1+(i%250))),
		}
	}
	return recs
}

func BenchmarkWriteTable1000Refs(b *testing.B) {
	recs := buildBenchRefRecords(1000)
	opts := DefaultWriterOptions()
	sample, err := WriteTable(object.SHA1, 1, 1, recs, nil, opts)
	if err != nil {
		b.Fatalf("WriteTable(sample): %v", err)
	}

	b.SetBytes(int64(len(sample)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		raw, err := WriteTable(object.SHA1, 1, 1, recs, nil, opts)
		if err != nil || len(raw) != len(sample) {
			b.Fatalf("WriteTable: len=%d err=%v", len(raw), err)
		}
		benchReftableWireSink = raw
	}
}
