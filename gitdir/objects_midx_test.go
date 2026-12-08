package gitdir_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/midx"
	corepack "github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/repack"
	"github.com/greatliontech/git-go/stores/object/pack"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestFSStoreMIDXWriteVerifyFallbackAndChain(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	objectsDir := filepath.Join(repoDir, "objects")
	store, err := openTestObjects(t, context.Background(), objectsDir, object.SHA1)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	// Option validation and cancellation precedence (REQ-object-directory-midx-precedence).
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := store.WriteMIDX(cancelCtx, midx.CandidateWriteOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("WriteMIDX cancelled = %v, want context.Canceled", err)
	}
	if _, err := store.WriteMIDX(ctx, midx.CandidateWriteOptions{MaintWaitBound: -time.Second}); !errors.Is(err, midx.ErrInvalidOptions) {
		t.Fatalf("WriteMIDX negative MaintWaitBound = %v, want ErrInvalidMIDXOptions", err)
	}
	if _, err := store.WriteMIDX(ctx, midx.CandidateWriteOptions{LockWaitBound: -time.Second}); !errors.Is(err, midx.ErrInvalidOptions) {
		t.Fatalf("WriteMIDX negative LockWaitBound = %v, want ErrInvalidMIDXOptions", err)
	}
	if _, err := store.WriteMIDX(ctx, midx.CandidateWriteOptions{GeometricSplitFactor: 1}); !errors.Is(err, midx.ErrInvalidOptions) {
		t.Fatalf("WriteMIDX GeometricSplitFactor=1 = %v, want ErrInvalidMIDXOptions", err)
	}
	if _, err := store.WriteMIDX(ctx, midx.CandidateWriteOptions{Compact: true, CompactFrom: 2, CompactTo: 1}); !errors.Is(err, midx.ErrInvalidOptions) {
		t.Fatalf("WriteMIDX invalid Compact range = %v, want ErrInvalidMIDXOptions", err)
	}
	if _, err := store.WriteMIDX(ctx, midx.CandidateWriteOptions{WriteBitmap: true}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("WriteMIDX WriteBitmap without BitmapWriter = %v, want ErrCapabilityUnavailable", err)
	}

	// Publish 3 packs: pf1 (shared + unique), pf2 (shared + unique), pf3 (unique).
	t1 := time.Unix(1700000100, 0).UTC()
	t2 := time.Unix(1700000200, 0).UTC()
	t3 := time.Unix(1700000300, 0).UTC()
	pf1, objs1 := publishBlobPack(t, ctx, store, []string{"shared-blob\n", "only-in-pf1\n"}, objpack.PackPublishOptions{ModTime: t1})
	pf2, objs2 := publishBlobPack(t, ctx, store, []string{"shared-blob\n", "only-in-pf2\n"}, objpack.PackPublishOptions{ModTime: t2})
	pf3, objs3 := publishBlobPack(t, ctx, store, []string{"only-in-pf3-a\n", "only-in-pf3-b\n"}, objpack.PackPublishOptions{ModTime: t3})

	// MeasureUncovered before MIDX exists (REQ-object-directory-measure-uncovered).
	uncBefore, err := store.MeasureUncovered(ctx)
	if err != nil {
		t.Fatalf("MeasureUncovered before MIDX: %v", err)
	}
	if uncBefore.Count != 3 || uncBefore.FallbackReason == "" {
		t.Fatalf("MeasureUncovered before MIDX = %+v, want Count=3 with fallback reason", uncBefore)
	}

	// Write subset MIDX covering only pf1 and pf2 with PreferredPack=pf1, reverse index, and bitmap sidecar.
	res1, err := store.WriteMIDX(ctx, midx.CandidateWriteOptions{
		PackSubset:        []string{pf1.Name() + ".idx", pf2.Name() + ".pack"},
		PreferredPack:     pf1.Name() + ".pack",
		WriteReverseIndex: true,
		WriteBitmap:       true,
		BitmapWriter: func(_ context.Context, m *midx.Decoded, revOrder []uint32) ([]byte, error) {
			if len(m.Entries) != 3 || len(revOrder) != 3 {
				return nil, fmt.Errorf("unexpected MIDX entry/rev count: %d/%d", len(m.Entries), len(revOrder))
			}
			return []byte("BITM-custom"), nil
		},
	})
	if err != nil {
		t.Fatalf("WriteMIDX subset: %v", err)
	}
	if res1.ObjectCount != 3 || len(res1.PackNames) != 2 {
		t.Fatalf("WriteMIDX subset result = %+v, want 3 objects in 2 packs", res1)
	}
	oldRevPath := filepath.Join(objectsDir, "pack", fmt.Sprintf("multi-pack-index-%s.rev", res1.Checksum.String()))
	oldBitmapPath := filepath.Join(objectsDir, "pack", fmt.Sprintf("multi-pack-index-%s.bitmap", res1.Checksum.String()))
	if _, err := os.Stat(oldRevPath); err != nil {
		t.Fatalf("expected MIDX .rev sidecar at %s: %v", oldRevPath, err)
	}
	if _, err := os.Stat(oldBitmapPath); err != nil {
		t.Fatalf("expected MIDX .bitmap sidecar at %s: %v", oldBitmapPath, err)
	}

	// MeasureUncovered now reports pf3 as the single uncovered pack, while pf3 objects still resolve via fallback!
	uncSubset, err := store.MeasureUncovered(ctx)
	if err != nil {
		t.Fatalf("MeasureUncovered subset: %v", err)
	}
	if uncSubset.Count != 1 || !slices.Equal(uncSubset.UncoveredPackNames, []string{pf3.Name() + ".pack"}) {
		t.Fatalf("MeasureUncovered subset = %+v, want [%s.pack]", uncSubset, pf3.Name())
	}
	for _, b := range []object.Object{objs1[0], objs1[1], objs2[1], objs3[0], objs3[1]} {
		got, err := store.Object(ctx, b.ID())
		if err != nil {
			t.Fatalf("Object(%s): %v", b.ID(), err)
		}
		data, err := object.ReadAll(ctx, got)
		if err != nil || len(data) == 0 {
			t.Fatalf("ReadAll(%s) = (%d, %v)", b.ID(), len(data), err)
		}
	}

	// VerifyMIDX and VerifyPhysical succeed cleanly on valid MIDX + .rev (REQ-object-directory-midx-verify, REQ-object-directory-midx-verify-reverse, REQ-object-directory-physical-verify).
	vRep, err := store.VerifyMIDX(ctx)
	if err != nil || len(vRep.Findings) != 0 {
		t.Fatalf("VerifyMIDX = (%+v, %v), want 0 findings", vRep, err)
	}
	physRep, err := store.VerifyPhysical(ctx)
	if err != nil || len(physRep.Findings) != 0 {
		t.Fatalf("VerifyPhysical = (%+v, %v), want 0 findings", physRep, err)
	}

	// Lock contention on multi-pack-index.lock fails with ErrLockHeld (REQ-object-directory-midx-lock).
	lockPath := filepath.Join(objectsDir, "pack", "multi-pack-index.lock")
	heldLock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.WriteMIDX(ctx, midx.CandidateWriteOptions{}); !errors.Is(err, object.ErrLockHeld) {
		_ = heldLock.Close()
		_ = os.Remove(lockPath)
		t.Fatalf("WriteMIDX with held multi-pack-index.lock = %v, want ErrLockHeld", err)
	}
	// Passing SuppliedMIDXLock and SuppliedHold succeeds while borrowing both locks (REQ-object-directory-midx-hold, REQ-object-directory-midx-lock).
	var res2 midx.CandidateWriteResult
	if err := store.HoldMaintenanceLock(ctx, gc.LockShared, time.Second, lockfile.PIDLockOptions{PID: 1, Hostname: "test"}, func(lockCtx context.Context, hold gc.MaintenanceHold) error {
		if err := gc.ValidateMaintenanceHold(hold, store.StoreID()); err != nil {
			return err
		}
		var wErr error
		res2, wErr = store.WriteMIDX(lockCtx, midx.CandidateWriteOptions{
			WriteReverseIndex: true,
			SuppliedMIDXLock:  heldLock,
		})
		return wErr
	}); err != nil {
		_ = heldLock.Close()
		_ = os.Remove(lockPath)
		t.Fatalf("WriteMIDX with SuppliedHold/SuppliedMIDXLock: %v", err)
	}
	_ = heldLock.Close()
	_ = os.Remove(lockPath)

	// Superseded old .rev and .bitmap sidecars must have been cleaned up (REQ-object-directory-midx-cleanup).
	if _, err := os.Stat(oldRevPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected superseded .rev %s removed, got err=%v", oldRevPath, err)
	}
	if _, err := os.Stat(oldBitmapPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected superseded .bitmap %s removed, got err=%v", oldBitmapPath, err)
	}
	uncAll, err := store.MeasureUncovered(ctx)
	if err != nil || uncAll.Count != 0 {
		t.Fatalf("MeasureUncovered full = (%+v, %v), want Count=0", uncAll, err)
	}

	// Corrupting the MIDX .rev sidecar must be caught by both VerifyMIDX and VerifyPhysical without mutating files,
	// while reads still succeed via fallback (REQ-object-directory-midx-fallback, REQ-object-directory-midx-verify-reverse, REQ-object-directory-physical-verify).
	newRevPath := filepath.Join(objectsDir, "pack", fmt.Sprintf("multi-pack-index-%s.rev", res2.Checksum.String()))
	origRevBytes, err := os.ReadFile(newRevPath)
	if err != nil {
		t.Fatalf("ReadFile new .rev: %v", err)
	}
	corruptRev := slices.Clone(origRevBytes)
	corruptRev[len(corruptRev)-1] ^= 0xff
	_ = os.Chmod(newRevPath, 0o644)
	if err := os.WriteFile(newRevPath, corruptRev, 0o444); err != nil {
		t.Fatal(err)
	}
	if rep, err := store.VerifyMIDX(ctx); err != nil || len(rep.Findings) == 0 {
		t.Fatalf("VerifyMIDX with corrupt .rev = (%+v, %v), want damaged finding", rep, err)
	}
	if rep, err := store.VerifyPhysical(ctx); err != nil || len(rep.Findings) == 0 {
		t.Fatalf("VerifyPhysical with corrupt .rev = (%+v, %v), want damaged finding", rep, err)
	}
	_ = os.Chmod(newRevPath, 0o644)
	if err := os.WriteFile(newRevPath, origRevBytes, 0o444); err != nil {
		t.Fatal(err)
	}

	// Convert non-incremental MIDX into incremental chain, add a new pack layer, and compact to v2 (REQ-object-directory-midx-chain-convert, REQ-object-directory-midx-layer-write, REQ-object-directory-midx-compact).
	pf4, objs4 := publishBlobPack(t, ctx, store, []string{"only-in-pf4\n"}, objpack.PackPublishOptions{ModTime: t3.Add(time.Minute)})
	_ = pf4
	chainRes1, err := store.WriteMIDX(ctx, midx.CandidateWriteOptions{
		Incremental:       true,
		WriteReverseIndex: true,
	})
	if err != nil {
		t.Fatalf("WriteMIDX Incremental convert+append: %v", err)
	}
	if len(chainRes1.ChainChecksums) != 2 {
		t.Fatalf("expected 2 chain layers after converting base + appending pf4, got %+v", chainRes1)
	}
	if _, err := os.Stat(filepath.Join(objectsDir, "pack", "multi-pack-index")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected non-incremental multi-pack-index unlinked after chain conversion, got %v", err)
	}
	if rep, err := store.VerifyMIDX(ctx); err != nil || len(rep.Findings) != 0 {
		t.Fatalf("VerifyMIDX on 2-layer chain = (%+v, %v), want 0 findings", rep, err)
	}

	// ExpireMIDX and RepackMIDXBatch must refuse a multi-layer chain with ErrInvalidMIDXOptions (REQ-object-directory-midx-expire-endings, REQ-object-directory-midx-repack-endings).
	if _, err := store.ExpireMIDX(ctx, repack.RemovalRoundOptions{}); !errors.Is(err, midx.ErrInvalidOptions) {
		t.Fatalf("ExpireMIDX on multi-layer chain = %v, want ErrInvalidMIDXOptions", err)
	}
	if _, err := store.RepackMIDXBatch(ctx, 1<<20, repack.RemovalRoundOptions{}); !errors.Is(err, midx.ErrInvalidOptions) {
		t.Fatalf("RepackMIDXBatch on multi-layer chain = %v, want ErrInvalidMIDXOptions", err)
	}

	// Compact layers [0..1] into a single version-2 layer (REQ-object-directory-midx-compact).
	compRes, err := store.WriteMIDX(ctx, midx.CandidateWriteOptions{
		Compact:           true,
		CompactFrom:       0,
		CompactTo:         1,
		WriteReverseIndex: true,
	})
	if err != nil {
		t.Fatalf("WriteMIDX Compact 0..1: %v", err)
	}
	if len(compRes.ChainChecksums) != 1 {
		t.Fatalf("expected 1 compacted chain layer, got %+v", compRes)
	}
	compLayerPath := filepath.Join(objectsDir, "pack", "multi-pack-index.d", fmt.Sprintf("multi-pack-index-%s.midx", compRes.Checksum.String()))
	compLayerBytes, err := os.ReadFile(compLayerPath)
	if err != nil {
		t.Fatal(err)
	}
	decComp, err := midx.Decode(object.SHA1, compLayerBytes)
	if err != nil || decComp.Version != 2 {
		t.Fatalf("DecodeMIDX compacted layer = (v=%d, err=%v), want v=2", decComp.Version, err)
	}
	if got, err := store.Object(ctx, objs4[0].ID()); err != nil || got.ID() != objs4[0].ID() {
		t.Fatalf("Object(objs4[0]) via v2 compacted chain = (%v, %v)", got, err)
	}

	// Append a geometric layer to verify geometric layer compaction (REQ-object-directory-midx-layer-geometry, REQ-object-directory-midx-layer-compaction).
	_, _ = publishBlobPack(t, ctx, store, []string{"geom-1\n", "geom-2\n", "geom-3\n", "geom-4\n"}, objpack.PackPublishOptions{ModTime: t3.Add(2 * time.Minute)})
	geomRes, err := store.WriteMIDX(ctx, midx.CandidateWriteOptions{
		Incremental:          true,
		Geometric:            true,
		GeometricSplitFactor: 2,
		NewLayerThreshold:    100,
		WriteReverseIndex:    true,
	})
	if err != nil {
		t.Fatalf("WriteMIDX Geometric: %v", err)
	}
	if len(geomRes.ChainChecksums) == 0 {
		t.Fatalf("expected non-empty chain after geometric WriteMIDX: %+v", geomRes)
	}
}

func TestFSStoreMIDXExpireRepackAndGitInterop(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	objectsDir := filepath.Join(repoDir, "objects")
	store, err := openTestObjects(t, context.Background(), objectsDir, object.SHA1)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	// Publish pack A (older, only "dup-1", "dup-2"), pack B (newer, covers "dup-1", "dup-2", "unique-b"), and pack C (newer, "unique-c").
	tOld := time.Unix(1700000100, 0).UTC()
	tNew1 := time.Unix(1700000200, 0).UTC()
	tNew2 := time.Unix(1700000300, 0).UTC()
	pfCovered, _ := publishBlobPack(t, ctx, store, []string{"dup-1\n", "dup-2\n"}, objpack.PackPublishOptions{ModTime: tOld})
	pfCovering, objsB := publishBlobPack(t, ctx, store, []string{"dup-1\n", "dup-2\n", "unique-b\n"}, objpack.PackPublishOptions{ModTime: tNew1})
	pfOther, objsC := publishBlobPack(t, ctx, store, []string{"unique-c\n"}, objpack.PackPublishOptions{ModTime: tNew2})

	// Write single-file MIDX with .rev and PreferredPack=pfCovering; pfCovering wins all entries of pfCovered, leaving pfCovered with 0 selected MIDX entries.
	if _, err := store.WriteMIDX(ctx, midx.CandidateWriteOptions{
		PreferredPack:     pfCovering.Name() + ".pack",
		WriteReverseIndex: true,
	}); err != nil {
		t.Fatalf("WriteMIDX: %v", err)
	}

	// Precious store refuses ExpireMIDX and RepackMIDXBatch (REQ-object-removal-precious).
	store.SetPrecious(true)
	if _, err := store.ExpireMIDX(ctx, repack.RemovalRoundOptions{}); !errors.Is(err, gc.ErrRemovalRefused) {
		t.Fatalf("ExpireMIDX on precious store = %v, want ErrRemovalRefused", err)
	}
	if _, err := store.RepackMIDXBatch(ctx, 1<<20, repack.RemovalRoundOptions{}); !errors.Is(err, gc.ErrRemovalRefused) {
		t.Fatalf("RepackMIDXBatch on precious store = %v, want ErrRemovalRefused", err)
	}
	store.SetPrecious(false)

	// ExpireMIDX retires pfCovered while preserving pfCovering and pfOther, and rewrites the MIDX with sidecars (REQ-object-directory-midx-expire).
	expRes, err := store.ExpireMIDX(ctx, repack.RemovalRoundOptions{
		WriteMIDX:             true,
		WriteBitmap:           true,
		PackWriteReverseIndex: true,
		BitmapGenerator: func(_ context.Context, revOrder []uint32) ([]byte, error) {
			if len(revOrder) != 4 {
				return nil, fmt.Errorf("unexpected ExpireMIDX revOrder len %d, want 4", len(revOrder))
			}
			return []byte("BITM-expire-gitdir"), nil
		},
	})
	if err != nil {
		t.Fatalf("ExpireMIDX: %v", err)
	}
	if len(expRes.RemovedPacks) != 1 || filepath.Base(expRes.RemovedPacks[0]) != pfCovered.Name()+".pack" {
		t.Fatalf("ExpireMIDX RemovedPacks = %v, want [%s.pack]", expRes.RemovedPacks, pfCovered.Name())
	}
	if !expRes.MIDXResult.Checksum.IsSet() || expRes.MIDXResult.ObjectCount != 4 || len(expRes.MIDXResult.WrittenPaths) == 0 {
		t.Fatalf("ExpireMIDX MIDXResult = %+v, want Checksum set, ObjectCount=4, and WrittenPaths", expRes.MIDXResult)
	}
	if _, err := os.Stat(filepath.Join(objectsDir, "pack", pfCovered.Name()+".pack")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected retired pack %s unlinked", pfCovered.Name())
	}
	if vRep, vErr := store.VerifyMIDX(ctx); vErr != nil || len(vRep.Findings) != 0 {
		t.Fatalf("VerifyMIDX after ExpireMIDX = (%+v, %v), want 0 findings", vRep, vErr)
	}
	packDirEntries, err := os.ReadDir(filepath.Join(objectsDir, "pack"))
	if err != nil {
		t.Fatal(err)
	}
	hasExpBitmap := slices.ContainsFunc(packDirEntries, func(e os.DirEntry) bool {
		return filepath.Ext(e.Name()) == ".bitmap"
	})
	if !hasExpBitmap {
		t.Fatal("expected post-ExpireMIDX .bitmap sidecar on disk")
	}

	// RepackMIDXBatch combines pfCovering and pfOther under a generous budget and updates the MIDX with sidecars (REQ-object-directory-midx-repack).
	repackRes, err := store.RepackMIDXBatch(ctx, 1<<20, repack.RemovalRoundOptions{
		WriteMIDX:             true,
		WriteBitmap:           true,
		PackWriteReverseIndex: true,
		BitmapGenerator: func(_ context.Context, revOrder []uint32) ([]byte, error) {
			if len(revOrder) != 4 {
				return nil, fmt.Errorf("unexpected RepackMIDXBatch revOrder len %d, want 4", len(revOrder))
			}
			return []byte("BITM-repack-gitdir"), nil
		},
	})
	if err != nil {
		t.Fatalf("RepackMIDXBatch: %v", err)
	}
	if repackRes.Unchanged || len(repackRes.WrittenPacks) != 1 {
		t.Fatalf("RepackMIDXBatch = %+v, want 1 combined pack", repackRes)
	}
	if !repackRes.MIDXResult.Checksum.IsSet() || repackRes.MIDXResult.ObjectCount != 4 || len(repackRes.MIDXResult.WrittenPaths) == 0 {
		t.Fatalf("RepackMIDXBatch MIDXResult = %+v, want Checksum set, ObjectCount=4, and WrittenPaths", repackRes.MIDXResult)
	}
	if vRep, vErr := store.VerifyMIDX(ctx); vErr != nil || len(vRep.Findings) != 0 {
		t.Fatalf("VerifyMIDX after RepackMIDXBatch = (%+v, %v), want 0 findings", vRep, vErr)
	}
	_, _ = pfCovering, pfOther
	for _, b := range append(objsB, objsC...) {
		if has, err := store.Has(ctx, b.ID()); err != nil || !has {
			t.Fatalf("Has(%s) after RepackMIDXBatch = (%v, %v), want true", b.ID(), has, err)
		}
	}
}

func TestFSStoreMIDXChainLockErrorPropagationOnRetireAndWrite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	t0 := time.Unix(1700040000, 0).UTC()

	// 1. Contended multi-pack-index-chain.lock propagates ErrLockHeld across Delete, Repack (RetireActive),
	// Repack with KeepRedundant+WriteMIDX (WriteLocked), and WriteMIDX without unlinking the chain or packs.
	objectsDir := filepath.Join(t.TempDir(), "objects")
	store, err := openTestObjects(t, context.Background(), objectsDir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	pf1, objs1 := publishBlobPack(t, ctx, store, []string{"chain-lock-a\n"}, objpack.PackPublishOptions{ModTime: t0})
	_, _ = publishBlobPack(t, ctx, store, []string{"chain-lock-b\n"}, objpack.PackPublishOptions{ModTime: t0.Add(time.Minute)})
	incRes, err := store.WriteMIDX(ctx, midx.CandidateWriteOptions{Incremental: true})
	if err != nil || len(incRes.ChainChecksums) != 1 {
		t.Fatalf("WriteMIDX(Incremental): (%+v, %v)", incRes, err)
	}

	chainPath := filepath.Join(objectsDir, "pack", "multi-pack-index.d", "multi-pack-index-chain")
	chainLockPath := chainPath + ".lock"
	heldChainLock, err := os.OpenFile(chainLockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = heldChainLock.Close()
		_ = os.Remove(chainLockPath)
	}()

	delCtx, cancelDel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer cancelDel()
	if err := store.Delete(delCtx, objs1[0].ID()); !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, object.ErrLockHeld) {
		t.Fatalf("Delete with held multi-pack-index-chain.lock = %v, want DeadlineExceeded or ErrLockHeld", err)
	}
	if _, err := store.Repack(ctx, repack.Options{}); !errors.Is(err, object.ErrLockHeld) {
		t.Fatalf("Repack (RetireActive) with held multi-pack-index-chain.lock = %v, want ErrLockHeld", err)
	}
	if _, err := store.Repack(ctx, repack.Options{KeepRedundant: true, WriteMIDX: true}); !errors.Is(err, object.ErrLockHeld) {
		t.Fatalf("Repack (WriteLocked) with held multi-pack-index-chain.lock = %v, want ErrLockHeld", err)
	}
	if _, err := store.WriteMIDX(ctx, midx.CandidateWriteOptions{}); !errors.Is(err, object.ErrLockHeld) {
		t.Fatalf("WriteMIDX with held multi-pack-index-chain.lock = %v, want ErrLockHeld", err)
	}
	if _, stErr := os.Stat(chainPath); stErr != nil {
		t.Fatalf("expected multi-pack-index-chain preserved on lock failure: %v", stErr)
	}
	if _, stErr := os.Stat(pf1.PackPath()); stErr != nil {
		t.Fatalf("expected %s preserved after Delete chain-lock failure: %v", pf1.PackPath(), stErr)
	}

	// 2. Non-ErrNotExist stat failure on multi-pack-index.d/multi-pack-index-chain (e.g. ENOTDIR because
	// multi-pack-index.d is a regular file) propagates ErrStorageFailure instead of silently skipping chain locking.
	badDirObjects := filepath.Join(t.TempDir(), "objects")
	badStore, err := openTestObjects(t, context.Background(), badDirObjects, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	pfBad, objsBad := publishBlobPack(t, ctx, badStore, []string{"enotdir-a\n"}, objpack.PackPublishOptions{ModTime: t0})
	_, _ = publishBlobPack(t, ctx, badStore, []string{"enotdir-b\n"}, objpack.PackPublishOptions{ModTime: t0.Add(time.Minute)})
	if _, err := badStore.WriteMIDX(ctx, midx.CandidateWriteOptions{}); err != nil {
		t.Fatal(err)
	}
	chainDirBlocker := filepath.Join(badDirObjects, "pack", "multi-pack-index.d")
	if err := os.WriteFile(chainDirBlocker, []byte("not-a-directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := badStore.Delete(ctx, objsBad[0].ID()); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("Delete with regular file at multi-pack-index.d = %v, want ErrStorageFailure", err)
	}
	if _, err := badStore.Repack(ctx, repack.Options{}); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("Repack (RetireActive) with regular file at multi-pack-index.d = %v, want ErrStorageFailure", err)
	}
	if _, err := badStore.Repack(ctx, repack.Options{KeepRedundant: true, WriteMIDX: true}); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("Repack (WriteLocked) with regular file at multi-pack-index.d = %v, want ErrStorageFailure", err)
	}
	if _, err := badStore.WriteMIDX(ctx, midx.CandidateWriteOptions{}); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("WriteMIDX with regular file at multi-pack-index.d = %v, want ErrStorageFailure", err)
	}
	if _, stErr := os.Stat(filepath.Join(badDirObjects, "pack", "multi-pack-index")); stErr != nil {
		t.Fatalf("expected active multi-pack-index preserved on chain stat failure: %v", stErr)
	}
	if _, stErr := os.Stat(pfBad.PackPath()); stErr != nil {
		t.Fatalf("expected %s preserved on chain stat failure: %v", pfBad.PackPath(), stErr)
	}
}

func TestFSStoreMIDXLookupFallbackOnCorruptMIDX(t *testing.T) {
	ctx := context.Background()
	objectsDir := filepath.Join(t.TempDir(), "objects")
	store, err := openTestObjects(t, context.Background(), objectsDir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	_, objs := publishBlobPack(t, ctx, store, []string{"fallback-payload\n"}, objpack.PackPublishOptions{})
	if _, err := store.WriteMIDX(ctx, midx.CandidateWriteOptions{}); err != nil {
		t.Fatal(err)
	}

	// Corrupt pack/multi-pack-index bytes; Object() and Has() must still succeed via individual pack .idx fallback (REQ-object-directory-midx-fallback, REQ-object-directory-midx-authority).
	midxPath := filepath.Join(objectsDir, "pack", "multi-pack-index")
	_ = os.Chmod(midxPath, 0o644)
	if err := os.WriteFile(midxPath, []byte("MIDX-corrupted-bytes"), 0o444); err != nil {
		t.Fatal(err)
	}
	if has, err := store.Has(ctx, objs[0].ID()); err != nil || !has {
		t.Fatalf("Has fallback with corrupt MIDX = (%v, %v), want (true, nil)", has, err)
	}
	gotObj, err := store.Object(ctx, objs[0].ID())
	if err != nil {
		t.Fatalf("Object fallback with corrupt MIDX: %v", err)
	}
	gotBytes, err := object.ReadAll(ctx, gotObj)
	if err != nil || !bytes.Equal(gotBytes, []byte("fallback-payload\n")) {
		t.Fatalf("ReadAll fallback = (%q, %v)", gotBytes, err)
	}

	// Incremental WriteMIDX on a corrupt existing pack/multi-pack-index must fail with ErrCorrupt
	// without unlinking the corrupt file for inspection.
	if _, err := store.WriteMIDX(ctx, midx.CandidateWriteOptions{Incremental: true}); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("WriteMIDX(Incremental) with corrupt single MIDX = %v, want ErrCorrupt", err)
	}
	if _, stErr := os.Stat(midxPath); stErr != nil {
		t.Fatalf("expected corrupt single multi-pack-index left on disk after failed incremental conversion: %v", stErr)
	}
}

func TestFSStoreMIDXCompactedPseudoPackOrderSubsequentRevRewriteAndPrecedence(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	objectsDir := filepath.Join(repoDir, "objects")
	store, err := openTestObjects(t, context.Background(), objectsDir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}

	// Publish two packs for layer 0 and assign mtimes so the lexically GREATER .idx basename is OLDER
	// (putting layer 0's preferred pack at PNAM index 1 rather than 0!).
	pA, _ := publishBlobPack(t, ctx, store, []string{"l0-shared\n", "l0-a\n"}, objpack.PackPublishOptions{})
	pB, _ := publishBlobPack(t, ctx, store, []string{"l0-b\n"}, objpack.PackPublishOptions{})
	olderPack, newerPack := pA, pB
	if pA.Name() < pB.Name() {
		olderPack, newerPack = pB, pA
	}
	t0 := time.Unix(1700010000, 0).UTC()
	for _, ext := range []string{".pack", ".idx"} {
		if err := os.Chtimes(filepath.Join(objectsDir, "pack", olderPack.Name()+ext), t0, t0); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(filepath.Join(objectsDir, "pack", newerPack.Name()+ext), t0.Add(10*time.Minute), t0.Add(10*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}

	// Layer 0 (incremental + reverse index): preferred pack is olderPack (at PNAM index 1 in v1).
	if _, err := store.WriteMIDX(ctx, midx.CandidateWriteOptions{
		Incremental:       true,
		WriteReverseIndex: true,
	}); err != nil {
		t.Fatalf("WriteMIDX layer 0: %v", err)
	}

	// Layer 1: contains BOTH a cross-layer duplicate ("l0-shared\n") and new objects so compacting [0..1]
	// deduplicates "l0-shared\n" and shrinks precedingObjects for layer 2, requiring layer 2's .rev to be rewritten!
	_, _ = publishBlobPack(t, ctx, store, []string{"l0-shared\n", "l1-only\n", "l1-extra\n"}, objpack.PackPublishOptions{
		ModTime: t0.Add(20 * time.Minute),
	})
	if _, err := store.WriteMIDX(ctx, midx.CandidateWriteOptions{
		Incremental:       true,
		WriteReverseIndex: true,
	}); err != nil {
		t.Fatalf("WriteMIDX layer 1: %v", err)
	}

	// Layer 2: incremental with both .rev and .bitmap via BitmapWriter!
	_, _ = publishBlobPack(t, ctx, store, []string{"l2-only\n"}, objpack.PackPublishOptions{
		ModTime: t0.Add(30 * time.Minute),
	})
	l2Res, err := store.WriteMIDX(ctx, midx.CandidateWriteOptions{
		Incremental:       true,
		WriteReverseIndex: true,
		WriteBitmap:       true,
		BitmapWriter: func(_ context.Context, m *midx.Decoded, rev []uint32) ([]byte, error) {
			if len(rev) != len(m.Entries) {
				return nil, fmt.Errorf("unexpected rev len %d vs entries %d", len(rev), len(m.Entries))
			}
			return []byte("BITM-layer2-stub"), nil
		},
	})
	if err != nil {
		t.Fatalf("WriteMIDX layer 2: %v", err)
	}
	l2BitmapPath := filepath.Join(objectsDir, "pack", "multi-pack-index.d", fmt.Sprintf("multi-pack-index-%s.bitmap", l2Res.Checksum))
	if !slices.Contains(l2Res.WrittenPaths, l2BitmapPath) {
		t.Fatalf("expected %s in WrittenPaths %v", l2BitmapPath, l2Res.WrittenPaths)
	}
	if _, stErr := os.Stat(l2BitmapPath); stErr != nil {
		t.Fatalf("missing incremental layer bitmap %s: %v", l2BitmapPath, stErr)
	}

	// Compact layers [0..1] with WriteReverseIndex + WriteBitmap:
	// olderPack (lexically greater in layer 0!) MUST be placed at PNAM[0] in the v2 compacted MIDX so
	// preferredPackIndex == 0 matches pseudo-pack order!
	compRes, err := store.WriteMIDX(ctx, midx.CandidateWriteOptions{
		Compact:           true,
		CompactFrom:       0,
		CompactTo:         1,
		WriteReverseIndex: true,
		WriteBitmap:       true,
		BitmapWriter: func(_ context.Context, _ *midx.Decoded, _ []uint32) ([]byte, error) {
			return []byte("BITM-compacted-stub"), nil
		},
	})
	if err != nil {
		t.Fatalf("WriteMIDX compact [0..1]: %v", err)
	}
	compBitmapPath := filepath.Join(objectsDir, "pack", "multi-pack-index.d", fmt.Sprintf("multi-pack-index-%s.bitmap", compRes.Checksum))
	if !slices.Contains(compRes.WrittenPaths, compBitmapPath) {
		t.Fatalf("expected %s in compacted WrittenPaths %v", compBitmapPath, compRes.WrittenPaths)
	}
	compMIDXPath := filepath.Join(objectsDir, "pack", "multi-pack-index.d", fmt.Sprintf("multi-pack-index-%s.midx", compRes.Checksum))
	compBytes, err := os.ReadFile(compMIDXPath)
	if err != nil {
		t.Fatal(err)
	}
	compDecoded, err := midx.Decode(object.SHA1, compBytes)
	if err != nil {
		t.Fatalf("DecodeMIDX(compacted): %v", err)
	}
	if compDecoded.Version != 2 || len(compDecoded.PackNames) != 3 || compDecoded.PackNames[0] != olderPack.Name()+".idx" {
		t.Fatalf("compacted v2 PackNames = %v (version=%d), want %s.idx first for pseudo-pack order", compDecoded.PackNames, compDecoded.Version, olderPack.Name())
	}

	vRep, err := store.VerifyMIDX(ctx)
	if err != nil || len(vRep.Findings) != 0 {
		t.Fatalf("VerifyMIDX after compact = (%+v, %v), want 0 findings", vRep, err)
	}

	// ExpireMIDX must validate RemovalRoundOptions (e.g. negative HoldBound -> ErrInvalidRewriteSelection) ahead of context cancellation!
	cancCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := store.ExpireMIDX(cancCtx, repack.RemovalRoundOptions{HoldBound: -time.Second}); !errors.Is(err, repack.ErrInvalidRewriteSelection) {
		t.Fatalf("ExpireMIDX(cancelled, HoldBound<0) = %v, want ErrInvalidRewriteSelection ahead of context.Canceled", err)
	}

	// Sub-check: 3-layer chain with an actual cross-layer duplicate object ID between layers 0 and 1,
	// so compacting [0..1] shrinks precedingObjects for layer 2 from 3 to 2 and MUST rewrite layer 2's .rev!
	dupRepoDir := t.TempDir()
	dupObjDir := filepath.Join(dupRepoDir, "objects")
	dupStore, err := openTestObjects(t, context.Background(), dupObjDir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	dpPref, _ := publishBlobPack(t, ctx, dupStore, []string{"only-pref\n"}, objpack.PackPublishOptions{ModTime: t0})
	dpOther, _ := publishBlobPack(t, ctx, dupStore, []string{"dup-x\n"}, objpack.PackPublishOptions{ModTime: t0.Add(30 * time.Second)})
	dp1, _ := publishBlobPack(t, ctx, dupStore, []string{"dup-x\n"}, objpack.PackPublishOptions{ModTime: t0.Add(time.Minute)})
	dp2, _ := publishBlobPack(t, ctx, dupStore, []string{"only-2\n"}, objpack.PackPublishOptions{ModTime: t0.Add(2 * time.Minute)})

	chainDir := filepath.Join(dupObjDir, "pack", "multi-pack-index.d")
	_ = os.MkdirAll(chainDir, 0o777)
	// Layer 0 covers dpPref (older, preferred) + dpOther (newer, holds "dup-x\n").
	sum0Res, err := dupStore.WriteMIDX(ctx, midx.CandidateWriteOptions{
		Incremental:       true,
		PackSubset:        []string{dpPref.Name() + ".idx", dpOther.Name() + ".idx"},
		WriteReverseIndex: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	sum0 := sum0Res.Checksum
	writeManualLayer := func(pf *objpack.Packfile, prec uint32) object.ID {
		var mEntries []midx.Entry
		for _, ie := range pf.Index().Entries {
			mEntries = append(mEntries, midx.Entry{ID: ie.ID, PackIndex: 0, Offset: ie.Offset})
		}
		mBytes, mSum, mErr := midx.Encode(object.SHA1, 1, []string{pf.Name() + ".idx"}, mEntries)
		if mErr != nil {
			t.Fatal(mErr)
		}
		rBytes, rErr := midx.EncodeReverseIndex(object.SHA1, mEntries, 0, prec, mSum)
		if rErr != nil {
			t.Fatal(rErr)
		}
		if err := os.WriteFile(filepath.Join(chainDir, fmt.Sprintf("multi-pack-index-%s.midx", mSum)), mBytes, 0o444); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(chainDir, fmt.Sprintf("multi-pack-index-%s.rev", mSum)), rBytes, 0o444); err != nil {
			t.Fatal(err)
		}
		return mSum
	}
	sum1 := writeManualLayer(dp1, 2) // 1 entry ("dup-x\n" duplicated across non-preferred dpOther and dp1!)
	sum2 := writeManualLayer(dp2, 3) // precedingObjects = 2 + 1 = 3 before compacting [0..1]!
	chainFilePath := filepath.Join(chainDir, "multi-pack-index-chain")
	_ = os.Chmod(chainFilePath, 0o644)
	if err := os.WriteFile(chainFilePath, midx.FormatChain([]object.ID{sum0, sum1, sum2}), 0o444); err != nil {
		t.Fatal(err)
	}

	if _, err := dupStore.WriteMIDX(ctx, midx.CandidateWriteOptions{
		Compact:           true,
		CompactFrom:       0,
		CompactTo:         1,
		WriteReverseIndex: true,
	}); err != nil {
		t.Fatalf("compact [0..1] with cross-layer duplicate: %v", err)
	}
	dupRep, err := dupStore.VerifyMIDX(ctx)
	if err != nil || len(dupRep.Findings) != 0 {
		t.Fatalf("VerifyMIDX after cross-layer duplicate compact = (%+v, %v), want 0 findings", dupRep, err)
	}
}

func TestFSStoreOneLayerIncrementalMIDXExpireRepackAndCorruptDetection(t *testing.T) {
	ctx := context.Background()
	t0 := time.Unix(1700030000, 0).UTC()

	// 1. ExpireMIDX on a 1-layer incremental MIDX chain expires covered 0-selected packs.
	expRepoDir := t.TempDir()
	expObjDir := filepath.Join(expRepoDir, "objects")
	expStore, err := openTestObjects(t, context.Background(), expObjDir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = publishBlobPack(t, ctx, expStore, []string{"inc1-shared\n", "inc1-extra\n"}, objpack.PackPublishOptions{ModTime: t0})
	pCovered, _ := publishBlobPack(t, ctx, expStore, []string{"inc1-shared\n"}, objpack.PackPublishOptions{ModTime: t0.Add(time.Minute)})
	incRes, err := expStore.WriteMIDX(ctx, midx.CandidateWriteOptions{
		Incremental:       true,
		WriteReverseIndex: true,
	})
	if err != nil {
		t.Fatalf("WriteMIDX(Incremental 1-layer): %v", err)
	}
	if len(incRes.ChainChecksums) != 1 {
		t.Fatalf("expected 1-layer chain, got %v", incRes.ChainChecksums)
	}
	expRound, err := expStore.ExpireMIDX(ctx, repack.RemovalRoundOptions{})
	if err != nil {
		t.Fatalf("ExpireMIDX on 1-layer incremental chain: %v", err)
	}
	if !expRound.RoundResult.Switched || len(expRound.RemovedPacks) != 1 || filepath.Base(expRound.RemovedPacks[0]) != pCovered.Name()+".pack" {
		t.Fatalf("ExpireMIDX on 1-layer chain = %+v, want pCovered retired", expRound)
	}
	if vRep, vErr := expStore.VerifyMIDX(ctx); vErr != nil || len(vRep.Findings) != 0 {
		t.Fatalf("VerifyMIDX after 1-layer ExpireMIDX = (%+v, %v)", vRep, vErr)
	}

	// 2. RepackMIDXBatch (and direct RunRemovalRound RewriteMIDXBatch) on a 1-layer incremental chain repacks >=2 packs,
	// whereas a >1-layer chain fails with ErrInvalidMIDXOptions on direct RunRemovalRound RewriteMIDXBatch too.
	repObjDir := filepath.Join(t.TempDir(), "objects")
	repStore, err := openTestObjects(t, context.Background(), repObjDir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = publishBlobPack(t, ctx, repStore, []string{"rep1-a\n"}, objpack.PackPublishOptions{ModTime: t0})
	_, _ = publishBlobPack(t, ctx, repStore, []string{"rep1-b\n"}, objpack.PackPublishOptions{ModTime: t0.Add(time.Minute)})
	if _, err := repStore.WriteMIDX(ctx, midx.CandidateWriteOptions{Incremental: true, WriteReverseIndex: true}); err != nil {
		t.Fatalf("WriteMIDX(Incremental 1-layer for repack): %v", err)
	}
	repRes, err := repStore.RepackMIDXBatch(ctx, 0, repack.RemovalRoundOptions{})
	if err != nil {
		t.Fatalf("RepackMIDXBatch on 1-layer incremental chain: %v", err)
	}
	if len(repRes.WrittenPacks) != 1 || len(repRes.SelectedPacks) != 2 {
		t.Fatalf("RepackMIDXBatch on 1-layer chain = %+v, want 1 written and 2 selected", repRes)
	}

	// Add a second incremental layer (making a 2-layer chain) and verify direct RunRemovalRound(RewriteMIDXBatch) refuses with ErrInvalidMIDXOptions.
	if _, err := repStore.WriteMIDX(ctx, midx.CandidateWriteOptions{Incremental: true}); err != nil {
		t.Fatalf("WriteMIDX layer 0 after repack: %v", err)
	}
	_, _ = publishBlobPack(t, ctx, repStore, []string{"rep1-c\n"}, objpack.PackPublishOptions{ModTime: t0.Add(2 * time.Minute)})
	twoLayerRes, err := repStore.WriteMIDX(ctx, midx.CandidateWriteOptions{Incremental: true})
	if err != nil || len(twoLayerRes.ChainChecksums) != 2 {
		t.Fatalf("WriteMIDX layer 1 = (%+v, %v), want 2 layers", twoLayerRes, err)
	}
	if _, err := repStore.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention: gc.RetentionRetainAll,
		Rewrite:   repack.RewriteMIDXBatch,
	}); !errors.Is(err, midx.ErrInvalidOptions) {
		t.Fatalf("RunRemovalRound(RewriteMIDXBatch) on 2-layer chain = %v, want ErrInvalidMIDXOptions", err)
	}

	// 3. Corrupt or missing 1-layer .midx file must fail with ErrCorrupt on ExpireMIDX, RepackMIDXBatch, and RewriteMIDXBatch.
	corObjDir := filepath.Join(t.TempDir(), "objects")
	corStore, err := openTestObjects(t, context.Background(), corObjDir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = publishBlobPack(t, ctx, corStore, []string{"cor-a\n"}, objpack.PackPublishOptions{ModTime: t0})
	_, _ = publishBlobPack(t, ctx, corStore, []string{"cor-b\n"}, objpack.PackPublishOptions{ModTime: t0.Add(time.Minute)})
	corMIDXRes, err := corStore.WriteMIDX(ctx, midx.CandidateWriteOptions{Incremental: true})
	if err != nil {
		t.Fatal(err)
	}
	layerMIDXPath := filepath.Join(corObjDir, "pack", "multi-pack-index.d", fmt.Sprintf("multi-pack-index-%s.midx", corMIDXRes.Checksum))
	_ = os.Chmod(layerMIDXPath, 0o644)
	if err := os.WriteFile(layerMIDXPath, []byte("corrupt-midx-layer"), 0o444); err != nil {
		t.Fatal(err)
	}
	if _, err := corStore.ExpireMIDX(ctx, repack.RemovalRoundOptions{}); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("ExpireMIDX with corrupt 1-layer .midx = %v, want ErrCorrupt", err)
	}
	if _, err := corStore.RepackMIDXBatch(ctx, 0, repack.RemovalRoundOptions{}); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("RepackMIDXBatch with corrupt 1-layer .midx = %v, want ErrCorrupt", err)
	}
	_ = os.Chmod(layerMIDXPath, 0o644)
	if err := os.Remove(layerMIDXPath); err != nil {
		t.Fatal(err)
	}
	if _, err := corStore.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention: gc.RetentionRetainAll,
		Rewrite:   repack.RewriteMIDXBatch,
	}); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("RunRemovalRound(RewriteMIDXBatch) with missing 1-layer .midx = %v, want ErrCorrupt", err)
	}

	// 4. Direct RunRemovalRound(RewriteMIDXBatch) validates referenced pack presence and .idx offsets against MIDX.
	valObjDir := filepath.Join(t.TempDir(), "objects")
	valStore, err := openTestObjects(t, context.Background(), valObjDir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	pfValA, objsValA := publishBlobPack(t, ctx, valStore, []string{"val-a1\n", "val-a2\n"}, objpack.PackPublishOptions{ModTime: t0})
	_, _ = publishBlobPack(t, ctx, valStore, []string{"val-b1\n"}, objpack.PackPublishOptions{ModTime: t0.Add(time.Minute)})
	if _, err := valStore.WriteMIDX(ctx, midx.CandidateWriteOptions{}); err != nil {
		t.Fatal(err)
	}

	// Corrupt .idx offset for objsValA[0] (valid .idx v2 file with shifted offset) -> direct RewriteMIDXBatch must return ErrCorrupt.
	idxPathA := filepath.Join(valObjDir, "pack", pfValA.Name()+".idx")
	origIdxBytes, err := os.ReadFile(idxPathA)
	if err != nil {
		t.Fatal(err)
	}
	decIdx, err := corepack.DecodeIndex(object.SHA1, origIdxBytes)
	if err != nil {
		t.Fatal(err)
	}
	tamperedEntries := slices.Clone(decIdx.Entries)
	for i := range tamperedEntries {
		if tamperedEntries[i].ID == objsValA[0].ID() {
			tamperedEntries[i].Offset += 4
		}
	}
	tamperedIdxBytes, err := corepack.EncodeIndexV2(object.SHA1, tamperedEntries, decIdx.PackChecksum)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(idxPathA, 0o644)
	if err := os.WriteFile(idxPathA, tamperedIdxBytes, 0o444); err != nil {
		t.Fatal(err)
	}
	futureTime := time.Now().Add(5 * time.Minute)
	_ = os.Chtimes(idxPathA, futureTime, futureTime)
	valStoreReloaded, err := openTestObjects(t, context.Background(), valObjDir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := valStoreReloaded.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention:  gc.RetentionRetainAll,
		Rewrite:    repack.RewriteMIDXBatch,
		BatchBound: 1,
	}); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("RunRemovalRound(RewriteMIDXBatch, BatchBound=1) with mismatched .idx offset = %v, want ErrCorrupt", err)
	}

	// Delete referenced .idx/.pack altogether -> direct RewriteMIDXBatch must return ErrCorrupt even when BatchBound selects no batch.
	packPathA := filepath.Join(valObjDir, "pack", pfValA.Name()+".pack")
	_ = os.Chmod(idxPathA, 0o644)
	_ = os.Remove(idxPathA)
	_ = os.Chmod(packPathA, 0o644)
	_ = os.Remove(packPathA)
	if _, err := valStoreReloaded.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention:  gc.RetentionRetainAll,
		Rewrite:    repack.RewriteMIDXBatch,
		BatchBound: 1,
	}); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("RunRemovalRound(RewriteMIDXBatch, BatchBound=1) with absent referenced pack = %v, want ErrCorrupt", err)
	}
}

func FuzzFSMIDXWriteVerifyAndCompact(f *testing.F) {
	f.Add([]byte{0x02, 0x01, 0x03})
	f.Add([]byte{0x03, 0x02, 0x01})
	f.Fuzz(func(t *testing.T, spec []byte) {
		ctx := context.Background()
		objectsDir := filepath.Join(t.TempDir(), "objects")
		store, err := openTestObjects(t, context.Background(), objectsDir, object.SHA1)
		if err != nil {
			t.Fatal(err)
		}
		nPacks := int(len(spec)%3) + 1
		var chainSums []object.ID
		for i := range nPacks {
			bVal := byte(i)
			if i < len(spec) {
				bVal = spec[i]
			}
			payload := fmt.Sprintf("fuzz-midx-%d-%d\n", i, bVal)
			_, _ = publishBlobPack(t, ctx, store, []string{payload}, objpack.PackPublishOptions{
				ModTime: time.Unix(1700020000+int64(bVal)*60, 0).UTC(),
			})
			res, wErr := store.WriteMIDX(ctx, midx.CandidateWriteOptions{
				Incremental:       len(spec)%2 == 0,
				WriteReverseIndex: true,
			})
			if wErr != nil {
				t.Fatalf("WriteMIDX: %v", wErr)
			}
			chainSums = res.ChainChecksums
		}
		if len(chainSums) >= 2 {
			if _, cErr := store.WriteMIDX(ctx, midx.CandidateWriteOptions{
				Compact:           true,
				CompactFrom:       0,
				CompactTo:         len(chainSums) - 1,
				WriteReverseIndex: true,
			}); cErr != nil {
				t.Fatalf("WriteMIDX compact: %v", cErr)
			}
		}
		rep, vErr := store.VerifyMIDX(ctx)
		if vErr != nil || len(rep.Findings) != 0 {
			t.Fatalf("VerifyMIDX findings=%v err=%v", rep.Findings, vErr)
		}
	})
}
