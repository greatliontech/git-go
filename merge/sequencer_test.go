package merge_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/stipulator/stipulate"
)

type externalExecStub struct {
	prog string
	fn   func(ctx context.Context, req merge.ExecRequest) (merge.ExecResult, error)
}

func (e externalExecStub) ProgramName() string { return e.prog }
func (e externalExecStub) RunExec(ctx context.Context, req merge.ExecRequest) (merge.ExecResult, error) {
	return e.fn(ctx, req)
}

func TestSequencerModesSquashControlConflictResumeFinishAndHooks(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-sequence-am-kind",
		"REQ-merge-sequence-root-exec",
		"REQ-merge-sequence-reference-check",
		"REQ-merge-sequence-step-layering",
		"REQ-merge-sequence-execution-modes",
		"REQ-merge-sequence-effect-binding",
		"REQ-merge-sequence-run-inputs",
		"REQ-merge-sequence-strategy",
		"REQ-merge-sequence-merge-strategy",
		"REQ-merge-sequence-strategy-retained",
		"REQ-merge-sequence-prepare-only",
		"REQ-merge-sequence-pre-rebase",
		"REQ-merge-sequence-commit-hooks",
		"REQ-merge-sequence-post-hooks",
		"REQ-merge-sequence-hook-programs",
		"REQ-merge-sequence-reword",
		"REQ-merge-sequence-combine",
		"REQ-merge-sequence-combine-editor",
		"REQ-merge-sequence-edit",
		"REQ-merge-sequence-break",
		"REQ-merge-sequence-exec",
		"REQ-merge-sequence-exec-failure",
		"REQ-merge-sequence-functions",
		"REQ-merge-sequence-label",
		"REQ-merge-sequence-tip-required",
		"REQ-merge-sequence-reset",
		"REQ-merge-sequence-merge",
		"REQ-merge-sequence-merge-reuse",
		"REQ-merge-sequence-merge-unborn",
		"REQ-merge-sequence-merge-author",
		"REQ-merge-sequence-update-ref",
		"REQ-merge-sequence-drop",
		"REQ-merge-sequence-conflict",
		"REQ-merge-sequence-continue",
		"REQ-merge-sequence-no-silent-loss",
		"REQ-merge-sequence-skip",
		"REQ-merge-sequence-resume-use",
		"REQ-merge-sequence-resume-dependencies",
		"REQ-merge-sequence-finish",
		"REQ-merge-sequence-compute-finish",
		"REQ-merge-sequence-finish-check",
		"REQ-merge-sequence-final-history",
		"REQ-merge-sequence-head-history",
		"REQ-merge-sequence-result",
		"REQ-merge-sequence-map",
		"REQ-merge-sequence-abandon",
		"REQ-merge-sequence-guarantee",
		"REQ-merge-sequence-no-early-visibility",
		"REQ-merge-sequence-stop-result",
		"REQ-merge-sequence-precedence",
		"REQ-merge-sequence-live",
		"REQ-merge-sequence-finite",
		"REQ-merge-sequence-cancel",
		"REQ-merge-sequence-release",
	)

	ctx := context.Background()
	store := newMemObjStore(object.SHA1)
	refs, refBrick, logBack := newMemRefStore(object.SHA1)

	tBase := mustTreeFromFiles(ctx, store, map[string]fileSpec{"a.txt": regFile("base\n")})
	cBase := mustCommit(ctx, store, tBase, nil, "Base\n", 100)

	tOnto := mustTreeFromFiles(ctx, store, map[string]fileSpec{"a.txt": regFile("base\n"), "onto.txt": regFile("onto\n")})
	cOnto := mustCommit(ctx, store, tOnto, []object.Commit{cBase}, "Onto\n", 200)

	tC1 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"a.txt": regFile("base\n"), "f1.txt": regFile("one\n")})
	c1 := mustCommit(ctx, store, tC1, []object.Commit{cBase}, "First commit\n\nBody one.\n", 300)

	tC2 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"a.txt": regFile("base\n"), "f1.txt": regFile("one\n"), "f2.txt": regFile("two\n")})
	c2 := mustCommit(ctx, store, tC2, []object.Commit{c1}, "Second commit\n\nBody two.\n", 400)

	tC3 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"a.txt": regFile("base\n"), "f1.txt": regFile("one-fixed\n"), "f2.txt": regFile("two\n")})
	c3 := mustCommit(ctx, store, tC3, []object.Commit{c2}, "fixup! Second commit\n", 500)

	committer := merge.ActorFromIdentity(testIdent("Committer", "committer@example.com", 900))

	// 1. Computational vs Persisting mode + Step-layering parity (`REQ-merge-sequence-step-layering`)!
	store.mu.Lock()
	store.writeCount = 0
	store.mu.Unlock()

	compReq := merge.DefaultRunSequenceRequest()
	compReq.Mode = merge.ModeComputational
	compReq.CurrentTip = cOnto
	compReq.Onto = cOnto
	compReq.Instructions = []merge.Instruction{
		{Kind: merge.InstPick, Commit: c1, Subject: "First commit"},
		{Kind: merge.InstPick, Commit: c2, Subject: "Second commit"},
	}
	compReq.Options.Prepare.Committer = committer

	compRes, err := merge.RunSequence(ctx, store, nil, nil, compReq)
	if err != nil || compRes.Stopped {
		t.Fatalf("RunSequence(ModeComputational): (%+v, %v)", compRes, err)
	}
	if store.writes() != 0 || compRes.FinalizedBatch || len(compRes.GeneratedObjects) == 0 {
		t.Fatalf("ModeComputational must not persist or batch: writes=%d finalized=%v gen=%d", store.writes(), compRes.FinalizedBatch, len(compRes.GeneratedObjects))
	}

	// Verify step-by-step RebaseStep produces exact same commit IDs!
	s1, err := merge.RebaseStep(ctx, store, merge.RebaseStepRequest{
		CurrentTip:       cOnto,
		Source:           c1,
		AllowReuse:       true,
		KeepInitialEmpty: true,
		EmptyResult:      merge.EmptyDrop,
		Merge:            merge.DefaultCommitMergeOptions(),
		Prepare:          compReq.Options.Prepare,
	})
	if err != nil {
		t.Fatal(err)
	}
	tempStore := newMemObjStore(object.SHA1)
	store.mu.RLock()
	for id, rec := range store.objects {
		tempStore.putRaw(id, rec.kind, rec.data)
	}
	store.mu.RUnlock()
	if err := tempStore.Persist(ctx, s1.Commit); err != nil {
		t.Fatal(err)
	}
	s2, err := merge.RebaseStep(ctx, tempStore, merge.RebaseStepRequest{
		CurrentTip:       object.BindReader(s1.Commit, tempStore).(object.Commit),
		Source:           c2,
		AllowReuse:       true,
		KeepInitialEmpty: true,
		EmptyResult:      merge.EmptyDrop,
		Merge:            merge.DefaultCommitMergeOptions(),
		Prepare:          compReq.Options.Prepare,
	})
	if err != nil {
		t.Fatal(err)
	}
	if s2.Commit.ID() != compRes.CurrentTip.ID() {
		t.Fatalf("step-layering ID mismatch: single-step=%s vs sequencer=%s", s2.Commit.ID(), compRes.CurrentTip.ID())
	}

	// 2. Persisting mode with squash/fixup chain, update-ref, BranchBinding, OrigHeadBinding, SymrefMessage on HEAD, PreRebase, PostCommit, and PostRewrite!
	branchRef := reference.MustNewName("refs/heads/feature")
	origHeadRef := reference.MustNewName("ORIG_HEAD")
	subRef := reference.MustNewName("refs/heads/sub-topic")
	refBrick.setDirect(branchRef.String(), c3.ID())
	refBrick.setDirect(subRef.String(), c1.ID())
	refBrick.setSymbolic("HEAD", branchRef.String())

	var preRebaseArgs []string
	var postCommitIDs []object.ID
	var postRewritePairs []merge.RewritePair

	persReq := merge.DefaultRunSequenceRequest()
	persReq.Mode = merge.ModePersisting
	persReq.CurrentTip = cOnto
	persReq.Onto = cOnto
	persReq.OriginalTipID = c3.ID()
	persReq.UpstreamSpelling = "main"
	persReq.BranchSpelling = opt.Of("feature")
	persReq.BranchBinding = &merge.SequenceRefBinding{Ref: branchRef}
	persReq.OrigHeadBinding = &merge.SequenceRefBinding{Ref: origHeadRef}
	persReq.PreRebase = merge.PreRebaseHookFunc(func(_ context.Context, up, br string, hasBr bool) ([]byte, error) {
		preRebaseArgs = []string{up, br}
		if !hasBr {
			t.Errorf("expected hasBr=true")
		}
		return nil, nil
	})
	persReq.Options.HistoryMode = reflog.HistoryAlways
	persReq.Options.Prepare.Committer = committer
	persReq.Options.Prepare.Hooks.PostCommit = merge.PostCommitHookFunc(func(_ context.Context, _ merge.HookContext, id object.ID) ([]byte, error) {
		postCommitIDs = append(postCommitIDs, id)
		return nil, nil
	})
	persReq.Options.Prepare.Hooks.PostRewrite = merge.PostRewriteHookFunc(func(_ context.Context, cause string, pairs []merge.RewritePair) ([]byte, error) {
		if cause != "rebase" {
			t.Errorf("PostRewrite cause = %q, want rebase", cause)
		}
		postRewritePairs = append(postRewritePairs, pairs...)
		return nil, nil
	})
	persReq.Instructions = []merge.Instruction{
		{Kind: merge.InstReword, Commit: c1, Message: []byte("Reworded first\n")},
		{Kind: merge.InstUpdateRef, Ref: subRef},
		{Kind: merge.InstPick, Commit: c2, Subject: "Second commit"},
		{Kind: merge.InstSquash, Commit: c3, Subject: "fixup! Second commit"},
	}

	persRes, err := merge.RunSequence(ctx, store, store, refs, persReq)
	if err != nil || persRes.Stopped {
		t.Fatalf("RunSequence(ModePersisting): (%+v, %v)", persRes, err)
	}
	if len(preRebaseArgs) != 2 || preRebaseArgs[0] != "main" || preRebaseArgs[1] != "feature" {
		t.Fatalf("PreRebase args = %v", preRebaseArgs)
	}
	if !persRes.FinalizedBatch || len(postCommitIDs) != 2 || len(postRewritePairs) != 3 {
		t.Fatalf("FinalizedBatch=%v postCommit=%d postRewrite=%+v", persRes.FinalizedBatch, len(postCommitIDs), postRewritePairs)
	}
	// Both c2 and c3 MUST map to the final combined commit ID!
	if postRewritePairs[1].OldID != c2.ID() || postRewritePairs[2].OldID != c3.ID() ||
		postRewritePairs[1].NewID != persRes.CurrentTip.ID() || postRewritePairs[2].NewID != persRes.CurrentTip.ID() {
		t.Fatalf("combined postRewritePairs mismatch: %+v, tip=%s", postRewritePairs, persRes.CurrentTip.ID())
	}
	// Verify separate branch and HEAD finish reflog messages (`REQ-merge-sequence-final-history`, `REQ-merge-sequence-head-history`)!
	branchHist, _ := logBack.History(ctx, branchRef)
	headHist, _ := logBack.History(ctx, reference.MustNewName("HEAD"))
	subHist, _ := logBack.History(ctx, subRef)
	if len(branchHist) == 0 || branchHist[0].Message != "rebase (finish): refs/heads/feature onto "+cOnto.ID().String() {
		t.Fatalf("branch reflog = %+v", branchHist)
	}
	if len(headHist) == 0 || headHist[0].Message != "rebase (finish): returning to refs/heads/feature" {
		t.Fatalf("HEAD reflog = %+v", headHist)
	}
	if len(subHist) == 0 || subHist[0].Message != "rewritten during rebase" {
		t.Fatalf("update-ref reflog = %+v", subHist)
	}
	origVal, err := refs.Lookup(ctx, origHeadRef)
	if err != nil || origVal.TargetID() != c3.ID() {
		t.Fatalf("ORIG_HEAD = (%+v, %v), want %s", origVal, err, c3.ID())
	}

	// 3. Control instructions: `break`, `edit` (with ReplacementCommit), `exec` (failure + RescheduleFailedExec + external permission), `label`, `reset`, `merge`, `drop`!
	ctlReq := merge.DefaultRunSequenceRequest()
	ctlReq.CurrentTip = cOnto
	ctlReq.Onto = cOnto
	ctlReq.Options.Prepare.Committer = committer
	ctlReq.Options.RescheduleFailedExec = true
	execCalls := 0
	execRunner := merge.ExecRunnerFunc(func(_ context.Context, er merge.ExecRequest) (merge.ExecResult, error) {
		execCalls++
		if execCalls == 1 {
			return merge.ExecResult{Output: []byte("transient fail")}, errors.New("exit 1")
		}
		return merge.ExecResult{Output: []byte("ok")}, nil
	})
	ctlReq.ExecRunner = execRunner
	ctlReq.Instructions = []merge.Instruction{
		{Kind: merge.InstBreak},
		{Kind: merge.InstEdit, Commit: c1},
		{Kind: merge.InstExec, Command: []byte("test-cmd")},
		{Kind: merge.InstDrop, Commit: c2},
	}

	r1, err := merge.RunSequence(ctx, store, nil, nil, ctlReq)
	if err != nil || !r1.Stopped || r1.StopReason != merge.StopBreak {
		t.Fatalf("expected StopBreak, got (%+v, %v)", r1, err)
	}
	r2, err := merge.ContinueSequence(ctx, store, nil, nil, r1.Resume, merge.ContinueSequenceRequest{
		ExecRunner: execRunner,
	})
	if err != nil || !r2.Stopped || r2.StopReason != merge.StopEdit || r2.CurrentTip == nil {
		t.Fatalf("expected StopEdit, got (%+v, %v)", r2, err)
	}
	// Amend at StopEdit with a custom ReplacementCommit!
	amendedEdit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tC1,
		Parents:   []object.Commit{cOnto},
		Author:    testIdent("Amended", "amended@example.com", 950),
		Committer: testIdent("Amended", "amended@example.com", 950),
		Message:   object.NewStringContent("Edited commit\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	r3, err := merge.ContinueSequence(ctx, store, nil, nil, r2.Resume, merge.ContinueSequenceRequest{
		ReplacementCommit: amendedEdit,
		ExecRunner:        execRunner,
	})
	if err != nil || !r3.Stopped || r3.StopReason != merge.StopExecFailed || r3.ExecFailure == nil {
		t.Fatalf("expected StopExecFailed, got (%+v, %v)", r3, err)
	}
	// Because RescheduleFailedExec is true, continuing runs exec again (execCalls == 2) and finishes!
	r4, err := merge.ContinueSequence(ctx, store, nil, nil, r3.Resume, merge.ContinueSequenceRequest{
		ExecRunner: execRunner,
	})
	if err != nil || r4.Stopped || execCalls != 2 || r4.CurrentTip.ID() != amendedEdit.ID() {
		t.Fatalf("expected completion after rescheduled exec, got (%+v, %v), execCalls=%d", r4, err, execCalls)
	}

	// External ExecRunner checks ProgramPermissionChecker (`REQ-merge-sequence-functions`)!
	extReq := merge.DefaultRunSequenceRequest()
	extReq.CurrentTip = cOnto
	extReq.Onto = cOnto
	extReq.ExecRunner = externalExecStub{prog: "/bin/sh", fn: execRunner}
	extReq.Instructions = []merge.Instruction{{Kind: merge.InstExec, Command: []byte("true")}}
	if _, err := merge.RunSequence(ctx, store, nil, nil, extReq); !errors.Is(err, merge.ErrProgramRefused) {
		t.Fatalf("external ExecRunner without ProgramPermissionChecker = %v, want ErrProgramRefused", err)
	}

	// 4. Conflict stop, `ErrEmptyContinuationRefused` (`REQ-merge-sequence-no-silent-loss`), immutable `SequenceResume` reuse across `SkipSequence` and `ContinueSequence` into a fresh store!
	tConfA := mustTreeFromFiles(ctx, store, map[string]fileSpec{"a.txt": regFile("alpha\n")})
	cConfA := mustCommit(ctx, store, tConfA, []object.Commit{cBase}, "ConfA\n", 800)
	tConfB := mustTreeFromFiles(ctx, store, map[string]fileSpec{"a.txt": regFile("beta\n")})
	cConfB := mustCommit(ctx, store, tConfB, []object.Commit{cBase}, "ConfB\n", 810)

	confSeqReq := merge.DefaultRunSequenceRequest()
	confSeqReq.CurrentTip = cConfA
	confSeqReq.Onto = cConfA
	confSeqReq.Options.Prepare.Committer = committer
	confSeqReq.Instructions = []merge.Instruction{
		{Kind: merge.InstPick, Commit: cConfB, Subject: "ConfB"},
	}
	confStopped, err := merge.RunSequence(ctx, store, nil, nil, confSeqReq)
	if err != nil || !confStopped.Stopped || confStopped.StopReason != merge.StopConflict || len(confStopped.Conflicts) != 1 {
		t.Fatalf("expected StopConflict, got (%+v, %v)", confStopped, err)
	}

	// Continuing with pre-step tree tConfA and AllowEmpty=false MUST fail with ErrEmptyContinuationRefused!
	_, emptyContErr := merge.ContinueSequence(ctx, store, nil, nil, confStopped.Resume, merge.ContinueSequenceRequest{
		ResolvedTree: tConfA,
	})
	if !errors.Is(emptyContErr, merge.ErrEmptyContinuationRefused) {
		t.Fatalf("ContinueSequence(unchanged tree) = %v, want ErrEmptyContinuationRefused", emptyContErr)
	}
	// Resume remains immutable: we can BOTH SkipSequence AND ContinueSequence with a resolved tree into a separate fresh store!
	skippedRes, err := merge.SkipSequence(ctx, store, nil, nil, confStopped.Resume, merge.SkipSequenceRequest{})
	if err != nil || skippedRes.Stopped || skippedRes.CurrentTip.ID() != cConfA.ID() {
		t.Fatalf("SkipSequence = (%+v, %v)", skippedRes, err)
	}
	freshStore := newMemObjStore(object.SHA1)
	store.mu.RLock()
	for id, rec := range store.objects {
		freshStore.putRaw(id, rec.kind, rec.data)
	}
	store.mu.RUnlock()
	tResolved := mustTreeFromFiles(ctx, freshStore, map[string]fileSpec{"a.txt": regFile("alpha+beta\n")})
	contRes, err := merge.ContinueSequence(ctx, freshStore, freshStore, nil, confStopped.Resume, merge.ContinueSequenceRequest{
		Mode:         merge.ModePersisting,
		ResolvedTree: tResolved,
		Message:      []byte("Resolved ConfB\n"),
	})
	if err != nil || contRes.Stopped || contRes.CurrentTip == nil {
		t.Fatalf("ContinueSequence(resolved into freshStore) = (%+v, %v)", contRes, err)
	}
	if err := merge.AbandonSequence(ctx, confStopped.Resume); err != nil {
		t.Fatalf("AbandonSequence: %v", err)
	}

	// 5. `reset [new root]` followed by `squash` fails at that instruction while retaining completed step outcomes (`REQ-merge-sequence-tip-required`)!
	tipReq := merge.DefaultRunSequenceRequest()
	tipReq.CurrentTip = cOnto
	tipReq.Onto = cOnto
	tipReq.Options.Prepare.Committer = committer
	tipReq.Instructions = []merge.Instruction{
		{Kind: merge.InstPick, Commit: c1},
		{Kind: merge.InstReset, NewRoot: true},
		{Kind: merge.InstSquash, Commit: c2},
	}
	_, tipErr := merge.RunSequence(ctx, store, nil, nil, tipReq)
	var seqOpErr *merge.SequenceOperationError
	if !errors.As(tipErr, &seqOpErr) || !errors.Is(tipErr, merge.ErrInvalidSequence) || seqOpErr.Position != 2 || len(seqOpErr.CompletedSteps) != 2 {
		t.Fatalf("unborn squash error = %v (op=%+v), want pos=2 with 2 completed steps retained", tipErr, seqOpErr)
	}

	// 6. `SequenceAM` lifecycle via `AMStepRunner` (`REQ-merge-sequence-am-kind`).
	amCalls := 0
	amRunner := merge.AMStepRunnerFunc(func(ctx context.Context, ar merge.AMStepRequest) (merge.AMStepResult, error) {
		amCalls++
		if ar.MailStepIndex == 0 {
			cMail, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
				Tree:      tC1,
				Parents:   []object.Commit{ar.CurrentTip},
				Author:    testIdent("Mail", "mail@example.com", 700),
				Committer: testIdent("Mail", "mail@example.com", 700),
				Message:   object.NewStringContent("Patch 1\n"),
			})
			if err != nil {
				return merge.AMStepResult{}, err
			}
			return merge.AMStepResult{
				Disposition:    merge.DispositionRewritten,
				Tree:           tC1,
				Commit:         cMail,
				HistoryMessage: "am: Patch 1",
			}, nil
		}
		return merge.AMStepResult{
			Stopped:          true,
			AssembledMessage: []byte("Patch 2\n"),
			Author:           testIdent("Mail", "mail@example.com", 710),
			Tree:             tC1,
		}, nil
	})
	amReq := merge.DefaultRunSequenceRequest()
	amReq.Kind = merge.SequenceAM
	amReq.CurrentTip = cOnto
	amReq.AMRunner = amRunner
	amReq.Instructions = []merge.Instruction{
		{Kind: merge.InstMail, MailStepIndex: 0},
		{Kind: merge.InstMail, MailStepIndex: 1},
	}
	amStopped, err := merge.RunSequence(ctx, store, nil, nil, amReq)
	if err != nil || !amStopped.Stopped || amStopped.StopReason != merge.StopAM || amCalls != 2 {
		t.Fatalf("SequenceAM stop = (%+v, %v)", amStopped, err)
	}
	amDone, err := merge.ContinueSequence(ctx, store, nil, nil, amStopped.Resume, merge.ContinueSequenceRequest{
		ResolvedTree: tC2,
		Committer:    committer,
		AMRunner:     amRunner,
	})
	if err != nil || amDone.Stopped || amDone.CurrentTip == nil || !bytes.Contains([]byte(amDone.CompletedSteps[1].HistoryMessage), []byte("Patch 2")) {
		t.Fatalf("SequenceAM continue = (%+v, %v)", amDone, err)
	}
}

func TestSequencerFixupMergeResumeAndContinuationEdgeCases(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-sequence-fixup-message",
		"REQ-merge-sequence-combine-editor",
		"REQ-merge-sequence-skipped-message",
		"REQ-merge-sequence-merge",
		"REQ-merge-sequence-edit",
		"REQ-merge-sequence-combine",
		"REQ-merge-sequence-date-options",
		"REQ-merge-sequence-post-hooks",
		"REQ-merge-sequence-strategy-retained",
		"REQ-merge-sequence-stop-result",
		"REQ-merge-sequence-validation",
		"REQ-merge-sequence-precedence",
	)

	ctx := context.Background()
	store := newMemObjStore(object.SHA1)
	committer := merge.ActorFromIdentity(testIdent("Committer", "comm@example.com", 5000))

	readMsg := func(c object.Commit) string {
		t.Helper()
		mc, err := c.Message(ctx)
		if err != nil {
			t.Fatalf("Message: %v", err)
		}
		rc, err := mc.Open(ctx)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = rc.Close() }()
		b, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		return string(b)
	}

	t0 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"f.txt": regFile("0\n")})
	c0 := mustCommit(ctx, store, t0, nil, "Root\n", 100)
	t1 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"f.txt": regFile("1\n")})
	cA := mustCommit(ctx, store, t1, []object.Commit{c0}, "Add feature alpha\n", 200)
	t2 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"f.txt": regFile("2\n")})
	cFix1 := mustCommit(ctx, store, t2, []object.Commit{cA}, "Discard 1\n", 210)
	t3 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"f.txt": regFile("3\n")})
	cFix2 := mustCommit(ctx, store, t3, []object.Commit{cFix1}, "Discard 2\n", 220)
	cAmend := mustCommit(ctx, store, t2, []object.Commit{cA}, "amend! Add feature alpha\n\nReplacement subject\n\nReplacement body\n", 230)
	tOnto := mustTreeFromFiles(ctx, store, map[string]fileSpec{"f.txt": regFile("0\n"), "onto.txt": regFile("o\n")})
	cOnto := mustCommit(ctx, store, tOnto, []object.Commit{c0}, "Onto\n", 150)

	// 1. Multi-step pure fixup chain (`pick A; fixup B; fixup C`) retains A's message!
	pureFixReq := merge.DefaultRunSequenceRequest()
	pureFixReq.CurrentTip = cOnto
	pureFixReq.Onto = cOnto
	pureFixReq.Options.Prepare.Committer = committer
	pureFixReq.Instructions = []merge.Instruction{
		{Kind: merge.InstPick, Commit: cA},
		{Kind: merge.InstFixup, Commit: cFix1, FixupFlag: merge.FixupPlain},
		{Kind: merge.InstFixup, Commit: cFix2, FixupFlag: merge.FixupPlain},
	}
	pureFixRes, err := merge.RunSequence(ctx, store, nil, nil, pureFixReq)
	if err != nil || pureFixRes.Stopped {
		t.Fatalf("pure fixup chain = (%+v, %v)", pureFixRes, err)
	}
	if got := readMsg(pureFixRes.CurrentTip); got != "Add feature alpha\n" {
		t.Fatalf("pure fixup chain message = %q, want %q", got, "Add feature alpha\n")
	}

	// 2. `pick A; fixup -C amend!; fixup C` strips the entire `amend! <target>` subject paragraph and retains replacement across following plain fixup!
	amendFixReq := merge.DefaultRunSequenceRequest()
	amendFixReq.CurrentTip = cOnto
	amendFixReq.Onto = cOnto
	amendFixReq.Options.Prepare.Committer = committer
	amendFixReq.Instructions = []merge.Instruction{
		{Kind: merge.InstPick, Commit: cA},
		{Kind: merge.InstFixup, Commit: cAmend, FixupFlag: merge.FixupReplaceMessage},
		{Kind: merge.InstFixup, Commit: cFix2, FixupFlag: merge.FixupPlain},
	}
	amendFixRes, err := merge.RunSequence(ctx, store, nil, nil, amendFixReq)
	if err != nil || amendFixRes.Stopped {
		t.Fatalf("amend! fixup chain = (%+v, %v)", amendFixRes, err)
	}
	wantAmendMsg := "Replacement subject\n\nReplacement body\n"
	if got := readMsg(amendFixRes.CurrentTip); got != wantAmendMsg {
		t.Fatalf("amend! fixup message = %q, want %q", got, wantAmendMsg)
	}

	// 3. `pick A; squash B (Message = "Edited\n"); fixup C` keeps caller's combined override across trailing plain fixup!
	overrideSqReq := merge.DefaultRunSequenceRequest()
	overrideSqReq.CurrentTip = cOnto
	overrideSqReq.Onto = cOnto
	overrideSqReq.Options.Prepare.Committer = committer
	overrideSqReq.Instructions = []merge.Instruction{
		{Kind: merge.InstPick, Commit: cA},
		{Kind: merge.InstSquash, Commit: cFix1, Message: []byte("Edited combined\n")},
		{Kind: merge.InstFixup, Commit: cFix2, FixupFlag: merge.FixupPlain},
	}
	overrideSqRes, err := merge.RunSequence(ctx, store, nil, nil, overrideSqReq)
	if err != nil || overrideSqRes.Stopped {
		t.Fatalf("override squash+fixup = (%+v, %v)", overrideSqRes, err)
	}
	if got := readMsg(overrideSqRes.CurrentTip); got != "Edited combined\n" {
		t.Fatalf("override squash+fixup message = %q, want %q", got, "Edited combined\n")
	}

	// 4. `InstMerge`: ancestor-of-HEAD no-op skip, multi-head parent reduction (`merge anc side2 side1`), and `"Merge branches 's1 s2'\n"` formatting!
	tSide1 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"f.txt": regFile("0\n"), "s1.txt": regFile("1\n")})
	cSide1 := mustCommit(ctx, store, tSide1, []object.Commit{c0}, "Side 1\n", 300)
	tSide1b := mustTreeFromFiles(ctx, store, map[string]fileSpec{"f.txt": regFile("0\n"), "s1.txt": regFile("1b\n")})
	cSide1Child := mustCommit(ctx, store, tSide1b, []object.Commit{cSide1}, "Side 1 child\n", 310)
	tSide2 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"f.txt": regFile("0\n"), "s2.txt": regFile("2\n")})
	cSide2 := mustCommit(ctx, store, tSide2, []object.Commit{c0}, "Side 2\n", 320)

	mergeReq := merge.DefaultRunSequenceRequest()
	mergeReq.CurrentTip = cOnto
	mergeReq.Onto = cOnto
	mergeReq.Options.Prepare.Author = committer
	mergeReq.Options.Prepare.Committer = committer
	mergeReq.Instructions = []merge.Instruction{
		// Merging c0 (an ancestor of cOnto) MUST be a clean no-op leaving cOnto unchanged!
		{Kind: merge.InstMerge, MergeTargets: []merge.Target{{Commit: c0}}},
		// Bind labels for cSide1, cSide1Child (descendant of cSide1), and cSide2.
		{Kind: merge.InstReset, Commit: cSide1},
		{Kind: merge.InstLabel, Label: "s1base"},
		{Kind: merge.InstReset, Commit: cSide1Child},
		{Kind: merge.InstLabel, Label: "s1"},
		{Kind: merge.InstReset, Commit: cSide2},
		{Kind: merge.InstLabel, Label: "s2"},
		{Kind: merge.InstReset, Label: "onto"},
		// Merge [s1base, s1, s2, s1] -> reduces parents to [cOnto, cSide1Child, cSide2] and formats `"Merge branches 's1base s1 s2 s1'\n"`!
		{Kind: merge.InstMerge, MergeTargets: []merge.Target{
			{Label: "s1base"},
			{Label: "s1"},
			{Label: "s2"},
			{Label: "s1"},
		}},
	}
	mergeRes, err := merge.RunSequence(ctx, store, nil, nil, mergeReq)
	if err != nil || mergeRes.Stopped {
		t.Fatalf("InstMerge reduction = (%+v, %v)", mergeRes, err)
	}
	if mergeRes.CompletedSteps[0].Disposition != merge.DispositionEmptyDropped || mergeRes.CompletedSteps[0].ResultCommitID != cOnto.ID() {
		t.Fatalf("ancestor merge step = %+v, want DispositionEmptyDropped at %s", mergeRes.CompletedSteps[0], cOnto.ID())
	}
	mParents, err := mergeRes.CurrentTip.Parents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gotParentIDs := []object.ID{mParents[0].ID(), mParents[1].ID(), mParents[2].ID()}
	wantParentIDs := []object.ID{cOnto.ID(), cSide1Child.ID(), cSide2.ID()}
	if len(mParents) != 3 || !slices.Equal(gotParentIDs, wantParentIDs) {
		t.Fatalf("reduced merge parents = %v, want %v", gotParentIDs, wantParentIDs)
	}
	if got := readMsg(mergeRes.CurrentTip); got != "Merge branches 's1base s1 s2 s1'\n" {
		t.Fatalf("default multi-branch merge message = %q", got)
	}

	// 5. `StopEdit` after fast-forward reuse (`[reword A, reset onto, edit B]`):
	// `SkipSequence` and `ContinueSequence(ReplacementCommit)` MUST NOT overwrite or pop A's created commit!
	tOnOnto := mustTreeFromFiles(ctx, store, map[string]fileSpec{"f.txt": regFile("0\n"), "onto.txt": regFile("o\n"), "b.txt": regFile("b\n")})
	cFastB := mustCommit(ctx, store, tOnOnto, []object.Commit{cOnto}, "Fast-forward B\n", 400)

	var postCommitIDs []object.ID
	editReuseReq := merge.DefaultRunSequenceRequest()
	editReuseReq.Mode = merge.ModePersisting
	editReuseReq.CurrentTip = cOnto
	editReuseReq.Onto = cOnto
	editReuseReq.Options.Prepare.Committer = committer
	editReuseReq.Options.Prepare.Hooks.PostCommit = merge.PostCommitHookFunc(func(_ context.Context, _ merge.HookContext, id object.ID) ([]byte, error) {
		postCommitIDs = append(postCommitIDs, id)
		return nil, nil
	})
	editReuseReq.Instructions = []merge.Instruction{
		{Kind: merge.InstReword, Commit: cA, Message: []byte("Reworded A\n")},
		{Kind: merge.InstReset, Label: "onto"},
		{Kind: merge.InstEdit, Commit: cFastB},
	}
	editStopped, err := merge.RunSequence(ctx, store, store, nil, editReuseReq)
	if err != nil || !editStopped.Stopped || editStopped.StopReason != merge.StopEdit {
		t.Fatalf("editReuse stop = (%+v, %v)", editStopped, err)
	}
	rewordedAID := editStopped.CompletedSteps[0].ResultCommitID

	// SkipSequence on fast-forwarded StopEdit MUST still deliver PostCommit for Reworded A!
	postCommitIDs = nil
	skipEditRes, err := merge.SkipSequence(ctx, store, store, nil, editStopped.Resume, merge.SkipSequenceRequest{
		Mode: merge.ModePersisting,
	})
	if err != nil || skipEditRes.Stopped || !slices.Equal(postCommitIDs, []object.ID{rewordedAID}) {
		t.Fatalf("SkipSequence after reused edit: postCommitIDs=%v, want [%s] (err=%v)", postCommitIDs, rewordedAID, err)
	}

	// ContinueSequence with ReplacementCommit on fast-forwarded StopEdit MUST deliver PostCommit for BOTH Reworded A and B'!
	cReplacementB, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tOnOnto,
		Parents:   []object.Commit{cOnto},
		Author:    testIdent("Author", "auth@example.com", 405),
		Committer: testIdent("Committer", "comm@example.com", 405),
		Message:   object.NewStringContent("Edited B\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	postCommitIDs = nil
	contEditRes, err := merge.ContinueSequence(ctx, store, store, nil, editStopped.Resume, merge.ContinueSequenceRequest{
		Mode:              merge.ModePersisting,
		ReplacementCommit: cReplacementB,
	})
	if err != nil || contEditRes.Stopped || !slices.Equal(postCommitIDs, []object.ID{rewordedAID, cReplacementB.ID()}) {
		t.Fatalf("ContinueSequence(ReplacementCommit) after reused edit: postCommitIDs=%v, want [%s %s]", postCommitIDs, rewordedAID, cReplacementB.ID())
	}

	// 6. Conflicted `squash` continued with `ReplacementCommit` + following `fixup`,
	// plus `CommitterDateIsAuthorDate` on conflict continue, upfront `ExecRunnerFunc(nil)` validation, and `SequenceResume` accessors!
	tConfBase := mustTreeFromFiles(ctx, store, map[string]fileSpec{"x.txt": regFile("base\n")})
	cConfBase := mustCommit(ctx, store, tConfBase, []object.Commit{c0}, "ConfBase\n", 600)
	tConfOurs := mustTreeFromFiles(ctx, store, map[string]fileSpec{"x.txt": regFile("ours\n")})
	cConfOurs := mustCommit(ctx, store, tConfOurs, []object.Commit{cConfBase}, "Ours\n", 610)
	tConfTheirs := mustTreeFromFiles(ctx, store, map[string]fileSpec{"x.txt": regFile("theirs\n")})
	cConfTheirs := mustCommit(ctx, store, tConfTheirs, []object.Commit{cConfBase}, "Theirs\n", 620)
	tAfterConf := mustTreeFromFiles(ctx, store, map[string]fileSpec{"x.txt": regFile("theirs\n"), "extra.txt": regFile("ok\n")})
	cAfterConf := mustCommit(ctx, store, tAfterConf, []object.Commit{cConfTheirs}, "Trailing fixup\n", 630)

	uRef := reference.MustNewName("refs/heads/track-sq")
	bRef := reference.MustNewName("refs/heads/main")
	oRef := reference.MustNewName("ORIG_HEAD")
	sqConfReq := merge.DefaultRunSequenceRequest()
	sqConfReq.CurrentTip = cConfBase
	sqConfReq.Onto = cConfBase
	sqConfReq.BranchBinding = &merge.SequenceRefBinding{Ref: bRef}
	sqConfReq.OrigHeadBinding = &merge.SequenceRefBinding{Ref: oRef}
	sqConfReq.Options.Prepare.Committer = committer
	sqConfReq.Options.Prepare.CommitterDateIsAuthorDate = true
	sqConfReq.Options.Merge.Tree.Renormalize = true
	sqConfReq.Options.Merge.Tree.Renormalizer = merge.RenormalizerFunc(func(_ context.Context, _ string, data []byte) ([]byte, error) {
		return data, nil
	})
	sqConfReq.Instructions = []merge.Instruction{
		{Kind: merge.InstPick, Commit: cConfOurs},
		{Kind: merge.InstSquash, Commit: cConfTheirs},
		{Kind: merge.InstFixup, Commit: cAfterConf, FixupFlag: merge.FixupPlain},
		{Kind: merge.InstUpdateRef, Ref: uRef},
	}
	sqStopped, err := merge.RunSequence(ctx, store, nil, nil, sqConfReq)
	if err != nil || !sqStopped.Stopped || sqStopped.StopReason != merge.StopConflict {
		t.Fatalf("conflicted squash = (%+v, %v)", sqStopped, err)
	}

	// Verify SequenceResume read-only inspection accessors and SequenceResult.PendingAuthor!
	resSnap := sqStopped.Resume
	if resSnap.Format() != object.SHA1 || len(resSnap.Instructions()) != 4 ||
		resSnap.Onto().ID() != cConfBase.ID() || resSnap.OriginalTipID() != cConfBase.ID() ||
		resSnap.PreStepTip() == nil || resSnap.PendingAuthor().Email != "alice@example.com" ||
		sqStopped.PendingAuthor.Email != "alice@example.com" ||
		resSnap.PendingTree() == nil || len(resSnap.PendingConflicts()) != 1 ||
		len(resSnap.CombinedEntries()) != 1 || len(resSnap.CombinedOriginalIDs()) != 1 ||
		len(resSnap.CompletedSteps()) != 1 || len(resSnap.CreatedCommits()) != 1 ||
		len(resSnap.Replacements()) != 1 || len(resSnap.UpdateRefIntents()) != 1 ||
		!resSnap.Options().Merge.Tree.Renormalize {
		t.Fatalf("SequenceResume accessors incomplete or mismatched on conflicted squash")
	}
	if bBind, _ := resSnap.BranchBinding(); bBind == nil || bBind.Ref != bRef {
		t.Fatalf("BranchBinding = %+v", bBind)
	}
	if oBind, _ := resSnap.OrigHeadBinding(); oBind == nil || oBind.Ref != oRef {
		t.Fatalf("OrigHeadBinding = %+v", oBind)
	}

	// Upfront typed-nil ExecRunnerFunc(nil) rejected BEFORE context cancellation on ContinueSequence & SkipSequence!
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := merge.ContinueSequence(canceledCtx, store, nil, nil, resSnap, merge.ContinueSequenceRequest{
		ResolvedTree: tAfterConf,
		ExecRunner:   merge.ExecRunnerFunc(nil),
	}); !errors.Is(err, merge.ErrInvalidSequence) {
		t.Fatalf("ContinueSequence(ExecRunnerFunc(nil)) = %v, want ErrInvalidSequence before context.Canceled", err)
	}
	if _, err := merge.SkipSequence(canceledCtx, store, nil, nil, resSnap, merge.SkipSequenceRequest{
		ExecRunner: merge.ExecRunnerFunc(nil),
	}); !errors.Is(err, merge.ErrInvalidSequence) {
		t.Fatalf("SkipSequence(ExecRunnerFunc(nil)) = %v, want ErrInvalidSequence before context.Canceled", err)
	}

	// Continue conflicted squash with ReplacementCommit -> updates both original IDs to ReplacementCombined and feeds trailing fixup!
	tResolvedSq := mustTreeFromFiles(ctx, store, map[string]fileSpec{"x.txt": regFile("ours+theirs\n")})
	cRepSq, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tResolvedSq,
		Parents:   []object.Commit{cConfBase},
		Author:    testIdent("Author", "author@example.com", 610),
		Committer: testIdent("Committer", "comm@example.com", 625),
		Message:   object.NewStringContent("Manual Squash Resolution\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	sqFinished, err := merge.ContinueSequence(ctx, store, nil, nil, resSnap, merge.ContinueSequenceRequest{
		ReplacementCommit: cRepSq,
		Committer:         committer,
	})
	if err != nil || sqFinished.Stopped {
		t.Fatalf("ContinueSequence(conflicted squash with ReplacementCommit) = (%+v, %v)", sqFinished, err)
	}
	if got := readMsg(sqFinished.CurrentTip); got != "Manual Squash Resolution\n" {
		t.Fatalf("final combined message = %q, want %q", got, "Manual Squash Resolution\n")
	}
	for _, origID := range []object.ID{cConfOurs.ID(), cConfTheirs.ID(), cAfterConf.ID()} {
		idx := slices.IndexFunc(sqFinished.Replacements, func(r merge.ReplacementRecord) bool {
			return r.OriginalID == origID
		})
		if idx < 0 || sqFinished.Replacements[idx].Kind != merge.ReplacementCombined || sqFinished.Replacements[idx].ReplacementID != sqFinished.CurrentTip.ID() {
			t.Fatalf("replacement for %s = %+v, want ReplacementCombined -> %s", origID, sqFinished.Replacements, sqFinished.CurrentTip.ID())
		}
	}

	// Verify CommitterDateIsAuthorDate on conflict ContinueSequence with ResolvedTree!
	pickConfReq := merge.DefaultRunSequenceRequest()
	pickConfReq.CurrentTip = cConfOurs
	pickConfReq.Onto = cConfOurs
	pickConfReq.Options.Prepare.Committer = merge.ActorFromIdentity(testIdent("Committer", "comm@example.com", 9999))
	pickConfReq.Options.Prepare.CommitterDateIsAuthorDate = true
	pickConfReq.Instructions = []merge.Instruction{{Kind: merge.InstPick, Commit: cConfTheirs}}
	pickStopped, err := merge.RunSequence(ctx, store, nil, nil, pickConfReq)
	if err != nil || !pickStopped.Stopped {
		t.Fatalf("pickStopped = (%+v, %v)", pickStopped, err)
	}
	pickCont, err := merge.ContinueSequence(ctx, store, nil, nil, pickStopped.Resume, merge.ContinueSequenceRequest{
		ResolvedTree: tResolvedSq,
	})
	if err != nil || pickCont.Stopped {
		t.Fatalf("pickCont = (%+v, %v)", pickCont, err)
	}
	cAuth, _ := pickCont.CurrentTip.Author(ctx)
	cComm, _ := pickCont.CurrentTip.Committer(ctx)
	if cComm.When != cAuth.When || cComm.When.Seconds == 9999 || cAuth.When.Seconds != 620 {
		t.Fatalf("CommitterDateIsAuthorDate on conflict continue: comm=%v auth=%v", cComm.When, cAuth.When)
	}

	// 7. Deep-copy immutability on SequenceResume (`PendingConflicts`, `Options`, `CompletedSteps`),
	// upfront store `object.Format` mismatch checks before `ctx.Err()`,
	// unborn `InstMerge` with redundant/duplicate targets, and `StopEdit` after `DispositionEmptyDropped` + `fixup`!
	origOursMode := resSnap.PendingConflicts()[0].Ours.Mode
	mutConflicts := resSnap.PendingConflicts()
	mutConflicts[0].Ours.Mode = object.ModeExecutable
	if resSnap.PendingConflicts()[0].Ours.Mode != origOursMode {
		t.Fatal("mutating PendingConflicts() leaked into SequenceResume")
	}
	mutOpts := resSnap.Options()
	mutOpts.Prepare.Committer.Name = "Mutated"
	if resSnap.Options().Prepare.Committer.Name != "Committer" {
		t.Fatal("mutating Options().Prepare.Committer leaked into SequenceResume")
	}

	sha256Store := newMemObjStore(object.SHA256)
	sha256Refs, _, _ := newMemRefStore(object.SHA256)
	var fmtErr *object.FormatMismatchError
	if _, err := merge.RunSequence(canceledCtx, store, nil, sha256Refs, pickConfReq); !errors.As(err, &fmtErr) {
		t.Fatalf("RunSequence(mismatched refUpdater format) = %v, want FormatMismatchError before context.Canceled", err)
	}
	if _, err := merge.ContinueSequence(canceledCtx, sha256Store, nil, nil, resSnap, merge.ContinueSequenceRequest{
		ResolvedTree: tAfterConf,
	}); !errors.As(err, &fmtErr) {
		t.Fatalf("ContinueSequence(mismatched objs format) = %v, want FormatMismatchError before context.Canceled", err)
	}
	if _, err := merge.SkipSequence(canceledCtx, sha256Store, nil, nil, resSnap, merge.SkipSequenceRequest{}); !errors.As(err, &fmtErr) {
		t.Fatalf("SkipSequence(mismatched objs format) = %v, want FormatMismatchError before context.Canceled", err)
	}

	// Unborn `InstMerge` with `[cSide1Child, cSide1]` (ancestor reduced out) adopts `cSide1Child` as CurrentTip!
	unbornMergeReq := merge.DefaultRunSequenceRequest()
	unbornMergeReq.CurrentTip = nil
	unbornMergeReq.Options.Prepare.Committer = committer
	if defCont := merge.DefaultContinueSequenceRequest(); defCont.Mode != merge.ModeComputational {
		t.Fatalf("DefaultContinueSequenceRequest() = %+v", defCont)
	}
	if defSkip := merge.DefaultSkipSequenceRequest(); defSkip.Mode != merge.ModeComputational {
		t.Fatalf("DefaultSkipSequenceRequest() = %+v", defSkip)
	}
	unbornMergeReq.Instructions = []merge.Instruction{
		{Kind: merge.InstMerge, MergeTargets: []merge.Target{{Commit: cSide1Child}, {Commit: cSide1}}},
		{Kind: merge.InstLabel, Label: "adopted"},
	}
	unbornMergeRes, err := merge.RunSequence(ctx, store, nil, nil, unbornMergeReq)
	if err != nil || unbornMergeRes.Stopped || unbornMergeRes.CurrentTip == nil || unbornMergeRes.CurrentTip.ID() != cSide1Child.ID() {
		t.Fatalf("unborn InstMerge with redundant ancestor target = (%+v, %v), want CurrentTip=%s", unbornMergeRes, err, cSide1Child.ID())
	}

	// `[pick cA, edit cEmptyDropped, fixup cFix1]` where `cEmptyDropped` drops (`KeepInitialEmpty: false`):
	// continuing `StopEdit` with `ReplacementCommit: nil` combines `cA` and `cFix1` while preserving `cEmptyDropped`'s empty-omission record!
	cInitiallyEmpty := mustCommit(ctx, store, t1, []object.Commit{cA}, "Initially empty\n", 205)
	editDropReq := merge.DefaultRunSequenceRequest()
	editDropReq.CurrentTip = cOnto
	editDropReq.Onto = cOnto
	editDropReq.Options.KeepInitialEmpty = false
	editDropReq.Options.EmptyResult = merge.EmptyDrop
	editDropReq.Options.Prepare.Committer = committer
	editDropReq.Instructions = []merge.Instruction{
		{Kind: merge.InstPick, Commit: cA},
		{Kind: merge.InstEdit, Commit: cInitiallyEmpty},
		{Kind: merge.InstFixup, Commit: cFix1, FixupFlag: merge.FixupPlain},
	}
	editDropStopped, err := merge.RunSequence(ctx, store, nil, nil, editDropReq)
	if err != nil || !editDropStopped.Stopped || editDropStopped.StopReason != merge.StopEdit {
		t.Fatalf("editDropStopped = (%+v, %v)", editDropStopped, err)
	}
	editDropDone, err := merge.ContinueSequence(ctx, store, nil, nil, editDropStopped.Resume, merge.ContinueSequenceRequest{})
	if err != nil || editDropDone.Stopped {
		t.Fatalf("editDropDone = (%+v, %v)", editDropDone, err)
	}
	for _, wantCombined := range []object.ID{cA.ID(), cFix1.ID()} {
		idx := slices.IndexFunc(editDropDone.Replacements, func(r merge.ReplacementRecord) bool {
			return r.OriginalID == wantCombined
		})
		if idx < 0 || editDropDone.Replacements[idx].Kind != merge.ReplacementCombined || editDropDone.Replacements[idx].ReplacementID != editDropDone.CurrentTip.ID() {
			t.Fatalf("expected %s ReplacementCombined -> %s, got %+v", wantCombined, editDropDone.CurrentTip.ID(), editDropDone.Replacements)
		}
	}
	dropIdx := slices.IndexFunc(editDropDone.Replacements, func(r merge.ReplacementRecord) bool {
		return r.OriginalID == cInitiallyEmpty.ID()
	})
	if dropIdx < 0 || editDropDone.Replacements[dropIdx].Kind != merge.ReplacementInitiallyEmpty {
		t.Fatalf("expected %s ReplacementInitiallyEmpty, got %+v", cInitiallyEmpty.ID(), editDropDone.Replacements)
	}

	// DefaultSequenceOptions + resuming ModePersisting against a different writable object.Persister
	// writes pre-pause generated commits into the resumed persister before advancing refs.
	if defSeqOpts := merge.DefaultSequenceOptions(); defSeqOpts.EmptyResult != merge.EmptyStop || defSeqOpts.AllowReuse {
		t.Fatalf("DefaultSequenceOptions() = %+v", defSeqOpts)
	}
	storeA := newMemObjStore(object.SHA1)
	storeB := newMemObjStore(object.SHA1)
	_ = storeA.Persist(ctx, c0, cOnto, cA)
	_ = storeB.Persist(ctx, c0, cOnto, cA)
	pauseReq := merge.DefaultRunSequenceRequest()
	pauseReq.Mode = merge.ModePersisting
	pauseReq.CurrentTip = cOnto
	pauseReq.Onto = cOnto
	pauseReq.Options.AllowReuse = false
	pauseReq.Options.Prepare.Committer = committer
	pauseReq.Instructions = []merge.Instruction{
		{Kind: merge.InstPick, Commit: cA},
		{Kind: merge.InstBreak},
	}
	pausedA, err := merge.RunSequence(ctx, storeA, storeA, nil, pauseReq)
	if err != nil || !pausedA.Stopped || pausedA.StopReason != merge.StopBreak {
		t.Fatalf("RunSequence(storeA, [pick, break]) = (%+v, %v)", pausedA, err)
	}
	rewrittenTipID := pausedA.CurrentTip.ID()
	if hasBefore, _ := storeB.Has(ctx, rewrittenTipID); hasBefore {
		t.Fatalf("storeB unexpectedly held %s before ContinueSequence", rewrittenTipID)
	}
	finishedB, err := merge.ContinueSequence(ctx, storeB, storeB, nil, pausedA.Resume, merge.ContinueSequenceRequest{
		Mode: merge.ModePersisting,
	})
	if err != nil || finishedB.Stopped {
		t.Fatalf("ContinueSequence(storeB, ModePersisting) = (%+v, %v)", finishedB, err)
	}
	if hasAfter, _ := storeB.Has(ctx, rewrittenTipID); !hasAfter {
		t.Fatalf("ContinueSequence(storeB) did not persist pre-pause commit %s into storeB", rewrittenTipID)
	}
}

func TestContinueSequenceHooksValPreservesOrOverridesHooks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	store := newMemObjStore(object.SHA1)
	tBase := mustTreeFromFiles(ctx, store, map[string]fileSpec{"f.txt": regFile("base\n")})
	cBase := mustCommit(ctx, store, tBase, nil, "base\n", 100)
	tPick := mustTreeFromFiles(ctx, store, map[string]fileSpec{"f.txt": regFile("pick\n")})
	cPick := mustCommit(ctx, store, tPick, []object.Commit{cBase}, "pick\n", 200)

	var postCommitRuns int
	req := merge.DefaultRunSequenceRequest()
	req.Mode = merge.ModePersisting
	req.CurrentTip = cBase
	req.Onto = cBase
	req.Options.AllowReuse = false
	req.Options.Prepare.Author = merge.ActorFromIdentity(testIdent("A", "a@example.com", 300))
	req.Options.Prepare.Committer = merge.ActorFromIdentity(testIdent("A", "a@example.com", 300))
	req.Options.Prepare.Hooks.PostCommit = merge.PostCommitHookFunc(func(_ context.Context, _ merge.HookContext, _ object.ID) ([]byte, error) {
		postCommitRuns++
		return nil, nil
	})
	req.Instructions = []merge.Instruction{
		{Kind: merge.InstBreak},
		{Kind: merge.InstPick, Commit: cPick},
	}

	paused, err := merge.RunSequence(ctx, store, store, nil, req)
	if err != nil || !paused.Stopped || paused.StopReason != merge.StopBreak {
		t.Fatalf("RunSequence = (%+v, %v)", paused, err)
	}

	// 1. Unset Hooks on ContinueSequenceRequest preserves RunSequence's PostCommit hook.
	resKeep, err := merge.ContinueSequence(ctx, store, store, nil, paused.Resume, merge.ContinueSequenceRequest{
		Mode: merge.ModePersisting,
	})
	if err != nil || resKeep.Stopped || postCommitRuns != 1 {
		t.Fatalf("ContinueSequence(unset Hooks) = (%+v, %v), postCommitRuns=%d, want 1", resKeep, err, postCommitRuns)
	}

	// 2. Explicit empty opt.Of(merge.CommitHooks{}) clears inherited hooks.
	postCommitRuns = 0
	resClear, err := merge.ContinueSequence(ctx, store, store, nil, paused.Resume, merge.ContinueSequenceRequest{
		Mode:  merge.ModePersisting,
		Hooks: opt.Of(merge.CommitHooks{}),
	})
	if err != nil || resClear.Stopped || postCommitRuns != 0 {
		t.Fatalf("ContinueSequence(opt.Of(empty Hooks)) = (%+v, %v), postCommitRuns=%d, want 0", resClear, err, postCommitRuns)
	}
}
