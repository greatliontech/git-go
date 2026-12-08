package static

import (
	"errors"
	"fmt"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// ErrorKind classifies errors reported by static repository advertisement
// codecs, read-by-path static views, HTTP/FTP remote path trees, static fetch
// walkers, and WebDAV pushes.
type ErrorKind string

// Error returns the canonical sentinel string for k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrInvalidOptions reports negative bounds, invalid lease durations,
	// unknown static transport selections, or contradictory supplied static
	// operation values.
	ErrInvalidOptions ErrorKind = "transport/static: invalid static options"

	// ErrNoEntry reports an absent path (such as HTTP 404, established absent
	// FTP file, or ENOENT) from a [PathReader].
	ErrNoEntry ErrorKind = "transport/static: no entry"

	// ErrOutsideRoot reports a relative path or DAV href that escapes the confined
	// repository root.
	ErrOutsideRoot ErrorKind = "transport/static: outside root"

	// ErrCorrupt reports malformed static advertisement or metadata bytes, or
	// exhausted advertisement decode bounds.
	ErrCorrupt ErrorKind = "transport/static: corrupt"

	// ErrCapabilityMissing reports that a requested fetch or push feature (such as
	// shallow/deepen, object filtering, server options, want-ref, atomic push, push
	// options, push cert, force-with-lease, or missing DAV exclusive write lock
	// support) is unsupported by the static transport.
	ErrCapabilityMissing ErrorKind = "transport/static: capability missing"

	// ErrExpectationMismatch reports that a remote reference's observed value under
	// its DAV lock differed from the caller's expected value.
	ErrExpectationMismatch ErrorKind = "transport/static: expectation mismatch"

	// ErrPushRejected reports that one or more WebDAV reference updates or
	// deletions were rejected (such as non-fast-forward, no match, lock error, or
	// cannot remove).
	ErrPushRejected ErrorKind = "transport/static: push rejected"

	// ErrFetchIncomplete reports that an object lookup missed across all
	// candidates after at least one candidate read or verification failed.
	ErrFetchIncomplete ErrorKind = "transport/static: fetch incomplete"

	// ErrCarrierFailure reports a transport, protocol, lock-refresh, or bound
	// failure other than [ErrNoEntry], cancellation, or URL-policy refusal.
	ErrCarrierFailure ErrorKind = "transport/static: carrier failure"
)

// InvalidOptionsError reports an invalid static option, lease duration, or negative bound.
type InvalidOptionsError struct {
	Field  string
	Value  string
	Reason string
}

// Kind returns [ErrInvalidOptions], or "" when e is nil.
func (e *InvalidOptionsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidOptions
}

// Error formats the invalid static option field, value, and reason.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return ErrInvalidOptions.Error()
	}
	if e.Field != "" && e.Value != "" && e.Reason != "" {
		return fmt.Sprintf("invalid static option %s (%s): %s", e.Field, e.Value, e.Reason)
	}
	if e.Field != "" && e.Reason != "" {
		return fmt.Sprintf("invalid static option %s: %s", e.Field, e.Reason)
	}
	if e.Field != "" && e.Value != "" {
		return fmt.Sprintf("invalid static option %s (%s)", e.Field, e.Value)
	}
	if e.Field != "" {
		return fmt.Sprintf("invalid static option %s", e.Field)
	}
	if e.Reason != "" {
		return fmt.Sprintf("invalid static options: %s", e.Reason)
	}
	return ErrInvalidOptions.Error()
}

// Is reports whether target is [ErrInvalidOptions].
func (e *InvalidOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidOptions
}

// NoEntryError reports that a requested relative path does not exist in a
// [PathReader].
type NoEntryError struct {
	Path  string
	Cause error
}

// Kind returns [ErrNoEntry], or "" when e is nil.
func (e *NoEntryError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrNoEntry
}

// Error formats the missing relative path.
func (e *NoEntryError) Error() string {
	if e == nil {
		return ErrNoEntry.Error()
	}
	if e.Path != "" {
		return fmt.Sprintf("static path not found: %q", e.Path)
	}
	return ErrNoEntry.Error()
}

// Is reports whether target is [ErrNoEntry].
func (e *NoEntryError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrNoEntry
}

// Unwrap returns e.Cause, or nil when e is nil.
func (e *NoEntryError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// OutsideRootError reports a path or WebDAV href that escapes the confined
// repository root.
type OutsideRootError struct {
	Destination string
	Path        string
	Reason      string
}

// Kind returns [ErrOutsideRoot], or "" when e is nil.
func (e *OutsideRootError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrOutsideRoot
}

// Error formats the sanitized escaping path and reason.
func (e *OutsideRootError) Error() string {
	if e == nil {
		return ErrOutsideRoot.Error()
	}
	sanPath := urlpolicy.RedactInlineURLs(e.Path)
	if sanPath != "" && e.Reason != "" {
		return fmt.Sprintf("static path %q escapes root: %s", sanPath, e.Reason)
	}
	if sanPath != "" {
		return fmt.Sprintf("static path %q escapes root", sanPath)
	}
	if e.Reason != "" {
		return fmt.Sprintf("static path escapes root: %s", e.Reason)
	}
	return ErrOutsideRoot.Error()
}

// Is reports whether target is [ErrOutsideRoot].
func (e *OutsideRootError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrOutsideRoot
}

// CapabilityMissingError reports that a requested fetch or push feature is not
// supported by the static transport.
type CapabilityMissingError struct {
	Operation   string
	Destination string
	Feature     string
	Reason      string
}

// Kind returns [ErrCapabilityMissing], or "" when e is nil.
func (e *CapabilityMissingError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrCapabilityMissing
}

// Error formats the unsupported operation, feature, and reason.
func (e *CapabilityMissingError) Error() string {
	if e == nil {
		return ErrCapabilityMissing.Error()
	}
	if e.Operation != "" && e.Feature != "" && e.Reason != "" {
		return fmt.Sprintf("static %s missing capability %s: %s", e.Operation, e.Feature, e.Reason)
	}
	if e.Feature != "" && e.Reason != "" {
		return fmt.Sprintf("static transport missing capability %s: %s", e.Feature, e.Reason)
	}
	if e.Feature != "" {
		return fmt.Sprintf("static transport missing capability %s", e.Feature)
	}
	if e.Reason != "" {
		return fmt.Sprintf("static transport capability missing: %s", e.Reason)
	}
	return ErrCapabilityMissing.Error()
}

// Is reports whether target is [ErrCapabilityMissing].
func (e *CapabilityMissingError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrCapabilityMissing
}

// ExpectationMismatchError reports that a remote reference's observed state
// under its DAV lock differed from the caller's expected value.
type ExpectationMismatchError struct {
	Destination string
	Ref         reference.Name
	ExpectedID  object.ID
	WantAbsent  bool
	ObservedID  object.ID
	WasAbsent   bool
	Reason      string
}

// Kind returns [ErrExpectationMismatch], or "" when e is nil.
func (e *ExpectationMismatchError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrExpectationMismatch
}

// Error formats the mismatched reference name and reason.
func (e *ExpectationMismatchError) Error() string {
	if e == nil {
		return ErrExpectationMismatch.Error()
	}
	if e.Reason != "" {
		return fmt.Sprintf("static ref %q expectation mismatch: %s", e.Ref, e.Reason)
	}
	return fmt.Sprintf("static ref %q expectation mismatch", e.Ref)
}

// Is reports whether target is [ErrExpectationMismatch].
func (e *ExpectationMismatchError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrExpectationMismatch
}

// LockCleanupResidue records a WebDAV lock or lock-created placeholder whose
// cleanup failed or had uncertain ownership at operation end without exposing
// the raw lock token.
type LockCleanupResidue struct {
	Path              string
	RemainingLifetime time.Duration
	PlaceholderLeft   bool
	Reason            string
	Err               error
}

// PushRefStatus classifies the per-reference outcome of a WebDAV push.
type PushRefStatus uint8

const (
	// PushRefApplied indicates the remote reference update or deletion succeeded.
	PushRefApplied PushRefStatus = 1
	// PushRefUpToDate indicates the remote reference already held the target value.
	PushRefUpToDate PushRefStatus = 2
	// PushRefDryRun indicates the reference update passed preflight under dry-run mode.
	PushRefDryRun PushRefStatus = 3
	// PushRefRejected indicates the reference update was rejected by policy or CAS checks.
	PushRefRejected PushRefStatus = 4
	// PushRefFailed indicates the reference mutation failed due to a carrier error before commit.
	PushRefFailed PushRefStatus = 5
	// PushRefUnknown indicates the carrier failed while remote mutation state was uncertain.
	PushRefUnknown PushRefStatus = 6
	// PushRefUnattempt indicates the reference update was not attempted after an earlier failure.
	PushRefUnattempt PushRefStatus = 7
)

// String returns the canonical status label of s.
func (s PushRefStatus) String() string {
	switch s {
	case PushRefApplied:
		return "applied"
	case PushRefUpToDate:
		return "up-to-date"
	case PushRefDryRun:
		return "dry-run"
	case PushRefRejected:
		return "rejected"
	case PushRefFailed:
		return "failed"
	case PushRefUnknown:
		return "unknown"
	case PushRefUnattempt:
		return "unattempted"
	default:
		return fmt.Sprintf("PushRefStatus(%d)", s)
	}
}

// PushRefOutcome records the per-reference disposition of a WebDAV push.
type PushRefOutcome struct {
	RemoteRef          reference.Name
	RawSpec            string
	OldID              object.ID
	HadOld             bool
	NewID              object.ID
	Delete             bool
	Forced             bool
	Status             PushRefStatus
	Reason             string
	PackedRefsUpdated  bool
	LooseRefDeleted    bool
	AdvertisementStale bool
	Err                error
}

// PushRejectedError reports that a WebDAV push completed with one or more
// rejected reference updates or deletions.
type PushRejectedError struct {
	Destination string
	Outcomes    []PushRefOutcome
	Reason      string
	Cause       error
}

// Kind returns [ErrPushRejected], or "" when e is nil.
func (e *PushRejectedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrPushRejected
}

// Error formats the WebDAV push rejection reason.
func (e *PushRejectedError) Error() string {
	if e == nil {
		return ErrPushRejected.Error()
	}
	if e.Reason != "" {
		return fmt.Sprintf("static WebDAV push rejected: %s", e.Reason)
	}
	return ErrPushRejected.Error()
}

// Is reports whether target is [ErrPushRejected].
func (e *PushRejectedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrPushRejected
}

// Unwrap returns e.Cause, or nil when e is nil.
func (e *PushRejectedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// CarrierFailureError reports a transport, protocol, lock-refresh, or bound
// failure from a static path reader, walker, or WebDAV push.
type CarrierFailureError struct {
	Operation       string
	Phase           string
	Destination     string
	Method          string
	Path            string
	ID              object.ID
	HTTPStatus      int
	HasHTTPStatus   bool
	RetryAfter      time.Duration
	HasRetryAfter   bool
	FTPReplyCode    int
	HasFTPReplyCode bool
	Bound           string
	Limit           int64
	Observed        int64
	ReceivedBytes   int64
	LockCleanup     []LockCleanupResidue
	Outcomes        []PushRefOutcome
	Reason          string
	Cause           error
}

// IsBoundExhausted reports whether e was caused by exhausting a finite carrier bound.
func (e *CarrierFailureError) IsBoundExhausted() bool {
	return e != nil && e.Bound != ""
}

// CarrierFailurePhase returns e.Phase, or "" when e is nil.
func (e *CarrierFailureError) CarrierFailurePhase() string {
	if e == nil {
		return ""
	}
	return e.Phase
}

// Kind returns [ErrCarrierFailure], or "" when e is nil.
func (e *CarrierFailureError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrCarrierFailure
}

// Error formats the exhausted static bound or sanitized carrier failure details.
func (e *CarrierFailureError) Error() string {
	if e == nil {
		return ErrCarrierFailure.Error()
	}
	if e.Bound != "" {
		return fmt.Sprintf("static carrier bound %s (%d) exceeded (%d) on %q", e.Bound, e.Limit, e.Observed, e.Path)
	}
	reason := urlpolicy.RedactInlineURLs(e.Reason)
	if e.Path != "" && reason != "" {
		return fmt.Sprintf("static carrier failure for %q: %s", e.Path, reason)
	}
	if e.Path != "" && e.Cause != nil {
		return fmt.Sprintf("static carrier failure for %q: %s", e.Path, urlpolicy.RedactInlineURLs(e.Cause.Error()))
	}
	if reason != "" {
		return fmt.Sprintf("static carrier failure: %s", reason)
	}
	if e.HasHTTPStatus {
		return fmt.Sprintf("static carrier HTTP status %d", e.HTTPStatus)
	}
	if e.HasFTPReplyCode {
		return fmt.Sprintf("static carrier FTP reply %d", e.FTPReplyCode)
	}
	return ErrCarrierFailure.Error()
}

// GoString formats e with Destination and Reason sanitized via [urlpolicy.RedactURL]
// so %#v never leaks URL credentials.
func (e *CarrierFailureError) GoString() string {
	if e == nil {
		return "(*static.CarrierFailureError)(nil)"
	}
	return fmt.Sprintf("&static.CarrierFailureError{Operation:%q, Phase:%q, Destination:%q, Path:%q, Reason:%q}",
		e.Operation, e.Phase, urlpolicy.RedactURL(e.Destination), e.Path, urlpolicy.RedactInlineURLs(e.Reason))
}

// Is reports whether target is [ErrCarrierFailure].
func (e *CarrierFailureError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrCarrierFailure
}

// Unwrap returns e.Cause, or nil when e is nil.
func (e *CarrierFailureError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// CorruptError reports malformed static advertisement, HEAD, loose-object, or
// pack candidate bytes, or an exceeded advertisement decode bound.
type CorruptError struct {
	File   string
	Offset int64
	Field  string
	Reason string
	Cause  error
}

// Kind returns [ErrCorrupt], or "" when e is nil.
func (e *CorruptError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrCorrupt
}

// Error formats the corrupt static metadata file, byte offset, field, and reason.
func (e *CorruptError) Error() string {
	if e == nil {
		return ErrCorrupt.Error()
	}
	if e.File != "" && e.Field != "" && e.Reason != "" {
		return fmt.Sprintf("corrupt %s at offset %d (%s): %s", e.File, e.Offset, e.Field, e.Reason)
	}
	if e.File != "" && e.Reason != "" {
		return fmt.Sprintf("corrupt %s at offset %d: %s", e.File, e.Offset, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("corrupt static metadata: %s", e.Reason)
	}
	return ErrCorrupt.Error()
}

// Is reports whether target is [ErrCorrupt].
func (e *CorruptError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrCorrupt
}

// Unwrap returns e.Cause, or nil when e is nil.
func (e *CorruptError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// MissingTargetError reports that [EncodeInfoRefs] encountered a resolved
// reference target or tag-chain target absent from (or unhydrated in) the
// local object source, matching [object.ErrNotFound].
type MissingTargetError struct {
	Ref       reference.Name
	MissingID object.ID
	Cause     error
}

// Error formats the missing object ID and reference name.
func (e *MissingTargetError) Error() string {
	if e == nil {
		return object.ErrNotFound.Error()
	}
	return fmt.Sprintf("missing object %s for reference %q", e.MissingID, e.Ref)
}

// Unwrap returns the underlying missing-object and cause errors for [errors.Is] and [errors.As].
func (e *MissingTargetError) Unwrap() []error {
	if e == nil {
		return nil
	}
	missing := error(&object.MissingObjectError{ID: e.MissingID})
	if e.Cause == nil {
		return []error{missing}
	}
	if errors.Is(e.Cause, object.ErrNotFound) {
		return []error{e.Cause}
	}
	return []error{missing, e.Cause}
}

// CandidateFailure records one failed loose-object or pack candidate read or
// verification attempt during [View.Object].
type CandidateFailure struct {
	Root string
	Path string
	Pack string
	Err  error
}

// FetchIncompleteError reports that [View.Object] found no verified copy
// of ID across loose or advertised pack candidates after one or more candidates
// failed to transfer or verify.
type FetchIncompleteError struct {
	ID         object.ID
	Candidates []CandidateFailure
}

// Kind returns [ErrFetchIncomplete], or "" when e is nil.
func (e *FetchIncompleteError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrFetchIncomplete
}

// Error formats the incomplete object ID and failed candidate count.
func (e *FetchIncompleteError) Error() string {
	if e == nil {
		return ErrFetchIncomplete.Error()
	}
	return fmt.Sprintf("fetch incomplete for %s (%d candidate failure(s))", e.ID, len(e.Candidates))
}

// Is reports whether target is [ErrFetchIncomplete].
func (e *FetchIncompleteError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrFetchIncomplete
}
