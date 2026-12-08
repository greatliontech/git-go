package maintenance_test

import (
	"context"
	"errors"
	"github.com/greatliontech/stipulator/stipulate"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/repack"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/porcelain/maintenance"
	"github.com/greatliontech/git-go/porcelain/rerere"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/syntax/gitdate"
	"github.com/greatliontech/git-go/worktree"
	"os"
	"path/filepath"
)

func TestRunAutoHooksGCReevaluationStoppingAndPostCommand(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-maintenance-inputs",
		"REQ-maintenance-compose",
		"REQ-maintenance-no-implicit",
		"REQ-maintenance-no-detach",
		"REQ-maintenance-events",
		"REQ-maintenance-auto-evaluation",
		"REQ-maintenance-auto-hook",
		"REQ-maintenance-gc-auto-hook",
		"REQ-maintenance-hook-programs",
		"REQ-maintenance-post-command",
		"REQ-maintenance-gc",
		"REQ-maintenance-gc-loose-only",
		"REQ-maintenance-options",
		"REQ-maintenance-exclusion",
		"REQ-maintenance-native-lock",
		"REQ-maintenance-task-guarantee",
		"REQ-maintenance-run-guarantee",
		"REQ-maintenance-run-success",
		"REQ-maintenance-run-stop",
		"REQ-maintenance-outcomes",
		"REQ-maintenance-precedence",
		"REQ-maintenance-live-run",
		"REQ-maintenance-finite",
	)
	ctx := context.Background()
	evalNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	repo, layout := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, false)
	rrStore, err := rerere.NewMemStore(object.SHA1)
	if err != nil {
		t.Fatalf("NewMemStore: %v", err)
	}
	tgt := mustForRepo(t, repo).WithRerere(rrStore)

	looseIDs := populateLooseBlobs(t, repo.RawObjects(), 28) // `gc.auto=27` due via loose-object count (`LooseOnlyDue=true`)!
	oldTime := evalNow.Add(-30 * 24 * time.Hour)
	for _, id := range looseIDs {
		p := filepath.Join(layout.ObjectsDir, id.String()[:2], id.String()[2:])
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatalf("Chtimes(%s): %v", p, err)
		}
	}
	b := mustPersistBlob(t, repo.RawObjects(), []byte("root"))
	tr := mustPersistTree(t, repo.RawObjects(), treeEntrySpec{Name: "r.txt", Mode: object.ModeRegular, Target: b})
	c := mustPersistCommit(t, repo.RawObjects(), tr, nil, "init\n", evalNow)
	mustSetDirectRef(t, repo.References(), "refs/heads/main", c.ID())

	// 1. Run-wide `PreAutoGC` refusal skips all selected tasks and returns `HookRefused: true, err == nil`
	// (`REQ-maintenance-auto-hook`).
	runOpts := maintenance.DefaultRunOptions(evalNow)
	runOpts.Selection = maintenance.TaskSelectionOptions{
		Tasks: []maintenance.TaskName{maintenance.TaskGC, maintenance.TaskCommitGraph},
		Auto:  true,
	}
	runOpts.Thresholds.GCAuto = 27
	runOpts.Thresholds.CommitGraphAuto = 1
	var hookCalls []maintenance.PreAutoGCInput
	runOpts.PreAutoGC = maintenance.PreAutoGCHookFunc(func(_ context.Context, in maintenance.PreAutoGCInput) (maintenance.PreAutoGCDecision, error) {
		hookCalls = append(hookCalls, in)
		return maintenance.PreAutoGCDecision{
			Allowed:  false,
			ExitCode: 7,
			Stderr:   []byte("busy\n"),
			Reason:   "refused run-wide",
		}, nil
	})

	refusedRes, err := maintenance.Run(ctx, tgt, runOpts)
	if err != nil {
		t.Fatalf("Run(run-wide refusal) unexpected err: %v", err)
	}
	if !refusedRes.HookRefused || refusedRes.Refusal == nil || refusedRes.Refusal.ExitCode != 7 || len(hookCalls) != 1 {
		t.Fatalf("refusedRes = %+v, hookCalls = %d", refusedRes, len(hookCalls))
	}
	if len(refusedRes.UnattemptedSteps) != 3 { // gc(fg), gc(bg), commit-graph(bg)
		t.Fatalf("UnattemptedSteps = %+v, want 3 steps", refusedRes.UnattemptedSteps)
	}

	// 2. Non-standalone maintenance auto run invokes `PreAutoGC` AGAIN before `gc`'s background phase;
	// refusing the second call skips ONLY `gc`'s background steps, retains `gc`'s foreground record,
	// and executes `commit-graph` (`REQ-maintenance-gc-auto-hook`)!
	hookCalls = nil
	runOpts.PreAutoGC = maintenance.PreAutoGCHookFunc(func(_ context.Context, in maintenance.PreAutoGCInput) (maintenance.PreAutoGCDecision, error) {
		hookCalls = append(hookCalls, in)
		if len(hookCalls) == 1 {
			return maintenance.PreAutoGCDecision{Allowed: true}, nil
		}
		return maintenance.PreAutoGCDecision{
			Allowed:  false,
			ExitCode: 9,
			Reason:   "skip gc background only",
		}, nil
	})
	partialRefRes, err := maintenance.Run(ctx, tgt, runOpts)
	if err != nil {
		t.Fatalf("Run(gc bg refusal): %v", err)
	}
	if len(hookCalls) != 2 || partialRefRes.HookRefused || !partialRefRes.GCBackgroundRefused {
		t.Fatalf("partialRefRes = %+v, hookCalls = %+v", partialRefRes, hookCalls)
	}
	cgRec, hasCG := partialRefRes.RecordFor(maintenance.TaskCommitGraph)
	if !hasCG || cgRec.CommitGraphResult == nil {
		t.Fatalf("expected commit-graph to run after gc background hook refusal, got %+v", cgRec)
	}

	// 3. `StandaloneGC: true` invokes `PreAutoGC` ONLY ONCE (`REQ-maintenance-gc-auto-hook`),
	// and `LooseOnlyDue` packs loose objects into a single pack without bitmap writing (`REQ-maintenance-gc-loose-only`).
	hookCalls = nil
	standaloneOpts := maintenance.DefaultRunOptions(evalNow)
	standaloneOpts.StandaloneGC = true
	standaloneOpts.Thresholds.GCAuto = 27
	standaloneOpts.Selection = maintenance.TaskSelectionOptions{
		Tasks: []maintenance.TaskName{maintenance.TaskGC},
		Auto:  true,
	}
	standaloneOpts.PreAutoGC = maintenance.PreAutoGCHookFunc(func(_ context.Context, in maintenance.PreAutoGCInput) (maintenance.PreAutoGCDecision, error) {
		hookCalls = append(hookCalls, in)
		return maintenance.PreAutoGCDecision{Allowed: true}, nil
	})
	stdRes, err := maintenance.Run(ctx, tgt, standaloneOpts)
	if err != nil {
		t.Fatalf("Run(StandaloneGC): %v", err)
	}
	if len(hookCalls) != 1 {
		t.Fatalf("StandaloneGC called PreAutoGC %d times, want 1", len(hookCalls))
	}
	gcRec, _ := stdRes.RecordFor(maintenance.TaskGC)
	if len(gcRec.WrittenPacks) != 1 || len(gcRec.RemovedObjects) != 28 {
		t.Fatalf("expected LooseOnlyDue GC to write 1 pack and prune 28 expired loose blobs, got %+v", gcRec)
	}
	postDec, err := maintenance.PlanGCThreshold(ctx, tgt, 27, 50)
	if err != nil || postDec.Due {
		t.Fatalf("expected PlanGCThreshold after LooseOnlyDue GC to report Due=false, got (%+v, %v)", postDec, err)
	}

	// 4. Mid-run uncertain failure (`ErrOutcomeUnknown`) populates `CompletedSteps`, `FailedStep`,
	// `UncertainSteps`, and `UnattemptedSteps` (`REQ-maintenance-run-stop`).
	stopOpts := maintenance.DefaultRunOptions(evalNow)
	stopOpts.Selection = maintenance.TaskSelectionOptions{
		Tasks: []maintenance.TaskName{
			maintenance.TaskPackRefs,
			maintenance.TaskUpdateServerInfo,
			maintenance.TaskCommitGraph,
		},
	}
	uncertainTree := &uncertainPublishTree{Tree: filetree.NewMem(filetree.MemOptions{})}
	stopRes, stopErr := maintenance.Run(ctx, tgt.WithCommonTree(uncertainTree), stopOpts)
	var pRunErr *maintenance.PartialRunError
	if !errors.As(stopErr, &pRunErr) || !errors.Is(stopErr, filetree.ErrOutcomeUnknown) {
		t.Fatalf("Run(uncertain) err = %v, want PartialRunError wrapping ErrOutcomeUnknown", stopErr)
	}
	if len(stopRes.CompletedSteps) != 1 || stopRes.CompletedSteps[0].Task != maintenance.TaskPackRefs {
		t.Fatalf("CompletedSteps = %+v", stopRes.CompletedSteps)
	}
	if len(stopRes.UncertainSteps) != 1 || stopRes.UncertainSteps[0].Task != maintenance.TaskUpdateServerInfo {
		t.Fatalf("UncertainSteps = %+v", stopRes.UncertainSteps)
	}
	if !slices.Equal(stopRes.UnattemptedTasks, []maintenance.TaskName{maintenance.TaskCommitGraph}) {
		t.Fatalf("UnattemptedTasks = %+v", stopRes.UnattemptedTasks)
	}

	// 5. `WithPostMaintenance` preserves primary operation result even if maintenance fails
	// (`REQ-maintenance-post-command`, `REQ-maintenance-no-implicit`).
	primaryVal, postNone, postErr := maintenance.WithPostMaintenance(ctx, "commit-ok", nil, tgt, maintenance.PostCommandOptions{
		Mode: maintenance.PostCommandNone,
	})
	if postErr != nil || primaryVal != "commit-ok" || postNone.Plan != nil {
		t.Fatalf("PostCommandNone = (%q, %+v, %v)", primaryVal, postNone, postErr)
	}

	badRun := maintenance.DefaultRunOptions(evalNow)
	badRun.Selection = maintenance.TaskSelectionOptions{Tasks: []maintenance.TaskName{"bad-task"}}
	preserved, _, mFailErr := maintenance.WithPostMaintenance(ctx, 42, nil, tgt, maintenance.PostCommandOptions{
		Mode: maintenance.PostCommandRunAuto,
		Run:  badRun,
	})
	if preserved != 42 || !errors.Is(mFailErr, maintenance.ErrInvalidOptions) {
		t.Fatalf("WithPostMaintenance did not preserve primary result on maintenance failure: got (%d, %v)", preserved, mFailErr)
	}

	// 6. Verify single-source-of-truth `Thresholds` and `PackRefs.Prune = false` on `RunOptions`:
	// mutating `Thresholds.CommitGraphEnabled`, `Thresholds.MultiPackIndexEnabled`, `Thresholds.History`
	// (`ExpiryInstant`), and `PackRefs.Prune = false` after `DefaultRunOptions` takes effect directly!
	mustSetDirectRefWithLog(t, repo.References(), "refs/heads/keep-loose", object.ID{}, c.ID(), evalNow.Add(-2*24*time.Hour), "two days ago")
	ssotOpts := maintenance.DefaultRunOptions(evalNow)
	ssotOpts.Selection = maintenance.TaskSelectionOptions{
		Tasks: []maintenance.TaskName{
			maintenance.TaskPackRefs,
			maintenance.TaskReflogExpire,
			maintenance.TaskIncrementalRepack,
			maintenance.TaskCommitGraph,
		},
	}
	ssotOpts.PackRefs.Prune = false
	ssotOpts.Thresholds.CommitGraphEnabled = false
	ssotOpts.Thresholds.MultiPackIndexEnabled = false
	ssotOpts.Thresholds.History = maintenance.HistoryPolicy{
		DefaultExpire:            gitdate.DaysAgoCutoff(evalNow, 1), // ExpiryInstant (`Kind == 1`)!
		DefaultExpireUnreachable: gitdate.DaysAgoCutoff(evalNow, 1),
	}
	ssotRes, err := maintenance.Run(ctx, tgt, ssotOpts)
	if err != nil {
		t.Fatalf("Run(single-source-of-truth): %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(layout.CommonDir, "refs", "heads", "keep-loose")); statErr != nil {
		t.Fatalf("PackRefs.Prune=false was clobbered; loose ref deleted: %v", statErr)
	}
	cgSkip, _ := ssotRes.RecordFor(maintenance.TaskCommitGraph)
	incSkip, _ := ssotRes.RecordFor(maintenance.TaskIncrementalRepack)
	if !cgSkip.Skipped || !incSkip.Skipped {
		t.Fatalf("expected CommitGraph and IncrementalRepack to honor Thresholds=false: cg=%+v inc=%+v", cgSkip, incSkip)
	}
	lr, _ := reference.UnwrapAs[reflog.Reader](repo.RawReferences())
	remKeepLog, err := lr.History(ctx, reference.MustNewName("refs/heads/keep-loose"))
	if err != nil || len(remKeepLog) != 0 {
		t.Fatalf("Thresholds.History with ExpiryInstant (1 day) did not expire 2-day-old entry: (%+v, %v)", remKeepLog, err)
	}

	// 8. `PackRefs.All=false` with empty `IncludePatterns` packs ONLY `refs/tags/*` (leaving `refs/heads/*` loose!),
	// `History.All=false` with empty `References` fails upfront with `ErrInvalidOptions`,
	// and invalid background task options (`RefreshIndex` zero `Stat` or `GC` negative `AggressiveWindow`)
	// fail upfront BEFORE foreground `TaskPackRefs` mutates `packed-refs`!
	repoTag, layoutTag := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, false)
	tgtTag := mustForRepo(t, repoTag)
	bTag := mustPersistBlob(t, repoTag.RawObjects(), []byte("tag-blob\n"))
	trTag := mustPersistTree(t, repoTag.RawObjects(), treeEntrySpec{Name: "t.txt", Mode: object.ModeRegular, Target: bTag})
	cTag := mustPersistCommit(t, repoTag.RawObjects(), trTag, nil, "tag commit\n", evalNow)
	mustSetDirectRef(t, repoTag.References(), "refs/heads/stay-loose", cTag.ID())
	mustSetDirectRef(t, repoTag.References(), "refs/tags/v1.0", cTag.ID())

	badRefreshRun := maintenance.DefaultRunOptions(evalNow)
	badRefreshRun.Selection = maintenance.TaskSelectionOptions{
		Tasks: []maintenance.TaskName{maintenance.TaskPackRefs, maintenance.TaskRefreshIndex},
	}
	badRefreshRun.Refresh = worktree.RefreshOptions{} // CheckStat == 0 (invalid)
	if _, err := maintenance.Run(ctx, tgtTag, badRefreshRun); err == nil {
		t.Fatal("expected Run([pack-refs, refresh-index] with zero Stat) to fail upfront")
	}
	if _, statErr := os.Stat(filepath.Join(layoutTag.CommonDir, "packed-refs")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected upfront option validation before foreground TaskPackRefs wrote packed-refs: %v", statErr)
	}

	badHistRun := maintenance.DefaultRunOptions(evalNow)
	badHistRun.Selection = maintenance.TaskSelectionOptions{Tasks: []maintenance.TaskName{maintenance.TaskReflogExpire}}
	badHistRun.History = maintenance.HistoryConfig{All: false}
	if _, err := maintenance.Run(ctx, tgtTag, badHistRun); !errors.Is(err, maintenance.ErrInvalidOptions) {
		t.Fatalf("Run(History{All: false, References: nil}) = %v, want ErrInvalidOptions", err)
	}

	tagsOnlyRun := maintenance.DefaultRunOptions(evalNow)
	tagsOnlyRun.Selection = maintenance.TaskSelectionOptions{Tasks: []maintenance.TaskName{maintenance.TaskPackRefs}}
	tagsOnlyRun.PackRefs.All = false
	if _, err := maintenance.Run(ctx, tgtTag, tagsOnlyRun); err != nil {
		t.Fatalf("Run(PackRefs{All: false}): %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(layoutTag.CommonDir, "refs", "heads", "stay-loose")); statErr != nil {
		t.Fatalf("PackRefs{All: false} packed refs/heads/stay-loose instead of tags-only: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(layoutTag.CommonDir, "refs", "tags", "v1.0")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected refs/tags/v1.0 packed and pruned, stat err=%v", statErr)
	}

	// 9. Run forwards PackRefs.{IncludeMatchers, ExcludeMatchers, GlobCompiler, LooseLockTimeout, PackedLockTimeout}
	// and History.{GlobCompiler, LockTimeout}, and rejects negative timeouts upfront:
	for _, mutate := range []func(*maintenance.RunOptions){
		func(o *maintenance.RunOptions) {
			o.Selection.Tasks = []maintenance.TaskName{maintenance.TaskPackRefs}
			o.PackRefs.LooseLockTimeout = -1
		},
		func(o *maintenance.RunOptions) {
			o.Selection.Tasks = []maintenance.TaskName{maintenance.TaskPackRefs}
			o.PackRefs.PackedLockTimeout = -1
		},
		func(o *maintenance.RunOptions) {
			o.Selection.Tasks = []maintenance.TaskName{maintenance.TaskReflogExpire}
			o.History.LockTimeout = -1
		},
		func(o *maintenance.RunOptions) {
			o.Selection.Tasks = []maintenance.TaskName{maintenance.TaskPackRefs}
			o.PackRefs.All = false
			o.PackRefs.Prune = true
			o.PackRefs.IncludeMatchers = []pattern.Matcher{pattern.Func(nil)}
		},
		func(o *maintenance.RunOptions) {
			o.Selection.Tasks = []maintenance.TaskName{maintenance.TaskPackRefs}
			o.PackRefs.All = false
			o.PackRefs.Prune = true
			o.PackRefs.ExcludeMatchers = []pattern.Matcher{pattern.Func(nil)}
		},
		func(o *maintenance.RunOptions) {
			o.Selection.Tasks = []maintenance.TaskName{maintenance.TaskPackRefs}
			o.PackRefs.All = false
			o.PackRefs.Prune = true
			o.PackRefs.GlobCompiler = pattern.GlobCompilerFunc(nil)
		},
		func(o *maintenance.RunOptions) {
			o.Selection.Tasks = []maintenance.TaskName{maintenance.TaskPackRefs}
			o.PackRefs.All = false
			o.PackRefs.Prune = true
			o.PackRefs.GlobCompiler = pattern.GlobCompilerFunc(func(string, pattern.GlobOptions) (pattern.Matcher, error) {
				return nil, nil
			})
		},
	} {
		badTimeoutRun := maintenance.DefaultRunOptions(evalNow)
		mutate(&badTimeoutRun)
		canceledRunCtx, cancelRun := context.WithCancel(ctx)
		cancelRun()
		if _, err := maintenance.Run(canceledRunCtx, tgtTag, badTimeoutRun); !errors.Is(err, maintenance.ErrInvalidOptions) {
			t.Fatalf("Run(invalid option on canceledCtx) = %v, want ErrInvalidOptions before ctx.Err()", err)
		}
		if _, err := maintenance.Run(ctx, tgtTag, badTimeoutRun); !errors.Is(err, maintenance.ErrInvalidOptions) {
			t.Fatalf("Run(invalid option) = %v, want ErrInvalidOptions", err)
		}
	}

	mustSetDirectRefWithLog(t, repoTag.RawReferences(), "refs/heads/stay-loose", cTag.ID(), cTag.ID(), evalNow.Add(-5*24*time.Hour), "5d old")
	matcherRun := maintenance.DefaultRunOptions(evalNow)
	matcherRun.Selection = maintenance.TaskSelectionOptions{
		Tasks: []maintenance.TaskName{maintenance.TaskPackRefs, maintenance.TaskReflogExpire},
	}
	matcherRun.PackRefs.All = false
	matcherRun.PackRefs.IncludeMatchers = []pattern.Matcher{
		pattern.Func(func(s string) bool { return s == "refs/heads/stay-loose" }),
	}
	matcherRun.PackRefs.LooseLockTimeout = 200 * time.Millisecond
	matcherRun.PackRefs.PackedLockTimeout = 200 * time.Millisecond
	matcherRun.Thresholds.History = maintenance.HistoryPolicy{
		DefaultExpire:            gitdate.ExpiryCutoff{Kind: gitdate.ExpiryNever},
		DefaultExpireUnreachable: gitdate.ExpiryCutoff{Kind: gitdate.ExpiryNever},
		Rules: []maintenance.HistoryPolicyRule{{
			Pattern:           "MATCH_STAY_LOOSE",
			Expire:            gitdate.DaysAgoCutoff(evalNow, 1),
			ExpireUnreachable: gitdate.DaysAgoCutoff(evalNow, 1),
		}},
	}
	matcherRun.History.GlobCompiler = pattern.GlobCompilerFunc(func(pat string, _ pattern.GlobOptions) (pattern.Matcher, error) {
		return pattern.Func(func(s string) bool { return pat == "MATCH_STAY_LOOSE" && s == "refs/heads/stay-loose" }), nil
	})
	matcherRun.History.LockTimeout = 200 * time.Millisecond
	if _, err := maintenance.Run(ctx, tgtTag, matcherRun); err != nil {
		t.Fatalf("Run(IncludeMatchers + History.GlobCompiler): %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(layoutTag.CommonDir, "refs", "heads", "stay-loose")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected refs/heads/stay-loose packed via IncludeMatchers, stat err=%v", statErr)
	}
	lrTag, _ := reference.UnwrapAs[reflog.Reader](repoTag.RawReferences())
	remStayLog, err := lrTag.History(ctx, reference.MustNewName("refs/heads/stay-loose"))
	if err != nil || len(remStayLog) != 0 {
		t.Fatalf("expected stay-loose reflog expired via History.GlobCompiler, got (%+v, %v)", remStayLog, err)
	}

	// Verify Run forwards RunOptions.IncrementalRepack.MaxBudgetBytes and rejects invalid Thresholds.RerereCutoffs ahead of ctx.Err().
	budgetStub := &recordingBudgetObjectStore{
		inv: []maintenance.PackInventoryEntry{
			{Local: true, Candidate: repack.PackCandidate{Stem: "pack-big", PackBytes: 5_000_000_000}},
			{Local: true, Candidate: repack.PackCandidate{Stem: "pack-mid", PackBytes: 3_000_000_000}},
		},
	}
	budgetTgt := mustForStores(t, budgetStub, nil, object.SHA1)
	incRun := maintenance.DefaultRunOptions(evalNow)
	incRun.Selection = maintenance.TaskSelectionOptions{Tasks: []maintenance.TaskName{maintenance.TaskIncrementalRepack}}
	incRun.IncrementalRepack.MaxBudgetBytes = 2048
	if _, err := maintenance.Run(ctx, budgetTgt, incRun); err != nil {
		t.Fatalf("Run(IncrementalRepack with MaxBudgetBytes): %v", err)
	}
	if budgetStub.lastBudget != 2048 {
		t.Fatalf("Run forwarded IncrementalRepack budget = %d, want 2048", budgetStub.lastBudget)
	}

	canceledRR, cancelRR := context.WithCancel(ctx)
	cancelRR()
	badRRRun := maintenance.DefaultRunOptions(evalNow)
	badRRRun.Selection = maintenance.TaskSelectionOptions{Tasks: []maintenance.TaskName{maintenance.TaskRerereGC}}
	badRRRun.Thresholds.RerereCutoffs = rerere.Cutoffs{Unresolved: gitdate.ExpiryCutoff{Kind: gitdate.ExpiryKind(99)}}
	if _, err := maintenance.Run(canceledRR, budgetTgt, badRRRun); !errors.Is(err, maintenance.ErrInvalidOptions) {
		t.Fatalf("Run(invalid RerereCutoffs, canceled) = %v, want ErrInvalidOptions", err)
	}
}

type uncertainPublishTree struct {
	filetree.Tree
}

func (u *uncertainPublishTree) PublishFile(_ context.Context, p string, _ []byte, _ filetree.WriteOptions) error {
	return &filetree.OutcomeUnknownError{
		Path:            p,
		RenameCompleted: true,
		Err:             errors.New("simulated fsync failure after rename"),
	}
}
