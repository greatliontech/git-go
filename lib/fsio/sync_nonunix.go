//go:build !unix && !windows

package fsio

import (
	"errors"
	"os"
	"syscall"
)

func isIgnorableReadOnlySyncErr(err error) bool {
	return errors.Is(err, os.ErrInvalid) ||
		errors.Is(err, os.ErrPermission) ||
		errors.Is(err, errors.ErrUnsupported)
}

func openAndSyncRegular(path string, noFollow bool) error {
	var lstatID FileIdentity
	if noFollow {
		info, id, err := platformLstatWithIdentity(path)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return &os.PathError{Op: "open", Path: path, Err: os.ErrInvalid}
		}
		if !info.Mode().IsRegular() {
			if info.IsDir() {
				return &os.PathError{Op: "sync", Path: path, Err: syscall.EISDIR}
			}
			return &os.PathError{Op: "sync", Path: path, Err: os.ErrInvalid}
		}
		lstatID = id
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	fInfo, stErr := f.Stat()
	if stErr != nil {
		_ = f.Close()
		return stErr
	}
	if !fInfo.Mode().IsRegular() {
		_ = f.Close()
		if fInfo.IsDir() {
			return &os.PathError{Op: "sync", Path: path, Err: syscall.EISDIR}
		}
		return &os.PathError{Op: "sync", Path: path, Err: os.ErrInvalid}
	}
	if noFollow && lstatID.Valid() && !identityOfFileInfo(fInfo).SameAs(lstatID) {
		_ = f.Close()
		return ErrBrokenFence
	}
	sErr := f.Sync()
	if isIgnorableReadOnlySyncErr(sErr) {
		sErr = nil
	}
	cErr := f.Close()
	return errors.Join(sErr, cErr)
}

// SyncDirFD is unsupported on platforms without POSIX directory descriptors.
func SyncDirFD(_ int) error {
	return errors.ErrUnsupported
}

func platformSyncDir(_ string) error { return nil }
