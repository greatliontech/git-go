//go:build windows

package lockfile

import (
	"errors"
	"math"

	"golang.org/x/sys/windows"
)

const winStillActiveExitCode = 259

func platformPIDAlive(pid int) bool {
	if pid <= 0 || int64(pid) > math.MaxUint32 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return errors.Is(err, windows.ERROR_ACCESS_DENIED)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var exitCode uint32
	if err := windows.GetExitCodeProcess(h, &exitCode); err != nil {
		return true
	}
	return exitCode == winStillActiveExitCode
}
