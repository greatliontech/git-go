// Package objlooseidx implements a standalone file-backed object ID mapping
// table brick (.git/objects/loose-object-idx).
//
// Text framing for "# loose-object-idx" lives in object/translate, while this
// package layers .lock-fenced atomic disk persistence (loose-object-idx.lock)
// and shared-repository permissions over [translate.MemoryTable] so in-memory
// and custom-storage callers can parse or format mapping files without
// filesystem coupling.
package objlooseidx

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/translate"
)

const (
	looseObjectIdxFilename     = "loose-object-idx"
	looseObjectIdxLockFilename = "loose-object-idx.lock"
	defaultTableLockWait       = 10 * time.Second
)

func checkContext(ctx context.Context) error {
	if ctx == nil {
		panic("objlooseidx: nil context.Context is misuse")
	}
	return ctx.Err()
}

// Path returns the path to the loose-object-idx file in objectsDir.
func Path(objectsDir string) string {
	return filepath.Join(objectsDir, looseObjectIdxFilename)
}

// LockPath returns the path to the loose-object-idx.lock file in objectsDir.
func LockPath(objectsDir string) string {
	return filepath.Join(objectsDir, looseObjectIdxLockFilename)
}

// ReadFile reads and parses the loose-object-idx mapping file at idxPath.
// An absent file returns (nil, nil).
func ReadFile(idxPath string, storageFormat, compatFormat object.Format) ([]translate.Pair, error) {
	if idxPath == "" {
		return nil, &object.StorageFailureError{Cause: errors.New("empty idxPath in ReadFile")}
	}
	_, data, err := fsio.ReadNonDir(idxPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, &object.StorageFailureError{Location: idxPath, Cause: err}
	}
	return translate.ParseLooseObjectIdx(data, storageFormat, compatFormat, idxPath)
}

// Read reads and parses the loose-object-idx file in objectsDir.
// An absent file returns (nil, nil).
func Read(objectsDir string, storageFormat, compatFormat object.Format) ([]translate.Pair, error) {
	return ReadFile(Path(objectsDir), storageFormat, compatFormat)
}

// ReadTreeFile reads and parses the loose-object-idx mapping file at relPath
// inside tree. An absent file returns (nil, nil).
func ReadTreeFile(ctx context.Context, tree filetree.Reader, relPath string, storageFormat, compatFormat object.Format) ([]translate.Pair, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if tree == nil {
		return nil, &object.StorageFailureError{Location: relPath, Cause: errors.New("empty filetree.Reader in ReadTreeFile")}
	}
	data, err := tree.ReadFile(ctx, relPath)
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, mapLooseIdxTreeErr(relPath, relPath, err)
	}
	return translate.ParseLooseObjectIdx(data, storageFormat, compatFormat, relPath)
}

// Options configures a file-backed loose-object-idx [Table].
//
// Zero-value scalar fields carry literal semantics (`LockTimeout: 0` performs
// a single non-waiting lock acquisition attempt; `SkipInitialLoad: false` loads
// existing persisted pairs from disk when `verifiedInitialPairs` is empty);
// pass [DefaultOptions] for standard 10s lock waiting.
type Options struct {
	SharedPerm      fsio.SharedPerm
	CompanionPID    int
	LockTimeout     time.Duration
	SkipInitialLoad bool
}

// DefaultOptions returns standard [Options] with a 10s lock wait bound.
func DefaultOptions() Options {
	return Options{
		LockTimeout: defaultTableLockWait,
	}
}

// Table is a file-backed translate.MappingTable persisted at
// <objectsDir>/loose-object-idx (or inside a confined [filetree.Tree]) and
// coordinated via loose-object-idx.lock.
type Table struct {
	*translate.MemoryTable
	mu                            sync.Mutex
	tree                          filetree.Tree
	objectsDir, idxPath, lockPath string
	sharedPerm                    fsio.SharedPerm
	companionPID                  int
	lockTimeout                   time.Duration
	syncDirFn                     func(string) error
}

var (
	_ translate.MappingTable  = (*Table)(nil)
	_ translate.PairScanner   = (*Table)(nil)
	_ translate.TableReplacer = (*Table)(nil)
)

// Open opens or initializes `<objectsDir>/loose-object-idx` (fenced by
// `<objectsDir>/loose-object-idx.lock`). Unless `opts.SkipInitialLoad` is true,
// when `verifiedInitialPairs` is empty and `<objectsDir>/loose-object-idx`
// already exists on disk, existing pairs are parsed and loaded into the table.
func Open(ctx context.Context, objectsDir string, storageFormat, compatFormat object.Format, opts Options, verifiedInitialPairs ...translate.Pair) (*Table, error) {
	if ctx == nil {
		panic("objlooseidx: nil context.Context in Open is misuse")
	}
	if objectsDir == "" {
		return nil, &object.StorageFailureError{Cause: errors.New("empty objectsDir in Open")}
	}
	return OpenFile(ctx, Path(objectsDir), storageFormat, compatFormat, opts, verifiedInitialPairs...)
}

// OpenFile opens or initializes a file-backed mapping table at idxPath
// (fenced by idxPath+".lock") without assuming its filename is "loose-object-idx".
// Unless `opts.SkipInitialLoad` is true, when `verifiedInitialPairs` is empty
// and idxPath exists on disk, existing pairs are parsed and loaded from idxPath.
func OpenFile(ctx context.Context, idxPath string, storageFormat, compatFormat object.Format, opts Options, verifiedInitialPairs ...translate.Pair) (*Table, error) {
	if ctx == nil {
		panic("objlooseidx: nil context.Context in OpenFile is misuse")
	}
	if idxPath == "" {
		return nil, &object.StorageFailureError{Cause: errors.New("empty idxPath in OpenFile")}
	}
	if !storageFormat.Valid() {
		return nil, &object.InvalidIDError{Format: storageFormat}
	}
	if !compatFormat.Valid() {
		return nil, &object.InvalidIDError{Format: compatFormat}
	}
	if storageFormat == compatFormat {
		return nil, &object.FormatMismatchError{Expected: storageFormat, Actual: compatFormat}
	}
	if opts.LockTimeout < 0 {
		return nil, &object.StorageFailureError{Location: idxPath, Cause: fmt.Errorf("negative LockTimeout %s", opts.LockTimeout)}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	initial := verifiedInitialPairs
	if !opts.SkipInitialLoad && len(initial) == 0 {
		var err error
		initial, err = ReadFile(idxPath, storageFormat, compatFormat)
		if err != nil {
			return nil, err
		}
	}
	mem, err := translate.NewMemoryTable(storageFormat, idxPath, initial...)
	if err != nil {
		return nil, err
	}
	return &Table{
		MemoryTable:  mem,
		objectsDir:   filepath.Dir(idxPath),
		idxPath:      idxPath,
		lockPath:     idxPath + ".lock",
		sharedPerm:   opts.SharedPerm,
		companionPID: opts.CompanionPID,
		lockTimeout:  opts.LockTimeout,
		syncDirFn:    fsio.SyncDir,
	}, nil
}

// OpenTreeFile opens or initializes a mapping table at relPath inside a
// confined [filetree.Tree] without taking Close ownership of tree. Unless
// `opts.SkipInitialLoad` is true, when `verifiedInitialPairs` is empty and
// relPath exists in tree, existing pairs are parsed and loaded from relPath.
func OpenTreeFile(ctx context.Context, tree filetree.Tree, relPath string, storageFormat, compatFormat object.Format, opts Options, verifiedInitialPairs ...translate.Pair) (*Table, error) {
	if ctx == nil {
		panic("objlooseidx: nil context.Context in OpenTreeFile is misuse")
	}
	if tree == nil {
		return nil, &object.StorageFailureError{Cause: errors.New("nil filetree.Tree in OpenTreeFile")}
	}
	if _, err := filetree.ValidatePath(relPath, false); err != nil {
		return nil, &object.StorageFailureError{Location: relPath, Cause: err}
	}
	if _, err := filetree.ValidatePath(relPath+".lock", false); err != nil {
		return nil, &object.StorageFailureError{Location: relPath + ".lock", Cause: err}
	}
	if !storageFormat.Valid() {
		return nil, &object.InvalidIDError{Format: storageFormat}
	}
	if !compatFormat.Valid() {
		return nil, &object.InvalidIDError{Format: compatFormat}
	}
	if storageFormat == compatFormat {
		return nil, &object.FormatMismatchError{Expected: storageFormat, Actual: compatFormat}
	}
	if opts.LockTimeout < 0 {
		return nil, &object.StorageFailureError{Location: relPath, Cause: fmt.Errorf("negative LockTimeout %s", opts.LockTimeout)}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	initial := verifiedInitialPairs
	if !opts.SkipInitialLoad && len(initial) == 0 {
		var err error
		initial, err = ReadTreeFile(ctx, tree, relPath, storageFormat, compatFormat)
		if err != nil {
			return nil, err
		}
	}
	mem, err := translate.NewMemoryTable(storageFormat, relPath, initial...)
	if err != nil {
		return nil, err
	}
	return &Table{
		MemoryTable:  mem,
		tree:         tree,
		idxPath:      relPath,
		lockPath:     relPath + ".lock",
		sharedPerm:   opts.SharedPerm,
		companionPID: opts.CompanionPID,
		lockTimeout:  opts.LockTimeout,
	}, nil
}

// OpenTree opens or initializes `<tree>/loose-object-idx` inside a confined
// [filetree.Tree] without taking Close ownership of tree.
func OpenTree(ctx context.Context, tree filetree.Tree, storageFormat, compatFormat object.Format, opts Options, verifiedInitialPairs ...translate.Pair) (*Table, error) {
	return OpenTreeFile(ctx, tree, looseObjectIdxFilename, storageFormat, compatFormat, opts, verifiedInitialPairs...)
}

func mapLooseIdxTreeErr(lockPath, targetPath string, err error) error {
	c := filetree.Classify(err)
	switch c.Kind {
	case filetree.KindNone:
		return nil
	case filetree.KindCanceled:
		return c.Cause
	case filetree.KindLockHeld:
		return &object.LockHeldError{Lock: cmp.Or(c.Path, lockPath)}
	case filetree.KindOutcomeUnknown:
		return &object.OutcomeUnknownError{
			Subject:         cmp.Or(c.Path, targetPath),
			RenameCompleted: c.RenameCompleted,
			Cause:           cmp.Or(c.CombinedCause(), errors.New(err.Error())),
		}
	case filetree.KindOutsideRoot:
		return &object.StorageFailureError{Location: cmp.Or(c.Path, targetPath), Cause: err}
	default:
		loc := cmp.Or(c.Path, targetPath)
		if c.CleanupErr != nil && c.PriorErr != nil {
			return &object.StorageFailureError{Location: loc, Cause: c.CleanupErr, PriorCause: c.PriorErr}
		}
		return &object.StorageFailureError{Location: loc, Cause: cmp.Or(c.CombinedCause(), errors.New(err.Error()))}
	}
}

func mapLooseIdxLockErr(lockPath, targetPath string, err error) error {
	c := lockfile.Classify(err)
	switch c.Kind {
	case lockfile.KindNone:
		return nil
	case lockfile.KindCanceled:
		return c.Cause
	case lockfile.KindLockHeld:
		return &object.LockHeldError{Lock: cmp.Or(c.Path, lockPath)}
	case lockfile.KindOutcomeUnknown:
		return &object.OutcomeUnknownError{Subject: cmp.Or(c.Path, targetPath), RenameCompleted: c.RenameCompleted, Cause: c.CombinedCause()}
	default:
		loc := cmp.Or(c.Path, targetPath)
		if c.CleanupErr != nil && c.PriorErr != nil {
			return &object.StorageFailureError{Location: loc, Cause: c.CleanupErr, PriorCause: c.PriorErr}
		}
		return &object.StorageFailureError{Location: loc, Cause: c.CombinedCause()}
	}
}

type looseIdxRollbackLock interface {
	Rollback() error
}

func (t *Table) rollbackWithPrior(lockFile looseIdxRollbackLock, priorErr error) error {
	if lockFile == nil {
		return priorErr
	}
	rbErr := lockFile.Rollback()
	if rbErr == nil {
		return priorErr
	}
	if t.tree != nil {
		c := filetree.Classify(rbErr)
		return &object.StorageFailureError{
			Location:   cmp.Or(c.Path, t.lockPath),
			Cause:      c.CombinedCause(),
			PriorCause: priorErr,
		}
	}
	c := lockfile.Classify(rbErr)
	return &object.StorageFailureError{
		Location:   cmp.Or(c.Path, t.lockPath),
		Cause:      c.CombinedCause(),
		PriorCause: priorErr,
	}
}

func (t *Table) acquireLockFile(ctx context.Context, waitBound time.Duration) (*lockfile.FileLock, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if waitBound < 0 {
		return nil, &object.StorageFailureError{Location: t.lockPath, Cause: fmt.Errorf("negative table lock wait bound %s", waitBound)}
	}
	lf, err := lockfile.Acquire(ctx, t.idxPath, lockfile.AcquireOptions{
		WaitBound:     waitBound,
		Perm:          t.sharedPerm,
		BaseMode:      0o644,
		CreateParents: true,
		NoSyncDir:     true,
		CompanionPID:  t.companionPID,
	})
	if err != nil {
		return nil, mapLooseIdxLockErr(t.lockPath, t.lockPath, err)
	}
	return lf, nil
}

func (t *Table) planDiskUpdate(
	ctx context.Context,
	diskPairs []translate.Pair,
	replaceAll bool,
	fn func(context.Context, []translate.Pair) ([]translate.Pair, error),
) (memNext []translate.Pair, encoded []byte, err error) {
	current, err := t.Pairs(ctx)
	if err != nil {
		return nil, nil, err
	}
	nextVerified, err := fn(ctx, current)
	if err != nil {
		return nil, nil, err
	}
	if !replaceAll {
		nextVerified = append(current, nextVerified...)
	}
	memNext, err = translate.ValidatePairs(t.StorageFormat(), t.CompatFormat(), nextVerified, t.idxPath)
	if err != nil {
		return nil, nil, err
	}
	diskInput := memNext
	if !replaceAll {
		diskInput = append(diskPairs, memNext...)
	}
	diskTarget, err := translate.ValidatePairs(t.StorageFormat(), t.CompatFormat(), diskInput, t.idxPath)
	if err != nil {
		return nil, nil, err
	}
	encoded, err = translate.FormatLooseObjectIdx(t.StorageFormat(), t.CompatFormat(), diskTarget)
	if err := cmp.Or(err, checkContext(ctx)); err != nil {
		return nil, nil, err
	}
	return memNext, encoded, nil
}

func (t *Table) applyDiskLocked(ctx context.Context, waitBound time.Duration, replaceAll bool, fn func(context.Context, []translate.Pair) ([]translate.Pair, error)) error {
	if ctx == nil || fn == nil {
		panic("objlooseidx: nil context or callback in Table update is misuse")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.tree != nil {
		if err := checkContext(ctx); err != nil {
			return err
		}
		if waitBound < 0 {
			return &object.StorageFailureError{Location: t.lockPath, Cause: fmt.Errorf("negative table lock wait bound %s", waitBound)}
		}
		treeLock, err := t.tree.LockFile(ctx, t.idxPath, filetree.LockOptions{
			WriteOptions: filetree.WriteOptions{CreateParents: true},
			WaitBound:    waitBound,
			CompanionPID: t.companionPID,
		})
		if err != nil {
			return mapLooseIdxTreeErr(t.lockPath, t.lockPath, err)
		}
		defer func() { _ = treeLock.Rollback() }()

		var diskPairs []translate.Pair
		if !replaceAll {
			if diskPairs, err = ReadTreeFile(ctx, t.tree, t.idxPath, t.StorageFormat(), t.CompatFormat()); err != nil {
				return t.rollbackWithPrior(treeLock, err)
			}
		} else if _, err = t.tree.ReadFile(ctx, t.idxPath); err != nil && !errors.Is(err, filetree.ErrNoEntry) && !errors.Is(err, os.ErrNotExist) {
			return t.rollbackWithPrior(treeLock, mapLooseIdxTreeErr(t.lockPath, t.idxPath, err))
		}
		memNext, encoded, err := t.planDiskUpdate(ctx, diskPairs, replaceAll, fn)
		if err != nil {
			return t.rollbackWithPrior(treeLock, err)
		}
		if _, wrErr := treeLock.Write(encoded); wrErr != nil {
			return t.rollbackWithPrior(treeLock, mapLooseIdxTreeErr(t.lockPath, t.lockPath, wrErr))
		}
		if cErr := ctx.Err(); cErr != nil {
			return t.rollbackWithPrior(treeLock, cErr)
		}
		if cmErr := treeLock.Commit(); cmErr != nil {
			if filetree.Classify(cmErr).RenameCompleted {
				_ = t.MemoryTable.ReplaceAll(context.WithoutCancel(ctx), memNext...)
			}
			return mapLooseIdxTreeErr(t.lockPath, t.idxPath, cmErr)
		}
		return t.MemoryTable.ReplaceAll(context.WithoutCancel(ctx), memNext...)
	}

	lockFile, err := t.acquireLockFile(ctx, waitBound)
	if err != nil {
		return err
	}
	defer func() { _ = lockFile.Rollback() }()

	var diskPairs []translate.Pair
	if !replaceAll {
		if diskPairs, err = ReadFile(t.idxPath, t.StorageFormat(), t.CompatFormat()); err != nil {
			return t.rollbackWithPrior(lockFile, err)
		}
	} else if _, _, err = fsio.ReadNonDir(t.idxPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return t.rollbackWithPrior(lockFile, &object.StorageFailureError{Location: t.idxPath, Cause: err})
	}
	memNext, encoded, err := t.planDiskUpdate(ctx, diskPairs, replaceAll, fn)
	if err != nil {
		return t.rollbackWithPrior(lockFile, err)
	}
	if _, wrErr := lockFile.Write(encoded); wrErr != nil {
		return t.rollbackWithPrior(lockFile, mapLooseIdxLockErr(t.lockPath, t.lockPath, wrErr))
	}
	if cmErr := lockFile.Commit(ctx); cmErr != nil {
		if c := lockfile.Classify(cmErr); c.RenameCompleted {
			_ = t.MemoryTable.ReplaceAll(context.WithoutCancel(ctx), memNext...)
		}
		return mapLooseIdxLockErr(t.lockPath, t.idxPath, cmErr)
	}
	if mErr := t.MemoryTable.ReplaceAll(context.WithoutCancel(ctx), memNext...); mErr != nil {
		return mErr
	}
	if sdErr := t.syncDirFn(t.objectsDir); sdErr != nil {
		return &object.OutcomeUnknownError{Subject: t.idxPath, RenameCompleted: true, Cause: sdErr}
	}
	return nil
}

// UpdateLocked acquires `loose-object-idx.lock` within w, reloads the current
// on-disk pairs, merges fn's returned pairs monotonically without overwriting
// conflicting mappings, and atomically publishes the updated table.
func (t *Table) UpdateLocked(ctx context.Context, w time.Duration, fn func(context.Context, []translate.Pair) ([]translate.Pair, error)) error {
	return t.applyDiskLocked(ctx, w, false, fn)
}

// ReplaceLocked acquires `loose-object-idx.lock` within w, passes the current
// on-disk pairs to fn, and atomically replaces the entire table with fn's
// validated result.
func (t *Table) ReplaceLocked(ctx context.Context, w time.Duration, fn func(context.Context, []translate.Pair) ([]translate.Pair, error)) error {
	return t.applyDiskLocked(ctx, w, true, fn)
}

// Union merges p into the table under `loose-object-idx.lock` within w.
func (t *Table) Union(ctx context.Context, p []translate.Pair, w time.Duration) error {
	return t.UpdateLocked(ctx, w, func(_ context.Context, c []translate.Pair) ([]translate.Pair, error) { return append(c, p...), nil })
}

// Replace atomically replaces the table contents with p under
// `loose-object-idx.lock` within w.
func (t *Table) Replace(ctx context.Context, p []translate.Pair, w time.Duration) error {
	return t.ReplaceLocked(ctx, w, func(_ context.Context, _ []translate.Pair) ([]translate.Pair, error) { return p, nil })
}

// PutPairs merges pairs into the table using the table's configured lock timeout.
func (t *Table) PutPairs(ctx context.Context, pairs ...translate.Pair) error {
	return t.Union(ctx, pairs, t.lockTimeout)
}

// PutPairsWithWait merges pairs into the table using waitBound to acquire
// `loose-object-idx.lock`.
func (t *Table) PutPairsWithWait(ctx context.Context, waitBound time.Duration, pairs ...translate.Pair) error {
	return t.Union(ctx, pairs, waitBound)
}

// ReplaceAll atomically replaces all mappings in the table with pairs using the
// table's configured lock timeout.
func (t *Table) ReplaceAll(ctx context.Context, pairs ...translate.Pair) error {
	return t.Replace(ctx, pairs, t.lockTimeout)
}
