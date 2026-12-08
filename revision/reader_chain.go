package revision

import (
	"context"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/object/shallow"
)

const maxAuthoritativeChainHops = 65

// ValidateBoundaryIDs verifies that every ID in ids is set, non-null, and
// matches format when format is valid.
func ValidateBoundaryIDs(format object.Format, ids []object.ID) error {
	if format.Valid() {
		for _, id := range ids {
			if id.IsSet() && id.Format() != format {
				return &object.FormatMismatchError{
					Expected: format,
					Actual:   id.Format(),
					ID:       id,
				}
			}
		}
	}
	for _, id := range ids {
		if !id.IsSet() || id.IsNull() {
			return &object.InvalidLookupArgumentError{ID: id}
		}
	}
	return nil
}

// InspectNodeAndIntercepted invokes fn on cur and on every non-nil capability
// returned by cur's [object.GuardedCapabilityInterceptor] or
// [object.CapabilityInterceptor] implementation (excluding candidates withheld
// by [object.RestrictAll]), if any.
func InspectNodeAndIntercepted(cur any, fn func(target any) error) error {
	return inspectNodeAndIntercepted(cur, func(target any, _ object.CapabilityRestriction) error {
		return fn(target)
	})
}

func inspectNodeAndIntercepted(cur any, fn func(target any, mask object.CapabilityRestriction) error) error {
	if cur == nil {
		return nil
	}
	if err := fn(cur, object.RestrictNone); err != nil {
		return err
	}
	if gci, ok := cur.(object.GuardedCapabilityInterceptor); ok {
		for _, gc := range gci.GuardedInterceptedCapabilities() {
			val, mask := object.UnwrapGuardedCapability(gc)
			if val == nil || mask&object.RestrictAll != 0 {
				continue
			}
			if err := fn(val, mask); err != nil {
				return err
			}
		}
	} else if ci, ok := cur.(object.CapabilityInterceptor); ok {
		for _, capVal := range ci.InterceptedCapabilities() {
			val, mask := object.UnwrapGuardedCapability(capVal)
			if val == nil || mask&object.RestrictAll != 0 {
				continue
			}
			if err := fn(val, mask); err != nil {
				return err
			}
		}
	}
	return nil
}

// StepReaderCapabilityChain advances one decorator hop via [object.AnyUnwrapper]
// or [object.UnwrapStore], stopping when cur withholds all unwrapping via
// [object.RestrictAll], when the next layer is nil, or when crossing a valid
// hash-format boundary relative to startFmt.
func StepReaderCapabilityChain(cur any, startFmt object.Format) (any, bool) {
	if cur == nil {
		return nil, false
	}
	if cr, hasRestrictor := cur.(object.CapabilityRestrictor); hasRestrictor {
		if cr.CapabilityRestrictions()&object.RestrictAll != 0 {
			return nil, false
		}
	}
	var next any
	if au, ok := cur.(object.AnyUnwrapper); ok {
		next = au.UnwrapDecorator()
	}
	if next == nil {
		if nextR := object.UnwrapStore(cur); nextR != nil {
			next = nextR
		}
	}
	if next == nil {
		return nil, false
	}
	if startFmt.Valid() {
		if f, ok := next.(object.Formatter); ok && f.Format().Valid() && f.Format() != startFmt {
			return nil, false
		}
	}
	return next, true
}

// StepSingleTargetReader advances one single-target decorator hop via
// [StepReaderCapabilityChain], stopping before non-promisor multi-reader
// composites ([object.MemberReaderProvider] or [object.ContextMemberReaderProvider]).
func StepSingleTargetReader(cur any, startFmt object.Format) (any, bool) {
	if cur == nil {
		return nil, false
	}
	_, isMulti := cur.(object.MemberReaderProvider)
	_, isCtxMulti := cur.(object.ContextMemberReaderProvider)
	if isMulti || isCtxMulti {
		if _, isPromisorDecorator := cur.(promisor.Source); !isPromisorDecorator {
			return nil, false
		}
	}
	return StepReaderCapabilityChain(cur, startFmt)
}

// LookupShallowBoundaryIfPresent evaluates target as a [shallow.ActiveSource]
// or non-nil [shallow.Source], validating returned boundary IDs against format.
func LookupShallowBoundaryIfPresent(ctx context.Context, format object.Format, target any) ([]object.ID, bool, error) {
	if ctx == nil {
		panic("revision: nil context.Context in LookupShallowBoundaryIfPresent is misuse")
	}
	if ass, ok := target.(shallow.ActiveSource); ok {
		b, err := ass.LookupActiveShallowBoundary(ctx)
		if err != nil {
			return nil, true, err
		}
		if err := ValidateBoundaryIDs(format, b); err != nil {
			return nil, true, err
		}
		return b, true, nil
	}
	if ss, ok := target.(shallow.Source); ok {
		if fn, isFn := ss.(shallow.SourceFunc); !isFn || fn != nil {
			b, err := shallow.ReadBoundaryCached(ctx, ss)
			if err != nil {
				return nil, true, err
			}
			if err := ValidateBoundaryIDs(format, b); err != nil {
				return nil, true, err
			}
			return b, true, nil
		}
	}
	return nil, false, nil
}

// UnwrapAuthoritativeReader walks r's single-target decorator chain (stopping
// before multi-reader composites or hash-format boundaries) and returns the
// reader immediately beneath the deepest graph/bitmap accelerator, object
// replacement overlay, parent-override overlay, or shallow-boundary decorator.
func UnwrapAuthoritativeReader(r object.Reader) object.Reader {
	if r == nil {
		return nil
	}
	var startFmt object.Format
	if f, ok := object.UnwrapAs[object.Formatter](r); ok {
		startFmt = f.Format()
	}
	auth := r
	cur := any(r)
	for range maxAuthoritativeChainHops {
		if cur == nil {
			break
		}
		isOverlayOrAccel := false
		_ = inspectNodeAndIntercepted(cur, func(target any, mask object.CapabilityRestriction) error {
			switch target.(type) {
			case GraphAccelerator,
				ObjectReachabilityAccelerator,
				PreWalkObjectAccelerator:
				if mask&object.RestrictAccelerators == 0 {
					isOverlayOrAccel = true
				}
			case replace.Source,
				shallow.ParentOverrideSource,
				shallow.ActiveSource,
				shallow.Source:
				isOverlayOrAccel = true
			}
			return nil
		})
		next, ok := StepSingleTargetReader(cur, startFmt)
		if !ok {
			break
		}
		if isOverlayOrAccel {
			if nr, rOK := next.(object.Reader); rOK && nr != nil {
				auth = nr
			}
		}
		cur = next
	}
	return auth
}

// InspectStaticReaderBase resolves the deepest single-target [object.Reader]
// beneath r and reports whether r's capability chain is statically free of any
// replacement, parent-override, or shallow-boundary capability.
func InspectStaticReaderBase(format object.Format, r object.Reader) (root object.Reader, overlayFree bool) {
	if r == nil {
		return nil, true
	}
	if _, hasShallowUnwrap := object.UnwrapAs[shallow.Source](r); hasShallowUnwrap {
		return nil, false
	}
	startFmt := format
	if !startFmt.Valid() {
		if f, ok := object.UnwrapAs[object.Formatter](r); ok {
			startFmt = f.Format()
		}
	}
	cur := any(r)
	lastReader := r
	stoppedSingleTarget := false
	hasOverlayCap := false
	for range maxAuthoritativeChainHops {
		if cur == nil {
			break
		}
		if !stoppedSingleTarget {
			if cr, ok := cur.(object.Reader); ok && cr != nil {
				lastReader = cr
			}
		}
		_ = InspectNodeAndIntercepted(cur, func(target any) error {
			switch target.(type) {
			case replace.Source, shallow.ParentOverrideSource, shallow.ActiveSource, shallow.Source:
				hasOverlayCap = true
			}
			return nil
		})
		if hasOverlayCap {
			return nil, false
		}
		if !stoppedSingleTarget {
			if nextSingle, ok := StepSingleTargetReader(cur, startFmt); ok {
				cur = nextSingle
				if cr, rOK := cur.(object.Reader); rOK && cr != nil {
					lastReader = cr
				}
				continue
			}
			stoppedSingleTarget = true
		}
		nextCap, ok := StepReaderCapabilityChain(cur, startFmt)
		if !ok {
			break
		}
		cur = nextCap
	}
	return lastReader, true
}

// InspectReaderProvenanceRoot resolves the deepest single-target [object.Reader]
// beneath r alongside whether any active replacement, parent-override, or
// non-empty shallow boundary is present on r's capability chain.
func InspectReaderProvenanceRoot(
	ctx context.Context,
	format object.Format,
	r object.Reader,
) (root object.Reader, hasActiveOverlay bool, err error) {
	if ctx == nil {
		panic("revision: nil context.Context in InspectReaderProvenanceRoot is misuse")
	}
	if r == nil {
		return nil, false, nil
	}
	startFmt := format
	if !startFmt.Valid() {
		if f, ok := object.UnwrapAs[object.Formatter](r); ok {
			startFmt = f.Format()
		}
	}
	cur := any(r)
	lastReader := r
	stoppedSingleTarget := false
	for range maxAuthoritativeChainHops {
		if cur == nil {
			break
		}
		if !stoppedSingleTarget {
			if cr, ok := cur.(object.Reader); ok && cr != nil {
				lastReader = cr
			}
		}
		iErr := InspectNodeAndIntercepted(cur, func(target any) error {
			if rs, ok := target.(replace.Source); ok && rs.HasActiveReplacements() {
				hasActiveOverlay = true
			}
			if pos, ok := target.(shallow.ParentOverrideSource); ok && pos.HasParentOverrides() {
				hasActiveOverlay = true
			}
			b, matched, sErr := LookupShallowBoundaryIfPresent(ctx, startFmt, target)
			if sErr != nil {
				return sErr
			}
			if matched && len(b) > 0 {
				hasActiveOverlay = true
			}
			return nil
		})
		if iErr != nil {
			return nil, false, iErr
		}
		if !stoppedSingleTarget {
			if nextSingle, ok := StepSingleTargetReader(cur, startFmt); ok {
				cur = nextSingle
				if cr, rOK := cur.(object.Reader); rOK && cr != nil {
					lastReader = cr
				}
				continue
			}
			stoppedSingleTarget = true
		}
		nextCap, ok := StepReaderCapabilityChain(cur, startFmt)
		if !ok {
			break
		}
		cur = nextCap
	}
	return lastReader, hasActiveOverlay, nil
}

// NodeHasActiveReplacements reports whether cur or any capability returned by
// cur's [object.GuardedCapabilityInterceptor] or [object.CapabilityInterceptor]
// implementation (excluding candidates withheld by [object.RestrictAll])
// carries an active [replace.Source] mapping.
func NodeHasActiveReplacements(cur any) bool {
	active := false
	_ = InspectNodeAndIntercepted(cur, func(target any) error {
		if rs, ok := target.(replace.Source); ok && rs.HasActiveReplacements() {
			active = true
		}
		return nil
	})
	return active
}

// HasActiveReplacements reports whether objs or any same-format capability
// layer reachable from objs carries an active replacement mapping.
func HasActiveReplacements(objs object.Reader, expectedFmt object.Format) bool {
	if objs == nil {
		return false
	}
	startFmt := expectedFmt
	if !startFmt.Valid() {
		if f, ok := object.UnwrapAs[object.Formatter](objs); ok {
			startFmt = f.Format()
		}
	}
	cur := any(objs)
	for range maxAuthoritativeChainHops {
		if cur == nil {
			break
		}
		if NodeHasActiveReplacements(cur) {
			return true
		}
		next, ok := StepReaderCapabilityChain(cur, startFmt)
		if !ok {
			break
		}
		cur = next
	}
	return false
}
