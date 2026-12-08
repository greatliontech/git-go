// Package archive implements [object.Tree] tar (ustar/PAX) and zip/Zip64
// archive generation, entry-sequence encoders, and symmetric git-upload-archive
// client and serving endpoints over narrow object, reference, and transport
// capabilities without ambient filesystem or configuration access.
package archive

import (
	"cmp"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// MaxPathComponentBytes is the maximum byte length (4096) of a single archive
// path component under confined export safety checks.
const MaxPathComponentBytes = 4096

// ErrorKind classifies terminal local and remote archive failures.
type ErrorKind string

// Sentinel errors for [errors.Is] classification across archive generation and
// remote `git-upload-archive` operations.
const (
	// ErrInvalidOptions matches [*InvalidOptionsError] (unknown
	// format, invalid compression level or tar mode mask, unrepresentable or
	// missing tree-only timestamp, or unsupported command-filter request).
	ErrInvalidOptions ErrorKind = "archive: invalid archive options"
	// ErrFilterFailed matches [*FilterFailedError] (admitted configured archive
	// filter failed to start, consume input, finish, or deliver output).
	ErrFilterFailed ErrorKind = "archive: archive filter failed"
	// ErrInvalidRemoteArchiveRequest matches [*InvalidRemoteArchiveRequestError]
	// (unrepresentable wire argument, invalid bound, forbidden remote option,
	// unknown option, or invalid archive argument combination).
	ErrInvalidRemoteArchiveRequest ErrorKind = "archive: invalid remote archive request"
	// ErrRemoteArchiveFailed matches [*RemoteArchiveFailedError] (peer NACK,
	// ERR, or fatal sideband band-3 reply).
	ErrRemoteArchiveFailed ErrorKind = "archive: remote archive failed"
	// ErrStorageFailure matches [*StorageFailureError] (destination writer or
	// compressor stream failure).
	ErrStorageFailure ErrorKind = "archive: storage failure"
	// ErrUnsafePath matches [*UnsafePathError] (archive path violates confined
	// export structural or entry-validator safety rules).
	ErrUnsafePath ErrorKind = "archive: unsafe path"
	// ErrNotRepresentable matches [*NotRepresentableError] (archive entry path
	// or metadata cannot be represented in the target container format).
	ErrNotRepresentable ErrorKind = "archive: not representable"
	// ErrPathConflict matches [*PathConflictError] (duplicate archive path or
	// file/directory/gitlink descendant collision under confined export).
	ErrPathConflict ErrorKind = "archive: archive path conflict"
	// ErrNothingMatched matches [*NothingMatchedError] (an explicit archive
	// path item matched no entry in the archived tree).
	ErrNothingMatched ErrorKind = "archive: nothing matched"
)

// Error returns the canonical sentinel label for k.
func (k ErrorKind) Error() string { return string(k) }

// CompletedEntryRecord identifies one completed or in-flight entry by both its
// zero-based sequence ordinal and archive path name so repeated names under the
// native profile remain distinguishable.
type CompletedEntryRecord struct {
	Ordinal int
	Path    string
}

// InvalidOptionsError reports an invalid local archive format, mask,
// compression level, timestamp, or command-filter selection.
type InvalidOptionsError struct {
	Option string
	Value  string
	Reason string
	Cause  error
}

// Kind returns [ErrInvalidOptions], or "" when e is nil.
func (e *InvalidOptionsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidOptions
}

// Error formats e for diagnostics.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Option != "" && e.Value != "" {
		return fmt.Sprintf("archive: invalid option %s (%q): %s", e.Option, e.Value, e.Reason)
	}
	if e.Option != "" {
		return fmt.Sprintf("archive: invalid option %s: %s", e.Option, e.Reason)
	}
	return "archive: invalid archive options: " + e.Reason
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

// FilterFailedError reports failure of an admitted external or custom
// tar stream filter alongside delivered partial-output metadata.
type FilterFailedError struct {
	Filter           string
	Phase            string
	ExitCode         int
	BytesDelivered   int64
	CompletedEntries []CompletedEntryRecord
	CurrentEntry     *CompletedEntryRecord
	Cause            error
}

// Kind returns [ErrFilterFailed], or "" when e is nil.
func (e *FilterFailedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrFilterFailed
}

// Error formats e with filter identity, phase, and delivered byte count.
func (e *FilterFailedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Cause != nil {
		return fmt.Sprintf("archive: filter %q failed during %s (%d bytes delivered): %v", e.Filter, e.Phase, e.BytesDelivered, e.Cause)
	}
	return fmt.Sprintf("archive: filter %q failed during %s (exit %d, %d bytes delivered)", e.Filter, e.Phase, e.ExitCode, e.BytesDelivered)
}

// Is matches [ErrFilterFailed].
func (e *FilterFailedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrFilterFailed
}

// Unwrap returns e.Cause.
func (e *FilterFailedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// StreamFailureError wraps an object, conversion, compressor, output
// destination, or cancellation failure that occurred after zero or more archive
// bytes were delivered, retaining exact partial-output accounting without
// claiming a valid archive.
type StreamFailureError struct {
	Phase            string
	BytesDelivered   int64
	CompletedEntries []CompletedEntryRecord
	CurrentEntry     *CompletedEntryRecord
	Cause            error
}

// Error formats e with partial-output progress and cause.
func (e *StreamFailureError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Cause != nil {
		return fmt.Sprintf("archive: %s failed after %d bytes (%d completed entries): %v", e.Phase, e.BytesDelivered, len(e.CompletedEntries), e.Cause)
	}
	return fmt.Sprintf("archive: %s failed after %d bytes", e.Phase, e.BytesDelivered)
}

// Unwrap returns e.Cause so callers preserve [ErrStorageFailure],
// `object.ErrMissingObject`, `context.Canceled`, or callback error kinds.
func (e *StreamFailureError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// StorageFailureError reports an output destination or compressor stream
// failure during archive generation or remote archive delivery.
type StorageFailureError struct {
	Op    string
	Path  string
	Cause error
}

// Kind returns [ErrStorageFailure], or "" when e is nil.
func (e *StorageFailureError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrStorageFailure
}

// Error formats e for diagnostics.
func (e *StorageFailureError) Error() string {
	if e == nil {
		return ErrStorageFailure.Error()
	}
	if e.Path != "" && e.Cause != nil {
		return fmt.Sprintf("archive: %s (%q): %v", e.Op, e.Path, e.Cause)
	}
	if e.Op != "" && e.Cause != nil {
		return fmt.Sprintf("archive: %s: %v", e.Op, e.Cause)
	}
	if e.Cause != nil {
		return fmt.Sprintf("%s: %v", ErrStorageFailure, e.Cause)
	}
	return ErrStorageFailure.Error()
}

// Is matches [ErrStorageFailure].
func (e *StorageFailureError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrStorageFailure
}

// Unwrap returns e.Cause.
func (e *StorageFailureError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// UnsafePathError reports a confined-export archive path that violates
// structural path safety or a caller-supplied [index.EntryValidator].
type UnsafePathError struct {
	Path  string
	Rule  string
	Cause error
}

// Kind returns [ErrUnsafePath], or "" when e is nil.
func (e *UnsafePathError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrUnsafePath
}

// Error formats e for diagnostics.
func (e *UnsafePathError) Error() string {
	if e == nil {
		return ErrUnsafePath.Error()
	}
	return fmt.Sprintf("archive: unsafe path %q (%s)", e.Path, e.Rule)
}

// Is matches [ErrUnsafePath].
func (e *UnsafePathError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrUnsafePath
}

// Unwrap returns e.Cause.
func (e *UnsafePathError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// NotRepresentableError reports an archive path or attribute that cannot be
// represented in the selected container format (such as zip paths exceeding
// 65,535 bytes).
type NotRepresentableError struct {
	Paths    []string
	Property string
	Reason   string
}

// Kind returns [ErrNotRepresentable], or "" when e is nil.
func (e *NotRepresentableError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrNotRepresentable
}

// Error formats e for diagnostics.
func (e *NotRepresentableError) Error() string {
	if e == nil {
		return ErrNotRepresentable.Error()
	}
	if e.Reason != "" {
		return fmt.Sprintf("archive: not representable (%s): %s", e.Property, e.Reason)
	}
	return fmt.Sprintf("archive: not representable (%s)", e.Property)
}

// Is matches [ErrNotRepresentable].
func (e *NotRepresentableError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrNotRepresentable
}

// PathConflict describes one duplicate or file/descendant archive path
// collision refused under [ProfileConfinedExport].
type PathConflict struct {
	Path   string
	Detail string
}

// PathConflictError reports one or more [PathConflict] collisions in the
// emitted archive path set under [ProfileConfinedExport] before any archive
// bytes are written.
type PathConflictError struct {
	Conflicts []PathConflict
	Reason    string
}

// Kind returns [ErrPathConflict], or "" when e is nil.
func (e *PathConflictError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrPathConflict
}

// Error formats e for diagnostics.
func (e *PathConflictError) Error() string {
	if e == nil {
		return ErrPathConflict.Error()
	}
	if len(e.Conflicts) > 0 {
		return fmt.Sprintf("archive: path conflict at %q: %s", e.Conflicts[0].Path, cmp.Or(e.Conflicts[0].Detail, e.Reason))
	}
	if e.Reason != "" {
		return "archive: path conflict: " + e.Reason
	}
	return ErrPathConflict.Error()
}

// Is matches [ErrPathConflict].
func (e *PathConflictError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrPathConflict
}

// NothingMatchedError reports that one or more explicit archive path items
// matched no entry in the archived tree.
type NothingMatchedError struct {
	Items []string
}

// Kind returns [ErrNothingMatched], or "" when e is nil.
func (e *NothingMatchedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrNothingMatched
}

// Error formats e for diagnostics.
func (e *NothingMatchedError) Error() string {
	if e == nil {
		return ErrNothingMatched.Error()
	}
	if len(e.Items) > 0 {
		return fmt.Sprintf("archive: pathspec %v did not match any files", e.Items)
	}
	return ErrNothingMatched.Error()
}

// Is matches [ErrNothingMatched].
func (e *NothingMatchedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrNothingMatched
}

// CheckArchivePath validates a slash-separated relative archive path against
// structural path-safety invariants (non-empty, no NUL byte, no leading or
// trailing '/', no empty '//' segment, no '.' or '..' segment, and no segment
// exceeding [MaxPathComponentBytes]) plus validator when non-nil, returning
// [*UnsafePathError] on any violation.
func CheckArchivePath(path string, mode object.Mode, validator index.EntryValidator) error {
	if path == "" {
		return &UnsafePathError{Path: path, Rule: "empty-path"}
	}
	if strings.IndexByte(path, 0) >= 0 {
		return &UnsafePathError{Path: path, Rule: "nul-byte"}
	}
	if strings.HasPrefix(path, "/") || strings.HasSuffix(path, "/") {
		return &UnsafePathError{Path: path, Rule: "slash-boundary"}
	}
	for rest := path; ; {
		var seg string
		slash := strings.IndexByte(rest, '/')
		if slash == 0 {
			return &UnsafePathError{Path: path, Rule: "empty-component"}
		}
		if slash > 0 {
			seg, rest = rest[:slash], rest[slash+1:]
		} else {
			seg = rest
		}
		switch seg {
		case ".":
			return &UnsafePathError{Path: path, Rule: "dot-component"}
		case "..":
			return &UnsafePathError{Path: path, Rule: "dotdot-component"}
		}
		if len(seg) > MaxPathComponentBytes {
			return &UnsafePathError{Path: path, Rule: "component-too-long"}
		}
		if slash < 0 {
			break
		}
	}
	hasValidator := validator != nil
	if fn, ok := validator.(index.EntryValidatorFunc); ok && fn == nil {
		hasValidator = false
	}
	if hasValidator {
		checkMode := mode
		if checkMode == 0 {
			checkMode = object.ModeRegular
		}
		if err := validator.ValidateEntry(path, checkMode, index.StageMerged); err != nil {
			return &UnsafePathError{
				Path:  path,
				Rule:  err.Error(),
				Cause: err,
			}
		}
	}
	return nil
}

// InvalidRemoteArchiveRequestError reports an invalid client or wire
// `git-upload-archive` option, forbidden host-path/exec flag, or tree-ish
// syntax violation.
type InvalidRemoteArchiveRequestError struct {
	Destination string
	Phase       string
	Position    int
	Argument    string
	Option      string
	Reason      string
	Cause       error
}

// Kind returns [ErrInvalidRemoteArchiveRequest], or "" when e is nil.
func (e *InvalidRemoteArchiveRequestError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidRemoteArchiveRequest
}

// Error formats e with secret-redacted destination and offending argument.
func (e *InvalidRemoteArchiveRequestError) Error() string {
	if e == nil {
		return "<nil>"
	}
	reason := credential.RedactText(urlpolicy.RedactInlineURLs(e.Reason))
	dest := urlpolicy.RedactURL(e.Destination)
	if dest != "" {
		return fmt.Sprintf("archive: invalid remote archive request for %s (%s): %s", dest, e.Option, reason)
	}
	if e.Option != "" {
		return fmt.Sprintf("archive: invalid remote archive request (%s): %s", e.Option, reason)
	}
	return "archive: invalid remote archive request: " + reason
}

// GoString redacts any URL secrets when formatted with `%#v`.
func (e *InvalidRemoteArchiveRequestError) GoString() string {
	if e == nil {
		return "(*archive.InvalidRemoteArchiveRequestError)(nil)"
	}
	return fmt.Sprintf("&archive.InvalidRemoteArchiveRequestError{Destination:%q, Phase:%q, Option:%q, Reason:%q}",
		urlpolicy.RedactURL(e.Destination), e.Phase, e.Option, credential.RedactText(urlpolicy.RedactInlineURLs(e.Reason)))
}

// Is matches [ErrInvalidRemoteArchiveRequest].
func (e *InvalidRemoteArchiveRequestError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidRemoteArchiveRequest
}

// Unwrap returns e.Cause.
func (e *InvalidRemoteArchiveRequestError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// RemoteArchiveFailedError reports a peer's `NACK`, `ERR`, or fatal sideband
// band-3 reply during a remote archive exchange, retaining redacted peer text
// and partial emitted byte counts.
type RemoteArchiveFailedError struct {
	Destination  string
	Phase        string
	ReplyKind    string // "NACK", "ERR", or "band-3"
	RemoteReason string
	EmittedBytes int64
}

// Kind returns [ErrRemoteArchiveFailed], or "" when e is nil.
func (e *RemoteArchiveFailedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrRemoteArchiveFailed
}

// Error formats e with redacted destination and peer failure reason.
func (e *RemoteArchiveFailedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	reason := credential.RedactText(urlpolicy.RedactInlineURLs(e.RemoteReason))
	dest := urlpolicy.RedactURL(e.Destination)
	if dest != "" {
		return fmt.Sprintf("archive: remote archive failed at %s (%s): %s", dest, e.ReplyKind, reason)
	}
	return fmt.Sprintf("archive: remote archive failed (%s): %s", e.ReplyKind, reason)
}

// GoString redacts any URL or credential secrets when formatted with `%#v`.
func (e *RemoteArchiveFailedError) GoString() string {
	if e == nil {
		return "(*archive.RemoteArchiveFailedError)(nil)"
	}
	return fmt.Sprintf("&archive.RemoteArchiveFailedError{Destination:%q, Phase:%q, ReplyKind:%q, RemoteReason:%q, EmittedBytes:%d}",
		urlpolicy.RedactURL(e.Destination), e.Phase, e.ReplyKind, credential.RedactText(urlpolicy.RedactInlineURLs(e.RemoteReason)), e.EmittedBytes)
}

// Is matches [ErrRemoteArchiveFailed].
func (e *RemoteArchiveFailedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrRemoteArchiveFailed
}

// RemoteArchiveError wraps dependency, protocol, carrier, approval, authority,
// or output failures during client or server `git-upload-archive` calls while
// retaining phase, redacted destination, admitted name/ID, bound, emitted byte
// count, and partial service record.
type RemoteArchiveError struct {
	Destination  string
	Phase        string
	Position     int
	Packet       string
	AdmittedName string
	AdmittedID   object.ID
	ApprovalNote string
	Bound        string
	EmittedBytes int64
	Record       *ServiceRecord
	Cause        error
}

// Error formats e with redacted destination and phase.
func (e *RemoteArchiveError) Error() string {
	if e == nil {
		return "<nil>"
	}
	dest := urlpolicy.RedactURL(e.Destination)
	if dest != "" && e.Cause != nil {
		return fmt.Sprintf("archive: %s for %s: %v", e.Phase, dest, e.Cause)
	}
	if e.Cause != nil {
		return fmt.Sprintf("archive: %s: %v", e.Phase, e.Cause)
	}
	return fmt.Sprintf("archive: %s failed", e.Phase)
}

// GoString redacts destination and packet fields when formatted with `%#v`.
func (e *RemoteArchiveError) GoString() string {
	if e == nil {
		return "(*archive.RemoteArchiveError)(nil)"
	}
	return fmt.Sprintf("&archive.RemoteArchiveError{Destination:%q, Phase:%q, Position:%d, Bound:%q, EmittedBytes:%d}",
		urlpolicy.RedactURL(e.Destination), e.Phase, e.Position, e.Bound, e.EmittedBytes)
}

// Unwrap returns e.Cause so callers preserve the underlying protocol, carrier,
// approval, membership, storage, or cancellation error kind.
func (e *RemoteArchiveError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}
