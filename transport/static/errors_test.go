package static_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport/static"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestErrorSentinelsNilGuardsAndUnwrapping(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-info-refs-invalid",
		"REQ-repository-directory-info-refs-check",
		"REQ-static-transport-transfer-outcomes",
		"REQ-static-transport-error-data",
	)

	sentinels := []error{
		static.ErrInvalidOptions,
		static.ErrNoEntry,
		static.ErrOutsideRoot,
		static.ErrCorrupt,
		static.ErrCapabilityMissing,
		static.ErrExpectationMismatch,
		static.ErrPushRejected,
		static.ErrFetchIncomplete,
		static.ErrCarrierFailure,
	}
	for i, a := range sentinels {
		if a.Error() == "" {
			t.Fatalf("sentinel %d has empty Error()", i)
		}
		for j, b := range sentinels {
			if i != j && errors.Is(a, b) {
				t.Fatalf("sentinel %v falsely matched %v", a, b)
			}
		}
	}

	// Nil-receiver safety across all pointer error structs.
	var (
		nilOpt   *static.InvalidOptionsError
		nilNoEnt *static.NoEntryError
		nilOut   *static.OutsideRootError
		nilCap   *static.CapabilityMissingError
		nilExp   *static.ExpectationMismatchError
		nilRej   *static.PushRejectedError
		nilCar   *static.CarrierFailureError
		nilCor   *static.CorruptError
		nilMiss  *static.MissingTargetError
		nilInc   *static.FetchIncompleteError
	)
	if nilOpt.Error() == "" || nilOpt.Kind() != "" || errors.Is(nilOpt, static.ErrInvalidOptions) {
		t.Fatal("typed-nil *InvalidOptionsError misbehaved")
	}
	if nilNoEnt.Error() == "" || nilNoEnt.Kind() != "" || errors.Is(nilNoEnt, static.ErrNoEntry) || nilNoEnt.Unwrap() != nil {
		t.Fatal("typed-nil *NoEntryError misbehaved")
	}
	if nilOut.Error() == "" || nilOut.Kind() != "" || errors.Is(nilOut, static.ErrOutsideRoot) {
		t.Fatal("typed-nil *OutsideRootError misbehaved")
	}
	if nilCap.Error() == "" || nilCap.Kind() != "" || errors.Is(nilCap, static.ErrCapabilityMissing) {
		t.Fatal("typed-nil *CapabilityMissingError misbehaved")
	}
	if nilExp.Error() == "" || nilExp.Kind() != "" || errors.Is(nilExp, static.ErrExpectationMismatch) {
		t.Fatal("typed-nil *ExpectationMismatchError misbehaved")
	}
	if nilRej.Error() == "" || nilRej.Kind() != "" || errors.Is(nilRej, static.ErrPushRejected) || nilRej.Unwrap() != nil {
		t.Fatal("typed-nil *PushRejectedError misbehaved")
	}
	if nilCar.Error() == "" || nilCar.Kind() != "" || errors.Is(nilCar, static.ErrCarrierFailure) || nilCar.Unwrap() != nil || nilCar.IsBoundExhausted() {
		t.Fatal("typed-nil *CarrierFailureError misbehaved")
	}
	if nilCor.Error() == "" || nilCor.Kind() != "" || errors.Is(nilCor, static.ErrCorrupt) || nilCor.Unwrap() != nil {
		t.Fatal("typed-nil *CorruptError misbehaved")
	}
	if nilMiss.Error() == "" || errors.Is(nilMiss, object.ErrNotFound) || nilMiss.Unwrap() != nil {
		t.Fatal("typed-nil *MissingTargetError misbehaved")
	}
	if nilInc.Error() == "" || nilInc.Kind() != "" || errors.Is(nilInc, static.ErrFetchIncomplete) {
		t.Fatal("typed-nil *FetchIncompleteError misbehaved")
	}

	// Non-nil structured errors & secret redaction.
	rootCause := errors.New("io reset")
	optErr := &static.InvalidOptionsError{Field: "Bounds.MaxBytes", Value: "-1", Reason: "negative"}
	if !errors.Is(optErr, static.ErrInvalidOptions) || !strings.Contains(optErr.Error(), "Bounds.MaxBytes (-1)") {
		t.Fatalf("unexpected InvalidOptionsError: %v", optErr)
	}
	optEmptyVal := &static.InvalidOptionsError{Field: "Bounds.MaxBytes", Reason: "negative"}
	if optEmptyVal.Error() != "invalid static option Bounds.MaxBytes: negative" {
		t.Fatalf("unexpected InvalidOptionsError with empty Value: %q", optEmptyVal.Error())
	}

	noEntErr := &static.NoEntryError{Path: "HEAD", Cause: rootCause}
	if !errors.Is(noEntErr, static.ErrNoEntry) || !errors.Is(noEntErr, rootCause) {
		t.Fatalf("unexpected NoEntryError: %v", noEntErr)
	}

	outErr := &static.OutsideRootError{Path: "../outside", Reason: "parent traversal"}
	if !errors.Is(outErr, static.ErrOutsideRoot) || !strings.Contains(outErr.Error(), "../outside") {
		t.Fatalf("unexpected OutsideRootError: %v", outErr)
	}

	capErr := &static.CapabilityMissingError{Operation: "fetch", Feature: "shallow", Reason: "static transport does not negotiate shallow cuts"}
	if !errors.Is(capErr, static.ErrCapabilityMissing) || !strings.Contains(capErr.Error(), "shallow") {
		t.Fatalf("unexpected CapabilityMissingError: %v", capErr)
	}

	refName := reference.MustNewName("refs/heads/main")
	expErr := &static.ExpectationMismatchError{Ref: refName, Reason: "changed under lock"}
	if !errors.Is(expErr, static.ErrExpectationMismatch) || !strings.Contains(expErr.Error(), "refs/heads/main") {
		t.Fatalf("unexpected ExpectationMismatchError: %v", expErr)
	}

	rejErr := &static.PushRejectedError{
		Outcomes: []static.PushRefOutcome{{RemoteRef: refName, Status: static.PushRefRejected, Reason: "non-fast-forward"}},
		Reason:   "non-fast-forward",
		Cause:    rootCause,
	}
	if !errors.Is(rejErr, static.ErrPushRejected) || !errors.Is(rejErr, rootCause) || static.PushRefRejected.String() != "rejected" {
		t.Fatalf("unexpected PushRejectedError: %v", rejErr)
	}

	secretCar := &static.CarrierFailureError{
		Operation:     "fetch",
		Phase:         "read",
		Destination:   "https://alice:topsecret@example.com/repo.git",
		Path:          "info/refs",
		HTTPStatus:    410,
		HasHTTPStatus: true,
		Reason:        "failed GET https://alice:topsecret@example.com/repo.git/info/refs",
	}
	for _, formatted := range []string{secretCar.Error(), fmt.Sprintf("%#v", secretCar)} {
		if strings.Contains(formatted, "topsecret") {
			t.Fatalf("secret leaked in CarrierFailureError formatting: %q", formatted)
		}
	}

	carErr := &static.CarrierFailureError{Path: "objects/info/packs", Bound: "MaxResponseBytes", Limit: 100, Observed: 150, Cause: rootCause}
	if !errors.Is(carErr, static.ErrCarrierFailure) || !errors.Is(carErr, rootCause) || !carErr.IsBoundExhausted() {
		t.Fatalf("unexpected CarrierFailureError: %v", carErr)
	}

	corErr := &static.CorruptError{File: "info/refs", Offset: 42, Field: "name", Reason: "duplicate", Cause: rootCause}
	if !errors.Is(corErr, static.ErrCorrupt) || !errors.Is(corErr, rootCause) || !strings.Contains(corErr.Error(), "42") {
		t.Fatalf("unexpected CorruptError: %v", corErr)
	}

	blob := mustTestBlob(t, object.SHA1, "missing target test")
	missProm := &static.MissingTargetError{
		Ref:       refName,
		MissingID: blob.ID(),
		Cause:     &promisor.PromisedError{ID: blob.ID(), Reason: "promised"},
	}
	if !errors.Is(missProm, object.ErrNotFound) || !errors.Is(missProm, object.ErrNotFound) || !errors.Is(missProm, promisor.ErrPromised) {
		t.Fatalf("MissingTargetError with PromisedError = %v, want ErrNotFound + ErrPromised", missProm)
	}

	missNilCause := &static.MissingTargetError{Ref: refName, MissingID: blob.ID()}
	if !errors.Is(missNilCause, object.ErrNotFound) {
		t.Fatalf("MissingTargetError with nil Cause = %v, want ErrNotFound", missNilCause)
	}

	incErr := &static.FetchIncompleteError{
		ID:         blob.ID(),
		Candidates: []static.CandidateFailure{{Path: "objects/aa/bb", Err: corErr}},
	}
	if !errors.Is(incErr, static.ErrFetchIncomplete) || !strings.Contains(incErr.Error(), blob.ID().String()) {
		t.Fatalf("unexpected FetchIncompleteError: %v", incErr)
	}
}
