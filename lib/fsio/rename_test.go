package fsio

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
)

func TestRenameExclusiveConcurrentRacersAndTrailingSlash(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	dst := filepath.Join(dir, "exclusive.obj")

	const racers = 12
	var wg sync.WaitGroup
	var winners atomic.Int32
	var losers atomic.Int32

	for i := range racers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			src := filepath.Join(dir, "src_"+string(rune('a'+idx)))
			payload := []byte("payload-" + string(rune('a'+idx)))
			if err := os.WriteFile(src, payload, 0o644); err != nil {
				t.Errorf("WriteFile(%d): %v", idx, err)
				return
			}
			err := RenameExclusive(src, dst)
			if err == nil {
				winners.Add(1)
				return
			}
			if !errors.Is(err, os.ErrExist) {
				t.Errorf("RenameExclusive(%d) = %v, want nil or os.ErrExist", idx, err)
				return
			}
			losers.Add(1)
			gotSrc, rErr := os.ReadFile(src)
			if rErr != nil || !bytes.Equal(gotSrc, payload) {
				t.Errorf("losing source %s altered: (%q, %v)", src, gotSrc, rErr)
			}
			_ = os.Remove(src)
		}(i)
	}
	wg.Wait()

	if winners.Load() != 1 || losers.Load() != racers-1 {
		t.Fatalf("winners=%d losers=%d, want 1 and %d", winners.Load(), losers.Load(), racers-1)
	}
	gotDst, err := os.ReadFile(dst)
	if err != nil || !bytes.HasPrefix(gotDst, []byte("payload-")) {
		t.Fatalf("winner destination bytes = (%q, %v)", gotDst, err)
	}

	// Trailing separator on existing directory destination fails with os.ErrExist without creating inner .excl.lock.
	existingDir := filepath.Join(dir, "existing-dir")
	if err := EnsureDir(existingDir, SharedPerm{}); err != nil {
		t.Fatal(err)
	}
	srcDir := filepath.Join(dir, "src-dir")
	if err := EnsureDir(srcDir, SharedPerm{}); err != nil {
		t.Fatal(err)
	}
	if err := RenameExclusive(srcDir+string(os.PathSeparator), existingDir+string(os.PathSeparator)); !errors.Is(err, os.ErrExist) {
		t.Fatalf("RenameExclusive(srcDir/, existingDir/) = %v, want os.ErrExist", err)
	}
	innerEntries, err := os.ReadDir(existingDir)
	if err != nil || len(innerEntries) != 0 {
		t.Fatalf("existingDir entries after RenameExclusive = (%v, %v), want empty", innerEntries, err)
	}

	// Trailing separator on regular file source or destination is rejected with IsNotDir.
	regFile := filepath.Join(dir, "plain.txt")
	if err := os.WriteFile(regFile, []byte("plain"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RenameExclusive(regFile, filepath.Join(dir, "new-reg")+string(os.PathSeparator)); !IsNotDir(err) {
		t.Fatalf("RenameExclusive(reg, dst/) = %v, want IsNotDir", err)
	}
	if err := RenameReplace(regFile+string(os.PathSeparator), filepath.Join(dir, "new-reg")); !IsNotDir(err) {
		t.Fatalf("RenameReplace(reg/, dst) = %v, want IsNotDir", err)
	}
}

func TestRenameDirReplaceEmptySelfMoveAndSymlinkSafety(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	emptyDir := filepath.Join(dir, "self-empty")
	if err := EnsureDir(emptyDir, SharedPerm{}); err != nil {
		t.Fatal(err)
	}
	// Self-move on an empty directory must succeed as a no-op without deleting emptyDir.
	if err := RenameDirReplaceEmpty(emptyDir, emptyDir); err != nil {
		t.Fatalf("RenameDirReplaceEmpty(emptyDir, emptyDir): %v", err)
	}
	if err := RenameDirReplaceEmpty(emptyDir+string(os.PathSeparator), emptyDir); err != nil {
		t.Fatalf("RenameDirReplaceEmpty(emptyDir/, emptyDir): %v", err)
	}
	if info, _, err := LstatWithIdentity(emptyDir); err != nil || !info.IsDir() {
		t.Fatalf("emptyDir missing after self-move: (%v, %v)", info, err)
	}

	// Directory symlink at source or destination (with or without trailing slash) must be rejected without mutating target.
	realTargetDir := filepath.Join(dir, "real-target-empty")
	if err := EnsureDir(realTargetDir, SharedPerm{}); err != nil {
		t.Fatal(err)
	}
	validStageDir := filepath.Join(dir, "valid-stage")
	if err := EnsureDir(validStageDir, SharedPerm{}); err != nil {
		t.Fatal(err)
	}
	symDir := filepath.Join(dir, "sym-dir")
	if err := os.Symlink(realTargetDir, symDir); err == nil {
		if err := RenameDirReplaceEmpty(symDir+string(os.PathSeparator), filepath.Join(dir, "out")); !IsNotDir(err) {
			t.Fatalf("RenameDirReplaceEmpty(symDir/, out) = %v, want IsNotDir", err)
		}
		if err := RenameDirReplaceEmpty(validStageDir, symDir+string(os.PathSeparator)); !IsNotDir(err) {
			t.Fatalf("RenameDirReplaceEmpty(validStageDir, symDir/) = %v, want IsNotDir", err)
		}
		if info, _, err := LstatWithIdentity(realTargetDir); err != nil || !info.IsDir() {
			t.Fatalf("realTargetDir removed through symlink: (%v, %v)", info, err)
		}
		if lInfo, _, err := LstatWithIdentity(symDir); err != nil || lInfo.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symDir altered: (%v, %v)", lInfo, err)
		}

		// POSIX resolves sym-ab before ".." so "sym-ab/../target" refers to a/target rather
		// than dir/target; Win32 lexically collapses ".." before following symlinks.
		if runtime.GOOS != "windows" {
			dirAB := filepath.Join(dir, "a", "b")
			stagedATarget := filepath.Join(dir, "a", "target")
			rootTarget := filepath.Join(dir, "target")
			if err := EnsureDir(dirAB, SharedPerm{}); err != nil {
				t.Fatal(err)
			}
			if err := EnsureDir(stagedATarget, SharedPerm{}); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(stagedATarget, "moved.txt"), []byte("ok"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := EnsureDir(rootTarget, SharedPerm{}); err != nil {
				t.Fatal(err)
			}
			symAB := filepath.Join(dir, "sym-ab")
			if err := os.Symlink(dirAB, symAB); err != nil {
				t.Fatal(err)
			}
			viaSymParent := symAB + string(os.PathSeparator) + ".." + string(os.PathSeparator) + "target"
			if err := RenameDirReplaceEmpty(viaSymParent, rootTarget); err != nil {
				t.Fatalf("RenameDirReplaceEmpty(sym/../target, target): %v", err)
			}
			if _, gotMoved, err := ReadRegular(filepath.Join(rootTarget, "moved.txt")); err != nil || string(gotMoved) != "ok" {
				t.Fatalf("ReadRegular(target/moved.txt) = (%q, %v), want \"ok\"", gotMoved, err)
			}
		}

		// RenameReplace self-move on a directory symlink succeeds as a no-op without disturbing the symlink or target directory.
		if err := RenameReplace(symDir, symDir); err != nil {
			t.Fatalf("RenameReplace(symDir, symDir): %v", err)
		}
		if lInfo, _, err := LstatWithIdentity(symDir); err != nil || lInfo.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symDir altered after RenameReplace self-move: (%v, %v)", lInfo, err)
		}
	}

	// RenameReplace self-move on a read-only (0o444) regular file preserves read-only mode bits.
	roSelf := filepath.Join(dir, "ro-self.bin")
	if err := WriteFileNoFollow(roSelf, []byte("immutable"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := RenameReplace(roSelf, roSelf); err != nil {
		t.Fatalf("RenameReplace(roSelf, roSelf): %v", err)
	}
	if roInfo, _, err := LstatWithIdentity(roSelf); err != nil || roInfo.Mode()&0o200 != 0 {
		t.Fatalf("roSelf lost read-only mode after RenameReplace self-move: mode=%v err=%v", roInfo.Mode(), err)
	}
}

func TestReplaceWithBackupSwapStateMachine(t *testing.T) {
	t.Parallel()

	initErr := errors.New("initial access denied")
	swapFail := errors.New("swap move failed")
	restoreFail := errors.New("restore backup failed")

	// 1. Read-only regular clear + immediate MoveReplace success does not enter symlink swap.
	cleared := false
	restoredRO := false
	err := ReplaceWithBackupSwap(BackupSwapOps{
		InitialErr:         initErr,
		DstReadOnlyRegular: true,
		ClearDstReadOnly:   func() error { cleared = true; return nil },
		RestoreDstReadOnly: func() { restoredRO = true },
		MoveReplace:        func() error { return nil },
	})
	if err != nil || !cleared || restoredRO {
		t.Fatalf("RO clear + replace = %v, cleared=%v, restoredRO=%v", err, cleared, restoredRO)
	}

	// 2. Backup collision retries, then MoveReplace succeeds and removes backup.
	collisions := 0
	var backedUp, removed string
	err = ReplaceWithBackupSwap(BackupSwapOps{
		InitialErr:       initErr,
		NeedsSymlinkSwap: func() bool { return true },
		BackupDst: func(bak string) error {
			if collisions == 0 {
				collisions++
				return os.ErrExist
			}
			backedUp = bak
			return nil
		},
		IsBackupCollision: func(e error) bool { return errors.Is(e, os.ErrExist) },
		MoveReplace:       func() error { return nil },
		RemoveBackup:      func(bak string) { removed = bak },
		RestoreBackup:     func(string) error { return nil },
	})
	if err != nil || collisions != 1 || backedUp == "" || removed != backedUp {
		t.Fatalf("symlink swap success = %v, collisions=%d, backedUp=%q, removed=%q", err, collisions, backedUp, removed)
	}

	// 3. Swap fails, RestoreBackup succeeds -> restores RO and returns swapFail (NOT ErrDestinationDisplaced).
	restoredRO = false
	restoredBak := false
	err = ReplaceWithBackupSwap(BackupSwapOps{
		InitialErr:         initErr,
		DstReadOnlyRegular: true,
		ClearDstReadOnly:   func() error { return nil },
		RestoreDstReadOnly: func() { restoredRO = true },
		NeedsSymlinkSwap:   func() bool { return true },
		BackupDst:          func(string) error { return nil },
		MoveReplace:        func() error { return swapFail },
		RestoreBackup:      func(string) error { restoredBak = true; return nil },
	})
	if !errors.Is(err, swapFail) || errors.Is(err, ErrDestinationDisplaced) || !restoredBak || !restoredRO {
		t.Fatalf("clean backup restore = %v, restoredBak=%v, restoredRO=%v", err, restoredBak, restoredRO)
	}

	// 4. Swap fails AND RestoreBackup fails -> returns ErrDestinationDisplaced unwrapping both causes.
	err = ReplaceWithBackupSwap(BackupSwapOps{
		InitialErr:       initErr,
		NeedsSymlinkSwap: func() bool { return true },
		BackupDst:        func(string) error { return nil },
		MoveReplace:      func() error { return swapFail },
		RestoreBackup:    func(string) error { return restoreFail },
	})
	if !errors.Is(err, ErrDestinationDisplaced) || !errors.Is(err, swapFail) || !errors.Is(err, restoreFail) {
		t.Fatalf("double fault = %v, want ErrDestinationDisplaced + swapFail + restoreFail", err)
	}
}
