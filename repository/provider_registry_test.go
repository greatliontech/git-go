package repository_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type memLinkedSlot struct {
	ws        *worktree.TreeWorkspace
	idx       *memIdxStore
	privRefs  reference.Store
	privBrick *memRefBrick
	state     *worktree.MemStateSource
	reachable bool
}

type memStorageBase struct {
	mu                 sync.Mutex
	byID               map[string]*memLinkedSlot
	occupiedPaths      map[string]string
	failCreate         error
	failRelocate       error
	failPhasedCommit   error
	failRemove         error
	failReachable      error
	partialRemovePaths []string
}

func newMemStorageBase() *memStorageBase {
	return &memStorageBase{
		byID:          make(map[string]*memLinkedSlot),
		occupiedPaths: make(map[string]string),
	}
}

func (p *memStorageBase) HasOccupiedPath(_ context.Context, path string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.occupiedPaths[path]
	return ok, nil
}

func (p *memStorageBase) CreateLinked(_ context.Context, id, path string, format object.Format) (worktree.ProviderParts, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failCreate != nil {
		err := p.failCreate
		p.failCreate = nil
		return worktree.ProviderParts{}, err
	}
	if _, exists := p.occupiedPaths[path]; exists {
		return worktree.ProviderParts{}, &worktree.ExistsError{Path: path}
	}
	ws, err := worktree.NewTreeWorkspace(format, nil, nil)
	if err != nil {
		return worktree.ProviderParts{}, err
	}
	idxStore := newMemIdxStore(format, index.New(format), false)
	privStore, privBrick, _ := newMemRefStoreWithLog(format)
	st := worktree.NewMemStateSource(worktree.OperationSummary{})
	slot := &memLinkedSlot{
		ws:        ws,
		idx:       idxStore,
		privRefs:  privStore,
		privBrick: privBrick,
		state:     st,
		reachable: true,
	}
	p.byID[id] = slot
	p.occupiedPaths[path] = id
	return worktree.ProviderParts{
		Workspace:   ws,
		IndexStore:  idxStore,
		PrivateRefs: privStore,
		State:       st,
	}, nil
}

func (p *memStorageBase) Reachable(_ context.Context, id, _ string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failReachable != nil {
		return false, p.failReachable
	}
	slot, ok := p.byID[id]
	if !ok {
		return false, nil
	}
	return slot.reachable, nil
}

func (p *memStorageBase) relocateInternal(id, oldPath, newPath string) (worktree.Workspace, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failRelocate != nil {
		err := p.failRelocate
		p.failRelocate = nil
		return nil, err
	}
	if _, exists := p.occupiedPaths[newPath]; exists {
		return nil, &worktree.ExistsError{Path: newPath}
	}
	delete(p.occupiedPaths, oldPath)
	p.occupiedPaths[newPath] = id
	if slot, ok := p.byID[id]; ok {
		return slot.ws, nil
	}
	return nil, nil
}

func (p *memStorageBase) RemoveLinked(_ context.Context, id, path string) ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failRemove != nil {
		err := p.failRemove
		p.failRemove = nil
		return slices.Clone(p.partialRemovePaths), err
	}
	delete(p.byID, id)
	delete(p.occupiedPaths, path)
	return []string{path}, nil
}

func (p *memStorageBase) setReachable(id string, reachable bool) {
	p.mu.Lock()
	if slot, ok := p.byID[id]; ok {
		slot.reachable = reachable
	}
	p.mu.Unlock()
}

type atomicMemStorageProvider struct {
	*memStorageBase
}

var (
	_ worktree.StorageProvider        = (*atomicMemStorageProvider)(nil)
	_ worktree.AtomicStorageRelocator = (*atomicMemStorageProvider)(nil)
)

func (p *atomicMemStorageProvider) RelocateAndPublish(_ context.Context, id, oldPath, newPath string) (worktree.Workspace, error) {
	return p.relocateInternal(id, oldPath, newPath)
}

type phasedMemStorageProvider struct {
	*memStorageBase
}

var (
	_ worktree.StorageProvider        = (*phasedMemStorageProvider)(nil)
	_ worktree.PhasedStorageRelocator = (*phasedMemStorageProvider)(nil)
)

func (p *phasedMemStorageProvider) RelocateStorage(_ context.Context, id, oldPath, newPath string) (worktree.Workspace, error) {
	return p.relocateInternal(id, oldPath, newPath)
}

func (p *phasedMemStorageProvider) PublishLocation(_ context.Context, _, _, _ string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failPhasedCommit != nil {
		err := p.failPhasedCommit
		p.failPhasedCommit = nil
		return err
	}
	return nil
}

func (s *memIdxStore) setSnapshotMeta(present, hasMTime bool, sec, nsec uint32) {
	s.mu.Lock()
	s.snap.Present = present
	s.snap.HasMTime = hasMTime
	s.snap.MTimeSec = sec
	s.snap.MTimeNsec = nsec
	s.mu.Unlock()
}

func newBoundaryProvider(boundary worktree.RelocationBoundary) (*memStorageBase, worktree.StorageProvider) {
	base := newMemStorageBase()
	if boundary == worktree.RelocationPhased {
		return base, &phasedMemStorageProvider{memStorageBase: base}
	}
	return base, &atomicMemStorageProvider{memStorageBase: base}
}

func setupProviderRepo(t *testing.T, boundary worktree.RelocationBoundary) (
	context.Context,
	*memObjStore,
	*memRefBrick,
	*memStorageBase,
	*repository.ProviderRegistry,
	*repository.Repository,
	object.Commit,
) {
	t.Helper()
	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	c1 := mustPersistCommit(ctx, objs, object.SHA1, "initial")

	mainRefs, mainBrick, _ := newMemRefStoreWithLog(object.SHA1)
	head := reference.MustNewName("HEAD")
	mainBranch := reference.MustNewName("refs/heads/main")
	mainBrick.setDirect(mainBranch, c1.ID())
	mainBrick.setSymbolic(head, mainBranch)

	mainWS, err := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
	if err != nil {
		t.Fatal(err)
	}
	mainIdx := newMemIdxStore(object.SHA1, index.New(object.SHA1), true)

	provBase, prov := newBoundaryProvider(boundary)
	provBase.occupiedPaths["mem://main"] = "main"
	opts := repository.DefaultProviderRegistryOptions()
	opts.Main = &repository.ProviderMainWorktree{
		Path:       "mem://main",
		Workspace:  mainWS,
		IndexStore: mainIdx,
	}
	reg, err := repository.NewProviderRegistry(objs, mainRefs, prov, opts)
	if err != nil {
		t.Fatal(err)
	}
	// Note: repository.New auto-binds reg via Binder without requiring
	// an explicit post-construction reg.BindRepository(repo) call!
	repo, err := repository.New(objs, mainRefs, repository.Options{
		Registry:     reg,
		ImplicitHead: head,
	})
	if err != nil {
		t.Fatal(err)
	}
	return ctx, objs, mainBrick, provBase, reg, repo, c1
}

func TestProviderRegistryLifecycleAndGuarantees(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-registered",
		"REQ-worktree-add",
		"REQ-worktree-add-exists",
		"REQ-worktree-add-checked-out",
		"REQ-worktree-add-guarantee",
		"REQ-worktree-list",
		"REQ-worktree-lock",
		"REQ-worktree-locked-refuse",
		"REQ-worktree-move",
		"REQ-worktree-move-guarantee",
		"REQ-worktree-move-provider",
		"REQ-worktree-remove",
		"REQ-worktree-remove-refuse",
		"REQ-worktree-remove-guarantee",
		"REQ-worktree-remove-main",
		"REQ-worktree-prune",
		"REQ-worktree-prune-reachable",
		"REQ-worktree-not-registered-first",
		"REQ-worktree-refusal-order",
		"REQ-repository-worktree-ops",
	)

	ctx, objs, mainBrick, prov, _, repo, c1 := setupProviderRepo(t, worktree.RelocationAtomic)
	mainBranch := reference.MustNewName("refs/heads/main")
	featBranch := reference.MustNewName("refs/heads/feature")
	unbornBranch := reference.MustNewName("refs/heads/unborn-topic")
	mainBrick.setDirect(featBranch, c1.ID())

	// 1. Add symbolic branch (including unborn without creating it) + inferred ID suffixing.
	wt1, info1, err := repo.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   "mem://work/feature",
		Branch: unbornBranch,
	})
	if err != nil {
		t.Fatalf("AddWorktree unbornBranch: %v", err)
	}
	if info1.ID != "feature" || info1.IsMain || !info1.HasHead || !info1.Head.IsSymbolic() || info1.Head.Target() != unbornBranch {
		t.Fatalf("unexpected info1: %+v", info1)
	}
	if _, err := repo.References().Lookup(ctx, unbornBranch); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("unbornBranch should remain absent after AddWorktree, got %v", err)
	}
	idx1, err := wt1.Index(ctx)
	if err != nil || len(idx1.Entries()) != 0 {
		t.Fatalf("expected empty index on added worktree, got %v entries=%d", err, len(idx1.Entries()))
	}
	ents1, err := wt1.Workspace().ReadDir(ctx, "")
	if err != nil || len(ents1) != 0 {
		t.Fatalf("expected completely empty workspace (zero .git file), got %v entries=%v", err, ents1)
	}

	// Second add with same basename infers numeric suffix "feature1".
	_, info2, err := repo.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:       "mem://other/feature",
		Commit:     c1.ID(),
		Lock:       true,
		LockReason: "pinned",
	})
	if err != nil {
		t.Fatalf("AddWorktree detached: %v", err)
	}
	if info2.ID != "feature1" || !info2.Locked || info2.LockReason != "pinned" || !info2.Head.IsDirect() || info2.Head.TargetID() != c1.ID() {
		t.Fatalf("unexpected info2: %+v", info2)
	}

	// 2. Checked-out branch refusal (auto-bound via Binder!) and explicit AllowCheckedOut override (`REQ-worktree-add-checked-out`).
	if _, _, err := repo.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   "mem://dup-main",
		Branch: mainBranch,
	}); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("AddWorktree on checked-out mainBranch = %v, want ErrCheckedOutBranch", err)
	}
	if _, _, err := repo.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:            "mem://allowed-main",
		Branch:          mainBranch,
		AllowCheckedOut: true,
	}); err != nil {
		t.Fatalf("AddWorktree with AllowCheckedOut = %v, want nil", err)
	}
	if err := repo.RemoveWorktree(ctx, worktree.TargetPath("mem://allowed-main"), worktree.RemoveWorktreeOptions{}); !errors.Is(err, worktree.ErrWouldLoseWork) {
		t.Fatalf("unforced RemoveWorktree on no-checkout non-empty HEAD = %v, want ErrWouldLoseWork", err)
	}
	if err := repo.RemoveWorktree(ctx, worktree.TargetPath("mem://allowed-main"), worktree.RemoveWorktreeOptions{Force: true}); err != nil {
		t.Fatalf("cleanup allowed-main: %v", err)
	}

	// 3. Exists refusal on occupied path or supplied ID (`REQ-worktree-add-exists`),
	// definite CreateLinked failure rolls back without leaving a registration, while
	// ErrOutcomeUnknown retains the initializing-locked claim for explicit recovery (`REQ-worktree-add-guarantee`).
	if _, _, err := repo.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   "mem://work/feature",
		Branch: featBranch,
	}); !errors.Is(err, worktree.ErrWorktreeExists) {
		t.Fatalf("occupied path AddWorktree = %v, want ErrWorktreeExists", err)
	}
	if _, _, err := repo.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   "mem://fresh",
		ID:     "feature",
		Branch: featBranch,
	}); !errors.Is(err, worktree.ErrWorktreeExists) {
		t.Fatalf("occupied ID AddWorktree = %v, want ErrWorktreeExists", err)
	}
	prov.failCreate = &worktree.WorkspaceError{Kind: worktree.ErrStorageFailure, Path: "mem://fail", Cause: errors.New("boom")}
	if _, _, err := repo.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   "mem://fail",
		ID:     "failed-wt",
		Branch: featBranch,
	}); !errors.Is(err, worktree.ErrStorageFailure) {
		t.Fatalf("failed CreateLinked = %v, want ErrStorageFailure", err)
	}
	if err := repo.LockWorktree(ctx, worktree.TargetID("failed-wt"), "x"); !errors.Is(err, worktree.ErrNotRegistered) {
		t.Fatalf("abandoned add should not remain registered, got %v", err)
	}

	prov.failCreate = &worktree.WorkspaceError{Kind: worktree.ErrOutcomeUnknown, Path: "mem://interrupted", Cause: errors.New("sync uncertain")}
	if _, _, err := repo.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   "mem://interrupted",
		ID:     "interrupted-add",
		Branch: featBranch,
	}); !errors.Is(err, worktree.ErrOutcomeUnknown) {
		t.Fatalf("ErrOutcomeUnknown CreateLinked = %v, want ErrOutcomeUnknown", err)
	}

	// 4. Not-registered check runs BEFORE already-cancelled context (`REQ-worktree-not-registered-first`).
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := repo.LockWorktree(canceledCtx, worktree.TargetID("nonexistent"), "r"); !errors.Is(err, worktree.ErrNotRegistered) {
		t.Fatalf("LockWorktree nonexistent with cancelled ctx = %v, want ErrNotRegistered", err)
	}
	if err := repo.UnlockWorktree(canceledCtx, worktree.TargetID("nonexistent")); !errors.Is(err, worktree.ErrNotRegistered) {
		t.Fatalf("UnlockWorktree nonexistent with cancelled ctx = %v, want ErrNotRegistered", err)
	}
	if _, err := repo.MoveWorktree(canceledCtx, worktree.TargetID("nonexistent"), "mem://x"); !errors.Is(err, worktree.ErrNotRegistered) {
		t.Fatalf("MoveWorktree nonexistent with cancelled ctx = %v, want ErrNotRegistered", err)
	}
	if err := repo.RemoveWorktree(canceledCtx, worktree.TargetID("nonexistent"), worktree.RemoveWorktreeOptions{}); !errors.Is(err, worktree.ErrNotRegistered) {
		t.Fatalf("RemoveWorktree nonexistent with cancelled ctx = %v, want ErrNotRegistered", err)
	}
	if err := repo.LockWorktree(canceledCtx, worktree.TargetID("feature"), "r"); !errors.Is(err, context.Canceled) {
		t.Fatalf("LockWorktree registered with cancelled ctx = %v, want context.Canceled", err)
	}

	// 5. Refusal ordering (`REQ-worktree-refusal-order`, `REQ-worktree-remove-main`, `REQ-worktree-locked-refuse`).
	if err := repo.LockWorktree(ctx, worktree.MainTarget(), "main-locked"); err != nil {
		t.Fatalf("LockWorktree main: %v", err)
	}
	if _, err := repo.MoveWorktree(ctx, worktree.MainTarget(), "mem://work/feature"); !errors.Is(err, worktree.ErrMainWorktreeRefused) {
		t.Fatalf("MoveWorktree main (locked + occupied dst) = %v, want ErrMainWorktreeRefused", err)
	}
	if err := repo.RemoveWorktree(ctx, worktree.MainTarget(), worktree.RemoveWorktreeOptions{Force: true}); !errors.Is(err, worktree.ErrMainWorktreeRefused) {
		t.Fatalf("RemoveWorktree main (locked) = %v, want ErrMainWorktreeRefused", err)
	}
	if err := repo.UnlockWorktree(ctx, worktree.MainTarget()); err != nil {
		t.Fatalf("UnlockWorktree main: %v", err)
	}

	prov.mu.Lock()
	slot2 := prov.byID["feature1"]
	prov.mu.Unlock()
	if err := slot2.ws.WriteFile(ctx, "dirty.txt", bytes.NewReader([]byte("untracked")), worktree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.MoveWorktree(ctx, worktree.TargetID("feature1"), "mem://work/feature"); !errors.Is(err, worktree.ErrWorktreeLocked) {
		t.Fatalf("MoveWorktree locked to occupied dst = %v, want ErrWorktreeLocked", err)
	}
	if err := repo.RemoveWorktree(ctx, worktree.TargetID("feature1"), worktree.RemoveWorktreeOptions{Force: true}); !errors.Is(err, worktree.ErrWorktreeLocked) {
		t.Fatalf("RemoveWorktree locked with Force:true = %v, want ErrWorktreeLocked", err)
	}

	if err := repo.UnlockWorktree(ctx, worktree.TargetID("feature1")); err != nil {
		t.Fatalf("UnlockWorktree feature1: %v", err)
	}
	if err := repo.RemoveWorktree(ctx, worktree.TargetID("feature1"), worktree.RemoveWorktreeOptions{}); !errors.Is(err, worktree.ErrWouldLoseWork) {
		t.Fatalf("RemoveWorktree dirty unforced = %v, want ErrWouldLoseWork", err)
	}
	if _, err := repo.MoveWorktree(ctx, worktree.TargetID("feature1"), "mem://work/feature"); !errors.Is(err, worktree.ErrWorktreeExists) {
		t.Fatalf("MoveWorktree to occupied dst = %v, want ErrWorktreeExists", err)
	}

	// 6. Atomic Move preserves ID, HEAD, index, and operation state, and zero `.git` files (`REQ-worktree-move`, `REQ-worktree-move-provider`).
	slot2.state.SetState(worktree.OperationSummary{Kinds: []worktree.OperationKind{"cherry-pick"}})
	movedInfo, err := repo.MoveWorktree(ctx, worktree.TargetID("feature1"), "mem://moved/feature1")
	if err != nil {
		t.Fatalf("MoveWorktree atomic: %v", err)
	}
	if movedInfo.ID != "feature1" || movedInfo.Path != "mem://moved/feature1" || movedInfo.Head.TargetID() != c1.ID() {
		t.Fatalf("unexpected movedInfo: %+v", movedInfo)
	}
	entsAfterMove, err := slot2.ws.ReadDir(ctx, "")
	if err != nil || len(entsAfterMove) != 1 || entsAfterMove[0].Name != "dirty.txt" {
		t.Fatalf("workspace entries after provider move = %v (%v), want only dirty.txt (zero .git)", entsAfterMove, err)
	}

	// 7. Remove guarantee: transient RemoveLinked failure leaves registration marked Removing:true,
	// and retrying RemoveWorktree completes removal cleanly (`REQ-worktree-remove-guarantee`).
	prov.failRemove = errors.New("transient unlink error")
	prov.partialRemovePaths = []string{"mem://moved/feature1/dirty.txt"}
	if err := repo.RemoveWorktree(ctx, worktree.TargetID("feature1"), worktree.RemoveWorktreeOptions{Force: true}); !errors.Is(err, worktree.ErrStorageFailure) {
		t.Fatalf("transient RemoveLinked failure = %v, want ErrStorageFailure", err)
	}
	listed, err := repo.ListWorktrees(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var sawRemoving bool
	for _, li := range listed {
		if li.ID == "feature1" && li.Removing {
			sawRemoving = true
		}
	}
	if !sawRemoving {
		t.Fatalf("expected feature1 to carry Removing=true after partial removal: %+v", listed)
	}
	if err := repo.RemoveWorktree(ctx, worktree.TargetID("feature1"), worktree.RemoveWorktreeOptions{Force: true}); err != nil {
		t.Fatalf("idempotent retry RemoveWorktree: %v", err)
	}

	// 8. PruneWorktrees index-mtime, zero-cutoff, and interrupted-add protection (`REQ-worktree-prune`, `REQ-worktree-prune-reachable`, `REQ-worktree-add-guarantee`).
	if _, _, err := repo.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   "mem://prunable-absent-idx",
		ID:     "prunable-absent-idx",
		Branch: featBranch,
	}); err != nil {
		t.Fatal(err)
	}
	prov.setReachable("prunable-absent-idx", false)
	prov.mu.Lock()
	prov.byID["prunable-absent-idx"].idx.setSnapshotMeta(false, false, 0, 0)
	prov.mu.Unlock()

	if _, _, err := repo.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   "mem://prunable-epoch0",
		ID:     "prunable-epoch0",
		Commit: c1.ID(),
	}); err != nil {
		t.Fatal(err)
	}
	prov.setReachable("prunable-epoch0", false)
	prov.mu.Lock()
	prov.byID["prunable-epoch0"].idx.setSnapshotMeta(true, true, 0, 0)
	prov.mu.Unlock()

	if _, _, err := repo.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   "mem://retained-newer",
		ID:     "retained-newer",
		Commit: c1.ID(),
	}); err != nil {
		t.Fatal(err)
	}
	prov.setReachable("retained-newer", false)
	prov.mu.Lock()
	prov.byID["retained-newer"].idx.setSnapshotMeta(true, true, 2000, 0)
	prov.mu.Unlock()

	// ReachabilityRoots includes objects staged in linked worktrees (`REQ-worktree-prune-reachable`).
	extraBlob := mustPersistBlob(ctx, objs, object.SHA1, "staged-in-linked")
	prov.mu.Lock()
	featSlot := prov.byID["feature"]
	prov.mu.Unlock()
	featIdx := index.New(object.SHA1)
	_ = featIdx.Set(index.Entry{Path: "staged.txt", Mode: object.ModeRegular, ID: extraBlob.ID(), Stage: index.StageMerged})
	snapFeat, _ := featSlot.idx.ReadIndex(ctx)
	_, _ = featSlot.idx.ReplaceIndex(ctx, snapFeat, featIdx)
	roots, err := repo.ReachabilityRoots(ctx)
	if err != nil {
		t.Fatalf("ReachabilityRoots: %v", err)
	}
	if !slices.Contains(roots, extraBlob.ID()) {
		t.Fatalf("expected repo.ReachabilityRoots to include linked worktree staged blob %s, got %v", extraBlob.ID(), roots)
	}

	if _, _, err := repo.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   "mem://corrupt-wt",
		ID:     "corrupt-wt",
		Commit: c1.ID(),
	}); err != nil {
		t.Fatal(err)
	}
	prov.setReachable("corrupt-wt", false)
	prov.mu.Lock()
	prov.byID["corrupt-wt"].privBrick.setBroken("HEAD", "truncated")
	prov.mu.Unlock()
	if _, err := repo.ReachabilityRoots(ctx); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("ReachabilityRoots with corrupt linked HEAD = %v, want reference.ErrCorrupt", err)
	}

	// Zero `time.Time{}` cutoff admits absent indexes and indexes dated at epoch zero,
	// while retaining `retained-newer` (`MTimeSec: 2000`) as `newer-than-cutoff`!
	pruneRes, pruneErr := repo.PruneWorktrees(ctx, time.Time{})
	if !errors.Is(pruneErr, reference.ErrCorrupt) {
		t.Fatalf("PruneWorktrees with corrupt-wt = %v, want reference.ErrCorrupt", pruneErr)
	}
	withdrawnIDs := []string{}
	for _, w := range pruneRes.Withdrawn {
		withdrawnIDs = append(withdrawnIDs, w.ID)
	}
	if !slices.Equal(withdrawnIDs, []string{"prunable-absent-idx", "prunable-epoch0"}) {
		t.Fatalf("unexpected Withdrawn at zero cutoff: %+v", pruneRes.Withdrawn)
	}
	retainedReasons := make(map[string]worktree.PruneRetainKind)
	for _, ret := range pruneRes.Retained {
		retainedReasons[ret.ID] = ret.Reason
	}
	if retainedReasons["feature"] != worktree.PruneKeepReachable ||
		retainedReasons["interrupted-add"] != worktree.PruneKeepLocked ||
		retainedReasons["retained-newer"] != worktree.PruneKeepNewerThanCutoff ||
		retainedReasons["corrupt-wt"] != worktree.PruneKeepUnreadable {
		t.Fatalf("unexpected Retained reasons: %+v", pruneRes.Retained)
	}

	// Abandoning `interrupted-add` via UnlockWorktree + RemoveWorktree succeeds cleanly!
	if err := repo.UnlockWorktree(ctx, worktree.TargetID("interrupted-add")); err != nil {
		t.Fatalf("UnlockWorktree(interrupted-add): %v", err)
	}
	if err := repo.RemoveWorktree(ctx, worktree.TargetID("interrupted-add"), worktree.RemoveWorktreeOptions{}); err != nil {
		t.Fatalf("RemoveWorktree(interrupted-add): %v", err)
	}
}

func TestProviderRegistryStandaloneValidatorSeedingAndConcurrency(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-add-checked-out",
		"REQ-worktree-add-guarantee",
		"REQ-worktree-concurrent",
	)

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	c1 := mustPersistCommit(ctx, objs, object.SHA1, "root")
	mainRefs, mainBrick, _ := newMemRefStoreWithLog(object.SHA1)
	head := reference.MustNewName("HEAD")
	aliasHead := reference.MustNewName("refs/heads/alias")
	realLeaf := reference.MustNewName("refs/heads/real-leaf")
	rebasedBranch := reference.MustNewName("refs/heads/rebased")
	freeBranch := reference.MustNewName("refs/heads/free")
	badPolicyBranch := reference.MustNewName("refs/heads/bad..name")
	mainBrick.setDirect(realLeaf, c1.ID())
	mainBrick.setSymbolic(aliasHead, realLeaf)
	mainBrick.setSymbolic(head, aliasHead)
	mainBrick.setDirect(rebasedBranch, c1.ID())
	mainBrick.setDirect(freeBranch, c1.ID())

	// 1. Literal zero-value ProviderRegistryOptions{} leaves PrivateNames nil, while
	// Linked seeding populates crash-recovered registrations on startup.
	provBase, prov := newBoundaryProvider(worktree.RelocationAtomic)
	mainState := worktree.NewMemStateSource(worktree.OperationSummary{
		Kinds:         []worktree.OperationKind{"rebase"},
		ProtectedRefs: []reference.Name{rebasedBranch},
	})
	seedPriv, _, _ := newMemRefStoreWithLog(object.SHA1)
	seedValidatedPriv, _, _ := newMemRefStoreWithLog(object.SHA1)
	sharedWithStoreVal := reference.WrapValidator(mainRefs, reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.Op == reference.ValidateOpUpdateOperand && req.OriginalName.String() == "ORIG_HEAD" {
			return &reference.InvalidNameError{Name: req.OriginalName.String(), Reason: "ORIG_HEAD blocked by store validator"}
		}
		return nil
	}))
	wsRecNoPriv, err := worktree.NewTreeWorkspace(object.SHA1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	wsCorruptNoPriv, err := worktree.NewTreeWorkspace(object.SHA1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	wsSeededVal, err := worktree.NewTreeWorkspace(object.SHA1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	provBase.occupiedPaths["mem://recovered-no-priv"] = "recovered-no-priv"
	provBase.byID["recovered-no-priv"] = &memLinkedSlot{
		ws:        wsRecNoPriv,
		reachable: true,
	}
	provBase.occupiedPaths["mem://corrupt-no-priv"] = "corrupt-no-priv"
	provBase.byID["corrupt-no-priv"] = &memLinkedSlot{
		ws:        wsCorruptNoPriv,
		reachable: true,
	}
	provBase.occupiedPaths["mem://seeded-val"] = "seeded-val"
	provBase.byID["seeded-val"] = &memLinkedSlot{
		ws:        wsSeededVal,
		privRefs:  seedValidatedPriv,
		reachable: true,
	}
	_, _ = seedValidatedPriv.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{
				Name:    head,
				Old:     reference.ExpectAny(),
				New:     reference.SetDirect(c1.ID()),
				NoDeref: true,
			},
		},
	})
	regZero, err := repository.NewProviderRegistry(objs, sharedWithStoreVal, prov, repository.ProviderRegistryOptions{
		PrivateNames: repository.DefaultPrivateReferenceMatcher(),
		Main: &repository.ProviderMainWorktree{
			Path:  "mem://main",
			State: mainState,
		},
		Linked: []repository.ProviderLinkedWorktree{
			{
				ID:           "recovered-init",
				Path:         "mem://recovered-init",
				PrivateRefs:  seedPriv,
				Locked:       true,
				LockReason:   "initializing\n",
				Initializing: true,
			},
			{
				ID:           "recovered-no-priv",
				Path:         "mem://recovered-no-priv",
				Workspace:    provBase.byID["recovered-no-priv"].ws,
				PrivateRefs:  nil,
				Locked:       true,
				LockReason:   "initializing\n",
				Initializing: true,
			},
			{
				ID:           "corrupt-no-priv",
				Path:         "mem://corrupt-no-priv",
				Workspace:    provBase.byID["corrupt-no-priv"].ws,
				PrivateRefs:  nil,
				Initializing: false,
			},
			{
				ID:          "seeded-val",
				Path:        "mem://seeded-val",
				Workspace:   provBase.byID["seeded-val"].ws,
				PrivateRefs: seedValidatedPriv,
			},
		},
	})
	if err != nil {
		t.Fatalf("NewProviderRegistry(seeded): %v", err)
	}

	// Linked entries with PrivateRefs == nil isolate HEAD (never leaking main's HEAD),
	// and seeded linked partitions inherit sharedRefs's store-level validator in standalone mode.
	linkedZero, err := regZero.LinkedWorktrees(ctx)
	if err != nil {
		t.Fatalf("LinkedWorktrees(regZero): %v", err)
	}
	for _, lw := range linkedZero {
		switch lw.ID() {
		case "recovered-no-priv":
			if _, lkErr := lw.References().Lookup(ctx, head); !errors.Is(lkErr, reference.ErrNotExist) {
				t.Fatalf("recovered-no-priv Lookup(HEAD) = %v, want reference.ErrNotExist", lkErr)
			}
		case "seeded-val":
			if _, uErr := lw.References().Update(ctx, reference.Batch{
				Updates: []reference.Update{
					{
						Name: reference.MustNewName("ORIG_HEAD"),
						Old:  reference.ExpectAny(),
						New:  reference.SetDirect(c1.ID()),
					},
				},
			}); !errors.Is(uErr, reference.ErrInvalidName) {
				t.Fatalf("seeded-val Update(ORIG_HEAD) = %v, want store validator ErrInvalidName", uErr)
			}
		}
	}

	// Standalone multi-hop symbolic HEAD (`HEAD -> refs/heads/alias -> refs/heads/real-leaf`)
	// AND ProtectedRefs (`refs/heads/rebased`) refuse AddWorktree without BindRepository!
	if _, _, err := regZero.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   "mem://dup-leaf",
		Branch: realLeaf,
	}); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("standalone multi-hop leaf AddWorktree = %v, want ErrCheckedOutBranch", err)
	}
	if _, _, err := regZero.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   "mem://dup-protected",
		Branch: rebasedBranch,
	}); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("standalone ProtectedRefs AddWorktree = %v, want ErrCheckedOutBranch", err)
	}
	// Seeded `recovered-init` and `recovered-no-priv` can be unlocked and removed cleanly,
	// whereas completed `corrupt-no-priv` (Initializing: false, PrivateRefs: nil) fails with reference.ErrCorrupt!
	if err := regZero.UnlockWorktree(ctx, worktree.TargetID("recovered-init")); err != nil {
		t.Fatal(err)
	}
	if err := regZero.RemoveWorktree(ctx, worktree.TargetID("recovered-init"), worktree.RemoveWorktreeOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := regZero.UnlockWorktree(ctx, worktree.TargetID("recovered-no-priv")); err != nil {
		t.Fatal(err)
	}
	if err := regZero.RemoveWorktree(ctx, worktree.TargetID("recovered-no-priv"), worktree.RemoveWorktreeOptions{Force: false}); err != nil {
		t.Fatalf("RemoveWorktree(recovered-no-priv): %v", err)
	}
	if err := regZero.RemoveWorktree(ctx, worktree.TargetID("corrupt-no-priv"), worktree.RemoveWorktreeOptions{Force: true}); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("RemoveWorktree(corrupt-no-priv) = %v, want reference.ErrCorrupt", err)
	}

	// 2. ReferenceValidator on Repository rejects policy-invalid branch names in both
	// Repository.AddWorktree and direct ProviderRegistry.AddWorktree with ErrPublicationDenied
	// while preserving input/existence precedence and single validator invocation.
	provBase2, prov2 := newBoundaryProvider(worktree.RelocationAtomic)
	_ = provBase2
	reg2, err := repository.NewProviderRegistry(objs, mainRefs, prov2, repository.DefaultProviderRegistryOptions())
	if err != nil {
		t.Fatal(err)
	}
	var valOperandCalls int
	var valMu sync.Mutex
	repoWithVal, err := repository.New(objs, mainRefs, repository.Options{
		Registry:     reg2,
		ImplicitHead: head,
		ReferenceValidator: reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
			if req.Op == reference.ValidateOpUpdateOperand && req.OriginalName.String() == "ORIG_HEAD" {
				valMu.Lock()
				valOperandCalls++
				valMu.Unlock()
			}
			if strings.Contains(req.OriginalName.String(), "..") {
				return &reference.InvalidNameError{Name: req.OriginalName.String(), Reason: "double dot forbidden by validator"}
			}
			return nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := repoWithVal.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   "",
		Branch: badPolicyBranch,
	}); !errors.Is(err, worktree.ErrInvalidOptions) || errors.Is(err, repository.ErrPublicationDenied) {
		t.Fatalf("AddWorktree(empty path + bad branch) = %v, want ErrInvalidOptions before validator", err)
	}
	if _, _, err := repoWithVal.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   "mem://bad-branch",
		Branch: badPolicyBranch,
	}); !errors.Is(err, repository.ErrPublicationDenied) || !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("Repository.AddWorktree with policy-rejected branch = %v, want ErrPublicationDenied + reference.ErrInvalidName", err)
	}
	if _, _, err := reg2.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   "mem://bad-branch-direct",
		Branch: badPolicyBranch,
	}); !errors.Is(err, repository.ErrPublicationDenied) || !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("ProviderRegistry.AddWorktree with policy-rejected branch = %v, want ErrPublicationDenied + reference.ErrInvalidName", err)
	}
	wtCheckVal, _, err := repoWithVal.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   "mem://occupied-val",
		ID:     "occupied-val",
		Commit: c1.ID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := repoWithVal.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   "mem://occupied-val",
		Branch: badPolicyBranch,
	}); !errors.Is(err, worktree.ErrWorktreeExists) || errors.Is(err, repository.ErrPublicationDenied) {
		t.Fatalf("AddWorktree(occupied path + bad branch) = %v, want ErrWorktreeExists before validator", err)
	}
	if _, err := wtCheckVal.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{
				Name: reference.MustNewName("ORIG_HEAD"),
				Old:  reference.ExpectAny(),
				New:  reference.SetDirect(c1.ID()),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	valMu.Lock()
	gotCalls := valOperandCalls
	valMu.Unlock()
	if gotCalls != 1 {
		t.Fatalf("linked worktree Update(ORIG_HEAD) invoked ReferenceValidator %d times for ValidateOpUpdateOperand, want 1", gotCalls)
	}

	// 3. Concurrent AddWorktree calls on the same branch serialize: exactly one succeeds
	// and all others fail with ErrCheckedOutBranch!
	const workers = 8
	var wg sync.WaitGroup
	var okCount, errCount int
	var countMu sync.Mutex
	for g := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, aErr := repoWithVal.AddWorktree(ctx, worktree.AddWorktreeOptions{
				Path:   fmt.Sprintf("mem://conc-%d", i),
				Branch: freeBranch,
			})
			countMu.Lock()
			if aErr == nil {
				okCount++
			} else if errors.Is(aErr, repository.ErrCheckedOutBranch) {
				errCount++
			}
			countMu.Unlock()
		}(g)
	}
	wg.Wait()
	if okCount != 1 || errCount != workers-1 {
		t.Fatalf("concurrent same-branch AddWorktree: ok=%d checkedOutErr=%d, want ok=1 err=%d", okCount, errCount, workers-1)
	}
	_ = provBase
}

func TestProviderRegistryPhasedRelocationOutcomeUnknown(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-move-provider",
		"REQ-worktree-move-guarantee",
	)

	ctx, _, _, prov, _, repo, c1 := setupProviderRepo(t, worktree.RelocationPhased)

	if _, _, err := repo.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   "mem://phased-src",
		ID:     "phased",
		Commit: c1.ID(),
	}); err != nil {
		t.Fatal(err)
	}

	// Phase 1 failure leaves registration at old path with ErrStorageFailure.
	prov.failRelocate = errors.New("phase1 disk full")
	if _, err := repo.MoveWorktree(ctx, worktree.TargetID("phased"), "mem://phased-dst1"); !errors.Is(err, worktree.ErrStorageFailure) {
		t.Fatalf("Phase 1 failure = %v, want ErrStorageFailure", err)
	}
	regs, err := repo.ListWorktrees(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range regs {
		if r.ID == "phased" && r.Path != "mem://phased-src" {
			t.Fatalf("Phase 1 failure mutated path to %q", r.Path)
		}
	}

	// Phase 2 failure returns ProviderRelocationError (ErrOutcomeUnknown) naming ID,
	// OldPath, NewPath, and CompletedPhases: ["relocate-storage"] (`REQ-worktree-move-provider`).
	prov.failPhasedCommit = errors.New("phase2 metadata commit interrupted")
	_, err = repo.MoveWorktree(ctx, worktree.TargetID("phased"), "mem://phased-dst2")
	var relocErr *worktree.ProviderRelocationError
	if !errors.Is(err, worktree.ErrOutcomeUnknown) || !errors.As(err, &relocErr) {
		t.Fatalf("Phase 2 failure = %v, want *ProviderRelocationError(ErrOutcomeUnknown)", err)
	}
	if relocErr.ID != "phased" ||
		relocErr.OldPath != "mem://phased-src" ||
		relocErr.NewPath != "mem://phased-dst2" ||
		!slices.Equal(relocErr.CompletedPhases, []string{"relocate-storage"}) {
		t.Fatalf("unexpected ProviderRelocationError fields: %+v", relocErr)
	}

	// Clean phased move succeeds.
	moved, err := repo.MoveWorktree(ctx, worktree.TargetID("phased"), "mem://phased-dst3")
	if err != nil || moved.Path != "mem://phased-dst3" {
		t.Fatalf("clean phased MoveWorktree = (%+v, %v)", moved, err)
	}
}

func TestProviderRegistryRapidStateMachine(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		objs := newMemObjStore(object.SHA1)
		emptyTree, err := object.NewTree(ctx, object.SHA1, nil)
		if err != nil {
			rt.Fatal(err)
		}
		c1, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree:      emptyTree,
			Author:    sampleIdent(1700000000),
			Committer: sampleIdent(1700000000),
			Message:   object.NewStringContent("empty-root\n"),
		})
		if err != nil {
			rt.Fatal(err)
		}
		if err := objs.Persist(ctx, c1); err != nil {
			rt.Fatal(err)
		}

		mainRefs, mainBrick, _ := newMemRefStoreWithLog(object.SHA1)
		head := reference.MustNewName("HEAD")
		mainBr := reference.MustNewName("refs/heads/main")
		mainBrick.setDirect(mainBr, c1.ID())
		mainBrick.setSymbolic(head, mainBr)

		boundary := rapid.SampledFrom([]worktree.RelocationBoundary{
			worktree.RelocationAtomic,
			worktree.RelocationPhased,
		}).Draw(rt, "boundary")

		provBase, prov := newBoundaryProvider(boundary)
		provBase.occupiedPaths["mem://main"] = "main"
		mainWS, _ := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
		opts := repository.DefaultProviderRegistryOptions()
		opts.Main = &repository.ProviderMainWorktree{
			Path:      "mem://main",
			Workspace: mainWS,
		}
		reg, err := repository.NewProviderRegistry(objs, mainRefs, prov, opts)
		if err != nil {
			rt.Fatal(err)
		}
		repo, err := repository.New(objs, mainRefs, repository.Options{
			Registry:     reg,
			ImplicitHead: head,
		})
		if err != nil {
			rt.Fatal(err)
		}

		type modelEntry struct {
			path      string
			locked    bool
			reachable bool
		}
		model := make(map[string]*modelEntry)
		steps := rapid.IntRange(1, 20).Draw(rt, "steps")
		for step := range steps {
			op := rapid.SampledFrom([]string{"add", "lock", "unlock", "move", "remove", "prune"}).Draw(rt, fmt.Sprintf("op-%d", step))
			ids := make([]string, 0, len(model))
			for id := range model {
				ids = append(ids, id)
			}
			slices.Sort(ids)

			switch op {
			case "add":
				id := fmt.Sprintf("wt-%d", rapid.IntRange(0, 4).Draw(rt, "add-id"))
				path := fmt.Sprintf("mem://wt-%d", rapid.IntRange(0, 5).Draw(rt, "add-path"))
				pathBusy := path == "mem://main"
				for _, m := range model {
					if m.path == path {
						pathBusy = true
					}
				}
				_, idBusy := model[id]
				_, _, err := repo.AddWorktree(ctx, worktree.AddWorktreeOptions{
					Path:   path,
					ID:     id,
					Commit: c1.ID(),
				})
				if pathBusy || idBusy {
					if !errors.Is(err, worktree.ErrWorktreeExists) {
						rt.Fatalf("expected ErrWorktreeExists (id=%s path=%s), got %v", id, path, err)
					}
				} else {
					if err != nil {
						rt.Fatalf("AddWorktree(%s, %s) failed: %v", id, path, err)
					}
					model[id] = &modelEntry{path: path, reachable: true}
				}

			case "lock":
				if len(ids) == 0 {
					continue
				}
				id := rapid.SampledFrom(ids).Draw(rt, "lock-id")
				if err := repo.LockWorktree(ctx, worktree.TargetID(id), "r"); err != nil {
					rt.Fatalf("LockWorktree(%s): %v", id, err)
				}
				model[id].locked = true

			case "unlock":
				if len(ids) == 0 {
					continue
				}
				id := rapid.SampledFrom(ids).Draw(rt, "unlock-id")
				if err := repo.UnlockWorktree(ctx, worktree.TargetID(id)); err != nil {
					rt.Fatalf("UnlockWorktree(%s): %v", id, err)
				}
				model[id].locked = false

			case "move":
				if len(ids) == 0 {
					continue
				}
				id := rapid.SampledFrom(ids).Draw(rt, "move-id")
				newPath := fmt.Sprintf("mem://wt-%d", rapid.IntRange(0, 6).Draw(rt, "move-path"))
				pathBusy := newPath == "mem://main"
				for _, m := range model {
					if m.path == newPath {
						pathBusy = true
					}
				}
				_, err := repo.MoveWorktree(ctx, worktree.TargetID(id), newPath)
				if model[id].locked {
					if !errors.Is(err, worktree.ErrWorktreeLocked) {
						rt.Fatalf("expected ErrWorktreeLocked moving %s, got %v", id, err)
					}
				} else if pathBusy {
					if !errors.Is(err, worktree.ErrWorktreeExists) {
						rt.Fatalf("expected ErrWorktreeExists moving %s to %s, got %v", id, newPath, err)
					}
				} else {
					if err != nil {
						rt.Fatalf("MoveWorktree(%s -> %s): %v", id, newPath, err)
					}
					model[id].path = newPath
				}

			case "remove":
				if len(ids) == 0 {
					continue
				}
				id := rapid.SampledFrom(ids).Draw(rt, "rm-id")
				err := repo.RemoveWorktree(ctx, worktree.TargetID(id), worktree.RemoveWorktreeOptions{})
				if model[id].locked {
					if !errors.Is(err, worktree.ErrWorktreeLocked) {
						rt.Fatalf("expected ErrWorktreeLocked removing %s, got %v", id, err)
					}
				} else {
					if err != nil {
						rt.Fatalf("RemoveWorktree(%s): %v", id, err)
					}
					delete(model, id)
				}

			case "prune":
				for _, id := range ids {
					if rapid.Bool().Draw(rt, "flip-"+id) {
						model[id].reachable = !model[id].reachable
						provBase.setReachable(id, model[id].reachable)
					}
				}
				_, err := repo.PruneWorktrees(ctx, worktree.PruneCutoffInfinity())
				if err != nil {
					rt.Fatalf("PruneWorktrees: %v", err)
				}
				for id, m := range model {
					if !m.locked && !m.reachable {
						delete(model, id)
					}
				}
			}

			got, err := repo.ListWorktrees(ctx)
			if err != nil {
				rt.Fatalf("ListWorktrees: %v", err)
			}
			if len(got) != 1+len(model) {
				rt.Fatalf("ListWorktrees len = %d, want %d (got=%+v, model=%+v)", len(got), 1+len(model), got, model)
			}
			for _, g := range got[1:] {
				m, ok := model[g.ID]
				if !ok || m.path != g.Path || m.locked != g.Locked || m.reachable != g.Reachable {
					rt.Fatalf("registration mismatch for %s: got=%+v model=%+v", g.ID, g, m)
				}
			}
		}
	})
}

func TestProviderRegistrySharedHandlesInitializingAndBranchMatcher(t *testing.T) {
	t.Parallel()
	ctx, objs, refs, _, _, _, c1 := setupProviderRepo(t, worktree.RelocationAtomic)

	// Add two diverging child commits modifying README.md so wt1.Merge leaves conflicted state in shared MemStateStore.
	tBase, err := c1.Tree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cOurs := mustPersistCommit(ctx, objs, object.SHA1, "ours", c1)
	cTheirs := mustPersistCommit(ctx, objs, object.SHA1, "theirs", c1)
	tOurs, err := cOurs.Tree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tTheirs, err := cTheirs.Tree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := objs.Persist(ctx, tBase, tOurs, tTheirs); err != nil {
		t.Fatal(err)
	}
	tBase = object.BindReader(tBase, objs).(object.Tree)
	tOurs = object.BindReader(tOurs, objs).(object.Tree)

	_, _ = refs.Update(ctx, reference.Batch{Updates: []reference.Update{
		{Name: reference.MustNewName("refs/heads/main"), Old: reference.ExpectAny(), New: reference.SetDirect(cOurs.ID())},
		{Name: reference.MustNewName("refs/lines/topic"), Old: reference.ExpectAny(), New: reference.SetDirect(c1.ID())},
	}})

	mainWS, _ := worktree.NewTreeWorkspace(object.SHA1, tOurs, objs)
	mainIdx := index.New(object.SHA1)
	_ = mainIdx.LoadTree(ctx, tOurs)
	linkedWS, _ := worktree.NewTreeWorkspace(object.SHA1, tBase, objs)
	linkedIdx := index.New(object.SHA1)
	_ = linkedIdx.LoadTree(ctx, tBase)
	linkedPriv := newMemRefBrick(object.SHA1)
	_, _ = linkedPriv.Update(ctx, reference.Batch{Updates: []reference.Update{
		{Name: reference.MustNewName("HEAD"), Old: reference.ExpectAny(), New: reference.SetDirect(c1.ID()), NoDeref: true},
	}})

	provBase, prov := newBoundaryProvider(worktree.RelocationAtomic)
	provBase.occupiedPaths["mem://main"] = "main"
	provBase.occupiedPaths["mem://wt-locked"] = "wt-locked-init-reason"
	provBase.byID[""] = &memLinkedSlot{reachable: true}
	provBase.byID["wt-locked-init-reason"] = &memLinkedSlot{reachable: true}
	regOpts := repository.DefaultProviderRegistryOptions()
	regOpts.Main = &repository.ProviderMainWorktree{
		Path:       "mem://main",
		Workspace:  mainWS,
		IndexStore: newMemIdxStore(object.SHA1, mainIdx, true),
	}
	// LockReason == "initializing" with Initializing == false MUST remain visible as an ordinary locked worktree!
	regOpts.Linked = []repository.ProviderLinkedWorktree{{
		ID:           "wt-locked-init-reason",
		Path:         "mem://wt-locked",
		Workspace:    linkedWS,
		IndexStore:   newMemIdxStore(object.SHA1, linkedIdx, true),
		PrivateRefs:  linkedPriv,
		Locked:       true,
		LockReason:   "initializing",
		Initializing: false,
	}}
	regOpts.BranchNames = pattern.Func(func(raw string) bool {
		return strings.HasPrefix(raw, "refs/heads/") || strings.HasPrefix(raw, "refs/lines/")
	})

	reg, err := repository.NewProviderRegistry(objs, refs, prov, regOpts)
	if err != nil {
		t.Fatalf("NewProviderRegistry: %v", err)
	}
	repoOpts := repository.DefaultOptions()
	repoOpts.Registry = reg
	repo, err := repository.New(objs, refs, repoOpts)
	if err != nil {
		t.Fatalf("repository.New: %v", err)
	}

	// Verify LockReason == "initializing" did NOT hide the worktree as uninitialized.
	wts, err := repo.ListWorktrees(ctx)
	if err != nil || len(wts) != 2 || wts[1].ID != "wt-locked-init-reason" || !wts[1].Locked || wts[1].LockReason != "initializing" {
		t.Fatalf("ListWorktrees = (%+v, %v), want wt-locked-init-reason visible with LockReason=initializing", wts, err)
	}

	// Verify custom BranchNames admits symbolic attachment to refs/lines/topic on AddWorktree!
	if _, customReg, err := repo.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   "mem://wt-custom-branch",
		ID:     "wt-custom",
		Branch: reference.MustNewName("refs/lines/topic"),
	}); err != nil || customReg.ID != "wt-custom" {
		t.Fatalf("AddWorktree(refs/lines/topic with custom BranchNames) = (%+v, %v)", customReg, err)
	}

	// Verify multi-lookup state & coordination persistence across repo.Worktree(ctx) and repo.ReachabilityRoots(ctx)!
	wt1, err := repo.Worktree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	mOpts := worktree.DefaultMergeOptions()
	mOpts.Heads = []object.ID{cTheirs.ID()}
	mOpts.Prepare.Author = &merge.Actor{Name: "Test", Email: "t@e.com"}
	mOpts.Prepare.Committer = &merge.Actor{Name: "Test", Email: "t@e.com"}
	mRes, err := wt1.Merge(ctx, mOpts)
	if err != nil || !mRes.Stopped {
		t.Fatalf("wt1.Merge = (%+v, %v), want stopped", mRes, err)
	}

	wt2, err := repo.Worktree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if wt1.Coordination() != wt2.Coordination() {
		t.Fatal("expected repeated repo.Worktree(ctx) lookups to share Coordination")
	}
	op2, err := wt2.OperationState(ctx)
	if err != nil || !op2.InProgress() {
		t.Fatalf("wt2.OperationState = (%+v, %v), want InProgress=true from wt1.Merge", op2, err)
	}
	roots, err := repo.ReachabilityRoots(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(roots, cTheirs.ID()) {
		t.Fatalf("ReachabilityRoots missing MERGE_HEAD %s: %+v", cTheirs.ID(), roots)
	}
	if err := wt2.Abort(ctx, worktree.AbortOptions{Operation: worktree.OpMerge}); err != nil {
		t.Fatalf("wt2.Abort = %v", err)
	}
}

type closableProvider struct {
	*atomicMemStorageProvider
	closes int
	err    error
}

func (p *closableProvider) Close() error {
	p.closes++
	return p.err
}

type blockingCreateProvider struct {
	*atomicMemStorageProvider
	onCreate func() worktree.ProviderParts
	onMove   func(id, oldPath, newPath string) (worktree.Workspace, error)
	onRemove func(id, path string) ([]string, error)
}

func (p *blockingCreateProvider) CreateLinked(ctx context.Context, id, path string, format object.Format) (worktree.ProviderParts, error) {
	if p.onCreate != nil {
		return p.onCreate(), nil
	}
	return p.atomicMemStorageProvider.CreateLinked(ctx, id, path, format)
}

func (p *blockingCreateProvider) RelocateAndPublish(ctx context.Context, id, oldPath, newPath string) (worktree.Workspace, error) {
	if p.onMove != nil {
		return p.onMove(id, oldPath, newPath)
	}
	return p.atomicMemStorageProvider.RelocateAndPublish(ctx, id, oldPath, newPath)
}

func (p *blockingCreateProvider) RemoveLinked(ctx context.Context, id, path string) ([]string, error) {
	if p.onRemove != nil {
		return p.onRemove(id, path)
	}
	return p.atomicMemStorageProvider.RemoveLinked(ctx, id, path)
}

func TestProviderRegistryCloseLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var nilReg *repository.ProviderRegistry
	if err := nilReg.Close(); err != nil {
		t.Fatalf("nil ProviderRegistry.Close() = %v, want nil", err)
	}

	objs := &closableObjStore{memObjStore: newMemObjStore(object.SHA1)}
	c1 := mustPersistCommit(ctx, objs, object.SHA1, "c1")
	sharedRefsBrick, _, _ := newMemRefStoreWithLog(object.SHA1)
	sharedRefs := &closableRefStore{Store: sharedRefsBrick}
	_ = reference.Apply(ctx, sharedRefs, reference.Update{
		Name: reference.MustNewName("refs/heads/main"),
		New:  reference.SetDirect(c1.ID()),
	}, reference.Update{
		Name:    reference.MustNewName("HEAD"),
		NoDeref: true,
		New:     reference.SetSymbolic(reference.MustNewName("refs/heads/main")),
	})

	provBase := newMemStorageBase()
	errProv := errors.New("provider close err")
	prov := &closableProvider{
		atomicMemStorageProvider: &atomicMemStorageProvider{memStorageBase: provBase},
		err:                      errProv,
	}

	treeWS, err := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
	if err != nil {
		t.Fatal(err)
	}
	mainWS := &closableWorkspace{TreeWorkspace: treeWS}
	mainIdx := &closableIdxStore{memIdxStore: newMemIdxStore(object.SHA1, index.New(object.SHA1), true)}
	mainState := &closableStateSource{MemStateSource: worktree.NewMemStateSource(worktree.OperationSummary{})}

	lwPrivBrick, _, _ := newMemRefStoreWithLog(object.SHA1)
	_ = reference.Apply(ctx, lwPrivBrick, reference.Update{
		Name:    reference.MustNewName("HEAD"),
		NoDeref: true,
		New:     reference.SetDirect(c1.ID()),
	})
	lwPriv := &closableRefStore{Store: lwPrivBrick}
	lwWS := &closableWorkspace{TreeWorkspace: treeWS}
	lwIdx := &closableIdxStore{memIdxStore: newMemIdxStore(object.SHA1, index.New(object.SHA1), true)}
	lwState := &closableStateSource{MemStateSource: worktree.NewMemStateSource(worktree.OperationSummary{})}

	removedPrivBrick, _, _ := newMemRefStoreWithLog(object.SHA1)
	_ = reference.Apply(ctx, removedPrivBrick, reference.Update{
		Name:    reference.MustNewName("HEAD"),
		NoDeref: true,
		New:     reference.SetDirect(c1.ID()),
	})
	removedPriv := &closableRefStore{Store: removedPrivBrick}
	removedWS := &closableWorkspace{TreeWorkspace: treeWS}
	removedIdx := &closableIdxStore{memIdxStore: newMemIdxStore(object.SHA1, index.New(object.SHA1), true)}
	removedState := &closableStateSource{MemStateSource: worktree.NewMemStateSource(worktree.OperationSummary{})}
	provBase.byID["wt-rm"] = &memLinkedSlot{reachable: true}
	provBase.byID["wt-keep"] = &memLinkedSlot{reachable: true}

	opts := repository.DefaultProviderRegistryOptions()
	opts.Main = &repository.ProviderMainWorktree{
		Path:       "mem://main",
		Workspace:  mainWS,
		IndexStore: mainIdx,
		State:      mainState,
	}
	opts.Linked = []repository.ProviderLinkedWorktree{
		{
			ID:          "wt-rm",
			Path:        "mem://wt-rm",
			Workspace:   removedWS,
			IndexStore:  removedIdx,
			PrivateRefs: removedPriv,
			State:       removedState,
		},
		{
			ID:          "wt-keep",
			Path:        "mem://wt-keep",
			Workspace:   lwWS,
			IndexStore:  lwIdx,
			PrivateRefs: lwPriv,
			State:       lwState,
		},
	}
	reg, err := repository.NewProviderRegistry(objs, sharedRefs, prov, opts)
	if err != nil {
		t.Fatalf("NewProviderRegistry: %v", err)
	}
	repo, err := repository.New(objs, sharedRefs, repository.Options{
		Registry:     reg,
		ImplicitHead: reference.MustNewName("HEAD"),
	})
	if err != nil {
		t.Fatalf("repository.New: %v", err)
	}

	// Removing wt-rm closes its worktree handles immediately without closing shared stores.
	if err := repo.RemoveWorktree(ctx, worktree.TargetID("wt-rm"), worktree.RemoveWorktreeOptions{Force: true}); err != nil {
		t.Fatalf("RemoveWorktree(wt-rm): %v", err)
	}
	if removedWS.closes != 1 || removedIdx.closes != 1 || removedPriv.closes != 1 || removedState.closes != 1 {
		t.Fatalf("RemoveWorktree did not close wt-rm parts: ws=%d idx=%d priv=%d state=%d",
			removedWS.closes, removedIdx.closes, removedPriv.closes, removedState.closes)
	}
	if objs.closes != 0 || sharedRefs.closes != 0 {
		t.Fatalf("RemoveWorktree closed shared stores prematurely: objs=%d refs=%d", objs.closes, sharedRefs.closes)
	}

	// Standalone reg.Close() closes main/linked worktree parts and provider, leaving borrowed objs/sharedRefs open.
	if err := reg.Close(); !errors.Is(err, errProv) {
		t.Fatalf("reg.Close() = %v, want %v", err, errProv)
	}
	if err := reg.Close(); err != nil {
		t.Fatalf("idempotent second reg.Close() = %v, want nil", err)
	}
	if mainWS.closes != 1 || mainIdx.closes != 1 || mainState.closes != 1 ||
		lwWS.closes != 1 || lwIdx.closes != 1 || lwPriv.closes != 1 || lwState.closes != 1 || prov.closes != 1 {
		t.Fatalf("reg.Close() counts: main=(%d,%d,%d) lw=(%d,%d,%d,%d) prov=%d",
			mainWS.closes, mainIdx.closes, mainState.closes,
			lwWS.closes, lwIdx.closes, lwPriv.closes, lwState.closes, prov.closes)
	}
	if objs.closes != 0 || sharedRefs.closes != 0 {
		t.Fatalf("reg.Close() must not close borrowed objs/sharedRefs: objs=%d refs=%d", objs.closes, sharedRefs.closes)
	}

	// Unregistered target still reports NotRegisteredError ahead of closed storage error (`REQ-worktree-not-registered-first`),
	// while registered/listing operations report ErrStorageFailure.
	if err := reg.LockWorktree(ctx, worktree.TargetID("no-such-wt"), "x"); !errors.Is(err, worktree.ErrNotRegistered) {
		t.Fatalf("LockWorktree(unregistered) after Close = %v, want ErrNotRegistered", err)
	}
	if _, err := reg.MainWorktree(ctx); !errors.Is(err, worktree.ErrStorageFailure) {
		t.Fatalf("MainWorktree after Close = %v, want ErrStorageFailure", err)
	}
	if _, err := reg.LinkedWorktrees(ctx); !errors.Is(err, worktree.ErrStorageFailure) {
		t.Fatalf("LinkedWorktrees after Close = %v, want ErrStorageFailure", err)
	}
	if _, err := reg.ListWorktreeRegistrations(ctx); !errors.Is(err, worktree.ErrStorageFailure) {
		t.Fatalf("ListWorktreeRegistrations after Close = %v, want ErrStorageFailure", err)
	}

	// Subsequent repo.Close() closes objs and sharedRefs without re-closing reg's already-closed parts.
	if err := repo.Close(); err != nil {
		t.Fatalf("repo.Close() = %v, want nil", err)
	}
	if objs.closes != 1 || sharedRefs.closes != 1 || prov.closes != 1 {
		t.Fatalf("after repo.Close(): objs=%d refs=%d prov=%d, want (1, 1, 1)", objs.closes, sharedRefs.closes, prov.closes)
	}

	// Concurrent Close() serializes on opMu behind an in-flight AddWorktree (never leaking newly created stores),
	// MoveWorktree closes a replaced Workspace, and failed AddWorktree rollback closes created parts.
	raceBase := newMemStorageBase()
	inCreate := make(chan struct{})
	releaseCreate := make(chan struct{})
	var createdWS *closableWorkspace
	var createdIdx *closableIdxStore
	var createdPriv *closableRefStore
	var createdState *closableStateSource

	oldMoveWS := &closableWorkspace{TreeWorkspace: treeWS}
	newMoveWS := &closableWorkspace{TreeWorkspace: treeWS}
	raceBase.byID["wt-move"] = &memLinkedSlot{reachable: true}
	raceBase.occupiedPaths["mem://wt-move"] = "wt-move"
	movePrivBrick, _, _ := newMemRefStoreWithLog(object.SHA1)
	_ = reference.Apply(ctx, movePrivBrick, reference.Update{
		Name:    reference.MustNewName("HEAD"),
		NoDeref: true,
		New:     reference.SetDirect(c1.ID()),
	})

	var useBadIdxFormat bool
	raceProv := &blockingCreateProvider{
		atomicMemStorageProvider: &atomicMemStorageProvider{memStorageBase: raceBase},
		onCreate: func() worktree.ProviderParts {
			createdWS = &closableWorkspace{TreeWorkspace: treeWS}
			idxFmt := object.SHA1
			if useBadIdxFormat {
				idxFmt = object.SHA256
			} else {
				close(inCreate)
				<-releaseCreate
			}
			createdIdx = &closableIdxStore{memIdxStore: newMemIdxStore(idxFmt, index.New(idxFmt), true)}
			privB, _, _ := newMemRefStoreWithLog(object.SHA1)
			createdPriv = &closableRefStore{Store: privB}
			createdState = &closableStateSource{MemStateSource: worktree.NewMemStateSource(worktree.OperationSummary{})}
			return worktree.ProviderParts{
				Workspace:   createdWS,
				IndexStore:  createdIdx,
				PrivateRefs: createdPriv,
				State:       createdState,
			}
		},
		onMove: func(id, oldPath, newPath string) (worktree.Workspace, error) {
			delete(raceBase.occupiedPaths, oldPath)
			raceBase.occupiedPaths[newPath] = id
			return newMoveWS, nil
		},
	}
	raceOpts := repository.DefaultProviderRegistryOptions()
	raceOpts.Linked = []repository.ProviderLinkedWorktree{
		{
			ID:          "wt-move",
			Path:        "mem://wt-move",
			Workspace:   oldMoveWS,
			PrivateRefs: movePrivBrick,
		},
	}
	raceReg, err := repository.NewProviderRegistry(objs, sharedRefs, raceProv, raceOpts)
	if err != nil {
		t.Fatalf("NewProviderRegistry(race): %v", err)
	}

	// Failed AddWorktree rollback closes created parts when RemoveLinked succeeds.
	useBadIdxFormat = true
	if _, _, err := raceReg.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   "mem://wt-bad-idx",
		Commit: c1.ID(),
	}); !errors.Is(err, repository.ErrInconsistentParts) {
		t.Fatalf("AddWorktree(bad idx format) = %v, want ErrInconsistentParts", err)
	}
	if createdWS.closes != 1 || createdIdx.closes != 1 || createdPriv.closes != 1 || createdState.closes != 1 {
		t.Fatalf("rollback AddWorktree did not close created parts: ws=%d idx=%d priv=%d state=%d",
			createdWS.closes, createdIdx.closes, createdPriv.closes, createdState.closes)
	}
	useBadIdxFormat = false

	// MoveWorktree closes replaced oldMoveWS without closing newMoveWS.
	if _, err := raceReg.MoveWorktree(ctx, worktree.TargetID("wt-move"), "mem://wt-moved"); err != nil {
		t.Fatalf("MoveWorktree: %v", err)
	}
	if oldMoveWS.closes != 1 || newMoveWS.closes != 0 {
		t.Fatalf("MoveWorktree workspace closes = (old=%d, new=%d), want (1, 0)", oldMoveWS.closes, newMoveWS.closes)
	}

	// In-flight AddWorktree vs concurrent Close() must serialize on opMu and close newly added parts.
	addDone := make(chan error, 1)
	go func() {
		_, _, aErr := raceReg.AddWorktree(ctx, worktree.AddWorktreeOptions{
			Path:   "mem://wt-race",
			Commit: c1.ID(),
		})
		addDone <- aErr
	}()
	<-inCreate

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- raceReg.Close()
	}()
	// Give Close() goroutine a moment to contend on opMu, then release CreateLinked.
	select {
	case cErr := <-closeDone:
		t.Fatalf("raceReg.Close() returned %v while AddWorktree held opMu!", cErr)
	case <-time.After(15 * time.Millisecond):
	}
	close(releaseCreate)

	if aErr := <-addDone; aErr != nil {
		t.Fatalf("in-flight AddWorktree: %v", aErr)
	}
	if cErr := <-closeDone; cErr != nil {
		t.Fatalf("concurrent raceReg.Close(): %v", cErr)
	}
	if createdWS.closes != 1 || createdIdx.closes != 1 || createdPriv.closes != 1 || createdState.closes != 1 || newMoveWS.closes != 1 {
		t.Fatalf("after concurrent Close(): created=(%d,%d,%d,%d) moved=%d, want all 1",
			createdWS.closes, createdIdx.closes, createdPriv.closes, createdState.closes, newMoveWS.closes)
	}
}

func TestProviderRegistryClosesPartsBeforeRemoveLinkedAndOnDoubleFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	objs := newMemObjStore(object.SHA1)
	c1 := mustPersistCommit(ctx, objs, object.SHA1, "c1")
	sharedRefs, _, _ := newMemRefStoreWithLog(object.SHA1)
	_ = reference.Apply(ctx, sharedRefs, reference.Update{
		Name: reference.MustNewName("refs/heads/main"),
		New:  reference.SetDirect(c1.ID()),
	}, reference.Update{
		Name:    reference.MustNewName("HEAD"),
		NoDeref: true,
		New:     reference.SetSymbolic(reference.MustNewName("refs/heads/main")),
	})
	treeWS, err := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
	if err != nil {
		t.Fatal(err)
	}

	base := newMemStorageBase()
	var activeWS *closableWorkspace
	var activeIdx *closableIdxStore
	var activePriv *closableRefStore
	var activeState *closableStateSource
	var failIdxFmt bool
	var failRemove error
	var closedAtRemove bool

	prov := &blockingCreateProvider{
		atomicMemStorageProvider: &atomicMemStorageProvider{memStorageBase: base},
		onCreate: func() worktree.ProviderParts {
			activeWS = &closableWorkspace{TreeWorkspace: treeWS}
			idxFmt := object.SHA1
			if failIdxFmt {
				idxFmt = object.SHA256
			}
			activeIdx = &closableIdxStore{memIdxStore: newMemIdxStore(idxFmt, index.New(idxFmt), true)}
			privB, _, _ := newMemRefStoreWithLog(object.SHA1)
			activePriv = &closableRefStore{Store: privB}
			activeState = &closableStateSource{MemStateSource: worktree.NewMemStateSource(worktree.OperationSummary{})}
			return worktree.ProviderParts{
				Workspace:   activeWS,
				IndexStore:  activeIdx,
				PrivateRefs: activePriv,
				State:       activeState,
			}
		},
		onRemove: func(id, path string) ([]string, error) {
			closedAtRemove = activeWS.closes == 1 && activeIdx.closes == 1 && activePriv.closes == 1 && activeState.closes == 1
			if failRemove != nil {
				return nil, failRemove
			}
			return base.RemoveLinked(ctx, id, path)
		},
	}

	prunePrivBrick, _, _ := newMemRefStoreWithLog(object.SHA1)
	_ = reference.Apply(ctx, prunePrivBrick, reference.Update{
		Name:    reference.MustNewName("HEAD"),
		NoDeref: true,
		New:     reference.SetDirect(c1.ID()),
	})
	pruneWS := &closableWorkspace{TreeWorkspace: treeWS}
	pruneIdx := &closableIdxStore{memIdxStore: newMemIdxStore(object.SHA1, index.New(object.SHA1), false)}
	pruneState := &closableStateSource{MemStateSource: worktree.NewMemStateSource(worktree.OperationSummary{})}
	base.byID["wt-prune"] = &memLinkedSlot{reachable: false}
	base.occupiedPaths["mem://wt-prune"] = "wt-prune"

	opts := repository.DefaultProviderRegistryOptions()
	opts.Linked = []repository.ProviderLinkedWorktree{
		{
			ID:          "wt-prune",
			Path:        "mem://wt-prune",
			Workspace:   pruneWS,
			IndexStore:  pruneIdx,
			PrivateRefs: prunePrivBrick,
			State:       pruneState,
		},
	}
	reg, err := repository.NewProviderRegistry(objs, sharedRefs, prov, opts)
	if err != nil {
		t.Fatal(err)
	}

	// 1. AddWorktree validation failure + RemoveLinked failure still closes created parts BEFORE RemoveLinked.
	failIdxFmt = true
	failRemove = errors.New("unlink busy")
	closedAtRemove = false
	_, _, err = reg.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   "mem://wt-double-fail",
		ID:     "wt-double-fail",
		Commit: c1.ID(),
	})
	if !errors.Is(err, worktree.ErrStorageFailure) || !errors.Is(err, repository.ErrInconsistentParts) {
		t.Fatalf("AddWorktree(double fail) = %v, want ErrStorageFailure + ErrInconsistentParts", err)
	}
	if !closedAtRemove {
		t.Fatalf("AddWorktree rollback called RemoveLinked before closing parts: ws=%d idx=%d priv=%d state=%d",
			activeWS.closes, activeIdx.closes, activePriv.closes, activeState.closes)
	}
	failIdxFmt = false
	failRemove = nil

	// 2. RemoveWorktree closes parts BEFORE calling RemoveLinked.
	_, _, err = reg.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   "mem://wt-rm-order",
		ID:     "wt-rm-order",
		Commit: c1.ID(),
	})
	if err != nil {
		t.Fatalf("AddWorktree(wt-rm-order): %v", err)
	}
	closedAtRemove = false
	if err := reg.RemoveWorktree(ctx, worktree.TargetID("wt-rm-order"), worktree.RemoveWorktreeOptions{Force: true}); err != nil {
		t.Fatalf("RemoveWorktree(wt-rm-order): %v", err)
	}
	if !closedAtRemove {
		t.Fatal("RemoveWorktree called RemoveLinked before closing worktree parts")
	}

	// 3. PruneWorktrees closes parts BEFORE calling RemoveLinked.
	activeWS, activeIdx, activePriv, activeState = pruneWS, pruneIdx, &closableRefStore{Store: prunePrivBrick}, pruneState
	prov.onRemove = func(id, path string) ([]string, error) {
		if id == "wt-prune" {
			closedAtRemove = pruneWS.closes == 1 && pruneIdx.closes == 1 && pruneState.closes == 1
		}
		return base.RemoveLinked(ctx, id, path)
	}
	closedAtRemove = false
	if _, err := reg.PruneWorktrees(ctx, time.Now()); err != nil {
		t.Fatalf("PruneWorktrees: %v", err)
	}
	if !closedAtRemove {
		t.Fatal("PruneWorktrees called RemoveLinked before closing worktree parts")
	}

	// 4. Failed RemoveWorktree leaves registration marked removing and MoveWorktree refuses to relocate it.
	_, _, err = reg.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   "mem://wt-half-rm",
		ID:     "wt-half-rm",
		Commit: c1.ID(),
	})
	if err != nil {
		t.Fatalf("AddWorktree(wt-half-rm): %v", err)
	}
	prov.onRemove = func(_, _ string) ([]string, error) {
		return nil, errors.New("remove interrupted")
	}
	if err := reg.RemoveWorktree(ctx, worktree.TargetID("wt-half-rm"), worktree.RemoveWorktreeOptions{Force: true}); !errors.Is(err, worktree.ErrStorageFailure) {
		t.Fatalf("RemoveWorktree(interrupted) = %v, want ErrStorageFailure", err)
	}
	if _, err := reg.MoveWorktree(ctx, worktree.TargetID("wt-half-rm"), "mem://wt-half-rm-moved"); !errors.Is(err, worktree.ErrStorageFailure) {
		t.Fatalf("MoveWorktree(partially removed registration) = %v, want ErrStorageFailure", err)
	}
}
