package commitgraph_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/commitgraph"
)

var (
	benchCGWalkCountSink int
	benchCGBuildSink     commitgraph.BuildResult
)

type literalBloomSelector struct {
	targetPath string
	dirPrefix  string
}

func newLiteralBloomSelector(path string) literalBloomSelector {
	var pfx string
	if idx := strings.IndexByte(path, '/'); idx >= 0 {
		pfx = path[:idx]
	}
	return literalBloomSelector{targetPath: path, dirPrefix: pfx}
}

func (s literalBloomSelector) Select(_ context.Context, in diff.SelectInput) (diff.Selection, error) {
	if in.Kind == diff.SubjectDirectory {
		if in.Path == s.dirPrefix {
			return diff.Selection{Descendants: diff.DescendantsInclude}, nil
		}
		return diff.Selection{Descendants: diff.DescendantsExclude}, nil
	}
	return diff.Selection{
		Select:      in.Path == s.targetPath,
		Descendants: diff.DescendantsExclude,
	}, nil
}

func (s literalBloomSelector) BloomPaths() ([]string, bool) {
	return []string{s.targetPath}, true
}

func buildBench1000CommitGraphFixture(b *testing.B) (*memStore, object.Commit, *commitgraph.File) {
	b.Helper()
	ctx := context.Background()
	store := newMemStore(object.SHA1)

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
			name := fmt.Sprintf("file_%02d.go", f)
			payload := fmt.Sprintf("package pkg%02d\n\nfunc Value%02d() int { return %d }\n", d, f, d*filesPer+f)
			blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(payload))
			if err != nil {
				b.Fatalf("NewBlob: %v", err)
			}
			store.putWire(b, blob)
			ent, err := object.NewEntry(name, object.ModeRegular, blob)
			if err != nil {
				b.Fatalf("NewEntry(blob): %v", err)
			}
			entries[f] = ent
		}
		dirEntries[d] = entries
		tr, err := object.NewTree(ctx, object.SHA1, entries)
		if err != nil {
			b.Fatalf("NewTree(sub): %v", err)
		}
		store.putWire(b, tr)
		dirName := fmt.Sprintf("pkg%02d", d)
		dirEnt, err := object.NewEntry(dirName, object.ModeDir, tr)
		if err != nil {
			b.Fatalf("NewEntry(dir): %v", err)
		}
		subTrees[d] = dirEnt
	}

	rootTree, err := object.NewTree(ctx, object.SHA1, subTrees)
	if err != nil {
		b.Fatalf("NewTree(root): %v", err)
	}
	store.putWire(b, rootTree)

	var prev object.Commit
	for c := range numCommits {
		if c > 0 {
			d := c % numDirs
			f := (c / numDirs) % filesPer
			name := fmt.Sprintf("file_%02d.go", f)
			payload := fmt.Sprintf("package pkg%02d\n\nfunc Value%02d() int { return %d }\n", d, f, c*1000+f)
			blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(payload))
			if err != nil {
				b.Fatalf("NewBlob(%d): %v", c, err)
			}
			store.putWire(b, blob)
			ent, err := object.NewEntry(name, object.ModeRegular, blob)
			if err != nil {
				b.Fatalf("NewEntry(%d): %v", c, err)
			}
			dirEntries[d][f] = ent
			tr, err := object.NewTree(ctx, object.SHA1, dirEntries[d])
			if err != nil {
				b.Fatalf("NewTree(sub %d): %v", c, err)
			}
			store.putWire(b, tr)
			dirEnt, err := object.NewEntry(fmt.Sprintf("pkg%02d", d), object.ModeDir, tr)
			if err != nil {
				b.Fatalf("NewEntry(dir %d): %v", c, err)
			}
			subTrees[d] = dirEnt
			rootTree, err = object.NewTree(ctx, object.SHA1, subTrees)
			if err != nil {
				b.Fatalf("NewTree(root %d): %v", c, err)
			}
			store.putWire(b, rootTree)
		}

		var parents []object.Commit
		if prev != nil {
			parents = []object.Commit{prev}
		}
		sec := int64(1_700_000_000 + c)
		cm, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree:      rootTree,
			Parents:   parents,
			Author:    testIdentity("Bench Author", sec),
			Committer: testIdentity("Bench Committer", sec),
			Message:   object.NewStringContent(fmt.Sprintf("commit %04d\n", c)),
		})
		if err != nil {
			b.Fatalf("NewCommit(%d): %v", c, err)
		}
		store.putWire(b, cm)
		prev = store.commit(b, cm.ID())
	}

	wOpts := commitgraph.DefaultWriteOptions()
	wOpts.Selection = commitgraph.SelectReachable
	wOpts.Commits = []object.ID{prev.ID()}
	wOpts.ChangedPaths = commitgraph.ChangedPathsEnabled
	res, err := commitgraph.Build(ctx, store, nil, wOpts)
	if err != nil {
		b.Fatalf("commitgraph.Build: %v", err)
	}
	return store, prev, res.File
}

func BenchmarkWalk1000CommitsUnaccelerated(b *testing.B) {
	ctx := context.Background()
	_, tip, _ := buildBench1000CommitGraphFixture(b)
	opts := revision.DefaultWalkOptions()
	opts.Order = revision.OrderTopological

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		seen := 0
		_, err := revision.Walk(ctx, revision.WalkDefinition{
			Starts:  []object.Commit{tip},
			Options: opts,
		}, func(revision.WalkEntry) error {
			seen++
			return nil
		})
		if err != nil {
			b.Fatalf("Walk: %v", err)
		}
		if seen != 1000 {
			b.Fatalf("seen=%d, want 1000", seen)
		}
		benchCGWalkCountSink = seen
	}
}

func BenchmarkWalk1000CommitsCommitGraph(b *testing.B) {
	ctx := context.Background()
	store, tip, cgFile := buildBench1000CommitGraphFixture(b)
	cgReader, err := commitgraph.WrapReader(store, cgFile, commitgraph.DefaultReaderOptions())
	if err != nil {
		b.Fatalf("WrapReader: %v", err)
	}
	accelTipObj, err := cgReader.Object(ctx, tip.ID())
	if err != nil {
		b.Fatalf("cgReader.Object: %v", err)
	}
	accelTip := accelTipObj.(object.Commit)

	opts := revision.DefaultWalkOptions()
	opts.Order = revision.OrderTopological

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		seen := 0
		_, err := revision.Walk(ctx, revision.WalkDefinition{
			Starts:  []object.Commit{accelTip},
			Options: opts,
		}, func(revision.WalkEntry) error {
			seen++
			return nil
		})
		if err != nil {
			b.Fatalf("Walk: %v", err)
		}
		if seen != 1000 {
			b.Fatalf("seen=%d, want 1000", seen)
		}
		benchCGWalkCountSink = seen
	}
}

func BenchmarkWalk1000CommitsPathFilterUnaccelerated(b *testing.B) {
	ctx := context.Background()
	_, tip, _ := buildBench1000CommitGraphFixture(b)
	opts := revision.DefaultWalkOptions()
	opts.PathSelector = newLiteralBloomSelector("pkg07/file_13.go")

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		seen := 0
		_, err := revision.Walk(ctx, revision.WalkDefinition{
			Starts:  []object.Commit{tip},
			Options: opts,
		}, func(revision.WalkEntry) error {
			seen++
			return nil
		})
		if err != nil {
			b.Fatalf("Walk: %v", err)
		}
		if seen == 0 {
			b.Fatal("expected matching commits")
		}
		benchCGWalkCountSink = seen
	}
}

func BenchmarkWalk1000CommitsPathFilterBloom(b *testing.B) {
	ctx := context.Background()
	store, tip, cgFile := buildBench1000CommitGraphFixture(b)
	cgReader, err := commitgraph.WrapReader(store, cgFile, commitgraph.DefaultReaderOptions())
	if err != nil {
		b.Fatalf("WrapReader: %v", err)
	}
	accelTipObj, err := cgReader.Object(ctx, tip.ID())
	if err != nil {
		b.Fatalf("cgReader.Object: %v", err)
	}
	accelTip := accelTipObj.(object.Commit)

	opts := revision.DefaultWalkOptions()
	opts.PathSelector = newLiteralBloomSelector("pkg07/file_13.go")

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		seen := 0
		_, err := revision.Walk(ctx, revision.WalkDefinition{
			Starts:  []object.Commit{accelTip},
			Options: opts,
		}, func(revision.WalkEntry) error {
			seen++
			return nil
		})
		if err != nil {
			b.Fatalf("Walk: %v", err)
		}
		if seen == 0 {
			b.Fatal("expected matching commits")
		}
		benchCGWalkCountSink = seen
	}
}

func BenchmarkBuild1000CommitsWithBloom(b *testing.B) {
	ctx := context.Background()
	store, tip, _ := buildBench1000CommitGraphFixture(b)
	wOpts := commitgraph.DefaultWriteOptions()
	wOpts.Selection = commitgraph.SelectReachable
	wOpts.Commits = []object.ID{tip.ID()}
	wOpts.ChangedPaths = commitgraph.ChangedPathsEnabled

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		res, err := commitgraph.Build(ctx, store, nil, wOpts)
		if err != nil {
			b.Fatalf("Build: %v", err)
		}
		benchCGBuildSink = res
	}
}
