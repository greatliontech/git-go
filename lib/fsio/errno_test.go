package fsio_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/greatliontech/git-go/lib/fsio"
)

func TestErrnoPredicatesAndConstructors(t *testing.T) {
	t.Parallel()

	if fsio.IsNotDir(nil) || fsio.IsMissingOrNotDir(nil) || fsio.IsSymlinkLoop(nil) ||
		fsio.IsTooManyLinks(nil) || fsio.IsDirNotEmpty(nil) || fsio.IsBusy(nil) ||
		fsio.IsBrokenPipe(nil) || fsio.IsHardLinkFallback(nil) ||
		fsio.IsNameTooLong(nil) || fsio.IsCrossDevice(nil) {
		t.Fatal("nil error must report false across all errno predicates")
	}

	if !fsio.IsHardLinkFallback(os.ErrPermission) || !fsio.IsHardLinkFallback(errors.ErrUnsupported) {
		t.Fatal("os.ErrPermission and errors.ErrUnsupported must satisfy IsHardLinkFallback")
	}
	if fsio.IsHardLinkFallback(os.ErrNotExist) {
		t.Fatal("os.ErrNotExist must not satisfy IsHardLinkFallback")
	}

	notDir := fsio.NotDirError("stat", "/tmp/file/child")
	if !fsio.IsNotDir(notDir) || !fsio.IsMissingOrNotDir(notDir) {
		t.Fatalf("NotDirError must satisfy IsNotDir and IsMissingOrNotDir: %v", notDir)
	}
	if fsio.IsSymlinkLoop(notDir) || fsio.IsDirNotEmpty(notDir) || fsio.IsBusy(notDir) || fsio.IsBrokenPipe(notDir) {
		t.Fatalf("NotDirError matched unrelated predicate: %v", notDir)
	}

	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	if err := rPipe.Close(); err != nil {
		_ = wPipe.Close()
		t.Fatalf("rPipe.Close: %v", err)
	}
	_, pipeWriteErr := wPipe.Write([]byte("x"))
	if !fsio.IsBrokenPipe(pipeWriteErr) {
		_ = wPipe.Close()
		t.Fatalf("write to closed-reader pipe = %v, want IsBrokenPipe", pipeWriteErr)
	}
	if err := wPipe.Close(); err != nil {
		t.Fatalf("wPipe.Close: %v", err)
	}
	_, closedWriteErr := wPipe.Write([]byte("x"))
	if fsio.IsBrokenPipe(closedWriteErr) || !errors.Is(closedWriteErr, os.ErrClosed) {
		t.Fatalf("write to closed writer = %v, want os.ErrClosed and !IsBrokenPipe", closedWriteErr)
	}

	if !fsio.IsMissingOrNotDir(os.ErrNotExist) || fsio.IsNotDir(os.ErrNotExist) {
		t.Fatal("os.ErrNotExist must satisfy IsMissingOrNotDir but not IsNotDir")
	}

	notEmpty := fsio.DirNotEmptyError("rmdir", "/tmp/nonempty")
	if !fsio.IsDirNotEmpty(notEmpty) || fsio.IsNotDir(notEmpty) {
		t.Fatalf("DirNotEmptyError predicate mismatch: %v", notEmpty)
	}

	loopErr := fsio.SymlinkLoopError("readlink", "/tmp/loop")
	if !fsio.IsSymlinkLoop(loopErr) || fsio.IsNotDir(loopErr) {
		t.Fatalf("SymlinkLoopError predicate mismatch: %v", loopErr)
	}

	tooLongErr := fsio.NameTooLongError("stat", "/tmp/too-long")
	if !fsio.IsNameTooLong(tooLongErr) || fsio.IsNotDir(tooLongErr) || fsio.IsCrossDevice(tooLongErr) {
		t.Fatalf("NameTooLongError predicate mismatch: %v", tooLongErr)
	}

	xdevErr := fsio.CrossDeviceError("rename", "/mnt/a/src", "/mnt/b/dst")
	if !fsio.IsCrossDevice(xdevErr) || !fsio.IsHardLinkFallback(xdevErr) || fsio.IsNotDir(xdevErr) || fsio.IsNameTooLong(xdevErr) {
		t.Fatalf("CrossDeviceError predicate mismatch: %v", xdevErr)
	}
}

func TestRemoveEmptyDirAndMakeFIFO(t *testing.T) {
	t.Parallel()

	if err := fsio.RemoveEmptyDir(""); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("RemoveEmptyDir(\"\") = %v, want os.ErrInvalid", err)
	}
	if err := fsio.MakeFIFO("", 0o600); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("MakeFIFO(\"\") = %v, want os.ErrInvalid", err)
	}

	root := t.TempDir()
	regFile := filepath.Join(root, "file")
	if err := os.WriteFile(regFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Regular file must NOT be unlinked by RemoveEmptyDir.
	if err := fsio.RemoveEmptyDir(regFile); err == nil {
		t.Fatal("RemoveEmptyDir on regular file succeeded, want error")
	}
	if _, err := os.Stat(regFile); err != nil {
		t.Fatalf("regular file was removed by RemoveEmptyDir: %v", err)
	}

	// Non-directory ancestor produces IsNotDir / IsMissingOrNotDir from OS.
	_, statUnderFileErr := os.Stat(filepath.Join(regFile, "child"))
	if !fsio.IsMissingOrNotDir(statUnderFileErr) {
		t.Fatalf("stat under regular file = %v, want IsMissingOrNotDir", statUnderFileErr)
	}

	// Non-empty directory fails with IsDirNotEmpty; empty directory succeeds.
	subDir := filepath.Join(root, "sub")
	nested := filepath.Join(subDir, "nested.txt")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nested, []byte("nested"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := fsio.RemoveEmptyDir(subDir); !fsio.IsDirNotEmpty(err) {
		t.Fatalf("RemoveEmptyDir on non-empty dir = %v, want IsDirNotEmpty", err)
	}
	if err := os.Remove(nested); err != nil {
		t.Fatal(err)
	}
	if err := fsio.RemoveEmptyDir(subDir); err != nil {
		t.Fatalf("RemoveEmptyDir on empty dir: %v", err)
	}
	if _, err := os.Stat(subDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat after RemoveEmptyDir = %v, want os.ErrNotExist", err)
	}

	fifoPath := filepath.Join(root, "pipe")
	fifoErr := fsio.MakeFIFO(fifoPath, 0o600)
	if runtime.GOOS == "windows" || runtime.GOOS == "js" || runtime.GOOS == "wasip1" {
		if !errors.Is(fifoErr, errors.ErrUnsupported) {
			t.Fatalf("MakeFIFO on %s = %v, want ErrUnsupported", runtime.GOOS, fifoErr)
		}
		return
	}
	if fifoErr != nil {
		t.Fatalf("MakeFIFO: %v", fifoErr)
	}
	fi, err := os.Lstat(fifoPath)
	if err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("Lstat FIFO = (%v, %v), want ModeNamedPipe", fi, err)
	}
}
