package idxfile

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/index/dirc"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestFileStoreLockWaitAndMidReadRenameRetry(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-index-concurrent",
		"REQ-index-replace-exclusive",
		"REQ-index-replace-optimistic",
		"REQ-index-file-index-exclusion",
		"REQ-index-file-wait",
		"REQ-index-file-replaced-check",
		"REQ-index-file-record-read",
	)

	ctx := context.Background()
	dir := t.TempDir()
	id1 := mustFileTestID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustFileTestID(t, object.SHA1, "2222222222222222222222222222222222222222")

	store, err := Open(ctx, dir, object.SHA1, Options{
		WaitBound: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	// 1. Exclusive index.lock wait bound expiry reports LockHeldError with Path="index.lock" (REQ-index-file-wait).
	lease, err := store.LockIndex(ctx, 0)
	if err != nil {
		t.Fatalf("LockIndex: %v", err)
	}
	var lockHeld *index.LockHeldError
	if _, err := store.LockIndex(ctx, 10*time.Millisecond); !errors.Is(err, index.ErrLockHeld) || !errors.As(err, &lockHeld) {
		t.Fatalf("expected ErrLockHeld while index.lock is held, got %v", err)
	}
	if lockHeld.Path != "index.lock" {
		t.Fatalf("lockHeld.Path = %q, want \"index.lock\"", lockHeld.Path)
	}

	// Releasing holder while contender waits allows contender to acquire index.lock.
	var releaseWG sync.WaitGroup
	releaseWG.Add(1)
	defer releaseWG.Wait()
	go func() {
		defer releaseWG.Done()
		timer := time.NewTimer(15 * time.Millisecond)
		<-timer.C
		_ = lease.Rollback()
	}()
	contender, err := store.LockIndex(ctx, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("contender LockIndex after holder release: %v", err)
	}

	idx1 := index.New(object.SHA1)
	_ = idx1.Set(index.Entry{Path: "one.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
	if _, err := contender.Commit(ctx, idx1); err != nil {
		t.Fatalf("contender.Commit: %v", err)
	}

	// 2. Mid-read rename retry within WaitBound succeeds when concurrent rename settles (REQ-index-file-record-read).
	idx2 := index.New(object.SHA1)
	_ = idx2.Set(index.Entry{Path: "one.txt", Mode: object.ModeRegular, ID: id2, Stage: index.StageMerged})
	_ = idx2.Set(index.Entry{Path: "two.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
	idx2Bytes, err := dirc.Encode(idx2, dirc.EncodeOptions{Version: 2})
	if err != nil {
		t.Fatalf("Encode idx2: %v", err)
	}

	retryStore, err := Open(ctx, dir, object.SHA1, Options{
		WaitBound: 50 * time.Millisecond,
		onReadRetry: func(attempt int) {
			if attempt == 0 {
				tmp := filepath.Join(dir, "index.concurrent")
				_ = os.WriteFile(tmp, idx2Bytes, 0o644)
				_ = os.Rename(tmp, filepath.Join(dir, "index"))
			}
		},
	})
	if err != nil {
		t.Fatalf("Open retryStore: %v", err)
	}
	defer func() { _ = retryStore.Close() }()

	snapAfterRetry, err := retryStore.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex with single mid-read rename should succeed on retry, got %v", err)
	}
	if !snapAfterRetry.Index.EqualLogical(idx2) {
		t.Fatalf("expected ReadIndex to observe replaced idx2 after retry")
	}

	// 3. Perpetual mid-read rename exceeding WaitBound fails with LockHeldError{Path: "index"} (REQ-index-file-record-read).
	exhaustStore, err := Open(ctx, dir, object.SHA1, Options{
		WaitBound: 5 * time.Millisecond,
		onReadRetry: func(attempt int) {
			tmp := filepath.Join(dir, "index.churn")
			payload := idx1
			if attempt%2 == 0 {
				payload = idx2
			}
			raw, _ := dirc.Encode(payload, dirc.EncodeOptions{Version: 2})
			_ = os.WriteFile(tmp, raw, 0o644)
			_ = os.Rename(tmp, filepath.Join(dir, "index"))
		},
	})
	if err != nil {
		t.Fatalf("Open exhaustStore: %v", err)
	}
	defer func() { _ = exhaustStore.Close() }()

	var readLockHeld *index.LockHeldError
	if _, err := exhaustStore.ReadIndex(ctx); !errors.Is(err, index.ErrLockHeld) || !errors.As(err, &readLockHeld) {
		t.Fatalf("expected ErrLockHeld on mid-read retry exhaustion, got %v", err)
	}
	if readLockHeld.Path != "index" {
		t.Fatalf("readLockHeld.Path = %q, want \"index\"", readLockHeld.Path)
	}

	// 4. Concurrent optimistic ReplaceIndex in split-index mode from the same snapshot:
	// 1 winner, N-1 ErrReplaced, and final persisted index matches winner.
	splitDir := t.TempDir()
	splitStore, err := Open(ctx, splitDir, object.SHA1, Options{
		SplitIndex:      true,
		MaxSplitPercent: 20,
		WaitBound:       250 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Open splitStore: %v", err)
	}
	defer func() { _ = splitStore.Close() }()

	snapInit, err := splitStore.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex snapInit: %v", err)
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
	baseSnap, err := splitStore.ReplaceIndex(ctx, snapInit, seedIdx)
	if err != nil {
		t.Fatalf("ReplaceIndex seedIdx: %v", err)
	}

	const workers = 6
	var (
		wins     atomic.Int32
		replaced atomic.Int32
		wg       sync.WaitGroup
		winnerMu sync.Mutex
		winner   *index.Index
	)
	start := make(chan struct{})
	for i := range workers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			<-start
			next := baseSnap.Index.Clone()
			_, _ = next.SetStat(index.Entry{
				Path:  fmt.Sprintf("concurrent-%d.txt", workerID),
				Mode:  object.ModeRegular,
				ID:    id1,
				Stage: index.StageMerged,
				Stat:  index.Stat{Size: uint32(workerID + 10)},
			}, false)
			_, rErr := splitStore.ReplaceIndex(ctx, baseSnap, next)
			if rErr == nil {
				wins.Add(1)
				winnerMu.Lock()
				winner = next
				winnerMu.Unlock()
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
	finalSnap, err := splitStore.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex finalSnap: %v", err)
	}
	if !finalSnap.Index.EqualValue(winner) {
		t.Fatalf("final persisted split index does not match winning ReplaceIndex")
	}
}
