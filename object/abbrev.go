package object

import (
	"context"
	"errors"
	"fmt"
	"math/bits"
	"strings"
)

const (
	// MinAbbrevLen is the minimum abbreviated object ID length (4 hex characters).
	MinAbbrevLen = 4
	// DefaultFallbackAbbrevLen is the fallback default abbreviation length (7 hex
	// characters).
	DefaultFallbackAbbrevLen = 7
)

// IDAbbreviator computes the abbreviated hexadecimal spelling of an object ID.
type IDAbbreviator interface {
	AbbreviateID(ctx context.Context, id ID) (string, error)
}

// IDAbbreviatorFunc adapts an ordinary function to [IDAbbreviator].
type IDAbbreviatorFunc func(ctx context.Context, id ID) (string, error)

// AbbreviateID calls f(ctx, id).
func (f IDAbbreviatorFunc) AbbreviateID(ctx context.Context, id ID) (string, error) {
	if ctx == nil {
		panic("object: nil context.Context in AbbreviateID is misuse")
	}
	if f == nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return "", &CapabilityUnavailableError{
			Capability: "IDAbbreviator",
			Subject:    id.String(),
		}
	}
	return f(ctx, id)
}

// AutoAbbrevMinLen computes the automatic minimum abbreviation length from an
// approximate object count N:
//
//	max(DefaultFallbackAbbrevLen, ceil((msb(N) + 1) / 2)) with msb(0) = 0
func AutoAbbrevMinLen(approxObjectCount uint64) int {
	// bits.Len64(n) equals floor(log2(n)) + 1 for n > 0, so (bits.Len64(n) + 1) / 2
	// equals ceil((msb(n) + 1) / 2) for all n > 0 (and both clamp to
	// DefaultFallbackAbbrevLen at n == 0).
	return max(DefaultFallbackAbbrevLen, (bits.Len64(approxObjectCount)+1)/2)
}

// ValidateAbbrevLen validates an explicit abbreviation length against format's
// hex width: 0 requests full-width IDs, while non-zero values must be in
// [MinAbbrevLen]..format.HexSize().
func ValidateAbbrevLen(n int, format Format) error {
	maxHex := SHA256HexSize
	if format.Valid() {
		maxHex = format.HexSize()
	}
	if n == 0 {
		return nil
	}
	if n < MinAbbrevLen || n > maxHex {
		return &InvalidAbbrevOptionsError{
			Option: "AbbrevLen",
			Value:  fmt.Sprintf("%d", n),
			Reason: fmt.Sprintf("abbreviation length must be 0 or in %d..%d", MinAbbrevLen, maxHex),
		}
	}
	return nil
}

// FullIDAbbreviator returns an [IDAbbreviator] that always renders full-width
// lowercase hexadecimal object IDs.
func FullIDAbbreviator(defaultFormat Format) IDAbbreviator {
	return IDAbbreviatorFunc(func(ctx context.Context, id ID) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return fullHexForID(id, defaultFormat)
	})
}

// FixedIDAbbreviator returns an [IDAbbreviator] that truncates every object ID to
// length n (or full width when n <= 0 or n >= hexSize), validating that any
// positive n is at least [MinAbbrevLen].
func FixedIDAbbreviator(n int, defaultFormat Format) IDAbbreviator {
	return IDAbbreviatorFunc(func(ctx context.Context, id ID) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		fmtUse := id.Format()
		if !fmtUse.Valid() {
			fmtUse = defaultFormat
		}
		if n > 0 {
			if err := ValidateAbbrevLen(n, fmtUse); err != nil {
				return "", err
			}
		}
		hex, err := fullHexForID(id, fmtUse)
		if err != nil {
			return "", err
		}
		if n <= 0 || n >= len(hex) {
			return hex, nil
		}
		return hex[:n], nil
	})
}

// UniqueIDAbbreviator returns an [IDAbbreviator] that computes per-ID unique
// prefixes against resolver starting at minLen (or [AutoAbbrevMinLen](approxCount)
// when minLen < 0, or full width when minLen == 0).
func UniqueIDAbbreviator(
	resolver PrefixResolver,
	minLen int,
	approxCount uint64,
	defaultFormat Format,
) IDAbbreviator {
	return IDAbbreviatorFunc(func(ctx context.Context, id ID) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		fmtUse := id.Format()
		if !fmtUse.Valid() {
			fmtUse = defaultFormat
		}
		hex, err := fullHexForID(id, fmtUse)
		if err != nil {
			return "", err
		}
		hexSize := len(hex)

		startLen := minLen
		if startLen < 0 {
			startLen = AutoAbbrevMinLen(approxCount)
		} else if startLen == 0 {
			return hex, nil
		} else if err := ValidateAbbrevLen(startLen, fmtUse); err != nil {
			return "", err
		}
		if startLen >= hexSize {
			return hex, nil
		}
		if resolver == nil {
			return hex[:startLen], nil
		}

		isAbsent := !id.IsSet() || id.IsAbsent()
		for cur := startLen; cur < hexSize; cur++ {
			pfx := hex[:cur]
			resolved, resErr := resolver.ResolvePrefix(ctx, pfx)
			if resErr == nil {
				if !isAbsent && resolved == id {
					return pfx, nil
				}
				// Another object in the store has this prefix; extend by 1.
				continue
			}
			if errors.Is(resErr, ErrAmbiguousPrefix) {
				continue
			}
			if errors.Is(resErr, ErrNotFound) {
				return pfx, nil
			}
			return "", resErr
		}
		return hex, nil
	})
}

// NewIDAbbreviator validates minLen eagerly (when positive) and returns an
// [IDAbbreviator] configured for full-width (minLen == 0), automatic minimum
// length (minLen < 0), or explicit minimum length (minLen >= MinAbbrevLen).
func NewIDAbbreviator(
	resolver PrefixResolver,
	minLen int,
	approxCount uint64,
	defaultFormat Format,
) (IDAbbreviator, error) {
	if minLen > 0 {
		if err := ValidateAbbrevLen(minLen, defaultFormat); err != nil {
			return nil, err
		}
	}
	if minLen == 0 {
		return FullIDAbbreviator(defaultFormat), nil
	}
	return UniqueIDAbbreviator(resolver, minLen, approxCount, defaultFormat), nil
}

func fullHexForID(id ID, defaultFormat Format) (string, error) {
	if id.IsSet() {
		return id.String(), nil
	}
	if !defaultFormat.Valid() {
		return "", &InvalidAbbrevOptionsError{
			Option: "Format",
			Reason: "hash format is required to format an unset/absent object ID",
		}
	}
	return strings.Repeat("0", defaultFormat.HexSize()), nil
}

// AbbreviateWithLength abbreviates id using explicitLen when non-zero, or
// abbreviator when non-nil, or [DefaultFallbackAbbrevLen] (7) otherwise.
func AbbreviateWithLength(
	ctx context.Context,
	id ID,
	explicitLen int,
	fullIndex bool,
	abbreviator IDAbbreviator,
	defaultFormat Format,
) (string, error) {
	fmtUse := id.Format()
	if !fmtUse.Valid() {
		fmtUse = defaultFormat
	}
	hex, err := fullHexForID(id, fmtUse)
	if err != nil {
		return "", err
	}
	if fullIndex {
		return hex, nil
	}
	if explicitLen != 0 {
		if err := ValidateAbbrevLen(explicitLen, fmtUse); err != nil {
			return "", err
		}
		if explicitLen >= len(hex) {
			return hex, nil
		}
		return hex[:explicitLen], nil
	}
	if abbreviator != nil {
		out, err := abbreviator.AbbreviateID(ctx, id)
		if err != nil {
			return "", err
		}
		if len(out) < MinAbbrevLen || len(out) > len(hex) || !strings.HasPrefix(hex, out) {
			return "", &InvalidAbbrevOptionsError{
				Option: "IDAbbreviator",
				Value:  out,
				Reason: fmt.Sprintf("abbreviated ID %q is not a valid %d..%d hex prefix of %s", out, MinAbbrevLen, len(hex), hex),
			}
		}
		return out, nil
	}
	if DefaultFallbackAbbrevLen >= len(hex) {
		return hex, nil
	}
	return hex[:DefaultFallbackAbbrevLen], nil
}
