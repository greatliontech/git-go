package worktree_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestErrorKindsAndStructuredErrors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-checkout-kinds",
		"REQ-checkout-error-data",
		"REQ-index-change-kinds",
		"REQ-merge-worktree-error-data",
		"REQ-stash-errors",
	)

	allKinds := []worktree.ErrorKind{
		worktree.ErrWouldLoseWork,
		worktree.ErrWorktreeLocked,
		worktree.ErrNotRegistered,
		worktree.ErrWorktreeExists,
		worktree.ErrMainWorktreeRefused,
		worktree.ErrNoEntry,
		worktree.ErrEntryExists,
		worktree.ErrOutsideRoot,
		worktree.ErrCorrupt,
		worktree.ErrUnknownOperation,
		worktree.ErrStorageFailure,
		worktree.ErrOutcomeUnknown,
		worktree.ErrInvalidOptions,
		worktree.ErrCheckoutConflict,
		worktree.ErrStalePlan,
		worktree.ErrUnsafePath,
		worktree.ErrNotRepresentable,
		worktree.ErrIgnoredPathRefused,
		worktree.ErrNothingMatched,
		worktree.ErrSkippedPathRefused,
		worktree.ErrOperationNotReady,
		worktree.ErrOperationBusy,
		worktree.ErrOperationPreconditionFailed,
		worktree.ErrMergeAbandonmentRefused,
		worktree.ErrRecoveryStateChanged,
		worktree.ErrNativeProgressBeyondRecovery,
		worktree.ErrEmptyContinuationRefused,
		worktree.ErrInvalidStash,
		worktree.ErrStashPreconditionFailed,
		worktree.ErrStashSelectionEmpty,
	}

	for i, a := range allKinds {
		if a.Error() == "" {
			t.Fatalf("sentinel %d has empty Error()", i)
		}
		for j, b := range allKinds {
			if (i == j) != errors.Is(a, b) {
				t.Fatalf("errors.Is(%q, %q) = %v, want %v", a, b, errors.Is(a, b), i == j)
			}
		}
	}

	rootCause := errors.New("underlying io failure")
	sampleID := makeTestID(object.SHA1, 0x33)

	cases := []struct {
		name     string
		err      error
		typedNil error
		wantKind worktree.ErrorKind
		wantSub  string
		wantWrap error
	}{
		{
			name: "WouldLoseWorkError full",
			err: &worktree.WouldLoseWorkError{
				Paths:            []string{"dirty.txt", "untracked.txt"},
				HasStagedChanges: true,
				Operation:        "rebase",
				Reason:           "uncommitted work",
			},
			typedNil: (*worktree.WouldLoseWorkError)(nil),
			wantKind: worktree.ErrWouldLoseWork,
			wantSub:  "dirty.txt",
		},
		{
			name:     "WouldLoseWorkError empty fields",
			err:      &worktree.WouldLoseWorkError{},
			typedNil: (*worktree.WouldLoseWorkError)(nil),
			wantKind: worktree.ErrWouldLoseWork,
			wantSub:  "would lose work",
		},
		{
			name: "LockedError with reason",
			err: &worktree.LockedError{
				ID:     "wt-usb",
				Path:   "/mnt/usb/wt",
				Reason: "mounted on removable drive",
			},
			typedNil: (*worktree.LockedError)(nil),
			wantKind: worktree.ErrWorktreeLocked,
			wantSub:  "mounted on removable drive",
		},
		{
			name: "LockedError path fallback",
			err: &worktree.LockedError{
				Path: "/mnt/usb/wt",
			},
			typedNil: (*worktree.LockedError)(nil),
			wantKind: worktree.ErrWorktreeLocked,
			wantSub:  "/mnt/usb/wt",
		},
		{
			name:     "NotRegisteredError",
			err:      &worktree.NotRegisteredError{Name: "missing-wt"},
			typedNil: (*worktree.NotRegisteredError)(nil),
			wantKind: worktree.ErrNotRegistered,
			wantSub:  "missing-wt",
		},
		{
			name:     "NotRegisteredError with reason and cause",
			err:      &worktree.NotRegisteredError{Name: "missing-wt", Reason: "pruned", Cause: rootCause},
			typedNil: (*worktree.NotRegisteredError)(nil),
			wantKind: worktree.ErrNotRegistered,
			wantSub:  "pruned",
			wantWrap: rootCause,
		},
		{
			name: "ExistsError",
			err: &worktree.ExistsError{
				Name:   "feature",
				Path:   "/repo/wt-feature",
				Reason: "path occupied",
			},
			typedNil: (*worktree.ExistsError)(nil),
			wantKind: worktree.ErrWorktreeExists,
			wantSub:  "/repo/wt-feature",
		},
		{
			name: "ExistsError name fallback",
			err: &worktree.ExistsError{
				Name: "feature",
			},
			typedNil: (*worktree.ExistsError)(nil),
			wantKind: worktree.ErrWorktreeExists,
			wantSub:  "feature",
		},
		{
			name: "MainWorktreeRefusedError",
			err: &worktree.MainWorktreeRefusedError{
				Operation: "remove",
				Path:      "/repo",
			},
			typedNil: (*worktree.MainWorktreeRefusedError)(nil),
			wantKind: worktree.ErrMainWorktreeRefused,
			wantSub:  "/repo",
		},
		{
			name: "MainWorktreeRefusedError without path",
			err: &worktree.MainWorktreeRefusedError{
				Operation: "move",
			},
			typedNil: (*worktree.MainWorktreeRefusedError)(nil),
			wantKind: worktree.ErrMainWorktreeRefused,
			wantSub:  "move",
		},
		{
			name: "CorruptStateError",
			err: &worktree.CorruptStateError{
				Operation: "rebase",
				Path:      "rebase-merge/onto",
				Reason:    "missing mandatory onto file",
				Cause:     rootCause,
			},
			typedNil: (*worktree.CorruptStateError)(nil),
			wantKind: worktree.ErrCorrupt,
			wantSub:  "rebase-merge/onto",
			wantWrap: rootCause,
		},
		{
			name: "UnknownOperationError",
			err: &worktree.UnknownOperationError{
				Paths:   []string{"sequencer/todo"},
				Feature: "future-command",
				Cause:   rootCause,
			},
			typedNil: (*worktree.UnknownOperationError)(nil),
			wantKind: worktree.ErrUnknownOperation,
			wantSub:  "future-command",
			wantWrap: rootCause,
		},
		{
			name: "WorkspaceError",
			err: &worktree.WorkspaceError{
				Kind:  worktree.ErrNoEntry,
				Op:    "open",
				Path:  "missing.txt",
				Cause: rootCause,
			},
			typedNil: (*worktree.WorkspaceError)(nil),
			wantKind: worktree.ErrNoEntry,
			wantSub:  "missing.txt",
			wantWrap: rootCause,
		},
		{
			name: "ProviderRelocationError outcome unknown",
			err: &worktree.ProviderRelocationError{
				Kind:            worktree.ErrOutcomeUnknown,
				ID:              "wt-phased",
				OldPath:         "mem://old",
				NewPath:         "mem://new",
				CompletedPhases: []string{"relocate-storage"},
				Cause:           rootCause,
			},
			typedNil: (*worktree.ProviderRelocationError)(nil),
			wantKind: worktree.ErrOutcomeUnknown,
			wantSub:  "relocate-storage",
			wantWrap: rootCause,
		},
		{
			name: "ProviderRelocationError storage failure",
			err: &worktree.ProviderRelocationError{
				Kind:    worktree.ErrStorageFailure,
				ID:      "wt-atomic",
				OldPath: "mem://old",
				NewPath: "mem://new",
				Cause:   rootCause,
			},
			typedNil: (*worktree.ProviderRelocationError)(nil),
			wantKind: worktree.ErrStorageFailure,
			wantSub:  "wt-atomic",
			wantWrap: rootCause,
		},
		{
			name: "InvalidOptionsError",
			err: &worktree.InvalidOptionsError{
				Option: "UntrackedMode",
				Value:  "99",
				Reason: "unknown mode",
				Cause:  rootCause,
			},
			typedNil: (*worktree.InvalidOptionsError)(nil),
			wantKind: worktree.ErrInvalidOptions,
			wantSub:  "UntrackedMode",
			wantWrap: rootCause,
		},
		{
			name: "CheckoutConflictError",
			err: &worktree.CheckoutConflictError{
				Conflicts: []worktree.CheckoutConflict{
					{Path: "a.txt", Cause: worktree.ConflictLocalChange},
				},
			},
			typedNil: (*worktree.CheckoutConflictError)(nil),
			wantKind: worktree.ErrCheckoutConflict,
			wantSub:  "a.txt",
		},
		{
			name: "StalePlanError",
			err: &worktree.StalePlanError{
				Parts: []string{"index"},
				Paths: []string{"b.txt"},
			},
			typedNil: (*worktree.StalePlanError)(nil),
			wantKind: worktree.ErrStalePlan,
			wantSub:  "b.txt",
		},
		{
			name: "UnsafePathError",
			err: &worktree.UnsafePathError{
				Path:  "../escape",
				Rule:  "dotdot",
				Cause: rootCause,
			},
			typedNil: (*worktree.UnsafePathError)(nil),
			wantKind: worktree.ErrUnsafePath,
			wantSub:  "../escape",
			wantWrap: rootCause,
		},
		{
			name: "NotRepresentableError",
			err: &worktree.NotRepresentableError{
				Paths:    []string{"Readme.md", "README.md"},
				Property: "case-insensitive",
				Reason:   "case collision",
			},
			typedNil: (*worktree.NotRepresentableError)(nil),
			wantKind: worktree.ErrNotRepresentable,
			wantSub:  "case collision",
		},
		{
			name: "IgnoredPathError",
			err: &worktree.IgnoredPathError{
				Paths: []string{"build/out.bin"},
			},
			typedNil: (*worktree.IgnoredPathError)(nil),
			wantKind: worktree.ErrIgnoredPathRefused,
			wantSub:  "build/out.bin",
		},
		{
			name: "NothingMatchedError",
			err: &worktree.NothingMatchedError{
				Items: []string{"nonexistent.go"},
			},
			typedNil: (*worktree.NothingMatchedError)(nil),
			wantKind: worktree.ErrNothingMatched,
			wantSub:  "nonexistent.go",
		},
		{
			name: "SkippedPathError",
			err: &worktree.SkippedPathError{
				Paths: []string{"sparse/a.txt"},
			},
			typedNil: (*worktree.SkippedPathError)(nil),
			wantKind: worktree.ErrSkippedPathRefused,
			wantSub:  "sparse/a.txt",
		},
		{
			name: "OperationNotReadyError",
			err: &worktree.OperationNotReadyError{
				Operation: "merge",
				Phase:     worktree.PhaseInstalling,
				Reason:    "interrupted install",
			},
			typedNil: (*worktree.OperationNotReadyError)(nil),
			wantKind: worktree.ErrOperationNotReady,
			wantSub:  "installing",
		},
		{
			name: "OperationBusyError",
			err: &worktree.OperationBusyError{
				Requested:   "merge",
				Obstructing: "cherry-pick",
			},
			typedNil: (*worktree.OperationBusyError)(nil),
			wantKind: worktree.ErrOperationBusy,
			wantSub:  "cherry-pick",
		},
		{
			name: "OperationPreconditionError",
			err: &worktree.OperationPreconditionError{
				Operation:    "merge",
				Precondition: "clean-index",
				Reason:       "staged changes present",
				Cause:        rootCause,
			},
			typedNil: (*worktree.OperationPreconditionError)(nil),
			wantKind: worktree.ErrOperationPreconditionFailed,
			wantSub:  "clean-index",
			wantWrap: rootCause,
		},
		{
			name: "MergeAbandonmentRefusedError",
			err: &worktree.MergeAbandonmentRefusedError{
				Operation: "merge",
				Paths:     []string{"edited.txt"},
				Reason:    "entry not uptodate",
			},
			typedNil: (*worktree.MergeAbandonmentRefusedError)(nil),
			wantKind: worktree.ErrMergeAbandonmentRefused,
			wantSub:  "edited.txt",
		},
		{
			name: "RecoveryStateChangedError",
			err: &worktree.RecoveryStateChangedError{
				Operation: "stash",
				Part:      "index",
				Reason:    "entry digest mismatch",
			},
			typedNil: (*worktree.RecoveryStateChangedError)(nil),
			wantKind: worktree.ErrRecoveryStateChanged,
			wantSub:  "index",
		},
		{
			name: "NativeProgressError",
			err: &worktree.NativeProgressError{
				Operation: "rebase",
				Reason:    "done count advanced",
			},
			typedNil: (*worktree.NativeProgressError)(nil),
			wantKind: worktree.ErrNativeProgressBeyondRecovery,
			wantSub:  "done count advanced",
		},
		{
			name: "EmptyContinuationError",
			err: &worktree.EmptyContinuationError{
				Operation: "cherry-pick",
				CommitID:  sampleID,
				Reason:    "tree unchanged",
			},
			typedNil: (*worktree.EmptyContinuationError)(nil),
			wantKind: worktree.ErrEmptyContinuationRefused,
			wantSub:  "tree unchanged",
		},
		{
			name: "InvalidStashError",
			err: &worktree.InvalidStashError{
				ID:     sampleID,
				Check:  "parents",
				Reason: "expected 2 or 3 parents",
				Cause:  rootCause,
			},
			typedNil: (*worktree.InvalidStashError)(nil),
			wantKind: worktree.ErrInvalidStash,
			wantSub:  "parents",
			wantWrap: rootCause,
		},
		{
			name: "StashPreconditionError",
			err: &worktree.StashPreconditionError{
				Operation: "push",
				Reason:    "unborn HEAD",
				Cause:     rootCause,
			},
			typedNil: (*worktree.StashPreconditionError)(nil),
			wantKind: worktree.ErrStashPreconditionFailed,
			wantSub:  "unborn HEAD",
			wantWrap: rootCause,
		},
		{
			name: "StashSelectionEmptyError",
			err: &worktree.StashSelectionEmptyError{
				Reason: "no hunks selected",
			},
			typedNil: (*worktree.StashSelectionEmptyError)(nil),
			wantKind: worktree.ErrStashSelectionEmpty,
			wantSub:  "no hunks selected",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !strings.Contains(tc.err.Error(), tc.wantSub) {
				t.Fatalf("Error() = %q, want substring %q", tc.err.Error(), tc.wantSub)
			}
			for _, k := range allKinds {
				want := k == tc.wantKind
				if got := errors.Is(tc.err, k); got != want {
					t.Fatalf("errors.Is(%T, %q) = %v, want %v", tc.err, k, got, want)
				}
				if errors.Is(tc.typedNil, k) {
					t.Fatalf("typed-nil %T falsely matched %q", tc.typedNil, k)
				}
			}
			if tc.typedNil.Error() == "" {
				t.Fatalf("typed-nil %T returned empty Error()", tc.typedNil)
			}
			type kindReporter interface {
				Kind() worktree.ErrorKind
			}
			if kr, ok := tc.err.(kindReporter); ok {
				if got := kr.Kind(); got != tc.wantKind {
					t.Fatalf("%T.Kind() = %q, want %q", tc.err, got, tc.wantKind)
				}
				if gotNil := tc.typedNil.(kindReporter).Kind(); gotNil != "" {
					t.Fatalf("typed-nil %T.Kind() = %q, want empty", tc.typedNil, gotNil)
				}
			}
			if errors.Unwrap(tc.typedNil) != nil {
				t.Fatalf("typed-nil %T Unwrap() != nil", tc.typedNil)
			}
			if tc.wantWrap != nil && !errors.Is(tc.err, tc.wantWrap) {
				t.Fatalf("expected %T to unwrap to %v", tc.err, tc.wantWrap)
			}
		})
	}

	// EmptyContinuationError also matches merge.ErrEmptyContinuationRefused.
	emptyContErr := &worktree.EmptyContinuationError{Operation: "rebase", Reason: "empty"}
	if !errors.Is(emptyContErr, merge.ErrEmptyContinuationRefused) {
		t.Fatal("EmptyContinuationError must match merge.ErrEmptyContinuationRefused")
	}

	// Empty Kind on WorkspaceError and ProviderRelocationError must not match ErrorKind("").
	emptyWsErr := &worktree.WorkspaceError{Path: "p"}
	if errors.Is(emptyWsErr, worktree.ErrorKind("")) {
		t.Fatal("WorkspaceError with empty Kind falsely matched empty ErrorKind")
	}
	emptyRelocErr := &worktree.ProviderRelocationError{ID: "wt"}
	if errors.Is(emptyRelocErr, worktree.ErrorKind("")) {
		t.Fatal("ProviderRelocationError with empty Kind falsely matched empty ErrorKind")
	}
	if emptyRelocErr.Error() == "" {
		t.Fatal("ProviderRelocationError with empty Kind returned empty Error()")
	}
}

func TestErrorDataRapid(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		paths := rapid.SliceOfN(rapid.StringMatching(`[a-z0-9/._-]{1,16}`), 0, 4).Draw(rt, "paths")
		staged := rapid.Bool().Draw(rt, "staged")
		op := worktree.OperationKind(rapid.SampledFrom([]string{"", "merge", "rebase", "cherry-pick"}).Draw(rt, "op"))
		reason := rapid.StringMatching(`[a-z ]{0,24}`).Draw(rt, "reason")

		var err error = &worktree.WouldLoseWorkError{
			Paths:            paths,
			HasStagedChanges: staged,
			Operation:        op,
			Reason:           reason,
		}
		if !errors.Is(err, worktree.ErrWouldLoseWork) {
			rt.Fatal("WouldLoseWorkError did not match ErrWouldLoseWork")
		}
		if errors.Is(err, worktree.ErrWorktreeLocked) {
			rt.Fatal("WouldLoseWorkError falsely matched ErrWorktreeLocked")
		}
		var got *worktree.WouldLoseWorkError
		if !errors.As(err, &got) {
			rt.Fatal("errors.As failed for *WouldLoseWorkError")
		}
		if got.HasStagedChanges != staged || got.Operation != op || got.Reason != reason || len(got.Paths) != len(paths) {
			rt.Fatalf("data mismatch: got %+v", got)
		}
	})
}
