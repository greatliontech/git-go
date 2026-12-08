package bitmap

import (
	"context"
	"errors"
	"fmt"
	"math/bits"

	"github.com/greatliontech/git-go/lib/ewah"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/revision"
)

// Source provides a validated [Family] (or nil, nil when no bitmap is present)
// for reachability acceleration and verification.
type Source interface {
	BitmapFamily(ctx context.Context) (*Family, error)
}

// SourceFunc adapts an ordinary function to [Source].
type SourceFunc func(ctx context.Context) (*Family, error)

// BitmapFamily calls f(ctx), returning (nil, nil) when f is nil.
func (f SourceFunc) BitmapFamily(ctx context.Context) (*Family, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if f == nil {
		return nil, nil
	}
	return f(ctx)
}

// ReaderOptions configures bitmap-accelerated object-walk evaluation using
// plain scalar fields whose zero values select [TrustNativeChecksum],
// [DamageFallback], classic full-exclusion bitmap traversal, and pseudo-merges
// enabled.
type ReaderOptions struct {
	Format             object.Format
	Trust              TrustMode
	Damage             DamagePolicy
	BoundaryTraversal  bool
	DisablePseudoMerge bool
}

// DefaultReaderOptions returns [ReaderOptions] initialized with checksum-trusted
// acceleration ([TrustNativeChecksum]) and authoritative fallback ([DamageFallback]).
func DefaultReaderOptions() ReaderOptions {
	return ReaderOptions{
		Trust:  TrustNativeChecksum,
		Damage: DamageFallback,
	}
}

// UncoveredObject identifies a reachable object outside a bitmap [Family]'s
// bitmapped position-space closure.
type UncoveredObject struct {
	ID   object.ID
	Kind object.Kind
}

// ReachabilityRequest supplies inputs to [Accelerator.ComputeReachability].
type ReachabilityRequest struct {
	Objects               object.Reader
	Format                object.Format
	Starts                []object.Commit
	Excludes              []object.Commit
	ExplicitRoots         []revision.ExplicitRoot
	Filter                revision.ObjectFilter
	FilterProvidedObjects bool
}

// ReachabilityResult holds the bitmapped reachability [WordSet] in Family's
// [PositionSpace] together with any reachable [UncoveredObject] entries outside
// the bitmapped closure.
type ReachabilityResult struct {
	Family    *Family
	Bits      *WordSet
	Uncovered []UncoveredObject
}

// ReachabilityProvider is a narrow single-method capability for computing
// bitmap-backed object reachability bitsets directly without materializing a
// flat entry slice.
type ReachabilityProvider interface {
	ComputeReachability(ctx context.Context, req ReachabilityRequest) (ReachabilityResult, bool, error)
}

// ValidateReachabilityRequest validates standalone filter, object-reader,
// format, commit, and explicit-root invariants on req ahead of cancellation
// and repository reads.
func ValidateReachabilityRequest(req ReachabilityRequest) error {
	_, err := validateReachabilityRequest(req, object.FormatUnset)
	return err
}

func validateReachabilityRequest(req ReachabilityRequest, accelFmt object.Format) (object.Format, error) {
	if err := revision.ValidateObjectWalkOptions(revision.ObjectWalkOptions{Filter: req.Filter}); err != nil {
		return object.FormatUnset, err
	}
	if req.Objects == nil {
		return object.FormatUnset, &object.InvalidLookupArgumentError{}
	}
	var expectedFmt object.Format
	if req.Format != object.FormatUnset {
		if !req.Format.Valid() {
			return object.FormatUnset, &object.InvalidIDError{Format: req.Format}
		}
		expectedFmt = req.Format
	}
	if f, ok := object.UnwrapAs[object.Formatter](req.Objects); ok && f.Format() != object.FormatUnset {
		oFmt := f.Format()
		if !oFmt.Valid() {
			return object.FormatUnset, &object.InvalidIDError{Format: oFmt}
		}
		if !expectedFmt.Valid() {
			expectedFmt = oFmt
		} else if oFmt != expectedFmt {
			return object.FormatUnset, &object.FormatMismatchError{Expected: expectedFmt, Actual: oFmt}
		}
	}
	if accelFmt != object.FormatUnset {
		if !accelFmt.Valid() {
			return object.FormatUnset, &object.InvalidIDError{Format: accelFmt}
		}
		if !expectedFmt.Valid() {
			expectedFmt = accelFmt
		} else if accelFmt != expectedFmt {
			return object.FormatUnset, &object.FormatMismatchError{Expected: expectedFmt, Actual: accelFmt}
		}
	}
	checkCommit := func(c object.Commit) error {
		if c == nil {
			return &object.InvalidLookupArgumentError{}
		}
		cFmt := c.Format()
		id := c.ID()
		if !cFmt.Valid() {
			return &object.InvalidIDError{Format: cFmt}
		}
		if id.IsSet() && id.Format() != cFmt {
			return &object.FormatMismatchError{Expected: cFmt, Actual: id.Format(), ID: id}
		}
		if !expectedFmt.Valid() {
			expectedFmt = cFmt
		} else if cFmt != expectedFmt {
			return &object.FormatMismatchError{Expected: expectedFmt, Actual: cFmt, ID: id}
		}
		if !id.IsSet() || id.IsNull() {
			return &object.InvalidLookupArgumentError{ID: id}
		}
		if k := c.Kind(); k != object.KindCommit {
			return &object.UnexpectedObjectTypeError{ID: id, Expected: object.KindCommit, Actual: k}
		}
		return nil
	}
	for _, c := range req.Starts {
		if err := checkCommit(c); err != nil {
			return object.FormatUnset, err
		}
	}
	for _, c := range req.Excludes {
		if err := checkCommit(c); err != nil {
			return object.FormatUnset, err
		}
	}
	var checkFilterFmt func(f revision.ObjectFilter) error
	checkFilterFmt = func(f revision.ObjectFilter) error {
		switch f.Kind() {
		case revision.FilterKindSparseBlob:
			sparseID, _ := f.SparseBlobID()
			sFmt := sparseID.Format()
			if !sFmt.Valid() {
				return &object.InvalidIDError{Format: sFmt}
			}
			if !expectedFmt.Valid() {
				expectedFmt = sFmt
			} else if sFmt != expectedFmt {
				return &object.FormatMismatchError{Expected: expectedFmt, Actual: sFmt, ID: sparseID}
			}
		case revision.FilterKindCombine:
			for _, sub := range f.Subfilters() {
				if err := checkFilterFmt(sub); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := checkFilterFmt(req.Filter); err != nil {
		return object.FormatUnset, err
	}
	for _, r := range req.ExplicitRoots {
		if obj, hasObj := r.Object(); hasObj {
			oFmt := obj.Format()
			id := obj.ID()
			if !oFmt.Valid() {
				return object.FormatUnset, &object.InvalidIDError{Format: oFmt}
			}
			if id.IsSet() && id.Format() != oFmt {
				return object.FormatUnset, &object.FormatMismatchError{Expected: oFmt, Actual: id.Format(), ID: id}
			}
			if !expectedFmt.Valid() {
				expectedFmt = oFmt
			} else if oFmt != expectedFmt {
				return object.FormatUnset, &object.FormatMismatchError{Expected: expectedFmt, Actual: oFmt, ID: id}
			}
			if !id.IsSet() || id.IsNull() {
				return object.FormatUnset, &object.InvalidLookupArgumentError{ID: id}
			}
			if err := object.ValidateKind(obj.Kind()); err != nil {
				return object.FormatUnset, err
			}
			continue
		}
		id := r.ID()
		idFmt := id.Format()
		if !id.IsSet() {
			return object.FormatUnset, &object.InvalidLookupArgumentError{ID: id}
		}
		if !idFmt.Valid() {
			return object.FormatUnset, &object.InvalidIDError{Format: idFmt}
		}
		if !expectedFmt.Valid() {
			expectedFmt = idFmt
		} else if idFmt != expectedFmt {
			return object.FormatUnset, &object.FormatMismatchError{Expected: expectedFmt, Actual: idFmt, ID: id}
		}
		if id.IsNull() {
			return object.FormatUnset, &object.InvalidLookupArgumentError{ID: id}
		}
		if expKind, hasExp := r.ExpectedKind(); hasExp {
			if err := object.ValidateKind(expKind); err != nil {
				return object.FormatUnset, err
			}
		}
	}
	return expectedFmt, nil
}

// ValidateReaderOptions checks that opts carries valid enum discriminators and
// either an unset or valid object hash format.
func ValidateReaderOptions(opts ReaderOptions) error {
	if opts.Format != object.FormatUnset && !opts.Format.Valid() {
		return &object.InvalidIDError{Format: opts.Format}
	}
	if !opts.Trust.Valid() {
		return &InvalidOptionsError{
			Option: "Trust",
			Value:  fmt.Sprintf("%d", opts.Trust),
			Reason: "unknown bitmap trust mode",
		}
	}
	if !opts.Damage.Valid() {
		return &InvalidOptionsError{
			Option: "Damage",
			Value:  fmt.Sprintf("%d", opts.Damage),
			Reason: "unknown bitmap damage policy",
		}
	}
	return nil
}

// Accelerator implements [revision.ObjectReachabilityAccelerator] over a bitmap [Source].
type Accelerator struct {
	src    Source
	format object.Format
	opts   ReaderOptions
}

var (
	_ object.Formatter                       = (*Accelerator)(nil)
	_ revision.ObjectReachabilityAccelerator = (*Accelerator)(nil)
	_ revision.PreWalkObjectAccelerator      = (*Accelerator)(nil)
	_ ReachabilityProvider                   = (*Accelerator)(nil)
)

// NewAccelerator constructs a standalone [Accelerator] from src and opts.
func NewAccelerator(src Source, opts ReaderOptions) (*Accelerator, error) {
	if fn, ok := src.(SourceFunc); ok && fn == nil {
		src = nil
	}
	if src == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "bitmap.Source",
			Subject:    "bitmap.NewAccelerator",
		}
	}
	if err := ValidateReaderOptions(opts); err != nil {
		return nil, err
	}
	fmtVal := opts.Format
	if sf, ok := src.(object.Formatter); ok && sf.Format().Valid() {
		if fmtVal.Valid() && fmtVal != sf.Format() {
			return nil, &object.FormatMismatchError{
				Expected: fmtVal,
				Actual:   sf.Format(),
			}
		}
		fmtVal = sf.Format()
	}
	opts.Format = fmtVal
	return &Accelerator{
		src:    src,
		format: fmtVal,
		opts:   opts,
	}, nil
}

// Format returns the configured hash format of a, or [object.FormatUnset] if unspecified.
func (a *Accelerator) Format() object.Format {
	if a == nil {
		return object.FormatUnset
	}
	return a.format
}

// Reader wraps an [object.Reader] with bitmap-backed [revision.ObjectReachabilityAccelerator]
// discovery while preserving all underlying store capabilities via [object.UnwrapAs].
type Reader struct {
	base  object.Reader
	accel *Accelerator
}

var (
	_ object.Reader                          = (*Reader)(nil)
	_ object.Formatter                       = (*Reader)(nil)
	_ object.StoreUnwrapper                  = (*Reader)(nil)
	_ revision.ObjectReachabilityAccelerator = (*Reader)(nil)
	_ revision.PreWalkObjectAccelerator      = (*Reader)(nil)
	_ ReachabilityProvider                   = (*Reader)(nil)
)

// WrapReader decorates base with bitmap reachability acceleration backed by src.
func WrapReader(base object.Reader, src Source, opts ReaderOptions) (*Reader, error) {
	if base == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "bitmap.WrapReader",
		}
	}
	if fn, ok := src.(SourceFunc); ok && fn == nil {
		src = nil
	}
	if src == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "bitmap.Source",
			Subject:    "bitmap.WrapReader",
		}
	}
	if err := ValidateReaderOptions(opts); err != nil {
		return nil, err
	}
	var baseFmt object.Format
	if f, ok := object.UnwrapAs[object.Formatter](base); ok && f.Format() != object.FormatUnset {
		baseFmt = f.Format()
		if !baseFmt.Valid() {
			return nil, &object.InvalidIDError{Format: baseFmt}
		}
	}
	if opts.Format.Valid() && baseFmt.Valid() && opts.Format != baseFmt {
		return nil, &object.FormatMismatchError{
			Expected: baseFmt,
			Actual:   opts.Format,
		}
	}
	if !opts.Format.Valid() {
		opts.Format = baseFmt
	}
	accel, err := NewAccelerator(src, opts)
	if err != nil {
		return nil, err
	}
	return &Reader{
		base:  base,
		accel: accel,
	}, nil
}

// Object delegates object reads to the underlying [object.Reader] and binds r
// to the returned [object.Object] so downstream revision walks retain r's
// accelerator capabilities via [object.BoundReader].
func (r *Reader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if ctx == nil {
		panic("bitmap: nil context.Context is misuse")
	}
	if r == nil || r.base == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "bitmap.Reader.Object",
		}
	}
	obj, err := r.base.Object(ctx, id)
	if err != nil {
		return nil, object.AttachSourceErrorID(id, err)
	}
	return object.BindReader(obj, r), nil
}

// Format returns the hash format of the underlying reader or accelerator.
func (r *Reader) Format() object.Format {
	if r == nil {
		return object.FormatUnset
	}
	if f, ok := object.UnwrapAs[object.Formatter](r.base); ok && f.Format().Valid() {
		return f.Format()
	}
	return r.accel.Format()
}

// UnwrapStore exposes the underlying [object.Reader] so optional capabilities
// remain discoverable through [object.UnwrapAs].
func (r *Reader) UnwrapStore() object.Reader {
	if r == nil {
		return nil
	}
	return r.base
}

// AccelerateObjectWalk delegates object-walk acceleration to r's [Accelerator].
func (r *Reader) AccelerateObjectWalk(
	ctx context.Context,
	req revision.ObjectAccelerationRequest,
) (revision.ObjectAccelerationPlan, bool, error) {
	if ctx == nil {
		panic("bitmap: nil context.Context is misuse")
	}
	if r == nil || r.accel == nil {
		return revision.ObjectAccelerationPlan{}, false, nil
	}
	return r.accel.AccelerateObjectWalk(ctx, req)
}

// AccelerateObjectWalkPreWalk delegates pre-walk object reachability
// acceleration to r's [Accelerator].
func (r *Reader) AccelerateObjectWalkPreWalk(
	ctx context.Context,
	req revision.ObjectAccelerationRequest,
) (revision.ObjectAccelerationPlan, bool, error) {
	if ctx == nil {
		panic("bitmap: nil context.Context is misuse")
	}
	if r == nil || r.accel == nil {
		return revision.ObjectAccelerationPlan{}, false, nil
	}
	return r.accel.AccelerateObjectWalkPreWalk(ctx, req)
}

// ComputeReachability delegates direct bitmap reachability evaluation to r's
// [Accelerator], defaulting req.Objects to r when unset.
func (r *Reader) ComputeReachability(
	ctx context.Context,
	req ReachabilityRequest,
) (ReachabilityResult, bool, error) {
	if ctx == nil {
		panic("bitmap: nil context.Context is misuse")
	}
	if r != nil && r.base != nil && req.Objects == nil {
		req.Objects = r
	}
	if r == nil || r.accel == nil {
		return (*Accelerator)(nil).ComputeReachability(ctx, req)
	}
	return r.accel.ComputeReachability(ctx, req)
}

// AccelerateObjectWalk evaluates whether req can be answered accurately from
// a's bitmap [Source], returning a pre-validated [revision.ObjectAccelerationPlan]
// when eligible or (zero, false, nil) to fall back to ordinary traversal.
func (a *Accelerator) AccelerateObjectWalk(
	ctx context.Context,
	req revision.ObjectAccelerationRequest,
) (revision.ObjectAccelerationPlan, bool, error) {
	return a.accelerate(ctx, req, false)
}

// AccelerateObjectWalkPreWalk evaluates commit Starts and Excludes directly
// over a's bitmap [Source] under [TrustNativeChecksum] when OrderDefault and
// non-reversed traversal are requested, returning (zero, false, nil) when a
// post-walk commit sequence is required.
func (a *Accelerator) AccelerateObjectWalkPreWalk(
	ctx context.Context,
	req revision.ObjectAccelerationRequest,
) (revision.ObjectAccelerationPlan, bool, error) {
	if ctx == nil {
		panic("bitmap: nil context.Context is misuse")
	}
	if err := ctx.Err(); err != nil {
		return revision.ObjectAccelerationPlan{}, false, err
	}
	if a == nil || a.src == nil || req.Objects == nil {
		return revision.ObjectAccelerationPlan{}, false, nil
	}
	if a.opts.Trust != TrustNativeChecksum {
		return revision.ObjectAccelerationPlan{}, false, nil
	}
	if req.Commits.Options.Order != revision.OrderDefault ||
		req.Commits.Options.Reverse ||
		req.Commits.Symmetric != nil {
		return revision.ObjectAccelerationPlan{}, false, nil
	}
	return a.accelerate(ctx, req, true)
}

func (a *Accelerator) accelerate(
	ctx context.Context,
	req revision.ObjectAccelerationRequest,
	preWalk bool,
) (revision.ObjectAccelerationPlan, bool, error) {
	if ctx == nil {
		panic("bitmap: nil context.Context is misuse")
	}
	if err := ctx.Err(); err != nil {
		return revision.ObjectAccelerationPlan{}, false, err
	}
	if a == nil || a.src == nil || req.Objects == nil {
		return revision.ObjectAccelerationPlan{}, false, nil
	}

	// 1. Check walk, filter, path, and cut eligibility.
	if !isRequestBitmapEligible(req) {
		return revision.ObjectAccelerationPlan{}, false, nil
	}

	hasPromisor, err := hasAnyPromisorCapability(ctx, req.Objects, 0)
	if err != nil {
		return revision.ObjectAccelerationPlan{}, false, err
	}
	if hasPromisor {
		return revision.ObjectAccelerationPlan{}, false, nil
	}

	// Inspect req.Objects and all supplied commit/root objects for active overlays,
	// promisors, and matching authoritative store provenance.
	authRoot, hasActiveOverlay, err := inspectProvenanceRoot(ctx, req.Format, req.Objects)
	if err != nil {
		return revision.ObjectAccelerationPlan{}, false, err
	}
	if hasActiveOverlay {
		return revision.ObjectAccelerationPlan{}, false, nil
	}
	provenanceOK, err := verifyRequestObjectProvenance(ctx, req, authRoot)
	if err != nil {
		return revision.ObjectAccelerationPlan{}, false, err
	}
	if !provenanceOK {
		return revision.ObjectAccelerationPlan{}, false, nil
	}

	// 2. Load bitmap family from source, handling absence and damage per DamagePolicy.
	fam, err := a.src.BitmapFamily(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return revision.ObjectAccelerationPlan{}, false, err
		}
		var corrErr *object.CorruptError
		if errors.As(err, &corrErr) {
			if a.opts.Damage == DamageFallback {
				return revision.ObjectAccelerationPlan{}, false, nil
			}
			return revision.ObjectAccelerationPlan{}, false, corrErr
		}
		return revision.ObjectAccelerationPlan{}, false, err
	}
	if fam == nil || len(fam.layers) == 0 {
		return revision.ObjectAccelerationPlan{}, false, nil
	}
	if req.Format.Valid() && fam.Format() != req.Format {
		return revision.ObjectAccelerationPlan{}, false, &object.FormatMismatchError{
			Expected: req.Format,
			Actual:   fam.Format(),
		}
	}
	if a.format.Valid() && fam.Format() != a.format {
		return revision.ObjectAccelerationPlan{}, false, &object.FormatMismatchError{
			Expected: a.format,
			Actual:   fam.Format(),
		}
	}

	// 3. Establish correspondence under TrustVerified.
	if a.opts.Trust == TrustVerified && !fam.isVerifiedForReader(authRoot) {
		findings, vErr := verifyFamilyAgainstAuthoritative(ctx, fam, req.Objects, true)
		if vErr != nil {
			return revision.ObjectAccelerationPlan{}, false, vErr
		}
		if len(findings) > 0 {
			return a.handleDamage(findings[0].CommitID, fam.Location(), findings[0].Detail)
		}
	}

	inventoryBound := a.opts.Trust == TrustNativeChecksum && fam.isInventoryBoundForReader(authRoot)

	// 4. Resolve explicit roots (tags, trees, blobs, and user-provided bypass set).
	resolvedRoots, err := prepareWalkRoots(ctx, req)
	if err != nil {
		return revision.ObjectAccelerationPlan{}, false, err
	}

	posCommits := req.SelectedCommits
	if preWalk {
		posCommits = resolvedRoots.posCommits
		// Probe supplied commit tips so missing or unexpected-type tips fail with
		// exact store errors even when covered by an ordinary bitmap entry.
		for _, tc := range posCommits {
			if err := verifySuppliedCommitTip(ctx, req.Objects, fam, inventoryBound, tc); err != nil {
				return revision.ObjectAccelerationPlan{}, false, err
			}
		}
		for _, tc := range resolvedRoots.negCommits {
			if err := verifySuppliedCommitTip(ctx, req.Objects, fam, inventoryBound, tc); err != nil {
				return revision.ObjectAccelerationPlan{}, false, err
			}
		}
	}

	// If nothing positive was requested at all, return an empty accelerated plan.
	if len(posCommits) == 0 && len(resolvedRoots.posNonCommits) == 0 {
		return revision.ObjectAccelerationPlan{
			PathsAvailable: false,
			UniqueIDs:      true,
			Run: func(ctx context.Context, _ func(revision.ObjectWalkEntry) error) (revision.ObjectAccelerationReport, error) {
				if err := ctx.Err(); err != nil {
					return revision.ObjectAccelerationReport{}, err
				}
				return revision.ObjectAccelerationReport{}, nil
			},
		}, true, nil
	}

	// 5. Evaluate negative (excluded) and positive object closures.
	engine := newBitmapWalkEngine(fam, req.Objects, !a.opts.DisablePseudoMerge)
	skipPosCommitTrees := filterSkipsAllCommitTrees(req.Options.Filter)
	hasPosTreeOrBlobRoots := false
	for _, item := range resolvedRoots.posNonCommits {
		if item.kind == object.KindTree || item.kind == object.KindBlob {
			hasPosTreeOrBlobRoots = true
			break
		}
	}

	negTreeMode := fillTreesFull
	if skipPosCommitTrees && !hasPosTreeOrBlobRoots {
		negTreeMode = fillTreesSkipAll
	}
	posTreeMode := fillTreesFull
	if skipPosCommitTrees {
		if req.Options.FilterProvidedObjects {
			posTreeMode = fillTreesSkipAll
		} else {
			posTreeMode = fillTreesExplicitShallowOnly
		}
	}

	var negState *reachabilityState
	hasNegativeInputs := len(resolvedRoots.negCommits) > 0 || len(resolvedRoots.negNonCommits) > 0
	if hasNegativeInputs {
		if a.opts.BoundaryTraversal && req.Options.Exclusion == revision.ExclusionPlain {
			negState, err = engine.computeBoundaryNegative(ctx, req, resolvedRoots, negTreeMode)
			if err != nil {
				return revision.ObjectAccelerationPlan{}, false, err
			}
		} else {
			negState, err = engine.computeFullSide(ctx, resolvedRoots.negCommits, resolvedRoots.negNonCommits, nil, negTreeMode)
			if err != nil {
				return revision.ObjectAccelerationPlan{}, false, err
			}
		}
	} else {
		negState = newReachabilityState(int(fam.space.TotalCount()))
	}

	posState, err := engine.computeFullSide(ctx, posCommits, resolvedRoots.posNonCommits, negState, posTreeMode)
	if err != nil {
		return revision.ObjectAccelerationPlan{}, false, err
	}

	// Subtract excluded objects from positive objects.
	posState.bits.AndNot(negState.bits)
	for id := range posState.ext {
		if negState.contains(fam.space, id) {
			delete(posState.ext, id)
		}
	}

	// 6. When post-walk SelectedCommits are supplied, verify commit-set agreement.
	if !preWalk {
		selectedCommitSet := make(map[object.ID]struct{}, len(req.SelectedCommits))
		for _, c := range req.SelectedCommits {
			cid := c.ID()
			selectedCommitSet[cid] = struct{}{}
			if !posState.contains(fam.space, cid) {
				return a.handleDamage(cid, fam.Location(), fmt.Sprintf("selected commit %s missing from computed bitmap reachability set", cid))
			}
		}
		if badCommit, mismatch := findUnexpectedCommitBit(fam, posState, selectedCommitSet); mismatch {
			return a.handleDamage(badCommit, fam.Location(), fmt.Sprintf("unexpected commit %s present in computed bitmap reachability set", badCommit))
		}
	}

	if inventoryBound && !filterReadsBlobSize(req.Options.Filter) {
		if vErr := prevalidateUncoveredAndExtObjects(ctx, fam, req, posState, resolvedRoots); vErr != nil {
			return revision.ObjectAccelerationPlan{}, false, vErr
		}
		return revision.ObjectAccelerationPlan{
			PathsAvailable: false,
			UniqueIDs:      true,
			Run: func(ctx context.Context, emit func(revision.ObjectWalkEntry) error) (revision.ObjectAccelerationReport, error) {
				if !fam.isInventoryBoundForReader(authRoot) {
					entries, damagedID, damageDetail, mErr := materializeFilteredEntries(
						ctx,
						fam,
						req,
						posState,
						resolvedRoots,
						preWalk,
						false,
					)
					if mErr != nil {
						return revision.ObjectAccelerationReport{}, mErr
					}
					if damageDetail != "" {
						if a.opts.Damage == DamageError {
							return revision.ObjectAccelerationReport{}, &object.CorruptError{
								ID:       damagedID,
								Location: fam.Location(),
								Detail:   damageDetail,
							}
						}
						fbOpts := req.Options
						fbOpts.Accelerator = revision.ObjectReachabilityAcceleratorFunc(func(
							context.Context,
							revision.ObjectAccelerationRequest,
						) (revision.ObjectAccelerationPlan, bool, error) {
							return revision.ObjectAccelerationPlan{}, false, nil
						})
						fbCommits := req.Commits
						if len(fbCommits.Starts) == 0 && fbCommits.Symmetric == nil && len(req.SelectedCommits) > 0 {
							fbCommits.Starts = req.SelectedCommits
							fbCommits.Options.NoWalk = revision.NoWalkUnsorted
						}
						wRep, wErr := revision.WalkObjects(ctx, req.Objects, revision.ObjectWalkDefinition{
							Commits: fbCommits,
							Roots:   req.ExplicitRoots,
							Options: fbOpts,
						}, emit)
						if wErr != nil {
							return revision.ObjectAccelerationReport{}, wErr
						}
						return revision.ObjectAccelerationReport{
							PromisedLeaves: wRep.PromisedLeaves,
							Omitted:        wRep.Omitted,
							MissingObjects: wRep.MissingObjects,
						}, nil
					}
					for _, entry := range entries {
						if err := ctx.Err(); err != nil {
							return revision.ObjectAccelerationReport{}, err
						}
						if err := emit(entry); err != nil {
							return revision.ObjectAccelerationReport{}, err
						}
					}
					return revision.ObjectAccelerationReport{}, nil
				}
				if err := streamInventoryBoundEntries(ctx, fam, req, posState, resolvedRoots, preWalk, emit); err != nil {
					return revision.ObjectAccelerationReport{}, err
				}
				return revision.ObjectAccelerationReport{}, nil
			},
		}, true, nil
	}

	// 7. Apply bitmap-applicable filters and verify store membership (Has) on every
	// surviving bitmapped object before committing to emit.
	entries, damagedID, damageDetail, err := materializeFilteredEntries(
		ctx,
		fam,
		req,
		posState,
		resolvedRoots,
		preWalk,
		inventoryBound,
	)
	if err != nil {
		return revision.ObjectAccelerationPlan{}, false, err
	}
	if damageDetail != "" {
		return a.handleDamage(damagedID, fam.Location(), damageDetail)
	}

	return revision.ObjectAccelerationPlan{
		PathsAvailable: false,
		UniqueIDs:      true,
		Run: func(ctx context.Context, emit func(revision.ObjectWalkEntry) error) (revision.ObjectAccelerationReport, error) {
			for _, entry := range entries {
				if err := ctx.Err(); err != nil {
					return revision.ObjectAccelerationReport{}, err
				}
				if err := emit(entry); err != nil {
					return revision.ObjectAccelerationReport{}, err
				}
			}
			return revision.ObjectAccelerationReport{}, nil
		},
	}, true, nil
}

// ComputeReachability evaluates bitmap-backed object reachability for req,
// returning the surviving [WordSet] in Family's [PositionSpace] and any
// reachable [UncoveredObject] entries outside Family's bitmapped closure without
// materializing a flat object-walk slice.
func (a *Accelerator) ComputeReachability(
	ctx context.Context,
	req ReachabilityRequest,
) (ReachabilityResult, bool, error) {
	if ctx == nil {
		panic("bitmap: nil context.Context is misuse")
	}
	var accelFmt object.Format
	if a != nil {
		accelFmt = a.format
	}
	resolvedFmt, err := validateReachabilityRequest(req, accelFmt)
	if err != nil {
		return ReachabilityResult{}, false, err
	}
	if err := ctx.Err(); err != nil {
		return ReachabilityResult{}, false, err
	}
	if a == nil || a.src == nil || !isFilterBitmapEligible(req.Filter) {
		return ReachabilityResult{}, false, nil
	}

	walkReq := revision.ObjectAccelerationRequest{
		Objects: req.Objects,
		Format:  resolvedFmt,
		Commits: revision.WalkDefinition{
			Starts:   req.Starts,
			Excludes: req.Excludes,
		},
		ExplicitRoots: req.ExplicitRoots,
		Options: revision.ObjectWalkOptions{
			Filter:                req.Filter,
			FilterProvidedObjects: req.FilterProvidedObjects,
			Exclusion:             revision.ExclusionPlain,
			PathMode:              revision.ObjectPathsNone,
		},
	}

	hasPromisor, err := hasAnyPromisorCapability(ctx, walkReq.Objects, 0)
	if err != nil {
		return ReachabilityResult{}, false, err
	}
	if hasPromisor {
		return ReachabilityResult{}, false, nil
	}
	authRoot, hasActiveOverlay, err := inspectProvenanceRoot(ctx, walkReq.Format, walkReq.Objects)
	if err != nil {
		return ReachabilityResult{}, false, err
	}
	if hasActiveOverlay {
		return ReachabilityResult{}, false, nil
	}
	provenanceOK, err := verifyRequestObjectProvenance(ctx, walkReq, authRoot)
	if err != nil {
		return ReachabilityResult{}, false, err
	}
	if !provenanceOK {
		return ReachabilityResult{}, false, nil
	}

	fam, err := a.src.BitmapFamily(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return ReachabilityResult{}, false, err
		}
		var corrErr *object.CorruptError
		if errors.As(err, &corrErr) {
			if a.opts.Damage == DamageFallback {
				return ReachabilityResult{}, false, nil
			}
			return ReachabilityResult{}, false, corrErr
		}
		return ReachabilityResult{}, false, err
	}
	if fam == nil || len(fam.layers) == 0 {
		return ReachabilityResult{}, false, nil
	}
	if walkReq.Format.Valid() && fam.Format() != walkReq.Format {
		return ReachabilityResult{}, false, &object.FormatMismatchError{
			Expected: walkReq.Format,
			Actual:   fam.Format(),
		}
	}
	if a.format.Valid() && fam.Format() != a.format {
		return ReachabilityResult{}, false, &object.FormatMismatchError{
			Expected: a.format,
			Actual:   fam.Format(),
		}
	}

	if a.opts.Trust == TrustVerified && !fam.isVerifiedForReader(authRoot) {
		findings, vErr := verifyFamilyAgainstAuthoritative(ctx, fam, walkReq.Objects, true)
		if vErr != nil {
			return ReachabilityResult{}, false, vErr
		}
		if len(findings) > 0 {
			if a.opts.Damage == DamageFallback {
				return ReachabilityResult{}, false, nil
			}
			return ReachabilityResult{}, false, &object.CorruptError{
				ID:       findings[0].CommitID,
				Location: fam.Location(),
				Detail:   findings[0].Detail,
			}
		}
	}

	inventoryBound := a.opts.Trust == TrustNativeChecksum && fam.isInventoryBoundForReader(authRoot)

	resolvedRoots, err := prepareWalkRoots(ctx, walkReq)
	if err != nil {
		return ReachabilityResult{}, false, err
	}
	for _, tc := range resolvedRoots.posCommits {
		if err := verifySuppliedCommitTip(ctx, walkReq.Objects, fam, inventoryBound, tc); err != nil {
			return ReachabilityResult{}, false, err
		}
	}
	for _, tc := range resolvedRoots.negCommits {
		if err := verifySuppliedCommitTip(ctx, walkReq.Objects, fam, inventoryBound, tc); err != nil {
			return ReachabilityResult{}, false, err
		}
	}

	if len(resolvedRoots.posCommits) == 0 && len(resolvedRoots.posNonCommits) == 0 {
		return ReachabilityResult{
			Family: fam,
			Bits:   NewWordSet(int(fam.space.TotalCount())),
		}, true, nil
	}

	engine := newBitmapWalkEngine(fam, walkReq.Objects, !a.opts.DisablePseudoMerge)
	skipPosCommitTrees := filterSkipsAllCommitTrees(req.Filter)
	hasPosTreeOrBlobRoots := false
	for _, item := range resolvedRoots.posNonCommits {
		if item.kind == object.KindTree || item.kind == object.KindBlob {
			hasPosTreeOrBlobRoots = true
			break
		}
	}
	negTreeMode := fillTreesFull
	if skipPosCommitTrees && !hasPosTreeOrBlobRoots {
		negTreeMode = fillTreesSkipAll
	}
	posTreeMode := fillTreesFull
	if skipPosCommitTrees {
		if req.FilterProvidedObjects {
			posTreeMode = fillTreesSkipAll
		} else {
			posTreeMode = fillTreesExplicitShallowOnly
		}
	}

	var negState *reachabilityState
	if len(resolvedRoots.negCommits) > 0 || len(resolvedRoots.negNonCommits) > 0 {
		if a.opts.BoundaryTraversal {
			negState, err = engine.computeBoundaryNegative(ctx, walkReq, resolvedRoots, negTreeMode)
		} else {
			negState, err = engine.computeFullSide(ctx, resolvedRoots.negCommits, resolvedRoots.negNonCommits, nil, negTreeMode)
		}
		if err != nil {
			return ReachabilityResult{}, false, err
		}
	} else {
		negState = newReachabilityState(int(fam.space.TotalCount()))
	}

	posState, err := engine.computeFullSide(ctx, resolvedRoots.posCommits, resolvedRoots.posNonCommits, negState, posTreeMode)
	if err != nil {
		return ReachabilityResult{}, false, err
	}
	posState.bits.AndNot(negState.bits)
	for id := range posState.ext {
		if negState.contains(fam.space, id) {
			delete(posState.ext, id)
		}
	}

	uncovered, damagedID, damageDetail, err := filterReachabilityStateInPlace(
		ctx,
		fam,
		walkReq,
		posState,
		resolvedRoots,
		inventoryBound,
	)
	if err != nil {
		return ReachabilityResult{}, false, err
	}
	if damageDetail != "" {
		if a.opts.Damage == DamageFallback {
			return ReachabilityResult{}, false, nil
		}
		return ReachabilityResult{}, false, &object.CorruptError{
			ID:       damagedID,
			Location: fam.Location(),
			Detail:   damageDetail,
		}
	}
	return ReachabilityResult{
		Family:    fam,
		Bits:      posState.bits,
		Uncovered: uncovered,
	}, true, nil
}

func (a *Accelerator) handleDamage(
	id object.ID,
	location string,
	detail string,
) (revision.ObjectAccelerationPlan, bool, error) {
	if a.opts.Damage == DamageFallback {
		return revision.ObjectAccelerationPlan{}, false, nil
	}
	return revision.ObjectAccelerationPlan{}, false, &object.CorruptError{
		ID:       id,
		Location: location,
		Detail:   detail,
	}
}

func isRequestBitmapEligible(req revision.ObjectAccelerationRequest) bool {
	if req.Options.PathMode == revision.ObjectPathsRequired {
		return false
	}
	if req.Shallow || len(req.PromisedCuts) > 0 || len(req.MissingCommitCuts) > 0 {
		return false
	}
	if req.Options.MissingPolicy != revision.MissingFail {
		return false
	}
	if req.Options.MaxTreeDepth.IsSet() {
		return false
	}
	if req.Options.Exclusion == revision.ExclusionSparse {
		return false
	}
	if !isFilterBitmapEligible(req.Options.Filter) {
		return false
	}
	if req.Options.ReportOmitted && filterCanRecordOmissions(req.Options.Filter) {
		return false
	}

	wOpts := req.Commits.Options
	if req.Commits.Reflog != nil || wOpts.NoWalk != revision.NoWalkNone {
		return false
	}
	if wOpts.FirstParent ||
		wOpts.MinTime.IsSet() ||
		wOpts.MaxTime.IsSet() ||
		wOpts.Skip > 0 ||
		wOpts.MaxCount.IsSet() ||
		wOpts.OldestCount.IsSet() ||
		wOpts.MaximalOnly ||
		wOpts.MinParents > 0 ||
		wOpts.MaxParents.IsSet() ||
		wOpts.SideFilter != revision.SideFilterNone ||
		wOpts.PatchEquivalence != revision.PatchEquivNone ||
		wOpts.MessageFilter != nil ||
		hasCommitPredicate(wOpts.Predicate) ||
		wOpts.PathSelector != nil ||
		wOpts.Simplification != revision.SimplifyDefault ||
		wOpts.Sparse ||
		wOpts.RemoveEmpty ||
		len(wOpts.DecorationIDs) > 0 ||
		wOpts.Follow != nil ||
		wOpts.AncestryPath {
		return false
	}
	return true
}

func hasCommitPredicate(p revision.SelectionPredicate) bool {
	if p == nil {
		return false
	}
	if fn, ok := p.(revision.SelectionPredicateFunc); ok && fn == nil {
		return false
	}
	return true
}

func isFilterBitmapEligible(f revision.ObjectFilter) bool {
	switch f.Kind() {
	case revision.FilterKindNone,
		revision.FilterKindBlobNone,
		revision.FilterKindBlobLimit,
		revision.FilterKindObjectType:
		return true
	case revision.FilterKindTreeDepth:
		depth, ok := f.TreeDepth()
		return ok && depth == 0
	case revision.FilterKindCombine:
		subs := f.Subfilters()
		if len(subs) == 0 {
			return false
		}
		for _, sub := range subs {
			if !isFilterBitmapEligible(sub) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func filterCanRecordOmissions(f revision.ObjectFilter) bool {
	switch f.Kind() {
	case revision.FilterKindNone, revision.FilterKindObjectType:
		return false
	case revision.FilterKindCombine:
		for _, sub := range f.Subfilters() {
			if filterCanRecordOmissions(sub) {
				return true
			}
		}
		return false
	default:
		return true
	}
}

func filterSkipsAllCommitTrees(f revision.ObjectFilter) bool {
	switch f.Kind() {
	case revision.FilterKindObjectType:
		wantKind, _ := f.ObjectType()
		return wantKind == object.KindCommit || wantKind == object.KindTag
	case revision.FilterKindTreeDepth:
		depth, ok := f.TreeDepth()
		return ok && depth == 0
	case revision.FilterKindCombine:
		for _, sub := range f.Subfilters() {
			if filterSkipsAllCommitTrees(sub) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func filterExcludesAllOfKind(f revision.ObjectFilter, kind object.Kind) bool {
	switch f.Kind() {
	case revision.FilterKindNone:
		return false
	case revision.FilterKindBlobNone:
		return kind == object.KindBlob
	case revision.FilterKindBlobLimit:
		limit, _ := f.BlobLimit()
		return limit <= 0 && kind == object.KindBlob
	case revision.FilterKindTreeDepth:
		depth, ok := f.TreeDepth()
		return ok && depth == 0 && (kind == object.KindTree || kind == object.KindBlob)
	case revision.FilterKindObjectType:
		wantKind, _ := f.ObjectType()
		return kind != wantKind
	case revision.FilterKindCombine:
		for _, sub := range f.Subfilters() {
			if filterExcludesAllOfKind(sub, kind) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func filterReadsBlobSize(f revision.ObjectFilter) bool {
	switch f.Kind() {
	case revision.FilterKindBlobLimit:
		limit, _ := f.BlobLimit()
		return limit > 0
	case revision.FilterKindCombine:
		for _, sub := range f.Subfilters() {
			if filterReadsBlobSize(sub) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func verifySuppliedCommitTip(ctx context.Context, objs object.Reader, fam *Family, inventoryBound bool, c object.Commit) error {
	if c == nil {
		return &object.InvalidLookupArgumentError{}
	}
	id := c.ID()
	if inventoryBound && fam != nil {
		if fam.commitBitmapView(id) != nil {
			return nil
		}
		if bit, ok := fam.space.BitPosition(id); ok && fam.hasTypeBit(object.KindCommit, bit) {
			return nil
		}
	}
	loaded, err := objs.Object(ctx, id)
	if err != nil {
		return object.AttachSourceErrorID(id, err)
	}
	if loaded.Kind() != object.KindCommit {
		return &object.UnexpectedObjectTypeError{
			ID:       id,
			Expected: object.KindCommit,
			Actual:   loaded.Kind(),
		}
	}
	return nil
}

func verifyRequestObjectProvenance(
	ctx context.Context,
	req revision.ObjectAccelerationRequest,
	authRoot object.Reader,
) (bool, error) {
	checkObj := func(obj object.Object) (bool, error) {
		if obj == nil {
			return true, nil
		}
		br := object.BoundReader(obj)
		if br != nil && !sameComparableReader(br, req.Objects) {
			hasProm, err := hasAnyPromisorCapability(ctx, br, 0)
			if err != nil {
				return false, err
			}
			if hasProm {
				return false, nil
			}
			brRoot, brOverlay, err := inspectProvenanceRoot(ctx, req.Format, br)
			if err != nil {
				return false, err
			}
			if brOverlay || !sameComparableReader(brRoot, authRoot) {
				return false, nil
			}
		}
		if br == nil || object.HasInMemoryPayload(obj) {
			loaded, oErr := req.Objects.Object(ctx, obj.ID())
			if oErr != nil {
				if errors.Is(oErr, context.Canceled) || errors.Is(oErr, context.DeadlineExceeded) {
					return false, oErr
				}
				if errors.Is(oErr, object.ErrNotFound) || errors.Is(oErr, promisor.ErrPromised) {
					return false, nil
				}
				return false, object.AttachSourceErrorID(obj.ID(), oErr)
			}
			if loaded.Kind() != obj.Kind() {
				return false, nil
			}
		}
		return true, nil
	}

	for _, c := range req.SelectedCommits {
		if ok, err := checkObj(c); err != nil || !ok {
			return ok, err
		}
	}
	for _, c := range req.Commits.Starts {
		if ok, err := checkObj(c); err != nil || !ok {
			return ok, err
		}
	}
	for _, c := range req.Commits.Excludes {
		if ok, err := checkObj(c); err != nil || !ok {
			return ok, err
		}
	}
	if req.Commits.Symmetric != nil {
		if ok, err := checkObj(req.Commits.Symmetric.Left); err != nil || !ok {
			return ok, err
		}
		if ok, err := checkObj(req.Commits.Symmetric.Right); err != nil || !ok {
			return ok, err
		}
	}
	for _, r := range req.ExplicitRoots {
		if obj, hasObj := r.Object(); hasObj {
			if ok, err := checkObj(obj); err != nil || !ok {
				return ok, err
			}
		}
	}
	return true, nil
}

func canonicalCycle(loop []object.ID) []object.ID {
	return revision.CanonicalCycle(loop)
}

func hasAnyPromisorCapability(ctx context.Context, cur any, depth int) (bool, error) {
	if cur == nil || depth > maxReaderChainHops {
		return false, nil
	}
	if reader, ok := cur.(object.Reader); ok {
		return promisor.HasActivePromisor(ctx, reader)
	}
	if _, ok := object.UnwrapAs[promisor.Checker](cur); ok {
		return true, nil
	}
	if _, ok := object.UnwrapAs[promisor.Source](cur); ok {
		return true, nil
	}
	if cmp, ok := cur.(object.ContextMemberReaderProvider); ok {
		members, err := cmp.MemberReadersContext(promisor.WithoutFetch(ctx))
		if err != nil {
			return false, err
		}
		for _, m := range members {
			found, mErr := hasAnyPromisorCapability(ctx, m, depth+1)
			if mErr != nil || found {
				return found, mErr
			}
		}
	}
	if mp, ok := cur.(object.MemberReaderProvider); ok {
		for _, m := range mp.MemberReaders() {
			found, mErr := hasAnyPromisorCapability(ctx, m, depth+1)
			if mErr != nil || found {
				return found, mErr
			}
		}
	}
	return false, nil
}

type nonCommitItem struct {
	id   object.ID
	kind object.Kind
}

type preparedWalkRoots struct {
	posCommits     []object.Commit
	negCommits     []object.Commit
	posNonCommits  []nonCommitItem
	negNonCommits  []nonCommitItem
	userGivenIDs   map[object.ID]bool
	userGivenKinds map[object.Kind]bool
}

func prepareWalkRoots(ctx context.Context, req revision.ObjectAccelerationRequest) (preparedWalkRoots, error) {
	var out preparedWalkRoots
	out.userGivenIDs = make(map[object.ID]bool)
	out.userGivenKinds = make(map[object.Kind]bool, 4)

	markUserGiven := func(id object.ID, kind object.Kind) {
		out.userGivenIDs[id] = true
		out.userGivenKinds[kind] = true
	}

	seenPosCommit := make(map[object.ID]bool, len(req.Commits.Starts)+2)
	addPosCommit := func(c object.Commit) {
		if c == nil || seenPosCommit[c.ID()] {
			return
		}
		seenPosCommit[c.ID()] = true
		out.posCommits = append(out.posCommits, c)
	}

	for _, c := range req.Commits.Starts {
		addPosCommit(c)
		if !req.Options.FilterProvidedObjects {
			markUserGiven(c.ID(), object.KindCommit)
		}
	}
	if req.Commits.Symmetric != nil {
		addPosCommit(req.Commits.Symmetric.Left)
		addPosCommit(req.Commits.Symmetric.Right)
		if !req.Options.FilterProvidedObjects {
			markUserGiven(req.Commits.Symmetric.Left.ID(), object.KindCommit)
			markUserGiven(req.Commits.Symmetric.Right.ID(), object.KindCommit)
		}
	}

	seenNegCommit := make(map[object.ID]bool, len(req.Commits.Excludes)+4)
	for _, c := range req.Commits.Excludes {
		if !seenNegCommit[c.ID()] {
			seenNegCommit[c.ID()] = true
			out.negCommits = append(out.negCommits, c)
		}
	}

	if req.Commits.Symmetric != nil {
		mbRes, err := revision.UnorderedMergeBases(ctx, req.Commits.Symmetric.Left, req.Commits.Symmetric.Right)
		if err != nil {
			return preparedWalkRoots{}, err
		}
		for _, b := range mbRes.Bases {
			if !seenNegCommit[b.ID()] {
				seenNegCommit[b.ID()] = true
				out.negCommits = append(out.negCommits, b)
			}
		}
	}

	objs := req.Objects
	for _, r := range req.ExplicitRoots {
		if err := ctx.Err(); err != nil {
			return preparedWalkRoots{}, err
		}
		obj, hasDirectObj := r.Object()
		if !hasDirectObj {
			if expKind, hasExp := r.ExpectedKind(); !r.Excluded() && hasExp && (expKind == object.KindTree || expKind == object.KindBlob) {
				if !req.Options.FilterProvidedObjects {
					markUserGiven(r.ID(), expKind)
				}
				out.posNonCommits = append(out.posNonCommits, nonCommitItem{
					id:   r.ID(),
					kind: expKind,
				})
				continue
			}
			loaded, err := objs.Object(ctx, r.ID())
			if err != nil {
				return preparedWalkRoots{}, object.AttachSourceErrorID(r.ID(), err)
			}
			if expKind, hasExp := r.ExpectedKind(); hasExp && loaded.Kind() != expKind {
				return preparedWalkRoots{}, &object.UnexpectedObjectTypeError{
					ID:       r.ID(),
					Expected: expKind,
					Actual:   loaded.Kind(),
				}
			}
			obj = loaded
		} else {
			obj = object.BindReader(obj, objs)
		}

		var peelChain []object.ID
		var peelIndex map[object.ID]int
		for obj.Kind() == object.KindTag {
			if err := ctx.Err(); err != nil {
				return preparedWalkRoots{}, err
			}
			tid := obj.ID()
			if peelIndex == nil {
				peelIndex = make(map[object.ID]int, 4)
			}
			if prevIdx, seen := peelIndex[tid]; seen {
				return preparedWalkRoots{}, &revision.GraphCycleError{
					Cycle: canonicalCycle(peelChain[prevIdx:]),
				}
			}
			peelIndex[tid] = len(peelChain)
			peelChain = append(peelChain, tid)

			if r.Excluded() {
				out.negNonCommits = append(out.negNonCommits, nonCommitItem{id: tid, kind: object.KindTag})
			} else {
				if !req.Options.FilterProvidedObjects {
					markUserGiven(tid, object.KindTag)
				}
				out.posNonCommits = append(out.posNonCommits, nonCommitItem{id: tid, kind: object.KindTag})
			}
			tagObj := obj.(object.Tag)
			target, tErr := tagObj.Target(ctx)
			if tErr != nil {
				return preparedWalkRoots{}, object.AttachSourceErrorID(tid, tErr)
			}
			if !r.Excluded() && (target.Kind() == object.KindTree || target.Kind() == object.KindBlob) {
				if !req.Options.FilterProvidedObjects {
					markUserGiven(target.ID(), target.Kind())
				}
				out.posNonCommits = append(out.posNonCommits, nonCommitItem{
					id:   target.ID(),
					kind: target.Kind(),
				})
				obj = nil
				break
			}
			nextObj, nErr := objs.Object(ctx, target.ID())
			if nErr != nil {
				return preparedWalkRoots{}, object.AttachSourceErrorID(target.ID(), nErr)
			}
			if nextObj.Kind() != target.Kind() {
				return preparedWalkRoots{}, &object.UnexpectedObjectTypeError{
					ID:       target.ID(),
					Expected: target.Kind(),
					Actual:   nextObj.Kind(),
				}
			}
			obj = object.BindReader(nextObj, objs)
		}
		if obj == nil {
			continue
		}

		switch obj.Kind() {
		case object.KindCommit:
			c := obj.(object.Commit)
			if r.Excluded() {
				if !seenNegCommit[c.ID()] {
					seenNegCommit[c.ID()] = true
					out.negCommits = append(out.negCommits, c)
				}
			} else {
				addPosCommit(c)
				if !req.Options.FilterProvidedObjects {
					markUserGiven(c.ID(), object.KindCommit)
				}
			}
		case object.KindTree:
			if r.Excluded() {
				out.negNonCommits = append(out.negNonCommits, nonCommitItem{id: obj.ID(), kind: object.KindTree})
			} else {
				if !req.Options.FilterProvidedObjects {
					markUserGiven(obj.ID(), object.KindTree)
				}
				out.posNonCommits = append(out.posNonCommits, nonCommitItem{id: obj.ID(), kind: object.KindTree})
			}
		case object.KindBlob:
			if r.Excluded() {
				out.negNonCommits = append(out.negNonCommits, nonCommitItem{id: obj.ID(), kind: object.KindBlob})
			} else {
				if !req.Options.FilterProvidedObjects {
					markUserGiven(obj.ID(), object.KindBlob)
				}
				out.posNonCommits = append(out.posNonCommits, nonCommitItem{id: obj.ID(), kind: object.KindBlob})
			}
		}
	}

	return out, nil
}

type reachabilityState struct {
	bits           *WordSet
	uncoveredBlobs map[object.ID]bool
	ext            map[object.ID]object.Kind
	extOrder       []object.ID
}

func newReachabilityState(bitCapacity int) *reachabilityState {
	return &reachabilityState{
		bits:           NewWordSet(bitCapacity),
		uncoveredBlobs: make(map[object.ID]bool),
		ext:            make(map[object.ID]object.Kind),
	}
}

func (s *reachabilityState) contains(space *PositionSpace, id object.ID) bool {
	if s == nil {
		return false
	}
	if bit, ok := space.BitPosition(id); ok && s.bits.Get(bit) {
		return true
	}
	_, ok := s.ext[id]
	return ok
}

func (s *reachabilityState) containsKind(fam *Family, id object.ID, kind object.Kind) bool {
	if s == nil {
		return false
	}
	if bit, ok := fam.space.BitPosition(id); ok && s.bits.Get(bit) && fam.hasTypeBit(kind, bit) {
		return true
	}
	gotKind, ok := s.ext[id]
	return ok && gotKind == kind
}

func (s *reachabilityState) addObject(fam *Family, id object.ID, kind object.Kind) {
	if bit, ok := fam.space.BitPosition(id); ok && fam.hasTypeBit(kind, bit) {
		if kind == object.KindBlob && !s.bits.Get(bit) {
			s.uncoveredBlobs[id] = true
		}
		s.bits.Set(bit)
		return
	}
	if _, exists := s.ext[id]; !exists {
		s.ext[id] = kind
		s.extOrder = append(s.extOrder, id)
	}
}

type bitmapWalkEngine struct {
	fam       *Family
	objs      object.Reader
	usePseudo bool
}

func newBitmapWalkEngine(fam *Family, objs object.Reader, usePseudo bool) *bitmapWalkEngine {
	return &bitmapWalkEngine{
		fam:       fam,
		objs:      objs,
		usePseudo: usePseudo,
	}
}

func (e *bitmapWalkEngine) newSatisfiedTable() [][]bool {
	if !e.usePseudo {
		return nil
	}
	tbl := make([][]bool, len(e.fam.layers))
	anyPM := false
	for i, lf := range e.fam.layers {
		if len(lf.pseudoMerges) > 0 {
			tbl[i] = make([]bool, len(lf.pseudoMerges))
			anyPM = true
		}
	}
	if !anyPM {
		return nil
	}
	return tbl
}

// cascadePseudoMerges unions every unsatisfied pseudo-merge whose member-commit
// bitmap is a subset of state.bits until fixed point.
func (e *bitmapWalkEngine) cascadePseudoMerges(state *reachabilityState, satisfied [][]bool) int {
	if satisfied == nil {
		return 0
	}
	totalApplied := 0
	for {
		applied := 0
		for lIdx, lf := range e.fam.layers {
			satLayer := satisfied[lIdx]
			if satLayer == nil {
				continue
			}
			for pIdx, pm := range lf.pseudoMerges {
				if satLayer[pIdx] {
					continue
				}
				if IsEWAHSubset(pm.Commits, state.bits) {
					satLayer[pIdx] = true
					state.bits.OrEWAH(pm.Objects)
					applied++
				}
			}
		}
		totalApplied += applied
		if applied == 0 {
			break
		}
	}
	return totalApplied
}

// applyPseudoMergesForCommit checks candidate pseudo-merges containing commitBit
// and, if any become satisfied, cascades to fixed point.
func (e *bitmapWalkEngine) applyPseudoMergesForCommit(
	state *reachabilityState,
	satisfied [][]bool,
	commitBit uint32,
) int {
	if satisfied == nil {
		return 0
	}
	triggered := 0
	for lIdx, lf := range e.fam.layers {
		satLayer := satisfied[lIdx]
		if satLayer == nil || lf.pseudoPairsByBit == nil {
			continue
		}
		for _, pIdx := range lf.pseudoPairsByBit[commitBit] {
			if satLayer[pIdx] {
				continue
			}
			pm := lf.pseudoMerges[pIdx]
			if IsEWAHSubset(pm.Commits, state.bits) {
				satLayer[pIdx] = true
				state.bits.OrEWAH(pm.Objects)
				triggered++
			}
		}
	}
	if triggered > 0 {
		triggered += e.cascadePseudoMerges(state, satisfied)
	}
	return triggered
}

type fillTreeMode uint8

const (
	fillTreesFull fillTreeMode = iota
	fillTreesExplicitShallowOnly
	fillTreesSkipAll
)

func (e *bitmapWalkEngine) computeFullSide(
	ctx context.Context,
	commits []object.Commit,
	nonCommits []nonCommitItem,
	seen *reachabilityState,
	treeMode fillTreeMode,
) (*reachabilityState, error) {
	space := e.fam.space
	state := newReachabilityState(int(space.TotalCount()))
	satisfied := e.newSatisfiedTable()

	// Seed pseudo-merge cascade from supplied commit roots inside target space.
	if satisfied != nil && len(commits) > 0 {
		seed := NewWordSet(int(space.TotalCount()))
		anyBit := false
		for _, c := range commits {
			if bit, ok := space.BitPosition(c.ID()); ok {
				seed.Set(bit)
				anyBit = true
			}
		}
		if anyBit {
			for lIdx, lf := range e.fam.layers {
				satLayer := satisfied[lIdx]
				if satLayer == nil {
					continue
				}
				for pIdx, pm := range lf.pseudoMerges {
					if IsEWAHSubset(pm.Commits, seed) {
						satLayer[pIdx] = true
						state.bits.OrEWAH(pm.Objects)
					}
				}
			}
			e.cascadePseudoMerges(state, satisfied)
		}
	}

	var unmappedCommits []object.Commit
	addedOrdinary := false
	for _, c := range commits {
		cid := c.ID()
		if seen.contains(space, cid) || state.contains(space, cid) {
			continue
		}
		if bm := e.fam.commitBitmapView(cid); bm != nil {
			state.bits.OrEWAH(bm)
			addedOrdinary = true
			continue
		}
		unmappedCommits = append(unmappedCommits, c)
	}

	if addedOrdinary {
		e.cascadePseudoMerges(state, satisfied)
	}

	var fillCommits []object.Commit
	for _, c := range unmappedCommits {
		if !seen.contains(space, c.ID()) && !state.contains(space, c.ID()) {
			fillCommits = append(fillCommits, c)
		}
	}

	var fillNonCommits []nonCommitItem
	for _, item := range nonCommits {
		if !seen.contains(space, item.id) && !state.containsKind(e.fam, item.id, item.kind) {
			fillNonCommits = append(fillNonCommits, item)
		}
	}

	if len(fillCommits) > 0 || len(fillNonCommits) > 0 {
		if err := e.fillInReachability(ctx, state, seen, satisfied, fillCommits, fillNonCommits, treeMode); err != nil {
			return nil, err
		}
	}
	return state, nil
}

func (e *bitmapWalkEngine) computeBoundaryNegative(
	ctx context.Context,
	req revision.ObjectAccelerationRequest,
	roots preparedWalkRoots,
	treeMode fillTreeMode,
) (*reachabilityState, error) {
	space := e.fam.space
	state := newReachabilityState(int(space.TotalCount()))
	satisfied := e.newSatisfiedTable()

	if satisfied != nil && len(roots.negCommits) > 0 {
		seed := NewWordSet(int(space.TotalCount()))
		anyBit := false
		for _, c := range roots.negCommits {
			if bit, ok := space.BitPosition(c.ID()); ok {
				seed.Set(bit)
				anyBit = true
			}
		}
		if anyBit {
			for lIdx, lf := range e.fam.layers {
				satLayer := satisfied[lIdx]
				if satLayer == nil {
					continue
				}
				for pIdx, pm := range lf.pseudoMerges {
					if IsEWAHSubset(pm.Commits, seed) {
						satLayer[pIdx] = true
						state.bits.OrEWAH(pm.Objects)
					}
				}
			}
			e.cascadePseudoMerges(state, satisfied)
		}
	}

	anyMissingCommit := false
	addedOrdinary := false
	for _, c := range roots.negCommits {
		cid := c.ID()
		if state.contains(space, cid) {
			continue
		}
		if bm := e.fam.commitBitmapView(cid); bm != nil {
			state.bits.OrEWAH(bm)
			addedOrdinary = true
			continue
		}
		anyMissingCommit = true
	}
	if addedOrdinary {
		e.cascadePseudoMerges(state, satisfied)
	}

	var fillCommits []object.Commit
	if anyMissingCommit && (len(req.SelectedCommits) > 0 || len(roots.posCommits) > 0) {
		// Walk commits to the boundary, ORing in any bitmapped uninteresting
		// commits along the way and collecting uncovered boundary commits.
		bDef := revision.WalkDefinition{
			Starts:    roots.posCommits,
			Excludes:  roots.negCommits,
			Symmetric: req.Commits.Symmetric,
			Options: revision.WalkOptions{
				Boundary: true,
			},
		}
		var boundaryCommits []object.Commit
		if _, wErr := revision.Walk(ctx, bDef, func(entry revision.WalkEntry) error {
			if !entry.Boundary {
				return nil
			}
			bc := entry.Commit
			if state.contains(space, bc.ID()) {
				return nil
			}
			if bm := e.fam.commitBitmapView(bc.ID()); bm != nil {
				state.bits.OrEWAH(bm)
				return nil
			}
			boundaryCommits = append(boundaryCommits, bc)
			return nil
		}); wErr != nil {
			return nil, wErr
		}
		for _, bc := range boundaryCommits {
			if !state.contains(space, bc.ID()) {
				fillCommits = append(fillCommits, bc)
			}
		}
	}

	var fillNonCommits []nonCommitItem
	for _, item := range roots.negNonCommits {
		if !state.containsKind(e.fam, item.id, item.kind) {
			fillNonCommits = append(fillNonCommits, item)
		}
	}

	if len(fillCommits) > 0 || len(fillNonCommits) > 0 {
		if err := e.fillInReachability(ctx, state, nil, satisfied, fillCommits, fillNonCommits, treeMode); err != nil {
			return nil, err
		}
	}
	return state, nil
}

func (e *bitmapWalkEngine) fillInReachability(
	ctx context.Context,
	state *reachabilityState,
	seen *reachabilityState,
	satisfied [][]bool,
	seedCommits []object.Commit,
	seedNonCommits []nonCommitItem,
	treeMode fillTreeMode,
) error {
	space := e.fam.space
	var pendingTrees []object.ID

	// BFS over uncovered commits, substituting ordinary bitmaps and pseudo-merge
	// cascades whenever encountered, while detecting cycles among uncovered commits.
	queue := make([]object.Commit, 0, len(seedCommits))
	enqueued := make(map[object.ID]bool, len(seedCommits)*2)
	uncoveredAdj := make(map[object.ID][]object.ID)
	hasIncomingUncovered := make(map[object.ID]bool)
	for _, c := range seedCommits {
		if !enqueued[c.ID()] {
			enqueued[c.ID()] = true
			queue = append(queue, c)
		}
	}

	for head := 0; head < len(queue); head++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		cur := queue[head]
		queue[head] = nil
		cid := cur.ID()

		if seen.contains(space, cid) || state.contains(space, cid) {
			continue
		}
		if bm := e.fam.commitBitmapView(cid); bm != nil {
			state.bits.OrEWAH(bm)
			continue
		}

		cBit, inSpace := space.BitPosition(cid)
		state.addObject(e.fam, cid, object.KindCommit)
		if inSpace && e.applyPseudoMergesForCommit(state, satisfied, cBit) > 0 {
			// A pseudo-merge containing cur was satisfied and ORed in, which
			// already covers cur's root tree, blobs, and ancestor commits.
			continue
		}

		// Ensure cur is bound to e.objs so Tree/Parents succeed.
		boundCommit := object.BindReader(cur, e.objs).(object.Commit)
		if treeMode == fillTreesFull {
			tr, tErr := boundCommit.Tree(ctx)
			if tErr != nil {
				return object.AttachSourceErrorID(cid, tErr)
			}
			pendingTrees = append(pendingTrees, tr.ID())
		}

		parents, pErr := boundCommit.Parents(ctx)
		if pErr != nil {
			return object.AttachSourceErrorID(cid, pErr)
		}
		edges := make([]object.ID, 0, len(parents))
		for _, p := range parents {
			pid := p.ID()
			if pid == cid {
				return &revision.GraphCycleError{Cycle: []object.ID{cid, cid}}
			}
			edges = append(edges, pid)
			hasIncomingUncovered[pid] = true
		}
		uncoveredAdj[cid] = edges
		if hasIncomingUncovered[cid] {
			if cyc := findUncoveredCommitCycle(cid, uncoveredAdj); len(cyc) > 0 {
				return &revision.GraphCycleError{Cycle: cyc}
			}
		}
		for _, p := range parents {
			pid := p.ID()
			if enqueued[pid] || seen.contains(space, pid) || state.contains(space, pid) {
				continue
			}
			enqueued[pid] = true
			queue = append(queue, p)
		}
	}

	// Process explicit non-commit items (tags, trees, blobs).
	for _, item := range seedNonCommits {
		if err := ctx.Err(); err != nil {
			return err
		}
		if seen.contains(space, item.id) || state.containsKind(e.fam, item.id, item.kind) {
			continue
		}
		switch item.kind {
		case object.KindTag:
			state.addObject(e.fam, item.id, object.KindTag)
		case object.KindBlob:
			// Defer uncovered blob Object/Kind/Size verification until after
			// filtering keeps the blob in materializeFilteredEntries.
			state.addObject(e.fam, item.id, object.KindBlob)
		case object.KindTree:
			switch treeMode {
			case fillTreesSkipAll:
				// Filter skips both emitting and descending into explicit trees.
			case fillTreesExplicitShallowOnly:
				// FilterProvidedObjects is false while subtrees/blobs at depth >= 1
				// are skipped: validate only the explicit root tree without recursing.
				tObj, tErr := e.objs.Object(ctx, item.id)
				if tErr != nil {
					return object.AttachSourceErrorID(item.id, tErr)
				}
				if tObj.Kind() != object.KindTree {
					return &object.UnexpectedObjectTypeError{
						ID:       item.id,
						Expected: object.KindTree,
						Actual:   tObj.Kind(),
					}
				}
				if _, eErr := object.BindReader(tObj, e.objs).(object.Tree).Entries(ctx); eErr != nil {
					return object.AttachSourceErrorID(item.id, eErr)
				}
				state.addObject(e.fam, item.id, object.KindTree)
			default:
				pendingTrees = append(pendingTrees, item.id)
			}
		}
	}

	// Traverse uncovered trees and their entries, stopping immediately at any
	// subtree or blob already present in seen or state.
	var treeChain []object.ID
	treeIndex := make(map[object.ID]int)
	var walkTree func(treeID object.ID) error
	walkTree = func(treeID object.ID) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if seen.contains(space, treeID) || state.contains(space, treeID) {
			return nil
		}
		if prevIdx, inStack := treeIndex[treeID]; inStack {
			return &revision.GraphCycleError{Cycle: canonicalCycle(treeChain[prevIdx:])}
		}
		tObj, tErr := e.objs.Object(ctx, treeID)
		if tErr != nil {
			return object.AttachSourceErrorID(treeID, tErr)
		}
		if tObj.Kind() != object.KindTree {
			return &object.UnexpectedObjectTypeError{
				ID:       treeID,
				Expected: object.KindTree,
				Actual:   tObj.Kind(),
			}
		}
		entries, eErr := object.BindReader(tObj, e.objs).(object.Tree).Entries(ctx)
		if eErr != nil {
			return object.AttachSourceErrorID(treeID, eErr)
		}

		treeIndex[treeID] = len(treeChain)
		treeChain = append(treeChain, treeID)
		state.addObject(e.fam, treeID, object.KindTree)

		for _, entry := range entries {
			if entry.Mode() == object.ModeGitlink {
				continue
			}
			childID := entry.TargetID()
			if seen.contains(space, childID) || state.contains(space, childID) {
				continue
			}
			if entry.Mode() == object.ModeDir {
				if err := walkTree(childID); err != nil {
					delete(treeIndex, treeID)
					treeChain = treeChain[:len(treeChain)-1]
					return err
				}
				continue
			}
			// Defer uncovered blob Object/Kind/Size verification until after
			// filtering keeps the blob in materializeFilteredEntries.
			state.addObject(e.fam, childID, object.KindBlob)
		}

		delete(treeIndex, treeID)
		treeChain = treeChain[:len(treeChain)-1]
		return nil
	}

	for _, tid := range pendingTrees {
		if err := walkTree(tid); err != nil {
			return err
		}
	}
	return nil
}

func findUnexpectedCommitBit(
	fam *Family,
	posState *reachabilityState,
	selectedSet map[object.ID]struct{},
) (object.ID, bool) {
	space := fam.space
	words := posState.bits.words
	it := fam.TypeWordIterator(object.KindCommit)
	for wIdx := 0; wIdx < len(words); wIdx++ {
		mask, ok := it.Next()
		if !ok {
			break
		}
		word := words[wIdx] & mask
		base := uint32(wIdx * ewah.BitsInWord)
		for word != 0 {
			bit := base + uint32(bits.TrailingZeros64(word))
			cid, hasID := space.IDAtBit(bit)
			if !hasID {
				return object.ID{}, true
			}
			if _, expected := selectedSet[cid]; !expected {
				return cid, true
			}
			word &= word - 1
		}
	}
	for _, id := range posState.extOrder {
		if posState.ext[id] != object.KindCommit {
			continue
		}
		if _, expected := selectedSet[id]; !expected {
			return id, true
		}
	}
	return object.ID{}, false
}

func findUncoveredCommitCycle(start object.ID, adj map[object.ID][]object.ID) []object.ID {
	neighbors := adj[start]
	if len(neighbors) == 0 {
		return nil
	}
	prev := make(map[object.ID]object.ID)
	var queue []object.ID
	for _, v := range neighbors {
		if v == start {
			return []object.ID{start, start}
		}
		if _, expanded := adj[v]; !expanded {
			continue
		}
		if _, seen := prev[v]; !seen {
			prev[v] = start
			queue = append(queue, v)
		}
	}
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		for _, nxt := range adj[cur] {
			if nxt == start {
				var rev []object.ID
				for x := cur; x != start; x = prev[x] {
					rev = append(rev, x)
				}
				rev = append(rev, start)
				for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
					rev[i], rev[j] = rev[j], rev[i]
				}
				return canonicalCycle(rev)
			}
			if _, expanded := adj[nxt]; !expanded {
				continue
			}
			if _, seen := prev[nxt]; !seen {
				prev[nxt] = cur
				queue = append(queue, nxt)
			}
		}
	}
	return nil
}

func prevalidateUncoveredAndExtObjects(
	ctx context.Context,
	fam *Family,
	req revision.ObjectAccelerationRequest,
	posState *reachabilityState,
	roots preparedWalkRoots,
) error {
	if len(posState.uncoveredBlobs) == 0 && len(posState.extOrder) == 0 {
		return nil
	}
	objs := req.Objects
	filter := req.Options.Filter
	bypassProvided := !req.Options.FilterProvidedObjects
	blobSizes := make(map[object.ID]uint64)
	evalKeep := func(id object.ID, kind object.Kind) (bool, error) {
		if bypassProvided && roots.userGivenIDs[id] {
			return true, nil
		}
		return evalBitmapFilter(ctx, objs, filter, id, kind, blobSizes)
	}
	for id := range posState.uncoveredBlobs {
		if bit, ok := fam.space.BitPosition(id); !ok || !posState.bits.Get(bit) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		keep, fErr := evalKeep(id, object.KindBlob)
		if fErr != nil {
			return fErr
		}
		if !keep {
			continue
		}
		bObj, oErr := objs.Object(ctx, id)
		if oErr != nil {
			return object.AttachSourceErrorID(id, oErr)
		}
		if bObj.Kind() != object.KindBlob {
			return &object.UnexpectedObjectTypeError{
				ID:       id,
				Expected: object.KindBlob,
				Actual:   bObj.Kind(),
			}
		}
		if _, szErr := bObj.Size(ctx); szErr != nil {
			return object.AttachSourceErrorID(id, szErr)
		}
	}
	for _, id := range posState.extOrder {
		kind, exists := posState.ext[id]
		if !exists {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		keep, fErr := evalKeep(id, kind)
		if fErr != nil {
			return fErr
		}
		if !keep {
			continue
		}
		obj, oErr := objs.Object(ctx, id)
		if oErr != nil {
			return object.AttachSourceErrorID(id, oErr)
		}
		if obj.Kind() != kind {
			return &object.UnexpectedObjectTypeError{
				ID:       id,
				Expected: kind,
				Actual:   obj.Kind(),
			}
		}
		if _, szErr := obj.Size(ctx); szErr != nil {
			return object.AttachSourceErrorID(id, szErr)
		}
	}
	return nil
}

func streamInventoryBoundEntries(
	ctx context.Context,
	fam *Family,
	req revision.ObjectAccelerationRequest,
	posState *reachabilityState,
	roots preparedWalkRoots,
	preWalk bool,
	emit func(revision.ObjectWalkEntry) error,
) error {
	objs := req.Objects
	filter := req.Options.Filter
	bypassProvided := !req.Options.FilterProvidedObjects
	space := fam.space
	words := posState.bits.words
	var blobSizes map[object.ID]uint64

	keepFast := func(id object.ID, kind object.Kind) (bool, error) {
		if bypassProvided && roots.userGivenIDs[id] {
			return true, nil
		}
		return evalBitmapFilter(ctx, objs, filter, id, kind, blobSizes)
	}

	streamKind := func(kind object.Kind) error {
		if filterExcludesAllOfKind(filter, kind) && (!bypassProvided || !roots.userGivenKinds[kind]) {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		it := fam.TypeWordIterator(kind)
		for wIdx := 0; wIdx < len(words); wIdx++ {
			mask, ok := it.Next()
			if !ok {
				break
			}
			word := words[wIdx] & mask
			if word == 0 {
				continue
			}
			base := uint32(wIdx * ewah.BitsInWord)
			for word != 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
				bit := base + uint32(bits.TrailingZeros64(word))
				word &= word - 1
				id, hasID := space.IDAtBit(bit)
				if !hasID {
					continue
				}
				keep, err := keepFast(id, kind)
				if err != nil {
					return err
				}
				if !keep {
					continue
				}
				if err := emit(revision.ObjectWalkEntry{ID: id, Kind: kind}); err != nil {
					return err
				}
			}
		}
		for _, id := range posState.extOrder {
			if posState.ext[id] != kind {
				continue
			}
			if bit, inSpace := space.BitPosition(id); inSpace && posState.bits.Get(bit) {
				continue
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			keep, err := keepFast(id, kind)
			if err != nil {
				return err
			}
			if !keep {
				continue
			}
			if err := emit(revision.ObjectWalkEntry{ID: id, Kind: kind}); err != nil {
				return err
			}
		}
		return nil
	}

	if preWalk {
		if err := streamKind(object.KindCommit); err != nil {
			return err
		}
	} else if !(filterExcludesAllOfKind(filter, object.KindCommit) && (!bypassProvided || !roots.userGivenKinds[object.KindCommit])) {
		var seenCommits map[object.ID]bool
		for _, c := range req.SelectedCommits {
			if err := ctx.Err(); err != nil {
				return err
			}
			cid := c.ID()
			if seenCommits != nil && seenCommits[cid] {
				continue
			}
			if seenCommits == nil {
				seenCommits = make(map[object.ID]bool, len(req.SelectedCommits))
			}
			seenCommits[cid] = true
			keep, err := keepFast(cid, object.KindCommit)
			if err != nil {
				return err
			}
			if !keep {
				continue
			}
			if err := emit(revision.ObjectWalkEntry{ID: cid, Kind: object.KindCommit}); err != nil {
				return err
			}
		}
	}

	for _, kind := range [3]object.Kind{object.KindTag, object.KindTree, object.KindBlob} {
		if err := streamKind(kind); err != nil {
			return err
		}
	}
	return nil
}

func filterReachabilityStateInPlace(
	ctx context.Context,
	fam *Family,
	req revision.ObjectAccelerationRequest,
	posState *reachabilityState,
	roots preparedWalkRoots,
	inventoryBound bool,
) (uncovered []UncoveredObject, damagedID object.ID, damageDetail string, err error) {
	objs := req.Objects
	filter := req.Options.Filter
	bypassProvided := !req.Options.FilterProvidedObjects
	space := fam.space
	words := posState.bits.words
	blobSizes := make(map[object.ID]uint64)

	evalKeep := func(id object.ID, kind object.Kind) (bool, error) {
		if bypassProvided && roots.userGivenIDs[id] {
			return true, nil
		}
		return evalBitmapFilter(ctx, objs, filter, id, kind, blobSizes)
	}

	var checker object.Checker
	if !inventoryBound {
		if c, ok := object.UnwrapAs[object.Checker](objs); ok {
			checker = c
		}
	}
	hasInStore := func(id object.ID) (bool, error) {
		if inventoryBound {
			return true, nil
		}
		if checker != nil {
			ok, hErr := checker.Has(ctx, id)
			if hErr != nil {
				return false, object.AttachSourceErrorID(id, hErr)
			}
			return ok, nil
		}
		obj, oErr := objs.Object(ctx, id)
		if oErr == nil {
			_, szErr := obj.Size(ctx)
			if szErr == nil {
				return true, nil
			}
			oErr = szErr
		}
		if errors.Is(oErr, object.ErrNotFound) {
			return false, nil
		}
		return false, object.AttachSourceErrorID(id, oErr)
	}

	allKinds := [4]object.Kind{object.KindCommit, object.KindTag, object.KindTree, object.KindBlob}
	for _, kind := range allKinds {
		if err := ctx.Err(); err != nil {
			return nil, object.ID{}, "", err
		}
		if filterExcludesAllOfKind(filter, kind) && (!bypassProvided || !roots.userGivenKinds[kind]) {
			it := fam.TypeWordIterator(kind)
			for wIdx := 0; wIdx < len(words); wIdx++ {
				mask, ok := it.Next()
				if !ok {
					break
				}
				words[wIdx] &^= mask
			}
			continue
		}
		needPerBitEval := !inventoryBound ||
			(kind == object.KindBlob && (filterReadsBlobSize(filter) || len(posState.uncoveredBlobs) > 0)) ||
			(filterExcludesAllOfKind(filter, kind) && bypassProvided && roots.userGivenKinds[kind])
		if !needPerBitEval {
			continue
		}
		it := fam.TypeWordIterator(kind)
		for wIdx := 0; wIdx < len(words); wIdx++ {
			mask, ok := it.Next()
			if !ok {
				break
			}
			word := words[wIdx] & mask
			if word == 0 {
				continue
			}
			base := uint32(wIdx * ewah.BitsInWord)
			for word != 0 {
				if err := ctx.Err(); err != nil {
					return nil, object.ID{}, "", err
				}
				tz := bits.TrailingZeros64(word)
				bit := base + uint32(tz)
				word &= word - 1
				id, hasID := space.IDAtBit(bit)
				if !hasID {
					return nil, object.ID{}, fmt.Sprintf("bitmap bit %d out of position space range", bit), nil
				}
				isUncoveredBlob := kind == object.KindBlob && posState.uncoveredBlobs[id]
				keep, fErr := evalKeep(id, kind)
				if fErr != nil {
					if isUncoveredBlob {
						return nil, object.ID{}, "", fErr
					}
					var unexpErr *object.UnexpectedObjectTypeError
					if errors.Is(fErr, object.ErrNotFound) {
						return nil, id, fmt.Sprintf("bitmapped %s %s is absent from object store", kind, id), nil
					}
					if errors.As(fErr, &unexpErr) {
						return nil, id, fmt.Sprintf("bitmapped %s %s has mismatched store type %s", kind, id, unexpErr.Actual), nil
					}
					return nil, object.ID{}, "", fErr
				}
				if !keep {
					words[wIdx] &^= uint64(1) << tz
					continue
				}
				if _, sizeChecked := blobSizes[id]; !sizeChecked {
					if isUncoveredBlob {
						bObj, oErr := objs.Object(ctx, id)
						if oErr != nil {
							return nil, object.ID{}, "", object.AttachSourceErrorID(id, oErr)
						}
						if bObj.Kind() != object.KindBlob {
							return nil, object.ID{}, "", &object.UnexpectedObjectTypeError{
								ID:       id,
								Expected: object.KindBlob,
								Actual:   bObj.Kind(),
							}
						}
						if _, szErr := bObj.Size(ctx); szErr != nil {
							return nil, object.ID{}, "", object.AttachSourceErrorID(id, szErr)
						}
					} else if !inventoryBound {
						present, hErr := hasInStore(id)
						if hErr != nil {
							return nil, object.ID{}, "", hErr
						}
						if !present {
							return nil, id, fmt.Sprintf("bitmapped %s %s is absent from object store", kind, id), nil
						}
					}
				}
			}
		}
	}

	for _, id := range posState.extOrder {
		kind, exists := posState.ext[id]
		if !exists {
			continue
		}
		if bit, inSpace := space.BitPosition(id); inSpace && posState.bits.Get(bit) {
			continue
		}
		if filterExcludesAllOfKind(filter, kind) && (!bypassProvided || !roots.userGivenKinds[kind]) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, object.ID{}, "", err
		}
		keep, fErr := evalKeep(id, kind)
		if fErr != nil {
			return nil, object.ID{}, "", fErr
		}
		if !keep {
			continue
		}
		if _, sizeChecked := blobSizes[id]; !sizeChecked {
			obj, oErr := objs.Object(ctx, id)
			if oErr != nil {
				return nil, object.ID{}, "", object.AttachSourceErrorID(id, oErr)
			}
			if obj.Kind() != kind {
				return nil, object.ID{}, "", &object.UnexpectedObjectTypeError{
					ID:       id,
					Expected: kind,
					Actual:   obj.Kind(),
				}
			}
			if _, szErr := obj.Size(ctx); szErr != nil {
				return nil, object.ID{}, "", object.AttachSourceErrorID(id, szErr)
			}
		}
		uncovered = append(uncovered, UncoveredObject{ID: id, Kind: kind})
	}
	return uncovered, object.ID{}, "", nil
}

func materializeFilteredEntries(
	ctx context.Context,
	fam *Family,
	req revision.ObjectAccelerationRequest,
	posState *reachabilityState,
	roots preparedWalkRoots,
	preWalk bool,
	inventoryBound bool,
) (entries []revision.ObjectWalkEntry, damagedID object.ID, damageDetail string, err error) {
	objs := req.Objects
	filter := req.Options.Filter
	bypassProvided := !req.Options.FilterProvidedObjects
	space := fam.space
	userGivenIDs := roots.userGivenIDs

	blobSizes := make(map[object.ID]uint64)
	evalKeep := func(id object.ID, kind object.Kind) (bool, error) {
		if bypassProvided && userGivenIDs[id] {
			return true, nil
		}
		return evalBitmapFilter(ctx, objs, filter, id, kind, blobSizes)
	}

	var checker object.Checker
	if !inventoryBound {
		if c, ok := object.UnwrapAs[object.Checker](objs); ok {
			checker = c
		}
	}
	hasInStore := func(id object.ID) (bool, error) {
		if inventoryBound {
			return true, nil
		}
		if checker != nil {
			ok, hErr := checker.Has(ctx, id)
			if hErr != nil {
				return false, object.AttachSourceErrorID(id, hErr)
			}
			return ok, nil
		}
		obj, oErr := objs.Object(ctx, id)
		if oErr == nil {
			_, szErr := obj.Size(ctx)
			if szErr == nil {
				return true, nil
			}
			oErr = szErr
		}
		if errors.Is(oErr, object.ErrNotFound) {
			return false, nil
		}
		return false, object.AttachSourceErrorID(id, oErr)
	}

	words := posState.bits.words
	totalSetBits := 0
	for _, w := range words {
		totalSetBits += bits.OnesCount64(w)
	}
	estCap := totalSetBits + len(posState.extOrder)
	if !preWalk {
		estCap = max(estCap, len(req.SelectedCommits))
	}
	if estCap > 0 {
		entries = make([]revision.ObjectWalkEntry, 0, estCap)
	}

	useBitDedup := space.NumLayers() == 1 && len(posState.extOrder) == 0
	var emittedBitsBuf [16]uint64
	var emittedBits []uint64
	var seenEmitted map[object.ID]bool
	if useBitDedup {
		if len(words) <= len(emittedBitsBuf) {
			emittedBits = emittedBitsBuf[:len(words)]
		} else {
			emittedBits = make([]uint64, len(words))
		}
	} else {
		seenEmitted = make(map[object.ID]bool, estCap)
	}

	emitKindFromBitmapAndExt := func(kind object.Kind) (object.ID, string, error) {
		if err := ctx.Err(); err != nil {
			return object.ID{}, "", err
		}
		if filterExcludesAllOfKind(filter, kind) && (!bypassProvided || !roots.userGivenKinds[kind]) {
			return object.ID{}, "", nil
		}
		it := fam.TypeWordIterator(kind)
		for wIdx := 0; wIdx < len(words); wIdx++ {
			mask, ok := it.Next()
			if !ok {
				break
			}
			word := words[wIdx] & mask
			if useBitDedup {
				word &^= emittedBits[wIdx]
			}
			if word == 0 {
				continue
			}
			base := uint32(wIdx * ewah.BitsInWord)
			for word != 0 {
				if err := ctx.Err(); err != nil {
					return object.ID{}, "", err
				}
				tz := bits.TrailingZeros64(word)
				bit := base + uint32(tz)
				word &= word - 1

				id, hasID := space.IDAtBit(bit)
				if !hasID {
					return object.ID{}, fmt.Sprintf("bitmap bit %d out of position space range", bit), nil
				}
				if seenEmitted != nil && seenEmitted[id] {
					continue
				}
				isUncoveredBlob := kind == object.KindBlob && posState.uncoveredBlobs[id]
				keep, fErr := evalKeep(id, kind)
				if fErr != nil {
					if isUncoveredBlob {
						return object.ID{}, "", fErr
					}
					var unexpErr *object.UnexpectedObjectTypeError
					if errors.Is(fErr, object.ErrNotFound) {
						return id, fmt.Sprintf("bitmapped %s %s is absent from object store", kind, id), nil
					}
					if errors.As(fErr, &unexpErr) {
						return id, fmt.Sprintf("bitmapped %s %s has mismatched store type %s", kind, id, unexpErr.Actual), nil
					}
					return object.ID{}, "", fErr
				}
				if !keep {
					continue
				}
				if _, sizeChecked := blobSizes[id]; !sizeChecked {
					if isUncoveredBlob {
						bObj, oErr := objs.Object(ctx, id)
						if oErr != nil {
							return object.ID{}, "", object.AttachSourceErrorID(id, oErr)
						}
						if bObj.Kind() != object.KindBlob {
							return object.ID{}, "", &object.UnexpectedObjectTypeError{
								ID:       id,
								Expected: object.KindBlob,
								Actual:   bObj.Kind(),
							}
						}
						if _, szErr := bObj.Size(ctx); szErr != nil {
							return object.ID{}, "", object.AttachSourceErrorID(id, szErr)
						}
					} else if !inventoryBound {
						present, hErr := hasInStore(id)
						if hErr != nil {
							return object.ID{}, "", hErr
						}
						if !present {
							return id, fmt.Sprintf("bitmapped %s %s is absent from object store", kind, id), nil
						}
					}
				}
				if useBitDedup {
					emittedBits[wIdx] |= uint64(1) << tz
				} else {
					seenEmitted[id] = true
				}
				entries = append(entries, revision.ObjectWalkEntry{
					ID:      id,
					Kind:    kind,
					HasPath: false,
				})
			}
		}

		for _, id := range posState.extOrder {
			if posState.ext[id] != kind || (seenEmitted != nil && seenEmitted[id]) {
				continue
			}
			if err := ctx.Err(); err != nil {
				return object.ID{}, "", err
			}
			keep, fErr := evalKeep(id, kind)
			if fErr != nil {
				return object.ID{}, "", fErr
			}
			if !keep {
				continue
			}
			if _, sizeChecked := blobSizes[id]; !sizeChecked {
				obj, oErr := objs.Object(ctx, id)
				if oErr != nil {
					return object.ID{}, "", object.AttachSourceErrorID(id, oErr)
				}
				if obj.Kind() != kind {
					return object.ID{}, "", &object.UnexpectedObjectTypeError{
						ID:       id,
						Expected: kind,
						Actual:   obj.Kind(),
					}
				}
				if _, szErr := obj.Size(ctx); szErr != nil {
					return object.ID{}, "", object.AttachSourceErrorID(id, szErr)
				}
			}
			if seenEmitted == nil {
				seenEmitted = make(map[object.ID]bool)
			}
			seenEmitted[id] = true
			entries = append(entries, revision.ObjectWalkEntry{
				ID:      id,
				Kind:    kind,
				HasPath: false,
			})
		}
		return object.ID{}, "", nil
	}

	// 1. Emit surviving commits: target position order on preWalk, or exact
	// req.SelectedCommits sequence otherwise.
	if preWalk {
		badID, badDetail, cErr := emitKindFromBitmapAndExt(object.KindCommit)
		if cErr != nil || badDetail != "" {
			return nil, badID, badDetail, cErr
		}
	} else if !(filterExcludesAllOfKind(filter, object.KindCommit) && (!bypassProvided || !roots.userGivenKinds[object.KindCommit])) {
		for _, c := range req.SelectedCommits {
			if err := ctx.Err(); err != nil {
				return nil, object.ID{}, "", err
			}
			cid := c.ID()
			var cBitWord int = -1
			var cBitMask uint64
			if useBitDedup {
				if _, localIdx, ok := space.LayerAndLocalIndex(cid); ok {
					bit, _ := space.BitPositionForIndex(localIdx)
					wIdx := int(bit / ewah.BitsInWord)
					if wIdx < len(emittedBits) {
						cBitWord = wIdx
						cBitMask = uint64(1) << (bit % ewah.BitsInWord)
						if (emittedBits[wIdx] & cBitMask) != 0 {
							continue
						}
					}
				}
			}
			if seenEmitted != nil && seenEmitted[cid] {
				continue
			}
			keep, fErr := evalKeep(cid, object.KindCommit)
			if fErr != nil {
				return nil, object.ID{}, "", fErr
			}
			if !keep {
				continue
			}
			if !inventoryBound {
				present, hErr := hasInStore(cid)
				if hErr != nil {
					return nil, object.ID{}, "", hErr
				}
				if !present {
					return nil, cid, fmt.Sprintf("bitmapped commit %s is absent from object store", cid), nil
				}
			}
			if cBitWord >= 0 {
				emittedBits[cBitWord] |= cBitMask
			} else {
				if seenEmitted == nil {
					seenEmitted = make(map[object.ID]bool)
				}
				seenEmitted[cid] = true
			}
			entries = append(entries, revision.ObjectWalkEntry{
				ID:      cid,
				Kind:    object.KindCommit,
				HasPath: false,
			})
		}
	}

	// 2. Emit surviving non-commit objects by type: tags, trees, blobs.
	for _, kind := range [3]object.Kind{object.KindTag, object.KindTree, object.KindBlob} {
		badID, badDetail, kErr := emitKindFromBitmapAndExt(kind)
		if kErr != nil || badDetail != "" {
			return nil, badID, badDetail, kErr
		}
	}

	return entries, object.ID{}, "", nil
}

func evalBitmapFilter(
	ctx context.Context,
	objs object.Reader,
	f revision.ObjectFilter,
	id object.ID,
	kind object.Kind,
	blobSizes map[object.ID]uint64,
) (bool, error) {
	switch f.Kind() {
	case revision.FilterKindNone:
		return true, nil
	case revision.FilterKindBlobNone:
		return kind != object.KindBlob, nil
	case revision.FilterKindBlobLimit:
		if kind != object.KindBlob {
			return true, nil
		}
		limit, _ := f.BlobLimit()
		if limit <= 0 {
			return false, nil
		}
		sz, ok := blobSizes[id]
		if !ok {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			bObj, err := objs.Object(ctx, id)
			if err != nil {
				return false, object.AttachSourceErrorID(id, err)
			}
			if bObj.Kind() != object.KindBlob {
				return false, &object.UnexpectedObjectTypeError{
					ID:       id,
					Expected: object.KindBlob,
					Actual:   bObj.Kind(),
				}
			}
			sz, err = bObj.Size(ctx)
			if err != nil {
				return false, object.AttachSourceErrorID(id, err)
			}
			blobSizes[id] = sz
		}
		return sz < uint64(limit), nil
	case revision.FilterKindTreeDepth:
		// Only depth == 0 reaches here (depth > 0 declines bitmap eligibility).
		return kind != object.KindTree && kind != object.KindBlob, nil
	case revision.FilterKindObjectType:
		wantKind, _ := f.ObjectType()
		return kind == wantKind, nil
	case revision.FilterKindCombine:
		for _, sub := range f.Subfilters() {
			keep, err := evalBitmapFilter(ctx, objs, sub, id, kind, blobSizes)
			if err != nil {
				return false, err
			}
			if !keep {
				return false, nil
			}
		}
		return true, nil
	default:
		return false, nil
	}
}
