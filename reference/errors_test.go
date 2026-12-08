package reference_test

import (
	"errors"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"slices"
	"strings"
	"testing"
)

func TestErrorKindsDistinguishable(t *testing.T) {
	t.Parallel()

	refKinds := []error{
		reference.ErrInvalidName,
		reference.ErrUnresolvable,
		reference.ErrNotExist,
		reference.ErrAlreadyExists,
		reference.ErrWrongOldValue,
		reference.ErrInvalidNewValue,
		reference.ErrExpectedSymbolic,
		reference.ErrDuplicateUpdate,
		reference.ErrNameConflict,
		reference.ErrCaseConflict,
		reference.ErrLockHeld,
		reference.ErrMigrationRefused,
		reference.ErrHookRefused,
		reference.ErrCorrupt,
		reference.ErrOutcomeUnknown,
		reference.ErrStorageFailure,
		reference.ErrCapabilityUnavailable,
	}
	objKinds := []error{
		object.ErrCapabilityUnavailable,
		object.ErrCallbackFailed,
		object.ErrOutcomeUnknown,
		object.ErrInvalidKind,
		object.ErrInvalidID,
		object.ErrFormatMismatch,
		object.ErrInvalidLookupArgument,
		object.ErrInvalidPrefix,
		object.ErrNotFound,
		object.ErrAmbiguousPrefix,
		object.ErrLengthOutOfRange,
		object.ErrLengthMismatch,
		object.ErrInvalidContentRead,
		object.ErrCollisionDetected,
		object.ErrUnexpectedObjectType,
		object.ErrMalformedObject,
		object.ErrMissingField,
		object.ErrDuplicateField,
		object.ErrTimeOutOfRange,
		object.ErrCorrupt,
		object.ErrStorageFailure,
		object.ErrStale,
		object.ErrSizeOutOfRange,
		object.ErrInvalidObject,
		object.ErrIDCollision,
		object.ErrLockHeld,
	}

	for i, a := range refKinds {
		for j, b := range refKinds {
			if i != j && errors.Is(a, b) {
				t.Fatalf("ref kind %v unexpectedly matches %v", a, b)
			}
		}
		for _, ok := range objKinds {
			if errors.Is(a, ok) {
				t.Fatalf("ref kind %v unexpectedly matches object kind %v", a, ok)
			}
		}
	}
	if !errors.Is(reference.ErrCycle, reference.ErrUnresolvable) {
		t.Fatal("ErrCycle must be ErrUnresolvable")
	}

	priorCause := errors.New("disk full")
	cleanCause := errors.New("unlink eacces")
	sfBoth := &reference.StorageFailureError{
		Path:       "packed-refs",
		Op:         "write",
		Err:        priorCause,
		PriorErr:   priorCause,
		CleanupErr: cleanCause,
	}
	if got := sfBoth.Error(); !strings.Contains(got, "disk full") || !strings.Contains(got, "unlink eacces") {
		t.Fatalf("StorageFailureError.Error() = %q, want both prior and cleanup causes", got)
	}
	if unwrapped := sfBoth.Unwrap(); !slices.Equal(unwrapped, []error{priorCause, cleanCause}) {
		t.Fatalf("StorageFailureError.Unwrap() = %v, want [%v, %v] without duplicate", unwrapped, priorCause, cleanCause)
	}

	sfCleanOnly := &reference.StorageFailureError{
		Path:       "packed-refs.lock",
		Op:         "cleanup-unlink",
		CleanupErr: cleanCause,
	}
	if got := sfCleanOnly.Error(); !strings.Contains(got, "cleanup-unlink") || !strings.Contains(got, "packed-refs.lock") || !strings.Contains(got, "unlink eacces") {
		t.Fatalf("cleanup-only StorageFailureError.Error() = %q, missing Op/Path/CleanupErr", got)
	}
}

func TestRemapBatchError(t *testing.T) {
	t.Parallel()
	id1 := mustID(t, object.SHA1, '1')
	nameA := reference.MustNewName("refs/heads/a")
	nameAB := reference.MustNewName("refs/heads/a/b")
	nameHead := reference.MustNewName("HEAD")
	origUp := reference.Update{Name: reference.MustNewName("refs/heads/sub"), New: reference.SetDirect(id1)}
	wantUp := reference.Update{Name: reference.MustNewName("refs/heads/mapped"), New: reference.SetDirect(id1)}

	mapIdx := func(i int) int { return i + 10 }
	mapUpdate := func(mapped int, cur *reference.Update) *reference.Update {
		if mapped == 12 || mapped == 13 {
			return reference.CloneUpdatePtr(wantUp)
		}
		return cur
	}

	if got := reference.RemapBatchError(nil, mapIdx, mapUpdate); got != nil {
		t.Fatalf("RemapBatchError(nil) = %v, want nil", got)
	}
	sentinel := errors.New("plain")
	if got := reference.RemapBatchError(sentinel, mapIdx, mapUpdate); got != sentinel {
		t.Fatalf("RemapBatchError(plain) = %v, want sentinel", got)
	}

	cases := []struct {
		name  string
		in    error
		check func(t *testing.T, orig, got error)
	}{
		{
			name: "InvalidName",
			in:   &reference.InvalidNameError{Name: "bad", Reason: "r", Update: &origUp, Index: 2},
			check: func(t *testing.T, orig, got error) {
				e := got.(*reference.InvalidNameError)
				if orig.(*reference.InvalidNameError).Index != 2 || e.Index != 12 || e.Update.Name != wantUp.Name || e.Name != "bad" {
					t.Fatalf("unexpected remap: %+v", e)
				}
			},
		},
		{
			name: "Unresolvable",
			in:   &reference.UnresolvableError{Start: nameHead, IsCycle: true, Update: &origUp, Index: 2},
			check: func(t *testing.T, orig, got error) {
				e := got.(*reference.UnresolvableError)
				if orig.(*reference.UnresolvableError).Index != 2 || e.Index != 12 || e.Update.Name != wantUp.Name || !e.IsCycle {
					t.Fatalf("unexpected remap: %+v", e)
				}
			},
		},
		{
			name: "NotExist",
			in:   &reference.NotExistError{Name: nameA, Update: &origUp, Index: 2},
			check: func(t *testing.T, orig, got error) {
				e := got.(*reference.NotExistError)
				if orig.(*reference.NotExistError).Index != 2 || e.Index != 12 || e.Update.Name != wantUp.Name {
					t.Fatalf("unexpected remap: %+v", e)
				}
			},
		},
		{
			name: "AlreadyExists",
			in:   &reference.AlreadyExistsError{Name: nameA, Update: &origUp, Index: 2},
			check: func(t *testing.T, orig, got error) {
				e := got.(*reference.AlreadyExistsError)
				if orig.(*reference.AlreadyExistsError).Index != 2 || e.Index != 12 || e.Update.Name != wantUp.Name {
					t.Fatalf("unexpected remap: %+v", e)
				}
			},
		},
		{
			name: "WrongOldValue",
			in:   &reference.WrongOldValueError{Name: nameA, Update: &origUp, Index: 2},
			check: func(t *testing.T, orig, got error) {
				e := got.(*reference.WrongOldValueError)
				if orig.(*reference.WrongOldValueError).Index != 2 || e.Index != 12 || e.Update.Name != wantUp.Name {
					t.Fatalf("unexpected remap: %+v", e)
				}
			},
		},
		{
			name: "ExpectedSymbolic",
			in:   &reference.ExpectedSymbolicError{Name: nameA, Update: &origUp, Index: 2},
			check: func(t *testing.T, orig, got error) {
				e := got.(*reference.ExpectedSymbolicError)
				if orig.(*reference.ExpectedSymbolicError).Index != 2 || e.Index != 12 || e.Update.Name != wantUp.Name {
					t.Fatalf("unexpected remap: %+v", e)
				}
			},
		},
		{
			name: "InvalidNewValue",
			in:   &reference.InvalidNewValueError{Name: nameA, Reason: "r", Update: &origUp, Index: 2},
			check: func(t *testing.T, orig, got error) {
				e := got.(*reference.InvalidNewValueError)
				if orig.(*reference.InvalidNewValueError).Index != 2 || e.Index != 12 || e.Update.Name != wantUp.Name {
					t.Fatalf("unexpected remap: %+v", e)
				}
			},
		},
		{
			name: "DuplicateUpdate",
			in:   &reference.DuplicateUpdateError{Target: nameA, FirstIndex: 1, SecondIndex: 3, Update: &origUp},
			check: func(t *testing.T, orig, got error) {
				e := got.(*reference.DuplicateUpdateError)
				o := orig.(*reference.DuplicateUpdateError)
				if o.FirstIndex != 1 || o.SecondIndex != 3 || e.FirstIndex != 11 || e.SecondIndex != 13 || e.Update.Name != wantUp.Name {
					t.Fatalf("unexpected remap: %+v", e)
				}
			},
		},
		{
			name: "NameConflict",
			in:   &reference.NameConflictError{Name: nameA, Conflicting: nameAB, Update: &origUp, Index: 2},
			check: func(t *testing.T, orig, got error) {
				e := got.(*reference.NameConflictError)
				if orig.(*reference.NameConflictError).Index != 2 || e.Index != 12 || e.Update.Name != wantUp.Name {
					t.Fatalf("unexpected remap: %+v", e)
				}
			},
		},
		{
			name: "CaseConflict",
			in:   &reference.CaseConflictError{Name: reference.MustNewName("refs/heads/A"), Conflicting: nameA, Update: &origUp, Index: 2},
			check: func(t *testing.T, orig, got error) {
				e := got.(*reference.CaseConflictError)
				if orig.(*reference.CaseConflictError).Index != 2 || e.Index != 12 || e.Update.Name != wantUp.Name {
					t.Fatalf("unexpected remap: %+v", e)
				}
			},
		},
		{
			name: "LockHeld",
			in:   &reference.LockHeldError{Resource: "r", Name: nameA, Update: &origUp, Index: 2},
			check: func(t *testing.T, orig, got error) {
				e := got.(*reference.LockHeldError)
				if orig.(*reference.LockHeldError).Index != 2 || e.Index != 12 || e.Update.Name != wantUp.Name {
					t.Fatalf("unexpected remap: %+v", e)
				}
			},
		},
		{
			name: "BatchOutcomeUnknown",
			in:   &reference.BatchOutcomeUnknownError{Update: &origUp, Index: 2},
			check: func(t *testing.T, orig, got error) {
				e := got.(*reference.BatchOutcomeUnknownError)
				if orig.(*reference.BatchOutcomeUnknownError).Index != 2 || e.Index != 12 || e.Update.Name != wantUp.Name {
					t.Fatalf("unexpected remap: %+v", e)
				}
			},
		},
		{
			name: "BatchStorageFailure",
			in:   &reference.BatchStorageFailureError{Path: "/tmp/x", Update: &origUp, Index: 2, Applied: []reference.Update{origUp}},
			check: func(t *testing.T, orig, got error) {
				e := got.(*reference.BatchStorageFailureError)
				if !errors.Is(e, reference.ErrStorageFailure) {
					t.Fatalf("expected ErrStorageFailure: %v", e)
				}
				if orig.(*reference.BatchStorageFailureError).Index != 2 || e.Index != 12 || e.Update.Name != wantUp.Name || len(e.Applied) != 1 {
					t.Fatalf("unexpected remap: %+v", e)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := reference.RemapBatchError(tc.in, mapIdx, mapUpdate)
			tc.check(t, tc.in, got)
		})
	}
}

func TestAttachBatchError(t *testing.T) {
	t.Parallel()
	mainRef := reference.MustNewName("refs/heads/main")
	idA := mustID(t, object.SHA1, 'a')
	u0 := reference.Update{Name: mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(idA)}
	applied := []reference.Update{u0}

	lh := reference.AttachBatchError(&reference.LockHeldError{Path: "p"}, []reference.Update{u0}, 0, applied, "def")
	var gotLH *reference.LockHeldError
	if !errors.As(lh, &gotLH) || gotLH.Name != mainRef || gotLH.Update == nil || len(gotLH.Applied) != 1 {
		t.Fatalf("AttachBatchError LockHeld mismatch: %+v", lh)
	}
	ou := reference.AttachBatchError(&reference.OutcomeUnknownError{Subject: "s"}, []reference.Update{u0}, 0, applied, "def")
	var gotOU *reference.BatchOutcomeUnknownError
	if !errors.As(ou, &gotOU) || gotOU.Subject != "def" || gotOU.Update == nil || len(gotOU.Applied) != 1 {
		t.Fatalf("AttachBatchError OutcomeUnknown mismatch: %+v", ou)
	}
	sf := reference.AttachBatchError(&reference.StorageFailureError{Path: "p"}, []reference.Update{u0}, 0, applied, "def")
	var gotSF *reference.BatchStorageFailureError
	if !errors.As(sf, &gotSF) || gotSF.Path != "def" || gotSF.Update == nil || len(gotSF.Applied) != 1 {
		t.Fatalf("AttachBatchError StorageFailure mismatch: %+v", sf)
	}
	otherErr := errors.New("other")
	if got := reference.AttachBatchError(otherErr, []reference.Update{u0}, 0, nil, "def"); got != otherErr {
		t.Fatalf("AttachBatchError passthrough mismatch: %v", got)
	}

	// Dynamically uncomparable and mixed comparable/uncomparable same-type error structs never panic in sameError.
	dynComp1 := dynUncomparableTestErr{v: "ok"}
	dynComp2 := dynUncomparableTestErr{v: "other"}
	dynErr1 := dynUncomparableTestErr{v: []string{"uncomp"}}
	dynErr2 := dynUncomparableTestErr{v: []string{"other-uncomp"}}
	for _, pair := range [][2]error{
		{dynErr1, dynErr2},
		{dynComp1, dynErr1},
		{dynErr1, dynComp1},
		{dynComp1, dynComp2},
	} {
		unwrapped := (&reference.StorageFailureError{
			Path:     "refs/heads/main",
			PriorErr: pair[0],
			Err:      pair[1],
		}).Unwrap()
		if len(unwrapped) != 2 {
			t.Fatalf("StorageFailureError.Unwrap(%T/%v) = %v, want len 2", pair[0], pair, unwrapped)
		}
	}
	if unwrapped := (&reference.StorageFailureError{
		Path:     "refs/heads/main",
		PriorErr: dynComp1,
		Err:      dynComp1,
	}).Unwrap(); len(unwrapped) != 1 {
		t.Fatalf("StorageFailureError.Unwrap(equal comparable) = %v, want len 1", unwrapped)
	}
	if unwrapped := (&reference.StorageFailureError{
		Path: "refs/heads/main",
		Err:  dynComp1,
	}).Unwrap(); len(unwrapped) != 1 {
		t.Fatalf("StorageFailureError.Unwrap(nil PriorErr, non-nil Err) = %v, want len 1", unwrapped)
	}
}

type dynUncomparableTestErr struct {
	v any
}

func (dynUncomparableTestErr) Error() string { return "dyn-uncomparable" }
