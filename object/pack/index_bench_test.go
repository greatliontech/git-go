package pack_test

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
)

var (
	benchPackIndexEntrySink   pack.IndexEntry
	benchPackIndexBytesSink   []byte
	benchPackIndexDecodedSink *pack.Index
)

func buildBenchPackIndexFixture(b *testing.B, count int) ([]pack.IndexEntry, object.ID, []byte, *pack.Index) {
	b.Helper()
	ids := make([]object.ID, count)
	for i := range count {
		var raw [20]byte
		binary.BigEndian.PutUint64(raw[0:8], uint64(i+1)*0x9e3779b97f4a7c15)
		binary.BigEndian.PutUint64(raw[8:16], uint64(i+1)*0xbf58476d1ce4e5b9)
		binary.BigEndian.PutUint32(raw[16:20], uint32(i+1)*0x85ebca6b)
		id, err := object.IDFromRawBytes(object.SHA1, raw[:])
		if err != nil {
			b.Fatal(err)
		}
		ids[i] = id
	}
	object.SortIDs(ids)

	entries := make([]pack.IndexEntry, count)
	for i, id := range ids {
		entries[i] = pack.IndexEntry{
			ID:       id,
			Offset:   uint64(12 + i*64),
			CRC32:    uint32(i + 1),
			HasCRC32: true,
		}
	}
	packSum, err := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{0xab}, 20))
	if err != nil {
		b.Fatal(err)
	}
	encoded, err := pack.EncodeIndexV2(object.SHA1, entries, packSum)
	if err != nil {
		b.Fatal(err)
	}
	idx, err := pack.DecodeIndex(object.SHA1, encoded)
	if err != nil {
		b.Fatal(err)
	}
	return entries, packSum, encoded, idx
}

//gofresh:pure
func BenchmarkPackIndexLookup(b *testing.B) {
	entries, _, _, idx := buildBenchPackIndexFixture(b, 5000)

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		target := entries[i%len(entries)].ID
		ent, _, ok := idx.Lookup(target)
		if !ok {
			b.Fatal("lookup failed")
		}
		benchPackIndexEntrySink = ent
	}
}

//gofresh:pure
func BenchmarkEncodeIndexV2_5000(b *testing.B) {
	entries, packSum, encoded, _ := buildBenchPackIndexFixture(b, 5000)

	b.SetBytes(int64(len(encoded)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		raw, err := pack.EncodeIndexV2(object.SHA1, entries, packSum)
		if err != nil || len(raw) != len(encoded) {
			b.Fatalf("EncodeIndexV2: len=%d err=%v", len(raw), err)
		}
		benchPackIndexBytesSink = raw
	}
}

//gofresh:pure
func BenchmarkDecodeIndexV2_5000(b *testing.B) {
	_, _, encoded, _ := buildBenchPackIndexFixture(b, 5000)

	b.SetBytes(int64(len(encoded)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		idx, err := pack.DecodeIndex(object.SHA1, encoded)
		if err != nil || idx.Count() != 5000 {
			b.Fatalf("DecodeIndex: count=%d err=%v", idx.Count(), err)
		}
		benchPackIndexDecodedSink = idx
	}
}
