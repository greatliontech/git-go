// Package idxmem provides a concurrency-safe in-memory realization of [index.Store]
// supporting optimistic snapshot replacement ([Store.ReplaceIndex]) and
// exclusive writer leases ([Store.LockIndex]).
package idxmem

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"sync"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
)

var (
	errStoreClosed   = fmt.Errorf("index store is closed: %w", fs.ErrClosed)
	errLeaseReleased = errors.New("index lease is no longer held")
)

// Options configures an in-memory index [Store].
type Options struct {
	Validator index.EntryValidator
	WaitBound time.Duration
	Now       func() time.Time
	Initial   *index.Index
	Present   bool
}

// DefaultOptions returns standard [Options] for [New].
func DefaultOptions() Options {
	return Options{}
}

// Store is an in-memory [index.Store].
type Store struct {
	format    object.Format
	validator index.EntryValidator
	waitBound time.Duration
	now       func() time.Time

	leaseCh chan struct{}
	mu      sync.RWMutex
	snap    index.Snapshot
	closed  bool
}

var (
	_ index.Store             = (*Store)(nil)
	_ index.WaitBounder       = (*Store)(nil)
	_ index.PathProvider      = (*Store)(nil)
	_ index.ValidatorProvider = (*Store)(nil)
)

func snapshotWithOptionalMTime(idx *index.Index, present bool, nowFn func() time.Time) index.Snapshot {
	snap := index.Snapshot{
		Index:   idx,
		Present: present,
	}
	if present && nowFn != nil {
		now := nowFn().UTC()
		snap.MTimeSec = uint32(now.Unix())
		snap.MTimeNsec = uint32(now.Nanosecond())
		snap.HasMTime = true
	}
	return snap
}

// New constructs an in-memory [Store] for format with opts, rejecting an
// invalid format, a negative WaitBound, or an Initial index with a mismatched
// format.
func New(format object.Format, opts Options) (*Store, error) {
	if !format.Valid() {
		return nil, &index.InvalidOptionError{
			Field:  "Format",
			Reason: fmt.Sprintf("invalid object format %v", format),
			Err:    &object.InvalidIDError{Format: format},
		}
	}
	if opts.WaitBound < 0 {
		return nil, &index.InvalidOptionError{
			Field:  "WaitBound",
			Reason: fmt.Sprintf("negative wait bound %v", opts.WaitBound),
		}
	}
	var initial *index.Index
	if opts.Initial != nil {
		if opts.Initial.Format() != format {
			return nil, &object.FormatMismatchError{
				Expected: format,
				Actual:   opts.Initial.Format(),
			}
		}
		initial = opts.Initial.Clone()
		if opts.Validator != nil {
			allowSparseDirs := initial.HasSparseDirs()
			for _, e := range initial.Entries() {
				if err := index.ValidateEntry(e, format, allowSparseDirs, opts.Validator); err != nil {
					return nil, err
				}
			}
			for _, r := range initial.ResolveUndo() {
				if err := index.ValidateResolveUndoEntry(r, format, opts.Validator); err != nil {
					return nil, err
				}
			}
			if initial.Validator() == nil {
				initial.SetValidator(opts.Validator)
			}
		}
	} else {
		var err error
		initial, err = index.NewWithOptions(format, index.Options{Validator: opts.Validator})
		if err != nil {
			return nil, err
		}
	}
	leaseCh := make(chan struct{}, 1)
	leaseCh <- struct{}{}
	return &Store{
		format:    format,
		validator: opts.Validator,
		waitBound: opts.WaitBound,
		now:       opts.Now,
		leaseCh:   leaseCh,
		snap:      snapshotWithOptionalMTime(initial, opts.Present, opts.Now),
	}, nil
}

// Format returns the object hash format of s, or [object.FormatUnset] when s is
// nil or uninitialized.
func (s *Store) Format() object.Format {
	if s == nil || !s.format.Valid() {
		return object.FormatUnset
	}
	return s.format
}

// WaitBound returns the store's configured default lock wait bound.
func (s *Store) WaitBound() time.Duration {
	if s == nil {
		return 0
	}
	return s.waitBound
}

// IndexPath returns the logical index identifier ("index") for diagnostic errors.
func (s *Store) IndexPath() string {
	return "index"
}

// Validator returns the store's configured optional [index.EntryValidator].
func (s *Store) Validator() index.EntryValidator {
	if s == nil {
		return nil
	}
	return s.validator
}

// Close marks the store closed.
func (s *Store) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return nil
}

func (s *Store) cloneSnapshotLocked() index.Snapshot {
	cp := s.snap
	if cp.Index != nil {
		cp.Index = cp.Index.Clone()
	} else {
		idx, err := index.NewWithOptions(s.Format(), index.Options{Validator: s.validator})
		if err != nil {
			idx = index.New(s.Format())
		}
		cp.Index = idx
	}
	return cp
}

// ReadIndex returns a detached snapshot of the current in-memory index.
func (s *Store) ReadIndex(ctx context.Context) (index.Snapshot, error) {
	if ctx == nil {
		panic("idxmem: nil context.Context in Store.ReadIndex is misuse")
	}
	if err := ctx.Err(); err != nil {
		return index.Snapshot{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return index.Snapshot{}, &index.StorageFailureError{Path: "index", Op: "read", Err: errStoreClosed}
	}
	return s.cloneSnapshotLocked(), nil
}

func (s *Store) validateCandidate(next *index.Index) error {
	if next == nil {
		return &index.InvalidEntryError{Reason: "nil replacement index"}
	}
	if next.Format() != s.Format() {
		return &index.InvalidEntryError{
			Reason: fmt.Sprintf("replacement index format %v does not match store format %v", next.Format(), s.Format()),
		}
	}
	allowSparseDirs := next.HasSparseDirs()
	for _, e := range next.Entries() {
		if err := index.ValidateEntry(e, s.Format(), allowSparseDirs, s.validator); err != nil {
			return err
		}
	}
	for _, r := range next.ResolveUndo() {
		if err := index.ValidateResolveUndoEntry(r, s.Format(), s.validator); err != nil {
			return err
		}
	}
	return nil
}

// LockIndex acquires exclusive writer access on s within waitBound and returns
// a [index.Lease] holding the current snapshot.
func (s *Store) LockIndex(ctx context.Context, waitBound time.Duration) (index.Lease, error) {
	if ctx == nil {
		panic("idxmem: nil context.Context in Store.LockIndex is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if waitBound < 0 {
		return nil, &index.InvalidOptionError{
			Field:  "WaitBound",
			Reason: fmt.Sprintf("negative wait bound %v", waitBound),
		}
	}
	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()
	if closed {
		return nil, &index.StorageFailureError{Path: "index.lock", Op: "lock", Err: errStoreClosed}
	}

	if err := s.acquireToken(ctx, waitBound); err != nil {
		return nil, err
	}

	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		s.releaseToken()
		return nil, &index.StorageFailureError{Path: "index.lock", Op: "lock", Err: errStoreClosed}
	}
	snap := s.cloneSnapshotLocked()
	s.mu.RUnlock()

	return &memLease{
		store: s,
		snap:  snap,
		held:  true,
	}, nil
}

// ReplaceIndex atomically replaces the stored index if the current state agrees
// by value and presence with base.
func (s *Store) ReplaceIndex(ctx context.Context, base index.Snapshot, next *index.Index) (index.Snapshot, error) {
	if ctx == nil {
		panic("idxmem: nil context.Context in Store.ReplaceIndex is misuse")
	}
	if err := ctx.Err(); err != nil {
		return index.Snapshot{}, err
	}
	if err := s.validateCandidate(next); err != nil {
		return index.Snapshot{}, err
	}
	lease, err := s.LockIndex(ctx, s.waitBound)
	if err != nil {
		return index.Snapshot{}, err
	}
	defer func() {
		_ = lease.Rollback()
	}()

	if !index.SnapshotEqualValue(lease.Snapshot(), base) {
		return index.Snapshot{}, &index.ReplacedError{
			Path:   "index",
			Reason: "persisted index changed since snapshot was taken",
		}
	}
	return lease.Commit(ctx, next)
}

func (s *Store) acquireToken(ctx context.Context, waitBound time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.leaseCh:
		return nil
	default:
	}
	if waitBound == 0 {
		return &index.LockHeldError{Path: "index.lock"}
	}
	timer := time.NewTimer(waitBound)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.leaseCh:
		return nil
	case <-timer.C:
		return &index.LockHeldError{Path: "index.lock"}
	}
}

func (s *Store) releaseToken() {
	s.leaseCh <- struct{}{}
}

type memLease struct {
	mu    sync.Mutex
	store *Store
	snap  index.Snapshot
	held  bool
}

func (l *memLease) Snapshot() index.Snapshot {
	l.mu.Lock()
	defer l.mu.Unlock()
	cp := l.snap
	if cp.Index != nil {
		cp.Index = cp.Index.Clone()
	}
	return cp
}

func (l *memLease) Commit(ctx context.Context, next *index.Index) (index.Snapshot, error) {
	if ctx == nil {
		panic("idxmem: nil context.Context in Lease.Commit is misuse")
	}
	if err := ctx.Err(); err != nil {
		return index.Snapshot{}, err
	}
	if err := l.store.validateCandidate(next); err != nil {
		return index.Snapshot{}, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.held {
		return index.Snapshot{}, &index.StorageFailureError{Path: "index.lock", Op: "commit", Err: errLeaseReleased}
	}

	cloned := next.Clone()
	if l.store.validator != nil && cloned.Validator() == nil {
		cloned.SetValidator(l.store.validator)
	}
	committed := snapshotWithOptionalMTime(cloned, true, l.store.now)

	l.store.mu.Lock()
	if l.store.closed {
		l.store.mu.Unlock()
		l.held = false
		l.store.releaseToken()
		return index.Snapshot{}, &index.StorageFailureError{Path: "index", Op: "commit", Err: errStoreClosed}
	}
	l.store.snap = committed
	out := l.store.cloneSnapshotLocked()
	l.store.mu.Unlock()

	l.held = false
	l.store.releaseToken()
	return out, nil
}

func (l *memLease) Rollback() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.held {
		return nil
	}
	l.held = false
	l.store.releaseToken()
	return nil
}
