package gitdir_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
)

var (
	benchGitdirReadBoolSink  bool
	benchGitdirReadBytesSink []byte
)

type benchMultiSourceFixture struct {
	store      *gitdir.ObjectStore
	midxIDs    []object.ID
	looseIDs   []object.ID
	altIDs     []object.ID
	payloadLen int
}

func buildBenchMultiSourceGitdirObjects(b *testing.B) benchMultiSourceFixture {
	b.Helper()
	ctx := context.Background()
	base := b.TempDir()
	altDir := filepath.Join(base, "alt.git")
	mainDir := filepath.Join(base, "main")

	altInit := gitdir.DefaultInitOptions()
	altInit.Bare = true
	altRepo, err := gitdir.Init(ctx, altDir, altInit)
	if err != nil {
		b.Fatalf("Init(alt): %v", err)
	}

	const payloadLen = 256
	pad := strings.Repeat("a", payloadLen)
	makeUniformBlob := func(tag string, idx int) object.Blob {
		raw := fmt.Sprintf("%s-%04d-%s\n", tag, idx, pad)[:payloadLen-1] + "\n"
		blob, bErr := object.NewBlob(ctx, object.SHA1, object.NewStringContent(raw))
		if bErr != nil {
			b.Fatalf("NewBlob(%s): %v", tag, bErr)
		}
		return blob
	}

	altIDs := make([]object.ID, 0, 100)
	altBatch := make([]object.Object, 0, 100)
	for i := range 100 {
		blob := makeUniformBlob("alt-pack", i)
		altBatch = append(altBatch, blob)
		altIDs = append(altIDs, blob.ID())
	}
	if err := altRepo.Objects().Persist(ctx, altBatch...); err != nil {
		_ = gitdir.Close(altRepo)
		b.Fatalf("Persist(alt): %v", err)
	}
	if err := gitdir.Close(altRepo); err != nil {
		b.Fatalf("Close(alt): %v", err)
	}

	mainInit := gitdir.DefaultInitOptions()
	mainInit.Alternates = []string{filepath.Join(altDir, "objects")}
	mainInit.Open.TreeSupplier = gitdir.OSTreeSupplier(fsio.SharedPerm{})
	mainRepo, err := gitdir.Init(ctx, mainDir, mainInit)
	if err != nil {
		b.Fatalf("Init(main): %v", err)
	}
	b.Cleanup(func() {
		if cErr := gitdir.Close(mainRepo); cErr != nil {
			b.Errorf("Close(mainRepo): %v", cErr)
		}
	})

	midxIDs := make([]object.ID, 0, 200)
	for p := range 2 {
		packObjs := make([]object.Object, 0, 100)
		for i := range 100 {
			blob := makeUniformBlob(fmt.Sprintf("midx-p%d", p), i)
			packObjs = append(packObjs, blob)
			midxIDs = append(midxIDs, blob.ID())
		}
		if err := mainRepo.Objects().Persist(ctx, packObjs...); err != nil {
			b.Fatalf("Persist(pack): %v", err)
		}
	}

	objStore, ok := object.UnwrapAs[*gitdir.ObjectStore](mainRepo.RawObjects())
	if !ok || objStore == nil {
		b.Fatal("expected *gitdir.ObjectStore")
	}
	if _, err := objStore.WriteMIDX(ctx, midx.DefaultCandidateWriteOptions()); err != nil {
		b.Fatalf("WriteMIDX: %v", err)
	}

	looseIDs := make([]object.ID, 0, 50)
	for i := range 50 {
		blob := makeUniformBlob("loose-obj", i)
		if err := mainRepo.Objects().Persist(ctx, blob); err != nil {
			b.Fatalf("Persist(loose): %v", err)
		}
		looseIDs = append(looseIDs, blob.ID())
	}

	return benchMultiSourceFixture{
		store:      objStore,
		midxIDs:    midxIDs,
		looseIDs:   looseIDs,
		altIDs:     altIDs,
		payloadLen: payloadLen,
	}
}

func runHasBench(b *testing.B, store *gitdir.ObjectStore, ids []object.ID) {
	b.Helper()
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		ok, err := store.Has(ctx, ids[i%len(ids)])
		if err != nil || !ok {
			b.Fatalf("Has: ok=%v err=%v", ok, err)
		}
		benchGitdirReadBoolSink = ok
	}
}

func runReadBench(b *testing.B, store *gitdir.ObjectStore, ids []object.ID, payloadLen int) {
	b.Helper()
	ctx := context.Background()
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
		benchGitdirReadBytesSink = raw
	}
}

func BenchmarkObjectStoreHasMIDX(b *testing.B) {
	fx := buildBenchMultiSourceGitdirObjects(b)
	runHasBench(b, fx.store, fx.midxIDs)
}

func BenchmarkObjectStoreHasLoose(b *testing.B) {
	fx := buildBenchMultiSourceGitdirObjects(b)
	runHasBench(b, fx.store, fx.looseIDs)
}

func BenchmarkObjectStoreHasAlternate(b *testing.B) {
	fx := buildBenchMultiSourceGitdirObjects(b)
	runHasBench(b, fx.store, fx.altIDs)
}

func BenchmarkObjectStoreReadMIDX(b *testing.B) {
	fx := buildBenchMultiSourceGitdirObjects(b)
	runReadBench(b, fx.store, fx.midxIDs, fx.payloadLen)
}

func BenchmarkObjectStoreReadLoose(b *testing.B) {
	fx := buildBenchMultiSourceGitdirObjects(b)
	runReadBench(b, fx.store, fx.looseIDs, fx.payloadLen)
}

func BenchmarkObjectStoreReadAlternate(b *testing.B) {
	fx := buildBenchMultiSourceGitdirObjects(b)
	runReadBench(b, fx.store, fx.altIDs, fx.payloadLen)
}
