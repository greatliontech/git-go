package objcommitgraph_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/git-go/stores/object/commitgraph"
	"github.com/greatliontech/git-go/stores/object/mem"
)

func ExampleOpenTree() {
	ctx := context.Background()
	mem, storeErr := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr != nil {
		panic(storeErr)
	}

	blob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello\n"))
	_ = mem.Persist(ctx, blob)
	entry, _ := object.NewEntry("README.md", object.ModeRegular, blob)
	rootTree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{entry})
	_ = mem.Persist(ctx, rootTree)

	ident := object.Identity{
		Name:  "Example Author",
		Email: "author@example.com",
		When:  object.RecordedTime{Seconds: 1_700_000_000, OffsetMinutes: 0},
	}
	commit, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      rootTree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("initial\n"),
	})
	_ = mem.Persist(ctx, commit)

	fsTree := filetree.NewMem(filetree.MemOptions{})
	store, err := objcommitgraph.OpenTree(ctx, fsTree, nil, object.SHA1, mem, nil, objcommitgraph.DefaultOptions())
	if err != nil {
		panic(err)
	}
	defer func() { _ = store.Close() }()

	wOpts := objcommitgraph.DefaultWriteOptions()
	wOpts.ChangedPaths = commitgraph.ChangedPathsEnabled
	res, err := store.Write(ctx, wOpts)
	if err != nil {
		panic(err)
	}

	report, err := store.Verify(ctx, commitgraph.DefaultVerifyOptions())
	if err != nil {
		panic(err)
	}

	mayTouchOther, _ := store.MayContainChangedPath(ctx, commit.ID(), "other.txt")
	fmt.Printf("written=%v commits=%d clean=%v other=%v\n",
		res.Summary.Written, len(res.CoveredCommits), report.Clean(), mayTouchOther)
	// Output:
	// written=[info/commit-graph] commits=1 clean=true other=false
}
