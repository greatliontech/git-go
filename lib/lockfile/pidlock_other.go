//go:build !unix && !windows

package lockfile

func platformPIDAlive(pid int) bool {
	return pid > 0
}
