package refreftable

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/reference/reftable"
)

func translateAcquireError(err error, lockPath string, name reference.Name) error {
	return mapLockfileError(err, lockPath, "acquire-lock", name)
}

func mapLockfileError(err error, lockPath, op string, name reference.Name) error {
	c := lockfile.Classify(err)
	switch c.Kind {
	case lockfile.KindNone:
		return nil
	case lockfile.KindOutcomeUnknown:
		subj := cmp.Or(c.Path, lockPath)
		return &reference.OutcomeUnknownError{
			Subject:    subj,
			Cause:      c.Cause,
			CleanupErr: c.CleanupErr,
		}
	case lockfile.KindLockHeld:
		p := cmp.Or(c.Path, lockPath)
		return &reference.LockHeldError{
			Resource: p,
			Path:     p,
			Name:     name,
			Cause:    c.Cause,
		}
	case lockfile.KindCanceled:
		return c.Cause
	default:
		p := cmp.Or(c.Path, lockPath)
		o := cmp.Or(c.Op, op)
		return &reference.StorageFailureError{
			Path:       p,
			Op:         o,
			Err:        c.Cause,
			PriorErr:   c.PriorErr,
			CleanupErr: c.CleanupErr,
		}
	}
}

// stackLock holds native reftable/tables.list.lock exclusion for atomic stack
// publication or compaction list replacement, implementing [reftable.StackLock].
type stackLock struct {
	store    *Store
	listLock *lockfile.FileLock
}

var _ reftable.StackLock = (*stackLock)(nil)

// acquireStackLock exclusively acquires reftable/tables.list.lock within
// waitBound, translating lockfile contention and I/O errors into package
// reference sentinels.
func (s *Store) acquireStackLock(ctx context.Context, waitBound time.Duration) (*stackLock, error) {
	listPath := s.TablesListPath()
	lk, err := lockfile.Acquire(ctx, listPath, lockfile.AcquireOptions{
		WaitBound:    waitBound,
		Perm:         s.shared.perm,
		BaseMode:     0o666,
		CompanionPID: s.shared.companionPID,
	})
	if err != nil {
		return nil, translateAcquireError(err, lockfile.LockPath(listPath), reference.Name{})
	}
	return &stackLock{
		store:    s,
		listLock: lk,
	}, nil
}

// AcquireStackLock implements [reftable.StackHost].
func (s *Store) AcquireStackLock(ctx context.Context, waitBound time.Duration) (reftable.StackLock, error) {
	if s.shared.tree != nil {
		return s.treeAcquireStackLock(ctx, waitBound)
	}
	return s.acquireStackLock(ctx, waitBound)
}

// LockPath returns the filesystem path of the held tables.list.lock file.
func (l *stackLock) LockPath() string {
	if l.listLock != nil {
		return l.listLock.Path()
	}
	return l.store.TablesListLockPath()
}

// PublishTable writes tableBytes into a uniquely named immutable .ref file in
// s's stack directory, syncs the file and stack directory so its filename is
// durable before tables.list changes, invokes beforeCommit, writes and syncs
// tables.list.lock, atomically renames it to tables.list, and syncs the stack
// directory.
func (l *stackLock) PublishTable(
	ctx context.Context,
	minIdx, maxIdx uint64,
	curNames []string,
	tableBytes []byte,
	beforeCommit func() error,
) (string, error) {
	s := l.store
	if l.listLock == nil || !l.listLock.Owned() {
		return "", &reference.StorageFailureError{
			Path: s.TablesListPath(),
			Op:   "publish-table",
			Err:  errors.New("tables.list.lock is not held"),
		}
	}

	tableName, tablePath, tableID, err := stageRandomNewTableDurable(ctx, s.shared.stackDir, minIdx, maxIdx, tableBytes, s.shared.perm)
	if err != nil {
		return "", err
	}

	newNames := make([]string, 0, len(curNames)+1)
	newNames = append(newNames, curNames...)
	newNames = append(newNames, tableName)
	listBytes, err := reftable.FormatTablesList(newNames)
	if err != nil {
		_ = fsio.UnlinkOwnedOpenFile(tablePath, nil, tableID)
		return "", err
	}

	if beforeCommit != nil {
		if bErr := beforeCommit(); bErr != nil {
			_ = fsio.UnlinkOwnedOpenFile(tablePath, nil, tableID)
			return "", bErr
		}
	}
	if _, err := l.listLock.Write(listBytes); err != nil {
		_ = fsio.UnlinkOwnedOpenFile(tablePath, nil, tableID)
		return "", mapLockfileError(err, l.LockPath(), "write-tables-list", reference.Name{})
	}
	if err := l.listLock.Commit(ctx); err != nil {
		if lockfile.Classify(err).Kind != lockfile.KindOutcomeUnknown {
			_ = fsio.UnlinkOwnedOpenFile(tablePath, nil, tableID)
		}
		return "", mapLockfileError(err, s.TablesListPath(), "commit-tables-list", reference.Name{})
	}
	return tableName, nil
}

// CommitTablesList writes listBytes to tables.list.lock and commits the
// replacement tables.list, reporting outcomeUnknown when a post-rename
// directory sync fails.
func (l *stackLock) CommitTablesList(ctx context.Context, listBytes []byte) (bool, error) {
	if ctx == nil {
		panic("refreftable: nil context.Context in CommitTablesList is misuse")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	s := l.store
	if l.listLock == nil || !l.listLock.Owned() {
		return false, &reference.StorageFailureError{
			Path: s.TablesListPath(),
			Op:   "commit-tables-list",
			Err:  errors.New("tables.list.lock is not held"),
		}
	}
	if _, err := l.listLock.Write(listBytes); err != nil {
		return false, mapLockfileError(err, l.LockPath(), "write-tables-list", reference.Name{})
	}
	if err := l.listLock.Commit(ctx); err != nil {
		outcomeUnknown := lockfile.Classify(err).Kind == lockfile.KindOutcomeUnknown
		return outcomeUnknown, mapLockfileError(err, s.TablesListPath(), "commit-tables-list", reference.Name{})
	}
	return false, nil
}

// Rollback releases any uncommitted tables.list.lock file.
func (l *stackLock) Rollback() error {
	if l == nil || l.listLock == nil {
		return nil
	}
	return l.listLock.Rollback()
}

func newRandomTableName(stackDir string, minIdx, maxIdx uint64) (string, string, error) {
	name, err := reftable.AllocRandomTableName(stackDir, minIdx, maxIdx, func(cand string) (bool, error) {
		full := filepath.Join(stackDir, cand)
		_, _, stErr := fsio.LstatWithIdentity(full)
		if stErr == nil {
			return true, nil
		}
		if errors.Is(stErr, os.ErrNotExist) {
			return false, nil
		}
		return false, &reference.StorageFailureError{Path: full, Op: "lstat-table-name", Err: stErr}
	})
	if err != nil {
		return "", "", err
	}
	return name, filepath.Join(stackDir, name), nil
}

func stageRandomNewTableDurable(
	ctx context.Context,
	stackDir string,
	minIdx, maxIdx uint64,
	tableBytes []byte,
	perm fsio.SharedPerm,
) (string, string, fsio.FileIdentity, error) {
	var lastErr error
	for range 16 {
		tableName, finalTablePath, err := newRandomTableName(stackDir, minIdx, maxIdx)
		if err != nil {
			return "", "", fsio.FileIdentity{}, err
		}
		tmp, err := lockfile.CreateTemp(ctx, stackDir, "reftable", lockfile.TempOptions{
			Perm:     perm,
			BaseMode: 0o666,
		})
		if err != nil {
			return "", "", fsio.FileIdentity{}, mapLockfileError(err, stackDir, "create-temp-table", reference.Name{})
		}
		if _, err := tmp.Write(tableBytes); err != nil {
			_ = tmp.Cleanup()
			return "", "", fsio.FileIdentity{}, mapLockfileError(err, stackDir, "write-temp-table", reference.Name{})
		}
		_, tmpID, _ := fsio.LstatWithIdentity(tmp.Path())
		existed, pubErr := tmp.PublishIfAbsent(ctx, finalTablePath)
		if pubErr != nil {
			if c := lockfile.Classify(pubErr); c.Kind == lockfile.KindOutcomeUnknown {
				if c.RenameCompleted {
					_ = fsio.UnlinkOwnedOpenFile(finalTablePath, nil, tmpID)
				}
				return "", "", fsio.FileIdentity{}, &reference.StorageFailureError{
					Path:       finalTablePath,
					Op:         "sync-table-dir",
					Err:        c.Cause,
					PriorErr:   c.Cause,
					CleanupErr: c.CleanupErr,
				}
			}
			return "", "", fsio.FileIdentity{}, mapLockfileError(pubErr, finalTablePath, "publish-table", reference.Name{})
		}
		if existed {
			lastErr = os.ErrExist
			continue
		}
		return tableName, finalTablePath, tmpID, nil
	}
	return "", "", fsio.FileIdentity{}, &reference.StorageFailureError{
		Path: stackDir,
		Op:   "publish-table",
		Err:  lastErr,
	}
}

// Update applies batch atomically (or partially when batch.Partial is true) in
// one new reftable file at update index MaxUpdateIndex+1 under tables.list.lock.
func (s *Store) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	return s.stack.Update(ctx, batch)
}

// UpdateWithLog applies a reflog-aware batch in one atomic reftable publication
// writing both reference records and co-committed log records at MaxUpdateIndex+1.
func (s *Store) UpdateWithLog(ctx context.Context, batch reflog.Batch) (reflog.BatchResult, error) {
	return s.stack.UpdateWithLog(ctx, batch)
}
