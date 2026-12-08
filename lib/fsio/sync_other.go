//go:build unix && !linux && !darwin

package fsio

import (
	"errors"

	"golang.org/x/sys/unix"
)

func syncRawFD(fd int) error {
	for {
		err := unix.Fsync(fd)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}
