package objmem

import (
	"context"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/object"
)

var benchMemStoreBytesSink []byte

//gofresh:pure
func BenchmarkMemStore(b *testing.B) {
	ctx := context.Background()
	ident := object.Identity{
		Name:  "Bench Author",
		Email: "bench@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}

	const fileCount = 200
	entries := make([]object.Entry, fileCount)
	for i := range fileCount {
		blob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte(fmt.Sprintf("blob-content-%03d\n", i))))
		if err != nil {
			b.Fatal(err)
		}
		entry, err := object.NewEntry(fmt.Sprintf("file-%03d.txt", i), object.ModeRegular, blob)
		if err != nil {
			b.Fatal(err)
		}
		entries[i] = entry
	}
	tree, err := object.NewTree(ctx, object.SHA1, entries)
	if err != nil {
		b.Fatal(err)
	}
	commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewBytesContent([]byte("benchmark commit\n")),
	})
	if err != nil {
		b.Fatal(err)
	}

	b.Run("PersistSubgraph200", func(b *testing.B) {
		s, storeErr := New(object.SHA1, DefaultOptions())
		if storeErr != nil {
			b.Fatalf("New: %v", storeErr)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			clear(s.objects)
			if err := s.Persist(ctx, commit); err != nil {
				b.Fatal(err)
			}
		}
	})

	populated, storeErr2 := New(object.SHA1, DefaultOptions())
	if storeErr2 != nil {
		b.Fatalf("New: %v", storeErr2)
	}
	if err := populated.Persist(ctx, commit); err != nil {
		b.Fatal(err)
	}
	prefix := commit.ID().String()[:12]

	b.Run("LookupAndReadAll", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			id, err := populated.ResolvePrefix(ctx, prefix)
			if err != nil {
				b.Fatal(err)
			}
			obj, err := populated.Object(ctx, id)
			if err != nil {
				b.Fatal(err)
			}
			raw, err := object.ReadAll(ctx, obj)
			if err != nil || len(raw) == 0 {
				b.Fatal(err)
			}
			benchMemStoreBytesSink = raw
		}
	})
}
