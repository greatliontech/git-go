package filetree

import (
	"context"
	"io"
	"testing"
	"time"
)

func TestMemTreeClockAndIdentity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	epochMem := NewMem(MemOptions{})
	if err := epochMem.AddFile(ctx, "a.txt", []byte("alpha"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := epochMem.AddFile(ctx, "b.txt", []byte("beta"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	infoA, err := epochMem.Lstat(ctx, "a.txt")
	if err != nil || !infoA.ModTime.Equal(time.Unix(0, 0).UTC()) || !infoA.ChangeTime.Equal(time.Unix(0, 0).UTC()) || !infoA.HasChangeTime || !infoA.HasIdentity || !infoA.HasOwner {
		t.Fatalf("Lstat(a.txt) = (%+v, %v)", infoA, err)
	}
	infoB, err := epochMem.Lstat(ctx, "b.txt")
	if err != nil || SameFile(infoA, infoB) || !SameFile(infoA, infoA) {
		t.Fatalf("MemTree inode identity collision: a=%+v b=%+v", infoA, infoB)
	}
	if err := epochMem.Close(); err != nil {
		t.Fatalf("MemTree.Close() = %v", err)
	}

	if err := epochMem.AddFile(ctx, "secret.txt", []byte("s"), WriteOptions{OwnerOnly: true}); err != nil {
		t.Fatal(err)
	}
	infoSec, err := epochMem.Lstat(ctx, "secret.txt")
	if err != nil || infoSec.Mode.Perm() != 0o600 {
		t.Fatalf("MemTree OwnerOnly Lstat = (%+v, %v), want 0600", infoSec, err)
	}
	rc, err := epochMem.Open(ctx, "a.txt")
	if err != nil {
		t.Fatalf("MemTree.Open(a.txt): %v", err)
	}
	nb, ok := rc.(interface{ IsNonBlocking() bool })
	if !ok || !nb.IsNonBlocking() {
		t.Fatalf("MemTree.Open handle IsNonBlocking = (%v, %v), want (true, true)", ok, ok && nb.IsNonBlocking())
	}
	if err := rc.Close(); err != nil {
		t.Fatalf("MemTree.Open Close: %v", err)
	}

	// Concurrent removal of empty parent directory while WriteStream is reading must recreate parent when CreateParents=true.
	m := NewMem(MemOptions{})
	pr, pw := io.Pipe()
	errCh := make(chan error, 1)
	go func() {
		errCh <- m.WriteStream(ctx, "concurrent-dir/leaf.txt", pr, WriteOptions{CreateParents: true})
	}()
	// Wait until initial resolveWriteParentLocked created "concurrent-dir", then remove it mid-stream!
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, lErr := m.Lstat(ctx, "concurrent-dir"); lErr == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = pw.Close()
			t.Fatal("timed out waiting for concurrent-dir creation")
		}
		time.Sleep(time.Millisecond)
	}
	if err := m.Remove(ctx, "concurrent-dir"); err != nil {
		_ = pw.Close()
		t.Fatalf("Remove(concurrent-dir): %v", err)
	}
	_, _ = pw.Write([]byte("recreated"))
	_ = pw.Close()
	if wErr := <-errCh; wErr != nil {
		t.Fatalf("WriteStream(CreateParents=true) after concurrent parent removal = %v, want nil", wErr)
	}
	got, err := m.ReadFile(ctx, "concurrent-dir/leaf.txt")
	if err != nil || string(got) != "recreated" {
		t.Fatalf("ReadFile(concurrent-dir/leaf.txt) = (%q, %v)", got, err)
	}
}
