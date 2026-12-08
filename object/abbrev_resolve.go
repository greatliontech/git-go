package object

import (
	"context"
	"errors"
)

const hexDigits = "0123456789abcdef"

var errStopDisambiguation = errors.New("object: stop disambiguation")

type disambiguationState struct {
	src             Reader
	expected        Kind
	seen            map[ID]struct{}
	matched         []ID
	all             []ID
	firstActualKind Kind
}

func newDisambiguationState(src Reader, expected Kind) *disambiguationState {
	return &disambiguationState{
		src:      src,
		expected: expected,
		seen:     make(map[ID]struct{}),
	}
}

func (d *disambiguationState) recordCandidate(ctx context.Context, id ID) error {
	if _, dup := d.seen[id]; dup {
		return nil
	}
	d.seen[id] = struct{}{}
	obj, err := d.src.Object(ctx, id)
	if err != nil {
		return err
	}
	kind := obj.Kind()
	if len(d.all) == 0 {
		d.firstActualKind = kind
	}
	d.all = append(d.all, id)
	if kind == d.expected {
		d.matched = append(d.matched, id)
		if len(d.matched) >= 2 {
			return errStopDisambiguation
		}
	}
	return nil
}

func (d *disambiguationState) finish(normPrefix string) (ID, error) {
	if len(d.matched) == 1 {
		return d.matched[0], nil
	}
	if len(d.matched) >= 2 {
		SortIDs(d.matched)
		return ID{}, &AmbiguousPrefixError{
			Prefix:     normPrefix,
			Candidates: d.matched,
		}
	}
	if len(d.all) >= 2 {
		SortIDs(d.all)
		return ID{}, &AmbiguousPrefixError{
			Prefix:     normPrefix,
			Candidates: d.all,
		}
	}
	if len(d.all) == 1 {
		return ID{}, &UnexpectedObjectTypeError{
			ID:       d.all[0],
			Expected: d.expected,
			Actual:   d.firstActualKind,
		}
	}
	return ID{}, &MissingObjectError{}
}

// ResolvePrefixKind resolves hexPrefix against src to the unique held object of kind
// expected, disambiguating colliding prefixes by object kind when only one
// candidate matches expected.
func ResolvePrefixKind(ctx context.Context, src Reader, hexPrefix string, expected Kind) (ID, error) {
	if ctx == nil {
		panic("object: nil context.Context is misuse")
	}
	if src == nil {
		panic("object: nil Reader is misuse")
	}
	if err := ValidateKind(expected); err != nil {
		return ID{}, err
	}
	fmtCap, ok := UnwrapAs[Formatter](src)
	if !ok || fmtCap == nil {
		return ID{}, &CapabilityUnavailableError{Capability: "object.Formatter"}
	}
	format := fmtCap.Format()
	normPrefix, err := AdmitResolvePrefix(ctx, format, MinAbbrevLen, hexPrefix)
	if err != nil {
		return ID{}, err
	}

	if resolver, hasResolver := UnwrapAs[PrefixResolver](src); hasResolver && resolver != nil {
		return resolveKindWithPrefixResolver(ctx, src, resolver, format, normPrefix, expected)
	}
	if scanner, hasScanner := UnwrapAs[Scanner](src); hasScanner && scanner != nil {
		return resolveKindWithScanner(ctx, src, scanner, normPrefix, expected)
	}
	return ID{}, &CapabilityUnavailableError{Capability: "object.PrefixResolver"}
}

func resolveKindWithPrefixResolver(
	ctx context.Context,
	src Reader,
	resolver PrefixResolver,
	format Format,
	normPrefix string,
	expected Kind,
) (ID, error) {
	id, err := resolver.ResolvePrefix(ctx, normPrefix)
	if err == nil {
		obj, objErr := src.Object(ctx, id)
		if objErr != nil {
			return ID{}, objErr
		}
		if obj.Kind() != expected {
			return ID{}, &UnexpectedObjectTypeError{
				ID:       id,
				Expected: expected,
				Actual:   obj.Kind(),
			}
		}
		return id, nil
	}
	if errors.Is(err, ErrNotFound) {
		return ID{}, err
	}
	if !errors.Is(err, ErrAmbiguousPrefix) {
		return ID{}, err
	}

	state := newDisambiguationState(src, expected)
	if refErr := refineAmbiguousPrefix(ctx, resolver, format, normPrefix, err, state); refErr != nil && !errors.Is(refErr, errStopDisambiguation) {
		return ID{}, refErr
	}
	return state.finish(normPrefix)
}

func refineAmbiguousPrefix(
	ctx context.Context,
	resolver PrefixResolver,
	format Format,
	curPrefix string,
	ambiguousErr error,
	state *disambiguationState,
) error {
	if len(curPrefix) >= format.HexSize() {
		var amb *AmbiguousPrefixError
		if errors.As(ambiguousErr, &amb) && len(amb.Candidates) > 0 {
			for _, cand := range amb.Candidates {
				if err := state.recordCandidate(ctx, cand); err != nil {
					return err
				}
			}
			return nil
		}
		return ambiguousErr
	}

	buf := make([]byte, len(curPrefix)+1)
	copy(buf, curPrefix)
	for i := 0; i < len(hexDigits); i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		buf[len(curPrefix)] = hexDigits[i]
		nextPrefix := string(buf)
		id, err := resolver.ResolvePrefix(ctx, nextPrefix)
		if err == nil {
			if recErr := state.recordCandidate(ctx, id); recErr != nil {
				return recErr
			}
			continue
		}
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if errors.Is(err, ErrAmbiguousPrefix) {
			if subErr := refineAmbiguousPrefix(ctx, resolver, format, nextPrefix, err, state); subErr != nil {
				return subErr
			}
			continue
		}
		return err
	}
	return nil
}

func resolveKindWithScanner(
	ctx context.Context,
	src Reader,
	scanner Scanner,
	normPrefix string,
	expected Kind,
) (ID, error) {
	state := newDisambiguationState(src, expected)
	err := scanner.Each(ctx, func(id ID) error {
		if !MatchesPrefix(id, normPrefix) {
			return nil
		}
		return state.recordCandidate(ctx, id)
	})
	if err != nil && !errors.Is(err, errStopDisambiguation) {
		return ID{}, err
	}
	return state.finish(normPrefix)
}
