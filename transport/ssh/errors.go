// Package ssh implements the in-process Git SSH transport carrier, server
// channel adapter, host-key verifiers, and SSH-agent authentication provider
// over [golang.org/x/crypto/ssh] without coupling core transport codecs to
// external cryptographic dependencies.
package ssh

import (
	"fmt"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// ErrorKind classifies structured failures originating in package ssh.
type ErrorKind string

// Error returns the canonical sentinel string for k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrHostKeyRejected reports missing or rejected SSH server host-key
	// verification before any Git service channel is opened.
	ErrHostKeyRejected ErrorKind = "transport/ssh: host key rejected"

	// ErrAuthenticationFailed reports failed SSH client authentication or
	// unusable authentication material.
	ErrAuthenticationFailed ErrorKind = "transport/ssh: authentication failed"

	// ErrAgentUnavailable reports an unavailable or failing SSH agent endpoint.
	ErrAgentUnavailable ErrorKind = "transport/ssh: ssh agent unavailable"
)

// HostKeyRejectedError reports that an SSH peer's host key was rejected or no
// [HostKeyVerifier] was configured.
type HostKeyRejectedError struct {
	Host         string
	RemoteAddr   string
	KeyAlgorithm string
	Fingerprint  string
	Reason       string
	Cause        error
}

// Kind returns [ErrHostKeyRejected], or "" when e is nil.
func (e *HostKeyRejectedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrHostKeyRejected
}

// Error formats the sanitized host, key algorithm, and rejection reason.
func (e *HostKeyRejectedError) Error() string {
	if e == nil {
		return ErrHostKeyRejected.Error()
	}
	reason := urlpolicy.RedactInlineURLs(e.Reason)
	host := urlpolicy.RedactInlineURLs(e.Host)
	if host != "" && e.KeyAlgorithm != "" && reason != "" {
		return fmt.Sprintf("ssh host key rejected for %s (%s): %s", host, e.KeyAlgorithm, reason)
	}
	if host != "" && reason != "" {
		return fmt.Sprintf("ssh host key rejected for %s: %s", host, reason)
	}
	if reason != "" {
		return fmt.Sprintf("ssh host key rejected: %s", reason)
	}
	return ErrHostKeyRejected.Error()
}

// GoString formats e with Host and Reason sanitized via [urlpolicy.RedactInlineURLs].
func (e *HostKeyRejectedError) GoString() string {
	if e == nil {
		return "(*ssh.HostKeyRejectedError)(nil)"
	}
	return fmt.Sprintf("&ssh.HostKeyRejectedError{Host:%q, RemoteAddr:%q, KeyAlgorithm:%q, Fingerprint:%q, Reason:%q}",
		urlpolicy.RedactInlineURLs(e.Host), e.RemoteAddr, e.KeyAlgorithm, e.Fingerprint, urlpolicy.RedactInlineURLs(e.Reason))
}

// Is reports whether target matches [ErrHostKeyRejected], [transport.ErrServerUnverified],
// or [credential.ErrServerUnverified].
func (e *HostKeyRejectedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrHostKeyRejected ||
		target == transport.ErrServerUnverified ||
		target == credential.ErrServerUnverified
}

// Unwrap returns e.Cause, or nil when e is nil.
func (e *HostKeyRejectedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// AuthError reports a failure preparing or completing SSH authentication.
type AuthError struct {
	Host   string
	User   string
	Reason string
	Cause  error
}

// Kind returns [ErrAuthenticationFailed], or "" when e is nil.
func (e *AuthError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrAuthenticationFailed
}

// Error formats the sanitized user, host, and SSH authentication failure reason.
func (e *AuthError) Error() string {
	if e == nil {
		return ErrAuthenticationFailed.Error()
	}
	reason := urlpolicy.RedactInlineURLs(e.Reason)
	host := urlpolicy.RedactInlineURLs(e.Host)
	if e.User != "" && host != "" && reason != "" {
		return fmt.Sprintf("ssh authentication failed for %s@%s: %s", e.User, host, reason)
	}
	if host != "" && reason != "" {
		return fmt.Sprintf("ssh authentication failed for %s: %s", host, reason)
	}
	if reason != "" {
		return fmt.Sprintf("ssh authentication failed: %s", reason)
	}
	return ErrAuthenticationFailed.Error()
}

// GoString formats e with Host and Reason sanitized via [urlpolicy.RedactInlineURLs].
func (e *AuthError) GoString() string {
	if e == nil {
		return "(*ssh.AuthError)(nil)"
	}
	return fmt.Sprintf("&ssh.AuthError{Host:%q, User:%q, Reason:%q}",
		urlpolicy.RedactInlineURLs(e.Host), e.User, urlpolicy.RedactInlineURLs(e.Reason))
}

// Is reports whether target is [ErrAuthenticationFailed].
func (e *AuthError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrAuthenticationFailed
}

// Unwrap returns e.Cause, or nil when e is nil.
func (e *AuthError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// AgentError reports an SSH agent connection, key-listing, or signing failure.
type AgentError struct {
	Op     string
	Reason string
	Cause  error
}

// Kind returns [ErrAgentUnavailable], or "" when e is nil.
func (e *AgentError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrAgentUnavailable
}

// Error formats the SSH agent operation and sanitized failure reason.
func (e *AgentError) Error() string {
	if e == nil {
		return ErrAgentUnavailable.Error()
	}
	reason := urlpolicy.RedactInlineURLs(e.Reason)
	if e.Op != "" && reason != "" {
		return fmt.Sprintf("ssh agent %s failed: %s", e.Op, reason)
	}
	if reason != "" {
		return fmt.Sprintf("ssh agent failed: %s", reason)
	}
	return ErrAgentUnavailable.Error()
}

// GoString formats e with Reason sanitized via [urlpolicy.RedactInlineURLs].
func (e *AgentError) GoString() string {
	if e == nil {
		return "(*ssh.AgentError)(nil)"
	}
	return fmt.Sprintf("&ssh.AgentError{Op:%q, Reason:%q}", e.Op, urlpolicy.RedactInlineURLs(e.Reason))
}

// Is reports whether target is [ErrAgentUnavailable].
func (e *AgentError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrAgentUnavailable
}

// Unwrap returns e.Cause, or nil when e is nil.
func (e *AgentError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}
