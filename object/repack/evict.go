package repack

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
)

// PromisorEvictor is implemented by stores supporting promisor object eviction.
type PromisorEvictor interface {
	EvictPromisor(ctx context.Context, opts EvictPromisorOptions) (RemovalRoundResult, error)
}

// EvictPromisorOptions configures promisor pack eviction.
type EvictPromisorOptions struct {
	PromisorIdentities  []string
	ExcludedPacks       []string
	EvictedRefName      string
	BlobSizeLimit       int64
	Filter              func(id object.ID, kind object.Kind, size uint64) bool
	RootSources         []gc.RootSource
	GracePeriod         time.Duration
	HoldBound           time.Duration
	LayoutLockWaitBound time.Duration
}

// DefaultEvictPromisorOptions returns sensible explicit defaults for [EvictPromisorOptions].
func DefaultEvictPromisorOptions() EvictPromisorOptions {
	return EvictPromisorOptions{}
}

// Validate checks that opts specifies valid promisor eviction criteria and options.
func (opts EvictPromisorOptions) Validate() error {
	if err := validateEvictedRefName(opts.EvictedRefName); err != nil {
		return err
	}
	if opts.BlobSizeLimit < 0 {
		return &InvalidEvictPromisorOptionsError{Field: "BlobSizeLimit", Reason: "blob size limit must be non-negative"}
	}
	if opts.BlobSizeLimit == 0 && opts.Filter == nil {
		return &InvalidEvictPromisorOptionsError{Field: "Filter", Reason: "promisor eviction requires a positive BlobSizeLimit or Filter"}
	}
	return nil
}

// EvictPromisor validates opts and delegates promisor eviction to ev.
func EvictPromisor(ctx context.Context, ev PromisorEvictor, opts EvictPromisorOptions) (RemovalRoundResult, error) {
	if ctx == nil || ev == nil {
		panic("repack: nil context or PromisorEvictor in EvictPromisor is misuse")
	}
	if err := opts.Validate(); err != nil {
		return RemovalRoundResult{}, err
	}
	return ev.EvictPromisor(ctx, opts)
}

// EvictPromisorOnHost validates o and executes a promisor eviction round on host.
func EvictPromisorOnHost(ctx context.Context, host PackHost, o EvictPromisorOptions) (RemovalRoundResult, error) {
	if ctx == nil || host == nil {
		panic("repack: nil context or PackHost in EvictPromisorOnHost is misuse")
	}
	if host.Precious() {
		return RemovalRoundResult{}, &gc.RemovalRefusedError{Subject: host.Subject()}
	}
	if err := o.Validate(); err != nil {
		return RemovalRoundResult{}, err
	}
	if !hostPromisorConfigured(host) {
		return RemovalRoundResult{}, ErrNotPromisorStore
	}
	rOpts := DefaultRemovalRoundOptions()
	rOpts.Retention = gc.RetentionEvictPromisor
	rOpts.Rewrite = RewritePromisorEviction
	rOpts.PromisorIdentities = o.PromisorIdentities
	rOpts.EvictedRefName = o.EvictedRefName
	rOpts.BlobSizeLimit = o.BlobSizeLimit
	rOpts.Filter = o.Filter
	rOpts.RootSources = o.RootSources
	rOpts.GracePeriod = o.GracePeriod
	rOpts.HoldBound = o.HoldBound
	rOpts.LayoutLockWaitBound = o.LayoutLockWaitBound
	rOpts.ExcludedPacks = o.ExcludedPacks
	return RunRemovalRound(ctx, host, rOpts)
}

func wrapBlobSizeFilter(limit int64, orig func(object.ID, object.Kind, uint64) bool) func(object.ID, object.Kind, uint64) bool {
	if limit <= 0 {
		return orig
	}
	lim := uint64(limit)
	return func(id object.ID, kind object.Kind, sz uint64) bool {
		return (kind != object.KindBlob || sz < lim) && (orig == nil || orig(id, kind, sz))
	}
}

func (s *roundState) runPromisorEviction() error {
	filter := wrapBlobSizeFilter(s.opts.BlobSizeLimit, s.opts.Filter)
	promisorIDSet := make(map[object.ID]bool)
	protectedByKeepOrPin := idSet(s.opts.PinnedIDs...)
	protectedByKeepOrExcl := make(map[object.ID]bool)
	delete(protectedByKeepOrPin, object.ID{})
	pinnedPacksByID := make(map[object.ID][]HostPack)
	deferredDecisionPacks := make(map[string]HostPack)
	for _, pf := range s.currentPacks {
		if pf.Promisor {
			addPackIDs(promisorIDSet, pf)
		}
		if pf.Keep || s.excludedStems[pf.Name] {
			addPackIDs(protectedByKeepOrPin, pf)
			addPackIDs(protectedByKeepOrExcl, pf)
		}
		if !pf.Keep && !s.excludedStems[pf.Name] && hostHasActivePins(s.host, pf.Name) {
			addPackIDs(protectedByKeepOrPin, pf)
			for i := range pf.Index.Count() {
				e := pf.Index.Entry(i)
				pinnedPacksByID[e.ID] = append(pinnedPacksByID[e.ID], pf)
			}
		}
	}

	s.removedSet = make(map[object.ID]bool)
	for _, id := range s.allIDs {
		if !promisorIDSet[id] {
			s.res.Retained = append(s.res.Retained, id)
			continue
		}
		kind, keep, err := s.evalFilter(id, filter)
		if err != nil {
			return err
		}
		if kind != object.KindBlob || filter == nil || keep {
			s.res.Retained = append(s.res.Retained, id)
		} else if protectedByKeepOrPin[id] {
			s.res.Protected = append(s.res.Protected, id)
			s.res.Retained = append(s.res.Retained, id)
			if !protectedByKeepOrExcl[id] {
				for _, pf := range pinnedPacksByID[id] {
					deferredDecisionPacks[pf.Name] = pf
				}
			}
		} else {
			s.removedSet[id] = true
			s.res.Removed = append(s.res.Removed, id)
			s.res.Evicted = append(s.res.Evicted, id)
		}
	}
	object.SortIDs(s.res.Retained)
	object.SortIDs(s.res.Removed)
	object.SortIDs(s.res.Evicted)
	object.SortIDs(s.res.Protected)

	markDeferred := func() {
		for _, st := range slices.Sorted(maps.Keys(deferredDecisionPacks)) {
			s.deferPack(deferredDecisionPacks[st])
		}
	}
	if len(s.removedSet) == 0 {
		if len(deferredDecisionPacks) > 0 {
			if err := s.checkFence(); err != nil {
				return err
			}
			markDeferred()
		}
		return s.retireEligibleDeferredPacks()
	}

	var retiringPacks []HostPack
	keepPromSet := make(map[object.ID]bool)
	keepOrdSet := make(map[object.ID]bool)
	var existingPromRefs []promisor.Ref
	for _, pf := range s.currentPacks {
		if packContainsEntry(pf, func(e pack.IndexEntry) bool { return s.removedSet[e.ID] }) {
			retiringPacks = append(retiringPacks, pf)
			if pf.Promisor {
				existingPromRefs = append(existingPromRefs, pf.PromisorRefs...)
				addPackIDs(keepPromSet, pf)
			} else {
				addPackIDs(keepOrdSet, pf)
			}
		}
	}
	for id := range s.removedSet {
		delete(keepPromSet, id)
		delete(keepOrdSet, id)
	}
	var evictedRefs []promisor.Ref
	if s.opts.EvictedRefName != "" {
		evictedRefs = make([]promisor.Ref, len(s.res.Evicted))
		for i, id := range s.res.Evicted {
			evictedRefs[i] = promisor.Ref{ID: id, RefName: s.opts.EvictedRefName}
		}
	}
	existingPromRefs = promisor.UnionRefs(existingPromRefs, evictedRefs)

	if len(retiringPacks) > 0 {
		if err := s.ensureMIDX(); err != nil {
			return err
		}
	}
	if err := cmp.Or(s.checkHoldBound(), s.checkFence()); err != nil {
		return err
	}
	markDeferred()
	unlinkStems := make(map[string]bool)
	for _, pf := range retiringPacks {
		if !hostHasActivePins(s.host, pf.Name) {
			unlinkStems[pf.Name] = true
		}
	}
	if err := s.retireMIDXForStems(unlinkStems); err != nil {
		return err
	}
	s.host.BumpRoundGen()
	if err := s.writePromisorAndOrdinary(sortedIDs(keepPromSet), sortedIDs(keepOrdSet), existingPromRefs, true, true, true, s.host.Clock().Now()); err != nil {
		return err
	}
	for id := range s.removedSet {
		if _, ok := s.looseAges[id]; ok {
			if _, err := hostDeleteLoose(s.ctx, s.host, id); err != nil {
				return err
			}
		}
	}
	stillHeldByDeferred := make(map[object.ID]bool)
	for _, pf := range retiringPacks {
		if slices.Contains(s.res.WrittenPacks, pf.PackIdentifier()) {
			continue
		}
		ok, err := s.unlinkOrDeferPack(pf, true, func(pf HostPack) {
			for i := range pf.Index.Count() {
				e := pf.Index.Entry(i)
				if s.removedSet[e.ID] {
					stillHeldByDeferred[e.ID] = true
					s.res.Protected = append(s.res.Protected, e.ID)
				}
			}
		})
		s.res.Switched = s.res.Switched || ok
		if err != nil {
			if len(stillHeldByDeferred) > 0 {
				s.promoteRemovedToRetained(stillHeldByDeferred)
			}
			s.res.Switched = s.res.Switched || len(s.res.WrittenPacks) > 0
			return err
		}
	}
	if len(stillHeldByDeferred) > 0 {
		s.promoteRemovedToRetained(stillHeldByDeferred)
	}
	s.res.Switched = s.res.Switched || len(s.res.WrittenPacks) > 0
	if err := s.retireEligibleDeferredPacks(); err != nil {
		return err
	}
	if err := hostSyncInfoPacks(s.ctx, s.host); err != nil {
		return err
	}
	return s.host.RescanPacks(context.WithoutCancel(s.ctx))
}
