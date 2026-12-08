//go:build unix

package fsio

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func isIgnorableReadOnlySyncErr(err error) bool {
	return errors.Is(err, unix.EINVAL) ||
		errors.Is(err, unix.EBADF) ||
		errors.Is(err, unix.ENOTSUP) ||
		errors.Is(err, unix.EOPNOTSUPP) ||
		errors.Is(err, errors.ErrUnsupported)
}

func openAndSyncRegular(path string, noFollow bool) error {
	flags := unix.O_RDONLY | unix.O_NONBLOCK | unix.O_CLOEXEC
	if noFollow {
		flags |= unix.O_NOFOLLOW
	}
	fd, err := unix.Open(path, flags, 0)
	if err != nil {
		return &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)

	info, stErr := f.Stat()
	if stErr != nil {
		_ = f.Close()
		return stErr
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		if info.IsDir() {
			return &os.PathError{Op: "sync", Path: path, Err: unix.EISDIR}
		}
		return &os.PathError{Op: "sync", Path: path, Err: os.ErrInvalid}
	}
	sErr := f.Sync()
	if isIgnorableReadOnlySyncErr(sErr) {
		sErr = nil
	}
	cErr := f.Close()
	return errors.Join(sErr, cErr)
}

// SyncDirFD flushes directory entry changes on dirFD to persistent storage
// (using F_FULLFSYNC with fsync fallback on Darwin), ignoring
// EINVAL/EBADF/ENOTSUP/EOPNOTSUPP on filesystems that do not support directory
// fsync.
func SyncDirFD(dirFD int) error {
	if err := syncRawFD(dirFD); err != nil &&
		!errors.Is(err, unix.EINVAL) &&
		!errors.Is(err, unix.EBADF) &&
		!errors.Is(err, unix.ENOTSUP) &&
		!errors.Is(err, unix.EOPNOTSUPP) {
		return err
	}
	return nil
}

func platformSyncDir(dir string) error {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return &os.PathError{Op: "open", Path: dir, Err: err}
	}
	syncErr := SyncDirFD(fd)
	closeErr := unix.Close(fd)
	return errors.Join(syncErr, closeErr)
}
