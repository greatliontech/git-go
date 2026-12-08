package text_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/merge/text"
)

func ExampleMerge() {
	ctx := context.Background()
	opts := text.DefaultOptions()

	res, err := text.Merge(ctx, opts, text.Request{
		Base:   []byte("header\nmiddle\nfooter\n"),
		Ours:   []byte("HEADER\nmiddle\nfooter\n"),
		Theirs: []byte("header\nmiddle\nFOOTER\n"),
		Path:   "doc.txt",
	})
	if err != nil {
		panic(err)
	}
	fmt.Printf("clean=%v conflicts=%d\n%s", res.Clean, res.ConflictCount, res.Content)
	// Output:
	// clean=true conflicts=0
	// HEADER
	// middle
	// FOOTER
}

func ExampleAnalyze() {
	ctx := context.Background()
	opts := text.DefaultOptions()

	analysis, err := text.Analyze(ctx, opts, text.Request{
		Base:   []byte("line\n"),
		Ours:   []byte("ours\n"),
		Theirs: []byte("theirs\n"),
		Path:   "conflict.txt",
	})
	if err != nil {
		panic(err)
	}

	renderOpts := text.DefaultRenderOptions()
	renderOpts.OursLabel = "HEAD"
	renderOpts.TheirsLabel = "topic"
	res, err := text.Render(ctx, analysis, renderOpts)
	if err != nil {
		panic(err)
	}
	fmt.Printf("unresolved=%d clean=%v\n%s", analysis.UnresolvedCount(), res.Clean, res.Content)
	// Output:
	// unresolved=1 clean=false
	// <<<<<<< HEAD
	// ours
	// =======
	// theirs
	// >>>>>>> topic
}
