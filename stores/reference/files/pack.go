package reffiles

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
)

// Peeler optionally peels a tag object ID to its final non-tag target ID when
// rewriting packed-refs so peeled and fully-peeled header traits can be recorded.
type Peeler interface {
	Peel(ctx context.Context, id object.ID) (peeled object.ID, isTag bool, err error)
}

// PeelerFunc adapts a function to [Peeler].
type PeelerFunc func(ctx context.Context, id object.ID) (peeled object.ID, isTag bool, err error)

// Peel calls f(ctx, id), or returns (object.ID{}, false, ctx.Err()) when f is nil.
func (f PeelerFunc) Peel(ctx context.Context, id object.ID) (peeled object.ID, isTag bool, err error) {
	if ctx == nil {
		panic("reffiles: nil context.Context in Peel is misuse")
	}
	if f == nil {
		return object.ID{}, false, ctx.Err()
	}
	return f(ctx, id)
}

// PackOptions configures [Store.PackRefs].
type PackOptions struct {
	Include []pattern.Matcher
	Exclude []pattern.Matcher
	Prune   bool
	Peel    Peeler
	// PeelTraitMatcher optionally selects which reference names (for example
	// refs/tags/*) must carry verified peeled state before an unpeeled rewrite may
	// emit the legacy "peeled" packed-refs header trait when Peel is nil. Native
	// Git interprets "peeled" exclusively for refs/tags/*, so repositories
	// interoperating with native Git should leave PeelTraitMatcher nil when Peel is
	// nil or match refs/tags/*.
	PeelTraitMatcher  pattern.Matcher
	LooseLockTimeout  opt.Val[time.Duration]
	PackedLockTimeout opt.Val[time.Duration]
}

// DefaultPackOptions returns standard [PackOptions].
func DefaultPackOptions() PackOptions {
	return PackOptions{}
}

// PackResult reports the completed, retained, and unattempted steps of [Store.PackRefs].
type PackResult struct {
	PackedReplaced   bool
	PackedRecords    int
	RemovedLoose     []reference.Name
	RetainedLoose    []reference.Name
	UnattemptedLoose []reference.Name
}

// MeasurePackOptions configures [Store.MeasurePackRefs].
type MeasurePackOptions struct {
	Include    []pattern.Matcher
	Exclude    []pattern.Matcher
	Objects    object.Checker
	AutoPolicy files.AutoPackPolicy
}

// DefaultMeasurePackOptions returns standard [MeasurePackOptions].
func DefaultMeasurePackOptions() MeasurePackOptions {
	return MeasurePackOptions{}
}

// PackMeasurement reports the read-only observation of [Store.MeasurePackRefs].
type PackMeasurement struct {
	PackedBytes   int64
	EligibleLoose int
	Threshold     int
	AutoDue       bool
}

func matchesPackFilters(name string, include, exclude []pattern.Matcher) bool {
	for _, ex := range exclude {
		if ex != nil && ex.Match(name) {
			return false
		}
	}
	if len(include) == 0 {
		return true
	}
	for _, inc := range include {
		if inc != nil && inc.Match(name) {
			return true
		}
	}
	return false
}

// PackRefs packs eligible loose direct shared references into packed-refs,
// releases packed-refs.lock, and (when opts.Prune is true) prunes each loose
// copy under its own reference lock after rechecking the current packed value.
func (s *Store) PackRefs(ctx context.Context, opts PackOptions) (PackResult, error) {
	if ctx == nil {
		panic("reffiles: nil context.Context in PackRefs is misuse")
	}
	if fn, ok := opts.Peel.(PeelerFunc); ok && fn == nil {
		opts.Peel = nil
	}
	if fn, ok := opts.PeelTraitMatcher.(pattern.Func); ok && fn == nil {
		opts.PeelTraitMatcher = nil
	}
	if s.shared.disablePackedRefs {
		return PackResult{}, &reference.CapabilityUnavailableError{
			Capability: "packed-refs",
			Subject:    "PackRefs",
		}
	}
	looseTimeout, err := resolveOverrideTimeout(opts.LooseLockTimeout, s.shared.looseTimeout, s.errRootPath(), "loose-lock-timeout")
	if err != nil {
		return PackResult{}, err
	}
	packedTimeout, err := resolveOverrideTimeout(opts.PackedLockTimeout, s.shared.packedTimeout, s.errRootPath(), "packed-lock-timeout")
	if err != nil {
		return PackResult{}, err
	}
	if err := reference.CheckCoordinationHold(ctx, s.shared.coordOwner, false); err != nil {
		return PackResult{}, err
	}
	if err := checkContext(ctx); err != nil {
		return PackResult{}, err
	}

	releaseCoord, err := s.acquireCoordOverride(ctx, "reffiles-pack-refs", opts.PackedLockTimeout)
	if err != nil {
		return PackResult{}, err
	}
	defer releaseCoord()

	// Phase 1: Acquire packed-refs.lock and write packed-refs.new -> packed-refs.
	pLockDisp := s.displayLockPath("packed-refs")
	packedLock, acqErr := s.acquireLockRel(ctx, "packed-refs", packedTimeout)
	if acqErr != nil {
		return PackResult{}, translateAcquireError(acqErr, pLockDisp, reference.Name{})
	}
	packedUnlocked := false
	defer func() {
		if !packedUnlocked {
			_ = packedLock.Rollback()
		}
	}()

	origPacked, hadPacked, err := s.readLockedPackedFile(ctx)
	if err != nil {
		return PackResult{}, err
	}
	looseMap, err := s.enumerateLoose(ctx, "")
	if err != nil {
		return PackResult{}, err
	}

	var peelFn func(context.Context, object.ID) (object.ID, bool, error)
	if opts.Peel != nil {
		peelFn = opts.Peel.Peel
	}
	var peelTraitMatch func(string) bool
	if opts.PeelTraitMatcher != nil {
		peelTraitMatch = opts.PeelTraitMatcher.Match
	}
	mergedOut, err := files.MergePackedRefs(ctx, files.PackedMergeInput{
		Original:  origPacked,
		HadPacked: hadPacked,
		Loose:     looseMap,
		AcceptLoose: func(nameObj reference.Name) bool {
			if s.shared.excludePackedNames != nil && s.shared.excludePackedNames(nameObj) {
				return false
			}
			return matchesPackFilters(nameObj.String(), opts.Include, opts.Exclude)
		},
		Peel:           peelFn,
		PeelTraitMatch: peelTraitMatch,
	})
	if err != nil {
		return PackResult{}, err
	}
	records := mergedOut.Records
	pruneCandidates := mergedOut.PruneCandidates

	var res PackResult
	renamed, repErr := s.replacePackedRefsLocked(ctx, records, mergedOut.Peeled, mergedOut.FullyPeeled)
	if repErr != nil {
		if renamed {
			res.PackedReplaced = true
			res.PackedRecords = len(records)
			if opts.Prune {
				res.UnattemptedLoose = slices.Clone(pruneCandidates)
			}
		}
		return res, repErr
	}
	res.PackedReplaced = true
	res.PackedRecords = len(records)

	// Release packed-refs.lock before acquiring loose locks for pruning.
	packedUnlocked = true
	if rbErr := packedLock.Rollback(); rbErr != nil {
		if opts.Prune {
			res.UnattemptedLoose = slices.Clone(pruneCandidates)
		}
		return res, translateHostLockError(rbErr, pLockDisp, "rollback-packed", reference.Name{})
	}

	if !opts.Prune || len(pruneCandidates) == 0 {
		return res, nil
	}

	// Phase 2: Prune redundant loose files individually under each <loose-path>.lock
	// after re-verifying against the current packed-refs.
	for i, cand := range pruneCandidates {
		if err := reference.CheckCoordinationHold(ctx, s.shared.coordOwner, false); err != nil {
			res.UnattemptedLoose = append(res.UnattemptedLoose, pruneCandidates[i:]...)
			return res, err
		}
		if err := checkContext(ctx); err != nil {
			res.UnattemptedLoose = append(res.UnattemptedLoose, pruneCandidates[i:]...)
			return res, err
		}

		candStr := cand.String()
		lRel, ok := looseRel(candStr)
		if !ok {
			res.RetainedLoose = append(res.RetainedLoose, cand)
			continue
		}
		if _, exists, stErr := s.shared.host.lstat(ctx, lRel); stErr == nil && !exists {
			continue
		}

		lk, lAcqErr := s.acquireLockRel(ctx, lRel, looseTimeout)
		if lAcqErr != nil {
			res.UnattemptedLoose = append(res.UnattemptedLoose, pruneCandidates[i:]...)
			return res, translateAcquireError(lAcqErr, s.displayLockPath(lRel), cand)
		}

		se, state, rErr := s.readLooseEntry(ctx, candStr)
		if rErr != nil {
			_ = lk.Rollback()
			res.UnattemptedLoose = append(res.UnattemptedLoose, pruneCandidates[i:]...)
			return res, rErr
		}
		if state != loosePresent {
			_ = lk.Rollback()
			continue
		}

		pRec, inPacked, pErr := s.lookupPackedRef(ctx, candStr)
		if pErr != nil {
			_ = lk.Rollback()
			res.UnattemptedLoose = append(res.UnattemptedLoose, pruneCandidates[i:]...)
			return res, pErr
		}
		if !inPacked || se.Broken || !se.Value.IsDirect() || se.Value.TargetID() != pRec.ID {
			_ = lk.Rollback()
			res.RetainedLoose = append(res.RetainedLoose, cand)
			continue
		}

		if _, rmErr := s.shared.host.removeFile(ctx, lRel); rmErr != nil {
			_ = lk.Rollback()
			mapped := mapTreeErrorToReference(rmErr, s.displayPath(lRel), "unlink-loose")
			if errors.Is(mapped, reference.ErrOutcomeUnknown) {
				res.RemovedLoose = append(res.RemovedLoose, cand)
			}
			res.UnattemptedLoose = append(res.UnattemptedLoose, pruneCandidates[i+1:]...)
			return res, mapped
		}

		parentRel := relParent(lRel)
		pruneSync := map[hostDirKey]struct{}{{host: s.shared.host, relDir: parentRel}: {}}
		_ = lk.Rollback()
		s.pruneEmptyLooseDirs(parentRel, pruneSync)
		if fDir, sErr := syncTrackedDirs(pruneSync); sErr != nil {
			res.RemovedLoose = append(res.RemovedLoose, cand)
			res.UnattemptedLoose = append(res.UnattemptedLoose, pruneCandidates[i+1:]...)
			return res, &reference.OutcomeUnknownError{Subject: fDir, Cause: sErr}
		}
		res.RemovedLoose = append(res.RemovedLoose, cand)
	}

	return res, nil
}

// MeasurePackRefs performs a read-only packing inquiry without taking writer
// locks or modifying files.
func (s *Store) MeasurePackRefs(ctx context.Context, opts MeasurePackOptions) (PackMeasurement, error) {
	if ctx == nil {
		panic("reffiles: nil context.Context in MeasurePackRefs is misuse")
	}
	if opts.Objects == nil {
		return PackMeasurement{}, &reference.CapabilityUnavailableError{
			Capability: "object.Checker",
			Subject:    "MeasurePackRefs",
		}
	}
	if err := checkContext(ctx); err != nil {
		return PackMeasurement{}, err
	}

	var out PackMeasurement
	if !s.shared.disablePackedRefs {
		sz, exists, err := s.shared.host.statRegularSize(ctx, "packed-refs")
		if err != nil {
			return out, err
		}
		if exists {
			out.PackedBytes = sz
		}
	}
	policy := opts.AutoPolicy
	if policy == nil {
		policy = files.DefaultAutoPackPolicy()
	} else if fn, ok := policy.(files.AutoPackPolicyFunc); ok && fn == nil {
		policy = files.DefaultAutoPackPolicy()
	}
	out.Threshold = max(policy.AutoPackThreshold(out.PackedBytes), 1)

	looseMap, err := s.enumerateLoose(ctx, "")
	if err != nil {
		return out, err
	}
	keys := make([]string, 0, len(looseMap))
	for k := range looseMap {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	for _, k := range keys {
		if err := checkContext(ctx); err != nil {
			return out, err
		}
		se := looseMap[k]
		if se.Broken || se.ExcludedFromEach || !se.Value.IsDirect() {
			continue
		}
		nameObj, nErr := reference.NewName(k)
		if nErr != nil || (s.shared.excludePackedNames != nil && s.shared.excludePackedNames(nameObj)) {
			continue
		}
		if !matchesPackFilters(k, opts.Include, opts.Exclude) {
			continue
		}
		exists, hErr := opts.Objects.Has(ctx, se.Value.TargetID())
		if hErr != nil {
			return out, hErr
		}
		if exists {
			out.EligibleLoose++
		}
	}

	out.AutoDue = out.EligibleLoose >= out.Threshold
	return out, nil
}
