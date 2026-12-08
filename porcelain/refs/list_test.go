package refs_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	porcrefs "github.com/greatliontech/git-go/porcelain/refs"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestListReferencesFiltersMetadataUpstreamAndSorting(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-ref-list",
		"REQ-porcelain-readonly",
		"REQ-porcelain-config",
	)

	rig := newRefsRig(t)
	c1 := rig.putCommit(t, map[string]string{"a.txt": "1\n"}, nil, "first subject\nfirst body\n", 1700000100)
	c2 := rig.putCommit(t, map[string]string{"a.txt": "2\n"}, []object.Commit{c1}, "second subject\n", 1700000200)
	c3 := rig.putCommit(t, map[string]string{"b.txt": "3\n"}, []object.Commit{c1}, "side subject\n", 1700000300)

	rig.setRef(t, "refs/heads/main", c2.ID())
	rig.setRef(t, "refs/heads/merged-topic", c1.ID())
	rig.setRef(t, "refs/heads/side", c3.ID())
	rig.setRef(t, "refs/remotes/origin/main", c1.ID())
	rig.cfg.branches["main"] = memBranchEntry{remote: "origin", merges: []string{"refs/heads/main"}}
	rig.cfg.branches["side"] = memBranchEntry{remote: ".", merges: []string{"refs/heads/main"}}

	tgt := rig.target(t)

	// Annotated + lightweight tags with natural version sort via tag.sort.
	tagger := merge.ActorFromIdentity(object.Identity{Name: "Tagger", Email: "t@example.com", When: object.RecordedTime{Seconds: 1700000500}})
	for _, tv := range []struct {
		name string
		id   object.ID
		ann  bool
	}{
		{"v1.10.0", c2.ID(), true},
		{"v1.2.0", c1.ID(), false},
		{"v1.2.0-rc1", c1.ID(), false},
	} {
		o := porcrefs.DefaultCreateTagOptions()
		o.Name = tv.name
		o.TargetID = tv.id
		if tv.ann {
			o.Annotated = true
			o.Tagger = tagger
			o.Message = []byte("annotated " + tv.name + "\n")
		}
		if _, err := porcrefs.CreateTag(rig.ctx, tgt, o); err != nil {
			t.Fatalf("CreateTag(%s): %v", tv.name, err)
		}
	}

	rig.cfg.tagSort = []settings.SortKey{{Field: settings.SortFieldVersionRefName}}
	rig.cfg.versionSuffixes = []string{"-rc"}
	tagList, err := porcrefs.ListReferences(rig.ctx, tgt, porcrefs.ListReferencesOptions{
		Namespace:       porcrefs.ListNamespaceTags,
		IncludeMetadata: true,
	})
	if err != nil {
		t.Fatalf("ListReferences(tags): %v", err)
	}
	var gotTags []string
	for _, r := range tagList.Records {
		gotTags = append(gotTags, r.ShortName)
	}
	if !slices.Equal(gotTags, []string{"v1.2.0-rc1", "v1.2.0", "v1.10.0"}) {
		t.Fatalf("sorted tags = %v, want [v1.2.0-rc1 v1.2.0 v1.10.0]", gotTags)
	}
	if tagList.Records[2].ObjectKind != object.KindTag || tagList.Records[2].PeeledID != c2.ID() {
		t.Fatalf("annotated tag record did not peel to c2: %+v", tagList.Records[2])
	}

	// Branch filters: MergedInto, NoMergedInto, Contains, NoContains, PointsAt, ForkedFrom, Upstream Ahead/Behind, Descending committerdate.
	mergedRes, err := porcrefs.ListReferences(rig.ctx, tgt, porcrefs.ListReferencesOptions{
		Namespace:          porcrefs.ListNamespaceBranches,
		MergedInto:         []string{"main"},
		IncludeMetadata:    true,
		IncludeUpstream:    true,
		IncludeAheadBehind: true,
		SortBy:             []settings.SortKey{{Field: settings.SortFieldCommitterDate, Descending: true}},
	})
	if err != nil {
		t.Fatalf("ListReferences(MergedInto main): %v", err)
	}
	var gotMerged []string
	for _, r := range mergedRes.Records {
		gotMerged = append(gotMerged, r.ShortName)
	}
	if !slices.Equal(gotMerged, []string{"main", "merged-topic"}) {
		t.Fatalf("MergedInto(main) = %v, want [main merged-topic]", gotMerged)
	}
	if !mergedRes.Records[0].Current || mergedRes.Records[0].Upstream == nil || mergedRes.Records[0].Upstream.Ahead != 1 || mergedRes.Records[0].Upstream.Behind != 0 {
		t.Fatalf("main upstream/current metadata = %+v (upstream=%+v)", mergedRes.Records[0], mergedRes.Records[0].Upstream)
	}

	noMergedRes, err := porcrefs.ListReferences(rig.ctx, tgt, porcrefs.ListReferencesOptions{
		Namespace:    porcrefs.ListNamespaceBranches,
		NoMergedInto: []string{"main"},
	})
	if err != nil || len(noMergedRes.Records) != 1 || noMergedRes.Records[0].ShortName != "side" {
		t.Fatalf("NoMergedInto(main) = (%+v, %v)", noMergedRes, err)
	}

	forkedRes, err := porcrefs.ListReferences(rig.ctx, tgt, porcrefs.ListReferencesOptions{
		Namespace:  porcrefs.ListNamespaceBranches,
		ForkedFrom: []string{"origin/*"},
	})
	if err != nil || len(forkedRes.Records) != 1 || forkedRes.Records[0].ShortName != "main" {
		t.Fatalf("ForkedFrom(origin/*) = (%+v, %v)", forkedRes, err)
	}

	pointsAtRes, err := porcrefs.ListReferences(rig.ctx, tgt, porcrefs.ListReferencesOptions{
		Namespace:   porcrefs.ListNamespaceTags,
		PointsAtIDs: []object.ID{c2.ID()},
	})
	if err != nil || len(pointsAtRes.Records) != 1 || pointsAtRes.Records[0].ShortName != "v1.10.0" {
		t.Fatalf("PointsAtIDs(c2) = (%+v, %v)", pointsAtRes, err)
	}

	containsIDRes, err := porcrefs.ListReferences(rig.ctx, tgt, porcrefs.ListReferencesOptions{
		Namespace:     porcrefs.ListNamespaceBranches,
		ContainsIDs:   []object.ID{c1.ID()},
		NoContainsIDs: []object.ID{c3.ID()},
	})
	if err != nil || len(containsIDRes.Records) != 2 {
		t.Fatalf("ContainsIDs/NoContainsIDs = (%+v, %v)", containsIDRes, err)
	}

	// Zero object.ID in any *IDs slice must fail preflight with ErrInvalidOptions (before ctx.Err()).
	for _, badOpts := range []porcrefs.ListReferencesOptions{
		{ContainsIDs: []object.ID{{}}},
		{NoContainsIDs: []object.ID{{}}},
		{MergedIntoIDs: []object.ID{{}}},
		{NoMergedIntoIDs: []object.ID{{}}},
		{PointsAtIDs: []object.ID{{}}},
		{Matchers: []pattern.Matcher{nil}},
		{Matchers: []pattern.Matcher{pattern.Func(nil)}},
		{ExcludeMatchers: []pattern.Matcher{pattern.Func(nil)}},
		{ForkedFromMatchers: []pattern.Matcher{pattern.Func(nil)}},
		{ForkedFromRefs: []reference.Name{{}}},
		{ForkedFromRefs: []reference.Name{reference.MustNewName("refs/tags/v1.2.0")}},
		{GlobCompiler: pattern.GlobCompilerFunc(nil)},
		{Patterns: []string{"*"}, GlobCompiler: pattern.GlobCompilerFunc(func(string, pattern.GlobOptions) (pattern.Matcher, error) { return nil, nil })},
	} {
		if _, err := porcrefs.ListReferences(rig.ctx, tgt, badOpts); !errors.Is(err, porcrefs.ErrInvalidOptions) {
			t.Fatalf("ListReferences(bad opts %+v) = %v, want ErrInvalidOptions", badOpts, err)
		}
	}

	// Pre-compiled Matchers, ExcludeMatchers, ForkedFromRefs, and ForkedFromMatchers.
	matcherRes, err := porcrefs.ListReferences(rig.ctx, tgt, porcrefs.ListReferencesOptions{
		Namespace: porcrefs.ListNamespaceBranches,
		Matchers: []pattern.Matcher{
			pattern.Func(func(s string) bool { return strings.HasPrefix(s, "m") }),
		},
		ExcludeMatchers: []pattern.Matcher{
			pattern.Func(func(s string) bool { return s == "merged-topic" }),
		},
	})
	if err != nil || len(matcherRes.Records) != 1 || matcherRes.Records[0].ShortName != "main" {
		t.Fatalf("ListReferences(Matchers + ExcludeMatchers) = (%+v, %v)", matcherRes, err)
	}

	forkedRefRes, err := porcrefs.ListReferences(rig.ctx, tgt, porcrefs.ListReferencesOptions{
		Namespace:      porcrefs.ListNamespaceBranches,
		ForkedFromRefs: []reference.Name{reference.MustNewName("refs/heads/main")},
	})
	if err != nil || len(forkedRefRes.Records) != 1 || forkedRefRes.Records[0].ShortName != "side" {
		t.Fatalf("ListReferences(ForkedFromRefs) = (%+v, %v)", forkedRefRes, err)
	}

	forkedMatcherRes, err := porcrefs.ListReferences(rig.ctx, tgt, porcrefs.ListReferencesOptions{
		Namespace: porcrefs.ListNamespaceBranches,
		ForkedFromMatchers: []pattern.Matcher{
			pattern.Func(func(s string) bool { return strings.HasPrefix(s, "origin/") }),
		},
	})
	if err != nil || len(forkedMatcherRes.Records) != 1 || forkedMatcherRes.Records[0].ShortName != "main" {
		t.Fatalf("ListReferences(ForkedFromMatchers) = (%+v, %v)", forkedMatcherRes, err)
	}
}
