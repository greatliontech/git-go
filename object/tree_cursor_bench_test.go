package object

import (
	"context"
	"fmt"
	"testing"
)

var (
	benchTreeCursorModeSink    Mode
	benchTreeCursorNameLenSink int
	benchTreeCursorIDSink      ID
)

func BenchmarkTreeCursor(b *testing.B) {
	ctx := context.Background()
	entries := make([]Entry, 64)
	for i := range entries {
		blob, err := NewBlob(ctx, SHA1, NewStringContent(fmt.Sprintf("blob-%d", i)))
		if err != nil {
			b.Fatal(err)
		}
		e, err := NewEntry(fmt.Sprintf("entry-%03d.go", i), ModeRegular, blob)
		if err != nil {
			b.Fatal(err)
		}
		entries[i] = e
	}
	tree, err := NewTree(ctx, SHA1, entries)
	if err != nil {
		b.Fatal(err)
	}
	wire, err := ReadAll(ctx, tree)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.SetBytes(int64(len(wire)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cur := NewTreeCursor(SHA1, wire)
		var (
			lastMode Mode
			nameSum  int
			lastID   ID
			seen     int
		)
		for cur.Next() {
			lastMode = cur.ClassifiedMode()
			nameSum += len(cur.NameBytes())
			lastID = cur.ID()
			seen++
		}
		if err := cur.Err(); err != nil {
			b.Fatal(err)
		}
		if seen != len(entries) {
			b.Fatalf("seen=%d, want %d", seen, len(entries))
		}
		benchTreeCursorModeSink = lastMode
		benchTreeCursorNameLenSink = nameSum
		benchTreeCursorIDSink = lastID
	}
}
