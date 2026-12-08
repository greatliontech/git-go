package objmidx_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	objmidx "github.com/greatliontech/git-go/stores/object/midx"
)

var (
	benchMIDXBoolSink  bool
	benchMIDXBytesSink []byte
)

func buildBenchMIDXStore4Packs1000Objects(b *testing.B) (*objmidx.Store, []object.ID, int) {
	b.Helper()
	ctx := context.Background()
	packDir := b.TempDir()
	src := newTestPackSource(packDir, object.SHA1)
	b.Cleanup(func() {
		for _, h := range src.handles() {
			if err := h.indexed.Close(); err != nil {
				b.Errorf("Close(%s): %v", h.name, err)
			}
		}
	})

	allIDs := make([]object.ID, 0, 1000)
	var payloadLen int
	seq := 0
	for range 4 {
		objs := make([]object.Object, 0, 250)
		for range 250 {
			seq++
			payload := fmt.Sprintf("package midxbench\n// shared delta base line\nconst Entry = %04d\n", seq)
			if seq == 1 {
				payloadLen = len(payload)
			}
			blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(payload))
			if err != nil {
				b.Fatalf("NewBlob: %v", err)
			}
			objs = append(objs, blob)
			allIDs = append(allIDs, blob.ID())
		}
		src.persistPack(b, ctx, objs...)
	}

	store, err := objmidx.Open(ctx, packDir, object.SHA1, src, objmidx.DefaultOptions())
	if err != nil {
		b.Fatalf("objmidx.Open: %v", err)
	}
	if _, err := store.Write(ctx, midx.DefaultCandidateWriteOptions()); err != nil {
		b.Fatalf("store.Write: %v", err)
	}
	return store, allIDs, payloadLen
}

func BenchmarkStoreHas1000Objects4Packs(b *testing.B) {
	ctx := context.Background()
	store, ids, _ := buildBenchMIDXStore4Packs1000Objects(b)

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		ok, err := store.Has(ctx, ids[i%len(ids)])
		if err != nil || !ok {
			b.Fatalf("Has: ok=%v err=%v", ok, err)
		}
		benchMIDXBoolSink = ok
	}
}

func BenchmarkStoreObjectReadDelta4Packs(b *testing.B) {
	ctx := context.Background()
	store, ids, payloadLen := buildBenchMIDXStore4Packs1000Objects(b)

	b.SetBytes(int64(payloadLen))
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		obj, err := store.Object(ctx, ids[i%len(ids)])
		if err != nil {
			b.Fatalf("Object: %v", err)
		}
		raw, err := object.ReadAll(ctx, obj)
		if err != nil || len(raw) != payloadLen {
			b.Fatalf("ReadAll: len=%d want=%d err=%v", len(raw), payloadLen, err)
		}
		benchMIDXBytesSink = raw
	}
}
