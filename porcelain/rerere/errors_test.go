package rerere_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/rerere"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestErrorKindsNilGuardsAndUnwrap(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-rerere-outcomes",
		"REQ-rerere-error-data",
	)

	var nilMalformed *rerere.MalformedDataError
	var nilAbsent *rerere.ResolutionAbsentError
	var nilInvalid *rerere.InvalidOptionsError
	var nilOpFail *rerere.OperationFailureError

	if nilMalformed.Error() != "<nil>" || nilMalformed.Is(rerere.ErrMalformedData) || nilMalformed.Unwrap() != nil {
		t.Fatalf("nil MalformedDataError behavior invalid")
	}
	if nilAbsent.Error() != "<nil>" || nilAbsent.Is(rerere.ErrResolutionAbsent) {
		t.Fatalf("nil ResolutionAbsentError behavior invalid")
	}
	if nilInvalid.Error() != "<nil>" || nilInvalid.Is(rerere.ErrInvalidOptions) || nilInvalid.Unwrap() != nil {
		t.Fatalf("nil InvalidOptionsError behavior invalid")
	}
	if nilOpFail.Error() != "<nil>" || nilOpFail.Unwrap() != nil {
		t.Fatalf("nil OperationFailureError behavior invalid")
	}

	id := makeConflictID(t, object.SHA1, 0x2a)
	rootCause := errors.New("underlying io fault")

	me := &rerere.MalformedDataError{
		Operation:  "DecodeTracking",
		Path:       "a/b.txt",
		Identity:   id,
		Variant:    2,
		HasVariant: true,
		Field:      "variant",
		Offset:     41,
		HasOffset:  true,
		Reason:     "bad decimal",
		Cause:      rootCause,
		Completed:  []rerere.CacheStep{{Kind: rerere.StepClaimPreimage}},
	}
	if !errors.Is(me, rerere.ErrMalformedData) || errors.Is(me, rerere.ErrResolutionAbsent) || errors.Is(me, rerere.ErrInvalidOptions) {
		t.Fatalf("MalformedDataError Is mismatch")
	}
	if !errors.Is(me, rootCause) {
		t.Fatalf("MalformedDataError Unwrap mismatch")
	}
	if !strings.Contains(me.Error(), "a/b.txt") || !strings.Contains(me.Error(), "variant 2") || !strings.Contains(me.Error(), "byte 41") {
		t.Fatalf("MalformedDataError.Error() = %q", me.Error())
	}

	ra := &rerere.ResolutionAbsentError{
		Operation:        "Forget",
		Path:             "c.txt",
		Identity:         id,
		FailedPaths:      []string{"c.txt"},
		UnattemptedPaths: []string{"d.txt"},
	}
	if !errors.Is(ra, rerere.ErrResolutionAbsent) || errors.Is(ra, rerere.ErrMalformedData) {
		t.Fatalf("ResolutionAbsentError Is mismatch")
	}
	if !strings.Contains(ra.Error(), "c.txt") {
		t.Fatalf("ResolutionAbsentError.Error() = %q", ra.Error())
	}

	ioe := &rerere.InvalidOptionsError{
		Operation: "Normalize",
		Option:    "MarkerSize",
		Value:     "-1",
		Reason:    "negative",
	}
	if !errors.Is(ioe, rerere.ErrInvalidOptions) || errors.Is(ioe, rerere.ErrMalformedData) {
		t.Fatalf("InvalidOptionsError Is mismatch")
	}

	ofe := &rerere.OperationFailureError{
		Operation:  "Expire",
		Path:       "rr-cache/" + id.Hex(),
		Identity:   id,
		Variant:    0,
		HasVariant: true,
		Cause:      rootCause,
		Completed:  []rerere.CacheStep{{Kind: rerere.StepRemoveThisimage}},
	}
	if !errors.Is(ofe, rootCause) || errors.Is(ofe, rerere.ErrMalformedData) || errors.Is(ofe, rerere.ErrResolutionAbsent) {
		t.Fatalf("OperationFailureError Is/Unwrap mismatch")
	}
	for _, k := range []rerere.CacheStepKind{
		rerere.StepClaimPreimage,
		rerere.StepPublishPreimage,
		rerere.StepPublishPostimage,
		rerere.StepTouchPostimage,
		rerere.StepRemoveThisimage,
		rerere.StepRemovePostimage,
		rerere.StepRemovePreimage,
		rerere.StepRemoveDir,
		rerere.StepPublishTracking,
		rerere.StepRemoveTracking,
	} {
		if !k.Valid() || k.String() == "" {
			t.Fatalf("CacheStepKind %q invalid", k)
		}
	}
	if rerere.CacheStepKind("bogus").Valid() {
		t.Fatalf("expected bogus CacheStepKind invalid")
	}
}
