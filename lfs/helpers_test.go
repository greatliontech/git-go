package lfs_test

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/object"
)

type tier1CollectionHeldKey struct {
	store *tier1TestPayloadStore
}

// tier1TestPayloadStore is a pure Tier 1 in-memory lfs.PayloadStore used inside
// lfs/*_test.go so Tier 1 tests never import Tier 2 stores/lfs/mem.
type tier1TestPayloadStore struct {
	mu           sync.Mutex
	collectMu    sync.Mutex
	owningRepo   lfs.RepositoryID
	singleRepo   bool
	payloads     map[lfs.PayloadPair][]byte
	avail        map[lfs.RepositoryID]map[lfs.PayloadPair]lfs.AvailabilityRecord
	pendingRoots map[string]lfs.PendingUploadRoot
	leases       map[lfs.RetentionLeaseID]lfs.RetentionLease
	nextSeq      uint64
}

func newTier1TestPayloadStore() *tier1TestPayloadStore {
	return &tier1TestPayloadStore{
		payloads:     make(map[lfs.PayloadPair][]byte),
		avail:        make(map[lfs.RepositoryID]map[lfs.PayloadPair]lfs.AvailabilityRecord),
		pendingRoots: make(map[string]lfs.PendingUploadRoot),
		leases:       make(map[lfs.RetentionLeaseID]lfs.RetentionLease),
	}
}

func newSingleRepoTier1TestPayloadStore(owner lfs.RepositoryID) *tier1TestPayloadStore {
	s := newTier1TestPayloadStore()
	s.owningRepo = owner
	s.singleRepo = true
	return s
}

func (s *tier1TestPayloadStore) OwningRepository() (lfs.RepositoryID, bool) {
	return s.owningRepo, s.singleRepo
}

func (s *tier1TestPayloadStore) HasPayload(ctx context.Context, pair lfs.PayloadPair) (bool, error) {
	if err := pair.ValidateForStorage("has"); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if pair.Size == 0 {
		return true, nil
	}
	s.mu.Lock()
	_, ok := s.payloads[pair]
	s.mu.Unlock()
	return ok, nil
}

func (s *tier1TestPayloadStore) OpenPayload(ctx context.Context, pair lfs.PayloadPair, bounds lfs.IOBounds) (io.ReadCloser, error) {
	if err := pair.ValidateForStorage("get"); err != nil {
		return nil, err
	}
	if err := lfs.CheckKnownSizeAdmission("get", pair.Size, bounds); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if pair.Size == 0 {
		return lfs.NewVerifiedPayloadReader(ctx, "get", pair, bounds, io.NopCloser(bytes.NewReader(nil)))
	}
	s.mu.Lock()
	raw, ok := s.payloads[pair]
	s.mu.Unlock()
	if !ok {
		return nil, &lfs.PayloadMissingError{Op: "get", Pair: pair}
	}
	return lfs.NewVerifiedPayloadReader(ctx, "get", pair, bounds, io.NopCloser(bytes.NewReader(bytes.Clone(raw))))
}

func (s *tier1TestPayloadStore) PutPayload(ctx context.Context, r io.Reader, opts lfs.PutPayloadOptions) (lfs.PutPayloadResult, error) {
	if s.singleRepo && !opts.RecordAvailability {
		return lfs.PutPayloadResult{}, &lfs.InvalidOptionsError{
			Op:     "put",
			Option: "SingleRepository",
			Reason: "single-repository server store rejects local cache writes without authorized upload",
		}
	}
	if opts.RecordAvailability {
		if err := lfs.CheckStoreOwner(s, opts.Repo, "put"); err != nil {
			return lfs.PutPayloadResult{}, err
		}
	}
	var buf bytes.Buffer
	pair, err := lfs.ConsumeAndVerifyInput(ctx, "put", r, opts.Expected, opts.Bounds, &buf)
	if err != nil {
		return lfs.PutPayloadResult{}, err
	}

	if ctx.Value(tier1CollectionHeldKey{store: s}) == nil {
		s.collectMu.Lock()
		defer s.collectMu.Unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	_, existed := s.payloads[pair]
	if pair.Size > 0 && !existed {
		s.payloads[pair] = bytes.Clone(buf.Bytes())
	}
	res := lfs.PutPayloadResult{Pair: pair, AlreadyExisted: existed}
	now := opts.Now
	if now.IsZero() {
		now = time.Unix(1700000000, 0).UTC()
	}
	if opts.RecordAvailability {
		s.recordAvailLocked(opts.Repo, opts.Uploader, pair, now)
		res.AvailabilityRecorded = true
	}
	if opts.RegisterPendingRoot && pair.Size > 0 {
		s.nextSeq++
		rootID := fmt.Sprintf("root-%d", s.nextSeq)
		s.pendingRoots[rootID] = lfs.PendingUploadRoot{
			ID:        rootID,
			Repo:      opts.Repo,
			Pair:      pair,
			CreatedAt: now,
		}
		res.PendingRootID = rootID
	}
	return res, nil
}

func (s *tier1TestPayloadStore) recordAvailLocked(repo lfs.RepositoryID, uploader lfs.PrincipalID, pair lfs.PayloadPair, now time.Time) {
	rm := s.avail[repo]
	if rm == nil {
		rm = make(map[lfs.PayloadPair]lfs.AvailabilityRecord)
		s.avail[repo] = rm
	}
	rec := rm[pair]
	rec.Repo = repo
	rec.Pair = pair
	rec.UpdatedAt = now
	if !uploader.IsZero() && !slices.Contains(rec.Uploaders, uploader) {
		rec.Uploaders = append(rec.Uploaders, uploader)
	}
	rm[pair] = rec
}

func (s *tier1TestPayloadStore) HasAvailability(ctx context.Context, repo lfs.RepositoryID, pair lfs.PayloadPair) (bool, error) {
	if err := lfs.CheckStoreOwner(s, repo, "has-availability"); err != nil {
		return false, err
	}
	if err := pair.ValidateForStorage("has-availability"); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if pair.Size == 0 {
		return true, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.singleRepo {
		_, ok := s.payloads[pair]
		return ok, nil
	}
	_, ok := s.avail[repo][pair]
	return ok, nil
}

func (s *tier1TestPayloadStore) Availability(ctx context.Context, repo lfs.RepositoryID, pair lfs.PayloadPair) (lfs.AvailabilityRecord, bool, error) {
	if err := lfs.CheckStoreOwner(s, repo, "availability"); err != nil {
		return lfs.AvailabilityRecord{}, false, err
	}
	if err := pair.ValidateForStorage("availability"); err != nil {
		return lfs.AvailabilityRecord{}, false, err
	}
	if err := ctx.Err(); err != nil {
		return lfs.AvailabilityRecord{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.avail[repo][pair]
	if !ok {
		return lfs.AvailabilityRecord{}, false, nil
	}
	rec.Uploaders = slices.Clone(rec.Uploaders)
	return rec, true, nil
}

func (s *tier1TestPayloadStore) UploadAvailablePayload(ctx context.Context, repo lfs.RepositoryID, uploader lfs.PrincipalID, r io.Reader, expected lfs.PayloadPair, bounds lfs.IOBounds, now time.Time) (lfs.PutPayloadResult, error) {
	if err := lfs.CheckStoreOwner(s, repo, "upload"); err != nil {
		return lfs.PutPayloadResult{}, err
	}
	if err := expected.ValidateForStorage("upload"); err != nil {
		return lfs.PutPayloadResult{}, err
	}
	return s.PutPayload(ctx, r, lfs.PutPayloadOptions{
		Expected:            expected,
		Bounds:              bounds,
		Repo:                repo,
		Uploader:            uploader,
		RecordAvailability:  true,
		RegisterPendingRoot: true,
		Now:                 now,
	})
}

func (s *tier1TestPayloadStore) isProtectedLocked(pair lfs.PayloadPair, opts lfs.DeletePayloadOptions) bool {
	for _, lease := range s.leases {
		if slices.Contains(lease.Pairs, pair) {
			return true
		}
	}
	for _, root := range s.pendingRoots {
		if root.Pair == pair {
			if opts.GraceCutoff.IsZero() || !root.CreatedAt.Before(opts.GraceCutoff) {
				return true
			}
		}
	}
	return false
}

func (s *tier1TestPayloadStore) DeletePayload(ctx context.Context, pair lfs.PayloadPair, opts lfs.DeletePayloadOptions) (lfs.DeletePayloadResult, error) {
	if err := pair.ValidateForStorage("delete"); err != nil {
		return lfs.DeletePayloadResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return lfs.DeletePayloadResult{}, err
	}
	if ctx.Value(tier1CollectionHeldKey{store: s}) == nil {
		s.collectMu.Lock()
		defer s.collectMu.Unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deleteLocked(pair, opts), nil
}

func (s *tier1TestPayloadStore) deleteLocked(pair lfs.PayloadPair, opts lfs.DeletePayloadOptions) lfs.DeletePayloadResult {
	if _, ok := s.payloads[pair]; !ok {
		return lfs.DeletePayloadResult{Pair: pair, Outcome: lfs.DeleteAlreadyAbsent}
	}
	if s.isProtectedLocked(pair, opts) {
		return lfs.DeletePayloadResult{Pair: pair, Outcome: lfs.DeleteRetainedProtected}
	}
	delete(s.payloads, pair)
	removedAssoc := 0
	for repo, rm := range s.avail {
		if _, ok := rm[pair]; ok {
			delete(rm, pair)
			removedAssoc++
			if len(rm) == 0 {
				delete(s.avail, repo)
			}
		}
	}
	return lfs.DeletePayloadResult{Pair: pair, Outcome: lfs.DeleteRemoved, RemovedAssociations: removedAssoc}
}

func (s *tier1TestPayloadStore) RegisterPendingRoot(ctx context.Context, repo lfs.RepositoryID, pair lfs.PayloadPair, now time.Time) (lfs.PendingUploadRoot, error) {
	if err := pair.ValidateForStorage("register-root"); err != nil {
		return lfs.PendingUploadRoot{}, err
	}
	if err := ctx.Err(); err != nil {
		return lfs.PendingUploadRoot{}, err
	}
	if ctx.Value(tier1CollectionHeldKey{store: s}) == nil {
		s.collectMu.Lock()
		defer s.collectMu.Unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextSeq++
	id := fmt.Sprintf("root-%d", s.nextSeq)
	r := lfs.PendingUploadRoot{ID: id, Repo: repo, Pair: pair, CreatedAt: now}
	s.pendingRoots[id] = r
	return r, nil
}

func (s *tier1TestPayloadStore) RefreshPendingRoot(ctx context.Context, rootID string, now time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ctx.Value(tier1CollectionHeldKey{store: s}) == nil {
		s.collectMu.Lock()
		defer s.collectMu.Unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.pendingRoots[rootID]
	if !ok {
		return &lfs.InvalidOptionsError{Op: "refresh-root", Option: "RootID", Value: rootID, Reason: "unknown pending root"}
	}
	r.CreatedAt = now
	s.pendingRoots[rootID] = r
	return nil
}

func (s *tier1TestPayloadStore) WithdrawPendingRoot(ctx context.Context, rootID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ctx.Value(tier1CollectionHeldKey{store: s}) == nil {
		s.collectMu.Lock()
		defer s.collectMu.Unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pendingRoots, rootID)
	return nil
}

func (s *tier1TestPayloadStore) ExpirePendingRoots(ctx context.Context, cutoff time.Time) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ctx.Value(tier1CollectionHeldKey{store: s}) == nil {
		s.collectMu.Lock()
		defer s.collectMu.Unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var expired []string
	for id, root := range s.pendingRoots {
		if !root.CreatedAt.Before(cutoff) {
			continue
		}
		leased := false
		for _, l := range s.leases {
			if (root.Repo.IsZero() || l.Repo == root.Repo) && slices.Contains(l.Pairs, root.Pair) {
				leased = true
				break
			}
		}
		if leased {
			continue
		}
		delete(s.pendingRoots, id)
		expired = append(expired, id)
	}
	slices.Sort(expired)
	return expired, nil
}

func (s *tier1TestPayloadStore) PendingRoots(ctx context.Context) ([]lfs.PendingUploadRoot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]lfs.PendingUploadRoot, 0, len(s.pendingRoots))
	for _, r := range s.pendingRoots {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b lfs.PendingUploadRoot) int { return cmp.Compare(a.ID, b.ID) })
	return out, nil
}

func (s *tier1TestPayloadStore) AcquireRetentionLease(ctx context.Context, repo lfs.RepositoryID, pairs []lfs.PayloadPair, now time.Time) (lfs.RetentionLease, error) {
	if err := ctx.Err(); err != nil {
		return lfs.RetentionLease{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextSeq++
	id := lfs.NewRetentionLeaseID(fmt.Sprintf("lease-%d", s.nextSeq))
	lease := lfs.RetentionLease{
		ID:        id,
		Repo:      repo,
		Pairs:     slices.Clone(pairs),
		CreatedAt: now,
	}
	s.leases[id] = lease
	return lease, nil
}

func (s *tier1TestPayloadStore) ReleaseRetentionLease(ctx context.Context, leaseID lfs.RetentionLeaseID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.leases, leaseID)
	return nil
}

func (s *tier1TestPayloadStore) ActiveRetentionLeases(ctx context.Context) ([]lfs.RetentionLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]lfs.RetentionLease, 0, len(s.leases))
	for _, l := range s.leases {
		l.Pairs = slices.Clone(l.Pairs)
		out = append(out, l)
	}
	slices.SortFunc(out, func(a, b lfs.RetentionLease) int { return cmp.Compare(string(a.ID), string(b.ID)) })
	return out, nil
}

func (s *tier1TestPayloadStore) StoredPayloads(ctx context.Context) ([]lfs.PayloadPair, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]lfs.PayloadPair, 0, len(s.payloads))
	for p := range s.payloads {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b lfs.PayloadPair) int {
		if c := cmp.Compare(a.OID.Hex(), b.OID.Hex()); c != 0 {
			return c
		}
		return cmp.Compare(a.Size, b.Size)
	})
	return out, nil
}

func (s *tier1TestPayloadStore) RunUnderCollectionLock(ctx context.Context, fn func(ctx context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ctx.Value(tier1CollectionHeldKey{store: s}) != nil {
		return fn(ctx)
	}
	s.collectMu.Lock()
	defer s.collectMu.Unlock()
	return fn(context.WithValue(ctx, tier1CollectionHeldKey{store: s}, true))
}

// tier1MemObjStore is a pure Tier 1 in-memory object.Store for lfs tests.
type tier1MemObjStore struct {
	mu     sync.RWMutex
	format object.Format
	objs   map[object.ID]object.Object
}

func newTier1MemObjStore(f object.Format) *tier1MemObjStore {
	return &tier1MemObjStore{format: f, objs: make(map[object.ID]object.Object)}
}

func (s *tier1MemObjStore) Format() object.Format { return s.format }

func (s *tier1MemObjStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return false, err
	}
	s.mu.RLock()
	_, ok := s.objs[id]
	s.mu.RUnlock()
	return ok, nil
}

func (s *tier1MemObjStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	s.mu.RLock()
	o, ok := s.objs[id]
	s.mu.RUnlock()
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return object.BindReader(o, s), nil
}

func (s *tier1MemObjStore) ResolvePrefix(_ context.Context, prefix string) (object.ID, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for id := range s.objs {
		if object.MatchesPrefix(id, prefix) {
			return id, nil
		}
	}
	return object.ID{}, &object.MissingObjectError{}
}

func (s *tier1MemObjStore) Each(ctx context.Context, fn func(object.ID) error) error {
	s.mu.RLock()
	ids := make([]object.ID, 0, len(s.objs))
	for id := range s.objs {
		ids = append(ids, id)
	}
	s.mu.RUnlock()
	object.SortIDs(ids)
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

func (s *tier1MemObjStore) Persist(ctx context.Context, objs ...object.Object) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var staged []object.Object
	for _, o := range objs {
		raw, err := object.ReadAll(ctx, o)
		if err != nil {
			return err
		}
		lazy, err := object.NewLazyObject(o.ID(), o.Kind(), object.NewBytesContent(raw), s)
		if err != nil {
			return err
		}
		staged = append(staged, lazy)
	}
	s.mu.Lock()
	for _, o := range staged {
		s.objs[o.ID()] = o
	}
	s.mu.Unlock()
	return nil
}

// tier1TestLockStore is a pure Tier 1 in-memory lfs.LockStore stub so Tier 1
// tests exercise lock verdicts and seams without importing stores/lfs/mem.
type tier1TestLockStore struct {
	mu     sync.RWMutex
	nextID uint64
	seq    uint64
	snaps  map[lfs.RepositoryID]map[string][]lfs.Lock
	locks  map[lfs.RepositoryID]map[lfs.LockID]lfs.Lock
}

func newTier1TestLockStore() *tier1TestLockStore {
	return &tier1TestLockStore{
		snaps: make(map[lfs.RepositoryID]map[string][]lfs.Lock),
		locks: make(map[lfs.RepositoryID]map[lfs.LockID]lfs.Lock),
	}
}

func (s *tier1TestLockStore) sortedLocked(repo lfs.RepositoryID) []lfs.Lock {
	var out []lfs.Lock
	for _, lk := range s.locks[repo] {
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

func (s *tier1TestLockStore) CreateLock(ctx context.Context, req lfs.LockCreateRequest) (lfs.Lock, error) {
	if err := lfs.ValidateLockPath(req.Path); err != nil {
		return lfs.Lock{}, err
	}
	if err := ctx.Err(); err != nil {
		return lfs.Lock{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.locks[req.Repo] == nil {
		s.locks[req.Repo] = make(map[lfs.LockID]lfs.Lock)
	}
	for _, existing := range s.locks[req.Repo] {
		if existing.Path == req.Path {
			return lfs.Lock{}, &lfs.LockHeldError{
				Op:          "create",
				Repo:        req.Repo,
				Path:        req.Path,
				LockID:      existing.ID,
				Existing:    existing,
				HasExisting: true,
			}
		}
	}
	s.nextID++
	s.seq++
	lk := lfs.Lock{
		ID:        lfs.NewLockID(fmt.Sprintf("%d", s.nextID)),
		Repo:      req.Repo,
		Path:      req.Path,
		LockedAt:  req.LockedAt.UTC(),
		OwnerID:   req.OwnerID,
		OwnerName: req.OwnerName,
	}
	s.locks[req.Repo][lk.ID] = lk
	return lk, nil
}

func (s *tier1TestLockStore) Unlock(ctx context.Context, req lfs.LockUnlockRequest) (lfs.Lock, error) {
	if err := ctx.Err(); err != nil {
		return lfs.Lock{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, ok := s.locks[req.Repo][req.LockID]
	if !ok {
		return lfs.Lock{}, &lfs.LockNotFoundError{Op: "unlock", Repo: req.Repo, LockID: req.LockID}
	}
	if !req.Force && existing.OwnerID != req.PrincipalID {
		return lfs.Lock{}, &lfs.LockHeldError{Op: "unlock", Repo: req.Repo, Path: existing.Path, LockID: existing.ID, Existing: existing, HasExisting: true}
	}
	delete(s.locks[req.Repo], req.LockID)
	s.seq++
	return existing, nil
}

func (s *tier1TestLockStore) snapshotOrLookup(repo lfs.RepositoryID, wantSnap string) (string, []lfs.Lock, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if wantSnap != "" {
		if wantSnap == "empty-0" && len(s.locks[repo]) == 0 {
			return wantSnap, nil, nil
		}
		lks, ok := s.snaps[repo][wantSnap]
		if !ok {
			return "", nil, &lfs.InvalidOptionsError{Op: "lock-list", Option: "Cursor", Repo: repo, Reason: "unknown snapshot"}
		}
		return wantSnap, slices.Clone(lks), nil
	}
	if len(s.locks[repo]) == 0 && s.seq == 0 {
		return "empty-0", nil, nil
	}
	id := fmt.Sprintf("snap-%d", s.seq)
	if s.snaps[repo] == nil {
		s.snaps[repo] = make(map[string][]lfs.Lock)
	}
	s.snaps[repo][id] = s.sortedLocked(repo)
	return id, slices.Clone(s.snaps[repo][id]), nil
}

func (s *tier1TestLockStore) SnapshotLocks(ctx context.Context, repo lfs.RepositoryID) (lfs.LockSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return lfs.LockSnapshot{}, err
	}
	id, lks, err := s.snapshotOrLookup(repo, "")
	if err != nil {
		return lfs.LockSnapshot{}, err
	}
	return lfs.LockSnapshot{ID: id, Repo: repo, Locks: lks}, nil
}

func (s *tier1TestLockStore) SnapshotLocksGuarded(ctx context.Context, repo lfs.RepositoryID) (lfs.LockSnapshot, lfs.LockGuardReleaseFunc, error) {
	if err := ctx.Err(); err != nil {
		return lfs.LockSnapshot{}, nil, err
	}
	s.mu.RLock()
	lks := s.sortedLocked(repo)
	var once sync.Once
	rel := lfs.LockGuardReleaseFunc(func() error {
		once.Do(func() { s.mu.RUnlock() })
		return nil
	})
	return lfs.LockSnapshot{ID: fmt.Sprintf("snap-%d", s.seq), Repo: repo, Locks: lks}, rel, nil
}

func (s *tier1TestLockStore) ListLocks(ctx context.Context, req lfs.LockListRequest) (lfs.LockListPage, error) {
	var wantSnap string
	if req.Cursor != "" {
		sn, _, err := lfs.DecodeLockCursor(req.Cursor, req.Repo, req.Path, req.LockID)
		if err != nil {
			return lfs.LockListPage{}, err
		}
		wantSnap = sn
	}
	if err := ctx.Err(); err != nil {
		return lfs.LockListPage{}, err
	}
	sn, all, err := s.snapshotOrLookup(req.Repo, wantSnap)
	if err != nil {
		return lfs.LockListPage{}, err
	}
	pg, next, err := lfs.PaginateLocks(req.Repo, req.Path, req.LockID, req.Cursor, req.Limit, sn, all)
	if err != nil {
		return lfs.LockListPage{}, err
	}
	return lfs.LockListPage{Locks: pg, NextCursor: next, SnapshotID: sn}, nil
}

func (s *tier1TestLockStore) VerifyLocks(ctx context.Context, req lfs.LockVerifyRequest) (lfs.LockVerifyPage, error) {
	var wantSnap string
	if req.Cursor != "" {
		sn, _, err := lfs.DecodeLockCursor(req.Cursor, req.Repo, "", "")
		if err != nil {
			return lfs.LockVerifyPage{}, err
		}
		wantSnap = sn
	}
	if err := ctx.Err(); err != nil {
		return lfs.LockVerifyPage{}, err
	}
	sn, all, err := s.snapshotOrLookup(req.Repo, wantSnap)
	if err != nil {
		return lfs.LockVerifyPage{}, err
	}
	pg, next, err := lfs.PaginateLocks(req.Repo, "", "", req.Cursor, req.Limit, sn, all)
	if err != nil {
		return lfs.LockVerifyPage{}, err
	}
	ours := make([]lfs.Lock, 0)
	theirs := make([]lfs.Lock, 0)
	for _, lk := range pg {
		if !req.PrincipalID.IsZero() && lk.OwnerID == req.PrincipalID {
			ours = append(ours, lk)
		} else {
			theirs = append(theirs, lk)
		}
	}
	return lfs.LockVerifyPage{Ours: ours, Theirs: theirs, NextCursor: next, SnapshotID: sn}, nil
}
