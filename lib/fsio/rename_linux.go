//go:build linux

package fsio

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func tryKernelRenameExclusive(oldpath, newpath string) (bool, error) {
	err := unix.Renameat2(unix.AT_FDCWD, oldpath, unix.AT_FDCWD, newpath, unix.RENAME_NOREPLACE)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) {
		return false, nil
	}
	if errors.Is(err, unix.EEXIST) {
		return true, &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: os.ErrExist}
	}
	return true, &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
}
