//go:build windows

package fsio

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	ntFileRenameInformationEx           = 65
	ntFileRenameReplaceIfExists         = 0x00000001
	ntFileRenamePosixSemantics          = 0x00000002
	ntFileRenameIgnoreReadonlyAttribute = 0x00000040
)

type ntFileRenameInfoEx struct {
	Flags          uint32
	RootDirectory  windows.Handle
	FileNameLength uint32
	FileName       [windows.MAX_PATH]uint16
}

// ntRenameReplacePath performs a POSIX-semantics atomic rename via
// NtSetInformationFile(FileRenameInformationEx) so replacing an existing file
// succeeds even when concurrent readers hold FILE_SHARE_DELETE handles or the
// target carries FILE_ATTRIBUTE_READONLY.
func ntRenameReplacePath(oldpath, newpath string) error {
	if oldpath == "" || newpath == "" ||
		isWinSlash(oldpath[len(oldpath)-1]) || isWinSlash(newpath[len(newpath)-1]) {
		return errors.ErrUnsupported
	}
	dstBase := filepath.Base(newpath)
	if dstBase == "" || dstBase == "." || dstBase == ".." ||
		strings.ContainsAny(dstBase, `/\`) {
		return errors.ErrUnsupported
	}
	dstDir := filepath.Dir(newpath)

	p16, err := windows.UTF16FromString(dstBase)
	if err != nil {
		return err
	}
	var renameEx ntFileRenameInfoEx
	if len(p16) > len(renameEx.FileName) {
		return errors.ErrUnsupported
	}

	oldp, err := windows.UTF16PtrFromString(winLongPath(oldpath))
	if err != nil {
		return err
	}
	dstDirp, err := windows.UTF16PtrFromString(winLongPath(dstDir))
	if err != nil {
		return err
	}

	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	srcH, err := windows.CreateFile(oldp, windows.DELETE, share, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(srcH) }()

	dstDirH, err := windows.CreateFile(dstDirp, windows.FILE_LIST_DIRECTORY, share, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		dstDirH, err = windows.CreateFile(dstDirp, 0, share, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
		if err != nil {
			return err
		}
	}
	defer func() { _ = windows.CloseHandle(dstDirH) }()

	renameEx.Flags = ntFileRenameReplaceIfExists | ntFileRenamePosixSemantics | ntFileRenameIgnoreReadonlyAttribute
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
	if errors.Is(rErr, windows.STATUS_INVALID_PARAMETER) {
		renameEx.Flags = ntFileRenameReplaceIfExists | ntFileRenamePosixSemantics
		rErr = windows.NtSetInformationFile(
			srcH,
			&iosb,
			(*byte)(unsafe.Pointer(&renameEx)),
			uint32(unsafe.Sizeof(renameEx)),
			ntFileRenameInformationEx,
		)
	}
	return rErr
}

func moveFileReplaceRaw(oldpath, newpath string) error {
	if err := ntRenameReplacePath(oldpath, newpath); err == nil {
		return nil
	}
	oldp, err := windows.UTF16PtrFromString(winLongPath(oldpath))
	if err != nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	newp, err := windows.UTF16PtrFromString(winLongPath(newpath))
	if err != nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	if err := windows.MoveFileEx(oldp, newp, windows.MOVEFILE_REPLACE_EXISTING); err != nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	return nil
}

func platformRenameReplace(oldpath, newpath string) error {
	if oldpath == "" || newpath == "" {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.ENOENT}
	}
	err := moveFileReplaceRaw(oldpath, newpath)
	if err == nil || !errors.Is(err, os.ErrPermission) {
		return err
	}
	dstInfo, dstID, stErr := statPathWithIdentity(newpath, true)
	if stErr != nil || (dstInfo.Mode()&os.ModeSymlink == 0 && dstInfo.IsDir()) {
		return err
	}
	srcInfo, srcID, srcErr := statPathWithIdentity(oldpath, true)
	if srcErr != nil || (srcInfo.Mode()&os.ModeSymlink == 0 && srcInfo.IsDir()) {
		return err
	}
	if srcID.Valid() && dstID.Valid() {
		if srcID.SameAs(dstID) {
			return nil
		}
	} else if oldpath == newpath {
		return nil
	}
	parentDir := filepath.Dir(newpath)
	return ReplaceWithBackupSwap(BackupSwapOps{
		InitialErr:         err,
		DstReadOnlyRegular: dstInfo.Mode().IsRegular() && dstInfo.Mode()&0o200 == 0 && dstID.Valid(),
		ClearDstReadOnly: func() error {
			return setPathReadOnlyNoFollow(newpath, dstID, false)
		},
		RestoreDstReadOnly: func() {
			_ = setPathReadOnlyNoFollow(newpath, dstID, true)
		},
		NeedsSymlinkSwap: func() bool {
			return srcInfo.Mode()&os.ModeSymlink != 0 || dstInfo.Mode()&os.ModeSymlink != 0
		},
		MoveReplace: func() error {
			return moveFileReplaceRaw(oldpath, newpath)
		},
		BackupDst: func(bakName string) error {
			return platformRenameExclusive(newpath, filepath.Join(parentDir, bakName))
		},
		IsBackupCollision: func(bErr error) bool {
			return errors.Is(bErr, os.ErrExist)
		},
		RemoveBackup: func(bakName string) {
			_ = UnlinkOwnedOpenFile(filepath.Join(parentDir, bakName), nil, dstID)
		},
		RestoreBackup: func(bakName string) error {
			return platformRenameExclusive(filepath.Join(parentDir, bakName), newpath)
		},
	})
}

func platformRenameExclusive(oldpath, newpath string) error {
	if oldpath == "" || newpath == "" {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.ENOENT}
	}
	oldp, err := windows.UTF16PtrFromString(winLongPath(oldpath))
	if err != nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	newp, err := windows.UTF16PtrFromString(winLongPath(newpath))
	if err != nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	if err := windows.MoveFileEx(oldp, newp, 0); err != nil {
		if errors.Is(err, windows.ERROR_FILE_EXISTS) || errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: os.ErrExist}
		}
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	return nil
}

func platformRenameDirReplaceEmpty(oldpath, newpath string) error {
	if oldpath == "" || newpath == "" {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.ENOENT}
	}
	srcInfo, srcID, err := statPathWithIdentity(oldpath, true)
	if err != nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	if srcInfo.Mode()&os.ModeSymlink != 0 || !srcInfo.IsDir() {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: windows.ERROR_DIRECTORY}
	}
	if dstInfo, dstID, dErr := statPathWithIdentity(newpath, true); dErr == nil {
		if dstInfo.Mode()&os.ModeSymlink != 0 || !dstInfo.IsDir() {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: windows.ERROR_DIRECTORY}
		}
		if srcID.Valid() && dstID.Valid() {
			if srcID.SameAs(dstID) {
				return nil
			}
		} else if oldpath == newpath {
			return nil
		}
		entries, rErr := ReadDir(newpath)
		if rErr != nil {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: rErr}
		}
		if len(entries) > 0 {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: windows.ERROR_DIR_NOT_EMPTY}
		}
		if rmErr := platformRemoveEmptyDir(newpath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: rmErr}
		}
	}
	return platformRenameExclusive(oldpath, newpath)
}
