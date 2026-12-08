package gc

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
)

// AgeReader is an optional store capability reporting the modification age of
// a stored object for grace-period pruning.
type AgeReader interface {
	Age(ctx context.Context, id object.ID) (time.Time, error)
}

// CollectOptions configures a store-agnostic mark-and-sweep [Collect] pass.
type CollectOptions struct {
	// RootSources supplies reachability root sets for collection.
	RootSources []RootSource
	// RecentWrites supplies recently written object IDs to retain transitively.
	RecentWrites []object.ID
	// ShallowBoundaries optionally overrides shallow boundary commit IDs
	// (including an explicit empty override via [opt.SliceOf]). When unset,
	// [shallow.ResolveBoundary] is queried across store layers automatically.
	ShallowBoundaries opt.Slice[object.ID]
	// PromisorProtected optionally supplies additional promisor root IDs.
	// When store implements or unwraps to [promisor.Source],
	// PromisorObjects(ctx) and PromisedIDs(ctx) are also queried automatically.
	PromisorProtected []object.ID
	// PromisedExempt optionally supplies known promised object IDs.
	PromisedExempt map[object.ID]struct{}
	// Cutoff is the grace-period timestamp; unreachable objects with
	// Age >= Cutoff are retained. Zero means no grace-period retention.
	Cutoff time.Time
	// Retention selects how unreachable objects are treated.
	Retention RetentionMode
	// Filter optionally restricts traversal to objects satisfying Filter.
	Filter func(id object.ID, kind object.Kind, size uint64) bool
	// Precious refuses any non-empty deletion with [ErrRemovalRefused].
	Precious bool
	// AgeOf optionally returns the modification age of id. When nil, Collect
	// queries [AgeReader] if store implements or unwraps to it.
	AgeOf func(ctx context.Context, id object.ID) (time.Time, error)
	// InKeptPack optionally reports whether id is held in a kept/protected pack.
	InKeptPack func(id object.ID) bool
}

// DefaultCollectOptions returns explicit default [CollectOptions] configured
// with [RetentionRemoveRemovable].
func DefaultCollectOptions() CollectOptions {
	return CollectOptions{
		Retention: RetentionRemoveRemovable,
	}
}

// CollectResult summarizes the outcome of a store-agnostic [Collect] pass.
type CollectResult struct {
	RetainedIDs []object.ID
	RemovedIDs  []object.ID
	AbsentEdges []AbsentEdge
}

// Collect runs a store-agnostic mark-and-sweep garbage collection pass over r,
// resolving [object.Formatter], [object.Scanner], and [object.Deleter] via
// [object.UnwrapAs].
func Collect(ctx context.Context, r object.Reader, opts CollectOptions) (CollectResult, error) {
	if ctx == nil {
		panic("gc: nil context.Context in Collect is misuse")
	}
	if r == nil {
		panic("gc: nil object.Reader in Collect is misuse")
	}
	if !opts.Retention.Valid() {
		return CollectResult{}, &InvalidOptionsError{
			Option: "Retention",
			Reason: "unknown retention mode",
		}
	}

	formatter, hasFormatter := object.UnwrapAs[object.Formatter](r)
	if !hasFormatter {
		return CollectResult{}, &object.CapabilityUnavailableError{
			Capability: "object.Formatter",
			Subject:    "gc.Collect",
		}
	}
	scanner, hasScanner := object.UnwrapAs[object.Scanner](r)
	if !hasScanner {
		return CollectResult{}, &object.CapabilityUnavailableError{
			Capability: "object.Scanner",
			Subject:    "gc.Collect",
		}
	}
	del, hasDeleter := object.UnwrapAs[object.Deleter](r)
	if !hasDeleter {
		return CollectResult{}, &object.CapabilityUnavailableError{
			Capability: "object.Deleter",
			Subject:    "gc.Collect",
		}
	}

	format := formatter.Format()
	if !format.Valid() {
		return CollectResult{}, &object.InvalidIDError{Format: format}
	}
	exemptIDs := slices.Collect(maps.Keys(opts.PromisedExempt))
	object.SortIDs(exemptIDs)
	explicitShallow, hasExplicitShallow := opts.ShallowBoundaries.Get()
	if err := admitInputIDs(ctx, format, opts.RecentWrites, explicitShallow, opts.PromisorProtected, exemptIDs); err != nil {
		return CollectResult{}, err
	}

	var roots []object.ID
	for _, rs := range opts.RootSources {
		if rs == nil {
			continue
		}
		rIDs, err := rs.Roots(ctx)
		if err != nil {
			return CollectResult{}, err
		}
		roots = append(roots, rIDs...)
	}
	if err := admitInputIDs(ctx, format, roots); err != nil {
		return CollectResult{}, err
	}
	roots = object.NormalizeIDSet(roots)

	var shallowBounds []object.ID
	if hasExplicitShallow {
		shallowBounds = object.NormalizeIDSet(explicitShallow)
	} else {
		sb, err := shallow.ResolveBoundary(ctx, format, nil, r)
		if err != nil {
			return CollectResult{}, err
		}
		shallowBounds = sb
	}

	var promisorProtected []object.ID
	if opts.Retention != RetentionEvictPromisor {
		promisorProtected = slices.Clone(opts.PromisorProtected)
		localPromisorRoot := r
		if spp, ok := object.UnwrapAs[object.SourcePartitionProvider](r); ok {
			if loc := spp.LocalObjectSource(); loc != nil {
				localPromisorRoot = loc
			}
		}
		localSources, err := promisor.DiscoverSources(ctx, localPromisorRoot)
		if err != nil {
			return CollectResult{}, err
		}
		for _, ps := range localSources {
			pObjs, err := ps.PromisorObjects(ctx)
			if err != nil {
				return CollectResult{}, err
			}
			promisorProtected = append(promisorProtected, pObjs...)
		}
	}
	promisedExempt := make(map[object.ID]struct{}, len(opts.PromisedExempt))
	for _, id := range exemptIDs {
		promisedExempt[id] = struct{}{}
	}
	allSources, err := promisor.DiscoverSources(ctx, r)
	if err != nil {
		return CollectResult{}, err
	}
	for _, ps := range allSources {
		pIDs, err := ps.PromisedIDs(ctx)
		if err != nil {
			return CollectResult{}, err
		}
		for _, id := range pIDs {
			promisedExempt[id] = struct{}{}
		}
	}
	promisorProtected = object.NormalizeIDSet(promisorProtected)

	ageFn := opts.AgeOf
	if ageFn == nil {
		if ar, ok := object.UnwrapAs[AgeReader](r); ok {
			ageFn = ar.Age
		}
	}

	storedObjects := make([]ObjectRecord, 0, max(len(roots)*4, 64))
	err = scanner.Each(ctx, func(id object.ID) error {
		rec := ObjectRecord{
			ID:         id,
			InKeptPack: opts.InKeptPack != nil && opts.InKeptPack(id),
		}
		if ageFn != nil && !opts.Cutoff.IsZero() {
			age, err := ageFn(ctx, id)
			if err != nil && !errors.Is(err, object.ErrNotFound) {
				return err
			}
			rec.Age = age
		}
		storedObjects = append(storedObjects, rec)
		return nil
	})
	if err != nil {
		return CollectResult{}, err
	}

	closure, err := ComputeReachabilityClosure(ctx, ClosureInput{
		Reader:            r,
		LiveRoots:         roots,
		RecentWrites:      opts.RecentWrites,
		ShallowBoundaries: shallowBounds,
		PromisorProtected: promisorProtected,
		PromisedExempt:    promisedExempt,
		Retention:         opts.Retention,
		Cutoff:            opts.Cutoff,
		Filter:            opts.Filter,
		StoredObjects:     storedObjects,
	})
	if err != nil {
		return CollectResult{}, err
	}
	if len(closure.AbsentEdges) > 0 {
		edge := closure.AbsentEdges[0]
		return CollectResult{
			RetainedIDs: closure.RetainedIDs,
			RemovedIDs:  closure.RemovedIDs,
			AbsentEdges: closure.AbsentEdges,
		}, &RemovalRefusedError{
			Subject: edge.Target.String(),
			Reason:  fmt.Sprintf("reachable object %s referenced by %s is absent and unpromised", edge.Target, edge.From),
		}
	}

	if len(closure.RemovedIDs) > 0 {
		if opts.Precious {
			return CollectResult{
				RetainedIDs: closure.RetainedIDs,
				RemovedIDs:  closure.RemovedIDs,
			}, &RemovalRefusedError{
				Subject: closure.RemovedIDs[0].String(),
				Reason:  "precious objects store forbids object deletion",
			}
		}
		if err := del.Delete(ctx, closure.RemovedIDs...); err != nil {
			return CollectResult{}, err
		}
	}

	return CollectResult{
		RetainedIDs: closure.RetainedIDs,
		RemovedIDs:  closure.RemovedIDs,
	}, nil
}
