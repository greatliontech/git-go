package patch

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
)

type testTargetSourceDecorator struct {
	inner TargetSource
}

func (d testTargetSourceDecorator) LookupTarget(ctx context.Context, view TargetView, path string) (TargetEntry, error) {
	return d.inner.LookupTarget(ctx, view, path)
}

func (d testTargetSourceDecorator) UnwrapTargetSource() TargetSource {
	return d.inner
}

func TestTargetSourcesDecoratorUnwrappingAndNilAdapters(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-apply-byte-buffer",
		"REQ-patch-apply-inputs",
		"REQ-patch-apply-install-stale",
	)

	ctx := context.Background()

	if !TargetFiles.Valid() || !TargetCached.Valid() || !TargetIndexAndFiles.Valid() || TargetProfile(9).Valid() {
		t.Fatalf("TargetProfile.Valid mismatch")
	}
	if !TargetViewWorking.Valid() || !TargetViewIndex.Valid() || TargetView(9).Valid() {
		t.Fatalf("TargetView.Valid mismatch")
	}
	if _, err := (TargetSourceFunc)(nil).LookupTarget(ctx, TargetViewWorking, "a.txt"); !errors.Is(err, ErrInvalidApplyOptions) {
		t.Fatalf("nil TargetSourceFunc err = %v", err)
	}

	// MemoryTargetSource defensive clones input Content and synthesizes parent dirs.
	rawBuf := []byte("hi\n")
	memSrc := MemoryTargetSource(map[string]FileState{
		"dir/sub/file.txt": {Present: true, Mode: object.ModeRegular, Content: rawBuf},
	})
	rawBuf[0] = 'X'
	fileEntry, err := memSrc.LookupTarget(ctx, TargetViewWorking, "dir/sub/file.txt")
	if err != nil || string(fileEntry.Content) != "hi\n" {
		t.Fatalf("MemoryTargetSource mutated by caller slice edit: (%+v, %v)", fileEntry, err)
	}
	dirEntry, err := memSrc.LookupTarget(ctx, TargetViewWorking, "dir/sub")
	if err != nil || !dirEntry.Present || dirEntry.Mode != object.ModeDir {
		t.Fatalf("MemoryTargetSource parent dir = (%+v, %v)", dirEntry, err)
	}

	// TreeTargetSource(nil, nil) binds to the empty-tree OID in the resolved format,
	// and TargetSourceAs preserves BoundTreeSource, HasIndexSource, and Formatter across decorators!
	emptyTreeSrc := testTargetSourceDecorator{inner: TreeTargetSource(nil, nil)}
	bt, ok := TargetSourceAs[BoundTreeSource](emptyTreeSrc)
	if !ok {
		t.Fatalf("TargetSourceAs[BoundTreeSource] failed across decorator")
	}
	sha1EmptyID, hasSHA1 := bt.BoundTreeID(object.SHA1)
	sha256EmptyID, hasSHA256 := bt.BoundTreeID(object.SHA256)
	if !hasSHA1 || sha1EmptyID != computeObjectID(object.SHA1, object.KindTree, nil) {
		t.Fatalf("SHA-1 empty BoundTreeID = (%s, %v)", sha1EmptyID, hasSHA1)
	}
	if !hasSHA256 || sha256EmptyID != computeObjectID(object.SHA256, object.KindTree, nil) {
		t.Fatalf("SHA-256 empty BoundTreeID = (%s, %v)", sha256EmptyID, hasSHA256)
	}

	// Applying to TreeTargetSource(nil, nil) and installing onto a non-empty tree refuses with ErrStalePlan!
	addWire := []byte(
		"diff --git a/new.txt b/new.txt\n" +
			"new file mode 100644\n" +
			"--- /dev/null\n" +
			"+++ b/new.txt\n" +
			"@@ -0,0 +1,1 @@\n" +
			"+hello\n",
	)
	rep, err := ApplyWire(ctx, emptyTreeSrc, nil, addWire, DefaultApplyOptions())
	if err != nil {
		t.Fatalf("ApplyWire on TreeTargetSource(nil, nil): %v", err)
	}
	if !rep.BoundTreeID.IsSet() {
		t.Fatalf("expected TreeTargetSource(nil, nil) to bind empty-tree ID on report")
	}
	store := newTestObjectReader(object.SHA1)
	bOther := mustMemBlob(object.SHA1, []byte("other\n"))
	_ = store.Persist(ctx, bOther)
	nonEmptyTree, _ := object.ModifyTree(ctx, object.SHA1, nil, object.MustNewTreeEdit("other.txt", object.ModeRegular, bOther))
	if _, err := InstallTree(ctx, object.SHA1, nonEmptyTree, store, store, rep); !errors.Is(err, ErrStalePlan) {
		t.Fatalf("expected ErrStalePlan installing empty-tree report onto non-empty tree, got %v", err)
	}

	// ContentTargetSource over SHA-256 diff.ContentSource exposes Format() == SHA256!
	blob256 := mustMemBlob(object.SHA256, []byte("from-sha256-src\n"))
	reader256 := newTestObjectReader(object.SHA256, blob256)
	cSrc := testTargetSourceDecorator{inner: ContentTargetSource(map[string]diff.Side{
		"nested/item.txt": {Present: true, Path: "nested/item.txt", Mode: object.ModeRegular, ID: blob256.ID()},
	}, diff.ReaderContentSource(reader256))}
	f, ok := TargetSourceAs[object.Formatter](cSrc)
	if !ok || f.Format() != object.SHA256 {
		t.Fatalf("ContentTargetSource Format = (%v, %v), want SHA256", f, ok)
	}
	gotEntry, err := cSrc.LookupTarget(ctx, TargetViewWorking, "nested/item.txt")
	if err != nil || !gotEntry.Present || string(gotEntry.Content) != "from-sha256-src\n" {
		t.Fatalf("ContentTargetSource file = (%+v, %v)", gotEntry, err)
	}
	if idxDir, err := cSrc.LookupTarget(ctx, TargetViewIndex, "nested"); err != nil || idxDir.Present {
		t.Fatalf("ContentTargetSource TargetViewIndex must omit directory entries, got (%+v, %v)", idxDir, err)
	}
	if workDir, err := cSrc.LookupTarget(ctx, TargetViewWorking, "nested"); err != nil || !workDir.Present || workDir.Mode != object.ModeDir {
		t.Fatalf("ContentTargetSource TargetViewWorking directory = (%+v, %v)", workDir, err)
	}

	// Replacing directory `dir/f.txt` with file `dir` succeeds on TreeTargetSource under TargetIndexAndFiles!
	bLeaf := mustMemBlob(object.SHA1, []byte("leaf\n"))
	_ = store.Persist(ctx, bLeaf)
	dirTree, _ := object.ModifyTree(ctx, object.SHA1, nil, object.MustNewTreeEdit("dir/f.txt", object.ModeRegular, bLeaf))
	_ = store.Persist(ctx, dirTree)
	dirToFileWire := []byte(
		"diff --git a/dir/f.txt b/dir/f.txt\n" +
			"deleted file mode 100644\n" +
			"--- a/dir/f.txt\n" +
			"+++ /dev/null\n" +
			"@@ -1,1 +0,0 @@\n" +
			"-leaf\n" +
			"diff --git a/dir b/dir\n" +
			"new file mode 100644\n" +
			"--- /dev/null\n" +
			"+++ b/dir\n" +
			"@@ -0,0 +1,1 @@\n" +
			"+regular_dir_file\n",
	)
	idxAndFilesOpts := DefaultApplyOptions()
	idxAndFilesOpts.TargetProfile = TargetIndexAndFiles
	dtfRep, err := ApplyWire(ctx, TreeTargetSource(dirTree, store), store, dirToFileWire, idxAndFilesOpts)
	if err != nil || len(dtfRep.Paths) != 2 {
		t.Fatalf("TreeTargetSource TargetIndexAndFiles dir->file failed: (%+v, %v)", dtfRep, err)
	}
}
