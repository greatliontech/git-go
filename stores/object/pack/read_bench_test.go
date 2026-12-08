package objpack_test

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/object/pack"
)

var benchPackStoreBytesSink []byte

func BenchmarkPackStoreReadObjects(b *testing.B) {
	ctx := context.Background()
	memObjs, storeErr := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr != nil {
		b.Fatalf("objmem.New: %v", storeErr)
	}

	var baseLines []string
	for line := range 100 {
		baseLines = append(baseLines, fmt.Sprintf("line %03d: pack store benchmark payload\n", line))
	}
	var ids []object.ID
	var payloadLen int
	for i := range 64 {
		lines := append([]string(nil), baseLines...)
		lines[i%len(lines)] = fmt.Sprintf("line %03d: pack store revision %08d\n", i%len(lines), i)
		content := strings.Join(lines, "")
		if i == 0 {
			payloadLen = len(content)
		}
		blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(content))
		if err != nil {
			b.Fatal(err)
		}
		if err := memObjs.Persist(ctx, blob); err != nil {
			b.Fatal(err)
		}
		ids = append(ids, blob.ID())
	}

	written, err := pack.Write(ctx, memObjs, ids, pack.DefaultWriteOptions())
	if err != nil {
		b.Fatal(err)
	}
	ingested, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(written.PackBytes), pack.DefaultIngestOptions())
	if err != nil {
		b.Fatal(err)
	}

	tree := filetree.NewMem(filetree.MemOptions{})
	store, err := objpack.OpenTree(ctx, tree, object.SHA1, objpack.DefaultOptions())
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			b.Fatalf("Close: %v", err)
		}
	}()

	if _, err := store.PublishIndexedPack(ctx, written.PackBytes, pack.IndexEntriesFromReceived(ingested.Entries), written.PackChecksum, objpack.PackPublishOptions{
		WriteReverseIndex: true,
	}); err != nil {
		b.Fatal(err)
	}

	b.SetBytes(int64(payloadLen))
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		id := ids[i%len(ids)]
		obj, err := store.Object(ctx, id)
		if err != nil {
			b.Fatal(err)
		}
		raw, err := object.ReadAll(ctx, obj)
		if err != nil || len(raw) != payloadLen {
			b.Fatalf("ReadAll: len=%d want=%d err=%v", len(raw), payloadLen, err)
		}
		benchPackStoreBytesSink = raw
	}
}
