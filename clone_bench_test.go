package git_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/clone"
	"github.com/greatliontech/git-go/reference"
)

var benchRootCloneResultSink git.CloneResult

func buildBenchRoot1000Commit1000FileRepo(b *testing.B) string {
	b.Helper()
	ctx := context.Background()
	srcDir := filepath.Join(b.TempDir(), "origin.git")

	initOpts := git.DefaultInitOptions()
	initOpts.Bare = true
	initOpts.InitialBranch = reference.MustNewName("refs/heads/main")
	repo, err := git.Init(ctx, srcDir, initOpts)
	if err != nil {
		b.Fatalf("git.Init: %v", err)
	}
	defer func() {
		if cErr := gitdir.Close(repo); cErr != nil {
			b.Fatalf("gitdir.Close(src): %v", cErr)
		}
	}()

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
			blob, bErr := object.NewBlob(ctx, object.SHA1, object.NewStringContent(fmt.Sprintf("package root%02d\n\nconst Val%02d = %d\n", d, f, d*filesPer+f)))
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
			blob, bErr := object.NewBlob(ctx, object.SHA1, object.NewStringContent(fmt.Sprintf("package root%02d\n\nconst Val%02d = %d\n", d, f, 300_000+c)))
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
			Name:  "Root Bench",
			Email: "root@example.test",
			When:  object.RecordedTime{Seconds: int64(1_700_000_000 + c)},
		}
		cm, cErr := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree:      rootTree,
			Parents:   parents,
			Author:    actor,
			Committer: actor,
			Message:   object.NewStringContent(fmt.Sprintf("root commit %04d\n", c)),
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
	return srcDir
}

func BenchmarkClone1000Commits1000Files(b *testing.B) {
	ctx := context.Background()
	srcDir := buildBenchRoot1000Commit1000FileRepo(b)
	dstBase := b.TempDir()

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		opts := git.DefaultCloneOptions()
		opts.LocalMode = clone.LocalNoHardlinks
		res, err := git.Clone(ctx, srcDir, filepath.Join(dstBase, strconv.Itoa(i)), opts)
		var closeErr error
		if res.Repository != nil {
			closeErr = gitdir.Close(res.Repository)
		}
		if err != nil || closeErr != nil {
			b.Fatalf("git.Clone=%v Close=%v", err, closeErr)
		}
		benchRootCloneResultSink = res
	}
}
