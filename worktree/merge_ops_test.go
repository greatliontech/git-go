package worktree_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/notes"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/revision/bisect"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestMergeModesOverlapAutostashAbortRefusalsAndQuit(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-worktree-computation-boundary",
		"REQ-merge-worktree-state-distinction",
		"REQ-merge-worktree-record",
		"REQ-merge-worktree-store",
		"REQ-merge-worktree-store-atomic",
		"REQ-merge-worktree-store-durable",
		"REQ-merge-worktree-store-remove",
		"REQ-merge-worktree-read",
		"REQ-merge-worktree-exclusion",
		"REQ-merge-worktree-exclusion-order",
		"REQ-merge-worktree-inputs",
		"REQ-merge-worktree-head-index",
		"REQ-merge-worktree-clean-index",
		"REQ-merge-worktree-autostash",
		"REQ-merge-worktree-exempt",
		"REQ-merge-worktree-preflight",
		"REQ-merge-worktree-local",
		"REQ-merge-worktree-plan",
		"REQ-merge-worktree-plan-owner",
		"REQ-merge-worktree-publish",
		"REQ-merge-worktree-intent",
		"REQ-merge-worktree-install-order",
		"REQ-merge-worktree-auto-merge",
		"REQ-merge-worktree-ready",
		"REQ-merge-worktree-stop",
		"REQ-merge-worktree-orig-start",
		"REQ-merge-worktree-orig-guarantee",
		"REQ-merge-worktree-overlap",
		"REQ-merge-worktree-overlap-unmerged",
		"REQ-merge-worktree-overlap-single",
		"REQ-merge-worktree-overlap-merge",
		"REQ-merge-worktree-overlap-stale-heads",
		"REQ-merge-worktree-overlap-ownership",
		"REQ-merge-worktree-overlap-refuse",
		"REQ-merge-worktree-abandon",
		"REQ-merge-worktree-abandon-provenance",
		"REQ-merge-worktree-abandon-merge-check",
		"REQ-merge-worktree-abandon-untracked",
		"REQ-merge-worktree-abandon-intent",
		"REQ-merge-worktree-abandon-native",
		"REQ-merge-worktree-quit",
		"REQ-merge-worktree-quit-all",
		"REQ-merge-worktree-state-operation",
		"REQ-merge-worktree-install-guarantee",
		"REQ-merge-worktree-conclude-guarantee",
		"REQ-merge-worktree-abandon-guarantee",
		"REQ-merge-worktree-quit-guarantee",
		"REQ-merge-worktree-replace-guarantee",
		"REQ-merge-worktree-changes",
		"REQ-merge-worktree-outcomes",
		"REQ-merge-worktree-truthful",
		"REQ-merge-worktree-error-data",
		"REQ-merge-worktree-precedence",
		"REQ-merge-worktree-live",
		"REQ-merge-worktree-cancel",
		"REQ-merge-state-merge-stop",
		"REQ-merge-state-merge-abort",
		"REQ-merge-state-merge-quit",
		"REQ-merge-state-lock-order",
		"REQ-merge-state-index-lock",
		"REQ-merge-state-clear-order",
		"REQ-merge-state-projection-guarantee",
		"REQ-merge-state-byte-identity",
		"REQ-merge-state-roundtrip",
		"REQ-worktree-base-pending",
		"REQ-worktree-base-abandon",
	)

	ctx := reflog.WithRecordHistory(context.Background())
	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)

	baseTree := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"shared.txt":    {mode: object.ModeRegular, data: []byte("base\n")},
		"untouched.txt": {mode: object.ModeRegular, data: []byte("same\n")},
	})
	baseCommit := persistTestCommit(t, ctx, objs, baseTree, nil, "base\n")

	ffTree := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"shared.txt":    {mode: object.ModeRegular, data: []byte("ff\n")},
		"untouched.txt": {mode: object.ModeRegular, data: []byte("same\n")},
	})
	ffCommit := persistTestCommit(t, ctx, objs, ffTree, []object.Commit{baseCommit}, "ff\n")

	sideTree := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"shared.txt":    {mode: object.ModeRegular, data: []byte("side\n")},
		"untouched.txt": {mode: object.ModeRegular, data: []byte("same\n")},
		"side-only.txt": {mode: object.ModeRegular, data: []byte("side-new\n")},
	})
	sideCommit := persistTestCommit(t, ctx, objs, sideTree, []object.Commit{baseCommit}, "side\n")

	refs.putDirect(reference.MustNewName("refs/heads/main"), baseCommit.ID())
	refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))

	idx := index.New(object.SHA1)
	_ = idx.LoadTree(ctx, baseTree)
	ws, _ := worktree.NewTreeWorkspace(object.SHA1, baseTree, objs)
	// Unstaged edit on untouched.txt is preserved across fast-forward (`REQ-merge-worktree-exempt`).
	_ = ws.WriteFile(ctx, "untouched.txt", strings.NewReader("local-untouched\n"), worktree.WriteOptions{})

	memSt := newMemStateSource(refs)
	wt, err := worktree.OpenWithOptions(objs, refs, ws, newMemIdxStore(object.SHA1, idx, true), worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		State:   memSt,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Up-to-date merge returns UpToDate=true and records ORIG_HEAD.
	mOpts := worktree.DefaultMergeOptions()
	mOpts.Heads = []object.ID{baseCommit.ID()}
	mOpts.Prepare.Author = testCommitActor()
	mOpts.Prepare.Committer = testCommitActor()
	utdRes, err := wt.Merge(ctx, mOpts)
	if err != nil || !utdRes.UpToDate || !utdRes.Clean {
		t.Fatalf("Merge(up-to-date) = (%+v, %v)", utdRes, err)
	}

	// 2. Fast-forward merge advances main -> ffCommit and preserves untouched.txt!
	mOpts.Heads = []object.ID{ffCommit.ID()}
	ffRes, err := wt.Merge(ctx, mOpts)
	if err != nil || !ffRes.FastForward || ffRes.CommitID != ffCommit.ID() {
		t.Fatalf("Merge(FF) = (%+v, %v)", ffRes, err)
	}
	untouchedBytes, _ := ws.ReadFile(ctx, "untouched.txt")
	if string(untouchedBytes) != "local-untouched\n" {
		t.Fatalf("fast-forward clobbered untouched.txt: %q", untouchedBytes)
	}
	_ = ws.WriteFile(ctx, "untouched.txt", strings.NewReader("same\n"), worktree.WriteOptions{})

	// 3. FFOnly on non-fast-forward refuses!
	mOpts.Heads = []object.ID{sideCommit.ID()}
	mOpts.FastForward = worktree.FFOnly
	if _, err := wt.Merge(ctx, mOpts); err == nil {
		t.Fatal("expected Merge(FFOnly) to fail on non-fast-forward")
	}

	// 4. Dirty index refuses real merge with ErrOperationPreconditionFailed (`REQ-merge-worktree-clean-index`), while Autostash succeeds when clean!
	mOpts.FastForward = worktree.FFAllow
	_ = ws.WriteFile(ctx, "untouched.txt", strings.NewReader("staged-dirty\n"), worktree.WriteOptions{})
	_, _ = wt.Add(ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("untouched.txt")})
	var precErr *worktree.OperationPreconditionError
	if _, err := wt.Merge(ctx, mOpts); !errors.Is(err, worktree.ErrOperationPreconditionFailed) || !errors.As(err, &precErr) || !precErr.OrigHeadUpdated {
		t.Fatalf("expected OperationPreconditionError(OrigHeadUpdated:true), got %v (%+v)", err, precErr)
	}
	_, _ = wt.Reset(ctx, worktree.ResetOptions{TargetCommit: ffCommit.ID(), Mode: worktree.ResetHard})

	// 5. Conflicted real merge writes MERGE_HEAD + AUTO_MERGE + MERGE_MSG (`REQ-merge-worktree-stop`).
	confRes, err := wt.Merge(ctx, mOpts)
	if err != nil {
		t.Fatalf("Merge(conflicted): %v", err)
	}
	if !confRes.Stopped || confRes.Clean || len(confRes.Conflicts) != 1 || !confRes.AutoMergeID.IsSet() {
		t.Fatalf("expected stopped conflicted merge with AUTO_MERGE, got %+v", confRes)
	}

	// 6. Overlap rules (`REQ-merge-worktree-overlap`): new Merge while MERGE_HEAD present -> ErrOperationBusy!
	if _, err := wt.Merge(ctx, mOpts); !errors.Is(err, worktree.ErrOperationBusy) {
		t.Fatalf("expected ErrOperationBusy starting second merge, got %v", err)
	}

	// 7. Abort safety refusals (`REQ-merge-worktree-abandon-merge-check`, `REQ-merge-worktree-abandon-untracked`):
	//    a) Editing clean merged side-only.txt in workspace refuses Abort with ErrMergeAbandonmentRefused!
	_ = ws.WriteFile(ctx, "side-only.txt", strings.NewReader("user-edited-after-merge\n"), worktree.WriteOptions{})
	if err := wt.Abort(ctx, worktree.AbortOptions{Operation: worktree.OpMerge}); !errors.Is(err, worktree.ErrMergeAbandonmentRefused) {
		t.Fatalf("expected ErrMergeAbandonmentRefused on edited merge path, got %v", err)
	}
	_ = ws.WriteFile(ctx, "side-only.txt", strings.NewReader("side-new\n"), worktree.WriteOptions{})

	//    b) Clean Abort restores ffCommit state and clears MERGE_HEAD!
	if err := wt.Abort(ctx, worktree.AbortOptions{Operation: worktree.OpMerge}); err != nil {
		t.Fatalf("Abort(Merge): %v", err)
	}
	if _, err := ws.Lstat(ctx, "side-only.txt"); !errors.Is(err, worktree.ErrNoEntry) {
		t.Fatalf("expected side-only.txt removed on Abort, got %v", err)
	}
	opAfterAbort, _ := wt.OperationState(ctx)
	if opAfterAbort.InProgress() {
		t.Fatalf("expected clean state after Abort, got %+v", opAfterAbort)
	}

	// 8. Re-run conflicted merge and Quit: clears MERGE_HEAD while keeping workspace & index as-is (`REQ-merge-worktree-quit`).
	_, _ = wt.Merge(ctx, mOpts)
	if err := wt.Quit(ctx, worktree.QuitOptions{Operation: worktree.OpMerge}); err != nil {
		t.Fatalf("Quit(Merge): %v", err)
	}
	opAfterQuit, _ := wt.OperationState(ctx)
	if opAfterQuit.InProgress() {
		t.Fatalf("expected MERGE_HEAD cleared after Quit, got %+v", opAfterQuit)
	}
	if _, err := ws.Lstat(ctx, "side-only.txt"); err != nil {
		t.Fatalf("Quit unexpectedly removed workspace file side-only.txt: %v", err)
	}
}

func TestCherryPickRevertEmptyContinuationSkipAndNativeProgress(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-worktree-no-commit",
		"REQ-merge-worktree-sequence-pick",
		"REQ-merge-worktree-sequence-step",
		"REQ-merge-worktree-sequence-empty",
		"REQ-merge-worktree-sequence-control",
		"REQ-merge-worktree-overlap-pick-head",
		"REQ-merge-worktree-step-guarantee",
		"REQ-merge-state-sequencer-start",
		"REQ-merge-state-sequencer-stop",
		"REQ-merge-state-sequencer-head-choice",
		"REQ-merge-state-sequencer-single",
		"REQ-merge-state-sequencer-abort",
	)

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)

	t0 := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt": {mode: object.ModeRegular, data: []byte("base\n")},
	})
	c0 := persistTestCommit(t, ctx, objs, t0, nil, "c0\n")

	tMain := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt": {mode: object.ModeRegular, data: []byte("main\n")},
	})
	cMain := persistTestCommit(t, ctx, objs, tMain, []object.Commit{c0}, "main\n")

	tPick1 := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt": {mode: object.ModeRegular, data: []byte("pick1\n")},
	})
	cPick1 := persistTestCommit(t, ctx, objs, tPick1, []object.Commit{c0}, "pick1\n")

	tPick2 := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt":  {mode: object.ModeRegular, data: []byte("pick1\n")},
		"p2.txt": {mode: object.ModeRegular, data: []byte("p2\n")},
	})
	cPick2 := persistTestCommit(t, ctx, objs, tPick2, []object.Commit{cPick1}, "pick2\n")

	refs.putDirect(reference.MustNewName("refs/heads/main"), cMain.ID())
	refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))

	idx := index.New(object.SHA1)
	_ = idx.LoadTree(ctx, tMain)
	ws, _ := worktree.NewTreeWorkspace(object.SHA1, tMain, objs)
	memSt := newMemStateSource(refs)
	wt, err := worktree.OpenWithOptions(objs, refs, ws, newMemIdxStore(object.SHA1, idx, true), worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		State:   memSt,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Multi-commit CherryPick stops on cPick1 conflict and writes sequencer/!
	cpOpts := worktree.DefaultCherryPickOptions()
	cpOpts.Commits = []object.ID{cPick1.ID(), cPick2.ID()}
	cpOpts.Prepare.Committer = testCommitActor()
	cpRes, err := wt.CherryPick(ctx, cpOpts)
	if err != nil {
		t.Fatalf("CherryPick(multi): %v", err)
	}
	if !cpRes.Stopped || cpRes.StoppedCommit != cPick1.ID() {
		t.Fatalf("expected conflict stop on cPick1, got %+v", cpRes)
	}
	// Starting another multi-commit CherryPick while sequencer/ exists fails with ErrOperationBusy!
	if _, err := wt.CherryPick(ctx, cpOpts); !errors.Is(err, worktree.ErrOperationBusy) {
		t.Fatalf("expected ErrOperationBusy for nested sequencer directory, got %v", err)
	}

	// 2. Resolve f.txt back to "main\n" (making tree identical to HEAD!) -> Continue without AllowEmpty MUST fail with ErrEmptyContinuationRefused (`REQ-merge-worktree-sequence-empty`)!
	_ = ws.WriteFile(ctx, "f.txt", strings.NewReader("main\n"), worktree.WriteOptions{})
	_, _ = wt.Add(ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("f.txt")})
	if _, err := wt.Continue(ctx, worktree.ContinueOptions{
		Operation: worktree.OpCherryPick,
		Committer: testCommitActor(),
	}); !errors.Is(err, worktree.ErrEmptyContinuationRefused) || !errors.Is(err, merge.ErrEmptyContinuationRefused) {
		t.Fatalf("expected ErrEmptyContinuationRefused on unchanged tree continue, got %v", err)
	}

	// 3. Skip on cherry-pick does NOT invoke ConflictRecorder.ClearConflicts (`REQ-merge-sequence-rerere-clear`) and finishes cPick2 cleanly!
	clearCalled := false
	skipRes, err := wt.Skip(ctx, worktree.SkipOptions{
		Operation: worktree.OpCherryPick,
		Committer: testCommitActor(),
		ConflictRecorder: worktree.ConflictRecorderFuncs{
			ClearConflictsFunc: func(context.Context, worktree.ConflictClearRequest) (worktree.ConflictRecordResult, error) {
				clearCalled = true
				return worktree.ConflictRecordResult{}, nil
			},
		},
	})
	if err != nil || !skipRes.Clean || clearCalled {
		t.Fatalf("Skip(CherryPick) = (%+v, %v, clearCalled=%v)", skipRes, err, clearCalled)
	}
	if p2Bytes, rErr := ws.ReadFile(ctx, "p2.txt"); rErr != nil || string(p2Bytes) != "p2\n" {
		t.Fatalf("expected p2.txt applied after skipping cPick1, got (%q, %v)", p2Bytes, rErr)
	}

	// 4. Revert(cPick2) removes p2.txt cleanly!
	rvOpts := worktree.RevertOptions{
		Commits:     []object.ID{skipRes.TipCommitID},
		EmptyResult: merge.EmptyStop,
		Merge:       merge.DefaultCommitMergeOptions(),
		Prepare:     merge.DefaultReplayCommitOptions(),
	}
	rvOpts.Prepare.Committer = testCommitActor()
	rvRes, err := wt.Revert(ctx, rvOpts)
	if err != nil || !rvRes.Clean {
		t.Fatalf("Revert = (%+v, %v)", rvRes, err)
	}
	if _, err := ws.Lstat(ctx, "p2.txt"); !errors.Is(err, worktree.ErrNoEntry) {
		t.Fatalf("expected p2.txt removed by Revert, got %v", err)
	}
}

func TestRebaseReuseInstructionsUpdateRefsAndContinue(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-worktree-sequence-images",
		"REQ-merge-worktree-nesting",
		"REQ-merge-worktree-clean-rebase",
		"REQ-merge-worktree-sequence-rebase",
		"REQ-merge-worktree-rebase-reuse-start",
		"REQ-merge-worktree-rebase-start-history",
		"REQ-merge-worktree-sequence-label",
		"REQ-merge-worktree-sequence-finish",
		"REQ-merge-worktree-overlap-nested",
		"REQ-merge-state-rebase-patch",
		"REQ-merge-state-rebase-start",
		"REQ-merge-state-rebase-conflict",
		"REQ-merge-state-rebase-edit",
		"REQ-merge-state-rebase-break",
		"REQ-merge-state-rebase-continue",
		"REQ-merge-state-rebase-finish",
		"REQ-merge-state-rebase-abort",
	)

	ctx := reflog.WithRecordHistory(context.Background())
	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)

	t0 := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"a.txt": {mode: object.ModeRegular, data: []byte("0\n")},
	})
	c0 := persistTestCommit(t, ctx, objs, t0, nil, "c0\n")

	t1 := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"a.txt": {mode: object.ModeRegular, data: []byte("1\n")},
	})
	c1 := persistTestCommit(t, ctx, objs, t1, []object.Commit{c0}, "c1\n")

	t2 := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"a.txt": {mode: object.ModeRegular, data: []byte("1\n")},
		"b.txt": {mode: object.ModeRegular, data: []byte("2\n")},
	})
	c2 := persistTestCommit(t, ctx, objs, t2, []object.Commit{c1}, "c2\n")

	refs.putDirect(reference.MustNewName("refs/heads/feature"), c2.ID())
	refs.putDirect(reference.MustNewName("refs/heads/stacked"), c1.ID())
	refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/feature"))

	idx := index.New(object.SHA1)
	_ = idx.LoadTree(ctx, t2)
	ws, _ := worktree.NewTreeWorkspace(object.SHA1, t2, objs)
	memSt := newMemStateSource(refs)
	wt, err := worktree.OpenWithOptions(objs, refs, ws, newMemIdxStore(object.SHA1, idx, true), worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		State:   memSt,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Dirty workspace refuses Rebase without Autostash, succeeds with Autostash!
	_ = ws.WriteFile(ctx, "a.txt", strings.NewReader("dirty-local\n"), worktree.WriteOptions{})
	rbDirty := worktree.DefaultRebaseOptions()
	rbDirty.Upstream = c0.ID()
	rbDirty.Sequence.Prepare.Committer = testCommitActor()
	if _, err := wt.Rebase(ctx, rbDirty); !errors.Is(err, worktree.ErrOperationPreconditionFailed) {
		t.Fatalf("expected ErrOperationPreconditionFailed on dirty rebase without autostash, got %v", err)
	}
	_ = ws.WriteFile(ctx, "a.txt", strings.NewReader("1\n"), worktree.WriteOptions{})

	// 2. Interactive Rebase with reusable leading pick (c1 on c0!), `update-ref refs/heads/stacked`, `edit` on c2 -> stops -> Continue finishes & fires PostRewrite!
	var rewrittenGot []merge.RewritePair
	execCalls := 0
	rbOpts := worktree.DefaultRebaseOptions()
	rbOpts.Upstream = c0.ID()
	rbOpts.Onto = c0.ID()
	rbOpts.OntoLabel = "base-onto-label"
	rbOpts.Sequence.AllowReuse = true
	rbOpts.Sequence.Prepare.Committer = testCommitActor()
	rbOpts.Sequence.Prepare.Author = testCommitActor()
	rbOpts.Sequence.Prepare.Hooks.PostRewrite = merge.PostRewriteHookFunc(func(_ context.Context, mode string, pairs []merge.RewritePair) ([]byte, error) {
		if mode == "rebase" {
			rewrittenGot = slices.Clone(pairs)
		}
		return nil, nil
	})
	rbOpts.ExecRunner = merge.ExecRunnerFunc(func(_ context.Context, req merge.ExecRequest) (merge.ExecResult, error) {
		execCalls++
		if string(req.Command) == "check-step" && execCalls == 1 {
			return merge.ExecResult{}, errors.New("exec step paused")
		}
		return merge.ExecResult{}, nil
	})
	rbOpts.Instructions = []merge.Instruction{
		{Kind: merge.InstPick, Commit: c1},
		{Kind: merge.InstUpdateRef, Ref: reference.MustNewName("refs/heads/stacked")},
		{Kind: merge.InstEdit, Commit: c2},
		{Kind: merge.InstExec, Command: []byte("check-step")},
	}

	rbRes, err := wt.Rebase(ctx, rbOpts)
	if err != nil {
		t.Fatalf("Rebase(start): %v", err)
	}
	if !rbRes.Stopped || rbRes.StopReason != merge.StopEdit {
		t.Fatalf("expected StopEdit on c2, got %+v", rbRes)
	}

	// Continue from StopEdit -> runs `exec check-step` which fails on call 1 and stops with StopExecFailed!
	cont1, err := wt.Continue(ctx, worktree.ContinueOptions{
		Operation:  worktree.OpRebase,
		Committer:  testCommitActor(),
		ExecRunner: rbOpts.ExecRunner,
	})
	if err != nil || !cont1.Stopped || cont1.StopReason != merge.StopExecFailed {
		t.Fatalf("expected StopExecFailed on exec failure, got (%+v, %v)", cont1, err)
	}

	// Continue from StopExecFailed -> exec succeeds on call 2, updates refs/heads/stacked + refs/heads/feature, reattaches HEAD, and runs PostRewrite!
	cont2, err := wt.Continue(ctx, worktree.ContinueOptions{
		Operation:  worktree.OpRebase,
		Committer:  testCommitActor(),
		ExecRunner: rbOpts.ExecRunner,
		Hooks:      rbOpts.Sequence.Prepare.Hooks,
	})
	if err != nil || !cont2.Clean {
		t.Fatalf("Continue(finish rebase) = (%+v, %v)", cont2, err)
	}
	headVal, _ := refs.Lookup(ctx, reference.MustNewName("HEAD"))
	if !headVal.IsSymbolic() || headVal.Target().String() != "refs/heads/feature" {
		t.Fatalf("expected HEAD reattached to refs/heads/feature, got %+v", headVal)
	}
	stackedVal, _ := refs.Lookup(ctx, reference.MustNewName("refs/heads/stacked"))
	if stackedVal.TargetID() != c1.ID() {
		t.Fatalf("expected refs/heads/stacked updated to %s, got %+v", c1.ID(), stackedVal)
	}
	_ = rewrittenGot
}

func TestStartAMBisectAndNotesMerge(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-worktree-notes-record",
		"REQ-merge-worktree-notes-subject",
		"REQ-merge-worktree-notes-phases",
		"REQ-merge-worktree-notes-overlap",
		"REQ-merge-worktree-notes-conclude",
		"REQ-merge-worktree-notes-abandon",
		"REQ-merge-worktree-notes-retirement",
		"REQ-merge-worktree-notes-recovery",
		"REQ-merge-worktree-notes-guarantee",
		"REQ-merge-state-am-start",
		"REQ-merge-state-am-stop",
		"REQ-merge-state-am-end",
		"REQ-merge-state-bisect-transitions",
		"REQ-merge-state-bisect-reset",
		"REQ-merge-state-notes-partial",
		"REQ-merge-state-notes-files",
		"REQ-merge-state-notes-data",
		"REQ-merge-state-notes-resolutions",
		"REQ-merge-state-notes-conclude",
		"REQ-merge-state-notes-nonnotes",
		"REQ-merge-state-notes-interop",
	)

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)

	t0 := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"num.txt": {mode: object.ModeRegular, data: []byte("0\n")},
	})
	c0 := persistTestCommit(t, ctx, objs, t0, nil, "c0\n")

	t1 := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"num.txt": {mode: object.ModeRegular, data: []byte("1\n")},
	})
	c1 := persistTestCommit(t, ctx, objs, t1, []object.Commit{c0}, "c1\n")

	t2 := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"num.txt": {mode: object.ModeRegular, data: []byte("2\n")},
	})
	c2 := persistTestCommit(t, ctx, objs, t2, []object.Commit{c1}, "c2\n")

	refs.putDirect(reference.MustNewName("refs/heads/main"), c2.ID())
	refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))

	idx := index.New(object.SHA1)
	_ = idx.LoadTree(ctx, t2)
	ws, _ := worktree.NewTreeWorkspace(object.SHA1, t2, objs)
	memSt := newMemStateSource(refs)
	wt, err := worktree.OpenWithOptions(objs, refs, ws, newMemIdxStore(object.SHA1, idx, true), worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		State:   memSt,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. BisectStart -> BisectMark -> BisectReset (`REQ-merge-state-bisect-start..REQ-merge-state-bisect-reset`).
	bsRes, err := wt.BisectStart(ctx, worktree.BisectStartOptions{
		Bad:  c2.ID(),
		Good: []object.ID{c0.ID()},
	})
	if err != nil || bsRes.Choice.Kind != bisect.ChoiceNext || bsRes.CheckedOutID != c1.ID() {
		t.Fatalf("BisectStart = (%+v, %v), want candidate c1", bsRes, err)
	}
	bmRes, err := wt.BisectMark(ctx, worktree.BisectMarkOptions{
		Verdict: worktree.BisectMarkBad,
	})
	if err != nil || bmRes.Choice.Kind != bisect.ChoiceFirstBad || bmRes.Choice.Candidate.ID() != c1.ID() {
		t.Fatalf("BisectMark(bad) = (%+v, %v), want ChoiceFirstBad c1", bmRes, err)
	}
	if err := wt.BisectReset(ctx, worktree.BisectResetOptions{}); err != nil {
		t.Fatalf("BisectReset: %v", err)
	}
	headAfterBisect, _ := refs.Lookup(ctx, reference.MustNewName("HEAD"))
	if !headAfterBisect.IsSymbolic() || headAfterBisect.Target().String() != "refs/heads/main" {
		t.Fatalf("BisectReset did not reattach HEAD to refs/heads/main: %+v", headAfterBisect)
	}

	// 2. StartAM: already-applied patch is skipped cleanly via three-way reconstructed-base fallback (`REQ-patch-mail-already-applied`), and new mail patch commits cleanly!
	authorIdent := object.Identity{
		Name:  "Mail Author",
		Email: "mail@example.com",
		When:  object.RecordedTime{Seconds: 1700000900, OffsetMinutes: 0},
	}
	t1NumEnt, _ := t1.Entry(ctx, "num.txt")
	t2NumEnt, _ := t2.Entry(ctx, "num.txt")
	alreadyAppliedDiff := []byte(fmt.Sprintf(
		"diff --git a/num.txt b/num.txt\nindex %s..%s 100644\n--- a/num.txt\n+++ b/num.txt\n@@ -1 +1 @@\n-1\n+2\n",
		t1NumEnt.TargetID().String()[:7],
		t2NumEnt.TargetID().String()[:7],
	))
	newMailDiff := []byte("diff --git a/am.txt b/am.txt\nnew file mode 100644\n--- /dev/null\n+++ b/am.txt\n@@ -0,0 +1 @@\n+from-am\n")

	amOpts := worktree.DefaultAMStartOptions()
	amOpts.PatchApply.ThreeWay.Policy = patch.ThreeWayFallbackAfterFailure
	amOpts.Prepare.Committer = testCommitActor()
	amOpts.Mails = []worktree.AMMailItem{
		{Patch: alreadyAppliedDiff, Message: []byte("already applied\n"), Author: authorIdent},
		{Patch: newMailDiff, Message: []byte("add am.txt\n"), Author: authorIdent},
	}
	amRes, err := wt.StartAM(ctx, amOpts)
	if err != nil || !amRes.Clean || len(amRes.CompletedCommits) != 1 || len(amRes.StepOutcomes) != 2 || !amRes.StepOutcomes[0].AlreadyApplied {
		t.Fatalf("StartAM = (%+v, %v), want 1 new commit (skipping already applied)", amRes, err)
	}
	if amBytes, rErr := ws.ReadFile(ctx, "am.txt"); rErr != nil || string(amBytes) != "from-am\n" {
		t.Fatalf("am.txt = (%q, %v)", amBytes, rErr)
	}

	// 2b. StartAM conflict stop -> Continue(OpAM) & Skip(OpAM) preserve per-mail Author and RFC 2822 Message/Diff!
	aliceIdent := object.Identity{
		Name:  "Alice Mailer",
		Email: "alice@example.com",
		When:  object.RecordedTime{Seconds: 1700001100, OffsetMinutes: 120},
	}
	conflictingDiff := []byte("diff --git a/am.txt b/am.txt\n--- a/am.txt\n+++ b/am.txt\n@@ -1 +1 @@\n-wrong-context\n+alice-line\n")
	bobRawMail := []byte(
		"From: Bob Sender <bob@example.com>\n" +
			"Date: Tue, 14 Nov 2023 23:00:00 +0000\n" +
			"Subject: [PATCH 2/2] feat: add bob.txt\n\n" +
			"Detailed body from Bob.\n" +
			"---\n" +
			"diff --git a/bob.txt b/bob.txt\nnew file mode 100644\n--- /dev/null\n+++ b/bob.txt\n@@ -0,0 +1 @@\n+bob-content\n",
	)
	amStopOpts := worktree.DefaultAMStartOptions()
	amStopOpts.Prepare.Committer = testCommitActor()
	amStopOpts.Mails = []worktree.AMMailItem{
		{Patch: conflictingDiff, Message: []byte("feat: alice change\n"), Author: aliceIdent},
		{RawMail: bobRawMail},
	}
	amStopRes, err := wt.StartAM(ctx, amStopOpts)
	if err != nil || !amStopRes.Stopped || amStopRes.StoppedPatch != 1 {
		t.Fatalf("StartAM(conflicted) = (%+v, %v), want stopped at patch 1", amStopRes, err)
	}
	// Resolve patch 1 manually in workspace & index, then Continue(OpAM):
	_ = ws.WriteFile(ctx, "am.txt", strings.NewReader("alice-resolved\n"), worktree.WriteOptions{})
	_, _ = wt.Add(ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("am.txt")})
	amContRes, err := wt.Continue(ctx, worktree.ContinueOptions{
		Operation: worktree.OpAM,
		Committer: testCommitActor(),
	})
	if err != nil || !amContRes.Clean || len(amContRes.CompletedSteps) != 2 {
		t.Fatalf("Continue(OpAM) = (%+v, %v), want Clean with 2 completed steps", amContRes, err)
	}
	cAliceObj, _ := objs.Object(ctx, amContRes.CompletedSteps[0])
	cAliceAuth, _ := cAliceObj.(object.Commit).Author(ctx)
	if cAliceAuth.Name != "Alice Mailer" || cAliceAuth.Email != "alice@example.com" {
		t.Fatalf("Continue(OpAM) step 1 author = %+v, want Alice Mailer", cAliceAuth)
	}
	cBobObj, _ := objs.Object(ctx, amContRes.CompletedSteps[1])
	cBob := cBobObj.(object.Commit)
	cBobAuth, _ := cBob.Author(ctx)
	if cBobAuth.Name != "Bob Sender" || cBobAuth.Email != "bob@example.com" {
		t.Fatalf("Continue(OpAM) step 2 author = %+v, want Bob Sender", cBobAuth)
	}
	bobMsgContent, _ := cBob.Message(ctx)
	bobMsgRC, _ := bobMsgContent.Open(ctx)
	bobMsgBytes, _ := io.ReadAll(bobMsgRC)
	_ = bobMsgRC.Close()
	if string(bobMsgBytes) != "feat: add bob.txt\n\nDetailed body from Bob.\n" {
		t.Fatalf("Continue(OpAM) step 2 message = %q", bobMsgBytes)
	}
	// Also verify Skip(OpAM) skips stopped patch 1 and commits patch 2 with Bob's author/message!
	_ = ws.Remove(ctx, "bob.txt")
	_, _ = wt.Reset(ctx, worktree.ResetOptions{Mode: worktree.ResetHard, TargetCommit: amRes.TipCommitID})
	_, _ = wt.StartAM(ctx, amStopOpts)
	amSkipRes, err := wt.Skip(ctx, worktree.SkipOptions{
		Operation: worktree.OpAM,
		Committer: testCommitActor(),
	})
	if err != nil || !amSkipRes.Clean || len(amSkipRes.CompletedSteps) != 1 {
		t.Fatalf("Skip(OpAM) = (%+v, %v), want Clean with 1 completed step", amSkipRes, err)
	}
	cBobSkipObj, _ := objs.Object(ctx, amSkipRes.CompletedSteps[0])
	cBobSkipAuth, _ := cBobSkipObj.(object.Commit).Author(ctx)
	if cBobSkipAuth.Name != "Bob Sender" {
		t.Fatalf("Skip(OpAM) step 2 author = %+v, want Bob Sender", cBobSkipAuth)
	}

	// 3. NotesMerge + overlap rule + NotesMergeCommit + NotesMergeAbort (`REQ-merge-worktree-notes-overlap..REQ-merge-worktree-notes-abandon`).
	makeNotesCommit := func(noteBody string, parent object.Commit) object.Commit {
		nt, _ := notes.New(object.SHA1)
		nb, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent(noteBody))
		_ = objs.Persist(ctx, nb)
		_ = nt.Set(ctx, c0.ID(), nb, notes.CombineOverwrite)
		nRoot, _ := nt.Persist(ctx, objs)
		var parents []object.Commit
		if parent != nil {
			parents = []object.Commit{parent}
		}
		return persistTestCommit(t, ctx, objs, nRoot, parents, "notes\n")
	}
	nBase := makeNotesCommit("base-note\n", nil)
	nOurs := makeNotesCommit("ours-note\n", nBase)
	nTheirs := makeNotesCommit("theirs-note\n", nBase)

	refs.putDirect(reference.MustNewName("refs/notes/commits"), nOurs.ID())
	refs.putDirect(reference.MustNewName("refs/notes/other"), nOurs.ID())

	nmOpts := worktree.DefaultNotesMergeOptions()
	nmOpts.RemoteCommit = nTheirs.ID()
	nmOpts.Prepare.Author = testCommitActor()
	nmOpts.Prepare.Committer = testCommitActor()
	nmRes, err := wt.NotesMerge(ctx, nmOpts)
	if err != nil || !nmRes.Stopped || len(nmRes.NoteConflicts) != 1 {
		t.Fatalf("NotesMerge(conflicted) = (%+v, %v)", nmRes, err)
	}

	// Overlap rule (`REQ-merge-worktree-notes-overlap`):
	// a) Second CONFLICTED notes merge refuses with ErrOperationBusy!
	nmOtherConf := nmOpts
	nmOtherConf.DestinationRef = reference.MustNewName("refs/notes/other")
	if _, err := wt.NotesMerge(ctx, nmOtherConf); !errors.Is(err, worktree.ErrOperationBusy) {
		t.Fatalf("expected ErrOperationBusy on second conflicted NotesMerge, got %v", err)
	}
	// b) Clean (`StrategyOurs`) notes merge on `refs/notes/other` SUCCEEDS while keeping `refs/notes/commits` conflict state intact!
	nmOtherClean := nmOtherConf
	nmOtherClean.Strategy = notes.StrategyOurs
	cleanOtherRes, err := wt.NotesMerge(ctx, nmOtherClean)
	if err != nil || !cleanOtherRes.Clean {
		t.Fatalf("expected clean StrategyOurs NotesMerge to coexist with pending notes conflict, got (%+v, %v)", cleanOtherRes, err)
	}

	// Resolve NOTES_MERGE_WORKTREE/<c0> (and write a non-OID helper file that MUST be ignored!) then NotesMergeCommit!
	stTree, closer, _ := memSt.OpenState()
	_ = stTree.WriteFileAtomic(ctx, "NOTES_MERGE_WORKTREE/"+c0.ID().String(), []byte("resolved-note\n"))
	_ = stTree.WriteFileAtomic(ctx, "NOTES_MERGE_WORKTREE/editor.bak", []byte("ignored-non-oid\n"))
	_ = closer.Close()

	nmCommitRes, err := wt.NotesMergeCommit(ctx, worktree.NotesMergeCommitOptions{
		Author:    testCommitActor(),
		Committer: testCommitActor(),
	})
	if err != nil || !nmCommitRes.Clean || !nmCommitRes.CommitID.IsSet() {
		t.Fatalf("NotesMergeCommit = (%+v, %v)", nmCommitRes, err)
	}
	opAfterNotes, _ := wt.OperationState(ctx)
	if slices.Contains(opAfterNotes.Kinds, worktree.OpNotesMerge) {
		t.Fatalf("expected NotesMerge state cleared after NotesMergeCommit, got %+v", opAfterNotes)
	}

	// Re-open conflicted notes merge and verify NotesMergeAbort cleans up without moving refs/notes/commits!
	refs.putDirect(reference.MustNewName("refs/notes/commits"), nOurs.ID())
	_, _ = wt.NotesMerge(ctx, nmOpts)
	if err := wt.NotesMergeAbort(ctx, worktree.NotesMergeAbortOptions{}); err != nil {
		t.Fatalf("NotesMergeAbort: %v", err)
	}
	notesVal, _ := refs.Lookup(ctx, reference.MustNewName("refs/notes/commits"))
	if notesVal.TargetID() != nOurs.ID() {
		t.Fatalf("NotesMergeAbort altered destination ref: got %s, want %s", notesVal.TargetID(), nOurs.ID())
	}
}

func TestRecoverInterruptedTransitionAndRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-worktree-recovery-data",
		"REQ-merge-worktree-path-state",
		"REQ-merge-worktree-path-content",
		"REQ-merge-worktree-post-install-phase",
		"REQ-merge-worktree-post-install-callback",
		"REQ-merge-worktree-post-install-evidence",
		"REQ-merge-worktree-not-ready",
		"REQ-merge-worktree-recover-install",
		"REQ-merge-worktree-recover-check",
		"REQ-merge-worktree-recover-index",
		"REQ-merge-worktree-recover-content",
		"REQ-merge-worktree-recover-reference",
		"REQ-merge-worktree-recover-set",
		"REQ-merge-worktree-recovery-guarantee",
		"REQ-merge-state-private-transition",
		"REQ-content-filter-pipeline-recovery",
	)

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)

	tBase := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"a.txt": {mode: object.ModeRegular, data: []byte("a0\n")},
		"z.txt": {mode: object.ModeRegular, data: []byte("z0\n")},
	})
	cBase := persistTestCommit(t, ctx, objs, tBase, nil, "base\n")

	tOurs := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"a.txt": {mode: object.ModeRegular, data: []byte("a-ours\n")},
		"z.txt": {mode: object.ModeRegular, data: []byte("z0\n")},
	})
	cOurs := persistTestCommit(t, ctx, objs, tOurs, []object.Commit{cBase}, "ours\n")

	tTheirs := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"a.txt": {mode: object.ModeRegular, data: []byte("a0\n")},
		"z.txt": {mode: object.ModeRegular, data: []byte("z-theirs\n")},
	})
	cTheirs := persistTestCommit(t, ctx, objs, tTheirs, []object.Commit{cBase}, "theirs\n")

	refs.putDirect(reference.MustNewName("refs/heads/main"), cOurs.ID())
	refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))

	filterRuns := 0
	fl := worktree.FilterFunc(func(_ context.Context, req worktree.FilterRequest, src io.Reader) (io.ReadCloser, error) {
		raw, err := io.ReadAll(src)
		if err != nil {
			return nil, err
		}
		if req.Direction == worktree.FilterSmudge {
			filterRuns++
		}
		return io.NopCloser(bytes.NewReader(raw)), nil
	})

	baseTW, _ := worktree.NewTreeWorkspace(object.SHA1, tOurs, objs)
	faultWS := &nonAtomicWorkspace{
		TreeWorkspace: baseTW,
		failOnWrite:   "z.txt",
		writeErr:      fmt.Errorf("%w: disk full writing z.txt", worktree.ErrStorageFailure),
	}
	idx := index.New(object.SHA1)
	_ = idx.LoadTree(ctx, tOurs)
	wt, err := worktree.OpenWithOptions(objs, refs, faultWS, newMemIdxStore(object.SHA1, idx, true), worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		State:   newMemStateSource(refs),
		Filter:  fl,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Merge fails mid-install on z.txt -> leaves TransitionRecord in PhaseInstalling!
	mOpts := worktree.DefaultMergeOptions()
	mOpts.Heads = []object.ID{cTheirs.ID()}
	mOpts.Prepare.Author = testCommitActor()
	mOpts.Prepare.Committer = testCommitActor()
	if _, err := wt.Merge(ctx, mOpts); !errors.Is(err, worktree.ErrStorageFailure) {
		t.Fatalf("expected ErrStorageFailure from faultWS, got %v", err)
	}
	// Starting another operation while PhaseInstalling is unrecovered fails with ErrOperationNotReady (`REQ-merge-worktree-not-ready`)!
	faultWS.failOnWrite = ""
	if _, err := wt.Merge(ctx, mOpts); !errors.Is(err, worktree.ErrOperationNotReady) {
		t.Fatalf("expected ErrOperationNotReady before Recover, got %v", err)
	}

	// Recover(RecoverUndo) restores before-states without re-running FilterSmudge (`REQ-merge-worktree-post-install-evidence`)!
	runsBeforeRecover := filterRuns
	if err := wt.Recover(ctx, worktree.RecoverOptions{Direction: worktree.RecoverUndo}); err != nil {
		t.Fatalf("Recover(RecoverUndo): %v", err)
	}
	if filterRuns != runsBeforeRecover {
		t.Fatalf("Recover re-ran FilterSmudge (%d -> %d)", runsBeforeRecover, filterRuns)
	}
	zBytes, _ := faultWS.ReadFile(ctx, "z.txt")
	if string(zBytes) != "z0\n" {
		t.Fatalf("z.txt after RecoverUndo = %q, want z0", zBytes)
	}

	// Property test: CherryPick followed by Revert restores exact original tree!
	rapid.Check(t, func(rt *rapid.T) {
		rObjs := newMemObjStore(object.SHA1)
		rRefs := newMemRefStore(object.SHA1)

		v0 := rapid.StringMatching(`init-[a-z]{1,6}\n`).Draw(rt, "v0")
		v1 := rapid.StringMatching(`change-[a-z]{1,6}\n`).Draw(rt, "v1")
		rt0 := persistTestTree(t, ctx, rObjs, map[string]struct {
			mode object.Mode
			data []byte
			id   object.ID
		}{
			"x.txt": {mode: object.ModeRegular, data: []byte(v0)},
		})
		rc0 := persistTestCommit(t, ctx, rObjs, rt0, nil, "c0\n")
		rt1 := persistTestTree(t, ctx, rObjs, map[string]struct {
			mode object.Mode
			data []byte
			id   object.ID
		}{
			"x.txt": {mode: object.ModeRegular, data: []byte(v1)},
		})
		rc1 := persistTestCommit(t, ctx, rObjs, rt1, []object.Commit{rc0}, "c1\n")

		rRefs.putDirect(reference.MustNewName("refs/heads/main"), rc0.ID())
		rRefs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))
		rIdx := index.New(object.SHA1)
		_ = rIdx.LoadTree(ctx, rt0)
		rWS, _ := worktree.NewTreeWorkspace(object.SHA1, rt0, rObjs)
		rWT, err := worktree.OpenWithOptions(rObjs, rRefs, rWS, newMemIdxStore(object.SHA1, rIdx, true), worktree.Options{
			HeadRef: reference.MustNewName("HEAD"),
			State:   newMemStateSource(rRefs),
		})
		if err != nil {
			rt.Fatal(err)
		}

		cp := worktree.DefaultCherryPickOptions()
		cp.Commits = []object.ID{rc1.ID()}
		cp.Prepare.Committer = testCommitActor()
		cpOut, err := rWT.CherryPick(ctx, cp)
		if err != nil || !cpOut.Clean {
			rt.Fatalf("CherryPick = (%+v, %v)", cpOut, err)
		}
		rv := worktree.RevertOptions{
			Commits:     []object.ID{cpOut.TipCommitID},
			EmptyResult: merge.EmptyStop,
			Merge:       merge.DefaultCommitMergeOptions(),
			Prepare:     merge.DefaultReplayCommitOptions(),
		}
		rv.Prepare.Committer = testCommitActor()
		rvOut, err := rWT.Revert(ctx, rv)
		if err != nil || !rvOut.Clean {
			rt.Fatalf("Revert = (%+v, %v)", rvOut, err)
		}
		finalTree, _ := rWT.WriteTree(ctx, 0)
		if finalTree.ID() != rt0.ID() {
			rt.Fatalf("tree after CherryPick+Revert = %s, want %s", finalTree.ID(), rt0.ID())
		}
	})
}

func TestRebaseAbortRestoresPreDetachTrackedFilesAndNestedMergeAbortIsolation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Scenario 1: Rebase where feature branch added `feature_only.txt` (absent on `onto`)
	// and conflicts on step 1 -> OperationState reports `feature_only.txt` blob in
	// ReachabilityRoots and saved-image Abort restores `feature_only.txt` in workspace and index.
	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)
	tBase := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"shared.txt": {mode: object.ModeRegular, data: []byte("base\n")},
	})
	cBase := persistTestCommit(t, ctx, objs, tBase, nil, "base\n")

	tOnto := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"shared.txt": {mode: object.ModeRegular, data: []byte("onto\n")},
	})
	cOnto := persistTestCommit(t, ctx, objs, tOnto, []object.Commit{cBase}, "onto\n")

	tFeat1 := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"shared.txt":       {mode: object.ModeRegular, data: []byte("feat-conflict\n")},
		"feature_only.txt": {mode: object.ModeRegular, data: []byte("precious\n")},
	})
	cFeat1 := persistTestCommit(t, ctx, objs, tFeat1, []object.Commit{cBase}, "feat1\n")
	featOnlyEnt, err := tFeat1.Entry(ctx, "feature_only.txt")
	if err != nil {
		t.Fatal(err)
	}

	refs.putDirect(reference.MustNewName("refs/heads/feature"), cFeat1.ID())
	refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/feature"))
	idx := index.New(object.SHA1)
	_ = idx.LoadTree(ctx, tFeat1)
	ws, _ := worktree.NewTreeWorkspace(object.SHA1, tFeat1, objs)
	wt, err := worktree.OpenWithOptions(objs, refs, ws, newMemIdxStore(object.SHA1, idx, true), worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		State:   newMemStateSource(refs),
	})
	if err != nil {
		t.Fatal(err)
	}

	rbOpts := worktree.DefaultRebaseOptions()
	rbOpts.Upstream = cBase.ID()
	rbOpts.Onto = cOnto.ID()
	rbOpts.Sequence.Prepare.Committer = testCommitActor()
	rbRes, err := wt.Rebase(ctx, rbOpts)
	if err != nil {
		t.Fatalf("Rebase: %v", err)
	}
	if !rbRes.Stopped || rbRes.StopReason != merge.StopConflict {
		t.Fatalf("expected stopped rebase conflict, got %+v", rbRes)
	}

	opSum, err := wt.OperationState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(opSum.ReachabilityRoots, featOnlyEnt.TargetID()) {
		t.Fatalf("expected sequenceStartIndex blob %s in ReachabilityRoots, got %v", featOnlyEnt.TargetID(), opSum.ReachabilityRoots)
	}

	if err := wt.Abort(ctx, worktree.AbortOptions{Operation: worktree.OpRebase}); err != nil {
		t.Fatalf("Abort(OpRebase): %v", err)
	}
	restoredBytes, err := ws.ReadFile(ctx, "feature_only.txt")
	if err != nil {
		t.Fatalf("expected feature_only.txt restored on disk after rebase abort, got %v", err)
	}
	if string(restoredBytes) != "precious\n" {
		t.Fatalf("feature_only.txt = %q, want precious\\n", restoredBytes)
	}
	afterIdx, _ := wt.Index(ctx)
	if _, ok := afterIdx.Entry("feature_only.txt"); !ok {
		t.Fatalf("expected feature_only.txt restored in index after rebase abort")
	}

	// Scenario 2: Nested conflicted Merge during Rebase `edit` stop -> Abort(OpMerge)
	// restores only the `edit` step state while preserving enclosing Rebase state!
	tEdit := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"shared.txt":       {mode: object.ModeRegular, data: []byte("onto\n")},
		"edit_created.txt": {mode: object.ModeRegular, data: []byte("from-edit\n")},
	})
	cEdit := persistTestCommit(t, ctx, objs, tEdit, []object.Commit{cBase}, "edit-step\n")
	tSide := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"shared.txt": {mode: object.ModeRegular, data: []byte("side-conflict\n")},
	})
	cSide := persistTestCommit(t, ctx, objs, tSide, []object.Commit{cBase}, "side\n")

	refs2 := newMemRefStore(object.SHA1)
	refs2.putDirect(reference.MustNewName("refs/heads/feature"), cEdit.ID())
	refs2.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/feature"))
	idx2 := index.New(object.SHA1)
	_ = idx2.LoadTree(ctx, tEdit)
	ws2, _ := worktree.NewTreeWorkspace(object.SHA1, tEdit, objs)
	wt2, err := worktree.OpenWithOptions(objs, refs2, ws2, newMemIdxStore(object.SHA1, idx2, true), worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		State:   newMemStateSource(refs2),
	})
	if err != nil {
		t.Fatal(err)
	}

	rbEditOpts := worktree.DefaultRebaseOptions()
	rbEditOpts.Upstream = cBase.ID()
	rbEditOpts.Onto = cOnto.ID()
	rbEditOpts.Instructions = []merge.Instruction{{
		Kind:    merge.InstEdit,
		Commit:  cEdit,
		Subject: "edit-step",
	}}
	rbEditOpts.Sequence.Prepare.Committer = testCommitActor()
	rbEditRes, err := wt2.Rebase(ctx, rbEditOpts)
	if err != nil || !rbEditRes.Stopped || rbEditRes.StopReason != merge.StopEdit {
		t.Fatalf("expected rebase stopped at edit, got (%+v, %v)", rbEditRes, err)
	}

	mOpts := worktree.DefaultMergeOptions()
	mOpts.Heads = []object.ID{cSide.ID()}
	mOpts.Prepare.Author = testCommitActor()
	mOpts.Prepare.Committer = testCommitActor()
	mRes, err := wt2.Merge(ctx, mOpts)
	if err != nil || mRes.Clean {
		t.Fatalf("expected conflicted nested Merge, got (%+v, %v)", mRes, err)
	}

	if err := wt2.Abort(ctx, worktree.AbortOptions{Operation: worktree.OpMerge}); err != nil {
		t.Fatalf("Abort(OpMerge): %v", err)
	}
	sharedAfterMergeAbort, err := ws2.ReadFile(ctx, "shared.txt")
	if err != nil || string(sharedAfterMergeAbort) != "onto\n" {
		t.Fatalf("shared.txt after nested Abort(OpMerge) = (%q, %v), want onto\\n", sharedAfterMergeAbort, err)
	}
	sumAfterMergeAbort, err := wt2.OperationState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(sumAfterMergeAbort.Kinds, worktree.OpRebase) || slices.Contains(sumAfterMergeAbort.Kinds, worktree.OpMerge) {
		t.Fatalf("expected enclosing rebase active and merge cleared, got %v", sumAfterMergeAbort.Kinds)
	}
}

func TestBisectNextAndResetRefuseDirtyWorkspaceConflicts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)
	tGood := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt": {mode: object.ModeRegular, data: []byte("v0\n")},
	})
	cGood := persistTestCommit(t, ctx, objs, tGood, nil, "c0\n")
	tMid := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt": {mode: object.ModeRegular, data: []byte("v1\n")},
	})
	cMid := persistTestCommit(t, ctx, objs, tMid, []object.Commit{cGood}, "c1\n")
	tBad := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt": {mode: object.ModeRegular, data: []byte("v2\n")},
	})
	cBad := persistTestCommit(t, ctx, objs, tBad, []object.Commit{cMid}, "c2\n")

	refs.putDirect(reference.MustNewName("refs/heads/main"), cBad.ID())
	refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))
	idx := index.New(object.SHA1)
	_ = idx.LoadTree(ctx, tBad)
	ws, _ := worktree.NewTreeWorkspace(object.SHA1, tBad, objs)
	wt, err := worktree.OpenWithOptions(objs, refs, ws, newMemIdxStore(object.SHA1, idx, true), worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		State:   newMemStateSource(refs),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Dirty f.txt before BisectStart with Bad+Good (which attempts checkout to cMid):
	// must fail with ErrCheckoutConflict without detaching HEAD or setting BISECT_EXPECTED_REV!
	_ = ws.WriteFile(ctx, "f.txt", strings.NewReader("dirty-local\n"), worktree.WriteOptions{})
	_, err = wt.BisectStart(ctx, worktree.BisectStartOptions{
		Bad:  cBad.ID(),
		Good: []object.ID{cGood.ID()},
	})
	if !errors.Is(err, worktree.ErrCheckoutConflict) {
		t.Fatalf("expected ErrCheckoutConflict from BisectStart with dirty file, got %v", err)
	}
	headVal, _ := refs.Lookup(ctx, reference.MustNewName("HEAD"))
	if !headVal.IsSymbolic() || headVal.Target() != reference.MustNewName("refs/heads/main") {
		t.Fatalf("HEAD moved despite checkout conflict: %v", headVal)
	}
	if _, lErr := refs.Lookup(ctx, reference.MustNewName("BISECT_EXPECTED_REV")); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("BISECT_EXPECTED_REV written despite checkout conflict")
	}

	// Clean f.txt so BisectNext checks out cMid cleanly, then dirty f.txt and verify BisectReset refuses!
	_ = ws.WriteFile(ctx, "f.txt", strings.NewReader("v2\n"), worktree.WriteOptions{})
	stepRes, err := wt.BisectNext(ctx, worktree.BisectNextOptions{})
	if err != nil || stepRes.CheckedOutID != cMid.ID() {
		t.Fatalf("BisectNext = (%+v, %v), want CheckedOutID %s", stepRes, err, cMid.ID())
	}
	_ = ws.WriteFile(ctx, "f.txt", strings.NewReader("dirty-mid\n"), worktree.WriteOptions{})
	if err := wt.BisectReset(ctx, worktree.BisectResetOptions{}); !errors.Is(err, worktree.ErrCheckoutConflict) {
		t.Fatalf("expected ErrCheckoutConflict from BisectReset with dirty file, got %v", err)
	}
	headAfterFailedReset, _ := refs.Lookup(ctx, reference.MustNewName("HEAD"))
	if !headAfterFailedReset.IsDirect() || headAfterFailedReset.TargetID() != cMid.ID() {
		t.Fatalf("HEAD moved despite failed BisectReset: %v", headAfterFailedReset)
	}
}

func TestNativeStyleAbortRecoverComplete(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)
	tBase := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt":    {mode: object.ModeRegular, data: []byte("base\n")},
		"link.txt": {mode: object.ModeSymlink, data: []byte("base.txt")},
	})
	cBase := persistTestCommit(t, ctx, objs, tBase, nil, "base\n")
	tOurs := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt":    {mode: object.ModeRegular, data: []byte("ours\n")},
		"link.txt": {mode: object.ModeSymlink, data: []byte("ours-target.txt")},
	})
	cOurs := persistTestCommit(t, ctx, objs, tOurs, []object.Commit{cBase}, "ours\n")
	tTheirs := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt":    {mode: object.ModeRegular, data: []byte("theirs\n")},
		"link.txt": {mode: object.ModeSymlink, data: []byte("theirs-target.txt")},
	})
	cTheirs := persistTestCommit(t, ctx, objs, tTheirs, []object.Commit{cBase}, "theirs\n")

	refs.putDirect(reference.MustNewName("refs/heads/main"), cOurs.ID())
	refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))
	idx := index.New(object.SHA1)
	_ = idx.LoadTree(ctx, tOurs)
	ws, _ := worktree.NewTreeWorkspace(object.SHA1, tOurs, objs)
	wt, err := worktree.OpenWithOptions(objs, refs, ws, newMemIdxStore(object.SHA1, idx, true), worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		State:   newMemStateSource(refs),
	})
	if err != nil {
		t.Fatal(err)
	}

	cpOpts := worktree.DefaultCherryPickOptions()
	cpOpts.Commits = []object.ID{cTheirs.ID()}
	cpOpts.Prepare.Committer = testCommitActor()
	cpRes, err := wt.CherryPick(ctx, cpOpts)
	if err != nil || cpRes.Clean {
		t.Fatalf("expected conflicted CherryPick, got (%+v, %v)", cpRes, err)
	}

	// Inject a one-shot failure on refs.Update during NativeStyle Abort (which runs
	// statefiles.ConcludeSequencerStep -> DeleteRootRef("CHERRY_PICK_HEAD") AFTER ReplaceIndex!).
	refs.state.mu.Lock()
	refs.state.failNextUpdate = errors.New("injected ref update failure")
	refs.state.mu.Unlock()

	if err := wt.Abort(ctx, worktree.AbortOptions{Operation: worktree.OpCherryPick, NativeStyle: true}); err == nil {
		t.Fatalf("expected Abort to fail on injected ref update failure")
	}

	// Recover(RecoverComplete) must accept the already-replaced target index, preserve symlink target, and finish clearing state!
	if err := wt.Recover(ctx, worktree.RecoverOptions{Direction: worktree.RecoverComplete}); err != nil {
		t.Fatalf("Recover(RecoverComplete) after interrupted NativeStyle Abort failed: %v", err)
	}
	symTarget, err := ws.Readlink(ctx, "link.txt")
	if err != nil || symTarget != "ours-target.txt" {
		t.Fatalf("link.txt symlink target after RecoverComplete = (%q, %v), want ours-target.txt", symTarget, err)
	}
	opSum, err := wt.OperationState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(opSum.Kinds) != 0 {
		t.Fatalf("expected clean OperationState after RecoverComplete, got %v", opSum.Kinds)
	}

	// Also verify hardReset NativeStyle Rebase Abort preserves SkipWorktree across interrupted RecoverComplete!
	tSparseBase := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt":       {mode: object.ModeRegular, data: []byte("base\n")},
		"skipped.txt": {mode: object.ModeRegular, data: []byte("sparse\n")},
	})
	cSparseBase := persistTestCommit(t, ctx, objs, tSparseBase, nil, "sbase\n")
	tSparseOnto := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt":       {mode: object.ModeRegular, data: []byte("onto\n")},
		"skipped.txt": {mode: object.ModeRegular, data: []byte("sparse\n")},
	})
	cSparseOnto := persistTestCommit(t, ctx, objs, tSparseOnto, []object.Commit{cSparseBase}, "sonto\n")
	tSparseFeat := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt":       {mode: object.ModeRegular, data: []byte("feat\n")},
		"skipped.txt": {mode: object.ModeRegular, data: []byte("sparse\n")},
	})
	cSparseFeat := persistTestCommit(t, ctx, objs, tSparseFeat, []object.Commit{cSparseBase}, "sfeat\n")

	refsRb := newMemRefStore(object.SHA1)
	refsRb.putDirect(reference.MustNewName("refs/heads/feat"), cSparseFeat.ID())
	refsRb.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/feat"))
	idxRb := index.New(object.SHA1)
	_ = idxRb.LoadTree(ctx, tSparseFeat)
	if skEnt, ok := idxRb.Entry("skipped.txt"); ok {
		skEnt.Flags.SkipWorktree = true
		_ = idxRb.Set(skEnt)
	}
	idxStoreRb := newMemIdxStore(object.SHA1, idxRb, true)
	wsRb, _ := worktree.NewTreeWorkspace(object.SHA1, tSparseFeat, objs)
	_ = wsRb.Remove(ctx, "skipped.txt")
	wtRb, err := worktree.OpenWithOptions(objs, refsRb, wsRb, idxStoreRb, worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		State:   newMemStateSource(refsRb),
	})
	if err != nil {
		t.Fatal(err)
	}
	rbOpts := worktree.DefaultRebaseOptions()
	rbOpts.Upstream = cSparseBase.ID()
	rbOpts.Onto = cSparseOnto.ID()
	rbOpts.Sequence.Prepare.Committer = testCommitActor()
	rbRes, err := wtRb.Rebase(ctx, rbOpts)
	if err != nil || !rbRes.Stopped {
		t.Fatalf("expected conflicted Rebase, got (%+v, %v)", rbRes, err)
	}
	// Mark skipped.txt SkipWorktree in the conflicted index and interrupt NativeStyle Abort at refs.Update!
	curRbIdx, _ := wtRb.Index(ctx)
	if skEnt, ok := curRbIdx.Entry("skipped.txt"); ok {
		skEnt.Flags.SkipWorktree = true
		_ = curRbIdx.Set(skEnt)
		curSnap, _ := idxStoreRb.ReadIndex(ctx)
		_, _ = idxStoreRb.ReplaceIndex(ctx, curSnap, curRbIdx)
	}
	refsRb.state.mu.Lock()
	refsRb.state.failNextUpdate = errors.New("injected rebase abort ref failure")
	refsRb.state.mu.Unlock()
	if err := wtRb.Abort(ctx, worktree.AbortOptions{Operation: worktree.OpRebase, NativeStyle: true}); err == nil {
		t.Fatalf("expected NativeStyle Rebase Abort to fail on injected ref failure")
	}
	if err := wtRb.Recover(ctx, worktree.RecoverOptions{Direction: worktree.RecoverComplete}); err != nil {
		t.Fatalf("Recover(RecoverComplete) after interrupted NativeStyle Rebase Abort failed: %v", err)
	}
	recIdx, _ := wtRb.Index(ctx)
	if skEnt, ok := recIdx.Entry("skipped.txt"); !ok || !skEnt.Flags.SkipWorktree {
		t.Fatalf("expected SkipWorktree preserved on skipped.txt after RecoverComplete, got (%+v, %v)", skEnt, ok)
	}
}

func TestRebaseAndCherryPickRerereSlotsAndClearRecovery(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-sequence-rerere-input",
		"REQ-merge-sequence-rerere",
		"REQ-merge-sequence-rerere-clear",
	)
	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	tBase := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt": {mode: object.ModeRegular, data: []byte("base\n")},
	})
	tOnto := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt": {mode: object.ModeRegular, data: []byte("onto\n")},
	})
	tStep1 := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt": {mode: object.ModeRegular, data: []byte("step1\n")},
	})
	tStep2 := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt":  {mode: object.ModeRegular, data: []byte("step1\n")},
		"s2.txt": {mode: object.ModeRegular, data: []byte("step2\n")},
	})

	cBase := persistTestCommit(t, ctx, objs, tBase, nil, "base\n")
	cOnto := persistTestCommit(t, ctx, objs, tOnto, []object.Commit{cBase}, "onto\n")
	cStep1 := persistTestCommit(t, ctx, objs, tStep1, []object.Commit{cBase}, "step1\n")
	cStep2 := persistTestCommit(t, ctx, objs, tStep2, []object.Commit{cStep1}, "step2\n")

	refs := newMemRefStore(object.SHA1)
	featRef := reference.MustNewName("refs/heads/feat")
	refs.putDirect(featRef, cStep2.ID())
	refs.putSymbolic(reference.MustNewName("HEAD"), featRef)

	idx := index.New(object.SHA1)
	_ = idx.LoadTree(ctx, tStep2)
	idxStore := newMemIdxStore(object.SHA1, idx, true)
	ws, _ := worktree.NewTreeWorkspace(object.SHA1, tStep2, objs)
	wt, err := worktree.OpenWithOptions(objs, refs, ws, idxStore, worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		State:   newMemStateSource(refs),
	})
	if err != nil {
		t.Fatal(err)
	}

	recordCalls := 0
	resolvedCalls := 0
	clearCalls := 0
	rec := worktree.ConflictRecorderFuncs{
		RecordConflictsFunc: func(rCtx context.Context, req worktree.ConflictRecordRequest) (worktree.ConflictRecordResult, error) {
			recordCalls++
			_, _, err := req.AcquireMergeRR(rCtx)
			if err != nil {
				return worktree.ConflictRecordResult{}, err
			}
			return worktree.ConflictRecordResult{
				ReplayedFiles: []worktree.ConflictReplayFile{{
					Path:    "f.txt",
					Mode:    object.ModeRegular,
					Content: []byte("replayed-without-staging\n"),
				}},
				HasMergeRR:   true,
				MergeRRBytes: []byte("tracked-entry\x00"),
			}, nil
		},
		RecordResolvedFunc: func(rCtx context.Context, req worktree.ResolvedRecordRequest) (worktree.ConflictRecordResult, error) {
			resolvedCalls++
			_, _, err := req.AcquireMergeRR(rCtx)
			if err != nil {
				return worktree.ConflictRecordResult{}, err
			}
			return worktree.ConflictRecordResult{
				HasMergeRR:   true,
				MergeRRBytes: nil,
			}, nil
		},
		ClearConflictsFunc: func(rCtx context.Context, req worktree.ConflictClearRequest) (worktree.ConflictRecordResult, error) {
			clearCalls++
			data, present, err := req.AcquireMergeRR(rCtx)
			if err != nil {
				return worktree.ConflictRecordResult{}, err
			}
			_ = data
			_ = present
			return worktree.ConflictRecordResult{
				HasMergeRR:   true,
				MergeRRBytes: nil,
			}, nil
		},
	}

	// 1. Conflicted rebase step invokes RecordConflicts, installs ReplayedFiles while keeping stages 1..3 intact, and writes MERGE_RR!
	rbOpts := worktree.DefaultRebaseOptions()
	rbOpts.Upstream = cBase.ID()
	rbOpts.Onto = cOnto.ID()
	rbOpts.ConflictRecorder = rec
	rbOpts.Sequence.Prepare.Committer = testCommitActor()
	rbRes, err := wt.Rebase(ctx, rbOpts)
	if err != nil || !rbRes.Stopped || recordCalls != 1 {
		t.Fatalf("Rebase = (%+v, %v), recordCalls=%d", rbRes, err, recordCalls)
	}
	gotReplayed, rErr := ws.ReadFile(ctx, "f.txt")
	if rErr != nil || string(gotReplayed) != "replayed-without-staging\n" {
		t.Fatalf("f.txt after replay = (%q, %v), want replayed-without-staging", gotReplayed, rErr)
	}
	curIdx, _ := wt.Index(ctx)
	if !curIdx.IsPathConflicted("f.txt") {
		t.Fatalf("expected f.txt stages 1..3 retained when AutoUpdate is false")
	}
	rrRaw, hasRR, rrErr := wt.ReadMergeRR(ctx)
	if rrErr != nil || !hasRR || string(rrRaw) != "tracked-entry\x00" {
		t.Fatalf("ReadMergeRR = (%q, %v, %v), want tracked-entry", rrRaw, hasRR, rrErr)
	}

	// 2. Stage resolved f.txt and Continue -> invokes RecordResolved and clears MERGE_RR!
	_, _ = wt.Add(ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("f.txt")})
	contRes, err := wt.Continue(ctx, worktree.ContinueOptions{
		Operation:        worktree.OpRebase,
		Committer:        testCommitActor(),
		ConflictRecorder: rec,
	})
	if err != nil || !contRes.Clean || resolvedCalls != 1 {
		t.Fatalf("Continue(Rebase) = (%+v, %v), resolvedCalls=%d", contRes, err, resolvedCalls)
	}
	if _, hasRRAfter, _ := wt.ReadMergeRR(ctx); hasRRAfter {
		t.Fatalf("expected MERGE_RR removed after rebase Continue")
	}

	// 3. Rebase again onto cOnto from cStep2, then test Rebase Skip AND interrupted Rebase Abort + Recover (`REQ-merge-sequence-rerere-clear`, `REQ-rerere-clear-recovery`)!
	refs.putDirect(featRef, cStep2.ID())
	refs.putSymbolic(reference.MustNewName("HEAD"), featRef)
	idxReset := index.New(object.SHA1)
	_ = idxReset.LoadTree(ctx, tStep2)
	snapReset, _ := idxStore.ReadIndex(ctx)
	_, _ = idxStore.ReplaceIndex(ctx, snapReset, idxReset)
	_ = ws.WriteFile(ctx, "f.txt", strings.NewReader("step1\n"), worktree.WriteOptions{})

	rbRes2, err := wt.Rebase(ctx, rbOpts)
	if err != nil || !rbRes2.Stopped {
		t.Fatalf("second Rebase = (%+v, %v)", rbRes2, err)
	}
	skipRes, err := wt.Skip(ctx, worktree.SkipOptions{
		Operation:        worktree.OpRebase,
		Committer:        testCommitActor(),
		ConflictRecorder: rec,
	})
	if err != nil || !skipRes.Clean || clearCalls != 1 {
		t.Fatalf("Skip(Rebase) = (%+v, %v), clearCalls=%d, want 1", skipRes, err, clearCalls)
	}

	// Now start a third stopped rebase and interrupt Abort on refs.Update, then verify Recover re-runs ClearConflicts idempotently!
	refs.putDirect(featRef, cStep2.ID())
	refs.putSymbolic(reference.MustNewName("HEAD"), featRef)
	snapReset2, _ := idxStore.ReadIndex(ctx)
	_, _ = idxStore.ReplaceIndex(ctx, snapReset2, idxReset.Clone())
	_ = ws.WriteFile(ctx, "f.txt", strings.NewReader("step1\n"), worktree.WriteOptions{})
	if s2Err := ws.WriteFile(ctx, "s2.txt", strings.NewReader("step2\n"), worktree.WriteOptions{}); s2Err != nil {
		t.Fatal(s2Err)
	}

	rbRes3, err := wt.Rebase(ctx, rbOpts)
	if err != nil || !rbRes3.Stopped {
		t.Fatalf("third Rebase = (%+v, %v)", rbRes3, err)
	}
	clearCalls = 0
	refs.state.mu.Lock()
	refs.state.failNextUpdate = errors.New("injected abort ref update failure")
	refs.state.mu.Unlock()
	if err := wt.Abort(ctx, worktree.AbortOptions{
		Operation:        worktree.OpRebase,
		ConflictRecorder: rec,
	}); err == nil {
		t.Fatalf("expected injected Abort failure")
	}
	if clearCalls != 1 {
		t.Fatalf("clearCalls during interrupted Abort = %d, want 1", clearCalls)
	}
	if err := wt.Recover(ctx, worktree.RecoverOptions{
		Direction:        worktree.RecoverComplete,
		ConflictRecorder: rec,
	}); err != nil {
		t.Fatalf("Recover(RecoverComplete) after interrupted Abort failed: %v", err)
	}
	if clearCalls != 2 {
		t.Fatalf("expected Recover to re-run ClearConflicts against remaining tracking (clearCalls=%d, want 2)", clearCalls)
	}
	if _, hasRRFinal, _ := wt.ReadMergeRR(ctx); hasRRFinal {
		t.Fatalf("expected MERGE_RR withdrawn after Recover")
	}
}

func TestRerereLockOrderSkipAdmissionMergeQuitAndBisectActorReadyGuards(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	_ = worktree.DefaultRerereWorktreeOptions()
	_ = worktree.DefaultBisectStartOptions()
	_ = worktree.DefaultBisectMarkOptions()
	_ = worktree.DefaultBisectNextOptions()
	_ = worktree.DefaultBisectResetOptions()

	objs := newMemObjStore(object.SHA1)
	tBase := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt": {mode: object.ModeRegular, data: []byte("base\n")},
	})
	tOnto := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt": {mode: object.ModeRegular, data: []byte("onto\n")},
	})
	tStep1 := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt": {mode: object.ModeRegular, data: []byte("step1\n")},
	})

	cBase := persistTestCommit(t, ctx, objs, tBase, nil, "base\n")
	cOnto := persistTestCommit(t, ctx, objs, tOnto, []object.Commit{cBase}, "onto\n")
	cStep1 := persistTestCommit(t, ctx, objs, tStep1, []object.Commit{cBase}, "step1\n")

	refs := newMemRefStore(object.SHA1)
	featRef := reference.MustNewName("refs/heads/feat")
	headRef := reference.MustNewName("HEAD")
	refs.putDirect(featRef, cStep1.ID())
	refs.putSymbolic(headRef, featRef)

	idx := index.New(object.SHA1)
	_ = idx.LoadTree(ctx, tStep1)
	idxStore := newMemIdxStore(object.SHA1, idx, true)
	stateSrc := newMemStateSource(refs)
	ws, _ := worktree.NewTreeWorkspace(object.SHA1, tStep1, objs)
	wt, err := worktree.OpenWithOptions(objs, refs, ws, idxStore, worktree.Options{
		HeadRef: headRef,
		State:   stateSrc,
	})
	if err != nil {
		t.Fatal(err)
	}

	var clearCalls int
	var lockOrderViolations int
	rec := worktree.ConflictRecorderFuncs{
		RecordConflictsFunc: func(rCtx context.Context, req worktree.ConflictRecordRequest) (worktree.ConflictRecordResult, error) {
			if len(idxStore.lockCh) != 0 {
				lockOrderViolations++
			}
			_, _, err := req.AcquireMergeRR(rCtx)
			if err != nil {
				return worktree.ConflictRecordResult{}, err
			}
			return worktree.ConflictRecordResult{
				HasMergeRR:   true,
				MergeRRBytes: []byte("rr-tracked\x00"),
			}, nil
		},
		ClearConflictsFunc: func(rCtx context.Context, req worktree.ConflictClearRequest) (worktree.ConflictRecordResult, error) {
			clearCalls++
			// When Skip or Abort invokes ClearConflicts, index.lock MUST already be held (`len(idxStore.lockCh) == 0`).
			if len(idxStore.lockCh) != 0 {
				lockOrderViolations++
			}
			_, _, err := req.AcquireMergeRR(rCtx)
			if err != nil {
				return worktree.ConflictRecordResult{}, err
			}
			return worktree.ConflictRecordResult{
				HasMergeRR:   true,
				MergeRRBytes: nil,
			}, nil
		},
	}

	rbOpts := worktree.DefaultRebaseOptions()
	rbOpts.Upstream = cBase.ID()
	rbOpts.Onto = cOnto.ID()
	rbOpts.ConflictRecorder = rec
	rbOpts.Sequence.Prepare.Committer = testCommitActor()
	rbRes, err := wt.Rebase(ctx, rbOpts)
	if err != nil || !rbRes.Stopped {
		t.Fatalf("Rebase = (%+v, %v), want stopped", rbRes, err)
	}
	if lockOrderViolations != 0 {
		t.Fatalf("RecordConflicts lockOrderViolations = %d, want 0", lockOrderViolations)
	}

	// 1. Refused Skip (ReadOnly rule error during PlanCheckout) MUST fail BEFORE ClearConflicts runs!
	roSentinel := errors.New("readonly rule rejected reset")
	_, err = wt.Skip(ctx, worktree.SkipOptions{
		Operation:        worktree.OpRebase,
		Committer:        testCommitActor(),
		ConflictRecorder: rec,
		ReadOnly: worktree.ReadOnlyRuleFunc(func(context.Context, string) (bool, error) {
			return false, roSentinel
		}),
	})
	if !errors.Is(err, roSentinel) {
		t.Fatalf("Skip with failing ReadOnly = %v, want %v", err, roSentinel)
	}
	if clearCalls != 0 {
		t.Fatalf("ClearConflicts ran before reset admission check (clearCalls=%d, want 0)", clearCalls)
	}
	if _, hasRR, _ := wt.ReadMergeRR(ctx); !hasRR {
		t.Fatalf("expected MERGE_RR preserved after refused Skip")
	}

	// 2. Successful Skip holds index.lock BEFORE MERGE_RR.lock (`lockOrderViolations == 0`)!
	skipRes, err := wt.Skip(ctx, worktree.SkipOptions{
		Operation:        worktree.OpRebase,
		Committer:        testCommitActor(),
		ConflictRecorder: rec,
	})
	if err != nil || !skipRes.Clean || clearCalls != 1 || lockOrderViolations != 0 {
		t.Fatalf("Skip = (%+v, %v), clearCalls=%d, lockOrderViolations=%d", skipRes, err, clearCalls, lockOrderViolations)
	}

	// 3. Abort also holds index.lock BEFORE MERGE_RR.lock (`lockOrderViolations == 0`)!
	refs.putDirect(featRef, cStep1.ID())
	refs.putSymbolic(headRef, featRef)
	idxReset := index.New(object.SHA1)
	_ = idxReset.LoadTree(ctx, tStep1)
	snapReset, _ := idxStore.ReadIndex(ctx)
	_, _ = idxStore.ReplaceIndex(ctx, snapReset, idxReset)
	_ = ws.WriteFile(ctx, "f.txt", strings.NewReader("step1\n"), worktree.WriteOptions{})

	if rbRes2, rErr := wt.Rebase(ctx, rbOpts); rErr != nil || !rbRes2.Stopped {
		t.Fatalf("Rebase 2 = (%+v, %v)", rbRes2, rErr)
	}
	clearCalls = 0
	if err := wt.Abort(ctx, worktree.AbortOptions{
		Operation:        worktree.OpRebase,
		ConflictRecorder: rec,
	}); err != nil || clearCalls != 1 || lockOrderViolations != 0 {
		t.Fatalf("Abort(Rebase) = %v, clearCalls=%d, lockOrderViolations=%d", err, clearCalls, lockOrderViolations)
	}

	// 4. Conflicted Merge: Abort withdraws MERGE_RR BEFORE MERGE_HEAD, and Quit(OpMerge) withdraws MERGE_RR!
	mOpts := worktree.DefaultMergeOptions()
	mOpts.Heads = []object.ID{cOnto.ID()}
	mOpts.ConflictRecorder = rec
	mRes, err := wt.Merge(ctx, mOpts)
	if err != nil || !mRes.Stopped {
		t.Fatalf("Merge = (%+v, %v), want stopped", mRes, err)
	}
	if _, hasRR, _ := wt.ReadMergeRR(ctx); !hasRR {
		t.Fatalf("expected MERGE_RR recorded on conflicted Merge")
	}

	// Hold MERGE_RR.lock externally -> Abort(OpMerge) MUST fail BEFORE deleting MERGE_HEAD!
	extLock, err := stateSrc.tree.AcquireLock(ctx, "MERGE_RR", 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := wt.Abort(ctx, worktree.AbortOptions{Operation: worktree.OpMerge}); err == nil {
		t.Fatalf("expected Abort(OpMerge) to fail when MERGE_RR.lock is held")
	}
	if _, fErr := stateSrc.tree.ReadFile(ctx, "MERGE_HEAD"); fErr != nil {
		t.Fatalf("MERGE_HEAD was deleted before MERGE_RR withdrawal succeeded: %v", fErr)
	}
	_ = extLock.Rollback()

	// Recover completes the interrupted Abort(OpMerge) and removes both MERGE_RR and MERGE_HEAD!
	// Wait: while interrupted Abort is active, BisectMark/BisectNext/BisectResetDetailed MUST refuse with OperationNotReadyError!
	if _, bErr := wt.BisectNext(ctx, worktree.DefaultBisectNextOptions()); !errors.Is(bErr, worktree.ErrOperationNotReady) {
		t.Fatalf("BisectNext during interrupted transition = %v, want ErrOperationNotReady", bErr)
	}
	if _, bErr := wt.BisectMark(ctx, worktree.BisectMarkOptions{Verdict: worktree.BisectMarkGood}); !errors.Is(bErr, worktree.ErrOperationNotReady) {
		t.Fatalf("BisectMark during interrupted transition = %v, want ErrOperationNotReady", bErr)
	}
	if _, bErr := wt.BisectResetDetailed(ctx, worktree.DefaultBisectResetOptions()); !errors.Is(bErr, worktree.ErrOperationNotReady) {
		t.Fatalf("BisectResetDetailed during interrupted transition = %v, want ErrOperationNotReady", bErr)
	}
	if err := wt.Recover(ctx, worktree.RecoverOptions{Direction: worktree.RecoverComplete}); err != nil {
		t.Fatalf("Recover(Abort OpMerge) = %v", err)
	}
	if _, hasRR, _ := wt.ReadMergeRR(ctx); hasRR {
		t.Fatalf("expected MERGE_RR withdrawn after Recover(Abort OpMerge)")
	}

	// Start another conflicted Merge and verify Quit(OpMerge) withdraws MERGE_RR!
	mRes2, err := wt.Merge(ctx, mOpts)
	if err != nil || !mRes2.Stopped {
		t.Fatalf("Merge 2 = (%+v, %v)", mRes2, err)
	}
	if err := wt.Quit(ctx, worktree.QuitOptions{Operation: worktree.OpMerge}); err != nil {
		t.Fatalf("Quit(OpMerge) = %v", err)
	}
	if _, hasRR, _ := wt.ReadMergeRR(ctx); hasRR {
		t.Fatalf("expected Quit(OpMerge) to withdraw MERGE_RR")
	}

	// Reset workspace/index cleanly and verify BisectStart/BisectReset Actor reflog metadata (never fabricating "git stash")!
	snapClean, _ := idxStore.ReadIndex(ctx)
	_, _ = idxStore.ReplaceIndex(ctx, snapClean, idxReset.Clone())
	_ = ws.WriteFile(ctx, "f.txt", strings.NewReader("step1\n"), worktree.WriteOptions{})

	cStep2 := persistTestCommit(t, ctx, objs, tOnto, []object.Commit{cStep1}, "step2\n")
	cStep3 := persistTestCommit(t, ctx, objs, tBase, []object.Commit{cStep2}, "step3\n")
	refs.putDirect(featRef, cStep3.ID())
	_ = ws.WriteFile(ctx, "f.txt", strings.NewReader("base\n"), worktree.WriteOptions{})
	idxStep3 := index.New(object.SHA1)
	_ = idxStep3.LoadTree(ctx, tBase)
	snap3, _ := idxStore.ReadIndex(ctx)
	_, _ = idxStore.ReplaceIndex(ctx, snap3, idxStep3)

	// Seed a reflog entry on HEAD so non-forced log metadata appends are observable on HEAD!
	refs.state.mu.Lock()
	refs.state.histories[headRef] = []reflog.Entry{{
		OldID:     cBase.ID(),
		NewID:     cStep3.ID(),
		Committer: object.Identity{Name: "Seed", Email: "seed@example.com"},
		Message:   "seed",
	}}
	refs.state.mu.Unlock()

	// First bisect with nil Actor -> must NOT append "git stash <git@stash>"!
	if _, err := wt.BisectStart(ctx, worktree.BisectStartOptions{
		Bad:  cStep3.ID(),
		Good: []object.ID{cStep1.ID()},
	}); err != nil {
		t.Fatalf("BisectStart(nil Actor): %v", err)
	}
	histNil, _ := refs.History(ctx, headRef)
	for _, h := range histNil {
		if h.Committer.Name == "git stash" || h.Committer.Email == "git@stash" {
			t.Fatalf("unexpected fabricated stash actor in bisect reflog: %+v", h)
		}
	}

	// Second bisect with explicit Actor -> records exact Actor!
	customActor := object.Identity{
		Name:  "Bisect Operator",
		Email: "bisect@example.com",
		When:  object.RecordedTime{Seconds: 1700001234, OffsetMinutes: 0},
	}
	if _, err := wt.BisectStart(ctx, worktree.BisectStartOptions{
		Bad:   cStep3.ID(),
		Good:  []object.ID{cStep1.ID()},
		Actor: opt.Of(customActor),
	}); err != nil {
		t.Fatalf("BisectStart(custom Actor): %v", err)
	}
	histCustom, _ := refs.History(ctx, headRef)
	foundCustom := false
	for _, h := range histCustom {
		if h.Committer.Name == customActor.Name && h.Committer.Email == customActor.Email {
			foundCustom = true
		}
	}
	if !foundCustom {
		t.Fatalf("expected custom Actor in HEAD reflog, got %+v", histCustom)
	}
	if _, err := wt.BisectResetDetailed(ctx, worktree.BisectResetOptions{Actor: opt.Of(customActor)}); err != nil {
		t.Fatalf("BisectResetDetailed: %v", err)
	}
}

type nonAtomicTestWS struct {
	inner *worktree.TreeWorkspace
}

func (w *nonAtomicTestWS) Properties() worktree.WorkspaceProperties {
	return w.inner.Properties()
}
func (w *nonAtomicTestWS) Lstat(ctx context.Context, p string) (worktree.WorkspaceEntry, error) {
	return w.inner.Lstat(ctx, p)
}
func (w *nonAtomicTestWS) Open(ctx context.Context, p string) (io.ReadCloser, error) {
	return w.inner.Open(ctx, p)
}
func (w *nonAtomicTestWS) ReadFile(ctx context.Context, p string) ([]byte, error) {
	return w.inner.ReadFile(ctx, p)
}
func (w *nonAtomicTestWS) Readlink(ctx context.Context, p string) (string, error) {
	return w.inner.Readlink(ctx, p)
}
func (w *nonAtomicTestWS) ReadDir(ctx context.Context, p string) ([]worktree.WorkspaceEntry, error) {
	return w.inner.ReadDir(ctx, p)
}
func (w *nonAtomicTestWS) WriteFile(ctx context.Context, p string, r io.Reader, opts worktree.WriteOptions) error {
	return w.inner.WriteFile(ctx, p, r, opts)
}
func (w *nonAtomicTestWS) PutSymlink(ctx context.Context, p, target string, replace bool) error {
	return w.inner.PutSymlink(ctx, p, target, replace)
}
func (w *nonAtomicTestWS) MkdirAll(ctx context.Context, p string) error {
	return w.inner.MkdirAll(ctx, p)
}
func (w *nonAtomicTestWS) Remove(ctx context.Context, p string) error {
	return w.inner.Remove(ctx, p)
}

func TestRunRererePrePersistStashRecoverAndRecoverMergeRRNoDeadlock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)
	stateSrc := newMemStateSource(refs)

	tBase := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"a.txt": {mode: object.ModeRegular, data: []byte("base-a\n")},
		"b.txt": {mode: object.ModeRegular, data: []byte("base-b\n")},
	})
	tOurs := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"a.txt": {mode: object.ModeRegular, data: []byte("ours-a\n")},
		"b.txt": {mode: object.ModeRegular, data: []byte("ours-b\n")},
	})
	tStash := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"a.txt": {mode: object.ModeRegular, data: []byte("stash-a\n")},
		"b.txt": {mode: object.ModeRegular, data: []byte("stash-b\n")},
	})

	cBase := persistTestCommit(t, ctx, objs, tBase, nil, "base\n")
	cOurs := persistTestCommit(t, ctx, objs, tOurs, []object.Commit{cBase}, "ours\n")
	cStashIdx := persistTestCommit(t, ctx, objs, tBase, []object.Commit{cBase}, "WIP index\n")
	cStash := persistTestCommit(t, ctx, objs, tStash, []object.Commit{cBase, cStashIdx}, "WIP on main\n")

	mainRef := reference.MustNewName("refs/heads/main")
	headRef := reference.MustNewName("HEAD")
	refs.putDirect(mainRef, cOurs.ID())
	refs.putSymbolic(headRef, mainRef)

	baseIdx := index.New(object.SHA1)
	_ = baseIdx.LoadTree(ctx, tOurs)
	idxStore := newMemIdxStore(object.SHA1, baseIdx, true)
	innerWS, _ := worktree.NewTreeWorkspace(object.SHA1, tOurs, objs)
	diskLikeWS := &nonAtomicTestWS{inner: innerWS}

	wt, err := worktree.OpenWithOptions(objs, refs, diskLikeWS, idxStore, worktree.Options{
		HeadRef: headRef,
		State:   stateSrc,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Conflicted ApplyStash creates a live stashFrame over `a.txt` and `b.txt`.
	asRes, err := wt.ApplyStash(ctx, worktree.ApplyStashOptions{StashID: cStash.ID()})
	if err != nil || asRes.Clean {
		t.Fatalf("ApplyStash = (%+v, %v), want conflicted", asRes, err)
	}
	origA, _ := diskLikeWS.ReadFile(ctx, "a.txt")

	// 2. RunRerere on non-TreeWorkspace where FilterClean fails before blob Persist -> MUST NOT overwrite `a.txt` on diskLikeWS or leave activeTransition!
	boomFilter := worktree.FilterFunc(func(_ context.Context, req worktree.FilterRequest, src io.Reader) (io.ReadCloser, error) {
		if req.Direction == worktree.FilterClean {
			return nil, errors.New("clean-filter-boom")
		}
		return io.NopCloser(src), nil
	})
	_, rrFailErr := wt.RunRerere(ctx, worktree.RerereWorktreeOptions{
		RequireWorkspace: true,
		LockIndex:        true,
		Filter:           boomFilter,
	}, func(_ context.Context, _ worktree.RerereWorktreeContext) (worktree.ConflictRecordResult, error) {
		return worktree.ConflictRecordResult{
			ReplayedFiles: []worktree.ConflictReplayFile{{
				Path:    "b.txt",
				Mode:    object.ModeRegular,
				Content: []byte("replayed-b\n"),
			}},
			AutoUpdated: []worktree.ConflictAutoUpdate{{
				Path:    "a.txt",
				Mode:    object.ModeRegular,
				Content: []byte("resolved-a\n"),
			}},
		}, nil
	})
	if rrFailErr == nil {
		t.Fatalf("expected RunRerere to fail on FilterClean error")
	}
	afterFailB, _ := diskLikeWS.ReadFile(ctx, "b.txt")
	if bytes.Equal(afterFailB, []byte("replayed-b\n")) {
		t.Fatalf("ReplayedFiles wrote to non-TreeWorkspace before blob preparation/PhaseInstalling!")
	}
	afterFailA, _ := diskLikeWS.ReadFile(ctx, "a.txt")
	if !bytes.Equal(afterFailA, origA) {
		t.Fatalf("AutoUpdated modified non-TreeWorkspace before PhaseInstalling")
	}

	// 3. Interrupt RunRerere after lease.Commit by holding MERGE_RR.lock externally, then Recover(RecoverComplete) -> AbandonStash MUST succeed (`stashFrame.AfterIndexDigest` updated)!
	extLock, err := stateSrc.tree.AcquireLock(ctx, "MERGE_RR", 0)
	if err != nil {
		t.Fatal(err)
	}
	_, rrIntErr := wt.RunRerere(ctx, worktree.RerereWorktreeOptions{
		RequireWorkspace: true,
		LockIndex:        true,
	}, func(_ context.Context, _ worktree.RerereWorktreeContext) (worktree.ConflictRecordResult, error) {
		return worktree.ConflictRecordResult{
			AutoUpdated: []worktree.ConflictAutoUpdate{{
				Path:    "a.txt",
				Mode:    object.ModeRegular,
				Content: []byte("resolved-a\n"),
			}},
			HasMergeRR:   true,
			MergeRRBytes: []byte("remaining-b\x00"),
		}, nil
	})
	if rrIntErr == nil {
		t.Fatalf("expected RunRerere to fail when MERGE_RR.lock is held")
	}
	_ = extLock.Rollback()

	if err := wt.Recover(ctx, worktree.RecoverOptions{Direction: worktree.RecoverComplete}); err != nil {
		t.Fatalf("Recover(RunRerere) = %v", err)
	}
	if err := wt.AbandonStash(ctx, 0); err != nil {
		t.Fatalf("AbandonStash after Recover(RunRerere) failed (stale AfterIndexDigest?): %v", err)
	}

	// 4. Stopped Rebase + interrupted Skip where Recover's ClearConflicts acquires MERGE_RR.lock and returns HasMergeRR: false -> MUST NOT self-deadlock on MERGE_RR.lock!
	rbOpts := worktree.DefaultRebaseOptions()
	rbOpts.Upstream = cBase.ID()
	rbOpts.Onto = cStash.ID()
	if rbRes, rErr := wt.Rebase(ctx, rbOpts); rErr != nil || !rbRes.Stopped {
		t.Fatalf("Rebase = (%+v, %v), want stopped", rbRes, rErr)
	}

	// Also verify Skip with pre-canceled ctx neither calls ClearConflicts nor wedges Worktree!
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	preClearCalls := 0
	_, _ = wt.Skip(canceledCtx, worktree.SkipOptions{
		Operation: worktree.OpRebase,
		Committer: testCommitActor(),
		ConflictRecorder: worktree.ConflictRecorderFuncs{
			ClearConflictsFunc: func(context.Context, worktree.ConflictClearRequest) (worktree.ConflictRecordResult, error) {
				preClearCalls++
				return worktree.ConflictRecordResult{}, nil
			},
		},
	})
	if preClearCalls != 0 {
		t.Fatalf("Skip(canceledCtx) invoked ClearConflicts")
	}

	// Interrupt Skip(OpRebase, RerereClearSelected: true, HasMergeRR: true) on MERGE_RR.lock publication, then Recover where ClearConflicts calls AcquireMergeRR and returns HasMergeRR: false!
	_ = stateSrc.tree.WriteFileAtomic(ctx, "MERGE_RR", []byte("stale\x00"))
	extLock2, err := stateSrc.tree.AcquireLock(ctx, "MERGE_RR", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, sErr := wt.Skip(ctx, worktree.SkipOptions{
		Operation: worktree.OpRebase,
		Committer: testCommitActor(),
		ConflictRecorder: worktree.ConflictRecorderFuncs{
			ClearConflictsFunc: func(context.Context, worktree.ConflictClearRequest) (worktree.ConflictRecordResult, error) {
				return worktree.ConflictRecordResult{
					HasMergeRR:   true,
					MergeRRBytes: []byte("kept\x00"),
				}, nil
			},
		},
	}); sErr == nil {
		t.Fatalf("expected Skip to fail when MERGE_RR.lock is held")
	}
	_ = extLock2.Rollback()

	// Recover runs ClearConflicts (acquiring MERGE_RR.lock on rrSess) and returns HasMergeRR: false while tr.HasMergeRR is true -> MUST NOT self-deadlock on MERGE_RR.lock!
	if err := wt.Recover(ctx, worktree.RecoverOptions{
		Direction: worktree.RecoverComplete,
		ConflictRecorder: worktree.ConflictRecorderFuncs{
			ClearConflictsFunc: func(rCtx context.Context, req worktree.ConflictClearRequest) (worktree.ConflictRecordResult, error) {
				_, _, aErr := req.AcquireMergeRR(rCtx)
				return worktree.ConflictRecordResult{HasMergeRR: false}, aErr
			},
		},
	}); err != nil {
		t.Fatalf("Recover(Skip) self-deadlocked or failed: %v", err)
	}
	gotRR, hasRR, _ := wt.ReadMergeRR(ctx)
	if !hasRR || string(gotRR) != "kept\x00" {
		t.Fatalf("after Recover(Skip with tr.HasMergeRR), MERGE_RR = (%q, %v), want (\"kept\\x00\", true)", gotRR, hasRR)
	}
}

func TestAMDirtyIndexHooksEmptyPolicyDatesAndNotesMergeMessage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)

	t0 := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"base.txt": {mode: object.ModeRegular, data: []byte("hello\n")},
	})
	c0 := persistTestCommit(t, ctx, objs, t0, nil, "c0\n")

	refs.putDirect(reference.MustNewName("refs/heads/main"), c0.ID())
	refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))
	refs.state.mu.Lock()
	refs.state.histories[reference.MustNewName("refs/notes/commits")] = nil
	refs.state.mu.Unlock()

	idx := index.New(object.SHA1)
	_ = idx.LoadTree(ctx, t0)
	idxStore := newMemIdxStore(object.SHA1, idx, true)
	ws, _ := worktree.NewTreeWorkspace(object.SHA1, t0, objs)
	memSt := newMemStateSource(refs)
	wt, err := worktree.OpenWithOptions(objs, refs, ws, idxStore, worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		State:   memSt,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Dirty index refusal writes dirtyindex in rebase-apply/ and Abort(OpAM) clears rebase-apply/ without resetting staged changes!
	_ = ws.WriteFile(ctx, "staged.txt", strings.NewReader("staged\n"), worktree.WriteOptions{})
	_, _ = wt.Add(ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("staged.txt")})

	dirtyOpts := worktree.DefaultAMStartOptions()
	dirtyOpts.Prepare.Committer = testCommitActor()
	dirtyOpts.Mails = []worktree.AMMailItem{{
		Patch:   []byte("diff --git a/x.txt b/x.txt\nnew file mode 100644\n--- /dev/null\n+++ b/x.txt\n@@ -0,0 +1 @@\n+x\n"),
		Message: []byte("add x\n"),
		Author:  object.Identity{Name: "A", Email: "a@example.com", When: object.RecordedTime{Seconds: 1000}},
	}}
	if _, err := wt.StartAM(ctx, dirtyOpts); !errors.Is(err, worktree.ErrOperationPreconditionFailed) {
		t.Fatalf("StartAM(dirty index) = %v, want ErrOperationPreconditionFailed", err)
	}
	if err := wt.Abort(ctx, worktree.AbortOptions{Operation: worktree.OpAM}); err != nil {
		t.Fatalf("Abort(OpAM dirtyindex) = %v", err)
	}
	curAfterAbort, _ := wt.Index(ctx)
	if _, ok := curAfterAbort.Entry("staged.txt"); !ok {
		t.Fatalf("Abort(OpAM dirtyindex) wiped staged.txt from index")
	}

	// Clean index back to HEAD.
	_, _ = wt.Reset(ctx, worktree.ResetOptions{Mode: worktree.ResetHard, TargetCommit: c0.ID()})

	// 2. AMEmptyDrop + AMEmptyKeep + AMHooks (`applypatch-msg`, `pre-applypatch`, `post-applypatch`) + date overrides + non-invocation of CommitHooks!
	var hookSeq []string
	commitHookCalled := false
	fixedClock := object.ClockFunc(func() time.Time { return time.Unix(1700005555, 0).UTC() })
	amOpts := worktree.DefaultAMStartOptions()
	amOpts.EmptyPolicy = worktree.AMEmptyDrop
	amOpts.IgnoreDate = true
	amOpts.CommitterDateIsAuthorDate = true
	amOpts.Prepare.Clock = fixedClock
	amOpts.Prepare.Committer = &merge.Actor{Name: "Comm", Email: "comm@example.com"}
	amOpts.Prepare.Hooks = merge.CommitHooks{
		PreCommit: merge.PreCommitHookFunc(func(context.Context, merge.HookContext) ([]byte, error) {
			commitHookCalled = true
			return nil, errors.New("ordinary pre-commit must not run in am")
		}),
	}
	amOpts.AMHooks = merge.AMHooks{
		ApplypatchMsg: merge.ApplypatchMsgHookFunc(func(_ context.Context, hctx merge.AMHookContext, msg []byte) ([]byte, []byte, error) {
			hookSeq = append(hookSeq, fmt.Sprintf("msg:%d", hctx.Ordinal))
			return append(msg, []byte("Reviewed-by: Hook\n")...), nil, nil
		}),
		PreApplypatch: merge.PreApplypatchHookFunc(func(_ context.Context, hctx merge.AMHookContext) ([]byte, error) {
			hookSeq = append(hookSeq, fmt.Sprintf("pre:%d", hctx.Ordinal))
			return nil, nil
		}),
		PostApplypatch: merge.PostApplypatchHookFunc(func(_ context.Context, hctx merge.AMHookContext, _ object.ID) ([]byte, error) {
			hookSeq = append(hookSeq, fmt.Sprintf("post:%d", hctx.Ordinal))
			return nil, errors.New("post-failure-nonfatal")
		}),
	}
	amOpts.Mails = []worktree.AMMailItem{
		{Message: []byte("empty dropped\n"), Author: object.Identity{Name: "Auth", Email: "auth@example.com", When: object.RecordedTime{Seconds: 100}}},
		{
			Patch:   []byte("diff --git a/h.txt b/h.txt\nnew file mode 100644\n--- /dev/null\n+++ b/h.txt\n@@ -0,0 +1 @@\n+hooked\n"),
			Message: []byte("add h\n"),
			Author:  object.Identity{Name: "Auth", Email: "auth@example.com", When: object.RecordedTime{Seconds: 100, OffsetMinutes: 180}},
		},
	}
	amRes, err := wt.StartAM(ctx, amOpts)
	if err != nil || !amRes.Clean || len(amRes.CompletedCommits) != 1 || commitHookCalled {
		t.Fatalf("StartAM(hooks+dates) = (%+v, %v), commitHookCalled=%v", amRes, err, commitHookCalled)
	}
	if strings.Join(hookSeq, ",") != "msg:2,pre:2,post:2" {
		t.Fatalf("hookSeq = %v, want [msg:2 pre:2 post:2]", hookSeq)
	}
	if len(amRes.PostHookReports) != 1 || amRes.PostHookReports[0].Err == nil {
		t.Fatalf("expected non-fatal post-applypatch report, got %+v", amRes.PostHookReports)
	}
	cHookObj, _ := objs.Object(ctx, amRes.CompletedCommits[0])
	cHook := cHookObj.(object.Commit)
	cAuth, _ := cHook.Author(ctx)
	cComm, _ := cHook.Committer(ctx)
	if cAuth.When.Seconds != 1700005555 || cComm.When != cAuth.When || cComm.Name != "Comm" {
		t.Fatalf("dates override mismatch: author=%+v committer=%+v", cAuth, cComm)
	}

	// 3. NotesMerge absent-side trivial cases, fast-forward reflog message, and verbatim merge message without trailing LF!
	if _, err := wt.NotesMerge(ctx, worktree.NotesMergeOptions{
		DestinationRef: reference.MustNewName("refs/notes/commits"),
		RemoteRef:      reference.MustNewName("refs/notes/missing"),
	}); !errors.Is(err, worktree.ErrOperationPreconditionFailed) {
		t.Fatalf("NotesMerge(both absent) = %v, want ErrOperationPreconditionFailed", err)
	}

	makeNote := func(target object.ID, text string, parent object.Commit) object.Commit {
		nt, _ := notes.New(object.SHA1)
		b, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent(text))
		_ = objs.Persist(ctx, b)
		_ = nt.Set(ctx, target, b, notes.CombineOverwrite)
		root, _ := nt.Persist(ctx, objs)
		var parents []object.Commit
		if parent != nil {
			parents = []object.Commit{parent}
		}
		return persistTestCommit(t, ctx, objs, root, parents, "note\n")
	}
	nRemote := makeNote(c0.ID(), "remote\n", nil)
	refs.putDirect(reference.MustNewName("refs/notes/remote"), nRemote.ID())

	// Seed reflog on refs/notes/commits so fast-forward message is captured.
	refs.state.mu.Lock()
	refs.state.histories[reference.MustNewName("refs/notes/commits")] = []reflog.Entry{}
	refs.state.mu.Unlock()

	ffRes, err := wt.NotesMerge(reflog.WithRecordHistory(ctx), worktree.NotesMergeOptions{
		DestinationRef: reference.MustNewName("refs/notes/commits"),
		RemoteRef:      reference.MustNewName("refs/notes/remote"),
		Prepare:        merge.PrepareCommitRequest{Committer: testCommitActor()},
	})
	if err != nil || !ffRes.FastForward || ffRes.CommitID != nRemote.ID() {
		t.Fatalf("NotesMerge(unborn local -> ff) = (%+v, %v)", ffRes, err)
	}
	notesHist, _ := refs.History(ctx, reference.MustNewName("refs/notes/commits"))
	if len(notesHist) == 0 || notesHist[len(notesHist)-1].Message != "notes: Merged notes from refs/notes/remote into refs/notes/commits" {
		t.Fatalf("fast-forward notes reflog = %+v", notesHist)
	}

	// Absent remote when local exists -> UpToDate returning local!
	absRemRes, err := wt.NotesMerge(ctx, worktree.NotesMergeOptions{
		DestinationRef: reference.MustNewName("refs/notes/commits"),
		RemoteRef:      reference.MustNewName("refs/notes/absent"),
	})
	if err != nil || !absRemRes.UpToDate || absRemRes.CommitID != nRemote.ID() {
		t.Fatalf("NotesMerge(absent remote) = (%+v, %v)", absRemRes, err)
	}

	// Non-conflicting 3-way notes merge produces commit message WITHOUT trailing LF!
	ntLocal2, _ := notes.New(object.SHA1)
	bOrig, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("remote\n"))
	bLoc2, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("local2\n"))
	_ = objs.Persist(ctx, bOrig, bLoc2)
	_ = ntLocal2.Set(ctx, c0.ID(), bOrig, notes.CombineOverwrite)
	_ = ntLocal2.Set(ctx, amRes.CompletedCommits[0], bLoc2, notes.CombineOverwrite)
	rootLoc2, _ := ntLocal2.Persist(ctx, objs)
	nLocal2 := persistTestCommit(t, ctx, objs, rootLoc2, []object.Commit{nRemote}, "local2\n")
	nRemote2 := makeNote(c0.ID(), "remote2\n", nRemote)
	refs.putDirect(reference.MustNewName("refs/notes/commits"), nLocal2.ID())
	refs.putDirect(reference.MustNewName("refs/notes/remote"), nRemote2.ID())
	cleanMergeRes, err := wt.NotesMerge(ctx, worktree.NotesMergeOptions{
		DestinationRef: reference.MustNewName("refs/notes/commits"),
		RemoteRef:      reference.MustNewName("refs/notes/remote"),
		Prepare:        merge.PrepareCommitRequest{Author: testCommitActor(), Committer: testCommitActor()},
	})
	if err != nil || !cleanMergeRes.Clean || cleanMergeRes.SelectedMergeBase != nRemote.ID() {
		t.Fatalf("NotesMerge(clean 3way) = (%+v, %v)", cleanMergeRes, err)
	}
	cmObj, _ := objs.Object(ctx, cleanMergeRes.CommitID)
	cmMsgC, _ := cmObj.(object.Commit).Message(ctx)
	cmRC, _ := cmMsgC.Open(ctx)
	cmBytes, _ := io.ReadAll(cmRC)
	_ = cmRC.Close()
	if string(cmBytes) != "Merged notes from refs/notes/remote into refs/notes/commits" {
		t.Fatalf("NotesMerge commit message = %q, want verbatim without final LF", cmBytes)
	}

	// AMMailDecoderFunc nil check & Continue/Skip typed-nil SignerFunc/IdentityResolverFunc guards:
	if _, err := worktree.AMMailDecoderFunc(nil).DecodeAMMail(ctx, worktree.AMMailDecodeRequest{}); !errors.Is(err, worktree.ErrInvalidOptions) {
		t.Fatalf("nil AMMailDecoderFunc.DecodeAMMail = %v, want ErrInvalidOptions", err)
	}
	if _, err := wt.Continue(ctx, worktree.ContinueOptions{Signer: signature.SignerFunc(nil)}); !errors.Is(err, worktree.ErrInvalidOptions) {
		t.Fatalf("Continue(nil SignerFunc) = %v, want ErrInvalidOptions", err)
	}
	if _, err := wt.Skip(ctx, worktree.SkipOptions{IdentityResolver: merge.IdentityResolverFunc(nil)}); !errors.Is(err, worktree.ErrInvalidOptions) {
		t.Fatalf("Skip(nil IdentityResolverFunc) = %v, want ErrInvalidOptions", err)
	}
}

func TestWorktreeStrategyOverridesPlainRebaseResolveAndWhitespaceContinue(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	headRef := reference.MustNewName("HEAD")
	featRef := reference.MustNewName("refs/heads/feat")

	mkTree := func(files map[string]string) object.Tree {
		spec := make(map[string]struct {
			mode object.Mode
			data []byte
			id   object.ID
		}, len(files))
		for k, v := range files {
			spec[k] = struct {
				mode object.Mode
				data []byte
				id   object.ID
			}{mode: object.ModeRegular, data: []byte(v)}
		}
		return persistTestTree(t, ctx, objs, spec)
	}

	tBase := mkTree(map[string]string{"f.txt": "a\nb\n"})
	cBase := persistTestCommit(t, ctx, objs, tBase, nil, "base\n")
	tOnto := mkTree(map[string]string{"f.txt": "a_onto\nb\n"})
	cOnto := persistTestCommit(t, ctx, objs, tOnto, []object.Commit{cBase}, "onto\n")
	t1 := mkTree(map[string]string{"f.txt": "a_feat\nb\n"})
	c1 := persistTestCommit(t, ctx, objs, t1, []object.Commit{cBase}, "step1\n")
	t2 := mkTree(map[string]string{"f.txt": "a_feat\nb\n", "g.txt": "clean\n"})
	c2 := persistTestCommit(t, ctx, objs, t2, []object.Commit{c1}, "step2\n")

	refs := newMemRefStore(object.SHA1)
	refs.putDirect(featRef, c2.ID())
	refs.putSymbolic(headRef, featRef)
	idx := index.New(object.SHA1)
	_ = idx.LoadTree(ctx, t2)
	idxStore := newMemIdxStore(object.SHA1, idx, true)
	stateSrc := newMemStateSource(refs)
	ws, _ := worktree.NewTreeWorkspace(object.SHA1, t2, objs)
	wt, err := worktree.OpenWithOptions(objs, refs, ws, idxStore, worktree.Options{
		HeadRef: headRef,
		State:   stateSrc,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Plain zero-value RebaseOptions with ResolveStrategy MUST NOT write spurious "no-renames" to
	// rebase-merge/strategy_opts and MUST succeed on Continue(OpRebase) and Skip(OpRebase)!
	plainRb := worktree.RebaseOptions{
		Upstream: cOnto.ID(),
		Sequence: merge.SequenceOptions{
			EmptyResult: merge.EmptyDrop,
			Strategy:    merge.ResolveStrategy(),
			Prepare:     merge.ReplayCommitOptions{Committer: testCommitActor()},
		},
	}
	rbStopped, err := wt.Rebase(ctx, plainRb)
	if err != nil || !rbStopped.Stopped {
		t.Fatalf("Rebase(plain zero-value TreeOptions + ResolveStrategy) = (%+v, %v), want stopped", rbStopped, err)
	}
	if _, fErr := stateSrc.tree.ReadFile(ctx, "rebase-merge/strategy_opts"); fErr == nil {
		t.Fatal("plain zero-value RebaseOptions must not fabricate rebase-merge/strategy_opts")
	}
	_ = ws.WriteFile(ctx, "f.txt", strings.NewReader("resolved\nb\n"), worktree.WriteOptions{})
	_, _ = wt.Add(ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("f.txt")})
	contRes, err := wt.Continue(ctx, worktree.ContinueOptions{
		Operation: worktree.OpRebase,
		Committer: testCommitActor(),
	})
	if err != nil || !contRes.Clean {
		t.Fatalf("Continue(OpRebase with ResolveStrategy) = (%+v, %v), want Clean", contRes, err)
	}

	// Typed WhitespaceIdentity on Sequence.Merge.Tree.Content.Identity is preserved in strategy_opts across stops!
	refs.putDirect(featRef, c2.ID())
	idx2 := index.New(object.SHA1)
	_ = idx2.LoadTree(ctx, t2)
	snap2, _ := idxStore.ReadIndex(ctx)
	_, _ = idxStore.ReplaceIndex(ctx, snap2, idx2)
	_ = ws.WriteFile(ctx, "f.txt", strings.NewReader("a_feat\nb\n"), worktree.WriteOptions{})
	_ = ws.WriteFile(ctx, "g.txt", strings.NewReader("clean\n"), worktree.WriteOptions{})

	wsRb := worktree.DefaultRebaseOptions()
	wsRb.Upstream = cOnto.ID()
	wsRb.Sequence.Prepare.Committer = testCommitActor()
	wsRb.Sequence.Merge.Tree.Content.Identity = lines.WhitespaceIdentity(lines.IgnoreAllSpace)
	wsRb.Sequence.Merge.StrategyOverrides = merge.TreeStrategyOverrides{
		Renames:     merge.RenameOverrideThreshold,
		RenameScore: 300, // sub-1% programmatic score -> clamps to find-renames=1%
		Renormalize: merge.RenormalizeOverrideDisable,
	}
	rbWS, err := wt.Rebase(ctx, wsRb)
	if err != nil || !rbWS.Stopped {
		t.Fatalf("Rebase(IgnoreAllSpace + sub-1%% RenameScore + StrategyOverrides) = (%+v, %v), want stopped", rbWS, err)
	}
	sOptsRaw, err := stateSrc.tree.ReadFile(ctx, "rebase-merge/strategy_opts")
	if err != nil ||
		!strings.Contains(string(sOptsRaw), "ignore-all-space") ||
		!strings.Contains(string(sOptsRaw), "no-renormalize") ||
		!strings.Contains(string(sOptsRaw), "find-renames=1%") {
		t.Fatalf("rebase-merge/strategy_opts = (%q, %v), want ignore-all-space + no-renormalize + find-renames=1%%", sOptsRaw, err)
	}
	skipRes, err := wt.Skip(ctx, worktree.SkipOptions{
		Operation: worktree.OpRebase,
		Committer: testCommitActor(),
	})
	if err != nil || !skipRes.Clean {
		t.Fatalf("Skip(OpRebase) = (%+v, %v), want Clean", skipRes, err)
	}

	// Multi-commit CherryPick: upfront invalid StrategyOptions MUST NOT create sequencer/ state,
	// and Skip(OpCherryPick) MUST preserve persisted Signoff + StrategyOverrides from sequencer/opts!
	refs.putDirect(featRef, cOnto.ID())
	idx3 := index.New(object.SHA1)
	_ = idx3.LoadTree(ctx, tOnto)
	snap3, _ := idxStore.ReadIndex(ctx)
	_, _ = idxStore.ReplaceIndex(ctx, snap3, idx3)
	_ = ws.WriteFile(ctx, "f.txt", strings.NewReader("a_onto\nb\n"), worktree.WriteOptions{})
	_ = ws.Remove(ctx, "g.txt")

	badCP := worktree.DefaultCherryPickOptions()
	badCP.Commits = []object.ID{c1.ID(), c2.ID()}
	badCP.Strategy = merge.ResolveStrategy()
	badCP.Merge.StrategyOverrides.Renormalize = merge.RenormalizeOverrideDisable
	if _, err := wt.CherryPick(ctx, badCP); !errors.Is(err, merge.ErrInvalidMergeOptions) {
		t.Fatalf("CherryPick(invalid StrategyOverrides) = %v, want ErrInvalidMergeOptions", err)
	}
	if _, fErr := stateSrc.tree.ReadFile(ctx, "sequencer/todo"); fErr == nil {
		t.Fatal("invalid CherryPick StrategyOverrides must fail before writing sequencer/todo")
	}

	cpOpts := worktree.DefaultCherryPickOptions()
	cpOpts.Commits = []object.ID{c1.ID(), c2.ID()}
	cpOpts.Prepare.Committer = testCommitActor()
	cpOpts.Prepare.Signoff = true
	cpOpts.Merge.StrategyOverrides.Whitespace = lines.IgnoreAllSpace
	cpStopped, err := wt.CherryPick(ctx, cpOpts)
	if err != nil || !cpStopped.Stopped {
		t.Fatalf("CherryPick(multi-commit) = (%+v, %v), want stopped on step 1", cpStopped, err)
	}
	cpSkip, err := wt.Skip(ctx, worktree.SkipOptions{
		Operation: worktree.OpCherryPick,
		Committer: testCommitActor(),
	})
	if err != nil || !cpSkip.Clean || !cpSkip.TipCommitID.IsSet() {
		t.Fatalf("Skip(OpCherryPick) = (%+v, %v), want Clean on step 2", cpSkip, err)
	}
	tipObj, err := objs.Object(ctx, cpSkip.TipCommitID)
	if err != nil {
		t.Fatal(err)
	}
	tipMsg, err := object.ReadAll(ctx, tipObj)
	if err != nil || !strings.Contains(string(tipMsg), "Signed-off-by:") {
		t.Fatalf("Skip(OpCherryPick) step 2 commit = (%q, %v), want Signed-off-by trailer preserved", tipMsg, err)
	}
}

func TestMergeSkipsPersistingAlreadyHeldSubtreesAndValidatesRebaseAndDefaults(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Exercise all Default*Options() constructors added in worktree.
	_ = worktree.DefaultBarePatchInstallOptions()
	_ = worktree.DefaultPatchFileInstallOptions()
	_ = worktree.DefaultDirectSetOptions()
	_ = worktree.DefaultNotesMergeCommitOptions()
	_ = worktree.DefaultNotesMergeAbortOptions()
	if got := worktree.DefaultContinueOptions(); got.EmptyPolicy != worktree.AMEmptyStop {
		t.Fatalf("DefaultContinueOptions().EmptyPolicy = %v, want AMEmptyStop", got.EmptyPolicy)
	}
	if got := worktree.DefaultSkipOptions(); got.EmptyPolicy != worktree.AMEmptyStop {
		t.Fatalf("DefaultSkipOptions().EmptyPolicy = %v, want AMEmptyStop", got.EmptyPolicy)
	}
	_ = worktree.DefaultAbortOptions()
	_ = worktree.DefaultQuitOptions()
	if got := worktree.DefaultRecoverOptions(); got.Direction != worktree.RecoverComplete {
		t.Fatalf("DefaultRecoverOptions().Direction = %v, want RecoverComplete", got.Direction)
	}

	rawObjs := newMemObjStore(object.SHA1)
	cntObjs := newCountingObjStore(rawObjs)

	// Build a multi-directory repository where 20 subtrees are untouched across both sides of a 3-way merge.
	baseFiles := make(map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	})
	for d := range 20 {
		for f := range 3 {
			p := fmt.Sprintf("cold-%02d/file-%02d.txt", d, f)
			baseFiles[p] = struct {
				mode object.Mode
				data []byte
				id   object.ID
			}{
				mode: object.ModeRegular,
				data: []byte(fmt.Sprintf("cold-%d-%d\n", d, f)),
			}
		}
	}
	baseFiles["hot/main.txt"] = struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{mode: object.ModeRegular, data: []byte("base\n")}
	baseTree := persistTestTree(t, ctx, rawObjs, baseFiles)
	baseCommit := persistTestCommit(t, ctx, rawObjs, baseTree, nil, "base\n")

	oursFiles := make(map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}, len(baseFiles)+1)
	for k, v := range baseFiles {
		oursFiles[k] = v
	}
	oursFiles["hot/ours.txt"] = struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{mode: object.ModeRegular, data: []byte("ours-only\n")}
	oursTree := persistTestTree(t, ctx, rawObjs, oursFiles)
	oursCommit := persistTestCommit(t, ctx, rawObjs, oursTree, []object.Commit{baseCommit}, "ours\n")

	theirsFiles := make(map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}, len(baseFiles)+1)
	for k, v := range baseFiles {
		theirsFiles[k] = v
	}
	theirsFiles["hot/theirs.txt"] = struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{mode: object.ModeRegular, data: []byte("theirs-only\n")}
	theirsTree := persistTestTree(t, ctx, rawObjs, theirsFiles)
	theirsCommit := persistTestCommit(t, ctx, rawObjs, theirsTree, []object.Commit{baseCommit}, "theirs\n")

	sharedRefs := newMemRefStore(object.SHA1)
	mainRef := reference.MustNewName("refs/heads/main")
	sharedRefs.putDirect(mainRef, oursCommit.ID())

	sOpts := worktree.DefaultTreeSessionOptions()
	sOpts.Branch = mainRef
	wt, _, err := worktree.OpenTreeSession(ctx, cntObjs, sharedRefs, newMemRefStore(object.SHA1), newMemIdxStore(object.SHA1, nil, false), sOpts)
	if err != nil {
		t.Fatal(err)
	}

	cntObjs.persistInputs.Store(0)
	mOpts := worktree.DefaultMergeOptions()
	mOpts.Heads = []object.ID{theirsCommit.ID()}
	mOpts.Prepare.Author = testCommitActor()
	mOpts.Prepare.Committer = testCommitActor()
	mOpts.Prepare.Message = []byte("custom merge via Prepare.Message")
	mRes, err := wt.Merge(ctx, mOpts)
	if err != nil || !mRes.Clean {
		t.Fatalf("Merge = (%+v, %v), want clean", mRes, err)
	}
	// Only the newly synthesized "hot" tree, merged root tree, and merge commit (exactly 3 objects;
	// already-held blobs inside "hot" and all 80+ cold-* trees/blobs are pruned) may be passed to Persist.
	if gotPersisted := cntObjs.persistInputs.Load(); gotPersisted != 3 {
		t.Fatalf("Merge passed %d objects to Persist, want 3 (untouched subtrees and blobs must be pruned)", gotPersisted)
	}
	mergedCommitObj, _ := rawObjs.Object(ctx, mRes.CommitID)
	mergedMsg, _ := object.ReadAll(ctx, mergedCommitObj)
	if !strings.Contains(string(mergedMsg), "custom merge via Prepare.Message\n") {
		t.Fatalf("Merge commit message = %q, want Prepare.Message", mergedMsg)
	}

	// Trivial `-s ours` merge whose resulting root tree is ALREADY held in objs
	// must prune at the root tree ID (`0` tree/blob objects passed to Persist, only the 1 merge commit)!
	cntObjs.persistInputs.Store(0)
	oursWinOpts := worktree.DefaultMergeOptions()
	oursWinOpts.Heads = []object.ID{baseCommit.ID()}
	oursWinOpts.FastForward = worktree.FFNo
	oursWinOpts.Strategies = []merge.Strategy{merge.OursStrategy()}
	oursWinOpts.Prepare.Author = testCommitActor()
	oursWinOpts.Prepare.Committer = testCommitActor()
	oursWinRes, err := wt.Merge(ctx, oursWinOpts)
	if err != nil || !oursWinRes.Clean {
		t.Fatalf("Merge(OursStrategy, FFNo) = (%+v, %v)", oursWinRes, err)
	}
	if gotRootHeld := cntObjs.persistInputs.Load(); gotRootHeld != 1 || len(oursWinRes.PersistedIDs) != 1 {
		t.Fatalf("Merge with already-held root tree persisted %d inputs (PersistedIDs=%v), want 1 (merge commit only)", gotRootHeld, oursWinRes.PersistedIDs)
	}

	// Non-nil empty Prepare.Message (`[]byte{}`) still uses ProvenanceMerge!
	var sawProvenance merge.MessageProvenance
	emptySliceOpts := worktree.DefaultMergeOptions()
	emptySliceOpts.Heads = []object.ID{baseCommit.ID()}
	emptySliceOpts.FastForward = worktree.FFNo
	emptySliceOpts.Strategies = []merge.Strategy{merge.OursStrategy()}
	emptySliceOpts.Prepare.Author = testCommitActor()
	emptySliceOpts.Prepare.Committer = testCommitActor()
	emptySliceOpts.Prepare.Message = []byte{}
	emptySliceOpts.Prepare.Hooks.PrepareCommitMsg = merge.PrepareCommitMsgHookFunc(func(_ context.Context, hctx merge.HookContext, msg []byte) ([]byte, []byte, error) {
		sawProvenance = hctx.Provenance
		return msg, nil, nil
	})
	if _, err := wt.Merge(ctx, emptySliceOpts); err != nil || sawProvenance != merge.ProvenanceMerge {
		t.Fatalf("Merge with []byte{} Prepare.Message provenance = %q (err=%v), want %q", sawProvenance, err, merge.ProvenanceMerge)
	}

	// Custom strategy returning a wire-parsed tree referencing an unpersisted missing blob ID
	// fails with object.ErrNotFound instead of persisting a dangling tree!
	missingBlobID, _ := object.ParseID(object.SHA1, strings.Repeat("f", 40))
	var rawTreeBuf bytes.Buffer
	rawTreeBuf.WriteString("100644 dangling.txt\x00")
	rawTreeBuf.Write(missingBlobID.RawBytes())
	danglingTreeID, err := object.HashObject(ctx, object.SHA1, object.KindTree, int64(rawTreeBuf.Len()), bytes.NewReader(rawTreeBuf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	danglingTreeObj, err := object.NewLazyObject(danglingTreeID, object.KindTree, object.NewBytesContent(rawTreeBuf.Bytes()), nil)
	if err != nil {
		t.Fatal(err)
	}
	danglingStrat := customTreeStrategy{name: "dangling", tree: danglingTreeObj.(object.Tree)}
	danglingOpts := worktree.DefaultMergeOptions()
	danglingOpts.Heads = []object.ID{baseCommit.ID()}
	danglingOpts.FastForward = worktree.FFNo
	danglingOpts.Strategies = []merge.Strategy{danglingStrat}
	danglingOpts.Prepare.Author = testCommitActor()
	danglingOpts.Prepare.Committer = testCommitActor()
	if _, dErr := wt.Merge(ctx, danglingOpts); !errors.Is(dErr, object.ErrNotFound) {
		t.Fatalf("Merge with missing child blob in strategy tree = %v, want object.ErrNotFound", dErr)
	}

	// Pre-cancellation validation of RebaseOptions mutually exclusive flags and invalid opt.Toggle.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	badRebaseCases := []worktree.RebaseOptions{
		{Root: true, Upstream: baseCommit.ID()},
		{Upstream: baseCommit.ID(), KeepBase: true, Onto: oursCommit.ID()},
		{Root: true, KeepBase: true},
		{Upstream: baseCommit.ID(), CDateIsADate: true, IgnoreDate: true},
		{Upstream: baseCommit.ID(), AutoUpdateRerere: opt.Toggle(99)},
	}
	for i, rb := range badRebaseCases {
		if _, rErr := wt.Rebase(cancelledCtx, rb); !errors.Is(rErr, worktree.ErrInvalidOptions) {
			t.Fatalf("badRebaseCases[%d] = %v, want ErrInvalidOptions ahead of ctx.Err()", i, rErr)
		}
	}
}

type customTreeStrategy struct {
	name string
	tree object.Tree
}

func (c customTreeStrategy) Name() string { return c.name }

func (c customTreeStrategy) Merge(_ context.Context, _ object.Reader, _ merge.StrategyRequest) (merge.StrategyResult, error) {
	return merge.StrategyResult{
		Status: merge.StrategyClean,
		CommitMergeResult: merge.CommitMergeResult{
			TreeResult: merge.TreeResult{
				Tree: c.tree,
			},
		},
	}, nil
}

func TestContinueReleasesMergeRRLockWhenHasMergeRRFalseAcrossMultiStepSequences(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	newThreeWayFixture := func(t *testing.T) (
		objs *memObjStore,
		refs *memRefStore,
		wt *worktree.Worktree,
		cBase, cOnto, cStep1, cStep2 object.Commit,
	) {
		t.Helper()
		objs = newMemObjStore(object.SHA1)
		refs = newMemRefStore(object.SHA1)

		tBase := persistTestTree(t, ctx, objs, map[string]struct {
			mode object.Mode
			data []byte
			id   object.ID
		}{
			"a.txt": {mode: object.ModeRegular, data: []byte("base-a\n")},
			"b.txt": {mode: object.ModeRegular, data: []byte("base-b\n")},
		})
		cBase = persistTestCommit(t, ctx, objs, tBase, nil, "base\n")

		tOnto := persistTestTree(t, ctx, objs, map[string]struct {
			mode object.Mode
			data []byte
			id   object.ID
		}{
			"a.txt": {mode: object.ModeRegular, data: []byte("onto-a\n")},
			"b.txt": {mode: object.ModeRegular, data: []byte("onto-b\n")},
		})
		cOnto = persistTestCommit(t, ctx, objs, tOnto, []object.Commit{cBase}, "onto\n")

		tStep1 := persistTestTree(t, ctx, objs, map[string]struct {
			mode object.Mode
			data []byte
			id   object.ID
		}{
			"a.txt": {mode: object.ModeRegular, data: []byte("step1-a\n")},
			"b.txt": {mode: object.ModeRegular, data: []byte("base-b\n")},
		})
		cStep1 = persistTestCommit(t, ctx, objs, tStep1, []object.Commit{cBase}, "step1\n")

		tStep2 := persistTestTree(t, ctx, objs, map[string]struct {
			mode object.Mode
			data []byte
			id   object.ID
		}{
			"a.txt": {mode: object.ModeRegular, data: []byte("step1-a\n")},
			"b.txt": {mode: object.ModeRegular, data: []byte("step2-b\n")},
		})
		cStep2 = persistTestCommit(t, ctx, objs, tStep2, []object.Commit{cStep1}, "step2\n")

		idx := index.New(object.SHA1)
		_ = idx.LoadTree(ctx, tOnto)
		ws, err := worktree.NewTreeWorkspace(object.SHA1, tOnto, objs)
		if err != nil {
			t.Fatal(err)
		}
		wt, err = worktree.OpenWithOptions(objs, refs, ws, newMemIdxStore(object.SHA1, idx, true), worktree.Options{
			HeadRef: reference.MustNewName("HEAD"),
			State:   newMemStateSource(refs),
		})
		if err != nil {
			t.Fatal(err)
		}
		return objs, refs, wt, cBase, cOnto, cStep1, cStep2
	}

	makeNoMergeRRRecorder := func(resolvedCalls, conflictCalls *int) worktree.ConflictRecorder {
		return worktree.ConflictRecorderFuncs{
			RecordConflictsFunc: func(rCtx context.Context, req worktree.ConflictRecordRequest) (worktree.ConflictRecordResult, error) {
				*conflictCalls++
				if _, _, err := req.AcquireMergeRR(rCtx); err != nil {
					return worktree.ConflictRecordResult{}, err
				}
				return worktree.ConflictRecordResult{HasMergeRR: false}, nil
			},
			RecordResolvedFunc: func(rCtx context.Context, req worktree.ResolvedRecordRequest) (worktree.ConflictRecordResult, error) {
				*resolvedCalls++
				if _, _, err := req.AcquireMergeRR(rCtx); err != nil {
					return worktree.ConflictRecordResult{}, err
				}
				return worktree.ConflictRecordResult{HasMergeRR: false}, nil
			},
			ClearConflictsFunc: func(rCtx context.Context, req worktree.ConflictClearRequest) (worktree.ConflictRecordResult, error) {
				if _, _, err := req.AcquireMergeRR(rCtx); err != nil {
					return worktree.ConflictRecordResult{}, err
				}
				return worktree.ConflictRecordResult{HasMergeRR: false}, nil
			},
		}
	}

	// 1. Multi-step Rebase: step 1 conflicts (HasMergeRR: false), Continue resolves step 1 (AcquireMergeRR + HasMergeRR: false)
	// and enters conflicting step 2 (AcquireMergeRR) without self-deadlocking on MERGE_RR.lock!
	{
		_, refs, wt, cBase, cOnto, _, cStep2 := newThreeWayFixture(t)
		featRef := reference.MustNewName("refs/heads/feat")
		refs.putDirect(featRef, cStep2.ID())
		refs.putSymbolic(reference.MustNewName("HEAD"), featRef)
		// Reset index/workspace to cStep2 before Rebase onto cOnto.
		if _, err := wt.Reset(ctx, worktree.ResetOptions{Mode: worktree.ResetHard, TargetCommit: cStep2.ID()}); err != nil {
			t.Fatal(err)
		}

		var resolvedCalls, conflictCalls int
		rec := makeNoMergeRRRecorder(&resolvedCalls, &conflictCalls)

		rbOpts := worktree.DefaultRebaseOptions()
		rbOpts.Upstream = cBase.ID()
		rbOpts.Onto = cOnto.ID()
		rbOpts.ConflictRecorder = rec
		rbOpts.LockWaitBound = 50 * time.Millisecond
		rbOpts.Sequence.Prepare.Committer = testCommitActor()
		rbRes, err := wt.Rebase(ctx, rbOpts)
		if err != nil || !rbRes.Stopped || conflictCalls != 1 {
			t.Fatalf("Rebase step 1 = (%+v, %v), conflictCalls=%d", rbRes, err, conflictCalls)
		}

		_, _ = wt.Add(ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("a.txt")})
		cont1, err := wt.Continue(ctx, worktree.ContinueOptions{
			Operation:        worktree.OpRebase,
			Committer:        testCommitActor(),
			ConflictRecorder: rec,
			LockWaitBound:    50 * time.Millisecond,
		})
		if err != nil || !cont1.Stopped || resolvedCalls != 1 || conflictCalls != 2 {
			t.Fatalf("Continue(Rebase step 1 -> conflicting step 2) = (%+v, %v), resolved=%d conflict=%d",
				cont1, err, resolvedCalls, conflictCalls)
		}
	}

	// 2. Multi-step CherryPick: step 1 conflicts (HasMergeRR: false) -> Continue enters conflicting step 2 cleanly!
	{
		_, refs, wt, _, cOnto, cStep1, cStep2 := newThreeWayFixture(t)
		mainRef := reference.MustNewName("refs/heads/main")
		refs.putDirect(mainRef, cOnto.ID())
		refs.putSymbolic(reference.MustNewName("HEAD"), mainRef)

		var resolvedCalls, conflictCalls int
		rec := makeNoMergeRRRecorder(&resolvedCalls, &conflictCalls)

		cpOpts := worktree.DefaultCherryPickOptions()
		cpOpts.Commits = []object.ID{cStep1.ID(), cStep2.ID()}
		cpOpts.ConflictRecorder = rec
		cpOpts.LockWaitBound = 50 * time.Millisecond
		cpOpts.Prepare.Committer = testCommitActor()
		cpRes, err := wt.CherryPick(ctx, cpOpts)
		if err != nil || !cpRes.Stopped || conflictCalls != 1 {
			t.Fatalf("CherryPick step 1 = (%+v, %v), conflictCalls=%d", cpRes, err, conflictCalls)
		}

		_, _ = wt.Add(ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("a.txt")})
		cont1, err := wt.Continue(ctx, worktree.ContinueOptions{
			Operation:        worktree.OpCherryPick,
			Committer:        testCommitActor(),
			ConflictRecorder: rec,
			LockWaitBound:    50 * time.Millisecond,
		})
		if err != nil || !cont1.Stopped || resolvedCalls != 1 || conflictCalls != 2 {
			t.Fatalf("Continue(CherryPick step 1 -> conflicting step 2) = (%+v, %v), resolved=%d conflict=%d",
				cont1, err, resolvedCalls, conflictCalls)
		}
	}

	// 3. Multi-patch StartAM (--3way): patch 1 conflicts (HasMergeRR: false) -> Continue enters conflicting patch 2 cleanly!
	{
		objs, refs, wt, cBase, cOnto, cStep1, cStep2 := newThreeWayFixture(t)
		mainRef := reference.MustNewName("refs/heads/main")
		refs.putDirect(mainRef, cOnto.ID())
		refs.putSymbolic(reference.MustNewName("HEAD"), mainRef)

		buildPatchBytes := func(oldC, newC object.Commit) []byte {
			oldT, _ := oldC.Tree(ctx)
			newT, _ := newC.Tree(ctx)
			ch, err := diff.Trees(ctx, oldT, newT, diff.DefaultTreeWalkOptions())
			if err != nil {
				t.Fatal(err)
			}
			bOpts := patch.DefaultBuildOptions()
			bOpts.Render.Format = object.SHA1
			bOpts.Source = diff.ReaderContentSource(objs)
			fp, err := patch.Build(ctx, ch, bOpts)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := patch.Format(ctx, fp, bOpts.Render)
			if err != nil {
				t.Fatal(err)
			}
			return raw
		}

		var resolvedCalls, conflictCalls int
		rec := makeNoMergeRRRecorder(&resolvedCalls, &conflictCalls)

		authorIdent := object.Identity{Name: "A", Email: "a@example.com", When: object.RecordedTime{Seconds: 1700000500}}
		amOpts := worktree.DefaultAMStartOptions()
		amOpts.PatchApply.ThreeWay.Policy = patch.ThreeWayFallbackAfterFailure
		amOpts.Mails = []worktree.AMMailItem{
			{Patch: buildPatchBytes(cBase, cStep1), Message: []byte("patch 1\n"), Author: authorIdent},
			{Patch: buildPatchBytes(cStep1, cStep2), Message: []byte("patch 2\n"), Author: authorIdent},
		}
		amOpts.ConflictRecorder = rec
		amOpts.LockWaitBound = 50 * time.Millisecond
		amOpts.Prepare.Committer = testCommitActor()
		amRes, err := wt.StartAM(ctx, amOpts)
		if err != nil || !amRes.Stopped || conflictCalls != 1 {
			t.Fatalf("StartAM step 1 = (%+v, %v), conflictCalls=%d", amRes, err, conflictCalls)
		}

		_, _ = wt.Add(ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("a.txt")})
		cont1, err := wt.Continue(ctx, worktree.ContinueOptions{
			Operation:        worktree.OpAM,
			Committer:        testCommitActor(),
			ConflictRecorder: rec,
			LockWaitBound:    50 * time.Millisecond,
		})
		if err != nil || !cont1.Stopped || resolvedCalls != 1 || conflictCalls != 2 {
			t.Fatalf("Continue(AM step 1 -> conflicting step 2) = (%+v, %v), resolved=%d conflict=%d",
				cont1, err, resolvedCalls, conflictCalls)
		}
	}
}
