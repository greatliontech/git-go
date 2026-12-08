package http_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/greatliontech/git-go/lfs"
)

type memPayloadStore struct {
	mu          sync.Mutex
	owner       lfs.RepositoryID
	single      bool
	blobs       map[lfs.PayloadPair][]byte
	avail       map[lfs.RepositoryID]map[lfs.PayloadPair]lfs.AvailabilityRecord
	incomplete  map[lfs.OID]*memIncompleteEntry
	openCalls   int
	rangeCalls  int
	corruptTail map[lfs.PayloadPair]bool
}

type memIncompleteEntry struct {
	inUse bool
	data  []byte
}

func newMemPayloadStore() *memPayloadStore {
	return &memPayloadStore{
		blobs:       make(map[lfs.PayloadPair][]byte),
		avail:       make(map[lfs.RepositoryID]map[lfs.PayloadPair]lfs.AvailabilityRecord),
		incomplete:  make(map[lfs.OID]*memIncompleteEntry),
		corruptTail: make(map[lfs.PayloadPair]bool),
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
	s.openCalls++
	data, ok := s.blobs[pair]
	if ok {
		data = slices.Clone(data)
		if s.corruptTail[pair] {
			if len(data) == 0 {
				data = []byte{0xff}
			} else {
				data[len(data)-1] ^= 0xff
			}
		}
	}
	s.mu.Unlock()
	if !ok {
		return nil, &lfs.PayloadMissingError{Op: "open", Pair: pair}
	}
	return lfs.NewVerifiedPayloadReader(ctx, "open", pair, bounds, io.NopCloser(bytes.NewReader(data)))
}

func (s *memPayloadStore) OpenPayloadRange(ctx context.Context, pair lfs.PayloadPair, offset, length int64, bounds lfs.IOBounds) (io.ReadCloser, error) {
	if err := pair.ValidateForStorage("open-range"); err != nil {
		return nil, err
	}
	if err := lfs.CheckKnownSizeAdmission("open-range", pair.Size, bounds); err != nil {
		return nil, err
	}
	if offset < 0 || length < 0 || offset > pair.Size || length > pair.Size-offset {
		return nil, &lfs.InvalidOptionsError{Op: "open-range", Option: "Range", Reason: "out of bounds"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.rangeCalls++
	data, ok := s.blobs[pair]
	var sub []byte
	if ok && int64(len(data)) == pair.Size {
		sub = slices.Clone(data[offset : offset+length])
	}
	s.mu.Unlock()
	if !ok {
		return nil, &lfs.PayloadMissingError{Op: "open-range", Pair: pair}
	}
	return lfs.NewBoundedRangeReader(ctx, "open-range", pair, offset, length, bounds, io.NopCloser(bytes.NewReader(sub)))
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
		Expected:           expected,
		Bounds:             bounds,
		Repo:               repo,
		Uploader:           uploader,
		RecordAvailability: true,
		Now:                now,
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

func (s *memPayloadStore) ClaimIncomplete(ctx context.Context, oid lfs.OID) (lfs.IncompleteLease, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ent := s.incomplete[oid]
	if ent != nil && ent.inUse {
		return nil, false, nil
	}
	if ent == nil {
		ent = &memIncompleteEntry{}
		s.incomplete[oid] = ent
	}
	ent.inUse = true
	return &memLease{store: s, oid: oid, buf: slices.Clone(ent.data)}, true, nil
}

func (s *memPayloadStore) SeedIncomplete(oid lfs.OID, prefix []byte) {
	s.mu.Lock()
	s.incomplete[oid] = &memIncompleteEntry{data: slices.Clone(prefix)}
	s.mu.Unlock()
}

func (s *memPayloadStore) IncompleteSize(oid lfs.OID) (int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ent, ok := s.incomplete[oid]
	if !ok {
		return 0, false
	}
	return int64(len(ent.data)), true
}

type memLease struct {
	store  *memPayloadStore
	oid    lfs.OID
	buf    []byte
	closed bool
}

func (l *memLease) OID() lfs.OID { return l.oid }
func (l *memLease) Size() int64  { return int64(len(l.buf)) }
func (l *memLease) Reset() error { l.buf = nil; return nil }
func (l *memLease) Write(p []byte) (int, error) {
	l.buf = append(l.buf, p...)
	return len(p), nil
}

func (l *memLease) HashExisting(ctx context.Context) (lfs.OID, int64, error) {
	if err := ctx.Err(); err != nil {
		return lfs.OID{}, 0, err
	}
	h := lfs.NewPayloadHasher()
	_, _ = h.Write(l.buf)
	pair, err := h.SumPair()
	return pair.OID, pair.Size, err
}

func (l *memLease) PublishVerified(ctx context.Context, expected lfs.PayloadPair, bounds lfs.IOBounds) (lfs.PutPayloadResult, error) {
	res, err := l.store.PutPayload(ctx, bytes.NewReader(l.buf), lfs.PutPayloadOptions{
		Expected: expected,
		Bounds:   bounds,
	})
	if err != nil {
		return lfs.PutPayloadResult{}, fmt.Errorf("publish incomplete: %w", err)
	}
	l.store.mu.Lock()
	delete(l.store.incomplete, l.oid)
	l.store.mu.Unlock()
	l.closed = true
	return res, nil
}

func (l *memLease) CloseRetain() error {
	if l.closed {
		return nil
	}
	l.closed = true
	l.store.mu.Lock()
	ent := l.store.incomplete[l.oid]
	if ent != nil {
		ent.data = slices.Clone(l.buf)
		ent.inUse = false
	}
	l.store.mu.Unlock()
	return nil
}

func (l *memLease) Abandon() error {
	l.closed = true
	l.store.mu.Lock()
	delete(l.store.incomplete, l.oid)
	l.store.mu.Unlock()
	return nil
}

type memLockStore struct {
	mu       sync.Mutex
	locks    map[lfs.RepositoryID][]lfs.Lock
	nextSeq  int
	customID func(seq int, req lfs.LockCreateRequest) lfs.LockID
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
	id := lfs.NewLockID("lk-" + strconv.Itoa(s.nextSeq))
	if s.customID != nil {
		id = s.customID(s.nextSeq, req)
	}
	lk := lfs.Lock{
		ID:        id,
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
	defer s.mu.Unlock()
	var matched []lfs.Lock
	for _, lk := range s.locks[req.Repo] {
		if req.Path != "" && lk.Path != req.Path {
			continue
		}
		if !req.LockID.IsZero() && lk.ID != req.LockID {
			continue
		}
		matched = append(matched, lk)
	}
	start := 0
	if req.Cursor != "" {
		idx, err := strconv.Atoi(req.Cursor)
		if err != nil || idx < 0 || idx > len(matched) {
			return lfs.LockListPage{}, &lfs.InvalidOptionsError{Op: "list", Option: "Cursor", Reason: "invalid cursor"}
		}
		start = idx
	}
	end := len(matched)
	nextCursor := ""
	if req.Limit > 0 && start+req.Limit < len(matched) {
		end = start + req.Limit
		nextCursor = strconv.Itoa(end)
	}
	return lfs.LockListPage{
		Locks:      slices.Clone(matched[start:end]),
		NextCursor: nextCursor,
	}, nil
}

func (s *memLockStore) VerifyLocks(ctx context.Context, req lfs.LockVerifyRequest) (lfs.LockVerifyPage, error) {
	if err := ctx.Err(); err != nil {
		return lfs.LockVerifyPage{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	all := s.locks[req.Repo]
	start := 0
	if req.Cursor != "" {
		idx, err := strconv.Atoi(req.Cursor)
		if err != nil || idx < 0 || idx > len(all) {
			return lfs.LockVerifyPage{}, &lfs.InvalidOptionsError{Op: "verify", Option: "Cursor", Reason: "invalid cursor"}
		}
		start = idx
	}
	end := len(all)
	nextCursor := ""
	if req.Limit > 0 && start+req.Limit < len(all) {
		end = start + req.Limit
		nextCursor = strconv.Itoa(end)
	}
	ours := []lfs.Lock{}
	theirs := []lfs.Lock{}
	for _, lk := range all[start:end] {
		if !req.PrincipalID.IsZero() && lk.OwnerID == req.PrincipalID {
			ours = append(ours, lk)
		} else {
			theirs = append(theirs, lk)
		}
	}
	return lfs.LockVerifyPage{
		Ours:       ours,
		Theirs:     theirs,
		NextCursor: nextCursor,
	}, nil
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
