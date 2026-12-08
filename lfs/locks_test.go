package lfs_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/stipulator/stipulate"
)

type decoratedLockStore struct {
	base any
}

func (d decoratedLockStore) UnwrapLockStore() any { return d.base }

func TestLockPathAuthCursorsAndLockableRule(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-lock-seam",
		"REQ-lfs-lock-path",
		"REQ-lfs-lock-policy",
		"REQ-lfs-lock-identity",
		"REQ-lfs-lock-scope",
		"REQ-lfs-lock-snapshot",
		"REQ-lfs-lockable",
		"REQ-lfs-precedence",
	)

	ctx := context.Background()
	locks := newTier1TestLockStore()
	repoA := lfs.NewRepositoryID("repo-A")
	repoB := lfs.NewRepositoryID("repo-B")
	alice := lfs.NewPrincipalID("uid:100")
	bobWithAliceName := lfs.NewPrincipalID("uid:200")

	// 1. ValidateLockPath validates structural root-relative slash paths:
	// rejects empty/leading/trailing/double-slash/dot/dot-dot/NUL before cancellation,
	// without interpreting backslashes as host separators or embedding a `.git` blacklist (`REQ-lfs-lock-path`).
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	for _, badPath := range []string{"", "/abs.bin", "trailing/", "a//b", "a/../b", "./a", "a\x00b"} {
		_, err := locks.CreateLock(cancelledCtx, lfs.LockCreateRequest{
			Repo:    repoA,
			Path:    badPath,
			OwnerID: alice,
		})
		if !errors.Is(err, lfs.ErrOutsideRoot) {
			t.Fatalf("CreateLock(%q) on cancelled ctx = %v, want lfs.ErrOutsideRoot", badPath, err)
		}
	}
	if err := lfs.ValidateLockPath(`dir\literal-backslash.bin`); err != nil {
		t.Fatalf("ValidateLockPath must not treat literal backslash as host separator, got %v", err)
	}

	// 2. Lock authorization precedes existence-dependent answers (`REQ-lfs-lock-policy`).
	var nilAuth lfs.LockAuthorizerFunc
	if err := lfs.AuthorizeLockCall(ctx, nilAuth, lfs.LockAuthRequest{
		Repo:      repoA,
		Principal: alice,
		Operation: lfs.LockOpCreate,
		Path:      "art/model.psd",
	}); !errors.Is(err, lfs.ErrRequestDenied) {
		t.Fatalf("nil LockAuthorizerFunc expected ErrRequestDenied, got %v", err)
	}
	failAuth := lfs.LockAuthorizerFunc(func(context.Context, lfs.LockAuthRequest) (bool, error) {
		return false, errors.New("ldap down")
	})
	if err := lfs.AuthorizeLockCall(ctx, failAuth, lfs.LockAuthRequest{
		Repo:      repoA,
		Principal: alice,
		Operation: lfs.LockOpList,
	}); !errors.Is(err, lfs.ErrServingFunctionFailed) {
		t.Fatalf("failing LockAuthorizerFunc expected ErrServingFunctionFailed, got %v", err)
	}

	// 3. Cursor binding & PaginateLocks (`REQ-lfs-lock-snapshot`, `REQ-lfs-lock-identity`).
	t0 := time.Unix(1700000000, 0).UTC()
	lk1, err := locks.CreateLock(ctx, lfs.LockCreateRequest{
		Repo:      repoA,
		Path:      "art/model.psd",
		OwnerID:   alice,
		OwnerName: "Alice",
		LockedAt:  t0,
	})
	if err != nil {
		t.Fatal(err)
	}
	lk2, err := locks.CreateLock(ctx, lfs.LockCreateRequest{
		Repo:      repoA,
		Path:      "art/texture.png",
		OwnerID:   bobWithAliceName,
		OwnerName: "Alice",
		LockedAt:  t0,
	})
	if err != nil {
		t.Fatal(err)
	}

	vPage1, err := locks.VerifyLocks(ctx, lfs.LockVerifyRequest{
		Repo:        repoA,
		PrincipalID: alice,
		Limit:       1,
	})
	if err != nil || len(vPage1.Ours) != 1 || vPage1.Ours[0].ID != lk1.ID || vPage1.NextCursor == "" {
		t.Fatalf("VerifyLocks page 1 = (%+v, %v)", vPage1, err)
	}
	vPage2, err := locks.VerifyLocks(ctx, lfs.LockVerifyRequest{
		Repo:        repoA,
		PrincipalID: alice,
		Cursor:      vPage1.NextCursor,
		Limit:       5,
	})
	if err != nil || len(vPage2.Theirs) != 1 || vPage2.Theirs[0].ID != lk2.ID || vPage2.NextCursor != "" {
		t.Fatalf("VerifyLocks page 2 = (%+v, %v)", vPage2, err)
	}
	if _, _, err := lfs.DecodeLockCursor(vPage1.NextCursor, repoB, "", ""); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("cross-repo DecodeLockCursor = %v, want ErrInvalidOptions", err)
	}
	if _, ok := lfs.UnwrapLockAs[lfs.LockStore](decoratedLockStore{base: locks}); !ok {
		t.Fatalf("expected UnwrapLockAs[LockStore] to unwrap decorator")
	}

	// 4. Read-only lockable rule (`REQ-lfs-lockable`).
	snap, err := locks.SnapshotLocks(ctx, repoA)
	if err != nil {
		t.Fatal(err)
	}
	attrs := lfs.LockableAttributeLookupFunc(func(_ context.Context, path string) (bool, error) {
		return path == "art/model.psd" || path == "art/unlocked.psd", nil
	})
	roRule := lfs.NewLockableReadOnlyRule(alice, snap, attrs)
	if ro, err := roRule(ctx, "art/model.psd"); err != nil || ro {
		t.Fatalf("alice-owned lockable file should be writable (ro=false), got (%v, %v)", ro, err)
	}
	if ro, err := roRule(ctx, "art/unlocked.psd"); err != nil || !ro {
		t.Fatalf("unowned lockable file should be read-only (ro=true), got (%v, %v)", ro, err)
	}
	if ro, err := roRule(ctx, "README.md"); err != nil || ro {
		t.Fatalf("non-lockable file should be writable (ro=false), got (%v, %v)", ro, err)
	}
	if _, err := roRule(cancelledCtx, "art/unlocked.psd"); !errors.Is(err, context.Canceled) {
		t.Fatalf("roRule on cancelled ctx = %v, want context.Canceled", err)
	}
	if ro, err := lfs.NewLockableReadOnlyRule(alice, snap, nil)(ctx, "art/unlocked.psd"); err != nil || ro {
		t.Fatalf("nil attrs roRule = (%v, %v), want (false, nil)", ro, err)
	}
	if ro, err := lfs.NewLockableReadOnlyRule(alice, snap, lfs.LockableAttributeLookupFunc(nil))(ctx, "art/unlocked.psd"); err != nil || ro {
		t.Fatalf("typed-nil LockableAttributeLookupFunc roRule = (%v, %v), want (false, nil)", ro, err)
	}
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_, _ = roRule(nil, "art/unlocked.psd") //nolint:staticcheck
	}()
	if !panicked {
		t.Fatal("expected nil context in roRule to panic")
	}
}
