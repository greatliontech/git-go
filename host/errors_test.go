package host_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestUntrustedErrorAndSentinelDistinctness(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-host-trust-refused",
		"REQ-host-kinds",
		"REQ-host-truthful",
		"REQ-host-error-data",
	)

	if got := host.ErrUntrusted.Error(); got != "host: untrusted repository" {
		t.Fatalf("ErrUntrusted.Error() = %q, want %q", got, "host: untrusted repository")
	}

	otherSentinels := []error{
		host.ErrProgramRefused,
		config.ErrInvalidKey,
		config.ErrInvalidPattern,
		config.ErrInvalidConfig,
		config.ErrConflict,
		config.ErrStorageFailure,
		fsio.ErrBrokenFence,
		lockfile.ErrLockHeld,
		lockfile.ErrBrokenFence,
		lockfile.ErrStorageFailure,
		lockfile.ErrOutcomeUnknown,
		object.ErrNotFound,
		object.ErrUnexpectedObjectType,
		context.Canceled,
		context.DeadlineExceeded,
		os.ErrNotExist,
	}
	for _, other := range otherSentinels {
		if errors.Is(host.ErrUntrusted, other) || errors.Is(other, host.ErrUntrusted) {
			t.Fatalf("ErrUntrusted unexpectedly matched %v", other)
		}
	}

	cause := errors.New("ownership probe failed")
	untrustedErr := &host.UntrustedError{
		Path:   "/foreign/repo",
		Reason: "detected dubious ownership in repository",
		Cause:  cause,
	}
	if untrustedErr.Kind() != host.ErrUntrusted || (*host.UntrustedError)(nil).Kind() != "" || (*host.ProgramRefusedError)(nil).Kind() != "" {
		t.Fatal("UntrustedError/ProgramRefusedError Kind() mismatch")
	}
	if !errors.Is(untrustedErr, host.ErrUntrusted) {
		t.Fatal("errors.Is(untrustedErr, ErrUntrusted) = false, want true")
	}
	if !errors.Is(untrustedErr, cause) {
		t.Fatal("errors.Is(untrustedErr, cause) = false, want true")
	}
	if got := untrustedErr.Unwrap(); got != cause {
		t.Fatalf("untrustedErr.Unwrap() = %v, want %v", got, cause)
	}
	for _, other := range otherSentinels {
		if errors.Is(untrustedErr, other) {
			t.Fatalf("untrustedErr unexpectedly matched %v", other)
		}
	}
	msg := untrustedErr.Error()
	if !strings.HasPrefix(msg, "host: ") ||
		!strings.Contains(msg, `"/foreign/repo"`) ||
		!strings.Contains(msg, "detected dubious ownership in repository") {
		t.Fatalf("untrustedErr.Error() = %q", msg)
	}

	untrustedNoReason := &host.UntrustedError{Path: "/foreign/repo"}
	if want := `host: untrusted repository at "/foreign/repo"`; untrustedNoReason.Error() != want {
		t.Fatalf("untrustedNoReason.Error() = %q, want %q", untrustedNoReason.Error(), want)
	}
	if untrustedNoReason.Unwrap() != nil {
		t.Fatalf("untrustedNoReason.Unwrap() = %v, want nil", untrustedNoReason.Unwrap())
	}

	// Typed-nil pointer receiver safety.
	var nilErr *host.UntrustedError
	if got := nilErr.Error(); got != "<nil>" {
		t.Fatalf("nil UntrustedError.Error() = %q, want <nil>", got)
	}
	if nilErr.Is(host.ErrUntrusted) {
		t.Fatal("nil UntrustedError.Is(ErrUntrusted) = true, want false")
	}
	if nilErr.Unwrap() != nil {
		t.Fatalf("nil UntrustedError.Unwrap() = %v, want nil", nilErr.Unwrap())
	}
	var boxedNil error = nilErr
	if errors.Is(boxedNil, host.ErrUntrusted) {
		t.Fatal("errors.Is(boxedNil, ErrUntrusted) = true, want false")
	}
}

func TestProgramRefusedErrorAndSentinelDistinctness(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-host-program-refused",
		"REQ-host-kinds",
		"REQ-host-truthful",
		"REQ-host-error-data",
	)

	if got := host.ErrProgramRefused.Error(); got != "host: program refused" {
		t.Fatalf("ErrProgramRefused.Error() = %q, want %q", got, "host: program refused")
	}
	if !host.ErrProgramRefused.IsProgramRefusal() || host.ErrUntrusted.IsProgramRefusal() {
		t.Fatal("ErrorKind.IsProgramRefusal() mismatch")
	}

	otherSentinels := []error{
		host.ErrUntrusted,
		config.ErrInvalidKey,
		config.ErrInvalidPattern,
		config.ErrInvalidConfig,
		config.ErrConflict,
		config.ErrStorageFailure,
		context.Canceled,
		context.DeadlineExceeded,
		os.ErrNotExist,
	}
	for _, other := range otherSentinels {
		if errors.Is(host.ErrProgramRefused, other) || errors.Is(other, host.ErrProgramRefused) {
			t.Fatalf("ErrProgramRefused unexpectedly matched %v", other)
		}
	}

	cause := errors.New("policy rejected subprocess")
	withFileOrigin := &host.ProgramRefusedError{
		Program: "gpg",
		Role:    host.RoleSigner,
		Args:    []string{"--status-fd=2", "-bsau"},
		Origin:  config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: ".git/config", Line: 7},
		Cause:   cause,
	}
	if !errors.Is(withFileOrigin, host.ErrProgramRefused) {
		t.Fatalf("errors.Is(withFileOrigin, ErrProgramRefused) = false, want true")
	}
	if !withFileOrigin.IsProgramRefusal() {
		t.Fatal("withFileOrigin.IsProgramRefusal() = false, want true")
	}
	var refusalIface interface{ IsProgramRefusal() bool } = withFileOrigin
	if !refusalIface.IsProgramRefusal() {
		t.Fatal("interface IsProgramRefusal() on non-nil ProgramRefusedError = false, want true")
	}
	if !errors.Is(withFileOrigin, cause) {
		t.Fatalf("errors.Is(withFileOrigin, cause) = false, want true")
	}
	if got := withFileOrigin.Unwrap(); got != cause {
		t.Fatalf("withFileOrigin.Unwrap() = %v, want %v", got, cause)
	}
	for _, other := range otherSentinels {
		if errors.Is(withFileOrigin, other) {
			t.Fatalf("withFileOrigin unexpectedly matched %v", other)
		}
	}
	msg := withFileOrigin.Error()
	if !strings.HasPrefix(msg, "host: ") ||
		!strings.Contains(msg, `"gpg"`) ||
		!strings.Contains(msg, `"signer"`) ||
		!strings.Contains(msg, "file:.git/config") {
		t.Fatalf("withFileOrigin.Error() = %q", msg)
	}

	withUnknownKindOrigin := &host.ProgramRefusedError{
		Program: "custom-cred",
		Role:    host.RoleCredentialHelper,
		Origin:  config.Origin{Kind: config.OriginKindUnknown, Name: "cli-option"},
	}
	if want := `host: program "custom-cred" refused for role "credential-helper" (from cli-option)`; withUnknownKindOrigin.Error() != want {
		t.Fatalf("withUnknownKindOrigin.Error() = %q, want %q", withUnknownKindOrigin.Error(), want)
	}

	noOrigin := &host.ProgramRefusedError{
		Program: "ssh",
		Role:    host.RoleSSH,
	}
	if want := `host: program "ssh" refused for role "ssh"`; noOrigin.Error() != want {
		t.Fatalf("noOrigin.Error() = %q, want %q", noOrigin.Error(), want)
	}
	if noOrigin.Unwrap() != nil {
		t.Fatalf("noOrigin.Unwrap() = %v, want nil", noOrigin.Unwrap())
	}

	// Typed-nil pointer receiver safety.
	var nilErr *host.ProgramRefusedError
	if got := nilErr.Error(); got != "<nil>" {
		t.Fatalf("nil ProgramRefusedError.Error() = %q, want <nil>", got)
	}
	if nilErr.Is(host.ErrProgramRefused) {
		t.Fatal("nil ProgramRefusedError.Is(ErrProgramRefused) = true, want false")
	}
	if nilErr.Unwrap() != nil {
		t.Fatalf("nil ProgramRefusedError.Unwrap() = %v, want nil", nilErr.Unwrap())
	}
	if nilErr.IsProgramRefusal() {
		t.Fatal("nil ProgramRefusedError.IsProgramRefusal() = true, want false")
	}
	var boxedNil error = nilErr
	if errors.Is(boxedNil, host.ErrProgramRefused) {
		t.Fatal("errors.Is(boxedNil, ErrProgramRefused) = true, want false")
	}
	if r, ok := boxedNil.(interface{ IsProgramRefusal() bool }); !ok || r.IsProgramRefusal() {
		t.Fatalf("boxedNil IsProgramRefusal() = (ok=%v, refusal=%v), want (true, false)", ok, ok && r.IsProgramRefusal())
	}
}
