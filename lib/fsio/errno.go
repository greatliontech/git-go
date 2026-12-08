package fsio

import (
	"errors"
	"os"
)

// IsNotDir reports whether err indicates that a path component or target is not
// a directory (ENOTDIR on Unix, ERROR_DIRECTORY on Windows, or [NotDirError]).
func IsNotDir(err error) bool {
	if err == nil {
		return false
	}
	return platformIsNotDir(err)
}

// IsMissingOrNotDir reports whether err indicates an absent path or a
// non-directory path component ([os.ErrNotExist] or [IsNotDir]).
func IsMissingOrNotDir(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, os.ErrNotExist) || platformIsNotDir(err)
}

// IsSymlinkLoop reports whether err indicates a symbolic-link resolution cycle
// (ELOOP on Unix, ERROR_CANT_RESOLVE_FILENAME on Windows, or [SymlinkLoopError]).
func IsSymlinkLoop(err error) bool {
	if err == nil {
		return false
	}
	return platformIsSymlinkLoop(err)
}

// IsTooManyLinks reports whether err indicates excessive hardlinks or OS-level
// O_NOFOLLOW symlink rejection (EMLINK on Unix, ERROR_TOO_MANY_LINKS on Windows).
func IsTooManyLinks(err error) bool {
	if err == nil {
		return false
	}
	return platformIsTooManyLinks(err)
}

// IsDirNotEmpty reports whether err indicates a non-empty directory (ENOTEMPTY
// on Unix, ERROR_DIR_NOT_EMPTY on Windows, or [DirNotEmptyError]).
func IsDirNotEmpty(err error) bool {
	if err == nil {
		return false
	}
	return platformIsDirNotEmpty(err)
}

// IsBusy reports whether err indicates an in-use or locked file/directory
// (EBUSY/ETXTBSY on Unix, sharing/lock violation or ERROR_BUSY on Windows).
func IsBusy(err error) bool {
	if err == nil {
		return false
	}
	return platformIsBusy(err)
}

// IsBrokenPipe reports whether err indicates writing to a pipe or socket whose
// reading end is closed (EPIPE on Unix, ERROR_BROKEN_PIPE or ERROR_NO_DATA on Windows).
func IsBrokenPipe(err error) bool {
	if err == nil {
		return false
	}
	return platformIsBrokenPipe(err)
}

// IsHardLinkFallback reports whether err indicates that creating a hardlink is
// unavailable across the source and destination (cross-device link, link-count
// limit, permission/capability refusal, or filesystem lack of hardlink support)
// so callers with copy or rename fallback enabled may fall back cleanly.
func IsHardLinkFallback(err error) bool {
	if err == nil {
		return false
	}
	return platformIsHardLinkFallback(err)
}

// IsNameTooLong reports whether err indicates that a path or path component
// exceeds filesystem length limits (ENAMETOOLONG on Unix,
// ERROR_FILENAME_EXCED_RANGE or ERROR_BAD_PATHNAME on Windows, or
// [NameTooLongError]).
func IsNameTooLong(err error) bool {
	if err == nil {
		return false
	}
	return platformIsNameTooLong(err)
}

// IsCrossDevice reports whether err indicates an operation attempted across
// distinct filesystem mounts or volumes (EXDEV on Unix, ERROR_NOT_SAME_DEVICE
// on Windows, or [CrossDeviceError]).
func IsCrossDevice(err error) bool {
	if err == nil {
		return false
	}
	return platformIsCrossDevice(err)
}

// NotDirError constructs an [*os.PathError] whose underlying error matches [IsNotDir].
func NotDirError(op, path string) error {
	return &os.PathError{Op: op, Path: path, Err: platformNotDirErr()}
}

// DirNotEmptyError constructs an [*os.PathError] whose underlying error matches [IsDirNotEmpty].
func DirNotEmptyError(op, path string) error {
	return &os.PathError{Op: op, Path: path, Err: platformDirNotEmptyErr()}
}

// SymlinkLoopError constructs an [*os.PathError] whose underlying error matches [IsSymlinkLoop].
func SymlinkLoopError(op, path string) error {
	return &os.PathError{Op: op, Path: path, Err: platformSymlinkLoopErr()}
}

// NameTooLongError constructs an [*os.PathError] whose underlying error matches [IsNameTooLong].
func NameTooLongError(op, path string) error {
	return &os.PathError{Op: op, Path: path, Err: platformNameTooLongErr()}
}

// CrossDeviceError constructs an [*os.LinkError] whose underlying error matches [IsCrossDevice].
func CrossDeviceError(op, oldpath, newpath string) error {
	return &os.LinkError{Op: op, Old: oldpath, New: newpath, Err: platformCrossDeviceErr()}
}

// RemoveEmptyDir removes path if and only if path is an empty directory,
// failing without unlinking regular files, symbolic links, or non-empty directories.
func RemoveEmptyDir(path string) error {
	if path == "" {
		return &os.PathError{Op: "rmdir", Path: path, Err: os.ErrInvalid}
	}
	return platformRemoveEmptyDir(path)
}

// MakeFIFO creates a named pipe (FIFO) at path on Unix platforms, returning an
// error matching [errors.ErrUnsupported] on platforms without POSIX FIFOs.
func MakeFIFO(path string, mode os.FileMode) error {
	if path == "" {
		return &os.PathError{Op: "mkfifo", Path: path, Err: os.ErrInvalid}
	}
	return platformMakeFIFO(path, mode)
}
