package multi

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
)

// StagingBase is the narrow target store capability required by [StagingOverlay].
type StagingBase interface {
	object.Formatter
	object.Checker
	object.Reader
	object.Persister
}

type stagingBaseTier struct {
	base StagingBase
}

func (t stagingBaseTier) Format() object.Format      { return t.base.Format() }
func (t stagingBaseTier) UnwrapStore() object.Reader { return t.base }
func (t stagingBaseTier) Has(ctx context.Context, id object.ID) (bool, error) {
	return t.base.Has(ctx, id)
}

func (t stagingBaseTier) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return t.base.Object(ctx, id)
}

func (t stagingBaseTier) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	if pr, ok := object.UnwrapAs[object.PrefixResolver](t.base); ok {
		return pr.ResolvePrefix(ctx, hexPrefix)
	}
	norm, err := object.AdmitResolvePrefix(ctx, t.base.Format(), 0, hexPrefix)
	if err != nil {
		return object.ID{}, err
	}
	if sc, ok := object.UnwrapAs[object.Scanner](t.base); ok {
		var matches []object.ID
		if err := sc.Each(ctx, func(id object.ID) error {
			if object.MatchesPrefix(id, norm) {
				matches = append(matches, id)
			}
			return nil
		}); err != nil {
			return object.ID{}, err
		}
		object.SortIDs(matches)
		if len(matches) == 0 {
			return object.ID{}, &object.MissingObjectError{}
		}
		if len(matches) > 1 {
			return object.ID{}, &object.AmbiguousPrefixError{Prefix: hexPrefix, Candidates: matches}
		}
		return matches[0], nil
	}
	if len(norm) == t.base.Format().HexSize() {
		id, pErr := object.ParseID(t.base.Format(), norm)
		if pErr == nil && !id.IsNull() {
			has, hErr := t.base.Has(ctx, id)
			if hErr != nil {
				return object.ID{}, hErr
			}
			if has {
				return id, nil
			}
		}
		return object.ID{}, &object.MissingObjectError{ID: id}
	}
	return object.ID{}, &object.CapabilityUnavailableError{
		Capability: "object.PrefixResolver",
		Subject:    "multi.StagingOverlay",
	}
}

func (t stagingBaseTier) Each(ctx context.Context, fn func(object.ID) error) error {
	if sc, ok := object.UnwrapAs[object.Scanner](t.base); ok {
		return sc.Each(ctx, fn)
	}
	return checkContext(ctx)
}

type (
	stagingShallowSource struct {
		src shallow.Source
	}
	stagingActiveShallowSource struct {
		src shallow.ActiveSource
	}
	stagingPromisorSource struct {
		src promisor.Source
	}
	stagingPromisorChecker struct {
		pc promisor.Checker
	}
	stagingPromisorEvidence struct {
		pec promisor.EvidenceProvider
	}
	stagingPromisorConfigured struct {
		pcr promisor.ConfiguredReporter
	}
)

func (s stagingShallowSource) ShallowBoundary(ctx context.Context) ([]object.ID, error) {
	return s.src.ShallowBoundary(ctx)
}

func (s stagingActiveShallowSource) LookupActiveShallowBoundary(ctx context.Context) ([]object.ID, error) {
	return s.src.LookupActiveShallowBoundary(ctx)
}

func (s stagingPromisorSource) PromisorObjects(ctx context.Context) ([]object.ID, error) {
	return s.src.PromisorObjects(ctx)
}

func (s stagingPromisorSource) PromisedIDs(ctx context.Context) ([]object.ID, error) {
	return s.src.PromisedIDs(ctx)
}

func (s stagingPromisorChecker) IsPromised(ctx context.Context, id object.ID) (object.ID, bool, error) {
	return s.pc.IsPromised(ctx, id)
}

func (s stagingPromisorEvidence) HasPromisorEvidence(ctx context.Context) (string, bool, error) {
	return s.pec.HasPromisorEvidence(ctx)
}

func (s stagingPromisorConfigured) PromisorConfigured() bool {
	return s.pcr.PromisorConfigured()
}

type activeStagingStore struct {
	base     object.Store
	fallback StagingBase
	closed   atomic.Bool
}

func (s *activeStagingStore) Format() object.Format { return s.base.Format() }

func (s *activeStagingStore) UnwrapStore() object.Reader {
	if s.closed.Load() {
		return nil
	}
	return s.base
}

func (s *activeStagingStore) InterceptedCapabilities() []any {
	if s.closed.Load() || s.fallback == nil {
		return nil
	}
	var caps []any
	if _, hasOnStaging := object.UnwrapAs[shallow.Source](s.base); !hasOnStaging {
		if src, ok := object.UnwrapAs[shallow.Source](s.fallback); ok {
			caps = append(caps, stagingShallowSource{src: src})
		}
	}
	if _, hasOnStaging := object.UnwrapAs[shallow.ActiveSource](s.base); !hasOnStaging {
		if ass, ok := object.UnwrapAs[shallow.ActiveSource](s.fallback); ok {
			caps = append(caps, stagingActiveShallowSource{src: ass})
		}
	}
	if _, hasOnStaging := object.UnwrapAs[promisor.Source](s.base); !hasOnStaging {
		if src, ok := object.UnwrapAs[promisor.Source](s.fallback); ok {
			caps = append(caps, stagingPromisorSource{src: src})
		}
	}
	if _, hasOnStaging := object.UnwrapAs[promisor.Checker](s.base); !hasOnStaging {
		if pc, ok := object.UnwrapAs[promisor.Checker](s.fallback); ok {
			caps = append(caps, stagingPromisorChecker{pc: pc})
		}
	}
	if _, hasOnStaging := object.UnwrapAs[promisor.EvidenceProvider](s.base); !hasOnStaging {
		if pec, ok := object.UnwrapAs[promisor.EvidenceProvider](s.fallback); ok {
			caps = append(caps, stagingPromisorEvidence{pec: pec})
		}
	}
	if _, hasOnStaging := object.UnwrapAs[promisor.ConfiguredReporter](s.base); !hasOnStaging {
		if pcr, ok := object.UnwrapAs[promisor.ConfiguredReporter](s.fallback); ok {
			caps = append(caps, stagingPromisorConfigured{pcr: pcr})
		}
	}
	return caps
}

func (s *activeStagingStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if s.closed.Load() {
		if err := object.AdmitLookup(ctx, s.base.Format(), id); err != nil {
			return false, err
		}
		return false, nil
	}
	return s.base.Has(ctx, id)
}

func (s *activeStagingStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if s.closed.Load() {
		if err := object.AdmitLookup(ctx, s.base.Format(), id); err != nil {
			return nil, err
		}
		return nil, &object.MissingObjectError{ID: id}
	}
	return s.base.Object(ctx, id)
}

func (s *activeStagingStore) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	if s.closed.Load() {
		if _, err := object.AdmitResolvePrefix(ctx, s.base.Format(), 0, hexPrefix); err != nil {
			return object.ID{}, err
		}
		return object.ID{}, &object.MissingObjectError{}
	}
	return s.base.ResolvePrefix(ctx, hexPrefix)
}

func (s *activeStagingStore) Each(ctx context.Context, fn func(object.ID) error) error {
	if fn == nil {
		panic("multi: nil callback in Each is misuse")
	}
	if s.closed.Load() {
		return checkContext(ctx)
	}
	return s.base.Each(ctx, fn)
}

func (s *activeStagingStore) Persist(ctx context.Context, objs ...object.Object) error {
	if s.closed.Load() {
		return &object.CapabilityUnavailableError{Capability: "active-staging-overlay", Subject: "StagingOverlay.View"}
	}
	return s.base.Persist(ctx, objs...)
}

// StagingOverlay provides a quarantine staging overlay over a target base store
// backed by a caller-supplied staging [object.Store].
type StagingOverlay struct {
	mu           sync.Mutex
	base         StagingBase
	stagingStore object.Store
	activeStore  *activeStagingStore
	unionView    *Store
	closed       bool
}

// NewStagingOverlay creates a quarantine [StagingOverlay] over base using an
// explicit staging [object.Store].
func NewStagingOverlay(base StagingBase, staging object.Store) (*StagingOverlay, error) {
	if base == nil {
		panic("multi: nil base Store in NewStagingOverlay is misuse")
	}
	if staging == nil {
		panic("multi: nil staging Store in NewStagingOverlay is misuse")
	}
	if object.SameReader(base, staging) {
		return nil, &object.CapabilityUnavailableError{Capability: "distinct-staging-store", Subject: "NewStagingOverlay"}
	}
	if !base.Format().Valid() {
		return nil, &object.InvalidIDError{Format: base.Format()}
	}
	if !staging.Format().Valid() {
		return nil, &object.InvalidIDError{Format: staging.Format()}
	}
	if staging.Format() != base.Format() {
		return nil, &object.FormatMismatchError{Expected: base.Format(), Actual: staging.Format()}
	}
	active := &activeStagingStore{base: staging, fallback: base}
	tier, ok := base.(ReadTier)
	if !ok {
		tier = stagingBaseTier{base: base}
	}
	u, err := NewStore(active, tier)
	if err != nil {
		return nil, err
	}
	return &StagingOverlay{base: base, stagingStore: staging, activeStore: active, unionView: u}, nil
}

// View returns the union [object.Store] view combining staged objects over base.
func (o *StagingOverlay) View() object.Store {
	if o == nil || o.unionView == nil {
		return nil
	}
	return o.unionView
}

// StagingStore returns the underlying staging [object.Store].
func (o *StagingOverlay) StagingStore() object.Store {
	if o == nil || o.stagingStore == nil {
		return nil
	}
	return o.stagingStore
}

// Commit verifies every staged object in the quarantine overlay and migrates all staged objects into base.
func (o *StagingOverlay) Commit(ctx context.Context) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return &object.CapabilityUnavailableError{Capability: "active-staging-overlay", Subject: "StagingOverlay.Commit"}
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	verifying := object.NewVerifyingReader(o.stagingStore)
	var stagedObjs []object.Object
	err := o.stagingStore.Each(ctx, func(id object.ID) error {
		obj, oErr := verifying.Object(ctx, id)
		if oErr != nil {
			return oErr
		}
		if _, rErr := object.ReadAll(ctx, obj); rErr != nil {
			return rErr
		}
		rawObj, oErr := o.stagingStore.Object(ctx, id)
		if oErr != nil {
			return oErr
		}
		stagedObjs = append(stagedObjs, rawObj)
		return nil
	})
	if err != nil {
		return err
	}
	if len(stagedObjs) > 0 {
		if err := o.base.Persist(ctx, stagedObjs...); err != nil {
			return err
		}
	}
	o.discardLocked()
	return nil
}

// Discard abandons all staged objects in the quarantine overlay without publishing them to the base store.
func (o *StagingOverlay) Discard() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.discardLocked()
}

func (o *StagingOverlay) discardLocked() {
	o.closed = true
	o.activeStore.closed.Store(true)
	del, ok := object.UnwrapAs[object.Deleter](o.stagingStore)
	if !ok {
		return
	}
	var ids []object.ID
	_ = o.stagingStore.Each(context.Background(), func(id object.ID) error {
		ids = append(ids, id)
		return nil
	})
	if len(ids) > 0 {
		_ = del.Delete(context.Background(), ids...)
	}
}
