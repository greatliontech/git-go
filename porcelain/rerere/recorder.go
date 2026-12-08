package rerere

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/greatliontech/git-go/index"
	mergetext "github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/worktree"
)

// RecorderOptions configures [NewRecorder] and [RecordWorktree] using plain
// scalar fields whose zero values mean literal off/unset.
type RecorderOptions struct {
	Enabled       bool
	AutoUpdate    bool
	MarkerSize    int
	Merge         mergetext.Options
	Clock         object.Clock
	Filter        worktree.Filter
	PathValidator index.EntryValidator
	LockWaitBound time.Duration
}

// DefaultRecorderOptions returns standard [RecorderOptions] (`Enabled: true`,
// `AutoUpdate: false`, `MarkerSize: 7`, [mergetext.DefaultOptions]).
func DefaultRecorderOptions() RecorderOptions {
	return RecorderOptions{
		Enabled:    true,
		MarkerSize: mergetext.DefaultMarkerSize,
		Merge:      mergetext.DefaultOptions(),
	}
}

// RecordSummary reports all recording, resolution, replay, autoupdate,
// malformed-skip, ineligible-unmerged, tracking, and cache-step outcomes of a
// recorder pass.
type RecordSummary struct {
	Disabled            bool
	Captured            []TrackedConflict
	RecordedResolutions []TrackedConflict
	Replayed            []TrackedConflict
	AutoUpdatedPaths    []string
	SkippedMalformed    []string
	IneligibleUnmerged  []string
	Tracking            []TrackedConflict
	TrackingUpdated     bool
	CacheSteps          []CacheStep
	PersistedBlobIDs    []object.ID
	IndexUpdated        bool
}

// Recorder implements [worktree.ConflictRecorder] over an explicit [Store] and
// [RecorderOptions] without holding a shadow copy of `MERGE_RR`.
type Recorder struct {
	store Store
	opts  RecorderOptions

	mu          sync.RWMutex
	lastSummary RecordSummary
	lastClear   ClearResult
}

var _ worktree.ConflictRecorder = (*Recorder)(nil)

// NewRecorder constructs a [Recorder] over store and opts.
func NewRecorder(store Store, opts RecorderOptions) (*Recorder, error) {
	if err := validateRecorderConfig("NewRecorder", store, opts); err != nil {
		return nil, err
	}
	return &Recorder{
		store: store,
		opts:  opts,
	}, nil
}

// Enabled reports whether r is enabled.
func (r *Recorder) Enabled() bool {
	return r != nil && r.opts.Enabled
}

// LastSummary returns a copy of the most recent [RecordSummary] produced by r.
func (r *Recorder) LastSummary() RecordSummary {
	if r == nil {
		return RecordSummary{}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := r.lastSummary
	out.Captured = slices.Clone(r.lastSummary.Captured)
	out.RecordedResolutions = slices.Clone(r.lastSummary.RecordedResolutions)
	out.Replayed = slices.Clone(r.lastSummary.Replayed)
	out.AutoUpdatedPaths = slices.Clone(r.lastSummary.AutoUpdatedPaths)
	out.SkippedMalformed = slices.Clone(r.lastSummary.SkippedMalformed)
	out.IneligibleUnmerged = slices.Clone(r.lastSummary.IneligibleUnmerged)
	out.Tracking = slices.Clone(r.lastSummary.Tracking)
	out.CacheSteps = slices.Clone(r.lastSummary.CacheSteps)
	out.PersistedBlobIDs = slices.Clone(r.lastSummary.PersistedBlobIDs)
	return out
}

// LastClearResult returns a copy of the most recent [ClearResult] produced by r.
func (r *Recorder) LastClearResult() ClearResult {
	if r == nil {
		return ClearResult{}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := r.lastClear
	out.Cleared = slices.Clone(r.lastClear.Cleared)
	out.CacheSteps = slices.Clone(r.lastClear.CacheSteps)
	return out
}

func validateRecorderConfig(op string, store Store, opts RecorderOptions) error {
	if store == nil {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "Store",
			Reason:    "nil rerere.Store",
		}
	}
	if !store.Format().Valid() {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "Store.Format",
			Reason:    "unrecognized object.Format on Store",
		}
	}
	if opts.MarkerSize < 0 {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "MarkerSize",
			Value:     fmt.Sprintf("%d", opts.MarkerSize),
			Reason:    "negative MarkerSize",
		}
	}
	if opts.LockWaitBound < 0 {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "LockWaitBound",
			Reason:    "negative LockWaitBound",
		}
	}
	if fn, ok := opts.Clock.(object.ClockFunc); ok && fn == nil {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "Clock",
			Reason:    "nil object.ClockFunc",
		}
	}
	if fn, ok := opts.Filter.(worktree.FilterFunc); ok && fn == nil {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "Filter",
			Reason:    "nil worktree.FilterFunc",
		}
	}
	return nil
}

func effectiveClockTime(clock object.Clock) time.Time {
	if clock == nil {
		return time.Unix(1, 0).UTC()
	}
	if fn, ok := clock.(object.ClockFunc); ok && fn == nil {
		return time.Unix(1, 0).UTC()
	}
	return clock.Now()
}

func (r *Recorder) currentNow() time.Time {
	return effectiveClockTime(r.opts.Clock)
}

func (r *Recorder) effectiveWaitBound(reqBound time.Duration) time.Duration {
	if reqBound > 0 {
		return reqBound
	}
	return r.opts.LockWaitBound
}

// RecordConflicts implements [worktree.ConflictRecorder] after conflicted
// workspace files and higher-stage index entries are prepared.
func (r *Recorder) RecordConflicts(
	ctx context.Context,
	req worktree.ConflictRecordRequest,
) (worktree.ConflictRecordResult, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in Recorder.RecordConflicts is misuse")
	}
	if r == nil {
		return worktree.ConflictRecordResult{}, &InvalidOptionsError{
			Operation: "RecordConflicts",
			Option:    "Recorder",
			Reason:    "nil *rerere.Recorder",
		}
	}
	if req.LockWaitBound < 0 {
		return worktree.ConflictRecordResult{}, &InvalidOptionsError{
			Operation: "RecordConflicts",
			Option:    "LockWaitBound",
			Reason:    "negative LockWaitBound",
		}
	}
	if req.AcquireMergeRR == nil {
		return worktree.ConflictRecordResult{}, &InvalidOptionsError{
			Operation: "RecordConflicts",
			Option:    "AcquireMergeRR",
			Reason:    "nil AcquireMergeRR callback",
		}
	}
	if err := ctx.Err(); err != nil {
		return worktree.ConflictRecordResult{}, err
	}
	if !r.opts.Enabled {
		r.mu.Lock()
		r.lastSummary = RecordSummary{Disabled: true}
		r.mu.Unlock()
		return worktree.ConflictRecordResult{}, nil
	}

	autoUpdate := r.opts.AutoUpdate || req.AutoUpdate
	sum, res, err := r.executeScan(
		ctx,
		"RecordConflicts",
		req.Index,
		req.Workspace,
		autoUpdate,
		r.effectiveWaitBound(req.LockWaitBound),
		req.AcquireMergeRR,
	)
	r.mu.Lock()
	r.lastSummary = sum
	r.mu.Unlock()
	return res, err
}

// RecordResolved implements [worktree.ConflictRecorder] at manual commit or
// sequence continuation.
func (r *Recorder) RecordResolved(
	ctx context.Context,
	req worktree.ResolvedRecordRequest,
) (worktree.ConflictRecordResult, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in Recorder.RecordResolved is misuse")
	}
	if r == nil {
		return worktree.ConflictRecordResult{}, &InvalidOptionsError{
			Operation: "RecordResolved",
			Option:    "Recorder",
			Reason:    "nil *rerere.Recorder",
		}
	}
	if req.LockWaitBound < 0 {
		return worktree.ConflictRecordResult{}, &InvalidOptionsError{
			Operation: "RecordResolved",
			Option:    "LockWaitBound",
			Reason:    "negative LockWaitBound",
		}
	}
	if req.AcquireMergeRR == nil {
		return worktree.ConflictRecordResult{}, &InvalidOptionsError{
			Operation: "RecordResolved",
			Option:    "AcquireMergeRR",
			Reason:    "nil AcquireMergeRR callback",
		}
	}
	if err := ctx.Err(); err != nil {
		return worktree.ConflictRecordResult{}, err
	}
	if !r.opts.Enabled {
		r.mu.Lock()
		r.lastSummary = RecordSummary{Disabled: true}
		r.mu.Unlock()
		return worktree.ConflictRecordResult{}, nil
	}

	sum, res, err := r.executeScan(
		ctx,
		"RecordResolved",
		req.Index,
		req.Workspace,
		false,
		r.effectiveWaitBound(req.LockWaitBound),
		req.AcquireMergeRR,
	)
	r.mu.Lock()
	r.lastSummary = sum
	r.mu.Unlock()
	return res, err
}

// ClearConflicts implements [worktree.ConflictRecorder] for `rebase` skip/abort
// and `am` skip/abort/quit.
func (r *Recorder) ClearConflicts(
	ctx context.Context,
	req worktree.ConflictClearRequest,
) (worktree.ConflictRecordResult, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in Recorder.ClearConflicts is misuse")
	}
	if r == nil {
		return worktree.ConflictRecordResult{}, &InvalidOptionsError{
			Operation: "ClearConflicts",
			Option:    "Recorder",
			Reason:    "nil *rerere.Recorder",
		}
	}
	if req.LockWaitBound < 0 {
		return worktree.ConflictRecordResult{}, &InvalidOptionsError{
			Operation: "ClearConflicts",
			Option:    "LockWaitBound",
			Reason:    "negative LockWaitBound",
		}
	}
	if req.AcquireMergeRR == nil {
		return worktree.ConflictRecordResult{}, &InvalidOptionsError{
			Operation: "ClearConflicts",
			Option:    "AcquireMergeRR",
			Reason:    "nil AcquireMergeRR callback",
		}
	}
	if err := ctx.Err(); err != nil {
		return worktree.ConflictRecordResult{}, err
	}
	if !r.opts.Enabled {
		r.mu.Lock()
		r.lastClear = ClearResult{Disabled: true}
		r.mu.Unlock()
		return worktree.ConflictRecordResult{}, nil
	}

	rawRR, hadRR, err := req.AcquireMergeRR(ctx)
	if err != nil {
		return worktree.ConflictRecordResult{}, err
	}
	tracked, err := DecodeTracking(r.store.Format(), rawRR, r.opts.PathValidator)
	if err != nil {
		return worktree.ConflictRecordResult{}, err
	}

	var pathFilter map[string]bool
	if len(req.Paths) > 0 {
		pathFilter = make(map[string]bool, len(req.Paths))
		for _, p := range req.Paths {
			pathFilter[p] = true
		}
	}

	waitBound := r.effectiveWaitBound(req.LockWaitBound)
	var clr ClearResult
	var kept []TrackedConflict
	for _, tc := range tracked {
		if pathFilter != nil && !pathFilter[tc.Path] {
			kept = append(kept, tc)
			continue
		}
		if err := ctx.Err(); err != nil {
			r.mu.Lock()
			r.lastClear = clr
			r.mu.Unlock()
			return worktree.ConflictRecordResult{}, wrapOpFailure("ClearConflicts", tc.Path, tc.Identity, tc.Variant, true, err, clr.CacheSteps, nil)
		}
		steps, cErr := r.store.ClearUnresolvedVariant(ctx, tc.Identity, tc.Variant, waitBound)
		clr.CacheSteps = append(clr.CacheSteps, steps...)
		if cErr != nil {
			r.mu.Lock()
			r.lastClear = clr
			r.mu.Unlock()
			var ofe *OperationFailureError
			if errors.As(cErr, &ofe) {
				ofe.Completed = slices.Clone(clr.CacheSteps)
				return worktree.ConflictRecordResult{}, ofe
			}
			return worktree.ConflictRecordResult{}, wrapOpFailure("ClearConflicts", tc.Path, tc.Identity, tc.Variant, true, cErr, clr.CacheSteps, nil)
		}
		clr.Cleared = append(clr.Cleared, tc)
	}

	encoded, eErr := EncodeTracking(kept, r.opts.PathValidator)
	if eErr != nil {
		return worktree.ConflictRecordResult{}, eErr
	}
	r.mu.Lock()
	r.lastClear = clr
	r.mu.Unlock()

	return worktree.ConflictRecordResult{
		HasMergeRR:   hadRR || len(kept) > 0 || len(clr.Cleared) > 0,
		MergeRRBytes: encoded,
	}, nil
}

type pendingRRItem struct {
	path     string
	id       ConflictIdentity
	variant  int
	assigned bool
}

type indexConflictClassification struct {
	resolvedStage0     map[string]bool
	eligibleThreeStage []string
	ineligibleUnmerged []string
}

func isRegularFileMode(m object.Mode) bool {
	return m == object.ModeRegular || m == object.ModeExecutable
}

func classifyIndexConflicts(idx *index.Index) indexConflictClassification {
	out := indexConflictClassification{
		resolvedStage0: make(map[string]bool),
	}
	if idx == nil {
		return out
	}
	entries := idx.Entries()
	for i := 0; i < len(entries); {
		e := entries[i]
		if e.Mode == object.ModeDir {
			i++
			continue
		}
		p := e.Path
		if e.Stage == index.StageMerged {
			out.resolvedStage0[p] = true
			i++
			for i < len(entries) && entries[i].Path == p {
				i++
			}
			continue
		}
		var e2, e3 index.Entry
		has2, has3 := false, false
		for i < len(entries) && entries[i].Path == p {
			cur := entries[i]
			switch cur.Stage {
			case index.StageOurs:
				if !has2 {
					e2 = cur
					has2 = true
				}
			case index.StageTheirs:
				if !has3 {
					e3 = cur
					has3 = true
				}
			}
			i++
		}
		if has2 && has3 && isRegularFileMode(e2.Mode) && isRegularFileMode(e3.Mode) {
			out.eligibleThreeStage = append(out.eligibleThreeStage, p)
		} else {
			out.ineligibleUnmerged = append(out.ineligibleUnmerged, p)
		}
	}
	return out
}

func resolveConflictFileMode(ctx context.Context, idx *index.Index, ws worktree.Workspace, path string) object.Mode {
	if ws != nil {
		if info, err := ws.Lstat(ctx, path); err == nil && info.Kind == worktree.KindRegular {
			if info.Executable {
				return object.ModeExecutable
			}
			return object.ModeRegular
		}
	}
	if idx != nil {
		if e2, ok := idx.EntryStage(path, index.StageOurs); ok && isRegularFileMode(e2.Mode) {
			return e2.Mode
		}
		if e3, ok := idx.EntryStage(path, index.StageTheirs); ok && isRegularFileMode(e3.Mode) {
			return e3.Mode
		}
		if e0, ok := idx.EntryStage(path, index.StageMerged); ok && isRegularFileMode(e0.Mode) {
			return e0.Mode
		}
	}
	return object.ModeRegular
}

func (r *Recorder) executeScan(
	ctx context.Context,
	opName string,
	idx *index.Index,
	ws worktree.Workspace,
	autoUpdate bool,
	waitBound time.Duration,
	readMergeRR func(context.Context) ([]byte, bool, error),
) (RecordSummary, worktree.ConflictRecordResult, error) {
	if ws == nil {
		return RecordSummary{}, worktree.ConflictRecordResult{}, &object.CapabilityUnavailableError{
			Capability: "worktree.Workspace",
			Subject:    "rerere." + opName,
		}
	}
	if readMergeRR == nil {
		return RecordSummary{}, worktree.ConflictRecordResult{}, &InvalidOptionsError{
			Operation: opName,
			Option:    "AcquireMergeRR",
			Reason:    "nil MergeRR reader callback",
		}
	}

	rawMergeRR, hadMergeRR, err := readMergeRR(ctx)
	if err != nil {
		return RecordSummary{}, worktree.ConflictRecordResult{}, err
	}
	initialTracked, err := DecodeTracking(r.store.Format(), rawMergeRR, r.opts.PathValidator)
	if err != nil {
		return RecordSummary{}, worktree.ConflictRecordResult{}, err
	}

	trackedByPath := make(map[string]*pendingRRItem, len(initialTracked))
	for _, tc := range initialTracked {
		trackedByPath[tc.Path] = &pendingRRItem{
			path:     tc.Path,
			id:       tc.Identity,
			variant:  tc.Variant,
			assigned: true,
		}
	}

	cls := classifyIndexConflicts(idx)
	var sum RecordSummary
	sum.IneligibleUnmerged = slices.Clone(cls.ineligibleUnmerged)

	now := r.currentNow()

	// Phase 1: Scan eligible unmerged regular-file paths.
	for _, p := range cls.eligibleThreeStage {
		if err := ctx.Err(); err != nil {
			return sum, worktree.ConflictRecordResult{}, wrapOpFailure(opName, p, ConflictIdentity{}, 0, false, err, sum.CacheSteps, nil)
		}
		fileBytes, rErr := ws.ReadFile(ctx, p)
		if rErr != nil {
			if errors.Is(rErr, worktree.ErrNoEntry) {
				if prev, ok := trackedByPath[p]; ok {
					if prev.assigned {
						dSteps, dErr := r.store.DiscardVariant(ctx, prev.id, prev.variant, waitBound)
						sum.CacheSteps = append(sum.CacheSteps, dSteps...)
						if dErr != nil {
							return sum, worktree.ConflictRecordResult{}, attachCompleted(opName, p, prev.id, prev.variant, true, dErr, sum.CacheSteps)
						}
					}
					delete(trackedByPath, p)
				}
				continue
			}
			return sum, worktree.ConflictRecordResult{}, wrapOpFailure(opName, p, ConflictIdentity{}, 0, false, rErr, sum.CacheSteps, nil)
		}

		mSize, mErr := effectiveMarkerSizeForPath(ctx, r.opts.MarkerSize, r.opts.Merge, p)
		if mErr != nil {
			return sum, worktree.ConflictRecordResult{}, wrapOpFailure(opName, p, ConflictIdentity{}, 0, false, mErr, sum.CacheSteps, nil)
		}
		norm, nErr := Normalize(ctx, fileBytes, NormalizeOptions{
			Format:     r.store.Format(),
			MarkerSize: mSize,
			Path:       p,
		})
		if nErr != nil {
			if errors.Is(nErr, ErrMalformedData) {
				sum.SkippedMalformed = append(sum.SkippedMalformed, p)
				if prev, ok := trackedByPath[p]; ok {
					if prev.assigned {
						dSteps, dErr := r.store.DiscardVariant(ctx, prev.id, prev.variant, waitBound)
						sum.CacheSteps = append(sum.CacheSteps, dSteps...)
						if dErr != nil {
							return sum, worktree.ConflictRecordResult{}, attachCompleted(opName, p, prev.id, prev.variant, true, dErr, sum.CacheSteps)
						}
					}
					delete(trackedByPath, p)
				}
				continue
			}
			return sum, worktree.ConflictRecordResult{}, wrapOpFailure(opName, p, ConflictIdentity{}, 0, false, nErr, sum.CacheSteps, nil)
		}

		if !norm.HasConflict {
			// Leave any existing tracked entry intact so Phase 2 records its resolution;
			// untracked conflictless files produce no recording.
			continue
		}

		// Parseable conflict hunks remain: discard any superseded tracked variant and
		// queue fresh replay/capture for `norm.Identity`.
		if prev, ok := trackedByPath[p]; ok && prev.assigned {
			dSteps, dErr := r.store.DiscardVariant(ctx, prev.id, prev.variant, waitBound)
			sum.CacheSteps = append(sum.CacheSteps, dSteps...)
			if dErr != nil {
				return sum, worktree.ConflictRecordResult{}, attachCompleted(opName, p, prev.id, prev.variant, true, dErr, sum.CacheSteps)
			}
		}
		trackedByPath[p] = &pendingRRItem{
			path:     p,
			id:       norm.Identity,
			variant:  -1,
			assigned: false,
		}
	}

	// Phase 2: Process all tracked items in deterministic bytewise path order.
	paths := make([]string, 0, len(trackedByPath))
	for p := range trackedByPath {
		paths = append(paths, p)
	}
	slices.Sort(paths)

	var rrOut worktree.ConflictRecordResult
	for _, p := range paths {
		if err := ctx.Err(); err != nil {
			return sum, worktree.ConflictRecordResult{}, wrapOpFailure(opName, p, ConflictIdentity{}, 0, false, err, sum.CacheSteps, nil)
		}
		item := trackedByPath[p]
		fileBytes, rErr := ws.ReadFile(ctx, p)
		if rErr != nil {
			if errors.Is(rErr, worktree.ErrNoEntry) {
				delete(trackedByPath, p)
				continue
			}
			return sum, worktree.ConflictRecordResult{}, wrapOpFailure(opName, p, item.id, item.variant, item.assigned, rErr, sum.CacheSteps, nil)
		}

		mSize, mErr := effectiveMarkerSizeForPath(ctx, r.opts.MarkerSize, r.opts.Merge, p)
		if mErr != nil {
			return sum, worktree.ConflictRecordResult{}, wrapOpFailure(opName, p, item.id, item.variant, item.assigned, mErr, sum.CacheSteps, nil)
		}
		norm, nErr := Normalize(ctx, fileBytes, NormalizeOptions{
			Format:     r.store.Format(),
			MarkerSize: mSize,
			Path:       p,
		})
		if nErr != nil {
			if errors.Is(nErr, ErrMalformedData) {
				sum.SkippedMalformed = append(sum.SkippedMalformed, p)
				if item.assigned {
					dSteps, dErr := r.store.DiscardVariant(ctx, item.id, item.variant, waitBound)
					sum.CacheSteps = append(sum.CacheSteps, dSteps...)
					if dErr != nil {
						return sum, worktree.ConflictRecordResult{}, attachCompleted(opName, p, item.id, item.variant, true, dErr, sum.CacheSteps)
					}
				}
				delete(trackedByPath, p)
				continue
			}
			return sum, worktree.ConflictRecordResult{}, wrapOpFailure(opName, p, item.id, item.variant, item.assigned, nErr, sum.CacheSteps, nil)
		}

		// Tracked path whose current file has no opening conflict marker -> publish
		// current file bytes as postimage.
		if item.assigned && !norm.HasConflict {
			pSteps, pErr := r.store.PublishPostimage(ctx, item.id, item.variant, fileBytes, now, waitBound)
			sum.CacheSteps = append(sum.CacheSteps, pSteps...)
			if pErr != nil {
				return sum, worktree.ConflictRecordResult{}, attachCompleted(opName, p, item.id, item.variant, true, pErr, sum.CacheSteps)
			}
			sum.RecordedResolutions = append(sum.RecordedResolutions, TrackedConflict{
				Path:     p,
				Identity: item.id,
				Variant:  item.variant,
			})
			delete(trackedByPath, p)
			continue
		}

		if !norm.HasConflict {
			delete(trackedByPath, p)
			continue
		}

		curID := norm.Identity
		if item.assigned && item.id != curID {
			dSteps, dErr := r.store.DiscardVariant(ctx, item.id, item.variant, waitBound)
			sum.CacheSteps = append(sum.CacheSteps, dSteps...)
			if dErr != nil {
				return sum, worktree.ConflictRecordResult{}, attachCompleted(opName, p, item.id, item.variant, true, dErr, sum.CacheSteps)
			}
			item.id = curID
			item.variant = -1
			item.assigned = false
		}

		// Try replayable variants in increasing numeric order.
		variants, lErr := r.store.ListVariants(ctx, curID)
		if lErr != nil {
			return sum, worktree.ConflictRecordResult{}, wrapOpFailure(opName, p, curID, 0, false, lErr, sum.CacheSteps, nil)
		}
		replayed := false
		for _, vi := range variants {
			if vi.State != VariantReplayable {
				continue
			}
			preImg, pErr := r.store.ReadPreimage(ctx, curID, vi.Variant)
			if pErr != nil {
				return sum, worktree.ConflictRecordResult{}, wrapOpFailure(opName, p, curID, vi.Variant, true, pErr, sum.CacheSteps, nil)
			}
			postImg, oErr := r.store.ReadPostimage(ctx, curID, vi.Variant)
			if oErr != nil {
				return sum, worktree.ConflictRecordResult{}, wrapOpFailure(opName, p, curID, vi.Variant, true, oErr, sum.CacheSteps, nil)
			}
			mRes, mergeErr := runReplayThreeWay(ctx, r.opts.Merge, mSize, p, preImg.Bytes, norm.Normalized, postImg.Bytes)
			if mergeErr != nil {
				return sum, worktree.ConflictRecordResult{}, wrapOpFailure(opName, p, curID, vi.Variant, true, mergeErr, sum.CacheSteps, nil)
			}
			if !mRes.Clean {
				continue
			}

			// Update selected postimage's modification time BEFORE installing replayed
			// file.
			tSteps, tErr := r.store.TouchPostimage(ctx, curID, vi.Variant, now, waitBound)
			sum.CacheSteps = append(sum.CacheSteps, tSteps...)
			if tErr != nil {
				return sum, worktree.ConflictRecordResult{}, attachCompleted(opName, p, curID, vi.Variant, true, tErr, sum.CacheSteps)
			}
			if item.assigned && item.variant != vi.Variant {
				dSteps, dErr := r.store.DiscardVariant(ctx, curID, item.variant, waitBound)
				sum.CacheSteps = append(sum.CacheSteps, dSteps...)
				if dErr != nil {
					return sum, worktree.ConflictRecordResult{}, attachCompleted(opName, p, curID, item.variant, true, dErr, sum.CacheSteps)
				}
			}

			mode := resolveConflictFileMode(ctx, idx, ws, p)
			if autoUpdate {
				rrOut.AutoUpdated = append(rrOut.AutoUpdated, worktree.ConflictAutoUpdate{
					Path:    p,
					Mode:    mode,
					Content: bytes.Clone(mRes.Content),
				})
				sum.AutoUpdatedPaths = append(sum.AutoUpdatedPaths, p)
			} else {
				rrOut.ReplayedFiles = append(rrOut.ReplayedFiles, worktree.ConflictReplayFile{
					Path:    p,
					Mode:    mode,
					Content: bytes.Clone(mRes.Content),
				})
			}
			sum.Replayed = append(sum.Replayed, TrackedConflict{
				Path:     p,
				Identity: curID,
				Variant:  vi.Variant,
			})
			delete(trackedByPath, p)
			replayed = true
			break
		}
		if replayed {
			continue
		}

		// No existing variant replayed cleanly -> claim/publish preimage.
		chosenVar, cSteps, cErr := r.store.ClaimPreimage(ctx, curID, item.variant, item.assigned, norm.Normalized, now, waitBound)
		sum.CacheSteps = append(sum.CacheSteps, cSteps...)
		if cErr != nil {
			return sum, worktree.ConflictRecordResult{}, attachCompleted(opName, p, curID, item.variant, item.assigned, cErr, sum.CacheSteps)
		}
		item.id = curID
		item.variant = chosenVar
		item.assigned = true
		sum.Captured = append(sum.Captured, TrackedConflict{
			Path:     p,
			Identity: curID,
			Variant:  chosenVar,
		})
	}

	remPaths := make([]string, 0, len(trackedByPath))
	for p, it := range trackedByPath {
		if it != nil && it.assigned {
			remPaths = append(remPaths, p)
		}
	}
	slices.Sort(remPaths)
	finalTracking := make([]TrackedConflict, 0, len(remPaths))
	for _, p := range remPaths {
		it := trackedByPath[p]
		finalTracking = append(finalTracking, TrackedConflict{
			Path:     p,
			Identity: it.id,
			Variant:  it.variant,
		})
	}
	encoded, eErr := EncodeTracking(finalTracking, r.opts.PathValidator)
	if eErr != nil {
		return sum, worktree.ConflictRecordResult{}, eErr
	}
	sum.Tracking = finalTracking

	if hadMergeRR || len(finalTracking) > 0 || len(sum.CacheSteps) > 0 {
		rrOut.HasMergeRR = true
		rrOut.MergeRRBytes = encoded
		sum.TrackingUpdated = (hadMergeRR && len(encoded) == 0) || !bytes.Equal(rawMergeRR, encoded)
	}
	return sum, rrOut, nil
}

func attachCompleted(
	op, path string,
	id ConflictIdentity,
	variant int,
	hasVariant bool,
	err error,
	completed []CacheStep,
) error {
	var ofe *OperationFailureError
	if errors.As(err, &ofe) {
		ofe.Completed = slices.Clone(completed)
		if ofe.Path == "" {
			ofe.Path = path
		}
		return ofe
	}
	return wrapOpFailure(op, path, id, variant, hasVariant, err, completed, nil)
}

// RecordWorktree runs standalone `git rerere` capture/resolution/replay on wt
// under strict lock ordering (`opLock -> optional index.lock -> MERGE_RR.lock
// -> rr-cache/<hex>.lock`), preserving any stopped `PhaseReady` operation
// frame.
func RecordWorktree(
	ctx context.Context,
	wt *worktree.Worktree,
	store Store,
	opts RecorderOptions,
) (RecordSummary, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in RecordWorktree is misuse")
	}
	if wt == nil {
		return RecordSummary{}, &InvalidOptionsError{
			Operation: "RecordWorktree",
			Option:    "Worktree",
			Reason:    "nil *worktree.Worktree",
		}
	}
	if err := validateRecorderConfig("RecordWorktree", store, opts); err != nil {
		return RecordSummary{}, err
	}
	if wt.Format() != store.Format() {
		return RecordSummary{}, &object.FormatMismatchError{
			Expected: wt.Format(),
			Actual:   store.Format(),
		}
	}
	if opts.PathValidator == nil {
		opts.PathValidator = wt.PathValidator()
	}
	if err := ctx.Err(); err != nil {
		return RecordSummary{}, err
	}
	if !opts.Enabled {
		return RecordSummary{Disabled: true}, nil
	}

	rec, err := NewRecorder(store, opts)
	if err != nil {
		return RecordSummary{}, err
	}

	var capturedSum RecordSummary
	wtRes, err := wt.RunRerere(ctx, worktree.RerereWorktreeOptions{
		RequireWorkspace: true,
		LockIndex:        opts.AutoUpdate,
		Filter:           opts.Filter,
		LockWaitBound:    opts.LockWaitBound,
	}, func(rCtx context.Context, wctx worktree.RerereWorktreeContext) (worktree.ConflictRecordResult, error) {
		sum, rrRes, sErr := rec.executeScan(
			rCtx,
			"RecordWorktree",
			wctx.Index,
			wctx.Workspace,
			opts.AutoUpdate,
			opts.LockWaitBound,
			wctx.AcquireMergeRR,
		)
		capturedSum = sum
		return rrRes, sErr
	})
	if err != nil {
		return capturedSum, err
	}
	capturedSum.PersistedBlobIDs = slices.Clone(wtRes.PersistedIDs)
	capturedSum.IndexUpdated = wtRes.IndexUpdated
	if capturedSum.HasTrackingChange() {
		if len(capturedSum.Tracking) == 0 {
			capturedSum.CacheSteps = append(capturedSum.CacheSteps, CacheStep{Kind: StepRemoveTracking, Path: "MERGE_RR"})
		} else {
			capturedSum.CacheSteps = append(capturedSum.CacheSteps, CacheStep{Kind: StepPublishTracking, Path: "MERGE_RR"})
		}
	}
	return capturedSum, nil
}

// HasTrackingChange reports whether s modified or cleared `MERGE_RR`.
func (s RecordSummary) HasTrackingChange() bool {
	return s.TrackingUpdated || len(s.Captured) > 0 || len(s.RecordedResolutions) > 0 || len(s.Replayed) > 0 || len(s.SkippedMalformed) > 0
}
