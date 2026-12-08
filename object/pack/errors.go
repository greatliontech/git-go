package pack

import (
	"context"
	"errors"
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/delta"
)

func checkContext(ctx context.Context) error {
	if ctx == nil {
		panic("pack: nil context.Context is misuse")
	}
	return ctx.Err()
}

func isContextErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// ErrorKind classifies domain errors originating in package pack.
type ErrorKind string

// Error returns the sentinel error string.
func (k ErrorKind) Error() string { return string(k) }

// Sentinels for pack wire, resource limit, base resolution, option, overflow, and pin errors.
const (
	ErrInvalid         ErrorKind = "pack: invalid pack"
	ErrLimitExceeded   ErrorKind = "pack: pack limit exceeded"
	ErrUnresolvedBase  ErrorKind = "pack: unresolved delta base"
	ErrBaseRefused     ErrorKind = "pack: external delta base refused"
	ErrInvalidOptions  ErrorKind = "pack: invalid pack options"
	ErrWritingOverflow ErrorKind = "pack: pack writing overflow"
	ErrStalePin        ErrorKind = "pack: stale entry pin"
)

// InvalidError reports malformed pack, index, or delta wire bytes.
type InvalidError struct {
	ID               object.ID
	Location, Reason string
	Subject          object.PhysicalSubjectKind
	Offset           uint64
}

// Error formats the invalid pack wire error message.
func (e *InvalidError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("pack: invalid pack at offset %d (%s): %s", e.Offset, e.Location, e.Reason)
}

// Is reports whether target matches [ErrInvalid] or [object.ErrCorrupt].
func (e *InvalidError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalid || target == object.ErrCorrupt
}

// WithSourceID returns a copy of e with ID populated when not already set.
func (e *InvalidError) WithSourceID(id object.ID) (error, bool) {
	if e == nil || e.ID.IsSet() {
		return e, false
	}
	cp := *e
	cp.ID = id
	return &cp, true
}

// LimitKind identifies which pack resource bound was exceeded.
type LimitKind string

// Resource bound kinds reported by [*LimitExceededError].
const (
	LimitInputBytes       LimitKind = "input-bytes"
	LimitWholeObjectBytes LimitKind = "whole-object-bytes"
	LimitDeltaResultBytes LimitKind = "delta-result-bytes"
	LimitDeltaChainDepth  LimitKind = "delta-chain-depth"
	LimitWorkspaceBytes   LimitKind = "workspace-bytes"
)

// LimitExceededError reports that a pack operation exceeded a configured resource bound.
type LimitExceededError struct {
	Kind                    LimitKind
	Limit, Observed, Offset uint64
	ID                      object.ID
	Location                string
}

// Error formats the exceeded pack resource bound error message.
func (e *LimitExceededError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("pack: limit %s exceeded: observed %d > limit %d", e.Kind, e.Observed, e.Limit)
}

// Is reports whether target matches [ErrLimitExceeded].
func (e *LimitExceededError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrLimitExceeded
}

// WithSourceID returns a copy of e with ID populated when not already set.
func (e *LimitExceededError) WithSourceID(id object.ID) (error, bool) {
	if e == nil || e.ID.IsSet() {
		return e, false
	}
	cp := *e
	cp.ID = id
	return &cp, true
}

func translateDeltaError(err error) error {
	if err == nil {
		return nil
	}
	var dInv *delta.InvalidError
	if errors.As(err, &dInv) {
		return &InvalidError{
			ID:       dInv.ID,
			Location: dInv.Location,
			Offset:   dInv.Offset,
			Reason:   dInv.Reason,
		}
	}
	var dLim *delta.LimitExceededError
	if errors.As(err, &dLim) {
		return &LimitExceededError{
			Kind:     LimitDeltaResultBytes,
			Limit:    dLim.Limit,
			Observed: dLim.Observed,
			Offset:   dLim.Offset,
			ID:       dLim.ID,
			Location: dLim.Location,
		}
	}
	return err
}

// UnresolvedBaseError reports that a delta base could not be resolved in the pack or external base source.
type UnresolvedBaseError struct {
	BaseID             object.ID
	BaseOffset, Offset uint64
	Location, Reason   string
}

// Error formats the unresolved delta base error message.
func (e *UnresolvedBaseError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("pack: unresolved delta base %s at offset %d: %s", e.BaseID, e.Offset, e.Reason)
}

// Is reports whether target matches [ErrUnresolvedBase] or [object.ErrNotFound].
func (e *UnresolvedBaseError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrUnresolvedBase || target == object.ErrNotFound
}

// BaseRefusedError reports that an external delta base was refused by policy or thin-pack settings.
type BaseRefusedError struct {
	BaseID           object.ID
	Location, Reason string
	Offset           uint64
}

// Error formats the external delta base refusal error message.
func (e *BaseRefusedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("pack: external delta base %s refused at offset %d: %s", e.BaseID, e.Offset, e.Reason)
}

// Is reports whether target matches [ErrBaseRefused].
func (e *BaseRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrBaseRefused
}

// InvalidOptionsError reports an invalid pack write, ingest, or index option.
type InvalidOptionsError struct {
	Field, Value, Reason string
	Cause                error
}

// Error formats the invalid pack option error message.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return "<nil>"
	}
	reason := e.Reason
	if reason == "" && e.Cause != nil {
		reason = e.Cause.Error()
	}
	if e.Field != "" && e.Value != "" && reason != "" {
		return fmt.Sprintf("pack: invalid option %s=%s: %s", e.Field, e.Value, reason)
	}
	if e.Field != "" && reason != "" {
		return fmt.Sprintf("pack: invalid option %s: %s", e.Field, reason)
	}
	if e.Field != "" && e.Value != "" {
		return fmt.Sprintf("pack: invalid option %s=%s", e.Field, e.Value)
	}
	if e.Field != "" {
		return fmt.Sprintf("pack: invalid option %s", e.Field)
	}
	if reason != "" {
		return fmt.Sprintf("pack: invalid options: %s", reason)
	}
	return ErrInvalidOptions.Error()
}

// Is reports whether target matches [ErrInvalidOptions].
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

// WritingOverflowError reports that pack writing exceeded a wire format count or size limit.
type WritingOverflowError struct {
	ID, BaseID   object.ID
	Count, Limit uint64
	Reason       string
}

// Error formats the pack writing overflow error message.
func (e *WritingOverflowError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("pack: writing overflow (%d > %d): %s", e.Count, e.Limit, e.Reason)
}

// Is reports whether target matches [ErrWritingOverflow].
func (e *WritingOverflowError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrWritingOverflow
}

// WithSourceID returns a copy of e with ID populated when not already set.
func (e *WritingOverflowError) WithSourceID(id object.ID) (error, bool) {
	if e == nil {
		return nil, false
	}
	return e.WithBaseID(id, object.ID{})
}

// WithBaseID returns a copy of e with ID and BaseID populated when not already set.
func (e *WritingOverflowError) WithBaseID(id, baseID object.ID) (error, bool) {
	if e == nil {
		return nil, false
	}
	cp, changed := *e, false
	if !cp.ID.IsSet() && id.IsSet() {
		cp.ID, changed = id, true
	}
	if !cp.BaseID.IsSet() && baseID.IsSet() {
		cp.BaseID, changed = baseID, true
	}
	return &cp, changed
}

// StalePinError reports that a pinned stored entry was invalidated before or during streaming.
type StalePinError struct {
	ID, BaseID object.ID
	Reason     string
}

// Error formats the stale entry pin error message.
func (e *StalePinError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("stale entry pin for %s: %s", e.ID.String(), e.Reason)
}

// Is reports whether target matches [ErrStalePin].
func (e *StalePinError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrStalePin
}

// WithSourceID returns a copy of e with ID populated when not already set.
func (e *StalePinError) WithSourceID(id object.ID) (error, bool) {
	if e == nil || e.ID.IsSet() {
		return nil, false
	}
	cp := *e
	cp.ID = id
	return &cp, true
}

// WithBaseID returns a copy of e with ID and BaseID set to requestedID and baseID.
func (e *StalePinError) WithBaseID(requestedID, baseID object.ID) (error, bool) {
	if e == nil {
		return nil, false
	}
	cp := *e
	cp.ID, cp.BaseID = requestedID, baseID
	return &cp, true
}
