package remote_test

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/remotehelper"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestPlanAndExecuteFetchTagBackfillChainedTagsFetchHeadAndPublisherOnly(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-remote-urls",
		"REQ-remote-fetch-sequence",
		"REQ-remote-fetch-refmap",
		"REQ-remote-fetch-old",
		"REQ-remote-fetch-equal",
		"REQ-remote-fetch-new",
		"REQ-remote-fetch-tags",
		"REQ-remote-fetch-ancestry",
		"REQ-remote-fetch-noncommit",
		"REQ-remote-tag-selection",
		"REQ-remote-moved-tag",
		"REQ-remote-tag-backfill",
		"REQ-remote-follow-head",
		"REQ-remote-follow-head-notice",
		"REQ-remote-follow-head-mirror",
		"REQ-remote-prune",
		"REQ-remote-prune-tags",
		"REQ-remote-fetch-head",
		"REQ-remote-fetch-dry",
		"REQ-remote-apply-publish",
		"REQ-remote-apply-default",
		"REQ-remote-apply-atomic",
		"REQ-remote-apply-refusals",
		"REQ-remote-apply-head",
		"REQ-remote-apply-expect",
		"REQ-remote-history",
		"REQ-remote-history-prefix",
		"REQ-remote-history-head",
		"REQ-remote-history-prune",
		"REQ-remote-apply-guarantee",
		"REQ-remote-apply-record",
		"REQ-remote-precedence",
		"REQ-remote-success",
		"REQ-remote-live",
		"REQ-remote-operation-release",
	)

	ctx := context.Background()
	srv := newTestRepo(object.SHA1)
	b1 := srv.objs.putBlob(ctx, "v1\n")
	t1 := srv.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "a.txt", id: b1})
	c1 := srv.objs.putCommit(ctx, t1, nil, 1700000100, "c1\n")

	b2 := srv.objs.putBlob(ctx, "v2\n")
	t2 := srv.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "a.txt", id: b2})
	c2 := srv.objs.putCommit(ctx, t2, []object.ID{c1}, 1700000200, "c2\n")

	// Chained annotated tag (`v1-outer` -> `v1-inner` -> `c2`) + moved tag (`v0` -> `c2`)!
	tagInner := srv.objs.putAnnotatedTag(ctx, c2, object.KindCommit, "v1-inner")
	tagOuter := srv.objs.putAnnotatedTag(ctx, tagInner, object.KindTag, "v1-outer")
	tagMovedRemote := srv.objs.putAnnotatedTag(ctx, c2, object.KindCommit, "v0")

	srv.refs.putDirect("refs/heads/main", c2)
	srv.refs.putSymbolic("HEAD", "refs/heads/main")
	srv.refs.putDirectPeeled("refs/tags/v1-outer", tagOuter, c2)
	srv.refs.putDirectPeeled("refs/tags/v0", tagMovedRemote, c2)

	rawURL, dialOpts := newInMemUploadAndReceivePeer(t, srv, transport.ProtocolV2)

	// Client starts with `c1` on `v0` (so `v0` is a moved tag!) and stale `refs/remotes/origin/stale` (to be pruned!),
	// and `Persister == nil` with `Publisher != nil` + `NoIncludeTag: true` (forcing second-round tag backfill!).
	loc := newTestRepo(object.SHA1)
	_ = loc.objs.Persist(ctx)
	bLocal := loc.objs.putBlob(ctx, "v1\n")
	tLocal := loc.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "a.txt", id: bLocal})
	cLocal1 := loc.objs.putCommit(ctx, tLocal, nil, 1700000100, "c1\n")
	tagMovedLocal := loc.objs.putAnnotatedTag(ctx, cLocal1, object.KindCommit, "v0")
	loc.refs.putDirect("refs/tags/v0", tagMovedLocal)
	loc.refs.putDirect("refs/remotes/origin/stale", cLocal1)
	loc.refs.putDirect("refs/heads/main", cLocal1)
	loc.refs.putSymbolic("HEAD", "refs/heads/main")

	rem := remote.Default()
	rem.Name = "origin"
	rem.FetchURLs = []string{rawURL}
	rem.FetchSpecs = []refspec.Spec{
		mustParseSpec(t, "+refs/heads/*:refs/remotes/origin/*", refspec.ModeFetch, object.SHA1),
	}
	rem.Prune = true
	rem.FollowRemoteHEAD = settings.FollowRemoteHeadCreate

	fOpts := remote.DefaultFetchOptions()
	fOpts.Format = object.SHA1
	fOpts.Remote = rem
	fOpts.Dial = dialOpts
	fOpts.Transfer.NoIncludeTag = true // Force explicit second-round tag backfill into shared quarantine!
	fOpts.Transfer.KeepPack = true
	fOpts.Objects = loc.objs
	fOpts.Persister = nil // Publisher-only whole-pack promotion!
	fOpts.Publisher = loc.objs
	fOpts.LocalReferences = loc.refs
	fOpts.Updater = loc.refs
	fOpts.CurrentBranch = opt.Of(reference.MustNewName("refs/heads/main"))
	fOpts.Tracking = revision.TrackingSourceFunc(func(branch string) (revision.BranchTracking, bool) {
		if branch == "main" {
			// Local tracking ref mapped in reverse through `Remote.FetchSpecs`!
			return revision.BranchTracking{Upstream: reference.MustNewName("refs/remotes/origin/main")}, true
		}
		return revision.BranchTracking{}, false
	})
	fOpts.Committer = object.Identity{Name: "Fetcher", Email: "f@example.com", When: object.RecordedTime{Seconds: 1700005000}}

	// 1. Dry-run leaves receiving repo untouched and discards quarantine!
	dryOpts := fOpts
	dryOpts.DryRun = true
	dryRes, err := remote.ExecuteFetch(ctx, dryOpts)
	if err != nil {
		t.Fatalf("DryRun ExecuteFetch: %v", err)
	}
	if dryRes.Plan.Backfill == nil {
		t.Fatalf("expected DryRun Plan.Backfill != nil when NoIncludeTag is true")
	}
	if hasC2, _ := loc.objs.Has(ctx, c2); hasC2 {
		t.Fatalf("DryRun unexpectedly published c2 into receiving store")
	}

	// 2. Real PlanFetch + ApplyFetchPlan!
	plan, err := remote.PlanFetch(ctx, fOpts)
	if err != nil {
		t.Fatalf("PlanFetch: %v", err)
	}
	if plan.Backfill == nil {
		t.Fatalf("expected Plan.Backfill != nil when NoIncludeTag is true")
	}
	if strings.Contains(plan.RemoteURL, "s3cr3t") || strings.Contains(plan.RemoteURL, "topsecret") {
		t.Fatalf("secret leaked in plan.RemoteURL: %q", plan.RemoteURL)
	}
	for _, fh := range plan.FetchHead {
		if strings.Contains(fh.RemoteURL, "s3cr3t") || strings.Contains(fh.RemoteURL, "topsecret") {
			t.Fatalf("secret leaked in FetchHeadRecord.RemoteURL: %q", fh.RemoteURL)
		}
	}

	// Verify `FETCH_HEAD` includes `refs/heads/main` with `ForMerge: true` AND `refs/tags/v1-outer` with `ForMerge: false`!
	foundMainMerge := false
	foundAutoTagFH := false
	for _, fh := range plan.FetchHead {
		if fh.SourceName == "refs/heads/main" && fh.ForMerge {
			foundMainMerge = true
		}
		if fh.SourceName == "refs/tags/v1-outer" && !fh.ForMerge {
			foundAutoTagFH = true
		}
	}
	if !foundMainMerge || !foundAutoTagFH {
		t.Fatalf("unexpected FetchHead records: foundMainMerge=%v foundAutoTagFH=%v records=%+v", foundMainMerge, foundAutoTagFH, plan.FetchHead)
	}

	fRes, err := remote.ApplyFetchPlan(ctx, &plan, fOpts)
	if err != nil {
		t.Fatalf("ApplyFetchPlan: %v", err)
	}
	if !fRes.ObjectsPublished || !fRes.PublishedViaPack {
		t.Fatalf("expected whole-pack promotion via Publisher, got %+v", fRes)
	}

	// Verify BOTH primary commit `c2` AND chained backfilled tags `tagInner` + `tagOuter` exist in `loc.objs`!
	for _, wantID := range []object.ID{c2, tagInner, tagOuter} {
		if ok, _ := loc.objs.Has(ctx, wantID); !ok {
			t.Fatalf("missing promoted object %s after primary fetch + tag backfill!", wantID)
		}
	}

	// Verify refs: `origin/main` updated, `v1-outer` created, `v0` NOT overwritten (diagnostic moved tag), `origin/stale` pruned, `origin/HEAD` created!
	if v, err := loc.refs.Lookup(ctx, reference.MustNewName("refs/remotes/origin/main")); err != nil || v.TargetID() != c2 {
		t.Fatalf("origin/main = (%v, %v), want %s", v, err, c2)
	}
	if v, err := loc.refs.Lookup(ctx, reference.MustNewName("refs/tags/v1-outer")); err != nil || v.TargetID() != tagOuter {
		t.Fatalf("refs/tags/v1-outer = (%v, %v), want %s", v, err, tagOuter)
	}
	if v, err := loc.refs.Lookup(ctx, reference.MustNewName("refs/tags/v0")); err != nil || v.TargetID() != tagMovedLocal {
		t.Fatalf("moved tag v0 should remain %s, got (%v, %v)", tagMovedLocal, v, err)
	}
	if _, err := loc.refs.Lookup(ctx, reference.MustNewName("refs/remotes/origin/stale")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("expected stale tracking ref to be pruned, got %v", err)
	}
	if v, err := loc.refs.Lookup(ctx, reference.MustNewName("refs/remotes/origin/HEAD")); err != nil || !v.IsSymbolic() || v.Target().String() != "refs/remotes/origin/main" {
		t.Fatalf("origin/HEAD = (%v, %v)", v, err)
	}

	// 3. Re-applying an already-closed `FetchPlan` with a cancelled `ctx` returns `ErrCapabilityUnavailable` BEFORE `ctx.Err()` (`REQ-remote-precedence`)!
	cancCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, reErr := remote.ApplyFetchPlan(cancCtx, &plan, fOpts); !errors.Is(reErr, object.ErrCapabilityUnavailable) {
		t.Fatalf("expected ErrCapabilityUnavailable before ctx.Err() on closed quarantine, got %v", reErr)
	}

	// 4. Anonymous fetch (empty `ExplicitSpecs` and empty `Remote.FetchSpecs`) selects remote `HEAD` (`ForMerge: true`),
	// and `TagMode: TagsAll` + `Prune: true` (`PruneTags: false`) neither marks tags `ForMerge: true` nor prunes local-only tags!
	anonLoc := newTestRepo(object.SHA1)
	localOnlyTag := anonLoc.objs.putAnnotatedTag(ctx, cLocal1, object.KindCommit, "local-only")
	anonLoc.refs.putDirect("refs/tags/local-only", localOnlyTag)
	anonOpts := remote.DefaultFetchOptions()
	anonOpts.Format = object.SHA1
	anonOpts.RemoteURL = rawURL
	anonOpts.Dial = dialOpts
	anonOpts.Objects = anonLoc.objs
	anonOpts.Persister = anonLoc.objs
	anonOpts.LocalReferences = anonLoc.refs
	anonOpts.Updater = anonLoc.refs
	anonOpts.TagMode = remote.TagOverrideAll
	anonOpts.Prune = true
	anonOpts.PruneTags = false
	anonRes, err := remote.ExecuteFetch(ctx, anonOpts)
	if err != nil {
		t.Fatalf("ExecuteFetch(anonymous HEAD + TagsAll + Prune): %v", err)
	}
	if _, lErr := anonLoc.refs.Lookup(ctx, reference.MustNewName("refs/tags/local-only")); lErr != nil {
		t.Fatalf("Prune=true with PruneTags=false must NOT delete local-only tag under TagsAll, got %v", lErr)
	}
	sawHeadMerge := false
	for _, fh := range anonRes.Plan.FetchHead {
		if fh.SourceName == "HEAD" && fh.ForMerge {
			sawHeadMerge = true
		}
		if strings.HasPrefix(fh.SourceName, "refs/tags/") && fh.ForMerge {
			t.Fatalf("TagsAll tag %s must NOT be marked ForMerge=true in FETCH_HEAD!", fh.SourceName)
		}
	}
	if !sawHeadMerge {
		t.Fatalf("anonymous fetch did not select remote HEAD ForMerge=true: %+v", anonRes.Plan.FetchHead)
	}

	// 5. `Tracking` resolves current branch from `LocalReferences` `HEAD` even when `HasCurrentBranch == false`,
	// local-branch upstream (`refs/heads/main`) is NOT misattributed to `"origin"`,
	// and `OpportunisticMap` without `ExplicitSpecs` fails preflight with `ErrInvalidRemotePlan`!
	badOppOpts := fOpts
	badOppOpts.ClearOpportunisticMap = true
	if _, err := remote.PlanFetch(ctx, badOppOpts); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("expected ErrInvalidRemotePlan for ClearOpportunisticMap without ExplicitSpecs, got %v", err)
	}
	headDerivedOpts := fOpts
	headDerivedOpts.Persister = loc.objs
	headDerivedOpts.CurrentBranch = opt.Val[reference.Name]{}
	headDerivedOpts.Tracking = revision.TrackingSourceFunc(func(branch string) (revision.BranchTracking, bool) {
		if branch == "main" {
			// Simulate `remote = "."` local branch upstream (`refs/heads/main`): must NOT mark origin's main ForMerge!
			return revision.BranchTracking{Upstream: reference.MustNewName("refs/heads/main")}, true
		}
		return revision.BranchTracking{}, false
	})
	dotPlan, err := remote.PlanFetch(ctx, headDerivedOpts)
	if err != nil {
		t.Fatalf("PlanFetch(local upstream): %v", err)
	}
	_ = dotPlan.Quarantine.Discard()
	for _, fh := range dotPlan.FetchHead {
		if fh.ForMerge {
			t.Fatalf("local-branch upstream (remote='.') should not mark origin %s ForMerge=true!", fh.SourceName)
		}
	}
}

func TestFetchFollowRemoteHeadMirrorProtectionAndCoalescedDirectIntents(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-remote-fetch-protection",
		"REQ-remote-follow-head-mode",
		"REQ-remote-follow-head-notice",
		"REQ-remote-follow-head-mirror",
		"REQ-remote-policy-boundary",
		"REQ-remote-map-conflict",
	)

	ctx := context.Background()
	srv := newTestRepo(object.SHA1)
	b := srv.objs.putBlob(ctx, "hello\n")
	tr := srv.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: b})
	c := srv.objs.putCommit(ctx, tr, nil, 1700000100, "init\n")
	srv.refs.putDirect("refs/heads/main", c)
	srv.refs.putSymbolic("HEAD", "refs/heads/main")

	rawURL, dialOpts := newInMemUploadAndReceivePeer(t, srv, transport.ProtocolV2)

	// 1. Non-bare repo with `Remote.Mirror = true` (`BareMirror = false`) MUST NOT retarget local `HEAD`!
	loc := newTestRepo(object.SHA1)
	loc.refs.putSymbolic("HEAD", "refs/heads/feature")
	rem := remote.Default()
	rem.Name = "origin"
	rem.FetchURLs = []string{rawURL}
	rem.Mirror = true
	rem.FetchSpecs = []refspec.Spec{
		mustParseSpec(t, "+refs/heads/*:refs/remotes/origin/*", refspec.ModeFetch, object.SHA1),
	}
	opts := remote.DefaultFetchOptions()
	opts.Format = object.SHA1
	opts.Remote = rem
	opts.Dial = dialOpts
	opts.BareMirror = false
	opts.Objects = loc.objs
	opts.Persister = loc.objs
	opts.LocalReferences = loc.refs
	opts.Updater = loc.refs

	if _, err := remote.ExecuteFetch(ctx, opts); err != nil {
		t.Fatalf("ExecuteFetch(Remote.Mirror=true, BareMirror=false): %v", err)
	}
	if hVal, err := loc.refs.Lookup(ctx, reference.MustNewName("HEAD")); err != nil || !hVal.IsSymbolic() || hVal.Target().String() != "refs/heads/feature" {
		t.Fatalf("non-bare fetch retargeted HEAD to %v (err=%v)!", hVal, err)
	}

	// 2. `WarnIfNotBranch` exempts direct `refs/remotes/origin/HEAD` as well!
	loc.refs.putDirect("refs/remotes/origin/HEAD", c)
	opts.Remote.FollowRemoteHEAD = settings.FollowRemoteHeadWarn
	opts.Remote.WarnIfNotBranch = "main"
	planExempt, err := remote.PlanFetch(ctx, opts)
	if err != nil {
		t.Fatalf("PlanFetch(WarnIfNotBranch=main): %v", err)
	}
	_ = planExempt.Quarantine.Discard()
	if len(planExempt.Notices) != 0 {
		t.Fatalf("expected WarnIfNotBranch=main to suppress direct HEAD notice, got %v", planExempt.Notices)
	}

	opts.Remote.WarnIfNotBranch = "other"
	planWarn, err := remote.PlanFetch(ctx, opts)
	if err != nil {
		t.Fatalf("PlanFetch(WarnIfNotBranch=other): %v", err)
	}
	_ = planWarn.Quarantine.Discard()
	if len(planWarn.Notices) != 1 {
		t.Fatalf("expected 1 notice when WarnIfNotBranch!=main, got %v", planWarn.Notices)
	}

	// 3. Checked-out branch protection rejects fetching into checked-out branch unless `UpdateHeadOK` is true!
	locCO := newTestRepo(object.SHA1)
	locCO.refs.putDirect("refs/heads/main", c)
	locCO.refs.putSymbolic("HEAD", "refs/heads/main")
	coOpts := remote.DefaultFetchOptions()
	coOpts.Format = object.SHA1
	coOpts.RemoteURL = rawURL
	coOpts.Dial = dialOpts
	coOpts.ExplicitSpecs = []refspec.Spec{
		mustParseSpec(t, "refs/heads/main:refs/heads/main", refspec.ModeFetch, object.SHA1),
	}
	coOpts.Objects = locCO.objs
	coOpts.Persister = locCO.objs
	coOpts.LocalReferences = locCO.refs
	coOpts.Updater = locCO.refs
	coOpts.Registry = newTestWorktreeRegistry(locCO.objs, locCO.refs)
	if _, err := remote.PlanFetch(ctx, coOpts); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("expected ErrInvalidRemotePlan fetching into checked-out branch without UpdateHeadOK, got %v", err)
	}

	// 4. Coalesced `DirectIntents` preserve `HistoryMessage` and `ForMerge` accurately!
	locDirect := newTestRepo(object.SHA1)
	dOpts := remote.DefaultFetchOptions()
	dOpts.MappingPolicy = remote.MappingPolicyDirect
	dOpts.Format = object.SHA1
	dOpts.RemoteURL = rawURL
	dOpts.Dial = dialOpts
	dOpts.Objects = locDirect.objs
	dOpts.Persister = locDirect.objs
	dOpts.LocalReferences = locDirect.refs
	dOpts.Updater = locDirect.refs
	dOpts.Committer = object.Identity{Name: "D", Email: "d@example.com", When: object.RecordedTime{Seconds: 1700006000}}
	dOpts.DirectIntents = []remote.DirectFetchIntent{
		{
			SourceID:       c,
			SourceName:     "refs/heads/main",
			Destination:    reference.MustNewName("refs/heads/dup"),
			ForMerge:       false,
			HistoryMessage: "msg-dup",
		},
		{
			SourceID:       c,
			SourceName:     "refs/heads/main",
			Destination:    reference.MustNewName("refs/heads/dup"),
			ForMerge:       true,
			HistoryMessage: "msg-dup-2",
		},
		{
			SourceID:       c,
			SourceName:     "refs/heads/main",
			Destination:    reference.MustNewName("refs/heads/second"),
			ForMerge:       false,
			HistoryMessage: "msg-second",
		},
	}
	dRes, err := remote.ExecuteFetch(ctx, dOpts)
	if err != nil {
		t.Fatalf("ExecuteFetch(DirectIntents): %v", err)
	}
	if len(dRes.Plan.Candidates) != 2 || dRes.Plan.Candidates[0].HistoryMessage != "msg-dup" || dRes.Plan.Candidates[1].HistoryMessage != "msg-second" {
		t.Fatalf("coalesced DirectIntents misaligned HistoryMessage: %+v", dRes.Plan.Candidates)
	}
	if len(dRes.Plan.FetchHead) != 1 || !dRes.Plan.FetchHead[0].ForMerge {
		t.Fatalf("expected coalesced DirectIntents ForMerge=true, got %+v", dRes.Plan.FetchHead)
	}

	// 5. `TagsAll` conflict checking with `ExplicitSpecs`, duplicate opportunistic `+` force coalescing,
	// and `TagsAll` precedence over opportunistic `refs/tags/*` mappings!
	bTag := srv.objs.putBlob(ctx, "tag-v1\n")
	trTag := srv.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: bTag})
	cTag := srv.objs.putCommit(ctx, trTag, []object.ID{c}, 1700000200, "tag-commit\n")
	bBrV1 := srv.objs.putBlob(ctx, "branch-v1\n")
	trBrV1 := srv.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: bBrV1})
	cBrV1 := srv.objs.putCommit(ctx, trBrV1, []object.ID{c}, 1700000300, "branch-v1\n")
	srv.refs.putDirect("refs/tags/v1", cTag)
	srv.refs.putDirect("refs/heads/v1", cBrV1)

	// 5a. Conflicting `ExplicitSpecs` (`refs/heads/main:refs/tags/v1` -> `c`) vs `TagsAll` (`refs/tags/v1` -> `cTag`) fails with `ErrInvalidRemotePlan`!
	confOpts := remote.DefaultFetchOptions()
	confOpts.Format = object.SHA1
	confOpts.RemoteURL = rawURL
	confOpts.Dial = dialOpts
	confOpts.TagMode = remote.TagOverrideAll
	confOpts.ExplicitSpecs = []refspec.Spec{
		mustParseSpec(t, "refs/heads/main:refs/tags/v1", refspec.ModeFetch, object.SHA1),
	}
	confLoc := newTestRepo(object.SHA1)
	confOpts.Objects = confLoc.objs
	confOpts.Persister = confLoc.objs
	confOpts.LocalReferences = confLoc.refs
	if _, err := remote.PlanFetch(ctx, confOpts); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("expected ErrInvalidRemotePlan on ExplicitSpecs vs TagsAll destination conflict, got %v", err)
	}

	// 5b. Duplicate `OpportunisticMap` entries targeting `refs/remotes/origin/main` coalesce `+` force over a diverged local ref!
	oppForceLoc := newTestRepo(object.SHA1)
	_ = oppForceLoc.objs.putBlob(ctx, "hello\n")
	_ = oppForceLoc.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: b})
	_ = oppForceLoc.objs.putCommit(ctx, tr, nil, 1700000100, "init\n")
	bDiv := oppForceLoc.objs.putBlob(ctx, "local-div\n")
	trDiv := oppForceLoc.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: bDiv})
	cDiv := oppForceLoc.objs.putCommit(ctx, trDiv, []object.ID{c}, 1700000400, "local-div\n")
	oppForceLoc.refs.putDirect("refs/remotes/origin/main", cDiv)

	oppForceOpts := remote.DefaultFetchOptions()
	oppForceOpts.Format = object.SHA1
	oppForceOpts.RemoteURL = rawURL
	oppForceOpts.Dial = dialOpts
	oppForceOpts.ExplicitSpecs = []refspec.Spec{
		mustParseSpec(t, "refs/heads/main:refs/heads/local-main", refspec.ModeFetch, object.SHA1),
	}
	oppForceOpts.OpportunisticMap = []refspec.Spec{
		mustParseSpec(t, "refs/heads/*:refs/remotes/origin/*", refspec.ModeFetch, object.SHA1),
		mustParseSpec(t, "+refs/heads/main:refs/remotes/origin/main", refspec.ModeFetch, object.SHA1),
	}
	oppForceOpts.Objects = oppForceLoc.objs
	oppForceOpts.Persister = oppForceLoc.objs
	oppForceOpts.LocalReferences = oppForceLoc.refs
	oppForcePlan, err := remote.PlanFetch(ctx, oppForceOpts)
	if err != nil {
		t.Fatalf("PlanFetch(duplicate opportunistic force): %v", err)
	}
	_ = oppForcePlan.Quarantine.Discard()
	sawForcedOpp := false
	for _, cand := range oppForcePlan.Candidates {
		if cand.Destination.String() == "refs/remotes/origin/main" {
			if cand.Kind != remote.ChangeForced || !cand.Force || len(cand.Provenance) != 2 {
				t.Fatalf("expected ChangeForced with 2 provenance entries on coalesced opportunistic tracking ref, got %+v", cand)
			}
			sawForcedOpp = true
		}
	}
	if !sawForcedOpp {
		t.Fatalf("missing refs/remotes/origin/main candidate in %+v", oppForcePlan.Candidates)
	}

	// 5c. `TagsAll` takes precedence over opportunistic `+refs/heads/*:refs/tags/*` for `refs/tags/v1` and retains `refs/tags/v1` in `FETCH_HEAD`!
	oppTagLoc := newTestRepo(object.SHA1)
	oppTagOpts := remote.DefaultFetchOptions()
	oppTagOpts.Format = object.SHA1
	oppTagOpts.RemoteURL = rawURL
	oppTagOpts.Dial = dialOpts
	oppTagOpts.TagMode = remote.TagOverrideAll
	oppTagOpts.ExplicitSpecs = []refspec.Spec{
		mustParseSpec(t, "refs/heads/v1", refspec.ModeFetch, object.SHA1),
	}
	oppTagOpts.OpportunisticMap = []refspec.Spec{
		mustParseSpec(t, "+refs/heads/*:refs/tags/*", refspec.ModeFetch, object.SHA1),
	}
	oppTagOpts.Objects = oppTagLoc.objs
	oppTagOpts.Persister = oppTagLoc.objs
	oppTagOpts.LocalReferences = oppTagLoc.refs
	oppTagPlan, err := remote.PlanFetch(ctx, oppTagOpts)
	if err != nil {
		t.Fatalf("PlanFetch(TagsAll over opportunistic): %v", err)
	}
	_ = oppTagPlan.Quarantine.Discard()
	sawTagDest := false
	for _, cand := range oppTagPlan.Candidates {
		if cand.Destination.String() == "refs/tags/v1" {
			if cand.SourceID != cTag || cand.SourceName != "refs/tags/v1" {
				t.Fatalf("expected TagsAll (cTag) to win over opportunistic branch on refs/tags/v1, got %+v", cand)
			}
			sawTagDest = true
		}
	}
	if !sawTagDest {
		t.Fatalf("missing refs/tags/v1 candidate in %+v", oppTagPlan.Candidates)
	}
	sawFHBranch, sawFHTag := false, false
	for _, fh := range oppTagPlan.FetchHead {
		if fh.SourceName == "refs/heads/v1" && fh.ForMerge {
			sawFHBranch = true
		}
		if fh.SourceName == "refs/tags/v1" && !fh.ForMerge {
			sawFHTag = true
		}
	}
	if !sawFHBranch || !sawFHTag {
		t.Fatalf("expected both refs/heads/v1 (ForMerge=true) and refs/tags/v1 (ForMerge=false) in FETCH_HEAD, got %+v", oppTagPlan.FetchHead)
	}

	// 5d. `porcelain/remote.Fetch` over `import` helper: `DryRun: true` leaves private refs untouched, whereas real `Fetch` commits both private and tracking refs (`? ... unchanged` supported)!
	hFetchLoc := newTestRepo(object.SHA1)
	makeImpCarrier := func(unchangedOnly bool) transport.Carrier {
		cOpts := remotehelper.DefaultCarrierOptions()
		cOpts.RemoteName = "origin"
		cOpts.Format = object.SHA1
		cOpts.Objects = hFetchLoc.objs
		cOpts.Persister = hFetchLoc.objs
		cOpts.LocalReferences = hFetchLoc.refs
		cOpts.Updater = hFetchLoc.refs
		cOpts.Authorizer = transport.ProgramAuthorizerFunc(func(context.Context, transport.ProcessRequest) (bool, error) { return true, nil })
		cOpts.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
			return startHelperScriptedProcess(t, func(br *bufio.Reader, w io.Writer) int {
				for {
					line, rErr := br.ReadString('\n')
					if rErr != nil || line == "\n" {
						return 0
					}
					switch {
					case line == "capabilities\n":
						_, _ = io.WriteString(w, "import\nrefspec refs/heads/*:refs/testgit/origin/heads/*\n\n")
					case line == "list\n":
						if unchangedOnly {
							_, _ = io.WriteString(w, "? refs/heads/main unchanged\n\n")
						} else {
							_, _ = io.WriteString(w, "? refs/heads/main\n\n")
						}
					case line == "import refs/heads/main\n":
						_, _ = br.ReadString('\n')
						_, _ = io.WriteString(w, "feature done\nblob\nmark :1\ndata 4\nabc\ncommit refs/testgit/origin/heads/main\nmark :2\ncommitter Test <t@example.com> 1700000000 +0000\ndata 3\nhi\nM 100644 :1 a.txt\n\ndone\n")
					}
				}
			}), nil
		})
		return remotehelper.NewCarrier(cOpts)
	}

	hRem := remote.Default()
	hRem.Name = "origin"
	hRem.FetchURLs = []string{"testgit::/tmp/remote"}
	hRem.FetchSpecs = []refspec.Spec{mustParseSpec(t, "+refs/heads/*:refs/remotes/origin/*", refspec.ModeFetch, object.SHA1)}

	hFetchOpts := remote.DefaultFetchOptions()
	hFetchOpts.Format = object.SHA1
	hFetchOpts.Remote = hRem
	hFetchOpts.Dial = transport.DefaultDialOptions()
	hFetchOpts.Dial.Format = object.SHA1
	hFetchOpts.Dial.SchemePolicy = transport.AllowSchemes("testgit")
	hFetchOpts.Dial.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "testgit", Carrier: makeImpCarrier(false)})
	hFetchOpts.Objects = hFetchLoc.objs
	hFetchOpts.Persister = hFetchLoc.objs
	hFetchOpts.LocalReferences = hFetchLoc.refs
	hFetchOpts.Updater = hFetchLoc.refs
	hFetchOpts.DryRun = true

	if _, err := remote.ExecuteFetch(ctx, hFetchOpts); err != nil {
		t.Fatalf("DryRun helper Fetch: %v", err)
	}
	if _, lErr := hFetchLoc.refs.Lookup(ctx, reference.MustNewName("refs/testgit/origin/heads/main")); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("DryRun helper Fetch mutated private ref: %v", lErr)
	}

	hFetchOpts.DryRun = false
	if _, err := remote.ExecuteFetch(ctx, hFetchOpts); err != nil {
		t.Fatalf("Real helper Fetch: %v", err)
	}
	privTip, err := hFetchLoc.refs.Lookup(ctx, reference.MustNewName("refs/testgit/origin/heads/main"))
	trackTip, tErr := hFetchLoc.refs.Lookup(ctx, reference.MustNewName("refs/remotes/origin/main"))
	if err != nil || tErr != nil || !privTip.TargetID().IsSet() || trackTip.TargetID() != privTip.TargetID() {
		t.Fatalf("expected committed private & tracking refs to match after helper Fetch, got priv=(%v,%v) track=(%v,%v)", privTip, err, trackTip, tErr)
	}

	// Second fetch where helper advertises `? refs/heads/main unchanged` resolves cleanly from private ref!
	hFetchOpts.Dial.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "testgit", Carrier: makeImpCarrier(true)})
	if _, err := remote.ExecuteFetch(ctx, hFetchOpts); err != nil {
		t.Fatalf("Unchanged helper Fetch: %v", err)
	}
}

func TestFetchTypedFilterMutualExclusionAndCustomHeadRef(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	srv := newTestRepo(object.SHA1)
	b1 := srv.objs.putBlob(ctx, "filter-blob\n")
	t1 := srv.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: b1})
	c1 := srv.objs.putCommit(ctx, t1, nil, 1700090000, "c1\n")
	srv.refs.putDirect("refs/heads/main", c1)
	srv.refs.putSymbolic("HEAD", "refs/heads/main")
	rawURL, dialOpts := newInMemUploadAndReceivePeer(t, srv, transport.ProtocolV2)

	// 1. Mutual exclusion between `Filter` and `FilterSpec` / `PartialCloneFilter`, and local-only filter rejection.
	badTransferOpts := remote.DefaultFetchOptions()
	badTransferOpts.RemoteURL = rawURL
	badTransferOpts.Dial = dialOpts
	badTransferOpts.Transfer.Filter = revision.FilterBlobNone()
	badTransferOpts.Transfer.FilterSpec = "blob:none"
	if _, err := remote.PlanFetch(ctx, badTransferOpts); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("expected ErrInvalidRemotePlan when both Filter and FilterSpec are set, got %v", err)
	}

	badRemOpts := remote.DefaultFetchOptions()
	badRemOpts.RemoteURL = rawURL
	badRemOpts.Dial = dialOpts
	badRemOpts.Remote.Filter = revision.FilterBlobNone()
	badRemOpts.Remote.PartialCloneFilter = "blob:none"
	if _, err := remote.PlanFetch(ctx, badRemOpts); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("expected ErrInvalidRemotePlan when both Remote.Filter and PartialCloneFilter are set, got %v", err)
	}

	localOnlyFlt, _ := revision.FilterCustom(revision.FilterProviderFunc(func(context.Context, object.Reader, bool) (revision.FilterSession, error) {
		return nil, nil
	}))
	capErrOpts := remote.DefaultFetchOptions()
	capErrOpts.RemoteURL = rawURL
	capErrOpts.Dial = dialOpts
	capErrOpts.Transfer.Filter = localOnlyFlt
	if _, err := remote.PlanFetch(ctx, capErrOpts); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("expected ErrCapabilityUnavailable for local-only ObjectFilter, got %v", err)
	}

	// 2. Typed `Filter: revision.FilterBlobNone()` omits blob on wire, and `BareMirror` + custom `HeadRef` updates `HeadRef` instead of `"HEAD"`.
	promBack := newTestMemObjectStore(object.SHA1)
	promWrap := promisor.WrapStore(promBack)
	locRefs := newTestMemRefStore()
	customHead := reference.MustNewName("worktrees/wt1/HEAD")

	okOpts := remote.DefaultFetchOptions()
	okOpts.Format = object.SHA1
	okOpts.RemoteURL = rawURL
	okOpts.Dial = dialOpts
	okOpts.Remote.Name = "origin"
	okOpts.Remote.FetchSpecs = []refspec.Spec{mustParseSpec(t, "+refs/*:refs/*", refspec.ModeFetch, object.SHA1)}
	okOpts.BareMirror = true
	okOpts.HeadRef = customHead
	okOpts.Transfer.Filter = revision.FilterBlobNone()
	okOpts.Objects = promWrap
	okOpts.Persister = promWrap
	okOpts.Promisor = promWrap
	okOpts.LocalReferences = locRefs
	okOpts.Updater = locRefs

	if _, err := remote.ExecuteFetch(ctx, okOpts); err != nil {
		t.Fatalf("ExecuteFetch(FilterBlobNone + custom HeadRef): %v", err)
	}
	if hasBlob, _ := promBack.Has(ctx, b1); hasBlob {
		t.Fatalf("FilterBlobNone unexpectedly downloaded blob %s", b1)
	}
	if hv, lErr := locRefs.Lookup(ctx, customHead); lErr != nil || !hv.IsSymbolic() || hv.Target().String() != "refs/heads/main" {
		t.Fatalf("customHead = (%v, %v), want symbolic -> refs/heads/main", hv, lErr)
	}
	if _, lErr := locRefs.Lookup(ctx, reference.MustNewName("HEAD")); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("expected default HEAD untouched when custom HeadRef is set, got %v", lErr)
	}
}

func TestFetchOpportunisticMapClearTagOverrideAndSavedCreationToken(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-remote-fetch-refmap",
		"REQ-remote-tag-selection",
		"REQ-remote-precedence",
	)

	ctx := context.Background()
	srv := newTestRepo(object.SHA1)
	b := srv.objs.putBlob(ctx, "hello\n")
	tr := srv.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: b})
	c := srv.objs.putCommit(ctx, tr, nil, 1700000100, "init\n")
	tagID := srv.objs.putAnnotatedTag(ctx, c, object.KindCommit, "v1.0")
	srv.refs.putDirect("refs/heads/main", c)
	srv.refs.putDirect("refs/tags/v1.0", tagID)
	srv.refs.putSymbolic("HEAD", "refs/heads/main")
	rawURL, dialOpts := newInMemUploadAndReceivePeer(t, srv, transport.ProtocolV2)

	rem := remote.Default()
	rem.Name = "origin"
	rem.FetchURLs = []string{rawURL}
	rem.FetchSpecs = []refspec.Spec{mustParseSpec(t, "+refs/heads/*:refs/remotes/origin/*", refspec.ModeFetch, object.SHA1)}
	rem.TagMode = settings.TagsNone

	// 1. Setting both ClearOpportunisticMap and non-empty OpportunisticMap fails preflight, as does invalid TagOverrideMode!
	bothOpts := remote.DefaultFetchOptions()
	bothOpts.Format = object.SHA1
	bothOpts.Remote = rem
	bothOpts.Dial = dialOpts
	bothOpts.ExplicitSpecs = []refspec.Spec{mustParseSpec(t, "refs/heads/main", refspec.ModeFetch, object.SHA1)}
	bothOpts.ClearOpportunisticMap = true
	bothOpts.OpportunisticMap = []refspec.Spec{mustParseSpec(t, "+refs/heads/*:refs/remotes/custom/*", refspec.ModeFetch, object.SHA1)}
	if _, err := remote.PlanFetch(ctx, bothOpts); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("PlanFetch(ClearOpportunisticMap + OpportunisticMap) = %v, want ErrInvalidRemotePlan", err)
	}

	badTagOpts := remote.DefaultFetchOptions()
	badTagOpts.Remote = rem
	badTagOpts.TagMode = remote.TagOverrideMode(99)
	if _, err := remote.PlanFetch(ctx, badTagOpts); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("PlanFetch(invalid TagOverrideMode) = %v, want ErrInvalidRemotePlan", err)
	}

	// 2. Non-empty OpportunisticMap applies without any boolean gate, and TagOverrideAuto overrides Remote.TagMode=TagsNone!
	locOpp := newTestRepo(object.SHA1)
	oppOpts := remote.DefaultFetchOptions()
	oppOpts.Format = object.SHA1
	oppOpts.Remote = rem
	oppOpts.Dial = dialOpts
	oppOpts.ExplicitSpecs = []refspec.Spec{mustParseSpec(t, "refs/heads/main:refs/heads/local-main", refspec.ModeFetch, object.SHA1)}
	oppOpts.OpportunisticMap = []refspec.Spec{mustParseSpec(t, "+refs/heads/*:refs/remotes/custom/*", refspec.ModeFetch, object.SHA1)}
	oppOpts.TagMode = remote.TagOverrideAuto
	oppOpts.Objects = locOpp.objs
	oppOpts.Persister = locOpp.objs
	oppOpts.LocalReferences = locOpp.refs
	oppOpts.Updater = locOpp.refs
	if _, err := remote.ExecuteFetch(ctx, oppOpts); err != nil {
		t.Fatalf("ExecuteFetch(OpportunisticMap + TagOverrideAuto): %v", err)
	}
	if _, err := locOpp.refs.Lookup(ctx, reference.MustNewName("refs/remotes/custom/main")); err != nil {
		t.Fatalf("expected non-empty OpportunisticMap applied to refs/remotes/custom/main: %v", err)
	}
	if _, err := locOpp.refs.Lookup(ctx, reference.MustNewName("refs/remotes/origin/main")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("expected Remote.FetchSpecs overridden by OpportunisticMap, got %v", err)
	}
	if _, err := locOpp.refs.Lookup(ctx, reference.MustNewName("refs/tags/v1.0")); err != nil {
		t.Fatalf("expected TagOverrideAuto to override Remote.TagMode=TagsNone and fetch refs/tags/v1.0: %v", err)
	}

	// 3. ClearOpportunisticMap=true suppresses Remote.FetchSpecs opportunistic updates!
	locClear := newTestRepo(object.SHA1)
	clearOpts := remote.DefaultFetchOptions()
	clearOpts.Format = object.SHA1
	clearOpts.Remote = rem
	clearOpts.Dial = dialOpts
	clearOpts.ExplicitSpecs = []refspec.Spec{mustParseSpec(t, "refs/heads/main", refspec.ModeFetch, object.SHA1)}
	clearOpts.ClearOpportunisticMap = true
	clearOpts.Objects = locClear.objs
	clearOpts.Persister = locClear.objs
	clearOpts.LocalReferences = locClear.refs
	clearOpts.Updater = locClear.refs
	if _, err := remote.ExecuteFetch(ctx, clearOpts); err != nil {
		t.Fatalf("ExecuteFetch(ClearOpportunisticMap): %v", err)
	}
	if _, err := locClear.refs.Lookup(ctx, reference.MustNewName("refs/remotes/origin/main")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("expected ClearOpportunisticMap to suppress refs/remotes/origin/main, got %v", err)
	}
}

func TestFetchCustomHeadRefDestinationAbsentDirectSymbolicAndProtection(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-remote-fetch-old",
		"REQ-remote-fetch-protection",
		"REQ-remote-policy-boundary",
	)

	ctx := context.Background()
	srv := newTestRepo(object.SHA1)
	bMain := srv.objs.putBlob(ctx, "main\n")
	tMain := srv.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: bMain})
	cMain := srv.objs.putCommit(ctx, tMain, nil, 1700100100, "main\n")

	bFeat1 := srv.objs.putBlob(ctx, "feat-1\n")
	tFeat1 := srv.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: bFeat1})
	cFeat1 := srv.objs.putCommit(ctx, tFeat1, []object.ID{cMain}, 1700100200, "feat-1\n")

	bFeat2 := srv.objs.putBlob(ctx, "feat-2\n")
	tFeat2 := srv.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: bFeat2})
	cFeat2 := srv.objs.putCommit(ctx, tFeat2, []object.ID{cFeat1}, 1700100300, "feat-2\n")

	srv.refs.putDirect("refs/heads/main", cMain)
	srv.refs.putDirect("refs/heads/feat", cFeat1)
	srv.refs.putSymbolic("HEAD", "refs/heads/main")
	rawURL, dialOpts := newInMemUploadAndReceivePeer(t, srv, transport.ProtocolV2)

	loc := newTestRepo(object.SHA1)
	bLoc := loc.objs.putBlob(ctx, "main\n")
	tLoc := loc.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: bLoc})
	cLocMain := loc.objs.putCommit(ctx, tLoc, nil, 1700100100, "main\n")
	loc.refs.putDirect("refs/heads/main", cLocMain)
	loc.refs.putSymbolic("HEAD", "refs/heads/main")

	customHead := reference.MustNewName("worktrees/dst/HEAD")
	wsLinked, _ := worktree.NewTreeWorkspace(object.SHA1, nil, loc.objs)
	wtLinked, err := worktree.OpenWithOptions(loc.objs, loc.refs, wsLinked, nil, worktree.Options{
		ID:      "dst",
		Path:    "/repo-dst",
		HeadRef: customHead,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Bare main repository with ONLY the linked worktree checked out at "worktrees/dst/HEAD"
	// (so root "HEAD" is NOT checked out, ensuring checkDestProtected specifically checks customHead!).
	reg := &testWorktreeRegistry{
		linked: []*worktree.Worktree{wtLinked},
	}

	assertRootHeadUntouched := func() {
		t.Helper()
		hv, lErr := loc.refs.Lookup(ctx, reference.MustNewName("HEAD"))
		if lErr != nil || !hv.IsSymbolic() || hv.Target().String() != "refs/heads/main" {
			t.Fatalf("root HEAD mutated: (%v, %v), want symbolic refs/heads/main", hv, lErr)
		}
		mv, mErr := loc.refs.Lookup(ctx, reference.MustNewName("refs/heads/main"))
		if mErr != nil || mv.TargetID() != cLocMain {
			t.Fatalf("refs/heads/main mutated: (%v, %v), want %s", mv, mErr, cLocMain)
		}
	}

	baseOpts := remote.DefaultFetchOptions()
	baseOpts.MappingPolicy = remote.MappingPolicyDirect
	baseOpts.Format = object.SHA1
	baseOpts.RemoteURL = rawURL
	baseOpts.Dial = dialOpts
	baseOpts.Objects = loc.objs
	baseOpts.Persister = loc.objs
	baseOpts.LocalReferences = loc.refs
	baseOpts.Updater = loc.refs
	baseOpts.Registry = reg
	baseOpts.HeadRef = customHead
	baseOpts.DirectIntents = []remote.DirectFetchIntent{{
		SourceID:    cFeat1,
		SourceName:  "refs/heads/feat",
		Destination: reference.MustNewName("HEAD"),
	}}

	// 1. Checked-out protection rejects fetching into absent custom HeadRef ("worktrees/dst/HEAD") when UpdateHeadOK is false.
	_, pErr := remote.PlanFetch(ctx, baseOpts)
	var planErr *refspec.InvalidRemotePlanError
	if !errors.As(pErr, &planErr) || planErr.Destination != customHead.String() {
		t.Fatalf("PlanFetch(absent custom HeadRef, UpdateHeadOK=false) = %v, want InvalidRemotePlanError for %q", pErr, customHead)
	}
	assertRootHeadUntouched()

	// 2. With UpdateHeadOK=true and "worktrees/dst/HEAD" initially absent, Destination="HEAD" creates "worktrees/dst/HEAD" directly!
	allowOpts := baseOpts
	allowOpts.UpdateHeadOK = true
	resNew, err := remote.ExecuteFetch(ctx, allowOpts)
	if err != nil {
		t.Fatalf("ExecuteFetch(absent custom HeadRef -> ChangeNew): %v", err)
	}
	if len(resNew.Plan.Candidates) != 1 ||
		resNew.Plan.Candidates[0].ResolvedDest != customHead ||
		resNew.Plan.Candidates[0].Kind != remote.ChangeNew {
		t.Fatalf("unexpected candidate for absent custom HeadRef: %+v", resNew.Plan.Candidates)
	}
	if dv, lErr := loc.refs.Lookup(ctx, customHead); lErr != nil || !dv.IsDirect() || dv.TargetID() != cFeat1 {
		t.Fatalf("worktrees/dst/HEAD = (%v, %v), want direct %s", dv, lErr, cFeat1)
	}
	assertRootHeadUntouched()

	// 3. When "worktrees/dst/HEAD" is now direct at cFeat1, fetching child cFeat2 fast-forwards "worktrees/dst/HEAD"!
	srv.refs.putDirect("refs/heads/feat", cFeat2)
	allowOpts.DirectIntents = []remote.DirectFetchIntent{{
		SourceID:    cFeat2,
		SourceName:  "refs/heads/feat",
		Destination: reference.MustNewName("HEAD"),
	}}
	resFF, err := remote.ExecuteFetch(ctx, allowOpts)
	if err != nil {
		t.Fatalf("ExecuteFetch(direct custom HeadRef -> ChangeFastForward): %v", err)
	}
	if len(resFF.Plan.Candidates) != 1 ||
		resFF.Plan.Candidates[0].ResolvedDest != customHead ||
		resFF.Plan.Candidates[0].Kind != remote.ChangeFastForward {
		t.Fatalf("unexpected candidate for direct custom HeadRef: %+v", resFF.Plan.Candidates)
	}
	if dv, lErr := loc.refs.Lookup(ctx, customHead); lErr != nil || !dv.IsDirect() || dv.TargetID() != cFeat2 {
		t.Fatalf("worktrees/dst/HEAD after FF = (%v, %v), want direct %s", dv, lErr, cFeat2)
	}
	assertRootHeadUntouched()

	// 4. When "worktrees/dst/HEAD" is symbolic -> refs/heads/wt-feat, Destination="HEAD" updates refs/heads/wt-feat!
	wtBranch := reference.MustNewName("refs/heads/wt-feat")
	loc.refs.putSymbolic(customHead.String(), wtBranch.String())
	resSym, err := remote.ExecuteFetch(ctx, allowOpts)
	if err != nil {
		t.Fatalf("ExecuteFetch(symbolic custom HeadRef -> refs/heads/wt-feat): %v", err)
	}
	if len(resSym.Plan.Candidates) != 1 || resSym.Plan.Candidates[0].ResolvedDest != wtBranch {
		t.Fatalf("unexpected candidate for symbolic custom HeadRef: %+v", resSym.Plan.Candidates)
	}
	if bv, lErr := loc.refs.Lookup(ctx, wtBranch); lErr != nil || bv.TargetID() != cFeat2 {
		t.Fatalf("refs/heads/wt-feat = (%v, %v), want %s", bv, lErr, cFeat2)
	}
	if sv, lErr := loc.refs.Lookup(ctx, customHead); lErr != nil || !sv.IsSymbolic() || sv.Target() != wtBranch {
		t.Fatalf("worktrees/dst/HEAD should remain symbolic -> %s, got (%v, %v)", wtBranch, sv, lErr)
	}
	assertRootHeadUntouched()

	// 5. Under MappingPolicyGit, ExplicitSpecs ["refs/heads/feat:HEAD"] qualifies destination "HEAD" to "refs/heads/HEAD"
	//    per REQ-remote-fetch-match without touching root "HEAD" or "worktrees/dst/HEAD"!
	gitOpts := remote.DefaultFetchOptions()
	gitOpts.Format = object.SHA1
	gitOpts.RemoteURL = rawURL
	gitOpts.Dial = dialOpts
	gitOpts.Objects = loc.objs
	gitOpts.Persister = loc.objs
	gitOpts.LocalReferences = loc.refs
	gitOpts.Updater = loc.refs
	gitOpts.HeadRef = customHead
	gitOpts.ExplicitSpecs = []refspec.Spec{mustParseSpec(t, "refs/heads/feat:HEAD", refspec.ModeFetch, object.SHA1)}
	if _, err := remote.ExecuteFetch(ctx, gitOpts); err != nil {
		t.Fatalf("ExecuteFetch(ExplicitSpecs refs/heads/feat:HEAD): %v", err)
	}
	if hv, lErr := loc.refs.Lookup(ctx, reference.MustNewName("refs/heads/HEAD")); lErr != nil || hv.TargetID() != cFeat2 {
		t.Fatalf("refs/heads/HEAD = (%v, %v), want %s", hv, lErr, cFeat2)
	}
	assertRootHeadUntouched()
}
