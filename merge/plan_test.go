package merge_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestPlanSequenceSelectionRootKeepBaseForkPointPatchIDRebaseMergesAndTransforms(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-sequence-plan-inputs",
		"REQ-merge-sequence-selection",
		"REQ-merge-sequence-onto",
		"REQ-merge-sequence-root",
		"REQ-merge-sequence-root-onto",
		"REQ-merge-sequence-keep-base",
		"REQ-merge-sequence-fork-point",
		"REQ-merge-sequence-fork-no-history",
		"REQ-merge-sequence-plan-report",
		"REQ-merge-sequence-upstream",
		"REQ-merge-sequence-reapply",
		"REQ-merge-sequence-merge-plan",
		"REQ-merge-sequence-label-generation",
		"REQ-merge-sequence-cousins",
		"REQ-merge-sequence-autosquash",
		"REQ-merge-sequence-autosquash-command",
		"REQ-merge-sequence-update-plan",
		"REQ-merge-sequence-exec-plan",
		"REQ-merge-sequence-transform-order",
		"REQ-merge-sequence-plan-precedence",
	)

	ctx := context.Background()
	store := newMemObjStore(object.SHA1)

	t0 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"a.txt": regFile("0\n")})
	c0 := mustCommit(ctx, store, t0, nil, "Root commit\n", 100)

	// Upstream has cherry-picked equivalent of cPatch!
	tUp1 := mustTreeFromFiles(ctx, store, map[string]fileSpec{
		"a.txt":   regFile("0\n"),
		"dup.txt": regFile("identical patch\n"),
	})
	cUp1 := mustCommit(ctx, store, tUp1, []object.Commit{c0}, "Upstream cherry\n", 200)

	// Branch starts from c0: c1 -> cPatch (equivalent to cUp1!) -> cEmpty -> cFixup -> cAmend!
	tB1 := mustTreeFromFiles(ctx, store, map[string]fileSpec{
		"a.txt": regFile("1\n"),
	})
	cB1 := mustCommit(ctx, store, tB1, []object.Commit{c0}, "Add feature alpha\n", 300)

	tBPatch := mustTreeFromFiles(ctx, store, map[string]fileSpec{
		"a.txt":   regFile("1\n"),
		"dup.txt": regFile("identical patch\n"),
	})
	cBPatch := mustCommit(ctx, store, tBPatch, []object.Commit{cB1}, "Branch copy of patch\n", 400)

	cBEmpty := mustCommit(ctx, store, tBPatch, []object.Commit{cBPatch}, "Initially empty step\n", 450)

	tBFixup := mustTreeFromFiles(ctx, store, map[string]fileSpec{
		"a.txt":   regFile("1-fixed\n"),
		"dup.txt": regFile("identical patch\n"),
	})
	cBFixup := mustCommit(ctx, store, tBFixup, []object.Commit{cBEmpty}, "fixup! Add feature alpha\n", 500)

	tBAmend := mustTreeFromFiles(ctx, store, map[string]fileSpec{
		"a.txt":   regFile("1-amended\n"),
		"dup.txt": regFile("identical patch\n"),
	})
	cBAmend := mustCommit(ctx, store, tBAmend, []object.Commit{cBFixup}, "amend! fixup! Add feature alpha\n\nAmended alpha message.\n", 600)

	// 1. Ordinary planning with patch-ID upstream omission, KeepInitialEmpty=false, UpdateRefs, Autosquash, and ExecCommands!
	interRef := reference.MustNewName("refs/heads/intermediate")
	checkedOutRef := reference.MustNewName("refs/heads/checked-out-elsewhere")
	branchRef := reference.MustNewName("refs/heads/feature")

	req := merge.DefaultPlanSequenceRequest()
	req.Branch = cBAmend
	req.BranchRef = branchRef
	req.Upstream = cUp1
	req.KeepInitialEmpty = false
	req.UpdateRefs = true
	req.Autosquash = true
	req.ExecCommands = [][]byte{[]byte("make check")}
	req.LocalBranches = []merge.BranchDecoration{
		{Ref: branchRef, Target: cBAmend.ID()},
		{Ref: interRef, Target: cB1.ID()},
		{Ref: checkedOutRef, Target: cB1.ID()},
	}
	req.CheckedOutRefs = []reference.Name{checkedOutRef}

	plan, err := merge.PlanSequence(ctx, store, req)
	if err != nil {
		t.Fatalf("PlanSequence: %v", err)
	}
	// Verify cBPatch (already_upstream) and cBEmpty (initially_empty) were omitted!
	if len(plan.Omitted) != 2 {
		t.Fatalf("Omitted = %+v, want 2 omitted commits", plan.Omitted)
	}
	if plan.Omitted[0].ID != cBPatch.ID() || plan.Omitted[0].Reason != merge.OmitAlreadyUpstream || plan.Omitted[0].MatchingID != cUp1.ID() {
		t.Fatalf("Omitted[0] = %+v", plan.Omitted[0])
	}
	if plan.Omitted[1].ID != cBEmpty.ID() || plan.Omitted[1].Reason != merge.OmitInitiallyEmpty {
		t.Fatalf("Omitted[1] = %+v", plan.Omitted[1])
	}

	// Transform order (REQ-merge-sequence-transform-order):
	// pick cB1 -> fixup cBFixup -> fixup -C cBAmend -> exec make check -> update-ref refs/heads/intermediate!
	// (And checkedOutRef + branchRef MUST be excluded from update-ref!)
	wantKinds := []merge.InstructionKind{
		merge.InstPick,
		merge.InstFixup,
		merge.InstFixup,
		merge.InstExec,
		merge.InstUpdateRef,
	}
	if len(plan.Instructions) != len(wantKinds) {
		t.Fatalf("Instructions = %+v\ntodo:\n%s", plan.Instructions, plan.CanonicalTodoBytes)
	}
	for i, wk := range wantKinds {
		if plan.Instructions[i].Kind != wk {
			t.Fatalf("Instructions[%d].Kind = %v, want %v\n%s", i, plan.Instructions[i].Kind, wk, plan.CanonicalTodoBytes)
		}
	}
	if plan.Instructions[1].FixupFlag != merge.FixupPlain || plan.Instructions[2].FixupFlag != merge.FixupReplaceMessage {
		t.Fatalf("autosquash fixup flags = (%v, %v)", plan.Instructions[1].FixupFlag, plan.Instructions[2].FixupFlag)
	}
	if plan.Instructions[4].Ref != interRef {
		t.Fatalf("update-ref target = %q, want %q", plan.Instructions[4].Ref, interRef)
	}

	// Reapply: true disables patch-ID omission!
	reqReapply := merge.DefaultPlanSequenceRequest()
	reqReapply.Branch = cBAmend
	reqReapply.Upstream = cUp1
	reqReapply.Reapply = true
	planReapply, err := merge.PlanSequence(ctx, store, reqReapply)
	if err != nil {
		t.Fatalf("PlanSequence(Reapply): %v", err)
	}
	if len(planReapply.Omitted) != 0 {
		t.Fatalf("Reapply should omit 0 commits, got %+v", planReapply.Omitted)
	}

	// 2. Root planning without explicit Onto builds synthetic squash-onto commit with ZERO storage writes!
	store.mu.Lock()
	store.writeCount = 0
	store.mu.Unlock()
	actor := merge.ActorFromIdentity(testIdent("Alice", "alice@example.com", 900))
	rootReq := merge.DefaultPlanSequenceRequest()
	rootReq.Branch = cB1
	rootReq.Root = true
	rootReq.Author = actor
	rootReq.Committer = actor
	rootPlan, err := merge.PlanSequence(ctx, store, rootReq)
	if err != nil {
		t.Fatalf("PlanSequence(Root): %v", err)
	}
	if store.writes() != 0 {
		t.Fatalf("PlanSequence(Root) mutated store (%d writes)", store.writes())
	}
	if rootPlan.SyntheticOntoCommit == nil || rootPlan.SyntheticOntoTree == nil || rootPlan.Onto.ID() != rootPlan.SyntheticOntoCommit.ID() {
		t.Fatalf("missing SyntheticOntoCommit in Root plan: %+v", rootPlan)
	}
	if len(rootPlan.Instructions) != 2 || rootPlan.Instructions[0].Commit.ID() != c0.ID() || rootPlan.Instructions[1].Commit.ID() != cB1.ID() {
		t.Fatalf("Root instructions = %+v", rootPlan.Instructions)
	}

	// 3. KeepBase uses sole merge base (c0) as Onto while keeping Upstream (cUp1) for selection!
	kbReq := merge.DefaultKeepBasePlanRequest()
	kbReq.Branch = cB1
	kbReq.Upstream = cUp1
	kbPlan, err := merge.PlanSequence(ctx, store, kbReq)
	if err != nil {
		t.Fatalf("PlanSequence(KeepBase): %v", err)
	}
	if kbPlan.Onto.ID() != c0.ID() {
		t.Fatalf("KeepBase Onto = %s, want %s", kbPlan.Onto.ID(), c0.ID())
	}

	// 4. ForkPoint uses UpstreamHistory reflog entries and falls back cleanly when history is empty!
	tOldUp := mustTreeFromFiles(ctx, store, map[string]fileSpec{"a.txt": regFile("old-up\n")})
	cOldUp := mustCommit(ctx, store, tOldUp, []object.Commit{c0}, "Old upstream\n", 150)
	tOnOldUp := mustTreeFromFiles(ctx, store, map[string]fileSpec{"a.txt": regFile("on-old-up\n")})
	cOnOldUp := mustCommit(ctx, store, tOnOldUp, []object.Commit{cOldUp}, "Topic work\n", 160)

	fpReq := merge.DefaultPlanSequenceRequest()
	fpReq.Branch = cOnOldUp
	fpReq.Upstream = cUp1 // force-pushed upstream moved from cOldUp to cUp1!
	fpReq.ForkPoint = true
	fpReq.UpstreamHistory = []reflog.Entry{
		{OldID: cOldUp.ID(), NewID: cUp1.ID(), Message: "reset: moving to cUp1"},
	}
	fpPlan, err := merge.PlanSequence(ctx, store, fpReq)
	if err != nil {
		t.Fatalf("PlanSequence(ForkPoint): %v", err)
	}
	if fpPlan.ForkPointCommit == nil || fpPlan.ForkPointCommit.ID() != cOldUp.ID() {
		t.Fatalf("ForkPointCommit = %v, want %s", fpPlan.ForkPointCommit, cOldUp.ID())
	}
	// cOldUp was excluded via fork-point, so only cOnOldUp is picked!
	if len(fpPlan.Instructions) != 1 || fpPlan.Instructions[0].Commit.ID() != cOnOldUp.ID() {
		t.Fatalf("ForkPoint instructions = %+v", fpPlan.Instructions)
	}

	// Empty history fallback (`REQ-merge-sequence-fork-no-history`): does NOT fail!
	fpReq.UpstreamHistory = nil
	if _, err := merge.PlanSequence(ctx, store, fpReq); err != nil {
		t.Fatalf("ForkPoint with empty history failed: %v", err)
	}

	// 5. RebaseMerges 3-phase topology planning + label sanitization + RebaseCousins!
	tSide := mustTreeFromFiles(ctx, store, map[string]fileSpec{"a.txt": regFile("0\n"), "side.txt": regFile("s\n")})
	cSide := mustCommit(ctx, store, tSide, []object.Commit{cB1}, "Side commit\n", 700)
	tMain2 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"a.txt": regFile("2\n")})
	cMain2 := mustCommit(ctx, store, tMain2, []object.Commit{cB1}, "Mainline commit\n", 710)
	tMerge := mustTreeFromFiles(ctx, store, map[string]fileSpec{"a.txt": regFile("2\n"), "side.txt": regFile("s\n")})
	cMerge := mustCommit(ctx, store, tMerge, []object.Commit{cMain2, cSide}, "Merge branch 'feature/side!'\n", 720)

	rmReq := merge.DefaultPlanSequenceRequest()
	rmReq.Branch = cMerge
	rmReq.Upstream = c0
	rmReq.RebaseMerges = true
	rmPlan, err := merge.PlanSequence(ctx, store, rmReq)
	if err != nil {
		t.Fatalf("PlanSequence(RebaseMerges): %v", err)
	}
	todoStr := string(rmPlan.CanonicalTodoBytes)
	for _, snippet := range []string{
		"label onto\n",
		"label branch-point\n",
		"# Branch feature-side\n",
		"reset branch-point",
		"label feature-side\n",
		"merge -C ",
	} {
		if !strings.Contains(todoStr, snippet) {
			t.Fatalf("RebaseMerges todo missing %q:\n%s", snippet, todoStr)
		}
	}

	// 6. Option validation precedence: rejects invalid option combinations & invalid Strategy BEFORE checking cancelled ctx,
	// and propagates resolved Strategy onto SequencePlanResult!
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	badCombo := merge.DefaultPlanSequenceRequest()
	badCombo.Branch = cB1
	badCombo.Root = true
	badCombo.ForkPoint = true
	if _, err := merge.PlanSequence(cancelledCtx, store, badCombo); !errors.Is(err, merge.ErrInvalidSequence) {
		t.Fatalf("PlanSequence(cancelled, Root+ForkPoint) = %v, want ErrInvalidSequence before context.Canceled", err)
	}

	badEmptyStrat := merge.DefaultPlanSequenceRequest()
	badEmptyStrat.Branch = cB1
	badEmptyStrat.Upstream = c0
	badEmptyStrat.Strategy = merge.NamedStrategy("", func(context.Context, object.Reader, merge.StrategyRequest) (merge.StrategyResult, error) {
		return merge.StrategyResult{}, nil
	})
	if _, err := merge.PlanSequence(cancelledCtx, store, badEmptyStrat); !errors.Is(err, merge.ErrInvalidMergeOptions) {
		t.Fatalf("PlanSequence(cancelled, empty Strategy name) = %v, want ErrInvalidMergeOptions before context.Canceled", err)
	}

	badNilStrat := merge.DefaultPlanSequenceRequest()
	badNilStrat.Branch = cB1
	badNilStrat.Upstream = c0
	badNilStrat.Strategy = merge.NamedStrategy("custom", nil)
	if _, err := merge.PlanSequence(cancelledCtx, store, badNilStrat); !errors.Is(err, merge.ErrInvalidMergeOptions) {
		t.Fatalf("PlanSequence(cancelled, nil NamedStrategy) = %v, want ErrInvalidMergeOptions before context.Canceled", err)
	}

	propReq := merge.DefaultPlanSequenceRequest()
	propReq.Branch = cB1
	propReq.Upstream = c0
	propReq.Strategy = merge.OrtStrategy(merge.StrategyNameRecursive)
	propPlan, err := merge.PlanSequence(ctx, store, propReq)
	if err != nil {
		t.Fatalf("PlanSequence(Strategy propagation): %v", err)
	}
	if propPlan.Strategy == nil || propPlan.Strategy.Name() != merge.StrategyNameRecursive {
		t.Fatalf("SequencePlanResult strategy propagation = %v", propPlan.Strategy)
	}

	// 7. Autosquash space-after-bang requirement (`"fixup!important"` does NOT match `"important"`)
	// and multi-line + Latin-1 subject normalization (`REQ-merge-sequence-autosquash`)!
	tAs1 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"as.txt": regFile("1\n")})
	cImp := mustCommit(ctx, store, tAs1, []object.Commit{c0}, "important\n", 800)
	tAs2 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"as.txt": regFile("2\n")})
	cNoSpace := mustCommit(ctx, store, tAs2, []object.Commit{cImp}, "fixup!important\n", 810)
	tAs3 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"as.txt": regFile("3\n")})
	// Latin-1 encoded commit with multi-line first-paragraph subject "Caf\xe9\nlait\n\nBody\n" -> UTF-8 "Café lait".
	cLatinMulti, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tAs3,
		Parents:   []object.Commit{cNoSpace},
		Author:    testIdent("Alice", "alice@example.com", 820),
		Committer: testIdent("Alice", "alice@example.com", 820),
		Encoding:  opt.Of("ISO-8859-1"),
		Message:   object.NewBytesContent([]byte("Caf\xe9\nlait\n\nBody\n")),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Persist(ctx, cLatinMulti); err != nil {
		t.Fatal(err)
	}
	tAs4 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"as.txt": regFile("4\n")})
	cFixLatin := mustCommit(ctx, store, tAs4, []object.Commit{cLatinMulti}, "fixup! Café lait\n", 830)

	asReq := merge.DefaultPlanSequenceRequest()
	asReq.Branch = cFixLatin
	asReq.Upstream = c0
	asReq.Autosquash = true
	asPlan, err := merge.PlanSequence(ctx, store, asReq)
	if err != nil {
		t.Fatalf("PlanSequence(Autosquash edge cases): %v", err)
	}
	if len(asPlan.Instructions) != 4 {
		t.Fatalf("Autosquash instructions len = %d, want 4", len(asPlan.Instructions))
	}
	// [0] pick important, [1] pick fixup!important (NOT converted to fixup!), [2] pick Café lait, [3] fixup Café lait!
	if asPlan.Instructions[0].Kind != merge.InstPick ||
		asPlan.Instructions[1].Kind != merge.InstPick || asPlan.Instructions[1].Commit.ID() != cNoSpace.ID() ||
		asPlan.Instructions[2].Kind != merge.InstPick || asPlan.Instructions[2].Commit.ID() != cLatinMulti.ID() ||
		asPlan.Instructions[3].Kind != merge.InstFixup || asPlan.Instructions[3].Commit.ID() != cFixLatin.ID() {
		t.Fatalf("Autosquash edge ordering mismatch: %+v", asPlan.Instructions)
	}

	// `--rebase-merges` (`!RebaseCousins`) external cousin commit uses UTF-8 joined `reset <id> # Café lait`!
	tForkAfterLatin := mustTreeFromFiles(ctx, store, map[string]fileSpec{"as.txt": regFile("5\n")})
	cForkAfterLatin := mustCommit(ctx, store, tForkAfterLatin, []object.Commit{cLatinMulti}, "Onto fork\n", 835)
	tBranchOnFork := mustTreeFromFiles(ctx, store, map[string]fileSpec{"as.txt": regFile("6\n")})
	cBranchOnFork := mustCommit(ctx, store, tBranchOnFork, []object.Commit{cForkAfterLatin}, "Branch work\n", 838)
	tCousinChild := mustTreeFromFiles(ctx, store, map[string]fileSpec{"as.txt": regFile("3\n"), "cousin.txt": regFile("c\n")})
	cCousinChild := mustCommit(ctx, store, tCousinChild, []object.Commit{cLatinMulti}, "Cousin work\n", 840)
	tCousinMerge := mustTreeFromFiles(ctx, store, map[string]fileSpec{"as.txt": regFile("6\n"), "cousin.txt": regFile("c\n")})
	cCousinMerge := mustCommit(ctx, store, tCousinMerge, []object.Commit{cBranchOnFork, cCousinChild}, "Merge cousin\n", 850)

	cousinReq := merge.DefaultPlanSequenceRequest()
	cousinReq.Branch = cCousinMerge
	cousinReq.Upstream = cForkAfterLatin
	cousinReq.RebaseMerges = true
	cousinReq.RebaseCousins = false
	cousinPlan, err := merge.PlanSequence(ctx, store, cousinReq)
	if err != nil {
		t.Fatalf("PlanSequence(RebaseMerges cousin subject): %v", err)
	}
	if !strings.Contains(string(cousinPlan.CanonicalTodoBytes), "# Café lait\n") {
		t.Fatalf("expected UTF-8 joined reset comment `# Café lait` in RebaseMerges todo, got:\n%s", cousinPlan.CanonicalTodoBytes)
	}

	// 8. Rune-safe Unicode label sanitization, UTF-8 rune-boundary truncation,
	// empty-after-sanitization `rev-<short>` fallback, and collision suffixing (`-2`).
	tU1 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"u.txt": regFile("1\n")})
	cU1 := mustCommit(ctx, store, tU1, []object.Commit{c0}, "Base u\n", 900)
	tUSide1 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"u.txt": regFile("1\n"), "u1.txt": regFile("1\n")})
	cUSide1 := mustCommit(ctx, store, tUSide1, []object.Commit{cU1}, "Side unicode\n", 910)
	tUSide2 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"u.txt": regFile("1\n"), "u2.txt": regFile("2\n")})
	cUSide2 := mustCommit(ctx, store, tUSide2, []object.Commit{cU1}, "Side punct\n", 920)
	tUSide3 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"u.txt": regFile("1\n"), "u3.txt": regFile("3\n")})
	cUSide3 := mustCommit(ctx, store, tUSide3, []object.Commit{cU1}, "Side collide\n", 930)
	tUM1 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"u.txt": regFile("1\n"), "u1.txt": regFile("1\n")})
	cUM1 := mustCommit(ctx, store, tUM1, []object.Commit{cU1, cUSide1}, "Merge branch 'café/日本語'\n", 940)
	tUM2 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"u.txt": regFile("1\n"), "u1.txt": regFile("1\n"), "u2.txt": regFile("2\n")})
	cUM2 := mustCommit(ctx, store, tUM2, []object.Commit{cUM1, cUSide2}, "Merge branch '!!!'\n", 950)
	tUM3 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"u.txt": regFile("1\n"), "u1.txt": regFile("1\n"), "u2.txt": regFile("2\n"), "u3.txt": regFile("3\n")})
	cUM3 := mustCommit(ctx, store, tUM3, []object.Commit{cUM2, cUSide3}, "Merge branch 'CAFÉ/日本語'\n", 960)

	uniReq := merge.DefaultPlanSequenceRequest()
	uniReq.Branch = cUM3
	uniReq.Upstream = c0
	uniReq.RebaseMerges = true
	uniReq.AbbrevLen = 7
	// "café" = 5 bytes, "-" = 1 byte, "日" = 3 bytes -> 9 bytes <= 10; next rune "本" (+3 -> 12 > 10) must stop cleanly at rune boundary.
	uniReq.MaxLabelLength = 10
	uniPlan, err := merge.PlanSequence(ctx, store, uniReq)
	if err != nil {
		t.Fatalf("PlanSequence(Unicode labels): %v", err)
	}
	uniTodo := string(uniPlan.CanonicalTodoBytes)
	wantRevFallback := "label rev-" + cUSide2.ID().String()[:7] + "\n"
	for _, snippet := range []string{
		"label café-日\n",
		wantRevFallback,
		"label CAFÉ-日-2\n",
	} {
		if !strings.Contains(uniTodo, snippet) {
			t.Fatalf("Unicode label todo missing %q:\n%s", snippet, uniTodo)
		}
	}

	// Invalid UTF-8 bytes in a local branch decoration are treated as separators
	// rather than emitted raw, while Latin-1 commit subjects decode to UTF-8 letters.
	tBadUTF8Side := mustTreeFromFiles(ctx, store, map[string]fileSpec{"u.txt": regFile("1\n"), "badu.txt": regFile("x\n")})
	cBadUTF8Side := mustCommit(ctx, store, tBadUTF8Side, []object.Commit{cU1}, "Side bad utf8\n", 965)
	cBadUTF8Merge, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tBadUTF8Side,
		Parents:   []object.Commit{cU1, cBadUTF8Side},
		Author:    testIdent("Alice", "alice@example.com", 966),
		Committer: testIdent("Alice", "alice@example.com", 966),
		Message:   object.NewBytesContent([]byte("Merge branch 'bad\xffutf8'\n")),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Persist(ctx, cBadUTF8Merge); err != nil {
		t.Fatal(err)
	}
	badUTF8Req := merge.DefaultPlanSequenceRequest()
	badUTF8Req.Branch = cBadUTF8Merge
	badUTF8Req.Upstream = c0
	badUTF8Req.RebaseMerges = true
	badUTF8Plan, err := merge.PlanSequence(ctx, store, badUTF8Req)
	if err != nil {
		t.Fatalf("PlanSequence(Latin-1 subject label): %v", err)
	}
	if !strings.Contains(string(badUTF8Plan.CanonicalTodoBytes), "label badÿutf8\n") {
		t.Fatalf("Latin-1 subject did not decode to label badÿutf8:\n%s", badUTF8Plan.CanonicalTodoBytes)
	}
	badUTF8Req.LocalBranches = []merge.BranchDecoration{
		{Ref: reference.MustNewName("refs/heads/bad\xffref"), Target: cBadUTF8Side.ID()},
	}
	badDecPlan, err := merge.PlanSequence(ctx, store, badUTF8Req)
	if err != nil {
		t.Fatalf("PlanSequence(invalid UTF-8 branch decoration): %v", err)
	}
	if !strings.Contains(string(badDecPlan.CanonicalTodoBytes), "label bad-ref\n") {
		t.Fatalf("invalid UTF-8 branch decoration did not sanitize to label bad-ref:\n%s", badDecPlan.CanonicalTodoBytes)
	}

	// 9. Autosquash OID-chained fixup targeting an earlier fixup commit preserves
	// nested target order without dropping the chained fixup!
	tCh1 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"ch.txt": regFile("1\n")})
	cCh1 := mustCommit(ctx, store, tCh1, []object.Commit{c0}, "Target base\n", 970)
	tCh2 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"ch.txt": regFile("2\n")})
	cCh2 := mustCommit(ctx, store, tCh2, []object.Commit{cCh1}, "Unrelated middle\n", 975)
	tCh3 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"ch.txt": regFile("3\n")})
	cCh3 := mustCommit(ctx, store, tCh3, []object.Commit{cCh2}, "fixup! Target base\n", 980)
	tCh4 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"ch.txt": regFile("4\n")})
	cCh4 := mustCommit(ctx, store, tCh4, []object.Commit{cCh3}, "fixup! "+cCh3.ID().String()[:7]+"\n", 985)
	tCh5 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"ch.txt": regFile("5\n")})
	cCh5 := mustCommit(ctx, store, tCh5, []object.Commit{cCh4}, "squash! Target base\n", 990)

	chReq := merge.DefaultPlanSequenceRequest()
	chReq.Branch = cCh5
	chReq.Upstream = c0
	chReq.Autosquash = true
	chPlan, err := merge.PlanSequence(ctx, store, chReq)
	if err != nil {
		t.Fatalf("PlanSequence(chained autosquash): %v", err)
	}
	wantIDs := []object.ID{cCh1.ID(), cCh3.ID(), cCh4.ID(), cCh5.ID(), cCh2.ID()}
	wantChKinds := []merge.InstructionKind{merge.InstPick, merge.InstFixup, merge.InstFixup, merge.InstSquash, merge.InstPick}
	if len(chPlan.Instructions) != len(wantIDs) {
		t.Fatalf("chained autosquash len = %d, want %d\n%s", len(chPlan.Instructions), len(wantIDs), chPlan.CanonicalTodoBytes)
	}
	for i := range wantIDs {
		if chPlan.Instructions[i].Commit.ID() != wantIDs[i] || chPlan.Instructions[i].Kind != wantChKinds[i] {
			t.Fatalf("chained autosquash[%d] = (%v, %s), want (%v, %s)\n%s",
				i, chPlan.Instructions[i].Kind, chPlan.Instructions[i].Commit.ID(), wantChKinds[i], wantIDs[i], chPlan.CanonicalTodoBytes)
		}
	}

	// Validate generated RebaseMerges plans and verify ParseTodo round-trip.
	valOpts := merge.DefaultValidatePlanOptions()
	if _, err := merge.ValidateSequencePlan(ctx, rmPlan.Instructions, valOpts); err != nil {
		t.Fatalf("ValidateSequencePlan(rmPlan): %v\n%s", err, rmPlan.CanonicalTodoBytes)
	}
	parsedRM, err := merge.ParseTodo(ctx, rmPlan.CanonicalTodoBytes, merge.ParseTodoOptions{
		Kind: merge.SequenceRebase,
		Resolver: merge.CommitResolverFunc(func(rCtx context.Context, spec string) (object.Commit, error) {
			id, pErr := object.ParseID(object.SHA1, spec)
			if pErr != nil {
				return nil, pErr
			}
			obj, oErr := store.Object(rCtx, id)
			if oErr != nil {
				return nil, oErr
			}
			return obj.(object.Commit), nil
		}),
	})
	if err != nil {
		t.Fatalf("ParseTodo(rmPlan): %v\n%s", err, rmPlan.CanonicalTodoBytes)
	}
	if len(parsedRM.Instructions) != len(rmPlan.Instructions) {
		t.Fatalf("ParseTodo(rmPlan) len = %d, want %d", len(parsedRM.Instructions), len(rmPlan.Instructions))
	}

	// 10. Shared external boundary commit & external merge 2nd-parent across
	// RebaseCousins=false and RebaseCousins=true: external abbreviations must
	// never leak into defined labels (so `reset` stays commit-backed under
	// RebaseCousins=false and resets to `onto` under RebaseCousins=true).
	tExt := mustTreeFromFiles(ctx, store, map[string]fileSpec{"ext.txt": regFile("ext\n")})
	cExt := mustCommit(ctx, store, tExt, []object.Commit{c0}, "fixup! Mainline work\n", 1000)
	tUpNew := mustTreeFromFiles(ctx, store, map[string]fileSpec{"ext.txt": regFile("ext\n"), "up.txt": regFile("up\n")})
	cUpNew := mustCommit(ctx, store, tUpNew, []object.Commit{cExt}, "Upstream tip\n", 1010)
	tMainWork := mustTreeFromFiles(ctx, store, map[string]fileSpec{"ext.txt": regFile("ext\n"), "up.txt": regFile("up\n"), "m.txt": regFile("m\n")})
	cMainWork := mustCommit(ctx, store, tMainWork, []object.Commit{cUpNew}, "Mainline work\n", 1020)
	tCousin1 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"ext.txt": regFile("ext\n"), "c1.txt": regFile("1\n")})
	cCousin1 := mustCommit(ctx, store, tCousin1, []object.Commit{cExt}, "Cousin one\n", 1030)
	tCousin2 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"ext.txt": regFile("ext\n"), "c2.txt": regFile("2\n")})
	cCousin2 := mustCommit(ctx, store, tCousin2, []object.Commit{cExt}, "Cousin two\n", 1040)
	tMExt1 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"ext.txt": regFile("ext\n"), "up.txt": regFile("up\n"), "m.txt": regFile("m\n"), "c1.txt": regFile("1\n")})
	cMExt1 := mustCommit(ctx, store, tMExt1, []object.Commit{cMainWork, cExt, cCousin1}, "fixup! Mainline work\n", 1050)
	tMExt2 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"ext.txt": regFile("ext\n"), "up.txt": regFile("up\n"), "m.txt": regFile("m\n"), "c1.txt": regFile("1\n"), "c2.txt": regFile("2\n")})
	cMExt2 := mustCommit(ctx, store, tMExt2, []object.Commit{cMExt1, cCousin2}, "Merge branch 'cousin2'\n", 1060)
	tAfterExt := mustTreeFromFiles(ctx, store, map[string]fileSpec{"ext.txt": regFile("ext\n"), "up.txt": regFile("up\n"), "m.txt": regFile("m\n"), "c1.txt": regFile("1\n"), "c2.txt": regFile("2\n"), "after.txt": regFile("a\n")})
	cFixTargetingExt := mustCommit(ctx, store, tAfterExt, []object.Commit{cMExt2}, "fixup! "+cExt.ID().String()[:7]+"\n", 1070)

	for _, rebaseCousins := range []bool{false, true} {
		extReq := merge.DefaultPlanSequenceRequest()
		extReq.Branch = cFixTargetingExt
		extReq.Upstream = cUpNew
		extReq.RebaseMerges = true
		extReq.RebaseCousins = rebaseCousins
		extReq.Autosquash = true
		extReq.AbbrevLen = 7
		extPlan, pErr := merge.PlanSequence(ctx, store, extReq)
		if pErr != nil {
			t.Fatalf("PlanSequence(shared external, RebaseCousins=%v): %v", rebaseCousins, pErr)
		}
		if _, vErr := merge.ValidateSequencePlan(ctx, extPlan.Instructions, valOpts); vErr != nil {
			t.Fatalf("ValidateSequencePlan(shared external, RebaseCousins=%v): %v\n%s", rebaseCousins, vErr, extPlan.CanonicalTodoBytes)
		}
		commitResets := 0
		ontoResets := 0
		sawMergeM1 := false
		for _, ins := range extPlan.Instructions {
			if ins.Kind == merge.InstReset {
				if ins.Commit != nil && ins.Commit.ID() == cExt.ID() {
					commitResets++
				}
				if ins.Label == "onto" {
					ontoResets++
				}
			}
			if ins.Commit != nil && ins.Commit.ID() == cMExt1.ID() {
				if ins.Kind != merge.InstMerge {
					t.Fatalf("RebaseCousins=%v: merge commit with fixup! subject mutated to %v", rebaseCousins, ins.Kind)
				}
				sawMergeM1 = true
			}
			if ins.Commit != nil && ins.Commit.ID() == cFixTargetingExt.ID() && ins.Kind != merge.InstPick {
				t.Fatalf("RebaseCousins=%v: fixup targeting external reset commit must remain InstPick, got %v", rebaseCousins, ins.Kind)
			}
		}
		if !sawMergeM1 {
			t.Fatalf("RebaseCousins=%v: missing InstMerge for cMExt1\n%s", rebaseCousins, extPlan.CanonicalTodoBytes)
		}
		if !rebaseCousins && commitResets != 2 {
			t.Fatalf("RebaseCousins=false expected 2 commit-backed resets to cExt, got %d\n%s", commitResets, extPlan.CanonicalTodoBytes)
		}
		if rebaseCousins && (commitResets != 0 || ontoResets < 3) {
			t.Fatalf("RebaseCousins=true expected 0 external resets and >=3 onto resets, got commitResets=%d ontoResets=%d\n%s",
				commitResets, ontoResets, extPlan.CanonicalTodoBytes)
		}
	}

	// 11. Single-parent `fixup!` CAN still target an earlier `InstMerge` commit
	// (while a merge commit whose own subject starts with `fixup!` stays `InstMerge`).
	tFixMergeTarget := mustTreeFromFiles(ctx, store, map[string]fileSpec{
		"ext.txt": regFile("ext\n"), "up.txt": regFile("up\n"), "m.txt": regFile("m\n"),
		"c1.txt": regFile("1\n"), "c2.txt": regFile("2\n"), "after.txt": regFile("a\n"), "fixm.txt": regFile("fm\n"),
	})
	cFixMergeTarget := mustCommit(ctx, store, tFixMergeTarget, []object.Commit{cFixTargetingExt}, "fixup! Merge branch 'cousin2'\n", 1080)
	mtReq := merge.DefaultPlanSequenceRequest()
	mtReq.Branch = cFixMergeTarget
	mtReq.Upstream = cUpNew
	mtReq.RebaseMerges = true
	mtReq.Autosquash = true
	mtPlan, err := merge.PlanSequence(ctx, store, mtReq)
	if err != nil {
		t.Fatalf("PlanSequence(fixup targeting InstMerge): %v", err)
	}
	if _, err := merge.ValidateSequencePlan(ctx, mtPlan.Instructions, valOpts); err != nil {
		t.Fatalf("ValidateSequencePlan(fixup targeting InstMerge): %v\n%s", err, mtPlan.CanonicalTodoBytes)
	}
	foundFixAfterMerge := false
	for i := 1; i < len(mtPlan.Instructions); i++ {
		prev := mtPlan.Instructions[i-1]
		cur := mtPlan.Instructions[i]
		if prev.Kind == merge.InstMerge && prev.Commit.ID() == cMExt2.ID() &&
			cur.Kind == merge.InstFixup && cur.Commit.ID() == cFixMergeTarget.ID() {
			foundFixAfterMerge = true
		}
	}
	if !foundFixAfterMerge {
		t.Fatalf("expected fixup targeting InstMerge directly after merge -C cMExt2:\n%s", mtPlan.CanonicalTodoBytes)
	}

	// 12. Root=true, Onto=nil, RebaseMerges=true reserves "onto" so a branch named "onto"
	// becomes "onto-2" and never clobbers the initial `label onto`.
	tOntoRoot := mustTreeFromFiles(ctx, store, map[string]fileSpec{"r.txt": regFile("r\n")})
	cOntoRoot := mustCommit(ctx, store, tOntoRoot, nil, "Root\n", 1100)
	tOntoSide := mustTreeFromFiles(ctx, store, map[string]fileSpec{"r.txt": regFile("r\n"), "s.txt": regFile("s\n")})
	cOntoSide := mustCommit(ctx, store, tOntoSide, []object.Commit{cOntoRoot}, "Side onto\n", 1110)
	tOntoMain := mustTreeFromFiles(ctx, store, map[string]fileSpec{"r.txt": regFile("r\n"), "m.txt": regFile("m\n")})
	cOntoMain := mustCommit(ctx, store, tOntoMain, []object.Commit{cOntoRoot}, "Main\n", 1120)
	tOntoMerge := mustTreeFromFiles(ctx, store, map[string]fileSpec{"r.txt": regFile("r\n"), "s.txt": regFile("s\n"), "m.txt": regFile("m\n")})
	cOntoMerge := mustCommit(ctx, store, tOntoMerge, []object.Commit{cOntoMain, cOntoSide}, "Merge branch 'onto'\n", 1130)

	ontoNameReq := merge.DefaultPlanSequenceRequest()
	ontoNameReq.Branch = cOntoMerge
	ontoNameReq.Root = true
	ontoNameReq.RebaseMerges = true
	ontoNameReq.RebaseCousins = true
	ontoNameReq.Author = actor
	ontoNameReq.Committer = actor
	ontoNamePlan, err := merge.PlanSequence(ctx, store, ontoNameReq)
	if err != nil {
		t.Fatalf("PlanSequence(Root + branch named onto): %v", err)
	}
	if _, err := merge.ValidateSequencePlan(ctx, ontoNamePlan.Instructions, valOpts); err != nil {
		t.Fatalf("ValidateSequencePlan(Root + branch named onto): %v\n%s", err, ontoNamePlan.CanonicalTodoBytes)
	}
	if !strings.Contains(string(ontoNamePlan.CanonicalTodoBytes), "label onto-2\n") {
		t.Fatalf("expected branch named 'onto' to receive label onto-2 under Root=true:\n%s", ontoNamePlan.CanonicalTodoBytes)
	}

	// 13. Omitted empty root chain under Root=true, Onto=nil, KeepInitialEmpty=false,
	// RebaseMerges=true, RebaseCousins=false never emits `label`/`update-ref` on an
	// unborn tip and both validates and executes cleanly!
	emptyT := mustTreeFromFiles(ctx, store, nil)
	cEmptyR0 := mustCommit(ctx, store, emptyT, nil, "Empty root 0\n", 1200)
	cEmptyR1 := mustCommit(ctx, store, emptyT, []object.Commit{cEmptyR0}, "Empty root 1\n", 1210)
	tERMain := mustTreeFromFiles(ctx, store, map[string]fileSpec{"er_m.txt": regFile("m\n")})
	cERMain := mustCommit(ctx, store, tERMain, []object.Commit{cEmptyR1}, "ER main\n", 1220)
	tERSide := mustTreeFromFiles(ctx, store, map[string]fileSpec{"er_s.txt": regFile("s\n")})
	cERSide := mustCommit(ctx, store, tERSide, []object.Commit{cEmptyR1}, "ER side\n", 1230)
	tERMerge := mustTreeFromFiles(ctx, store, map[string]fileSpec{"er_m.txt": regFile("m\n"), "er_s.txt": regFile("s\n")})
	cERMerge := mustCommit(ctx, store, tERMerge, []object.Commit{cERMain, cERSide}, "Merge branch 'erside'\n", 1240)

	erReq := merge.DefaultPlanSequenceRequest()
	erReq.Branch = cERMerge
	erReq.Root = true
	erReq.KeepInitialEmpty = false
	erReq.RebaseMerges = true
	erReq.RebaseCousins = false
	erReq.UpdateRefs = true
	erReq.LocalBranches = []merge.BranchDecoration{
		{Ref: reference.MustNewName("refs/heads/on-empty-root"), Target: cEmptyR1.ID()},
	}
	erReq.Author = actor
	erReq.Committer = actor
	erPlan, err := merge.PlanSequence(ctx, store, erReq)
	if err != nil {
		t.Fatalf("PlanSequence(omitted empty root RebaseMerges): %v", err)
	}
	if len(erPlan.UpdateRefTargets) != 0 {
		t.Fatalf("UpdateRefTargets on omitted unborn root = %v, want empty", erPlan.UpdateRefTargets)
	}
	if _, err := merge.ValidateSequencePlan(ctx, erPlan.Instructions, valOpts); err != nil {
		t.Fatalf("ValidateSequencePlan(omitted empty root RebaseMerges): %v\n%s", err, erPlan.CanonicalTodoBytes)
	}
	erRunReq := merge.DefaultRunSequenceRequest()
	erRunReq.CurrentTip = erPlan.Onto
	erRunReq.Onto = erPlan.Onto
	erRunReq.SyntheticOntoCommit = erPlan.SyntheticOntoCommit
	erRunReq.SyntheticOntoTree = erPlan.SyntheticOntoTree
	erRunReq.Instructions = erPlan.Instructions
	erRunReq.Options.Prepare.Author = actor
	erRunReq.Options.Prepare.Committer = actor
	erRunRes, err := merge.RunSequence(ctx, store, nil, nil, erRunReq)
	if err != nil || erRunRes.Stopped {
		t.Fatalf("RunSequence(omitted empty root RebaseMerges) = (%+v, %v)\ntodo:\n%s", erRunRes, err, erPlan.CanonicalTodoBytes)
	}

	// Same omitted empty root in linear Root=true, Onto=nil mode also suppresses
	// unborn update-ref both in Instructions and UpdateRefTargets.
	linEmptyReq := merge.DefaultPlanSequenceRequest()
	linEmptyReq.Branch = cERMain
	linEmptyReq.Root = true
	linEmptyReq.KeepInitialEmpty = false
	linEmptyReq.UpdateRefs = true
	linEmptyReq.LocalBranches = []merge.BranchDecoration{
		{Ref: reference.MustNewName("refs/heads/on-empty-root"), Target: cEmptyR1.ID()},
	}
	linEmptyReq.Author = actor
	linEmptyReq.Committer = actor
	linEmptyPlan, err := merge.PlanSequence(ctx, store, linEmptyReq)
	if err != nil {
		t.Fatalf("PlanSequence(omitted empty root linear): %v", err)
	}
	if len(linEmptyPlan.UpdateRefTargets) != 0 {
		t.Fatalf("linear UpdateRefTargets on omitted unborn root = %v, want empty", linEmptyPlan.UpdateRefTargets)
	}
	linRunReq := merge.DefaultRunSequenceRequest()
	linRunReq.CurrentTip = linEmptyPlan.Onto
	linRunReq.Onto = linEmptyPlan.Onto
	linRunReq.SyntheticOntoCommit = linEmptyPlan.SyntheticOntoCommit
	linRunReq.SyntheticOntoTree = linEmptyPlan.SyntheticOntoTree
	linRunReq.Instructions = linEmptyPlan.Instructions
	linRunReq.Options.Prepare.Author = actor
	linRunReq.Options.Prepare.Committer = actor
	if linRunRes, err := merge.RunSequence(ctx, store, nil, nil, linRunReq); err != nil || linRunRes.Stopped {
		t.Fatalf("RunSequence(omitted empty root linear) = (%+v, %v)\ntodo:\n%s", linRunRes, err, linEmptyPlan.CanonicalTodoBytes)
	}

	// 14. Merge whose second parent is an omitted empty root commit under
	// Root=true, Onto=nil, KeepInitialEmpty=false, RebaseMerges=true (for both
	// RebaseCousins=false and RebaseCousins=true) treats that second parent as
	// an external commit target rather than emitting an undefined label, and
	// both validates and executes cleanly!
	tMainOnly := mustTreeFromFiles(ctx, store, map[string]fileSpec{"main_only.txt": regFile("main\n")})
	cMainRoot := mustCommit(ctx, store, tMainOnly, nil, "Non-empty main root\n", 1300)
	cEmptySide := mustCommit(ctx, store, emptyT, nil, "Empty unrelated side root\n", 1310)
	cMergeEmptySide := mustCommit(ctx, store, tMainOnly, []object.Commit{cMainRoot, cEmptySide}, "Merge empty side\n", 1320)
	for _, cousins := range []bool{false, true} {
		msReq := merge.DefaultPlanSequenceRequest()
		msReq.Branch = cMergeEmptySide
		msReq.Root = true
		msReq.KeepInitialEmpty = false
		msReq.RebaseMerges = true
		msReq.RebaseCousins = cousins
		msReq.UpdateRefs = true
		msReq.LocalBranches = []merge.BranchDecoration{
			{Ref: reference.MustNewName("refs/heads/empty-side"), Target: cEmptySide.ID()},
		}
		msReq.Author = actor
		msReq.Committer = actor
		msPlan, err := merge.PlanSequence(ctx, store, msReq)
		if err != nil {
			t.Fatalf("PlanSequence(merge omitted empty root, cousins=%v): %v", cousins, err)
		}
		if len(msPlan.UpdateRefTargets) != 0 {
			t.Fatalf("cousins=%v: UpdateRefTargets = %v, want empty", cousins, msPlan.UpdateRefTargets)
		}
		if _, err := merge.ValidateSequencePlan(ctx, msPlan.Instructions, valOpts); err != nil {
			t.Fatalf("ValidateSequencePlan(merge omitted empty root, cousins=%v): %v\n%s", cousins, err, msPlan.CanonicalTodoBytes)
		}
		foundExtTarget := false
		for _, ins := range msPlan.Instructions {
			if ins.Kind == merge.InstMerge && ins.Commit != nil && ins.Commit.ID() == cMergeEmptySide.ID() {
				for _, mt := range ins.MergeTargets {
					if mt.Label != "" {
						t.Fatalf("cousins=%v: expected external commit target for omitted empty root, got label %q\n%s", cousins, mt.Label, msPlan.CanonicalTodoBytes)
					}
					if mt.Commit != nil && mt.Commit.ID() == cEmptySide.ID() {
						foundExtTarget = true
					}
				}
			}
		}
		if !foundExtTarget {
			t.Fatalf("cousins=%v: missing external commit target for cEmptySide in InstMerge:\n%s", cousins, msPlan.CanonicalTodoBytes)
		}
		msRunReq := merge.DefaultRunSequenceRequest()
		msRunReq.CurrentTip = msPlan.Onto
		msRunReq.Onto = msPlan.Onto
		msRunReq.SyntheticOntoCommit = msPlan.SyntheticOntoCommit
		msRunReq.SyntheticOntoTree = msPlan.SyntheticOntoTree
		msRunReq.Instructions = msPlan.Instructions
		msRunReq.Options.Prepare.Author = actor
		msRunReq.Options.Prepare.Committer = actor
		msRunRes, err := merge.RunSequence(ctx, store, nil, nil, msRunReq)
		if err != nil || msRunRes.Stopped {
			t.Fatalf("RunSequence(merge omitted empty root, cousins=%v) = (%+v, %v)\ntodo:\n%s", cousins, msRunRes, err, msPlan.CanonicalTodoBytes)
		}
	}
}
