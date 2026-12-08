package maintenance_test

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/stipulator/stipulate"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/repack"
	"github.com/greatliontech/git-go/porcelain/maintenance"
	"github.com/greatliontech/git-go/porcelain/rerere"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/syntax/gitdate"
	"github.com/greatliontech/git-go/worktree"
	"pgregory.net/rapid"
)

func TestRepackAdmissionNoticesAndPathWalkFilters(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	repo, _ := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, false)
	tgt := mustForRepo(t, repo)

	blobSmall := mustPersistBlob(t, repo.RawObjects(), []byte("small"))
	blobLarge := mustPersistBlob(t, repo.RawObjects(), make([]byte, 256))
	coneBlob := mustPersistBlob(t, repo.RawObjects(), []byte("/*\n!/*/\n/dir/\n"))
	nonConeBlob := mustPersistBlob(t, repo.RawObjects(), []byte("*.go\n"))
	tree := mustPersistTree(t, repo.RawObjects(),
		treeEntrySpec{Name: "s.txt", Mode: object.ModeRegular, Target: blobSmall},
		treeEntrySpec{Name: "l.bin", Mode: object.ModeRegular, Target: blobLarge},
	)
	commit := mustPersistCommit(t, repo.RawObjects(), tree, nil, "c1\n", time.Unix(1_700_000_000, 0).UTC())
	mustSetDirectRef(t, repo.References(), "refs/heads/main", commit.ID())

	// Incompatible RepackOptions rejected with ErrInvalidOptions before storage changes (`REQ-maintenance-repack-admission`).
	badCases := []maintenance.RepackOptions{
		func() maintenance.RepackOptions {
			o := maintenance.DefaultRepackOptions()
			o.LoosenUnreachable = true
			o.CruftPacks = true
			return o
		}(),
		func() maintenance.RepackOptions {
			o := maintenance.DefaultRepackOptions()
			o.Mode = maintenance.RewriteModeGeometric
			o.CruftPacks = true
			return o
		}(),
		func() maintenance.RepackOptions {
			o := maintenance.DefaultRepackOptions()
			o.Mode = maintenance.RewriteModeGeometric
			o.GeometricFactor = 1
			return o
		}(),
		func() maintenance.RepackOptions {
			o := maintenance.DefaultRepackOptions()
			o.FilterToPrefix = filepath.Join(t.TempDir(), "filtered")
			return o
		}(),
		func() maintenance.RepackOptions {
			o := maintenance.DefaultRepackOptions()
			o.DryRun = true
			return o
		}(),
		func() maintenance.RepackOptions {
			o := maintenance.DefaultRepackOptions()
			o.Mode = maintenance.RewriteModeGeometric
			o.WriteBitmaps = true
			return o
		}(),
		func() maintenance.RepackOptions {
			o := maintenance.DefaultRepackOptions()
			o.PackLooseUnreachable = true
			o.CruftPacks = true
			return o
		}(),
		func() maintenance.RepackOptions {
			o := maintenance.DefaultRepackOptions()
			o.LoosenUnreachable = true
			o.LoosenExpire = gitdate.ExpiryCutoff{Kind: gitdate.ExpiryAll}
			o.RetireRedundant = false
			return o
		}(),
	}
	for i, bad := range badCases {
		if _, err := maintenance.Repack(ctx, tgt, bad); !errors.Is(err, maintenance.ErrInvalidOptions) {
			t.Fatalf("badCases[%d]: err = %v, want ErrInvalidOptions", i, err)
		}
	}

	// `tree:1` and non-cone `sparse:oid` fall back from path-walk with a notice (`REQ-maintenance-path-walk-filter`),
	// while cone `sparse:oid` and `blob:limit` preserve path-walk without a fallback notice.
	coneFilter, err := revision.ParseFilterSpec(ctx, object.SHA1, "sparse:oid="+coneBlob.ID().String(), revision.DefaultParseFilterOptions())
	if err != nil {
		t.Fatalf("ParseFilterSpec(cone): %v", err)
	}
	coneOpts := maintenance.DefaultRepackOptions()
	coneOpts.Mode = maintenance.RewriteModeAllIntoOne
	coneOpts.Writer.PathWalk = true
	coneOpts.Filter = coneFilter
	coneRec, err := maintenance.Repack(ctx, tgt, coneOpts)
	if err != nil {
		t.Fatalf("Repack(cone sparse:oid): %v", err)
	}
	if len(coneRec.Notices) != 0 {
		t.Fatalf("unexpected fallback notice for cone sparse:oid: %v", coneRec.Notices)
	}

	nonConeFilter, err := revision.ParseFilterSpec(ctx, object.SHA1, "sparse:oid="+nonConeBlob.ID().String(), revision.DefaultParseFilterOptions())
	if err != nil {
		t.Fatalf("ParseFilterSpec(nonCone): %v", err)
	}
	nonConeOpts := maintenance.DefaultRepackOptions()
	nonConeOpts.Mode = maintenance.RewriteModeAllIntoOne
	nonConeOpts.Writer.PathWalk = true
	nonConeOpts.Writer.MaxPackSize = 512 // < 1 MiB -> clamped to 1 MiB with notice!
	nonConeOpts.Filter = nonConeFilter
	nonConeRec, err := maintenance.Repack(ctx, tgt, nonConeOpts)
	if err != nil {
		t.Fatalf("Repack(non-cone sparse:oid): %v", err)
	}
	if len(nonConeRec.Notices) < 2 {
		t.Fatalf("expected clamp + path-walk fallback notices, got %v", nonConeRec.Notices)
	}

	// Bitmap output forces NameHashVersion=2 down to 1 with a notice (`REQ-maintenance-repack-search`),
	// and `CompressionLevel: 0` is honored cleanly without any companion boolean gate.
	bmOpts := maintenance.DefaultRepackOptions()
	bmOpts.Mode = maintenance.RewriteModeAllIntoOne
	bmOpts.RetireRedundant = true
	bmOpts.WriteBitmaps = true
	bmOpts.Writer.NameHashVersion = 2
	bmOpts.Writer.CompressionLevel = 0
	bmRec, err := maintenance.Repack(ctx, tgt, bmOpts)
	if err != nil {
		t.Fatalf("Repack(WriteBitmaps + NameHashVersion=2): %v", err)
	}
	if len(bmRec.Notices) == 0 || bmRec.PackBitmapResult == nil {
		t.Fatalf("expected name-hash fallback notice and PackBitmapResult, got notices=%v bm=%v", bmRec.Notices, bmRec.PackBitmapResult)
	}

	// `WriteMIDX: WriteMIDXSingle` with `Writer.WriteReverseIndex = false` and `WriteBitmaps = false`
	// honors `WriteReverseIndex = false` (no MIDX `.rev` sidecar written).
	noRevOpts := maintenance.DefaultRepackOptions()
	noRevOpts.Mode = maintenance.RewriteModeAllIntoOne
	noRevOpts.RetireRedundant = true
	noRevOpts.WriteMIDX = maintenance.WriteMIDXSingle
	noRevOpts.Writer.WriteReverseIndex = false
	noRevRec, err := maintenance.Repack(ctx, tgt, noRevOpts)
	if err != nil || noRevRec.MIDXResult == nil {
		t.Fatalf("Repack(WriteReverseIndex=false): (%+v, %v)", noRevRec, err)
	}
	for _, wp := range noRevRec.MIDXResult.WrittenPaths {
		if filepath.Ext(wp) == ".rev" {
			t.Fatalf("unexpected MIDX .rev written when Writer.WriteReverseIndex=false: %v", noRevRec.MIDXResult.WrittenPaths)
		}
	}
}

func TestLooseIncrementalGeometricMIDXGraphAndGCTasks(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-maintenance-graph-enable",
		"REQ-maintenance-gc",
		"REQ-maintenance-gc-repack",
		"REQ-maintenance-pack-garbage",
		"REQ-maintenance-collection",
		"REQ-maintenance-repack-safety",
		"REQ-maintenance-repack-options",
		"REQ-maintenance-repack-selection",
		"REQ-maintenance-repack-task",
		"REQ-maintenance-geometric-task",
		"REQ-maintenance-midx",
		"REQ-maintenance-loose-task",
		"REQ-maintenance-incremental-task",
		"REQ-maintenance-graph",
		"REQ-maintenance-recent-hook",
		"REQ-maintenance-repack-translation",
		"REQ-maintenance-repack-retirement",
		"REQ-maintenance-repack-alternates",
		"REQ-maintenance-excluded-options",
		"REQ-maintenance-task-guarantee",
	)
	ctx := context.Background()
	evalNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	repo, layout := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, false)
	tgt := mustForRepo(t, repo)

	b1 := mustPersistBlob(t, repo.RawObjects(), []byte("one"))
	b2 := mustPersistBlob(t, repo.RawObjects(), []byte("two"))
	b3 := mustPersistBlob(t, repo.RawObjects(), []byte("three"))
	tr := mustPersistTree(t, repo.RawObjects(),
		treeEntrySpec{Name: "1.txt", Mode: object.ModeRegular, Target: b1},
		treeEntrySpec{Name: "2.txt", Mode: object.ModeRegular, Target: b2},
	)
	c1 := mustPersistCommit(t, repo.RawObjects(), tr, nil, "c1\n", evalNow)
	mustSetDirectRef(t, repo.References(), "refs/heads/main", c1.ID())
	_ = b3 // unreferenced loose blob

	// 1. `LooseObjects` packs a batch while keeping newly packed loose copies until the next pass (`REQ-maintenance-loose-task`).
	lc, _ := object.UnwrapAs[maintenance.LooseCounter](repo.RawObjects())
	looseBefore, _, _ := lc.CountLooseUpTo(ctx, 0)
	loOpts := maintenance.DefaultLooseObjectsOptions()
	loOpts.BatchSize = 2
	loRec1, err := maintenance.LooseObjects(ctx, tgt, loOpts)
	if err != nil || len(loRec1.WrittenPacks) != 1 {
		t.Fatalf("LooseObjects pass 1: rec=%+v err=%v", loRec1, err)
	}
	looseAfter1, _, _ := lc.CountLooseUpTo(ctx, 0)
	if looseAfter1 != looseBefore {
		t.Fatalf("LooseObjects pass 1 retired newly packed loose copies too early: got %d, want %d", looseAfter1, looseBefore)
	}
	// Pass 2 retires the 2 loose objects covered by pass 1's pack!
	loRec2, err := maintenance.LooseObjects(ctx, tgt, loOpts)
	looseAfter2, _, _ := lc.CountLooseUpTo(ctx, 0)
	if err != nil || len(loRec2.Substeps) < 1 || loRec2.Substeps[0].Unchanged || looseAfter2 != looseBefore-2 {
		t.Fatalf("LooseObjects pass 2 expected 2 covered loose copies retired (count %d -> %d): rec=%+v err=%v", looseBefore, looseAfter2, loRec2, err)
	}

	// 2. `IncrementalRepack` with `MultiPackIndexEnabled=false` skips with notice; `true` writes MIDX and repacks (`REQ-maintenance-incremental-task`).
	incOff, err := maintenance.IncrementalRepack(ctx, tgt, maintenance.IncrementalRepackOptions{
		MultiPackIndexEnabled: false,
	})
	if err != nil || !incOff.Skipped || len(incOff.Notices) == 0 {
		t.Fatalf("IncrementalRepack(off) = (%+v, %v)", incOff, err)
	}
	incOn, err := maintenance.IncrementalRepack(ctx, tgt, maintenance.DefaultIncrementalRepackOptions())
	if err != nil || incOn.MIDXResult == nil {
		t.Fatalf("IncrementalRepack(on) = (%+v, %v)", incOn, err)
	}

	// 3. `RunMIDX` Verify and `GeometricRepack` (`REQ-maintenance-midx`, `REQ-maintenance-geometric-task`).
	midxVer, err := maintenance.RunMIDX(ctx, tgt, maintenance.MIDXTaskOptions{
		MIDXConfig: maintenance.MIDXConfig{Action: maintenance.MIDXActionVerify},
	})
	if err != nil || midxVer.MIDXVerifyReport == nil {
		t.Fatalf("RunMIDX(Verify) = (%+v, %v)", midxVer, err)
	}
	geoRec, err := maintenance.GeometricRepack(ctx, tgt, maintenance.DefaultGeometricRepackOptions(evalNow))
	if err != nil || geoRec.MIDXResult == nil {
		t.Fatalf("GeometricRepack = (%+v, %v)", geoRec, err)
	}

	// 4. `RunCommitGraph` respects `EnforceEnableGate` (`REQ-maintenance-graph-enable`).
	cgOff, err := maintenance.RunCommitGraph(ctx, tgt, maintenance.CommitGraphTaskOptions{
		Enabled:           false,
		EnforceEnableGate: true,
	})
	if err != nil || !cgOff.Unchanged || !cgOff.Skipped {
		t.Fatalf("RunCommitGraph(disabled) = (%+v, %v)", cgOff, err)
	}
	cgOn, err := maintenance.RunCommitGraph(ctx, tgt, maintenance.DefaultCommitGraphTaskOptions())
	if err != nil || cgOn.CommitGraphResult == nil {
		t.Fatalf("RunCommitGraph(enabled) = (%+v, %v)", cgOn, err)
	}

	// 5. `GC` cleans `tmp_pack_*` garbage without deleting an authoritative `.idx` whose `.pack` is missing
	// (`REQ-maintenance-pack-garbage`), and honors `RecentObjectsSource` (`REQ-maintenance-recent-hook`).
	packDir := filepath.Join(layout.ObjectsDir, "pack")
	staleTmp := filepath.Join(packDir, "tmp_pack_stale123")
	if err := os.WriteFile(staleTmp, []byte("garbage"), 0o644); err != nil {
		t.Fatalf("WriteFile(tmp_pack): %v", err)
	}
	keptRecent := mustPersistBlob(t, repo.RawObjects(), []byte("kept-by-recent-hook"))
	droppedOld := mustPersistBlob(t, repo.RawObjects(), []byte("dropped-old-blob"))
	oldTime := evalNow.Add(-30 * 24 * time.Hour)
	looseDroppedPath := filepath.Join(layout.ObjectsDir, droppedOld.ID().String()[:2], droppedOld.ID().String()[2:])
	_ = os.Chtimes(looseDroppedPath, oldTime, oldTime)

	// Invalid RerereCutoffs fail upfront in standalone GC ahead of ctx.Err() and without mutating storage.
	canceledGCCtx, cancelGC := context.WithCancel(ctx)
	cancelGC()
	badGCOpts := maintenance.DefaultGCOptions(evalNow)
	badGCOpts.RerereCutoffs = rerere.Cutoffs{Resolved: gitdate.ExpiryCutoff{Kind: gitdate.ExpiryKind(99)}}
	if _, err := maintenance.GC(canceledGCCtx, tgt, badGCOpts); !errors.Is(err, maintenance.ErrInvalidOptions) {
		t.Fatalf("GC(invalid RerereCutoffs, canceled) = %v, want ErrInvalidOptions", err)
	}
	if _, err := maintenance.GC(ctx, tgt, badGCOpts); !errors.Is(err, maintenance.ErrInvalidOptions) {
		t.Fatalf("GC(invalid RerereCutoffs, live) = %v, want ErrInvalidOptions", err)
	}
	if _, statErr := os.Stat(staleTmp); statErr != nil {
		t.Fatalf("GC(invalid RerereCutoffs) must not mutate storage (tmp_pack_* removed): %v", statErr)
	}

	gcOpts := maintenance.DefaultGCOptions(evalNow)
	gcOpts.CruftPacks = false // loosen/prune unreachable older than 2 weeks
	gcOpts.PruneExpire = gitdate.DaysAgoCutoff(evalNow, 14)
	gcOpts.RecentObjects = maintenance.RecentObjectsSourceFunc(func(context.Context) ([]object.ID, error) {
		return []object.ID{keptRecent.ID()}, nil
	})
	gcRec, err := maintenance.GC(ctx, tgt, gcOpts)
	if err != nil {
		t.Fatalf("GC: %v", err)
	}
	if _, statErr := os.Stat(staleTmp); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("GC left tmp_pack_* behind: %v", statErr)
	}
	if hasKept, hErr := repo.RawObjects().Has(ctx, keptRecent.ID()); hErr != nil || !hasKept {
		t.Fatalf("GC failed to retain object protected by RecentObjectsSource: has=%v err=%v", hasKept, hErr)
	}
	if hasDropped, hErr := repo.RawObjects().Has(ctx, droppedOld.ID()); hErr != nil || hasDropped {
		t.Fatalf("GC failed to collect expired unreachable loose object: has=%v err=%v (rec=%+v)", hasDropped, hErr, gcRec)
	}

	// 6. Promisor eviction preconditions (`REQ-maintenance-drop-filtered`, `REQ-maintenance-drop-dry-run`).
	evictFilter, err := revision.ParseFilterSpec(ctx, object.SHA1, "blob:limit=10", revision.DefaultParseFilterOptions())
	if err != nil {
		t.Fatalf("ParseFilterSpec(blob:limit=10): %v", err)
	}
	evictOpts := maintenance.DefaultRepackOptions()
	evictOpts.Mode = maintenance.RewriteModeAllIntoOne
	evictOpts.Filter = evictFilter
	evictOpts.DryRun = true
	if _, pErr := maintenance.EvictPromisor(ctx, tgt, evictOpts); !errors.Is(pErr, maintenance.ErrPreconditionFailed) {
		t.Fatalf("EvictPromisor without promisor remote err = %v, want ErrPreconditionFailed", pErr)
	}
}

func TestRepackPackLooseLoosenExpiryAndAlternatesScope(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	evalNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// 1. Standalone `PackLooseUnreachable` (`!KeepUnreachable`) packs ONLY unreachable loose objects
	// while leaving reachable loose objects loose!
	repo1, layout1 := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, false)
	tgt1 := mustForRepo(t, repo1)
	reachLoose := mustPersistBlob(t, repo1.RawObjects(), []byte("reachable-loose-stays-loose"))
	unreachLoose := mustPersistBlob(t, repo1.RawObjects(), []byte("unreachable-loose-gets-packed"))
	tr1 := mustPersistTree(t, repo1.RawObjects(), treeEntrySpec{Name: "r.txt", Mode: object.ModeRegular, Target: reachLoose})
	c1 := mustPersistCommit(t, repo1.RawObjects(), tr1, nil, "c1\n", evalNow)
	mustSetDirectRef(t, repo1.References(), "refs/heads/main", c1.ID())

	pluOpts := maintenance.DefaultRepackOptions()
	pluOpts.PackLooseUnreachable = true
	pluOpts.RetireRedundant = true
	pluRec, err := maintenance.Repack(ctx, tgt1, pluOpts)
	if err != nil || len(pluRec.WrittenPacks) != 1 {
		t.Fatalf("Repack(PackLooseUnreachable): (%+v, %v)", pluRec, err)
	}
	reachLoosePath := filepath.Join(layout1.ObjectsDir, reachLoose.ID().String()[:2], reachLoose.ID().String()[2:])
	unreachLoosePath := filepath.Join(layout1.ObjectsDir, unreachLoose.ID().String()[:2], unreachLoose.ID().String()[2:])
	if _, err := os.Stat(reachLoosePath); err != nil {
		t.Fatalf("expected reachable loose blob to remain loose after PackLooseUnreachable: %v", err)
	}
	if _, err := os.Stat(unreachLoosePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected unreachable loose blob to be packed and retired from loose: %v", err)
	}
	if hasUnreach, err := repo1.RawObjects().Has(ctx, unreachLoose.ID()); err != nil || !hasUnreach {
		t.Fatalf("unreachable object lost after PackLooseUnreachable: (%v, %v)", hasUnreach, err)
	}

	// 2. `LoosenUnreachable` without cutoff (`!HasLoosenExpire`), with `RetireRedundant: false`,
	// with `ExpiryNever`, and with `ExpiryAll`!
	loosenKeepOpts := maintenance.DefaultRepackOptions()
	loosenKeepOpts.Mode = maintenance.RewriteModeAllIntoOne
	loosenKeepOpts.LoosenUnreachable = true
	loosenKeepOpts.RetireRedundant = false
	loosenKeepRec, err := maintenance.Repack(ctx, tgt1, loosenKeepOpts)
	if err != nil || len(loosenKeepRec.LoosenedObjects) == 0 || len(loosenKeepRec.RemovedObjects) != 0 {
		t.Fatalf("Repack(LoosenUnreachable, !RetireRedundant): (%+v, %v)", loosenKeepRec, err)
	}
	if _, err := os.Stat(unreachLoosePath); err != nil {
		t.Fatalf("expected packed unreachable blob to be loosened back to loose storage: %v", err)
	}

	// Pack everything again, backdate `unreachLoose` by 60 days, and verify `GC(CruftPacks: false, PruneExpire: ExpiryNever)`
	// retains & loosens `unreachLoose` without deleting it!
	oldTime := evalNow.Add(-60 * 24 * time.Hour)
	_ = os.Chtimes(unreachLoosePath, oldTime, oldTime)
	_, err = maintenance.Repack(ctx, tgt1, maintenance.RepackOptions{
		RepackConfig: maintenance.RepackConfig{
			Mode:                 maintenance.RewriteModeAllIntoOne,
			KeepUnreachable:      true,
			PackLooseUnreachable: true,
			RetireRedundant:      true,
		},
		Writer: maintenance.DefaultPackWriterSettings(),
	})
	if err != nil {
		t.Fatalf("pack unreachable for ExpiryNever test: %v", err)
	}

	gcNever := maintenance.DefaultGCOptions(evalNow)
	gcNever.CruftPacks = false
	gcNever.PruneExpire = gitdate.ExpiryCutoff{Kind: gitdate.ExpiryNever}
	if _, err := maintenance.GC(ctx, tgt1, gcNever); err != nil {
		t.Fatalf("GC(CruftPacks=false, ExpiryNever): %v", err)
	}
	if hasUnreach, err := repo1.RawObjects().Has(ctx, unreachLoose.ID()); err != nil || !hasUnreach {
		t.Fatalf("GC(ExpiryNever) deleted unreachable object! (%v, %v)", hasUnreach, err)
	}

	// Now `GC(CruftPacks: false, PruneExpire: ExpiryAll)` deletes `unreachLoose` immediately!
	gcAll := maintenance.DefaultGCOptions(evalNow)
	gcAll.CruftPacks = false
	gcAll.PruneExpire = gitdate.ExpiryCutoff{Kind: gitdate.ExpiryAll}
	if _, err := maintenance.GC(ctx, tgt1, gcAll); err != nil {
		t.Fatalf("GC(CruftPacks=false, ExpiryAll): %v", err)
	}
	if hasUnreach, err := repo1.RawObjects().Has(ctx, unreachLoose.ID()); err != nil || hasUnreach {
		t.Fatalf("GC(ExpiryAll) failed to delete unreachable object: (%v, %v)", hasUnreach, err)
	}

	// 3. Alternates local-only vs non-local-only (`REQ-maintenance-repack-alternates`):
	// Lender holds `altBlob` and `altCommit` referencing BOTH `altBlob` (in lender) AND `borrowBlob` (stored ONLY in borrower)!
	lenderRepo, lenderLayout := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, true)
	altBlob := mustPersistBlob(t, lenderRepo.RawObjects(), []byte("lender-only-blob\n"))
	// Create `borrowBlob` in a borrower repo, and build `altTree` + `altCommit` in lender referencing `borrowBlob`!
	borrowDir := filepath.Join(t.TempDir(), "borrower")
	initBorrow, err := gitdir.Init(ctx, borrowDir, gitdir.DefaultInitOptions())
	if err != nil {
		t.Fatalf("Init(borrower): %v", err)
	}
	closeRepoStores(initBorrow)
	if err := os.WriteFile(filepath.Join(borrowDir, ".git", "objects", "info", "alternates"), []byte(lenderLayout.ObjectsDir+"\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(alternates): %v", err)
	}
	borrowRepo, borrowLayout := openRepoAt(t, borrowDir)
	borrowTgt := mustForRepo(t, borrowRepo)

	borrowBlob := mustPersistBlob(t, borrowRepo.RawObjects(), []byte("local-blob-reachable-via-alternate-commit\n"))
	borrowLoosePath := filepath.Join(borrowLayout.ObjectsDir, borrowBlob.ID().String()[:2], borrowBlob.ID().String()[2:])
	_ = os.Chtimes(borrowLoosePath, oldTime, oldTime)

	eAlt, _ := object.NewEntry("alt.txt", object.ModeRegular, altBlob)
	eBor, _ := object.NewEntry("bor.txt", object.ModeRegular, borrowBlob)
	altTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{eAlt, eBor})
	if err != nil {
		t.Fatalf("NewTree(altTree): %v", err)
	}
	if err := lenderRepo.RawObjects().Persist(ctx, altTree); err != nil {
		t.Fatalf("lender Persist(altTree): %v", err)
	}
	altCommit := mustPersistCommit(t, lenderRepo.RawObjects(), altTree, nil, "alt commit\n", evalNow)
	// Pack lender so lender has a pack.
	mustSetDirectRef(t, lenderRepo.References(), "refs/heads/main", altCommit.ID())
	if _, err := maintenance.Repack(ctx, mustForRepo(t, lenderRepo), maintenance.RepackOptions{
		RepackConfig: maintenance.RepackConfig{
			Mode:            maintenance.RewriteModeAllIntoOne,
			RetireRedundant: true,
		},
		Writer: maintenance.DefaultPackWriterSettings(),
	}); err != nil {
		t.Fatalf("lender Repack: %v", err)
	}
	// Re-open borrower so its alternate pack store sees lender's new pack.
	closeRepoStores(borrowRepo)
	borrowRepo, borrowLayout = openRepoAt(t, borrowDir)
	borrowTgt = mustForRepo(t, borrowRepo)
	mustSetDirectRef(t, borrowRepo.References(), "refs/heads/main", altCommit.ID())

	// 3a. `Repack` with default `RewriteModeLooseIntoOne` (`LocalOnly: false`) packs `borrowBlob` WITHOUT importing `altBlob`!
	looseRepRec, err := maintenance.Repack(ctx, borrowTgt, maintenance.DefaultRepackOptions())
	if err != nil {
		t.Fatalf("Repack(LooseIntoOne on borrower): %v", err)
	}
	for _, sub := range looseRepRec.Substeps {
		if sub.Reason == "imported reachable alternate-only objects into local packs" {
			t.Fatalf("LooseIntoOne must not import alternate objects: %+v", looseRepRec)
		}
	}

	// 3b. `GC` (`LocalOnly: true` internally) protects `borrowBlob` (reachable through `altCommit`/`altTree` in lender!)
	// while copying ZERO lender objects (`altBlob`, `altTree`, `altCommit`) into `borrower/objects/pack`!
	if _, err := maintenance.GC(ctx, borrowTgt, maintenance.DefaultGCOptions(evalNow)); err != nil {
		t.Fatalf("GC on borrower: %v", err)
	}
	insp, _ := object.UnwrapAs[*gitdir.ObjectStore](borrowRepo.RawObjects())
	localInv, err := insp.InspectPackInventory(ctx, false)
	if err != nil || len(localInv) != 1 || localInv[0].Candidate.ObjectCount != 1 {
		t.Fatalf("expected borrower local pack to contain ONLY the 1 local object (not lender objects), got (%+v, %v)", localInv, err)
	}

	// 3c. Explicit `Repack{Mode: RewriteModeAllIntoOne, LocalOnly: false, RetireRedundant: true}` with `blob:none` + `FilterToPrefix`
	// imports `altCommit` and `altTree` locally and exports blobs to `FilterToPrefix`, leaving 2 non-blob objects locally!
	blobNone, err := revision.ParseFilterSpec(ctx, object.SHA1, "blob:none", revision.DefaultParseFilterOptions())
	if err != nil {
		t.Fatalf("ParseFilterSpec(blob:none): %v", err)
	}
	filterPrefix := filepath.Join(t.TempDir(), "ext-filtered", "pack")
	if err := os.MkdirAll(filepath.Dir(filterPrefix), 0o755); err != nil {
		t.Fatalf("MkdirAll(ext-filtered): %v", err)
	}
	importRec, err := maintenance.Repack(ctx, borrowTgt, maintenance.RepackOptions{
		RepackConfig: maintenance.RepackConfig{
			Mode:            maintenance.RewriteModeAllIntoOne,
			RetireRedundant: true,
			LocalOnly:       false,
			Filter:          blobNone,
			FilterToPrefix:  filterPrefix,
		},
		Writer: maintenance.DefaultPackWriterSettings(),
	})
	if err != nil || len(importRec.ExportedPacks) == 0 {
		t.Fatalf("Repack(AllIntoOne, !LocalOnly, blob:none, FilterToPrefix): (%+v, %v)", importRec, err)
	}
	localInvAfterImport, err := insp.InspectPackInventory(ctx, false)
	if err != nil || len(localInvAfterImport) != 2 {
		t.Fatalf("expected 2 local packs (main commit+tree pack + retained local blob pack), got (%+v, %v)", localInvAfterImport, err)
	}
	var mainCount, retainedFilteredCount uint64
	for _, entry := range localInvAfterImport {
		if entry.Candidate.Cruft {
			retainedFilteredCount += entry.Candidate.ObjectCount
		} else {
			mainCount += entry.Candidate.ObjectCount
		}
	}
	if mainCount != 2 || retainedFilteredCount != 1 {
		t.Fatalf("mainCount=%d (want 2: altCommit+altTree), retainedFilteredCount=%d (want 1: pre-existing local borrowBlob only, not altBlob); inv=%+v",
			mainCount, retainedFilteredCount, localInvAfterImport)
	}

	// 3d. Non-local-only `AllIntoOne` `Repack` with alternates + `.keep` pack + `WriteBitmaps: true, WriteMIDX: WriteMIDXNone, CopyKeptObjects: true`
	// writes a single consolidated pack + `.bitmap` without transient import packs in `WrittenPacks`/`RetiredPacks`,
	// and upfront option validation rejects invalid `BitmapOptions` / `Writer` / `AggressiveWindow` before mutating storage!
	borrowDir2 := filepath.Join(t.TempDir(), "borrower2")
	initBorrow2, err := gitdir.Init(ctx, borrowDir2, gitdir.DefaultInitOptions())
	if err != nil {
		t.Fatalf("Init(borrower2): %v", err)
	}
	closeRepoStores(initBorrow2)
	if err := os.WriteFile(filepath.Join(borrowDir2, ".git", "objects", "info", "alternates"), []byte(lenderLayout.ObjectsDir+"\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(alternates2): %v", err)
	}
	borrowRepo2, borrowLayout2 := openRepoAt(t, borrowDir2)
	borrowTgt2 := mustForRepo(t, borrowRepo2)
	_ = mustPersistBlob(t, borrowRepo2.RawObjects(), []byte("borrow2-local-kept-blob\n"))
	mustSetDirectRef(t, borrowRepo2.References(), "refs/heads/main", altCommit.ID())
	// Pack the local blob locally and mark that pack `.keep`.
	seedRec, err := maintenance.Repack(ctx, borrowTgt2, maintenance.RepackOptions{
		RepackConfig: maintenance.RepackConfig{
			Mode:                 maintenance.RewriteModeAllIntoOne,
			KeepUnreachable:      true,
			PackLooseUnreachable: true,
			LocalOnly:            true,
			RetireRedundant:      true,
		},
		Writer: maintenance.DefaultPackWriterSettings(),
	})
	if err != nil {
		t.Fatalf("seed local pack: %v", err)
	}
	insp2, _ := object.UnwrapAs[*gitdir.ObjectStore](borrowRepo2.RawObjects())
	seedInv, _ := insp2.InspectPackInventory(ctx, false)
	if len(seedInv) == 0 {
		t.Fatalf("expected 1 seeded local pack, got 0 (seedRec=%+v)", seedRec)
	}
	keepStem := seedInv[0].Candidate.Stem
	if err := os.WriteFile(filepath.Join(borrowLayout2.ObjectsDir, "pack", keepStem+".keep"), []byte("keep\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(.keep): %v", err)
	}

	// Upfront validation: invalid `BitmapOptions` fails BEFORE importing or rewriting packs!
	badBMRep := maintenance.DefaultRepackOptions()
	badBMRep.Mode = maintenance.RewriteModeAllIntoOne
	badBMRep.RetireRedundant = true
	badBMRep.CopyKeptObjects = true
	badBMRep.WriteBitmaps = true
	badBMRep.BitmapOptions = bitmap.WriteOptions{Selection: bitmap.SelectionMode(99)}
	if _, err := maintenance.Repack(ctx, borrowTgt2, badBMRep); err == nil {
		t.Fatal("expected Repack with invalid BitmapOptions to fail upfront before pack rewrite")
	}
	afterBadInv, _ := insp2.InspectPackInventory(ctx, false)
	if len(afterBadInv) != 1 || afterBadInv[0].Candidate.Stem != keepStem {
		t.Fatalf("invalid BitmapOptions mutated packs before failing: %+v", afterBadInv)
	}

	// Valid `WriteBitmaps: true, WriteMIDX: WriteMIDXNone, CopyKeptObjects: true` succeeds cleanly!
	goodBMRep := maintenance.DefaultRepackOptions()
	goodBMRep.Mode = maintenance.RewriteModeAllIntoOne
	goodBMRep.RetireRedundant = true
	goodBMRep.CopyKeptObjects = true
	goodBMRep.WriteBitmaps = true
	bmRec2, err := maintenance.Repack(ctx, borrowTgt2, goodBMRep)
	if err != nil || bmRec2.PackBitmapResult == nil || len(bmRec2.WrittenPacks) != 1 || len(bmRec2.RetiredPacks) != 0 {
		t.Fatalf("Repack(AllIntoOne, alternates, .keep, CopyKeptObjects, WriteBitmaps): rec=%+v err=%v", bmRec2, err)
	}

	// Upfront validation on `LooseObjects` (negative writer Window) and `GC` (negative `AggressiveWindow`):
	badLooseOpts := maintenance.DefaultLooseObjectsOptions()
	badLooseOpts.Writer.Window = -1
	if _, err := maintenance.LooseObjects(ctx, borrowTgt2, badLooseOpts); !errors.Is(err, maintenance.ErrInvalidOptions) {
		t.Fatalf("LooseObjects(Window=-1) = %v, want ErrInvalidOptions", err)
	}
	badGCOpts := maintenance.DefaultGCOptions(evalNow)
	badGCOpts.Aggressive = true
	badGCOpts.AggressiveWindow = -1
	if _, err := maintenance.GC(ctx, borrowTgt2, badGCOpts); !errors.Is(err, maintenance.ErrInvalidOptions) {
		t.Fatalf("GC(AggressiveWindow=-1) = %v, want ErrInvalidOptions", err)
	}
}

func TestComputeIncrementalRepackBudgetProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-maintenance-incremental-task",
	)

	if got := maintenance.ComputeIncrementalRepackBudget(nil); got != 1 {
		t.Fatalf("budget(0 packs) = %d, want 1", got)
	}
	if got := maintenance.ComputeIncrementalRepackBudget([]maintenance.PackInventoryEntry{{
		Candidate: repack.PackCandidate{PackBytes: 5000},
	}}); got != 1 {
		t.Fatalf("budget(1 pack) = %d, want 1", got)
	}
	// Values exceeding 32-bit signed max are preserved cleanly; math.MaxUint64 saturates without wrapping.
	const bigPack uint64 = 5_000_000_000
	if got := maintenance.ComputeIncrementalRepackBudget([]maintenance.PackInventoryEntry{
		{Candidate: repack.PackCandidate{PackBytes: bigPack + 100}},
		{Candidate: repack.PackCandidate{PackBytes: bigPack}},
	}); got != bigPack+1 {
		t.Fatalf("budget(5GB packs) = %d, want %d", got, bigPack+1)
	}
	if got := maintenance.ComputeIncrementalRepackBudget([]maintenance.PackInventoryEntry{
		{Candidate: repack.PackCandidate{PackBytes: math.MaxUint64}},
		{Candidate: repack.PackCandidate{PackBytes: math.MaxUint64}},
	}); got != math.MaxUint64 {
		t.Fatalf("budget(MaxUint64 packs) = %d, want math.MaxUint64", got)
	}

	rapid.Check(t, func(rt *rapid.T) {
		sizes := rapid.SliceOfN(rapid.Uint64Range(0, 10_000_000_000), 2, 12).Draw(rt, "sizes")
		inv := make([]maintenance.PackInventoryEntry, len(sizes))
		for i, sz := range sizes {
			inv[i] = maintenance.PackInventoryEntry{
				Local:     i%2 == 0,
				Candidate: repack.PackCandidate{PackBytes: sz, Keep: i%3 == 0, Cruft: i%5 == 0},
			}
		}
		got := maintenance.ComputeIncrementalRepackBudget(inv)

		sorted := slices.Clone(sizes)
		slices.Sort(sorted)
		secondLargest := sorted[len(sorted)-2]
		want := secondLargest + 1
		if got != want {
			rt.Fatalf("sizes=%v: got budget %d, want %d", sizes, got, want)
		}
	})

	// Verify IncrementalRepack forwards full 64-bit budget by default and clamps to positive MaxBudgetBytes.
	stub := &recordingBudgetObjectStore{
		inv: []maintenance.PackInventoryEntry{
			{Local: true, Candidate: repack.PackCandidate{Stem: "pack-a", PackBytes: 5_000_000_000}},
			{Local: true, Candidate: repack.PackCandidate{Stem: "pack-b", PackBytes: 3_000_000_000}},
		},
	}
	stubTgt := mustForStores(t, stub, nil, object.SHA1)
	if _, err := maintenance.IncrementalRepack(context.Background(), stubTgt, maintenance.DefaultIncrementalRepackOptions()); err != nil {
		t.Fatalf("IncrementalRepack(uncapped): %v", err)
	}
	if stub.lastBudget != 3_000_000_001 {
		t.Fatalf("uncapped budget = %d, want 3000000001", stub.lastBudget)
	}
	cappedOpts := maintenance.DefaultIncrementalRepackOptions()
	cappedOpts.MaxBudgetBytes = 1024
	if _, err := maintenance.IncrementalRepack(context.Background(), stubTgt, cappedOpts); err != nil {
		t.Fatalf("IncrementalRepack(capped): %v", err)
	}
	if stub.lastBudget != 1024 {
		t.Fatalf("capped budget = %d, want 1024", stub.lastBudget)
	}
}

type recordingBudgetObjectStore struct {
	inv        []maintenance.PackInventoryEntry
	lastBudget uint64
}

func (*recordingBudgetObjectStore) Object(context.Context, object.ID) (object.Object, error) {
	return nil, object.ErrNotFound
}

func (s *recordingBudgetObjectStore) InspectPackInventory(context.Context, bool) ([]maintenance.PackInventoryEntry, error) {
	return s.inv, nil
}

func (*recordingBudgetObjectStore) WriteMIDX(context.Context, midx.CandidateWriteOptions) (midx.CandidateWriteResult, error) {
	return midx.CandidateWriteResult{Unchanged: true}, nil
}

func (*recordingBudgetObjectStore) WriteMIDXHeld(context.Context, midx.CandidateWriteOptions, gc.MaintenanceHold) (midx.CandidateWriteResult, error) {
	return midx.CandidateWriteResult{Unchanged: true}, nil
}

func (*recordingBudgetObjectStore) RetireMIDXHeld(context.Context, time.Duration, gc.MaintenanceHold) ([]string, error) {
	return nil, nil
}

func (*recordingBudgetObjectStore) VerifyMIDX(context.Context) (object.VerifyReport, error) {
	return object.VerifyReport{}, nil
}

func (*recordingBudgetObjectStore) ExpireMIDX(context.Context, repack.RemovalRoundOptions) (repack.MIDXExpireResult, error) {
	return repack.MIDXExpireResult{}, nil
}

func (s *recordingBudgetObjectStore) RepackMIDXBatch(_ context.Context, budgetBytes uint64, _ repack.RemovalRoundOptions) (repack.MIDXRepackResult, error) {
	s.lastBudget = budgetBytes
	return repack.MIDXRepackResult{Unchanged: true}, nil
}

func TestPruneOptionsExpireToExclusionsAndPromisorEviction(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-maintenance-prune-options",
		"REQ-maintenance-expire-to",
		"REQ-maintenance-keep-choice",
		"REQ-maintenance-big-pack-count",
		"REQ-maintenance-exclusion",
		"REQ-maintenance-drop-filtered",
		"REQ-maintenance-drop-dry-run",
	)
	ctx := context.Background()
	evalNow := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)

	// 1. Standalone `maintenance.Prune`: upfront `AdditionalRoots` validation, transitive closure
	// retention via `AdditionalRoots`, and `ExpireToPrefix` external export (`REQ-maintenance-prune-options`,
	// `REQ-maintenance-expire-to`).
	pruneRepo, _ := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, false)
	pruneTgt := mustForRepo(t, pruneRepo)
	mainBlob := mustPersistBlob(t, pruneRepo.RawObjects(), []byte("main\n"))
	mainTree := mustPersistTree(t, pruneRepo.RawObjects(), treeEntrySpec{Name: "m.txt", Mode: object.ModeRegular, Target: mainBlob})
	mainCommit := mustPersistCommit(t, pruneRepo.RawObjects(), mainTree, nil, "main\n", evalNow)
	mustSetDirectRef(t, pruneRepo.References(), "refs/heads/main", mainCommit.ID())

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	pNull := maintenance.DefaultPruneOptions(evalNow)
	pNull.AdditionalRoots = []object.ID{{}}
	if _, err := maintenance.Prune(cancelledCtx, pruneTgt, pNull); !errors.Is(err, maintenance.ErrInvalidOptions) {
		t.Fatalf("Prune(null AdditionalRoot, cancelledCtx) err = %v, want ErrInvalidOptions", err)
	}
	sha256Blob, err := object.NewBlob(ctx, object.SHA256, object.NewStringContent("wrong-format"))
	if err != nil {
		t.Fatalf("NewBlob(SHA256): %v", err)
	}
	pWrongFmt := maintenance.DefaultPruneOptions(evalNow)
	pWrongFmt.AdditionalRoots = []object.ID{sha256Blob.ID()}
	if _, err := maintenance.Prune(cancelledCtx, pruneTgt, pWrongFmt); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("Prune(SHA256 AdditionalRoot, cancelledCtx) err = %v, want object.ErrFormatMismatch", err)
	}

	extraBlob := mustPersistBlob(t, pruneRepo.RawObjects(), []byte("protected-via-extra-tree\n"))
	extraTree := mustPersistTree(t, pruneRepo.RawObjects(), treeEntrySpec{Name: "e.txt", Mode: object.ModeRegular, Target: extraBlob})
	expiredLoose := mustPersistBlob(t, pruneRepo.RawObjects(), []byte("expired-loose-to-export\n"))

	expirePrefix1 := filepath.Join(t.TempDir(), "prune-expired", "pack")
	if err := os.MkdirAll(filepath.Dir(expirePrefix1), 0o755); err != nil {
		t.Fatalf("MkdirAll(prune-expired): %v", err)
	}
	pOpts := maintenance.DefaultPruneOptions(evalNow)
	pOpts.AdditionalRoots = []object.ID{extraTree.ID()}
	pOpts.ExpireToPrefix = expirePrefix1
	pRec, err := maintenance.Prune(ctx, pruneTgt, pOpts)
	if err != nil || len(pRec.ExportedPacks) == 0 {
		t.Fatalf("Prune(AdditionalRoots + ExpireToPrefix) = (%+v, %v)", pRec, err)
	}
	if hasExtraBlob, hErr := pruneRepo.RawObjects().Has(ctx, extraBlob.ID()); hErr != nil || !hasExtraBlob {
		t.Fatalf("Prune failed to retain transitive closure of AdditionalRoots: has=%v err=%v", hasExtraBlob, hErr)
	}
	if hasExpired, hErr := pruneRepo.RawObjects().Has(ctx, expiredLoose.ID()); hErr != nil || hasExpired {
		t.Fatalf("Prune left expired unreachable loose object in local store: has=%v err=%v", hasExpired, hErr)
	}

	// 2. Cruft `Repack` with `ExpireToPrefix`: `RetireRedundant: false` retains unreachable objects
	// without exporting (`len(ExportedPacks) == 0`), whereas `RetireRedundant: true` + `CruftExpire: ExpiryAll`
	// exports expired unreachable objects to `ExpireToPrefix` (`REQ-maintenance-expire-to`).
	cruftUnreach := mustPersistBlob(t, pruneRepo.RawObjects(), []byte("cruft-unreach-for-export\n"))
	expirePrefix2 := filepath.Join(t.TempDir(), "cruft-expired", "pack")
	if err := os.MkdirAll(filepath.Dir(expirePrefix2), 0o755); err != nil {
		t.Fatalf("MkdirAll(cruft-expired): %v", err)
	}
	cruftNoRetire := maintenance.DefaultRepackOptions()
	cruftNoRetire.Mode = maintenance.RewriteModeAllIntoOne
	cruftNoRetire.CruftPacks = true
	cruftNoRetire.RetireRedundant = false
	cruftNoRetire.CruftExpire = gitdate.ExpiryCutoff{Kind: gitdate.ExpiryAll}
	cruftNoRetire.ExpireToPrefix = expirePrefix2
	noRetireRec, err := maintenance.Repack(ctx, pruneTgt, cruftNoRetire)
	if err != nil || len(noRetireRec.ExportedPacks) != 0 {
		t.Fatalf("Repack(CruftPacks, !RetireRedundant, ExpireToPrefix) must retain all without exporting: (%+v, %v)", noRetireRec, err)
	}
	if hasUnreach, hErr := pruneRepo.RawObjects().Has(ctx, cruftUnreach.ID()); hErr != nil || !hasUnreach {
		t.Fatalf("Repack(!RetireRedundant) lost unreachable object: has=%v err=%v", hasUnreach, hErr)
	}

	cruftRetire := cruftNoRetire
	cruftRetire.RetireRedundant = true
	retireRec, err := maintenance.Repack(ctx, pruneTgt, cruftRetire)
	if err != nil || len(retireRec.ExportedPacks) == 0 {
		t.Fatalf("Repack(CruftPacks, RetireRedundant, ExpiryAll, ExpireToPrefix) expected ExportedPacks: (%+v, %v)", retireRec, err)
	}
	if hasUnreach, hErr := pruneRepo.RawObjects().Has(ctx, cruftUnreach.ID()); hErr != nil || hasUnreach {
		t.Fatalf("Repack(CruftPacks, RetireRedundant, ExpiryAll) left expired cruft object locally: has=%v err=%v", hasUnreach, hErr)
	}

	// 3. `selectPackExclusions` via `Repack` and `GC` (`REQ-maintenance-keep-choice`,
	// `REQ-maintenance-big-pack-count`, `REQ-maintenance-exclusion`).
	exRepo, _ := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, false)
	exTgt := mustForRepo(t, exRepo)
	exSmall := mustPersistBlob(t, exRepo.RawObjects(), []byte("small-1\n"))
	exTr1 := mustPersistTree(t, exRepo.RawObjects(), treeEntrySpec{Name: "1.txt", Mode: object.ModeRegular, Target: exSmall})
	exC1 := mustPersistCommit(t, exRepo.RawObjects(), exTr1, nil, "c1\n", evalNow)
	mustSetDirectRef(t, exRepo.References(), "refs/heads/main", exC1.ID())
	if _, err := maintenance.Repack(ctx, exTgt, maintenance.DefaultRepackOptions()); err != nil {
		t.Fatalf("pack 1: %v", err)
	}
	exMed := mustPersistBlob(t, exRepo.RawObjects(), bytes.Repeat([]byte("m1234567"), 64))
	exTr2 := mustPersistTree(t, exRepo.RawObjects(),
		treeEntrySpec{Name: "1.txt", Mode: object.ModeRegular, Target: exSmall},
		treeEntrySpec{Name: "2.txt", Mode: object.ModeRegular, Target: exMed},
	)
	exC2 := mustPersistCommit(t, exRepo.RawObjects(), exTr2, []object.Commit{exC1}, "c2\n", evalNow.Add(time.Minute))
	mustSetDirectRef(t, exRepo.References(), "refs/heads/main", exC2.ID())
	if _, err := maintenance.Repack(ctx, exTgt, maintenance.DefaultRepackOptions()); err != nil {
		t.Fatalf("pack 2: %v", err)
	}
	exBig := mustPersistBlob(t, exRepo.RawObjects(), bytes.Repeat([]byte("B9876543210fedcba"), 256))
	exTr3 := mustPersistTree(t, exRepo.RawObjects(),
		treeEntrySpec{Name: "1.txt", Mode: object.ModeRegular, Target: exSmall},
		treeEntrySpec{Name: "2.txt", Mode: object.ModeRegular, Target: exMed},
		treeEntrySpec{Name: "3.txt", Mode: object.ModeRegular, Target: exBig},
	)
	exC3 := mustPersistCommit(t, exRepo.RawObjects(), exTr3, []object.Commit{exC2}, "c3\n", evalNow.Add(2*time.Minute))
	mustSetDirectRef(t, exRepo.References(), "refs/heads/main", exC3.ID())
	if _, err := maintenance.Repack(ctx, exTgt, maintenance.DefaultRepackOptions()); err != nil {
		t.Fatalf("pack 3: %v", err)
	}

	exInsp, _ := object.UnwrapAs[*gitdir.ObjectStore](exRepo.RawObjects())
	inv3, err := exInsp.InspectPackInventory(ctx, false)
	if err != nil || len(inv3) != 3 {
		t.Fatalf("expected 3 local packs before exclusion tests, got (%+v, %v)", inv3, err)
	}
	slices.SortFunc(inv3, func(a, b gitdir.PackInventoryEntry) int {
		if a.Candidate.PackBytes < b.Candidate.PackBytes {
			return -1
		}
		if a.Candidate.PackBytes > b.Candidate.PackBytes {
			return 1
		}
		return strings.Compare(a.Candidate.Stem, b.Candidate.Stem)
	})
	smallestStem := inv3[0].Candidate.Stem
	largestStem := inv3[2].Candidate.Stem

	// 3a. `KeepPackLargest` + `ExcludedPacks: [smallestStem]` excludes and retains both `smallestStem` and `largestStem`!
	kpLargest := maintenance.DefaultRepackOptions()
	kpLargest.Mode = maintenance.RewriteModeAllIntoOne
	kpLargest.RetireRedundant = true
	kpLargest.KeepPackMode = maintenance.KeepPackLargest
	kpLargest.ExcludedPacks = []string{smallestStem + ".pack"}
	kpRec, err := maintenance.Repack(ctx, exTgt, kpLargest)
	if err != nil || !slices.Contains(kpRec.ExcludedPacks, smallestStem) || !slices.Contains(kpRec.ExcludedPacks, largestStem) {
		t.Fatalf("Repack(KeepPackLargest + ExcludedPacks) ExcludedPacks = %v (err=%v), want %s and %s", kpRec.ExcludedPacks, err, smallestStem, largestStem)
	}

	// 3b. `GC{Auto: true}` with `BigPackThreshold: 1` and `GCAutoPackLimit: 2` on >= 2 packs above threshold
	// triggers the `len(byThresh) >= GCAutoPackLimit` fallback so ONLY the single largest pack is retained,
	// consolidating the other packs!
	gcAutoFallback := maintenance.DefaultGCOptions(evalNow)
	gcAutoFallback.Auto = true
	gcAutoFallback.BigPackThreshold = 1
	gcAutoFallback.GCAutoPackLimit = 2
	gcAutoRec, err := maintenance.GC(ctx, exTgt, gcAutoFallback)
	if err != nil {
		t.Fatalf("GC(Auto=true, BigPackThreshold=1, GCAutoPackLimit=2): %v", err)
	}
	invAfterAuto, _ := exInsp.InspectPackInventory(ctx, false)
	if len(invAfterAuto) != 2 {
		t.Fatalf("expected GC Auto fallback to keep 1 largest pack + consolidate remaining into 1 pack (=2 total), got %+v (gcRec=%+v)", invAfterAuto, gcAutoRec)
	}

	// 3c. `KeepPackDisableThreshold` ignores `BigPackThreshold: 1` and consolidates all non-`.keep` packs into 1!
	kpDisable := maintenance.DefaultRepackOptions()
	kpDisable.Mode = maintenance.RewriteModeAllIntoOne
	kpDisable.RetireRedundant = true
	kpDisable.BigPackThreshold = 1
	kpDisable.KeepPackMode = maintenance.KeepPackDisableThreshold
	if _, err := maintenance.Repack(ctx, exTgt, kpDisable); err != nil {
		t.Fatalf("Repack(KeepPackDisableThreshold): %v", err)
	}
	invAfterDisable, _ := exInsp.InspectPackInventory(ctx, false)
	if len(invAfterDisable) != 1 {
		t.Fatalf("expected KeepPackDisableThreshold to consolidate all packs into 1, got %+v", invAfterDisable)
	}

	// 4. `EvictPromisor` on a promisor-configured repository (`REQ-maintenance-drop-filtered`,
	// `REQ-maintenance-drop-dry-run`): in-progress operation refusal, index-staged blob refusal,
	// `DryRun: true`, and real promisor blob eviction (both `blob:limit=16` and `blob:limit=0`)!
	promRoot := t.TempDir()
	initPromRepo, err := gitdir.Init(ctx, promRoot, gitdir.DefaultInitOptions())
	if err != nil {
		t.Fatalf("Init(promRepo): %v", err)
	}
	smallProm := mustPersistBlob(t, initPromRepo.RawObjects(), []byte("tiny"))
	largeProm := mustPersistBlob(t, initPromRepo.RawObjects(), bytes.Repeat([]byte("P"), 128))
	promTree := mustPersistTree(t, initPromRepo.RawObjects(),
		treeEntrySpec{Name: "small.txt", Mode: object.ModeRegular, Target: smallProm},
		treeEntrySpec{Name: "large.bin", Mode: object.ModeRegular, Target: largeProm},
	)
	promCommit := mustPersistCommit(t, initPromRepo.RawObjects(), promTree, nil, "promisor commit\n", evalNow)
	mustSetDirectRef(t, initPromRepo.References(), "refs/heads/main", promCommit.ID())
	if _, err := maintenance.Repack(ctx, mustForRepo(t, initPromRepo), maintenance.RepackOptions{
		RepackConfig: maintenance.RepackConfig{
			Mode:            maintenance.RewriteModeAllIntoOne,
			RetireRedundant: true,
		},
		Writer: maintenance.DefaultPackWriterSettings(),
	}); err != nil {
		t.Fatalf("seed promisor pack: %v", err)
	}
	promReg, _ := gitdir.RegistryOf(initPromRepo)
	promLayout := promReg.Layout()
	closeRepoStores(initPromRepo)

	promPacks, _ := filepath.Glob(filepath.Join(promLayout.ObjectsDir, "pack", "pack-*.pack"))
	if len(promPacks) != 1 {
		t.Fatalf("expected 1 pack in promRepo, got %v", promPacks)
	}
	if err := os.WriteFile(strings.TrimSuffix(promPacks[0], ".pack")+".promisor", nil, 0o644); err != nil {
		t.Fatalf("WriteFile(.promisor): %v", err)
	}

	promOpenOpts := gitdir.DefaultOpenOptions()
	promOpenOpts.Resolve = gitdir.ResolveOptions{}
	promOpenOpts.Objects.PIDLock = lockfile.PIDLockOptions{PID: os.Getpid()}
	promOpenOpts.Objects.PromisorConfigured = true
	promOpenOpts.References.Files.CompanionPID = os.Getpid()
	promOpenOpts.References.Reftable.CompanionPID = os.Getpid()
	promRepo, err := promLayout.Open(ctx, promOpenOpts)
	if err != nil {
		t.Fatalf("promLayout.Open: %v", err)
	}
	defer closeRepoStores(promRepo)
	promTgt := mustForRepo(t, promRepo)

	limit16, err := revision.ParseFilterSpec(ctx, object.SHA1, "blob:limit=16", revision.DefaultParseFilterOptions())
	if err != nil {
		t.Fatalf("ParseFilterSpec(blob:limit=16): %v", err)
	}
	baseEvict := maintenance.DefaultRepackOptions()
	baseEvict.Mode = maintenance.RewriteModeAllIntoOne
	baseEvict.RetireRedundant = true
	baseEvict.Filter = limit16

	// 4a. In-progress `MERGE_HEAD` (`OpMerge`) refuses `EvictPromisor` with `ErrPreconditionFailed`!
	mergeHeadPath := filepath.Join(promLayout.GitDir, "MERGE_HEAD")
	if err := os.WriteFile(mergeHeadPath, []byte(promCommit.ID().String()+"\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(MERGE_HEAD): %v", err)
	}
	if _, err := maintenance.EvictPromisor(ctx, promTgt, baseEvict); !errors.Is(err, maintenance.ErrPreconditionFailed) {
		t.Fatalf("EvictPromisor(MERGE_HEAD active) err = %v, want ErrPreconditionFailed", err)
	}
	_ = os.Remove(mergeHeadPath)

	// 4b. Index-staged evictable blob refuses `EvictPromisor` with `ErrPreconditionFailed`!
	promWT, err := promRepo.Worktree(ctx)
	if err != nil {
		t.Fatalf("promRepo.Worktree: %v", err)
	}
	stagedIdx := index.New(object.SHA1)
	if err := stagedIdx.Set(index.Entry{Path: "large.bin", Mode: object.ModeRegular, Stage: index.StageMerged, ID: largeProm.ID()}); err != nil {
		t.Fatalf("stagedIdx.Set: %v", err)
	}
	baseSnap, err := promWT.IndexStore().ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex: %v", err)
	}
	if _, err := promWT.IndexStore().ReplaceIndex(ctx, baseSnap, stagedIdx); err != nil {
		t.Fatalf("ReplaceIndex(staged): %v", err)
	}
	if _, err := maintenance.EvictPromisor(ctx, promTgt, baseEvict); !errors.Is(err, maintenance.ErrPreconditionFailed) {
		t.Fatalf("EvictPromisor(index-referenced largeProm) err = %v, want ErrPreconditionFailed", err)
	}
	emptySnap, err := promWT.IndexStore().ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex(2): %v", err)
	}
	if _, err := promWT.IndexStore().ReplaceIndex(ctx, emptySnap, index.New(object.SHA1)); err != nil {
		t.Fatalf("ReplaceIndex(clear): %v", err)
	}

	// 4c. `DryRun: true` reports `[largeProm.ID()]` without evicting `largeProm`!
	dryEvict := baseEvict
	dryEvict.DryRun = true
	dryRec, err := maintenance.EvictPromisor(ctx, promTgt, dryEvict)
	if err != nil || !dryRec.Unchanged || !slices.Equal(dryRec.PromisorDryRunIDs, []object.ID{largeProm.ID()}) {
		t.Fatalf("EvictPromisor(DryRun=true) = (%+v, %v), want PromisorDryRunIDs=[%s]", dryRec, err, largeProm.ID())
	}
	if hasLarge, hErr := promRepo.RawObjects().Has(ctx, largeProm.ID()); hErr != nil || !hasLarge {
		t.Fatalf("DryRun EvictPromisor deleted largeProm: has=%v err=%v", hasLarge, hErr)
	}

	// 4d. Real `EvictPromisor` (`blob:limit=16`) evicts `largeProm` while retaining `smallProm`,
	// and subsequent `blob:limit=0` evicts `smallProm` as well!
	realRec, err := maintenance.EvictPromisor(ctx, promTgt, baseEvict)
	if err != nil {
		t.Fatalf("EvictPromisor(blob:limit=16): %v", err)
	}
	if hasLarge, hErr := promRepo.RawObjects().Has(ctx, largeProm.ID()); hErr != nil || hasLarge {
		t.Fatalf("expected largeProm evicted, got has=%v err=%v (rec=%+v)", hasLarge, hErr, realRec)
	}
	if hasSmall, hErr := promRepo.RawObjects().Has(ctx, smallProm.ID()); hErr != nil || !hasSmall {
		t.Fatalf("expected smallProm retained under blob:limit=16, got has=%v err=%v", hasSmall, hErr)
	}

	limit0, err := revision.ParseFilterSpec(ctx, object.SHA1, "blob:limit=0", revision.DefaultParseFilterOptions())
	if err != nil {
		t.Fatalf("ParseFilterSpec(blob:limit=0): %v", err)
	}
	evictZero := baseEvict
	evictZero.Filter = limit0
	if _, err := maintenance.EvictPromisor(ctx, promTgt, evictZero); err != nil {
		t.Fatalf("EvictPromisor(blob:limit=0): %v", err)
	}
	if hasSmall, hErr := promRepo.RawObjects().Has(ctx, smallProm.ID()); hErr != nil || hasSmall {
		t.Fatalf("expected smallProm evicted under blob:limit=0, got has=%v err=%v", hasSmall, hErr)
	}
}

func TestForStoresWorktreesReachabilityProtectionAndGCPrune(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	evalNow := time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC)

	repo, layout := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, false)
	mainBlob := mustPersistBlob(t, repo.RawObjects(), []byte("main-blob\n"))
	mainTree := mustPersistTree(t, repo.RawObjects(), treeEntrySpec{Name: "m.txt", Mode: object.ModeRegular, Target: mainBlob})
	mainCommit := mustPersistCommit(t, repo.RawObjects(), mainTree, nil, "main\n", evalNow)
	mustSetDirectRef(t, repo.References(), "refs/heads/main", mainCommit.ID())

	// Linked worktree 1: detached HEAD pointing to `linkedDetachedCommit` + staged blob `linkedStagedBlob`.
	linkedBlob := mustPersistBlob(t, repo.RawObjects(), []byte("linked-detached-blob\n"))
	linkedTree := mustPersistTree(t, repo.RawObjects(), treeEntrySpec{Name: "l.txt", Mode: object.ModeRegular, Target: linkedBlob})
	linkedDetachedCommit := mustPersistCommit(t, repo.RawObjects(), linkedTree, nil, "detached\n", evalNow)
	linkedStagedBlob := mustPersistBlob(t, repo.RawObjects(), []byte("linked-staged-index-blob\n"))
	expiredUnreachBlob := mustPersistBlob(t, repo.RawObjects(), []byte("expired-unreach-blob\n"))

	oldTime := evalNow.Add(-45 * 24 * time.Hour)
	for _, id := range []object.ID{linkedBlob.ID(), linkedTree.ID(), linkedDetachedCommit.ID(), linkedStagedBlob.ID(), expiredUnreachBlob.ID()} {
		p := filepath.Join(layout.ObjectsDir, id.String()[:2], id.String()[2:])
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatalf("Chtimes(%s): %v", p, err)
		}
	}

	wt1Dir := filepath.Join(t.TempDir(), "wt-active")
	wt1, _, err := repo.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   wt1Dir,
		Commit: linkedDetachedCommit.ID(),
	})
	if err != nil {
		t.Fatalf("AddWorktree(wt1): %v", err)
	}
	baseSnap, err := wt1.IndexStore().ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex(wt1): %v", err)
	}
	wt1Idx := index.New(object.SHA1)
	if err := wt1Idx.Set(index.Entry{Path: "staged.txt", Mode: object.ModeRegular, Stage: index.StageMerged, ID: linkedStagedBlob.ID()}); err != nil {
		t.Fatalf("wt1Idx.Set: %v", err)
	}
	if _, err := wt1.IndexStore().ReplaceIndex(ctx, baseSnap, wt1Idx); err != nil {
		t.Fatalf("wt1.ReplaceIndex: %v", err)
	}

	// Linked worktree 2: deleted on disk so GC over ForStores prunes its registration!
	wt2Dir := filepath.Join(t.TempDir(), "wt-missing")
	wt2, wt2Info, err := repo.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   wt2Dir,
		Commit: mainCommit.ID(),
	})
	if err != nil {
		t.Fatalf("AddWorktree(wt2): %v", err)
	}
	closeWorktreeWorkspace(wt2)
	if err := os.RemoveAll(wt2Dir); err != nil {
		t.Fatalf("RemoveAll(wt2Dir): %v", err)
	}

	reg, _ := gitdir.RegistryOf(repo)
	storesTgt := mustForStores(t, repo.Objects(), repo.References(), object.SHA1).
		WithRawObjects(repo.RawObjects()).
		WithRawReferences(repo.RawReferences()).
		WithWorktrees(reg)

	// 1. Standalone Prune over ForStores protects linked worktree detached HEAD + staged index blob
	// while removing expiredUnreachBlob!
	if _, err := maintenance.Prune(ctx, storesTgt, maintenance.DefaultPruneOptions(evalNow)); err != nil {
		t.Fatalf("Prune(ForStores+Worktrees): %v", err)
	}
	for _, keepID := range []object.ID{linkedDetachedCommit.ID(), linkedBlob.ID(), linkedStagedBlob.ID()} {
		if has, hErr := repo.RawObjects().Has(ctx, keepID); hErr != nil || !has {
			t.Fatalf("Prune(ForStores+Worktrees) failed to protect %s: has=%v err=%v", keepID, has, hErr)
		}
	}
	if hasExp, hErr := repo.RawObjects().Has(ctx, expiredUnreachBlob.ID()); hErr != nil || hasExp {
		t.Fatalf("Prune(ForStores+Worktrees) failed to collect expiredUnreachBlob: has=%v err=%v", hasExp, hErr)
	}

	// 2. GC over ForStores with PruneWorktrees: true prunes missing wt2 registration and retains wt1's objects!
	gcOpts := maintenance.DefaultGCOptions(evalNow)
	gcOpts.WorktreePruneCutoff = worktree.PruneCutoffInfinity()
	gcOpts.CruftPacks = false
	gcOpts.PruneExpire = gitdate.ExpiryCutoff{Kind: gitdate.ExpiryAll}
	gcRec, err := maintenance.GC(ctx, storesTgt, gcOpts)
	if err != nil {
		t.Fatalf("GC(ForStores+Worktrees): %v", err)
	}
	prunedWT2 := false
	for _, sub := range gcRec.Substeps {
		if sub.Task == maintenance.TaskWorktreePrune && sub.WorktreePruneResult != nil {
			if slices.ContainsFunc(sub.WorktreePruneResult.Withdrawn, func(pw worktree.PrunedWorktree) bool {
				return pw.ID == wt2Info.ID
			}) {
				prunedWT2 = true
			}
		}
	}
	if !prunedWT2 {
		t.Fatalf("expected GC(ForStores+Worktrees) to prune %q, substeps=%+v", wt2Info.ID, gcRec.Substeps)
	}
	for _, keepID := range []object.ID{linkedDetachedCommit.ID(), linkedBlob.ID(), linkedStagedBlob.ID()} {
		if has, hErr := repo.RawObjects().Has(ctx, keepID); hErr != nil || !has {
			t.Fatalf("GC(ForStores+Worktrees) lost worktree-protected object %s: has=%v err=%v", keepID, has, hErr)
		}
	}
}

type captureRemovalRoundStore struct {
	*objmem.Store
	lastOpts repack.RemovalRoundOptions
}

func (s *captureRemovalRoundStore) RunRemovalRound(_ context.Context, opts repack.RemovalRoundOptions) (repack.RemovalRoundResult, error) {
	s.lastOpts = opts
	return repack.RemovalRoundResult{}, nil
}

func (s *captureRemovalRoundStore) PromisorConfigured() bool {
	return false
}

func TestPackWriterSettingsPlainZeroCompressionAndCoreIsland(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rawMemObjs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	memObjs := &captureRemovalRoundStore{Store: rawMemObjs}
	memRefs, storeErr := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("refmem.New: %v", storeErr)
	}
	b := mustPersistBlob(t, memObjs.Store, []byte("island-payload\n"))
	tr := mustPersistTree(t, memObjs.Store, treeEntrySpec{Name: "f.txt", Mode: object.ModeRegular, Target: b})
	c := mustPersistCommit(t, memObjs.Store, tr, nil, "init\n", time.Unix(1_700_000_000, 0).UTC())
	mustSetDirectRef(t, memRefs, "refs/heads/main", c.ID())

	tgt := mustForStores(t, memObjs, memRefs, object.SHA1).
		WithRawObjects(memObjs).
		WithRawReferences(reference.Reader(memRefs))

	// 1. DefaultPackWriterSettings sets CompressionLevel = -1; zero PackWriterSettings{CompressionLevel: 0}
	// passes PackCompressionLevel = 0 and CoreIsland = opt.Of("core") passes CoreIsland = "core".
	if def := maintenance.DefaultPackWriterSettings(); def.CompressionLevel != -1 {
		t.Fatalf("DefaultPackWriterSettings().CompressionLevel = %d, want -1", def.CompressionLevel)
	}
	repOpts := maintenance.DefaultRepackOptions()
	repOpts.Writer = maintenance.PackWriterSettings{
		CompressionLevel: 0,
		UseDeltaIslands:  true,
		CoreIsland:       opt.Of("core"),
	}
	if _, err := maintenance.Repack(ctx, tgt, repOpts); err != nil {
		t.Fatalf("Repack(CompressionLevel=0, CoreIsland=core): %v", err)
	}
	if memObjs.lastOpts.Pack.CompressionLevel != 0 {
		t.Fatalf("Pack.CompressionLevel = %d, want 0", memObjs.lastOpts.Pack.CompressionLevel)
	}
	if coreIsl, ok := memObjs.lastOpts.Pack.CoreIsland.Get(); !ok || coreIsl != "core" {
		t.Fatalf("CoreIsland forwarding = (Has=%v, Core=%q), want (true, \"core\")", ok, coreIsl)
	}

	// 2. Explicit empty island name via CoreIsland: opt.Of("") is also preserved.
	emptyIslandOpts := maintenance.DefaultRepackOptions()
	emptyIslandOpts.Writer.UseDeltaIslands = true
	emptyIslandOpts.Writer.CoreIsland = opt.Of("")
	if _, err := maintenance.Repack(ctx, tgt, emptyIslandOpts); err != nil {
		t.Fatalf("Repack(CoreIsland=opt.Of(\"\")): %v", err)
	}
	if emptyIsl, ok := memObjs.lastOpts.Pack.CoreIsland.Get(); !ok || emptyIsl != "" {
		t.Fatalf("empty CoreIsland forwarding = (Has=%v, Core=%q), want (true, \"\")", ok, emptyIsl)
	}

	// 3. NameHashVersion translation: 0 and 1 leave Pack.NameHasher nil (default V1),
	// 2 without bitmaps wires Pack.NameHasher to pack.PathNameHash, and invalid versions fail.
	for _, nh := range []int{0, 1} {
		nhOpts := maintenance.DefaultRepackOptions()
		nhOpts.Writer.NameHashVersion = nh
		if _, err := maintenance.Repack(ctx, tgt, nhOpts); err != nil {
			t.Fatalf("Repack(NameHashVersion=%d): %v", nh, err)
		}
		if memObjs.lastOpts.Pack.NameHasher != nil {
			t.Fatalf("NameHashVersion=%d unexpectedly set Pack.NameHasher = %T", nh, memObjs.lastOpts.Pack.NameHasher)
		}
	}
	nh2Opts := maintenance.DefaultRepackOptions()
	nh2Opts.Writer.NameHashVersion = 2
	if _, err := maintenance.Repack(ctx, tgt, nh2Opts); err != nil {
		t.Fatalf("Repack(NameHashVersion=2): %v", err)
	}
	if memObjs.lastOpts.Pack.NameHasher == nil {
		t.Fatalf("NameHashVersion=2 did not wire Pack.NameHasher")
	}
	if got, want := memObjs.lastOpts.Pack.NameHasher.HashName("dir/sub/file.go"), pack.PathNameHash("dir/sub/file.go"); got != want {
		t.Fatalf("NameHashVersion=2 NameHasher = %#x, want pack.PathNameHash = %#x", got, want)
	}
	for _, badNH := range []int{-1, 3} {
		badOpts := maintenance.DefaultRepackOptions()
		badOpts.Writer.NameHashVersion = badNH
		if _, err := maintenance.Repack(ctx, tgt, badOpts); !errors.Is(err, maintenance.ErrInvalidOptions) {
			t.Fatalf("Repack(NameHashVersion=%d) = %v, want ErrInvalidOptions", badNH, err)
		}
	}
}
