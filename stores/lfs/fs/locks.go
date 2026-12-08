package lfsfs

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
)

const locksStateRelPath = "locks/state.json"

// LockOptions configures [OpenLockTree] and [OpenLockStore] using plain scalar
// fields paired with [DefaultLockOptions].
type LockOptions struct {
	LockTimeout   time.Duration
	UnboundedWait bool
	CreateRoot    bool
	SharedPerm    fsio.SharedPerm
}

// DefaultLockOptions returns standard [LockOptions] with a 2s lock timeout and
// `CreateRoot: true`.
func DefaultLockOptions() LockOptions {
	return LockOptions{
		LockTimeout: DefaultLockTimeout,
		CreateRoot:  true,
	}
}

func validateLockOptions(opts LockOptions) error {
	if !opts.UnboundedWait && opts.LockTimeout < 0 {
		return &lfs.InvalidOptionsError{
			Op:     "open-fs-locks",
			Option: "LockTimeout",
			Reason: "LockTimeout must be non-negative unless UnboundedWait is true",
		}
	}
	return nil
}

type persistedLockRecord struct {
	ID        string `json:"id"`
	Path      string `json:"path"`
	LockedAt  string `json:"locked_at"`
	OwnerID   string `json:"owner_id"`
	OwnerName string `json:"owner_name,omitempty"`
}

type persistedRepoLocks struct {
	NextID uint64                `json:"next_id"`
	Seq    uint64                `json:"seq"`
	Locks  []persistedLockRecord `json:"locks,omitempty"`
}

type persistedLockState struct {
	Repos map[string]persistedRepoLocks `json:"repos,omitempty"`
}

// LockStore is a confined directory-backed [lfs.LockStore] over [filetree.Tree]
// and [lockfile].
type LockStore struct {
	tree     filetree.Tree
	ownsTree bool
	opts     LockOptions

	rwMu      sync.RWMutex
	snapMu    sync.Mutex
	closed    bool
	snapshots map[lfs.RepositoryID]map[string][]lfs.Lock
}

var _ lfs.LockStore = (*LockStore)(nil)

// OpenLockTree opens a [*LockStore] over `tree` without taking ownership of
// `tree.Close()`.
func OpenLockTree(ctx context.Context, tree filetree.Tree, opts LockOptions) (*LockStore, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in OpenLockTree is misuse")
	}
	if tree == nil {
		return nil, &lfs.InvalidOptionsError{
			Op:     "open-fs-locks",
			Option: "Tree",
			Reason: "nil filetree.Tree",
		}
	}
	if err := validateLockOptions(opts); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &LockStore{
		tree:      tree,
		opts:      opts,
		snapshots: make(map[lfs.RepositoryID]map[string][]lfs.Lock),
	}, nil
}

// OpenLockStore opens an OS directory [*LockStore] rooted at `rootDir` via
// [filetree.OpenOS].
func OpenLockStore(ctx context.Context, rootDir string, opts LockOptions) (*LockStore, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in OpenLockStore is misuse")
	}
	if err := validateLockOptions(opts); err != nil {
		return nil, err
	}
	if rootDir == "" || strings.ContainsRune(rootDir, '\x00') {
		return nil, &lfs.InvalidOptionsError{
			Op:     "open-fs-locks",
			Option: "RootDir",
			Reason: "lock store root directory path is empty or contains NUL",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, &lfs.InvalidOptionsError{
			Op:     "open-fs-locks",
			Option: "RootDir",
			Reason: "cannot resolve lock store root path",
			Cause:  err,
		}
	}
	tr, err := filetree.OpenOS(absRoot, filetree.OSOptions{
		CreateRoot: opts.CreateRoot,
		Perm:       opts.SharedPerm,
	})
	if err != nil {
		return nil, translateLockError("open-fs-locks", "", "", "", err)
	}
	ls, err := OpenLockTree(ctx, tr, opts)
	if err != nil {
		_ = tr.Close()
		return nil, err
	}
	ls.ownsTree = true
	return ls, nil
}

// Close closes the underlying [filetree.Tree] if owned by s.
func (s *LockStore) Close() error {
	if s == nil {
		return nil
	}
	s.rwMu.Lock()
	if s.closed {
		s.rwMu.Unlock()
		return nil
	}
	s.closed = true
	owns := s.ownsTree
	tr := s.tree
	s.rwMu.Unlock()
	if owns && tr != nil {
		return tr.Close()
	}
	return nil
}

func (s *LockStore) checkReady(op string) error {
	if s == nil || s.tree == nil {
		return &lfs.InvalidOptionsError{Op: op, Option: "Store", Reason: "nil lfsfs.LockStore"}
	}
	s.rwMu.RLock()
	closed := s.closed
	s.rwMu.RUnlock()
	if closed {
		return &filetree.StorageFailureError{Op: op, Err: os.ErrClosed}
	}
	return nil
}

func translateLockError(op string, repo lfs.RepositoryID, lockID lfs.LockID, path string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, filetree.ErrOutcomeUnknown) || errors.Is(err, lockfile.ErrOutcomeUnknown) {
		return &lfs.OutcomeUnknownError{
			Op:     op,
			Repo:   repo,
			LockID: lockID,
			Path:   path,
			Reason: err.Error(),
			Cause:  err,
		}
	}
	return err
}

func (s *LockStore) acquireConfinedLock(ctx context.Context, op string, repo lfs.RepositoryID, lockID lfs.LockID, path string) (func() error, error) {
	relFn, err := acquireConfinedTreeLock(
		ctx,
		s.tree,
		"locks/state.lock",
		effectiveWait(s.opts.LockTimeout, s.opts.UnboundedWait),
	)
	if err != nil {
		return nil, translateLockError(op, repo, lockID, path, err)
	}
	return relFn, nil
}

func (s *LockStore) loadStateUnlocked(ctx context.Context) (persistedLockState, error) {
	raw, err := s.tree.ReadFile(ctx, locksStateRelPath)
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return persistedLockState{Repos: make(map[string]persistedRepoLocks)}, nil
		}
		return persistedLockState{}, translateLockError("read-locks", "", "", "", err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return persistedLockState{Repos: make(map[string]persistedRepoLocks)}, nil
	}
	var st persistedLockState
	if err := json.Unmarshal(raw, &st); err != nil {
		return persistedLockState{}, &lfs.PayloadCorruptError{
			Op:     "read-locks",
			Reason: "corrupt LFS lock state file",
			Cause:  err,
		}
	}
	if st.Repos == nil {
		st.Repos = make(map[string]persistedRepoLocks)
	}
	return st, nil
}

func (s *LockStore) saveStateUnlocked(ctx context.Context, op string, repo lfs.RepositoryID, lockID lfs.LockID, path string, st persistedLockState) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if err := s.tree.PublishFile(ctx, locksStateRelPath, raw, filetree.WriteOptions{
		CreateParents: true,
	}); err != nil {
		return translateLockError(op, repo, lockID, path, err)
	}
	return nil
}

func decodeRepoLocks(repo lfs.RepositoryID, rl persistedRepoLocks) []lfs.Lock {
	if len(rl.Locks) == 0 {
		return nil
	}
	out := make([]lfs.Lock, 0, len(rl.Locks))
	for _, r := range rl.Locks {
		ts, _ := time.Parse(time.RFC3339Nano, r.LockedAt)
		out = append(out, lfs.Lock{
			ID:        lfs.NewLockID(r.ID),
			Repo:      repo,
			Path:      r.Path,
			LockedAt:  ts,
			OwnerID:   lfs.NewPrincipalID(r.OwnerID),
			OwnerName: r.OwnerName,
		})
	}
	slices.SortFunc(out, func(a, b lfs.Lock) int {
		if c := cmp.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		return cmp.Compare(string(a.ID), string(b.ID))
	})
	return out
}

// CreateLock atomically creates a lock for `(req.Repo, req.Path)` under
// cross-process lockfile protection.
func (s *LockStore) CreateLock(ctx context.Context, req lfs.LockCreateRequest) (lfs.Lock, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in LockStore.CreateLock is misuse")
	}
	if err := s.checkReady("lock-create"); err != nil {
		return lfs.Lock{}, err
	}
	if req.Repo.IsZero() {
		return lfs.Lock{}, &lfs.InvalidOptionsError{Op: "lock-create", Option: "Repo", Reason: "repository identity is required"}
	}
	if req.OwnerID.IsZero() {
		return lfs.Lock{}, &lfs.InvalidOptionsError{Op: "lock-create", Option: "OwnerID", Reason: "owner principal identity is required"}
	}
	if err := lfs.ValidateLockPath(req.Path); err != nil {
		return lfs.Lock{}, err
	}
	if err := ctx.Err(); err != nil {
		return lfs.Lock{}, err
	}

	s.rwMu.Lock()
	defer s.rwMu.Unlock()

	relLock, err := s.acquireConfinedLock(ctx, "lock-create", req.Repo, "", req.Path)
	if err != nil {
		return lfs.Lock{}, err
	}
	defer func() { _ = relLock() }()

	st, err := s.loadStateUnlocked(ctx)
	if err != nil {
		return lfs.Lock{}, err
	}
	repoKey := req.Repo.String()
	rl := st.Repos[repoKey]
	for _, existingRec := range rl.Locks {
		if existingRec.Path == req.Path {
			ts, _ := time.Parse(time.RFC3339Nano, existingRec.LockedAt)
			existing := lfs.Lock{
				ID:        lfs.NewLockID(existingRec.ID),
				Repo:      req.Repo,
				Path:      existingRec.Path,
				LockedAt:  ts,
				OwnerID:   lfs.NewPrincipalID(existingRec.OwnerID),
				OwnerName: existingRec.OwnerName,
			}
			return lfs.Lock{}, &lfs.LockHeldError{
				Op:          "create",
				Repo:        req.Repo,
				Path:        req.Path,
				LockID:      existing.ID,
				Existing:    existing,
				HasExisting: true,
				Reason:      "lock already exists for path",
			}
		}
	}

	rl.NextID++
	rl.Seq++
	ts := req.LockedAt
	if ts.IsZero() {
		ts = time.Unix(0, 0).UTC()
	} else {
		ts = ts.UTC()
	}
	idStr := strconv.FormatUint(rl.NextID, 10)
	rl.Locks = append(rl.Locks, persistedLockRecord{
		ID:        idStr,
		Path:      req.Path,
		LockedAt:  ts.Format(time.RFC3339Nano),
		OwnerID:   req.OwnerID.String(),
		OwnerName: req.OwnerName,
	})
	st.Repos[repoKey] = rl
	if err := s.saveStateUnlocked(ctx, "lock-create", req.Repo, lfs.NewLockID(idStr), req.Path, st); err != nil {
		return lfs.Lock{}, err
	}
	return lfs.Lock{
		ID:        lfs.NewLockID(idStr),
		Repo:      req.Repo,
		Path:      req.Path,
		LockedAt:  ts,
		OwnerID:   req.OwnerID,
		OwnerName: req.OwnerName,
	}, nil
}

// Unlock atomically removes `req.LockID` from `req.Repo` under cross-process
// lockfile protection.
func (s *LockStore) Unlock(ctx context.Context, req lfs.LockUnlockRequest) (lfs.Lock, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in LockStore.Unlock is misuse")
	}
	if err := s.checkReady("lock-unlock"); err != nil {
		return lfs.Lock{}, err
	}
	if req.Repo.IsZero() {
		return lfs.Lock{}, &lfs.InvalidOptionsError{Op: "lock-unlock", Option: "Repo", Reason: "repository identity is required"}
	}
	if req.LockID.IsZero() {
		return lfs.Lock{}, &lfs.InvalidOptionsError{Op: "lock-unlock", Option: "LockID", Reason: "lock ID is required"}
	}
	if !req.Force && req.PrincipalID.IsZero() {
		return lfs.Lock{}, &lfs.InvalidOptionsError{Op: "lock-unlock", Option: "PrincipalID", Reason: "principal identity is required for non-force unlock"}
	}
	if err := ctx.Err(); err != nil {
		return lfs.Lock{}, err
	}

	s.rwMu.Lock()
	defer s.rwMu.Unlock()

	relLock, err := s.acquireConfinedLock(ctx, "lock-unlock", req.Repo, req.LockID, "")
	if err != nil {
		return lfs.Lock{}, err
	}
	defer func() { _ = relLock() }()

	st, err := s.loadStateUnlocked(ctx)
	if err != nil {
		return lfs.Lock{}, err
	}
	repoKey := req.Repo.String()
	rl, ok := st.Repos[repoKey]
	if !ok {
		return lfs.Lock{}, &lfs.LockNotFoundError{Op: "unlock", Repo: req.Repo, LockID: req.LockID}
	}

	foundIdx := -1
	var existing lfs.Lock
	for i, rec := range rl.Locks {
		if rec.ID == req.LockID.String() {
			foundIdx = i
			ts, _ := time.Parse(time.RFC3339Nano, rec.LockedAt)
			existing = lfs.Lock{
				ID:        lfs.NewLockID(rec.ID),
				Repo:      req.Repo,
				Path:      rec.Path,
				LockedAt:  ts,
				OwnerID:   lfs.NewPrincipalID(rec.OwnerID),
				OwnerName: rec.OwnerName,
			}
			break
		}
	}
	if foundIdx < 0 {
		return lfs.Lock{}, &lfs.LockNotFoundError{Op: "unlock", Repo: req.Repo, LockID: req.LockID}
	}
	if !req.Force && existing.OwnerID != req.PrincipalID {
		return lfs.Lock{}, &lfs.LockHeldError{
			Op:          "unlock",
			Repo:        req.Repo,
			Path:        existing.Path,
			LockID:      existing.ID,
			Existing:    existing,
			HasExisting: true,
			Reason:      "lock is owned by another principal",
		}
	}

	rl.Locks = slices.Delete(rl.Locks, foundIdx, foundIdx+1)
	rl.Seq++
	st.Repos[repoKey] = rl
	if err := s.saveStateUnlocked(ctx, "lock-unlock", req.Repo, existing.ID, existing.Path, st); err != nil {
		return lfs.Lock{}, err
	}
	return existing, nil
}

func evictOldestFSLockSnapshot(snapshots map[string][]lfs.Lock) {
	var oldestKey string
	var oldestSeq uint64 = math.MaxUint64
	for k := range snapshots {
		numStr, ok := strings.CutPrefix(k, "snap-")
		if !ok {
			if oldestKey == "" {
				oldestKey = k
			}
			continue
		}
		seq, err := strconv.ParseUint(numStr, 10, 64)
		if err != nil {
			if oldestKey == "" {
				oldestKey = k
			}
			continue
		}
		if seq < oldestSeq {
			oldestSeq = seq
			oldestKey = k
		}
	}
	if oldestKey != "" {
		delete(snapshots, oldestKey)
	}
}

func (s *LockStore) captureOrLookupSnapshot(ctx context.Context, repo lfs.RepositoryID, wantSnap string) (string, []lfs.Lock, error) {
	s.rwMu.RLock()
	defer s.rwMu.RUnlock()

	s.snapMu.Lock()
	if wantSnap != "" {
		if rm := s.snapshots[repo]; rm != nil {
			if cached, ok := rm[wantSnap]; ok {
				s.snapMu.Unlock()
				return wantSnap, slices.Clone(cached), nil
			}
		}
	}
	s.snapMu.Unlock()

	st, err := s.loadStateUnlocked(ctx)
	if err != nil {
		return "", nil, err
	}
	rl, ok := st.Repos[repo.String()]
	curSnapID := "empty-0"
	var curLocks []lfs.Lock
	if ok && (rl.Seq > 0 || len(rl.Locks) > 0) {
		curSnapID = fmt.Sprintf("snap-%d", rl.Seq)
		curLocks = decodeRepoLocks(repo, rl)
	}
	if wantSnap != "" && wantSnap != curSnapID {
		return "", nil, &lfs.InvalidOptionsError{
			Op:     "lock-list",
			Option: "Cursor",
			Repo:   repo,
			Reason: "unknown or expired lock snapshot cursor",
		}
	}

	s.snapMu.Lock()
	rm := s.snapshots[repo]
	if rm == nil {
		rm = make(map[string][]lfs.Lock)
		s.snapshots[repo] = rm
	}
	if _, already := rm[curSnapID]; !already && len(rm) >= 64 {
		rm = maps.Clone(rm)
		evictOldestFSLockSnapshot(rm)
		s.snapshots[repo] = rm
	}
	rm[curSnapID] = slices.Clone(curLocks)
	s.snapMu.Unlock()

	return curSnapID, curLocks, nil
}

// SnapshotLocks returns an immutable [lfs.LockSnapshot] for `repo`.
func (s *LockStore) SnapshotLocks(ctx context.Context, repo lfs.RepositoryID) (lfs.LockSnapshot, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in LockStore.SnapshotLocks is misuse")
	}
	if err := s.checkReady("lock-snapshot"); err != nil {
		return lfs.LockSnapshot{}, err
	}
	if repo.IsZero() {
		return lfs.LockSnapshot{}, &lfs.InvalidOptionsError{Op: "lock-snapshot", Option: "Repo", Reason: "repository identity is required"}
	}
	if err := ctx.Err(); err != nil {
		return lfs.LockSnapshot{}, err
	}
	snapID, locks, err := s.captureOrLookupSnapshot(ctx, repo, "")
	if err != nil {
		return lfs.LockSnapshot{}, err
	}
	return lfs.LockSnapshot{ID: snapID, Repo: repo, Locks: locks}, nil
}

// SnapshotLocksGuarded captures an immutable [lfs.LockSnapshot] while holding
// both in-process and cross-process lock-mutation exclusion until the returned
// [lfs.LockGuardReleaseFunc] is called.
func (s *LockStore) SnapshotLocksGuarded(ctx context.Context, repo lfs.RepositoryID) (lfs.LockSnapshot, lfs.LockGuardReleaseFunc, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in LockStore.SnapshotLocksGuarded is misuse")
	}
	if err := s.checkReady("lock-snapshot"); err != nil {
		return lfs.LockSnapshot{}, nil, err
	}
	if repo.IsZero() {
		return lfs.LockSnapshot{}, nil, &lfs.InvalidOptionsError{Op: "lock-snapshot", Option: "Repo", Reason: "repository identity is required"}
	}
	if err := ctx.Err(); err != nil {
		return lfs.LockSnapshot{}, nil, err
	}

	s.rwMu.RLock()
	relLock, err := s.acquireConfinedLock(ctx, "lock-snapshot", repo, "", "")
	if err != nil {
		s.rwMu.RUnlock()
		return lfs.LockSnapshot{}, nil, err
	}

	st, lErr := s.loadStateUnlocked(ctx)
	if lErr != nil {
		_ = relLock()
		s.rwMu.RUnlock()
		return lfs.LockSnapshot{}, nil, lErr
	}
	rl, ok := st.Repos[repo.String()]
	snapID := "empty-0"
	var locks []lfs.Lock
	if ok && (rl.Seq > 0 || len(rl.Locks) > 0) {
		snapID = fmt.Sprintf("snap-%d", rl.Seq)
		locks = decodeRepoLocks(repo, rl)
	}

	var once sync.Once
	release := lfs.LockGuardReleaseFunc(func() error {
		var rErr error
		once.Do(func() {
			rErr = relLock()
			s.rwMu.RUnlock()
		})
		return rErr
	})
	return lfs.LockSnapshot{ID: snapID, Repo: repo, Locks: locks}, release, nil
}

// ListLocks lists locks from an immutable snapshot with optional exact path/id
// filters and cursor-bound pagination.
func (s *LockStore) ListLocks(ctx context.Context, req lfs.LockListRequest) (lfs.LockListPage, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in LockStore.ListLocks is misuse")
	}
	if err := s.checkReady("lock-list"); err != nil {
		return lfs.LockListPage{}, err
	}
	if req.Repo.IsZero() {
		return lfs.LockListPage{}, &lfs.InvalidOptionsError{Op: "lock-list", Option: "Repo", Reason: "repository identity is required"}
	}
	if req.Limit < 0 {
		return lfs.LockListPage{}, &lfs.InvalidOptionsError{Op: "lock-list", Option: "Limit", Reason: "Limit must be non-negative"}
	}
	if req.Path != "" {
		if err := lfs.ValidateLockPath(req.Path); err != nil {
			return lfs.LockListPage{}, err
		}
	}
	var wantSnap string
	if req.Cursor != "" {
		snapID, _, cErr := lfs.DecodeLockCursor(req.Cursor, req.Repo, req.Path, req.LockID)
		if cErr != nil {
			return lfs.LockListPage{}, cErr
		}
		wantSnap = snapID
	}
	if err := ctx.Err(); err != nil {
		return lfs.LockListPage{}, err
	}

	snapID, all, err := s.captureOrLookupSnapshot(ctx, req.Repo, wantSnap)
	if err != nil {
		return lfs.LockListPage{}, err
	}
	page, nextCur, err := lfs.PaginateLocks(req.Repo, req.Path, req.LockID, req.Cursor, req.Limit, snapID, all)
	if err != nil {
		return lfs.LockListPage{}, err
	}
	return lfs.LockListPage{Locks: page, NextCursor: nextCur, SnapshotID: snapID}, nil
}

// VerifyLocks partitions locks from an immutable snapshot into `Ours` and
// `Theirs` by comparing stable [lfs.PrincipalID] values.
func (s *LockStore) VerifyLocks(ctx context.Context, req lfs.LockVerifyRequest) (lfs.LockVerifyPage, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in LockStore.VerifyLocks is misuse")
	}
	if err := s.checkReady("lock-verify"); err != nil {
		return lfs.LockVerifyPage{}, err
	}
	if req.Repo.IsZero() {
		return lfs.LockVerifyPage{}, &lfs.InvalidOptionsError{Op: "lock-verify", Option: "Repo", Reason: "repository identity is required"}
	}
	if req.Limit < 0 {
		return lfs.LockVerifyPage{}, &lfs.InvalidOptionsError{Op: "lock-verify", Option: "Limit", Reason: "Limit must be non-negative"}
	}
	var wantSnap string
	if req.Cursor != "" {
		snapID, _, cErr := lfs.DecodeLockCursor(req.Cursor, req.Repo, "", "")
		if cErr != nil {
			return lfs.LockVerifyPage{}, cErr
		}
		wantSnap = snapID
	}
	if err := ctx.Err(); err != nil {
		return lfs.LockVerifyPage{}, err
	}

	snapID, all, err := s.captureOrLookupSnapshot(ctx, req.Repo, wantSnap)
	if err != nil {
		return lfs.LockVerifyPage{}, err
	}
	page, nextCur, err := lfs.PaginateLocks(req.Repo, "", "", req.Cursor, req.Limit, snapID, all)
	if err != nil {
		return lfs.LockVerifyPage{}, err
	}
	ours := make([]lfs.Lock, 0)
	theirs := make([]lfs.Lock, 0)
	for _, lk := range page {
		if !req.PrincipalID.IsZero() && lk.OwnerID == req.PrincipalID {
			ours = append(ours, lk)
		} else {
			theirs = append(theirs, lk)
		}
	}
	return lfs.LockVerifyPage{
		Ours:       ours,
		Theirs:     theirs,
		NextCursor: nextCur,
		SnapshotID: snapID,
	}, nil
}
