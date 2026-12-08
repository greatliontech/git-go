//go:build unix

package fsio

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestUnixUmaskEnsureDirAndFDHelpers(t *testing.T) {
	origUmask := syscall.Umask(0o077)
	defer syscall.Umask(origUmask)

	root := t.TempDir()
	umaskDir := filepath.Join(root, "umask-sub")
	if err := EnsureDir(umaskDir, SharedPerm{Kind: SharedPermUmask}); err != nil {
		t.Fatalf("EnsureDir(umask 0077): %v", err)
	}
	stUmask, err := os.Stat(umaskDir)
	if err != nil || stUmask.Mode().Perm() != 0o700 {
		t.Fatalf("EnsureDir mode under umask 0077 = %04o (%v), want 0700", stUmask.Mode().Perm(), err)
	}

	grpDir := filepath.Join(root, "grp-sub")
	if err := EnsureDir(grpDir, SharedPerm{Kind: SharedPermGroup}); err != nil {
		t.Fatalf("EnsureDir(SharedPermGroup): %v", err)
	}
	stGrp, err := os.Stat(grpDir)
	if err != nil || stGrp.Mode().Perm() != 0o770 || stGrp.Mode()&os.ModeSetgid == 0 {
		t.Fatalf("EnsureDir SharedPermGroup under 0077 = %v (perm=%04o), want setgid+0770", stGrp.Mode(), stGrp.Mode().Perm())
	}

	// FIFO non-regular file is rejected immediately without blocking by ReadRegular / ReadRegularNoFollow,
	// whereas ReadNonDir streams a FIFO writer to EOF (supporting process-substitution streams).
	fifoPath := filepath.Join(root, "named.pipe")
	if err := unix.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	if _, _, err := ReadRegular(fifoPath); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("ReadRegular(FIFO) = %v, want os.ErrInvalid", err)
	}
	if _, _, err := ReadRegularNoFollow(fifoPath); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("ReadRegularNoFollow(FIFO) = %v, want os.ErrInvalid", err)
	}
	if _, err := ReadDir(fifoPath); !IsNotDir(err) || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadDir(FIFO) = %v, want IsNotDir and !os.ErrNotExist", err)
	}
	var fifoWG sync.WaitGroup
	fifoWG.Add(1)
	defer fifoWG.Wait()
	go func() {
		defer fifoWG.Done()
		wf, wErr := os.OpenFile(fifoPath, os.O_WRONLY, 0)
		if wErr == nil {
			_, _ = wf.WriteString("[core]\n\tbare = true\n")
			_ = wf.Close()
		}
	}()
	if _, gotFIFO, err := ReadNonDir(fifoPath); err != nil || string(gotFIFO) != "[core]\n\tbare = true\n" {
		t.Fatalf("ReadNonDir(FIFO) = (%q, %v)", gotFIFO, err)
	}

	// SyncDir on a regular file fails because O_DIRECTORY is enforced.
	regFile := filepath.Join(root, "plain")
	if err := os.WriteFile(regFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SyncDir(regFile); err == nil {
		t.Fatal("SyncDir on regular file succeeded, want ENOTDIR")
	}

	// Unix HardLinkCount(os.FileInfo) and open-FD replacement fencing.
	openPath := filepath.Join(root, "open-owned")
	of, err := OpenExclNoFollow(openPath, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	oid, _, err := IdentityAndModeOfFile(of)
	if err != nil {
		_ = of.Close()
		t.Fatal(err)
	}
	hardLink := filepath.Join(root, "open-owned.hard")
	if err := os.Link(openPath, hardLink); err != nil {
		_ = of.Close()
		t.Fatal(err)
	}
	if stHard, err := os.Stat(openPath); err != nil || HardLinkCount(stHard) < 2 {
		_ = of.Close()
		t.Fatalf("HardLinkCount(stHard) = %d (%v), want >= 2", HardLinkCount(stHard), err)
	}
	_ = os.Remove(hardLink)
	if err := os.Remove(openPath); err != nil {
		_ = of.Close()
		t.Fatal(err)
	}
	if err := os.WriteFile(openPath, []byte("unix-competitor"), 0o600); err != nil {
		_ = of.Close()
		t.Fatal(err)
	}
	if err := UnlinkOwnedOpenFile(openPath, of, oid); err != nil {
		t.Fatalf("UnlinkOwnedOpenFile(open FD replaced): %v", err)
	}
	if gotComp, err := os.ReadFile(openPath); err != nil || string(gotComp) != "unix-competitor" {
		t.Fatalf("competitor file altered: (%q, %v)", gotComp, err)
	}

	// Test parentFD-scoped SetStagedFileModTimeAtParent and UnlinkOwnedAt.
	parentFD, err := unix.Open(grpDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(parentFD) }()

	const stagedName = ".tmp_stage"
	fd, err := unix.Openat(parentFD, stagedName, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(uintptr(fd), filepath.Join(grpDir, stagedName))
	var st unix.Stat_t
	if err := unix.Fstatat(parentFD, stagedName, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}

	wantMod := time.Date(2032, 3, 4, 5, 6, 7, 0, time.UTC)
	if err := SetStagedFileModTimeAtParent(parentFD, stagedName, uint64(st.Dev), uint64(st.Ino), wantMod); err != nil {
		_ = f.Close()
		t.Fatalf("SetStagedFileModTimeAtParent: %v", err)
	}
	if err := SetStagedFileModTimeAtParent(parentFD, stagedName, uint64(st.Dev), uint64(st.Ino)+1, wantMod); !errors.Is(err, ErrBrokenFence) {
		_ = f.Close()
		t.Fatalf("SetStagedFileModTimeAtParent(wrong ino) = %v, want ErrBrokenFence", err)
	}

	closeErr, unlinkErr := UnlinkOwnedAt(parentFD, stagedName, f, uint64(st.Dev), uint64(st.Ino))
	if closeErr != nil || unlinkErr != nil {
		t.Fatalf("UnlinkOwnedAt = (close=%v, unlink=%v), want nil", closeErr, unlinkErr)
	}
	if _, err := os.Lstat(filepath.Join(grpDir, stagedName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged file still present after UnlinkOwnedAt: %v", err)
	}

	// OpenNonBlockRead opens a fresh writerless FIFO immediately without blocking.
	noWriterFIFO := filepath.Join(root, "nowriter.pipe")
	if err := unix.Mkfifo(noWriterFIFO, 0o600); err != nil {
		t.Fatalf("Mkfifo(nowriter): %v", err)
	}
	nbDone := make(chan error, 1)
	go func() {
		f, oErr := OpenNonBlockRead(noWriterFIFO)
		if oErr == nil {
			_ = f.Close()
		}
		nbDone <- oErr
	}()
	select {
	case oErr := <-nbDone:
		if oErr != nil {
			t.Fatalf("OpenNonBlockRead(writerless FIFO): %v", oErr)
		}
	case <-time.After(250 * time.Millisecond):
		wf, wErr := os.OpenFile(noWriterFIFO, os.O_WRONLY, 0)
		if wErr == nil {
			_ = wf.Close()
		}
		<-nbDone
		t.Fatal("OpenNonBlockRead blocked on writerless FIFO (missing O_NONBLOCK)")
	}

	// ChmodDir preserves os.ModeSetgid and rejects directory symlinks (including trailing '/') without following.
	sgidDir := filepath.Join(root, "sgid-dir")
	if err := os.Mkdir(sgidDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := ChmodDir(sgidDir, 0o770|os.ModeSetgid); err != nil {
		t.Fatalf("ChmodDir(setgid): %v", err)
	}
	stSGID, err := os.Stat(sgidDir)
	if err != nil || stSGID.Mode().Perm() != 0o770 || stSGID.Mode()&os.ModeSetgid == 0 {
		t.Fatalf("ChmodDir mode = %v (%v), want setgid+0770", stSGID.Mode(), err)
	}
	symSGID := filepath.Join(root, "sym-sgid")
	if err := os.Symlink(sgidDir, symSGID); err != nil {
		t.Fatal(err)
	}
	if err := ChmodDir(symSGID, 0o700); err == nil {
		t.Fatal("ChmodDir on directory symlink succeeded, want error")
	}
	if err := ChmodDir(symSGID+"/", 0o700); err == nil {
		t.Fatal("ChmodDir on trailing-slash directory symlink succeeded, want error")
	}
	stAfterSymChmod, err := os.Stat(sgidDir)
	if err != nil || stAfterSymChmod.Mode().Perm() != 0o770 || stAfterSymChmod.Mode()&os.ModeSetgid == 0 {
		t.Fatalf("sgidDir mode mutated through trailing-slash symlink: %v (%v)", stAfterSymChmod.Mode(), err)
	}

	// fallbackRenameExclusive serializes concurrent directory callers (even with trailing '/') without overwriting.
	fbDst := filepath.Join(root, "fb-dst")
	var fbWG sync.WaitGroup
	var fbWins int
	var fbMu sync.Mutex
	for i := range 8 {
		fbWG.Add(1)
		go func(idx int) {
			defer fbWG.Done()
			src := filepath.Join(root, "fb-src-"+string(rune('a'+idx)))
			if err := os.Mkdir(src, 0o700); err != nil {
				t.Errorf("Mkdir: %v", err)
				return
			}
			dstArg := fbDst
			if idx%2 == 1 {
				dstArg = fbDst + "/"
			}
			err := fallbackRenameExclusive(src, dstArg)
			if err == nil {
				fbMu.Lock()
				fbWins++
				fbMu.Unlock()
			} else if !errors.Is(err, os.ErrExist) {
				t.Errorf("fallbackRenameExclusive(%d) = %v, want os.ErrExist", idx, err)
			} else {
				_ = os.Remove(src)
			}
		}(i)
	}
	fbWG.Wait()
	if fbWins != 1 {
		t.Fatalf("fallbackRenameExclusive wins = %d, want 1", fbWins)
	}
	if _, lErr := os.Lstat(fbDst + ".excl.lock"); !errors.Is(lErr, os.ErrNotExist) {
		t.Fatalf(".excl.lock leaked after fallbackRenameExclusive: %v", lErr)
	}

	if os.Geteuid() > 0 {
		noExecDir := filepath.Join(root, "no-exec")
		if err := os.Mkdir(noExecDir, 0o600); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(noExecDir, 0o700) }()
		if ok, err := CheckSearchAccess(noExecDir); err != nil || ok {
			t.Fatalf("CheckSearchAccess(0600 dir) = (%v, %v), want (false, nil)", ok, err)
		}
	}
}
