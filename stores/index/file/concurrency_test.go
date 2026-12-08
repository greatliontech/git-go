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
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
)

type transientReadTree struct {
	filetree.Tree
	mu                 sync.Mutex
	readCalls          int
	postReadPending    bool
	postReadPath       string
	postReadLstatCalls int
	onReadFile         func(call int) error
	onPostReadLstat    func(call int) error
	afterPostReadLstat func(call int)
}

func (t *transientReadTree) ReadFile(ctx context.Context, path string) ([]byte, error) {
	t.mu.Lock()
	t.readCalls++
	call := t.readCalls
	hook := t.onReadFile
	t.mu.Unlock()
	if hook != nil {
		if err := hook(call); err != nil {
			return nil, err
		}
	}
	data, err := t.Tree.ReadFile(ctx, path)
	if err == nil {
		t.mu.Lock()
		t.postReadPending = true
		t.postReadPath = path
		t.mu.Unlock()
	}
	return data, err
}

func (t *transientReadTree) Lstat(ctx context.Context, path string) (filetree.EntryInfo, error) {
	var (
		postCall  int
		hook      func(call int) error
		afterHook func(call int)
	)
	t.mu.Lock()
	if t.postReadPending && path == t.postReadPath {
		t.postReadPending = false
		t.postReadPath = ""
		t.postReadLstatCalls++
		postCall = t.postReadLstatCalls
		hook = t.onPostReadLstat
		afterHook = t.afterPostReadLstat
	}
	t.mu.Unlock()
	if postCall > 0 && hook != nil {
		if err := hook(postCall); err != nil {
			return filetree.EntryInfo{}, err
		}
	}
	info, err := t.Tree.Lstat(ctx, path)
	if err == nil && postCall > 0 && afterHook != nil {
		afterHook(postCall)
	}
	return info, err
}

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
	var (
		releaseWG  sync.WaitGroup
		releaseErr error
	)
	releaseWG.Add(1)
	go func() {
		defer releaseWG.Done()
		timer := time.NewTimer(15 * time.Millisecond)
		defer timer.Stop()
		<-timer.C
		releaseErr = lease.Rollback()
	}()
	contender, err := store.LockIndex(ctx, 2*time.Second)
	releaseWG.Wait()
	if releaseErr != nil {
		t.Fatalf("holder Rollback: %v", releaseErr)
	}
	if err != nil {
		t.Fatalf("contender LockIndex after holder release: %v", err)
	}

	idx1 := index.New(object.SHA1)
	_ = idx1.Set(index.Entry{Path: "one.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
	if _, err := contender.Commit(ctx, idx1); err != nil {
		t.Fatalf("contender.Commit: %v", err)
	}
	idx1Bytes, err := dirc.Encode(idx1, dirc.EncodeOptions{Version: 2})
	if err != nil {
		t.Fatalf("Encode idx1: %v", err)
	}

	// 2. Mid-read rename retry within WaitBound succeeds when concurrent rename settles (REQ-index-file-record-read).
	idx2 := index.New(object.SHA1)
	_ = idx2.Set(index.Entry{Path: "one.txt", Mode: object.ModeRegular, ID: id2, Stage: index.StageMerged})
	_ = idx2.Set(index.Entry{Path: "two.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
	idx2Bytes, err := dirc.Encode(idx2, dirc.EncodeOptions{Version: 2})
	if err != nil {
		t.Fatalf("Encode idx2: %v", err)
	}

	retryAttempts := 0
	retryStore, err := Open(ctx, dir, object.SHA1, Options{
		WaitBound: 250 * time.Millisecond,
		onReadRetry: func(attempt int) {
			retryAttempts++
			if attempt == 0 {
				tmp := filepath.Join(dir, "index.concurrent")
				if wErr := os.WriteFile(tmp, idx2Bytes, 0o644); wErr != nil {
					t.Errorf("WriteFile index.concurrent: %v", wErr)
					return
				}
				if rErr := os.Rename(tmp, filepath.Join(dir, "index")); rErr != nil {
					t.Errorf("Rename index.concurrent: %v", rErr)
				}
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
	if retryAttempts != 2 {
		t.Fatalf("retryAttempts = %d, want 2", retryAttempts)
	}
	if !snapAfterRetry.Index.EqualLogical(idx2) {
		t.Fatalf("expected ReadIndex to observe replaced idx2 after retry")
	}

	// 3. Perpetual mid-read rename exceeding WaitBound fails with LockHeldError{Path: "index"} (REQ-index-file-record-read).
	exhaustAttempts := 0
	exhaustStore, err := Open(ctx, dir, object.SHA1, Options{
		WaitBound: 5 * time.Millisecond,
		onReadRetry: func(attempt int) {
			exhaustAttempts++
			tmp := filepath.Join(dir, "index.churn")
			raw := idx1Bytes
			if attempt%2 == 0 {
				raw = idx2Bytes
			}
			if wErr := os.WriteFile(tmp, raw, 0o644); wErr != nil {
				t.Errorf("WriteFile index.churn: %v", wErr)
				return
			}
			if rErr := os.Rename(tmp, filepath.Join(dir, "index")); rErr != nil {
				t.Errorf("Rename index.churn: %v", rErr)
			}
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
	if exhaustAttempts < 2 {
		t.Fatalf("exhaustAttempts = %d, want >= 2 retries before WaitBound expiry", exhaustAttempts)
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
		WaitBound:       5 * time.Second,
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

func TestReadIndexMidReadRetryMatrix(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-index-file-record-read", "REQ-index-file-no-index", "REQ-index-concurrent")

	ctx := context.Background()
	id1 := mustFileTestID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustFileTestID(t, object.SHA1, "2222222222222222222222222222222222222222")

	idx1 := index.New(object.SHA1)
	_ = idx1.Set(index.Entry{Path: "a.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
	idx1Bytes, err := dirc.Encode(idx1, dirc.EncodeOptions{Version: 2})
	if err != nil {
		t.Fatalf("Encode idx1: %v", err)
	}

	idx2 := index.New(object.SHA1)
	_ = idx2.Set(index.Entry{Path: "a.txt", Mode: object.ModeRegular, ID: id2, Stage: index.StageMerged})
	_ = idx2.Set(index.Entry{Path: "b.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
	idx2Bytes, err := dirc.Encode(idx2, dirc.EncodeOptions{Version: 2})
	if err != nil {
		t.Fatalf("Encode idx2: %v", err)
	}

	t.Run("slow_initial_read_exceeding_wait_bound_still_retries_once", func(t *testing.T) {
		t.Parallel()
		mem := filetree.NewMem(filetree.MemOptions{})
		if err := mem.PublishFile(ctx, "index", idx1Bytes, filetree.WriteOptions{}); err != nil {
			t.Fatalf("seed index: %v", err)
		}
		attempts := 0
		st, err := OpenTree(ctx, mem, object.SHA1, Options{
			WaitBound: 15 * time.Millisecond,
			onReadRetry: func(attempt int) {
				attempts++
				if attempt == 0 {
					time.Sleep(35 * time.Millisecond)
					if pErr := mem.PublishFile(ctx, "index", idx2Bytes, filetree.WriteOptions{}); pErr != nil {
						t.Errorf("PublishFile idx2: %v", pErr)
					}
				}
			},
		})
		if err != nil {
			t.Fatalf("OpenTree: %v", err)
		}
		defer func() { _ = st.Close() }()

		snap, err := st.ReadIndex(ctx)
		if err != nil {
			t.Fatalf("ReadIndex after slow initial read + single rename: %v", err)
		}
		if attempts != 2 {
			t.Fatalf("attempts = %d, want 2", attempts)
		}
		if !snap.Index.EqualLogical(idx2) {
			t.Fatalf("expected idx2 after retry")
		}
	})

	t.Run("multi_mid_read_renames_within_wait_bound_succeeds", func(t *testing.T) {
		t.Parallel()
		mem := filetree.NewMem(filetree.MemOptions{})
		if err := mem.PublishFile(ctx, "index", idx1Bytes, filetree.WriteOptions{}); err != nil {
			t.Fatalf("seed index: %v", err)
		}
		attempts := 0
		st, err := OpenTree(ctx, mem, object.SHA1, Options{
			WaitBound: 250 * time.Millisecond,
			onReadRetry: func(attempt int) {
				attempts++
				if attempt < 3 {
					raw := idx2Bytes
					if attempt%2 == 1 {
						raw = idx1Bytes
					}
					if pErr := mem.PublishFile(ctx, "index", raw, filetree.WriteOptions{}); pErr != nil {
						t.Errorf("PublishFile attempt %d: %v", attempt, pErr)
					}
				}
			},
		})
		if err != nil {
			t.Fatalf("OpenTree: %v", err)
		}
		defer func() { _ = st.Close() }()

		snap, err := st.ReadIndex(ctx)
		if err != nil {
			t.Fatalf("ReadIndex across 3 mid-read renames within WaitBound: %v", err)
		}
		if attempts != 4 {
			t.Fatalf("attempts = %d, want 4", attempts)
		}
		if !snap.Index.EqualLogical(idx2) {
			t.Fatalf("expected idx2 after 3 mid-read renames settled")
		}
	})

	t.Run("zero_wait_bound_does_not_retry_mid_read_rename", func(t *testing.T) {
		t.Parallel()
		mem := filetree.NewMem(filetree.MemOptions{})
		if err := mem.PublishFile(ctx, "index", idx1Bytes, filetree.WriteOptions{}); err != nil {
			t.Fatalf("seed index: %v", err)
		}
		attempts := 0
		st, err := OpenTree(ctx, mem, object.SHA1, Options{
			WaitBound: 0,
			onReadRetry: func(attempt int) {
				attempts++
				if attempt == 0 {
					if pErr := mem.PublishFile(ctx, "index", idx2Bytes, filetree.WriteOptions{}); pErr != nil {
						t.Errorf("PublishFile idx2: %v", pErr)
					}
				}
			},
		})
		if err != nil {
			t.Fatalf("OpenTree: %v", err)
		}
		defer func() { _ = st.Close() }()

		var lockHeld *index.LockHeldError
		if _, err := st.ReadIndex(ctx); !errors.Is(err, index.ErrLockHeld) || !errors.As(err, &lockHeld) {
			t.Fatalf("ReadIndex(WaitBound=0) on mid-read rename = %v, want ErrLockHeld", err)
		}
		if lockHeld.Path != "index" {
			t.Fatalf("lockHeld.Path = %q, want \"index\"", lockHeld.Path)
		}
		if attempts != 1 {
			t.Fatalf("attempts = %d, want 1", attempts)
		}
	})

	t.Run("canceled_context_beats_lock_held_on_mid_read_rename", func(t *testing.T) {
		t.Parallel()
		// 1. WaitBound == 0: cancel right after post-ReadFile Lstat so
		// waitForReadRetry is entered with a canceled context and zero wait bound.
		{
			mem := filetree.NewMem(filetree.MemOptions{})
			if err := mem.PublishFile(ctx, "index", idx1Bytes, filetree.WriteOptions{}); err != nil {
				t.Fatalf("seed index: %v", err)
			}
			readCtx, cancel := context.WithCancel(ctx)
			tr := &transientReadTree{
				Tree: mem,
				afterPostReadLstat: func(call int) {
					if call == 1 {
						cancel()
					}
				},
			}
			st, err := OpenTree(ctx, tr, object.SHA1, Options{
				WaitBound: 0,
				onReadRetry: func(attempt int) {
					if attempt == 0 {
						if pErr := mem.PublishFile(ctx, "index", idx2Bytes, filetree.WriteOptions{}); pErr != nil {
							t.Errorf("PublishFile idx2: %v", pErr)
						}
					}
				},
			})
			if err != nil {
				cancel()
				t.Fatalf("OpenTree zero waitBound: %v", err)
			}
			_, err = st.ReadIndex(readCtx)
			_ = st.Close()
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("ReadIndex(WaitBound=0) with mid-read cancel = %v, want context.Canceled", err)
			}
		}

		// 2. Positive WaitBound expired: attempt 0 anchors deadline, attempt 1
		// sleeps past WaitBound and displaces again, and post-ReadFile Lstat(2)
		// cancels readCtx right before waitForReadRetry evaluates expiry.
		{
			mem := filetree.NewMem(filetree.MemOptions{})
			if err := mem.PublishFile(ctx, "index", idx1Bytes, filetree.WriteOptions{}); err != nil {
				t.Fatalf("seed index: %v", err)
			}
			readCtx, cancel := context.WithCancel(ctx)
			attempts := 0
			tr := &transientReadTree{
				Tree: mem,
				afterPostReadLstat: func(call int) {
					if call == 2 {
						cancel()
					}
				},
			}
			st, err := OpenTree(ctx, tr, object.SHA1, Options{
				WaitBound: 5 * time.Millisecond,
				onReadRetry: func(attempt int) {
					attempts++
					raw := idx2Bytes
					if attempt == 1 {
						time.Sleep(15 * time.Millisecond)
						raw = idx1Bytes
					}
					if pErr := mem.PublishFile(ctx, "index", raw, filetree.WriteOptions{}); pErr != nil {
						t.Errorf("PublishFile attempt %d: %v", attempt, pErr)
					}
				},
			})
			if err != nil {
				cancel()
				t.Fatalf("OpenTree expired waitBound: %v", err)
			}
			_, err = st.ReadIndex(readCtx)
			_ = st.Close()
			if attempts != 2 {
				t.Fatalf("expired waitBound cancel attempts = %d, want 2", attempts)
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("ReadIndex(expired WaitBound) with mid-read cancel = %v, want context.Canceled", err)
			}
		}
	})

	t.Run("transient_enoent_on_readfile_after_slow_attempt0_retries_and_succeeds", func(t *testing.T) {
		t.Parallel()
		mem := filetree.NewMem(filetree.MemOptions{})
		if err := mem.PublishFile(ctx, "index", idx1Bytes, filetree.WriteOptions{}); err != nil {
			t.Fatalf("seed index: %v", err)
		}
		tr := &transientReadTree{
			Tree: mem,
			onReadFile: func(call int) error {
				if call == 1 {
					time.Sleep(35 * time.Millisecond)
					if pErr := mem.PublishFile(ctx, "index", idx2Bytes, filetree.WriteOptions{}); pErr != nil {
						t.Errorf("PublishFile idx2: %v", pErr)
					}
					return &filetree.NoEntryError{Path: "index", Reason: "transient swap gap"}
				}
				return nil
			},
		}
		st, err := OpenTree(ctx, tr, object.SHA1, Options{WaitBound: 15 * time.Millisecond})
		if err != nil {
			t.Fatalf("OpenTree: %v", err)
		}
		defer func() { _ = st.Close() }()

		snap, err := st.ReadIndex(ctx)
		if err != nil {
			t.Fatalf("ReadIndex after transient ReadFile ErrNoEntry: %v", err)
		}
		if !snap.Index.EqualLogical(idx2) {
			t.Fatalf("expected idx2 after transient ReadFile ErrNoEntry retry")
		}
	})

	t.Run("transient_enoent_on_post_read_lstat_after_slow_attempt0_retries_and_succeeds", func(t *testing.T) {
		t.Parallel()
		mem := filetree.NewMem(filetree.MemOptions{})
		if err := mem.PublishFile(ctx, "index", idx1Bytes, filetree.WriteOptions{}); err != nil {
			t.Fatalf("seed index: %v", err)
		}
		tr := &transientReadTree{
			Tree: mem,
			onPostReadLstat: func(call int) error {
				if call == 1 {
					time.Sleep(35 * time.Millisecond)
					if pErr := mem.PublishFile(ctx, "index", idx2Bytes, filetree.WriteOptions{}); pErr != nil {
						t.Errorf("PublishFile idx2: %v", pErr)
					}
					return &filetree.NoEntryError{Path: "index", Reason: "transient post-read swap gap"}
				}
				return nil
			},
		}
		st, err := OpenTree(ctx, tr, object.SHA1, Options{WaitBound: 15 * time.Millisecond})
		if err != nil {
			t.Fatalf("OpenTree: %v", err)
		}
		defer func() { _ = st.Close() }()

		snap, err := st.ReadIndex(ctx)
		if err != nil {
			t.Fatalf("ReadIndex after transient post-read Lstat ErrNoEntry: %v", err)
		}
		if !snap.Index.EqualLogical(idx2) {
			t.Fatalf("expected idx2 after transient post-read Lstat ErrNoEntry retry")
		}
	})

	t.Run("transient_enoent_zero_wait_bound_and_perpetual_exhaustion", func(t *testing.T) {
		t.Parallel()
		mem := filetree.NewMem(filetree.MemOptions{})
		if err := mem.PublishFile(ctx, "index", idx1Bytes, filetree.WriteOptions{}); err != nil {
			t.Fatalf("seed index: %v", err)
		}
		trZero := &transientReadTree{
			Tree: mem,
			onReadFile: func(call int) error {
				return &filetree.NoEntryError{Path: "index", Reason: "transient"}
			},
		}
		stZero, err := OpenTree(ctx, trZero, object.SHA1, Options{WaitBound: 0})
		if err != nil {
			t.Fatalf("OpenTree zero: %v", err)
		}
		defer func() { _ = stZero.Close() }()
		var lockHeld *index.LockHeldError
		if _, err := stZero.ReadIndex(ctx); !errors.Is(err, index.ErrLockHeld) || !errors.As(err, &lockHeld) || lockHeld.Path != "index" {
			t.Fatalf("ReadIndex(WaitBound=0, ReadFile ErrNoEntry) = %v, want LockHeldError{Path:\"index\"}", err)
		}
		if trZero.readCalls != 1 {
			t.Fatalf("zero wait bound readCalls = %d, want 1", trZero.readCalls)
		}

		trPerp := &transientReadTree{
			Tree: mem,
			onReadFile: func(call int) error {
				return &filetree.NoEntryError{Path: "index", Reason: "perpetual"}
			},
		}
		stPerp, err := OpenTree(ctx, trPerp, object.SHA1, Options{WaitBound: 6 * time.Millisecond})
		if err != nil {
			t.Fatalf("OpenTree perp: %v", err)
		}
		defer func() { _ = stPerp.Close() }()
		lockHeld = nil
		if _, err := stPerp.ReadIndex(ctx); !errors.Is(err, index.ErrLockHeld) || !errors.As(err, &lockHeld) || lockHeld.Path != "index" {
			t.Fatalf("ReadIndex(WaitBound=6ms, perpetual ReadFile ErrNoEntry) = %v, want LockHeldError{Path:\"index\"}", err)
		}
		if trPerp.readCalls < 2 {
			t.Fatalf("perpetual ReadFile ErrNoEntry readCalls = %d, want >= 2", trPerp.readCalls)
		}
	})

	t.Run("mid_read_removal_settles_to_absent_empty_snapshot", func(t *testing.T) {
		t.Parallel()
		mem := filetree.NewMem(filetree.MemOptions{})
		if err := mem.PublishFile(ctx, "index", idx1Bytes, filetree.WriteOptions{}); err != nil {
			t.Fatalf("seed index: %v", err)
		}
		st, err := OpenTree(ctx, mem, object.SHA1, Options{
			WaitBound: 50 * time.Millisecond,
			onReadRetry: func(attempt int) {
				if attempt == 0 {
					if rErr := mem.Remove(ctx, "index"); rErr != nil {
						t.Errorf("Remove index: %v", rErr)
					}
				}
			},
		})
		if err != nil {
			t.Fatalf("OpenTree: %v", err)
		}
		defer func() { _ = st.Close() }()

		snap, err := st.ReadIndex(ctx)
		if err != nil {
			t.Fatalf("ReadIndex after mid-read removal: %v", err)
		}
		if snap.Present || snap.Index.EntryCount() != 0 {
			t.Fatalf("expected absent empty snapshot after removal, got Present=%v entries=%d", snap.Present, snap.Index.EntryCount())
		}
	})

	t.Run("os_concurrent_writer_and_readers_stay_consistent", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writerStore, err := Open(ctx, dir, object.SHA1, Options{WaitBound: 5 * time.Second})
		if err != nil {
			t.Fatalf("Open writerStore: %v", err)
		}
		defer func() { _ = writerStore.Close() }()

		readerStore, err := Open(ctx, dir, object.SHA1, Options{WaitBound: 5 * time.Second})
		if err != nil {
			t.Fatalf("Open readerStore: %v", err)
		}
		defer func() { _ = readerStore.Close() }()

		initLease, err := writerStore.LockIndex(ctx, 5*time.Second)
		if err != nil {
			t.Fatalf("LockIndex init: %v", err)
		}
		if _, err := initLease.Commit(ctx, idx1); err != nil {
			t.Fatalf("Commit init: %v", err)
		}

		const writes = 12
		done := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(done)
			for i := range writes {
				lease, lErr := writerStore.LockIndex(ctx, 5*time.Second)
				if lErr != nil {
					t.Errorf("writer LockIndex %d: %v", i, lErr)
					return
				}
				next := idx1
				if i%2 == 0 {
					next = idx2
				}
				if _, cErr := lease.Commit(ctx, next); cErr != nil {
					t.Errorf("writer Commit %d: %v", i, cErr)
					return
				}
			}
		}()

		for range 3 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					snap, rErr := readerStore.ReadIndex(ctx)
					if rErr != nil {
						t.Errorf("concurrent ReadIndex: %v", rErr)
						return
					}
					if !snap.Present || (!snap.Index.EqualLogical(idx1) && !snap.Index.EqualLogical(idx2)) {
						t.Errorf("concurrent ReadIndex observed inconsistent state: Present=%v entries=%d", snap.Present, snap.Index.EntryCount())
						return
					}
					select {
					case <-done:
						return
					default:
					}
				}
			}()
		}
		wg.Wait()
	})
}
