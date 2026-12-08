package gitdir

import (
	"context"
	"path/filepath"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/repack"
	"github.com/greatliontech/git-go/object/shallow"
	objshallow "github.com/greatliontech/git-go/stores/object/shallow"
)

type repackHostShallowSource interface {
	shallow.Source
}

type widenedShallowPersister struct {
	store   *ObjectStore
	widened []object.ID
}

func (p widenedShallowPersister) Persist(ctx context.Context, objs ...object.Object) error {
	return p.store.persistObjectsWithValidation(ctx, objs, false, true, p.widened)
}

func (s *ObjectStore) openShallowBrick(ctx context.Context) (*objshallow.Store, error) {
	return objshallow.Open(ctx, filepath.Join(s.sharedDir, "shallow"), s.format, s, objshallow.Options{
		SharedPerm:   s.sharedPerm,
		CompanionPID: s.companionPID,
		HoldExclusive: func(ctx context.Context, fn func(context.Context) error) error {
			return s.HoldMaintenanceLock(ctx, gc.LockExclusive, s.shallowLockTimeout, s.pidLockOpts, func(c context.Context, _ gc.MaintenanceHold) error {
				return fn(c)
			})
		},
		HoldShared: func(ctx context.Context, fn func(context.Context) error) error {
			return s.HoldMaintenanceLock(ctx, gc.LockShared, s.shallowLockTimeout, s.pidLockOpts, func(c context.Context, _ gc.MaintenanceHold) error {
				return fn(c)
			})
		},
		PersistUnder: func(ctx context.Context, widened []object.ID, opts shallow.ChangeOptions) error {
			dst := widenedShallowPersister{store: s, widened: widened}
			if len(opts.Objects) > 0 {
				if err := dst.Persist(ctx, opts.Objects...); err != nil {
					return err
				}
			}
			if opts.Persist != nil {
				if err := opts.Persist(ctx, dst); err != nil {
					return err
				}
			}
			if len(opts.Objects) > 0 || opts.Persist != nil {
				return s.syncCausalDependencies(ctx, nil)
			}
			return nil
		},
		State: func(ctx context.Context) (map[object.ID]object.ID, []object.ID, error) {
			promised, err := s.PromisedIDMap(ctx)
			if err != nil {
				return nil, nil, err
			}
			allHeld, err := s.collectAllIDs(ctx, false)
			return promised, allHeld, err
		},
		SyncLocal: func(ctx context.Context, ids []object.ID) error {
			var localIDs []object.ID
			for _, id := range ids {
				if local, err := s.hasLocal(ctx, id); err == nil && local {
					localIDs = append(localIDs, id)
				}
			}
			if len(localIDs) == 0 {
				return nil
			}
			return s.syncCausalDependencies(ctx, localIDs)
		},
	})
}

// ShallowSet returns the latest shallow boundary without a context.
// Callers holding a [context.Context] should prefer [ObjectStore.ShallowBoundary].
func (s *ObjectStore) ShallowSet() []object.ID {
	if s.shallowStore == nil {
		return nil
	}
	return s.shallowStore.ShallowSet()
}

// ShallowBoundary reads and returns the sorted shallow boundary commit IDs for s.
func (s *ObjectStore) ShallowBoundary(ctx context.Context) ([]object.ID, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return nil, err
	}
	if s.shallowStore == nil {
		return nil, nil
	}
	return s.shallowStore.ShallowBoundary(ctx)
}

// ChangeShallow atomically updates the repository's `shallow` boundary file.
func (s *ObjectStore) ChangeShallow(ctx context.Context, opts shallow.ChangeOptions) (shallow.ChangeResult, error) {
	if ctx != nil && ctx.Err() == nil {
		if err := s.checkClosed(s.objectsDir); err != nil {
			return shallow.ChangeResult{}, err
		}
	}
	if s.shallowStore == nil {
		return shallow.ChangeResult{}, &object.CapabilityUnavailableError{Capability: "ShallowStore", Subject: objectStoreSubjectName}
	}
	return s.shallowStore.ChangeShallow(ctx, opts)
}

// PromisorObjects returns the sorted object IDs stored in local promisor packs.
func (s *ObjectStore) PromisorObjects(ctx context.Context) ([]object.ID, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return nil, err
	}
	return s.packStore.PromisorObjects(ctx)
}

// PromisedIDMap returns a map from each missing promised object ID to a promisor
// object ID that directly references it.
func (s *ObjectStore) PromisedIDMap(ctx context.Context) (map[object.ID]object.ID, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return nil, err
	}
	s.beginAltOp()
	defer s.endAltOp()
	return promisor.PromisedIDMap(ctx, s.classifiedReader)
}

// PromisedIDs returns the sorted missing object IDs promised by promisor packs.
func (s *ObjectStore) PromisedIDs(ctx context.Context) ([]object.ID, error) {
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

// IsPromised reports whether id is a missing object promised by a promisor pack,
// returning the referencing promisor object ID when true.
func (s *ObjectStore) IsPromised(ctx context.Context, id object.ID) (object.ID, bool, error) {
	if s.format.Valid() && id.IsSet() && id.Format() != s.format {
		return object.ID{}, false, &object.FormatMismatchError{Expected: s.format, Actual: id.Format(), ID: id}
	}
	if err := checkContext(ctx); err != nil {
		return object.ID{}, false, err
	}
	if !id.IsSet() || id.IsNull() {
		return object.ID{}, false, nil
	}
	m, err := s.PromisedIDMap(ctx)
	if err != nil {
		return object.ID{}, false, err
	}
	srcID, ok := m[id]
	return srcID, ok, nil
}

// PromisorRootSource returns a [gc.RootSource] enumerating local promisor objects.
func (s *ObjectStore) PromisorRootSource() gc.RootSource {
	return gc.RootSourceFunc(func(ctx context.Context) ([]object.ID, error) {
		return s.PromisorObjects(ctx)
	})
}

// EvictPromisor removes selected promisor objects from local storage according to opts.
func (s *ObjectStore) EvictPromisor(ctx context.Context, opts repack.EvictPromisorOptions) (repack.RemovalRoundResult, error) {
	if ctx != nil && ctx.Err() == nil {
		if err := s.checkClosed(s.objectsDir); err != nil {
			return repack.RemovalRoundResult{}, err
		}
	}
	return repack.EvictPromisorOnHost(ctx, s.repHost, opts)
}
