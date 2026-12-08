package transport_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestErrorKindsLimitsAndTypedErrors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-outcomes",
		"REQ-protocol-error-data",
		"REQ-protocol-err",
		"REQ-protocol-certificate-exclusivity",
		"REQ-carrier-outcomes",
		"REQ-carrier-error-data",
		"REQ-carrier-http-pinned-key",
		"REQ-carrier-ssh-permission",
		"REQ-carrier-helper-permission",
	)

	var nilProto *transport.ProtocolError
	if nilProto.Is(transport.ErrProtocol) {
		t.Fatalf("nil *ProtocolError matched ErrProtocol")
	}
	if nilProto.Error() == "" || nilProto.Unwrap() != nil {
		t.Fatalf("nil *ProtocolError Error/Unwrap mismatch")
	}

	cause := errors.New("broken framing")
	perr := &transport.ProtocolError{
		Service:    transport.ServiceUploadPack,
		Version:    transport.ProtocolV2,
		HasVersion: true,
		Phase:      "fetch",
		Direction:  pktline.DirectionRead,
		Offset:     128,
		Field:      "packfile",
		Limit:      transport.LimitTotalBytes,
		Bound:      100,
		Observed:   101,
		PeerBytes:  []byte("0008NAK\n"),
		Reason:     "byte limit exceeded",
		Cause:      cause,
	}
	if !errors.Is(perr, transport.ErrProtocol) || !errors.Is(perr, pktline.ErrProtocol) || !errors.Is(perr, cause) {
		t.Fatalf("ProtocolError sentinel matching failed: %v", perr)
	}
	if errors.Is(perr, transport.ErrRemote) {
		t.Fatalf("ProtocolError unexpectedly matched ErrRemote")
	}
	if !strings.Contains(perr.Error(), "total-bytes") || !strings.Contains(perr.Error(), "git-upload-pack") {
		t.Fatalf("ProtocolError formatting missing metadata: %q", perr.Error())
	}

	idlePErr := &transport.ProtocolError{
		Service:   transport.ServiceUploadPack,
		Phase:     "negotiation",
		Direction: pktline.DirectionRead,
		Limit:     transport.LimitIdle,
		IdleBound: 250 * time.Millisecond,
		Reason:    "idle timeout",
	}
	if !strings.Contains(idlePErr.Error(), "250ms") {
		t.Fatalf("idle ProtocolError formatting missing IdleBound: %q", idlePErr.Error())
	}

	var nilRem *transport.RemoteError
	if nilRem.Is(transport.ErrRemote) || nilRem.Unwrap() != nil || nilRem.Error() == "" {
		t.Fatalf("nil *RemoteError behavior mismatch")
	}
	rerr := &transport.RemoteError{
		Service: transport.ServiceUploadPack,
		Phase:   "fetch",
		Source:  pktline.RemoteSourceErrPacket,
		Message: "repository access denied",
		Raw:     []byte("repository access denied\n"),
	}
	if !errors.Is(rerr, transport.ErrRemote) || !errors.Is(rerr, pktline.ErrRemote) {
		t.Fatalf("RemoteError sentinel matching failed: %v", rerr)
	}
	if !strings.Contains(rerr.Error(), "repository access denied") {
		t.Fatalf("RemoteError formatting missing message: %q", rerr.Error())
	}

	var nilCert *transport.CertificateMismatchError
	if nilCert.Is(transport.ErrCertificateMismatch) || nilCert.Error() == "" {
		t.Fatalf("nil *CertificateMismatchError mismatch")
	}
	certErr := &transport.CertificateMismatchError{
		Field:  "push-options",
		Reason: "outer push options differ from certified options",
	}
	if !errors.Is(certErr, transport.ErrCertificateMismatch) {
		t.Fatalf("CertificateMismatchError must match ErrCertificateMismatch")
	}

	var nilUnv *transport.ServerUnverifiedError
	if nilUnv.Is(transport.ErrServerUnverified) || nilUnv.Unwrap() != nil || nilUnv.Error() == "" {
		t.Fatalf("nil *ServerUnverifiedError mismatch")
	}
	unv := &transport.ServerUnverifiedError{Host: "example.com", Reason: "pinned key mismatch", Cause: cause}
	if !errors.Is(unv, transport.ErrServerUnverified) || !errors.Is(unv, cause) {
		t.Fatalf("ServerUnverifiedError matching failed")
	}

	var nilProg *transport.ProgramRefusedError
	if nilProg.Is(transport.ErrProgramRefused) || nilProg.Unwrap() != nil || nilProg.Error() == "" || nilProg.IsProgramRefusal() {
		t.Fatalf("nil *ProgramRefusedError mismatch")
	}
	progErr := &transport.ProgramRefusedError{
		Program: "ssh",
		Role:    "ssh-carrier",
		Args:    []string{"-p", "22", "example.com"},
		Reason:  "denied by policy",
	}
	if !errors.Is(progErr, transport.ErrProgramRefused) || !progErr.IsProgramRefusal() {
		t.Fatalf("ProgramRefusedError must match ErrProgramRefused and report IsProgramRefusal")
	}

	var nilDenied *transport.RequestDeniedError
	if nilDenied.Is(transport.ErrRequestDenied) || nilDenied.Unwrap() != nil || nilDenied.Error() == "" {
		t.Fatalf("nil *RequestDeniedError mismatch")
	}
	deniedErr := &transport.RequestDeniedError{
		Service: transport.ServiceUploadPack,
		Path:    "/srv/repo.git",
		Reason:  "unauthorized",
	}
	if !errors.Is(deniedErr, transport.ErrRequestDenied) {
		t.Fatalf("RequestDeniedError must match ErrRequestDenied")
	}

	var nilStatic *transport.StaticFallbackError
	if nilStatic.Is(transport.ErrStaticFallbackSelected) || nilStatic.Error() == "" {
		t.Fatalf("nil *StaticFallbackError mismatch")
	}
	staticErr := &transport.StaticFallbackError{
		Selection: transport.HTTPStaticSelection{
			BaseURL: "https://example.com/repo.git",
			Service: transport.ServiceUploadPack,
		},
	}
	if !errors.Is(staticErr, transport.ErrStaticFallbackSelected) {
		t.Fatalf("StaticFallbackError must match ErrStaticFallbackSelected")
	}

	for k := transport.LimitNone; k <= transport.LimitArgumentBytes+1; k++ {
		wantValid := k <= transport.LimitArgumentBytes
		if k.Valid() != wantValid || k.String() == "" {
			t.Fatalf("ProtocolLimitKind(%d) Valid=%v String=%q", k, k.Valid(), k.String())
		}
	}
	for k := transport.CarrierLimitNone; k <= transport.CarrierLimitConnections+1; k++ {
		wantValid := k <= transport.CarrierLimitConnections
		if k.Valid() != wantValid || k.String() == "" {
			t.Fatalf("CarrierLimitKind(%d) Valid=%v String=%q", k, k.Valid(), k.String())
		}
	}
}

func TestCarrierFailureRedactsSecretsRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-error-data",
		"REQ-carrier-outcomes",
	)

	var nilCarrierErr *transport.CarrierFailureError
	if nilCarrierErr.Is(transport.ErrCarrierFailure) || nilCarrierErr.Unwrap() != nil || nilCarrierErr.Error() == "" {
		t.Fatalf("nil *CarrierFailureError mismatch")
	}

	rapid.Check(t, func(rt *rapid.T) {
		user := rapid.StringMatching(`[a-z]{3,8}`).Draw(rt, "user")
		secret := rapid.StringMatching(`sec_[A-Za-z0-9]{8,16}`).Draw(rt, "secret")
		host := rapid.StringMatching(`[a-z]{3,8}\.example\.com`).Draw(rt, "host")
		rawURL := fmt.Sprintf("https://%s:%s@%s/team/repo.git?access_token=%s", user, secret, host, secret)
		innerErr := fmt.Errorf("Get %q: dial tcp failed", rawURL)

		cerr := transport.NewCarrierFailureError(
			"https",
			transport.ConversationStateless,
			"discovery",
			rawURL,
			"failed at "+rawURL,
			innerErr,
		)
		cerr.HTTPStatus = 401
		cerr.Bound = transport.CarrierLimitRedirects
		cerr.Limit = 5
		cerr.Observed = 6

		if !errors.Is(cerr, transport.ErrCarrierFailure) {
			rt.Fatalf("CarrierFailureError must match ErrCarrierFailure")
		}
		for _, rendered := range []string{
			cerr.Destination,
			cerr.Reason,
			cerr.Error(),
			fmt.Sprintf("%v", cerr),
			fmt.Sprintf("%+v", cerr),
			fmt.Sprintf("%#v", cerr),
		} {
			if strings.Contains(rendered, secret) {
				rt.Fatalf("secret %q leaked into rendered CarrierFailureError: %q", secret, rendered)
			}
		}

		// Also verify struct-literal CarrierFailureError redacts inline URLs in Sanitized() and GoString() (%#v).
		litErr := &transport.CarrierFailureError{
			Carrier:     "https",
			Destination: rawURL,
			Reason:      "dial " + rawURL + " failed",
		}
		for _, rendered := range []string{
			litErr.Sanitized().Destination,
			litErr.Sanitized().Reason,
			litErr.GoString(),
			fmt.Sprintf("%#v", litErr),
		} {
			if strings.Contains(rendered, secret) {
				rt.Fatalf("secret %q leaked in struct-literal Sanitized/GoString: %q", secret, rendered)
			}
		}
	})
}

func TestServingErrorKindsAndStructuredTypes(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-upload-pack-errors",
		"REQ-upload-pack-error-data",
		"REQ-receive-pack-outcomes",
		"REQ-receive-pack-error-data",
	)

	cause := errors.New("underlying cause")

	var nilOV *transport.OutsideViewError
	if nilOV.Is(transport.ErrOutsideView) || nilOV.Error() == "" {
		t.Fatalf("nil *OutsideViewError mismatch")
	}
	ov := &transport.OutsideViewError{
		Service:    transport.ServiceUploadPack,
		Version:    transport.ProtocolV2,
		HasVersion: true,
		Phase:      "wants",
		ID:         testSHA1ID(1),
		Policy:     transport.IDPolicyWithinView.String(),
		Reason:     "object outside view",
	}
	if !errors.Is(ov, transport.ErrOutsideView) || !strings.Contains(ov.Error(), "outside view") {
		t.Fatalf("OutsideViewError mismatch: %v", ov)
	}

	var nilMU *transport.MembershipUnavailableError
	if nilMU.Is(transport.ErrMembershipUnavailable) || nilMU.Unwrap() != nil || nilMU.Error() == "" {
		t.Fatalf("nil *MembershipUnavailableError mismatch")
	}
	mu := &transport.MembershipUnavailableError{
		Service:     transport.ServiceUploadPack,
		Phase:       "wants",
		ID:          testSHA1ID(2),
		ProofPolicy: transport.ProofPolicyIndexedOnly.String(),
		Bound:       10,
		Observed:    11,
		Reason:      "no bitmap",
		Cause:       cause,
	}
	if !errors.Is(mu, transport.ErrMembershipUnavailable) || !errors.Is(mu, cause) {
		t.Fatalf("MembershipUnavailableError mismatch: %v", mu)
	}

	var nilISP *transport.InvalidServingPolicyError
	if nilISP.Is(transport.ErrInvalidServingPolicy) || nilISP.Unwrap() != nil || nilISP.Error() == "" {
		t.Fatalf("nil *InvalidServingPolicyError mismatch")
	}
	isp := &transport.InvalidServingPolicyError{
		Service: transport.ServiceReceivePack,
		Field:   "Objects",
		Reason:  "nil reader",
		Cause:   cause,
	}
	if !errors.Is(isp, transport.ErrInvalidServingPolicy) || !errors.Is(isp, cause) {
		t.Fatalf("InvalidServingPolicyError mismatch: %v", isp)
	}

	var nilSFF *transport.ServingFunctionFailedError
	if nilSFF.Is(transport.ErrServingFunctionFailed) || nilSFF.Unwrap() != nil || nilSFF.Error() == "" {
		t.Fatalf("nil *ServingFunctionFailedError mismatch")
	}
	sff := &transport.ServingFunctionFailedError{
		Service: transport.ServiceUploadPack,
		Phase:   "pack",
		Role:    "PackProvider",
		Reason:  "boom",
		Cause:   cause,
	}
	if !errors.Is(sff, transport.ErrServingFunctionFailed) || !errors.Is(sff, cause) {
		t.Fatalf("ServingFunctionFailedError mismatch: %v", sff)
	}

	var nilNR *transport.NameRefusedError
	if nilNR.Is(transport.ErrNameRefused) || nilNR.Error() == "" {
		t.Fatalf("nil *NameRefusedError mismatch")
	}
	nr := &transport.NameRefusedError{Reason: "hidden ref"}
	if !errors.Is(nr, transport.ErrNameRefused) {
		t.Fatalf("NameRefusedError mismatch")
	}

	var nilVR *transport.VerdictRejectedError
	if nilVR.Is(transport.ErrVerdictRejected) || nilVR.Unwrap() != nil || nilVR.Error() == "" {
		t.Fatalf("nil *VerdictRejectedError mismatch")
	}
	vr := &transport.VerdictRejectedError{Scope: "deny-deletes", Reason: "deletion prohibited", Cause: cause}
	if !errors.Is(vr, transport.ErrVerdictRejected) || !errors.Is(vr, cause) {
		t.Fatalf("VerdictRejectedError mismatch")
	}

	var nilPHR *transport.PushHookRefusedError
	if nilPHR.Is(transport.ErrPushHookRefused) || nilPHR.Unwrap() != nil || nilPHR.Error() == "" {
		t.Fatalf("nil *PushHookRefusedError mismatch")
	}
	phr := &transport.PushHookRefusedError{Hook: "pre-receive", ExitCode: 1, HasExitCode: true, Reason: "declined", Cause: cause}
	if !errors.Is(phr, transport.ErrPushHookRefused) || !errors.Is(phr, cause) {
		t.Fatalf("PushHookRefusedError mismatch")
	}

	var nilNB *transport.NonceBadError
	if nilNB.Is(transport.ErrNonceBad) || nilNB.Error() == "" {
		t.Fatalf("nil *NonceBadError mismatch")
	}
	nb := &transport.NonceBadError{Status: transport.NonceSlop, SlopSeconds: 120, PermittedSlop: 60, Reason: "outside slop"}
	if !errors.Is(nb, transport.ErrNonceBad) {
		t.Fatalf("NonceBadError mismatch")
	}

	var nilPR *transport.PushRejectedError
	if nilPR.Is(transport.ErrPushRejected) || nilPR.Unwrap() != nil || nilPR.Error() == "" {
		t.Fatalf("nil *PushRejectedError mismatch")
	}
	pr := &transport.PushRejectedError{
		Phase:      "verdict",
		Version:    transport.ProtocolV0,
		HasVersion: true,
		Rejections: []transport.PushCommandRejection{
			{ClientReason: "hidden ref", Cause: nr},
			{ClientReason: "deletion prohibited", Cause: vr},
		},
	}
	if !errors.Is(pr, transport.ErrPushRejected) || !errors.Is(pr, transport.ErrNameRefused) || !errors.Is(pr, transport.ErrVerdictRejected) {
		t.Fatalf("PushRejectedError multi-unwrap failed: %v", pr)
	}

	for k := transport.LimitNone; k <= transport.LimitArgumentBytes+1; k++ {
		wantValid := k <= transport.LimitArgumentBytes
		if k.Valid() != wantValid || k.String() == "" {
			t.Fatalf("ProtocolLimitKind(%d) Valid=%v String=%q", k, k.Valid(), k.String())
		}
	}
}

func TestClientErrorKindsAndNilSafety(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-transport-client-outcomes",
		"REQ-transport-client-error-data",
	)

	cause := errors.New("underlying cause")

	var nilCM *transport.CapabilityMissingError
	if nilCM.Is(transport.ErrCapabilityMissing) || nilCM.Unwrap() != nil || nilCM.Error() == "" {
		t.Fatalf("nil *CapabilityMissingError mismatch")
	}
	cm := &transport.CapabilityMissingError{Service: transport.ServiceUploadPack, Version: transport.ProtocolV0, HasVersion: true, Phase: "fetch", Feature: "filter", Reason: "filter unsupported", Cause: cause}
	if !errors.Is(cm, transport.ErrCapabilityMissing) || !errors.Is(cm, cause) {
		t.Fatalf("CapabilityMissingError mismatch: %v", cm)
	}

	var nilEM *transport.ExpectationMismatchError
	if nilEM.Is(transport.ErrExpectationMismatch) || nilEM.Error() == "" {
		t.Fatalf("nil *ExpectationMismatchError mismatch")
	}
	em := &transport.ExpectationMismatchError{
		Service: transport.ServiceReceivePack,
		Phase:   "push",
		Mismatches: []transport.ExpectationConflict{
			{Ref: reference.MustNewName("refs/heads/main"), ExpectedPresent: false, ObservedPresent: true, ObservedID: testSHA1ID(0x11)},
		},
		Reason: "stale expectation",
	}
	if !errors.Is(em, transport.ErrExpectationMismatch) || !strings.Contains(em.Error(), "refs/heads/main") {
		t.Fatalf("ExpectationMismatchError mismatch: %v", em)
	}

	var nilICR *transport.InvalidClientRequestError
	if nilICR.Is(transport.ErrInvalidClientRequest) || nilICR.Unwrap() != nil || nilICR.Error() == "" {
		t.Fatalf("nil *InvalidClientRequestError mismatch")
	}
	icr := &transport.InvalidClientRequestError{Op: "Fetch", Field: "URL", Value: "https://user:s3cr3t@example.com/repo.git", Reason: "bad", Cause: cause}
	if !errors.Is(icr, transport.ErrInvalidClientRequest) || !errors.Is(icr, cause) || strings.Contains(icr.Error(), "s3cr3t") {
		t.Fatalf("InvalidClientRequestError redaction/unwrap mismatch: %v", icr)
	}

	var nilSUR *transport.ShallowUpdateRefusedError
	if nilSUR.Is(transport.ErrShallowUpdateRefused) || nilSUR.Error() == "" {
		t.Fatalf("nil *ShallowUpdateRefusedError mismatch")
	}
	sur := &transport.ShallowUpdateRefusedError{WantedID: testSHA1ID(0x22), RequiredRoots: []object.ID{testSHA1ID(0x33)}, Reason: "update-shallow required"}
	if !errors.Is(sur, transport.ErrShallowUpdateRefused) {
		t.Fatalf("ShallowUpdateRefusedError mismatch")
	}

	var nilFI *transport.FetchIncompleteError
	if nilFI.Is(transport.ErrFetchIncomplete) || nilFI.Unwrap() != nil || nilFI.Error() == "" {
		t.Fatalf("nil *FetchIncompleteError mismatch")
	}
	fi := &transport.FetchIncompleteError{Phase: "complete", MissingWants: []object.ID{testSHA1ID(0x44)}, Reason: "missing want", Cause: cause}
	if !errors.Is(fi, transport.ErrFetchIncomplete) || !errors.Is(fi, cause) {
		t.Fatalf("FetchIncompleteError mismatch")
	}

	var nilSRR *transport.ShallowRemoteRefusedError
	if nilSRR.Is(transport.ErrShallowRemoteRefused) || nilSRR.Error() == "" {
		t.Fatalf("nil *ShallowRemoteRefusedError mismatch")
	}
	srr := &transport.ShallowRemoteRefusedError{Phase: "fetch", DeclaredIDs: []object.ID{testSHA1ID(0x55)}, Reason: "source repository is shallow"}
	if !errors.Is(srr, transport.ErrShallowRemoteRefused) {
		t.Fatalf("ShallowRemoteRefusedError mismatch")
	}

	if transport.ErrHelperFallbackSelected.Error() == "" {
		t.Fatalf("ErrHelperFallbackSelected must have non-empty Error()")
	}
}

func TestAllTransportErrorsNilSafeKindAndConversationKind(t *testing.T) {
	t.Parallel()

	type kinded interface {
		Kind() transport.ErrorKind
	}

	cases := []struct {
		name string
		nilV kinded
		valV kinded
		want transport.ErrorKind
	}{
		{"ProtocolError", (*transport.ProtocolError)(nil), &transport.ProtocolError{Reason: "r"}, transport.ErrProtocol},
		{"RemoteError", (*transport.RemoteError)(nil), &transport.RemoteError{Message: "m"}, transport.ErrRemote},
		{"CertificateMismatchError", (*transport.CertificateMismatchError)(nil), &transport.CertificateMismatchError{Reason: "r"}, transport.ErrCertificateMismatch},
		{"CarrierFailureError", (*transport.CarrierFailureError)(nil), &transport.CarrierFailureError{Reason: "r"}, transport.ErrCarrierFailure},
		{"ServerUnverifiedError", (*transport.ServerUnverifiedError)(nil), &transport.ServerUnverifiedError{Reason: "r"}, transport.ErrServerUnverified},
		{"ProgramRefusedError", (*transport.ProgramRefusedError)(nil), &transport.ProgramRefusedError{Reason: "r"}, transport.ErrProgramRefused},
		{"RequestDeniedError", (*transport.RequestDeniedError)(nil), &transport.RequestDeniedError{Reason: "r"}, transport.ErrRequestDenied},
		{"OutsideViewError", (*transport.OutsideViewError)(nil), &transport.OutsideViewError{Reason: "r"}, transport.ErrOutsideView},
		{"MembershipUnavailableError", (*transport.MembershipUnavailableError)(nil), &transport.MembershipUnavailableError{Reason: "r"}, transport.ErrMembershipUnavailable},
		{"InvalidServingPolicyError", (*transport.InvalidServingPolicyError)(nil), &transport.InvalidServingPolicyError{Reason: "r"}, transport.ErrInvalidServingPolicy},
		{"ServingFunctionFailedError", (*transport.ServingFunctionFailedError)(nil), &transport.ServingFunctionFailedError{Reason: "r"}, transport.ErrServingFunctionFailed},
		{"NameRefusedError", (*transport.NameRefusedError)(nil), &transport.NameRefusedError{Reason: "r"}, transport.ErrNameRefused},
		{"VerdictRejectedError", (*transport.VerdictRejectedError)(nil), &transport.VerdictRejectedError{Reason: "r"}, transport.ErrVerdictRejected},
		{"PushHookRefusedError", (*transport.PushHookRefusedError)(nil), &transport.PushHookRefusedError{Reason: "r"}, transport.ErrPushHookRefused},
		{"NonceBadError", (*transport.NonceBadError)(nil), &transport.NonceBadError{Reason: "r"}, transport.ErrNonceBad},
		{"PushRejectedError", (*transport.PushRejectedError)(nil), &transport.PushRejectedError{Reason: "r"}, transport.ErrPushRejected},
		{"StaticFallbackError", (*transport.StaticFallbackError)(nil), &transport.StaticFallbackError{}, transport.ErrStaticFallbackSelected},
		{"CapabilityMissingError", (*transport.CapabilityMissingError)(nil), &transport.CapabilityMissingError{Reason: "r"}, transport.ErrCapabilityMissing},
		{"ExpectationMismatchError", (*transport.ExpectationMismatchError)(nil), &transport.ExpectationMismatchError{Reason: "r"}, transport.ErrExpectationMismatch},
		{"InvalidClientRequestError", (*transport.InvalidClientRequestError)(nil), &transport.InvalidClientRequestError{Reason: "r"}, transport.ErrInvalidClientRequest},
		{"ShallowUpdateRefusedError", (*transport.ShallowUpdateRefusedError)(nil), &transport.ShallowUpdateRefusedError{Reason: "r"}, transport.ErrShallowUpdateRefused},
		{"FetchIncompleteError", (*transport.FetchIncompleteError)(nil), &transport.FetchIncompleteError{Reason: "r"}, transport.ErrFetchIncomplete},
		{"ShallowRemoteRefusedError", (*transport.ShallowRemoteRefusedError)(nil), &transport.ShallowRemoteRefusedError{Reason: "r"}, transport.ErrShallowRemoteRefused},
		{"HelperFallbackError", (*transport.HelperFallbackError)(nil), &transport.HelperFallbackError{Helper: "h"}, transport.ErrHelperFallbackSelected},
	}

	for _, tc := range cases {
		if got := tc.nilV.Kind(); got != "" {
			t.Fatalf("%s nil Kind() = %q, want empty", tc.name, got)
		}
		if got := tc.valV.Kind(); got != tc.want {
			t.Fatalf("%s value Kind() = %q, want %q", tc.name, got, tc.want)
		}
	}

	cfe := transport.NewCarrierFailureError("http", transport.ConversationStateless, "open", "https://alice:secret@example.com/r.git", "boom", nil)
	if cfe.ConversationKind != transport.ConversationStateless || cfe.Kind() != transport.ErrCarrierFailure {
		t.Fatalf("CarrierFailureError ConversationKind=%v Kind=%v", cfe.ConversationKind, cfe.Kind())
	}
	if strings.Contains(cfe.Destination, "secret") {
		t.Fatalf("CarrierFailureError leaked credentials in Destination: %q", cfe.Destination)
	}
}
