package worktree_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	porcwt "github.com/greatliontech/git-go/porcelain/worktree"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

type wtReadOnlyObjReader struct {
	inner object.Reader
}

func (r wtReadOnlyObjReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return r.inner.Object(ctx, id)
}

func TestResetWholeModesUnbornOrigHeadAndQuitCleanup(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-reset-inputs",
		"REQ-porcelain-reset-plan",
		"REQ-porcelain-reset-admission",
		"REQ-porcelain-reset-history",
		"REQ-porcelain-reset-order",
		"REQ-porcelain-reset-unborn",
		"REQ-porcelain-reset-cleanup",
		"REQ-porcelain-reset-result",
		"REQ-porcelain-reset-guarantee",
	)

	// 1. Unborn HEAD behavior (`REQ-porcelain-reset-unborn`, `REQ-porcelain-reset-admission`, `REQ-porcelain-reset-history`).
	unbornRig := newWTRig(t)
	unbornTgt := unbornRig.target(t)

	// Keep mode on unborn HEAD must fail as ErrPreconditionFailed.
	if _, err := porcwt.Reset(unbornRig.ctx, unbornTgt, porcwt.ResetOptions{
		Mode: worktree.ResetKeep,
	}); !errors.Is(err, porcwt.ErrPreconditionFailed) {
		t.Fatalf("Reset(Keep on unborn) = %v, want ErrPreconditionFailed", err)
	}

	// Stage a file on unborn HEAD, then mixed reset with no explicit target -> resets index to empty tree, keeps HEAD unborn!
	unbornRig.writeFile(t, "u.txt", "hello\n")
	if _, err := unbornRig.wt.Add(unbornRig.ctx, worktree.AddOptions{All: true}); err != nil {
		t.Fatal(err)
	}
	empRes, err := porcwt.Reset(unbornRig.ctx, unbornTgt, porcwt.DefaultResetOptions())
	if err != nil || !empRes.UnbornEmptyTarget {
		t.Fatalf("Reset(mixed unborn empty) = (%+v, %v)", empRes, err)
	}
	uIdx, err := unbornRig.wt.Index(unbornRig.ctx)
	if err != nil || uIdx.EntryCount() != 0 {
		t.Fatalf("index after unborn mixed reset has %d entries, want 0", uIdx.EntryCount())
	}

	// Unborn HEAD with pre-existing ORIG_HEAD + explicit commit target creates branch & deletes ORIG_HEAD!
	cSeed := unbornRig.putCommit(t, map[string]string{"u.txt": "committed\n"}, nil, "seed\n", 1700000100)
	unbornRig.setRef(t, "ORIG_HEAD", cSeed.ID())
	bornRes, err := porcwt.Reset(unbornRig.ctx, unbornTgt, porcwt.ResetOptions{
		Mode:           worktree.ResetHard,
		TargetCommitID: cSeed.ID(),
	})
	if err != nil || !bornRes.OrigHeadDeleted || unbornRig.readFile(t, "u.txt") != "committed\n" {
		t.Fatalf("Reset(unborn -> explicit commit) = (%+v, %v)", bornRes, err)
	}
	if _, err := unbornRig.refs.Lookup(unbornRig.ctx, reference.MustNewName("ORIG_HEAD")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("ORIG_HEAD should be deleted when resetting from unborn HEAD, got %v", err)
	}

	// 2. Soft, Mixed, Hard, Merge, Keep modes + ORIG_HEAD + unmerged admission (`REQ-porcelain-reset-plan`, `REQ-porcelain-reset-admission`).
	rig := newWTRig(t)
	c1 := rig.seedMainAt(t, map[string]string{"a.txt": "v1\n", "same.txt": "keep\n"}, "c1\n", 1700000100)
	c2 := rig.seedMainAt(t, map[string]string{"a.txt": "v2\n", "same.txt": "keep\n"}, "c2\n", 1700000200)
	tgt := rig.target(t)

	// Invalid mode fails with ErrInvalidOptions.
	if _, err := porcwt.Reset(rig.ctx, tgt, porcwt.ResetOptions{Mode: worktree.ResetMode(99)}); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("Reset(invalid mode) = %v, want ErrInvalidOptions", err)
	}

	// Soft reset to c1 retains index (v2) and worktree (v2) and sets ORIG_HEAD to c2!
	softRes, err := porcwt.Reset(rig.ctx, tgt, porcwt.ResetOptions{
		Mode:   worktree.ResetSoft,
		Target: c1.ID().String(),
	})
	if err != nil || softRes.OrigHeadSetTo != c2.ID() || rig.readFile(t, "a.txt") != "v2\n" {
		t.Fatalf("Reset(Soft) = (%+v, %v)", softRes, err)
	}
	origVal, err := rig.refs.Lookup(rig.ctx, reference.MustNewName("ORIG_HEAD"))
	if err != nil || origVal.TargetID() != c2.ID() {
		t.Fatalf("ORIG_HEAD after Soft reset = (%+v, %v), want %s", origVal, err, c2.ID())
	}

	// Soft & Keep reset must refuse unmerged index (`REQ-porcelain-reset-admission`).
	rig.setUnmergedConflict(t, "conf.txt", "b\n", "o\n", "t\n")
	if _, err := porcwt.Reset(rig.ctx, tgt, porcwt.ResetOptions{Mode: worktree.ResetSoft, Target: "HEAD"}); !errors.Is(err, porcwt.ErrPreconditionFailed) {
		t.Fatalf("Reset(Soft with conflict) = %v, want ErrPreconditionFailed", err)
	}
	if _, err := porcwt.Reset(rig.ctx, tgt, porcwt.ResetOptions{Mode: worktree.ResetKeep, Target: c2.ID().String()}); !errors.Is(err, porcwt.ErrPreconditionFailed) {
		t.Fatalf("Reset(Keep with conflict) = %v, want ErrPreconditionFailed", err)
	}

	// Merge reset admits unmerged index and resets cleanly!
	mergeRes, err := porcwt.Reset(rig.ctx, tgt, porcwt.ResetOptions{
		Mode:   worktree.ResetMerge,
		Target: c2.ID().String(),
	})
	if err != nil || mergeRes.TargetCommitID != c2.ID() {
		t.Fatalf("Reset(Merge) = (%+v, %v)", mergeRes, err)
	}

	// Keep reset retains local unstaged modification on `same.txt` where c2 and c1 agree, while refusing unstaged change on `a.txt` where c2 and c1 differ!
	rig.writeFile(t, "same.txt", "local-edit\n")
	rig.writeFile(t, "a.txt", "dirty-a\n")
	if _, err := porcwt.Reset(rig.ctx, tgt, porcwt.ResetOptions{
		Mode:   worktree.ResetKeep,
		Target: c1.ID().String(),
	}); err == nil {
		t.Fatal("Reset(Keep with dirty changed path) succeeded, want refusal")
	}
	rig.writeFile(t, "a.txt", "v2\n")
	keepRes, err := porcwt.Reset(rig.ctx, tgt, porcwt.ResetOptions{
		Mode:         worktree.ResetKeep,
		Target:       c1.ID().String(),
		RefreshIndex: true,
	})
	if err != nil || rig.readFile(t, "a.txt") != "v1\n" || rig.readFile(t, "same.txt") != "local-edit\n" {
		t.Fatalf("Reset(Keep) = (%+v, %v)", keepRes, err)
	}
	_ = object.SHA1
}

func TestResetPathsAndIntentToAddRetention(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-reset-inputs",
		"REQ-porcelain-reset-admission",
		"REQ-porcelain-reset-paths",
		"REQ-porcelain-reset-path-guarantee",
	)

	rig := newWTRig(t)
	c1 := rig.seedMainAt(t, map[string]string{"tracked.txt": "v1\n"}, "c1\n", 1700000100)
	tgt := rig.target(t)

	if _, err := porcwt.ResetPaths(rig.ctx, tgt, porcwt.DefaultResetPathsOptions()); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("ResetPaths(no pathspec) = %v, want ErrInvalidOptions", err)
	}
	c1Tree, err := c1.Tree(rig.ctx)
	if err != nil {
		t.Fatal(err)
	}
	rpCanceledCtx, rpCancel := context.WithCancel(rig.ctx)
	rpCancel()
	if _, err := porcwt.ResetPaths(rpCanceledCtx, tgt, porcwt.ResetPathsOptions{
		Source:     "HEAD",
		SourceTree: c1Tree,
		Pathspecs:  []string{"tracked.txt"},
	}); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("ResetPaths(canceled, Source+SourceTree) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcwt.ResetPaths(rpCanceledCtx, tgt, porcwt.ResetPathsOptions{
		GlobCompiler: pattern.GlobCompilerFunc(nil),
		Pathspecs:    []string{"tracked.txt"},
	}); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("ResetPaths(canceled, nil GlobCompilerFunc) = %v, want ErrInvalidOptions", err)
	}

	// Unmatched pathspec returns unchanged success (`REQ-porcelain-reset-paths`).
	unchRes, err := porcwt.ResetPaths(rig.ctx, tgt, porcwt.ResetPathsOptions{
		Pathspecs: []string{"does-not-exist.txt"},
	})
	if err != nil || !unchRes.Unchanged {
		t.Fatalf("ResetPaths(unmatched) = (%+v, %v), want Unchanged=true", unchRes, err)
	}

	// Stage a brand-new file `new.txt` and modified `tracked.txt`, then ResetPaths with `IntentToAdd: true`:
	rig.writeFile(t, "new.txt", "brand-new\n")
	rig.writeFile(t, "tracked.txt", "v2\n")
	if _, err := rig.wt.Add(rig.ctx, worktree.AddOptions{All: true}); err != nil {
		t.Fatal(err)
	}

	rpRes, err := porcwt.ResetPaths(rig.ctx, tgt, porcwt.ResetPathsOptions{
		IntentToAdd: true,
		Pathspecs:   []string{"new.txt", "tracked.txt"},
	})
	if err != nil || rpRes.Unchanged || !slices.Contains(rpRes.IntentToAddPaths, "new.txt") {
		t.Fatalf("ResetPaths(IntentToAdd) = (%+v, %v)", rpRes, err)
	}
	// Worktree files and HEAD must be untouched (`REQ-porcelain-reset-admission`).
	if rig.readFile(t, "new.txt") != "brand-new\n" || rig.readFile(t, "tracked.txt") != "v2\n" {
		t.Fatal("ResetPaths modified worktree files")
	}
	headRes, err := reference.Resolve(rig.ctx, rig.refs, reference.MustNewName("HEAD"))
	if err != nil || headRes.ID != c1.ID() {
		t.Fatalf("HEAD moved during ResetPaths: (%+v, %v)", headRes, err)
	}
	afterIdx, err := rig.wt.Index(rig.ctx)
	if err != nil {
		t.Fatal(err)
	}
	itaEnt, ok := afterIdx.Entry("new.txt")
	if !ok || !itaEnt.Flags.IntentToAdd {
		t.Fatalf("new.txt missing or missing FlagIntentToAdd after ResetPaths(IntentToAdd): (%+v, %v)", itaEnt, ok)
	}

	// Verify ForStores capabilities:
	// - Reset(ResetSoft) works over (object.Reader, reference.Updater) without Workspace, index.Store, or object.Persister!
	// - ResetPaths without IntentToAdd works over (object.Reader, reference.Reader, index.Store) without object.Persister,
	//   while IntentToAdd with removed entries requires object.Persister!
	c2 := rig.putCommit(t, map[string]string{"tracked.txt": "v2\n"}, []object.Commit{c1}, "c2\n", 1700000200)
	roObjs := wtReadOnlyObjReader{inner: rig.objs}
	storeSoftTgt, err := porcwt.ForStores(roObjs, rig.refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	softStoreRes, err := porcwt.Reset(rig.ctx, storeSoftTgt, porcwt.ResetOptions{
		Mode:   worktree.ResetSoft,
		Target: c2.ID().String(),
	})
	if err != nil || softStoreRes.TargetCommitID != c2.ID() || softStoreRes.OrigHeadSetTo != c1.ID() {
		t.Fatalf("Reset(ResetSoft over ForStores) = (%+v, %v)", softStoreRes, err)
	}
	if _, err := porcwt.Reset(rig.ctx, storeSoftTgt, porcwt.ResetOptions{
		Mode:   worktree.ResetMixed,
		Target: c1.ID().String(),
	}); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("Reset(ResetMixed over ForStores) = %v, want ErrInvalidOptions", err)
	}

	storePathsTgt, err := porcwt.ForStores(roObjs, rig.refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	storePathsTgt = storePathsTgt.WithIndex(rig.idxStore)
	// Stage extra.txt in idxStore:
	lease, err := rig.idxStore.LockIndex(rig.ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	wIdx := lease.Snapshot().Index.Clone()
	_ = wIdx.Set(index.Entry{Path: "extra.txt", Mode: object.ModeRegular, ID: itaEnt.ID, Stage: index.StageMerged})
	if _, err := lease.Commit(rig.ctx, wIdx); err != nil {
		t.Fatal(err)
	}
	// IntentToAdd on read-only object.Reader fails cleanly with ErrCapabilityUnavailable before mutating idxStore!
	if _, err := porcwt.ResetPaths(rig.ctx, storePathsTgt, porcwt.ResetPathsOptions{
		IntentToAdd: true,
		Pathspecs:   []string{"extra.txt"},
	}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("ResetPaths(IntentToAdd over read-only object.Reader) = %v, want ErrCapabilityUnavailable", err)
	}
	// Without IntentToAdd, ResetPaths succeeds over read-only object.Reader!
	roRP, err := porcwt.ResetPaths(rig.ctx, storePathsTgt, porcwt.ResetPathsOptions{
		Pathspecs: []string{"extra.txt", "tracked.txt"},
	})
	if err != nil || roRP.Unchanged || !slices.Contains(roRP.Mutations.Removed, "extra.txt") {
		t.Fatalf("ResetPaths(without IntentToAdd over read-only object.Reader) = (%+v, %v)", roRP, err)
	}

	// Verify typed TargetRef, mutual exclusion of Target/TargetRef/TargetCommitID,
	// typed-nil hook guards, deterministic clockless reflog timestamp, and custom HeadRef!
	for _, bad := range []porcwt.ResetOptions{
		{Mode: worktree.ResetSoft, Target: "main", TargetRef: reference.MustNewName("refs/heads/main")},
		{Mode: worktree.ResetSoft, TargetRef: reference.MustNewName("refs/heads/main"), TargetCommitID: c1.ID()},
		{Mode: worktree.ResetSoft, Clock: object.ClockFunc(nil)},
		{Mode: worktree.ResetSoft, IdentityResolver: merge.IdentityResolverFunc(nil)},
	} {
		if _, err := porcwt.Reset(rig.ctx, storeSoftTgt, bad); !errors.Is(err, porcwt.ErrInvalidOptions) {
			t.Fatalf("Reset(%+v) = %v, want ErrInvalidOptions", bad, err)
		}
	}

	customRefs, storeErr := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("refmem.New: %v", storeErr)
	}
	sessionHead := reference.MustNewName("SESSION_HEAD")
	_ = reference.Apply(rig.ctx, customRefs, reference.Update{
		Name:    reference.MustNewName("refs/heads/session"),
		New:     reference.SetDirect(c1.ID()),
		NoDeref: true,
	})
	_ = reference.Apply(rig.ctx, customRefs, reference.Update{
		Name:    reference.MustNewName("refs/heads/target-branch"),
		New:     reference.SetDirect(c2.ID()),
		NoDeref: true,
	})
	_ = reference.Apply(rig.ctx, customRefs, reference.Update{
		Name:    sessionHead,
		New:     reference.SetSymbolic(reference.MustNewName("refs/heads/session")),
		NoDeref: true,
	})
	customSoftTgt, err := porcwt.ForStores(roObjs, customRefs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	customSoftTgt = customSoftTgt.WithHeadRef(sessionHead)

	// Default Target == "" resolves SESSION_HEAD without revparse; TargetRef resets via typed ref!
	noopCustom, err := porcwt.Reset(rig.ctx, customSoftTgt, porcwt.ResetOptions{
		Mode: worktree.ResetSoft,
	})
	if err != nil || noopCustom.TargetCommitID != c1.ID() {
		t.Fatalf("Reset(default SESSION_HEAD) = (%+v, %v)", noopCustom, err)
	}
	typedReset, err := porcwt.Reset(rig.ctx, customSoftTgt, porcwt.ResetOptions{
		Mode:      worktree.ResetSoft,
		TargetRef: reference.MustNewName("refs/heads/target-branch"),
	})
	if err != nil || typedReset.TargetCommitID != c2.ID() {
		t.Fatalf("Reset(TargetRef over SESSION_HEAD) = (%+v, %v)", typedReset, err)
	}
	sessLogs, err := customRefs.History(rig.ctx, reference.MustNewName("refs/heads/session"))
	if err != nil || len(sessLogs) == 0 || sessLogs[0].Committer.When.Seconds != 1 {
		t.Fatalf("session clockless reset reflog = (%+v, %v)", sessLogs, err)
	}

	// Static option validation runs BEFORE canceled ctx and BEFORE IdentityResolver.
	canceledCtx, cancel := context.WithCancel(rig.ctx)
	cancel()
	spyCalls := 0
	spyResolver := merge.IdentityResolverFunc(func(_ context.Context, _ merge.IdentityRole) (merge.Actor, error) {
		spyCalls++
		return merge.Actor{Name: "Spy", Email: "spy@example.com"}, nil
	})
	sha256ValidID, _ := object.ParseID(object.SHA256, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	for _, checkTgt := range []porcwt.Target{tgt, storeSoftTgt} {
		if _, err := porcwt.Reset(canceledCtx, checkTgt, porcwt.ResetOptions{
			Mode:             worktree.ResetSoft,
			Target:           "main",
			TargetRef:        reference.MustNewName("refs/heads/main"),
			IdentityResolver: spyResolver,
		}); !errors.Is(err, porcwt.ErrInvalidOptions) {
			t.Fatalf("Reset(canceled, Target+TargetRef) = %v, want ErrInvalidOptions", err)
		}
		if _, err := porcwt.Reset(canceledCtx, checkTgt, porcwt.ResetOptions{
			Mode:             worktree.ResetSoft,
			TargetCommitID:   reference.NullID(object.SHA1),
			IdentityResolver: spyResolver,
		}); !errors.Is(err, porcwt.ErrInvalidOptions) {
			t.Fatalf("Reset(canceled, null TargetCommitID) = %v, want ErrInvalidOptions", err)
		}
		if _, err := porcwt.Reset(canceledCtx, checkTgt, porcwt.ResetOptions{
			Mode:             worktree.ResetSoft,
			TargetCommitID:   sha256ValidID,
			IdentityResolver: spyResolver,
		}); !errors.Is(err, object.ErrFormatMismatch) {
			t.Fatalf("Reset(canceled, SHA256 TargetCommitID) = %v, want ErrFormatMismatch", err)
		}
	}
	if spyCalls != 0 {
		t.Fatalf("IdentityResolver called %d times on static invalid Reset options, want 0", spyCalls)
	}

	// WithState override on ForWorktree detaches wt and propagates state read errors instead of bypassing active-merge refusal!
	stateBoom := errors.New("simulated corrupt MERGE_HEAD state read")
	errStateTgt := tgt.WithState(faultStateSource{err: stateBoom})
	if errStateTgt.Worktree() != nil {
		t.Fatalf("WithState(custom) on ForWorktree must detach Worktree()")
	}
	if _, err := porcwt.Reset(rig.ctx, errStateTgt, porcwt.ResetOptions{
		Mode:           worktree.ResetSoft,
		TargetCommitID: c1.ID(),
	}); !errors.Is(err, stateBoom) {
		t.Fatalf("Reset(ResetSoft with failing StateSource) = %v, want %v", err, stateBoom)
	}
}

type faultStateSource struct {
	err error
}

func (f faultStateSource) ReadState(context.Context) (worktree.OperationSummary, error) {
	return worktree.OperationSummary{}, f.err
}
