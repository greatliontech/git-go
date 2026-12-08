//go:build unix

package fsio

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

func platformRenameReplace(oldpath, newpath string) error {
	return os.Rename(oldpath, newpath)
}

func platformRenameExclusive(oldpath, newpath string) error {
	if oldpath == "" || newpath == "" {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: unix.ENOENT}
	}
	if supported, err := tryKernelRenameExclusive(oldpath, newpath); supported {
		return err
	}
	return fallbackRenameExclusive(oldpath, newpath)
}

func fallbackRenameExclusive(oldpath, newpath string) error {
	oldpath = trimTrailingSeparators(oldpath)
	newpath = trimTrailingSeparators(newpath)
	if oldpath == "" || newpath == "" {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: unix.ENOENT}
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
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: unix.EBUSY}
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
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: unix.ENOENT}
	}
	srcInfo, _, err := platformLstatWithIdentity(oldpath)
	if err != nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	if srcInfo.Mode()&os.ModeSymlink != 0 || !srcInfo.IsDir() {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: unix.ENOTDIR}
	}
	if err := unix.Rename(oldpath, newpath); err != nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	return nil
}
