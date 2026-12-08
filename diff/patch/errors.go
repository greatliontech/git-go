// Package patch implements structured patch domain types, patch construction
// from tree differences, ordinary unified, Git, and binary literal/pack-delta
// base85 patch wire rendering, lossless wire round-trip parsing, Git stable
// patch-ID computation, and destination-free two-way and three-way patch
// application.
package patch

import (
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/lib/whitespace"
	"github.com/greatliontech/git-go/object"
)

// ErrorKind classifies errors originating in the patch package and serves as
// the immutable error sentinel for [errors.Is] comparisons.
type ErrorKind string

// Error returns the human-readable description of k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrInvalidPatchOptions indicates an invalid patch construction, rendering, or
	// reconstruction option.
	ErrInvalidPatchOptions ErrorKind = "patch: invalid patch options"
	// ErrMalformedPatch indicates invalid patch syntax, inconsistent headers or
	// hunk counts, invalid quoting or binary encoding, or inconsistent
	// caller-supplied patch data.
	ErrMalformedPatch ErrorKind = "patch: malformed patch"
	// ErrStorageFailure indicates a failure accessing adapter temporary files,
	// explicit textconv caches, or removing temporary files during cleanup.
	ErrStorageFailure ErrorKind = "patch: storage failure"
	// ErrInvalidApplyOptions indicates an invalid patch application option,
	// negative strip/context count, or incompatible three-way and reject choices.
	ErrInvalidApplyOptions ErrorKind = "patch: invalid apply options"
	// ErrEmptyPatchRefused indicates application input containing no patch when
	// AllowEmpty is false.
	ErrEmptyPatchRefused ErrorKind = "patch: empty patch refused"
	// ErrUnsafePath indicates a read or write path outside its root, rejected by
	// path safety policy, or traversing a symbolic link.
	ErrUnsafePath ErrorKind = "patch: unsafe path"
	// ErrPatchNotApplicable indicates failed preimage/index agreement, hunk
	// mismatch, binary verification failure, forbidden whitespace error,
	// unavailable three-way fallback base, or expected-postimage mismatch.
	ErrPatchNotApplicable ErrorKind = "patch: patch not applicable"
	// ErrStalePlan indicates that the target tree changed since the
	// ApplicationReport was computed.
	ErrStalePlan ErrorKind = "patch: stale application report"
)

// InvalidPatchOptionsError reports an invalid patch option, missing generation
// metadata, incompatible reconstruction metadata, or out-of-domain conversion
// answer.
type InvalidPatchOptionsError struct {
	Option string
	Role   string
	Value  string
	Reason string
	Cause  error
}

// Kind returns [ErrInvalidPatchOptions].
func (e *InvalidPatchOptionsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidPatchOptions
}

// Error returns the formatted error message.
func (e *InvalidPatchOptionsError) Error() string {
	if e == nil {
		return "<nil>"
	}
	target := e.Option
	if target == "" {
		target = e.Role
	}
	if e.Cause != nil {
		return fmt.Sprintf("patch: invalid option %s (%q): %s: %v", target, e.Value, e.Reason, e.Cause)
	}
	if e.Value != "" {
		return fmt.Sprintf("patch: invalid option %s (%q): %s", target, e.Value, e.Reason)
	}
	return fmt.Sprintf("patch: invalid option %s: %s", target, e.Reason)
}

// Unwrap returns Cause if non-nil, or ErrInvalidPatchOptions.
func (e *InvalidPatchOptionsError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrInvalidPatchOptions
}

// Is reports whether target matches ErrInvalidPatchOptions.
func (e *InvalidPatchOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidPatchOptions
}

// MalformedPatchError reports malformed patch wire syntax or inconsistent
// caller-supplied patch data.
type MalformedPatchError struct {
	Offset  int
	Section string
	Reason  string
	Cause   error
}

// Kind returns [ErrMalformedPatch].
func (e *MalformedPatchError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrMalformedPatch
}

// Error returns the formatted error message.
func (e *MalformedPatchError) Error() string {
	if e == nil {
		return "<nil>"
	}
	sec := e.Section
	if sec == "" {
		sec = "patch"
	}
	if e.Cause != nil {
		return fmt.Sprintf("patch: malformed %s at byte %d: %s: %v", sec, e.Offset, e.Reason, e.Cause)
	}
	return fmt.Sprintf("patch: malformed %s at byte %d: %s", sec, e.Offset, e.Reason)
}

// Unwrap returns Cause if non-nil, or ErrMalformedPatch.
func (e *MalformedPatchError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrMalformedPatch
}

// Is reports whether target matches ErrMalformedPatch.
func (e *MalformedPatchError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrMalformedPatch
}

// StorageFailureError reports a failure accessing an explicit textconv cache or
// adapter temporary file, or removing temporary files on cleanup.
type StorageFailureError struct {
	Operation string
	Paths     []string
	Reason    string
	Cause     error
}

// Kind returns [ErrStorageFailure].
func (e *StorageFailureError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrStorageFailure
}

// Error returns the formatted error message.
func (e *StorageFailureError) Error() string {
	if e == nil {
		return "<nil>"
	}
	paths := strings.Join(e.Paths, ", ")
	if e.Cause != nil {
		if paths != "" {
			return fmt.Sprintf("patch: storage failure during %s (%s): %s: %v", e.Operation, paths, e.Reason, e.Cause)
		}
		return fmt.Sprintf("patch: storage failure during %s: %s: %v", e.Operation, e.Reason, e.Cause)
	}
	if paths != "" {
		return fmt.Sprintf("patch: storage failure during %s (%s): %s", e.Operation, paths, e.Reason)
	}
	return fmt.Sprintf("patch: storage failure during %s: %s", e.Operation, e.Reason)
}

// Unwrap returns Cause if non-nil, or ErrStorageFailure.
func (e *StorageFailureError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrStorageFailure
}

// Is reports whether target matches ErrStorageFailure or object.ErrStorageFailure.
func (e *StorageFailureError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrStorageFailure || target == object.ErrStorageFailure
}

// ApplyFailureCondition classifies the specific applicability condition that
// caused a patch or hunk to fail.
type ApplyFailureCondition string

const (
	// ConditionHunkMismatch indicates that a text hunk's context or preimage lines
	// did not match the target content.
	ConditionHunkMismatch ApplyFailureCondition = "hunk_mismatch"
	// ConditionPreimageMissing indicates that a patch expected an existing file
	// that is absent from the target state.
	ConditionPreimageMissing ApplyFailureCondition = "preimage_missing"
	// ConditionTargetExists indicates that a creation, rename, or copy target path
	// is already occupied.
	ConditionTargetExists ApplyFailureCondition = "target_exists"
	// ConditionIndexMismatch indicates that the target entry does not match the
	// staged index state required for index-checked application.
	ConditionIndexMismatch ApplyFailureCondition = "index_mismatch"
	// ConditionModeMismatch indicates that the target file's mode conflicts with
	// the old mode declared by the patch.
	ConditionModeMismatch ApplyFailureCondition = "mode_mismatch"
	// ConditionPathDeleted indicates that the target path was already deleted by an
	// earlier patch in the same application batch.
	ConditionPathDeleted ApplyFailureCondition = "path_deleted"
	// ConditionRemovalLeavesContent indicates that a file-deletion patch left
	// unremoved content in the postimage.
	ConditionRemovalLeavesContent ApplyFailureCondition = "removal_leaves_content"
	// ConditionBinaryMissingFullIndex indicates that a binary patch lacked the
	// unabbreviated old and new blob object IDs needed for verification.
	ConditionBinaryMissingFullIndex ApplyFailureCondition = "binary_missing_full_index"
	// ConditionBinaryPreimageMismatch indicates that the target's blob content did
	// not hash to the binary patch's expected preimage object ID.
	ConditionBinaryPreimageMismatch ApplyFailureCondition = "binary_preimage_mismatch"
	// ConditionBinaryResultMismatch indicates that applying a binary literal or
	// delta payload did not produce the expected postimage object ID or empty deletion.
	ConditionBinaryResultMismatch ApplyFailureCondition = "binary_result_mismatch"
	// ConditionBinaryDeltaFailed indicates that decoding or applying a binary
	// pack-delta payload failed against the preimage bytes.
	ConditionBinaryDeltaFailed ApplyFailureCondition = "binary_delta_failed"
	// ConditionBinaryMissingPayload indicates that a binary patch or notice omitted
	// the literal or delta payload required to materialize the result.
	ConditionBinaryMissingPayload ApplyFailureCondition = "binary_missing_payload"
	// ConditionUnsupportedPatchShape indicates a patch header or hunk combination
	// that cannot be applied or recounted structurally.
	ConditionUnsupportedPatchShape ApplyFailureCondition = "unsupported_patch_shape"
	// ConditionWhitespaceError indicates a whitespace violation under a fatal
	// whitespace-error policy.
	ConditionWhitespaceError ApplyFailureCondition = "whitespace_error"
	// ConditionThreeWayUnavailable indicates that three-way fallback could not
	// resolve the required ancestor or blob objects.
	ConditionThreeWayUnavailable ApplyFailureCondition = "threeway_unavailable"
	// ConditionThreeWayConflict indicates that three-way fallback produced merge
	// conflicts when conflicts were configured as fatal.
	ConditionThreeWayConflict ApplyFailureCondition = "three_way_conflict"
	// ConditionExpectedPostimageMismatch indicates that the computed postimage did
	// not match the patch's declared postimage object ID.
	ConditionExpectedPostimageMismatch ApplyFailureCondition = "expected_postimage_mismatch"
	// ConditionSubmoduleMismatch indicates that a gitlink patch's preimage commit
	// ID did not match the target submodule entry.
	ConditionSubmoduleMismatch ApplyFailureCondition = "submodule_mismatch"
)

// PathFailure records one failing selected path or hunk in a refused patch
// application.
type PathFailure struct {
	Path         string
	PatchOrdinal int
	HunkOrdinal  int
	Condition    ApplyFailureCondition
	Reason       string
}

// WhitespaceFinding records one structured whitespace violation discovered
// during patch application.
type WhitespaceFinding struct {
	Path         string
	PatchOrdinal int
	HunkOrdinal  int
	LineOrdinal  int
	LineText     string
	Flags        whitespace.Flag
	Spans        []whitespace.ViolationSpan
	Fixed        bool
}

// InvalidApplyOptionsError reports an invalid patch application option,
// negative strip or context count, or incompatible three-way and reject
// choices.
type InvalidApplyOptionsError struct {
	Path   string
	Option string
	Value  string
	Reason string
	Cause  error
}

// Kind returns [ErrInvalidApplyOptions].
func (e *InvalidApplyOptionsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidApplyOptions
}

// Error returns the formatted error message.
func (e *InvalidApplyOptionsError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Cause != nil {
		if e.Value != "" {
			return fmt.Sprintf("patch: invalid apply option %s (%q): %s: %v", e.Option, e.Value, e.Reason, e.Cause)
		}
		return fmt.Sprintf("patch: invalid apply option %s: %s: %v", e.Option, e.Reason, e.Cause)
	}
	if e.Value != "" {
		return fmt.Sprintf("patch: invalid apply option %s (%q): %s", e.Option, e.Value, e.Reason)
	}
	return fmt.Sprintf("patch: invalid apply option %s: %s", e.Option, e.Reason)
}

// Unwrap returns Cause if non-nil, or ErrInvalidApplyOptions.
func (e *InvalidApplyOptionsError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrInvalidApplyOptions
}

// Is reports whether target matches ErrInvalidApplyOptions.
func (e *InvalidApplyOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidApplyOptions
}

// EmptyPatchRefusedError reports that patch application input contained no
// patch when AllowEmpty was false.
type EmptyPatchRefusedError struct {
	Reason string
}

// Kind returns [ErrEmptyPatchRefused].
func (e *EmptyPatchRefusedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrEmptyPatchRefused
}

// Error returns the formatted error message.
func (e *EmptyPatchRefusedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Reason != "" {
		return fmt.Sprintf("patch: empty patch refused: %s", e.Reason)
	}
	return string(ErrEmptyPatchRefused)
}

// Unwrap returns ErrEmptyPatchRefused.
func (e *EmptyPatchRefusedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return ErrEmptyPatchRefused
}

// Is reports whether target matches ErrEmptyPatchRefused.
func (e *EmptyPatchRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrEmptyPatchRefused
}

// UnsafePathError reports that a read or write path escaped its root, violated
// the admitted path safety policy, or traversed a symbolic link.
type UnsafePathError struct {
	Path         string
	PatchOrdinal int
	Mode         object.Mode
	Reason       string
	Cause        error
}

// Kind returns [ErrUnsafePath].
func (e *UnsafePathError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrUnsafePath
}

// Error returns the formatted error message.
func (e *UnsafePathError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Cause != nil {
		return fmt.Sprintf("patch: unsafe path %q (patch #%d): %s: %v", e.Path, e.PatchOrdinal, e.Reason, e.Cause)
	}
	return fmt.Sprintf("patch: unsafe path %q (patch #%d): %s", e.Path, e.PatchOrdinal, e.Reason)
}

// Unwrap returns Cause if non-nil, or ErrUnsafePath.
func (e *UnsafePathError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrUnsafePath
}

// Is reports whether target matches ErrUnsafePath.
func (e *UnsafePathError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrUnsafePath
}

// NotApplicableError reports that one or more selected patches failed
// applicability, binary verification, three-way fallback, expected postimage,
// or fatal whitespace checks, carrying structured path/patch/hunk ordinals,
// failure conditions, whitespace findings, and the complete discovered failure
// report.
type NotApplicableError struct {
	Path               string
	PatchOrdinal       int
	HunkOrdinal        int
	Condition          ApplyFailureCondition
	Failures           []PathFailure
	WhitespaceFindings []WhitespaceFinding
	Report             *ApplicationReport
	Reason             string
	Cause              error
}

// Kind returns [ErrPatchNotApplicable].
func (e *NotApplicableError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrPatchNotApplicable
}

// Error returns the formatted error message.
func (e *NotApplicableError) Error() string {
	if e == nil {
		return "<nil>"
	}
	loc := e.Path
	if e.HunkOrdinal > 0 {
		loc = fmt.Sprintf("%s (patch #%d, hunk #%d)", e.Path, e.PatchOrdinal, e.HunkOrdinal)
	} else if e.PatchOrdinal > 0 && e.Path != "" {
		loc = fmt.Sprintf("%s (patch #%d)", e.Path, e.PatchOrdinal)
	}
	if e.Cause != nil {
		return fmt.Sprintf("patch: not applicable to %s [%s]: %s: %v", loc, e.Condition, e.Reason, e.Cause)
	}
	if loc != "" {
		return fmt.Sprintf("patch: not applicable to %s [%s]: %s", loc, e.Condition, e.Reason)
	}
	return fmt.Sprintf("patch: not applicable [%s]: %s", e.Condition, e.Reason)
}

// Unwrap returns Cause if non-nil, or ErrPatchNotApplicable.
func (e *NotApplicableError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrPatchNotApplicable
}

// Is reports whether target matches ErrPatchNotApplicable.
func (e *NotApplicableError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrPatchNotApplicable
}

// StaleApplicationReportError reports that the destination tree changed since
// the ApplicationReport was computed.
type StaleApplicationReportError struct {
	ExpectedTreeID object.ID
	ActualTreeID   object.ID
	Reason         string
}

// Kind returns [ErrStalePlan].
func (e *StaleApplicationReportError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrStalePlan
}

// Error returns the formatted error message.
func (e *StaleApplicationReportError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Reason != "" {
		return fmt.Sprintf("patch: stale application report (expected tree %s, got %s): %s", e.ExpectedTreeID, e.ActualTreeID, e.Reason)
	}
	return fmt.Sprintf("patch: stale application report (expected tree %s, got %s)", e.ExpectedTreeID, e.ActualTreeID)
}

// Unwrap returns ErrStalePlan.
func (e *StaleApplicationReportError) Unwrap() error {
	if e == nil {
		return nil
	}
	return ErrStalePlan
}

// Is reports whether target matches ErrStalePlan.
func (e *StaleApplicationReportError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrStalePlan
}
