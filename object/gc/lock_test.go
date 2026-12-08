package gc_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
)

func TestMaintenanceLockerCoordinationAndFencing(t *testing.T) {
	t.Parallel()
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
		if err := gc.ValidateGraphWriteHold(h, owner); err != nil {
			t.Fatalf("ValidateGraphWriteHold failed inside hold: %v", err)
		}
		if err := gc.ValidateMaintenanceHold(h, otherOwner); !errors.Is(err, object.ErrCapabilityUnavailable) {
			t.Fatalf("ValidateMaintenanceHold for wrong store got %v, want ErrCapabilityUnavailable", err)
		}
		if err := gc.ValidateMaintenanceHold(h, object.StoreID{}); !errors.Is(err, object.ErrCapabilityUnavailable) {
			t.Fatalf("ValidateMaintenanceHold for zero StoreID got %v, want ErrCapabilityUnavailable", err)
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

	// Zero vs freshly allocated StoreID values remain distinct across lockers and holds.
	zeroLocker := gc.NewMaintenanceLocker(object.StoreID{}, "zero-lock")
	freshOwner := object.NewStoreID()
	if err := zeroLocker.Hold(ctx, gc.LockShared, time.Second, func(_ context.Context, h gc.MaintenanceHold) error {
		if err := gc.ValidateMaintenanceHold(h, object.StoreID{}); err != nil {
			t.Fatalf("ValidateMaintenanceHold(zero locker, zero StoreID) = %v, want nil", err)
		}
		return gc.ValidateMaintenanceHold(h, freshOwner)
	}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("ValidateMaintenanceHold(zero locker, freshOwner) = %v, want ErrCapabilityUnavailable", err)
	}
}
