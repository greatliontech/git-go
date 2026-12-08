package diff_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestShapeAndStatusClassification(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-files-shape",
		"REQ-tree-compare-top-shape",
		"REQ-tree-compare-directories-shape",
		"REQ-tree-compare-status",
	)

	shapes := []struct {
		s     diff.Shape
		valid bool
		str   string
	}{
		{diff.ShapeFilesOnly, true, "files-only"},
		{diff.ShapeTopLevel, true, "top-level"},
		{diff.ShapeDirectories, true, "directories"},
		{diff.Shape(99), false, "Shape(99)"},
	}
	for _, tc := range shapes {
		if tc.s.Valid() != tc.valid {
			t.Fatalf("Shape(%d).Valid() = %v, want %v", tc.s, tc.s.Valid(), tc.valid)
		}
		if tc.s.String() != tc.str {
			t.Fatalf("Shape(%d).String() = %q, want %q", tc.s, tc.s.String(), tc.str)
		}
	}

	if diff.Status(0).String() != "" {
		t.Fatalf("Status(0).String() = %q, want empty", diff.Status(0).String())
	}
	for _, st := range []diff.Status{
		diff.StatusAdded,
		diff.StatusDeleted,
		diff.StatusModified,
		diff.StatusTypeChanged,
		diff.StatusRenamed,
		diff.StatusCopied,
		diff.StatusBroken,
		diff.StatusUnmerged,
		diff.StatusUnknown,
	} {
		if !diff.ValidStatusLetter(st) {
			t.Fatalf("ValidStatusLetter(%q) = false, want true", st)
		}
		if st.String() != string(byte(st)) {
			t.Fatalf("Status(%q).String() = %q", st, st.String())
		}
	}
	for _, bad := range []diff.Status{0, 'Z', 'a', '?'} {
		if diff.ValidStatusLetter(bad) {
			t.Fatalf("ValidStatusLetter(%q) = true, want false", bad)
		}
	}
}

func TestInterpretedModeAndFileTypeClassification(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-side",
		"REQ-tree-compare-modified",
		"REQ-tree-compare-type",
		"REQ-tree-compare-unchanged",
		"REQ-tree-compare-similarity-types",
		"REQ-tree-compare-break-eligibility",
	)

	cases := []struct {
		mode      object.Mode
		wantMode  object.Mode
		wantOK    bool
		wantRegEx bool
		wantBlob  bool
	}{
		{object.ModeRegular, object.ModeRegular, true, true, true},
		{object.ModeDeprecatedGroupWritable, object.ModeRegular, true, true, true},
		{object.ModeExecutable, object.ModeExecutable, true, true, true},
		{object.ModeSymlink, object.ModeSymlink, true, false, true},
		{object.ModeDir, object.ModeDir, true, false, false},
		{object.ModeGitlink, object.ModeGitlink, true, false, false},
		{object.Mode(0o100600), 0, false, false, false},
	}
	for _, tc := range cases {
		got, ok := diff.InterpretedMode(tc.mode)
		if got != tc.wantMode || ok != tc.wantOK {
			t.Fatalf("InterpretedMode(%#o) = (%#o, %v), want (%#o, %v)", tc.mode, got, ok, tc.wantMode, tc.wantOK)
		}
		if diff.IsRegularOrExecutableMode(tc.mode) != tc.wantRegEx {
			t.Fatalf("IsRegularOrExecutableMode(%#o) != %v", tc.mode, tc.wantRegEx)
		}
		if diff.IsBlobEntryMode(tc.mode) != tc.wantBlob {
			t.Fatalf("IsBlobEntryMode(%#o) != %v", tc.mode, tc.wantBlob)
		}
	}

	if !diff.SameInterpretedFileType(object.ModeRegular, object.ModeExecutable) {
		t.Fatal("100644 and 100755 must have the same interpreted file type")
	}
	if !diff.SameInterpretedFileType(object.ModeDeprecatedGroupWritable, object.ModeExecutable) {
		t.Fatal("100664 and 100755 must have the same interpreted file type")
	}
	if diff.SameInterpretedFileType(object.ModeRegular, object.ModeSymlink) {
		t.Fatal("100644 and 120000 must have different interpreted file types")
	}
	if diff.SameInterpretedFileType(object.ModeSymlink, object.ModeGitlink) {
		t.Fatal("120000 and 160000 must have different interpreted file types")
	}
}

func TestStructuralStatusEffectivePathAndFilterStatusLetter(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-added",
		"REQ-tree-compare-deleted",
		"REQ-tree-compare-modified",
		"REQ-tree-compare-type",
		"REQ-tree-compare-unchanged",
		"REQ-tree-compare-status",
		"REQ-tree-compare-order-stage",
		"REQ-tree-compare-rotation",
	)

	id1 := computeObjectID(object.SHA1, object.KindBlob, []byte("one"))
	id2 := computeObjectID(object.SHA1, object.KindBlob, []byte("two"))

	dAdd := diff.TreeDifference{
		Path: "a.txt",
		New:  diff.Side{Present: true, Path: "a.txt", Mode: object.ModeRegular, ID: id1},
	}
	if st := diff.ComputeStructuralStatus(dAdd); st != diff.StatusAdded {
		t.Fatalf("got %s, want A", st)
	}
	if ep := diff.EffectivePath(dAdd); ep != "a.txt" {
		t.Fatalf("EffectivePath(dAdd) = %q, want a.txt", ep)
	}

	dDel := diff.TreeDifference{
		Old: diff.Side{Present: true, Path: "old.txt", Mode: object.ModeRegular, ID: id1},
	}
	if st := diff.ComputeStructuralStatus(dDel); st != diff.StatusDeleted {
		t.Fatalf("got %s, want D", st)
	}
	if ep := diff.EffectivePath(dDel); ep != "old.txt" {
		t.Fatalf("EffectivePath(dDel) = %q, want old.txt", ep)
	}

	if st := diff.ComputeStructuralStatus(diff.TreeDifference{}); st != diff.StatusUnknown {
		t.Fatalf("both absent got %s, want X", st)
	}

	dRename := diff.TreeDifference{
		Path:   "fallback.txt",
		Old:    diff.Side{Present: true, Path: "src.txt", Mode: object.ModeRegular, ID: id1},
		New:    diff.Side{Present: true, Path: "dst.txt", Mode: object.ModeRegular, ID: id1},
		Status: diff.StatusRenamed,
	}
	if st := diff.ComputeStructuralStatus(dRename); st != diff.StatusRenamed {
		t.Fatalf("got %s, want R", st)
	}
	if ep := diff.EffectivePath(dRename); ep != "dst.txt" {
		t.Fatalf("EffectivePath(dRename) = %q, want dst.txt", ep)
	}
	if ep := diff.EffectivePath(diff.TreeDifference{Path: "only-path.txt"}); ep != "only-path.txt" {
		t.Fatalf("EffectivePath(only-path) = %q", ep)
	}

	dModMode := diff.TreeDifference{
		Path: "a.txt",
		Old:  diff.Side{Present: true, Path: "a.txt", Mode: object.ModeRegular, ID: id1},
		New:  diff.Side{Present: true, Path: "a.txt", Mode: object.ModeExecutable, ID: id1},
	}
	if st := diff.ComputeStructuralStatus(dModMode); st != diff.StatusModified {
		t.Fatalf("got %s, want M", st)
	}
	if fl := diff.FilterStatusLetter(dModMode); fl != diff.StatusModified {
		t.Fatalf("FilterStatusLetter(dModMode) = %s, want M", fl)
	}

	dUnchanged := diff.TreeDifference{
		Path: "a.txt",
		Old:  diff.Side{Present: true, Path: "a.txt", Mode: object.ModeDeprecatedGroupWritable, ID: id1},
		New:  diff.Side{Present: true, Path: "a.txt", Mode: object.ModeRegular, ID: id1},
	}
	if st := diff.ComputeStructuralStatus(dUnchanged); st != diff.StatusUnknown {
		t.Fatalf("got %s, want X", st)
	}

	nullID, _ := object.SHA1.NullID()
	for _, absentID := range []object.ID{{}, nullID} {
		dAbsentMod := diff.TreeDifference{
			Path: "wt.txt",
			Old:  diff.Side{Present: true, Path: "wt.txt", Mode: object.ModeRegular, ID: absentID},
			New:  diff.Side{Present: true, Path: "wt.txt", Mode: object.ModeRegular, ID: absentID},
		}
		if st := diff.ComputeStructuralStatus(dAbsentMod); st != diff.StatusModified {
			t.Fatalf("ComputeStructuralStatus(absentID=%q) = %s, want M", absentID, st)
		}
	}

	dType := diff.TreeDifference{
		Path: "a.txt",
		Old:  diff.Side{Present: true, Path: "a.txt", Mode: object.ModeRegular, ID: id1},
		New:  diff.Side{Present: true, Path: "a.txt", Mode: object.ModeSymlink, ID: id2},
	}
	if st := diff.ComputeStructuralStatus(dType); st != diff.StatusTypeChanged {
		t.Fatalf("got %s, want T", st)
	}

	dBrokenMod := diff.TreeDifference{
		Path:   "a.txt",
		Old:    diff.Side{Present: true, Path: "a.txt", Mode: object.ModeRegular, ID: id1},
		New:    diff.Side{Present: true, Path: "a.txt", Mode: object.ModeRegular, ID: id2},
		Status: diff.StatusModified,
		Score:  diff.GitScore(42000),
	}
	if fl := diff.FilterStatusLetter(dBrokenMod); fl != diff.StatusBroken {
		t.Fatalf("FilterStatusLetter(dBrokenMod) = %s, want B", fl)
	}
}

func TestValidateDiffFormatsAndIDs(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-format-first",
		"REQ-tree-compare-absent-first",
	)

	sha1Blob := newTestBlob(object.SHA1, []byte("sha1\n"))
	sha256Blob := newTestBlob(object.SHA256, []byte("sha256\n"))
	sha1Reader := newTestObjectReader(object.SHA1, sha1Blob)

	mismatchDiffs := []diff.TreeDifference{{
		Old:    diff.Side{Present: true, Path: "a.txt", Mode: object.ModeRegular, ID: sha256Blob.ID()},
		Status: diff.StatusDeleted,
	}}
	if err := diff.ValidateDiffFormatsAndIDs(mismatchDiffs, diff.ReaderContentSource(sha1Reader), object.FormatUnset); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ValidateDiffFormatsAndIDs format mismatch = %v, want ErrFormatMismatch", err)
	}

	entryMismatch := []diff.TreeDifference{{
		New: diff.Side{
			Present: true,
			Path:    "a.txt",
			Mode:    object.ModeRegular,
			ID:      sha1Blob.ID(),
			Entry:   &testEntry{format: object.SHA256, name: "a.txt", mode: object.ModeRegular, targetID: sha256Blob.ID()},
		},
		Status: diff.StatusAdded,
	}}
	if err := diff.ValidateDiffFormatsAndIDs(entryMismatch, nil, object.SHA1); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ValidateDiffFormatsAndIDs entry format mismatch = %v, want ErrFormatMismatch", err)
	}

	absentIDDiffs := []diff.TreeDifference{{
		New:    diff.Side{Present: true, Path: "a.txt", Mode: object.ModeRegular},
		Status: diff.StatusAdded,
	}}
	if err := diff.ValidateDiffFormatsAndIDs(absentIDDiffs, diff.ReaderContentSource(sha1Reader), object.SHA1); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("ValidateDiffFormatsAndIDs absent ID = %v, want ErrInvalidLookupArgument", err)
	}

	wtSrc := diff.FuncContentSource{
		SizeFunc: func(_ context.Context, _ diff.Side) (uint64, error) { return 3, nil },
		ReadFunc: func(_ context.Context, _ diff.Side) ([]byte, error) { return []byte("wt\n"), nil },
	}
	if err := diff.ValidateDiffFormatsAndIDs(absentIDDiffs, wtSrc, object.SHA1); err != nil {
		t.Fatalf("ValidateDiffFormatsAndIDs with FuncContentSource failed: %v", err)
	}

	inlineEntry, _ := makeBlobEntry("a.txt", object.ModeRegular, []byte("inline\n"))
	inlineDiffs := []diff.TreeDifference{{
		New:    diff.Side{Present: true, Path: "a.txt", Mode: object.ModeRegular, Entry: inlineEntry},
		Status: diff.StatusAdded,
	}}
	if err := diff.ValidateDiffFormatsAndIDs(inlineDiffs, nil, object.SHA1); err != nil {
		t.Fatalf("ValidateDiffFormatsAndIDs with inline Entry.Object() failed: %v", err)
	}

	skippedDiffs := []diff.TreeDifference{
		{New: diff.Side{Present: true, Path: "sub", Mode: object.ModeGitlink}, Status: diff.StatusAdded},
		{New: diff.Side{Present: true, Path: "u.txt", Mode: object.ModeRegular}, Status: diff.StatusUnmerged},
		{New: diff.Side{Present: true, Path: "x.txt", Mode: object.ModeRegular}, Status: diff.StatusUnknown},
	}
	if err := diff.ValidateDiffFormatsAndIDs(skippedDiffs, nil, object.SHA1); err != nil {
		t.Fatalf("ValidateDiffFormatsAndIDs on gitlink/unmerged/unknown failed: %v", err)
	}
}

func TestDifferenceClassificationProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-side",
		"REQ-tree-compare-modified",
		"REQ-tree-compare-type",
		"REQ-tree-compare-unchanged",
		"REQ-tree-compare-status",
	)

	modes := []object.Mode{
		object.ModeRegular,
		object.ModeDeprecatedGroupWritable,
		object.ModeExecutable,
		object.ModeSymlink,
		object.ModeDir,
		object.ModeGitlink,
	}
	idA := computeObjectID(object.SHA1, object.KindBlob, []byte("alpha"))
	idB := computeObjectID(object.SHA1, object.KindBlob, []byte("beta"))

	rapid.Check(t, func(rt *rapid.T) {
		m1 := rapid.SampledFrom(modes).Draw(rt, "m1")
		m2 := rapid.SampledFrom(modes).Draw(rt, "m2")
		sameID := rapid.Bool().Draw(rt, "sameID")
		id2 := idB
		if sameID {
			id2 = idA
		}
		d := diff.TreeDifference{
			Path: "p",
			Old:  diff.Side{Present: true, Path: "p", Mode: m1, ID: idA},
			New:  diff.Side{Present: true, Path: "p", Mode: m2, ID: id2},
		}
		st := diff.ComputeStructuralStatus(d)
		i1, ok1 := diff.InterpretedMode(m1)
		i2, ok2 := diff.InterpretedMode(m2)
		if !ok1 || !ok2 {
			rt.Fatalf("expected valid interpreted modes for %#o, %#o", m1, m2)
		}
		if sameID && i1 == i2 {
			if st != diff.StatusUnknown {
				rt.Fatalf("equal ID and interpreted mode (%#o vs %#o) yielded %s, want X", m1, m2, st)
			}
		} else if diff.SameInterpretedFileType(m1, m2) {
			if st != diff.StatusModified {
				rt.Fatalf("same file type (%#o vs %#o) yielded %s, want M", m1, m2, st)
			}
		} else if st != diff.StatusTypeChanged {
			rt.Fatalf("different file type (%#o vs %#o) yielded %s, want T", m1, m2, st)
		}
	})
}
