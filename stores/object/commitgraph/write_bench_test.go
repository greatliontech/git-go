package objcommitgraph

import (
	"context"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision/commitgraph"
)

var benchObjCGWriteResultSink WriteResult

func BenchmarkCommitGraphWrite(b *testing.B) {
	ctx := context.Background()
	objs := newTestMemObjectStore(object.SHA1)
	var prev []object.Commit
	for i := range 120 {
		c := persistTestCommit(b, objs, int64(1700000000+i*60), prev, testFixtureCommitOpts{
			files: map[string]string{
				fmt.Sprintf("dir_%d/f.txt", i%10): fmt.Sprintf("v%d\n", i),
			},
		})
		prev = []object.Commit{c}
	}

	st, err := OpenTree(ctx, newMemTree(), nil, object.SHA1, objs, nil, DefaultOptions())
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		if cErr := st.Close(); cErr != nil {
			b.Fatalf("Close: %v", cErr)
		}
	}()

	wOpts := DefaultWriteOptions()
	wOpts.ChangedPaths = commitgraph.ChangedPathsEnabled
	wOpts.IgnoreExisting = true

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		res, err := st.Write(ctx, wOpts)
		if err != nil {
			b.Fatalf("Write: %v", err)
		}
		if len(res.CoveredCommits) != 120 {
			b.Fatalf("Write: got %d commits, want 120", len(res.CoveredCommits))
		}
		benchObjCGWriteResultSink = res
	}
}
