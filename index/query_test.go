package index

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/object"
)

type countingIndexReader struct {
	snap  Snapshot
	calls atomic.Int32
}

func (r *countingIndexReader) Format() object.Format { return object.SHA1 }
func (r *countingIndexReader) ReadIndex(ctx context.Context) (Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	r.calls.Add(1)
	return r.snap, nil
}

type uncomparableIndexReader struct {
	fn   func()
	snap Snapshot
}

func (r uncomparableIndexReader) Format() object.Format { return object.SHA1 }
func (r uncomparableIndexReader) ReadIndex(_ context.Context) (Snapshot, error) {
	return r.snap, nil
}

func TestQueryCacheSameReaderAndLookupBlobOrSparseEntry(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	memObjs := newMemObjectStore(object.SHA1)
	bMerged, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("merged\n")))
	bOurs, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("ours\n")))
	bSparse, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("sparse\n")))
	_ = memObjs.Persist(ctx, bMerged, bOurs, bSparse)

	spEntry, _ := object.NewEntry(".gitignore", object.ModeRegular, bSparse)
	spTree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{spEntry})
	_ = memObjs.Persist(ctx, spTree)

	idx := New(object.SHA1)
	_ = idx.Set(Entry{Path: ".gitignore", Mode: object.ModeRegular, ID: bMerged.ID(), Stage: StageMerged})
	_ = idx.Set(Entry{Path: "conf/.gitattributes", Mode: object.ModeRegular, ID: bOurs.ID(), Stage: StageOurs})
	_, _ = idx.SetWithOptions(Entry{
		Path:  "sp/",
		Mode:  object.ModeDir,
		ID:    spTree.ID(),
		Stage: StageMerged,
		Flags: Flags{SkipWorktree: true},
	}, SetOptions{AllowSparseDir: true})

	cr := &countingIndexReader{snap: Snapshot{Index: idx, Present: true}}
	if !SameReader(cr, cr) || SameReader(nil, nil) {
		t.Fatal("SameReader comparability mismatch on pointer/nil")
	}
	unc := uncomparableIndexReader{fn: func() {}, snap: cr.snap}
	if SameReader(unc, unc) {
		t.Fatal("SameReader must return false on uncomparable dynamic struct")
	}

	cCtx := WithQueryCache(ctx)
	if WithQueryCache(cCtx) != cCtx {
		t.Fatal("WithQueryCache must reuse existing context cache")
	}
	s1, err := ReadIndexCached(cCtx, cr)
	if err != nil || !s1.Present {
		t.Fatalf("ReadIndexCached #1 = (%+v, %v)", s1, err)
	}
	// Mutating s1.Index must not corrupt subsequent cached snapshots!
	_, _ = s1.Index.Remove(".gitignore")
	s2, err := ReadIndexCached(cCtx, cr)
	if err != nil || !s2.Present || cr.calls.Load() != 1 {
		t.Fatalf("ReadIndexCached #2 calls = %d, want 1", cr.calls.Load())
	}
	if _, ok := s2.Index.EntryStage(".gitignore", StageMerged); !ok {
		t.Fatal("mutating returned Snapshot.Index corrupted cached entry")
	}
	for range 3 {
		if _, err := ReadIndexCached(cCtx, unc); err != nil {
			t.Fatalf("ReadIndexCached(uncomparable): %v", err)
		}
	}
	qic := cCtx.Value(queryIndexCacheKey{}).(*queryIndexCache)
	if len(qic.entries) != 1 {
		t.Fatalf("uncomparable Reader polluted queryIndexCache: len=%d, want 1", len(qic.entries))
	}

	for _, tc := range []struct {
		path string
		want string
	}{
		{path: ".gitignore", want: "merged\n"},
		{path: "conf/.gitattributes", want: "ours\n"},
		{path: "sp/.gitignore", want: "sparse\n"},
	} {
		blob, ok, err := LookupBlobOrSparseEntry(ctx, idx, memObjs, tc.path, tc.path)
		if err != nil || !ok {
			t.Fatalf("LookupBlobOrSparseEntry(%q) = (%v, %v, %v)", tc.path, blob, ok, err)
		}
		rc, _ := blob.Open(ctx)
		raw, _ := io.ReadAll(rc)
		_ = rc.Close()
		if string(raw) != tc.want {
			t.Fatalf("LookupBlobOrSparseEntry(%q) bytes = %q, want %q", tc.path, raw, tc.want)
		}
	}

	if _, _, err := LookupBlobOrSparseEntry(ctx, idx, nil, "sp/.gitignore", "sp/.gitignore"); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("LookupBlobOrSparseEntry(sparse, nil objs) = %v, want ErrCapabilityUnavailable", err)
	}
	if b, ok, err := LookupBlobOrSparseEntry(ctx, idx, memObjs, "missing", "missing"); err != nil || ok || b != nil {
		t.Fatalf("LookupBlobOrSparseEntry(missing) = (%v, %v, %v)", b, ok, err)
	}
	// LookupStage0BlobOrSparseEntry skips unmerged higher-stage entries while resolving stage-0 blobs and sparse directories.
	if b, ok, err := LookupStage0BlobOrSparseEntry(ctx, idx, memObjs, "conf/.gitattributes", "conf/.gitattributes", false); err != nil || ok || b != nil {
		t.Fatalf("LookupStage0BlobOrSparseEntry(unmerged stage-2) = (%v, %v, %v), want (nil, false, nil)", b, ok, err)
	}
	if b, ok, err := LookupStage0BlobOrSparseEntry(ctx, idx, memObjs, "sp/.gitignore", "sp/.gitignore", false); err != nil || !ok || b == nil {
		t.Fatalf("LookupStage0BlobOrSparseEntry(sparse dir) = (%v, %v, %v), want sparse blob", b, ok, err)
	}
}
