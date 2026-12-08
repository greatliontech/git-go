package object

import (
	"bytes"
	"context"
	"errors"
	"github.com/greatliontech/git-go/lib/opt"
	"io"
	"strings"
	"testing"
)

func TestValidateEntryNameAndEntrySorting(t *testing.T) {
	validNames := []string{"a", ".gitignore", ".git", "...a", "foo\\bar", "a\xffb"}
	for _, name := range validNames {
		if err := validateEntryName(name); err != nil {
			t.Fatalf("validateEntryName(%q) = %v, want nil", name, err)
		}
	}

	badNames := []struct {
		name      string
		wantCheck string
	}{
		{"", "emptyName"},
		{"a\x00b", "unencodableName"},
		{"a/b", "fullPathname"},
		{".", "hasDot"},
		{"..", "hasDotdot"},
	}
	for _, tc := range badNames {
		err := validateEntryName(tc.name)
		if !errors.Is(err, ErrInvalidObject) {
			t.Fatalf("validateEntryName(%q) = %v, want ErrInvalidObject", tc.name, err)
		}
		var inv *InvalidObjectError
		if !errors.As(err, &inv) || inv.Check != tc.wantCheck || inv.Field != "name" {
			t.Fatalf("validateEntryName(%q) error = %+v, want check=%s", tc.name, inv, tc.wantCheck)
		}
	}

	if compareEntryNames("foo", ModeRegular, "foo.c", ModeRegular) >= 0 {
		t.Fatal("expected file 'foo' < file 'foo.c'")
	}
	if compareEntryNames("foo.c", ModeRegular, "foo", ModeDir) >= 0 {
		t.Fatal("expected file 'foo.c' < dir 'foo'")
	}
	if compareEntryNames("foo", ModeDir, "foo0", ModeRegular) >= 0 {
		t.Fatal("expected dir 'foo' < file 'foo0'")
	}
	if compareEntryNames("foo", ModeRegular, "foo", ModeDir) >= 0 {
		t.Fatal("expected file 'foo' < dir 'foo'")
	}
	if compareEntryNames("foo", ModeDir, "foo", ModeRegular) <= 0 {
		t.Fatal("expected dir 'foo' > file 'foo'")
	}
	if compareEntryNames("foo", ModeDir, "foo", ModeDir) != 0 {
		t.Fatal("expected dir 'foo' == dir 'foo'")
	}
	if compareEntryNames("foo", ModeRegular, "foo", ModeRegular) != 0 {
		t.Fatal("expected file 'foo' == file 'foo'")
	}
	if compareEntryNames("a", ModeDir, "a/b", ModeRegular) >= 0 {
		t.Fatal("expected dir 'a' < 'a/b'")
	}
	if compareEntryNames("a/b", ModeRegular, "a", ModeDir) <= 0 {
		t.Fatal("expected 'a/b' > dir 'a'")
	}
	if compareEntryNames("a", ModeRegular, "a\x00b", ModeRegular) >= 0 {
		t.Fatal("expected 'a' < 'a\\x00b'")
	}
	if compareEntryNames("a\x00b", ModeRegular, "a", ModeRegular) <= 0 {
		t.Fatal("expected 'a\\x00b' > 'a'")
	}
}

func TestEncodeTreeAndScanTreeEntries(t *testing.T) {
	id1, _ := ParseID(SHA1, "1111111111111111111111111111111111111111")
	id2, _ := ParseID(SHA1, "2222222222222222222222222222222222222222")
	id3, _ := ParseID(SHA1, "3333333333333333333333333333333333333333")
	sha256ID, _ := ParseID(SHA256, "473a0f4c3be8a93681a267e3b1e9a7dcda1185436fe141f7749120a303721813")
	nullSHA1, _ := SHA1.NullID()

	if _, err := encodeTree(FormatUnset, nil); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("encodeTree(FormatUnset) = %v, want ErrInvalidID", err)
	}
	if err := scanRawTreeFrames(FormatUnset, nil, nil); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("scanRawTreeFrames(FormatUnset) = %v, want ErrInvalidID", err)
	}

	// Format-first check: format mismatch precedes invalid name/mode/null checks.
	_, err := encodeTree(SHA1, []rawTreeEntry{
		{Mode: Mode(999), Name: "", ID: sha256ID},
	})
	if !errors.Is(err, ErrFormatMismatch) {
		t.Fatalf("encodeTree format-first = %v, want ErrFormatMismatch", err)
	}

	// Duplicate name between file "foo" and dir "foo" separated by a dot-suffixed entry in tree sort order.
	_, err = encodeTree(SHA1, []rawTreeEntry{
		{Mode: ModeRegular, Name: "foo", ID: id1},
		{Mode: ModeRegular, Name: "foo.c", ID: id2},
		{Mode: ModeDir, Name: "foo", ID: id3},
	})
	assertInvalidObject(t, err, "duplicateEntries", "foo", "error")

	// Bad mode and null ID checks.
	_, err = encodeTree(SHA1, []rawTreeEntry{{Mode: Mode(0o100600), Name: "a", ID: id1}})
	assertInvalidObject(t, err, "badFilemode", "mode", "info")
	_, err = encodeTree(SHA1, []rawTreeEntry{{Mode: ModeRegular, Name: "a", ID: nullSHA1}})
	assertInvalidObject(t, err, "nullSha1", "id", "warning")
	_, err = encodeTree(SHA1, []rawTreeEntry{{Mode: ModeRegular, Name: "", ID: id1}})
	assertInvalidObject(t, err, "emptyName", "name", "warning")

	// Valid unsorted input is canonically sorted on encode.
	raw, err := encodeTree(SHA1, []rawTreeEntry{
		{Mode: ModeDir, Name: "foo", ID: id3},
		{Mode: ModeRegular, Name: "foo.c", ID: id2},
		{Mode: ModeExecutable, Name: "a.sh", ID: id1},
	})
	if err != nil {
		t.Fatalf("encodeTree valid error: %v", err)
	}
	var gotNames []string
	if err := scanRawTreeFrames(SHA1, raw, func(_ uint64, _, name string, _ ID) error {
		gotNames = append(gotNames, name)
		return nil
	}); err != nil {
		t.Fatalf("scanRawTreeFrames error: %v", err)
	}
	wantNames := []string{"a.sh", "foo.c", "foo"}
	for i, w := range wantNames {
		if gotNames[i] != w {
			t.Fatalf("gotNames[%d] = %q, want %q", i, gotNames[i], w)
		}
	}

	raw1 := id1.RawBytes()
	malformedTrees := []struct {
		data      []byte
		wantField string
	}{
		{[]byte("100644"), "mode"},
		{[]byte("100644 "), "name"},
		{[]byte("100644 name-without-nul"), "name"},
		{[]byte("100644 short-id\x001234"), "id"},
		{append([]byte("bad\x00name "), raw1...), "mode"},
	}
	for _, m := range malformedTrees {
		err := scanRawTreeFrames(SHA1, m.data, nil)
		assertMalformedObject(t, err, m.wantField, 0)
	}
}

func TestHeadersInspectionAndCommitTagFormatting(t *testing.T) {
	raw := []byte("tree 1111111111111111111111111111111111111111\n" +
		"parent 2222222222222222222222222222222222222222\n" +
		"author Ada <ada@example.com> 100 +0000\n" +
		"committer Ada <ada@example.com> 200 +0000\n" +
		"gpgsig -----BEGIN PGP SIGNATURE-----\n" +
		" \n" +
		" line2\n" +
		" -----END PGP SIGNATURE-----\n" +
		"\n" +
		"commit message\n")

	headers, body, hasSep, err := inspectHeaders(raw)
	if err != nil {
		t.Fatalf("inspectHeaders error: %v", err)
	}
	if !hasSep || string(body) != "commit message\n" {
		t.Fatalf("inspectHeaders body = %q, hasSep = %v", body, hasSep)
	}
	sigHdr, ok, err := selectUniqueHeader(headers, "gpgsig")
	if err != nil || !ok {
		t.Fatalf("selectUniqueHeader(gpgsig) = (%+v, %v, %v)", sigHdr, ok, err)
	}
	wantSig := "-----BEGIN PGP SIGNATURE-----\n\nline2\n-----END PGP SIGNATURE-----"
	if sigHdr.Value != wantSig {
		t.Fatalf("unfolded gpgsig = %q, want %q", sigHdr.Value, wantSig)
	}

	dupHeaders := []rawHeader{
		{Name: "author", Value: "first", Offset: 10},
		{Name: "author", Value: "second", Offset: 50},
	}
	if _, ok, err := selectUniqueHeader(dupHeaders, "author"); ok || !errors.Is(err, ErrDuplicateField) {
		t.Fatalf("selectUniqueHeader on duplicate = (%v, %v), want (false, ErrDuplicateField)", ok, err)
	}

	// Malformed header sections: unterminated line, orphan continuation, missing space.
	badHeaders := [][]byte{
		[]byte("tree 1111111111111111111111111111111111111111"),
		[]byte(" orphan-continuation\n\n"),
		[]byte("nospace\n\n"),
		[]byte(" \n\n"),
	}
	for _, bh := range badHeaders {
		_, _, hasSep, err := inspectHeaders(bh)
		if hasSep {
			t.Fatalf("inspectHeaders(%q) reported hasSep=true on error", bh)
		}
		assertMalformedObject(t, err, "header", 0)
	}

	// Header section with no message separator before EOF.
	noSep := []byte("tree 1111111111111111111111111111111111111111\n")
	hdrs, b, hasSep, err := inspectHeaders(noSep)
	if err != nil || hasSep || b != nil || len(hdrs) != 1 {
		t.Fatalf("inspectHeaders(noSep) = (%+v, %q, %v, %v)", hdrs, b, hasSep, err)
	}

	treeID, _ := ParseID(SHA1, "1111111111111111111111111111111111111111")
	parentID, _ := ParseID(SHA1, "2222222222222222222222222222222222222222")
	ident := Identity{Name: "Ada", Email: "ada@example.com", When: RecordedTime{Seconds: 1000, OffsetMinutes: 60}}
	hdrBytes, err := formatCommitHeader(
		SHA1,
		treeID,
		[]ID{parentID},
		ident,
		ident,
		"ISO-8859-1",
		[]Header{{Name: "custom", Value: "line1\nline2"}},
	)
	if err != nil || !bytes.Contains(hdrBytes, []byte("custom line1\n line2\n\n")) {
		t.Fatalf("formatCommitHeader = (%q, %v)", hdrBytes, err)
	}

	tagHdrBytes, err := formatTagHeader(
		SHA1,
		treeID,
		KindTree,
		"v1.0.0",
		&ident,
		[]Header{{Name: "x-tag", Value: "val"}},
	)
	if err != nil || !bytes.Contains(tagHdrBytes, []byte("x-tag val\n\n")) {
		t.Fatalf("formatTagHeader = (%q, %v)", tagHdrBytes, err)
	}
}

func FuzzInspectHeaders(f *testing.F) {
	f.Add([]byte("tree 1111111111111111111111111111111111111111\n\nbody"))
	f.Add([]byte("gpgsig line1\n line2\n\n"))
	f.Add([]byte("nospace\n\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		headers, _, _, err := inspectHeaders(data)
		if err != nil {
			if !errors.Is(err, ErrMalformedObject) {
				t.Fatalf("inspectHeaders error = %v, want ErrMalformedObject", err)
			}
			return
		}
		for _, h := range headers {
			if h.Name == "" || strings.IndexByte(h.Name, ' ') >= 0 || strings.IndexByte(h.Name, '\n') >= 0 {
				t.Fatalf("invalid parsed header name %q", h.Name)
			}
		}
	})
}

func TestWireValidationEdgeCases(t *testing.T) {
	id1, _ := ParseID(SHA1, "1111111111111111111111111111111111111111")
	id2, _ := ParseID(SHA1, "2222222222222222222222222222222222222222")
	sha256ID, _ := ParseID(SHA256, "473a0f4c3be8a93681a267e3b1e9a7dcda1185436fe141f7749120a303721813")
	nullSHA1, _ := SHA1.NullID()
	ident := Identity{Name: "A", Email: "a@b"}

	if gotIdent, err := interpretIdentity("Ada <a@b> 42   \t +1059", "author"); err != nil || gotIdent.When.Seconds != 42 || gotIdent.When.OffsetMinutes != 659 {
		t.Fatalf("interpretIdentity(spaces+tab,+1059) = (%+v, %v)", gotIdent, err)
	}
	if gotIdent, err := interpretIdentity("Ada <a@b>\t42\t+1059", "author"); err != nil || gotIdent.When.Seconds != 42 || gotIdent.When.OffsetMinutes != 659 {
		t.Fatalf("interpretIdentity(tabs-only,+1059) = (%+v, %v)", gotIdent, err)
	}
	for _, badIdentLine := range []string{
		"Ada <a@b> 0 +/000",
		"Ada <a@b> 0 +a000",
		"Ada <a@b> 0 +00/0",
		"Ada <a@b> 0 +00:0",
	} {
		if _, err := interpretIdentity(badIdentLine, "author"); err == nil {
			t.Fatalf("interpretIdentity(%q) expected error", badIdentLine)
		} else {
			assertMalformedObject(t, err, "author", 0)
		}
	}

	// interpretID edge cases: uppercase hex, wrong length, null ID.
	if _, err := interpretID(SHA1, strings.ToUpper("111111111111111111111111111111111111111a"), "tree"); err == nil {
		t.Fatal("interpretID(uppercase) expected error")
	} else {
		assertMalformedObject(t, err, "tree", 0)
	}
	if _, err := interpretID(SHA1, "1234", "tree"); err == nil {
		t.Fatal("interpretID(short) expected error")
	} else {
		assertMalformedObject(t, err, "tree", 0)
	}
	if _, err := interpretID(SHA1, nullSHA1.String(), "tree"); err == nil {
		t.Fatal("interpretID(null) expected error")
	} else {
		assertMalformedObject(t, err, "tree", 0)
	}

	// validateSingleLineValue & validateExtraHeaders.
	for _, badSingle := range []string{"", "a\x00b", "a\nb"} {
		assertMalformedObject(t, validateSingleLineValue(badSingle, "tag"), "tag", 0)
	}
	if err := validateSingleLineValue("ok", "tag"); err != nil {
		t.Fatalf("validateSingleLineValue(ok) = %v", err)
	}
	for _, tc := range []struct {
		name, val, wantCheck, wantSev string
	}{
		{"", "v", "unencodableHeader", "library"},
		{"a\x00b", "v", "unencodableHeader", "library"},
		{"a b", "v", "unencodableHeader", "library"},
		{"a\nb", "v", "unencodableHeader", "library"},
		{"x", "a\x00b", "nulInHeader", "fatal"},
		{"x", "trailing\n", "unencodableHeader", "library"},
		{"x", "crlf\r\nline2", "unencodableHeader", "library"},
	} {
		err := validateExtraHeaders([]Header{{Name: tc.name, Value: tc.val}}, isCommitReservedHeader)
		assertInvalidObject(t, err, tc.wantCheck, tc.name, tc.wantSev)
	}
	if err := validateExtraHeaders([]Header{{Name: "x", Value: "line1\n\nline3"}}, isCommitReservedHeader); err != nil {
		t.Fatalf("validateExtraHeaders(multi-line) = %v", err)
	}

	// formatCommitHeader error cases.
	if _, err := formatCommitHeader(FormatUnset, id1, nil, ident, ident, "", nil); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("formatCommitHeader(FormatUnset) = %v", err)
	}
	if _, err := formatCommitHeader(SHA1, sha256ID, nil, ident, ident, "", nil); !errors.Is(err, ErrFormatMismatch) {
		t.Fatalf("formatCommitHeader(tree mismatch) = %v", err)
	}
	if _, err := formatCommitHeader(SHA1, id1, []ID{sha256ID}, ident, ident, "", nil); !errors.Is(err, ErrFormatMismatch) {
		t.Fatalf("formatCommitHeader(parent mismatch) = %v", err)
	}
	_, err := formatCommitHeader(SHA1, ID{}, nil, ident, ident, "", nil)
	assertInvalidObject(t, err, "missingTree", "tree", "error")
	_, err = formatCommitHeader(SHA1, nullSHA1, nil, ident, ident, "", nil)
	assertInvalidObject(t, err, "badTreeSha1", "tree", "error")
	_, err = formatCommitHeader(SHA1, id1, []ID{nullSHA1}, ident, ident, "", nil)
	assertInvalidObject(t, err, "badParentSha1", "parent", "error")
	_, err = formatCommitHeader(SHA1, id1, []ID{id2, id2}, ident, ident, "", nil)
	assertInvalidObject(t, err, "duplicateParent", "parent", "library")
	_, err = formatCommitHeader(SHA1, id1, nil, Identity{Name: "bad<"}, ident, "", nil)
	assertInvalidObject(t, err, "unencodableIdentity", "author", "library")
	_, err = formatCommitHeader(SHA1, id1, nil, ident, Identity{Name: "bad<"}, "", nil)
	assertInvalidObject(t, err, "unencodableIdentity", "committer", "library")
	_, err = formatCommitHeader(SHA1, id1, nil, ident, ident, "utf\x008", nil)
	assertInvalidObject(t, err, "nulInHeader", "encoding", "fatal")
	_, err = formatCommitHeader(SHA1, id1, nil, ident, ident, " utf8 ", nil)
	assertInvalidObject(t, err, "unencodableHeader", "encoding", "library")
	_, err = formatCommitHeader(SHA1, id1, nil, ident, ident, "utf8\r", nil)
	assertInvalidObject(t, err, "unencodableHeader", "encoding", "library")
	for _, rName := range []string{"tree", "parent", "author", "committer", "encoding"} {
		_, err := formatCommitHeader(SHA1, id1, nil, ident, ident, "", []Header{{Name: rName, Value: "v"}})
		assertInvalidObject(t, err, "reservedHeader", rName, "library")
	}
	for _, sigName := range []string{"gpgsig", "gpgsig-sha256", "gpgsig-custom"} {
		if _, err := formatCommitHeader(SHA1, id1, nil, ident, ident, "", []Header{{Name: sigName, Value: "v"}}); err != nil {
			t.Fatalf("formatCommitHeader(%q) = %v, want nil", sigName, err)
		}
	}

	// formatTagHeader error cases.
	if _, err := formatTagHeader(FormatUnset, id1, KindCommit, "v1", nil, nil); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("formatTagHeader(FormatUnset) = %v", err)
	}
	if _, err := formatTagHeader(SHA1, sha256ID, KindCommit, "v1", nil, nil); !errors.Is(err, ErrFormatMismatch) {
		t.Fatalf("formatTagHeader(mismatch) = %v", err)
	}
	_, err = formatTagHeader(SHA1, ID{}, KindCommit, "v1", nil, nil)
	assertInvalidObject(t, err, "missingObject", "object", "error")
	_, err = formatTagHeader(SHA1, nullSHA1, KindCommit, "v1", nil, nil)
	assertInvalidObject(t, err, "badObjectSha1", "object", "error")
	_, err = formatTagHeader(SHA1, id1, KindInvalid, "v1", nil, nil)
	assertInvalidObject(t, err, "badType", "type", "error")
	_, err = formatTagHeader(SHA1, id1, KindCommit, "", nil, nil)
	assertInvalidObject(t, err, "missingTagEntry", "tag", "error")
	_, err = formatTagHeader(SHA1, id1, KindCommit, "v1\x00", nil, nil)
	assertInvalidObject(t, err, "nulInHeader", "tag", "fatal")
	_, err = formatTagHeader(SHA1, id1, KindCommit, "v1\n", nil, nil)
	assertInvalidObject(t, err, "badTagName", "tag", "info")
	_, err = formatTagHeader(SHA1, id1, KindCommit, "v1\r", nil, nil)
	assertInvalidObject(t, err, "badTagName", "tag", "info")
	_, err = formatTagHeader(SHA1, id1, KindCommit, "v1", &Identity{Name: "bad<"}, nil)
	assertInvalidObject(t, err, "unencodableIdentity", "tagger", "library")
	for _, rName := range []string{"object", "type", "tag", "tagger"} {
		_, err := formatTagHeader(SHA1, id1, KindCommit, "v1", nil, []Header{{Name: rName, Value: "v"}})
		assertInvalidObject(t, err, "reservedHeader", rName, "library")
	}
	for _, sigName := range []string{"gpgsig", "gpgsig-sha256", "gpgsig-custom"} {
		if _, err := formatTagHeader(SHA1, id1, KindCommit, "v1", nil, []Header{{Name: sigName, Value: "v"}}); err != nil {
			t.Fatalf("formatTagHeader(%q) = %v, want nil", sigName, err)
		}
	}
}

func TestInspectHeadersAndFormatHeaderDefensiveImmutability(t *testing.T) {
	t.Parallel()

	folded := FormatHeader("gpgsig", "line1\nline2\n")
	if folded != "gpgsig line1\n line2\n \n" {
		t.Fatalf("FormatHeader = %q", folded)
	}

	raw := make([]byte, 0, 256)
	raw = append(raw, ("tree 1111111111111111111111111111111111111111\n" + folded + "\nbody-bytes\n")...)
	snapshot := bytes.Clone(raw)

	hdrs, body, hasSep, err := InspectHeaders(raw)
	if err != nil || !hasSep || len(hdrs) != 2 {
		t.Fatalf("InspectHeaders = (%+v, %q, %v, %v)", hdrs, body, hasSep, err)
	}
	if hdrs[0].Name != "tree" || hdrs[1].Name != "gpgsig" || hdrs[1].Value != "line1\nline2\n" || hdrs[1].Offset != 46 {
		t.Fatalf("unexpected unfolded headers: %+v", hdrs)
	}
	if string(body) != "body-bytes\n" {
		t.Fatalf("body = %q, want %q", body, "body-bytes\n")
	}
	// Mutating and appending to returned body must never mutate caller buffer raw.
	body[0] = 'X'
	_ = append(body, "OVERWRITE"...)
	if !bytes.Equal(raw, snapshot) {
		t.Fatalf("InspectHeaders returned body slice aliasing input buffer: got %q, want %q", raw, snapshot)
	}

	// Header-only buffer without blank separator line returns hasSeparator=false and nil body.
	noSepHdrs, noSepBody, noSep, err := InspectHeaders([]byte(folded))
	if err != nil || noSep || noSepBody != nil || len(noSepHdrs) != 1 || noSepHdrs[0].Value != "line1\nline2\n" {
		t.Fatalf("InspectHeaders(noSep) = (%+v, %v, %v, %v)", noSepHdrs, noSepBody, noSep, err)
	}

	// Malformed header lines fail with *MalformedObjectError.
	for _, bad := range [][]byte{
		[]byte("unterminated"),
		[]byte(" leading-continuation\n"),
		[]byte("nospace\n"),
	} {
		if _, _, _, err := InspectHeaders(bad); !errors.Is(err, ErrMalformedObject) {
			t.Fatalf("InspectHeaders(%q) = %v, want ErrMalformedObject", bad, err)
		}
	}
}

type (
	stubPtrReader      struct{ tag int }
	stubSliceReader    []int
	stubDynReader      struct{ v any }
	selfRefCycleReader struct{}
)

func (r *stubPtrReader) Object(_ context.Context, id ID) (Object, error) {
	return nil, &MissingObjectError{ID: id}
}
func (r stubSliceReader) Object(_ context.Context, id ID) (Object, error) {
	return nil, &MissingObjectError{ID: id}
}
func (r stubDynReader) Object(_ context.Context, id ID) (Object, error) {
	return nil, &MissingObjectError{ID: id}
}
func (r *selfRefCycleReader) Object(_ context.Context, id ID) (Object, error) {
	return NewLazyObject(id, KindBlob, nil, r)
}

func TestBindReaderIdentityReuseAndDynamicComparability(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	r1 := &stubPtrReader{tag: 1}
	r2 := &stubPtrReader{tag: 2}

	bl, err := NewBlob(ctx, SHA1, NewStringContent("hello\n"))
	if err != nil {
		t.Fatal(err)
	}
	ent, err := NewEntry("hello.txt", ModeRegular, bl)
	if err != nil {
		t.Fatal(err)
	}
	subID, err := ParseID(SHA1, "2222222222222222222222222222222222222222")
	if err != nil {
		t.Fatal(err)
	}
	gitlinkEnt, err := NewGitlink(SHA1, "sub", subID)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := NewTree(ctx, SHA1, []Entry{ent, gitlinkEnt})
	if err != nil {
		t.Fatal(err)
	}
	ident := Identity{
		Name:  "Tester",
		Email: "tester@example.com",
		When:  RecordedTime{Seconds: 1700000000},
	}
	cm, err := NewCommit(ctx, SHA1, CommitSpec{
		Tree:      tr,
		Author:    ident,
		Committer: ident,
		Message:   NewStringContent("msg\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	tg, err := NewTag(ctx, SHA1, TagSpec{
		Target:  cm,
		Name:    "v1",
		Tagger:  opt.Of(ident),
		Message: NewStringContent("tag\n"),
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, orig := range []Object{bl, tr, cm, tg} {
		b1 := BindReader(orig, r1)
		b1Again := BindReader(b1, r1)
		if b1Again != b1 {
			t.Fatalf("BindReader(%s, same r1) allocated distinct wrapper", orig.Kind())
		}
		b2 := BindReader(b1, r2)
		if b2 == b1 || BoundReader(b2) != r2 || BoundReader(b1) != r1 {
			t.Fatalf("BindReader(%s, r2) failed to isolate reader binding", orig.Kind())
		}

		// Uncomparable slice and dynamic-any struct Readers must never panic and never conflate distinct instances.
		bs1 := BindReader(orig, stubSliceReader{1})
		bs2 := BindReader(bs1, stubSliceReader{2})
		if bs2 == bs1 {
			t.Fatalf("BindReader(%s, sliceReader) conflated uncomparable readers", orig.Kind())
		}
		bd1 := BindReader(orig, stubDynReader{v: []int{1}})
		bd2 := BindReader(bd1, stubDynReader{v: []int{2}})
		if bd2 == bd1 {
			t.Fatalf("BindReader(%s, dynReader) conflated uncomparable struct readers", orig.Kind())
		}
	}

	// Wire-decoded tree entries reuse immutable entry wrappers when already bound to t.reader.
	rc, err := tr.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rawTree, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatal(err)
	}
	wireTreeObj, err := NewLazyObject(tr.ID(), KindTree, NewBytesContent(rawTree), r1)
	if err != nil {
		t.Fatal(err)
	}
	boundWireTree := wireTreeObj.(Tree)
	ents1, err := boundWireTree.Entries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ents2, err := boundWireTree.Entries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents1) != 2 || ents1[0] != ents2[0] || ents1[1] != ents2[1] {
		t.Fatalf("wire tree Entries did not reuse entry instances across calls")
	}
	// Mutating returned slices (both initial and cached calls, on wire and spec trees) must not corrupt cached entries.
	ents1[0] = ents1[1]
	ents2[0] = ents2[1]
	ents3, err := boundWireTree.Entries(ctx)
	if err != nil || ents3[0].Name() != "hello.txt" {
		t.Fatalf("mutating returned Entries slice corrupted cached wireEntries: %v", ents3)
	}
	boundSpecTree := BindReader(tr, r1).(Tree)
	specEnts1, err := boundSpecTree.Entries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	specEnts2, err := boundSpecTree.Entries(ctx)
	if err != nil || len(specEnts2) != 2 || specEnts1[0] != specEnts2[0] {
		t.Fatalf("spec tree Entries did not reuse bound entries: %v", err)
	}
	specEnts1[0] = specEnts1[1]
	specEnts2[0] = specEnts2[1]
	specEnts3, err := boundSpecTree.Entries(ctx)
	if err != nil || specEnts3[0].Name() != "hello.txt" {
		t.Fatalf("mutating returned spec Entries slice corrupted cached boundEntries: %v", specEnts3)
	}

	// A buggy Reader returning an unmaterialized lazy Object bound to itself fails cleanly with ErrNotFound rather than recursing infinitely.
	cycleReader := &selfRefCycleReader{}
	cycleObj, err := NewLazyObject(bl.ID(), KindBlob, nil, cycleReader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cycleObj.Open(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("self-referential lazy Open = %v, want ErrNotFound", err)
	}
}

type countingOpenContent struct {
	data  []byte
	opens int
}

func (c *countingOpenContent) Size(context.Context) (uint64, error) {
	return uint64(len(c.data)), nil
}

func (c *countingOpenContent) Open(context.Context) (io.ReadCloser, error) {
	c.opens++
	return io.NopCloser(bytes.NewReader(c.data)), nil
}

type wireTestMapReader struct {
	objs map[ID]Object
}

func (r *wireTestMapReader) Object(_ context.Context, id ID) (Object, error) {
	if o, ok := r.objs[id]; ok {
		return o, nil
	}
	return nil, &MissingObjectError{ID: id}
}

func TestLinkCommitParentsAndHeaderCacheSharing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	b, _ := NewBlob(ctx, SHA1, NewStringContent("v\n"))
	e, _ := NewEntry("f.txt", ModeRegular, b)
	tr, _ := NewTree(ctx, SHA1, []Entry{e})
	sig := Identity{Name: "A", Email: "a@example.com", When: RecordedTime{Seconds: 1700000000}}
	c0, _ := NewCommit(ctx, SHA1, CommitSpec{Tree: tr, Author: sig, Committer: sig, Message: NewStringContent("c0\n")})
	c1Spec, _ := NewCommit(ctx, SHA1, CommitSpec{Tree: tr, Parents: []Commit{c0}, Author: sig, Committer: sig, Message: NewStringContent("c1\n")})
	c1Raw, _ := ReadAll(ctx, c1Spec)

	cnt := &countingOpenContent{data: c1Raw}
	c1WireObj, _ := NewLazyObject(c1Spec.ID(), KindCommit, cnt, nil)

	// 1. Store holding wire-backed commit without reader: link commit binds returned parents to store and opens content only once across Parents + Author + Committer + Tree + Message.
	wireStore := &wireTestMapReader{objs: map[ID]Object{
		c1Spec.ID(): c1WireObj,
		c0.ID():     c0,
	}}
	linkWireObj, _ := NewLazyObject(c1Spec.ID(), KindCommit, nil, wireStore)
	linkWire := linkWireObj.(Commit)
	ps, err := linkWire.Parents(ctx)
	if err != nil || len(ps) != 1 || ps[0].ID() != c0.ID() {
		t.Fatalf("linkWire.Parents = (%v, %v), want [%s]", ps, err, c0.ID())
	}
	if _, err := ps[0].Author(ctx); err != nil {
		t.Fatalf("parent resolved through bound wireStore failed Author: %v", err)
	}
	if _, err := linkWire.Author(ctx); err != nil {
		t.Fatalf("linkWire.Author: %v", err)
	}
	if _, err := linkWire.Committer(ctx); err != nil {
		t.Fatalf("linkWire.Committer: %v", err)
	}
	if _, err := linkWire.Tree(ctx); err != nil {
		t.Fatalf("linkWire.Tree: %v", err)
	}
	msg, err := linkWire.Message(ctx)
	if err != nil {
		t.Fatalf("linkWire.Message: %v", err)
	}
	msgRC, err := msg.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rawMsg, err := io.ReadAll(msgRC)
	_ = msgRC.Close()
	if err != nil || string(rawMsg) != "c1\n" {
		t.Fatalf("linkWire.Message bytes = (%q, %v)", rawMsg, err)
	}
	if cnt.opens != 1 {
		t.Fatalf("expected 1 backing Open across Parents+Author+Committer+Tree+Message, got %d", cnt.opens)
	}

	// Second link commit over the same persistent wire object reuses cached headers with 0 additional Opens!
	linkWireObj2, _ := NewLazyObject(c1Spec.ID(), KindCommit, nil, wireStore)
	if ps2, err := linkWireObj2.(Commit).Parents(ctx); err != nil || len(ps2) != 1 || cnt.opens != 1 {
		t.Fatalf("second link Parents = (%v, %v), opens=%d", ps2, err, cnt.opens)
	}

	// 2. Store holding spec-built NewCommit (`hasParents == true`): link commit binds returned parent to specStore!
	specStore := &wireTestMapReader{objs: map[ID]Object{
		c1Spec.ID(): c1Spec,
		tr.ID():     tr,
	}}
	linkSpecObj, _ := NewLazyObject(c1Spec.ID(), KindCommit, nil, specStore)
	psSpec, err := linkSpecObj.(Commit).Parents(ctx)
	if err != nil || len(psSpec) != 1 || BoundReader(psSpec[0]) == nil {
		t.Fatalf("linkSpec.Parents did not bind parent to specStore: (%v, %v)", psSpec, err)
	}
}
