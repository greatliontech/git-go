package maintenance_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/maintenance"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision/commitgraph"
)

var benchMaintenanceTaskSink maintenance.TaskRecord

func buildBenchMaintenance1000CommitRepo(b *testing.B) *repository.Repository {
	b.Helper()
	ctx := context.Background()
	dir := b.TempDir()

	initOpts := gitdir.DefaultInitOptions()
	initOpts.Bare = true
	initOpts.InitialBranch = reference.MustNewName("refs/heads/main")
	repo, err := gitdir.Init(ctx, dir, initOpts)
	if err != nil {
		b.Fatalf("gitdir.Init: %v", err)
	}
	b.Cleanup(func() {
		if cErr := gitdir.Close(repo); cErr != nil {
			b.Errorf("gitdir.Close: %v", cErr)
		}
	})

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
			blob, bErr := object.NewBlob(ctx, object.SHA1, object.NewStringContent(fmt.Sprintf("package maint%02d\n\nconst Item%02d = %d\n", d, f, d*filesPer+f)))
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
			blob, bErr := object.NewBlob(ctx, object.SHA1, object.NewStringContent(fmt.Sprintf("package maint%02d\n\nconst Item%02d = %d\n", d, f, 200_000+c)))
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
			Name:  "Maint Bench",
			Email: "maint@example.test",
			When:  object.RecordedTime{Seconds: int64(1_700_000_000 + c)},
		}
		cm, cErr := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree:      rootTree,
			Parents:   parents,
			Author:    actor,
			Committer: actor,
			Message:   object.NewStringContent(fmt.Sprintf("maint commit %04d\n", c)),
		})
		if cErr != nil {
			b.Fatalf("NewCommit(%d): %v", c, cErr)
		}
		prev = cm
	}

	if err := repo.Objects().Persist(ctx, prev); err != nil {
		b.Fatalf("Persist: %v", err)
	}
	if err := reference.Apply(ctx, repo.References(), reference.Update{
		Name: reference.MustNewName("refs/heads/main"),
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(prev.ID()),
	}); err != nil {
		b.Fatalf("Apply: %v", err)
	}

	return repo
}

func BenchmarkRepack1000CommitsWithMIDXBitmaps(b *testing.B) {
	ctx := context.Background()
	repo := buildBenchMaintenance1000CommitRepo(b)
	tgt := mustForRepo(b, repo)

	repackOpts := maintenance.DefaultRepackOptions()
	repackOpts.Mode = maintenance.RewriteModeAllIntoOne
	repackOpts.RetireRedundant = true
	repackOpts.WriteMIDX = maintenance.WriteMIDXSingle
	repackOpts.WriteBitmaps = true

	// Establish steady-state packed + MIDX + bitmap layout before timing so all
	// iterations execute the identical full-rewrite regime.
	if _, err := maintenance.Repack(ctx, tgt, repackOpts); err != nil {
		b.Fatalf("warmup Repack: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		rec, err := maintenance.Repack(ctx, tgt, repackOpts)
		if err != nil {
			b.Fatalf("Repack: %v", err)
		}
		benchMaintenanceTaskSink = rec
	}
}

func BenchmarkRunCommitGraph1000Commits(b *testing.B) {
	ctx := context.Background()
	repo := buildBenchMaintenance1000CommitRepo(b)
	tgt := mustForRepo(b, repo)

	cgOpts := maintenance.DefaultCommitGraphTaskOptions()
	cgOpts.Write.Split = commitgraph.SplitReplace
	cgOpts.Write.ChangedPaths = commitgraph.ChangedPathsEnabled
	cgOpts.Write.IgnoreExisting = true

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		cgRec, err := maintenance.RunCommitGraph(ctx, tgt, cgOpts)
		if err != nil {
			b.Fatalf("RunCommitGraph: %v", err)
		}
		if cgRec.Unchanged {
			b.Fatal("expected full commit-graph rebuild, got Unchanged=true")
		}
		benchMaintenanceTaskSink = cgRec
	}
}
