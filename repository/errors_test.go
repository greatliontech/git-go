package repository_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestErrorKindsAndStructuredData(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-kinds",
		"REQ-repository-error-data",
		"REQ-repository-admission-lifecycle",
		"REQ-config-identity-error",
	)

	sentinels := []repository.ErrorKind{
		repository.ErrCheckedOutBranch,
		repository.ErrUnheldTarget,
		repository.ErrInconsistentParts,
		repository.ErrMissingContext,
		repository.ErrRepositoryExists,
		repository.ErrNoRepository,
		repository.ErrPublicationDenied,
		repository.ErrUnsupportedFormat,
	}

	crossSentinels := []error{
		object.ErrNotFound,
		object.ErrCorrupt,
		object.ErrStorageFailure,
		object.ErrCapabilityUnavailable,
		object.ErrFormatMismatch,
		reference.ErrNotExist,
		reference.ErrInvalidName,
		reference.ErrInvalidNewValue,
		reference.ErrHookRefused,
		index.ErrCorrupt,
		worktree.ErrOutsideRoot,
	}

	for i, a := range sentinels {
		if a.Error() == "" || !strings.HasPrefix(a.Error(), "repository: ") || a.String() != a.Error() {
			t.Fatalf("unexpected sentinel Error()/String() %q / %q", a.Error(), a.String())
		}
		for j, b := range sentinels {
			if i != j && errors.Is(a, b) {
				t.Fatalf("sentinel %q falsely matched %q", a, b)
			}
		}
		for _, cross := range crossSentinels {
			if errors.Is(a, cross) || errors.Is(cross, a) {
				t.Fatalf("sentinel %q falsely matched cross-domain %v", a, cross)
			}
		}
	}

	id := sampleID(object.SHA1, 0x42)
	upd := reference.Update{
		Name: reference.MustNewName("refs/heads/main"),
		New:  reference.SetDirect(id),
	}
	causeSentinel := errors.New("custom-policy-cause")

	cases := []struct {
		err      error
		nilErr   error
		wantKind repository.ErrorKind
		wantSub  string
	}{
		{
			err: &repository.CheckedOutBranchError{
				Update:       upd,
				WorktreeID:   "wt1",
				WorktreePath: "/worktrees/wt1",
				Reason:       "active branch",
			},
			nilErr:   (*repository.CheckedOutBranchError)(nil),
			wantKind: repository.ErrCheckedOutBranch,
			wantSub:  "wt1",
		},
		{
			err: &repository.UnheldTargetError{
				Update: upd,
				Target: id,
			},
			nilErr:   (*repository.UnheldTargetError)(nil),
			wantKind: repository.ErrUnheldTarget,
			wantSub:  id.String(),
		},
		{
			err: &repository.InconsistentPartsError{
				Part:           "references",
				ExpectedFormat: object.SHA1,
				ActualFormat:   object.SHA256,
				Reason:         "format mismatch",
			},
			nilErr:   (*repository.InconsistentPartsError)(nil),
			wantKind: repository.ErrInconsistentParts,
			wantSub:  "references",
		},
		{
			err: &repository.MissingContextError{
				Operation: "commit",
				Missing:   "HEAD",
			},
			nilErr:   (*repository.MissingContextError)(nil),
			wantKind: repository.ErrMissingContext,
			wantSub:  "HEAD",
		},
		{
			err: &repository.ExistsError{
				Location: "/repo",
				Part:     "HEAD",
			},
			nilErr:   (*repository.ExistsError)(nil),
			wantKind: repository.ErrRepositoryExists,
			wantSub:  "/repo",
		},
		{
			err: &repository.NoRepositoryError{
				Location: "/missing",
				Part:     "HEAD",
			},
			nilErr:   (*repository.NoRepositoryError)(nil),
			wantKind: repository.ErrNoRepository,
			wantSub:  "/missing",
		},
		{
			err: &repository.PublicationDeniedError{
				Operation: "update",
				Names:     []reference.Name{reference.MustNewName("refs/heads/main")},
				Reason:    "frozen branch",
				Cause:     causeSentinel,
			},
			nilErr:   (*repository.PublicationDeniedError)(nil),
			wantKind: repository.ErrPublicationDenied,
			wantSub:  "frozen branch",
		},
		{
			err: &repository.UnsupportedFormatError{
				Location:    "local-config",
				Line:        12,
				Declaration: "extensions.compatObjectFormat",
				Value:       "md5",
				Version:     1,
				HasVersion:  true,
				Reason:      "unknown hash",
			},
			nilErr:   (*repository.UnsupportedFormatError)(nil),
			wantKind: repository.ErrUnsupportedFormat,
			wantSub:  "extensions.compatObjectFormat",
		},
	}

	type kindedError interface {
		error
		Kind() repository.ErrorKind
	}
	for _, tc := range cases {
		ke, ok := tc.err.(kindedError)
		if !ok || ke.Kind() != tc.wantKind {
			t.Fatalf("%T.Kind() = %q, want %q", tc.err, ke.Kind(), tc.wantKind)
		}
		nilKE, ok := tc.nilErr.(kindedError)
		if !ok || nilKE.Kind() != "" {
			t.Fatalf("typed-nil %T.Kind() = %q, want empty", tc.nilErr, nilKE.Kind())
		}
		if !errors.Is(tc.err, tc.wantKind) {
			t.Fatalf("%T did not match %v", tc.err, tc.wantKind)
		}
		for _, k := range sentinels {
			if k != tc.wantKind && errors.Is(tc.err, k) {
				t.Fatalf("%T falsely matched %v", tc.err, k)
			}
		}
		for _, cross := range crossSentinels {
			if errors.Is(tc.err, cross) {
				t.Fatalf("%T falsely matched cross-domain %v", tc.err, cross)
			}
		}
		if !strings.Contains(tc.err.Error(), tc.wantSub) {
			t.Fatalf("%T.Error() = %q, missing %q", tc.err, tc.err.Error(), tc.wantSub)
		}
		if tc.nilErr.Error() != "<nil>" {
			t.Fatalf("typed-nil %T.Error() = %q, want <nil>", tc.nilErr, tc.nilErr.Error())
		}
		if errors.Is(tc.nilErr, tc.wantKind) {
			t.Fatalf("typed-nil %T falsely matched %v", tc.nilErr, tc.wantKind)
		}
	}

	var nilPub *repository.PublicationDeniedError
	if nilPub.Unwrap() != nil {
		t.Fatalf("typed-nil PublicationDeniedError.Unwrap() = %v, want nil", nilPub.Unwrap())
	}
	pubErr := &repository.PublicationDeniedError{
		Operation: "update",
		Names:     []reference.Name{reference.MustNewName("refs/heads/main")},
		Cause:     causeSentinel,
	}
	if !errors.Is(pubErr, causeSentinel) {
		t.Fatalf("PublicationDeniedError did not unwrap Cause")
	}

	// Exercise alternate formatting branches on structured errors.
	altFormatCases := []error{
		&repository.CheckedOutBranchError{Update: upd, WorktreePath: "/wt"},
		&repository.CheckedOutBranchError{Update: upd},
		&repository.InconsistentPartsError{Part: "objects", ExpectedFormat: object.SHA1, ActualFormat: object.SHA256},
		&repository.InconsistentPartsError{Reason: "mismatch"},
		&repository.InconsistentPartsError{Part: "objects"},
		&repository.InconsistentPartsError{},
		&repository.MissingContextError{Missing: "worktree"},
		&repository.MissingContextError{},
		&repository.ExistsError{Location: "/r"},
		&repository.ExistsError{Part: "refs"},
		&repository.ExistsError{},
		&repository.NoRepositoryError{Location: "/r"},
		&repository.NoRepositoryError{Part: "HEAD"},
		&repository.NoRepositoryError{},
		&repository.PublicationDeniedError{Operation: "update", Cause: causeSentinel},
		&repository.PublicationDeniedError{Names: []reference.Name{reference.MustNewName("HEAD")}, Reason: "no"},
		&repository.PublicationDeniedError{Reason: "no"},
		&repository.PublicationDeniedError{},
		&repository.UnsupportedFormatError{Location: "local-config", HasVersion: true, Version: 99, Reason: "bad version"},
		&repository.UnsupportedFormatError{Declaration: "extensions.unknown", Value: "true"},
		&repository.UnsupportedFormatError{Declaration: "extensions.unknown"},
		&repository.UnsupportedFormatError{Reason: "unsupported"},
		&repository.UnsupportedFormatError{},
	}
	for _, e := range altFormatCases {
		if !strings.HasPrefix(e.Error(), "repository:") {
			t.Fatalf("unexpected Error() prefix on %#v: %q", e, e.Error())
		}
	}
}

func TestErrorsRapidDistinctness(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		refStr := "refs/heads/" + rapid.StringMatching(`[a-z][a-z0-9-]{0,12}`).Draw(rt, "branch")
		wtID := rapid.StringMatching(`[a-z0-9_-]{0,10}`).Draw(rt, "wtID")
		wtPath := rapid.StringMatching(`/[a-z0-9/_-]{0,16}`).Draw(rt, "wtPath")
		reason := rapid.StringMatching(`[a-zA-Z0-9 ._-]{0,20}`).Draw(rt, "reason")
		seed := rapid.Byte().Draw(rt, "seed")
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")

		id := sampleID(format, seed)
		u := reference.Update{
			Name: reference.MustNewName(refStr),
			New:  reference.SetDirect(id),
		}

		coErr := &repository.CheckedOutBranchError{
			Update:       u,
			WorktreeID:   wtID,
			WorktreePath: wtPath,
			Reason:       reason,
		}
		uhErr := &repository.UnheldTargetError{
			Update: u,
			Target: id,
		}
		if !errors.Is(coErr, repository.ErrCheckedOutBranch) || errors.Is(coErr, repository.ErrUnheldTarget) {
			rt.Fatalf("unexpected CheckedOutBranchError matching: %v", coErr)
		}
		if !errors.Is(uhErr, repository.ErrUnheldTarget) || errors.Is(uhErr, repository.ErrCheckedOutBranch) {
			rt.Fatalf("unexpected UnheldTargetError matching: %v", uhErr)
		}
	})
}
