// Package rerere implements Git's "reuse recorded resolution" workflows:
// conflict normalization and identity hashing, recorded preimage/postimage
// storage, three-way resolution replay, worktree conflict recording hooks,
// status/remaining/diff/clear/forget inspection, and stale-entry expiry.
// Operations take an explicit [Store] and typed options without reading
// ambient configuration or OS globals.
//
// # Start Here
//
//   - [NewMemStore] and [NewTreeStore]: create an in-memory or
//     confined-directory [Store] for recorded conflict resolutions.
//   - [Normalize] and [Resolve]: normalize conflict markers into canonical
//     identities and replay matching recorded resolutions without mutating
//     storage.
//   - [NewRecorder] and [RecordWorktree]: attach a [Recorder] to worktree
//     conflict hooks or record and replay conflicts directly on a worktree.
//   - [StatusWorktree], [RemainingWorktree], and [DiffWorktree] (plus
//     store-level [Status], [Remaining], and [Diff]): inspect tracked
//     conflicts and diffs against recorded preimages.
//   - [ClearWorktree], [ForgetWorktree], [Clear], and [Forget]: clear active
//     tracking state or forget recorded resolutions for selected paths.
//   - [Store.CountStale] and [Store.Expire]: count and expire stale
//     resolved and unresolved recordings.
package rerere

import (
	"fmt"
	"slices"
	"time"
)

// ErrorKind classifies rerere-specific errors for [errors.Is] matching.
type ErrorKind string

// String returns the canonical sentinel description of k.
func (k ErrorKind) String() string { return string(k) }

// Error returns the canonical sentinel description of k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrMalformedData indicates invalid conflict-marker structure, an invalid
	// supplied conflict identity or variant, or malformed `MERGE_RR` or recording
	// metadata.
	ErrMalformedData ErrorKind = "rerere: malformed rerere data"

	// ErrResolutionAbsent indicates that `Forget` found no remembered resolution
	// that replays cleanly for a selected conflict.
	ErrResolutionAbsent ErrorKind = "rerere: resolution absent"

	// ErrInvalidOptions indicates an invalid option or input supplied to a rerere
	// operation.
	ErrInvalidOptions ErrorKind = "rerere: invalid options"
)

// CacheStepKind identifies one completed or unknown-outcome recording/tracking
// mutation step.
type CacheStepKind string

const (
	// StepClaimPreimage indicates create-only preimage creation for a new variant.
	StepClaimPreimage CacheStepKind = "claim-preimage"
	// StepPublishPreimage indicates atomic replacement of a variant's preimage.
	StepPublishPreimage CacheStepKind = "publish-preimage"
	// StepPublishPostimage indicates atomic publication of a variant's postimage.
	StepPublishPostimage CacheStepKind = "publish-postimage"
	// StepTouchPostimage indicates updating a replayed postimage's modification time.
	StepTouchPostimage CacheStepKind = "touch-postimage"
	// StepRemoveThisimage indicates durable removal of a variant's thisimage.
	StepRemoveThisimage CacheStepKind = "remove-thisimage"
	// StepRemovePostimage indicates durable removal of a variant's postimage.
	StepRemovePostimage CacheStepKind = "remove-postimage"
	// StepRemovePreimage indicates durable removal of a variant's preimage.
	StepRemovePreimage CacheStepKind = "remove-preimage"
	// StepRemoveDir indicates removal of an empty `rr-cache/<hex>` directory.
	StepRemoveDir CacheStepKind = "remove-dir"
	// StepPublishTracking indicates atomic replacement of `MERGE_RR`.
	StepPublishTracking CacheStepKind = "publish-tracking"
	// StepRemoveTracking indicates durable removal of `MERGE_RR`.
	StepRemoveTracking CacheStepKind = "remove-tracking"
)

// Valid reports whether k is a defined [CacheStepKind].
func (k CacheStepKind) Valid() bool {
	switch k {
	case StepClaimPreimage, StepPublishPreimage, StepPublishPostimage,
		StepTouchPostimage, StepRemoveThisimage, StepRemovePostimage,
		StepRemovePreimage, StepRemoveDir, StepPublishTracking, StepRemoveTracking:
		return true
	default:
		return false
	}
}

// String returns the canonical name of k.
func (k CacheStepKind) String() string { return string(k) }

// CacheStep records one completed or unknown-outcome cache/tracking mutation
// step.
type CacheStep struct {
	Kind       CacheStepKind
	Path       string
	Identity   ConflictIdentity
	Variant    int
	HasVariant bool
	ModTime    time.Time
	HasModTime bool
}

// MalformedDataError reports malformed conflict markers, invalid supplied
// conflict identities or variant numbers, or corrupt `MERGE_RR` tracking bytes.
type MalformedDataError struct {
	Operation  string
	Path       string
	Identity   ConflictIdentity
	Variant    int
	HasVariant bool
	Field      string
	Offset     int
	HasOffset  bool
	Reason     string
	Cause      error
	Completed  []CacheStep
	Unknown    []CacheStep
}

// Kind returns [ErrMalformedData], or "" when e is nil.
func (e *MalformedDataError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrMalformedData
}

// Error formats e.
func (e *MalformedDataError) Error() string {
	if e == nil {
		return "<nil>"
	}
	msg := string(ErrMalformedData)
	if e.Operation != "" {
		msg += " (" + e.Operation + ")"
	}
	if e.Path != "" {
		msg += fmt.Sprintf(" path %q", e.Path)
	}
	if !e.Identity.IsZero() {
		msg += " id " + e.Identity.Hex()
	}
	if e.HasVariant {
		msg += fmt.Sprintf(" variant %d", e.Variant)
	}
	if e.Field != "" {
		msg += " field " + e.Field
	}
	if e.HasOffset {
		msg += fmt.Sprintf(" at byte %d", e.Offset)
	}
	if e.Reason != "" {
		msg += ": " + e.Reason
	} else if e.Cause != nil {
		msg += ": " + e.Cause.Error()
	}
	return msg
}

// Is matches [ErrMalformedData].
func (e *MalformedDataError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrMalformedData
}

// Unwrap returns the underlying cause, if any.
func (e *MalformedDataError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// ResolutionAbsentError reports that `Forget` found no remembered resolution
// that cleanly replays a selected current conflict.
type ResolutionAbsentError struct {
	Operation        string
	Path             string
	Identity         ConflictIdentity
	FailedPaths      []string
	UnattemptedPaths []string
	Completed        []CacheStep
	Unknown          []CacheStep
}

// Kind returns [ErrResolutionAbsent], or "" when e is nil.
func (e *ResolutionAbsentError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrResolutionAbsent
}

// Error formats e.
func (e *ResolutionAbsentError) Error() string {
	if e == nil {
		return "<nil>"
	}
	msg := string(ErrResolutionAbsent)
	if e.Path != "" {
		msg += fmt.Sprintf(" for %q", e.Path)
	}
	if !e.Identity.IsZero() {
		msg += " (" + e.Identity.Hex() + ")"
	}
	return msg
}

// Is matches [ErrResolutionAbsent].
func (e *ResolutionAbsentError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrResolutionAbsent
}

// InvalidOptionsError reports an invalid option or argument supplied to a
// rerere operation.
type InvalidOptionsError struct {
	Operation string
	Option    string
	Value     string
	Reason    string
	Cause     error
}

// Kind returns [ErrInvalidOptions], or "" when e is nil.
func (e *InvalidOptionsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidOptions
}

// Error formats e.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return "<nil>"
	}
	msg := string(ErrInvalidOptions)
	if e.Operation != "" {
		msg += " in " + e.Operation
	}
	if e.Option != "" {
		msg += " (" + e.Option + ")"
	}
	if e.Reason != "" {
		msg += ": " + e.Reason
	} else if e.Cause != nil {
		msg += ": " + e.Cause.Error()
	}
	return msg
}

// Is matches [ErrInvalidOptions].
func (e *InvalidOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidOptions
}

// Unwrap returns the underlying cause, if any.
func (e *InvalidOptionsError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// OperationFailureError wraps an underlying dependency failure while retaining
// the rerere operation context, path, identity, variant, completed cache steps,
// and unknown-outcome steps as structured data.
type OperationFailureError struct {
	Operation  string
	Path       string
	Identity   ConflictIdentity
	Variant    int
	HasVariant bool
	Cause      error
	Completed  []CacheStep
	Unknown    []CacheStep
}

// Error formats e.
func (e *OperationFailureError) Error() string {
	if e == nil {
		return "<nil>"
	}
	msg := "rerere"
	if e.Operation != "" {
		msg += " " + e.Operation
	}
	if e.Path != "" {
		msg += fmt.Sprintf(" %q", e.Path)
	}
	if !e.Identity.IsZero() {
		msg += " (" + e.Identity.Hex() + ")"
	}
	if e.Cause != nil {
		msg += ": " + e.Cause.Error()
	}
	return msg
}

// Unwrap returns the underlying dependency error so callers can match it via
// [errors.Is] and [errors.As].
func (e *OperationFailureError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func wrapOpFailure(
	op, path string,
	id ConflictIdentity,
	variant int,
	hasVariant bool,
	cause error,
	completed, unknown []CacheStep,
) error {
	if cause == nil {
		return nil
	}
	return &OperationFailureError{
		Operation:  op,
		Path:       path,
		Identity:   id,
		Variant:    variant,
		HasVariant: hasVariant,
		Cause:      cause,
		Completed:  slices.Clone(completed),
		Unknown:    slices.Clone(unknown),
	}
}
