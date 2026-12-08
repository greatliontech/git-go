package fastimport_test

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport/fastimport"
)

var benchFastImportResultSink fastimport.ImportResult

func buildBenchFastImportStream(commitCount int) []byte {
	var buf bytes.Buffer
	mark := 1
	blobMarks := make([]int, 16)
	for i := range blobMarks {
		payload := fmt.Sprintf("initial fast-import blob %d\n", i)
		fmt.Fprintf(&buf, "blob\nmark :%d\ndata %d\n%s\n", mark, len(payload), payload)
		blobMarks[i] = mark
		mark++
	}
	prevCommitMark := 0
	for c := range commitCount {
		slot := c % len(blobMarks)
		payload := fmt.Sprintf("updated blob slot %d at commit %d\n", slot, c)
		fmt.Fprintf(&buf, "blob\nmark :%d\ndata %d\n%s\n", mark, len(payload), payload)
		blobMarks[slot] = mark
		mark++

		commitMark := mark
		mark++
		msg := fmt.Sprintf("commit %d\n", c)
		fmt.Fprintf(&buf, "commit refs/heads/main\nmark :%d\ncommitter Bench <bench@example.com> %d +0000\ndata %d\n%s",
			commitMark, 1700000000+c*60, len(msg), msg)
		if prevCommitMark > 0 {
			fmt.Fprintf(&buf, "from :%d\n", prevCommitMark)
		}
		if c == 0 {
			for j, bm := range blobMarks {
				fmt.Fprintf(&buf, "M 100644 :%d dir_%02d/file_%02d.txt\n", bm, j/4, j)
			}
		} else {
			fmt.Fprintf(&buf, "M 100644 :%d dir_%02d/file_%02d.txt\n", blobMarks[slot], slot/4, slot)
		}
		buf.WriteByte('\n')
		prevCommitMark = commitMark
	}
	buf.WriteString("done\n")
	return bytes.Clone(buf.Bytes())
}

func BenchmarkFastImport50Commits(b *testing.B) {
	ctx := context.Background()
	stream := buildBenchFastImportStream(50)
	objs := newTestMemObjectStore(object.SHA1)
	refs := newTestMemRefStore(object.SHA1)

	opts := fastimport.DefaultImportOptions()
	opts.Format = object.SHA1
	opts.Objects = objs
	opts.Persister = objs
	opts.Refs = refs
	opts.Updater = refs

	b.SetBytes(int64(len(stream)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		clear(objs.objs)
		clear(refs.refs)
		opts.Input = bytes.NewReader(stream)
		res, err := fastimport.Import(ctx, opts)
		if err != nil || len(res.ReferenceOutcomes) != 1 {
			b.Fatalf("Import: outcomes=%d err=%v", len(res.ReferenceOutcomes), err)
		}
		benchFastImportResultSink = res
	}
}
