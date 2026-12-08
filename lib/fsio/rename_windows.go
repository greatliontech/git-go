//go:build windows

package fsio

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/windows"
)

func moveFileReplaceRaw(oldpath, newpath string) error {
	oldp, err := windows.UTF16PtrFromString(winLongPath(oldpath))
	if err != nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	newp, err := windows.UTF16PtrFromString(winLongPath(newpath))
	if err != nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	if err := windows.MoveFileEx(oldp, newp, windows.MOVEFILE_REPLACE_EXISTING); err != nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	return nil
}

func platformRenameReplace(oldpath, newpath string) error {
	if oldpath == "" || newpath == "" {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.ENOENT}
	}
	err := moveFileReplaceRaw(oldpath, newpath)
	if err == nil || !errors.Is(err, os.ErrPermission) {
		return err
	}
	dstInfo, dstID, stErr := statPathWithIdentity(newpath, true)
	if stErr != nil || (dstInfo.Mode()&os.ModeSymlink == 0 && dstInfo.IsDir()) {
		return err
	}
	srcInfo, srcID, srcErr := statPathWithIdentity(oldpath, true)
	if srcErr != nil || (srcInfo.Mode()&os.ModeSymlink == 0 && srcInfo.IsDir()) {
		return err
	}
	if srcID.Valid() && dstID.Valid() {
		if srcID.SameAs(dstID) {
			return nil
		}
	} else if oldpath == newpath {
		return nil
	}
	parentDir := filepath.Dir(newpath)
	return ReplaceWithBackupSwap(BackupSwapOps{
		InitialErr:         err,
		DstReadOnlyRegular: dstInfo.Mode().IsRegular() && dstInfo.Mode()&0o200 == 0 && dstID.Valid(),
		ClearDstReadOnly: func() error {
			return setPathReadOnlyNoFollow(newpath, dstID, false)
		},
		RestoreDstReadOnly: func() {
			_ = setPathReadOnlyNoFollow(newpath, dstID, true)
		},
		NeedsSymlinkSwap: func() bool {
			return srcInfo.Mode()&os.ModeSymlink != 0 || dstInfo.Mode()&os.ModeSymlink != 0
		},
		MoveReplace: func() error {
			return moveFileReplaceRaw(oldpath, newpath)
		},
		BackupDst: func(bakName string) error {
			return platformRenameExclusive(newpath, filepath.Join(parentDir, bakName))
		},
		IsBackupCollision: func(bErr error) bool {
			return errors.Is(bErr, os.ErrExist)
		},
		RemoveBackup: func(bakName string) {
			_ = UnlinkOwnedOpenFile(filepath.Join(parentDir, bakName), nil, dstID)
		},
		RestoreBackup: func(bakName string) error {
			return platformRenameExclusive(filepath.Join(parentDir, bakName), newpath)
		},
	})
}

func platformRenameExclusive(oldpath, newpath string) error {
	if oldpath == "" || newpath == "" {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.ENOENT}
	}
	oldp, err := windows.UTF16PtrFromString(winLongPath(oldpath))
	if err != nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	newp, err := windows.UTF16PtrFromString(winLongPath(newpath))
	if err != nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	if err := windows.MoveFileEx(oldp, newp, 0); err != nil {
		if errors.Is(err, windows.ERROR_FILE_EXISTS) || errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: os.ErrExist}
		}
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	return nil
}

func platformRenameDirReplaceEmpty(oldpath, newpath string) error {
	if oldpath == "" || newpath == "" {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.ENOENT}
	}
	srcInfo, srcID, err := statPathWithIdentity(oldpath, true)
	if err != nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	if srcInfo.Mode()&os.ModeSymlink != 0 || !srcInfo.IsDir() {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: windows.ERROR_DIRECTORY}
	}
	if dstInfo, dstID, dErr := statPathWithIdentity(newpath, true); dErr == nil {
		if dstInfo.Mode()&os.ModeSymlink != 0 || !dstInfo.IsDir() {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: windows.ERROR_DIRECTORY}
		}
		if srcID.Valid() && dstID.Valid() {
			if srcID.SameAs(dstID) {
				return nil
			}
		} else if oldpath == newpath {
			return nil
		}
		entries, rErr := os.ReadDir(winLongPath(newpath))
		if rErr != nil {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: rErr}
		}
		if len(entries) > 0 {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: windows.ERROR_DIR_NOT_EMPTY}
		}
		if rmErr := platformRemoveEmptyDir(newpath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: rmErr}
		}
	}
	return platformRenameExclusive(oldpath, newpath)
}
