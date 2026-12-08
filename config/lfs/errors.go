// Package lfs translates Git .gitconfig and in-tree .lfsconfig settings
// (lfs.*, filter.lfs.*, remote.*, and url.<base>.insteadOf) into typed Go
// options, remote selection, endpoint discovery, storage-root resolution,
// Negotiate SPNEGO host wiring, and custom or standalone transfer-agent
// selection for lfs, lfs/http, lfs/ssh, and porcelain/lfs.
package lfs

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/lfs"
)

// ErrorKind classifies errors originating in `config/lfs`.
type ErrorKind string

const (
	// ErrInvalidConfig indicates an invalid or conflicting LFS configuration
	// setting.
	ErrInvalidConfig ErrorKind = "config/lfs: invalid lfs configuration"
)

// String returns the canonical string form of k.
func (k ErrorKind) String() string { return k.Error() }

// Error returns the canonical sentinel message for k.
func (k ErrorKind) Error() string {
	if k == "" {
		return "config/lfs: unspecified error"
	}
	return string(k)
}

// InvalidConfigError reports an invalid LFS configuration value with
// URL/credential secrets redacted.
type InvalidConfigError struct {
	Key    string
	Value  string
	Reason string
	Origin config.Origin
	Cause  error
}

// Kind returns [ErrInvalidConfig], or "" when e is nil.
func (e *InvalidConfigError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidConfig
}

// Error formats e with any embedded credentials redacted.
func (e *InvalidConfigError) Error() string {
	if e == nil {
		return "<nil>"
	}
	var b strings.Builder
	b.WriteString("config/lfs: invalid lfs configuration")
	if e.Key != "" {
		b.WriteString(" for ")
		b.WriteString(lfs.RedactDiagnostic(e.Key))
	}
	if e.Value != "" {
		b.WriteString(" (value=")
		b.WriteString(strconv.Quote(lfs.RedactEndpoint(e.Value)))
		b.WriteByte(')')
	}
	if e.Reason != "" {
		b.WriteString(": ")
		b.WriteString(lfs.RedactDiagnostic(e.Reason))
	} else if e.Cause != nil {
		b.WriteString(": ")
		b.WriteString(lfs.RedactDiagnostic(e.Cause.Error()))
	}
	return b.String()
}

// GoString formats e with secrets redacted.
func (e *InvalidConfigError) GoString() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("&InvalidConfigError{Key:%q, Reason:%q}", lfs.RedactDiagnostic(e.Key), lfs.RedactDiagnostic(e.Reason))
}

// Is reports whether target matches [ErrInvalidConfig] or [config.ErrInvalidConfig].
func (e *InvalidConfigError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidConfig || target == config.ErrInvalidConfig
}

// Unwrap returns the redacted underlying cause.
func (e *InvalidConfigError) Unwrap() error {
	if e == nil {
		return nil
	}
	return credential.RedactError(e.Cause)
}
