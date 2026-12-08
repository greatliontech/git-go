package object

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type stubPrefixResolver struct {
	ids []ID
	err error
}

func (s stubPrefixResolver) ResolvePrefix(ctx context.Context, hexPrefix string) (ID, error) {
	if err := ctx.Err(); err != nil {
		return ID{}, err
	}
	if s.err != nil {
		return ID{}, s.err
	}
	var matches []ID
	for _, id := range s.ids {
		if strings.HasPrefix(id.String(), hexPrefix) {
			matches = append(matches, id)
		}
	}
	switch len(matches) {
	case 0:
		return ID{}, ErrNotFound
	case 1:
		return matches[0], nil
	default:
		return ID{}, &AmbiguousPrefixError{Prefix: hexPrefix, Candidates: matches}
	}
}

func TestAutoAbbrevMinLenAndValidation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-abbrev",
		"REQ-patch-abbrev-config",
		"REQ-patch-full-index",
	)

	cases := []struct {
		count uint64
		want  int
	}{
		{0, 7},
		{1, 7},
		{15, 7},
		{(1 << 13) - 1, 7}, // msb=12 -> (12+1+1)/2 = 7
		{1 << 13, 7},       // msb=13 -> (13+1+1)/2 = 7
		{1 << 14, 8},       // msb=14 -> (14+1+1)/2 = 8
		{1 << 16, 9},       // msb=16 -> (16+1+1)/2 = 9
		{1 << 20, 11},      // msb=20 -> (20+1+1)/2 = 11
	}
	for _, tc := range cases {
		if got := AutoAbbrevMinLen(tc.count); got != tc.want {
			t.Fatalf("AutoAbbrevMinLen(%d) = %d, want %d", tc.count, got, tc.want)
		}
	}

	if err := ValidateAbbrevLen(0, SHA1); err != nil {
		t.Fatalf("ValidateAbbrevLen(0) failed: %v", err)
	}
	if err := ValidateAbbrevLen(4, SHA1); err != nil {
		t.Fatalf("ValidateAbbrevLen(4) failed: %v", err)
	}
	if err := ValidateAbbrevLen(40, SHA1); err != nil {
		t.Fatalf("ValidateAbbrevLen(40) failed: %v", err)
	}
	if err := ValidateAbbrevLen(3, SHA1); !errors.Is(err, ErrInvalidAbbrevOptions) {
		t.Fatalf("ValidateAbbrevLen(3) = %v, want ErrInvalidOptions", err)
	}
	if err := ValidateAbbrevLen(41, SHA1); !errors.Is(err, ErrInvalidAbbrevOptions) {
		t.Fatalf("ValidateAbbrevLen(41) = %v, want ErrInvalidOptions", err)
	}
	if err := ValidateAbbrevLen(64, SHA256); err != nil {
		t.Fatalf("ValidateAbbrevLen(64, SHA256) failed: %v", err)
	}

	if _, err := NewIDAbbreviator(nil, 3, 0, SHA1); !errors.Is(err, ErrInvalidAbbrevOptions) {
		t.Fatalf("NewIDAbbreviator(3) = %v, want ErrInvalidOptions", err)
	}
	if abbr, err := NewIDAbbreviator(nil, 0, 0, SHA1); err != nil || abbr == nil {
		t.Fatalf("NewIDAbbreviator(0) = (%v, %v)", abbr, err)
	}
	if abbr, err := NewIDAbbreviator(nil, -1, 100, SHA1); err != nil || abbr == nil {
		t.Fatalf("NewIDAbbreviator(-1) = (%v, %v)", abbr, err)
	}
}

func TestUniqueAndFixedIDAbbreviators(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-abbrev",
		"REQ-patch-abbrev-config",
		"REQ-patch-full-index",
	)

	ctx := context.Background()
	id1, err := ParseID(SHA1, "abcdef0123456789abcdef0123456789abcdef01")
	if err != nil {
		t.Fatal(err)
	}
	id2, err := ParseID(SHA1, "abcdef0999999999abcdef0123456789abcdef02")
	if err != nil {
		t.Fatal(err)
	}
	zeroPrefixObj, err := ParseID(SHA1, "0000000123456789abcdef0123456789abcdef03")
	if err != nil {
		t.Fatal(err)
	}

	resolver := stubPrefixResolver{ids: []ID{id1, id2, zeroPrefixObj}}
	uniq := UniqueIDAbbreviator(resolver, -1, 100, SHA1)

	// id1 and id2 share 7-char prefix "abcdef0", so UniqueIDAbbreviator must extend to 8 chars.
	got1, err := uniq.AbbreviateID(ctx, id1)
	if err != nil {
		t.Fatal(err)
	}
	if got1 != "abcdef01" {
		t.Fatalf("got1 = %q, want %q", got1, "abcdef01")
	}

	got2, err := uniq.AbbreviateID(ctx, id2)
	if err != nil {
		t.Fatal(err)
	}
	if got2 != "abcdef09" {
		t.Fatalf("got2 = %q, want %q", got2, "abcdef09")
	}

	// Null ID collides with zeroPrefixObj on "0000000", so it extends to 8 zeros.
	nullID, _ := SHA1.NullID()
	gotZero, err := uniq.AbbreviateID(ctx, nullID)
	if err != nil {
		t.Fatal(err)
	}
	if gotZero != "00000000" {
		t.Fatalf("gotZero = %q, want %q", gotZero, "00000000")
	}

	// Unset ID with defaultFormat uses zeros.
	fixed := FixedIDAbbreviator(7, SHA1)
	gotUnset, err := fixed.AbbreviateID(ctx, ID{})
	if err != nil {
		t.Fatal(err)
	}
	if gotUnset != "0000000" {
		t.Fatalf("gotUnset = %q, want %q", gotUnset, "0000000")
	}

	full := FullIDAbbreviator(SHA1)
	gotFull, err := full.AbbreviateID(ctx, id1)
	if err != nil {
		t.Fatal(err)
	}
	if gotFull != id1.String() {
		t.Fatalf("gotFull = %q, want %q", gotFull, id1.String())
	}

	// AbbreviateWithLength validates custom abbreviator answers.
	badAbbrev := IDAbbreviatorFunc(func(context.Context, ID) (string, error) {
		return "xyz", nil
	})
	if _, err := AbbreviateWithLength(ctx, id1, 0, false, badAbbrev, SHA1); !errors.Is(err, ErrInvalidAbbrevOptions) {
		t.Fatalf("expected ErrInvalidOptions for bad abbreviator answer, got %v", err)
	}
}

func TestPropertyAutoAbbrevAndUniqueExtension(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-abbrev",
		"REQ-patch-abbrev-config",
	)

	rapid.Check(t, func(rt *rapid.T) {
		count := rapid.Uint64().Draw(rt, "count")
		minLen := AutoAbbrevMinLen(count)
		if minLen < DefaultFallbackAbbrevLen || minLen > 33 {
			rt.Fatalf("AutoAbbrevMinLen(%d) = %d out of bounds", count, minLen)
		}

		// Monotonicity check with count*4.
		if count <= (1 << 60) {
			nextLen := AutoAbbrevMinLen(count * 4)
			if nextLen < minLen {
				rt.Fatalf("non-monotonic AutoAbbrevMinLen: f(%d)=%d > f(%d)=%d", count, minLen, count*4, nextLen)
			}
		}
	})
}
