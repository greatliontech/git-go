package fsio_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/fsio"
)

func TestLockFileSharedExclusiveAndUnlock(t *testing.T) {
	t.Parallel()

	if err := fsio.LockFileShared(nil); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("LockFileShared(nil) = %v, want os.ErrInvalid", err)
	}
	if err := fsio.LockFileExclusive(nil); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("LockFileExclusive(nil) = %v, want os.ErrInvalid", err)
	}
	if err := fsio.UnlockFile(nil); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("UnlockFile(nil) = %v, want os.ErrInvalid", err)
	}

	target := filepath.Join(t.TempDir(), "pack-test.pack")
	if err := os.WriteFile(target, []byte("pack-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	f1, err := os.Open(target)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f1.Close() }()

	if runtime.GOOS == "js" || runtime.GOOS == "wasip1" {
		if err := fsio.LockFileExclusive(f1); !errors.Is(err, errors.ErrUnsupported) {
			t.Fatalf("LockFileExclusive on %s = %v, want ErrUnsupported", runtime.GOOS, err)
		}
		return
	}

	// Multiple shared locks on distinct file descriptions coexist and allow reads.
	f2, err := os.Open(target)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f2.Close() }()

	if err := fsio.LockFileShared(f1); err != nil {
		t.Fatalf("LockFileShared(f1): %v", err)
	}
	if err := fsio.LockFileShared(f2); err != nil {
		t.Fatalf("LockFileShared(f2): %v", err)
	}
	if err := fsio.UnlockFile(f2); err != nil {
		t.Fatalf("UnlockFile(f2): %v", err)
	}
	if err := fsio.UnlockFile(f1); err != nil {
		t.Fatalf("UnlockFile(f1): %v", err)
	}

	// Exclusive lock on read-only handle works and still permits reading payload bytes on another handle.
	if err := fsio.LockFileExclusive(f1); err != nil {
		t.Fatalf("LockFileExclusive(f1): %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "pack-bytes" {
		t.Fatalf("ReadFile while holding advisory/sentinel lock = (%q, %v)", got, err)
	}
	if err := fsio.UnlockFile(f1); err != nil {
		t.Fatalf("UnlockFile(f1): %v", err)
	}
}

func TestWaitBackoffStep(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	next, ok, err := fsio.WaitBackoffStep(ctx, time.Now().Add(50*time.Millisecond), 0, 4*time.Millisecond)
	if err != nil || !ok || next != 2*time.Millisecond {
		t.Fatalf("step 1 = (%v, %v, %v), want (2ms, true, nil)", next, ok, err)
	}
	next2, ok, err := fsio.WaitBackoffStep(ctx, time.Now().Add(50*time.Millisecond), next, 3*time.Millisecond)
	if err != nil || !ok || next2 != 3*time.Millisecond {
		t.Fatalf("step 2 = (%v, %v, %v), want (3ms, true, nil)", next2, ok, err)
	}

	// Expired deadline returns ok=false, err=nil immediately.
	if _, ok, err := fsio.WaitBackoffStep(ctx, time.Now().Add(-time.Millisecond), next2, 10*time.Millisecond); err != nil || ok {
		t.Fatalf("expired deadline = (%v, %v), want (false, nil)", ok, err)
	}

	// Cancelled context returns ctx.Err().
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, ok, err := fsio.WaitBackoffStep(cCtx, time.Now().Add(time.Second), time.Millisecond, 10*time.Millisecond); !errors.Is(err, context.Canceled) || ok {
		t.Fatalf("canceled WaitBackoffStep = (%v, %v), want (false, context.Canceled)", ok, err)
	}
}
