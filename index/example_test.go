package index_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
)

type discardPersister struct{}

func (discardPersister) Persist(context.Context, ...object.Object) error { return nil }

func ExampleIndex_Set() {
	ctx := context.Background()
	id, err := object.ParseID(object.SHA1, "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391")
	if err != nil {
		panic(err)
	}

	idx := index.New(object.SHA1)
	if err := idx.Set(index.Entry{
		Path:  "README.md",
		Mode:  object.ModeRegular,
		ID:    id,
		Stage: index.StageMerged,
	}); err != nil {
		panic(err)
	}

	tree, err := idx.BuildTree(ctx, discardPersister{})
	if err != nil {
		panic(err)
	}
	e, ok := idx.Entry("README.md")
	fmt.Println(ok, e.Path, e.Mode, tree.Kind())
	// Output:
	// true README.md 100644 tree
}
