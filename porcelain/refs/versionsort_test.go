package refs_test

import (
	"slices"
	"testing"

	porcrefs "github.com/greatliontech/git-go/porcelain/refs"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestCompareVersionDeterministicAndPrereleaseOrder(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-porcelain-ref-list")

	// Leading-zero digit runs compare fractionally, while non-leading-zero runs
	// compare as integers (`000 < 005 < 00 < 05 < 050 < 05a < 09 < 0 < 0a < 1 < 2 < 9 < 10`).
	input := []string{"10", "1", "0", "09", "9", "05", "005", "000", "00", "0a", "050", "05a", "2"}
	slices.SortFunc(input, func(a, b string) int {
		return porcrefs.CompareVersion(a, b, nil)
	})
	want := []string{"000", "005", "00", "05", "050", "05a", "09", "0", "0a", "1", "2", "9", "10"}
	if !slices.Equal(input, want) {
		t.Fatalf("fractional/integer sort = %v, want %v", input, want)
	}

	// Embedded multi-digit integers and shared integral prefixes.
	embedded := []string{"v1.100", "v1.10a", "v1.10", "v1.9", "v1.2", "v1.12", "v1.0a", "v1.0", "v1.00"}
	slices.SortFunc(embedded, func(a, b string) int {
		return porcrefs.CompareVersion(a, b, nil)
	})
	wantEmbedded := []string{"v1.00", "v1.0", "v1.0a", "v1.2", "v1.9", "v1.10", "v1.10a", "v1.12", "v1.100"}
	if !slices.Equal(embedded, wantEmbedded) {
		t.Fatalf("embedded version sort = %v, want %v", embedded, wantEmbedded)
	}

	// Prerelease suffixes (`versionsort.suffix`) place prereleases before final
	// release and respect configured suffix declaration order + empty-string post-release.
	tags := []string{"v1.0-post", "v1.0", "v1.0-rc2", "v1.0-rc10", "v1.0-alpha", "v1.0-beta"}
	suffixes := []string{"-alpha", "-beta", "-rc", "", "-post"}
	slices.SortFunc(tags, func(a, b string) int {
		return porcrefs.CompareVersion(a, b, suffixes)
	})
	wantTags := []string{"v1.0-alpha", "v1.0-beta", "v1.0-rc2", "v1.0-rc10", "v1.0", "v1.0-post"}
	if !slices.Equal(tags, wantTags) {
		t.Fatalf("prerelease sort = %v, want %v", tags, wantTags)
	}

	// Longer matching suffix at the same start wins regardless of declaration order.
	for _, order := range [][]string{
		{"-rc", "-rc-final"},
		{"-rc-final", "-rc"},
	} {
		// Compare "v1.0-rc-final" vs "v1.0-rc2":
		// "-rc-final" matches at index 4 (len 9), "-rc" matches at index 4 (len 3).
		// Declaration index decides order between the two distinct matched suffixes.
		got := porcrefs.CompareVersion("v1.0-rc-final", "v1.0-rc2", order)
		wantCmp := 1
		if order[0] == "-rc-final" {
			wantCmp = -1
		}
		if got != wantCmp {
			t.Fatalf("CompareVersion(v1.0-rc-final, v1.0-rc2, %v) = %d, want %d", order, got, wantCmp)
		}
	}

	// Earlier start index beats a later start index even if the later suffix is longer.
	// In "v1.0-alpha-extra" vs "v1.0-alpha", diffOff=10: "-alpha" starts at 4 (ends at 10)
	// on BOTH strings, so same confPos -> falls through to byte comparison ("v1.0-alpha" < "v1.0-alpha-extra").
	if got := porcrefs.CompareVersion("v1.0-alpha", "v1.0-alpha-extra", []string{"-alpha", "-extra"}); got >= 0 {
		t.Fatalf("CompareVersion(v1.0-alpha, v1.0-alpha-extra) = %d, want < 0", got)
	}

	// Duplicate suffix declaration uses first occurrence without misordering.
	if got := porcrefs.CompareVersion("v1.0-rc1", "v1.0-beta", []string{"-rc", "-beta", "-rc"}); got >= 0 {
		t.Fatalf("CompareVersion with duplicate suffix = %d, want < 0", got)
	}
}

func TestCompareVersionTotalOrderProperties(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		gen := rapid.StringMatching(`[a-z0-9.\-\x00]{0,12}`)
		a := gen.Draw(rt, "a")
		b := gen.Draw(rt, "b")
		c := gen.Draw(rt, "c")

		if got := porcrefs.CompareVersion(a, a, nil); got != 0 {
			rt.Fatalf("reflexivity failed for %q: %d", a, got)
		}
		ab := porcrefs.CompareVersion(a, b, nil)
		ba := porcrefs.CompareVersion(b, a, nil)
		if (ab == 0) != (a == b) {
			rt.Fatalf("identity of indiscernibles failed for %q vs %q: %d", a, b, ab)
		}
		if (ab < 0 && ba <= 0) || (ab > 0 && ba >= 0) || (ab == 0 && ba != 0) {
			rt.Fatalf("antisymmetry failed for %q vs %q: ab=%d ba=%d", a, b, ab, ba)
		}
		bc := porcrefs.CompareVersion(b, c, nil)
		ac := porcrefs.CompareVersion(a, c, nil)
		if ab < 0 && bc < 0 && ac >= 0 {
			rt.Fatalf("transitivity failed for %q < %q < %q (ac=%d)", a, b, c, ac)
		}
	})

	// Companion property check with random non-empty, duplicate, and empty prerelease suffixes:
	// reflexivity, identity of indiscernibles, and antisymmetry must hold for all pairs.
	rapid.Check(t, func(rt *rapid.T) {
		suffixGen := rapid.SampledFrom([]string{"", "-alpha", "-beta", "-rc", "-rc1", "-post", "."})
		suffixes := rapid.SliceOfN(suffixGen, 1, 5).Draw(rt, "suffixes")
		gen := rapid.StringMatching(`(v[0-9]{1,2}|-alpha|-beta|-rc|-rc1|-post|[0-9a-z.\-]){0,12}`)
		a := gen.Draw(rt, "a")
		b := gen.Draw(rt, "b")

		if got := porcrefs.CompareVersion(a, a, suffixes); got != 0 {
			rt.Fatalf("reflexivity failed for %q with suffixes=%v: %d", a, suffixes, got)
		}
		ab := porcrefs.CompareVersion(a, b, suffixes)
		ba := porcrefs.CompareVersion(b, a, suffixes)
		if (ab == 0) != (a == b) {
			rt.Fatalf("identity of indiscernibles failed for %q vs %q with suffixes=%v: %d", a, b, suffixes, ab)
		}
		if (ab < 0 && ba <= 0) || (ab > 0 && ba >= 0) || (ab == 0 && ba != 0) {
			rt.Fatalf("antisymmetry failed for %q vs %q with suffixes=%v: ab=%d ba=%d", a, b, suffixes, ab, ba)
		}
	})
}
