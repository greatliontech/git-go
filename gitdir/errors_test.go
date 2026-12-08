package gitdir_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestErrorsNilSafetyMatchingAndFormatting(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-errors-data",
		"REQ-repository-directory-error-causes",
		"REQ-repository-directory-format-v1",
		"REQ-repository-directory-gitfile-invalid",
		"REQ-worktree-directory-outcomes",
		"REQ-worktree-directory-error-data",
		"REQ-worktree-directory-location-error",
		"REQ-worktree-directory-submodules-error",
	)

	sentinels := []gitdir.ErrorKind{
		gitdir.ErrUnknownExtension,
		gitdir.ErrInvalidRepositoryInput,
		gitdir.ErrInvalidWorktreeInput,
		gitdir.ErrWorktreeLocationMismatch,
		gitdir.ErrWorktreeHasSubmodules,
		gitdir.ErrLocationOccupied,
		gitdir.ErrCreationCleanupRefused,
		gitdir.ErrCorrupt,
		gitdir.ErrStorageFailure,
		gitdir.ErrOutcomeUnknown,
	}
	type kindedError interface {
		error
		Kind() gitdir.ErrorKind
	}
	for i, a := range sentinels {
		if a.Error() == "" || a.String() != a.Error() {
			t.Fatalf("sentinel %d has unexpected Error()/String() = %q / %q", i, a.Error(), a.String())
		}
		for j, b := range sentinels {
			if i != j && errors.Is(a, b) {
				t.Fatalf("sentinel %q falsely matched %q", a, b)
			}
		}
	}

	// Typed-nil receiver safety across Error(), Is(), Unwrap(), and Kind().
	var (
		nilUnknownExt *gitdir.UnknownExtensionError
		nilInvalid    *gitdir.InvalidRepositoryInputError
		nilInvalidWT  *gitdir.InvalidWorktreeInputError
		nilLocMis     *gitdir.WorktreeLocationMismatchError
		nilHasSubmod  *gitdir.WorktreeHasSubmodulesError
		nilOccupied   *gitdir.LocationOccupiedError
		nilCleanup    *gitdir.CreationCleanupRefusedError
		nilCorrupt    *gitdir.CorruptError
		nilStorage    *gitdir.StorageFailureError
		nilOutcome    *gitdir.OutcomeUnknownError
	)
	for _, tc := range []struct {
		err      error
		sentinel error
	}{
		{nilUnknownExt, gitdir.ErrUnknownExtension},
		{nilInvalid, gitdir.ErrInvalidRepositoryInput},
		{nilInvalidWT, gitdir.ErrInvalidWorktreeInput},
		{nilLocMis, gitdir.ErrWorktreeLocationMismatch},
		{nilHasSubmod, gitdir.ErrWorktreeHasSubmodules},
		{nilOccupied, gitdir.ErrLocationOccupied},
		{nilCleanup, gitdir.ErrCreationCleanupRefused},
		{nilCorrupt, gitdir.ErrCorrupt},
		{nilStorage, gitdir.ErrStorageFailure},
		{nilOutcome, gitdir.ErrOutcomeUnknown},
	} {
		if ke, ok := tc.err.(kindedError); !ok || ke.Kind() != "" {
			t.Fatalf("%T(nil).Kind() = %q, want empty", tc.err, ke.Kind())
		}
		if tc.err.Error() != "<nil>" {
			t.Fatalf("%T(nil).Error() = %q, want \"<nil>\"", tc.err, tc.err.Error())
		}
		if errors.Is(tc.err, tc.sentinel) {
			t.Fatalf("%T(nil) falsely matched %v", tc.err, tc.sentinel)
		}
		if errors.Unwrap(tc.err) != nil {
			t.Fatalf("%T(nil).Unwrap() = %v, want nil", tc.err, errors.Unwrap(tc.err))
		}
	}

	rootCause := errors.New("disk I/O failure")

	cases := []struct {
		name     string
		err      error
		sentinel error
		cause    error
		wantSubs []string
	}{
		{
			name: "unknown_extension_full",
			err: &gitdir.UnknownExtensionError{
				Path:       "/repo/.git/config",
				Version:    1,
				Extensions: []string{"extone", "exttwo"},
			},
			sentinel: gitdir.ErrUnknownExtension,
			wantSubs: []string{"/repo/.git/config", "version 1", "extone, exttwo"},
		},
		{
			name:     "unknown_extension_minimal",
			err:      &gitdir.UnknownExtensionError{},
			sentinel: gitdir.ErrUnknownExtension,
			wantSubs: []string{"unknown repository extension"},
		},
		{
			name: "invalid_input_full",
			err: &gitdir.InvalidRepositoryInputError{
				Path:   "/repo",
				Field:  "Objects.SharedDir",
				Value:  "/other",
				Reason: "contradicts layout",
			},
			sentinel: gitdir.ErrInvalidRepositoryInput,
			wantSubs: []string{"/repo", "Objects.SharedDir", "/other", "contradicts layout"},
		},
		{
			name:     "invalid_input_minimal",
			err:      &gitdir.InvalidRepositoryInputError{},
			sentinel: gitdir.ErrInvalidRepositoryInput,
			wantSubs: []string{"invalid repository input"},
		},
		{
			name: "invalid_worktree_input_full",
			err: &gitdir.InvalidWorktreeInputError{
				ID:     "../escape",
				Path:   "/repo/wt",
				Field:  "ID",
				Value:  "../escape",
				Reason: "unsafe registration id",
			},
			sentinel: gitdir.ErrInvalidWorktreeInput,
			wantSubs: []string{"../escape", "/repo/wt", "unsafe registration id"},
		},
		{
			name:     "invalid_worktree_input_minimal",
			err:      &gitdir.InvalidWorktreeInputError{},
			sentinel: gitdir.ErrInvalidWorktreeInput,
			wantSubs: []string{"invalid worktree input"},
		},
		{
			name: "worktree_location_mismatch_full",
			err: &gitdir.WorktreeLocationMismatchError{
				StoragePath:    "/wt",
				ExpectedRegDir: "/repo/.git/worktrees/wt",
				ExpectedID:     "wt",
				ObservedDotGit: "missing",
				Reason:         "worktree .git location file is missing",
			},
			sentinel: gitdir.ErrWorktreeLocationMismatch,
			wantSubs: []string{"/wt", "/repo/.git/worktrees/wt", "missing"},
		},
		{
			name:     "worktree_location_mismatch_minimal",
			err:      &gitdir.WorktreeLocationMismatchError{},
			sentinel: gitdir.ErrWorktreeLocationMismatch,
			wantSubs: []string{"worktree location mismatch"},
		},
		{
			name: "worktree_has_submodules_full",
			err: &gitdir.WorktreeHasSubmodulesError{
				ID:             "wt-sub",
				RegDir:         "/repo/.git/worktrees/wt-sub",
				SubmodulePaths: []string{"/repo/.git/worktrees/wt-sub/modules/sub1"},
			},
			sentinel: gitdir.ErrWorktreeHasSubmodules,
			wantSubs: []string{"wt-sub", "/repo/.git/worktrees/wt-sub/modules/sub1"},
		},
		{
			name:     "worktree_has_submodules_minimal",
			err:      &gitdir.WorktreeHasSubmodulesError{},
			sentinel: gitdir.ErrWorktreeHasSubmodules,
			wantSubs: []string{"worktree has submodules"},
		},
		{
			name: "location_occupied_full",
			err: &gitdir.LocationOccupiedError{
				Path:   "/dest",
				Reason: "directory not empty",
			},
			sentinel: gitdir.ErrLocationOccupied,
			wantSubs: []string{"/dest", "directory not empty"},
		},
		{
			name: "cleanup_refused_full",
			err: &gitdir.CreationCleanupRefusedError{
				Path:   "/dest",
				Check:  "recognizable-repository",
				Reason: "refusing to delete existing repository",
			},
			sentinel: gitdir.ErrCreationCleanupRefused,
			wantSubs: []string{"/dest", "recognizable-repository", "refusing"},
		},
		{
			name: "corrupt_full",
			err: &gitdir.CorruptError{
				Path:   "/repo/.git",
				Offset: 8,
				Field:  "gitdir",
				Reason: "empty target",
				Cause:  rootCause,
			},
			sentinel: gitdir.ErrCorrupt,
			cause:    rootCause,
			wantSubs: []string{"/repo/.git", "offset 8", "gitdir", "empty target"},
		},
		{
			name: "storage_failure_full",
			err: &gitdir.StorageFailureError{
				Path:          "/repo/.git",
				Op:            "stat",
				RetainedPaths: []string{"/repo/.git/tmp"},
				Cause:         rootCause,
			},
			sentinel: gitdir.ErrStorageFailure,
			cause:    rootCause,
			wantSubs: []string{"stat", "/repo/.git", "disk I/O failure", "/repo/.git/tmp"},
		},
		{
			name: "outcome_unknown_full",
			err: &gitdir.OutcomeUnknownError{
				Path:      "/repo/.git",
				Op:        "fsync-dir",
				Completed: []string{"rename"},
				Uncertain: []string{"fsync"},
				Cause:     rootCause,
			},
			sentinel: gitdir.ErrOutcomeUnknown,
			cause:    rootCause,
			wantSubs: []string{"fsync-dir", "/repo/.git", "disk I/O failure"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if !errors.Is(tc.err, tc.sentinel) {
				t.Fatalf("errors.Is(%v, %v) = false, want true", tc.err, tc.sentinel)
			}
			for _, s := range sentinels {
				if s != tc.sentinel && errors.Is(tc.err, s) {
					t.Fatalf("%v falsely matched %v", tc.err, s)
				}
			}
			if tc.cause != nil && !errors.Is(tc.err, tc.cause) {
				t.Fatalf("errors.Is(%v, cause) = false, want true", tc.err)
			}
			msg := tc.err.Error()
			for _, sub := range tc.wantSubs {
				if !strings.Contains(msg, sub) {
					t.Fatalf("Error() = %q, missing substring %q", msg, sub)
				}
			}
		})
	}
}

func TestErrorsFormattingProperty(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		path := rapid.String().Draw(rt, "path")
		field := rapid.String().Draw(rt, "field")
		val := rapid.String().Draw(rt, "val")
		reason := rapid.String().Draw(rt, "reason")
		exts := rapid.SliceOf(rapid.String()).Draw(rt, "exts")

		errs := []struct {
			err  error
			kind gitdir.ErrorKind
		}{
			{&gitdir.UnknownExtensionError{Path: path, Version: 1, Extensions: exts}, gitdir.ErrUnknownExtension},
			{&gitdir.InvalidRepositoryInputError{Path: path, Field: field, Value: val, Reason: reason}, gitdir.ErrInvalidRepositoryInput},
			{&gitdir.LocationOccupiedError{Path: path, Reason: reason}, gitdir.ErrLocationOccupied},
			{&gitdir.CreationCleanupRefusedError{Path: path, Check: field, Reason: reason}, gitdir.ErrCreationCleanupRefused},
			{&gitdir.CorruptError{Path: path, Offset: 4, Field: field, Reason: reason}, gitdir.ErrCorrupt},
			{&gitdir.InvalidWorktreeInputError{ID: field, Path: path, Field: field, Value: val, Reason: reason}, gitdir.ErrInvalidWorktreeInput},
			{&gitdir.WorktreeLocationMismatchError{StoragePath: path, ExpectedRegDir: val, ExpectedID: field, ObservedDotGit: reason}, gitdir.ErrWorktreeLocationMismatch},
			{&gitdir.WorktreeHasSubmodulesError{ID: field, RegDir: path, SubmodulePaths: exts}, gitdir.ErrWorktreeHasSubmodules},
			{&gitdir.StorageFailureError{Path: path, Op: field, ID: val, RemovedPaths: exts, RetainedPaths: exts}, gitdir.ErrStorageFailure},
			{&gitdir.OutcomeUnknownError{Path: path, SecondaryPath: val, Op: field, ID: val, MarkerState: reason, BacklinkState: reason, Completed: exts}, gitdir.ErrOutcomeUnknown},
		}
		for _, item := range errs {
			ke, ok := item.err.(interface{ Kind() gitdir.ErrorKind })
			if !ok || ke.Kind() != item.kind {
				rt.Fatalf("%T.Kind() = %q, want %q", item.err, ke.Kind(), item.kind)
			}
			if item.err.Error() == "" {
				rt.Fatalf("%T.Error() returned empty string", item.err)
			}
			if !errors.Is(item.err, item.kind) {
				rt.Fatalf("%T did not match %v", item.err, item.kind)
			}
		}
	})
}
