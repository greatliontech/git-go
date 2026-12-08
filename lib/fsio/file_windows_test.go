//go:build windows

package fsio

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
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
