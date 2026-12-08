package blame_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision/blame"
)

func BenchmarkBlameMultiCommitHistory(b *testing.B) {
	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	lines := make([]string, 200)
	for i := range lines {
		lines[i] = fmt.Sprintf("func helper%03d() int { return %d }\n", i, i)
	}

	var parents []object.Commit
	var tip object.Commit
	for rev := range 40 {
		for k := range 5 {
			idx := (rev*5 + k) % len(lines)
			lines[idx] = fmt.Sprintf("func helper%03d() int { return %d /* rev %d */ }\n", idx, idx+rev, rev)
		}
		bl, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(strings.Join(lines, "")))
		if err != nil {
			b.Fatal(err)
		}
		store.put(bl)
		ent, err := object.NewEntry("helpers.go", object.ModeRegular, bl)
		if err != nil {
			b.Fatal(err)
		}
		tr, err := object.NewTree(ctx, object.SHA1, []object.Entry{ent})
		if err != nil {
			b.Fatal(err)
		}
		store.put(tr)
		ident := object.Identity{
			Name:  fmt.Sprintf("Author %d", rev%4),
			Email: fmt.Sprintf("author%d@example.com", rev%4),
			When:  object.RecordedTime{Seconds: 1700000000 + int64(rev)*120},
		}
		cm, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree:      tr,
			Parents:   parents,
			Author:    ident,
			Committer: ident,
			Message:   object.NewBytesContent(fmt.Appendf(nil, "rev %d\n", rev)),
		})
		if err != nil {
			b.Fatal(err)
		}
		store.put(cm)
		boundObj, err := store.Object(ctx, cm.ID())
		if err != nil {
			b.Fatal(err)
		}
		tip = boundObj.(object.Commit)
		parents = []object.Commit{tip}
	}

	req := blame.Request{
		Start:   tip,
		Path:    "helpers.go",
		Options: blame.DefaultOptions(),
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		res, err := blame.Blame(ctx, store, req)
		if err != nil || res.Report.TotalLines != len(lines) {
			b.Fatalf("Blame: totalLines=%d err=%v", res.Report.TotalLines, err)
		}
	}
}
