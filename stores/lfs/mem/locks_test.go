package lfsmem_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/stores/lfs/mem"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestMemLockStoreAtomicitySnapshotsEvictionAndUnlock(t *testing.T) {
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
		"REQ-lfs-precedence",
	)

	ctx := context.Background()
	ls := lfsmem.NewLockStore()
	repo := lfs.NewRepositoryID("repo-mem-1")
	otherRepo := lfs.NewRepositoryID("repo-mem-2")
	alice := lfs.NewPrincipalID("uid:alice")
	bob := lfs.NewPrincipalID("uid:bob")
	t0 := time.Unix(1700000000, 0).UTC()

	// Invalid path refused via lfs.ValidateLockPath (`REQ-lfs-lock-path`).
	if _, err := ls.CreateLock(ctx, lfs.LockCreateRequest{
		Repo:    repo,
		Path:    "../escape.bin",
		OwnerID: alice,
	}); !errors.Is(err, lfs.ErrOutsideRoot) {
		t.Fatalf("expected lfs.ErrOutsideRoot, got %v", err)
	}

	lk1, err := ls.CreateLock(ctx, lfs.LockCreateRequest{
		Repo:      repo,
		Path:      "assets/a.bin",
		OwnerID:   alice,
		OwnerName: "Alice",
		LockedAt:  t0,
	})
	if err != nil {
		t.Fatalf("CreateLock(a.bin): %v", err)
	}
	// Same-owner retry still fails with ErrLockHeld carrying Existing (`REQ-lfs-lock-create`, `REQ-lfs-precedence`).
	var heldErr *lfs.LockHeldError
	if _, err := ls.CreateLock(ctx, lfs.LockCreateRequest{
		Repo:    repo,
		Path:    "assets/a.bin",
		OwnerID: alice,
	}); !errors.As(err, &heldErr) || !heldErr.HasExisting || heldErr.Existing.ID != lk1.ID {
		t.Fatalf("same-owner retry expected LockHeldError with Existing %s, got %v", lk1.ID, err)
	}

	// Repository scope isolation (`REQ-lfs-lock-scope`).
	if _, err := ls.CreateLock(ctx, lfs.LockCreateRequest{
		Repo:    otherRepo,
		Path:    "assets/a.bin",
		OwnerID: bob,
	}); err != nil {
		t.Fatalf("CreateLock on independent repo failed: %v", err)
	}

	// Create 2nd lock in `repo`, start paginated ListLocks (`Limit: 1`), then mutate store -> page 2 sees immutable snapshot!
	lk2, err := ls.CreateLock(ctx, lfs.LockCreateRequest{
		Repo:     repo,
		Path:     "assets/b.bin",
		OwnerID:  bob,
		LockedAt: t0,
	})
	if err != nil {
		t.Fatal(err)
	}
	page1, err := ls.ListLocks(ctx, lfs.LockListRequest{Repo: repo, Limit: 1})
	if err != nil || len(page1.Locks) != 1 || page1.NextCursor == "" {
		t.Fatalf("ListLocks(page1) = (%+v, %v)", page1, err)
	}

	// Generate 65 newer snapshots so ONLY the oldest snapshot is evicted while recent cursors remain valid!
	recentPage := page1
	for i := range 65 {
		p := fmt.Sprintf("assets/churn-%03d.bin", i)
		created, cErr := ls.CreateLock(ctx, lfs.LockCreateRequest{Repo: repo, Path: p, OwnerID: alice})
		if cErr != nil {
			t.Fatal(cErr)
		}
		lp, lErr := ls.ListLocks(ctx, lfs.LockListRequest{Repo: repo, Limit: 1})
		if lErr != nil {
			t.Fatal(lErr)
		}
		if i == 60 {
			recentPage = lp
		}
		if _, uErr := ls.Unlock(ctx, lfs.LockUnlockRequest{Repo: repo, LockID: created.ID, PrincipalID: alice}); uErr != nil {
			t.Fatal(uErr)
		}
	}
	// Oldest cursor (`page1.NextCursor`) was deterministically evicted after >64 snapshots:
	if _, err := ls.ListLocks(ctx, lfs.LockListRequest{Repo: repo, Limit: 1, Cursor: page1.NextCursor}); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("evicted oldest cursor expected ErrInvalidOptions, got %v", err)
	}
	// Recent cursor (`recentPage.NextCursor`, 5 snapshots ago) MUST still be retained!
	if recentFollow, err := ls.ListLocks(ctx, lfs.LockListRequest{Repo: repo, Limit: 1, Cursor: recentPage.NextCursor}); err != nil || len(recentFollow.Locks) != 1 {
		t.Fatalf("recent snapshot cursor should still be cached, got (%+v, %v)", recentFollow, err)
	}

	// Non-owner non-force unlock fails with ErrLockHeld; force unlock succeeds (`REQ-lfs-lock-unlock`, `REQ-lfs-lock-identity`).
	if _, err := ls.Unlock(ctx, lfs.LockUnlockRequest{Repo: repo, LockID: lk2.ID, PrincipalID: alice}); !errors.Is(err, lfs.ErrLockHeld) {
		t.Fatalf("non-owner unlock expected ErrLockHeld, got %v", err)
	}
	if _, err := ls.Unlock(ctx, lfs.LockUnlockRequest{Repo: repo, LockID: lk2.ID, PrincipalID: alice, Force: true}); err != nil {
		t.Fatalf("force unlock failed: %v", err)
	}

	// SnapshotLocksGuarded release is idempotent; nil receiver returns ErrInvalidOptions.
	snap, rel, err := ls.SnapshotLocksGuarded(ctx, repo)
	if err != nil || len(snap.Locks) != 1 {
		t.Fatalf("SnapshotLocksGuarded = (%+v, %v)", snap, err)
	}
	_ = rel.Release()
	_ = rel.Release()

	var nilLS *lfsmem.LockStore
	if _, err := nilLS.SnapshotLocks(ctx, repo); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("nil LockStore expected ErrInvalidOptions, got %v", err)
	}
}

func TestMemLockStoreRapidDifferentialModel(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-lock-create",
		"REQ-lfs-lock-unlock",
		"REQ-lfs-lock-identity",
		"REQ-lfs-lock-snapshot",
	)

	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		ls := lfsmem.NewLockStore()
		repo := lfs.NewRepositoryID("r0")
		owners := []lfs.PrincipalID{lfs.NewPrincipalID("u0"), lfs.NewPrincipalID("u1")}
		paths := []string{"a.bin", "dir/b.bin", "dir/c.bin"}

		activeByPath := make(map[string]lfs.Lock)
		activeByID := make(map[lfs.LockID]lfs.Lock)
		seenIDs := make(map[lfs.LockID]bool)

		steps := rapid.IntRange(1, 20).Draw(rt, "steps")
		for range steps {
			if rapid.Bool().Draw(rt, "create") {
				p := paths[rapid.IntRange(0, len(paths)-1).Draw(rt, "path")]
				owner := owners[rapid.IntRange(0, len(owners)-1).Draw(rt, "owner")]
				// Share an identical display OwnerName across distinct PrincipalIDs so
				// VerifyLocks must classify Ours/Theirs strictly by OwnerID (`REQ-lfs-lock-identity`).
				lk, err := ls.CreateLock(ctx, lfs.LockCreateRequest{
					Repo:      repo,
					Path:      p,
					OwnerID:   owner,
					OwnerName: "Shared Display Name",
				})
				if _, held := activeByPath[p]; held {
					if !errors.Is(err, lfs.ErrLockHeld) {
						rt.Fatalf("expected ErrLockHeld on %q, got %v", p, err)
					}
				} else {
					if err != nil {
						rt.Fatalf("CreateLock(%q): %v", p, err)
					}
					if seenIDs[lk.ID] {
						rt.Fatalf("reassigned LockID %q", lk.ID)
					}
					seenIDs[lk.ID] = true
					activeByPath[p] = lk
					activeByID[lk.ID] = lk
				}
			} else {
				candIDs := []lfs.LockID{lfs.NewLockID("nonexistent-lock")}
				for id := range seenIDs {
					candIDs = append(candIDs, id)
				}
				slices.Sort(candIDs)
				targetID := candIDs[rapid.IntRange(0, len(candIDs)-1).Draw(rt, "unlockIdx")]
				caller := owners[rapid.IntRange(0, len(owners)-1).Draw(rt, "caller")]
				force := rapid.Bool().Draw(rt, "force")
				_, err := ls.Unlock(ctx, lfs.LockUnlockRequest{
					Repo:        repo,
					LockID:      targetID,
					PrincipalID: caller,
					Force:       force,
				})
				target, isActive := activeByID[targetID]
				switch {
				case !isActive:
					if !errors.Is(err, lfs.ErrLockNotFound) {
						rt.Fatalf("expected ErrLockNotFound unlocking %q, got %v", targetID, err)
					}
				case !force && caller != target.OwnerID:
					if !errors.Is(err, lfs.ErrLockHeld) {
						rt.Fatalf("expected ErrLockHeld unlocking %q, got %v", targetID, err)
					}
				default:
					if err != nil {
						rt.Fatalf("Unlock(%q): %v", targetID, err)
					}
					delete(activeByPath, target.Path)
					delete(activeByID, targetID)
				}
			}

			vp, err := ls.VerifyLocks(ctx, lfs.LockVerifyRequest{Repo: repo, PrincipalID: owners[0]})
			if err != nil {
				rt.Fatalf("VerifyLocks: %v", err)
			}
			wantOurs := make([]lfs.Lock, 0)
			wantTheirs := make([]lfs.Lock, 0)
			for _, lk := range activeByPath {
				if lk.OwnerID == owners[0] {
					wantOurs = append(wantOurs, lk)
				} else {
					wantTheirs = append(wantTheirs, lk)
				}
			}
			cmpLock := func(a, b lfs.Lock) int {
				if c := cmp.Compare(a.Path, b.Path); c != 0 {
					return c
				}
				return cmp.Compare(string(a.ID), string(b.ID))
			}
			slices.SortFunc(wantOurs, cmpLock)
			slices.SortFunc(wantTheirs, cmpLock)
			if !slices.Equal(vp.Ours, wantOurs) {
				rt.Fatalf("VerifyLocks Ours = %+v, want %+v", vp.Ours, wantOurs)
			}
			if !slices.Equal(vp.Theirs, wantTheirs) {
				rt.Fatalf("VerifyLocks Theirs = %+v, want %+v", vp.Theirs, wantTheirs)
			}
		}
	})
}
