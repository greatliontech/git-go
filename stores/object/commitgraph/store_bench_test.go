package objcommitgraph

import (
	"context"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision/commitgraph"
)

var (
	benchObjCGParentsSink []object.Commit
	benchObjCGBloomSink   bool
)

func buildBenchCommitDAG(b *testing.B, count int) (*Store, []object.ID) {
	b.Helper()
	ctx := context.Background()
	objs := newTestMemObjectStore(object.SHA1)

	commits := make([]object.Commit, 0, count)
	ids := make([]object.ID, 0, count)
	for i := range count {
		var parents []object.Commit
		if i > 0 {
			parents = append(parents, commits[i-1])
		}
		if i > 8 && i%7 == 0 {
			parents = append(parents, commits[i-6])
		}
		c := persistTestCommit(b, objs, int64(1700000000+i*60), parents, testFixtureCommitOpts{
			files: map[string]string{
				fmt.Sprintf("pkg/mod_%d/file.go", i%12): fmt.Sprintf("package mod // %d\n", i),
			},
		})
		commits = append(commits, c)
		ids = append(ids, c.ID())
	}

	st, err := OpenTree(ctx, newMemTree(), nil, object.SHA1, objs, nil, DefaultOptions())
	if err != nil {
		b.Fatal(err)
	}
	wOpts := DefaultWriteOptions()
	wOpts.ChangedPaths = commitgraph.ChangedPathsEnabled
	if _, err := st.Write(ctx, wOpts); err != nil {
		_ = st.Close()
		b.Fatal(err)
	}
	return st, ids
}

func BenchmarkCommitGraphLookupAndBloom(b *testing.B) {
	ctx := context.Background()
	st, ids := buildBenchCommitDAG(b, 200)
	defer func() {
		if err := st.Close(); err != nil {
			b.Fatalf("Close: %v", err)
		}
	}()

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		id := ids[i%len(ids)]
		obj, err := st.Object(ctx, id)
		if err != nil {
			b.Fatal(err)
		}
		cm := obj.(object.Commit)
		parents, err := cm.Parents(ctx)
		if err != nil {
			b.Fatal(err)
		}
		mayChange, err := st.MayContainChangedPath(ctx, id, "pkg/mod_3/file.go")
		if err != nil {
			b.Fatal(err)
		}
		benchObjCGParentsSink = parents
		benchObjCGBloomSink = mayChange
	}
}
