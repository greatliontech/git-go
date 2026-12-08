package gc_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
)

var benchGCCollectResultSink gc.CollectResult

func putRawBenchGCObject(b *testing.B, store *memGCStore, obj object.Object, age time.Time) object.Object {
	b.Helper()
	raw, err := object.ReadAll(context.Background(), obj)
	if err != nil {
		b.Fatalf("ReadAll(%s): %v", obj.ID(), err)
	}
	lazy, err := object.NewLazyObject(obj.ID(), obj.Kind(), object.NewBytesContent(raw), store)
	if err != nil {
		b.Fatalf("NewLazyObject(%s): %v", obj.ID(), err)
	}
	store.objs[obj.ID()] = lazy
	store.ages[obj.ID()] = age
	return lazy
}

func buildBench1000CommitGCStore(b *testing.B) (*memGCStore, object.ID, []object.Object, time.Time) {
	b.Helper()
	ctx := context.Background()
	store := newMemGCStore(object.SHA1)
	oldAge := time.Unix(1_700_000_000, 0).UTC()
	cutoff := oldAge.Add(2 * time.Hour)

	const (
		numDirs    = 20
		filesPer   = 50
		numCommits = 1000
		numGarbage = 100
	)

	dirEntries := make([][]object.Entry, numDirs)
	subTrees := make([]object.Entry, numDirs)
	for d := range numDirs {
		entries := make([]object.Entry, filesPer)
		for f := range filesPer {
			blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(fmt.Sprintf("dir=%d file=%d\n", d, f)))
			if err != nil {
				b.Fatalf("NewBlob: %v", err)
			}
			stored := putRawBenchGCObject(b, store, blob, oldAge)
			ent, err := object.NewEntry(fmt.Sprintf("file_%02d.txt", f), object.ModeRegular, stored)
			if err != nil {
				b.Fatalf("NewEntry: %v", err)
			}
			entries[f] = ent
		}
		dirEntries[d] = entries
		tr, err := object.NewTree(ctx, object.SHA1, entries)
		if err != nil {
			b.Fatalf("NewTree(sub): %v", err)
		}
		storedTr := putRawBenchGCObject(b, store, tr, oldAge)
		dirEnt, err := object.NewEntry(fmt.Sprintf("dir_%02d", d), object.ModeDir, storedTr)
		if err != nil {
			b.Fatalf("NewEntry(dir): %v", err)
		}
		subTrees[d] = dirEnt
	}

	rootTree, err := object.NewTree(ctx, object.SHA1, subTrees)
	if err != nil {
		b.Fatalf("NewTree(root): %v", err)
	}
	storedRoot := putRawBenchGCObject(b, store, rootTree, oldAge).(object.Tree)

	var prev object.Commit
	for c := range numCommits {
		if c > 0 {
			d := c % numDirs
			f := (c / numDirs) % filesPer
			blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(fmt.Sprintf("dir=%d file=%d rev=%d\n", d, f, c)))
			if err != nil {
				b.Fatalf("NewBlob(%d): %v", c, err)
			}
			stored := putRawBenchGCObject(b, store, blob, oldAge)
			ent, err := object.NewEntry(fmt.Sprintf("file_%02d.txt", f), object.ModeRegular, stored)
			if err != nil {
				b.Fatalf("NewEntry(%d): %v", c, err)
			}
			dirEntries[d][f] = ent
			tr, err := object.NewTree(ctx, object.SHA1, dirEntries[d])
			if err != nil {
				b.Fatalf("NewTree(sub %d): %v", c, err)
			}
			storedTr := putRawBenchGCObject(b, store, tr, oldAge)
			dirEnt, err := object.NewEntry(fmt.Sprintf("dir_%02d", d), object.ModeDir, storedTr)
			if err != nil {
				b.Fatalf("NewEntry(dir %d): %v", c, err)
			}
			subTrees[d] = dirEnt
			rt, err := object.NewTree(ctx, object.SHA1, subTrees)
			if err != nil {
				b.Fatalf("NewTree(root %d): %v", c, err)
			}
			storedRoot = putRawBenchGCObject(b, store, rt, oldAge).(object.Tree)
		}

		var parents []object.Commit
		if prev != nil {
			parents = []object.Commit{prev}
		}
		actor := object.Identity{
			Name:  "GC Bench",
			Email: "gc@example.test",
			When:  object.RecordedTime{Seconds: int64(1_700_000_000 + c)},
		}
		cm, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree:      storedRoot,
			Parents:   parents,
			Author:    actor,
			Committer: actor,
			Message:   object.NewStringContent(fmt.Sprintf("gc commit %d\n", c)),
		})
		if err != nil {
			b.Fatalf("NewCommit(%d): %v", c, err)
		}
		prev = putRawBenchGCObject(b, store, cm, oldAge).(object.Commit)
	}

	garbage := make([]object.Object, numGarbage)
	for i := range numGarbage {
		blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(fmt.Sprintf("dangling garbage %d\n", i)))
		if err != nil {
			b.Fatalf("NewBlob(garbage %d): %v", i, err)
		}
		garbage[i] = putRawBenchGCObject(b, store, blob, oldAge)
	}

	return store, prev.ID(), garbage, cutoff
}

func BenchmarkCollect1000Commits1000Files(b *testing.B) {
	ctx := context.Background()
	store, tipID, garbage, cutoff := buildBench1000CommitGCStore(b)
	oldAge := cutoff.Add(-2 * time.Hour)
	opts := gc.DefaultCollectOptions()
	opts.RootSources = []gc.RootSource{gc.StaticRoots(tipID)}
	opts.Cutoff = cutoff

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		for _, g := range garbage {
			store.objs[g.ID()] = g
			store.ages[g.ID()] = oldAge
		}
		res, err := gc.Collect(ctx, store, opts)
		if err != nil {
			b.Fatalf("Collect: %v", err)
		}
		if len(res.RemovedIDs) != len(garbage) {
			b.Fatalf("RemovedIDs=%d, want %d", len(res.RemovedIDs), len(garbage))
		}
		benchGCCollectResultSink = res
	}
}
