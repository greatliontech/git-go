package fsio

import "os"

// SyncFile flushes f's modified data and metadata to persistent storage.
func SyncFile(f *os.File) error {
	if f == nil {
		panic("fsio: nil *os.File in SyncFile is misuse")
	}
	return f.Sync()
}

// SyncReadOnlyFile flushes f's metadata and data to persistent storage when f
// was opened read-only, ignoring OS-specific descriptor-mode rejections (such
// as POSIX EBADF/EINVAL/ENOTSUP/EOPNOTSUPP or Win32 ERROR_ACCESS_DENIED on
// read-only handles) while propagating genuine I/O failures.
func SyncReadOnlyFile(f *os.File) error {
	if f == nil {
		panic("fsio: nil *os.File in SyncReadOnlyFile is misuse")
	}
	err := f.Sync()
	if err != nil && isIgnorableReadOnlySyncErr(err) {
		return nil
	}
	return err
}

// SyncDir flushes directory entry changes in dir to persistent storage.
func SyncDir(dir string) error {
	return platformSyncDir(dir)
}

// SyncRegular opens path (following symlinks as os.Open does), verifies on the
// opened descriptor that it refers to a regular file, and flushes its data and
// metadata to persistent storage (succeeding on read-only regular files when
// the host OS requires write access on an open handle to flush buffers).
func SyncRegular(path string) error {
	return openAndSyncRegular(path, false)
}

// SyncRegularNoFollow opens path without following a trailing symlink, verifies
// on the opened descriptor that it refers to a regular file, and flushes its
// data and metadata to persistent storage (succeeding on read-only regular
// files when the host OS requires write access on an open handle to flush
// buffers).
func SyncRegularNoFollow(path string) error {
	trimmed, hadSep := splitTrailingSeparators(path)
	if hadSep {
		return rejectTrailingSepForRegularOp("open", path, trimmed)
	}
	return openAndSyncRegular(trimmed, true)
}
