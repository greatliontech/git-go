package gc

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
)

// RetentionMode selects which objects a reachability closure or collection round retains.
type RetentionMode uint8

const (
	// RetentionRemoveRemovable removes unreachable objects older than Cutoff
	// that are not in kept packs or otherwise protected.
	RetentionRemoveRemovable RetentionMode = iota
	// RetentionRetainAll retains all stored objects regardless of reachability.
	RetentionRetainAll
	// RetentionEvictPromisor evicts promisor objects while retaining non-promisor objects.
	RetentionEvictPromisor
)

var retentionNames = [...]string{"remove-removable", "retain-all", "evict-promisor"}

// Valid reports whether r is a defined [RetentionMode].
func (r RetentionMode) Valid() bool { return int(r) < len(retentionNames) }

// String returns the canonical name of r.
func (r RetentionMode) String() string {
	if r.Valid() {
		return retentionNames[r]
	}
	return "unknown"
}

// AbsentEdge records a missing target object referenced by From during reachability traversal.
type AbsentEdge struct {
	From   object.ID
	Target object.ID
}

// ObjectRecord describes a stored object for reachability closure classification.
type ObjectRecord struct {
	ID         object.ID
	Age        time.Time
	InKeptPack bool
}

// ClosureInput configures [ComputeReachabilityClosure].
type ClosureInput struct {
	Reader            object.Reader
	LiveRoots         []object.ID
	RecentWrites      []object.ID
	ShallowBoundaries []object.ID
	PromisorProtected []object.ID
	PromisedExempt    map[object.ID]struct{}
	Retention         RetentionMode
	Cutoff            time.Time
	Filter            func(id object.ID, kind object.Kind, size uint64) bool
	StoredObjects     []ObjectRecord
}

// ClosureResult holds the retained/removed classification and absent edges from [ComputeReachabilityClosure].
type ClosureResult struct {
	RetainedIDs []object.ID
	RemovedIDs  []object.ID
	AbsentEdges []AbsentEdge
}

// ReachabilityBFSConfig configures low-level reachability breadth-first traversal.
type ReachabilityBFSConfig struct {
	RootSeeds         map[object.ID]bool
	ExtraSeeds        map[object.ID]bool
	Boundaries        map[object.ID]bool
	ShallowCommits    map[object.ID]bool
	PromSeeds         map[object.ID]bool
	Filter            func(id object.ID, kind object.Kind, size uint64) bool
	TolerateRawBroken bool
	CheckMissingRoots bool
	Resolve           func(id object.ID) (object.Format, object.Kind, uint64, []byte, bool, error)
	HasChild          func(id object.ID) (bool, error)
}

type bfsItem struct {
	id       object.ID
	fromRoot bool
}

func idSet(ids ...object.ID) map[object.ID]bool {
	m := make(map[object.ID]bool, len(ids))
	for _, id := range ids {
		m[id] = true
	}
	return m
}

// WalkReachabilityBFS traverses the object graph according to cfg, returning
// the root-reachable set, full reachable set, and any unexcused absent edges.
func WalkReachabilityBFS(ctx context.Context, cfg ReachabilityBFSConfig) (map[object.ID]bool, map[object.ID]bool, []AbsentEdge, error) {
	if ctx == nil {
		panic("gc: nil context.Context in WalkReachabilityBFS is misuse")
	}
	seedCap := max(len(cfg.RootSeeds)+len(cfg.ExtraSeeds), 16)
	rootReachable := make(map[object.ID]bool, seedCap)
	reachable := make(map[object.ID]bool, seedCap)
	protectedChain := make(map[object.ID]bool)
	childState := make(map[object.ID]uint8, seedCap)
	var absentEdges []AbsentEdge
	queue := make([]bfsItem, 0, seedCap)
	enqueue := func(id object.ID, fromRoot, isProt bool) {
		if cfg.Boundaries[id] {
			return
		}
		if isProt || cfg.PromSeeds[id] {
			protectedChain[id] = true
		}
		if fromRoot {
			if !rootReachable[id] {
				rootReachable[id] = true
				reachable[id] = true
				queue = append(queue, bfsItem{id: id, fromRoot: true})
			}
		} else if !reachable[id] {
			reachable[id] = true
			queue = append(queue, bfsItem{id: id, fromRoot: false})
		}
	}
	rootSeedList := slices.Collect(maps.Keys(cfg.RootSeeds))
	object.SortIDs(rootSeedList)
	for _, id := range rootSeedList {
		enqueue(id, true, cfg.PromSeeds[id])
	}
	extraSeedList := slices.Collect(maps.Keys(cfg.ExtraSeeds))
	object.SortIDs(extraSeedList)
	for _, id := range extraSeedList {
		enqueue(id, false, cfg.PromSeeds[id])
	}
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return rootReachable, reachable, absentEdges, err
		}
		item := queue[0]
		queue = queue[1:]
		format, kind, objSize, payload, found, rErr := cfg.Resolve(item.id)
		if rErr != nil || !found || (cfg.Filter != nil && !cfg.Filter(item.id, kind, objSize)) {
			if rErr != nil && !(cfg.TolerateRawBroken && errors.Is(rErr, object.ErrCorrupt)) {
				return rootReachable, reachable, absentEdges, object.AttachSourceErrorID(item.id, rErr)
			}
			if rErr == nil && !found && cfg.CheckMissingRoots && item.fromRoot && !protectedChain[item.id] {
				absentEdges = append(absentEdges, AbsentEdge{From: item.id, Target: item.id})
			}
			if rErr == nil && (found || cfg.CheckMissingRoots) && !cfg.PromSeeds[item.id] {
				delete(reachable, item.id)
				delete(rootReachable, item.id)
			}
			continue
		}
		if kind == object.KindBlob {
			continue
		}
		links, lErr := object.ReadLinks(format, kind, payload)
		if lErr != nil {
			if !cfg.TolerateRawBroken {
				return rootReachable, reachable, absentEdges, object.AttachSourceErrorID(item.id, lErr)
			}
			continue
		}
		isProt := protectedChain[item.id] || cfg.PromSeeds[item.id]
		for _, link := range links {
			if cfg.Boundaries[link.ID] {
				continue
			}
			var childFound bool
			switch childState[link.ID] {
			case 1:
				childFound = false
			case 2:
				childFound = true
			default:
				var cErr error
				childFound, cErr = cfg.HasChild(link.ID)
				if cErr != nil {
					return rootReachable, reachable, absentEdges, object.AttachSourceErrorID(item.id, cErr)
				}
				if childFound {
					childState[link.ID] = 2
				} else {
					childState[link.ID] = 1
				}
			}
			noReport := (kind == object.KindCommit && link.ExpectedKind == object.KindCommit && cfg.ShallowCommits[item.id]) || isProt
			if !childFound && !noReport {
				absentEdges = append(absentEdges, AbsentEdge{From: item.id, Target: link.ID})
			}
			if childFound {
				enqueue(link.ID, item.fromRoot, isProt)
			}
		}
	}
	return rootReachable, reachable, absentEdges, nil
}

func admitInputIDs(ctx context.Context, expectedFormat object.Format, groups ...[]object.ID) error {
	if expectedFormat.Valid() {
		for _, g := range groups {
			for _, id := range g {
				if id.IsSet() && id.Format() != expectedFormat {
					return &object.FormatMismatchError{
						Expected: expectedFormat,
						Actual:   id.Format(),
						ID:       id,
					}
				}
			}
		}
	}
	for _, g := range groups {
		for _, id := range g {
			if !id.IsSet() || id.IsNull() {
				return &object.InvalidLookupArgumentError{ID: id}
			}
		}
	}
	return ctx.Err()
}

// ComputeReachabilityClosure traverses the object graph from in.LiveRoots,
// in.RecentWrites, in.PromisorProtected, and young stored objects, returning
// the retained and removable object sets along with any absent edges.
func ComputeReachabilityClosure(ctx context.Context, in ClosureInput) (ClosureResult, error) {
	if ctx == nil {
		panic("gc: nil context.Context in ComputeReachabilityClosure is misuse")
	}
	if in.Reader == nil {
		panic("gc: nil object.Reader in ComputeReachabilityClosure is misuse")
	}
	if !in.Retention.Valid() {
		return ClosureResult{}, &InvalidOptionsError{
			Option: "Retention",
			Reason: "unknown retention mode",
		}
	}
	var expectedFormat object.Format
	if fmtReader, ok := object.UnwrapAs[object.Formatter](in.Reader); ok {
		expectedFormat = fmtReader.Format()
	}
	if !expectedFormat.Valid() {
		for _, r := range in.StoredObjects {
			if r.ID.IsSet() {
				expectedFormat = r.ID.Format()
				break
			}
		}
	}
	exemptIDs := slices.Collect(maps.Keys(in.PromisedExempt))
	object.SortIDs(exemptIDs)
	if err := admitInputIDs(ctx, expectedFormat, in.LiveRoots, in.RecentWrites, in.ShallowBoundaries, in.PromisorProtected, exemptIDs); err != nil {
		return ClosureResult{}, err
	}
	rootSeeds := idSet(in.LiveRoots...)
	extraSeeds := idSet(in.RecentWrites...)
	var promSeeds map[object.ID]bool
	if in.Retention != RetentionEvictPromisor {
		promSeeds = idSet(in.PromisorProtected...)
		maps.Copy(extraSeeds, promSeeds)
	}
	young := func(r ObjectRecord) bool {
		return !in.Cutoff.IsZero() && !r.Age.Before(in.Cutoff)
	}
	for _, r := range in.StoredObjects {
		if young(r) {
			extraSeeds[r.ID] = true
		}
	}
	localCtx := promisor.WithoutFetch(ctx)
	checker, hasChecker := object.UnwrapAs[object.Checker](in.Reader)
	resolveObj := func(id object.ID) (object.Format, object.Kind, uint64, []byte, bool, error) {
		obj, err := in.Reader.Object(localCtx, id)
		if err != nil {
			if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
				return object.FormatUnset, object.KindInvalid, 0, nil, false, nil
			}
			return object.FormatUnset, object.KindInvalid, 0, nil, false, err
		}
		if obj.Kind() == object.KindBlob {
			var sz uint64
			if in.Filter != nil {
				sz, err = obj.Size(localCtx)
			}
			return obj.Format(), object.KindBlob, sz, nil, err == nil, err
		}
		raw, err := object.ReadAll(localCtx, obj)
		return obj.Format(), obj.Kind(), uint64(len(raw)), raw, err == nil, err
	}
	_, reachable, absentEdges, err := WalkReachabilityBFS(localCtx, ReachabilityBFSConfig{
		RootSeeds:         rootSeeds,
		ExtraSeeds:        extraSeeds,
		Boundaries:        idSet(exemptIDs...),
		ShallowCommits:    idSet(in.ShallowBoundaries...),
		PromSeeds:         promSeeds,
		Filter:            in.Filter,
		CheckMissingRoots: true,
		Resolve:           resolveObj,
		HasChild: func(id object.ID) (bool, error) {
			if hasChecker {
				return checker.Has(localCtx, id)
			}
			_, err := in.Reader.Object(localCtx, id)
			if err != nil {
				if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
					return false, nil
				}
				return false, err
			}
			return true, nil
		},
	})
	if promSeeds != nil {
		maps.Copy(reachable, promSeeds)
	}
	retained := make([]object.ID, 0, len(in.StoredObjects))
	var removed []object.ID
	for _, r := range in.StoredObjects {
		if reachable[r.ID] || r.InKeptPack || in.Retention == RetentionRetainAll || young(r) {
			retained = append(retained, r.ID)
		} else {
			removed = append(removed, r.ID)
		}
	}
	return ClosureResult{
		RetainedIDs: object.NormalizeIDSet(retained),
		RemovedIDs:  object.NormalizeIDSet(removed),
		AbsentEdges: absentEdges,
	}, err
}
