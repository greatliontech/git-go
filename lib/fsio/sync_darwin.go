//go:build darwin

package fsio

import (
	"errors"

	"golang.org/x/sys/unix"
)

func syncRawFD(fd int) error {
	for {
		_, err := unix.FcntlInt(uintptr(fd), unix.F_FULLFSYNC, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil && (errors.Is(err, unix.ENOTSUP) ||
			errors.Is(err, unix.EOPNOTSUPP) ||
			errors.Is(err, unix.EINVAL) ||
			errors.Is(err, unix.ENOTTY) ||
			errors.Is(err, unix.ENOSYS)) {
			for {
				fErr := unix.Fsync(fd)
				if !errors.Is(fErr, unix.EINTR) {
					return fErr
				}
			}
		}
		return err
	}
}
