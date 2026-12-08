//go:build !unix && !windows

package fsio

import (
	"errors"
	"os"
	"syscall"
	"time"
)

func platformRenameReplace(oldpath, newpath string) error {
	return os.Rename(oldpath, newpath)
}

func platformRenameExclusive(oldpath, newpath string) error {
	if oldpath == "" || newpath == "" {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.ENOENT}
	}
	if _, err := os.Lstat(newpath); err == nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: os.ErrExist}
	} else if !errors.Is(err, os.ErrNotExist) {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	guardPath := newpath + ".excl.lock"
	var guardFile *os.File
	var guardErr error
	for range 50 {
		guardFile, guardErr = OpenExclNoFollow(guardPath, 0o600)
		if guardErr == nil || !errors.Is(guardErr, os.ErrExist) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if guardErr != nil {
		if errors.Is(guardErr, os.ErrExist) {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EBUSY}
		}
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: guardErr}
	}
	guardID, _, _ := IdentityAndModeOfFile(guardFile)
	defer func() { _ = UnlinkOwnedOpenFile(guardPath, guardFile, guardID) }()

	if _, err := os.Lstat(newpath); err == nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: os.ErrExist}
	} else if !errors.Is(err, os.ErrNotExist) {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	return os.Rename(oldpath, newpath)
}

func platformRenameDirReplaceEmpty(oldpath, newpath string) error {
	if oldpath == "" || newpath == "" {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.ENOENT}
	}
	srcInfo, srcID, err := platformLstatWithIdentity(oldpath)
	if err != nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	if srcInfo.Mode()&os.ModeSymlink != 0 || !srcInfo.IsDir() {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.ENOTDIR}
	}
	if dstInfo, dstID, dErr := platformLstatWithIdentity(newpath); dErr == nil {
		if dstInfo.Mode()&os.ModeSymlink != 0 || !dstInfo.IsDir() {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.ENOTDIR}
		}
		if srcID.Valid() && dstID.Valid() {
			if srcID.SameAs(dstID) {
				return nil
			}
		} else if oldpath == newpath {
			return nil
		}
		entries, rErr := os.ReadDir(newpath)
		if rErr != nil {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: rErr}
		}
		if len(entries) > 0 {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.ENOTEMPTY}
		}
		if rmErr := platformRemoveEmptyDir(newpath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: rmErr}
		}
	}
	return platformRenameExclusive(oldpath, newpath)
}
