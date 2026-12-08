package object

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
)

const maxStoreUnwrapDepth = 64

type (
	// Checker reports whether an object with a given [ID] is held in the store.
	Checker interface {
		Has(ctx context.Context, id ID) (bool, error)
	}
	// Reader resolves an [ID] to a typed [Object] capability.
	Reader interface {
		Object(ctx context.Context, id ID) (Object, error)
	}
	// PrefixResolver resolves a hexadecimal object ID prefix to a unique held [ID].
	PrefixResolver interface {
		ResolvePrefix(ctx context.Context, hexPrefix string) (ID, error)
	}
	// Scanner iterates over every object [ID] held in the store.
	Scanner interface {
		Each(ctx context.Context, fn func(ID) error) error
	}
	// Persister writes one or more [Object] subgraphs into the store.
	Persister interface {
		Persist(ctx context.Context, objs ...Object) error
	}
	// Deleter removes objects with the given [ID]s from a mutable store brick.
	Deleter interface {
		Delete(ctx context.Context, ids ...ID) error
	}
	// Validator checks an unpersisted [Object] against admission policy before persistence.
	Validator interface {
		ValidateObject(ctx context.Context, obj Object) error
	}
	// StoredSizeReader is an optional capability implemented by object readers
	// that report an object's stored on-disk byte size (pack entry byte span or
	// compressed loose-file byte size; 0 for purely in-memory stores).
	StoredSizeReader interface {
		StoredSize(ctx context.Context, id ID) (uint64, error)
	}
	// BoundObjectReader is an optional capability implemented by [Reader]
	// decorators that bind outgoing object references on the returned [Object]
	// directly to a caller-supplied target [Reader] without intermediate
	// re-binding allocations across stacked decorator hops.
	BoundObjectReader interface {
		ObjectBoundTo(ctx context.Context, id ID, bound Reader) (Object, error)
	}
	// Store is the composite capability contract of a readable and writable Git
	// object store.
	Store interface {
		Formatter
		Checker
		Reader
		PrefixResolver
		Scanner
		Persister
	}
	// ReaderDecorator is an embeddable base for Reader decorators that forwards
	// StoreUnwrapper to Base without advertising capabilities Base lacks.
	ReaderDecorator struct {
		Base Reader
	}
	// StoreUnwrapper is implemented by [Reader] and [Store] decorators to expose
	// the immediate underlying [Reader] for capability discovery.
	StoreUnwrapper interface {
		UnwrapStore() Reader
	}
	// AnyUnwrapper is implemented by non-Reader capability decorators (such as a
	// Persister-only decorator) so [UnwrapAs] advances one decorator hop to the
	// underlying target before falling back to [UnwrapStore].
	AnyUnwrapper interface {
		UnwrapDecorator() any
	}
	// CapabilityInterceptor is optionally implemented by a decorator to supply
	// decorated adapters for optional capabilities before [UnwrapAs] delegates
	// to [StoreUnwrapper].
	CapabilityInterceptor interface {
		InterceptedCapabilities() []any
	}
	// MemberReaderProvider exposes the ordered read-only member tiers of a
	// composite Reader (such as a multi-tier union or directory store) for
	// explicit read-path inspection without exposing fallback tiers to capability
	// unwrapping via [UnwrapAs].
	MemberReaderProvider interface {
		MemberReaders() []Reader
	}
	// ContextMemberReaderProvider is an optional context-aware extension of
	// [MemberReaderProvider] implemented by dynamic unions and decorators whose
	// member tier resolution may inspect storage or return errors under ctx.
	ContextMemberReaderProvider interface {
		MemberReadersContext(ctx context.Context) ([]Reader, error)
	}
	// BoundReaderProvider is implemented by [Object] values and wrappers that
	// carry an explicit bound [Reader] so [BoundReader] preserves outer reader
	// decorator chains before unwrapping inner [Object] layers.
	BoundReaderProvider interface {
		BoundReader() Reader
	}
)

func checkIDFormat(expectedFormat Format, id ID) error {
	if !expectedFormat.Valid() {
		return &InvalidIDError{Format: expectedFormat}
	}
	if id.IsSet() && id.Format() != expectedFormat {
		return &FormatMismatchError{Expected: expectedFormat, Actual: id.Format(), ID: id}
	}
	return nil
}

// ValidateLookupID checks that expectedFormat is valid and that id is set,
// non-null, and matches expectedFormat.
func ValidateLookupID(expectedFormat Format, id ID) error {
	if err := checkIDFormat(expectedFormat, id); err != nil {
		return err
	}
	if !id.IsSet() || id.IsNull() {
		return &InvalidLookupArgumentError{ID: id}
	}
	return nil
}

// AdmitLookup validates id against expectedFormat via [ValidateLookupID] and
// checks ctx for cancellation.
func AdmitLookup(ctx context.Context, expectedFormat Format, id ID) error {
	if err := ValidateLookupID(expectedFormat, id); err != nil {
		return err
	}
	return checkContext(ctx)
}

// ValidatePrefix checks that expectedFormat is valid and that prefix consists
// solely of ASCII hexadecimal digits not exceeding expectedFormat.HexSize().
func ValidatePrefix(expectedFormat Format, prefix string) error {
	if !expectedFormat.Valid() {
		return &InvalidIDError{Format: expectedFormat}
	}
	if len(prefix) > expectedFormat.HexSize() {
		return &InvalidPrefixError{Format: expectedFormat, Prefix: prefix}
	}
	for i := 0; i < len(prefix); i++ {
		c := prefix[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return &InvalidPrefixError{Format: expectedFormat, Prefix: prefix}
		}
	}
	return nil
}

// AdmitPrefix validates prefix against expectedFormat via [ValidatePrefix] and
// checks ctx for cancellation.
func AdmitPrefix(ctx context.Context, expectedFormat Format, prefix string) error {
	if err := ValidatePrefix(expectedFormat, prefix); err != nil {
		return err
	}
	return checkContext(ctx)
}

// AdmitResolvePrefix validates prefix against expectedFormat and minHexLen,
// checks ctx for cancellation, and returns the lowercase-normalized prefix.
func AdmitResolvePrefix(ctx context.Context, expectedFormat Format, minHexLen int, prefix string) (string, error) {
	if err := ValidatePrefix(expectedFormat, prefix); err != nil {
		return "", err
	}
	if minHexLen > 0 && len(prefix) < minHexLen {
		return "", &InvalidPrefixError{Format: expectedFormat, Prefix: prefix}
	}
	if err := checkContext(ctx); err != nil {
		return "", err
	}
	return strings.ToLower(prefix), nil
}

// NormalizeIDSet returns a deduplicated, canonically sorted copy of ids, or nil
// when ids is empty.
func NormalizeIDSet(ids []ID) []ID {
	if len(ids) == 0 {
		return nil
	}
	out := make([]ID, 0, len(ids))
	seen := make(map[ID]struct{}, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	SortIDs(out)
	return out
}

// UnwrapStore implements [StoreUnwrapper] by returning d.Base.
func (d ReaderDecorator) UnwrapStore() Reader { return d.Base }

// MatchesPrefix reports whether id is set and its hexadecimal representation
// begins with prefix (case-insensitively).
func MatchesPrefix(id ID, prefix string) bool {
	if !id.IsSet() {
		return false
	}
	if prefix == "" {
		return true
	}
	hexStr := id.String()
	return len(prefix) <= len(hexStr) && strings.EqualFold(hexStr[:len(prefix)], prefix)
}

// UnwrapStore returns the immediate underlying [Reader] if s implements
// [StoreUnwrapper], or nil otherwise.
func UnwrapStore(s any) Reader {
	if u, ok := s.(StoreUnwrapper); ok {
		return u.UnwrapStore()
	}
	return nil
}

// BoundReader returns the outermost [Reader] bound to obj, checking
// [BoundReaderProvider] at each wrapper layer before advancing via
// UnwrapObject() up to a bounded depth, and returning nil for standalone
// in-memory objects or nil inputs.
func BoundReader(obj Object) Reader {
	cur := obj
	for depth := 0; cur != nil && depth <= maxStoreUnwrapDepth; depth++ {
		if br, ok := cur.(BoundReaderProvider); ok {
			if r := br.BoundReader(); r != nil {
				return r
			}
		}
		u, ok := cur.(interface{ UnwrapObject() Object })
		if !ok {
			return nil
		}
		cur = u.UnwrapObject()
	}
	return nil
}

// SameReader reports whether a and b are non-nil comparable [Reader] values
// holding the identical dynamic value.
func SameReader(a, b Reader) bool {
	if a == nil || b == nil {
		return false
	}
	return sameComparableValue(a, b)
}

// HasAuthoritativeReader reports whether obj's bound [Reader] chain reaches a
// non-substituting reader matching match without crossing an active replacement
// boundary ([CapabilityRestrictor] withholding [RestrictAccelerators]) or a
// hash-format translation boundary.
func HasAuthoritativeReader(obj Object, match func(Reader) bool) bool {
	if obj == nil || match == nil {
		return false
	}
	objFmt := obj.Format()
	cur := BoundReader(obj)
	for depth := 0; cur != nil && depth <= maxStoreUnwrapDepth; depth++ {
		if f, ok := cur.(Formatter); ok && f.Format().Valid() && objFmt.Valid() && f.Format() != objFmt {
			return false
		}
		if match(cur) {
			return true
		}
		if cr, hasRestrictor := cur.(CapabilityRestrictor); hasRestrictor {
			if cr.CapabilityRestrictions()&(RestrictAccelerators|RestrictAll) != 0 {
				return false
			}
		}
		if au, ok := cur.(AnyUnwrapper); ok {
			if next, ok := au.UnwrapDecorator().(Reader); ok && next != nil && !sameComparableValue(next, cur) {
				cur = next
				continue
			}
		}
		next := UnwrapStore(cur)
		if next == nil || sameComparableValue(next, cur) {
			return false
		}
		cur = next
	}
	return false
}

type suppressPromisorFetchKey struct{}

// WithoutPromisorFetch returns a derived context that suppresses on-demand
// remote promisor hydration during local presence, size, reachability, and
// admission checks.
func WithoutPromisorFetch(ctx context.Context) context.Context {
	if ctx == nil {
		panic("object: nil context.Context in WithoutPromisorFetch is misuse")
	}
	return context.WithValue(ctx, suppressPromisorFetchKey{}, true)
}

// IsPromisorFetchSuppressed reports whether ctx suppresses on-demand remote
// promisor hydration via [WithoutPromisorFetch].
func IsPromisorFetchSuppressed(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	suppressed, _ := ctx.Value(suppressPromisorFetchKey{}).(bool)
	return suppressed
}

// CapabilityRestriction is a bitmask of capability classes that a decorator
// withholds from [UnwrapAs] beneath the decorator boundary.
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
	// RestrictUnvalidatedWrites withholds raw object, pack, and shallow write
	// capabilities (Persist, PersistPromisor, PublishPack, PublishPackStream,
	// PublishIndexedPack, PublishIndexedPackStream, ChangeShallow,
	// WriteLooseObject, WriteAndPublishPack, WriteSplitPacks).
	RestrictUnvalidatedWrites CapabilityRestriction = 1 << 1
	// RestrictDeletes withholds object deletion, pack/MIDX retirement, and
	// promisor eviction capabilities (Delete, DeleteLoose, RetirePack,
	// RetireActive, EvictPromisor).
	RestrictDeletes CapabilityRestriction = 1 << 2
	// RestrictMaintenance withholds derived-index and mtime maintenance
	// mutation capabilities (WriteCommitGraph, WriteLocked, UpdateLooseAge,
	// BumpPackModTime).
	RestrictMaintenance CapabilityRestriction = 1 << 3
	// RestrictAccelerators withholds raw topology, reachability, stored-entry,
	// pack-chunk, and stored-size accelerators.
	RestrictAccelerators CapabilityRestriction = 1 << 4
	// RestrictRawPackAccess withholds raw unverified or untranslated pack
	// chunk and stored-entry read capabilities (PlanPackChunks, OpenPackChunk,
	// ReadStoredEntry).
	RestrictRawPackAccess CapabilityRestriction = 1 << 5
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
		{RestrictUnvalidatedWrites, "unvalidated-writes"},
		{RestrictDeletes, "deletes"},
		{RestrictMaintenance, "maintenance"},
		{RestrictAccelerators, "accelerators"},
		{RestrictRawPackAccess, "raw-pack-access"},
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

// CapabilityRestrictor is optionally implemented by a decorator to declare
// which capability classes [UnwrapAs] must withhold beneath the decorator.
type CapabilityRestrictor interface {
	CapabilityRestrictions() CapabilityRestriction
}

// GuardedCapability pairs an intercepted capability value with a
// [CapabilityRestriction] mask enforced before matching Value.
type GuardedCapability struct {
	Value        any
	Restrictions CapabilityRestriction
}

// GuardedCapabilityInterceptor is optionally implemented by composite
// decorators whose intercepted capability candidates carry per-candidate
// [CapabilityRestriction] guards. When a decorator implements both
// [GuardedCapabilityInterceptor] and [CapabilityInterceptor], capability
// walkers consult [GuardedCapabilityInterceptor] exclusively.
type GuardedCapabilityInterceptor interface {
	GuardedInterceptedCapabilities() []GuardedCapability
}

// UnwrapGuardedCapability peels any [GuardedCapability] or [*GuardedCapability]
// layers around capVal and returns the underlying candidate value together with
// its accumulated [CapabilityRestriction] mask. A typed-nil [*GuardedCapability]
// returns (nil, accumulatedMask). Exceeding the bounded nesting limit fails
// closed by returning (nil, [RestrictAll]).
func UnwrapGuardedCapability(capVal any) (any, CapabilityRestriction) {
	var mask CapabilityRestriction
	for depth := 0; depth <= maxStoreUnwrapDepth; depth++ {
		switch gc := capVal.(type) {
		case GuardedCapability:
			mask |= gc.Restrictions
			capVal = gc.Value
		case *GuardedCapability:
			if gc == nil {
				return nil, mask
			}
			mask |= gc.Restrictions
			capVal = gc.Value
		default:
			return capVal, mask
		}
	}
	return nil, RestrictAll
}

// UnwrapAs walks the decorator chain starting at s and returns the first layer
// assignable to T, respecting [GuardedCapabilityInterceptor],
// [CapabilityInterceptor], [ValidatorReporter], and [CapabilityRestrictor]
// guards.
func UnwrapAs[T any](s any) (T, bool) { return asBounded[T](s, 0) }
func asBounded[T any](s any, depth int) (T, bool) {
	var zero T
	if s == nil || depth > maxStoreUnwrapDepth {
		return zero, false
	}
	if matched, ok := s.(T); ok {
		return matched, true
	}
	if gci, ok := s.(GuardedCapabilityInterceptor); ok {
		for _, gc := range gci.GuardedInterceptedCapabilities() {
			val, mask := UnwrapGuardedCapability(gc)
			if val == nil || (mask != RestrictNone && targetRestricted[T](mask)) {
				continue
			}
			if matched, ok := val.(T); ok {
				return matched, true
			}
		}
	} else if ci, ok := s.(CapabilityInterceptor); ok {
		for _, capVal := range ci.InterceptedCapabilities() {
			if capVal == nil {
				continue
			}
			val, mask := UnwrapGuardedCapability(capVal)
			if val == nil || (mask != RestrictNone && targetRestricted[T](mask)) {
				continue
			}
			if matched, ok := val.(T); ok {
				return matched, true
			}
		}
	}
	var mask CapabilityRestriction
	if vr, hasValidator := s.(ValidatorReporter); hasValidator && normalizeValidator(vr.Validator()) != nil {
		mask |= RestrictConcrete | RestrictUnvalidatedWrites
	}
	if cr, hasRestrictor := s.(CapabilityRestrictor); hasRestrictor {
		mask |= cr.CapabilityRestrictions()
	}
	if mask != RestrictNone && targetRestricted[T](mask) {
		return zero, false
	}
	if au, ok := s.(AnyUnwrapper); ok {
		if next := au.UnwrapDecorator(); next != nil {
			return asBounded[T](next, depth+1)
		}
	}
	if next := UnwrapStore(s); next != nil {
		return asBounded[T](next, depth+1)
	}
	return zero, false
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
	if mask&RestrictUnvalidatedWrites != 0 {
		for _, methodName := range [...]string{
			"Persist",
			"PersistPromisor",
			"PublishPack",
			"PublishPackStream",
			"PublishIndexedPack",
			"PublishIndexedPackStream",
			"ChangeShallow",
			"WriteLooseObject",
			"WriteAndPublishPack",
			"WriteSplitPacks",
		} {
			if _, ok := t.MethodByName(methodName); ok {
				return true
			}
		}
	}
	if mask&RestrictDeletes != 0 {
		for _, methodName := range [...]string{
			"Delete",
			"DeleteLoose",
			"RetirePack",
			"RetireActive",
			"EvictPromisor",
		} {
			if _, ok := t.MethodByName(methodName); ok {
				return true
			}
		}
	}
	if mask&RestrictMaintenance != 0 {
		for _, methodName := range [...]string{
			"WriteCommitGraph",
			"WriteLocked",
			"UpdateLooseAge",
			"BumpPackModTime",
		} {
			if _, ok := t.MethodByName(methodName); ok {
				return true
			}
		}
	}
	if mask&RestrictAccelerators != 0 {
		for _, methodName := range [...]string{
			"CommitterTime",
			"CommitGeneration",
			"MayContainChangedPath",
			"AccelerateObjectWalk",
			"AccelerateObjectWalkPreWalk",
			"ComputeReachability",
			"ReadStoredEntry",
			"PlanPackChunks",
			"OpenPackChunk",
			"StoredSize",
		} {
			if _, ok := t.MethodByName(methodName); ok {
				return true
			}
		}
	}
	if mask&RestrictRawPackAccess != 0 {
		for _, methodName := range [...]string{
			"PlanPackChunks",
			"OpenPackChunk",
			"ReadStoredEntry",
		} {
			if _, ok := t.MethodByName(methodName); ok {
				return true
			}
		}
	}
	return false
}

var (
	validatorCapHooksMu        sync.RWMutex
	storeValidatorCapHooks     []func(base, wrapped Store, v Validator) []any
	persisterValidatorCapHooks []func(base, wrapped Persister, checker Checker, v Validator) []any
)

// RegisterValidatorCapabilities registers an extension hook invoked by
// [WrapValidator] and [BuildValidatorCapabilities] to supply validated
// capability adapters (such as shallow-boundary and indexed-pack publication
// wrappers) via [CapabilityInterceptor].
func RegisterValidatorCapabilities(fn func(base, wrapped Store, v Validator) []any) {
	if fn == nil {
		panic("object: nil hook in RegisterValidatorCapabilities is misuse")
	}
	validatorCapHooksMu.Lock()
	storeValidatorCapHooks = append(storeValidatorCapHooks, fn)
	validatorCapHooksMu.Unlock()
}

// RegisterPersisterValidatorCapabilities registers an extension hook invoked by
// [WrapPersisterValidator] and [BuildPersisterValidatorCapabilities] to supply
// validated capability adapters on decorated [Persister] values via
// [CapabilityInterceptor].
func RegisterPersisterValidatorCapabilities(fn func(base, wrapped Persister, checker Checker, v Validator) []any) {
	if fn == nil {
		panic("object: nil hook in RegisterPersisterValidatorCapabilities is misuse")
	}
	validatorCapHooksMu.Lock()
	persisterValidatorCapHooks = append(persisterValidatorCapHooks, fn)
	validatorCapHooksMu.Unlock()
}

// BuildValidatorCapabilities invokes all hooks registered via
// [RegisterValidatorCapabilities] to construct validated capability adapters
// over base for wrapped and v.
func BuildValidatorCapabilities(base, wrapped Store, v Validator) []any {
	v = normalizeValidator(v)
	if base == nil || v == nil {
		return nil
	}
	validatorCapHooksMu.RLock()
	hooks := slices.Clone(storeValidatorCapHooks)
	validatorCapHooksMu.RUnlock()
	var caps []any
	for _, fn := range hooks {
		caps = append(caps, fn(base, wrapped, v)...)
	}
	return caps
}

// BuildPersisterValidatorCapabilities invokes all hooks registered via
// [RegisterPersisterValidatorCapabilities] to construct validated capability
// adapters over base for wrapped, checker, and v.
func BuildPersisterValidatorCapabilities(base, wrapped Persister, checker Checker, v Validator) []any {
	v = normalizeValidator(v)
	if base == nil || v == nil {
		return nil
	}
	validatorCapHooksMu.RLock()
	hooks := slices.Clone(persisterValidatorCapHooks)
	validatorCapHooksMu.RUnlock()
	var caps []any
	for _, fn := range hooks {
		caps = append(caps, fn(base, wrapped, checker, v)...)
	}
	return caps
}

type chainedValidator struct {
	first  Validator
	second Validator
}

func (c chainedValidator) ValidateObject(ctx context.Context, obj Object) error {
	if err := c.first.ValidateObject(ctx, obj); err != nil {
		return err
	}
	return c.second.ValidateObject(ctx, obj)
}

// ChainValidators composes first and second sequentially, returning nil when
// both normalize to nil.
func ChainValidators(first, second Validator) Validator {
	first = normalizeValidator(first)
	second = normalizeValidator(second)
	switch {
	case first == nil:
		return second
	case second == nil:
		return first
	default:
		return chainedValidator{first: first, second: second}
	}
}

// ValidatorReporter is optionally implemented by stores or persisters decorated
// with an active [Validator] (such as via [WrapValidator] or
// [WrapPersisterValidator]).
type ValidatorReporter interface {
	Validator() Validator
}

// ValidatorOf returns the active [Validator] attached to s (composing multiple
// wrapper layers from outermost to innermost), or nil when none is attached.
func ValidatorOf(s any) Validator {
	var validators []Validator
	cur := s
	for depth := 0; cur != nil && depth <= maxStoreUnwrapDepth; depth++ {
		if vr, ok := cur.(ValidatorReporter); ok {
			if v := normalizeValidator(vr.Validator()); v != nil {
				validators = append(validators, v)
			}
		}
		if au, ok := cur.(AnyUnwrapper); ok {
			if next := au.UnwrapDecorator(); next != nil {
				cur = next
				continue
			}
		}
		if next := UnwrapStore(cur); next != nil {
			cur = next
			continue
		}
		break
	}
	if len(validators) == 0 {
		return nil
	}
	if len(validators) == 1 {
		return validators[0]
	}
	return ValidatorFunc(func(ctx context.Context, obj Object) error {
		for _, v := range validators {
			if err := v.ValidateObject(ctx, obj); err != nil {
				return err
			}
		}
		return nil
	})
}

func isAbsentChildLinkError(err error) bool {
	if errors.Is(err, ErrNotFound) {
		return true
	}
	var p interface{ IsPromised() bool }
	return errors.As(err, &p) && p.IsPromised()
}

// ValidatorFunc adapts an ordinary function to [Validator]. A nil function
// admits all objects after checking ctx.
type ValidatorFunc func(ctx context.Context, obj Object) error

// ValidateObject invokes f(ctx, obj), returning ctx.Err() when f is nil.
func (f ValidatorFunc) ValidateObject(ctx context.Context, obj Object) error {
	if ctx == nil {
		panic("object: nil context.Context in ValidatorFunc.ValidateObject is misuse")
	}
	if f == nil {
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return f(ctx, obj)
}

func normalizeValidator(v Validator) Validator {
	if fn, ok := v.(ValidatorFunc); ok && fn == nil {
		return nil
	}
	return v
}

// ValidatePersistBatch validates format agreement, object kinds, acyclic unpersisted
// link subgraphs, and v across objs before persistence.
func ValidatePersistBatch(ctx context.Context, expectedFormat Format, checker Checker, v Validator, objs ...Object) error {
	return validatePersistBatch(ctx, nil, expectedFormat, checker, normalizeValidator(v), objs...)
}

func validatePersistBatch(ctx context.Context, target any, fallbackFormat Format, checker Checker, v Validator, objs ...Object) error {
	if ctx == nil {
		panic("object: nil context.Context in Persist is misuse")
	}
	var storeFormat Format
	var hasStoreFormat bool
	if f, ok := UnwrapAs[Formatter](target); ok && f != nil {
		storeFormat, hasStoreFormat = f.Format(), true
	} else if fallbackFormat != FormatUnset {
		storeFormat, hasStoreFormat = fallbackFormat, true
	} else if f, ok := UnwrapAs[Formatter](checker); ok && f != nil {
		storeFormat, hasStoreFormat = f.Format(), true
	}
	if hasStoreFormat && !storeFormat.Valid() {
		return &InvalidIDError{Format: storeFormat}
	}
	rootSet := make(map[ID]struct{}, len(objs))
	for _, obj := range objs {
		if obj == nil {
			panic("object: nil Object in Persist is misuse")
		}
		if !obj.Format().Valid() {
			return &InvalidIDError{Format: obj.Format()}
		}
		if hasStoreFormat && obj.Format() != storeFormat {
			return &FormatMismatchError{Expected: storeFormat, Actual: obj.Format(), ID: obj.ID()}
		}
		if err := ValidateKind(obj.Kind()); err != nil {
			return err
		}
		rootSet[obj.ID()] = struct{}{}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if v == nil {
		return nil
	}

	localCtx := WithoutPromisorFetch(ctx)
	state := make(map[ID]uint8, len(objs))
	var visit func(obj Object, depth int) error
	visit = func(obj Object, depth int) error {
		if obj == nil {
			panic("object: nil Object in Persist is misuse")
		}
		if err := localCtx.Err(); err != nil {
			return err
		}
		if depth > 0 {
			if !obj.Format().Valid() {
				return &InvalidIDError{Format: obj.Format()}
			}
			if hasStoreFormat && obj.Format() != storeFormat {
				return &FormatMismatchError{Expected: storeFormat, Actual: obj.Format(), ID: obj.ID()}
			}
			if err := ValidateKind(obj.Kind()); err != nil {
				return err
			}
		}
		id := obj.ID()
		if id.IsAbsent() {
			return &InvalidLookupArgumentError{ID: id}
		}
		if state[id] == 1 {
			return &MalformedObjectError{ID: id, Field: "object"}
		}
		if state[id] >= 2 {
			return nil
		}
		if checker != nil {
			exists, err := checker.Has(localCtx, id)
			if err != nil {
				return err
			}
			if exists {
				state[id] = 2
				return nil
			}
		}
		state[id] = 1
		_, isRoot := rootSet[id]
		if HasBoundLinks(obj) {
			var children []Object
			var lErr error
			switch o := obj.(type) {
			case Tree:
				entries, eErr := o.Entries(localCtx)
				lErr = eErr
				for _, e := range entries {
					if child, ok := e.Object(); ok {
						children = append(children, child)
					}
				}
			case Commit:
				tree, tErr := o.Tree(localCtx)
				if tErr != nil {
					lErr = tErr
				} else {
					parents, pErr := o.Parents(localCtx)
					lErr = pErr
					children = append(children, tree)
					for _, p := range parents {
						children = append(children, p)
					}
				}
			case Tag:
				targetObj, tErr := o.Target(localCtx)
				lErr = tErr
				if tErr == nil && targetObj != nil {
					children = append(children, targetObj)
				}
			}
			if lErr != nil {
				if isRoot || depth == 0 || HasInMemoryPayload(obj) || !isAbsentChildLinkError(lErr) {
					return lErr
				}
				state[id] = 2
				return nil
			}
			for _, child := range children {
				if err := visit(child, depth+1); err != nil {
					return err
				}
			}
		}
		if err := v.ValidateObject(localCtx, obj); err != nil {
			if !isRoot && depth > 0 && !HasInMemoryPayload(obj) && isAbsentChildLinkError(err) {
				state[id] = 2
				return nil
			}
			return err
		}
		state[id] = 2
		return nil
	}
	for _, obj := range objs {
		if err := visit(obj, 0); err != nil {
			return err
		}
	}
	return nil
}

type promisorStoreCap interface {
	PromisorObjects(ctx context.Context) ([]ID, error)
	PromisedIDs(ctx context.Context) ([]ID, error)
	PersistPromisor(ctx context.Context, objs ...Object) error
}

type promisorCheckerCap interface {
	IsPromised(ctx context.Context, id ID) (ID, bool, error)
}

type validatedPromisorStore struct {
	ps             promisorStoreCap
	target         any
	fallbackFormat Format
	checker        Checker
	v              Validator
}

func (p validatedPromisorStore) PromisorObjects(ctx context.Context) ([]ID, error) {
	return p.ps.PromisorObjects(ctx)
}

func (p validatedPromisorStore) PromisedIDs(ctx context.Context) ([]ID, error) {
	return p.ps.PromisedIDs(ctx)
}

func (p validatedPromisorStore) PersistPromisor(ctx context.Context, objs ...Object) error {
	if err := validatePersistBatch(ctx, p.target, p.fallbackFormat, p.checker, p.v, objs...); err != nil {
		return err
	}
	return p.ps.PersistPromisor(ctx, objs...)
}

type validatedPromisorStoreWithChecker struct {
	validatedPromisorStore
	pc promisorCheckerCap
}

func (p validatedPromisorStoreWithChecker) IsPromised(ctx context.Context, id ID) (ID, bool, error) {
	return p.pc.IsPromised(ctx, id)
}

func buildValidatedPromisorCap(base, target any, fallbackFormat Format, checker Checker, v Validator) any {
	ps, ok := UnwrapAs[promisorStoreCap](base)
	if !ok {
		return nil
	}
	vp := validatedPromisorStore{ps: ps, target: target, fallbackFormat: fallbackFormat, checker: checker, v: v}
	if pc, hasPC := UnwrapAs[promisorCheckerCap](base); hasPC {
		return validatedPromisorStoreWithChecker{validatedPromisorStore: vp, pc: pc}
	}
	return vp
}

type validatedStore struct {
	Store
	v Validator
}

func (s *validatedStore) Validator() Validator { return s.v }
func (s *validatedStore) UnwrapStore() Reader  { return s.Store }

func (s *validatedStore) InterceptedCapabilities() []any {
	var caps []any
	if capVal := buildValidatedPromisorCap(s.Store, s.Store, FormatUnset, s.Store, s.v); capVal != nil {
		caps = append(caps, capVal)
	}
	caps = append(caps, BuildValidatorCapabilities(s.Store, s, s.v)...)
	return caps
}

func (s *validatedStore) Persist(ctx context.Context, objs ...Object) error {
	if err := validatePersistBatch(ctx, s.Store, FormatUnset, s.Store, s.v, objs...); err != nil {
		return err
	}
	return s.Store.Persist(ctx, objs...)
}

type validatedStoreDel struct {
	validatedStore
	del Deleter
}

func (s *validatedStoreDel) Delete(ctx context.Context, ids ...ID) error {
	return s.del.Delete(ctx, ids...)
}

// WrapValidator decorates base so every unpersisted object written via
// [Persister.Persist] (or intercepted promisor writes) is admitted by v before
// persistence, while preserving read/delete capabilities via [UnwrapAs],
// withholding unvalidated write bypasses, and leaving reads pointer- and
// policy-agnostic. When v is nil (or a nil [ValidatorFunc]), base is returned
// unchanged.
func WrapValidator(base Store, v Validator) Store {
	if base == nil {
		panic("object: nil Store in WrapValidator is misuse")
	}
	v = normalizeValidator(v)
	if v == nil {
		return base
	}
	vs := validatedStore{Store: base, v: v}
	if del, ok := UnwrapAs[Deleter](base); ok {
		return &validatedStoreDel{validatedStore: vs, del: del}
	}
	return &vs
}

type fixedFormatter struct {
	format Format
}

func (f fixedFormatter) Format() Format { return f.format }

type validatedPersister struct {
	base           Persister
	fallbackFormat Format
	checker        Checker
	v              Validator
}

func (p *validatedPersister) Validator() Validator { return p.v }
func (p *validatedPersister) UnwrapDecorator() any { return p.base }

func (p *validatedPersister) UnwrapStore() Reader {
	if r, ok := p.base.(Reader); ok {
		return r
	}
	return UnwrapStore(p.base)
}

func (p *validatedPersister) InterceptedCapabilities() []any {
	var caps []any
	if _, hasBaseFmt := UnwrapAs[Formatter](p.base); !hasBaseFmt {
		if p.fallbackFormat != FormatUnset {
			caps = append(caps, fixedFormatter{format: p.fallbackFormat})
		} else if f, hasCheckerFmt := UnwrapAs[Formatter](p.checker); hasCheckerFmt && f != nil {
			caps = append(caps, f)
		}
	}
	if st, ok := UnwrapAs[Store](p.base); ok {
		caps = append(caps, WrapValidator(st, p.v))
	}
	if capVal := buildValidatedPromisorCap(p.base, p.base, p.fallbackFormat, p.checker, p.v); capVal != nil {
		caps = append(caps, capVal)
	}
	caps = append(caps, BuildPersisterValidatorCapabilities(p.base, p, p.checker, p.v)...)
	return caps
}

func (p *validatedPersister) Persist(ctx context.Context, objs ...Object) error {
	if err := validatePersistBatch(ctx, p.base, p.fallbackFormat, p.checker, p.v, objs...); err != nil {
		return err
	}
	return p.base.Persist(ctx, objs...)
}

type validatedReaderPersister struct {
	validatedPersister
	reader Reader
}

func (p *validatedReaderPersister) Object(ctx context.Context, id ID) (Object, error) {
	return p.reader.Object(ctx, id)
}

type validatedPersisterDel struct {
	validatedPersister
	del Deleter
}

func (p *validatedPersisterDel) Delete(ctx context.Context, ids ...ID) error {
	return p.del.Delete(ctx, ids...)
}

type validatedReaderPersisterDel struct {
	validatedReaderPersister
	del Deleter
}

func (p *validatedReaderPersisterDel) Delete(ctx context.Context, ids ...ID) error {
	return p.del.Delete(ctx, ids...)
}

// WrapPersisterValidator decorates a [Persister] (including inbound quarantine
// stores implementing both [Reader] and [Persister], or full [Store] instances)
// so every unpersisted object written via [Persister.Persist] is admitted by v
// before persistence, preserving [Store], [Reader], [Deleter], and validated
// [UnwrapAs] capabilities while withholding unvalidated write bypasses. When v
// is nil (or a nil [ValidatorFunc]), base is returned unchanged.
func WrapPersisterValidator(base Persister, v Validator) Persister {
	return WrapPersisterValidatorWithContext(base, FormatUnset, nil, v)
}

// WrapPersisterValidatorWithContext is like [WrapPersisterValidator] but
// supplies fallback target format and held-object checker context when base is
// a plain [Persister] (for example, an internal shallow-widening persister).
func WrapPersisterValidatorWithContext(base Persister, fallbackFormat Format, checker Checker, v Validator) Persister {
	if base == nil {
		panic("object: nil Persister in WrapPersisterValidator is misuse")
	}
	v = normalizeValidator(v)
	if v == nil {
		return base
	}
	if st, ok := base.(Store); ok {
		return WrapValidator(st, v)
	}
	effChecker := checker
	if dstChecker, ok := UnwrapAs[Checker](base); ok && dstChecker != nil {
		effChecker = dstChecker
	}
	vp := validatedPersister{base: base, fallbackFormat: fallbackFormat, checker: effChecker, v: v}
	r, hasR := base.(Reader)
	del, hasDel := UnwrapAs[Deleter](base)
	switch {
	case hasR && hasDel:
		return &validatedReaderPersisterDel{
			validatedReaderPersister: validatedReaderPersister{validatedPersister: vp, reader: r},
			del:                      del,
		}
	case hasR:
		return &validatedReaderPersister{validatedPersister: vp, reader: r}
	case hasDel:
		return &validatedPersisterDel{validatedPersister: vp, del: del}
	default:
		return &vp
	}
}

// SupportsStoredSize reports whether r or any unwrapped decorator or member
// reader tier implements [StoredSizeReader].
func SupportsStoredSize(r Reader) bool {
	return supportsStoredSizeBounded(r, 0)
}

func supportsStoredSizeBounded(r Reader, depth int) bool {
	if r == nil || depth > maxStoreUnwrapDepth {
		return false
	}
	if _, ok := UnwrapAs[StoredSizeReader](r); ok {
		return true
	}
	if cr, hasRestrictor := r.(CapabilityRestrictor); hasRestrictor {
		if cr.CapabilityRestrictions()&(RestrictAccelerators|RestrictAll) != 0 {
			return false
		}
	}
	if cmpProv, ok := r.(ContextMemberReaderProvider); ok {
		if members, err := cmpProv.MemberReadersContext(context.Background()); err == nil {
			for _, m := range members {
				if supportsStoredSizeBounded(m, depth+1) {
					return true
				}
			}
		}
	}
	if mp, ok := r.(MemberReaderProvider); ok {
		for _, m := range mp.MemberReaders() {
			if supportsStoredSizeBounded(m, depth+1) {
				return true
			}
		}
	}
	if au, ok := r.(AnyUnwrapper); ok {
		if next, ok := au.UnwrapDecorator().(Reader); ok && next != nil {
			if supportsStoredSizeBounded(next, depth+1) {
				return true
			}
		}
	}
	if next := UnwrapStore(r); next != nil {
		return supportsStoredSizeBounded(next, depth+1)
	}
	return false
}

// StoredSize returns the stored on-disk byte size of id in r by querying
// [StoredSizeReader] directly or across unwrapped decorators and member reader
// tiers, returning [*CapabilityUnavailableError] when no underlying reader
// supports [StoredSizeReader].
func StoredSize(ctx context.Context, r Reader, id ID) (uint64, error) {
	if ctx == nil {
		panic("object: nil context.Context in StoredSize is misuse")
	}
	if r == nil {
		panic("object: nil Reader in StoredSize is misuse")
	}
	if f, ok := UnwrapAs[Formatter](r); ok && f.Format().Valid() {
		if err := AdmitLookup(ctx, f.Format(), id); err != nil {
			return 0, err
		}
	} else {
		if !id.IsSet() || id.IsNull() {
			return 0, &InvalidLookupArgumentError{ID: id}
		}
		if err := checkContext(ctx); err != nil {
			return 0, err
		}
	}
	sz, supported, err := storedSizeBounded(ctx, r, id, 0)
	if err != nil {
		return 0, AttachSourceErrorID(id, err)
	}
	if !supported {
		return 0, &CapabilityUnavailableError{
			Capability: "object.StoredSizeReader",
			Subject:    "object.StoredSize",
		}
	}
	return sz, nil
}

func storedSizeBounded(ctx context.Context, r Reader, id ID, depth int) (uint64, bool, error) {
	if r == nil || depth > maxStoreUnwrapDepth {
		return 0, false, nil
	}
	if sr, ok := r.(StoredSizeReader); ok {
		sz, err := sr.StoredSize(ctx, id)
		return sz, true, err
	}
	if gci, ok := r.(GuardedCapabilityInterceptor); ok {
		for _, gc := range gci.GuardedInterceptedCapabilities() {
			val, mask := UnwrapGuardedCapability(gc)
			if val == nil || mask&(RestrictAccelerators|RestrictAll) != 0 {
				continue
			}
			if sr, ok := val.(StoredSizeReader); ok && sr != nil {
				sz, err := sr.StoredSize(ctx, id)
				return sz, true, err
			}
		}
	} else if ci, ok := r.(CapabilityInterceptor); ok {
		for _, capVal := range ci.InterceptedCapabilities() {
			val, mask := UnwrapGuardedCapability(capVal)
			if val == nil || mask&(RestrictAccelerators|RestrictAll) != 0 {
				continue
			}
			if sr, ok := val.(StoredSizeReader); ok && sr != nil {
				sz, err := sr.StoredSize(ctx, id)
				return sz, true, err
			}
		}
	}
	if cr, hasRestrictor := r.(CapabilityRestrictor); hasRestrictor {
		if cr.CapabilityRestrictions()&(RestrictAccelerators|RestrictAll) != 0 {
			return 0, false, nil
		}
	}
	if cmpProv, ok := r.(ContextMemberReaderProvider); ok {
		members, err := cmpProv.MemberReadersContext(ctx)
		if err != nil {
			return 0, true, err
		}
		return storedSizeAcrossMembers(ctx, members, id, depth+1)
	}
	if mp, ok := r.(MemberReaderProvider); ok {
		return storedSizeAcrossMembers(ctx, mp.MemberReaders(), id, depth+1)
	}
	if au, ok := r.(AnyUnwrapper); ok {
		if next, ok := au.UnwrapDecorator().(Reader); ok && next != nil {
			return storedSizeBounded(ctx, next, id, depth+1)
		}
	}
	if next := UnwrapStore(r); next != nil {
		return storedSizeBounded(ctx, next, id, depth+1)
	}
	return 0, false, nil
}

func storedSizeAcrossMembers(ctx context.Context, members []Reader, id ID, depth int) (uint64, bool, error) {
	anySupported := false
	var firstNonMissing error
	for _, m := range members {
		if m == nil {
			continue
		}
		sz, supported, err := storedSizeBounded(ctx, m, id, depth)
		if !supported {
			continue
		}
		anySupported = true
		if err == nil {
			return sz, true, nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return 0, true, err
		}
		if !errors.Is(err, ErrNotFound) && firstNonMissing == nil {
			firstNonMissing = err
		}
	}
	if !anySupported {
		return 0, false, nil
	}
	if firstNonMissing != nil {
		return 0, true, firstNonMissing
	}
	return 0, true, &MissingObjectError{ID: id}
}

// ReadObjectBoundTo resolves id from r and binds outgoing object references on
// the returned [Object] to bound (defaulting to r when bound is nil), using
// [BoundObjectReader] directly when r implements it and falling back to
// [Reader.Object] plus [BindReader] otherwise.
func ReadObjectBoundTo(ctx context.Context, r Reader, id ID, bound Reader) (Object, error) {
	if r == nil {
		panic("object: nil Reader in ReadObjectBoundTo is misuse")
	}
	if bound == nil {
		bound = r
	}
	if br, ok := r.(BoundObjectReader); ok {
		return br.ObjectBoundTo(ctx, id, bound)
	}
	obj, err := r.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	return BindReader(obj, bound), nil
}
