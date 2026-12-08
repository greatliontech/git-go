package promisor_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"pgregory.net/rapid"
)

func TestPromisorFileCodecAndDirectLinks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id1, _ := object.ParseID(object.SHA1, strings.Repeat("1", 40))
	id2, _ := object.ParseID(object.SHA1, strings.Repeat("2", 40))

	promBytes, err := promisor.FormatFile(object.SHA1, []promisor.Ref{
		{ID: id1, RefName: "refs/heads/main"},
		{ID: id2, RefName: "refs/tags/v1.0"},
	})
	if err != nil {
		t.Fatalf("FormatPromisorFile: %v", err)
	}
	parsed := promisor.ParseFile(object.SHA1, append(promBytes, []byte("arbitrary comment\n")...))
	if len(parsed) != 2 || parsed[0].ID != id1 || parsed[0].RefName != "refs/heads/main" || parsed[1].ID != id2 {
		t.Fatalf("unexpected ParsePromisorFile result: %+v", parsed)
	}
	if _, err := promisor.FormatFile(object.SHA1, []promisor.Ref{{ID: id1, RefName: "bad\nref"}}); !errors.Is(err, promisor.ErrInvalidRef) {
		t.Fatalf("expected ErrInvalidPromisorRef for newline in refname, got %v", err)
	}

	blob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello\n"))
	e1, _ := object.NewEntry("a.txt", object.ModeRegular, blob)
	tree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{e1})
	treeRaw, err := object.ReadAll(ctx, tree)
	if err != nil {
		t.Fatalf("ReadAll(tree): %v", err)
	}
	if links := promisor.CollectDirectLinks(object.SHA1, object.KindTree, treeRaw); !slices.Equal(links, []object.ID{blob.ID()}) {
		t.Fatalf("CollectDirectLinks(tree) = %v, want [%s]", links, blob.ID())
	}
	dst := make(map[object.ID]object.ID)
	promisor.RecordPromisedLinks(dst, object.SHA1, tree.ID(), object.KindTree, treeRaw)
	if dst[blob.ID()] != tree.ID() {
		t.Fatalf("RecordPromisedLinks = %v", dst)
	}
}

func TestPromisorRapidProperties(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		n := rapid.IntRange(0, 8).Draw(rt, "n")
		var refs []promisor.Ref
		for i := range n {
			raw := make([]byte, format.RawSize())
			raw[0] = byte(i + 1)
			raw[len(raw)-1] = rapid.Byte().Draw(rt, "tail")
			id, err := object.IDFromRawBytes(format, raw)
			if err != nil {
				rt.Fatalf("IDFromRawBytes: %v", err)
			}
			refName := rapid.StringMatching(`refs/(heads|tags)/[a-z0-9._-]+`).Draw(rt, "refName")
			refs = append(refs, promisor.Ref{ID: id, RefName: refName})
		}
		unioned := promisor.UnionRefs(refs, refs)
		encoded, err := promisor.FormatFile(format, unioned)
		if err != nil {
			rt.Fatalf("FormatPromisorFile: %v", err)
		}
		decoded := promisor.ParseFile(format, encoded)
		if !slices.Equal(decoded, unioned) {
			rt.Fatalf("ParsePromisorFile(FormatPromisorFile) = %v, want %v", decoded, unioned)
		}
	})
}
