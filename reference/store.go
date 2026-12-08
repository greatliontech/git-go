// Package reference defines Git's reference domain types, compare-and-swap
// batch updates, symbolic resolution, and narrow reference store contracts. By
// default it enforces only structural invariants (wire framing, hash-format
// consistency, cycle detection, compare-and-swap expectations, and name
// conflicts); Git naming rules are opt-in via policy/refpolicy and reflog
// history lives in reference/reflog. Concrete backends live in
// stores/reference/mem, stores/reference/files, and stores/reference/reftable,
// with composition decorators in reference/partition and reference/namespace.
//
// # Start Here
//
//   - [Name], [Value], and [Ref]: validated reference names ([NewName],
//     [MustNewName]) and direct or symbolic targets ([NewDirect],
//     [NewSymbolic]).
//   - [Store], [Source], [Reader], [Scanner], and [Updater]: narrow storage
//     capabilities implemented by reference backends, with [UnwrapAs] and
//     [RawView] for inspecting underlying capabilities or unfiltered storage.
//   - [Batch], [Update], [Expectation], [NewState], and [Apply]: construct and
//     apply atomic compare-and-swap updates using helpers such as [ExpectID],
//     [ExpectNoRef], [SetDirect], [SetSymbolic], and [Delete].
//   - [Resolve], [Rename], [Copy], and [Migrate]: follow symbolic reference
//     chains, rename or copy references with conflict checks, and migrate
//     references between stores.
//   - [Validator], [WrapValidator], and [TransactionHook]: attach opt-in
//     reference naming policies and observe or veto prepare/commit/abort
//     transaction phases.
package reference

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
)

const maxStoreUnwrapDepth = 64

// Formatter reports the repository hash format of a reference store.
type Formatter = object.Formatter

// Reader reads a single reference's stored value without following symbolic targets.
type Reader interface {
	Lookup(ctx context.Context, name Name) (Value, error)
}

// Scanner enumerates references matching a byte prefix in unsigned-byte Name order.
type Scanner interface {
	Each(ctx context.Context, prefix string, fn func(Ref) error) error
}

// PeeledScanner is optionally implemented by reference stores that can
// materialize peeled tag target object IDs while enumerating references.
type PeeledScanner interface {
	EachPeeled(ctx context.Context, prefix string, fn func(Ref) error) error
}

// Updater applies a batch of reference updates.
type Updater interface {
	Update(ctx context.Context, batch Batch) (BatchResult, error)
}

// Source composes the three read-only reference capabilities ([Formatter],
// [Reader], and [Scanner]) without requiring mutating [Updater].
type Source interface {
	Formatter
	Reader
	Scanner
}

// Store composes the four foundational single-method reference store capabilities.
type Store interface {
	Source
	Updater
}

// AtomicScope describes the atomicity unit of [Updater.Update] on a store.
type AtomicScope uint8

const (
	// AtomicScopeUnset indicates that no explicit [AtomicScope] has been specified.
	AtomicScopeUnset AtomicScope = 0
	// AtomicWholeStore indicates that a batch commits atomically across the entire store.
	AtomicWholeStore AtomicScope = 1
	// AtomicPerStack indicates that a batch commits atomically within each backing table stack.
	AtomicPerStack AtomicScope = 2
	// AtomicPerRef indicates that a batch commits stepwise per reference.
	AtomicPerRef AtomicScope = 3
)

// RefusedTransition identifies a conflict-free final-state transition a layout refuses.
type RefusedTransition string

const (
	// TransitionCrossStackSwap is a linked-worktree reftable batch that swaps
	// prefix-conflicting names across the private and shared stacks simultaneously.
	TransitionCrossStackSwap RefusedTransition = "cross-stack-bidirectional-swap"
)

// StoreProperties states the observable behavioral guarantees of a [Store].
type StoreProperties struct {
	AtomicScope           AtomicScope
	ScanSnapshot          bool
	CaseConflictsPossible bool
	RefusedTransitions    []RefusedTransition
}

// PropertyReporter is implemented by stores that state their [StoreProperties].
type PropertyReporter interface {
	Properties() StoreProperties
}

// PropertiesOf extracts [StoreProperties] from s or any wrapped store.
func PropertiesOf(s any) (StoreProperties, bool) {
	if pr, ok := UnwrapAs[PropertyReporter](s); ok {
		p := pr.Properties()
		p.RefusedTransitions = slices.Clone(p.RefusedTransitions)
		return p, true
	}
	return StoreProperties{}, false
}

// ValidationProfileReporter is optionally implemented by a [Validator] to name its active profile.
type ValidationProfileReporter interface {
	ProfileName() string
}

// NoDerefResolvedExpectationer is optionally implemented by a [Validator] (such as
// [github.com/greatliontech/git-go/policy/refpolicy.ProfileNativeUpdateRef])
// whose NoDeref updates compare Direct Old expectations against the symbolic
// chain's resolved object ID.
type NoDerefResolvedExpectationer interface {
	CompareResolvedOnNoDeref() bool
}

// EnumerationFilter is optionally implemented by a [Validator] whose write or
// lookup domain is wider than its enumerable reference domain (for example
// compatibility profiles that allow explicit write operands outside refs/*).
type EnumerationFilter interface {
	IncludeInScan(raw string) bool
}

// IncludeInScan reports whether raw belongs to v's enumerable reference domain
// (returning true when v is nil or does not implement [EnumerationFilter]).
func IncludeInScan(v Validator, raw string) bool {
	if ef, ok := v.(EnumerationFilter); ok {
		return ef.IncludeInScan(raw)
	}
	return true
}

// MetadataClassifier is optionally implemented by a [Validator] that classifies
// non-reference metadata write targets for [WriteEffect.NonReferenceMetadata].
type MetadataClassifier interface {
	IsNonReferenceMetadata(raw string) bool
}

// IsNonReferenceMetadata reports whether v classifies raw as non-reference
// metadata (returning false when v is nil or does not implement [MetadataClassifier]).
func IsNonReferenceMetadata(v Validator, raw string) bool {
	if mc, ok := v.(MetadataClassifier); ok {
		return mc.IsNonReferenceMetadata(raw)
	}
	return false
}

// NonMemberOperandAdmitter is optionally implemented by compatibility
// validators (such as native update-ref and symbolic-ref profiles) that
// intentionally admit explicit read/write operands outside enumerable store
// membership while enforcing their own metadata-path authority rules.
type NonMemberOperandAdmitter interface {
	AdmitsNonMemberOperands() bool
}

// AdmitsNonMemberOperands reports whether v explicitly governs operands outside
// enumerable store membership.
func AdmitsNonMemberOperands(v Validator) bool {
	if nma, ok := v.(NonMemberOperandAdmitter); ok {
		return nma.AdmitsNonMemberOperands()
	}
	return false
}

// ValidationOp identifies the stage at which [Validator.Validate] is invoked.
type ValidationOp uint8

const (
	// ValidateOpLookup validates a reference name supplied to read or scan lookup.
	ValidateOpLookup ValidationOp = 1
	// ValidateOpStoredTarget validates a symbolic target string read from storage.
	ValidateOpStoredTarget ValidationOp = 2
	// ValidateOpUpdateOperand validates the initial operand and proposed state of an [Update].
	ValidateOpUpdateOperand ValidationOp = 3
	// ValidateOpUpdateTarget validates the resolved target reference of an [Update].
	ValidateOpUpdateTarget ValidationOp = 4
	// ValidateOpHistory validates a reference name supplied to a history operation.
	ValidateOpHistory ValidationOp = 5
)

// ValidationRequest carries borrowed immutable inputs to [Validator.Validate].
type ValidationRequest struct {
	Op              ValidationOp
	OriginalName    Name
	TargetName      Name
	StoredTarget    string
	Old             Expectation
	New             NewState
	NoDeref         bool
	SkipObjectCheck bool
}

// Validator is the single-method admission hook seam for reference names and values.
type Validator interface {
	Validate(ctx context.Context, req ValidationRequest) error
}

// ValidatorFunc adapts a function to [Validator].
type ValidatorFunc func(ctx context.Context, req ValidationRequest) error

// Validate invokes f(ctx, req), or returns nil when f is nil.
func (f ValidatorFunc) Validate(ctx context.Context, req ValidationRequest) error {
	if ctx == nil {
		panic("reference: nil context.Context in Validate is misuse")
	}
	if f == nil {
		return nil
	}
	return f(ctx, req)
}

// NormalizeValidator returns nil when v is nil or a nil [ValidatorFunc], and
// returns v unchanged otherwise.
func NormalizeValidator(v Validator) Validator {
	if fn, ok := v.(ValidatorFunc); ok && fn == nil {
		return nil
	}
	return v
}

// ValidatorReporter is optionally implemented by readers, updaters, or stores
// that carry a bound [Validator] so composed operations such as [Resolve]
// inherit it automatically unless explicitly overridden.
type ValidatorReporter interface {
	Validator() Validator
}

// ValidatorBindable is optionally implemented by stores that evaluate an
// attached [Validator] inside their own locked batch preparation (preserving
// exact batch validation order and broken-reference deletion behavior).
type ValidatorBindable interface {
	WithValidator(v Validator) Store
}

// RawSourceProvider is optionally implemented by read-only reference sources or
// decorators that can return an unfiltered wire-only [Source] view (without
// validator coercion or caller-configured name exclusions) for forensic
// inspection.
type RawSourceProvider interface {
	RawSource() Source
}

// RawViewProvider is optionally implemented by stores or decorators that can
// return an unfiltered wire-only [Store] view (without validator coercion or
// caller-configured name exclusions) for forensic inspection.
type RawViewProvider interface {
	RawStore() Store
}

func innerWrappedAny(s any) any {
	if s == nil {
		return nil
	}
	if u, ok := s.(StoreUnwrapper); ok {
		if next := u.UnwrapStore(); next != nil {
			return next
		}
	}
	if du, ok := s.(DecoratorUnwrapper); ok {
		if next := du.UnwrapDecorator(); next != nil {
			return next
		}
	}
	return nil
}

func rawUnbindAny(cur any, depth int) (Store, bool) {
	if cur == nil || depth > maxStoreUnwrapDepth {
		return nil, false
	}
	if vb, ok := cur.(ValidatorBindable); ok {
		unbound := vb.WithValidator(nil)
		if unbound == nil {
			return nil, false
		}
		curInner := innerWrappedAny(cur)
		unboundInner := innerWrappedAny(unbound)
		if curInner == nil && unboundInner == nil {
			if sameAnyToken(unbound, cur) {
				return nil, false
			}
			return unbound, true
		}
		// When WithValidator(nil) re-wrapped the same inner base in place (rather than
		// stripping the outer wrapper), step directly into that inner base so we never
		// spin at depth 0 on the outer wrapper.
		if sameAnyToken(unbound, cur) || (unboundInner != nil && sameAnyToken(unboundInner, curInner)) {
			if cr, hasRestrictor := unbound.(CapabilityRestrictor); hasRestrictor {
				if cr.CapabilityRestrictions()&(RestrictRawUnwrap|RestrictAll) != 0 {
					if sameAnyToken(unbound, cur) {
						return nil, false
					}
					return unbound, true
				}
			}
			if deep, changed := rawUnbindAny(unboundInner, depth+1); changed {
				return deep, true
			}
			if sameAnyToken(unbound, cur) {
				return nil, false
			}
			return unbound, true
		}
		if deep, changed := rawUnbindAny(unbound, depth+1); changed {
			return deep, true
		}
		return unbound, true
	}
	if cr, hasRestrictor := cur.(CapabilityRestrictor); hasRestrictor {
		if cr.CapabilityRestrictions()&(RestrictRawUnwrap|RestrictAll) != 0 {
			return nil, false
		}
	}
	if inner := innerWrappedAny(cur); inner != nil {
		return rawUnbindAny(inner, depth+1)
	}
	return nil, false
}

func unbindValidatorLayers[R any](target R, cast func(Store) R) R {
	if unbound, ok := rawUnbindAny(target, 0); ok && unbound != nil {
		return cast(unbound)
	}
	return target
}

// RawSource returns an unfiltered wire-only [Source] view of s when available,
// preferring [RawSourceProvider] and [RawViewProvider], and otherwise unbinding
// [ValidatorBindable] layers up to a bounded depth.
func RawSource(s Source) Source {
	if s == nil {
		return nil
	}
	if rsp, ok := UnwrapAs[RawSourceProvider](s); ok {
		if raw := rsp.RawSource(); raw != nil {
			return raw
		}
	}
	if rvp, ok := UnwrapAs[RawViewProvider](s); ok {
		if raw := rvp.RawStore(); raw != nil {
			return raw
		}
	}
	return unbindValidatorLayers(s, func(st Store) Source { return st })
}

// RawView returns an unfiltered wire-only [Store] view of s when available,
// preferring [RawViewProvider] and otherwise unbinding [ValidatorBindable]
// layers up to a bounded depth.
func RawView(s Store) Store {
	if s == nil {
		return nil
	}
	if rv, ok := UnwrapAs[RawViewProvider](s); ok {
		if raw := rv.RawStore(); raw != nil {
			return raw
		}
	}
	return unbindValidatorLayers(s, func(st Store) Store { return st })
}

// ValidatorOf returns the outermost non-nil [Validator] bound to s or any
// wrapped value reachable via [StoreUnwrapper] or [DecoratorUnwrapper],
// stopping at any [CapabilityRestrictor] withholding [RestrictRawUnwrap] or
// [RestrictAll].
func ValidatorOf(s any) Validator { return validatorBounded(s, 0) }

func validatorBounded(s any, depth int) Validator {
	if s == nil || depth > maxStoreUnwrapDepth {
		return nil
	}
	if vr, ok := s.(ValidatorReporter); ok {
		if v := NormalizeValidator(vr.Validator()); v != nil {
			return v
		}
	}
	if cr, hasRestrictor := s.(CapabilityRestrictor); hasRestrictor {
		if cr.CapabilityRestrictions()&(RestrictRawUnwrap|RestrictAll) != 0 {
			return nil
		}
	}
	if u, ok := s.(StoreUnwrapper); ok {
		if next := u.UnwrapStore(); next != nil {
			if v := validatorBounded(next, depth+1); v != nil {
				return v
			}
		}
	}
	if du, ok := s.(DecoratorUnwrapper); ok {
		if next := du.UnwrapDecorator(); next != nil {
			if v := validatorBounded(next, depth+1); v != nil {
				return v
			}
		}
	}
	return nil
}

// StoreIdentityReporter is optionally implemented by stores whose shallow views
// (such as validator-bound clones) share one underlying storage state so
// [Migrate] detects self-migration across views.
type StoreIdentityReporter interface {
	StoreIdentity() StoreID
}

// StoreRegion identifies a key-prefix subtree within an underlying storage
// identity token so [Migrate] distinguishes disjoint namespace views on a
// shared store from overlapping or identical store views.
type StoreRegion struct {
	Store  StoreID
	Prefix string
}

// StoreRegionReporter is optionally implemented by namespace-projecting or
// partitioned store decorators that scope operations to key-prefix subtrees or
// member stores without exposing raw [StoreUnwrapper] access.
type StoreRegionReporter interface {
	StoreRegions() []StoreRegion
}

// SlotIdentity uniquely identifies a concrete reference slot `(Store, FullName)`
// across partitioned, namespaced, and validator-decorated reference views.
type SlotIdentity struct {
	Store    StoreID
	FullName string
}

// SlotIdentityResolver is optionally implemented by namespace-projecting or
// partitioned [Store] decorators to map a view-relative rawName to its backing
// [SlotIdentity] without exposing raw [StoreUnwrapper] access.
type SlotIdentityResolver interface {
	ResolveSlotIdentity(rawName string) SlotIdentity
}

// CoordinationHold represents an external repository/maintenance coordination
// lock hold supplied by the caller across reference batches, history mutations,
// or expiry without the reference store acquiring a nested hold.
type CoordinationHold interface {
	Active() bool
}

// BatchCoordinator is optionally implemented by directory-coordinated reference
// stores (such as gitdir.ReferenceStore) so outer assembly layers can acquire
// shared mutation coordination after running [PhasePreparing] and before
// inspecting reference, history, or worktree state.
type BatchCoordinator interface {
	AcquireBatchCoordination(ctx context.Context, lockTimeout opt.Val[time.Duration]) (context.Context, func(), error)
}

// StoreBoundCoordinationHold is optionally implemented by a [CoordinationHold]
// (such as an object-store maintenance hold) that validates ownership against a
// configured store owner token.
type StoreBoundCoordinationHold interface {
	CoordinationHold
	ValidateForStore(owner StoreID) error
}

type coordinationHoldKey struct{}

// WithCoordinationHold attaches hold to ctx so reference batches, transfers, and
// history expiry verify that the supplied hold remains active through durable
// completion without requesting a nested hold.
func WithCoordinationHold(ctx context.Context, hold CoordinationHold) context.Context {
	if ctx == nil {
		panic("reference: nil context.Context in WithCoordinationHold is misuse")
	}
	return context.WithValue(ctx, coordinationHoldKey{}, hold)
}

// CoordinationHoldFromContext extracts a [CoordinationHold] previously attached
// via [WithCoordinationHold], if any.
func CoordinationHoldFromContext(ctx context.Context) (CoordinationHold, bool) {
	if ctx == nil {
		return nil, false
	}
	hold, ok := ctx.Value(coordinationHoldKey{}).(CoordinationHold)
	if !ok || hold == nil {
		return nil, false
	}
	return hold, true
}

// CheckCoordinationHold verifies any [CoordinationHold] attached to ctx (or fails
// when requireHold is true and none is attached), translating object-store lock
// fence failures into [*LockHeldError] so [ErrLockHeld] remains distinct from
// [object.ErrLockHeld].
func CheckCoordinationHold(ctx context.Context, owner StoreID, requireHold bool) error {
	hold, ok := CoordinationHoldFromContext(ctx)
	if !ok {
		if requireHold {
			return &CapabilityUnavailableError{
				Capability: "coordination-hold",
				Subject:    "reference-coordination",
			}
		}
		return nil
	}
	if sb, ok := hold.(StoreBoundCoordinationHold); ok && owner.IsSet() {
		if err := sb.ValidateForStore(owner); err != nil {
			if errors.Is(err, object.ErrLockHeld) {
				return &LockHeldError{
					Resource: "coordination-hold",
					Cause:    errors.New(err.Error()),
				}
			}
			if errors.Is(err, object.ErrCapabilityUnavailable) {
				return &CapabilityUnavailableError{
					Capability: "coordination-hold",
					Subject:    err.Error(),
				}
			}
			return err
		}
	}
	if !hold.Active() {
		return &LockHeldError{Resource: "coordination-hold"}
	}
	return nil
}

// CheckCoordinationHolds verifies any [CoordinationHold] attached to ctx
// against each distinct non-zero owner in owners (or once with a zero owner
// when no non-zero owner is supplied), requiring an active hold when
// isMaintenance is true.
func CheckCoordinationHolds(ctx context.Context, isMaintenance bool, owners ...StoreID) error {
	var seen []StoreID
	checked := false
	for _, owner := range owners {
		if !owner.IsSet() {
			continue
		}
		if slices.Contains(seen, owner) {
			continue
		}
		seen = append(seen, owner)
		checked = true
		if err := CheckCoordinationHold(ctx, owner, isMaintenance); err != nil {
			return err
		}
	}
	if !checked {
		return CheckCoordinationHold(ctx, StoreID{}, isMaintenance)
	}
	return nil
}

func checkContext(ctx context.Context) error {
	if ctx == nil {
		panic("reference: nil context.Context is misuse")
	}
	return ctx.Err()
}

// AcquireChannelLock acquires an in-process 1-buffered channel mutex within
// waitBound, checking context cancellation up front, attempting a non-blocking
// send first, and returning a sync.Once-guarded release function.
func AcquireChannelLock(ctx context.Context, ch chan struct{}, waitBound time.Duration, resource, path string) (func(), error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	select {
	case ch <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() { <-ch })
		}, nil
	default:
	}
	if waitBound <= 0 {
		return nil, &LockHeldError{
			Resource: resource,
			Path:     path,
		}
	}
	timer := time.NewTimer(waitBound)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case ch <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() { <-ch })
		}, nil
	case <-timer.C:
		return nil, &LockHeldError{
			Resource: resource,
			Path:     path,
		}
	}
}

// ExtraRootSource is optionally implemented by reference stores (such as files
// stores holding active transfer temporaries or unreferenced log files) that
// expose additional non-null object roots to [NewRootSource] without listing
// them as ordinary references.
type ExtraRootSource interface {
	ExtraRoots(ctx context.Context) ([]object.ID, error)
}

// ObjectIndexReader is optionally implemented by reference stores that maintain
// an inverted object-to-reference index.
type ObjectIndexReader interface {
	RefsForObject(ctx context.Context, id object.ID) ([]Name, error)
}

// StoreUnwrapper unwraps a single-base [Store] decorator.
type StoreUnwrapper interface {
	UnwrapStore() Store
}

// DecoratorUnwrapper unwraps a non-[Store] capability decorator (such as a
// standalone [Updater] wrapper) so [UnwrapAs] and [ValidatorOf] preserve
// underlying capabilities.
type DecoratorUnwrapper interface {
	UnwrapDecorator() any
}

// StoreDecorator is an embeddable base for [Store] decorators that preserves
// underlying capabilities via [UnwrapAs] and forwards standard methods to Base.
type StoreDecorator struct {
	Base Store
}

// UnwrapStore returns d.Base for capability traversal via [UnwrapAs].
func (d StoreDecorator) UnwrapStore() Store { return d.Base }

// Format delegates [object.Formatter.Format] to d.Base.
func (d StoreDecorator) Format() object.Format { return d.Base.Format() }

// Lookup delegates [Reader.Lookup] to d.Base.
func (d StoreDecorator) Lookup(ctx context.Context, name Name) (Value, error) {
	return d.Base.Lookup(ctx, name)
}

// Each delegates [Scanner.Each] to d.Base.
func (d StoreDecorator) Each(ctx context.Context, prefix string, fn func(Ref) error) error {
	return d.Base.Each(ctx, prefix, fn)
}

// Update delegates [Updater.Update] to d.Base.
func (d StoreDecorator) Update(ctx context.Context, batch Batch) (BatchResult, error) {
	return d.Base.Update(ctx, batch)
}

// CapabilityInterceptor is optionally implemented by a [Store] decorator to
// supply decorated adapters for optional capabilities implemented by its
// underlying store before [UnwrapAs] falls through to [StoreUnwrapper].
type CapabilityInterceptor interface {
	InterceptedCapabilities() []any
}

// CapabilityRestriction is a bitmask of capability classes that a decorator
// withholds from [UnwrapAs], [RawView], [RawSource], and [ValidatorOf] beneath
// the decorator boundary.
//
// Any non-zero mask implicitly withholds concrete (non-interface) target types
// so concrete backing stores cannot bypass method-class guards; [RestrictConcrete]
// withholds only concrete target types.
type CapabilityRestriction uint8

const (
	// RestrictNone imposes no capability unwrap restrictions.
	RestrictNone CapabilityRestriction = 0
	// RestrictConcrete withholds only non-interface (concrete) target types.
	RestrictConcrete CapabilityRestriction = 1 << 0
	// RestrictMutations withholds reference, reflog, partition-overlay, and
	// storage-compaction mutation capabilities (Update, UpdateWithLog,
	// AppendHistory, ImportHistory, DeleteHistory, TransferHistory,
	// SetHistory, BindPeers, OverlayBatch, OverlayBatchWithLog,
	// OverlayTransfer, PackRefs, Compact, CleanUnlisted).
	RestrictMutations CapabilityRestriction = 1 << 1
	// RestrictReads withholds reference and reflog read capabilities
	// (Lookup, Each, EachPeeled, RefsForObject, History, HasHistory,
	// HistoryNames).
	RestrictReads CapabilityRestriction = 1 << 2
	// RestrictLookupAndHistory withholds single-reference lookup and history
	// lookup/existence capabilities (Lookup, History, HasHistory) while
	// allowing prefix scans and history listing to unwrap.
	RestrictLookupAndHistory CapabilityRestriction = 1 << 3
	// RestrictRawUnwrap withholds unfiltered store, validator, and decorator
	// escape hatches (RawStore, RawSource, WithValidator, UnwrapStore,
	// UnwrapDecorator, Validator).
	RestrictRawUnwrap CapabilityRestriction = 1 << 4
	// RestrictAll withholds all capability unwrapping beneath the decorator.
	RestrictAll CapabilityRestriction = 1 << 7
)

// Has reports whether r contains every bit in mask (and mask is non-zero).
func (r CapabilityRestriction) Has(mask CapabilityRestriction) bool {
	return mask != 0 && r&mask == mask
}

// String formats r as "none", "all", or "|"-joined restriction names.
func (r CapabilityRestriction) String() string {
	if r == RestrictNone {
		return "none"
	}
	if r == RestrictAll {
		return "all"
	}
	var parts []string
	var known CapabilityRestriction
	for _, entry := range [...]struct {
		bit  CapabilityRestriction
		name string
	}{
		{RestrictConcrete, "concrete"},
		{RestrictMutations, "mutations"},
		{RestrictReads, "reads"},
		{RestrictLookupAndHistory, "lookup-and-history"},
		{RestrictRawUnwrap, "raw-unwrap"},
		{RestrictAll, "all"},
	} {
		known |= entry.bit
		if r&entry.bit != 0 {
			parts = append(parts, entry.name)
		}
	}
	if extra := r &^ known; extra != 0 {
		parts = append(parts, "0x"+strconv.FormatUint(uint64(extra), 16))
	}
	return strings.Join(parts, "|")
}

// CapabilityRestrictor is optionally implemented by a [Store], [Source], or
// [Updater] decorator to declare which capability classes [UnwrapAs] must
// withhold beneath the decorator.
type CapabilityRestrictor interface {
	CapabilityRestrictions() CapabilityRestriction
}

func targetRestricted[T any](mask CapabilityRestriction) bool {
	if mask == RestrictNone {
		return false
	}
	if mask&RestrictAll != 0 {
		return true
	}
	var zero T
	if any(zero) != nil {
		// T is a non-interface (concrete) type; any active restriction withholds it
		// so concrete backing stores cannot bypass method-class guards.
		return true
	}
	if mask&^RestrictConcrete == 0 {
		return false
	}
	return interfaceMatchesRestriction(reflect.TypeFor[T](), mask)
}

func interfaceMatchesRestriction(t reflect.Type, mask CapabilityRestriction) bool {
	if t == nil || t.Kind() != reflect.Interface {
		return true
	}
	if mask&RestrictMutations != 0 {
		for _, methodName := range [...]string{
			"Update",
			"UpdateWithLog",
			"AppendHistory",
			"ImportHistory",
			"DeleteHistory",
			"TransferHistory",
			"SetHistory",
			"BindPeers",
			"OverlayBatch",
			"OverlayBatchWithLog",
			"OverlayTransfer",
			"PackRefs",
			"Compact",
			"CleanUnlisted",
		} {
			if _, ok := t.MethodByName(methodName); ok {
				return true
			}
		}
	}
	if mask&RestrictReads != 0 {
		for _, methodName := range [...]string{
			"Lookup",
			"Each",
			"EachPeeled",
			"RefsForObject",
			"History",
			"HasHistory",
			"HistoryNames",
		} {
			if _, ok := t.MethodByName(methodName); ok {
				return true
			}
		}
	}
	if mask&RestrictLookupAndHistory != 0 {
		for _, methodName := range [...]string{
			"Lookup",
			"History",
			"HasHistory",
		} {
			if _, ok := t.MethodByName(methodName); ok {
				return true
			}
		}
	}
	if mask&RestrictRawUnwrap != 0 {
		for _, methodName := range [...]string{
			"RawStore",
			"RawSource",
			"WithValidator",
			"UnwrapStore",
			"UnwrapDecorator",
			"Validator",
		} {
			if _, ok := t.MethodByName(methodName); ok {
				return true
			}
		}
	}
	return false
}

// UnwrapAs traverses [CapabilityInterceptor], [StoreUnwrapper], and
// [DecoratorUnwrapper] chains up to a bounded depth to discover an optional
// capability T while respecting [CapabilityRestrictor] guards.
func UnwrapAs[T any](s any) (T, bool) { return unwrapBounded[T](s, 0) }

func unwrapBounded[T any](s any, depth int) (T, bool) {
	var zero T
	if s == nil || depth > maxStoreUnwrapDepth {
		return zero, false
	}
	if matched, ok := s.(T); ok {
		return matched, true
	}
	if ci, ok := s.(CapabilityInterceptor); ok {
		for _, capVal := range ci.InterceptedCapabilities() {
			if capVal != nil {
				if matched, ok := capVal.(T); ok {
					return matched, true
				}
			}
		}
	}
	if cr, hasRestrictor := s.(CapabilityRestrictor); hasRestrictor {
		if mask := cr.CapabilityRestrictions(); mask != RestrictNone && targetRestricted[T](mask) {
			return zero, false
		}
	}
	if u, ok := s.(StoreUnwrapper); ok {
		if next := u.UnwrapStore(); next != nil {
			if matched, ok := unwrapBounded[T](next, depth+1); ok {
				return matched, true
			}
		}
	}
	if du, ok := s.(DecoratorUnwrapper); ok {
		if next := du.UnwrapDecorator(); next != nil {
			if matched, ok := unwrapBounded[T](next, depth+1); ok {
				return matched, true
			}
		}
	}
	return zero, false
}

// SameUnderlyingStore reports whether a and b share any overlapping underlying
// storage identity region.
func SameUnderlyingStore(a, b any) bool {
	regionsA := CollectStoreRegions(a)
	regionsB := CollectStoreRegions(b)
	for _, ra := range regionsA {
		if !ra.Store.IsSet() {
			continue
		}
		for _, rb := range regionsB {
			if !rb.Store.IsSet() {
				continue
			}
			if ra.Store == rb.Store && (strings.HasPrefix(ra.Prefix, rb.Prefix) || strings.HasPrefix(rb.Prefix, ra.Prefix)) {
				return true
			}
		}
	}
	return false
}

// CollectStoreRegions extracts the underlying storage identity regions covered
// by s across [StoreRegionReporter], [StoreIdentityReporter],
// [StoreUnwrapper], and [DecoratorUnwrapper] views up to a bounded depth.
func CollectStoreRegions(s any) []StoreRegion {
	return collectStoreRegions(s, 0, nil)
}

func collectStoreRegions(s any, depth int, out []StoreRegion) []StoreRegion {
	if s == nil {
		return out
	}
	if rr, ok := s.(StoreRegionReporter); ok {
		if regs := rr.StoreRegions(); len(regs) > 0 {
			return append(out, regs...)
		}
	}
	hasExplicitID := false
	if ir, ok := s.(StoreIdentityReporter); ok {
		if id := ir.StoreIdentity(); id.IsSet() {
			out = append(out, StoreRegion{Store: id})
			hasExplicitID = true
		}
	}
	if depth < maxStoreUnwrapDepth {
		if u, ok := s.(StoreUnwrapper); ok {
			if next := u.UnwrapStore(); next != nil {
				return collectStoreRegions(next, depth+1, out)
			}
		}
		if du, ok := s.(DecoratorUnwrapper); ok {
			if next := du.UnwrapDecorator(); next != nil {
				return collectStoreRegions(next, depth+1, out)
			}
		}
	}
	if !hasExplicitID {
		if fb := fallbackStoreID(s); fb.IsSet() {
			out = append(out, StoreRegion{Store: fb})
		}
	}
	return out
}

func sameAnyToken(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return reflect.ValueOf(a).Comparable() && reflect.ValueOf(b).Comparable() && a == b
}

// ResolveSlotIdentity resolves rawName on s to a comparable [SlotIdentity]
// across [StoreUnwrapper], [DecoratorUnwrapper], [RawViewProvider], and
// [SlotIdentityResolver] layers.
func ResolveSlotIdentity(s Scanner, rawName string) SlotIdentity {
	if s == nil {
		return SlotIdentity{FullName: rawName}
	}
	var cur any = s
	var outerID StoreID
	unwrappedRaw := false
	for range maxStoreUnwrapDepth {
		if cur == nil {
			break
		}
		if sr, ok := cur.(SlotIdentityResolver); ok {
			slot := sr.ResolveSlotIdentity(rawName)
			if slot.Store.IsSet() {
				return slot
			}
			if outerID.IsSet() {
				return SlotIdentity{Store: outerID, FullName: slot.FullName}
			}
			return SlotIdentity{FullName: slot.FullName}
		}
		if ir, ok := cur.(StoreIdentityReporter); ok {
			if id := ir.StoreIdentity(); id.IsSet() {
				outerID = id
			}
		}
		if su, ok := cur.(StoreUnwrapper); ok {
			if next := su.UnwrapStore(); next != nil && !sameAnyToken(next, cur) {
				cur = next
				unwrappedRaw = false
				continue
			}
		}
		if du, ok := cur.(DecoratorUnwrapper); ok {
			if next := du.UnwrapDecorator(); next != nil && !sameAnyToken(next, cur) {
				cur = next
				unwrappedRaw = false
				continue
			}
		}
		if !unwrappedRaw {
			if rs, ok := cur.(RawSourceProvider); ok {
				if raw := rs.RawSource(); raw != nil && !sameAnyToken(raw, cur) {
					cur = raw
					unwrappedRaw = true
					continue
				}
			}
			if rv, ok := cur.(RawViewProvider); ok {
				if raw := rv.RawStore(); raw != nil && !sameAnyToken(raw, cur) {
					cur = raw
					unwrappedRaw = true
					continue
				}
			}
		}
		break
	}
	if cur != nil {
		if regs := CollectStoreRegions(cur); len(regs) == 1 && regs[0].Store.IsSet() {
			return SlotIdentity{
				Store:    regs[0].Store,
				FullName: regs[0].Prefix + rawName,
			}
		}
	}
	if sir, ok := UnwrapAs[StoreIdentityReporter](cur); ok {
		if id := sir.StoreIdentity(); id.IsSet() {
			return SlotIdentity{
				Store:    id,
				FullName: rawName,
			}
		}
	}
	if fb := fallbackStoreID(cur); fb.IsSet() {
		return SlotIdentity{
			Store:    fb,
			FullName: rawName,
		}
	}
	if outerID.IsSet() {
		return SlotIdentity{
			Store:    outerID,
			FullName: rawName,
		}
	}
	return SlotIdentity{FullName: rawName}
}

// RootSource yields reachability root object IDs for garbage collection,
// structurally matching [github.com/greatliontech/git-go/object/gc.RootSource].
type RootSource interface {
	Roots(ctx context.Context) ([]object.ID, error)
}

// RootSourceFunc adapts an ordinary function to [RootSource].
type RootSourceFunc func(ctx context.Context) ([]object.ID, error)

// Roots invokes f(ctx), or returns (nil, ctx.Err()) when f is nil.
func (f RootSourceFunc) Roots(ctx context.Context) ([]object.ID, error) {
	if ctx == nil {
		panic("reference: nil context.Context in Roots is misuse")
	}
	if f == nil {
		return nil, ctx.Err()
	}
	return f(ctx)
}

func appendUniqueRoot(seen map[object.ID]struct{}, dst []object.ID, id object.ID) []object.ID {
	if id.IsSet() && !id.IsNull() {
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			dst = append(dst, id)
		}
	}
	return dst
}

func ensureSeenMap(seen map[object.ID]struct{}, dst []object.ID) map[object.ID]struct{} {
	if seen != nil {
		return seen
	}
	m := make(map[object.ID]struct{}, len(dst))
	for _, id := range dst {
		if id.IsSet() && !id.IsNull() {
			m[id] = struct{}{}
		}
	}
	return m
}

// AppendEachRoots scans s via [Scanner.Each] and appends every unique non-null
// direct reference target ID and peeled ID to dst, recording visited IDs in seen.
func AppendEachRoots(ctx context.Context, s Scanner, seen map[object.ID]struct{}, dst []object.ID) ([]object.ID, error) {
	if s == nil {
		panic("reference: nil Scanner in AppendEachRoots is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	seen = ensureSeenMap(seen, dst)
	if err := s.Each(ctx, "", func(ref Ref) error {
		if ref.Broken {
			return &CorruptError{Location: ref.Name, Detail: ref.BrokenDetail}
		}
		if ref.Value.IsDirect() {
			dst = appendUniqueRoot(seen, dst, ref.Value.TargetID())
			if peeled, ok := ref.Value.PeeledID(); ok {
				dst = appendUniqueRoot(seen, dst, peeled)
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return dst, nil
}

// AppendExtraRoots queries s for [ExtraRootSource] via [UnwrapAs] and appends
// every unique non-null extra root ID to dst, recording visited IDs in seen.
func AppendExtraRoots(ctx context.Context, s Scanner, seen map[object.ID]struct{}, dst []object.ID) ([]object.ID, error) {
	if s == nil {
		panic("reference: nil Scanner in AppendExtraRoots is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	seen = ensureSeenMap(seen, dst)
	if er, ok := UnwrapAs[ExtraRootSource](s); ok {
		extra, err := er.ExtraRoots(ctx)
		if err != nil {
			return nil, err
		}
		for _, id := range extra {
			dst = appendUniqueRoot(seen, dst, id)
		}
	}
	return dst, nil
}

// NewRootSource returns a [RootSource] yielding every direct reference
// target ID, peeled ID, and [ExtraRootSource] ID held by s.
func NewRootSource(s Scanner) RootSource {
	if s == nil {
		panic("reference: nil Scanner in NewRootSource is misuse")
	}
	return RootSourceFunc(func(ctx context.Context) ([]object.ID, error) {
		if ctx == nil {
			panic("reference: nil context.Context in Roots is misuse")
		}
		seen := make(map[object.ID]struct{})
		roots, err := AppendEachRoots(ctx, s, seen, nil)
		if err != nil {
			return nil, err
		}
		return AppendExtraRoots(ctx, s, seen, roots)
	})
}

// LookupValidated validates name under v before reading base, and checks any
// returned symbolic target against v's stored-target domain.
func LookupValidated(ctx context.Context, base Reader, v Validator, name Name) (Value, error) {
	if ctx == nil {
		panic("reference: nil context.Context in Lookup is misuse")
	}
	if err := ValidateName(ctx, ValidateOpLookup, name, v); err != nil {
		return Value{}, err
	}
	if err := checkContext(ctx); err != nil {
		return Value{}, err
	}
	val, err := base.Lookup(ctx, name)
	if err != nil {
		return Value{}, err
	}
	if val.IsSymbolic() {
		if err := ValidateStoredSymbolicTarget(ctx, name, val.Target().String(), v); err != nil {
			return Value{}, err
		}
	}
	return val, nil
}

// EachValidated streams base.Each through v's enumerable scan domain, lookup
// name admission, and stored symbolic-target domain, coercing invalid names and
// forbidden stored symbolic targets to Broken entries.
func EachValidated(ctx context.Context, base Scanner, v Validator, prefix string, fn func(Ref) error) error {
	if ctx == nil {
		panic("reference: nil context.Context in Each is misuse")
	}
	if fn == nil {
		panic("reference: nil callback in Each is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	return base.Each(ctx, prefix, func(r Ref) error {
		return validateScannedRef(ctx, v, r, fn)
	})
}

// EachPeeledValidated streams rawEach through prefix filtering and v's
// enumerable scan domain, lookup name admission, and stored symbolic-target
// domain, coercing invalid names and forbidden stored symbolic targets to
// Broken entries while preserving direct peeled target IDs.
func EachPeeledValidated(ctx context.Context, v Validator, prefix string, rawEach func(func(Ref) error) error, fn func(Ref) error) error {
	if ctx == nil {
		panic("reference: nil context.Context in EachPeeled is misuse")
	}
	if rawEach == nil {
		panic("reference: nil rawEach in EachPeeled is misuse")
	}
	if fn == nil {
		panic("reference: nil callback in EachPeeled is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	return rawEach(func(r Ref) error {
		if prefix != "" && !strings.HasPrefix(r.Name, prefix) {
			return nil
		}
		return validateScannedRef(ctx, v, r, fn)
	})
}

func validateScannedRef(ctx context.Context, v Validator, r Ref, fn func(Ref) error) error {
	if !r.Broken && !IncludeInScan(v, r.Name) {
		return nil
	}
	nObj, nErr := NewName(r.Name)
	if nErr != nil {
		detail := r.BrokenDetail
		if detail == "" {
			detail = nErr.Error()
		}
		return fn(Ref{
			Name:         r.Name,
			Broken:       true,
			BrokenDetail: detail,
			RawBytes:     r.RawBytes,
		})
	}
	if vErr := ValidateName(ctx, ValidateOpLookup, nObj, v); vErr != nil {
		if !errors.Is(vErr, ErrInvalidName) {
			return vErr
		}
		detail := r.BrokenDetail
		if detail == "" {
			detail = vErr.Error()
		}
		return fn(Ref{
			Name:         r.Name,
			Broken:       true,
			BrokenDetail: detail,
			RawBytes:     r.RawBytes,
		})
	}
	if r.ValidName.IsZero() {
		r.ValidName = nObj
	}
	if !r.Broken && r.Value.IsSymbolic() {
		if err := ValidateStoredSymbolicTarget(ctx, r.ValidName, r.Value.Target().String(), v); err != nil {
			if !errors.Is(err, ErrCorrupt) {
				return err
			}
			r = Ref{
				Name:         r.Name,
				ValidName:    r.ValidName,
				Broken:       true,
				BrokenDetail: err.Error(),
				RawBytes:     []byte(r.Value.Target().String()),
			}
		}
	}
	return fn(r)
}

// RefsForObjectValidated queries oi for id after format/context admission and
// filters returned names through v's enumerable scan and lookup domains.
func RefsForObjectValidated(ctx context.Context, format object.Format, oi ObjectIndexReader, v Validator, id object.ID) ([]Name, error) {
	if ctx == nil {
		panic("reference: nil context.Context in RefsForObject is misuse")
	}
	if err := object.AdmitLookup(ctx, format, id); err != nil {
		return nil, err
	}
	names, err := oi.RefsForObject(ctx, id)
	if err != nil {
		return nil, err
	}
	if v == nil {
		return names, nil
	}
	out := make([]Name, 0, len(names))
	for _, n := range names {
		if !IncludeInScan(v, n.String()) {
			continue
		}
		if vErr := ValidateName(ctx, ValidateOpLookup, n, v); vErr != nil {
			if errors.Is(vErr, ErrInvalidName) {
				continue
			}
			return nil, vErr
		}
		out = append(out, n)
	}
	return out, nil
}
