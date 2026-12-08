package index

import (
	"context"
	"errors"
	"io"
	"testing"
)

func TestErrorKindsAndStructuredErrors(t *testing.T) {
	t.Parallel()

	sentinels := []struct {
		kind ErrorKind
		want string
	}{
		{ErrUnmerged, "index: unmerged entries present"},
		{ErrReplaced, "index: concurrently replaced"},
		{ErrInvalidEntry, "index: invalid entry"},
		{ErrLockHeld, "index: lock held"},
		{ErrCorrupt, "index: corrupt data"},
		{ErrStorageFailure, "index: storage failure"},
		{ErrOutcomeUnknown, "index: publication outcome unknown"},
		{ErrUnknownExtension, "index: unknown required extension"},
		{ErrInvalidOption, "index: invalid option"},
		{ErrorKind("index: custom"), "index: custom"},
	}
	for _, tc := range sentinels {
		if got := tc.kind.Error(); got != tc.want {
			t.Fatalf("ErrorKind(%q).Error() = %q, want %q", string(tc.kind), got, tc.want)
		}
	}

	cases := []struct {
		name   string
		err    error
		target error
		cause  error
	}{
		{
			name:   "UnmergedError with path and reason",
			err:    &UnmergedError{Path: "a.txt", Reason: "conflict at stage 2"},
			target: ErrUnmerged,
		},
		{
			name:   "UnmergedError path only",
			err:    &UnmergedError{Path: "a.txt"},
			target: ErrUnmerged,
		},
		{
			name:   "UnmergedError reason only",
			err:    &UnmergedError{Reason: "unmerged index"},
			target: ErrUnmerged,
		},
		{
			name:   "ReplacedError",
			err:    &ReplacedError{Path: "index", Reason: "digest mismatch"},
			target: ErrReplaced,
		},
		{
			name:   "InvalidEntryError",
			err:    &InvalidEntryError{Path: "../bad", Stage: StageMerged, Reason: "contains .. segment", Err: io.ErrUnexpectedEOF},
			target: ErrInvalidEntry,
			cause:  io.ErrUnexpectedEOF,
		},
		{
			name:   "LockHeldError",
			err:    &LockHeldError{Path: "index.lock", Err: io.EOF},
			target: ErrLockHeld,
			cause:  io.EOF,
		},
		{
			name:   "CorruptError",
			err:    &CorruptError{Path: "index", Offset: 12, Reason: "bad signature", Err: io.ErrUnexpectedEOF},
			target: ErrCorrupt,
			cause:  io.ErrUnexpectedEOF,
		},
		{
			name:   "StorageFailureError",
			err:    &StorageFailureError{Path: "index", Op: "read", Err: io.ErrClosedPipe},
			target: ErrStorageFailure,
			cause:  io.ErrClosedPipe,
		},
		{
			name:   "OutcomeUnknownError",
			err:    &OutcomeUnknownError{Path: "index", Op: "sync-dir", RenameCompleted: true, Err: io.ErrShortWrite},
			target: ErrOutcomeUnknown,
			cause:  io.ErrShortWrite,
		},
		{
			name:   "UnknownExtensionError",
			err:    &UnknownExtensionError{Signature: [4]byte{'x', 'y', 'z', 'w'}, Offset: 64},
			target: ErrUnknownExtension,
		},
		{
			name:   "InvalidOptionError",
			err:    &InvalidOptionError{Field: "TrustCTime", Reason: "requires CheckStatFull"},
			target: ErrInvalidOption,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !errors.Is(tc.err, tc.target) {
				t.Fatalf("errors.Is(%v, %v) = false", tc.err, tc.target)
			}
			if k, ok := tc.err.(interface{ Kind() ErrorKind }); !ok || k.Kind() != tc.target.(ErrorKind) {
				t.Fatalf("%T.Kind() = %v, want %v", tc.err, k, tc.target)
			}
			if tc.cause != nil && !errors.Is(tc.err, tc.cause) {
				t.Fatalf("errors.Is(%v, %v) = false", tc.err, tc.cause)
			}
			if tc.err.Error() == "" {
				t.Fatalf("empty Error() string for %T", tc.err)
			}
		})
	}

	// Nil receiver safety.
	var (
		nilUnmerged   *UnmergedError
		nilReplaced   *ReplacedError
		nilInvalid    *InvalidEntryError
		nilLockHeld   *LockHeldError
		nilCorrupt    *CorruptError
		nilStorage    *StorageFailureError
		nilOutcome    *OutcomeUnknownError
		nilUnknownExt *UnknownExtensionError
		nilInvalidOpt *InvalidOptionError
	)
	for _, err := range []error{
		nilUnmerged, nilReplaced, nilInvalid, nilLockHeld, nilCorrupt,
		nilStorage, nilOutcome, nilUnknownExt, nilInvalidOpt,
	} {
		if err.Error() == "" {
			t.Fatalf("nil receiver %T returned empty Error()", err)
		}
		if k := err.(interface{ Kind() ErrorKind }).Kind(); k != "" {
			t.Fatalf("nil receiver %T.Kind() = %q, want empty", err, k)
		}
		_ = errors.Unwrap(err)
	}
}

func TestCombineRollbackError(t *testing.T) {
	t.Parallel()

	rbCause := errors.New("unlink index.lock failed")
	rbErr := &StorageFailureError{Path: "index.lock", Op: "rollback", Err: rbCause}

	// 1. rbErr == nil returns opErr verbatim.
	corruptOp := &CorruptError{File: "index", Offset: 4, Reason: "bad ver"}
	if got := CombineRollbackError(corruptOp, nil, "index.lock"); got != corruptOp {
		t.Fatalf("expected corruptOp unchanged when rbErr == nil, got %v", got)
	}
	if got := CombineRollbackError(nil, nil, "index.lock"); got != nil {
		t.Fatalf("expected nil when both nil, got %v", got)
	}

	// 2. opErr == nil returns rbErr.
	if got := CombineRollbackError(nil, rbErr, "index.lock"); got != rbErr {
		t.Fatalf("expected rbErr when opErr == nil, got %v", got)
	}

	// 3. ErrOutcomeUnknown takes precedence over rollback errors.
	unknownOp := &OutcomeUnknownError{Path: "index", Op: "commit", RenameCompleted: true, Err: io.ErrShortWrite}
	if got := CombineRollbackError(unknownOp, rbErr, "index.lock"); got != unknownOp {
		t.Fatalf("expected OutcomeUnknownError preserved, got %v", got)
	}

	// 4. *StorageFailureError joins rbErr while keeping single ErrStorageFailure sentinel.
	sfOp := &StorageFailureError{Path: "sharedindex.123", Op: "read", Err: io.ErrUnexpectedEOF}
	gotSF := CombineRollbackError(sfOp, rbErr, "index.lock")
	var gotSFStruct *StorageFailureError
	if !errors.As(gotSF, &gotSFStruct) || gotSFStruct.Path != "sharedindex.123" || gotSFStruct.Op != "read" {
		t.Fatalf("unexpected combined StorageFailureError: %+v", gotSFStruct)
	}
	if !errors.Is(gotSF, ErrStorageFailure) || !errors.Is(gotSF, io.ErrUnexpectedEOF) || !errors.Is(gotSF, rbCause) {
		t.Fatalf("expected ErrStorageFailure wrapping both causes, got %v", gotSF)
	}

	// Bare ErrStorageFailure sentinel also joins rbErr into *StorageFailureError.
	gotBareSF := CombineRollbackError(ErrStorageFailure, rbErr, "alt.index.lock")
	if !errors.Is(gotBareSF, ErrStorageFailure) || !errors.Is(gotBareSF, rbCause) {
		t.Fatalf("expected bare ErrStorageFailure + rbErr to wrap rbCause, got %v", gotBareSF)
	}

	// 5. Pure cancellation + cleanup failure promotes to *StorageFailureError{Path: lockPath, Op: "rollback"}.
	for _, cancelErr := range []error{context.Canceled, context.DeadlineExceeded} {
		gotCancel := CombineRollbackError(cancelErr, rbErr, "custom.index.lock")
		var cSF *StorageFailureError
		if !errors.As(gotCancel, &cSF) || cSF.Path != "custom.index.lock" || cSF.Op != "rollback" {
			t.Fatalf("expected StorageFailureError{Path: \"custom.index.lock\", Op: \"rollback\"}, got %+v (%v)", cSF, gotCancel)
		}
		if !errors.Is(gotCancel, ErrStorageFailure) || !errors.Is(gotCancel, cancelErr) || !errors.Is(gotCancel, rbCause) {
			t.Fatalf("expected combined cancellation + rollback failure, got %v", gotCancel)
		}
	}

	// 6. Non-storage domain errors (even if wrapping context.Canceled) preserve single-sentinel classification.
	domainWithCancel := &CorruptError{File: "index", Offset: 0, Reason: "truncated", Err: context.Canceled}
	if got := CombineRollbackError(domainWithCancel, rbErr, "index.lock"); got != domainWithCancel {
		t.Fatalf("expected CorruptError preserved without adding ErrStorageFailure, got %v", got)
	}
	replacedOp := &ReplacedError{Path: "index", Reason: "changed"}
	if got := CombineRollbackError(replacedOp, rbErr, "index.lock"); got != replacedOp {
		t.Fatalf("expected ReplacedError preserved, got %v", got)
	}
}
