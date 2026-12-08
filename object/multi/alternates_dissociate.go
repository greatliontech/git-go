package multi

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
)

// UnionSource is the combined read and enumeration view over local and
// alternate object stores consumed by [Dissociate].
type UnionSource interface {
	object.Reader
	object.Scanner
}

// LocalStore is the local-only membership and lookup view consumed by [Dissociate].
type LocalStore interface {
	object.Checker
	object.Reader
}

// PromisorObjectChecker is an optional capability implemented by alternate
// stores that can test whether a specific held object carries promisor provenance.
type PromisorObjectChecker interface {
	IsPromisorObject(ctx context.Context, id object.ID) (bool, error)
}

// PromisorRefProvider is an optional capability implemented by alternate stores
// that expose `.promisor` reference advertisements.
type PromisorRefProvider interface {
	PromisorRefs(ctx context.Context) ([]promisor.Ref, error)
}

// ImportBatchRequest describes the alternate-only objects to import into local
// storage during [Dissociate].
type ImportBatchRequest struct {
	Source       object.Reader
	OrdinaryIDs  []object.ID
	PromisorIDs  []object.ID
	Ages         map[object.ID]time.Time
	PromisorRefs []promisor.Ref
	Now          time.Time
}

// BatchImporter imports alternate-only objects into local storage, returning
// any written pack identifiers (nil/empty for non-pack persisters).
type BatchImporter interface {
	ImportAlternatesBatch(ctx context.Context, req ImportBatchRequest) ([]string, error)
}

// BatchImporterFunc adapts a function to [BatchImporter].
type BatchImporterFunc func(ctx context.Context, req ImportBatchRequest) ([]string, error)

// ImportAlternatesBatch invokes f(ctx, req).
func (f BatchImporterFunc) ImportAlternatesBatch(ctx context.Context, req ImportBatchRequest) ([]string, error) {
	if f == nil {
		return nil, &object.CapabilityUnavailableError{Capability: "BatchImporter", Subject: "object/multi"}
	}
	return f(ctx, req)
}

// PersisterImporter adapts any [object.Persister] (and optional
// [promisor.Persister] via [object.UnwrapAs]) into a [BatchImporter].
func PersisterImporter(p object.Persister) BatchImporter {
	if p == nil {
		panic("multi: nil Persister in PersisterImporter is misuse")
	}
	return BatchImporterFunc(func(ctx context.Context, req ImportBatchRequest) ([]string, error) {
		loadLeaves := func(ids []object.ID) ([]object.Object, error) {
			out := make([]object.Object, 0, len(ids))
			for _, id := range ids {
				obj, err := req.Source.Object(ctx, id)
				if err != nil {
					return nil, err
				}
				data, err := object.ReadAll(ctx, obj)
				if err != nil {
					return nil, object.AttachSourceErrorID(id, err)
				}
				leaf, err := object.NewLazyObject(id, obj.Kind(), object.NewBytesContent(data), nil)
				if err != nil {
					return nil, err
				}
				out = append(out, leaf)
			}
			return out, nil
		}
		if len(req.PromisorIDs) > 0 {
			leaves, err := loadLeaves(req.PromisorIDs)
			if err != nil {
				return nil, err
			}
			if ps, ok := object.UnwrapAs[promisor.Persister](p); ok {
				if err := ps.PersistPromisor(ctx, leaves...); err != nil {
					return nil, err
				}
			} else if err := p.Persist(ctx, leaves...); err != nil {
				return nil, err
			}
		}
		if len(req.OrdinaryIDs) > 0 {
			leaves, err := loadLeaves(req.OrdinaryIDs)
			if err != nil {
				return nil, err
			}
			if err := p.Persist(ctx, leaves...); err != nil {
				return nil, err
			}
		}
		return nil, nil
	})
}

// AlternatesLoader refreshes and returns the active alternate checkers and
// expected raw entry list before importing during [Dissociate].
type AlternatesLoader interface {
	LoadAlternates(ctx context.Context) ([]object.Checker, []string, error)
}

// AlternatesLoaderFunc adapts a function to [AlternatesLoader].
type AlternatesLoaderFunc func(ctx context.Context) ([]object.Checker, []string, error)

// LoadAlternates invokes f(ctx).
func (f AlternatesLoaderFunc) LoadAlternates(ctx context.Context) ([]object.Checker, []string, error) {
	if f == nil {
		return nil, nil, &object.CapabilityUnavailableError{Capability: "AlternatesLoader", Subject: "object/multi"}
	}
	return f(ctx)
}

// StaticAlternates returns an [AlternatesLoader] backed by fixed alternate
// checkers and raw entries read from backend.
func StaticAlternates(backend AlternatesBackend, alts ...object.Checker) AlternatesLoader {
	if backend == nil {
		panic("multi: nil AlternatesBackend in StaticAlternates is misuse")
	}
	cloned := slices.Clone(alts)
	return AlternatesLoaderFunc(func(ctx context.Context) ([]object.Checker, []string, error) {
		rawData, err := backend.ReadAlternates(ctx)
		if err != nil {
			return nil, nil, err
		}
		return slices.Clone(cloned), ParseAlternates(rawData), nil
	})
}

// DissociateResult reports the outcome of a completed [Dissociate] call.
type DissociateResult struct {
	ImportedObjects []object.ID
	WrittenPacks    []string
	RemovedEntries  []string
}

// DissociateConfig configures store-agnostic [Dissociate] execution.
type DissociateConfig struct {
	Format         object.Format
	Subject        string
	Clock          object.Clock
	Precious       bool
	MaintWaitBound time.Duration
	LockWaitBound  time.Duration

	Union      UnionSource
	Local      LocalStore
	Alternates AlternatesLoader

	Importer     BatchImporter
	Backend      AlternatesBackend
	Canonicalize func(string) string
	RootSources  []gc.RootSource
	Shallow      shallow.Source

	HoldExclusive func(ctx context.Context, waitBound time.Duration, fn func(context.Context) error) error
	CompactLocal  func(ctx context.Context) ([]string, error)
	SyncLocal     func(ctx context.Context, requiredLocalIDs []object.ID) error
	BeforeImport  func(ctx context.Context) error
	BeforeClear   func(ctx context.Context) error
}

func idSliceSet(ids []object.ID) map[object.ID]bool {
	if len(ids) == 0 {
		return nil
	}
	out := make(map[object.ID]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out
}

func verifyNonboundaryRootClosure(
	ctx context.Context,
	format object.Format,
	local LocalStore,
	rootIDs []object.ID,
	promisedMap map[object.ID]object.ID,
	shallowSet map[object.ID]bool,
) ([]object.ID, error) {
	type workItem struct {
		id           object.ID
		expectedKind object.Kind
	}
	visitedKind := make(map[object.ID]object.Kind, len(rootIDs))
	queue := make([]workItem, 0, len(rootIDs))
	for _, rid := range rootIDs {
		queue = append(queue, workItem{id: rid, expectedKind: object.KindInvalid})
	}
	for len(queue) > 0 {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		item := queue[0]
		queue = queue[1:]
		if prevKind, seen := visitedKind[item.id]; seen {
			if item.expectedKind != object.KindInvalid && prevKind != item.expectedKind {
				return nil, &object.UnexpectedObjectTypeError{
					ID:       item.id,
					Expected: item.expectedKind,
					Actual:   prevKind,
				}
			}
			continue
		}
		obj, oErr := local.Object(ctx, item.id)
		if oErr != nil {
			if errors.Is(oErr, object.ErrNotFound) || errors.Is(oErr, promisor.ErrPromised) {
				if _, promised := promisedMap[item.id]; promised {
					continue
				}
				return nil, &object.MissingObjectError{ID: item.id}
			}
			return nil, object.AttachSourceErrorID(item.id, oErr)
		}
		actualKind := obj.Kind()
		if item.expectedKind != object.KindInvalid && actualKind != item.expectedKind {
			return nil, &object.UnexpectedObjectTypeError{
				ID:       item.id,
				Expected: item.expectedKind,
				Actual:   actualKind,
			}
		}
		raw, rdErr := object.ReadAll(ctx, obj)
		if rdErr != nil {
			return nil, object.AttachSourceErrorID(item.id, rdErr)
		}
		links, lErr := object.ReadLinks(format, actualKind, raw)
		if lErr != nil {
			if mal := (*object.MalformedObjectError)(nil); errors.As(lErr, &mal) && !mal.ID.IsSet() {
				mal.ID = item.id
			}
			return nil, object.AttachSourceErrorID(item.id, lErr)
		}
		visitedKind[item.id] = actualKind
		for _, link := range links {
			if actualKind == object.KindCommit && link.ExpectedKind == object.KindCommit && shallowSet[item.id] {
				continue
			}
			queue = append(queue, workItem{id: link.ID, expectedKind: link.ExpectedKind})
		}
	}
	return slices.Collect(maps.Keys(visitedKind)), nil
}

// Dissociate imports all alternate-only objects into Local with preserved ages
// and promisor provenance, runs optional retain-all local compaction, verifies
// local coverage and nonboundary root reachability closure under the edit's
// exclusive hold, durably syncs all required local objects, and atomically
// clears Backend's alternates list.
func Dissociate(ctx context.Context, cfg DissociateConfig) (DissociateResult, error) {
	if cfg.Precious {
		return DissociateResult{}, &gc.RemovalRefusedError{
			Subject: cmp.Or(cfg.Subject, "object/multi"),
		}
	}
	if cfg.MaintWaitBound < 0 || cfg.LockWaitBound < 0 {
		return DissociateResult{}, &gc.InvalidOptionsError{
			Option: "Dissociate.waitBound",
			Reason: fmt.Sprintf("wait bounds must be nonnegative (maint=%v lock=%v)", cfg.MaintWaitBound, cfg.LockWaitBound),
		}
	}
	if err := checkContext(ctx); err != nil {
		return DissociateResult{}, err
	}
	if !cfg.Format.Valid() {
		return DissociateResult{}, &object.InvalidIDError{Format: cfg.Format}
	}
	if cfg.Union == nil || cfg.Local == nil || cfg.Alternates == nil || cfg.Importer == nil || cfg.Backend == nil {
		panic("multi: nil Union, Local, Alternates, Importer, or AlternatesBackend in Dissociate is misuse")
	}
	importer := cfg.Importer
	clock := cmp.Or(cfg.Clock, object.SystemClock())

	withExclusive := func(fn func(context.Context) error) error {
		if cfg.HoldExclusive != nil {
			return cfg.HoldExclusive(ctx, cfg.MaintWaitBound, fn)
		}
		return fn(ctx)
	}

	var (
		noAlternates    bool
		expectedEntries []string
		unionIDs        []object.ID
		imported        []object.ID
		writtenPacks    []string
	)

	// Phase 1: Enumerate local-first union and import alternate-only objects with marks.
	if err := withExclusive(func(lockCtx context.Context) error {
		if cfg.BeforeImport != nil {
			if err := cfg.BeforeImport(lockCtx); err != nil {
				return err
			}
		}
		var (
			alts []object.Checker
			err  error
		)
		alts, expectedEntries, err = cfg.Alternates.LoadAlternates(lockCtx)
		if err != nil {
			return err
		}
		if len(alts) == 0 && len(expectedEntries) == 0 {
			noAlternates = true
			return nil
		}

		if err := cfg.Union.Each(lockCtx, func(id object.ID) error {
			unionIDs = append(unionIDs, id)
			return nil
		}); err != nil {
			return err
		}

		altPromSets := make([]map[object.ID]bool, len(alts))
		for i, alt := range alts {
			if _, ok := object.UnwrapAs[PromisorObjectChecker](alt); ok {
				continue
			}
			if ps, ok := object.UnwrapAs[promisor.Source](alt); ok {
				pObjs, pErr := ps.PromisorObjects(lockCtx)
				if pErr != nil {
					return pErr
				}
				altPromSets[i] = idSliceSet(pObjs)
			}
		}

		var (
			ordinaryToImport, promisorToImport []object.ID
			importedAges                       = make(map[object.ID]time.Time)
			altPromRefs                        []promisor.Ref
		)
		now := clock.Now()
		for _, id := range unionIDs {
			local, lErr := cfg.Local.Has(lockCtx, id)
			if lErr != nil {
				return lErr
			}
			if local {
				continue
			}
			var (
				foundInAlt, isPromInAlt bool
				bestAge                 time.Time
			)
			for i, alt := range alts {
				if alt == nil {
					continue
				}
				ok, hErr := alt.Has(lockCtx, id)
				if hErr != nil {
					return hErr
				}
				if !ok {
					continue
				}
				foundInAlt = true
				if poc, hasPOC := object.UnwrapAs[PromisorObjectChecker](alt); hasPOC {
					prom, pErr := poc.IsPromisorObject(lockCtx, id)
					if pErr != nil {
						return pErr
					}
					if prom {
						isPromInAlt = true
					}
				} else if altPromSets[i][id] {
					isPromInAlt = true
				}
				if ar, hasAR := object.UnwrapAs[gc.AgeReader](alt); hasAR {
					age, aErr := ar.Age(lockCtx, id)
					if aErr != nil {
						if !errors.Is(aErr, object.ErrNotFound) {
							return aErr
						}
					} else if bestAge.IsZero() || age.After(bestAge) {
						bestAge = age
					}
				}
			}
			if !foundInAlt {
				return &object.MissingObjectError{ID: id}
			}
			importedAges[id] = cmp.Or(bestAge, now)
			imported = append(imported, id)
			if isPromInAlt {
				promisorToImport = append(promisorToImport, id)
			} else {
				ordinaryToImport = append(ordinaryToImport, id)
			}
		}

		for _, alt := range alts {
			if prp, ok := object.UnwrapAs[PromisorRefProvider](alt); ok {
				refs, rErr := prp.PromisorRefs(lockCtx)
				if rErr != nil {
					return rErr
				}
				altPromRefs = append(altPromRefs, refs...)
			}
		}

		if len(promisorToImport) > 0 || len(ordinaryToImport) > 0 {
			var impErr error
			writtenPacks, impErr = importer.ImportAlternatesBatch(lockCtx, ImportBatchRequest{
				Source:       cfg.Union,
				OrdinaryIDs:  ordinaryToImport,
				PromisorIDs:  promisorToImport,
				Ages:         importedAges,
				PromisorRefs: promisor.UnionRefs(altPromRefs),
				Now:          now,
			})
			if impErr != nil {
				return impErr
			}
		}
		object.SortIDs(imported)
		return nil
	}); err != nil || noAlternates {
		return DissociateResult{}, err
	}

	// Phase 2: Retain-all all-into-one compaction round over the imported local store.
	if cfg.CompactLocal != nil {
		compactPacks, cErr := cfg.CompactLocal(ctx)
		if cErr != nil {
			return DissociateResult{}, cErr
		}
		if len(compactPacks) > 0 {
			writtenPacks = compactPacks
		}
	}

	// Phase 3: Under exclusive hold + alternates lock, verify captured unionIDs and
	// current nonboundary root closure in Local, sync all required local objects,
	// and atomically clear Backend.
	var result DissociateResult
	if err := withExclusive(func(lockCtx context.Context) error {
		if cfg.BeforeClear != nil {
			if err := cfg.BeforeClear(lockCtx); err != nil {
				return err
			}
		}

		editRes, err := UpdateAlternates(lockCtx, cfg.Backend, expectedEntries, AlternateEditOptions{
			Canonicalize:   cfg.Canonicalize,
			LockWaitBound:  cfg.LockWaitBound,
			ConflictReason: "info/alternates changed during Dissociate",
		}, func(vCtx context.Context, _ []string) ([]string, error) {
			for _, id := range unionIDs {
				local, lErr := cfg.Local.Has(vCtx, id)
				if lErr != nil {
					return nil, lErr
				}
				if !local {
					return nil, &object.MissingObjectError{ID: id}
				}
			}

			var rootIDs []object.ID
			seenRoots := make(map[object.ID]struct{})
			for _, src := range cfg.RootSources {
				if src == nil {
					continue
				}
				ids, rErr := src.Roots(vCtx)
				if rErr != nil {
					return nil, rErr
				}
				for _, id := range ids {
					if err := object.AdmitLookup(vCtx, cfg.Format, id); err != nil {
						return nil, err
					}
					if _, ok := seenRoots[id]; !ok {
						seenRoots[id] = struct{}{}
						rootIDs = append(rootIDs, id)
					}
				}
			}

			var rootReachable []object.ID
			if len(rootIDs) > 0 {
				localNoFetch := promisor.WithoutFetch(vCtx)
				promisedMap, pErr := promisor.PromisedIDMap(localNoFetch, cfg.Local)
				if pErr != nil {
					return nil, pErr
				}
				var shallowIDs []object.ID
				hasExplicitShallow := cfg.Shallow != nil
				if fn, isFn := cfg.Shallow.(shallow.SourceFunc); isFn && fn == nil {
					hasExplicitShallow = false
				}
				if hasExplicitShallow {
					var sErr error
					shallowIDs, sErr = cfg.Shallow.ShallowBoundary(localNoFetch)
					if sErr != nil {
						return nil, sErr
					}
				} else if sb, ok := object.UnwrapAs[shallow.Source](cfg.Local); ok {
					var sErr error
					shallowIDs, sErr = sb.ShallowBoundary(localNoFetch)
					if sErr != nil {
						return nil, sErr
					}
				} else if sb, ok := object.UnwrapAs[shallow.Source](cfg.Union); ok {
					var sErr error
					shallowIDs, sErr = sb.ShallowBoundary(localNoFetch)
					if sErr != nil {
						return nil, sErr
					}
				}
				var wErr error
				rootReachable, wErr = verifyNonboundaryRootClosure(localNoFetch, cfg.Format, cfg.Local, rootIDs, promisedMap, idSliceSet(shallowIDs))
				if wErr != nil {
					return nil, wErr
				}
			}

			requiredIDs := object.NormalizeIDSet(slices.Concat(unionIDs, rootReachable))
			if len(requiredIDs) > 0 && cfg.SyncLocal != nil {
				if err := cfg.SyncLocal(vCtx, requiredIDs); err != nil {
					return nil, err
				}
			}
			return nil, nil
		})
		if err != nil {
			return err
		}

		result = DissociateResult{
			ImportedObjects: imported,
			WrittenPacks:    writtenPacks,
			RemovedEntries:  editRes.OldEntries,
		}
		return nil
	}); err != nil {
		return DissociateResult{}, err
	}
	return result, nil
}
