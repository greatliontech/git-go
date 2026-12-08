package host

import (
	"os"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/lockfile"
)

// PIDLockIdentity returns the current OS process ID and a single-token
// hostname suitable for [lockfile.PIDLockOptions] (defaulting to "localhost"
// when the host reports an empty hostname).
func PIDLockIdentity() (pid int, hostname string) {
	pid = os.Getpid()
	return pid, normalizeHostnameToken(func() (string, error) { return os.Hostname() })
}

func normalizeHostnameToken(lookup func() (string, error)) string {
	h, err := lookup()
	if err != nil {
		return "localhost"
	}
	fields := strings.Fields(h)
	if len(fields) == 0 {
		return "localhost"
	}
	return fields[0]
}

// PIDLockOptions constructs [lockfile.PIDLockOptions] populated from the
// ambient OS process ID, hostname, [lockfile.DefaultPIDAlive] liveness probe,
// and [time.Now] clock. Callers running in isolated mode without ambient host
// probing should construct [lockfile.PIDLockOptions] explicitly or via
// [Environment.PIDLockOptions].
func PIDLockOptions() lockfile.PIDLockOptions {
	pid, host := PIDLockIdentity()
	return lockfile.PIDLockOptions{
		PID:                pid,
		Hostname:           host,
		BreakStaleLocalPID: true,
		IsProcessAlive:     lockfile.DefaultPIDAlive,
		Now:                time.Now,
	}
}
