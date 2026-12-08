package gitdir

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/worktree"
)

var (
	errStateDirClosed    = fmt.Errorf("gitdir state directory is closed: %w", fs.ErrClosed)
	errStateLockReleased = errors.New("gitdir state lock is no longer held")
)

// WritableStateTreeOptions configures [NewWritableStateTree],
// [NewWritableStateSource], and [OpenStateDir].
//
// Zero-value scalar fields carry literal false/0 semantics (process umask,
// existing root required, parent directory fsync enabled, no companion PID
// file). Use [DefaultWritableStateTreeOptions] for standard defaults.
type WritableStateTreeOptions struct {
	Perm         fsio.SharedPerm
	CreateRoot   bool
	NoSyncDir    bool
	CompanionPID int
}

// DefaultWritableStateTreeOptions returns standard [WritableStateTreeOptions].
func DefaultWritableStateTreeOptions() WritableStateTreeOptions {
	return WritableStateTreeOptions{}
}

// NewStateTree adapts a confined [filetree.Reader] rooted at a worktree's
// repository directory to [statefiles.StateTree]. It panics if tree is nil.
func NewStateTree(tree filetree.Reader) statefiles.StateTree {
	if tree == nil {
		panic("gitdir: nil filetree.Reader in NewStateTree is misuse")
	}
	return filetreeStateAdapter{tree: tree}
}

// NewWritableStateTree adapts a confined [filetree.Tree] rooted at a worktree's
// repository directory to [statefiles.WritableStateTree] without taking Close
// ownership of tree. It panics if tree is nil.
func NewWritableStateTree(tree filetree.Tree, opts WritableStateTreeOptions) statefiles.WritableStateTree {
	if tree == nil {
		panic("gitdir: nil filetree.Tree in NewWritableStateTree is misuse")
	}
	return &writableFiletreeStateAdapter{
		filetreeStateAdapter: filetreeStateAdapter{tree: tree},
		wtree:                tree,
		opts:                 opts,
	}
}

// NewWritableStateSource returns a [worktree.StateStore] backed by a confined
// [filetree.Tree] and [reference.Reader] that reads and updates operation state
// without taking Close ownership of tree. It panics if tree is nil.
func NewWritableStateSource(
	tree filetree.Tree,
	refs reference.Reader,
	opts OperationStateOptions,
	writeOpts WritableStateTreeOptions,
) worktree.StateStore {
	if tree == nil {
		panic("gitdir: nil filetree.Tree in NewWritableStateSource is misuse")
	}
	return &writableTreeStateSource{
		tree:      tree,
		refs:      refs,
		opts:      opts,
		writeOpts: writeOpts,
	}
}

type noopCloser struct{}

func (noopCloser) Close() error { return nil }

type writableTreeStateSource struct {
	tree      filetree.Tree
	refs      reference.Reader
	opts      OperationStateOptions
	writeOpts WritableStateTreeOptions
}

var (
	_ worktree.StateStore                = (*writableTreeStateSource)(nil)
	_ statefiles.WritableStateTreeOpener = (*writableTreeStateSource)(nil)
)

func (s *writableTreeStateSource) ReadState(ctx context.Context) (worktree.OperationSummary, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in StateSource.ReadState is misuse")
	}
	if err := ctx.Err(); err != nil {
		return worktree.OperationSummary{}, err
	}
	return ReadOperationState(ctx, s.tree, s.refs, s.opts)
}

func (s *writableTreeStateSource) OpenWritableStateTree(ctx context.Context) (statefiles.WritableStateTree, io.Closer, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in OpenWritableStateTree is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return NewWritableStateTree(s.tree, s.writeOpts), noopCloser{}, nil
}

type worktreeDirStateSource struct {
	wtGitDir  string
	refs      reference.Reader
	opts      OperationStateOptions
	writeOpts WritableStateTreeOptions
}

var (
	_ worktree.StateStore                = (*worktreeDirStateSource)(nil)
	_ statefiles.WritableStateTreeOpener = (*worktreeDirStateSource)(nil)
)

func (s *worktreeDirStateSource) ReadState(ctx context.Context) (worktree.OperationSummary, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in StateSource.ReadState is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return worktree.OperationSummary{}, err
	}
	tree, err := filetree.OpenOS(s.wtGitDir, filetree.OSOptions{})
	if err != nil {
		if fsio.IsMissingOrNotDir(err) {
			return worktree.OperationSummary{}, nil
		}
		return worktree.OperationSummary{}, &StorageFailureError{
			Path:  s.wtGitDir,
			Op:    "open-state-tree",
			Cause: err,
		}
	}
	defer func() { _ = tree.Close() }()
	return ReadOperationState(ctx, tree, s.refs, s.opts)
}

func (s *worktreeDirStateSource) OpenWritableStateTree(ctx context.Context) (statefiles.WritableStateTree, io.Closer, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in OpenWritableStateTree is misuse")
	}
	dir, err := OpenStateDir(ctx, s.wtGitDir, s.writeOpts)
	if err != nil {
		return nil, nil, err
	}
	return dir, dir, nil
}

// StateDir is an OS-backed confined [statefiles.WritableStateTree] rooted at a
// single worktree's repository directory (`<GitDir>`, or
// `<CommonDir>/worktrees/<id>` for linked worktrees).
type StateDir struct {
	osTree  *filetree.OSTree
	adapter *writableFiletreeStateAdapter

	mu     sync.RWMutex
	closed bool
}

var (
	_ statefiles.WritableStateTree = (*StateDir)(nil)
	_ io.Closer                    = (*StateDir)(nil)
)

// OpenStateDir opens an OS-backed [StateDir] confined strictly to
// worktreeGitDir.
func OpenStateDir(ctx context.Context, worktreeGitDir string, opts WritableStateTreeOptions) (*StateDir, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in OpenStateDir is misuse")
	}
	if worktreeGitDir == "" || strings.IndexByte(worktreeGitDir, 0) >= 0 {
		return nil, &statefiles.InvalidOptionsError{
			Field:  "WorktreeGitDir",
			Reason: "WorktreeGitDir must be a non-empty path without NUL bytes",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	osTree, err := filetree.OpenOS(worktreeGitDir, filetree.OSOptions{
		Perm:       opts.Perm,
		CreateRoot: opts.CreateRoot,
	})
	if err != nil {
		if fsio.IsMissingOrNotDir(err) {
			return nil, fmt.Errorf("%w: %w", statefiles.ErrNoEntry, err)
		}
		return nil, &statefiles.StorageFailureError{
			Path:  worktreeGitDir,
			Op:    "open",
			Cause: err,
		}
	}
	return &StateDir{
		osTree: osTree,
		adapter: &writableFiletreeStateAdapter{
			filetreeStateAdapter: filetreeStateAdapter{tree: osTree},
			wtree:                osTree,
			opts:                 opts,
		},
	}, nil
}

// Close releases the underlying confined directory handle held by d.
func (d *StateDir) Close() error {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	d.closed = true
	if d.osTree != nil {
		return d.osTree.Close()
	}
	return nil
}

func (d *StateDir) acquireOpenAdapter(path, op string) (*writableFiletreeStateAdapter, func(), error) {
	if d == nil {
		return nil, nil, &statefiles.StorageFailureError{Path: path, Op: op, Cause: errStateDirClosed}
	}
	d.mu.RLock()
	if d.closed || d.adapter == nil {
		d.mu.RUnlock()
		return nil, nil, &statefiles.StorageFailureError{Path: path, Op: op, Cause: errStateDirClosed}
	}
	return d.adapter, d.mu.RUnlock, nil
}

// Lstat reads confined entry metadata from d without following a terminal symlink.
func (d *StateDir) Lstat(ctx context.Context, path string) (statefiles.EntryInfo, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in StateDir.Lstat is misuse")
	}
	adp, release, err := d.acquireOpenAdapter(path, "lstat")
	if err != nil {
		return statefiles.EntryInfo{}, err
	}
	defer release()
	return adp.Lstat(ctx, path)
}

// ReadFile reads confined regular-file bytes from d.
func (d *StateDir) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in StateDir.ReadFile is misuse")
	}
	adp, release, err := d.acquireOpenAdapter(path, "read")
	if err != nil {
		return nil, err
	}
	defer release()
	return adp.ReadFile(ctx, path)
}

// ReadDir lists confined directory entries inside d.
func (d *StateDir) ReadDir(ctx context.Context, path string) ([]statefiles.EntryInfo, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in StateDir.ReadDir is misuse")
	}
	adp, release, err := d.acquireOpenAdapter(path, "readdir")
	if err != nil {
		return nil, err
	}
	defer release()
	return adp.ReadDir(ctx, path)
}

// WriteFileAtomic stages and atomically publishes data to path inside d.
func (d *StateDir) WriteFileAtomic(ctx context.Context, path string, data []byte) error {
	if ctx == nil {
		panic("gitdir: nil context.Context in StateDir.WriteFileAtomic is misuse")
	}
	adp, release, err := d.acquireOpenAdapter(path, "write")
	if err != nil {
		return err
	}
	defer release()
	return adp.WriteFileAtomic(ctx, path, data)
}

// AcquireLock acquires an exclusive `<targetPath>.lock` staged writer inside d.
func (d *StateDir) AcquireLock(ctx context.Context, targetPath string, waitBound time.Duration) (statefiles.StateLock, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in StateDir.AcquireLock is misuse")
	}
	adp, release, err := d.acquireOpenAdapter(targetPath+".lock", "lock")
	if err != nil {
		return nil, err
	}
	defer release()
	return adp.AcquireLock(ctx, targetPath, waitBound)
}

// MkdirAll ensures confined directory path and its parents exist inside d.
func (d *StateDir) MkdirAll(ctx context.Context, path string) error {
	if ctx == nil {
		panic("gitdir: nil context.Context in StateDir.MkdirAll is misuse")
	}
	adp, release, err := d.acquireOpenAdapter(path, "mkdir")
	if err != nil {
		return err
	}
	defer release()
	return adp.MkdirAll(ctx, path)
}

// RemoveFile unlinks a confined non-directory entry inside d.
func (d *StateDir) RemoveFile(ctx context.Context, path string) error {
	if ctx == nil {
		panic("gitdir: nil context.Context in StateDir.RemoveFile is misuse")
	}
	adp, release, err := d.acquireOpenAdapter(path, "remove")
	if err != nil {
		return err
	}
	defer release()
	return adp.RemoveFile(ctx, path)
}

// RemoveDirAll recursively removes a confined directory subtree inside d.
func (d *StateDir) RemoveDirAll(ctx context.Context, path string) error {
	if ctx == nil {
		panic("gitdir: nil context.Context in StateDir.RemoveDirAll is misuse")
	}
	adp, release, err := d.acquireOpenAdapter(path, "removedir")
	if err != nil {
		return err
	}
	defer release()
	return adp.RemoveDirAll(ctx, path)
}

// SyncDir flushes directory metadata durability for path inside d.
func (d *StateDir) SyncDir(ctx context.Context, path string) error {
	if ctx == nil {
		panic("gitdir: nil context.Context in StateDir.SyncDir is misuse")
	}
	adp, release, err := d.acquireOpenAdapter(path, "syncdir")
	if err != nil {
		return err
	}
	defer release()
	return adp.SyncDir(ctx, path)
}

type writableFiletreeStateAdapter struct {
	filetreeStateAdapter
	wtree filetree.Tree
	opts  WritableStateTreeOptions
}

var _ statefiles.WritableStateTree = (*writableFiletreeStateAdapter)(nil)

func mapFiletreeWriteErr(path, op string, err error) error {
	if err == nil {
		return nil
	}
	if !errors.Is(err, filetree.ErrStorageFailure) &&
		!errors.Is(err, filetree.ErrOutcomeUnknown) &&
		(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return err
	}
	if errors.Is(err, filetree.ErrNoEntry) {
		return fmt.Errorf("%w: %w", statefiles.ErrNoEntry, err)
	}
	if errors.Is(err, filetree.ErrOutsideRoot) {
		return &statefiles.OutsideRootError{
			Path:  path,
			Op:    op,
			Cause: err,
		}
	}
	return &statefiles.StorageFailureError{
		Path:  path,
		Op:    op,
		Cause: err,
	}
}

func mapStateLockfileErr(targetPath, lockPath string, err error) error {
	c := lockfile.Classify(err)
	switch c.Kind {
	case lockfile.KindNone:
		return nil
	case lockfile.KindCanceled:
		return c.Cause
	case lockfile.KindLockHeld:
		return &statefiles.LockHeldError{
			Path:  lockPath,
			Cause: c.Cause,
		}
	default:
		return &statefiles.StorageFailureError{
			Path:  targetPath,
			Op:    cmp.Or(c.Op, "lockfile"),
			Cause: c.CombinedCause(),
		}
	}
}

func verifyNoSymlinkParentsInTree(ctx context.Context, tree filetree.Reader, fullPath string, parts []string, op string) error {
	var prefix string
	for _, seg := range parts {
		if prefix == "" {
			prefix = seg
		} else {
			prefix = prefix + "/" + seg
		}
		fi, err := tree.Lstat(ctx, prefix)
		if err != nil {
			if errors.Is(err, filetree.ErrNoEntry) {
				return nil
			}
			return mapFiletreeWriteErr(fullPath, op, err)
		}
		if fi.Kind == filetree.KindSymlink {
			return &statefiles.OutsideRootError{
				Path: fullPath,
				Op:   op,
				Cause: &filetree.OutsideRootError{
					Path:   prefix,
					Reason: "symbolic link along state directory path",
				},
			}
		}
	}
	return nil
}

func (a *writableFiletreeStateAdapter) WriteFileAtomic(ctx context.Context, path string, data []byte) error {
	if ctx == nil {
		panic("gitdir: nil context.Context in WritableStateTree.WriteFileAtomic is misuse")
	}
	parts, err := filetree.ValidatePath(path, false)
	if err != nil {
		return &statefiles.OutsideRootError{Path: path, Op: "write", Cause: err}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if fi, lErr := a.wtree.Lstat(ctx, path); lErr == nil && fi.Kind == filetree.KindDirectory {
		return &statefiles.StorageFailureError{
			Path:  path,
			Op:    "write",
			Cause: errors.New("destination path is a directory"),
		}
	}
	if ost, ok := a.wtree.(*filetree.OSTree); ok && ost != nil && a.opts.NoSyncDir {
		if err := verifyNoSymlinkParentsInTree(ctx, a.wtree, path, parts[:len(parts)-1], "write"); err != nil {
			return err
		}
		hostTarget := filepath.Join(ost.RootPath(), filepath.FromSlash(path))
		if wErr := lockfile.WriteAtomic(ctx, hostTarget, data, lockfile.TempOptions{
			Perm:          a.opts.Perm,
			BaseMode:      0o666,
			CreateParents: true,
			NoSyncDir:     true,
		}); wErr != nil {
			return mapStateLockfileErr(path, path, wErr)
		}
		return nil
	}
	return mapFiletreeWriteErr(path, "write", a.wtree.PublishFile(ctx, path, data, filetree.WriteOptions{
		CreateParents: true,
	}))
}

func (a *writableFiletreeStateAdapter) AcquireLock(ctx context.Context, targetPath string, waitBound time.Duration) (statefiles.StateLock, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in WritableStateTree.AcquireLock is misuse")
	}
	if waitBound < 0 {
		return nil, &statefiles.InvalidOptionsError{
			Field:  "LockWaitBound",
			Reason: fmt.Sprintf("negative wait bound %v", waitBound),
		}
	}
	parts, err := filetree.ValidatePath(targetPath, false)
	if err != nil {
		return nil, &statefiles.OutsideRootError{Path: targetPath, Op: "lock", Cause: err}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(parts) > 1 {
		if err := verifyNoSymlinkParentsInTree(ctx, a.wtree, targetPath, parts[:len(parts)-1], "lock"); err != nil {
			return nil, err
		}
	}
	lockPath := targetPath + ".lock"
	if fi, lErr := a.wtree.Lstat(ctx, targetPath); lErr == nil && fi.Kind == filetree.KindDirectory {
		return nil, &statefiles.StorageFailureError{
			Path:  targetPath,
			Op:    "lock",
			Cause: errors.New("lock target path is a directory"),
		}
	}

	if ost, ok := a.wtree.(*filetree.OSTree); ok && ost != nil {
		hostTarget := filepath.Join(ost.RootPath(), filepath.FromSlash(targetPath))
		fl, acqErr := lockfile.Acquire(ctx, hostTarget, lockfile.AcquireOptions{
			WaitBound:     waitBound,
			Perm:          a.opts.Perm,
			CreateParents: true,
			NoSyncDir:     a.opts.NoSyncDir,
			CompanionPID:  a.opts.CompanionPID,
		})
		if acqErr != nil {
			return nil, mapStateLockfileErr(targetPath, lockPath, acqErr)
		}
		return &osStateLock{
			fl:         fl,
			targetPath: targetPath,
			lockPath:   lockPath,
		}, nil
	}

	fl, acqErr := a.wtree.LockFile(ctx, targetPath, filetree.LockOptions{
		WriteOptions: filetree.WriteOptions{CreateParents: true},
		WaitBound:    waitBound,
	})
	if acqErr != nil {
		if errors.Is(acqErr, filetree.ErrLockHeld) {
			return nil, &statefiles.LockHeldError{
				Path:  lockPath,
				Cause: acqErr,
			}
		}
		return nil, mapFiletreeWriteErr(lockPath, "lock", acqErr)
	}
	return &treeStateLock{
		fl:         fl,
		targetPath: targetPath,
		lockPath:   lockPath,
	}, nil
}

func (a *writableFiletreeStateAdapter) MkdirAll(ctx context.Context, path string) error {
	if ctx == nil {
		panic("gitdir: nil context.Context in WritableStateTree.MkdirAll is misuse")
	}
	normPath := path
	if normPath == "." {
		normPath = ""
	}
	if _, err := filetree.ValidatePath(normPath, true); err != nil {
		return &statefiles.OutsideRootError{Path: path, Op: "mkdir", Cause: err}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if normPath == "" {
		return nil
	}
	return mapFiletreeWriteErr(path, "mkdir", a.wtree.MkdirAll(ctx, normPath))
}

func (a *writableFiletreeStateAdapter) RemoveFile(ctx context.Context, path string) error {
	if ctx == nil {
		panic("gitdir: nil context.Context in WritableStateTree.RemoveFile is misuse")
	}
	if _, err := filetree.ValidatePath(path, false); err != nil {
		return &statefiles.OutsideRootError{Path: path, Op: "remove", Cause: err}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	fi, lErr := a.wtree.Lstat(ctx, path)
	if lErr != nil {
		return mapFiletreeWriteErr(path, "remove", lErr)
	}
	if fi.Kind == filetree.KindDirectory {
		return &statefiles.StorageFailureError{
			Path:  path,
			Op:    "remove",
			Cause: errors.New("cannot RemoveFile on directory"),
		}
	}
	return mapFiletreeWriteErr(path, "remove", a.wtree.Remove(ctx, path))
}

func (a *writableFiletreeStateAdapter) RemoveDirAll(ctx context.Context, path string) error {
	if ctx == nil {
		panic("gitdir: nil context.Context in WritableStateTree.RemoveDirAll is misuse")
	}
	if _, err := filetree.ValidatePath(path, false); err != nil {
		return &statefiles.OutsideRootError{Path: path, Op: "removedir", Cause: err}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return a.removeConfinedSubtree(ctx, path)
}

func (a *writableFiletreeStateAdapter) removeConfinedSubtree(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	fi, err := a.wtree.Lstat(ctx, path)
	if err != nil {
		return mapFiletreeWriteErr(path, "removedir", err)
	}
	if fi.Kind != filetree.KindDirectory {
		return mapFiletreeWriteErr(path, "removedir", a.wtree.Remove(ctx, path))
	}
	entries, rErr := a.wtree.ReadDir(ctx, path)
	if rErr != nil {
		return mapFiletreeWriteErr(path, "removedir", rErr)
	}
	for _, ent := range entries {
		child := path + "/" + ent.Name
		if ent.Kind == filetree.KindDirectory {
			if cErr := a.removeConfinedSubtree(ctx, child); cErr != nil && !errors.Is(cErr, statefiles.ErrNoEntry) {
				return cErr
			}
			continue
		}
		if rmErr := a.wtree.Remove(ctx, child); rmErr != nil && !errors.Is(rmErr, filetree.ErrNoEntry) {
			return mapFiletreeWriteErr(child, "removedir", rmErr)
		}
	}
	return mapFiletreeWriteErr(path, "removedir", a.wtree.Remove(ctx, path))
}

func (a *writableFiletreeStateAdapter) SyncDir(ctx context.Context, path string) error {
	if ctx == nil {
		panic("gitdir: nil context.Context in WritableStateTree.SyncDir is misuse")
	}
	normPath := path
	if normPath == "." {
		normPath = ""
	}
	parts, err := filetree.ValidatePath(normPath, true)
	if err != nil {
		return &statefiles.OutsideRootError{Path: path, Op: "syncdir", Cause: err}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if normPath != "" {
		if len(parts) > 1 {
			if err := verifyNoSymlinkParentsInTree(ctx, a.wtree, path, parts[:len(parts)-1], "syncdir"); err != nil {
				return err
			}
		}
		fi, lErr := a.wtree.Lstat(ctx, normPath)
		if lErr != nil {
			return mapFiletreeWriteErr(path, "syncdir", lErr)
		}
		if fi.Kind == filetree.KindSymlink {
			return &statefiles.OutsideRootError{
				Path: path,
				Op:   "syncdir",
				Cause: &filetree.OutsideRootError{
					Path:   normPath,
					Reason: "symbolic link directory target",
				},
			}
		}
		if fi.Kind != filetree.KindDirectory {
			return &statefiles.StorageFailureError{
				Path:  path,
				Op:    "syncdir",
				Cause: errors.New("syncdir target is not a directory"),
			}
		}
	}
	if a.opts.NoSyncDir {
		return nil
	}
	if ost, ok := a.wtree.(*filetree.OSTree); ok && ost != nil {
		targetDir := ost.RootPath()
		if normPath != "" {
			targetDir = filepath.Join(targetDir, filepath.FromSlash(normPath))
		}
		if sErr := fsio.SyncDir(targetDir); sErr != nil {
			return &statefiles.StorageFailureError{
				Path:  path,
				Op:    "syncdir",
				Cause: sErr,
			}
		}
	}
	return nil
}

type osStateLock struct {
	fl         *lockfile.FileLock
	targetPath string
	lockPath   string
}

func (l *osStateLock) Write(p []byte) (int, error) {
	if l == nil || l.fl == nil {
		return 0, &statefiles.StorageFailureError{
			Path:  "",
			Op:    "write",
			Cause: errStateLockReleased,
		}
	}
	n, err := l.fl.Write(p)
	if err != nil {
		return n, mapStateLockfileErr(l.targetPath, l.lockPath, err)
	}
	return n, nil
}

func (l *osStateLock) Commit(ctx context.Context) error {
	if ctx == nil {
		panic("gitdir: nil context.Context in StateLock.Commit is misuse")
	}
	if l == nil || l.fl == nil {
		return &statefiles.StorageFailureError{
			Path:  "",
			Op:    "commit",
			Cause: errStateLockReleased,
		}
	}
	if err := l.fl.Commit(ctx); err != nil {
		return mapStateLockfileErr(l.targetPath, l.lockPath, err)
	}
	return nil
}

func (l *osStateLock) Rollback() error {
	if l == nil || l.fl == nil {
		return nil
	}
	if err := l.fl.Rollback(); err != nil {
		return mapStateLockfileErr(l.targetPath, l.lockPath, err)
	}
	return nil
}

type treeStateLock struct {
	fl         filetree.FileLock
	targetPath string
	lockPath   string
}

func (l *treeStateLock) Write(p []byte) (int, error) {
	if l == nil || l.fl == nil {
		return 0, &statefiles.StorageFailureError{
			Op:    "write",
			Cause: errStateLockReleased,
		}
	}
	n, err := l.fl.Write(p)
	if err != nil {
		return n, mapFiletreeWriteErr(l.lockPath, "write", err)
	}
	return n, nil
}

func (l *treeStateLock) Commit(ctx context.Context) error {
	if ctx == nil {
		panic("gitdir: nil context.Context in StateLock.Commit is misuse")
	}
	if l == nil || l.fl == nil {
		return &statefiles.StorageFailureError{
			Op:    "commit",
			Cause: errStateLockReleased,
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := l.fl.Commit(); err != nil {
		return mapFiletreeWriteErr(l.targetPath, "commit", err)
	}
	return nil
}

func (l *treeStateLock) Rollback() error {
	if l == nil || l.fl == nil {
		return nil
	}
	if err := l.fl.Rollback(); err != nil {
		return mapFiletreeWriteErr(l.lockPath, "rollback", err)
	}
	return nil
}
