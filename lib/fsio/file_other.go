//go:build !unix && !windows

package fsio

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// FileIdentity captures the OS-level identity of a file or directory entry for
// ownership fencing. Compare values exclusively via [FileIdentity.SameAs].
type FileIdentity struct {
	_     [0]func()
	info  os.FileInfo
	valid bool
}

// Valid reports whether id carries a captured file identity.
func (id FileIdentity) Valid() bool { return id.valid }

// SameAs reports whether id and other carry the same valid file identity.
func (id FileIdentity) SameAs(other FileIdentity) bool {
	return id.valid && other.valid && os.SameFile(id.info, other.info)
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
	if err != nil {
		return FileIdentity{}, err
	}
	if !id.valid {
		return FileIdentity{}, os.ErrNotExist
	}
	return id, nil
}

func platformStatWithIdentity(path string) (os.FileInfo, FileIdentity, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, FileIdentity{}, err
	}
	return info, identityOfFileInfo(info), nil
}

func platformLstatWithIdentity(path string) (os.FileInfo, FileIdentity, error) {
	info, err := os.Lstat(trimTrailingSeparators(path))
	if err != nil {
		return nil, FileIdentity{}, err
	}
	return info, identityOfFileInfo(info), nil
}

func platformExpandShortPath(path string) string {
	if path == "" {
		return ""
	}
	return filepath.Clean(path)
}

func platformOpenDir(dir string) (*os.File, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	info, stErr := f.Stat()
	if stErr != nil {
		_ = f.Close()
		return nil, stErr
	}
	if !info.IsDir() {
		_ = f.Close()
		return nil, NotDirError("readdir", dir)
	}
	return f, nil
}

// identityOfFileInfo extracts the file identity from info.
func identityOfFileInfo(info os.FileInfo) FileIdentity {
	if info == nil || !os.SameFile(info, info) {
		return FileIdentity{}
	}
	return FileIdentity{info: info, valid: true}
}

// OpenExclNoFollow exclusively creates a new regular file at path without
// following a trailing symlink.
func OpenExclNoFollow(path string, mode os.FileMode) (*os.File, error) {
	trimmed, hadSep := splitTrailingSeparators(path)
	if hadSep {
		if _, _, stErr := platformLstatWithIdentity(trimmed); stErr == nil {
			return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrExist}
		}
		return nil, NotDirError("open", path)
	}
	if _, err := os.Lstat(trimmed); err == nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrExist}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	f, err := os.OpenFile(trimmed, os.O_RDWR|os.O_CREATE|os.O_EXCL, mode&0o777)
	if err != nil {
		return nil, err
	}
	fInfo, stErr := f.Stat()
	if stErr != nil {
		_ = f.Close()
		return nil, stErr
	}
	lstatInfo, lErr := os.Lstat(trimmed)
	if lErr != nil {
		_ = f.Close()
		if errors.Is(lErr, os.ErrNotExist) {
			return nil, ErrBrokenFence
		}
		return nil, lErr
	}
	if lstatInfo.Mode()&os.ModeSymlink != 0 || !os.SameFile(fInfo, lstatInfo) {
		_ = f.Close()
		return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrExist}
	}
	return f, nil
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
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()

	fInfo, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !fInfo.Mode().IsRegular() {
		if fInfo.IsDir() {
			return nil, nil, &os.PathError{Op: "read", Path: path, Err: syscall.EISDIR}
		}
		return nil, nil, &os.PathError{Op: "read", Path: path, Err: os.ErrInvalid}
	}
	raw, err := ReadAllSized(f, regularFileSizeHint(fInfo))
	if err != nil {
		return nil, nil, err
	}
	return fInfo, raw, nil
}

func platformOpenRegularNoFollow(path string) (*os.File, error) {
	info, lstatID, err := platformLstatWithIdentity(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrInvalid}
	}
	if !info.Mode().IsRegular() {
		if info.IsDir() {
			return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EISDIR}
		}
		return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrInvalid}
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	fInfo, stErr := f.Stat()
	if stErr != nil {
		_ = f.Close()
		return nil, stErr
	}
	if !fInfo.Mode().IsRegular() || (lstatID.Valid() && !identityOfFileInfo(fInfo).SameAs(lstatID)) {
		_ = f.Close()
		return nil, ErrBrokenFence
	}
	return f, nil
}

func platformOpenSharedRead(path string) (*os.File, error) {
	return os.Open(path)
}

func platformOpenNonBlockRead(path string) (*os.File, error) {
	return os.Open(path)
}

func platformSetPathModTime(path string, modTime time.Time) error {
	if path == "" {
		return &os.PathError{Op: "chtimes", Path: path, Err: syscall.ENOENT}
	}
	info, id, err := platformLstatWithIdentity(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return &os.PathError{Op: "chtimes", Path: path, Err: os.ErrInvalid}
	}
	if !info.Mode().IsRegular() {
		if info.IsDir() {
			return &os.PathError{Op: "chtimes", Path: path, Err: syscall.EISDIR}
		}
		return &os.PathError{Op: "chtimes", Path: path, Err: os.ErrInvalid}
	}
	if err := VerifyOwnedIdentity(path, id); err != nil {
		return err
	}
	err = os.Chtimes(path, modTime, modTime)
	if err != nil && errors.Is(err, os.ErrPermission) && info.Mode()&0o200 == 0 {
		if chErr := os.Chmod(path, 0o600); chErr == nil {
			retryErr := os.Chtimes(path, modTime, modTime)
			if VerifyOwnedIdentity(path, id) == nil {
				_ = os.Chmod(path, info.Mode()&0o777)
			}
			return retryErr
		}
	}
	return err
}

func platformLinkNoFollow(oldpath, newpath string) error {
	if oldpath == "" || newpath == "" {
		return &os.LinkError{Op: "link", Old: oldpath, New: newpath, Err: syscall.ENOENT}
	}
	srcInfo, srcID, err := platformLstatWithIdentity(oldpath)
	if err != nil {
		return &os.LinkError{Op: "link", Old: oldpath, New: newpath, Err: err}
	}
	if srcInfo.Mode()&os.ModeSymlink != 0 {
		return &os.LinkError{Op: "link", Old: oldpath, New: newpath, Err: os.ErrInvalid}
	}
	if err := os.Link(oldpath, newpath); err != nil {
		return err
	}
	if vErr := verifyPostLinkIdentity(oldpath, newpath, srcID); vErr != nil {
		return &os.LinkError{Op: "link", Old: oldpath, New: newpath, Err: vErr}
	}
	return nil
}

// ChmodCreatedDirFD is unsupported on platforms without POSIX directory file
// descriptors.
func ChmodCreatedDirFD(_ int, _ SharedPerm) error {
	return errors.ErrUnsupported
}

func platformChmodDir(dir string, mode os.FileMode) error {
	info, _, err := platformLstatWithIdentity(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return NotDirError("chmod", dir)
	}
	return os.Chmod(dir, mode&0o777)
}

func chmodCreatedDir(dir string, perm SharedPerm) error {
	trimmed := trimTrailingSeparators(dir)
	info, _, err := platformLstatWithIdentity(trimmed)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return &os.PathError{Op: "chmod", Path: dir, Err: os.ErrInvalid}
	}
	return os.Chmod(trimmed, CalcSharedPerm(perm, info.Mode()&0o777, true))
}

func platformCheckSearchAccess(path string) (bool, error) {
	fi, _, err := platformStatWithIdentity(path)
	if err != nil {
		if IsMissingOrNotDir(err) || errors.Is(err, os.ErrPermission) || IsSymlinkLoop(err) || errors.Is(err, os.ErrInvalid) || IsNameTooLong(err) {
			return false, nil
		}
		return false, err
	}
	return fi.IsDir() || fi.Mode().Perm()&0o111 != 0, nil
}

func platformPathDeviceID(path string) (uint64, bool, error) {
	if _, err := os.Stat(path); err != nil {
		return 0, false, err
	}
	return 0, false, nil
}

// VerifyDirEntryIdentity is unsupported on platforms without POSIX openat/fstatat
// directory descriptors.
func VerifyDirEntryIdentity(_ int, _ string, _, _ uint64) error {
	return errors.ErrUnsupported
}

// VerifyOwnedIdentity checks without following symlinks that path still refers
// to id, returning [ErrBrokenFence] if path disappeared or changed identity.
func VerifyOwnedIdentity(path string, id FileIdentity) error {
	if !id.valid {
		return nil
	}
	cur, err := os.Lstat(trimTrailingSeparators(path))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrBrokenFence
		}
		return err
	}
	if !os.SameFile(id.info, cur) {
		return ErrBrokenFence
	}
	return nil
}

// SetStagedFileModTimeAtParent is unsupported on platforms without POSIX
// utimensat directory descriptors.
func SetStagedFileModTimeAtParent(_ int, _ string, _, _ uint64, _ time.Time) error {
	return errors.ErrUnsupported
}

// SetStagedFileModTime is unsupported on platforms without POSIX utimensat
// directory descriptors.
func SetStagedFileModTime(_ int, _ string, _ *os.File, _, _ uint64, _ time.Time) error {
	return errors.ErrUnsupported
}

// SetOpenFileModTime sets f's access and modification timestamps after verifying
// that f.Name() still refers to f without following symlinks.
func SetOpenFileModTime(f *os.File, modTime time.Time) error {
	if f == nil {
		return os.ErrInvalid
	}
	id, origMode, err := IdentityAndModeOfFile(f)
	if err != nil {
		return err
	}
	if err := VerifyOwnedIdentity(f.Name(), id); err != nil {
		return err
	}
	trimmed := trimTrailingSeparators(f.Name())
	err = os.Chtimes(trimmed, modTime, modTime)
	if err != nil && errors.Is(err, os.ErrPermission) && origMode&0o200 == 0 {
		if chErr := f.Chmod(origMode | 0o200); chErr == nil {
			retryErr := os.Chtimes(trimmed, modTime, modTime)
			_ = f.Chmod(origMode)
			return retryErr
		}
	}
	return err
}

// UnlinkOwnedAt closes openFile (if non-nil) and returns [errors.ErrUnsupported]
// on platforms without POSIX unlinkat directory descriptors.
func UnlinkOwnedAt(_ int, _ string, openFile *os.File, _, _ uint64) (closeErr, unlinkErr error) {
	if openFile != nil {
		if err := openFile.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			closeErr = err
		}
	}
	return closeErr, errors.ErrUnsupported
}

// UnlinkOwnedOpenFile closes openFile (if non-nil) and unlinks path if and only
// if path still refers to id (or unconditionally when !id.Valid()).
func UnlinkOwnedOpenFile(path string, openFile *os.File, id FileIdentity) error {
	if openFile != nil {
		_ = openFile.Close()
	}
	trimmed := trimTrailingSeparators(path)
	cur, err := os.Lstat(trimmed)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if id.valid && !os.SameFile(id.info, cur) {
		return nil
	}
	if rmErr := os.Remove(trimmed); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		return rmErr
	}
	return nil
}

// HardLinkCount returns the hardlink count of fi when available, or 1 otherwise.
func HardLinkCount(fi os.FileInfo) uint64 {
	if fi == nil {
		return 0
	}
	return 1
}

func pathHardLinkCount(_ string, fi os.FileInfo) uint64 {
	return HardLinkCount(fi)
}

func platformStatStamp(path string) (os.FileInfo, FileStamp, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, FileStamp{}, err
	}
	return info, FileStamp{}, nil
}

func platformOpenFileStamp(f *os.File) (os.FileInfo, FileStamp, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, FileStamp{}, err
	}
	return info, FileStamp{}, nil
}

func readDirNamesNoFollow(dir string, wantID FileIdentity) ([]string, error) {
	info, lstatID, err := platformLstatWithIdentity(dir)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, ErrBrokenFence
	}
	if wantID.Valid() && lstatID.Valid() && !lstatID.SameAs(wantID) {
		return nil, ErrBrokenFence
	}
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fInfo, stErr := f.Stat()
	if stErr != nil {
		return nil, stErr
	}
	gotID := identityOfFileInfo(fInfo)
	if fInfo.Mode()&os.ModeSymlink != 0 || !fInfo.IsDir() || (wantID.Valid() && gotID.Valid() && !gotID.SameAs(wantID)) {
		return nil, ErrBrokenFence
	}
	return f.Readdirnames(-1)
}
