package objmidx_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/repack"
	"github.com/greatliontech/git-go/stores/object/midx"
)

func TestMIDXStoreSingleChainCachingAndBitmapCapabilityCheck(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	packDir := t.TempDir()

	ps := newTestPackSource(packDir, object.SHA1)

	b1, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("midx blob 1")))
	if err != nil {
		t.Fatal(err)
	}
	b2, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("midx blob 2")))
	if err != nil {
		t.Fatal(err)
	}
	ps.persistPack(t, ctx, b1)
	ps.persistPack(t, ctx, b2)

	if def := midx.DefaultCandidateWriteOptions(); def.GeometricSplitFactor != 2 || def.NewLayerThreshold != 8 {
		t.Fatalf("DefaultCandidateWriteOptions() = %+v", def)
	}
	ms, err := objmidx.Open(context.Background(), packDir, object.SHA1, ps, objmidx.Options{
		SharedPerm: fsio.SharedPerm{},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Preflight BitmapGenerator capability check: WriteBitmap=true without BitmapWriter fails immediately.
	if _, _, err := midx.ValidateCandidateWriteOptions(midx.CandidateWriteOptions{
		WriteBitmap: true,
	}, ""); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("expected ErrCapabilityUnavailable when WriteBitmap=true and BitmapWriter=nil, got %v", err)
	}
	if _, stErr := os.Stat(filepath.Join(packDir, "multi-pack-index")); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("expected no multi-pack-index file after preflight failure, got %v", stErr)
	}

	// Failing BitmapWriter must not publish an empty .bitmap file on disk.
	candsForFail := candidatesFromPacks(t, packDir, ps.handles())
	bmFail := errors.New("bitmap generation failed")
	if _, err := ms.WriteCandidates(ctx, candsForFail, midx.CandidateWriteOptions{
		WriteBitmap: true,
		BitmapWriter: func(_ context.Context, _ *midx.Decoded, _ []uint32) ([]byte, error) {
			return nil, bmFail
		},
	}, 2, 8); !errors.Is(err, bmFail) {
		t.Fatalf("WriteCandidates with failing BitmapWriter = %v, want %v", err, bmFail)
	}
	bmMatches, err := filepath.Glob(filepath.Join(packDir, "*.bitmap"))
	if err != nil || len(bmMatches) != 0 {
		t.Fatalf("failing BitmapWriter published unexpected .bitmap files: %v (err=%v)", bmMatches, err)
	}
	_ = os.Remove(filepath.Join(packDir, "multi-pack-index"))
	revMatches, _ := filepath.Glob(filepath.Join(packDir, "*.rev"))
	for _, rp := range revMatches {
		_ = os.Remove(rp)
	}

	// Write single-file MIDX with reverse index and bitmap sidecars.
	bitmapCalled := false
	cands := candidatesFromPacks(t, packDir, ps.handles())
	sf, nlt, err := midx.ValidateCandidateWriteOptions(midx.CandidateWriteOptions{
		WriteReverseIndex: true,
		WriteBitmap:       true,
		BitmapWriter: func(_ context.Context, m *midx.Decoded, _ []uint32) ([]byte, error) {
			bitmapCalled = true
			return append([]byte("BITM\x00\x01"), m.Checksum.RawBytes()...), nil
		},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	res, err := ms.WriteCandidates(ctx, cands, midx.CandidateWriteOptions{
		WriteReverseIndex: true,
		WriteBitmap:       true,
		BitmapWriter: func(_ context.Context, m *midx.Decoded, _ []uint32) ([]byte, error) {
			bitmapCalled = true
			return append([]byte("BITM\x00\x01"), m.Checksum.RawBytes()...), nil
		},
	}, sf, nlt)
	if err != nil {
		t.Fatalf("WriteCandidates single MIDX: %v", err)
	}
	if !bitmapCalled || len(res.WrittenPaths) != 3 || res.ObjectCount != 2 {
		t.Fatalf("unexpected CandidateWriteResult: %+v (bitmapCalled=%v)", res, bitmapCalled)
	}

	lookupWith := func(packs []midx.PackHandle, id object.ID) bool {
		single, layers := ms.ActiveMIDX()
		if single != nil {
			layers = []*midx.Decoded{single}
		}
		activeMap := midx.BuildPackHandleMap(packs)
		verified := midx.VerifiedLayers(layers, activeMap)
		_, _, _, ok := midx.LookupInLayers(id, verified, activeMap)
		return ok
	}

	// Lookup twice (second lookup hits the stat-cached DecodedMIDX).
	for range 2 {
		if !lookupWith(ps.MIDXPacks(), b1.ID()) {
			t.Fatalf("expected LookupInLayers(b1) to succeed")
		}
	}

	meas, err := ms.MeasureUncoveredDir(ctx)
	if err != nil || meas.Count != 0 || len(meas.UncoveredPackNames) != 0 {
		t.Fatalf("MeasureUncoveredDir = %+v, %v", meas, err)
	}

	rep, err := ms.VerifyPhysical(ctx)
	if err != nil || len(rep.Findings) != 0 {
		t.Fatalf("VerifyPhysical: findings=%+v, err=%v", rep.Findings, err)
	}
	var revRep object.VerifyReport
	if err := ms.VerifyActiveReverseIndexesDir(ctx, &revRep); err != nil || len(revRep.Findings) != 0 {
		t.Fatalf("VerifyActiveReverseIndexesDir findings=%+v, err=%v", revRep.Findings, err)
	}

	// Add a third pack and test incremental MIDX chain.
	_ = os.Remove(res.Path)
	b3, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("midx blob 3")))
	if err != nil {
		t.Fatal(err)
	}
	ps.persistPack(t, ctx, b3)
	allPacks := ps.handles()
	allCands := candidatesFromPacks(t, packDir, allPacks)

	incRes1, err := ms.WriteCandidates(ctx, allCands[:2], midx.CandidateWriteOptions{
		Incremental: true,
	}, 2, 8)
	if err != nil || len(incRes1.ChainChecksums) != 1 {
		t.Fatalf("incremental WriteCandidates 1: %+v, %v", incRes1, err)
	}
	incRes2, err := ms.WriteCandidates(ctx, allCands, midx.CandidateWriteOptions{
		Incremental: true,
	}, 2, 8)
	if err != nil || len(incRes2.ChainChecksums) != 2 {
		t.Fatalf("incremental WriteCandidates 2: %+v, %v", incRes2, err)
	}

	for _, id := range []object.ID{b1.ID(), b2.ID(), b3.ID()} {
		if !lookupWith(ps.MIDXPacks(), id) {
			t.Fatalf("expected LookupInLayers(%s) to succeed across incremental MIDX chain", id)
		}
	}

	// If the base layer (layer 0) references a pack absent from activePacks,
	// VerifiedLayers must truncate the chain at layer 0 rather than consulting layer 1
	// even when layer 1's own pack (allPacks[2]) is present.
	if lookupWith([]midx.PackHandle{allPacks[2]}, b3.ID()) {
		t.Fatal("expected LookupInLayers to reject layer 1 when older layer 0 references an absent pack")
	}

	// If the newer layer (layer 1) is corrupted on disk, ActiveMIDX keeps
	// the valid older prefix (layer 0).
	layer1Path := filepath.Join(packDir, "multi-pack-index.d", "multi-pack-index-"+incRes2.Checksum.String()+".midx")
	layer1Bytes, err := os.ReadFile(layer1Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(layer1Path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(layer1Path, []byte("corrupt-layer"), 0o644); err != nil {
		t.Fatal(err)
	}
	ms.InvalidateCache()
	if !lookupWith(ps.MIDXPacks(), b1.ID()) {
		t.Fatal("expected LookupInLayers(b1) to succeed from valid older layer 0 when layer 1 is corrupt")
	}
	if lookupWith(ps.MIDXPacks(), b3.ID()) {
		t.Fatal("expected LookupInLayers(b3) from corrupt layer 1 to fail")
	}
	if err := os.WriteFile(layer1Path, layer1Bytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(layer1Path, 0o444); err != nil {
		t.Fatal(err)
	}
	ms.InvalidateCache()

	// Preflight option errors must not create a non-existent packDir on disk.
	nonExistentDir := filepath.Join(t.TempDir(), "should-not-be-created")
	msNoDir, err := objmidx.Open(context.Background(), nonExistentDir, object.SHA1, nil, objmidx.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := msNoDir.WriteCandidates(ctx, allCands, midx.CandidateWriteOptions{
		PreferredPack: "pack-nonexistent.idx",
	}, 2, 8); !errors.Is(err, midx.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidMIDXOptions for missing PreferredPack, got %v", err)
	}
	if _, err := msNoDir.WriteCandidates(ctx, nil, midx.CandidateWriteOptions{}, 2, 8); !errors.Is(err, midx.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidMIDXOptions for empty packs, got %v", err)
	}
	if _, stErr := os.Stat(nonExistentDir); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("expected nonExistentDir not to be created on preflight failure, got %v", stErr)
	}

	chainRep, err := ms.VerifyPhysical(ctx)
	if err != nil || len(chainRep.Findings) != 0 {
		t.Fatalf("VerifyPhysical chain: findings=%+v, err=%v", chainRep.Findings, err)
	}

	needRetire, chainRef := ms.NeedsRetireForPackStems(map[string]bool{allPacks[0].Name(): true})
	if needRetire || !chainRef {
		t.Fatalf("NeedsRetireForPackStems = (%v, %v), want (false, true)", needRetire, chainRef)
	}
	if _, _, err := ms.CleanupInactiveChecksums(ctx, nil, false); err != nil {
		t.Fatalf("CleanupInactiveChecksums: %v", err)
	}
	if lookupWith(ps.MIDXPacks(), b1.ID()) {
		t.Fatal("expected LookupInLayers to return false after CleanupInactiveChecksums")
	}
}

func TestMIDXStoreDirectLockingAndMIDXHost(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	packDir := t.TempDir()

	ps := newTestPackSource(packDir, object.SHA1)
	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("midx-host-1\n"))
	b2, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("midx-host-2\n"))
	ps.persistPack(t, ctx, b1)
	ps.persistPack(t, ctx, b2)

	ms, err := objmidx.Open(context.Background(), packDir, object.SHA1, ps, objmidx.Options{
		SharedPerm:   fsio.SharedPerm{},
		CompanionPID: 4242,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Direct Write acquires and releases multi-pack-index.lock automatically.
	wRes, err := ms.Write(ctx, midx.DefaultCandidateWriteOptions())
	if err != nil || wRes.ObjectCount != 2 {
		t.Fatalf("ms.Write = (%+v, %v), want ObjectCount=2", wRes, err)
	}
	if len(ms.ActiveLayers()) != 1 {
		t.Fatalf("ActiveLayers() = %d, want 1", len(ms.ActiveLayers()))
	}

	// Holding AcquireLock blocks a concurrent Write without SuppliedMIDXLock with LockHeldError.
	lf, err := ms.AcquireLock(ctx, 0)
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	if _, err := ms.Write(ctx, midx.CandidateWriteOptions{}); !errors.Is(err, object.ErrLockHeld) {
		_ = lf.Close()
		t.Fatalf("expected ErrLockHeld while AcquireLock held, got %v", err)
	}

	// WriteLocked succeeds while caller holds lf.
	wlRes, err := ms.WriteLocked(ctx, repack.MIDXWriteSpec{WriteReverseIndex: true})
	_ = lf.Close()
	if err != nil || wlRes.ObjectCount != 2 {
		t.Fatalf("WriteLocked = (%+v, %v), want ObjectCount=2", wlRes, err)
	}
	if !ms.NeedsRetireForStems(map[string]bool{ps.handles()[0].Name(): true}) {
		t.Fatal("expected NeedsRetireForStems to return true for covered pack")
	}
	removed, err := ms.RetireActive(ctx, 0)
	if err != nil || len(removed) == 0 {
		t.Fatalf("RetireActive = (%v, %v), want non-empty removed paths", removed, err)
	}

	// Incremental chain retirement must unlink multi-pack-index-chain BEFORE any
	// multi-pack-index-<hex>.midx layer file (even when <hex> starts with '0'..'b').
	if _, err := ms.Write(ctx, midx.CandidateWriteOptions{Incremental: true}); err != nil {
		t.Fatalf("Write(Incremental): %v", err)
	}
	chainRemoved, err := ms.RetireActive(ctx, 0)
	if err != nil || len(chainRemoved) < 2 {
		t.Fatalf("RetireActive(chain) = (%v, %v), want >= 2 removed paths", chainRemoved, err)
	}
	chainIdx, firstLayerIdx := -1, -1
	for i, p := range chainRemoved {
		base := filepath.Base(p)
		if base == "multi-pack-index-chain" && chainIdx < 0 {
			chainIdx = i
		}
		if filepath.Ext(base) == ".midx" && firstLayerIdx < 0 {
			firstLayerIdx = i
		}
	}
	if chainIdx < 0 || firstLayerIdx < 0 || chainIdx > firstLayerIdx {
		t.Fatalf("expected multi-pack-index-chain removed before .midx layers, got order: %v", chainRemoved)
	}
}

type faultMIDXTree struct {
	filetree.Tree
	failRemovePrefix string
	failLstatSuffix  string
}

func (t *faultMIDXTree) Remove(ctx context.Context, rel string) error {
	if t.failRemovePrefix != "" && strings.HasPrefix(rel, t.failRemovePrefix) {
		return &filetree.StorageFailureError{Path: rel, Op: "remove", Err: os.ErrPermission}
	}
	return t.Tree.Remove(ctx, rel)
}

func (t *faultMIDXTree) Lstat(ctx context.Context, rel string) (filetree.EntryInfo, error) {
	if t.failLstatSuffix != "" && strings.HasSuffix(rel, t.failLstatSuffix) {
		return filetree.EntryInfo{}, &filetree.StorageFailureError{Path: rel, Op: "lstat", Err: os.ErrPermission}
	}
	return t.Tree.Lstat(ctx, rel)
}

func TestMIDXRetireActiveUnlinkErrorAndCompactionRevStatError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	packDir := t.TempDir()
	ps := newTestPackSource(packDir, object.SHA1)
	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("m-blob-1")))
	b2, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("m-blob-2")))
	b3, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("m-blob-3")))

	// 1. RetireActive propagates Remove("multi-pack-index") failure instead of returning nil!
	mem := filetree.NewMem(filetree.MemOptions{})
	ft := &faultMIDXTree{Tree: mem}
	ps.persistPack(t, ctx, b1)
	st, err := objmidx.OpenTree(ctx, ft, object.SHA1, ps, objmidx.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Write(ctx, midx.CandidateWriteOptions{}); err != nil {
		t.Fatalf("initial MIDX Write: %v", err)
	}
	ft.failRemovePrefix = "multi-pack-index"
	if _, err := st.RetireActive(ctx, 0); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("RetireActive with Remove failure = %v, want ErrStorageFailure", err)
	}
	ft.failRemovePrefix = ""
	if removed, err := st.RetireActive(ctx, 0); err != nil || len(removed) == 0 {
		t.Fatalf("RetireActive after clearing fault = (%v, %v), want removed", removed, err)
	}

	// 2. Compaction propagates .rev Lstat I/O errors instead of silently treating them as absent!
	mem2 := filetree.NewMem(filetree.MemOptions{})
	ft2 := &faultMIDXTree{Tree: mem2}
	ps2Dir := t.TempDir()
	ps2 := newTestPackSource(ps2Dir, object.SHA1)
	st2, err := objmidx.OpenTree(ctx, ft2, object.SHA1, ps2, objmidx.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range []object.Object{b1, b2, b3} {
		ps2.persistPack(t, ctx, b)
		cands := candidatesFromPacks(t, ps2Dir, ps2.handles())
		if _, err := st2.WriteCandidates(ctx, cands, midx.CandidateWriteOptions{
			Incremental:       true,
			WriteReverseIndex: true,
		}, 2, 100); err != nil {
			t.Fatalf("incremental WriteCandidates: %v", err)
		}
	}
	ft2.failLstatSuffix = ".rev"
	if _, err := st2.Write(ctx, midx.CandidateWriteOptions{
		Compact:     true,
		CompactFrom: 0,
		CompactTo:   1,
	}); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("Compact with .rev Lstat error = %v, want ErrStorageFailure", err)
	}
}
