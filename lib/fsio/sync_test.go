package fsio

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestSyncFileDirAndRegularVariants(t *testing.T) {
	t.Parallel()

	defer func() {
		if r := recover(); r == nil {
			t.Fatal("SyncFile(nil) did not panic")
		}
	}()
	SyncFile(nil)
}

func TestSyncRegularNoFollowAndTrailingSlashSymlink(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	rwPath := filepath.Join(dir, "writable.txt")
	if err := os.WriteFile(rwPath, []byte("writable\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	roPath := filepath.Join(dir, "readonly.pack")
	if err := os.WriteFile(roPath, []byte("pack-v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(roPath, 0o444); err != nil {
		t.Fatal(err)
	}

	f, err := os.OpenFile(rwPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := SyncFile(f); err != nil {
		_ = f.Close()
		t.Fatalf("SyncFile: %v", err)
	}
	_ = f.Close()

	rwReadOnly, err := OpenSharedRead(rwPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := SyncReadOnlyFile(rwReadOnly); err != nil {
		_ = rwReadOnly.Close()
		t.Fatalf("SyncReadOnlyFile(rwPath): %v", err)
	}
	_ = rwReadOnly.Close()

	roFile, err := OpenSharedRead(roPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := SyncReadOnlyFile(roFile); err != nil {
		_ = roFile.Close()
		t.Fatalf("SyncReadOnlyFile(0o444): %v", err)
	}
	_ = roFile.Close()

	if err := SyncDir(dir); err != nil {
		t.Fatalf("SyncDir: %v", err)
	}

	for _, p := range []string{rwPath, roPath} {
		if err := SyncRegular(p); err != nil {
			t.Fatalf("SyncRegular(%s): %v", p, err)
		}
		if err := SyncRegularNoFollow(p); err != nil {
			t.Fatalf("SyncRegularNoFollow(%s): %v", p, err)
		}
	}

	subDir := filepath.Join(dir, "sub")
	if err := EnsureDir(subDir, SharedPerm{}); err != nil {
		t.Fatal(err)
	}
	if err := SyncRegular(subDir); !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("SyncRegular(dir) = %v, want EISDIR", err)
	}
	if err := SyncRegularNoFollow(subDir + string(os.PathSeparator)); !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("SyncRegularNoFollow(dir/) = %v, want EISDIR", err)
	}

	symDir := filepath.Join(dir, "sym-dir")
	if err := os.Symlink(subDir, symDir); err == nil {
		if err := SyncRegularNoFollow(symDir + string(os.PathSeparator)); err == nil || errors.Is(err, syscall.EISDIR) {
			t.Fatalf("SyncRegularNoFollow(sym-dir/) = %v, want non-EISDIR symlink rejection", err)
		}
	}
}
