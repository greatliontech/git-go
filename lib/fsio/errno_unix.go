//go:build unix

package fsio

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func platformIsNotDir(err error) bool {
	return errors.Is(err, unix.ENOTDIR)
}

func platformIsSymlinkLoop(err error) bool {
	return errors.Is(err, unix.ELOOP)
}

func platformIsTooManyLinks(err error) bool {
	return errors.Is(err, unix.EMLINK)
}

func platformIsDirNotEmpty(err error) bool {
	return errors.Is(err, unix.ENOTEMPTY)
}

func platformIsBusy(err error) bool {
	return errors.Is(err, unix.EBUSY) || errors.Is(err, unix.ETXTBSY)
}

func platformIsBrokenPipe(err error) bool {
	return errors.Is(err, unix.EPIPE)
}

func platformIsHardLinkFallback(err error) bool {
	return errors.Is(err, unix.EXDEV) ||
		errors.Is(err, unix.EPERM) ||
		errors.Is(err, unix.EACCES) ||
		errors.Is(err, unix.EOPNOTSUPP) ||
		errors.Is(err, unix.ENOTSUP) ||
		errors.Is(err, unix.EMLINK) ||
		errors.Is(err, unix.ENOSYS) ||
		errors.Is(err, unix.EROFS) ||
		errors.Is(err, unix.EINVAL) ||
		errors.Is(err, os.ErrPermission) ||
		errors.Is(err, errors.ErrUnsupported)
}

func platformIsNameTooLong(err error) bool {
	return errors.Is(err, unix.ENAMETOOLONG)
}

func platformIsCrossDevice(err error) bool {
	return errors.Is(err, unix.EXDEV)
}

func platformNotDirErr() error      { return unix.ENOTDIR }
func platformDirNotEmptyErr() error { return unix.ENOTEMPTY }
func platformSymlinkLoopErr() error { return unix.ELOOP }
func platformNameTooLongErr() error { return unix.ENAMETOOLONG }
func platformCrossDeviceErr() error { return unix.EXDEV }

func platformRemoveEmptyDir(path string) error {
	if err := unix.Rmdir(path); err != nil {
		return &os.PathError{Op: "rmdir", Path: path, Err: err}
	}
	return nil
}

func platformMakeFIFO(path string, mode os.FileMode) error {
	if err := unix.Mkfifo(path, uint32(mode&0o777)); err != nil {
		return &os.PathError{Op: "mkfifo", Path: path, Err: err}
	}
	return nil
}
