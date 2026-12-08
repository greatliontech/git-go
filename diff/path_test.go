package diff_test

import (
	"errors"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestCompareTreeEntryNamesAndPaths(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-order",
		"REQ-tree-compare-noncanonical-order",
		"REQ-tree-compare-directories-shape",
	)

	// "foo" (regular, trailing 0) < "foo-bar" ('-' = 0x2d) < "foo.a" ('.' = 0x2e)
	// < "foo" (dir, '/' = 0x2f) < "foo0" ('0' = 0x30).
	if cmp := diff.CompareTreeEntryNames("foo", object.ModeRegular, "foo-bar", object.ModeRegular); cmp >= 0 {
		t.Fatalf("expected file foo < file foo-bar, got %d", cmp)
	}
	if cmp := diff.CompareTreeEntryNames("foo.a", object.ModeRegular, "foo", object.ModeDir); cmp >= 0 {
		t.Fatalf("expected file foo.a < dir foo, got %d", cmp)
	}
	if cmp := diff.CompareTreeEntryNames("foo", object.ModeDir, "foo0", object.ModeRegular); cmp >= 0 {
		t.Fatalf("expected dir foo < file foo0, got %d", cmp)
	}
	if cmp := diff.CompareTreeEntryNames("foo", object.ModeDir, "foo", object.ModeDir); cmp != 0 {
		t.Fatalf("expected dir foo == dir foo, got %d", cmp)
	}

	// Directory compares before its own descendants.
	if cmp := diff.CompareTreePaths("dir", true, "dir/child.txt", false); cmp >= 0 {
		t.Fatalf("expected dir < dir/child.txt, got %d", cmp)
	}
	if cmp := diff.CompareTreePaths("dir/child.txt", false, "dir", true); cmp <= 0 {
		t.Fatalf("expected dir/child.txt > dir, got %d", cmp)
	}
	if cmp := diff.CompareTreePaths("dir.txt", false, "dir/child.txt", false); cmp >= 0 {
		t.Fatalf("expected dir.txt < dir/child.txt, got %d", cmp)
	}
	if cmp := diff.CompareTreePaths("dir/child.txt", false, "dir0.txt", false); cmp >= 0 {
		t.Fatalf("expected dir/child.txt < dir0.txt, got %d", cmp)
	}
}

func TestStripRelativePrefix(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-prefix",
		"REQ-tree-compare-relative-selection",
	)

	cases := []struct {
		path   string
		prefix string
		want   string
	}{
		{"sub/dir/file.txt", "sub/", "dir/file.txt"},
		{"sub/dir/file.txt", "sub///", "dir/file.txt"},
		{"sub/dir/file.txt", "sub", "dir/file.txt"},
		{"sub", "sub/", ""},
		{"sub", "sub", ""},
		{"sub/other", "other/", "sub/other"},
		{"ab/c", "a", "ab/c"},
		{"/dev/null", "sub/", "/dev/null"},
		{"/dev/null", "/dev/", "/dev/null"},
		{"/abs/path", "abs", "/abs/path"},
		{"/abs/path", "/abs/", "/abs/path"},
		{"", "sub/", ""},
		{"dir/file.txt", "", "dir/file.txt"},
		{"dir/file.txt", "/", "dir/file.txt"},
	}
	for _, tc := range cases {
		if got := diff.StripRelativePrefix(tc.path, tc.prefix); got != tc.want {
			t.Fatalf("StripRelativePrefix(%q, %q) = %q, want %q", tc.path, tc.prefix, got, tc.want)
		}
	}
}

func TestValidateTreePathComponentSideAndCandidates(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-unusable-path",
		"REQ-pathspec-path-first",
	)

	if err := diff.ValidateTreePath("", true); err != nil {
		t.Fatalf("ValidateTreePath(\"\", true) = %v, want nil", err)
	}
	if err := diff.ValidateTreePath("", false); !errors.Is(err, diff.ErrOutsideRoot) {
		t.Fatalf("ValidateTreePath(\"\", false) = %v, want ErrOutsideRoot", err)
	}

	validSide := diff.Side{
		Present: true,
		Path:    "sub/file.txt",
		Mode:    object.ModeRegular,
		Provenance: diff.EntryProvenance{
			Available: true,
			EntryName: "file.txt",
		},
	}
	if err := diff.ValidateSidePath(validSide); err != nil {
		t.Fatalf("ValidateSidePath(validSide) failed: %v", err)
	}

	if err := diff.ValidateCandidatePaths(
		[]diff.TreeDifference{{Old: diff.Side{}, New: validSide}},
		[]diff.Side{{}, validSide},
	); err != nil {
		t.Fatalf("ValidateCandidatePaths(valid) failed: %v", err)
	}

	// Structural validation allows regular component names without applying
	// opt-in .git metadata blacklists.
	if err := diff.ValidateSidePath(diff.Side{Present: true, Path: "dir/.git/config"}); err != nil {
		t.Fatalf("ValidateSidePath(dir/.git/config) = %v, want nil", err)
	}

	for _, badComp := range []string{"", ".", "..", "a/b", "a\x00b"} {
		err := diff.ValidateComponentName(badComp, "parent/"+badComp)
		if !errors.Is(err, diff.ErrOutsideRoot) {
			t.Fatalf("ValidateComponentName(%q) = %v, want ErrOutsideRoot", badComp, err)
		}
		var outErr *diff.OutsideRootError
		if !errors.As(err, &outErr) || outErr.Path != "parent/"+badComp {
			t.Fatalf("expected *diff.OutsideRootError with Path, got %+v", outErr)
		}
	}

	badSides := []diff.Side{
		{Present: true, Path: ""},
		{Present: true, Path: "."},
		{Present: true, Path: ".."},
		{Present: true, Path: "/abs/file.txt"},
		{Present: true, Path: "dir/"},
		{Present: true, Path: "dir//file.txt"},
		{Present: true, Path: "dir/./file.txt"},
		{Present: true, Path: "dir/../file.txt"},
		{Present: true, Path: "dir/a\x00b"},
		{
			Present: true,
			Path:    "ok.txt",
			Provenance: diff.EntryProvenance{
				Available: true,
				EntryName: "../bad",
			},
		},
	}
	for _, s := range badSides {
		if err := diff.ValidateSidePath(s); !errors.Is(err, diff.ErrOutsideRoot) {
			t.Fatalf("ValidateSidePath(%+v) = %v, want ErrOutsideRoot", s, err)
		}
		if err := diff.ValidateCandidatePaths([]diff.TreeDifference{{Old: s}}, nil); !errors.Is(err, diff.ErrOutsideRoot) {
			t.Fatalf("ValidateCandidatePaths(old %+v) = %v, want ErrOutsideRoot", s, err)
		}
		if err := diff.ValidateCandidatePaths([]diff.TreeDifference{{New: s}}, nil); !errors.Is(err, diff.ErrOutsideRoot) {
			t.Fatalf("ValidateCandidatePaths(new %+v) = %v, want ErrOutsideRoot", s, err)
		}
		if err := diff.ValidateCandidatePaths(nil, []diff.Side{s}); !errors.Is(err, diff.ErrOutsideRoot) {
			t.Fatalf("ValidateCandidatePaths(copySource %+v) = %v, want ErrOutsideRoot", s, err)
		}
	}
}

func TestCompareTreePathsAndStripPrefixProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-order",
		"REQ-tree-compare-source-order",
		"REQ-patch-prefix",
	)
	rapid.Check(t, func(rt *rapid.T) {
		p1 := rapid.StringMatching(`[a-z0-9_-]{1,8}(/[a-z0-9_-]{1,8})?`).Draw(rt, "p1")
		p2 := rapid.StringMatching(`[a-z0-9_-]{1,8}(/[a-z0-9_-]{1,8})?`).Draw(rt, "p2")
		p3 := rapid.StringMatching(`[a-z0-9_-]{1,8}(/[a-z0-9_-]{1,8})?`).Draw(rt, "p3")
		d1 := rapid.Bool().Draw(rt, "d1")
		d2 := rapid.Bool().Draw(rt, "d2")
		d3 := rapid.Bool().Draw(rt, "d3")

		c12 := diff.CompareTreePaths(p1, d1, p2, d2)
		c21 := diff.CompareTreePaths(p2, d2, p1, d1)
		if c12 != -c21 {
			rt.Fatalf("antisymmetry failed for (%q,%v) vs (%q,%v): %d vs %d", p1, d1, p2, d2, c12, c21)
		}
		if diff.CompareTreePaths(p1, d1, p1, d1) != 0 {
			rt.Fatalf("reflexivity failed for (%q,%v)", p1, d1)
		}
		c23 := diff.CompareTreePaths(p2, d2, p3, d3)
		if c12 < 0 && c23 < 0 && diff.CompareTreePaths(p1, d1, p3, d3) >= 0 {
			rt.Fatalf("transitivity failed for (%q,%v) < (%q,%v) < (%q,%v)", p1, d1, p2, d2, p3, d3)
		}

		// Component-boundary stripping round-trip: prefix + "/" + rel -> rel.
		if got := diff.StripRelativePrefix(p1+"/"+p2, p1+"/"); got != p2 {
			rt.Fatalf("StripRelativePrefix(%q, %q) = %q, want %q", p1+"/"+p2, p1+"/", got, p2)
		}
		if got := diff.StripRelativePrefix(p1+"/"+p2, p1); got != p2 {
			rt.Fatalf("StripRelativePrefix(%q, %q) = %q, want %q", p1+"/"+p2, p1, got, p2)
		}
	})
}
