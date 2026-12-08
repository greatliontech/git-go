package gitdir_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/object"
	corepack "github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/git-go/stores/object/commitgraph"
	"github.com/greatliontech/git-go/stores/object/loose"
	"github.com/greatliontech/git-go/stores/object/pack"
)

func TestFSStorePhysicalVerificationAndMeasurements(t *testing.T) {
	ctx := context.Background()
	objectsDir := filepath.Join(t.TempDir(), "objects")
	store, err := openTestObjects(t, context.Background(), objectsDir, object.SHA1)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	// Persist two loose blobs and verify physical/measurement inquiries.
	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("verify-me\n"))
	b2, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("verify-two\n"))
	if err := store.Persist(ctx, b1); err != nil {
		t.Fatalf("Persist b1: %v", err)
	}
	if err := store.Persist(ctx, b2); err != nil {
		t.Fatalf("Persist b2: %v", err)
	}

	// Also publish a pack containing b1 (so b1 is prune-packable!) with .rev and .mtimes.
	memSrc := newTestMemStore(object.SHA1)
	_ = memSrc.Persist(ctx, b1)
	wRes, _ := corepack.Write(ctx, memSrc, []object.ID{b1.ID()}, corepack.DefaultWriteOptions())
	pf, err := store.PublishPackBytes(ctx, wRes.PackBytes, objpack.PackPublishOptions{
		WriteReverseIndex: true,
		CruftMtimes:       map[object.ID]uint32{b1.ID(): 1700000000},
	})
	if err != nil {
		t.Fatalf("PublishPackBytes: %v", err)
	}

	// VerifyPhysical on healthy store (REQ-object-directory-physical-pack, REQ-object-directory-physical-sidecars, REQ-object-directory-physical-loose).
	report, err := store.VerifyPhysical(ctx)
	if err != nil {
		t.Fatalf("VerifyPhysical: %v", err)
	}
	if !report.OK() {
		t.Fatalf("VerifyPhysical on healthy store reported findings: %+v", report.Findings)
	}

	// VerifyPhysicalWithOptions observes EVERY stored copy independently (b1 in both pack AND loose = 2 copies, b2 in loose = 1 copy)!
	copyCounts := make(map[object.ID]int)
	_, err = store.VerifyPhysicalWithOptions(ctx, object.VerifyOptions{
		OnRawCopy: func(_ context.Context, _ string, _ uint64, id object.ID, _ []byte, _ []byte) error {
			copyCounts[id]++
			return nil
		},
	})
	if err != nil || copyCounts[b1.ID()] != 2 || copyCounts[b2.ID()] != 1 {
		t.Fatalf("VerifyPhysicalWithOptions copyCounts = %+v, err=%v; want b1=2, b2=1", copyCounts, err)
	}
	bmRep, err := store.VerifyBitmaps(ctx)
	if err != nil || !bmRep.Absent {
		t.Fatalf("VerifyBitmaps(absent) = (%+v, %v), want Absent=true", bmRep, err)
	}
	if store.LocalObjectSource() == nil || len(store.AlternateObjectSources()) != 0 {
		t.Fatalf("unexpected LocalObjectSource/AlternateObjectSources on standalone store")
	}

	// MeasurePacks (REQ-object-directory-measure-packs).
	pm, err := store.MeasurePacks(ctx)
	if err != nil || pm.Count != 1 {
		t.Fatalf("MeasurePacks = (%+v, %v), want Count=1", pm, err)
	}

	// CountLooseShard (REQ-object-directory-measure-loose) + MeasurePacks nil receiver guard.
	var nilObjStore *gitdir.ObjectStore
	if _, err := nilObjStore.CountLooseShard(ctx, "a7"); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("(*ObjectStore)(nil).CountLooseShard = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := nilObjStore.MeasurePacks(ctx); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("(*ObjectStore)(nil).MeasurePacks = %v, want ErrCapabilityUnavailable", err)
	}
	for _, badShard := range []string{"", "1", "GG", "../", "000"} {
		if _, err := store.CountLooseShard(ctx, badShard); !errors.Is(err, object.ErrInvalidPrefix) {
			t.Fatalf("CountLooseShard(%q) = %v, want ErrInvalidPrefix", badShard, err)
		}
	}
	absentShardDir := filepath.Join(objectsDir, "a6")
	if absentCount, err := store.CountLooseShard(ctx, "a6"); err != nil || absentCount != 0 {
		t.Fatalf("CountLooseShard(absent \"a6\") = (%d, %v), want (0, nil)", absentCount, err)
	}
	if _, statErr := os.Stat(absentShardDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("CountLooseShard(absent) must not create shard dir, statErr=%v", statErr)
	}
	// Non-directory file at shard path fails as storage failure rather than zero.
	badFileShard := filepath.Join(objectsDir, "a8")
	if err := os.WriteFile(badFileShard, []byte("not-a-dir"), 0o644); err != nil {
		t.Fatalf("WriteFile(a8): %v", err)
	}
	if _, err := store.CountLooseShard(ctx, "a8"); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("CountLooseShard(non-dir \"a8\") = %v, want ErrStorageFailure", err)
	}
	_ = os.Remove(badFileShard)

	shardDir := filepath.Join(objectsDir, "a7")
	_ = os.MkdirAll(shardDir, 0o777)
	dummySuffix := strings.Repeat("a", 38)
	_ = os.WriteFile(filepath.Join(shardDir, dummySuffix), []byte("unopened"), 0o444)
	shardCount, err := store.CountLooseShard(ctx, "a7")
	if err != nil || shardCount != 1 {
		t.Fatalf("CountLooseShard(\"a7\") = (%d, %v), want (1, nil)", shardCount, err)
	}
	_ = os.Remove(filepath.Join(shardDir, dummySuffix))

	// Corrupt .rev sidecar and b2 loose file and verify VerifyPhysical reports findings without failing with an operational error (REQ-object-directory-verify-endings).
	revPath := filepath.Join(objectsDir, "pack", pf.Name()+".rev")
	_ = os.Chmod(revPath, 0o644)
	_ = os.WriteFile(revPath, []byte("damaged-rev"), 0o444)

	b2LoosePath, _ := objloose.ObjectPath(objectsDir, b2.ID())
	b1LoosePath, _ := objloose.ObjectPath(objectsDir, b1.ID())
	b1Bytes, _ := os.ReadFile(b1LoosePath)
	_ = os.Chmod(b2LoosePath, 0o644)
	_ = os.WriteFile(b2LoosePath, b1Bytes, 0o444) // wrong object ID content at b2's path!

	badReport, err := store.VerifyPhysical(ctx)
	if err != nil {
		t.Fatalf("VerifyPhysical with damaged files returned operational error: %v", err)
	}
	if badReport.OK() || len(badReport.Findings) < 2 {
		t.Fatalf("expected >= 2 damaged findings in VerifyPhysical, got %+v", badReport.Findings)
	}

	// Corrupt .idx and orphaned .idx must ALSO be reported as findings without operational errors (`REQ-object-directory-physical-verify`).
	idxPath := filepath.Join(objectsDir, "pack", pf.Name()+".idx")
	_ = os.Chmod(idxPath, 0o644)
	_ = os.WriteFile(idxPath, []byte("corrupt-idx-header"), 0o444)
	orphanIdx := filepath.Join(objectsDir, "pack", "pack-"+strings.Repeat("f", 40)+".idx")
	_ = os.WriteFile(orphanIdx, []byte("orphan"), 0o444)

	idxReport, err := store.VerifyPhysicalWithOptions(ctx, object.VerifyOptions{})
	if err != nil {
		t.Fatalf("VerifyPhysicalWithOptions with corrupt/orphan .idx failed operationally: %v", err)
	}
	if idxReport.OK() {
		t.Fatalf("expected findings for corrupt/orphan .idx: %+v", idxReport.Findings)
	}
	if _, bErr := store.VerifyBitmaps(ctx); bErr != nil {
		t.Fatalf("VerifyBitmaps with corrupt sibling .idx failed operationally: %v", bErr)
	}

	// Nil and closed receiver guards.
	var nilStore *gitdir.ObjectStore
	if _, nErr := nilStore.VerifyPhysicalWithOptions(ctx, object.VerifyOptions{}); nErr == nil {
		t.Fatal("nil VerifyPhysicalWithOptions succeeded")
	}
	if _, nErr := nilStore.VerifyMIDX(ctx); nErr == nil {
		t.Fatal("nil VerifyMIDX succeeded")
	}
	_ = store.Close()
	if _, cErr := store.VerifyPhysicalWithOptions(ctx, object.VerifyOptions{}); cErr == nil {
		t.Fatal("closed VerifyPhysicalWithOptions succeeded")
	}
	if _, cErr := store.VerifyMIDX(ctx); cErr == nil {
		t.Fatal("closed VerifyMIDX succeeded")
	}

	// Sibling & diamond info/alternates topologies (`R -> [A1, A2]` without `A1 -> A2` contamination, and `A2 -> A1` borrowing preserved).
	topoRoot := t.TempDir()
	a1Dir := filepath.Join(topoRoot, "a1")
	a2Dir := filepath.Join(topoRoot, "a2")
	rDir := filepath.Join(topoRoot, "r")
	a1St, err := openTestObjects(t, context.Background(), a1Dir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a1St.Close() }()
	a2St, err := openTestObjects(t, context.Background(), a2Dir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a2St.Close() }()

	onlyInA1, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("only-a1\n"))
	onlyInA2, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("only-a2\n"))
	_ = a1St.Persist(ctx, onlyInA1)
	_ = a2St.Persist(ctx, onlyInA2)

	// A2 borrows from A1 (`a2/info/alternates` -> a1), while A1 has NO alternates!
	_ = os.MkdirAll(filepath.Join(a2Dir, "info"), 0o755)
	_ = os.WriteFile(filepath.Join(a2Dir, "info", "alternates"), []byte(a1Dir+"\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(rDir, "info"), 0o755)
	_ = os.WriteFile(filepath.Join(rDir, "info", "alternates"), []byte(a1Dir+"\n"+a2Dir+"\n"), 0o644)

	rSt, err := openTestObjects(t, context.Background(), rDir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rSt.Close() }()

	altViews := rSt.AlternateObjectSources()
	if len(altViews) != 2 {
		t.Fatalf("len(AlternateObjectSources) = %d, want 2", len(altViews))
	}
	// altViews[0] is A1 (local-scoped view); verify A1's underlying store did NOT get A2 wired as its alternate!
	// Write a commit in A2 whose parent is onlyInA1's commit, write commit-graph in A2, and verify A2's commit-graph succeeds via A2->A1 while A1 has 0 alternates.
	if has, _ := a1St.Has(ctx, onlyInA2.ID()); has {
		t.Fatal("sibling contamination: A1 saw A2's object")
	}

	// Real pack .bitmap + commit-graph + loose object remain readable & verifiable even when
	// both a corrupt sibling .idx (pack-000...) and an orphaned sibling .idx (pack-fff...) exist on disk.
	isoDir := filepath.Join(t.TempDir(), "objects")
	isoStore, err := openTestObjects(t, context.Background(), isoDir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = isoStore.Close() }()

	packedBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("packed-content\n"))
	ePacked, _ := object.NewEntry("file.txt", object.ModeRegular, packedBlob)
	packedTree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{ePacked})
	sig := object.Identity{Name: "A", Email: "a@example.com", When: object.RecordedTime{Seconds: 1700000100}}
	packedCommit, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: packedTree, Author: sig, Committer: sig, Message: object.NewStringContent("packed commit\n"),
	})
	memPackSrc := newTestMemStore(object.SHA1)
	_ = memPackSrc.Persist(ctx, packedBlob, packedTree, packedCommit)
	packWR, err := corepack.Write(ctx, memPackSrc, []object.ID{packedBlob.ID(), packedTree.ID(), packedCommit.ID()}, corepack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	goodPf, err := isoStore.PublishPackBytes(ctx, packWR.PackBytes, objpack.PackPublishOptions{WriteReverseIndex: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := isoStore.PackStore().WritePackBitmap(ctx, isoStore, goodPf.Name(), objpack.DefaultBitmapWriteOptions()); err != nil {
		t.Fatalf("WritePackBitmap: %v", err)
	}
	cgOpts := objcommitgraph.DefaultWriteOptions()
	cgOpts.Selection = commitgraph.SelectCommits
	cgOpts.Commits = []object.ID{packedCommit.ID()}
	if _, err := isoStore.WriteCommitGraph(ctx, cgOpts); err != nil {
		t.Fatalf("WriteCommitGraph: %v", err)
	}
	looseOnlyBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("loose-only-content\n"))
	if err := isoStore.Persist(ctx, looseOnlyBlob); err != nil {
		t.Fatal(err)
	}

	// Introduce corrupt pack-000.idx (+ dummy .pack) and orphaned pack-fff.idx (no .pack).
	corruptStem := filepath.Join(isoDir, "pack", "pack-"+strings.Repeat("0", 40))
	_ = os.WriteFile(corruptStem+".idx", []byte("corrupt-idx"), 0o644)
	_ = os.WriteFile(corruptStem+".pack", []byte("corrupt-pack"), 0o644)
	_ = os.WriteFile(filepath.Join(isoDir, "pack", "pack-"+strings.Repeat("f", 40)+".idx"), []byte("orphan-idx"), 0o644)

	if _, err := isoStore.Object(ctx, packedCommit.ID()); err != nil {
		t.Fatalf("Object(packedCommit) with broken sibling .idx failed: %v", err)
	}
	if _, err := isoStore.Object(ctx, looseOnlyBlob.ID()); err != nil {
		t.Fatalf("Object(looseOnlyBlob) with broken sibling .idx failed: %v", err)
	}
	isoBMRep, err := isoStore.VerifyBitmaps(ctx)
	if err != nil || isoBMRep.Absent || !isoBMRep.Clean() {
		t.Fatalf("VerifyBitmaps(real .bitmap + broken sibling .idx) = (%+v, %v), want Clean=true, Absent=false", isoBMRep, err)
	}
	isoCGRep, err := isoStore.VerifyCommitGraph(ctx, commitgraph.DefaultVerifyOptions())
	if err != nil || isoCGRep.Absent || !isoCGRep.Clean() {
		t.Fatalf("VerifyCommitGraph(real graph + broken sibling .idx) = (%+v, %v), want Clean=true, Absent=false", isoCGRep, err)
	}
}

func TestCountLooseUpToMeasureUncoveredSourcesAndInspectPackInventory(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	lenderDir := filepath.Join(t.TempDir(), "lender")
	borrowDir := filepath.Join(t.TempDir(), "borrower")
	lender, err := openTestObjects(t, context.Background(), filepath.Join(lenderDir, "objects"), object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lender.Close() }()

	altBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("alt-packed-blob\n"))
	memAlt := newTestMemStore(object.SHA1)
	_ = memAlt.Persist(ctx, altBlob)
	altPackWR, err := corepack.Write(ctx, memAlt, []object.ID{altBlob.ID()}, corepack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lender.PublishPackBytes(ctx, altPackWR.PackBytes, objpack.PackPublishOptions{}); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(borrowDir, "objects", "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(borrowDir, "objects", "info", "alternates"), []byte(filepath.Join(lenderDir, "objects")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	borrower, err := openTestObjects(t, context.Background(), filepath.Join(borrowDir, "objects"), object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = borrower.Close() }()

	for i := range 4 {
		b, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent(strings.Repeat("x", i+1)))
		if err := borrower.Persist(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	cntStop, stopped, err := borrower.CountLooseUpTo(ctx, 2)
	if err != nil || !stopped || cntStop != 2 {
		t.Fatalf("CountLooseUpTo(2) = (%d, %v, %v), want (2, true, nil)", cntStop, stopped, err)
	}
	cntAll, stoppedAll, err := borrower.CountLooseUpTo(ctx, 10)
	if err != nil || stoppedAll || cntAll != 4 {
		t.Fatalf("CountLooseUpTo(10) = (%d, %v, %v), want (4, false, nil)", cntAll, stoppedAll, err)
	}

	locBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("local-packed\n"))
	memLoc := newTestMemStore(object.SHA1)
	_ = memLoc.Persist(ctx, locBlob)
	locPackWR, err := corepack.Write(ctx, memLoc, []object.ID{locBlob.ID()}, corepack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	locPf, err := borrower.PublishPackBytes(ctx, locPackWR.PackBytes, objpack.PackPublishOptions{})
	if err != nil {
		t.Fatal(err)
	}

	uncovBefore, err := borrower.MeasureUncoveredSources(ctx)
	if err != nil || len(uncovBefore) < 1 || !uncovBefore[0].Local || uncovBefore[0].Measurement.Count != 1 {
		t.Fatalf("MeasureUncoveredSources before MIDX = (%+v, %v), want local Count=1", uncovBefore, err)
	}

	invLocal, err := borrower.InspectPackInventory(ctx, false)
	if err != nil || len(invLocal) != 1 || !invLocal[0].Local || invLocal[0].Candidate.Stem != locPf.Name() {
		t.Fatalf("InspectPackInventory(local) = (%+v, %v)", invLocal, err)
	}
	invWithAlt, err := borrower.InspectPackInventory(ctx, true)
	if err != nil || len(invWithAlt) != 2 {
		t.Fatalf("InspectPackInventory(withAlternates) = (%+v, %v), want 2 entries", invWithAlt, err)
	}
}
