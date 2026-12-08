package lockfile

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestAdmissionAndOptionPrecedenceTable(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	validPath := filepath.Join(dir, "target")
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	// Invalid paths and invalid options must fail as ErrStorageFailure ahead of ctx cancellation.
	storageFirst := []struct {
		name string
		run  func() error
	}{
		{"acquire-empty-path", func() error { _, err := Acquire(cancelledCtx, "", AcquireOptions{}); return err }},
		{"acquire-nul-path", func() error { _, err := Acquire(cancelledCtx, "bad\x00path", AcquireOptions{}); return err }},
		{"acquire-neg-wait", func() error {
			_, err := Acquire(cancelledCtx, validPath, AcquireOptions{WaitBound: -time.Millisecond})
			return err
		}},
		{"pidscoped-zero-pid", func() error {
			_, err := AcquirePIDScoped(cancelledCtx, validPath, validPath, 0, AcquireOptions{})
			return err
		}},
		{"pidscoped-neg-pid", func() error {
			_, err := AcquirePIDScoped(cancelledCtx, validPath, validPath, -5, AcquireOptions{})
			return err
		}},
		{"createtemp-empty-dir", func() error {
			_, err := CreateTemp(cancelledCtx, "", "tmp", TempOptions{})
			return err
		}},
		{"mtime-empty-path", func() error {
			return UpdateFileModTimePrivate(cancelledCtx, "", time.Now(), fsio.SharedPerm{})
		}},
		{"pidlock-zero-pid", func() error {
			_, err := AcquirePIDLock(cancelledCtx, validPath, PIDLockOptions{PID: 0, Hostname: "h"})
			return err
		}},
		{"pidlock-bad-hostname", func() error {
			_, err := AcquirePIDLock(cancelledCtx, validPath, PIDLockOptions{PID: 1, Hostname: "bad\nhost"})
			return err
		}},
		{"pidlock-neg-wait", func() error {
			_, err := AcquirePIDLock(cancelledCtx, validPath, PIDLockOptions{PID: 1, WaitBound: -1})
			return err
		}},
		{"pidlock-neg-stale", func() error {
			_, err := AcquirePIDLock(cancelledCtx, validPath, PIDLockOptions{PID: 1, StaleAfter: -1})
			return err
		}},
		{"pidlock-break-no-host", func() error {
			_, err := AcquirePIDLock(cancelledCtx, validPath, PIDLockOptions{
				PID:                1,
				BreakStaleLocalPID: true,
				IsProcessAlive:     func(int) bool { return false },
			})
			return err
		}},
		{"pidlock-break-no-probe", func() error {
			_, err := AcquirePIDLock(cancelledCtx, validPath, PIDLockOptions{
				PID:                1,
				Hostname:           "h",
				BreakStaleLocalPID: true,
			})
			return err
		}},
		{"pidlock-staleafter-no-clock", func() error {
			_, err := AcquirePIDLock(cancelledCtx, validPath, PIDLockOptions{
				PID:        1,
				StaleAfter: time.Minute,
			})
			return err
		}},
		{"waitpid-break-no-probe", func() error {
			return WaitPIDLockAbsent(cancelledCtx, validPath, PIDLockOptions{
				Hostname:           "h",
				BreakStaleLocalPID: true,
			})
		}},
		{"waitpid-staleafter-no-clock", func() error {
			return WaitPIDLockAbsent(cancelledCtx, validPath, PIDLockOptions{
				StaleAfter: time.Minute,
			})
		}},
	}

	for _, tc := range storageFirst {
		err := tc.run()
		if !errors.Is(err, ErrStorageFailure) || errors.Is(err, context.Canceled) {
			t.Errorf("%s: got %v, want ErrStorageFailure (not context.Canceled)", tc.name, err)
		}
	}

	// Valid path + valid options with cancelled/expired context fail with stdlib context error before mutating storage.
	deadlineCtx, cancelDL := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelDL()

	if _, err := Acquire(cancelledCtx, validPath, AcquireOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Acquire(cancelled) = %v, want context.Canceled", err)
	}
	if _, err := Acquire(deadlineCtx, validPath, AcquireOptions{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Acquire(deadlineExceeded) = %v, want context.DeadlineExceeded", err)
	}
	if _, err := CreateTemp(cancelledCtx, dir, "tmp", TempOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("CreateTemp(cancelled) = %v, want context.Canceled", err)
	}
	if _, err := AcquirePIDLock(deadlineCtx, validPath, PIDLockOptions{PID: 10, Hostname: "h"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("AcquirePIDLock(deadlineExceeded) = %v, want context.DeadlineExceeded", err)
	}
	if err := WaitPIDLockAbsent(cancelledCtx, validPath, PIDLockOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitPIDLockAbsent(cancelled) = %v, want context.Canceled", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("cancelled operations created directory entries: %v (%v)", entries, err)
	}
}

func TestFileLockAcquireWaitCommitAndLeftoverPreservation(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	target := filepath.Join(dir, "config")
	if err := os.WriteFile(target, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	lock1, err := Acquire(ctx, target, AcquireOptions{
		Perm: fsio.SharedPerm{Kind: fsio.SharedPermEverybody},
	})
	if err != nil {
		t.Fatalf("Acquire lock1: %v", err)
	}
	defer func() { _ = lock1.Close() }()

	if !lock1.Owned() || !lock1.StillPresent() {
		t.Fatal("expected lock1 to be owned and present on disk")
	}

	_, err = Acquire(ctx, target, AcquireOptions{WaitBound: 0})
	var heldErr *LockHeldError
	if !errors.Is(err, ErrLockHeld) || !errors.As(err, &heldErr) || heldErr.Path != LockPath(target) {
		t.Fatalf("contended Acquire(WaitBound=0) = %v, want *LockHeldError", err)
	}
	if !lock1.StillPresent() {
		t.Fatal("contended Acquire must never delete existing lockfile")
	}

	pidTarget := filepath.Join(dir, "multi-pack-index")
	pidLock1, err := AcquirePIDScoped(ctx, pidTarget, pidTarget, 4242, AcquireOptions{})
	if err != nil {
		t.Fatalf("AcquirePIDScoped: %v", err)
	}
	var pidReleaseWG sync.WaitGroup
	pidReleaseWG.Add(1)
	defer pidReleaseWG.Wait()
	go func() {
		defer pidReleaseWG.Done()
		timer := time.NewTimer(15 * time.Millisecond)
		<-timer.C
		_ = pidLock1.Rollback()
	}()
	pidLock2, err := AcquirePIDScoped(ctx, pidTarget, pidTarget, 4242, AcquireOptions{
		WaitBound: 500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("AcquirePIDScoped with wait: %v", err)
	}
	_ = pidLock2.Rollback()

	wantTime := time.Date(2025, 4, 5, 6, 7, 8, 0, time.UTC)
	if _, err := lock1.Write([]byte("new-payload\n")); err != nil {
		t.Fatalf("lock1.Write: %v", err)
	}
	lock1.SetInitialModTime(wantTime)
	if err := lock1.Commit(ctx); err != nil {
		t.Fatalf("lock1.Commit: %v", err)
	}
	if lock1.Owned() || lock1.StillPresent() {
		t.Fatal("lock1 should no longer be owned or present after Commit")
	}
	if _, err := os.Lstat(LockPath(target)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected .lock consumed on Commit, got %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "new-payload\n" {
		t.Fatalf("target bytes = %q (%v), want new-payload", got, err)
	}
	info, err := os.Stat(target)
	if err != nil || !info.ModTime().Truncate(time.Second).Equal(wantTime) {
		t.Fatalf("target mtime = %v (%v), want %v", info.ModTime(), err, wantTime)
	}

	symTarget := filepath.Join(dir, "symtarget")
	if err := os.Symlink("nowhere", LockPath(symTarget)); err != nil {
		t.Fatal(err)
	}
	if _, err := Acquire(ctx, symTarget, AcquireOptions{WaitBound: 0}); !errors.Is(err, ErrLockHeld) {
		t.Fatalf("Acquire against symlink lock = %v, want ErrLockHeld", err)
	}
	if linkDest, err := os.Readlink(LockPath(symTarget)); err != nil || linkDest != "nowhere" {
		t.Fatalf("symlink lock altered: dest=%q err=%v", linkDest, err)
	}
}

func TestOwnedCleanupPreservesCompetingReplacement(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	target := filepath.Join(dir, "packed-refs")

	lock, err := Acquire(ctx, target, AcquireOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lock.Write([]byte("mine\n")); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(lock.Path()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock.Path(), []byte("competitor\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if lock.StillPresent() {
		t.Fatal("StillPresent must report false after out-of-band inode replacement")
	}
	if err := lock.Rollback(); err != nil {
		t.Fatalf("Rollback after replacement = %v, want nil", err)
	}
	compBytes, err := os.ReadFile(lock.Path())
	if err != nil || string(compBytes) != "competitor\n" {
		t.Fatalf("competing replacement file was not preserved: %q (%v)", compBytes, err)
	}
}

func TestCancelBeforeCommitCleansUpLock(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "HEAD")
	if err := os.WriteFile(target, []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	lock1, err := Acquire(ctx1, target, AcquireOptions{BaseMode: 0o644})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = lock1.Write([]byte("ref: refs/heads/next\n"))
	cancel1()
	err = lock1.Commit(ctx1)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Commit cancelled before rename = %v, want context.Canceled", err)
	}
	if _, stErr := os.Lstat(LockPath(target)); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("lockfile left behind on pre-rename cancel: %v", stErr)
	}
	got, _ := os.ReadFile(target)
	if string(got) != "ref: refs/heads/main\n" {
		t.Fatalf("target altered on pre-rename cancel: %q", got)
	}
}

func TestCommitAndPublishFenceAndNoSymlinkFollowModTime(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	target := filepath.Join(dir, "config")
	if err := os.WriteFile(target, []byte("original\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	lock1, err := Acquire(ctx, target, AcquireOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lock1.Write([]byte("stale-holder\n")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(lock1.Path()); err != nil {
		t.Fatal(err)
	}
	lock2, err := Acquire(ctx, target, AcquireOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock2.Close() }()
	if _, err := lock2.Write([]byte("partial-competitor")); err != nil {
		t.Fatal(err)
	}

	commitErr := lock1.Commit(ctx)
	if !errors.Is(commitErr, ErrStorageFailure) || !errors.Is(commitErr, ErrBrokenFence) || errors.Is(commitErr, fsio.ErrBrokenFence) {
		t.Fatalf("lock1.Commit on broken fence = %v, want StorageFailureError wrapping lockfile.ErrBrokenFence (without fsio.ErrBrokenFence)", commitErr)
	}
	if !lock2.StillPresent() {
		t.Fatal("lock1.Commit must not rename or delete competitor's lock2")
	}
	gotTarget, err := os.ReadFile(target)
	if err != nil || string(gotTarget) != "original\n" {
		t.Fatalf("target modified on broken fence: %q (%v)", gotTarget, err)
	}
	_ = lock2.Rollback()

	victimDir := t.TempDir()
	victim := filepath.Join(victimDir, "victim.txt")
	origVictimTime := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.WriteFile(victim, []byte("untouched"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(victim, origVictimTime, origVictimTime); err != nil {
		t.Fatal(err)
	}

	lockSym, err := Acquire(ctx, target, AcquireOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = lockSym.Write([]byte("payload"))
	lockSym.SetInitialModTime(time.Date(2026, 9, 9, 9, 9, 9, 0, time.UTC))
	if err := os.Remove(lockSym.Path()); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, lockSym.Path()); err != nil {
		t.Fatal(err)
	}
	symCommitErr := lockSym.Commit(ctx)
	if !errors.Is(symCommitErr, ErrStorageFailure) || errors.Is(symCommitErr, fsio.ErrBrokenFence) {
		t.Fatalf("Commit after symlink swap = %v, want ErrStorageFailure without fsio.ErrBrokenFence", symCommitErr)
	}
	vInfo, err := os.Stat(victim)
	if err != nil || !vInfo.ModTime().Truncate(time.Second).Equal(origVictimTime) {
		t.Fatalf("external symlink victim mtime changed to %v (err=%v), want %v", vInfo.ModTime(), err, origVictimTime)
	}
	_ = os.Remove(lockSym.Path())

	tmp, err := CreateTemp(ctx, dir, "staged", TempOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = tmp.Write([]byte("staged"))
	if err := os.Remove(tmp.Path()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tmp.Path(), []byte("intruder"), 0o644); err != nil {
		t.Fatal(err)
	}
	pubErr := tmp.Publish(ctx, target)
	if !errors.Is(pubErr, ErrStorageFailure) || !errors.Is(pubErr, ErrBrokenFence) || errors.Is(pubErr, fsio.ErrBrokenFence) {
		t.Fatalf("TempFile.Publish on broken fence = %v, want ErrBrokenFence without fsio.ErrBrokenFence", pubErr)
	}
	intruderBytes, err := os.ReadFile(tmp.Path())
	if err != nil || string(intruderBytes) != "intruder" {
		t.Fatalf("TempFile.Publish altered intruder file: %q (%v)", intruderBytes, err)
	}
}

func TestUnixUmaskSharedPermAndFenceCleanup(t *testing.T) {
	runUnixUmaskSharedPermAndFenceCleanup(t)
}

func TestAcquireNoSyncDirAndWaitBackoff(t *testing.T) {
	stipulate.Covers(t, "REQ-filesystem-publish-durable", "REQ-filesystem-lock-wait")
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	target := filepath.Join(dir, "loose-idx")

	fl, err := Acquire(ctx, target, AcquireOptions{BaseMode: 0o644, NoSyncDir: true})
	if err != nil {
		t.Fatalf("Acquire(NoSyncDir): %v", err)
	}
	if _, err := fl.Write([]byte("payload")); err != nil {
		t.Fatal(err)
	}
	if err := fl.Commit(ctx); err != nil {
		t.Fatalf("Commit(NoSyncDir): %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "payload" {
		t.Fatalf("target after Commit(NoSyncDir) = %q (%v)", got, err)
	}

	if os.Geteuid() > 0 {
		wxDir := filepath.Join(dir, "wx-only")
		if err := os.Mkdir(wxDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(wxDir, 0o300); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(wxDir, 0o700) }()

		flSkip, err := Acquire(ctx, filepath.Join(dir, "stage-skip"), AcquireOptions{BaseMode: 0o644, NoSyncDir: true})
		if err != nil {
			t.Fatalf("Acquire(NoSyncDir=true): %v", err)
		}
		if _, err := flSkip.Write([]byte("ok")); err != nil {
			t.Fatal(err)
		}
		if err := flSkip.CommitTo(ctx, filepath.Join(wxDir, "deferred")); err != nil {
			t.Fatalf("CommitTo(0300 dir, NoSyncDir=true) failed (SyncDir was not skipped): %v", err)
		}

		flSync, err := Acquire(ctx, filepath.Join(dir, "stage-sync"), AcquireOptions{BaseMode: 0o644, NoSyncDir: false})
		if err != nil {
			t.Fatalf("Acquire(NoSyncDir=false): %v", err)
		}
		if _, err := flSync.Write([]byte("ok")); err != nil {
			t.Fatal(err)
		}
		if err := flSync.CommitTo(ctx, filepath.Join(wxDir, "synced")); !errors.Is(err, ErrOutcomeUnknown) {
			t.Fatalf("CommitTo(0300 dir, NoSyncDir=false) = %v, want ErrOutcomeUnknown from SyncDir", err)
		}
	}

	// WaitBackoff expired deadline returns (false, nil).
	backoff := time.Millisecond
	ok, wErr := WaitBackoff(ctx, time.Now().Add(-time.Millisecond), &backoff)
	if wErr != nil || ok {
		t.Fatalf("WaitBackoff(expired) = (%v, %v), want (false, nil)", ok, wErr)
	}

	// WaitBackoff active deadline advances backoff up to 10ms.
	ok, wErr = WaitBackoff(ctx, time.Now().Add(50*time.Millisecond), &backoff)
	if wErr != nil || !ok || backoff != 2*time.Millisecond {
		t.Fatalf("WaitBackoff(step 1) = (%v, %v, backoff=%v), want (true, nil, 2ms)", ok, wErr, backoff)
	}

	// WaitBackoff cancelled context returns ctx.Err().
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	ok, wErr = WaitBackoff(cCtx, time.Now().Add(time.Second), nil)
	if !errors.Is(wErr, context.Canceled) || ok {
		t.Fatalf("WaitBackoff(cancelled) = (%v, %v), want (false, Canceled)", ok, wErr)
	}
}

func TestCompanionLockPathAndLifecycle(t *testing.T) {
	stipulate.Covers(t, "REQ-filesystem-lock-create", "REQ-filesystem-cleanup-owned", "REQ-filesystem-lock-done")
	t.Parallel()

	cases := []struct {
		in     string
		want   string
		wantOK bool
	}{
		{"", "", false},
		{".lock", "", false},
		{"/.lock", "", false},
		{"/dir/.lock", "", false},
		{"dir/.lock", "", false},
		{"C:.lock", "", false},
		{`C:\dir\.lock`, "", false},
		{"config", "", false},
		{"config.lock.bak", "", false},
		{"config.lock", "config~pid.lock", true},
		{"/repo/.git/index.lock", "/repo/.git/index~pid.lock", true},
		{"/repo/.git/refs/heads/main.lock", "/repo/.git/refs/heads/main~pid.lock", true},
	}
	for _, tc := range cases {
		got, ok := CompanionLockPath(tc.in)
		if got != tc.want || ok != tc.wantOK {
			t.Fatalf("CompanionLockPath(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.wantOK)
		}
	}

	ctx := context.Background()
	dir := t.TempDir()
	target := filepath.Join(dir, "config")
	pidPath, ok := CompanionLockPath(LockPath(target))
	if !ok {
		t.Fatal("expected CompanionLockPath to succeed for target.lock")
	}

	// 1. CompanionPID > 0 creates <stem>~pid.lock with "pid <pid>\n" and removes it on Rollback.
	fl1, err := Acquire(ctx, target, AcquireOptions{CompanionPID: 4242})
	if err != nil {
		t.Fatalf("Acquire(CompanionPID=4242): %v", err)
	}
	rawPID, err := os.ReadFile(pidPath)
	if err != nil || string(rawPID) != "pid 4242\n" {
		t.Fatalf("companion ~pid.lock = %q (%v), want %q", rawPID, err, "pid 4242\n")
	}
	if err := fl1.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if _, stErr := os.Lstat(pidPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("companion ~pid.lock survived Rollback: %v", stErr)
	}

	// 2. Commit unlinks owned <stem>~pid.lock BEFORE os.Rename(lockPath, targetPath).
	// Verify normal Commit first, then prove pre-rename ordering by committing onto a
	// directory target so os.Rename fails while companionPath is already removed.
	fl2, err := Acquire(ctx, target, AcquireOptions{CompanionPID: 7777})
	if err != nil {
		t.Fatalf("Acquire(CompanionPID=7777): %v", err)
	}
	if _, err := fl2.Write([]byte("committed\n")); err != nil {
		t.Fatal(err)
	}
	if err := fl2.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if _, stErr := os.Lstat(pidPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("companion ~pid.lock survived Commit: %v", stErr)
	}

	dirTarget := filepath.Join(dir, "obstruction-dir")
	if err := os.MkdirAll(filepath.Join(dirTarget, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	stageTarget := filepath.Join(dir, "stage")
	stagePIDPath, _ := CompanionLockPath(LockPath(stageTarget))
	flOrder, err := Acquire(ctx, stageTarget, AcquireOptions{CompanionPID: 8888})
	if err != nil {
		t.Fatalf("Acquire(stage): %v", err)
	}
	if _, stErr := os.Lstat(stagePIDPath); stErr != nil {
		t.Fatalf("expected stage ~pid.lock before CommitTo: %v", stErr)
	}
	// CommitTo onto non-empty directory fails in os.Rename; because post-rename-failure
	// cleanup only unlinks l.lockPath, stagePIDPath is gone iff unlinked BEFORE os.Rename.
	if err := flOrder.CommitTo(ctx, dirTarget); !errors.Is(err, ErrStorageFailure) {
		t.Fatalf("CommitTo(dirTarget) = %v, want ErrStorageFailure", err)
	}
	if _, stErr := os.Lstat(stagePIDPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("companion ~pid.lock was not removed before os.Rename: %v", stErr)
	}
	if _, stErr := os.Lstat(LockPath(stageTarget)); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("primary .lock left behind after failed rename: %v", stErr)
	}

	// 3. Pre-existing stale <stem>~pid.lock does NOT fail Acquire AND is NOT deleted
	// on Rollback or Commit because it is not owned by the new FileLock.
	if err := os.WriteFile(pidPath, []byte("pid 99999\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	flStaleRB, err := Acquire(ctx, target, AcquireOptions{CompanionPID: 1234})
	if err != nil {
		t.Fatalf("Acquire with pre-existing stale ~pid.lock failed: %v", err)
	}
	if !flStaleRB.Owned() || !flStaleRB.StillPresent() {
		t.Fatal("primary lock should be owned and present despite stale ~pid.lock")
	}
	if err := flStaleRB.Rollback(); err != nil {
		t.Fatalf("Rollback with foreign ~pid.lock: %v", err)
	}
	staleBytes, err := os.ReadFile(pidPath)
	if err != nil || string(staleBytes) != "pid 99999\n" {
		t.Fatalf("foreign stale ~pid.lock altered on Rollback: %q (%v)", staleBytes, err)
	}

	flStaleCommit, err := Acquire(ctx, target, AcquireOptions{CompanionPID: 5678})
	if err != nil {
		t.Fatalf("second Acquire with pre-existing stale ~pid.lock failed: %v", err)
	}
	if _, err := flStaleCommit.Write([]byte("updated\n")); err != nil {
		t.Fatal(err)
	}
	if err := flStaleCommit.Commit(ctx); err != nil {
		t.Fatalf("Commit with foreign ~pid.lock: %v", err)
	}
	staleBytes, err = os.ReadFile(pidPath)
	if err != nil || string(staleBytes) != "pid 99999\n" {
		t.Fatalf("foreign stale ~pid.lock altered on Commit: %q (%v)", staleBytes, err)
	}
	_ = os.Remove(pidPath)

	// 4. Out-of-band inode replacement of owned ~pid.lock is preserved on Commit and Rollback.
	// Replace via sibling rename while pidPath still exists so ext4 cannot reuse
	// the freed inode number after createCompanionPIDFile closed its descriptor.
	flReplaced, err := Acquire(ctx, target, AcquireOptions{CompanionPID: 3131})
	if err != nil {
		t.Fatal(err)
	}
	replPID := pidPath + ".repl"
	if err := os.WriteFile(replPID, []byte("pid 6262\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := fsio.RenameReplace(replPID, pidPath); err != nil {
		t.Fatal(err)
	}
	if err := flReplaced.Rollback(); err != nil {
		t.Fatalf("Rollback after ~pid.lock replacement: %v", err)
	}
	replBytes, err := os.ReadFile(pidPath)
	if err != nil || string(replBytes) != "pid 6262\n" {
		t.Fatalf("competing ~pid.lock replacement deleted: %q (%v)", replBytes, err)
	}
	_ = os.Remove(pidPath)
}

func TestCompanionPIDConcurrentAcquireCommit(t *testing.T) {
	stipulate.Covers(t, "REQ-filesystem-lock-create", "REQ-filesystem-lock-wait", "REQ-filesystem-lock-done")
	t.Parallel()

	ctx := context.Background()
	dir := t.TempDir()
	target := filepath.Join(dir, "shared-target")
	pidPath, _ := CompanionLockPath(LockPath(target))

	const (
		workers = 6
		iters   = 25
	)

	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for w := range workers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			pid := 2000 + workerID
			wantPIDContent := fmt.Sprintf("pid %d\n", pid)
			for i := range iters {
				fl, err := Acquire(ctx, target, AcquireOptions{
					WaitBound:    5 * time.Second,
					CompanionPID: pid,
				})
				if err != nil {
					errCh <- fmt.Errorf("worker %d iter %d Acquire: %w", workerID, i, err)
					return
				}
				// Because every prior Commit unlinks its owned ~pid.lock BEFORE renaming
				// target.lock, this holder must always own a fresh ~pid.lock with its PID.
				gotPID, rErr := os.ReadFile(pidPath)
				if rErr != nil || string(gotPID) != wantPIDContent {
					_ = fl.Rollback()
					errCh <- fmt.Errorf("worker %d iter %d ~pid.lock = %q (%v), want %q", workerID, i, gotPID, rErr, wantPIDContent)
					return
				}
				if _, wErr := fmt.Fprintf(fl, "w=%d i=%d\n", workerID, i); wErr != nil {
					_ = fl.Rollback()
					errCh <- fmt.Errorf("worker %d iter %d Write: %w", workerID, i, wErr)
					return
				}
				if cErr := fl.Commit(ctx); cErr != nil {
					errCh <- fmt.Errorf("worker %d iter %d Commit: %w", workerID, i, cErr)
					return
				}
			}
		}(w)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if _, stErr := os.Lstat(pidPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("companion ~pid.lock left behind after concurrent loop: %v", stErr)
	}
}

func TestCompanionLockRapidProperties(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		stem := rapid.StringMatching(`[a-z][a-z0-9_-]{0,10}`).Draw(rt, "stem")
		hasLockSuffix := rapid.Bool().Draw(rt, "hasLockSuffix")
		inPath := stem
		if hasLockSuffix {
			inPath += ".lock"
		}
		gotCompanion, ok := CompanionLockPath(inPath)
		if ok != hasLockSuffix {
			rt.Fatalf("CompanionLockPath(%q) ok = %v, want %v", inPath, ok, hasLockSuffix)
		}
		if ok && gotCompanion != stem+"~pid.lock" {
			rt.Fatalf("CompanionLockPath(%q) = %q, want %q", inPath, gotCompanion, stem+"~pid.lock")
		}

		target := filepath.Join(dir, stem)
		pidFile := target + "~pid.lock"
		defer func() {
			_ = os.Remove(target)
			_ = os.Remove(LockPath(target))
			_ = os.Remove(pidFile)
		}()

		preExistingForeign := rapid.Bool().Draw(rt, "preExistingForeign")
		if preExistingForeign {
			if err := os.WriteFile(pidFile, []byte("foreign\n"), 0o644); err != nil {
				rt.Fatal(err)
			}
		}

		pid := rapid.IntRange(0, 50000).Draw(rt, "pid")
		fl, err := Acquire(ctx, target, AcquireOptions{CompanionPID: pid})
		if err != nil {
			rt.Fatalf("Acquire(CompanionPID=%d, foreign=%v): %v", pid, preExistingForeign, err)
		}

		if preExistingForeign {
			data, rErr := os.ReadFile(pidFile)
			if rErr != nil || string(data) != "foreign\n" {
				rt.Fatalf("foreign ~pid.lock overwritten during Acquire: %q (%v)", data, rErr)
			}
		} else if pid > 0 {
			data, rErr := os.ReadFile(pidFile)
			want := fmt.Sprintf("pid %d\n", pid)
			if rErr != nil || string(data) != want {
				rt.Fatalf("owned ~pid.lock = %q (%v), want %q", data, rErr, want)
			}
		} else {
			if _, stErr := os.Lstat(pidFile); !errors.Is(stErr, os.ErrNotExist) {
				rt.Fatalf("CompanionPID=0 unexpectedly created ~pid.lock: %v", stErr)
			}
		}

		if rapid.Bool().Draw(rt, "commit") {
			if _, err := fl.Write([]byte("v\n")); err != nil {
				rt.Fatal(err)
			}
			if err := fl.Commit(ctx); err != nil {
				rt.Fatalf("Commit: %v", err)
			}
		} else {
			if err := fl.Rollback(); err != nil {
				rt.Fatalf("Rollback: %v", err)
			}
		}

		if preExistingForeign {
			data, rErr := os.ReadFile(pidFile)
			if rErr != nil || string(data) != "foreign\n" {
				rt.Fatalf("foreign ~pid.lock removed on release: %q (%v)", data, rErr)
			}
		} else {
			if _, stErr := os.Lstat(pidFile); !errors.Is(stErr, os.ErrNotExist) {
				rt.Fatalf("owned ~pid.lock survived release: %v", stErr)
			}
		}
	})
}
