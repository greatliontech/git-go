package maintenance_test

import (
	"context"
	"errors"
	"github.com/greatliontech/stipulator/stipulate"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config/settings"
	cfgstores "github.com/greatliontech/git-go/config/stores"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/porcelain/maintenance"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/porcelain/rerere"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/syntax/gitdate"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/worktree"
)

func TestPackRefsFilesAndReftableAndServerInfo(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-maintenance-no-implicit",
		"REQ-maintenance-reftable-measure",
		"REQ-maintenance-pack-refs",
		"REQ-maintenance-static-explicit",
		"REQ-maintenance-static-compose",
		"REQ-maintenance-static-authority",
	)
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// 1. Files backend: default `refs/tags/*` vs `All: true`, plus `UpdateServerInfo`.
	repoFiles, layoutFiles := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, false)
	tgtFiles := mustForRepo(t, repoFiles)

	b := mustPersistBlob(t, repoFiles.RawObjects(), []byte("v1"))
	tr := mustPersistTree(t, repoFiles.RawObjects(), treeEntrySpec{Name: "f", Mode: object.ModeRegular, Target: b})
	c := mustPersistCommit(t, repoFiles.RawObjects(), tr, nil, "init\n", now)
	annTag := mustPersistTag(t, repoFiles.RawObjects(), c, "v1.0", "release\n", now)

	mustSetDirectRef(t, repoFiles.References(), "refs/heads/main", c.ID())
	mustSetDirectRef(t, repoFiles.References(), "refs/tags/v1.0", annTag.ID())

	// Default `PackRefs` packs `refs/tags/*` while leaving `refs/heads/main` loose (`REQ-maintenance-pack-refs`).
	recTagsOnly, err := maintenance.PackRefs(ctx, tgtFiles, maintenance.DefaultPackRefsTaskOptions())
	if err != nil || recTagsOnly.Unchanged {
		t.Fatalf("PackRefs(tags only) = (%+v, %v)", recTagsOnly, err)
	}
	if _, err := os.Stat(filepath.Join(layoutFiles.CommonDir, "refs", "heads", "main")); err != nil {
		t.Fatalf("expected refs/heads/main to remain loose: %v", err)
	}

	// `All: true` packs `refs/heads/main` as well, and does NOT create `info/refs` (`REQ-maintenance-static-explicit`).
	allOpts := maintenance.DefaultPackRefsTaskOptions()
	allOpts.All = true
	if _, err := maintenance.PackRefs(ctx, tgtFiles, allOpts); err != nil {
		t.Fatalf("PackRefs(All): %v", err)
	}
	if _, err := os.Stat(filepath.Join(layoutFiles.CommonDir, "info", "refs")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("PackRefs must not implicitly write info/refs: %v", err)
	}

	// Explicit `UpdateServerInfo` publishes `info/refs`, `objects/info/packs`, and removes `info/rev-cache`
	// (`REQ-maintenance-static-compose`).
	revCachePath := filepath.Join(layoutFiles.CommonDir, "info", "rev-cache")
	if err := os.MkdirAll(filepath.Dir(revCachePath), 0o755); err != nil {
		t.Fatalf("MkdirAll(info): %v", err)
	}
	if err := os.WriteFile(revCachePath, []byte("obsolete"), 0o644); err != nil {
		t.Fatalf("WriteFile(rev-cache): %v", err)
	}
	siRec, err := maintenance.UpdateServerInfo(ctx, tgtFiles, maintenance.DefaultServerInfoTaskOptions())
	if err != nil || siRec.Unchanged {
		t.Fatalf("UpdateServerInfo = (%+v, %v)", siRec, err)
	}
	if _, err := os.Stat(filepath.Join(layoutFiles.CommonDir, "info", "refs")); err != nil {
		t.Fatalf("missing info/refs after UpdateServerInfo: %v", err)
	}
	if _, err := os.Stat(revCachePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rev-cache was not removed: %v", err)
	}

	// `UpdateServerInfo` on `ForStores` without `CommonTree` fails with `ErrCapabilityUnavailable`
	// BEFORE emitting `EventTaskStart`!
	var siEvents []maintenance.Event
	storesOnlyTgt := mustForStores(t, repoFiles.RawObjects(), repoFiles.References(), object.SHA1)
	if _, siErr := maintenance.UpdateServerInfo(ctx, storesOnlyTgt, maintenance.ServerInfoTaskOptions{
		ExecutionOptions: maintenance.ExecutionOptions{
			Events: maintenance.EventSinkFunc(func(_ context.Context, ev maintenance.Event) {
				siEvents = append(siEvents, ev)
			}),
		},
	}); !errors.Is(siErr, object.ErrCapabilityUnavailable) || len(siEvents) != 0 {
		t.Fatalf("UpdateServerInfo(ForStores without CommonTree) = (err=%v, events=%+v), want ErrCapabilityUnavailable and 0 events", siErr, siEvents)
	}

	// 2. Reftable backend: `PackRefs` compacts stack tables (`REQ-maintenance-pack-refs`,
	// `REQ-maintenance-reftable-measure`).
	repoRT, _ := openTestRepo(t, object.SHA1, gitdir.RefBackendReftable, false)
	tgtRT := mustForRepo(t, repoRT)
	bRT := mustPersistBlob(t, repoRT.RawObjects(), []byte("rt"))
	trRT := mustPersistTree(t, repoRT.RawObjects(), treeEntrySpec{Name: "f", Mode: object.ModeRegular, Target: bRT})
	cRT := mustPersistCommit(t, repoRT.RawObjects(), trRT, nil, "rt\n", now)
	for i := range 4 {
		mustSetDirectRef(t, repoRT.References(), "refs/heads/b"+string(rune('0'+i)), cRT.ID())
	}
	rtRec, err := maintenance.PackRefs(ctx, tgtRT, maintenance.PackRefsTaskOptions{
		PackRefsConfig: maintenance.PackRefsConfig{
			CleanUnlisted: true,
		},
	})
	if err != nil || rtRec.ReftableCompact == nil {
		t.Fatalf("PackRefs(reftable) = (%+v, %v)", rtRec, err)
	}
}

func TestExpireHistoryWorktreePruneRefreshRerereAndRegister(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-maintenance-register",
		"REQ-maintenance-unregister",
		"REQ-maintenance-history",
		"REQ-maintenance-history-policy",
		"REQ-maintenance-history-predicate",
		"REQ-maintenance-history-reachability",
		"REQ-maintenance-history-stale",
		"REQ-maintenance-prune-worktrees",
		"REQ-maintenance-refresh",
		"REQ-maintenance-rerere",
	)
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	repo, layout := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, false)
	rrStore, err := rerere.NewMemStore(object.SHA1)
	if err != nil {
		t.Fatalf("NewMemStore: %v", err)
	}
	tgt := mustForRepo(t, repo).WithRerere(rrStore)

	b1 := mustPersistBlob(t, repo.RawObjects(), []byte("v1"))
	tr1 := mustPersistTree(t, repo.RawObjects(), treeEntrySpec{Name: "a.txt", Mode: object.ModeRegular, Target: b1})
	cReachParent := mustPersistCommit(t, repo.RawObjects(), tr1, nil, "reachable parent\n", now.Add(-65*24*time.Hour))
	cReach := mustPersistCommit(t, repo.RawObjects(), tr1, []object.Commit{cReachParent}, "reachable\n", now.Add(-60*24*time.Hour))
	cUnreach := mustPersistCommit(t, repo.RawObjects(), tr1, nil, "unreachable\n", now.Add(-60*24*time.Hour))

	// `refs/heads/main`:
	// - Entry 1 (50 days old, 0 -> cReachParent, reachable) -> retained because total cutoff is 90 days!
	// - Entry 2 (50 days old, cReachParent -> cReach, both OldID and NewID reachable) -> retained!
	// `refs/heads/reset-branch`:
	// - Entry 1 (50 days old, 0 -> cUnreach, unreachable NewID) -> expired!
	// - Entry 2 (50 days old, cUnreach -> cReach, unreachable OldID) -> ALSO expired (`REQ-maintenance-history-predicate`: nonzero old or new ID outside reachable set)!
	// - Entry 3 (5 days old, cReach -> cReach) -> retained (younger than 30-day unreachable cutoff)!
	t50 := now.Add(-50 * 24 * time.Hour)
	mustSetDirectRefWithLog(t, repo.References(), "refs/heads/main", object.ID{}, cReachParent.ID(), t50, "init reachable")
	mustSetDirectRefWithLog(t, repo.References(), "refs/heads/main", cReachParent.ID(), cReach.ID(), t50.Add(time.Minute), "advance reachable")
	mustSetDirectRefWithLog(t, repo.References(), "refs/heads/reset-branch", object.ID{}, cUnreach.ID(), t50, "old unreach")
	mustSetDirectRefWithLog(t, repo.References(), "refs/heads/reset-branch", cUnreach.ID(), cReachParent.ID(), t50.Add(time.Minute), "reset from unreach")
	mustSetDirectRefWithLog(t, repo.References(), "refs/heads/reset-branch", cReachParent.ID(), cReach.ID(), now.Add(-5*24*time.Hour), "recent")

	hOpts := maintenance.DefaultHistoryExpiryOptions(now)
	hOpts.All = true

	hRec, err := maintenance.ExpireHistory(ctx, tgt, hOpts)
	if err != nil || hRec.Unchanged {
		t.Fatalf("ExpireHistory = (%+v, %v)", hRec, err)
	}
	lr, _ := reference.UnwrapAs[reflog.Reader](repo.RawReferences())
	remMain, err := lr.History(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil || len(remMain) != 2 || remMain[0].NewID != cReach.ID() || remMain[1].NewID != cReachParent.ID() {
		t.Fatalf("remaining main reflog entries = %+v (err=%v), want 2 reachable entries", remMain, err)
	}
	remReset, err := lr.History(ctx, reference.MustNewName("refs/heads/reset-branch"))
	if err != nil || len(remReset) != 1 || remReset[0].Message != "recent" {
		t.Fatalf("remaining reset-branch reflog entries = %+v (err=%v), want [recent]", remReset, err)
	}

	// RefreshIndex updates fingerprints and reports matching vs non-matching paths (`REQ-maintenance-refresh`).
	wt, err := repo.Worktree(ctx)
	if err != nil {
		t.Fatalf("repo.Worktree: %v", err)
	}
	if err := os.WriteFile(filepath.Join(layout.WorktreeRoot, "a.txt"), []byte("v1"), 0o644); err != nil {
		t.Fatalf("WriteFile(a.txt): %v", err)
	}
	if err := os.WriteFile(filepath.Join(layout.WorktreeRoot, "dirty.txt"), []byte("modified"), 0o644); err != nil {
		t.Fatalf("WriteFile(dirty.txt): %v", err)
	}
	builtIdx := index.New(object.SHA1)
	if err := builtIdx.Set(index.Entry{Path: "a.txt", Mode: object.ModeRegular, Stage: index.StageMerged, ID: b1.ID()}); err != nil {
		t.Fatalf("builtIdx.Set(a.txt): %v", err)
	}
	if err := builtIdx.Set(index.Entry{Path: "dirty.txt", Mode: object.ModeRegular, Stage: index.StageMerged, ID: b1.ID()}); err != nil {
		t.Fatalf("builtIdx.Set(dirty.txt): %v", err)
	}
	baseSnap, err := wt.IndexStore().ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex: %v", err)
	}
	if _, err := wt.IndexStore().ReplaceIndex(ctx, baseSnap, builtIdx); err != nil {
		t.Fatalf("IndexStore.ReplaceIndex: %v", err)
	}

	refRec, err := maintenance.RefreshIndex(ctx, tgt, maintenance.DefaultRefreshIndexOptions())
	if err != nil || refRec.RefreshResult == nil {
		t.Fatalf("RefreshIndex = (%+v, %v)", refRec, err)
	}
	if !slices.Contains(refRec.RefreshResult.Matching, "a.txt") || !slices.Contains(refRec.RefreshResult.NonMatching, "dirty.txt") {
		t.Fatalf("RefreshResult = %+v", refRec.RefreshResult)
	}

	// PruneWorktrees withdraws missing unlocked linked worktree (`REQ-maintenance-prune-worktrees`),
	// and `ExpireHistory(All: true)` first expires linked-worktree private `refs/worktree/*` reflogs!
	wtPath := filepath.Join(t.TempDir(), "linked-wt")
	linkedWT, linkedInfo, err := repo.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   wtPath,
		Commit: cReach.ID(),
	})
	if err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}
	mustSetDirectRefWithLog(t, linkedWT.References(), "refs/worktree/private", object.ID{}, cUnreach.ID(), t50, "linked private old unreach")
	mustSetDirectRefWithLog(t, linkedWT.References(), "refs/worktree/private", cUnreach.ID(), cReach.ID(), now.Add(-5*24*time.Hour), "linked private recent")

	hLinkedRec, err := maintenance.ExpireHistory(ctx, tgt, hOpts)
	if err != nil {
		t.Fatalf("ExpireHistory(with linked worktree): %v", err)
	}
	wtQualKey := reference.MustNewName("worktrees/" + linkedInfo.ID + "/refs/worktree/private")
	if _, hasWTKey := hLinkedRec.HistoryResults[wtQualKey]; !hasWTKey {
		t.Fatalf("expected linked worktree reflog key %q in HistoryResults, got %+v", wtQualKey, hLinkedRec.HistoryResults)
	}
	linkedLR, _ := reference.UnwrapAs[reflog.Reader](linkedWT.References())
	remLinkedPriv, err := linkedLR.History(ctx, reference.MustNewName("refs/worktree/private"))
	if err != nil || len(remLinkedPriv) != 1 || remLinkedPriv[0].Message != "linked private recent" {
		t.Fatalf("remaining linked worktree private reflog = %+v (err=%v), want [linked private recent]", remLinkedPriv, err)
	}

	closeWorktreeWorkspace(linkedWT)
	if err := os.RemoveAll(wtPath); err != nil {
		t.Fatalf("RemoveAll(linked-wt): %v", err)
	}
	wpRec, err := maintenance.PruneWorktrees(ctx, tgt, maintenance.WorktreePruneOptions{
		Cutoff: worktree.PruneCutoffInfinity(),
	})
	if err != nil || wpRec.Unchanged || len(wpRec.WorktreePruneResult.Withdrawn) != 1 {
		t.Fatalf("PruneWorktrees = (%+v, %v)", wpRec, err)
	}

	// ExpireRerere composes rerere.Store.Expire (`REQ-maintenance-rerere`).
	rrRec, err := maintenance.ExpireRerere(ctx, tgt, maintenance.DefaultRerereGCOptions(now))
	if err != nil || !rrRec.Unchanged {
		t.Fatalf("ExpireRerere = (%+v, %v)", rrRec, err)
	}

	// Register and Unregister (`REQ-maintenance-register`, `REQ-maintenance-unregister`).
	canonPath, err := cfgstores.ResolveMaintenanceRepoPath(layout)
	if err != nil {
		t.Fatalf("ResolveMaintenanceRepoPath: %v", err)
	}
	localCfg := filepath.Join(layout.CommonDir, "config")
	globalCfg := filepath.Join(t.TempDir(), "gitconfig")
	editor := cfgstores.NewFileMaintenanceConfigEditor(localCfg, globalCfg, cfgstores.DefaultFileMaintenanceConfigEditorOptions())

	regRes1, err := maintenance.Register(ctx, maintenance.RegisterOptions{
		RepoPath: canonPath,
		Editor:   editor,
	})
	if err != nil || !regRes1.AddedToTarget || !regRes1.LocalStrategySet || !regRes1.LocalAutoDisabled {
		t.Fatalf("Register 1 = (%+v, %v)", regRes1, err)
	}
	// Second Register sees `AlreadyRegistered == true` and existing strategy (`LocalStrategySet == false`)!
	regRes2, err := maintenance.Register(ctx, maintenance.RegisterOptions{
		RepoPath: canonPath,
		Editor:   editor,
	})
	if err != nil || !regRes2.AlreadyRegistered || regRes2.AddedToTarget || regRes2.LocalStrategySet {
		t.Fatalf("Register 2 = (%+v, %v)", regRes2, err)
	}

	unregRes, err := maintenance.Unregister(ctx, maintenance.UnregisterOptions{
		RepoPath: canonPath,
		Editor:   editor,
	})
	if err != nil || !unregRes.Removed {
		t.Fatalf("Unregister = (%+v, %v)", unregRes, err)
	}
	// Repeat Unregister without Force fails with ErrPreconditionFailed; with Force succeeds unchanged!
	if _, err := maintenance.Unregister(ctx, maintenance.UnregisterOptions{
		RepoPath: canonPath,
		Editor:   editor,
	}); !errors.Is(err, maintenance.ErrPreconditionFailed) {
		t.Fatalf("Unregister(absent, !Force) err = %v, want ErrPreconditionFailed", err)
	}
	forcedRes, err := maintenance.Unregister(ctx, maintenance.UnregisterOptions{
		RepoPath: canonPath,
		Force:    true,
		Editor:   editor,
	})
	if err != nil || !forcedRes.Unchanged {
		t.Fatalf("Unregister(absent, Force) = (%+v, %v)", forcedRes, err)
	}
}

func TestLinkedWorktreeRepositoryTargetRefreshAndExpireHistory(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)

	mainRepo, mainLayout := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, false)
	b1 := mustPersistBlob(t, mainRepo.RawObjects(), []byte("v1\n"))
	tr1 := mustPersistTree(t, mainRepo.RawObjects(), treeEntrySpec{Name: "f.txt", Mode: object.ModeRegular, Target: b1})
	c1 := mustPersistCommit(t, mainRepo.RawObjects(), tr1, nil, "c1\n", now)
	mustSetDirectRef(t, mainRepo.RawReferences(), "refs/heads/main", c1.ID())
	mustSetDirectRefWithLog(t, mainRepo.RawReferences(), "HEAD", object.ID{}, c1.ID(), now.Add(-120*24*time.Hour), "main old head")

	linkedDir := filepath.Join(t.TempDir(), "linked-wt")
	linkedWT, linkedInfo, err := mainRepo.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   linkedDir,
		Commit: c1.ID(),
	})
	if err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}
	if err := os.WriteFile(filepath.Join(linkedDir, "f.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(linked f.txt): %v", err)
	}
	linkedIdx := index.New(object.SHA1)
	if err := linkedIdx.Set(index.Entry{Path: "f.txt", Mode: object.ModeRegular, Stage: index.StageMerged, ID: b1.ID()}); err != nil {
		t.Fatalf("linkedIdx.Set: %v", err)
	}
	baseSnap, err := linkedWT.IndexStore().ReadIndex(ctx)
	if err != nil {
		t.Fatalf("linkedWT.ReadIndex: %v", err)
	}
	if _, err := linkedWT.IndexStore().ReplaceIndex(ctx, baseSnap, linkedIdx); err != nil {
		t.Fatalf("linkedWT.ReplaceIndex: %v", err)
	}

	// Open a `*repository.Repository` directly at `linkedDir` and pass `ForRepository(linkedRepo)` (without `.WithWorktree`)!
	linkedRepo, _ := openRepoAt(t, linkedDir)
	linkedTgt := mustForRepo(t, linkedRepo)
	mustSetDirectRefWithLog(t, linkedRepo.RawReferences(), "HEAD", c1.ID(), c1.ID(), now.Add(-120*24*time.Hour), "linked old head")

	// 1. `RefreshIndex` on `ForRepository(linkedRepo)` refreshes `linkedRepo`'s worktree index!
	refRec, err := maintenance.RefreshIndex(ctx, linkedTgt, maintenance.DefaultRefreshIndexOptions())
	if err != nil || refRec.RefreshResult == nil || !slices.Contains(refRec.RefreshResult.Matching, "f.txt") {
		t.Fatalf("RefreshIndex(ForRepository(linkedRepo)) = (%+v, %v), want Matching=[f.txt]", refRec, err)
	}

	// 2. `ExpireHistory(All: true)` on `ForRepository(linkedRepo)` expires BOTH `<commonDir>/logs/HEAD` AND
	// `<commonDir>/worktrees/<id>/logs/HEAD` (each once)!
	histOpts := maintenance.DefaultHistoryExpiryOptions(now)
	histOpts.All = true
	histRec, err := maintenance.ExpireHistory(ctx, linkedTgt, histOpts)
	if err != nil {
		t.Fatalf("ExpireHistory(All=true, linkedRepo): %v", err)
	}
	if _, hasMainHead := histRec.HistoryResults[reference.MustNewName("HEAD")]; !hasMainHead {
		t.Fatalf("missing unqualified main HEAD in HistoryResults: %+v (commonDir=%s)", histRec.HistoryResults, mainLayout.CommonDir)
	}
	linkedQualKey := reference.MustNewName("worktrees/" + linkedInfo.ID + "/HEAD")
	if _, hasLinkedHead := histRec.HistoryResults[linkedQualKey]; !hasLinkedHead {
		t.Fatalf("missing %q in HistoryResults: %+v", linkedQualKey, histRec.HistoryResults)
	}
	mainLR, _ := reference.UnwrapAs[reflog.Reader](mainRepo.References())
	remMainHead, err := mainLR.History(ctx, reference.MustNewName("HEAD"))
	if err != nil || len(remMainHead) != 0 {
		t.Fatalf("expected 120-day-old main HEAD reflog entry expired, got (%+v, %v)", remMainHead, err)
	}
	linkedLR, _ := reference.UnwrapAs[reflog.Reader](linkedRepo.References())
	remLinkedHead, err := linkedLR.History(ctx, reference.MustNewName("HEAD"))
	for _, ent := range remLinkedHead {
		if ent.Message == "linked old head" {
			t.Fatalf("expected 120-day-old linked HEAD reflog entry expired, got %+v", remLinkedHead)
		}
	}

	// 3. Bare main repository + linked worktree: `ExpireHistory(All: true)` expires bare
	// `<commonDir>/logs/HEAD` AND protects a branch checked out in the linked worktree
	// when `DeleteRefIfEmpty: true` empties that branch's reflog!
	bareMainRepo, _ := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, true)
	bBare := mustPersistBlob(t, bareMainRepo.RawObjects(), []byte("bare\n"))
	trBare := mustPersistTree(t, bareMainRepo.RawObjects(), treeEntrySpec{Name: "b.txt", Mode: object.ModeRegular, Target: bBare})
	cBare := mustPersistCommit(t, bareMainRepo.RawObjects(), trBare, nil, "bare commit\n", now)
	mustSetDirectRefWithLog(t, bareMainRepo.RawReferences(), "HEAD", object.ID{}, cBare.ID(), now.Add(-120*24*time.Hour), "bare old head")
	mustSetDirectRefWithLog(t, bareMainRepo.References(), "refs/heads/linked-branch", object.ID{}, cBare.ID(), now.Add(-5*24*time.Hour), "recent branch log")

	bareLinkedDir := filepath.Join(t.TempDir(), "bare-linked-wt")
	if _, _, err := bareMainRepo.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   bareLinkedDir,
		Branch: reference.MustNewName("refs/heads/linked-branch"),
	}); err != nil {
		t.Fatalf("bareMainRepo.AddWorktree: %v", err)
	}
	bareLinkedRepo, _ := openRepoAt(t, bareLinkedDir)
	bareLinkedTgt := mustForRepo(t, bareLinkedRepo)

	bareHistOpts := maintenance.DefaultHistoryExpiryOptions(now)
	bareHistOpts.All = true
	if _, err := maintenance.ExpireHistory(ctx, bareLinkedTgt, bareHistOpts); err != nil {
		t.Fatalf("ExpireHistory(All=true, bareLinkedRepo): %v", err)
	}
	bareMainLR, _ := reference.UnwrapAs[reflog.Reader](bareMainRepo.RawReferences())
	remBareHead, err := bareMainLR.History(ctx, reference.MustNewName("HEAD"))
	if err != nil || len(remBareHead) != 0 {
		t.Fatalf("expected bare <commonDir>/logs/HEAD entry expired, got (%+v, %v)", remBareHead, err)
	}

	delIfEmptyOpts := maintenance.DefaultHistoryExpiryOptions(now)
	delIfEmptyOpts.All = true
	delIfEmptyOpts.DeleteRefIfEmpty = true
	delIfEmptyOpts.ExpireOverride = gitdate.ExpiryCutoff{Kind: gitdate.ExpiryAll}
	if _, err := maintenance.ExpireHistory(ctx, bareLinkedTgt, delIfEmptyOpts); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("ExpireHistory(All=true, DeleteRefIfEmpty=true on checked-out branch) err = %v, want repository.ErrCheckedOutBranch", err)
	}
}

func TestPrefetchTaskAndRunPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-maintenance-prefetch",
		"REQ-maintenance-precedence",
	)
	ctx := context.Background()
	now := time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC)

	// Set up an upstream repository served over `transport.NewInMemoryCarrier`.
	srvRepo, _ := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, true)
	srvBlob := mustPersistBlob(t, srvRepo.RawObjects(), []byte("remote-data\n"))
	srvTree := mustPersistTree(t, srvRepo.RawObjects(), treeEntrySpec{Name: "r.txt", Mode: object.ModeRegular, Target: srvBlob})
	srvCommit := mustPersistCommit(t, srvRepo.RawObjects(), srvTree, nil, "remote main\n", now)
	srvTag := mustPersistTag(t, srvRepo.RawObjects(), srvCommit, "v2.0", "annotated\n", now)
	mustSetDirectRef(t, srvRepo.References(), "refs/heads/main", srvCommit.ID())
	mustSetDirectRef(t, srvRepo.References(), "refs/tags/v2.0", srvTag.ID())

	upOpts := transport.DefaultUploadPackOptions()
	upOpts.Format = object.SHA1
	upOpts.Objects = srvRepo.RawObjects()
	upOpts.References = srvRepo.RawReferences()
	inMemOpts := transport.DefaultInMemoryDialerOptions()
	inMemOpts.OfferedVersion = transport.ProtocolV2
	inMemOpts.Format = object.SHA1
	inMemOpts.UploadPack = upOpts
	carrier := transport.NewInMemoryCarrier(inMemOpts)
	dialOpts := transport.DefaultDialOptions()
	dialOpts.Format = object.SHA1
	dialOpts.OfferedVersion = transport.ProtocolV2
	dialOpts.Carriers = transport.NewCarrierSet(transport.CarrierEntry{
		Name:    "https",
		Carrier: carrier,
	})

	clientRepo, clientLayout := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, false)
	clientTgt := mustForRepo(t, clientRepo)

	// Seed a local commit + tag (so `TaskPackRefs` has something to pack if executed) and a stale
	// `refs/prefetch/remotes/origin/stale` reference that `Prefetch` must prune!
	locBlob := mustPersistBlob(t, clientRepo.RawObjects(), []byte("local\n"))
	locTree := mustPersistTree(t, clientRepo.RawObjects(), treeEntrySpec{Name: "l.txt", Mode: object.ModeRegular, Target: locBlob})
	locCommit := mustPersistCommit(t, clientRepo.RawObjects(), locTree, nil, "local\n", now)
	mustSetDirectRef(t, clientRepo.References(), "refs/tags/local-v1", locCommit.ID())
	mustSetDirectRef(t, clientRepo.References(), "refs/prefetch/remotes/origin/stale", locCommit.ID())

	pushSpec, err := refspec.Parse("+refs/heads/*:refs/heads/*", refspec.ModePush, object.SHA1)
	if err != nil {
		t.Fatalf("refspec.Parse(ModePush): %v", err)
	}
	fetchSpec, err := refspec.Parse("+refs/heads/*:refs/remotes/origin/*", refspec.ModeFetch, object.SHA1)
	if err != nil {
		t.Fatalf("refspec.Parse(ModeFetch): %v", err)
	}

	// 1. Upfront option precedence: non-`SkipFetchAll` remote with push-mode `FetchSpecs` fails
	// BEFORE `ctx.Err()` and BEFORE emitting `EventTaskStart`, AND in `maintenance.Run` BEFORE
	// foreground `TaskPackRefs` creates `packed-refs`!
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	var events []maintenance.Event
	badPrefetchOpts := maintenance.DefaultPrefetchTaskOptions()
	badPrefetchOpts.Dial = dialOpts
	badPrefetchOpts.Remotes = []remote.Remote{{
		Name:       "origin",
		FetchURLs:  []string{"https://example.invalid/repo.git"},
		FetchSpecs: []refspec.Spec{pushSpec},
	}}
	badPrefetchOpts.Events = maintenance.EventSinkFunc(func(_ context.Context, ev maintenance.Event) {
		events = append(events, ev)
	})
	var invalidSpecErr *refspec.InvalidRefspecError
	if _, pErr := maintenance.Prefetch(cancelledCtx, clientTgt, badPrefetchOpts); !errors.As(pErr, &invalidSpecErr) || len(events) != 0 {
		t.Fatalf("Prefetch(pushSpec, cancelledCtx) = (err=%v, events=%+v), want *refspec.InvalidRefspecError and 0 events", pErr, events)
	}

	runBad := maintenance.DefaultRunOptions(now)
	runBad.Selection.Tasks = []maintenance.TaskName{maintenance.TaskPackRefs, maintenance.TaskPrefetch}
	runBad.Prefetch.Remotes = badPrefetchOpts.Remotes
	runBad.Prefetch.Dial = dialOpts
	if _, rErr := maintenance.Run(ctx, clientTgt, runBad); !errors.As(rErr, &invalidSpecErr) {
		t.Fatalf("Run([pack-refs, prefetch] with invalid Prefetch specs) err = %v, want *refspec.InvalidRefspecError", rErr)
	}
	if _, stErr := os.Stat(filepath.Join(clientLayout.CommonDir, "packed-refs")); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("foreground pack-refs mutated packed-refs before invalid Prefetch options were rejected: %v", stErr)
	}

	// 2. Valid `maintenance.Prefetch` + `maintenance.Run(TaskPrefetch)` skip `SkipFetchAll: true` remotes
	// (even with push-mode specs), populate `refs/prefetch/remotes/origin/main`, prune `refs/prefetch/remotes/origin/stale`,
	// leave `refs/remotes/origin/main`, `refs/tags/v2.0`, and `FETCH_HEAD` absent, and suppress events when `Quiet: true`!
	goodRemotes := []remote.Remote{
		{
			Name:         "skipped-remote",
			SkipFetchAll: true,
			FetchURLs:    []string{"https://unreachable.invalid/skip.git"},
			FetchSpecs:   []refspec.Spec{pushSpec},
		},
		{
			Name:       "origin",
			FetchURLs:  []string{"https://example.com/org/repo.git"},
			FetchSpecs: []refspec.Spec{fetchSpec},
			TagMode:    settings.TagsAll,
		},
	}
	goodPrefetchOpts := maintenance.DefaultPrefetchTaskOptions()
	goodPrefetchOpts.Dial = dialOpts
	goodPrefetchOpts.Quiet = true
	goodPrefetchOpts.Remotes = goodRemotes
	goodPrefetchOpts.Events = maintenance.EventSinkFunc(func(_ context.Context, ev maintenance.Event) {
		events = append(events, ev)
	})
	directRec, err := maintenance.Prefetch(ctx, clientTgt, goodPrefetchOpts)
	if err != nil || directRec.PrefetchResult == nil {
		t.Fatalf("Prefetch(good) = (%+v, %v)", directRec, err)
	}
	runOK := maintenance.DefaultRunOptions(now)
	runOK.Selection.Tasks = []maintenance.TaskName{maintenance.TaskPrefetch}
	runOK.Quiet = true
	runOK.Events = maintenance.EventSinkFunc(func(_ context.Context, ev maintenance.Event) {
		events = append(events, ev)
	})
	runOK.Prefetch.Remotes = goodRemotes
	runOK.Prefetch.Dial = dialOpts
	runRes, err := maintenance.Run(ctx, clientTgt, runOK)
	if err != nil || len(runRes.Records) != 1 || runRes.Records[0].PrefetchResult == nil {
		t.Fatalf("Run(TaskPrefetch) = (%+v, %v)", runRes, err)
	}
	if len(events) != 0 {
		t.Fatalf("expected 0 events when Quiet=true, got %+v", events)
	}
	pfVal, err := clientRepo.References().Lookup(ctx, reference.MustNewName("refs/prefetch/remotes/origin/main"))
	if err != nil || pfVal.TargetID() != srvCommit.ID() {
		t.Fatalf("refs/prefetch/remotes/origin/main = (%+v, %v), want %s", pfVal, err, srvCommit.ID())
	}
	if _, err := clientRepo.References().Lookup(ctx, reference.MustNewName("refs/prefetch/remotes/origin/stale")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("expected stale prefetch ref pruned, got err=%v", err)
	}
	if _, err := clientRepo.References().Lookup(ctx, reference.MustNewName("refs/remotes/origin/main")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("Prefetch must not touch refs/remotes/origin/main, got err=%v", err)
	}
	if _, err := clientRepo.References().Lookup(ctx, reference.MustNewName("refs/tags/v2.0")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("Prefetch must disable tag following, got err=%v", err)
	}
	if _, stErr := os.Stat(filepath.Join(clientLayout.GitDir, "FETCH_HEAD")); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("Prefetch must not write FETCH_HEAD: %v", stErr)
	}
}

type spyWorktreeManager struct {
	repository.WorktreeManager
	pruneCalls int
}

func (s *spyWorktreeManager) PruneWorktrees(ctx context.Context, cutoff time.Time) (worktree.PruneResult, error) {
	s.pruneCalls++
	return s.WorktreeManager.PruneWorktrees(ctx, cutoff)
}

type appendOnlyObjectPool struct {
	object.Reader
	object.Persister
}

type narrowMutatingRefView struct {
	reference.Reader
	reference.Scanner
	reference.Updater
}

func TestForStoresWorktreesParityAndAppendOnlyPrefetch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)

	// 1. ForStores without Worktrees fails PruneWorktrees with ErrCapabilityUnavailable before EventTaskStart.
	repo, layout := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, false)
	var events []maintenance.Event
	noWTMgrTgt := mustForStores(t, repo.RawObjects(), repo.References(), object.SHA1)
	if _, err := maintenance.PruneWorktrees(ctx, noWTMgrTgt, maintenance.WorktreePruneOptions{
		Cutoff: worktree.PruneCutoffInfinity(),
		Events: maintenance.EventSinkFunc(func(_ context.Context, ev maintenance.Event) {
			events = append(events, ev)
		}),
	}); !errors.Is(err, object.ErrCapabilityUnavailable) || len(events) != 0 {
		t.Fatalf("PruneWorktrees(ForStores without Worktrees) = (err=%v, events=%+v), want ErrCapabilityUnavailable and 0 events", err, events)
	}

	// 2. ForStores with Worktrees: providerRegistry supports RefreshIndex, ExpireHistory(All: true)
	// across linked worktrees, and PruneWorktrees without any *repository.Repository!
	b := mustPersistBlob(t, repo.RawObjects(), []byte("stores-wt\n"))
	tr := mustPersistTree(t, repo.RawObjects(), treeEntrySpec{Name: "s.txt", Mode: object.ModeRegular, Target: b})
	cReach := mustPersistCommit(t, repo.RawObjects(), tr, nil, "reach\n", now)
	cUnreach := mustPersistCommit(t, repo.RawObjects(), tr, nil, "unreach\n", now.Add(-60*24*time.Hour))
	mustSetDirectRef(t, repo.References(), "refs/heads/main", cReach.ID())

	if err := os.WriteFile(filepath.Join(layout.WorktreeRoot, "s.txt"), []byte("stores-wt\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(s.txt): %v", err)
	}
	mainWT, err := repo.Worktree(ctx)
	if err != nil {
		t.Fatalf("repo.Worktree: %v", err)
	}
	idxSnap, err := mainWT.IndexStore().ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex: %v", err)
	}
	seedIdx := index.New(object.SHA1)
	if err := seedIdx.Set(index.Entry{Path: "s.txt", Mode: object.ModeRegular, Stage: index.StageMerged, ID: b.ID()}); err != nil {
		t.Fatalf("seedIdx.Set: %v", err)
	}
	if _, err := mainWT.IndexStore().ReplaceIndex(ctx, idxSnap, seedIdx); err != nil {
		t.Fatalf("ReplaceIndex: %v", err)
	}

	linkedPath := filepath.Join(t.TempDir(), "stores-linked-wt")
	linkedWT, linkedInfo, err := repo.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   linkedPath,
		Commit: cReach.ID(),
	})
	if err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}
	t50 := now.Add(-50 * 24 * time.Hour)
	mustSetDirectRefWithLog(t, linkedWT.References(), "refs/worktree/private", object.ID{}, cUnreach.ID(), t50, "old unreach")
	mustSetDirectRefWithLog(t, linkedWT.References(), "refs/worktree/private", cUnreach.ID(), cReach.ID(), now.Add(-2*24*time.Hour), "recent reach")

	reg, _ := gitdir.RegistryOf(repo)
	providerRegistry := &spyWorktreeManager{WorktreeManager: reg}
	storesTgt := mustForStores(t, repo.Objects(), repo.References(), object.SHA1).
		WithRawObjects(repo.RawObjects()).
		WithRawReferences(repo.RawReferences()).
		WithWorktrees(providerRegistry)

	refRec, err := maintenance.RefreshIndex(ctx, storesTgt, maintenance.DefaultRefreshIndexOptions())
	if err != nil || refRec.RefreshResult == nil || !slices.Contains(refRec.RefreshResult.Matching, "s.txt") {
		t.Fatalf("RefreshIndex(ForStores+Worktrees) = (%+v, %v)", refRec, err)
	}

	hOpts := maintenance.DefaultHistoryExpiryOptions(now)
	hOpts.All = true
	hRec, err := maintenance.ExpireHistory(ctx, storesTgt, hOpts)
	if err != nil {
		t.Fatalf("ExpireHistory(ForStores+Worktrees): %v", err)
	}
	wtKey := reference.MustNewName("worktrees/" + linkedInfo.ID + "/refs/worktree/private")
	if _, ok := hRec.HistoryResults[wtKey]; !ok {
		t.Fatalf("expected linked worktree private reflog %q expired via ForStores, got %+v", wtKey, hRec.HistoryResults)
	}

	closeWorktreeWorkspace(linkedWT)
	if err := os.RemoveAll(linkedPath); err != nil {
		t.Fatalf("RemoveAll(linkedPath): %v", err)
	}
	wpRec, err := maintenance.PruneWorktrees(ctx, storesTgt, maintenance.WorktreePruneOptions{
		Cutoff: worktree.PruneCutoffInfinity(),
	})
	if err != nil || wpRec.Unchanged || providerRegistry.pruneCalls != 1 || len(wpRec.WorktreePruneResult.Withdrawn) != 1 {
		t.Fatalf("PruneWorktrees(ForStores+providerRegistry) = (%+v, %v, calls=%d)", wpRec, err, providerRegistry.pruneCalls)
	}

	// 3. Prefetch over ForStores with an append-only object pool (object.Reader + object.Persister,
	// zero object.Deleter / object.Store) and narrow reference reader+scanner+updater.
	srvRepo, _ := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, true)
	srvBlob := mustPersistBlob(t, srvRepo.RawObjects(), []byte("append-only-prefetch\n"))
	srvTree := mustPersistTree(t, srvRepo.RawObjects(), treeEntrySpec{Name: "a.txt", Mode: object.ModeRegular, Target: srvBlob})
	srvCommit := mustPersistCommit(t, srvRepo.RawObjects(), srvTree, nil, "srv\n", now)
	mustSetDirectRef(t, srvRepo.References(), "refs/heads/main", srvCommit.ID())

	upOpts := transport.DefaultUploadPackOptions()
	upOpts.Format = object.SHA1
	upOpts.Objects = srvRepo.RawObjects()
	upOpts.References = srvRepo.RawReferences()
	inMemOpts := transport.DefaultInMemoryDialerOptions()
	inMemOpts.OfferedVersion = transport.ProtocolV2
	inMemOpts.Format = object.SHA1
	inMemOpts.UploadPack = upOpts
	carrier := transport.NewInMemoryCarrier(inMemOpts)
	dialOpts := transport.DefaultDialOptions()
	dialOpts.Format = object.SHA1
	dialOpts.OfferedVersion = transport.ProtocolV2
	dialOpts.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "https", Carrier: carrier})

	dstRepo, _ := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, true)
	appendPool := &appendOnlyObjectPool{
		Reader:    dstRepo.RawObjects(),
		Persister: dstRepo.RawObjects(),
	}
	narrowRefs := &narrowMutatingRefView{
		Reader:  dstRepo.References(),
		Scanner: dstRepo.References(),
		Updater: dstRepo.References(),
	}
	if _, hasDeleter := object.UnwrapAs[object.Deleter](appendPool); hasDeleter {
		t.Fatal("appendOnlyObjectPool must not expose object.Deleter")
	}

	fetchSpec, err := refspec.Parse("+refs/heads/*:refs/remotes/origin/*", refspec.ModeFetch, object.SHA1)
	if err != nil {
		t.Fatalf("refspec.Parse: %v", err)
	}
	pfOpts := maintenance.DefaultPrefetchTaskOptions()
	pfOpts.Dial = dialOpts
	pfOpts.Remotes = []remote.Remote{{
		Name:       "origin",
		FetchURLs:  []string{"https://example.com/org/append.git"},
		FetchSpecs: []refspec.Spec{fetchSpec},
	}}
	pfTarget := mustForStores(t, appendPool, narrowRefs, object.SHA1)
	pfRec, err := maintenance.Prefetch(ctx, pfTarget, pfOpts)
	if err != nil || pfRec.PrefetchResult == nil || len(pfRec.PrefetchResult.CompletedRemotes) != 1 {
		t.Fatalf("Prefetch(append-only pool) = (%+v, %v)", pfRec, err)
	}
	gotPrefetchVal, err := dstRepo.References().Lookup(ctx, reference.MustNewName("refs/prefetch/remotes/origin/main"))
	if err != nil || gotPrefetchVal.TargetID() != srvCommit.ID() {
		t.Fatalf("refs/prefetch/remotes/origin/main = (%+v, %v), want %s", gotPrefetchVal, err, srvCommit.ID())
	}
}

func TestPackRefsAndExpireHistoryMatchersGlobCompilerAndScalarTimeouts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	repo, layout := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, false)
	tgt := mustForRepo(t, repo)

	blob := mustPersistBlob(t, repo.RawObjects(), []byte("maint\n"))
	tree := mustPersistTree(t, repo.RawObjects(), treeEntrySpec{Name: "m.txt", Mode: object.ModeRegular, Target: blob})
	commit := mustPersistCommit(t, repo.RawObjects(), tree, nil, "maint\n", now)

	mustSetDirectRef(t, repo.References(), "refs/heads/pack-me", commit.ID())
	mustSetDirectRef(t, repo.References(), "refs/heads/skip-me", commit.ID())
	mustSetDirectRef(t, repo.References(), "refs/tags/v0.1", commit.ID())

	// Negative scalar lock timeouts fail BEFORE ctx.Err():
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	negPR := maintenance.DefaultPackRefsTaskOptions()
	negPR.LooseLockTimeout = -1
	if _, err := maintenance.PackRefs(canceledCtx, tgt, negPR); !errors.Is(err, maintenance.ErrInvalidOptions) {
		t.Fatalf("PackRefs(LooseLockTimeout < 0) = %v, want ErrInvalidOptions before ctx.Err()", err)
	}
	negPR2 := maintenance.DefaultPackRefsTaskOptions()
	negPR2.PackedLockTimeout = -1
	if _, err := maintenance.PackRefs(canceledCtx, tgt, negPR2); !errors.Is(err, maintenance.ErrInvalidOptions) {
		t.Fatalf("PackRefs(PackedLockTimeout < 0) = %v, want ErrInvalidOptions before ctx.Err()", err)
	}
	negHist := maintenance.DefaultHistoryExpiryOptions(now)
	negHist.All = true
	negHist.LockTimeout = -1
	if _, err := maintenance.ExpireHistory(canceledCtx, tgt, negHist); !errors.Is(err, maintenance.ErrInvalidOptions) {
		t.Fatalf("ExpireHistory(LockTimeout < 0) = %v, want ErrInvalidOptions before ctx.Err()", err)
	}

	// Nil / typed-nil matchers or GlobCompiler returning nil under All: false, Prune: true
	// MUST fail upfront with ErrInvalidOptions (before ctx.Err()) and NEVER escalate to All: true!
	for name, badPR := range map[string]func(*maintenance.PackRefsTaskOptions){
		"IncludeMatchers[nil]": func(o *maintenance.PackRefsTaskOptions) {
			o.IncludeMatchers = []pattern.Matcher{nil}
		},
		"IncludeMatchers[Func(nil)]": func(o *maintenance.PackRefsTaskOptions) {
			o.IncludeMatchers = []pattern.Matcher{pattern.Func(nil)}
		},
		"ExcludeMatchers[Func(nil)]": func(o *maintenance.PackRefsTaskOptions) {
			o.ExcludeMatchers = []pattern.Matcher{pattern.Func(nil)}
		},
		"GlobCompilerFunc(nil)": func(o *maintenance.PackRefsTaskOptions) {
			o.GlobCompiler = pattern.GlobCompilerFunc(nil)
		},
		"GlobCompiler->nil(default tags)": func(o *maintenance.PackRefsTaskOptions) {
			o.GlobCompiler = pattern.GlobCompilerFunc(func(string, pattern.GlobOptions) (pattern.Matcher, error) {
				return nil, nil
			})
		},
		"GlobCompiler->Func(nil)(IncludePatterns)": func(o *maintenance.PackRefsTaskOptions) {
			o.IncludePatterns = []string{"refs/heads/*"}
			o.GlobCompiler = pattern.GlobCompilerFunc(func(string, pattern.GlobOptions) (pattern.Matcher, error) {
				return pattern.Func(nil), nil
			})
		},
	} {
		badOpts := maintenance.DefaultPackRefsTaskOptions() // All: false, Prune: true
		badPR(&badOpts)
		if _, err := maintenance.PackRefs(canceledCtx, tgt, badOpts); !errors.Is(err, maintenance.ErrInvalidOptions) {
			t.Fatalf("PackRefs(%s) on canceledCtx = %v, want ErrInvalidOptions before ctx.Err()", name, err)
		}
		if _, err := maintenance.PackRefs(ctx, tgt, badOpts); !errors.Is(err, maintenance.ErrInvalidOptions) {
			t.Fatalf("PackRefs(%s) = %v, want ErrInvalidOptions", name, err)
		}
	}
	// Loose refs remain untouched after rejected PackRefs calls:
	for _, rel := range []string{"refs/heads/pack-me", "refs/heads/skip-me", "refs/tags/v0.1"} {
		if _, err := os.Stat(filepath.Join(layout.CommonDir, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("expected %s still loose after rejected PackRefs, got %v", rel, err)
		}
	}

	// IncludeMatchers (with All=false and nil IncludePatterns) does NOT inject "refs/tags/*",
	// ExcludeMatchers excludes "refs/heads/skip-me", custom GlobCompiler is invoked, and positive timeouts work!
	globCalls := 0
	prOpts := maintenance.DefaultPackRefsTaskOptions()
	prOpts.All = false
	prOpts.IncludeMatchers = []pattern.Matcher{
		pattern.Func(func(s string) bool { return len(s) >= 11 && s[:11] == "refs/heads/" }),
	}
	prOpts.ExcludeMatchers = []pattern.Matcher{
		pattern.Func(func(s string) bool { return s == "refs/heads/skip-me" }),
	}
	prOpts.ExcludePatterns = []string{"CUSTOM_NONE"}
	prOpts.GlobCompiler = pattern.GlobCompilerFunc(func(pat string, _ pattern.GlobOptions) (pattern.Matcher, error) {
		globCalls++
		return pattern.Func(func(s string) bool { return s == pat }), nil
	})
	prOpts.LooseLockTimeout = 250 * time.Millisecond
	prOpts.PackedLockTimeout = 250 * time.Millisecond

	if _, err := maintenance.PackRefs(ctx, tgt, prOpts); err != nil {
		t.Fatalf("PackRefs(IncludeMatchers + ExcludeMatchers): %v", err)
	}
	if globCalls != 1 {
		t.Fatalf("expected custom GlobCompiler invoked once, got %d", globCalls)
	}
	// refs/heads/pack-me was packed and pruned; refs/heads/skip-me and refs/tags/v0.1 remain loose!
	if _, err := os.Stat(filepath.Join(layout.CommonDir, "refs", "heads", "pack-me")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected refs/heads/pack-me packed and pruned, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(layout.CommonDir, "refs", "heads", "skip-me")); err != nil {
		t.Fatalf("expected refs/heads/skip-me excluded and retained loose: %v", err)
	}
	if _, err := os.Stat(filepath.Join(layout.CommonDir, "refs", "tags", "v0.1")); err != nil {
		t.Fatalf("expected refs/tags/v0.1 untouched when IncludeMatchers supplied: %v", err)
	}

	// ExpireHistory with custom GlobCompiler and positive LockTimeout:
	mustSetDirectRefWithLog(t, repo.RawReferences(), "refs/heads/custom-exp", object.ID{}, commit.ID(), now.Add(-5*24*time.Hour), "5d old")
	histGlobCalls := 0
	hOpts := maintenance.DefaultHistoryExpiryOptions(now)
	hOpts.All = true
	hOpts.LockTimeout = 250 * time.Millisecond
	hOpts.Policy = maintenance.HistoryPolicy{
		DefaultExpire:            gitdate.ExpiryCutoff{Kind: gitdate.ExpiryNever},
		DefaultExpireUnreachable: gitdate.ExpiryCutoff{Kind: gitdate.ExpiryNever},
		Rules: []maintenance.HistoryPolicyRule{{
			Pattern:           "EXPIRE_CUSTOM",
			Expire:            gitdate.DaysAgoCutoff(now, 1),
			ExpireUnreachable: gitdate.DaysAgoCutoff(now, 1),
		}},
	}
	hOpts.GlobCompiler = pattern.GlobCompilerFunc(func(pat string, _ pattern.GlobOptions) (pattern.Matcher, error) {
		histGlobCalls++
		return pattern.Func(func(s string) bool { return pat == "EXPIRE_CUSTOM" && s == "refs/heads/custom-exp" }), nil
	})
	if _, err := maintenance.ExpireHistory(ctx, tgt, hOpts); err != nil {
		t.Fatalf("ExpireHistory(GlobCompiler + LockTimeout): %v", err)
	}
	if histGlobCalls == 0 {
		t.Fatal("expected HistoryExpiryOptions.GlobCompiler to be consulted")
	}
	lr, _ := reference.UnwrapAs[reflog.Reader](repo.RawReferences())
	remLog, err := lr.History(ctx, reference.MustNewName("refs/heads/custom-exp"))
	if err != nil || len(remLog) != 0 {
		t.Fatalf("expected 5d entry expired via custom GlobCompiler rule, got (%+v, %v)", remLog, err)
	}
}

func TestExpireHistoryCustomImplicitHeadWalksAllTipCommits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)

	objs, storeErr := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("objmem.New: %v", storeErr)
	}
	refs, storeErr2 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("refmem.New: %v", storeErr2)
	}

	bMain := mustPersistBlob(t, objs, []byte("main\n"))
	tMain := mustPersistTree(t, objs, treeEntrySpec{Name: "m.txt", Mode: object.ModeRegular, Target: bMain})
	cMain := mustPersistCommit(t, objs, tMain, nil, "main\n", now)

	bFeat := mustPersistBlob(t, objs, []byte("feature\n"))
	tFeat := mustPersistTree(t, objs, treeEntrySpec{Name: "f.txt", Mode: object.ModeRegular, Target: bFeat})
	cFeat := mustPersistCommit(t, objs, tFeat, nil, "feature\n", now)

	bOrphan := mustPersistBlob(t, objs, []byte("orphan\n"))
	tOrphan := mustPersistTree(t, objs, treeEntrySpec{Name: "o.txt", Mode: object.ModeRegular, Target: bOrphan})
	cOrphan := mustPersistCommit(t, objs, tOrphan, nil, "orphan\n", now)

	mustSetDirectRef(t, refs, "refs/heads/main", cMain.ID())
	mustSetDirectRef(t, refs, "refs/heads/feature", cFeat.ID())

	sessionHead := reference.MustNewName("refs/worktree/session-head")
	// 60d old entries (older than DefaultUnreachableDays=30, newer than DefaultExpireDays=90):
	// entry 1: 0000 -> cFeat (cFeat is reachable via refs/heads/feature, NOT via session-head's current tip cMain -> retained!),
	// entry 2: cFeat -> cOrphan (cOrphan is unreachable from all tips -> expired!),
	// entry 3 (1d old): cOrphan -> cMain (newer than 30d cutoff -> retained!).
	sixtyDaysAgo := now.Add(-60 * 24 * time.Hour)
	mustSetDirectRefWithLog(t, refs, sessionHead.String(), object.ID{}, cFeat.ID(), sixtyDaysAgo, "checkout feature")
	mustSetDirectRefWithLog(t, refs, sessionHead.String(), cFeat.ID(), cOrphan.ID(), sixtyDaysAgo.Add(time.Minute), "checkout orphan")
	mustSetDirectRefWithLog(t, refs, sessionHead.String(), cOrphan.ID(), cMain.ID(), now.Add(-1*24*time.Hour), "checkout main")

	repoOpts := repository.DefaultOptions()
	repoOpts.ImplicitHead = sessionHead
	customRepo, err := repository.New(objs, refs, repoOpts)
	if err != nil {
		t.Fatal(err)
	}

	expOpts := maintenance.DefaultHistoryExpiryOptions(now)
	expOpts.All = true
	expOpts.ExpireOverride = gitdate.DaysAgoCutoff(now, 90)
	expOpts.UnreachOverride = gitdate.DaysAgoCutoff(now, 30)
	if _, err := maintenance.ExpireHistory(ctx, mustForRepo(t, customRepo), expOpts); err != nil {
		t.Fatalf("ExpireHistory(custom ImplicitHead): %v", err)
	}

	entries, err := refs.History(ctx, sessionHead)
	if err != nil {
		t.Fatalf("refs.History(sessionHead): %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 retained entries (main + feature reachable from refs/heads/feature), got %d: %+v", len(entries), entries)
	}
	if entries[0].NewID != cMain.ID() || entries[1].NewID != cFeat.ID() {
		t.Fatalf("retained entries = (%s, %s), want (%s, %s)", entries[0].NewID, entries[1].NewID, cMain.ID(), cFeat.ID())
	}
}
