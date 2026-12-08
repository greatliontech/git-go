package object_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/object"
)

var benchReadLinksSink []object.Link

func BenchmarkReadLinks(b *testing.B) {
	ctx := context.Background()
	entries := make([]object.Entry, 32)
	for i := range entries {
		blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(fmt.Sprintf("blob-%d", i)))
		if err != nil {
			b.Fatal(err)
		}
		e, err := object.NewEntry(fmt.Sprintf("file-%02d.txt", i), object.ModeRegular, blob)
		if err != nil {
			b.Fatal(err)
		}
		entries[i] = e
	}
	tree, err := object.NewTree(ctx, object.SHA1, entries)
	if err != nil {
		b.Fatal(err)
	}
	wire, err := object.ReadAll(ctx, tree)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.SetBytes(int64(len(wire)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		links, err := object.ReadLinks(object.SHA1, object.KindTree, wire)
		if err != nil || len(links) != len(entries) {
			b.Fatalf("ReadLinks: len=%d err=%v", len(links), err)
		}
		benchReadLinksSink = links
	}
}
