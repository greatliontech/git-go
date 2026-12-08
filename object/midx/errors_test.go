package midx_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object/midx"
)

func TestInvalidMIDXOptionsError(t *testing.T) {
	t.Parallel()

	err := &midx.InvalidOptionsError{
		Field:  "Version",
		Value:  "99",
		Reason: "multi-pack-index version must be 1 or 2",
	}
	if !errors.Is(err, midx.ErrInvalidOptions) {
		t.Fatalf("expected errors.Is(%v, ErrInvalidMIDXOptions)", err)
	}
	if msg := err.Error(); !strings.Contains(msg, "Version (99)") {
		t.Fatalf("unexpected Error() string: %q", msg)
	}
	emptyValErr := &midx.InvalidOptionsError{
		Field:  "Packs",
		Reason: "no pack files to index",
	}
	if msg := emptyValErr.Error(); !strings.Contains(msg, "Packs: no pack files to index") {
		t.Fatalf("unexpected empty-Value Error() string: %q", msg)
	}
	for _, tc := range []struct {
		err  *midx.InvalidOptionsError
		want string
	}{
		{&midx.InvalidOptionsError{Field: "Version", Value: "99"}, "midx: invalid MIDX option Version (99)"},
		{&midx.InvalidOptionsError{Field: "Version"}, "midx: invalid MIDX option Version"},
		{&midx.InvalidOptionsError{Reason: "empty set"}, "midx: invalid multi-pack-index options: empty set"},
		{&midx.InvalidOptionsError{}, midx.ErrInvalidOptions.Error()},
	} {
		if got := tc.err.Error(); got != tc.want {
			t.Fatalf("InvalidMIDXOptionsError(%+v).Error() = %q, want %q", tc.err, got, tc.want)
		}
	}

	var nilErr *midx.InvalidOptionsError
	if nilErr.Is(midx.ErrInvalidOptions) {
		t.Fatal("nil InvalidMIDXOptionsError.Is matched sentinel")
	}
	if got := nilErr.Error(); got != midx.ErrInvalidOptions.Error() {
		t.Fatalf("nil InvalidMIDXOptionsError.Error() = %q, want %q", got, midx.ErrInvalidOptions.Error())
	}
}
