//go:build !unix && !windows

package fsio

import (
	"errors"
	"os"
)

func platformLockFile(f *os.File, _ bool) error {
	return &os.PathError{Op: "flock", Path: f.Name(), Err: errors.ErrUnsupported}
}

func platformUnlockFile(f *os.File) error {
	return &os.PathError{Op: "flock", Path: f.Name(), Err: errors.ErrUnsupported}
}
