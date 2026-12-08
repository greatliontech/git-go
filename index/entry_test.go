package index

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"pgregory.net/rapid"
)

func TestStageStatAndEntryValidation(t *testing.T) {
	t.Parallel()

	for _, st := range []Stage{StageMerged, StageBase, StageOurs, StageTheirs} {
		if !st.Valid() {
			t.Fatalf("Stage(%d).Valid() = false", st)
		}
		if (st != StageMerged) != st.IsConflict() {
			t.Fatalf("Stage(%d).IsConflict() = %v", st, st.IsConflict())
		}
		if st.String() == "" {
			t.Fatalf("Stage(%d).String() is empty", st)
		}
	}
	if Stage(4).Valid() || Stage(4).IsConflict() || Stage(4).String() != "4 (invalid)" {
		t.Fatalf("Stage(4) unexpected methods: valid=%v conflict=%v str=%q", Stage(4).Valid(), Stage(4).IsConflict(), Stage(4).String())
	}

	if !StatIsZero(Stat{}) {
		t.Fatalf("expected Stat{} to be zero")
	}
	nonZeroStats := []Stat{
		{CTimeSec: 1},
		{CTimeNsec: 1},
		{MTimeSec: 1},
		{MTimeNsec: 1},
		{Dev: 1},
		{Ino: 1},
		{UID: 1},
		{GID: 1},
		{Size: 1},
	}
	for i, st := range nonZeroStats {
		if StatIsZero(st) {
			t.Fatalf("expected nonZeroStats[%d] (%+v) not to be zero", i, st)
		}
	}

	oid1 := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	oid256 := mustID(t, object.SHA256, "2222222222222222222222222222222222222222222222222222222222222222")

	rejectSecret := EntryValidatorFunc(func(path string, _ object.Mode, stage Stage) error {
		if strings.HasPrefix(path, "secret/") {
			return &InvalidEntryError{Path: path, Stage: stage, Reason: "forbidden prefix"}
		}
		return nil
	})

	validEntry := Entry{
		Path:  "dir/file.txt",
		Mode:  object.ModeRegular,
		ID:    oid1,
		Stage: StageMerged,
	}
	if err := ValidateEntry(validEntry, object.SHA1, false, rejectSecret); err != nil {
		t.Fatalf("ValidateEntry(valid): %v", err)
	}

	// Sparse-dir entry when allowSparseDir=true vs false.
	sparseEntry := Entry{
		Path:  "sparse/dir/",
		Mode:  object.ModeDir,
		ID:    oid1,
		Stage: StageMerged,
		Flags: Flags{SkipWorktree: true},
	}
	if err := ValidateEntry(sparseEntry, object.SHA1, true, rejectSecret); err != nil {
		t.Fatalf("ValidateEntry(sparseEntry, allowSparseDir=true): %v", err)
	}
	if err := ValidateEntry(sparseEntry, object.SHA1, false, nil); !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("expected sparseEntry with allowSparseDir=false to fail with ErrInvalidEntry, got %v", err)
	}

	invalidCases := []struct {
		name      string
		entry     Entry
		allowSdir bool
		validator EntryValidator
	}{
		{
			name:  "invalid stage",
			entry: Entry{Path: "a", Mode: object.ModeRegular, ID: oid1, Stage: Stage(4)},
		},
		{
			name:  "unsupported mode",
			entry: Entry{Path: "a", Mode: object.Mode(0o100600), ID: oid1, Stage: StageMerged},
		},
		{
			name:  "empty path",
			entry: Entry{Path: "", Mode: object.ModeRegular, ID: oid1, Stage: StageMerged},
		},
		{
			name:  "NUL in path",
			entry: Entry{Path: "a\x00b", Mode: object.ModeRegular, ID: oid1, Stage: StageMerged},
		},
		{
			name:  "leading slash",
			entry: Entry{Path: "/a", Mode: object.ModeRegular, ID: oid1, Stage: StageMerged},
		},
		{
			name:  "trailing slash on regular file",
			entry: Entry{Path: "a/", Mode: object.ModeRegular, ID: oid1, Stage: StageMerged},
		},
		{
			name:      "root slash on sparse dir",
			entry:     Entry{Path: "/", Mode: object.ModeDir, ID: oid1, Stage: StageMerged, Flags: Flags{SkipWorktree: true}},
			allowSdir: true,
		},
		{
			name:      "sparse dir without SkipWorktree",
			entry:     Entry{Path: "dir/", Mode: object.ModeDir, ID: oid1, Stage: StageMerged},
			allowSdir: true,
		},
		{
			name:      "sparse dir at conflict stage",
			entry:     Entry{Path: "dir/", Mode: object.ModeDir, ID: oid1, Stage: StageOurs, Flags: Flags{SkipWorktree: true}},
			allowSdir: true,
		},
		{
			name:      "sparse dir without trailing slash",
			entry:     Entry{Path: "dir", Mode: object.ModeDir, ID: oid1, Stage: StageMerged, Flags: Flags{SkipWorktree: true}},
			allowSdir: true,
		},
		{
			name:  "double slash segment",
			entry: Entry{Path: "a//b", Mode: object.ModeRegular, ID: oid1, Stage: StageMerged},
		},
		{
			name:  "dot segment",
			entry: Entry{Path: "a/./b", Mode: object.ModeRegular, ID: oid1, Stage: StageMerged},
		},
		{
			name:  "dotdot segment",
			entry: Entry{Path: "a/../b", Mode: object.ModeRegular, ID: oid1, Stage: StageMerged},
		},
		{
			name:  "IntentToAdd at stage 2",
			entry: Entry{Path: "a", Mode: object.ModeRegular, ID: oid1, Stage: StageOurs, Flags: Flags{IntentToAdd: true}},
		},
		{
			name:  "zero object ID",
			entry: Entry{Path: "a", Mode: object.ModeRegular, ID: object.ID{}, Stage: StageMerged},
		},
		{
			name:  "mismatched object ID format",
			entry: Entry{Path: "a", Mode: object.ModeRegular, ID: oid256, Stage: StageMerged},
		},
		{
			name:      "custom validator returning InvalidEntryError directly",
			entry:     Entry{Path: "secret/key", Mode: object.ModeRegular, ID: oid1, Stage: StageMerged},
			validator: rejectSecret,
		},
		{
			name:      "custom validator returning generic error wrapped as ErrInvalidEntry",
			entry:     Entry{Path: "custom", Mode: object.ModeRegular, ID: oid1, Stage: StageMerged},
			validator: EntryValidatorFunc(func(string, object.Mode, Stage) error { return errors.New("custom policy failure") }),
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateEntry(tc.entry, object.SHA1, tc.allowSdir, tc.validator); !errors.Is(err, ErrInvalidEntry) {
				t.Fatalf("%s: got %v, want ErrInvalidEntry", tc.name, err)
			}
		})
	}

	// Nil EntryValidatorFunc is a no-op.
	var nilValidator EntryValidatorFunc
	if err := nilValidator.ValidateEntry("a", object.ModeRegular, StageMerged); err != nil {
		t.Fatalf("nil EntryValidatorFunc returned %v", err)
	}

	// Without an EntryValidator, .git and .gitmodules symlink pass mandatory structural checks (Design Law 7).
	for _, policyEntry := range []Entry{
		{Path: ".git/config", Mode: object.ModeRegular, ID: oid1, Stage: StageMerged},
		{Path: ".gitmodules", Mode: object.ModeSymlink, ID: oid1, Stage: StageMerged},
	} {
		if err := ValidateEntry(policyEntry, object.SHA1, false, nil); err != nil {
			t.Fatalf("expected structural validation without EntryValidator to allow %q: %v", policyEntry.Path, err)
		}
	}
}

func TestCompareEntryKeyPathsConflictAndEquality(t *testing.T) {
	t.Parallel()

	if CompareEntryKey("a", StageMerged, "b", StageMerged) >= 0 {
		t.Fatalf("expected 'a' < 'b'")
	}
	if CompareEntryKey("a", StageBase, "a", StageOurs) >= 0 {
		t.Fatalf("expected ('a', 1) < ('a', 2)")
	}
	if CompareEntryKey("a", StageOurs, "a", StageOurs) != 0 {
		t.Fatalf("expected ('a', 2) == ('a', 2)")
	}

	if !PathsConflictAsDirFile("a/b", "a/b/c") || !PathsConflictAsDirFile("a/b/c", "a/b") {
		t.Fatalf("expected 'a/b' and 'a/b/c' to conflict as dir/file")
	}
	if !PathsConflictAsDirFile("a/b/", "a/b") {
		t.Fatalf("expected 'a/b/' and 'a/b' to conflict")
	}
	if PathsConflictAsDirFile("a/b", "a/bc") || PathsConflictAsDirFile("a/b", "a/b") || PathsConflictAsDirFile("", "a") {
		t.Fatalf("unexpected false conflict")
	}

	oid := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	e1 := Entry{
		Path:  "file.txt",
		Mode:  object.ModeRegular,
		ID:    oid,
		Stage: StageMerged,
		Flags: Flags{AssumeValid: true},
		Stat:  Stat{Size: 10, MTimeSec: 100},
	}
	e2 := e1
	e2.Stat = Stat{Size: 99, MTimeSec: 200}

	if !EntryEqualLogical(e1, e2) {
		t.Fatalf("expected EntryEqualLogical to ignore Stat differences")
	}
	if EntryEqualValue(e1, e2) {
		t.Fatalf("expected EntryEqualValue to detect Stat differences")
	}
	if !EntryEqualValue(e1, e1) {
		t.Fatalf("expected EntryEqualValue(e1, e1) == true")
	}

	rapid.Check(t, func(t *rapid.T) {
		p1 := rapid.StringMatching(`[a-z]{1,4}(/[a-z]{1,4}){0,2}`).Draw(t, "p1")
		p2 := rapid.StringMatching(`[a-z]{1,4}(/[a-z]{1,4}){0,2}`).Draw(t, "p2")
		if PathsConflictAsDirFile(p1, p2) != PathsConflictAsDirFile(p2, p1) {
			t.Fatalf("PathsConflictAsDirFile is not symmetric for %q and %q", p1, p2)
		}
		st1 := Stage(rapid.Uint8Range(0, 3).Draw(t, "st1"))
		st2 := Stage(rapid.Uint8Range(0, 3).Draw(t, "st2"))
		c12 := CompareEntryKey(p1, st1, p2, st2)
		c21 := CompareEntryKey(p2, st2, p1, st1)
		if (c12 < 0) != (c21 > 0) || (c12 == 0) != (c21 == 0) {
			t.Fatalf("CompareEntryKey is not antisymmetric for (%q,%d) and (%q,%d)", p1, st1, p2, st2)
		}
	})
}
