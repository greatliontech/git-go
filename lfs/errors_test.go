package lfs_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestErrorsNilSafetyDistinctnessHostPrivateUnavailableAndRedaction(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-outcomes",
		"REQ-lfs-error-data",
		"REQ-lfs-miss-private",
		"REQ-lfs-transfer-redaction",
		"REQ-lfs-transfer-outcomes",
		"REQ-lfs-transfer-error-data",
	)

	var (
		nilPtr   *lfs.InvalidPointerError
		nilOpt   *lfs.InvalidOptionsError
		nilMiss  *lfs.PayloadMissingError
		nilUnav  *lfs.PayloadUnavailableError
		nilCorr  *lfs.PayloadCorruptError
		nilExt   *lfs.ExtensionUnavailableError
		nilExtPr *lfs.ExtensionProgramFailedError
		nilLim   *lfs.LimitExceededError
		nilHeld  *lfs.LockHeldError
		nilNF    *lfs.LockNotFoundError
		nilEndp  *lfs.EndpointUnavailableError
		nilBat   *lfs.BatchRejectedError
		nilAgt   *lfs.AgentFailedError
		nilUnk   *lfs.OutcomeUnknownError
	)

	if nilPtr.Error() == "" || nilPtr.GoString() != "(*lfs.InvalidPointerError)(nil)" || nilPtr.Is(lfs.ErrInvalidPointer) || nilPtr.Unwrap() != nil {
		t.Fatalf("nil InvalidPointerError failed nil safety: %q", nilPtr.GoString())
	}
	if nilOpt.Error() == "" || nilOpt.GoString() != "(*lfs.InvalidOptionsError)(nil)" || nilOpt.Is(lfs.ErrInvalidOptions) || nilOpt.Unwrap() != nil {
		t.Fatalf("nil InvalidOptionsError failed nil safety: %q", nilOpt.GoString())
	}
	unav, privReason := nilMiss.HostPrivateUnavailable()
	if nilMiss.Error() == "" || nilMiss.GoString() != "(*lfs.PayloadMissingError)(nil)" || nilMiss.Is(lfs.ErrPayloadMissing) || nilMiss.Unwrap() != nil || unav || privReason != "" {
		t.Fatalf("nil PayloadMissingError failed nil safety: %q", nilMiss.GoString())
	}
	if nilUnav.Error() == "" || nilUnav.GoString() != "(*lfs.PayloadUnavailableError)(nil)" || nilUnav.Is(lfs.ErrPayloadUnavailable) || nilUnav.Unwrap() != nil {
		t.Fatalf("nil PayloadUnavailableError failed nil safety: %q", nilUnav.GoString())
	}
	if nilCorr.Error() == "" || nilCorr.GoString() != "(*lfs.PayloadCorruptError)(nil)" || nilCorr.Is(lfs.ErrPayloadCorrupt) || nilCorr.Unwrap() != nil {
		t.Fatalf("nil PayloadCorruptError failed nil safety: %q", nilCorr.GoString())
	}
	if nilExt.Error() == "" || nilExt.GoString() != "(*lfs.ExtensionUnavailableError)(nil)" || nilExt.Is(lfs.ErrExtensionUnavailable) {
		t.Fatalf("nil ExtensionUnavailableError failed nil safety: %q", nilExt.GoString())
	}
	if nilExtPr.Error() == "" || nilExtPr.GoString() != "(*lfs.ExtensionProgramFailedError)(nil)" || nilExtPr.Is(lfs.ErrExtensionFailed) || nilExtPr.Unwrap() != nil {
		t.Fatalf("nil ExtensionProgramFailedError failed nil safety: %q", nilExtPr.GoString())
	}
	if nilLim.Error() == "" || nilLim.GoString() != "(*lfs.LimitExceededError)(nil)" || nilLim.Is(lfs.ErrLimitExceeded) || nilLim.Unwrap() != nil {
		t.Fatalf("nil LimitExceededError failed nil safety: %q", nilLim.GoString())
	}
	if nilHeld.Error() == "" || nilHeld.GoString() != "(*lfs.LockHeldError)(nil)" || nilHeld.Is(lfs.ErrLockHeld) {
		t.Fatalf("nil LockHeldError failed nil safety: %q", nilHeld.GoString())
	}
	if nilNF.Error() == "" || nilNF.GoString() != "(*lfs.LockNotFoundError)(nil)" || nilNF.Is(lfs.ErrLockNotFound) {
		t.Fatalf("nil LockNotFoundError failed nil safety: %q", nilNF.GoString())
	}
	if nilEndp.Error() == "" || nilEndp.GoString() != "(*lfs.EndpointUnavailableError)(nil)" || nilEndp.Is(lfs.ErrEndpointUnavailable) || nilEndp.Unwrap() != nil {
		t.Fatalf("nil EndpointUnavailableError failed nil safety: %q", nilEndp.GoString())
	}
	if nilBat.Error() == "" || nilBat.GoString() != "(*lfs.BatchRejectedError)(nil)" || nilBat.Is(lfs.ErrBatchRejected) || nilBat.Unwrap() != nil {
		t.Fatalf("nil BatchRejectedError failed nil safety: %q", nilBat.GoString())
	}
	if nilAgt.Error() == "" || nilAgt.GoString() != "(*lfs.AgentFailedError)(nil)" || nilAgt.Is(lfs.ErrAgentFailed) || nilAgt.Unwrap() != nil {
		t.Fatalf("nil AgentFailedError failed nil safety: %q", nilAgt.GoString())
	}
	if nilUnk.Error() == "" || nilUnk.GoString() != "(*lfs.OutcomeUnknownError)(nil)" || nilUnk.Is(lfs.ErrOutcomeUnknown) || nilUnk.Unwrap() != nil {
		t.Fatalf("nil OutcomeUnknownError failed nil safety: %q", nilUnk.GoString())
	}

	// Host-private unavailability must be indistinguishable from physical absence in client-facing text (`REQ-lfs-miss-private`).
	pair := lfs.PayloadPair{OID: lfs.EmptyPayloadOID(), Size: 42}
	physMiss := &lfs.PayloadMissingError{
		Op:   "download",
		Repo: lfs.NewRepositoryID("repo-1"),
		Pair: pair,
		Path: "assets/data.bin",
	}
	unavMiss := lfs.NewUnavailableAsMissingError("download", lfs.NewRepositoryID("repo-1"), pair, "assets/data.bin", "held only by repo-2")
	if physMiss.Error() != unavMiss.Error() || fmt.Sprintf("%#v", physMiss) != fmt.Sprintf("%#v", unavMiss) {
		t.Fatalf("client-visible text differed: physical=%q vs unavailable=%q", physMiss.Error(), unavMiss.Error())
	}
	if errors.Is(unavMiss, lfs.ErrPayloadUnavailable) || !errors.Is(unavMiss, lfs.ErrPayloadMissing) {
		t.Fatalf("unavailable-as-missing must match ErrPayloadMissing and never ErrPayloadUnavailable")
	}
	isUnav, gotReason := unavMiss.HostPrivateUnavailable()
	if !isUnav || gotReason != "held only by repo-2" {
		t.Fatalf("expected HostPrivateUnavailable=(true, 'held only by repo-2'), got (%v, %q)", isUnav, gotReason)
	}

	// Redaction of inline URL secrets, bearer headers, and query tokens (`REQ-lfs-transfer-redaction`).
	secret := "super-secret-token-999"
	batErr := &lfs.BatchRejectedError{
		Op:         "batch",
		Phase:      "discover",
		Endpoint:   "https://alice:" + secret + "@lfs.example.com/repo.git/info/lfs?token=" + secret,
		Pair:       pair,
		LockID:     lfs.NewLockID("lk-1"),
		StatusCode: 403,
		Message:    "Authorization: Bearer " + secret + " rejected at https://user:" + secret + "%zz@cdn.example.com/obj",
		Body:       "token=" + secret,
		DocURL:     "https://docs:" + secret + "@example.com/help?sig=" + secret,
	}
	formatted := batErr.Error() + " | " + fmt.Sprintf("%#v", batErr)
	if strings.Contains(formatted, secret) {
		t.Fatalf("secret leaked in BatchRejectedError: %s", formatted)
	}
	if !errors.Is(batErr, lfs.ErrBatchRejected) {
		t.Fatalf("expected ErrBatchRejected")
	}

	var nilOut *lfs.OutsideRootError
	var nilProg *lfs.ProgramRefusedError
	var nilDen *lfs.RequestDeniedError
	var nilSrv *lfs.ServingFunctionFailedError
	if nilOut.Error() != lfs.ErrOutsideRoot.Error() || nilOut.Is(lfs.ErrOutsideRoot) || nilOut.Kind() != "" ||
		nilPtr.Kind() != "" || nilOpt.Kind() != "" || nilMiss.Kind() != "" || nilUnav.Kind() != "" ||
		nilCorr.Kind() != "" || nilExt.Kind() != "" || nilExtPr.Kind() != "" || nilLim.Kind() != "" ||
		nilHeld.Kind() != "" || nilNF.Kind() != "" || nilEndp.Kind() != "" || nilBat.Kind() != "" ||
		nilAgt.Kind() != "" || nilUnk.Kind() != "" || nilProg.Kind() != "" || nilDen.Kind() != "" || nilSrv.Kind() != "" {
		t.Fatalf("unexpected nil error Kind() or OutsideRootError behavior")
	}
	if (&lfs.InvalidPointerError{}).Kind() != lfs.ErrInvalidPointer ||
		(&lfs.InvalidOptionsError{}).Kind() != lfs.ErrInvalidOptions ||
		(&lfs.PayloadMissingError{}).Kind() != lfs.ErrPayloadMissing ||
		(&lfs.PayloadUnavailableError{}).Kind() != lfs.ErrPayloadUnavailable ||
		(&lfs.PayloadCorruptError{}).Kind() != lfs.ErrPayloadCorrupt ||
		(&lfs.ExtensionUnavailableError{}).Kind() != lfs.ErrExtensionUnavailable ||
		(&lfs.ExtensionProgramFailedError{}).Kind() != lfs.ErrExtensionFailed ||
		(&lfs.LimitExceededError{}).Kind() != lfs.ErrLimitExceeded ||
		(&lfs.LockHeldError{}).Kind() != lfs.ErrLockHeld ||
		(&lfs.LockNotFoundError{}).Kind() != lfs.ErrLockNotFound ||
		(&lfs.EndpointUnavailableError{}).Kind() != lfs.ErrEndpointUnavailable ||
		(&lfs.BatchRejectedError{}).Kind() != lfs.ErrBatchRejected ||
		(&lfs.AgentFailedError{}).Kind() != lfs.ErrAgentFailed ||
		(&lfs.OutcomeUnknownError{}).Kind() != lfs.ErrOutcomeUnknown ||
		(&lfs.OutsideRootError{}).Kind() != lfs.ErrOutsideRoot ||
		(&lfs.ProgramRefusedError{}).Kind() != lfs.ErrProgramRefused ||
		(&lfs.RequestDeniedError{}).Kind() != lfs.ErrRequestDenied ||
		(&lfs.ServingFunctionFailedError{}).Kind() != lfs.ErrServingFunctionFailed {
		t.Fatalf("non-nil error Kind() mismatch")
	}
	outErr := &lfs.OutsideRootError{Op: "lock-path", Path: "../secret", Reason: "Authorization: Bearer tok999"}
	if !errors.Is(outErr, lfs.ErrOutsideRoot) || strings.Contains(outErr.Error(), "tok999") || strings.Contains(outErr.GoString(), "tok999") {
		t.Fatalf("OutsideRootError redaction or Is mismatch: %v", outErr)
	}

	// Typed identity wrappers.
	repoID := lfs.NewRepositoryID("r1")
	prinID := lfs.NewPrincipalID("u1")
	lockID := lfs.NewLockID("l1")
	leaseID := lfs.NewRetentionLeaseID("lease-1")
	if repoID.IsZero() || repoID.String() != "r1" ||
		prinID.IsZero() || prinID.String() != "u1" ||
		lockID.IsZero() || lockID.String() != "l1" ||
		leaseID.IsZero() || leaseID.String() != "lease-1" {
		t.Fatalf("unexpected identity wrapper state")
	}
}
