package log_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/object"
	porcelainlog "github.com/greatliontech/git-go/porcelain/log"
	"github.com/greatliontech/git-go/reference"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
)

var benchPorcelainLogResultSink porcelainlog.Result

func buildBenchLog1000Commits1000FilesTarget(b *testing.B) porcelainlog.Target {
	b.Helper()
	ctx := context.Background()
	objs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		b.Fatalf("objmem.New: %v", err)
	}
	refs, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		b.Fatalf("refmem.New: %v", err)
	}

	const (
		numDirs    = 20
		filesPer   = 50
		numCommits = 1000
	)

	dirEntries := make([][]object.Entry, numDirs)
	subTrees := make([]object.Entry, numDirs)
	for d := range numDirs {
		entries := make([]object.Entry, filesPer)
		for f := range filesPer {
			blob, bErr := object.NewBlob(ctx, object.SHA1, object.NewStringContent(fmt.Sprintf("package log%02d\n\nconst Entry%02d = %d\n", d, f, d*filesPer+f)))
			if bErr != nil {
				b.Fatalf("NewBlob: %v", bErr)
			}
			ent, eErr := object.NewEntry(fmt.Sprintf("file_%02d.go", f), object.ModeRegular, blob)
			if eErr != nil {
				b.Fatalf("NewEntry: %v", eErr)
			}
			entries[f] = ent
		}
		dirEntries[d] = entries
		tr, tErr := object.NewTree(ctx, object.SHA1, entries)
		if tErr != nil {
			b.Fatalf("NewTree(sub): %v", tErr)
		}
		dirEnt, dErr := object.NewEntry(fmt.Sprintf("pkg%02d", d), object.ModeDir, tr)
		if dErr != nil {
			b.Fatalf("NewEntry(dir): %v", dErr)
		}
		subTrees[d] = dirEnt
	}
	rootTree, err := object.NewTree(ctx, object.SHA1, subTrees)
	if err != nil {
		b.Fatalf("NewTree(root): %v", err)
	}

	var prev object.Commit
	for c := range numCommits {
		if c > 0 {
			d := c % numDirs
			f := (c / numDirs) % filesPer
			blob, bErr := object.NewBlob(ctx, object.SHA1, object.NewStringContent(fmt.Sprintf("package log%02d\n\nconst Entry%02d = %d\n", d, f, 100_000+c)))
			if bErr != nil {
				b.Fatalf("NewBlob(%d): %v", c, bErr)
			}
			ent, eErr := object.NewEntry(fmt.Sprintf("file_%02d.go", f), object.ModeRegular, blob)
			if eErr != nil {
				b.Fatalf("NewEntry(%d): %v", c, eErr)
			}
			dirEntries[d][f] = ent
			tr, tErr := object.NewTree(ctx, object.SHA1, dirEntries[d])
			if tErr != nil {
				b.Fatalf("NewTree(sub %d): %v", c, tErr)
			}
			dirEnt, dErr := object.NewEntry(fmt.Sprintf("pkg%02d", d), object.ModeDir, tr)
			if dErr != nil {
				b.Fatalf("NewEntry(dir %d): %v", c, dErr)
			}
			subTrees[d] = dirEnt
			rootTree, err = object.NewTree(ctx, object.SHA1, subTrees)
			if err != nil {
				b.Fatalf("NewTree(root %d): %v", c, err)
			}
		}

		var parents []object.Commit
		if prev != nil {
			parents = []object.Commit{prev}
		}
		actor := object.Identity{
			Name:  "Log Bench",
			Email: "log@example.test",
			When:  object.RecordedTime{Seconds: int64(1_700_000_000 + c)},
		}
		cm, cErr := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree:      rootTree,
			Parents:   parents,
			Author:    actor,
			Committer: actor,
			Message:   object.NewStringContent(fmt.Sprintf("log commit %04d\n", c)),
		})
		if cErr != nil {
			b.Fatalf("NewCommit(%d): %v", c, cErr)
		}
		prev = cm
	}

	if err := objs.Persist(ctx, prev); err != nil {
		b.Fatalf("Persist: %v", err)
	}
	if err := reference.Apply(ctx, refs,
		reference.Update{
			Name: reference.MustNewName("refs/heads/main"),
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(prev.ID()),
		},
		reference.Update{
			Name:    reference.MustNewName("HEAD"),
			Old:     reference.ExpectAny(),
			New:     reference.SetSymbolic(reference.MustNewName("refs/heads/main")),
			NoDeref: true,
		},
	); err != nil {
		b.Fatalf("Apply refs: %v", err)
	}

	tgt, err := porcelainlog.ForStores(objs, refs, object.SHA1)
	if err != nil {
		b.Fatalf("ForStores: %v", err)
	}
	return tgt
}

func BenchmarkLog1000CommitsFullWalk(b *testing.B) {
	ctx := context.Background()
	tgt := buildBenchLog1000Commits1000FilesTarget(b)
	opts := porcelainlog.DefaultOptions()

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		res, err := porcelainlog.Log(ctx, tgt, opts)
		if err != nil {
			b.Fatalf("Log: %v", err)
		}
		if len(res.Commits) != 1000 {
			b.Fatalf("Commits=%d, want 1000", len(res.Commits))
		}
		benchPorcelainLogResultSink = res
	}
}

func BenchmarkLog1000CommitsPathspecFiltered(b *testing.B) {
	ctx := context.Background()
	tgt := buildBenchLog1000Commits1000FilesTarget(b)
	opts := porcelainlog.DefaultOptions()
	opts.Pathspecs = []string{"pkg05/file_12.go"}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		res, err := porcelainlog.Log(ctx, tgt, opts)
		if err != nil {
			b.Fatalf("Log(pathspec): %v", err)
		}
		if len(res.Commits) == 0 {
			b.Fatal("expected pathspec-matched commits")
		}
		benchPorcelainLogResultSink = res
	}
}
