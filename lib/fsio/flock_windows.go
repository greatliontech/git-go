//go:build windows

package fsio

import (
	"os"

	"golang.org/x/sys/windows"
)

// Lock 1 sentinel byte at math.MaxInt64 so mandatory Win32 byte-range locking
// coordinates LockFileShared and LockFileExclusive without blocking normal
// reads or writes on [0, size).
func windowsSentinelOverlapped() *windows.Overlapped {
	return &windows.Overlapped{
		Offset:     0xffffffff,
		OffsetHigh: 0x7fffffff,
	}
}

func platformLockFile(f *os.File, exclusive bool) error {
	var flags uint32
	if exclusive {
		flags = windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	ol := windowsSentinelOverlapped()
	if err := windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, ol); err != nil {
		return &os.PathError{Op: "lockfileex", Path: f.Name(), Err: err}
	}
	return nil
}

func platformUnlockFile(f *os.File) error {
	ol := windowsSentinelOverlapped()
	if err := windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, ol); err != nil {
		return &os.PathError{Op: "unlockfileex", Path: f.Name(), Err: err}
	}
	return nil
}
