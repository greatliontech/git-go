package patchmail_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/porcelain/patchmail"
)

func TestErrorsSentinelsAndNilReceivers(t *testing.T) {
	t.Parallel()

	for _, k := range []patchmail.ErrorKind{
		patchmail.ErrInvalidMailOptions,
		patchmail.ErrMalformedPatchMail,
		patchmail.ErrEncodingFailure,
	} {
		if k.Error() == "" {
			t.Fatal("expected non-empty ErrorKind")
		}
	}

	cause := errors.New("inner cause")

	var nilInv *patchmail.InvalidMailOptionsError
	if nilInv.Kind() != "" || nilInv.Error() != "<nil>" || nilInv.Is(patchmail.ErrInvalidMailOptions) || nilInv.Unwrap() != nil {
		t.Fatal("nil InvalidMailOptionsError did not guard")
	}
	inv := &patchmail.InvalidMailOptionsError{Operation: "FormatPatch", Option: "MIME", Value: "bad", Reason: "invalid", Cause: cause}
	if inv.Kind() != patchmail.ErrInvalidMailOptions || !errors.Is(inv, patchmail.ErrInvalidMailOptions) || !errors.Is(inv, cause) {
		t.Fatalf("InvalidMailOptionsError mismatch: %v", inv)
	}
	if !strings.Contains(inv.Error(), `"bad"`) {
		t.Fatalf("unexpected Error(): %q", inv.Error())
	}

	var nilMal *patchmail.MalformedPatchMailError
	if nilMal.Kind() != "" || nilMal.Error() != "<nil>" || nilMal.Is(patchmail.ErrMalformedPatchMail) || nilMal.Unwrap() != nil {
		t.Fatal("nil MalformedPatchMailError did not guard")
	}
	mal := &patchmail.MalformedPatchMailError{Source: "p.hg", Line: 4, Reason: "bad date", Cause: cause}
	if mal.Kind() != patchmail.ErrMalformedPatchMail || !errors.Is(mal, patchmail.ErrMalformedPatchMail) || !errors.Is(mal, cause) {
		t.Fatalf("MalformedPatchMailError mismatch: %v", mal)
	}
	if !strings.Contains(mal.Error(), "p.hg:4") {
		t.Fatalf("unexpected Error(): %q", mal.Error())
	}
	malOrd := &patchmail.MalformedPatchMailError{MessageOrdinal: 2, Reason: "empty"}
	if !strings.Contains(malOrd.Error(), "mail #2") {
		t.Fatalf("unexpected Error(): %q", malOrd.Error())
	}

	var nilEnc *patchmail.EncodingFailureError
	if nilEnc.Kind() != "" || nilEnc.Error() != "<nil>" || nilEnc.Is(patchmail.ErrEncodingFailure) || nilEnc.Unwrap() != nil {
		t.Fatal("nil EncodingFailureError did not guard")
	}
	enc := &patchmail.EncodingFailureError{MessageOrdinal: 3, Charset: "EBCDIC", TargetEncoding: "UTF-8", Reason: "unsupported", Cause: cause}
	if enc.Kind() != patchmail.ErrEncodingFailure || !errors.Is(enc, patchmail.ErrEncodingFailure) || !errors.Is(enc, cause) {
		t.Fatalf("EncodingFailureError mismatch: %v", enc)
	}

	var nilOp *patchmail.AMOperationError
	if nilOp.Error() != "<nil>" || nilOp.Unwrap() != nil {
		t.Fatal("nil AMOperationError did not guard")
	}
	hookCause := &merge.HookRefusedError{
		Role:           merge.HookApplypatchMsg,
		MessageOrdinal: 2,
		Cause:          cause,
	}
	opErr := &patchmail.AMOperationError{Operation: "Run", Phase: "step", MessageOrdinal: 2, Cause: hookCause}
	if !errors.Is(opErr, merge.ErrHookRefused) || !errors.Is(opErr, cause) {
		t.Fatalf("AMOperationError did not preserve errors.Is: %v", opErr)
	}
	if !strings.Contains(opErr.Error(), "mail #2") {
		t.Fatalf("unexpected AMOperationError.Error(): %q", opErr.Error())
	}
	opNoOrd := &patchmail.AMOperationError{Operation: "Quit", Phase: "worktree", Cause: cause}
	if !strings.Contains(opNoOrd.Error(), "Quit (worktree)") {
		t.Fatalf("unexpected AMOperationError.Error(): %q", opNoOrd.Error())
	}
}
