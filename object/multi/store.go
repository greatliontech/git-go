// Package multi provides store-agnostic ordered read-only object unions ([Union]),
// writable composite object stores ([Store]), pluggable write routers
// ([WriteRouter]), quarantined batch staging overlays ([StagingOverlay]), and
// the objects/info/alternates wire codec, cycle-free graph resolution,
// optimistic editing, and dissociation ([ParseAlternates],
// [ResolveAlternatesGraph], [ApplyAlternateEdits], [Dissociate]).
//
// [StagingOverlay] delegates quarantined staging to a caller-supplied
// [object.Store] (such as an in-memory stores/object/mem store or an isolated
// disk quarantine directory) rather than embedding a dedicated in-memory map,
// so staging works identically across memory and on-disk backends.
package multi

import (
	"context"
	"errors"

	"github.com/greatliontech/git-go/object"
)

// WriteRouter persists a validated bottom-up batch of new objects into one or
// more writable tiers.
type WriteRouter interface {
	PersistBatch(ctx context.Context, batch []object.PersistEntry) error
}

// WriteRouterFunc adapts a function to [WriteRouter].
type WriteRouterFunc func(ctx context.Context, batch []object.PersistEntry) error

// PersistBatch invokes f(ctx, batch).
func (f WriteRouterFunc) PersistBatch(ctx context.Context, batch []object.PersistEntry) error {
	if f == nil {
		return &object.CapabilityUnavailableError{Capability: "Persister", Subject: "object/multi"}
	}
	return f(ctx, batch)
}

func persistEntriesToPersister(ctx context.Context, p object.Persister, batch []object.PersistEntry) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if len(batch) == 0 {
		return p.Persist(ctx)
	}
	leaves := make([]object.Object, len(batch))
	for i, entry := range batch {
		leaf, err := object.NewLazyObject(entry.Object.ID(), entry.Kind, object.NewBytesContent(entry.Data), nil)
		if err != nil {
			return err
		}
		leaves[i] = leaf
	}
	return p.Persist(ctx, leaves...)
}

// RouteToPersister returns a [WriteRouter] that writes every batch to p.
func RouteToPersister(p object.Persister) WriteRouter {
	if p == nil {
		panic("multi: nil Persister in RouteToPersister is misuse")
	}
	return WriteRouterFunc(func(ctx context.Context, batch []object.PersistEntry) error {
		return persistEntriesToPersister(ctx, p, batch)
	})
}

// RouteByBatchSize returns a [WriteRouter] that routes batches of length at most
// singleThreshold to single and larger batches to multiBatch. When
// singleThreshold <= 0, all non-empty batches are routed to multiBatch.
func RouteByBatchSize(single, multiBatch object.Persister, singleThreshold int) WriteRouter {
	if multiBatch == nil || (singleThreshold > 0 && single == nil) {
		panic("multi: nil Persister in RouteByBatchSize is misuse")
	}
	return WriteRouterFunc(func(ctx context.Context, batch []object.PersistEntry) error {
		if err := checkContext(ctx); err != nil || len(batch) == 0 {
			return err
		}
		if singleThreshold > 0 && len(batch) <= singleThreshold {
			return persistEntriesToPersister(ctx, single, batch)
		}
		return persistEntriesToPersister(ctx, multiBatch, batch)
	})
}

// RouteByPredicate returns a [WriteRouter] that routes contiguous topological
// runs matching match to matched and non-matching runs to fallback, preserving
// bottom-up child-before-parent persistence order across mixed batches.
func RouteByPredicate(match func(object.PersistEntry) bool, matched, fallback object.Persister) WriteRouter {
	if match == nil || matched == nil || fallback == nil {
		panic("multi: nil argument in RouteByPredicate is misuse")
	}
	return WriteRouterFunc(func(ctx context.Context, batch []object.PersistEntry) error {
		if err := checkContext(ctx); err != nil || len(batch) == 0 {
			return err
		}
		runStart := 0
		runMatch := match(batch[0])
		for i := 1; i <= len(batch); i++ {
			if i < len(batch) && match(batch[i]) == runMatch {
				continue
			}
			dst := fallback
			if runMatch {
				dst = matched
			}
			if err := persistEntriesToPersister(ctx, dst, batch[runStart:i]); err != nil {
				return err
			}
			if i < len(batch) {
				runStart = i
				runMatch = match(batch[i])
			}
		}
		return nil
	})
}

// AgeRefresher advances the recorded modification time of a locally held object.
type AgeRefresher interface {
	RefreshAge(ctx context.Context, id object.ID) error
}

// AgeRefresherFunc adapts a function to [AgeRefresher].
type AgeRefresherFunc func(ctx context.Context, id object.ID) error

// RefreshAge invokes f(ctx, id).
func (f AgeRefresherFunc) RefreshAge(ctx context.Context, id object.ID) error {
	if f == nil {
		return nil
	}
	return f(ctx, id)
}

type multiDeleter struct {
	deleters []object.Deleter
}

func (d multiDeleter) Delete(ctx context.Context, ids ...object.ID) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if len(d.deleters) == 0 {
		return &object.CapabilityUnavailableError{Capability: "Deleter", Subject: "object/multi"}
	}
	for _, del := range d.deleters {
		if err := del.Delete(ctx, ids...); err != nil {
			return err
		}
	}
	return nil
}

// DeleteAll composes zero or more [object.Deleter] targets sequentially.
func DeleteAll(deleters ...object.Deleter) object.Deleter {
	list := make([]object.Deleter, 0, len(deleters))
	for _, d := range deleters {
		if d == nil {
			panic("multi: nil Deleter in DeleteAll is misuse")
		}
		list = append(list, d)
	}
	return multiDeleter{deleters: list}
}

// StoreOptions configures a composite [Store] constructed by [NewCompositeStore].
type StoreOptions struct {
	MinPrefixHexLen     int
	WriteRouter         WriteRouter
	Refresher           AgeRefresher
	BeforePublish       func(ctx context.Context, reliedLocalIDs []object.ID) error
	Deleter             object.Deleter
	PrimaryCapabilities object.Reader
}

// DefaultStoreOptions returns standard [StoreOptions].
func DefaultStoreOptions() StoreOptions {
	return StoreOptions{}
}

// Store composes read-tier resolution ([Union]) with pluggable write routing,
// local age refresh, causal pre-publish hooks, and optional deletion.
type Store struct {
	*Union
	opts StoreOptions
}

var (
	_ object.Store                   = (*Store)(nil)
	_ object.StoreUnwrapper          = (*Store)(nil)
	_ object.CapabilityInterceptor   = (*Store)(nil)
	_ object.SourcePartitionProvider = (*Store)(nil)
)

// UnwrapStore returns the configured primary capability target of s so optional
// store capabilities never leak from read-only fallback tiers.
func (s *Store) UnwrapStore() object.Reader {
	if s == nil {
		return nil
	}
	return s.opts.PrimaryCapabilities
}

// LocalObjectSource returns s's primary local [object.Reader] when external
// fallback tiers are present (or delegates to PrimaryCapabilities when it
// partitions sources), satisfying [object.SourcePartitionProvider].
func (s *Store) LocalObjectSource() object.Reader {
	if s == nil {
		return nil
	}
	if s.opts.PrimaryCapabilities != nil {
		if spp, ok := object.UnwrapAs[object.SourcePartitionProvider](s.opts.PrimaryCapabilities); ok {
			if loc := spp.LocalObjectSource(); loc != nil {
				return loc
			}
		}
	}
	if s.Union == nil {
		return nil
	}
	tiers, err := s.Union.resolveTiers(context.Background())
	if err != nil {
		return nil
	}
	var localCount int
	hasExternal := false
	for _, t := range tiers {
		if t.Local {
			localCount++
		} else {
			hasExternal = true
		}
	}
	if !hasExternal {
		return nil
	}
	if localCount == 1 && s.opts.PrimaryCapabilities != nil {
		return s.opts.PrimaryCapabilities
	}
	return s.Union.LocalObjectSource()
}

// AlternateObjectSources returns s's external (`Local: false`) fallback tier
// readers in resolution order (expanding nested [object.SourcePartitionProvider]
// instances without duplicating decomposed composite-store bricks).
func (s *Store) AlternateObjectSources() []object.Reader {
	if s == nil {
		return nil
	}
	isPrimarySingleLocalTier := false
	if s.Union != nil && s.opts.PrimaryCapabilities != nil {
		if tiers, err := s.Union.resolveTiers(context.Background()); err == nil {
			var localReaders []object.Reader
			for _, t := range tiers {
				if t.Local && t.Reader != nil {
					localReaders = append(localReaders, t.Reader)
				}
			}
			if len(localReaders) == 1 && object.SameReader(localReaders[0], s.opts.PrimaryCapabilities) {
				isPrimarySingleLocalTier = true
			}
		}
	}
	var raw []object.Reader
	if s.opts.PrimaryCapabilities != nil {
		if spp, ok := object.UnwrapAs[object.SourcePartitionProvider](s.opts.PrimaryCapabilities); ok {
			if !isPrimarySingleLocalTier {
				return expandAlternateReaders(spp.AlternateObjectSources())
			}
			raw = append(raw, spp.AlternateObjectSources()...)
		}
	}
	if s.Union != nil {
		raw = append(raw, s.Union.rawExternalReaders()...)
	}
	if len(raw) == 0 {
		return nil
	}
	return expandAlternateReaders(raw)
}

type conditionalDeleter interface {
	deleterAvailable() bool
}

// InterceptedCapabilities conditionally exposes an [object.Deleter] when
// configured on s.
func (s *Store) InterceptedCapabilities() []any {
	if s == nil || s.opts.Deleter == nil {
		return nil
	}
	if cd, ok := s.opts.Deleter.(conditionalDeleter); ok && !cd.deleterAvailable() {
		return nil
	}
	return []any{s.opts.Deleter}
}

type localHeldBatchRouter interface {
	WriteRouter
	persistWithLocalHeld(ctx context.Context, rootSet map[object.ID]bool, reliedLocalIDs []object.ID, batch []object.PersistEntry) error
}

type primaryWriteRouter struct {
	primary object.Store
}

func (r primaryWriteRouter) PersistBatch(ctx context.Context, batch []object.PersistEntry) error {
	return persistEntriesToPersister(ctx, r.primary, batch)
}

func (r primaryWriteRouter) persistWithLocalHeld(ctx context.Context, rootSet map[object.ID]bool, reliedLocalIDs []object.ID, batch []object.PersistEntry) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	var refreshFn func(context.Context, object.ID) error
	if ref, ok := object.UnwrapAs[AgeRefresher](r.primary); ok {
		refreshFn = ref.RefreshAge
	} else if ref, ok := object.UnwrapAs[interface {
		Refresh(context.Context, object.ID) error
	}](r.primary); ok {
		refreshFn = ref.Refresh
	}
	if refreshFn != nil {
		for _, id := range reliedLocalIDs {
			if err := refreshFn(ctx, id); err != nil && !errors.Is(err, object.ErrNotFound) {
				return err
			}
		}
		return persistEntriesToPersister(ctx, r.primary, batch)
	}

	var rootLocalIDs []object.ID
	for _, id := range reliedLocalIDs {
		if rootSet[id] {
			rootLocalIDs = append(rootLocalIDs, id)
		}
	}
	if len(rootLocalIDs) == 0 {
		return persistEntriesToPersister(ctx, r.primary, batch)
	}
	leaves := make([]object.Object, 0, len(rootLocalIDs)+len(batch))
	for _, id := range rootLocalIDs {
		obj, err := r.primary.Object(ctx, id)
		if err != nil {
			return err
		}
		leaves = append(leaves, obj)
	}
	for _, entry := range batch {
		leaf, err := object.NewLazyObject(entry.Object.ID(), entry.Kind, object.NewBytesContent(entry.Data), nil)
		if err != nil {
			return err
		}
		leaves = append(leaves, leaf)
	}
	return r.primary.Persist(ctx, leaves...)
}

type multiStoreDeleter struct {
	union   *Union
	primary object.Store
}

func (d multiStoreDeleter) deleterAvailable() bool {
	_, ok := object.UnwrapAs[object.Deleter](d.primary)
	return ok
}

func (d multiStoreDeleter) Delete(ctx context.Context, ids ...object.ID) error {
	for _, id := range ids {
		if err := object.ValidateLookupID(d.union.format, id); err != nil {
			return err
		}
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	del, ok := object.UnwrapAs[object.Deleter](d.primary)
	if !ok {
		return &object.CapabilityUnavailableError{Capability: "Deleter", Subject: "object/multi"}
	}
	tiers, err := d.union.resolveTiers(ctx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		for _, t := range tiers {
			if t.Local {
				continue
			}
			has, hErr := t.Reader.Has(ctx, id)
			if hErr != nil {
				return hErr
			}
			if has {
				return &object.CapabilityUnavailableError{Capability: "Deleter-fallback-tier", Subject: id.String()}
			}
		}
	}
	return del.Delete(ctx, ids...)
}

// NewStore creates a composite [Store] with primary as the first local read tier
// and persistence/deletion target, followed by read-only external fallbacks.
func NewStore(primary object.Store, fallbacks ...ReadTier) (*Store, error) {
	return NewStoreWithOptions(primary, UnionOptions{}, fallbacks...)
}

// NewStoreWithOptions creates a composite [Store] with explicit [UnionOptions].
func NewStoreWithOptions(primary object.Store, opts UnionOptions, fallbacks ...ReadTier) (*Store, error) {
	if primary == nil {
		panic("multi: nil primary Store in NewStore is misuse")
	}
	format := primary.Format()
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	tiers := make([]Tier, 0, 1+len(fallbacks))
	tiers = append(tiers, LocalTier(primary))
	for _, fb := range fallbacks {
		if fb == nil {
			panic("multi: nil ReadTier in NewUnion is misuse")
		}
		tiers = append(tiers, ExternalTier(fb))
	}
	s, err := NewCompositeStore(format, StaticTiers(tiers...), StoreOptions{
		MinPrefixHexLen:     opts.MinPrefixHexLen,
		WriteRouter:         primaryWriteRouter{primary: primary},
		PrimaryCapabilities: primary,
	})
	if err != nil {
		return nil, err
	}
	s.opts.Deleter = multiStoreDeleter{union: s.Union, primary: primary}
	return s, nil
}

// NewCompositeStore constructs a composite [Store] over dynamic or static tiers
// and explicit [StoreOptions].
func NewCompositeStore(format object.Format, tiers TierSource, opts StoreOptions) (*Store, error) {
	if fn, ok := opts.WriteRouter.(WriteRouterFunc); ok && fn == nil {
		opts.WriteRouter = nil
	}
	if fn, ok := opts.Refresher.(AgeRefresherFunc); ok && fn == nil {
		opts.Refresher = nil
	}
	u, err := NewDynamicUnion(format, tiers, UnionOptions{MinPrefixHexLen: opts.MinPrefixHexLen})
	if err != nil {
		return nil, err
	}
	return &Store{Union: u, opts: opts}, nil
}

func (s *Store) ownsAuthoritativeObject(ctx context.Context, obj object.Object) bool {
	if s == nil || obj == nil {
		return false
	}
	var (
		tiers       []Tier
		tiersLoaded bool
	)
	return object.HasAuthoritativeReader(obj, func(cur object.Reader) bool {
		if object.SameReader(cur, s) || object.SameReader(cur, s.Union) || object.SameReader(cur, s.opts.PrimaryCapabilities) {
			return true
		}
		if !tiersLoaded {
			tiers, _ = s.Union.resolveTiers(ctx)
			tiersLoaded = true
		}
		for _, t := range tiers {
			if object.SameReader(cur, t.Reader) {
				return true
			}
		}
		return false
	})
}

func verifyHeldObject(ctx context.Context, s *Store, held object.Object, isRoot bool) error {
	if !object.HasInMemoryPayload(held) && s.ownsAuthoritativeObject(ctx, held) {
		if !isRoot {
			return nil
		}
		existingObj, err := s.Object(ctx, held.ID())
		if err != nil {
			return err
		}
		if existingObj.Kind() != held.Kind() {
			return &object.IDCollisionError{ID: held.ID(), ExpectedKind: existingObj.Kind(), ActualKind: held.Kind()}
		}
		return nil
	}
	existingObj, err := s.Object(ctx, held.ID())
	if err != nil {
		return err
	}
	return object.CompareObjects(ctx, s.format, held, existingObj, isRoot)
}

// Persist persists objs and any reachable child objects not yet held in s using
// s's configured [WriteRouter].
func (s *Store) Persist(ctx context.Context, objs ...object.Object) error {
	rootSet := make(map[object.ID]bool, len(objs))
	for _, obj := range objs {
		if obj == nil {
			panic("multi: nil Object in Persist is misuse")
		}
		if !obj.Format().Valid() {
			return &object.InvalidIDError{Format: obj.Format()}
		}
		if obj.Format() != s.format {
			return &object.FormatMismatchError{Expected: s.format, Actual: obj.Format(), ID: obj.ID()}
		}
		if err := object.ValidateKind(obj.Kind()); err != nil {
			return err
		}
		rootSet[obj.ID()] = true
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if s.opts.WriteRouter == nil {
		return &object.CapabilityUnavailableError{Capability: "Persister", Subject: "object/multi"}
	}
	if len(objs) == 0 {
		return s.opts.WriteRouter.PersistBatch(ctx, nil)
	}

	localRouter, routeLocalHeld := s.opts.WriteRouter.(localHeldBatchRouter)
	trackLocalHeld := s.opts.Refresher != nil || s.opts.BeforePublish != nil || routeLocalHeld

	var reliedLocalIDs []object.ID
	seenRelied := make(map[object.ID]bool)
	recordLocalHeld := func(ctx context.Context, id object.ID) error {
		if !trackLocalHeld {
			return nil
		}
		local, err := s.HasLocal(ctx, id)
		if err != nil || !local {
			return err
		}
		if !seenRelied[id] {
			seenRelied[id] = true
			if s.opts.Refresher != nil {
				if err := s.opts.Refresher.RefreshAge(ctx, id); err != nil {
					return err
				}
			}
			reliedLocalIDs = append(reliedLocalIDs, id)
		}
		return nil
	}

	batch, err := object.CollectPersistBatch(ctx, s.format, s, func(ctx context.Context, held object.Object) error {
		if err := verifyHeldObject(ctx, s, held, rootSet[held.ID()]); err != nil {
			return err
		}
		return recordLocalHeld(ctx, held.ID())
	}, objs...)
	if err != nil {
		return err
	}
	if len(batch) > 0 && trackLocalHeld {
		for _, entry := range batch {
			links, lErr := object.ReadLinks(s.format, entry.Kind, entry.Data)
			if lErr != nil {
				continue
			}
			for _, link := range links {
				if err := recordLocalHeld(ctx, link.ID); err != nil {
					return err
				}
			}
		}
	}
	if s.opts.BeforePublish != nil && (len(batch) > 0 || len(reliedLocalIDs) > 0) {
		if err := s.opts.BeforePublish(ctx, reliedLocalIDs); err != nil {
			return err
		}
	}
	if routeLocalHeld {
		return localRouter.persistWithLocalHeld(ctx, rootSet, reliedLocalIDs, batch)
	}
	return s.opts.WriteRouter.PersistBatch(ctx, batch)
}
