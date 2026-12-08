package object_test

import (
	"context"
	"errors"
	"fmt"
	"github.com/greatliontech/git-go/lib/opt"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"pgregory.net/rapid"
)

func assertMalformedObject(t *testing.T, err error, wantField string, wantOffset uint64) {
	t.Helper()
	var mal *object.MalformedObjectError
	if !errors.Is(err, object.ErrMalformedObject) || !errors.As(err, &mal) {
		t.Fatalf("got %v, want *object.MalformedObjectError", err)
	}
	if mal.Field != wantField || mal.Offset != wantOffset {
		t.Fatalf("MalformedObjectError = %+v, want field=%q offset=%d", mal, wantField, wantOffset)
	}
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

func TestReadLinksAndLinks(t *testing.T) {
	ctx := context.Background()
	id1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	id2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	id3, _ := object.ParseID(object.SHA1, "3333333333333333333333333333333333333333")
	raw1 := id1.RawBytes()
	raw2 := id2.RawBytes()
	raw3 := id3.RawBytes()

	links, err := object.ReadLinks(object.SHA1, object.KindBlob, []byte("not a tree or commit\x00"))
	if err != nil || len(links) != 0 {
		t.Fatalf("ReadLinks(KindBlob) = (%+v, %v), want (nil, nil)", links, err)
	}
	if _, err := object.ReadLinks(object.FormatUnset, object.KindBlob, nil); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("ReadLinks(FormatUnset) = %v, want ErrInvalidID", err)
	}
	if _, err := object.ReadLinks(object.SHA1, object.KindInvalid, nil); !errors.Is(err, object.ErrInvalidKind) {
		t.Fatalf("ReadLinks(KindInvalid) = %v, want ErrInvalidKind", err)
	}

	var treePayload []byte
	treePayload = append(treePayload, "100664 reg\x00"...)
	treePayload = append(treePayload, raw1...)
	treePayload = append(treePayload, "100744 exe\x00"...)
	treePayload = append(treePayload, raw2...)
	treePayload = append(treePayload, "040000 sub\x00"...)
	treePayload = append(treePayload, raw3...)
	treePayload = append(treePayload, "160000 mod\x00"...)
	treePayload = append(treePayload, raw1...)

	treeLinks, err := object.ReadLinks(object.SHA1, object.KindTree, treePayload)
	if err != nil {
		t.Fatalf("ReadLinks(KindTree) error: %v", err)
	}
	wantTreeLinks := []object.Link{
		{ID: id1, ExpectedKind: object.KindBlob},
		{ID: id2, ExpectedKind: object.KindBlob},
		{ID: id3, ExpectedKind: object.KindTree},
	}
	if !slices.Equal(treeLinks, wantTreeLinks) {
		t.Fatalf("ReadLinks(KindTree) = %+v, want %+v", treeLinks, wantTreeLinks)
	}

	lazyTreeObj, _ := object.NewLazyObject(id1, object.KindTree, object.NewBytesContent(treePayload), nil)
	if objLinks, err := object.Links(ctx, lazyTreeObj); err != nil || !slices.Equal(objLinks, wantTreeLinks) {
		t.Fatalf("object.Links(lazyTreeObj) = (%+v, %v)", objLinks, err)
	}
	assertPanics(t, func() { _, _ = object.Links(ctx, nil) })

	badLazyTree, _ := object.NewLazyObject(id1, object.KindTree, object.NewStringContent("100644"), nil)
	_, badLinkErr := object.Links(ctx, badLazyTree)
	var mal *object.MalformedObjectError
	if !errors.As(badLinkErr, &mal) || mal.ID != id1 {
		t.Fatalf("Links(badLazyTree) = %+v, want MalformedObjectError with ID=%s", badLinkErr, id1)
	}

	commitPayload := []byte(
		"tree " + strings.ToUpper(id1.String()) + "\n" +
			"parent " + id2.String() + "\n" +
			"parent " + id2.String() + "\n" +
			"author Ada <ada@example.com> 111 +0000\n" +
			"parent " + id3.String() + "\n" +
			"committer Ada <ada@example.com> 222 +0000\n\nbody\n")
	commitLinks, err := object.ReadLinks(object.SHA1, object.KindCommit, commitPayload)
	if err != nil {
		t.Fatalf("ReadLinks(KindCommit) error: %v", err)
	}
	wantCommitLinks := []object.Link{
		{ID: id1, ExpectedKind: object.KindTree},
		{ID: id2, ExpectedKind: object.KindCommit},
		{ID: id2, ExpectedKind: object.KindCommit},
	}
	if !slices.Equal(commitLinks, wantCommitLinks) {
		t.Fatalf("ReadLinks(KindCommit) = %+v, want %+v", commitLinks, wantCommitLinks)
	}

	trailingParentNoLF := []byte(
		"tree " + id1.String() + "\n" +
			"parent " + id2.String())
	if _, err := object.ReadLinks(object.SHA1, object.KindCommit, trailingParentNoLF); err == nil {
		t.Fatalf("ReadLinks(trailingParentNoLF) unexpectedly succeeded")
	} else {
		assertMalformedObject(t, err, "parent", 46)
	}

	tagPayload := []byte(
		"object " + id1.String() + "\n" +
			"type commit\n" +
			"tag v1\n")
	tagLinks, err := object.ReadLinks(object.SHA1, object.KindTag, tagPayload)
	if err != nil || !slices.Equal(tagLinks, []object.Link{{ID: id1, ExpectedKind: object.KindCommit}}) {
		t.Fatalf("ReadLinks(KindTag) = (%+v, %v)", tagLinks, err)
	}
	// Minimal 1-byte-name tag (len == hexSize + 23) and empty-name framed tag are accepted cleanly.
	minNamedTag := []byte("object " + id1.String() + "\ntype tag\ntag a\n")
	if links, err := object.ReadLinks(object.SHA1, object.KindTag, minNamedTag); err != nil || !slices.Equal(links, []object.Link{{ID: id1, ExpectedKind: object.KindTag}}) {
		t.Fatalf("ReadLinks(minNamedTag len=%d) = (%+v, %v)", len(minNamedTag), links, err)
	}
	minEmptyTag := []byte("object " + id1.String() + "\ntype blob\ntag \n")
	if links, err := object.ReadLinks(object.SHA1, object.KindTag, minEmptyTag); err != nil || !slices.Equal(links, []object.Link{{ID: id1, ExpectedKind: object.KindBlob}}) {
		t.Fatalf("ReadLinks(minEmptyTag len=%d) = (%+v, %v)", len(minEmptyTag), links, err)
	}

	for _, tc := range []struct {
		data      []byte
		wantField string
	}{
		{append([]byte(" a\x00"), raw1...), "mode"},
		{append([]byte("100648 a\x00"), raw1...), "mode"},
		{append([]byte("10064/ a\x00"), raw1...), "mode"},
		{append([]byte("100644 \x00"), raw1...), "name"},
		{append([]byte("bad\x00name "), raw1...), "mode"},
	} {
		_, err = object.ReadLinks(object.SHA1, object.KindTree, tc.data)
		assertMalformedObject(t, err, tc.wantField, 0)
	}

	for _, tc := range []struct {
		data       []byte
		wantField  string
		wantOffset uint64
	}{
		{[]byte("tree " + id1.String()), "tree", 0},
		{[]byte("xxxx " + id1.String() + "\nx"), "tree", 0},
		{[]byte("tree " + strings.Repeat("z", 40) + "\nx"), "tree", 0},
		{[]byte("tree " + id1.String() + "Xx"), "tree", 0},
		{[]byte("tree " + id1.String() + "\nparent bad\n\nmsg\n"), "parent", 46},
		{[]byte("tree " + id1.String() + "\nparent " + id2.String()[:39]), "parent", 46},
		{[]byte("tree " + id1.String() + "\nparent " + id2.String() + "Xx"), "parent", 46},
		{[]byte("tree " + id1.String() + "\nparent " + strings.Repeat("z", 40) + "\nx"), "parent", 46},
	} {
		_, err := object.ReadLinks(object.SHA1, object.KindCommit, tc.data)
		assertMalformedObject(t, err, tc.wantField, tc.wantOffset)
	}
	if links, err := object.ReadLinks(object.SHA1, object.KindCommit, []byte("tree "+id1.String()+"\n")); err != nil || !slices.Equal(links, []object.Link{{ID: id1, ExpectedKind: object.KindTree}}) {
		t.Fatalf("ReadLinks(min commit) = (%+v, %v)", links, err)
	}
	if links, err := object.ReadLinks(object.SHA1, object.KindCommit, []byte("tree "+id1.String()+"\nparent "+id2.String()+"\n")); err != nil || len(links) != 2 {
		t.Fatalf("ReadLinks(min parent commit) = (%+v, %v)", links, err)
	}

	for _, tc := range []struct {
		data       []byte
		wantField  string
		wantOffset uint64
	}{
		{[]byte("object " + id1.String()), "object", 0},
		{[]byte("xxxxct " + id1.String() + "\ntype blob\ntag v1\n"), "object", 0},
		{[]byte("object " + strings.Repeat("z", 40) + "\ntype blob\ntag v1\n"), "object", 0},
		{[]byte("object " + id1.String() + "Xtype blob\ntag v1\n"), "object", 0},
		{[]byte("object " + id1.String() + "\n"), "type", 48},
		{[]byte("object " + id1.String() + "\nxxxx blob\ntag v1\n"), "type", 48},
		{[]byte("object " + id1.String() + "\ntype no-lf-anywhere-at-all"), "type", 48},
		{[]byte("object " + id1.String() + "\ntype blob\x00ignored\ntag v1\n"), "type", 48},
		{[]byte("object " + id1.String() + "\ntype blob\x00" + strings.Repeat("x", 15) + "\ntag v1\n"), "type", 48},
		{[]byte("object " + id1.String() + "\ntype unknown\ntag v1\n"), "type", 48},
		{[]byte("object " + id1.String() + "\ntype " + strings.Repeat("x", 25) + "\ntag v1\n"), "type", 48},
		{[]byte("object " + id1.String() + "\ntype blob\nxxxx v1\n"), "tag", 58},
		{[]byte("object " + id1.String() + "\ntype blob\ntag v1-no-lf"), "tag", 58},
	} {
		_, err := object.ReadLinks(object.SHA1, object.KindTag, tc.data)
		assertMalformedObject(t, err, tc.wantField, tc.wantOffset)
	}

	firstRec := append([]byte("100644 a\x00"), raw1...)
	recOffset := uint64(len(firstRec))
	for _, tc := range []struct {
		second    []byte
		wantField string
	}{
		{[]byte("100644"), "mode"},
		{[]byte("100644 no-nul"), "name"},
		{[]byte("100644 b\x00123"), "id"},
	} {
		data := append(slices.Clone(firstRec), tc.second...)
		_, err := object.ReadLinks(object.SHA1, object.KindTree, data)
		assertMalformedObject(t, err, tc.wantField, recOffset)
	}

	subBeforeReg := append(append([]byte("160000 mod\x00"), raw1...), append([]byte("100644 reg\x00"), id2.RawBytes()...)...)
	if subLinks, err := object.ReadLinks(object.SHA1, object.KindTree, subBeforeReg); err != nil || !slices.Equal(subLinks, []object.Link{{ID: id2, ExpectedKind: object.KindBlob}}) {
		t.Fatalf("ReadLinks(subBeforeReg) = (%+v, %v)", subLinks, err)
	}

	if tagLinks, err := object.ReadLinks(object.SHA1, object.KindTag, []byte("object "+id1.String()+"\ntype blob\ntag \nx")); err != nil || !slices.Equal(tagLinks, []object.Link{{ID: id1, ExpectedKind: object.KindBlob}}) {
		t.Fatalf("ReadLinks(tag \\nx) = (%+v, %v)", tagLinks, err)
	}
}

func TestReadLinksRapidRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ident := object.Identity{
		Name:  "Ada Lovelace",
		Email: "ada@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}

	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		b1, err := object.NewBlob(ctx, format, object.NewBytesContent(rapid.SliceOfN(rapid.Byte(), 0, 24).Draw(rt, "b1")))
		if err != nil {
			rt.Fatal(err)
		}
		b2, err := object.NewBlob(ctx, format, object.NewBytesContent(rapid.SliceOfN(rapid.Byte(), 0, 24).Draw(rt, "b2")))
		if err != nil {
			rt.Fatal(err)
		}
		rawGitlink := make([]byte, format.RawSize())
		rawGitlink[0] = 0x55
		gid, err := object.IDFromRawBytes(format, rawGitlink)
		if err != nil {
			rt.Fatal(err)
		}
		ge, err := object.NewGitlink(format, "submod", gid)
		if err != nil {
			rt.Fatal(err)
		}
		tr, err := object.ModifyTree(ctx, format, nil,
			object.MustNewTreeEdit("a.txt", object.ModeRegular, b1),
			object.MustNewTreeEdit("dir/b.sh", object.ModeExecutable, b2),
			object.TreeEdit{Path: "submod", Entry: ge},
		)
		if err != nil {
			rt.Fatal(err)
		}
		treeLinks, err := object.Links(ctx, tr)
		if err != nil {
			rt.Fatalf("Links(tr): %v", err)
		}
		if len(treeLinks) != 2 {
			rt.Fatalf("Links(tr) = %+v, want 2 links (gitlink omitted)", treeLinks)
		}

		p1, err := object.NewCommit(ctx, format, object.CommitSpec{
			Tree:      tr,
			Author:    ident,
			Committer: ident,
			Message:   object.NewStringContent("p1\n"),
		})
		if err != nil {
			rt.Fatal(err)
		}
		cm, err := object.NewCommit(ctx, format, object.CommitSpec{
			Tree:      tr,
			Parents:   []object.Commit{p1},
			Author:    ident,
			Committer: ident,
			Message:   object.NewStringContent(fmt.Sprintf("commit-%d\n", rapid.IntRange(0, 100).Draw(rt, "n"))),
		})
		if err != nil {
			rt.Fatal(err)
		}
		cmLinks, err := object.Links(ctx, cm)
		if err != nil || !slices.Equal(cmLinks, []object.Link{
			{ID: tr.ID(), ExpectedKind: object.KindTree},
			{ID: p1.ID(), ExpectedKind: object.KindCommit},
		}) {
			rt.Fatalf("Links(cm) = (%+v, %v)", cmLinks, err)
		}

		tg, err := object.NewTag(ctx, format, object.TagSpec{
			Target:  cm,
			Name:    "v1",
			Tagger:  opt.Of(ident),
			Message: object.NewStringContent("tag\n"),
		})
		if err != nil {
			rt.Fatal(err)
		}
		tgLinks, err := object.Links(ctx, tg)
		if err != nil || !slices.Equal(tgLinks, []object.Link{{ID: cm.ID(), ExpectedKind: object.KindCommit}}) {
			rt.Fatalf("Links(tg) = (%+v, %v)", tgLinks, err)
		}
	})
}

func FuzzReadLinks(f *testing.F) {
	f.Add(uint8(object.SHA1), uint8(object.KindCommit), []byte("tree 1111111111111111111111111111111111111111\n\n"))
	f.Add(uint8(object.SHA1), uint8(object.KindTag), []byte("object 1111111111111111111111111111111111111111\ntype blob\ntag v1\n"))
	f.Add(uint8(object.SHA1), uint8(object.KindTree), []byte("100644 a\x0012345678901234567890"))
	f.Fuzz(func(t *testing.T, formatRaw uint8, kindRaw uint8, data []byte) {
		format := object.Format(formatRaw)
		kind := object.Kind(kindRaw)
		links, err := object.ReadLinks(format, kind, data)
		if !format.Valid() {
			if !errors.Is(err, object.ErrInvalidID) {
				t.Fatalf("ReadLinks invalid format = %v, want ErrInvalidID", err)
			}
			return
		}
		if !kind.Valid() {
			if !errors.Is(err, object.ErrInvalidKind) {
				t.Fatalf("ReadLinks invalid kind = %v, want ErrInvalidKind", err)
			}
			return
		}
		if err != nil {
			if !errors.Is(err, object.ErrMalformedObject) {
				t.Fatalf("ReadLinks error = %v, want ErrMalformedObject", err)
			}
			if links != nil {
				t.Fatalf("ReadLinks returned partial links on error: %+v", links)
			}
			return
		}
		for _, l := range links {
			if l.ID.Format() != format || !l.ExpectedKind.Valid() {
				t.Fatalf("invalid Link: %+v", l)
			}
		}
	})
}
