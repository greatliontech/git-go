package maintenance_test

import (
	"bytes"
	"context"
	"errors"
	"github.com/greatliontech/stipulator/stipulate"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/fsck"
	"github.com/greatliontech/git-go/porcelain/maintenance"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/git-go/worktree"
)

func TestWriteLostFoundHistoryRootsPresentationLinkedWorktreeAndGuarantees(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-integrity-lost-found",
		"REQ-integrity-lost-found-bytes",
		"REQ-integrity-lost-found-guarantee",
		"REQ-integrity-lost-found-authority",
		"REQ-integrity-lost-found-endings",
	)
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	repo, layout := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, false)

	// Reachable commit on `refs/heads/main`.
	reachBlob := mustPersistBlob(t, repo.RawObjects(), []byte("reachable\n"))
	reachTree := mustPersistTree(t, repo.RawObjects(), treeEntrySpec{Name: "r.txt", Mode: object.ModeRegular, Target: reachBlob})
	reachCommit := mustPersistCommit(t, repo.RawObjects(), reachTree, nil, "main\n", now)

	// Commit referenced ONLY by reflog (`HistoryRoots` MUST be disabled by `WriteLostFound`, so it MUST be exported!).
	reflogOnlyCommit := mustPersistCommit(t, repo.RawObjects(), reachTree, nil, "reflog-only\n", now.Add(-time.Hour))
	mustSetDirectRefWithLog(t, repo.References(), "refs/heads/main", object.ID{}, reflogOnlyCommit.ID(), now.Add(-time.Hour), "first")
	mustSetDirectRefWithLog(t, repo.References(), "refs/heads/main", reflogOnlyCommit.ID(), reachCommit.ID(), now, "reset")
	mustSetDirectRef(t, repo.RawReferences(), "HEAD", reachCommit.ID())

	// Standalone dangling blob, tree, and annotated tag (`lost-found/other/<id>`).
	dangBlobPayload := []byte("exact\x00binary\nblob-bytes")
	dangBlob := mustPersistBlob(t, repo.RawObjects(), dangBlobPayload)
	dangTree := mustPersistTree(t, repo.RawObjects(), treeEntrySpec{Name: "dangling.txt", Mode: object.ModeRegular, Target: reachBlob})
	dangTag := mustPersistTag(t, repo.RawObjects(), reachCommit, "orphan-tag", "orphan\n", now)

	// Pre-populate an unrelated existing file in `lost-found/other/keep-me` -> MUST remain untouched (`REQ-integrity-lost-found-guarantee`).
	keepExistingPath := filepath.Join(layout.CommonDir, "lost-found", "other", "keep-me")
	if err := os.MkdirAll(filepath.Dir(keepExistingPath), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(keepExistingPath, []byte("untouched"), 0o644); err != nil {
		t.Fatalf("WriteFile(keep-me): %v", err)
	}

	// Invoke from a linked worktree with `ReportDangling: false` and `ReportUnreachable: true` to prove:
	// 1. Presentation toggles do NOT suppress exporting verified dangling objects (`REQ-integrity-lost-found`).
	// 2. Linked worktree invocation writes to `<commonDir>/lost-found/...` (`REQ-integrity-lost-found-bytes`).
	linkedDir := filepath.Join(t.TempDir(), "linked")
	if _, _, err := repo.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   linkedDir,
		Commit: reachCommit.ID(),
	}); err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}
	linkedRepo, _ := openRepoAt(t, linkedDir)

	chk := fsck.DefaultOptions()
	chk.ReportDangling = false
	chk.ReportUnreachable = true
	chk.HistoryRoots = true // WriteLostFound MUST override `HistoryRoots` to `false`!

	lfRes, err := maintenance.WriteLostFound(ctx, mustForRepo(t, linkedRepo), maintenance.LostFoundOptions{
		Check: chk,
	})
	if err != nil {
		t.Fatalf("WriteLostFound: %v", err)
	}

	// Verify unsigned ID order (`REQ-integrity-lost-found-guarantee`).
	for i := 1; i < len(lfRes.Written); i++ {
		if object.CompareID(lfRes.Written[i-1].ID, lfRes.Written[i].ID) >= 0 {
			t.Fatalf("Written not in strictly ascending unsigned ID order: %+v", lfRes.Written)
		}
	}

	// Verify wire bytes (`REQ-integrity-lost-found-bytes`).
	commitBytes, err := os.ReadFile(filepath.Join(layout.CommonDir, "lost-found", "commit", reflogOnlyCommit.ID().String()))
	if err != nil || string(commitBytes) != reflogOnlyCommit.ID().String()+"\n" {
		t.Fatalf("lost-found commit bytes = %q, err = %v", commitBytes, err)
	}
	blobBytes, err := os.ReadFile(filepath.Join(layout.CommonDir, "lost-found", "other", dangBlob.ID().String()))
	if err != nil || !bytes.Equal(blobBytes, dangBlobPayload) {
		t.Fatalf("lost-found blob bytes = %q, want %q (err=%v)", blobBytes, dangBlobPayload, err)
	}
	treeBytes, err := os.ReadFile(filepath.Join(layout.CommonDir, "lost-found", "other", dangTree.ID().String()))
	if err != nil || string(treeBytes) != dangTree.ID().String()+"\n" {
		t.Fatalf("lost-found tree bytes = %q, err = %v", treeBytes, err)
	}
	tagBytes, err := os.ReadFile(filepath.Join(layout.CommonDir, "lost-found", "other", dangTag.ID().String()))
	if err != nil || string(tagBytes) != dangTag.ID().String()+"\n" {
		t.Fatalf("lost-found tag bytes = %q, err = %v", tagBytes, err)
	}
	keepBytes, err := os.ReadFile(keepExistingPath)
	if err != nil || string(keepBytes) != "untouched" {
		t.Fatalf("existing unselected file altered: %q (%v)", keepBytes, err)
	}

	// Verify `ConnectivityOnly` is rejected up front (`REQ-integrity-lost-found`, `REQ-integrity-precedence`).
	if _, cErr := maintenance.WriteLostFound(ctx, mustForRepo(t, repo), maintenance.LostFoundOptions{
		Check: fsck.ConnectivityOnlyOptions(),
	}); !errors.Is(cErr, maintenance.ErrInvalidOptions) {
		t.Fatalf("WriteLostFound(ConnectivityOnly) err = %v, want ErrInvalidOptions", cErr)
	}

	// Verify mid-publication `ErrOutcomeUnknown` records `Completed`, `Uncertain`, and `Unattempted`.
	failSecondTree := &failNthPublishTree{Tree: filetree.NewMem(filetree.MemOptions{}), failAt: 2}
	_, lfStopErr := maintenance.WriteLostFound(ctx, mustForRepo(t, repo).WithCommonTree(failSecondTree), maintenance.DefaultLostFoundOptions())
	var lfTyped *maintenance.LostFoundError
	if !errors.As(lfStopErr, &lfTyped) || !errors.Is(lfStopErr, filetree.ErrOutcomeUnknown) {
		t.Fatalf("WriteLostFound(failSecondTree) err = %v, want *LostFoundError wrapping ErrOutcomeUnknown", lfStopErr)
	}
	if len(lfTyped.Result.Completed) != 1 || len(lfTyped.Result.Uncertain) != 1 || len(lfTyped.Result.Unattempted) != 2 {
		t.Fatalf("lfTyped.Result = %+v", lfTyped.Result)
	}
}

func TestRepairDerivedStructuresAndCorruptSourceDamage(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-integrity-repair-inputs",
		"REQ-integrity-repair-authority",
		"REQ-integrity-repair-compose",
		"REQ-integrity-repair-hold",
		"REQ-integrity-repair-guarantee",
		"REQ-integrity-repair-success",
		"REQ-integrity-repair-damage",
		"REQ-integrity-repair-live",
	)
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	repo, layout := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, false)
	tgt := mustForRepo(t, repo)

	// Empty RepairOptions rejected before reads (`REQ-integrity-precedence`).
	if _, err := maintenance.Repair(ctx, tgt, maintenance.RepairOptions{}); !errors.Is(err, maintenance.ErrInvalidOptions) {
		t.Fatalf("Repair(empty) err = %v, want ErrInvalidOptions", err)
	}

	b := mustPersistBlob(t, repo.RawObjects(), []byte("repair-payload\n"))
	tr := mustPersistTree(t, repo.RawObjects(), treeEntrySpec{Name: "p.txt", Mode: object.ModeRegular, Target: b})
	c := mustPersistCommit(t, repo.RawObjects(), tr, nil, "repair commit\n", now)
	mustSetDirectRef(t, repo.References(), "refs/heads/main", c.ID())

	// Pack objects into an authoritative `.pack`.
	repRec, err := maintenance.Repack(ctx, tgt, maintenance.RepackOptions{
		RepackConfig: maintenance.RepackConfig{
			Mode:            maintenance.RewriteModeAllIntoOne,
			RetireRedundant: true,
		},
		Writer: maintenance.DefaultPackWriterSettings(),
	})
	if err != nil || len(repRec.WrittenPacks) != 1 {
		t.Fatalf("Repack: (%+v, %v)", repRec, err)
	}

	// Delete `.idx` and `.rev`, write corrupt `commit-graph` and `multi-pack-index` bytes,
	// then invoke `Repair` to rebuild all four structures from authoritative `.pack`!
	packDir := filepath.Join(layout.ObjectsDir, "pack")
	idxMatches, _ := filepath.Glob(filepath.Join(packDir, "pack-*.idx"))
	revMatches, _ := filepath.Glob(filepath.Join(packDir, "pack-*.rev"))
	for _, f := range slices.Concat(idxMatches, revMatches) {
		if err := os.Remove(f); err != nil {
			t.Fatalf("Remove(%s): %v", f, err)
		}
	}
	cgFile := filepath.Join(layout.ObjectsDir, "info", "commit-graph")
	_ = os.MkdirAll(filepath.Dir(cgFile), 0o755)
	if err := os.WriteFile(cgFile, []byte("CORRUPT-GRAPH"), 0o644); err != nil {
		t.Fatalf("WriteFile(corrupt graph): %v", err)
	}
	midxFile := filepath.Join(packDir, "multi-pack-index")
	if err := os.WriteFile(midxFile, []byte("CORRUPT-MIDX"), 0o644); err != nil {
		t.Fatalf("WriteFile(corrupt midx): %v", err)
	}

	repairRes, err := maintenance.Repair(ctx, tgt, maintenance.DefaultRepairOptions())
	if err != nil {
		t.Fatalf("Repair: %v", err)
	}
	if len(repairRes.RebuiltPackIndexes) != 1 || repairRes.MIDX == nil || repairRes.CommitGraph == nil || repairRes.MIDXBitmap == nil {
		t.Fatalf("RepairResult missing rebuilt structures: %+v", repairRes)
	}
	if len(repairRes.CoveredObjects) != 3 {
		t.Fatalf("CoveredObjects = %d, want 3", len(repairRes.CoveredObjects))
	}

	// Verify `fsck.CheckRepository` reports completely clean after `Repair`!
	postRep, err := fsck.CheckRepository(ctx, repo, fsck.DefaultOptions())
	if err != nil || !postRep.Clean() {
		t.Fatalf("post-Repair fsck not clean: clean=%v findings=%+v err=%v", postRep.Clean(), postRep.Findings, err)
	}

	// Verify `Repair` succeeds when the object store was opened with `DamageError` and `info/commit-graph` is corrupted on disk!
	closeRepoStores(repo)
	strictOpenOpts := gitdir.DefaultOpenOptions()
	strictOpenOpts.Resolve = gitdir.ResolveOptions{}
	strictOpenOpts.Objects.PIDLock = lockfile.PIDLockOptions{PID: os.Getpid()}
	strictOpenOpts.Objects.CommitGraph.Damage = commitgraph.DamageError
	strictOpenOpts.References.Files.CompanionPID = os.Getpid()
	strictOpenOpts.References.Reftable.CompanionPID = os.Getpid()
	strictRepo, err := layout.Open(ctx, strictOpenOpts)
	if err != nil {
		t.Fatalf("layout.Open(DamageError): %v", err)
	}
	defer closeRepoStores(strictRepo)
	_ = os.Chmod(cgFile, 0o644)
	if err := os.WriteFile(cgFile, []byte("CORRUPT-UNDER-DAMAGE-ERROR"), 0o644); err != nil {
		t.Fatalf("WriteFile(corrupt graph): %v", err)
	}
	strictTgt := mustForRepo(t, strictRepo)
	strictRepairOpts := maintenance.DefaultRepairOptions()
	strictRepairOpts.CommitGraph.ChangedPaths = commitgraph.ChangedPathsEnabled
	if _, err := maintenance.Repair(ctx, strictTgt, strictRepairOpts); err != nil {
		t.Fatalf("Repair under DamageError failed: %v", err)
	}

	// Corrupt a Bloom filter byte inside `BDAT` and recompute the trailing SHA-1 checksum so the graph
	// has a valid file trailer checksum, then verify `Repair` (`IgnoreExisting: true`) rebuilds Bloom filters
	// from scratch rather than inheriting the corrupted filter!
	rawGraph, err := os.ReadFile(cgFile)
	if err != nil {
		t.Fatalf("ReadFile(commit-graph): %v", err)
	}
	bdatIdx := bytes.Index(rawGraph, []byte("BDAT"))
	if bdatIdx < 0 || len(rawGraph) < 40 {
		t.Fatalf("expected BDAT chunk in commit-graph (len=%d)", len(rawGraph))
	}
	// Flip a filter bit near the end of the body (just before the 20-byte SHA-1 trailer) and recompute trailer!
	body := rawGraph[:len(rawGraph)-20]
	body[len(body)-1] ^= 0xff
	h, err := object.NewRawHasher(object.SHA1)
	if err != nil {
		t.Fatalf("NewRawHasher: %v", err)
	}
	_, _ = h.Write(body)
	sumID, err := h.SumID()
	if err != nil {
		t.Fatalf("SumID: %v", err)
	}
	corruptValidTrailer := append(slices.Clone(body), sumID.RawBytes()...)
	_ = os.Chmod(cgFile, 0o644)
	if err := os.WriteFile(cgFile, corruptValidTrailer, 0o644); err != nil {
		t.Fatalf("WriteFile(corrupt BDAT graph): %v", err)
	}
	if _, err := maintenance.Repair(ctx, strictTgt, strictRepairOpts); err != nil {
		t.Fatalf("Repair(corrupt BDAT with valid trailer): %v", err)
	}
	postBloomRep, err := fsck.CheckRepository(ctx, strictRepo, fsck.DefaultOptions())
	if err != nil || !postBloomRep.Clean() {
		t.Fatalf("post-Repair(BDAT) fsck not clean (inherited corrupt Bloom filter?): clean=%v findings=%+v err=%v",
			postBloomRep.Clean(), postBloomRep.Findings, err)
	}

	// Verify `DefaultRepairOptions()` succeeds cleanly as a no-op on both an empty (0-commit) repo
	// and a loose-only (0-pack) repo!
	emptyRepo, _ := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, false)
	emptyRepRes, err := maintenance.Repair(ctx, mustForRepo(t, emptyRepo), maintenance.DefaultRepairOptions())
	if err != nil || emptyRepRes.MIDXBitmap != nil || emptyRepRes.PackBitmap != nil {
		t.Fatalf("Repair(empty 0-commit repo) = (%+v, %v), want nil err and nil bitmaps", emptyRepRes, err)
	}
	looseOnlyRepo, _ := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, false)
	lb := mustPersistBlob(t, looseOnlyRepo.RawObjects(), []byte("loose-only\n"))
	ltr := mustPersistTree(t, looseOnlyRepo.RawObjects(), treeEntrySpec{Name: "l.txt", Mode: object.ModeRegular, Target: lb})
	lc := mustPersistCommit(t, looseOnlyRepo.RawObjects(), ltr, nil, "loose commit\n", now)
	mustSetDirectRef(t, looseOnlyRepo.References(), "refs/heads/main", lc.ID())
	looseRepRes, err := maintenance.Repair(ctx, mustForRepo(t, looseOnlyRepo), maintenance.DefaultRepairOptions())
	if err != nil || looseRepRes.CommitGraph == nil || looseRepRes.MIDXBitmap != nil || looseRepRes.PackBitmap != nil {
		t.Fatalf("Repair(loose-only 0-pack repo) = (%+v, %v), want CommitGraph rebuilt and nil bitmaps", looseRepRes, err)
	}

	// Verify `Repair` with `Split: SplitMerge` cleans up corrupt `info/commit-graph` and orphaned `.graph` files,
	// AND `Repair` (`DefaultRepairOptions()`) removes corrupt lingering `pack-*.bitmap` files so post-`Repair` `fsck` is clean!
	packStems, _ := filepath.Glob(filepath.Join(packDir, "pack-*.pack"))
	stemBase := strings.TrimSuffix(filepath.Base(packStems[0]), ".pack")
	corruptPackBM := filepath.Join(packDir, stemBase+".bitmap")
	if err := os.WriteFile(corruptPackBM, []byte("CORRUPT-PACK-BITMAP"), 0o644); err != nil {
		t.Fatalf("WriteFile(corrupt pack bitmap): %v", err)
	}
	orphanSplitGraph := filepath.Join(layout.ObjectsDir, "info", "commit-graphs", "graph-0000000000000000000000000000000000000000.graph")
	if err := os.MkdirAll(filepath.Dir(orphanSplitGraph), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(orphanSplitGraph, []byte("CORRUPT-ORPHAN-GRAPH"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(cgFile, 0o644)
	if err := os.WriteFile(cgFile, []byte("CORRUPT-SINGLE-BEFORE-SPLIT"), 0o644); err != nil {
		t.Fatal(err)
	}
	splitRepOpts := maintenance.DefaultRepairOptions()
	splitRepOpts.CommitGraph.Split = commitgraph.SplitMerge
	if _, err := maintenance.Repair(ctx, strictTgt, splitRepOpts); err != nil {
		t.Fatalf("Repair(SplitMerge + corrupt pack bitmap): %v", err)
	}
	if _, stErr := os.Stat(corruptPackBM); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("expected corrupt pack-*.bitmap retired during MIDX bitmap repair, got %v", stErr)
	}
	if _, stErr := os.Stat(orphanSplitGraph); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("expected orphan split .graph retired during SplitMerge repair, got %v", stErr)
	}
	postSplitBMRep, err := fsck.CheckRepository(ctx, strictRepo, fsck.DefaultOptions())
	if err != nil || !postSplitBMRep.Clean() {
		t.Fatalf("post-Repair(SplitMerge + corrupt pack bitmap) fsck not clean: clean=%v findings=%+v err=%v",
			postSplitBMRep.Clean(), postSplitBMRep.Findings, err)
	}

	// Verify `Repair` with `RebuildMIDX: false, RebuildBitmaps: true, PreferMIDXBitmap: true` on a 2-pack
	// repository without an active MIDX returns `*bitmap.WritingRefusedError` WITHOUT deleting an existing
	// `pack-*.bitmap` (`REQ-integrity-repair-guarantee`).
	twoPackRepo, twoPackLayout := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, false)
	twoPackTgt := mustForRepo(t, twoPackRepo)
	tpBlob1 := mustPersistBlob(t, twoPackRepo.RawObjects(), []byte("pack-1-blob\n"))
	tpTree1 := mustPersistTree(t, twoPackRepo.RawObjects(), treeEntrySpec{Name: "1.txt", Mode: object.ModeRegular, Target: tpBlob1})
	tpCommit1 := mustPersistCommit(t, twoPackRepo.RawObjects(), tpTree1, nil, "tp1\n", now)
	mustSetDirectRef(t, twoPackRepo.References(), "refs/heads/main", tpCommit1.ID())
	tpRep1, err := maintenance.Repack(ctx, twoPackTgt, maintenance.RepackOptions{
		RepackConfig: maintenance.RepackConfig{
			Mode:            maintenance.RewriteModeAllIntoOne,
			RetireRedundant: true,
			WriteBitmaps:    true,
		},
		Writer: maintenance.DefaultPackWriterSettings(),
	})
	if err != nil || tpRep1.PackBitmapResult == nil {
		t.Fatalf("twoPack Repack 1: (%+v, %v)", tpRep1, err)
	}
	existingBMMatches, _ := filepath.Glob(filepath.Join(twoPackLayout.ObjectsDir, "pack", "pack-*.bitmap"))
	if len(existingBMMatches) != 1 {
		t.Fatalf("expected 1 existing pack-*.bitmap, got %v", existingBMMatches)
	}
	tpBlob2 := mustPersistBlob(t, twoPackRepo.RawObjects(), []byte("pack-2-loose-into-second-pack\n"))
	_ = tpBlob2
	tpRep2Opts := maintenance.DefaultRepackOptions()
	tpRep2Opts.PackLooseUnreachable = true
	tpRep2Opts.RetireRedundant = true
	if _, err := maintenance.Repack(ctx, twoPackTgt, tpRep2Opts); err != nil {
		t.Fatalf("twoPack Repack 2 (PackLooseUnreachable): %v", err)
	}
	var bmRefused *bitmap.WritingRefusedError
	_, refusedErr := maintenance.Repair(ctx, twoPackTgt, maintenance.RepairOptions{
		RebuildBitmaps:   true,
		PreferMIDXBitmap: true,
		Bitmap:           bitmap.DefaultWriteOptions(),
	})
	if !errors.As(refusedErr, &bmRefused) {
		t.Fatalf("Repair(2 packs, no MIDX, RebuildBitmaps=true) err = %v, want *bitmap.WritingRefusedError", refusedErr)
	}
	if _, stErr := os.Stat(existingBMMatches[0]); stErr != nil {
		t.Fatalf("existing pack-*.bitmap was deleted when replacement bitmap build was refused: %v", stErr)
	}

	// Verify shallow repository: `WriteBitmaps` refuses with `*bitmap.WritingRefusedError`, whereas
	// `Repair` (`DefaultRepairOptions()`) retires any invalid `.bitmap` sidecars cleanly without building bitmaps!
	shallowRoot := t.TempDir()
	shInitOpts := gitdir.DefaultInitOptions()
	shInitRepo, err := gitdir.Init(ctx, shallowRoot, shInitOpts)
	if err != nil {
		t.Fatalf("Init(shallowRepo): %v", err)
	}
	shBlob := mustPersistBlob(t, shInitRepo.RawObjects(), []byte("shallow-payload\n"))
	shTree := mustPersistTree(t, shInitRepo.RawObjects(), treeEntrySpec{Name: "s.txt", Mode: object.ModeRegular, Target: shBlob})
	shCommit := mustPersistCommit(t, shInitRepo.RawObjects(), shTree, nil, "shallow tip\n", now)
	mustSetDirectRef(t, shInitRepo.References(), "refs/heads/main", shCommit.ID())
	if _, err := maintenance.Repack(ctx, mustForRepo(t, shInitRepo), maintenance.RepackOptions{
		RepackConfig: maintenance.RepackConfig{
			Mode:            maintenance.RewriteModeAllIntoOne,
			RetireRedundant: true,
		},
		Writer: maintenance.DefaultPackWriterSettings(),
	}); err != nil {
		t.Fatalf("Repack(shallowRepo): %v", err)
	}
	shReg, _ := gitdir.RegistryOf(shInitRepo)
	shLayout := shReg.Layout()
	closeRepoStores(shInitRepo)
	if err := os.WriteFile(filepath.Join(shLayout.CommonDir, "shallow"), []byte(shCommit.ID().String()+"\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(shallow): %v", err)
	}
	shPackMatches, _ := filepath.Glob(filepath.Join(shLayout.ObjectsDir, "pack", "pack-*.pack"))
	staleShallowBM := strings.TrimSuffix(shPackMatches[0], ".pack") + ".bitmap"
	if err := os.WriteFile(staleShallowBM, []byte("STALE-SHALLOW-BITMAP"), 0o644); err != nil {
		t.Fatalf("WriteFile(staleShallowBM): %v", err)
	}
	shallowRepo, _ := openRepoAt(t, shallowRoot)
	shallowTgt := mustForRepo(t, shallowRepo)
	var shBMRefused *bitmap.WritingRefusedError
	if _, wbErr := maintenance.WriteBitmaps(ctx, shallowTgt, maintenance.DefaultBitmapTaskOptions()); !errors.As(wbErr, &shBMRefused) {
		t.Fatalf("WriteBitmaps(shallowRepo) err = %v, want *bitmap.WritingRefusedError", wbErr)
	}
	shRepRes, err := maintenance.Repair(ctx, shallowTgt, maintenance.DefaultRepairOptions())
	if err != nil || shRepRes.MIDXBitmap != nil || shRepRes.PackBitmap != nil {
		t.Fatalf("Repair(shallowRepo) = (%+v, %v), want nil err and nil bitmaps", shRepRes, err)
	}
	if _, stErr := os.Stat(staleShallowBM); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("expected stale .bitmap retired on shallow Repair, got %v", stErr)
	}

	// Corrupting the authoritative `.pack` trailer must propagate corrupt error (`REQ-integrity-repair-damage`).
	packMatches, _ := filepath.Glob(filepath.Join(packDir, "pack-*.pack"))
	rawPack, err := os.ReadFile(packMatches[0])
	if err != nil {
		t.Fatalf("ReadFile(.pack): %v", err)
	}
	rawPack[len(rawPack)-1] ^= 0xff
	if err := os.Chmod(packMatches[0], 0o644); err != nil {
		t.Fatalf("Chmod(.pack): %v", err)
	}
	if err := os.WriteFile(packMatches[0], rawPack, 0o644); err != nil {
		t.Fatalf("WriteFile(corrupted .pack): %v", err)
	}
	idxOnlyOpts := maintenance.RepairOptions{RebuildPackIndexes: true}
	if _, dErr := maintenance.Repair(ctx, strictTgt, idxOnlyOpts); !errors.Is(dErr, object.ErrCorrupt) {
		t.Fatalf("Repair on corrupted .pack err = %v, want object.ErrCorrupt", dErr)
	}
}

type failNthPublishTree struct {
	filetree.Tree
	calls  int
	failAt int
}

func (f *failNthPublishTree) PublishFile(ctx context.Context, p string, data []byte, opts filetree.WriteOptions) error {
	f.calls++
	if f.calls == f.failAt {
		return &filetree.OutcomeUnknownError{
			Path:            p,
			RenameCompleted: true,
			Err:             errors.New("simulated durability failure"),
		}
	}
	return f.Tree.PublishFile(ctx, p, data, opts)
}
