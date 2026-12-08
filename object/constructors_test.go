package object

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"io/fs"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"pgregory.net/rapid"
)

type customEntry struct {
	format   Format
	name     string
	mode     Mode
	targetID ID
	target   Object
}

func (e customEntry) Format() Format         { return e.format }
func (e customEntry) Name() string           { return e.name }
func (e customEntry) Mode() Mode             { return e.mode }
func (e customEntry) TargetID() ID           { return e.targetID }
func (e customEntry) Object() (Object, bool) { return e.target, e.target != nil }

type scriptedReadCloser struct {
	reads    func([]byte) (int, error)
	closeErr error
}

func (r *scriptedReadCloser) Read(p []byte) (int, error) { return r.reads(p) }
func (r *scriptedReadCloser) Close() error               { return r.closeErr }

type mapReader struct {
	format  Format
	objects map[ID]Object
	reads   map[ID]int
}

func newMapReader(format Format) *mapReader {
	return &mapReader{
		format:  format,
		objects: make(map[ID]Object),
		reads:   make(map[ID]int),
	}
}

func (m *mapReader) Format() Format { return m.format }

func (m *mapReader) put(obj Object) {
	m.objects[obj.ID()] = BindReader(obj, m)
}

func (m *mapReader) Object(ctx context.Context, id ID) (Object, error) {
	if !id.IsSet() || id.IsNull() {
		return nil, &InvalidLookupArgumentError{ID: id}
	}
	if id.Format() != m.format {
		return nil, &FormatMismatchError{Expected: m.format, Actual: id.Format(), ID: id}
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	m.reads[id]++
	obj, ok := m.objects[id]
	if !ok {
		return nil, &MissingObjectError{ID: id}
	}
	return obj, nil
}

func (m *mapReader) Has(ctx context.Context, id ID) (bool, error) {
	if !id.IsSet() || id.IsNull() {
		return false, &InvalidLookupArgumentError{ID: id}
	}
	if id.Format() != m.format {
		return false, &FormatMismatchError{Expected: m.format, Actual: id.Format(), ID: id}
	}
	if err := checkContext(ctx); err != nil {
		return false, err
	}
	_, ok := m.objects[id]
	return ok, nil
}

func TestCanonicalConstructors(t *testing.T) {
	ctx := context.Background()
	ident := Identity{
		Name:  "Ada Lovelace",
		Email: "ada@example.com",
		When:  RecordedTime{Seconds: 1700000000, OffsetMinutes: 120},
	}

	blob1, err := NewBlob(ctx, SHA1, NewBytesContent([]byte("hello world\n")))
	if err != nil {
		t.Fatalf("NewBlob(blob1) error: %v", err)
	}
	blob2, err := NewBlob(ctx, SHA1, NewStringContent("#!/bin/sh\necho hi\n"))
	if err != nil {
		t.Fatalf("NewBlob(blob2) error: %v", err)
	}
	submodID, _ := ParseID(SHA1, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")

	eSubFile, err := NewEntry("run.sh", ModeExecutable, blob2)
	if err != nil {
		t.Fatalf("NewEntry(run.sh) error: %v", err)
	}
	subTree, err := NewTree(ctx, SHA1, []Entry{eSubFile})
	if err != nil {
		t.Fatalf("NewTree(subTree) error: %v", err)
	}

	eReadme, err := NewEntry("README.md", ModeRegular, blob1)
	if err != nil {
		t.Fatalf("NewEntry(README.md) error: %v", err)
	}
	eSubDir, err := NewEntry("bin", ModeDir, subTree)
	if err != nil {
		t.Fatalf("NewEntry(bin) error: %v", err)
	}
	eGitlink, err := NewGitlink(SHA1, "vendor", submodID)
	if err != nil {
		t.Fatalf("NewGitlink(vendor) error: %v", err)
	}

	rootTree, err := NewTree(ctx, SHA1, []Entry{eGitlink, eSubDir, eReadme})
	if err != nil {
		t.Fatalf("NewTree(rootTree) error: %v", err)
	}

	entries, err := rootTree.Entries(ctx)
	if err != nil || len(entries) != 3 {
		t.Fatalf("rootTree.Entries = (%+v, %v)", entries, err)
	}
	if entries[0].Name() != "README.md" || entries[1].Name() != "bin" || entries[2].Name() != "vendor" {
		t.Fatalf("unexpected sorted entry names: %q, %q, %q", entries[0].Name(), entries[1].Name(), entries[2].Name())
	}
	if _, ok := entries[2].Object(); ok {
		t.Fatal("gitlink entry Object() should report ok=false")
	}
	if gotEntry, err := rootTree.Entry(ctx, "README.md"); err != nil || gotEntry.TargetID() != blob1.ID() {
		t.Fatalf("rootTree.Entry(README.md) = (%+v, %v)", gotEntry, err)
	}
	if _, err := rootTree.Entry(ctx, "nonexistent"); !errors.Is(err, ErrMissingField) {
		t.Fatalf("rootTree.Entry(nonexistent) = %v, want ErrMissingField", err)
	}

	parentCommit, err := NewCommit(ctx, SHA1, CommitSpec{
		Tree:      subTree,
		Author:    ident,
		Committer: ident,
		Message:   NewStringContent("initial\n"),
	})
	if err != nil {
		t.Fatalf("NewCommit(parent) error: %v", err)
	}

	childCommit, err := NewCommit(ctx, SHA1, CommitSpec{
		Tree:         rootTree,
		Parents:      []Commit{parentCommit},
		Author:       ident,
		Committer:    ident,
		Encoding:     opt.Of("UTF-8"),
		ExtraHeaders: []Header{{Name: "x-note", Value: "line1\nline2"}},
		Message:      NewStringContent("second\n"),
	})
	if err != nil {
		t.Fatalf("NewCommit(child) error: %v", err)
	}

	tag, err := NewTag(ctx, SHA1, TagSpec{
		Target:       childCommit,
		Name:         "v1.0.0",
		Tagger:       opt.Of(ident),
		ExtraHeaders: []Header{{Name: "x-tag", Value: "meta"}},
		Message:      NewStringContent("release v1.0.0\n"),
	})
	if err != nil {
		t.Fatalf("NewTag error: %v", err)
	}

	// Verify in-memory accessors on Commit and Tag.
	if tr, err := childCommit.Tree(ctx); err != nil || tr.ID() != rootTree.ID() {
		t.Fatalf("childCommit.Tree = (%+v, %v)", tr, err)
	}
	if ps, err := childCommit.Parents(ctx); err != nil || len(ps) != 1 || ps[0].ID() != parentCommit.ID() {
		t.Fatalf("childCommit.Parents = (%+v, %v)", ps, err)
	}
	if a, err := childCommit.Author(ctx); err != nil || a != ident {
		t.Fatalf("childCommit.Author = (%+v, %v)", a, err)
	}
	if cm, err := childCommit.Committer(ctx); err != nil || cm != ident {
		t.Fatalf("childCommit.Committer = (%+v, %v)", cm, err)
	}
	if gotEnc, ok, err := childCommit.Encoding(ctx); err != nil || !ok || gotEnc != "UTF-8" {
		t.Fatalf("childCommit.Encoding = (%q, %v, %v)", gotEnc, ok, err)
	}
	if _, ok, err := parentCommit.Encoding(ctx); err != nil || ok {
		t.Fatalf("parentCommit.Encoding = (%v, %v), want false", ok, err)
	}
	if eh, err := childCommit.ExtraHeaders(ctx); err != nil || len(eh) != 1 || eh[0].Name != "x-note" {
		t.Fatalf("childCommit.ExtraHeaders = (%+v, %v)", eh, err)
	}
	msgContent, err := childCommit.Message(ctx)
	if err != nil {
		t.Fatalf("childCommit.Message error: %v", err)
	}
	msgRC, err := msgContent.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	msgBytes, _ := io.ReadAll(msgRC)
	_ = msgRC.Close()
	if string(msgBytes) != "second\n" {
		t.Fatalf("childCommit.Message bytes = %q, want \"second\\n\"", msgBytes)
	}

	if tgt, err := tag.Target(ctx); err != nil || tgt.ID() != childCommit.ID() {
		t.Fatalf("tag.Target = (%+v, %v)", tgt, err)
	}
	if tName, err := tag.Name(ctx); err != nil || tName != "v1.0.0" {
		t.Fatalf("tag.Name = (%q, %v)", tName, err)
	}
	if tgr, ok, err := tag.Tagger(ctx); err != nil || !ok || tgr != ident {
		t.Fatalf("tag.Tagger = (%+v, %v, %v)", tgr, ok, err)
	}
	if teh, err := tag.ExtraHeaders(ctx); err != nil || len(teh) != 1 || teh[0].Name != "x-tag" {
		t.Fatalf("tag.ExtraHeaders = (%+v, %v)", teh, err)
	}
}

func TestConstructorFormatFirstAndRefusingChecks(t *testing.T) {
	ctx := context.Background()
	sha1Blob, _ := NewBlob(ctx, SHA1, NewStringContent("a"))
	sha256Blob, _ := NewBlob(ctx, SHA256, NewStringContent("a"))
	sha1Entry, _ := NewEntry("a", ModeRegular, sha1Blob)
	sha256Entry, _ := NewEntry("a", ModeRegular, sha256Blob)
	sha1Tree, _ := NewTree(ctx, SHA1, []Entry{sha1Entry})
	sha256Tree, _ := NewTree(ctx, SHA256, []Entry{sha256Entry})
	ident := Identity{Name: "A", Email: "a@b"}
	sha1Commit, _ := NewCommit(ctx, SHA1, CommitSpec{Tree: sha1Tree, Author: ident, Committer: ident})
	sha256Commit, _ := NewCommit(ctx, SHA256, CommitSpec{Tree: sha256Tree, Author: ident, Committer: ident})
	nullSHA1, _ := SHA1.NullID()
	nullSHA256, _ := SHA256.NullID()

	// NewEntry & NewGitlink errors.
	_, err := NewEntry("a", ModeRegular, nil)
	assertInvalidObject(t, err, "nullSha1", "id", "warning")
	_, err = NewEntry("a", ModeRegular, &blobObject{baseObj: &baseObj{id: nullSHA1, kind: KindBlob}})
	assertInvalidObject(t, err, "nullSha1", "id", "warning")
	_, err = NewEntry("a", ModeGitlink, sha1Blob)
	assertInvalidObject(t, err, "badFilemode", "mode", "info")
	_, err = NewEntry("a", Mode(0o100600), sha1Blob)
	assertInvalidObject(t, err, "badFilemode", "mode", "info")
	if _, err := NewEntry("a", ModeDir, sha1Blob); !errors.Is(err, ErrUnexpectedObjectType) {
		t.Fatalf("NewEntry(ModeDir, blob) = %v, want ErrUnexpectedObjectType", err)
	}
	if _, err := NewEntry("a", ModeRegular, sha1Tree); !errors.Is(err, ErrUnexpectedObjectType) {
		t.Fatalf("NewEntry(ModeRegular, tree) = %v, want ErrUnexpectedObjectType", err)
	}
	if _, err := NewGitlink(FormatUnset, "a", nullSHA1); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("NewGitlink(FormatUnset) = %v, want ErrInvalidID", err)
	}
	if _, err := NewGitlink(SHA1, "", sha256Blob.ID()); !errors.Is(err, ErrFormatMismatch) {
		t.Fatalf("NewGitlink format-first = %v, want ErrFormatMismatch", err)
	}
	_, err = NewGitlink(SHA1, "", sha1Blob.ID())
	assertInvalidObject(t, err, "emptyName", "name", "warning")
	_, err = NewGitlink(SHA1, "a", nullSHA1)
	assertInvalidObject(t, err, "nullSha1", "id", "warning")

	// NewTree format-first and nil entry checks.
	if _, err := NewTree(ctx, SHA1, []Entry{nil, sha256Entry}); !errors.Is(err, ErrFormatMismatch) {
		t.Fatalf("NewTree format-first = %v, want ErrFormatMismatch", err)
	}
	_, err = NewTree(ctx, SHA1, []Entry{nil})
	assertInvalidObject(t, err, "badTree", "entry", "error")

	// NewCommit format-first (precedes bad author/committer/header checks).
	badIdent := Identity{Name: "bad<name", Email: "a@b"}
	if _, err := NewCommit(ctx, FormatUnset, CommitSpec{}); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("NewCommit(FormatUnset) = %v, want ErrInvalidID", err)
	}
	if _, err := NewCommit(ctx, SHA1, CommitSpec{Tree: sha256Tree, Author: badIdent, Committer: badIdent}); !errors.Is(err, ErrFormatMismatch) {
		t.Fatalf("NewCommit tree format-first = %v, want ErrFormatMismatch", err)
	}
	if _, err := NewCommit(ctx, SHA1, CommitSpec{Tree: nil, Parents: []Commit{sha256Commit}, Author: badIdent, Committer: badIdent}); !errors.Is(err, ErrFormatMismatch) {
		t.Fatalf("NewCommit parent format-first = %v, want ErrFormatMismatch", err)
	}
	_, err = NewCommit(ctx, SHA1, CommitSpec{Tree: nil, Author: ident, Committer: ident})
	assertInvalidObject(t, err, "missingTree", "tree", "error")
	_, err = NewCommit(ctx, SHA1, CommitSpec{Tree: sha1Tree, Parents: []Commit{nil}, Author: ident, Committer: ident})
	assertInvalidObject(t, err, "badParentSha1", "parent", "error")
	_, err = NewCommit(ctx, SHA1, CommitSpec{Tree: sha1Tree, Parents: []Commit{sha1Commit, sha1Commit}, Author: ident, Committer: ident})
	assertInvalidObject(t, err, "duplicateParent", "parent", "library")
	_, err = NewCommit(ctx, SHA1, CommitSpec{Tree: sha1Tree, Author: ident, Committer: ident, Encoding: opt.Of("")})
	assertInvalidObject(t, err, "unencodableHeader", "encoding", "library")
	_, err = NewCommit(ctx, SHA1, CommitSpec{Tree: sha1Tree, Author: ident, Committer: ident, Encoding: opt.Of("utf\x008")})
	assertInvalidObject(t, err, "nulInHeader", "encoding", "fatal")
	// gpgsig and gpgsig-* headers are permitted as extra headers on commits; structural semantic headers remain reserved.
	if signedCommit, err := NewCommit(ctx, SHA1, CommitSpec{
		Tree:      sha1Tree,
		Author:    ident,
		Committer: ident,
		ExtraHeaders: []Header{
			{Name: "gpgsig", Value: "-----BEGIN SSH SIGNATURE-----\nsig\n-----END SSH SIGNATURE-----"},
			{Name: "gpgsig-sha256", Value: "-----BEGIN SSH SIGNATURE-----\nsig256\n-----END SSH SIGNATURE-----"},
		},
	}); err != nil {
		t.Fatalf("NewCommit with gpgsig headers failed: %v", err)
	} else if eh, err := signedCommit.ExtraHeaders(ctx); err != nil || len(eh) != 2 || eh[0].Name != "gpgsig" || eh[1].Name != "gpgsig-sha256" {
		t.Fatalf("signedCommit.ExtraHeaders = (%+v, %v)", eh, err)
	}
	for _, reserved := range []string{"tree", "parent", "author", "committer", "encoding"} {
		_, err = NewCommit(ctx, SHA1, CommitSpec{Tree: sha1Tree, Author: ident, Committer: ident, ExtraHeaders: []Header{{Name: reserved, Value: "x"}}})
		assertInvalidObject(t, err, "reservedHeader", reserved, "library")
	}
	_, err = NewCommit(ctx, SHA1, CommitSpec{Tree: sha1Tree, Author: ident, Committer: ident, ExtraHeaders: []Header{{Name: "bad name", Value: "x"}}})
	assertInvalidObject(t, err, "unencodableHeader", "bad name", "library")
	_, err = NewCommit(ctx, SHA1, CommitSpec{Tree: sha1Tree, Author: ident, Committer: ident, ExtraHeaders: []Header{{Name: "ok", Value: "a\x00b"}}})
	assertInvalidObject(t, err, "nulInHeader", "ok", "fatal")
	_, err = NewCommit(ctx, SHA1, CommitSpec{Tree: sha1Tree, Author: ident, Committer: ident, ExtraHeaders: []Header{{Name: "ok", Value: "trailing\n"}}})
	assertInvalidObject(t, err, "unencodableHeader", "ok", "library")

	// NewTag format-first and refusing field checks.
	if _, err := NewTag(ctx, FormatUnset, TagSpec{}); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("NewTag(FormatUnset) = %v, want ErrInvalidID", err)
	}
	if _, err := NewTag(ctx, SHA1, TagSpec{Target: sha256Blob, Name: ""}); !errors.Is(err, ErrFormatMismatch) {
		t.Fatalf("NewTag format-first = %v, want ErrFormatMismatch", err)
	}
	if _, err := NewTag(ctx, SHA1, TagSpec{Target: &blobObject{baseObj: &baseObj{id: nullSHA256, kind: KindBlob}}, Name: ""}); !errors.Is(err, ErrFormatMismatch) {
		t.Fatalf("NewTag null other-format = %v, want ErrFormatMismatch", err)
	}
	_, err = NewTag(ctx, SHA1, TagSpec{Target: nil, Name: "v1"})
	assertInvalidObject(t, err, "missingObject", "object", "error")
	_, err = NewTag(ctx, SHA1, TagSpec{Target: &blobObject{baseObj: &baseObj{id: nullSHA1, kind: KindBlob}}, Name: "v1"})
	assertInvalidObject(t, err, "badObjectSha1", "object", "error")
	_, err = NewTag(ctx, SHA1, TagSpec{Target: &blobObject{baseObj: &baseObj{id: sha1Blob.ID(), kind: KindInvalid}}, Name: "v1"})
	assertInvalidObject(t, err, "badType", "type", "error")
	_, err = NewTag(ctx, SHA1, TagSpec{Target: sha1Blob, Name: ""})
	assertInvalidObject(t, err, "missingTagEntry", "tag", "error")
	_, err = NewTag(ctx, SHA1, TagSpec{Target: sha1Blob, Name: "v1\x00"})
	assertInvalidObject(t, err, "nulInHeader", "tag", "fatal")
	_, err = NewTag(ctx, SHA1, TagSpec{Target: sha1Blob, Name: "v1\n"})
	assertInvalidObject(t, err, "badTagName", "tag", "info")
}

func TestResultScopedLazyDomainNavigation(t *testing.T) {
	ctx := context.Background()
	id1, _ := ParseID(SHA1, "1111111111111111111111111111111111111111")
	id2, _ := ParseID(SHA1, "2222222222222222222222222222222222222222")
	id3, _ := ParseID(SHA1, "3333333333333333333333333333333333333333")
	raw1 := id1.RawBytes()
	raw2 := id2.RawBytes()

	// 1. Lazy Tree: contains one entry with unrecognized mode "100600" ("bad")
	// and one valid entry "good" ("100644"), plus duplicate entries "dup" where
	// one has mode "100600".
	var treeBytes []byte
	treeBytes = append(treeBytes, "100600 bad\x00"...)
	treeBytes = append(treeBytes, raw1...)
	treeBytes = append(treeBytes, "100644 good\x00"...)
	treeBytes = append(treeBytes, raw2...)
	treeBytes = append(treeBytes, "100644 dup\x00"...)
	treeBytes = append(treeBytes, raw1...)
	treeBytes = append(treeBytes, "100600 dup\x00"...)
	treeBytes = append(treeBytes, raw2...)

	lazyTreeObj, err := NewLazyObject(id3, KindTree, NewBytesContent(treeBytes), nil)
	if err != nil {
		t.Fatal(err)
	}
	lazyTree := lazyTreeObj.(Tree)

	// Entry("good") succeeds even though "bad" has unrecognized mode 100600 (REQ-object-view-readable).
	goodEntry, err := lazyTree.Entry(ctx, "good")
	if err != nil || goodEntry.Mode() != ModeRegular || goodEntry.TargetID() != id2 {
		t.Fatalf("lazyTree.Entry(good) = (%+v, %v)", goodEntry, err)
	}
	// Entry("dup") fails with ErrDuplicateField even though one occurrence has mode 100600 (REQ-object-view-tree-lookup).
	if _, err := lazyTree.Entry(ctx, "dup"); !errors.Is(err, ErrDuplicateField) {
		t.Fatalf("lazyTree.Entry(dup) = %v, want ErrDuplicateField", err)
	}
	// Entry("bad") fails with ErrMalformedObject when interpreting its mode.
	if _, err := lazyTree.Entry(ctx, "bad"); !errors.Is(err, ErrMalformedObject) {
		t.Fatalf("lazyTree.Entry(bad) = %v, want ErrMalformedObject", err)
	}
	// Entries(ctx) fails with ErrMalformedObject because "bad" has mode 100600.
	if _, err := lazyTree.Entries(ctx); !errors.Is(err, ErrMalformedObject) {
		t.Fatalf("lazyTree.Entries() = %v, want ErrMalformedObject", err)
	}

	// Lazy Tree with valid modes but duplicate entry names: calling Entries(ctx)
	// first must not prevent a subsequent Entry(ctx, "dup") from failing with
	// ErrDuplicateField, nor flip HasBoundLinks() on a readerless lazy tree.
	var validDupTreeBytes []byte
	validDupTreeBytes = append(validDupTreeBytes, "100644 dup\x00"...)
	validDupTreeBytes = append(validDupTreeBytes, raw1...)
	validDupTreeBytes = append(validDupTreeBytes, "100644 dup\x00"...)
	validDupTreeBytes = append(validDupTreeBytes, raw2...)
	dupLazyTreeObj, err := NewLazyObject(id3, KindTree, NewBytesContent(validDupTreeBytes), nil)
	if err != nil {
		t.Fatal(err)
	}
	dupLazyTree := dupLazyTreeObj.(Tree)
	if HasBoundLinks(dupLazyTree) {
		t.Fatal("readerless lazy tree should start with HasBoundLinks() == false")
	}
	if gotEntries, err := dupLazyTree.Entries(ctx); err != nil || len(gotEntries) != 2 {
		t.Fatalf("dupLazyTree.Entries() = (%+v, %v), want 2 entries", gotEntries, err)
	}
	if HasBoundLinks(dupLazyTree) {
		t.Fatal("calling Entries() on readerless lazy tree flipped HasBoundLinks() to true")
	}
	if !HasInMemoryPayload(dupLazyTree) || HasBoundLinks(nil) || HasInMemoryPayload(nil) {
		t.Fatal("unexpected HasBoundLinks / HasInMemoryPayload on nil or lazy content tree")
	}
	if _, err := dupLazyTree.Entry(ctx, "dup"); !errors.Is(err, ErrDuplicateField) {
		t.Fatalf("dupLazyTree.Entry(dup) after Entries() = %v, want ErrDuplicateField", err)
	}

	// 2. Lazy Commit with malformed committer, duplicate author, valid tree & parents,
	// and message after a header line missing a space.
	commitBytes := []byte(
		"tree " + id1.String() + "\n" +
			"parent " + id2.String() + "\n" +
			"author Ada <ada@example.com> 100 +0000\n" +
			"author Ada <ada@example.com> 100 +0000\n" +
			"committer MALFORMED_IDENTITY\n" +
			"encoding UTF-8\n\n" +
			"commit body\n")
	lazyCommitObj, err := NewLazyObject(id3, KindCommit, NewBytesContent(commitBytes), nil)
	if err != nil {
		t.Fatal(err)
	}
	lazyCommit := lazyCommitObj.(Commit)

	// Tree, Parents, Encoding, ExtraHeaders, and Message all succeed despite duplicate author & malformed committer!
	if tr, err := lazyCommit.Tree(ctx); err != nil || tr.ID() != id1 {
		t.Fatalf("lazyCommit.Tree = (%+v, %v)", tr, err)
	}
	if ps, err := lazyCommit.Parents(ctx); err != nil || len(ps) != 1 || ps[0].ID() != id2 {
		t.Fatalf("lazyCommit.Parents = (%+v, %v)", ps, err)
	}
	if enc, ok, err := lazyCommit.Encoding(ctx); err != nil || !ok || enc != "UTF-8" {
		t.Fatalf("lazyCommit.Encoding = (%q, %v, %v)", enc, ok, err)
	}
	if _, err := lazyCommit.Author(ctx); !errors.Is(err, ErrDuplicateField) {
		t.Fatalf("lazyCommit.Author = %v, want ErrDuplicateField", err)
	}
	if _, err := lazyCommit.Committer(ctx); !errors.Is(err, ErrMalformedObject) {
		t.Fatalf("lazyCommit.Committer = %v, want ErrMalformedObject", err)
	}

	// Commit with malformed header line before "\n\n" still yields Message (REQ-object-view-readable).
	oddHdrCommitObj, _ := NewLazyObject(id3, KindCommit, NewStringContent("header-without-space\n\nmsg body"), nil)
	oddHdrCommit := oddHdrCommitObj.(Commit)
	msg, err := oddHdrCommit.Message(ctx)
	if err != nil {
		t.Fatalf("oddHdrCommit.Message = %v, want nil", err)
	}
	rc, _ := msg.Open(ctx)
	b, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(b) != "msg body" {
		t.Fatalf("oddHdrCommit.Message bytes = %q, want \"msg body\"", b)
	}

	// Commit without message separator returns ErrMissingField on Message(ctx).
	noMsgCommitObj, _ := NewLazyObject(id3, KindCommit, NewStringContent("tree "+id1.String()+"\n"), nil)
	if _, err := noMsgCommitObj.(Commit).Message(ctx); !errors.Is(err, ErrMissingField) {
		t.Fatalf("noMsgCommit.Message = %v, want ErrMissingField", err)
	}

	// 3. Lazy Tag: Target, Name, Tagger, Message scoped independently.
	tagBytes := []byte(
		"object " + id1.String() + "\n" +
			"type commit\n" +
			"tag v1.0\n" +
			"tagger MALFORMED\n\n" +
			"tag body\n")
	lazyTagObj, _ := NewLazyObject(id3, KindTag, NewBytesContent(tagBytes), nil)
	lazyTag := lazyTagObj.(Tag)
	if tgt, err := lazyTag.Target(ctx); err != nil || tgt.ID() != id1 || tgt.Kind() != KindCommit {
		t.Fatalf("lazyTag.Target = (%+v, %v)", tgt, err)
	}
	if name, err := lazyTag.Name(ctx); err != nil || name != "v1.0" {
		t.Fatalf("lazyTag.Name = (%q, %v)", name, err)
	}
	if _, _, err := lazyTag.Tagger(ctx); !errors.Is(err, ErrMalformedObject) {
		t.Fatalf("lazyTag.Tagger = %v, want ErrMalformedObject", err)
	}

	// 4. Single-open Content on lazy Commit caches payload/headers across CommitSpecOf getters.
	validCommitBytes := []byte(
		"tree " + id1.String() + "\n" +
			"parent " + id2.String() + "\n" +
			"author Ada <ada@example.com> 100 +0000\n" +
			"committer Ada <ada@example.com> 100 +0000\n" +
			"encoding UTF-8\n\n" +
			"single-open body\n")
	singleOpenStub := &stubContent{size: uint64(len(validCommitBytes)), data: validCommitBytes}
	singleOpenCommitObj, err := NewLazyObject(id3, KindCommit, singleOpenStub, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CommitSpecOf(ctx, singleOpenCommitObj.(Commit)); err != nil {
		t.Fatalf("CommitSpecOf(singleOpenCommit) = %v, want nil", err)
	}
	if singleOpenStub.openCalls != 1 {
		t.Fatalf("singleOpenCommit openCalls = %d, want 1", singleOpenStub.openCalls)
	}
}

func TestSourceAndConstructorsAdditionalEdgeCases(t *testing.T) {
	ctx := context.Background()
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	id1, _ := ParseID(SHA1, "1111111111111111111111111111111111111111")
	id2, _ := ParseID(SHA1, "2222222222222222222222222222222222222222")
	sha256ID, _ := ParseID(SHA256, "473a0f4c3be8a93681a267e3b1e9a7dcda1185436fe141f7749120a303721813")
	nullSHA1, _ := SHA1.NullID()

	// AttachSourceErrorID on nil, unset ID, and source error types (both unset and pre-set).
	if AttachSourceErrorID(id1, nil) != nil {
		t.Fatal("AttachSourceErrorID(nil) != nil")
	}
	plainErr := errors.New("plain")
	if AttachSourceErrorID(ID{}, &MissingObjectError{}) == nil || AttachSourceErrorID(id1, plainErr) != plainErr {
		t.Fatal("unexpected AttachSourceErrorID behavior on unset ID or plain error")
	}
	nf := &MissingObjectError{}
	ce := &CorruptError{}
	sf := &StorageFailureError{}
	st := &StaleError{}
	sr := &SizeOutOfRangeError{}
	ut := &UnexpectedObjectTypeError{}
	attachedErrs := make([]error, 0, 6)
	for _, e := range []error{nf, ce, sf, st, sr, ut} {
		att := AttachSourceErrorID(id1, e)
		// Calling again with id2 must preserve id1 (already set).
		att = AttachSourceErrorID(id2, att)
		attachedErrs = append(attachedErrs, att)
	}
	if nf.ID.IsSet() || ce.ID.IsSet() || sf.ID.IsSet() || st.ID.IsSet() ||
		sr.ID.IsSet() || ut.ID.IsSet() {
		t.Fatalf("AttachSourceErrorID mutated original errors in place")
	}
	if attachedErrs[0].(*MissingObjectError).ID != id1 ||
		attachedErrs[1].(*CorruptError).ID != id1 ||
		attachedErrs[2].(*StorageFailureError).ID != id1 ||
		attachedErrs[3].(*StaleError).ID != id1 ||
		attachedErrs[4].(*SizeOutOfRangeError).ID != id1 ||
		attachedErrs[5].(*UnexpectedObjectTypeError).ID != id1 {
		t.Fatalf("AttachSourceErrorID failed to attach/preserve IDs")
	}
	if AttachSourceErrorID(id1, context.Canceled) != context.Canceled {
		t.Fatal("AttachSourceErrorID should pass context.Canceled through unchanged")
	}

	// ReadAll panics, cancellation, and Size/Open/Read error propagation.
	assertPanics(t, func() { _, _ = ReadAll(ctx, nil) })
	blob, _ := NewBlob(ctx, SHA1, NewStringContent("abc"))
	if _, err := ReadAll(cctx, blob); !errors.Is(err, context.Canceled) {
		t.Fatalf("ReadAll(cancelled) = %v, want context.Canceled", err)
	}
	staleObj, _ := NewLazyObject(id1, KindBlob, &errContent{sizeErr: &StaleError{}}, nil)
	if _, err := ReadAll(ctx, staleObj); !errors.Is(err, ErrStale) {
		t.Fatalf("ReadAll(stale size) = %v, want ErrStale", err)
	}
	staleOpenObj, _ := NewLazyObject(id1, KindBlob, &errContent{openErr: &StaleError{}}, nil)
	if _, err := ReadAll(ctx, staleOpenObj); !errors.Is(err, ErrStale) {
		t.Fatalf("ReadAll(stale open) = %v, want ErrStale", err)
	}

	store := newMapReader(SHA1)
	store.put(blob)
	treeEntry, _ := NewEntry("a", ModeRegular, blob)
	tree, _ := NewTree(ctx, SHA1, []Entry{treeEntry})
	store.put(tree)
	ident := Identity{Name: "A", Email: "a@b"}
	commit, _ := NewCommit(ctx, SHA1, CommitSpec{Tree: tree, Author: ident, Committer: ident})
	store.put(commit)
	tag, _ := NewTag(ctx, SHA1, TagSpec{Target: commit, Name: "v1"})
	store.put(tag)
	plainObj := &plainObjectStub{id: blob.ID(), kind: KindBlob, Content: blob}
	_ = plainObj

	// NewEntry & NewTree additional error cases.
	badFmtObj := &plainObjectStub{id: id1, formatOverride: Format(99), kind: KindBlob, Content: blob}
	if _, err := NewEntry("a", ModeRegular, badFmtObj); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("NewEntry(bad format) = %v, want ErrInvalidID", err)
	}
	mismatchObj := &plainObjectStub{id: sha256ID, formatOverride: SHA1, kind: KindBlob, Content: blob}
	if _, err := NewEntry("a", ModeRegular, mismatchObj); !errors.Is(err, ErrFormatMismatch) {
		t.Fatalf("NewEntry(mismatch target) = %v, want ErrFormatMismatch", err)
	}
	if _, err := NewTree(ctx, FormatUnset, nil); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("NewTree(FormatUnset) = %v, want ErrInvalidID", err)
	}
	// Custom Entry with mismatched target ID vs bound Object, or gitlink with bound Object.
	gitlinkWithObj := customEntry{format: SHA1, name: "sub", mode: ModeGitlink, targetID: id1, target: blob}
	_, err := NewTree(ctx, SHA1, []Entry{gitlinkWithObj})
	assertInvalidObject(t, err, "badFilemode", "mode", "info")
	mismatchTargetEntry := customEntry{format: SHA1, name: "a", mode: ModeRegular, targetID: id2, target: blob}
	_, err = NewTree(ctx, SHA1, []Entry{mismatchTargetEntry})
	assertInvalidObject(t, err, "badTree", "a", "error")
	entryFmtMismatch := customEntry{format: SHA256, name: "a", mode: ModeRegular, targetID: id1, target: blob}
	if _, err := NewTree(ctx, SHA1, []Entry{entryFmtMismatch}); !errors.Is(err, ErrFormatMismatch) {
		t.Fatalf("NewTree(entryFmtMismatch) = %v, want ErrFormatMismatch", err)
	}
	entryTargetFmtMismatch := customEntry{format: SHA1, name: "a", mode: ModeRegular, targetID: sha256ID, target: blob}
	if _, err := NewTree(ctx, SHA1, []Entry{entryTargetFmtMismatch}); !errors.Is(err, ErrFormatMismatch) {
		t.Fatalf("NewTree(entryTargetFmtMismatch) = %v, want ErrFormatMismatch", err)
	}
	entryObjFmtMismatch := customEntry{format: SHA1, name: "a", mode: ModeRegular, targetID: id1, target: mismatchObj}
	if _, err := NewTree(ctx, SHA1, []Entry{entryObjFmtMismatch}); !errors.Is(err, ErrFormatMismatch) {
		t.Fatalf("NewTree(entryObjFmtMismatch) = %v, want ErrFormatMismatch", err)
	}
	entryObjOverrideFmtMismatch := customEntry{format: SHA1, name: "a", mode: ModeRegular, targetID: id1, target: &plainObjectStub{id: id1, formatOverride: SHA256, kind: KindBlob, Content: blob}}
	if _, err := NewTree(ctx, SHA1, []Entry{entryObjOverrideFmtMismatch}); !errors.Is(err, ErrFormatMismatch) {
		t.Fatalf("NewTree(entryObjOverrideFmtMismatch) = %v, want ErrFormatMismatch", err)
	}

	// NewLazyObject validation and resolution error cases.
	if _, err := NewLazyObject(ID{}, KindBlob, blob, nil); !errors.Is(err, ErrInvalidLookupArgument) {
		t.Fatalf("NewLazyObject(unset) = %v", err)
	}
	if _, err := NewLazyObject(nullSHA1, KindBlob, blob, nil); !errors.Is(err, ErrInvalidLookupArgument) {
		t.Fatalf("NewLazyObject(null) = %v", err)
	}
	if _, err := NewLazyObject(id1, KindInvalid, blob, nil); !errors.Is(err, ErrInvalidKind) {
		t.Fatalf("NewLazyObject(KindInvalid) = %v", err)
	}
	assertPanics(t, func() { _, _ = NewLazyObject(id1, KindBlob, nil, nil) })
	if _, err := NewLazyObject(sha256ID, KindBlob, nil, store); !errors.Is(err, ErrFormatMismatch) {
		t.Fatalf("NewLazyObject(reader format mismatch) = %v", err)
	}

	// Lazy object backed by Reader: resolveObject success, caching, type mismatch, ID mismatch, missing reader.
	store.reads = make(map[ID]int)
	lazyReaderBlob, _ := NewLazyObject(blob.ID(), KindBlob, nil, store)
	if sz, err := lazyReaderBlob.Size(ctx); err != nil || sz != 3 {
		t.Fatalf("lazyReaderBlob.Size = (%d, %v)", sz, err)
	}
	// Second call hits cached b.resolved without calling store.Object a second time.
	if whole, err := ReadAll(ctx, lazyReaderBlob); err != nil || string(whole) != "abc" {
		t.Fatalf("ReadAll(lazyReaderBlob) = (%q, %v)", whole, err)
	}
	if store.reads[blob.ID()] != 1 {
		t.Fatalf("store.reads[blob.ID()] = %d, want 1 (cached resolution)", store.reads[blob.ID()])
	}
	lazyWrongKind, _ := NewLazyObject(blob.ID(), KindTree, nil, store)
	if _, err := lazyWrongKind.Size(ctx); !errors.Is(err, ErrUnexpectedObjectType) {
		t.Fatalf("lazyWrongKind.Size = %v, want ErrUnexpectedObjectType", err)
	}
	store.objects[id2] = blob // stored under id2, but blob.ID() != id2
	lazyIDMismatch, _ := NewLazyObject(id2, KindBlob, nil, store)
	if _, err := lazyIDMismatch.Open(ctx); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("lazyIDMismatch.Open = %v, want ErrCorrupt", err)
	}
	delete(store.objects, id2)

	// Lazy tree with empty entry name in raw wire bytes.
	emptyNameTreeBytes := append([]byte("100644 \x00"), id1.RawBytes()...)
	lazyEmptyNameTree, _ := NewLazyObject(id1, KindTree, NewBytesContent(emptyNameTreeBytes), nil)
	_, err = lazyEmptyNameTree.(Tree).Entry(ctx, "")
	assertMalformedObject(t, err, "name", 0)
	badModeTreeBytes := append([]byte("100600 bad\x00"), id1.RawBytes()...)
	lazyBadModeTree, _ := NewLazyObject(id1, KindTree, NewBytesContent(badModeTreeBytes), nil)
	_, err = lazyBadModeTree.(Tree).Entry(ctx, "bad")
	assertMalformedObject(t, err, "mode", 0)

	validRawTree, _ := encodeTree(SHA1, []rawTreeEntry{
		{Mode: ModeRegular, Name: "f", ID: blob.ID()},
		{Mode: ModeDir, Name: "d", ID: tree.ID()},
		{Mode: ModeGitlink, Name: "g", ID: id1},
	})
	lazyValidTree, _ := NewLazyObject(id1, KindTree, NewBytesContent(validRawTree), store)
	entries, err := lazyValidTree.(Tree).Entries(ctx)
	if err != nil || len(entries) != 3 {
		t.Fatalf("lazyValidTree.Entries = (%+v, %v)", entries, err)
	}
	if entries[0].Format() != SHA1 || entries[0].Mode() != ModeDir ||
		entries[1].Mode() != ModeRegular || entries[2].Mode() != ModeGitlink {
		t.Fatalf("unexpected lazyValidTree entries: %+v", entries)
	}
	// Verify child Object() on dir entry resolves as a Tree through bound store.
	dirObj, ok := entries[0].Object()
	if !ok || dirObj.Kind() != KindTree {
		t.Fatalf("dir entry Object() = (%+v, %v), want KindTree", dirObj, ok)
	}
	if _, ok := entries[2].Object(); ok {
		t.Fatal("gitlink entry Object() should return ok=false")
	}
	// Second Entries(ctx) call uses cached t.entries.
	if entries2, err := lazyValidTree.(Tree).Entries(ctx); err != nil || len(entries2) != 3 {
		t.Fatalf("lazyValidTree.Entries(cached) = (%+v, %v)", entries2, err)
	}
	// Verify in-memory capabilities on NewTree / NewCommit / NewTag work without any Reader bound,
	// and framedContent headers/message do not re-open the body stream after ComputeID.
	inMemEntries, err := tree.Entries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if childBlobObj, ok := inMemEntries[0].Object(); !ok {
		t.Fatal("expected bound blob on NewTree.Entries")
	} else if sz, err := childBlobObj.Size(ctx); err != nil || sz != 3 {
		t.Fatalf("childBlobObj.Size = (%d, %v)", sz, err)
	}
	if singleEntry, err := tree.Entry(ctx, "a"); err != nil {
		t.Fatal(err)
	} else if childBlobObj, ok := singleEntry.Object(); !ok {
		t.Fatal("expected bound blob on NewTree.Entry")
	} else if sz, err := childBlobObj.Size(ctx); err != nil || sz != 3 {
		t.Fatalf("singleEntry childBlobObj.Size = (%d, %v)", sz, err)
	}
	childCommitWithParent, err := NewCommit(ctx, SHA1, CommitSpec{
		Tree:      tree,
		Parents:   []Commit{commit},
		Author:    ident,
		Committer: ident,
	})
	if err != nil {
		t.Fatal(err)
	}
	if inMemTree, err := childCommitWithParent.Tree(ctx); err != nil {
		t.Fatal(err)
	} else if _, err := inMemTree.Entries(ctx); err != nil {
		t.Fatalf("inMemTree.Entries without reader = %v", err)
	}
	if inMemParents, err := childCommitWithParent.Parents(ctx); err != nil || len(inMemParents) != 1 {
		t.Fatalf("childCommitWithParent.Parents = (%+v, %v)", inMemParents, err)
	} else if _, err := inMemParents[0].Author(ctx); err != nil {
		t.Fatalf("inMemParents[0].Author without reader = %v", err)
	}
	if inMemTarget, err := tag.Target(ctx); err != nil {
		t.Fatal(err)
	} else if _, err := inMemTarget.(Commit).Author(ctx); err != nil {
		t.Fatalf("inMemTarget.Author without reader = %v", err)
	}

	// Single-open body Content proves NewCommit/NewTag header & Message accessors do not re-open body stream.
	onceBody := &singleOpenContent{data: "streamed body\n"}
	streamedCommit, err := NewCommit(ctx, SHA1, CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   onceBody,
	})
	if err != nil {
		t.Fatalf("NewCommit(onceBody) = %v", err)
	}
	if _, err := streamedCommit.Author(ctx); err != nil {
		t.Fatalf("streamedCommit.Author (must not re-open body) = %v", err)
	}
	if msgC, err := streamedCommit.Message(ctx); err != nil || msgC != onceBody {
		t.Fatalf("streamedCommit.Message = (%+v, %v), want onceBody", msgC, err)
	}
	// Reading full framed commit payload reads headerPrefix in 1-byte chunks then body, and panics if read after Close.
	framedCommit, _ := NewCommit(ctx, SHA1, CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   NewStringContent("body"),
	})
	fsz, err := framedCommit.Size(ctx)
	if err != nil {
		t.Fatalf("framedCommit.Size = (%d, %v)", fsz, err)
	}
	frc, err := framedCommit.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var tiny [1]byte
	var assembled []byte
	for {
		n, rErr := frc.Read(tiny[:])
		assembled = append(assembled, tiny[:n]...)
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			t.Fatalf("frc.Read error: %v", rErr)
		}
	}
	if fsz != uint64(len(assembled)) || !strings.HasSuffix(string(assembled), "\n\nbody") {
		t.Fatalf("assembled framedCommit len=%d (fsz=%d) = %q", len(assembled), fsz, assembled)
	}
	if err := frc.Close(); err != nil {
		t.Fatalf("frc.Close = %v", err)
	}
	if _, err := frc.Read(tiny[:]); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("frc.Read after Close = %v, want fs.ErrClosed", err)
	}
	// Closing before header is consumed also returns fs.ErrClosed on subsequent Read.
	frc2, err := framedCommit.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := frc2.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := frc2.Read(tiny[:]); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("frc2.Read after Close = %v, want fs.ErrClosed", err)
	}

	lazyTreePayload, _ := ReadAll(ctx, tree)

	// ReadAll checks cancellation and propagates Read errors with ID attached.
	if _, err := ReadAll(cctx, blob); !errors.Is(err, context.Canceled) {
		t.Fatalf("ReadAll(cctx) = %v, want context.Canceled", err)
	}
	staleReadObj, _ := NewLazyObject(id1, KindBlob, &errContent{readErr: &StaleError{}}, nil)
	if _, err := ReadAll(ctx, staleReadObj); !errors.Is(err, ErrStale) {
		t.Fatalf("ReadAll(stale read) = %v, want ErrStale", err)
	}
	var vbuf [16]byte

	// NewEntry(""), NewBlob(cctx), NewTree/NewCommit/NewTag additional error and cancellation branches.
	_, err = NewEntry("", ModeRegular, blob)
	assertInvalidObject(t, err, "emptyName", "name", "warning")
	if _, err := NewBlob(cctx, SHA1, blob); !errors.Is(err, context.Canceled) {
		t.Fatalf("NewBlob(cctx) = %v, want context.Canceled", err)
	}
	sha256Blob, _ := NewBlob(ctx, SHA256, NewStringContent("abc"))
	sha256Entry, _ := NewEntry("a", ModeRegular, sha256Blob)
	if _, err := NewTree(ctx, FormatUnset, []Entry{sha256Entry}); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("NewTree(FormatUnset, sha256Entry) = %v, want ErrInvalidID", err)
	}
	if _, err := NewTree(ctx, SHA1, []Entry{nil, entryObjFmtMismatch}); !errors.Is(err, ErrFormatMismatch) {
		t.Fatalf("NewTree([nil, entryObjFmtMismatch]) = %v, want ErrFormatMismatch", err)
	}
	if _, err := NewTree(ctx, SHA1, []Entry{nil, entryObjOverrideFmtMismatch}); !errors.Is(err, ErrFormatMismatch) {
		t.Fatalf("NewTree([nil, entryObjOverrideFmtMismatch]) = %v, want ErrFormatMismatch", err)
	}
	badNameGitlink := customEntry{format: SHA1, name: "", mode: ModeGitlink, targetID: id1}
	_, err = NewTree(ctx, SHA1, []Entry{badNameGitlink, nil})
	assertInvalidObject(t, err, "emptyName", "name", "warning")
	badNameRegEntry := customEntry{format: SHA1, name: "", mode: ModeRegular, targetID: blob.ID(), target: blob}
	_, err = NewTree(ctx, SHA1, []Entry{badNameRegEntry, nil})
	assertInvalidObject(t, err, "emptyName", "name", "warning")
	_, err = NewTree(ctx, SHA1, []Entry{treeEntry, treeEntry})
	assertInvalidObject(t, err, "duplicateEntries", "a", "error")
	if _, err := NewTree(cctx, SHA1, []Entry{treeEntry}); !errors.Is(err, context.Canceled) {
		t.Fatalf("NewTree(cctx) = %v, want context.Canceled", err)
	}
	if _, err := NewCommit(cctx, SHA1, CommitSpec{Tree: tree, Author: ident, Committer: ident}); !errors.Is(err, context.Canceled) {
		t.Fatalf("NewCommit(cctx) = %v, want context.Canceled", err)
	}
	// Commit with nil Message has empty message Content.
	if nilMsgContent, err := commit.Message(ctx); err != nil {
		t.Fatal(err)
	} else if nilMsgSz, err := nilMsgContent.Size(ctx); err != nil || nilMsgSz != 0 {
		t.Fatalf("commit(nil Message).Message.Size = (%d, %v), want (0, nil)", nilMsgSz, err)
	}
	if _, err := NewTag(cctx, SHA1, TagSpec{Target: commit, Name: "v1"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("NewTag(cctx) = %v, want context.Canceled", err)
	}
	if signedTag, err := NewTag(ctx, SHA1, TagSpec{
		Target: commit,
		Name:   "v1",
		ExtraHeaders: []Header{
			{Name: "gpgsig-sha256", Value: "-----BEGIN SSH SIGNATURE-----\nv\n-----END SSH SIGNATURE-----"},
		},
	}); err != nil {
		t.Fatalf("NewTag with gpgsig-sha256 failed: %v", err)
	} else if teh, err := signedTag.ExtraHeaders(ctx); err != nil || len(teh) != 1 || teh[0].Name != "gpgsig-sha256" {
		t.Fatalf("signedTag.ExtraHeaders = (%+v, %v)", teh, err)
	}
	for _, reserved := range []string{"object", "type", "tag", "tagger"} {
		_, err = NewTag(ctx, SHA1, TagSpec{Target: commit, Name: "v1", ExtraHeaders: []Header{{Name: reserved, Value: "v"}}})
		assertInvalidObject(t, err, "reservedHeader", reserved, "library")
	}

	// BindReader on plain Object returns it unchanged; BindReader on Tree propagates reader to unbound lazy child entry.
	if BindReader(plainObj, store) != plainObj {
		t.Fatal("BindReader(plainObj) should return plainObj unchanged")
	}
	if HasBoundLinks(plainObj) || !HasInMemoryPayload(plainObj) {
		t.Fatal("plainObj blob should report !HasBoundLinks and HasInMemoryPayload")
	}
	plainCommitStub := &plainObjectStub{id: commit.ID(), kind: KindCommit, Content: commit}
	if !HasBoundLinks(plainCommitStub) {
		t.Fatal("external non-blob Object should report HasBoundLinks == true")
	}
	signedFromBase, err := WithSignedContent(commit, id2, NewStringContent("signed commit"))
	if err != nil || signedFromBase.ID() != id2 || !HasBoundLinks(signedFromBase) {
		t.Fatalf("WithSignedContent(commit) = (%+v, %v)", signedFromBase, err)
	}
	signedFromExternal, err := WithSignedContent(plainCommitStub, id2, NewStringContent("signed external commit"))
	if err != nil || signedFromExternal.ID() != id2 {
		t.Fatalf("WithSignedContent(external) = (%+v, %v)", signedFromExternal, err)
	}
	if _, err := WithSignedContent(commit, ID{}, NewStringContent("x")); !errors.Is(err, ErrInvalidLookupArgument) {
		t.Fatalf("WithSignedContent(unset id) = %v, want ErrInvalidLookupArgument", err)
	}
	if _, err := WithSignedContent(commit, sha256ID, NewStringContent("x")); !errors.Is(err, ErrFormatMismatch) {
		t.Fatalf("WithSignedContent(format mismatch) = %v, want ErrFormatMismatch", err)
	}
	assertPanics(t, func() { _, _ = WithSignedContent(nil, id2, NewStringContent("x")) })
	assertPanics(t, func() { _, _ = WithSignedContent(commit, id2, nil) })
	// In-memory NewCommit referencing reader-backed lazy Tree/Parent must preserve their bound Reader when parent's reader is nil.
	lazyReaderTree, _ := NewLazyObject(tree.ID(), KindTree, nil, store)
	lazyReaderCommit, _ := NewLazyObject(commit.ID(), KindCommit, nil, store)
	inMemOverLazy, err := NewCommit(ctx, SHA1, CommitSpec{
		Tree:      lazyReaderTree.(Tree),
		Parents:   []Commit{lazyReaderCommit.(Commit)},
		Author:    ident,
		Committer: ident,
	})
	if err != nil {
		t.Fatal(err)
	}
	if tr, err := inMemOverLazy.Tree(ctx); err != nil {
		t.Fatal(err)
	} else if _, err := tr.Entries(ctx); err != nil {
		t.Fatalf("inMemOverLazy.Tree().Entries() lost child reader: %v", err)
	}
	if ps, err := inMemOverLazy.Parents(ctx); err != nil || len(ps) != 1 {
		t.Fatalf("inMemOverLazy.Parents() = (%+v, %v)", ps, err)
	} else if _, err := ps[0].Author(ctx); err != nil {
		t.Fatalf("inMemOverLazy.Parents()[0].Author() lost child reader: %v", err)
	}
	unboundChildTree, _ := NewLazyObject(tree.ID(), KindTree, NewBytesContent(lazyTreePayload), nil)
	// Without a bound reader, resolving child blob on unboundChildTree fails with ErrNotFound.
	if uEntries, err := unboundChildTree.(Tree).Entries(ctx); err != nil || len(uEntries) != 1 {
		t.Fatalf("unboundChildTree.Entries = (%+v, %v)", uEntries, err)
	} else if uLeaf, ok := uEntries[0].Object(); !ok {
		t.Fatal("expected uLeaf")
	} else if _, err := uLeaf.Size(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("uLeaf.Size without reader = %v, want ErrNotFound", err)
	}
	unboundEntry, _ := NewEntry("u", ModeDir, unboundChildTree)
	treeWithUnbound, _ := NewTree(ctx, SHA1, []Entry{unboundEntry})
	boundTreeWithChild := BindReader(treeWithUnbound, store).(Tree)
	bEntries, err := boundTreeWithChild.Entries(ctx)
	if err != nil || len(bEntries) != 1 {
		t.Fatalf("boundTreeWithChild.Entries = (%+v, %v)", bEntries, err)
	}
	if childObj, ok := bEntries[0].Object(); !ok {
		t.Fatal("expected childObj")
	} else if cEntries, err := childObj.(Tree).Entries(ctx); err != nil || len(cEntries) != 1 {
		t.Fatalf("bound childObj.Entries = (%+v, %v)", cEntries, err)
	} else if leafObj, ok := cEntries[0].Object(); !ok {
		t.Fatal("expected bound reader on child tree's entry")
	} else if sz, err := leafObj.Size(ctx); err != nil || sz != 3 {
		t.Fatalf("leafObj.Size = (%d, %v), want (3, nil)", sz, err)
	}
	if bSingle, err := boundTreeWithChild.Entry(ctx, "u"); err != nil {
		t.Fatal(err)
	} else if childObj, ok := bSingle.Object(); !ok {
		t.Fatal("expected single childObj")
	} else if cEntries, err := childObj.(Tree).Entries(ctx); err != nil || len(cEntries) != 1 {
		t.Fatalf("bound single childObj.Entries = (%+v, %v)", cEntries, err)
	} else if leafObj, ok := cEntries[0].Object(); !ok {
		t.Fatal("expected bound reader on single child tree's entry")
	} else if sz, err := leafObj.Size(ctx); err != nil || sz != 3 {
		t.Fatalf("single leafObj.Size = (%d, %v), want (3, nil)", sz, err)
	}

	// Cancellation propagation on capabilities and framedContent.
	for _, tc := range []struct {
		name string
		call func() error
	}{
		{"lazyReaderBlob.Size", func() error { _, err := lazyReaderBlob.Size(cctx); return err }},
		{"tree.Entries", func() error { _, err := tree.Entries(cctx); return err }},
		{"tree.Entry", func() error { _, err := tree.Entry(cctx, "a"); return err }},
		{"commit.Tree", func() error { _, err := commit.Tree(cctx); return err }},
		{"commit.Parents", func() error { _, err := commit.Parents(cctx); return err }},
		{"commit.Author", func() error { _, err := commit.Author(cctx); return err }},
		{"commit.Message", func() error { _, err := commit.Message(cctx); return err }},
		{"tag.Target", func() error { _, err := tag.Target(cctx); return err }},
		{"framedReadCloser.Read", func() error {
			rc, err := framedCommit.Open(ctx)
			if err != nil {
				return err
			}
			rc.(*framedReadCloser).ctx = cctx
			n, err := rc.Read(vbuf[:])
			if n != 0 {
				t.Fatalf("cancelled framedReadCloser.Read n = %d, want 0", n)
			}
			return err
		}},
	} {
		if err := tc.call(); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled call(%q) = %v, want context.Canceled", tc.name, err)
		}
	}

	// Lazy object error propagation across Size, Open, Entries, Entry, Tree, Parents, Author, Committer, Encoding, ExtraHeaders, Message, Target, Name, Tagger.
	id3, _ := ParseID(SHA1, "3333333333333333333333333333333333333333")
	for _, k := range []Kind{KindBlob, KindTree, KindCommit, KindTag} {
		missingLazy, _ := NewLazyObject(id3, k, nil, store)
		if sz, err := missingLazy.Size(ctx); !errors.Is(err, ErrNotFound) || sz != 0 {
			t.Fatalf("missingLazy(%v).Size = (%d, %v)", k, sz, err)
		}
		if _, err := missingLazy.Open(ctx); !errors.Is(err, ErrNotFound) {
			t.Fatalf("missingLazy(%v).Open = %v", k, err)
		}
		openErrLazy, _ := NewLazyObject(id1, k, &errContent{openErr: &StorageFailureError{}}, nil)
		readErrLazy, _ := NewLazyObject(id1, k, &errContent{readErr: &StorageFailureError{}}, nil)
		closeErrLazy, _ := NewLazyObject(id1, k, &errContent{closeErr: &StorageFailureError{}}, nil)
		badFrameLazy, _ := NewLazyObject(id1, k, NewStringContent("nospace\n\n"), nil)
		for _, badCase := range []struct {
			obj     Object
			wantErr error
		}{
			{missingLazy, ErrNotFound},
			{openErrLazy, ErrStorageFailure},
			{readErrLazy, ErrStorageFailure},
			{closeErrLazy, ErrStorageFailure},
			{badFrameLazy, ErrMalformedObject},
		} {
			switch v := badCase.obj.(type) {
			case Tree:
				if _, err := v.Entries(ctx); !errors.Is(err, badCase.wantErr) {
					t.Fatalf("Tree.Entries = %v, want %v", err, badCase.wantErr)
				}
				if _, err := v.Entry(ctx, "a"); !errors.Is(err, badCase.wantErr) {
					t.Fatalf("Tree.Entry = %v, want %v", err, badCase.wantErr)
				}
			case Commit:
				if _, err := v.Tree(ctx); !errors.Is(err, badCase.wantErr) {
					t.Fatalf("Commit.Tree = %v, want %v", err, badCase.wantErr)
				}
				if _, err := v.Parents(ctx); !errors.Is(err, badCase.wantErr) {
					t.Fatalf("Commit.Parents = %v, want %v", err, badCase.wantErr)
				}
				if idVal, err := v.Author(ctx); !errors.Is(err, badCase.wantErr) || idVal != (Identity{}) {
					t.Fatalf("Commit.Author = (%+v, %v), want %v", idVal, err, badCase.wantErr)
				}
				if idVal, err := v.Committer(ctx); !errors.Is(err, badCase.wantErr) || idVal != (Identity{}) {
					t.Fatalf("Commit.Committer = (%+v, %v), want %v", idVal, err, badCase.wantErr)
				}
				if enc, ok, err := v.Encoding(ctx); !errors.Is(err, badCase.wantErr) || ok || enc != "" {
					t.Fatalf("Commit.Encoding = (%q, %v, %v), want %v", enc, ok, err, badCase.wantErr)
				}
				if _, err := v.ExtraHeaders(ctx); !errors.Is(err, badCase.wantErr) {
					t.Fatalf("Commit.ExtraHeaders = %v, want %v", err, badCase.wantErr)
				}
				if badCase.wantErr != ErrMalformedObject {
					if _, err := v.Message(ctx); !errors.Is(err, badCase.wantErr) {
						t.Fatalf("Commit.Message = %v, want %v", err, badCase.wantErr)
					}
				}
			case Tag:
				if _, err := v.Target(ctx); !errors.Is(err, badCase.wantErr) {
					t.Fatalf("Tag.Target = %v, want %v", err, badCase.wantErr)
				}
				if name, err := v.Name(ctx); !errors.Is(err, badCase.wantErr) || name != "" {
					t.Fatalf("Tag.Name = (%q, %v), want %v", name, err, badCase.wantErr)
				}
				if tgr, ok, err := v.Tagger(ctx); !errors.Is(err, badCase.wantErr) || ok || tgr != (Identity{}) {
					t.Fatalf("Tag.Tagger = (%+v, %v, %v), want %v", tgr, ok, err, badCase.wantErr)
				}
				if _, err := v.ExtraHeaders(ctx); !errors.Is(err, badCase.wantErr) {
					t.Fatalf("Tag.ExtraHeaders = %v, want %v", err, badCase.wantErr)
				}
				if badCase.wantErr != ErrMalformedObject {
					if _, err := v.Message(ctx); !errors.Is(err, badCase.wantErr) {
						t.Fatalf("Tag.Message = %v, want %v", err, badCase.wantErr)
					}
				}
			}
		}
	}

	// Raw lazy Tree.Entry missing name, Commit.Encoding missing/duplicate/empty, Tag.Name missing/duplicate/empty, Tag.Tagger malformed.
	freshLazyTree, _ := NewLazyObject(id1, KindTree, NewBytesContent(validRawTree), nil)
	if _, err := freshLazyTree.(Tree).Entry(ctx, "missing"); !errors.Is(err, ErrMissingField) {
		t.Fatalf("freshLazyTree.Entry(missing) = %v, want ErrMissingField", err)
	}
	if enc, ok, err := commit.Encoding(ctx); err != nil || ok || enc != "" {
		t.Fatalf("commit(no encoding).Encoding = (%q, %v, %v)", enc, ok, err)
	}
	dupEncCommit, _ := NewLazyObject(id1, KindCommit, NewStringContent("encoding a\nencoding b\n\n"), nil)
	if enc, ok, err := dupEncCommit.(Commit).Encoding(ctx); !errors.Is(err, ErrDuplicateField) || ok || enc != "" {
		t.Fatalf("dupEncCommit.Encoding = (%q, %v, %v)", enc, ok, err)
	}
	emptyEncCommit, _ := NewLazyObject(id1, KindCommit, NewStringContent("encoding \n\n"), nil)
	if enc, ok, err := emptyEncCommit.(Commit).Encoding(ctx); !errors.Is(err, ErrMalformedObject) || ok || enc != "" {
		t.Fatalf("emptyEncCommit.Encoding = (%q, %v, %v)", enc, ok, err)
	}
	missingTagHdr, _ := NewLazyObject(id1, KindTag, NewStringContent("object "+id1.String()+"\ntype blob\n\n"), nil)
	if name, err := missingTagHdr.(Tag).Name(ctx); !errors.Is(err, ErrMissingField) || name != "" {
		t.Fatalf("missingTagHdr.Name = (%q, %v)", name, err)
	}
	dupTagHdr, _ := NewLazyObject(id1, KindTag, NewStringContent("tag a\ntag b\n\n"), nil)
	if name, err := dupTagHdr.(Tag).Name(ctx); !errors.Is(err, ErrDuplicateField) || name != "" {
		t.Fatalf("dupTagHdr.Name = (%q, %v)", name, err)
	}
	emptyTagHdr, _ := NewLazyObject(id1, KindTag, NewStringContent("tag \n\n"), nil)
	if name, err := emptyTagHdr.(Tag).Name(ctx); !errors.Is(err, ErrMalformedObject) || name != "" {
		t.Fatalf("emptyTagHdr.Name = (%q, %v)", name, err)
	}
	badTaggerTag, _ := NewLazyObject(id1, KindTag, NewStringContent("tagger bad\n\n"), nil)
	if tgr, ok, err := badTaggerTag.(Tag).Tagger(ctx); !errors.Is(err, ErrMalformedObject) || ok || tgr != (Identity{}) {
		t.Fatalf("badTaggerTag.Tagger = (%+v, %v, %v)", tgr, ok, err)
	}

	// Malformed tree/parent/object and missing separator on lazy Commit and Tag.
	badTreeCommit, _ := NewLazyObject(id1, KindCommit, NewStringContent("tree bad\nauthor A <a@b> 0 +0000\ncommitter A <a@b> 0 +0000\n\n"), nil)
	if _, err := badTreeCommit.(Commit).Tree(ctx); !errors.Is(err, ErrMalformedObject) {
		t.Fatalf("badTreeCommit.Tree = %v", err)
	}
	badParentCommit, _ := NewLazyObject(id1, KindCommit, NewStringContent("tree "+id1.String()+"\nparent bad\nauthor A <a@b> 0 +0000\ncommitter A <a@b> 0 +0000\n\n"), nil)
	if _, err := badParentCommit.(Commit).Parents(ctx); !errors.Is(err, ErrMalformedObject) {
		t.Fatalf("badParentCommit.Parents = %v", err)
	}
	noSepCommit, _ := NewLazyObject(id1, KindCommit, NewStringContent("tree "+id1.String()+"\nauthor A <a@b> 0 +0000\ncommitter A <a@b> 0 +0000\n"), nil)
	_, err = noSepCommit.(Commit).Message(ctx)
	assertMissingField(t, err, "message")
	badObjTag, _ := NewLazyObject(id1, KindTag, NewStringContent("object bad\ntype blob\ntag v1\n\n"), nil)
	if _, err := badObjTag.(Tag).Target(ctx); !errors.Is(err, ErrMalformedObject) {
		t.Fatalf("badObjTag.Target = %v", err)
	}
	noSepTag, _ := NewLazyObject(id1, KindTag, NewStringContent("object "+id1.String()+"\ntype blob\ntag v1\n"), nil)
	_, err = noSepTag.(Tag).Message(ctx)
	assertMissingField(t, err, "message")

	// framedContent error propagation when body.Size, body.Open, or body.Close fails.
	fcSizeErr := newFramedContent([]byte("hdr\n\n"), &errContent{sizeErr: &StorageFailureError{}})
	if sz, err := fcSizeErr.Size(ctx); !errors.Is(err, ErrStorageFailure) || sz != 0 {
		t.Fatalf("fcSizeErr.Size = (%d, %v)", sz, err)
	}
	fcOpenErr := newFramedContent([]byte("hdr\n\n"), &errContent{openErr: &StorageFailureError{}})
	if _, err := fcOpenErr.Open(ctx); !errors.Is(err, ErrStorageFailure) {
		t.Fatalf("fcOpenErr.Open = %v", err)
	}
	fcCloseErr := newFramedContent([]byte("hdr\n\n"), &errContent{closeErr: &StorageFailureError{}})
	if fcRC, err := fcCloseErr.Open(ctx); err != nil {
		t.Fatal(err)
	} else if err := fcRC.Close(); !errors.Is(err, ErrStorageFailure) {
		t.Fatalf("fcRC.Close = %v, want ErrStorageFailure", err)
	}
}

type errContent struct {
	sizeErr  error
	openErr  error
	readErr  error
	closeErr error
}

func (e *errContent) Size(context.Context) (uint64, error) {
	return 5, e.sizeErr
}

func (e *errContent) Open(context.Context) (io.ReadCloser, error) {
	if e.openErr != nil {
		return nil, e.openErr
	}
	return &scriptedReadCloser{
		reads: func(p []byte) (int, error) {
			if e.readErr != nil {
				return 0, e.readErr
			}
			n := copy(p, "12345")
			return n, io.EOF
		},
		closeErr: e.closeErr,
	}, nil
}

type plainObjectStub struct {
	Content
	id             ID
	formatOverride Format
	kind           Kind
}

func (p *plainObjectStub) Format() Format {
	if p.formatOverride != FormatUnset {
		return p.formatOverride
	}
	return p.id.Format()
}

func (p *plainObjectStub) Kind() Kind { return p.kind }
func (p *plainObjectStub) ID() ID     { return p.id }

type unformattedReader struct {
	Reader
}

type singleOpenContent struct {
	data  string
	opens int
}

func (s *singleOpenContent) Size(context.Context) (uint64, error) {
	return uint64(len(s.data)), nil
}

func (s *singleOpenContent) Open(context.Context) (io.ReadCloser, error) {
	s.opens++
	if s.opens > 1 {
		return nil, errors.New("body stream opened more than once")
	}
	return io.NopCloser(strings.NewReader(s.data)), nil
}

func assertPanics(t *testing.T, fn func()) {
	t.Helper()
	defer func() {
		r := recover()
		s, ok := r.(string)
		if !ok || s == "" {
			t.Fatalf("expected non-empty string panic, got %#v", r)
		}
	}()
	fn()
}

func readContentAll(t testing.TB, ctx context.Context, c Content) []byte {
	t.Helper()
	rc, err := c.Open(ctx)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	return data
}

func drawIdentity(rt *rapid.T, label string) Identity {
	name := rapid.StringMatching(`[A-Za-z0-9][A-Za-z0-9 ._-]{0,24}[A-Za-z0-9]`).Draw(rt, label+"_name")
	email := rapid.StringMatching(`[a-z0-9._+-]{1,16}@[a-z0-9.-]{1,16}\.[a-z]{2,4}`).Draw(rt, label+"_email")
	seconds := rapid.Int64Range(0, 4_102_444_800).Draw(rt, label+"_sec")
	offset := int16(rapid.IntRange(-MaxOffsetMinutes, MaxOffsetMinutes).Draw(rt, label+"_off"))
	return Identity{
		Name:  name,
		Email: email,
		When: RecordedTime{
			Seconds:       seconds,
			OffsetMinutes: offset,
		},
	}
}

func drawExtraHeaders(rt *rapid.T, label string) []Header {
	count := rapid.IntRange(0, 4).Draw(rt, label+"_count")
	if count == 0 {
		return nil
	}
	headerNames := []string{
		"gpgsig",
		"gpgsig-sha256",
		"gpgsig-custom",
		"mergetag",
		"x-custom",
	}
	out := make([]Header, 0, count)
	for range count {
		name := rapid.SampledFrom(headerNames).Draw(rt, label+"_name")
		lineCount := rapid.IntRange(1, 3).Draw(rt, label+"_lineCount")
		var val string
		if lineCount == 1 {
			val = rapid.StringMatching(`[A-Za-z0-9+/= :_-]{0,30}`).Draw(rt, label+"_single")
		} else {
			prefixLines := rapid.SliceOfN(rapid.StringMatching(`[A-Za-z0-9+/= :_-]{0,30}`), lineCount-1, lineCount-1).Draw(rt, label+"_prefixLines")
			lastLine := rapid.StringMatching(`[A-Za-z0-9+/= :_-]{1,30}`).Draw(rt, label+"_lastLine")
			val = strings.Join(append(prefixLines, lastLine), "\n")
		}
		out = append(out, Header{
			Name:  name,
			Value: val,
		})
	}
	return out
}

func TestRapidObjectBijectiveRoundTrips(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		format := rapid.SampledFrom([]Format{SHA1, SHA256}).Draw(rt, "format")

		// 1. Blob round-trip: in-memory vs NewLazyObject vs HashObject.
		blobPayload := rapid.SliceOfBytesMatching(`[\x00-\xff]`).Draw(rt, "blobPayload")
		blob, err := NewBlob(ctx, format, NewBytesContent(blobPayload))
		if err != nil {
			rt.Fatalf("NewBlob: %v", err)
		}
		hashedBlobID, err := HashObject(ctx, format, KindBlob, int64(len(blobPayload)), bytes.NewReader(blobPayload))
		if err != nil {
			rt.Fatalf("HashObject(blob): %v", err)
		}
		if blob.ID() != hashedBlobID {
			rt.Fatalf("blob ID %s != HashObject %s", blob.ID(), hashedBlobID)
		}
		lazyBlobObj, err := NewLazyObject(blob.ID(), KindBlob, NewBytesContent(blobPayload), nil)
		if err != nil {
			rt.Fatalf("NewLazyObject(blob): %v", err)
		}
		if got := readContentAll(t, ctx, lazyBlobObj); !bytes.Equal(got, blobPayload) {
			rt.Fatalf("lazy blob content mismatch")
		}

		// 2. Tree round-trip including canonical directory-vs-file sort tie-breakers (e.g. '-' < '/' < '.').
		subBlob, err := NewBlob(ctx, format, NewStringContent("nested\n"))
		if err != nil {
			rt.Fatalf("NewBlob(sub): %v", err)
		}
		subEntry, err := NewEntry("inner.txt", ModeRegular, subBlob)
		if err != nil {
			rt.Fatalf("NewEntry(inner): %v", err)
		}
		subTree, err := NewTree(ctx, format, []Entry{subEntry})
		if err != nil {
			rt.Fatalf("NewTree(sub): %v", err)
		}

		namePool := []string{"a", "foo", "foo-bar", "foo.c", "foo0", "z_last"}
		chosenNames := rapid.Permutation(namePool).Draw(rt, "entryPerm")[:rapid.IntRange(1, len(namePool)).Draw(rt, "entryCount")]
		entries := make([]Entry, 0, len(chosenNames))
		for _, name := range chosenNames {
			useDir := rapid.Bool().Draw(rt, "dir_"+name)
			if useDir {
				e, err := NewEntry(name, ModeDir, subTree)
				if err != nil {
					rt.Fatalf("NewEntry(dir %q): %v", name, err)
				}
				entries = append(entries, e)
			} else {
				mode := rapid.SampledFrom([]Mode{
					ModeRegular,
					ModeExecutable,
					ModeSymlink,
				}).Draw(rt, "mode_"+name)
				e, err := NewEntry(name, mode, blob)
				if err != nil {
					rt.Fatalf("NewEntry(file %q): %v", name, err)
				}
				entries = append(entries, e)
			}
		}

		tree, err := NewTree(ctx, format, entries)
		if err != nil {
			rt.Fatalf("NewTree: %v", err)
		}
		rawTree := readContentAll(t, ctx, tree)
		lazyTreeObj, err := NewLazyObject(tree.ID(), KindTree, NewBytesContent(rawTree), nil)
		if err != nil {
			rt.Fatalf("NewLazyObject(tree): %v", err)
		}
		lazyTree := lazyTreeObj.(Tree)
		memEntries, err := tree.Entries(ctx)
		if err != nil {
			rt.Fatalf("tree.Entries: %v", err)
		}
		wireEntries, err := lazyTree.Entries(ctx)
		if err != nil {
			rt.Fatalf("lazyTree.Entries: %v", err)
		}
		if len(memEntries) != len(wireEntries) {
			rt.Fatalf("tree entry count %d != lazy %d", len(memEntries), len(wireEntries))
		}
		for i := range memEntries {
			if memEntries[i].Name() != wireEntries[i].Name() ||
				memEntries[i].Mode() != wireEntries[i].Mode() ||
				memEntries[i].TargetID() != wireEntries[i].TargetID() {
				rt.Fatalf("entry[%d] mismatch: mem=%v wire=%v", i, memEntries[i], wireEntries[i])
			}
			// Verify canonical Git tree sort invariant across adjacent entries.
			if i > 0 {
				prevKey := memEntries[i-1].Name()
				if memEntries[i-1].Mode() == ModeDir {
					prevKey += "/"
				}
				curKey := memEntries[i].Name()
				if memEntries[i].Mode() == ModeDir {
					curKey += "/"
				}
				if cmp.Compare(prevKey, curKey) >= 0 {
					rt.Fatalf("non-canonical tree order: %q before %q", prevKey, curKey)
				}
			}
			lookedUp, err := lazyTree.Entry(ctx, memEntries[i].Name())
			if err != nil || lookedUp.TargetID() != memEntries[i].TargetID() {
				rt.Fatalf("lazyTree.Entry(%q) = (%v, %v)", memEntries[i].Name(), lookedUp, err)
			}
		}

		// 3. Commit round-trip (parents, optional encoding, gpgsig* & custom extra headers, ModifyCommit).
		parentCommit, err := NewCommit(ctx, format, CommitSpec{
			Tree:      subTree,
			Author:    drawIdentity(rt, "parentAuthor"),
			Committer: drawIdentity(rt, "parentCommitter"),
			Message:   NewStringContent("parent\n"),
		})
		if err != nil {
			rt.Fatalf("NewCommit(parent): %v", err)
		}

		var parents []Commit
		if rapid.Bool().Draw(rt, "hasParent") {
			parents = []Commit{parentCommit}
		}
		var encoding opt.Val[string]
		if rapid.Bool().Draw(rt, "hasEncoding") {
			enc := rapid.SampledFrom([]string{"UTF-8", "ISO-8859-1"}).Draw(rt, "encoding")
			encoding = opt.Of(enc)
		}
		commitAuthor := drawIdentity(rt, "author")
		commitCommitter := drawIdentity(rt, "committer")
		commitExtra := drawExtraHeaders(rt, "commitExtra")
		commitMsg := rapid.StringMatching(`[A-Za-z0-9 \n._-]{0,80}`).Draw(rt, "commitMsg")

		commit, err := NewCommit(ctx, format, CommitSpec{
			Tree:         tree,
			Parents:      parents,
			Author:       commitAuthor,
			Committer:    commitCommitter,
			Encoding:     encoding,
			ExtraHeaders: commitExtra,
			Message:      NewStringContent(commitMsg),
		})
		if err != nil {
			rt.Fatalf("NewCommit: %v", err)
		}
		rawCommit := readContentAll(t, ctx, commit)
		lazyCommitObj, err := NewLazyObject(commit.ID(), KindCommit, NewBytesContent(rawCommit), nil)
		if err != nil {
			rt.Fatalf("NewLazyObject(commit): %v", err)
		}
		lazyCommit := lazyCommitObj.(Commit)

		gotTree, err := lazyCommit.Tree(ctx)
		if err != nil || gotTree.ID() != tree.ID() {
			rt.Fatalf("lazyCommit.Tree = (%v, %v), want %s", gotTree, err, tree.ID())
		}
		gotParents, err := lazyCommit.Parents(ctx)
		if err != nil || len(gotParents) != len(parents) {
			rt.Fatalf("lazyCommit.Parents = (%v, %v), want %d", gotParents, err, len(parents))
		}
		if gotAuthor, err := lazyCommit.Author(ctx); err != nil || gotAuthor != commitAuthor {
			rt.Fatalf("lazyCommit.Author = (%+v, %v), want %+v", gotAuthor, err, commitAuthor)
		}
		if gotCommitter, err := lazyCommit.Committer(ctx); err != nil || gotCommitter != commitCommitter {
			rt.Fatalf("lazyCommit.Committer = (%+v, %v), want %+v", gotCommitter, err, commitCommitter)
		}
		gotEnc, hasEnc, err := lazyCommit.Encoding(ctx)
		wantEnc, wantHasEnc := encoding.Get()
		if err != nil || hasEnc != wantHasEnc || (wantHasEnc && gotEnc != wantEnc) {
			rt.Fatalf("lazyCommit.Encoding = (%q, %v, %v)", gotEnc, hasEnc, err)
		}
		gotExtra, err := lazyCommit.ExtraHeaders(ctx)
		if err != nil || !slices.Equal(gotExtra, commitExtra) {
			rt.Fatalf("lazyCommit.ExtraHeaders = (%+v, %v), want %+v", gotExtra, err, commitExtra)
		}
		gotMsg, err := lazyCommit.Message(ctx)
		if err != nil || string(readContentAll(t, ctx, gotMsg)) != commitMsg {
			rt.Fatalf("lazyCommit.Message mismatch: err=%v", err)
		}

		// Identity ModifyCommit round-trip preserves exact ID and wire bytes!
		rebuiltCommit, err := ModifyCommit(ctx, lazyCommit, nil)
		if err != nil {
			rt.Fatalf("ModifyCommit(nil): %v", err)
		}
		if rebuiltCommit.ID() != commit.ID() || !bytes.Equal(readContentAll(t, ctx, rebuiltCommit), rawCommit) {
			rt.Fatalf("ModifyCommit(nil) changed commit ID or wire bytes")
		}

		// 4. Tag round-trip (targeting blob/tree/commit, optional tagger, gpgsig* extra headers, ModifyTag).
		tagTarget := rapid.SampledFrom([]Object{blob, tree, commit}).Draw(rt, "tagTarget")
		tagName := rapid.StringMatching(`v[0-9]+\.[0-9]+(-[a-z0-9]+)?`).Draw(rt, "tagName")
		var tagger opt.Val[Identity]
		if rapid.Bool().Draw(rt, "hasTagger") {
			tagger = opt.Of(drawIdentity(rt, "tagger"))
		}
		tagExtra := drawExtraHeaders(rt, "tagExtra")
		tagMsg := rapid.StringMatching(`[A-Za-z0-9 \n._-]{0,80}`).Draw(rt, "tagMsg")

		tag, err := NewTag(ctx, format, TagSpec{
			Target:       tagTarget,
			Name:         tagName,
			Tagger:       tagger,
			ExtraHeaders: tagExtra,
			Message:      NewStringContent(tagMsg),
		})
		if err != nil {
			rt.Fatalf("NewTag: %v", err)
		}
		rawTag := readContentAll(t, ctx, tag)
		lazyTagObj, err := NewLazyObject(tag.ID(), KindTag, NewBytesContent(rawTag), nil)
		if err != nil {
			rt.Fatalf("NewLazyObject(tag): %v", err)
		}
		lazyTag := lazyTagObj.(Tag)

		gotTarget, err := lazyTag.Target(ctx)
		if err != nil || gotTarget.ID() != tagTarget.ID() || gotTarget.Kind() != tagTarget.Kind() {
			rt.Fatalf("lazyTag.Target = (%v, %v), want %s (%s)", gotTarget, err, tagTarget.ID(), tagTarget.Kind())
		}
		if gotName, err := lazyTag.Name(ctx); err != nil || gotName != tagName {
			rt.Fatalf("lazyTag.Name = (%q, %v), want %q", gotName, err, tagName)
		}
		gotTagger, hasTagger, err := lazyTag.Tagger(ctx)
		if err != nil || hasTagger != tagger.IsSet() || (tagger.IsSet() && gotTagger != tagger.ValueOrZero()) {
			rt.Fatalf("lazyTag.Tagger = (%+v, %v, %v)", gotTagger, hasTagger, err)
		}
		gotTagExtra, err := lazyTag.ExtraHeaders(ctx)
		if err != nil || !slices.Equal(gotTagExtra, tagExtra) {
			rt.Fatalf("lazyTag.ExtraHeaders = (%+v, %v), want %+v", gotTagExtra, err, tagExtra)
		}
		gotTagMsg, err := lazyTag.Message(ctx)
		if err != nil || string(readContentAll(t, ctx, gotTagMsg)) != tagMsg {
			rt.Fatalf("lazyTag.Message mismatch: err=%v", err)
		}

		rebuiltTag, err := ModifyTag(ctx, lazyTag, nil)
		if err != nil {
			rt.Fatalf("ModifyTag(nil): %v", err)
		}
		if rebuiltTag.ID() != tag.ID() || !bytes.Equal(readContentAll(t, ctx, rebuiltTag), rawTag) {
			rt.Fatalf("ModifyTag(nil) changed tag ID or wire bytes")
		}
	})
}

type shortStringWriter struct{}

func (shortStringWriter) Write(p []byte) (int, error) { return max(len(p)-1, 0), nil }

type invalidCountStringWriter struct{ ret int }

func (w invalidCountStringWriter) WriteString(string) (int, error) { return w.ret, nil }
func (w invalidCountStringWriter) Write([]byte) (int, error)       { return w.ret, nil }

type cancelOnFirstWriteWriter struct {
	cancel context.CancelFunc
	buf    bytes.Buffer
}

func (w *cancelOnFirstWriteWriter) Write(p []byte) (int, error) {
	n, err := w.buf.Write(p)
	if w.cancel != nil {
		w.cancel()
		w.cancel = nil
	}
	return n, err
}

func TestFramedReadCloserWriteTo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Direct string/bytes content copies via io.WriterTo after partial Read.
	rc, err := NewBytesContent([]byte("hello writer-to world")).Open(ctx)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, ok := rc.(io.WriterTo); !ok {
		t.Fatalf("Open stream %T does not implement io.WriterTo", rc)
	}
	var pre [6]byte
	if n, err := io.ReadFull(rc, pre[:]); err != nil || string(pre[:]) != "hello " {
		t.Fatalf("ReadFull prefix = (%d, %q, %v)", n, pre[:], err)
	}
	var sb strings.Builder
	if n, err := io.Copy(&sb, rc); err != nil || n != int64(len("writer-to world")) || sb.String() != "writer-to world" {
		t.Fatalf("io.Copy remainder = (%d, %q, %v)", n, sb.String(), err)
	}
	if err := rc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := rc.(io.WriterTo).WriteTo(&sb); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("WriteTo after Close = %v, want fs.ErrClosed", err)
	}

	// Short write without error reports exact written count, preserves unread tail, and returns io.ErrShortWrite.
	shortRC, err := NewStringContent("abcd").Open(ctx)
	if err != nil {
		t.Fatalf("Open(short): %v", err)
	}
	if n, err := shortRC.(io.WriterTo).WriteTo(shortStringWriter{}); n != 3 || !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("WriteTo(shortStringWriter) = (%d, %v), want (3, io.ErrShortWrite)", n, err)
	}
	if tail, err := io.ReadAll(shortRC); err != nil || string(tail) != "d" {
		t.Fatalf("ReadAll(shortRC) tail = (%q, %v), want \"d\"", tail, err)
	}
	_ = shortRC.Close()

	// Out-of-bounds writer counts (n < 0 and n > len) fail closed with n == 0 and non-nil error.
	for _, badRet := range []int{-1, 5} {
		badRC, oErr := NewStringContent("abcd").Open(ctx)
		if oErr != nil {
			t.Fatalf("Open(bad %d): %v", badRet, oErr)
		}
		n, wErr := badRC.(io.WriterTo).WriteTo(invalidCountStringWriter{ret: badRet})
		if n != 0 || wErr == nil {
			t.Fatalf("WriteTo(badRet=%d) = (%d, %v), want (0, non-nil error)", badRet, n, wErr)
		}
		_ = badRC.Close()
	}

	// 2. Framed header + body content (Commit) copies exact wire bytes and byte count, and enforces mid-stream cancellation.
	emptyTree, err := NewTree(ctx, SHA1, nil)
	if err != nil {
		t.Fatalf("NewTree: %v", err)
	}
	id := Identity{Name: "Dev", Email: "dev@example.com"}
	commit, err := NewCommit(ctx, SHA1, CommitSpec{
		Tree:      emptyTree,
		Author:    id,
		Committer: id,
		Message:   NewStringContent("commit body line\n"),
	})
	if err != nil {
		t.Fatalf("NewCommit: %v", err)
	}
	wantCommitBytes, err := ReadAll(ctx, commit)
	if err != nil {
		t.Fatalf("ReadAll(commit): %v", err)
	}
	crc, err := commit.Open(ctx)
	if err != nil {
		t.Fatalf("commit.Open: %v", err)
	}
	var csb strings.Builder
	copiedN, err := io.Copy(&csb, crc)
	if err != nil || copiedN != int64(len(wantCommitBytes)) || csb.String() != string(wantCommitBytes) {
		t.Fatalf("io.Copy(commit) = (%d, %q, %v), want (%d, %q, nil)", copiedN, csb.String(), err, len(wantCommitBytes), wantCommitBytes)
	}
	_ = crc.Close()

	// Non-*framedReadCloser body exercises (*framedBodyReader).Read on success and enforces mid-stream cancellation.
	rawCustomMsg := []byte("uninspected body\n")
	customMsgCommit, err := NewCommit(ctx, SHA1, CommitSpec{
		Tree:      emptyTree,
		Author:    id,
		Committer: id,
		Message:   &stubContent{size: uint64(len(rawCustomMsg)), data: rawCustomMsg},
	})
	if err != nil {
		t.Fatalf("NewCommit(customMsg): %v", err)
	}
	wantCustomBytes, err := ReadAll(ctx, customMsgCommit)
	if err != nil {
		t.Fatalf("ReadAll(customMsgCommit): %v", err)
	}
	okCustomRC, err := customMsgCommit.Open(ctx)
	if err != nil {
		t.Fatalf("customMsgCommit.Open(ctx): %v", err)
	}
	var customSB strings.Builder
	customN, err := io.Copy(&customSB, okCustomRC)
	if err != nil || customN != int64(len(wantCustomBytes)) || customSB.String() != string(wantCustomBytes) {
		t.Fatalf("io.Copy(customMsgCommit) = (%d, %q, %v), want (%d, %q, nil)", customN, customSB.String(), err, len(wantCustomBytes), wantCustomBytes)
	}
	_ = okCustomRC.Close()

	midCtx, midCancel := context.WithCancel(ctx)
	midRC, err := customMsgCommit.Open(midCtx)
	if err != nil {
		t.Fatalf("customMsgCommit.Open: %v", err)
	}
	cw := &cancelOnFirstWriteWriter{cancel: midCancel}
	midN, err := io.Copy(cw, midRC)
	if !errors.Is(err, context.Canceled) || midN <= 0 || midN != int64(cw.buf.Len()) {
		t.Fatalf("mid-stream WriteTo cancel = (%d, %v), want (%d > 0, context.Canceled)", midN, err, cw.buf.Len())
	}
	if strings.Contains(cw.buf.String(), "uninspected body") {
		t.Fatalf("mid-stream cancel leaked body bytes: %q", cw.buf.String())
	}
	_ = midRC.Close()

	cancelCtx, cancel := context.WithCancel(ctx)
	cancelRC, err := NewStringContent("abc").Open(cancelCtx)
	if err != nil {
		t.Fatalf("Open(cancelCtx): %v", err)
	}
	cancel()
	if _, err := io.Copy(&strings.Builder{}, cancelRC); !errors.Is(err, context.Canceled) {
		t.Fatalf("WriteTo after cancel = %v, want context.Canceled", err)
	}
	_ = cancelRC.Close()

	// framedReadCloser.Close is idempotent on single-close body streams.
	onceBody := &onceCloseContent{data: []byte("idempotent close\n")}
	idemCommit, err := NewCommit(ctx, SHA1, CommitSpec{
		Tree:      emptyTree,
		Author:    Identity{Name: "A", Email: "a@b"},
		Committer: Identity{Name: "A", Email: "a@b"},
		Message:   onceBody,
	})
	if err != nil {
		t.Fatal(err)
	}
	idemRC, err := idemCommit.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := idemRC.Close(); err != nil {
		t.Fatalf("first idemRC.Close() = %v", err)
	}
	if err := idemRC.Close(); err != nil {
		t.Fatalf("second idemRC.Close() = %v, want nil (idempotent)", err)
	}
	if onceBody.last == nil || onceBody.last.closes != 1 {
		t.Fatalf("opened body closes = %+v, want 1", onceBody.last)
	}
}

type onceCloseContent struct {
	data []byte
	last *onceCloseReader
}

func (c *onceCloseContent) Size(context.Context) (uint64, error) { return uint64(len(c.data)), nil }
func (c *onceCloseContent) Open(context.Context) (io.ReadCloser, error) {
	rc := &onceCloseReader{r: bytes.NewReader(c.data)}
	c.last = rc
	return rc, nil
}

type onceCloseReader struct {
	r      *bytes.Reader
	closes int
}

func (r *onceCloseReader) Read(p []byte) (int, error) { return r.r.Read(p) }
func (r *onceCloseReader) Close() error {
	r.closes++
	if r.closes > 1 {
		return fs.ErrClosed
	}
	return nil
}

type failCloseMsgCommit struct {
	Commit
	id       ID
	closeErr error
}

func (c failCloseMsgCommit) ID() ID { return c.id }
func (c failCloseMsgCommit) Message(context.Context) (Content, error) {
	return &failCloseMsgContent{closeErr: c.closeErr}, nil
}

type failCloseMsgContent struct {
	closeErr error
}

func (c *failCloseMsgContent) Size(context.Context) (uint64, error) { return 3, nil }
func (c *failCloseMsgContent) Open(context.Context) (io.ReadCloser, error) {
	return &failCloseMsgRC{r: bytes.NewReader([]byte("msg")), closeErr: c.closeErr}, nil
}

type failCloseMsgRC struct {
	r        *bytes.Reader
	closeErr error
}

func (r *failCloseMsgRC) Read(p []byte) (int, error) { return r.r.Read(p) }
func (r *failCloseMsgRC) Close() error               { return r.closeErr }

func TestReadCommitMessageBytes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	if _, err := ReadCommitMessageBytes(ctx, nil); !errors.Is(err, ErrUnexpectedObjectType) {
		t.Fatalf("ReadCommitMessageBytes(nil) = %v, want ErrUnexpectedObjectType", err)
	}
	tree, err := NewTree(ctx, SHA1, nil)
	if err != nil {
		t.Fatal(err)
	}
	ident := Identity{Name: "A", Email: "a@example.com", When: RecordedTime{Seconds: 1700000000}}
	c, err := NewCommit(ctx, SHA1, CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   NewStringContent("subject\n\nbody\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := ReadCommitMessageBytes(ctx, c)
	if err != nil || string(got) != "subject\n\nbody\n" {
		t.Fatalf("ReadCommitMessageBytes(c) = (%q, %v)", got, err)
	}

	cid, err := ParseID(SHA1, "1111111111111111111111111111111111111111")
	if err != nil {
		t.Fatal(err)
	}
	_, err = ReadCommitMessageBytes(ctx, failCloseMsgCommit{
		Commit:   c,
		id:       cid,
		closeErr: &CorruptError{Detail: "bad trailer"},
	})
	var ce *CorruptError
	if !errors.As(err, &ce) || ce.ID != cid {
		t.Fatalf("ReadCommitMessageBytes(closeErr) = %v, want CorruptError with ID=%s", err, cid)
	}
}

type externalUnboundTree struct {
	Tree
	entries []Entry
	entErr  error
}

func (t externalUnboundTree) Entries(context.Context) ([]Entry, error) {
	if t.entErr != nil {
		return nil, t.entErr
	}
	return t.entries, nil
}

type externalObjectReader struct {
	base    *mapReader
	replace map[ID]Object
}

func (r *externalObjectReader) Format() Format { return r.base.Format() }
func (r *externalObjectReader) Object(ctx context.Context, id ID) (Object, error) {
	if o, ok := r.replace[id]; ok {
		return o, nil
	}
	return r.base.Object(ctx, id)
}

func TestLinkTreeEntriesExternalTreeReaderBindingAndErrorID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newMapReader(SHA1)

	leaf, err := NewBlob(ctx, SHA1, NewStringContent("ext-leaf\n"))
	if err != nil {
		t.Fatal(err)
	}
	store.put(leaf)
	leafEnt, err := NewEntry("leaf.txt", ModeRegular, leaf)
	if err != nil {
		t.Fatal(err)
	}
	subTree, err := NewTree(ctx, SHA1, []Entry{leafEnt})
	if err != nil {
		t.Fatal(err)
	}
	store.put(subTree)
	subEnt, err := NewEntry("sub", ModeDir, subTree)
	if err != nil {
		t.Fatal(err)
	}
	rootTree, err := NewTree(ctx, SHA1, []Entry{subEnt})
	if err != nil {
		t.Fatal(err)
	}
	store.put(rootTree)

	// External Tree implementation whose Entries return customEntry without Object() or BoundReader:
	// linkTree.Entries must decode wire payload and bind reader so child subtrees resolve through r.
	extR := &externalObjectReader{
		base: store,
		replace: map[ID]Object{
			rootTree.ID(): externalUnboundTree{
				Tree: rootTree,
				entries: []Entry{customEntry{
					format:   SHA1,
					name:     "sub",
					mode:     ModeDir,
					targetID: subTree.ID(),
				}},
			},
		},
	}
	linkRoot, err := NewLazyObject(rootTree.ID(), KindTree, nil, extR)
	if err != nil {
		t.Fatal(err)
	}
	ents, err := linkRoot.(Tree).Entries(ctx)
	if err != nil || len(ents) != 1 {
		t.Fatalf("linkRoot.Entries = (%+v, %v), want 1 entry", ents, err)
	}
	subObj, ok := ents[0].Object()
	if !ok || subObj == nil {
		t.Fatalf("ents[0].Object() = (%v, %v), want bound link tree", subObj, ok)
	}
	subEnts, err := subObj.(Tree).Entries(ctx)
	if err != nil || len(subEnts) != 1 {
		t.Fatalf("subObj.Entries = (%+v, %v), want 1 leaf entry", subEnts, err)
	}
	gotLeafObj, ok := subEnts[0].Object()
	if !ok || gotLeafObj == nil {
		t.Fatal("expected leaf object")
	}
	gotBytes, err := ReadAll(ctx, gotLeafObj)
	if err != nil || string(gotBytes) != "ext-leaf\n" {
		t.Fatalf("ReadAll(leaf) = (%q, %v)", gotBytes, err)
	}

	// Unbound linkTree delegating to external Tree with nil reader attaches t.id on untagged errors.
	errTree := externalUnboundTree{
		Tree:   rootTree,
		entErr: &CorruptError{Detail: "broken external entries"},
	}
	errR := &externalObjectReader{
		base:    store,
		replace: map[ID]Object{rootTree.ID(): errTree},
	}
	resolved, err := errR.Object(ctx, rootTree.ID())
	if err != nil {
		t.Fatal(err)
	}
	unboundLink := &treeObject{&baseObj{id: rootTree.ID(), kind: KindTree, resolved: resolved}}
	_, err = unboundLink.Entries(ctx)
	var gotCE *CorruptError
	if !errors.As(err, &gotCE) || gotCE.ID != rootTree.ID() {
		t.Fatalf("unboundLink.Entries error = %v, want CorruptError with ID=%s", err, rootTree.ID())
	}
}

type sizedOnlyContent struct {
	payload      string
	sizeCalls    int
	openCalls    int
	sizedCalls   int
	openSizedErr error
	closed       bool
}

func (c *sizedOnlyContent) Size(context.Context) (uint64, error) {
	c.sizeCalls++
	return uint64(len(c.payload)), nil
}

func (c *sizedOnlyContent) Open(context.Context) (io.ReadCloser, error) {
	c.openCalls++
	return io.NopCloser(strings.NewReader(c.payload)), nil
}

func (c *sizedOnlyContent) OpenSized(ctx context.Context) (io.ReadCloser, uint64, error) {
	c.sizedCalls++
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if c.openSizedErr != nil {
		return nil, 0, c.openSizedErr
	}
	return &trackingCloseReader{Reader: strings.NewReader(c.payload), onClose: func() { c.closed = true }}, uint64(len(c.payload)), nil
}

type trackingCloseReader struct {
	io.Reader
	onClose func()
}

func (r *trackingCloseReader) Close() error {
	if r.onClose != nil {
		r.onClose()
	}
	return nil
}

type unsizedTestContent struct {
	payload   string
	sizeCalls int
	openCalls int
	sizeErr   error
	openErr   error
}

func (c *unsizedTestContent) Size(context.Context) (uint64, error) {
	c.sizeCalls++
	if c.sizeErr != nil {
		return 0, c.sizeErr
	}
	return uint64(len(c.payload)), nil
}

func (c *unsizedTestContent) Open(context.Context) (io.ReadCloser, error) {
	c.openCalls++
	if c.openErr != nil {
		return nil, c.openErr
	}
	return io.NopCloser(strings.NewReader(c.payload)), nil
}

func TestOpenContentSizedSinglePassAndFallback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	assertPanics := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("%s did not panic", name)
			}
		}()
		fn()
	}
	assertPanics("OpenContentSized(nil ctx)", func() {
		_, _, _ = OpenContentSized(nil, NewStringContent("x")) //nolint:staticcheck // testing nil context guard
	})
	assertPanics("OpenContentSized(nil content)", func() {
		_, _, _ = OpenContentSized(ctx, nil)
	})

	sc := &sizedOnlyContent{payload: "hello sized\n"}
	blobID, err := ComputeID(ctx, SHA1, KindBlob, NewStringContent(sc.payload))
	if err != nil {
		t.Fatal(err)
	}
	lazyObj, err := NewLazyObject(blobID, KindBlob, sc, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ReadAll(ctx, lazyObj)
	if err != nil || string(got) != sc.payload {
		t.Fatalf("ReadAll(SizedOpener) = (%q, %v), want %q", got, err, sc.payload)
	}
	if sc.sizedCalls != 1 || sc.sizeCalls != 0 || sc.openCalls != 0 || !sc.closed {
		t.Fatalf("SizedOpener counts = (sized=%d, size=%d, open=%d, closed=%v), want (1, 0, 0, true)", sc.sizedCalls, sc.sizeCalls, sc.openCalls, sc.closed)
	}

	// NewVerifyingContent closes the opened stream if NewObjectHasher rejects an invalid format.
	scBadFmt := &sizedOnlyContent{payload: "abc"}
	vcBad := NewVerifyingContent(Format(99), KindBlob, blobID, scBadFmt)
	if _, err := vcBad.Open(ctx); !errors.Is(err, ErrInvalidID) || !scBadFmt.closed {
		t.Fatalf("NewVerifyingContent(invalid format).Open = %v (closed=%v), want ErrInvalidID with closed=true", err, scBadFmt.closed)
	}

	// Fallback Content without SizedOpener calls Size then Open.
	uc := &unsizedTestContent{payload: "fallback\n"}
	rc, sz, err := OpenContentSized(ctx, uc)
	if err != nil || sz != uint64(len(uc.payload)) {
		t.Fatalf("OpenContentSized(fallback) = (sz=%d, err=%v)", sz, err)
	}
	_ = rc.Close()
	if uc.sizeCalls != 1 || uc.openCalls != 1 {
		t.Fatalf("fallback counts = (size=%d, open=%d), want (1, 1)", uc.sizeCalls, uc.openCalls)
	}

	boom := errors.New("size boom")
	if _, _, err := OpenContentSized(ctx, &unsizedTestContent{sizeErr: boom}); !errors.Is(err, boom) {
		t.Fatalf("OpenContentSized(sizeErr) = %v, want %v", err, boom)
	}
	openBoom := errors.New("open boom")
	if _, _, err := OpenContentSized(ctx, &unsizedTestContent{payload: "x", openErr: openBoom}); !errors.Is(err, openBoom) {
		t.Fatalf("OpenContentSized(openErr) = %v, want %v", err, openBoom)
	}
}
