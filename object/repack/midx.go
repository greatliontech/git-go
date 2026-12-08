package repack

import (
	"cmp"
	"context"
	"fmt"
	"math"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
)

// MIDXExpireResult summarizes the outcome of [ExpireMIDX].
type MIDXExpireResult struct {
	RemovedPacks  []string
	DeferredPacks []string
	RetainedPacks []string
	RoundResult   RemovalRoundResult
	MIDXResult    MIDXWriteOutcome
}

// MIDXRepackResult summarizes the outcome of [MIDXBatch].
type MIDXRepackResult struct {
	SelectedPacks []string
	WrittenPacks  []string
	Unchanged     bool
	RoundResult   RemovalRoundResult
	MIDXResult    MIDXWriteOutcome
}

type midxInspection struct {
	dec              *midx.Decoded
	packByStem       map[string]HostPack
	selectedCounts   []int
	coverageMap      map[object.ID]string
	objectsByPackPos map[uint32][]object.ID
	candidates       []midx.RepackCandidate
	posByName        map[string]uint32
}

func inspectSingleLayerMIDX(host PackHost, packs []HostPack, excluded map[string]bool, copyKept bool, chainReason string) (*midxInspection, bool, error) {
	mh := host.MIDX()
	if mh == nil {
		return nil, false, nil
	}
	dec, midxLoc, present, err := mh.LoadSingleLayer(chainReason)
	if err != nil || !present {
		return nil, false, err
	}
	nEntries := dec.Count()
	info := &midxInspection{
		dec:              dec,
		packByStem:       packByStemMap(packs),
		selectedCounts:   make([]int, len(dec.PackNames)),
		posByName:        make(map[string]uint32, len(dec.PackNames)),
		coverageMap:      make(map[object.ID]string, nEntries),
		objectsByPackPos: make(map[uint32][]object.ID, len(dec.PackNames)),
	}
	for i := range nEntries {
		e := dec.Entry(i)
		if int(e.PackIndex) >= len(dec.PackNames) {
			return nil, false, &object.CorruptError{Location: midxLoc, Detail: "MIDX entry pack position out of bounds"}
		}
		stem := pack.TrimStem(dec.PackNames[e.PackIndex])
		pf, ok := info.packByStem[stem]
		if !ok {
			return nil, false, &object.CorruptError{Location: midxLoc, Detail: fmt.Sprintf("MIDX references absent pack %s", stem)}
		}
		_, ie, found := pf.Lookup(e.ID)
		if !found || ie.Offset != e.Offset {
			return nil, false, &object.CorruptError{ID: e.ID, Location: midxLoc, Detail: "MIDX entry offset does not match individual pack index"}
		}
		info.selectedCounts[e.PackIndex]++
		info.coverageMap[e.ID] = stem
		info.objectsByPackPos[e.PackIndex] = append(info.objectsByPackPos[e.PackIndex], e.ID)
	}
	for pos, pn := range dec.PackNames {
		info.posByName[pn] = uint32(pos)
		stem := pack.TrimStem(pn)
		if pf, ok := info.packByStem[stem]; ok {
			info.candidates = append(info.candidates, midx.RepackCandidate{
				IdxName:       pn,
				Mtime:         pf.ModTime,
				PackBytes:     pf.PackSize,
				EntryCount:    uint64(pf.Index.Count()),
				SelectedCount: uint64(info.selectedCounts[pos]),
				Cruft:         pf.Cruft,
				Keep:          pf.Keep && !copyKept,
				Excluded:      excluded[stem],
			})
		}
	}
	return info, true, nil
}

func preflightSingleLayerMIDXRound(ctx context.Context, host PackHost, roundOpts RemovalRoundOptions, chainUnsupportedReason string) (*midxInspection, bool, error) {
	if ctx == nil || host == nil {
		panic("repack: nil context or PackHost in MIDX operation is misuse")
	}
	if host.Precious() {
		return nil, false, &gc.RemovalRefusedError{Subject: host.Subject()}
	}
	if err := ValidateRemovalRoundOptions(roundOpts, hostPromisorConfigured(host)); err != nil {
		return nil, false, err
	}
	if host.MIDX() == nil {
		return nil, false, &object.CapabilityUnavailableError{Capability: "MIDXHost", Subject: host.Subject()}
	}
	if roundOpts.WriteMIDX && roundOpts.WriteBitmap && roundOpts.BitmapGenerator == nil {
		return nil, false, &object.CapabilityUnavailableError{Capability: "BitmapGenerator", Subject: host.Subject()}
	}
	if err := cmp.Or(
		checkRoundContext(ctx),
		host.RescanPacks(ctx),
	); err != nil {
		return nil, false, err
	}
	return inspectSingleLayerMIDX(host, host.Packs(), parseExcludedStems(roundOpts.ExcludedPacks), roundOpts.CopyKeptObjects, chainUnsupportedReason)
}

func writePostRoundMIDX(ctx context.Context, host PackHost, opts RemovalRoundOptions, cond bool) (MIDXWriteOutcome, error) {
	mh := host.MIDX()
	if !cond || mh == nil {
		return MIDXWriteOutcome{}, nil
	}
	if err := checkRoundContext(ctx); err != nil {
		return MIDXWriteOutcome{}, err
	}
	var out MIDXWriteOutcome
	runLocked := func(lockCtx context.Context) error {
		lk, err := mh.AcquireLock(lockCtx, opts.LayoutLockWaitBound)
		if err != nil {
			return err
		}
		defer func() { _ = lk.Close() }()
		if err := host.RescanPacks(lockCtx); err != nil {
			return err
		}
		var wErr error
		out, wErr = mh.WriteLocked(lockCtx, MIDXWriteSpec{
			WriteReverseIndex: opts.PackWriteReverseIndex || opts.WriteBitmap,
			WriteBitmap:       opts.WriteBitmap,
			BitmapGenerator:   opts.BitmapGenerator,
			LockWaitBound:     opts.LayoutLockWaitBound,
		})
		return wErr
	}
	if host.MaintenanceHeldInContext(ctx) {
		err := runLocked(ctx)
		return out, err
	}
	err := host.HoldMaintenance(ctx, gc.LockShared, opts.HoldBound, func(lockCtx context.Context, _ gc.MaintenanceHold) error {
		return runLocked(lockCtx)
	})
	return out, err
}

// ExpireMIDX retires packs in a single-layer MIDX on host that have zero selected objects.
func ExpireMIDX(ctx context.Context, host PackHost, opts RemovalRoundOptions) (MIDXExpireResult, error) {
	rOpts := opts
	rOpts.Retention = gc.RetentionRetainAll
	rOpts.Rewrite = RewriteRetireCovered
	rOpts.KeepRedundant = false
	info, present, err := preflightSingleLayerMIDXRound(ctx, host, rOpts, "MIDX expire is not supported over a multi-layer MIDX chain")
	if err != nil || !present {
		return MIDXExpireResult{}, err
	}
	var cands, retained []string
	for pos, pn := range info.dec.PackNames {
		if pf, ok := info.packByStem[pack.TrimStem(pn)]; ok {
			if info.selectedCounts[pos] == 0 && !pf.Keep && !pf.Cruft {
				cands = append(cands, pf.Name)
			} else {
				retained = append(retained, pf.Name+".pack")
			}
		}
	}
	if len(cands) == 0 {
		return MIDXExpireResult{RetainedPacks: retained}, nil
	}
	rOpts.RetirementCandidates = cands
	rOpts.CoverageMap = info.coverageMap
	rOpts.WriteMIDX = false
	rOpts.WriteBitmap = false
	rRes, err := RunRemovalRound(ctx, host, rOpts)
	if err != nil {
		return MIDXExpireResult{}, err
	}
	midxOut, mErr := writePostRoundMIDX(ctx, host, opts, (len(rRes.RetiredPacks) > 0 || opts.WriteMIDX) && len(host.Packs()) > 0)
	return MIDXExpireResult{
		RemovedPacks:  rRes.RetiredPacks,
		DeferredPacks: rRes.DeferredPacks,
		RetainedPacks: retained,
		RoundResult:   rRes,
		MIDXResult:    midxOut,
	}, mErr
}

// MIDXBatch repacks a batch of MIDX-indexed packs on host within budgetBytes.
func MIDXBatch(ctx context.Context, host PackHost, budgetBytes uint64, opts RemovalRoundOptions) (MIDXRepackResult, error) {
	rOpts := opts
	rOpts.Retention = gc.RetentionRetainAll
	rOpts.Rewrite = RewriteMIDXBatch
	rOpts.BatchBound = int(min(budgetBytes, uint64(math.MaxInt)))
	rOpts.hasMIDXBudget = true
	rOpts.midxBudgetBytes = budgetBytes
	info, present, err := preflightSingleLayerMIDXRound(ctx, host, rOpts, "MIDX batch repack is not supported over a multi-layer MIDX chain")
	if err != nil || !present {
		return MIDXRepackResult{Unchanged: err == nil}, err
	}
	sel := midx.SelectRepackBatch(info.candidates, budgetBytes)
	if len(sel) < 2 {
		return MIDXRepackResult{SelectedPacks: sel, Unchanged: true}, nil
	}
	rOpts.WriteMIDX = false
	rOpts.WriteBitmap = false
	rRes, err := RunRemovalRound(ctx, host, rOpts)
	lockedSel := rRes.midxSelectedPacks
	if err != nil {
		return MIDXRepackResult{
			SelectedPacks: lockedSel,
			WrittenPacks:  rRes.WrittenPacks,
			RoundResult:   rRes,
		}, err
	}
	if !rRes.Switched {
		var midxOut MIDXWriteOutcome
		var mErr error
		if opts.WriteMIDX {
			midxOut, mErr = writePostRoundMIDX(ctx, host, opts, len(host.Packs()) > 0)
		}
		return MIDXRepackResult{
			SelectedPacks: lockedSel,
			WrittenPacks:  rRes.WrittenPacks,
			RoundResult:   rRes,
			MIDXResult:    midxOut,
			Unchanged:     mErr == nil && !opts.WriteMIDX,
		}, mErr
	}
	midxOut, mErr := writePostRoundMIDX(ctx, host, opts, len(host.Packs()) > 0)
	return MIDXRepackResult{
		SelectedPacks: lockedSel,
		WrittenPacks:  rRes.WrittenPacks,
		RoundResult:   rRes,
		MIDXResult:    midxOut,
	}, mErr
}

func (s *roundState) runMIDXBatch() error {
	if err := s.checkHoldBound(); err != nil {
		return err
	}
	info, present, err := inspectSingleLayerMIDX(s.host, s.currentPacks, s.excludedStems, s.opts.CopyKeptObjects, "MIDX batch repack is not supported over a multi-layer MIDX chain")
	if err != nil {
		return err
	}
	if !present {
		return s.retireEligibleDeferredPacks()
	}
	var promIDs, ordIDs []object.ID
	var promRefGroups [][]promisor.Ref
	budget := uint64(max(0, s.opts.BatchBound))
	if s.opts.hasMIDXBudget {
		budget = s.opts.midxBudgetBytes
	}
	selected := midx.SelectRepackBatch(info.candidates, budget)
	s.res.midxSelectedPacks = selected
	if len(selected) >= 2 {
		for _, pn := range selected {
			pos := info.posByName[pn]
			pf := info.packByStem[pack.TrimStem(pn)]
			if pf.Promisor {
				promRefGroups = append(promRefGroups, pf.PromisorRefs)
				promIDs = append(promIDs, info.objectsByPackPos[pos]...)
			} else {
				ordIDs = append(ordIDs, info.objectsByPackPos[pos]...)
			}
		}
	}
	refs := promisor.UnionRefs(promRefGroups...)
	if len(promIDs) > 0 || len(ordIDs) > 0 || len(refs) > 0 {
		if err := s.checkFence(); err != nil {
			return err
		}
		s.host.BumpRoundGen()
		if err := s.writePromisorAndOrdinary(promIDs, ordIDs, refs, len(refs) > 0, true, true, s.host.Clock().Now()); err != nil {
			return err
		}
		s.res.Switched = true
	}
	return s.retireEligibleDeferredPacks()
}
