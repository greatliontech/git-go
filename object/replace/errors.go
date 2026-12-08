package replace

import (
	"errors"
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// ErrorKind classifies domain errors originating in package replace.
type ErrorKind string

// Error returns the sentinel error string.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrInvalidReplacement reports a replacement reference or mapping entry
	// whose name suffix is not a canonical full-length lowercase non-null hex ID,
	// whose value is symbolic, broken, unset, null, or of a mismatched hash
	// format, or whose original ID duplicates another entry.
	ErrInvalidReplacement ErrorKind = "replace: invalid replacement"

	// ErrTypeMismatch reports a replacement edge whose unwrapped original and
	// target objects have different logical object kinds.
	ErrTypeMismatch ErrorKind = "replace: object type mismatch"

	// ErrChainRefused reports a replacement lookup that visits an object ID
	// twice (including a self-replacement) or requires a fifth replacement edge,
	// or a replacement creation request naming equal original and target IDs.
	ErrChainRefused ErrorKind = "replace: replacement chain refused"
)

// InvalidReplacementError describes a malformed or inadmissible replacement
// reference or mapping entry.
type InvalidReplacementError struct {
	RefName      string
	OriginalID   object.ID
	TargetID     object.ID
	Value        reference.Value
	Broken       bool
	BrokenDetail string
	RawBytes     []byte
	Reason       string
	Cause        error
}

// Error formats the invalid replacement error message.
func (e *InvalidReplacementError) Error() string {
	if e == nil {
		return ErrInvalidReplacement.Error()
	}
	if e.RefName != "" && e.Reason != "" {
		return fmt.Sprintf("invalid replacement %q: %s", e.RefName, e.Reason)
	}
	if e.RefName != "" {
		return fmt.Sprintf("invalid replacement %q", e.RefName)
	}
	if e.OriginalID.IsSet() && e.Reason != "" {
		return fmt.Sprintf("invalid replacement for %s: %s", e.OriginalID, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("invalid replacement: %s", e.Reason)
	}
	return ErrInvalidReplacement.Error()
}

// Is reports whether target matches [ErrInvalidReplacement].
func (e *InvalidReplacementError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidReplacement
}

// Unwrap returns the underlying cause, if any.
func (e *InvalidReplacementError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// TypeMismatchError describes a traversed replacement edge whose unwrapped
// original and replacement objects have different [object.Kind] values.
type TypeMismatchError struct {
	RequestedID  object.ID
	OriginalID   object.ID
	TargetID     object.ID
	OriginalKind object.Kind
	TargetKind   object.Kind
}

// Error formats the replacement object type mismatch error message.
func (e *TypeMismatchError) Error() string {
	if e == nil {
		return ErrTypeMismatch.Error()
	}
	if e.RequestedID.IsSet() && e.RequestedID != e.OriginalID {
		return fmt.Sprintf(
			"replacement type mismatch for %s at edge %s (%s) -> %s (%s)",
			e.RequestedID, e.OriginalID, e.OriginalKind, e.TargetID, e.TargetKind,
		)
	}
	return fmt.Sprintf(
		"replacement type mismatch for %s (%s) -> %s (%s)",
		e.OriginalID, e.OriginalKind, e.TargetID, e.TargetKind,
	)
}

// Is reports whether target matches [ErrTypeMismatch].
func (e *TypeMismatchError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrTypeMismatch
}

// ChainRefusedError describes a replacement lookup or creation refused due to
// a self-replacement, cycle, or exceeding [MaxDepth] replacement edges.
type ChainRefusedError struct {
	RequestedID object.ID
	Chain       []object.ID
	Reason      string
}

// Error formats the replacement chain refusal error message.
func (e *ChainRefusedError) Error() string {
	if e == nil {
		return ErrChainRefused.Error()
	}
	if e.Reason != "" {
		return fmt.Sprintf("replacement chain refused for %s: %s", e.RequestedID, e.Reason)
	}
	return fmt.Sprintf("replacement chain refused for %s (chain length %d)", e.RequestedID, len(e.Chain))
}

// Is reports whether target matches [ErrChainRefused].
func (e *ChainRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrChainRefused
}

// ErrorInfo carries replacement provenance attached to errors encountered
// during a replaced lookup, presence check, or content stream read.
type ErrorInfo struct {
	RequestedID object.ID
	OriginalID  object.ID
	TargetID    object.ID
	SelectedID  object.ID
}

// ExtractErrorInfo recovers [ErrorInfo] from err when err was returned by a
// replacement lookup, presence check, or replaced content stream.
func ExtractErrorInfo(err error) (ErrorInfo, bool) {
	if err == nil {
		return ErrorInfo{}, false
	}
	var tm *TypeMismatchError
	if errors.As(err, &tm) && tm != nil {
		return ErrorInfo{
			RequestedID: tm.RequestedID,
			OriginalID:  tm.OriginalID,
			TargetID:    tm.TargetID,
			SelectedID:  tm.TargetID,
		}, true
	}
	var cr *ChainRefusedError
	if errors.As(err, &cr) && cr != nil {
		var origID, targetID object.ID
		if len(cr.Chain) >= 2 {
			origID = cr.Chain[len(cr.Chain)-2]
			targetID = cr.Chain[len(cr.Chain)-1]
		}
		return ErrorInfo{
			RequestedID: cr.RequestedID,
			OriginalID:  origID,
			TargetID:    targetID,
			SelectedID:  targetID,
		}, true
	}
	var carrier interface{ replaceErrorInfo() ErrorInfo }
	if errors.As(err, &carrier) && carrier != nil {
		return carrier.replaceErrorInfo(), true
	}
	return ErrorInfo{}, false
}

type replaceReadError struct {
	inner error
	info  ErrorInfo
}

func (e *replaceReadError) Error() string {
	if e == nil || e.inner == nil {
		return "<nil>"
	}
	return e.inner.Error()
}

func (e *replaceReadError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.inner
}

func (e *replaceReadError) replaceErrorInfo() ErrorInfo {
	if e == nil {
		return ErrorInfo{}
	}
	return e.info
}

func (e *replaceReadError) RewriteInner(in error) error {
	if e == nil {
		return in
	}
	return &replaceReadError{inner: in, info: e.info}
}

func rewriteSourceIDs(requestedID, actualID object.ID, err error) error {
	if err == nil {
		return nil
	}
	if actualID.IsSet() && actualID != requestedID {
		out := object.AttachBaseErrorID(requestedID, actualID, err)
		out, _ = object.RewriteError(out, func(leaf error) (error, bool) {
			switch le := leaf.(type) {
			case *object.SizeOutOfRangeError:
				if le != nil && le.ID != requestedID {
					cp := *le
					cp.ID = requestedID
					return &cp, true
				}
			case *object.MalformedObjectError:
				if le != nil && le.ID != requestedID {
					cp := *le
					cp.ID = requestedID
					return &cp, true
				}
			}
			return nil, false
		})
		return out
	}
	return object.AttachSourceErrorID(requestedID, err)
}

func attachReplaceEdgeError(requestedID, origID, targetID, failedID object.ID, err error) error {
	if err == nil {
		return nil
	}
	rewritten := rewriteSourceIDs(requestedID, failedID, err)
	return &replaceReadError{
		inner: rewritten,
		info: ErrorInfo{
			RequestedID: requestedID,
			OriginalID:  origID,
			TargetID:    targetID,
			SelectedID:  failedID,
		},
	}
}

func attachReplaceReadError(requestedID, selectedID object.ID, err error) error {
	if err == nil {
		return nil
	}
	rewritten := rewriteSourceIDs(requestedID, selectedID, err)
	if selectedID == requestedID || !selectedID.IsSet() {
		return rewritten
	}
	return &replaceReadError{
		inner: rewritten,
		info: ErrorInfo{
			RequestedID: requestedID,
			SelectedID:  selectedID,
		},
	}
}
