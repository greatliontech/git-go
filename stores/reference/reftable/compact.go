package refreftable

import (
	"bytes"
	"context"
	"errors"
	"os"
	"time"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reftable"
)

type osTableLock struct {
	lock *lockfile.FileLock
}

func (l *osTableLock) Release() error {
	if l == nil || l.lock == nil {
		return nil
	}
	return l.lock.Rollback()
}

// AcquireTableLock implements [reftable.DirectoryStackHost].
func (s *Store) AcquireTableLock(ctx context.Context, tableName string, waitBound time.Duration) (reftable.TableLock, error) {
	if s.shared.tree != nil {
		return s.treeAcquireTableLock(ctx, tableName, waitBound)
	}
	tLockPath := lockfile.LockPath(s.TablePath(tableName))
	tLock, err := lockfile.AcquirePath(ctx, tLockPath, lockfile.AcquireOptions{
		WaitBound:    waitBound,
		Perm:         s.shared.perm,
		BaseMode:     0o600,
		CompanionPID: s.shared.companionPID,
	})
	if err != nil {
		return nil, translateAcquireError(err, tLockPath, reference.Name{})
	}
	return &osTableLock{lock: tLock}, nil
}

type osStagedTable struct {
	stackDir string
	perm     fsio.SharedPerm
	data     []byte
	tmp      *lockfile.TempFile
}

func (st *osStagedTable) Publish(ctx context.Context, minUpdateIndex, maxUpdateIndex uint64) (string, func(), error) {
	var lastErr error
	for attempt := range 16 {
		replName, replPath, err := newRandomTableName(st.stackDir, minUpdateIndex, maxUpdateIndex)
		if err != nil {
			return "", nil, err
		}
		tmp := st.tmp
		st.tmp = nil
		if tmp == nil {
			var cErr error
			tmp, cErr = lockfile.CreateTemp(ctx, st.stackDir, "reftable_compact", lockfile.TempOptions{
				Perm:     st.perm,
				BaseMode: 0o666,
			})
			if cErr != nil {
				return "", nil, mapLockfileError(cErr, st.stackDir, "create-compact-temp", reference.Name{})
			}
			if _, wErr := tmp.Write(st.data); wErr != nil {
				_ = tmp.Cleanup()
				return "", nil, mapLockfileError(wErr, st.stackDir, "write-compact-temp", reference.Name{})
			}
		}
		_, tmpID, _ := fsio.LstatWithIdentity(tmp.Path())
		existed, pubErr := tmp.PublishIfAbsent(ctx, replPath)
		if pubErr != nil {
			if c := lockfile.Classify(pubErr); c.Kind == lockfile.KindOutcomeUnknown {
				if c.RenameCompleted {
					_ = fsio.UnlinkOwnedOpenFile(replPath, nil, tmpID)
				}
				return "", nil, &reference.StorageFailureError{
					Path:       replPath,
					Op:         "sync-compact-table-dir",
					Err:        c.Cause,
					PriorErr:   c.Cause,
					CleanupErr: c.CleanupErr,
				}
			}
			return "", nil, mapLockfileError(pubErr, replPath, "publish-compact-table", reference.Name{})
		}
		if existed {
			lastErr = os.ErrExist
			_ = attempt
			continue
		}
		return replName, func() { _ = fsio.UnlinkOwnedOpenFile(replPath, nil, tmpID) }, nil
	}
	return "", nil, &reference.StorageFailureError{
		Path: st.stackDir,
		Op:   "publish-compact-table",
		Err:  lastErr,
	}
}

func (st *osStagedTable) Cleanup() error {
	if st == nil || st.tmp == nil {
		return nil
	}
	err := st.tmp.Close()
	st.tmp = nil
	return err
}

// StageTable implements [reftable.StackHost].
func (s *Store) StageTable(ctx context.Context, tableBytes []byte) (reftable.StagedTable, error) {
	if s.shared.tree != nil {
		return s.treeStageTable(ctx, tableBytes)
	}
	tmp, err := lockfile.CreateTemp(ctx, s.shared.stackDir, "reftable_compact", lockfile.TempOptions{
		Perm:     s.shared.perm,
		BaseMode: 0o666,
	})
	if err != nil {
		return nil, mapLockfileError(err, s.shared.stackDir, "create-compact-temp", reference.Name{})
	}
	if _, err := tmp.Write(tableBytes); err != nil {
		_ = tmp.Close()
		return nil, mapLockfileError(err, s.shared.stackDir, "write-compact-temp", reference.Name{})
	}
	return &osStagedTable{
		stackDir: s.shared.stackDir,
		perm:     s.shared.perm,
		data:     bytes.Clone(tableBytes),
		tmp:      tmp,
	}, nil
}

// UnlinkTable implements [reftable.StackHost].
func (s *Store) UnlinkTable(name string) (bool, error) {
	if s.shared.tree != nil {
		return s.treeUnlinkTable(name)
	}
	fullPath := s.TablePath(name)
	err := s.shared.unlinkTable(fullPath)
	if err == nil {
		return false, nil
	}
	busy := errors.Is(err, reftable.ErrOpenReaderBusy) || fsio.IsBusy(err)
	return busy, err
}

// SyncStackDir implements [reftable.DirectoryStackHost].
func (s *Store) SyncStackDir() error {
	if s.shared.tree != nil {
		return nil
	}
	return fsio.SyncDir(s.shared.stackDir)
}

// SelectAutoCompaction performs a read-only auto-compaction inquiry using the
// stack's configured [reftable.CompactionPolicy] over one coherent stack
// snapshot without acquiring writer locks, publishing tables, or cleaning
// unlisted files.
func (s *Store) SelectAutoCompaction(ctx context.Context, factor int) (reftable.CompactionSelection, error) {
	return s.stack.SelectAutoCompaction(ctx, factor)
}

// Compact merges a contiguous range of active stack tables while holding per-input
// <basename>.lock files, publishes the replacement table and updated tables.list
// durably, and retires superseded input files afterward.
func (s *Store) Compact(ctx context.Context, opts reftable.CompactOptions) (reftable.CompactResult, error) {
	return s.stack.Compact(ctx, opts)
}

// CleanUnlisted removes unlisted .ref and .log files in the stack directory whose
// header MaxUpdateIndex <= the locked stack's MaxUpdateIndex and that have no
// corresponding .lock file, tolerating open readers and syncing the directory
// after each removal.
func (s *Store) CleanUnlisted(ctx context.Context, opts reftable.CleanupOptions) (reftable.CleanupResult, error) {
	return s.stack.CleanUnlisted(ctx, opts)
}
