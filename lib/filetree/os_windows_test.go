//go:build windows

package filetree

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestWindowsPathComponentConfinementAndReadOnlyReplacement(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rootDir := t.TempDir()
	tr, err := OpenOS(rootDir, DefaultOSOptions())
	if err != nil {
		t.Fatalf("OpenOS: %v", err)
	}
	defer func() { _ = tr.Close() }()

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	// Backslashes, colons, trailing dots/spaces, Win32 wildcards/control bytes,
	// and reserved DOS device names fail as ErrOutsideRoot ahead of cancellation.
	for _, bad := range []string{
		`a\b`,
		`..\escape`,
		`C:rel`,
		`file.txt:ads`,
		`dir/sub\leaf`,
		`trailing.`,
		`trailing `,
		`dir/trailing./leaf`,
		`NUL`,
		`con.txt`,
		`PRN .log`,
		`com1`,
		`lpt9.dat`,
		"COM\u00b9",
		`wild*card`,
		`quest?mark`,
		"ctrl\x07bell",
	} {
		if _, err := tr.Lstat(canceledCtx, bad); !errors.Is(err, ErrOutsideRoot) {
			t.Fatalf("Lstat(%q) on canceledCtx = %v, want ErrOutsideRoot", bad, err)
		}
		if err := tr.PublishFile(canceledCtx, bad, []byte("x"), DefaultWriteOptions()); !errors.Is(err, ErrOutsideRoot) {
			t.Fatalf("PublishFile(%q) on canceledCtx = %v, want ErrOutsideRoot", bad, err)
		}
		if _, err := tr.LockFile(canceledCtx, bad, DefaultLockOptions()); !errors.Is(err, ErrOutsideRoot) {
			t.Fatalf("LockFile(%q) on canceledCtx = %v, want ErrOutsideRoot", bad, err)
		}
	}

	// Read-only publication, atomic replacement via PublishFile and LockFile,
	// year-2300 SetModTime, and Rename over a read-only destination.
	farMod := time.Date(2300, 5, 6, 7, 8, 9, 0, time.UTC)
	if err := tr.AddFile(ctx, "objs/ro.bin", []byte("v1"), WriteOptions{
		CreateParents: true,
		ReadOnly:      true,
		ModTime:       farMod,
	}); err != nil {
		t.Fatalf("AddFile ro.bin: %v", err)
	}
	st, err := tr.Lstat(ctx, "objs/ro.bin")
	if err != nil || !st.ReadOnly || !st.ModTime.Truncate(time.Second).Equal(farMod) {
		t.Fatalf("Lstat(objs/ro.bin) = (%+v, %v), want ReadOnly and %v", st, err, farMod)
	}
	nextMod := time.Date(2301, 1, 2, 3, 4, 5, 0, time.UTC)
	if gotMod, err := tr.SetModTime(ctx, "objs/ro.bin", nextMod); err != nil || !gotMod.Equal(nextMod) {
		t.Fatalf("SetModTime(objs/ro.bin) = (%v, %v), want %v", gotMod, err, nextMod)
	}

	// SetModTime also succeeds when an external handle holds a writable file open with FILE_SHARE_READ only.
	if err := tr.AddFile(ctx, "objs/shared_read.bin", []byte("shared"), DefaultWriteOptions()); err != nil {
		t.Fatalf("AddFile shared_read.bin: %v", err)
	}
	sharedHostPath := filepath.Join(rootDir, "objs", "shared_read.bin")
	sharedPtr, err := windows.UTF16PtrFromString(sharedHostPath)
	if err != nil {
		t.Fatal(err)
	}
	readOnlyShareH, err := windows.CreateFile(sharedPtr, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("CreateFile(FILE_SHARE_READ): %v", err)
	}
	sharedMod := time.Date(2028, 3, 4, 5, 6, 7, 0, time.UTC)
	gotSharedMod, setErr := tr.SetModTime(ctx, "objs/shared_read.bin", sharedMod)
	_ = windows.CloseHandle(readOnlyShareH)
	if setErr != nil || !gotSharedMod.Equal(sharedMod) {
		t.Fatalf("SetModTime under FILE_SHARE_READ handle = (%v, %v), want %v", gotSharedMod, setErr, sharedMod)
	}

	lk, err := tr.LockFile(ctx, "objs/ro.bin", LockOptions{
		WriteOptions: WriteOptions{ReadOnly: true},
	})
	if err != nil {
		t.Fatalf("LockFile(objs/ro.bin): %v", err)
	}
	if _, err := lk.Write([]byte("v2")); err != nil {
		t.Fatalf("lk.Write: %v", err)
	}
	if err := lk.Commit(); err != nil {
		t.Fatalf("lk.Commit over read-only target: %v", err)
	}
	got, err := tr.ReadFile(ctx, "objs/ro.bin")
	if err != nil || string(got) != "v2" {
		t.Fatalf("ReadFile after LockFile.Commit = (%q, %v), want v2", got, err)
	}

	if err := tr.AddFile(ctx, "objs/src.bin", []byte("v3"), DefaultWriteOptions()); err != nil {
		t.Fatalf("AddFile src.bin: %v", err)
	}
	if err := tr.Rename(ctx, "objs/src.bin", "objs/ro.bin", true); err != nil {
		t.Fatalf("Rename over read-only destination: %v", err)
	}
	got3, err := tr.ReadFile(ctx, "objs/ro.bin")
	if err != nil || string(got3) != "v3" {
		t.Fatalf("ReadFile after Rename = (%q, %v), want v3", got3, err)
	}

	// External regular file hard-link + confined Rename.
	extDir := t.TempDir()
	extSrc := filepath.Join(extDir, "ext.bin")
	if err := os.WriteFile(extSrc, []byte("ext-payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	linked, err := tr.LinkExternalRegularFile(ctx, extSrc, "stage/ext", true, false, func(r io.Reader) error {
		b, rErr := io.ReadAll(r)
		if rErr != nil {
			return rErr
		}
		if string(b) != "ext-payload" {
			t.Fatalf("verify got %q, want ext-payload", b)
		}
		return nil
	})
	if err != nil || !linked {
		t.Fatalf("LinkExternalRegularFile = (%v, %v), want (true, nil)", linked, err)
	}
	if err := tr.MkdirAll(ctx, "final/dir"); err != nil {
		t.Fatal(err)
	}
	if err := tr.Rename(ctx, "stage/ext", "final/dir/ext.bin", false); err != nil {
		t.Fatalf("Rename staged external link: %v", err)
	}
	gotExt, err := tr.ReadFile(ctx, "final/dir/ext.bin")
	if err != nil || string(gotExt) != "ext-payload" {
		t.Fatalf("ReadFile(final/dir/ext.bin) = (%q, %v)", gotExt, err)
	}

	// Relative `..` directory symlink inside subdirectory + cross-kind symlink/file
	// atomic replacement + non-initial colon symlink escape confinement.
	if err := tr.AddFile(ctx, "realdir/inside.txt", []byte("inside"), WriteOptions{CreateParents: true}); err != nil {
		t.Fatal(err)
	}
	if err := tr.MkdirAll(ctx, "sub"); err != nil {
		t.Fatal(err)
	}
	if sErr := tr.PutSymlink(ctx, "sub/dirlnk", "../realdir", false); sErr == nil {
		gotInside, rErr := tr.ReadFile(ctx, "sub/dirlnk/inside.txt")
		if rErr != nil || string(gotInside) != "inside" {
			t.Fatalf("ReadFile through ../realdir directory symlink = (%q, %v)", gotInside, rErr)
		}
		// Replace regular file with directory symlink and back with regular file!
		if err := tr.AddFile(ctx, "swap", []byte("reg"), DefaultWriteOptions()); err != nil {
			t.Fatal(err)
		}
		if err := tr.PutSymlink(ctx, "swap", "realdir", true); err != nil {
			t.Fatalf("PutSymlink(directory target) over regular file: %v", err)
		}
		if err := tr.PublishFile(ctx, "swap", []byte("reg2"), DefaultWriteOptions()); err != nil {
			t.Fatalf("PublishFile over directory symlink: %v", err)
		}
		// Verbatim target preservation (no CWD expansion on C:rel or //server/share)
		// and colon/DOS-device rejection when traversing symlink segments!
		for i, badTarget := range []string{"a/../C:secret", "realdir/inside.txt:ads", "C:rel", "//server/share", "realdir/../NUL"} {
			lnk := filepath.ToSlash(filepath.Join("sub", "bad"+string(rune('0'+i))))
			if err := tr.PutSymlink(ctx, lnk, badTarget, true); err != nil {
				t.Fatalf("PutSymlink(%q -> %q): %v", lnk, badTarget, err)
			}
			gotTarget, rlErr := tr.Readlink(ctx, lnk)
			if rlErr != nil || gotTarget != badTarget {
				t.Fatalf("Readlink(%q) = (%q, %v), want %q", lnk, gotTarget, rlErr, badTarget)
			}
			if _, escErr := tr.ReadFile(ctx, lnk+"/leaf"); !errors.Is(escErr, ErrOutsideRoot) {
				t.Fatalf("ReadFile(%q/leaf) = %v, want ErrOutsideRoot", lnk, escErr)
			}
		}
	}

	// Case-only Rename and case-folded directory-into-self rejection.
	if err := tr.AddFile(ctx, "casefile.txt", []byte("case"), DefaultWriteOptions()); err != nil {
		t.Fatal(err)
	}
	if err := tr.Rename(ctx, "casefile.txt", "CASEFILE.TXT", false); err != nil {
		t.Fatalf("case-only file Rename: %v", err)
	}
	if err := tr.MkdirAll(ctx, "casedir/child"); err != nil {
		t.Fatal(err)
	}
	if err := tr.Rename(ctx, "casedir", "CASEDIR/sub", false); !errors.Is(err, ErrEntryExists) {
		t.Fatalf("Rename(casedir -> CASEDIR/sub) = %v, want ErrEntryExists", err)
	}
	if err := tr.Rename(ctx, "casedir", "CASEDIR", false); err != nil {
		t.Fatalf("case-only dir Rename: %v", err)
	}

	// Root-level LockFile owns its duplicated parent handle if OSTree.Close() runs first.
	closeRootDir := t.TempDir()
	closeTr, err := OpenOS(closeRootDir, DefaultOSOptions())
	if err != nil {
		t.Fatal(err)
	}
	rootLk, err := closeTr.LockFile(ctx, "HEAD", DefaultLockOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rootLk.Write([]byte("ref: refs/heads/main\n")); err != nil {
		t.Fatal(err)
	}
	if err := closeTr.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rootLk.Commit(); err != nil {
		t.Fatalf("root LockFile.Commit after OSTree.Close: %v", err)
	}

	// Reparse buffer round-trip and malformed/zero-length/odd-offset safety (no panic / checkptr misalignment).
	for _, tgt := range []string{"../realdir", "a/b/c", "//server/share", "C:rel"} {
		enc, eErr := encodeWinSymlinkReparseBuffer(tgt)
		if eErr != nil {
			t.Fatalf("encodeWinSymlinkReparseBuffer(%q): %v", tgt, eErr)
		}
		dec, dErr := decodeWinSymlinkReparseBuffer(enc, "lnk")
		if dErr != nil || dec != tgt {
			t.Fatalf("decodeWinSymlinkReparseBuffer(%q) = (%q, %v)", tgt, dec, dErr)
		}
	}

	// Zero-length header-only buffer (`len == 20`, `SubstituteNameLength == 0`) must return ErrStorageFailure without panicking!
	zeroBuf := make([]byte, 20)
	binary.LittleEndian.PutUint32(zeroBuf[0:4], windows.IO_REPARSE_TAG_SYMLINK)
	if _, zErr := decodeWinSymlinkReparseBuffer(zeroBuf, "lnk"); !errors.Is(zErr, ErrStorageFailure) {
		t.Fatalf("decodeWinSymlinkReparseBuffer(zero-length) = %v, want ErrStorageFailure", zErr)
	}

	// Odd-offset UTF-16 payload must decode cleanly without misaligned pointer casts!
	oddBuf := make([]byte, 20+1+4)
	binary.LittleEndian.PutUint32(oddBuf[0:4], windows.IO_REPARSE_TAG_SYMLINK)
	binary.LittleEndian.PutUint16(oddBuf[8:10], 1)
	binary.LittleEndian.PutUint16(oddBuf[10:12], 4)
	binary.LittleEndian.PutUint32(oddBuf[16:20], 1)
	binary.LittleEndian.PutUint16(oddBuf[21:23], 'o')
	binary.LittleEndian.PutUint16(oddBuf[23:25], 'k')
	if gotOdd, oErr := decodeWinSymlinkReparseBuffer(oddBuf, "lnk"); oErr != nil || gotOdd != "ok" {
		t.Fatalf("decodeWinSymlinkReparseBuffer(odd-offset) = (%q, %v), want (\"ok\", nil)", gotOdd, oErr)
	}
}
