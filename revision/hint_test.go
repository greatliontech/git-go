package revision_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestDisambiguationHint(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-revision-hints")

	var zero revision.DisambiguationHint
	if zero != revision.HintNone || !zero.Valid() || zero.String() != "none" {
		t.Fatalf("zero DisambiguationHint = %v (%q, valid=%v), want HintNone (\"none\", true)", zero, zero.String(), zero.Valid())
	}

	known := []struct {
		hint revision.DisambiguationHint
		name string
	}{
		{hint: revision.HintNone, name: "none"},
		{hint: revision.HintCommit, name: "commit"},
		{hint: revision.HintCommittish, name: "committish"},
		{hint: revision.HintTree, name: "tree"},
		{hint: revision.HintTreeish, name: "treeish"},
		{hint: revision.HintBlob, name: "blob"},
	}

	for i, tc := range known {
		if int(tc.hint) != i {
			t.Fatalf("%s numeric value = %d, want %d", tc.name, tc.hint, i)
		}
		if !tc.hint.Valid() {
			t.Fatalf("%s Valid() = false, want true", tc.name)
		}
		if got := tc.hint.String(); got != tc.name {
			t.Fatalf("String() = %q, want %q", got, tc.name)
		}
		for _, variant := range []string{
			tc.name,
			strings.ToUpper(tc.name),
			strings.ToUpper(tc.name[:1]) + tc.name[1:],
		} {
			parsed, ok := revision.ParseDisambiguationHint(variant)
			if !ok || parsed != tc.hint {
				t.Fatalf("ParseDisambiguationHint(%q) = (%v, %v), want (%v, true)", variant, parsed, ok, tc.hint)
			}
		}
	}

	for _, raw := range []uint8{uint8(revision.HintBlob) + 1, 7, 42, 255} {
		h := revision.DisambiguationHint(raw)
		if h.Valid() {
			t.Fatalf("DisambiguationHint(%d).Valid() = true, want false", raw)
		}
		want := fmt.Sprintf("DisambiguationHint(%d)", raw)
		if got := h.String(); got != want {
			t.Fatalf("DisambiguationHint(%d).String() = %q, want %q", raw, got, want)
		}
	}

	for _, bad := range []string{
		"",
		"tag",
		"object",
		"commits",
		"commit-ish",
		"tree-ish",
		" commit",
		"commit ",
		"tr\xc5\xbf", // non-ASCII UTF-8 (Latin small letter long s)
		"commit\x00",
	} {
		if got, ok := revision.ParseDisambiguationHint(bad); ok || got != revision.HintNone {
			t.Fatalf("ParseDisambiguationHint(%q) = (%v, %v), want (HintNone, false)", bad, got, ok)
		}
	}
}

func TestTrackingSourceCapabilities(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-revision-tracking",
		"REQ-revision-tracking-input",
		"REQ-revision-tracking-compose",
	)

	// 1. Nil and non-nil TrackingSourceFunc.
	var nilFunc revision.TrackingSourceFunc
	var srcFromNilFunc revision.TrackingSource = nilFunc
	if got, ok := srcFromNilFunc.LookupBranchTracking("main"); ok || got != (revision.BranchTracking{}) {
		t.Fatalf("nil TrackingSourceFunc lookup = (%+v, %v), want zero/false", got, ok)
	}

	upMain := reference.MustNewName("refs/remotes/origin/main")
	pushMain := reference.MustNewName("refs/remotes/fork/main")
	fn := revision.TrackingSourceFunc(func(branch string) (revision.BranchTracking, bool) {
		if branch == "main" {
			return revision.BranchTracking{Upstream: upMain, Push: pushMain}, true
		}
		return revision.BranchTracking{}, false
	})
	if got, ok := fn.LookupBranchTracking("main"); !ok || got.Upstream != upMain || got.Push != pushMain {
		t.Fatalf("TrackingSourceFunc(main) = (%+v, %v)", got, ok)
	}
	if got, ok := fn.LookupBranchTracking("other"); ok || got != (revision.BranchTracking{}) {
		t.Fatalf("TrackingSourceFunc(other) = (%+v, %v), want zero/false", got, ok)
	}

	// 2. Nil, empty, and populated TrackingMap (preserving non-nil interface identity for nil map).
	var nilMap revision.TrackingMap
	var srcFromNilMap revision.TrackingSource = nilMap
	if srcFromNilMap == nil {
		t.Fatal("boxed nil TrackingMap must be non-nil TrackingSource")
	}
	if got, ok := srcFromNilMap.LookupBranchTracking("main"); ok || got != (revision.BranchTracking{}) {
		t.Fatalf("nil TrackingMap lookup = (%+v, %v), want zero/false", got, ok)
	}

	emptyMap := revision.TrackingMap{}
	if got, ok := emptyMap.LookupBranchTracking("main"); ok || got != (revision.BranchTracking{}) {
		t.Fatalf("empty TrackingMap lookup = (%+v, %v), want zero/false", got, ok)
	}

	popMap := revision.TrackingMap{
		"main":          {Upstream: upMain, Push: pushMain},
		"upstream-only": {Upstream: upMain},
		"push-only":     {Push: pushMain},
	}
	if got, ok := popMap.LookupBranchTracking("main"); !ok || got.Upstream != upMain || got.Push != pushMain {
		t.Fatalf("popMap[main] = (%+v, %v)", got, ok)
	}
	if got, ok := popMap.LookupBranchTracking("upstream-only"); !ok || got.Upstream != upMain || !got.Push.IsZero() {
		t.Fatalf("popMap[upstream-only] = (%+v, %v)", got, ok)
	}
	if got, ok := popMap.LookupBranchTracking("push-only"); !ok || !got.Upstream.IsZero() || got.Push != pushMain {
		t.Fatalf("popMap[push-only] = (%+v, %v)", got, ok)
	}
	// Literal short branch names: qualified spellings are not stripped by TrackingMap.
	if got, ok := popMap.LookupBranchTracking("refs/heads/main"); ok || got != (revision.BranchTracking{}) {
		t.Fatalf("popMap[refs/heads/main] = (%+v, %v), want zero/false", got, ok)
	}
}

func TestRapidHintAndTrackingSource(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-revision-hints",
		"REQ-revision-tracking",
		"REQ-revision-tracking-input",
		"REQ-revision-tracking-compose",
	)

	allHints := []revision.DisambiguationHint{
		revision.HintNone,
		revision.HintCommit,
		revision.HintCommittish,
		revision.HintTree,
		revision.HintTreeish,
		revision.HintBlob,
	}

	rapid.Check(t, func(rt *rapid.T) {
		rawHint := rapid.Uint8().Draw(rt, "rawHint")
		h := revision.DisambiguationHint(rawHint)
		if rawHint <= uint8(revision.HintBlob) {
			if !h.Valid() {
				rt.Fatalf("hint %d expected Valid()", rawHint)
			}
			base := h.String()
			mask := rapid.Uint16().Draw(rt, "caseMask")
			var mixed strings.Builder
			for i := 0; i < len(base); i++ {
				ch := base[i]
				if (mask>>uint(i%16))&1 == 1 {
					ch -= 'a' - 'A'
				}
				mixed.WriteByte(ch)
			}
			got, ok := revision.ParseDisambiguationHint(mixed.String())
			if !ok || got != h {
				rt.Fatalf("ParseDisambiguationHint(%q) = (%v, %v), want (%v, true)", mixed.String(), got, ok, h)
			}
		} else {
			if h.Valid() {
				rt.Fatalf("hint %d expected !Valid()", rawHint)
			}
			want := fmt.Sprintf("DisambiguationHint(%d)", rawHint)
			if got := h.String(); got != want {
				rt.Fatalf("String() = %q, want %q", got, want)
			}
		}

		arb := rapid.String().Draw(rt, "arb")
		gotArb, okArb := revision.ParseDisambiguationHint(arb)
		var wantHint revision.DisambiguationHint
		wantOK := false
		isASCII := true
		for i := 0; i < len(arb); i++ {
			if arb[i] >= 0x80 {
				isASCII = false
				break
			}
		}
		if isASCII {
			lower := strings.ToLower(arb)
			for _, cand := range allHints {
				if lower == cand.String() {
					wantHint = cand
					wantOK = true
					break
				}
			}
		}
		if okArb != wantOK || gotArb != wantHint {
			rt.Fatalf("ParseDisambiguationHint(%q) = (%v, %v), want (%v, %v)", arb, gotArb, okArb, wantHint, wantOK)
		}

		entries := rapid.MapOf(
			rapid.StringMatching(`[a-z0-9/_-]{1,16}`),
			rapid.Custom(func(rt *rapid.T) revision.BranchTracking {
				var bt revision.BranchTracking
				if rapid.Bool().Draw(rt, "hasUp") {
					bt.Upstream = reference.MustNewName("refs/remotes/origin/" + rapid.StringMatching(`[a-z0-9]{1,8}`).Draw(rt, "up"))
				}
				if rapid.Bool().Draw(rt, "hasPush") {
					bt.Push = reference.MustNewName("refs/remotes/push/" + rapid.StringMatching(`[a-z0-9]{1,8}`).Draw(rt, "push"))
				}
				return bt
			}),
		).Draw(rt, "trackingMap")

		tm := revision.TrackingMap(entries)
		fn := revision.TrackingSourceFunc(tm.LookupBranchTracking)
		query := rapid.StringMatching(`[a-z0-9/_-]{0,16}`).Draw(rt, "query")
		gotMap, okMap := tm.LookupBranchTracking(query)
		gotFn, okFn := fn.LookupBranchTracking(query)
		wantVal, wantFound := entries[query]
		if okMap != wantFound || gotMap != wantVal || okFn != wantFound || gotFn != wantVal {
			rt.Fatalf("lookup(%q): map=(%+v,%v) fn=(%+v,%v) want=(%+v,%v)",
				query, gotMap, okMap, gotFn, okFn, wantVal, wantFound)
		}
	})
}
