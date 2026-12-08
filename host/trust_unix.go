//go:build unix

package host

import "golang.org/x/sys/unix"

var hostPathOwnedByCurrentUser func(Environment, string) (bool, error)

func hostFileOwnerUID(path string) (uint32, bool, error) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return 0, false, nil
	}
	return st.Uid, true, nil
}
