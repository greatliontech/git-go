package lfs_test

import (
	"bytes"
	"context"
	"fmt"
	"io"

	"github.com/greatliontech/git-go/lfs"
	plfs "github.com/greatliontech/git-go/porcelain/lfs"
	lfsmem "github.com/greatliontech/git-go/stores/lfs/mem"
)

func ExampleCopyPayloads() {
	ctx := context.Background()
	src := lfsmem.New(lfsmem.DefaultOptions())
	dst := lfsmem.New(lfsmem.DefaultOptions())

	payload := []byte("large media bytes\n")
	putRes, err := src.PutPayload(ctx, bytes.NewReader(payload), lfs.DefaultPutPayloadOptions())
	if err != nil {
		panic(err)
	}

	first, err := plfs.CopyPayloads(ctx, src, dst, []lfs.PayloadPair{putRes.Pair}, plfs.DefaultCopyOptions())
	if err != nil {
		panic(err)
	}
	second, err := plfs.CopyPayloads(ctx, src, dst, []lfs.PayloadPair{putRes.Pair}, plfs.DefaultCopyOptions())
	if err != nil {
		panic(err)
	}

	rc, err := dst.OpenPayload(ctx, putRes.Pair, lfs.DefaultIOBounds())
	if err != nil {
		panic(err)
	}
	copied, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		panic(err)
	}

	fmt.Printf("first: downloaded=%t skipped=%t\n", first[0].Downloaded, first[0].SkippedExisting)
	fmt.Printf("second: downloaded=%t skipped=%t\n", second[0].Downloaded, second[0].SkippedExisting)
	fmt.Printf("payload=%s", copied)
	// Output:
	// first: downloaded=true skipped=false
	// second: downloaded=false skipped=true
	// payload=large media bytes
}
