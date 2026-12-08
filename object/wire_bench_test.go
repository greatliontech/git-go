package object

import (
	"context"
	"fmt"
	"testing"
)

var (
	benchWireBytesSink []byte
	benchWireIDSink    ID
	benchWireIdentSink Identity
)

//gofresh:pure
func BenchmarkTreeWire(b *testing.B) {
	id, err := ParseID(SHA1, "1111111111111111111111111111111111111111")
	if err != nil {
		b.Fatal(err)
	}
	entries := make([]rawTreeEntry, 32)
	for i := range entries {
		mode := ModeRegular
		if i%4 == 0 {
			mode = ModeDir
		}
		entries[i] = rawTreeEntry{
			Mode: mode,
			Name: fmt.Sprintf("entry-%02d.go", i),
			ID:   id,
		}
	}
	encoded, err := encodeTree(SHA1, entries)
	if err != nil {
		b.Fatal(err)
	}

	b.Run("EncodeTree32", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(encoded)))
		for b.Loop() {
			raw, err := encodeTree(SHA1, entries)
			if err != nil || len(raw) == 0 {
				b.Fatal(err)
			}
			benchWireBytesSink = raw
		}
	})

	b.Run("ScanRawTreeFrames32", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(encoded)))
		for b.Loop() {
			count := 0
			err := scanRawTreeFrames(SHA1, encoded, func(_ uint64, _, _ string, id ID) error {
				count++
				benchWireIDSink = id
				return nil
			})
			if err != nil || count != len(entries) {
				b.Fatal(err)
			}
		}
	})
}

//gofresh:pure
func BenchmarkCommitTagWire(b *testing.B) {
	treeID, err := ParseID(SHA1, "1111111111111111111111111111111111111111")
	if err != nil {
		b.Fatal(err)
	}
	parentID, err := ParseID(SHA1, "2222222222222222222222222222222222222222")
	if err != nil {
		b.Fatal(err)
	}
	ident := Identity{
		Name:  "Ada Lovelace",
		Email: "ada@example.com",
		When:  RecordedTime{Seconds: 1700000000, OffsetMinutes: 120},
	}
	commitHdrBytes, err := formatCommitHeader(
		SHA1,
		treeID,
		[]ID{parentID},
		ident,
		ident,
		"UTF-8",
		[]Header{{Name: "x-extra", Value: "line1\nline2"}},
	)
	if err != nil {
		b.Fatal(err)
	}
	commitBytes := append(append([]byte(nil), commitHdrBytes...), "commit message body\n"...)

	b.Run("InspectAndParseCommit", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(commitHdrBytes)))
		for b.Loop() {
			hdrs, _, _, err := inspectHeaders(commitBytes)
			if err != nil {
				b.Fatal(err)
			}
			hdr, ok, err := selectUniqueHeader(hdrs, "tree")
			if err != nil || !ok {
				b.Fatal(err)
			}
			tid, err := interpretID(SHA1, hdr.Value, "tree")
			if err != nil || tid != treeID {
				b.Fatal(err)
			}
			authorHdr, ok, err := selectUniqueHeader(hdrs, "author")
			if err != nil || !ok {
				b.Fatal(err)
			}
			parsedAuthor, err := interpretIdentity(authorHdr.Value, "author")
			if err != nil {
				b.Fatal(err)
			}
			benchWireIDSink = tid
			benchWireIdentSink = parsedAuthor
		}
	})

	tagHdrBytes, err := formatTagHeader(SHA1, parentID, KindCommit, "v1.2.3", &ident, nil)
	if err != nil {
		b.Fatal(err)
	}
	tagBytes := append(append([]byte(nil), tagHdrBytes...), "annotated tag body\n"...)

	b.Run("InspectAndParseTag", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(tagHdrBytes)))
		for b.Loop() {
			hdrs, _, _, err := inspectHeaders(tagBytes)
			if err != nil {
				b.Fatal(err)
			}
			objHdr, ok, err := selectUniqueHeader(hdrs, "object")
			if err != nil || !ok {
				b.Fatal(err)
			}
			oid, err := interpretID(SHA1, objHdr.Value, "object")
			if err != nil || oid != parentID {
				b.Fatal(err)
			}
			taggerHdr, ok, err := selectUniqueHeader(hdrs, "tagger")
			if err != nil || !ok {
				b.Fatal(err)
			}
			parsedTagger, err := interpretIdentity(taggerHdr.Value, "tagger")
			if err != nil {
				b.Fatal(err)
			}
			benchWireIDSink = oid
			benchWireIdentSink = parsedTagger
		}
	})
}

type rawLazyRecord struct {
	kind Kind
	raw  []byte
}

type benchReader struct {
	objs map[ID]rawLazyRecord
}

func (r *benchReader) Format() Format { return SHA1 }

func (r *benchReader) Object(_ context.Context, id ID) (Object, error) {
	rec, ok := r.objs[id]
	if !ok {
		return nil, &MissingObjectError{ID: id}
	}
	return NewLazyObject(id, rec.kind, NewBytesContent(rec.raw), r)
}

//gofresh:pure
func BenchmarkLazyNavigation(b *testing.B) {
	ctx := context.Background()
	ident := Identity{
		Name:  "Ada Lovelace",
		Email: "ada@example.com",
		When:  RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}

	br := &benchReader{objs: make(map[ID]rawLazyRecord, 36)}
	entries := make([]Entry, 32)
	var targetBlobBytes []byte
	for i := range entries {
		blob, err := NewBlob(ctx, SHA1, NewStringContent(fmt.Sprintf("verified file payload %02d\n", i)))
		if err != nil {
			b.Fatal(err)
		}
		rawBlob, err := ReadAll(ctx, blob)
		if err != nil {
			b.Fatal(err)
		}
		br.objs[blob.ID()] = rawLazyRecord{kind: KindBlob, raw: rawBlob}
		if i == 16 {
			targetBlobBytes = rawBlob
		}
		entry, err := NewEntry(fmt.Sprintf("file_%02d.txt", i), ModeRegular, blob)
		if err != nil {
			b.Fatal(err)
		}
		entries[i] = entry
	}
	tree, err := NewTree(ctx, SHA1, entries)
	if err != nil {
		b.Fatal(err)
	}
	treeBytes, err := ReadAll(ctx, tree)
	if err != nil {
		b.Fatal(err)
	}
	br.objs[tree.ID()] = rawLazyRecord{kind: KindTree, raw: treeBytes}

	commit, err := NewCommit(ctx, SHA1, CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   NewStringContent("commit msg\n"),
	})
	if err != nil {
		b.Fatal(err)
	}
	commitBytes, err := ReadAll(ctx, commit)
	if err != nil {
		b.Fatal(err)
	}
	br.objs[commit.ID()] = rawLazyRecord{kind: KindCommit, raw: commitBytes}

	b.Run("LazyNavigate", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(targetBlobBytes) + len(treeBytes) + len(commitBytes)))
		for b.Loop() {
			rawObj, err := br.Object(ctx, commit.ID())
			if err != nil {
				b.Fatal(err)
			}
			c := rawObj.(Commit)
			tr, err := c.Tree(ctx)
			if err != nil {
				b.Fatal(err)
			}
			e, err := tr.Entry(ctx, "file_16.txt")
			if err != nil {
				b.Fatal(err)
			}
			child, ok := e.Object()
			if !ok {
				b.Fatal("missing entry object")
			}
			data, err := ReadAll(ctx, child)
			if err != nil || len(data) != len(targetBlobBytes) {
				b.Fatal(err)
			}
			benchWireBytesSink = data
		}
	})
}
