package remote_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestRemoteErrorTypesNilSafetyAndRedaction(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-remote-operation-outcomes",
		"REQ-remote-errors",
	)

	var nilRefused *remote.ChangeRefusedError
	if nilRefused.Kind() != "" || nilRefused.Error() != string(remote.ErrChangeRefused) || nilRefused.Is(remote.ErrChangeRefused) || nilRefused.Unwrap() != nil || nilRefused.Sanitized() != nil {
		t.Fatalf("nil ChangeRefusedError methods misbehaved")
	}

	var nilApp *remote.ApplicationRefusedError
	if nilApp.Kind() != "" || nilApp.Error() != string(remote.ErrApplicationRefused) || nilApp.Is(remote.ErrApplicationRefused) || nilApp.Unwrap() != nil || nilApp.Sanitized() != nil {
		t.Fatalf("nil ApplicationRefusedError methods misbehaved")
	}

	cause := errors.New("https://alice:topsecret@example.com/repo.git failed")
	rcErr := &remote.ChangeRefusedError{
		Remote:      "https://alice:topsecret@example.com/repo.git?token=xyz",
		Source:      "refs/heads/main",
		Destination: reference.MustNewName("refs/remotes/origin/main"),
		Reason:      "non-fast-forward from https://alice:topsecret@example.com/repo.git",
		Cause:       cause,
	}
	if rcErr.Kind() != remote.ErrChangeRefused || rcErr.Kind().String() != string(remote.ErrChangeRefused) || !errors.Is(rcErr, remote.ErrChangeRefused) || !errors.Is(rcErr, cause) {
		t.Fatalf("errors.Is mismatch on ChangeRefusedError")
	}
	for _, rendered := range []string{rcErr.Error(), fmt.Sprintf("%#v", rcErr)} {
		if strings.Contains(rendered, "topsecret") || strings.Contains(rendered, "xyz") {
			t.Fatalf("secret leaked in rendered ChangeRefusedError: %q", rendered)
		}
	}

	refCause1 := &remote.ChangeRefusedError{
		Remote:      "https://bob:hunter2@example.com/repo.git",
		Source:      "refs/heads/main",
		Destination: reference.MustNewName("refs/remotes/origin/main"),
		Reason:      "non-fast-forward",
	}
	refCause2 := errors.New("custom validator refusal")
	appErr := &remote.ApplicationRefusedError{
		Phase:  "apply",
		Remote: "https://bob:hunter2@example.com/repo.git",
		Atomic: true,
		Refusals: []remote.RefusalRecord{
			{
				Source:      "refs/heads/main",
				Destination: reference.MustNewName("refs/remotes/origin/main"),
				Reason:      "non-fast-forward",
				Cause:       refCause1,
			},
			{
				Source:      "refs/heads/skip-nil",
				Destination: reference.MustNewName("refs/remotes/origin/skip-nil"),
				Reason:      "no-cause",
			},
			{
				Source:      "refs/heads/topic",
				Destination: reference.MustNewName("refs/remotes/origin/topic"),
				Reason:      "validator refused",
				Cause:       refCause2,
			},
		},
		Reason: "atomic fetch refused on https://bob:hunter2@example.com/repo.git",
	}
	if appErr.Kind() != remote.ErrApplicationRefused ||
		!errors.Is(appErr, remote.ErrApplicationRefused) ||
		!errors.Is(appErr, remote.ErrChangeRefused) ||
		!errors.Is(appErr, refCause2) {
		t.Fatalf("errors.Is/Unwrap mismatch on ApplicationRefusedError")
	}
	var unwrappedRC *remote.ChangeRefusedError
	if !errors.As(appErr, &unwrappedRC) {
		t.Fatalf("expected errors.As(*ChangeRefusedError) through ApplicationRefusedError.Unwrap")
	}
	for _, rendered := range []string{appErr.Error(), fmt.Sprintf("%#v", appErr)} {
		if strings.Contains(rendered, "hunter2") {
			t.Fatalf("secret leaked in rendered ApplicationRefusedError: %q", rendered)
		}
	}
}
