package filterproto

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/greatliontech/git-go/pktline"
)

// ErrorKind classifies errors returned by package filterproto via [errors.Is].
type ErrorKind string

// Error returns the string representation of k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrFilterFailed classifies long-running filter process handshake, framing,
	// status, broken-process, and delayed-checkout protocol failures.
	ErrFilterFailed ErrorKind = "filterproto: filter failed"

	// ErrDirectionAbsent classifies requests whose direction capability was not
	// negotiated with the process or was disabled by an earlier abort status.
	ErrDirectionAbsent ErrorKind = "filterproto: direction capability absent"

	// ErrInvalidOptions classifies invalid client, server, handshake, or request
	// parameters rejected before wire activity.
	ErrInvalidOptions ErrorKind = "filterproto: invalid filter protocol options"
)

// FailureReason classifies the protocol cause of a [FilterError].
type FailureReason uint8

const (
	// FailureUnknown indicates an unspecified filter failure reason.
	FailureUnknown FailureReason = 0
	// FailureHandshake indicates version or capability handshake failure.
	FailureHandshake FailureReason = 1
	// FailureProtocol indicates malformed packets or unexpected protocol records.
	FailureProtocol FailureReason = 2
	// FailureProcessBroken indicates premature EOF, broken pipe, or dial failure.
	FailureProcessBroken FailureReason = 3
	// FailureStatusError indicates the filter reported status=error.
	FailureStatusError FailureReason = 4
	// FailureStatusAbort indicates the filter reported status=abort.
	FailureStatusAbort FailureReason = 5
	// FailureDuplicatePendingPath indicates a path is already pending delayed conversion.
	FailureDuplicatePendingPath FailureReason = 6
	// FailureUnexpectedAvailablePath indicates list_available_blobs named a path not delayed earlier.
	FailureUnexpectedAvailablePath FailureReason = 7
	// FailureDelayedIncomplete indicates availability polling ended while delayed paths remained pending.
	FailureDelayedIncomplete FailureReason = 8
)

// Valid reports whether r is a defined [FailureReason] constant.
func (r FailureReason) Valid() bool {
	return r <= FailureDelayedIncomplete
}

// String returns the canonical name of r.
func (r FailureReason) String() string {
	switch r {
	case FailureUnknown:
		return "unknown"
	case FailureHandshake:
		return "handshake"
	case FailureProtocol:
		return "protocol"
	case FailureProcessBroken:
		return "process-broken"
	case FailureStatusError:
		return "status-error"
	case FailureStatusAbort:
		return "status-abort"
	case FailureDuplicatePendingPath:
		return "duplicate-pending-path"
	case FailureUnexpectedAvailablePath:
		return "unexpected-available-path"
	case FailureDelayedIncomplete:
		return "delayed-incomplete"
	default:
		return fmt.Sprintf("FailureReason(%d)", r)
	}
}

// FilterError reports a long-running filter process protocol, status, process,
// or delayed-conversion failure.
type FilterError struct {
	Driver    string
	Path      string
	Direction Direction
	Reason    FailureReason
	Status    string
	Detail    string
	Cause     error
}

// Error formats e and its non-empty filter context.
func (e *FilterError) Error() string {
	if e == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(string(ErrFilterFailed))

	var meta []string
	if e.Driver != "" {
		meta = append(meta, "driver="+e.Driver)
	}
	if e.Path != "" {
		meta = append(meta, "path="+e.Path)
	}
	if e.Direction.Valid() {
		meta = append(meta, "direction="+e.Direction.String())
	}
	if e.Reason != FailureUnknown {
		meta = append(meta, "reason="+e.Reason.String())
	}
	if e.Status != "" {
		meta = append(meta, "status="+e.Status)
	}
	if len(meta) > 0 {
		b.WriteString(" [")
		b.WriteString(strings.Join(meta, " "))
		b.WriteByte(']')
	}
	if e.Detail != "" {
		b.WriteString(": ")
		b.WriteString(e.Detail)
	}
	if e.Cause != nil {
		b.WriteString(": ")
		b.WriteString(e.Cause.Error())
	}
	return b.String()
}

// Kind returns [ErrFilterFailed], or "" when e is nil.
func (e *FilterError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrFilterFailed
}

// Unwrap returns [ErrFilterFailed] alongside Cause when non-nil and outside
// pktline's framing error catalog.
func (e *FilterError) Unwrap() []error {
	if e == nil {
		return nil
	}
	if e.Cause == nil || errors.Is(e.Cause, pktline.ErrProtocol) || errors.Is(e.Cause, pktline.ErrRemote) {
		return []error{ErrFilterFailed}
	}
	return []error{ErrFilterFailed, e.Cause}
}

// DirectionAbsentError reports that the active filter process connection does
// not support Direction, either because it was not negotiated or because an
// earlier invocation disabled it via status=abort.
type DirectionAbsentError struct {
	Driver    string
	Path      string
	Direction Direction
	Aborted   bool
}

// Error formats e.
func (e *DirectionAbsentError) Error() string {
	if e == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(string(ErrDirectionAbsent))
	var meta []string
	if e.Driver != "" {
		meta = append(meta, "driver="+e.Driver)
	}
	if e.Path != "" {
		meta = append(meta, "path="+e.Path)
	}
	if e.Direction.Valid() {
		meta = append(meta, "direction="+e.Direction.String())
	}
	if e.Aborted {
		meta = append(meta, "aborted=true")
	}
	if len(meta) > 0 {
		b.WriteString(" [")
		b.WriteString(strings.Join(meta, " "))
		b.WriteByte(']')
	}
	return b.String()
}

// Kind returns [ErrDirectionAbsent], or "" when e is nil.
func (e *DirectionAbsentError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrDirectionAbsent
}

// Unwrap returns [ErrDirectionAbsent].
func (e *DirectionAbsentError) Unwrap() error {
	if e == nil {
		return nil
	}
	return ErrDirectionAbsent
}

// InvalidOptionsError reports an invalid client, server, handshake, or request
// option value.
type InvalidOptionsError struct {
	Field  string
	Value  string
	Reason string
}

// Error formats e.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return ""
	}
	switch {
	case e.Field != "" && e.Value != "" && e.Reason != "":
		return fmt.Sprintf("%s: %s (%q): %s", ErrInvalidOptions, e.Field, e.Value, e.Reason)
	case e.Field != "" && e.Reason != "":
		return fmt.Sprintf("%s: %s: %s", ErrInvalidOptions, e.Field, e.Reason)
	case e.Reason != "":
		return fmt.Sprintf("%s: %s", ErrInvalidOptions, e.Reason)
	default:
		return string(ErrInvalidOptions)
	}
}

// Kind returns [ErrInvalidOptions], or "" when e is nil.
func (e *InvalidOptionsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidOptions
}

// Unwrap returns [ErrInvalidOptions].
func (e *InvalidOptionsError) Unwrap() error {
	if e == nil {
		return nil
	}
	return ErrInvalidOptions
}

func sanitizeFilterCause(cause error) error {
	if cause == nil {
		return nil
	}
	if errors.Is(cause, pktline.ErrProtocol) || errors.Is(cause, pktline.ErrRemote) {
		switch {
		case errors.Is(cause, io.ErrUnexpectedEOF):
			return io.ErrUnexpectedEOF
		case errors.Is(cause, io.EOF):
			return io.EOF
		case errors.Is(cause, io.ErrClosedPipe):
			return io.ErrClosedPipe
		default:
			return nil
		}
	}
	return cause
}

func classifyWireError(driver, path string, dir Direction, defaultReason FailureReason, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ErrInvalidOptions) ||
		errors.Is(err, ErrDirectionAbsent) {
		return err
	}
	var ferr *FilterError
	if errors.As(err, &ferr) {
		out := *ferr
		if out.Driver == "" {
			out.Driver = driver
		}
		if out.Path == "" {
			out.Path = path
		}
		if !out.Direction.Valid() && dir.Valid() {
			out.Direction = dir
		}
		out.Cause = sanitizeFilterCause(out.Cause)
		return &out
	}

	var perr *pktline.ProtocolError
	if errors.As(err, &perr) {
		reason := FailureProtocol
		if defaultReason == FailureHandshake {
			reason = FailureHandshake
		} else if errors.Is(perr.Cause, io.ErrUnexpectedEOF) || errors.Is(perr.Cause, io.EOF) || errors.Is(perr.Cause, io.ErrClosedPipe) {
			reason = FailureProcessBroken
		}
		detail := perr.Reason
		if detail == "" {
			detail = perr.Error()
		}
		return &FilterError{
			Driver:    driver,
			Path:      path,
			Direction: dir,
			Reason:    reason,
			Detail:    detail,
			Cause:     sanitizeFilterCause(perr.Cause),
		}
	}

	var rerr *pktline.RemoteError
	if errors.As(err, &rerr) {
		reason := FailureProtocol
		if defaultReason == FailureHandshake {
			reason = FailureHandshake
		}
		detail := rerr.Message
		if detail == "" {
			detail = rerr.Error()
		}
		return &FilterError{
			Driver:    driver,
			Path:      path,
			Direction: dir,
			Reason:    reason,
			Detail:    detail,
			Cause:     sanitizeFilterCause(rerr.Cause),
		}
	}

	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.ErrClosedPipe) {
		reason := FailureProcessBroken
		if defaultReason == FailureHandshake {
			reason = FailureHandshake
		}
		return &FilterError{
			Driver:    driver,
			Path:      path,
			Direction: dir,
			Reason:    reason,
			Detail:    "unexpected end of filter stream",
			Cause:     err,
		}
	}

	reason := defaultReason
	if reason == FailureUnknown {
		reason = FailureProcessBroken
	}
	return &FilterError{
		Driver:    driver,
		Path:      path,
		Direction: dir,
		Reason:    reason,
		Cause:     sanitizeFilterCause(err),
	}
}
