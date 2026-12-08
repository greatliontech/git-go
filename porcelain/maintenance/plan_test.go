package maintenance_test

import (
	"context"
	"errors"
	"github.com/greatliontech/stipulator/stipulate"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/repack"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/porcelain/maintenance"
	"github.com/greatliontech/git-go/porcelain/rerere"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/syntax/gitdate"
	"github.com/greatliontech/git-go/worktree"
	"pgregory.net/rapid"
)

func TestPlanGCThresholdExactBoundariesAndCapabilities(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-maintenance-storage-capabilities",
		"REQ-maintenance-plan-readonly",
		"REQ-maintenance-plan-success",
		"REQ-maintenance-gc-threshold",
		"REQ-maintenance-loose-sample",
		"REQ-maintenance-gc-loose-only",
		"REQ-maintenance-keep-choice",
	)
	ctx := context.Background()

	// Non-pack store reports capability unavailable (`REQ-maintenance-storage-capabilities`),
	// including `TaskWorktreePrune` on bare store targets regardless of `WorktreePruneAuto` (`0`, `-1`, `1`).
	memObjs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	memRefs, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	memTarget := mustForStores(t, memObjs, memRefs, object.SHA1)
	if _, err := maintenance.PlanGCThreshold(ctx, memTarget, 6700, 50); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("PlanGCThreshold(mem) err = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := maintenance.Plan(ctx, memTarget, maintenance.PlanOptions{
		Selection: maintenance.TaskSelectionOptions{
			Tasks: []maintenance.TaskName{maintenance.TaskGC},
			Auto:  false,
		},
		Thresholds: maintenance.DefaultThresholds(time.Unix(1_700_000_000, 0).UTC()),
	}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Plan(TaskGC, Auto=false) on non-pack store err = %v, want ErrCapabilityUnavailable", err)
	}
	for _, wtLimit := range []int{0, -1, 1} {
		th := maintenance.DefaultThresholds(time.Unix(1_700_000_000, 0).UTC())
		th.WorktreePruneAuto = wtLimit
		if _, err := maintenance.Plan(ctx, memTarget, maintenance.PlanOptions{
			Selection: maintenance.TaskSelectionOptions{
				Tasks: []maintenance.TaskName{maintenance.TaskWorktreePrune},
				Auto:  true,
			},
			Thresholds: th,
		}); !errors.Is(err, object.ErrCapabilityUnavailable) {
			t.Fatalf("Plan(TaskWorktreePrune, limit=%d) on ForStores = %v, want ErrCapabilityUnavailable", wtLimit, err)
		}
	}

	repo, layout := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, false)
	tgt := mustForRepo(t, repo)

	// Nonpositive gc.auto disables both heuristics (`REQ-maintenance-gc-threshold`).
	decZero, err := maintenance.PlanGCThreshold(ctx, tgt, 0, 1)
	if err != nil || decZero.Due || decZero.Compare != maintenance.CompareDisabled {
		t.Fatalf("PlanGCThreshold(gcAuto=0) = (%+v, %v)", decZero, err)
	}

	// Exact `gc.auto = 27` boundary: 27 loose objects -> NOT due (`CountExact`); 28 -> DUE (`LooseOnlyDue == true`, `CountLowerBound`)!
	populateLooseBlobs(t, repo.RawObjects(), 27)
	dec27, err := maintenance.PlanGCThreshold(ctx, tgt, 27, 50)
	if err != nil {
		t.Fatalf("PlanGCThreshold(27): %v", err)
	}
	if dec27.Due || dec27.Measured != 27 || dec27.Threshold != 27 || dec27.Precision != maintenance.CountExact {
		t.Fatalf("dec27 = %+v, want Due=false Measured=27 Threshold=27 Precision=exact", dec27)
	}

	populateLooseBlobs(t, repo.RawObjects(), 1) // total 28 loose objects
	dec28, err := maintenance.PlanGCThreshold(ctx, tgt, 27, 50)
	if err != nil {
		t.Fatalf("PlanGCThreshold(28): %v", err)
	}
	if !dec28.Due || !dec28.LooseOnlyDue || dec28.Measured != 28 || dec28.Precision != maintenance.CountLowerBound {
		t.Fatalf("dec28 = %+v, want Due=true LooseOnlyDue=true Measured=28 Precision=lower-bound", dec28)
	}

	// Pack limit exceeded sets `LooseOnlyDue == false`, while `.keep` packs are excluded.
	repRec, err := maintenance.Repack(ctx, tgt, maintenance.RepackOptions{
		RepackConfig: maintenance.RepackConfig{
			Mode:                 maintenance.RewriteModeAllIntoOne,
			KeepUnreachable:      true,
			PackLooseUnreachable: true,
			RetireRedundant:      true,
		},
		Writer: maintenance.DefaultPackWriterSettings(),
	})
	if err != nil || len(repRec.WrittenPacks) != 1 {
		t.Fatalf("Repack: rec=%+v err=%v", repRec, err)
	}
	bPack2 := mustPersistBlob(t, repo.RawObjects(), []byte("pack-2-blob"))
	mustSetDirectRef(t, repo.References(), "refs/heads/pack2", bPack2.ID())
	repRec2, err := maintenance.Repack(ctx, tgt, maintenance.RepackOptions{
		RepackConfig: maintenance.RepackConfig{
			Mode:            maintenance.RewriteModeLooseIntoOne,
			RetireRedundant: true,
		},
		Writer: maintenance.DefaultPackWriterSettings(),
	})
	if err != nil || len(repRec2.WrittenPacks) != 1 {
		t.Fatalf("Repack2: rec=%+v err=%v", repRec2, err)
	}

	// 2 non-keep packs vs P=1 -> Due (`LooseOnlyDue == false`).
	decPackDue, err := maintenance.PlanGCThreshold(ctx, tgt, 6700, 1)
	if err != nil || !decPackDue.Due || decPackDue.LooseOnlyDue || decPackDue.Precision != maintenance.CountExact {
		t.Fatalf("decPackDue = (%+v, %v)", decPackDue, err)
	}

	// Mark one pack `.keep` -> non-keep count drops to 1 <= P=1 -> NOT due!
	stem0 := filepath.Base(repRec.WrittenPacks[0])
	stem0 = stem0[:len(stem0)-len(".pack")]
	keepFile := filepath.Join(layout.ObjectsDir, "pack", stem0+".keep")
	if err := os.WriteFile(keepFile, []byte("test keep\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(.keep): %v", err)
	}
	decKept, err := maintenance.PlanGCThreshold(ctx, tgt, 6700, 1)
	if err != nil || decKept.Due {
		t.Fatalf("decKept = (%+v, %v), want Due=false with .keep pack excluded", decKept, err)
	}
}

func TestPlanNativeTasksHistoryPolicyAndPartialFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	evalNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// HistoryPolicy rules (`REQ-maintenance-history-policy`).
	pol := maintenance.DefaultHistoryPolicy(evalNow)
	pol.Rules = append([]maintenance.HistoryPolicyRule{{
		Pattern: "refs/heads/tmp/*",
		Expire:  gitdate.DaysAgoCutoff(evalNow, 7),
		// ExpireUnreachable omitted -> ExpiryNever!
		ExpireUnreachable: gitdate.ExpiryCutoff{Kind: gitdate.ExpiryNever},
	}}, pol.Rules...)

	tCut, uCut, err := pol.CutoffsForRef(reference.MustNewName("refs/heads/tmp/feature"))
	if err != nil || tCut.Kind != gitdate.ExpiryInstant || uCut.Kind != gitdate.ExpiryNever {
		t.Fatalf("pattern rule cutoffs = (%+v, %+v, %v)", tCut, uCut, err)
	}
	sTotal, sUnreach, err := pol.CutoffsForRef(reference.MustNewName("refs/stash"))
	if err != nil || sTotal.Kind != gitdate.ExpiryNever || sUnreach.Kind != gitdate.ExpiryNever {
		t.Fatalf("refs/stash cutoffs = (%+v, %+v, %v), want never", sTotal, sUnreach, err)
	}
	globBoom := errors.New("invalid history glob")
	badPol := pol
	badPol.GlobCompiler = pattern.GlobCompilerFunc(func(string, pattern.GlobOptions) (pattern.Matcher, error) {
		return nil, globBoom
	})
	if _, _, err := badPol.CutoffsForRef(reference.MustNewName("refs/heads/main")); !errors.Is(err, maintenance.ErrInvalidOptions) || !errors.Is(err, globBoom) {
		t.Fatalf("CutoffsForRef(failing GlobCompiler) = %v, want ErrInvalidOptions wrapping globBoom", err)
	}

	// Full repository inquiry across native tasks + extra condition (`REQ-maintenance-plan-readonly`,
	// `REQ-maintenance-plan-success`, `REQ-maintenance-incremental-measure`, `REQ-maintenance-graph-measure`,
	// `REQ-maintenance-extra-due`).
	repo, layout := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, false)
	rrStore, err := rerere.NewMemStore(object.SHA1)
	if err != nil {
		t.Fatalf("NewMemStore: %v", err)
	}
	tgt := mustForRepo(t, repo).WithRerere(rrStore)

	blob := mustPersistBlob(t, repo.RawObjects(), []byte("hello plan"))
	tree := mustPersistTree(t, repo.RawObjects(), treeEntrySpec{Name: "a.txt", Mode: object.ModeRegular, Target: blob})
	oldTime := evalNow.Add(-45 * 24 * time.Hour)
	commit := mustPersistCommit(t, repo.RawObjects(), tree, nil, "init\n", oldTime)
	mustSetDirectRefWithLog(t, repo.References(), "refs/heads/main", object.ID{}, commit.ID(), oldTime, "commit (initial): init")
	mustSetDirectRefWithLog(t, repo.RawReferences(), "HEAD", object.ID{}, commit.ID(), oldTime, "commit (initial): init")

	// Add extra loose blobs so `loose-objects` stops early (`CountLowerBound`).
	for i := range 5 {
		mustPersistBlob(t, repo.RawObjects(), []byte{byte(i), 0xaa, 0xbb})
	}

	// Failing GlobCompiler on HistoryPolicy rules must fail preflight in Plan,
	// Run, and ExpireHistory without deleting protected reflog entries.
	badPlanOpts := maintenance.DefaultPlanOptions(evalNow)
	badPlanOpts.Selection = maintenance.TaskSelectionOptions{Tasks: []maintenance.TaskName{maintenance.TaskReflogExpire}, Auto: true}
	badPlanOpts.Thresholds.History = badPol
	if _, pErr := maintenance.Plan(ctx, tgt, badPlanOpts); !errors.Is(pErr, maintenance.ErrInvalidOptions) || !errors.Is(pErr, globBoom) {
		t.Fatalf("Plan(failing HistoryPolicy GlobCompiler) = %v, want ErrInvalidOptions wrapping globBoom", pErr)
	}
	typedNilPol := pol
	typedNilPol.GlobCompiler = pattern.GlobCompilerFunc(nil)
	typedNilPlanOpts := maintenance.DefaultPlanOptions(evalNow)
	typedNilPlanOpts.Selection = maintenance.TaskSelectionOptions{Tasks: []maintenance.TaskName{maintenance.TaskReflogExpire}, Auto: true}
	typedNilPlanOpts.Thresholds.History = typedNilPol
	if _, pErr := maintenance.Plan(ctx, tgt, typedNilPlanOpts); !errors.Is(pErr, maintenance.ErrInvalidOptions) {
		t.Fatalf("Plan(typed-nil HistoryPolicy GlobCompilerFunc) = %v, want ErrInvalidOptions", pErr)
	}
	typedNilFallbackPlan := maintenance.DefaultPlanOptions(evalNow)
	typedNilFallbackPlan.Selection = maintenance.TaskSelectionOptions{Tasks: []maintenance.TaskName{maintenance.TaskReflogExpire}, Auto: true}
	typedNilFallbackPlan.GlobCompiler = pattern.GlobCompilerFunc(nil)
	if _, pErr := maintenance.Plan(ctx, tgt, typedNilFallbackPlan); !errors.Is(pErr, maintenance.ErrInvalidOptions) {
		t.Fatalf("Plan(typed-nil PlanOptions.GlobCompiler) = %v, want ErrInvalidOptions", pErr)
	}
	badExpOpts := maintenance.DefaultHistoryExpiryOptions(evalNow)
	badExpOpts.All = true
	badExpOpts.Policy = badPol
	if _, eErr := maintenance.ExpireHistory(ctx, tgt, badExpOpts); !errors.Is(eErr, maintenance.ErrInvalidOptions) || !errors.Is(eErr, globBoom) {
		t.Fatalf("ExpireHistory(failing HistoryPolicy GlobCompiler) = %v, want ErrInvalidOptions wrapping globBoom", eErr)
	}
	badRunOpts := maintenance.DefaultRunOptions(evalNow)
	badRunOpts.Selection = maintenance.TaskSelectionOptions{Tasks: []maintenance.TaskName{maintenance.TaskReflogExpire}}
	badRunOpts.Thresholds.History = badPol
	if _, rErr := maintenance.Run(ctx, tgt, badRunOpts); !errors.Is(rErr, maintenance.ErrInvalidOptions) || !errors.Is(rErr, globBoom) {
		t.Fatalf("Run(failing HistoryPolicy GlobCompiler) = %v, want ErrInvalidOptions wrapping globBoom", rErr)
	}
	badGCRunOpts := maintenance.DefaultRunOptions(evalNow)
	badGCRunOpts.Selection = maintenance.TaskSelectionOptions{Tasks: []maintenance.TaskName{maintenance.TaskGC}}
	badGCRunOpts.GC.PruneReflogs = true
	badGCRunOpts.Thresholds.History = badPol
	if _, gcErr := maintenance.Run(ctx, tgt, badGCRunOpts); !errors.Is(gcErr, maintenance.ErrInvalidOptions) || !errors.Is(gcErr, globBoom) {
		t.Fatalf("Run(TaskGC with failing Thresholds.History GlobCompiler) = %v, want ErrInvalidOptions wrapping globBoom", gcErr)
	}
	// History.GlobCompiler is reflog-expire-exclusive and must not affect TaskGC preflight or execution.
	gcIgnoreHistGlob := maintenance.DefaultRunOptions(evalNow)
	gcIgnoreHistGlob.Selection = maintenance.TaskSelectionOptions{Tasks: []maintenance.TaskName{maintenance.TaskGC}}
	gcIgnoreHistGlob.GC.PruneReflogs = true
	gcIgnoreHistGlob.Thresholds.History = pol
	gcIgnoreHistGlob.History.GlobCompiler = badPol.GlobCompiler
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, gcErr := maintenance.Run(cancelCtx, tgt, gcIgnoreHistGlob); !errors.Is(gcErr, context.Canceled) {
		t.Fatalf("Run(TaskGC with reflog-expire-only History.GlobCompiler on canceled ctx) = %v, want context.Canceled", gcErr)
	}
	lr, _ := reference.UnwrapAs[reflog.Reader](repo.RawReferences())
	if ents, hErr := lr.History(ctx, reference.MustNewName("refs/heads/main")); hErr != nil || len(ents) != 1 {
		t.Fatalf("protected reflog entries must remain intact after failing GlobCompiler: (%d, %v)", len(ents), hErr)
	}

	th := maintenance.DefaultThresholds(evalNow)
	th.LooseObjectsAuto = 3
	th.IncrementalRepackAuto = -1
	th.MultiPackIndexEnabled = false // `core.multiPackIndex=false` makes incremental-repack NOT due even at -1!
	th.CommitGraphAuto = 1
	th.CommitGraphEnabled = false // `core.commitGraph=false` is reported separately while count is still measured!
	th.ReflogExpireAuto = 1
	th.RerereGCAuto = 0 // disabled
	th.ExtraConditions = map[maintenance.TaskName]maintenance.ExtraCondition{
		maintenance.TaskUpdateServerInfo: {
			Name:  "explicit-server-info-trigger",
			Check: func(context.Context, maintenance.Target) (bool, error) { return true, nil },
		},
	}

	planRes, err := maintenance.Plan(ctx, tgt, maintenance.PlanOptions{
		Selection: maintenance.TaskSelectionOptions{
			Tasks: []maintenance.TaskName{
				maintenance.TaskLooseObjects,
				maintenance.TaskIncrementalRepack,
				maintenance.TaskCommitGraph,
				maintenance.TaskReflogExpire,
				maintenance.TaskWorktreePrune,
				maintenance.TaskPackRefs,
				maintenance.TaskRerereGC,
				maintenance.TaskPrefetch,
				maintenance.TaskUpdateServerInfo,
			},
			Auto: true,
		},
		Thresholds:     th,
		EvaluationTime: evalNow,
	})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	loDec, ok := planRes.DecisionFor(maintenance.TaskLooseObjects)
	if !ok || !loDec.Due || loDec.Precision != maintenance.CountLowerBound {
		t.Fatalf("LooseObjects decision = %+v", loDec)
	}
	incDec, ok := planRes.DecisionFor(maintenance.TaskIncrementalRepack)
	if !ok || incDec.Due || len(incDec.UncoveredSources) == 0 {
		t.Fatalf("IncrementalRepack decision = %+v (want Due=false when MultiPackIndexEnabled=false)", incDec)
	}
	cgDec, ok := planRes.DecisionFor(maintenance.TaskCommitGraph)
	if !ok || !cgDec.Due || cgDec.CommitGraphEnabled {
		t.Fatalf("CommitGraph decision = %+v (want Due=true, CommitGraphEnabled=false)", cgDec)
	}
	rlDec, ok := planRes.DecisionFor(maintenance.TaskReflogExpire)
	if !ok || !rlDec.Due || !rlDec.HeadOnlyEstimate {
		t.Fatalf("ReflogExpire decision = %+v", rlDec)
	}
	rrDec, ok := planRes.DecisionFor(maintenance.TaskRerereGC)
	if !ok || rrDec.Due || rrDec.Compare != maintenance.CompareDisabled {
		t.Fatalf("RerereGC decision = %+v", rrDec)
	}
	pfDec, ok := planRes.DecisionFor(maintenance.TaskPrefetch)
	if !ok || pfDec.Due {
		t.Fatalf("Prefetch decision = %+v (native prefetch has no auto condition)", pfDec)
	}
	siDec, ok := planRes.DecisionFor(maintenance.TaskUpdateServerInfo)
	if !ok || !siDec.Due || siDec.Reason != "explicit-server-info-trigger" {
		t.Fatalf("ServerInfo decision = %+v", siDec)
	}

	// Verify read-only guarantee: no `gc.pid` or `maintenance.lock` created (`REQ-maintenance-plan-readonly`).
	if _, statErr := os.Stat(filepath.Join(layout.CommonDir, "gc.pid")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("Plan created gc.pid: %v", statErr)
	}

	// Partial failure retains earlier decisions and unattempted tasks (`REQ-maintenance-plan-failure`).
	tgtNoRerere := mustForRepo(t, repo)
	partialPlan, pErr := maintenance.Plan(ctx, tgtNoRerere, maintenance.PlanOptions{
		Selection: maintenance.TaskSelectionOptions{
			Tasks: []maintenance.TaskName{
				maintenance.TaskLooseObjects,
				maintenance.TaskRerereGC,
				maintenance.TaskCommitGraph,
			},
			Auto: true,
		},
		Thresholds:     th,
		EvaluationTime: evalNow,
	})
	var planErr *maintenance.PlanError
	if !errors.As(pErr, &planErr) || !errors.Is(pErr, object.ErrCapabilityUnavailable) {
		t.Fatalf("Plan without rerere err = %v, want *PlanError wrapping ErrCapabilityUnavailable", pErr)
	}
	if len(partialPlan.Decisions) != 1 || len(partialPlan.Unattempted) != 1 || partialPlan.Unattempted[0] != maintenance.TaskCommitGraph {
		t.Fatalf("partialPlan = %+v", partialPlan)
	}
}

func TestPerTaskThresholdSemanticsProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-maintenance-task-thresholds",
		"REQ-maintenance-loose-measure",
		"REQ-maintenance-live-plan",
	)
	ctx := context.Background()

	repo, _ := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, false)
	for i := range 6 {
		mustPersistBlob(t, repo.RawObjects(), []byte{0x10, byte(i)})
	}
	tgt := mustForRepo(t, repo)

	rapid.Check(t, func(rt *rapid.T) {
		limit := rapid.IntRange(-5, 12).Draw(rt, "limit")
		th := maintenance.DefaultThresholds(time.Unix(1_700_000_000, 0).UTC())
		th.LooseObjectsAuto = limit
		res, err := maintenance.Plan(ctx, tgt, maintenance.PlanOptions{
			Selection: maintenance.TaskSelectionOptions{
				Tasks: []maintenance.TaskName{maintenance.TaskLooseObjects},
				Auto:  true,
			},
			Thresholds: th,
		})
		if err != nil {
			rt.Fatalf("Plan: %v", err)
		}
		dec, _ := res.DecisionFor(maintenance.TaskLooseObjects)
		var wantDue bool
		switch {
		case limit == 0:
			wantDue = false
		case limit < 0:
			wantDue = true
		default:
			wantDue = 6 >= limit
		}
		if dec.Due != wantDue {
			rt.Fatalf("limit=%d (6 loose objects): got Due=%v, want %v", limit, dec.Due, wantDue)
		}
	})
}

type purePlanObjectReader struct {
	objs       map[object.ID]object.Object
	looseCount int
	packs      maintenance.PackMeasurement
	uncovered  []maintenance.UncoveredSourceMeasurement
	inventory  []maintenance.PackInventoryEntry
}

func (r *purePlanObjectReader) Object(_ context.Context, id object.ID) (object.Object, error) {
	obj, ok := r.objs[id]
	if !ok {
		return nil, object.ErrNotFound
	}
	return obj, nil
}

func (r *purePlanObjectReader) CountLooseUpTo(_ context.Context, limit int) (int, bool, error) {
	if limit > 0 && r.looseCount >= limit {
		return limit, true, nil
	}
	return r.looseCount, false, nil
}

func (r *purePlanObjectReader) MeasurePacks(context.Context) (maintenance.PackMeasurement, error) {
	return r.packs, nil
}

func (r *purePlanObjectReader) MeasureUncoveredSources(context.Context) ([]maintenance.UncoveredSourceMeasurement, error) {
	return r.uncovered, nil
}

func (r *purePlanObjectReader) InspectPackInventory(context.Context, bool) ([]maintenance.PackInventoryEntry, error) {
	return r.inventory, nil
}

type purePlanRefReader struct {
	refs         map[reference.Name]reference.Value
	headHistory  []reflog.Entry
	packRefsMeas maintenance.FilesPackMeasurement
	sawChecker   bool
}

func (r *purePlanRefReader) Lookup(_ context.Context, name reference.Name) (reference.Value, error) {
	v, ok := r.refs[name]
	if !ok {
		return reference.Value{}, reference.ErrNotExist
	}
	return v, nil
}

func (r *purePlanRefReader) Each(_ context.Context, prefix string, fn func(reference.Ref) error) error {
	for name, val := range r.refs {
		if len(prefix) > 0 && (len(name.String()) < len(prefix) || name.String()[:len(prefix)] != prefix) {
			continue
		}
		if err := fn(reference.Ref{Name: name.String(), Value: val}); err != nil {
			return err
		}
	}
	return nil
}

func (r *purePlanRefReader) History(_ context.Context, name reference.Name) ([]reflog.Entry, error) {
	if name.String() == "HEAD" {
		return r.headHistory, nil
	}
	return nil, reference.ErrNotExist
}

func (r *purePlanRefReader) MeasurePackRefs(_ context.Context, opts maintenance.FilesMeasurePackOptions) (maintenance.FilesPackMeasurement, error) {
	r.sawChecker = opts.Objects != nil
	return r.packRefsMeas, nil
}

func (r *purePlanRefReader) PackRefs(context.Context, maintenance.FilesPackOptions) (maintenance.FilesPackResult, error) {
	return maintenance.FilesPackResult{}, nil
}

type pureWorktreePruneInquirer struct {
	inq maintenance.WorktreePruneInquiry
}

func (p pureWorktreePruneInquirer) InquirePrune(context.Context, time.Time) (maintenance.WorktreePruneInquiry, error) {
	return p.inq, nil
}

func TestPlanReadOnlyOverNarrowReadersAndForStoresWorktrees(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	evalNow := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	// Build pure domain objects in memory using only Tier 1 constructors (zero gitdir or stores/*!).
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("pure-plan\n"))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	ent, err := object.NewEntry("p.txt", object.ModeRegular, blob)
	if err != nil {
		t.Fatalf("NewEntry: %v", err)
	}
	tree, err := object.NewTree(ctx, object.SHA1, []object.Entry{ent})
	if err != nil {
		t.Fatalf("NewTree: %v", err)
	}
	oldWhen := evalNow.Add(-60 * 24 * time.Hour)
	ident := object.Identity{
		Name:  "Planner",
		Email: "plan@example.com",
		When:  object.RecordedTime{Seconds: oldWhen.Unix(), OffsetMinutes: 0},
	}
	commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("pure commit\n"),
	})
	if err != nil {
		t.Fatalf("NewCommit: %v", err)
	}

	roObjs := &purePlanObjectReader{
		objs: map[object.ID]object.Object{
			blob.ID():   blob,
			tree.ID():   tree,
			commit.ID(): commit,
		},
		looseCount: 7000,
		packs:      maintenance.PackMeasurement{Count: 3, PackNames: []string{"pack-1.pack", "pack-2.pack", "pack-3.pack"}},
		uncovered: []maintenance.UncoveredSourceMeasurement{{
			SourceDir: "objects",
			Local:     true,
			Measurement: maintenance.UncoveredDirMeasurement{
				Count:              4,
				UncoveredPackNames: []string{"pack-1.pack", "pack-2.pack", "pack-3.pack", "pack-4.pack"},
			},
		}},
		inventory: []maintenance.PackInventoryEntry{
			{Local: true, Candidate: repack.PackCandidate{Stem: "pack-big", PackBytes: 1000, ObjectCount: 100}},
			{Local: true, Candidate: repack.PackCandidate{Stem: "pack-mid", PackBytes: 800, ObjectCount: 90}},
		},
	}
	roRefs := &purePlanRefReader{
		refs: map[reference.Name]reference.Value{
			reference.MustNewName("refs/heads/main"): reference.MustDirect(commit.ID()),
		},
		headHistory: []reflog.Entry{{
			OldID:     object.ID{},
			NewID:     commit.ID(),
			Committer: ident,
			Message:   "commit: init",
		}},
		packRefsMeas: maintenance.FilesPackMeasurement{
			PackedBytes:   1024,
			EligibleLoose: 20,
			Threshold:     15,
			AutoDue:       true,
		},
	}
	roPruneInq := pureWorktreePruneInquirer{
		inq: maintenance.WorktreePruneInquiry{
			Eligible: []maintenance.EligibleWorktree{{
				ID:           "gone-wt",
				WorktreePath: "/missing/gone-wt",
			}},
			NativeCandidates: []maintenance.NativePruneCandidate{{
				ID:     "gone-wt",
				Reason: "missing worktree directory",
			}},
		},
	}

	roTarget := mustForStores(t, roObjs, roRefs, object.SHA1).WithWorktreePruneInquirer(roPruneInq)

	gcDec, err := maintenance.PlanGCThreshold(ctx, roTarget, 6700, 50)
	if err != nil {
		t.Fatalf("PlanGCThreshold(narrow read-only): %v", err)
	}
	if !gcDec.Due || !gcDec.LooseOnlyDue || gcDec.Measured != 6701 || gcDec.Precision != maintenance.CountLowerBound || gcDec.PackMeasurement == nil || gcDec.PackMeasurement.Count != 3 {
		t.Fatalf("PlanGCThreshold(narrow read-only) = %+v", gcDec)
	}

	th := maintenance.DefaultThresholds(evalNow)
	th.LooseObjectsAuto = 10
	th.IncrementalRepackAuto = 4
	th.GeometricRepackAuto = 6700
	th.CommitGraphAuto = 1
	th.ReflogExpireAuto = 1
	th.WorktreePruneAuto = 1

	planRes, err := maintenance.Plan(ctx, roTarget, maintenance.PlanOptions{
		Selection: maintenance.TaskSelectionOptions{
			Tasks: []maintenance.TaskName{
				maintenance.TaskGC,
				maintenance.TaskLooseObjects,
				maintenance.TaskIncrementalRepack,
				maintenance.TaskGeometricRepack,
				maintenance.TaskCommitGraph,
				maintenance.TaskReflogExpire,
				maintenance.TaskWorktreePrune,
				maintenance.TaskPackRefs,
			},
			Auto: true,
		},
		Thresholds:     th,
		EvaluationTime: evalNow,
	})
	if err != nil {
		t.Fatalf("Plan(narrow read-only): %v", err)
	}
	for _, wantDueTask := range planRes.Tasks {
		dec, ok := planRes.DecisionFor(wantDueTask)
		if !ok || !dec.Due {
			t.Fatalf("expected task %s to be due over narrow read-only target, got (%+v, %v)", wantDueTask, dec, ok)
		}
	}
	if !roRefs.sawChecker {
		t.Fatalf("expected narrow object.Reader to be adapted to object.Checker for FilesMeasurePackOptions.Objects")
	}

	// Property check over pure LooseCounter + PackMeasurer without gitdir/stores/*.
	rapid.Check(t, func(rt *rapid.T) {
		gcAuto := rapid.IntRange(-2, 10000).Draw(rt, "gcAuto")
		packLimit := rapid.IntRange(-2, 80).Draw(rt, "packLimit")
		looseCnt := rapid.IntRange(0, 10500).Draw(rt, "looseCnt")
		packCnt := rapid.IntRange(0, 100).Draw(rt, "packCnt")

		propObjs := &purePlanObjectReader{
			looseCount: looseCnt,
			packs:      maintenance.PackMeasurement{Count: packCnt},
		}
		propTgt, tErr := maintenance.ForStores(propObjs, nil, object.SHA1)
		if tErr != nil {
			rt.Fatalf("ForStores: %v", tErr)
		}
		dec, pErr := maintenance.PlanGCThreshold(ctx, propTgt, gcAuto, packLimit)
		if pErr != nil {
			rt.Fatalf("PlanGCThreshold: %v", pErr)
		}
		if gcAuto <= 0 {
			if dec.Due {
				rt.Fatalf("gcAuto=%d must not be due, got %+v", gcAuto, dec)
			}
			return
		}
		wantPackDue := packLimit > 0 && packCnt > packLimit
		wantLooseDue := looseCnt > gcAuto
		wantDue := wantPackDue || wantLooseDue
		if dec.Due != wantDue {
			rt.Fatalf("gcAuto=%d packLimit=%d loose=%d packs=%d: got Due=%v, want %v",
				gcAuto, packLimit, looseCnt, packCnt, dec.Due, wantDue)
		}
		if wantDue && dec.LooseOnlyDue != (!wantPackDue && wantLooseDue) {
			rt.Fatalf("LooseOnlyDue = %v, want %v", dec.LooseOnlyDue, !wantPackDue && wantLooseDue)
		}
	})

	// Also verify TaskWorktreePrune in Plan over ForStores using Worktrees: reg (*gitdir.Registry) directly!
	repo, _ := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, false)
	b := mustPersistBlob(t, repo.RawObjects(), []byte("wt-plan\n"))
	tr := mustPersistTree(t, repo.RawObjects(), treeEntrySpec{Name: "w.txt", Mode: object.ModeRegular, Target: b})
	c := mustPersistCommit(t, repo.RawObjects(), tr, nil, "wt\n", evalNow)
	mustSetDirectRef(t, repo.References(), "refs/heads/main", c.ID())

	wtDir := filepath.Join(t.TempDir(), "stale-wt")
	staleWT, _, err := repo.AddWorktree(ctx, worktree.AddWorktreeOptions{Path: wtDir, Commit: c.ID()})
	if err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}
	closeWorktreeWorkspace(staleWT)
	if err := os.RemoveAll(wtDir); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	reg, _ := gitdir.RegistryOf(repo)
	storesRegTgt := mustForStores(t, nil, nil, object.SHA1).WithWorktrees(reg)
	wtTh := maintenance.DefaultThresholds(evalNow)
	wtTh.WorktreePruneCutoff = worktree.PruneCutoffInfinity()
	wtPlan, err := maintenance.Plan(ctx, storesRegTgt, maintenance.PlanOptions{
		Selection: maintenance.TaskSelectionOptions{
			Tasks: []maintenance.TaskName{maintenance.TaskWorktreePrune},
			Auto:  true,
		},
		Thresholds:     wtTh,
		EvaluationTime: evalNow,
	})
	if err != nil {
		t.Fatalf("Plan(ForStores with Worktrees=reg): %v", err)
	}
	wpDec, ok := wtPlan.DecisionFor(maintenance.TaskWorktreePrune)
	if !ok || !wpDec.Due || wpDec.WorktreeNativeCount != 1 {
		t.Fatalf("Plan(ForStores with Worktrees=reg) decision = %+v", wpDec)
	}

	// Verify PlanOptions.GlobCompiler, HistoryPolicyRule.Matcher, and custom repo.ImplicitHead() in measureReflogExpireTask:
	customRefs, storeErr := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("refmem.New: %v", storeErr)
	}
	customObjs, storeErr2 := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("objmem.New: %v", storeErr2)
	}
	_ = customObjs.Persist(ctx, blob, tree, commit)
	sessionHead := reference.MustNewName("refs/worktree/session-head")
	mustSetDirectRefWithLog(t, customRefs, sessionHead.String(), object.ID{}, commit.ID(), evalNow.Add(-10*24*time.Hour), "old session commit")
	repoOpts := repository.DefaultOptions()
	repoOpts.ImplicitHead = sessionHead
	customRepo, err := repository.New(customObjs, customRefs, repoOpts)
	if err != nil {
		t.Fatal(err)
	}

	planTh := maintenance.DefaultThresholds(evalNow)
	planTh.ReflogExpireAuto = 1
	planTh.History = maintenance.HistoryPolicy{
		DefaultExpire:            gitdate.ExpiryCutoff{Kind: gitdate.ExpiryNever},
		DefaultExpireUnreachable: gitdate.ExpiryCutoff{Kind: gitdate.ExpiryNever},
		Rules: []maintenance.HistoryPolicyRule{
			{
				Matcher:           pattern.Func(nil), // typed-nil ignored
				Expire:            gitdate.ExpiryCutoff{Kind: gitdate.ExpiryAll},
				ExpireUnreachable: gitdate.ExpiryCutoff{Kind: gitdate.ExpiryAll},
			},
			{
				Pattern:           "SESSION_RULE",
				Expire:            gitdate.DaysAgoCutoff(evalNow, 2),
				ExpireUnreachable: gitdate.DaysAgoCutoff(evalNow, 2),
			},
		},
	}
	customPlan, err := maintenance.Plan(ctx, mustForRepo(t, customRepo), maintenance.PlanOptions{
		Selection: maintenance.TaskSelectionOptions{
			Tasks: []maintenance.TaskName{maintenance.TaskReflogExpire},
			Auto:  true,
		},
		Thresholds: planTh,
		GlobCompiler: pattern.GlobCompilerFunc(func(pat string, _ pattern.GlobOptions) (pattern.Matcher, error) {
			return pattern.Func(func(s string) bool { return pat == "SESSION_RULE" && s == sessionHead.String() }), nil
		}),
		EvaluationTime: evalNow,
	})
	if err != nil {
		t.Fatalf("Plan(ImplicitHead + GlobCompiler): %v", err)
	}
	reDec, ok := customPlan.DecisionFor(maintenance.TaskReflogExpire)
	if !ok || !reDec.Due || reDec.Measured != 1 {
		t.Fatalf("Plan(ImplicitHead + GlobCompiler) decision = (%+v, %v), want Due=true Measured=1", reDec, ok)
	}

	// Absent (ExpiryUnset) fields on a matching HistoryPolicyRule resolve to ExpiryNever (`REQ-maintenance-history-policy`).
	omittedPolicy := maintenance.HistoryPolicy{
		DefaultExpire:            gitdate.DaysAgoCutoff(evalNow, 90),
		DefaultExpireUnreachable: gitdate.DaysAgoCutoff(evalNow, 30),
		Rules: []maintenance.HistoryPolicyRule{
			{
				Pattern: "refs/heads/*",
				Expire:  gitdate.DaysAgoCutoff(evalNow, 14),
				// ExpireUnreachable intentionally omitted (`ExpiryUnset`) -> must resolve to `ExpiryNever`!
			},
		},
	}
	totCut, unreachCut, err := omittedPolicy.CutoffsForRef(reference.MustNewName("refs/heads/main"))
	if err != nil {
		t.Fatalf("CutoffsForRef(omitted ExpireUnreachable): %v", err)
	}
	if totCut.Kind != gitdate.ExpiryInstant || unreachCut.Kind != gitdate.ExpiryNever {
		t.Fatalf("CutoffsForRef(omitted ExpireUnreachable) = (%+v, %+v), want (ExpiryInstant, ExpiryNever)", totCut, unreachCut)
	}
}

type promisedIDObjectReader struct {
	base       object.Reader
	promisedID object.ID
}

func (r promisedIDObjectReader) Format() object.Format {
	if f, ok := object.UnwrapAs[object.Formatter](r.base); ok {
		return f.Format()
	}
	return object.SHA1
}

func (r promisedIDObjectReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if id == r.promisedID {
		return nil, &promisor.PromisedError{ID: id}
	}
	return r.base.Object(ctx, id)
}

func (r promisedIDObjectReader) Has(ctx context.Context, id object.ID) (bool, error) {
	if id == r.promisedID {
		return false, nil
	}
	if ch, ok := object.UnwrapAs[object.Checker](r.base); ok {
		return ch.Has(ctx, id)
	}
	return false, nil
}

func TestPlanSkipsPromisedObjectsDuringCommitGraphAndReflogMeasurement(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	evalNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	repo, _ := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, false)
	b := mustPersistBlob(t, repo.RawObjects(), []byte("partial\n"))
	tr := mustPersistTree(t, repo.RawObjects(), treeEntrySpec{Name: "f.txt", Mode: object.ModeRegular, Target: b})
	oldParent := mustPersistCommit(t, repo.RawObjects(), tr, nil, "promised-parent\n", evalNow.Add(-60*24*time.Hour))
	tip := mustPersistCommit(t, repo.RawObjects(), tr, []object.Commit{oldParent}, "local-tip\n", evalNow.Add(-45*24*time.Hour))

	mustSetDirectRef(t, repo.RawReferences(), "refs/heads/main", oldParent.ID())
	mustSetDirectRef(t, repo.RawReferences(), "HEAD", oldParent.ID())
	mustSetDirectRefWithLog(t, repo.RawReferences(), "refs/heads/main", oldParent.ID(), tip.ID(), evalNow.Add(-45*24*time.Hour), "advance")
	mustSetDirectRefWithLog(t, repo.RawReferences(), "HEAD", oldParent.ID(), tip.ID(), evalNow.Add(-45*24*time.Hour), "advance")
	mustSetDirectRef(t, repo.RawReferences(), "refs/remotes/origin/promised-tip", oldParent.ID())

	promRaw := promisedIDObjectReader{base: repo.RawObjects(), promisedID: oldParent.ID()}
	tgt := mustForRepo(t, repo).WithRawObjects(promRaw)

	th := maintenance.DefaultThresholds(evalNow)
	th.CommitGraphAuto = 1
	th.ReflogExpireAuto = 1
	planRes, err := maintenance.Plan(ctx, tgt, maintenance.PlanOptions{
		Selection: maintenance.TaskSelectionOptions{
			Tasks: []maintenance.TaskName{
				maintenance.TaskCommitGraph,
				maintenance.TaskReflogExpire,
			},
			Auto: true,
		},
		Thresholds:     th,
		EvaluationTime: evalNow,
	})
	if err != nil {
		t.Fatalf("Plan with promisor.ErrPromised ancestor/tip failed: %v", err)
	}
	if cg, ok := planRes.DecisionFor(maintenance.TaskCommitGraph); !ok || !cg.Due {
		t.Fatalf("expected CommitGraph decision over local tip despite promised parent/tip, got %+v", cg)
	}
}

func TestPlanGeometricLooseCountAndRerereExactVsLowerBound(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-maintenance-geometric-measure",
		"REQ-maintenance-rerere-measure",
	)
	ctx := context.Background()
	evalNow := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	// 1. Geometric repack without an ordinary split falls back to bounded local loose-object counting.
	noSplitObjs := &purePlanObjectReader{
		looseCount: 10,
		inventory: []maintenance.PackInventoryEntry{
			{Local: true, Candidate: repack.PackCandidate{Stem: "pack-big", PackBytes: 1000, ObjectCount: 100}},
		},
	}
	geoTgt := mustForStores(t, noSplitObjs, nil, object.SHA1)
	thGeo := maintenance.DefaultThresholds(evalNow)
	thGeo.GeometricRepackAuto = 10
	geoPlanNotDue, err := maintenance.Plan(ctx, geoTgt, maintenance.PlanOptions{
		Selection:      maintenance.TaskSelectionOptions{Tasks: []maintenance.TaskName{maintenance.TaskGeometricRepack}, Auto: true},
		Thresholds:     thGeo,
		EvaluationTime: evalNow,
	})
	if err != nil {
		t.Fatalf("Plan(geometric not due): %v", err)
	}
	if d, ok := geoPlanNotDue.DecisionFor(maintenance.TaskGeometricRepack); !ok || d.Due || d.Measured != 10 || d.Threshold != 10 || d.Compare != maintenance.CompareSplitOrCount || d.Precision != maintenance.CountExact {
		t.Fatalf("geometric(10 vs limit 10) = (%+v, %v), want Due=false Measured=10 Precision=exact", d, ok)
	}

	noSplitObjs.looseCount = 11
	geoPlanDue, err := maintenance.Plan(ctx, geoTgt, maintenance.PlanOptions{
		Selection:      maintenance.TaskSelectionOptions{Tasks: []maintenance.TaskName{maintenance.TaskGeometricRepack}, Auto: true},
		Thresholds:     thGeo,
		EvaluationTime: evalNow,
	})
	if err != nil {
		t.Fatalf("Plan(geometric due): %v", err)
	}
	if d, ok := geoPlanDue.DecisionFor(maintenance.TaskGeometricRepack); !ok || !d.Due || d.Measured != 11 || d.Threshold != 10 || d.Compare != maintenance.CompareSplitOrCount || d.Precision != maintenance.CountLowerBound {
		t.Fatalf("geometric(11 vs limit 10) = (%+v, %v), want Due=true Measured=11 Precision=lower-bound", d, ok)
	}

	// 2. Rerere-gc counts stale variants across all identities (including non-"17" hashes) with exact vs lower-bound precision.
	rrStore, err := rerere.NewMemStore(object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	staleTime := evalNow.Add(-70 * 24 * time.Hour)
	for _, hexID := range []string{
		"1800000000000000000000000000000000000001",
		"2900000000000000000000000000000000000002",
		"ff00000000000000000000000000000000000003",
	} {
		id, idErr := rerere.NewConflictIdentity(object.SHA1, hexID)
		if idErr != nil {
			t.Fatal(idErr)
		}
		if _, _, cErr := rrStore.ClaimPreimage(ctx, id, 0, false, []byte("pre"), staleTime, 0); cErr != nil {
			t.Fatal(cErr)
		}
	}
	rrTgt := mustForStores(t, noSplitObjs, nil, object.SHA1).WithRerere(rrStore)

	thRR := maintenance.DefaultThresholds(evalNow)
	thRR.RerereGCAuto = 2
	rrEarly, err := maintenance.Plan(ctx, rrTgt, maintenance.PlanOptions{
		Selection:      maintenance.TaskSelectionOptions{Tasks: []maintenance.TaskName{maintenance.TaskRerereGC}, Auto: true},
		Thresholds:     thRR,
		EvaluationTime: evalNow,
	})
	if err != nil {
		t.Fatalf("Plan(rerere early): %v", err)
	}
	if d, ok := rrEarly.DecisionFor(maintenance.TaskRerereGC); !ok || !d.Due || d.Measured != 2 || d.Precision != maintenance.CountLowerBound || d.RerereCount == nil || !d.RerereCount.LowerBound {
		t.Fatalf("rerere(3 stale vs limit 2) = (%+v, %v), want Due=true Measured=2 Precision=lower-bound", d, ok)
	}

	thRR.RerereGCAuto = 4
	rrFull, err := maintenance.Plan(ctx, rrTgt, maintenance.PlanOptions{
		Selection:      maintenance.TaskSelectionOptions{Tasks: []maintenance.TaskName{maintenance.TaskRerereGC}, Auto: true},
		Thresholds:     thRR,
		EvaluationTime: evalNow,
	})
	if err != nil {
		t.Fatalf("Plan(rerere full): %v", err)
	}
	if d, ok := rrFull.DecisionFor(maintenance.TaskRerereGC); !ok || d.Due || d.Measured != 3 || d.Precision != maintenance.CountExact || d.RerereCount == nil || d.RerereCount.LowerBound {
		t.Fatalf("rerere(3 stale vs limit 4) = (%+v, %v), want Due=false Measured=3 Precision=exact", d, ok)
	}

	// Invalid RerereCutoffs fail preflight in Plan and ExpireRerere ahead of ctx.Err().
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	badRR := rerere.Cutoffs{Resolved: gitdate.ExpiryCutoff{Kind: gitdate.ExpiryKind(99), Unix: 123}}
	badPlanOpts := maintenance.DefaultPlanOptions(evalNow)
	badPlanOpts.Selection = maintenance.TaskSelectionOptions{Tasks: []maintenance.TaskName{maintenance.TaskRerereGC}, Auto: true}
	badPlanOpts.Thresholds.RerereCutoffs = badRR
	if _, pErr := maintenance.Plan(canceledCtx, rrTgt, badPlanOpts); !errors.Is(pErr, maintenance.ErrInvalidOptions) {
		t.Fatalf("Plan(invalid RerereCutoffs, canceled) = %v, want ErrInvalidOptions", pErr)
	}
	if _, eErr := maintenance.ExpireRerere(canceledCtx, rrTgt, maintenance.RerereGCOptions{Cutoffs: badRR}); !errors.Is(eErr, maintenance.ErrInvalidOptions) {
		t.Fatalf("ExpireRerere(invalid Cutoffs, canceled) = %v, want ErrInvalidOptions", eErr)
	}
}
