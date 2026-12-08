//go:build unix

package lockfile

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/greatliontech/git-go/lib/fsio"
)

func runUnixUmaskSharedPermAndFenceCleanup(t *testing.T) {
	t.Helper()
	ctx := context.Background()

	t.Run("umask-077-and-002-with-shared-perm", func(t *testing.T) {
		origUmask := syscall.Umask(0o077)
		defer syscall.Umask(origUmask)

		dir077 := t.TempDir()

		target1 := filepath.Join(dir077, "sub", "config")
		lk1, err := Acquire(ctx, target1, AcquireOptions{
			Perm:          fsio.SharedPerm{Kind: fsio.SharedPermUmask},
			CreateParents: true,
		})
		if err != nil {
			t.Fatalf("Acquire under umask 0077: %v", err)
		}
		if _, err := lk1.Write([]byte("core")); err != nil {
			t.Fatal(err)
		}
		if err := lk1.Commit(ctx); err != nil {
			t.Fatalf("Commit under umask 0077: %v", err)
		}
		stSub, err := os.Stat(filepath.Dir(target1))
		if err != nil || stSub.Mode().Perm() != 0o700 {
			t.Fatalf("EnsureDir mode under umask 0077 = %04o (%v), want 0700", stSub.Mode().Perm(), err)
		}
		stTarget1, err := os.Stat(target1)
		if err != nil || stTarget1.Mode().Perm() != 0o600 {
			t.Fatalf("Commit mode under umask 0077 = %04o (%v), want 0600", stTarget1.Mode().Perm(), err)
		}

		roPath := filepath.Join(dir077, "obj_ro")
		tmpRO, err := CreateTemp(ctx, dir077, "tmp_obj", TempOptions{
			Perm:          fsio.SharedPerm{Kind: fsio.SharedPermUmask},
			ReadOnlyFinal: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = tmpRO.Write([]byte("blob"))
		if existed, err := tmpRO.PublishIfAbsent(ctx, roPath); err != nil || existed {
			t.Fatalf("PublishIfAbsent under umask 0077 = (existed=%v, err=%v)", existed, err)
		}
		stRO, err := os.Stat(roPath)
		if err != nil || stRO.Mode().Perm() != 0o400 {
			t.Fatalf("ReadOnlyFinal mode under umask 0077 = %04o (%v), want 0400", stRO.Mode().Perm(), err)
		}

		grpDir := filepath.Join(dir077, "grp_repo")
		if err := fsio.EnsureDir(grpDir, fsio.SharedPerm{Kind: fsio.SharedPermGroup}); err != nil {
			t.Fatalf("EnsureDir SharedPermGroup: %v", err)
		}
		stGrpDir, err := os.Stat(grpDir)
		if err != nil || stGrpDir.Mode().Perm() != 0o770 || stGrpDir.Mode()&os.ModeSetgid == 0 {
			t.Fatalf("EnsureDir SharedPermGroup under 0077 = %v (perm=%04o), want setgid+0770", stGrpDir.Mode(), stGrpDir.Mode().Perm())
		}

		grpTarget := filepath.Join(grpDir, "packed-refs")
		lkGrp, err := Acquire(ctx, grpTarget, AcquireOptions{Perm: fsio.SharedPerm{Kind: fsio.SharedPermGroup}})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = lkGrp.Write([]byte("# pack-refs\n"))
		if err := lkGrp.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		stGrpTarget, err := os.Stat(grpTarget)
		if err != nil || stGrpTarget.Mode().Perm() != 0o660 {
			t.Fatalf("Commit SharedPermGroup under 0077 = %04o (%v), want 0660", stGrpTarget.Mode().Perm(), err)
		}

		pidPath := filepath.Join(grpDir, "gc.pid")
		pl, err := AcquirePIDLock(ctx, pidPath, PIDLockOptions{
			Perm:     fsio.SharedPerm{Kind: fsio.SharedPermGroup},
			PID:      4242,
			Hostname: "host-a",
		})
		if err != nil {
			t.Fatalf("AcquirePIDLock SharedPermGroup: %v", err)
		}
		stPID, err := os.Stat(pidPath)
		if err != nil || stPID.Mode().Perm() != 0o660 {
			t.Fatalf("PID lock mode after AcquirePIDLock = %04o (%v), want 0660", stPID.Mode().Perm(), err)
		}
		if err := pl.Release(); err != nil {
			t.Fatal(err)
		}

		syscall.Umask(0o002)
		dir002 := t.TempDir()
		target002 := filepath.Join(dir002, "HEAD")
		lk002, err := Acquire(ctx, target002, AcquireOptions{Perm: fsio.SharedPerm{Kind: fsio.SharedPermUmask}})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = lk002.Write([]byte("ref: refs/heads/main\n"))
		if err := lk002.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		st002, err := os.Stat(target002)
		if err != nil || st002.Mode().Perm() != 0o664 {
			t.Fatalf("Commit mode under umask 0002 = %04o (%v), want 0664", st002.Mode().Perm(), err)
		}
	})

	t.Run("non-broken-fence-stat-failure-attempts-cleanup", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses 0400 directory search restrictions")
		}

		subDir := filepath.Join(t.TempDir(), "locked_dir")
		if err := os.MkdirAll(subDir, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(subDir, 0o700) })

		target := filepath.Join(subDir, "ref")
		lk, err := Acquire(ctx, target, AcquireOptions{})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = lk.Write([]byte("val"))

		if err := os.Chmod(subDir, 0o400); err != nil {
			t.Fatal(err)
		}

		cErr := lk.Commit(ctx)
		var sf *StorageFailureError
		if !errors.Is(cErr, ErrStorageFailure) || errors.Is(cErr, ErrBrokenFence) || errors.Is(cErr, fsio.ErrBrokenFence) || !errors.As(cErr, &sf) {
			t.Fatalf("Commit on EACCES fence check = %v, want non-ErrBrokenFence *StorageFailureError", cErr)
		}
		if sf.CleanupErr == nil {
			t.Fatalf("expected cleanup attempt with CleanupErr on non-ErrBrokenFence error, got %+v", sf)
		}
	})
}
