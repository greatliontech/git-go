package bitmap_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestErrorsSentinelsAndNilSafety(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-error-data",
		"REQ-bitmap-outcomes",
	)

	if got := bitmap.ErrInvalidOptions.Error(); got == "" {
		t.Fatal("empty ErrInvalidOptions string")
	}
	if got := bitmap.ErrWritingRefused.Error(); got == "" {
		t.Fatal("empty ErrWritingRefused string")
	}
	if errors.Is(bitmap.ErrInvalidOptions, bitmap.ErrWritingRefused) {
		t.Fatal("ErrInvalidOptions must not match ErrWritingRefused")
	}
	if errors.Is(bitmap.ErrInvalidOptions, object.ErrCorrupt) {
		t.Fatal("ErrInvalidOptions must be distinguishable from object.ErrCorrupt")
	}
	if errors.Is(bitmap.ErrWritingRefused, object.ErrCorrupt) {
		t.Fatal("ErrWritingRefused must be distinguishable from object.ErrCorrupt")
	}

	var nilOpt *bitmap.InvalidOptionsError
	if nilOpt.Error() != string(bitmap.ErrInvalidOptions) {
		t.Fatalf("nil InvalidOptionsError.Error() = %q", nilOpt.Error())
	}
	if nilOpt.Is(bitmap.ErrInvalidOptions) {
		t.Fatal("nil InvalidOptionsError.Is must return false")
	}
	if nilOpt.Unwrap() != nil {
		t.Fatal("nil InvalidOptionsError.Unwrap must return nil")
	}

	cause := errors.New("bad syntax")
	optCases := []*bitmap.InvalidOptionsError{
		{Option: "Decay", Group: "grp", Value: "-1", Reason: "must be >= 0", Cause: cause},
		{Option: "Trust", Value: "99", Reason: "unknown mode"},
		{Option: "Pattern", Reason: "empty pattern"},
		{Reason: "general invalid option"},
		{},
	}
	for _, errVal := range optCases {
		if !errors.Is(errVal, bitmap.ErrInvalidOptions) {
			t.Fatalf("%v did not match ErrInvalidOptions", errVal)
		}
		if errors.Is(errVal, bitmap.ErrWritingRefused) {
			t.Fatalf("%v falsely matched ErrWritingRefused", errVal)
		}
		if s := errVal.Error(); s == "" {
			t.Fatal("empty Error() string")
		}
	}
	if !errors.Is(optCases[0], cause) {
		t.Fatal("InvalidOptionsError did not unwrap cause")
	}
	if !strings.Contains(optCases[0].Error(), "grp") {
		t.Fatalf("expected group name in %q", optCases[0].Error())
	}

	var nilRef *bitmap.WritingRefusedError
	if nilRef.Error() != string(bitmap.ErrWritingRefused) {
		t.Fatalf("nil WritingRefusedError.Error() = %q", nilRef.Error())
	}
	if nilRef.Is(bitmap.ErrWritingRefused) {
		t.Fatal("nil WritingRefusedError.Is must return false")
	}
	if nilRef.Unwrap() != nil {
		t.Fatal("nil WritingRefusedError.Unwrap must return nil")
	}

	cid := makeSyntheticID(t, object.SHA1, 0x11, 1)
	oid := makeSyntheticID(t, object.SHA1, 0x22, 2)
	refCases := []*bitmap.WritingRefusedError{
		{Target: "pack-a.bitmap", CommitID: cid, ObjectID: oid, Reason: "missing closure", Cause: cause},
		{CommitID: cid, Reason: "outside target"},
		{Field: "EntryCount", Value: 500, Max: 100, Reason: "overflow"},
		{Target: "multi-pack-index.bitmap", Reason: "missing RIDX"},
		{Reason: "refused"},
		{},
	}
	for _, errVal := range refCases {
		if !errors.Is(errVal, bitmap.ErrWritingRefused) {
			t.Fatalf("%v did not match ErrWritingRefused", errVal)
		}
		if errors.Is(errVal, bitmap.ErrInvalidOptions) {
			t.Fatalf("%v falsely matched ErrInvalidOptions", errVal)
		}
		if s := errVal.Error(); s == "" {
			t.Fatal("empty Error() string")
		}
	}
	if !errors.Is(refCases[0], cause) {
		t.Fatal("WritingRefusedError did not unwrap cause")
	}
	if !strings.Contains(refCases[0].Error(), cid.String()) || !strings.Contains(refCases[0].Error(), oid.String()) {
		t.Fatalf("expected commit and object IDs in %q", refCases[0].Error())
	}
}
