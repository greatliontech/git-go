package promisor

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/greatliontech/git-go/object"
)

// Store wraps any [object.Store] with in-memory promisor provenance tracking,
// implementing [object.Store], [Persister], [Checker],
// [object.StoreUnwrapper], and [object.CapabilityInterceptor].
type Store struct {
	base          object.Store
	mu            sync.RWMutex
	promisorOrder []object.ID
	promisorLinks map[object.ID][]object.ID
}

var (
	_ object.Store                 = (*Store)(nil)
	_ Persister                    = (*Store)(nil)
	_ Checker                      = (*Store)(nil)
	_ object.StoreUnwrapper        = (*Store)(nil)
	_ object.CapabilityInterceptor = (*Store)(nil)
)

// WrapStore wraps base with in-memory promisor provenance tracking so promised
// links and on-demand hydration work over any [object.Store] without disk
// .promisor sidecars.
func WrapStore(base object.Store) *Store {
	if base == nil {
		panic("promisor: nil object.Store in WrapStore is misuse")
	}
	return &Store{
		base:          base,
		promisorLinks: make(map[object.ID][]object.ID),
	}
}

// UnwrapStore returns the underlying [object.Store] wrapped by s.
func (s *Store) UnwrapStore() object.Reader {
	if s == nil {
		return nil
	}
	return s.base
}

// InterceptedCapabilities conditionally exposes an [object.Deleter] that
// cleans up promisor provenance when s.base supports deletion, and an
// [object.StoredSizeReader] that classifies absent promised IDs into
// [*PromisedError] when s.base supports stored-size queries.
func (s *Store) InterceptedCapabilities() []any {
	if s == nil || s.base == nil {
		return nil
	}
	var caps []any
	if del, ok := object.UnwrapAs[object.Deleter](s.base); ok {
		caps = append(caps, wrapStoreDeleter{store: s, base: del})
	}
	if supportsStoredSize(s.base) {
		caps = append(caps, wrapStoreStoredSizer{store: s})
	}
	return caps
}

type wrapStoreStoredSizer struct {
	store *Store
}

func (w wrapStoreStoredSizer) StoredSize(ctx context.Context, id object.ID) (uint64, error) {
	sz, err := object.StoredSize(ctx, w.store.base, id)
	if err == nil {
		return sz, nil
	}
	if errors.Is(err, object.ErrNotFound) && id.IsSet() && !id.IsNull() {
		srcID, promised, pErr := w.store.promisedSourceForAbsent(WithoutFetch(ctx), id)
		if pErr != nil {
			return 0, object.AttachSourceErrorID(id, pErr)
		}
		if promised {
			return 0, &PromisedError{ID: id, SourceID: srcID}
		}
	}
	return 0, err
}

type wrapStoreDeleter struct {
	store *Store
	base  object.Deleter
}

func (d wrapStoreDeleter) Delete(ctx context.Context, ids ...object.ID) error {
	if err := d.base.Delete(ctx, ids...); err != nil {
		var absent []object.ID
		for _, id := range ids {
			if !id.IsSet() || id.IsNull() {
				continue
			}
			if held, hErr := d.store.base.Has(ctx, id); hErr == nil && !held {
				absent = append(absent, id)
			}
		}
		d.store.removePromisorIDs(absent...)
		return err
	}
	d.store.removePromisorIDs(ids...)
	return nil
}

func (s *Store) removePromisorIDs(ids ...object.ID) {
	if len(ids) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	removed := false
	for _, id := range ids {
		if _, ok := s.promisorLinks[id]; ok {
			delete(s.promisorLinks, id)
			removed = true
		}
	}
	if removed {
		s.promisorOrder = slices.DeleteFunc(s.promisorOrder, func(id object.ID) bool {
			_, keep := s.promisorLinks[id]
			return !keep
		})
	}
}

func (s *Store) recordPromisorEntries(entries []promisorBatchRecord) {
	if len(entries) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, entry := range entries {
		if _, exists := s.promisorLinks[entry.id]; !exists {
			s.promisorOrder = append(s.promisorOrder, entry.id)
		}
		s.promisorLinks[entry.id] = entry.links
	}
}

type promisorBatchRecord struct {
	id    object.ID
	links []object.ID
}

// Format returns the hash format of the underlying store.
func (s *Store) Format() object.Format { return s.base.Format() }

// Has reports whether id is locally held in the underlying store.
// Unhydrated promised objects report (false, nil).
func (s *Store) Has(ctx context.Context, id object.ID) (bool, error) {
	return s.base.Has(ctx, id)
}

// ResolvePrefix resolves hexPrefix against locally held objects in the underlying store.
func (s *Store) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	return s.base.ResolvePrefix(ctx, hexPrefix)
}

// Each enumerates locally held object IDs in the underlying store.
func (s *Store) Each(ctx context.Context, fn func(object.ID) error) error {
	return s.base.Each(ctx, fn)
}

// Persist writes objs into the underlying store without marking them as promisor objects.
func (s *Store) Persist(ctx context.Context, objs ...object.Object) error {
	return s.base.Persist(ctx, objs...)
}

// Object resolves id in the underlying store. If id is locally absent and
// directly referenced by a held promisor object, Object returns a *[PromisedError].
func (s *Store) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, err := s.base.Object(ctx, id)
	if err == nil {
		return object.BindReader(obj, s), nil
	}
	if errors.Is(err, object.ErrNotFound) && id.IsSet() && !id.IsNull() {
		srcID, promised, pErr := s.promisedSourceForAbsent(ctx, id)
		if pErr != nil {
			return nil, object.AttachSourceErrorID(id, pErr)
		}
		if promised {
			return nil, &PromisedError{ID: id, SourceID: srcID}
		}
	}
	return nil, err
}

func (s *Store) promisedSourceForAbsent(ctx context.Context, targetID object.ID) (object.ID, bool, error) {
	s.mu.RLock()
	type candidate struct {
		srcID object.ID
	}
	var candidates []candidate
	for _, srcID := range s.promisorOrder {
		if slices.Contains(s.promisorLinks[srcID], targetID) {
			candidates = append(candidates, candidate{srcID: srcID})
		}
	}
	s.mu.RUnlock()

	for _, c := range candidates {
		held, err := s.base.Has(ctx, c.srcID)
		if err != nil {
			return object.ID{}, false, err
		}
		if held {
			return c.srcID, true, nil
		}
	}
	return object.ID{}, false, nil
}

// PromisorObjects returns the sorted, deduplicated IDs of locally held objects
// that have promisor provenance.
func (s *Store) PromisorObjects(ctx context.Context) ([]object.ID, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	s.mu.RLock()
	order := slices.Clone(s.promisorOrder)
	s.mu.RUnlock()

	var held []object.ID
	for _, id := range order {
		ok, err := s.base.Has(ctx, id)
		if err != nil {
			return nil, err
		}
		if ok {
			held = append(held, id)
		}
	}
	return object.NormalizeIDSet(held), nil
}

// PromisedIDs returns the sorted, deduplicated IDs of locally absent objects
// directly referenced by locally held promisor objects.
func (s *Store) PromisedIDs(ctx context.Context) ([]object.ID, error) {
	m, err := s.PromisedIDMap(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]object.ID, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	object.SortIDs(ids)
	return ids, nil
}

// PromisedIDMap returns a map from each locally absent promised object ID to
// the held promisor object ID that directly references it.
func (s *Store) PromisedIDMap(ctx context.Context) (map[object.ID]object.ID, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	return s.absentPromisedMap(ctx)
}

// HasPromisorEvidence reports whether s currently holds any promisor objects.
func (s *Store) HasPromisorEvidence(ctx context.Context) (string, bool, error) {
	objs, err := s.PromisorObjects(ctx)
	if err != nil || len(objs) == 0 {
		return "", false, err
	}
	return "promisor.Store", true, nil
}

// IsPromised reports whether id is locally absent and directly referenced by a
// locally held promisor object, returning the promising source ID when true.
func (s *Store) IsPromised(ctx context.Context, id object.ID) (object.ID, bool, error) {
	format := s.base.Format()
	if format.Valid() && id.IsSet() && id.Format() != format {
		return object.ID{}, false, &object.FormatMismatchError{Expected: format, Actual: id.Format(), ID: id}
	}
	if err := checkContext(ctx); err != nil {
		return object.ID{}, false, err
	}
	if !id.IsSet() || id.IsNull() {
		return object.ID{}, false, nil
	}
	held, err := s.base.Has(ctx, id)
	if err != nil {
		return object.ID{}, false, err
	}
	if held {
		return object.ID{}, false, nil
	}
	return s.promisedSourceForAbsent(ctx, id)
}

func (s *Store) absentPromisedMap(ctx context.Context) (map[object.ID]object.ID, error) {
	s.mu.RLock()
	type snapshot struct {
		srcID object.ID
		links []object.ID
	}
	snaps := make([]snapshot, 0, len(s.promisorOrder))
	for _, srcID := range s.promisorOrder {
		snaps = append(snaps, snapshot{
			srcID: srcID,
			links: slices.Clone(s.promisorLinks[srcID]),
		})
	}
	s.mu.RUnlock()

	promised := make(map[object.ID]object.ID)
	checkedAbsent := make(map[object.ID]bool)
	for _, snap := range snaps {
		srcHeld, err := s.base.Has(ctx, snap.srcID)
		if err != nil {
			return nil, err
		}
		if !srcHeld {
			continue
		}
		for _, targetID := range snap.links {
			if _, already := promised[targetID]; already {
				continue
			}
			absent, seen := checkedAbsent[targetID]
			if !seen {
				targetHeld, err := s.base.Has(ctx, targetID)
				if err != nil {
					return nil, err
				}
				absent = !targetHeld
				checkedAbsent[targetID] = absent
			}
			if absent {
				promised[targetID] = snap.srcID
			}
		}
	}
	return promised, nil
}

// PersistPromisor persists objs (and any reachable unpersisted child objects)
// into the underlying store while recording promisor provenance and direct
// outgoing promised links for all persisted and already-held objects in objs's
// reachable closure.
func (s *Store) PersistPromisor(ctx context.Context, objs ...object.Object) error {
	rootSet := make(map[object.ID]bool, len(objs))
	for _, obj := range objs {
		if obj == nil {
			panic("promisor: nil Object in PersistPromisor is misuse")
		}
		if !obj.Format().Valid() {
			return &object.InvalidIDError{Format: obj.Format()}
		}
		rootSet[obj.ID()] = true
	}
	format := s.base.Format()
	if !format.Valid() {
		return &object.InvalidIDError{Format: format}
	}
	for _, obj := range objs {
		if obj.Format() != format {
			return &object.FormatMismatchError{Expected: format, Actual: obj.Format(), ID: obj.ID()}
		}
		if err := object.ValidateKind(obj.Kind()); err != nil {
			return err
		}
	}
	if err := checkContext(ctx); err != nil || len(objs) == 0 {
		return err
	}

	var (
		leaves      []object.Object
		records     []promisorBatchRecord
		byID        = make(map[object.ID]object.PersistEntry)
		mismatchIDs []object.ID
	)

	checkFormat := func(obj object.Object) error {
		if !obj.Format().Valid() {
			return &object.InvalidIDError{Format: obj.Format()}
		}
		if obj.Format() != format {
			return &object.FormatMismatchError{Expected: format, Actual: obj.Format(), ID: obj.ID()}
		}
		return nil
	}

	extractOrderedLinks := func(kind object.Kind, payload []byte) []object.ID {
		if kind == object.KindBlob {
			return nil
		}
		links, err := object.ReadLinks(format, kind, payload)
		if err != nil || len(links) == 0 {
			return nil
		}
		var out []object.ID
		seen := make(map[object.ID]struct{}, len(links))
		for _, link := range links {
			if _, dup := seen[link.ID]; !dup {
				seen[link.ID] = struct{}{}
				out = append(out, link.ID)
			}
		}
		return out
	}

	localCtx := WithoutFetch(ctx)
	err := object.WalkObjectGraph(
		localCtx,
		s.base,
		func(obj object.Object) error {
			if err := checkFormat(obj); err != nil {
				return err
			}
			data, err := object.ReadAll(localCtx, obj)
			if err != nil {
				if !rootSet[obj.ID()] && (errors.Is(err, object.ErrNotFound) || errors.Is(err, ErrPromised)) {
					return nil
				}
				return err
			}
			computedID, err := object.ComputeID(localCtx, format, obj.Kind(), object.NewBytesContent(data))
			if err != nil {
				return object.AttachSourceErrorID(obj.ID(), err)
			}
			if computedID != obj.ID() {
				mismatchIDs = append(mismatchIDs, obj.ID())
			}
			cloned := bytes.Clone(data)
			leaf, err := object.NewLazyObject(obj.ID(), obj.Kind(), object.NewBytesContent(cloned), nil)
			if err != nil {
				return err
			}
			byID[obj.ID()] = object.PersistEntry{Object: obj, Kind: obj.Kind(), Data: cloned}
			leaves = append(leaves, leaf)
			records = append(records, promisorBatchRecord{
				id:    obj.ID(),
				links: extractOrderedLinks(obj.Kind(), cloned),
			})
			return nil
		},
		func(obj object.Object, alreadyHeld bool) error {
			if err := checkFormat(obj); err != nil {
				return err
			}
			if !alreadyHeld {
				prev, ok := byID[obj.ID()]
				if !ok {
					return nil
				}
				if obj.Kind() != prev.Kind {
					return &object.IDCollisionError{ID: obj.ID(), ExpectedKind: prev.Kind, ActualKind: obj.Kind()}
				}
				data, err := object.ReadAll(localCtx, obj)
				if err != nil {
					if !rootSet[obj.ID()] && (errors.Is(err, object.ErrNotFound) || errors.Is(err, ErrPromised)) {
						return nil
					}
					return err
				}
				if !bytes.Equal(data, prev.Data) {
					return &object.IDCollisionError{ID: obj.ID(), ExpectedKind: prev.Kind, ActualKind: obj.Kind()}
				}
				return nil
			}
			existingObj, oErr := s.base.Object(localCtx, obj.ID())
			if oErr != nil {
				return oErr
			}
			existingData, eErr := object.ReadAll(localCtx, existingObj)
			if eErr != nil {
				return eErr
			}
			data, rErr := object.ReadAll(localCtx, obj)
			if rErr == nil {
				if existingObj.Kind() != obj.Kind() || !bytes.Equal(existingData, data) {
					return &object.IDCollisionError{ID: obj.ID(), ExpectedKind: existingObj.Kind(), ActualKind: obj.Kind()}
				}
				computedID, hErr := object.ComputeID(localCtx, format, obj.Kind(), object.NewBytesContent(data))
				if hErr != nil {
					return object.AttachSourceErrorID(obj.ID(), hErr)
				}
				if computedID != obj.ID() {
					return &object.CorruptError{ID: obj.ID(), Detail: "persisted object digest mismatch"}
				}
			} else if rootSet[obj.ID()] || (!errors.Is(rErr, object.ErrNotFound) && !errors.Is(rErr, ErrPromised)) {
				return rErr
			} else if existingObj.Kind() != obj.Kind() {
				return &object.UnexpectedObjectTypeError{ID: obj.ID(), Expected: obj.Kind(), Actual: existingObj.Kind()}
			}
			records = append(records, promisorBatchRecord{
				id:    obj.ID(),
				links: extractOrderedLinks(existingObj.Kind(), existingData),
			})
			return nil
		},
		objs...,
	)
	if err != nil {
		return err
	}
	if len(mismatchIDs) > 0 {
		return &object.CorruptError{ID: mismatchIDs[0], Detail: "persisted object digest mismatch"}
	}
	if len(leaves) > 0 {
		if err := s.base.Persist(ctx, leaves...); err != nil {
			return err
		}
	}
	s.recordPromisorEntries(records)
	return nil
}
