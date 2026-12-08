package index

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/greatliontech/git-go/object"
)

const maxStoreUnwrapDepth = 64

// Snapshot is an [*Index] value observed from an index store at one moment,
// retaining observed file presence separately from a present empty index.
type Snapshot struct {
	Index     *Index
	Present   bool
	MTimeSec  uint32
	MTimeNsec uint32
	HasMTime  bool
}

// SnapshotEqualValue reports whether two [Snapshot] values have index value
// agreement: identical observed presence (`Present`) and `EqualValue` on their
// expanded [*Index] values.
func SnapshotEqualValue(a, b Snapshot) bool {
	if a.Present != b.Present {
		return false
	}
	if a.Index == nil && b.Index == nil {
		return true
	}
	if a.Index == nil {
		if !b.Index.Format().Valid() {
			return false
		}
		return New(b.Index.Format()).EqualValue(b.Index)
	}
	if b.Index == nil {
		if !a.Index.Format().Valid() {
			return false
		}
		return a.Index.EqualValue(New(a.Index.Format()))
	}
	return a.Index.EqualValue(b.Index)
}

// Reader reads an [*Index] snapshot from an index store.
type Reader interface {
	object.Formatter
	ReadIndex(ctx context.Context) (Snapshot, error)
}

type staticReader struct {
	idx *Index
}

func (r staticReader) Format() object.Format {
	if r.idx == nil {
		return object.FormatUnset
	}
	return r.idx.Format()
}

func (r staticReader) Validator() EntryValidator {
	if r.idx == nil {
		return nil
	}
	return r.idx.Validator()
}

func (r staticReader) ReadIndex(ctx context.Context) (Snapshot, error) {
	if ctx == nil {
		panic("index: nil context.Context is misuse")
	}
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	if r.idx == nil {
		return Snapshot{Present: false}, nil
	}
	return Snapshot{
		Index:   r.idx.Clone(),
		Present: true,
	}, nil
}

// NewReader wraps idx as an immutable in-memory [Reader] returning a defensive
// clone on each [Reader.ReadIndex] call. When idx is nil, [object.Formatter.Format]
// returns [object.FormatUnset] and [Reader.ReadIndex] returns
// `Snapshot{Present: false}`.
func NewReader(idx *Index) Reader {
	return staticReader{idx: idx.Clone()}
}

// Replacer atomically replaces the persisted [*Index] from an optimistic
// snapshot base.
type Replacer interface {
	object.Formatter
	ReplaceIndex(ctx context.Context, base Snapshot, next *Index) (Snapshot, error)
}

// Lease represents an exclusive writer lock held on an index store from
// snapshot acquisition through atomic replacement or rollback.
type Lease interface {
	Snapshot() Snapshot
	Commit(ctx context.Context, next *Index) (Snapshot, error)
	Rollback() error
}

// Locker acquires exclusive writer access on an index store within a caller-supplied
// wait bound.
type Locker interface {
	object.Formatter
	LockIndex(ctx context.Context, waitBound time.Duration) (Lease, error)
}

// WaitBounder is an optional capability implemented by stores that configure a
// default lock wait bound for optimistic [Replacer.ReplaceIndex] operations.
type WaitBounder interface {
	WaitBound() time.Duration
}

// PathProvider is an optional capability implemented by stores that identify
// their index file path or name for diagnostics and optimistic-replace errors.
type PathProvider interface {
	IndexPath() string
}

// ValidatorProvider is an optional capability implemented by stores that
// enforce an [EntryValidator] on candidate index entries and resolve-undo
// records.
type ValidatorProvider interface {
	Validator() EntryValidator
}

// Store is the composite capability contract of a worktree index backing store
// (`stores/index/mem` or `stores/index/file`).
type Store interface {
	Reader
	Replacer
	Locker
	Close() error
}

// StoreUnwrapper is implemented by index store decorators to expose the
// underlying [Reader] for capability discovery.
type StoreUnwrapper interface {
	UnwrapIndexStore() Reader
}

// UnwrapStore returns the immediate underlying [Reader] if s implements
// [StoreUnwrapper], or nil otherwise.
func UnwrapStore(s any) Reader {
	if u, ok := s.(StoreUnwrapper); ok && u != nil {
		return u.UnwrapIndexStore()
	}
	return nil
}

type validatorDecoratorMarker interface {
	isIndexValidatorDecorator()
}

type sparseDecoratorMarker interface {
	isIndexSparseDecorator()
}

// SameReader reports whether a and b are non-nil, dynamically comparable
// [Reader] values that compare equal.
func SameReader(a, b Reader) bool {
	if a == nil || b == nil {
		return false
	}
	va := reflect.ValueOf(a)
	vb := reflect.ValueOf(b)
	return va.IsValid() && vb.IsValid() && va.Comparable() && vb.Comparable() && a == b
}

var (
	baseSafeIndexIface         = reflect.TypeFor[object.Formatter]()
	unvalidatedIndexWriteTypes = [...]reflect.Type{
		reflect.TypeFor[Reader](),
		reflect.TypeFor[Replacer](),
		reflect.TypeFor[Locker](),
	}
)

func indexInterfaceCarriesUnvalidatedWrite(t reflect.Type) bool {
	for _, ft := range unvalidatedIndexWriteTypes {
		for i := range ft.NumMethod() {
			name := ft.Method(i).Name
			if _, isBase := baseSafeIndexIface.MethodByName(name); isBase {
				continue
			}
			if _, ok := t.MethodByName(name); ok {
				return true
			}
		}
	}
	return false
}

// UnwrapAs walks the [StoreUnwrapper] chain starting at s and returns the first
// layer assignable to T, withholding concrete or unvalidated write layers
// beneath a [WrapValidator] decorator and withholding unexpanded read/write
// capability interfaces beneath a [WrapSparse] decorator.
func UnwrapAs[T any](s any) (T, bool) {
	var zero T
	if s == nil {
		return zero, false
	}
	targetType := reflect.TypeFor[T]()
	cur := s
	for depth := 0; cur != nil && depth <= maxStoreUnwrapDepth; depth++ {
		if matched, ok := cur.(T); ok {
			return matched, true
		}
		if _, isValDec := cur.(validatorDecoratorMarker); isValDec {
			if targetType.Kind() != reflect.Interface || indexInterfaceCarriesUnvalidatedWrite(targetType) {
				return zero, false
			}
		}
		if _, isSparseDec := cur.(sparseDecoratorMarker); isSparseDec {
			if targetType.Kind() == reflect.Interface && indexInterfaceCarriesUnvalidatedWrite(targetType) {
				return zero, false
			}
		}
		next := UnwrapStore(cur)
		if next == nil {
			return zero, false
		}
		cur = next
	}
	return zero, false
}

func normalizeEntryValidator(v EntryValidator) EntryValidator {
	if fn, ok := v.(EntryValidatorFunc); ok && fn == nil {
		return nil
	}
	return v
}

type chainedEntryValidator struct {
	first  EntryValidator
	second EntryValidator
}

func (c chainedEntryValidator) ValidateEntry(path string, mode object.Mode, stage Stage) error {
	if err := c.first.ValidateEntry(path, mode, stage); err != nil {
		return err
	}
	return c.second.ValidateEntry(path, mode, stage)
}

// ChainValidators composes first and second sequentially, returning nil when
// both normalize to nil.
func ChainValidators(first, second EntryValidator) EntryValidator {
	first = normalizeEntryValidator(first)
	second = normalizeEntryValidator(second)
	switch {
	case first == nil:
		return second
	case second == nil:
		return first
	default:
		return chainedEntryValidator{first: first, second: second}
	}
}

// ValidatorOf returns the active [EntryValidator] attached to r (composing
// multiple wrapper layers from outermost to innermost), or nil when none is
// attached.
func ValidatorOf(r Reader) EntryValidator {
	if vp, ok := UnwrapAs[ValidatorProvider](r); ok && vp != nil {
		return normalizeEntryValidator(vp.Validator())
	}
	return nil
}

func bindSnapshotValidator(snap Snapshot, own, eff EntryValidator, hasBaseValidator bool) Snapshot {
	if snap.Index == nil || eff == nil {
		return snap
	}
	cloned := snap.Index.Clone()
	if hasBaseValidator || cloned.Validator() == nil {
		cloned.SetValidator(eff)
	} else {
		cloned.SetValidator(ChainValidators(own, cloned.Validator()))
	}
	snap.Index = cloned
	return snap
}

func validateReplacementIndex(format object.Format, next *Index, v EntryValidator) error {
	if next == nil {
		return &InvalidEntryError{Reason: "nil replacement index"}
	}
	if next.Format() != format {
		return &InvalidEntryError{
			Reason: fmt.Sprintf("replacement index format %v does not match store format %v", next.Format(), format),
		}
	}
	allowSparseDirs := next.HasSparseDirs()
	for _, e := range next.Entries() {
		if err := ValidateEntry(e, format, allowSparseDirs, v); err != nil {
			return err
		}
	}
	for _, r := range next.ResolveUndo() {
		if err := ValidateResolveUndoEntry(r, format, v); err != nil {
			return err
		}
	}
	return nil
}

type validatedLease struct {
	base             Lease
	format           object.Format
	own              EntryValidator
	eff              EntryValidator
	hasBaseValidator bool
}

func (l *validatedLease) Snapshot() Snapshot {
	return bindSnapshotValidator(l.base.Snapshot(), l.own, l.eff, l.hasBaseValidator)
}

func (l *validatedLease) Commit(ctx context.Context, next *Index) (Snapshot, error) {
	if ctx == nil {
		panic("index: nil context.Context in Lease.Commit is misuse")
	}
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	if err := validateReplacementIndex(l.format, next, l.own); err != nil {
		return Snapshot{}, err
	}
	snap, err := l.base.Commit(ctx, next)
	if err != nil {
		return Snapshot{}, err
	}
	return bindSnapshotValidator(snap, l.own, l.eff, l.hasBaseValidator), nil
}

func (l *validatedLease) Rollback() error {
	return l.base.Rollback()
}

type validatedStore struct {
	base             Store
	own              EntryValidator
	eff              EntryValidator
	hasBaseValidator bool
}

func (s *validatedStore) isIndexValidatorDecorator() {}
func (s *validatedStore) Format() object.Format      { return s.base.Format() }
func (s *validatedStore) Close() error               { return s.base.Close() }
func (s *validatedStore) UnwrapIndexStore() Reader   { return s.base }

func (s *validatedStore) Validator() EntryValidator {
	return s.eff
}

func (s *validatedStore) ReadIndex(ctx context.Context) (Snapshot, error) {
	if ctx == nil {
		panic("index: nil context.Context in ReadIndex is misuse")
	}
	snap, err := s.base.ReadIndex(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	return bindSnapshotValidator(snap, s.own, s.eff, s.hasBaseValidator), nil
}

func (s *validatedStore) ReplaceIndex(ctx context.Context, base Snapshot, next *Index) (Snapshot, error) {
	if ctx == nil {
		panic("index: nil context.Context in ReplaceIndex is misuse")
	}
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	if err := validateReplacementIndex(s.base.Format(), next, s.own); err != nil {
		return Snapshot{}, err
	}
	snap, err := s.base.ReplaceIndex(ctx, base, next)
	if err != nil {
		return Snapshot{}, err
	}
	return bindSnapshotValidator(snap, s.own, s.eff, s.hasBaseValidator), nil
}

func (s *validatedStore) LockIndex(ctx context.Context, waitBound time.Duration) (Lease, error) {
	if ctx == nil {
		panic("index: nil context.Context in LockIndex is misuse")
	}
	lease, err := s.base.LockIndex(ctx, waitBound)
	if err != nil {
		return nil, err
	}
	return &validatedLease{
		base:             lease,
		format:           s.base.Format(),
		own:              s.own,
		eff:              s.eff,
		hasBaseValidator: s.hasBaseValidator,
	}, nil
}

// WrapValidator decorates base so every candidate [*Index] persisted via
// [Replacer.ReplaceIndex] or [Lease.Commit] (including resolve-undo records) is
// admitted by v before mutation, binding v onto snapshots returned by
// [Reader.ReadIndex] and [Lease.Snapshot] while preserving read-only capabilities
// via [UnwrapAs] and blocking unvalidated write bypasses. When v is nil
// (or a nil [EntryValidatorFunc]), base is returned unchanged.
func WrapValidator(base Store, v EntryValidator) Store {
	if base == nil {
		panic("index: nil Store in WrapValidator is misuse")
	}
	v = normalizeEntryValidator(v)
	if v == nil {
		return base
	}
	baseV := ValidatorOf(base)
	return &validatedStore{
		base:             base,
		own:              v,
		eff:              ChainValidators(v, baseV),
		hasBaseValidator: baseV != nil,
	}
}

type validatedReader struct {
	base             Reader
	own              EntryValidator
	eff              EntryValidator
	hasBaseValidator bool
}

func (r *validatedReader) isIndexValidatorDecorator() {}
func (r *validatedReader) Format() object.Format      { return r.base.Format() }
func (r *validatedReader) UnwrapIndexStore() Reader   { return r.base }

func (r *validatedReader) Validator() EntryValidator {
	return r.eff
}

func (r *validatedReader) ReadIndex(ctx context.Context) (Snapshot, error) {
	if ctx == nil {
		panic("index: nil context.Context in ReadIndex is misuse")
	}
	snap, err := r.base.ReadIndex(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	return bindSnapshotValidator(snap, r.own, r.eff, r.hasBaseValidator), nil
}

// WrapReaderValidator decorates a [Reader] (or delegates to [WrapValidator] when
// base implements [Store]) so snapshots returned by [Reader.ReadIndex] carry v
// and [ValidatorOf] reports the composed validator. When v is nil (or a nil
// [EntryValidatorFunc]), base is returned unchanged.
func WrapReaderValidator(base Reader, v EntryValidator) Reader {
	if base == nil {
		panic("index: nil Reader in WrapReaderValidator is misuse")
	}
	v = normalizeEntryValidator(v)
	if v == nil {
		return base
	}
	if st, ok := base.(Store); ok {
		return WrapValidator(st, v)
	}
	baseV := ValidatorOf(base)
	return &validatedReader{
		base:             base,
		own:              v,
		eff:              ChainValidators(v, baseV),
		hasBaseValidator: baseV != nil,
	}
}

// RootIDs returns all non-gitlink object IDs referenced by entries in idx
// (across stages 0..3, excluding `160000` submodule commit links and
// intent-to-add placeholder entries), sorted and deduplicated for GC
// reachability protection.
func (idx *Index) RootIDs() []object.ID {
	if idx == nil || len(idx.entries) == 0 {
		return nil
	}
	var ids []object.ID
	for _, e := range idx.entries {
		if e.Mode == object.ModeGitlink || e.Flags.IntentToAdd {
			continue
		}
		if e.ID.IsSet() && !e.ID.IsAbsent() {
			ids = append(ids, e.ID)
		}
	}
	object.SortIDs(ids)
	return slices.Compact(ids)
}
