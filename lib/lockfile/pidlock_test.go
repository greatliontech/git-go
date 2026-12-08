package lockfile

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/fsio"
	"pgregory.net/rapid"
)

func TestPIDLockFencingAndStaleRecovery(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	pidPath := filepath.Join(dir, "gc.pid")

	pl1, err := AcquirePIDLock(ctx, pidPath, PIDLockOptions{
		PID:      1001,
		Hostname: "host-a",
	})
	if err != nil {
		t.Fatalf("AcquirePIDLock pl1: %v", err)
	}
	raw, err := os.ReadFile(pidPath)
	if err != nil || string(raw) != "1001 host-a\n" {
		t.Fatalf("gc.pid wire content = %q (%v), want '1001 host-a\\n'", raw, err)
	}
	if !pl1.Valid() {
		t.Fatal("expected pl1.Valid() == true")
	}

	err = WaitPIDLockAbsent(ctx, pidPath, PIDLockOptions{
		WaitBound:          0,
		Hostname:           "host-a",
		BreakStaleLocalPID: true,
		IsProcessAlive:     func(pid int) bool { return pid == 1001 },
	})
	var heldErr *LockHeldError
	if !errors.Is(err, ErrLockHeld) || !errors.As(err, &heldErr) || heldErr.HolderPID != 1001 || heldErr.HolderHost != "host-a" {
		t.Fatalf("WaitPIDLockAbsent live = %v (%+v), want LockHeldError(1001, host-a)", err, heldErr)
	}

	_, err = AcquirePIDLock(ctx, pidPath, PIDLockOptions{
		WaitBound:          0,
		PID:                2002,
		Hostname:           "host-b",
		BreakStaleLocalPID: true,
		IsProcessAlive:     func(int) bool { return false },
	})
	if !errors.Is(err, ErrLockHeld) {
		t.Fatalf("remote host PID lock must not be stolen without StaleAfter: %v", err)
	}

	pl2, err := AcquirePIDLock(ctx, pidPath, PIDLockOptions{
		WaitBound:          0,
		PID:                2002,
		Hostname:           "host-a",
		BreakStaleLocalPID: true,
		IsProcessAlive:     func(pid int) bool { return pid != 1001 },
	})
	if err != nil {
		t.Fatalf("AcquirePIDLock stealing dead local PID: %v", err)
	}
	if pl1.Valid() {
		t.Fatal("pl1.Valid() must become false after stale lock was superseded")
	}
	if err := pl1.Release(); err != nil {
		t.Fatalf("fenced pl1.Release() = %v, want nil", err)
	}
	if !pl2.Valid() {
		t.Fatal("fenced pl1.Release() must not delete pl2's gc.pid")
	}

	altPath := filepath.Join(dir, "gc.pid.replacement")
	if err := os.WriteFile(altPath, []byte("2002 host-a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := fsio.RenameReplace(altPath, pidPath); err != nil {
		t.Fatal(err)
	}
	if pl2.Valid() {
		t.Fatal("pl2.Valid() must detect inode replacement even with identical text")
	}
	if err := pl2.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(pidPath); err != nil {
		t.Fatalf("pl2.Release() must preserve out-of-band replacement file: %v", err)
	}
}

func TestPIDLockClockStaleAfter(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	pidPath := filepath.Join(dir, "gc.pid")

	pl, err := AcquirePIDLock(ctx, pidPath, PIDLockOptions{
		PID:      9001,
		Hostname: "remote-node",
	})
	if err != nil {
		t.Fatalf("AcquirePIDLock: %v", err)
	}
	defer func() { _ = pl.Release() }()

	st, err := os.Stat(pidPath)
	if err != nil {
		t.Fatal(err)
	}
	mtime := st.ModTime()
	staleWindow := 10 * time.Minute

	// Exact boundary age == StaleAfter is NOT strictly greater (> StaleAfter), so still live.
	if err := WaitPIDLockAbsent(ctx, pidPath, PIDLockOptions{
		StaleAfter: staleWindow,
		Now:        func() time.Time { return mtime.Add(staleWindow) },
	}); !errors.Is(err, ErrLockHeld) {
		t.Fatalf("WaitPIDLockAbsent at exact StaleAfter boundary = %v, want ErrLockHeld", err)
	}

	// 1ns past StaleAfter is treated as absent by WaitPIDLockAbsent without unlinking remote PID lock.
	if err := WaitPIDLockAbsent(ctx, pidPath, PIDLockOptions{
		StaleAfter: staleWindow,
		Now:        func() time.Time { return mtime.Add(staleWindow + time.Nanosecond) },
	}); err != nil {
		t.Fatalf("WaitPIDLockAbsent past StaleAfter = %v, want nil", err)
	}
	if !pl.Valid() {
		t.Fatal("WaitPIDLockAbsent on StaleAfter remote lock must not unlink remote gc.pid")
	}

	// AcquirePIDLock past StaleAfter supersedes the expired remote PID lock.
	pl2, err := AcquirePIDLock(ctx, pidPath, PIDLockOptions{
		PID:        9002,
		Hostname:   "local-node",
		StaleAfter: staleWindow,
		Now:        func() time.Time { return mtime.Add(staleWindow + time.Second) },
	})
	if err != nil {
		t.Fatalf("AcquirePIDLock past StaleAfter: %v", err)
	}
	defer func() { _ = pl2.Release() }()
	if pl.Valid() || !pl2.Valid() {
		t.Fatal("expected pl superseded and pl2 valid")
	}
}

func TestWaitPIDLockAbsentConcurrentWithAcquireDoesNotUnlinkLiveHolder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	pidPath := filepath.Join(dir, "gc.pid")

	// Seed a stale local PID record (1111 on host-a).
	if err := os.WriteFile(pidPath, FormatPIDRecord(1111, "host-a"), 0o644); err != nil {
		t.Fatal(err)
	}

	observedStale := make(chan struct{})
	liveInstalled := make(chan struct{})
	var firstProbe sync.Once

	waitErrCh := make(chan error, 1)
	go func() {
		waitErrCh <- WaitPIDLockAbsent(ctx, pidPath, PIDLockOptions{
			WaitBound:          0,
			Hostname:           "host-a",
			BreakStaleLocalPID: true,
			IsProcessAlive: func(pid int) bool {
				if pid == 1111 {
					firstProbe.Do(func() {
						close(observedStale)
						<-liveInstalled
					})
					return false
				}
				return pid == 2222
			},
		})
	}()

	<-observedStale
	plLive, err := AcquirePIDLock(ctx, pidPath, PIDLockOptions{
		PID:                2222,
		Hostname:           "host-a",
		BreakStaleLocalPID: true,
		IsProcessAlive:     func(pid int) bool { return pid == 2222 },
	})
	if err != nil {
		t.Fatalf("concurrent AcquirePIDLock(2222): %v", err)
	}
	defer func() { _ = plLive.Release() }()
	close(liveInstalled)

	waitErr := <-waitErrCh
	var heldErr *LockHeldError
	if !errors.Is(waitErr, ErrLockHeld) || !errors.As(waitErr, &heldErr) || heldErr.HolderPID != 2222 {
		t.Fatalf("WaitPIDLockAbsent after concurrent live acquire = %v (%+v), want LockHeldError(2222)", waitErr, heldErr)
	}
	if !plLive.Valid() {
		t.Fatal("WaitPIDLockAbsent unlinked or invalidated concurrent live PIDLock holder")
	}
}

func TestPIDLockSerializationAndNonRegularErrors(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	pidPath := filepath.Join(dir, "gc.pid")

	dirPIDPath := filepath.Join(dir, "dir.pid")
	if err := os.Mkdir(dirPIDPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := AcquirePIDLock(ctx, dirPIDPath, PIDLockOptions{PID: 10, Hostname: "h"}); !errors.Is(err, ErrStorageFailure) {
		t.Fatalf("AcquirePIDLock on directory = %v, want ErrStorageFailure", err)
	}
	if err := WaitPIDLockAbsent(ctx, dirPIDPath, PIDLockOptions{Hostname: "h"}); !errors.Is(err, ErrStorageFailure) {
		t.Fatalf("WaitPIDLockAbsent on directory = %v, want ErrStorageFailure", err)
	}

	symPIDPath := filepath.Join(dir, "sym.pid")
	if err := os.Symlink("target", symPIDPath); err != nil {
		t.Fatal(err)
	}
	if _, err := AcquirePIDLock(ctx, symPIDPath, PIDLockOptions{PID: 10, Hostname: "h"}); !errors.Is(err, ErrStorageFailure) {
		t.Fatalf("AcquirePIDLock on symlink = %v, want ErrStorageFailure", err)
	}
	if err := WaitPIDLockAbsent(ctx, symPIDPath, PIDLockOptions{Hostname: "h"}); !errors.Is(err, ErrStorageFailure) {
		t.Fatalf("WaitPIDLockAbsent on symlink = %v, want ErrStorageFailure", err)
	}

	guard, err := AcquirePath(ctx, LockPath(pidPath), AcquireOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = guard.Close() }()
	if _, cErr := AcquirePIDLock(ctx, pidPath, PIDLockOptions{
		WaitBound: 0,
		PID:       2002,
		Hostname:  "node-1",
	}); !errors.Is(cErr, ErrLockHeld) {
		t.Fatalf("AcquirePIDLock while gc.pid.lock held = %v, want ErrLockHeld", cErr)
	}
}

func TestRapidPIDRecordProperties(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		pid := rapid.IntRange(1, 1<<30).Draw(t, "pid")
		host := rapid.StringMatching(`[a-zA-Z0-9._-]{0,32}`).Draw(t, "host")

		wire := FormatPIDRecord(pid, host)
		gotPID, gotHost, ok := ParsePIDRecord(wire)
		if !ok {
			t.Fatalf("ParsePIDRecord(%q) failed", wire)
		}
		wantHost := host
		if wantHost == "" {
			wantHost = "localhost"
		}
		if gotPID != pid || gotHost != wantHost {
			t.Fatalf("ParsePIDRecord(%q) = (%d, %q), want (%d, %q)", wire, gotPID, gotHost, pid, wantHost)
		}

		badPID := rapid.IntRange(-1000, 0).Draw(t, "badPID")
		if _, _, badOK := ParsePIDRecord(FormatPIDRecord(badPID, "host")); badOK {
			t.Fatalf("ParsePIDRecord accepted non-positive PID %d", badPID)
		}
	})

	for _, malformed := range [][]byte{
		nil,
		[]byte(""),
		[]byte("1234\n"),
		[]byte("0 host\n"),
		[]byte("-5 host\n"),
		[]byte("abc host\n"),
		[]byte("1234 host\x00evil\n"),
		[]byte("1234 my host\n"),
		[]byte("1234 line1\nline2\n"),
	} {
		if _, _, ok := ParsePIDRecord(malformed); ok {
			t.Errorf("ParsePIDRecord(%q) = ok, want false", malformed)
		}
	}
	if gotPID, gotHost, ok := ParsePIDRecord([]byte("4321\thost-tab\r\n")); !ok || gotPID != 4321 || gotHost != "host-tab" {
		t.Fatalf("ParsePIDRecord(tab-separated) = (%d, %q, %v), want (4321, \"host-tab\", true)", gotPID, gotHost, ok)
	}
	if err := ValidatePIDLockOptions(true, PIDLockOptions{PID: 10, Hostname: "my host"}); err == nil {
		t.Fatal("ValidatePIDLockOptions accepted interior space in Hostname")
	}
	if err := ValidatePIDLockOptions(false, PIDLockOptions{PID: -1}); err == nil {
		t.Fatal("ValidatePIDLockOptions accepted negative PID when requirePID=false")
	}
}

func TestPIDLockExactReadOnlyModeAndConcurrentCleanerAbsence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()

	roPIDPath := filepath.Join(dir, "ro-gc.pid")
	pl, err := AcquirePIDLock(ctx, roPIDPath, PIDLockOptions{
		PID:      4242,
		Hostname: "ro-host",
		Perm:     fsio.SharedPerm{Kind: fsio.SharedPermExact, Mode: 0o444},
	})
	if err != nil {
		t.Fatalf("AcquirePIDLock(SharedPermExact 0444): %v", err)
	}
	st, err := os.Stat(roPIDPath)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o444 {
		t.Fatalf("ro-gc.pid mode = %04o, want 0444", st.Mode().Perm())
	}
	if err := pl.Release(); err != nil {
		t.Fatalf("pl.Release(): %v", err)
	}

	cleanPIDPath := filepath.Join(dir, "cleaned-gc.pid")
	guard, err := AcquirePath(ctx, LockPath(cleanPIDPath), AcquireOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = guard.Rollback() }()

	absent, hPID, hHost, err := confirmOrClearStalePIDLock(ctx, cleanPIDPath, PIDLockOptions{})
	if err != nil || !absent || hPID != 0 || hHost != "" {
		t.Fatalf("confirmOrClearStalePIDLock with unlinked pidPath = (absent=%v, pid=%d, host=%q, err=%v), want (true, 0, \"\", nil)", absent, hPID, hHost, err)
	}
}

func TestDefaultPIDAliveAndExplicitPIDLockCompanionCleanup(t *testing.T) {
	t.Parallel()

	pid := os.Getpid()
	if DefaultPIDAlive(0) || DefaultPIDAlive(-5) {
		t.Fatal("DefaultPIDAlive must return false for non-positive PIDs")
	}
	if !DefaultPIDAlive(pid) {
		t.Fatal("DefaultPIDAlive(os.Getpid()) = false, want true")
	}
	pidPath := filepath.Join(t.TempDir(), "gc.pid")
	pl, err := AcquirePIDLock(context.Background(), pidPath, PIDLockOptions{
		PID:                pid,
		CompanionPID:       pid,
		Hostname:           "test-host",
		BreakStaleLocalPID: true,
		IsProcessAlive:     DefaultPIDAlive,
		Now:                func() time.Time { return time.Unix(1_700_000_000, 0).UTC() },
	})
	if err != nil {
		t.Fatalf("AcquirePIDLock(explicit PIDLockOptions): %v", err)
	}
	if compPath, ok := CompanionLockPath(LockPath(pidPath)); !ok {
		t.Fatal("expected CompanionLockPath for gc.pid.lock")
	} else if _, stErr := os.Lstat(compPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("gc.pid~pid.lock survived Commit of gc.pid.lock: %v", stErr)
	}
	if err := pl.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := WaitPIDLockAbsent(context.Background(), pidPath, PIDLockOptions{CompanionPID: pid}); err != nil {
		t.Fatalf("WaitPIDLockAbsent(CompanionPID): %v", err)
	}
}
