package remote_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/remote"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestInvalidConfigErrorNilGuardsMatchingAndRedaction(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-remote-credentials-in-url", "REQ-credential-redact-url")

	if remote.ErrInvalidConfig.Error() != "invalid remote configuration" {
		t.Fatalf("ErrInvalidConfig.Error() = %q", remote.ErrInvalidConfig.Error())
	}

	var nilErr *remote.InvalidConfigError
	if nilErr.Kind() != "" {
		t.Fatalf("nil.Kind() = %q, want empty", nilErr.Kind())
	}
	if nilErr.Error() != "<nil>" {
		t.Fatalf("nil.Error() = %q, want <nil>", nilErr.Error())
	}
	if nilErr.Is(remote.ErrInvalidConfig) {
		t.Fatalf("nil.Is(ErrInvalidConfig) = true, want false")
	}
	if nilErr.Unwrap() != nil {
		t.Fatalf("nil.Unwrap() = %v, want nil", nilErr.Unwrap())
	}
	if nilErr.GoString() != "(*remote.InvalidConfigError)(nil)" {
		t.Fatalf("nil.GoString() = %q", nilErr.GoString())
	}

	cause := errors.New("underlying parse failure")
	secretURL := "https://alice:top-secret-pw@example.com/repo.git?access_token=tok123#frag-secret"
	e := &remote.InvalidConfigError{
		Key:    "http.https://bob:key-secret@example.com/repo?key_tok=ktok99.sslverify",
		Value:  secretURL,
		Origin: config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: ".git/config"},
		Reason: "rejected URL https://alice:<redacted>@example.com/repo.git?access_token=tok123 and Authorization: Bearer bearer-secret-xyz",
		Cause:  cause,
	}

	if e.Kind() != remote.ErrInvalidConfig {
		t.Fatalf("e.Kind() = %q, want %q", e.Kind(), remote.ErrInvalidConfig)
	}
	if !errors.Is(e, remote.ErrInvalidConfig) {
		t.Fatalf("errors.Is(ErrInvalidConfig) = false")
	}
	if !errors.Is(e, config.ErrInvalidConfig) {
		t.Fatalf("errors.Is(config.ErrInvalidConfig) = false")
	}
	if !errors.Is(e, cause) {
		t.Fatalf("errors.Is(cause) = false")
	}

	for _, formatted := range []string{
		e.Error(),
		fmt.Sprintf("%v", e),
		fmt.Sprintf("%+v", e),
		fmt.Sprintf("%#v", e),
		e.GoString(),
	} {
		for _, secret := range []string{"top-secret-pw", "tok123", "frag-secret", "key-secret", "ktok99", "bearer-secret-xyz"} {
			if strings.Contains(formatted, secret) {
				t.Fatalf("secret %q leaked in formatted error: %q", secret, formatted)
			}
		}
		if !strings.Contains(formatted, "alice:<redacted>@example.com/repo.git") {
			t.Fatalf("expected username+<redacted> retained in formatted error: %q", formatted)
		}
	}

	keyOnly := &remote.InvalidConfigError{Key: "push.gpgSign", Reason: "invalid mode"}
	if !strings.Contains(keyOnly.Error(), "push.gpgSign") {
		t.Fatalf("keyOnly.Error() = %q", keyOnly.Error())
	}
	reasonOnly := &remote.InvalidConfigError{Reason: "plain failure"}
	if reasonOnly.Error() != "config/remote: plain failure" {
		t.Fatalf("reasonOnly.Error() = %q", reasonOnly.Error())
	}
}
