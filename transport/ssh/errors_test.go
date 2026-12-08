package ssh_test

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/transport"
	tssh "github.com/greatliontech/git-go/transport/ssh"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestSSHErrorSentinelsNilSafetyAndUnwrapping(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-ssh-host-key",
		"REQ-carrier-outcomes",
		"REQ-carrier-error-data",
	)

	var nilHK *tssh.HostKeyRejectedError
	if nilHK.Kind() != "" || nilHK.Error() != tssh.ErrHostKeyRejected.Error() || nilHK.Is(tssh.ErrHostKeyRejected) || nilHK.Unwrap() != nil || nilHK.GoString() == "" {
		t.Fatalf("nil HostKeyRejectedError violated nil safety")
	}

	var nilAuth *tssh.AuthError
	if nilAuth.Kind() != "" || nilAuth.Error() != tssh.ErrAuthenticationFailed.Error() || nilAuth.Is(tssh.ErrAuthenticationFailed) || nilAuth.Unwrap() != nil || nilAuth.GoString() == "" {
		t.Fatalf("nil AuthError violated nil safety")
	}

	var nilAgent *tssh.AgentError
	if nilAgent.Kind() != "" || nilAgent.Error() != tssh.ErrAgentUnavailable.Error() || nilAgent.Is(tssh.ErrAgentUnavailable) || nilAgent.Unwrap() != nil || nilAgent.GoString() == "" {
		t.Fatalf("nil AgentError violated nil safety")
	}

	hk := &tssh.HostKeyRejectedError{
		Host:         "git.example.com",
		RemoteAddr:   "192.0.2.1:22",
		KeyAlgorithm: "ssh-ed25519",
		Fingerprint:  "SHA256:test",
		Reason:       "mismatch on ssh://alice:topsecret@git.example.com/repo.git",
		Cause:        io.ErrUnexpectedEOF,
	}
	if hk.Kind() != tssh.ErrHostKeyRejected || !errors.Is(hk, tssh.ErrHostKeyRejected) ||
		!errors.Is(hk, transport.ErrServerUnverified) ||
		!errors.Is(hk, credential.ErrServerUnverified) ||
		!errors.Is(hk, io.ErrUnexpectedEOF) ||
		errors.Is(hk, tssh.ErrAuthenticationFailed) {
		t.Fatalf("HostKeyRejectedError Is/Unwrap mismatch: %v", hk)
	}
	if strings.Contains(hk.Error(), "topsecret") || strings.Contains(fmt.Sprintf("%#v", hk), "topsecret") {
		t.Fatalf("HostKeyRejectedError leaked inline URL secret: %q / %#v", hk.Error(), hk)
	}
	if (&tssh.HostKeyRejectedError{Host: "h", Reason: "r"}).Error() == "" || (&tssh.HostKeyRejectedError{Reason: "r"}).Error() == "" || (&tssh.HostKeyRejectedError{}).Error() != tssh.ErrHostKeyRejected.Error() {
		t.Fatalf("HostKeyRejectedError formatting branches failed")
	}

	au := &tssh.AuthError{
		Host:   "git.example.com",
		User:   "git",
		Reason: "publickey denied at https://bob:s3cr3t@git.example.com/key",
		Cause:  io.EOF,
	}
	if au.Kind() != tssh.ErrAuthenticationFailed || !errors.Is(au, tssh.ErrAuthenticationFailed) || !errors.Is(au, io.EOF) || errors.Is(au, tssh.ErrAgentUnavailable) {
		t.Fatalf("AuthError Is/Unwrap mismatch: %v", au)
	}
	if strings.Contains(au.Error(), "s3cr3t") || strings.Contains(fmt.Sprintf("%#v", au), "s3cr3t") {
		t.Fatalf("AuthError leaked inline URL secret: %q / %#v", au.Error(), au)
	}
	if (&tssh.AuthError{Host: "h", Reason: "r"}).Error() == "" || (&tssh.AuthError{Reason: "r"}).Error() == "" || (&tssh.AuthError{}).Error() != tssh.ErrAuthenticationFailed.Error() {
		t.Fatalf("AuthError formatting branches failed")
	}

	ag := &tssh.AgentError{
		Op:     "sign",
		Reason: "socket closed for https://carol:agentsecret@agent.example/sock",
		Cause:  io.ErrClosedPipe,
	}
	if ag.Kind() != tssh.ErrAgentUnavailable || !errors.Is(ag, tssh.ErrAgentUnavailable) || !errors.Is(ag, io.ErrClosedPipe) || errors.Is(ag, tssh.ErrHostKeyRejected) {
		t.Fatalf("AgentError Is/Unwrap mismatch: %v", ag)
	}
	if strings.Contains(ag.Error(), "agentsecret") || strings.Contains(fmt.Sprintf("%#v", ag), "agentsecret") {
		t.Fatalf("AgentError leaked inline URL secret: %q / %#v", ag.Error(), ag)
	}
	if (&tssh.AgentError{Reason: "r"}).Error() == "" || (&tssh.AgentError{}).Error() != tssh.ErrAgentUnavailable.Error() {
		t.Fatalf("AgentError formatting branches failed")
	}
}
