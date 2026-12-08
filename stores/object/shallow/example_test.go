package objshallow_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/object/shallow"
)

func ExampleOpenTree() {
	ctx := context.Background()
	objs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		panic(err)
	}
	tree := filetree.NewMem(filetree.MemOptions{})
	store, err := objshallow.OpenTree(ctx, tree, "shallow", object.SHA1, objs, objshallow.DefaultOptions())
	if err != nil {
		panic(err)
	}

	blob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("shallow file\n"))
	entry, _ := object.NewEntry("README.md", object.ModeRegular, blob)
	rootTree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{entry})
	ident := object.Identity{
		Name:  "Example Author",
		Email: "author@example.com",
		When:  object.RecordedTime{Seconds: 1_700_000_000},
	}
	parent, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      rootTree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("parent\n"),
	})
	tip, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      rootTree,
		Parents:   []object.Commit{parent},
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("tip\n"),
	})
	tipRaw, _ := object.ReadAll(ctx, tip)
	tipStandalone, _ := object.NewLazyObject(tip.ID(), object.KindCommit, object.NewBytesContent(tipRaw), nil)

	res, err := store.ChangeShallow(ctx, shallow.ChangeOptions{
		Replacement: []object.ID{tip.ID()},
		Persist: func(ctx context.Context, dst object.Persister) error {
			return dst.Persist(ctx, blob, rootTree, tipStandalone)
		},
	})
	if err != nil {
		panic(err)
	}

	boundary, err := store.ShallowBoundary(ctx)
	if err != nil {
		panic(err)
	}
	fmt.Printf("changed=%d match=%v\n", len(res.Boundary), len(boundary) == 1 && boundary[0] == tip.ID())
	// Output:
	// changed=1 match=true
}
