package repack_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/repack"
	"pgregory.net/rapid"
)

func TestExpireMIDXAndRepackMIDXBatchGuardsAndExecution(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 3, 9, 12, 0, 0, 0, time.UTC)

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	// 1. Precious repository refuses ahead of invalid options and cancelled context.
	precHost := newMemPackHost(object.SHA1, now)
	precHost.precious = true
	if _, err := repack.ExpireMIDX(cancelledCtx, precHost, repack.RemovalRoundOptions{BatchBound: -1}); !errors.Is(err, gc.ErrRemovalRefused) {
		t.Fatalf("ExpireMIDX precious err = %v, want ErrRemovalRefused", err)
	}
	if _, err := repack.MIDXBatch(cancelledCtx, precHost, 0, repack.RemovalRoundOptions{HoldBound: -time.Second}); !errors.Is(err, gc.ErrRemovalRefused) {
		t.Fatalf("RepackMIDXBatch precious err = %v, want ErrRemovalRefused", err)
	}

	// 2. WriteMIDX + WriteBitmap without BitmapGenerator fails with ErrCapabilityUnavailable
	// ahead of cancelled context even when no MIDX exists or < 2 packs are selected.
	noMIDXHost := newMemPackHost(object.SHA1, now)
	_, err := repack.ExpireMIDX(cancelledCtx, noMIDXHost, repack.RemovalRoundOptions{WriteMIDX: true, WriteBitmap: true})
	var capErr *object.CapabilityUnavailableError
	if !errors.Is(err, object.ErrCapabilityUnavailable) || !errors.As(err, &capErr) || capErr.Capability != "BitmapGenerator" {
		t.Fatalf("ExpireMIDX missing BitmapGenerator (no MIDX) err = %v, want CapabilityUnavailableError{Capability: BitmapGenerator}", err)
	}
	capErr = nil
	_, err = repack.MIDXBatch(cancelledCtx, noMIDXHost, 0, repack.RemovalRoundOptions{WriteMIDX: true, WriteBitmap: true})
	if !errors.Is(err, object.ErrCapabilityUnavailable) || !errors.As(err, &capErr) || capErr.Capability != "BitmapGenerator" {
		t.Fatalf("RepackMIDXBatch missing BitmapGenerator (no MIDX) err = %v, want CapabilityUnavailableError{Capability: BitmapGenerator}", err)
	}

	onePackHost := newMemPackHost(object.SHA1, now)
	onePackHost.addPack([]object.Object{mustBlob("single-pack")}, now.Add(-time.Hour), repack.PackPublishSpec{})
	if _, err := onePackHost.midx.WriteLocked(ctx, repack.MIDXWriteSpec{}); err != nil {
		t.Fatalf("onePackHost WriteLocked: %v", err)
	}
	capErr = nil
	_, err = repack.ExpireMIDX(cancelledCtx, onePackHost, repack.RemovalRoundOptions{WriteMIDX: true, WriteBitmap: true})
	if !errors.Is(err, object.ErrCapabilityUnavailable) || !errors.As(err, &capErr) || capErr.Capability != "BitmapGenerator" {
		t.Fatalf("ExpireMIDX missing BitmapGenerator (1 pack) err = %v, want CapabilityUnavailableError{Capability: BitmapGenerator}", err)
	}
	capErr = nil
	_, err = repack.MIDXBatch(cancelledCtx, onePackHost, 0, repack.RemovalRoundOptions{WriteMIDX: true, WriteBitmap: true})
	if !errors.Is(err, object.ErrCapabilityUnavailable) || !errors.As(err, &capErr) || capErr.Capability != "BitmapGenerator" {
		t.Fatalf("RepackMIDXBatch missing BitmapGenerator (< 2 packs) err = %v, want CapabilityUnavailableError{Capability: BitmapGenerator}", err)
	}

	// 3. Multi-layer MIDX chain is refused with ErrInvalidMIDXOptions.
	chainHost := newMemPackHost(object.SHA1, now)
	chainHost.midx.multiChainCount = 2
	if _, err := repack.ExpireMIDX(ctx, chainHost, repack.RemovalRoundOptions{}); !errors.Is(err, midx.ErrInvalidOptions) {
		t.Fatalf("ExpireMIDX multi-layer err = %v, want ErrInvalidMIDXOptions", err)
	}
	if _, err := repack.MIDXBatch(ctx, chainHost, 0, repack.RemovalRoundOptions{}); !errors.Is(err, midx.ErrInvalidOptions) {
		t.Fatalf("RepackMIDXBatch multi-layer err = %v, want ErrInvalidMIDXOptions", err)
	}

	// 4. ExpireMIDX retires a pack whose objects are all selected in another newer/preferred pack,
	// forwarding post-round .rev/.bitmap sidecars and invoking BitmapGenerator once without writing MIDX twice.
	expHost := newMemPackHost(object.SHA1, now)
	bShared := mustBlob("shared-midx-obj")
	bExtra := mustBlob("extra-midx-obj")
	// pack-0001 has both bShared and bExtra (sorted lexicographically first in MIDX v1 PNAM -> preferred!)
	pCover := expHost.addPack([]object.Object{bShared, bExtra}, now.Add(-time.Hour), repack.PackPublishSpec{})
	// pack-0002 has only bShared -> 0 selected entries in MIDX!
	pRedundant := expHost.addPack([]object.Object{bShared}, now.Add(-2*time.Hour), repack.PackPublishSpec{})
	if _, err := expHost.midx.WriteLocked(ctx, repack.MIDXWriteSpec{}); err != nil {
		t.Fatalf("WriteLocked setup: %v", err)
	}

	expHost.midx.writeCalls = 0
	expBitmapCalls := 0
	expBitmapGen := func(_ context.Context, revOrder []uint32) ([]byte, error) {
		expBitmapCalls++
		if len(revOrder) != 2 {
			return nil, fmt.Errorf("unexpected revOrder len %d, want 2", len(revOrder))
		}
		return []byte("BITM-expire"), nil
	}
	expRes, err := repack.ExpireMIDX(ctx, expHost, repack.RemovalRoundOptions{
		WriteMIDX:             true,
		WriteBitmap:           true,
		BitmapGenerator:       expBitmapGen,
		PackWriteReverseIndex: true,
	})
	if err != nil {
		t.Fatalf("ExpireMIDX: %v", err)
	}
	if !slices.Equal(expRes.RemovedPacks, []string{pRedundant.PackIdentifier()}) {
		t.Fatalf("ExpireMIDX RemovedPacks = %v, want [%s]", expRes.RemovedPacks, pRedundant.PackIdentifier())
	}
	if !slices.Equal(expRes.RetainedPacks, []string{pCover.PackIdentifier()}) {
		t.Fatalf("ExpireMIDX RetainedPacks = %v, want [%s]", expRes.RetainedPacks, pCover.PackIdentifier())
	}
	if expHost.midx.writeCalls != 1 || expBitmapCalls != 1 {
		t.Fatalf("ExpireMIDX writeCalls=%d bitmapCalls=%d, want 1 and 1 (no redundant Phase 1 MIDX write)", expHost.midx.writeCalls, expBitmapCalls)
	}
	if !expHost.midx.lastWriteSpec.WriteReverseIndex || !expHost.midx.lastWriteSpec.WriteBitmap {
		t.Fatalf("ExpireMIDX lastWriteSpec = %+v, want WriteReverseIndex=true and WriteBitmap=true", expHost.midx.lastWriteSpec)
	}
	if expHost.midx.single == nil || !slices.Equal(expHost.midx.single.PackNames, []string{pCover.Name + ".idx"}) || !expHost.midx.single.HasRIDX || !expHost.midx.single.HasBTMP {
		t.Fatalf("expected post-expire MIDX to reference only %s.idx with RIDX+BTMP, got %+v", pCover.Name, expHost.midx.single)
	}
	if !expRes.MIDXResult.Checksum.IsSet() || expRes.MIDXResult.ObjectCount != 2 || len(expRes.MIDXResult.WrittenPaths) == 0 {
		t.Fatalf("ExpireMIDX MIDXResult = %+v, want Checksum set, ObjectCount=2, and WrittenPaths", expRes.MIDXResult)
	}

	// ExpireMIDX when candidate is pinned (len(RetiredPacks) == 0): WriteMIDX=true still writes post-round MIDX + bitmap once.
	pinExpHost := newMemPackHost(object.SHA1, now)
	pinExpHost.addPack([]object.Object{bShared, bExtra}, now.Add(-time.Hour), repack.PackPublishSpec{})
	pPinned := pinExpHost.addPack([]object.Object{bShared}, now.Add(-2*time.Hour), repack.PackPublishSpec{})
	pinExpHost.pinnedStems[pPinned.Name] = true
	if _, err := pinExpHost.midx.WriteLocked(ctx, repack.MIDXWriteSpec{}); err != nil {
		t.Fatalf("pinExpHost WriteLocked setup: %v", err)
	}
	pinExpHost.midx.writeCalls = 0
	pinBitmapCalls := 0
	pinRes, err := repack.ExpireMIDX(ctx, pinExpHost, repack.RemovalRoundOptions{
		WriteMIDX:   true,
		WriteBitmap: true,
		BitmapGenerator: func(_ context.Context, _ []uint32) ([]byte, error) {
			pinBitmapCalls++
			return []byte("BITM-pinned"), nil
		},
	})
	if err != nil {
		t.Fatalf("ExpireMIDX pinned with WriteMIDX: %v", err)
	}
	if len(pinRes.RemovedPacks) != 0 || !slices.Equal(pinRes.DeferredPacks, []string{pPinned.PackIdentifier()}) {
		t.Fatalf("ExpireMIDX pinned = %+v, want 0 removed and [%s] deferred", pinRes, pPinned.PackIdentifier())
	}
	if pinExpHost.midx.writeCalls != 1 || pinBitmapCalls != 1 || !pinExpHost.midx.lastWriteSpec.WriteReverseIndex || !pinExpHost.midx.lastWriteSpec.WriteBitmap {
		t.Fatalf("ExpireMIDX pinned writeCalls=%d bitmapCalls=%d spec=%+v, want 1, 1, rev+bitmap", pinExpHost.midx.writeCalls, pinBitmapCalls, pinExpHost.midx.lastWriteSpec)
	}
	if !pinRes.MIDXResult.Checksum.IsSet() || pinRes.MIDXResult.ObjectCount != 2 || len(pinRes.MIDXResult.WrittenPaths) == 0 {
		t.Fatalf("ExpireMIDX pinned MIDXResult = %+v, want Checksum set, ObjectCount=2, and WrittenPaths", pinRes.MIDXResult)
	}

	// 5. RepackMIDXBatch compacts multiple MIDX-indexed packs within budgetBytes and rewrites MIDX once with .rev/.bitmap sidecars.
	batchHost := newMemPackHost(object.SHA1, now)
	b1 := mustBlob("batch-1")
	b2 := mustBlob("batch-2")
	b3 := mustBlob("batch-3")
	batchHost.addPack([]object.Object{b1}, now.Add(-3*time.Hour), repack.PackPublishSpec{})
	batchHost.addPack([]object.Object{b2}, now.Add(-2*time.Hour), repack.PackPublishSpec{})
	batchHost.addPack([]object.Object{b3}, now.Add(-time.Hour), repack.PackPublishSpec{})
	if _, err := batchHost.midx.WriteLocked(ctx, repack.MIDXWriteSpec{}); err != nil {
		t.Fatalf("batch WriteLocked setup: %v", err)
	}

	batchHost.midx.writeCalls = 0
	batchBitmapCalls := 0
	batchBitmapGen := func(_ context.Context, revOrder []uint32) ([]byte, error) {
		batchBitmapCalls++
		if len(revOrder) != 3 {
			return nil, fmt.Errorf("unexpected batch revOrder len %d, want 3", len(revOrder))
		}
		return []byte("BITM-batch"), nil
	}
	batchRes, err := repack.MIDXBatch(ctx, batchHost, 0, repack.RemovalRoundOptions{
		WriteMIDX:             true,
		WriteBitmap:           true,
		BitmapGenerator:       batchBitmapGen,
		PackWriteReverseIndex: true,
	})
	if err != nil {
		t.Fatalf("RepackMIDXBatch: %v", err)
	}
	if batchRes.Unchanged || len(batchRes.SelectedPacks) != 3 || len(batchRes.WrittenPacks) != 1 {
		t.Fatalf("RepackMIDXBatch = %+v, want Unchanged=false, 3 selected, 1 written", batchRes)
	}
	if batchHost.midx.writeCalls != 1 || batchBitmapCalls != 1 {
		t.Fatalf("RepackMIDXBatch writeCalls=%d bitmapCalls=%d, want 1 and 1 (no redundant Phase 1 MIDX write)", batchHost.midx.writeCalls, batchBitmapCalls)
	}
	if !batchHost.midx.lastWriteSpec.WriteReverseIndex || !batchHost.midx.lastWriteSpec.WriteBitmap {
		t.Fatalf("RepackMIDXBatch lastWriteSpec = %+v, want WriteReverseIndex=true and WriteBitmap=true", batchHost.midx.lastWriteSpec)
	}
	if !batchRes.MIDXResult.Checksum.IsSet() || batchRes.MIDXResult.ObjectCount != 3 || len(batchRes.MIDXResult.WrittenPaths) == 0 {
		t.Fatalf("RepackMIDXBatch MIDXResult = %+v, want Checksum set, ObjectCount=3, and WrittenPaths", batchRes.MIDXResult)
	}
	if len(batchHost.Packs()) != 4 || batchHost.midx.single == nil || len(batchHost.midx.single.Entries) != 0 || batchHost.midx.single.Count() != 3 || !batchHost.midx.single.HasRIDX || !batchHost.midx.single.HasBTMP {
		t.Fatalf("after RepackMIDXBatch packs=%d midx=%+v", len(batchHost.Packs()), batchHost.midx.single)
	}

	// 6. Corrupt MIDX referencing an absent pack returns ErrCorrupt.
	packsNow := batchHost.Packs()
	_, _ = batchHost.RetirePack(ctx, packsNow[len(packsNow)-1].Name)
	if _, err := repack.ExpireMIDX(ctx, batchHost, repack.RemovalRoundOptions{}); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("ExpireMIDX absent pack err = %v, want ErrCorrupt", err)
	}
}

func TestMIDXBatchRepackPreservesAllObjectsProperty(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
		host := newMemPackHost(object.SHA1, now)

		nPacks := rapid.IntRange(1, 5).Draw(rt, "nPacks")
		var allIDs []object.ID
		for p := range nPacks {
			b := mustBlob(fmt.Sprintf("midx-prop-%d", p))
			allIDs = append(allIDs, b.ID())
			host.addPack([]object.Object{b}, now.Add(-time.Duration(nPacks-p)*time.Minute), repack.PackPublishSpec{})
		}
		if _, err := host.midx.WriteLocked(ctx, repack.MIDXWriteSpec{}); err != nil {
			rt.Fatalf("WriteLocked: %v", err)
		}
		budget := rapid.Uint64Range(0, 1024).Draw(rt, "budget")
		res, err := repack.MIDXBatch(ctx, host, budget, repack.RemovalRoundOptions{})
		if err != nil {
			rt.Fatalf("RepackMIDXBatch: %v", err)
		}
		if nPacks < 2 && !res.Unchanged {
			rt.Fatalf("expected Unchanged=true when nPacks=%d < 2", nPacks)
		}
		for _, id := range allIDs {
			if _, err := host.Reader().Object(ctx, id); err != nil {
				rt.Fatalf("object %v missing after RepackMIDXBatch: %v", id, err)
			}
		}
	})
}

func TestMIDXBatchMaxUint64BudgetAndLockedSelectionRace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 3, 11, 12, 0, 0, 0, time.UTC)

	// 1. budgetBytes = math.MaxUint64 preserves full 64-bit budget without signed int clamp or uint64 overflow.
	hostMax := newMemPackHost(object.SHA1, now)
	b1 := mustBlob("midx-maxuint64-1")
	b2 := mustBlob("midx-maxuint64-2")
	hpBig := hostMax.addPack([]object.Object{b1}, now.Add(-2*time.Minute), repack.PackPublishSpec{})
	hostMax.setPackSize(hpBig.Name, uint64(math.MaxInt)+1024)
	hostMax.addPack([]object.Object{b2}, now.Add(-1*time.Minute), repack.PackPublishSpec{})
	if _, err := hostMax.midx.WriteLocked(ctx, repack.MIDXWriteSpec{}); err != nil {
		t.Fatalf("WriteLocked: %v", err)
	}
	maxRes, err := repack.MIDXBatch(ctx, hostMax, math.MaxUint64, repack.RemovalRoundOptions{})
	if err != nil {
		t.Fatalf("MIDXBatch(MaxUint64): %v", err)
	}
	if maxRes.Unchanged || len(maxRes.SelectedPacks) != 2 || len(maxRes.WrittenPacks) != 1 {
		t.Fatalf("MIDXBatch(MaxUint64) = %+v, want 2 selected and 1 written pack", maxRes)
	}

	// 2. Concurrent retirement before exclusive hold leaves 1 pack: MIDXBatch reports post-lock SelectedPacks,
	// Unchanged=true, and skips redundant MIDX rewrite when opts.WriteMIDX is false.
	hostRace := newMemPackHost(object.SHA1, now)
	rb1 := mustBlob("midx-race-1")
	rb2 := mustBlob("midx-race-2")
	hp1 := hostRace.addPack([]object.Object{rb1, rb2}, now.Add(-2*time.Minute), repack.PackPublishSpec{})
	hp2 := hostRace.addPack([]object.Object{rb2}, now.Add(-1*time.Minute), repack.PackPublishSpec{})
	if _, err := hostRace.midx.WriteLocked(ctx, repack.MIDXWriteSpec{}); err != nil {
		t.Fatalf("WriteLocked(hostRace): %v", err)
	}
	baselineWrites := hostRace.midx.writeCalls
	retired := false
	hostRace.onHoldMaintenance = func(mode gc.MaintenanceLockMode) {
		if mode == gc.LockExclusive && !retired {
			retired = true
			_, _ = hostRace.RetirePack(ctx, hp2.Name)
			_, _ = hostRace.midx.WriteLocked(ctx, repack.MIDXWriteSpec{})
			baselineWrites = hostRace.midx.writeCalls
		}
	}
	raceRes, err := repack.MIDXBatch(ctx, hostRace, 0, repack.RemovalRoundOptions{})
	if err != nil {
		t.Fatalf("MIDXBatch(race to 1 pack): %v", err)
	}
	if !raceRes.Unchanged {
		t.Fatalf("MIDXBatch(race to 1 pack) Unchanged = false, want true (%+v)", raceRes)
	}
	if len(raceRes.SelectedPacks) >= 2 || slices.Contains(raceRes.SelectedPacks, hp2.PackIdentifier()) || slices.Contains(raceRes.SelectedPacks, hp1.PackIdentifier()) && len(raceRes.WrittenPacks) > 0 {
		t.Fatalf("MIDXBatch(race to 1 pack) SelectedPacks=%v WrittenPacks=%v", raceRes.SelectedPacks, raceRes.WrittenPacks)
	}
	if hostRace.midx.writeCalls != baselineWrites {
		t.Fatalf("MIDXBatch(race to 1 pack) rewrote MIDX %d times, want %d", hostRace.midx.writeCalls, baselineWrites)
	}
}
