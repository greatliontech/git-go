// Package remote translates .gitconfig remote stanzas, http.* and
// credential.* URL-scoped rules, protocol.* scheme policies, SSH/proxy/fd
// carrier settings, receive/upload/proc-receive/quarantine hook wiring, and
// serving, archive, and fast-import options into typed Go inputs for
// transport, transport/*, credential, and stores/credential/file.
package remote

import (
	"errors"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/credential"
)

// ErrorKind classifies structured configuration and host-translation errors in
// package remote.
type ErrorKind string

// String returns the canonical classification string of k.
func (k ErrorKind) String() string { return string(k) }

// Error returns the canonical classification string of k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrInvalidConfig indicates a malformed or rejected remote,
	// transport, HTTP, credential, hook, or archive configuration entry
	// (matching both ErrInvalidConfig and config.ErrInvalidConfig).
	ErrInvalidConfig ErrorKind = "invalid remote configuration"
)

// InvalidConfigError reports an invalid configuration value encountered
// while translating remote, carrier, credential, serving, or archive settings.
// Secret URL components are redacted in both Error and GoString.
type InvalidConfigError struct {
	Key    string
	Value  string
	Origin config.Origin
	Reason string
	Cause  error
}

// Kind returns [ErrInvalidConfig] when e is non-nil.
func (e *InvalidConfigError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidConfig
}

// Error formats the redacted configuration failure diagnostic.
func (e *InvalidConfigError) Error() string {
	if e == nil {
		return "<nil>"
	}
	safeKey := redactConfigDiagnostic(e.Key)
	safeVal := redactConfigDiagnostic(e.Value)
	safeReason := redactConfigDiagnostic(e.Reason)
	if safeKey != "" && safeVal != "" {
		return fmt.Sprintf("config/remote: invalid %s=%q: %s", safeKey, safeVal, safeReason)
	}
	if safeKey != "" {
		return fmt.Sprintf("config/remote: invalid %s: %s", safeKey, safeReason)
	}
	return "config/remote: " + safeReason
}

// Is matches [ErrInvalidConfig] and [config.ErrInvalidConfig].
func (e *InvalidConfigError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidConfig || target == config.ErrInvalidConfig
}

// Unwrap returns the underlying cause when it does not carry unredacted inline URLs.
func (e *InvalidConfigError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// GoString formats e with secret URL fields redacted.
func (e *InvalidConfigError) GoString() string {
	if e == nil {
		return "(*remote.InvalidConfigError)(nil)"
	}
	return fmt.Sprintf("&remote.InvalidConfigError{Key:%q, Value:%q, Reason:%q}",
		redactConfigDiagnostic(e.Key), redactConfigDiagnostic(e.Value), redactConfigDiagnostic(e.Reason))
}

func redactConfigDiagnostic(raw string) string {
	if raw == "" {
		return ""
	}
	var savedURLs []string
	var b strings.Builder
	rem := raw
	for {
		idx := strings.Index(rem, "://")
		if idx < 0 {
			b.WriteString(rem)
			break
		}
		schemeStart := idx
		for schemeStart > 0 && isDiagSchemeByte(rem[schemeStart-1]) {
			schemeStart--
		}
		if schemeStart == idx || !isDiagASCIIAlpha(rem[schemeStart]) {
			b.WriteString(rem[:idx+3])
			rem = rem[idx+3:]
			continue
		}
		b.WriteString(rem[:schemeStart])
		rest := rem[schemeStart:]
		end := scanDiagnosticURLEnd(rest)
		safeURL := redactPasswordLiteral(rest[:end])
		placeholder := fmt.Sprintf("__GITGO_SAFE_URL_%d__", len(savedURLs))
		savedURLs = append(savedURLs, safeURL)
		b.WriteString(placeholder)
		rem = rest[end:]
	}
	scrubbed := credential.RedactText(b.String())
	for i, safeURL := range savedURLs {
		placeholder := fmt.Sprintf("__GITGO_SAFE_URL_%d__", i)
		scrubbed = strings.ReplaceAll(scrubbed, placeholder, safeURL)
	}
	return scrubbed
}

func scanDiagnosticURLEnd(s string) int {
	i := 0
	for i < len(s) {
		if strings.HasPrefix(s[i:], "<redacted>") {
			i += len("<redacted>")
			continue
		}
		c := s[i]
		if c <= ' ' || c == '"' || c == '\'' || c == '<' || c == '>' || c == ')' || c == ']' || c == '}' || c == ',' || c == ';' {
			return i
		}
		i++
	}
	return len(s)
}

func isDiagASCIIAlpha(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isDiagSchemeByte(c byte) bool {
	return isDiagASCIIAlpha(c) || (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.'
}

func wrapConversionErr(key string, val string, origin config.Origin, reason string, cause error) error {
	if errors.Is(cause, ErrInvalidConfig) {
		return cause
	}
	return &InvalidConfigError{
		Key:    redactConfigDiagnostic(key),
		Value:  redactConfigDiagnostic(val),
		Origin: origin,
		Reason: redactConfigDiagnostic(reason),
		Cause:  cause,
	}
}
