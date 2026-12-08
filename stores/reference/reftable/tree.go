package refreftable

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reftable"
)

// OpenTree opens a reftable reference store brick over a confined
// [filetree.Tree] without taking Close ownership of tree.
//
// All file, directory, and `.lock` operations execute strictly through tree's
// confined [filetree.Tree] operations, preserving [*filetree.OSTree]
// shared-permission rules, root-descriptor symlink confinement, and
// [filetree.Tree.Close] invalidation while sharing canonical [Store.StoreIdentity]
// and [Store.StackOrderKey] with [Open] when tree exposes a host root.
func OpenTree(ctx context.Context, tree filetree.Tree, format object.Format, opts Options) (*Store, error) {
	if ctx == nil {
		panic("refreftable: nil context.Context in OpenTree is misuse")
	}
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	if err := ValidateOptions(opts); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if tree == nil {
		return nil, &reference.StorageFailureError{Path: "<tree>", Op: "open", Err: os.ErrInvalid}
	}
	if _, err := tree.ReadDir(ctx, ""); err != nil {
		return nil, mapTreePreCommitError(err, "<tree>", "readdir-stack-dir")
	}

	hostRoot, hasHostRoot, err := filetree.ResolveHostRoot(ctx, tree)
	if err != nil {
		return nil, mapTreePreCommitError(err, "<tree>", "resolve-host-root")
	}

	var cleanDir, canonicalStack string
	if hasHostRoot && hostRoot != "" {
		cleanDir = filepath.Clean(hostRoot)
		canonicalStack = cleanDir
		if abs, absErr := filepath.Abs(cleanDir); absErr == nil {
			canonicalStack = abs
			if eval, evalErr := filepath.EvalSymlinks(abs); evalErr == nil {
				canonicalStack = eval
			}
		}
	}

	opts.Validator = reference.NormalizeValidator(opts.Validator)
	savedOpts := opts

	sh := &sharedState{
		tree:         tree,
		stackDir:     cleanDir,
		perm:         opts.Perm,
		companionPID: opts.CompanionPID,
		openOpts:     savedOpts,
	}
	if canonicalStack != "" {
		sh.canonicalStack = canonicalStack
	} else {
		sh.canonicalStack = filetree.CanonicalOrderKey(tree, sh)
	}
	s := &Store{
		shared:       sh,
		excludeNames: opts.ExcludeNames,
	}
	stackStore, err := reftable.OpenStackStore(ctx, s, format, toStackOptions(opts))
	if err != nil {
		return nil, err
	}
	s.stack = stackStore
	return s, nil
}

type treeIdentityKey struct {
	tree filetree.Tree
}

func (s *Store) treeStoreIdentity() reference.StoreID {
	if s.shared.openOpts.CoordinationOwner.IsSet() {
		return s.shared.openOpts.CoordinationOwner
	}
	if s.shared.stackDir != "" && s.shared.canonicalStack != "" {
		return reference.StoreIDFrom(storeIdentityKey{stack: s.shared.canonicalStack})
	}
	if s.shared.tree != nil && reflect.ValueOf(s.shared.tree).Comparable() {
		return reference.StoreIDFrom(treeIdentityKey{tree: s.shared.tree})
	}
	return reference.StoreIDFrom(s.shared)
}

func (s *Store) treeWriteOpts() filetree.WriteOptions {
	ownerOnly := s.shared.perm.Kind == fsio.SharedPermExact && s.shared.perm.Mode&0o077 == 0
	return filetree.WriteOptions{OwnerOnly: ownerOnly}
}

func mapTreePreCommitError(err error, path, op string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, reference.ErrStorageFailure) || errors.Is(err, reference.ErrOutcomeUnknown) || errors.Is(err, reference.ErrLockHeld) {
		return err
	}
	c := filetree.Classify(err)
	switch c.Kind {
	case filetree.KindNone:
		return nil
	case filetree.KindCanceled:
		return c.Cause
	case filetree.KindOutcomeUnknown:
		return &reference.StorageFailureError{
			Path:       path,
			Op:         op,
			Err:        cmp.Or[error](c.Cause, os.ErrInvalid),
			PriorErr:   c.Cause,
			CleanupErr: c.CleanupErr,
		}
	case filetree.KindOutsideRoot:
		return &reference.StorageFailureError{Path: path, Op: "access-boundary", Err: os.ErrPermission}
	case filetree.KindEntryExists:
		return &reference.StorageFailureError{Path: path, Op: op, Err: os.ErrExist}
	case filetree.KindNoEntry:
		return &reference.StorageFailureError{Path: path, Op: op, Err: os.ErrNotExist}
	default:
		return &reference.StorageFailureError{
			Path:       path,
			Op:         cmp.Or(c.Op, op),
			Err:        c.Cause,
			PriorErr:   c.PriorErr,
			CleanupErr: c.CleanupErr,
		}
	}
}

func mapTreeLockError(err error, path, op string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, reference.ErrStorageFailure) || errors.Is(err, reference.ErrOutcomeUnknown) || errors.Is(err, reference.ErrLockHeld) {
		return err
	}
	c := filetree.Classify(err)
	switch c.Kind {
	case filetree.KindNone:
		return nil
	case filetree.KindCanceled:
		return c.Cause
	case filetree.KindOutcomeUnknown:
		return &reference.OutcomeUnknownError{
			Subject:    path,
			Cause:      c.Cause,
			CleanupErr: c.CleanupErr,
		}
	case filetree.KindLockHeld:
		return &reference.LockHeldError{
			Resource: path,
			Path:     path,
			Cause:    c.Cause,
		}
	case filetree.KindOutsideRoot:
		return &reference.StorageFailureError{Path: path, Op: "access-boundary", Err: os.ErrPermission}
	case filetree.KindEntryExists:
		return &reference.StorageFailureError{Path: path, Op: op, Err: os.ErrExist}
	case filetree.KindNoEntry:
		return &reference.StorageFailureError{Path: path, Op: op, Err: os.ErrNotExist}
	default:
		return &reference.StorageFailureError{
			Path:       path,
			Op:         cmp.Or(c.Op, op),
			Err:        c.Cause,
			PriorErr:   c.PriorErr,
			CleanupErr: c.CleanupErr,
		}
	}
}

func classifyTreeEntryKind(k filetree.EntryKind) reftable.HostEntryKind {
	switch k {
	case filetree.KindRegular:
		return reftable.HostEntryRegular
	case filetree.KindDirectory:
		return reftable.HostEntryDir
	case filetree.KindSymlink:
		return reftable.HostEntrySymlink
	default:
		return reftable.HostEntryOther
	}
}

type memHostTable struct {
	r    *bytes.Reader
	size int64
}

func (t *memHostTable) ReadAt(p []byte, off int64) (int, error) { return t.r.ReadAt(p, off) }
func (t *memHostTable) Close() error                            { return nil }
func (t *memHostTable) Size() int64                             { return t.size }

func stampFromEntryInfo(info filetree.EntryInfo) reftable.TablesListStamp {
	if !info.HasIdentity || info.Kind != filetree.KindRegular || info.Size > math.MaxInt64 {
		return reftable.TablesListStamp{}
	}
	var modSec int64
	var modNsec int32
	if info.HasModTime {
		modSec = info.ModTime.Unix()
		modNsec = int32(info.ModTime.Nanosecond())
	}
	return reftable.TablesListStamp{
		Valid:    true,
		DeviceID: info.DeviceID,
		Inode:    info.Inode,
		Size:     int64(info.Size),
		ModSec:   modSec,
		ModNsec:  modNsec,
	}
}

func (s *Store) treeStatTablesList(ctx context.Context) (reftable.TablesListStamp, bool, error) {
	info, err := s.shared.tree.Lstat(ctx, "tables.list")
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return reftable.TablesListStamp{}, false, nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return reftable.TablesListStamp{}, false, err
		}
		return reftable.TablesListStamp{}, false, mapTreePreCommitError(err, s.TablesListPath(), "read-tables-list")
	}
	return stampFromEntryInfo(info), true, nil
}

func (s *Store) treeReadTablesListStamped(ctx context.Context) ([]byte, reftable.TablesListStamp, bool, error) {
	preInfo, preErr := s.shared.tree.Lstat(ctx, "tables.list")
	if preErr != nil {
		if errors.Is(preErr, filetree.ErrNoEntry) || errors.Is(preErr, os.ErrNotExist) {
			return nil, reftable.TablesListStamp{}, false, nil
		}
		if errors.Is(preErr, context.Canceled) || errors.Is(preErr, context.DeadlineExceeded) {
			return nil, reftable.TablesListStamp{}, false, preErr
		}
	}
	data, exists, err := s.treeReadTablesList(ctx)
	if err != nil || !exists {
		return data, reftable.TablesListStamp{}, exists, err
	}
	if preErr != nil {
		return data, reftable.TablesListStamp{}, true, nil
	}
	preStamp := stampFromEntryInfo(preInfo)
	if !preStamp.Valid || int64(len(data)) != preStamp.Size {
		return data, reftable.TablesListStamp{}, true, nil
	}
	postInfo, postErr := s.shared.tree.Lstat(ctx, "tables.list")
	if postErr != nil {
		if errors.Is(postErr, context.Canceled) || errors.Is(postErr, context.DeadlineExceeded) {
			return nil, reftable.TablesListStamp{}, false, postErr
		}
		return data, reftable.TablesListStamp{}, true, nil
	}
	postStamp := stampFromEntryInfo(postInfo)
	if !postStamp.Valid || postStamp != preStamp {
		return data, reftable.TablesListStamp{}, true, nil
	}
	return data, preStamp, true, nil
}

func (s *Store) treeReadTablesList(ctx context.Context) ([]byte, bool, error) {
	data, err := s.shared.tree.ReadFile(ctx, "tables.list")
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, false, err
		}
		return nil, false, mapTreePreCommitError(err, s.TablesListPath(), "read-tables-list")
	}
	return data, true, nil
}

type readerAtHostTable struct {
	ra   io.ReaderAt
	c    io.Closer
	size int64
}

func (t *readerAtHostTable) ReadAt(p []byte, off int64) (int, error) { return t.ra.ReadAt(p, off) }
func (t *readerAtHostTable) Close() error                            { return t.c.Close() }
func (t *readerAtHostTable) Size() int64                             { return t.size }

func (s *Store) treeOpenTableFile(ctx context.Context, name string) (reftable.HostTable, error) {
	disp := s.TablePath(name)
	info, err := s.shared.tree.Lstat(ctx, name)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return nil, &reference.StorageFailureError{Path: disp, Op: "open-table", Err: errors.Join(err, fs.ErrNotExist)}
		}
		return nil, mapTreePreCommitError(err, disp, "stat-table")
	}
	if info.Kind != filetree.KindRegular || info.Size > math.MaxInt64 {
		return nil, &reference.StorageFailureError{Path: disp, Op: "stat-table", Err: errors.New("listed table is not a regular file")}
	}
	rc, err := s.shared.tree.Open(ctx, name)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return nil, &reference.StorageFailureError{Path: disp, Op: "open-table", Err: errors.Join(err, fs.ErrNotExist)}
		}
		return nil, mapTreePreCommitError(err, disp, "open-table")
	}
	if ra, ok := rc.(io.ReaderAt); ok {
		return &readerAtHostTable{ra: ra, c: rc, size: int64(info.Size)}, nil
	}
	data, rErr := io.ReadAll(rc)
	_ = rc.Close()
	if rErr != nil {
		return nil, mapTreePreCommitError(rErr, disp, "open-table")
	}
	return &memHostTable{r: bytes.NewReader(data), size: int64(len(data))}, nil
}

func (s *Store) treeListEntries(ctx context.Context) ([]reftable.HostDirEntry, error) {
	entries, err := s.shared.tree.ReadDir(ctx, "")
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, mapTreePreCommitError(err, s.StackPath(), "readdir-stack-dir")
	}
	out := make([]reftable.HostDirEntry, 0, len(entries))
	for _, de := range entries {
		out = append(out, reftable.HostDirEntry{
			Name: de.Name,
			Kind: classifyTreeEntryKind(de.Kind),
			Size: int64(de.Size),
		})
	}
	return out, nil
}

func (s *Store) treeStatEntry(ctx context.Context, name string) (reftable.HostDirEntry, bool, error) {
	info, err := s.shared.tree.Lstat(ctx, name)
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return reftable.HostDirEntry{}, false, nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return reftable.HostDirEntry{}, false, err
		}
		return reftable.HostDirEntry{}, false, mapTreePreCommitError(err, s.TablePath(name), "lstat-entry")
	}
	return reftable.HostDirEntry{
		Name: name,
		Kind: classifyTreeEntryKind(info.Kind),
		Size: int64(info.Size),
	}, true, nil
}

func (s *Store) treeHasTableLock(ctx context.Context, tableName string) (bool, error) {
	lockName := tableName + ".lock"
	_, err := s.shared.tree.Lstat(ctx, lockName)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false, err
	}
	return false, mapTreePreCommitError(err, lockfile.LockPath(s.TablePath(tableName)), "lstat-table-lock")
}

func (s *Store) allocTreeTableName(ctx context.Context, minIdx, maxIdx uint64) (string, error) {
	return reftable.AllocRandomTableName(s.StackPath(), minIdx, maxIdx, func(cand string) (bool, error) {
		_, err := s.shared.tree.Lstat(ctx, cand)
		if err == nil {
			return true, nil
		}
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return false, err
		}
		return false, mapTreePreCommitError(err, s.TablePath(cand), "lstat-table-name")
	})
}

type treeStackLock struct {
	store     *Store
	lock      filetree.FileLock
	committed bool
	released  bool
}

var _ reftable.StackLock = (*treeStackLock)(nil)

func (s *Store) treeAcquireStackLock(ctx context.Context, waitBound time.Duration) (reftable.StackLock, error) {
	lk, err := s.shared.tree.LockFile(ctx, "tables.list", filetree.LockOptions{
		WriteOptions: s.treeWriteOpts(),
		WaitBound:    waitBound,
		CompanionPID: s.shared.companionPID,
	})
	if err != nil {
		return nil, mapTreeLockError(err, s.TablesListLockPath(), "acquire-lock")
	}
	return &treeStackLock{store: s, lock: lk}, nil
}

func (l *treeStackLock) LockPath() string {
	if l.store != nil && l.store.shared.stackDir != "" {
		return lockfile.LockPath(filepath.Join(l.store.shared.stackDir, "tables.list"))
	}
	if l.lock != nil {
		return l.lock.LockPath()
	}
	return "tables.list.lock"
}

func (s *Store) addUniqueTreeTableFile(ctx context.Context, minIdx, maxIdx uint64, data []byte, op string) (string, error) {
	var lastErr error
	for range 16 {
		tableName, err := s.allocTreeTableName(ctx, minIdx, maxIdx)
		if err != nil {
			return "", err
		}
		aErr := s.shared.tree.AddFile(ctx, tableName, data, s.treeWriteOpts())
		if aErr == nil {
			return tableName, nil
		}
		if errors.Is(aErr, filetree.ErrEntryExists) || errors.Is(aErr, fs.ErrExist) {
			// Never unlink tableName when AddFile reports an already-existing entry;
			// retry with a fresh random suffix so concurrent/existing tables stay intact.
			lastErr = aErr
			continue
		}
		var oue *filetree.OutcomeUnknownError
		var sfe *filetree.StorageFailureError
		if (errors.As(aErr, &oue) && oue != nil && oue.RenameCompleted) ||
			(errors.As(aErr, &sfe) && sfe != nil && sfe.Err == nil && sfe.CleanupErr != nil) {
			_ = s.shared.tree.Remove(context.WithoutCancel(ctx), tableName)
		}
		return "", mapTreePreCommitError(aErr, s.TablePath(tableName), op)
	}
	return "", mapTreePreCommitError(lastErr, s.StackPath(), op)
}

func (l *treeStackLock) PublishTable(
	ctx context.Context,
	minIdx, maxIdx uint64,
	curNames []string,
	tableBytes []byte,
	beforeCommit func() error,
) (string, error) {
	s := l.store
	if l.lock == nil || l.committed || l.released {
		return "", &reference.StorageFailureError{
			Path: s.TablesListPath(),
			Op:   "publish-table",
			Err:  errors.New("tables.list.lock is not held"),
		}
	}
	tableName, err := s.addUniqueTreeTableFile(ctx, minIdx, maxIdx, tableBytes, "publish-table")
	if err != nil {
		return "", err
	}

	newNames := make([]string, 0, len(curNames)+1)
	newNames = append(newNames, curNames...)
	newNames = append(newNames, tableName)
	listBytes, err := reftable.FormatTablesList(newNames)
	if err != nil {
		_ = s.shared.tree.Remove(context.Background(), tableName)
		return "", err
	}
	if beforeCommit != nil {
		if bErr := beforeCommit(); bErr != nil {
			_ = s.shared.tree.Remove(context.Background(), tableName)
			return "", bErr
		}
	}
	if _, err := l.lock.Write(listBytes); err != nil {
		_ = s.shared.tree.Remove(context.Background(), tableName)
		return "", mapTreePreCommitError(err, l.LockPath(), "write-tables-list")
	}
	if err := ctx.Err(); err != nil {
		_ = s.shared.tree.Remove(context.Background(), tableName)
		return "", err
	}
	if err := l.lock.Commit(); err != nil {
		if filetree.Classify(err).Kind != filetree.KindOutcomeUnknown {
			_ = s.shared.tree.Remove(context.Background(), tableName)
		}
		return "", mapTreeLockError(err, s.TablesListPath(), "commit-tables-list")
	}
	l.committed = true
	return tableName, nil
}

func (l *treeStackLock) CommitTablesList(ctx context.Context, listBytes []byte) (bool, error) {
	if ctx == nil {
		panic("refreftable: nil context.Context in CommitTablesList is misuse")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	tablesListPath := "tables.list"
	if l.store != nil {
		tablesListPath = l.store.TablesListPath()
	}
	if l.lock == nil || l.committed || l.released {
		return false, &reference.StorageFailureError{
			Path: tablesListPath,
			Op:   "commit-tables-list",
			Err:  errors.New("tables.list.lock is not held"),
		}
	}
	if _, err := l.lock.Write(listBytes); err != nil {
		return false, mapTreePreCommitError(err, l.LockPath(), "write-tables-list")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := l.lock.Commit(); err != nil {
		outcomeUnknown := filetree.Classify(err).Kind == filetree.KindOutcomeUnknown
		return outcomeUnknown, mapTreeLockError(err, tablesListPath, "commit-tables-list")
	}
	l.committed = true
	return false, nil
}

func (l *treeStackLock) Rollback() error {
	if l == nil || l.lock == nil || l.released {
		return nil
	}
	l.released = true
	return l.lock.Rollback()
}

type treeTableLock struct {
	lock filetree.FileLock
}

func (l *treeTableLock) Release() error {
	if l == nil || l.lock == nil {
		return nil
	}
	return l.lock.Rollback()
}

func (s *Store) treeAcquireTableLock(ctx context.Context, tableName string, waitBound time.Duration) (reftable.TableLock, error) {
	lk, err := s.shared.tree.LockFile(ctx, tableName, filetree.LockOptions{
		WriteOptions: filetree.WriteOptions{OwnerOnly: true},
		WaitBound:    waitBound,
		CompanionPID: s.shared.companionPID,
	})
	if err != nil {
		return nil, mapTreeLockError(err, lockfile.LockPath(s.TablePath(tableName)), "acquire-lock")
	}
	return &treeTableLock{lock: lk}, nil
}

type treeStagedTable struct {
	store *Store
	data  []byte
}

func (st *treeStagedTable) Publish(ctx context.Context, minUpdateIndex, maxUpdateIndex uint64) (string, func(), error) {
	replName, err := st.store.addUniqueTreeTableFile(ctx, minUpdateIndex, maxUpdateIndex, st.data, "publish-compact-table")
	if err != nil {
		return "", nil, err
	}
	st.data = nil
	return replName, func() { _ = st.store.shared.tree.Remove(context.Background(), replName) }, nil
}

func (st *treeStagedTable) Cleanup() error {
	if st != nil {
		st.data = nil
	}
	return nil
}

func (s *Store) treeStageTable(ctx context.Context, tableBytes []byte) (reftable.StagedTable, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &treeStagedTable{
		store: s,
		data:  slices.Clone(tableBytes),
	}, nil
}

func (s *Store) treeUnlinkTable(name string) (bool, error) {
	err := s.shared.tree.Remove(context.Background(), name)
	if err == nil {
		return false, nil
	}
	if errors.Is(err, filetree.ErrNoEntry) {
		err = errors.Join(err, os.ErrNotExist)
	}
	busy := errors.Is(err, reftable.ErrOpenReaderBusy) || fsio.IsBusy(err)
	return busy, err
}
