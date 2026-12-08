package fsio_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/greatliontech/git-go/lib/fsio"
)

func TestRemoveTreeNoFollowAndPruneEmptyParentsUpTo(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	base := t.TempDir()

	// Missing path is a clean no-op.
	if err := fsio.RemoveTreeNoFollow(ctx, filepath.Join(base, "absent"), nil); err != nil {
		t.Fatalf("RemoveTreeNoFollow(absent) = %v", err)
	}

	// Outside directory targeted by a symlink inside tree MUST remain untouched!
	outsideDir := filepath.Join(base, "outside")
	outsideKeep := filepath.Join(outsideDir, "keep.txt")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outsideKeep, []byte("precious"), 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(outsideKeep, 0o644) })

	treeRoot := filepath.Join(base, "victim")
	subRO := filepath.Join(treeRoot, "a", "b")
	if err := os.MkdirAll(subRO, 0o755); err != nil {
		t.Fatal(err)
	}
	roFile := filepath.Join(subRO, "readonly.pack")
	if err := os.WriteFile(roFile, []byte("pack"), 0o444); err != nil {
		t.Fatal(err)
	}
	symToOutside := filepath.Join(treeRoot, "a", "escape-link")
	if err := os.Symlink(outsideDir, symToOutside); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(subRO, 0o555); err != nil {
		t.Fatal(err)
	}

	syncedDirs := 0
	if err := fsio.RemoveTreeNoFollow(ctx, treeRoot, func(dir string) error {
		syncedDirs++
		return fsio.SyncDir(dir)
	}); err != nil {
		t.Fatalf("RemoveTreeNoFollow(treeRoot) = %v", err)
	}
	if syncedDirs == 0 {
		t.Fatal("expected syncDir callbacks during tree removal")
	}
	if _, err := os.Lstat(treeRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("treeRoot still exists: %v", err)
	}
	if data, err := os.ReadFile(outsideKeep); err != nil || string(data) != "precious" {
		t.Fatalf("symlink target outside tree disturbed: (%q, %v)", data, err)
	}

	// Direct rootPath directory symlink unlinks the symlink without descending into outsideDir.
	rootSym := filepath.Join(base, "root-dir-symlink")
	if err := os.Symlink(outsideDir, rootSym); err != nil {
		t.Fatal(err)
	}
	if err := fsio.RemoveTreeNoFollow(ctx, rootSym+string(filepath.Separator), nil); err != nil {
		t.Fatalf("RemoveTreeNoFollow(rootSym/) = %v", err)
	}
	if _, err := os.Lstat(rootSym); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rootSym still exists: %v", err)
	}
	if data, err := os.ReadFile(outsideKeep); err != nil || string(data) != "precious" {
		t.Fatalf("outsideKeep disturbed after removing root directory symlink: (%q, %v)", data, err)
	}

	// Cancelled context fails fast before mutating target.
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	keepFile := filepath.Join(base, "keep-on-cancel.txt")
	if err := os.WriteFile(keepFile, []byte("stay"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := fsio.RemoveTreeNoFollow(cCtx, keepFile, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled RemoveTreeNoFollow = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(keepFile); err != nil {
		t.Fatalf("canceled RemoveTreeNoFollow removed file: %v", err)
	}

	// PruneEmptyParentsUpTo stops at non-empty directories and strictly before stopAtDir (even via symlinked stop root).
	realStop := filepath.Join(base, "real-stop")
	symStop := filepath.Join(base, "sym-stop")
	leaf := filepath.Join(realStop, "occupied", "empty1", "empty2")
	if err := os.MkdirAll(leaf, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realStop, symStop); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(realStop, "occupied", "pin.txt")
	if err := os.WriteFile(marker, []byte("pin"), 0o644); err != nil {
		t.Fatal(err)
	}
	fsio.PruneEmptyParentsUpTo(filepath.Join(symStop, "occupied", "empty1", "empty2"), symStop)
	if _, err := os.Stat(filepath.Join(realStop, "occupied", "empty1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty1 not pruned: %v", err)
	}
	if _, err := os.Stat(filepath.Join(realStop, "occupied")); err != nil {
		t.Fatalf("occupied dir pruned: %v", err)
	}

	allEmpty := filepath.Join(realStop, "only1", "only2")
	if err := os.MkdirAll(allEmpty, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(marker)
	_ = os.Remove(filepath.Join(realStop, "occupied"))
	fsio.PruneEmptyParentsUpTo(filepath.Join(symStop, "only1", "only2"), symStop)
	if _, err := os.Stat(filepath.Join(realStop, "only1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("only1 not pruned: %v", err)
	}
	if _, err := os.Stat(realStop); err != nil {
		t.Fatalf("stopAtDir itself was removed: %v", err)
	}

	// RemoveDirChildrenNoFollow empties a pre-existing directory without unlinking it (even inside a 0o555 parent).
	lockedParent := filepath.Join(base, "locked-parent")
	keepRoot := filepath.Join(lockedParent, "preexisting-dest")
	if err := os.MkdirAll(filepath.Join(keepRoot, ".git", "objects"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keepRoot, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	_, beforeID, err := fsio.LstatWithIdentity(keepRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(lockedParent, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(lockedParent, 0o755) })
	if err := fsio.RemoveDirChildrenNoFollow(ctx, keepRoot, nil); err != nil {
		t.Fatalf("RemoveDirChildrenNoFollow(keepRoot): %v", err)
	}
	_, afterID, err := fsio.LstatWithIdentity(keepRoot)
	if err != nil || !beforeID.SameAs(afterID) {
		t.Fatalf("keepRoot identity changed or missing: before=%+v after=%+v err=%v", beforeID, afterID, err)
	}
	rem, err := os.ReadDir(keepRoot)
	if err != nil || len(rem) != 0 {
		t.Fatalf("expected empty keepRoot after RemoveDirChildrenNoFollow, got (%v, %v)", rem, err)
	}
}
