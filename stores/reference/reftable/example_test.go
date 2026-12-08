package refreftable_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/stores/reference/reftable"
)

func ExampleOpenTree() {
	ctx := context.Background()
	tree := filetree.NewMem(filetree.MemOptions{})
	store, err := refreftable.OpenTree(ctx, tree, object.SHA1, refreftable.DefaultOptions())
	if err != nil {
		panic(err)
	}
	defer func() { _ = store.Close() }()

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("v1\n"))
	if err != nil {
		panic(err)
	}
	main := reference.MustNewName("refs/heads/main")
	if err := reference.Apply(ctx, store, reference.Update{
		Name: main,
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(blob.ID()),
	}); err != nil {
		panic(err)
	}

	val, err := store.Lookup(ctx, main)
	if err != nil {
		panic(err)
	}
	fmt.Printf("direct=%v match=%v\n", val.IsDirect(), val.TargetID() == blob.ID())
	// Output:
	// direct=true match=true
}
