// Package promisor implements .promisor sidecar codecs, promisor provenance
// and promised-ID store capability interfaces, in-memory promisor store
// wrapping, batch prefetch and size-fetch helpers, and fetch-on-miss Reader
// decoration.
package promisor

import (
	"context"
	"errors"
	"slices"

	"github.com/greatliontech/git-go/object"
)

// Source is implemented by object sources that expose held promisor
// object IDs and promised object IDs.
type Source interface {
	PromisorObjects(ctx context.Context) ([]object.ID, error)
	PromisedIDs(ctx context.Context) ([]object.ID, error)
}

// Checker is an optional capability for checking whether a specific
// object ID is promised, returning its promising source ID when known.
type Checker interface {
	IsPromised(ctx context.Context, id object.ID) (sourceID object.ID, promised bool, err error)
}

// Persister extends Source with promisor provenance persistence.
type Persister interface {
	Source
	PersistPromisor(ctx context.Context, objs ...object.Object) error
}

// ConfiguredReporter is an optional single-method capability reporting
// whether repository or store configuration declares a promisor remote.
type ConfiguredReporter interface {
	PromisorConfigured() bool
}

// EvidenceProvider is an optional single-method capability reporting
// explicit promisor sidecar or store evidence.
type EvidenceProvider interface {
	HasPromisorEvidence(ctx context.Context) (string, bool, error)
}

// PromisedIDMapper is an optional single-method capability returning a map from
// each locally absent promised object ID to its promising source object ID.
type PromisedIDMapper interface {
	PromisedIDMap(ctx context.Context) (map[object.ID]object.ID, error)
}

// IsPromised reports whether id is promised in src, using Checker when
// available via single-target capability unwrapping, falling back to
// Source.PromisedIDs, or evaluating union-wide promised classification
// across composite object.Reader tiers.
func IsPromised(ctx context.Context, src any, id object.ID) (object.ID, bool, error) {
	if f, ok := object.UnwrapAs[object.Formatter](src); ok && f.Format().Valid() {
		if id.IsSet() && id.Format() != f.Format() {
			return object.ID{}, false, &object.FormatMismatchError{Expected: f.Format(), Actual: id.Format(), ID: id}
		}
	}
	if err := checkContext(ctx); err != nil {
		return object.ID{}, false, err
	}
	if !id.IsSet() || id.IsNull() {
		return object.ID{}, false, nil
	}
	if pc, ok := unwrapPromisorCap[Checker](src); ok {
		return pc.IsPromised(ctx, id)
	}
	if ps, ok := unwrapPromisorCap[Source](src); ok {
		ids, err := ps.PromisedIDs(ctx)
		if err != nil {
			return object.ID{}, false, err
		}
		if slices.Contains(ids, id) {
			return object.ID{}, true, nil
		}
		return object.ID{}, false, nil
	}
	if r, ok := src.(object.Reader); ok {
		return (&classifierReader{base: r}).IsPromised(ctx, id)
	}
	return object.ID{}, false, nil
}

// HasActivePromisor reports whether r or any underlying store or member reader
// has active partial-clone or promisor state: a non-nil on-demand [Fetcher] or
// [SizeFetcher], configured partial-clone metadata (`PromisorConfigured()`),
// active promisor packs or held promisor objects, locally absent promised
// object IDs, or a standalone [Checker].
//
// All discovery probes execute under [WithoutFetch] so calling HasActivePromisor
// never triggers remote hydration.
func HasActivePromisor(ctx context.Context, r object.Reader) (bool, error) {
	if err := checkContext(ctx); err != nil {
		return false, err
	}
	if r == nil {
		return false, nil
	}
	localCtx := WithoutFetch(ctx)

	fp, hasFetcher, err := unwrapFetchCap[fetcherProvider](localCtx, r)
	if err != nil {
		return false, err
	}
	if hasFetcher && !isNilFetcher(fp.promisorFetcher()) {
		return true, nil
	}
	sf, hasSizeFetcher, err := unwrapFetchCap[SizeFetcher](localCtx, r)
	if err != nil {
		return false, err
	}
	if hasSizeFetcher && !isNilSizeFetcher(sf) {
		return true, nil
	}

	members, err := discoverPromisorMembers(localCtx, r)
	if err != nil {
		return false, err
	}
	for _, m := range members {
		if err := checkContext(localCtx); err != nil {
			return false, err
		}
		if pc, ok := m.(ConfiguredReporter); ok && pc.PromisorConfigured() {
			return true, nil
		}
		if ep, ok := m.(EvidenceProvider); ok {
			_, present, err := ep.HasPromisorEvidence(localCtx)
			if err != nil || present {
				return present, err
			}
			continue
		}
		if ps, ok := m.(Source); ok {
			objs, err := ps.PromisorObjects(localCtx)
			if err != nil {
				return false, err
			}
			if len(objs) > 0 {
				return true, nil
			}
			ids, err := ps.PromisedIDs(localCtx)
			if err != nil {
				return false, err
			}
			if len(ids) > 0 {
				return true, nil
			}
			continue
		}
		if pm, ok := m.(PromisedIDMapper); ok {
			mMap, err := pm.PromisedIDMap(localCtx)
			if err != nil {
				return false, err
			}
			if len(mMap) > 0 {
				return true, nil
			}
			continue
		}
		if _, ok := m.(Checker); ok {
			return true, nil
		}
	}
	return false, nil
}

func unwrapPromisorCap[T any](src any) (T, bool) {
	matched, ok, _ := unwrapPromisorCapBounded[T](context.Background(), src, false, true, 0)
	return matched, ok
}

func unwrapFetchCap[T any](ctx context.Context, src any) (T, bool, error) {
	return unwrapPromisorCapBounded[T](ctx, src, true, false, 0)
}

func unwrapPromisorCapBounded[T any](ctx context.Context, src any, stopAtCompat, stopAtUnion bool, depth int) (T, bool, error) {
	var zero T
	if src == nil || depth > 64 {
		return zero, false, nil
	}
	if matched, ok := src.(T); ok {
		return matched, true, nil
	}
	if gci, ok := src.(object.GuardedCapabilityInterceptor); ok {
		for _, gc := range gci.GuardedInterceptedCapabilities() {
			val, mask := object.UnwrapGuardedCapability(gc)
			if val == nil || mask&object.RestrictAll != 0 {
				continue
			}
			if matched, ok := val.(T); ok {
				return matched, true, nil
			}
		}
	} else if ci, ok := src.(object.CapabilityInterceptor); ok {
		for _, capVal := range ci.InterceptedCapabilities() {
			val, mask := object.UnwrapGuardedCapability(capVal)
			if val == nil || mask&object.RestrictAll != 0 {
				continue
			}
			if matched, ok := val.(T); ok {
				return matched, true, nil
			}
		}
	}
	if cr, hasRestrictor := src.(object.CapabilityRestrictor); hasRestrictor {
		if cr.CapabilityRestrictions()&object.RestrictAll != 0 {
			return zero, false, nil
		}
	}
	if stopAtCompat {
		if cf, ok := src.(interface{ CompatFormat() object.Format }); ok && cf.CompatFormat().Valid() {
			return zero, false, nil
		}
	}
	if stopAtUnion {
		if _, ok := src.(object.ContextMemberReaderProvider); ok {
			return zero, false, nil
		}
		if _, ok := src.(object.MemberReaderProvider); ok {
			return zero, false, nil
		}
	}
	if au, ok := src.(object.AnyUnwrapper); ok {
		if next := au.UnwrapDecorator(); next != nil {
			matched, ok, err := unwrapPromisorCapBounded[T](ctx, next, stopAtCompat, stopAtUnion, depth+1)
			if err != nil || ok {
				return matched, ok, err
			}
		}
	}
	if next := object.UnwrapStore(src); next != nil {
		matched, ok, err := unwrapPromisorCapBounded[T](ctx, next, stopAtCompat, stopAtUnion, depth+1)
		if err != nil || ok {
			return matched, ok, err
		}
	}
	if !stopAtUnion {
		if cmp, ok := src.(object.ContextMemberReaderProvider); ok {
			members, err := cmp.MemberReadersContext(ctx)
			if err != nil {
				return zero, false, err
			}
			for _, m := range members {
				if m == nil {
					continue
				}
				matched, ok, mErr := unwrapPromisorCapBounded[T](ctx, m, stopAtCompat, stopAtUnion, depth+1)
				if mErr != nil || ok {
					return matched, ok, mErr
				}
			}
			return zero, false, nil
		}
		if mp, ok := src.(object.MemberReaderProvider); ok {
			for _, m := range mp.MemberReaders() {
				if m == nil {
					continue
				}
				matched, ok, mErr := unwrapPromisorCapBounded[T](ctx, m, stopAtCompat, stopAtUnion, depth+1)
				if mErr != nil || ok {
					return matched, ok, mErr
				}
			}
		}
	}
	return zero, false, nil
}

// WithoutFetch returns a derived context that suppresses on-demand remote
// hydration in [NewReader] lookups so local presence, size, and
// reachability probes observe [*PromisedError] without invoking [Fetcher].
func WithoutFetch(ctx context.Context) context.Context {
	if ctx == nil {
		panic("promisor: nil context.Context in WithoutFetch is misuse")
	}
	return object.WithoutPromisorFetch(ctx)
}

func isFetchSuppressed(ctx context.Context) bool {
	return object.IsPromisorFetchSuppressed(ctx)
}

// Fetcher fetches promised object IDs from a promisor remote into the
// underlying store on a promised-object read miss.
type Fetcher interface {
	Fetch(ctx context.Context, ids ...object.ID) error
}

// FetcherFunc adapts a function to the Fetcher interface.
type FetcherFunc func(ctx context.Context, ids ...object.ID) error

// Fetch calls f(ctx, ids...).
func (f FetcherFunc) Fetch(ctx context.Context, ids ...object.ID) error {
	if f == nil {
		return nil
	}
	return f(ctx, ids...)
}

func isNilFetcher(f Fetcher) bool {
	if f == nil {
		return true
	}
	if fn, ok := f.(FetcherFunc); ok && fn == nil {
		return true
	}
	return false
}

func isNilSizeFetcher(sf SizeFetcher) bool {
	if sf == nil {
		return true
	}
	if fn, ok := sf.(SizeFetcherFunc); ok && fn == nil {
		return true
	}
	return false
}

type fetcherProvider interface {
	promisorFetcher() Fetcher
}

type fetcherAdapter struct {
	f Fetcher
}

func (a fetcherAdapter) promisorFetcher() Fetcher { return a.f }

// NewReader wraps base so that when Object(ctx, id) encounters a
// *PromisedError and fetcher is non-nil, it invokes fetcher.Fetch(ctx, id) and
// retries the lookup once, binding returned objects back to the decorated Reader.
func NewReader(base object.Reader, fetcher Fetcher) object.Reader {
	if base == nil {
		panic("promisor: nil object.Reader in NewReader is misuse")
	}
	if isNilFetcher(fetcher) {
		fetcher = nil
	}
	return &promisorReader{
		ReaderDecorator: object.ReaderDecorator{Base: base},
		fetcher:         fetcher,
	}
}

// NewReaderWithSizeFetcher wraps base with both an on-demand object
// [Fetcher] and a promised-object [SizeFetcher].
func NewReaderWithSizeFetcher(base object.Reader, fetcher Fetcher, sizeFetcher SizeFetcher) object.Reader {
	if base == nil {
		panic("promisor: nil object.Reader in NewReaderWithSizeFetcher is misuse")
	}
	if isNilFetcher(fetcher) {
		fetcher = nil
	}
	if isNilSizeFetcher(sizeFetcher) {
		sizeFetcher = nil
	}
	return &promisorReader{
		ReaderDecorator: object.ReaderDecorator{Base: base},
		fetcher:         fetcher,
		sizeFetcher:     sizeFetcher,
	}
}

// WithSizeFetcher decorates base with sizeFetcher so [FetchSizes] and
// [object.UnwrapAs] can resolve promised object sizes without hydrating full
// payloads.
func WithSizeFetcher(base object.Reader, sizeFetcher SizeFetcher) object.Reader {
	if base == nil {
		panic("promisor: nil object.Reader in WithSizeFetcher is misuse")
	}
	if isNilSizeFetcher(sizeFetcher) {
		sizeFetcher = nil
	}
	return &promisorReader{
		ReaderDecorator: object.ReaderDecorator{Base: base},
		sizeFetcher:     sizeFetcher,
	}
}

type promisorReader struct {
	object.ReaderDecorator
	fetcher     Fetcher
	sizeFetcher SizeFetcher
}

var (
	_ object.StoreUnwrapper        = (*promisorReader)(nil)
	_ object.CapabilityInterceptor = (*promisorReader)(nil)
)

func (r *promisorReader) InterceptedCapabilities() []any {
	if r == nil {
		return nil
	}
	var caps []any
	if r.fetcher != nil {
		caps = append(caps, fetcherAdapter{f: r.fetcher})
	}
	if r.sizeFetcher != nil {
		caps = append(caps, r.sizeFetcher)
	}
	if supportsStoredSize(r.Base) {
		caps = append(caps, promisorReaderStoredSizer{r: r})
	}
	return caps
}

type promisorReaderStoredSizer struct {
	r *promisorReader
}

func (p promisorReaderStoredSizer) StoredSize(ctx context.Context, id object.ID) (uint64, error) {
	sz, err := object.StoredSize(ctx, p.r.Base, id)
	if err != nil {
		if errors.Is(err, ErrPromised) && p.r.fetcher != nil && !isFetchSuppressed(ctx) {
			var srcID object.ID
			var pe *PromisedError
			if errors.As(err, &pe) {
				srcID = pe.SourceID
			}
			if fErr := p.r.fetcher.Fetch(ctx, id); fErr != nil {
				return 0, &FetchError{ID: id, Cause: object.AttachSourceErrorID(id, fErr)}
			}
			sz, err = object.StoredSize(ctx, p.r.Base, id)
			if err != nil && (errors.Is(err, ErrPromised) || errors.Is(err, object.ErrNotFound)) {
				return 0, &IncompleteFetchError{
					ID:       id,
					SourceID: srcID,
					Reason:   "object still absent locally after fetch",
					Cause:    object.AttachSourceErrorID(id, err),
				}
			}
		}
		if err != nil {
			return 0, object.AttachSourceErrorID(id, err)
		}
	}
	return sz, nil
}

func supportsStoredSize(r object.Reader) bool {
	return object.SupportsStoredSize(r)
}

func (r *promisorReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, err := r.Base.Object(ctx, id)
	if err != nil {
		if errors.Is(err, ErrPromised) && r.fetcher != nil && !isFetchSuppressed(ctx) {
			var srcID object.ID
			var pe *PromisedError
			if errors.As(err, &pe) {
				srcID = pe.SourceID
			}
			if fErr := r.fetcher.Fetch(ctx, id); fErr != nil {
				return nil, &FetchError{ID: id, Cause: object.AttachSourceErrorID(id, fErr)}
			}
			obj, err = r.Base.Object(ctx, id)
			if err != nil && (errors.Is(err, ErrPromised) || errors.Is(err, object.ErrNotFound)) {
				return nil, &IncompleteFetchError{
					ID:       id,
					SourceID: srcID,
					Reason:   "object still absent locally after fetch",
					Cause:    object.AttachSourceErrorID(id, err),
				}
			}
		}
		if err != nil {
			return nil, object.AttachSourceErrorID(id, err)
		}
	}
	return object.BindReader(obj, r), nil
}

func checkContext(ctx context.Context) error {
	if ctx == nil {
		panic("promisor: nil context.Context is misuse")
	}
	return ctx.Err()
}
