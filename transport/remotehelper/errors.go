// Package remotehelper implements Git's line-oriented remote-helper carrier
// control codecs (capabilities, option, list, list for-push, connect,
// stateless-connect, fetch, push, import, bidi-import, export, and get) and
// composed helper transfers over explicit process, object, reference,
// directory-quarantine, and marks interfaces without reading ambient
// configuration.
package remotehelper

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// ErrorKind classifies errors reported by package remotehelper via [errors.Is].
type ErrorKind string

// Error returns the string representation of k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrHelperFailure classifies helper error statuses, malformed or incomplete
	// control exchanges, failed helper starts, nonzero exits, unresolvable reported
	// tips, pending push status reports at end-of-batch, failed quarantine
	// verification checks, and exhausted helper bounds.
	ErrHelperFailure ErrorKind = "remotehelper: helper failure"
)

// HelperFailureError carries structured diagnostic and partial-outcome data for
// an [ErrHelperFailure] condition with credentials and inline URLs redacted.
type HelperFailureError struct {
	Helper        string
	Phase         string
	Record        string
	Bound         string
	Limit         int64
	Observed      int64
	ExitCode      int
	HasExitCode   bool
	FailedCheck   string
	PartialRefs   []transport.ServedRef
	PartialPush   []transport.PushCommandResult
	UncertainRefs []reference.Name
	Reason        string
	Cause         error
}

// Kind returns [ErrHelperFailure], or "" when e is nil.
func (e *HelperFailureError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrHelperFailure
}

// Error formats e with Record and Reason redacted.
func (e *HelperFailureError) Error() string {
	if e == nil {
		return ErrHelperFailure.Error()
	}
	var b strings.Builder
	b.WriteString(string(ErrHelperFailure))
	if e.Helper != "" {
		fmt.Fprintf(&b, " (helper=%q", e.Helper)
		if e.Phase != "" {
			fmt.Fprintf(&b, ", phase=%s", e.Phase)
		}
		b.WriteByte(')')
	} else if e.Phase != "" {
		fmt.Fprintf(&b, " [%s]", e.Phase)
	}
	if e.Bound != "" {
		fmt.Fprintf(&b, " bound=%s (limit=%d, observed=%d)", e.Bound, e.Limit, e.Observed)
	}
	if e.HasExitCode {
		fmt.Fprintf(&b, " exit=%d", e.ExitCode)
	}
	if e.FailedCheck != "" {
		fmt.Fprintf(&b, " check=%s", e.FailedCheck)
	}
	if e.Record != "" {
		redRec := credential.RedactText(urlpolicy.RedactInlineURLs(e.Record))
		fmt.Fprintf(&b, " record=%q", redRec)
	}
	reason := credential.RedactText(urlpolicy.RedactInlineURLs(e.Reason))
	if reason != "" {
		b.WriteString(": ")
		b.WriteString(reason)
	} else if e.Cause != nil {
		b.WriteString(": ")
		b.WriteString(credential.RedactText(urlpolicy.RedactInlineURLs(e.Cause.Error())))
	}
	return b.String()
}

// GoString formats e with Record and Reason redacted so %#v never leaks secrets.
func (e *HelperFailureError) GoString() string {
	if e == nil {
		return "(*remotehelper.HelperFailureError)(nil)"
	}
	rec := credential.RedactText(urlpolicy.RedactInlineURLs(e.Record))
	reason := credential.RedactText(urlpolicy.RedactInlineURLs(e.Reason))
	return fmt.Sprintf(
		"&remotehelper.HelperFailureError{Helper:%q, Phase:%q, Record:%q, Bound:%q, ExitCode:%d, HasExitCode:%t, FailedCheck:%q, Reason:%q}",
		e.Helper, e.Phase, rec, e.Bound, e.ExitCode, e.HasExitCode, e.FailedCheck, reason,
	)
}

// Is matches [ErrHelperFailure].
func (e *HelperFailureError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrHelperFailure
}

// Unwrap returns the underlying cause error, if any.
func (e *HelperFailureError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// WrapHelperCodecError wraps carrier-level helper control, bound,
// process-start, or nonzero-exit failures as [*HelperFailureError] while
// preserving format mismatch, policy refusals, capability-missing,
// expectation-mismatch, cancellation, and storage/repository errors as their
// own kinds.
func WrapHelperCodecError(err error, helperName, phase string) error {
	if err == nil {
		return nil
	}
	var hf *HelperFailureError
	if errors.As(err, &hf) {
		return err
	}
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, object.ErrFormatMismatch) ||
		errors.Is(err, urlpolicy.ErrURLRefused) ||
		errors.Is(err, transport.ErrProgramRefused) ||
		errors.Is(err, transport.ErrCapabilityMissing) ||
		errors.Is(err, transport.ErrExpectationMismatch) ||
		errors.Is(err, transport.ErrInvalidClientRequest) ||
		errors.Is(err, transport.ErrShallowUpdateRefused) ||
		errors.Is(err, transport.ErrFetchIncomplete) ||
		errors.Is(err, transport.ErrShallowRemoteRefused) ||
		errors.Is(err, transport.ErrPushRejected) {
		return err
	}
	var cerr *transport.CarrierFailureError
	if errors.As(err, &cerr) && cerr != nil {
		if cerr.Phase == "scheme-policy" {
			return err
		}
		effPhase := phase
		if effPhase == "" {
			effPhase = cerr.Phase
		}
		out := &HelperFailureError{
			Helper:      helperName,
			Phase:       effPhase,
			ExitCode:    cerr.ExitCode,
			HasExitCode: cerr.HasExitCode,
			Reason:      cerr.Reason,
			Cause:       err,
		}
		if cerr.Bound != transport.CarrierLimitNone {
			out.Bound = cerr.Bound.String()
			out.Limit = cerr.Limit
			out.Observed = cerr.Observed
		}
		return out
	}
	return err
}
