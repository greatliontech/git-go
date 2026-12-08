package remotehelper_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/remotehelper"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestHelperFailureErrorNilSafetyRedactionAndCodecWrapping(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-transport-helper-outcomes",
		"REQ-transport-helper-codec-errors",
	)

	var nilErr *remotehelper.HelperFailureError
	if nilErr.Kind() != "" || nilErr.Is(remotehelper.ErrHelperFailure) {
		t.Fatalf("nil *HelperFailureError must not match ErrHelperFailure")
	}
	if nilErr.Unwrap() != nil {
		t.Fatalf("nil *HelperFailureError Unwrap must be nil")
	}
	if nilErr.Error() == "" || nilErr.GoString() == "" {
		t.Fatalf("nil *HelperFailureError must format safely")
	}

	cause := errors.New("underlying cause")
	hf := &remotehelper.HelperFailureError{
		Helper:      "testgit",
		Phase:       "push",
		Record:      "error refs/heads/main https://alice:s3cr3t@example.com/repo.git",
		Bound:       "MaxLineBytes",
		Limit:       128,
		Observed:    256,
		ExitCode:    128,
		HasExitCode: true,
		FailedCheck: "pack-trailer",
		Reason:      "Authorization: Bearer super-secret-token",
		Cause:       cause,
	}
	if hf.Kind() != remotehelper.ErrHelperFailure || !errors.Is(hf, remotehelper.ErrHelperFailure) || !errors.Is(hf, cause) {
		t.Fatalf("HelperFailureError Is/Unwrap mismatch: %v", hf)
	}
	msg := hf.Error()
	goStr := hf.GoString()
	for _, secret := range []string{"s3cr3t", "super-secret-token"} {
		if strings.Contains(msg, secret) || strings.Contains(goStr, secret) {
			t.Fatalf("HelperFailureError leaked %q in Error=%q GoString=%q", secret, msg, goStr)
		}
	}

	// WrapHelperCodecError wraps carrier control/bound/exit errors as HelperFailureError
	// while preserving format mismatch, policy refusals, capability-missing, and cancellation!
	if remotehelper.WrapHelperCodecError(nil, "h", "list") != nil {
		t.Fatalf("WrapHelperCodecError(nil) must return nil")
	}
	cErr := transport.NewCarrierFailureError("testgit", transport.ConversationUnknown, "list", "testgit::/repo", "malformed line", nil)
	cErr.Bound = transport.CarrierLimitHeaderBytes
	cErr.Limit = 10
	cErr.Observed = 20
	cErr.ExitCode = 1
	cErr.HasExitCode = true
	wrapped := remotehelper.WrapHelperCodecError(cErr, "testgit", "list")
	if !isErrHelperFailure(wrapped) || !errors.Is(wrapped, transport.ErrCarrierFailure) {
		t.Fatalf("expected wrapped CarrierFailureError to match ErrHelperFailure and ErrCarrierFailure, got %v", wrapped)
	}

	// Scheme-policy CarrierFailureError stays CarrierFailureError without ErrHelperFailure!
	polErr := transport.NewCarrierFailureError("ext", transport.ConversationUnknown, "scheme-policy", "ext::sh", "not allowed", nil)
	if isErrHelperFailure(remotehelper.WrapHelperCodecError(polErr, "ext", "open")) {
		t.Fatalf("scheme-policy refusal must not be wrapped as ErrHelperFailure")
	}

	// FormatMismatchError, URLRefused, ProgramRefused, CapabilityMissing, and Canceled stay unwrapped.
	preserved := []error{
		context.Canceled,
		context.DeadlineExceeded,
		&object.FormatMismatchError{Expected: object.SHA1, Actual: object.SHA256},
		&urlpolicy.URLRefusedError{Reason: "denied"},
		&transport.ProgramRefusedError{Program: "git-remote-x"},
		&transport.CapabilityMissingError{Feature: "directory"},
	}
	for _, pErr := range preserved {
		got := remotehelper.WrapHelperCodecError(pErr, "testgit", "open")
		if isErrHelperFailure(got) || !errors.Is(got, pErr) {
			t.Fatalf("expected %T preserved without ErrHelperFailure, got %v", pErr, got)
		}
	}
}
