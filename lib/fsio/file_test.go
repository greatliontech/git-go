package fsio

import (
	"bytes"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"pgregory.net/rapid"
)

func TestReadRegularAndReadRegularNoFollow(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	regPath := filepath.Join(dir, "config")
	want := []byte("[core]\n\tbare = false\n")
	if err := os.WriteFile(regPath, want, 0o644); err != nil {
		t.Fatal(err)
	}

	info, got, err := ReadRegular(regPath)
	if err != nil || !bytes.Equal(got, want) || !info.Mode().IsRegular() {
		t.Fatalf("ReadRegular = (%v, %q, %v)", info, got, err)
	}
	infoNF, gotNF, err := ReadRegularNoFollow(regPath)
	if err != nil || !bytes.Equal(gotNF, want) || !infoNF.Mode().IsRegular() {
		t.Fatalf("ReadRegularNoFollow = (%v, %q, %v)", infoNF, gotNF, err)
	}

	// Missing file -> os.ErrNotExist.
	if _, _, err := ReadRegular(filepath.Join(dir, "absent")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadRegular missing = %v, want os.ErrNotExist", err)
	}
	if _, _, err := ReadRegularNoFollow(filepath.Join(dir, "absent")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadRegularNoFollow missing = %v, want os.ErrNotExist", err)
	}

	// Directory -> EISDIR.
	if _, _, err := ReadRegular(dir); !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("ReadRegular(dir) = %v, want EISDIR", err)
	}
	if _, _, err := ReadRegularNoFollow(dir); !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("ReadRegularNoFollow(dir) = %v, want EISDIR", err)
	}

	// Valid symlink: ReadRegular follows, ReadRegularNoFollow refuses.
	linkPath := filepath.Join(dir, "config-link")
	if err := os.Symlink(regPath, linkPath); err != nil {
		t.Fatal(err)
	}
	if _, gotLink, err := ReadRegular(linkPath); err != nil || !bytes.Equal(gotLink, want) {
		t.Fatalf("ReadRegular(symlink) = (%q, %v), want %q", gotLink, err, want)
	}
	if _, _, err := ReadRegularNoFollow(linkPath); err == nil {
		t.Fatal("ReadRegularNoFollow(symlink) succeeded, want error")
	}

	// Dangling symlink: ReadRegular reports os.ErrNotExist; ReadRegularNoFollow refuses.
	dangling := filepath.Join(dir, "dangling")
	nowhere := filepath.Join(dir, "nowhere")
	if err := os.Symlink(nowhere, dangling); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadRegular(dangling); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadRegular(dangling) = %v, want os.ErrNotExist", err)
	}
	if _, _, err := ReadRegularNoFollow(dangling); err == nil {
		t.Fatal("ReadRegularNoFollow(dangling) succeeded, want error")
	}
	if _, err := OpenExclNoFollow(dangling, 0o644); !errors.Is(err, os.ErrExist) {
		t.Fatalf("OpenExclNoFollow(dangling) = %v, want os.ErrExist", err)
	}
	if _, err := os.Lstat(nowhere); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenExclNoFollow(dangling) created symlink target: %v", err)
	}

	// ReadNonDir admits regular files, os.DevNull, and symlinks to os.DevNull while rejecting directories.
	if _, gotND, err := ReadNonDir(regPath); err != nil || !bytes.Equal(gotND, want) {
		t.Fatalf("ReadNonDir(regular) = (%q, %v), want %q", gotND, err, want)
	}
	if _, _, err := ReadNonDir(filepath.Join(dir, "absent")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadNonDir(missing) = %v, want os.ErrNotExist", err)
	}
	if _, _, err := ReadNonDir(dir); !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("ReadNonDir(dir) = %v, want EISDIR", err)
	}
	if _, gotNull, err := ReadNonDir(os.DevNull); err != nil || len(gotNull) != 0 {
		t.Fatalf("ReadNonDir(%q) = (%q, %v), want empty nil", os.DevNull, gotNull, err)
	}
	if runtime.GOOS != "windows" {
		// On Windows os.DevNull is the legacy Win32 DOS device name "NUL", which
		// cannot be opened through an NTFS symbolic link.
		devNullLink := filepath.Join(dir, "null-link")
		if err := os.Symlink(os.DevNull, devNullLink); err == nil {
			if _, gotLinkNull, err := ReadNonDir(devNullLink); err != nil || len(gotLinkNull) != 0 {
				t.Fatalf("ReadNonDir(symlink->DevNull) = (%q, %v), want empty nil", gotLinkNull, err)
			}
		}
	}
}

func TestIdentityFencingModTimeHardlinksAndSync(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "owned.tmp")

	f, err := OpenExclNoFollow(path, 0o644)
	if err != nil {
		t.Fatalf("OpenExclNoFollow: %v", err)
	}
	if _, err := OpenExclNoFollow(path, 0o644); !errors.Is(err, os.ErrExist) {
		_ = f.Close()
		t.Fatalf("second OpenExclNoFollow = %v, want os.ErrExist", err)
	}

	id, mode, err := IdentityAndModeOfFile(f)
	if err != nil || !id.Valid() || mode == 0 {
		_ = f.Close()
		t.Fatalf("IdentityAndModeOfFile = (%+v, %04o, %v)", id, mode, err)
	}
	lstatID, err := IdentityOfPathLstat(path)
	if err != nil || !id.SameAs(lstatID) {
		_ = f.Close()
		t.Fatalf("IdentityOfPathLstat = (%+v, %v), want SameAs %v", lstatID, err, id)
	}
	if err := VerifyOwnedIdentity(path, id); err != nil {
		_ = f.Close()
		t.Fatalf("VerifyOwnedIdentity: %v", err)
	}

	wantTime := time.Date(2025, 8, 9, 10, 11, 12, 0, time.UTC)
	if err := SetOpenFileModTime(f, wantTime); err != nil {
		_ = f.Close()
		t.Fatalf("SetOpenFileModTime: %v", err)
	}
	if err := SyncFile(f); err != nil {
		_ = f.Close()
		t.Fatalf("SyncFile: %v", err)
	}
	if err := SyncDir(dir); err != nil {
		_ = f.Close()
		t.Fatalf("SyncDir: %v", err)
	}

	st, err := os.Stat(path)
	if err != nil || !st.ModTime().Truncate(time.Second).Equal(wantTime) {
		_ = f.Close()
		t.Fatalf("stat after SetOpenFileModTime = (%v, %v), want %v", st, err, wantTime)
	}
	if HardLinkCount(nil) != 0 || PathHardLinkCount(filepath.Join(dir, "absent"), nil) != 0 || PathHardLinkCount(path, st) != 1 {
		_ = f.Close()
		t.Fatalf("PathHardLinkCount(single) = %d, want 1", PathHardLinkCount(path, st))
	}

	hardPath := filepath.Join(dir, "owned.hard")
	if err := os.Link(path, hardPath); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	stHard, err := os.Stat(path)
	if err != nil || PathHardLinkCount(path, stHard) < 2 {
		_ = f.Close()
		t.Fatalf("PathHardLinkCount(hardlinked) = %d (%v), want >= 2", PathHardLinkCount(path, stHard), err)
	}
	_ = os.Remove(hardPath)

	// Close f before out-of-band replacement so NTFS does not enter DELETE_PENDING;
	// replace via sibling rename while path still exists so ext4 cannot reuse the
	// freed inode number. Open-FD POSIX replacement is additionally covered in
	// file_unix_test.go.
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	replPath := path + ".repl"
	if err := os.WriteFile(replPath, []byte("competitor"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RenameReplace(replPath, path); err != nil {
		t.Fatal(err)
	}
	if err := VerifyOwnedIdentity(path, id); !errors.Is(err, ErrBrokenFence) {
		t.Fatalf("VerifyOwnedIdentity after replacement = %v, want ErrBrokenFence", err)
	}
	if err := UnlinkOwnedOpenFile(path, nil, id); err != nil {
		t.Fatalf("UnlinkOwnedOpenFile after replacement: %v", err)
	}
	gotComp, err := os.ReadFile(path)
	if err != nil || string(gotComp) != "competitor" {
		t.Fatalf("competitor file altered: (%q, %v)", gotComp, err)
	}

	if err := SetOpenFileModTime(nil, wantTime); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("SetOpenFileModTime(nil) = %v, want os.ErrInvalid", err)
	}
}

func TestStatStampAndOpenFileStamp(t *testing.T) {
	t.Parallel()
	if _, _, err := OpenFileStamp(nil); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("OpenFileStamp(nil) = %v, want os.ErrInvalid", err)
	}
	if _, _, err := StatStamp(""); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("StatStamp(\"\") = %v, want os.ErrNotExist", err)
	}

	dir := t.TempDir()
	p := filepath.Join(dir, "tables.list")
	if err := os.WriteFile(p, []byte("a.ref\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := StatStamp(p + string(filepath.Separator)); !IsNotDir(err) {
		t.Fatalf("StatStamp(regularWithTrailingSlash) = %v, want IsNotDir", err)
	}
	_, s1, err := StatStamp(p)
	if err != nil {
		t.Fatal(err)
	}
	if !s1.Valid {
		t.Skip("platform does not expose numeric FileStamp identity")
	}
	f, err := OpenSharedRead(p)
	if err != nil {
		t.Fatal(err)
	}
	_, sOpen, err := OpenFileStamp(f)
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if sOpen != s1 {
		t.Fatalf("OpenFileStamp = %+v, want %+v", sOpen, s1)
	}

	// Atomic rename over p produces a distinct inode even with identical length.
	tmp := filepath.Join(dir, "tables.list.tmp")
	if err := os.WriteFile(tmp, []byte("b.ref\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RenameReplace(tmp, p); err != nil {
		t.Fatal(err)
	}
	_, s3, err := StatStamp(p)
	if err != nil {
		t.Fatal(err)
	}
	if !s3.Valid || s3 == s1 {
		t.Fatalf("replaced file stamp = %+v, want valid stamp != %+v", s3, s1)
	}

	// Modifying size changes the stamp even on the same inode.
	if err := os.WriteFile(p, []byte("b.ref\nc.ref\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, s4, err := StatStamp(p)
	if err != nil {
		t.Fatal(err)
	}
	if !s4.Valid || s4.Size != 12 || s4 == s3 {
		t.Fatalf("grown file stamp = %+v, want Size=12 != %+v", s4, s3)
	}
	if _, raw, stRead, err := ReadNonDirStamped(p); err != nil || string(raw) != "b.ref\nc.ref\n" || stRead != s4 {
		t.Fatalf("ReadNonDirStamped(file) = (%q, %+v, %v), want (\"b.ref\\nc.ref\\n\", %+v, nil)", string(raw), stRead, err, s4)
	}
	if _, _, _, err := ReadNonDirStamped(dir); err == nil || IsMissingOrNotDir(err) {
		t.Fatalf("ReadNonDirStamped(dir) = %v, want EISDIR with IsMissingOrNotDir=false", err)
	}
}

func TestCreateTempFileAndWriteFileNoFollow(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	for _, badPrefix := range []string{"bad/prefix", `bad\prefix`, "bad\x00prefix"} {
		if _, err := CreateTempFile(dir, badPrefix, 0o600); !errors.Is(err, os.ErrInvalid) {
			t.Fatalf("CreateTempFile(%q) = %v, want os.ErrInvalid", badPrefix, err)
		}
	}
	if _, err := CreateTempFile("bad\x00dir", ".p_", 0o600); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("CreateTempFile(NUL dir) = %v, want os.ErrInvalid", err)
	}
	tf, err := CreateTempFile(dir, ".editmsg_", 0o600)
	if err != nil {
		t.Fatalf("CreateTempFile: %v", err)
	}
	tfPath := tf.Name()
	_ = tf.Close()
	_ = os.Remove(tfPath)

	tfDefaultDir, err := CreateTempFile("", ".gitgo_tmp_probe_", 0o600)
	if err != nil {
		t.Fatalf("CreateTempFile(empty dir): %v", err)
	}
	tfDefaultPath := tfDefaultDir.Name()
	_ = tfDefaultDir.Close()
	_ = os.Remove(tfDefaultPath)

	// Zero-byte creation and zero-byte overwrite.
	emptyTarget := filepath.Join(dir, "empty-target.bin")
	if err := WriteFileNoFollow(emptyTarget, nil, 0o600); err != nil {
		t.Fatalf("WriteFileNoFollow(nil create): %v", err)
	}
	if err := WriteFileNoFollow(emptyTarget, []byte{}, 0o600); err != nil {
		t.Fatalf("WriteFileNoFollow(empty overwrite): %v", err)
	}
	if _, got, err := ReadRegularNoFollow(emptyTarget); err != nil || len(got) != 0 {
		t.Fatalf("ReadRegularNoFollow(emptyTarget) = (%q, %v), want empty", string(got), err)
	}

	// Read-only creation and overwrite.
	roTarget := filepath.Join(dir, "ro-target.bin")
	if err := WriteFileNoFollow(roTarget, []byte("v1"), 0o444); err != nil {
		t.Fatalf("WriteFileNoFollow(v1, 0444): %v", err)
	}
	if err := WriteFileNoFollow(roTarget, []byte("v2"), 0o600); err != nil {
		t.Fatalf("WriteFileNoFollow(overwrite 0444): %v", err)
	}
	if _, got, err := ReadRegularNoFollow(roTarget); err != nil || string(got) != "v2" {
		t.Fatalf("ReadRegularNoFollow(roTarget) = (%q, %v), want v2", string(got), err)
	}

	// Near-NAME_MAX (245-byte) filename creation and overwrite must not overflow 255-byte component limits.
	longNamePath := filepath.Join(dir, strings.Repeat("a", 245))
	if err := WriteFileNoFollow(longNamePath, []byte("first"), 0o644); err != nil {
		t.Fatalf("WriteFileNoFollow(245-byte create): %v", err)
	}
	if err := WriteFileNoFollow(longNamePath, []byte("second"), 0o644); err != nil {
		t.Fatalf("WriteFileNoFollow(245-byte overwrite): %v", err)
	}
	if _, got, err := ReadRegularNoFollow(longNamePath); err != nil || string(got) != "second" {
		t.Fatalf("ReadRegularNoFollow(longNamePath) = (%q, %v), want second", string(got), err)
	}

	// Path validation and trailing-separator boundaries.
	if err := WriteFileNoFollow("", []byte("x"), 0o600); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("WriteFileNoFollow(empty) = %v, want os.ErrNotExist", err)
	}
	if err := WriteFileNoFollow("bad\x00path", []byte("x"), 0o600); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("WriteFileNoFollow(NUL) = %v, want os.ErrInvalid", err)
	}
	if err := WriteFileNoFollow(dir, []byte("x"), 0o600); !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("WriteFileNoFollow(dir) = %v, want EISDIR", err)
	}
	if err := WriteFileNoFollow(dir+"/", []byte("x"), 0o600); !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("WriteFileNoFollow(dir trailing slash) = %v, want EISDIR", err)
	}
	if err := WriteFileNoFollow(filepath.Join(dir, "absent-slash")+"/", []byte("x"), 0o600); !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("WriteFileNoFollow(absent trailing slash) = %v, want EISDIR", err)
	}
	if err := WriteFileNoFollow(filepath.Join(dir, "missing-parent", "leaf")+"/", []byte("x"), 0o600); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("WriteFileNoFollow(missing parent trailing slash) = %v, want os.ErrNotExist", err)
	}
	if err := WriteFileNoFollow(filepath.Join(roTarget, "child")+"/", []byte("x"), 0o600); !IsMissingOrNotDir(err) || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("WriteFileNoFollow(regular-parent trailing slash) = %v, want ENOTDIR", err)
	}
	if err := WriteFileNoFollow(roTarget+"/", []byte("x"), 0o600); !IsMissingOrNotDir(err) || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("WriteFileNoFollow(regular trailing slash) = %v, want ENOTDIR", err)
	}

	// Symlink-to-file AND symlink-to-directory replacement without touching targets.
	victim := filepath.Join(dir, "victim.txt")
	if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	symPath := filepath.Join(dir, "sym-target.txt")
	if err := os.Symlink(victim, symPath); err == nil {
		if err := WriteFileNoFollow(symPath+"/", []byte("x"), 0o600); !errors.Is(err, os.ErrInvalid) {
			t.Fatalf("WriteFileNoFollow(symlink trailing slash) = %v, want os.ErrInvalid", err)
		}
		if err := WriteFileNoFollow(symPath, []byte("replaced"), 0o600); err != nil {
			t.Fatalf("WriteFileNoFollow(symlink): %v", err)
		}
		if _, vRaw, err := ReadRegularNoFollow(victim); err != nil || string(vRaw) != "keep" {
			t.Fatalf("victim modified through symlink: %q (%v)", string(vRaw), err)
		}
		if _, sRaw, err := ReadRegularNoFollow(symPath); err != nil || string(sRaw) != "replaced" {
			t.Fatalf("symPath not replaced by regular file: %q (%v)", string(sRaw), err)
		}
	}

	victimDir := filepath.Join(dir, "victim-dir")
	if err := os.Mkdir(victimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	symDirPath := filepath.Join(dir, "sym-dir-target")
	if err := os.Symlink(victimDir, symDirPath); err == nil {
		if err := WriteFileNoFollow(symDirPath+"/", []byte("x"), 0o600); !errors.Is(err, os.ErrInvalid) {
			t.Fatalf("WriteFileNoFollow(dir-symlink trailing slash) = %v, want os.ErrInvalid", err)
		}
		if err := WriteFileNoFollow(symDirPath, []byte("replaced-dir-sym"), 0o600); err != nil {
			t.Fatalf("WriteFileNoFollow(dir-symlink): %v", err)
		}
		if _, sRaw, err := ReadRegularNoFollow(symDirPath); err != nil || string(sRaw) != "replaced-dir-sym" {
			t.Fatalf("symDirPath not replaced by regular file: %q (%v)", string(sRaw), err)
		}
		if fi, _, err := LstatWithIdentity(victimDir); err != nil || !fi.IsDir() {
			t.Fatalf("victimDir disturbed by dir-symlink replacement: (%v, %v)", fi, err)
		}
	}
}

func TestSyncRegularOpenSharedReadAndRenameReplace(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	rwPath := filepath.Join(dir, "writable.txt")
	if err := os.WriteFile(rwPath, []byte("writable\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	roPath := filepath.Join(dir, "readonly.pack")
	if err := os.WriteFile(roPath, []byte("pack-v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(roPath, 0o444); err != nil {
		t.Fatal(err)
	}

	// SyncRegular and SyncRegularNoFollow succeed on both writable and 0o444 regular files.
	for _, p := range []string{rwPath, roPath} {
		if err := SyncRegular(p); err != nil {
			t.Fatalf("SyncRegular(%s): %v", p, err)
		}
		if err := SyncRegularNoFollow(p); err != nil {
			t.Fatalf("SyncRegularNoFollow(%s): %v", p, err)
		}
	}

	// Empty and missing paths fail with os.ErrNotExist; directories fail with EISDIR; devices fail with os.ErrInvalid.
	for _, missing := range []string{"", filepath.Join(dir, "absent")} {
		if err := SyncRegular(missing); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("SyncRegular(%q) = %v, want os.ErrNotExist", missing, err)
		}
		if err := SyncRegularNoFollow(missing); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("SyncRegularNoFollow(%q) = %v, want os.ErrNotExist", missing, err)
		}
		if _, err := OpenSharedRead(missing); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("OpenSharedRead(%q) = %v, want os.ErrNotExist", missing, err)
		}
	}
	if err := SyncRegular(dir); !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("SyncRegular(dir) = %v, want EISDIR", err)
	}
	if err := SyncRegularNoFollow(dir); !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("SyncRegularNoFollow(dir) = %v, want EISDIR", err)
	}
	if err := SyncRegular(os.DevNull); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("SyncRegular(DevNull) = %v, want os.ErrInvalid", err)
	}

	// Symlink following vs. no-follow.
	roLink := filepath.Join(dir, "ro-link")
	if err := os.Symlink(roPath, roLink); err == nil {
		if err := SyncRegular(roLink); err != nil {
			t.Fatalf("SyncRegular(symlink->0444): %v", err)
		}
		if err := SyncRegularNoFollow(roLink); err == nil {
			t.Fatal("SyncRegularNoFollow(symlink) succeeded, want error")
		}
		dirLink := filepath.Join(dir, "dir-link")
		if err := os.Symlink(dir, dirLink); err != nil {
			t.Fatal(err)
		}
		if err := SyncRegular(dirLink); !errors.Is(err, syscall.EISDIR) {
			t.Fatalf("SyncRegular(symlink->dir) = %v, want EISDIR", err)
		}
		dangling := filepath.Join(dir, "dangling-sync")
		if err := os.Symlink(filepath.Join(dir, "nowhere"), dangling); err != nil {
			t.Fatal(err)
		}
		if err := SyncRegular(dangling); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("SyncRegular(dangling) = %v, want os.ErrNotExist", err)
		}
		if err := SyncRegularNoFollow(dangling); err == nil {
			t.Fatal("SyncRegularNoFollow(dangling) succeeded, want error")
		}
	}

	// OpenSharedRead permits concurrent RenameReplace over an open 0o444 file.
	reader, err := OpenSharedRead(roPath)
	if err != nil {
		t.Fatalf("OpenSharedRead(roPath): %v", err)
	}
	defer func() { _ = reader.Close() }()

	staged := filepath.Join(dir, "staged.pack")
	if err := os.WriteFile(staged, []byte("pack-v2-replaced"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(staged, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := RenameReplace(staged, roPath); err != nil {
		t.Fatalf("RenameReplace over open 0o444 target: %v", err)
	}
	gotDisk, err := os.ReadFile(roPath)
	if err != nil || string(gotDisk) != "pack-v2-replaced" {
		t.Fatalf("ReadFile(roPath) after RenameReplace = (%q, %v), want pack-v2-replaced", gotDisk, err)
	}
	var oldBuf [7]byte
	if _, err := reader.ReadAt(oldBuf[:], 0); err != nil || string(oldBuf[:]) != "pack-v1" {
		t.Fatalf("open reader ReadAt after RenameReplace = (%q, %v), want pack-v1", oldBuf[:], err)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("reader.Close: %v", err)
	}

	// RenameReplace with missing source preserves 0o444 destination untouched.
	if err := RenameReplace(filepath.Join(dir, "missing-src"), roPath); err == nil {
		t.Fatal("RenameReplace(missing-src) succeeded, want error")
	}
	stAfterFail, err := os.Stat(roPath)
	if err != nil || stAfterFail.Mode()&0o200 != 0 {
		t.Fatalf("roPath mode after failed RenameReplace = (%v, %v), want read-only", stAfterFail, err)
	}

	// Long path (>= 260 chars) round-trip across OpenExclNoFollow, ReadRegular, SyncRegular, OpenSharedRead, and RenameReplace.
	longDir := dir
	for len(longDir) < 270 {
		longDir = filepath.Join(longDir, "deep_segment_0123456789")
	}
	if err := EnsureDir(longDir, SharedPerm{}); err != nil {
		t.Fatalf("EnsureDir(longDir): %v", err)
	}
	longPath := filepath.Join(longDir, "object.pack")
	lf, err := OpenExclNoFollow(longPath, 0o644)
	if err != nil {
		t.Fatalf("OpenExclNoFollow(longPath): %v", err)
	}
	if _, err := lf.Write([]byte("long-pack")); err != nil {
		_ = lf.Close()
		t.Fatal(err)
	}
	longTime := time.Date(2026, 7, 8, 9, 10, 11, 0, time.UTC)
	if err := SetOpenFileModTime(lf, longTime); err != nil {
		_ = lf.Close()
		t.Fatalf("SetOpenFileModTime(longPath): %v", err)
	}
	if err := lf.Chmod(0o444); err != nil {
		_ = lf.Close()
		t.Fatal(err)
	}
	if err := lf.Close(); err != nil {
		t.Fatal(err)
	}
	longID, err := IdentityOfPathLstat(longPath)
	if err != nil || !longID.Valid() {
		t.Fatalf("IdentityOfPathLstat(longPath) = (%+v, %v)", longID, err)
	}
	if err := VerifyOwnedIdentity(longPath, longID); err != nil {
		t.Fatalf("VerifyOwnedIdentity(longPath): %v", err)
	}
	if err := SyncRegular(longPath); err != nil {
		t.Fatalf("SyncRegular(longPath): %v", err)
	}
	if err := SyncRegularNoFollow(longPath); err != nil {
		t.Fatalf("SyncRegularNoFollow(longPath): %v", err)
	}
	if _, gotLong, err := ReadRegular(longPath); err != nil || string(gotLong) != "long-pack" {
		t.Fatalf("ReadRegular(longPath) = (%q, %v)", gotLong, err)
	}
	if _, gotLongNF, err := ReadRegularNoFollow(longPath); err != nil || string(gotLongNF) != "long-pack" {
		t.Fatalf("ReadRegularNoFollow(longPath) = (%q, %v)", gotLongNF, err)
	}
	longStage := filepath.Join(longDir, "object.pack.tmp")
	lfStage, err := OpenExclNoFollow(longStage, 0o444)
	if err != nil {
		t.Fatalf("OpenExclNoFollow(longStage): %v", err)
	}
	if _, err := lfStage.Write([]byte("long-pack-v2")); err != nil {
		_ = lfStage.Close()
		t.Fatal(err)
	}
	if err := lfStage.Close(); err != nil {
		t.Fatal(err)
	}
	if err := RenameReplace(longStage, longPath); err != nil {
		t.Fatalf("RenameReplace(longStage -> longPath): %v", err)
	}
	if _, gotLong2, err := ReadRegular(longPath); err != nil || string(gotLong2) != "long-pack-v2" {
		t.Fatalf("ReadRegular(longPath) after RenameReplace = (%q, %v)", gotLong2, err)
	}

	longEmptySub := filepath.Join(longDir, "empty-leaf")
	if err := EnsureDir(longEmptySub, SharedPerm{}); err != nil {
		t.Fatalf("EnsureDir(longEmptySub): %v", err)
	}
	if err := RemoveEmptyDir(longEmptySub); err != nil {
		t.Fatalf("RemoveEmptyDir(longEmptySub): %v", err)
	}

	// OpenRegularNoFollow opens regular files without following symlinks and rejects directories/devices.
	regF, err := OpenRegularNoFollow(longPath)
	if err != nil {
		t.Fatalf("OpenRegularNoFollow(longPath): %v", err)
	}
	_ = regF.Close()

	longReplaceID, err := IdentityOfPathLstat(longPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := UnlinkOwnedOpenFile(longPath, nil, longReplaceID); err != nil {
		t.Fatalf("UnlinkOwnedOpenFile(longPath): %v", err)
	}
	if _, err := os.Lstat(longPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("longPath still present after UnlinkOwnedOpenFile: %v", err)
	}
	if _, err := OpenRegularNoFollow(""); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenRegularNoFollow(\"\") = %v, want os.ErrNotExist", err)
	}
	if _, err := OpenRegularNoFollow(dir); !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("OpenRegularNoFollow(dir) = %v, want EISDIR", err)
	}
	if _, err := OpenRegularNoFollow(os.DevNull); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("OpenRegularNoFollow(DevNull) = %v, want os.ErrInvalid", err)
	}
	if _, lErr := os.Lstat(roLink); lErr == nil {
		if _, err := OpenRegularNoFollow(roLink); err == nil {
			t.Fatal("OpenRegularNoFollow(symlink) succeeded, want error")
		}
	}

	// LstatWithIdentity eagerly captures file identity so a subsequent atomic
	// replacement at the same path does not compare equal via lazy path re-opening.
	fencedPath := filepath.Join(dir, "eager-fence.bin")
	if err := os.WriteFile(fencedPath, []byte("before"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, preID, err := LstatWithIdentity(fencedPath)
	if err != nil {
		t.Fatal(err)
	}
	if !preID.Valid() {
		t.Fatal("expected valid LstatWithIdentity(fencedPath)")
	}
	if identityOfFileInfo(nil).Valid() {
		t.Fatal("expected invalid identityOfFileInfo(nil)")
	}
	replacementSrc := filepath.Join(dir, "eager-fence.new")
	if err := os.WriteFile(replacementSrc, []byte("after"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RenameReplace(replacementSrc, fencedPath); err != nil {
		t.Fatalf("RenameReplace(fencedPath): %v", err)
	}
	_, postID, err := LstatWithIdentity(fencedPath)
	if err != nil {
		t.Fatal(err)
	}
	if preID.SameAs(postID) {
		t.Fatal("LstatWithIdentity before and after atomic replacement compared SameAs=true, want false")
	}
	if err := VerifyOwnedIdentity(fencedPath, preID); !errors.Is(err, ErrBrokenFence) {
		t.Fatalf("VerifyOwnedIdentity(fencedPath, preID) = %v, want ErrBrokenFence", err)
	}
}

func TestStatLstatWithIdentitySetPathModTimeAndDirectoryOps(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	if _, _, err := StatWithIdentity(""); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("StatWithIdentity(\"\") = %v, want os.ErrNotExist", err)
	}
	if got := trimTrailingSeparators(""); got != "" {
		t.Fatalf("trimTrailingSeparators(\"\") = %q, want empty", got)
	}
	if got := trimTrailingSeparators("///"); got != "/" {
		t.Fatalf("trimTrailingSeparators(\"///\") = %q, want \"/\"", got)
	}
	if got := trimTrailingSeparators("/a/b///"); got != "/a/b" {
		t.Fatalf("trimTrailingSeparators(\"/a/b///\") = %q, want \"/a/b\"", got)
	}
	if _, _, err := LstatWithIdentity(""); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("LstatWithIdentity(\"\") = %v, want os.ErrNotExist", err)
	}
	if _, _, err := StatFileWithIdentity(nil); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("StatFileWithIdentity(nil) = %v, want os.ErrInvalid", err)
	}
	if _, _, err := StatWithIdentity(filepath.Join(dir, "absent")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("StatWithIdentity(absent) = %v, want os.ErrNotExist", err)
	}
	if _, _, err := LstatWithIdentity(filepath.Join(dir, "absent")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("LstatWithIdentity(absent) = %v, want os.ErrNotExist", err)
	}

	// Open handle Chmod(0o444) followed by SetOpenFileModTime (prepareStagedFile order).
	roStage := filepath.Join(dir, "ro-open.tmp")
	roF, err := OpenExclNoFollow(roStage, 0o644)
	if err != nil {
		t.Fatalf("OpenExclNoFollow(roStage): %v", err)
	}
	if _, err := roF.Write([]byte("staged-ro")); err != nil {
		_ = roF.Close()
		t.Fatal(err)
	}
	if err := roF.Chmod(0o444); err != nil {
		_ = roF.Close()
		t.Fatal(err)
	}
	openMod := time.Date(2025, 11, 12, 13, 14, 15, 0, time.UTC)
	if err := SetOpenFileModTime(roF, openMod); err != nil {
		_ = roF.Close()
		t.Fatalf("SetOpenFileModTime after Chmod(0444): %v", err)
	}
	openInfo, openID, err := StatFileWithIdentity(roF)
	if err != nil || !openID.Valid() || !openInfo.ModTime().Truncate(time.Second).Equal(openMod) {
		_ = roF.Close()
		t.Fatalf("StatFileWithIdentity = (%v, %+v, %v), want %v", openInfo, openID, err, openMod)
	}
	if err := roF.Close(); err != nil {
		t.Fatal(err)
	}

	// StatWithIdentity and LstatWithIdentity while an OpenSharedRead handle is held open.
	sharedReader, err := OpenSharedRead(roStage)
	if err != nil {
		t.Fatalf("OpenSharedRead(roStage): %v", err)
	}
	defer func() { _ = sharedReader.Close() }()

	stInfo, stID, err := StatWithIdentity(roStage)
	if err != nil || !stID.SameAs(openID) || !stInfo.Mode().IsRegular() {
		t.Fatalf("StatWithIdentity(open 0444) = (%v, %+v, %v), want SameAs %+v", stInfo, stID, err, openID)
	}
	lstInfo, lstID, err := LstatWithIdentity(roStage)
	if err != nil || !lstID.SameAs(openID) || !lstInfo.Mode().IsRegular() {
		t.Fatalf("LstatWithIdentity(open 0444) = (%v, %+v, %v), want SameAs %+v", lstInfo, lstID, err, openID)
	}

	// Trailing separator on a regular file or non-existent exclusive file must fail with IsNotDir.
	sep := string(os.PathSeparator)
	if _, _, err := LstatWithIdentity(roStage + sep); !IsNotDir(err) {
		t.Fatalf("LstatWithIdentity(reg/) = %v, want IsNotDir", err)
	}
	if _, err := IdentityOfPathLstat(roStage + sep); !IsNotDir(err) {
		t.Fatalf("IdentityOfPathLstat(reg/) = %v, want IsNotDir", err)
	}
	if _, err := OpenRegularNoFollow(roStage + sep); !IsNotDir(err) {
		t.Fatalf("OpenRegularNoFollow(reg/) = %v, want IsNotDir", err)
	}
	if _, _, err := ReadRegularNoFollow(roStage + sep); !IsNotDir(err) {
		t.Fatalf("ReadRegularNoFollow(reg/) = %v, want IsNotDir", err)
	}
	if err := SetPathModTime(roStage+sep, openMod); !IsNotDir(err) {
		t.Fatalf("SetPathModTime(reg/) = %v, want IsNotDir", err)
	}
	if err := LinkNoFollow(roStage+sep, filepath.Join(dir, "bad-link")); !IsNotDir(err) {
		t.Fatalf("LinkNoFollow(reg/, dst) = %v, want IsNotDir", err)
	}
	if err := LinkNoFollow(roStage, filepath.Join(dir, "bad-link")+sep); !IsNotDir(err) {
		t.Fatalf("LinkNoFollow(reg, dst/) = %v, want IsNotDir", err)
	}
	neverLock := filepath.Join(dir, "never-created.lock")
	if _, err := OpenExclNoFollow(neverLock+sep, 0o600); !IsNotDir(err) {
		t.Fatalf("OpenExclNoFollow(new.lock/) = %v, want IsNotDir", err)
	}
	if _, _, err := LstatWithIdentity(neverLock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenExclNoFollow(new.lock/) created file: %v", err)
	}

	// SetPathModTime updates a 0o444 regular file even while sharedReader is open.
	updatedMod := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	if err := SetPathModTime(roStage, updatedMod); err != nil {
		t.Fatalf("SetPathModTime(0444 with open reader): %v", err)
	}
	stAfter, _, err := StatWithIdentity(roStage)
	if err != nil || !stAfter.ModTime().Truncate(time.Second).Equal(updatedMod) {
		t.Fatalf("StatWithIdentity after SetPathModTime = (%v, %v), want %v", stAfter, err, updatedMod)
	}
	_ = sharedReader.Close()

	// SetPathModTime boundary rejections: empty, missing, directory, device, and symlink.
	if err := SetPathModTime("", updatedMod); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("SetPathModTime(\"\") = %v, want os.ErrNotExist", err)
	}
	if err := SetPathModTime(filepath.Join(dir, "absent"), updatedMod); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("SetPathModTime(absent) = %v, want os.ErrNotExist", err)
	}
	if err := SetPathModTime(dir, updatedMod); !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("SetPathModTime(dir) = %v, want EISDIR", err)
	}
	if err := SetPathModTime(os.DevNull, updatedMod); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("SetPathModTime(DevNull) = %v, want os.ErrInvalid", err)
	}

	// Symlink interactions for StatWithIdentity, LstatWithIdentity, SetPathModTime, and LinkNoFollow.
	symLink := filepath.Join(dir, "sym-to-ro")
	if err := os.Symlink(roStage, symLink); err == nil {
		fInfo, fID, err := StatWithIdentity(symLink)
		if err != nil || !fID.SameAs(openID) || fInfo.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("StatWithIdentity(symlink) = (%v, %+v, %v), want target identity", fInfo, fID, err)
		}
		lInfo, lID, err := LstatWithIdentity(symLink)
		if err != nil || lInfo.Mode()&os.ModeSymlink == 0 || lID.SameAs(openID) {
			t.Fatalf("LstatWithIdentity(symlink) = (%v, %+v, %v), want distinct ModeSymlink identity", lInfo, lID, err)
		}
		neverTime := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
		if err := SetPathModTime(symLink, neverTime); err == nil {
			t.Fatal("SetPathModTime(symlink) succeeded, want error")
		}
		stUnchanged, _, err := StatWithIdentity(roStage)
		if err != nil || !stUnchanged.ModTime().Truncate(time.Second).Equal(updatedMod) {
			t.Fatalf("symlink target mtime altered by SetPathModTime: (%v, %v)", stUnchanged, err)
		}

		// LinkNoFollow must reject symbolic link sources with os.ErrInvalid across all platforms.
		symHardDst := filepath.Join(dir, "sym-hard-dst")
		if err := LinkNoFollow(symLink, symHardDst); !errors.Is(err, os.ErrInvalid) {
			t.Fatalf("LinkNoFollow(symLink) = %v, want os.ErrInvalid", err)
		}
		if _, _, err := LstatWithIdentity(symHardDst); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("symHardDst created on rejected LinkNoFollow: %v", err)
		}

		// Directory symlink with trailing separator must not traverse in LstatWithIdentity or ChmodDir.
		realSubDir := filepath.Join(dir, "real-sub")
		if err := EnsureDir(realSubDir, SharedPerm{}); err != nil {
			t.Fatal(err)
		}
		symSubDir := filepath.Join(dir, "sym-sub")
		if err := os.Symlink(realSubDir, symSubDir); err != nil {
			t.Fatal(err)
		}
		if lDirInfo, _, err := LstatWithIdentity(symSubDir + string(os.PathSeparator)); err != nil || lDirInfo.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("LstatWithIdentity(symSubDir/) = (%v, %v), want ModeSymlink", lDirInfo, err)
		}
		if err := ChmodDir(symSubDir, 0o700); err == nil {
			t.Fatal("ChmodDir(symSubDir) succeeded, want error")
		}
		if err := ChmodDir(symSubDir+string(os.PathSeparator), 0o700); err == nil {
			t.Fatal("ChmodDir(symSubDir/) succeeded, want error")
		}

		dangling := filepath.Join(dir, "dangling-link")
		if err := os.Symlink(filepath.Join(dir, "missing-target"), dangling); err != nil {
			t.Fatal(err)
		}
		if _, _, err := StatWithIdentity(dangling); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("StatWithIdentity(dangling) = %v, want os.ErrNotExist", err)
		}
		if dInfo, dID, err := LstatWithIdentity(dangling); err != nil || !dID.Valid() || dInfo.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("LstatWithIdentity(dangling) = (%v, %+v, %v), want valid ModeSymlink", dInfo, dID, err)
		}
	}

	// LinkNoFollow, RenameExclusive, RenameDirReplaceEmpty, ChmodDir, OpenNonBlockRead, CheckSearchAccess, PathDeviceID.
	if err := LinkNoFollow("", filepath.Join(dir, "x")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("LinkNoFollow(\"\") = %v, want os.ErrNotExist", err)
	}
	hardDst := filepath.Join(dir, "hard-linked.tmp")
	if err := LinkNoFollow(roStage, hardDst); err != nil {
		t.Fatalf("LinkNoFollow: %v", err)
	}
	if err := LinkNoFollow(roStage, hardDst); !errors.Is(err, os.ErrExist) {
		t.Fatalf("duplicate LinkNoFollow = %v, want os.ErrExist", err)
	}
	// Hold an OpenSharedRead handle open on 0o444 hardDst while UnlinkOwnedOpenFile deletes it;
	// POSIX unlink disposition must make hardDst immediately absent and re-creatable before hardReader closes.
	hardReader, err := OpenSharedRead(hardDst)
	if err != nil {
		t.Fatalf("OpenSharedRead(hardDst): %v", err)
	}
	defer func() { _ = hardReader.Close() }()
	if err := UnlinkOwnedOpenFile(hardDst, nil, openID); err != nil {
		t.Fatalf("UnlinkOwnedOpenFile(0444 hardDst with open reader): %v", err)
	}
	if _, _, err := LstatWithIdentity(hardDst); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("LstatWithIdentity(hardDst) while reader open = %v, want os.ErrNotExist", err)
	}
	recreated, err := OpenExclNoFollow(hardDst, 0o644)
	if err != nil {
		t.Fatalf("OpenExclNoFollow(hardDst) while old reader open: %v", err)
	}
	_ = recreated.Close()
	_ = os.Remove(hardDst)
	_ = hardReader.Close()

	if err := RenameExclusive("", hardDst); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("RenameExclusive(\"\") = %v, want os.ErrNotExist", err)
	}
	exclSrc := filepath.Join(dir, "excl-src")
	if err := os.WriteFile(exclSrc, []byte("new-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RenameExclusive(exclSrc, roStage); !errors.Is(err, os.ErrExist) {
		t.Fatalf("RenameExclusive onto existing roStage = %v, want os.ErrExist", err)
	}
	exclDst := filepath.Join(dir, "excl-dst")
	if err := RenameExclusive(exclSrc, exclDst); err != nil {
		t.Fatalf("RenameExclusive onto absent exclDst: %v", err)
	}

	// RenameDirReplaceEmpty: replaces empty dir, rejects non-empty dir and non-dir source/destination.
	if err := RenameDirReplaceEmpty("", filepath.Join(dir, "d")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("RenameDirReplaceEmpty(\"\") = %v, want os.ErrNotExist", err)
	}
	if err := RenameDirReplaceEmpty(exclDst, filepath.Join(dir, "d")); !IsNotDir(err) {
		t.Fatalf("RenameDirReplaceEmpty(file src) = %v, want IsNotDir", err)
	}
	stageDir := filepath.Join(dir, "stage-dir")
	if err := EnsureDir(stageDir, SharedPerm{}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stageDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RenameDirReplaceEmpty(stageDir, exclDst); !IsNotDir(err) {
		t.Fatalf("RenameDirReplaceEmpty(onto file dst) = %v, want IsNotDir", err)
	}
	nonEmptyDir := filepath.Join(dir, "nonempty-dst")
	if err := EnsureDir(nonEmptyDir, SharedPerm{}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nonEmptyDir, "occupant"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RenameDirReplaceEmpty(stageDir, nonEmptyDir); !IsDirNotEmpty(err) && !errors.Is(err, os.ErrExist) {
		t.Fatalf("RenameDirReplaceEmpty(onto non-empty dir) = %v, want IsDirNotEmpty or ErrExist", err)
	}
	emptyDst := filepath.Join(dir, "empty-dst")
	if err := EnsureDir(emptyDst, SharedPerm{}); err != nil {
		t.Fatal(err)
	}
	if err := RenameDirReplaceEmpty(stageDir, emptyDst); err != nil {
		t.Fatalf("RenameDirReplaceEmpty(onto empty dir): %v", err)
	}
	if _, gotHead, err := ReadRegular(filepath.Join(emptyDst, "HEAD")); err != nil || string(gotHead) != "ref: refs/heads/main\n" {
		t.Fatalf("ReadRegular(emptyDst/HEAD) = (%q, %v)", gotHead, err)
	}

	// ChmodDir, OpenNonBlockRead, CheckSearchAccess, PathDeviceID.
	if err := ChmodDir("", 0o755); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("ChmodDir(\"\") = %v, want os.ErrInvalid", err)
	}
	if err := ChmodDir(exclDst, 0o755); !IsNotDir(err) {
		t.Fatalf("ChmodDir(file) = %v, want IsNotDir", err)
	}
	if err := ChmodDir(emptyDst, 0o755); err != nil {
		t.Fatalf("ChmodDir(emptyDst): %v", err)
	}

	nbFile, err := OpenNonBlockRead(exclDst)
	if err != nil {
		t.Fatalf("OpenNonBlockRead: %v", err)
	}
	_ = nbFile.Close()
	if _, err := OpenNonBlockRead(""); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenNonBlockRead(\"\") = %v, want os.ErrNotExist", err)
	}

	if ok, err := CheckSearchAccess(""); err != nil || ok {
		t.Fatalf("CheckSearchAccess(\"\") = (%v, %v), want (false, nil)", ok, err)
	}
	if ok, err := CheckSearchAccess(filepath.Join(dir, "absent")); err != nil || ok {
		t.Fatalf("CheckSearchAccess(absent) = (%v, %v), want (false, nil)", ok, err)
	}
	if ok, err := CheckSearchAccess(emptyDst); err != nil || !ok {
		t.Fatalf("CheckSearchAccess(emptyDst) = (%v, %v), want (true, nil)", ok, err)
	}

	if _, _, err := PathDeviceID(""); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("PathDeviceID(\"\") = %v, want os.ErrNotExist", err)
	}
	if _, _, err := PathDeviceID(filepath.Join(dir, "absent")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("PathDeviceID(absent) = %v, want os.ErrNotExist", err)
	}
	devA, hasDevA, err := PathDeviceID(dir)
	if err != nil {
		t.Fatalf("PathDeviceID(dir): %v", err)
	}
	devB, hasDevB, err := PathDeviceID(emptyDst)
	if err != nil {
		t.Fatalf("PathDeviceID(emptyDst): %v", err)
	}
	if hasDevA != hasDevB || (hasDevA && devA != devB) {
		t.Fatalf("same-filesystem PathDeviceID mismatch: (%d,%v) vs (%d,%v)", devA, hasDevA, devB, hasDevB)
	}

	// WindowsFiletimeTicks <-> TimeFromWindowsFiletimeTicks clamping and round-trip.
	if got := WindowsFiletimeTicks(time.Date(1500, 1, 1, 0, 0, 0, 0, time.UTC)); got != 1 {
		t.Fatalf("WindowsFiletimeTicks(1500) = %d, want 1", got)
	}
	if got := WindowsFiletimeTicks(time.Unix(-winEpochOffsetSecs, 0)); got != 1 {
		t.Fatalf("WindowsFiletimeTicks(1601-01-01) = %d, want 1", got)
	}
	sampleTS := time.Date(2026, 5, 1, 12, 34, 56, 789100, time.UTC)
	rtTS := TimeFromWindowsFiletimeTicks(WindowsFiletimeTicks(sampleTS))
	if !rtTS.Equal(sampleTS) {
		t.Fatalf("WindowsFiletimeTicks round-trip = %v, want %v", rtTS, sampleTS)
	}
}

type chunkedErrReader struct {
	data      []byte
	pos       int
	chunkSize int
	errAtEnd  error
}

func (r *chunkedErrReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		if r.errAtEnd != nil {
			return 0, r.errAtEnd
		}
		return 0, io.EOF
	}
	limit := min(len(p), max(1, r.chunkSize))
	rem := len(r.data) - r.pos
	n := copy(p[:min(limit, rem)], r.data[r.pos:])
	r.pos += n
	if r.pos >= len(r.data) && r.errAtEnd != nil {
		return n, r.errAtEnd
	}
	return n, nil
}

func TestReadAllSized(t *testing.T) {
	t.Parallel()

	// Empty reader with zero, negative, and positive hints returns non-nil empty slice.
	for _, hint := range []int64{-1, 0, 1, 4096} {
		got, err := ReadAllSized(bytes.NewReader(nil), hint)
		if err != nil || got == nil || len(got) != 0 {
			t.Fatalf("ReadAllSized(empty, hint=%d) = (%v, %v), want non-nil empty slice", hint, got, err)
		}
	}

	// Non-EOF errors propagate alongside read prefix across sizeHint == 0 and > 0.
	boom := errors.New("boom")
	for _, hint := range []int64{-1, 0, 3, 1024} {
		got, err := ReadAllSized(&chunkedErrReader{data: []byte("abcde"), chunkSize: 2, errAtEnd: boom}, hint)
		if !errors.Is(err, boom) || string(got) != "abcde" {
			t.Fatalf("ReadAllSized(err, hint=%d) = (%q, %v), want (\"abcde\", boom)", hint, string(got), err)
		}
	}

	// Oversized hints (> maxReadAllSizeHint, including math.MaxInt64) clamp safely without makeslice panic.
	for _, hugeHint := range []int64{maxReadAllSizeHint + 1024, math.MaxInt64} {
		got, err := ReadAllSized(bytes.NewReader([]byte("clamped-ok")), hugeHint)
		if err != nil || string(got) != "clamped-ok" {
			t.Fatalf("ReadAllSized(hugeHint=%d) = (%q, %v), want \"clamped-ok\"", hugeHint, string(got), err)
		}
	}

	// Property: arbitrary payload lengths, chunk sizes, and inaccurate/accurate hints match bytes.Equal.
	rapid.Check(t, func(rt *rapid.T) {
		payload := rapid.SliceOfN(rapid.Byte(), 0, 8192).Draw(rt, "payload")
		chunk := rapid.IntRange(1, 1024).Draw(rt, "chunk")
		hint := rapid.SampledFrom([]int64{
			-1,
			0,
			1,
			int64(len(payload)) / 2,
			int64(len(payload)),
			int64(len(payload)) + 64,
		}).Draw(rt, "hint")
		got, err := ReadAllSized(&chunkedErrReader{data: payload, chunkSize: chunk}, hint)
		if err != nil {
			rt.Fatalf("ReadAllSized(len=%d, chunk=%d, hint=%d): %v", len(payload), chunk, hint, err)
		}
		if got == nil || !bytes.Equal(got, payload) {
			rt.Fatalf("ReadAllSized mismatch: len(got)=%d want=%d", len(got), len(payload))
		}
	})
}

func TestReadDirAndExpandShortPath(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	subDir := filepath.Join(dir, "entries")
	if err := os.MkdirAll(filepath.Join(subDir, "b-dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"z-file", "a-file"} {
		if err := os.WriteFile(filepath.Join(subDir, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	entries, err := ReadDir(subDir)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", subDir, err)
	}
	gotNames := make([]string, 0, len(entries))
	for _, e := range entries {
		gotNames = append(gotNames, e.Name())
	}
	wantNames := []string{"a-file", "b-dir", "z-file"}
	if !slices.Equal(gotNames, wantNames) {
		t.Fatalf("ReadDir names = %v, want %v", gotNames, wantNames)
	}

	// Regular file and descendant under regular file must report IsNotDir and NOT os.ErrNotExist.
	regFile := filepath.Join(dir, "plain.txt")
	if err := os.WriteFile(regFile, []byte("plain"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadDir(regFile); !IsNotDir(err) || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadDir(regular) = %v, want IsNotDir and !os.ErrNotExist", err)
	}
	if _, err := ReadDir(regFile + string(os.PathSeparator)); !IsNotDir(err) || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadDir(regular+sep) = %v, want IsNotDir and !os.ErrNotExist", err)
	}
	if _, err := ReadDir(filepath.Join(regFile, "child")); !IsNotDir(err) || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadDir(regular/child) = %v, want IsNotDir and !os.ErrNotExist", err)
	}

	// Symlink to directory reads entries; symlink to regular file reports IsNotDir.
	dirLink := filepath.Join(dir, "dir-link")
	if err := os.Symlink(subDir, dirLink); err == nil {
		linkEntries, err := ReadDir(dirLink)
		if err != nil || len(linkEntries) != len(wantNames) {
			t.Fatalf("ReadDir(dir-link) = (%d entries, %v), want %d", len(linkEntries), err, len(wantNames))
		}
	}
	fileLink := filepath.Join(dir, "file-link")
	if err := os.Symlink(regFile, fileLink); err == nil {
		if _, err := ReadDir(fileLink); !IsNotDir(err) || errors.Is(err, os.ErrNotExist) {
			t.Fatalf("ReadDir(file-link) = %v, want IsNotDir and !os.ErrNotExist", err)
		}
		if _, err := ReadDir(fileLink + string(os.PathSeparator)); !IsNotDir(err) || errors.Is(err, os.ErrNotExist) {
			t.Fatalf("ReadDir(file-link+sep) = %v, want IsNotDir and !os.ErrNotExist", err)
		}
	}

	// RenameReplace over an open 1-character destination name (e.g. single-letter ref "a").
	oneCharDst := filepath.Join(dir, "a")
	oneCharSrc := filepath.Join(dir, "a.tmp")
	if err := WriteFileNoFollow(oneCharDst, []byte("v1"), 0o444); err != nil {
		t.Fatal(err)
	}
	openDst, err := OpenSharedRead(oneCharDst)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = openDst.Close() }()
	if err := WriteFileNoFollow(oneCharSrc, []byte("v2"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := RenameReplace(oneCharSrc, oneCharDst); err != nil {
		t.Fatalf("RenameReplace onto open 1-char destination: %v", err)
	}
	if _, got, err := ReadRegular(oneCharDst); err != nil || string(got) != "v2" {
		t.Fatalf("ReadRegular(1-char dst) = (%q, %v), want \"v2\"", got, err)
	}

	// Missing directory and empty path report os.ErrNotExist and NOT IsNotDir.
	for _, missing := range []string{"", filepath.Join(dir, "absent"), filepath.Join(dir, "absent", "nested")} {
		if _, err := ReadDir(missing); !errors.Is(err, os.ErrNotExist) || IsNotDir(err) {
			t.Fatalf("ReadDir(%q) = %v, want os.ErrNotExist and !IsNotDir", missing, err)
		}
	}

	// ExpandShortPath preserves empty strings, missing suffixes, and does not follow symlinks.
	if got := ExpandShortPath(""); got != "" {
		t.Fatalf("ExpandShortPath(\"\") = %q, want empty", got)
	}
	if got := ExpandShortPath(filepath.Join("rel", "sub")); got != filepath.Join("rel", "sub") {
		t.Fatalf("ExpandShortPath(rel/sub) = %q, want %q", got, filepath.Join("rel", "sub"))
	}
	expandedBase := ExpandShortPath(dir)
	missingTail := filepath.Join(dir, "no-such-a", "no-such-b")
	if got, want := ExpandShortPath(missingTail), filepath.Join(expandedBase, "no-such-a", "no-such-b"); got != want {
		t.Fatalf("ExpandShortPath(missingTail) = %q, want %q", got, want)
	}
	if _, err := os.Lstat(dirLink); err == nil {
		if got, want := ExpandShortPath(dirLink), filepath.Join(expandedBase, "dir-link"); got != want {
			t.Fatalf("ExpandShortPath(symlink) followed symlink: got %q, want %q", got, want)
		}
	}
}
