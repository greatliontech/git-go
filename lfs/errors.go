// Package lfs implements the core Git LFS pointer codec, SHA-256 payload
// hashing and verification, clean/smudge worktree filter drivers,
// resolvable-pointer object admission, and storage contracts for payloads and
// file locks. Concrete payload and lock backends live in stores/lfs/mem and
// stores/lfs/fs, HTTP/SSH/agent transfer protocols live in lfs/http, lfs/ssh,
// and lfs/agent, and high-level repository workflows live in porcelain/lfs and
// config/lfs.
//
// # Start Here
//
//   - [Pointer], [ParsePointer], [RecognizePointer], [InspectBlobPointer], and
//     [EncodePointer]: parse, recognize, inspect, and encode canonical Git LFS
//     pointer blobs.
//   - [OID], [PayloadPair], [HashBytes], and [NewVerifiedPayloadReader]: parse
//     SHA-256 payload digests and stream-verify payload bytes against expected
//     size and digest bounds ([IOBounds]).
//   - [FilterDriver], [NewFilterDriver], [Clean], and [Smudge]: run in-process
//     clean and smudge filters with optional on-demand fetching
//     ([DemandFetcher]) and [FilterOptions].
//   - [PayloadStore], [PayloadReader], [PayloadWriter], [ServerPayloadStore],
//     and [AvailabilityStore]: narrow storage interfaces for local and
//     multi-repository server payload stores, unwrapped via [UnwrapPayloadAs].
//   - [Lock], [LockStore], [NewLockableReadOnlyRule], and
//     [NewResolvablePointerValidator]: manage LFS file-lock storage, derive
//     read-only worktree rules, and validate that committed LFS pointers
//     resolve to stored payloads.
package lfs

import (
	"errors"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// ErrorKind classifies Git LFS errors for [errors.Is] matching.
type ErrorKind string

// Error returns the canonical sentinel text of k.
func (k ErrorKind) Error() string { return string(k) }

// IsProgramRefusal reports whether k classifies a refused external program execution.
func (k ErrorKind) IsProgramRefusal() bool { return k == ErrProgramRefused }

// IsRequestDenied reports whether k classifies a host authorization denial.
func (k ErrorKind) IsRequestDenied() bool { return k == ErrRequestDenied }

// IsProgramRefusal reports whether err (or any wrapped or joined error in its
// tree) is a program-execution refusal from package lfs, credential, or a
// cross-package refusal marker (`IsProgramRefusal() bool`).
func IsProgramRefusal(err error) bool {
	if errors.Is(err, ErrProgramRefused) || errors.Is(err, credential.ErrProgramRefused) {
		return true
	}
	return matchesErrorTree(err, func(e error) bool {
		pr, ok := e.(interface{ IsProgramRefusal() bool })
		return ok && pr.IsProgramRefusal()
	})
}

// IsRequestDenied reports whether err (or any wrapped or joined error in its
// tree) is a host authorization denial from package lfs, transport, or a
// cross-package denial marker (`IsRequestDenied() bool`).
func IsRequestDenied(err error) bool {
	if errors.Is(err, ErrRequestDenied) {
		return true
	}
	return matchesErrorTree(err, func(e error) bool {
		rd, ok := e.(interface{ IsRequestDenied() bool })
		return ok && rd.IsRequestDenied()
	})
}

func matchesErrorTree(err error, pred func(error) bool) bool {
	if err == nil {
		return false
	}
	if pred(err) {
		return true
	}
	if u, ok := err.(interface{ Unwrap() error }); ok {
		if matchesErrorTree(u.Unwrap(), pred) {
			return true
		}
	}
	if mu, ok := err.(interface{ Unwrap() []error }); ok {
		for _, sub := range mu.Unwrap() {
			if matchesErrorTree(sub, pred) {
				return true
			}
		}
	}
	return false
}

const (
	// ErrInvalidPointer indicates explicit pointer parsing or encoding received
	// bytes or fields outside the pointer grammar or 1024-byte ceiling.
	ErrInvalidPointer ErrorKind = "lfs: invalid pointer"
	// ErrInvalidOptions indicates an invalid digest, negative or >= 2^61 size,
	// bound, priority, time, repository-owner mismatch, or inconsistent option.
	ErrInvalidOptions ErrorKind = "lfs: invalid options"
	// ErrPayloadMissing indicates that a required payload is absent locally or
	// reported unavailable by a peer without revealing cross-repository presence.
	ErrPayloadMissing ErrorKind = "lfs: payload missing"
	// ErrPayloadUnavailable is the server-internal error kind indicating that a
	// payload lacks availability to the target repository identity.
	ErrPayloadUnavailable ErrorKind = "lfs: payload unavailable"
	// ErrPayloadCorrupt indicates that payload bytes differed from their declared
	// size or SHA-256 digest, or stored payload metadata was inconsistent.
	ErrPayloadCorrupt ErrorKind = "lfs: payload corrupt"
	// ErrExtensionUnavailable indicates smudging a pointer that names an extension
	// with no configured or supplied inverse transformation.
	ErrExtensionUnavailable ErrorKind = "lfs: extension unavailable"
	// ErrExtensionFailed indicates a configured extension transformation or
	// external extension program failed or lacked a command for the direction.
	ErrExtensionFailed ErrorKind = "lfs: extension failed"
	// ErrLimitExceeded indicates that a payload, JSON, header, record, count, page,
	// or idle bound was exceeded.
	ErrLimitExceeded ErrorKind = "lfs: limit exceeded"
	// ErrLockHeld indicates an existing edit reservation prevented lock creation or
	// a lock owned by another principal prevented unlock or checked mutation.
	ErrLockHeld ErrorKind = "lfs: lock held"
	// ErrLockNotFound indicates an unlock or required lock lookup found no such
	// lock ID in the supplied repository.
	ErrLockNotFound ErrorKind = "lfs: lock not found"
	// ErrEndpointUnavailable indicates an unavailable LFS endpoint, adapter,
	// authentication scheme, or tus offset resource.
	ErrEndpointUnavailable ErrorKind = "lfs: endpoint unavailable"
	// ErrBatchRejected indicates a peer rejected an LFS batch or transfer API
	// request.
	ErrBatchRejected ErrorKind = "lfs: batch rejected"
	// ErrAgentFailed indicates a custom transfer agent handshake, protocol, or
	// per-item failure.
	ErrAgentFailed ErrorKind = "lfs: agent failed"
	// ErrOutcomeUnknown indicates uncertain local or remote payload or lock
	// durability after publication or broken communication.
	ErrOutcomeUnknown ErrorKind = "lfs: outcome unknown"
	// ErrOutsideRoot indicates a lock or tree path that is empty, contains NUL,
	// starts or ends with '/', or contains empty, '.', or '..' components.
	ErrOutsideRoot ErrorKind = "lfs: outside root"
	// ErrProgramRefused indicates caller program permission denied starting an LFS
	// extension subprocess.
	ErrProgramRefused ErrorKind = "lfs: program refused"
	// ErrRequestDenied indicates host authorization denied an LFS lock or server
	// operation ahead of existence-dependent lookups.
	ErrRequestDenied ErrorKind = "lfs: request denied"
	// ErrServingFunctionFailed indicates a host-supplied LFS serving callback
	// (such as a lock authorizer) returned a non-cancellation error.
	ErrServingFunctionFailed ErrorKind = "lfs: serving function failed"
)

// RepositoryID is an opaque, never-reused host-supplied repository identity.
type RepositoryID string

// NewRepositoryID wraps id as a [RepositoryID].
func NewRepositoryID(id string) RepositoryID { return RepositoryID(id) }

// String returns the string form of id.
func (id RepositoryID) String() string { return string(id) }

// IsZero reports whether id is empty.
func (id RepositoryID) IsZero() bool { return id == "" }

// PrincipalID is an opaque, stable host-supplied principal identity independent
// of human display names.
type PrincipalID string

// NewPrincipalID wraps id as a [PrincipalID].
func NewPrincipalID(id string) PrincipalID { return PrincipalID(id) }

// String returns the string form of id.
func (id PrincipalID) String() string { return string(id) }

// IsZero reports whether id is empty.
func (id PrincipalID) IsZero() bool { return id == "" }

// LockID is an opaque repository-scoped lock identifier.
type LockID string

// NewLockID wraps id as a [LockID].
func NewLockID(id string) LockID { return LockID(id) }

// String returns the string form of id.
func (id LockID) String() string { return string(id) }

// IsZero reports whether id is empty.
func (id LockID) IsZero() bool { return id == "" }

// RetentionLeaseID names an active retention lease held in a [PayloadStore].
type RetentionLeaseID string

// NewRetentionLeaseID wraps id as a [RetentionLeaseID].
func NewRetentionLeaseID(id string) RetentionLeaseID { return RetentionLeaseID(id) }

// String returns the string form of id.
func (id RetentionLeaseID) String() string { return string(id) }

// IsZero reports whether id is empty.
func (id RetentionLeaseID) IsZero() bool { return id == "" }

// RedactDiagnostic scrubs inline URL userinfo/query secrets, bearer/basic
// authorization headers, and token assignments from s.
func RedactDiagnostic(s string) string {
	if s == "" {
		return ""
	}
	return credential.RedactText(urlpolicy.RedactInlineURLs(s))
}

// RedactEndpoint scrubs credentials and query/fragment secrets from rawURL.
func RedactEndpoint(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	return RedactDiagnostic(urlpolicy.RedactURL(rawURL))
}

// InvalidPointerError reports a pointer grammar or length violation during
// explicit pointer parsing or encoding.
type InvalidPointerError struct {
	Field     string
	Offset    int
	HasOffset bool
	Reason    string
	Cause     error
}

// Error formats e.
func (e *InvalidPointerError) Error() string {
	if e == nil {
		return ErrInvalidPointer.Error()
	}
	var meta []string
	if e.Field != "" {
		meta = append(meta, "field="+e.Field)
	}
	if e.HasOffset {
		meta = append(meta, fmt.Sprintf("offset=%d", e.Offset))
	}
	reason := RedactDiagnostic(e.Reason)
	if len(meta) > 0 && reason != "" {
		return fmt.Sprintf("%s (%s): %s", ErrInvalidPointer, strings.Join(meta, ", "), reason)
	}
	if len(meta) > 0 {
		return fmt.Sprintf("%s (%s)", ErrInvalidPointer, strings.Join(meta, ", "))
	}
	if reason != "" {
		return fmt.Sprintf("%s: %s", ErrInvalidPointer, reason)
	}
	return ErrInvalidPointer.Error()
}

// GoString formats e with diagnostics redacted.
func (e *InvalidPointerError) GoString() string {
	if e == nil {
		return "(*lfs.InvalidPointerError)(nil)"
	}
	return fmt.Sprintf("&lfs.InvalidPointerError{%q}", e.Error())
}

// Kind returns [ErrInvalidPointer], or "" if e is nil.
func (e *InvalidPointerError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidPointer
}

// Is matches [ErrInvalidPointer].
func (e *InvalidPointerError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidPointer
}

// Unwrap returns e.Cause.
func (e *InvalidPointerError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// InvalidOptionsError reports locally invalid LFS options, bounds, priorities,
// repository-owner mismatches, or sizes outside the SHA-256 message domain.
type InvalidOptionsError struct {
	Op     string
	Option string
	Value  string
	Repo   RepositoryID
	Reason string
	Cause  error
}

// Error formats e.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return ErrInvalidOptions.Error()
	}
	var meta []string
	if e.Op != "" {
		meta = append(meta, "op="+e.Op)
	}
	if e.Option != "" {
		meta = append(meta, "option="+e.Option)
	}
	if e.Value != "" {
		meta = append(meta, fmt.Sprintf("value=%q", RedactDiagnostic(e.Value)))
	}
	if !e.Repo.IsZero() {
		meta = append(meta, fmt.Sprintf("repo=%q", e.Repo))
	}
	reason := RedactDiagnostic(e.Reason)
	if len(meta) > 0 && reason != "" {
		return fmt.Sprintf("%s (%s): %s", ErrInvalidOptions, strings.Join(meta, ", "), reason)
	}
	if len(meta) > 0 {
		return fmt.Sprintf("%s (%s)", ErrInvalidOptions, strings.Join(meta, ", "))
	}
	if reason != "" {
		return fmt.Sprintf("%s: %s", ErrInvalidOptions, reason)
	}
	return ErrInvalidOptions.Error()
}

// GoString formats e with diagnostics redacted.
func (e *InvalidOptionsError) GoString() string {
	if e == nil {
		return "(*lfs.InvalidOptionsError)(nil)"
	}
	return fmt.Sprintf("&lfs.InvalidOptionsError{%q}", e.Error())
}

// Kind returns [ErrInvalidOptions], or "" if e is nil.
func (e *InvalidOptionsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidOptions
}

// Is matches [ErrInvalidOptions].
func (e *InvalidOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidOptions
}

// Unwrap returns e.Cause.
func (e *InvalidOptionsError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// PayloadMissingError reports a missing payload in client-safe form while
// optionally retaining host-private unavailability metadata for server logging
// without revealing cross-repository existence in client-visible text or
// [errors.Is] matching against [ErrPayloadUnavailable].
type PayloadMissingError struct {
	Op                 string
	Repo               RepositoryID
	Pair               PayloadPair
	Path               string
	Cause              error
	privateUnavailable bool
	privateReason      string
}

// NewUnavailableAsMissingError constructs a [*PayloadMissingError] whose
// client-visible representation is indistinguishable from an ordinary missing
// payload while recording host-private unavailability details retrievable via
// [PayloadMissingError.HostPrivateUnavailable].
func NewUnavailableAsMissingError(op string, repo RepositoryID, pair PayloadPair, path, privateReason string) *PayloadMissingError {
	return &PayloadMissingError{
		Op:                 op,
		Repo:               repo,
		Pair:               pair,
		Path:               path,
		privateUnavailable: true,
		privateReason:      RedactDiagnostic(privateReason),
	}
}

// HostPrivateUnavailable returns whether this missing-payload failure arose
// from a repository-availability check rather than physical absence, along with
// any host-private reason.
func (e *PayloadMissingError) HostPrivateUnavailable() (bool, string) {
	if e == nil {
		return false, ""
	}
	return e.privateUnavailable, e.privateReason
}

// Error formats e identically whether the payload was physically absent or
// unavailable to Repo.
func (e *PayloadMissingError) Error() string {
	if e == nil {
		return ErrPayloadMissing.Error()
	}
	var meta []string
	if e.Op != "" {
		meta = append(meta, "op="+e.Op)
	}
	if e.Pair.OID.IsSet() {
		meta = append(meta, fmt.Sprintf("oid=%s size=%d", e.Pair.OID.Hex(), e.Pair.Size))
	}
	if e.Path != "" {
		meta = append(meta, fmt.Sprintf("path=%q", e.Path))
	}
	if len(meta) > 0 {
		return fmt.Sprintf("%s (%s)", ErrPayloadMissing, strings.Join(meta, ", "))
	}
	return ErrPayloadMissing.Error()
}

// GoString omits host-private unavailability fields so `%#v` formatting stays
// client-safe.
func (e *PayloadMissingError) GoString() string {
	if e == nil {
		return "(*lfs.PayloadMissingError)(nil)"
	}
	return fmt.Sprintf("&lfs.PayloadMissingError{%q}", e.Error())
}

// Kind returns [ErrPayloadMissing], or "" if e is nil.
func (e *PayloadMissingError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrPayloadMissing
}

// Is matches [ErrPayloadMissing].
func (e *PayloadMissingError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrPayloadMissing
}

// Unwrap returns e.Cause.
func (e *PayloadMissingError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// PayloadUnavailableError is the server-internal error reporting that Pair
// lacks availability to Repo. Server adapters must translate this error into
// client-indistinguishable 404 / [*PayloadMissingError] responses before
// crossing a client boundary.
type PayloadUnavailableError struct {
	Op     string
	Repo   RepositoryID
	Pair   PayloadPair
	Reason string
	Cause  error
}

// Error formats e for host-internal diagnostics.
func (e *PayloadUnavailableError) Error() string {
	if e == nil {
		return ErrPayloadUnavailable.Error()
	}
	var meta []string
	if e.Op != "" {
		meta = append(meta, "op="+e.Op)
	}
	if !e.Repo.IsZero() {
		meta = append(meta, fmt.Sprintf("repo=%q", e.Repo))
	}
	if e.Pair.OID.IsSet() {
		meta = append(meta, fmt.Sprintf("oid=%s size=%d", e.Pair.OID.Hex(), e.Pair.Size))
	}
	reason := RedactDiagnostic(e.Reason)
	if len(meta) > 0 && reason != "" {
		return fmt.Sprintf("%s (%s): %s", ErrPayloadUnavailable, strings.Join(meta, ", "), reason)
	}
	if len(meta) > 0 {
		return fmt.Sprintf("%s (%s)", ErrPayloadUnavailable, strings.Join(meta, ", "))
	}
	if reason != "" {
		return fmt.Sprintf("%s: %s", ErrPayloadUnavailable, reason)
	}
	return ErrPayloadUnavailable.Error()
}

// GoString formats e with diagnostics redacted.
func (e *PayloadUnavailableError) GoString() string {
	if e == nil {
		return "(*lfs.PayloadUnavailableError)(nil)"
	}
	return fmt.Sprintf("&lfs.PayloadUnavailableError{%q}", e.Error())
}

// Kind returns [ErrPayloadUnavailable], or "" if e is nil.
func (e *PayloadUnavailableError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrPayloadUnavailable
}

// Is matches [ErrPayloadUnavailable].
func (e *PayloadUnavailableError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrPayloadUnavailable
}

// Unwrap returns e.Cause.
func (e *PayloadUnavailableError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// PayloadCorruptError reports size/SHA-256 verification failure or corrupt
// stored payload metadata.
type PayloadCorruptError struct {
	Op            string
	Repo          RepositoryID
	Path          string
	Expected      PayloadPair
	ActualOID     OID
	HasActualOID  bool
	ActualSize    int64
	HasActualSize bool
	Reason        string
	Cause         error
}

// Error formats e.
func (e *PayloadCorruptError) Error() string {
	if e == nil {
		return ErrPayloadCorrupt.Error()
	}
	var meta []string
	if e.Op != "" {
		meta = append(meta, "op="+e.Op)
	}
	if e.Path != "" {
		meta = append(meta, fmt.Sprintf("path=%q", e.Path))
	}
	if e.Expected.OID.IsSet() {
		meta = append(meta, fmt.Sprintf("expected=%s:%d", e.Expected.OID.Hex(), e.Expected.Size))
	}
	if e.HasActualOID && e.ActualOID.IsSet() {
		meta = append(meta, "actual_oid="+e.ActualOID.Hex())
	}
	if e.HasActualSize {
		meta = append(meta, fmt.Sprintf("actual_size=%d", e.ActualSize))
	}
	reason := RedactDiagnostic(e.Reason)
	if len(meta) > 0 && reason != "" {
		return fmt.Sprintf("%s (%s): %s", ErrPayloadCorrupt, strings.Join(meta, ", "), reason)
	}
	if len(meta) > 0 {
		return fmt.Sprintf("%s (%s)", ErrPayloadCorrupt, strings.Join(meta, ", "))
	}
	if reason != "" {
		return fmt.Sprintf("%s: %s", ErrPayloadCorrupt, reason)
	}
	return ErrPayloadCorrupt.Error()
}

// GoString formats e with diagnostics redacted.
func (e *PayloadCorruptError) GoString() string {
	if e == nil {
		return "(*lfs.PayloadCorruptError)(nil)"
	}
	return fmt.Sprintf("&lfs.PayloadCorruptError{%q}", e.Error())
}

// Kind returns [ErrPayloadCorrupt], or "" if e is nil.
func (e *PayloadCorruptError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrPayloadCorrupt
}

// Is matches [ErrPayloadCorrupt].
func (e *PayloadCorruptError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrPayloadCorrupt
}

// Unwrap returns e.Cause.
func (e *PayloadCorruptError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// ExtensionUnavailableError reports that smudging a pointer required an inverse
// extension that was not configured or supplied.
type ExtensionUnavailableError struct {
	Path      string
	Extension string
	Priority  int
}

// Error formats e.
func (e *ExtensionUnavailableError) Error() string {
	if e == nil {
		return ErrExtensionUnavailable.Error()
	}
	if e.Path != "" && e.Extension != "" {
		return fmt.Sprintf("%s (path=%q, extension=%q, priority=%d)", ErrExtensionUnavailable, e.Path, e.Extension, e.Priority)
	}
	if e.Extension != "" {
		return fmt.Sprintf("%s (extension=%q, priority=%d)", ErrExtensionUnavailable, e.Extension, e.Priority)
	}
	return ErrExtensionUnavailable.Error()
}

// GoString formats e.
func (e *ExtensionUnavailableError) GoString() string {
	if e == nil {
		return "(*lfs.ExtensionUnavailableError)(nil)"
	}
	return fmt.Sprintf("&lfs.ExtensionUnavailableError{%q}", e.Error())
}

// Kind returns [ErrExtensionUnavailable], or "" if e is nil.
func (e *ExtensionUnavailableError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrExtensionUnavailable
}

// Is matches [ErrExtensionUnavailable].
func (e *ExtensionUnavailableError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrExtensionUnavailable
}

// ExtensionProgramFailedError reports a configured extension transformation or
// external program failure (including an absent/empty command for the selected
// direction or non-zero exit status).
type ExtensionProgramFailedError struct {
	Path      string
	Direction string
	Extension string
	ExitCode  int
	HasExit   bool
	Reason    string
	Cause     error
}

// Error formats e with diagnostics redacted.
func (e *ExtensionProgramFailedError) Error() string {
	if e == nil {
		return ErrExtensionFailed.Error()
	}
	reason := RedactDiagnostic(e.Reason)
	if e.HasExit {
		return fmt.Sprintf("%s (extension=%q, direction=%s, path=%q, exit=%d): %s", ErrExtensionFailed, e.Extension, e.Direction, e.Path, e.ExitCode, reason)
	}
	if reason != "" {
		return fmt.Sprintf("%s (extension=%q, direction=%s, path=%q): %s", ErrExtensionFailed, e.Extension, e.Direction, e.Path, reason)
	}
	return fmt.Sprintf("%s (extension=%q, direction=%s, path=%q)", ErrExtensionFailed, e.Extension, e.Direction, e.Path)
}

// GoString formats e with diagnostics redacted.
func (e *ExtensionProgramFailedError) GoString() string {
	if e == nil {
		return "(*lfs.ExtensionProgramFailedError)(nil)"
	}
	return fmt.Sprintf("&lfs.ExtensionProgramFailedError{%q}", e.Error())
}

// Kind returns [ErrExtensionFailed], or "" if e is nil.
func (e *ExtensionProgramFailedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrExtensionFailed
}

// Is matches [ErrExtensionFailed].
func (e *ExtensionProgramFailedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrExtensionFailed
}

// Unwrap returns e.Cause.
func (e *ExtensionProgramFailedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// LimitExceededError reports an exceeded LFS byte, count, page, or idle bound.
type LimitExceededError struct {
	Op          string
	LimitName   string
	Limit       int64
	Observed    int64
	HasObserved bool
	Reason      string
	Cause       error
}

// Error formats e.
func (e *LimitExceededError) Error() string {
	if e == nil {
		return ErrLimitExceeded.Error()
	}
	var meta []string
	if e.Op != "" {
		meta = append(meta, "op="+e.Op)
	}
	if e.LimitName != "" {
		meta = append(meta, fmt.Sprintf("%s=%d", e.LimitName, e.Limit))
	}
	if e.HasObserved {
		meta = append(meta, fmt.Sprintf("observed=%d", e.Observed))
	}
	reason := RedactDiagnostic(e.Reason)
	if len(meta) > 0 && reason != "" {
		return fmt.Sprintf("%s (%s): %s", ErrLimitExceeded, strings.Join(meta, ", "), reason)
	}
	if len(meta) > 0 {
		return fmt.Sprintf("%s (%s)", ErrLimitExceeded, strings.Join(meta, ", "))
	}
	if reason != "" {
		return fmt.Sprintf("%s: %s", ErrLimitExceeded, reason)
	}
	return ErrLimitExceeded.Error()
}

// GoString formats e.
func (e *LimitExceededError) GoString() string {
	if e == nil {
		return "(*lfs.LimitExceededError)(nil)"
	}
	return fmt.Sprintf("&lfs.LimitExceededError{%q}", e.Error())
}

// Kind returns [ErrLimitExceeded], or "" if e is nil.
func (e *LimitExceededError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrLimitExceeded
}

// Is matches [ErrLimitExceeded].
func (e *LimitExceededError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrLimitExceeded
}

// Unwrap returns e.Cause.
func (e *LimitExceededError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// LockHeldError reports that an LFS edit reservation already exists at Path or
// is owned by another principal.
type LockHeldError struct {
	Op          string
	Repo        RepositoryID
	Path        string
	LockID      LockID
	Existing    Lock
	HasExisting bool
	Reason      string
}

// Error formats e without exposing stable principal IDs in client-visible text.
func (e *LockHeldError) Error() string {
	if e == nil {
		return ErrLockHeld.Error()
	}
	var meta []string
	if e.Op != "" {
		meta = append(meta, "op="+e.Op)
	}
	if e.Path != "" {
		meta = append(meta, fmt.Sprintf("path=%q", e.Path))
	} else if e.HasExisting && e.Existing.Path != "" {
		meta = append(meta, fmt.Sprintf("path=%q", e.Existing.Path))
	}
	if !e.LockID.IsZero() {
		meta = append(meta, fmt.Sprintf("id=%q", e.LockID))
	} else if e.HasExisting && !e.Existing.ID.IsZero() {
		meta = append(meta, fmt.Sprintf("id=%q", e.Existing.ID))
	}
	if e.HasExisting && e.Existing.OwnerName != "" {
		meta = append(meta, fmt.Sprintf("owner=%q", e.Existing.OwnerName))
	}
	reason := RedactDiagnostic(e.Reason)
	if len(meta) > 0 && reason != "" {
		return fmt.Sprintf("%s (%s): %s", ErrLockHeld, strings.Join(meta, ", "), reason)
	}
	if len(meta) > 0 {
		return fmt.Sprintf("%s (%s)", ErrLockHeld, strings.Join(meta, ", "))
	}
	if reason != "" {
		return fmt.Sprintf("%s: %s", ErrLockHeld, reason)
	}
	return ErrLockHeld.Error()
}

// GoString formats e without exposing raw principal IDs.
func (e *LockHeldError) GoString() string {
	if e == nil {
		return "(*lfs.LockHeldError)(nil)"
	}
	return fmt.Sprintf("&lfs.LockHeldError{%q}", e.Error())
}

// Kind returns [ErrLockHeld], or "" if e is nil.
func (e *LockHeldError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrLockHeld
}

// Is matches [ErrLockHeld].
func (e *LockHeldError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrLockHeld
}

// LockNotFoundError reports that an unlock or lookup found no lock with LockID
// in Repo.
type LockNotFoundError struct {
	Op     string
	Repo   RepositoryID
	LockID LockID
	Path   string
}

// Error formats e.
func (e *LockNotFoundError) Error() string {
	if e == nil {
		return ErrLockNotFound.Error()
	}
	var meta []string
	if e.Op != "" {
		meta = append(meta, "op="+e.Op)
	}
	if !e.LockID.IsZero() {
		meta = append(meta, fmt.Sprintf("id=%q", e.LockID))
	}
	if e.Path != "" {
		meta = append(meta, fmt.Sprintf("path=%q", e.Path))
	}
	if len(meta) > 0 {
		return fmt.Sprintf("%s (%s)", ErrLockNotFound, strings.Join(meta, ", "))
	}
	return ErrLockNotFound.Error()
}

// GoString formats e.
func (e *LockNotFoundError) GoString() string {
	if e == nil {
		return "(*lfs.LockNotFoundError)(nil)"
	}
	return fmt.Sprintf("&lfs.LockNotFoundError{%q}", e.Error())
}

// Kind returns [ErrLockNotFound], or "" if e is nil.
func (e *LockNotFoundError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrLockNotFound
}

// Is matches [ErrLockNotFound].
func (e *LockNotFoundError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrLockNotFound
}

// EndpointUnavailableError reports an unavailable LFS endpoint, adapter, HTTP
// authentication scheme, or tus offset header.
type EndpointUnavailableError struct {
	Op         string
	Endpoint   string
	Scheme     string
	Adapter    string
	StatusCode int
	Reason     string
	Cause      error
}

// Error formats e with Endpoint and Reason redacted.
func (e *EndpointUnavailableError) Error() string {
	if e == nil {
		return ErrEndpointUnavailable.Error()
	}
	var meta []string
	if e.Op != "" {
		meta = append(meta, "op="+e.Op)
	}
	if e.Endpoint != "" {
		meta = append(meta, fmt.Sprintf("endpoint=%q", RedactEndpoint(e.Endpoint)))
	}
	if e.Scheme != "" {
		meta = append(meta, "scheme="+e.Scheme)
	}
	if e.Adapter != "" {
		meta = append(meta, "adapter="+e.Adapter)
	}
	if e.StatusCode != 0 {
		meta = append(meta, fmt.Sprintf("status=%d", e.StatusCode))
	}
	reason := RedactDiagnostic(e.Reason)
	if len(meta) > 0 && reason != "" {
		return fmt.Sprintf("%s (%s): %s", ErrEndpointUnavailable, strings.Join(meta, ", "), reason)
	}
	if len(meta) > 0 {
		return fmt.Sprintf("%s (%s)", ErrEndpointUnavailable, strings.Join(meta, ", "))
	}
	if reason != "" {
		return fmt.Sprintf("%s: %s", ErrEndpointUnavailable, reason)
	}
	return ErrEndpointUnavailable.Error()
}

// GoString formats e with secrets redacted.
func (e *EndpointUnavailableError) GoString() string {
	if e == nil {
		return "(*lfs.EndpointUnavailableError)(nil)"
	}
	return fmt.Sprintf("&lfs.EndpointUnavailableError{%q}", e.Error())
}

// Kind returns [ErrEndpointUnavailable], or "" if e is nil.
func (e *EndpointUnavailableError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrEndpointUnavailable
}

// Is matches [ErrEndpointUnavailable].
func (e *EndpointUnavailableError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrEndpointUnavailable
}

// Unwrap returns e.Cause.
func (e *EndpointUnavailableError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// BatchRejectedError reports a peer rejection on an LFS batch, payload, verify,
// or lock request.
type BatchRejectedError struct {
	Op         string
	Phase      string
	Endpoint   string
	Pair       PayloadPair
	LockID     LockID
	StatusCode int
	Message    string
	Body       string
	RequestID  string
	DocURL     string
	Cause      error
}

// Error formats e with Endpoint, Message, Body, and DocURL redacted.
func (e *BatchRejectedError) Error() string {
	if e == nil {
		return ErrBatchRejected.Error()
	}
	var meta []string
	if e.Op != "" {
		meta = append(meta, "op="+e.Op)
	}
	if e.Phase != "" && e.Phase != e.Op {
		meta = append(meta, "phase="+e.Phase)
	}
	if e.Endpoint != "" {
		meta = append(meta, fmt.Sprintf("endpoint=%q", RedactEndpoint(e.Endpoint)))
	}
	if e.Pair.OID.IsSet() {
		meta = append(meta, fmt.Sprintf("oid=%s size=%d", e.Pair.OID.Hex(), e.Pair.Size))
	}
	if !e.LockID.IsZero() {
		meta = append(meta, fmt.Sprintf("lock_id=%q", e.LockID))
	}
	if e.StatusCode != 0 {
		meta = append(meta, fmt.Sprintf("status=%d", e.StatusCode))
	}
	if e.RequestID != "" {
		meta = append(meta, fmt.Sprintf("request_id=%q", RedactDiagnostic(e.RequestID)))
	}
	if e.DocURL != "" {
		meta = append(meta, fmt.Sprintf("doc_url=%q", RedactEndpoint(e.DocURL)))
	}
	msg := RedactDiagnostic(e.Message)
	if msg == "" && e.Body != "" {
		msg = RedactDiagnostic(e.Body)
	}
	if len(meta) > 0 && msg != "" {
		return fmt.Sprintf("%s (%s): %s", ErrBatchRejected, strings.Join(meta, ", "), msg)
	}
	if len(meta) > 0 {
		return fmt.Sprintf("%s (%s)", ErrBatchRejected, strings.Join(meta, ", "))
	}
	if msg != "" {
		return fmt.Sprintf("%s: %s", ErrBatchRejected, msg)
	}
	return ErrBatchRejected.Error()
}

// GoString formats e with secrets redacted.
func (e *BatchRejectedError) GoString() string {
	if e == nil {
		return "(*lfs.BatchRejectedError)(nil)"
	}
	return fmt.Sprintf("&lfs.BatchRejectedError{%q}", e.Error())
}

// Kind returns [ErrBatchRejected], or "" if e is nil.
func (e *BatchRejectedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrBatchRejected
}

// Is matches [ErrBatchRejected].
func (e *BatchRejectedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrBatchRejected
}

// Unwrap returns e.Cause.
func (e *BatchRejectedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// AgentFailedError reports a custom transfer agent handshake, start failure,
// premature exit, framing, or item failure.
type AgentFailedError struct {
	Op          string
	Phase       string
	Agent       string
	Pair        PayloadPair
	Code        int
	HasCode     bool
	ExitCode    int
	HasExitCode bool
	Message     string
	Cause       error
}

// Error formats e with Message redacted.
func (e *AgentFailedError) Error() string {
	if e == nil {
		return ErrAgentFailed.Error()
	}
	var meta []string
	if e.Op != "" {
		meta = append(meta, "op="+e.Op)
	}
	if e.Phase != "" && e.Phase != e.Op {
		meta = append(meta, "phase="+e.Phase)
	}
	if e.Agent != "" {
		meta = append(meta, "agent="+e.Agent)
	}
	if e.Pair.OID.IsSet() {
		meta = append(meta, fmt.Sprintf("oid=%s size=%d", e.Pair.OID.Hex(), e.Pair.Size))
	}
	if e.HasCode || e.Code != 0 {
		meta = append(meta, fmt.Sprintf("code=%d", e.Code))
	}
	if e.HasExitCode {
		meta = append(meta, fmt.Sprintf("exit=%d", e.ExitCode))
	}
	msg := RedactDiagnostic(e.Message)
	if len(meta) > 0 && msg != "" {
		return fmt.Sprintf("%s (%s): %s", ErrAgentFailed, strings.Join(meta, ", "), msg)
	}
	if len(meta) > 0 {
		return fmt.Sprintf("%s (%s)", ErrAgentFailed, strings.Join(meta, ", "))
	}
	if msg != "" {
		return fmt.Sprintf("%s: %s", ErrAgentFailed, msg)
	}
	return ErrAgentFailed.Error()
}

// GoString formats e with secrets redacted.
func (e *AgentFailedError) GoString() string {
	if e == nil {
		return "(*lfs.AgentFailedError)(nil)"
	}
	return fmt.Sprintf("&lfs.AgentFailedError{%q}", e.Error())
}

// Kind returns [ErrAgentFailed], or "" if e is nil.
func (e *AgentFailedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrAgentFailed
}

// Is matches [ErrAgentFailed].
func (e *AgentFailedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrAgentFailed
}

// Unwrap returns e.Cause.
func (e *AgentFailedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// OutcomeUnknownError reports uncertain local durability or remote mutation
// after an interrupted write, rename fence, or broken transfer stream.
type OutcomeUnknownError struct {
	Op     string
	Repo   RepositoryID
	Pair   PayloadPair
	LockID LockID
	Path   string
	Reason string
	Cause  error
}

// Error formats e with Reason redacted.
func (e *OutcomeUnknownError) Error() string {
	if e == nil {
		return ErrOutcomeUnknown.Error()
	}
	var meta []string
	if e.Op != "" {
		meta = append(meta, "op="+e.Op)
	}
	if !e.Repo.IsZero() {
		meta = append(meta, fmt.Sprintf("repo=%q", e.Repo))
	}
	if e.Pair.OID.IsSet() {
		meta = append(meta, fmt.Sprintf("oid=%s size=%d", e.Pair.OID.Hex(), e.Pair.Size))
	}
	if !e.LockID.IsZero() {
		meta = append(meta, fmt.Sprintf("lock_id=%q", e.LockID))
	}
	if e.Path != "" {
		meta = append(meta, fmt.Sprintf("path=%q", e.Path))
	}
	reason := RedactDiagnostic(e.Reason)
	if len(meta) > 0 && reason != "" {
		return fmt.Sprintf("%s (%s): %s", ErrOutcomeUnknown, strings.Join(meta, ", "), reason)
	}
	if len(meta) > 0 {
		return fmt.Sprintf("%s (%s)", ErrOutcomeUnknown, strings.Join(meta, ", "))
	}
	if reason != "" {
		return fmt.Sprintf("%s: %s", ErrOutcomeUnknown, reason)
	}
	return ErrOutcomeUnknown.Error()
}

// GoString formats e with secrets redacted.
func (e *OutcomeUnknownError) GoString() string {
	if e == nil {
		return "(*lfs.OutcomeUnknownError)(nil)"
	}
	return fmt.Sprintf("&lfs.OutcomeUnknownError{%q}", e.Error())
}

// Kind returns [ErrOutcomeUnknown], or "" if e is nil.
func (e *OutcomeUnknownError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrOutcomeUnknown
}

// Is matches [ErrOutcomeUnknown].
func (e *OutcomeUnknownError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrOutcomeUnknown
}

// Unwrap returns e.Cause.
func (e *OutcomeUnknownError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// OutsideRootError reports a lock or tree path outside an admitted
// root-relative slash-separated path namespace.
type OutsideRootError struct {
	Op     string
	Path   string
	Reason string
}

// Error formats e.
func (e *OutsideRootError) Error() string {
	if e == nil {
		return ErrOutsideRoot.Error()
	}
	var meta []string
	if e.Op != "" {
		meta = append(meta, "op="+e.Op)
	}
	if e.Path != "" {
		meta = append(meta, fmt.Sprintf("path=%q", RedactDiagnostic(e.Path)))
	}
	reason := RedactDiagnostic(e.Reason)
	if len(meta) > 0 && reason != "" {
		return fmt.Sprintf("%s (%s): %s", ErrOutsideRoot, strings.Join(meta, ", "), reason)
	}
	if len(meta) > 0 {
		return fmt.Sprintf("%s (%s)", ErrOutsideRoot, strings.Join(meta, ", "))
	}
	if reason != "" {
		return fmt.Sprintf("%s: %s", ErrOutsideRoot, reason)
	}
	return ErrOutsideRoot.Error()
}

// GoString formats e with diagnostics redacted.
func (e *OutsideRootError) GoString() string {
	if e == nil {
		return "(*lfs.OutsideRootError)(nil)"
	}
	return fmt.Sprintf("&lfs.OutsideRootError{%q}", e.Error())
}

// Kind returns [ErrOutsideRoot], or "" if e is nil.
func (e *OutsideRootError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrOutsideRoot
}

// Is matches [ErrOutsideRoot].
func (e *OutsideRootError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrOutsideRoot
}

// ProgramRefusedError reports that caller program permission denied starting an
// external LFS extension subprocess.
type ProgramRefusedError struct {
	Program string
	Role    string
	Args    []string
	Reason  string
	Cause   error
}

// Error formats e with diagnostics redacted.
func (e *ProgramRefusedError) Error() string {
	if e == nil {
		return ErrProgramRefused.Error()
	}
	var meta []string
	if e.Program != "" {
		meta = append(meta, fmt.Sprintf("program=%q", RedactDiagnostic(e.Program)))
	}
	if e.Role != "" {
		meta = append(meta, "role="+RedactDiagnostic(e.Role))
	}
	reason := RedactDiagnostic(e.Reason)
	if len(meta) > 0 && reason != "" {
		return fmt.Sprintf("%s (%s): %s", ErrProgramRefused, strings.Join(meta, ", "), reason)
	}
	if len(meta) > 0 {
		return fmt.Sprintf("%s (%s)", ErrProgramRefused, strings.Join(meta, ", "))
	}
	if reason != "" {
		return fmt.Sprintf("%s: %s", ErrProgramRefused, reason)
	}
	return ErrProgramRefused.Error()
}

// GoString formats e with diagnostics redacted.
func (e *ProgramRefusedError) GoString() string {
	if e == nil {
		return "(*lfs.ProgramRefusedError)(nil)"
	}
	return fmt.Sprintf("&lfs.ProgramRefusedError{%q}", e.Error())
}

// Kind returns [ErrProgramRefused], or "" if e is nil.
func (e *ProgramRefusedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrProgramRefused
}

// Is matches [ErrProgramRefused].
func (e *ProgramRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrProgramRefused
}

// Unwrap returns e.Cause.
func (e *ProgramRefusedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// IsProgramRefusal marks [*ProgramRefusedError] for cross-package refusal checks.
func (e *ProgramRefusedError) IsProgramRefusal() bool { return e != nil }

// RequestDeniedError reports that host policy denied an LFS request before any
// existence-dependent lookup.
type RequestDeniedError struct {
	Path   string
	Reason string
	Cause  error
}

// Error formats e with diagnostics redacted.
func (e *RequestDeniedError) Error() string {
	if e == nil {
		return ErrRequestDenied.Error()
	}
	var meta []string
	if e.Path != "" {
		meta = append(meta, fmt.Sprintf("path=%q", RedactDiagnostic(e.Path)))
	}
	reason := RedactDiagnostic(e.Reason)
	if len(meta) > 0 && reason != "" {
		return fmt.Sprintf("%s (%s): %s", ErrRequestDenied, strings.Join(meta, ", "), reason)
	}
	if len(meta) > 0 {
		return fmt.Sprintf("%s (%s)", ErrRequestDenied, strings.Join(meta, ", "))
	}
	if reason != "" {
		return fmt.Sprintf("%s: %s", ErrRequestDenied, reason)
	}
	return ErrRequestDenied.Error()
}

// GoString formats e with diagnostics redacted.
func (e *RequestDeniedError) GoString() string {
	if e == nil {
		return "(*lfs.RequestDeniedError)(nil)"
	}
	return fmt.Sprintf("&lfs.RequestDeniedError{%q}", e.Error())
}

// Kind returns [ErrRequestDenied], or "" if e is nil.
func (e *RequestDeniedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrRequestDenied
}

// Is matches [ErrRequestDenied].
func (e *RequestDeniedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrRequestDenied
}

// Unwrap returns e.Cause.
func (e *RequestDeniedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// IsRequestDenied marks [*RequestDeniedError] for cross-package denial checks.
func (e *RequestDeniedError) IsRequestDenied() bool { return e != nil }

// ServingFunctionFailedError reports a non-cancellation error returned by a
// host-supplied LFS serving callback.
type ServingFunctionFailedError struct {
	Phase  string
	Role   string
	Reason string
	Cause  error
}

// Error formats e with diagnostics redacted.
func (e *ServingFunctionFailedError) Error() string {
	if e == nil {
		return ErrServingFunctionFailed.Error()
	}
	var meta []string
	if e.Phase != "" {
		meta = append(meta, "phase="+RedactDiagnostic(e.Phase))
	}
	if e.Role != "" {
		meta = append(meta, "role="+RedactDiagnostic(e.Role))
	}
	reason := RedactDiagnostic(e.Reason)
	if len(meta) > 0 && reason != "" {
		return fmt.Sprintf("%s (%s): %s", ErrServingFunctionFailed, strings.Join(meta, ", "), reason)
	}
	if len(meta) > 0 {
		return fmt.Sprintf("%s (%s)", ErrServingFunctionFailed, strings.Join(meta, ", "))
	}
	if reason != "" {
		return fmt.Sprintf("%s: %s", ErrServingFunctionFailed, reason)
	}
	return ErrServingFunctionFailed.Error()
}

// GoString formats e with diagnostics redacted.
func (e *ServingFunctionFailedError) GoString() string {
	if e == nil {
		return "(*lfs.ServingFunctionFailedError)(nil)"
	}
	return fmt.Sprintf("&lfs.ServingFunctionFailedError{%q}", e.Error())
}

// Kind returns [ErrServingFunctionFailed], or "" if e is nil.
func (e *ServingFunctionFailedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrServingFunctionFailed
}

// Is matches [ErrServingFunctionFailed].
func (e *ServingFunctionFailedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrServingFunctionFailed
}

// Unwrap returns e.Cause.
func (e *ServingFunctionFailedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}
