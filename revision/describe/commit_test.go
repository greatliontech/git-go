package describe_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/describe"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestValidateOptionsAndPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-describe-inputs",
		"REQ-describe-candidates",
		"REQ-describe-abbreviation",
		"REQ-describe-precedence",
		"REQ-describe-endings",
		"REQ-describe-release",
	)

	def := describe.DefaultOptions()
	if def.Scope != describe.ScopeAnnotatedTags ||
		def.MaxCandidates != describe.DefaultMaxCandidates ||
		def.SuppressSuffix ||
		def.Abbreviator != nil ||
		def.DirtySuffix != describe.DefaultDirtySuffix ||
		def.BrokenSuffix != describe.DefaultBrokenSuffix ||
		def.StatusProbe != nil || def.CheckBroken {
		t.Fatalf("DefaultOptions() = %+v", def)
	}
	if err := describe.ValidateOptions(def); err != nil {
		t.Fatalf("ValidateOptions(default) = %v", err)
	}
	if err := describe.ValidateOptions(describe.Options{}); err != nil {
		t.Fatalf("ValidateOptions(zero) = %v", err)
	}
	for _, limit := range []int{29, 64, 100} {
		o := describe.DefaultOptions()
		o.MaxCandidates = limit
		if err := describe.ValidateOptions(o); err != nil {
			t.Fatalf("ValidateOptions(MaxCandidates=%d) = %v, want nil", limit, err)
		}
	}

	invalidOpts := []struct {
		name string
		mod  func(*describe.Options)
	}{
		{"invalid scope", func(o *describe.Options) { o.Scope = describe.NameScope(99) }},
		{"negative candidates", func(o *describe.Options) { o.MaxCandidates = -1 }},
		{"long with suppress suffix", func(o *describe.Options) { o.Long = true; o.SuppressSuffix = true }},
		{"typed-nil abbreviator func", func(o *describe.Options) { o.Abbreviator = object.IDAbbreviatorFunc(nil) }},
		{"broken without probe", func(o *describe.Options) { o.CheckBroken = true }},
		{"typed-nil status probe func", func(o *describe.Options) {
			o.StatusProbe = describe.StatusProbeFunc(nil)
		}},
		{"nil include matcher", func(o *describe.Options) { o.Include = []pattern.Matcher{nil} }},
		{"typed-nil include pattern func", func(o *describe.Options) { o.Include = []pattern.Matcher{pattern.Func(nil)} }},
		{"nil exclude matcher", func(o *describe.Options) { o.Exclude = []pattern.Matcher{nil} }},
		{"typed-nil exclude pattern func", func(o *describe.Options) { o.Exclude = []pattern.Matcher{pattern.Func(nil)} }},
	}
	for _, tc := range invalidOpts {
		opts := describe.DefaultOptions()
		tc.mod(&opts)
		if err := describe.ValidateOptions(opts); !errors.Is(err, describe.ErrInvalidOptions) {
			t.Fatalf("%s: ValidateOptions = %v, want ErrInvalidOptions", tc.name, err)
		}
	}

	// Direct StatusProbeFunc(nil) call checks.
	var nilProbe describe.StatusProbeFunc
	mustPanicNilContext(t, "StatusProbeFunc(nil).CheckWorktreeDirty(nil)", func() {
		_, _ = nilProbe.CheckWorktreeDirty(nil)
	})
	if _, err := nilProbe.CheckWorktreeDirty(context.Background()); !errors.Is(err, describe.ErrInvalidOptions) {
		t.Fatalf("nil StatusProbeFunc.CheckWorktreeDirty = %v, want ErrInvalidOptions", err)
	}

	store := newMemObjectStore(object.SHA1)
	c1 := makeCommit(t, store, 1000, "c1", map[string]string{"a.txt": "1\n"})
	refs := newMemRefView(object.SHA1)
	refs.scanErr = errors.New("must not scan before precedence checks")

	mustPanicNilContext(t, "Describe(nil ctx)", func() {
		_, _ = describe.Describe(nil, store, refs, c1, def)
	})

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	// Invalid options, nil stores, nil/null/mismatched commit MUST return
	// ErrInvalidOptions BEFORE context.Canceled!
	badOpts := def
	badOpts.MaxCandidates = -1
	if _, err := describe.Describe(canceledCtx, store, refs, c1, badOpts); !errors.Is(err, describe.ErrInvalidOptions) {
		t.Fatalf("Describe(badOpts, canceled) = %v, want ErrInvalidOptions", err)
	}
	if _, err := describe.Describe(canceledCtx, nil, refs, c1, def); !errors.Is(err, describe.ErrInvalidOptions) {
		t.Fatalf("Describe(nil objs, canceled) = %v, want ErrInvalidOptions", err)
	}
	if _, err := describe.Describe(canceledCtx, store, nil, c1, def); !errors.Is(err, describe.ErrInvalidOptions) {
		t.Fatalf("Describe(nil refs, canceled) = %v, want ErrInvalidOptions", err)
	}
	if _, err := describe.Describe(canceledCtx, store, refs, nil, def); !errors.Is(err, describe.ErrInvalidOptions) {
		t.Fatalf("Describe(nil commit, canceled) = %v, want ErrInvalidOptions", err)
	}

	sha256Store := newMemObjectStore(object.SHA256)
	c256 := makeCommit(t, sha256Store, 1000, "c256", map[string]string{"a.txt": "1\n"})
	if _, err := describe.Describe(canceledCtx, store, refs, c256, def); !errors.Is(err, describe.ErrInvalidOptions) || !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("Describe(format mismatch, canceled) = %v, want ErrInvalidOptions+ErrFormatMismatch", err)
	}

	// Valid options + valid inputs on canceledCtx MUST return context.Canceled
	// BEFORE reading refs (refs.scanErr is set above!).
	if _, err := describe.Describe(canceledCtx, store, refs, c1, def); !errors.Is(err, context.Canceled) {
		t.Fatalf("Describe(valid, canceled) = %v, want context.Canceled", err)
	}
}

func TestExactMatchNestedTagsAndFallback(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-describe-exact",
		"REQ-describe-render",
		"REQ-describe-fallback",
		"REQ-describe-abbreviation",
		"REQ-describe-live",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)
	c1 := makeCommit(t, store, 1000, "c1", map[string]string{"a.txt": "1\n"})
	c2 := makeCommit(t, store, 2000, "c2", map[string]string{"a.txt": "2\n"}, c1)

	tSec1 := int64(1100)
	tSec2 := int64(1200)
	innerTag := makeAnnotatedTag(t, store, "inner-v1", c1, &tSec1, "inner")
	outerTag := makeAnnotatedTag(t, store, "v1.0", innerTag, &tSec2, "outer nested tag")

	refs := describe.SliceScanner([]reference.Ref{
		makeDirectRef("refs/tags/v1.0", outerTag.ID()),
		makeDirectRef("refs/tags/lw-c2", c2.ID()),
	})

	// 1. Exact match without Long renders DisplayName alone with VisitedCommits == 0.
	resExact, err := describe.Describe(ctx, store, refs, c1, describe.DefaultOptions())
	if err != nil {
		t.Fatalf("Describe(exact): %v", err)
	}
	if resExact.Identifier != "v1.0" || resExact.Distance != 0 || resExact.VisitedCommits != 0 || resExact.AbbreviatedID != "" {
		t.Fatalf("exact match = %+v", resExact)
	}

	// 2. Exact match WITH Long on nested tag uses outerTag's immediate target ID
	// (innerTag.ID()), NOT c1.ID()!
	longOpts := describe.DefaultOptions()
	longOpts.Long = true
	longOpts.Abbreviator = object.UniqueIDAbbreviator(store, 8, 0, object.SHA1)
	resNestedLong, err := describe.Describe(ctx, store, refs, c1, longOpts)
	if err != nil {
		t.Fatalf("Describe(nested exact long): %v", err)
	}
	wantSuffix := innerTag.ID().String()[:8]
	if resNestedLong.Identifier != "v1.0-0-g"+wantSuffix || resNestedLong.AbbreviatedID != wantSuffix {
		t.Fatalf("nested exact long = %+v, want v1.0-0-g%s", resNestedLong, wantSuffix)
	}

	// 3. Exact match WITH Long on lightweight tag uses commit ID (c2.ID()).
	lwLong := longOpts
	lwLong.Scope = describe.ScopeAllTags
	resLWLong, err := describe.Describe(ctx, store, refs, c2, lwLong)
	if err != nil {
		t.Fatalf("Describe(lw exact long): %v", err)
	}
	wantC2Pfx := c2.ID().String()[:8]
	if resLWLong.Identifier != "lw-c2-0-g"+wantC2Pfx {
		t.Fatalf("lw exact long = %+v, want lw-c2-0-g%s", resLWLong, wantC2Pfx)
	}

	// 4. MaxCandidates == 0 (exact-match mode) fails with ReasonNoExactMatch on c2
	// in ScopeAnnotatedTags EVEN when Fallback == true!
	exactOnly := describe.DefaultOptions()
	exactOnly.MaxCandidates = 0
	exactOnly.Fallback = true
	_, err = describe.Describe(ctx, store, refs, c2, exactOnly)
	var cdErr *describe.CannotDescribeError
	if !errors.As(err, &cdErr) || cdErr.Reason != describe.ReasonNoExactMatch || cdErr.Subject != c2.ID() {
		t.Fatalf("exact-match failure = (%+v, %v), want ReasonNoExactMatch", cdErr, err)
	}

	// 5. ScopeAnnotatedTags with only lightweight tags reachable fails with
	// ReasonNoAnnotatedTags and exact UnannotatedSeen count!
	c3 := makeCommit(t, store, 3000, "orphan-root", map[string]string{"b.txt": "1\n"})
	c4 := makeCommit(t, store, 4000, "orphan-tip", map[string]string{"b.txt": "2\n"}, c3)
	lwOnlyRefs := describe.SliceScanner([]reference.Ref{
		makeDirectRef("refs/tags/lw-root", c3.ID()),
	})
	_, err = describe.Describe(ctx, store, lwOnlyRefs, c4, describe.DefaultOptions())
	if !errors.As(err, &cdErr) || cdErr.Reason != describe.ReasonNoAnnotatedTags || cdErr.UnannotatedSeen != 1 {
		t.Fatalf("no-annotated-tags failure = (%+v, %v), want ReasonNoAnnotatedTags UnannotatedSeen=1", cdErr, err)
	}

	// 6. Empty inventory without Fallback fails with ReasonNoNames; with Fallback
	// returns abbreviated commit ID alone (or full width when SuppressSuffix is true).
	emptyRefs := describe.SliceScanner(nil)
	_, err = describe.Describe(ctx, store, emptyRefs, c4, describe.DefaultOptions())
	if !errors.As(err, &cdErr) || cdErr.Reason != describe.ReasonNoNames {
		t.Fatalf("no-names failure = (%+v, %v), want ReasonNoNames", cdErr, err)
	}

	fbOpts := describe.DefaultOptions()
	fbOpts.Fallback = true
	resFB, err := describe.Describe(ctx, store, emptyRefs, c4, fbOpts)
	if err != nil {
		t.Fatalf("Describe(fallback): %v", err)
	}
	if !resFB.FallbackUsed || resFB.Match != nil || resFB.Distance != 0 || resFB.Identifier != c4.ID().String()[:7] {
		t.Fatalf("fallback result = %+v", resFB)
	}

	fbFullOpts := fbOpts
	fbFullOpts.SuppressSuffix = true
	resFBFull, err := describe.Describe(ctx, store, emptyRefs, c4, fbFullOpts)
	if err != nil || resFBFull.Identifier != c4.ID().String() {
		t.Fatalf("fallback SuppressSuffix=true = (%+v, %v), want full hex %s", resFBFull, err, c4.ID())
	}

	// 7. Unpersisted in-memory queryCommit matches exact candidates at Distance == 0
	// (both via direct ref and via persisted annotated tag targeting the unpersisted commit).
	unpersistedIdent := testIdent("InMem", 5000)
	unpersistedQuery, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      buildTreeFromFiles(t, store, map[string]string{"inmem.txt": "exact\n"}),
		Parents:   []object.Commit{c1},
		Author:    unpersistedIdent,
		Committer: unpersistedIdent,
		Message:   object.NewStringContent("unpersisted exact\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	inMemDirectRefs := describe.SliceScanner([]reference.Ref{
		makeDirectRef("refs/tags/lw-inmem", unpersistedQuery.ID()),
	})
	allTagsExact := describe.DefaultOptions()
	allTagsExact.Scope = describe.ScopeAllTags
	resInMemLW, err := describe.Describe(ctx, store, inMemDirectRefs, unpersistedQuery, allTagsExact)
	if err != nil || resInMemLW.Identifier != "lw-inmem" || resInMemLW.Distance != 0 || resInMemLW.VisitedCommits != 0 {
		t.Fatalf("Describe(unpersisted exact direct ref) = (%+v, %v), want lw-inmem distance 0", resInMemLW, err)
	}

	tSecInMem := int64(5100)
	annTagToInMem := makeAnnotatedTag(t, store, "v-inmem", unpersistedQuery, &tSecInMem, "tag to unpersisted commit")
	inMemAnnRefs := describe.SliceScanner([]reference.Ref{
		makeDirectRef("refs/tags/v-inmem", annTagToInMem.ID()),
	})
	resInMemAnn, err := describe.Describe(ctx, store, inMemAnnRefs, unpersistedQuery, describe.DefaultOptions())
	if err != nil || resInMemAnn.Identifier != "v-inmem" || resInMemAnn.Distance != 0 || resInMemAnn.VisitedCommits != 0 {
		t.Fatalf("Describe(unpersisted exact annotated tag) = (%+v, %v), want v-inmem distance 0", resInMemAnn, err)
	}
}

func TestSearchWalkDepthFinishAndFirstParent(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-describe-walk",
		"REQ-describe-depth",
		"REQ-describe-search-stop",
		"REQ-describe-winner",
		"REQ-describe-depth-finish",
		"REQ-describe-search-data",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	// Graph:
	//   root (T=100, tag v0)
	//    ├── a1 (T=200, tag v1) ── a2 (T=400) ──┐
	//    └── b1 (T=300) ────────── b2 (T=500) ──┴── merge (T=600, first-parent=a2, second-parent=b2)
	root := makeCommit(t, store, 100, "root", map[string]string{"f.txt": "0\n"})
	a1 := makeCommit(t, store, 200, "a1", map[string]string{"f.txt": "a1\n"}, root)
	b1 := makeCommit(t, store, 300, "b1", map[string]string{"f.txt": "b1\n"}, root)
	a2 := makeCommit(t, store, 400, "a2", map[string]string{"f.txt": "a2\n"}, a1)
	b2 := makeCommit(t, store, 500, "b2", map[string]string{"f.txt": "b2\n"}, b1)
	merge := makeCommit(t, store, 600, "merge", map[string]string{"f.txt": "m\n"}, a2, b2)

	t0, t1 := int64(100), int64(200)
	tagV0 := makeAnnotatedTag(t, store, "v0", root, &t0, "v0")
	tagV1 := makeAnnotatedTag(t, store, "v1", a1, &t1, "v1")
	// Add a lightweight tag on b2 to verify nearer lightweight beats farther annotated in ScopeAllTags!
	refs := describe.SliceScanner([]reference.Ref{
		makeDirectRef("refs/tags/v0", tagV0.ID()),
		makeDirectRef("refs/tags/v1", tagV1.ID()),
		makeDirectRef("refs/tags/lw-b2", b2.ID()),
	})

	// 1. Default ScopeAnnotatedTags on merge:
	// Ancestors of merge not in ancestors(a1) = {merge, a2, b2, b1} -> Distance == 4!
	resMerge, err := describe.Describe(ctx, store, refs, merge, describe.DefaultOptions())
	if err != nil {
		t.Fatalf("Describe(merge): %v", err)
	}
	if resMerge.Match == nil || resMerge.Match.DisplayName != "v1" || resMerge.Distance != 4 {
		t.Fatalf("Describe(merge) = %+v, want v1 distance 4", resMerge)
	}

	// 2. ScopeAllTags: nearer lightweight tag lw-b2 (excludes {b2, b1, root}, leaving {merge, a2, a1} -> Distance == 3?
	// Wait: ancestors(merge) = {merge, a2, a1, b2, b1, root} (6 commits); ancestors(b2) = {b2, b1, root} (3 commits);
	// |ancestors(merge) \ ancestors(b2)| = 3 < 4, so lw-b2 wins with Distance == 3!).
	allTagsOpts := describe.DefaultOptions()
	allTagsOpts.Scope = describe.ScopeAllTags
	resAllTags, err := describe.Describe(ctx, store, refs, merge, allTagsOpts)
	if err != nil {
		t.Fatalf("Describe(ScopeAllTags): %v", err)
	}
	if resAllTags.Match == nil || resAllTags.Match.DisplayName != "lw-b2" || resAllTags.Distance != 3 {
		t.Fatalf("Describe(ScopeAllTags) = %+v, want lw-b2 distance 3", resAllTags)
	}

	// 3. FirstParent mode honors first-parent edges consistently through both
	// discovery and depth completion (REQ-describe-depth-finish): on merge
	// (first-parent=a2->a1[v1]->root, second-parent=b2[lw-b2]->b1->root),
	// FirstParent=true ignores b2/b1 completely and finds v1 at exact
	// first-parent distance 2 ({merge, a2}), even with ScopeAllTags and
	// MaxCandidates=1!
	fpOpts := describe.DefaultOptions()
	fpOpts.Scope = describe.ScopeAllTags
	fpOpts.FirstParent = true
	fpOpts.MaxCandidates = 1
	fpOpts.SuppressSuffix = true
	resFP, err := describe.Describe(ctx, store, refs, merge, fpOpts)
	if err != nil {
		t.Fatalf("Describe(FirstParent): %v", err)
	}
	if resFP.Identifier != "v1" || resFP.Distance != 2 || resFP.VisitedCommits != 3 {
		t.Fatalf("Describe(FirstParent) = %+v, want v1 distance 2 visited 3", resFP)
	}

	// Candidate-limit stopping point (MaxCandidates=1 with 2 eligible tags):
	pRoot := makeCommit(t, store, 10, "pRoot", map[string]string{"p.txt": "0\n"})
	pSide := makeCommit(t, store, 20, "pSide", map[string]string{"p.txt": "side\n"}, pRoot)
	pMain := makeCommit(t, store, 30, "pMain", map[string]string{"p.txt": "main\n"}, pRoot)
	xMerge := makeCommit(t, store, 40, "xMerge", map[string]string{"p.txt": "xm\n"}, pMain, pSide)
	yTagged := makeCommit(t, store, 50, "yTagged", map[string]string{"p.txt": "yt\n"}, pRoot)
	top := makeCommit(t, store, 60, "top", map[string]string{"p.txt": "top\n"}, xMerge, yTagged)

	// With FirstParent=false, MaxCandidates=1, tags on yTagged (lw-y) and pRoot (lw-root):
	// Phase 1 discovers lw-y on yTagged (T=50), then stops on xMerge (T=40) due
	// to MaxCandidates=1 (StoppedAt = xMerge). Phase 2 completes exact distance
	// over {top, xMerge, pMain, pSide} -> Distance == 4!
	exhaustRefs := describe.SliceScanner([]reference.Ref{
		makeDirectRef("refs/tags/lw-y", yTagged.ID()),
		makeDirectRef("refs/tags/lw-root", pRoot.ID()),
	})
	exhaustOpts := describe.DefaultOptions()
	exhaustOpts.Scope = describe.ScopeAllTags
	exhaustOpts.MaxCandidates = 1
	exhaustOpts.SuppressSuffix = true
	resExhaust, err := describe.Describe(ctx, store, exhaustRefs, top, exhaustOpts)
	if err != nil {
		t.Fatalf("Describe(exhaust): %v", err)
	}
	if resExhaust.Identifier != "lw-y" || resExhaust.Distance != 4 || resExhaust.StoppedAt != xMerge.ID() {
		t.Fatalf("Describe(exhaust) = %+v, want Distance=4 StoppedAt=%s", resExhaust, xMerge.ID())
	}

	// 4. Clock-skewed DAG where shared ancestor has a NEWER timestamp than its
	// descendants (so skewRoot is popped and expanded BEFORE skewLeft is
	// discovered): upward/monotone bitset propagation must still exclude
	// skewRoot from skewLeft's exact distance!
	skewRoot := makeCommit(t, store, 900, "skewRoot", map[string]string{"s.txt": "0\n"})
	skewLeft := makeCommit(t, store, 200, "skewLeft", map[string]string{"s.txt": "L\n"}, skewRoot)
	skewRight := makeCommit(t, store, 400, "skewRight", map[string]string{"s.txt": "R\n"}, skewRoot)
	skewTip := makeCommit(t, store, 500, "skewTip", map[string]string{"s.txt": "T\n"}, skewLeft, skewRight)
	skewRefs := describe.SliceScanner([]reference.Ref{
		makeDirectRef("refs/tags/lw-left", skewLeft.ID()),
	})
	resSkew, err := describe.Describe(ctx, store, skewRefs, skewTip, exhaustOpts)
	if err != nil {
		t.Fatalf("Describe(skew): %v", err)
	}
	// Ancestors of skewTip not in ancestors(skewLeft) = {skewTip, skewRight} -> Distance == 2!
	if resSkew.Identifier != "lw-left" || resSkew.Distance != 2 {
		t.Fatalf("Describe(skew) = %+v, want lw-left distance 2", resSkew)
	}

	// 5. Unpersisted in-memory commit whose parent lives in store, and missing LazyCommit!
	unpersistedIdent := testIdent("Author", 700)
	unpersistedCommit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      buildTreeFromFiles(t, store, map[string]string{"u.txt": "1\n"}),
		Parents:   []object.Commit{a1},
		Author:    unpersistedIdent,
		Committer: unpersistedIdent,
		Message:   object.NewStringContent("in-memory commit\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	noSfx := describe.DefaultOptions()
	noSfx.SuppressSuffix = true
	resInMem, err := describe.Describe(ctx, store, refs, unpersistedCommit, noSfx)
	if err != nil || resInMem.Identifier != "v1" || resInMem.Distance != 1 {
		t.Fatalf("Describe(in-memory commit) = (%+v, %v), want v1 distance 1", resInMem, err)
	}

	missingLazy, err := revision.LazyCommit(mustHexID(t, object.SHA1, 0xee), store)
	if err != nil {
		t.Fatal(err)
	}
	fbAlways := describe.DefaultOptions()
	fbAlways.Fallback = true
	if _, err := describe.Describe(ctx, store, refs, missingLazy, fbAlways); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("Describe(missing LazyCommit) = %v, want object.ErrNotFound", err)
	}

	// 6. Exact distance ranking (REQ-describe-winner): v2 (exact distance 3:
	// {nrC5, nrC4, nrC3}) beats v3 (exact distance 4: {nrC5, nrC4, nrC2, nrC1})
	// even though v3 is discovered first; StoppedAt remains unset because
	// MaxCandidates (10) was not reached.
	nrStore := newMemObjectStore(object.SHA1)
	nrC0 := makeCommit(t, nrStore, 1000, "nr0", map[string]string{"n.txt": "0\n"})
	nrC1 := makeCommit(t, nrStore, 1010, "nr1", map[string]string{"n.txt": "1\n"}, nrC0)
	nrC2 := makeCommit(t, nrStore, 1020, "nr2", map[string]string{"n.txt": "2\n"}, nrC1)
	nrC3 := makeCommit(t, nrStore, 1030, "nr3", map[string]string{"n.txt": "3\n"}, nrC0)
	nrC4 := makeCommit(t, nrStore, 1040, "nr4", map[string]string{"n.txt": "4\n"}, nrC2, nrC3)
	nrC5 := makeCommit(t, nrStore, 1050, "nr5", map[string]string{"n.txt": "5\n"}, nrC4)
	tsV2, tsV3 := int64(2002), int64(2003)
	nrTagV2 := makeAnnotatedTag(t, nrStore, "v2", nrC2, &tsV2, "v2")
	nrTagV3 := makeAnnotatedTag(t, nrStore, "v3", nrC3, &tsV3, "v3")
	nrRefs := describe.SliceScanner([]reference.Ref{
		makeDirectRef("refs/tags/v2", nrTagV2.ID()),
		makeDirectRef("refs/tags/v3", nrTagV3.ID()),
	})
	resExactRank, err := describe.Describe(ctx, nrStore, nrRefs, nrC5, noSfx)
	if err != nil {
		t.Fatalf("Describe(exact-rank): %v", err)
	}
	if resExactRank.Identifier != "v2" ||
		resExactRank.Distance != 3 ||
		resExactRank.StoppedAt.IsSet() ||
		len(resExactRank.Candidates) != 2 ||
		resExactRank.Candidates[0].DisplayName != "v2" ||
		resExactRank.Candidates[0].Depth != 3 ||
		resExactRank.Candidates[1].DisplayName != "v3" ||
		resExactRank.Candidates[1].Depth != 4 {
		t.Fatalf("Describe(exact-rank) = %+v", resExactRank)
	}

	// 7. Unbounded candidate discovery (> 28, > 64, and > 128 candidates exercising
	// 3-word candidateBitSet growth across 63/64/65/127/128/129 boundaries and
	// multi-node propagation through an already-expanded subgraph below the merge).
	wideStore := newMemObjectStore(object.SHA1)
	wideRoot := makeCommit(t, wideStore, 4998, "wroot", map[string]string{"w.txt": "0\n"})
	wideBase := makeCommit(t, wideStore, 4999, "wbase", map[string]string{"w.txt": "base\n"}, wideRoot)
	const wideN = 135
	wideParents := make([]object.Commit, wideN)
	wideRefList := make([]reference.Ref, 0, wideN)
	// First 134 branches: single commit on wideBase, newer timestamps (5000..4867).
	for i := range wideN - 1 {
		b := makeCommit(t, wideStore, int64(5000-i), fmt.Sprintf("b%d", i), map[string]string{"w.txt": fmt.Sprintf("%d\n", i)}, wideBase)
		wideParents[i] = b
		wideRefList = append(wideRefList, makeDirectRef(fmt.Sprintf("refs/tags/cand-%03d", i), b.ID()))
	}
	// Branch 134 (discovered LAST, T=4000, bit index 134 in word hi[1]): has 3
	// commits on wideBase so |anc(octopus) \ anc(branch134)| = 135 vs 137 for others!
	bLastA := makeCommit(t, wideStore, 3998, "bLastA", map[string]string{"w.txt": "lastA\n"}, wideBase)
	bLastB := makeCommit(t, wideStore, 3999, "bLastB", map[string]string{"w.txt": "lastB\n"}, bLastA)
	bLastC := makeCommit(t, wideStore, 4000, "bLastC", map[string]string{"w.txt": "lastC\n"}, bLastB)
	wideParents[wideN-1] = bLastC
	wideRefList = append(wideRefList, makeDirectRef("refs/tags/cand-134-closest", bLastC.ID()))
	// Add a skew edge directly into wideBase (T=4999) so wideBase and wideRoot
	// are expanded BEFORE branch 134 is popped, forcing multi-word orWithDelta
	// growth and propagation through an already-expanded subgraph!
	wideOctopus := makeCommit(t, wideStore, 9000, "octopus", map[string]string{"w.txt": "oct\n"}, append([]object.Commit{wideBase}, wideParents...)...)

	wideOpts := describe.DefaultOptions()
	wideOpts.Scope = describe.ScopeAllTags
	wideOpts.MaxCandidates = 200
	wideOpts.SuppressSuffix = true
	resWide, err := describe.Describe(ctx, wideStore, describe.SliceScanner(wideRefList), wideOctopus, wideOpts)
	if err != nil {
		t.Fatalf("Describe(135 candidates): %v", err)
	}
	if resWide.Identifier != "cand-134-closest" || resWide.Distance != wideN || len(resWide.Candidates) != wideN {
		t.Fatalf("Describe(135 candidates) = (id=%q dist=%d len=%d), want cand-134-closest dist=%d len=%d",
			resWide.Identifier, resWide.Distance, len(resWide.Candidates), wideN, wideN)
	}
	for _, c := range resWide.Candidates {
		wantD := wideN + 2
		if c.DisplayName == "cand-134-closest" {
			wantD = wideN
		}
		if c.Depth != wantD {
			t.Fatalf("wide candidate %s Depth = %d, want %d", c.DisplayName, c.Depth, wantD)
		}
	}

	// 8. Unrelated-history merge stops Phase 1 candidate admission as soon as the
	// discovery frontier empties on an all-marked commit (REQ-describe-search-stop)
	// and stays linear down a long ancestor chain without admitting deeper tags.
	unrelStore := newMemObjectStore(object.SHA1)
	uTagSec := int64(2000)
	curChain := makeCommit(t, unrelStore, 100, "u-root", map[string]string{"u.txt": "0\n"})
	for i := 1; i <= 150; i++ {
		curChain = makeCommit(t, unrelStore, int64(100+i), fmt.Sprintf("u-%d", i), map[string]string{"u.txt": fmt.Sprintf("%d\n", i)}, curChain)
	}
	uTag1 := makeAnnotatedTag(t, unrelStore, "v1-deep", curChain, &uTagSec, "v1-deep")
	uBranchA := makeCommit(t, unrelStore, 800, "u-branchA", map[string]string{"u.txt": "branchA\n"}, curChain)
	uTag2 := makeAnnotatedTag(t, unrelStore, "v2-near", uBranchA, &uTagSec, "v2-near")
	uRootB := makeCommit(t, unrelStore, 900, "u-rootB", map[string]string{"b.txt": "rootB\n"})
	uQuery := makeCommit(t, unrelStore, 1000, "u-query", map[string]string{"q.txt": "query\n"}, uBranchA, uRootB)
	uOther := makeCommit(t, unrelStore, 50, "u-other", map[string]string{"o.txt": "other\n"})
	uTagOther := makeAnnotatedTag(t, unrelStore, "v-other", uOther, &uTagSec, "v-other")

	unrelRefs := describe.SliceScanner([]reference.Ref{
		makeDirectRef("refs/tags/v1-deep", uTag1.ID()),
		makeDirectRef("refs/tags/v2-near", uTag2.ID()),
		makeDirectRef("refs/tags/v-other", uTagOther.ID()),
	})
	unrelOpts := describe.DefaultOptions()
	unrelOpts.MaxCandidates = 10
	unrelOpts.SuppressSuffix = true
	resUnrel, err := describe.Describe(ctx, unrelStore, unrelRefs, uQuery, unrelOpts)
	if err != nil {
		t.Fatalf("Describe(unrelated-history merge): %v", err)
	}
	if resUnrel.Identifier != "v2-near" || resUnrel.Distance != 2 || len(resUnrel.Candidates) != 1 || resUnrel.Candidates[0].DisplayName != "v2-near" {
		t.Fatalf("Describe(unrelated-history merge) = %+v, want solely v2-near at distance 2 (must not admit v1-deep)", resUnrel)
	}

	// 9. Diamond-over-trunk in Phase 2 invalidates memoized failedEpoch when a
	// late edge attaches to an already-expanded join node, stopping early
	// without walking the 200-commit trunk to root.
	diaStore := newMemObjectStore(object.SHA1)
	trunk := makeCommit(t, diaStore, 1, "trunk-0", map[string]string{"t.txt": "0\n"})
	for i := 1; i < 200; i++ {
		trunk = makeCommit(t, diaStore, int64(1+i), fmt.Sprintf("trunk-%d", i), map[string]string{"t.txt": fmt.Sprintf("%d\n", i)}, trunk)
	}
	dX := makeCommit(t, diaStore, 250, "X", map[string]string{"t.txt": "X\n"}, trunk)
	dM3 := makeCommit(t, diaStore, 300, "M3", map[string]string{"t.txt": "M3\n"}, dX)
	dM2 := makeCommit(t, diaStore, 400, "M2", map[string]string{"t.txt": "M2\n"}, dM3)
	dJ1 := makeCommit(t, diaStore, 500, "J1", map[string]string{"t.txt": "J1\n"}, dX)
	dU := makeCommit(t, diaStore, 600, "U", map[string]string{"t.txt": "U\n"}, dM2)
	dW := makeCommit(t, diaStore, 700, "W", map[string]string{"t.txt": "W\n"}, dJ1)
	dT2 := makeCommit(t, diaStore, 800, "T2", map[string]string{"t.txt": "T2\n"}, dJ1, dM2)
	dT1 := makeCommit(t, diaStore, 900, "T1", map[string]string{"t.txt": "T1\n"}, dW, dU)
	dQuery := makeCommit(t, diaStore, 1000, "dQuery", map[string]string{"t.txt": "Q\n"}, dT1, dT2)
	dUnreach := makeCommit(t, diaStore, 50, "dUnreach", map[string]string{"u.txt": "u\n"})
	dTag1 := makeAnnotatedTag(t, diaStore, "dv1", dT1, &uTagSec, "dv1")
	dTag2 := makeAnnotatedTag(t, diaStore, "dv2", dT2, &uTagSec, "dv2")
	dTag3 := makeAnnotatedTag(t, diaStore, "dv3-unreach", dUnreach, &uTagSec, "dv3")

	diaRefs := describe.SliceScanner([]reference.Ref{
		makeDirectRef("refs/tags/dv1", dTag1.ID()),
		makeDirectRef("refs/tags/dv2", dTag2.ID()),
		makeDirectRef("refs/tags/dv3-unreach", dTag3.ID()),
	})
	diaOpts := describe.DefaultOptions()
	diaOpts.MaxCandidates = 2
	diaOpts.SuppressSuffix = true
	resDia, err := describe.Describe(ctx, diaStore, diaRefs, dQuery, diaOpts)
	if err != nil {
		t.Fatalf("Describe(diamond-over-trunk): %v", err)
	}
	// R(dQuery)\R(dT1) = {dQuery, dT2} (dist 2); R(dQuery)\R(dT2) = {dQuery, dT1, dW, dU} (dist 4).
	if resDia.Identifier != "dv1" || resDia.Distance != 2 || len(resDia.Candidates) != 2 ||
		resDia.Candidates[0].DisplayName != "dv1" || resDia.Candidates[0].Depth != 2 ||
		resDia.Candidates[1].DisplayName != "dv2" || resDia.Candidates[1].Depth != 4 {
		t.Fatalf("Describe(diamond-over-trunk) = %+v, want dv1(2) ahead of dv2(4)", resDia)
	}
	if resDia.VisitedCommits > 25 {
		t.Fatalf("Describe(diamond-over-trunk) VisitedCommits = %d, want early stop (<= 25, not full 200-commit trunk)", resDia.VisitedCommits)
	}

	// 10. Non-commit tags and zero-eligible-commit fallback short-circuit without
	// walking commit history.
	ncStore := newMemObjectStore(object.SHA1)
	ncCur := makeCommit(t, ncStore, 100, "nc-0", map[string]string{"a.txt": "0\n"})
	for i := 1; i <= 40; i++ {
		ncCur = makeCommit(t, ncStore, int64(100+i), fmt.Sprintf("nc-%d", i), map[string]string{"a.txt": fmt.Sprintf("%d\n", i)}, ncCur)
	}
	ncBlob := makeBlob(t, ncStore, "blob-tag-target\n")
	blobOnlyRefs := describe.SliceScanner([]reference.Ref{
		makeDirectRef("refs/tags/blob-only", ncBlob.ID()),
	})
	if _, err := describe.Describe(ctx, ncStore, blobOnlyRefs, ncCur, describe.DefaultOptions()); !errors.Is(err, describe.ErrCannotDescribe) {
		t.Fatalf("Describe(blob-only tag, no fallback) = %v, want ErrCannotDescribe", err)
	}
	fbBlobOpts := describe.DefaultOptions()
	fbBlobOpts.Fallback = true
	resBlobFB, err := describe.Describe(ctx, ncStore, blobOnlyRefs, ncCur, fbBlobOpts)
	if err != nil || !resBlobFB.FallbackUsed || resBlobFB.VisitedCommits != 0 {
		t.Fatalf("Describe(blob-only tag, fallback) = (%+v, %v), want FallbackUsed=true VisitedCommits=0", resBlobFB, err)
	}
	lwOnlyRefs := describe.SliceScanner([]reference.Ref{
		makeDirectRef("refs/tags/lw-only", ncCur.ID()),
	})
	resLWFB, err := describe.Describe(ctx, ncStore, lwOnlyRefs, ncCur, fbBlobOpts)
	if err != nil || !resLWFB.FallbackUsed || resLWFB.VisitedCommits != 0 {
		t.Fatalf("Describe(lightweight-only tag, ScopeAnnotatedTags+fallback) = (%+v, %v), want FallbackUsed=true VisitedCommits=0", resLWFB, err)
	}
}

type stubDescribeGraphAccel struct {
	object.ReaderDecorator
	times map[object.ID]int64
}

var (
	_ object.Reader             = (*stubDescribeGraphAccel)(nil)
	_ revision.GraphAccelerator = (*stubDescribeGraphAccel)(nil)
)

func (a *stubDescribeGraphAccel) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, err := a.Base.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	return object.BindReader(obj, a), nil
}

func (a *stubDescribeGraphAccel) CommitterTime(_ context.Context, id object.ID) (int64, bool, error) {
	ts, ok := a.times[id]
	return ts, ok, nil
}

func (a *stubDescribeGraphAccel) CommitGeneration(_ context.Context, _ object.ID) (uint32, uint64, bool, error) {
	return 0, 0, false, nil
}

func (a *stubDescribeGraphAccel) MayContainChangedPath(_ context.Context, _ object.ID, _ string) (bool, error) {
	return true, nil
}

func TestAbbreviationCollisionWorktreeAndDecorators(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-describe-abbreviation",
		"REQ-describe-worktree",
		"REQ-describe-read-only",
		"REQ-describe-finite",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)
	c1 := makeCommit(t, store, 1000, "c1", map[string]string{"a.txt": "1\n"})
	c2 := makeCommit(t, store, 2000, "c2", map[string]string{"a.txt": "2\n"}, c1)

	// Inject a synthetic blob whose ID shares the first 9 hex chars of c2.ID()
	// so default abbreviation (starting at 7) must extend to 10 hex characters!
	c2Hex := c2.ID().String()
	flippedNibble := "0"
	if c2Hex[9] == '0' {
		flippedNibble = "1"
	}
	collidingHex := c2Hex[:9] + flippedNibble + strings.Repeat("a", len(c2Hex)-10)
	collidingID, err := object.ParseID(object.SHA1, collidingHex)
	if err != nil {
		t.Fatal(err)
	}
	collidingLazy, err := object.NewLazyObject(collidingID, object.KindBlob, object.NewStringContent("collide"), store)
	if err != nil {
		t.Fatal(err)
	}
	store.put(collidingLazy)

	tSec := int64(1500)
	tg := makeAnnotatedTag(t, store, "v1.0", c1, &tSec, "v1.0")
	refs := describe.SliceScanner([]reference.Ref{makeDirectRef("refs/tags/v1.0", tg.ID())})

	// 1. Default nil Abbreviator extends 7 -> 10 on collision!
	resCol, err := describe.Describe(ctx, store, refs, c2, describe.DefaultOptions())
	if err != nil {
		t.Fatalf("Describe(collision): %v", err)
	}
	if len(resCol.AbbreviatedID) != 10 || resCol.AbbreviatedID != c2Hex[:10] {
		t.Fatalf("collision AbbreviatedID = %q (len %d), want %q", resCol.AbbreviatedID, len(resCol.AbbreviatedID), c2Hex[:10])
	}

	// 2. Explicit Options.Abbreviator controls abbreviation width while extending on collisions.
	overrideOpts := describe.DefaultOptions()
	overrideOpts.Abbreviator = object.UniqueIDAbbreviator(store, 12, 0, object.SHA1)
	resOverride, err := describe.Describe(ctx, store, refs, c2, overrideOpts)
	if err != nil || len(resOverride.AbbreviatedID) != 12 {
		t.Fatalf("explicit Abbreviator = (%+v, %v), want len 12", resOverride, err)
	}

	// 3. Invalid custom Abbreviator output OR *object.InvalidAbbrevOptionsError fails with describe.ErrInvalidOptions.
	badAbbrOpts := describe.DefaultOptions()
	badAbbrOpts.Abbreviator = object.IDAbbreviatorFunc(func(context.Context, object.ID) (string, error) {
		return "zzzz", nil
	})
	if _, err := describe.Describe(ctx, store, refs, c2, badAbbrOpts); !errors.Is(err, describe.ErrInvalidOptions) {
		t.Fatalf("bad Abbreviator = %v, want ErrInvalidOptions", err)
	}

	tooShortAbbrOpts := describe.DefaultOptions()
	tooShortAbbrOpts.Abbreviator = object.FixedIDAbbreviator(3, object.SHA1)
	if _, err := describe.Describe(ctx, store, refs, c2, tooShortAbbrOpts); !errors.Is(err, describe.ErrInvalidOptions) || !errors.Is(err, object.ErrInvalidAbbrevOptions) {
		t.Fatalf("FixedIDAbbreviator(3) = %v, want describe.ErrInvalidOptions + object.ErrInvalidAbbrevOptions", err)
	}

	// 4. Worktree StatusProbe: clean, dirty, custom suffix, probe error without CheckBroken,
	// and probe error WITH CheckBroken.
	dirtyOpts := describe.DefaultOptions()
	dirtyOpts.SuppressSuffix = true
	dirtyOpts.StatusProbe = describe.StatusProbeFunc(func(context.Context) (bool, error) {
		return true, nil
	})
	resDirty, err := describe.Describe(ctx, store, refs, c2, dirtyOpts)
	if err != nil || !resDirty.Dirty || resDirty.Broken || resDirty.Identifier != "v1.0-dirty" {
		t.Fatalf("dirty probe = (%+v, %v), want v1.0-dirty", resDirty, err)
	}

	probeBoom := errors.New("index unreadable")
	errProbeOpts := dirtyOpts
	errProbeOpts.StatusProbe = describe.StatusProbeFunc(func(context.Context) (bool, error) {
		return false, probeBoom
	})
	if _, err := describe.Describe(ctx, store, refs, c2, errProbeOpts); !errors.Is(err, probeBoom) {
		t.Fatalf("probe error without CheckBroken = %v, want %v", err, probeBoom)
	}

	brokenOpts := errProbeOpts
	brokenOpts.CheckBroken = true
	brokenOpts.BrokenSuffix = "-corrupt-wt"
	resBroken, err := describe.Describe(ctx, store, refs, c2, brokenOpts)
	if err != nil || !resBroken.Broken || resBroken.Dirty || !errors.Is(resBroken.StatusErr, probeBoom) || resBroken.Identifier != "v1.0-corrupt-wt" {
		t.Fatalf("broken probe = (%+v, %v)", resBroken, err)
	}

	// Cancellation raised during StatusProbe must propagate even when CheckBroken is true!
	probeCtx, cancelProbe := context.WithCancel(ctx)
	cancelInProbeOpts := brokenOpts
	cancelInProbeOpts.StatusProbe = describe.StatusProbeFunc(func(c context.Context) (bool, error) {
		cancelProbe()
		return false, c.Err()
	})
	if _, err := describe.Describe(probeCtx, store, refs, c2, cancelInProbeOpts); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled StatusProbe with CheckBroken = %v, want context.Canceled", err)
	}

	// 5. Shallow boundary cuts parent traversal and sets Shallow = true.
	shallowStore := shallow.WithBoundaries(store, []object.ID{c2.ID()})
	fbShallow := describe.DefaultOptions()
	fbShallow.Fallback = true
	resShallow, err := describe.Describe(ctx, shallowStore, refs, c2, fbShallow)
	if err != nil || !resShallow.Shallow || !resShallow.FallbackUsed {
		t.Fatalf("shallow Describe = (%+v, %v), want Shallow=true FallbackUsed=true", resShallow, err)
	}

	// 6. Absent promised ancestor cuts traversal WITHOUT triggering implicit fetch
	// (REQ-describe-read-only) and records PromisedCuts!
	promStore := newMemObjectStore(object.SHA1)
	pTree := buildTreeFromFiles(t, promStore, map[string]string{"x.txt": "1\n"})
	p1ID := mustHexID(t, object.SHA1, 0x71)
	p2ID := mustHexID(t, object.SHA1, 0x72)
	rawP2 := fmt.Sprintf("tree %s\nparent %s\nauthor A <a@b> 200 +0000\ncommitter A <a@b> 200 +0000\n\np2\n", pTree.ID(), p1ID)
	lazyP2, err := object.NewLazyObject(p2ID, object.KindCommit, object.NewStringContent(rawP2), promStore)
	if err != nil {
		t.Fatal(err)
	}
	otherPromCommit := makeCommit(t, promStore, 50, "other", nil)
	otherPromTag := makeAnnotatedTag(t, promStore, "v-other", otherPromCommit, &tSec, "other")
	promStore.put(lazyP2)
	promStore.markPromised(p1ID, "origin")
	fetchTriggered := false
	promReader := promisor.NewReader(promStore, promisor.FetcherFunc(func(context.Context, ...object.ID) error {
		fetchTriggered = true
		return errors.New("unexpected fetch")
	}))
	promRefs := describe.SliceScanner([]reference.Ref{makeDirectRef("refs/tags/v-other", otherPromTag.ID())})
	resProm, err := describe.Describe(ctx, promReader, promRefs, lazyP2.(object.Commit), fbShallow)
	if err != nil {
		t.Fatalf("promised Describe: %v", err)
	}
	if fetchTriggered {
		t.Fatal("Describe triggered implicit promisor fetch (violates REQ-describe-read-only)")
	}
	if len(resProm.PromisedCuts) != 1 || resProm.PromisedCuts[0].ID != p1ID {
		t.Fatalf("PromisedCuts = %+v, want [%s]", resProm.PromisedCuts, p1ID)
	}

	// 6b. Absent promised ancestor covered by a GraphAccelerator (commit-graph)
	// MUST yield identical Distance, VisitedCommits, Candidates, and PromisedCuts
	// with and without the accelerator (and peel-certified lightweight tags to an
	// absent promised commit MUST NOT admit that absent commit as a candidate).
	gaStore := newMemObjectStore(object.SHA1)
	gaRoot := makeCommit(t, gaStore, 50, "ga-root", map[string]string{"g.txt": "0\n"})
	gaTagCommit := makeCommit(t, gaStore, 200, "ga-tag", map[string]string{"g.txt": "1\n"}, gaRoot)
	gaTag := makeAnnotatedTag(t, gaStore, "v-ga", gaTagCommit, &tSec, "v-ga")
	gaPromParentID := mustHexID(t, object.SHA1, 0x73)
	gaTree := buildTreeFromFiles(t, gaStore, map[string]string{"g.txt": "2\n"})
	rawGAQuery := fmt.Sprintf("tree %s\nparent %s\nparent %s\nauthor A <a@b> 300 +0000\ncommitter A <a@b> 300 +0000\n\nga-query\n", gaTree.ID(), gaTagCommit.ID(), gaPromParentID)
	gaQueryID, err := object.ComputeID(ctx, object.SHA1, object.KindCommit, object.NewStringContent(rawGAQuery))
	if err != nil {
		t.Fatal(err)
	}
	gaQueryObj, err := object.NewLazyObject(gaQueryID, object.KindCommit, object.NewStringContent(rawGAQuery), gaStore)
	if err != nil {
		t.Fatal(err)
	}
	gaStore.put(gaQueryObj)
	gaStore.markPromised(gaPromParentID, "origin")

	gaPromReader := promisor.NewReader(gaStore, promisor.FetcherFunc(func(context.Context, ...object.ID) error {
		return errors.New("unexpected fetch")
	}))
	gaAccelReader := &stubDescribeGraphAccel{
		ReaderDecorator: object.ReaderDecorator{Base: gaPromReader},
		times: map[object.ID]int64{
			gaQueryID:        300,
			gaTagCommit.ID(): 200,
			gaPromParentID:   100,
			gaRoot.ID():      50,
		},
	}
	gaPromTagRef := makeDirectRef("refs/tags/lw-promised", gaPromParentID)
	gaPromTagRef.PeelCertified = true
	gaRefs := describe.SliceScanner([]reference.Ref{
		makeDirectRef("refs/tags/v-ga", gaTag.ID()),
		gaPromTagRef,
	})
	gaOpts := describe.DefaultOptions()
	gaOpts.Scope = describe.ScopeAllTags
	gaOpts.SuppressSuffix = true

	resNoAccel, err := describe.Describe(ctx, gaPromReader, gaRefs, gaQueryObj.(object.Commit), gaOpts)
	if err != nil {
		t.Fatalf("Describe(promisor without accel): %v", err)
	}
	resWithAccel, err := describe.Describe(ctx, gaAccelReader, gaRefs, gaQueryObj.(object.Commit), gaOpts)
	if err != nil {
		t.Fatalf("Describe(promisor with accel): %v", err)
	}
	if resNoAccel.Identifier != "v-ga" || resNoAccel.Distance != 1 || len(resNoAccel.PromisedCuts) != 1 || resNoAccel.PromisedCuts[0].ID != gaPromParentID {
		t.Fatalf("Describe(promisor without accel) = %+v, want v-ga dist=1 cut=%s", resNoAccel, gaPromParentID)
	}
	if resWithAccel.Identifier != resNoAccel.Identifier ||
		resWithAccel.Distance != resNoAccel.Distance ||
		resWithAccel.VisitedCommits != resNoAccel.VisitedCommits ||
		len(resWithAccel.Candidates) != len(resNoAccel.Candidates) ||
		len(resWithAccel.PromisedCuts) != 1 || resWithAccel.PromisedCuts[0].ID != gaPromParentID {
		t.Fatalf("Describe(promisor with accel) = %+v, want parity with unaccelerated %+v", resWithAccel, resNoAccel)
	}

	// 7. Active replacement decorator is honored.
	repStore := newMemObjectStore(object.SHA1)
	origRoot := makeCommit(t, repStore, 100, "orig", map[string]string{"r.txt": "0\n"})
	altTagged := makeCommit(t, repStore, 90, "alt-tagged", map[string]string{"r.txt": "alt\n"})
	altRoot := makeCommit(t, repStore, 100, "alt-root", map[string]string{"r.txt": "0\n"}, altTagged)
	tip := makeCommit(t, repStore, 200, "tip", map[string]string{"r.txt": "1\n"}, origRoot)
	repTag := makeAnnotatedTag(t, repStore, "v-alt", altTagged, &tSec, "alt")
	repRefs := describe.SliceScanner([]reference.Ref{makeDirectRef("refs/tags/v-alt", repTag.ID())})
	repMap, err := replace.NewMap(object.SHA1, replace.Entry{
		OriginalID: origRoot.ID(),
		TargetID:   altRoot.ID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	wrappedReplace, err := replace.NewReader(repStore, repMap)
	if err != nil {
		t.Fatal(err)
	}
	noSfx := describe.DefaultOptions()
	noSfx.SuppressSuffix = true
	resRep, err := describe.Describe(ctx, wrappedReplace, repRefs, tip, noSfx)
	if err != nil || resRep.Identifier != "v-alt" || resRep.Distance != 2 {
		t.Fatalf("replacement Describe = (%+v, %v), want v-alt distance 2", resRep, err)
	}

	// 8. Commit cycle fails finitely with revision.ErrGraphCycle (REQ-describe-finite).
	cycStore := newMemObjectStore(object.SHA1)
	cidA := mustHexID(t, object.SHA1, 0xa1)
	cidB := mustHexID(t, object.SHA1, 0xb1)
	emptyTree := buildTreeFromFiles(t, cycStore, nil)
	rawCA := fmt.Sprintf("tree %s\nparent %s\nauthor A <a@b> 200 +0000\ncommitter A <a@b> 200 +0000\n\ncA\n", emptyTree.ID(), cidB)
	rawCB := fmt.Sprintf("tree %s\nparent %s\nauthor A <a@b> 100 +0000\ncommitter A <a@b> 100 +0000\n\ncB\n", emptyTree.ID(), cidA)
	lcA, _ := object.NewLazyObject(cidA, object.KindCommit, object.NewStringContent(rawCA), cycStore)
	lcB, _ := object.NewLazyObject(cidB, object.KindCommit, object.NewStringContent(rawCB), cycStore)
	cycStore.put(lcA, lcB)
	unrelatedCommit := makeCommit(t, cycStore, 50, "unrel", nil)
	unrelTag := makeAnnotatedTag(t, cycStore, "v-unrel", unrelatedCommit, &tSec, "u")
	cycRefs := describe.SliceScanner([]reference.Ref{makeDirectRef("refs/tags/v-unrel", unrelTag.ID())})
	if _, err := describe.Describe(ctx, cycStore, cycRefs, lcA.(object.Commit), describe.DefaultOptions()); !errors.Is(err, revision.ErrGraphCycle) {
		t.Fatalf("commit cycle Describe = %v, want revision.ErrGraphCycle", err)
	}
}

func TestCommitDescribeAncestryCardinalityRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-describe-walk",
		"REQ-describe-depth",
		"REQ-describe-winner",
		"REQ-describe-depth-finish",
		"REQ-describe-render",
	)

	// Universal property: on any DAG (including arbitrary clock-skewed
	// timestamps, both all-parent and first-parent modes, and both truncated and
	// untruncated MaxCandidates), every reported candidate has exact distance
	// |R(query) \ R(cand.CommitID)| in (Depth, DiscoveryOrder) order, and any
	// untruncated search achieves the global minimum over all reachable eligible
	// tagged commits.
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		store := newMemObjectStore(object.SHA1)

		firstParent := rapid.Bool().Draw(rt, "firstParent")
		numCommits := rapid.IntRange(3, 12).Draw(rt, "numCommits")
		commits := make([]object.Commit, numCommits)
		ancSets := make([]map[object.ID]struct{}, numCommits)

		for i := range numCommits {
			var parents []object.Commit
			anc := make(map[object.ID]struct{})
			if i > 0 {
				p1 := rapid.IntRange(0, i-1).Draw(rt, fmt.Sprintf("p1_%d", i))
				parents = append(parents, commits[p1])
				for id := range ancSets[p1] {
					anc[id] = struct{}{}
				}
				if i > 1 && rapid.Bool().Draw(rt, fmt.Sprintf("isMerge_%d", i)) {
					p2 := rapid.IntRange(0, i-1).Draw(rt, fmt.Sprintf("p2_%d", i))
					if p2 != p1 {
						parents = append(parents, commits[p2])
						if !firstParent {
							for id := range ancSets[p2] {
								anc[id] = struct{}{}
							}
						}
					}
				}
			}
			// Include arbitrary non-monotonic timestamps to exercise clock skew.
			ts := int64(rapid.IntRange(100, 2000).Draw(rt, fmt.Sprintf("ts_%d", i)))
			c := makeCommit(t, store, ts, fmt.Sprintf("c%d", i), map[string]string{"f.txt": fmt.Sprintf("%d\n", i)}, parents...)
			commits[i] = c
			anc[c.ID()] = struct{}{}
			ancSets[i] = anc
		}

		var refList []reference.Ref
		taggedIdx := make(map[object.ID]int)
		for i := range numCommits - 1 {
			if rapid.Bool().Draw(rt, fmt.Sprintf("tagged_%d", i)) {
				sec := int64(2000 + i)
				tg := makeAnnotatedTag(t, store, fmt.Sprintf("v%d", i), commits[i], &sec, "tag")
				refList = append(refList, makeDirectRef(fmt.Sprintf("refs/tags/v%d", i), tg.ID()))
				taggedIdx[commits[i].ID()] = i
			}
		}
		if len(refList) == 0 {
			sec := int64(2000)
			tg := makeAnnotatedTag(t, store, "v0", commits[0], &sec, "tag")
			refList = append(refList, makeDirectRef("refs/tags/v0", tg.ID()))
			taggedIdx[commits[0].ID()] = 0
		}

		queryIdx := numCommits - 1
		query := commits[queryIdx]
		queryAnc := ancSets[queryIdx]

		exactDist := func(idx int) int {
			diff := 0
			for cid := range queryAnc {
				if _, inTag := ancSets[idx][cid]; !inTag {
					diff++
				}
			}
			return diff
		}

		hasReachableTag := false
		minExactDist := numCommits + 1
		for tid, idx := range taggedIdx {
			if _, ok := queryAnc[tid]; ok {
				hasReachableTag = true
				if d := exactDist(idx); d < minExactDist {
					minExactDist = d
				}
			}
		}

		opts := describe.DefaultOptions()
		opts.FirstParent = firstParent
		opts.MaxCandidates = rapid.IntRange(1, len(refList)+2).Draw(rt, "maxCandidates")
		res, err := describe.Describe(ctx, store, describe.SliceScanner(refList), query, opts)
		if !hasReachableTag {
			var cdErr *describe.CannotDescribeError
			if !errors.As(err, &cdErr) || cdErr.Reason != describe.ReasonNoNames {
				rt.Fatalf("unreachable tags Describe = (%+v, %v), want ReasonNoNames", res, err)
			}
			return
		}
		if err != nil {
			rt.Fatalf("Describe failed: %v", err)
		}
		if res.Match == nil {
			rt.Fatal("expected non-nil Match")
		}
		if len(res.Candidates) == 0 || len(res.Candidates) > opts.MaxCandidates {
			rt.Fatalf("len(Candidates) = %d, want in [1, %d]", len(res.Candidates), opts.MaxCandidates)
		}
		if res.StoppedAt.IsSet() && len(res.Candidates) != opts.MaxCandidates {
			rt.Fatalf("StoppedAt set (%s) with len(Candidates)=%d != MaxCandidates=%d", res.StoppedAt, len(res.Candidates), opts.MaxCandidates)
		}

		winIdx := taggedIdx[res.Match.CommitID]
		exactDiff := exactDist(winIdx)
		if res.Distance != exactDiff {
			rt.Fatalf("Distance = %d, want exact |R(q)\\R(win)| = %d", res.Distance, exactDiff)
		}
		if !res.StoppedAt.IsSet() && res.Distance != minExactDist {
			rt.Fatalf("untruncated search Distance = %d, want global minimum %d over reachable tags", res.Distance, minExactDist)
		}

		// Verify every reported candidate has exact distance, valid
		// DiscoveryOrder, and deterministic (Depth, DiscoveryOrder) rank order.
		seenOrders := make(map[int]bool, len(res.Candidates))
		for i, cand := range res.Candidates {
			if cand.DiscoveryOrder < 1 || cand.DiscoveryOrder > len(res.Candidates) || seenOrders[cand.DiscoveryOrder] {
				rt.Fatalf("invalid DiscoveryOrder in Candidates: %+v", res.Candidates)
			}
			seenOrders[cand.DiscoveryOrder] = true
			if wantD := exactDist(taggedIdx[cand.CommitID]); cand.Depth != wantD {
				rt.Fatalf("candidate %s Depth = %d, want exact %d", cand.DisplayName, cand.Depth, wantD)
			}
			if i > 0 {
				prev := res.Candidates[i-1]
				if prev.Depth > cand.Depth || (prev.Depth == cand.Depth && prev.DiscoveryOrder >= cand.DiscoveryOrder) {
					rt.Fatalf("Candidates out of (Depth, DiscoveryOrder) order: %+v", res.Candidates)
				}
			}
		}
	})
}
