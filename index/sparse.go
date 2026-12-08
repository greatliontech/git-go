package index

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/greatliontech/git-go/object"
)

// HasSparseDirs reports whether idx carries the `sdir` marker or any unexpanded
// `040000` sparse directory entries.
func (idx *Index) HasSparseDirs() bool {
	if idx == nil {
		return false
	}
	if idx.sparseDirs {
		return true
	}
	for _, e := range idx.entries {
		if e.Mode == object.ModeDir {
			return true
		}
	}
	return false
}

// SetSparseDirs sets whether idx carries the `sdir` sparse-directory marker.
func (idx *Index) SetSparseDirs(sparse bool) {
	if idx != nil {
		idx.sparseDirs = sparse
	}
}

// ExpandSparse expands every stage-0, skip-marked, mode-`040000` sparse
// directory entry in idx through its tree object in r into ordinary stage-0
// entries carrying `SkipWorktree: true`.
func ExpandSparse(ctx context.Context, idx *Index, r object.Reader) error {
	if ctx == nil {
		panic("index: nil context.Context in ExpandSparse is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if idx == nil {
		return &InvalidEntryError{Reason: "nil index in ExpandSparse"}
	}

	hasDirEntries := false
	for _, e := range idx.entries {
		if e.Mode == object.ModeDir {
			hasDirEntries = true
			break
		}
	}
	if !hasDirEntries {
		idx.sparseDirs = false
		return nil
	}
	if r == nil {
		return &InvalidOptionError{
			Field:  "ObjectReader",
			Reason: "object.Reader is required to expand sparse directory entries",
		}
	}

	type expandedSparseSubtree struct {
		prefix   string
		subCache *CacheTree
	}
	var expandedSubtrees []expandedSparseSubtree
	expanded := make([]Entry, 0, len(idx.entries))
	for _, e := range idx.entries {
		if e.Mode != object.ModeDir {
			expanded = append(expanded, e)
			continue
		}
		if e.Stage != StageMerged || !e.Flags.SkipWorktree || !strings.HasSuffix(e.Path, "/") {
			return &CorruptError{
				Path:   e.Path,
				Offset: -1,
				Reason: "sparse directory entry must be stage 0, skip-worktree, and end with '/'",
			}
		}
		obj, err := r.Object(ctx, e.ID)
		if err != nil {
			return err
		}
		tree, ok := obj.(object.Tree)
		if !ok {
			return &object.UnexpectedObjectTypeError{
				ID:       e.ID,
				Expected: object.KindTree,
				Actual:   obj.Kind(),
			}
		}

		prefix := strings.TrimSuffix(e.Path, "/")
		var subEntries []Entry
		subCache, err := collectTreeEntriesAndCache(ctx, tree, prefix, idx.Format(), idx.validator, &subEntries)
		if err != nil {
			return err
		}
		for i := range subEntries {
			subEntries[i].Flags.SkipWorktree = true
		}
		expanded = append(expanded, subEntries...)
		if idx.cacheTree != nil {
			expandedSubtrees = append(expandedSubtrees, expandedSparseSubtree{
				prefix:   prefix,
				subCache: subCache,
			})
		}
	}

	validated, err := NewFromOrderedEntries(idx.Format(), idx.version, expanded, false, idx.validator)
	if err != nil {
		return err
	}
	idx.entries = validated.entries
	idx.sparseDirs = false
	if idx.cacheTree != nil {
		for _, sub := range expandedSubtrees {
			expandSparseCacheTree(idx.cacheTree, sub.prefix, sub.subCache)
		}
	}
	return nil
}

// WrapSparse decorates store so that read and locked snapshots automatically
// expand `040000` sparse-directory entries via r without writing back on read,
// while optimistic [Replacer.ReplaceIndex] compares expanded snapshot values and
// write paths reject unexpanded sparse directories.
//
// WrapSparse panics if store is nil. Non-mutating, non-reader capability
// interfaces (such as [PathProvider], [WaitBounder], and [io.Closer]) and
// underlying layout store pointers remain discoverable via [UnwrapAs], while
// interface unwraps carrying [Reader], [Replacer], or [Locker] methods stop at
// the [WrapSparse] decorator unless already intercepted.
func WrapSparse(store Store, r object.Reader) Store {
	if store == nil {
		panic("index: nil Store is misuse")
	}
	return &sparseStore{
		store:  store,
		reader: r,
	}
}

type sparseStore struct {
	store  Store
	reader object.Reader
}

func (s *sparseStore) isIndexSparseDecorator() {}

func (s *sparseStore) Format() object.Format {
	return s.store.Format()
}

func (s *sparseStore) Close() error {
	return s.store.Close()
}

func (s *sparseStore) UnwrapIndexStore() Reader {
	return s.store
}

func (s *sparseStore) indexPath() string {
	if pp, ok := UnwrapAs[PathProvider](s.store); ok {
		if p := pp.IndexPath(); p != "" {
			return p
		}
	}
	return "index"
}

func (s *sparseStore) validator() EntryValidator {
	return ValidatorOf(s.store)
}

func (s *sparseStore) prepareSnapshotIndex(ctx context.Context, snap *Snapshot) error {
	if snap.Index == nil {
		return nil
	}
	v := s.validator()
	needsValidator := v != nil && snap.Index.Validator() == nil
	needsExpand := snap.Index.HasSparseDirs()
	if !needsValidator && !needsExpand {
		return nil
	}
	cloned := snap.Index.Clone()
	if needsValidator {
		cloned.SetValidator(v)
	}
	if needsExpand {
		if err := ExpandSparse(ctx, cloned, s.reader); err != nil {
			return attachDefaultCorruptFile(err, s.indexPath())
		}
	}
	snap.Index = cloned
	return nil
}

func (s *sparseStore) validateCandidate(next *Index) error {
	if next == nil {
		return &InvalidEntryError{Reason: "nil replacement index"}
	}
	if next.Format() != s.Format() {
		return &InvalidEntryError{
			Reason: fmt.Sprintf("replacement index format %v does not match store format %v", next.Format(), s.Format()),
		}
	}
	if next.HasSparseDirs() {
		return &InvalidEntryError{
			Reason: "unexpanded sparse directory entries cannot be written",
		}
	}
	validator := s.validator()
	for _, e := range next.Entries() {
		if err := ValidateEntry(e, s.Format(), false, validator); err != nil {
			return err
		}
	}
	for _, r := range next.ResolveUndo() {
		if err := ValidateResolveUndoEntry(r, s.Format(), validator); err != nil {
			return err
		}
	}
	return nil
}

func (s *sparseStore) ReadIndex(ctx context.Context) (Snapshot, error) {
	if ctx == nil {
		panic("index: nil context.Context in ReadIndex is misuse")
	}
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	snap, err := s.store.ReadIndex(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	if err := s.prepareSnapshotIndex(ctx, &snap); err != nil {
		return Snapshot{}, err
	}
	return snap, nil
}

func (s *sparseStore) LockIndex(ctx context.Context, waitBound time.Duration) (Lease, error) {
	if ctx == nil {
		panic("index: nil context.Context in LockIndex is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lease, err := s.store.LockIndex(ctx, waitBound)
	if err != nil {
		return nil, err
	}
	snap := lease.Snapshot()
	if err := s.prepareSnapshotIndex(ctx, &snap); err != nil {
		return nil, CombineRollbackError(err, lease.Rollback(), s.indexPath()+".lock")
	}
	return &sparseLease{
		parent: s,
		lease:  lease,
		snap:   snap,
	}, nil
}

func (s *sparseStore) ReplaceIndex(ctx context.Context, base Snapshot, next *Index) (snap Snapshot, retErr error) {
	if ctx == nil {
		panic("index: nil context.Context in ReplaceIndex is misuse")
	}
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	if err := s.validateCandidate(next); err != nil {
		return Snapshot{}, err
	}
	var waitBound time.Duration
	if wb, ok := UnwrapAs[WaitBounder](s.store); ok {
		waitBound = wb.WaitBound()
	}
	lease, err := s.LockIndex(ctx, waitBound)
	if err != nil {
		return Snapshot{}, err
	}
	lockPath := s.indexPath() + ".lock"
	defer func() {
		if rbErr := lease.Rollback(); rbErr != nil {
			retErr = CombineRollbackError(retErr, rbErr, lockPath)
			if retErr != nil {
				snap = Snapshot{}
			}
		}
	}()

	if !SnapshotEqualValue(lease.Snapshot(), base) {
		return Snapshot{}, &ReplacedError{
			Path:   s.indexPath(),
			Reason: "persisted index value or presence changed since snapshot was taken",
		}
	}
	return lease.Commit(ctx, next)
}

type sparseLease struct {
	parent *sparseStore
	lease  Lease
	snap   Snapshot
}

func (l *sparseLease) Snapshot() Snapshot {
	out := l.snap
	if out.Index != nil {
		out.Index = out.Index.Clone()
	}
	return out
}

func (l *sparseLease) Commit(ctx context.Context, next *Index) (Snapshot, error) {
	if ctx == nil {
		panic("index: nil context.Context in Lease.Commit is misuse")
	}
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	if l.parent != nil {
		if err := l.parent.validateCandidate(next); err != nil {
			return Snapshot{}, err
		}
	} else {
		if next == nil {
			return Snapshot{}, &InvalidEntryError{Reason: "nil replacement index"}
		}
		if next.HasSparseDirs() {
			return Snapshot{}, &InvalidEntryError{
				Reason: "unexpanded sparse directory entries cannot be written",
			}
		}
	}
	return l.lease.Commit(ctx, next)
}

func (l *sparseLease) Rollback() error {
	return l.lease.Rollback()
}

func attachDefaultCorruptFile(err error, file string) error {
	if err == nil || file == "" {
		return err
	}
	var ce *CorruptError
	if errors.As(err, &ce) && ce != nil && ce.File == "" {
		copied := *ce
		copied.File = file
		return &copied
	}
	return err
}
