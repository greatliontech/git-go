package objloose_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/stores/object/loose"
)

func ExampleOpenTree() {
	ctx := context.Background()
	tree := filetree.NewMem(filetree.MemOptions{})
	store, err := objloose.OpenTree(ctx, tree, object.SHA1, objloose.DefaultOptions())
	if err != nil {
		panic(err)
	}

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("loose payload\n"))
	if err != nil {
		panic(err)
	}
	if err := store.Persist(ctx, blob); err != nil {
		panic(err)
	}

	got, err := store.Object(ctx, blob.ID())
	if err != nil {
		panic(err)
	}
	data, err := object.ReadAll(ctx, got)
	if err != nil {
		panic(err)
	}
	fmt.Printf("kind=%s text=%s", got.Kind(), data)
	// Output:
	// kind=blob text=loose payload
}
