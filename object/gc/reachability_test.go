package gc_test

import (
	"context"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type mapChecker struct {
	objs map[object.ID]object.Object
}

func (c mapChecker) Has(_ context.Context, id object.ID) (bool, error) {
	_, ok := c.objs[id]
	return ok, nil
}

func TestGitlinkNotFollowedByPublishClosureOrGC(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-submodule-pointer-not-link")

	ctx := context.Background()
	store := newMemGCStore(object.SHA1)

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("readme\n")))
	if err != nil {
		t.Fatal(err)
	}
	blobEntry, err := object.NewEntry("README.md", object.ModeRegular, blob)
	if err != nil {
		t.Fatal(err)
	}
	// Submodule commit ID is intentionally absent from store; publish, closure, and GC must never follow it.
	absentSubmoduleCommit, err := object.ParseID(object.SHA1, "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef")
	if err != nil {
		t.Fatal(err)
	}
	gitlinkEntry, err := object.NewGitlink(object.SHA1, "submod", absentSubmoduleCommit)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := object.NewTree(ctx, object.SHA1, []object.Entry{blobEntry, gitlinkEntry})
	if err != nil {
		t.Fatal(err)
	}
	ident := object.Identity{Name: "A", Email: "a@example.com", When: object.RecordedTime{Seconds: 1700000000}}
	commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewBytesContent([]byte("parent with gitlink\n")),
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Publish graph planning (CollectPersistBatch) walks commit -> tree -> blob and ignores the gitlink pointer.
	batch, err := object.CollectPersistBatch(ctx, object.SHA1, mapChecker{objs: store.objs}, nil, commit)
	if err != nil {
		t.Fatalf("CollectPersistBatch failed on absent gitlink target: %v", err)
	}
	if len(batch) != 3 {
		t.Fatalf("len(batch) = %d, want 3 (blob, tree, commit)", len(batch))
	}
	t0 := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	for _, item := range batch {
		if item.Object.ID() == absentSubmoduleCommit {
			t.Fatal("gitlink commit unexpectedly included in persist batch")
		}
		store.objs[item.Object.ID()] = item.Object
		store.ages[item.Object.ID()] = t0.Add(-1 * time.Hour)
	}

	// 2. Closure check (ComputeReachabilityClosure) reports zero AbsentEdges for the gitlink pointer.
	closure, err := gc.ComputeReachabilityClosure(ctx, gc.ClosureInput{
		Reader:    store,
		LiveRoots: []object.ID{commit.ID()},
		Retention: gc.RetentionRemoveRemovable,
		Cutoff:    t0,
		StoredObjects: []gc.ObjectRecord{
			{ID: blob.ID(), Age: t0.Add(-1 * time.Hour)},
			{ID: tree.ID(), Age: t0.Add(-1 * time.Hour)},
			{ID: commit.ID(), Age: t0.Add(-1 * time.Hour)},
		},
	})
	if err != nil {
		t.Fatalf("ComputeReachabilityClosure failed on absent gitlink target: %v", err)
	}
	if len(closure.AbsentEdges) != 0 || len(closure.RetainedIDs) != 3 {
		t.Fatalf("closure = %+v, want 0 AbsentEdges and 3 RetainedIDs", closure)
	}

	// 3. Removal round (gc.Collect) succeeds without consulting the absent submodule commit.
	collectRes, err := gc.Collect(ctx, store, gc.CollectOptions{
		RootSources: []gc.RootSource{gc.StaticRoots(commit.ID())},
		Retention:   gc.RetentionRemoveRemovable,
		Cutoff:      t0,
	})
	if err != nil {
		t.Fatalf("gc.Collect failed on absent gitlink target: %v", err)
	}
	if len(collectRes.AbsentEdges) != 0 || len(collectRes.RetainedIDs) != 3 {
		t.Fatalf("gc.Collect = %+v, want 0 AbsentEdges and 3 RetainedIDs", collectRes)
	}
}

func TestReachabilityClosureRapidProperties(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rapid.Check(t, func(t *rapid.T) {
		store := newMemGCStore(object.SHA1)
		nBlobs := rapid.IntRange(1, 6).Draw(t, "nBlobs")
		blobs := make([]object.Object, nBlobs)
		for i := range nBlobs {
			b, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte{byte(i + 1), 'b'}))
			if err != nil {
				t.Fatal(err)
			}
			blobs[i] = b
			store.objs[b.ID()] = b
		}
		var treeEntries []object.Entry
		for i, b := range blobs {
			if rapid.Bool().Draw(t, "inTree") {
				ent, err := object.NewEntry(string(rune('a'+i)), object.ModeRegular, b)
				if err != nil {
					t.Fatal(err)
				}
				treeEntries = append(treeEntries, ent)
			}
		}
		tree, err := object.NewTree(ctx, object.SHA1, treeEntries)
		if err != nil {
			t.Fatal(err)
		}
		store.objs[tree.ID()] = tree

		ident := object.Identity{Name: "A", Email: "a@b.c", When: object.RecordedTime{Seconds: 1700000000}}
		commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree:      tree,
			Author:    ident,
			Committer: ident,
			Message:   object.NewBytesContent([]byte("c\n")),
		})
		if err != nil {
			t.Fatal(err)
		}
		store.objs[commit.ID()] = commit

		t0 := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
		var stored []gc.ObjectRecord
		for id := range store.objs {
			age := t0.Add(-1 * time.Hour)
			if rapid.Bool().Draw(t, "young") {
				age = t0.Add(time.Minute)
			}
			stored = append(stored, gc.ObjectRecord{
				ID:         id,
				Age:        age,
				InKeptPack: rapid.Bool().Draw(t, "inKept"),
			})
		}

		res, err := gc.ComputeReachabilityClosure(ctx, gc.ClosureInput{
			Reader:        store,
			LiveRoots:     []object.ID{commit.ID()},
			Retention:     gc.RetentionRemoveRemovable,
			Cutoff:        t0,
			StoredObjects: stored,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.AbsentEdges) != 0 {
			t.Fatalf("unexpected AbsentEdges: %v", res.AbsentEdges)
		}
		if len(res.RetainedIDs)+len(res.RemovedIDs) != len(stored) {
			t.Fatalf("Retained(%d) + Removed(%d) != %d", len(res.RetainedIDs), len(res.RemovedIDs), len(stored))
		}
		retSet := make(map[object.ID]bool, len(res.RetainedIDs))
		for _, id := range res.RetainedIDs {
			retSet[id] = true
		}
		for _, id := range res.RetainedIDs {
			links, err := object.Links(ctx, store.objs[id])
			if err != nil {
				t.Fatal(err)
			}
			for _, link := range links {
				if !retSet[link.ID] {
					t.Fatalf("retained object %s links to removed object %s", id, link.ID)
				}
			}
		}
	})
}
