package bisect_test

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	pbisect "github.com/greatliontech/git-go/porcelain/bisect"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/git-go/repository"
	revbisect "github.com/greatliontech/git-go/revision/bisect"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestBareSkipRangeInvalidateResetWhenFoundReplayAndRun(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bisect-inputs",
		"REQ-bisect-start",
		"REQ-bisect-bare",
		"REQ-bisect-native-state",
		"REQ-bisect-classify",
		"REQ-bisect-invalidate",
		"REQ-bisect-next",
		"REQ-bisect-reset",
		"REQ-bisect-reset-found",
		"REQ-bisect-replay",
		"REQ-bisect-run",
		"REQ-bisect-guarantee",
		"REQ-bisect-result",
		"REQ-bisect-outcomes",
		"REQ-bisect-precedence",
		"REQ-bisect-live",
		"REQ-bisect-finite",
		"REQ-bisect-cancel",
	)
	ctx := context.Background()

	// 1. Bare repository forces `--no-checkout` (`REQ-bisect-bare`) and refuses `--reset-when-found` (`REQ-bisect-reset-found`).
	bareEnv := newLinearBisectEnv(t, ctx, object.SHA1, 9)
	bareTarget, err := pbisect.ForStores(bareEnv.objs, bareEnv.refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	bareTarget = bareTarget.WithState(bareEnv.state)
	badRwf := pbisect.DefaultStartOptions()
	badRwf.ResetWhenFound = pbisect.ResetWhenFoundOriginal
	if _, err := pbisect.Start(ctx, bareTarget, badRwf); !errors.Is(err, pbisect.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions combining ResetWhenFound with bare/no-checkout, got %v", err)
	}

	sBare := pbisect.DefaultStartOptions()
	sBare.BadID = bareEnv.commits[8].ID()
	sBare.GoodIDs = []object.ID{bareEnv.commits[0].ID()}
	bareStartOut, err := pbisect.Start(ctx, bareTarget, sBare)
	if err != nil || !bareStartOut.NoCheckout || bareStartOut.CheckedOutID != bareEnv.commits[4].ID() {
		t.Fatalf("bare Start = (%+v, %v), want NoCheckout c4", bareStartOut, err)
	}
	// HEAD must still be symbolic refs/heads/main while BISECT_HEAD is at c4!
	headRaw, _ := bareEnv.refs.Lookup(ctx, reference.MustNewName("HEAD"))
	if !headRaw.IsSymbolic() || headRaw.Target().String() != "refs/heads/main" {
		t.Fatalf("bare Start mutated HEAD: %+v", headRaw)
	}

	// Skip range `c3..c5` (`c4` and `c5`) via `Skip` (`REQ-bisect-classify`) and classify non-expected commit `c2` to exercise `REQ-bisect-invalidate`!
	skipOpts := pbisect.DefaultClassifyOptions()
	skipOpts.Revisions = []string{bareEnv.commits[3].ID().String() + ".." + bareEnv.commits[5].ID().String()}
	skipOut, err := pbisect.Skip(ctx, bareTarget, skipOpts)
	if err != nil || len(skipOut.AppliedClassifications) != 2 {
		t.Fatalf("Skip(c3..c5) = (%+v, %v), want 2 skipped commits", skipOut, err)
	}
	// Classify a commit different from BISECT_EXPECTED_REV (`c1` instead of `skipOut.CheckedOutID`) -> invalidates BISECT_ANCESTORS_OK/BISECT_EXPECTED_REV and recomputes cleanly.
	invOpts := pbisect.DefaultClassifyOptions()
	invOpts.Revisions = []string{bareEnv.commits[1].ID().String()}
	invOut, err := pbisect.Good(ctx, bareTarget, invOpts)
	if err != nil || invOut.Choice.Kind != revbisect.ChoiceNext {
		t.Fatalf("Good(c1 != ExpectedRev) = (%+v, %v)", invOut, err)
	}

	// Capture log from bareTarget and replay it into a fresh worktree environment (`REQ-bisect-replay`).
	bareLog, err := pbisect.Log(ctx, bareTarget)
	if err != nil {
		t.Fatal(err)
	}
	if rRes, err := pbisect.Reset(ctx, bareTarget, pbisect.DefaultResetOptions()); err != nil || rRes.Unchanged || !rRes.NoCheckout {
		t.Fatalf("bare Reset = (%+v, %v)", rRes, err)
	}
	// Absent bisect reset returns Unchanged: true (`REQ-bisect-reset`).
	if rRes2, err := pbisect.Reset(ctx, bareTarget, pbisect.DefaultResetOptions()); err != nil || !rRes2.Unchanged {
		t.Fatalf("second Reset = (%+v, %v), want Unchanged=true", rRes2, err)
	}

	// Reject shell-injection or unsupported commands in Replay (`REQ-bisect-replay`).
	if _, err := pbisect.Replay(ctx, bareTarget, []byte("git bisect run 'rm -rf /'\n"), pbisect.DefaultReplayOptions()); !errors.Is(err, pbisect.ErrInvalidOptions) {
		t.Fatalf("expected Replay to reject unsupported 'run' command with ErrInvalidOptions, got %v", err)
	}

	replayRes, err := pbisect.Replay(ctx, bareTarget, bareLog.Raw, pbisect.DefaultReplayOptions())
	if err != nil || replayRes.Final.CheckedOutID != invOut.CheckedOutID {
		t.Fatalf("Replay = (%+v, %v), want CheckedOutID %s", replayRes, err, invOut.CheckedOutID)
	}

	// 2. Worktree `Run` with `VerdictAbort`, `CanceledError`, and `ResetWhenFoundFound` (`REQ-bisect-run`, `REQ-bisect-reset-found`, `REQ-bisect-cancel`).
	wtEnv := newLinearBisectEnv(t, ctx, object.SHA1, 9)
	sWT := pbisect.DefaultStartOptions()
	sWT.BadID = wtEnv.commits[8].ID()
	sWT.GoodIDs = []object.ID{wtEnv.commits[0].ID()}
	if _, err := pbisect.Start(ctx, wtEnv.target, sWT); err != nil {
		t.Fatalf("wt Start: %v", err)
	}

	// First Run returns VerdictAbort on step 2 -> stops cleanly retaining state (`Aborted: true`).
	calls := 0
	abortRes, err := pbisect.Run(ctx, wtEnv.target, revbisect.TestPredicateFunc(func(ctx context.Context, cand object.Commit) (revbisect.TestOutcome, error) {
		calls++
		if calls == 1 {
			return revbisect.TestOutcome{Verdict: revbisect.VerdictGood, Diagnostic: "step-1-ok\n"}, nil
		}
		return revbisect.TestOutcome{Verdict: revbisect.VerdictAbort, Diagnostic: "paused\n"}, nil
	}), pbisect.DefaultRunOptions())
	if err != nil || !abortRes.Aborted || len(abortRes.Steps) != 1 || abortRes.LastDiagnostic != "paused\n" {
		t.Fatalf("Run(abort) = (%+v, %v)", abortRes, err)
	}

	// Canceled Run retains completed steps (`REQ-bisect-cancel`).
	cancelCtx, cancel := context.WithCancel(ctx)
	_, cancErr := pbisect.Run(cancelCtx, wtEnv.target, revbisect.TestPredicateFunc(func(cCtx context.Context, cand object.Commit) (revbisect.TestOutcome, error) {
		cancel()
		return revbisect.TestOutcome{}, cCtx.Err()
	}), pbisect.DefaultRunOptions())
	var ce *pbisect.CanceledError
	if !errors.As(cancErr, &ce) || !ce.CurrentStopID.IsSet() {
		t.Fatalf("expected *CanceledError with CurrentStopID, got %v", cancErr)
	}

	// Resume Run with `ResetWhenFound: ResetWhenFoundFound` where first bad commit is `commits[5]`:
	rOpts := pbisect.DefaultRunOptions()
	rOpts.ResetWhenFound = pbisect.ResetWhenFoundFound
	doneRes, err := pbisect.Run(ctx, wtEnv.target, revbisect.TestPredicateFunc(func(ctx context.Context, cand object.Commit) (revbisect.TestOutcome, error) {
		idx := slices.IndexFunc(wtEnv.commits, func(c object.Commit) bool { return c.ID() == cand.ID() })
		if idx >= 5 {
			return revbisect.TestOutcome{Verdict: revbisect.VerdictBad}, nil
		}
		return revbisect.TestOutcome{Verdict: revbisect.VerdictGood}, nil
	}), rOpts)
	if err != nil || doneRes.Final.Choice.Kind != revbisect.ChoiceFirstBad || doneRes.Final.Choice.Candidate.ID() != wtEnv.commits[5].ID() {
		t.Fatalf("Run(ResetWhenFoundFound) = (%+v, %v)", doneRes, err)
	}
	if doneRes.Final.AutoReset == nil || doneRes.Final.AutoReset.RestoredCommit != wtEnv.commits[5].ID() {
		t.Fatalf("expected AutoReset to found commit c5, got %+v", doneRes.Final.AutoReset)
	}
	// State must be cleared after AutoReset!
	if _, lErr := pbisect.Log(ctx, wtEnv.target); !errors.Is(lErr, pbisect.ErrPrecondition) {
		t.Fatalf("expected bisection state cleared after ResetWhenFoundFound, got %v", lErr)
	}
}

func TestResetSharingAcrossLinkedWorktrees(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-bisect-reset", "REQ-bisect-reset-sharing")
	ctx := context.Background()

	tmp := t.TempDir()
	mainDir := filepath.Join(tmp, "main")
	linkedDir := filepath.Join(tmp, "linked")

	mainRef := reference.MustNewName("refs/heads/main")
	initOpts := gitdir.DefaultInitOptions()
	initOpts.InitialBranch = mainRef
	repo, err := gitdir.Init(ctx, mainDir, initOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gitdir.Close(repo) }()

	c0 := mustPersistCommitAt(t, ctx, repo.Objects(), mustPersistTree(t, ctx, repo.Objects(), map[string]string{"f.txt": "0\n"}), nil, 1_700_000_000, "c0\n")
	c1 := mustPersistCommitAt(t, ctx, repo.Objects(), mustPersistTree(t, ctx, repo.Objects(), map[string]string{"f.txt": "1\n"}), []object.Commit{c0}, 1_700_000_060, "c1\n")
	c2 := mustPersistCommitAt(t, ctx, repo.Objects(), mustPersistTree(t, ctx, repo.Objects(), map[string]string{"f.txt": "2\n"}), []object.Commit{c1}, 1_700_000_120, "c2\n")

	mainWT, err := repo.Worktree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = repo.References().Update(worktree.WithOwnUpdate(ctx, mainWT), reference.Batch{
		Updates: []reference.Update{{Name: mainRef, New: reference.SetDirect(c2.ID())}},
	})
	if err != nil {
		t.Fatal(err)
	}
	c2Tree, _ := c2.Tree(ctx)
	if _, err := mainWT.Checkout(ctx, worktree.CheckoutOptions{Mode: worktree.CheckoutReset, TargetTree: c2Tree}); err != nil {
		t.Fatal(err)
	}

	// Start bisect on mainWT (detaches mainWT's HEAD to c1 while BISECT_START records "main").
	mainTarget, err := pbisect.ForWorktree(mainWT)
	if err != nil {
		t.Fatal(err)
	}
	sOpts := pbisect.DefaultStartOptions()
	sOpts.BadID = c2.ID()
	sOpts.GoodIDs = []object.ID{c0.ID()}
	if _, err := pbisect.Start(ctx, mainTarget, sOpts); err != nil {
		t.Fatalf("Start on mainWT: %v", err)
	}

	// Case A: linked worktree force-checks-out `refs/heads/main`, and `pbisect.Reset` on mainWT reattaches `refs/heads/main` cleanly (`REQ-bisect-reset-sharing`).
	linkedWT, _, err := repo.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:            linkedDir,
		Branch:          mainRef,
		AllowCheckedOut: true,
	})
	if err != nil {
		t.Fatalf("repo.AddWorktree(main): %v", err)
	}
	if _, err := linkedWT.Checkout(ctx, worktree.CheckoutOptions{Mode: worktree.CheckoutReset, TargetTree: c2Tree}); err != nil {
		t.Fatalf("linkedWT.Checkout(c2Tree): %v", err)
	}

	rRes, err := pbisect.Reset(ctx, mainTarget, pbisect.DefaultResetOptions())
	if err != nil {
		t.Fatalf("Reset with shared branch checked out in linked worktree failed: %v", err)
	}
	if rRes.RestoredBranch != mainRef || rRes.RestoredCommit != c2.ID() {
		t.Fatalf("ResetResult = %+v, want main @ %s", rRes, c2.ID())
	}

	// Verify shared-branch authorization did NOT leak past Reset: mutating `refs/heads/main` without authorization still fails with ErrCheckedOutBranch!
	_, leakErr := repo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: mainRef, New: reference.SetDirect(c1.ID())}},
	})
	if leakErr == nil {
		t.Fatalf("expected un-authorized mutation of checked-out branch to be refused after Reset")
	}

	// Case B: Linked-worktree ForWorktree(linkedWT) routes Start, zero-operand Good/Bad, and Replay strictly to linkedWT's per-worktree refs & state!
	if _, err := pbisect.ForRepository(nil); !errors.Is(err, pbisect.ErrInvalidOptions) {
		t.Fatalf("expected ForRepository(nil) to fail with ErrInvalidOptions, got %v", err)
	}
	linkedTarget, err := pbisect.ForWorktree(linkedWT)
	if err != nil {
		t.Fatalf("ForWorktree(linkedWT): %v", err)
	}
	if _, err := pbisect.Start(ctx, linkedTarget, sOpts); err != nil {
		t.Fatalf("linkedTarget Start: %v", err)
	}
	// Main worktree must NOT have refs/bisect/bad!
	if _, mErr := repo.References().Lookup(ctx, reference.MustNewName("refs/bisect/bad")); !errors.Is(mErr, reference.ErrNotExist) {
		t.Fatalf("main repo leaked refs/bisect/bad from linked worktree: %v", mErr)
	}
	// Zero-operand Good on linkedTarget reads linkedWT's HEAD (`c1`) and reaches ChoiceFirstBad (`c2`)!
	goodOut, err := pbisect.Good(ctx, linkedTarget, pbisect.DefaultClassifyOptions())
	if err != nil || goodOut.Choice.Kind != revbisect.ChoiceFirstBad || goodOut.Choice.Candidate.ID() != c2.ID() {
		t.Fatalf("linkedTarget Good = (%+v, %v), want FirstBad %s", goodOut, err, c2.ID())
	}
	linkedLog, err := pbisect.Log(ctx, linkedTarget)
	if err != nil {
		t.Fatalf("linkedTarget Log: %v", err)
	}
	repLinked, err := pbisect.Replay(ctx, linkedTarget, linkedLog.Raw, pbisect.DefaultReplayOptions())
	if err != nil || repLinked.Final.Choice.Kind != revbisect.ChoiceFirstBad || repLinked.Final.Choice.Candidate.ID() != c2.ID() {
		t.Fatalf("linkedTarget Replay = (%+v, %v), want FirstBad %s", repLinked, err, c2.ID())
	}
}

func TestReplaySkipRangeInvalidateRunMissingEndpointsAndBareResetTargets(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	env := newLinearBisectEnv(t, ctx, object.SHA1, 9)
	bareTarget, err := pbisect.ForStores(env.objs, env.refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pbisect.Start(ctx, bareTarget, pbisect.DefaultStartOptions()); !errors.Is(err, pbisect.ErrInvalidOptions) {
		t.Fatalf("Start without WithState err = %v, want ErrInvalidOptions", err)
	}
	bareTarget = bareTarget.WithState(env.state)
	if _, err := pbisect.ForStores(nil, env.refs, object.SHA1); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("ForStores(nil, ...) err = %v, want object.ErrCapabilityUnavailable", err)
	}
	if _, err := pbisect.ForStores(env.objs, nil, object.SHA1); !errors.Is(err, reference.ErrCapabilityUnavailable) {
		t.Fatalf("ForStores(..., nil, ...) err = %v, want reference.ErrCapabilityUnavailable", err)
	}
	if _, err := pbisect.ForStores(env.objs, env.refs, object.Format(99)); !errors.Is(err, pbisect.ErrInvalidOptions) {
		t.Fatalf("ForStores(..., invalid format) err = %v, want ErrInvalidOptions", err)
	}

	// 1. Replay with `git bisect skip A..B` range AND side-branch bad commit invalidating BISECT_ANCESTORS_OK!
	// Create side branch commit `sideBad` rooted at `commits[1]` (so merge-base between `sideBad` and `commits[3]` is `commits[1]`, NOT `commits[3]`!).
	sideTree := mustPersistTree(t, ctx, env.objs, map[string]string{"side.txt": "side\n"})
	sideBad := mustPersistCommitAt(t, ctx, env.objs, sideTree, []object.Commit{env.commits[1]}, 1_700_009_999, "side bad\n")

	replayScript := "git bisect start " + env.commits[8].ID().String() + " " + env.commits[3].ID().String() + "\n" +
		"git bisect skip " + env.commits[4].ID().String() + ".." + env.commits[6].ID().String() + "\n" +
		"git bisect bad " + sideBad.ID().String() + "\n"
	repRes, err := pbisect.Replay(ctx, bareTarget, []byte(replayScript), pbisect.DefaultReplayOptions())
	if err != nil {
		t.Fatalf("Replay(skip range + sideBad): %v", err)
	}
	// Because `sideBad` is not a descendant of `commits[3]`, invalidating `BISECT_ANCESTORS_OK` MUST yield `ChoiceMergeBaseTest` (`commits[1]`)!
	if repRes.Final.Choice.Kind != revbisect.ChoiceMergeBaseTest || repRes.Final.Choice.Candidate.ID() != env.commits[1].ID() {
		t.Fatalf("Replay final choice = %+v, want ChoiceMergeBaseTest @ %s", repRes.Final.Choice, env.commits[1].ID())
	}

	// 2. Bare Reset with invalid TargetCommit (blob or missing) or missing TargetBranch MUST fail!
	blobObj, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("not a commit\n")))
	_ = env.objs.Persist(ctx, blobObj)
	if _, err := pbisect.Reset(ctx, bareTarget, pbisect.ResetOptions{TargetCommit: blobObj.ID()}); err == nil {
		t.Fatalf("expected bare Reset with blob TargetCommit to fail")
	}
	if _, err := pbisect.Reset(ctx, bareTarget, pbisect.ResetOptions{TargetBranch: reference.MustNewName("refs/heads/nonexistent")}); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("bare Reset with missing TargetBranch = %v, want ErrNotExist", err)
	}
	validReset, err := pbisect.Reset(ctx, bareTarget, pbisect.ResetOptions{TargetCommit: env.commits[2].ID()})
	if err != nil || validReset.RestoredCommit != env.commits[2].ID() {
		t.Fatalf("bare Reset with valid TargetCommit = (%+v, %v), want %s", validReset, err, env.commits[2].ID())
	}

	// 3. Run with ResetWhenFound when endpoints are missing MUST fail with ErrPrecondition WITHOUT persisting BISECT_RESET_WHEN_FOUND!
	wtEnv := newLinearBisectEnv(t, ctx, object.SHA1, 5)
	if _, err := pbisect.Start(ctx, wtEnv.target, pbisect.DefaultStartOptions()); err != nil {
		t.Fatalf("Start(waiting): %v", err)
	}
	runOpts := pbisect.DefaultRunOptions()
	runOpts.ResetWhenFound = pbisect.ResetWhenFoundFound
	pred := revbisect.TestPredicateFunc(func(context.Context, object.Commit) (revbisect.TestOutcome, error) {
		return revbisect.TestOutcome{Verdict: revbisect.VerdictGood}, nil
	})
	if _, err := pbisect.Run(ctx, wtEnv.target, pred, runOpts); !errors.Is(err, pbisect.ErrPrecondition) {
		t.Fatalf("Run with missing endpoints = %v, want ErrPrecondition", err)
	}
	// Subsequent manual completion MUST NOT see leaked BISECT_RESET_WHEN_FOUND!
	bOpts := pbisect.DefaultClassifyOptions()
	bOpts.CommitIDs = []object.ID{wtEnv.commits[4].ID()}
	if _, err := pbisect.Bad(ctx, wtEnv.target, bOpts); err != nil {
		t.Fatalf("Bad: %v", err)
	}
	gOpts := pbisect.DefaultClassifyOptions()
	gOpts.CommitIDs = []object.ID{wtEnv.commits[0].ID()}
	g1, err := pbisect.Good(ctx, wtEnv.target, gOpts)
	if err != nil {
		t.Fatalf("Good 1: %v", err)
	}
	var finalOut pbisect.TransitionOutcome
	cur := g1
	for cur.Choice.Kind != revbisect.ChoiceFirstBad {
		cur, err = pbisect.Good(ctx, wtEnv.target, pbisect.DefaultClassifyOptions())
		if err != nil {
			t.Fatalf("Good step: %v", err)
		}
		finalOut = cur
	}
	if finalOut.AutoReset != nil {
		t.Fatalf("leaked BISECT_RESET_WHEN_FOUND triggered unexpected AutoReset: %+v", finalOut.AutoReset)
	}

	// 4. ForWorktree over worktree.NewMemStateStore + 1-step Replay (`ChoiceFirstBad` + `--reset-when-found=original` + non-duplicate log) + conflicting options & Terms/Log precedence!
	wtEnv2 := newLinearBisectEnv(t, ctx, object.SHA1, 5)
	memSrc := worktree.NewMemStateStore()
	memSrcWT, err := worktree.OpenWithOptions(wtEnv2.objs, wtEnv2.refs, wtEnv2.ws, wtEnv2.idx, worktree.Options{State: memSrc})
	if err != nil {
		t.Fatal(err)
	}
	memSrcTarget, err := pbisect.ForWorktree(memSrcWT)
	if err != nil {
		t.Fatal(err)
	}
	// 1-step Replay without reset-when-found: must NOT duplicate `# first 'bad' commit` in BISECT_LOG!
	oneStepLog := "git bisect start " + wtEnv2.commits[1].ID().String() + " " + wtEnv2.commits[0].ID().String() + "\n"
	rep1, err := pbisect.Replay(ctx, memSrcTarget, []byte(oneStepLog), pbisect.DefaultReplayOptions())
	if err != nil || rep1.Final.Choice.Kind != revbisect.ChoiceFirstBad {
		t.Fatalf("1-step Replay = (%+v, %v), want FirstBad", rep1, err)
	}
	if strings.Count(string(rep1.Final.Log), "# first 'bad' commit:") != 1 {
		t.Fatalf("expected exactly 1 first-bad comment in BISECT_LOG, got:\n%s", string(rep1.Final.Log))
	}
	// 1-step Replay WITH `--reset-when-found=original`: must succeed and auto-reset cleanly!
	oneStepResetLog := "git bisect start --reset-when-found=original " + wtEnv2.commits[1].ID().String() + " " + wtEnv2.commits[0].ID().String() + "\n"
	rep1Reset, err := pbisect.Replay(ctx, memSrcTarget, []byte(oneStepResetLog), pbisect.DefaultReplayOptions())
	if err != nil || rep1Reset.Final.Choice.Kind != revbisect.ChoiceFirstBad || rep1Reset.Final.AutoReset == nil {
		t.Fatalf("1-step Replay(--reset-when-found=original) = (%+v, %v), want FirstBad + AutoReset", rep1Reset, err)
	}

	// Conflicting ClassifyOptions (`Bad` with `Term: "good"`, `Reset` with multiple targets) and Terms/Log capability/ctx precedence!
	_, _ = pbisect.Start(ctx, memSrcTarget, pbisect.DefaultStartOptions())
	if _, err := pbisect.Bad(ctx, memSrcTarget, pbisect.ClassifyOptions{
		Revisions: []string{wtEnv2.commits[4].ID().String()},
		Term:      "good",
	}); !errors.Is(err, pbisect.ErrInvalidOptions) {
		t.Fatalf("Bad(Term: \"good\") = %v, want ErrInvalidOptions", err)
	}
	if _, err := pbisect.Reset(ctx, memSrcTarget, pbisect.ResetOptions{
		Target:       "main",
		TargetCommit: wtEnv2.commits[0].ID(),
	}); !errors.Is(err, pbisect.ErrInvalidOptions) {
		t.Fatalf("Reset(multiple targets) = %v, want ErrInvalidOptions", err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := pbisect.Terms(canceledCtx, pbisect.Target{}); !errors.Is(err, reference.ErrCapabilityUnavailable) {
		t.Fatalf("Terms(canceledCtx, empty Target) = %v, want ErrCapabilityUnavailable before context.Canceled", err)
	}
	if _, err := pbisect.Log(canceledCtx, pbisect.Target{}); !errors.Is(err, reference.ErrCapabilityUnavailable) {
		t.Fatalf("Log(canceledCtx, empty Target) = %v, want ErrCapabilityUnavailable before context.Canceled", err)
	}

	// 5. Unborn HEAD on worktree fails with bisect.ErrPrecondition WITHOUT executing reference-delete batches, and bare Start cleans orphan refs/bisect/*!
	unbornDir := filepath.Join(t.TempDir(), "unborn")
	unbornRepo, err := gitdir.Init(ctx, unbornDir, gitdir.DefaultInitOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gitdir.Close(unbornRepo) }()
	unbornWT, err := unbornRepo.Worktree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	orphanRef := reference.MustNewName("refs/bisect/good-" + wtEnv2.commits[0].ID().String())
	_ = wtEnv2.objs.Persist(ctx)
	dummyBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("x")))
	_ = unbornRepo.Objects().Persist(ctx, dummyBlob)
	_, _ = unbornRepo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: orphanRef, New: reference.SetDirect(dummyBlob.ID())}},
	})
	unbornTarget, _ := pbisect.ForWorktree(unbornWT)
	unbornErr := func() error {
		_, e := pbisect.Start(ctx, unbornTarget, pbisect.DefaultStartOptions())
		return e
	}()
	if !errors.Is(unbornErr, pbisect.ErrPrecondition) || !errors.Is(unbornErr, worktree.ErrOperationPreconditionFailed) {
		t.Fatalf("Start on unborn worktree = %v, want ErrPrecondition + ErrOperationPreconditionFailed", unbornErr)
	}
	// Verify ClearBisectState did NOT run before unborn HEAD check (orphanRef remains untouched)!
	if _, lErr := unbornRepo.References().Lookup(ctx, orphanRef); lErr != nil {
		t.Fatalf("Start on unborn HEAD mutated refs/bisect/* before born-HEAD admission: %v", lErr)
	}

	// Bare Start cleans orphan refs/bisect/* when HEAD is born:
	orphanGood := reference.MustNewName("refs/bisect/good-" + env.commits[7].ID().String())
	_, _ = env.refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: orphanGood, New: reference.SetDirect(env.commits[7].ID())}},
	})
	bare1Step, err := pbisect.Start(ctx, bareTarget, pbisect.StartOptions{
		BadID:   env.commits[1].ID(),
		GoodIDs: []object.ID{env.commits[0].ID()},
	})
	if err != nil || bare1Step.Choice.Kind != revbisect.ChoiceFirstBad {
		t.Fatalf("bare Start after orphan refs/bisect/* = (%+v, %v), want FirstBad", bare1Step, err)
	}
}

func TestVirtualAndStatefulRunEquivalenceRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-bisect-run", "REQ-bisect-virtual", "REQ-bisect-finite")
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(4, 10).Draw(rt, "n")
		firstBadIdx := rapid.IntRange(1, n-1).Draw(rt, "firstBadIdx")

		env := newLinearBisectEnv(t, ctx, object.SHA1, n)
		pred := revbisect.TestPredicateFunc(func(_ context.Context, cand object.Commit) (revbisect.TestOutcome, error) {
			idx := slices.IndexFunc(env.commits, func(c object.Commit) bool { return c.ID() == cand.ID() })
			if idx >= firstBadIdx {
				return revbisect.TestOutcome{Verdict: revbisect.VerdictBad}, nil
			}
			return revbisect.TestOutcome{Verdict: revbisect.VerdictGood}, nil
		})

		virtRes, err := revbisect.Run(ctx, env.objs, revbisect.State{
			Bad:  env.commits[n-1].ID(),
			Good: []object.ID{env.commits[0].ID()},
		}, pred, revbisect.DefaultOptions())
		if err != nil {
			rt.Fatalf("virtual Run: %v", err)
		}

		sOpts := pbisect.DefaultStartOptions()
		sOpts.BadID = env.commits[n-1].ID()
		sOpts.GoodIDs = []object.ID{env.commits[0].ID()}
		startOut, err := pbisect.Start(ctx, env.target, sOpts)
		if err != nil {
			rt.Fatalf("stateful Start: %v", err)
		}
		var statefulFinal object.ID
		if startOut.Choice.Kind == revbisect.ChoiceFirstBad {
			statefulFinal = startOut.Choice.Candidate.ID()
		} else {
			runRes, rErr := pbisect.Run(ctx, env.target, pred, pbisect.DefaultRunOptions())
			if rErr != nil {
				rt.Fatalf("stateful Run: %v", rErr)
			}
			statefulFinal = runRes.Final.Choice.Candidate.ID()
		}
		if statefulFinal != virtRes.FinalChoice.Candidate.ID() || statefulFinal != env.commits[firstBadIdx].ID() {
			rt.Fatalf("stateful=%s virtual=%s want=%s", statefulFinal, virtRes.FinalChoice.Candidate.ID(), env.commits[firstBadIdx].ID())
		}
	})
}

type bisectPureObjReader struct {
	r object.Reader
}

func (p bisectPureObjReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return p.r.Object(ctx, id)
}

type bisectPureRefReader struct {
	r reference.Reader
}

func (p bisectPureRefReader) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return p.r.Lookup(ctx, name)
}

type bisectPureStateTree struct {
	s statefiles.StateTree
}

func (p bisectPureStateTree) Lstat(ctx context.Context, path string) (statefiles.EntryInfo, error) {
	return p.s.Lstat(ctx, path)
}

func (p bisectPureStateTree) ReadFile(ctx context.Context, path string) ([]byte, error) {
	return p.s.ReadFile(ctx, path)
}

func (p bisectPureStateTree) ReadDir(ctx context.Context, path string) ([]statefiles.EntryInfo, error) {
	return p.s.ReadDir(ctx, path)
}

func TestReadOnlyStoresTermsAndLogAndCapabilityChecks(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-bisect-inputs", "REQ-bisect-terms", "REQ-bisect-log")
	ctx := context.Background()

	env := newLinearBisectEnv(t, ctx, object.SHA1, 6)
	mutTarget, err := pbisect.ForStores(env.objs, env.refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	mutTarget = mutTarget.WithState(env.state)
	sOpts := pbisect.DefaultStartOptions()
	sOpts.Terms = revbisect.Terms{Bad: "new", Good: "old"}
	sOpts.BadID = env.commits[5].ID()
	sOpts.GoodIDs = []object.ID{env.commits[0].ID()}
	if _, err := pbisect.Start(ctx, mutTarget, sOpts); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Construct strictly read-only ForStores target (zero reference.Store, zero WritableStateTree, zero object.Persister).
	roTarget, err := pbisect.ForStores(
		bisectPureObjReader{r: env.objs},
		bisectPureRefReader{r: env.refs},
		object.SHA1,
	)
	if err != nil {
		t.Fatalf("ForStores(read-only): %v", err)
	}
	roTarget = roTarget.WithState(bisectPureStateTree{s: env.state})
	if !roTarget.Valid() || roTarget.Format() != object.SHA1 || roTarget.Objects() == nil || roTarget.References() == nil || roTarget.State() == nil || roTarget.Worktree() != nil || roTarget.Repository() != nil {
		t.Fatalf("unexpected roTarget accessors: Valid=%v Format=%v", roTarget.Valid(), roTarget.Format())
	}

	terms, err := pbisect.Terms(ctx, roTarget)
	if err != nil || terms.Bad != "new" || terms.Good != "old" {
		t.Fatalf("Terms(read-only) = (%+v, %v), want new/old", terms, err)
	}
	logRes, err := pbisect.Log(ctx, roTarget)
	if err != nil || len(logRes.Records) == 0 {
		t.Fatalf("Log(read-only) = (%+v, %v)", logRes, err)
	}

	// Mutating operations on read-only target fail cleanly with capability/options errors:
	if _, err := pbisect.Start(ctx, roTarget, pbisect.DefaultStartOptions()); !errors.Is(err, reference.ErrCapabilityUnavailable) {
		t.Fatalf("Start on pureRefReader = %v, want reference.ErrCapabilityUnavailable", err)
	}
	roStateOnly, err := pbisect.ForStores(bisectPureObjReader{r: env.objs}, env.refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	roStateOnly = roStateOnly.WithState(bisectPureStateTree{s: env.state})
	if _, err := pbisect.Start(ctx, roStateOnly, pbisect.DefaultStartOptions()); !errors.Is(err, pbisect.ErrInvalidOptions) {
		t.Fatalf("Start on read-only StateTree = %v, want ErrInvalidOptions", err)
	}

	// Custom HeadRef on ForStores / ForRepository without `"HEAD"` present:
	noHeadRefs, storeErr := refmem.NewPure(object.SHA1, refmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("refmem.NewPure: %v", storeErr)
	}
	sessionHead := reference.MustNewName("refs/worktree/session-head")
	mainBranch := reference.MustNewName("refs/heads/main")
	if _, err := noHeadRefs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainBranch, New: reference.SetDirect(env.commits[5].ID())},
			{Name: sessionHead, New: reference.SetSymbolic(mainBranch)},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if (pbisect.Target{}).HeadRef().String() != "HEAD" || roStateOnly.WithHeadRef(reference.Name{}).HeadRef().String() != "HEAD" {
		t.Fatal("expected zero HeadRef / WithHeadRef(zero) to normalize to HEAD")
	}

	repoOpts := repository.DefaultOptions()
	repoOpts.ImplicitHead = sessionHead
	customRepo, err := repository.New(env.objs, noHeadRefs, repoOpts)
	if err != nil {
		t.Fatal(err)
	}
	customState := newMemWritableStateSource(object.SHA1, customRepo.References())
	repoTarget, err := pbisect.ForRepository(customRepo)
	if err != nil || repoTarget.HeadRef() != sessionHead {
		t.Fatalf("ForRepository(ImplicitHead) = (%q, %v), want %q", repoTarget.HeadRef(), err, sessionHead)
	}
	repoTarget = repoTarget.WithState(customState)
	if _, err := pbisect.Start(ctx, repoTarget, pbisect.DefaultStartOptions()); err != nil {
		t.Fatalf("Start via custom ImplicitHead without HEAD ref: %v", err)
	}
	// Clear BISECT_HEAD so zero-operand Bad exercises target.HeadRef() direct resolution!
	_ = customState.RemoveFile(ctx, "BISECT_HEAD")
	if _, err := pbisect.Bad(ctx, repoTarget, pbisect.DefaultClassifyOptions()); err != nil {
		t.Fatalf("zero-operand Bad via custom HeadRef: %v", err)
	}
	skipTyped := pbisect.DefaultClassifyOptions()
	skipTyped.CommitIDs = []object.ID{env.commits[3].ID()}
	if _, err := pbisect.Skip(ctx, repoTarget, skipTyped); err != nil {
		t.Fatalf("typed CommitIDs Skip: %v", err)
	}
	goodTyped := pbisect.DefaultClassifyOptions()
	goodTyped.CommitIDs = []object.ID{env.commits[0].ID()}
	stepOut, err := pbisect.Good(ctx, repoTarget, goodTyped)
	if err != nil || stepOut.Choice.Kind != revbisect.ChoiceNext {
		t.Fatalf("typed CommitIDs Good = (%+v, %v), want ChoiceNext", stepOut, err)
	}
}

func TestCustomHeadRefRevParseAliasingWorktreeHeadGuardAndTypedNilSelector(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Custom HeadRef aliases "HEAD", "HEAD~1", "@", and "HEAD@{1}" in Start, Classify, Reset, and Replay!
	env := newLinearBisectEnv(t, ctx, object.SHA1, 6)
	logRefs, storeErr2 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("refmem.New: %v", storeErr2)
	}
	sessionHead := reference.MustNewName("refs/worktree/session-head")
	actor := object.Identity{
		Name:  "Tester",
		Email: "tester@example.com",
		When:  object.RecordedTime{Seconds: 1_700_000_000, OffsetMinutes: 0},
	}
	// Root "HEAD" points to commits[1] (wrong branch!), while sessionHead advances commits[0] -> commits[5].
	if _, err := logRefs.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{
				Name: reference.MustNewName("HEAD"),
				Old:  reference.ExpectAny(),
				New:  reference.SetDirect(env.commits[1].ID()),
				Log:  opt.Of(reflog.Input{Committer: actor, Message: "init HEAD"}),
			},
			{
				Name: sessionHead,
				Old:  reference.ExpectAny(),
				New:  reference.SetDirect(env.commits[0].ID()),
				Log:  opt.Of(reflog.Input{Committer: actor, Message: "init sessionHead"}),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := logRefs.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{
				Name: sessionHead,
				Old:  reference.ExpectID(env.commits[0].ID()),
				New:  reference.SetDirect(env.commits[5].ID()),
				Log:  opt.Of(reflog.Input{Committer: actor, Message: "advance sessionHead"}),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	st := newMemWritableStateSource(object.SHA1, logRefs)
	customTarget, err := pbisect.ForStores(env.objs, logRefs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	customTarget = customTarget.WithState(st).WithHeadRef(sessionHead)

	sOpts := pbisect.DefaultStartOptions()
	sOpts.Bad = "@"                   // -> commits[5] (NOT root HEAD = commits[1]!)
	sOpts.Good = []string{"HEAD@{1}"} // -> commits[0] via sessionHead reflog!
	startOut, err := pbisect.Start(ctx, customTarget, sOpts)
	if err != nil || startOut.Choice.Kind != revbisect.ChoiceNext {
		t.Fatalf("Start(Bad=@, Good=HEAD@{1}) on custom HeadRef = (%+v, %v)", startOut, err)
	}
	if startOut.AppliedClassifications[0].CommitID != env.commits[5].ID() ||
		startOut.AppliedClassifications[1].CommitID != env.commits[0].ID() {
		t.Fatalf("AppliedClassifications = %+v, want bad=%s good=%s", startOut.AppliedClassifications, env.commits[5].ID(), env.commits[0].ID())
	}

	// Classify with explicit "HEAD~4" (-> commits[1]):
	goodParent := pbisect.DefaultClassifyOptions()
	goodParent.Revisions = []string{"HEAD~4"}
	stepOut, err := pbisect.Good(ctx, customTarget, goodParent)
	if err != nil || stepOut.AppliedClassifications[0].CommitID != env.commits[1].ID() {
		t.Fatalf("Good(HEAD~4) on custom HeadRef = (%+v, %v)", stepOut, err)
	}

	// Reset with explicit Target="HEAD~1" (-> commits[4]):
	rOpts := pbisect.DefaultResetOptions()
	rOpts.Target = "HEAD~1"
	rRes, err := pbisect.Reset(ctx, customTarget, rOpts)
	if err != nil || rRes.RestoredCommit != env.commits[4].ID() {
		t.Fatalf("Reset(HEAD~1) on custom HeadRef = (%+v, %v), want %s", rRes, err, env.commits[4].ID())
	}

	// Replay log referencing "@" and "HEAD~5" resolves against custom HeadRef:
	replayLog := []byte("git bisect start\ngit bisect bad @\ngit bisect good HEAD~5\n")
	repRes, err := pbisect.Replay(ctx, customTarget, replayLog, pbisect.DefaultReplayOptions())
	if err != nil || repRes.Final.Choice.Kind != revbisect.ChoiceNext {
		t.Fatalf("Replay(@, HEAD~5) on custom HeadRef = (%+v, %v)", repRes, err)
	}

	// Validator-wrapped store admitting ONLY "refs/*" (rejecting root "HEAD" across
	// Lookup, History, and StoredTarget) with symbolic "refs/sessions/s1/head" -> "refs/heads/main":
	vObjs, storeErr3 := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr3 != nil {
		t.Fatalf("objmem.New: %v", storeErr3)
	}
	vt0 := mustPersistTree(t, ctx, vObjs, map[string]string{"f.txt": "0\n"})
	vc0 := mustPersistCommitAt(t, ctx, vObjs, vt0, nil, 100, "first\n\ninit-body\n")
	vt1 := mustPersistTree(t, ctx, vObjs, map[string]string{"f.txt": "1\n"})
	vc1 := mustPersistCommitAt(t, ctx, vObjs, vt1, []object.Commit{vc0}, 200, "second\n\nbisect-msg-needle\n")

	sessHead := reference.MustNewName("refs/sessions/s1/head")
	mainRef := reference.MustNewName("refs/heads/main")
	refsOnlyVal := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		admit := func(name string, allowBisectHead bool) error {
			if allowBisectHead && name == "BISECT_HEAD" {
				return nil
			}
			if !strings.HasPrefix(name, "refs/") {
				return &reference.InvalidNameError{Name: name, Reason: "only refs/* admitted"}
			}
			return nil
		}
		switch req.Op {
		case reference.ValidateOpLookup, reference.ValidateOpHistory:
			return admit(req.OriginalName.String(), false)
		case reference.ValidateOpUpdateOperand:
			return admit(req.OriginalName.String(), true)
		case reference.ValidateOpStoredTarget:
			if err := admit(req.OriginalName.String(), false); err != nil {
				return err
			}
			return admit(req.StoredTarget, false)
		case reference.ValidateOpUpdateTarget:
			if !req.TargetName.IsZero() {
				return admit(req.TargetName.String(), true)
			}
		}
		return nil
	})
	ereCompiler := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
	for _, badExpr := range []string{"HEAD", "@", ":/bisect-msg-needle", "HEAD@{0}"} {
		rawValRefs, storeErr4 := refmem.New(object.SHA1, refmem.DefaultOptions())
		if storeErr4 != nil {
			t.Fatalf("refmem.New: %v", storeErr4)
		}
		if _, err := rawValRefs.UpdateWithLog(ctx, reflog.Batch{
			Updates: []reflog.BatchUpdate{
				{
					Name: mainRef,
					Old:  reference.ExpectAny(),
					New:  reference.SetDirect(vc1.ID()),
					Log:  opt.Of(reflog.Input{Committer: actor, Message: "seed main"}),
				},
				{
					Name:    sessHead,
					Old:     reference.ExpectAny(),
					New:     reference.SetSymbolic(mainRef),
					NoDeref: true,
					Log:     opt.Of(reflog.Input{Committer: actor, Message: "attach session head"}),
				},
			},
		}); err != nil {
			t.Fatal(err)
		}
		wrappedValRefs := reference.WrapValidator(rawValRefs, refsOnlyVal)
		valSt := newMemWritableStateSource(object.SHA1, wrappedValRefs)
		valTgt, tErr := pbisect.ForStores(vObjs, wrappedValRefs, object.SHA1)
		if tErr != nil {
			t.Fatal(tErr)
		}
		valTgt = valTgt.WithState(valSt).WithHeadRef(sessHead)
		so := pbisect.DefaultStartOptions()
		so.NoCheckout = true
		so.RevParse.RegexCompiler = ereCompiler
		so.Bad = badExpr
		so.Good = []string{"HEAD~1"}
		out, sErr := pbisect.Start(ctx, valTgt, so)
		if sErr != nil || out.Choice.Kind != revbisect.ChoiceFirstBad || out.Choice.Candidate == nil || out.Choice.Candidate.ID() != vc1.ID() {
			t.Fatalf("Start(Bad=%q, Good=HEAD~1) under refs/*-only validator = (%+v, %v), want first bad %s", badExpr, out, sErr, vc1.ID())
		}
	}

	// 2. Start rejects non-empty Pathspecs + non-nil PathSelector upfront before ctx.Err(),
	// and typed-nil difftree.SelectorFunc(nil) does NOT bypass BISECT_NAMES!
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	bothPathOpts := pbisect.DefaultStartOptions()
	bothPathOpts.Pathspecs = []string{"target.txt"}
	bothPathOpts.PathSelector = diff.SelectorFunc(func(_ context.Context, in diff.SelectInput) (diff.Selection, error) {
		return diff.Selection{Select: in.Path == "target.txt"}, nil
	})
	if _, err := pbisect.Start(canceledCtx, customTarget, bothPathOpts); !errors.Is(err, pbisect.ErrInvalidOptions) {
		t.Fatalf("Start(Pathspecs + PathSelector) on canceledCtx = %v, want ErrInvalidOptions", err)
	}

	// Build a 4-commit history where only commits[0] and commits[3] touch "scoped.txt"
	// while commits[1] and commits[2] touch only "noise.txt":
	pObjs, storeErr5 := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr5 != nil {
		t.Fatalf("objmem.New: %v", storeErr5)
	}
	pRefs, storeErr6 := refmem.NewPure(object.SHA1, refmem.DefaultOptions())
	if storeErr6 != nil {
		t.Fatalf("refmem.NewPure: %v", storeErr6)
	}
	t0 := mustPersistTree(t, ctx, pObjs, map[string]string{"scoped.txt": "v0\n", "noise.txt": "n0\n"})
	c0 := mustPersistCommitAt(t, ctx, pObjs, t0, nil, 100, "c0\n")
	t1 := mustPersistTree(t, ctx, pObjs, map[string]string{"scoped.txt": "v0\n", "noise.txt": "n1\n"})
	c1 := mustPersistCommitAt(t, ctx, pObjs, t1, []object.Commit{c0}, 200, "c1\n")
	t2 := mustPersistTree(t, ctx, pObjs, map[string]string{"scoped.txt": "v0\n", "noise.txt": "n2\n"})
	c2 := mustPersistCommitAt(t, ctx, pObjs, t2, []object.Commit{c1}, 300, "c2\n")
	t3 := mustPersistTree(t, ctx, pObjs, map[string]string{"scoped.txt": "v1\n", "noise.txt": "n2\n"})
	c3 := mustPersistCommitAt(t, ctx, pObjs, t3, []object.Commit{c2}, 400, "c3\n")
	_, _ = pRefs.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: reference.MustNewName("HEAD"), New: reference.SetDirect(c3.ID())}},
	})
	pState := newMemWritableStateSource(object.SHA1, pRefs)
	pTarget, err := pbisect.ForStores(pObjs, pRefs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	pTarget = pTarget.WithState(pState)
	scopedStart := pbisect.DefaultStartOptions()
	scopedStart.Pathspecs = []string{"scoped.txt"}
	scopedStart.PathSelector = diff.SelectorFunc(nil) // typed-nil must NOT conflict or bypass BISECT_NAMES!
	scopedStart.BadID = c3.ID()
	if _, err := pbisect.Start(ctx, pTarget, scopedStart); err != nil {
		t.Fatalf("Start(Pathspecs + SelectorFunc(nil)): %v", err)
	}
	// Passing SelectorFunc(nil) to Good must keep BISECT_NAMES=["scoped.txt"] active -> immediately finds c3 as ChoiceFirstBad!
	gScoped := pbisect.DefaultClassifyOptions()
	gScoped.CommitIDs = []object.ID{c0.ID()}
	gScoped.PathSelector = diff.SelectorFunc(nil)
	scopedOut, err := pbisect.Good(ctx, pTarget, gScoped)
	if err != nil || scopedOut.Choice.Kind != revbisect.ChoiceFirstBad || scopedOut.Choice.Candidate.ID() != c3.ID() {
		t.Fatalf("Good(SelectorFunc(nil)) = (%+v, %v), want ChoiceFirstBad=%s (preserving BISECT_NAMES)", scopedOut, err, c3.ID())
	}

	// 3. Overriding HeadRef on a worktree-backed Target (including WithHeadRef(zero) on custom-HeadRef worktree)
	// fails upfront before ctx.Err() as ErrInvalidOptions!
	ws, err := worktree.NewTreeWorkspace(object.SHA1, t3, pObjs)
	if err != nil {
		t.Fatal(err)
	}
	customIdx, err := idxmem.New(object.SHA1, idxmem.Options{})
	if err != nil {
		t.Fatal(err)
	}
	wtCustom, err := worktree.OpenWithOptions(pObjs, logRefs, ws, customIdx, worktree.Options{
		HeadRef: sessionHead,
	})
	if err != nil {
		t.Fatal(err)
	}
	wtTarget, err := pbisect.ForWorktree(wtCustom)
	if err != nil || wtTarget.HeadRef() != sessionHead {
		t.Fatalf("ForWorktree(custom HeadRef) = (%q, %v), want %q", wtTarget.HeadRef(), err, sessionHead)
	}
	badWTTarget := wtTarget.WithHeadRef(reference.Name{}) // normalizes to "HEAD" != sessionHead!
	if _, err := pbisect.Start(canceledCtx, badWTTarget, pbisect.DefaultStartOptions()); !errors.Is(err, pbisect.ErrInvalidOptions) {
		t.Fatalf("Start(badWTTarget) = %v, want ErrInvalidOptions before ctx.Err()", err)
	}
	if _, err := pbisect.Bad(canceledCtx, badWTTarget, pbisect.DefaultClassifyOptions()); !errors.Is(err, pbisect.ErrInvalidOptions) {
		t.Fatalf("Bad(badWTTarget) = %v, want ErrInvalidOptions before ctx.Err()", err)
	}
	if _, err := pbisect.Next(canceledCtx, badWTTarget, pbisect.DefaultNextOptions()); !errors.Is(err, pbisect.ErrInvalidOptions) {
		t.Fatalf("Next(badWTTarget) = %v, want ErrInvalidOptions before ctx.Err()", err)
	}
	if _, err := pbisect.Reset(canceledCtx, badWTTarget, pbisect.DefaultResetOptions()); !errors.Is(err, pbisect.ErrInvalidOptions) {
		t.Fatalf("Reset(badWTTarget) = %v, want ErrInvalidOptions before ctx.Err()", err)
	}
	if _, err := pbisect.Replay(canceledCtx, badWTTarget, replayLog, pbisect.DefaultReplayOptions()); !errors.Is(err, pbisect.ErrInvalidOptions) {
		t.Fatalf("Replay(badWTTarget) = %v, want ErrInvalidOptions before ctx.Err()", err)
	}
	if _, err := pbisect.Terms(canceledCtx, badWTTarget); !errors.Is(err, pbisect.ErrInvalidOptions) {
		t.Fatalf("Terms(badWTTarget) = %v, want ErrInvalidOptions before ctx.Err()", err)
	}
	if _, err := pbisect.Log(canceledCtx, badWTTarget); !errors.Is(err, pbisect.ErrInvalidOptions) {
		t.Fatalf("Log(badWTTarget) = %v, want ErrInvalidOptions before ctx.Err()", err)
	}

	// 4. ForRepository(repo) detaches Repository() == nil when WithState or non-matching WithHeadRef overrides are applied.
	repoForBisect, err := repository.New(pObjs, pRefs, repository.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	repoBisectTgt, err := pbisect.ForRepository(repoForBisect)
	if err != nil || repoBisectTgt.Repository() != repoForBisect {
		t.Fatalf("ForRepository = (%v, %v), want repo attached initially", repoBisectTgt.Repository(), err)
	}
	if repoBisectTgt.WithHeadRef(reference.MustNewName("HEAD")).Repository() != repoForBisect {
		t.Fatalf("matching WithHeadRef(HEAD) should keep Repository() attached")
	}
	if repoBisectTgt.WithHeadRef(sessionHead).Repository() != nil {
		t.Fatalf("non-matching WithHeadRef must detach Repository()")
	}
	if repoBisectTgt.WithState(pState).Repository() != nil {
		t.Fatalf("WithState must detach Repository()")
	}
}
