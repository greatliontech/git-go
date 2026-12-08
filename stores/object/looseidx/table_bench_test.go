package objlooseidx_test

import (
	"context"
	"encoding/binary"
	"os"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/translate"
	objlooseidx "github.com/greatliontech/git-go/stores/object/looseidx"
)

var (
	benchLooseIdxPairsSink []translate.Pair
	benchLooseIdxIDSink    object.ID
)

func buildBenchLooseIdx1000Pairs(b *testing.B) (string, *objlooseidx.Table, []translate.Pair, int64) {
	b.Helper()
	ctx := context.Background()
	dir := b.TempDir()
	pairs := make([]translate.Pair, 1000)
	for i := range pairs {
		var raw1 [20]byte
		var raw256 [32]byte
		binary.BigEndian.PutUint64(raw1[0:8], uint64(i+1)*0x9e3779b97f4a7c15)
		binary.BigEndian.PutUint64(raw1[8:16], uint64(i+1)*0xbf58476d1ce4e5b9)
		binary.BigEndian.PutUint64(raw256[0:8], uint64(i+1)*0x94d049bb133111eb)
		binary.BigEndian.PutUint64(raw256[8:16], uint64(i+1)*0x2545f4914f6cdd1d)
		id1, err := object.IDFromRawBytes(object.SHA1, raw1[:])
		if err != nil {
			b.Fatalf("IDFromRawBytes(SHA1): %v", err)
		}
		id256, err := object.IDFromRawBytes(object.SHA256, raw256[:])
		if err != nil {
			b.Fatalf("IDFromRawBytes(SHA256): %v", err)
		}
		pairs[i] = translate.Pair{StorageID: id1, CompatID: id256}
	}

	tbl, err := objlooseidx.Open(ctx, dir, object.SHA1, object.SHA256, objlooseidx.DefaultOptions())
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	if err := tbl.PutPairs(ctx, pairs...); err != nil {
		b.Fatalf("PutPairs: %v", err)
	}
	fi, err := os.Stat(objlooseidx.Path(dir))
	if err != nil {
		b.Fatalf("Stat: %v", err)
	}
	return dir, tbl, pairs, fi.Size()
}

func BenchmarkRead1000Pairs(b *testing.B) {
	dir, _, _, fileSize := buildBenchLooseIdx1000Pairs(b)

	b.SetBytes(fileSize)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		pairs, err := objlooseidx.Read(dir, object.SHA1, object.SHA256)
		if err != nil || len(pairs) != 1000 {
			b.Fatalf("Read: len=%d err=%v", len(pairs), err)
		}
		benchLooseIdxPairsSink = pairs
	}
}

func BenchmarkLookupStorage1000Pairs(b *testing.B) {
	ctx := context.Background()
	_, tbl, pairs, _ := buildBenchLooseIdx1000Pairs(b)

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		compat, err := tbl.LookupStorage(ctx, pairs[i%len(pairs)].StorageID)
		if err != nil {
			b.Fatalf("LookupStorage: %v", err)
		}
		benchLooseIdxIDSink = compat
	}
}

func BenchmarkLookupCompat1000Pairs(b *testing.B) {
	ctx := context.Background()
	_, tbl, pairs, _ := buildBenchLooseIdx1000Pairs(b)

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		storage, err := tbl.LookupCompat(ctx, pairs[i%len(pairs)].CompatID)
		if err != nil {
			b.Fatalf("LookupCompat: %v", err)
		}
		benchLooseIdxIDSink = storage
	}
}
