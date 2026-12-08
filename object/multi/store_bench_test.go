package multi

import (
	"context"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/object"
)

var (
	benchMultiBytesSink []byte
	benchMultiCountSink int
)

//gofresh:pure
func BenchmarkMultiStoreAndStagingOverlay(b *testing.B) {
	ctx := context.Background()
	primary := newTestMemStore(object.SHA1)
	alt := newTestMemStore(object.SHA1)

	const (
		altCount     = 100
		overlapCount = 40
	)
	altBlobs := make([]object.Object, altCount)
	for i := range altCount {
		blob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte(fmt.Sprintf("alt-blob-%03d\n", i))))
		if err != nil {
			b.Fatal(err)
		}
		altBlobs[i] = blob
	}
	if err := alt.Persist(ctx, altBlobs...); err != nil {
		b.Fatal(err)
	}
	// Populate overlapping objects in primary so UnionEachDeduplicated exercises deduplication.
	if err := primary.Persist(ctx, altBlobs[:overlapCount]...); err != nil {
		b.Fatal(err)
	}

	entries := make([]object.Entry, altCount)
	for i, blob := range altBlobs {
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
	if err := primary.Persist(ctx, tree); err != nil {
		b.Fatal(err)
	}

	u := mustNewStore(primary, alt)
	altOnlyID := altBlobs[altCount-1].ID()
	wantUniqueCount := altCount + 1

	b.Run("UnionFallbackReadAll", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			obj, err := u.Object(ctx, altOnlyID)
			if err != nil {
				b.Fatal(err)
			}
			raw, err := object.ReadAll(ctx, obj)
			if err != nil || len(raw) == 0 {
				b.Fatal(err)
			}
			benchMultiBytesSink = raw
		}
	})

	b.Run("UnionEachDeduplicated", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			seen := 0
			err := u.Each(ctx, func(object.ID) error {
				seen++
				return nil
			})
			if err != nil || seen != wantUniqueCount {
				b.Fatalf("Each: seen=%d want=%d err=%v", seen, wantUniqueCount, err)
			}
			benchMultiCountSink = seen
		}
	})

	stagedBlobs := make([]object.Object, 16)
	for i := range stagedBlobs {
		sb, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte(fmt.Sprintf("quarantined-payload-%02d\n", i))))
		if err != nil {
			b.Fatal(err)
		}
		stagedBlobs[i] = sb
	}

	b.Run("StagingOverlayCommit", func(b *testing.B) {
		target := newTestMemStore(object.SHA1)
		stage := newTestMemStore(object.SHA1)
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			clear(target.objects)
			clear(stage.objects)
			ov, err := NewStagingOverlay(target, stage)
			if err != nil {
				b.Fatal(err)
			}
			if err := ov.View().Persist(ctx, stagedBlobs...); err != nil {
				b.Fatal(err)
			}
			if err := ov.Commit(ctx); err != nil {
				b.Fatal(err)
			}
			if len(target.objects) != len(stagedBlobs) {
				b.Fatalf("target objects=%d, want %d", len(target.objects), len(stagedBlobs))
			}
		}
	})
}
