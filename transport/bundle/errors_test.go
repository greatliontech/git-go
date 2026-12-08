package bundle_test

import (
	"errors"
	"io"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport/bundle"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestBundleErrorSentinelsNilSafetyAndData(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-bundle-error-data",
		"REQ-carrier-outcomes",
	)

	var nilInv *bundle.InvalidBundleError
	if nilInv.Error() != bundle.ErrInvalidBundle.Error() || nilInv.Is(bundle.ErrInvalidBundle) || nilInv.Unwrap() != nil || nilInv.Kind() != "" {
		t.Fatalf("nil InvalidBundleError violated nil safety")
	}

	var nilPre *bundle.PrerequisiteMissingError
	if nilPre.Error() != bundle.ErrPrerequisiteMissing.Error() || nilPre.Is(bundle.ErrPrerequisiteMissing) || nilPre.Kind() != "" {
		t.Fatalf("nil PrerequisiteMissingError violated nil safety")
	}

	var nilCF *bundle.CarrierFailureError
	if nilCF.Error() != bundle.ErrCarrierFailure.Error() || nilCF.Is(bundle.ErrCarrierFailure) || nilCF.Unwrap() != nil || nilCF.IsBoundExhausted() || nilCF.Kind() != "" {
		t.Fatalf("nil CarrierFailureError violated nil safety")
	}

	inv := &bundle.InvalidBundleError{Offset: 17, Field: "capability", Value: "@foo", Reason: "unknown", Cause: io.ErrUnexpectedEOF}
	if inv.Kind() != bundle.ErrInvalidBundle || !errors.Is(inv, bundle.ErrInvalidBundle) || !errors.Is(inv, io.ErrUnexpectedEOF) || inv.Error() == "" {
		t.Fatalf("InvalidBundleError Kind/Is/Unwrap mismatch: %v", inv)
	}
	if (&bundle.InvalidBundleError{Reason: "r"}).Error() == "" || (&bundle.InvalidBundleError{}).Error() != bundle.ErrInvalidBundle.Error() {
		t.Fatalf("InvalidBundleError formatting branches failed")
	}

	id, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	pre := &bundle.PrerequisiteMissingError{MissingIDs: []object.ID{id}, Reason: "missing parent"}
	if pre.Kind() != bundle.ErrPrerequisiteMissing || !errors.Is(pre, bundle.ErrPrerequisiteMissing) || pre.Error() == "" {
		t.Fatalf("PrerequisiteMissingError Kind/Is mismatch: %v", pre)
	}
	if (&bundle.PrerequisiteMissingError{MissingIDs: []object.ID{id}}).Error() == "" || (&bundle.PrerequisiteMissingError{Reason: "r"}).Error() == "" || (&bundle.PrerequisiteMissingError{}).Error() != bundle.ErrPrerequisiteMissing.Error() {
		t.Fatalf("PrerequisiteMissingError formatting branches failed")
	}

	cf := &bundle.CarrierFailureError{Phase: "header", Bound: "MaxLineBytes", Limit: 16, Observed: 17, Offset: 0}
	if cf.Kind() != bundle.ErrCarrierFailure || !errors.Is(cf, bundle.ErrCarrierFailure) || !cf.IsBoundExhausted() || cf.Error() == "" {
		t.Fatalf("CarrierFailureError Kind/bound mismatch: %v", cf)
	}
	if (&bundle.CarrierFailureError{Phase: "push", Reason: "read-only"}).IsBoundExhausted() || (&bundle.CarrierFailureError{Reason: "r"}).Error() == "" || (&bundle.CarrierFailureError{}).Error() != bundle.ErrCarrierFailure.Error() {
		t.Fatalf("CarrierFailureError formatting branches failed")
	}
}
