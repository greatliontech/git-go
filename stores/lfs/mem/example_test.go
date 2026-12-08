package lfsmem_test

import (
	"bytes"
	"context"
	"fmt"
	"io"

	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/stores/lfs/mem"
)

func ExampleNew() {
	ctx := context.Background()
	store := lfsmem.New(lfsmem.DefaultOptions())

	payload := []byte("in-memory-lfs\n")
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
	// size=14 text=in-memory-lfs
}
