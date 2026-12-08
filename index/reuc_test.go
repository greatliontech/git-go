package index

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"pgregory.net/rapid"
)

func TestResolveUndoValidationAndEquality(t *testing.T) {
	t.Parallel()

	id1 := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustID(t, object.SHA1, "2222222222222222222222222222222222222222")
	id3 := mustID(t, object.SHA1, "3333333333333333333333333333333333333333")
	id256 := mustID(t, object.SHA256, "4444444444444444444444444444444444444444444444444444444444444444")

	entries := []ResolveUndoEntry{
		{
			Path: "a/two_way.txt",
			Stages: [3]ResolveUndoStage{
				{},
				{Mode: object.ModeRegular, ID: id1},
				{Mode: object.ModeSymlink, ID: id2},
			},
		},
		{
			Path: "b/conflict.txt",
			Stages: [3]ResolveUndoStage{
				{Mode: object.ModeRegular, ID: id1},
				{Mode: object.ModeExecutable, ID: id2},
				{Mode: object.ModeRegular, ID: id3},
			},
		},
	}

	for _, e := range entries {
		if err := ValidateResolveUndoEntry(e, object.SHA1, nil); err != nil {
			t.Fatalf("ValidateResolveUndoEntry(%q): %v", e.Path, err)
		}
	}
	if !ResolveUndoEqual(entries, []ResolveUndoEntry{entries[0], entries[1]}) {
		t.Fatalf("expected ResolveUndoEqual to match identical slice")
	}
	if ResolveUndoEqual(entries, entries[:1]) {
		t.Fatalf("expected ResolveUndoEqual to detect different lengths")
	}

	// Validation error cases.
	invalidEntries := []ResolveUndoEntry{
		{Path: ""},
		{Path: "a.txt"}, // all zero stages
		{Path: "a.txt", Stages: [3]ResolveUndoStage{{Mode: 0, ID: id1}}},
		{Path: "a.txt", Stages: [3]ResolveUndoStage{{Mode: object.ModeDir, ID: id1}}},
		{Path: "a.txt", Stages: [3]ResolveUndoStage{{Mode: object.ModeRegular, ID: object.ID{}}}},
		{Path: "a.txt", Stages: [3]ResolveUndoStage{{Mode: object.ModeRegular, ID: id256}}},
	}
	for i, ie := range invalidEntries {
		if err := ValidateResolveUndoEntry(ie, object.SHA1, nil); !errors.Is(err, ErrInvalidEntry) {
			t.Fatalf("invalidEntries[%d]: got %v, want ErrInvalidEntry", i, err)
		}
	}

	// Custom validator hook on REUC stages.
	noSymlinkValidator := EntryValidatorFunc(func(path string, mode object.Mode, _ Stage) error {
		if mode == object.ModeSymlink && strings.HasPrefix(path, "a/") {
			return errors.New("symlink forbidden")
		}
		return nil
	})
	if err := ValidateResolveUndoEntry(entries[0], object.SHA1, noSymlinkValidator); !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("expected validator error wrapped as ErrInvalidEntry, got %v", err)
	}
	if err := ValidateResolveUndoEntry(entries[1], object.SHA1, noSymlinkValidator); err != nil {
		t.Fatalf("expected entries[1] without symlink to pass validator, got %v", err)
	}
}

func TestRapidResolveUndoValidation(t *testing.T) {
	t.Parallel()

	id1 := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustID(t, object.SHA1, "2222222222222222222222222222222222222222")
	id3 := mustID(t, object.SHA1, "3333333333333333333333333333333333333333")
	ids := []object.ID{id1, id2, id3}
	modes := []object.Mode{object.ModeRegular, object.ModeExecutable, object.ModeSymlink, object.ModeGitlink}

	rapid.Check(t, func(t *rapid.T) {
		p := rapid.StringMatching(`[a-z]{1,5}(/[a-z]{1,5}){0,2}`).Draw(t, "path")
		mask := rapid.IntRange(0, 7).Draw(t, "mask")
		var st [3]ResolveUndoStage
		for i := range 3 {
			if (mask & (1 << i)) != 0 {
				st[i] = ResolveUndoStage{
					Mode: modes[rapid.IntRange(0, len(modes)-1).Draw(t, "mode")],
					ID:   ids[i],
				}
			}
		}
		rec := ResolveUndoEntry{Path: p, Stages: st}
		err := ValidateResolveUndoEntry(rec, object.SHA1, nil)
		if mask == 0 {
			if !errors.Is(err, ErrInvalidEntry) {
				t.Fatalf("expected all-zero stages to fail with ErrInvalidEntry, got %v", err)
			}
		} else if err != nil {
			t.Fatalf("expected non-empty valid stages (mask=%d) to pass, got %v", mask, err)
		}
	})
}
