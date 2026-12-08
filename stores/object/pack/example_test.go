package objpack_test

import (
	"context"
	"fmt"
	"os"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/stores/object/pack"
)

func ExampleOpen() {
	ctx := context.Background()
	dir, err := os.MkdirTemp("", "objpack-example-*")
	if err != nil {
		panic(err)
	}
	var closed bool
	store, err := objpack.Open(ctx, dir, object.SHA1, objpack.DefaultOptions())
	if err != nil {
		_ = os.RemoveAll(dir)
		panic(err)
	}
	defer func() {
		if !closed {
			_ = store.Close()
		}
		_ = os.RemoveAll(dir)
	}()

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("packed payload\n"))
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

	packCount := len(store.Packfiles())
	closed = true
	_ = store.Close()

	fmt.Printf("packs=%d text=%s", packCount, data)
	// Output:
	// packs=1 text=packed payload
}
