// Package shallow provides Git shallow-boundary and graft-override codecs,
// capability interfaces, parent-override Reader decorators, and shallow-boundary
// admission helpers.
//
// [WithQueryCache] and [ReadBoundaryCached] attach an opt-in per-operation
// boundary cache to a traversal context for comparable [Source] implementations,
// avoiding repeated file reads and boundary normalizations across per-commit
// parent lookups while returning defensive slice copies and bypassing caching
// for non-comparable [SourceFunc] callbacks.
package shallow

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
)

const maxCapabilityChainDepth = 64

type (
	// ChangeOptions configures an atomic shallow-boundary compare-and-swap update.
	ChangeOptions struct {
		Expected, Replacement []object.ID
		Objects               []object.Object
		Persist               func(ctx context.Context, dst object.Persister) error
	}
	// ChangeResult reports the previous and resulting normalized shallow-boundary commit IDs.
	ChangeResult struct{ Previous, Boundary []object.ID }
	// Source reports the sorted, deduplicated set of shallow-boundary commit IDs.
	Source interface {
		ShallowBoundary(ctx context.Context) ([]object.ID, error)
	}
	// ActiveSource is implemented by active reader-level shallow-boundary
	// truncation decorators ([WithBoundaries], [WithSource]),
	// distinguishing parent-truncating readers from passive [Source]
	// metadata stores.
	ActiveSource interface {
		LookupActiveShallowBoundary(ctx context.Context) ([]object.ID, error)
	}
	// SourceFunc adapts a function to [Source]. A nil function
	// reports an empty shallow boundary after validating ctx.
	SourceFunc func(ctx context.Context) ([]object.ID, error)
	// Store extends [Source] with atomic shallow-boundary compare-and-swap updates.
	Store interface {
		Source
		ChangeShallow(ctx context.Context, opts ChangeOptions) (ChangeResult, error)
	}
	staticShallowSource   []object.ID
	shallowBoundaryReader struct {
		parentOverrideReader
	}
)

var (
	_ Source       = (*shallowBoundaryReader)(nil)
	_ ActiveSource = (*shallowBoundaryReader)(nil)
	_ Source       = (SourceFunc)(nil)
)

// DefaultChangeOptions returns standard [ChangeOptions].
func DefaultChangeOptions() ChangeOptions {
	return ChangeOptions{}
}

func isAnyHexChar(ch byte) bool {
	return (ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F')
}
func isUnsetOrNullID(id object.ID) bool { return !id.IsSet() || id.IsNull() }

func validateFormatIDs(format object.Format, ids []object.ID) error {
	if !format.Valid() {
		return &object.InvalidIDError{Format: format}
	}
	for _, id := range ids {
		if isUnsetOrNullID(id) {
			return &object.InvalidLookupArgumentError{ID: id}
		} else if id.Format() != format {
			return &object.FormatMismatchError{Expected: format, Actual: id.Format(), ID: id}
		}
	}
	return nil
}

func checkContext(ctx context.Context) error {
	if ctx == nil {
		panic("shallow: nil context.Context is misuse")
	}
	return ctx.Err()
}

// ParseFile parses a `.git/shallow` file into a sorted, deduplicated slice of commit IDs.
func ParseFile(format object.Format, data []byte, location string) ([]object.ID, error) {
	if err := validateFormatIDs(format, nil); err != nil || len(data) == 0 {
		return nil, err
	}
	hexLen := format.HexSize()
	var ids []object.ID
	for _, rawLine := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if len(line) < hexLen {
			return nil, &object.CorruptError{Location: location, Detail: fmt.Sprintf("shallow line shorter than %d hex characters", hexLen)}
		} else if len(line) > hexLen && isAnyHexChar(line[hexLen]) {
			return nil, &object.CorruptError{Location: location, Detail: "shallow line starts with hexadecimal token of wrong length"}
		} else if id, err := object.ParseID(format, strings.ToLower(line[:hexLen])); err != nil || id.IsNull() {
			return nil, &object.CorruptError{Location: location, Detail: "invalid hexadecimal object id in shallow file"}
		} else {
			ids = append(ids, id)
		}
	}
	return object.NormalizeIDSet(ids), nil
}

// FormatFile encodes ids as canonical sorted, deduplicated `.git/shallow` lines.
func FormatFile(format object.Format, ids []object.ID) ([]byte, error) {
	if err := validateFormatIDs(format, ids); err != nil || len(ids) == 0 {
		return nil, err
	}
	var buf bytes.Buffer
	for _, id := range object.NormalizeIDSet(ids) {
		buf.WriteString(id.String() + "\n")
	}
	return buf.Bytes(), nil
}

// AdmitBoundaryInputs validates expected and replacement boundary IDs against expectedFormat and ctx.
func AdmitBoundaryInputs(ctx context.Context, expectedFormat object.Format, expected, replacement []object.ID) error {
	return AdmitChangeOptions(ctx, expectedFormat, ChangeOptions{
		Expected:    expected,
		Replacement: replacement,
	})
}

// AdmitChangeOptions validates opts against expectedFormat and ctx before a [Store.ChangeShallow] call.
func AdmitChangeOptions(ctx context.Context, expectedFormat object.Format, opts ChangeOptions) error {
	for _, id := range slices.Concat(opts.Expected, opts.Replacement) {
		if id.IsSet() && id.Format() != expectedFormat {
			return &object.FormatMismatchError{Expected: expectedFormat, Actual: id.Format(), ID: id}
		}
	}
	for _, obj := range opts.Objects {
		if obj == nil {
			panic("shallow: nil Object in ChangeShallow is misuse")
		}
		if obj.Format() != expectedFormat {
			return &object.FormatMismatchError{Expected: expectedFormat, Actual: obj.Format(), ID: obj.ID()}
		}
	}
	if !expectedFormat.Valid() {
		return &object.InvalidIDError{Format: expectedFormat}
	} else if i := slices.IndexFunc(opts.Expected, isUnsetOrNullID); i >= 0 {
		return &InvalidChangeError{ID: opts.Expected[i], Reason: "absent ID in expected shallow boundary"}
	} else if i := slices.IndexFunc(opts.Replacement, isUnsetOrNullID); i >= 0 {
		return &InvalidChangeError{ID: opts.Replacement[i], Reason: "absent ID in replacement shallow boundary"}
	}
	return checkContext(ctx)
}

// ShallowBoundary invokes f(ctx), or returns (nil, ctx.Err()) when f is nil.
func (f SourceFunc) ShallowBoundary(ctx context.Context) ([]object.ID, error) {
	if err := checkContext(ctx); err != nil || f == nil {
		return nil, err
	}
	return f(ctx)
}

func (s staticShallowSource) ShallowBoundary(ctx context.Context) ([]object.ID, error) {
	return slices.Clone(s), checkContext(ctx)
}

// StaticSource returns an immutable [Source] backed by the
// normalized deduplicated set of ids.
func StaticSource(ids ...object.ID) Source {
	return staticShallowSource(object.NormalizeIDSet(ids))
}

// WithBoundaries wraps base so commits in shallow report zero parents.
func WithBoundaries(base object.Reader, shallow []object.ID) object.Reader {
	return WithSource(base, StaticSource(shallow...))
}

// WithSource wraps base so commits returned by src.ShallowBoundary report zero parents.
func WithSource(base object.Reader, src Source) object.Reader {
	if base == nil || src == nil {
		panic("shallow: nil argument in WithSource is misuse")
	}
	return &shallowBoundaryReader{
		parentOverrideReader: parentOverrideReader{
			ReaderDecorator: object.ReaderDecorator{Base: base},
			src:             src,
		},
	}
}

func (r *shallowBoundaryReader) ShallowBoundary(ctx context.Context) ([]object.ID, error) {
	return ReadBoundaryCached(ctx, r.src)
}

func (r *shallowBoundaryReader) LookupActiveShallowBoundary(ctx context.Context) ([]object.ID, error) {
	return ReadBoundaryCached(ctx, r.src)
}

func (r *shallowBoundaryReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return r.objectBoundTo(ctx, id, r)
}

func sameComparableShallowSource(a, b Source) bool {
	if a == nil || b == nil {
		return false
	}
	va := reflect.ValueOf(a)
	vb := reflect.ValueOf(b)
	return va.IsValid() && vb.IsValid() && va.Comparable() && vb.Comparable() && a == b
}

func appendValidatedBoundary(dst *[]object.ID, targetFmt *object.Format, ids []object.ID) error {
	for _, id := range ids {
		if id.IsSet() {
			if !id.Format().Valid() {
				return &object.InvalidIDError{Format: id.Format()}
			}
			if !targetFmt.Valid() {
				*targetFmt = id.Format()
			} else if id.Format() != *targetFmt {
				return &object.FormatMismatchError{
					Expected: *targetFmt,
					Actual:   id.Format(),
					ID:       id,
				}
			}
		}
	}
	for _, id := range ids {
		if isUnsetOrNullID(id) {
			return &object.InvalidLookupArgumentError{ID: id}
		}
	}
	*dst = append(*dst, ids...)
	return nil
}

// ResolveBoundary collects, validates, and returns the normalized union of
// shallow-boundary commit IDs from explicit (when non-nil) and all
// [Source] capabilities exposed along r's capability chain
// ([object.GuardedCapabilityInterceptor], [object.CapabilityInterceptor],
// [object.AnyUnwrapper], and [object.UnwrapStore] within matching object
// format, stopping at [object.CapabilityRestrictor] withholding
// [object.RestrictAll]).
func ResolveBoundary(
	ctx context.Context,
	format object.Format,
	explicit Source,
	r object.Reader,
) ([]object.ID, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if format != object.FormatUnset && !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}

	targetFmt := format
	if !targetFmt.Valid() && r != nil {
		if f, ok := object.UnwrapAs[object.Formatter](r); ok {
			if rf := f.Format(); rf != object.FormatUnset {
				if !rf.Valid() {
					return nil, &object.InvalidIDError{Format: rf}
				}
				targetFmt = rf
			}
		}
	}

	var collected []object.ID
	var seen []Source
	visitSource := func(ss Source) error {
		if ss == nil {
			return nil
		}
		if fn, isFn := ss.(SourceFunc); isFn && fn == nil {
			return nil
		}
		for _, prev := range seen {
			if sameComparableShallowSource(prev, ss) {
				return nil
			}
		}
		if rv := reflect.ValueOf(ss); rv.IsValid() && rv.Comparable() {
			seen = append(seen, ss)
		}
		b, err := ReadBoundaryCached(ctx, ss)
		if err != nil {
			return err
		}
		return appendValidatedBoundary(&collected, &targetFmt, b)
	}

	if err := visitSource(explicit); err != nil {
		return nil, err
	}

	cur := any(r)
	for range maxCapabilityChainDepth {
		if cur == nil {
			break
		}
		if ss, ok := cur.(Source); ok {
			if err := visitSource(ss); err != nil {
				return nil, err
			}
		}
		if gci, ok := cur.(object.GuardedCapabilityInterceptor); ok {
			for _, gc := range gci.GuardedInterceptedCapabilities() {
				val, mask := object.UnwrapGuardedCapability(gc)
				if val == nil || mask&object.RestrictAll != 0 {
					continue
				}
				if ss, ok := val.(Source); ok {
					if err := visitSource(ss); err != nil {
						return nil, err
					}
				}
			}
		} else if ci, ok := cur.(object.CapabilityInterceptor); ok {
			for _, capVal := range ci.InterceptedCapabilities() {
				val, mask := object.UnwrapGuardedCapability(capVal)
				if val == nil || mask&object.RestrictAll != 0 {
					continue
				}
				if ss, ok := val.(Source); ok {
					if err := visitSource(ss); err != nil {
						return nil, err
					}
				}
			}
		}
		if cr, hasRestrictor := cur.(object.CapabilityRestrictor); hasRestrictor {
			if cr.CapabilityRestrictions()&object.RestrictAll != 0 {
				break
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
			break
		}
		if targetFmt.Valid() {
			if f, ok := next.(object.Formatter); ok && f.Format().Valid() && f.Format() != targetFmt {
				break
			}
		}
		cur = next
	}

	if len(collected) == 0 {
		return nil, nil
	}
	return object.NormalizeIDSet(collected), nil
}
