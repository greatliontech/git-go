//go:build unix

package fsio

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// FileIdentity captures the OS-level identity of a file or directory entry for
// ownership fencing. Compare values exclusively via [FileIdentity.SameAs].
type FileIdentity struct {
	_        [0]func()
	dev, ino uint64
	valid    bool
}

// Valid reports whether id carries a captured file identity.
func (id FileIdentity) Valid() bool { return id.valid }

// SameAs reports whether id and other carry the same valid file identity.
func (id FileIdentity) SameAs(other FileIdentity) bool {
	return id.valid && other.valid && id.dev == other.dev && id.ino == other.ino
}

// IdentityAndModeOfFile returns f's captured file identity and permission bits
// (mode & 0o777).
func IdentityAndModeOfFile(f *os.File) (FileIdentity, os.FileMode, error) {
	if f == nil {
		return FileIdentity{}, 0, os.ErrInvalid
	}
	info, err := f.Stat()
	if err != nil {
		return FileIdentity{}, 0, err
	}
	return identityOfFileInfo(info), info.Mode() & 0o777, nil
}

// IdentityOfPathLstat captures the file identity of path via os.Lstat without
// following a trailing symlink.
func IdentityOfPathLstat(path string) (FileIdentity, error) {
	_, id, err := LstatWithIdentity(path)
	return id, err
}

func platformExpandShortPath(path string) string {
	if path == "" {
		return ""
	}
	return filepath.Clean(path)
}

func platformStatWithIdentity(path string) (os.FileInfo, FileIdentity, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, FileIdentity{}, err
	}
	return info, identityOfFileInfo(info), nil
}

func platformLstatWithIdentity(path string) (os.FileInfo, FileIdentity, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, FileIdentity{}, err
	}
	return info, identityOfFileInfo(info), nil
}

// identityOfFileInfo extracts the (dev, ino) file identity from info when
// backed by *syscall.Stat_t.
func identityOfFileInfo(info os.FileInfo) FileIdentity {
	if info == nil {
		return FileIdentity{}
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		return FileIdentity{dev: uint64(st.Dev), ino: uint64(st.Ino), valid: true}
	}
	return FileIdentity{}
}

// OpenExclNoFollow exclusively creates a new regular file at path without
// following symlinks.
func OpenExclNoFollow(path string, mode os.FileMode) (*os.File, error) {
	trimmed, hadSep := splitTrailingSeparators(path)
	if hadSep {
		if _, _, stErr := platformLstatWithIdentity(trimmed); stErr == nil {
			return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrExist}
		}
		return nil, NotDirError("open", path)
	}
	fd, err := unix.Open(trimmed, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, uint32(mode&0o777))
	if err != nil {
		if errors.Is(err, unix.EEXIST) {
			return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrExist}
		}
		if IsSymlinkLoop(err) || IsTooManyLinks(err) {
			if _, stErr := os.Lstat(trimmed); stErr == nil {
				return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrExist}
			}
		}
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), trimmed), nil
}

func openAndReadRegular(path string, noFollow bool) (os.FileInfo, []byte, error) {
	if noFollow {
		f, err := platformOpenRegularNoFollow(path)
		if err != nil {
			return nil, nil, err
		}
		defer func() { _ = f.Close() }()
		info, err := f.Stat()
		if err != nil {
			return nil, nil, err
		}
		raw, err := ReadAllSized(f, regularFileSizeHint(info))
		if err != nil {
			return nil, nil, err
		}
		return info, raw, nil
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		if info.IsDir() {
			return nil, nil, &os.PathError{Op: "read", Path: path, Err: unix.EISDIR}
		}
		return nil, nil, &os.PathError{Op: "read", Path: path, Err: os.ErrInvalid}
	}
	raw, err := ReadAllSized(f, regularFileSizeHint(info))
	if err != nil {
		return nil, nil, err
	}
	return info, raw, nil
}

func platformOpenRegularNoFollow(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)

	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		if info.IsDir() {
			return nil, &os.PathError{Op: "open", Path: path, Err: unix.EISDIR}
		}
		return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrInvalid}
	}
	return f, nil
}

func platformOpenSharedRead(path string) (*os.File, error) {
	return os.Open(path)
}

func platformOpenDir(dir string) (*os.File, error) {
	if dir == "" {
		return nil, &os.PathError{Op: "open", Path: dir, Err: unix.ENOENT}
	}
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: dir, Err: err}
	}
	return os.NewFile(uintptr(fd), dir), nil
}

func platformOpenNonBlockRead(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}

func platformSetPathModTime(path string, modTime time.Time) error {
	f, err := platformOpenRegularNoFollow(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return SetOpenFileModTime(f, modTime)
}

func platformLinkNoFollow(oldpath, newpath string) error {
	if oldpath == "" || newpath == "" {
		return &os.LinkError{Op: "linkat", Old: oldpath, New: newpath, Err: unix.ENOENT}
	}
	srcInfo, srcID, err := platformLstatWithIdentity(oldpath)
	if err != nil {
		return &os.LinkError{Op: "linkat", Old: oldpath, New: newpath, Err: err}
	}
	if srcInfo.Mode()&os.ModeSymlink != 0 {
		return &os.LinkError{Op: "linkat", Old: oldpath, New: newpath, Err: os.ErrInvalid}
	}
	if err := unix.Linkat(unix.AT_FDCWD, oldpath, unix.AT_FDCWD, newpath, 0); err != nil {
		if errors.Is(err, unix.EEXIST) {
			return &os.LinkError{Op: "linkat", Old: oldpath, New: newpath, Err: os.ErrExist}
		}
		return &os.LinkError{Op: "linkat", Old: oldpath, New: newpath, Err: err}
	}
	if vErr := verifyPostLinkIdentity(oldpath, newpath, srcID); vErr != nil {
		return &os.LinkError{Op: "linkat", Old: oldpath, New: newpath, Err: vErr}
	}
	return nil
}

// ChmodCreatedDirFD applies perm via [CalcSharedPerm] to a newly created
// directory descriptor while preserving any kernel-inherited setgid bit.
func ChmodCreatedDirFD(dirFD int, perm SharedPerm) error {
	if perm.IsUmask() {
		return nil
	}
	var st unix.Stat_t
	if err := unix.Fstat(dirFD, &st); err != nil {
		return err
	}
	targetMode := CalcSharedPerm(perm, os.FileMode(st.Mode&0o777), true)
	rawPerm := uint32(targetMode.Perm()) | uint32(st.Mode&unix.S_ISGID)
	if targetMode&os.ModeSetgid != 0 {
		rawPerm |= unix.S_ISGID
	}
	return unix.Fchmod(dirFD, rawPerm)
}

func platformChmodDir(dir string, mode os.FileMode) error {
	dirFD, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return &os.PathError{Op: "chmod", Path: dir, Err: err}
	}
	defer func() { _ = unix.Close(dirFD) }()
	rawPerm := uint32(mode.Perm())
	if mode&os.ModeSetgid != 0 {
		rawPerm |= unix.S_ISGID
	}
	if err := unix.Fchmod(dirFD, rawPerm); err != nil {
		return &os.PathError{Op: "chmod", Path: dir, Err: err}
	}
	return nil
}

func chmodCreatedDir(dir string, perm SharedPerm) error {
	trimmed := trimTrailingSeparators(dir)
	dirFD, err := unix.Open(trimmed, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return &os.PathError{Op: "open", Path: dir, Err: err}
	}
	defer func() { _ = unix.Close(dirFD) }()
	if err := ChmodCreatedDirFD(dirFD, perm); err != nil {
		return &os.PathError{Op: "chmod", Path: dir, Err: err}
	}
	return nil
}

func platformCheckSearchAccess(path string) (bool, error) {
	err := unix.Access(path, unix.X_OK)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, unix.ENOENT) ||
		errors.Is(err, unix.ENOTDIR) ||
		errors.Is(err, unix.EACCES) ||
		errors.Is(err, unix.EPERM) ||
		errors.Is(err, unix.ELOOP) ||
		errors.Is(err, unix.EINVAL) ||
		errors.Is(err, unix.ENAMETOOLONG) {
		return false, nil
	}
	return false, &os.PathError{Op: "access", Path: path, Err: err}
}

func platformPathDeviceID(path string) (uint64, bool, error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return 0, false, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	return uint64(st.Dev), true, nil
}

// VerifyDirEntryIdentity checks without following symlinks that name inside
// dirFD still refers to the inode (dev, ino), returning [ErrBrokenFence] if the
// entry disappeared, its parent is not a directory, or its (dev, ino) changed.
func VerifyDirEntryIdentity(dirFD int, name string, dev, ino uint64) error {
	var st unix.Stat_t
	if err := unix.Fstatat(dirFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) {
			return ErrBrokenFence
		}
		return err
	}
	if uint64(st.Dev) != dev || uint64(st.Ino) != ino {
		return ErrBrokenFence
	}
	return nil
}

// VerifyOwnedIdentity checks without following symlinks that path still refers
// to id, returning [ErrBrokenFence] if path disappeared or changed inode.
func VerifyOwnedIdentity(path string, id FileIdentity) error {
	if !id.valid {
		return nil
	}
	trimmed := trimTrailingSeparators(path)
	dirFD, err := unix.Open(filepath.Dir(trimmed), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) {
			return ErrBrokenFence
		}
		return &os.PathError{Op: "open", Path: filepath.Dir(trimmed), Err: err}
	}
	defer func() { _ = unix.Close(dirFD) }()
	return VerifyDirEntryIdentity(dirFD, filepath.Base(trimmed), id.dev, id.ino)
}

// SetStagedFileModTimeAtParent updates the access and modification timestamps
// of name inside parentFD without following symlinks after verifying that name
// still has identity (dev, ino).
func SetStagedFileModTimeAtParent(parentFD int, name string, dev, ino uint64, modTime time.Time) error {
	if err := VerifyDirEntryIdentity(parentFD, name, dev, ino); err != nil {
		return err
	}
	ts := []unix.Timespec{
		{Sec: modTime.Unix(), Nsec: int64(modTime.Nanosecond())},
		{Sec: modTime.Unix(), Nsec: int64(modTime.Nanosecond())},
	}
	return unix.UtimesNanoAt(parentFD, name, ts, unix.AT_SYMLINK_NOFOLLOW)
}

// SetStagedFileModTime updates the access and modification timestamps of an
// open staging file via /proc/self/fd when available, falling back to
// [SetStagedFileModTimeAtParent] against parentFD.
func SetStagedFileModTime(parentFD int, name string, openFile *os.File, dev, ino uint64, modTime time.Time) error {
	if openFile != nil {
		ts := []unix.Timespec{
			{Sec: modTime.Unix(), Nsec: int64(modTime.Nanosecond())},
			{Sec: modTime.Unix(), Nsec: int64(modTime.Nanosecond())},
		}
		procErr := unix.UtimesNano("/proc/self/fd/"+strconv.Itoa(int(openFile.Fd())), ts)
		if procErr == nil {
			return nil
		}
		if !errors.Is(procErr, unix.ENOENT) && !errors.Is(procErr, unix.ENOTDIR) && !errors.Is(procErr, unix.ENOSYS) {
			return procErr
		}
	}
	return SetStagedFileModTimeAtParent(parentFD, name, dev, ino, modTime)
}

// SetOpenFileModTime sets f's access and modification timestamps directly on
// the open file descriptor without following symlinks at f.Name().
func SetOpenFileModTime(f *os.File, modTime time.Time) error {
	if f == nil {
		return os.ErrInvalid
	}
	ts := []unix.Timespec{
		{Sec: modTime.Unix(), Nsec: int64(modTime.Nanosecond())},
		{Sec: modTime.Unix(), Nsec: int64(modTime.Nanosecond())},
	}
	procErr := unix.UtimesNano("/proc/self/fd/"+strconv.Itoa(int(f.Fd())), ts)
	if procErr == nil {
		return nil
	}
	if !errors.Is(procErr, unix.ENOENT) && !errors.Is(procErr, unix.ENOTDIR) && !errors.Is(procErr, unix.ENOSYS) {
		return procErr
	}
	id, _, err := IdentityAndModeOfFile(f)
	if err != nil {
		return err
	}
	trimmed := trimTrailingSeparators(f.Name())
	dirFD, err := unix.Open(filepath.Dir(trimmed), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) {
			return ErrBrokenFence
		}
		return &os.PathError{Op: "open", Path: filepath.Dir(trimmed), Err: err}
	}
	defer func() { _ = unix.Close(dirFD) }()
	return SetStagedFileModTimeAtParent(dirFD, filepath.Base(trimmed), id.dev, id.ino, modTime)
}

// UnlinkOwnedAt closes openFile (if non-nil) and unlinks name from dirFD if and
// only if name still exists at dirFD with exact identity (dev, ino).
// Missing entries and replaced entries with different (dev, ino) are left
// untouched and return nil unlinkErr.
func UnlinkOwnedAt(dirFD int, name string, openFile *os.File, dev, ino uint64) (closeErr, unlinkErr error) {
	if openFile != nil {
		if err := openFile.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			closeErr = err
		}
	}
	if err := VerifyDirEntryIdentity(dirFD, name, dev, ino); err == nil {
		if uErr := unix.Unlinkat(dirFD, name, 0); uErr != nil && !errors.Is(uErr, unix.ENOENT) && !errors.Is(uErr, os.ErrNotExist) {
			return closeErr, uErr
		}
	} else if !errors.Is(err, ErrBrokenFence) {
		return closeErr, err
	}
	return closeErr, nil
}

// UnlinkOwnedOpenFile closes openFile (if non-nil) and unlinks path if and only
// if path still refers to id (or unconditionally when !id.Valid()).
// Missing entries and out-of-band replacements are preserved without error.
func UnlinkOwnedOpenFile(path string, openFile *os.File, id FileIdentity) error {
	defer func() {
		if openFile != nil {
			_ = openFile.Close()
		}
	}()
	trimmed := trimTrailingSeparators(path)
	dirFD, err := unix.Open(filepath.Dir(trimmed), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return &os.PathError{Op: "open", Path: filepath.Dir(trimmed), Err: err}
	}
	defer func() { _ = unix.Close(dirFD) }()

	base := filepath.Base(trimmed)
	if id.valid {
		_, uErr := UnlinkOwnedAt(dirFD, base, openFile, id.dev, id.ino)
		openFile = nil
		if uErr != nil {
			return &os.PathError{Op: "unlinkat", Path: path, Err: uErr}
		}
		return nil
	}
	var st unix.Stat_t
	if err := unix.Fstatat(dirFD, base, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return &os.PathError{Op: "fstatat", Path: path, Err: err}
	}
	if err := unix.Unlinkat(dirFD, base, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return &os.PathError{Op: "unlinkat", Path: path, Err: err}
	}
	return nil
}

// HardLinkCount returns the hardlink count of fi when available, or 1 otherwise.
func HardLinkCount(fi os.FileInfo) uint64 {
	if fi == nil {
		return 0
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st != nil {
		return uint64(st.Nlink)
	}
	return 1
}

func pathHardLinkCount(path string, fi os.FileInfo) uint64 {
	if fi != nil {
		return HardLinkCount(fi)
	}
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return HardLinkCount(info)
}

func platformStatStamp(path string) (os.FileInfo, FileStamp, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, FileStamp{}, err
	}
	return info, stampOfFileInfo(info), nil
}

func platformOpenFileStamp(f *os.File) (os.FileInfo, FileStamp, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, FileStamp{}, err
	}
	return info, stampOfFileInfo(info), nil
}

func stampOfFileInfo(info os.FileInfo) FileStamp {
	if info == nil {
		return FileStamp{}
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return FileStamp{}
	}
	mt := info.ModTime()
	return FileStamp{
		Valid:    true,
		DeviceID: uint64(st.Dev),
		Inode:    uint64(st.Ino),
		Size:     info.Size(),
		ModSec:   mt.Unix(),
		ModNsec:  int32(mt.Nanosecond()),
	}
}

func readDirNamesNoFollow(dir string, wantID FileIdentity) ([]string, error) {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: dir, Err: err}
	}
	f := os.NewFile(uintptr(fd), dir)
	defer func() { _ = f.Close() }()
	info, stErr := f.Stat()
	if stErr != nil {
		return nil, stErr
	}
	gotID := identityOfFileInfo(info)
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || (wantID.Valid() && !gotID.SameAs(wantID)) {
		return nil, ErrBrokenFence
	}
	return f.Readdirnames(-1)
}
