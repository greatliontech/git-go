package text_test

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/merge/text"
)

var benchTextMergeResultSink text.Result

func BenchmarkThreeWayTextMergeCleanAndConflict(b *testing.B) {
	ctx := context.Background()
	var baseBuf, oursBuf, theirsBuf bytes.Buffer
	for i := range 400 {
		line := fmt.Sprintf("line %04d: shared baseline statement\n", i)
		baseBuf.WriteString(line)
		switch {
		case i%50 == 5:
			fmt.Fprintf(&oursBuf, "line %04d: ours non-overlapping edit\n", i)
			theirsBuf.WriteString(line)
		case i%50 == 25:
			oursBuf.WriteString(line)
			fmt.Fprintf(&theirsBuf, "line %04d: theirs non-overlapping edit\n", i)
		case i == 200:
			fmt.Fprintf(&oursBuf, "line %04d: ours conflicting edit\n", i)
			fmt.Fprintf(&theirsBuf, "line %04d: theirs conflicting edit\n", i)
		default:
			oursBuf.WriteString(line)
			theirsBuf.WriteString(line)
		}
	}
	req := text.Request{
		Base:   bytes.Clone(baseBuf.Bytes()),
		Ours:   bytes.Clone(oursBuf.Bytes()),
		Theirs: bytes.Clone(theirsBuf.Bytes()),
		Path:   "service.go",
	}
	opts := text.DefaultOptions()

	b.SetBytes(int64(len(req.Base) + len(req.Ours) + len(req.Theirs)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		res, err := text.Merge(ctx, opts, req)
		if err != nil || res.ConflictCount != 1 {
			b.Fatalf("Merge: conflicts=%d err=%v", res.ConflictCount, err)
		}
		benchTextMergeResultSink = res
	}
}
