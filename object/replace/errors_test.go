package replace_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/reference"
	"pgregory.net/rapid"
)

func TestErrorSentinelsAndNilSafety(t *testing.T) {
	t.Parallel()

	sentinels := []error{
		replace.ErrInvalidReplacement,
		replace.ErrTypeMismatch,
		replace.ErrChainRefused,
	}
	for i, a := range sentinels {
		for j, b := range sentinels {
			if i != j && errors.Is(a, b) {
				t.Fatalf("sentinel %v falsely matched %v", a, b)
			}
		}
		if errors.Is(a, object.ErrInvalidID) || errors.Is(a, object.ErrNotFound) || errors.Is(a, object.ErrUnexpectedObjectType) {
			t.Fatalf("sentinel %v falsely matched object sentinel", a)
		}
	}

	// Typed-nil receivers must never panic and must not match sentinels.
	var nilInvalid *replace.InvalidReplacementError
	var nilMismatch *replace.TypeMismatchError
	var nilChain *replace.ChainRefusedError

	if got := nilInvalid.Error(); got != replace.ErrInvalidReplacement.Error() {
		t.Fatalf("nilInvalid.Error() = %q, want %q", got, replace.ErrInvalidReplacement.Error())
	}
	if nilInvalid.Is(replace.ErrInvalidReplacement) || errors.Is(error(nilInvalid), replace.ErrInvalidReplacement) {
		t.Fatalf("typed-nil InvalidReplacementError matched sentinel")
	}
	if nilInvalid.Unwrap() != nil {
		t.Fatalf("nilInvalid.Unwrap() = %v, want nil", nilInvalid.Unwrap())
	}

	if got := nilMismatch.Error(); got != replace.ErrTypeMismatch.Error() {
		t.Fatalf("nilMismatch.Error() = %q, want %q", got, replace.ErrTypeMismatch.Error())
	}
	if nilMismatch.Is(replace.ErrTypeMismatch) || errors.Is(error(nilMismatch), replace.ErrTypeMismatch) {
		t.Fatalf("typed-nil TypeMismatchError matched sentinel")
	}

	if got := nilChain.Error(); got != replace.ErrChainRefused.Error() {
		t.Fatalf("nilChain.Error() = %q, want %q", got, replace.ErrChainRefused.Error())
	}
	if nilChain.Is(replace.ErrChainRefused) || errors.Is(error(nilChain), replace.ErrChainRefused) {
		t.Fatalf("typed-nil ChainRefusedError matched sentinel")
	}

	idA := mustID(t, object.SHA1, 0x11)
	idB := mustID(t, object.SHA1, 0x22)
	idC := mustID(t, object.SHA1, 0x33)
	rootCause := errors.New("underlying cause")

	invVariants := []*replace.InvalidReplacementError{
		{RefName: "refs/replace/bad", Reason: "bad suffix", Cause: rootCause},
		{RefName: "refs/replace/bad"},
		{OriginalID: idA, Reason: "duplicate original"},
		{Reason: "generic invalid"},
		{},
	}
	for _, inv := range invVariants {
		if !errors.Is(inv, replace.ErrInvalidReplacement) {
			t.Fatalf("expected %v to match ErrInvalidReplacement", inv)
		}
		if errors.Is(inv, replace.ErrTypeMismatch) || errors.Is(inv, replace.ErrChainRefused) {
			t.Fatalf("unexpected cross-match for %v", inv)
		}
		if inv.Error() == "" {
			t.Fatalf("expected non-empty Error() for %#v", inv)
		}
	}
	if !errors.Is(invVariants[0], rootCause) {
		t.Fatalf("expected InvalidReplacementError to unwrap Cause")
	}

	tmDirect := &replace.TypeMismatchError{
		RequestedID:  idA,
		OriginalID:   idA,
		TargetID:     idB,
		OriginalKind: object.KindCommit,
		TargetKind:   object.KindBlob,
	}
	tmIndirect := &replace.TypeMismatchError{
		RequestedID:  idA,
		OriginalID:   idB,
		TargetID:     idC,
		OriginalKind: object.KindCommit,
		TargetKind:   object.KindTree,
	}
	for _, tm := range []*replace.TypeMismatchError{tmDirect, tmIndirect} {
		if !errors.Is(tm, replace.ErrTypeMismatch) {
			t.Fatalf("expected %v to match ErrTypeMismatch", tm)
		}
		if !strings.Contains(tm.Error(), tm.OriginalKind.String()) || !strings.Contains(tm.Error(), tm.TargetKind.String()) {
			t.Fatalf("TypeMismatchError.Error() = %q missing kind names", tm.Error())
		}
	}
	if info, ok := replace.ExtractErrorInfo(tmIndirect); !ok || info.RequestedID != idA || info.OriginalID != idB || info.TargetID != idC || info.SelectedID != idC {
		t.Fatalf("ExtractErrorInfo(tmIndirect) = (%+v, %v)", info, ok)
	}

	crReason := &replace.ChainRefusedError{
		RequestedID: idA,
		Chain:       []object.ID{idA, idB, idA},
		Reason:      "replacement cycle",
	}
	crNoReason := &replace.ChainRefusedError{
		RequestedID: idA,
		Chain:       []object.ID{idA, idA},
	}
	for _, cr := range []*replace.ChainRefusedError{crReason, crNoReason} {
		if !errors.Is(cr, replace.ErrChainRefused) {
			t.Fatalf("expected %v to match ErrChainRefused", cr)
		}
		if !strings.Contains(cr.Error(), idA.String()) {
			t.Fatalf("ChainRefusedError.Error() = %q missing RequestedID", cr.Error())
		}
	}
	if info, ok := replace.ExtractErrorInfo(crReason); !ok || info.RequestedID != idA || info.OriginalID != idB || info.TargetID != idA {
		t.Fatalf("ExtractErrorInfo(crReason) = (%+v, %v)", info, ok)
	}
	if _, ok := replace.ExtractErrorInfo(nil); ok {
		t.Fatalf("ExtractErrorInfo(nil) succeeded")
	}
	if _, ok := replace.ExtractErrorInfo(errors.New("plain")); ok {
		t.Fatalf("ExtractErrorInfo(plain) succeeded")
	}
}

func TestErrorsRapidProperties(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		seedA := rapid.ByteRange(1, 250).Draw(rt, "seedA")
		seedB := rapid.ByteRange(1, 250).Draw(rt, "seedB")
		idA := mustID(t, format, seedA)
		idB := mustID(t, format, seedB)
		reason := rapid.StringMatching(`[a-z0-9 -]{0,24}`).Draw(rt, "reason")

		symVal := reference.MustSymbolic(reference.MustNewName("refs/heads/main"))
		inv := &replace.InvalidReplacementError{
			RefName:    replace.RefPrefix + idA.String(),
			OriginalID: idA,
			TargetID:   idB,
			Value:      symVal,
			Reason:     reason,
		}
		tm := &replace.TypeMismatchError{
			RequestedID:  idA,
			OriginalID:   idA,
			TargetID:     idB,
			OriginalKind: object.KindCommit,
			TargetKind:   object.KindBlob,
		}
		cr := &replace.ChainRefusedError{
			RequestedID: idA,
			Chain:       []object.ID{idA, idB, idA},
			Reason:      reason,
		}

		if !errors.Is(inv, replace.ErrInvalidReplacement) || errors.Is(inv, replace.ErrTypeMismatch) || errors.Is(inv, replace.ErrChainRefused) {
			rt.Fatalf("InvalidReplacementError sentinel mismatch")
		}
		if !errors.Is(tm, replace.ErrTypeMismatch) || errors.Is(tm, replace.ErrInvalidReplacement) || errors.Is(tm, replace.ErrChainRefused) {
			rt.Fatalf("TypeMismatchError sentinel mismatch")
		}
		if !errors.Is(cr, replace.ErrChainRefused) || errors.Is(cr, replace.ErrInvalidReplacement) || errors.Is(cr, replace.ErrTypeMismatch) {
			rt.Fatalf("ChainRefusedError sentinel mismatch")
		}
		if inv.Error() == "" || tm.Error() == "" || cr.Error() == "" {
			rt.Fatalf("unexpected empty Error() string")
		}
	})
}
