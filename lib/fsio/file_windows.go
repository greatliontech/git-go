//go:build windows

package fsio

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

func timeToFiletime(ts time.Time) windows.Filetime {
	ticks := WindowsFiletimeTicks(ts)
	return windows.Filetime{
		LowDateTime:  uint32(ticks),
		HighDateTime: uint32(ticks >> 32),
	}
}

func isWinSlash(c byte) bool {
	return c == '\\' || c == '/'
}

func hasWinExtendedOrDevicePrefix(path string) bool {
	if strings.HasPrefix(path, `\??\`) {
		return true
	}
	return len(path) >= 4 &&
		isWinSlash(path[0]) &&
		isWinSlash(path[1]) &&
		(path[2] == '?' || path[2] == '.') &&
		isWinSlash(path[3])
}

func utf16CodeUnitLen(s string) int {
	n := 0
	for _, r := range s {
		if l := utf16.RuneLen(r); l > 0 {
			n += l
		} else {
			n++
		}
	}
	return n
}

func winLongPath(path string) string {
	if hasWinExtendedOrDevicePrefix(path) {
		return path
	}
	if utf16CodeUnitLen(path) < 248 && filepath.IsAbs(path) {
		return path
	}
	abs, err := windows.FullPath(path)
	if err != nil {
		return path
	}
	if utf16CodeUnitLen(abs) < 248 || hasWinExtendedOrDevicePrefix(abs) {
		if utf16CodeUnitLen(path) >= 248 {
			return abs
		}
		return path
	}
	if strings.HasPrefix(abs, `\\`) {
		return `\\?\UNC\` + abs[2:]
	}
	return `\\?\` + abs
}

func disambiguateWinPathNotFound(op, path string, err error) error {
	trimmed, hadSep := splitTrailingSeparators(path)
	isPathNotFound := errors.Is(err, windows.ERROR_PATH_NOT_FOUND)
	if !isPathNotFound && !(hadSep && errors.Is(err, windows.ERROR_INVALID_NAME)) {
		return &os.PathError{Op: op, Path: path, Err: err}
	}
	if hadSep && trimmed != "" {
		if info, sErr := os.Lstat(winLongPath(trimmed)); sErr == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				if targetInfo, tErr := os.Stat(winLongPath(trimmed)); tErr == nil && !targetInfo.IsDir() {
					return &os.PathError{Op: op, Path: path, Err: windows.ERROR_DIRECTORY}
				}
			} else if !info.IsDir() {
				return &os.PathError{Op: op, Path: path, Err: windows.ERROR_DIRECTORY}
			}
		}
	}
	cur := trimmed
	for range 256 {
		parent := filepath.Dir(cur)
		if parent == "" || parent == "." || parent == cur {
			break
		}
		cur = parent
		info, sErr := os.Lstat(winLongPath(cur))
		if sErr != nil {
			if errors.Is(sErr, os.ErrNotExist) || errors.Is(sErr, windows.ERROR_PATH_NOT_FOUND) {
				continue
			}
			break
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if targetInfo, tErr := os.Stat(winLongPath(cur)); tErr == nil && !targetInfo.IsDir() {
				return &os.PathError{Op: op, Path: path, Err: windows.ERROR_DIRECTORY}
			}
			break
		}
		if !info.IsDir() {
			return &os.PathError{Op: op, Path: path, Err: windows.ERROR_DIRECTORY}
		}
		break
	}
	return &os.PathError{Op: op, Path: path, Err: err}
}

func expandShortPathExisting(p string) (string, bool) {
	hadPrefix := hasWinExtendedOrDevicePrefix(p)
	query := p
	if filepath.IsAbs(p) || hadPrefix {
		query = winLongPath(p)
	}
	src, err := windows.UTF16PtrFromString(query)
	if err != nil {
		return "", false
	}
	buf := make([]uint16, 260)
	for range 8 {
		n, gErr := windows.GetLongPathName(src, &buf[0], uint32(len(buf)))
		if gErr != nil || n == 0 {
			return "", false
		}
		if int(n) < len(buf) {
			out := windows.UTF16ToString(buf[:n])
			if !hadPrefix {
				if strings.HasPrefix(out, `\\?\UNC\`) {
					out = `\\` + out[len(`\\?\UNC\`):]
				} else if strings.HasPrefix(out, `\\?\`) {
					out = out[len(`\\?\`):]
				}
			}
			return filepath.Clean(out), true
		}
		buf = make([]uint16, n+1)
	}
	return "", false
}

func platformExpandShortPath(path string) string {
	if path == "" {
		return ""
	}
	clean := filepath.Clean(path)
	if out, ok := expandShortPathExisting(clean); ok {
		return out
	}
	// Expand deepest existing ancestor so non-existent trailing suffixes still
	// normalize DOS 8.3 parent components without following symlinks.
	var suffix []string
	cur := clean
	for range 256 {
		parent := filepath.Dir(cur)
		if parent == "" || parent == "." || parent == cur {
			return clean
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
		if out, ok := expandShortPathExisting(cur); ok {
			parts := make([]string, 0, 1+len(suffix))
			parts = append(parts, out)
			for i := len(suffix) - 1; i >= 0; i-- {
				parts = append(parts, suffix[i])
			}
			return filepath.Join(parts...)
		}
	}
	return clean
}

func statPathWithIdentity(path string, noFollow bool) (os.FileInfo, FileIdentity, error) {
	op := "stat"
	if noFollow {
		op = "lstat"
		path = trimTrailingSeparators(path)
	}
	if path == "" {
		return nil, FileIdentity{}, &os.PathError{Op: op, Path: path, Err: syscall.ENOENT}
	}
	pathp, err := windows.UTF16PtrFromString(winLongPath(path))
	if err != nil {
		return nil, FileIdentity{}, &os.PathError{Op: op, Path: path, Err: err}
	}
	shareMode := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	flags := uint32(windows.FILE_FLAG_BACKUP_SEMANTICS)
	if noFollow && !isWinSlash(path[len(path)-1]) {
		flags |= windows.FILE_FLAG_OPEN_REPARSE_POINT
	}
	h, err := windows.CreateFile(pathp, 0, shareMode, nil, windows.OPEN_EXISTING, flags, 0)
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		h, err = windows.CreateFile(pathp, windows.GENERIC_READ, shareMode, nil, windows.OPEN_EXISTING, flags, 0)
	}
	if err != nil {
		return nil, FileIdentity{}, disambiguateWinPathNotFound(op, path, err)
	}
	f := os.NewFile(uintptr(h), path)
	info, stErr := f.Stat()
	_ = f.Close()
	if stErr != nil {
		return nil, FileIdentity{}, stErr
	}
	return info, identityOfFileInfo(info), nil
}

func platformStatWithIdentity(path string) (os.FileInfo, FileIdentity, error) {
	return statPathWithIdentity(path, false)
}

func platformLstatWithIdentity(path string) (os.FileInfo, FileIdentity, error) {
	return statPathWithIdentity(path, true)
}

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

// IdentityOfPathLstat captures the file identity of path without following a
// trailing symlink.
func IdentityOfPathLstat(path string) (FileIdentity, error) {
	_, id, err := LstatWithIdentity(path)
	return id, err
}

// identityOfFileInfo extracts the file identity from an already-hydrated handle
// [os.FileInfo] (such as (*os.File).Stat()).
func identityOfFileInfo(info os.FileInfo) FileIdentity {
	if info == nil || !os.SameFile(info, info) {
		return FileIdentity{}
	}
	return FileIdentity{info: info, valid: true}
}

type winPathProbe uint8

const (
	winProbeUnknown winPathProbe = iota
	winProbeExists
	winProbeMissing
)

const maxWinDeletePendingRetries = 4

func winNTPath(trimmed string) (string, bool) {
	if trimmed == "" {
		return "", false
	}
	if strings.HasPrefix(trimmed, `\??\`) {
		return trimmed, true
	}
	// Only exact backslash `\\?\` disables Win32 normalization verbatim;
	// reject `\\.\`, `//./`, and slash-prefixed `//?/` so callers fall back
	// to Win32 statPathWithIdentity.
	if hasWinExtendedOrDevicePrefix(trimmed) && !strings.HasPrefix(trimmed, `\\?\`) {
		return "", false
	}
	var abs string
	if strings.HasPrefix(trimmed, `\\?\`) {
		abs = trimmed
	} else {
		var err error
		abs, err = windows.FullPath(trimmed)
		if err != nil || abs == "" {
			return "", false
		}
	}
	switch {
	case len(abs) >= 8 && strings.EqualFold(abs[:8], `\\?\UNC\`):
		return `\??\UNC\` + abs[8:], true
	case strings.HasPrefix(abs, `\\?\`):
		return `\??\` + abs[4:], true
	case strings.HasPrefix(abs, `\\`):
		return `\??\UNC\` + abs[2:], true
	default:
		return `\??\` + abs, true
	}
}

func ntProbeWinExistingOrDeletePending(trimmed string) winPathProbe {
	ntPath, ok := winNTPath(trimmed)
	if !ok {
		return winProbeUnknown
	}
	uStr, err := windows.NewNTUnicodeString(ntPath)
	if err != nil {
		return winProbeUnknown
	}
	objAttrs := windows.OBJECT_ATTRIBUTES{
		ObjectName: uStr,
		Attributes: windows.OBJ_CASE_INSENSITIVE,
	}
	objAttrs.Length = uint32(unsafe.Sizeof(objAttrs))

	var h windows.Handle
	var iosb windows.IO_STATUS_BLOCK
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	opts := uint32(windows.FILE_OPEN_FOR_BACKUP_INTENT | windows.FILE_OPEN_REPARSE_POINT)
	err = windows.NtCreateFile(
		&h,
		windows.FILE_READ_ATTRIBUTES,
		&objAttrs,
		&iosb,
		nil,
		0,
		share,
		windows.FILE_OPEN,
		opts,
		0,
		0,
	)
	if err == nil {
		_ = windows.CloseHandle(h)
		return winProbeExists
	}
	switch {
	case errors.Is(err, windows.STATUS_DELETE_PENDING),
		errors.Is(err, windows.STATUS_SHARING_VIOLATION),
		errors.Is(err, windows.STATUS_LOCK_NOT_GRANTED):
		return winProbeExists
	case errors.Is(err, windows.STATUS_OBJECT_NAME_NOT_FOUND):
		return winProbeMissing
	default:
		return winProbeUnknown
	}
}

func isWinExclContendedErr(err error) bool {
	return errors.Is(err, windows.ERROR_FILE_EXISTS) ||
		errors.Is(err, windows.ERROR_ALREADY_EXISTS) ||
		errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION) ||
		errors.Is(err, windows.ERROR_DELETE_PENDING)
}

// OpenExclNoFollow exclusively creates a new regular file at path without
// following a trailing symlink or reparse point.
func OpenExclNoFollow(path string, mode os.FileMode) (*os.File, error) {
	trimmed, hadSep := splitTrailingSeparators(path)
	if hadSep {
		if _, _, stErr := statPathWithIdentity(trimmed, true); stErr == nil {
			return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrExist}
		}
		return nil, NotDirError("open", path)
	}
	if trimmed == "" {
		return nil, &os.PathError{Op: "open", Path: path, Err: syscall.ENOENT}
	}
	pathp, err := windows.UTF16PtrFromString(winLongPath(trimmed))
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	attrs := uint32(windows.FILE_ATTRIBUTE_NORMAL | windows.FILE_FLAG_OPEN_REPARSE_POINT)
	if mode&0o200 == 0 {
		attrs = uint32(windows.FILE_ATTRIBUTE_READONLY | windows.FILE_FLAG_OPEN_REPARSE_POINT)
	}
	shareMode := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	for attempt := range maxWinDeletePendingRetries {
		h, cErr := windows.CreateFile(pathp, windows.GENERIC_READ|windows.GENERIC_WRITE, shareMode, nil, windows.CREATE_NEW, attrs, 0)
		if cErr == nil {
			return os.NewFile(uintptr(h), trimmed), nil
		}
		if isWinExclContendedErr(cErr) {
			return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrExist}
		}
		if !errors.Is(cErr, windows.ERROR_ACCESS_DENIED) {
			return nil, disambiguateWinPathNotFound("open", path, cErr)
		}
		switch ntProbeWinExistingOrDeletePending(trimmed) {
		case winProbeExists:
			return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrExist}
		case winProbeMissing:
			// A delete-pending lock file may have finished disappearing between
			// CreateFile and the NT probe; retry immediately up to a small bound
			// so genuinely read-only parent directories still fail promptly with
			// ERROR_ACCESS_DENIED.
			if attempt+1 < maxWinDeletePendingRetries {
				continue
			}
			return nil, disambiguateWinPathNotFound("open", path, cErr)
		default:
			if _, _, stErr := statPathWithIdentity(trimmed, true); stErr == nil {
				return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrExist}
			}
			return nil, disambiguateWinPathNotFound("open", path, cErr)
		}
	}
	return nil, disambiguateWinPathNotFound("open", path, windows.ERROR_ACCESS_DENIED)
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

	f, err := platformOpenSharedRead(path)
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
	path = trimTrailingSeparators(path)
	if path == "" {
		return nil, &os.PathError{Op: "open", Path: path, Err: syscall.ENOENT}
	}
	pathp, err := windows.UTF16PtrFromString(winLongPath(path))
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	shareMode := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	flags := uint32(windows.FILE_FLAG_BACKUP_SEMANTICS)
	if !isWinSlash(path[len(path)-1]) {
		flags |= windows.FILE_FLAG_OPEN_REPARSE_POINT
	}
	h, err := windows.CreateFile(pathp, windows.GENERIC_READ, shareMode, nil, windows.OPEN_EXISTING, flags, 0)
	if err != nil {
		return nil, disambiguateWinPathNotFound("open", path, err)
	}
	f := os.NewFile(uintptr(h), path)

	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		_ = f.Close()
		return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrInvalid}
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		if info.IsDir() {
			return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EISDIR}
		}
		return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrInvalid}
	}
	return f, nil
}

func platformOpenSharedRead(path string) (*os.File, error) {
	if path == "" {
		return nil, &os.PathError{Op: "open", Path: path, Err: syscall.ENOENT}
	}
	pathp, err := windows.UTF16PtrFromString(winLongPath(path))
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	shareMode := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	h, err := windows.CreateFile(pathp, windows.GENERIC_READ, shareMode, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return nil, disambiguateWinPathNotFound("open", path, err)
	}
	return os.NewFile(uintptr(h), path), nil
}

func platformOpenDir(dir string) (*os.File, error) {
	f, err := platformOpenSharedRead(dir)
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

func platformOpenNonBlockRead(path string) (*os.File, error) {
	return platformOpenSharedRead(path)
}

func setPathReadOnlyNoFollow(path string, wantID FileIdentity, readOnly bool) error {
	path = trimTrailingSeparators(path)
	if path == "" {
		return &os.PathError{Op: "chmod", Path: path, Err: syscall.ENOENT}
	}
	pathp, err := windows.UTF16PtrFromString(winLongPath(path))
	if err != nil {
		return &os.PathError{Op: "chmod", Path: path, Err: err}
	}
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	flags := uint32(windows.FILE_FLAG_BACKUP_SEMANTICS)
	if !isWinSlash(path[len(path)-1]) {
		flags |= windows.FILE_FLAG_OPEN_REPARSE_POINT
	}
	h, err := windows.CreateFile(pathp, windows.FILE_READ_ATTRIBUTES|windows.FILE_WRITE_ATTRIBUTES, share, nil, windows.OPEN_EXISTING, flags, 0)
	if err != nil {
		return &os.PathError{Op: "chmod", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(h), path)
	defer func() { _ = f.Close() }()
	info, stErr := f.Stat()
	if stErr != nil {
		return stErr
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return &os.PathError{Op: "chmod", Path: path, Err: os.ErrInvalid}
	}
	if wantID.Valid() && !wantID.SameAs(identityOfFileInfo(info)) {
		return ErrBrokenFence
	}
	mode := os.FileMode(0o666)
	if readOnly {
		mode = 0o444
	}
	return f.Chmod(mode)
}

func platformSetPathModTime(path string, modTime time.Time) error {
	if path == "" {
		return &os.PathError{Op: "chtimes", Path: path, Err: syscall.ENOENT}
	}
	pathp, err := windows.UTF16PtrFromString(winLongPath(path))
	if err != nil {
		return disambiguateWinPathNotFound("chtimes", path, err)
	}
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	flags := uint32(windows.FILE_FLAG_BACKUP_SEMANTICS)
	if !isWinSlash(path[len(path)-1]) {
		flags |= windows.FILE_FLAG_OPEN_REPARSE_POINT
	}
	h, err := windows.CreateFile(pathp, windows.FILE_READ_ATTRIBUTES|windows.FILE_WRITE_ATTRIBUTES, share, nil, windows.OPEN_EXISTING, flags, 0)
	if err != nil && (errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_WRITE_PROTECT)) {
		if info, _, stErr := statPathWithIdentity(path, true); stErr == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return &os.PathError{Op: "chtimes", Path: path, Err: os.ErrInvalid}
			}
			if !info.Mode().IsRegular() {
				if info.IsDir() {
					return &os.PathError{Op: "chtimes", Path: path, Err: syscall.EISDIR}
				}
				return &os.PathError{Op: "chtimes", Path: path, Err: os.ErrInvalid}
			}
		}
	}
	if err != nil {
		return disambiguateWinPathNotFound("chtimes", path, err)
	}
	f := os.NewFile(uintptr(h), path)
	defer func() { _ = f.Close() }()

	info, stErr := f.Stat()
	if stErr != nil {
		return stErr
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
	wt := timeToFiletime(modTime)
	sErr := windows.SetFileTime(windows.Handle(f.Fd()), nil, &wt, &wt)
	runtime.KeepAlive(f)
	if sErr != nil {
		return &os.PathError{Op: "chtimes", Path: path, Err: sErr}
	}
	return nil
}

func platformLinkNoFollow(oldpath, newpath string) error {
	if oldpath == "" || newpath == "" {
		return &os.LinkError{Op: "link", Old: oldpath, New: newpath, Err: syscall.ENOENT}
	}
	srcInfo, srcID, err := statPathWithIdentity(oldpath, true)
	if err != nil {
		return &os.LinkError{Op: "link", Old: oldpath, New: newpath, Err: err}
	}
	if srcInfo.Mode()&os.ModeSymlink != 0 {
		return &os.LinkError{Op: "link", Old: oldpath, New: newpath, Err: os.ErrInvalid}
	}
	oldp, err := windows.UTF16PtrFromString(winLongPath(oldpath))
	if err != nil {
		return &os.LinkError{Op: "link", Old: oldpath, New: newpath, Err: err}
	}
	newp, err := windows.UTF16PtrFromString(winLongPath(newpath))
	if err != nil {
		return &os.LinkError{Op: "link", Old: oldpath, New: newpath, Err: err}
	}
	if err := windows.CreateHardLink(newp, oldp, 0); err != nil {
		if errors.Is(err, windows.ERROR_FILE_EXISTS) || errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
			return &os.LinkError{Op: "link", Old: oldpath, New: newpath, Err: os.ErrExist}
		}
		return &os.LinkError{Op: "link", Old: oldpath, New: newpath, Err: err}
	}
	if vErr := verifyPostLinkIdentity(oldpath, newpath, srcID); vErr != nil {
		return &os.LinkError{Op: "link", Old: oldpath, New: newpath, Err: vErr}
	}
	return nil
}

// ChmodCreatedDirFD is unsupported on Windows, which does not use POSIX
// directory file descriptors for permission changes.
func ChmodCreatedDirFD(_ int, _ SharedPerm) error {
	return errors.ErrUnsupported
}

func openNonSymlinkDirForAttrWin(dir string) (*os.File, os.FileInfo, error) {
	dir = trimTrailingSeparators(dir)
	if dir == "" {
		return nil, nil, &os.PathError{Op: "chmod", Path: dir, Err: syscall.ENOENT}
	}
	pathp, err := windows.UTF16PtrFromString(winLongPath(dir))
	if err != nil {
		return nil, nil, &os.PathError{Op: "chmod", Path: dir, Err: err}
	}
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	flags := uint32(windows.FILE_FLAG_BACKUP_SEMANTICS)
	if !isWinSlash(dir[len(dir)-1]) {
		flags |= windows.FILE_FLAG_OPEN_REPARSE_POINT
	}
	h, err := windows.CreateFile(pathp, windows.FILE_READ_ATTRIBUTES|windows.FILE_WRITE_ATTRIBUTES, share, nil, windows.OPEN_EXISTING, flags, 0)
	if err != nil {
		if info, _, stErr := statPathWithIdentity(dir, true); stErr == nil && (info.Mode()&os.ModeSymlink != 0 || !info.IsDir()) {
			return nil, nil, &os.PathError{Op: "chmod", Path: dir, Err: windows.ERROR_DIRECTORY}
		}
		return nil, nil, disambiguateWinPathNotFound("chmod", dir, err)
	}
	f := os.NewFile(uintptr(h), dir)
	info, stErr := f.Stat()
	if stErr != nil {
		_ = f.Close()
		return nil, nil, stErr
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		_ = f.Close()
		return nil, nil, &os.PathError{Op: "chmod", Path: dir, Err: windows.ERROR_DIRECTORY}
	}
	return f, info, nil
}

func platformChmodDir(dir string, mode os.FileMode) error {
	f, _, err := openNonSymlinkDirForAttrWin(dir)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return f.Chmod(mode & 0o777)
}

func chmodCreatedDir(dir string, perm SharedPerm) error {
	f, info, err := openNonSymlinkDirForAttrWin(dir)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return f.Chmod(CalcSharedPerm(perm, info.Mode()&0o777, true) & 0o777)
}

func platformCheckSearchAccess(path string) (bool, error) {
	_, _, err := statPathWithIdentity(path, false)
	if err != nil {
		if IsMissingOrNotDir(err) ||
			errors.Is(err, os.ErrPermission) ||
			IsSymlinkLoop(err) ||
			errors.Is(err, os.ErrInvalid) ||
			errors.Is(err, windows.ERROR_INVALID_NAME) ||
			IsNameTooLong(err) {
			return false, nil
		}
		return false, err
	}
	// On Windows NTFS, regular files do not carry Unix 0o111 mode bits and
	// search/execute access probing succeeds whenever the target exists.
	return true, nil
}

func platformPathDeviceID(path string) (uint64, bool, error) {
	pathp, err := windows.UTF16PtrFromString(winLongPath(path))
	if err != nil {
		return 0, false, disambiguateWinPathNotFound("stat", path, err)
	}
	shareMode := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	h, err := windows.CreateFile(pathp, 0, shareMode, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		h, err = windows.CreateFile(pathp, windows.GENERIC_READ, shareMode, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	}
	if err != nil {
		return 0, false, disambiguateWinPathNotFound("stat", path, err)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var d windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &d); err != nil {
		return 0, false, nil
	}
	return uint64(d.VolumeSerialNumber), true, nil
}

// VerifyDirEntryIdentity is unsupported on Windows, which does not expose
// POSIX openat/fstatat directory descriptors.
func VerifyDirEntryIdentity(_ int, _ string, _, _ uint64) error {
	return errors.ErrUnsupported
}

// VerifyOwnedIdentity checks without following symlinks that path still refers
// to id, returning [ErrBrokenFence] if path disappeared or changed identity.
func VerifyOwnedIdentity(path string, id FileIdentity) error {
	if !id.valid {
		return nil
	}
	_, curID, err := statPathWithIdentity(path, true)
	if err != nil {
		if IsMissingOrNotDir(err) {
			return ErrBrokenFence
		}
		return err
	}
	if !id.SameAs(curID) {
		return ErrBrokenFence
	}
	return nil
}

// SetStagedFileModTimeAtParent is unsupported on Windows, which does not expose
// POSIX utimensat directory descriptors.
func SetStagedFileModTimeAtParent(_ int, _ string, _, _ uint64, _ time.Time) error {
	return errors.ErrUnsupported
}

// SetStagedFileModTime is unsupported on Windows, which does not expose POSIX
// utimensat directory descriptors.
func SetStagedFileModTime(_ int, _ string, _ *os.File, _, _ uint64, _ time.Time) error {
	return errors.ErrUnsupported
}

// SetOpenFileModTime sets f's access and modification timestamps directly on
// f's handle after verifying that f.Name() still refers to f without following
// symlinks.
func SetOpenFileModTime(f *os.File, modTime time.Time) error {
	if f == nil {
		return os.ErrInvalid
	}
	id, _, err := IdentityAndModeOfFile(f)
	if err != nil {
		return err
	}
	if err := VerifyOwnedIdentity(f.Name(), id); err != nil {
		return err
	}
	wt := timeToFiletime(modTime)
	sErr := windows.SetFileTime(windows.Handle(f.Fd()), nil, &wt, &wt)
	runtime.KeepAlive(f)
	if sErr != nil {
		return &os.PathError{Op: "chtimes", Path: f.Name(), Err: sErr}
	}
	return nil
}

// UnlinkOwnedAt closes openFile (if non-nil) and returns [errors.ErrUnsupported]
// on Windows, which does not expose POSIX unlinkat directory descriptors.
func UnlinkOwnedAt(_ int, _ string, openFile *os.File, _, _ uint64) (closeErr, unlinkErr error) {
	if openFile != nil {
		if err := openFile.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			closeErr = err
		}
	}
	return closeErr, errors.ErrUnsupported
}

func isUnsupportedDispositionExErr(err error) bool {
	return errors.Is(err, windows.ERROR_INVALID_PARAMETER) ||
		errors.Is(err, windows.ERROR_NOT_SUPPORTED) ||
		errors.Is(err, windows.ERROR_INVALID_FUNCTION) ||
		errors.Is(err, syscall.EINVAL)
}

func unlinkOwnedFileWin(path string, curID FileIdentity, wasReadOnlyRegular bool) error {
	pathp, err := windows.UTF16PtrFromString(winLongPath(path))
	if err != nil {
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	flags := uint32(windows.FILE_FLAG_BACKUP_SEMANTICS)
	if !isWinSlash(path[len(path)-1]) {
		flags |= windows.FILE_FLAG_OPEN_REPARSE_POINT
	}

	if h, oErr := windows.CreateFile(pathp, windows.FILE_READ_ATTRIBUTES|windows.DELETE, share, nil, windows.OPEN_EXISTING, flags, 0); oErr == nil {
		delF := os.NewFile(uintptr(h), path)
		delInfo, stErr := delF.Stat()
		if stErr != nil {
			_ = delF.Close()
			return stErr
		}
		if curID.Valid() && !curID.SameAs(identityOfFileInfo(delInfo)) {
			_ = delF.Close()
			return nil
		}
		var dErr error
		if wasReadOnlyRegular {
			// Prefer FileDispositionInfoEx with IGNORE_READONLY_ATTRIBUTE so
			// unlinking one link of a read-only hardlinked file preserves the
			// shared read-only attribute on sibling links.
			dispEx := [4]byte{0x13, 0, 0, 0} // DELETE | POSIX_SEMANTICS | IGNORE_READONLY_ATTRIBUTE
			dErr = windows.SetFileInformationByHandle(windows.Handle(delF.Fd()), windows.FileDispositionInfoEx, &dispEx[0], 4)
		} else {
			dispEx := [4]byte{0x03, 0, 0, 0} // DELETE | POSIX_SEMANTICS
			dErr = windows.SetFileInformationByHandle(windows.Handle(delF.Fd()), windows.FileDispositionInfoEx, &dispEx[0], 4)
			if dErr != nil && isUnsupportedDispositionExErr(dErr) {
				disp := [1]byte{1}
				dErr = windows.SetFileInformationByHandle(windows.Handle(delF.Fd()), windows.FileDispositionInfo, &disp[0], 1)
			}
		}
		runtime.KeepAlive(delF)
		cErr := delF.Close()
		if dErr == nil {
			return cErr
		}
		if !wasReadOnlyRegular || (!isUnsupportedDispositionExErr(dErr) && !errors.Is(dErr, windows.ERROR_ACCESS_DENIED)) {
			return &os.PathError{Op: "remove", Path: path, Err: dErr}
		}
	} else if errors.Is(oErr, os.ErrNotExist) {
		return nil
	} else if !wasReadOnlyRegular || !errors.Is(oErr, windows.ERROR_ACCESS_DENIED) {
		return &os.PathError{Op: "remove", Path: path, Err: oErr}
	}

	if chErr := setPathReadOnlyNoFollow(path, curID, false); chErr != nil {
		if errors.Is(chErr, ErrBrokenFence) || errors.Is(chErr, os.ErrNotExist) {
			return nil
		}
		return chErr
	}
	restoreReadOnly := true
	defer func() {
		if restoreReadOnly {
			_ = setPathReadOnlyNoFollow(path, curID, true)
		}
	}()

	h, err := windows.CreateFile(pathp, windows.FILE_READ_ATTRIBUTES|windows.FILE_WRITE_ATTRIBUTES|windows.DELETE, share, nil, windows.OPEN_EXISTING, flags, 0)
	canWriteAttrs := err == nil
	if err != nil {
		h, err = windows.CreateFile(pathp, windows.FILE_READ_ATTRIBUTES|windows.DELETE, share, nil, windows.OPEN_EXISTING, flags, 0)
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			restoreReadOnly = false
			return nil
		}
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	delF := os.NewFile(uintptr(h), path)
	delInfo, stErr := delF.Stat()
	if stErr != nil {
		_ = delF.Close()
		return stErr
	}
	if curID.Valid() && !curID.SameAs(identityOfFileInfo(delInfo)) {
		restoreReadOnly = false
		_ = delF.Close()
		return nil
	}
	var bhi windows.ByHandleFileInformation
	hasSiblings := windows.GetFileInformationByHandle(windows.Handle(delF.Fd()), &bhi) == nil && bhi.NumberOfLinks > 1
	dispEx := [4]byte{0x03, 0, 0, 0} // DELETE | POSIX_SEMANTICS
	dErr := windows.SetFileInformationByHandle(windows.Handle(delF.Fd()), windows.FileDispositionInfoEx, &dispEx[0], 4)
	if dErr != nil && isUnsupportedDispositionExErr(dErr) {
		disp := [1]byte{1}
		dErr = windows.SetFileInformationByHandle(windows.Handle(delF.Fd()), windows.FileDispositionInfo, &disp[0], 1)
	}
	if dErr == nil {
		restoreReadOnly = false
		if hasSiblings && canWriteAttrs {
			_ = delF.Chmod(0o444)
		}
	}
	runtime.KeepAlive(delF)
	cErr := delF.Close()
	if dErr != nil {
		return &os.PathError{Op: "remove", Path: path, Err: dErr}
	}
	return cErr
}

// UnlinkOwnedOpenFile closes openFile (if non-nil) and unlinks path if and only
// if path still refers to id (or unconditionally when !id.Valid()).
func UnlinkOwnedOpenFile(path string, openFile *os.File, id FileIdentity) error {
	if openFile != nil {
		_ = openFile.Close()
	}
	trimmed := trimTrailingSeparators(path)
	cur, curID, err := statPathWithIdentity(trimmed, true)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if id.valid && !id.SameAs(curID) {
		return nil
	}
	// Use identity-fenced POSIX FileDispositionInfoEx for regular files and
	// symlinks so unlinking an entry with open FILE_SHARE_DELETE handles
	// immediately frees its directory slot without unfenced fallback removal.
	if cur.Mode()&os.ModeSymlink != 0 || !cur.IsDir() {
		wasReadOnlyRegular := cur.Mode()&os.ModeSymlink == 0 && cur.Mode().IsRegular() && cur.Mode()&0o200 == 0
		return unlinkOwnedFileWin(trimmed, curID, wasReadOnlyRegular)
	}
	rmErr := os.Remove(winLongPath(trimmed))
	if rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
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

func pathHardLinkCount(path string, fi os.FileInfo) uint64 {
	pathp, err := windows.UTF16PtrFromString(winLongPath(path))
	if err != nil {
		return HardLinkCount(fi)
	}
	shareMode := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	h, err := windows.CreateFile(pathp, 0, shareMode, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return HardLinkCount(fi)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var d windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &d); err != nil {
		return HardLinkCount(fi)
	}
	return uint64(d.NumberOfLinks)
}

func stampFromWinHandle(h windows.Handle, info os.FileInfo) FileStamp {
	if info == nil {
		return FileStamp{}
	}
	var d windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &d); err != nil {
		return FileStamp{}
	}
	mt := info.ModTime()
	return FileStamp{
		Valid:    true,
		DeviceID: uint64(d.VolumeSerialNumber),
		Inode:    (uint64(d.FileIndexHigh) << 32) | uint64(d.FileIndexLow),
		Size:     info.Size(),
		ModSec:   mt.Unix(),
		ModNsec:  int32(mt.Nanosecond()),
	}
}

func platformOpenFileStamp(f *os.File) (os.FileInfo, FileStamp, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, FileStamp{}, err
	}
	st := stampFromWinHandle(windows.Handle(f.Fd()), info)
	runtime.KeepAlive(f)
	return info, st, nil
}

func platformStatStamp(path string) (os.FileInfo, FileStamp, error) {
	if path == "" {
		return nil, FileStamp{}, &os.PathError{Op: "stat", Path: path, Err: syscall.ENOENT}
	}
	pathp, err := windows.UTF16PtrFromString(winLongPath(path))
	if err != nil {
		return nil, FileStamp{}, disambiguateWinPathNotFound("stat", path, err)
	}
	shareMode := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	h, err := windows.CreateFile(pathp, 0, shareMode, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil && errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		h, err = windows.CreateFile(pathp, windows.GENERIC_READ, shareMode, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	}
	if err != nil {
		return nil, FileStamp{}, disambiguateWinPathNotFound("stat", path, err)
	}
	f := os.NewFile(uintptr(h), path)
	info, st, stErr := platformOpenFileStamp(f)
	_ = f.Close()
	if stErr != nil {
		return nil, FileStamp{}, stErr
	}
	return info, st, nil
}

func readDirNamesNoFollow(dir string, wantID FileIdentity) ([]string, error) {
	dir = trimTrailingSeparators(dir)
	if dir == "" {
		return nil, &os.PathError{Op: "open", Path: dir, Err: syscall.ENOENT}
	}
	pathp, err := windows.UTF16PtrFromString(winLongPath(dir))
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: dir, Err: err}
	}
	shareMode := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	flags := uint32(windows.FILE_FLAG_BACKUP_SEMANTICS)
	if !isWinSlash(dir[len(dir)-1]) {
		flags |= windows.FILE_FLAG_OPEN_REPARSE_POINT
	}
	h, err := windows.CreateFile(pathp, windows.GENERIC_READ, shareMode, nil, windows.OPEN_EXISTING, flags, 0)
	if err != nil {
		return nil, disambiguateWinPathNotFound("open", dir, err)
	}
	f := os.NewFile(uintptr(h), dir)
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
