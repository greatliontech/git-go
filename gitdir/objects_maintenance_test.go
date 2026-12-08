package gitdir

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/midx"
	corepack "github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/reference"
)

func TestStoreClockAndAgeRules(t *testing.T) {
	sys := object.SystemClock()
	if sys.Step() != time.Nanosecond {
		t.Fatalf("SystemClock().Step() = %v, want 1ns", sys.Step())
	}
	if sys.Now().IsZero() {
		t.Fatalf("SystemClock().Now() is zero")
	}

	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	step := time.Second

	prevPast := t0.Add(-10 * time.Second)
	if got := object.RefreshAge(prevPast, t0, step); !got.Equal(t0) {
		t.Fatalf("RefreshAge(past) = %v, want %v", got, t0)
	}
	if got := object.RefreshAge(t0, t0, step); !got.Equal(t0.Add(step)) {
		t.Fatalf("RefreshAge(now) = %v, want %v", got, t0.Add(step))
	}
	prevFuture := t0.Add(60 * time.Second)
	if got := object.RefreshAge(prevFuture, t0, step); !got.Equal(prevFuture.Add(step)) {
		t.Fatalf("RefreshAge(future) = %v, want %v", got, prevFuture.Add(step))
	}

	oldAge := t0.Add(-30 * time.Minute)
	if got := gc.KeptAge(oldAge, t0, false, step); !got.Equal(oldAge) {
		t.Fatalf("KeptAge(unreachable) = %v, want %v", got, oldAge)
	}
	oldSubSec := t0.Add(-30*time.Minute + 250*time.Millisecond)
	if got := gc.KeptAge(oldSubSec, t0, false, step); !got.Equal(oldSubSec) {
		t.Fatalf("KeptAge(unreachable with sub-second outside interval) = %v, want %v", got, oldSubSec)
	}
	if got := gc.KeptAge(oldAge, t0, true, step); !got.Equal(t0) {
		t.Fatalf("KeptAge(reachable, switch>prev) = %v, want %v", got, t0)
	}
	if got := gc.KeptAge(prevFuture, t0, true, step); !got.Equal(prevFuture) {
		t.Fatalf("KeptAge(reachable, prev>switch) = %v, want %v", got, prevFuture)
	}
	subStepAge := t0.Add(250 * time.Millisecond)
	if got := gc.KeptAge(subStepAge, t0, false, step); !got.Equal(t0.Add(step)) {
		t.Fatalf("KeptAge(subStepAge, step=1s) = %v, want %v", got, t0.Add(step))
	}
}

func TestStaleSameHostGcPidRecovery(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	objectsDir := filepath.Join(repoDir, "objects")
	if err := os.MkdirAll(objectsDir, 0o777); err != nil {
		t.Fatal(err)
	}
	store, err := OpenObjects(ctx, objectsDir, object.SHA1, ObjectOptions{SharedDir: repoDir})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	gcPidPath := filepath.Join(repoDir, "gc.pid")
	// Write a stale same-host gc.pid with an unreachable dead PID.
	if err := os.WriteFile(gcPidPath, []byte("2147483646 test-host\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pidOpts := lockfile.PIDLockOptions{
		PID:                100,
		Hostname:           "test-host",
		BreakStaleLocalPID: true,
		IsProcessAlive:     func(pid int) bool { return pid != 2147483646 },
	}
	if err := store.HoldMaintenanceLock(ctx, gc.LockExclusive, 20*time.Millisecond, pidOpts, func(_ context.Context, _ gc.MaintenanceHold) error {
		return nil
	}); err != nil {
		t.Fatalf("HoldMaintenanceLock with stale same-host gc.pid failed: %v", err)
	}

	// Open rejects partial or invalid Options.PIDLock with ErrInvalidOptions rather than masking or stealing "isolated".
	for _, bad := range []lockfile.PIDLockOptions{
		{PID: -5},
		{PID: 42, BreakStaleLocalPID: true, IsProcessAlive: func(int) bool { return false }},
		{PID: 42, BreakStaleLocalPID: true, Hostname: "host-a"},
		{PID: 42, Hostname: "bad host"},
		{PID: 42, StaleAfter: -time.Second},
	} {
		if _, err := OpenObjects(ctx, objectsDir, object.SHA1, ObjectOptions{SharedDir: repoDir, PIDLock: bad}); !errors.Is(err, gc.ErrInvalidOptions) {
			t.Fatalf("Open(%+v) = %v, want ErrInvalidOptions", bad, err)
		}
	}

	// HoldMaintenanceLock(LockExclusive) with zero PID fails up front with ErrInvalidOptions without blocking s.locker,
	// whereas HoldMaintenanceLock(LockShared) with zero PID succeeds.
	if err := store.HoldMaintenanceLock(ctx, gc.LockExclusive, time.Second, lockfile.PIDLockOptions{}, func(context.Context, gc.MaintenanceHold) error {
		return nil
	}); !errors.Is(err, gc.ErrInvalidOptions) {
		t.Fatalf("HoldMaintenanceLock(LockExclusive, zero PID) = %v, want ErrInvalidOptions", err)
	}
	var nilStore *ObjectStore
	if nilStore.StoreID().IsSet() {
		t.Fatal("expected nil *ObjectStore.StoreID() to be unset")
	}
	if !store.StoreID().IsSet() {
		t.Fatal("expected non-nil *ObjectStore.StoreID() to be set")
	}
	if err := store.HoldMaintenanceLock(ctx, gc.LockShared, time.Second, lockfile.PIDLockOptions{}, func(_ context.Context, hold gc.MaintenanceHold) error {
		if err := gc.ValidateMaintenanceHold(hold, store.StoreID()); err != nil {
			t.Fatalf("ValidateMaintenanceHold(hold, store.StoreID()): %v", err)
		}
		if err := gc.ValidateMaintenanceHold(hold, object.NewStoreID()); !errors.Is(err, object.ErrCapabilityUnavailable) {
			t.Fatalf("ValidateMaintenanceHold(hold, wrong StoreID) = %v, want ErrCapabilityUnavailable", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("HoldMaintenanceLock(LockShared, zero PID) = %v, want nil", err)
	}
}

func TestMaintenanceLockerCoordinationAndFencing(t *testing.T) {
	ctx := context.Background()
	owner := object.StoreIDFrom("store-1")
	otherOwner := object.StoreIDFrom("other-store")
	locker := gc.NewMaintenanceLocker(owner, "test-store-lock")

	if gc.LockShared.String() != "shared" || !gc.LockShared.Valid() {
		t.Fatalf("unexpected LockShared behavior")
	}
	if gc.LockExclusive.String() != "exclusive" || !gc.LockExclusive.Valid() {
		t.Fatalf("unexpected LockExclusive behavior")
	}
	if gc.LockModeUnset.Valid() || gc.LockModeUnset.String() != "unknown" {
		t.Fatalf("unexpected LockModeUnset behavior")
	}

	if err := locker.Hold(ctx, gc.LockShared, -1, func(context.Context, gc.MaintenanceHold) error { return nil }); !errors.Is(err, gc.ErrInvalidOptions) {
		t.Fatalf("negative waitBound got %v, want ErrInvalidOptions", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := locker.Hold(cctx, gc.LockShared, time.Second, func(context.Context, gc.MaintenanceHold) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Hold got %v, want context.Canceled", err)
	}

	err := locker.Hold(ctx, gc.LockShared, time.Second, func(heldCtx context.Context, h gc.MaintenanceHold) error {
		if err := gc.ValidateMaintenanceHold(h, owner); err != nil {
			t.Fatalf("ValidateMaintenanceHold failed inside hold: %v", err)
		}
		if err := gc.ValidateMaintenanceHold(h, otherOwner); !errors.Is(err, object.ErrCapabilityUnavailable) {
			t.Fatalf("ValidateMaintenanceHold for wrong store got %v, want ErrCapabilityUnavailable", err)
		}
		if err := gc.ValidateMaintenanceHold(nil, owner); !errors.Is(err, object.ErrCapabilityUnavailable) {
			t.Fatalf("ValidateMaintenanceHold(nil) got %v, want ErrCapabilityUnavailable", err)
		}
		return locker.Hold(heldCtx, gc.LockShared, time.Second, func(context.Context, gc.MaintenanceHold) error {
			return nil
		})
	})
	if !errors.Is(err, object.ErrLockHeld) {
		t.Fatalf("nested acquisition check got %v, want ErrLockHeld", err)
	}

	var escapedHold gc.MaintenanceHold
	if err := locker.Hold(ctx, gc.LockExclusive, time.Second, func(_ context.Context, h gc.MaintenanceHold) error {
		escapedHold = h
		if !h.Active() || h.Mode() != gc.LockExclusive {
			t.Fatalf("unexpected active hold properties")
		}
		return nil
	}); err != nil {
		t.Fatalf("exclusive Hold failed: %v", err)
	}
	if escapedHold.Active() {
		t.Fatalf("expected hold to be inactive after action returned")
	}
	if err := gc.ValidateMaintenanceHold(escapedHold, owner); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("ValidateMaintenanceHold on released hold got %v, want ErrCapabilityUnavailable", err)
	}

	err = locker.Hold(ctx, gc.LockExclusive, time.Second, func(_ context.Context, h gc.MaintenanceHold) error {
		locker.InvalidateFence()
		return gc.ValidateMaintenanceHold(h, owner)
	})
	if !errors.Is(err, object.ErrLockHeld) {
		t.Fatalf("ValidateMaintenanceHold after InvalidateFence got %v, want ErrLockHeld", err)
	}

	heldCh := make(chan struct{})
	releaseCh := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = locker.Hold(ctx, gc.LockExclusive, time.Second, func(context.Context, gc.MaintenanceHold) error {
			close(heldCh)
			<-releaseCh
			return nil
		})
	}()
	<-heldCh
	if err := locker.Hold(ctx, gc.LockShared, 0, func(context.Context, gc.MaintenanceHold) error { return nil }); !errors.Is(err, object.ErrLockHeld) {
		t.Fatalf("Hold with waitBound=0 while exclusive held got %v, want ErrLockHeld", err)
	}
	close(releaseCh)
	wg.Wait()
}

func TestValidateGraphWriteHold(t *testing.T) {
	ctx := context.Background()
	owner := object.NewStoreID()
	otherOwner := object.NewStoreID()
	locker := gc.NewMaintenanceLocker(owner, "store.gc")

	if err := gc.ValidateGraphWriteHold(nil, owner); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("nil hold got %v, want ErrCapabilityUnavailable", err)
	}

	var releasedHold gc.MaintenanceHold
	err := locker.Hold(ctx, gc.LockShared, time.Second, func(_ context.Context, h gc.MaintenanceHold) error {
		releasedHold = h
		if err := gc.ValidateGraphWriteHold(h, owner); err != nil {
			t.Fatalf("valid shared hold failed ValidateGraphWriteHold: %v", err)
		}
		if err := gc.ValidateGraphWriteHold(h, otherOwner); !errors.Is(err, object.ErrCapabilityUnavailable) {
			t.Fatalf("wrong owner hold got %v, want ErrCapabilityUnavailable", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Hold failed: %v", err)
	}
	if err := gc.ValidateGraphWriteHold(releasedHold, owner); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("released hold got %v, want ErrCapabilityUnavailable", err)
	}
}

func TestMaintenanceHoldSatisfiesReferenceCoordinationHold(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	owner := object.NewStoreID()
	otherOwner := object.NewStoreID()
	locker := gc.NewMaintenanceLocker(owner, "coord-store-lock")

	// 1. Standalone gc.MaintenanceHold via reference.WithCoordinationHold + CheckCoordinationHold.
	var releasedGCHold gc.MaintenanceHold
	if err := locker.Hold(ctx, gc.LockExclusive, time.Second, func(heldCtx context.Context, hold gc.MaintenanceHold) error {
		releasedGCHold = hold
		coordCtx := reference.WithCoordinationHold(heldCtx, hold)
		if err := reference.CheckCoordinationHold(coordCtx, owner, true); err != nil {
			t.Fatalf("CheckCoordinationHold(matching owner) = %v, want nil", err)
		}
		err := reference.CheckCoordinationHold(coordCtx, otherOwner, true)
		if !errors.Is(err, reference.ErrCapabilityUnavailable) || errors.Is(err, object.ErrCapabilityUnavailable) {
			t.Fatalf("CheckCoordinationHold(otherOwner) = %v, want reference.ErrCapabilityUnavailable only", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("locker.Hold failed: %v", err)
	}
	releasedGCCtx := reference.WithCoordinationHold(ctx, releasedGCHold)
	releasedGCErr := reference.CheckCoordinationHold(releasedGCCtx, owner, true)
	if !errors.Is(releasedGCErr, reference.ErrCapabilityUnavailable) || errors.Is(releasedGCErr, reference.ErrLockHeld) || errors.Is(releasedGCErr, object.ErrCapabilityUnavailable) {
		t.Fatalf("CheckCoordinationHold(released unfenced gc.MaintenanceHold) = %v, want reference.ErrCapabilityUnavailable (not ErrLockHeld)", releasedGCErr)
	}

	if err := locker.Hold(ctx, gc.LockExclusive, time.Second, func(heldCtx context.Context, hold gc.MaintenanceHold) error {
		locker.InvalidateFence()
		coordCtx := reference.WithCoordinationHold(heldCtx, hold)
		fencedErr := reference.CheckCoordinationHold(coordCtx, owner, true)
		if !errors.Is(fencedErr, reference.ErrLockHeld) || errors.Is(fencedErr, object.ErrLockHeld) {
			t.Fatalf("CheckCoordinationHold(fenced gc.MaintenanceHold) = %v, want reference.ErrLockHeld (not object.ErrLockHeld)", fencedErr)
		}
		return nil
	}); err != nil {
		t.Fatalf("locker.Hold fenced test failed: %v", err)
	}

	// 2. Real *ObjectStore maintenance hold (fsMaintenanceHold) via reference.WithCoordinationHold + CheckCoordinationHold.
	repoDir := t.TempDir()
	store, err := openInternalTestObjectsWithOptions(t, context.Background(), filepath.Join(repoDir, "objects"), object.SHA1, ObjectOptions{SharedDir: repoDir})
	if err != nil {
		t.Fatalf("NewObjectStoreWithOptions: %v", err)
	}
	defer func() { _ = store.Close() }()

	pidOpts := lockfile.PIDLockOptions{PID: 4242, Hostname: "coord-host"}
	var releasedFSHold gc.MaintenanceHold
	if err := store.HoldMaintenanceLock(ctx, gc.LockExclusive, time.Second, pidOpts, func(heldCtx context.Context, hold gc.MaintenanceHold) error {
		releasedFSHold = hold
		coordCtx := reference.WithCoordinationHold(heldCtx, hold)
		if err := reference.CheckCoordinationHold(coordCtx, store.StoreID(), true); err != nil {
			t.Fatalf("CheckCoordinationHold(matching ObjectStore.StoreID) = %v, want nil", err)
		}
		err := reference.CheckCoordinationHold(coordCtx, otherOwner, true)
		if !errors.Is(err, reference.ErrCapabilityUnavailable) || errors.Is(err, object.ErrCapabilityUnavailable) {
			t.Fatalf("CheckCoordinationHold(mismatched ObjectStore owner) = %v, want reference.ErrCapabilityUnavailable", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("store.HoldMaintenanceLock failed: %v", err)
	}
	releasedFSCtx := reference.WithCoordinationHold(ctx, releasedFSHold)
	releasedFSErr := reference.CheckCoordinationHold(releasedFSCtx, store.StoreID(), true)
	if !errors.Is(releasedFSErr, reference.ErrCapabilityUnavailable) || errors.Is(releasedFSErr, reference.ErrLockHeld) || errors.Is(releasedFSErr, object.ErrCapabilityUnavailable) {
		t.Fatalf("CheckCoordinationHold(released unfenced ObjectStore hold) = %v, want reference.ErrCapabilityUnavailable (not ErrLockHeld)", releasedFSErr)
	}

	if err := store.HoldMaintenanceLock(ctx, gc.LockExclusive, time.Second, pidOpts, func(heldCtx context.Context, hold gc.MaintenanceHold) error {
		store.InvalidateMaintenanceFence()
		if hold.Active() {
			t.Fatal("expected hold.Active() == false after InvalidateMaintenanceFence")
		}
		coordCtx := reference.WithCoordinationHold(heldCtx, hold)
		fencedErr := reference.CheckCoordinationHold(coordCtx, store.StoreID(), true)
		if !errors.Is(fencedErr, reference.ErrLockHeld) || errors.Is(fencedErr, object.ErrLockHeld) {
			t.Fatalf("CheckCoordinationHold(fenced ObjectStore hold) = %v, want reference.ErrLockHeld (not object.ErrLockHeld)", fencedErr)
		}
		return nil
	}); err != nil {
		t.Fatalf("store.HoldMaintenanceLock fenced test failed: %v", err)
	}

	// 3. Defensive nil / uninitialized fsMaintenanceHold receiver and store guards.
	var nilHold *fsMaintenanceHold
	if nilHold.Active() || nilHold.Mode() != gc.LockModeUnset {
		t.Fatalf("nil *fsMaintenanceHold Active/Mode = (%v, %v), want (false, LockModeUnset)", nilHold.Active(), nilHold.Mode())
	}
	if err := nilHold.ValidateForStore(owner); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("nilHold.ValidateForStore = %v, want object.ErrCapabilityUnavailable", err)
	}
	nilStoreHold := &fsMaintenanceHold{mode: gc.LockShared}
	if nilStoreHold.Active() {
		t.Fatal("expected fsMaintenanceHold{store: nil}.Active() == false")
	}
	if err := nilStoreHold.ValidateForStore(object.StoreID{}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("fsMaintenanceHold{store: nil}.ValidateForStore(zero) = %v, want object.ErrCapabilityUnavailable", err)
	}
	zeroLocker := gc.NewMaintenanceLocker(object.StoreID{}, "zero-owner")
	if err := zeroLocker.Hold(ctx, gc.LockShared, time.Second, func(_ context.Context, innerHold gc.MaintenanceHold) error {
		zeroStoreHold := &fsMaintenanceHold{inner: innerHold, store: &ObjectStore{}, mode: gc.LockShared}
		if zeroStoreHold.Active() {
			t.Fatal("expected fsMaintenanceHold with unset store.storeID to report Active() == false even with matching zero inner hold")
		}
		if err := zeroStoreHold.ValidateForStore(object.StoreID{}); !errors.Is(err, object.ErrCapabilityUnavailable) {
			t.Fatalf("fsMaintenanceHold with unset store.storeID ValidateForStore(zero) = %v, want object.ErrCapabilityUnavailable", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("zeroLocker.Hold: %v", err)
	}
}

func TestRebuildPackIndexHeldAndImportAlternateObjects(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	lenderDir := filepath.Join(t.TempDir(), "lender")
	borrowDir := filepath.Join(t.TempDir(), "borrower")
	lender, err := openInternalTestObjectsWithOptions(t, context.Background(), filepath.Join(lenderDir, "objects"), object.SHA1, ObjectOptions{
		SharedDir: lenderDir,
		PIDLock:   lockfile.PIDLockOptions{PID: 1001},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lender.Close() }()

	altBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("from-alternate\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := lender.Persist(ctx, altBlob); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(borrowDir, "objects", "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(borrowDir, "objects", "info", "alternates"), []byte(filepath.Join(lenderDir, "objects")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	borrower, err := openInternalTestObjectsWithOptions(t, context.Background(), filepath.Join(borrowDir, "objects"), object.SHA1, ObjectOptions{
		SharedDir: borrowDir,
		PIDLock:   lockfile.PIDLockOptions{PID: 1002},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = borrower.Close() }()

	written, err := borrower.ImportAlternateObjects(ctx, []object.ID{altBlob.ID()}, corepack.DefaultWriteOptions(), true, time.Second)
	if err != nil || len(written) != 1 {
		t.Fatalf("ImportAlternateObjects = (%v, %v), want 1 local pack", written, err)
	}

	stems, err := borrower.ListPackFileStems(ctx)
	if err != nil || len(stems) != 1 {
		t.Fatalf("ListPackFileStems = (%v, %v), want 1 stem", stems, err)
	}
	stem := stems[0]
	idxPath := filepath.Join(borrowDir, "objects", "pack", stem+".idx")
	if err := os.Remove(idxPath); err != nil {
		t.Fatalf("Remove(.idx): %v", err)
	}

	// Shared hold must be rejected; exclusive hold rebuilds `.idx` and `.rev` cleanly!
	if err := borrower.HoldMaintenance(ctx, gc.LockShared, time.Second, func(hCtx context.Context, shHold gc.MaintenanceHold) error {
		_, rErr := borrower.RebuildPackIndexHeld(hCtx, stem, true, nil, shHold)
		if !errors.Is(rErr, object.ErrCapabilityUnavailable) {
			t.Fatalf("RebuildPackIndexHeld(shared hold) = %v, want ErrCapabilityUnavailable", rErr)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := borrower.HoldMaintenance(ctx, gc.LockExclusive, time.Second, func(hCtx context.Context, exHold gc.MaintenanceHold) error {
		rb, rErr := borrower.RebuildPackIndexHeld(hCtx, stem, true, nil, exHold)
		if rErr != nil || rb.EntryCount != 1 {
			t.Fatalf("RebuildPackIndexHeld(exclusive hold) = (%+v, %v)", rb, rErr)
		}
		// Write MIDX and stale `.bitmap` sidecars, then verify `RetireMIDXHeld` and `RetireBitmapsHeld`
		// reject negative `waitBound` / shared holds and succeed under exclusive hold!
		if _, mErr := borrower.WriteMIDXHeld(hCtx, midx.CandidateWriteOptions{}, exHold); mErr != nil {
			t.Fatalf("WriteMIDXHeld: %v", mErr)
		}
		if _, rErr := borrower.RetireMIDXHeld(hCtx, -time.Second, exHold); !errors.Is(rErr, gc.ErrInvalidOptions) {
			t.Fatalf("RetireMIDXHeld(negative waitBound) = %v, want gc.ErrInvalidOptions", rErr)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	staleBM := filepath.Join(borrowDir, "objects", "pack", stem+".bitmap")
	keepBM := filepath.Join(borrowDir, "objects", "pack", "multi-pack-index-keep.bitmap")
	if err := os.WriteFile(staleBM, []byte("corrupt-pack-bm"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keepBM, []byte("kept-bm"), 0o444); err != nil {
		t.Fatal(err)
	}

	if err := borrower.HoldMaintenance(ctx, gc.LockShared, time.Second, func(hCtx context.Context, shHold gc.MaintenanceHold) error {
		if _, mErr := borrower.RetireMIDXHeld(hCtx, time.Second, shHold); !errors.Is(mErr, object.ErrCapabilityUnavailable) {
			t.Fatalf("RetireMIDXHeld(shared hold) = %v, want ErrCapabilityUnavailable", mErr)
		}
		if _, bErr := borrower.RetireBitmapsHeld(hCtx, nil, false, shHold); !errors.Is(bErr, object.ErrCapabilityUnavailable) {
			t.Fatalf("RetireBitmapsHeld(shared hold) = %v, want ErrCapabilityUnavailable", bErr)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := borrower.HoldMaintenance(ctx, gc.LockExclusive, time.Second, func(hCtx context.Context, exHold gc.MaintenanceHold) error {
		remBM, bErr := borrower.RetireBitmapsHeld(hCtx, []string{keepBM}, false, exHold)
		if bErr != nil || len(remBM) != 1 || remBM[0] != filepath.Clean(staleBM) {
			t.Fatalf("RetireBitmapsHeld(exclusive) = (%v, %v), want [%s]", remBM, bErr, staleBM)
		}
		if _, stErr := os.Stat(keepBM); stErr != nil {
			t.Fatalf("expected kept bitmap preserved: %v", stErr)
		}
		remMIDX, mErr := borrower.RetireMIDXHeld(hCtx, time.Second, exHold)
		if mErr != nil || len(remMIDX) == 0 {
			t.Fatalf("RetireMIDXHeld(exclusive) = (%v, %v), want retired MIDX", remMIDX, mErr)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
