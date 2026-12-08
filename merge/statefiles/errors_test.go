package statefiles_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestErrorSentinelsAndStructuredErrors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-state-outcomes",
		"REQ-merge-state-error-data",
	)

	sentinels := []statefiles.ErrorKind{
		statefiles.ErrNoEntry,
		statefiles.ErrOutsideRoot,
		statefiles.ErrCorrupt,
		statefiles.ErrUnknownOperation,
		statefiles.ErrInvalidOptions,
		statefiles.ErrStorageFailure,
		statefiles.ErrLockHeld,
	}
	for i, a := range sentinels {
		if a.Error() == "" || a.String() != a.Error() {
			t.Fatalf("sentinel %d has unexpected Error()/String() = %q / %q", i, a.Error(), a.String())
		}
		for j, b := range sentinels {
			if i != j && errors.Is(a, b) {
				t.Fatalf("sentinel %v falsely matched %v", a, b)
			}
		}
	}

	// Nil-receiver safety on all structured error types.
	var nilCorrupt *statefiles.CorruptStateError
	if nilCorrupt.Error() != statefiles.ErrCorrupt.Error() {
		t.Fatalf("nil CorruptStateError.Error() = %q", nilCorrupt.Error())
	}
	if nilCorrupt.Kind() != "" || errors.Is(nilCorrupt, statefiles.ErrCorrupt) || nilCorrupt.Unwrap() != nil {
		t.Fatalf("nil CorruptStateError violated nil-receiver contract")
	}

	var nilUnknown *statefiles.UnknownOperationError
	if nilUnknown.Error() != statefiles.ErrUnknownOperation.Error() {
		t.Fatalf("nil UnknownOperationError.Error() = %q", nilUnknown.Error())
	}
	if nilUnknown.Kind() != "" || errors.Is(nilUnknown, statefiles.ErrUnknownOperation) || nilUnknown.Unwrap() != nil {
		t.Fatalf("nil UnknownOperationError violated nil-receiver contract")
	}

	var nilInvalid *statefiles.InvalidOptionsError
	if nilInvalid.Error() != statefiles.ErrInvalidOptions.Error() {
		t.Fatalf("nil InvalidOptionsError.Error() = %q", nilInvalid.Error())
	}
	if nilInvalid.Kind() != "" || errors.Is(nilInvalid, statefiles.ErrInvalidOptions) {
		t.Fatalf("nil InvalidOptionsError violated nil-receiver contract")
	}

	var nilStorage *statefiles.StorageFailureError
	if nilStorage.Error() != statefiles.ErrStorageFailure.Error() {
		t.Fatalf("nil StorageFailureError.Error() = %q", nilStorage.Error())
	}
	if nilStorage.Kind() != "" || errors.Is(nilStorage, statefiles.ErrStorageFailure) || nilStorage.Unwrap() != nil {
		t.Fatalf("nil StorageFailureError violated nil-receiver contract")
	}

	var nilOutside *statefiles.OutsideRootError
	if nilOutside.Error() != statefiles.ErrOutsideRoot.Error() {
		t.Fatalf("nil OutsideRootError.Error() = %q", nilOutside.Error())
	}
	if nilOutside.Kind() != "" || errors.Is(nilOutside, statefiles.ErrOutsideRoot) || nilOutside.Unwrap() != nil {
		t.Fatalf("nil OutsideRootError violated nil-receiver contract")
	}

	rootCause := errors.New("underlying disk failure")
	ce := &statefiles.CorruptStateError{
		Operation: statefiles.KindRebase,
		Path:      "rebase-merge/onto",
		Field:     "oid",
		Offset:    12,
		Reason:    "truncated hex",
		Cause:     rootCause,
	}
	if ce.Kind() != statefiles.ErrCorrupt || !errors.Is(ce, statefiles.ErrCorrupt) || !errors.Is(ce, rootCause) {
		t.Fatalf("CorruptStateError Kind/Is/Unwrap mismatch: %v", ce)
	}
	if !strings.Contains(ce.Error(), "rebase-merge/onto") || !strings.Contains(ce.Error(), "field oid") {
		t.Fatalf("CorruptStateError.Error() = %q", ce.Error())
	}
	for _, variant := range []*statefiles.CorruptStateError{
		{Operation: statefiles.KindMerge, Path: "MERGE_HEAD", Reason: "empty"},
		{Field: "GIT_AUTHOR_NAME", Reason: "missing quote"},
		{Path: "MERGE_MODE"},
		{Reason: "bad"},
		{},
	} {
		if variant.Error() == "" {
			t.Fatalf("empty CorruptStateError.Error() for %+v", variant)
		}
	}

	uo := &statefiles.UnknownOperationError{
		Operation: statefiles.KindRebase,
		Paths:     []string{"rebase-merge/no-reapply-cherry-picks"},
		Feature:   "no-reapply-cherry-picks",
		Reason:    "unsupported option",
		Cause:     rootCause,
	}
	if uo.Kind() != statefiles.ErrUnknownOperation || !errors.Is(uo, statefiles.ErrUnknownOperation) || !errors.Is(uo, rootCause) {
		t.Fatalf("UnknownOperationError Kind/Is/Unwrap mismatch: %v", uo)
	}
	for _, variant := range []*statefiles.UnknownOperationError{
		{Feature: "options.future"},
		{Reason: "unsupported"},
		{},
	} {
		if variant.Error() == "" {
			t.Fatalf("empty UnknownOperationError.Error() for %+v", variant)
		}
	}

	ioErr := &statefiles.InvalidOptionsError{Field: "Format", Reason: "unset"}
	if ioErr.Kind() != statefiles.ErrInvalidOptions || !errors.Is(ioErr, statefiles.ErrInvalidOptions) || !strings.Contains(ioErr.Error(), "Format") {
		t.Fatalf("InvalidOptionsError = %q", ioErr.Error())
	}
	for _, variant := range []*statefiles.InvalidOptionsError{
		{Field: "Tree"},
		{Reason: "invalid"},
		{},
	} {
		if variant.Error() == "" {
			t.Fatalf("empty InvalidOptionsError.Error() for %+v", variant)
		}
	}

	sf := &statefiles.StorageFailureError{Path: "MERGE_HEAD", Op: "read", Cause: rootCause}
	if sf.Kind() != statefiles.ErrStorageFailure || !errors.Is(sf, statefiles.ErrStorageFailure) || !errors.Is(sf, rootCause) {
		t.Fatalf("StorageFailureError Kind/Is/Unwrap mismatch: %v", sf)
	}
	for _, variant := range []*statefiles.StorageFailureError{
		{Path: "MERGE_HEAD", Cause: rootCause},
		{Path: "MERGE_HEAD", Op: "lstat"},
		{Cause: rootCause},
		{},
	} {
		if variant.Error() == "" {
			t.Fatalf("empty StorageFailureError.Error() for %+v", variant)
		}
	}

	ore := &statefiles.OutsideRootError{Path: "../evil", Op: "lstat", Cause: rootCause}
	if ore.Kind() != statefiles.ErrOutsideRoot || !errors.Is(ore, statefiles.ErrOutsideRoot) || !errors.Is(ore, rootCause) {
		t.Fatalf("OutsideRootError Kind/Is/Unwrap mismatch: %v", ore)
	}
	for _, variant := range []*statefiles.OutsideRootError{
		{Path: "../evil", Cause: rootCause},
		{Path: "../evil", Op: "lstat"},
		{Path: "../evil"},
		{},
	} {
		if variant.Error() == "" {
			t.Fatalf("empty OutsideRootError.Error() for %+v", variant)
		}
	}

	var nilLock *statefiles.LockHeldError
	if nilLock.Kind() != "" || nilLock.Error() != statefiles.ErrLockHeld.Error() || errors.Is(nilLock, statefiles.ErrLockHeld) || nilLock.Unwrap() != nil {
		t.Fatalf("nil LockHeldError violated nil-receiver contract")
	}
	lhe := &statefiles.LockHeldError{Path: "rebase-merge/git-rebase-todo.lock", Cause: rootCause}
	if lhe.Kind() != statefiles.ErrLockHeld || !errors.Is(lhe, statefiles.ErrLockHeld) || !errors.Is(lhe, rootCause) || !strings.Contains(lhe.Error(), "git-rebase-todo.lock") {
		t.Fatalf("LockHeldError mismatch: %v", lhe)
	}
}

func TestStructuredErrorsRapid(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		op := rapid.SampledFrom([]statefiles.Kind{
			"",
			statefiles.KindMerge,
			statefiles.KindRebase,
			statefiles.KindCherryPick,
			statefiles.KindRevert,
			statefiles.KindAM,
			statefiles.KindBisect,
			statefiles.KindNotesMerge,
		}).Draw(rt, "op")
		path := rapid.StringMatching(`[a-z0-9/_-]{0,24}`).Draw(rt, "path")
		field := rapid.StringMatching(`[a-zA-Z0-9_.-]{0,16}`).Draw(rt, "field")
		offset := rapid.Int64Range(0, 4096).Draw(rt, "offset")
		reason := rapid.StringMatching(`[a-z0-9 ]{0,24}`).Draw(rt, "reason")

		ce := &statefiles.CorruptStateError{
			Operation: op,
			Path:      path,
			Field:     field,
			Offset:    offset,
			Reason:    reason,
		}
		if !errors.Is(ce, statefiles.ErrCorrupt) || errors.Is(ce, statefiles.ErrUnknownOperation) {
			rt.Fatalf("CorruptStateError sentinel mismatch")
		}
		if ce.Error() == "" {
			rt.Fatalf("CorruptStateError produced empty Error()")
		}

		uo := &statefiles.UnknownOperationError{
			Operation: op,
			Paths:     []string{path},
			Feature:   field,
			Reason:    reason,
		}
		if !errors.Is(uo, statefiles.ErrUnknownOperation) || errors.Is(uo, statefiles.ErrCorrupt) {
			rt.Fatalf("UnknownOperationError sentinel mismatch")
		}
		if uo.Error() == "" {
			rt.Fatalf("UnknownOperationError produced empty Error()")
		}
	})
}
