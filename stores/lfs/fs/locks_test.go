package lfsfs_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/stores/lfs/fs"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestFSLockStoreAtomicityPersistenceSnapshotGuardAndUnlock(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-lock-seam",
		"REQ-lfs-lock-path",
		"REQ-lfs-lock-create",
		"REQ-lfs-lock-unlock",
		"REQ-lfs-lock-identity",
		"REQ-lfs-lock-scope",
		"REQ-lfs-lock-snapshot",
		"REQ-lfs-lock-atomic",
		"REQ-lfs-lock-verdict-race",
	)

	ctx := context.Background()
	lockDir := filepath.Join(t.TempDir(), "lfs-locks")
	ls1, err := lfsfs.OpenLockStore(context.Background(), lockDir, lfsfs.DefaultLockOptions())
	if err != nil {
		t.Fatalf("OpenLockDir(1): %v", err)
	}
	defer func() { _ = ls1.Close() }()

	// Second independent store handle over the same directory with 0ms lock timeout to test cross-handle guard fencing!
	noWaitOpts := lfsfs.DefaultLockOptions()
	noWaitOpts.LockTimeout = 0
	ls2, err := lfsfs.OpenLockStore(context.Background(), lockDir, noWaitOpts)
	if err != nil {
		t.Fatalf("OpenLockDir(2): %v", err)
	}
	defer func() { _ = ls2.Close() }()

	repo := lfs.NewRepositoryID("repo-fs-1")
	alice := lfs.NewPrincipalID("uid:alice")
	bob := lfs.NewPrincipalID("uid:bob")
	t0 := time.Unix(1700000000, 0).UTC()

	// Invalid path refused with lfs.ErrOutsideRoot (`REQ-lfs-lock-path`).
	if _, err := ls1.CreateLock(ctx, lfs.LockCreateRequest{Repo: repo, Path: "../escape", OwnerID: alice}); !errors.Is(err, lfs.ErrOutsideRoot) {
		t.Fatalf("expected lfs.ErrOutsideRoot, got %v", err)
	}

	lk1, err := ls1.CreateLock(ctx, lfs.LockCreateRequest{
		Repo:      repo,
		Path:      "assets/scene.blend",
		OwnerID:   alice,
		OwnerName: "Alice",
		LockedAt:  t0,
	})
	if err != nil {
		t.Fatalf("CreateLock: %v", err)
	}

	// Second handle sees persisted lock immediately and rejects conflicting creation with ErrLockHeld!
	if _, err := ls2.CreateLock(ctx, lfs.LockCreateRequest{
		Repo:    repo,
		Path:    "assets/scene.blend",
		OwnerID: bob,
	}); !errors.Is(err, lfs.ErrLockHeld) {
		t.Fatalf("cross-handle conflicting CreateLock = %v, want ErrLockHeld", err)
	}

	// SnapshotLocksGuarded holds cross-handle `state.lock` so a concurrent writer with 0 wait fails with lockfile.ErrLockHeld (`REQ-lfs-lock-verdict-race`)!
	snap, releaseGuard, err := ls1.SnapshotLocksGuarded(ctx, repo)
	if err != nil || len(snap.Locks) != 1 {
		t.Fatalf("SnapshotLocksGuarded = (%+v, %v)", snap, err)
	}
	if _, err := ls2.CreateLock(ctx, lfs.LockCreateRequest{
		Repo:    repo,
		Path:    "assets/other.blend",
		OwnerID: bob,
	}); !errors.Is(err, lockfile.ErrLockHeld) {
		t.Fatalf("expected cross-handle CreateLock to block/fail under SnapshotLocksGuarded, got %v", err)
	}
	if err := releaseGuard.Release(); err != nil {
		t.Fatalf("releaseGuard: %v", err)
	}

	// Now ls2 can create `assets/other.blend` and VerifyLocks partitions Ours vs Theirs!
	lk2, err := ls2.CreateLock(ctx, lfs.LockCreateRequest{
		Repo:      repo,
		Path:      "assets/other.blend",
		OwnerID:   bob,
		OwnerName: "Bob",
		LockedAt:  t0,
	})
	if err != nil {
		t.Fatalf("CreateLock(ls2): %v", err)
	}
	vp, err := ls1.VerifyLocks(ctx, lfs.LockVerifyRequest{
		Repo:        repo,
		PrincipalID: alice,
	})
	if err != nil || len(vp.Ours) != 1 || vp.Ours[0].ID != lk1.ID || len(vp.Theirs) != 1 || vp.Theirs[0].ID != lk2.ID {
		t.Fatalf("VerifyLocks = (%+v, %v)", vp, err)
	}

	// Unlock never reassigns IDs (`REQ-lfs-lock-identity`)!
	if _, err := ls1.Unlock(ctx, lfs.LockUnlockRequest{Repo: repo, LockID: lk2.ID, PrincipalID: bob}); err != nil {
		t.Fatalf("Unlock(lk2): %v", err)
	}
	lk3, err := ls1.CreateLock(ctx, lfs.LockCreateRequest{
		Repo:    repo,
		Path:    "assets/other.blend",
		OwnerID: alice,
	})
	if err != nil || lk3.ID == lk2.ID {
		t.Fatalf("expected monotonically increasing non-reassigned LockID (!= %s), got (%+v, %v)", lk2.ID, lk3, err)
	}

	// Deterministic lowest-sequence eviction at >64 snapshots preserves recent cursors while evicting only the oldest!
	firstPage, err := ls1.ListLocks(ctx, lfs.LockListRequest{Repo: repo, Limit: 1})
	if err != nil || firstPage.NextCursor == "" {
		t.Fatalf("ListLocks(firstPage) = (%+v, %v)", firstPage, err)
	}
	recentPage := firstPage
	for i := range 65 {
		p := fmt.Sprintf("assets/evict-%03d.blend", i)
		created, cErr := ls1.CreateLock(ctx, lfs.LockCreateRequest{Repo: repo, Path: p, OwnerID: alice})
		if cErr != nil {
			t.Fatal(cErr)
		}
		lp, lErr := ls1.ListLocks(ctx, lfs.LockListRequest{Repo: repo, Limit: 1})
		if lErr != nil {
			t.Fatal(lErr)
		}
		if i == 60 {
			recentPage = lp
		}
		if _, uErr := ls1.Unlock(ctx, lfs.LockUnlockRequest{Repo: repo, LockID: created.ID, PrincipalID: alice}); uErr != nil {
			t.Fatal(uErr)
		}
	}
	if _, err := ls1.ListLocks(ctx, lfs.LockListRequest{Repo: repo, Limit: 1, Cursor: firstPage.NextCursor}); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("oldest snapshot cursor expected ErrInvalidOptions, got %v", err)
	}
	if recentFollow, err := ls1.ListLocks(ctx, lfs.LockListRequest{Repo: repo, Limit: 1, Cursor: recentPage.NextCursor}); err != nil || len(recentFollow.Locks) != 1 {
		t.Fatalf("recent snapshot cursor must remain valid, got (%+v, %v)", recentFollow, err)
	}

	// Symlinked `locks/` directory is refused by confined lock acquisition without writing outside root!
	symRoot := filepath.Join(t.TempDir(), "sym-locks")
	outsideLocks := filepath.Join(t.TempDir(), "outside-locks")
	if err := os.MkdirAll(symRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideLocks, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideLocks, filepath.Join(symRoot, "locks")); err != nil {
		t.Fatal(err)
	}
	symLS, err := lfsfs.OpenLockStore(context.Background(), symRoot, lfsfs.DefaultLockOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = symLS.Close() }()
	if _, err := symLS.CreateLock(ctx, lfs.LockCreateRequest{Repo: repo, Path: "a.bin", OwnerID: alice}); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("CreateLock through symlinked locks/ = %v, want filetree.ErrOutsideRoot", err)
	}

	// Concurrent Close() vs SnapshotLocks has zero data race under -race!
	raceLS, err := lfsfs.OpenLockStore(context.Background(), filepath.Join(t.TempDir(), "race-locks"), lfsfs.DefaultLockOptions())
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	done := make(chan struct{})
	go func() {
		close(started)
		defer close(done)
		for range 32 {
			_, _ = raceLS.SnapshotLocks(ctx, repo)
		}
	}()
	<-started
	_ = raceLS.Close()
	<-done
}
