//go:build !unix

package gitdir

import (
	"errors"
	"os"
)

func testErrEXDEV() error { return errors.ErrUnsupported }
func testErrEPERM() error { return os.ErrPermission }
func testErrEIO() error   { return errors.New("simulated i/o error") }
