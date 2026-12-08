package promisor

import (
	"context"
	"errors"

	"github.com/greatliontech/git-go/object"
)

// SizeFetcher resolves the uncompressed object byte sizes for promised object IDs
// without hydrating full object payloads (for example via Git Protocol v2 object-info).
type SizeFetcher interface {
	FetchSizes(ctx context.Context, ids ...object.ID) (map[object.ID]uint64, error)
}

// SizeFetcherFunc adapts an ordinary function to [SizeFetcher].
type SizeFetcherFunc func(ctx context.Context, ids ...object.ID) (map[object.ID]uint64, error)

// FetchSizes calls f(ctx, ids...).
func (f SizeFetcherFunc) FetchSizes(ctx context.Context, ids ...object.ID) (map[object.ID]uint64, error) {
	if f == nil {
		return nil, nil
	}
	return f(ctx, ids...)
}

func validatePrefetchIDs(ctx context.Context, r object.Reader, ids []object.ID) (object.Format, error) {
	var expectedFormat, compatFormat object.Format
	if f, ok := object.UnwrapAs[object.Formatter](r); ok {
		expectedFormat = f.Format()
	}
	if cf, ok := object.UnwrapAs[interface{ CompatFormat() object.Format }](r); ok {
		compatFormat = cf.CompatFormat()
	}
	if expectedFormat.Valid() {
		for _, id := range ids {
			if !id.IsSet() || id.IsNull() {
				return expectedFormat, &object.InvalidLookupArgumentError{ID: id}
			}
			if !id.Format().Valid() {
				return expectedFormat, &object.FormatMismatchError{Expected: expectedFormat, Actual: id.Format(), ID: id}
			}
			if id.Format() != expectedFormat && (!compatFormat.Valid() || id.Format() != compatFormat) {
				return expectedFormat, &object.FormatMismatchError{Expected: expectedFormat, Actual: id.Format(), ID: id}
			}
		}
	} else {
		for _, id := range ids {
			if !id.IsSet() || id.IsNull() {
				return expectedFormat, &object.InvalidLookupArgumentError{ID: id}
			}
		}
	}
	return expectedFormat, checkContext(ctx)
}

func deduplicateInOrder(ids []object.ID) []object.ID {
	if len(ids) == 0 {
		return nil
	}
	out := make([]object.ID, 0, len(ids))
	seen := make(map[object.ID]struct{}, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	return out
}

func checkLocalPresence(ctx context.Context, r object.Reader, expectedFormat object.Format, id object.ID) (held bool, promisedSrc object.ID, promised bool, err error) {
	localCtx := WithoutFetch(ctx)
	isNativeID := !expectedFormat.Valid() || id.Format() == expectedFormat
	if isNativeID {
		if checker, ok := object.UnwrapAs[object.Checker](r); ok {
			has, hErr := checker.Has(localCtx, id)
			if hErr != nil {
				return false, object.ID{}, false, hErr
			}
			if has {
				return true, object.ID{}, false, nil
			}
			srcID, isProm, pErr := IsPromised(localCtx, r, id)
			if pErr != nil {
				return false, object.ID{}, false, pErr
			}
			if isProm {
				return false, srcID, true, nil
			}
			_, oErr := r.Object(localCtx, id)
			if oErr == nil {
				return true, object.ID{}, false, nil
			}
			if errors.Is(oErr, ErrPromised) {
				var pe *PromisedError
				if errors.As(oErr, &pe) {
					return false, pe.SourceID, true, nil
				}
				return false, object.ID{}, true, nil
			}
			if errors.Is(oErr, object.ErrNotFound) {
				return false, object.ID{}, false, nil
			}
			return false, object.ID{}, false, oErr
		}
	}

	_, oErr := r.Object(localCtx, id)
	if oErr == nil {
		return true, object.ID{}, false, nil
	}
	if errors.Is(oErr, ErrPromised) {
		var pe *PromisedError
		if errors.As(oErr, &pe) {
			return false, pe.SourceID, true, nil
		}
		return false, object.ID{}, true, nil
	}
	if errors.Is(oErr, object.ErrNotFound) {
		if isNativeID {
			srcID, isProm, pErr := IsPromised(localCtx, r, id)
			if pErr != nil {
				return false, object.ID{}, false, pErr
			}
			return false, srcID, isProm, nil
		}
		return false, object.ID{}, false, nil
	}
	return false, object.ID{}, false, oErr
}

// Prefetch hydrates all locally absent promised object IDs in ids in a single
// batch [Fetcher.Fetch] call, skipping IDs already held locally.
func Prefetch(ctx context.Context, r object.Reader, ids ...object.ID) error {
	if ctx == nil {
		panic("promisor: nil context.Context in Prefetch is misuse")
	}
	if r == nil {
		panic("promisor: nil object.Reader in Prefetch is misuse")
	}
	expectedFormat, err := validatePrefetchIDs(ctx, r, ids)
	if err != nil {
		return err
	}
	unique := deduplicateInOrder(ids)
	if len(unique) == 0 {
		return nil
	}

	var missingPromised []object.ID
	var firstPromisedSrc object.ID
	for _, id := range unique {
		held, srcID, promised, err := checkLocalPresence(ctx, r, expectedFormat, id)
		if err != nil {
			return object.AttachSourceErrorID(id, err)
		}
		if held {
			continue
		}
		if !promised {
			return &object.MissingObjectError{ID: id}
		}
		if len(missingPromised) == 0 {
			firstPromisedSrc = srcID
		}
		missingPromised = append(missingPromised, id)
	}
	if len(missingPromised) == 0 {
		return nil
	}

	fp, hasFetcher, fCapErr := unwrapFetchCap[fetcherProvider](ctx, r)
	if fCapErr != nil {
		return fCapErr
	}
	if !hasFetcher || fp.promisorFetcher() == nil {
		return &PromisedError{ID: missingPromised[0], SourceID: firstPromisedSrc}
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := fp.promisorFetcher().Fetch(ctx, missingPromised...); err != nil {
		return &FetchError{ID: missingPromised[0], Cause: err}
	}
	if err := checkContext(ctx); err != nil {
		return err
	}

	for _, id := range missingPromised {
		held, _, _, err := checkLocalPresence(ctx, r, expectedFormat, id)
		if err != nil {
			return object.AttachSourceErrorID(id, err)
		}
		if !held {
			return &IncompleteFetchError{ID: id, Reason: "object still absent locally after fetch"}
		}
	}
	return nil
}

// FetchSizes resolves the uncompressed byte sizes of ids: reading local sizes
// directly for locally held objects and querying [SizeFetcher] in a single
// batch call for unhydrated promised objects without hydrating full payloads.
func FetchSizes(ctx context.Context, r object.Reader, ids ...object.ID) (map[object.ID]uint64, error) {
	if ctx == nil {
		panic("promisor: nil context.Context in FetchSizes is misuse")
	}
	if r == nil {
		panic("promisor: nil object.Reader in FetchSizes is misuse")
	}
	expectedFormat, err := validatePrefetchIDs(ctx, r, ids)
	if err != nil {
		return nil, err
	}
	sizes := make(map[object.ID]uint64, len(ids))
	unique := deduplicateInOrder(ids)
	if len(unique) == 0 {
		return sizes, nil
	}

	localCtx := WithoutFetch(ctx)
	var promisedMissing []object.ID
	var firstPromisedSrc object.ID
	for _, id := range unique {
		held, srcID, promised, err := checkLocalPresence(ctx, r, expectedFormat, id)
		if err != nil {
			return nil, object.AttachSourceErrorID(id, err)
		}
		if held {
			obj, oErr := r.Object(localCtx, id)
			if oErr != nil {
				return nil, object.AttachSourceErrorID(id, oErr)
			}
			sz, szErr := obj.Size(localCtx)
			if szErr != nil {
				return nil, object.AttachSourceErrorID(id, szErr)
			}
			sizes[id] = sz
			continue
		}
		if !promised {
			return nil, &object.MissingObjectError{ID: id}
		}
		if len(promisedMissing) == 0 {
			firstPromisedSrc = srcID
		}
		promisedMissing = append(promisedMissing, id)
	}
	if len(promisedMissing) == 0 {
		return sizes, nil
	}

	sf, ok, sfCapErr := unwrapFetchCap[SizeFetcher](ctx, r)
	if sfCapErr != nil {
		return nil, sfCapErr
	}
	if !ok || isNilSizeFetcher(sf) {
		return nil, &PromisedError{
			ID:       promisedMissing[0],
			SourceID: firstPromisedSrc,
			Reason:   "no SizeFetcher configured",
			Cause: &object.CapabilityUnavailableError{
				Capability: "promisor.SizeFetcher",
				Subject:    "promisor.FetchSizes",
			},
		}
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	fetchedSizes, err := sf.FetchSizes(ctx, promisedMissing...)
	if err != nil {
		return nil, &FetchError{ID: promisedMissing[0], Cause: err}
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	for _, id := range promisedMissing {
		sz, present := fetchedSizes[id]
		if !present {
			return nil, &IncompleteFetchError{ID: id, Reason: "size missing from SizeFetcher response"}
		}
		sizes[id] = sz
	}
	return sizes, nil
}
