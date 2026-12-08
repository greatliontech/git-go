package repack

import (
	"cmp"
	"context"
	"errors"
	"io"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
)

type roundSnap struct {
	gen   uint64
	packs map[string]HostPack
	loose map[object.ID]time.Time
}

type roundState struct {
	ctx            context.Context
	host           PackHost
	opts           RemovalRoundOptions
	res            *RemovalRoundResult
	looseAges      map[object.ID]time.Time
	origAges       map[object.ID]time.Time
	looseIDs       []object.ID
	allIDs         []object.ID
	allIDSet       map[object.ID]bool
	rootReachable  map[object.ID]bool
	removedSet     map[object.ID]bool
	boundaries     map[object.ID]bool
	shallowSet     map[object.ID]bool
	currentPacks   []HostPack
	alternates     []object.Reader
	preDeferredIDs map[string]bool
	excludedStems  map[string]bool
	ensureMIDX     func() error
	checkHoldBound func() error
	checkFence     func() error
}

func checkRoundContext(ctx context.Context) error {
	if ctx == nil {
		panic("repack: nil context.Context is misuse")
	}
	return ctx.Err()
}

func addPackIDs(dst map[object.ID]bool, pfs ...HostPack) {
	for _, pf := range pfs {
		for i := range pf.Index.Count() {
			dst[pf.Index.Entry(i).ID] = true
		}
	}
}

func packByStemMap(pfs []HostPack) map[string]HostPack {
	m := make(map[string]HostPack, len(pfs))
	for _, pf := range pfs {
		m[pf.Name] = pf
	}
	return m
}

func packStemSet(pfs []HostPack) map[string]bool {
	m := make(map[string]bool, len(pfs))
	for _, pf := range pfs {
		m[pf.Name] = true
	}
	return m
}

func wrapCallbackErr(cb string, err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return &object.CallbackFailedError{Callback: cb, Cause: err}
}

func captureRoundSnap(ctx context.Context, host PackHost) (roundSnap, error) {
	err := host.RescanPacks(ctx)
	looseAges, lErr := hostScanLoose(ctx, host)
	return roundSnap{
		gen:   host.RoundGen(),
		packs: packByStemMap(host.Packs()),
		loose: looseAges,
	}, cmp.Or(err, lErr)
}

func diffRoundSnap(pre, post roundSnap) (roundAnnounced bool, touched []object.ID) {
	roundAnnounced = post.gen != pre.gen
	tSet := make(map[object.ID]bool)
	for id := range pre.loose {
		if _, ok := post.loose[id]; !ok {
			roundAnnounced = true
		}
	}
	for id, m := range post.loose {
		if old, ok := pre.loose[id]; !ok || m.After(old) {
			tSet[id] = true
		}
	}
	for name, oldPf := range pre.packs {
		newPf, ok := post.packs[name]
		if !ok {
			roundAnnounced = true
			continue
		}
		nEntries := newPf.Index.Count()
		if nEntries == 0 {
			continue
		}
		if (newPf.IdxModTime.After(oldPf.IdxModTime) || newPf.ModTime.After(oldPf.ModTime)) && len(newPf.Mtimes) == 0 {
			addPackIDs(tSet, newPf)
		}
		for i := range nEntries {
			if i < len(newPf.Mtimes) && (i >= len(oldPf.Mtimes) || newPf.Mtimes[i] > oldPf.Mtimes[i]) {
				tSet[newPf.Index.Entry(i).ID] = true
			}
		}
	}
	for n, pf := range post.packs {
		if pre.packs[n].Name == "" {
			addPackIDs(tSet, pf)
		}
	}
	return roundAnnounced, slices.Collect(maps.Keys(tSet))
}

func mergeAlternateReaders(primary, extra []object.Reader) []object.Reader {
	if len(primary) == 0 && len(extra) == 0 {
		return nil
	}
	out := make([]object.Reader, 0, len(primary)+len(extra))
	appendUnique := func(list []object.Reader) {
		for _, r := range list {
			if r == nil {
				continue
			}
			if !slices.ContainsFunc(out, func(existing object.Reader) bool {
				return object.SameReader(existing, r)
			}) {
				out = append(out, r)
			}
		}
	}
	appendUnique(primary)
	appendUnique(extra)
	return out
}

func (s *roundState) scanInventory() error {
	var err error
	s.looseAges, err = hostScanLoose(s.ctx, s.host)
	if err != nil {
		return err
	}
	if s.opts.LocalOnly && s.opts.Retention == gc.RetentionRetainAll {
		s.alternates = mergeAlternateReaders(nil, s.opts.Alternates)
	} else {
		hostAlts, err := hostAlternateReaders(s.ctx, s.host)
		if err != nil {
			return err
		}
		s.alternates = mergeAlternateReaders(hostAlts, s.opts.Alternates)
	}
	s.preDeferredIDs = packStemSet(hostDeferredPacks(s.host))
	s.excludedStems = parseExcludedStems(s.opts.ExcludedPacks)
	s.currentPacks = s.host.Packs()
	totalCap := len(s.looseAges)
	for _, pf := range s.currentPacks {
		totalCap += pf.Index.Count()
	}
	s.allIDSet = make(map[object.ID]bool, totalCap)
	s.origAges = make(map[object.ID]time.Time, totalCap)
	maps.Copy(s.origAges, s.looseAges)
	if s.opts.excludeAllPacks {
		for _, pf := range s.currentPacks {
			s.excludedStems[pf.Name] = true
		}
	}
	for id := range s.looseAges {
		s.allIDSet[id] = true
	}
	for _, pf := range s.currentPacks {
		for idxPos := range pf.Index.Count() {
			e := pf.Index.Entry(idxPos)
			s.allIDSet[e.ID] = true
			age := pf.EntryAge(idxPos)
			if prev, ok := s.origAges[e.ID]; !ok || age.After(prev) {
				s.origAges[e.ID] = age
			}
		}
	}
	s.looseIDs = sortedIDs(s.looseAges)
	s.allIDs = sortedIDs(s.allIDSet)
	return nil
}

func collectRootSourceIDs(ctx context.Context, sources []gc.RootSource) ([]object.ID, error) {
	var out []object.ID
	for _, src := range sources {
		if src == nil {
			continue
		}
		if fn, ok := src.(gc.RootSourceFunc); ok && fn == nil {
			continue
		}
		ids, err := src.Roots(ctx)
		if err != nil {
			return nil, wrapCallbackErr("root-source", err)
		}
		out = append(out, ids...)
	}
	return out, nil
}

func buildCruftMtimes(ages map[object.ID]time.Time, ids []object.ID, fallback time.Time) map[object.ID]uint32 {
	out := make(map[object.ID]uint32, len(ids))
	for _, id := range ids {
		out[id] = pack.ClampMtimeSeconds(cmp.Or(ages[id], fallback))
	}
	return out
}

func (s *roundState) packWriteOptions() pack.WriteOptions {
	return s.opts.PackWriteOptions()
}

func (s *roundState) packWriteOptionsWithMax(maxBytes uint64) pack.WriteOptions {
	return s.opts.packWriteOptionsWithMax(maxBytes)
}

func (s *roundState) cruftPackWriteOptionsWithMax(maxBytes uint64) pack.WriteOptions {
	w := s.packWriteOptionsWithMax(maxBytes)
	if s.opts.CruftWindow > 0 {
		w.Window = s.opts.CruftWindow
	}
	if s.opts.CruftDepth > 0 {
		w.Depth = s.opts.CruftDepth
	}
	if s.opts.CruftThreads > 0 {
		w.Threads = s.opts.CruftThreads
	}
	if s.opts.CruftWindowMemory > 0 {
		w.WindowMemory = s.opts.CruftWindowMemory
	}
	return w
}

func (s *roundState) writeGroup(ids []object.ID, spec PackPublishSpec) ([]HostPack, error) {
	return s.writeGroupWithWriteOptions(ids, s.packWriteOptions(), spec)
}

func (s *roundState) writeGroupWithMax(ids []object.ID, maxBytes uint64, spec PackPublishSpec) ([]HostPack, error) {
	return s.writeGroupWithWriteOptions(ids, s.packWriteOptionsWithMax(maxBytes), spec)
}

func (s *roundState) writeGroupWithWriteOptions(ids []object.ID, wOpts pack.WriteOptions, spec PackPublishSpec) ([]HostPack, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if uint64(len(ids)) > math.MaxUint32 {
		return nil, &pack.WritingOverflowError{
			Count:  uint64(len(ids)),
			Limit:  math.MaxUint32,
			Reason: "pack object count exceeds 2^32 - 1",
		}
	}
	spec.WriteReverseIndex = spec.WriteReverseIndex || s.opts.PackWriteReverseIndex
	return s.host.WriteSplitPacks(s.ctx, s.host.Reader(), ids, wOpts, spec)
}

func (s *roundState) writeCruftGroup(cruftIDs []object.ID, now time.Time) error {
	if len(cruftIDs) == 0 {
		return nil
	}
	pfs, err := s.writeGroupWithWriteOptions(cruftIDs, s.cruftPackWriteOptionsWithMax(s.opts.MaxCruftPackSize), PackPublishSpec{
		CruftMtimes: buildCruftMtimes(s.origAges, cruftIDs, now),
		ModTime:     now,
	})
	if err != nil {
		return err
	}
	s.recordWritten(pfs)
	return nil
}

func (s *roundState) writeEmptyPromisor(refs []promisor.Ref, now time.Time) ([]HostPack, error) {
	spec := PackPublishSpec{
		Promisor:          true,
		PromisorRefs:      refs,
		WriteReverseIndex: s.opts.PackWriteReverseIndex,
		ModTime:           now,
	}
	pf, err := s.host.WriteAndPublishPack(s.ctx, s.host.Reader(), nil, pack.DefaultWriteOptions(), spec)
	return []HostPack{pf}, err
}

func (s *roundState) recordWritten(pfs []HostPack) {
	for _, p := range pfs {
		s.res.WrittenPacks = append(s.res.WrittenPacks, p.PackIdentifier())
	}
}

func (s *roundState) deferPack(pf HostPack) {
	hostDeferPack(s.host, pf.Name)
	if _, ok := UnwrapAs[PinDeferrer](s.host); !ok {
		return
	}
	id := pf.PackIdentifier()
	if !slices.Contains(s.res.DeferredPacks, id) {
		s.res.DeferredPacks = append(s.res.DeferredPacks, id)
	}
}

func (s *roundState) writePromisorAndOrdinary(promIDs, ordIDs []object.ID, promRefs []promisor.Ref, forceEmptyProm, preservePromM, preserveOrdM bool, now time.Time) error {
	mtimes := func(keep bool, ids []object.ID) map[object.ID]uint32 {
		if !keep {
			return nil
		}
		return buildCruftMtimes(s.origAges, ids, now)
	}
	if len(promIDs) > 0 {
		promWritten, err := s.writeGroup(promIDs, PackPublishSpec{
			Promisor:     true,
			PromisorRefs: promRefs,
			CruftMtimes:  mtimes(preservePromM, promIDs),
			ModTime:      now,
		})
		if err != nil {
			return err
		}
		s.recordWritten(promWritten)
	} else if forceEmptyProm {
		promWritten, err := s.writeEmptyPromisor(promRefs, now)
		if err != nil {
			return err
		}
		s.recordWritten(promWritten)
	}
	if len(ordIDs) > 0 {
		ordPfs, err := s.writeGroup(ordIDs, PackPublishSpec{
			CruftMtimes: mtimes(preserveOrdM, ordIDs),
			ModTime:     now,
		})
		if err != nil {
			return err
		}
		s.recordWritten(ordPfs)
	}
	return nil
}

func normalizeAbsentEdges(edges []gc.AbsentEdge) []gc.AbsentEdge {
	slices.SortFunc(edges, func(a, b gc.AbsentEdge) int {
		return cmp.Or(object.CompareID(a.From, b.From), object.CompareID(a.Target, b.Target))
	})
	return slices.Compact(edges)
}

func (s *roundState) resolveWithAlternates(id object.ID, needBlobSize bool) (object.Kind, uint64, []byte, bool, error) {
	tryReader := func(r object.Reader) (object.Kind, uint64, []byte, bool, bool, error) {
		obj, err := r.Object(s.ctx, id)
		if err == nil {
			if obj.Kind() == object.KindBlob {
				var sz uint64
				var sErr error
				if needBlobSize {
					sz, sErr = obj.Size(s.ctx)
				}
				return object.KindBlob, sz, nil, sErr == nil, true, sErr
			}
			b, rErr := object.ReadAll(s.ctx, obj)
			return obj.Kind(), uint64(len(b)), b, rErr == nil, true, rErr
		}
		if !errors.Is(err, object.ErrNotFound) && !errors.Is(err, promisor.ErrPromised) {
			return object.KindInvalid, 0, nil, false, true, err
		}
		return object.KindInvalid, 0, nil, false, false, nil
	}
	hr := s.host.Reader()
	if hr != nil {
		if k, sz, b, ok, done, err := tryReader(hr); done {
			return k, sz, b, ok, err
		}
	}
	for _, r := range s.alternates {
		if hr != nil && object.SameReader(r, hr) {
			continue
		}
		if k, sz, b, ok, done, err := tryReader(r); done {
			return k, sz, b, ok, err
		}
	}
	return object.KindInvalid, 0, nil, false, nil
}

func (s *roundState) inspectWithAlternates(id object.ID) (object.Kind, uint64, bool, error) {
	tryReader := func(r object.Reader) (object.Kind, uint64, bool, bool, error) {
		obj, err := r.Object(s.ctx, id)
		if err == nil {
			sz, sErr := obj.Size(s.ctx)
			return obj.Kind(), sz, sErr == nil, true, sErr
		}
		if !errors.Is(err, object.ErrNotFound) && !errors.Is(err, promisor.ErrPromised) {
			return object.KindInvalid, 0, false, true, err
		}
		return object.KindInvalid, 0, false, false, nil
	}
	hr := s.host.Reader()
	if hr != nil {
		if k, sz, ok, done, err := tryReader(hr); done {
			return k, sz, ok, err
		}
	}
	for _, r := range s.alternates {
		if hr != nil && object.SameReader(r, hr) {
			continue
		}
		if k, sz, ok, done, err := tryReader(r); done {
			return k, sz, ok, err
		}
	}
	return object.KindInvalid, 0, false, nil
}

func (s *roundState) liveHasWithAlternates(id object.ID) (bool, error) {
	var readers []object.Reader
	if hr := s.host.Reader(); hr != nil {
		readers = append(readers, hr)
	}
	for _, r := range s.alternates {
		if len(readers) > 0 && object.SameReader(r, readers[0]) {
			continue
		}
		readers = append(readers, r)
	}
	return hasInReaderList(s.ctx, readers, id)
}

func (s *roundState) hasWithAlternates(id object.ID) (bool, error) {
	if s.allIDSet[id] {
		return true, nil
	}
	return hasInReaderList(s.ctx, s.alternates, id)
}

func (s *roundState) evalFilter(id object.ID, fn func(object.ID, object.Kind, uint64) bool) (object.Kind, bool, error) {
	obj, err := s.host.Reader().Object(s.ctx, id)
	if err != nil {
		return object.KindInvalid, true, err
	}
	sz, err := obj.Size(s.ctx)
	return obj.Kind(), err != nil || fn == nil || fn(id, obj.Kind(), sz), err
}

func (s *roundState) walkReachability(rootSet, extraSet map[object.ID]bool, tolerateBroken, resolveChild bool) (map[object.ID]bool, map[object.ID]bool, []gc.AbsentEdge, error) {
	localBoundaryOnly := s.opts.LocalOnly && s.opts.Retention == gc.RetentionRetainAll
	return gc.WalkReachabilityBFS(s.ctx, gc.ReachabilityBFSConfig{
		RootSeeds:         rootSet,
		ExtraSeeds:        extraSet,
		Boundaries:        s.boundaries,
		ShallowCommits:    s.shallowSet,
		TolerateRawBroken: tolerateBroken,
		Resolve: func(id object.ID) (object.Format, object.Kind, uint64, []byte, bool, error) {
			if localBoundaryOnly && !s.allIDSet[id] {
				return s.host.Format(), object.KindInvalid, 0, nil, false, nil
			}
			k, sz, p, ok, err := s.resolveWithAlternates(id, false)
			return s.host.Format(), k, sz, p, ok, err
		},
		HasChild: func(id object.ID) (bool, error) {
			if localBoundaryOnly {
				return s.allIDSet[id], nil
			}
			if !resolveChild {
				return s.hasWithAlternates(id)
			}
			return s.liveHasWithAlternates(id)
		},
	})
}

func (s *roundState) promoteRemovedToRetained(keep map[object.ID]bool) {
	for id := range keep {
		delete(s.removedSet, id)
		s.res.Retained = append(s.res.Retained, id)
	}
	s.res.Retained = object.NormalizeIDSet(s.res.Retained)
	s.res.Protected = object.NormalizeIDSet(s.res.Protected)
	s.res.Removed = slices.DeleteFunc(s.res.Removed, func(id object.ID) bool { return keep[id] })
	s.res.Evicted = slices.DeleteFunc(s.res.Evicted, func(id object.ID) bool { return keep[id] })
}

func (s *roundState) walkLateProtected(seedSet map[object.ID]bool) (map[object.ID]bool, error) {
	s.res.Protected = append(s.res.Protected, sortedIDs(seedSet)...)
	_, reachable, edges, err := s.walkReachability(nil, seedSet, false, true)
	if err != nil {
		return nil, err
	}
	newlyKept := make(map[object.ID]bool)
	for id := range reachable {
		if s.removedSet[id] {
			newlyKept[id] = true
		}
	}
	for id := range seedSet {
		if s.removedSet[id] {
			newlyKept[id] = true
		}
	}
	s.res.AbsentEdges = normalizeAbsentEdges(append(s.res.AbsentEdges, edges...))
	s.promoteRemovedToRetained(newlyKept)
	return newlyKept, nil
}

func (s *roundState) retireMIDXForStems(stems map[string]bool) error {
	mh := s.host.MIDX()
	if mh == nil || len(stems) == 0 || !mh.NeedsRetireForStems(stems) {
		return nil
	}
	_, err := mh.RetireActive(s.ctx, s.opts.LayoutLockWaitBound)
	return err
}

func (s *roundState) exportIfSet(prefix string, ids []object.ID) error {
	if prefix == "" || len(ids) == 0 {
		return nil
	}
	exp, ok := UnwrapAs[PackExporter](s.host)
	if !ok {
		return &object.CapabilityUnavailableError{Capability: "PackExporter", Subject: s.host.Subject()}
	}
	wOpts := s.packWriteOptions()
	paths, err := exp.ExportPacks(s.ctx, s.host.Reader(), PackExportSpec{
		IDs:          ids,
		DestPrefix:   prefix,
		WriteOptions: wOpts,
		Ages:         s.origAges,
	})
	s.res.ExportedPacks = append(s.res.ExportedPacks, paths...)
	return err
}

func (s *roundState) finishPhysical() error {
	if err := s.retireEligibleDeferredPacks(); err != nil {
		return err
	}
	return s.host.RescanPacks(context.WithoutCancel(s.ctx))
}

func selectPacksWithSelector(currentPacks []HostPack, excludedStems map[string]bool, copyKeep bool, inMIDX map[string]bool, selectedCounts map[string]uint64, selector PackSelector) ([]HostPack, error) {
	var elig []HostPack
	for _, pf := range currentPacks {
		if !excludedStems[pf.Name] && (!pf.Keep || copyKeep) {
			elig = append(elig, pf)
		}
	}
	if len(elig) == 0 {
		if _, err := selector.SelectPacks(nil); err != nil {
			return nil, err
		}
		return nil, nil
	}
	selGroup := func(prom bool) ([]HostPack, error) {
		var group []HostPack
		var candidates []PackCandidate
		for _, pf := range elig {
			if pf.Promisor == prom {
				group = append(group, pf)
				objCount := uint64(pf.Index.Count())
				selCount := objCount
				if inMIDX[pf.Name] {
					selCount = selectedCounts[pf.Name]
				}
				candidates = append(candidates, PackCandidate{
					Stem:          pf.Name,
					ObjectCount:   objCount,
					SelectedCount: selCount,
					PackBytes:     pf.PackSize,
					ModTime:       pf.ModTime,
					Keep:          pf.Keep && !copyKeep,
					Cruft:         pf.Cruft,
					Promisor:      false,
					InMIDX:        inMIDX[pf.Name],
				})
			}
		}
		if len(candidates) == 0 {
			return nil, nil
		}
		byStem := packByStemMap(group)
		stems, err := selector.SelectPacks(candidates)
		if err != nil {
			return nil, err
		}
		var out []HostPack
		seen := make(map[string]bool, len(stems))
		for _, raw := range stems {
			stem := pack.TrimStem(raw)
			if rec, ok := byStem[stem]; ok && !seen[stem] {
				seen[stem] = true
				out = append(out, rec)
			}
		}
		return out, nil
	}
	ord, err := selGroup(false)
	if err != nil {
		return nil, err
	}
	prom, err := selGroup(true)
	if err != nil {
		return nil, err
	}
	return append(ord, prom...), nil
}

func (s *roundState) executePhysical() error {
	switch {
	case s.opts.Retention == gc.RetentionRetainAll && s.opts.Rewrite == RewriteNone && s.opts.Selector == nil:
		return s.retireEligibleDeferredPacks()
	case s.opts.Rewrite == RewriteRetireCovered:
		return s.runRetireCovered()
	case s.opts.Rewrite == RewriteMIDXBatch:
		return s.runMIDXBatch()
	case s.opts.Rewrite == RewriteLooseBatch || s.opts.Rewrite == RewritePackLooseUnreachable || (s.opts.Rewrite == RewriteLooseIntoOne && len(s.removedSet) == 0 && !s.opts.SeparateCruft):
		return s.runLoosePack(s.opts.Rewrite == RewriteLooseBatch, s.opts.Rewrite == RewritePackLooseUnreachable)
	}
	effectiveRewrite := s.opts.Rewrite
	if effectiveRewrite == RewriteFilterOut {
		effectiveRewrite = s.opts.UnderlyingRewrite
	}
	preExistingPackStems := packStemSet(s.currentPacks)

	var eligiblePacks []HostPack
	if s.opts.Selector != nil {
		var inMIDX map[string]bool
		var selectedCounts map[string]uint64
		if mh := s.host.MIDX(); mh != nil {
			if layers := mh.ActiveLayers(); len(layers) > 0 {
				inMIDX = make(map[string]bool)
				selectedCounts = make(map[string]uint64)
				for _, dec := range layers {
					for _, name := range dec.PackNames {
						inMIDX[pack.TrimStem(name)] = true
					}
					for i := range dec.Count() {
						e := dec.Entry(i)
						if int(e.PackIndex) < len(dec.PackNames) {
							selectedCounts[pack.TrimStem(dec.PackNames[e.PackIndex])]++
						}
					}
				}
			}
		}
		var err error
		eligiblePacks, err = selectPacksWithSelector(s.currentPacks, s.excludedStems, s.opts.CopyKeptObjects, inMIDX, selectedCounts, s.opts.Selector)
		if err != nil {
			return err
		}
	} else if effectiveRewrite == RewriteGeometric {
		var err error
		eligiblePacks, err = selectPacksWithSelector(s.currentPacks, s.excludedStems, s.opts.CopyKeptObjects, nil, nil, GeometricSelector(s.opts.GeometricFactor))
		if err != nil {
			return err
		}
	} else if effectiveRewrite != RewriteNone && effectiveRewrite != RewriteLooseIntoOne {
		for _, pf := range s.currentPacks {
			if !s.excludedStems[pf.Name] && (!pf.Keep || s.opts.CopyKeptObjects) &&
				(!pf.Cruft || s.opts.CruftCombineBelowBytes == 0 || s.opts.Retention != gc.RetentionRetainAll || pf.PackSize < s.opts.CruftCombineBelowBytes) {
				eligiblePacks = append(eligiblePacks, pf)
			}
		}
	}

	needOrdinaryCollection := s.opts.Retention == gc.RetentionRemoveRemovable &&
		(len(s.removedSet) > 0 || (effectiveRewrite != RewriteNone && effectiveRewrite != RewriteLooseIntoOne) || s.opts.SeparateCruft)
	eligSet := packStemSet(eligiblePacks)
	packsToRetireMap := make(map[string]HostPack)
	heldInNonRetiringPack := make(map[object.ID]bool)
	promisorInAnyPack := make(map[object.ID]bool)
	selectedSet := make(map[object.ID]bool)
	var retiringPromisorRefGroups [][]promisor.Ref
	for _, pf := range s.currentPacks {
		retiring := !pf.Keep && (eligSet[pf.Name] || (needOrdinaryCollection && !s.excludedStems[pf.Name] &&
			packContainsEntry(pf, func(e pack.IndexEntry) bool { return s.removedSet[e.ID] || !s.rootReachable[e.ID] })))
		if retiring {
			packsToRetireMap[pf.Name] = pf
			addPackIDs(selectedSet, pf)
		} else {
			addPackIDs(heldInNonRetiringPack, pf)
		}
		if pf.Promisor {
			addPackIDs(promisorInAnyPack, pf)
		}
		if retiring && pf.Promisor && len(pf.PromisorRefs) > 0 {
			retiringPromisorRefGroups = append(retiringPromisorRefGroups, pf.PromisorRefs)
		}
	}
	retiringPromisorRefs := promisor.UnionRefs(retiringPromisorRefGroups...)
	if effectiveRewrite != RewriteNone || s.opts.Selector != nil {
		addPackIDs(selectedSet, eligiblePacks...)
		if effectiveRewrite != RewriteNone {
			for _, id := range s.looseIDs {
				if effectiveRewrite != RewriteLooseIntoOne || (!heldInNonRetiringPack[id] && (s.removedSet[id] || s.rootReachable[id] || needOrdinaryCollection)) {
					selectedSet[id] = true
				}
			}
		}
	}

	var promisorOutIDs, ordinaryOutIDs, cruftOutIDs, loosenOutIDs, lfProm, lfOrd, exportFilteredIDs []object.ID
	var preserveOrdinaryM, preservePromisorM bool
	matchesOutFilter := func(id object.ID) bool {
		_, ok, _ := s.evalFilter(id, s.opts.Filter)
		return ok
	}
	for _, id := range s.allIDs {
		switch {
		case s.removedSet[id]:
			if s.opts.Rewrite == RewriteFilterOut && s.opts.Filter != nil && s.opts.FilterToPrefix != "" && effectiveRewrite != RewriteNone && selectedSet[id] && !matchesOutFilter(id) {
				exportFilteredIDs = append(exportFilteredIDs, id)
			}
		case !selectedSet[id]:
		case s.opts.Rewrite == RewriteFilterOut && s.opts.Filter != nil && !matchesOutFilter(id):
			if promisorInAnyPack[id] {
				lfProm = append(lfProm, id)
			} else {
				lfOrd = append(lfOrd, id)
			}
			if s.opts.FilterToPrefix != "" {
				exportFilteredIDs = append(exportFilteredIDs, id)
			}
		case promisorInAnyPack[id]:
			promisorOutIDs = append(promisorOutIDs, id)
			preservePromisorM = preservePromisorM || !s.rootReachable[id]
		case !s.rootReachable[id] && effectiveRewrite == RewriteLoosenUnreachable && (s.opts.LoosenCutoff.IsZero() || !s.origAges[id].Before(s.opts.LoosenCutoff)):
			loosenOutIDs = append(loosenOutIDs, id)
		case !s.rootReachable[id] && (effectiveRewrite == RewriteLoosenUnreachable || s.opts.SeparateCruft || needOrdinaryCollection):
			cruftOutIDs = append(cruftOutIDs, id)
		default:
			ordinaryOutIDs = append(ordinaryOutIDs, id)
			preserveOrdinaryM = preserveOrdinaryM || !s.rootReachable[id]
		}
	}

	if err := s.checkHoldBound(); err != nil {
		return err
	}
	if len(loosenOutIDs) > 0 {
		if _, ok := UnwrapAs[LooseHost](s.host); !ok {
			return &object.CapabilityUnavailableError{Capability: "LooseHost", Subject: s.host.Subject()}
		}
	}
	if len(s.removedSet) > 0 {
		if err := s.ensureMIDX(); err != nil {
			return err
		}
	}
	if err := s.exportIfSet(s.opts.ExpireToPrefix, s.res.Removed); err != nil {
		return err
	}
	if s.opts.Rewrite == RewriteFilterOut && s.opts.FilterToPrefix != "" && len(s.opts.ExtraFilterExportIDs) > 0 {
		exportFilteredIDs = object.NormalizeIDSet(append(exportFilteredIDs, s.opts.ExtraFilterExportIDs...))
	}
	if err := s.exportIfSet(s.opts.FilterToPrefix, exportFilteredIDs); err != nil {
		return err
	}
	now := s.host.Clock().Now()
	if err := s.writePromisorAndOrdinary(lfProm, lfOrd, retiringPromisorRefs, false, true, true, now); err != nil {
		return err
	}
	if err := s.loosenObjects(loosenOutIDs, now); err != nil {
		return err
	}
	if err := s.writePromisorAndOrdinary(promisorOutIDs, ordinaryOutIDs, retiringPromisorRefs, len(retiringPromisorRefs) > 0 && len(packsToRetireMap) > 0, preservePromisorM, preserveOrdinaryM, now); err != nil {
		return err
	}

	var gatheredPack *HostPack
	if len(s.removedSet) == 0 && len(cruftOutIDs) > 0 {
		if err := s.writeCruftGroup(cruftOutIDs, now); err != nil {
			return err
		}
	} else if len(s.removedSet) > 0 {
		if len(cruftOutIDs) == 0 && len(s.res.Removed) == 1 && len(packsToRetireMap) == 1 {
			for _, pf := range packsToRetireMap {
				if pf.Index.Count() == 1 && pf.Index.Entry(0).ID == s.res.Removed[0] && !slices.Contains(s.looseIDs, s.res.Removed[0]) {
					cp := pf
					gatheredPack = &cp
				}
			}
		}
		if gatheredPack == nil {
			gatherIDs := object.NormalizeIDSet(append(slices.Clone(cruftOutIDs), s.res.Removed...))
			wOpts := s.packWriteOptions()
			wOpts.MaxPackSize = 0
			spec := PackPublishSpec{
				WriteReverseIndex: s.opts.PackWriteReverseIndex,
				CruftMtimes:       buildCruftMtimes(s.origAges, gatherIDs, now),
				ModTime:           now,
			}
			gp, gErr := s.host.WriteAndPublishPack(s.ctx, s.host.Reader(), gatherIDs, wOpts, spec)
			if gErr != nil {
				return gErr
			}
			gatheredPack = &gp
		}
	}

	if err := cmp.Or(s.checkHoldBound(), s.checkFence()); err != nil {
		if gatheredPack != nil && !preExistingPackStems[gatheredPack.Name] {
			_, _ = s.host.RetirePack(context.WithoutCancel(s.ctx), gatheredPack.Name)
		}
		return err
	}
	if len(s.res.WrittenPacks) > 0 || len(loosenOutIDs) > 0 || (!s.opts.KeepRedundant && (len(packsToRetireMap) > 0 || len(s.looseIDs) > 0)) || len(s.removedSet) > 0 {
		s.host.BumpRoundGen()
	}

	var retiredAnyForm bool
	if !s.opts.KeepRedundant || len(s.removedSet) > 0 {
		for _, wp := range s.res.WrittenPacks {
			delete(packsToRetireMap, pack.TrimStem(wp))
		}
		var retiringList []HostPack
		for _, pf := range packsToRetireMap {
			if gatheredPack == nil || pf.Name != gatheredPack.Name {
				retiringList = append(retiringList, pf)
			}
		}
		slices.SortFunc(retiringList, func(a, b HostPack) int { return strings.Compare(a.Name, b.Name) })
		loosenedSet := idSet(loosenOutIDs...)
		if err := s.host.RescanPacks(context.WithoutCancel(s.ctx)); err != nil {
			return err
		}
		if len(retiringList) > 0 {
			if err := s.ensureMIDX(); err != nil {
				return err
			}
		}
		var coveredRetiring []HostPack
		for _, pf := range retiringList {
			if (!s.opts.KeepRedundant || packContainsEntry(pf, func(e pack.IndexEntry) bool { return s.removedSet[e.ID] })) &&
				isPackCoveredByOtherForms(s.host, pf, packsToRetireMap, loosenedSet) {
				coveredRetiring = append(coveredRetiring, pf)
			}
		}
		var err error
		retiredAnyForm, err = s.retireVerifiedPacks(coveredRetiring, nil, true)
		if err != nil {
			return err
		}
		if !s.opts.KeepRedundant && s.opts.Retention == gc.RetentionRemoveRemovable {
			for _, pf := range s.currentPacks {
				if !pf.Keep && !s.excludedStems[pf.Name] && hostHasActivePins(s.host, pf.Name) &&
					packContainsEntry(pf, func(e pack.IndexEntry) bool { return !s.rootReachable[e.ID] }) {
					s.deferPack(pf)
				}
			}
		}
		if err := s.retireCoveredLoose(
			func(id object.ID) bool { return loosenedSet[id] || (s.opts.KeepRedundant && !s.removedSet[id]) },
			func(id object.ID) bool { return !s.removedSet[id] && !s.rootReachable[id] },
			false,
			&retiredAnyForm,
		); err != nil {
			return err
		}
		if gatheredPack != nil {
			cruftOutIDs, err = s.recomputeKeptUnreachable(gatheredPack, cruftOutIDs)
			if err == nil && len(cruftOutIDs) > 0 {
				err = s.writeCruftGroup(cruftOutIDs, now)
			}
			if err != nil {
				return err
			}
			if err := hostSyncPriorDurable(context.WithoutCancel(s.ctx), s.host); err != nil {
				return &object.OutcomeUnknownError{Subject: gatheredPack.IndexIdentifier(), Cause: err}
			}
			gatheredID := gatheredPack.PackIdentifier()
			if !slices.Contains(s.res.WrittenPacks, gatheredID) {
				deferGathered := func() error {
					s.deferPack(*gatheredPack)
					if !preExistingPackStems[gatheredPack.Name] && !slices.Contains(s.res.WrittenPacks, gatheredID) {
						s.res.WrittenPacks = append(s.res.WrittenPacks, gatheredID)
					}
					_, wErr := s.walkLateProtected(s.removedSet)
					return wErr
				}
				if hostHasActivePins(s.host, gatheredPack.Name) {
					if wErr := deferGathered(); wErr != nil {
						return wErr
					}
				} else {
					if rErr := s.retireMIDXForStems(map[string]bool{gatheredPack.Name: true}); rErr != nil {
						return rErr
					}
					retiredID, err := s.host.RetirePack(s.ctx, gatheredPack.Name)
					if errors.Is(err, ErrPackPinned) {
						if wErr := deferGathered(); wErr != nil {
							return wErr
						}
					} else if err != nil {
						return err
					} else {
						if preExistingPackStems[gatheredPack.Name] {
							s.res.RetiredPacks = append(s.res.RetiredPacks, cmp.Or(retiredID, gatheredID))
						}
						retiredAnyForm = true
					}
				}
			}
		}
	}
	s.res.Switched = s.res.Switched || len(s.res.WrittenPacks) > 0 || len(loosenOutIDs) > 0 || retiredAnyForm
	return s.finishPhysical()
}

func (s *roundState) runStandardRound(preHoldRoots, preHoldTouched []object.ID, youngCutoff time.Time) error {
	rootSet := make(map[object.ID]bool)
	protectedSet := make(map[object.ID]bool)
	liveRoots, rErr := collectRootSourceIDs(s.ctx, s.opts.RootSources)
	promisedMap, pErr := hostPromisedIDMap(s.ctx, s.host)
	shallowBounds, sErr := hostShallowBoundary(s.ctx, s.host)
	if err := cmp.Or(rErr, s.checkFence(), pErr, sErr); err != nil {
		return err
	}
	addValidIDs(rootSet, append(preHoldRoots, liveRoots...)...)
	addValidIDs(protectedSet, append(slices.Clone(s.opts.PinnedIDs), preHoldTouched...)...)
	for _, pf := range s.currentPacks {
		if pf.Keep || pf.Promisor {
			addPackIDs(rootSet, pf)
		}
		if s.excludedStems[pf.Name] || hostHasActivePins(s.host, pf.Name) {
			addPackIDs(protectedSet, pf)
		}
	}
	if !s.opts.ExpireAll {
		for _, id := range s.allIDs {
			if s.origAges[id].After(youngCutoff) {
				addValidIDs(protectedSet, id)
			}
		}
	}
	s.boundaries = idSet(s.opts.Boundaries...)
	s.shallowSet = idSet(shallowBounds...)
	delete(s.boundaries, object.ID{})
	for pID := range promisedMap {
		s.boundaries[pID] = true
	}

	var absentEdges []gc.AbsentEdge
	var walkErr error
	var reachable map[object.ID]bool
	rawEff := s.opts.Rewrite
	if rawEff == RewriteFilterOut {
		rawEff = s.opts.UnderlyingRewrite
	}
	noSeparateWalk := rawEff != RewriteLooseIntoOne && rawEff != RewriteLoosenUnreachable && rawEff != RewritePackLooseUnreachable && !s.opts.SeparateCruft
	s.rootReachable = maps.Clone(s.allIDSet)
	reachable = maps.Clone(s.allIDSet)
	if !(s.opts.Retention == gc.RetentionRetainAll && len(s.opts.RootSources) == 0 && noSeparateWalk) {
		s.rootReachable, reachable, absentEdges, walkErr = s.walkReachability(rootSet, protectedSet, s.opts.Retention == gc.RetentionRetainAll && noSeparateWalk, false)
	}
	s.res.AbsentEdges = normalizeAbsentEdges(absentEdges)
	s.res.Protected = sortedIDs(protectedSet)
	s.removedSet = make(map[object.ID]bool)
	if walkErr != nil {
		return walkErr
	}
	if err := s.checkHoldBound(); err != nil {
		return err
	}
	for _, id := range s.allIDs {
		keep := s.opts.Retention != gc.RetentionRemoveRemovable || reachable[id] || protectedSet[id]
		if keep && s.opts.Retention == gc.RetentionRemoveRemovable && s.opts.Filter != nil && !protectedSet[id] {
			kind, sz, ok, fErr := s.inspectWithAlternates(id)
			if fErr != nil {
				return fErr
			}
			keep = !ok || s.opts.Filter(id, kind, sz)
		}
		if keep {
			s.res.Retained = append(s.res.Retained, id)
		} else {
			s.res.Removed = append(s.res.Removed, id)
			s.removedSet[id] = true
		}
	}
	if err := s.executePhysical(); err != nil {
		return err
	}
	if s.ctx.Err() == nil {
		hasGrace := !s.opts.ExpireAll && (s.opts.GracePeriod > 0 || !s.opts.ExpiryCutoff.IsZero())
		temps, orphans := hostReclaimStaleArtifacts(s.ctx, s.host, youngCutoff, hasGrace)
		s.res.ReclaimedTemporaries = append(s.res.ReclaimedTemporaries, temps...)
		s.res.ReclaimedOrphans = append(s.res.ReclaimedOrphans, orphans...)
		slices.Sort(s.res.ReclaimedTemporaries)
		slices.Sort(s.res.ReclaimedOrphans)
	}
	if s.opts.WriteMIDX && s.host.MIDX() != nil {
		if err := s.ensureMIDX(); err != nil {
			return err
		}
		mOut, err := s.host.MIDX().WriteLocked(s.ctx, MIDXWriteSpec{
			WriteReverseIndex: s.opts.PackWriteReverseIndex || s.opts.WriteBitmap,
			WriteBitmap:       s.opts.WriteBitmap,
			BitmapGenerator:   s.opts.BitmapGenerator,
			LockWaitBound:     s.opts.LayoutLockWaitBound,
		})
		if err != nil {
			return err
		}
		s.res.MIDXResult = &mOut
	}
	return hostSyncInfoPacks(s.ctx, s.host)
}

// RunRemovalRound executes a store-agnostic object removal and repack round on host.
func RunRemovalRound(ctx context.Context, host PackHost, opts RemovalRoundOptions) (RemovalRoundResult, error) {
	opts.Selector = normPackSelector(opts.Selector)
	if ctx == nil || host == nil {
		panic("repack: nil context or PackHost in RunRemovalRound is misuse")
	}
	roundStartStoreTime := host.Clock().Now()
	needPreHoldSnap := len(opts.RootSources) > 0 && opts.Retention != gc.RetentionEvictPromisor && opts.Rewrite != RewritePromisorEviction && opts.Retention != gc.RetentionRetainAll
	var preSnap roundSnap
	var preHoldRoots, preHoldTouched []object.ID
	if host.Precious() {
		return RemovalRoundResult{}, &gc.RemovalRefusedError{Subject: host.Subject()}
	}
	if err := ValidateRemovalRoundOptions(opts, hostPromisorConfigured(host) || len(opts.PromisorIdentities) > 0); err != nil {
		return RemovalRoundResult{}, err
	}
	rawEff := opts.Rewrite
	if rawEff == RewriteFilterOut {
		rawEff = opts.UnderlyingRewrite
	}
	if opts.requireLooseHost || rawEff == RewriteLooseIntoOne || rawEff == RewriteLooseBatch || rawEff == RewriteLoosenUnreachable || rawEff == RewritePackLooseUnreachable {
		if _, ok := UnwrapAs[LooseHost](host); !ok {
			return RemovalRoundResult{}, &object.CapabilityUnavailableError{Capability: "LooseHost", Subject: host.Subject()}
		}
	}
	if (opts.WriteMIDX || rawEff == RewriteMIDXBatch) && host.MIDX() == nil {
		return RemovalRoundResult{}, &object.CapabilityUnavailableError{Capability: "MIDXHost", Subject: host.Subject()}
	}
	if opts.WriteMIDX && opts.WriteBitmap && opts.BitmapGenerator == nil {
		return RemovalRoundResult{}, &object.CapabilityUnavailableError{Capability: "BitmapGenerator", Subject: host.Subject()}
	}
	if opts.FilterToPrefix != "" || opts.ExpireToPrefix != "" {
		if _, ok := UnwrapAs[PackExporter](host); !ok {
			return RemovalRoundResult{}, &object.CapabilityUnavailableError{Capability: "PackExporter", Subject: host.Subject()}
		}
	}
	if err := checkRoundContext(ctx); err != nil {
		return RemovalRoundResult{}, err
	}
	if needPreHoldSnap {
		var err error
		preSnap, err = captureRoundSnap(ctx, host)
		if err == nil {
			preHoldRoots, err = collectRootSourceIDs(ctx, opts.RootSources)
		}
		if err != nil {
			return RemovalRoundResult{}, err
		}
	}

	var res RemovalRoundResult
	nestedBeforeHold := host.MaintenanceHeldInContext(ctx)
	lockWait := opts.HoldBound
	if !nestedBeforeHold && lockWait == 0 {
		lockWait = time.Duration(math.MaxInt64)
	}
	holdWaitStart := time.Now()
	lockAcquired := false
	err := host.HoldMaintenance(ctx, gc.LockExclusive, lockWait, func(lockCtx context.Context, hold gc.MaintenanceHold) error {
		lockAcquired = true
		checkFence := func() error { return gc.ValidateMaintenanceHold(hold, host.Owner()) }
		checkHoldBound := func() error {
			if err := checkRoundContext(lockCtx); err != nil {
				return err
			}
			if opts.HoldBound > 0 && time.Since(holdWaitStart) > opts.HoldBound {
				return &RoundAbandonedError{Reason: "exclusive maintenance lock waiting and holding exceeded bound before switch"}
			}
			return checkFence()
		}
		var midxLock io.Closer
		defer func() {
			if midxLock != nil {
				_ = midxLock.Close()
			}
		}()
		ensureMIDX := func() error {
			mh := host.MIDX()
			if midxLock != nil || mh == nil {
				return nil
			}
			lk, lErr := mh.AcquireLock(lockCtx, opts.LayoutLockWaitBound)
			if lErr != nil {
				return lErr
			}
			midxLock = lk
			return nil
		}
		st := &roundState{
			ctx:            lockCtx,
			host:           host,
			opts:           opts,
			res:            &res,
			ensureMIDX:     ensureMIDX,
			checkHoldBound: checkHoldBound,
			checkFence:     checkFence,
		}
		if err := cmp.Or(checkHoldBound(), checkFence(), host.RescanPacks(lockCtx)); err != nil {
			res.Generation = host.RoundGen()
			return err
		}
		if needPreHoldSnap {
			postSnap, sErr := captureRoundSnap(lockCtx, host)
			var roundAnnounced bool
			roundAnnounced, preHoldTouched = diffRoundSnap(preSnap, postSnap)
			if sErr != nil {
				res.Generation = host.RoundGen()
				return sErr
			}
			if roundAnnounced {
				res.Generation = host.RoundGen()
				return &RoundAbandonedError{Reason: "another removal round recorded a store state change since start snapshot"}
			}
		}
		if err := hostSyncPriorDurable(lockCtx, host); err != nil {
			res.Generation = host.RoundGen()
			return err
		}
		if opts.WriteMIDX {
			if err := ensureMIDX(); err != nil {
				res.Generation = host.RoundGen()
				return err
			}
		}
		if err := st.scanInventory(); err != nil {
			res.Generation = host.RoundGen()
			return err
		}
		var rErr error
		if opts.Retention == gc.RetentionEvictPromisor || opts.Rewrite == RewritePromisorEviction {
			rErr = st.runPromisorEviction()
		} else {
			youngCut := roundStartStoreTime.Add(-opts.GracePeriod)
			if !opts.ExpiryCutoff.IsZero() {
				youngCut = opts.ExpiryCutoff
			}
			rErr = st.runStandardRound(preHoldRoots, preHoldTouched, youngCut)
		}
		res.Generation = host.RoundGen()
		return rErr
	})
	if err != nil {
		if !lockAcquired && !nestedBeforeHold && opts.HoldBound > 0 && errors.Is(err, object.ErrLockHeld) {
			return res, &RoundAbandonedError{Reason: "exclusive maintenance lock waiting exceeded bound", Cause: err}
		}
		return res, err
	}
	if opts.Observer != nil {
		for _, id := range res.Retained {
			if oErr := opts.Observer(id); oErr != nil {
				return res, wrapCallbackErr("removal-observer", oErr)
			}
		}
	}
	return res, nil
}
