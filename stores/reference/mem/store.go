// Package refmem implements in-memory [reference.Store] bricks with wait-free
// snapshot reads, atomic CAS batches, partial batches, transaction hooks, and
// optional Git reflog history ([Store] composed over [PureStore], [MemBackend],
// and [reflog.AttachWithOptions]), free of OS filesystem, lockfile, or
// validation-engine dependencies.
package refmem

import (
	"context"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
)

// Options configures a [Store] or [PureStore].
//
// Zero-value scalar fields carry literal semantics (including
// [reflog.RetentionNone] on `HistoryRetention`); pass [DefaultOptions] for
// standard in-memory history retention.
type Options struct {
	Validator             reference.Validator
	CaseConflictsPossible bool
	HistoryRetention      reflog.Retention
	MaxHistoryEntryBytes  int
	TrackedSymref         reference.Name
	RetargetSymref        reference.Name
	// LockTimeout bounds how long writer operations wait for the serialization
	// lock when no per-call LockTimeout override is supplied: 0 fails immediately
	// with [*reference.LockHeldError] on contention, > 0 waits up to LockTimeout,
	// and < 0 waits bounded only by ctx.Done() (matching [reflog.AttachOptions.LockTimeout]).
	LockTimeout time.Duration
}

// DefaultOptions returns standard [Options] with
// [reflog.RetentionSurvivesAllDeletes] history retention.
func DefaultOptions() Options {
	return Options{
		HistoryRetention: reflog.RetentionSurvivesAllDeletes,
	}
}

// Store is a concurrent in-memory [reference.Store] and [reflog.Store] composed
// over a [PureStore], a [MemBackend], and [reflog.AttachWithOptions].
type Store struct {
	pure     *PureStore
	backend  *MemBackend
	attached reflog.Store
}

var (
	_ reference.Store                 = (*Store)(nil)
	_ reference.PeeledScanner         = (*Store)(nil)
	_ reference.PropertyReporter      = (*Store)(nil)
	_ reference.ValidatorReporter     = (*Store)(nil)
	_ reference.ValidatorBindable     = (*Store)(nil)
	_ reference.RawViewProvider       = (*Store)(nil)
	_ reference.StoreIdentityReporter = (*Store)(nil)
	_ reference.ObjectIndexReader     = (*Store)(nil)
	_ reflog.Store                    = (*Store)(nil)
	_ reflog.PropertyReporter         = (*Store)(nil)
)

// New constructs an empty in-memory reference and reflog [Store] for format
// configured with opts.
func New(format object.Format, opts Options) (*Store, error) {
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	pureOpts := opts
	pureOpts.LockTimeout = -1
	pure, err := NewPure(format, pureOpts)
	if err != nil {
		return nil, err
	}
	backend, err := NewMemBackend(format, reflog.Properties{
		Retention:      opts.HistoryRetention,
		MaxEntryBytes:  opts.MaxHistoryEntryBytes,
		TrackedSymref:  opts.TrackedSymref,
		RetargetSymref: opts.RetargetSymref,
	})
	if err != nil {
		return nil, err
	}
	attached := reflog.AttachWithOptions(pure, backend, reflog.AttachOptions{
		LockTimeout: opts.LockTimeout,
	}).(reflog.Store)
	return &Store{
		pure:     pure,
		backend:  backend,
		attached: attached,
	}, nil
}

// Format returns the repository object hash format of s.
func (s *Store) Format() object.Format { return s.pure.Format() }

// Properties reports the behavioral guarantees of s.
func (s *Store) Properties() reference.StoreProperties { return s.pure.Properties() }

// ReflogProperties reports the reflog behavioral guarantees of s.
func (s *Store) ReflogProperties() reflog.Properties {
	return s.attached.(reflog.PropertyReporter).ReflogProperties()
}

// Validator returns the active [reference.Validator] bound to s, if any.
func (s *Store) Validator() reference.Validator { return s.pure.Validator() }

// WithValidator returns a shallow view over the same underlying in-memory
// state, using v for operand and value admission (implementing [reference.ValidatorBindable]).
func (s *Store) WithValidator(v reference.Validator) reference.Store {
	v = reference.NormalizeValidator(v)
	return &Store{
		pure:     s.pure.WithValidator(v).(*PureStore),
		backend:  s.backend,
		attached: s.attached.(reference.ValidatorBindable).WithValidator(v).(reflog.Store),
	}
}

// RawStore returns an unfiltered wire-only [reference.Store] view over the same
// underlying in-memory state without validator coercion (implementing
// [reference.RawViewProvider]).
func (s *Store) RawStore() reference.Store { return s.WithValidator(nil) }

// StoreIdentity returns the underlying state pointer identifying s across
// shallow validator views.
func (s *Store) StoreIdentity() reference.StoreID { return s.pure.StoreIdentity() }

func (s *Store) injectBroken(rawName, detail string, rawBytes []byte) {
	s.pure.injectBroken(rawName, detail, rawBytes)
}

// Lookup returns the stored direct or symbolic value of name without following it.
func (s *Store) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return s.pure.Lookup(ctx, name)
}

// Each scans all references matching prefix from one consistent snapshot moment
// in unsigned-byte Name order.
func (s *Store) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return s.pure.Each(ctx, prefix, fn)
}

// EachPeeled scans all references matching prefix from one consistent snapshot
// moment in unsigned-byte Name order, preserving peeled tag target object IDs
// carried on direct values (implementing [reference.PeeledScanner]).
func (s *Store) EachPeeled(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return s.pure.EachPeeled(ctx, prefix, fn)
}

// Update validates and atomically applies batch.
func (s *Store) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	return s.attached.(reference.Updater).Update(ctx, batch)
}

// RefsForObject returns all reference names whose Direct TargetID or PeeledID
// equals id, in unsigned-byte Name order (implementing [reference.ObjectIndexReader]).
func (s *Store) RefsForObject(ctx context.Context, id object.ID) ([]reference.Name, error) {
	return s.pure.RefsForObject(ctx, id)
}

// UpdateWithLog validates and atomically applies a [reflog.Batch] together with
// any co-committed reflog entries.
func (s *Store) UpdateWithLog(ctx context.Context, batch reflog.Batch) (reflog.BatchResult, error) {
	return s.attached.UpdateWithLog(ctx, batch)
}

// History returns name's reflog entries ordered newest-first.
func (s *Store) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	return s.attached.History(ctx, name)
}

// HasHistory reports whether a reflog exists for name, even if it has zero entries.
func (s *Store) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	return s.attached.HasHistory(ctx, name)
}

// HistoryNames returns all reference names holding a reflog in unsigned-byte order.
func (s *Store) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	return s.attached.HistoryNames(ctx)
}

// AppendHistory appends one normalized reflog entry without changing reference values.
func (s *Store) AppendHistory(ctx context.Context, req reflog.AppendRequest) error {
	return s.attached.AppendHistory(ctx, req)
}

// ImportHistory installs oldestFirst entries (preserving exact messages and empty logs)
// for store-to-store migration.
func (s *Store) ImportHistory(ctx context.Context, name reference.Name, oldestFirst []reflog.Entry) error {
	return s.attached.ImportHistory(ctx, name, oldestFirst)
}

// DeleteHistory deletes selected reflog entries (by ordinals or predicate) or
// removes the whole log, optionally relinking retained entries and updating the tip.
func (s *Store) DeleteHistory(ctx context.Context, req reflog.DeleteRequest) (reflog.Result, error) {
	return s.attached.DeleteHistory(ctx, req)
}

// TransferHistory renames or copies a direct reference together with its reflog.
func (s *Store) TransferHistory(ctx context.Context, req reflog.TransferRequest) (reflog.Result, error) {
	return s.attached.TransferHistory(ctx, req)
}
