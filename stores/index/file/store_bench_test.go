package idxfile

import (
	"context"
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
)

var benchIdxSnapshotSink index.Snapshot

func makeBenchIndexID(seed int) object.ID {
	var raw [20]byte
	binary.BigEndian.PutUint64(raw[0:8], uint64(seed+1)*0x9e3779b97f4a7c15)
	binary.BigEndian.PutUint64(raw[8:16], uint64(seed+1)*0xbf58476d1ce4e5b9)
	id, err := object.IDFromRawBytes(object.SHA1, raw[:])
	if err != nil {
		panic(err)
	}
	return id
}

func buildBench1000EntryIndex(b *testing.B) *index.Index {
	b.Helper()
	idx := index.New(object.SHA1)
	for i := range 1000 {
		path := fmt.Sprintf("pkg%02d/file_%02d.go", i/50, i%50)
		err := idx.Set(index.Entry{
			Path: path,
			Mode: object.ModeRegular,
			ID:   makeBenchIndexID(i),
			Stat: index.Stat{
				MTimeSec: 1_700_000_000,
				Size:     uint32(256 + i),
			},
		})
		if err != nil {
			b.Fatalf("idx.Set(%s): %v", path, err)
		}
	}
	return idx
}

func BenchmarkReadIndex1000EntriesWarmCache(b *testing.B) {
	ctx := context.Background()
	dir := b.TempDir()
	store, err := Open(ctx, dir, object.SHA1, DefaultOptions())
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			b.Fatalf("Close: %v", err)
		}
	}()

	idx := buildBench1000EntryIndex(b)
	base, err := store.ReadIndex(ctx)
	if err != nil {
		b.Fatalf("ReadIndex(empty): %v", err)
	}
	if _, err := store.ReplaceIndex(ctx, base, idx); err != nil {
		b.Fatalf("ReplaceIndex(seed): %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		snap, err := store.ReadIndex(ctx)
		if err != nil {
			b.Fatalf("ReadIndex: %v", err)
		}
		benchIdxSnapshotSink = snap
	}
}

func BenchmarkReadIndex1000EntriesColdOpen(b *testing.B) {
	ctx := context.Background()
	dir := b.TempDir()
	opts := DefaultOptions()
	seedStore, err := Open(ctx, dir, object.SHA1, opts)
	if err != nil {
		b.Fatalf("Open(seed): %v", err)
	}
	idx := buildBench1000EntryIndex(b)
	base, err := seedStore.ReadIndex(ctx)
	if err != nil {
		_ = seedStore.Close()
		b.Fatalf("ReadIndex(empty): %v", err)
	}
	if _, err := seedStore.ReplaceIndex(ctx, base, idx); err != nil {
		_ = seedStore.Close()
		b.Fatalf("ReplaceIndex(seed): %v", err)
	}
	if err := seedStore.Close(); err != nil {
		b.Fatalf("Close(seed): %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		st, err := Open(ctx, dir, object.SHA1, opts)
		if err != nil {
			b.Fatalf("Open: %v", err)
		}
		snap, rErr := st.ReadIndex(ctx)
		cErr := st.Close()
		if rErr != nil || cErr != nil {
			b.Fatalf("ReadIndex=%v Close=%v", rErr, cErr)
		}
		benchIdxSnapshotSink = snap
	}
}

func BenchmarkReplaceIndex1000EntriesFull(b *testing.B) {
	ctx := context.Background()
	dir := b.TempDir()
	store, err := Open(ctx, dir, object.SHA1, DefaultOptions())
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			b.Fatalf("Close: %v", err)
		}
	}()

	idxA := buildBench1000EntryIndex(b)
	idxB := buildBench1000EntryIndex(b)
	if err := idxB.Set(index.Entry{
		Path: "pkg00/file_00.go",
		Mode: object.ModeRegular,
		ID:   makeBenchIndexID(999_999),
		Stat: index.Stat{MTimeSec: 1_700_000_001, Size: 512},
	}); err != nil {
		b.Fatalf("idxB.Set: %v", err)
	}

	cur, err := store.ReadIndex(ctx)
	if err != nil {
		b.Fatalf("ReadIndex: %v", err)
	}
	cur, err = store.ReplaceIndex(ctx, cur, idxA)
	if err != nil {
		b.Fatalf("ReplaceIndex(seed): %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		next := idxB
		if i%2 == 1 {
			next = idxA
		}
		cur, err = store.ReplaceIndex(ctx, cur, next)
		if err != nil {
			b.Fatalf("ReplaceIndex: %v", err)
		}
		benchIdxSnapshotSink = cur
	}
}

func BenchmarkReplaceIndex1000EntriesSplit(b *testing.B) {
	ctx := context.Background()
	dir := b.TempDir()
	opts := DefaultOptions()
	opts.SplitIndex = true
	opts.MaxSplitPercent = 50
	store, err := Open(ctx, dir, object.SHA1, opts)
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			b.Fatalf("Close: %v", err)
		}
	}()

	idxA := buildBench1000EntryIndex(b)
	idxB := buildBench1000EntryIndex(b)
	if err := idxB.Set(index.Entry{
		Path: "pkg00/file_00.go",
		Mode: object.ModeRegular,
		ID:   makeBenchIndexID(999_999),
		Stat: index.Stat{MTimeSec: 1_700_000_001, Size: 512},
	}); err != nil {
		b.Fatalf("idxB.Set: %v", err)
	}

	cur, err := store.ReadIndex(ctx)
	if err != nil {
		b.Fatalf("ReadIndex: %v", err)
	}
	cur, err = store.ReplaceIndex(ctx, cur, idxA)
	if err != nil {
		b.Fatalf("ReplaceIndex(seed): %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		next := idxB
		if i%2 == 1 {
			next = idxA
		}
		cur, err = store.ReplaceIndex(ctx, cur, next)
		if err != nil {
			b.Fatalf("ReplaceIndex(split): %v", err)
		}
		benchIdxSnapshotSink = cur
	}
}
