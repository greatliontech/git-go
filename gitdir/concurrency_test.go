package gitdir_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/stores/index/file"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestGitdirStoreConcurrentLockWaitAndOptimisticReplace(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-index-concurrent",
		"REQ-index-replace-exclusive",
		"REQ-index-replace-optimistic",
		"REQ-index-file-index-exclusion",
		"REQ-index-file-wait",
		"REQ-index-file-replaced-check",
	)

	ctx := context.Background()
	gitDir := t.TempDir()
	id1 := mustGitdirTestID(t, object.SHA1, "1111111111111111111111111111111111111111")

	store, err := gitdir.OpenIndex(ctx, gitDir, object.SHA1, gitdir.IndexOptions{
		File: idxfile.Options{
			SplitIndex:      true,
			MaxSplitPercent: 20,
			WaitBound:       250 * time.Millisecond,
		},
	})
	if err != nil {
		t.Fatalf("OpenIndex: %v", err)
	}
	defer func() { _ = store.Close() }()

	// 1. Exclusive lock held past finite waitBound returns ErrLockHeld with index.lock path.
	holder, err := store.LockIndex(ctx, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("holder LockIndex: %v", err)
	}
	_, err = store.LockIndex(ctx, 15*time.Millisecond)
	if !errors.Is(err, index.ErrLockHeld) {
		_ = holder.Rollback()
		t.Fatalf("expected ErrLockHeld while holder owns lock, got %v", err)
	}
	var lhe *index.LockHeldError
	if !errors.As(err, &lhe) || lhe.Path != "index.lock" {
		_ = holder.Rollback()
		t.Fatalf("expected LockHeldError{Path: \"index.lock\"}, got %+v", lhe)
	}

	// Releasing holder while contender waits allows contender to acquire the lock.
	var releaseWG sync.WaitGroup
	releaseWG.Add(1)
	defer releaseWG.Wait()
	go func() {
		defer releaseWG.Done()
		timer := time.NewTimer(15 * time.Millisecond)
		<-timer.C
		_ = holder.Rollback()
	}()
	contender, err := store.LockIndex(ctx, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("contender LockIndex after holder release: %v", err)
	}
	seedIdx := index.New(object.SHA1)
	for i := range 5 {
		_ = seedIdx.Set(index.Entry{
			Path:  fmt.Sprintf("seed-%d.txt", i),
			Mode:  object.ModeRegular,
			ID:    id1,
			Stage: index.StageMerged,
		})
	}
	baseSnap, err := contender.Commit(ctx, seedIdx)
	if err != nil {
		t.Fatalf("contender Commit: %v", err)
	}

	// 2. N concurrent optimistic ReplaceIndex callers from the same snapshot:
	// exactly 1 wins and N-1 fail with ErrReplaced.
	const workers = 6
	var (
		wins     atomic.Int32
		replaced atomic.Int32
		wg       sync.WaitGroup
		winnerMu sync.Mutex
		winner   *index.Index
	)
	start := make(chan struct{})
	for w := range workers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			<-start
			cand := baseSnap.Index.Clone()
			_ = cand.Set(index.Entry{
				Path:  fmt.Sprintf("winner-%d.txt", workerID),
				Mode:  object.ModeRegular,
				ID:    id1,
				Stage: index.StageMerged,
			})
			_, rErr := store.ReplaceIndex(ctx, baseSnap, cand)
			switch {
			case rErr == nil:
				wins.Add(1)
				winnerMu.Lock()
				winner = cand
				winnerMu.Unlock()
			case errors.Is(rErr, index.ErrReplaced):
				replaced.Add(1)
			default:
				t.Errorf("worker %d unexpected ReplaceIndex error: %v", workerID, rErr)
			}
		}(w)
	}
	close(start)
	wg.Wait()

	if wins.Load() != 1 || replaced.Load() != workers-1 {
		t.Fatalf("wins=%d replaced=%d, want 1 and %d", wins.Load(), replaced.Load(), workers-1)
	}

	finalSnap, err := store.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex final: %v", err)
	}
	if !finalSnap.Index.EqualValue(winner) {
		t.Fatalf("final persisted index does not match winning ReplaceIndex")
	}
}
