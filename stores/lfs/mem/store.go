// Package lfsmem provides in-memory [lfs.PayloadStore],
// [lfs.RangePayloadReader], [lfs.IncompleteDownloadStore],
// [lfs.RepositoryAvailabilityLookup], and [lfs.LockStore] realizations with
// streaming SHA-256 verification, repository-scoped availability associations
// (or immutable single-repository server ownership), durable pending-upload
// roots, collection-fenced push-verdict retention leases, and cursor-bound
// immutable lock snapshots.
package lfsmem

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
)

type collectionHeldKey struct {
	store *Store
}

type collectionLockHolder struct {
	mu          sync.Mutex
	cond        *sync.Cond
	activeSpans int
	reentrantMu sync.Mutex
}

func newCollectionLockHolder() *collectionLockHolder {
	h := &collectionLockHolder{activeSpans: 1}
	h.cond = sync.NewCond(&h.mu)
	return h
}

func (h *collectionLockHolder) enterSpan() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	if h.activeSpans <= 0 {
		h.mu.Unlock()
		return false
	}
	h.activeSpans++
	h.mu.Unlock()
	return true
}

func (h *collectionLockHolder) exitSpan() {
	h.mu.Lock()
	h.activeSpans--
	if h.activeSpans <= 0 {
		h.cond.Broadcast()
	}
	h.mu.Unlock()
}

func (h *collectionLockHolder) exitOuterAndWait() {
	h.mu.Lock()
	h.activeSpans--
	for h.activeSpans > 0 {
		h.cond.Wait()
	}
	h.mu.Unlock()
}

// Options configures [New] using plain scalar fields paired with
// [DefaultOptions]. When `!OwningRepository.IsZero`, the store operates in
// immutable single-repository server mode owned by `OwningRepository`.
type Options struct {
	OwningRepository lfs.RepositoryID
}

// DefaultOptions returns standard multi-repository/local-cache [Options].
func DefaultOptions() Options {
	return Options{}
}

type incompleteRecord struct {
	data  []byte
	inUse bool
}

// Store is an in-memory [lfs.PayloadStore], [lfs.IncompleteDownloadStore], and
// [lfs.RepositoryAvailabilityLookup].
type Store struct {
	owningRepo lfs.RepositoryID

	collectMu sync.Mutex
	mu        sync.Mutex

	payloads     map[lfs.OID][]byte
	avail        map[lfs.RepositoryID]map[lfs.PayloadPair]lfs.AvailabilityRecord
	pendingRoots map[string]lfs.PendingUploadRoot
	leases       map[lfs.RetentionLeaseID]lfs.RetentionLease
	incomplete   map[lfs.OID]*incompleteRecord
	nextSeq      uint64
}

var (
	_ lfs.PayloadStore                 = (*Store)(nil)
	_ lfs.RangePayloadReader           = (*Store)(nil)
	_ lfs.IncompleteDownloadStore      = (*Store)(nil)
	_ lfs.RepositoryAvailabilityLookup = (*Store)(nil)
)

// New constructs an empty [*Store] configured with opts.
func New(opts Options) *Store {
	return &Store{
		owningRepo:   opts.OwningRepository,
		payloads:     make(map[lfs.OID][]byte),
		avail:        make(map[lfs.RepositoryID]map[lfs.PayloadPair]lfs.AvailabilityRecord),
		pendingRoots: make(map[string]lfs.PendingUploadRoot),
		leases:       make(map[lfs.RetentionLeaseID]lfs.RetentionLease),
		incomplete:   make(map[lfs.OID]*incompleteRecord),
	}
}

// OwningRepository reports the store's immutable owning repository when
// single-repository server mode is active.
func (s *Store) OwningRepository() (lfs.RepositoryID, bool) {
	if s == nil || s.owningRepo.IsZero() {
		return "", false
	}
	return s.owningRepo, true
}

func (s *Store) withCollectionLock(ctx context.Context, fn func() error) error {
	if h, ok := ctx.Value(collectionHeldKey{store: s}).(*collectionLockHolder); ok && h.enterSpan() {
		defer h.exitSpan()
		h.reentrantMu.Lock()
		defer h.reentrantMu.Unlock()
		return fn()
	}
	s.collectMu.Lock()
	defer s.collectMu.Unlock()
	return fn()
}

func (s *Store) checkNonNil(op string) error {
	if s == nil {
		return &lfs.InvalidOptionsError{Op: op, Option: "Store", Reason: "nil lfsmem.Store"}
	}
	return nil
}

// HasPayload reports whether `pair` is stored in s.
func (s *Store) HasPayload(ctx context.Context, pair lfs.PayloadPair) (bool, error) {
	if ctx == nil {
		panic("lfsmem: nil context.Context in Store.HasPayload is misuse")
	}
	if err := s.checkNonNil("has"); err != nil {
		return false, err
	}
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
	raw, ok := s.payloads[pair.OID]
	rawLen := int64(len(raw))
	s.mu.Unlock()
	if !ok {
		return false, nil
	}
	if rawLen != pair.Size {
		return false, &lfs.PayloadCorruptError{
			Op:            "has",
			Expected:      pair,
			ActualSize:    rawLen,
			HasActualSize: true,
			Reason:        "stored payload length differs from requested size",
		}
	}
	return true, nil
}

// OpenPayload opens a verified stream for `pair` enforcing `bounds`.
func (s *Store) OpenPayload(ctx context.Context, pair lfs.PayloadPair, bounds lfs.IOBounds) (io.ReadCloser, error) {
	if ctx == nil {
		panic("lfsmem: nil context.Context in Store.OpenPayload is misuse")
	}
	if err := s.checkNonNil("get"); err != nil {
		return nil, err
	}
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
	raw, ok := s.payloads[pair.OID]
	s.mu.Unlock()
	if !ok {
		return nil, &lfs.PayloadMissingError{Op: "get", Pair: pair}
	}
	return lfs.NewVerifiedPayloadReader(ctx, "get", pair, bounds, io.NopCloser(bytes.NewReader(raw)))
}

// OpenPayloadRange opens a bounded `[offset, offset+length)` byte subrange of
// `pair` without cloning or hashing unrequested bytes.
func (s *Store) OpenPayloadRange(ctx context.Context, pair lfs.PayloadPair, offset, length int64, bounds lfs.IOBounds) (io.ReadCloser, error) {
	if ctx == nil {
		panic("lfsmem: nil context.Context in Store.OpenPayloadRange is misuse")
	}
	if err := s.checkNonNil("get-range"); err != nil {
		return nil, err
	}
	if err := pair.ValidateForStorage("get-range"); err != nil {
		return nil, err
	}
	if err := lfs.CheckKnownSizeAdmission("get-range", pair.Size, bounds); err != nil {
		return nil, err
	}
	if offset < 0 || length < 0 || offset > pair.Size || length > pair.Size-offset {
		return nil, &lfs.InvalidOptionsError{
			Op:     "get-range",
			Option: "Range",
			Reason: fmt.Sprintf("byte range [%d, %d+%d) out of bounds for payload size %d", offset, offset, length, pair.Size),
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if pair.Size == 0 {
		return lfs.NewBoundedRangeReader(ctx, "get-range", pair, 0, 0, bounds, io.NopCloser(bytes.NewReader(nil)))
	}

	s.mu.Lock()
	raw, ok := s.payloads[pair.OID]
	s.mu.Unlock()
	if !ok {
		return nil, &lfs.PayloadMissingError{Op: "get-range", Pair: pair}
	}
	if int64(len(raw)) != pair.Size {
		return nil, &lfs.PayloadCorruptError{
			Op:            "get-range",
			Expected:      pair,
			ActualSize:    int64(len(raw)),
			HasActualSize: true,
			Reason:        "stored payload length differs from requested size",
		}
	}
	sub := raw[offset : offset+length]
	return lfs.NewBoundedRangeReader(ctx, "get-range", pair, offset, length, bounds, io.NopCloser(bytes.NewReader(sub)))
}

// PutPayload consumes and hashes all bytes from r, verifying `opts.Expected`
// even when a duplicate is already stored, and atomically publishes the payload
// with any requested availability and pending-upload root.
func (s *Store) PutPayload(ctx context.Context, r io.Reader, opts lfs.PutPayloadOptions) (lfs.PutPayloadResult, error) {
	if ctx == nil {
		panic("lfsmem: nil context.Context in Store.PutPayload is misuse")
	}
	if err := s.checkNonNil("put"); err != nil {
		return lfs.PutPayloadResult{}, err
	}
	if !s.owningRepo.IsZero() && !opts.RecordAvailability {
		return lfs.PutPayloadResult{}, &lfs.InvalidOptionsError{
			Op:     "put",
			Option: "RecordAvailability",
			Repo:   s.owningRepo,
			Reason: "single-repository server store rejects local cache writes without authorized upload",
		}
	}
	if opts.RecordAvailability {
		if err := lfs.CheckStoreOwner(s, opts.Repo, "put"); err != nil {
			return lfs.PutPayloadResult{}, err
		}
	}

	var staged bytes.Buffer
	pair, err := lfs.ConsumeAndVerifyInput(ctx, "put", r, opts.Expected, opts.Bounds, &staged)
	if err != nil {
		return lfs.PutPayloadResult{}, err
	}

	var res lfs.PutPayloadResult
	_ = s.withCollectionLock(ctx, func() error {
		s.mu.Lock()
		res = s.publishVerifiedLocked(pair, staged.Bytes(), opts)
		s.mu.Unlock()
		return nil
	})
	return res, nil
}

func (s *Store) publishVerifiedLocked(pair lfs.PayloadPair, data []byte, opts lfs.PutPayloadOptions) lfs.PutPayloadResult {
	_, existed := s.payloads[pair.OID]
	if pair.Size > 0 && !existed {
		s.payloads[pair.OID] = bytes.Clone(data)
	}
	res := lfs.PutPayloadResult{
		Pair:           pair,
		AlreadyExisted: existed,
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	if opts.RecordAvailability {
		rm := s.avail[opts.Repo]
		if rm == nil {
			rm = make(map[lfs.PayloadPair]lfs.AvailabilityRecord)
			s.avail[opts.Repo] = rm
		}
		rec := rm[pair]
		rec.Repo = opts.Repo
		rec.Pair = pair
		rec.UpdatedAt = now
		if !opts.Uploader.IsZero() && !slices.Contains(rec.Uploaders, opts.Uploader) {
			rec.Uploaders = append(rec.Uploaders, opts.Uploader)
		}
		rm[pair] = rec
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
	return res
}

// HasAvailability reports whether `pair` has verified upload availability in
// `repo`.
func (s *Store) HasAvailability(ctx context.Context, repo lfs.RepositoryID, pair lfs.PayloadPair) (bool, error) {
	if ctx == nil {
		panic("lfsmem: nil context.Context in Store.HasAvailability is misuse")
	}
	if err := s.checkNonNil("has-availability"); err != nil {
		return false, err
	}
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
	raw, physOK := s.payloads[pair.OID]
	if !physOK || int64(len(raw)) != pair.Size {
		return false, nil
	}
	if !s.owningRepo.IsZero() {
		return true, nil
	}
	_, ok := s.avail[repo][pair]
	return ok, nil
}

// Availability returns the [lfs.AvailabilityRecord] for `(repo, pair)` when
// present.
func (s *Store) Availability(ctx context.Context, repo lfs.RepositoryID, pair lfs.PayloadPair) (lfs.AvailabilityRecord, bool, error) {
	if ctx == nil {
		panic("lfsmem: nil context.Context in Store.Availability is misuse")
	}
	if err := s.checkNonNil("availability"); err != nil {
		return lfs.AvailabilityRecord{}, false, err
	}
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

// LookupAvailableByOID resolves a repository-available `(OID, Size)` pair for
// `oid` in `repo` without scanning other repositories' associations.
func (s *Store) LookupAvailableByOID(ctx context.Context, repo lfs.RepositoryID, oid lfs.OID) (lfs.PayloadPair, bool, error) {
	if ctx == nil {
		panic("lfsmem: nil context.Context in Store.LookupAvailableByOID is misuse")
	}
	if err := s.checkNonNil("lookup-availability"); err != nil {
		return lfs.PayloadPair{}, false, err
	}
	if err := lfs.CheckStoreOwner(s, repo, "lookup-availability"); err != nil {
		return lfs.PayloadPair{}, false, err
	}
	if !oid.IsSet() {
		return lfs.PayloadPair{}, false, &lfs.InvalidOptionsError{
			Op:     "lookup-availability",
			Option: "OID",
			Repo:   repo,
			Reason: "SHA-256 OID must be set",
		}
	}
	if err := ctx.Err(); err != nil {
		return lfs.PayloadPair{}, false, err
	}
	if oid == lfs.EmptyPayloadOID() {
		return lfs.PayloadPair{OID: oid, Size: 0}, true, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.owningRepo.IsZero() {
		raw, physOK := s.payloads[oid]
		if !physOK {
			return lfs.PayloadPair{}, false, nil
		}
		return lfs.PayloadPair{OID: oid, Size: int64(len(raw))}, true, nil
	}
	for pair := range s.avail[repo] {
		if pair.OID != oid {
			continue
		}
		raw, physOK := s.payloads[oid]
		if physOK && int64(len(raw)) == pair.Size {
			return pair, true, nil
		}
	}
	return lfs.PayloadPair{}, false, nil
}

// UploadAvailablePayload consumes and hashes every byte of r even when s
// already holds `expected`, then atomically publishes or reuses the payload
// together with `repo`'s availability, `uploader`, and a durable pending-upload
// root.
func (s *Store) UploadAvailablePayload(
	ctx context.Context,
	repo lfs.RepositoryID,
	uploader lfs.PrincipalID,
	r io.Reader,
	expected lfs.PayloadPair,
	bounds lfs.IOBounds,
	now time.Time,
) (lfs.PutPayloadResult, error) {
	if ctx == nil {
		panic("lfsmem: nil context.Context in Store.UploadAvailablePayload is misuse")
	}
	if err := s.checkNonNil("upload"); err != nil {
		return lfs.PutPayloadResult{}, err
	}
	if err := lfs.CheckStoreOwner(s, repo, "upload"); err != nil {
		return lfs.PutPayloadResult{}, err
	}
	if uploader.IsZero() {
		return lfs.PutPayloadResult{}, &lfs.InvalidOptionsError{
			Op:     "upload",
			Option: "Uploader",
			Repo:   repo,
			Reason: "uploader principal identity is required",
		}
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

func (s *Store) isProtectedLocked(pair lfs.PayloadPair, opts lfs.DeletePayloadOptions) bool {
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

// DeletePayload atomically deletes `pair` and its availability associations
// under the collection lock unless protected by an active pending root or
// retention lease.
func (s *Store) DeletePayload(ctx context.Context, pair lfs.PayloadPair, opts lfs.DeletePayloadOptions) (lfs.DeletePayloadResult, error) {
	if ctx == nil {
		panic("lfsmem: nil context.Context in Store.DeletePayload is misuse")
	}
	if err := s.checkNonNil("delete"); err != nil {
		return lfs.DeletePayloadResult{}, err
	}
	if err := pair.ValidateForStorage("delete"); err != nil {
		return lfs.DeletePayloadResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return lfs.DeletePayloadResult{}, err
	}
	if pair.Size == 0 {
		return lfs.DeletePayloadResult{Pair: pair, Outcome: lfs.DeleteAlreadyAbsent}, nil
	}

	var out lfs.DeletePayloadResult
	_ = s.withCollectionLock(ctx, func() error {
		s.mu.Lock()
		defer s.mu.Unlock()

		raw, ok := s.payloads[pair.OID]
		if !ok || int64(len(raw)) != pair.Size {
			out = lfs.DeletePayloadResult{Pair: pair, Outcome: lfs.DeleteAlreadyAbsent}
			return nil
		}
		if s.isProtectedLocked(pair, opts) {
			out = lfs.DeletePayloadResult{Pair: pair, Outcome: lfs.DeleteRetainedProtected}
			return nil
		}
		delete(s.payloads, pair.OID)
		removedAssoc := 0
		for repo, rm := range s.avail {
			if _, has := rm[pair]; has {
				delete(rm, pair)
				removedAssoc++
				if len(rm) == 0 {
					delete(s.avail, repo)
				}
			}
		}
		out = lfs.DeletePayloadResult{
			Pair:                pair,
			Outcome:             lfs.DeleteRemoved,
			RemovedAssociations: removedAssoc,
		}
		return nil
	})
	return out, nil
}

// RegisterPendingRoot registers a durable pending-upload root under the
// collection lock.
func (s *Store) RegisterPendingRoot(ctx context.Context, repo lfs.RepositoryID, pair lfs.PayloadPair, now time.Time) (lfs.PendingUploadRoot, error) {
	if ctx == nil {
		panic("lfsmem: nil context.Context in Store.RegisterPendingRoot is misuse")
	}
	if err := s.checkNonNil("register-root"); err != nil {
		return lfs.PendingUploadRoot{}, err
	}
	if err := pair.ValidateForStorage("register-root"); err != nil {
		return lfs.PendingUploadRoot{}, err
	}
	if err := ctx.Err(); err != nil {
		return lfs.PendingUploadRoot{}, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	var root lfs.PendingUploadRoot
	_ = s.withCollectionLock(ctx, func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.nextSeq++
		id := fmt.Sprintf("root-%d", s.nextSeq)
		root = lfs.PendingUploadRoot{
			ID:        id,
			Repo:      repo,
			Pair:      pair,
			CreatedAt: now,
		}
		s.pendingRoots[id] = root
		return nil
	})
	return root, nil
}

// RefreshPendingRoot updates `rootID`'s timestamp under the collection lock.
func (s *Store) RefreshPendingRoot(ctx context.Context, rootID string, now time.Time) error {
	if ctx == nil {
		panic("lfsmem: nil context.Context in Store.RefreshPendingRoot is misuse")
	}
	if err := s.checkNonNil("refresh-root"); err != nil {
		return err
	}
	if rootID == "" {
		return &lfs.InvalidOptionsError{Op: "refresh-root", Option: "RootID", Reason: "empty root ID"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	return s.withCollectionLock(ctx, func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		root, ok := s.pendingRoots[rootID]
		if !ok {
			return &lfs.InvalidOptionsError{Op: "refresh-root", Option: "RootID", Value: rootID, Reason: "unknown pending upload root"}
		}
		root.CreatedAt = now
		s.pendingRoots[rootID] = root
		return nil
	})
}

// WithdrawPendingRoot withdraws `rootID` under the collection lock.
func (s *Store) WithdrawPendingRoot(ctx context.Context, rootID string) error {
	if ctx == nil {
		panic("lfsmem: nil context.Context in Store.WithdrawPendingRoot is misuse")
	}
	if err := s.checkNonNil("withdraw-root"); err != nil {
		return err
	}
	if rootID == "" {
		return &lfs.InvalidOptionsError{Op: "withdraw-root", Option: "RootID", Reason: "empty root ID"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	return s.withCollectionLock(ctx, func() error {
		s.mu.Lock()
		delete(s.pendingRoots, rootID)
		s.mu.Unlock()
		return nil
	})
}

// ExpirePendingRoots withdraws pending-upload roots created strictly before
// `cutoff` under the collection lock when no active retention lease relies on
// them.
func (s *Store) ExpirePendingRoots(ctx context.Context, cutoff time.Time) ([]string, error) {
	if ctx == nil {
		panic("lfsmem: nil context.Context in Store.ExpirePendingRoots is misuse")
	}
	if err := s.checkNonNil("expire-roots"); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var expired []string
	_ = s.withCollectionLock(ctx, func() error {
		s.mu.Lock()
		defer s.mu.Unlock()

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
		return nil
	})
	return expired, nil
}

// PendingRoots returns a sorted snapshot of active pending-upload roots.
func (s *Store) PendingRoots(ctx context.Context) ([]lfs.PendingUploadRoot, error) {
	if ctx == nil {
		panic("lfsmem: nil context.Context in Store.PendingRoots is misuse")
	}
	if err := s.checkNonNil("pending-roots"); err != nil {
		return nil, err
	}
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

// AcquireRetentionLease registers a retention lease under s's collection lock.
func (s *Store) AcquireRetentionLease(ctx context.Context, repo lfs.RepositoryID, pairs []lfs.PayloadPair, now time.Time) (lfs.RetentionLease, error) {
	if ctx == nil {
		panic("lfsmem: nil context.Context in Store.AcquireRetentionLease is misuse")
	}
	if err := s.checkNonNil("acquire-lease"); err != nil {
		return lfs.RetentionLease{}, err
	}
	for _, p := range pairs {
		if err := p.ValidateForStorage("acquire-lease"); err != nil {
			return lfs.RetentionLease{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return lfs.RetentionLease{}, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	// Note: AcquireRetentionLease may be called from inside RunUnderCollectionLock
	// (where collectMu is already held) OR directly by external callers!
	// Because s.mu protects s.leases and DeletePayload/ExpirePendingRoots acquire
	// collectMu -> s.mu, holding s.mu here is deadlock-free both inside and
	// outside RunUnderCollectionLock!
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

// ReleaseRetentionLease withdraws `leaseID`.
func (s *Store) ReleaseRetentionLease(ctx context.Context, leaseID lfs.RetentionLeaseID) error {
	if ctx == nil {
		panic("lfsmem: nil context.Context in Store.ReleaseRetentionLease is misuse")
	}
	if err := s.checkNonNil("release-lease"); err != nil {
		return err
	}
	if leaseID.IsZero() {
		return &lfs.InvalidOptionsError{Op: "release-lease", Option: "LeaseID", Reason: "empty lease ID"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.leases, leaseID)
	return nil
}

// ActiveRetentionLeases returns a sorted snapshot of active retention leases.
func (s *Store) ActiveRetentionLeases(ctx context.Context) ([]lfs.RetentionLease, error) {
	if ctx == nil {
		panic("lfsmem: nil context.Context in Store.ActiveRetentionLeases is misuse")
	}
	if err := s.checkNonNil("active-leases"); err != nil {
		return nil, err
	}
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

// StoredPayloads returns a sorted snapshot of all positive-size payloads held in s.
func (s *Store) StoredPayloads(ctx context.Context) ([]lfs.PayloadPair, error) {
	if ctx == nil {
		panic("lfsmem: nil context.Context in Store.StoredPayloads is misuse")
	}
	if err := s.checkNonNil("stored-payloads"); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	s.mu.Lock()
	out := make([]lfs.PayloadPair, 0, len(s.payloads))
	for oid, raw := range s.payloads {
		out = append(out, lfs.PayloadPair{OID: oid, Size: int64(len(raw))})
	}
	s.mu.Unlock()

	slices.SortFunc(out, func(a, b lfs.PayloadPair) int {
		if c := cmp.Compare(a.OID.Hex(), b.OID.Hex()); c != 0 {
			return c
		}
		return cmp.Compare(a.Size, b.Size)
	})
	return out, nil
}

// RunUnderCollectionLock executes fn while holding s's collection fence.
// Reentrant calls using the callback context `lctx` succeed without
// self-deadlocking.
func (s *Store) RunUnderCollectionLock(ctx context.Context, fn func(ctx context.Context) error) error {
	if ctx == nil {
		panic("lfsmem: nil context.Context in Store.RunUnderCollectionLock is misuse")
	}
	if err := s.checkNonNil("collection-lock"); err != nil {
		return err
	}
	if fn == nil {
		return &lfs.InvalidOptionsError{Op: "collection-lock", Option: "fn", Reason: "nil callback"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if h, ok := ctx.Value(collectionHeldKey{store: s}).(*collectionLockHolder); ok && h.enterSpan() {
		defer h.exitSpan()
		return fn(ctx)
	}
	s.collectMu.Lock()
	defer s.collectMu.Unlock()
	holder := newCollectionLockHolder()
	defer holder.exitOuterAndWait()
	return fn(context.WithValue(ctx, collectionHeldKey{store: s}, holder))
}

// ClaimIncomplete exclusively claims the partial download buffer for `oid` when
// not already held by another active download.
func (s *Store) ClaimIncomplete(ctx context.Context, oid lfs.OID) (lfs.IncompleteLease, bool, error) {
	if ctx == nil {
		panic("lfsmem: nil context.Context in Store.ClaimIncomplete is misuse")
	}
	if err := s.checkNonNil("claim-incomplete"); err != nil {
		return nil, false, err
	}
	if !oid.IsSet() {
		return nil, false, &lfs.InvalidOptionsError{Op: "claim-incomplete", Option: "OID", Reason: "unset OID"}
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	rec, ok := s.incomplete[oid]
	if ok && rec.inUse {
		return nil, false, nil
	}
	if !ok {
		rec = &incompleteRecord{}
		s.incomplete[oid] = rec
	}
	rec.inUse = true
	return &memIncompleteLease{
		store: s,
		oid:   oid,
		buf:   bytes.Clone(rec.data),
	}, true, nil
}

type memIncompleteLease struct {
	store  *Store
	oid    lfs.OID
	mu     sync.Mutex
	buf    []byte
	closed bool
}

func (l *memIncompleteLease) OID() lfs.OID { return l.oid }

func (l *memIncompleteLease) Size() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return int64(len(l.buf))
}

func (l *memIncompleteLease) HashExisting(ctx context.Context) (lfs.OID, int64, error) {
	if ctx == nil {
		panic("lfsmem: nil context.Context in IncompleteLease.HashExisting is misuse")
	}
	if err := ctx.Err(); err != nil {
		return lfs.OID{}, 0, err
	}
	l.mu.Lock()
	snap := bytes.Clone(l.buf)
	l.mu.Unlock()
	pair, err := lfs.HashBytes(snap)
	if err != nil {
		return lfs.OID{}, 0, err
	}
	return pair.OID, pair.Size, nil
}

func (l *memIncompleteLease) Reset() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return io.ErrClosedPipe
	}
	l.buf = l.buf[:0]
	return nil
}

func (l *memIncompleteLease) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return 0, io.ErrClosedPipe
	}
	if int64(len(p)) > lfs.MaxPayloadHashDomainBytes-int64(len(l.buf)) {
		return 0, &lfs.InvalidOptionsError{
			Op:     "incomplete-write",
			Option: "Size",
			Reason: "incomplete payload exceeds SHA-256 message domain (< 2^61 bytes)",
		}
	}
	l.buf = append(l.buf, p...)
	return len(p), nil
}

func (l *memIncompleteLease) PublishVerified(ctx context.Context, expected lfs.PayloadPair, bounds lfs.IOBounds) (lfs.PutPayloadResult, error) {
	if ctx == nil {
		panic("lfsmem: nil context.Context in IncompleteLease.PublishVerified is misuse")
	}
	if err := expected.ValidateForStorage("incomplete-publish"); err != nil {
		return lfs.PutPayloadResult{}, err
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return lfs.PutPayloadResult{}, io.ErrClosedPipe
	}
	snap := bytes.Clone(l.buf)
	l.closed = true
	l.mu.Unlock()

	pair, err := lfs.ConsumeAndVerifyInput(ctx, "incomplete-publish", bytes.NewReader(snap), expected, bounds, nil)
	if err != nil {
		l.store.mu.Lock()
		delete(l.store.incomplete, l.oid)
		l.store.mu.Unlock()
		return lfs.PutPayloadResult{}, err
	}

	var res lfs.PutPayloadResult
	_ = l.store.withCollectionLock(ctx, func() error {
		l.store.mu.Lock()
		delete(l.store.incomplete, l.oid)
		res = l.store.publishVerifiedLocked(pair, snap, lfs.PutPayloadOptions{
			Expected: expected,
			Bounds:   bounds,
		})
		l.store.mu.Unlock()
		return nil
	})
	return res, nil
}

func (l *memIncompleteLease) CloseRetain() error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil
	}
	snap := bytes.Clone(l.buf)
	l.closed = true
	l.mu.Unlock()

	l.store.mu.Lock()
	if len(snap) == 0 {
		delete(l.store.incomplete, l.oid)
	} else {
		l.store.incomplete[l.oid] = &incompleteRecord{data: snap, inUse: false}
	}
	l.store.mu.Unlock()
	return nil
}

func (l *memIncompleteLease) Abandon() error {
	l.mu.Lock()
	l.closed = true
	l.buf = nil
	l.mu.Unlock()

	l.store.mu.Lock()
	delete(l.store.incomplete, l.oid)
	l.store.mu.Unlock()
	return nil
}
