package fsio

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"syscall"
)

// RenameReplace atomically renames oldpath onto newpath, replacing an existing
// non-directory destination entry even when newpath carries a read-only
// attribute on Windows.
func RenameReplace(oldpath, newpath string) error {
	trimmedOld, oldHadSep := splitTrailingSeparators(oldpath)
	trimmedNew, newHadSep := splitTrailingSeparators(newpath)
	if oldHadSep || newHadSep {
		if trimmedOld == "" || trimmedNew == "" {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.ENOENT}
		}
		srcInfo, _, sErr := platformLstatWithIdentity(trimmedOld)
		if sErr != nil {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: sErr}
		}
		if srcInfo.Mode()&os.ModeSymlink != 0 || !srcInfo.IsDir() {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: platformNotDirErr()}
		}
		if newHadSep {
			if dstInfo, _, dErr := platformLstatWithIdentity(trimmedNew); dErr == nil && (dstInfo.Mode()&os.ModeSymlink != 0 || !dstInfo.IsDir()) {
				return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: platformNotDirErr()}
			}
		}
	}
	return platformRenameReplace(trimmedOld, trimmedNew)
}

// RenameExclusive moves oldpath to newpath without overwriting an existing
// entry at newpath, failing with an error matching [os.ErrExist] when newpath
// is already occupied.
func RenameExclusive(oldpath, newpath string) error {
	trimmedOld, oldHadSep := splitTrailingSeparators(oldpath)
	trimmedNew, newHadSep := splitTrailingSeparators(newpath)
	if oldHadSep || newHadSep {
		if trimmedOld == "" || trimmedNew == "" {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.ENOENT}
		}
		srcInfo, _, sErr := platformLstatWithIdentity(trimmedOld)
		if sErr != nil {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: sErr}
		}
		if _, _, dErr := platformLstatWithIdentity(trimmedNew); dErr == nil {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: os.ErrExist}
		}
		if srcInfo.Mode()&os.ModeSymlink != 0 || !srcInfo.IsDir() {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: platformNotDirErr()}
		}
	}
	return platformRenameExclusive(trimmedOld, trimmedNew)
}

// RenameDirReplaceEmpty moves directory oldpath to newpath, replacing newpath
// if it is an existing empty directory while failing when oldpath is not a
// non-symlink directory or when newpath is a non-empty directory or
// non-directory entry.
func RenameDirReplaceEmpty(oldpath, newpath string) error {
	return platformRenameDirReplaceEmpty(trimTrailingSeparators(oldpath), trimTrailingSeparators(newpath))
}

type displacedDestinationError struct {
	swapErr    error
	restoreErr error
}

func (e *displacedDestinationError) Error() string {
	if e == nil {
		return string(ErrDestinationDisplaced)
	}
	return fmt.Sprintf("%s: %v (restore failed: %v)", ErrDestinationDisplaced, e.swapErr, e.restoreErr)
}

func (e *displacedDestinationError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrDestinationDisplaced
}

func (e *displacedDestinationError) Unwrap() []error {
	if e == nil {
		return nil
	}
	return []error{e.swapErr, e.restoreErr}
}

// BackupSwapOps parameterizes the multi-step read-only clear and `.tmp_bak_*`
// symlink/reparse-point backup-swap replacement protocol used on platforms
// whose native atomic rename cannot directly replace read-only regular files or
// directory-typed symbolic links.
type BackupSwapOps struct {
	InitialErr         error
	DstReadOnlyRegular bool
	ClearDstReadOnly   func() error
	RestoreDstReadOnly func()
	NeedsSymlinkSwap   func() bool
	MoveReplace        func() error
	BackupDst          func(bakName string) error
	IsBackupCollision  func(err error) bool
	RemoveBackup       func(bakName string)
	RestoreBackup      func(bakName string) error
}

// ReplaceWithBackupSwap executes the fallback replacement state machine after
// an initial direct replace fails with `ops.InitialErr`, returning an error
// matching [ErrDestinationDisplaced] (unwrapping both the swap failure and the
// backup-restore failure) if the existing destination entry was moved aside to
// a `.tmp_bak_*` sibling and restoring it onto the destination path also fails.
func ReplaceWithBackupSwap(ops BackupSwapOps) error {
	err := ops.InitialErr
	clearedRO := false
	restoreRO := func() {
		if clearedRO && ops.RestoreDstReadOnly != nil {
			ops.RestoreDstReadOnly()
		}
	}

	if ops.DstReadOnlyRegular && ops.ClearDstReadOnly != nil {
		if chErr := ops.ClearDstReadOnly(); chErr == nil {
			clearedRO = true
			retryErr := ops.MoveReplace()
			if retryErr == nil {
				return nil
			}
			err = retryErr
		}
	}

	if ops.NeedsSymlinkSwap != nil && ops.NeedsSymlinkSwap() {
		for range 64 {
			var rnd [8]byte
			if _, randErr := rand.Read(rnd[:]); randErr != nil {
				break
			}
			bakName := ".tmp_bak_" + hex.EncodeToString(rnd[:])
			bErr := ops.BackupDst(bakName)
			if bErr != nil {
				if ops.IsBackupCollision != nil && ops.IsBackupCollision(bErr) {
					continue
				}
				break
			}
			swapErr := ops.MoveReplace()
			if swapErr == nil {
				if ops.RemoveBackup != nil {
					ops.RemoveBackup(bakName)
				}
				return nil
			}
			if restErr := ops.RestoreBackup(bakName); restErr != nil {
				return &displacedDestinationError{
					swapErr:    swapErr,
					restoreErr: restErr,
				}
			}
			restoreRO()
			return swapErr
		}
	}

	restoreRO()
	return err
}
