package idxmem

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestMemStoreConcurrentOptimisticContentionAndExclusiveLease(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-index-replace-exclusive",
		"REQ-index-replace-optimistic",
		"REQ-index-concurrent",
	)

	ctx := context.Background()
	id1 := mustTestID(t, "1111111111111111111111111111111111111111")

	store, storeErr := New(
		object.SHA1, Options{

			WaitBound: 100 * time.Millisecond,
		})
	if storeErr !=

		// 1. Exclusive LockIndex blocks concurrent LockIndex with waitBound=0 with ErrLockHeld.
		nil {
		t.Fatalf("New: %v", storeErr)
	}

	lease, err := store.LockIndex(ctx, 0)
	if err != nil {
		t.Fatalf("LockIndex: %v", err)
	}
	var lockHeld *index.LockHeldError
	if _, err := store.LockIndex(ctx, 5*time.Millisecond); !errors.Is(err, index.ErrLockHeld) || !errors.As(err, &lockHeld) {
		t.Fatalf("expected ErrLockHeld while lease held, got %v", err)
	}
	if lockHeld.Path != "index.lock" {
		t.Fatalf("lockHeld.Path = %q, want \"index.lock\"", lockHeld.Path)
	}
	if err := lease.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	// Second Rollback is a no-op.
	if err := lease.Rollback(); err != nil {
		t.Fatalf("second Rollback: %v", err)
	}

	// 2. Concurrent optimistic ReplaceIndex from the same initial snapshot:
	// exactly 1 writer wins and N-1 writers fail with ErrReplaced (REQ-index-replace-optimistic).
	baseSnap, err := store.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex: %v", err)
	}

	const workers = 8
	var wins, replaced atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})

	for i := range workers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			<-start
			next := baseSnap.Index.Clone()
			_, _ = next.SetStat(index.Entry{
				Path:  "file.txt",
				Mode:  object.ModeRegular,
				ID:    id1,
				Stage: index.StageMerged,
				Stat:  index.Stat{Size: uint32(workerID + 1)},
			}, false)
			_, rErr := store.ReplaceIndex(ctx, baseSnap, next)
			if rErr == nil {
				wins.Add(1)
			} else if errors.Is(rErr, index.ErrReplaced) {
				replaced.Add(1)
			} else {
				t.Errorf("unexpected ReplaceIndex error: %v", rErr)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if wins.Load() != 1 || replaced.Load() != workers-1 {
		t.Fatalf("expected 1 win and %d ErrReplaced, got wins=%d replaced=%d", workers-1, wins.Load(), replaced.Load())
	}
}
