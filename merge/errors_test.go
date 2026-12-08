package merge_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestErrorKindsSentinelsAndStructuredUnwrap(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-tree-outcomes",
		"REQ-merge-commit-outcomes",
		"REQ-merge-commit-error-data",
		"REQ-merge-sequence-outcomes",
		"REQ-merge-sequence-error-data",
	)

	kinds := []merge.ErrorKind{
		merge.ErrInvalidMergeOptions,
		merge.ErrInvalidMergeTree,
		merge.ErrInvalidSeamAnswer,
		merge.ErrMergeStrategyFailed,
		merge.ErrInvalidCommitOptions,
		merge.ErrNoIdentity,
		merge.ErrEmptyCommitRefused,
		merge.ErrEmptyMessageRefused,
		merge.ErrHookRefused,
		merge.ErrMessageFuncFailed,
		merge.ErrProgramRefused,
		merge.ErrStorageFailure,
		merge.ErrInvalidSequence,
		merge.ErrSequenceFuncFailed,
		merge.ErrEmptyContinuationRefused,
	}
	for _, k := range kinds {
		if !k.Valid() || k.String() == "" {
			t.Fatalf("ErrorKind %q invalid or empty", k)
		}
	}
	if merge.ErrorKind("bogus").Valid() {
		t.Fatalf("bogus ErrorKind reported Valid")
	}

	roles := []merge.IdentityRole{
		merge.IdentityAuthor,
		merge.IdentityCommitter,
		merge.IdentityTagger,
		merge.IdentityReflog,
	}
	for _, r := range roles {
		if !r.Valid() || r.String() == "" {
			t.Fatalf("IdentityRole %q invalid", r)
		}
	}
	if merge.IdentityRole("bogus").Valid() {
		t.Fatalf("bogus IdentityRole reported Valid")
	}

	hookRoles := []merge.HookRole{
		merge.HookPreCommit,
		merge.HookPrepareCommitMsg,
		merge.HookCommitMsg,
		merge.HookPostCommit,
		merge.HookPostRewrite,
		merge.HookPreRebase,
		merge.HookApplypatchMsg,
		merge.HookPreApplypatch,
		merge.HookPostMerge,
		merge.HookExec,
	}
	for _, hr := range hookRoles {
		if !hr.Valid() || hr.String() == "" {
			t.Fatalf("HookRole %q invalid", hr)
		}
	}
	if merge.HookRole("bogus").Valid() {
		t.Fatalf("bogus HookRole reported Valid")
	}

	rootCause := errors.New("underlying cause")
	id1 := sampleID(object.SHA1, 0x11)
	id2 := sampleID(object.SHA1, 0x22)

	cases := []struct {
		name     string
		err      error
		nilErr   error
		sentinel error
		kind     merge.ErrorKind
	}{
		{
			name:     "InvalidMergeOptionsError",
			err:      &merge.InvalidMergeOptionsError{Path: "p", Option: "Opt", Value: "v", Reason: "bad", Cause: rootCause},
			nilErr:   (*merge.InvalidMergeOptionsError)(nil),
			sentinel: merge.ErrInvalidMergeOptions,
			kind:     merge.ErrInvalidMergeOptions,
		},
		{
			name:     "InvalidMergeTreeError",
			err:      &merge.InvalidMergeTreeError{Path: "a", Check: "entryAdmission", Detail: "dup", Cause: rootCause},
			nilErr:   (*merge.InvalidMergeTreeError)(nil),
			sentinel: merge.ErrInvalidMergeTree,
			kind:     merge.ErrInvalidMergeTree,
		},
		{
			name:     "InvalidSeamAnswerError",
			err:      &merge.InvalidSeamAnswerError{Role: "resolver", Seam: "PathResolver", Path: "a", Check: "containment", Detail: "outside", Cause: rootCause},
			nilErr:   (*merge.InvalidSeamAnswerError)(nil),
			sentinel: merge.ErrInvalidSeamAnswer,
			kind:     merge.ErrInvalidSeamAnswer,
		},
		{
			name:     "StrategyFailedError",
			err:      &merge.StrategyFailedError{Strategies: []string{"ort"}, Diagnostic: "failed", Cause: rootCause},
			nilErr:   (*merge.StrategyFailedError)(nil),
			sentinel: merge.ErrMergeStrategyFailed,
			kind:     merge.ErrMergeStrategyFailed,
		},
		{
			name:     "InvalidCommitOptionsError",
			err:      &merge.InvalidCommitOptionsError{Option: "Ref", Value: "bad", Reason: "invalid", Cause: rootCause},
			nilErr:   (*merge.InvalidCommitOptionsError)(nil),
			sentinel: merge.ErrInvalidCommitOptions,
			kind:     merge.ErrInvalidCommitOptions,
		},
		{
			name:     "NoIdentityError",
			err:      &merge.NoIdentityError{Role: merge.IdentityAuthor, Reason: "missing", Cause: rootCause},
			nilErr:   (*merge.NoIdentityError)(nil),
			sentinel: merge.ErrNoIdentity,
			kind:     merge.ErrNoIdentity,
		},
		{
			name:     "EmptyCommitRefusedError",
			err:      &merge.EmptyCommitRefusedError{TreeID: id1, ParentID: id2},
			nilErr:   (*merge.EmptyCommitRefusedError)(nil),
			sentinel: merge.ErrEmptyCommitRefused,
			kind:     merge.ErrEmptyCommitRefused,
		},
		{
			name:     "EmptyMessageRefusedError",
			err:      &merge.EmptyMessageRefusedError{MessageKind: merge.EmptyAmendBody, Reason: "empty body"},
			nilErr:   (*merge.EmptyMessageRefusedError)(nil),
			sentinel: merge.ErrEmptyMessageRefused,
			kind:     merge.ErrEmptyMessageRefused,
		},
		{
			name:     "HookRefusedError",
			err:      &merge.HookRefusedError{Role: merge.HookPreCommit, Output: []byte("no"), Cause: rootCause},
			nilErr:   (*merge.HookRefusedError)(nil),
			sentinel: merge.ErrHookRefused,
			kind:     merge.ErrHookRefused,
		},
		{
			name:     "MessageFuncFailedError",
			err:      &merge.MessageFuncFailedError{Role: "cleanup", Cause: rootCause},
			nilErr:   (*merge.MessageFuncFailedError)(nil),
			sentinel: merge.ErrMessageFuncFailed,
			kind:     merge.ErrMessageFuncFailed,
		},
		{
			name:     "ProgramRefusedError",
			err:      &merge.ProgramRefusedError{Program: "gpg", Role: "pre-commit", Reason: "denied", Cause: rootCause},
			nilErr:   (*merge.ProgramRefusedError)(nil),
			sentinel: merge.ErrProgramRefused,
			kind:     merge.ErrProgramRefused,
		},
		{
			name:     "StorageFailureError",
			err:      &merge.StorageFailureError{Operation: "cleanup", RetainedPaths: []string{"tmp"}, Cause: rootCause},
			nilErr:   (*merge.StorageFailureError)(nil),
			sentinel: merge.ErrStorageFailure,
			kind:     merge.ErrStorageFailure,
		},
		{
			name: "InvalidSequenceError",
			err: &merge.InvalidSequenceError{
				Position: 2,
				Input:    "squash",
				Reason:   "missing preceding commit",
				Issues:   []merge.SequenceValidationIssue{{Position: 2, Input: "squash", Reason: "missing preceding commit"}},
				Cause:    rootCause,
			},
			nilErr:   (*merge.InvalidSequenceError)(nil),
			sentinel: merge.ErrInvalidSequence,
			kind:     merge.ErrInvalidSequence,
		},
		{
			name:     "SequenceFuncFailedError",
			err:      &merge.SequenceFuncFailedError{Position: 1, Command: []byte("false"), Output: []byte("err"), Cause: rootCause},
			nilErr:   (*merge.SequenceFuncFailedError)(nil),
			sentinel: merge.ErrSequenceFuncFailed,
			kind:     merge.ErrSequenceFuncFailed,
		},
		{
			name:     "EmptyContinuationRefusedError",
			err:      &merge.EmptyContinuationRefusedError{Position: 0, SourceID: id1, PreStepID: id2},
			nilErr:   (*merge.EmptyContinuationRefusedError)(nil),
			sentinel: merge.ErrEmptyContinuationRefused,
			kind:     merge.ErrEmptyContinuationRefused,
		},
	}

	for _, tc := range cases {
		if !errors.Is(tc.err, tc.sentinel) {
			t.Fatalf("%s did not match sentinel %v", tc.name, tc.sentinel)
		}
		if errors.Is(tc.nilErr, tc.sentinel) {
			t.Fatalf("typed-nil %s matched sentinel %v", tc.name, tc.sentinel)
		}
		if tc.err.Error() == "" || tc.nilErr.Error() != "<nil>" {
			t.Fatalf("%s Error() = %q / nil=%q", tc.name, tc.err.Error(), tc.nilErr.Error())
		}
		if k, ok := tc.err.(interface{ Kind() merge.ErrorKind }); !ok || k.Kind() != tc.kind {
			t.Fatalf("%s Kind() mismatch", tc.name)
		}
		if kNil, ok := tc.nilErr.(interface{ Kind() merge.ErrorKind }); !ok || kNil.Kind() != "" {
			t.Fatalf("typed-nil %s Kind() = %q, want empty", tc.name, kNil.Kind())
		}
	}

	hookOrdErr := &merge.HookRefusedError{Role: merge.HookApplypatchMsg, MessageOrdinal: 2, Cause: rootCause}
	if !strings.Contains(hookOrdErr.Error(), "mail #2") {
		t.Fatalf("HookRefusedError with MessageOrdinal = %q, want mail #2", hookOrdErr.Error())
	}

	var nilProg *merge.ProgramRefusedError
	if nilProg.IsProgramRefusal() {
		t.Fatalf("nil ProgramRefusedError.IsProgramRefusal() = true")
	}
	nonNilProg := &merge.ProgramRefusedError{Program: "sh", Role: "post-commit", Reason: "policy"}
	if !nonNilProg.IsProgramRefusal() {
		t.Fatalf("ProgramRefusedError.IsProgramRefusal() = false")
	}
	if !merge.ErrProgramRefused.IsProgramRefusal() || merge.ErrHookRefused.IsProgramRefusal() {
		t.Fatalf("merge.ErrorKind.IsProgramRefusal() mismatch")
	}

	opErr := &merge.CommitOperationError{
		Phase:       merge.PhaseReferenceBatch,
		Input:       "refs/heads/main",
		BuiltID:     id1,
		Persistence: merge.PersistenceCompleted,
		Persisted:   []merge.PersistedObject{{ID: id1, Kind: object.KindCommit}},
		Batch:       merge.BatchFailed,
		Cause:       nonNilProg,
	}
	if !errors.Is(opErr, merge.ErrProgramRefused) || !strings.Contains(opErr.Error(), "reference_batch") {
		t.Fatalf("CommitOperationError unwrap/format mismatch: %v", opErr)
	}
	var nilOpErr *merge.CommitOperationError
	if nilOpErr.Unwrap() != nil || nilOpErr.Error() != "<nil>" {
		t.Fatalf("nil CommitOperationError mismatch")
	}

	for _, ps := range []merge.PersistenceStatus{
		merge.PersistenceNotSelected,
		merge.PersistenceNotReached,
		merge.PersistenceCompleted,
		merge.PersistenceFailed,
		merge.PersistenceStatus(99),
	} {
		if ps.String() == "" {
			t.Fatalf("empty PersistenceStatus.String()")
		}
	}
	for _, bs := range []merge.BatchStatus{
		merge.BatchNotSelected,
		merge.BatchNotReached,
		merge.BatchCompleted,
		merge.BatchFailed,
		merge.BatchStatus(99),
	} {
		if bs.String() == "" {
			t.Fatalf("empty BatchStatus.String()")
		}
	}

	for _, sp := range []merge.SequencePhase{
		merge.SeqPhaseValidate,
		merge.SeqPhasePermission,
		merge.SeqPhasePreRebase,
		merge.SeqPhaseStep,
		merge.SeqPhasePersist,
		merge.SeqPhaseReferenceBatch,
		merge.SequencePhase("custom"),
	} {
		if string(sp) == "" {
			t.Fatalf("empty SequencePhase")
		}
	}
	seqOpErr := &merge.SequenceOperationError{
		Position:       3,
		Phase:          merge.SeqPhaseStep,
		CompletedSteps: []merge.SequenceStepOutcome{{Position: 0, Kind: merge.InstPick}},
		Persistence:    merge.PersistenceCompleted,
		Batch:          merge.BatchNotReached,
		Cause:          &merge.InvalidSequenceError{Position: 3, Input: "x", Reason: "bad"},
	}
	if !errors.Is(seqOpErr, merge.ErrInvalidSequence) || !strings.Contains(seqOpErr.Error(), "at step 3") {
		t.Fatalf("SequenceOperationError unwrap/format mismatch: %v", seqOpErr)
	}
	var nilSeqOpErr *merge.SequenceOperationError
	if nilSeqOpErr.Unwrap() != nil || nilSeqOpErr.Error() != "<nil>" {
		t.Fatalf("nil SequenceOperationError mismatch")
	}

	if !merge.HookPostApplypatch.Valid() || merge.HookPostApplypatch.String() != "post-applypatch" {
		t.Fatalf("HookPostApplypatch = (%v, %q)", merge.HookPostApplypatch.Valid(), merge.HookPostApplypatch.String())
	}
	if merge.HookRole("unknown").Valid() {
		t.Fatalf("unknown HookRole should not be valid")
	}
}
