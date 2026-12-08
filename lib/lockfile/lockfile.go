// Package lockfile provides cross-process lockfiles (.lock and <stem>~<pid>.lock),
// PID fencing files (such as gc.pid), temporary staging files (tmp_*), and
// atomic publication by rename or hardlink over lib/fsio primitives.
//
// [Classify] resolves multi-step failure joins using precedence
// [KindOutcomeUnknown] > [KindLockHeld] > [KindStorageFailure] > [KindCanceled]
// so uncertain publication or rollback I/O failures are never masked as benign
// context cancellation, while stripping internal lockfile sentinels through
// wrapper nodes rather than string flattening so wrapped OS causes (such as
// [os.ErrPermission] and [*os.PathError]) remain inspectable via [errors.Is]
// and [errors.As].
//
// [AcquireOptions.CompanionPID] creates <stem>~pid.lock on a best-effort basis
// after <stem>.lock is acquired so stale companion files cannot deadlock
// primary lock acquisition, and unlinks the owned companion file before atomic
// rename or during rollback so diagnostic sidecars do not outlive the lock hold.
// [AcquireOptions.NoSyncDir] omits only the post-rename parent-directory fsync
// so multi-file batch writers can coalesce directory durability into a single
// batch barrier without bypassing O_NOFOLLOW creation, inode identity fencing,
// or owned [fsio.UnlinkOwnedOpenFile] cleanup.
package lockfile

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/lib/fsio"
)

func checkCancel(ctx context.Context) error {
	if ctx == nil {
		panic("lockfile: nil context.Context is misuse")
	}
	return ctx.Err()
}

// LockPath returns the standard Git lockfile path (<targetPath>.lock).
func LockPath(targetPath string) string { return targetPath + ".lock" }

// PIDScopedLockPath returns a PID-scoped lockfile path (<stemPath>~<pid>.lock).
func PIDScopedLockPath(stemPath string, pid int) string {
	return fmt.Sprintf("%s~%d.lock", stemPath, pid)
}

// CompanionLockPath returns the companion PID lockfile path (<stem>~pid.lock)
// for a standard .lock path (<stem>.lock), or ("", false) when lockPath does
// not end with ".lock" after a non-empty filename stem.
func CompanionLockPath(lockPath string) (string, bool) {
	if !strings.HasSuffix(lockPath, ".lock") {
		return "", false
	}
	stem := lockPath[:len(lockPath)-len(".lock")]
	if stem == "" ||
		strings.HasSuffix(stem, "/") ||
		strings.HasSuffix(stem, `\`) ||
		strings.HasSuffix(stem, ":") ||
		stem == filepath.VolumeName(stem) {
		return "", false
	}
	return stem + "~pid.lock", true
}

// AcquireOptions configures exclusive lockfile acquisition.
type AcquireOptions struct {
	WaitBound     time.Duration
	Perm          fsio.SharedPerm
	BaseMode      os.FileMode
	CreateParents bool
	NoSyncDir     bool
	// CompanionPID, when positive on a .lock path, creates a best-effort
	// exclusive <stem>~pid.lock companion file holding "pid <CompanionPID>\n"
	// and unlinks it (when owned) upon Commit or Rollback.
	CompanionPID int
}

// FileLock represents an exclusively created lockfile owned by the caller.
type FileLock struct {
	mu               sync.Mutex
	lockPath         string
	targetPath       string
	file             *os.File
	identity         fsio.FileIdentity
	companionPath    string
	companionID      fsio.FileIdentity
	hasCompanion     bool
	perm             fsio.SharedPerm
	curMode          os.FileMode
	finalMode        os.FileMode
	initialModTime   time.Time
	hasModTime       bool
	noSyncDir        bool
	owned, committed bool
}

// Acquire acquires <targetPath>.lock for atomic publication to targetPath.
func Acquire(ctx context.Context, targetPath string, opts AcquireOptions) (*FileLock, error) {
	if err := validateHostPath(targetPath); err != nil {
		return nil, err
	}
	if opts.BaseMode == 0 {
		opts.BaseMode = 0o666
	}
	return acquireInternal(ctx, LockPath(targetPath), targetPath, opts)
}

// AcquirePath acquires an explicit lockfile at lockPath.
func AcquirePath(ctx context.Context, lockPath string, opts AcquireOptions) (*FileLock, error) {
	if err := validateHostPath(lockPath); err != nil {
		return nil, err
	}
	if opts.BaseMode == 0 {
		opts.BaseMode = 0o600
	}
	return acquireInternal(ctx, lockPath, "", opts)
}

// AcquirePIDScoped acquires <stemPath>~<pid>.lock for publication to targetPath.
func AcquirePIDScoped(ctx context.Context, stemPath, targetPath string, pid int, opts AcquireOptions) (*FileLock, error) {
	if err := validateHostPath(stemPath); err != nil {
		return nil, err
	}
	if targetPath != "" {
		if err := validateHostPath(targetPath); err != nil {
			return nil, err
		}
	}
	if pid <= 0 {
		return nil, &StorageFailureError{Path: stemPath, Op: "acquire-pid-scoped", Err: os.ErrInvalid}
	}
	if opts.BaseMode == 0 {
		opts.BaseMode = 0o600
		if targetPath != "" {
			opts.BaseMode = 0o666
		}
	}
	return acquireInternal(ctx, PIDScopedLockPath(stemPath, pid), targetPath, opts)
}

func validateHostPath(p string) error {
	if p == "" || strings.ContainsRune(p, '\x00') {
		return &StorageFailureError{Path: p, Op: "validate-path", Err: os.ErrInvalid}
	}
	return nil
}

func ensureParentDir(dir string, perm fsio.SharedPerm) error {
	if err := fsio.EnsureDir(dir, perm); err != nil {
		return &StorageFailureError{Path: dir, Op: "mkdir", Err: mapFsioErr(err)}
	}
	return nil
}

func finalizeCreatedFile(path string, f *os.File, perm fsio.SharedPerm, readOnlyFinal bool, opPrefix string) (fsio.FileIdentity, os.FileMode, os.FileMode, error) {
	id, createdMode, stErr := fsio.IdentityAndModeOfFile(f)
	if stErr != nil {
		_ = cleanupOwnedFile(path, f, fsio.FileIdentity{})
		return fsio.FileIdentity{}, 0, 0, &StorageFailureError{Path: path, Op: "stat-" + opPrefix, Err: mapFsioErr(stErr)}
	}
	effectiveCreated := createdMode
	if readOnlyFinal {
		effectiveCreated &^= 0o222
	}
	finalMode := fsio.CalcSharedPerm(perm, effectiveCreated, false)
	curMode := createdMode
	if !perm.IsUmask() {
		if stageMode := finalMode | 0o200; stageMode != curMode {
			if chErr := f.Chmod(stageMode); chErr != nil {
				return fsio.FileIdentity{}, 0, 0, combineStorageAndCleanup(path, "chmod-"+opPrefix, chErr, cleanupOwnedFile(path, f, id))
			}
			curMode = stageMode
		}
	}
	return id, curMode, finalMode, nil
}

// WaitBackoff sleeps up to min(time.Until(deadline), *backoff) while doubling
// *backoff from an initial 1ms step up to 10ms, returning (false, nil) when
// deadline has elapsed or (false, ctx.Err()) when ctx cancels.
func WaitBackoff(ctx context.Context, deadline time.Time, backoff *time.Duration) (bool, error) {
	if err := checkCancel(ctx); err != nil {
		return false, err
	}
	cur := time.Duration(0)
	if backoff != nil {
		cur = *backoff
	}
	next, ok, err := fsio.WaitBackoffStep(ctx, deadline, cur, 10*time.Millisecond)
	if backoff != nil && ok {
		*backoff = next
	}
	return ok, err
}

func waitLockBackoff(ctx context.Context, start time.Time, waitBound time.Duration, backoff *time.Duration) (bool, error) {
	if waitBound <= 0 {
		return false, nil
	}
	return WaitBackoff(ctx, start.Add(waitBound), backoff)
}

func createCompanionPIDFile(pidPath string, openPerm os.FileMode, perm fsio.SharedPerm, pid int) (fsio.FileIdentity, bool) {
	pf, err := fsio.OpenExclNoFollow(pidPath, openPerm)
	if err != nil {
		return fsio.FileIdentity{}, false
	}
	id, _, _, fErr := finalizeCreatedFile(pidPath, pf, perm, false, "companion-pid")
	if fErr != nil {
		return fsio.FileIdentity{}, false
	}
	payload := fmt.Sprintf("pid %d\n", pid)
	n, wErr := pf.WriteString(payload)
	if wErr != nil || n != len(payload) {
		_ = cleanupOwnedFile(pidPath, pf, id)
		return fsio.FileIdentity{}, false
	}
	if closeErr := pf.Close(); closeErr != nil {
		_ = cleanupOwnedFile(pidPath, nil, id)
		return fsio.FileIdentity{}, false
	}
	return id, true
}

func acquireInternal(ctx context.Context, lockPath, targetPath string, opts AcquireOptions) (*FileLock, error) {
	if opts.WaitBound < 0 {
		return nil, &StorageFailureError{Path: lockPath, Op: "acquire-lock", Err: errors.New("negative lock wait bound")}
	}
	if err := checkCancel(ctx); err != nil {
		return nil, err
	}
	if opts.CreateParents {
		if err := ensureParentDir(filepath.Dir(lockPath), opts.Perm); err != nil {
			return nil, err
		}
	}
	readOnlyFinal := (opts.BaseMode & 0o200) == 0
	openPerm := opts.BaseMode | 0o200
	start, backoff := time.Now(), time.Millisecond
	for {
		if err := checkCancel(ctx); err != nil {
			return nil, err
		}
		f, err := fsio.OpenExclNoFollow(lockPath, openPerm)
		if err == nil {
			id, curMode, finalMode, fErr := finalizeCreatedFile(lockPath, f, opts.Perm, readOnlyFinal, "lock")
			if fErr != nil {
				return nil, fErr
			}
			fl := &FileLock{
				lockPath: lockPath, targetPath: targetPath, file: f, identity: id,
				perm: opts.Perm, curMode: curMode, finalMode: finalMode,
				noSyncDir: opts.NoSyncDir, owned: true,
			}
			if opts.CompanionPID > 0 {
				if pidPath, ok := CompanionLockPath(lockPath); ok {
					if compID, compOK := createCompanionPIDFile(pidPath, openPerm, opts.Perm, opts.CompanionPID); compOK {
						fl.companionPath = pidPath
						fl.companionID = compID
						fl.hasCompanion = true
					}
				}
			}
			return fl, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, &StorageFailureError{Path: lockPath, Op: "open-lock", Err: mapFsioErr(err)}
		}
		ok, wErr := waitLockBackoff(ctx, start, opts.WaitBound, &backoff)
		if wErr != nil {
			return nil, wErr
		}
		if !ok {
			return nil, &LockHeldError{Path: lockPath}
		}
	}
}

// Path returns the filesystem path of the `.lock` staging file.
func (l *FileLock) Path() string { return l.lockPath }

// TargetPath returns the destination path to which [FileLock.Commit] publishes,
// or "" when acquired via [AcquirePath].
func (l *FileLock) TargetPath() string { return l.targetPath }

// Owned reports whether l currently holds an uncommitted, unrolled-back lockfile.
func (l *FileLock) Owned() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.owned && !l.committed
}

// StillPresent reports whether l is still owned and its on-disk `.lock` path
// retains the same inode identity captured at acquisition.
func (l *FileLock) StillPresent() bool {
	l.mu.Lock()
	owned, id, path := l.owned && !l.committed, l.identity, l.lockPath
	l.mu.Unlock()
	if !owned {
		return false
	}
	cur, err := fsio.IdentityOfPathLstat(path)
	return err == nil && id.SameAs(cur)
}

// Write appends p to the staged lockfile.
func (l *FileLock) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.owned || l.committed || l.file == nil {
		return 0, &StorageFailureError{Path: l.lockPath, Op: "write-lock", Err: os.ErrClosed}
	}
	n, err := l.file.Write(p)
	if err != nil {
		return n, &StorageFailureError{Path: l.lockPath, Op: "write-lock", Err: err}
	}
	return n, nil
}

// Truncate resizes the staged lockfile to size bytes.
func (l *FileLock) Truncate(size int64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.owned || l.committed || l.file == nil {
		return &StorageFailureError{Path: l.lockPath, Op: "truncate-lock", Err: os.ErrClosed}
	}
	if err := l.file.Truncate(size); err != nil {
		return &StorageFailureError{Path: l.lockPath, Op: "truncate-lock", Err: err}
	}
	return nil
}

// Seek repositions the read/write offset of the staged lockfile.
func (l *FileLock) Seek(offset int64, whence int) (int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.owned || l.committed || l.file == nil {
		return 0, &StorageFailureError{Path: l.lockPath, Op: "seek-lock", Err: os.ErrClosed}
	}
	pos, err := l.file.Seek(offset, whence)
	if err != nil {
		return pos, &StorageFailureError{Path: l.lockPath, Op: "seek-lock", Err: err}
	}
	return pos, nil
}

// SetInitialModTime records the modification timestamp applied to the staged
// lockfile prior to atomic rename in [FileLock.Commit] or [FileLock.CommitTo].
func (l *FileLock) SetInitialModTime(t time.Time) {
	l.mu.Lock()
	l.initialModTime, l.hasModTime = t, true
	l.mu.Unlock()
}

// Sync flushes buffered writes on the staged lockfile to persistent storage.
func (l *FileLock) Sync() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.owned || l.committed || l.file == nil {
		return &StorageFailureError{Path: l.lockPath, Op: "sync-lock", Err: os.ErrClosed}
	}
	if err := fsio.SyncFile(l.file); err != nil {
		return &StorageFailureError{Path: l.lockPath, Op: "fsync", Err: err}
	}
	return nil
}

func prepareStagedFile(path string, f *os.File, curMode *os.FileMode, finalMode os.FileMode, hasModTime bool, modTime time.Time, opSuffix string, cleanup func() error) error {
	if *curMode != finalMode {
		if err := f.Chmod(finalMode); err != nil {
			return combineStorageAndCleanup(path, "chmod"+opSuffix, err, cleanup())
		}
		*curMode = finalMode
	}
	if hasModTime {
		if err := fsio.SetOpenFileModTime(f, modTime); err != nil {
			return combineStorageAndCleanup(path, "chtimes"+opSuffix, err, cleanup())
		}
	}
	if err := fsio.SyncFile(f); err != nil {
		return combineStorageAndCleanup(path, "fsync"+opSuffix, err, cleanup())
	}
	return nil
}

// Commit syncs the staged lockfile, verifies inode fencing, and atomically
// renames it onto [FileLock.TargetPath].
func (l *FileLock) Commit(ctx context.Context) error { return l.CommitTo(ctx, l.targetPath) }

// CommitTo syncs the staged lockfile, verifies inode fencing, and atomically
// renames it onto targetPath.
func (l *FileLock) CommitTo(ctx context.Context, targetPath string) error {
	if err := validateHostPath(targetPath); err != nil {
		return err
	}
	if ctx == nil {
		panic("lockfile: nil context.Context in Commit is misuse")
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	if !l.owned || l.committed || l.file == nil {
		return &StorageFailureError{Path: l.lockPath, Op: "commit-lock", Err: os.ErrClosed}
	}
	if err := checkCancel(ctx); err != nil {
		return attachCleanupToCancelOrPrior(err, l.lockPath, "commit-cancel", l.rollbackLocked())
	}
	if err := prepareStagedFile(l.lockPath, l.file, &l.curMode, l.finalMode, l.hasModTime, l.initialModTime, "", l.rollbackLocked); err != nil {
		return err
	}
	if err := checkCancel(ctx); err != nil {
		return attachCleanupToCancelOrPrior(err, l.lockPath, "commit-cancel", l.rollbackLocked())
	}
	if fErr := fsio.VerifyOwnedIdentity(l.lockPath, l.identity); fErr != nil {
		return combineStorageAndCleanup(l.lockPath, "verify-lock-fence", fErr, l.rollbackLocked())
	}
	if compPath, compErr := l.removeCompanionLocked(); compErr != nil {
		return combineStorageAndCleanup(compPath, "cleanup-companion", compErr, l.rollbackLocked())
	}
	f := l.file
	l.file = nil
	if renErr := fsio.RenameReplace(l.lockPath, targetPath); renErr != nil {
		l.owned = false
		return combineOutcomeOrStorage(targetPath, "rename", renErr, cleanupOwnedFile(l.lockPath, f, l.identity))
	}
	_ = f.Close()
	l.committed, l.owned = true, false
	if !l.noSyncDir {
		if syncErr := fsio.SyncDir(filepath.Dir(targetPath)); syncErr != nil {
			return &OutcomeUnknownError{Path: targetPath, RenameCompleted: true, Err: syncErr}
		}
	}
	return nil
}

// Rollback closes and unlinks the owned lockfile if it has not been committed.
func (l *FileLock) Rollback() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.owned || l.committed {
		return nil
	}
	return l.rollbackLocked()
}

// Close rolls back the lockfile if it has not been committed.
func (l *FileLock) Close() error { return l.Rollback() }

func (l *FileLock) removeCompanionLocked() (string, error) {
	if !l.hasCompanion {
		return "", nil
	}
	path, id := l.companionPath, l.companionID
	l.hasCompanion = false
	l.companionPath = ""
	l.companionID = fsio.FileIdentity{}
	if err := fsio.UnlinkOwnedOpenFile(path, nil, id); err != nil {
		return path, err
	}
	return path, nil
}

func (l *FileLock) rollbackLocked() error {
	f := l.file
	l.file, l.owned = nil, false
	compPath, compErr := l.removeCompanionLocked()
	lockErr := cleanupOwnedFile(l.lockPath, f, l.identity)
	if compErr == nil {
		return lockErr
	}
	if lockErr == nil {
		return &StorageFailureError{Path: compPath, Op: "cleanup", CleanupErr: mapFsioErr(compErr)}
	}
	if lsf, ok := lockErr.(*StorageFailureError); ok {
		return &StorageFailureError{
			Path:       lsf.Path,
			Op:         lsf.Op,
			CleanupErr: errors.Join(lsf.CleanupErr, mapFsioErr(compErr)),
		}
	}
	return lockErr
}
