package ssh_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/greatliontech/git-go/lfs"
)

type memPayloadStore struct {
	mu      sync.Mutex
	owner   lfs.RepositoryID
	single  bool
	blobs   map[lfs.PayloadPair][]byte
	avail   map[lfs.RepositoryID]map[lfs.PayloadPair]lfs.AvailabilityRecord
	roots   map[string]lfs.PendingUploadRoot
	nextSeq int
}

func newMemPayloadStore() *memPayloadStore {
	return &memPayloadStore{
		blobs: make(map[lfs.PayloadPair][]byte),
		avail: make(map[lfs.RepositoryID]map[lfs.PayloadPair]lfs.AvailabilityRecord),
		roots: make(map[string]lfs.PendingUploadRoot),
	}
}

func (s *memPayloadStore) HasPayload(ctx context.Context, pair lfs.PayloadPair) (bool, error) {
	if err := pair.ValidateForStorage("has"); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.blobs[pair]
	return ok, nil
}

func (s *memPayloadStore) OpenPayload(ctx context.Context, pair lfs.PayloadPair, bounds lfs.IOBounds) (io.ReadCloser, error) {
	if err := pair.ValidateForStorage("open"); err != nil {
		return nil, err
	}
	if err := lfs.CheckKnownSizeAdmission("open", pair.Size, bounds); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	data, ok := s.blobs[pair]
	if ok {
		data = slices.Clone(data)
	}
	s.mu.Unlock()
	if !ok {
		return nil, &lfs.PayloadMissingError{Op: "open", Pair: pair}
	}
	return lfs.NewVerifiedPayloadReader(ctx, "open", pair, bounds, io.NopCloser(bytes.NewReader(data)))
}

func (s *memPayloadStore) PutPayload(ctx context.Context, r io.Reader, opts lfs.PutPayloadOptions) (lfs.PutPayloadResult, error) {
	var buf bytes.Buffer
	pair, err := lfs.ConsumeAndVerifyInput(ctx, "put", r, opts.Expected, opts.Bounds, &buf)
	if err != nil {
		return lfs.PutPayloadResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, existed := s.blobs[pair]
	if !existed {
		s.blobs[pair] = slices.Clone(buf.Bytes())
	}
	var rootID string
	if opts.RegisterPendingRoot {
		s.nextSeq++
		rootID = fmt.Sprintf("root-%d", s.nextSeq)
		s.roots[rootID] = lfs.PendingUploadRoot{ID: rootID, Repo: opts.Repo, Pair: pair, CreatedAt: opts.Now}
	}
	if opts.RecordAvailability && !opts.Repo.IsZero() {
		rm := s.avail[opts.Repo]
		if rm == nil {
			rm = make(map[lfs.PayloadPair]lfs.AvailabilityRecord)
			s.avail[opts.Repo] = rm
		}
		rec := rm[pair]
		rec.Repo = opts.Repo
		rec.Pair = pair
		if !opts.Uploader.IsZero() && !slices.Contains(rec.Uploaders, opts.Uploader) {
			rec.Uploaders = append(rec.Uploaders, opts.Uploader)
		}
		rec.UpdatedAt = opts.Now
		rm[pair] = rec
	}
	return lfs.PutPayloadResult{
		Pair:                 pair,
		AlreadyExisted:       existed,
		AvailabilityRecorded: opts.RecordAvailability && !opts.Repo.IsZero(),
		PendingRootID:        rootID,
	}, nil
}

func (s *memPayloadStore) OwningRepository() (lfs.RepositoryID, bool) {
	return s.owner, s.single
}

func (s *memPayloadStore) HasAvailability(ctx context.Context, repo lfs.RepositoryID, pair lfs.PayloadPair) (bool, error) {
	if err := lfs.CheckStoreOwner(s, repo, "has-availability"); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.single {
		_, ok := s.blobs[pair]
		return ok, nil
	}
	_, ok := s.avail[repo][pair]
	return ok, nil
}

func (s *memPayloadStore) Availability(ctx context.Context, repo lfs.RepositoryID, pair lfs.PayloadPair) (lfs.AvailabilityRecord, bool, error) {
	if err := lfs.CheckStoreOwner(s, repo, "availability"); err != nil {
		return lfs.AvailabilityRecord{}, false, err
	}
	if err := ctx.Err(); err != nil {
		return lfs.AvailabilityRecord{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.avail[repo][pair]
	return rec, ok, nil
}

func (s *memPayloadStore) UploadAvailablePayload(ctx context.Context, repo lfs.RepositoryID, uploader lfs.PrincipalID, r io.Reader, expected lfs.PayloadPair, bounds lfs.IOBounds, now time.Time) (lfs.PutPayloadResult, error) {
	if err := lfs.CheckStoreOwner(s, repo, "upload"); err != nil {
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

func (s *memPayloadStore) LookupAvailableByOID(ctx context.Context, repo lfs.RepositoryID, oid lfs.OID) (lfs.PayloadPair, bool, error) {
	if err := lfs.CheckStoreOwner(s, repo, "lookup-availability"); err != nil {
		return lfs.PayloadPair{}, false, err
	}
	if err := ctx.Err(); err != nil {
		return lfs.PayloadPair{}, false, err
	}
	if oid == lfs.EmptyPayloadOID() {
		return lfs.PayloadPair{OID: oid, Size: 0}, true, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.single {
		for pair := range s.blobs {
			if pair.OID == oid {
				return pair, true, nil
			}
		}
		return lfs.PayloadPair{}, false, nil
	}
	for pair := range s.avail[repo] {
		if pair.OID == oid {
			if _, ok := s.blobs[pair]; ok {
				return pair, true, nil
			}
		}
	}
	return lfs.PayloadPair{}, false, nil
}

func (s *memPayloadStore) StoredPayloads(ctx context.Context) ([]lfs.PayloadPair, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Collect(maps.Keys(s.blobs)), nil
}

type memLockStore struct {
	mu      sync.Mutex
	locks   map[lfs.RepositoryID][]lfs.Lock
	nextSeq int
}

func newMemLockStore() *memLockStore {
	return &memLockStore{
		locks: make(map[lfs.RepositoryID][]lfs.Lock),
	}
}

func (s *memLockStore) CreateLock(ctx context.Context, req lfs.LockCreateRequest) (lfs.Lock, error) {
	if err := lfs.ValidateLockPath(req.Path); err != nil {
		return lfs.Lock{}, err
	}
	if err := ctx.Err(); err != nil {
		return lfs.Lock{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, lk := range s.locks[req.Repo] {
		if lk.Path == req.Path {
			return lfs.Lock{}, &lfs.LockHeldError{
				Op:          "create",
				Repo:        req.Repo,
				Path:        req.Path,
				LockID:      lk.ID,
				Existing:    lk,
				HasExisting: true,
				Reason:      "already locked",
			}
		}
	}
	s.nextSeq++
	lk := lfs.Lock{
		ID:        lfs.NewLockID("lk-" + strconv.Itoa(s.nextSeq)),
		Repo:      req.Repo,
		Path:      req.Path,
		LockedAt:  req.LockedAt.UTC(),
		OwnerID:   req.OwnerID,
		OwnerName: req.OwnerName,
	}
	s.locks[req.Repo] = append(s.locks[req.Repo], lk)
	return lk, nil
}

func (s *memLockStore) Unlock(ctx context.Context, req lfs.LockUnlockRequest) (lfs.Lock, error) {
	if err := ctx.Err(); err != nil {
		return lfs.Lock{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.locks[req.Repo]
	for i, lk := range list {
		if lk.ID == req.LockID {
			if !req.Force && lk.OwnerID != req.PrincipalID {
				return lfs.Lock{}, &lfs.LockHeldError{
					Op:          "unlock",
					Repo:        req.Repo,
					Path:        lk.Path,
					LockID:      lk.ID,
					Existing:    lk,
					HasExisting: true,
					Reason:      "owned by another principal",
				}
			}
			s.locks[req.Repo] = slices.Delete(list, i, i+1)
			return lk, nil
		}
	}
	return lfs.Lock{}, &lfs.LockNotFoundError{Op: "unlock", Repo: req.Repo, LockID: req.LockID}
}

func (s *memLockStore) ListLocks(ctx context.Context, req lfs.LockListRequest) (lfs.LockListPage, error) {
	if err := ctx.Err(); err != nil {
		return lfs.LockListPage{}, err
	}
	s.mu.Lock()
	all := slices.Clone(s.locks[req.Repo])
	s.mu.Unlock()
	page, next, err := lfs.PaginateLocks(req.Repo, req.Path, req.LockID, req.Cursor, req.Limit, "snap-1", all)
	if err != nil {
		return lfs.LockListPage{}, err
	}
	return lfs.LockListPage{Locks: page, NextCursor: next, SnapshotID: "snap-1"}, nil
}

func (s *memLockStore) VerifyLocks(ctx context.Context, req lfs.LockVerifyRequest) (lfs.LockVerifyPage, error) {
	page, err := s.ListLocks(ctx, lfs.LockListRequest{Repo: req.Repo, Cursor: req.Cursor, Limit: req.Limit})
	if err != nil {
		return lfs.LockVerifyPage{}, err
	}
	ours := []lfs.Lock{}
	theirs := []lfs.Lock{}
	for _, lk := range page.Locks {
		if !req.PrincipalID.IsZero() && lk.OwnerID == req.PrincipalID {
			ours = append(ours, lk)
		} else {
			theirs = append(theirs, lk)
		}
	}
	return lfs.LockVerifyPage{Ours: ours, Theirs: theirs, NextCursor: page.NextCursor, SnapshotID: page.SnapshotID}, nil
}

func (s *memLockStore) SnapshotLocks(_ context.Context, repo lfs.RepositoryID) (lfs.LockSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return lfs.LockSnapshot{ID: "snap-1", Repo: repo, Locks: slices.Clone(s.locks[repo])}, nil
}

func (s *memLockStore) SnapshotLocksGuarded(ctx context.Context, repo lfs.RepositoryID) (lfs.LockSnapshot, lfs.LockGuardReleaseFunc, error) {
	snap, err := s.SnapshotLocks(ctx, repo)
	return snap, func() error { return nil }, err
}
