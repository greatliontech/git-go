// Package remote implements store-agnostic remote reference-transfer planning,
// guarded fetch and push execution, store-to-store and URL replication,
// prefetching, promisor object fetching and path-grouped backfill, and
// bundle-URI bootstrap. Operations accept explicit [Remote] values, transport
// peers, and store capabilities without requiring .gitconfig files or an
// on-disk repository layout.
//
// # Start Here
//
//   - [ExecuteFetch], [PlanFetch], [ApplyFetchPlan], and
//     [ExecuteFetchMultiple]: plan and apply guarded remote fetches (configured
//     via [DefaultFetchOptions]).
//   - [ExecutePush], [PlanPush], [ApplyPushPlan], and [ExecutePushAll]: plan
//     and apply guarded pushes with lease and force-if-includes checks
//     (configured via [DefaultPushOptions]).
//   - [Copy], [CopySource] constructors ([FromURL], [FromRepository],
//     [FromStores]), and [CopyDestination] constructors ([ToURL],
//     [ToRepository], [ToStores]): replicate refs and objects directly between
//     peers, repositories, directories, or stores.
//   - [Prefetch], [Backfill], [NewPromisorFetcher], and
//     [ExecuteBundleBootstrap]: prefetch refs, backfill partial-clone blobs,
//     and bootstrap from bundle URIs.
//   - [ResolveRevision] and [DialAndResolveRevision]: resolve a revision
//     against a remote peer without cloning.
package remote

import (
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// ErrorKind classifies remote reference-change and whole-application refusal
// errors.
//
// Invalid refspec syntax and invalid remote-plan input errors use
// [refspec.ErrInvalidRefspec] and [refspec.ErrInvalidRemotePlan].
type ErrorKind string

const (
	// ErrChangeRefused reports an individual candidate violating local
	// replacement, lease, or force-if-includes rules.
	ErrChangeRefused ErrorKind = "remote: change refused"
	// ErrApplicationRefused reports whole-plan atomic fetch refusal or one
	// or more local push refusals.
	ErrApplicationRefused ErrorKind = "remote: application refused"
)

// String returns the stable label for k.
func (k ErrorKind) String() string { return string(k) }

// Error implements the standard error interface on scalar [ErrorKind] sentinels.
func (k ErrorKind) Error() string { return string(k) }

// ChangeRefusedError reports an individual candidate refused by local
// replacement, lease, or force-if-includes rules.
type ChangeRefusedError struct {
	Remote      string
	Source      string
	Destination reference.Name
	OldID       object.ID
	NewID       object.ID
	Reason      string
	Cause       error
}

// Kind returns [ErrChangeRefused] when e is non-nil.
func (e *ChangeRefusedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrChangeRefused
}

// Sanitized returns a copy of e with secret URL fields redacted.
func (e *ChangeRefusedError) Sanitized() *ChangeRefusedError {
	if e == nil {
		return nil
	}
	cp := *e
	cp.Remote = urlpolicy.RedactURL(cp.Remote)
	cp.Reason = urlpolicy.RedactInlineURLs(cp.Reason)
	return &cp
}

// Error formats the redacted error message.
func (e *ChangeRefusedError) Error() string {
	if e == nil {
		return string(ErrChangeRefused)
	}
	s := e.Sanitized()
	msg := string(ErrChangeRefused)
	if !s.Destination.IsZero() {
		msg += fmt.Sprintf(" for %s", s.Destination)
	}
	if s.Remote != "" {
		msg += fmt.Sprintf(" on %s", s.Remote)
	}
	if s.Reason != "" {
		msg += ": " + s.Reason
	}
	if s.Cause != nil {
		msg += ": " + urlpolicy.RedactInlineURLs(s.Cause.Error())
	}
	return msg
}

// GoString formats e with secret URL fields redacted.
func (e *ChangeRefusedError) GoString() string {
	if e == nil {
		return "(*remote.ChangeRefusedError)(nil)"
	}
	s := e.Sanitized()
	return fmt.Sprintf("&remote.ChangeRefusedError{Remote:%q, Source:%q, Destination:%q, Reason:%q}", s.Remote, s.Source, s.Destination, s.Reason)
}

// Is matches [ErrChangeRefused].
func (e *ChangeRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrChangeRefused
}

// Unwrap returns the underlying cause, if any.
func (e *ChangeRefusedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// RefusalRecord captures one candidate refusal within
// [ApplicationRefusedError].
type RefusalRecord struct {
	Source      string
	Destination reference.Name
	OldID       object.ID
	NewID       object.ID
	Reason      string
	Cause       error
}

// ApplicationRefusedError reports whole-plan atomic fetch refusal or one
// or more local push refusals.
type ApplicationRefusedError struct {
	Phase    string
	Remote   string
	Atomic   bool
	Refusals []RefusalRecord
	Reason   string
}

// Kind returns [ErrApplicationRefused] when e is non-nil.
func (e *ApplicationRefusedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrApplicationRefused
}

// Sanitized returns a copy of e with secret URL fields redacted.
func (e *ApplicationRefusedError) Sanitized() *ApplicationRefusedError {
	if e == nil {
		return nil
	}
	cp := *e
	cp.Remote = urlpolicy.RedactURL(cp.Remote)
	cp.Reason = urlpolicy.RedactInlineURLs(cp.Reason)
	return &cp
}

// Error formats the redacted error message.
func (e *ApplicationRefusedError) Error() string {
	if e == nil {
		return string(ErrApplicationRefused)
	}
	s := e.Sanitized()
	msg := string(ErrApplicationRefused)
	if s.Remote != "" {
		msg += fmt.Sprintf(" on %s", s.Remote)
	}
	if len(s.Refusals) > 0 {
		msg += fmt.Sprintf(" (%d refused)", len(s.Refusals))
	}
	if s.Reason != "" {
		msg += ": " + s.Reason
	}
	return msg
}

// GoString formats e with secret URL fields redacted.
func (e *ApplicationRefusedError) GoString() string {
	if e == nil {
		return "(*remote.ApplicationRefusedError)(nil)"
	}
	s := e.Sanitized()
	return fmt.Sprintf("&remote.ApplicationRefusedError{Phase:%q, Remote:%q, Atomic:%v, Refusals:%d, Reason:%q}", s.Phase, s.Remote, s.Atomic, len(s.Refusals), s.Reason)
}

// Is matches [ErrApplicationRefused].
func (e *ApplicationRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrApplicationRefused
}

// Unwrap returns all non-nil per-candidate refusal causes for [errors.Is] and
// [errors.As] inspection.
func (e *ApplicationRefusedError) Unwrap() []error {
	if e == nil {
		return nil
	}
	var out []error
	for _, r := range e.Refusals {
		if r.Cause != nil {
			out = append(out, r.Cause)
		}
	}
	return out
}

func newInvalidPlanError(mode refspec.Mode, spec, src, dst, reason string, cause error) *refspec.InvalidRemotePlanError {
	return &refspec.InvalidRemotePlanError{
		Mode:        mode,
		Spec:        urlpolicy.RedactInlineURLs(spec),
		Source:      urlpolicy.RedactInlineURLs(src),
		Destination: urlpolicy.RedactInlineURLs(dst),
		Reason:      urlpolicy.RedactInlineURLs(reason),
		Cause:       cause,
	}
}
