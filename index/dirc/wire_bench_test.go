package dirc_test

import (
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/index/dirc"
	"github.com/greatliontech/git-go/object"
)

var (
	benchDircWireSink  []byte
	benchDircIndexSink *index.Index
)

func buildBenchIndex(b *testing.B, count int) *index.Index {
	b.Helper()
	idx := index.New(object.SHA1)
	var raw [object.SHA1RawSize]byte
	for i := range count {
		raw[0] = byte(i >> 8)
		raw[1] = byte(i)
		raw[2] = 0x5a
		id, err := object.IDFromRawBytes(object.SHA1, raw[:])
		if err != nil {
			b.Fatal(err)
		}
		path := fmt.Sprintf("pkg/sub_%02d/dir_%02d/source_file_%04d.go", i/100, (i/10)%10, i)
		if err := idx.Set(index.Entry{
			Path:  path,
			Mode:  object.ModeRegular,
			ID:    id,
			Stage: index.StageMerged,
			Stat: index.Stat{
				MTimeSec: 1700000000,
				Size:     uint32(1024 + i),
			},
		}); err != nil {
			b.Fatal(err)
		}
	}
	return idx
}

func BenchmarkEncodeV2(b *testing.B) {
	idx := buildBenchIndex(b, 1500)
	sample, err := dirc.Encode(idx, dirc.EncodeOptions{Version: 2})
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(sample)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		wire, err := dirc.Encode(idx, dirc.EncodeOptions{Version: 2})
		if err != nil {
			b.Fatalf("Encode V2: %v", err)
		}
		if len(wire) != len(sample) {
			b.Fatalf("Encode V2 len=%d, want %d", len(wire), len(sample))
		}
		benchDircWireSink = wire
	}
}

func BenchmarkDecodeV2(b *testing.B) {
	idx := buildBenchIndex(b, 1500)
	wire, err := dirc.Encode(idx, dirc.EncodeOptions{Version: 2})
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.SetBytes(int64(len(wire)))
	b.ResetTimer()
	for range b.N {
		dec, err := dirc.Decode(wire, dirc.DecodeOptions{Format: object.SHA1})
		if err != nil {
			b.Fatalf("Decode V2: %v", err)
		}
		if dec.EntryCount() != 1500 {
			b.Fatalf("Decode V2: len=%d, want 1500", dec.EntryCount())
		}
		benchDircIndexSink = dec
	}
}

func BenchmarkEncodeV4PrefixCompressed(b *testing.B) {
	idx := buildBenchIndex(b, 1500)
	sample, err := dirc.Encode(idx, dirc.EncodeOptions{Version: 4})
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(sample)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		wire, err := dirc.Encode(idx, dirc.EncodeOptions{Version: 4})
		if err != nil {
			b.Fatalf("Encode V4: %v", err)
		}
		if len(wire) != len(sample) {
			b.Fatalf("Encode V4 len=%d, want %d", len(wire), len(sample))
		}
		benchDircWireSink = wire
	}
}

func BenchmarkDecodeV4PrefixCompressed(b *testing.B) {
	idx := buildBenchIndex(b, 1500)
	wire, err := dirc.Encode(idx, dirc.EncodeOptions{Version: 4})
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.SetBytes(int64(len(wire)))
	b.ResetTimer()
	for range b.N {
		dec, err := dirc.Decode(wire, dirc.DecodeOptions{Format: object.SHA1})
		if err != nil {
			b.Fatalf("Decode V4: %v", err)
		}
		if dec.EntryCount() != 1500 {
			b.Fatalf("Decode V4: len=%d, want 1500", dec.EntryCount())
		}
		benchDircIndexSink = dec
	}
}
