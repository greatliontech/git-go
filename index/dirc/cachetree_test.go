package dirc

import (
	"bytes"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"pgregory.net/rapid"
)

func TestCacheTreeCodecAndCorruption(t *testing.T) {
	t.Parallel()

	idRoot := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	idSubA := mustID(t, object.SHA1, "2222222222222222222222222222222222222222")
	idSubBB := mustID(t, object.SHA1, "3333333333333333333333333333333333333333")
	idNested := mustID(t, object.SHA1, "4444444444444444444444444444444444444444")

	root := &index.CacheTree{
		EntryCount: 5,
		ID:         idRoot,
		Subtrees: []index.CacheTreeSubtree{
			{
				Name: "bb",
				Tree: &index.CacheTree{
					EntryCount: 2,
					ID:         idSubBB,
				},
			},
			{
				Name: "z",
				Tree: &index.CacheTree{
					EntryCount: 2,
					ID:         idSubA,
					Subtrees: []index.CacheTreeSubtree{
						{
							Name: "sub",
							Tree: &index.CacheTree{
								EntryCount: 1,
								ID:         idNested,
							},
						},
					},
				},
			},
		},
	}

	wire, err := EncodeCacheTree(root, object.SHA1)
	if err != nil {
		t.Fatalf("EncodeCacheTree: %v", err)
	}
	decoded, err := DecodeCacheTree(wire, object.SHA1)
	if err != nil {
		t.Fatalf("DecodeCacheTree: %v", err)
	}
	// Subtrees must be ordered "z" (len 1) before "bb" (len 2).
	if len(decoded.Subtrees) != 2 || decoded.Subtrees[0].Name != "z" || decoded.Subtrees[1].Name != "bb" {
		t.Fatalf("decoded subtrees = %+v, want ['z', 'bb']", decoded.Subtrees)
	}

	// Empty / nil cases.
	if b, err := EncodeCacheTree(nil, object.SHA1); err != nil || b != nil {
		t.Fatalf("EncodeCacheTree(nil) = (%v, %v)", b, err)
	}
	if dec, err := DecodeCacheTree(nil, object.SHA1); err != nil || dec != nil {
		t.Fatalf("DecodeCacheTree(nil) = (%v, %v)", dec, err)
	}

	// Invalid format options.
	if _, err := EncodeCacheTree(root, object.FormatUnset); !errors.Is(err, index.ErrInvalidOption) {
		t.Fatalf("expected ErrInvalidOption, got %v", err)
	}
	if _, err := DecodeCacheTree(wire, object.FormatUnset); !errors.Is(err, index.ErrInvalidOption) {
		t.Fatalf("expected ErrInvalidOption, got %v", err)
	}

	// Invalid node errors on encode.
	badNodes := []*index.CacheTree{
		{EntryCount: 1, ID: object.ID{}},
		{EntryCount: -1, Subtrees: []index.CacheTreeSubtree{{Name: "../bad", Tree: &index.CacheTree{EntryCount: -1}}}},
		{EntryCount: -1, Subtrees: []index.CacheTreeSubtree{{Name: "a", Tree: nil}}},
		{EntryCount: -1, Subtrees: []index.CacheTreeSubtree{
			{Name: "a", Tree: &index.CacheTree{EntryCount: -1}},
			{Name: "a", Tree: &index.CacheTree{EntryCount: -1}},
		}},
	}
	for i, bn := range badNodes {
		if _, err := EncodeCacheTree(bn, object.SHA1); !errors.Is(err, index.ErrInvalidEntry) {
			t.Fatalf("badNodes[%d]: got %v, want ErrInvalidEntry", i, err)
		}
	}

	// Malformed wire payloads.
	malformed := [][]byte{
		[]byte("nonempty\x000 0\n" + string(idRoot.RawBytes())),
		[]byte("unterminated"),
		[]byte("\x000 0"),
		[]byte("\x00bad 0\n"),
		[]byte("\x000 -1\n"),
		[]byte("\x00-1 2147483647\n"),
		[]byte("\x000 0\nshort"),
		append([]byte("\x000 0\n"), make([]byte, 20)...),
		append(bytes.Clone(wire), 'X'),
		append(append([]byte("\x00-1 2\n"), []byte("a\x00-1 0\n")...), []byte("a\x00-1 0\n")...),
	}
	for i, bad := range malformed {
		if _, err := DecodeCacheTree(bad, object.SHA1); !errors.Is(err, index.ErrCorrupt) {
			t.Fatalf("malformed[%d]: got %v, want ErrCorrupt", i, err)
		}
	}
}

func TestRapidCacheTreeRoundTrip(t *testing.T) {
	t.Parallel()

	id1 := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustID(t, object.SHA1, "2222222222222222222222222222222222222222")

	rapid.Check(t, func(t *rapid.T) {
		names := rapid.SliceOfDistinct(
			rapid.StringMatching(`[a-z]{1,6}`),
			func(s string) string { return s },
		).Draw(t, "names")

		rootValid := rapid.Bool().Draw(t, "rootValid")
		root := &index.CacheTree{EntryCount: -1}
		if rootValid {
			root.EntryCount = rapid.IntRange(0, 50).Draw(t, "rootEntries")
			root.ID = id1
		}
		for _, n := range names {
			child := &index.CacheTree{EntryCount: -1}
			if rapid.Bool().Draw(t, "valid_"+n) {
				child.EntryCount = rapid.IntRange(0, 10).Draw(t, "entries_"+n)
				child.ID = id2
			}
			root.Subtrees = append(root.Subtrees, index.CacheTreeSubtree{
				Name: n,
				Tree: child,
			})
		}

		wire, err := EncodeCacheTree(root, object.SHA1)
		if err != nil {
			t.Fatalf("EncodeCacheTree: %v", err)
		}
		dec, err := DecodeCacheTree(wire, object.SHA1)
		if err != nil {
			t.Fatalf("DecodeCacheTree: %v", err)
		}
		rewire, err := EncodeCacheTree(dec, object.SHA1)
		if err != nil || !bytes.Equal(wire, rewire) {
			t.Fatalf("round-trip mismatch: err=%v", err)
		}
	})
}
