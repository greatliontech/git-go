package midx_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
)

var (
	benchMIDXRawSink     []byte
	benchMIDXDecodedSink *midx.Decoded
	benchMIDXOffsetSink  uint64
)

func buildBenchMIDXFixture(b *testing.B, count int) ([]string, []midx.Entry, []object.ID, []byte) {
	b.Helper()
	ctx := context.Background()
	packs := []string{"pack-aaaa.idx", "pack-bbbb.idx", "pack-cccc.idx", "pack-dddd.idx"}
	entries := make([]midx.Entry, count)
	ids := make([]object.ID, count)
	for i := range count {
		id, err := object.ComputeID(ctx, object.SHA1, object.KindBlob, object.NewBytesContent(fmt.Appendf(nil, "midx-entry-%d", i)))
		if err != nil {
			b.Fatal(err)
		}
		ids[i] = id
		off := uint64(12 + i*512)
		if i%50 == 0 {
			off = 0x1_0000_0000 + uint64(i)*1024
		}
		entries[i] = midx.Entry{
			ID:        id,
			PackIndex: uint32(i % len(packs)),
			Offset:    off,
		}
	}
	encoded, _, err := midx.Encode(object.SHA1, midx.Version1, packs, entries)
	if err != nil {
		b.Fatal(err)
	}
	return packs, entries, ids, encoded
}

func BenchmarkEncodeMIDX1000(b *testing.B) {
	packs, entries, _, encoded := buildBenchMIDXFixture(b, 1000)

	b.SetBytes(int64(len(encoded)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		data, _, err := midx.Encode(object.SHA1, midx.Version1, packs, entries)
		if err != nil || len(data) != len(encoded) {
			b.Fatalf("EncodeMIDX: %v", err)
		}
		benchMIDXRawSink = data
	}
}

func BenchmarkDecodeMIDX1000(b *testing.B) {
	_, _, _, encoded := buildBenchMIDXFixture(b, 1000)

	b.SetBytes(int64(len(encoded)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		dec, err := midx.Decode(object.SHA1, encoded)
		if err != nil || dec.Count() != 1000 {
			b.Fatalf("DecodeMIDX: %v", err)
		}
		benchMIDXDecodedSink = dec
	}
}

func BenchmarkFindMIDX1000(b *testing.B) {
	_, _, ids, encoded := buildBenchMIDXFixture(b, 1000)
	dec, err := midx.Decode(object.SHA1, encoded)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		ent, _, ok := dec.Find(ids[i%len(ids)])
		if !ok {
			b.Fatalf("Find(%s) missed", ids[i%len(ids)])
		}
		benchMIDXOffsetSink = ent.Offset
	}
}
