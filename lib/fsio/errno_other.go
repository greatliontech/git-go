//go:build !unix && !windows

package fsio

import (
	"errors"
	"os"
	"syscall"
)

func platformIsNotDir(err error) bool {
	return errors.Is(err, syscall.ENOTDIR)
}

func platformIsSymlinkLoop(err error) bool {
	return errors.Is(err, syscall.ELOOP)
}

func platformIsTooManyLinks(err error) bool {
	return errors.Is(err, syscall.EMLINK)
}

func platformIsDirNotEmpty(err error) bool {
	return errors.Is(err, syscall.ENOTEMPTY)
}

func platformIsBusy(err error) bool {
	return errors.Is(err, syscall.EBUSY)
}

func platformIsBrokenPipe(err error) bool {
	return errors.Is(err, syscall.EPIPE)
}

func platformIsHardLinkFallback(err error) bool {
	return errors.Is(err, syscall.EXDEV) ||
		errors.Is(err, syscall.EPERM) ||
		errors.Is(err, syscall.EACCES) ||
		errors.Is(err, syscall.EMLINK) ||
		errors.Is(err, syscall.ENOSYS) ||
		errors.Is(err, syscall.EINVAL) ||
		errors.Is(err, os.ErrPermission) ||
		errors.Is(err, errors.ErrUnsupported)
}

func platformIsNameTooLong(err error) bool {
	return errors.Is(err, syscall.ENAMETOOLONG)
}

func platformIsCrossDevice(err error) bool {
	return errors.Is(err, syscall.EXDEV)
}

func platformNotDirErr() error      { return syscall.ENOTDIR }
func platformDirNotEmptyErr() error { return syscall.ENOTEMPTY }
func platformSymlinkLoopErr() error { return syscall.ELOOP }
func platformNameTooLongErr() error { return syscall.ENAMETOOLONG }
func platformCrossDeviceErr() error { return syscall.EXDEV }

func platformRemoveEmptyDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return NotDirError("rmdir", path)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return DirNotEmptyError("rmdir", path)
	}
	return os.Remove(path)
}

func platformMakeFIFO(path string, _ os.FileMode) error {
	return &os.PathError{Op: "mkfifo", Path: path, Err: errors.ErrUnsupported}
}
