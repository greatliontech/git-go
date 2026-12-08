//go:build windows

package fsio

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

func platformIsNotDir(err error) bool {
	// Do not match syscall.ENOTDIR on Windows: Go's syscall package aliases
	// ENOTDIR to ERROR_PATH_NOT_FOUND (errno 3), which also reports ordinary
	// missing parent directories. Non-directory obstructions are translated to
	// windows.ERROR_DIRECTORY (errno 267).
	return errors.Is(err, windows.ERROR_DIRECTORY)
}

func platformIsSymlinkLoop(err error) bool {
	return errors.Is(err, windows.ERROR_CANT_RESOLVE_FILENAME) || errors.Is(err, syscall.ELOOP)
}

func platformIsTooManyLinks(err error) bool {
	return errors.Is(err, windows.ERROR_TOO_MANY_LINKS) || errors.Is(err, syscall.EMLINK)
}

func platformIsDirNotEmpty(err error) bool {
	return errors.Is(err, windows.ERROR_DIR_NOT_EMPTY) || errors.Is(err, syscall.ENOTEMPTY)
}

func platformIsBusy(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION) ||
		errors.Is(err, windows.ERROR_BUSY) ||
		errors.Is(err, syscall.EBUSY)
}

func platformIsBrokenPipe(err error) bool {
	return errors.Is(err, windows.ERROR_BROKEN_PIPE) ||
		errors.Is(err, windows.ERROR_NO_DATA) ||
		errors.Is(err, syscall.EPIPE)
}

func platformIsHardLinkFallback(err error) bool {
	return errors.Is(err, windows.ERROR_NOT_SAME_DEVICE) ||
		errors.Is(err, syscall.EXDEV) ||
		errors.Is(err, windows.ERROR_ACCESS_DENIED) ||
		errors.Is(err, os.ErrPermission) ||
		errors.Is(err, syscall.EPERM) ||
		errors.Is(err, syscall.EACCES) ||
		errors.Is(err, windows.ERROR_TOO_MANY_LINKS) ||
		errors.Is(err, syscall.EMLINK) ||
		errors.Is(err, windows.ERROR_INVALID_FUNCTION) ||
		errors.Is(err, windows.ERROR_NOT_SUPPORTED) ||
		errors.Is(err, syscall.EINVAL) ||
		errors.Is(err, errors.ErrUnsupported)
}

func platformIsNameTooLong(err error) bool {
	return errors.Is(err, windows.ERROR_FILENAME_EXCED_RANGE) ||
		errors.Is(err, windows.ERROR_BAD_PATHNAME) ||
		errors.Is(err, syscall.ENAMETOOLONG)
}

func platformIsCrossDevice(err error) bool {
	return errors.Is(err, windows.ERROR_NOT_SAME_DEVICE) || errors.Is(err, syscall.EXDEV)
}

func platformNotDirErr() error      { return windows.ERROR_DIRECTORY }
func platformDirNotEmptyErr() error { return windows.ERROR_DIR_NOT_EMPTY }
func platformSymlinkLoopErr() error { return windows.ERROR_CANT_RESOLVE_FILENAME }
func platformNameTooLongErr() error { return windows.ERROR_FILENAME_EXCED_RANGE }
func platformCrossDeviceErr() error { return windows.ERROR_NOT_SAME_DEVICE }

func platformRemoveEmptyDir(path string) error {
	p, err := windows.UTF16PtrFromString(winLongPath(path))
	if err != nil {
		return disambiguateWinPathNotFound("rmdir", path, err)
	}
	err = windows.RemoveDirectory(p)
	if err == nil {
		return nil
	}
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		if info, _, stErr := statPathWithIdentity(path, true); stErr == nil &&
			info.Mode()&os.ModeSymlink == 0 && info.IsDir() && info.Mode()&0o200 == 0 {
			if chErr := platformChmodDir(path, 0o700); chErr == nil {
				if retryErr := windows.RemoveDirectory(p); retryErr == nil {
					return nil
				}
			}
		}
	}
	return disambiguateWinPathNotFound("rmdir", path, err)
}

func platformMakeFIFO(path string, _ os.FileMode) error {
	return &os.PathError{Op: "mkfifo", Path: path, Err: errors.ErrUnsupported}
}
