//go:build windows

package filetree

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/greatliontech/git-go/lib/fsio"
)

const (
	ntObjDontReparse    = 0x00001000
	ntIOReparseTagDedup = 0x80000013

	ntFileRenameInformation      = 10
	ntFileLinkInformation        = 11
	ntFileDispositionInformation = 13
	ntFileRenameInformationEx    = 65

	ntFileRenameReplaceIfExists         = 0x00000001
	ntFileRenamePosixSemantics          = 0x00000002
	ntFileRenameIgnoreReadonlyAttribute = 0x00000040

	ntSymlinkFlagRelative = 1
)

type (
	ntFileBasicInfo struct {
		CreationTime   int64
		LastAccessTime int64
		LastWriteTime  int64
		ChangeTime     int64
		FileAttributes uint32
		_              uint32
	}

	ntFileAttributeTagInfo struct {
		FileAttributes uint32
		ReparseTag     uint32
	}

	ntFileDispositionInfo struct {
		DeleteFile byte
	}

	ntFileRenameInfo struct {
		ReplaceIfExists byte
		RootDirectory   windows.Handle
		FileNameLength  uint32
		FileName        [windows.MAX_PATH]uint16
	}

	ntFileRenameInfoEx struct {
		Flags          uint32
		RootDirectory  windows.Handle
		FileNameLength uint32
		FileName       [windows.MAX_PATH]uint16
	}

	ntFileLinkInfo struct {
		ReplaceIfExists byte
		RootDirectory   windows.Handle
		FileNameLength  uint32
		FileName        [windows.MAX_PATH]uint16
	}
)

var _ [40]byte = [unsafe.Sizeof(ntFileBasicInfo{})]byte{}

var errStagingFenceBroken = errors.New("staging file inode identity changed")

// OSTree implements [Tree], [Renamer], [HostRooter], and [ExternalFileLinker]
// over a kernel-confined Windows root directory handle.
type OSTree struct {
	rootPath               string
	root                   *os.Root
	perm                   fsio.SharedPerm
	excludeTop             string
	caseInsensitiveExclude bool
	onLockContended        func()
	isClosed               atomic.Bool
	closeOnce              sync.Once
	closeErr               error
}

var (
	_ Opener             = (*OSTree)(nil)
	_ Reader             = (*OSTree)(nil)
	_ Tree               = (*OSTree)(nil)
	_ Renamer            = (*OSTree)(nil)
	_ HostRooter         = (*OSTree)(nil)
	_ ExternalFileLinker = (*OSTree)(nil)
)

// OpenOS opens an OS-backed confined [OSTree] rooted at rootDir.
func OpenOS(rootDir string, opts OSOptions) (*OSTree, error) {
	if err := prepareOSRoot(rootDir, opts); err != nil {
		return nil, err
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, &StorageFailureError{Path: rootDir, Op: "abs-root", Err: err}
	}
	r, err := os.OpenRoot(absRoot)
	if err != nil {
		return nil, &StorageFailureError{Path: absRoot, Op: "open-root", Err: err}
	}
	return &OSTree{
		rootPath:               absRoot,
		root:                   r,
		perm:                   opts.Perm,
		excludeTop:             opts.ExcludeTopLevelEntry,
		caseInsensitiveExclude: opts.CaseInsensitiveExclude,
	}, nil
}

func (t *OSTree) isExcludedTopLevel(name string) bool {
	if t == nil {
		return false
	}
	return isExcludedTopLevelName(name, t.excludeTop, t.caseInsensitiveExclude)
}

// RootPath returns the cleaned absolute host directory path opened by [OpenOS].
func (t *OSTree) RootPath() string { return t.rootPath }

// Close releases the underlying OS root directory handle.
func (t *OSTree) Close() error {
	if t == nil {
		return nil
	}
	t.closeOnce.Do(func() {
		t.isClosed.Store(true)
		if t.root != nil {
			t.closeErr = t.root.Close()
		}
	})
	return t.closeErr
}

func isReservedWinDOSDevice(stem string) bool {
	switch len(stem) {
	case 3:
		return strings.EqualFold(stem, "CON") ||
			strings.EqualFold(stem, "PRN") ||
			strings.EqualFold(stem, "AUX") ||
			strings.EqualFold(stem, "NUL")
	case 4:
		if strings.EqualFold(stem[:3], "COM") || strings.EqualFold(stem[:3], "LPT") {
			d := stem[3]
			return d >= '1' && d <= '9'
		}
	case 5:
		if strings.EqualFold(stem[:3], "COM") || strings.EqualFold(stem[:3], "LPT") {
			suf := stem[3:]
			return suf == "\u00b9" || suf == "\u00b2" || suf == "\u00b3"
		}
	case 6:
		return strings.EqualFold(stem, "CONIN$") || strings.EqualFold(stem, "CLOCK$")
	case 7:
		return strings.EqualFold(stem, "CONOUT$")
	}
	return false
}

func isInvalidWinComponent(comp string) bool {
	if comp == "" || comp == "." || comp == ".." {
		return true
	}
	last := comp[len(comp)-1]
	if last == '.' || last == ' ' {
		return true
	}
	for i := range len(comp) {
		b := comp[i]
		if b < 0x20 {
			return true
		}
		switch b {
		case '\\', '/', ':', '<', '>', '"', '|', '?', '*':
			return true
		}
	}
	stem := comp
	if dot := strings.IndexByte(stem, '.'); dot >= 0 {
		stem = stem[:dot]
	}
	stem = strings.TrimRight(stem, " ")
	if isReservedWinDOSDevice(stem) {
		return true
	}
	return !filepath.IsLocal(comp)
}

func validateWinComponent(path, comp string) error {
	if isInvalidWinComponent(comp) {
		return &OutsideRootError{Path: path, Reason: "invalid tree path"}
	}
	return nil
}

func validateWinParts(path string, parts []string) error {
	for _, p := range parts {
		if err := validateWinComponent(path, p); err != nil {
			return err
		}
	}
	return nil
}

func admitWinTreeOp(ctx context.Context, path string, allowRoot bool) ([]string, error) {
	if ctx == nil {
		panic("filetree: nil context.Context is misuse")
	}
	parts, err := ValidatePath(path, allowRoot)
	if err != nil {
		return nil, err
	}
	if err := validateWinParts(path, parts); err != nil {
		return nil, err
	}
	return parts, ctx.Err()
}

func admitWinStreamOp(ctx context.Context, path string, r io.Reader) ([]string, error) {
	parts, err := admitWinTreeOp(ctx, path, false)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, &StorageFailureError{Path: path, Op: "read-stream", Err: os.ErrInvalid}
	}
	return parts, nil
}

func admitWinSymlinkOp(ctx context.Context, path, target string) ([]string, error) {
	parts, err := admitWinTreeOp(ctx, path, false)
	if err != nil {
		return nil, err
	}
	if target == "" || strings.ContainsRune(target, '\x00') {
		return nil, &StorageFailureError{Path: path, Op: "symlink", Err: os.ErrInvalid}
	}
	return parts, nil
}

func ticksToTime(ticks uint64) time.Time {
	return fsio.TimeFromWindowsFiletimeTicks(ticks)
}

func filetimeToTime(ft windows.Filetime) time.Time {
	ticks := (uint64(ft.HighDateTime) << 32) | uint64(ft.LowDateTime)
	return fsio.TimeFromWindowsFiletimeTicks(ticks)
}

func timeToFiletime(ts time.Time) windows.Filetime {
	ticks := fsio.WindowsFiletimeTicks(ts)
	return windows.Filetime{
		LowDateTime:  uint32(ticks),
		HighDateTime: uint32(ticks >> 32),
	}
}

func mapNTStatus(err error) error {
	if err == nil {
		return nil
	}
	st, ok := err.(windows.NTStatus)
	if !ok {
		return err
	}
	switch st {
	case windows.STATUS_REPARSE_POINT_ENCOUNTERED:
		return syscall.ELOOP
	case windows.STATUS_OBJECT_NAME_COLLISION:
		return syscall.EEXIST
	case windows.STATUS_FILE_IS_A_DIRECTORY:
		return syscall.EISDIR
	case windows.STATUS_DIRECTORY_NOT_EMPTY:
		return windows.ERROR_DIR_NOT_EMPTY
	case windows.STATUS_NOT_A_DIRECTORY:
		return syscall.ENOTDIR
	case windows.STATUS_OBJECT_NAME_NOT_FOUND:
		return windows.ERROR_FILE_NOT_FOUND
	case windows.STATUS_OBJECT_PATH_NOT_FOUND:
		return windows.ERROR_PATH_NOT_FOUND
	case windows.STATUS_DELETE_PENDING:
		return windows.ERROR_DELETE_PENDING
	default:
		return st.Errno()
	}
}

func isWinNoFollowOrLoopErr(err error) bool {
	return errors.Is(err, syscall.ELOOP) ||
		errors.Is(err, syscall.EMLINK) ||
		errors.Is(err, windows.ERROR_CANT_RESOLVE_FILENAME) ||
		errors.Is(err, windows.STATUS_REPARSE_POINT_ENCOUNTERED)
}

func isWinNotExistOrNotDir(err error) bool {
	return errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, syscall.ENOENT) ||
		errors.Is(err, syscall.ENOTDIR) ||
		errors.Is(err, syscall.EISDIR) ||
		errors.Is(err, windows.ERROR_FILE_NOT_FOUND) ||
		errors.Is(err, windows.ERROR_PATH_NOT_FOUND) ||
		errors.Is(err, windows.ERROR_DIRECTORY) ||
		errors.Is(err, windows.ERROR_INVALID_NAME) ||
		isWinNoFollowOrLoopErr(err)
}

func isWinParentGoneErr(err error) bool {
	return errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, syscall.ENOENT) ||
		errors.Is(err, syscall.ENOTDIR) ||
		errors.Is(err, windows.ERROR_FILE_NOT_FOUND) ||
		errors.Is(err, windows.ERROR_PATH_NOT_FOUND) ||
		errors.Is(err, windows.ERROR_DIRECTORY) ||
		errors.Is(err, windows.ERROR_DELETE_PENDING)
}

func isWinOpenedParentAccessDenied(parent, root *os.Root, err error) bool {
	if parent == root || !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return false
	}
	var sf *StorageFailureError
	return errors.As(err, &sf) && sf.Op == "openat-parent"
}

func isWinDirDeletePending(parent, root *os.Root, err error) bool {
	return errors.Is(err, windows.ERROR_DELETE_PENDING) || isWinOpenedParentAccessDenied(parent, root, err)
}

func isTransientWinParentRetryErr(err error) bool {
	if errors.Is(err, windows.ERROR_DELETE_PENDING) {
		return true
	}
	var ne *NoEntryError
	return errors.As(err, &ne) && ne.Reason != "leading component is not a directory"
}

func isWinExistOrDirNotEmpty(err error) bool {
	return errors.Is(err, os.ErrExist) ||
		errors.Is(err, syscall.EEXIST) ||
		errors.Is(err, syscall.EISDIR) ||
		errors.Is(err, syscall.ENOTEMPTY) ||
		errors.Is(err, windows.ERROR_FILE_EXISTS) ||
		errors.Is(err, windows.ERROR_ALREADY_EXISTS) ||
		errors.Is(err, windows.ERROR_DIR_NOT_EMPTY)
}

func mapEntryErr(path, op string, err error) error {
	if err == nil {
		return nil
	}
	if isWinNotExistOrNotDir(err) {
		return &NoEntryError{Path: path, Reason: err.Error()}
	}
	return &StorageFailureError{Path: path, Op: op, Err: err}
}

func openRootDirHandle(r *os.Root) (*os.File, windows.Handle, error) {
	if r == nil {
		return nil, windows.InvalidHandle, os.ErrClosed
	}
	f, err := r.OpenFile(".", syscall.FILE_FLAG_BACKUP_SEMANTICS|syscall.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, windows.InvalidHandle, err
	}
	return f, windows.Handle(f.Fd()), nil
}

func ntOpenAtNoFollow(dirH windows.Handle, name string, access, createOpts uint32) (windows.Handle, error) {
	rel := name
	attrs := uint32(windows.OBJ_CASE_INSENSITIVE | ntObjDontReparse)
	if rel == "." || rel == "" {
		rel = ""
		attrs = windows.OBJ_CASE_INSENSITIVE
	}
	uStr, err := windows.NewNTUnicodeString(rel)
	if err != nil {
		return windows.InvalidHandle, err
	}
	objAttrs := windows.OBJECT_ATTRIBUTES{
		RootDirectory: dirH,
		ObjectName:    uStr,
		Attributes:    attrs,
	}
	objAttrs.Length = uint32(unsafe.Sizeof(objAttrs))

	var h windows.Handle
	var iosb windows.IO_STATUS_BLOCK
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	opts := windows.FILE_OPEN_FOR_BACKUP_INTENT | windows.FILE_SYNCHRONOUS_IO_NONALERT | createOpts

	err = windows.NtCreateFile(
		&h,
		windows.SYNCHRONIZE|access,
		&objAttrs,
		&iosb,
		nil,
		windows.FILE_ATTRIBUTE_NORMAL,
		share,
		windows.FILE_OPEN,
		opts,
		0,
		0,
	)
	if errors.Is(err, windows.STATUS_INVALID_PARAMETER) && attrs&ntObjDontReparse != 0 && createOpts&windows.FILE_OPEN_REPARSE_POINT != 0 {
		objAttrs.Attributes &^= ntObjDontReparse
		err = windows.NtCreateFile(
			&h,
			windows.SYNCHRONIZE|access,
			&objAttrs,
			&iosb,
			nil,
			windows.FILE_ATTRIBUTE_NORMAL,
			share,
			windows.FILE_OPEN,
			opts,
			0,
			0,
		)
	}
	if err != nil {
		return windows.InvalidHandle, mapNTStatus(err)
	}
	return h, nil
}

func statHandle(name, fullPath string, h windows.Handle) (EntryInfo, error) {
	return statHandleCore(name, fullPath, h, false)
}

func statHandleCore(name, fullPath string, h windows.Handle, includeSymlinkSize bool) (EntryInfo, error) {
	var d windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &d); err != nil {
		return EntryInfo{}, err
	}
	modTime := filetimeToTime(d.LastWriteTime)
	changeTime := modTime
	var fbi ntFileBasicInfo
	if err := windows.GetFileInformationByHandleEx(
		h,
		windows.FileBasicInfo,
		(*byte)(unsafe.Pointer(&fbi)),
		uint32(unsafe.Sizeof(fbi)),
	); err == nil && fbi.ChangeTime > 0 {
		changeTime = ticksToTime(uint64(fbi.ChangeTime))
	}

	mode := os.FileMode(0o666)
	if d.FileAttributes&windows.FILE_ATTRIBUTE_READONLY != 0 {
		mode = 0o444
	}
	kind := KindOther
	if d.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		var ti ntFileAttributeTagInfo
		if err := windows.GetFileInformationByHandleEx(
			h,
			windows.FileAttributeTagInfo,
			(*byte)(unsafe.Pointer(&ti)),
			uint32(unsafe.Sizeof(ti)),
		); err != nil {
			return EntryInfo{}, err
		}
		switch ti.ReparseTag {
		case windows.IO_REPARSE_TAG_SYMLINK:
			kind = KindSymlink
			mode |= os.ModeSymlink
		case ntIOReparseTagDedup:
			kind = KindRegular
		default:
			kind = KindOther
			mode |= os.ModeIrregular
		}
	} else if d.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		kind = KindDirectory
		mode |= os.ModeDir | 0o111
	} else if ft, ftErr := windows.GetFileType(h); ftErr == nil && ft == windows.FILE_TYPE_DISK {
		kind = KindRegular
	} else {
		kind = KindOther
		mode |= os.ModeIrregular
	}

	size := (uint64(d.FileSizeHigh) << 32) | uint64(d.FileSizeLow)
	switch kind {
	case KindRegular:
	case KindSymlink:
		size = 0
		if includeSymlinkSize {
			if target, rErr := readlinkHandle(h, fullPath); rErr == nil {
				size = uint64(len(target))
			}
		}
	default:
		size = 0
	}
	return EntryInfo{
		Name:          name,
		Path:          fullPath,
		Kind:          kind,
		Mode:          mode,
		ReadOnly:      kind == KindRegular && d.FileAttributes&windows.FILE_ATTRIBUTE_READONLY != 0,
		Size:          size,
		LinkCount:     uint64(d.NumberOfLinks),
		DeviceID:      uint64(d.VolumeSerialNumber),
		Inode:         (uint64(d.FileIndexHigh) << 32) | uint64(d.FileIndexLow),
		ModTime:       modTime,
		ChangeTime:    changeTime,
		HasModTime:    true,
		HasChangeTime: true,
		HasIdentity:   true,
	}, nil
}

func lstatAtRoot(r *os.Root, name, fullPath string) (EntryInfo, error) {
	return lstatAtRootCore(r, name, fullPath, false)
}

func lstatAtRootWithSize(r *os.Root, name, fullPath string) (EntryInfo, error) {
	return lstatAtRootCore(r, name, fullPath, true)
}

func lstatAtRootCore(r *os.Root, name, fullPath string, includeSymlinkSize bool) (EntryInfo, error) {
	dirFile, dirH, err := openRootDirHandle(r)
	if err != nil {
		return EntryInfo{}, mapEntryErr(fullPath, "openat-parent", err)
	}
	defer func() { _ = dirFile.Close() }()

	h, oErr := ntOpenAtNoFollow(dirH, cmp.Or(name, "."), windows.FILE_READ_ATTRIBUTES, windows.FILE_OPEN_REPARSE_POINT)
	runtime.KeepAlive(dirFile)
	if oErr != nil {
		return EntryInfo{}, mapEntryErr(fullPath, "lstatat", oErr)
	}
	defer func() { _ = windows.CloseHandle(h) }()

	info, stErr := statHandleCore(name, fullPath, h, includeSymlinkSize)
	if stErr != nil {
		return EntryInfo{}, &StorageFailureError{Path: fullPath, Op: "stat-handle", Err: stErr}
	}
	return info, nil
}

func verifyRootEntryIdentity(r *os.Root, name string, dev, ino uint64) error {
	info, err := lstatAtRoot(r, name, name)
	if err != nil {
		if errors.Is(err, ErrNoEntry) {
			return errStagingFenceBroken
		}
		return err
	}
	if !info.HasIdentity || info.DeviceID != dev || info.Inode != ino {
		return errStagingFenceBroken
	}
	return nil
}

func unlinkOwnedAtRoot(r *os.Root, name, fullPath string, openFile *os.File, dev, ino uint64) error {
	var closeErr error
	if openFile != nil {
		if err := openFile.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			closeErr = err
		}
	}
	info, err := lstatAtRoot(r, name, fullPath)
	if err != nil {
		if !errors.Is(err, ErrNoEntry) {
			return &StorageFailureError{Path: fullPath, Op: "unlink-staging", CleanupErr: err}
		}
	} else if info.HasIdentity && info.DeviceID == dev && info.Inode == ino {
		if rmErr := r.Remove(name); rmErr != nil && !isWinNotExistOrNotDir(rmErr) {
			return &StorageFailureError{Path: fullPath, Op: "unlink-staging", CleanupErr: rmErr}
		}
	}
	if closeErr != nil {
		return &StorageFailureError{Path: fullPath, Op: "close-staging", CleanupErr: closeErr}
	}
	return nil
}

func setHandleModTime(h windows.Handle, modTime time.Time) error {
	wt := timeToFiletime(modTime)
	return windows.SetFileTime(h, nil, &wt, &wt)
}

func setHandleReadOnly(h windows.Handle, readOnly bool) error {
	var d windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &d); err != nil {
		return err
	}
	attrs := d.FileAttributes
	if readOnly {
		attrs |= windows.FILE_ATTRIBUTE_READONLY
	} else {
		attrs &^= windows.FILE_ATTRIBUTE_READONLY
		if attrs == 0 {
			attrs = windows.FILE_ATTRIBUTE_NORMAL
		}
	}
	if attrs == d.FileAttributes {
		return nil
	}
	fbi := ntFileBasicInfo{FileAttributes: attrs}
	return windows.SetFileInformationByHandle(
		h,
		windows.FileBasicInfo,
		(*byte)(unsafe.Pointer(&fbi)),
		uint32(unsafe.Sizeof(fbi)),
	)
}

func setReadOnlyAtRoot(r *os.Root, name string, readOnly bool) error {
	dirFile, dirH, err := openRootDirHandle(r)
	if err != nil {
		return err
	}
	defer func() { _ = dirFile.Close() }()

	h, oErr := ntOpenAtNoFollow(dirH, name, windows.FILE_READ_ATTRIBUTES|windows.FILE_WRITE_ATTRIBUTES, windows.FILE_OPEN_REPARSE_POINT)
	runtime.KeepAlive(dirFile)
	if oErr != nil {
		return oErr
	}
	defer func() { _ = windows.CloseHandle(h) }()
	return setHandleReadOnly(h, readOnly)
}

func ntRenameRaw(srcRoot *os.Root, srcName string, dstRoot *os.Root, dstName string, replace bool) error {
	srcDirFile, srcDirH, err := openRootDirHandle(srcRoot)
	if err != nil {
		return err
	}
	defer func() { _ = srcDirFile.Close() }()

	dstDirFile := srcDirFile
	dstDirH := srcDirH
	if dstRoot != srcRoot {
		var dErr error
		dstDirFile, dstDirH, dErr = openRootDirHandle(dstRoot)
		if dErr != nil {
			return dErr
		}
		defer func() { _ = dstDirFile.Close() }()
	}

	srcH, oErr := ntOpenAtNoFollow(srcDirH, srcName, windows.DELETE, windows.FILE_OPEN_REPARSE_POINT)
	if oErr != nil {
		return oErr
	}
	defer func() { _ = windows.CloseHandle(srcH) }()

	p16, uErr := windows.UTF16FromString(dstName)
	if uErr != nil {
		return uErr
	}

	flags := uint32(ntFileRenamePosixSemantics)
	if replace {
		flags |= ntFileRenameReplaceIfExists | ntFileRenameIgnoreReadonlyAttribute
	}
	var renameEx ntFileRenameInfoEx
	if len(p16) > len(renameEx.FileName) {
		return syscall.EINVAL
	}
	renameEx.Flags = flags
	renameEx.RootDirectory = dstDirH
	copy(renameEx.FileName[:], p16)
	renameEx.FileNameLength = uint32((len(p16) - 1) * 2)

	var iosb windows.IO_STATUS_BLOCK
	rErr := windows.NtSetInformationFile(
		srcH,
		&iosb,
		(*byte)(unsafe.Pointer(&renameEx)),
		uint32(unsafe.Sizeof(renameEx)),
		ntFileRenameInformationEx,
	)
	if errors.Is(rErr, windows.STATUS_INVALID_PARAMETER) && replace {
		renameEx.Flags = ntFileRenamePosixSemantics | ntFileRenameReplaceIfExists
		rErr = windows.NtSetInformationFile(
			srcH,
			&iosb,
			(*byte)(unsafe.Pointer(&renameEx)),
			uint32(unsafe.Sizeof(renameEx)),
			ntFileRenameInformationEx,
		)
	}
	runtime.KeepAlive(srcDirFile)
	runtime.KeepAlive(dstDirFile)
	if rErr == nil {
		return nil
	}

	var renameLegacy ntFileRenameInfo
	if replace {
		renameLegacy.ReplaceIfExists = 1
	}
	renameLegacy.RootDirectory = dstDirH
	copy(renameLegacy.FileName[:], p16)
	renameLegacy.FileNameLength = renameEx.FileNameLength

	rErr = windows.NtSetInformationFile(
		srcH,
		&iosb,
		(*byte)(unsafe.Pointer(&renameLegacy)),
		uint32(unsafe.Sizeof(renameLegacy)),
		ntFileRenameInformation,
	)
	runtime.KeepAlive(srcDirFile)
	runtime.KeepAlive(dstDirFile)
	return mapNTStatus(rErr)
}

func ntRenameAt(srcRoot *os.Root, srcName string, dstRoot *os.Root, dstName string, replace bool, displayDstPath string) error {
	rErr := ntRenameRaw(srcRoot, srcName, dstRoot, dstName, replace)
	if rErr == nil || !replace {
		return rErr
	}

	dstInfo, dstErr := lstatAtRoot(dstRoot, dstName, displayDstPath)
	if dstErr == nil && dstInfo.Kind == KindDirectory {
		return &EntryExistsError{Path: displayDstPath}
	}

	swapErr := fsio.ReplaceWithBackupSwap(fsio.BackupSwapOps{
		InitialErr:         rErr,
		DstReadOnlyRegular: dstErr == nil && dstInfo.Kind == KindRegular && dstInfo.ReadOnly,
		ClearDstReadOnly: func() error {
			return setReadOnlyAtRoot(dstRoot, dstName, false)
		},
		RestoreDstReadOnly: func() {
			if curDst, cErr := lstatAtRoot(dstRoot, dstName, displayDstPath); cErr == nil && SameFile(curDst, dstInfo) {
				_ = setReadOnlyAtRoot(dstRoot, dstName, true)
			}
		},
		NeedsSymlinkSwap: func() bool {
			if dstErr != nil || dstInfo.Kind == KindDirectory {
				return false
			}
			srcInfo, srcErr := lstatAtRoot(srcRoot, srcName, displayDstPath)
			return srcErr == nil &&
				srcInfo.Kind != KindDirectory &&
				(srcInfo.Kind == KindSymlink || dstInfo.Kind == KindSymlink)
		},
		MoveReplace: func() error {
			return ntRenameRaw(srcRoot, srcName, dstRoot, dstName, true)
		},
		BackupDst: func(bakName string) error {
			return ntRenameRaw(dstRoot, dstName, dstRoot, bakName, false)
		},
		IsBackupCollision: isWinExistOrDirNotEmpty,
		RemoveBackup: func(bakName string) {
			_ = dstRoot.Remove(bakName)
		},
		RestoreBackup: func(bakName string) error {
			return ntRenameRaw(dstRoot, bakName, dstRoot, dstName, false)
		},
	})
	if errors.Is(swapErr, fsio.ErrDestinationDisplaced) {
		return &OutcomeUnknownError{
			Path:            displayDstPath,
			RenameCompleted: false,
			Err:             sanitizeCause(swapErr),
		}
	}
	return swapErr
}

func withSymlinkPrivilege(fn func() error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if windows.ImpersonateSelf(windows.SecurityImpersonation) != nil {
		return fn()
	}
	defer func() { _ = windows.RevertToSelf() }()

	var token windows.Token
	if windows.OpenThreadToken(windows.CurrentThread(), windows.TOKEN_QUERY|windows.TOKEN_ADJUST_PRIVILEGES, false, &token) != nil {
		return fn()
	}
	defer func() { _ = token.Close() }()

	privName, err := windows.UTF16PtrFromString("SeCreateSymbolicLinkPrivilege")
	if err != nil {
		return fn()
	}
	var tp windows.Tokenprivileges
	if windows.LookupPrivilegeValue(nil, privName, &tp.Privileges[0].Luid) != nil {
		return fn()
	}
	tp.PrivilegeCount = 1
	tp.Privileges[0].Attributes = windows.SE_PRIVILEGE_ENABLED
	_ = windows.AdjustTokenPrivileges(token, false, &tp, 0, nil, nil)
	return fn()
}

const (
	ntReparseHeaderOffset = 8
	ntSymlinkHeaderSize   = 20
)

func encodeWinSymlinkReparseBuffer(target string) ([]byte, error) {
	rel := !strings.ContainsRune(target, ':') && !strings.HasPrefix(target, `\\`) && !strings.HasPrefix(target, "//")
	subStr := target
	var flags uint32
	if rel {
		subStr = filepath.FromSlash(target)
		flags = ntSymlinkFlagRelative
	}
	subU16, sErr := windows.UTF16FromString(subStr)
	if sErr != nil {
		return nil, sErr
	}
	subU16 = subU16[:len(subU16)-1]
	printU16, pErr := windows.UTF16FromString(target)
	if pErr != nil {
		return nil, pErr
	}
	printU16 = printU16[:len(printU16)-1]

	subBytes := 2 * len(subU16)
	printBytes := 2 * len(printU16)
	totalLen := ntSymlinkHeaderSize + subBytes + printBytes
	if subBytes == 0 || totalLen > windows.MAXIMUM_REPARSE_DATA_BUFFER_SIZE {
		return nil, syscall.EINVAL
	}

	buf := make([]byte, totalLen)
	binary.LittleEndian.PutUint32(buf[0:4], windows.IO_REPARSE_TAG_SYMLINK)
	binary.LittleEndian.PutUint16(buf[4:6], uint16(totalLen-ntReparseHeaderOffset))
	binary.LittleEndian.PutUint16(buf[6:8], 0)
	binary.LittleEndian.PutUint16(buf[8:10], 0)
	binary.LittleEndian.PutUint16(buf[10:12], uint16(subBytes))
	binary.LittleEndian.PutUint16(buf[12:14], uint16(subBytes))
	binary.LittleEndian.PutUint16(buf[14:16], uint16(printBytes))
	binary.LittleEndian.PutUint32(buf[16:20], flags)

	off := ntSymlinkHeaderSize
	for _, u := range subU16 {
		binary.LittleEndian.PutUint16(buf[off:off+2], u)
		off += 2
	}
	for _, u := range printU16 {
		binary.LittleEndian.PutUint16(buf[off:off+2], u)
		off += 2
	}
	return buf, nil
}

func decodeWinSymlinkReparseBuffer(raw []byte, fullPath string) (string, error) {
	if len(raw) < ntSymlinkHeaderSize {
		return "", &StorageFailureError{Path: fullPath, Op: "readlinkat", Err: syscall.EINVAL}
	}
	tag := binary.LittleEndian.Uint32(raw[0:4])
	if tag != windows.IO_REPARSE_TAG_SYMLINK {
		return "", &NoEntryError{Path: fullPath, Reason: "entry is not a symbolic link"}
	}
	subOff := binary.LittleEndian.Uint16(raw[8:10])
	subLen := binary.LittleEndian.Uint16(raw[10:12])
	printOff := binary.LittleEndian.Uint16(raw[12:14])
	printLen := binary.LittleEndian.Uint16(raw[14:16])
	flags := binary.LittleEndian.Uint32(raw[16:20])

	pathBytes := raw[ntSymlinkHeaderSize:]
	decodeUTF16Slice := func(off, length uint16) (string, bool) {
		end := int(off) + int(length)
		if int(off) > len(pathBytes) || end > len(pathBytes) || length%2 != 0 {
			return "", false
		}
		if length == 0 {
			return "", true
		}
		u16 := make([]uint16, int(length)/2)
		for i := range u16 {
			pos := int(off) + 2*i
			u16[i] = binary.LittleEndian.Uint16(pathBytes[pos : pos+2])
		}
		return windows.UTF16ToString(u16), true
	}

	subStr, okSub := decodeUTF16Slice(subOff, subLen)
	if !okSub {
		return "", &StorageFailureError{Path: fullPath, Op: "readlinkat", Err: syscall.EINVAL}
	}
	isRel := flags&ntSymlinkFlagRelative != 0
	var out string
	if printLen > 0 {
		if printStr, okPrint := decodeUTF16Slice(printOff, printLen); okPrint && printStr != "" {
			if printStr == subStr {
				out = normalizeWinNTLinkPath(printStr, isRel)
			} else if filepath.FromSlash(printStr) == subStr {
				out = printStr
			}
		}
	}
	if out == "" {
		out = normalizeWinNTLinkPath(subStr, isRel)
	}
	if out == "" {
		return "", &StorageFailureError{Path: fullPath, Op: "readlinkat", Err: syscall.EINVAL}
	}
	return out, nil
}

func ntCreateSymlinkAtOnce(parentRoot *os.Root, linkName, target string, isDir bool) error {
	buf, bErr := encodeWinSymlinkReparseBuffer(target)
	if bErr != nil {
		return bErr
	}

	dirFile, dirH, err := openRootDirHandle(parentRoot)
	if err != nil {
		return err
	}
	defer func() { _ = dirFile.Close() }()

	uName, nErr := windows.NewNTUnicodeString(linkName)
	if nErr != nil {
		return nErr
	}
	objAttrs := windows.OBJECT_ATTRIBUTES{
		RootDirectory: dirH,
		ObjectName:    uName,
		Attributes:    windows.OBJ_CASE_INSENSITIVE,
	}
	objAttrs.Length = uint32(unsafe.Sizeof(objAttrs))

	createOpts := uint32(windows.FILE_OPEN_REPARSE_POINT | windows.FILE_OPEN_FOR_BACKUP_INTENT | windows.FILE_SYNCHRONOUS_IO_NONALERT)
	if isDir {
		createOpts |= windows.FILE_DIRECTORY_FILE
	} else {
		createOpts |= windows.FILE_NON_DIRECTORY_FILE
	}

	var h windows.Handle
	var iosb windows.IO_STATUS_BLOCK
	cErr := windows.NtCreateFile(
		&h,
		windows.SYNCHRONIZE|windows.FILE_WRITE_ATTRIBUTES|windows.DELETE,
		&objAttrs,
		&iosb,
		nil,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
		windows.FILE_CREATE,
		createOpts,
		0,
		0,
	)
	runtime.KeepAlive(dirFile)
	if cErr != nil {
		return mapNTStatus(cErr)
	}
	defer func() { _ = windows.CloseHandle(h) }()

	var bytesReturned uint32
	ioErr := windows.DeviceIoControl(
		h,
		windows.FSCTL_SET_REPARSE_POINT,
		&buf[0],
		uint32(len(buf)),
		nil,
		0,
		&bytesReturned,
		nil,
	)
	if ioErr != nil {
		disp := ntFileDispositionInfo{DeleteFile: 1}
		_ = windows.NtSetInformationFile(
			h,
			&iosb,
			(*byte)(unsafe.Pointer(&disp)),
			uint32(unsafe.Sizeof(disp)),
			ntFileDispositionInformation,
		)
		return ioErr
	}
	return nil
}

func ntCreateSymlinkAt(parentRoot *os.Root, linkName, target string, isDir bool) error {
	err := ntCreateSymlinkAtOnce(parentRoot, linkName, target, isDir)
	if errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) || errors.Is(err, windows.STATUS_PRIVILEGE_NOT_HELD) {
		return withSymlinkPrivilege(func() error {
			return ntCreateSymlinkAtOnce(parentRoot, linkName, target, isDir)
		})
	}
	return err
}

func normalizeWinNTLinkPath(raw string, isRel bool) string {
	if isRel {
		if strings.ContainsRune(raw, ':') || strings.HasPrefix(raw, `\\`) {
			return raw
		}
		return filepath.ToSlash(raw)
	}
	if strings.HasPrefix(raw, `\??\`) {
		s := raw[4:]
		if len(s) >= 2 && s[1] == ':' {
			return s
		}
		if strings.HasPrefix(s, `UNC\`) {
			return `\\` + s[4:]
		}
	}
	return raw
}

func readlinkHandle(h windows.Handle, fullPath string) (string, error) {
	buf := make([]byte, windows.MAXIMUM_REPARSE_DATA_BUFFER_SIZE)
	var bytesReturned uint32
	if ioErr := windows.DeviceIoControl(
		h,
		windows.FSCTL_GET_REPARSE_POINT,
		nil,
		0,
		&buf[0],
		uint32(len(buf)),
		&bytesReturned,
		nil,
	); ioErr != nil {
		return "", mapEntryErr(fullPath, "readlinkat", ioErr)
	}
	if int(bytesReturned) > len(buf) {
		return "", &StorageFailureError{Path: fullPath, Op: "readlinkat", Err: syscall.EINVAL}
	}
	return decodeWinSymlinkReparseBuffer(buf[:bytesReturned], fullPath)
}

func readlinkAtRoot(r *os.Root, name, fullPath string) (string, error) {
	dirFile, dirH, err := openRootDirHandle(r)
	if err != nil {
		return "", mapEntryErr(fullPath, "openat-parent", err)
	}
	defer func() { _ = dirFile.Close() }()

	h, oErr := ntOpenAtNoFollow(dirH, name, windows.FILE_READ_ATTRIBUTES, windows.FILE_OPEN_REPARSE_POINT)
	runtime.KeepAlive(dirFile)
	if oErr != nil {
		return "", mapEntryErr(fullPath, "readlinkat", oErr)
	}
	defer func() { _ = windows.CloseHandle(h) }()

	info, stErr := statHandleCore(name, fullPath, h, false)
	if stErr != nil {
		return "", &StorageFailureError{Path: fullPath, Op: "stat-handle", Err: stErr}
	}
	if info.Kind != KindSymlink {
		return "", &NoEntryError{Path: fullPath, Reason: "entry is not a symbolic link"}
	}
	return readlinkHandle(h, fullPath)
}

func (t *OSTree) targetResolvesToDirWithinTree(parentParts []string, target string) bool {
	if target == "" ||
		strings.HasPrefix(target, "/") ||
		strings.HasPrefix(target, `\`) ||
		strings.ContainsRune(target, ':') ||
		strings.ContainsRune(target, '\x00') {
		return false
	}
	stack := []*os.Root{t.root}
	defer func() {
		for _, item := range stack[1:] {
			_ = item.Close()
		}
	}()
	for _, p := range parentParts {
		next, err := stack[len(stack)-1].OpenRoot(p)
		if err != nil {
			return false
		}
		stack = append(stack, next)
	}
	queue := strings.Split(filepath.ToSlash(target), "/")
	for hops := 0; len(queue) > 0; {
		comp := queue[0]
		queue = queue[1:]
		if comp == "" || comp == "." {
			continue
		}
		if comp == ".." {
			if len(stack) <= 1 {
				return false
			}
			_ = stack[len(stack)-1].Close()
			stack = stack[:len(stack)-1]
			continue
		}
		if isInvalidWinComponent(comp) {
			return false
		}
		cur := stack[len(stack)-1]
		info, err := lstatAtRoot(cur, comp, comp)
		if err != nil {
			return false
		}
		switch info.Kind {
		case KindDirectory:
			if len(queue) == 0 {
				return true
			}
			next, oErr := cur.OpenRoot(comp)
			if oErr != nil {
				return false
			}
			stack = append(stack, next)
		case KindSymlink:
			hops++
			if hops > maxSymlinkHops {
				return false
			}
			lnkTarget, rErr := readlinkAtRoot(cur, comp, comp)
			if rErr != nil ||
				lnkTarget == "" ||
				strings.HasPrefix(lnkTarget, "/") ||
				strings.HasPrefix(lnkTarget, `\`) ||
				strings.ContainsRune(lnkTarget, ':') ||
				strings.ContainsRune(lnkTarget, '\x00') {
				return false
			}
			queue = append(strings.Split(filepath.ToSlash(lnkTarget), "/"), queue...)
		default:
			return false
		}
	}
	return true
}

func (t *OSTree) checkOpen(path, op string) error {
	if t == nil || t.root == nil || t.isClosed.Load() {
		return &StorageFailureError{Path: path, Op: op, Err: os.ErrClosed}
	}
	return nil
}

func (t *OSTree) withReadParent(ctx context.Context, path string, allowRoot bool, fn func(parentRoot *os.Root, base string) error) error {
	parts, err := admitWinTreeOp(ctx, path, allowRoot)
	if err != nil {
		return err
	}
	if err := t.checkOpen(path, "open-root"); err != nil {
		return err
	}
	return walkReadParent(path, parts, t.root, func(r *os.Root) { _ = r.Close() }, t.isExcludedTopLevel, func(cur *os.Root, comp string) (*os.Root, string, bool, error) {
		if err := validateWinComponent(path, comp); err != nil {
			return nil, "", false, err
		}
		info, stErr := lstatAtRoot(cur, comp, path)
		if stErr != nil {
			return nil, "", false, stErr
		}
		switch info.Kind {
		case KindDirectory:
			next, oErr := cur.OpenRoot(comp)
			if oErr != nil {
				if curInfo, lErr := lstatAtRoot(cur, comp, path); lErr == nil && curInfo.Kind == KindSymlink {
					return nil, "", false, &OutsideRootError{Path: path, Reason: "concurrent symlink replacement"}
				}
				return nil, "", false, mapEntryErr(path, "openat-dir", oErr)
			}
			if openedInfo, lErr := lstatAtRoot(next, "", path); lErr != nil {
				_ = next.Close()
				return nil, "", false, lErr
			} else if openedInfo.DeviceID != info.DeviceID || openedInfo.Inode != info.Inode {
				_ = next.Close()
				return nil, "", false, &OutsideRootError{Path: path, Reason: "concurrent directory replacement"}
			}
			return next, "", false, nil
		case KindSymlink:
			rawTarget, rErr := readlinkAtRoot(cur, comp, path)
			if rErr != nil {
				return nil, "", false, rErr
			}
			if rawTarget == "" ||
				strings.ContainsRune(rawTarget, ':') ||
				strings.HasPrefix(rawTarget, `\`) ||
				strings.HasPrefix(rawTarget, "/") ||
				strings.ContainsRune(rawTarget, '\x00') {
				return nil, "", false, &OutsideRootError{Path: path, Reason: "leading symbolic link leaves root"}
			}
			slashTarget := filepath.ToSlash(rawTarget)
			for seg := range strings.SplitSeq(slashTarget, "/") {
				if seg == "" || seg == "." || seg == ".." {
					continue
				}
				if err := validateWinComponent(path, seg); err != nil {
					return nil, "", false, err
				}
			}
			return nil, slashTarget, true, nil
		default:
			return nil, "", false, &NoEntryError{Path: path, Reason: "leading component is not a directory"}
		}
	}, fn)
}

func (t *OSTree) openOrCreateDir(parent *os.Root, comp, origPath string, create, isFinal bool) (*os.Root, bool, error) {
	created := false
	if create {
		if err := parent.Mkdir(comp, 0o777); err == nil {
			created = true
		} else if !isWinExistOrDirNotEmpty(err) {
			if info, lErr := lstatAtRoot(parent, comp, origPath); lErr == nil {
				if info.Kind == KindSymlink && !isFinal {
					return nil, false, &OutsideRootError{Path: origPath, Reason: "leading component is a symbolic link"}
				}
				if info.Kind != KindDirectory {
					if isFinal {
						return nil, false, &EntryExistsError{Path: origPath}
					}
					return nil, false, &NoEntryError{Path: origPath, Reason: "leading component is not a directory"}
				}
			} else if isWinDirDeletePending(parent, t.root, lErr) {
				return nil, false, &StorageFailureError{Path: origPath, Op: "mkdirat", Err: windows.ERROR_DELETE_PENDING}
			} else if errors.Is(err, windows.ERROR_ACCESS_DENIED) && errors.Is(lErr, ErrNoEntry) {
				// A delete-pending directory can finish disappearing between Mkdir and lstatAtRoot.
				if retryErr := parent.Mkdir(comp, 0o777); retryErr == nil {
					created = true
				} else if !isWinExistOrDirNotEmpty(retryErr) {
					if _, lErr2 := lstatAtRoot(parent, comp, origPath); isWinDirDeletePending(parent, t.root, lErr2) {
						return nil, false, &StorageFailureError{Path: origPath, Op: "mkdirat", Err: windows.ERROR_DELETE_PENDING}
					}
					return nil, false, &StorageFailureError{Path: origPath, Op: "mkdirat", Err: retryErr}
				}
			} else {
				return nil, false, &StorageFailureError{Path: origPath, Op: "mkdirat", Err: err}
			}
		}
	}

	info, stErr := lstatAtRoot(parent, comp, origPath)
	if stErr != nil {
		if errors.Is(stErr, ErrNoEntry) {
			return nil, false, &NoEntryError{Path: origPath, Reason: "missing parent directory"}
		}
		if isWinDirDeletePending(parent, t.root, stErr) {
			return nil, false, &StorageFailureError{Path: origPath, Op: "lstatat", Err: windows.ERROR_DELETE_PENDING}
		}
		return nil, false, stErr
	}
	if info.Kind == KindSymlink {
		if !isFinal {
			return nil, false, &OutsideRootError{Path: origPath, Reason: "leading component is a symbolic link"}
		}
		return nil, false, &EntryExistsError{Path: origPath}
	}
	if info.Kind != KindDirectory {
		if isFinal {
			return nil, false, &EntryExistsError{Path: origPath}
		}
		return nil, false, &NoEntryError{Path: origPath, Reason: "leading component is not a directory"}
	}

	next, oErr := parent.OpenRoot(comp)
	if oErr != nil {
		if curInfo, lErr := lstatAtRoot(parent, comp, origPath); lErr == nil && curInfo.Kind == KindSymlink {
			if !isFinal {
				return nil, false, &OutsideRootError{Path: origPath, Reason: "leading component is a symbolic link"}
			}
			return nil, false, &EntryExistsError{Path: origPath}
		} else if isWinDirDeletePending(parent, t.root, lErr) {
			return nil, false, &StorageFailureError{Path: origPath, Op: "openat-dir", Err: windows.ERROR_DELETE_PENDING}
		} else if errors.Is(lErr, ErrNoEntry) {
			return nil, false, &NoEntryError{Path: origPath, Reason: "missing parent directory"}
		}
		return nil, false, mapEntryErr(origPath, "openat-dir", oErr)
	}
	if openedInfo, lErr := lstatAtRoot(next, "", origPath); lErr != nil {
		if errors.Is(lErr, windows.ERROR_ACCESS_DENIED) {
			if _, pErr := lstatAtRoot(parent, comp, origPath); isWinDirDeletePending(parent, t.root, pErr) {
				_ = next.Close()
				return nil, false, &StorageFailureError{Path: origPath, Op: "openat-dir", Err: windows.ERROR_DELETE_PENDING}
			}
		}
		_ = next.Close()
		return nil, false, lErr
	} else if openedInfo.DeviceID != info.DeviceID || openedInfo.Inode != info.Inode {
		_ = next.Close()
		return nil, false, &OutsideRootError{Path: origPath, Reason: "concurrent directory replacement"}
	}
	if isFinal {
		_ = next.Close()
		return nil, created, nil
	}
	return next, created, nil
}

func (t *OSTree) withWriteParent(ctx context.Context, path string, allowRoot, createParents bool, fn func(parentRoot *os.Root, base string) error) error {
	parts, err := admitWinTreeOp(ctx, path, allowRoot)
	if err != nil {
		return err
	}
	if err := t.checkOpen(path, "open-root"); err != nil {
		return err
	}
	if len(parts) == 0 {
		return nil
	}
	return t.withWriteParentParts(path, parts, createParents, fn)
}

func (t *OSTree) withWriteParentParts(path string, parts []string, createParents bool, fn func(parentRoot *os.Root, base string) error) error {
	if err := t.checkOpen(path, "open-root"); err != nil {
		return err
	}
	if len(parts) > 0 && t.isExcludedTopLevel(parts[0]) {
		return &OutsideRootError{Path: path, Reason: "top-level entry is excluded"}
	}
	cur := t.root
	defer func() {
		if cur != nil && cur != t.root {
			_ = cur.Close()
		}
	}()
	for _, comp := range parts[:len(parts)-1] {
		next, _, oErr := t.openOrCreateDir(cur, comp, path, createParents, false)
		if oErr != nil {
			return oErr
		}
		if cur != t.root {
			_ = cur.Close()
		}
		cur = next
	}
	return fn(cur, parts[len(parts)-1])
}

// Lstat inspects the entry at path without following a final symbolic link.
func (t *OSTree) Lstat(ctx context.Context, path string) (info EntryInfo, err error) {
	return info, t.withReadParent(ctx, path, true, func(parentRoot *os.Root, base string) error {
		var stErr error
		info, stErr = lstatAtRootWithSize(parentRoot, base, path)
		return stErr
	})
}

func (t *OSTree) openRegularWithSize(ctx context.Context, path string) (f *os.File, size int64, err error) {
	return f, size, t.withReadParent(ctx, path, false, func(parentRoot *os.Root, base string) error {
		opened, oErr := parentRoot.OpenFile(base, os.O_RDONLY|syscall.FILE_FLAG_OPEN_REPARSE_POINT, 0)
		if oErr != nil {
			return mapEntryErr(path, "openat", oErr)
		}
		info, stErr := statHandle(base, path, windows.Handle(opened.Fd()))
		if stErr != nil {
			_ = opened.Close()
			return &StorageFailureError{Path: path, Op: "fstat", Err: stErr}
		}
		if info.Kind != KindRegular {
			_ = opened.Close()
			return &NoEntryError{Path: path, Reason: "entry is not a regular file"}
		}
		f = opened
		size = int64(min(info.Size, uint64(1<<62)))
		return nil
	})
}

// Open opens the regular file at path for reading without following a final symbolic link.
func (t *OSTree) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	f, _, err := t.openRegularWithSize(ctx, path)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// ReadFile reads and returns the complete byte content of the regular file at path.
func (t *OSTree) ReadFile(ctx context.Context, path string) ([]byte, error) {
	f, size, err := t.openRegularWithSize(ctx, path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := fsio.ReadAllSized(f, size)
	return data, mapEntryErr(path, "read", err)
}

// Readlink returns the symbolic-link target string of path without following it.
func (t *OSTree) Readlink(ctx context.Context, path string) (target string, err error) {
	return target, t.withReadParent(ctx, path, false, func(parentRoot *os.Root, base string) (rErr error) {
		target, rErr = readlinkAtRoot(parentRoot, base, path)
		return rErr
	})
}

// ReadDir lists the direct children of path sorted in ascending byte order of entry name.
func (t *OSTree) ReadDir(ctx context.Context, path string) (out []EntryInfo, err error) {
	return out, t.withReadParent(ctx, path, true, func(parentRoot *os.Root, base string) error {
		dirRoot := parentRoot
		if base != "" {
			info, stErr := lstatAtRoot(parentRoot, base, path)
			if stErr != nil {
				return stErr
			}
			if info.Kind != KindDirectory {
				return &NoEntryError{Path: path, Reason: "entry is not a directory"}
			}
			sub, oErr := parentRoot.OpenRoot(base)
			if oErr != nil {
				return mapEntryErr(path, "openat-readdir", oErr)
			}
			defer func() { _ = sub.Close() }()
			if subInfo, lErr := lstatAtRoot(sub, "", path); lErr != nil {
				return lErr
			} else if subInfo.DeviceID != info.DeviceID || subInfo.Inode != info.Inode {
				return &NoEntryError{Path: path, Reason: "concurrent entry replacement"}
			}
			dirRoot = sub
		}

		dirFile, _, oErr := openRootDirHandle(dirRoot)
		if oErr != nil {
			return mapEntryErr(path, "openat-readdir", oErr)
		}
		defer func() { _ = dirFile.Close() }()

		names, rErr := dirFile.Readdirnames(-1)
		if rErr != nil {
			return &StorageFailureError{Path: path, Op: "readdirnames", Err: rErr}
		}
		slices.Sort(names)
		isRootDir := base == "" || sameRootDirWin(dirRoot, t.root)
		out = make([]EntryInfo, 0, len(names))
		for _, n := range names {
			if isRootDir && t.isExcludedTopLevel(n) {
				continue
			}
			info, stErr := lstatAtRootWithSize(dirRoot, n, joinRelPath(path, n))
			if stErr == nil {
				out = append(out, info)
			} else if !errors.Is(stErr, ErrNoEntry) {
				return &StorageFailureError{Path: path, Op: "lstat-entry", Err: stErr}
			}
		}
		return nil
	})
}

// SetModTime updates the modification time of the regular file at path (including read-only files).
func (t *OSTree) SetModTime(ctx context.Context, path string, modTime time.Time) (out time.Time, err error) {
	return out, t.withWriteParent(ctx, path, false, false, func(parentRoot *os.Root, base string) error {
		dirFile, dirH, dErr := openRootDirHandle(parentRoot)
		if dErr != nil {
			return mapEntryErr(path, "openat-parent", dErr)
		}
		defer func() { _ = dirFile.Close() }()

		canFlush := true
		h, oErr := ntOpenAtNoFollow(
			dirH,
			base,
			windows.FILE_READ_ATTRIBUTES|windows.FILE_WRITE_ATTRIBUTES|windows.FILE_APPEND_DATA,
			windows.FILE_OPEN_REPARSE_POINT,
		)
		if oErr != nil && (errors.Is(oErr, windows.ERROR_ACCESS_DENIED) ||
			errors.Is(oErr, windows.ERROR_WRITE_PROTECT) ||
			errors.Is(oErr, windows.ERROR_SHARING_VIOLATION)) {
			canFlush = false
			h, oErr = ntOpenAtNoFollow(
				dirH,
				base,
				windows.FILE_READ_ATTRIBUTES|windows.FILE_WRITE_ATTRIBUTES,
				windows.FILE_OPEN_REPARSE_POINT,
			)
		}
		if oErr != nil && (errors.Is(oErr, windows.ERROR_ACCESS_DENIED) || errors.Is(oErr, windows.ERROR_WRITE_PROTECT)) {
			if rh, rErr := ntOpenAtNoFollow(dirH, base, windows.FILE_READ_ATTRIBUTES, windows.FILE_OPEN_REPARSE_POINT); rErr == nil {
				rInfo, stErr := statHandle(base, path, rh)
				_ = windows.CloseHandle(rh)
				if stErr == nil && rInfo.Kind != KindRegular {
					runtime.KeepAlive(dirFile)
					return &NoEntryError{Path: path, Reason: "entry is not a regular file"}
				}
			}
		}
		runtime.KeepAlive(dirFile)
		if oErr != nil {
			return mapEntryErr(path, "openat-utimes", oErr)
		}
		closed := false
		defer func() {
			if !closed {
				_ = windows.CloseHandle(h)
			}
		}()

		info, stErr := statHandle(base, path, h)
		if stErr != nil {
			return &StorageFailureError{Path: path, Op: "stat-handle", Err: stErr}
		}
		if info.Kind != KindRegular {
			return &NoEntryError{Path: path, Reason: "entry is not a regular file"}
		}
		if uErr := setHandleModTime(h, modTime); uErr != nil {
			return &StorageFailureError{Path: path, Op: "utimensat", Err: uErr}
		}
		var fErr error
		if canFlush {
			fErr = windows.FlushFileBuffers(h)
		}
		cErr := windows.CloseHandle(h)
		closed = true
		if sErr := errors.Join(fErr, cErr); sErr != nil {
			return &OutcomeUnknownError{Path: path, RenameCompleted: true, Err: sErr}
		}
		out = modTime
		return nil
	})
}

func (t *OSTree) stageAndCommit(ctx context.Context, path string, parts []string, symlinkTarget string, r io.Reader, opts WriteOptions, replace bool) error {
	return t.withWriteParentParts(path, parts, opts.CreateParents, func(parentRoot *os.Root, base string) error {
		if existInfo, lErr := lstatAtRoot(parentRoot, base, path); lErr == nil && (!replace || existInfo.Kind == KindDirectory) {
			return &EntryExistsError{Path: path}
		}
		symlinkIsDir := false
		if symlinkTarget != "" {
			symlinkIsDir = t.targetResolvesToDirWithinTree(parts[:len(parts)-1], symlinkTarget)
		}
		if symlinkTarget != "" && !replace {
			if sErr := ntCreateSymlinkAt(parentRoot, base, symlinkTarget, symlinkIsDir); isWinExistOrDirNotEmpty(sErr) {
				return &EntryExistsError{Path: path}
			} else if sErr != nil {
				return &StorageFailureError{Path: path, Op: "symlinkat", Err: sErr}
			}
			return nil
		}

		prefix, renameOp := ".tmp_ft", "renameat"
		if symlinkTarget != "" {
			prefix, renameOp = ".tmp_sym", "renameat-symlink"
		}
		for range 64 {
			var rnd [8]byte
			if _, rErr := rand.Read(rnd[:]); rErr != nil {
				return &StorageFailureError{Path: path, Op: "rand-temp", Err: rErr}
			}
			tmpName := prefix + "_" + hex.EncodeToString(rnd[:])
			var tmpFile *os.File
			if symlinkTarget != "" {
				if sErr := ntCreateSymlinkAt(parentRoot, tmpName, symlinkTarget, symlinkIsDir); isWinExistOrDirNotEmpty(sErr) {
					continue
				} else if sErr != nil {
					return &StorageFailureError{Path: path, Op: "symlinkat-staging", Err: sErr}
				}
			} else {
				f, oErr := parentRoot.OpenFile(
					tmpName,
					os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.FILE_FLAG_OPEN_REPARSE_POINT,
					0o666,
				)
				if isWinExistOrDirNotEmpty(oErr) {
					continue
				} else if oErr != nil {
					return &StorageFailureError{Path: path, Op: "openat-staging", Err: oErr}
				}
				tmpFile = f
			}

			var dev, ino uint64
			if tmpFile != nil {
				stInfo, stErr := statHandle(tmpName, tmpName, windows.Handle(tmpFile.Fd()))
				if stErr != nil {
					_ = tmpFile.Close()
					_ = parentRoot.Remove(tmpName)
					return &StorageFailureError{Path: path, Op: "fstat-staging", Err: stErr}
				}
				dev, ino = stInfo.DeviceID, stInfo.Inode
			} else {
				stInfo, stErr := lstatAtRoot(parentRoot, tmpName, tmpName)
				if stErr != nil {
					_ = parentRoot.Remove(tmpName)
					return &StorageFailureError{Path: path, Op: "lstat-staging", Err: stErr}
				}
				dev, ino = stInfo.DeviceID, stInfo.Inode
			}

			cleanup := func() error {
				return unlinkOwnedAtRoot(parentRoot, tmpName, path, tmpFile, dev, ino)
			}
			fail := func(op string, err error) error {
				return combinePriorAndCleanup(path, &StorageFailureError{Path: path, Op: op, Err: err}, cleanup())
			}

			if tmpFile != nil {
				if _, wErr := copyStagingStream(tmpFile, r); wErr != nil {
					return fail("write-staging", wErr)
				}
				h := windows.Handle(tmpFile.Fd())
				if !opts.ModTime.IsZero() {
					if mErr := setHandleModTime(h, opts.ModTime); mErr != nil {
						return fail("utimes-staging", mErr)
					}
				}
				if opts.ReadOnly {
					if rErr := setHandleReadOnly(h, true); rErr != nil {
						return fail("chmod-staging", rErr)
					}
				}
				if sErr := tmpFile.Sync(); sErr != nil {
					return fail("fsync-staging", sErr)
				}
				cErr := tmpFile.Close()
				tmpFile = nil
				if cErr != nil {
					return fail("close-staging", cErr)
				}
			}

			if err := ctx.Err(); err != nil {
				return combinePriorAndCleanup(path, err, cleanup())
			}
			if fErr := verifyRootEntryIdentity(parentRoot, tmpName, dev, ino); fErr != nil {
				return fail("verify-staging-fence", fErr)
			}

			var pubErr error
			if !replace {
				pubErr, renameOp = parentRoot.Link(tmpName, base), "linkat"
			} else {
				pubErr = ntRenameAt(parentRoot, tmpName, parentRoot, base, true, path)
			}
			if pubErr != nil {
				if errors.Is(pubErr, ErrOutcomeUnknown) || errors.Is(pubErr, ErrEntryExists) {
					return combinePriorAndCleanup(path, pubErr, cleanup())
				}
				if isWinExistOrDirNotEmpty(pubErr) {
					return combinePriorAndCleanup(path, &EntryExistsError{Path: path}, cleanup())
				}
				if replace {
					if existInfo, lErr := lstatAtRoot(parentRoot, base, path); lErr == nil && existInfo.Kind == KindDirectory {
						return combinePriorAndCleanup(path, &EntryExistsError{Path: path}, cleanup())
					}
				}
				return fail(renameOp, pubErr)
			}
			if !replace {
				if cErr := cleanup(); cErr != nil {
					var cUnderlying error
					if sf, ok := cErr.(*StorageFailureError); ok {
						cUnderlying = cmp.Or(sf.CleanupErr, sf.Err)
					} else {
						cUnderlying = cErr
					}
					return &OutcomeUnknownError{Path: path, RenameCompleted: true, CleanupErr: cUnderlying}
				}
			}
			return nil
		}
		return &StorageFailureError{Path: path, Op: renameOp, Err: os.ErrExist}
	})
}

func (t *OSTree) writeFileStream(ctx context.Context, path string, r io.Reader, opts WriteOptions, replace bool) error {
	parts, err := admitWinStreamOp(ctx, path, r)
	if err != nil {
		return err
	}
	return t.stageAndCommit(ctx, path, parts, "", r, opts, replace)
}

// AddFile creates path exclusively and writes data atomically.
func (t *OSTree) AddFile(ctx context.Context, path string, data []byte, opts WriteOptions) error {
	return t.writeFileStream(ctx, path, bytes.NewReader(data), opts, false)
}

// WriteStream creates path exclusively and streams r atomically.
func (t *OSTree) WriteStream(ctx context.Context, path string, r io.Reader, opts WriteOptions) error {
	return t.writeFileStream(ctx, path, r, opts, false)
}

// PublishFile writes data and atomically replaces or creates path.
func (t *OSTree) PublishFile(ctx context.Context, path string, data []byte, opts WriteOptions) error {
	return t.writeFileStream(ctx, path, bytes.NewReader(data), opts, true)
}

// PublishStream streams r and atomically replaces or creates path.
func (t *OSTree) PublishStream(ctx context.Context, path string, r io.Reader, opts WriteOptions) error {
	return t.writeFileStream(ctx, path, r, opts, true)
}

type osFileLock struct {
	tree             *OSTree
	parentRoot       *os.Root
	ownsParent       bool
	base             string
	lockBase         string
	compBase         string
	targetPath       string
	lockPath         string
	file             *os.File
	dev, ino         uint64
	compDev, compIno uint64
	hasComp          bool
	opts             WriteOptions
	sentinelOnly     bool

	mu         sync.Mutex
	committed  bool
	rolledBack bool
}

func (l *osFileLock) LockPath() string { return l.lockPath }

func (l *osFileLock) closeParentLocked() {
	if l.ownsParent && l.parentRoot != nil {
		_ = l.parentRoot.Close()
	}
	l.parentRoot = nil
	l.ownsParent = false
}

func (l *osFileLock) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.committed || l.rolledBack || l.file == nil {
		return 0, &StorageFailureError{Path: l.lockPath, Op: "write-lock", Err: os.ErrClosed}
	}
	n, err := l.file.Write(p)
	if err != nil {
		return n, &StorageFailureError{Path: l.lockPath, Op: "write-lock", Err: err}
	}
	return n, nil
}

func (l *osFileLock) Sync() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.committed || l.rolledBack || l.file == nil {
		return &StorageFailureError{Path: l.lockPath, Op: "sync-lock", Err: os.ErrClosed}
	}
	if err := l.file.Sync(); err != nil {
		return &StorageFailureError{Path: l.lockPath, Op: "fsync-lock", Err: err}
	}
	return nil
}

func (l *osFileLock) cleanupCompanionLocked() error {
	if !l.hasComp || l.parentRoot == nil {
		l.hasComp = false
		return nil
	}
	compBase, dev, ino := l.compBase, l.compDev, l.compIno
	l.hasComp = false
	uErr := unlinkOwnedAtRoot(l.parentRoot, compBase, l.targetPath+"~pid.lock", nil, dev, ino)
	if sf, ok := uErr.(*StorageFailureError); ok {
		return cmp.Or(sf.CleanupErr, sf.Err)
	}
	return uErr
}

func (l *osFileLock) cleanupOwnedLockLocked() error {
	var cErr error
	if l.file != nil {
		if err := l.file.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			cErr = err
		}
		l.file = nil
	}
	if l.parentRoot != nil {
		if compErr := l.cleanupCompanionLocked(); compErr != nil {
			cErr = errors.Join(cErr, compErr)
		}
		if fErr := verifyRootEntryIdentity(l.parentRoot, l.lockBase, l.dev, l.ino); fErr == nil {
			if rmErr := l.parentRoot.Remove(l.lockBase); rmErr != nil && !isWinNotExistOrNotDir(rmErr) {
				cErr = errors.Join(cErr, rmErr)
			}
		} else if !errors.Is(fErr, errStagingFenceBroken) {
			cErr = errors.Join(cErr, fErr)
		}
		l.closeParentLocked()
	}
	return cErr
}

func (l *osFileLock) Commit() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.committed || l.rolledBack || l.file == nil {
		return &StorageFailureError{Path: l.targetPath, Op: "commit-lock", Err: os.ErrClosed}
	}
	fail := func(op string, err error) error {
		cErr := l.cleanupOwnedLockLocked()
		l.rolledBack = true
		return combinePriorAndCleanup(l.targetPath, &StorageFailureError{Path: l.targetPath, Op: op, Err: err}, cErr)
	}
	if l.sentinelOnly {
		return fail("commit-lock", os.ErrInvalid)
	}

	h := windows.Handle(l.file.Fd())
	if !l.opts.ModTime.IsZero() {
		if mErr := setHandleModTime(h, l.opts.ModTime); mErr != nil {
			return fail("utimes-lock", mErr)
		}
	}
	if l.opts.ReadOnly {
		if rErr := setHandleReadOnly(h, true); rErr != nil {
			return fail("chmod-lock", rErr)
		}
	}
	if sErr := l.file.Sync(); sErr != nil {
		return fail("fsync-lock", sErr)
	}
	if cErr := l.file.Close(); cErr != nil {
		l.file = nil
		return fail("close-lock", cErr)
	}
	l.file = nil

	if fErr := verifyRootEntryIdentity(l.parentRoot, l.lockBase, l.dev, l.ino); fErr != nil {
		compErr := l.cleanupCompanionLocked()
		l.closeParentLocked()
		l.rolledBack = true
		return combinePriorAndCleanup(l.lockPath, &StorageFailureError{Path: l.lockPath, Op: "verify-lock-fence", Err: fErr}, compErr)
	}
	if compErr := l.cleanupCompanionLocked(); compErr != nil {
		return fail("cleanup-companion", compErr)
	}
	if rErr := ntRenameAt(l.parentRoot, l.lockBase, l.parentRoot, l.base, true, l.targetPath); rErr != nil {
		if errors.Is(rErr, ErrOutcomeUnknown) || errors.Is(rErr, ErrEntryExists) {
			cErr := l.cleanupOwnedLockLocked()
			l.rolledBack = true
			return combinePriorAndCleanup(l.targetPath, rErr, cErr)
		}
		var targetIsDir bool
		if existInfo, lErr := lstatAtRoot(l.parentRoot, l.base, l.targetPath); lErr == nil && existInfo.Kind == KindDirectory {
			targetIsDir = true
		}
		cErr := l.cleanupOwnedLockLocked()
		l.rolledBack = true
		if targetIsDir || isWinExistOrDirNotEmpty(rErr) {
			return combinePriorAndCleanup(l.targetPath, &EntryExistsError{Path: l.targetPath}, cErr)
		}
		return combinePriorAndCleanup(l.targetPath, &StorageFailureError{Path: l.targetPath, Op: "renameat-lock", Err: rErr}, cErr)
	}
	l.closeParentLocked()
	l.committed = true
	return nil
}

func createCompanionPIDWin(parentRoot *os.Root, compBase string, pid int) (dev, ino uint64, ok bool) {
	cf, err := parentRoot.OpenFile(
		compBase,
		os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.FILE_FLAG_OPEN_REPARSE_POINT,
		0o666,
	)
	if err != nil {
		return 0, 0, false
	}
	_, wErr := fmt.Fprintf(cf, "pid %d\n", pid)
	stInfo, stErr := statHandle(compBase, compBase, windows.Handle(cf.Fd()))
	cErr := cf.Close()
	if wErr != nil || stErr != nil || cErr != nil {
		if stErr == nil {
			_ = unlinkOwnedAtRoot(parentRoot, compBase, compBase, nil, stInfo.DeviceID, stInfo.Inode)
		}
		return 0, 0, false
	}
	return stInfo.DeviceID, stInfo.Inode, true
}

func (l *osFileLock) Rollback() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.committed || l.rolledBack {
		return nil
	}
	cErr := l.cleanupOwnedLockLocked()
	l.rolledBack = true
	if cErr != nil {
		return &StorageFailureError{Path: l.lockPath, Op: "rollback-lock", Err: cErr}
	}
	return nil
}

// LockFile acquires an exclusive `<path>.lock` lease confined to t.
func (t *OSTree) LockFile(ctx context.Context, path string, opts LockOptions) (FileLock, error) {
	if ctx == nil {
		panic("filetree: nil context.Context is misuse")
	}
	parts, err := ValidatePath(path, false)
	if err != nil {
		return nil, err
	}
	if err := validateWinParts(path, parts); err != nil {
		return nil, err
	}
	if opts.WaitBound < 0 {
		return nil, &StorageFailureError{Path: path, Op: "lock", Err: os.ErrInvalid}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := t.checkOpen(path, "lock"); err != nil {
		return nil, err
	}

	var (
		heldParent *os.Root
		ownsParent bool
	)
	targetBase := parts[len(parts)-1]
	lockBase := targetBase + ".lock"
	lockPath := path + ".lock"
	closeHeldParent := func() {
		if ownsParent && heldParent != nil {
			_ = heldParent.Close()
		}
		heldParent = nil
		ownsParent = false
	}
	resolveParent := func() error {
		closeHeldParent()
		return t.withWriteParentParts(path, parts, opts.CreateParents, func(parentRoot *os.Root, base string) error {
			if !opts.SentinelOnly {
				if existInfo, lErr := lstatAtRoot(parentRoot, base, path); lErr == nil && existInfo.Kind == KindDirectory {
					return &EntryExistsError{Path: path}
				}
			}
			dup, dErr := parentRoot.OpenRoot(".")
			if dErr != nil {
				if parentRoot != t.root && errors.Is(dErr, windows.ERROR_ACCESS_DENIED) {
					return &StorageFailureError{Path: path, Op: "dup-parent-root", Err: windows.ERROR_DELETE_PENDING}
				}
				return &StorageFailureError{Path: path, Op: "dup-parent-root", Err: dErr}
			}
			heldParent = dup
			ownsParent = true
			return nil
		})
	}
	isParentAccessGone := func(oErr error) bool {
		if isWinParentGoneErr(oErr) {
			return true
		}
		if !errors.Is(oErr, windows.ERROR_ACCESS_DENIED) {
			return false
		}
		// Opening inside a concurrently removed (delete-pending) parent
		// directory fails with ERROR_ACCESS_DENIED and lstatAtRoot also fails
		// opening "." on heldParent (distinct from ErrNoEntry on a readable
		// parent and lockBase-level ERROR_DELETE_PENDING).
		_, lErr := lstatAtRoot(heldParent, lockBase, lockPath)
		return lErr != nil && !errors.Is(lErr, ErrNoEntry) && !errors.Is(lErr, windows.ERROR_DELETE_PENDING)
	}

	start := time.Now()
	backoff := time.Millisecond
	retriedLockVanish := false
	for {
		if cErr := ctx.Err(); cErr != nil {
			closeHeldParent()
			return nil, cErr
		}
		if clsErr := t.checkOpen(lockPath, "openat-lock"); clsErr != nil {
			closeHeldParent()
			return nil, clsErr
		}
		if heldParent == nil {
			if rErr := resolveParent(); rErr != nil {
				if opts.CreateParents && len(parts) > 1 && isTransientWinParentRetryErr(rErr) {
					ok, wErr := waitLockStep(ctx, start, opts.WaitBound, &backoff)
					if wErr != nil {
						return nil, wErr
					}
					if ok {
						retriedLockVanish = false
						continue
					}
				}
				return nil, rErr
			}
		}
		f, oErr := heldParent.OpenFile(
			lockBase,
			os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.FILE_FLAG_OPEN_REPARSE_POINT,
			0o666,
		)
		if opts.CreateParents && len(parts) > 1 && oErr != nil && !isWinNoFollowOrLoopErr(oErr) && isParentAccessGone(oErr) {
			if rErr := resolveParent(); rErr != nil {
				if isTransientWinParentRetryErr(rErr) {
					ok, wErr := waitLockStep(ctx, start, opts.WaitBound, &backoff)
					if wErr != nil {
						return nil, wErr
					}
					if ok {
						retriedLockVanish = false
						continue
					}
				}
				return nil, rErr
			}
			f, oErr = heldParent.OpenFile(
				lockBase,
				os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.FILE_FLAG_OPEN_REPARSE_POINT,
				0o666,
			)
			if oErr != nil && !isWinNoFollowOrLoopErr(oErr) && isParentAccessGone(oErr) {
				closeHeldParent()
				ok, wErr := waitLockStep(ctx, start, opts.WaitBound, &backoff)
				if wErr != nil {
					return nil, wErr
				}
				if ok {
					retriedLockVanish = false
					continue
				}
				return nil, mapEntryErr(lockPath, "openat-lock", oErr)
			}
		}
		if oErr == nil {
			if clsErr := t.checkOpen(lockPath, "openat-lock"); clsErr != nil {
				_ = f.Close()
				_ = heldParent.Remove(lockBase)
				closeHeldParent()
				return nil, clsErr
			}
			stInfo, stErr := statHandle(lockBase, lockPath, windows.Handle(f.Fd()))
			if stErr != nil {
				_ = f.Close()
				_ = heldParent.Remove(lockBase)
				closeHeldParent()
				return nil, &StorageFailureError{Path: lockPath, Op: "fstat-lock", Err: stErr}
			}
			var (
				compBase         string
				compDev, compIno uint64
				hasComp          bool
			)
			if opts.CompanionPID > 0 {
				compBase = targetBase + "~pid.lock"
				compDev, compIno, hasComp = createCompanionPIDWin(heldParent, compBase, opts.CompanionPID)
			}
			return &osFileLock{
				tree:         t,
				parentRoot:   heldParent,
				ownsParent:   ownsParent,
				base:         targetBase,
				lockBase:     lockBase,
				compBase:     compBase,
				targetPath:   path,
				lockPath:     lockPath,
				file:         f,
				dev:          stInfo.DeviceID,
				ino:          stInfo.Inode,
				compDev:      compDev,
				compIno:      compIno,
				hasComp:      hasComp,
				opts:         opts.WriteOptions,
				sentinelOnly: opts.SentinelOnly,
			}, nil
		}

		if isWinNoFollowOrLoopErr(oErr) {
			closeHeldParent()
			return nil, &OutsideRootError{Path: lockPath, Reason: "lock path is a symbolic link"}
		}

		contended := isWinExistOrDirNotEmpty(oErr) ||
			errors.Is(oErr, windows.ERROR_SHARING_VIOLATION) ||
			errors.Is(oErr, windows.ERROR_LOCK_VIOLATION) ||
			errors.Is(oErr, windows.ERROR_ACCESS_DENIED)
		if !contended {
			closeHeldParent()
			return nil, mapEntryErr(lockPath, "openat-lock", oErr)
		}

		if lInfo, lErr := lstatAtRoot(heldParent, lockBase, lockPath); lErr == nil {
			switch lInfo.Kind {
			case KindSymlink:
				closeHeldParent()
				return nil, &OutsideRootError{Path: lockPath, Reason: "lock path is a symbolic link"}
			case KindDirectory:
				closeHeldParent()
				return nil, &EntryExistsError{Path: lockPath}
			}
		} else if errors.Is(oErr, windows.ERROR_ACCESS_DENIED) && !errors.Is(lErr, windows.ERROR_DELETE_PENDING) {
			if errors.Is(lErr, ErrNoEntry) && !retriedLockVanish {
				// A delete-pending lock file held briefly by another waiter can
				// finish disappearing between OpenFile and lstatAtRoot; retry once
				// immediately so a genuinely read-only parent still fails without waiting.
				retriedLockVanish = true
				continue
			}
			closeHeldParent()
			return nil, &StorageFailureError{Path: lockPath, Op: "openat-lock", Err: oErr}
		}
		retriedLockVanish = false
		if t.onLockContended != nil {
			t.onLockContended()
		}
		// Release heldParent before sleeping so concurrent parent pruning on
		// Windows is not kept delete-pending while this goroutine waits.
		closeHeldParent()

		ok, wErr := waitLockStep(ctx, start, opts.WaitBound, &backoff)
		if wErr != nil {
			return nil, wErr
		}
		if !ok {
			return nil, &LockHeldError{Path: lockPath}
		}
	}
}

// PutSymlink creates or atomically replaces a symbolic link at path pointing to target.
func (t *OSTree) PutSymlink(ctx context.Context, path, target string, replace bool) error {
	parts, err := admitWinSymlinkOp(ctx, path, target)
	if err != nil {
		return err
	}
	return t.stageAndCommit(ctx, path, parts, target, nil, WriteOptions{}, replace)
}

// MkdirAll creates path and any missing ancestor directories inside t.
func (t *OSTree) MkdirAll(ctx context.Context, path string) error {
	return t.withWriteParent(ctx, path, true, true, func(parentRoot *os.Root, base string) error {
		_, _, err := t.openOrCreateDir(parentRoot, base, path, true, true)
		return err
	})
}

// Remove unlinks a regular file, symbolic link, or empty directory at path without following links.
func (t *OSTree) Remove(ctx context.Context, path string) error {
	return t.withWriteParent(ctx, path, false, false, func(parentRoot *os.Root, base string) error {
		if _, stErr := lstatAtRoot(parentRoot, base, path); stErr != nil {
			return stErr
		}
		if rmErr := parentRoot.Remove(base); rmErr != nil {
			if isWinExistOrDirNotEmpty(rmErr) {
				return &EntryExistsError{Path: path}
			}
			return mapEntryErr(path, "unlinkat", rmErr)
		}
		return nil
	})
}

var errHardLinkFallback = errors.New("hard link unavailable")

func isWinHardLinkFallbackErr(err error) bool {
	return fsio.IsHardLinkFallback(err) || isWinNotExistOrNotDir(err)
}

func ntLinkHandleToRoot(srcH windows.Handle, dstRoot *os.Root, dstName string) error {
	dirFile, dirH, err := openRootDirHandle(dstRoot)
	if err != nil {
		return err
	}
	defer func() { _ = dirFile.Close() }()

	p16, uErr := windows.UTF16FromString(dstName)
	if uErr != nil {
		return uErr
	}
	var linkInfo ntFileLinkInfo
	if len(p16) > len(linkInfo.FileName) {
		return syscall.EINVAL
	}
	linkInfo.RootDirectory = dirH
	copy(linkInfo.FileName[:], p16)
	linkInfo.FileNameLength = uint32((len(p16) - 1) * 2)

	var iosb windows.IO_STATUS_BLOCK
	lErr := windows.NtSetInformationFile(
		srcH,
		&iosb,
		(*byte)(unsafe.Pointer(&linkInfo)),
		uint32(unsafe.Sizeof(linkInfo)),
		ntFileLinkInformation,
	)
	runtime.KeepAlive(dirFile)
	return mapNTStatus(lErr)
}

func lstatHostEntryIdentity(absPath string) (EntryInfo, bool) {
	pathp, err := windows.UTF16PtrFromString(absPath)
	if err != nil {
		return EntryInfo{}, false
	}
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	h, err := windows.CreateFile(
		pathp,
		windows.FILE_READ_ATTRIBUTES,
		share,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return EntryInfo{}, false
	}
	defer func() { _ = windows.CloseHandle(h) }()

	info, stErr := statHandleCore("", absPath, h, true)
	if stErr != nil {
		return EntryInfo{}, false
	}
	return info, true
}

// LinkExternalRegularFile opens srcHostPath without following a final symbolic
// link, optionally invokes verify on the open regular file handle, and
// atomically stages and publishes a hard link at confined tree-relative path
// dstRelPath.
func (t *OSTree) LinkExternalRegularFile(
	ctx context.Context,
	srcHostPath string,
	dstRelPath string,
	createParents bool,
	replace bool,
	verify func(r io.Reader) error,
) (bool, error) {
	parts, err := admitWinTreeOp(ctx, dstRelPath, false)
	if err != nil {
		return false, err
	}
	if err := t.checkOpen(dstRelPath, "linkat"); err != nil {
		return false, err
	}
	if srcHostPath == "" {
		return false, nil
	}

	pathp, pErr := windows.UTF16PtrFromString(srcHostPath)
	if pErr != nil {
		return false, nil
	}
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	flags := uint32(windows.FILE_FLAG_BACKUP_SEMANTICS | windows.FILE_FLAG_OPEN_REPARSE_POINT)
	srcH, oErr := windows.CreateFile(pathp, windows.GENERIC_READ, share, nil, windows.OPEN_EXISTING, flags, 0)
	if oErr != nil {
		return false, nil
	}
	srcFile := os.NewFile(uintptr(srcH), srcHostPath)
	defer func() { _ = srcFile.Close() }()

	srcInfo, stErr := statHandle("", srcHostPath, windows.Handle(srcFile.Fd()))
	if stErr != nil || srcInfo.Kind != KindRegular {
		return false, nil
	}

	if verify != nil {
		if vErr := verify(srcFile); vErr != nil {
			return false, vErr
		}
		afterInfo, aErr := statHandle("", srcHostPath, windows.Handle(srcFile.Fd()))
		if aErr != nil ||
			afterInfo.Size != srcInfo.Size ||
			!afterInfo.ModTime.Equal(srcInfo.ModTime) ||
			!afterInfo.ChangeTime.Equal(srcInfo.ChangeTime) {
			return false, nil
		}
	}

	wErr := t.withWriteParentParts(dstRelPath, parts, createParents, func(parentRoot *os.Root, base string) error {
		if existInfo, lErr := lstatAtRoot(parentRoot, base, dstRelPath); lErr == nil && (!replace || existInfo.Kind == KindDirectory) {
			return &EntryExistsError{Path: dstRelPath}
		}

		linkH, lhErr := windows.CreateFile(
			pathp,
			windows.SYNCHRONIZE|windows.FILE_READ_ATTRIBUTES|windows.FILE_WRITE_ATTRIBUTES,
			share,
			nil,
			windows.OPEN_EXISTING,
			flags,
			0,
		)
		if lhErr != nil {
			return errHardLinkFallback
		}
		defer func() { _ = windows.CloseHandle(linkH) }()

		linkInfo, liErr := statHandle("", srcHostPath, linkH)
		if liErr != nil ||
			linkInfo.Kind != KindRegular ||
			linkInfo.DeviceID != srcInfo.DeviceID ||
			linkInfo.Inode != srcInfo.Inode ||
			linkInfo.Size != srcInfo.Size {
			return errHardLinkFallback
		}

		for range 64 {
			var rnd [8]byte
			if _, rErr := rand.Read(rnd[:]); rErr != nil {
				return &StorageFailureError{Path: dstRelPath, Op: "rand-temp", Err: rErr}
			}
			tmpName := ".tmp_lnk_" + hex.EncodeToString(rnd[:])
			lErr := ntLinkHandleToRoot(linkH, parentRoot, tmpName)
			if isWinExistOrDirNotEmpty(lErr) {
				continue
			}
			if lErr != nil {
				if isWinHardLinkFallbackErr(lErr) {
					return errHardLinkFallback
				}
				return &StorageFailureError{Path: dstRelPath, Op: "linkat-staging", Err: lErr}
			}

			tmpInfo, tErr := lstatAtRoot(parentRoot, tmpName, tmpName)
			if tErr != nil ||
				!tmpInfo.HasIdentity ||
				tmpInfo.DeviceID != srcInfo.DeviceID ||
				tmpInfo.Inode != srcInfo.Inode {
				return errHardLinkFallback
			}
			if tmpInfo.Kind != KindRegular || tmpInfo.Size != srcInfo.Size {
				if cErr := unlinkOwnedAtRoot(parentRoot, tmpName, dstRelPath, nil, srcInfo.DeviceID, srcInfo.Inode); cErr != nil {
					return cErr
				}
				return errHardLinkFallback
			}
			if err := ctx.Err(); err != nil {
				cErr := unlinkOwnedAtRoot(parentRoot, tmpName, dstRelPath, nil, srcInfo.DeviceID, srcInfo.Inode)
				return combinePriorAndCleanup(dstRelPath, err, cErr)
			}
			if fErr := verifyRootEntryIdentity(parentRoot, tmpName, srcInfo.DeviceID, srcInfo.Inode); fErr != nil {
				if cErr := unlinkOwnedAtRoot(parentRoot, tmpName, dstRelPath, nil, srcInfo.DeviceID, srcInfo.Inode); cErr != nil {
					return cErr
				}
				return errHardLinkFallback
			}
			if !replace {
				pubErr := parentRoot.Link(tmpName, base)
				cErr := unlinkOwnedAtRoot(parentRoot, tmpName, dstRelPath, nil, srcInfo.DeviceID, srcInfo.Inode)
				if pubErr != nil {
					if isWinExistOrDirNotEmpty(pubErr) {
						return combinePriorAndCleanup(dstRelPath, &EntryExistsError{Path: dstRelPath}, cErr)
					}
					if isWinHardLinkFallbackErr(pubErr) {
						if cErr != nil {
							return cErr
						}
						return errHardLinkFallback
					}
					return combinePriorAndCleanup(dstRelPath, &StorageFailureError{Path: dstRelPath, Op: "linkat", Err: pubErr}, cErr)
				}
				if cErr != nil {
					var cUnderlying error
					if sf, ok := cErr.(*StorageFailureError); ok {
						cUnderlying = cmp.Or(sf.CleanupErr, sf.Err)
					} else {
						cUnderlying = cErr
					}
					return &OutcomeUnknownError{Path: dstRelPath, RenameCompleted: true, CleanupErr: cUnderlying}
				}
				return nil
			}
			if rErr := ntRenameAt(parentRoot, tmpName, parentRoot, base, true, dstRelPath); rErr != nil {
				cErr := unlinkOwnedAtRoot(parentRoot, tmpName, dstRelPath, nil, srcInfo.DeviceID, srcInfo.Inode)
				if errors.Is(rErr, ErrOutcomeUnknown) || errors.Is(rErr, ErrEntryExists) {
					return combinePriorAndCleanup(dstRelPath, rErr, cErr)
				}
				if isWinExistOrDirNotEmpty(rErr) {
					return combinePriorAndCleanup(dstRelPath, &EntryExistsError{Path: dstRelPath}, cErr)
				}
				if existInfo, eErr := lstatAtRoot(parentRoot, base, dstRelPath); eErr == nil && existInfo.Kind == KindDirectory {
					return combinePriorAndCleanup(dstRelPath, &EntryExistsError{Path: dstRelPath}, cErr)
				}
				return combinePriorAndCleanup(dstRelPath, &StorageFailureError{Path: dstRelPath, Op: "renameat", Err: rErr}, cErr)
			}
			return nil
		}
		return &StorageFailureError{Path: dstRelPath, Op: "linkat-staging", Err: os.ErrExist}
	})
	if errors.Is(wErr, errHardLinkFallback) {
		return false, nil
	}
	if wErr != nil {
		return false, wErr
	}
	return true, nil
}

func sameRootDirWin(a, b *os.Root) bool {
	if a == b {
		return true
	}
	infoA, errA := lstatAtRoot(a, "", "")
	infoB, errB := lstatAtRoot(b, "", "")
	if errA != nil || errB != nil {
		return false
	}
	return SameFile(infoA, infoB)
}

func rootDirHasExactNameWin(dir *os.Root, want string) bool {
	dirFile, _, err := openRootDirHandle(dir)
	if err != nil {
		return true
	}
	defer func() { _ = dirFile.Close() }()
	names, rErr := dirFile.Readdirnames(-1)
	if rErr != nil {
		return true
	}
	return slices.Contains(names, want)
}

func isCaseOnlyWinRename(srcParent *os.Root, srcBase string, srcInfo EntryInfo, dstParent *os.Root, dstBase string, dstInfo EntryInfo) bool {
	if srcBase == dstBase || !SameFile(srcInfo, dstInfo) {
		return false
	}
	if !sameRootDirWin(srcParent, dstParent) {
		return false
	}
	if srcInfo.Kind == KindDirectory || srcInfo.LinkCount <= 1 {
		return true
	}
	return !rootDirHasExactNameWin(dstParent, dstBase)
}

func hasAncestorSameFileWin(root *os.Root, parentParts []string, target EntryInfo) bool {
	cur := root
	for _, comp := range parentParts {
		info, stErr := lstatAtRoot(cur, comp, comp)
		if stErr != nil || info.Kind != KindDirectory {
			if cur != root {
				_ = cur.Close()
			}
			return false
		}
		if SameFile(info, target) {
			if cur != root {
				_ = cur.Close()
			}
			return true
		}
		next, oErr := cur.OpenRoot(comp)
		if cur != root {
			_ = cur.Close()
		}
		if oErr != nil {
			return false
		}
		cur = next
	}
	if cur != root {
		_ = cur.Close()
	}
	return false
}

// Rename atomically renames a confined entry (regular file, symbolic link, or
// directory) from srcPath to dstPath within t without traversing leading
// symbolic links.
func (t *OSTree) Rename(ctx context.Context, srcPath, dstPath string, replace bool) error {
	srcParts, err := admitWinTreeOp(ctx, srcPath, false)
	if err != nil {
		return err
	}
	dstParts, err := admitWinTreeOp(ctx, dstPath, false)
	if err != nil {
		return err
	}
	if err := t.checkOpen(dstPath, "renameat"); err != nil {
		return err
	}
	if strings.HasPrefix(dstPath, srcPath+"/") {
		return &EntryExistsError{Path: dstPath}
	}
	return t.withWriteParentParts(srcPath, srcParts, false, func(srcParent *os.Root, srcBase string) error {
		srcInfo, stErr := lstatAtRoot(srcParent, srcBase, srcPath)
		if stErr != nil {
			return stErr
		}
		srcIsDir := srcInfo.Kind == KindDirectory
		if srcIsDir && hasAncestorSameFileWin(t.root, dstParts[:len(dstParts)-1], srcInfo) {
			return &EntryExistsError{Path: dstPath}
		}
		return t.withWriteParentParts(dstPath, dstParts, false, func(dstParent *os.Root, dstBase string) error {
			if srcPath == dstPath {
				if !replace {
					return &EntryExistsError{Path: dstPath}
				}
				return nil
			}
			effectiveReplace := replace
			if existInfo, lErr := lstatAtRoot(dstParent, dstBase, dstPath); lErr == nil {
				if isCaseOnlyWinRename(srcParent, srcBase, srcInfo, dstParent, dstBase, existInfo) {
					effectiveReplace = true
				} else {
					dstIsDir := existInfo.Kind == KindDirectory
					if !replace || srcIsDir || dstIsDir {
						return &EntryExistsError{Path: dstPath}
					}
				}
			}
			if rErr := ntRenameAt(srcParent, srcBase, dstParent, dstBase, effectiveReplace, dstPath); rErr != nil {
				if errors.Is(rErr, ErrOutcomeUnknown) || errors.Is(rErr, ErrEntryExists) {
					return rErr
				}
				if isWinExistOrDirNotEmpty(rErr) || errors.Is(rErr, syscall.EINVAL) || errors.Is(rErr, windows.ERROR_INVALID_PARAMETER) {
					return &EntryExistsError{Path: dstPath}
				}
				return mapEntryErr(dstPath, "renameat", rErr)
			}
			return nil
		})
	})
}
