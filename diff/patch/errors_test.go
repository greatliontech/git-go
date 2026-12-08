package patch

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestPatchErrorsAndKinds(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-outcomes",
		"REQ-patch-kinds",
		"REQ-patch-cleanup",
	)

	rootCause := errors.New("underlying cause")

	invErr := &InvalidPatchOptionsError{
		Option: "AbbrevLen",
		Role:   "abbreviation",
		Value:  "2",
		Reason: "abbreviation length must be in 4..40",
		Cause:  rootCause,
	}
	if invErr.Kind() != ErrInvalidPatchOptions {
		t.Fatalf("Kind = %q, want %q", invErr.Kind(), ErrInvalidPatchOptions)
	}
	if !errors.Is(invErr, ErrInvalidPatchOptions) || !errors.Is(invErr, rootCause) {
		t.Fatalf("InvalidPatchOptionsError should match ErrInvalidPatchOptions and rootCause")
	}
	if errors.Is(invErr, ErrMalformedPatch) || errors.Is(invErr, ErrStorageFailure) {
		t.Fatalf("InvalidPatchOptionsError must be distinguishable from other kinds")
	}
	if !strings.Contains(invErr.Error(), "AbbrevLen") || !strings.Contains(invErr.Error(), "2") {
		t.Fatalf("unexpected Error(): %q", invErr.Error())
	}

	invNoVal := &InvalidPatchOptionsError{
		Role:   "reconstruction",
		Reason: "missing full ID",
	}
	if !strings.Contains(invNoVal.Error(), "reconstruction") {
		t.Fatalf("unexpected Error(): %q", invNoVal.Error())
	}
	if invNoVal.Unwrap() != ErrInvalidPatchOptions {
		t.Fatalf("Unwrap = %v, want ErrInvalidPatchOptions", invNoVal.Unwrap())
	}

	var nilInv *InvalidPatchOptionsError
	if nilInv.Kind() != "" || nilInv.Error() != "<nil>" || nilInv.Unwrap() != nil || nilInv.Is(ErrInvalidPatchOptions) {
		t.Fatalf("nil InvalidPatchOptionsError behavior unexpected: Error=%q Unwrap=%v Is=%v", nilInv.Error(), nilInv.Unwrap(), nilInv.Is(ErrInvalidPatchOptions))
	}

	malErr := &MalformedPatchError{
		Offset:  42,
		Section: "hunk_header",
		Reason:  "invalid hunk range",
		Cause:   rootCause,
	}
	if malErr.Kind() != ErrMalformedPatch {
		t.Fatalf("Kind = %q, want %q", malErr.Kind(), ErrMalformedPatch)
	}
	if !errors.Is(malErr, ErrMalformedPatch) || !errors.Is(malErr, rootCause) {
		t.Fatalf("MalformedPatchError should match ErrMalformedPatch and rootCause")
	}
	if errors.Is(malErr, ErrInvalidPatchOptions) || errors.Is(malErr, ErrStorageFailure) {
		t.Fatalf("MalformedPatchError must be distinguishable from other kinds")
	}
	if !strings.Contains(malErr.Error(), "42") || !strings.Contains(malErr.Error(), "hunk_header") {
		t.Fatalf("unexpected Error(): %q", malErr.Error())
	}

	malNoSec := &MalformedPatchError{
		Offset: 10,
		Reason: "truncated line",
	}
	if !strings.Contains(malNoSec.Error(), "patch") {
		t.Fatalf("unexpected Error(): %q", malNoSec.Error())
	}
	if malNoSec.Unwrap() != ErrMalformedPatch {
		t.Fatalf("Unwrap = %v, want ErrMalformedPatch", malNoSec.Unwrap())
	}

	var nilMal *MalformedPatchError
	if nilMal.Error() != "<nil>" || nilMal.Unwrap() != nil || nilMal.Is(ErrMalformedPatch) {
		t.Fatalf("nil MalformedPatchError behavior unexpected: Error=%q Unwrap=%v Is=%v", nilMal.Error(), nilMal.Unwrap(), nilMal.Is(ErrMalformedPatch))
	}

	storeErr := &StorageFailureError{
		Operation: "cleanup_tempfiles",
		Paths:     []string{"/tmp/git-diff-1", "/tmp/git-diff-2"},
		Reason:    "permission denied",
		Cause:     rootCause,
	}
	if storeErr.Kind() != ErrStorageFailure {
		t.Fatalf("Kind = %q, want %q", storeErr.Kind(), ErrStorageFailure)
	}
	if !errors.Is(storeErr, ErrStorageFailure) || !errors.Is(storeErr, object.ErrStorageFailure) || !errors.Is(storeErr, rootCause) {
		t.Fatalf("StorageFailureError should match ErrStorageFailure, object.ErrStorageFailure, and rootCause")
	}
	if errors.Is(storeErr, ErrInvalidPatchOptions) || errors.Is(storeErr, ErrMalformedPatch) {
		t.Fatalf("StorageFailureError must be distinguishable from other patch kinds")
	}
	if !strings.Contains(storeErr.Error(), "/tmp/git-diff-1") {
		t.Fatalf("unexpected Error(): %q", storeErr.Error())
	}

	storeNoPaths := &StorageFailureError{
		Operation: "cache_store",
		Reason:    "disk full",
	}
	if !strings.Contains(storeNoPaths.Error(), "cache_store") {
		t.Fatalf("unexpected Error(): %q", storeNoPaths.Error())
	}
	if storeNoPaths.Unwrap() != ErrStorageFailure {
		t.Fatalf("Unwrap = %v, want ErrStorageFailure", storeNoPaths.Unwrap())
	}

	var nilStore *StorageFailureError
	if nilStore.Error() != "<nil>" || nilStore.Unwrap() != nil || nilStore.Is(ErrStorageFailure) {
		t.Fatalf("nil StorageFailureError behavior unexpected: Error=%q Unwrap=%v Is=%v", nilStore.Error(), nilStore.Unwrap(), nilStore.Is(ErrStorageFailure))
	}
}

func TestApplyErrorsKindsAndNilReceivers(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-apply-endings",
		"REQ-patch-apply-error-data",
		"REQ-patch-apply-install-stale",
	)

	rootCause := errors.New("apply root cause")

	invApp := &InvalidApplyOptionsError{
		Option: "StripComponents",
		Value:  "-1",
		Reason: "negative",
		Cause:  rootCause,
	}
	if invApp.Kind() != ErrInvalidApplyOptions || !errors.Is(invApp, ErrInvalidApplyOptions) || !errors.Is(invApp, rootCause) {
		t.Fatalf("InvalidApplyOptionsError mismatch: %v", invApp)
	}
	invAppNoCause := &InvalidApplyOptionsError{Option: "MinContext", Reason: "negative"}
	if invAppNoCause.Unwrap() != ErrInvalidApplyOptions || !strings.Contains(invAppNoCause.Error(), "MinContext") {
		t.Fatalf("InvalidApplyOptionsError no-cause mismatch: %v", invAppNoCause)
	}
	var nilInvApp *InvalidApplyOptionsError
	if nilInvApp.Kind() != "" || nilInvApp.Error() != "<nil>" || nilInvApp.Unwrap() != nil || nilInvApp.Is(ErrInvalidApplyOptions) {
		t.Fatalf("nil InvalidApplyOptionsError mismatch")
	}

	emptyErr := &EmptyPatchRefusedError{Reason: "empty stream"}
	if emptyErr.Kind() != ErrEmptyPatchRefused || !errors.Is(emptyErr, ErrEmptyPatchRefused) || emptyErr.Unwrap() != ErrEmptyPatchRefused {
		t.Fatalf("EmptyPatchRefusedError mismatch: %v", emptyErr)
	}
	emptyNoReason := &EmptyPatchRefusedError{}
	if emptyNoReason.Error() != string(ErrEmptyPatchRefused) {
		t.Fatalf("EmptyPatchRefusedError empty reason = %q", emptyNoReason.Error())
	}
	var nilEmpty *EmptyPatchRefusedError
	if nilEmpty.Kind() != "" || nilEmpty.Error() != "<nil>" || nilEmpty.Unwrap() != nil || nilEmpty.Is(ErrEmptyPatchRefused) {
		t.Fatalf("nil EmptyPatchRefusedError mismatch")
	}

	unsafeErr := &UnsafePathError{
		Path:         "../escape.txt",
		PatchOrdinal: 2,
		Mode:         object.ModeRegular,
		Reason:       "escapes root",
		Cause:        rootCause,
	}
	if unsafeErr.Kind() != ErrUnsafePath || !errors.Is(unsafeErr, ErrUnsafePath) || !errors.Is(unsafeErr, rootCause) {
		t.Fatalf("UnsafePathError mismatch: %v", unsafeErr)
	}
	unsafeNoCause := &UnsafePathError{Path: "link/x", PatchOrdinal: 1, Reason: "beyond symlink"}
	if unsafeNoCause.Unwrap() != ErrUnsafePath || !strings.Contains(unsafeNoCause.Error(), "link/x") {
		t.Fatalf("UnsafePathError no-cause mismatch: %v", unsafeNoCause)
	}
	var nilUnsafe *UnsafePathError
	if nilUnsafe.Kind() != "" || nilUnsafe.Error() != "<nil>" || nilUnsafe.Unwrap() != nil || nilUnsafe.Is(ErrUnsafePath) {
		t.Fatalf("nil UnsafePathError mismatch")
	}

	notApp := &NotApplicableError{
		Path:         "f.txt",
		PatchOrdinal: 1,
		HunkOrdinal:  3,
		Condition:    ConditionHunkMismatch,
		Reason:       "context mismatch",
		Cause:        rootCause,
	}
	if notApp.Kind() != ErrPatchNotApplicable || !errors.Is(notApp, ErrPatchNotApplicable) || !errors.Is(notApp, rootCause) {
		t.Fatalf("NotApplicableError mismatch: %v", notApp)
	}
	notAppNoHunk := &NotApplicableError{
		Path:         "f.txt",
		PatchOrdinal: 1,
		Condition:    ConditionTargetExists,
		Reason:       "exists",
	}
	if notAppNoHunk.Unwrap() != ErrPatchNotApplicable || !strings.Contains(notAppNoHunk.Error(), "patch #1") {
		t.Fatalf("NotApplicableError no-hunk mismatch: %v", notAppNoHunk)
	}
	var nilNotApp *NotApplicableError
	if nilNotApp.Kind() != "" || nilNotApp.Error() != "<nil>" || nilNotApp.Unwrap() != nil || nilNotApp.Is(ErrPatchNotApplicable) {
		t.Fatalf("nil NotApplicableError mismatch")
	}

	staleErr := &StaleApplicationReportError{
		ExpectedTreeID: nullObjectID(object.SHA1),
		ActualTreeID:   computeObjectID(object.SHA1, object.KindTree, nil),
		Reason:         "tree changed",
	}
	if staleErr.Kind() != ErrStalePlan || !errors.Is(staleErr, ErrStalePlan) || staleErr.Unwrap() != ErrStalePlan {
		t.Fatalf("StaleApplicationReportError mismatch: %v", staleErr)
	}
	var nilStale *StaleApplicationReportError
	if nilStale.Kind() != "" || nilStale.Error() != "<nil>" || nilStale.Unwrap() != nil || nilStale.Is(ErrStalePlan) {
		t.Fatalf("nil StaleApplicationReportError mismatch")
	}
}

func TestPropertyPatchErrorsAndKinds(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-outcomes",
		"REQ-patch-kinds",
	)

	rapid.Check(t, func(rt *rapid.T) {
		kindIdx := rapid.IntRange(0, 7).Draw(rt, "kindIdx")
		reason := rapid.StringMatching(`[a-z ]{1,20}`).Draw(rt, "reason")
		withCause := rapid.Bool().Draw(rt, "withCause")
		var cause error
		if withCause {
			cause = errors.New("cause")
		}

		switch kindIdx {
		case 0:
			opt := rapid.StringMatching(`[A-Za-z]{1,12}`).Draw(rt, "opt")
			err := &InvalidPatchOptionsError{Option: opt, Reason: reason, Cause: cause}
			if err.Kind() != ErrInvalidPatchOptions {
				rt.Fatalf("Kind = %q, want %q", err.Kind(), ErrInvalidPatchOptions)
			}
			if !errors.Is(err, ErrInvalidPatchOptions) || errors.Is(err, ErrMalformedPatch) || errors.Is(err, ErrStorageFailure) {
				rt.Fatalf("unexpected errors.Is for InvalidPatchOptionsError")
			}
			if withCause && !errors.Is(err, cause) {
				rt.Fatalf("expected errors.Is(err, cause)")
			}
		case 1:
			off := rapid.IntRange(0, 4096).Draw(rt, "off")
			err := &MalformedPatchError{Offset: off, Reason: reason, Cause: cause}
			if err.Kind() != ErrMalformedPatch {
				rt.Fatalf("Kind = %q, want %q", err.Kind(), ErrMalformedPatch)
			}
			if !errors.Is(err, ErrMalformedPatch) || errors.Is(err, ErrInvalidPatchOptions) || errors.Is(err, ErrStorageFailure) {
				rt.Fatalf("unexpected errors.Is for MalformedPatchError")
			}
			if withCause && !errors.Is(err, cause) {
				rt.Fatalf("expected errors.Is(err, cause)")
			}
		case 2:
			op := rapid.StringMatching(`[a-z_]{1,12}`).Draw(rt, "op")
			err := &StorageFailureError{Operation: op, Reason: reason, Cause: cause}
			if err.Kind() != ErrStorageFailure {
				rt.Fatalf("Kind = %q, want %q", err.Kind(), ErrStorageFailure)
			}
			if !errors.Is(err, ErrStorageFailure) || !errors.Is(err, object.ErrStorageFailure) || errors.Is(err, ErrInvalidPatchOptions) || errors.Is(err, ErrMalformedPatch) {
				rt.Fatalf("unexpected errors.Is for StorageFailureError")
			}
			if withCause && !errors.Is(err, cause) {
				rt.Fatalf("expected errors.Is(err, cause)")
			}
		case 3:
			opt := rapid.StringMatching(`[A-Za-z]{1,12}`).Draw(rt, "opt")
			err := &InvalidApplyOptionsError{Option: opt, Reason: reason, Cause: cause}
			if err.Kind() != ErrInvalidApplyOptions || !errors.Is(err, ErrInvalidApplyOptions) || errors.Is(err, ErrInvalidPatchOptions) {
				rt.Fatalf("unexpected errors.Is for InvalidApplyOptionsError")
			}
			if withCause && !errors.Is(err, cause) {
				rt.Fatalf("expected errors.Is(err, cause)")
			}
		case 4:
			err := &EmptyPatchRefusedError{Reason: reason}
			if err.Kind() != ErrEmptyPatchRefused || !errors.Is(err, ErrEmptyPatchRefused) || errors.Is(err, ErrPatchNotApplicable) {
				rt.Fatalf("unexpected errors.Is for EmptyPatchRefusedError")
			}
		case 5:
			err := &UnsafePathError{Path: "../p", PatchOrdinal: 1, Reason: reason, Cause: cause}
			if err.Kind() != ErrUnsafePath || !errors.Is(err, ErrUnsafePath) || errors.Is(err, ErrPatchNotApplicable) {
				rt.Fatalf("unexpected errors.Is for UnsafePathError")
			}
			if withCause && !errors.Is(err, cause) {
				rt.Fatalf("expected errors.Is(err, cause)")
			}
		case 6:
			err := &NotApplicableError{Path: "f", PatchOrdinal: 1, Condition: ConditionHunkMismatch, Reason: reason, Cause: cause}
			if err.Kind() != ErrPatchNotApplicable || !errors.Is(err, ErrPatchNotApplicable) || errors.Is(err, ErrUnsafePath) {
				rt.Fatalf("unexpected errors.Is for NotApplicableError")
			}
			if withCause && !errors.Is(err, cause) {
				rt.Fatalf("expected errors.Is(err, cause)")
			}
		case 7:
			err := &StaleApplicationReportError{ExpectedTreeID: nullObjectID(object.SHA1), Reason: reason}
			if err.Kind() != ErrStalePlan || !errors.Is(err, ErrStalePlan) || errors.Is(err, ErrPatchNotApplicable) {
				rt.Fatalf("unexpected errors.Is for StaleApplicationReportError")
			}
		}
	})
}
