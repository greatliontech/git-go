package objloose_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	objloose "github.com/greatliontech/git-go/stores/object/loose"
)

var (
	benchLooseBoolSink  bool
	benchLooseBytesSink []byte
)

func BenchmarkStorePersistLoose512B(b *testing.B) {
	ctx := context.Background()
	store, err := objloose.Open(ctx, b.TempDir(), object.SHA1, objloose.Options{CreateDir: true})
	if err != nil {
		b.Fatalf("Open: %v", err)
	}

	blobs := make([]object.Blob, b.N)
	pad := strings.Repeat("x", 512)
	for i := range b.N {
		payload := fmt.Sprintf("blob-%08d-%s\n", i, pad)[:512]
		blob, bErr := object.NewBlob(ctx, object.SHA1, object.NewStringContent(payload))
		if bErr != nil {
			b.Fatalf("NewBlob: %v", bErr)
		}
		blobs[i] = blob
	}

	b.SetBytes(512)
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		if err := store.Persist(ctx, blobs[i]); err != nil {
			b.Fatalf("Persist: %v", err)
		}
	}
}

func BenchmarkStoreHasLoose(b *testing.B) {
	ctx := context.Background()
	store, err := objloose.Open(ctx, b.TempDir(), object.SHA1, objloose.Options{CreateDir: true})
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	ids := make([]object.ID, 64)
	for i := range ids {
		blob, bErr := object.NewBlob(ctx, object.SHA1, object.NewStringContent(fmt.Sprintf("loose-has-%d\n", i)))
		if bErr != nil {
			b.Fatalf("NewBlob: %v", bErr)
		}
		if err := store.Persist(ctx, blob); err != nil {
			b.Fatalf("Persist: %v", err)
		}
		ids[i] = blob.ID()
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		ok, err := store.Has(ctx, ids[i%len(ids)])
		if err != nil || !ok {
			b.Fatalf("Has: ok=%v err=%v", ok, err)
		}
		benchLooseBoolSink = ok
	}
}

func BenchmarkStoreObjectReadLoose4KiB(b *testing.B) {
	ctx := context.Background()
	store, err := objloose.Open(ctx, b.TempDir(), object.SHA1, objloose.Options{CreateDir: true})
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	payload := strings.Repeat("0123456789abcdef", 256)
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(payload))
	if err != nil {
		b.Fatalf("NewBlob: %v", err)
	}
	if err := store.Persist(ctx, blob); err != nil {
		b.Fatalf("Persist: %v", err)
	}
	targetID := blob.ID()

	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		obj, err := store.Object(ctx, targetID)
		if err != nil {
			b.Fatalf("Object: %v", err)
		}
		raw, err := object.ReadAll(ctx, obj)
		if err != nil {
			b.Fatalf("ReadAll: %v", err)
		}
		benchLooseBytesSink = raw
	}
}
