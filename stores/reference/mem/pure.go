package refmem

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// PureStore is a concurrent in-memory ref-only [reference.Store] with zero
// reflog capabilities. It can be used standalone or composed with
// [github.com/greatliontech/git-go/reference/reflog.Attach] or a custom audit backend.
type PureStore struct {
	format      object.Format
	props       reference.StoreProperties
	validator   reference.Validator
	lockTimeout time.Duration
	refs        *atomic.Pointer[map[string]reference.SnapshotEntry]
	writeLock   chan struct{}
}

var (
	_ reference.Store                 = (*PureStore)(nil)
	_ reference.PeeledScanner         = (*PureStore)(nil)
	_ reference.PropertyReporter      = (*PureStore)(nil)
	_ reference.ValidatorReporter     = (*PureStore)(nil)
	_ reference.ValidatorBindable     = (*PureStore)(nil)
	_ reference.RawViewProvider       = (*PureStore)(nil)
	_ reference.StoreIdentityReporter = (*PureStore)(nil)
	_ reference.ObjectIndexReader     = (*PureStore)(nil)
)

// NewPure constructs an empty ref-only in-memory [PureStore] for format
// configured with opts.
func NewPure(format object.Format, opts Options) (*PureStore, error) {
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	refsPtr := &atomic.Pointer[map[string]reference.SnapshotEntry]{}
	initRefs := make(map[string]reference.SnapshotEntry)
	refsPtr.Store(&initRefs)

	return &PureStore{
		format: format,
		props: reference.StoreProperties{
			AtomicScope:           reference.AtomicWholeStore,
			ScanSnapshot:          true,
			CaseConflictsPossible: opts.CaseConflictsPossible,
		},
		validator:   reference.NormalizeValidator(opts.Validator),
		lockTimeout: opts.LockTimeout,
		refs:        refsPtr,
		writeLock:   make(chan struct{}, 1),
	}, nil
}

// Format returns the repository object hash format of p.
func (p *PureStore) Format() object.Format { return p.format }

// Properties reports the behavioral guarantees of p.
func (p *PureStore) Properties() reference.StoreProperties {
	pr := p.props
	pr.RefusedTransitions = slices.Clone(pr.RefusedTransitions)
	return pr
}

// Validator returns the active [reference.Validator] bound to p, if any.
func (p *PureStore) Validator() reference.Validator { return p.validator }

// WithValidator returns a shallow view over the same underlying in-memory state
// with v bound.
func (p *PureStore) WithValidator(v reference.Validator) reference.Store {
	cp := *p
	cp.validator = reference.NormalizeValidator(v)
	return &cp
}

// RawStore returns an unfiltered wire-only [reference.Store] view over p.
func (p *PureStore) RawStore() reference.Store { return p.WithValidator(nil) }

// StoreIdentity returns the underlying state pointer identifying p across
// shallow validator views.
func (p *PureStore) StoreIdentity() reference.StoreID { return reference.StoreIDFrom(p.refs) }

func (p *PureStore) injectBroken(rawName, detail string, rawBytes []byte) {
	p.writeLock <- struct{}{}
	defer func() { <-p.writeLock }()

	cur := *p.refs.Load()
	next := maps.Clone(cur)
	if next == nil {
		next = make(map[string]reference.SnapshotEntry)
	}
	next[rawName] = reference.SnapshotEntry{
		Broken:       true,
		BrokenDetail: detail,
		RawBytes:     slices.Clone(rawBytes),
	}
	p.refs.Store(&next)
}

func checkContext(ctx context.Context) error {
	if ctx == nil {
		panic("refmem: nil context.Context is misuse")
	}
	return ctx.Err()
}

func (p *PureStore) acquireWriter(ctx context.Context, resource string, override opt.Val[time.Duration]) (func(), error) {
	if d, ok := override.Get(); ok {
		if d < 0 {
			return nil, &reference.StorageFailureError{Op: "validate-lock-timeout", Err: errors.New("negative lock timeout")}
		}
		return reference.AcquireChannelLock(ctx, p.writeLock, d, resource, "")
	}
	if p.lockTimeout >= 0 {
		return reference.AcquireChannelLock(ctx, p.writeLock, p.lockTimeout, resource, "")
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	makeRelease := func() func() {
		var once sync.Once
		return func() {
			once.Do(func() { <-p.writeLock })
		}
	}
	select {
	case p.writeLock <- struct{}{}:
		return makeRelease(), nil
	default:
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case p.writeLock <- struct{}{}:
		return makeRelease(), nil
	}
}

// Lookup returns the stored direct or symbolic value of name without following it.
func (p *PureStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if ctx == nil {
		panic("refmem: nil context.Context in Lookup is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpLookup, name, p.validator); err != nil {
		return reference.Value{}, err
	}
	if err := checkContext(ctx); err != nil {
		return reference.Value{}, err
	}

	refs := *p.refs.Load()
	entry, ok := refs[name.String()]
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	var err error
	entry, err = reference.EffectiveSnapshotEntry(ctx, name.String(), entry, p.validator)
	if err != nil {
		return reference.Value{}, err
	}
	if entry.Broken {
		return reference.Value{}, &reference.CorruptError{Location: name.String(), Detail: entry.BrokenDetail}
	}
	return entry.Value, nil
}

// Each scans all references matching prefix from one consistent snapshot moment
// in unsigned-byte Name order.
func (p *PureStore) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if ctx == nil {
		panic("refmem: nil context.Context in Each is misuse")
	}
	if fn == nil {
		panic("refmem: nil callback in Each is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return err
	}

	refs := *p.refs.Load()
	keys := make([]string, 0, len(refs))
	for k, entry := range refs {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		if !entry.Broken && !reference.IncludeInScan(p.validator, k) {
			continue
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)

	for _, k := range keys {
		if err := checkContext(ctx); err != nil {
			return err
		}
		entry := refs[k]
		vName, nErr := reference.NewName(k)
		if nErr != nil {
			detail := entry.BrokenDetail
			if detail == "" {
				detail = nErr.Error()
			}
			if err := fn(reference.Ref{
				Name:         k,
				Broken:       true,
				BrokenDetail: detail,
				RawBytes:     slices.Clone(entry.RawBytes),
			}); err != nil {
				return err
			}
			continue
		}
		if vErr := reference.ValidateName(ctx, reference.ValidateOpLookup, vName, p.validator); vErr != nil {
			if !errors.Is(vErr, reference.ErrInvalidName) {
				return vErr
			}
			detail := entry.BrokenDetail
			if detail == "" {
				detail = vErr.Error()
			}
			if err := fn(reference.Ref{
				Name:         k,
				Broken:       true,
				BrokenDetail: detail,
				RawBytes:     slices.Clone(entry.RawBytes),
			}); err != nil {
				return err
			}
			continue
		}
		var eErr error
		entry, eErr = reference.EffectiveSnapshotEntry(ctx, k, entry, p.validator)
		if eErr != nil {
			return eErr
		}
		if entry.Broken {
			if fnErr := fn(reference.Ref{
				Name:         k,
				ValidName:    vName,
				Broken:       true,
				BrokenDetail: entry.BrokenDetail,
				RawBytes:     slices.Clone(entry.RawBytes),
			}); fnErr != nil {
				return fnErr
			}
			continue
		}
		if err := fn(reference.Ref{
			Name:      k,
			ValidName: vName,
			Value:     entry.Value,
		}); err != nil {
			return err
		}
	}
	return nil
}

// EachPeeled scans all references matching prefix from one consistent snapshot
// moment in unsigned-byte Name order, preserving peeled tag target object IDs
// carried on direct values (implementing [reference.PeeledScanner]).
func (p *PureStore) EachPeeled(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if ctx == nil {
		panic("refmem: nil context.Context in EachPeeled is misuse")
	}
	if fn == nil {
		panic("refmem: nil callback in EachPeeled is misuse")
	}
	return reference.EachPeeledValidated(ctx, p.validator, prefix, func(emit func(reference.Ref) error) error {
		refs := *p.refs.Load()
		keys := make([]string, 0, len(refs))
		for k := range refs {
			if strings.HasPrefix(k, prefix) {
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
		for _, k := range keys {
			if err := checkContext(ctx); err != nil {
				return err
			}
			entry := refs[k]
			if entry.Broken {
				if err := emit(reference.Ref{
					Name:         k,
					Broken:       true,
					BrokenDetail: entry.BrokenDetail,
					RawBytes:     slices.Clone(entry.RawBytes),
				}); err != nil {
					return err
				}
				continue
			}
			if err := emit(reference.Ref{
				Name:  k,
				Value: entry.Value,
			}); err != nil {
				return err
			}
		}
		return nil
	}, fn)
}

// Update validates and atomically applies batch.
func (p *PureStore) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	if ctx == nil {
		panic("refmem: nil context.Context in Update is misuse")
	}

	preSnap := *p.refs.Load()
	if err := reference.ValidateBatchOperandNames(ctx, batch.Updates, p.validator, func(raw string) (bool, error) {
		return p.isBrokenStoredForDelete(context.WithoutCancel(ctx), preSnap, raw)
	}); err != nil {
		return reference.BatchResult{}, err
	}
	if d, ok := batch.LockTimeout.Get(); ok && d < 0 {
		err := &reference.StorageFailureError{Op: "validate-lock-timeout", Err: errors.New("negative lock timeout")}
		if len(batch.Updates) > 0 {
			return reference.BatchResult{}, reference.AttachBatchError(err, batch.Updates, 0, nil, "")
		}
		return reference.BatchResult{}, err
	}
	if err := checkContext(ctx); err != nil {
		return reference.BatchResult{}, err
	}

	var sess *reference.TransactionSession
	sess, ctx = reference.EnsureTransactionSession(ctx, batch)
	if res, err := sess.Preparing(ctx, "refmem-update-after-preparing"); err != nil {
		return res, err
	}

	unlock, err := p.acquireWriter(ctx, "mem-writer", batch.LockTimeout)
	if err != nil {
		noteErr := sess.AbortInitial(ctx)
		if len(batch.Updates) > 0 {
			return reference.BatchResult{NotificationErr: noteErr}, reference.AttachBatchError(err, batch.Updates, 0, nil, "")
		}
		return reference.BatchResult{NotificationErr: noteErr}, err
	}
	defer unlock()

	cur := *p.refs.Load()
	planRefs, snapErr := p.snapshotForPlan(ctx, cur)
	if snapErr != nil {
		unlock()
		noteErr := sess.AbortInitial(ctx)
		return reference.BatchResult{NotificationErr: noteErr}, snapErr
	}
	planned, err := reference.PlanBatch(ctx, p.format, p.props, planRefs, batch, p.validator)
	if err != nil {
		unlock()
		noteErr := sess.AbortInitial(ctx)
		return reference.BatchResult{Profile: planned.Profile, NotificationErr: noteErr}, err
	}

	if res, err := sess.Prepared(ctx, planned.TxUpdates, []string{"mem-writer"}, nil, "refmem-update-before-commit", unlock); err != nil {
		return res, err
	}

	next := maps.Clone(cur)
	if next == nil {
		next = make(map[string]reference.SnapshotEntry)
	}
	for _, out := range planned.Outcomes {
		if !out.Applied {
			continue
		}
		tStr := out.Target.String()
		switch out.Update.New.Kind() {
		case reference.UpdateDelete:
			delete(next, tStr)
		case reference.UpdateSet:
			next[tStr] = reference.SnapshotEntry{Value: out.Update.New.Value()}
		}
	}

	p.refs.Store(&next)
	unlock()

	noteErr := sess.Commit(ctx, planned.TxUpdates)
	return reference.BatchResult{
		Profile:         planned.Profile,
		Outcomes:        planned.Outcomes,
		Effects:         planned.Effects,
		NotificationErr: noteErr,
	}, nil
}

// RefsForObject returns all reference names whose Direct TargetID or PeeledID
// equals id, in unsigned-byte Name order (implementing [reference.ObjectIndexReader]).
func (p *PureStore) RefsForObject(ctx context.Context, id object.ID) ([]reference.Name, error) {
	if ctx == nil {
		panic("refmem: nil context.Context in RefsForObject is misuse")
	}
	if err := object.AdmitLookup(ctx, p.format, id); err != nil {
		return nil, err
	}
	refs := *p.refs.Load()
	var keys []string
	for k, entry := range refs {
		if entry.Broken || !entry.Value.IsDirect() || !reference.IncludeInScan(p.validator, k) {
			continue
		}
		peeled, hasPeeled := entry.Value.PeeledID()
		if entry.Value.TargetID() == id || (hasPeeled && peeled == id) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	out := make([]reference.Name, 0, len(keys))
	for _, k := range keys {
		n, err := reference.NewName(k)
		if err != nil {
			continue
		}
		if vErr := reference.ValidateName(ctx, reference.ValidateOpLookup, n, p.validator); vErr != nil {
			if errors.Is(vErr, reference.ErrInvalidName) {
				continue
			}
			return nil, vErr
		}
		out = append(out, n)
	}
	return out, nil
}

func (p *PureStore) projectEntryForPlan(ctx context.Context, raw string, e reference.SnapshotEntry) (reference.SnapshotEntry, error) {
	if e.Broken {
		return e, nil
	}
	excluded := !reference.IncludeInScan(p.validator, raw)
	nObj, nErr := reference.NewName(raw)
	if nErr != nil {
		return reference.SnapshotEntry{
			Broken:           true,
			ExcludedFromEach: excluded,
			BrokenDetail:     nErr.Error(),
			RawBytes:         slices.Clone(e.RawBytes),
		}, nil
	}
	if vErr := reference.ValidateName(ctx, reference.ValidateOpLookup, nObj, p.validator); vErr != nil {
		if !errors.Is(vErr, reference.ErrInvalidName) {
			return reference.SnapshotEntry{}, vErr
		}
		return reference.SnapshotEntry{
			Broken:           true,
			ExcludedFromEach: excluded,
			BrokenDetail:     vErr.Error(),
			RawBytes:         slices.Clone(e.RawBytes),
		}, nil
	}
	e.ExcludedFromEach = excluded
	return e, nil
}

func (p *PureStore) isBrokenStoredForDelete(ctx context.Context, refs map[string]reference.SnapshotEntry, raw string) (bool, error) {
	e, ok := refs[raw]
	if !ok {
		return false, nil
	}
	pe, err := p.projectEntryForPlan(ctx, raw, e)
	if err != nil {
		return false, err
	}
	eff, err := reference.EffectiveSnapshotEntry(ctx, raw, pe, p.validator)
	if err != nil {
		return false, err
	}
	return eff.Broken && !eff.ExcludedFromEach, nil
}

func (p *PureStore) snapshotForPlan(ctx context.Context, refs map[string]reference.SnapshotEntry) (map[string]reference.SnapshotEntry, error) {
	out := make(map[string]reference.SnapshotEntry, len(refs))
	for k, e := range refs {
		pe, err := p.projectEntryForPlan(ctx, k, e)
		if err != nil {
			return nil, err
		}
		out[k] = pe
	}
	return out, nil
}
