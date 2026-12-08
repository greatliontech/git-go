package pack_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
)

var benchIndexedPackBytesSink []byte

func buildBenchIndexedPackDeepDeltaTarget(b *testing.B, cacheBytes int64) (*pack.IndexedPack, object.ID, int) {
	b.Helper()
	ctx := context.Background()
	src, ids := buildBenchPackObjects(b)
	wOpts := pack.DefaultWriteOptions()
	wOpts.PathWalk = true
	written, err := pack.Write(ctx, src, ids, wOpts)
	if err != nil {
		b.Fatal(err)
	}
	ingested, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(written.PackBytes), pack.IngestOptions{
		RecordEntries: true,
	})
	if err != nil {
		b.Fatal(err)
	}

	// Find the deepest delta-chained ~8.5 KiB source-code blob in the pack.
	byOffset := make(map[uint64]pack.ReceivedEntry, len(ingested.Entries))
	for _, e := range ingested.Entries {
		byOffset[e.Offset] = e
	}
	var (
		bestID    object.ID
		bestDepth int
		bestSize  uint64
	)
	for _, e := range ingested.Entries {
		if e.Kind != object.KindBlob || e.Size < 4096 {
			continue
		}
		depth := 0
		cur := e
		for cur.BaseOffset != 0 {
			parent, ok := byOffset[cur.BaseOffset]
			if !ok {
				break
			}
			depth++
			cur = parent
		}
		if depth > bestDepth {
			bestDepth = depth
			bestID = e.ID
			bestSize = e.Size
		}
	}
	if bestDepth == 0 {
		b.Fatal("expected non-zero delta chain depth in fixture pack")
	}

	idxBytes, err := pack.EncodeIndexV2(object.SHA1, pack.IndexEntriesFromReceived(ingested.Entries), written.PackChecksum)
	if err != nil {
		b.Fatal(err)
	}
	idx, err := pack.DecodeIndex(object.SHA1, idxBytes)
	if err != nil {
		b.Fatal(err)
	}
	ipOpts := pack.DefaultIndexedPackOptions()
	ipOpts.DeltaBaseCacheBytes = cacheBytes
	ip, err := pack.OpenIndexedPack(bytes.NewReader(written.PackBytes), int64(len(written.PackBytes)), idx, ipOpts)
	if err != nil {
		b.Fatal(err)
	}
	return ip, bestID, int(bestSize)
}

func BenchmarkIndexedPackReadDeltaChainUncached(b *testing.B) {
	ctx := context.Background()
	ip, targetID, payloadLen := buildBenchIndexedPackDeepDeltaTarget(b, 0)
	defer func() {
		if err := ip.Close(); err != nil {
			b.Fatalf("Close: %v", err)
		}
	}()

	b.SetBytes(int64(payloadLen))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		obj, err := ip.Object(ctx, targetID)
		if err != nil {
			b.Fatal(err)
		}
		raw, err := object.ReadAll(ctx, obj)
		if err != nil {
			b.Fatalf("ReadAll: %v", err)
		}
		if len(raw) != payloadLen {
			b.Fatalf("ReadAll len=%d, want %d", len(raw), payloadLen)
		}
		benchIndexedPackBytesSink = raw
	}
}

func BenchmarkIndexedPackReadDeltaChainCached(b *testing.B) {
	ctx := context.Background()
	ip, targetID, payloadLen := buildBenchIndexedPackDeepDeltaTarget(b, 4<<20)
	defer func() {
		if err := ip.Close(); err != nil {
			b.Fatalf("Close: %v", err)
		}
	}()

	// Pre-warm the delta-base cache before timing.
	warmObj, err := ip.Object(ctx, targetID)
	if err != nil {
		b.Fatal(err)
	}
	if _, err := object.ReadAll(ctx, warmObj); err != nil {
		b.Fatal(err)
	}

	b.SetBytes(int64(payloadLen))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		obj, err := ip.Object(ctx, targetID)
		if err != nil {
			b.Fatal(err)
		}
		raw, err := object.ReadAll(ctx, obj)
		if err != nil {
			b.Fatalf("ReadAll: %v", err)
		}
		if len(raw) != payloadLen {
			b.Fatalf("ReadAll len=%d, want %d", len(raw), payloadLen)
		}
		benchIndexedPackBytesSink = raw
	}
}

func BenchmarkIndexedPackReadDeltaChainParallel(b *testing.B) {
	ctx := context.Background()
	ip, targetID, payloadLen := buildBenchIndexedPackDeepDeltaTarget(b, 4<<20)
	defer func() {
		if err := ip.Close(); err != nil {
			b.Fatalf("Close: %v", err)
		}
	}()

	warmObj, err := ip.Object(ctx, targetID)
	if err != nil {
		b.Fatal(err)
	}
	if _, err := object.ReadAll(ctx, warmObj); err != nil {
		b.Fatal(err)
	}

	b.SetBytes(int64(payloadLen))
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		var totalBytes int
		for pb.Next() {
			obj, oErr := ip.Object(ctx, targetID)
			if oErr != nil {
				b.Fatal(oErr)
			}
			raw, rErr := object.ReadAll(ctx, obj)
			if rErr != nil {
				b.Fatalf("ReadAll: %v", rErr)
			}
			if len(raw) != payloadLen {
				b.Fatalf("ReadAll len=%d, want %d", len(raw), payloadLen)
			}
			totalBytes += len(raw)
		}
		if totalBytes < 0 {
			b.Fatal("unreachable negative byte accumulator")
		}
	})
}
