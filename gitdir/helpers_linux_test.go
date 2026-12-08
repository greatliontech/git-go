//go:build linux

package gitdir_test

import (
	"errors"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

func watchDeletedNamesInDir(t *testing.T, dir string, fn func()) ([]string, bool) {
	t.Helper()
	inFD, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		t.Fatalf("InotifyInit1: %v", err)
	}
	defer func() { _ = unix.Close(inFD) }()
	if _, err := unix.InotifyAddWatch(inFD, dir, unix.IN_DELETE); err != nil {
		t.Fatalf("InotifyAddWatch: %v", err)
	}

	fn()

	var deletedNames []string
	var buf [4096]byte
	for {
		n, rErr := unix.Read(inFD, buf[:])
		if rErr != nil {
			if errors.Is(rErr, unix.EAGAIN) {
				break
			}
			t.Fatalf("inotify Read: %v", rErr)
		}
		if n <= 0 {
			break
		}
		offset := 0
		for offset+unix.SizeofInotifyEvent <= n {
			ev := (*unix.InotifyEvent)(unsafe.Pointer(&buf[offset]))
			nameStart := offset + unix.SizeofInotifyEvent
			nameEnd := nameStart + int(ev.Len)
			if nameEnd > n {
				break
			}
			name := strings.TrimRight(string(buf[nameStart:nameEnd]), "\x00")
			if name != "" {
				deletedNames = append(deletedNames, name)
			}
			offset = nameEnd
		}
	}
	return deletedNames, true
}
