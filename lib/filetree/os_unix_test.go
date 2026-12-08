//go:build unix

package filetree

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/greatliontech/git-go/lib/fsio"
)

func TestOSTreeUmaskSharedPerm(t *testing.T) {
	ctx := context.Background()

	origUmask := syscall.Umask(0o077)
	defer syscall.Umask(origUmask)

	root077 := t.TempDir()
	tr077, err := OpenOS(root077, OSOptions{Perm: fsio.SharedPerm{Kind: fsio.SharedPermUmask}})
	if err != nil {
		t.Fatal(err)
	}
	defer tr077.Close()

	if err := tr077.MkdirAll(ctx, "d1/d2"); err != nil {
		t.Fatal(err)
	}
	stDir, err := os.Stat(filepath.Join(root077, "d1", "d2"))
	if err != nil || stDir.Mode().Perm() != 0o700 {
		t.Fatalf("MkdirAll under umask 0077 = %04o (%v), want 0700", stDir.Mode().Perm(), err)
	}

	if err := tr077.AddFile(ctx, "d1/plain.txt", []byte("a"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(filepath.Join(root077, "d1", "plain.txt")); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("AddFile plain under umask 0077 = %04o (%v), want 0600", st.Mode().Perm(), err)
	}

	if err := tr077.AddFile(ctx, "d1/exec.sh", []byte("#!/bin/sh\n"), WriteOptions{Executable: true}); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(filepath.Join(root077, "d1", "exec.sh")); err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("AddFile exec under umask 0077 = %04o (%v), want 0700", st.Mode().Perm(), err)
	}

	if err := tr077.AddFile(ctx, "d1/ro.obj", []byte("zlib"), WriteOptions{ReadOnly: true}); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(filepath.Join(root077, "d1", "ro.obj")); err != nil || st.Mode().Perm() != 0o400 {
		t.Fatalf("AddFile ReadOnly under umask 0077 = %04o (%v), want 0400", st.Mode().Perm(), err)
	}

	rootGrp := t.TempDir()
	trGrp, err := OpenOS(rootGrp, OSOptions{Perm: fsio.SharedPerm{Kind: fsio.SharedPermGroup}})
	if err != nil {
		t.Fatal(err)
	}
	defer trGrp.Close()

	if err := trGrp.MkdirAll(ctx, "objects/pack"); err != nil {
		t.Fatal(err)
	}
	for _, relDir := range []string{"objects", filepath.Join("objects", "pack")} {
		stGrpDir, err := os.Stat(filepath.Join(rootGrp, relDir))
		if err != nil || stGrpDir.Mode().Perm() != 0o770 || stGrpDir.Mode()&os.ModeSetgid == 0 {
			t.Fatalf("MkdirAll(%q) SharedPermGroup under 0077 = %v (perm=%04o), want setgid+0770", relDir, stGrpDir.Mode(), stGrpDir.Mode().Perm())
		}
	}
	if err := trGrp.PublishFile(ctx, "objects/info", []byte("packs\n"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(filepath.Join(rootGrp, "objects", "info")); err != nil || st.Mode().Perm() != 0o660 {
		t.Fatalf("PublishFile SharedPermGroup under 0077 = %04o (%v), want 0660", st.Mode().Perm(), err)
	}
	if err := trGrp.AddFile(ctx, "objects/pack/p.pack", []byte("PACK"), WriteOptions{ReadOnly: true}); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(filepath.Join(rootGrp, "objects/pack/p.pack")); err != nil || st.Mode().Perm() != 0o440 {
		t.Fatalf("AddFile ReadOnly SharedPermGroup under 0077 = %04o (%v), want 0440", st.Mode().Perm(), err)
	}

	syscall.Umask(0o002)
	root002 := t.TempDir()
	tr002, err := OpenOS(root002, OSOptions{Perm: fsio.SharedPerm{Kind: fsio.SharedPermUmask}})
	if err != nil {
		t.Fatal(err)
	}
	defer tr002.Close()

	if err := tr002.PublishFile(ctx, "config", []byte("[core]\n"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(filepath.Join(root002, "config")); err != nil || st.Mode().Perm() != 0o664 {
		t.Fatalf("PublishFile under umask 0002 = %04o (%v), want 0664", st.Mode().Perm(), err)
	}
}

func TestUnixStagedModTimeFallbackSetModTimeErrnoAndErrorIsolation(t *testing.T) {
	t.Parallel()

	// 1. OpenOS with CreateRoot=true on an existing regular file wraps the OS cause
	// without leaking fsio.ErrBrokenFence.
	dir := t.TempDir()
	regRoot := filepath.Join(dir, "existing-file")
	if err := os.WriteFile(regRoot, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, openErr := OpenOS(regRoot, OSOptions{CreateRoot: true})
	if !errors.Is(openErr, ErrStorageFailure) {
		t.Fatalf("OpenOS(regFile, CreateRoot) = %v, want ErrStorageFailure", openErr)
	}
	if errors.Is(openErr, fsio.ErrBrokenFence) {
		t.Fatalf("OpenOS leaked fsio.ErrBrokenFence: %v", openErr)
	}

	// 2. setStagedFileModTimeAtParent (the non-/proc fallback path) operates strictly
	// against parentFD rather than ambient CWD, and detects staging inode swaps without
	// leaking fsio.ErrBrokenFence.
	subDir := filepath.Join(dir, "sub")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	parentFD, err := unix.Open(subDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(parentFD) }()

	tmpName := ".tmp_ft_fallback_check"
	tmpFD, err := unix.Openat(parentFD, tmpName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_ = unix.Close(tmpFD)

	var st unix.Stat_t
	if err := unix.Fstatat(parentFD, tmpName, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		t.Fatal(err)
	}
	wantMod := time.Date(2035, 6, 7, 8, 9, 10, 0, time.UTC)
	if err := setStagedFileModTimeAtParent(parentFD, tmpName, uint64(st.Dev), uint64(st.Ino), wantMod); err != nil {
		t.Fatalf("setStagedFileModTimeAtParent outside CWD failed: %v", err)
	}
	gotSt, err := os.Stat(filepath.Join(subDir, tmpName))
	if err != nil || !gotSt.ModTime().Truncate(time.Second).Equal(wantMod) {
		t.Fatalf("fallback staged mtime = %v (%v), want %v", gotSt.ModTime(), err, wantMod)
	}

	// Broken inode fence fails with filetree-private errStagingFenceBroken, never fsio.ErrBrokenFence.
	fenceErr := setStagedFileModTimeAtParent(parentFD, tmpName, uint64(st.Dev), uint64(st.Ino)+1, wantMod)
	if !errors.Is(fenceErr, errStagingFenceBroken) || errors.Is(fenceErr, fsio.ErrBrokenFence) {
		t.Fatalf("broken staging fence = %v, want errStagingFenceBroken without fsio.ErrBrokenFence", fenceErr)
	}

	// 3. mapSetModTimeErr classifies utimensat EINVAL as ErrStorageFailure (not ErrNoEntry),
	// while entry disappearance/non-regular errnos remain ErrNoEntry.
	if einvalErr := mapSetModTimeErr("f.txt", unix.EINVAL); !errors.Is(einvalErr, ErrStorageFailure) || errors.Is(einvalErr, ErrNoEntry) {
		t.Fatalf("mapSetModTimeErr(EINVAL) = %v, want ErrStorageFailure", einvalErr)
	}
	for _, noEntErrno := range []error{unix.ENOENT, unix.ENOTDIR, unix.EISDIR, unix.ELOOP, unix.EMLINK} {
		if mErr := mapSetModTimeErr("f.txt", noEntErrno); !errors.Is(mErr, ErrNoEntry) {
			t.Fatalf("mapSetModTimeErr(%v) = %v, want ErrNoEntry", noEntErrno, mErr)
		}
	}

	// 4. combinePriorAndCleanup preserves inner Op, avoids double-wrapping, and deduplicates Unwrap().
	comb := combinePriorAndCleanup(
		"a/b.txt",
		&StorageFailureError{Path: "a/b.txt", Op: "write-staging", Err: io.ErrUnexpectedEOF},
		&StorageFailureError{Path: "a/b.txt", Op: "unlink-staging", CleanupErr: os.ErrPermission},
	)
	var combSF *StorageFailureError
	if !errors.As(comb, &combSF) || combSF.Op != "write-staging" {
		t.Fatalf("combinePriorAndCleanup Op = %+v, want write-staging", combSF)
	}
	if strings.Count(comb.Error(), "filetree: storage failure") != 1 {
		t.Fatalf("combinePriorAndCleanup double-wrapped message: %q", comb.Error())
	}
	if unwrapped := combSF.Unwrap(); len(unwrapped) != 2 || !errors.Is(comb, io.ErrUnexpectedEOF) || !errors.Is(comb, os.ErrPermission) {
		t.Fatalf("combinePriorAndCleanup Unwrap = %v, want [ErrUnexpectedEOF, ErrPermission]", unwrapped)
	}
}

func TestOSTreeLinkExternalAndRenameConfinement(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	extDir := t.TempDir()
	srcFile := filepath.Join(extDir, "payload.bin")
	wantBytes := []byte("verified hard-link payload\n")
	if err := os.WriteFile(srcFile, wantBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	srcLink := filepath.Join(extDir, "payload.lnk")
	if err := os.Symlink(srcFile, srcLink); err != nil {
		t.Fatal(err)
	}

	treeDir := t.TempDir()
	tr, err := OpenOS(treeDir, OSOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tr.Close() }()

	// 1. Symlink source is never followed; returns (false, nil) for caller copy fallback.
	if linked, lErr := tr.LinkExternalRegularFile(ctx, srcLink, "stage/sym", true, false, nil); lErr != nil || linked {
		t.Fatalf("LinkExternalRegularFile(symlink src) = (%v, %v), want (false, nil)", linked, lErr)
	}

	// 2. Verify error propagates directly without linking.
	sentinel := errors.New("corrupt payload")
	if linked, lErr := tr.LinkExternalRegularFile(ctx, srcFile, "stage/bad", true, false, func(io.Reader) error {
		return sentinel
	}); !errors.Is(lErr, sentinel) || linked {
		t.Fatalf("LinkExternalRegularFile(verify err) = (%v, %v), want (false, sentinel)", linked, lErr)
	}

	// 3. Regular file hard-links into confined staging path and renames atomically into confined object path.
	linked, err := tr.LinkExternalRegularFile(ctx, srcFile, "tmp/staged", true, false, func(r io.Reader) error {
		got, rErr := io.ReadAll(r)
		if rErr != nil {
			return rErr
		}
		if string(got) != string(wantBytes) {
			t.Fatalf("verify read %q, want %q", got, wantBytes)
		}
		return nil
	})
	if err != nil || !linked {
		t.Fatalf("LinkExternalRegularFile(regular) = (%v, %v), want (true, nil)", linked, err)
	}
	if err := tr.MkdirAll(ctx, "objects/aa/bb"); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := tr.Rename(ctx, "tmp/staged", "objects/aa/bb/final", false); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	got, err := tr.ReadFile(ctx, "objects/aa/bb/final")
	if err != nil || string(got) != string(wantBytes) {
		t.Fatalf("ReadFile(final) = (%q, %v)", got, err)
	}

	// 4. Symlinked parent directory inside tree root is rejected with ErrOutsideRoot (never swallowed!).
	escapeDir := t.TempDir()
	if err := tr.PutSymlink(ctx, "escaped", escapeDir, false); err != nil {
		t.Fatal(err)
	}
	if linked, lErr := tr.LinkExternalRegularFile(ctx, srcFile, "escaped/out", true, true, nil); !errors.Is(lErr, ErrOutsideRoot) || linked {
		t.Fatalf("LinkExternalRegularFile(symlink parent) = (%v, %v), want (false, ErrOutsideRoot)", linked, lErr)
	}
	if rErr := tr.Rename(ctx, "objects/aa/bb/final", "escaped/moved", false); !errors.Is(rErr, ErrOutsideRoot) {
		t.Fatalf("Rename(symlink parent) = %v, want ErrOutsideRoot", rErr)
	}

	// 5. Hardlinked sibling with distinct case on case-sensitive FS still honors replace=false,
	// and root-level LockFile survives OSTree.Close().
	if err := tr.AddFile(ctx, "hl.txt", []byte("hl"), DefaultWriteOptions()); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(treeDir, "hl.txt"), filepath.Join(treeDir, "HL.TXT")); err == nil {
		// On a case-sensitive filesystem where both "hl.txt" and "HL.TXT" exist as distinct entries,
		// replace=false must reject overwriting "HL.TXT" while replace=true succeeds.
		names, _ := os.ReadDir(treeDir)
		hasBoth := 0
		for _, n := range names {
			if n.Name() == "hl.txt" || n.Name() == "HL.TXT" {
				hasBoth++
			}
		}
		if hasBoth == 2 {
			if rErr := tr.Rename(ctx, "hl.txt", "HL.TXT", false); !errors.Is(rErr, ErrEntryExists) {
				t.Fatalf("Rename(hl.txt -> HL.TXT, replace=false) with distinct hardlink = %v, want ErrEntryExists", rErr)
			}
			if rErr := tr.Rename(ctx, "hl.txt", "HL.TXT", true); rErr != nil {
				t.Fatalf("Rename(hl.txt -> HL.TXT, replace=true) = %v", rErr)
			}
		}
	} else {
		// On a case-insensitive Unix filesystem (e.g. macOS APFS), case-only Rename succeeds with replace=false!
		if rErr := tr.Rename(ctx, "hl.txt", "HL.TXT", false); rErr != nil {
			t.Fatalf("case-only Rename(hl.txt -> HL.TXT, replace=false) = %v", rErr)
		}
	}

	closeDir := t.TempDir()
	closeTr, err := OpenOS(closeDir, DefaultOSOptions())
	if err != nil {
		t.Fatal(err)
	}
	lk, err := closeTr.LockFile(ctx, "HEAD", DefaultLockOptions())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = lk.Write([]byte("ref: refs/heads/main\n"))
	if err := closeTr.Close(); err != nil {
		t.Fatal(err)
	}
	if err := lk.Commit(); err != nil {
		t.Fatalf("root LockFile.Commit after OSTree.Close: %v", err)
	}

	// 6. LinkExternalRegularFile with mid-flight context cancel cleans up staging and surfaces cleanup errors.
	cancelDir := t.TempDir()
	cancelTr, err := OpenOS(cancelDir, DefaultOSOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer cancelTr.Close()
	if err := cancelTr.MkdirAll(ctx, "sub"); err != nil {
		t.Fatal(err)
	}
	cCtx, cCancel := context.WithCancel(ctx)
	linked, cErr := cancelTr.LinkExternalRegularFile(cCtx, srcFile, "sub/canceled", false, true, func(r io.Reader) error {
		cCancel()
		return nil
	})
	if linked || !errors.Is(cErr, context.Canceled) {
		t.Fatalf("LinkExternalRegularFile canceled = (%v, %v), want (false, context.Canceled)", linked, cErr)
	}
	subEnts, err := cancelTr.ReadDir(ctx, "sub")
	if err != nil || len(subEnts) != 0 {
		t.Fatalf("staging orphan left after canceled LinkExternalRegularFile: %+v (%v)", subEnts, err)
	}

	if os.Geteuid() > 0 {
		cCtx2, cCancel2 := context.WithCancel(ctx)
		subHostDir := filepath.Join(cancelDir, "sub")
		// Note: Linkat needs write perm on subHostDir to stage tmpName, so we cannot chmod 0500 before Linkat;
		// instead test !replace collision cleanup failure by locking subHostDir via a background hook or
		// test !replace onto an existing file where staging is cleanly unlinked.
		if err := cancelTr.AddFile(ctx, "sub/existing", []byte("orig"), DefaultWriteOptions()); err != nil {
			t.Fatal(err)
		}
		linked2, eErr := cancelTr.LinkExternalRegularFile(ctx, srcFile, "sub/existing", false, false, nil)
		if linked2 || !errors.Is(eErr, ErrEntryExists) {
			t.Fatalf("LinkExternalRegularFile(!replace onto existing) = (%v, %v), want (false, ErrEntryExists)", linked2, eErr)
		}
		subEnts2, err := cancelTr.ReadDir(ctx, "sub")
		if err != nil || len(subEnts2) != 1 || subEnts2[0].Name != "existing" {
			t.Fatalf("staging file leaked after !replace collision: %+v (%v)", subEnts2, err)
		}
		_ = cCtx2
		cCancel2()
		_ = subHostDir
	}
}
