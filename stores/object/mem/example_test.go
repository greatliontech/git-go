package objmem_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/stores/object/mem"
)

func ExampleNew() {
	ctx := context.Background()
	store, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		panic(err)
	}

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("in-memory blob\n"))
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
	// kind=blob text=in-memory blob
}
