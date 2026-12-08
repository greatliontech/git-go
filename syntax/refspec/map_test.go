package refspec_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/stipulator/stipulate"
)

func mustSHA1(c byte) object.ID {
	id, err := object.ParseID(object.SHA1, strings.Repeat(string(c), 40))
	if err != nil {
		panic(err)
	}
	return id
}

func mustSHA256(c byte) object.ID {
	id, err := object.ParseID(object.SHA256, strings.Repeat(string(c), 64))
	if err != nil {
		panic(err)
	}
	return id
}

func TestMapFetchPushPruneAndConflictCoalescing(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-remote-policy-boundary",
		"REQ-remote-negative",
		"REQ-remote-map",
		"REQ-remote-fetch-match",
		"REQ-remote-push-match",
		"REQ-remote-expression-source",
		"REQ-remote-map-conflict",
		"REQ-remote-map-names",
		"REQ-remote-prune",
	)

	ctx := context.Background()
	idA := mustSHA1('1')
	idB := mustSHA1('2')
	idC := mustSHA1('3')

	// Root-name fetch destinations (`HEAD`, `ORIG_HEAD`, `FETCH_HEAD`) qualify to `refs/heads/<dst>` (`REQ-remote-fetch-match`)!
	for _, rootLike := range []string{"HEAD", "ORIG_HEAD", "FETCH_HEAD", "MERGE_HEAD"} {
		q, err := refspec.QualifyFetchDestination(ctx, rootLike, nil)
		if err != nil || q.String() != "refs/heads/"+rootLike {
			t.Fatalf("QualifyFetchDestination(%q) = (%q, %v), want refs/heads/%s", rootLike, q, err, rootLike)
		}
	}

	// `Validator == nil` and `Validator == reference.ValidatorFunc(nil)` share identical wire-only semantics,
	// whereas `refpolicy.NewValidator(refpolicy.DefaultOptions())` enforces `check-ref-format` (`REQ-remote-map-names`),
	// and empty `dst == ""` or canceled `ctx` fail cleanly (`REQ-remote-precedence`, `REQ-remote-live`).
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := refspec.QualifyFetchDestination(canceledCtx, "", nil); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("QualifyFetchDestination(\"\", nil) = %v, want ErrInvalidName", err)
	}
	strictVal := refpolicy.NewValidator(refpolicy.DefaultOptions())
	if _, err := refspec.QualifyFetchDestination(canceledCtx, "main", strictVal); !errors.Is(err, context.Canceled) {
		t.Fatalf("QualifyFetchDestination(canceledCtx, \"main\", strictVal) = %v, want context.Canceled", err)
	}
	wireOnlyDst := "refs/heads/funny..name"
	if _, err := refspec.QualifyFetchDestination(ctx, wireOnlyDst, nil); err != nil {
		t.Fatalf("nil Validator rejected wire-valid name %q: %v", wireOnlyDst, err)
	}
	if _, err := refspec.QualifyFetchDestination(ctx, wireOnlyDst, reference.ValidatorFunc(nil)); err != nil {
		t.Fatalf("ValidatorFunc(nil) rejected wire-valid name %q: %v", wireOnlyDst, err)
	}
	if _, err := refspec.QualifyFetchDestination(ctx, wireOnlyDst, strictVal); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("refpolicy strict validator on %q = %v, want ErrInvalidName", wireOnlyDst, err)
	}

	// 1. Fetch mapping: negative refspecs apply regardless of order, local symbolic
	//    destinations are skipped by wildcards, identical destination values coalesce
	//    with OR'd Force, and differing values fail with ErrInvalidRemotePlan!
	specs, err := refspec.ParseAll([]string{
		"^refs/heads/secret/*", // negative BEFORE positive!
		"refs/heads/*:refs/remotes/origin/*",
		"+refs/heads/main:refs/remotes/origin/main", // coalesces with wildcard and upgrades Force=true!
		"^refs/heads/wip",                           // negative AFTER positive!
	}, refspec.ModeFetch, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}

	remoteRefs := []refspec.ListedRef{
		{Name: "refs/heads/main", ID: idA},
		{Name: "refs/heads/feat", ID: idB},
		{Name: "refs/heads/wip", ID: idC},
		{Name: "refs/heads/secret/x", ID: idC},
		{Name: "refs/heads/sym-skip", ID: idB},
	}
	localRefs := []refspec.ListedRef{
		{Name: "refs/remotes/origin/HEAD", SymrefTarget: "refs/remotes/origin/main"}, // symbolic -> skipped!
		{Name: "refs/remotes/origin/feature/HEAD", ID: idC},                          // non-symbolic branch ending in /HEAD -> MUST be pruned!
		{Name: "refs/remotes/origin/sym-skip", SymrefTarget: "refs/remotes/origin/main"},
		{Name: "refs/remotes/origin/stale", ID: idC},
		{Name: "refs/remotes/origin/wip", ID: idC}, // excluded by ^refs/heads/wip -> must NOT be pruned!
	}

	gotFetch, err := refspec.MapFetch(ctx, refspec.FetchMapRequest{
		Format:     object.SHA1,
		Specs:      specs,
		RemoteRefs: remoteRefs,
		LocalRefs:  localRefs,
	})
	if err != nil {
		t.Fatalf("MapFetch: %v", err)
	}
	if len(gotFetch) != 2 {
		t.Fatalf("expected 2 fetch candidates (main + feat), got %d: %+v", len(gotFetch), gotFetch)
	}
	if gotFetch[0].Destination.String() != "refs/remotes/origin/main" || !gotFetch[0].Force || len(gotFetch[0].Provenance) != 2 {
		t.Fatalf("expected coalesced forced main candidate, got %+v", gotFetch[0])
	}
	if gotFetch[1].Destination.String() != "refs/remotes/origin/feat" || gotFetch[1].Force {
		t.Fatalf("unexpected feat candidate: %+v", gotFetch[1])
	}

	// Hash-format mismatch in FetchMapRequest fails with ErrInvalidRefspec.
	if _, err := refspec.MapFetch(ctx, refspec.FetchMapRequest{
		Format:     object.SHA256,
		Specs:      specs,
		RemoteRefs: remoteRefs,
	}); !errors.Is(err, refspec.ErrInvalidRefspec) {
		t.Fatalf("expected ErrInvalidRefspec on format mismatch, got %v", err)
	}
	if _, err := refspec.MapFetch(ctx, refspec.FetchMapRequest{
		Format: object.Format(77),
		Specs:  specs,
	}); !errors.Is(err, refspec.ErrInvalidRefspec) {
		t.Fatalf("expected ErrInvalidRefspec on invalid Format, got %v", err)
	}

	// Prune deletes both `refs/remotes/origin/feature/HEAD` (non-symbolic!) and `refs/remotes/origin/stale`
	// while preserving symbolic `origin/HEAD` and preserving `origin/wip` (`REQ-remote-prune`).
	pruned := refspec.PlanFetchPrune(specs, remoteRefs, localRefs)
	if len(pruned) != 2 ||
		pruned[0].LocalRef.String() != "refs/remotes/origin/feature/HEAD" ||
		pruned[1].LocalRef.String() != "refs/remotes/origin/stale" {
		t.Fatalf("PlanFetchPrune = %+v, want [feature/HEAD, stale]", pruned)
	}

	// Conflicting destination updates fail with ErrInvalidRemotePlan (`REQ-remote-map-conflict`).
	conflictSpecs, _ := refspec.ParseAll([]string{
		"refs/heads/main:refs/heads/target",
		"refs/heads/feat:refs/heads/target",
	}, refspec.ModeFetch, object.SHA1)
	if _, err := refspec.MapFetch(ctx, refspec.FetchMapRequest{
		Format:     object.SHA1,
		Specs:      conflictSpecs,
		RemoteRefs: remoteRefs,
	}); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("expected ErrInvalidRemotePlan on conflicting fetch target, got %v", err)
	}

	// 2. Push mapping (`REQ-remote-push-match`, `REQ-remote-expression-source`):
	pushLocal := []refspec.ListedRef{
		{Name: "HEAD", ID: idA, SymrefTarget: "refs/heads/foo"},
		{Name: "refs/heads/foo", ID: idA},
		{Name: "refs/heads/sym-alias", SymrefTarget: "refs/heads/foo"},     // symbolic branch with zero direct ID!
		{Name: "refs/heads/unborn-sym", SymrefTarget: "refs/heads/unborn"}, // unborn target skipped in wildcard/matching!
		{Name: "refs/remotes/foo", ID: idB},                                // weak!
		{Name: "refs/tags/v1.0", ID: idB},
		{Name: "refs/heads/dup", ID: idA},
		{Name: "refs/tags/dup", ID: idB},
	}
	pushRemote := []refspec.ListedRef{
		{Name: "HEAD", ID: idC, SymrefTarget: "refs/heads/foo"},
		{Name: "refs/heads/foo", ID: idC},
		{Name: "refs/heads/sym-alias", ID: idC},
		{Name: "refs/heads/unborn-sym", ID: idC},
	}

	pushSpecs, err := refspec.ParseAll([]string{
		"foo:new-branch",
		"v1.0:new-tag",
		"HEAD",
		"HEAD~1:refs/heads/from-expr",
		":foo",
	}, refspec.ModePush, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	gotPush, err := refspec.MapPush(ctx, refspec.PushMapRequest{
		Format:     object.SHA1,
		Specs:      pushSpecs[:4],
		LocalRefs:  pushLocal,
		RemoteRefs: pushRemote,
		ResolvedExpressions: map[string]object.ID{
			"HEAD~1": idC,
		},
	})
	if err != nil {
		t.Fatalf("MapPush: %v", err)
	}
	if len(gotPush) != 4 ||
		gotPush[0].Destination.String() != "refs/heads/new-branch" || gotPush[0].SourceID != idA ||
		gotPush[1].Destination.String() != "refs/tags/new-tag" || gotPush[1].SourceID != idB ||
		gotPush[2].Destination.String() != "refs/heads/foo" || gotPush[2].SourceID != idA ||
		gotPush[3].Destination.String() != "refs/heads/from-expr" || gotPush[3].SourceID != idC {
		t.Fatalf("unexpected MapPush output: %+v", gotPush)
	}

	// Detached `HEAD` with omitted `<dst>` (`"HEAD"`) MUST fail with ErrInvalidRemotePlan
	// even when `RemoteRefs` includes `"HEAD"`!
	headOnlySpec, _ := refspec.Parse("HEAD", refspec.ModePush, object.SHA1)
	if _, err := refspec.MapPush(ctx, refspec.PushMapRequest{
		Format: object.SHA1,
		Specs:  []refspec.Spec{headOnlySpec},
		LocalRefs: []refspec.ListedRef{
			{Name: "HEAD", ID: idA}, // detached (no SymrefTarget)!
			{Name: "refs/heads/foo", ID: idA},
		},
		RemoteRefs: pushRemote,
	}); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("expected ErrInvalidRemotePlan on detached HEAD push without destination, got %v", err)
	}

	// `SourceMatching` (`:`) and `SourcePattern` (`refs/heads/*`) dereference symbolic `ListedRef`
	// entries (`sym-alias` -> `idA`) and skip unborn symbolic entries (`unborn-sym`)!
	matchSpec, _ := refspec.Parse(":", refspec.ModePush, object.SHA1)
	gotMatching, err := refspec.MapPush(ctx, refspec.PushMapRequest{
		Format:     object.SHA1,
		Specs:      []refspec.Spec{matchSpec},
		LocalRefs:  pushLocal,
		RemoteRefs: pushRemote,
	})
	if err != nil {
		t.Fatalf("MapPush(:): %v", err)
	}
	if len(gotMatching) != 2 || gotMatching[0].SourceID != idA || gotMatching[1].SourceName != "refs/heads/sym-alias" || gotMatching[1].SourceID != idA {
		t.Fatalf("MapPush(:) = %+v, want [foo->idA, sym-alias->idA]", gotMatching)
	}

	// Mismatched SHA-256 ID in `ResolvedExpressions` under SHA-1 `PushMapRequest` fails!
	if _, err := refspec.MapPush(ctx, refspec.PushMapRequest{
		Format:    object.SHA1,
		Specs:     []refspec.Spec{pushSpecs[3]},
		LocalRefs: pushLocal,
		ResolvedExpressions: map[string]object.ID{
			"HEAD~1": mustSHA256('9'),
		},
	}); !errors.Is(err, refspec.ErrInvalidRefspec) {
		t.Fatalf("expected ErrInvalidRefspec on SHA-256 ResolvedExpressions in SHA-1 push, got %v", err)
	}

	// Ambiguous strong match (`dup` in both `refs/heads/dup` and `refs/tags/dup`) fails!
	ambigSpec, _ := refspec.Parse("dup:refs/heads/out", refspec.ModePush, object.SHA1)
	if _, err := refspec.MapPush(ctx, refspec.PushMapRequest{
		Format:    object.SHA1,
		Specs:     []refspec.Spec{ambigSpec},
		LocalRefs: pushLocal,
	}); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("expected ErrInvalidRemotePlan on ambiguous strong shorthand, got %v", err)
	}

	// Deleting a non-existent unqualified destination fails (`REQ-remote-push-match`)!
	delMissing, _ := refspec.Parse(":nonexistent", refspec.ModePush, object.SHA1)
	if _, err := refspec.MapPush(ctx, refspec.PushMapRequest{
		Format:     object.SHA1,
		Specs:      []refspec.Spec{delMissing},
		RemoteRefs: pushRemote,
	}); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("expected ErrInvalidRemotePlan when deleting absent unqualified remote ref, got %v", err)
	}

	// PlanFetchPrune qualifies shorthand fetch destinations (`remotes/origin/*`)
	// and resolves shorthand DWIM sources (`main` -> `refs/heads/main`)!
	shortDstWildcard, _ := refspec.Parse("+refs/heads/*:remotes/origin/*", refspec.ModeFetch, object.SHA1)
	shortSrcExact, _ := refspec.Parse("main:refs/remotes/origin/main", refspec.ModeFetch, object.SHA1)
	prunes := refspec.PlanFetchPrune(
		[]refspec.Spec{shortDstWildcard, shortSrcExact},
		[]refspec.ListedRef{{Name: "refs/heads/main", ID: idA}},
		[]refspec.ListedRef{
			{Name: "refs/remotes/origin/main", ID: idA},
			{Name: "refs/remotes/origin/stale", ID: idA},
		},
	)
	if len(prunes) != 1 || prunes[0].LocalRef.String() != "refs/remotes/origin/stale" {
		t.Fatalf("PlanFetchPrune(shorthand dst + shorthand src) = %+v, want only refs/remotes/origin/stale", prunes)
	}

	// Empty-prefix wildcard fetch destinations (`+refs/heads/*:*-local` and `+refs/heads/*:*`)
	// map `refs/heads/main-local` -> `refs/heads/main` and NEVER prune live branches or unrelated `refs/tags/*`!
	emptyPrefSuffix, _ := refspec.Parse("+refs/heads/*:*-local", refspec.ModeFetch, object.SHA1)
	emptyPrefStar, _ := refspec.Parse("+refs/heads/*:*", refspec.ModeFetch, object.SHA1)
	if gotSrc, ok := emptyPrefSuffix.MapQualifiedFetchDestinationToSource("refs/heads/main-local"); !ok || gotSrc != "refs/heads/main" {
		t.Fatalf("MapQualifiedFetchDestinationToSource(*-local) = (%q, %v), want (refs/heads/main, true)", gotSrc, ok)
	}
	epPrunes := refspec.PlanFetchPrune(
		[]refspec.Spec{emptyPrefSuffix, emptyPrefStar},
		[]refspec.ListedRef{{Name: "refs/heads/main", ID: idA}},
		[]refspec.ListedRef{
			{Name: "refs/heads/main-local", ID: idA},
			{Name: "refs/heads/gone-local", ID: idA},
			{Name: "refs/tags/v1.0", ID: idA},
			{Name: "refs/remotes/other/main", ID: idA},
		},
	)
	if len(epPrunes) != 1 || epPrunes[0].LocalRef.String() != "refs/heads/gone-local" {
		t.Fatalf("PlanFetchPrune(empty-prefix wildcard dst) = %+v, want ONLY refs/heads/gone-local", epPrunes)
	}
}

func TestConstructSourceObjectIDAndQueryMappings(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	idA := mustSHA1('a')

	// Construct admits SourceObjectID for ModePush and rejects DestPattern with SourceObjectID.
	oidSpec, err := refspec.Construct(refspec.DirectSpec{
		Mode:            refspec.ModePush,
		Force:           true,
		SourceKind:      refspec.SourceObjectID,
		SourceID:        idA,
		DestinationKind: refspec.DestName,
		Destination:     "refs/heads/deployed",
	}, object.SHA1)
	if err != nil || oidSpec.SourceKind() != refspec.SourceObjectID || !oidSpec.Force() {
		t.Fatalf("Construct(ModePush, SourceObjectID) = (%+v, %v)", oidSpec, err)
	}
	if _, fErr := refspec.Construct(refspec.DirectSpec{
		Mode:            refspec.ModePush,
		SourceKind:      refspec.SourceObjectID,
		SourceID:        idA,
		DestinationKind: refspec.DestPattern,
		DestPattern:     refspec.WildcardPattern{Prefix: "refs/heads/", Suffix: ""},
	}, object.SHA1); !errors.Is(fErr, refspec.ErrInvalidRefspec) {
		t.Fatalf("Construct(ModePush, SourceObjectID + DestPattern) = %v, want ErrInvalidRefspec", fErr)
	}

	pushed, err := refspec.MapPush(ctx, refspec.PushMapRequest{
		Format: object.SHA1,
		Specs:  []refspec.Spec{oidSpec},
	})
	if err != nil || len(pushed) != 1 || pushed[0].SourceID != idA || pushed[0].Destination.String() != "refs/heads/deployed" || !pushed[0].Force {
		t.Fatalf("MapPush(SourceObjectID) = (%+v, %v)", pushed, err)
	}

	// QueryDestination and QuerySource handle exact, wildcard, empty-destination, and negative exclusions.
	sExact, _ := refspec.Parse("+refs/heads/special:refs/remotes/origin/custom", refspec.ModeFetch, object.SHA1)
	sEmptyDst, _ := refspec.Parse("refs/heads/ephemeral:", refspec.ModeFetch, object.SHA1)
	sNeg, _ := refspec.Parse("^refs/heads/secret/*", refspec.ModeFetch, object.SHA1)
	sGlob, _ := refspec.Parse("+refs/heads/*:refs/remotes/origin/*", refspec.ModeFetch, object.SHA1)
	specs := []refspec.Spec{sExact, sEmptyDst, sNeg, sGlob}

	if dst, ok := refspec.QueryDestination(specs, "refs/heads/special"); !ok || dst != "refs/remotes/origin/custom" {
		t.Fatalf("QueryDestination(special) = (%q, %v)", dst, ok)
	}
	if dst, ok := refspec.QueryDestination(specs, "refs/heads/ephemeral"); !ok || dst != "" {
		t.Fatalf("QueryDestination(ephemeral:) = (%q, %v), want (\"\", true)", dst, ok)
	}
	if dst, ok := refspec.QueryDestination(specs, "refs/heads/topic"); !ok || dst != "refs/remotes/origin/topic" {
		t.Fatalf("QueryDestination(topic) = (%q, %v)", dst, ok)
	}
	// Asymmetric wildcard + negative exclusion (`srcPat != dstPat`) MUST exclude matching sources!
	if dst, ok := refspec.QueryDestination(specs, "refs/heads/secret/key"); ok || dst != "" {
		t.Fatalf("QueryDestination(asymmetric negative secret/key) = (%q, %v), want unmatched", dst, ok)
	}
	// Non-matching exact spec whose Destination happens to equal `srcName` MUST NOT falsely trigger negative exclusion!
	sExactSecret, _ := refspec.Parse("refs/heads/secret:refs/heads/public", refspec.ModePush, object.SHA1)
	sExactPublic, _ := refspec.Parse("refs/heads/public:refs/heads/live", refspec.ModePush, object.SHA1)
	sNegSecret, _ := refspec.Parse("^refs/heads/secret", refspec.ModePush, object.SHA1)
	if dst, ok := refspec.QueryDestination([]refspec.Spec{sExactSecret, sExactPublic, sNegSecret}, "refs/heads/public"); !ok || dst != "refs/heads/live" {
		t.Fatalf("QueryDestination(refs/heads/public with unrelated secret->public) = (%q, %v), want (\"refs/heads/live\", true)", dst, ok)
	}
	pushSameGlob, _ := refspec.Parse("refs/heads/*:refs/heads/*", refspec.ModePush, object.SHA1)
	pushNeg, _ := refspec.Parse("^refs/heads/secret/*", refspec.ModePush, object.SHA1)
	if dst, ok := refspec.QueryDestination([]refspec.Spec{pushSameGlob, pushNeg}, "refs/heads/secret/key"); ok || dst != "" {
		t.Fatalf("QueryDestination(push negative secret/key) = (%q, %v), want unmatched", dst, ok)
	}

	// NullID for SourceObjectID is rejected in Construct and MapPush (push deletion uses SourceDelete).
	nullSHA1, _ := object.ParseID(object.SHA1, "0000000000000000000000000000000000000000")
	if _, cErr := refspec.Construct(refspec.DirectSpec{
		Mode:            refspec.ModePush,
		SourceKind:      refspec.SourceObjectID,
		SourceID:        nullSHA1,
		DestinationKind: refspec.DestName,
		Destination:     "refs/heads/main",
	}, object.SHA1); !errors.Is(cErr, refspec.ErrInvalidRefspec) {
		t.Fatalf("Construct(ModePush, NullID) err = %v, want ErrInvalidRefspec", cErr)
	}
	if _, cErr := refspec.Construct(refspec.DirectSpec{
		Mode:            refspec.ModeFetch,
		SourceKind:      refspec.SourceObjectID,
		SourceID:        nullSHA1,
		DestinationKind: refspec.DestName,
		Destination:     "refs/heads/main",
	}, object.SHA1); !errors.Is(cErr, refspec.ErrInvalidRefspec) {
		t.Fatalf("Construct(ModeFetch, NullID) err = %v, want ErrInvalidRefspec", cErr)
	}
	exprSpec, _ := refspec.Parse("HEAD~1:refs/heads/deployed", refspec.ModePush, object.SHA1)
	if _, mErr := refspec.MapPush(ctx, refspec.PushMapRequest{
		Format:              object.SHA1,
		Specs:               []refspec.Spec{exprSpec},
		ResolvedExpressions: map[string]object.ID{"HEAD~1": nullSHA1},
	}); !errors.Is(mErr, refspec.ErrInvalidRefspec) {
		t.Fatalf("MapPush(NullID expression) err = %v, want ErrInvalidRefspec", mErr)
	}
	// MapPush with Format == FormatUnset (0) infers format from valid ResolvedExpressions,
	// rejects NullID on one-level SourceName fallback, and Parse(..., ModeFetch) rejects NullID!
	inferredPush, mErr := refspec.MapPush(ctx, refspec.PushMapRequest{
		Specs:               []refspec.Spec{exprSpec},
		ResolvedExpressions: map[string]object.ID{"HEAD~1": idA},
	})
	if mErr != nil || len(inferredPush) != 1 || inferredPush[0].SourceID != idA {
		t.Fatalf("MapPush(FormatUnset + valid SourceExpression) = (%+v, %v)", inferredPush, mErr)
	}
	oneLevelSpec, _ := refspec.Parse("HEAD:refs/heads/deployed", refspec.ModePush, object.SHA1)
	if _, mErr := refspec.MapPush(ctx, refspec.PushMapRequest{
		Specs:               []refspec.Spec{oneLevelSpec},
		ResolvedExpressions: map[string]object.ID{"HEAD": nullSHA1},
	}); !errors.Is(mErr, refspec.ErrInvalidRefspec) {
		t.Fatalf("MapPush(NullID SourceName fallback) err = %v, want ErrInvalidRefspec", mErr)
	}
	if _, pErr := refspec.Parse(nullSHA1.String()+":refs/heads/main", refspec.ModeFetch, object.SHA1); !errors.Is(pErr, refspec.ErrInvalidRefspec) {
		t.Fatalf("Parse(ModeFetch, NullID) err = %v, want ErrInvalidRefspec", pErr)
	}

	if src, ok := refspec.QuerySource(specs, "refs/remotes/origin/custom"); !ok || src != "refs/heads/special" {
		t.Fatalf("QuerySource(custom) = (%q, %v)", src, ok)
	}
	if src, ok := refspec.QuerySource(specs, "refs/remotes/origin/topic"); !ok || src != "refs/heads/topic" {
		t.Fatalf("QuerySource(topic) = (%q, %v)", src, ok)
	}
	if src, ok := refspec.QuerySource(specs, "refs/remotes/origin/secret/key"); ok || src != "" {
		t.Fatalf("QuerySource(negative secret/key) = (%q, %v), want unmatched", src, ok)
	}
}
