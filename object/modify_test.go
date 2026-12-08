package object

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"pgregory.net/rapid"
)

func sampleTestIdentity() Identity {
	return Identity{
		Name:  "Alice Developer",
		Email: "alice@example.com",
		When: RecordedTime{
			Seconds:       1700000000,
			OffsetMinutes: 120,
		},
	}
}

func mustBuildTestBlob(t *testing.T, format Format, data string) Blob {
	t.Helper()
	b, err := NewBlob(context.Background(), format, NewStringContent(data))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	return b
}

func TestPathWalkingAndFollowPath(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	src := newMapReader(SHA1)

	blobFID := putRawTestObject(t, ctx, src, KindBlob, "hello world\n")
	missingID, err := ParseID(SHA1, "9999999999999999999999999999999999999999")
	if err != nil {
		t.Fatalf("ParseID: %v", err)
	}

	var subTreeBuf bytes.Buffer
	writeRawTreeEntry(&subTreeBuf, ModeRegular, "inner.txt", blobFID)
	subTreeBytes := subTreeBuf.Bytes()
	subTreeID := putRawTestObject(t, ctx, src, KindTree, string(subTreeBytes))

	var rootTreeBuf bytes.Buffer
	writeRawTreeEntry(&rootTreeBuf, ModeDir, "dir", subTreeID)
	writeRawTreeEntry(&rootTreeBuf, ModeRegular, "file.txt", blobFID)
	rootTreeID := putRawTestObject(t, ctx, src, KindTree, rootTreeBuf.String())

	rootObj, err := src.Object(ctx, rootTreeID)
	if err != nil {
		t.Fatalf("src.Object(rootTreeID): %v", err)
	}
	rootTree := rootObj.(Tree)

	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()

	for _, badPath := range []string{"", "/", "/a", "a/", "a//b", ".", "./a", "..", "../a", "a/../b", "a\x00b"} {
		if _, err := LookupPath(cancelCtx, rootTree, badPath); !errors.Is(err, ErrOutsideRoot) {
			t.Fatalf("LookupPath(%q) = %v, want ErrOutsideRoot ahead of cancel", badPath, err)
		}
	}

	lookupEntry, err := LookupPath(ctx, rootTree, "dir/inner.txt")
	if err != nil || lookupEntry.TargetID() != blobFID {
		t.Fatalf("LookupPath(dir/inner.txt) = (%+v, %v)", lookupEntry, err)
	}
	if _, err := LookupPath(ctx, rootTree, "no_such_file"); !errors.Is(err, ErrMissingField) {
		t.Fatalf("LookupPath(no_such_file) err = %v, want ErrMissingField", err)
	}
	if _, err := LookupPath(ctx, rootTree, "file.txt/child"); !errors.Is(err, ErrMissingField) {
		t.Fatalf("LookupPath(file.txt/child) err = %v, want ErrMissingField", err)
	}
	if _, err := LookupPath(cancelCtx, rootTree, "file.txt"); !errors.Is(err, context.Canceled) {
		t.Fatalf("LookupPath(cancelCtx) = %v, want context.Canceled", err)
	}

	var badDirBuf bytes.Buffer
	writeRawTreeEntry(&badDirBuf, ModeDir, "bad_dir", missingID)
	badDirTreeID := putRawTestObject(t, ctx, src, KindTree, badDirBuf.String())
	badDirObj, _ := src.Object(ctx, badDirTreeID)
	badDirTree := badDirObj.(Tree)
	if _, err := LookupPath(ctx, badDirTree, "bad_dir/child"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("LookupPath(bad_dir/child) = %v, want ErrNotFound", err)
	}

	var dupTreeBuf bytes.Buffer
	writeRawTreeEntry(&dupTreeBuf, ModeRegular, "dup", blobFID)
	writeRawTreeEntry(&dupTreeBuf, ModeExecutable, "dup", blobFID)
	dupTreeID := putRawTestObject(t, ctx, src, KindTree, dupTreeBuf.String())
	dupTreeObj, _ := src.Object(ctx, dupTreeID)
	dupTree := dupTreeObj.(Tree)
	if _, err := LookupPath(ctx, dupTree, "dup"); !errors.Is(err, ErrDuplicateField) {
		t.Fatalf("LookupPath(dupTree, dup) = %v, want ErrDuplicateField", err)
	}

	// Custom non-Tree directory Object preserves bound Reader for 2-level traversal.
	var dir1Buf bytes.Buffer
	writeRawTreeEntry(&dir1Buf, ModeDir, "dir2", subTreeID)
	dir1Bytes := dir1Buf.Bytes()
	dir1ID := putRawTestObject(t, ctx, src, KindTree, string(dir1Bytes))
	plainDir1Obj := &plainObjectStub{
		Content: NewBytesContent(dir1Bytes),
		id:      dir1ID,
		kind:    KindTree,
	}
	dir1Entry, err := NewEntry("dir1", ModeDir, plainDir1Obj)
	if err != nil {
		t.Fatal(err)
	}
	customRoot, err := NewTree(ctx, SHA1, []Entry{dir1Entry})
	if err != nil {
		t.Fatal(err)
	}
	boundCustomRoot := BindReader(customRoot, src).(Tree)
	nestedEntry, err := LookupPath(ctx, boundCustomRoot, "dir1/dir2/inner.txt")
	if err != nil || nestedEntry.TargetID() != blobFID {
		t.Fatalf("LookupPath(dir1/dir2/inner.txt) = (%+v, %v), want target %v", nestedEntry, err, blobFID)
	}

	assertPanics(t, func() { _, _ = LookupPath(ctx, nil, "..") })
}

func TestPutPathsDeletePathsAndCopyOnWriteModifiers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	b1 := mustBuildTestBlob(t, SHA1, "one\n")
	b2 := mustBuildTestBlob(t, SHA1, "two\n")
	b3 := mustBuildTestBlob(t, SHA1, "three\n")
	subID, err := ParseID(SHA1, "1111111111111111111111111111111111111111")
	if err != nil {
		t.Fatalf("ParseID: %v", err)
	}

	gitlinkEntry, err := NewGitlink(SHA1, "submod", subID)
	if err != nil {
		t.Fatalf("NewGitlink: %v", err)
	}

	t1, err := PutPaths(ctx, SHA1, nil,
		MustNewPathEntry("dir/sub/file1.txt", ModeRegular, b1),
		MustNewPathEntry("dir/file2.sh", ModeExecutable, b2),
		PathEntry{Path: "submod", Entry: gitlinkEntry},
	)
	if err != nil {
		t.Fatalf("PutPaths initial: %v", err)
	}
	e1, err := LookupPath(ctx, t1, "dir/sub/file1.txt")
	if err != nil || e1.TargetID() != b1.ID() || e1.Mode() != ModeRegular {
		t.Fatalf("LookupPath dir/sub/file1.txt = (%+v, %v)", e1, err)
	}
	e2, err := LookupPath(ctx, t1, "dir/file2.sh")
	if err != nil || e2.TargetID() != b2.ID() || e2.Mode() != ModeExecutable {
		t.Fatalf("LookupPath dir/file2.sh = (%+v, %v)", e2, err)
	}
	eSub, err := LookupPath(ctx, t1, "submod")
	if err != nil || eSub.TargetID() != subID || eSub.Mode() != ModeGitlink {
		t.Fatalf("LookupPath submod = (%+v, %v)", eSub, err)
	}

	t2, err := PutPaths(ctx, SHA1, t1, MustNewPathEntry("dir/sub/file1.txt", ModeRegular, b3))
	if err != nil {
		t.Fatalf("PutPaths update: %v", err)
	}
	if t2.ID() == t1.ID() {
		t.Fatalf("PutPaths did not update root tree ID")
	}
	e1Updated, err := LookupPath(ctx, t2, "dir/sub/file1.txt")
	if err != nil || e1Updated.TargetID() != b3.ID() {
		t.Fatalf("LookupPath updated = (%+v, %v)", e1Updated, err)
	}

	t3, err := DeletePaths(ctx, t2, "dir/sub/file1.txt", "no/such/path", "dir/sub/file1.txt")
	if err != nil {
		t.Fatalf("DeletePaths: %v", err)
	}
	if _, err := LookupPath(ctx, t3, "dir/sub"); !errors.Is(err, ErrMissingField) {
		t.Fatalf("expected empty dir/sub to be pruned, got %v", err)
	}
	if _, err := LookupPath(ctx, t3, "dir/file2.sh"); err != nil {
		t.Fatalf("expected dir/file2.sh to remain, got %v", err)
	}

	if gotNil, err := DeletePaths(ctx, nil, "dir/file2.sh"); err != nil || gotNil != nil {
		t.Fatalf("DeletePaths(nil) = (%v, %v), want (nil, nil)", gotNil, err)
	}

	ident := sampleTestIdentity()
	c1, err := NewCommit(ctx, SHA1, CommitSpec{
		Tree:      t1,
		Author:    ident,
		Committer: ident,
		Encoding:  opt.Of("UTF-8"),
		ExtraHeaders: []Header{
			{Name: "x-test", Value: "old"},
		},
		Message: NewStringContent("initial\n"),
	})
	if err != nil {
		t.Fatalf("NewCommit: %v", err)
	}

	c2, err := ModifyCommit(ctx, c1, func(spec *CommitSpec) {
		spec.Tree = t2
		spec.ExtraHeaders = []Header{
			{Name: "x-test", Value: "new"},
			{Name: "x-added", Value: "added"},
		}
		spec.Message = NewStringContent("modified\n")
	})
	if err != nil {
		t.Fatalf("ModifyCommit: %v", err)
	}
	gotTree, err := c2.Tree(ctx)
	if err != nil || gotTree.ID() != t2.ID() {
		t.Fatalf("c2.Tree = (%v, %v)", gotTree, err)
	}
	extra, err := c2.ExtraHeaders(ctx)
	if err != nil || len(extra) != 2 || extra[0].Value != "new" || extra[1].Name != "x-added" {
		t.Fatalf("c2.ExtraHeaders = (%+v, %v)", extra, err)
	}

	c4, err := ModifyCommit(ctx, c2, func(spec *CommitSpec) {
		spec.Tree = t3
		spec.Message = NewStringContent("reworded\n")
	})
	if err != nil {
		t.Fatalf("ModifyCommit(c4): %v", err)
	}
	c4Tree, err := c4.Tree(ctx)
	if err != nil || c4Tree.ID() != t3.ID() {
		t.Fatalf("c4.Tree = (%v, %v)", c4Tree, err)
	}

	tag1, err := NewTag(ctx, SHA1, TagSpec{
		Target:  c1,
		Name:    "v1.0.0",
		Tagger:  opt.Of(ident),
		Message: NewStringContent("release v1.0.0\n"),
	})
	if err != nil {
		t.Fatalf("NewTag: %v", err)
	}
	tag2, err := ModifyTag(ctx, tag1, func(spec *TagSpec) {
		spec.Target = c4
		spec.Name = "v1.0.1"
	})
	if err != nil {
		t.Fatalf("ModifyTag: %v", err)
	}
	gotName, err := tag2.Name(ctx)
	if err != nil || gotName != "v1.0.1" {
		t.Fatalf("tag2.Name = (%q, %v)", gotName, err)
	}
	gotTarget, err := tag2.Target(ctx)
	if err != nil || gotTarget.ID() != c4.ID() {
		t.Fatalf("tag2.Target = (%v, %v)", gotTarget, err)
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	leafB1, err := NewEntry("file.txt", ModeRegular, b1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PutPaths(cancelCtx, SHA1, nil, PathEntry{Path: "", Entry: leafB1}); !errors.Is(err, ErrInvalidObject) {
		t.Fatalf("PutPaths(cancelCtx, empty) = %v, want ErrInvalidObject before hashing", err)
	}

	dirEnt, err := NewEntry("sub", ModeDir, t1)
	if err != nil {
		t.Fatal(err)
	}
	_, err = PutPaths(ctx, SHA1, nil, PathEntry{Path: "sub", Entry: dirEnt})
	assertInvalidObject(t, err, "badFilemode", "mode", "info")
	_, err = NewPathEntry("sub", ModeDir, t1)
	assertInvalidObject(t, err, "badFilemode", "mode", "info")
	_, err = PutPaths(ctx, SHA1, nil, PathEntry{Path: "sub"})
	assertInvalidObject(t, err, "badFilemode", "mode", "info")

	_, err = PutPaths(ctx, SHA1, nil,
		MustNewPathEntry("a/b", ModeRegular, b1),
		MustNewPathEntry("a/b", ModeRegular, b2),
	)
	assertInvalidObject(t, err, "duplicateEntries", "a/b", "error")

	_, err = PutPaths(ctx, SHA1, nil,
		MustNewPathEntry("a/b", ModeRegular, b1),
		MustNewPathEntry("a/b/c", ModeRegular, b2),
	)
	assertInvalidObject(t, err, "duplicateEntries", "a/b/c", "error")

	_, err = PutPaths(ctx, SHA1, nil,
		MustNewPathEntry("a/b/c", ModeRegular, b1),
		MustNewPathEntry("a/b", ModeRegular, b2),
	)
	assertInvalidObject(t, err, "duplicateEntries", "a/b", "error")
}

func TestModifyTreeConflictsTransitionsAndLaziness(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	b1 := mustBuildTestBlob(t, SHA1, "one\n")
	b2 := mustBuildTestBlob(t, SHA1, "two\n")
	b3 := mustBuildTestBlob(t, SHA1, "three\n")
	b256 := mustBuildTestBlob(t, SHA256, "sha256\n")

	if _, err := ModifyTree(ctx, FormatUnset, nil); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("ModifyTree(FormatUnset) = %v, want ErrInvalidID", err)
	}
	if _, err := ModifyTree(ctx, SHA1, nil, MustNewTreeEdit("x", ModeRegular, b256)); !errors.Is(err, ErrFormatMismatch) {
		t.Fatalf("ModifyTree(format mismatch) = %v, want ErrFormatMismatch", err)
	}
	if _, err := ModifyTree(ctx, SHA1, nil, TreeEdit{Path: "x", Delete: true, Entry: MustNewTreeEdit("x", ModeRegular, b1).Entry}); !errors.Is(err, ErrInvalidObject) {
		t.Fatalf("ModifyTree(Delete with non-nil Entry) = %v, want ErrInvalidObject", err)
	}

	// Empty base + delete-only yields canonical empty tree.
	emptyTree, err := NewTree(ctx, SHA1, nil)
	if err != nil {
		t.Fatal(err)
	}
	gotEmpty, err := ModifyTree(ctx, SHA1, nil, DeleteTreeEdit("absent/file"))
	if err != nil || gotEmpty.ID() != emptyTree.ID() {
		t.Fatalf("ModifyTree(nil, delete) = (%v, %v), want empty tree %v", gotEmpty, err, emptyTree.ID())
	}

	// File -> Directory (F->D) replacement composes in both edit orders.
	baseWithFile, err := PutPaths(ctx, SHA1, nil, MustNewPathEntry("a/b", ModeRegular, b1))
	if err != nil {
		t.Fatal(err)
	}
	fd1, err := ModifyTree(ctx, SHA1, baseWithFile,
		DeleteTreeEdit("a/b"),
		MustNewTreeEdit("a/b/c", ModeRegular, b2),
	)
	if err != nil {
		t.Fatalf("ModifyTree F->D (delete then put): %v", err)
	}
	fd2, err := ModifyTree(ctx, SHA1, baseWithFile,
		MustNewTreeEdit("a/b/c", ModeRegular, b2),
		DeleteTreeEdit("a/b"),
	)
	if err != nil {
		t.Fatalf("ModifyTree F->D (put then delete): %v", err)
	}
	if fd1.ID() != fd2.ID() {
		t.Fatalf("F->D order dependence: %s != %s", fd1.ID(), fd2.ID())
	}
	if e, err := LookupPath(ctx, fd1, "a/b/c"); err != nil || e.TargetID() != b2.ID() {
		t.Fatalf("F->D LookupPath(a/b/c) = (%+v, %v)", e, err)
	}

	// Directory -> File (D->F) replacement composes in both edit orders.
	df1, err := ModifyTree(ctx, SHA1, fd1,
		DeleteTreeEdit("a/b/c"),
		MustNewTreeEdit("a/b", ModeExecutable, b3),
	)
	if err != nil {
		t.Fatalf("ModifyTree D->F (delete then put): %v", err)
	}
	df2, err := ModifyTree(ctx, SHA1, fd1,
		MustNewTreeEdit("a/b", ModeExecutable, b3),
		DeleteTreeEdit("a/b/c"),
	)
	if err != nil {
		t.Fatalf("ModifyTree D->F (put then delete): %v", err)
	}
	if df1.ID() != df2.ID() {
		t.Fatalf("D->F order dependence: %s != %s", df1.ID(), df2.ID())
	}
	if e, err := LookupPath(ctx, df1, "a/b"); err != nil || e.Mode() != ModeExecutable || e.TargetID() != b3.ID() {
		t.Fatalf("D->F LookupPath(a/b) = (%+v, %v)", e, err)
	}

	// Deleting a directory and putting a new file underneath clears old siblings.
	baseMulti, err := PutPaths(ctx, SHA1, nil,
		MustNewPathEntry("a/b/old1", ModeRegular, b1),
		MustNewPathEntry("a/b/old2", ModeRegular, b2),
	)
	if err != nil {
		t.Fatal(err)
	}
	replacedDir, err := ModifyTree(ctx, SHA1, baseMulti,
		DeleteTreeEdit("a/b"),
		MustNewTreeEdit("a/b/new", ModeRegular, b3),
	)
	if err != nil {
		t.Fatalf("ModifyTree clear+put: %v", err)
	}
	if _, err := LookupPath(ctx, replacedDir, "a/b/old1"); !errors.Is(err, ErrMissingField) {
		t.Fatalf("expected old1 cleared, got %v", err)
	}
	if e, err := LookupPath(ctx, replacedDir, "a/b/new"); err != nil || e.TargetID() != b3.ID() {
		t.Fatalf("LookupPath(a/b/new) = (%+v, %v)", e, err)
	}

	// Deleting all entries yields canonical empty tree.
	clearedAll, err := ModifyTree(ctx, SHA1, replacedDir, DeleteTreeEdit("a/b/new"))
	if err != nil || clearedAll.ID() != emptyTree.ID() {
		t.Fatalf("ModifyTree delete all = (%v, %v), want %v", clearedAll, err, emptyTree.ID())
	}

	// Duplicate exact paths (any Delete combination) and prefix-conflicting non-deletes fail.
	for _, conflict := range [][]TreeEdit{
		{DeleteTreeEdit("a/b"), DeleteTreeEdit("a/b")},
		{DeleteTreeEdit("a/b"), MustNewTreeEdit("a/b", ModeRegular, b1)},
		{MustNewTreeEdit("a/b", ModeRegular, b1), DeleteTreeEdit("a/b")},
		{MustNewTreeEdit("a/b", ModeRegular, b1), MustNewTreeEdit("a/b", ModeRegular, b2)},
		{MustNewTreeEdit("a/b", ModeRegular, b1), MustNewTreeEdit("a/b/c", ModeRegular, b2)},
		{MustNewTreeEdit("a/b/c", ModeRegular, b1), MustNewTreeEdit("a/b", ModeRegular, b2)},
	} {
		_, err := ModifyTree(ctx, SHA1, nil, conflict...)
		assertInvalidObject(t, err, "duplicateEntries", conflict[1].Path, "error")
	}

	// Single-pass subtree rebuild and untouched sibling laziness:
	// Build a lazy store-backed root tree where "untouched" points to an absent ID
	// in store (so opening "untouched" would fail with ErrNotFound), and "touched/x"
	// receives 3 concurrent edits in a single ModifyTree call.
	store := newMapReader(SHA1)
	store.put(b1)
	store.put(b2)
	store.put(b3)

	var touchedXBuf bytes.Buffer
	writeRawTreeEntry(&touchedXBuf, ModeRegular, "1.txt", b1.ID())
	writeRawTreeEntry(&touchedXBuf, ModeRegular, "2.txt", b2.ID())
	touchedXID := putRawTestObject(t, ctx, store, KindTree, touchedXBuf.String())

	var touchedBuf bytes.Buffer
	writeRawTreeEntry(&touchedBuf, ModeDir, "x", touchedXID)
	touchedID := putRawTestObject(t, ctx, store, KindTree, touchedBuf.String())

	unloadedSiblingID := mustParseTestID(t, SHA1, "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef")
	var lazyRootBuf bytes.Buffer
	writeRawTreeEntry(&lazyRootBuf, ModeDir, "touched", touchedID)
	writeRawTreeEntry(&lazyRootBuf, ModeDir, "untouched", unloadedSiblingID)
	lazyRootID := putRawTestObject(t, ctx, store, KindTree, lazyRootBuf.String())

	lazyRootObj, err := store.Object(ctx, lazyRootID)
	if err != nil {
		t.Fatal(err)
	}
	clear(store.reads)

	updatedLazy, err := ModifyTree(ctx, SHA1, lazyRootObj.(Tree),
		MustNewTreeEdit("touched/x/1.txt", ModeRegular, b3),
		DeleteTreeEdit("touched/x/2.txt"),
		MustNewTreeEdit("touched/x/3.txt", ModeExecutable, b2),
	)
	if err != nil {
		t.Fatalf("ModifyTree on lazy root failed: %v", err)
	}
	if store.reads[unloadedSiblingID] != 0 {
		t.Fatalf("untouched sibling subtree was read %d times, want 0", store.reads[unloadedSiblingID])
	}
	if store.reads[touchedID] != 1 || store.reads[touchedXID] != 1 {
		t.Fatalf("expected O(changed subtrees) single read per modified dir, got touched=%d touched/x=%d",
			store.reads[touchedID], store.reads[touchedXID])
	}
	if e, err := LookupPath(ctx, updatedLazy, "touched/x/1.txt"); err != nil || e.TargetID() != b3.ID() {
		t.Fatalf("LookupPath(touched/x/1.txt) = (%+v, %v)", e, err)
	}
	if _, err := LookupPath(ctx, updatedLazy, "touched/x/2.txt"); !errors.Is(err, ErrMissingField) {
		t.Fatalf("expected touched/x/2.txt deleted, got %v", err)
	}
	if e, err := LookupPath(ctx, updatedLazy, "touched/x/3.txt"); err != nil || e.TargetID() != b2.ID() || e.Mode() != ModeExecutable {
		t.Fatalf("LookupPath(touched/x/3.txt) = (%+v, %v)", e, err)
	}

	// Regression: custom TreeEdit.Entry rejects ModeGitlink with bound object and mismatched TargetID vs Object().ID().
	badGitlinkEntry := customModifyEntry{format: SHA1, name: "sub", mode: ModeGitlink, tid: b1.ID(), obj: b1, hasObj: true}
	if _, err := ModifyTree(ctx, SHA1, nil, TreeEdit{Path: "sub", Entry: badGitlinkEntry}); !errors.Is(err, ErrInvalidObject) {
		t.Fatalf("ModifyTree(ModeGitlink with bound object) = %v, want ErrInvalidObject", err)
	}
	mismatchEntry := customModifyEntry{format: SHA1, name: "mismatch.txt", mode: ModeRegular, tid: b2.ID(), obj: b1, hasObj: true}
	if _, err := ModifyTree(ctx, SHA1, nil, TreeEdit{Path: "mismatch.txt", Entry: mismatchEntry}); !errors.Is(err, ErrInvalidObject) {
		t.Fatalf("ModifyTree(mismatched Entry TargetID) = %v, want ErrInvalidObject", err)
	}
}

type customModifyEntry struct {
	format Format
	name   string
	mode   Mode
	tid    ID
	obj    Object
	hasObj bool
}

func (e customModifyEntry) Format() Format         { return e.format }
func (e customModifyEntry) Name() string           { return e.name }
func (e customModifyEntry) Mode() Mode             { return e.mode }
func (e customModifyEntry) TargetID() ID           { return e.tid }
func (e customModifyEntry) Object() (Object, bool) { return e.obj, e.hasObj }

func applyFlatTreeReference(flat map[string]Entry, edits []TreeEdit, built map[int]Entry) {
	for _, e := range edits {
		if !e.Delete {
			continue
		}
		for k := range flat {
			if k == e.Path || strings.HasPrefix(k, e.Path+"/") {
				delete(flat, k)
			}
		}
	}
	for i, e := range edits {
		if e.Delete {
			continue
		}
		for k := range flat {
			if strings.HasPrefix(k, e.Path+"/") || strings.HasPrefix(e.Path, k+"/") {
				delete(flat, k)
			}
		}
		flat[e.Path] = built[i]
	}
}

func buildTreeFromFlatReference(t *rapid.T, ctx context.Context, format Format, flat map[string]Entry) Tree {
	if len(flat) == 0 {
		tr, err := NewTree(ctx, format, nil)
		if err != nil {
			t.Fatal(err)
		}
		return tr
	}
	keys := slices.Sorted(maps.Keys(flat))
	updates := make([]PathEntry, len(keys))
	for i, p := range keys {
		updates[i] = PathEntry{Path: p, Entry: flat[p]}
	}
	tr, err := PutPaths(ctx, format, nil, updates...)
	if err != nil {
		t.Fatalf("buildTreeFromFlatReference: %v", err)
	}
	return tr
}

func TestModifyTreeRapidDifferential(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]Format{SHA1, SHA256}).Draw(rt, "format")
		pathGen := rapid.Custom(func(rt *rapid.T) string {
			depth := rapid.IntRange(1, 4).Draw(rt, "depth")
			parts := make([]string, depth)
			for i := range parts {
				parts[i] = rapid.SampledFrom([]string{"a", "b", "c", "d"}).Draw(rt, fmt.Sprintf("c%d", i))
			}
			return strings.Join(parts, "/")
		})

		leafGen := func(label, path string) Entry {
			parts := strings.Split(path, "/")
			comp := parts[len(parts)-1]
			mode := rapid.SampledFrom([]Mode{ModeRegular, ModeExecutable, ModeSymlink, ModeGitlink}).Draw(rt, label+"_mode")
			if mode == ModeGitlink {
				raw := rapid.SliceOfN(rapid.Byte(), format.RawSize(), format.RawSize()).Draw(rt, label+"_gid")
				raw[0] |= 1
				gid, err := IDFromRawBytes(format, raw)
				if err != nil {
					rt.Fatal(err)
				}
				ge, err := NewGitlink(format, comp, gid)
				if err != nil {
					rt.Fatal(err)
				}
				return ge
			}
			blob, err := NewBlob(ctx, format, NewBytesContent(rapid.SliceOfN(rapid.Byte(), 0, 16).Draw(rt, label+"_payload")))
			if err != nil {
				rt.Fatal(err)
			}
			le, err := NewEntry(comp, mode, blob)
			if err != nil {
				rt.Fatal(err)
			}
			return le
		}

		// Build random prefix-free initial flat map.
		flat := make(map[string]Entry)
		initCount := rapid.IntRange(0, 8).Draw(rt, "initCount")
		for i := 0; i < initCount; i++ {
			p := pathGen.Draw(rt, fmt.Sprintf("initPath_%d", i))
			for k := range flat {
				if k == p || strings.HasPrefix(k, p+"/") || strings.HasPrefix(p, k+"/") {
					delete(flat, k)
				}
			}
			flat[p] = leafGen(fmt.Sprintf("init_%d", i), p)
		}

		var base Tree
		if len(flat) > 0 || rapid.Bool().Draw(rt, "nonNilEmptyBase") {
			base = buildTreeFromFlatReference(rt, ctx, format, flat)
		}

		// Generate random conflict-free batch of edits.
		editCount := rapid.IntRange(0, 8).Draw(rt, "editCount")
		var edits []TreeEdit
		built := make(map[int]Entry)
		for i := 0; i < editCount; i++ {
			p := pathGen.Draw(rt, fmt.Sprintf("editPath_%d", i))
			isDel := rapid.Bool().Draw(rt, fmt.Sprintf("editDel_%d", i))
			conflict := false
			for _, prev := range edits {
				if prev.Path == p {
					conflict = true
					break
				}
				if !isDel && !prev.Delete && (strings.HasPrefix(p, prev.Path+"/") || strings.HasPrefix(prev.Path, p+"/")) {
					conflict = true
					break
				}
			}
			if conflict {
				continue
			}
			if isDel {
				edits = append(edits, DeleteTreeEdit(p))
			} else {
				leaf := leafGen(fmt.Sprintf("edit_%d", i), p)
				idx := len(edits)
				built[idx] = leaf
				if rapid.Bool().Draw(rt, fmt.Sprintf("useEntry_%d", i)) {
					edits = append(edits, TreeEdit{Path: p, Entry: leaf})
				} else {
					obj, _ := leaf.Object()
					if leaf.Mode() == ModeGitlink {
						edits = append(edits, MustNewGitlinkTreeEdit(format, p, leaf.TargetID()))
					} else {
						edits = append(edits, MustNewTreeEdit(p, leaf.Mode(), obj))
					}
				}
			}
		}

		gotTree, err := ModifyTree(ctx, format, base, edits...)
		if err != nil {
			rt.Fatalf("ModifyTree failed on valid batch %+v: %v", edits, err)
		}
		applyFlatTreeReference(flat, edits, built)
		wantTree := buildTreeFromFlatReference(rt, ctx, format, flat)
		if gotTree.ID() != wantTree.ID() {
			rt.Fatalf("ModifyTree ID = %s, want reference ID %s (edits=%+v)", gotTree.ID(), wantTree.ID(), edits)
		}
	})
}

func TestModifyTreeSubtreeSplicingAndNoOpShortCircuit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	b1, err := NewBlob(ctx, SHA1, NewStringContent("leaf-1\n"))
	if err != nil {
		t.Fatal(err)
	}
	b2, err := NewBlob(ctx, SHA1, NewStringContent("leaf-2\n"))
	if err != nil {
		t.Fatal(err)
	}
	emptySub, err := NewTree(ctx, SHA1, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Empty subtree target is rejected as badTree in both NewSubtreeEdit and NewTreeEdit.
	if _, err := NewSubtreeEdit("shards/empty", emptySub); !errors.Is(err, ErrInvalidObject) {
		t.Fatalf("NewSubtreeEdit(empty) = %v, want ErrInvalidObject", err)
	}
	if _, err := NewTreeEdit("shards/empty", ModeDir, emptySub); !errors.Is(err, ErrInvalidObject) {
		t.Fatalf("NewTreeEdit(ModeDir, empty) = %v, want ErrInvalidObject", err)
	}

	// Build lazy store-backed root and lazy spliced subtree; verify 0 reads on untouched sibling and 0 reads on spliced subtree!
	store := newMapReader(SHA1)
	store.put(b1)
	store.put(b2)

	var shardABuf bytes.Buffer
	writeRawTreeEntry(&shardABuf, ModeRegular, "a.txt", b1.ID())
	shardAID := putRawTestObject(t, ctx, store, KindTree, shardABuf.String())

	var newShardABuf bytes.Buffer
	writeRawTreeEntry(&newShardABuf, ModeRegular, "a1.txt", b1.ID())
	writeRawTreeEntry(&newShardABuf, ModeRegular, "a2.txt", b2.ID())
	newShardAID := putRawTestObject(t, ctx, store, KindTree, newShardABuf.String())

	unloadedShardBID := mustParseTestID(t, SHA1, "cafebabecafebabecafebabecafebabecafebabe")
	var shardsBuf bytes.Buffer
	writeRawTreeEntry(&shardsBuf, ModeDir, "pkg-a", shardAID)
	writeRawTreeEntry(&shardsBuf, ModeDir, "pkg-b", unloadedShardBID)
	shardsID := putRawTestObject(t, ctx, store, KindTree, shardsBuf.String())

	var rootBuf bytes.Buffer
	writeRawTreeEntry(&rootBuf, ModeDir, "shards", shardsID)
	rootID := putRawTestObject(t, ctx, store, KindTree, rootBuf.String())

	lazyRootObj, err := store.Object(ctx, rootID)
	if err != nil {
		t.Fatal(err)
	}
	lazyNewShardObj, err := store.Object(ctx, newShardAID)
	if err != nil {
		t.Fatal(err)
	}
	clear(store.reads)

	// 1. O(depth) subtree splice neither reads untouched sibling pkg-b nor reads inside lazyNewShardObj!
	spliced, err := ModifyTree(ctx, SHA1, lazyRootObj.(Tree), MustNewSubtreeEdit("shards/pkg-a", lazyNewShardObj.(Tree)))
	if err != nil {
		t.Fatalf("ModifyTree(NewSubtreeEdit): %v", err)
	}
	if store.reads[unloadedShardBID] != 0 || store.reads[newShardAID] != 0 || store.reads[shardAID] != 0 {
		t.Fatalf("unexpected subtree reads: shardB=%d newShardA=%d oldShardA=%d, want 0/0/0",
			store.reads[unloadedShardBID], store.reads[newShardAID], store.reads[shardAID])
	}

	// 2. No-op put short-circuit returns identical root ID without rebuilding ancestors when target is unchanged.
	clear(store.reads)
	noopRes, err := ModifyTree(ctx, SHA1, spliced, MustNewSubtreeEdit("shards/pkg-a", lazyNewShardObj.(Tree)))
	if err != nil {
		t.Fatalf("ModifyTree(no-op subtree): %v", err)
	}
	if noopRes.ID() != spliced.ID() {
		t.Fatalf("no-op ModifyTree ID = %s, want %s", noopRes.ID(), spliced.ID())
	}

	// 3. Composable [NewSubtreeEdit("shards/pkg-a", sub), DeleteTreeEdit("shards/pkg-a/a2.txt")] works in both orders!
	composed1, err := ModifyTree(ctx, SHA1, lazyRootObj.(Tree),
		MustNewSubtreeEdit("shards/pkg-a", lazyNewShardObj.(Tree)),
		DeleteTreeEdit("shards/pkg-a/a2.txt"),
	)
	if err != nil {
		t.Fatalf("ModifyTree(splice then delete): %v", err)
	}
	composed2, err := ModifyTree(ctx, SHA1, lazyRootObj.(Tree),
		DeleteTreeEdit("shards/pkg-a/a2.txt"),
		MustNewSubtreeEdit("shards/pkg-a", lazyNewShardObj.(Tree)),
	)
	if err != nil {
		t.Fatalf("ModifyTree(delete then splice): %v", err)
	}
	wantComposed, err := ModifyTree(ctx, SHA1, lazyRootObj.(Tree),
		DeleteTreeEdit("shards/pkg-a/a.txt"),
		MustNewTreeEdit("shards/pkg-a/a1.txt", ModeRegular, b1),
	)
	if err != nil {
		t.Fatalf("ModifyTree(wantComposed): %v", err)
	}
	if composed1.ID() != composed2.ID() || composed1.ID() != wantComposed.ID() {
		t.Fatalf("composed splice+delete IDs = (%s, %s), want %s", composed1.ID(), composed2.ID(), wantComposed.ID())
	}

	// 4. Trie conflict detection rejects ancestor/descendant puts in both orders at scale without O(N^2) blowup.
	var bulkEdits []TreeEdit
	for i := range 2000 {
		bulkEdits = append(bulkEdits, MustNewTreeEdit(fmt.Sprintf("bulk/dir-%03d/file-%04d.txt", i/20, i), ModeRegular, b1))
	}
	bulkTree, err := ModifyTree(ctx, SHA1, nil, bulkEdits...)
	if err != nil || bulkTree.ID().IsNull() {
		t.Fatalf("2000-entry ModifyTree = (%v, %v)", bulkTree, err)
	}
	bulkConflict := append(slices.Clone(bulkEdits), MustNewSubtreeEdit("bulk/dir-010", lazyNewShardObj.(Tree)))
	if _, err := ModifyTree(ctx, SHA1, nil, bulkConflict...); !errors.Is(err, ErrInvalidObject) {
		t.Fatalf("ModifyTree(descendant put + ancestor subtree put) = %v, want ErrInvalidObject", err)
	}

	// 5. Replacing an unbound wire-decoded tree entry with an in-memory Object of the same ID retains the in-memory payload capability so CollectPersistBatch includes the child for an empty target store.
	unboundBase, err := NewLazyObject(shardAID, KindTree, NewBytesContent(shardABuf.Bytes()), nil)
	if err != nil {
		t.Fatal(err)
	}
	rehydrated, err := ModifyTree(ctx, SHA1, unboundBase.(Tree),
		MustNewTreeEdit("a.txt", ModeRegular, b1),
	)
	if err != nil {
		t.Fatalf("ModifyTree(rehydrated over unbound wire tree): %v", err)
	}
	emptyDst := newMapReader(SHA1)
	batch, err := CollectPersistBatch(ctx, SHA1, emptyDst, nil, rehydrated)
	if err != nil {
		t.Fatalf("CollectPersistBatch(rehydrated): %v", err)
	}
	foundB1 := false
	for _, pe := range batch {
		if pe.Object.ID() == b1.ID() {
			foundB1 = true
		}
	}
	if !foundB1 {
		t.Fatal("expected CollectPersistBatch(rehydrated) to include in-memory b1")
	}

	// 6. NewTreeEdit("", ModeDir, nonTree) validates path components (emptyName) ahead of target type!
	_, emptyDirErr := NewTreeEdit("", ModeDir, b1)
	var invObjErr *InvalidObjectError
	if !errors.As(emptyDirErr, &invObjErr) || invObjErr.Check != "emptyName" {
		t.Fatalf("NewTreeEdit(\"\", ModeDir, blob) = %v, want *InvalidObjectError(Check=emptyName)", emptyDirErr)
	}
}
