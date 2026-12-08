// Package replace implements Git replacement-reference workflows, including
// creating, listing, and deleting replacement refs, grafting commit parents,
// converting legacy graft files, and editing raw object payloads over
// object/replace. Mutating operations take an explicit [Target] (and [List]
// accepts narrow object and reference readers) with typed options without
// reading ambient configuration or OS globals.
//
// # Start Here
//
//   - [ForRepository] and [ForStores]: build a [Target] from a repository or
//     narrow object and reference stores.
//   - [Create], [Delete], and [List]: manage replacement references under the
//     replacement namespace.
//   - [Graft], [ConvertGrafts], and [ConvertGraftFile]: rewrite commit parent
//     lists as replacement commits or migrate a legacy info/grafts file.
//   - [EditRaw]: create a replacement object from an edited raw object
//     payload.
package replace

import (
	"fmt"
	"slices"

	"github.com/greatliontech/git-go/object"
)

// ErrorKind classifies porcelain-level replacement errors for [errors.Is]
// matching.
type ErrorKind string

// String returns the canonical sentinel description of k.
func (k ErrorKind) String() string { return string(k) }

// Error returns the canonical sentinel description of k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrInvalidOptions indicates an invalid porcelain option such as an alternate
	// replacement namespace outside `refs/replace/`.
	ErrInvalidOptions ErrorKind = "replace: invalid porcelain options"

	// ErrPreconditionFailed indicates a violated porcelain precondition such as a
	// direct graft or raw edit producing an unchanged object ID or a retained
	// mergetag whose target is no longer a parent.
	ErrPreconditionFailed ErrorKind = "replace: precondition failed"
)

// InvalidOptionsError reports an invalid porcelain option supplied to a
// replacement operation.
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

// PreconditionError reports a violated replacement precondition.
type PreconditionError struct {
	Operation   string
	RequestedID object.ID
	SelectedID  object.ID
	Rule        string
	Reason      string
}

// Kind returns [ErrPreconditionFailed], or "" when e is nil.
func (e *PreconditionError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrPreconditionFailed
}

// Error formats e.
func (e *PreconditionError) Error() string {
	if e == nil {
		return "<nil>"
	}
	msg := string(ErrPreconditionFailed)
	if e.Operation != "" {
		msg += " in " + e.Operation
	}
	if e.RequestedID.IsSet() {
		msg += " for " + e.RequestedID.String()
	}
	if e.Reason != "" {
		msg += ": " + e.Reason
	}
	return msg
}

// Is matches [ErrPreconditionFailed].
func (e *PreconditionError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrPreconditionFailed
}

// PublishFailureError wraps an underlying object-store or reference-batch
// failure during `Graft` or `EditRaw`, retaining any already-persisted
// replacement object ID and unknown-outcome status.
type PublishFailureError struct {
	Operation    string
	RequestedID  object.ID
	SelectedID   object.ID
	PersistedID  object.ID
	HasPersisted bool
	Unknown      bool
	Cause        error
}

// Error formats e.
func (e *PublishFailureError) Error() string {
	if e == nil {
		return "<nil>"
	}
	msg := "replace"
	if e.Operation != "" {
		msg += " " + e.Operation
	}
	if e.RequestedID.IsSet() {
		msg += " " + e.RequestedID.String()
	}
	if e.HasPersisted {
		msg += fmt.Sprintf(" (persisted %s)", e.PersistedID)
	}
	if e.Cause != nil {
		msg += ": " + e.Cause.Error()
	}
	return msg
}

// Unwrap returns the underlying dependency error.
func (e *PublishFailureError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// ConvertError reports a failure during [ConvertGraftFile], retaining every
// completed line, the 1-based failed line number and text, unattempted line
// numbers, and whether the input graft file was retained.
type ConvertError struct {
	Path              string
	Line              int
	RawLine           string
	OriginalID        object.ID
	Completed         []GraftLineResult
	Unattempted       []int
	InputFileRetained bool
	UnknownRemove     bool
	Cause             error
}

// Error formats e.
func (e *ConvertError) Error() string {
	if e == nil {
		return "<nil>"
	}
	msg := "replace convert-graft-file"
	if e.Line > 0 {
		msg += fmt.Sprintf(" line %d", e.Line)
	}
	if e.OriginalID.IsSet() {
		msg += " (" + e.OriginalID.String() + ")"
	}
	if e.Cause != nil {
		msg += ": " + e.Cause.Error()
	}
	return msg
}

// Unwrap returns the underlying error.
func (e *ConvertError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func newConvertErr(
	path string,
	line int,
	rawLine string,
	origID object.ID,
	completed []GraftLineResult,
	unattempted []int,
	retained bool,
	cause error,
) error {
	return &ConvertError{
		Path:              path,
		Line:              line,
		RawLine:           rawLine,
		OriginalID:        origID,
		Completed:         slices.Clone(completed),
		Unattempted:       slices.Clone(unattempted),
		InputFileRetained: retained,
		Cause:             cause,
	}
}

// MalformedCommitHeaderError reports a corrupt or unparseable raw commit header
// encountered during grafting, matching [object.ErrCorrupt].
type MalformedCommitHeaderError struct {
	RequestedID object.ID
	Reason      string
}

// Error formats e.
func (e *MalformedCommitHeaderError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.RequestedID.IsSet() {
		return "replace: commit " + e.RequestedID.String() + ": " + e.Reason
	}
	return "replace: " + e.Reason
}

// Is matches [object.ErrCorrupt].
func (e *MalformedCommitHeaderError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == object.ErrCorrupt
}
