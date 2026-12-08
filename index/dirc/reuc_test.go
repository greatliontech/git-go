package dirc

import (
	"bytes"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"pgregory.net/rapid"
)

func TestResolveUndoEncodeDecodeAndValidation(t *testing.T) {
	t.Parallel()

	id1 := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustID(t, object.SHA1, "2222222222222222222222222222222222222222")
	id3 := mustID(t, object.SHA1, "3333333333333333333333333333333333333333")
	id256 := mustID(t, object.SHA256, "4444444444444444444444444444444444444444444444444444444444444444")

	entries := []index.ResolveUndoEntry{
		{
			Path: "b/conflict.txt",
			Stages: [3]index.ResolveUndoStage{
				{Mode: object.ModeRegular, ID: id1},
				{Mode: object.ModeExecutable, ID: id2},
				{Mode: object.ModeRegular, ID: id3},
			},
		},
		{
			Path: "a/two_way.txt",
			Stages: [3]index.ResolveUndoStage{
				{},
				{Mode: object.ModeRegular, ID: id1},
				{Mode: object.ModeSymlink, ID: id2},
			},
		},
	}

	wire, err := EncodeResolveUndo(entries, object.SHA1)
	if err != nil {
		t.Fatalf("EncodeResolveUndo: %v", err)
	}
	decoded, err := DecodeResolveUndo(wire, object.SHA1)
	if err != nil {
		t.Fatalf("DecodeResolveUndo: %v", err)
	}
	if len(decoded) != 2 || decoded[0].Path != "a/two_way.txt" || decoded[1].Path != "b/conflict.txt" {
		t.Fatalf("decoded order = %+v", decoded)
	}
	if !index.ResolveUndoEqual(decoded, []index.ResolveUndoEntry{entries[1], entries[0]}) {
		t.Fatalf("decoded = %+v, want %+v", decoded, []index.ResolveUndoEntry{entries[1], entries[0]})
	}

	// Empty slice encodes to nil and decodes to empty.
	if b, err := EncodeResolveUndo(nil, object.SHA1); err != nil || len(b) != 0 {
		t.Fatalf("EncodeResolveUndo(nil) = (%v, %v)", b, err)
	}
	if dec, err := DecodeResolveUndo(nil, object.SHA1); err != nil || len(dec) != 0 {
		t.Fatalf("DecodeResolveUndo(nil) = (%v, %v)", dec, err)
	}

	// Invalid format rejected with ErrInvalidOption.
	if _, err := EncodeResolveUndo(entries, object.FormatUnset); !errors.Is(err, index.ErrInvalidOption) {
		t.Fatalf("expected ErrInvalidOption for unset format on encode, got %v", err)
	}
	if _, err := DecodeResolveUndo(wire, object.FormatUnset); !errors.Is(err, index.ErrInvalidOption) {
		t.Fatalf("expected ErrInvalidOption for unset format on decode, got %v", err)
	}

	// Validation error cases.
	invalidEntries := []index.ResolveUndoEntry{
		{Path: ""},
		{Path: "a.txt"}, // all zero stages
		{Path: "a.txt", Stages: [3]index.ResolveUndoStage{{Mode: 0, ID: id1}}},
		{Path: "a.txt", Stages: [3]index.ResolveUndoStage{{Mode: object.ModeDir, ID: id1}}},
		{Path: "a.txt", Stages: [3]index.ResolveUndoStage{{Mode: object.ModeRegular, ID: object.ID{}}}},
		{Path: "a.txt", Stages: [3]index.ResolveUndoStage{{Mode: object.ModeRegular, ID: id256}}},
	}
	for i, ie := range invalidEntries {
		if _, err := EncodeResolveUndo([]index.ResolveUndoEntry{ie}, object.SHA1); !errors.Is(err, index.ErrInvalidEntry) {
			t.Fatalf("invalidEntries[%d]: got %v, want ErrInvalidEntry", i, err)
		}
	}

	// Malformed wire cases (REQ-index-file-reuc-damage).
	malformed := [][]byte{
		[]byte("unterminated"),
		[]byte("\x00100644\x000\x000\x00"),
		[]byte("../bad\x00100644\x000\x000\x00" + string(id1.RawBytes())),
		[]byte("a.txt\x00100644\x000\x00"),
		[]byte("a.txt\x00100888\x000\x000\x00" + string(id1.RawBytes())),
		[]byte("a.txt\x00040000\x000\x000\x00" + string(id1.RawBytes())),
		[]byte("a.txt\x000\x000\x000\x00"),
		[]byte("a.txt\x00100644\x000\x000\x00short"),
		append([]byte("a.txt\x00100644\x000\x000\x00"), make([]byte, 20)...), // all-zero OID
	}
	for i, bad := range malformed {
		if _, err := DecodeResolveUndo(bad, object.SHA1); !errors.Is(err, index.ErrCorrupt) {
			t.Fatalf("malformed[%d]: got %v, want ErrCorrupt", i, err)
		}
	}
}

func TestRapidResolveUndoRoundTrip(t *testing.T) {
	t.Parallel()

	id1 := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustID(t, object.SHA1, "2222222222222222222222222222222222222222")
	id3 := mustID(t, object.SHA1, "3333333333333333333333333333333333333333")
	ids := []object.ID{id1, id2, id3}
	modes := []object.Mode{object.ModeRegular, object.ModeExecutable, object.ModeSymlink, object.ModeGitlink}

	rapid.Check(t, func(t *rapid.T) {
		paths := rapid.SliceOfDistinct(
			rapid.StringMatching(`[a-z]{1,5}(/[a-z]{1,5}){0,2}`),
			func(s string) string { return s },
		).Draw(t, "paths")
		var in []index.ResolveUndoEntry
		for _, p := range paths {
			var st [3]index.ResolveUndoStage
			mask := rapid.IntRange(1, 7).Draw(t, "mask")
			for i := range 3 {
				if (mask & (1 << i)) != 0 {
					st[i] = index.ResolveUndoStage{
						Mode: modes[rapid.IntRange(0, len(modes)-1).Draw(t, "mode")],
						ID:   ids[i],
					}
				}
			}
			in = append(in, index.ResolveUndoEntry{Path: p, Stages: st})
		}
		wire, err := EncodeResolveUndo(in, object.SHA1)
		if err != nil {
			t.Fatalf("EncodeResolveUndo: %v", err)
		}
		dec, err := DecodeResolveUndo(wire, object.SHA1)
		if err != nil {
			t.Fatalf("DecodeResolveUndo: %v", err)
		}
		rewire, err := EncodeResolveUndo(dec, object.SHA1)
		if err != nil || !bytes.Equal(wire, rewire) {
			t.Fatalf("round-trip mismatch: err=%v", err)
		}
	})
}
