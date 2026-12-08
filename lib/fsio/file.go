package fsio

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// trimTrailingSeparators strips non-root trailing path separators from path
// without collapsing ".." segments across symbolic links, so no-follow
// operations never treat a trailing-slash directory symlink as an interior
// component.
func trimTrailingSeparators(path string) string {
	if path == "" {
		return ""
	}
	allSep := true
	for i := range len(path) {
		if !os.IsPathSeparator(path[i]) && path[i] != '/' {
			allSep = false
			break
		}
	}
	if allSep {
		return path[:1]
	}
	vol := filepath.VolumeName(path)
	rest := path[len(vol):]
	if rest == "" {
		return path
	}
	end := len(rest)
	for end > 0 && (os.IsPathSeparator(rest[end-1]) || rest[end-1] == '/') {
		end--
	}
	if end == 0 {
		return vol + rest[:1]
	}
	return vol + rest[:end]
}

func splitTrailingSeparators(path string) (trimmed string, hadTrailingSep bool) {
	trimmed = trimTrailingSeparators(path)
	return trimmed, trimmed != path
}

func rejectTrailingSepForRegularOp(op, origPath, trimmed string) error {
	info, _, err := platformLstatWithIdentity(trimmed)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return &os.PathError{Op: op, Path: origPath, Err: os.ErrInvalid}
	}
	if info.IsDir() {
		return &os.PathError{Op: op, Path: origPath, Err: syscall.EISDIR}
	}
	return NotDirError(op, origPath)
}

// OpenSharedRead opens path for reading while permitting concurrent readers,
// writers, and unlink or rename operations on path (adding delete-sharing to
// the read handle on Windows).
func OpenSharedRead(path string) (*os.File, error) {
	return platformOpenSharedRead(path)
}

// ReadDir reads and returns the directory entries of dir sorted by filename,
// using delete-shared handles on Windows so concurrent directory pruning does
// not fail readers with sharing violations, avoiding blocking opens on Unix
// FIFOs, and reporting non-directory targets or ancestors as [IsNotDir] rather
// than [os.ErrNotExist].
func ReadDir(dir string) ([]os.DirEntry, error) {
	f, err := platformOpenDir(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(entries, func(a, b os.DirEntry) int {
		return cmp.Compare(a.Name(), b.Name())
	})
	return entries, nil
}

// ExpandShortPath expands platform short-name aliases (such as Windows DOS 8.3
// names) in path without resolving symbolic links or NTFS junctions. An empty
// path returns ""; on non-Windows platforms non-empty paths return
// filepath.Clean(path).
func ExpandShortPath(path string) string {
	return platformExpandShortPath(path)
}

// OpenRegularNoFollow opens path for reading without following a trailing
// symlink (while permitting concurrent readers, writers, and unlink or rename
// operations on Windows) and verifies on the opened descriptor that it refers
// to a regular file.
func OpenRegularNoFollow(path string) (*os.File, error) {
	trimmed, hadSep := splitTrailingSeparators(path)
	if hadSep {
		return nil, rejectTrailingSepForRegularOp("open", path, trimmed)
	}
	return platformOpenRegularNoFollow(trimmed)
}

// OpenNonBlockRead opens path read-only with non-blocking semantics on Unix
// (and delete-shared backup semantics on Windows) so FIFOs or special files at
// candidate metadata paths never block indefinitely.
func OpenNonBlockRead(path string) (*os.File, error) {
	return platformOpenNonBlockRead(path)
}

// StatWithIdentity inspects path (following symlinks as [os.Stat] does) and
// eagerly captures its OS file identity on the same shared handle so Windows
// callers neither trigger unshared path re-opens nor fail on long paths.
func StatWithIdentity(path string) (os.FileInfo, FileIdentity, error) {
	return platformStatWithIdentity(path)
}

// LstatWithIdentity inspects path without following a trailing symlink (even
// when path carries trailing separators, while still rejecting trailing
// separators on non-directory non-symlink entries) and eagerly captures its OS
// file identity on the same shared handle.
func LstatWithIdentity(path string) (os.FileInfo, FileIdentity, error) {
	trimmed, hadSep := splitTrailingSeparators(path)
	info, id, err := platformLstatWithIdentity(trimmed)
	if err != nil {
		return nil, FileIdentity{}, err
	}
	if hadSep && info.Mode()&os.ModeSymlink == 0 && !info.IsDir() {
		return nil, FileIdentity{}, NotDirError("lstat", path)
	}
	return info, id, nil
}

// StatFileWithIdentity inspects an open [*os.File] descriptor once and returns
// both its [os.FileInfo] and captured [FileIdentity].
func StatFileWithIdentity(f *os.File) (os.FileInfo, FileIdentity, error) {
	if f == nil {
		return nil, FileIdentity{}, os.ErrInvalid
	}
	info, err := f.Stat()
	if err != nil {
		return nil, FileIdentity{}, err
	}
	return info, identityOfFileInfo(info), nil
}

// SetPathModTime updates the access and modification timestamps of a regular
// file at path (including read-only 0o444 files, while permitting concurrent
// shared handles and long paths on Windows) without following a trailing
// symlink.
func SetPathModTime(path string, modTime time.Time) error {
	trimmed, hadSep := splitTrailingSeparators(path)
	if hadSep {
		return rejectTrailingSepForRegularOp("chtimes", path, trimmed)
	}
	return platformSetPathModTime(trimmed, modTime)
}

// LinkNoFollow creates a hard link at newpath referring to oldpath, rejecting
// symbolic links at oldpath with [os.ErrInvalid], never overwriting an existing
// entry at newpath, and verifying source file identity across link creation.
func LinkNoFollow(oldpath, newpath string) error {
	trimmedOld, oldHadSep := splitTrailingSeparators(oldpath)
	trimmedNew, newHadSep := splitTrailingSeparators(newpath)
	if oldHadSep {
		if err := rejectTrailingSepForRegularOp("link", oldpath, trimmedOld); err != nil {
			return &os.LinkError{Op: "link", Old: oldpath, New: newpath, Err: err}
		}
	}
	if newHadSep {
		if _, _, dErr := platformLstatWithIdentity(trimmedNew); dErr == nil {
			return &os.LinkError{Op: "link", Old: oldpath, New: newpath, Err: os.ErrExist}
		}
		return &os.LinkError{Op: "link", Old: oldpath, New: newpath, Err: platformNotDirErr()}
	}
	return platformLinkNoFollow(trimmedOld, trimmedNew)
}

// ChmodDir updates the permission bits (and optional setgid bit on Unix) of an
// existing directory at dir without following a trailing symlink.
func ChmodDir(dir string, mode os.FileMode) error {
	trimmed := trimTrailingSeparators(dir)
	if trimmed == "" {
		return &os.PathError{Op: "chmod", Path: dir, Err: os.ErrInvalid}
	}
	return platformChmodDir(trimmed, mode)
}

// CheckSearchAccess reports whether the process has search/execute access on
// path (returning (false, nil) when path is absent, traverses a non-directory
// ancestor, is inaccessible, symlink-looped, invalid, or name-too-long, and
// returning a non-nil error only on underlying storage I/O failures).
func CheckSearchAccess(path string) (bool, error) {
	if path == "" {
		return false, nil
	}
	return platformCheckSearchAccess(path)
}

// PathDeviceID returns the filesystem device or volume identifier of path
// (following symlinks) when numeric device identity is supported by the host OS.
func PathDeviceID(path string) (uint64, bool, error) {
	if path == "" {
		return 0, false, &os.PathError{Op: "stat", Path: path, Err: syscall.ENOENT}
	}
	return platformPathDeviceID(path)
}

const maxReadAllSizeHint int64 = 64 << 20

// ReadAllSized reads from r until EOF and returns the read bytes, using
// sizeHint to pre-size the destination slice when non-negative (pass -1 when no
// byte-size hint is available, such as pipes or device streams). If r yields
// fewer or more bytes than sizeHint (for example due to concurrent truncation
// or appends), ReadAllSized still reads r to EOF cleanly.
func ReadAllSized(r io.Reader, sizeHint int64) ([]byte, error) {
	if sizeHint == 0 {
		var probe [64]byte
		n, err := r.Read(probe[:])
		if n == 0 && err == io.EOF {
			return []byte{}, nil
		}
		b := make([]byte, 0, 512)
		if n > 0 {
			b = append(b, probe[:n]...)
		}
		if err != nil {
			if err == io.EOF {
				return b, nil
			}
			return b, err
		}
		return readAllFromBuf(r, b)
	}
	if sizeHint <= 0 {
		return readAllFromBuf(r, make([]byte, 0, 512))
	}
	clamped := min(sizeHint, maxReadAllSizeHint)
	b := make([]byte, 0, int(clamped))
	for len(b) < cap(b) {
		n, err := r.Read(b[len(b):cap(b)])
		b = b[:len(b)+n]
		if err != nil {
			if err == io.EOF {
				return b, nil
			}
			return b, err
		}
	}
	var probe [64]byte
	n, err := r.Read(probe[:])
	if n == 0 && err == io.EOF {
		return b, nil
	}
	if n > 0 {
		b = append(b, probe[:n]...)
	}
	if err != nil {
		if err == io.EOF {
			return b, nil
		}
		return b, err
	}
	return readAllFromBuf(r, b)
}

func readAllFromBuf(r io.Reader, b []byte) ([]byte, error) {
	for {
		if len(b) == cap(b) {
			b = append(b, 0)[:len(b)]
		}
		n, err := r.Read(b[len(b):cap(b)])
		b = b[:len(b)+n]
		if err != nil {
			if err == io.EOF {
				err = nil
			}
			return b, err
		}
	}
}

func regularFileSizeHint(info os.FileInfo) int64 {
	if info != nil && info.Mode().IsRegular() {
		return max(int64(0), info.Size())
	}
	return -1
}

// ReadNonDir opens path once (following symlinks as os.Open does), rejects
// directories with syscall.EISDIR on the opened descriptor, and reads its bytes
// to EOF (admitting regular files, /dev/null, and stream FIFOs).
func ReadNonDir(path string) (os.FileInfo, []byte, error) {
	f, err := OpenSharedRead(path)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if info.IsDir() {
		return nil, nil, &os.PathError{Op: "read", Path: path, Err: syscall.EISDIR}
	}
	raw, err := ReadAllSized(f, regularFileSizeHint(info))
	if err != nil {
		return nil, nil, err
	}
	return info, raw, nil
}

// ReadRegular opens path once (following symlinks as os.Open does), verifies on
// the opened descriptor that it refers to a regular file, and reads its bytes.
func ReadRegular(path string) (os.FileInfo, []byte, error) {
	return openAndReadRegular(path, false)
}

// ReadRegularNoFollow opens path once without following a trailing symlink,
// verifies on the opened descriptor that it refers to a regular file, and reads
// its bytes.
func ReadRegularNoFollow(path string) (os.FileInfo, []byte, error) {
	trimmed, hadSep := splitTrailingSeparators(path)
	if hadSep {
		return nil, nil, rejectTrailingSepForRegularOp("open", path, trimmed)
	}
	return openAndReadRegular(trimmed, true)
}

// PathHardLinkCount returns the hardlink count of path (reusing fi when
// sufficient on the host platform, or querying path directly on Windows NTFS),
// returning 1 when unavailable or 0 when absent.
func PathHardLinkCount(path string, fi os.FileInfo) uint64 {
	return pathHardLinkCount(path, fi)
}

// FileStamp captures a comparable stat identity (device/volume, file index or
// inode, size, and modification time) of an OS file when numeric file identity
// is available on the host platform. Valid is false when numeric identity is
// unavailable on the host platform.
type FileStamp struct {
	Valid    bool
	DeviceID uint64
	Inode    uint64
	Size     int64
	ModSec   int64
	ModNsec  int32
}

// StatStamp inspects path (following symlinks as [os.Stat] does, while
// permitting concurrent shared handles and long paths on Windows) and returns
// both its [os.FileInfo] and comparable [FileStamp].
func StatStamp(path string) (os.FileInfo, FileStamp, error) {
	trimmed, hadSep := splitTrailingSeparators(path)
	info, stamp, err := platformStatStamp(trimmed)
	if err != nil {
		return nil, FileStamp{}, err
	}
	if hadSep && !info.IsDir() {
		return nil, FileStamp{}, NotDirError("stat", path)
	}
	return info, stamp, nil
}

// OpenFileStamp inspects an open [*os.File] descriptor once and returns both
// its [os.FileInfo] and comparable [FileStamp].
func OpenFileStamp(f *os.File) (os.FileInfo, FileStamp, error) {
	if f == nil {
		return nil, FileStamp{}, os.ErrInvalid
	}
	return platformOpenFileStamp(f)
}

// ReadNonDirStamped opens path once (following symlinks as [os.Open] does),
// rejects directories with syscall.EISDIR on the opened descriptor, reads its
// bytes to EOF, and returns a valid [FileStamp] when path is a regular file
// whose pre-read and post-read handle stamps and byte count agree.
func ReadNonDirStamped(path string) (os.FileInfo, []byte, FileStamp, error) {
	f, err := OpenSharedRead(path)
	if err != nil {
		return nil, nil, FileStamp{}, err
	}
	defer func() { _ = f.Close() }()

	fiBefore, stBefore, err := OpenFileStamp(f)
	if err != nil {
		return nil, nil, FileStamp{}, err
	}
	if fiBefore.IsDir() {
		return nil, nil, FileStamp{}, &os.PathError{Op: "read", Path: path, Err: syscall.EISDIR}
	}
	raw, err := ReadAllSized(f, regularFileSizeHint(fiBefore))
	if err != nil {
		return nil, nil, FileStamp{}, err
	}
	var stamp FileStamp
	if fiBefore.Mode().IsRegular() && stBefore.Valid && int64(len(raw)) == stBefore.Size {
		if fiAfter, stAfter, postErr := OpenFileStamp(f); postErr == nil && fiAfter.Mode().IsRegular() && stAfter == stBefore {
			stamp = stBefore
		}
	}
	return fiBefore, raw, stamp, nil
}

// CreateTempFile creates an exclusive new regular file named <prefix><hex> in
// dir (or [os.TempDir] when dir is empty) with permission mask mode&0o777
// without following symbolic links.
func CreateTempFile(dir, prefix string, mode os.FileMode) (*os.File, error) {
	if strings.ContainsAny(prefix, "/\\\x00") || strings.IndexByte(dir, 0) >= 0 {
		return nil, &os.PathError{Op: "createtemp", Path: dir, Err: os.ErrInvalid}
	}
	targetDir := cmp.Or(dir, os.TempDir())
	for range 64 {
		var rnd [8]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return nil, &os.PathError{Op: "createtemp", Path: targetDir, Err: err}
		}
		cand := filepath.Join(targetDir, prefix+hex.EncodeToString(rnd[:]))
		f, err := OpenExclNoFollow(cand, mode&0o777)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return nil, err
		}
		return f, nil
	}
	return nil, &os.PathError{Op: "createtemp", Path: targetDir, Err: os.ErrExist}
}

// WriteFileNoFollow writes data to path with permission mask perm&0o777 without
// following a trailing symbolic link, creating path exclusively when absent and
// atomically replacing an existing non-directory entry (including read-only
// files and symbolic links) via a sibling temporary file when already occupied.
func WriteFileNoFollow(path string, data []byte, perm os.FileMode) error {
	if strings.IndexByte(path, 0) >= 0 {
		return &os.PathError{Op: "open", Path: path, Err: os.ErrInvalid}
	}
	trimmed, hadSep := splitTrailingSeparators(path)
	if trimmed == "" {
		return &os.PathError{Op: "open", Path: path, Err: syscall.ENOENT}
	}
	if hadSep {
		info, _, err := platformLstatWithIdentity(trimmed)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return &os.PathError{Op: "open", Path: path, Err: os.ErrInvalid}
			}
			if info.IsDir() {
				return &os.PathError{Op: "open", Path: path, Err: syscall.EISDIR}
			}
			return NotDirError("open", path)
		}
		if errors.Is(err, os.ErrNotExist) {
			pInfo, _, pErr := platformStatWithIdentity(filepath.Dir(trimmed))
			if pErr != nil {
				return &os.PathError{Op: "open", Path: path, Err: pErr}
			}
			if !pInfo.IsDir() {
				return NotDirError("open", path)
			}
			return &os.PathError{Op: "open", Path: path, Err: syscall.EISDIR}
		}
		return err
	}
	f, err := OpenExclNoFollow(trimmed, perm&0o777)
	if err == nil {
		id, _, _ := IdentityAndModeOfFile(f)
		if len(data) > 0 {
			nw, wErr := f.Write(data)
			if wErr != nil {
				_ = UnlinkOwnedOpenFile(trimmed, f, id)
				return wErr
			}
			if nw != len(data) {
				_ = UnlinkOwnedOpenFile(trimmed, f, id)
				return io.ErrShortWrite
			}
		}
		if cErr := f.Close(); cErr != nil {
			_ = UnlinkOwnedOpenFile(trimmed, nil, id)
			return cErr
		}
		return nil
	}
	if !errors.Is(err, os.ErrExist) {
		return err
	}
	if info, _, stErr := platformLstatWithIdentity(trimmed); stErr == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
		return &os.PathError{Op: "open", Path: path, Err: syscall.EISDIR}
	}
	tmp, tErr := CreateTempFile(filepath.Dir(trimmed), ".tmp_wf_", perm&0o777)
	if tErr != nil {
		return tErr
	}
	tmpPath := tmp.Name()
	tmpID, _, _ := IdentityAndModeOfFile(tmp)
	if len(data) > 0 {
		nw, wErr := tmp.Write(data)
		if wErr != nil {
			_ = UnlinkOwnedOpenFile(tmpPath, tmp, tmpID)
			return wErr
		}
		if nw != len(data) {
			_ = UnlinkOwnedOpenFile(tmpPath, tmp, tmpID)
			return io.ErrShortWrite
		}
	}
	if cErr := tmp.Close(); cErr != nil {
		_ = UnlinkOwnedOpenFile(tmpPath, nil, tmpID)
		return cErr
	}
	if rErr := RenameReplace(tmpPath, trimmed); rErr != nil {
		_ = UnlinkOwnedOpenFile(tmpPath, nil, tmpID)
		return rErr
	}
	return nil
}

func verifyPostLinkIdentity(oldpath, newpath string, srcID FileIdentity) error {
	oldErr := VerifyOwnedIdentity(oldpath, srcID)
	if oldErr == nil {
		return nil
	}
	if VerifyOwnedIdentity(newpath, srcID) == nil {
		return nil
	}
	return oldErr
}

const (
	winEpochOffsetSecs = 11644473600
	winTicksPerSec     = 10000000
)

// WindowsFiletimeTicks converts ts to a 100-nanosecond Windows FILETIME tick
// count relative to 1601-01-01T00:00:00Z, clamping timestamps at or before the
// 1601 epoch to 1 so Win32 SetFileTime never interprets 0 as "leave unchanged".
func WindowsFiletimeTicks(ts time.Time) uint64 {
	winSec := ts.Unix() + winEpochOffsetSecs
	if winSec < 0 {
		return 1
	}
	ticks := uint64(winSec)*winTicksPerSec + uint64(ts.Nanosecond())/100
	if ticks == 0 {
		return 1
	}
	return ticks
}

// TimeFromWindowsFiletimeTicks converts a 100-nanosecond Windows FILETIME tick
// count relative to 1601-01-01T00:00:00Z into a [time.Time].
func TimeFromWindowsFiletimeTicks(ticks uint64) time.Time {
	winSec := int64(ticks / winTicksPerSec)
	nsec := int64(ticks%winTicksPerSec) * 100
	return time.Unix(winSec-winEpochOffsetSecs, nsec)
}
