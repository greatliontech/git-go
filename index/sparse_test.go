package index

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestSparseDirsMarkerAndExpandSparse(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)
	id1 := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustID(t, object.SHA1, "2222222222222222222222222222222222222222")

	var nilIdx *Index
	nilIdx.SetSparseDirs(true)
	if nilIdx.HasSparseDirs() {
		t.Fatalf("expected nil Index HasSparseDirs() == false")
	}

	// Empty index with sdir marker set reports HasSparseDirs() == true and clears on ExpandSparse.
	markerOnly := New(object.SHA1)
	markerOnly.SetSparseDirs(true)
	if !markerOnly.HasSparseDirs() {
		t.Fatalf("expected HasSparseDirs() == true after SetSparseDirs(true)")
	}
	if err := ExpandSparse(ctx, markerOnly, nil); err != nil {
		t.Fatalf("ExpandSparse on empty sdir-marked index: %v", err)
	}
	if markerOnly.HasSparseDirs() {
		t.Fatalf("expected HasSparseDirs() == false after ExpandSparse")
	}

	treeBuilderIdx := New(object.SHA1)
	_ = treeBuilderIdx.Set(Entry{Path: "file.txt", Mode: object.ModeRegular, ID: id1, Stage: StageMerged})
	_ = treeBuilderIdx.Set(Entry{Path: "nested/deep.txt", Mode: object.ModeExecutable, ID: id2, Stage: StageMerged})
	sparseDirTree, err := treeBuilderIdx.BuildTree(ctx, store)
	if err != nil {
		t.Fatalf("BuildTree for sparseDirTree: %v", err)
	}
	sparseDirTreeID := sparseDirTree.ID()

	idx, err := NewFromOrderedEntries(object.SHA1, 3, []Entry{
		{
			Path:  "cone/active.txt",
			Mode:  object.ModeRegular,
			ID:    id1,
			Stage: StageMerged,
		},
		{
			Path:  "outside/",
			Mode:  object.ModeDir,
			ID:    sparseDirTreeID,
			Stage: StageMerged,
			Flags: Flags{SkipWorktree: true},
		},
	}, true, nil)
	if err != nil {
		t.Fatalf("NewFromOrderedEntries(allowSparseDirs=true): %v", err)
	}
	if !idx.HasSparseDirs() {
		t.Fatalf("expected idx.HasSparseDirs() == true")
	}

	// Prime CacheTree via BuildTree on the unexpanded sparse index:
	// "outside" must have collapsed EntryCount == 1 and root must have EntryCount == 2.
	rootTreeBeforeExpand, err := idx.BuildTree(ctx, store)
	if err != nil {
		t.Fatalf("BuildTree on sparse index: %v", err)
	}
	ctBefore := idx.CacheTree()
	if ctBefore == nil || ctBefore.EntryCount != 2 || ctBefore.ID != rootTreeBeforeExpand.ID() || len(ctBefore.Subtrees) != 2 {
		t.Fatalf("unexpected sparse CacheTree before expansion: %+v", ctBefore)
	}
	if ctBefore.Subtrees[1].Name != "outside" || ctBefore.Subtrees[1].Tree.EntryCount != 1 || ctBefore.Subtrees[1].Tree.ID != sparseDirTreeID || len(ctBefore.Subtrees[1].Tree.Subtrees) != 0 {
		t.Fatalf("expected collapsed 'outside' CacheTree leaf with EntryCount=1, got %+v", ctBefore.Subtrees[1])
	}

	// Nil object.Reader fails when 040000 entries must be expanded.
	if err := ExpandSparse(ctx, idx.Clone(), nil); !errors.Is(err, ErrInvalidOption) {
		t.Fatalf("expected ErrInvalidOption when ObjectReader is nil, got %v", err)
	}

	if err := ExpandSparse(ctx, idx, store); err != nil {
		t.Fatalf("ExpandSparse: %v", err)
	}
	if idx.HasSparseDirs() {
		t.Fatalf("expected idx.HasSparseDirs() == false after ExpandSparse")
	}
	entries := idx.Entries()
	if len(entries) != 3 {
		t.Fatalf("expanded entries = %+v", entries)
	}
	if entries[0].Path != "cone/active.txt" || entries[0].Flags.SkipWorktree {
		t.Fatalf("entries[0] = %+v", entries[0])
	}
	if entries[1].Path != "outside/file.txt" || entries[1].Mode != object.ModeRegular || !entries[1].Flags.SkipWorktree {
		t.Fatalf("entries[1] = %+v", entries[1])
	}
	if entries[2].Path != "outside/nested/deep.txt" || entries[2].Mode != object.ModeExecutable || !entries[2].Flags.SkipWorktree {
		t.Fatalf("entries[2] = %+v", entries[2])
	}
	// CacheTree EntryCounts and nested subtrees must reflect the expanded entry count.
	ctAfter := idx.CacheTree()
	if ctAfter == nil || ctAfter.EntryCount != 3 || ctAfter.ID != rootTreeBeforeExpand.ID() || len(ctAfter.Subtrees) != 2 {
		t.Fatalf("expected expanded root CacheTree EntryCount=3, got %+v", ctAfter)
	}
	outsideCT := ctAfter.Subtrees[1].Tree
	if outsideCT == nil || outsideCT.EntryCount != 2 || outsideCT.ID != sparseDirTreeID || len(outsideCT.Subtrees) != 1 || outsideCT.Subtrees[0].Name != "nested" || outsideCT.Subtrees[0].Tree.EntryCount != 1 {
		t.Fatalf("expected expanded 'outside' CacheTree with EntryCount=2 and 'nested' subtree, got %+v", outsideCT)
	}

	// Missing tree object during ExpandSparse propagates object-source error (REQ-index-file-sparse-errors).
	missingTreeID := mustID(t, object.SHA1, "9999999999999999999999999999999999999999")
	badSparse := New(object.SHA1)
	_, _ = badSparse.SetWithOptions(Entry{
		Path:  "missing/",
		Mode:  object.ModeDir,
		ID:    missingTreeID,
		Stage: StageMerged,
		Flags: Flags{SkipWorktree: true},
	}, SetOptions{AllowSparseDir: true})
	var missingErr *object.MissingObjectError
	if err := ExpandSparse(ctx, badSparse, store); !errors.As(err, &missingErr) {
		t.Fatalf("expected MissingObjectError from ExpandSparse, got %v", err)
	}

	// Non-tree object referenced by a sparse directory entry returns *object.UnexpectedObjectTypeError.
	blobObj := store.mustPersistBlob(t, "not a tree")
	nonTreeSparse := New(object.SHA1)
	_, _ = nonTreeSparse.SetWithOptions(Entry{
		Path:  "not-a-tree/",
		Mode:  object.ModeDir,
		ID:    blobObj.ID(),
		Stage: StageMerged,
		Flags: Flags{SkipWorktree: true},
	}, SetOptions{AllowSparseDir: true})
	var typeErr *object.UnexpectedObjectTypeError
	if err := ExpandSparse(ctx, nonTreeSparse, store); !errors.As(err, &typeErr) {
		t.Fatalf("expected UnexpectedObjectTypeError from ExpandSparse, got %v", err)
	}
}

type mockSparseCap interface {
	CustomTag() string
}

type mockSparseBackingStore struct {
	mu            sync.Mutex
	format        object.Format
	waitBound     time.Duration
	indexPath     string
	validator     EntryValidator
	snap          Snapshot
	locked        bool
	closed        bool
	tag           string
	lockCalls     int
	rollbackCalls int
	commitCalls   int
	lastWaitBound time.Duration
	rollbackErr   error
	commitErr     error
	afterLock     func()
}

func newMockSparseBackingStore(format object.Format, snap Snapshot, waitBound time.Duration) *mockSparseBackingStore {
	if snap.Index != nil {
		snap.Index = snap.Index.Clone()
	}
	return &mockSparseBackingStore{
		format:    format,
		waitBound: waitBound,
		snap:      snap,
		tag:       "backing-v1",
	}
}

func (s *mockSparseBackingStore) Format() object.Format     { return s.format }
func (s *mockSparseBackingStore) WaitBound() time.Duration  { return s.waitBound }
func (s *mockSparseBackingStore) IndexPath() string         { return s.indexPath }
func (s *mockSparseBackingStore) Validator() EntryValidator { return s.validator }
func (s *mockSparseBackingStore) CustomTag() string         { return s.tag }

func (s *mockSparseBackingStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

func (s *mockSparseBackingStore) ReadIndex(ctx context.Context) (Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.snap
	if out.Index != nil {
		out.Index = out.Index.Clone()
	}
	return out, nil
}

func (s *mockSparseBackingStore) LockIndex(ctx context.Context, waitBound time.Duration) (Lease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.locked {
		return nil, &LockHeldError{Path: "index.lock"}
	}
	s.locked = true
	s.lockCalls++
	s.lastWaitBound = waitBound
	out := s.snap
	if out.Index != nil {
		out.Index = out.Index.Clone()
	}
	if s.afterLock != nil {
		s.mu.Unlock()
		s.afterLock()
		s.mu.Lock()
	}
	return &mockSparseBackingLease{store: s, snap: out, held: true}, nil
}

func (s *mockSparseBackingStore) ReplaceIndex(ctx context.Context, base Snapshot, next *Index) (Snapshot, error) {
	lease, err := s.LockIndex(ctx, s.waitBound)
	if err != nil {
		return Snapshot{}, err
	}
	defer func() { _ = lease.Rollback() }()
	if !SnapshotEqualValue(lease.Snapshot(), base) {
		return Snapshot{}, &ReplacedError{Path: "index", Reason: "mismatch"}
	}
	return lease.Commit(ctx, next)
}

type mockSparseBackingLease struct {
	store *mockSparseBackingStore
	snap  Snapshot
	held  bool
}

func (l *mockSparseBackingLease) Snapshot() Snapshot {
	out := l.snap
	if out.Index != nil {
		out.Index = out.Index.Clone()
	}
	return out
}

func (l *mockSparseBackingLease) Commit(ctx context.Context, next *Index) (Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	l.store.mu.Lock()
	defer l.store.mu.Unlock()
	if !l.held {
		return Snapshot{}, &StorageFailureError{Path: "index.lock", Op: "commit", Err: errors.New("released")}
	}
	if l.store.commitErr != nil {
		return Snapshot{}, l.store.commitErr
	}
	l.held = false
	l.store.locked = false
	l.store.commitCalls++
	l.store.snap = Snapshot{
		Index:   next.Clone(),
		Present: true,
	}
	out := l.store.snap
	out.Index = out.Index.Clone()
	return out, nil
}

func (l *mockSparseBackingLease) Rollback() error {
	l.store.mu.Lock()
	defer l.store.mu.Unlock()
	if !l.held {
		return nil
	}
	l.held = false
	l.store.locked = false
	l.store.rollbackCalls++
	return l.store.rollbackErr
}

func TestWrapSparseDecorator(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-index-file-sparse-read",
		"REQ-index-file-sparse-errors",
		"REQ-index-file-sparse-write",
	)

	// Nil Store panics.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatalf("expected WrapSparse(nil, nil) to panic")
			}
		}()
		_ = WrapSparse(nil, nil)
	}()

	ctx := context.Background()
	objStore := newMemObjectStore(object.SHA1)
	id1 := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustID(t, object.SHA1, "2222222222222222222222222222222222222222")
	id3 := mustID(t, object.SHA1, "3333333333333333333333333333333333333333")

	subBuilder := New(object.SHA1)
	_ = subBuilder.Set(Entry{Path: "inside.txt", Mode: object.ModeRegular, ID: id2, Stage: StageMerged})
	subTree, err := subBuilder.BuildTree(ctx, objStore)
	if err != nil {
		t.Fatalf("BuildTree: %v", err)
	}

	rawSparseIdx, err := NewFromOrderedEntries(object.SHA1, 3, []Entry{
		{Path: "cone/keep.txt", Mode: object.ModeRegular, ID: id1, Stage: StageMerged},
		{Path: "folder/", Mode: object.ModeDir, ID: subTree.ID(), Stage: StageMerged, Flags: Flags{SkipWorktree: true}},
	}, true, nil)
	if err != nil {
		t.Fatalf("NewFromOrderedEntries: %v", err)
	}

	backing := newMockSparseBackingStore(object.SHA1, Snapshot{
		Index:   rawSparseIdx,
		Present: true,
	}, 125*time.Millisecond)
	wrapped := WrapSparse(backing, objStore)

	// Capabilities preserved through StoreUnwrapper / UnwrapAs.
	if wrapped.Format() != object.SHA1 {
		t.Fatalf("Format() = %v, want SHA1", wrapped.Format())
	}
	if capVal, ok := UnwrapAs[mockSparseCap](wrapped); !ok || capVal.CustomTag() != "backing-v1" {
		t.Fatalf("UnwrapAs[mockSparseCap] = (%v, %v)", capVal, ok)
	}
	if unwrappedTarget, ok := UnwrapAs[*mockSparseBackingStore](wrapped); !ok || unwrappedTarget != backing {
		t.Fatalf("UnwrapAs[*mockSparseBackingStore] = (%v, %v), want (%v, true)", unwrappedTarget, ok, backing)
	}

	// ReadIndex expands sparse directories without writing back or mutating backing state.
	baseSnap, err := wrapped.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex: %v", err)
	}
	if baseSnap.Index.HasSparseDirs() || baseSnap.Index.EntryCount() != 2 {
		t.Fatalf("ReadIndex result = %+v, entries = %+v", baseSnap.Index, baseSnap.Index.Entries())
	}
	if e, ok := baseSnap.Index.Entry("folder/inside.txt"); !ok || !e.Flags.SkipWorktree || e.ID != id2 {
		t.Fatalf("expanded entry folder/inside.txt = (%+v, %v)", e, ok)
	}
	if !backing.snap.Index.HasSparseDirs() || backing.commitCalls != 0 {
		t.Fatalf("ReadIndex must not write back or mutate backing unexpanded index")
	}

	// Precedence: ReplaceIndex rejects nil, wrong format, and unexpanded sparse dirs BEFORE acquiring lock.
	if _, err := wrapped.ReplaceIndex(ctx, baseSnap, nil); !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("expected ErrInvalidEntry for nil next, got %v", err)
	}
	if _, err := wrapped.ReplaceIndex(ctx, baseSnap, New(object.SHA256)); !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("expected ErrInvalidEntry for format mismatch, got %v", err)
	}
	if _, err := wrapped.ReplaceIndex(ctx, baseSnap, rawSparseIdx); !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("expected ErrInvalidEntry for unexpanded sparse next, got %v", err)
	}
	if backing.lockCalls != 0 {
		t.Fatalf("expected 0 lock acquisitions on invalid ReplaceIndex inputs, got %d", backing.lockCalls)
	}

	// Optimistic ReplaceIndex against an unexpanded sdir backing store compares expanded-to-expanded
	// and propagates WaitBounder.WaitBound().
	nextIdx := baseSnap.Index.Clone()
	if err := nextIdx.Set(Entry{Path: "cone/added.txt", Mode: object.ModeRegular, ID: id3, Stage: StageMerged}); err != nil {
		t.Fatalf("Set cone/added.txt: %v", err)
	}
	committedSnap, err := wrapped.ReplaceIndex(ctx, baseSnap, nextIdx)
	if err != nil {
		t.Fatalf("ReplaceIndex(valid): %v", err)
	}
	if backing.lastWaitBound != 125*time.Millisecond {
		t.Fatalf("lastWaitBound = %v, want 125ms", backing.lastWaitBound)
	}
	if committedSnap.Index.EntryCount() != 3 || committedSnap.Index.HasSparseDirs() {
		t.Fatalf("committedSnap = %+v", committedSnap.Index.Entries())
	}

	// Optimistic conflict against unexpanded sdir backing store fails with ErrReplaced and releases lock.
	backing.mu.Lock()
	backing.snap = Snapshot{Index: rawSparseIdx.Clone(), Present: true}
	backing.mu.Unlock()
	if _, err := wrapped.ReplaceIndex(ctx, committedSnap, nextIdx); !errors.Is(err, ErrReplaced) {
		t.Fatalf("expected ErrReplaced on stale base snapshot, got %v", err)
	}
	if backing.locked {
		t.Fatalf("expected lock to be rolled back on ErrReplaced")
	}

	// LockIndex rolls back the underlying lock if ExpandSparse fails (e.g., missing tree or nil reader).
	missingWrapped := WrapSparse(backing, newMemObjectStore(object.SHA1))
	prevRollbacks := backing.rollbackCalls
	var missingErr *object.MissingObjectError
	if _, err := missingWrapped.LockIndex(ctx, 10*time.Millisecond); !errors.As(err, &missingErr) {
		t.Fatalf("expected MissingObjectError from LockIndex, got %v", err)
	}
	if backing.locked || backing.rollbackCalls != prevRollbacks+1 {
		t.Fatalf("expected underlying lease rollback on ExpandSparse failure: locked=%v rollbacks=%d", backing.locked, backing.rollbackCalls)
	}

	// Corrupt sparse entry without File gets default File: "index" attached on ReadIndex and LockIndex.
	malformedIdx := New(object.SHA1)
	malformedIdx.entries = []Entry{{
		Path:  "bad-sdir",
		Mode:  object.ModeDir,
		ID:    subTree.ID(),
		Stage: StageMerged,
	}}
	malformedIdx.sparseDirs = true
	corruptBacking := newMockSparseBackingStore(object.SHA1, Snapshot{Index: malformedIdx, Present: true}, 0)
	corruptWrapped := WrapSparse(corruptBacking, objStore)
	var ce *CorruptError
	if _, err := corruptWrapped.ReadIndex(ctx); !errors.As(err, &ce) || ce.File != "index" {
		t.Fatalf("expected *CorruptError with File=\"index\" on ReadIndex, got %v", err)
	}
	ce = nil
	if _, err := corruptWrapped.LockIndex(ctx, 0); !errors.As(err, &ce) || ce.File != "index" || corruptBacking.locked {
		t.Fatalf("expected *CorruptError with File=\"index\" and rolled-back lock on LockIndex, got %v (locked=%v)", err, corruptBacking.locked)
	}

	// Lease.Commit rejects nil and unexpanded sparse indexes, then commits valid expanded index.
	lease, err := wrapped.LockIndex(ctx, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("LockIndex: %v", err)
	}
	if lease.Snapshot().Index.HasSparseDirs() {
		t.Fatalf("expected lease.Snapshot().Index to be expanded")
	}
	if _, err := lease.Commit(ctx, nil); !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("expected ErrInvalidEntry on Commit(nil), got %v", err)
	}
	if _, err := lease.Commit(ctx, rawSparseIdx); !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("expected ErrInvalidEntry on Commit(sparse), got %v", err)
	}
	if _, err := lease.Commit(ctx, nextIdx); err != nil {
		t.Fatalf("lease.Commit(valid): %v", err)
	}
	if err := wrapped.Close(); err != nil || !backing.closed {
		t.Fatalf("Close() err=%v closed=%v", err, backing.closed)
	}

	// Custom IndexPath + ValidatorProvider: pre-lock validation precedence and custom file attribution.
	altBacking := newMockSparseBackingStore(object.SHA1, Snapshot{Index: rawSparseIdx.Clone(), Present: true}, 0)
	altBacking.indexPath = "alt.index"
	altBacking.validator = EntryValidatorFunc(func(path string, _ object.Mode, _ Stage) error {
		if path == "blocked.txt" || path == "folder/blocked-in-tree.txt" {
			return errors.New("policy blocked")
		}
		return nil
	})
	altWrapped := WrapSparse(altBacking, objStore)
	altSnap, err := altWrapped.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("altWrapped.ReadIndex: %v", err)
	}
	if altSnap.Index.Validator() == nil {
		t.Fatalf("expected altSnap.Index to inherit ValidatorProvider.Validator()")
	}
	if err := altSnap.Index.Set(Entry{Path: "blocked.txt", Mode: object.ModeRegular, ID: id1, Stage: StageMerged}); !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("expected inherited Validator on altSnap.Index to reject blocked.txt, got %v", err)
	}

	// Sparse-directory expansion on ReadIndex and LockIndex enforces ValidatorProvider.Validator().
	blockedSubBuilder := New(object.SHA1)
	_ = blockedSubBuilder.Set(Entry{Path: "blocked-in-tree.txt", Mode: object.ModeRegular, ID: id2, Stage: StageMerged})
	blockedSubTree, err := blockedSubBuilder.BuildTree(ctx, objStore)
	if err != nil {
		t.Fatalf("BuildTree(blockedSubTree): %v", err)
	}
	blockedSparseIdx, err := NewFromOrderedEntries(object.SHA1, 3, []Entry{
		{Path: "folder/", Mode: object.ModeDir, ID: blockedSubTree.ID(), Stage: StageMerged, Flags: Flags{SkipWorktree: true}},
	}, true, nil)
	if err != nil {
		t.Fatalf("NewFromOrderedEntries(blockedSparseIdx): %v", err)
	}
	altBacking.snap = Snapshot{Index: blockedSparseIdx, Present: true}
	if _, err := altWrapped.ReadIndex(ctx); !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("expected ErrInvalidEntry on ReadIndex expanding policy-blocked tree entry, got %v", err)
	}
	if _, err := altWrapped.LockIndex(ctx, 0); !errors.Is(err, ErrInvalidEntry) || altBacking.locked {
		t.Fatalf("expected ErrInvalidEntry and rolled-back lock on LockIndex expanding policy-blocked tree entry, got %v (locked=%v)", err, altBacking.locked)
	}
	altBacking.snap = Snapshot{Index: rawSparseIdx.Clone(), Present: true}
	altBacking.lockCalls = 0

	blockedNext := New(object.SHA1)
	_ = blockedNext.Set(Entry{Path: "blocked.txt", Mode: object.ModeRegular, ID: id1, Stage: StageMerged})

	// Even when the underlying lock is already held, ReplaceIndex validates next BEFORE LockIndex.
	altBacking.locked = true
	if _, err := altWrapped.ReplaceIndex(ctx, altSnap, blockedNext); !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("expected ErrInvalidEntry before lock acquisition, got %v", err)
	}
	if altBacking.lockCalls != 0 {
		t.Fatalf("expected 0 lock calls on policy-invalid ReplaceIndex, got %d", altBacking.lockCalls)
	}
	altBacking.locked = false

	// Optimistic mismatch uses IndexPath() ("alt.index") rather than hardcoded "index".
	var ire *ReplacedError
	if _, err := altWrapped.ReplaceIndex(ctx, Snapshot{Index: New(object.SHA1), Present: false}, nextIdx); !errors.As(err, &ire) || ire.Path != "alt.index" {
		t.Fatalf("expected ReplacedError{Path: \"alt.index\"}, got %+v (%v)", ire, err)
	}

	// Corrupt sparse entry uses IndexPath() ("alt.index") on ReadIndex and LockIndex.
	altBacking.snap = Snapshot{Index: malformedIdx.Clone(), Present: true}
	ce = nil
	if _, err := altWrapped.ReadIndex(ctx); !errors.As(err, &ce) || ce.File != "alt.index" {
		t.Fatalf("expected CorruptError{File: \"alt.index\"} on ReadIndex, got %+v (%v)", ce, err)
	}
	ce = nil
	if _, err := altWrapped.LockIndex(ctx, 0); !errors.As(err, &ce) || ce.File != "alt.index" || altBacking.locked {
		t.Fatalf("expected CorruptError{File: \"alt.index\"} on LockIndex, got %+v (%v)", ce, err)
	}

	// Rollback failure combined with LockIndex / ReplaceIndex failure preserves causes and ErrStorageFailure.
	rbBoom := errors.New("rollback unlink failed")
	rbWrappedErr := &StorageFailureError{Path: "alt.index.lock", Op: "rollback", Err: rbBoom}
	cancelLockCtx, cancelLock := context.WithCancel(ctx)
	cancelOnRead := &mockSparseBackingStore{
		format:      object.SHA1,
		indexPath:   "alt.index",
		snap:        Snapshot{Index: rawSparseIdx.Clone(), Present: true},
		rollbackErr: rbWrappedErr,
		afterLock: func() {
			cancelLock()
		},
	}
	gotLockRbStore := WrapSparse(cancelOnRead, objStore)
	_, lockRbErr := gotLockRbStore.LockIndex(cancelLockCtx, 0)
	if !errors.Is(lockRbErr, ErrStorageFailure) || !errors.Is(lockRbErr, context.Canceled) || !errors.Is(lockRbErr, rbBoom) {
		t.Fatalf("expected ErrStorageFailure joining context.Canceled and rbBoom on LockIndex, got %v", lockRbErr)
	}

	commitBoom := errors.New("commit write failed")
	replaceFailBacking := newMockSparseBackingStore(object.SHA1, Snapshot{Index: New(object.SHA1), Present: false}, 0)
	replaceFailBacking.indexPath = "alt.index"
	replaceFailBacking.commitErr = &StorageFailureError{Path: "alt.index", Op: "write", Err: commitBoom}
	replaceFailBacking.rollbackErr = rbWrappedErr
	replaceFailWrapped := WrapSparse(replaceFailBacking, objStore)
	_, repRbErr := replaceFailWrapped.ReplaceIndex(ctx, Snapshot{Index: New(object.SHA1), Present: false}, nextIdx)
	if !errors.Is(repRbErr, ErrStorageFailure) || !errors.Is(repRbErr, commitBoom) || !errors.Is(repRbErr, rbBoom) {
		t.Fatalf("expected ErrStorageFailure joining commitBoom and rbBoom on ReplaceIndex, got %v", repRbErr)
	}

	// Property test: WrapSparse over randomly collapsed sparse-dir indexes matches expanded state.
	rapid.Check(t, func(rt *rapid.T) {
		memObjs := newMemObjectStore(object.SHA1)
		nCone := rapid.IntRange(0, 4).Draw(rt, "nCone")
		nSparse := rapid.IntRange(1, 4).Draw(rt, "nSparse")

		subIdx := New(object.SHA1)
		wantExpanded := New(object.SHA1)
		_ = wantExpanded.SetVersion(3)

		for i := range nCone {
			p := fmt.Sprintf("cone/f%d.txt", i)
			_ = wantExpanded.Set(Entry{Path: p, Mode: object.ModeRegular, ID: id1, Stage: StageMerged})
		}
		for i := range nSparse {
			rel := fmt.Sprintf("sub%d/leaf.txt", i)
			_ = subIdx.Set(Entry{Path: rel, Mode: object.ModeRegular, ID: id2, Stage: StageMerged})
			_ = wantExpanded.Set(Entry{
				Path:  "sparse/" + rel,
				Mode:  object.ModeRegular,
				ID:    id2,
				Stage: StageMerged,
				Flags: Flags{SkipWorktree: true},
			})
		}
		treeObj, bErr := subIdx.BuildTree(ctx, memObjs)
		if bErr != nil {
			rt.Fatalf("BuildTree: %v", bErr)
		}

		collapsed := New(object.SHA1)
		_ = collapsed.SetVersion(3)
		for i := range nCone {
			p := fmt.Sprintf("cone/f%d.txt", i)
			_ = collapsed.Set(Entry{Path: p, Mode: object.ModeRegular, ID: id1, Stage: StageMerged})
		}
		if _, sErr := collapsed.SetWithOptions(Entry{
			Path:  "sparse/",
			Mode:  object.ModeDir,
			ID:    treeObj.ID(),
			Stage: StageMerged,
			Flags: Flags{SkipWorktree: true},
		}, SetOptions{AllowSparseDir: true}); sErr != nil {
			rt.Fatalf("SetWithOptions(sparse/): %v", sErr)
		}

		st := WrapSparse(newMockSparseBackingStore(object.SHA1, Snapshot{Index: collapsed, Present: true}, 0), memObjs)
		snap, rErr := st.ReadIndex(ctx)
		if rErr != nil {
			rt.Fatalf("ReadIndex: %v", rErr)
		}
		if !snap.Index.EqualValue(wantExpanded) {
			rt.Fatalf("expanded %+v != want %+v", snap.Index.Entries(), wantExpanded.Entries())
		}

		updated := snap.Index.Clone()
		_ = updated.Set(Entry{Path: "cone/new.txt", Mode: object.ModeExecutable, ID: id3, Stage: StageMerged})
		afterSnap, wErr := st.ReplaceIndex(ctx, snap, updated)
		if wErr != nil {
			rt.Fatalf("ReplaceIndex: %v", wErr)
		}
		if !afterSnap.Index.EqualLogical(updated) {
			rt.Fatalf("after ReplaceIndex: %+v != %+v", afterSnap.Index.Entries(), updated.Entries())
		}
	})
}

func TestWrapSparseUnwrapGuardNilContextAndSetValidatorNormalization(t *testing.T) {
	t.Parallel()

	id1 := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	idx := New(object.SHA1)
	idx.SetValidator(EntryValidatorFunc(nil))
	if idx.Validator() != nil {
		t.Fatalf("SetValidator(EntryValidatorFunc(nil)) left non-nil Validator(): %#v", idx.Validator())
	}

	backing := newMockSparseBackingStore(object.SHA1, Snapshot{Index: idx, Present: true}, 0)
	backing.indexPath = "custom-index"
	sp := WrapSparse(backing, newMemObjectStore(object.SHA1))

	if _, ok := UnwrapAs[interface {
		Replacer
		PathProvider
	}](sp); ok {
		t.Fatal("composite Replacer+PathProvider unwrap must be blocked beneath WrapSparse")
	}
	if _, ok := UnwrapAs[interface {
		Reader
		PathProvider
	}](sp); ok {
		t.Fatal("composite Reader+PathProvider unwrap must be blocked beneath WrapSparse")
	}
	if pp, ok := UnwrapAs[PathProvider](sp); !ok || pp.IndexPath() != "custom-index" {
		t.Fatalf("UnwrapAs[PathProvider] = (%v, %v), want custom-index", pp, ok)
	}
	valSp := WrapValidator(sp, EntryValidatorFunc(func(string, object.Mode, Stage) error { return nil }))
	if _, ok := UnwrapAs[*mockSparseBackingStore](valSp); ok {
		t.Fatal("UnwrapAs[*mockSparseBackingStore] must be blocked beneath WrapValidator(WrapSparse(...))")
	}

	var nilCtx context.Context
	for _, fn := range []func(){
		func() { _ = ExpandSparse(nilCtx, idx, nil) },
		func() { _, _ = sp.ReadIndex(nilCtx) },
		func() { _, _ = sp.LockIndex(nilCtx, 0) },
		func() { _, _ = sp.ReplaceIndex(nilCtx, Snapshot{}, idx) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("expected misuse panic on nil context.Context")
				}
			}()
			fn()
		}()
	}
	lease, err := sp.LockIndex(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lease.Rollback() }()
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected misuse panic on sparseLease.Commit(nil, ...)")
			}
		}()
		_, _ = lease.Commit(nilCtx, idx)
	}()
	_ = id1
}
