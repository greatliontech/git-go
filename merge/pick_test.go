package merge_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestStatelessCherryPickRevertAndRebaseStep(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-tree-stateless-steps",
		"REQ-merge-tree-pick-inputs",
		"REQ-merge-tree-revert-inputs",
		"REQ-merge-commit-stateless-replay",
		"REQ-merge-sequence-single-step",
		"REQ-merge-sequence-single-step-result",
		"REQ-merge-sequence-pick",
		"REQ-merge-sequence-mainline",
		"REQ-merge-sequence-revert",
		"REQ-merge-sequence-revert-message",
		"REQ-merge-sequence-author",
		"REQ-merge-sequence-date-options",
		"REQ-merge-sequence-message",
		"REQ-merge-sequence-origin",
		"REQ-merge-sequence-signoff",
		"REQ-merge-sequence-reuse",
		"REQ-merge-sequence-force",
		"REQ-merge-sequence-empty-initial",
		"REQ-merge-sequence-empty-result",
		"REQ-merge-sequence-empty-defaults",
		"REQ-merge-sequence-options",
	)

	ctx := context.Background()
	store := newMemObjStore(object.SHA1)

	tBase := mustTreeFromFiles(ctx, store, map[string]fileSpec{
		"a.txt": regFile("base\n"),
	})
	cBase := mustCommit(ctx, store, tBase, nil, "Initial base\n", 1000)

	tSide := mustTreeFromFiles(ctx, store, map[string]fileSpec{
		"a.txt": regFile("base\n"),
		"b.txt": regFile("added on side\n"),
	})
	authorBob := object.Identity{
		Name:  "Bob",
		Email: "bob@example.com",
		When:  object.RecordedTime{Seconds: 2000, OffsetMinutes: 120},
	}
	cSideObj, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tSide,
		Parents:   []object.Commit{cBase},
		Author:    authorBob,
		Committer: authorBob,
		Message:   object.NewStringContent("Add b.txt\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Persist(ctx, cSideObj); err != nil {
		t.Fatal(err)
	}
	cSide := object.BindReader(cSideObj, store).(object.Commit)

	tMain := mustTreeFromFiles(ctx, store, map[string]fileSpec{
		"a.txt": regFile("main change\n"),
	})
	cMain := mustCommit(ctx, store, tMain, []object.Commit{cBase}, "Modify a.txt\n", 3000)

	committerCarol := merge.ActorFromIdentity(object.Identity{
		Name:  "Carol",
		Email: "carol@example.com",
		When:  object.RecordedTime{Seconds: 4000, OffsetMinutes: -300},
	})

	// 1. Ordinary CherryPick onto diverged cMain: rewrites commit, preserves Bob's author,
	// uses Carol's committer, appends (cherry picked from commit <H>) and Signed-off-by, ZERO writes to store!
	store.mu.Lock()
	store.writeCount = 0
	store.mu.Unlock()

	cpReq := merge.DefaultCherryPickRequest()
	cpReq.CurrentTip = cMain
	cpReq.Source = cSide
	cpReq.Prepare.Committer = committerCarol
	cpReq.Prepare.RecordOrigin = true
	cpReq.Prepare.Signoff = true

	cpRes, err := merge.CherryPick(ctx, store, cpReq)
	if err != nil {
		t.Fatalf("CherryPick: %v", err)
	}
	if !cpRes.Clean() || cpRes.Disposition != merge.DispositionRewritten || cpRes.Commit == nil {
		t.Fatalf("unexpected CherryPick result: %+v", cpRes)
	}
	if store.writes() != 0 {
		t.Fatalf("stateless CherryPick wrote %d objects to store, want 0", store.writes())
	}
	gotAuth, err := cpRes.Commit.Author(ctx)
	if err != nil || gotAuth != authorBob {
		t.Fatalf("CherryPick author = (%+v, %v), want %+v", gotAuth, err, authorBob)
	}
	gotComm, err := cpRes.Commit.Committer(ctx)
	if err != nil || gotComm.Name != "Carol" || gotComm.When.Seconds != 4000 {
		t.Fatalf("CherryPick committer = (%+v, %v)", gotComm, err)
	}
	if !strings.Contains(string(cpRes.Prepared.FinalMessage), "(cherry picked from commit "+cSide.ID().String()+")") ||
		!strings.Contains(string(cpRes.Prepared.FinalMessage), "Signed-off-by: Carol <carol@example.com>") {
		t.Fatalf("CherryPick FinalMessage missing trailers: %q", cpRes.Prepared.FinalMessage)
	}

	// Persist cpRes.Commit so we can Revert it!
	if err := store.Persist(ctx, cpRes.Commit); err != nil {
		t.Fatal(err)
	}
	cPicked := object.BindReader(cpRes.Commit, store).(object.Commit)

	// 2. Revert resolves NEW author & committer (never retains Bob!) and restores tMain!
	revReq := merge.DefaultRevertRequest()
	revReq.CurrentTip = cPicked
	revReq.Source = cPicked
	revReq.Prepare.Author = committerCarol
	revReq.Prepare.Committer = committerCarol

	revRes, err := merge.Revert(ctx, store, revReq)
	if err != nil {
		t.Fatalf("Revert: %v", err)
	}
	if !revRes.Clean() || revRes.Disposition != merge.DispositionRewritten || revRes.Tree.ID() != tMain.ID() {
		t.Fatalf("Revert did not restore tMain: disposition=%v tree=%s want=%s", revRes.Disposition, revRes.Tree.ID(), tMain.ID())
	}
	revAuth, _ := revRes.Commit.Author(ctx)
	if revAuth.Name != "Carol" {
		t.Fatalf("Revert retained source author %q instead of newly resolved author", revAuth.Name)
	}
	if !strings.HasPrefix(string(revRes.Prepared.FinalMessage), `Revert "Add b.txt"`) {
		t.Fatalf("Revert message = %q", revRes.Prepared.FinalMessage)
	}

	// 3. Fast-forward reuse on RebaseStep & CherryPick vs ForceRebase and invalid FastForward combinations!
	rbReq := merge.DefaultRebaseStepRequest()
	rbReq.CurrentTip = cBase
	rbReq.Source = cSide
	rbReq.Prepare.Committer = committerCarol
	rbRes, err := merge.RebaseStep(ctx, store, rbReq)
	if err != nil {
		t.Fatalf("RebaseStep(reuse): %v", err)
	}
	if rbRes.Disposition != merge.DispositionReused || rbRes.Commit.ID() != cSide.ID() || rbRes.HistoryMessage != "rebase: fast-forward" {
		t.Fatalf("RebaseStep reuse mismatch: disp=%v id=%s hist=%q", rbRes.Disposition, rbRes.Commit.ID(), rbRes.HistoryMessage)
	}

	rbReq.ForceRebase = true
	rbForced, err := merge.RebaseStep(ctx, store, rbReq)
	if err != nil {
		t.Fatalf("RebaseStep(ForceRebase): %v", err)
	}
	if rbForced.Disposition != merge.DispositionRewritten || rbForced.Commit.ID() == cSide.ID() {
		t.Fatalf("ForceRebase did not rewrite commit: %+v", rbForced)
	}

	// Fast-forward cherry-pick combined with Signoff/RecordOrigin/Message is refused as ErrInvalidSequence!
	badFF := merge.DefaultCherryPickRequest()
	badFF.CurrentTip = cBase
	badFF.Source = cSide
	badFF.FastForward = true
	badFF.Prepare.Signoff = true
	if _, err := merge.CherryPick(ctx, store, badFF); !errors.Is(err, merge.ErrInvalidSequence) {
		t.Fatalf("FastForward + Signoff = %v, want ErrInvalidSequence", err)
	}

	// 4. Date options: IgnoreDate & CommitterDateIsAuthorDate force rewriting and adjust timestamps!
	clkTime := time.Unix(9999, 0).In(time.FixedZone("UTC+3", 3*3600))
	rbDate := merge.DefaultRebaseStepRequest()
	rbDate.CurrentTip = cBase
	rbDate.Source = cSide
	rbDate.Prepare.Committer = committerCarol
	rbDate.Prepare.Clock = object.ClockFunc(func() time.Time { return clkTime })
	rbDate.Prepare.IgnoreDate = true
	rbResIgnore, err := merge.RebaseStep(ctx, store, rbDate)
	if err != nil {
		t.Fatalf("RebaseStep(IgnoreDate): %v", err)
	}
	igAuth, _ := rbResIgnore.Commit.Author(ctx)
	if rbResIgnore.Disposition != merge.DispositionRewritten || igAuth.When.Seconds != 9999 || igAuth.When.OffsetMinutes != 180 {
		t.Fatalf("IgnoreDate author When = %+v", igAuth.When)
	}

	rbCDate := merge.DefaultRebaseStepRequest()
	rbCDate.CurrentTip = cBase
	rbCDate.Source = cSide
	rbCDate.Prepare.Committer = committerCarol
	rbCDate.Prepare.CommitterDateIsAuthorDate = true
	rbResCDate, err := merge.RebaseStep(ctx, store, rbCDate)
	if err != nil {
		t.Fatalf("RebaseStep(CommitterDateIsAuthorDate): %v", err)
	}
	cdComm, _ := rbResCDate.Commit.Committer(ctx)
	if rbResCDate.Disposition != merge.DispositionRewritten || cdComm.When != authorBob.When {
		t.Fatalf("CommitterDateIsAuthorDate committer When = %+v, want %+v", cdComm.When, authorBob.When)
	}

	// 5. Merge commit Mainline validation & execution.
	tMerged := mustTreeFromFiles(ctx, store, map[string]fileSpec{
		"a.txt": regFile("main change\n"),
		"b.txt": regFile("added on side\n"),
	})
	cMerge := mustCommit(ctx, store, tMerged, []object.Commit{cMain, cSide}, "Merge side\n", 5000)

	mlMissing := merge.DefaultCherryPickRequest()
	mlMissing.CurrentTip = cBase
	mlMissing.Source = cMerge
	mlMissing.Prepare.Committer = committerCarol
	if _, err := merge.CherryPick(ctx, store, mlMissing); !errors.Is(err, merge.ErrInvalidSequence) {
		t.Fatalf("CherryPick(merge, Mainline=0) = %v, want ErrInvalidSequence", err)
	}
	mlTooBig := mlMissing
	mlTooBig.Mainline = 3
	if _, err := merge.CherryPick(ctx, store, mlTooBig); !errors.Is(err, merge.ErrInvalidSequence) {
		t.Fatalf("CherryPick(merge, Mainline=3) = %v, want ErrInvalidSequence", err)
	}
	mlValid := mlMissing
	mlValid.Mainline = 1
	mlRes, err := merge.CherryPick(ctx, store, mlValid)
	if err != nil || !mlRes.Clean() || mlRes.Disposition != merge.DispositionRewritten {
		t.Fatalf("CherryPick(merge, Mainline=1) = (%+v, %v)", mlRes, err)
	}

	// 6. Initially empty commit & resulting empty commit (EmptyStop / EmptyDrop / EmptyKeep).
	cInitEmpty := mustCommit(ctx, store, tBase, []object.Commit{cBase}, "Initially empty\n", 6000)
	cpEmpty := merge.DefaultCherryPickRequest()
	cpEmpty.CurrentTip = cMain
	cpEmpty.Source = cInitEmpty
	cpEmpty.Prepare.Committer = committerCarol
	if _, err := merge.CherryPick(ctx, store, cpEmpty); !errors.Is(err, merge.ErrEmptyCommitRefused) {
		t.Fatalf("CherryPick(initially empty) = %v, want ErrEmptyCommitRefused", err)
	}
	// RebaseStep keeps initially empty commits by default!
	rbEmpty := merge.DefaultRebaseStepRequest()
	rbEmpty.CurrentTip = cMain
	rbEmpty.Source = cInitEmpty
	rbEmpty.Prepare.Committer = committerCarol
	rbEmptyRes, err := merge.RebaseStep(ctx, store, rbEmpty)
	if err != nil || rbEmptyRes.Disposition != merge.DispositionEmptyKept || rbEmptyRes.Commit == nil {
		t.Fatalf("RebaseStep(initially empty default) = (%+v, %v)", rbEmptyRes, err)
	}

	// Formerly non-empty cSide picked onto cPicked (which already has b.txt!) becomes newly empty!
	for _, tc := range []struct {
		policy   merge.EmptyPolicy
		wantStop bool
		wantDisp merge.StepDisposition
	}{
		{merge.EmptyStop, true, merge.DispositionNone},
		{merge.EmptyDrop, false, merge.DispositionEmptyDropped},
		{merge.EmptyKeep, false, merge.DispositionEmptyKept},
	} {
		req := merge.DefaultCherryPickRequest()
		req.CurrentTip = cPicked
		req.Source = cSide
		req.EmptyResult = tc.policy
		req.Prepare.Committer = committerCarol
		res, err := merge.CherryPick(ctx, store, req)
		if err != nil {
			t.Fatalf("newly empty policy %v error: %v", tc.policy, err)
		}
		if res.StoppedEmpty != tc.wantStop || res.Disposition != tc.wantDisp {
			t.Fatalf("newly empty policy %v: stopped=%v disp=%v, want (%v, %v)", tc.policy, res.StoppedEmpty, res.Disposition, tc.wantStop, tc.wantDisp)
		}
	}

	// 7. Unresolved content conflict returns tentative Tree + structured Conflict descriptors without markers unless opted in!
	tConf1 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"a.txt": regFile("side 1\n")})
	cConf1 := mustCommit(ctx, store, tConf1, []object.Commit{cBase}, "Side 1\n", 7000)
	tConf2 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"a.txt": regFile("side 2\n")})
	cConf2 := mustCommit(ctx, store, tConf2, []object.Commit{cBase}, "Side 2\n", 7001)

	confReq := merge.DefaultCherryPickRequest()
	confReq.CurrentTip = cConf1
	confReq.Source = cConf2
	confReq.Prepare.Committer = committerCarol
	confRes, err := merge.CherryPick(ctx, store, confReq)
	if err != nil {
		t.Fatalf("CherryPick(conflict) returned error instead of Conflict result: %v", err)
	}
	if confRes.Clean() || len(confRes.Conflicts) != 1 || confRes.Conflicts[0].Path != "a.txt" || confRes.Commit != nil {
		t.Fatalf("unexpected conflict StepResult: %+v", confRes)
	}
}

func TestRapidCherryPickThenRevertRestoresTree(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		store := newMemObjStore(object.SHA1)

		baseFiles := map[string]fileSpec{
			"keep.txt": regFile(rapid.StringMatching(`[a-z]{1,8}\n`).Draw(rt, "keep")),
			"mod.txt":  regFile(rapid.StringMatching(`[a-z]{1,8}\n`).Draw(rt, "modBase")),
		}
		tBase := mustTreeFromFiles(ctx, store, baseFiles)
		cBase := mustCommit(ctx, store, tBase, nil, "base\n", 100)

		mainFiles := map[string]fileSpec{
			"keep.txt":  baseFiles["keep.txt"],
			"mod.txt":   baseFiles["mod.txt"],
			"other.txt": regFile(rapid.StringMatching(`[a-z]{1,8}\n`).Draw(rt, "other")),
		}
		tMain := mustTreeFromFiles(ctx, store, mainFiles)
		cMain := mustCommit(ctx, store, tMain, []object.Commit{cBase}, "main\n", 200)

		newMod := baseFiles["mod.txt"].content + "patched\n"
		sideFiles := map[string]fileSpec{
			"keep.txt": baseFiles["keep.txt"],
			"mod.txt":  regFile(newMod),
			"added.sh": execFile("#!/bin/sh\necho hi\n"),
		}
		tSide := mustTreeFromFiles(ctx, store, sideFiles)
		cSide := mustCommit(ctx, store, tSide, []object.Commit{cBase}, "side\n", 300)

		actor := merge.ActorFromIdentity(testIdent("Dev", "dev@example.com", 400))
		cpReq := merge.DefaultCherryPickRequest()
		cpReq.CurrentTip = cMain
		cpReq.Source = cSide
		cpReq.Prepare.Committer = actor
		cpRes, err := merge.CherryPick(ctx, store, cpReq)
		if err != nil || !cpRes.Clean() {
			rt.Fatalf("CherryPick failed: err=%v conflicts=%+v", err, cpRes.Conflicts)
		}
		if err := store.Persist(ctx, cpRes.Commit); err != nil {
			rt.Fatal(err)
		}
		cPicked := object.BindReader(cpRes.Commit, store).(object.Commit)

		revReq := merge.DefaultRevertRequest()
		revReq.CurrentTip = cPicked
		revReq.Source = cPicked
		revReq.Prepare.Author = actor
		revReq.Prepare.Committer = actor
		revRes, err := merge.Revert(ctx, store, revReq)
		if err != nil || !revRes.Clean() {
			rt.Fatalf("Revert failed: err=%v conflicts=%+v", err, revRes.Conflicts)
		}
		if revRes.Tree.ID() != tMain.ID() {
			gotFlat, _ := readTreeFlat(ctx, revRes.Tree)
			rt.Fatalf("CherryPick -> Revert tree %s != original %s (got=%+v, want=%+v)", revRes.Tree.ID(), tMain.ID(), gotFlat, mainFiles)
		}
		if !bytes.HasPrefix(revRes.Prepared.FinalMessage, []byte(`Revert "side"`)) {
			rt.Fatalf("unexpected revert message %q", revRes.Prepared.FinalMessage)
		}
	})
}
