package objpolicy_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/objpolicy"
	"pgregory.net/rapid"
)

func TestCheckedBuildersAndPathTree(t *testing.T) {
	t.Parallel()
	for _, p := range []string{
		"",
		"/leading",
		"trailing/",
		"a//b",
		".",
		"..",
		"a/./b",
		"a/../b",
		"a/\x00/b",
		".git",
		"dir/.git/config",
		"dir/.Git/config",
		"dir/git~1/config",
		"dir/.git./config",
		"dir/.git /config",
		"dir/.g\u200cit/config",
	} {
		if _, _, ok := objpolicy.CheckAdmittedTreePath(p, object.ModeRegular); ok {
			t.Fatalf("CheckAdmittedTreePath(%q) expected failure, got ok", p)
		}
		if objpolicy.IsAdmittedTreePath(p, object.ModeRegular) {
			t.Fatalf("IsAdmittedTreePath(%q) = true, want false", p)
		}
	}
	if check, detail, ok := objpolicy.CheckAdmittedTreePath("dir/sub/file1.txt", object.ModeRegular); !ok {
		t.Fatalf("CheckAdmittedTreePath(valid) = (%v, %q, %v)", check, detail, ok)
	}
	if check, _, ok := objpolicy.CheckAdmittedTreePath("dir/.gitmodules", object.ModeSymlink); ok || check != objpolicy.CheckGitmodulesSymlink {
		t.Fatalf("CheckAdmittedTreePath(.gitmodules symlink) = (%v, %v), want (%v, false)", check, ok, objpolicy.CheckGitmodulesSymlink)
	}

	if !objpolicy.IsValidTagRefName("@") {
		t.Fatal("IsValidTagRefName(\"@\") = false, want true")
	}
	for _, badTag := range []string{"", "/", "v1/", "v1.", "a//b", "v1..v2", "v1@{0}", ".hidden", "v1.lock", "a~1"} {
		if objpolicy.IsValidTagRefName(badTag) {
			t.Fatalf("IsValidTagRefName(%q) = true, want false", badTag)
		}
	}

	rapid.Check(t, func(rt *rapid.T) {
		ignored := rapid.SampledFrom([]string{"\u200c", "\u200d", "\u200e", "\u200f", "\ufeff"}).Draw(rt, "ignored")
		idx := rapid.IntRange(0, 4).Draw(rt, "idx")
		word := ".git"
		spelled := word[:idx] + ignored + strings.ToUpper(word[idx:])
		if !objpolicy.MatchHFSSpelling(spelled, ".git") || !objpolicy.IsProtectedDotGitName(spelled) {
			rt.Fatalf("expected HFS spelling %q to match .git", spelled)
		}
		safeSegs := rapid.SliceOfN(rapid.StringMatching(`[a-z0-9_]{1,12}`), 1, 4).Draw(rt, "segs")
		safePath := strings.Join(safeSegs, "/")
		if !objpolicy.IsAdmittedTreePath(safePath, object.ModeRegular) {
			rt.Fatalf("IsAdmittedTreePath(%q) = false, want true", safePath)
		}
		if !objpolicy.IsValidTagRefName(safePath) {
			rt.Fatalf("IsValidTagRefName(%q) = false, want true", safePath)
		}
	})
}

func TestMatchNTFSSpelling(t *testing.T) {
	t.Parallel()

	type metaSpec struct {
		dotWord        string
		first6         string
		stem           string
		afterBackslash bool
		combinedFn     func(string) bool
	}
	specs := []metaSpec{
		{".gitmodules", "gitmod", "gi7eba", true, objpolicy.IsProtectedGitmodulesName},
		{".gitattributes", "gitatt", "gi7d29", false, objpolicy.IsProtectedGitattributesName},
		{".gitignore", "gitign", "gi250a", false, objpolicy.IsProtectedGitignoreName},
		{".mailmap", "mailma", "maba30", false, objpolicy.IsProtectedMailmapName},
	}

	for _, sp := range specs {
		// Exact ASCII / case-folded spellings match BOTH HFS+ and NTFS.
		for _, both := range []string{sp.dotWord, strings.ToUpper(sp.dotWord)} {
			if !objpolicy.MatchHFSSpelling(both, sp.dotWord) {
				t.Fatalf("MatchHFSSpelling(%q, %q) = false, want true", both, sp.dotWord)
			}
			if !objpolicy.MatchNTFSSpelling(both, sp.dotWord, sp.first6, sp.stem, sp.afterBackslash) {
				t.Fatalf("MatchNTFSSpelling(%q, %q) = false, want true", both, sp.dotWord)
			}
			if !sp.combinedFn(both) {
				t.Fatalf("combinedFn(%q) = false, want true", both)
			}
		}

		// NTFS-only spellings (trailing dots/spaces, ADS, 8.3 shortnames, fallback stems).
		ntfsOnly := []string{
			sp.dotWord + ".",
			sp.dotWord + "   ",
			sp.dotWord + ". .:$DATA",
			strings.ToUpper(sp.first6) + "~1",
			sp.first6 + "~4.",
			strings.ToUpper(sp.stem) + "~1",
			sp.stem[:2] + "~90000",
			sp.stem[:4] + "~123:$DATA",
		}
		for _, s := range ntfsOnly {
			if objpolicy.MatchHFSSpelling(s, sp.dotWord) {
				t.Fatalf("MatchHFSSpelling(%q, %q) = true, want false on NTFS-only spelling", s, sp.dotWord)
			}
			if !objpolicy.MatchNTFSSpelling(s, sp.dotWord, sp.first6, sp.stem, sp.afterBackslash) {
				t.Fatalf("MatchNTFSSpelling(%q, %q) = false, want true", s, sp.dotWord)
			}
			if !sp.combinedFn(s) {
				t.Fatalf("combinedFn(%q) = false, want true", s)
			}
		}

		// HFS+-only zero-width / BOM spellings match HFS+ but NOT NTFS.
		hfsOnly := "\ufeff" + sp.dotWord[:2] + "\u200c" + sp.dotWord[2:]
		if !objpolicy.MatchHFSSpelling(hfsOnly, sp.dotWord) {
			t.Fatalf("MatchHFSSpelling(%q, %q) = false, want true", hfsOnly, sp.dotWord)
		}
		if objpolicy.MatchNTFSSpelling(hfsOnly, sp.dotWord, sp.first6, sp.stem, sp.afterBackslash) {
			t.Fatalf("MatchNTFSSpelling(%q, %q) = true, want false on HFS+-only spelling", hfsOnly, sp.dotWord)
		}
		if !sp.combinedFn(hfsOnly) {
			t.Fatalf("combinedFn(%q) = false, want true", hfsOnly)
		}

		// Backslash segment handling follows afterBackslash.
		withBackslash := `sub\` + sp.dotWord
		if got := objpolicy.MatchNTFSSpelling(withBackslash, sp.dotWord, sp.first6, sp.stem, true); !got {
			t.Fatalf("MatchNTFSSpelling(%q, afterBackslash=true) = false, want true", withBackslash)
		}
		if got := objpolicy.MatchNTFSSpelling(withBackslash, sp.dotWord, sp.first6, sp.stem, false); got {
			t.Fatalf("MatchNTFSSpelling(%q, afterBackslash=false) = true, want false", withBackslash)
		}

		// Out-of-range shortname indices must not match.
		for _, nonMatch := range []string{
			sp.first6 + "~0",
			sp.first6 + "~5",
			sp.stem + "~0",
			sp.dotWord + "x",
		} {
			if objpolicy.MatchNTFSSpelling(nonMatch, sp.dotWord, sp.first6, sp.stem, sp.afterBackslash) {
				t.Fatalf("MatchNTFSSpelling(%q, %q) = true, want false", nonMatch, sp.dotWord)
			}
		}
	}

	// Defensive bounds on short / empty parameters.
	if objpolicy.MatchNTFSSpelling("anything", "", "short", "short", true) {
		t.Fatal("MatchNTFSSpelling with empty/short pattern parameters matched unexpectedly")
	}

	rapid.Check(t, func(rt *rapid.T) {
		sp := rapid.SampledFrom(specs).Draw(rt, "spec")
		variant := rapid.IntRange(0, 3).Draw(rt, "variant")
		var base string
		switch variant {
		case 0:
			base = sp.dotWord
		case 1:
			n := rapid.IntRange(1, 4).Draw(rt, "shortIdx")
			base = fmt.Sprintf("%s~%d", sp.first6, n)
		case 2:
			tp := rapid.IntRange(1, 6).Draw(rt, "tp")
			firstDigit := rapid.IntRange(1, 9).Draw(rt, "d1")
			var suffix strings.Builder
			for i := tp + 2; i < 8; i++ {
				suffix.WriteByte(byte('0' + rapid.IntRange(0, 9).Draw(rt, fmt.Sprintf("d_%d", i))))
			}
			base = fmt.Sprintf("%s~%d%s", sp.stem[:tp], firstDigit, suffix.String())
		case 3:
			base = strings.ToUpper(sp.dotWord)
		}
		trail := rapid.SampledFrom([]string{"", ".", " ", ".. ", ":$DATA", ". :stream"}).Draw(rt, "trail")
		candidate := base + trail
		if sp.afterBackslash && rapid.Bool().Draw(rt, "useBackslash") {
			candidate = `prefix\` + candidate
		}
		if !objpolicy.MatchNTFSSpelling(candidate, sp.dotWord, sp.first6, sp.stem, sp.afterBackslash) {
			rt.Fatalf("expected MatchNTFSSpelling(%q, %q) = true", candidate, sp.dotWord)
		}
		wantCombined := objpolicy.MatchHFSSpelling(candidate, sp.dotWord) ||
			objpolicy.MatchNTFSSpelling(candidate, sp.dotWord, sp.first6, sp.stem, sp.afterBackslash)
		if sp.combinedFn(candidate) != wantCombined {
			rt.Fatalf("combinedFn(%q) disagreed with HFS||NTFS decomposition", candidate)
		}
	})
}
