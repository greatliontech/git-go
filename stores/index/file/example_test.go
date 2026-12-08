package idxfile_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/stores/index/file"
)

func ExampleOpenTree() {
	ctx := context.Background()
	tree := filetree.NewMem(filetree.MemOptions{})
	store, err := idxfile.OpenTree(ctx, tree, object.SHA1, idxfile.DefaultOptions())
	if err != nil {
		panic(err)
	}
	defer func() { _ = store.Close() }()

	base, err := store.ReadIndex(ctx)
	if err != nil {
		panic(err)
	}

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello\n"))
	if err != nil {
		panic(err)
	}
	next := base.Index.Clone()
	if _, err := next.SetStat(index.Entry{
		Path:  "README.md",
		Mode:  object.ModeRegular,
		ID:    blob.ID(),
		Stage: index.StageMerged,
		Stat:  index.Stat{Size: 6},
	}, false); err != nil {
		panic(err)
	}

	committed, err := store.ReplaceIndex(ctx, base, next)
	if err != nil {
		panic(err)
	}
	fmt.Printf("present=%v entries=%d\n", committed.Present, committed.Index.EntryCount())
	// Output:
	// present=true entries=1
}
