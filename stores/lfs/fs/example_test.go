package lfsfs_test

import (
	"bytes"
	"context"
	"fmt"
	"io"

	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/stores/lfs/fs"
)

func ExampleOpenTree() {
	ctx := context.Background()
	tree := filetree.NewMem(filetree.MemOptions{})
	store, err := lfsfs.OpenTree(ctx, tree, lfsfs.DefaultOptions())
	if err != nil {
		panic(err)
	}
	defer func() { _ = store.Close() }()

	payload := []byte("media-bytes\n")
	pair, err := lfs.HashBytes(payload)
	if err != nil {
		panic(err)
	}
	if _, err := store.PutPayload(ctx, bytes.NewReader(payload), lfs.PutPayloadOptions{
		Expected: pair,
		Bounds:   lfs.DefaultIOBounds(),
	}); err != nil {
		panic(err)
	}

	rc, err := store.OpenPayload(ctx, pair, lfs.DefaultIOBounds())
	if err != nil {
		panic(err)
	}
	got, readErr := io.ReadAll(rc)
	_ = rc.Close()
	if readErr != nil {
		panic(readErr)
	}
	fmt.Printf("size=%d text=%s", pair.Size, got)
	// Output:
	// size=12 text=media-bytes
}
