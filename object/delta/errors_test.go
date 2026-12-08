package delta_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/delta"
)

func TestDeltaErrorsAndSourceIDAttachment(t *testing.T) {
	t.Parallel()

	id1, err := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{0x11}, 20))
	if err != nil {
		t.Fatalf("IDFromRawBytes: %v", err)
	}
	id2, err := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{0x22}, 20))
	if err != nil {
		t.Fatalf("IDFromRawBytes: %v", err)
	}

	inv := &delta.InvalidError{
		Location: "test.pack",
		Offset:   42,
		Reason:   "bad opcode",
	}
	if !errors.Is(inv, delta.ErrInvalid) || !errors.Is(inv, object.ErrCorrupt) {
		t.Fatalf("InvalidError Is mismatch: %v", inv)
	}
	if !strings.Contains(inv.Error(), "42") || !strings.Contains(inv.Error(), "bad opcode") {
		t.Fatalf("unexpected InvalidError.Error(): %q", inv.Error())
	}
	attached, changed := inv.WithSourceID(id1)
	if !changed {
		t.Fatal("expected WithSourceID to attach unset ID")
	}
	var invAttached *delta.InvalidError
	if !errors.As(attached, &invAttached) || invAttached.ID != id1 {
		t.Fatalf("expected attached ID %s, got %+v", id1, attached)
	}
	if _, changedAgain := invAttached.WithSourceID(id2); changedAgain {
		t.Fatal("expected WithSourceID not to overwrite existing ID")
	}

	lim := &delta.LimitExceededError{
		Kind:     delta.LimitResultBytes,
		Limit:    100,
		Observed: 200,
		Offset:   12,
	}
	if !errors.Is(lim, delta.ErrLimitExceeded) {
		t.Fatalf("LimitExceededError Is mismatch: %v", lim)
	}
	if !strings.Contains(lim.Error(), "200") || !strings.Contains(lim.Error(), "100") {
		t.Fatalf("unexpected LimitExceededError.Error(): %q", lim.Error())
	}
	limAttachedErr, limChanged := lim.WithSourceID(id1)
	if !limChanged {
		t.Fatal("expected LimitExceededError.WithSourceID to attach unset ID")
	}
	var limAttached *delta.LimitExceededError
	if !errors.As(limAttachedErr, &limAttached) || limAttached.ID != id1 {
		t.Fatalf("expected attached ID %s, got %+v", id1, limAttachedErr)
	}
	if _, changedAgain := limAttached.WithSourceID(id2); changedAgain {
		t.Fatal("expected LimitExceededError.WithSourceID not to overwrite existing ID")
	}

	optErr := &delta.InvalidSearchOptionsError{
		Field:  "Window",
		Value:  "-1",
		Reason: "window must be non-negative",
	}
	if !errors.Is(optErr, delta.ErrInvalidSearchOptions) {
		t.Fatalf("InvalidSearchOptionsError Is mismatch: %v", optErr)
	}
	if !strings.Contains(optErr.Error(), "Window=-1") {
		t.Fatalf("unexpected InvalidSearchOptionsError.Error(): %q", optErr.Error())
	}
	emptyValErr := &delta.InvalidSearchOptionsError{
		Field:  "Window",
		Reason: "window must be non-negative",
	}
	if !strings.Contains(emptyValErr.Error(), "Window: window must be non-negative") {
		t.Fatalf("unexpected empty-Value InvalidSearchOptionsError.Error(): %q", emptyValErr.Error())
	}
	for _, tc := range []struct {
		err  *delta.InvalidSearchOptionsError
		want string
	}{
		{&delta.InvalidSearchOptionsError{Field: "Window", Value: "-1"}, "delta: invalid search option Window=-1"},
		{&delta.InvalidSearchOptionsError{Field: "Window"}, "delta: invalid search option Window"},
		{&delta.InvalidSearchOptionsError{Reason: "negative limit"}, "delta: invalid search options: negative limit"},
		{&delta.InvalidSearchOptionsError{}, delta.ErrInvalidSearchOptions.Error()},
		{nil, delta.ErrInvalidSearchOptions.Error()},
	} {
		if got := tc.err.Error(); got != tc.want {
			t.Fatalf("InvalidSearchOptionsError(%+v).Error() = %q, want %q", tc.err, got, tc.want)
		}
	}
}
