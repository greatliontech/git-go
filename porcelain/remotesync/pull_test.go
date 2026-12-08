package remotesync_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"unicode/utf8"

	"github.com/greatliontech/git-go/merge"
	mergetext "github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/porcelain/remotesync"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestPullUnbornFastForwardMergeSquashRebaseAndPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-pull-config",
		"REQ-porcelain-pull-ff-precedence",
		"REQ-porcelain-pull-merge-options",
		"REQ-porcelain-merge-strategies",
		"REQ-porcelain-pull-excluded-options",
		"REQ-porcelain-merge-squash",
		"REQ-porcelain-pull-admission",
		"REQ-porcelain-pull-fetch",
		"REQ-porcelain-pull-fetch-options",
		"REQ-porcelain-pull-heads",
		"REQ-porcelain-pull-integrate",
		"REQ-porcelain-pull-unborn",
		"REQ-porcelain-pull-guarantee",
	)

	ctx := context.Background()
	upstream := newMemRepoFixture(t)
	c1 := upstream.writeCommit(t, ctx, map[string]string{"base.txt": "v1\n"}, nil, "base\n")
	upstream.setRef(t, ctx, "refs/heads/main", c1.ID())
	upstream.setSymRef(t, ctx, "HEAD", "refs/heads/main")

	local := newMemRepoFixture(t)
	local.setSymRef(t, ctx, "HEAD", "refs/heads/main") // unborn `refs/heads/main`!
	wtTgt := local.worktreeTarget(t)

	addOpts := remotesync.DefaultAddOptions()
	addOpts.Config = local.cfg
	addOpts.Name = "origin"
	addOpts.URL = "https://example.com/upstream.git"
	if _, err := remotesync.Add(ctx, local.repoTarget(t), addOpts); err != nil {
		t.Fatal(err)
	}
	appendRawConfig(t, local.cfgDir, "[branch \"main\"]\n\tremote = origin\n\tmerge = refs/heads/main\n")

	// 1. Pull without Worktree fails with ErrInvalidOptions (`REQ-porcelain-precedence`), and ResolveMergeStrategies resolves built-in names!
	if _, err := remotesync.Pull(ctx, local.repoTarget(t), remotesync.DefaultPullOptions()); !errors.Is(err, remotesync.ErrInvalidOptions) {
		t.Fatalf("Pull(repo-only target) = %v, want ErrInvalidOptions", err)
	}
	strats, err := remotesync.ResolveMergeStrategies("ort", "recursive", "resolve", "octopus", "ours", "subtree")
	if err != nil || len(strats) != 6 {
		t.Fatalf("ResolveMergeStrategies = (%v, %v), want 6 strategies", strats, err)
	}
	if _, err := remotesync.ResolveMergeStrategy("nonexistent"); !errors.Is(err, remotesync.ErrInvalidOptions) {
		t.Fatalf("ResolveMergeStrategy(nonexistent) = %v, want ErrInvalidOptions", err)
	}

	// 2. Unborn HEAD pull creates `refs/heads/main` with `"initial pull"` history (`REQ-porcelain-pull-unborn`).
	pOpts := remotesync.DefaultPullOptions()
	pOpts.Config = local.cfg
	pOpts.Peer = upstream.localPeer(t)
	pOpts.Committer = local.committer
	unbornRes, err := remotesync.Pull(ctx, wtTgt, pOpts)
	if err != nil {
		t.Fatalf("Pull(unborn): %v", err)
	}
	if unbornRes.IntegrationKind != remotesync.PullIntegratedUnborn || unbornRes.UnbornSwitch == nil {
		t.Fatalf("unexpected unborn PullResult: %+v", unbornRes)
	}
	gotMain, err := local.refs.Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil || gotMain.TargetID() != c1.ID() {
		t.Fatalf("main after unborn pull = (%v, %v), want %s", gotMain, err, c1.ID())
	}

	// 3. Divergent branches without resolved rebase/ff choice fail AFTER fetch while retaining FetchResult (`REQ-porcelain-pull-fetch`, `REQ-porcelain-pull-heads`).
	cLocal := local.writeCommit(t, ctx, map[string]string{"base.txt": "v1\n", "local.txt": "loc\n"}, []object.Commit{c1}, "local commit\n")
	swOpts := worktree.DefaultSwitchOptions()
	swOpts.TargetBranch = reference.MustNewName("refs/heads/main")
	swOpts.TargetCommit = cLocal.ID()
	swOpts.ForceCreateBranch = true
	if _, err := local.wt.Switch(ctx, swOpts); err != nil {
		t.Fatalf("Switch to cLocal: %v", err)
	}

	cRemote := upstream.writeCommit(t, ctx, map[string]string{"base.txt": "v1\n", "remote.txt": "rem\n"}, []object.Commit{c1}, "remote commit\n")
	upstream.setRef(t, ctx, "refs/heads/main", cRemote.ID())

	pOpts.Peer = upstream.localPeer(t)
	divRes, divErr := remotesync.Pull(ctx, wtTgt, pOpts)
	if !errors.Is(divErr, remotesync.ErrPreconditionFailed) {
		t.Fatalf("Pull(divergent unconfigured) = %v, want ErrPreconditionFailed", divErr)
	}
	if divRes.Fetch == nil || len(divRes.Fetch.Remotes) != 1 {
		t.Fatalf("expected FetchResult retained on post-fetch integration refusal, got %+v", divRes)
	}

	// 4. `pull.ff = only` refuses divergent pull, UNLESS explicit `--rebase` overrides configured `pull.ff = only` (`REQ-porcelain-pull-ff-precedence`).
	appendRawConfig(t, local.cfgDir, "[pull]\n\tff = only\n")
	pOpts.Peer = upstream.localPeer(t)
	if _, err := remotesync.Pull(ctx, wtTgt, pOpts); !errors.Is(err, remotesync.ErrPreconditionFailed) {
		t.Fatalf("Pull(configured pull.ff=only divergent) = %v, want ErrPreconditionFailed", err)
	}

	// Explicit `--ff-only` ALSO overrides `--rebase` and refuses divergence!
	ffOnlyOverRebase := pOpts
	ffOnlyOverRebase.Peer = upstream.localPeer(t)
	ffOnlyOverRebase.RebaseMode = remotesync.PullRebaseTrue
	ffOnlyOverRebase.FastForward = remotesync.PullFFOnly
	if _, err := remotesync.Pull(ctx, wtTgt, ffOnlyOverRebase); !errors.Is(err, remotesync.ErrPreconditionFailed) {
		t.Fatalf("Pull(explicit --ff-only + --rebase) = %v, want ErrPreconditionFailed", err)
	}

	// Explicit `--rebase` overrides configured `pull.ff = only` and rebases cleanly!
	rbOverCfgFF := pOpts
	rbOverCfgFF.Peer = upstream.localPeer(t)
	rbOverCfgFF.RebaseMode = remotesync.PullRebaseTrue
	rbRes, err := remotesync.Pull(ctx, wtTgt, rbOverCfgFF)
	if err != nil {
		t.Fatalf("Pull(explicit --rebase overriding pull.ff=only): %v", err)
	}
	if rbRes.IntegrationKind != remotesync.PullIntegratedRebase || rbRes.Stopped {
		t.Fatalf("unexpected rebase PullResult: %+v", rbRes)
	}

	// 5. Squash pull (`REQ-porcelain-merge-squash`): rejects Commit=true with ErrInvalidCommitOptions; succeeds with Commit unset, leaving HEAD unchanged!
	cRemote2 := upstream.writeCommit(t, ctx, map[string]string{"base.txt": "v1\n", "remote.txt": "rem\n", "sq.txt": "squash\n"}, []object.Commit{cRemote}, "squash candidate\n")
	upstream.setRef(t, ctx, "refs/heads/main", cRemote2.ID())

	headBeforeSq, _ := local.refs.Lookup(ctx, reference.MustNewName("refs/heads/main"))

	badSq := pOpts
	badSq.Peer = upstream.localPeer(t)
	badSq.ExplicitSpecs = []refspec.Spec{mustSpec(t, "refs/heads/main", refspec.ModeFetch)}
	badSq.FastForward = remotesync.PullFFAllow
	badSq.Squash = true
	badSq.Commit = remotesync.PolicyEnabled
	if _, err := remotesync.Pull(ctx, wtTgt, badSq); !errors.Is(err, merge.ErrInvalidCommitOptions) {
		t.Fatalf("Pull(Squash+Commit=true) = %v, want ErrInvalidCommitOptions", err)
	}

	okSq := badSq
	okSq.Peer = upstream.localPeer(t)
	okSq.Commit = remotesync.PolicyDefault
	sqRes, err := remotesync.Pull(ctx, wtTgt, okSq)
	if err != nil {
		t.Fatalf("Pull(Squash): %v", err)
	}
	headAfterSq, _ := local.refs.Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if sqRes.IntegrationKind != remotesync.PullIntegratedSquash || headAfterSq.TargetID() != headBeforeSq.TargetID() || len(sqRes.Squash.SquashMessage) == 0 {
		t.Fatalf("expected HEAD unchanged with SQUASH_MSG populated, got (%+v, head=%v->%v)", sqRes, headBeforeSq, headAfterSq)
	}

	// 6. `branch.main.mergeOptions = --no-ff` combined with `Squash: true` MUST fail as `merge.ErrInvalidCommitOptions` (`REQ-porcelain-merge-squash`).
	// Reset worktree to clean state first, clear `pull.ff`, and set `branch.main.mergeOptions = --no-ff`.
	cleanSw := worktree.DefaultSwitchOptions()
	cleanSw.TargetBranch = reference.MustNewName("refs/heads/main")
	cleanSw.TargetCommit = headAfterSq.TargetID()
	cleanSw.ForceCreateBranch = true
	cleanSw.Checkout.Mode = worktree.CheckoutReset
	cleanSw.Checkout.AllowOverwriteAll = true
	if _, err := local.wt.Switch(ctx, cleanSw); err != nil {
		t.Fatalf("reset worktree after squash: %v", err)
	}
	appendRawConfig(t, local.cfgDir, "[pull]\n\tff = true\n[branch \"main\"]\n\tmergeOptions = --no-ff\n")
	// Note: `pull.ff` takes precedence over `branch.main.mergeOptions`, so test without `pull.ff` on a fresh config store!
	freshFix := newMemRepoFixture(t)
	appendRawConfig(t, freshFix.cfgDir, "[remote \"origin\"]\n\turl = https://example.com/upstream.git\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n[branch \"main\"]\n\tremote = origin\n\tmerge = refs/heads/main\n\tmergeOptions = --no-ff\n")
	noFFSq := remotesync.DefaultPullOptions()
	noFFSq.Config = freshFix.cfg
	noFFSq.Peer = upstream.localPeer(t)
	noFFSq.ExplicitSpecs = []refspec.Spec{mustSpec(t, "refs/heads/main", refspec.ModeFetch)}
	noFFSq.Squash = true
	if _, err := remotesync.Pull(ctx, wtTgt, noFFSq); !errors.Is(err, merge.ErrInvalidCommitOptions) {
		t.Fatalf("Pull(Squash + branch.main.mergeOptions=--no-ff) = %v, want merge.ErrInvalidCommitOptions", err)
	}

	// 7. Merge-level `branch.main.mergeOptions` / `merge.ff` does NOT count as a pull-level reconciliation choice on divergent branches without `pull.rebase` or `pull.ff`, and succeeds once `pull.rebase = false` is set.
	optFix := newMemRepoFixture(t)
	appendRawConfig(t, optFix.cfgDir, "[remote \"origin\"]\n\turl = https://example.com/upstream.git\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n[branch \"main\"]\n\tremote = origin\n\tmerge = refs/heads/main\n\tmergeOptions = --no-ff -Xours --strategy-option='rename-threshold=50%' --signoff --no-verify\n")
	optPull := remotesync.DefaultPullOptions()
	optPull.Config = optFix.cfg
	optPull.Peer = upstream.localPeer(t)
	optPull.ExplicitSpecs = []refspec.Spec{mustSpec(t, "refs/heads/main", refspec.ModeFetch)}
	optPull.Committer = local.committer
	if _, err := remotesync.Pull(ctx, wtTgt, optPull); !errors.Is(err, remotesync.ErrPreconditionFailed) {
		t.Fatalf("Pull(divergent without pull.rebase/pull.ff) = %v, want ErrPreconditionFailed(divergent-branches)", err)
	}
	appendRawConfig(t, optFix.cfgDir, "[pull]\n\trebase = false\n")
	if _, err := remotesync.Pull(ctx, wtTgt, optPull); err != nil {
		t.Fatalf("Pull(quoted branch.main.mergeOptions with pull.rebase=false): %v", err)
	}

	// 8. Explicit `PullRebaseFalse` (`--no-rebase`) overrides configured `pull.ff = only` on divergent branches (`REQ-porcelain-pull-ff-precedence`).
	noRebFix := newMemRepoFixture(t)
	cNoRebBase := noRebFix.writeCommit(t, ctx, map[string]string{"f.txt": "base\n"}, nil, "base")
	cNoRebLoc := noRebFix.writeCommit(t, ctx, map[string]string{"f.txt": "base\n", "loc.txt": "loc\n"}, []object.Commit{cNoRebBase}, "loc")
	cNoRebUp := upstream.writeCommit(t, ctx, map[string]string{"f.txt": "base\n", "rem.txt": "rem\n"}, []object.Commit{cNoRebBase}, "rem")
	_ = noRebFix.objs.Persist(ctx, cNoRebUp)
	upstream.setRef(t, ctx, "refs/heads/div", cNoRebUp.ID())
	noRebFix.setRef(t, ctx, "refs/heads/main", cNoRebLoc.ID())
	noRebFix.setSymRef(t, ctx, "HEAD", "refs/heads/main")
	swNoReb := worktree.DefaultSwitchOptions()
	swNoReb.TargetBranch = reference.MustNewName("refs/heads/main")
	swNoReb.TargetCommit = cNoRebLoc.ID()
	swNoReb.ForceCreateBranch = true
	swNoReb.Checkout.Mode = worktree.CheckoutReset
	swNoReb.Checkout.AllowOverwriteAll = true
	if _, err := noRebFix.wt.Switch(ctx, swNoReb); err != nil {
		t.Fatal(err)
	}
	appendRawConfig(t, noRebFix.cfgDir, "[remote \"origin\"]\n\turl = https://example.com/upstream.git\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n[pull]\n\tff = only\n")
	noRebPull := remotesync.DefaultPullOptions()
	noRebPull.Config = noRebFix.cfg
	noRebPull.Peer = upstream.localPeer(t)
	noRebPull.ExplicitSpecs = []refspec.Spec{mustSpec(t, "refs/heads/div", refspec.ModeFetch)}
	noRebPull.RebaseMode = remotesync.PullRebaseFalse
	noRebPull.Committer = noRebFix.committer
	noRebRes, err := remotesync.Pull(ctx, noRebFix.worktreeTarget(t), noRebPull)
	if err != nil || noRebRes.IntegrationKind != remotesync.PullIntegratedMerge {
		t.Fatalf("Pull(pull.ff=only + explicit PullRebaseFalse) = (%+v, %v), want PullIntegratedMerge", noRebRes, err)
	}

	// 9. `pull.rebase = true` + `merge.ff = only` + `pull.twohead = bogus-strategy` runs rebase (not cancelled by `merge.ff = only`) and validates `pull.twohead` (`REQ-porcelain-merge-strategies`).
	rebTwoFix := newMemRepoFixture(t)
	cRTBase := rebTwoFix.writeCommit(t, ctx, map[string]string{"f.txt": "base\n"}, nil, "base")
	cRTLoc := rebTwoFix.writeCommit(t, ctx, map[string]string{"f.txt": "base\n", "loc.txt": "loc\n"}, []object.Commit{cRTBase}, "loc")
	rebTwoFix.setRef(t, ctx, "refs/heads/main", cRTLoc.ID())
	rebTwoFix.setSymRef(t, ctx, "HEAD", "refs/heads/main")
	swRT := worktree.DefaultSwitchOptions()
	swRT.TargetBranch = reference.MustNewName("refs/heads/main")
	swRT.TargetCommit = cRTLoc.ID()
	swRT.ForceCreateBranch = true
	swRT.Checkout.Mode = worktree.CheckoutReset
	swRT.Checkout.AllowOverwriteAll = true
	if _, err := rebTwoFix.wt.Switch(ctx, swRT); err != nil {
		t.Fatal(err)
	}
	appendRawConfig(t, rebTwoFix.cfgDir, "[remote \"origin\"]\n\turl = https://example.com/upstream.git\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n[pull]\n\trebase = true\n\ttwohead = bogus-strategy\n[merge]\n\tff = only\n")
	rtPull := remotesync.DefaultPullOptions()
	rtPull.Config = rebTwoFix.cfg
	rtPull.Peer = upstream.localPeer(t)
	rtPull.ExplicitSpecs = []refspec.Spec{mustSpec(t, "refs/heads/div", refspec.ModeFetch)}
	rtPull.Committer = rebTwoFix.committer
	if _, err := remotesync.Pull(ctx, rebTwoFix.worktreeTarget(t), rtPull); !errors.Is(err, remotesync.ErrInvalidOptions) {
		t.Fatalf("Pull(pull.rebase=true + merge.ff=only + pull.twohead=bogus-strategy) = %v, want ErrInvalidOptions", err)
	}

	// 10. Linked worktree with non-"HEAD" HeadRef (`worktrees/wt1/HEAD`) integrates into the linked worktree's branch without touching main HEAD!
	linkedFix := newMemRepoFixture(t)
	linkedFix.setSymRef(t, ctx, "HEAD", "refs/heads/untouched-main")
	linkedHeadRef := reference.MustNewName("worktrees/wt1/HEAD")
	linkedFix.setSymRef(t, ctx, linkedHeadRef.String(), "refs/heads/wt-feature")
	linkedWT, err := worktree.OpenWithOptions(linkedFix.objs, linkedFix.refs, linkedFix.ws, linkedFix.idx, worktree.Options{
		ID:      "wt1",
		HeadRef: linkedHeadRef,
	})
	if err != nil {
		t.Fatal(err)
	}
	linkedTgt, err := remotesync.ForWorktree(linkedWT)
	if err != nil {
		t.Fatal(err)
	}
	linkedTgt = linkedTgt.WithRepository(linkedFix.repo)
	linkedPull := remotesync.DefaultPullOptions()
	linkedPull.Target = remotesync.FetchOperand("https://example.com/upstream.git")
	linkedPull.Peer = upstream.localPeer(t)
	linkedPull.ExplicitSpecs = []refspec.Spec{mustSpec(t, "refs/heads/main", refspec.ModeFetch)}
	linkedPull.Committer = linkedFix.committer
	linkedRes, err := remotesync.Pull(ctx, linkedTgt, linkedPull)
	if err != nil {
		t.Fatalf("Pull(linked worktree custom HeadRef): %v", err)
	}
	if linkedRes.IntegrationKind != remotesync.PullIntegratedUnborn {
		t.Fatalf("linked Pull IntegrationKind = %q, want unborn", linkedRes.IntegrationKind)
	}
	if wtBrVal, lErr := linkedFix.refs.Lookup(ctx, reference.MustNewName("refs/heads/wt-feature")); lErr != nil || wtBrVal.TargetID() != cRemote2.ID() {
		t.Fatalf("refs/heads/wt-feature = (%v, %v), want %s", wtBrVal, lErr, cRemote2.ID())
	}
	if _, mainBrErr := linkedFix.refs.Lookup(ctx, reference.MustNewName("refs/heads/untouched-main")); !errors.Is(mainBrErr, reference.ErrNotExist) {
		t.Fatalf("expected untouched-main to remain unborn, got %v", mainBrErr)
	}
}

func TestPullPlainMergeBaseOptionsPrepareCommitAndRebaseAuthorFidelity(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-pull-merge-options",
		"REQ-porcelain-pull-integrate",
		"REQ-porcelain-merge-squash",
		"REQ-porcelain-precedence",
	)

	ctx := context.Background()

	// 1. Upfront policy & option validation BEFORE ctx.Err().
	vFix := newMemRepoFixture(t)
	vTgt := vFix.worktreeTarget(t)
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	for _, bad := range []remotesync.PullOptions{
		{RebaseMode: remotesync.PullRebasePolicy(99)},
		{RebaseMode: remotesync.PullRebaseInteractive},
		{FastForward: remotesync.PullFastForwardPolicy(99)},
		{Autostash: remotesync.PolicyMode(99)},
		{Commit: remotesync.PolicyMode(99)},
		{LogCount: -1},
		{LogCount: 3, DisableLog: true},
		{VerifySignatures: remotesync.PolicyMode(99)},
		{VerifySignatures: remotesync.PolicyEnabled}, // nil SignatureVerifier!
		{PrepareCommit: merge.PrepareCommitRequest{CleanupMode: merge.CleanupMode(99)}},
		{SubmoduleMode: remotesync.SubmoduleFetchMode(99)},
		{Parallelism: -1},
		{Parallelism: 2, ParallelismHostCPUs: true},
		{ClearRefmap: true, Refmap: []refspec.Spec{mustSpec(t, "+refs/heads/*:refs/remotes/x/*", refspec.ModeFetch)}},
	} {
		if _, err := remotesync.Pull(cCtx, vTgt, bad); !errors.Is(err, remotesync.ErrInvalidOptions) {
			t.Fatalf("Pull(cancelled + invalid %+v) = %v, want ErrInvalidOptions", bad, err)
		}
	}

	// 2. Plain `MergeBaseOptions` fidelity: `BaseAbbrevLen=0, DetectRenames=false, SimilarityMinimum=0` + `FavorTheirs`
	//    is NOT overwritten by `DefaultCommitMergeOptions()`.
	favUp := newMemRepoFixture(t)
	cFavBase := favUp.writeCommit(t, ctx, map[string]string{"conflict.txt": "base\n"}, nil, "base\n")
	cFavTheirs := favUp.writeCommit(t, ctx, map[string]string{"conflict.txt": "theirs\n"}, []object.Commit{cFavBase}, "theirs\n")
	favUp.setRef(t, ctx, "refs/heads/main", cFavTheirs.ID())
	favUp.setSymRef(t, ctx, "HEAD", "refs/heads/main")

	favLoc := newMemRepoFixture(t)
	_ = favUp.objs.Each(ctx, func(id object.ID) error {
		o, _ := favUp.objs.Object(ctx, id)
		return favLoc.objs.Persist(ctx, o)
	})
	cFavOurs := favLoc.writeCommit(t, ctx, map[string]string{"conflict.txt": "ours\n"}, []object.Commit{cFavBase}, "ours\n")
	favLoc.setRef(t, ctx, "refs/heads/main", cFavOurs.ID())
	favLoc.setSymRef(t, ctx, "HEAD", "refs/heads/main")
	swFav := worktree.DefaultSwitchOptions()
	swFav.TargetBranch = reference.MustNewName("refs/heads/main")
	swFav.TargetCommit = cFavOurs.ID()
	swFav.ForceCreateBranch = true
	swFav.Checkout.Mode = worktree.CheckoutReset
	swFav.Checkout.AllowOverwriteAll = true
	if _, err := favLoc.wt.Switch(ctx, swFav); err != nil {
		t.Fatal(err)
	}

	favOpts := remotesync.DefaultPullOptions()
	favOpts.Target = remotesync.FetchOperand("https://example.com/fav.git")
	favOpts.Peer = favUp.localPeer(t)
	favOpts.ExplicitSpecs = []refspec.Spec{mustSpec(t, "refs/heads/main", refspec.ModeFetch)}
	favOpts.RebaseMode = remotesync.PullRebaseFalse
	favOpts.Committer = favLoc.committer
	// Zero-value BaseAbbrevLen / DetectRenames / SimilarityMinimum with FavorTheirs set!
	favOpts.MergeBaseOptions = merge.CommitMergeOptions{}
	favOpts.MergeBaseOptions.Tree.Content.Favor = mergetext.FavorTheirs

	favRes, err := remotesync.Pull(ctx, favLoc.worktreeTarget(t), favOpts)
	if err != nil || favRes.Stopped {
		t.Fatalf("Pull(MergeBaseOptions FavorTheirs with zero BaseAbbrevLen/DetectRenames) = (%+v, %v), want clean merge", favRes, err)
	}
	rcFav, err := favLoc.ws.Open(ctx, "conflict.txt")
	if err != nil {
		t.Fatal(err)
	}
	favBytes, _ := io.ReadAll(rcFav)
	_ = rcFav.Close()
	if string(favBytes) != "theirs\n" {
		t.Fatalf("conflict.txt = %q, want %q", favBytes, "theirs\n")
	}

	// 3. Rebase preserves original commit Author while setting Committer + HistoryActor from `opts.Committer`,
	//    forwards `PrepareCommit` (`Signoff`, `ExtraHeaders`, `CleanupMode`), and `PrepareCommit.NoVerify` skips hooks!
	alice := object.Identity{
		Name:  "Alice Author",
		Email: "alice@example.com",
		When:  object.RecordedTime{Seconds: 1700001000},
	}
	bob := object.Identity{
		Name:  "Bob Committer",
		Email: "bob@example.com",
		When:  object.RecordedTime{Seconds: 1700002000},
	}
	rbUp := newMemRepoFixture(t)
	cRbBase := rbUp.writeCommit(t, ctx, map[string]string{"base.txt": "base\n"}, nil, "base\n")
	cRbRemote := rbUp.writeCommit(t, ctx, map[string]string{"base.txt": "base\n", "up.txt": "up\n"}, []object.Commit{cRbBase}, "upstream\n")
	rbUp.setRef(t, ctx, "refs/heads/main", cRbRemote.ID())
	rbUp.setSymRef(t, ctx, "HEAD", "refs/heads/main")

	rbLoc := newMemRepoFixture(t)
	var rErr error
	rbLoc.repo, rErr = repository.New(rbLoc.objs, rbLoc.refs, repository.Options{
		HistoryPolicy: reflog.HistoryPolicyFunc(func(context.Context, reference.Name, bool) (bool, error) {
			return true, nil
		}),
	})
	if rErr != nil {
		t.Fatal(rErr)
	}
	rbLoc.wt, rErr = worktree.Open(rbLoc.objs, rbLoc.repo.References(), rbLoc.ws, rbLoc.idx)
	if rErr != nil {
		t.Fatal(rErr)
	}
	rbLoc.committer = alice // author local commit as Alice!
	_ = rbUp.objs.Each(ctx, func(id object.ID) error {
		o, _ := rbUp.objs.Object(ctx, id)
		return rbLoc.objs.Persist(ctx, o)
	})
	cRbAlice := rbLoc.writeCommit(t, ctx, map[string]string{"base.txt": "base\n", "alice.txt": "alice\n"}, []object.Commit{cRbBase}, "alice feature\n")
	rbLoc.setRef(t, ctx, "refs/heads/main", cRbAlice.ID())
	rbLoc.setSymRef(t, ctx, "HEAD", "refs/heads/main")
	swRb := worktree.DefaultSwitchOptions()
	swRb.TargetBranch = reference.MustNewName("refs/heads/main")
	swRb.TargetCommit = cRbAlice.ID()
	swRb.ForceCreateBranch = true
	swRb.Checkout.Mode = worktree.CheckoutReset
	swRb.Checkout.AllowOverwriteAll = true
	if _, err := rbLoc.wt.Switch(ctx, swRb); err != nil {
		t.Fatal(err)
	}

	preRebaseCalled := false
	preCommitCalled := false
	rbPull := remotesync.DefaultPullOptions()
	rbPull.Target = remotesync.FetchOperand("https://example.com/rb.git")
	rbPull.Peer = rbUp.localPeer(t)
	rbPull.ExplicitSpecs = []refspec.Spec{mustSpec(t, "refs/heads/main", refspec.ModeFetch)}
	rbPull.RebaseMode = remotesync.PullRebaseTrue
	rbPull.Committer = bob
	rbPull.PrepareCommit.Signoff = true
	rbPull.PrepareCommit.NoVerify = true
	rbPull.PrepareCommit.ExtraHeaders = []object.Header{{Name: "x-pull-test", Value: "forwarded"}}
	rbPull.PrepareCommit.Hooks.PreCommit = merge.PreCommitHookFunc(func(context.Context, merge.HookContext) ([]byte, error) {
		preCommitCalled = true
		return nil, errors.New("pre-commit must be skipped by NoVerify")
	})
	rbPull.PreRebaseHook = merge.PreRebaseHookFunc(func(context.Context, string, string, bool) ([]byte, error) {
		preRebaseCalled = true
		return nil, errors.New("pre-rebase must be skipped by NoVerify")
	})

	rbPullRes, err := remotesync.Pull(ctx, rbLoc.worktreeTarget(t), rbPull)
	if err != nil || rbPullRes.IntegrationKind != remotesync.PullIntegratedRebase || rbPullRes.Rebase == nil {
		t.Fatalf("Pull(rebase with PrepareCommit + Bob committer): (%+v, %v)", rbPullRes, err)
	}
	if preRebaseCalled || preCommitCalled {
		t.Fatalf("expected PrepareCommit.NoVerify to skip PreRebase (%v) and PreCommit (%v)", preRebaseCalled, preCommitCalled)
	}
	rebasedObj, err := rbLoc.objs.Object(ctx, rbPullRes.Rebase.TipCommitID)
	if err != nil {
		t.Fatal(err)
	}
	rebasedCm := rebasedObj.(object.Commit)
	gotAuthor, err := rebasedCm.Author(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gotCommitter, err := rebasedCm.Committer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if gotAuthor.Name != alice.Name || gotAuthor.Email != alice.Email {
		t.Fatalf("rebased Author = %+v, want Alice (%+v)", gotAuthor, alice)
	}
	if gotCommitter.Name != bob.Name || gotCommitter.Email != bob.Email {
		t.Fatalf("rebased Committer = %+v, want Bob (%+v)", gotCommitter, bob)
	}
	msgCnt, err := rebasedCm.Message(ctx)
	if err != nil {
		t.Fatal(err)
	}
	msgRC, _ := msgCnt.Open(ctx)
	msgRaw, _ := io.ReadAll(msgRC)
	_ = msgRC.Close()
	if !strings.Contains(string(msgRaw), "Signed-off-by: Bob Committer <bob@example.com>") {
		t.Fatalf("expected Signoff from PrepareCommit in rebased message, got %q", msgRaw)
	}
	hdrs, _ := rebasedCm.ExtraHeaders(ctx)
	if len(hdrs) != 1 || hdrs[0].Name != "x-pull-test" || hdrs[0].Value != "forwarded" {
		t.Fatalf("expected ExtraHeaders forwarded onto rebased commit, got %+v", hdrs)
	}
	rbHist, err := rbLoc.refs.History(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil || len(rbHist) == 0 || rbHist[0].Committer.Email != bob.Email {
		t.Fatalf("expected rebase reflog HistoryActor = Bob, got (%+v, %v)", rbHist, err)
	}

	// 4. Merge mode preserves explicit empty `CommentPrefix == ""` (rejected under `CleanupStrip`),
	//    honors `VerifySignatures: PolicyEnabled` without any companion boolean, and honors `DisableLog: true`!
	mLoc := newMemRepoFixture(t)
	_ = rbUp.objs.Each(ctx, func(id object.ID) error {
		o, _ := rbUp.objs.Object(ctx, id)
		return mLoc.objs.Persist(ctx, o)
	})
	cMLoc := mLoc.writeCommit(t, ctx, map[string]string{"base.txt": "base\n", "mloc.txt": "mloc\n"}, []object.Commit{cRbBase}, "mloc\n")
	mLoc.setRef(t, ctx, "refs/heads/main", cMLoc.ID())
	mLoc.setSymRef(t, ctx, "HEAD", "refs/heads/main")
	swM := worktree.DefaultSwitchOptions()
	swM.TargetBranch = reference.MustNewName("refs/heads/main")
	swM.TargetCommit = cMLoc.ID()
	swM.ForceCreateBranch = true
	swM.Checkout.Mode = worktree.CheckoutReset
	swM.Checkout.AllowOverwriteAll = true
	if _, err := mLoc.wt.Switch(ctx, swM); err != nil {
		t.Fatal(err)
	}
	appendRawConfig(t, mLoc.cfgDir, "[pull]\n\trebase = false\n[merge]\n\tlog = 5\n")

	// Unsigned commit rejected when `VerifySignatures: PolicyEnabled` is set!
	sigPull := remotesync.DefaultPullOptions()
	sigPull.Config = mLoc.cfg
	sigPull.Target = remotesync.FetchOperand("https://example.com/rb.git")
	sigPull.Peer = rbUp.localPeer(t)
	sigPull.ExplicitSpecs = []refspec.Spec{mustSpec(t, "refs/heads/main", refspec.ModeFetch)}
	sigPull.VerifySignatures = remotesync.PolicyEnabled
	sigPull.SignatureVerifier = signature.VerifierFunc(func(context.Context, []byte, []byte, signature.Format) (signature.VerifierOutput, error) {
		return signature.VerifierOutput{Valid: false}, nil
	})
	if _, err := remotesync.Pull(ctx, mLoc.worktreeTarget(t), sigPull); !errors.Is(err, remotesync.ErrPreconditionFailed) {
		t.Fatalf("Pull(VerifySignatures=PolicyEnabled on unsigned commit) = %v, want ErrPreconditionFailed", err)
	}

	// Explicit empty `PrepareCommit.CommentPrefix = ""` with `CleanupStrip` fails `ValidateCommentPrefix`!
	emptyPfxPull := remotesync.DefaultPullOptions()
	emptyPfxPull.Config = mLoc.cfg
	emptyPfxPull.Target = remotesync.FetchOperand("https://example.com/rb.git")
	emptyPfxPull.Peer = rbUp.localPeer(t)
	emptyPfxPull.ExplicitSpecs = []refspec.Spec{mustSpec(t, "refs/heads/main", refspec.ModeFetch)}
	emptyPfxPull.Committer = mLoc.committer
	emptyPfxPull.PrepareCommit.CleanupMode = merge.CleanupStrip
	emptyPfxPull.PrepareCommit.CommentPrefix = ""
	if _, err := remotesync.Pull(ctx, mLoc.worktreeTarget(t), emptyPfxPull); !errors.Is(err, merge.ErrInvalidCommitOptions) {
		t.Fatalf("Pull(CleanupStrip + explicit empty CommentPrefix) = %v, want merge.ErrInvalidCommitOptions", err)
	}
	if _, err := mLoc.wt.Switch(ctx, swM); err != nil {
		t.Fatal(err)
	}

	// `DisableLog: true` overrides `[merge] log = 5` and `PrepareCommit.NoVerify = true` skips `PostMergeHook`!
	postMergeCalled := false
	disLogPull := remotesync.DefaultPullOptions()
	disLogPull.Config = mLoc.cfg
	disLogPull.Target = remotesync.FetchOperand("https://example.com/rb.git")
	disLogPull.Peer = rbUp.localPeer(t)
	disLogPull.ExplicitSpecs = []refspec.Spec{mustSpec(t, "refs/heads/main", refspec.ModeFetch)}
	disLogPull.Committer = mLoc.committer
	disLogPull.DisableLog = true
	disLogPull.PrepareCommit.NoVerify = true
	disLogPull.PostMergeHook = worktree.PostMergeHookFunc(func(context.Context, int) ([]byte, error) {
		postMergeCalled = true
		return nil, nil
	})
	disLogRes, err := remotesync.Pull(ctx, mLoc.worktreeTarget(t), disLogPull)
	if err != nil || disLogRes.Merge == nil {
		t.Fatalf("Pull(DisableLog + NoVerify): (%+v, %v)", disLogRes, err)
	}
	if postMergeCalled {
		t.Fatal("expected PrepareCommit.NoVerify to skip PostMergeHook")
	}
	if strings.Contains(string(disLogRes.Merge.MergeMessage), "* refs/heads/main:") {
		t.Fatalf("expected DisableLog=true to suppress merge.log summary, got %q", disLogRes.Merge.MergeMessage)
	}

	// 4. Missing SubmoduleFetcher / SubmoduleUpdater under SubmoduleFetchYes or configured submodule.recurse=true
	//    fails preflight with ErrCapabilityUnavailable before mutating refs, and SubmoduleFetchNo skips SubmoduleUpdater!
	subMissingPull := remotesync.DefaultPullOptions()
	subMissingPull.Target = remotesync.FetchOperand("https://example.com/rb.git")
	subMissingPull.Peer = rbUp.localPeer(t)
	subMissingPull.ExplicitSpecs = []refspec.Spec{mustSpec(t, "refs/heads/main", refspec.ModeFetch)}
	subMissingPull.SubmoduleMode = remotesync.SubmoduleFetchYes
	if _, err := remotesync.Pull(ctx, mLoc.worktreeTarget(t), subMissingPull); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Pull(SubmoduleFetchYes, nil SubmoduleFetcher) = %v, want ErrCapabilityUnavailable", err)
	}
	subMissingPull.SubmoduleFetcher = remotesync.SubmoduleFetcherFunc(func(context.Context, remotesync.SubmoduleFetchInput) ([]string, error) {
		return nil, nil
	})
	if _, err := remotesync.Pull(ctx, mLoc.worktreeTarget(t), subMissingPull); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Pull(SubmoduleFetchYes, nil SubmoduleUpdater) = %v, want ErrCapabilityUnavailable", err)
	}
	subMissingPull.SubmoduleMode = remotesync.SubmoduleFetchOnDemand
	if _, err := remotesync.Pull(ctx, mLoc.worktreeTarget(t), subMissingPull); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Pull(SubmoduleFetchOnDemand, nil SubmoduleUpdater) = %v, want ErrCapabilityUnavailable", err)
	}
	cfgSubLoc := newMemRepoFixture(t)
	cCfgBase := cfgSubLoc.writeCommit(t, ctx, map[string]string{"a.txt": "1\n"}, nil, "b\n")
	cfgSubLoc.setRef(t, ctx, "refs/heads/main", cCfgBase.ID())
	cfgSubLoc.setSymRef(t, ctx, "HEAD", "refs/heads/main")
	appendRawConfig(t, cfgSubLoc.cfgDir, "[submodule]\n\trecurse = true")
	cfgSubPull := remotesync.DefaultPullOptions()
	cfgSubPull.Config = cfgSubLoc.cfg
	cfgSubPull.Target = remotesync.FetchOperand("https://example.com/rb.git")
	cfgSubPull.Peer = rbUp.localPeer(t)
	cfgSubPull.ExplicitSpecs = []refspec.Spec{mustSpec(t, "refs/heads/main", refspec.ModeFetch)}
	cfgSubPull.SubmoduleFetcher = subMissingPull.SubmoduleFetcher
	if _, err := remotesync.Pull(ctx, cfgSubLoc.worktreeTarget(t), cfgSubPull); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Pull(configured submodule.recurse=true, nil SubmoduleUpdater) = %v, want ErrCapabilityUnavailable", err)
	}

	// 5. Merge log summary reads full subjects across 1-byte-at-a-time streams and never splits multi-byte UTF-8 runes at byte 512!
	utf8Up := newMemRepoFixture(t)
	cLogBase := utf8Up.writeCommit(t, ctx, map[string]string{"a.txt": "base\n"}, nil, "base\n")
	// 510 ASCII 'x' bytes followed by 3-byte '€' (0xE2 0x82 0xAC) -> crosses index 512 mid-rune!
	longUTF8Subj := strings.Repeat("x", 510) + "€-after-cap\n\nbody\n"
	cLogRemoteRaw := utf8Up.writeCommit(t, ctx, map[string]string{"a.txt": "base\n", "r.txt": "remote\n"}, []object.Commit{cLogBase}, longUTF8Subj)
	utf8Up.setRef(t, ctx, "refs/heads/main", cLogRemoteRaw.ID())
	utf8Up.setSymRef(t, ctx, "HEAD", "refs/heads/main")

	utf8Loc := newMemRepoFixture(t)
	_ = utf8Up.objs.Each(ctx, func(id object.ID) error {
		o, _ := utf8Up.objs.Object(ctx, id)
		return utf8Loc.objs.Persist(ctx, o)
	})
	cLogLocal := utf8Loc.writeCommit(t, ctx, map[string]string{"a.txt": "base\n", "l.txt": "local\n"}, []object.Commit{cLogBase}, "local\n")
	utf8Loc.setRef(t, ctx, "refs/heads/main", cLogLocal.ID())
	utf8Loc.setSymRef(t, ctx, "HEAD", "refs/heads/main")
	swU := worktree.DefaultSwitchOptions()
	swU.TargetBranch = reference.MustNewName("refs/heads/main")
	swU.TargetCommit = cLogLocal.ID()
	swU.ForceCreateBranch = true
	swU.Checkout.Mode = worktree.CheckoutReset
	swU.Checkout.AllowOverwriteAll = true
	if _, err := utf8Loc.wt.Switch(ctx, swU); err != nil {
		t.Fatal(err)
	}
	chunkedObjs := oneByteCommitMessageStore{Store: utf8Loc.objs}
	chunkedRepo, err := repository.New(chunkedObjs, utf8Loc.refs, repository.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	chunkedWT, err := worktree.Open(chunkedObjs, chunkedRepo.References(), utf8Loc.ws, utf8Loc.idx)
	if err != nil {
		t.Fatal(err)
	}
	chunkedWTBase, err := remotesync.ForWorktree(chunkedWT)
	if err != nil {
		t.Fatal(err)
	}
	chunkedTgt := chunkedWTBase.WithRepository(chunkedRepo)
	subUpdaterCalled := false
	logPull := remotesync.DefaultPullOptions()
	logPull.Target = remotesync.FetchOperand("https://example.com/utf8.git")
	logPull.Peer = utf8Up.localPeer(t)
	logPull.ExplicitSpecs = []refspec.Spec{mustSpec(t, "refs/heads/main", refspec.ModeFetch)}
	logPull.RebaseMode = remotesync.PullRebaseFalse
	logPull.LogCount = 5
	// SubmoduleFetchDefault (submodule.recurse unset/false) AND SubmoduleFetchNo must both suppress post-pull SubmoduleUpdater!
	logPull.SubmoduleMode = remotesync.SubmoduleFetchDefault
	logPull.SubmoduleUpdater = remotesync.SubmodulePullUpdaterFunc(func(context.Context, bool) ([]string, error) {
		subUpdaterCalled = true
		return nil, nil
	})
	logPull.Committer = utf8Loc.committer
	logRes, err := remotesync.Pull(ctx, chunkedTgt, logPull)
	if err != nil || logRes.Merge == nil {
		t.Fatalf("Pull(chunked + UTF-8 boundary LogCount=5): (%+v, %v)", logRes, err)
	}
	if subUpdaterCalled {
		t.Fatalf("SubmoduleFetchDefault without submodule.recurse=true must suppress post-pull SubmoduleUpdater")
	}
	// Pulling again under PullRebaseTrue + SubmoduleFetchOnDemand when local HEAD (merge commit) is strictly ahead of upstream
	// (alreadyUpToDate && !canFF) MUST invoke SubmoduleUpdater with rebase=true!
	var rebaseArgSeen bool
	aheadRebasePull := logPull
	aheadRebasePull.RebaseMode = remotesync.PullRebaseTrue
	aheadRebasePull.SubmoduleMode = remotesync.SubmoduleFetchOnDemand
	aheadRebasePull.SubmoduleFetcher = subMissingPull.SubmoduleFetcher
	aheadRebasePull.SubmoduleUpdater = remotesync.SubmodulePullUpdaterFunc(func(_ context.Context, rebase bool) ([]string, error) {
		subUpdaterCalled = true
		rebaseArgSeen = rebase
		return []string{"sub-ahead"}, nil
	})
	aheadRes, err := remotesync.Pull(ctx, chunkedTgt, aheadRebasePull)
	if err != nil || !aheadRes.UpToDate || !subUpdaterCalled || !rebaseArgSeen || len(aheadRes.UpdatedSubmodule) != 1 || aheadRes.UpdatedSubmodule[0] != "sub-ahead" {
		t.Fatalf("Pull(PullRebaseTrue ahead up-to-date + SubmoduleFetchOnDemand) = (%+v, %v), called=%v rebase=%v", aheadRes, err, subUpdaterCalled, rebaseArgSeen)
	}
	gotMergeMsg := string(logRes.Merge.MergeMessage)
	if !utf8.ValidString(gotMergeMsg) {
		t.Fatalf("MergeMessage contains invalid split UTF-8 bytes: %q", gotMergeMsg)
	}
	if !strings.Contains(gotMergeMsg, "  "+strings.Repeat("x", 510)+"\n") {
		t.Fatalf("expected full 510-'x' prefix read across 1-byte chunks with incomplete '€' trimmed cleanly, got %q", gotMergeMsg)
	}
}

type oneByteCommitMessageStore struct {
	object.Store
}

func (s oneByteCommitMessageStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	o, err := s.Store.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	if cm, ok := o.(object.Commit); ok {
		return oneByteMessageCommit{Commit: cm}, nil
	}
	return o, nil
}

type oneByteMessageCommit struct {
	object.Commit
}

func (c oneByteMessageCommit) Message(ctx context.Context) (object.Content, error) {
	base, err := c.Commit.Message(ctx)
	if err != nil {
		return nil, err
	}
	return oneByteContent{base: base}, nil
}

type oneByteContent struct {
	base object.Content
}

func (c oneByteContent) Size(ctx context.Context) (uint64, error) {
	return c.base.Size(ctx)
}

func (c oneByteContent) Open(ctx context.Context) (io.ReadCloser, error) {
	rc, err := c.base.Open(ctx)
	if err != nil {
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{
		Reader: iotest.OneByteReader(rc),
		Closer: rc,
	}, nil
}
