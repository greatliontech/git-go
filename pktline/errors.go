package pktline

import (
	"fmt"
	"strings"
	"time"
)

// ErrorKind classifies errors reported by pkt-line framing and sideband
// multiplexing and demultiplexing.
type ErrorKind string

// Error returns the string representation of k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrProtocol classifies malformed or unexpected protocol input or output,
	// invalid local framing parameters, premature stream endings, and wire-limit
	// violations.
	ErrProtocol ErrorKind = "pktline: protocol error"

	// ErrRemote classifies fatal peer-reported errors carried in ERR packets or
	// sideband-3 frames.
	ErrRemote ErrorKind = "pktline: remote error"
)

// Direction identifies whether a protocol error occurred while reading or
// writing wire bytes.
type Direction uint8

const (
	// DirectionUnknown indicates no specific stream direction was recorded.
	DirectionUnknown Direction = 0
	// DirectionRead indicates an inbound wire read operation.
	DirectionRead Direction = 1
	// DirectionWrite indicates an outbound wire write operation.
	DirectionWrite Direction = 2
)

// Valid reports whether d is a defined [Direction] constant.
func (d Direction) Valid() bool {
	return d <= DirectionWrite
}

// String returns the canonical name of d.
func (d Direction) String() string {
	switch d {
	case DirectionUnknown:
		return "unknown"
	case DirectionRead:
		return "read"
	case DirectionWrite:
		return "write"
	default:
		return fmt.Sprintf("Direction(%d)", d)
	}
}

// LimitKind identifies which wire bound caused a [ProtocolError].
type LimitKind uint8

const (
	// LimitNone indicates the error was not caused by a wire limit violation.
	LimitNone LimitKind = 0
	// LimitPacketLength indicates a packet exceeded the maximum packet length.
	LimitPacketLength LimitKind = 1
	// LimitPhasePackets indicates a phase exceeded its maximum packet count.
	LimitPhasePackets LimitKind = 2
	// LimitTotalBytes indicates an exchange exceeded its maximum total byte count.
	LimitTotalBytes LimitKind = 3
	// LimitIdle indicates a read or write stalled beyond its idle duration bound.
	LimitIdle LimitKind = 4
)

// Valid reports whether k is a defined [LimitKind] constant.
func (k LimitKind) Valid() bool {
	return k <= LimitIdle
}

// String returns the canonical name of k.
func (k LimitKind) String() string {
	switch k {
	case LimitNone:
		return "none"
	case LimitPacketLength:
		return "packet-length"
	case LimitPhasePackets:
		return "phase-packets"
	case LimitTotalBytes:
		return "total-bytes"
	case LimitIdle:
		return "idle"
	default:
		return fmt.Sprintf("LimitKind(%d)", k)
	}
}

// RemoteErrorSource identifies the wire construct that carried a [RemoteError].
type RemoteErrorSource uint8

const (
	// RemoteSourceUnknown indicates an unspecified remote error source.
	RemoteSourceUnknown RemoteErrorSource = 0
	// RemoteSourceErrPacket indicates an "ERR " text packet.
	RemoteSourceErrPacket RemoteErrorSource = 1
	// RemoteSourceSideband3 indicates a fatal sideband-3 packet.
	RemoteSourceSideband3 RemoteErrorSource = 2
)

// Valid reports whether s is a defined [RemoteErrorSource] constant.
func (s RemoteErrorSource) Valid() bool {
	return s <= RemoteSourceSideband3
}

// String returns the canonical name of s.
func (s RemoteErrorSource) String() string {
	switch s {
	case RemoteSourceUnknown:
		return "unknown"
	case RemoteSourceErrPacket:
		return "err-packet"
	case RemoteSourceSideband3:
		return "sideband-3"
	default:
		return fmt.Sprintf("RemoteErrorSource(%d)", s)
	}
}

// ProtocolError reports malformed or unexpected protocol framing, invalid local
// framing inputs, premature stream endings, or wire-limit exhaustion.
type ProtocolError struct {
	Service    string
	Version    int
	HasVersion bool
	Phase      string
	Direction  Direction
	Offset     int64
	Field      string
	Limit      LimitKind
	Bound      int64
	Observed   int64
	IdleBound  time.Duration
	PeerBytes  []byte
	Reason     string
	Cause      error
}

// Kind returns [ErrProtocol], or "" when e is nil.
func (e *ProtocolError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrProtocol
}

// Error formats e and its non-empty protocol metadata.
func (e *ProtocolError) Error() string {
	if e == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(string(ErrProtocol))

	var meta []string
	if e.Service != "" {
		meta = append(meta, "service="+e.Service)
	}
	if e.HasVersion {
		meta = append(meta, fmt.Sprintf("version=%d", e.Version))
	}
	if e.Phase != "" {
		meta = append(meta, "phase="+e.Phase)
	}
	if e.Direction != DirectionUnknown {
		meta = append(meta, "dir="+e.Direction.String())
	}
	if e.Offset != 0 || e.Direction != DirectionUnknown {
		meta = append(meta, fmt.Sprintf("offset=%d", e.Offset))
	}
	if e.Field != "" {
		meta = append(meta, "field="+e.Field)
	}
	if e.Limit != LimitNone {
		if e.Limit == LimitIdle {
			meta = append(meta, fmt.Sprintf("limit=idle(bound=%s)", e.IdleBound))
		} else {
			meta = append(meta, fmt.Sprintf("limit=%s(bound=%d,observed=%d)", e.Limit, e.Bound, e.Observed))
		}
	}
	if len(meta) > 0 {
		b.WriteString(" [")
		b.WriteString(strings.Join(meta, " "))
		b.WriteByte(']')
	}
	if e.Reason != "" {
		b.WriteString(": ")
		b.WriteString(e.Reason)
	}
	if e.Cause != nil {
		b.WriteString(": ")
		b.WriteString(e.Cause.Error())
	}
	return b.String()
}

// Unwrap returns [ErrProtocol] alongside Cause when non-nil.
func (e *ProtocolError) Unwrap() []error {
	if e == nil {
		return nil
	}
	if e.Cause == nil {
		return []error{ErrProtocol}
	}
	return []error{ErrProtocol, e.Cause}
}

// RemoteError reports a fatal error message sent by the remote peer via an "ERR
// " packet or sideband-3 frame.
type RemoteError struct {
	Source  RemoteErrorSource
	Service string
	Phase   string
	Offset  int64
	Message string
	Raw     []byte
	Cause   error
}

// Kind returns [ErrRemote], or "" when e is nil.
func (e *RemoteError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrRemote
}

// Error formats e and its non-empty remote error metadata.
func (e *RemoteError) Error() string {
	if e == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(string(ErrRemote))

	var meta []string
	if e.Source != RemoteSourceUnknown {
		meta = append(meta, "source="+e.Source.String())
	}
	if e.Service != "" {
		meta = append(meta, "service="+e.Service)
	}
	if e.Phase != "" {
		meta = append(meta, "phase="+e.Phase)
	}
	if e.Offset != 0 {
		meta = append(meta, fmt.Sprintf("offset=%d", e.Offset))
	}
	if len(meta) > 0 {
		b.WriteString(" [")
		b.WriteString(strings.Join(meta, " "))
		b.WriteByte(']')
	}
	if e.Message != "" {
		b.WriteString(": ")
		b.WriteString(e.Message)
	}
	if e.Cause != nil {
		b.WriteString(": ")
		b.WriteString(e.Cause.Error())
	}
	return b.String()
}

// Unwrap returns [ErrRemote] alongside Cause when non-nil.
func (e *RemoteError) Unwrap() []error {
	if e == nil {
		return nil
	}
	if e.Cause == nil {
		return []error{ErrRemote}
	}
	return []error{ErrRemote, e.Cause}
}
