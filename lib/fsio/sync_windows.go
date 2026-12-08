//go:build windows

package fsio

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

func isIgnorableReadOnlySyncErr(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) ||
		errors.Is(err, windows.ERROR_INVALID_HANDLE) ||
		errors.Is(err, os.ErrPermission) ||
		errors.Is(err, errors.ErrUnsupported)
}

func openAndSyncRegular(path string, noFollow bool) error {
	if path == "" {
		return &os.PathError{Op: "open", Path: path, Err: syscall.ENOENT}
	}
	pathp, err := windows.UTF16PtrFromString(winLongPath(path))
	if err != nil {
		return &os.PathError{Op: "open", Path: path, Err: err}
	}
	shareMode := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	flags := uint32(windows.FILE_FLAG_BACKUP_SEMANTICS)
	if noFollow && !isWinSlash(path[len(path)-1]) {
		flags |= windows.FILE_FLAG_OPEN_REPARSE_POINT
	}
	canSync := true
	h, err := windows.CreateFile(pathp, windows.GENERIC_READ|windows.FILE_APPEND_DATA, shareMode, nil, windows.OPEN_EXISTING, flags, 0)
	if err != nil && (errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_WRITE_PROTECT)) {
		// Win32 FlushFileBuffers requires write access on the handle, which
		// CreateFile denies on read-only regular files (0o444) and directories.
		// Re-open with GENERIC_READ so genuine read-ACL denials and missing or
		// non-regular entries still report their exact error while already
		// immutable read-only regular files succeed cleanly.
		canSync = false
		h, err = windows.CreateFile(pathp, windows.GENERIC_READ, shareMode, nil, windows.OPEN_EXISTING, flags, 0)
	}
	if err != nil {
		return &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(h), path)

	info, stErr := f.Stat()
	if stErr != nil {
		_ = f.Close()
		return stErr
	}
	if noFollow && info.Mode()&os.ModeSymlink != 0 {
		_ = f.Close()
		return &os.PathError{Op: "open", Path: path, Err: os.ErrInvalid}
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		if info.IsDir() {
			return &os.PathError{Op: "sync", Path: path, Err: syscall.EISDIR}
		}
		return &os.PathError{Op: "sync", Path: path, Err: os.ErrInvalid}
	}
	var sErr error
	if canSync {
		sErr = f.Sync()
	}
	cErr := f.Close()
	return errors.Join(sErr, cErr)
}

// SyncDirFD is unsupported on Windows, which does not expose POSIX directory
// descriptors for fsync.
func SyncDirFD(_ int) error {
	return errors.ErrUnsupported
}

func platformSyncDir(_ string) error { return nil }
