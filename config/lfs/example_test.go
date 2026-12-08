package lfs_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/config/lfs"
	"github.com/greatliontech/git-go/object"
)

func ExampleLoad() {
	ctx := context.Background()

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(
		"[lfs]\n\turl = https://lfs.example.com/repo\n\ttransferagent = custom\n",
	))
	if err != nil {
		panic(err)
	}
	entry, err := object.NewEntry(".lfsconfig", object.ModeRegular, blob)
	if err != nil {
		panic(err)
	}
	tree, err := object.NewTree(ctx, object.SHA1, []object.Entry{entry})
	if err != nil {
		panic(err)
	}
	objs := exampleLFSBlobReader{blob: blob}

	loaded, err := lfs.Load(ctx, lfs.SourceOptions{
		ExplicitTree: tree,
		Objects:      objs,
	})
	if err != nil {
		panic(err)
	}

	fmt.Println(loaded.Found, loaded.SourceName, loaded.Entries[0].Key, loaded.Entries[0].Value, len(loaded.IgnoredKeys))
	// Output:
	// true tree:.lfsconfig lfs.url https://lfs.example.com/repo 1
}

type exampleLFSBlobReader struct {
	blob object.Blob
}

func (r exampleLFSBlobReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if id == r.blob.ID() {
		return r.blob, nil
	}
	return nil, &object.MissingObjectError{ID: id}
}
