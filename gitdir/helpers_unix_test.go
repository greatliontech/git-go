//go:build unix

package gitdir

import "golang.org/x/sys/unix"

func testErrEXDEV() error { return unix.EXDEV }
func testErrEPERM() error { return unix.EPERM }
func testErrEIO() error   { return unix.EIO }
