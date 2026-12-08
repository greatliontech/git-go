//go:build windows

package fsio

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestWindowsOpenExclNoFollowAndPathHardLinkCount(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	base := filepath.Join(dir, "base.txt")
	if err := os.WriteFile(base, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	peer := filepath.Join(dir, "peer.txt")
	if err := os.Link(base, peer); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(base)
	if err != nil {
		t.Fatal(err)
	}
	if got := PathHardLinkCount(base, st); got < 2 {
		t.Fatalf("PathHardLinkCount(hardlinked) = %d, want >= 2", got)
	}

	dangling := filepath.Join(dir, "dangling.lock")
	target := filepath.Join(dir, "must-not-create")
	if err := os.Symlink(target, dangling); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}
	if _, err := OpenExclNoFollow(dangling, 0o644); !errors.Is(err, os.ErrExist) {
		t.Fatalf("OpenExclNoFollow(dangling) = %v, want os.ErrExist", err)
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dangling symlink target was created: %v", err)
	}

	shortAbs := `C:\repo\.git\objects\pack\pack-1234.pack`
	if got := winLongPath(shortAbs); got != shortAbs {
		t.Fatalf("winLongPath(shortAbs) = %q, want %q", got, shortAbs)
	}
	alreadyPrefixed := `\\?\C:\already\prefixed`
	if got := winLongPath(alreadyPrefixed); got != alreadyPrefixed {
		t.Fatalf("winLongPath(alreadyPrefixed) = %q, want %q", got, alreadyPrefixed)
	}
	slashExtended := "//?/C:/" + string(make([]byte, 260))
	if got := winLongPath(slashExtended); got != slashExtended {
		t.Fatalf("winLongPath(slashExtended) = %q, want unchanged", got)
	}
	slashDevice := "//./pipe/" + string(make([]byte, 260))
	if got := winLongPath(slashDevice); got != slashDevice {
		t.Fatalf("winLongPath(slashDevice) = %q, want unchanged", got)
	}
	ntNamespace := `\??\C:\` + string(make([]byte, 260))
	if got := winLongPath(ntNamespace); got != ntNamespace {
		t.Fatalf("winLongPath(ntNamespace) = %q, want unchanged", got)
	}
	if got := utf16CodeUnitLen("a\U0001F600b"); got != 4 {
		t.Fatalf("utf16CodeUnitLen(surrogate pair) = %d, want 4", got)
	}
	// Long raw input with ".." segments that collapse below 248 chars returns the collapsed path.
	collapsedRaw := `C:\repo\a\b\c\` + string(make([]byte, 0))
	for len(collapsedRaw) < 260 {
		collapsedRaw += `seg_0123456789\..\`
	}
	collapsedRaw += "leaf.txt"
	if got := winLongPath(collapsedRaw); got != `C:\repo\a\b\c\leaf.txt` {
		t.Fatalf("winLongPath(collapsedRaw) = %q, want %q", got, `C:\repo\a\b\c\leaf.txt`)
	}

	preEpoch := timeToFiletime(time.Date(1500, 1, 1, 0, 0, 0, 0, time.UTC))
	if preEpoch.LowDateTime != 1 || preEpoch.HighDateTime != 0 {
		t.Fatalf("timeToFiletime(1500) = %+v, want {Low:1, High:0}", preEpoch)
	}
	exactWinEpoch := timeToFiletime(time.Unix(-winEpochOffsetSecs, 0))
	if exactWinEpoch.LowDateTime != 1 || exactWinEpoch.HighDateTime != 0 {
		t.Fatalf("timeToFiletime(1601) = %+v, want {Low:1, High:0}", exactWinEpoch)
	}
	modern := timeToFiletime(time.Date(2026, 5, 1, 12, 0, 0, 500, time.UTC))
	if modern.HighDateTime == 0 {
		t.Fatalf("timeToFiletime(2026) = %+v, expected non-zero HighDateTime", modern)
	}
}

func TestWindowsNTPathAndOpenExclDeletePending(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		in     string
		want   string
		wantOK bool
	}{
		{in: `C:\repo\config.lock`, want: `\??\C:\repo\config.lock`, wantOK: true},
		{in: `C:/repo/config.lock`, want: `\??\C:\repo\config.lock`, wantOK: true},
		{in: `\\?\C:\dir\a/b`, want: `\??\C:\dir\a/b`, wantOK: true},
		{in: `\\?\UNC\srv\share\f`, want: `\??\UNC\srv\share\f`, wantOK: true},
		{in: `\\?\unc\srv\share\f`, want: `\??\UNC\srv\share\f`, wantOK: true},
		{in: `\\srv\share\f`, want: `\??\UNC\srv\share\f`, wantOK: true},
		{in: `\??\C:\verbatim`, want: `\??\C:\verbatim`, wantOK: true},
		{in: `//?/C:/a/../b`, want: "", wantOK: false},
		{in: `\\.\NUL`, want: "", wantOK: false},
		{in: `//./pipe/test`, want: "", wantOK: false},
		{in: "", want: "", wantOK: false},
	} {
		got, ok := winNTPath(tc.in)
		if ok != tc.wantOK || got != tc.want {
			t.Fatalf("winNTPath(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.wantOK)
		}
	}

	// Deterministic Windows delete-pending probe and OpenExclNoFollow contention check:
	// open a handle with DELETE access and set legacy FileDispositionInfo (without
	// POSIX unlink semantics, which os.Remove/DeleteFileW uses on newer Windows) so
	// NTFS leaves lockPath delete-pending until pinH closes. Verify OpenExclNoFollow
	// reports os.ErrExist while pinned, then release pinH and verify OpenExclNoFollow
	// succeeds.
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "config.lock")
	if err := os.WriteFile(lockPath, []byte("held"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ntProbeWinExistingOrDeletePending(lockPath); got != winProbeExists {
		t.Fatalf("ntProbeWinExistingOrDeletePending(existing) = %v, want winProbeExists", got)
	}

	p16, err := windows.UTF16PtrFromString(winLongPath(lockPath))
	if err != nil {
		t.Fatal(err)
	}
	shareAll := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	pinH, err := windows.CreateFile(p16, windows.GENERIC_READ|windows.DELETE, shareAll, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("CreateFile pin handle: %v", err)
	}
	pinClosed := false
	defer func() {
		if !pinClosed {
			_ = windows.CloseHandle(pinH)
		}
	}()

	disp := struct{ DeleteFile byte }{DeleteFile: 1}
	if err := windows.SetFileInformationByHandle(pinH, windows.FileDispositionInfo, &disp.DeleteFile, uint32(unsafe.Sizeof(disp))); err != nil {
		t.Fatalf("SetFileInformationByHandle(FileDispositionInfo): %v", err)
	}
	if _, _, stErr := statPathWithIdentity(lockPath, true); !errors.Is(stErr, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("statPathWithIdentity(delete-pending) = %v, want ERROR_ACCESS_DENIED", stErr)
	}
	if got := ntProbeWinExistingOrDeletePending(lockPath); got != winProbeExists {
		t.Fatalf("ntProbeWinExistingOrDeletePending(delete-pending) = %v, want winProbeExists", got)
	}
	if _, err := OpenExclNoFollow(lockPath, 0o600); !errors.Is(err, os.ErrExist) {
		t.Fatalf("OpenExclNoFollow(delete-pending) = %v, want os.ErrExist", err)
	}

	if err := windows.CloseHandle(pinH); err != nil {
		t.Fatalf("CloseHandle(pin): %v", err)
	}
	pinClosed = true

	if got := ntProbeWinExistingOrDeletePending(lockPath); got != winProbeMissing {
		t.Fatalf("ntProbeWinExistingOrDeletePending(removed) = %v, want winProbeMissing", got)
	}
	f, err := OpenExclNoFollow(lockPath, 0o600)
	if err != nil {
		t.Fatalf("OpenExclNoFollow(after pin closed): %v", err)
	}
	_ = f.Close()
}
