//go:build unix

package host

import (
	"errors"

	"golang.org/x/sys/unix"
)

func isTextFileBusy(err error) bool {
	return errors.Is(err, unix.ETXTBSY)
}
