package pktline_test

import (
	"bytes"
	"context"
	"fmt"
	"io"

	"github.com/greatliontech/git-go/pktline"
)

func ExampleReader() {
	ctx := context.Background()
	var wire bytes.Buffer

	w := pktline.NewWriter(&wire)
	_, _ = w.WriteText(ctx, "version 2")
	_, _ = w.WriteText(ctx, "ls-refs=unborn")
	_ = w.WriteFlush(ctx)

	r := pktline.NewReader(&wire)
	for {
		kind, line, err := r.ReadText(ctx, true)
		if err != nil {
			panic(err)
		}
		if kind == pktline.KindFlush {
			fmt.Println("flush")
			break
		}
		fmt.Println(line)
	}
	// Output:
	// version 2
	// ls-refs=unborn
	// flush
}

func ExampleSidebandMux() {
	ctx := context.Background()
	var wire bytes.Buffer

	mux, err := pktline.NewSidebandMux(pktline.NewWriter(&wire), pktline.Sideband64k)
	if err != nil {
		panic(err)
	}
	_, _ = mux.WriteBand(ctx, pktline.BandProgress, []byte("Counting objects: 1"))
	_ = mux.WriteKeepalive(ctx, pktline.BandData)
	_, _ = mux.WriteBand(ctx, pktline.BandData, []byte("PACK-BYTES"))
	_ = mux.Flush(ctx)

	demux, err := pktline.NewSidebandDemux(pktline.NewReader(&wire), pktline.Sideband64k, pktline.ProgressSinkFunc(func(msg []byte) {
		fmt.Printf("progress: %s\n", msg)
	}))
	if err != nil {
		panic(err)
	}
	data, err := io.ReadAll(demux)
	if err != nil {
		panic(err)
	}
	fmt.Printf("data: %s\n", data)
	// Output:
	// progress: Counting objects: 1
	// data: PACK-BYTES
}
