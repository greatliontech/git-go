package gitdir

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	idxfile "github.com/greatliontech/git-go/stores/index/file"
	"github.com/greatliontech/git-go/worktree"
)

const (
	// DefaultMaxSplitPercent is the default `splitIndex.maxPercentChange`
	// rollover threshold (20%) before publishing a fresh `sharedindex.<hex>`.
	DefaultMaxSplitPercent = idxfile.DefaultMaxSplitPercent

	defaultIndexName = "index"
)

var errIndexStoreClosed = fmt.Errorf("gitdir index store is closed: %w", fs.ErrClosed)

// IndexOptions configures a `.git` worktree [IndexStore] opened via [OpenIndex]
// or [OpenIndexTree].
type IndexOptions struct {
	// File configures the underlying `DIRC` and `sharedindex.<hex>` store brick
	// (`File.FileName` defaults to `"index"`). `File.SharedTree` must remain
	// unset because gitdir always anchors shared indexes in the worktree's Git
	// directory or confined tree.
	File idxfile.Options
	// IndexDir is an optional alternate directory containing File.FileName (for
	// example when GIT_INDEX_FILE points outside gitDir). IndexDir and IndexTree
	// are mutually exclusive; defaults to gitDir/tree when both are unset.
	IndexDir string
	// IndexTree is an optional confined tree for File.FileName. IndexDir and
	// IndexTree are mutually exclusive; defaults to gitDir/tree when both are
	// unset.
	IndexTree filetree.Tree
	// ObjectReader supplies tree objects for expanding `sdir` sparse-directory
	// entries via index.WrapSparse.
	ObjectReader      object.Reader
	WorktreeID        string
	RegistrationCheck func(ctx context.Context, worktreeID string) error

	regCoord *registryCoord
	regPath  string
}

// DefaultIndexOptions returns standard `.git` worktree index store options
// delegating defaults to [idxfile.DefaultOptions].
func DefaultIndexOptions() IndexOptions {
	return IndexOptions{
		File: idxfile.DefaultOptions(),
	}
}

// Validate checks that o holds valid option values.
func (o IndexOptions) Validate() error {
	if o.IndexDir != "" && o.IndexTree != nil {
		return &index.InvalidOptionError{
			Field:  "IndexTree",
			Reason: "IndexDir and IndexTree are mutually exclusive",
		}
	}
	if o.File.SharedTree != nil {
		return &index.InvalidOptionError{
			Field:  "File",
			Reason: "File.SharedTree must not be set on gitdir.IndexOptions",
		}
	}
	return o.File.Validate()
}

// IndexStore implements [index.Store] for a `.git` worktree index, composing
// [*idxfile.Store] `DIRC` and `sharedindex.<hex>` split-index persistence,
// [index.WrapSparse] sparse-directory expansion, and linked-worktree
// registration checks.
type IndexStore struct {
	idxStore          *idxfile.Store
	ownedSharedTree   filetree.Tree
	sparse            index.Store
	worktreeID        string
	registrationCheck func(ctx context.Context, worktreeID string) error
	regCoord          *registryCoord
	regPath           string

	mu     sync.RWMutex
	closed bool
}

var (
	_ index.Store             = (*IndexStore)(nil)
	_ index.WaitBounder       = (*IndexStore)(nil)
	_ index.PathProvider      = (*IndexStore)(nil)
	_ index.ValidatorProvider = (*IndexStore)(nil)
	_ index.StoreUnwrapper    = (*IndexStore)(nil)
)

// OpenIndex opens an OS-backed `.git` worktree [IndexStore] rooted at gitDir
// for format with opts.
func OpenIndex(ctx context.Context, gitDir string, format object.Format, opts IndexOptions) (*IndexStore, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if !format.Valid() {
		return nil, &index.InvalidOptionError{
			Field:  "Format",
			Reason: fmt.Sprintf("invalid object format %v", format),
		}
	}
	if gitDir == "" {
		return nil, &index.InvalidOptionError{
			Field:  "GitDir",
			Reason: "empty GitDir",
		}
	}
	if err := opts.Validate(); err != nil {
		return nil, err
	}

	fOpts := opts.File
	var (
		idxStore        *idxfile.Store
		ownedSharedTree filetree.Tree
		err             error
	)
	openSharedOS := func() (filetree.Tree, error) {
		tr, oErr := filetree.OpenOS(gitDir, filetree.OSOptions{
			Perm:       fOpts.Perm,
			CreateRoot: fOpts.CreateParents,
		})
		if oErr != nil {
			if errors.Is(oErr, context.Canceled) || errors.Is(oErr, context.DeadlineExceeded) {
				return nil, oErr
			}
			return nil, &index.StorageFailureError{
				Path: gitDir,
				Op:   "open",
				Err:  oErr,
			}
		}
		return tr, nil
	}
	switch idxTree := opts.IndexTree; {
	case idxTree != nil:
		ownedSharedTree, err = openSharedOS()
		if err != nil {
			return nil, err
		}
		fOpts.SharedTree = ownedSharedTree
		idxStore, err = idxfile.OpenTree(ctx, idxTree, format, fOpts)
	case opts.IndexDir != "":
		ownedSharedTree, err = openSharedOS()
		if err != nil {
			return nil, err
		}
		fOpts.SharedTree = ownedSharedTree
		idxStore, err = idxfile.Open(ctx, opts.IndexDir, format, fOpts)
	default:
		idxStore, err = idxfile.Open(ctx, gitDir, format, fOpts)
	}
	if err != nil {
		if ownedSharedTree != nil {
			_ = ownedSharedTree.Close()
		}
		return nil, err
	}
	s := newIndexStore(idxStore, opts)
	s.ownedSharedTree = ownedSharedTree
	return s, nil
}

// OpenIndexTree opens a `.git` worktree [IndexStore] over an existing confined
// [filetree.Tree] rooted at the worktree's Git directory for format with opts
// without taking Close ownership of tree.
func OpenIndexTree(ctx context.Context, tree filetree.Tree, format object.Format, opts IndexOptions) (*IndexStore, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if !format.Valid() {
		return nil, &index.InvalidOptionError{
			Field:  "Format",
			Reason: fmt.Sprintf("invalid object format %v", format),
		}
	}
	if tree == nil {
		return nil, &index.InvalidOptionError{
			Field:  "Tree",
			Reason: "nil filetree.Tree",
		}
	}
	if err := opts.Validate(); err != nil {
		return nil, err
	}

	fOpts := opts.File
	var (
		idxStore *idxfile.Store
		err      error
	)
	switch idxTree := opts.IndexTree; {
	case idxTree != nil:
		fOpts.SharedTree = tree
		idxStore, err = idxfile.OpenTree(ctx, idxTree, format, fOpts)
	case opts.IndexDir != "":
		fOpts.SharedTree = tree
		idxStore, err = idxfile.Open(ctx, opts.IndexDir, format, fOpts)
	default:
		idxStore, err = idxfile.OpenTree(ctx, tree, format, fOpts)
	}
	if err != nil {
		return nil, err
	}
	return newIndexStore(idxStore, opts), nil
}

func newIndexStore(idxStore *idxfile.Store, opts IndexOptions) *IndexStore {
	s := &IndexStore{
		idxStore:          idxStore,
		worktreeID:        opts.WorktreeID,
		registrationCheck: opts.RegistrationCheck,
		regCoord:          opts.regCoord,
		regPath:           opts.regPath,
	}
	s.sparse = index.WrapSparse(&rawGitdirIndexStore{parent: s}, opts.ObjectReader)
	return s
}

func (s *IndexStore) indexFileName() string {
	if s == nil || s.idxStore == nil {
		return defaultIndexName
	}
	return s.idxStore.IndexPath()
}

// Format returns the object hash format of s, or [object.FormatUnset] when s is
// nil or uninitialized.
func (s *IndexStore) Format() object.Format {
	if s == nil || s.idxStore == nil {
		return object.FormatUnset
	}
	return s.idxStore.Format()
}

// StatOptions returns the store's configured [index.StatOptions].
func (s *IndexStore) StatOptions() index.StatOptions {
	if s == nil || s.idxStore == nil {
		return index.DefaultStatOptions()
	}
	return s.idxStore.StatOptions()
}

// WaitBound returns the store's configured default lock and mid-read retry wait
// bound.
func (s *IndexStore) WaitBound() time.Duration {
	if s == nil || s.idxStore == nil {
		return 0
	}
	return s.idxStore.WaitBound()
}

// IndexPath returns the configured index file name within the store's index
// directory or confined tree.
func (s *IndexStore) IndexPath() string {
	return s.indexFileName()
}

// Validator returns the store's configured optional [index.EntryValidator].
func (s *IndexStore) Validator() index.EntryValidator {
	if s == nil || s.idxStore == nil {
		return nil
	}
	return s.idxStore.Validator()
}

// UnwrapIndexStore exposes the underlying decorator chain ending at [*idxfile.Store]
// so callers can inspect capabilities via [index.UnwrapAs].
func (s *IndexStore) UnwrapIndexStore() index.Reader {
	if s == nil {
		return nil
	}
	return s.sparse
}

// Close closes the store and its underlying [*idxfile.Store].
func (s *IndexStore) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	ownedShared := s.ownedSharedTree
	s.ownedSharedTree = nil
	s.mu.Unlock()

	var errs []error
	if s.idxStore != nil {
		errs = append(errs, s.idxStore.Close())
	}
	if ownedShared != nil {
		errs = append(errs, ownedShared.Close())
	}
	return errors.Join(errs...)
}

// releaseEvicted closes the underlying OS directory handle on worktree cache
// eviction while leaving registration-check error classification intact on any
// already-returned IndexStore handle.
func (s *IndexStore) releaseEvicted() {
	if s == nil {
		return
	}
	if s.idxStore != nil {
		_ = s.idxStore.Close()
	}
	s.mu.Lock()
	ownedShared := s.ownedSharedTree
	s.ownedSharedTree = nil
	s.mu.Unlock()
	if ownedShared != nil {
		_ = ownedShared.Close()
	}
}

// PruneSharedIndexes delegates stale `sharedindex.<hex>` pruning to the
// underlying [*idxfile.Store].
func (s *IndexStore) PruneSharedIndexes(ctx context.Context, expireBefore time.Time) ([]string, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if err := s.checkClosed("prune-shared"); err != nil {
		return nil, err
	}
	return s.idxStore.PruneSharedIndexes(ctx, expireBefore)
}

// ReadIndex reads a consistent, split-merged, and sparse-expanded snapshot of
// the worktree's index without mutating on-disk files.
func (s *IndexStore) ReadIndex(ctx context.Context) (index.Snapshot, error) {
	if err := checkContext(ctx); err != nil {
		return index.Snapshot{}, err
	}
	if err := s.checkClosed("read"); err != nil {
		return index.Snapshot{}, err
	}
	snap, err := s.sparse.ReadIndex(ctx)
	if err != nil {
		return index.Snapshot{}, attachCorruptFileIfEmpty(err, s.indexFileName())
	}
	return snap, nil
}

// LockIndex verifies options and worktree registration before acquiring
// `<FileName>.lock` within waitBound, then loads, split-merges, and
// sparse-expands the current snapshot under exclusion.
func (s *IndexStore) LockIndex(ctx context.Context, waitBound time.Duration) (index.Lease, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if waitBound < 0 {
		return nil, &index.InvalidOptionError{
			Field:  "WaitBound",
			Reason: fmt.Sprintf("negative wait bound %v", waitBound),
		}
	}
	if err := s.checkClosed("lock"); err != nil {
		return nil, err
	}
	lease, err := s.sparse.LockIndex(ctx, waitBound)
	if err != nil {
		return nil, attachCorruptFileIfEmpty(err, s.indexFileName())
	}
	return lease, nil
}

// ReplaceIndex atomically replaces the worktree's index under `<FileName>.lock`
// if the current split-merged and sparse-expanded snapshot agrees by value and
// presence with base.
func (s *IndexStore) ReplaceIndex(ctx context.Context, base index.Snapshot, next *index.Index) (index.Snapshot, error) {
	if err := checkContext(ctx); err != nil {
		return index.Snapshot{}, err
	}
	if err := s.validateCandidate(next); err != nil {
		return index.Snapshot{}, err
	}
	if err := s.checkClosed("replace"); err != nil {
		return index.Snapshot{}, err
	}
	snap, err := s.sparse.ReplaceIndex(ctx, base, next)
	if err != nil {
		return index.Snapshot{}, attachCorruptFileIfEmpty(err, s.indexFileName())
	}
	return snap, nil
}

func (s *IndexStore) checkClosed(op string) error {
	if s == nil {
		return &index.StorageFailureError{
			Path: defaultIndexName,
			Op:   op,
			Err:  errIndexStoreClosed,
		}
	}
	s.mu.RLock()
	closed := s.closed || s.idxStore == nil || s.sparse == nil
	s.mu.RUnlock()
	if closed {
		return &index.StorageFailureError{
			Path: s.indexFileName(),
			Op:   op,
			Err:  errIndexStoreClosed,
		}
	}
	return nil
}

func (s *IndexStore) checkRegistration(ctx context.Context) error {
	if s.registrationCheck == nil {
		return nil
	}
	err := s.registrationCheck(ctx, s.worktreeID)
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var notReg *worktree.NotRegisteredError
	if errors.As(err, &notReg) && notReg != nil {
		if notReg.Name != "" {
			return err
		}
		return &worktree.NotRegisteredError{
			Name:   s.worktreeID,
			Reason: notReg.Reason,
			Cause:  err,
		}
	}
	if errors.Is(err, worktree.ErrNotRegistered) {
		return &worktree.NotRegisteredError{
			Name:   s.worktreeID,
			Reason: err.Error(),
			Cause:  err,
		}
	}
	switch {
	case errors.Is(err, index.ErrLockHeld),
		errors.Is(err, index.ErrStorageFailure),
		errors.Is(err, index.ErrOutcomeUnknown),
		errors.Is(err, index.ErrCorrupt),
		errors.Is(err, index.ErrInvalidOption),
		errors.Is(err, filetree.ErrOutsideRoot),
		errors.Is(err, filetree.ErrStorageFailure),
		errors.Is(err, filetree.ErrOutcomeUnknown),
		errors.Is(err, filetree.ErrNoEntry),
		errors.Is(err, filetree.ErrEntryExists),
		errors.Is(err, worktree.ErrOutsideRoot):
		return err
	case errors.Is(err, lockfile.ErrLockHeld):
		return &index.LockHeldError{Path: s.indexFileName(), Err: err}
	case errors.Is(err, worktree.ErrOutcomeUnknown),
		errors.Is(err, lockfile.ErrOutcomeUnknown):
		return &index.OutcomeUnknownError{Path: s.indexFileName(), Op: "registration-check", Err: err}
	case errors.Is(err, worktree.ErrStorageFailure),
		errors.Is(err, lockfile.ErrStorageFailure),
		errors.Is(err, lockfile.ErrBrokenFence),
		errors.Is(err, fsio.ErrBrokenFence),
		isOperationalOSFailure(err):
		return &index.StorageFailureError{Path: s.indexFileName(), Op: "registration-check", Err: err}
	default:
		return &worktree.NotRegisteredError{
			Name:   s.worktreeID,
			Reason: err.Error(),
			Cause:  err,
		}
	}
}

func isOperationalOSFailure(err error) bool {
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if errors.Is(err, os.ErrPermission) {
		return true
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) && pathErr != nil {
		return true
	}
	var linkErr *os.LinkError
	if errors.As(err, &linkErr) && linkErr != nil {
		return true
	}
	var sysErr *os.SyscallError
	return errors.As(err, &sysErr) && sysErr != nil
}

func (s *IndexStore) validateCandidate(next *index.Index) error {
	if next == nil {
		return &index.InvalidEntryError{Reason: "nil replacement index"}
	}
	if next.Format() != s.Format() {
		return &index.InvalidEntryError{
			Reason: fmt.Sprintf("replacement index format %v does not match store format %v", next.Format(), s.Format()),
		}
	}
	if next.HasSparseDirs() {
		return &index.InvalidEntryError{
			Reason: "unexpanded sparse directory entries cannot be written",
		}
	}
	validator := s.Validator()
	for _, e := range next.Entries() {
		if err := index.ValidateEntry(e, s.Format(), false, validator); err != nil {
			return err
		}
	}
	for _, r := range next.ResolveUndo() {
		if err := index.ValidateResolveUndoEntry(r, s.Format(), validator); err != nil {
			return err
		}
	}
	return nil
}

type rawGitdirIndexStore struct {
	parent *IndexStore
}

func (r *rawGitdirIndexStore) Format() object.Format {
	return r.parent.Format()
}

func (r *rawGitdirIndexStore) WaitBound() time.Duration {
	return r.parent.WaitBound()
}

func (r *rawGitdirIndexStore) IndexPath() string {
	return r.parent.IndexPath()
}

func (r *rawGitdirIndexStore) Validator() index.EntryValidator {
	return r.parent.Validator()
}

func (r *rawGitdirIndexStore) Close() error {
	return r.parent.Close()
}

func (r *rawGitdirIndexStore) UnwrapIndexStore() index.Reader {
	if r == nil || r.parent == nil {
		return nil
	}
	return r.parent.idxStore
}

func (r *rawGitdirIndexStore) ReadIndex(ctx context.Context) (index.Snapshot, error) {
	return r.parent.idxStore.ReadIndex(ctx)
}

func (s *IndexStore) acquireRegCoordForIndex(ctx context.Context, waitBound time.Duration) (context.Context, time.Duration, func(), error) {
	if s.regCoord == nil {
		return ctx, waitBound, func() {}, nil
	}
	start := time.Now()
	coordCtx, release, err := s.regCoord.acquireShared(ctx, waitBound, s.regPath)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return ctx, 0, nil, err
		}
		lockName := lockfile.LockPath(s.indexFileName())
		return ctx, 0, nil, &index.LockHeldError{
			Path: lockName,
			Err:  err,
		}
	}
	if waitBound <= 0 {
		return coordCtx, 0, release, nil
	}
	rem := waitBound - time.Since(start)
	if rem < 0 {
		rem = 0
	}
	return coordCtx, rem, release, nil
}

func (r *rawGitdirIndexStore) LockIndex(ctx context.Context, waitBound time.Duration) (index.Lease, error) {
	s := r.parent
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if waitBound < 0 {
		return nil, &index.InvalidOptionError{
			Field:  "WaitBound",
			Reason: fmt.Sprintf("negative wait bound %v", waitBound),
		}
	}
	if err := s.checkClosed("lock"); err != nil {
		return nil, err
	}
	coordCtx, remBound, releaseCoord, cErr := s.acquireRegCoordForIndex(ctx, waitBound)
	if cErr != nil {
		return nil, cErr
	}
	defer releaseCoord()
	if err := s.checkRegistration(coordCtx); err != nil {
		return nil, err
	}
	return s.idxStore.LockIndex(coordCtx, remBound)
}

func (r *rawGitdirIndexStore) ReplaceIndex(ctx context.Context, base index.Snapshot, next *index.Index) (index.Snapshot, error) {
	s := r.parent
	if err := checkContext(ctx); err != nil {
		return index.Snapshot{}, err
	}
	if err := s.validateCandidate(next); err != nil {
		return index.Snapshot{}, err
	}
	if err := s.checkClosed("replace"); err != nil {
		return index.Snapshot{}, err
	}
	coordCtx, _, releaseCoord, cErr := s.acquireRegCoordForIndex(ctx, s.WaitBound())
	if cErr != nil {
		return index.Snapshot{}, cErr
	}
	defer releaseCoord()
	if err := s.checkRegistration(coordCtx); err != nil {
		return index.Snapshot{}, err
	}
	return s.idxStore.ReplaceIndex(coordCtx, base, next)
}

func attachCorruptFileIfEmpty(err error, fileName string) error {
	if err == nil || fileName == "" {
		return err
	}
	var ce *index.CorruptError
	if errors.As(err, &ce) && ce != nil && ce.File == "" {
		cp := *ce
		cp.File = fileName
		return &cp
	}
	return err
}
