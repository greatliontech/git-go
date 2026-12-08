package lfsmem

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/lfs"
)

type memRepoLockState struct {
	nextID    uint64
	byID      map[lfs.LockID]lfs.Lock
	byPath    map[string]lfs.LockID
	seq       uint64
	snapshots map[string][]lfs.Lock
}

// LockStore is an in-memory atomic [lfs.LockStore] retaining immutable
// snapshots for active pagination cursors and guarded push verdicts.
type LockStore struct {
	mu    sync.RWMutex
	snapM sync.Mutex
	repos map[lfs.RepositoryID]*memRepoLockState
}

var _ lfs.LockStore = (*LockStore)(nil)

// NewLockStore constructs an empty in-memory [*LockStore].
func NewLockStore() *LockStore {
	return &LockStore{
		repos: make(map[lfs.RepositoryID]*memRepoLockState),
	}
}

func (s *LockStore) ensureRepoLocked(repo lfs.RepositoryID) *memRepoLockState {
	st, ok := s.repos[repo]
	if !ok {
		st = &memRepoLockState{
			byID:      make(map[lfs.LockID]lfs.Lock),
			byPath:    make(map[string]lfs.LockID),
			snapshots: make(map[string][]lfs.Lock),
		}
		s.repos[repo] = st
	}
	return st
}

func sortedLocksSlice(byID map[lfs.LockID]lfs.Lock) []lfs.Lock {
	if len(byID) == 0 {
		return nil
	}
	out := make([]lfs.Lock, 0, len(byID))
	for _, lk := range byID {
		out = append(out, lk)
	}
	slices.SortFunc(out, func(a, b lfs.Lock) int {
		if c := cmp.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		return cmp.Compare(string(a.ID), string(b.ID))
	})
	return out
}

func evictOldestLockSnapshot(snapshots map[string][]lfs.Lock) {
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

// CreateLock atomically creates a lock for `(req.Repo, req.Path)` when none
// exists, failing with [*lfs.LockHeldError] carrying the existing lock
// otherwise (including same-owner retries).
func (s *LockStore) CreateLock(ctx context.Context, req lfs.LockCreateRequest) (lfs.Lock, error) {
	if ctx == nil {
		panic("lfsmem: nil context.Context in LockStore.CreateLock is misuse")
	}
	if s == nil {
		return lfs.Lock{}, &lfs.InvalidOptionsError{Op: "lock-create", Option: "Store", Reason: "nil lfsmem.LockStore"}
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

	s.mu.Lock()
	defer s.mu.Unlock()

	st := s.ensureRepoLocked(req.Repo)
	if existingID, exists := st.byPath[req.Path]; exists {
		existing := st.byID[existingID]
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

	st.nextID++
	st.seq++
	ts := req.LockedAt
	if ts.IsZero() {
		ts = time.Unix(0, 0).UTC()
	} else {
		ts = ts.UTC()
	}
	lk := lfs.Lock{
		ID:        lfs.NewLockID(strconv.FormatUint(st.nextID, 10)),
		Repo:      req.Repo,
		Path:      req.Path,
		LockedAt:  ts,
		OwnerID:   req.OwnerID,
		OwnerName: req.OwnerName,
	}
	st.byID[lk.ID] = lk
	st.byPath[lk.Path] = lk.ID
	return lk, nil
}

// Unlock atomically removes `req.LockID` from `req.Repo`, failing with
// [*lfs.LockNotFoundError] when absent or [*lfs.LockHeldError] when owned by
// another principal without `Force: true`.
func (s *LockStore) Unlock(ctx context.Context, req lfs.LockUnlockRequest) (lfs.Lock, error) {
	if ctx == nil {
		panic("lfsmem: nil context.Context in LockStore.Unlock is misuse")
	}
	if s == nil {
		return lfs.Lock{}, &lfs.InvalidOptionsError{Op: "lock-unlock", Option: "Store", Reason: "nil lfsmem.LockStore"}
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

	s.mu.Lock()
	defer s.mu.Unlock()

	st := s.repos[req.Repo]
	if st == nil {
		return lfs.Lock{}, &lfs.LockNotFoundError{Op: "unlock", Repo: req.Repo, LockID: req.LockID}
	}
	existing, ok := st.byID[req.LockID]
	if !ok {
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
	delete(st.byID, existing.ID)
	delete(st.byPath, existing.Path)
	st.seq++
	return existing, nil
}

func (s *LockStore) captureOrLookupSnapshot(repo lfs.RepositoryID, snapID string) (string, []lfs.Lock, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	s.snapM.Lock()
	defer s.snapM.Unlock()

	st := s.repos[repo]
	if snapID != "" {
		if st == nil {
			if snapID == "empty-0" {
				return snapID, nil, nil
			}
			return "", nil, &lfs.InvalidOptionsError{Op: "lock-list", Option: "Cursor", Repo: repo, Reason: "unknown lock snapshot"}
		}
		locks, ok := st.snapshots[snapID]
		if !ok {
			if snapID == "empty-0" && st.seq == 0 && len(st.byID) == 0 {
				return snapID, nil, nil
			}
			return "", nil, &lfs.InvalidOptionsError{Op: "lock-list", Option: "Cursor", Repo: repo, Reason: "unknown lock snapshot"}
		}
		return snapID, slices.Clone(locks), nil
	}

	if st == nil || (len(st.byID) == 0 && st.seq == 0) {
		return "empty-0", nil, nil
	}
	id := fmt.Sprintf("snap-%d", st.seq)
	if _, cached := st.snapshots[id]; !cached {
		if len(st.snapshots) >= 64 {
			st.snapshots = maps.Clone(st.snapshots)
			evictOldestLockSnapshot(st.snapshots)
		}
		st.snapshots[id] = sortedLocksSlice(st.byID)
	}
	return id, slices.Clone(st.snapshots[id]), nil
}

// SnapshotLocks returns an immutable point-in-time [lfs.LockSnapshot] for repo.
func (s *LockStore) SnapshotLocks(ctx context.Context, repo lfs.RepositoryID) (lfs.LockSnapshot, error) {
	if ctx == nil {
		panic("lfsmem: nil context.Context in LockStore.SnapshotLocks is misuse")
	}
	if s == nil {
		return lfs.LockSnapshot{}, &lfs.InvalidOptionsError{Op: "lock-snapshot", Option: "Store", Reason: "nil lfsmem.LockStore"}
	}
	if repo.IsZero() {
		return lfs.LockSnapshot{}, &lfs.InvalidOptionsError{Op: "lock-snapshot", Option: "Repo", Reason: "repository identity is required"}
	}
	if err := ctx.Err(); err != nil {
		return lfs.LockSnapshot{}, err
	}
	snapID, locks, err := s.captureOrLookupSnapshot(repo, "")
	if err != nil {
		return lfs.LockSnapshot{}, err
	}
	return lfs.LockSnapshot{ID: snapID, Repo: repo, Locks: locks}, nil
}

// SnapshotLocksGuarded captures an immutable [lfs.LockSnapshot] for repo while
// holding a read-lock exclusion guard that blocks concurrent lock creations and
// unlocks until the returned [lfs.LockGuardReleaseFunc] is called.
func (s *LockStore) SnapshotLocksGuarded(ctx context.Context, repo lfs.RepositoryID) (lfs.LockSnapshot, lfs.LockGuardReleaseFunc, error) {
	if ctx == nil {
		panic("lfsmem: nil context.Context in LockStore.SnapshotLocksGuarded is misuse")
	}
	if s == nil {
		return lfs.LockSnapshot{}, nil, &lfs.InvalidOptionsError{Op: "lock-snapshot", Option: "Store", Reason: "nil lfsmem.LockStore"}
	}
	if repo.IsZero() {
		return lfs.LockSnapshot{}, nil, &lfs.InvalidOptionsError{Op: "lock-snapshot", Option: "Repo", Reason: "repository identity is required"}
	}
	if err := ctx.Err(); err != nil {
		return lfs.LockSnapshot{}, nil, err
	}

	s.mu.RLock()
	var locks []lfs.Lock
	snapID := "empty-0"
	if st := s.repos[repo]; st != nil {
		snapID = fmt.Sprintf("snap-%d", st.seq)
		locks = sortedLocksSlice(st.byID)
	}
	var once sync.Once
	release := lfs.LockGuardReleaseFunc(func() error {
		once.Do(func() { s.mu.RUnlock() })
		return nil
	})
	return lfs.LockSnapshot{ID: snapID, Repo: repo, Locks: locks}, release, nil
}

// ListLocks lists locks from an immutable snapshot with optional exact path/id
// filters and cursor-bound pagination.
func (s *LockStore) ListLocks(ctx context.Context, req lfs.LockListRequest) (lfs.LockListPage, error) {
	if ctx == nil {
		panic("lfsmem: nil context.Context in LockStore.ListLocks is misuse")
	}
	if s == nil {
		return lfs.LockListPage{}, &lfs.InvalidOptionsError{Op: "lock-list", Option: "Store", Reason: "nil lfsmem.LockStore"}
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

	snapID, all, err := s.captureOrLookupSnapshot(req.Repo, wantSnap)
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
// `Theirs` by comparing stable [lfs.PrincipalID] values rather than display
// names.
func (s *LockStore) VerifyLocks(ctx context.Context, req lfs.LockVerifyRequest) (lfs.LockVerifyPage, error) {
	if ctx == nil {
		panic("lfsmem: nil context.Context in LockStore.VerifyLocks is misuse")
	}
	if s == nil {
		return lfs.LockVerifyPage{}, &lfs.InvalidOptionsError{Op: "lock-verify", Option: "Store", Reason: "nil lfsmem.LockStore"}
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

	snapID, all, err := s.captureOrLookupSnapshot(req.Repo, wantSnap)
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
