package object_test

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/greatliontech/git-go/object"
)

type mapObjReader struct {
	format object.Format
	objs   map[object.ID]object.Object
}

func (m *mapObjReader) Format() object.Format { return m.format }
func (m *mapObjReader) Object(_ context.Context, id object.ID) (object.Object, error) {
	if o, ok := m.objs[id]; ok {
		return o, nil
	}
	return nil, &object.MissingObjectError{ID: id}
}

type unboundEntryStub struct {
	format object.Format
	name   string
	mode   object.Mode
	id     object.ID
}

func (e unboundEntryStub) Format() object.Format         { return e.format }
func (e unboundEntryStub) Name() string                  { return e.name }
func (e unboundEntryStub) Mode() object.Mode             { return e.mode }
func (e unboundEntryStub) TargetID() object.ID           { return e.id }
func (e unboundEntryStub) Object() (object.Object, bool) { return nil, false }

type unboundTreeStub struct {
	object.Tree
	entries map[string]object.Entry
}

func (t unboundTreeStub) Entry(_ context.Context, name string) (object.Entry, error) {
	if e, ok := t.entries[name]; ok {
		return e, nil
	}
	return nil, &object.MissingFieldError{Field: name}
}

func TestLookupTreeBlobAsTreeAndAsBlob(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store := &mapObjReader{format: object.SHA1, objs: map[object.ID]object.Object{}}

	leafBlob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("*.go text\n")))
	if err != nil {
		t.Fatal(err)
	}
	store.objs[leafBlob.ID()] = leafBlob

	subEntry, err := object.NewEntry(".gitattributes", object.ModeRegular, leafBlob)
	if err != nil {
		t.Fatal(err)
	}
	subTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{subEntry})
	if err != nil {
		t.Fatal(err)
	}
	rawSub, _ := object.ReadAll(ctx, subTree)
	lazySub, _ := object.NewLazyObject(subTree.ID(), object.KindTree, object.NewBytesContent(rawSub), nil)
	store.objs[subTree.ID()] = lazySub

	dirEntry, err := object.NewEntry("pkg", object.ModeDir, subTree)
	if err != nil {
		t.Fatal(err)
	}
	fileEntry, err := object.NewEntry("README.md", object.ModeRegular, leafBlob)
	if err != nil {
		t.Fatal(err)
	}
	gitlinkID, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	submodEntry, err := object.NewGitlink(object.SHA1, "submod", gitlinkID)
	if err != nil {
		t.Fatal(err)
	}
	builtRoot, err := object.NewTree(ctx, object.SHA1, []object.Entry{fileEntry, dirEntry, submodEntry})
	if err != nil {
		t.Fatal(err)
	}
	rawRoot, _ := object.ReadAll(ctx, builtRoot)
	lazyRootObj, err := object.NewLazyObject(builtRoot.ID(), object.KindTree, object.NewBytesContent(rawRoot), nil)
	if err != nil {
		t.Fatal(err)
	}
	rootTree := lazyRootObj.(object.Tree)

	// Custom unbound entry without objs returns CapabilityUnavailableError.
	ubTree := unboundTreeStub{
		Tree: rootTree,
		entries: map[string]object.Entry{
			"pkg": unboundEntryStub{format: object.SHA1, name: "pkg", mode: object.ModeDir, id: subTree.ID()},
		},
	}
	if _, _, err := object.LookupTreeBlob(ctx, ubTree, nil, "pkg/.gitattributes", "pkg/.gitattributes"); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("LookupTreeBlob(unbound entry, nil objs) = %v, want ErrCapabilityUnavailable", err)
	}

	// Lazy decoded tree without objs returns ErrNotFound when traversing into unloaded child tree.
	if _, _, err := object.LookupTreeBlob(ctx, rootTree, nil, "pkg/.gitattributes", "pkg/.gitattributes"); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("LookupTreeBlob(lazy tree, nil objs) = %v, want ErrNotFound", err)
	}

	// With objs, nested lazy subtree and leaf blob resolve cleanly.
	gotBlob, ok, err := object.LookupTreeBlob(ctx, rootTree, store, "pkg/.gitattributes", "pkg/.gitattributes")
	if err != nil || !ok || gotBlob.ID() != leafBlob.ID() {
		t.Fatalf("LookupTreeBlob(pkg/.gitattributes) = (%v, %v, %v)", gotBlob, ok, err)
	}
	rc, err := gotBlob.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(raw) != "*.go text\n" {
		t.Fatalf("blob bytes = %q", raw)
	}

	// Missing paths, non-dir intermediate, dir/gitlink leaves return (nil, false, nil).
	for _, probe := range []string{"", "missing", "README.md/sub", "pkg", "submod"} {
		if b, found, err := object.LookupTreeBlob(ctx, rootTree, store, probe, probe); err != nil || found || b != nil {
			t.Fatalf("LookupTreeBlob(%q) = (%v, %v, %v), want (nil, false, nil)", probe, b, found, err)
		}
	}

	if _, err := object.AsTree(nil, nil); !errors.Is(err, object.ErrUnexpectedObjectType) {
		t.Fatalf("AsTree(nil) = %v, want ErrUnexpectedObjectType", err)
	}
	if _, err := object.AsBlob(nil, nil); !errors.Is(err, object.ErrUnexpectedObjectType) {
		t.Fatalf("AsBlob(nil) = %v, want ErrUnexpectedObjectType", err)
	}
	if _, err := object.AsCommit(nil, nil); !errors.Is(err, object.ErrUnexpectedObjectType) {
		t.Fatalf("AsCommit(nil) = %v, want ErrUnexpectedObjectType", err)
	}
	if _, err := object.AsTag(nil, nil); !errors.Is(err, object.ErrUnexpectedObjectType) {
		t.Fatalf("AsTag(nil) = %v, want ErrUnexpectedObjectType", err)
	}

	// Wrong-kind objects fail with ErrUnexpectedObjectType across all four As* helpers.
	if _, err := object.AsTree(leafBlob, nil); !errors.Is(err, object.ErrUnexpectedObjectType) {
		t.Fatalf("AsTree(blob) = %v, want ErrUnexpectedObjectType", err)
	}
	if _, err := object.AsBlob(builtRoot, nil); !errors.Is(err, object.ErrUnexpectedObjectType) {
		t.Fatalf("AsBlob(tree) = %v, want ErrUnexpectedObjectType", err)
	}

	ident := object.Identity{
		Name:  "Author",
		Email: "author@example.com",
		When:  object.RecordedTime{Seconds: 1700000000},
	}
	commitObj, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      builtRoot,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("init\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	tagObj, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  commitObj,
		Name:    "v1.0.0",
		Message: object.NewStringContent("tag msg\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := object.AsBlob(commitObj, nil); !errors.Is(err, object.ErrUnexpectedObjectType) {
		t.Fatalf("AsBlob(commit) = %v, want ErrUnexpectedObjectType", err)
	}
	if _, err := object.AsCommit(leafBlob, nil); !errors.Is(err, object.ErrUnexpectedObjectType) {
		t.Fatalf("AsCommit(blob) = %v, want ErrUnexpectedObjectType", err)
	}
	if _, err := object.AsTag(commitObj, nil); !errors.Is(err, object.ErrUnexpectedObjectType) {
		t.Fatalf("AsTag(commit) = %v, want ErrUnexpectedObjectType", err)
	}

	rawCommitBytes, _ := object.ReadAll(ctx, commitObj)
	rawTagBytes, _ := object.ReadAll(ctx, tagObj)
	gotCommit, err := object.AsCommit(plainObjStub{id: commitObj.ID(), kind: object.KindCommit, raw: rawCommitBytes}, store)
	if err != nil || gotCommit.ID() != commitObj.ID() {
		t.Fatalf("AsCommit(plainObjStub) = (%v, %v)", gotCommit, err)
	}
	gotTag, err := object.AsTag(plainObjStub{id: tagObj.ID(), kind: object.KindTag, raw: rawTagBytes}, store)
	if err != nil || gotTag.ID() != tagObj.ID() {
		t.Fatalf("AsTag(plainObjStub) = (%v, %v)", gotTag, err)
	}
	if name, nErr := gotTag.Name(ctx); nErr != nil || name != "v1.0.0" {
		t.Fatalf("AsTag(plainObjStub).Name = (%q, %v)", name, nErr)
	}

	// Conflicting Reader format fails with ErrFormatMismatch even when obj already satisfies Tree/Blob/Commit/Tag.
	sha256Store := &mapObjReader{format: object.SHA256}
	if _, err := object.AsTree(builtRoot, sha256Store); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("AsTree(SHA1, SHA256 store) = %v, want ErrFormatMismatch", err)
	}
	if _, err := object.AsBlob(leafBlob, sha256Store); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("AsBlob(SHA1, SHA256 store) = %v, want ErrFormatMismatch", err)
	}
	if _, err := object.AsCommit(commitObj, sha256Store); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("AsCommit(SHA1, SHA256 store) = %v, want ErrFormatMismatch", err)
	}
	if _, err := object.AsTag(tagObj, sha256Store); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("AsTag(SHA1, SHA256 store) = %v, want ErrFormatMismatch", err)
	}
}

type plainObjStub struct {
	id   object.ID
	kind object.Kind
	raw  []byte
}

func (p plainObjStub) ID() object.ID                        { return p.id }
func (p plainObjStub) Format() object.Format                { return p.id.Format() }
func (p plainObjStub) Kind() object.Kind                    { return p.kind }
func (p plainObjStub) Size(context.Context) (uint64, error) { return uint64(len(p.raw)), nil }
func (p plainObjStub) Open(context.Context) (io.ReadCloser, error) {
	return object.NewBytesContent(p.raw).Open(context.Background())
}
