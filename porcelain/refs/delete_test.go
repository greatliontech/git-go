package refs_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	porcrefs "github.com/greatliontech/git-go/porcelain/refs"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestDeleteBranchAndDeleteMergedStackedProtection(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-branch-delete-check",
		"REQ-porcelain-branch-delete-remote",
		"REQ-porcelain-branch-delete-options",
		"REQ-porcelain-branch-delete-patterns",
		"REQ-porcelain-branch-delete-merged",
		"REQ-porcelain-branch-delete-stacked",
		"REQ-porcelain-branch-delete",
	)

	rig := newRefsRig(t)
	cBase := rig.putCommit(t, map[string]string{"a.txt": "base\n"}, nil, "base\n", 1700000100)
	cMerged := rig.putCommit(t, map[string]string{"a.txt": "merged\n"}, []object.Commit{cBase}, "merged\n", 1700000200)
	cOrigin := rig.putCommit(t, map[string]string{"a.txt": "origin\n"}, []object.Commit{cMerged}, "origin\n", 1700000300)
	cUnmerged := rig.putCommit(t, map[string]string{"b.txt": "wip\n"}, []object.Commit{cMerged}, "wip\n", 1700000400)

	rig.setRef(t, "refs/heads/main", cBase.ID())
	rig.setRef(t, "refs/remotes/origin/main", cOrigin.ID())
	rig.setRef(t, "refs/heads/feat-unmerged", cUnmerged.ID())
	rig.setRef(t, "refs/heads/feat-merged-up", cMerged.ID())
	rig.setRef(t, "refs/heads/stack-a", cMerged.ID())
	rig.setRef(t, "refs/heads/stack-b", cMerged.ID())
	rig.setRef(t, "refs/heads/stack-c", cUnmerged.ID())
	rig.setRef(t, "refs/heads/opt-out", cMerged.ID())
	rig.setRef(t, "refs/heads/pushed-same", cMerged.ID())

	// Configure tracking:
	// - feat-merged-up -> origin/main (merged into upstream, NOT into HEAD=cBase -> notice!)
	// - stack-a -> origin/main (merged)
	// - stack-b -> stack-a (merged into stack-a AND origin/main, used as base by unmerged stack-c!)
	// - stack-c -> stack-b (unmerged!)
	// - opt-out -> origin/main with deleteMerged=false
	// - pushed-same -> origin/main with pushesToUp=true
	rig.cfg.branches["feat-merged-up"] = memBranchEntry{remote: "origin", merges: []string{"refs/heads/main"}}
	rig.cfg.branches["stack-a"] = memBranchEntry{remote: "origin", merges: []string{"refs/heads/main"}}
	rig.cfg.branches["stack-b"] = memBranchEntry{remote: ".", merges: []string{"refs/heads/stack-a"}}
	rig.cfg.branches["stack-c"] = memBranchEntry{remote: ".", merges: []string{"refs/heads/stack-b"}}
	rig.cfg.branches["opt-out"] = memBranchEntry{remote: "origin", merges: []string{"refs/heads/main"}}
	rig.cfg.deleteMergedOptOut["opt-out"] = true
	rig.cfg.branches["pushed-same"] = memBranchEntry{remote: "origin", merges: []string{"refs/heads/main"}, pushesToUp: true}

	tgt := rig.target(t)

	// 1. Non-forced delete of unmerged branch fails with ErrPreconditionFailed.
	if _, err := porcrefs.DeleteBranch(rig.ctx, tgt, porcrefs.DeleteBranchOptions{Name: "feat-unmerged"}); !errors.Is(err, porcrefs.ErrPreconditionFailed) {
		t.Fatalf("DeleteBranch(unmerged) = %v, want ErrPreconditionFailed", err)
	}

	// 2. Non-forced delete of branch merged into upstream (but ahead of HEAD) succeeds with HEAD-disagreement notice & section removal!
	delUpRes, err := porcrefs.DeleteBranch(rig.ctx, tgt, porcrefs.DeleteBranchOptions{Name: "feat-merged-up"})
	if err != nil || !delUpRes.ConfigSectionRemoved || len(delUpRes.Notices) == 0 {
		t.Fatalf("DeleteBranch(feat-merged-up) = (%+v, %v)", delUpRes, err)
	}

	// 3. Checked-out branch cannot be deleted even with Force.
	if _, err := porcrefs.DeleteBranch(rig.ctx, tgt, porcrefs.DeleteBranchOptions{Name: "main", Force: true}); !errors.Is(err, porcrefs.ErrPreconditionFailed) {
		t.Fatalf("DeleteBranch(checked-out main) = %v, want ErrPreconditionFailed", err)
	}

	// 4. Bulk DeleteMergedBranches with stacked-base protection (`REQ-porcelain-branch-delete-stacked`):
	// In the 3-branch stack `origin/main <- stack-a (merged) <- stack-b (merged) <- stack-c (unmerged)`,
	// `stack-b` is protected because `stack-c` (outside the candidate set) uses `stack-b` as local upstream,
	// while `stack-a` remains selected for deletion and `stack-b`'s `remote`/`merge` configuration is cleared.
	rig.setRef(t, "refs/heads/del-base", cMerged.ID())
	rig.setRef(t, "refs/heads/unmerged-child", cUnmerged.ID())
	rig.cfg.branches["del-base"] = memBranchEntry{remote: "origin", merges: []string{"refs/heads/main"}}
	rig.cfg.branches["unmerged-child"] = memBranchEntry{remote: ".", merges: []string{"refs/heads/del-base"}}

	// DryRun mutates nothing!
	dryRes, err := porcrefs.DeleteMergedBranches(rig.ctx, tgt, porcrefs.DeleteMergedBranchesOptions{
		UpstreamPatterns: []string{"origin/*", "stack-*"},
		DryRun:           true,
	})
	if err != nil {
		t.Fatalf("DeleteMergedBranches(DryRun): %v", err)
	}
	if !slices.Equal(dryRes.Selected, []string{"stack-a"}) {
		t.Fatalf("DryRun Selected = %v, want [stack-a]", dryRes.Selected)
	}
	if !slices.Contains(dryRes.ProtectedBases, "stack-b") || !slices.Contains(dryRes.ProtectedBases, "del-base") || slices.Contains(dryRes.ProtectedBases, "stack-a") {
		t.Fatalf("ProtectedBases = %v, want [del-base stack-b] without stack-a", dryRes.ProtectedBases)
	}
	if !slices.Equal(dryRes.SkippedOptOut, []string{"opt-out"}) {
		t.Fatalf("SkippedOptOut = %v, want [opt-out]", dryRes.SkippedOptOut)
	}

	// Execute non-dry-run over the stack: `stack-a` and `clean-merged` are deleted,
	// `stack-b` is retained, and `stack-b`'s deleted local upstream is cleared!
	rig.setRef(t, "refs/heads/clean-merged", cMerged.ID())
	rig.cfg.branches["clean-merged"] = memBranchEntry{remote: "origin", merges: []string{"refs/heads/main"}}

	realRes, err := porcrefs.DeleteMergedBranches(rig.ctx, tgt, porcrefs.DeleteMergedBranchesOptions{
		UpstreamPatterns: []string{"origin/*", "stack-*"},
	})
	if err != nil {
		t.Fatalf("DeleteMergedBranches: %v", err)
	}
	if !slices.Equal(realRes.Selected, []string{"clean-merged", "stack-a"}) || len(realRes.Deleted) != 2 {
		t.Fatalf("DeleteMergedBranches result = %+v", realRes)
	}
	if !slices.Equal(realRes.ClearedUpstream, []string{"stack-b"}) {
		t.Fatalf("ClearedUpstream = %v, want [stack-b]", realRes.ClearedUpstream)
	}
	if _, lErr := rig.refs.Lookup(rig.ctx, reference.MustNewName("refs/heads/stack-a")); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("stack-a still exists: %v", lErr)
	}
	if _, lErr := rig.refs.Lookup(rig.ctx, reference.MustNewName("refs/heads/stack-b")); lErr != nil {
		t.Fatalf("protected stack-b was deleted: %v", lErr)
	}
	if bCfg := rig.cfg.branches["stack-b"]; bCfg.remote != "" || len(bCfg.merges) != 0 {
		t.Fatalf("stack-b upstream was not cleared: %+v", bCfg)
	}
	if _, lErr := rig.refs.Lookup(rig.ctx, reference.MustNewName("refs/heads/clean-merged")); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("clean-merged still exists: %v", lErr)
	}

	// Remote-tracking deletion skips ancestry check (`REQ-porcelain-branch-delete-remote`).
	rig.setRef(t, "refs/remotes/origin/stale", cUnmerged.ID())
	remDel, err := porcrefs.DeleteBranch(rig.ctx, tgt, porcrefs.DeleteBranchOptions{
		Name:           "origin/stale",
		RemoteTracking: true,
	})
	if err != nil || !remDel.RemoteTracking || remDel.DeletedID != cUnmerged.ID() {
		t.Fatalf("DeleteBranch(RemoteTracking) = (%+v, %v)", remDel, err)
	}

	// Typed BranchRef on DeleteBranch (`refs/heads/*` and `refs/remotes/*`) and mutual-exclusion checks.
	rig.setRef(t, "refs/heads/typed-del", cBase.ID())
	rig.setRef(t, "refs/remotes/origin/typed-rem", cUnmerged.ID())
	if _, err := porcrefs.DeleteBranch(rig.ctx, tgt, porcrefs.DeleteBranchOptions{
		Name:      "typed-del",
		BranchRef: reference.MustNewName("refs/heads/typed-del"),
	}); !errors.Is(err, porcrefs.ErrInvalidOptions) {
		t.Fatalf("DeleteBranch(Name + BranchRef) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcrefs.DeleteBranch(rig.ctx, tgt, porcrefs.DeleteBranchOptions{
		BranchRef:      reference.MustNewName("refs/heads/typed-del"),
		RemoteTracking: true,
	}); !errors.Is(err, porcrefs.ErrInvalidOptions) {
		t.Fatalf("DeleteBranch(refs/heads/* + RemoteTracking) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcrefs.DeleteBranch(rig.ctx, tgt, porcrefs.DeleteBranchOptions{
		BranchRef: reference.MustNewName("refs/heads/typed-del"),
	}); err != nil {
		t.Fatalf("DeleteBranch(BranchRef local): %v", err)
	}
	remTypedDel, err := porcrefs.DeleteBranch(rig.ctx, tgt, porcrefs.DeleteBranchOptions{
		BranchRef: reference.MustNewName("refs/remotes/origin/typed-rem"),
	})
	if err != nil || !remTypedDel.RemoteTracking || remTypedDel.Name != "origin/typed-rem" {
		t.Fatalf("DeleteBranch(BranchRef remote) = (%+v, %v)", remTypedDel, err)
	}

	// DeleteMergedBranches with UpstreamRefs, UpstreamMatchers, BranchMatchers, and nil-matcher validation.
	rig.setRef(t, "refs/heads/match-keep", cMerged.ID())
	rig.setRef(t, "refs/heads/match-drop", cMerged.ID())
	rig.cfg.branches["match-keep"] = memBranchEntry{remote: "origin", merges: []string{"refs/heads/main"}}
	rig.cfg.branches["match-drop"] = memBranchEntry{remote: "origin", merges: []string{"refs/heads/main"}}
	if _, err := porcrefs.DeleteMergedBranches(rig.ctx, tgt, porcrefs.DeleteMergedBranchesOptions{
		UpstreamMatchers: []pattern.Matcher{pattern.Func(nil)},
	}); !errors.Is(err, porcrefs.ErrInvalidOptions) {
		t.Fatalf("DeleteMergedBranches(nil UpstreamMatcher) = %v, want ErrInvalidOptions", err)
	}
	dmTyped, err := porcrefs.DeleteMergedBranches(rig.ctx, tgt, porcrefs.DeleteMergedBranchesOptions{
		UpstreamRefs: []reference.Name{reference.MustNewName("refs/remotes/origin/main")},
		BranchMatchers: []pattern.Matcher{
			pattern.Func(func(s string) bool { return strings.HasSuffix(s, "-drop") }),
		},
	})
	if err != nil || !slices.Equal(dmTyped.Selected, []string{"match-drop"}) {
		t.Fatalf("DeleteMergedBranches(UpstreamRefs + BranchMatchers) = (%+v, %v)", dmTyped, err)
	}
	dmUpMatcher, err := porcrefs.DeleteMergedBranches(rig.ctx, tgt, porcrefs.DeleteMergedBranchesOptions{
		UpstreamMatchers: []pattern.Matcher{
			pattern.Func(func(s string) bool { return s == "origin/main" }),
		},
		BranchMatchers: []pattern.Matcher{
			pattern.Func(func(s string) bool { return s == "match-keep" }),
		},
	})
	if err != nil || !slices.Equal(dmUpMatcher.Selected, []string{"match-keep"}) {
		t.Fatalf("DeleteMergedBranches(UpstreamMatchers) = (%+v, %v)", dmUpMatcher, err)
	}

	// Static option validation runs BEFORE canceled ctx and BEFORE IdentityResolver.
	canceledCtx, cancel := context.WithCancel(rig.ctx)
	cancel()
	spyCalls := 0
	spyResolver := merge.IdentityResolverFunc(func(_ context.Context, _ merge.IdentityRole) (merge.Actor, error) {
		spyCalls++
		return merge.Actor{Name: "Spy", Email: "spy@example.com"}, nil
	})
	for _, bad := range []porcrefs.DeleteBranchOptions{
		{Name: "-bad", IdentityResolver: spyResolver},
		{Name: "HEAD", IdentityResolver: spyResolver},
		{Name: "-bad", RemoteTracking: true, IdentityResolver: spyResolver},
		{BranchRef: reference.MustNewName("refs/heads/main"), RemoteTracking: true, IdentityResolver: spyResolver},
		{BranchRef: reference.MustNewName("refs/tags/v1"), IdentityResolver: spyResolver},
		{Name: "main", IdentityResolver: merge.IdentityResolverFunc(nil)},
	} {
		if _, err := porcrefs.DeleteBranch(canceledCtx, tgt, bad); !errors.Is(err, porcrefs.ErrInvalidOptions) {
			t.Fatalf("DeleteBranch(canceled, %+v) = %v, want ErrInvalidOptions", bad, err)
		}
	}
	if _, err := porcrefs.DeleteMergedBranches(canceledCtx, tgt, porcrefs.DeleteMergedBranchesOptions{
		UpstreamPatterns: []string{"origin/main"},
		BranchPatterns:   []string{""},
		IdentityResolver: spyResolver,
	}); !errors.Is(err, porcrefs.ErrInvalidOptions) {
		t.Fatalf("DeleteMergedBranches(canceled, empty BranchPattern) = %v, want ErrInvalidOptions", err)
	}
	if spyCalls != 0 {
		t.Fatalf("IdentityResolver called %d times on static invalid options, want 0", spyCalls)
	}
}
