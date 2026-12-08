package settings_test

import (
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestSortFieldAndParseSortSpec(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-porcelain-ref-list")

	for _, tc := range []struct {
		raw  string
		want settings.SortKey
		ok   bool
		str  string
	}{
		{"refname", settings.SortKey{Field: settings.SortFieldRefName}, true, "refname"},
		{"+v:refname", settings.SortKey{Field: settings.SortFieldVersionRefName}, true, "version:refname"},
		{"-version:refname", settings.SortKey{Field: settings.SortFieldVersionRefName, Descending: true}, true, "-version:refname"},
		{"-committerdate", settings.SortKey{Field: settings.SortFieldCommitterDate, Descending: true}, true, "-committerdate"},
		{"objectsize", settings.SortKey{Field: settings.SortFieldObjectSize}, true, "objectsize"},
		{"authordate", settings.SortKey{Field: settings.SortFieldAuthorDate}, true, "authordate"},
		{"taggerdate", settings.SortKey{Field: settings.SortFieldTaggerDate}, true, "taggerdate"},
		{"creatordate", settings.SortKey{Field: settings.SortFieldCreatorDate}, true, "creatordate"},
		{"bogus", settings.SortKey{}, false, ""},
	} {
		got, ok := settings.ParseSortSpec(tc.raw)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("ParseSortSpec(%q) = (%+v, %v), want (%+v, %v)", tc.raw, got, ok, tc.want, tc.ok)
		}
		if ok && (!got.Field.Valid() || got.String() != tc.str) {
			t.Fatalf("SortKey.String() = %q, want %q", got.String(), tc.str)
		}
	}
	if settings.SortField(0).Valid() {
		t.Fatalf("expected zero SortField invalid")
	}
}

func TestParseSortSpecRapidProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-porcelain-ref-list")

	validSpecs := []struct {
		raw   string
		field settings.SortField
	}{
		{"refname", settings.SortFieldRefName},
		{"version:refname", settings.SortFieldVersionRefName},
		{"v:refname", settings.SortFieldVersionRefName},
		{"objectsize", settings.SortFieldObjectSize},
		{"authordate", settings.SortFieldAuthorDate},
		{"committerdate", settings.SortFieldCommitterDate},
		{"taggerdate", settings.SortFieldTaggerDate},
		{"creatordate", settings.SortFieldCreatorDate},
	}

	rapid.Check(t, func(rt *rapid.T) {
		entry := rapid.SampledFrom(validSpecs).Draw(rt, "entry")
		prefix := rapid.SampledFrom([]string{"", "+", "-"}).Draw(rt, "prefix")
		padLeft := rapid.SampledFrom([]string{"", " ", "\t"}).Draw(rt, "padLeft")
		padRight := rapid.SampledFrom([]string{"", " ", "\t"}).Draw(rt, "padRight")

		token := padLeft + prefix + entry.raw + padRight
		got, ok := settings.ParseSortSpec(token)
		if !ok {
			rt.Fatalf("ParseSortSpec(%q) rejected valid spec", token)
		}
		if got.Field != entry.field || got.Descending != (prefix == "-") {
			rt.Fatalf("ParseSortSpec(%q) = %+v, want field=%v desc=%v", token, got, entry.field, prefix == "-")
		}
		roundTrip, rtOK := settings.ParseSortSpec(got.String())
		if !rtOK || roundTrip != got {
			rt.Fatalf("round-trip ParseSortSpec(%q) = (%+v, %v), want (%+v, true)", got.String(), roundTrip, rtOK, got)
		}

		// Uppercase field names and arbitrary unknown tokens must be rejected.
		if _, upperOK := settings.ParseSortSpec(prefix + strings.ToUpper(entry.raw)); upperOK {
			rt.Fatalf("ParseSortSpec(%q) unexpectedly accepted uppercase field name", prefix+strings.ToUpper(entry.raw))
		}
		bad := "invalid-" + rapid.StringMatching(`[a-z0-9]{1,8}`).Draw(rt, "bad")
		if _, badOK := settings.ParseSortSpec(bad); badOK {
			rt.Fatalf("ParseSortSpec(%q) unexpectedly succeeded", bad)
		}
	})
}
