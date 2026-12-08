package lockfile

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/lib/fsio"
)

// TempOptions configures temporary staging files created via [CreateTemp] or
// [CreateTempPath].
type TempOptions struct {
	Perm          fsio.SharedPerm
	BaseMode      os.FileMode
	ReadOnlyFinal bool
	CreateParents bool
	ModTime       time.Time
	Suffix        string
	NoSyncDir     bool
}

// TempFile is an exclusively created temporary staging file (tmp_*).
type TempFile struct {
	mu               sync.Mutex
	path             string
	file             *os.File
	identity         fsio.FileIdentity
	curMode          os.FileMode
	finalMode        os.FileMode
	initialModTime   time.Time
	hasModTime       bool
	noSyncDir        bool
	owned, published bool
}

func resolveTempModes(opts TempOptions) (readOnlyFinal bool, openPerm os.FileMode) {
	readOnlyFinal = opts.ReadOnlyFinal
	openPerm = 0o666
	if opts.BaseMode != 0 {
		if (opts.BaseMode & 0o200) == 0 {
			readOnlyFinal = true
		}
		openPerm = opts.BaseMode | 0o200
	}
	return readOnlyFinal, openPerm
}

// CreateTemp creates an exclusive temporary staging file named
// tmp_<prefix>_<hex><opts.Suffix> inside dir.
func CreateTemp(ctx context.Context, dir, prefix string, opts TempOptions) (*TempFile, error) {
	if err := validateHostPath(dir); err != nil {
		return nil, err
	}
	if strings.ContainsAny(prefix, "/\\\x00") || strings.ContainsAny(opts.Suffix, "/\\\x00") {
		return nil, &StorageFailureError{Path: dir, Op: "create-temp", Err: os.ErrInvalid}
	}
	if err := checkCancel(ctx); err != nil {
		return nil, err
	}
	if opts.CreateParents {
		if err := ensureParentDir(dir, opts.Perm); err != nil {
			return nil, err
		}
	}
	readOnlyFinal, openPerm := resolveTempModes(opts)
	cleanPrefix := strings.TrimPrefix(prefix, "tmp_")
	for range 64 {
		var rnd [8]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return nil, &StorageFailureError{Path: dir, Op: "rand-temp", Err: err}
		}
		name := "tmp_" + hex.EncodeToString(rnd[:]) + opts.Suffix
		if cleanPrefix != "" {
			name = "tmp_" + cleanPrefix + "_" + hex.EncodeToString(rnd[:]) + opts.Suffix
		}
		tmpPath := filepath.Join(dir, name)
		f, err := fsio.OpenExclNoFollow(tmpPath, openPerm)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return nil, &StorageFailureError{Path: tmpPath, Op: "open-temp", Err: mapFsioErr(err)}
		}
		id, curMode, finalMode, fErr := finalizeCreatedFile(tmpPath, f, opts.Perm, readOnlyFinal, "temp")
		if fErr != nil {
			return nil, fErr
		}
		return &TempFile{
			path:           tmpPath,
			file:           f,
			identity:       id,
			curMode:        curMode,
			finalMode:      finalMode,
			initialModTime: opts.ModTime,
			hasModTime:     !opts.ModTime.IsZero(),
			noSyncDir:      opts.NoSyncDir,
			owned:          true,
		}, nil
	}
	return nil, &StorageFailureError{Path: dir, Op: "create-temp", Err: errors.New("exhausted temporary filename attempts")}
}

// CreateTempPath creates an exclusive staging file at an explicit path (such
// as packed-refs.new while holding packed-refs.lock), failing as
// [*StorageFailureError] when path already exists or cannot be created.
func CreateTempPath(ctx context.Context, path string, opts TempOptions) (*TempFile, error) {
	if err := validateHostPath(path); err != nil {
		return nil, err
	}
	if err := checkCancel(ctx); err != nil {
		return nil, err
	}
	if opts.CreateParents {
		if err := ensureParentDir(filepath.Dir(path), opts.Perm); err != nil {
			return nil, err
		}
	}
	readOnlyFinal, openPerm := resolveTempModes(opts)
	f, err := fsio.OpenExclNoFollow(path, openPerm)
	if err != nil {
		return nil, &StorageFailureError{Path: path, Op: "open-temp", Err: mapFsioErr(err)}
	}
	id, curMode, finalMode, fErr := finalizeCreatedFile(path, f, opts.Perm, readOnlyFinal, "temp")
	if fErr != nil {
		return nil, fErr
	}
	return &TempFile{
		path:           path,
		file:           f,
		identity:       id,
		curMode:        curMode,
		finalMode:      finalMode,
		initialModTime: opts.ModTime,
		hasModTime:     !opts.ModTime.IsZero(),
		noSyncDir:      opts.NoSyncDir,
		owned:          true,
	}, nil
}

// Path returns the filesystem path of the temporary staging file.
func (t *TempFile) Path() string { return t.path }

// Write appends p to the temporary staging file.
func (t *TempFile) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.owned || t.published || t.file == nil {
		return 0, &StorageFailureError{Path: t.path, Op: "write-temp", Err: os.ErrClosed}
	}
	n, err := t.file.Write(p)
	if err != nil {
		return n, &StorageFailureError{Path: t.path, Op: "write-temp", Err: err}
	}
	return n, nil
}

// ReadAt reads len(p) bytes from the temporary staging file starting at byte offset off.
func (t *TempFile) ReadAt(p []byte, off int64) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.owned || t.published || t.file == nil {
		return 0, &StorageFailureError{Path: t.path, Op: "readat-temp", Err: os.ErrClosed}
	}
	n, err := t.file.ReadAt(p, off)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, &StorageFailureError{Path: t.path, Op: "readat-temp", Err: err}
	}
	return n, err
}

// WriteAt writes len(p) bytes to the temporary staging file starting at byte offset off.
func (t *TempFile) WriteAt(p []byte, off int64) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.owned || t.published || t.file == nil {
		return 0, &StorageFailureError{Path: t.path, Op: "writeat-temp", Err: os.ErrClosed}
	}
	n, err := t.file.WriteAt(p, off)
	if err != nil {
		return n, &StorageFailureError{Path: t.path, Op: "writeat-temp", Err: err}
	}
	return n, nil
}

// Truncate resizes the temporary staging file to size bytes.
func (t *TempFile) Truncate(size int64) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.owned || t.published || t.file == nil {
		return &StorageFailureError{Path: t.path, Op: "truncate-temp", Err: os.ErrClosed}
	}
	if err := t.file.Truncate(size); err != nil {
		return &StorageFailureError{Path: t.path, Op: "truncate-temp", Err: err}
	}
	return nil
}

// SetInitialModTime records the modification timestamp applied to the staging
// file prior to publication in [TempFile.Publish] or [TempFile.PublishIfAbsent].
func (t *TempFile) SetInitialModTime(modTime time.Time) {
	t.mu.Lock()
	t.initialModTime, t.hasModTime = modTime, true
	t.mu.Unlock()
}

// Publish syncs the temporary file, verifies inode fencing, and atomically
// renames it onto targetPath.
func (t *TempFile) Publish(ctx context.Context, targetPath string) error {
	if err := validateHostPath(targetPath); err != nil {
		return err
	}
	if ctx == nil {
		panic("lockfile: nil context.Context in Publish is misuse")
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	if !t.owned || t.published || t.file == nil {
		return &StorageFailureError{Path: t.path, Op: "publish-temp", Err: os.ErrClosed}
	}
	if err := checkCancel(ctx); err != nil {
		return attachCleanupToCancelOrPrior(err, t.path, "publish-cancel", t.cleanupLocked())
	}
	if err := prepareStagedFile(t.path, t.file, &t.curMode, t.finalMode, t.hasModTime, t.initialModTime, "-temp", t.cleanupLocked); err != nil {
		return err
	}
	if err := checkCancel(ctx); err != nil {
		return attachCleanupToCancelOrPrior(err, t.path, "publish-cancel", t.cleanupLocked())
	}
	if fErr := fsio.VerifyOwnedIdentity(t.path, t.identity); fErr != nil {
		return combineStorageAndCleanup(t.path, "verify-temp-fence", fErr, t.cleanupLocked())
	}
	f := t.file
	t.file = nil
	if renErr := fsio.RenameReplace(t.path, targetPath); renErr != nil {
		t.owned = false
		return combineOutcomeOrStorage(targetPath, "rename-temp", renErr, cleanupOwnedFile(t.path, f, t.identity))
	}
	_ = f.Close()
	t.published, t.owned = true, false
	if !t.noSyncDir {
		if syncErr := fsio.SyncDir(filepath.Dir(targetPath)); syncErr != nil {
			return &OutcomeUnknownError{Path: targetPath, RenameCompleted: true, Err: syncErr}
		}
	}
	return nil
}

// PublishIfAbsent syncs the temporary file and publishes it to targetPath via
// hard link without overwriting an existing destination (falling back to an
// exclusive non-overwriting rename when hard links are unsupported on the
// target filesystem), unlinking any remaining staging path afterward and
// reporting whether targetPath already existed.
func (t *TempFile) PublishIfAbsent(ctx context.Context, targetPath string) (existed bool, err error) {
	return t.publishIfAbsentWithLinkFn(ctx, targetPath, fsio.LinkNoFollow)
}

// PublishIfAbsentOrKeep behaves like [TempFile.PublishIfAbsent], except that
// when targetPath already exists it retains the synced temporary file on disk
// so the caller can read or compare its contents before calling [TempFile.Cleanup].
func (t *TempFile) PublishIfAbsentOrKeep(ctx context.Context, targetPath string) (existed bool, err error) {
	return t.publishIfAbsentOpts(ctx, targetPath, fsio.LinkNoFollow, false)
}

func (t *TempFile) publishIfAbsentWithLinkFn(
	ctx context.Context,
	targetPath string,
	linkFn func(oldpath, newpath string) error,
) (existed bool, err error) {
	return t.publishIfAbsentOpts(ctx, targetPath, linkFn, true)
}

func (t *TempFile) publishIfAbsentOpts(
	ctx context.Context,
	targetPath string,
	linkFn func(oldpath, newpath string) error,
	cleanupOnExist bool,
) (existed bool, err error) {
	if err := validateHostPath(targetPath); err != nil {
		return false, err
	}
	if ctx == nil {
		panic("lockfile: nil context.Context in PublishIfAbsent is misuse")
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	if !t.owned || t.published || t.file == nil {
		return false, &StorageFailureError{Path: t.path, Op: "publish-if-absent", Err: os.ErrClosed}
	}
	if err := checkCancel(ctx); err != nil {
		return false, attachCleanupToCancelOrPrior(err, t.path, "publish-cancel", t.cleanupLocked())
	}
	if err := prepareStagedFile(t.path, t.file, &t.curMode, t.finalMode, t.hasModTime, t.initialModTime, "-temp", t.cleanupLocked); err != nil {
		return false, err
	}
	if err := checkCancel(ctx); err != nil {
		return false, attachCleanupToCancelOrPrior(err, t.path, "publish-cancel", t.cleanupLocked())
	}
	if fErr := fsio.VerifyOwnedIdentity(t.path, t.identity); fErr != nil {
		return false, combineStorageAndCleanup(t.path, "verify-temp-fence", fErr, t.cleanupLocked())
	}
	f := t.file
	t.file, t.owned = nil, false
	if closeErr := f.Close(); closeErr != nil {
		return false, combineStorageAndCleanup(t.path, "close-temp", closeErr, cleanupOwnedFile(t.path, nil, t.identity))
	}

	linkErr := linkFn(t.path, targetPath)
	var cleanupErr error
	if linkErr == nil {
		fErr := fsio.VerifyOwnedIdentity(t.path, t.identity)
		if fErr != nil && fsio.VerifyOwnedIdentity(targetPath, t.identity) == nil {
			fErr = nil
		}
		cleanupErr = cleanupOwnedFile(t.path, nil, t.identity)
		if fErr != nil {
			return false, combineStorageAndCleanup(t.path, "verify-temp-fence", fErr, cleanupErr)
		}
	} else if errors.Is(linkErr, os.ErrExist) {
		if !cleanupOnExist {
			t.owned = true
			return true, nil
		}
		return true, cleanupOwnedFile(t.path, nil, t.identity)
	} else if fsio.IsHardLinkFallback(linkErr) && !fsio.IsCrossDevice(linkErr) {
		if fErr := fsio.VerifyOwnedIdentity(t.path, t.identity); fErr != nil {
			return false, combineStorageAndCleanup(t.path, "verify-temp-fence", fErr, cleanupOwnedFile(t.path, nil, t.identity))
		}
		renErr := fsio.RenameExclusive(t.path, targetPath)
		if renErr != nil {
			if errors.Is(renErr, os.ErrExist) && !cleanupOnExist {
				t.owned = true
				return true, nil
			}
			cErr := cleanupOwnedFile(t.path, nil, t.identity)
			if errors.Is(renErr, os.ErrExist) {
				return true, cErr
			}
			return false, combineStorageAndCleanup(targetPath, "rename-temp", renErr, cErr)
		}
	} else {
		return false, combineStorageAndCleanup(targetPath, "link-temp", linkErr, cleanupOwnedFile(t.path, nil, t.identity))
	}

	t.published = true
	if !t.noSyncDir {
		if syncErr := fsio.SyncDir(filepath.Dir(targetPath)); syncErr != nil {
			var cUnderlying error
			if sf, ok := cleanupErr.(*StorageFailureError); ok {
				cUnderlying = sf.CleanupErr
			}
			return false, &OutcomeUnknownError{Path: targetPath, RenameCompleted: true, Err: syncErr, CleanupErr: cUnderlying}
		}
	}
	return false, cleanupErr
}

// Cleanup closes and unlinks the owned temporary staging file if it has not been published.
func (t *TempFile) Cleanup() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.owned || t.published {
		return nil
	}
	return t.cleanupLocked()
}

// Close cleans up the temporary staging file if it has not been published.
func (t *TempFile) Close() error { return t.Cleanup() }

func (t *TempFile) cleanupLocked() error {
	f := t.file
	t.file, t.owned = nil, false
	return cleanupOwnedFile(t.path, f, t.identity)
}

// WriteAtomic stages data in a temporary file in targetPath's directory,
// fsyncs it, atomically renames it over targetPath, and syncs the directory.
func WriteAtomic(ctx context.Context, targetPath string, data []byte, opts TempOptions) error {
	if err := validateHostPath(targetPath); err != nil {
		return err
	}
	tmp, err := CreateTemp(ctx, filepath.Dir(targetPath), "atomic", opts)
	if err != nil {
		return err
	}
	defer func() { _ = tmp.Close() }()
	if _, err := tmp.Write(data); err != nil {
		if cErr := tmp.Cleanup(); cErr != nil {
			return combineStorageAndCleanup(tmp.Path(), "write-atomic", err, cErr)
		}
		return err
	}
	return tmp.Publish(ctx, targetPath)
}

// UpdateFileModTimePrivate updates targetPath's modification time to modTime,
// replacing targetPath via [WriteAtomic] first if targetPath is a symbolic link
// or its hardlink count exceeds 1 so shared or linked targets are not mutated
// in place.
func UpdateFileModTimePrivate(ctx context.Context, targetPath string, modTime time.Time, perm fsio.SharedPerm) error {
	if err := validateHostPath(targetPath); err != nil {
		return err
	}
	if err := checkCancel(ctx); err != nil {
		return err
	}
	lfi, _, err := fsio.LstatWithIdentity(targetPath)
	if err != nil {
		return &StorageFailureError{Path: targetPath, Op: "stat", Err: mapFsioErr(err)}
	}
	fi := lfi
	isSymlink := lfi.Mode()&os.ModeSymlink != 0
	if isSymlink {
		var stErr error
		fi, _, stErr = fsio.StatWithIdentity(targetPath)
		if stErr != nil {
			return &StorageFailureError{Path: targetPath, Op: "stat", Err: mapFsioErr(stErr)}
		}
	}
	if !fi.Mode().IsRegular() {
		return &StorageFailureError{Path: targetPath, Op: "stat", Err: os.ErrInvalid}
	}
	if isSymlink || fsio.PathHardLinkCount(targetPath, fi) > 1 {
		_, data, rErr := fsio.ReadRegular(targetPath)
		if rErr != nil {
			return &StorageFailureError{Path: targetPath, Op: "read", Err: mapFsioErr(rErr)}
		}
		writable := fi.Mode()&0o200 != 0
		baseMode := fi.Mode().Perm()
		if baseMode == 0 {
			baseMode = 0o444
			if writable {
				baseMode = 0o644
			}
		}
		return WriteAtomic(ctx, targetPath, data, TempOptions{
			Perm:          perm,
			BaseMode:      baseMode,
			ReadOnlyFinal: !writable,
			CreateParents: true,
			ModTime:       modTime,
		})
	}
	if err := fsio.SetPathModTime(targetPath, modTime); err != nil {
		return &StorageFailureError{Path: targetPath, Op: "chtimes", Err: mapFsioErr(err)}
	}
	return nil
}
