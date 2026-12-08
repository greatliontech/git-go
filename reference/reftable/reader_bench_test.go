package reftable

import (
	"bytes"
	"context"
	"testing"

	"github.com/greatliontech/git-go/object"
)

var (
	benchReftableTableSink    *TableReader
	benchReftableRecSink      RefRecord
	benchReftableReadCountSnk int
)

func BenchmarkOpenTable1000Refs(b *testing.B) {
	recs := buildBenchRefRecords(1000)
	tableBytes, err := WriteTable(object.SHA1, 1, 1, recs, nil, DefaultWriterOptions())
	if err != nil {
		b.Fatalf("WriteTable: %v", err)
	}
	readerAt := bytes.NewReader(tableBytes)

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		tr, err := OpenTable(readerAt, int64(len(tableBytes)), object.SHA1)
		if err != nil {
			b.Fatalf("OpenTable: %v", err)
		}
		benchReftableTableSink = tr
	}
}

func BenchmarkReaderLookup1000Refs(b *testing.B) {
	ctx := context.Background()
	recs := buildBenchRefRecords(1000)
	tableBytes, err := WriteTable(object.SHA1, 1, 1, recs, nil, DefaultWriterOptions())
	if err != nil {
		b.Fatalf("WriteTable: %v", err)
	}
	tr, err := OpenTable(bytes.NewReader(tableBytes), int64(len(tableBytes)), object.SHA1)
	if err != nil {
		b.Fatalf("OpenTable: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		rec, ok, err := tr.LookupRefRecord(ctx, recs[i%len(recs)].Name)
		if err != nil || !ok {
			b.Fatalf("LookupRefRecord: ok=%v err=%v", ok, err)
		}
		benchReftableRecSink = rec
	}
}

func BenchmarkReaderScan1000Refs(b *testing.B) {
	ctx := context.Background()
	recs := buildBenchRefRecords(1000)
	tableBytes, err := WriteTable(object.SHA1, 1, 1, recs, nil, DefaultWriterOptions())
	if err != nil {
		b.Fatalf("WriteTable: %v", err)
	}
	tr, err := OpenTable(bytes.NewReader(tableBytes), int64(len(tableBytes)), object.SHA1)
	if err != nil {
		b.Fatalf("OpenTable: %v", err)
	}

	b.SetBytes(int64(len(tableBytes)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		seen := 0
		err := tr.EachRefRecord(ctx, "", func(rec RefRecord) error {
			seen++
			benchReftableRecSink = rec
			return nil
		})
		if err != nil || seen != 1000 {
			b.Fatalf("EachRefRecord: seen=%d err=%v", seen, err)
		}
		benchReftableReadCountSnk = seen
	}
}
