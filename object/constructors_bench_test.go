package object

import (
	"context"
	"github.com/greatliontech/git-go/lib/opt"
	"testing"
)

//gofresh:pure
func BenchmarkConstructors(b *testing.B) {
	ctx := context.Background()
	ident := Identity{
		Name:  "Ada Lovelace",
		Email: "ada@example.com",
		When:  RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}
	payload := NewStringContent("package main\n\nfunc main() {}\n")
	msg := NewStringContent("initial commit\n")

	b.Run("ConstructTagCommitTreeBlob", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			blob, err := NewBlob(ctx, SHA1, payload)
			if err != nil {
				b.Fatal(err)
			}
			entry, err := NewEntry("main.go", ModeRegular, blob)
			if err != nil {
				b.Fatal(err)
			}
			tree, err := NewTree(ctx, SHA1, []Entry{entry})
			if err != nil {
				b.Fatal(err)
			}
			commit, err := NewCommit(ctx, SHA1, CommitSpec{
				Tree:      tree,
				Author:    ident,
				Committer: ident,
				Message:   msg,
			})
			if err != nil {
				b.Fatal(err)
			}
			tag, err := NewTag(ctx, SHA1, TagSpec{
				Target:  commit,
				Name:    "v1.0.0",
				Tagger:  opt.Of(ident),
				Message: msg,
			})
			if err != nil || !tag.ID().IsSet() {
				b.Fatalf("NewTag = (%+v, %v)", tag, err)
			}
		}
	})
}
