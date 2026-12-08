// Package transport implements Git wire protocols (versions 0, 1, and 2),
// remote address parsing, pluggable client carriers, high-level peer
// operations, and server handlers for upload-pack and receive-pack over HTTP,
// SSH, Git TCP, and in-memory streams. Protocol codecs operate directly on
// pktline streams without requiring an open repository, while client and server
// engines compose over narrow object, reference, credential, and URL-policy
// interfaces. For high-level cloning or remote tracking sync use the root git
// package, porcelain/clone, or porcelain/remotesync; pure-Go SSH, static HTTP,
// bundle, and URL policy packages live under transport/*.
//
// # Start Here
//
//   - [Peer], [Dial], [Local], and [InMemoryDialer]: connect to remote, local,
//     or in-memory peers using [DialOptions] and [ParseAddress].
//   - [ListRefs], [Fetch], [Push], and [ObjectInfo]: run one-shot or
//     conversation-based ref discovery, pack negotiation, compare-and-swap
//     pushes, and object-info queries ([FetchOptions], [PushOptions]).
//   - [Carrier], [CarrierSet], and [Conversation]: wire built-in or custom
//     transport carriers including [NewHTTPCarrier], [NewGitTCPCarrier],
//     [NewSSHProgramCarrier], [NewInMemoryCarrier], and [SchemePolicy].
//   - [ServeUploadPack] and [ServeReceivePack]: serve Git fetch and push
//     exchanges with configurable [UploadPackOptions], [ReceivePackOptions],
//     [PushVerdict] checks, and [ReceiveHooks].
//   - [NewHTTPHandler], [NewDynamicHTTPHandler], [ServeSSH], and
//     [ServeGitTCP]: expose Git repositories over HTTP, SSH streams, or the Git
//     TCP daemon protocol.
//   - [ReadV0Advertisement], [ReadV2Advertisement], [WriteV2Advertisement],
//     [ReadPushRequest], and [WritePushRequest]: decode and encode wire
//     protocol frames directly on pktline streams.
package transport

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// ErrorKind classifies errors reported by package transport via [errors.Is].
type ErrorKind string

// Error returns the string representation of k.
func (k ErrorKind) Error() string { return string(k) }

// IsProgramRefusal reports whether k classifies a refused external program execution.
func (k ErrorKind) IsProgramRefusal() bool { return k == ErrProgramRefused }

// IsServerUnverified reports whether k classifies an unverified server identity.
func (k ErrorKind) IsServerUnverified() bool { return k == ErrServerUnverified }

// IsInvalidClientRequest reports whether k classifies an invalid client request.
func (k ErrorKind) IsInvalidClientRequest() bool { return k == ErrInvalidClientRequest }

// IsRequestDenied reports whether k classifies a host authorization denial.
func (k ErrorKind) IsRequestDenied() bool { return k == ErrRequestDenied }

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
	// ErrProtocol classifies malformed or unexpected protocol input or output,
	// unsupported selected protocol forms, premature stream endings, and wire-limit
	// exhaustion.
	ErrProtocol ErrorKind = "transport: protocol error"

	// ErrRemote classifies peer-reported fatal errors carried in ERR packets or
	// sideband-3 frames.
	ErrRemote ErrorKind = "transport: remote error"

	// ErrCertificateMismatch classifies push requests carrying unsigned commands
	// alongside a push certificate or outer push options differing from certified
	// push-option headers.
	ErrCertificateMismatch ErrorKind = "transport: certificate mismatch"

	// ErrCarrierFailure classifies address, connection, carrier-framing,
	// scheme-policy, redirect, authentication, peer-verification, and carrier
	// bound/idle failures.
	ErrCarrierFailure ErrorKind = "transport: carrier failure"

	// ErrServerUnverified classifies TLS or pinned-public-key peer verification
	// failures wrapped inside a [*CarrierFailureError].
	ErrServerUnverified ErrorKind = "transport: server unverified"

	// ErrProgramRefused classifies external SSH, proxy, helper, or hook program
	// invocations denied by caller program permission.
	ErrProgramRefused ErrorKind = "transport: program refused"

	// ErrRequestDenied classifies server-side host authorization or access-hook
	// denials.
	ErrRequestDenied ErrorKind = "transport: request denied"

	// ErrStaticFallbackSelected reports that HTTP discovery selected a static
	// repository view under an admitted or forced static fallback policy.
	ErrStaticFallbackSelected ErrorKind = "transport: static fallback selected"

	// ErrHelperFallbackSelected reports that a remote helper carrier completed
	// capability discovery without establishing a continuous or stateless wire
	// conversation, selecting helper command transfer mode instead.
	ErrHelperFallbackSelected ErrorKind = "transport: helper fallback selected"

	// ErrOutsideView classifies requests naming an object or reference outside the
	// supplied served view and ID policy established by policy, absence, or
	// complete non-membership evidence.
	ErrOutsideView ErrorKind = "transport: outside view"

	// ErrMembershipUnavailable classifies required membership checks whose proof
	// remained inconclusive under the active proof policy or proof bounds.
	ErrMembershipUnavailable ErrorKind = "transport: membership unavailable"

	// ErrInvalidServingPolicy classifies unknown serving policy values, negative
	// bounds, inconsistent part formats, unbacked offered features, or conflicting
	// authority profiles.
	ErrInvalidServingPolicy ErrorKind = "transport: invalid serving policy"

	// ErrServingFunctionFailed classifies failures of caller-supplied serving
	// callbacks or offered pack/bundle content verification violations.
	ErrServingFunctionFailed ErrorKind = "transport: serving function failed"

	// ErrPushRejected classifies pushes completing with one or more refused push
	// commands.
	ErrPushRejected ErrorKind = "transport: push rejected"

	// ErrNameRefused classifies original or resolved reference names denied by the
	// server's name policy.
	ErrNameRefused ErrorKind = "transport: name refused"

	// ErrVerdictRejected classifies whole-push or per-command refusals returned by
	// a host push verdict or pre-commit policy hook.
	ErrVerdictRejected ErrorKind = "transport: verdict rejected"

	// ErrPushHookRefused classifies pre-receive, update, or proc-receive hook
	// refusals, missing required proc-receive hooks, invalid hook protocol replies,
	// or unavailable hook quarantine views.
	ErrPushHookRefused ErrorKind = "transport: push hook refused"

	// ErrNonceBad classifies push-certificate nonces rejected by a nonce acceptance
	// policy.
	ErrNonceBad ErrorKind = "transport: nonce bad"

	// ErrCapabilityMissing classifies client operations whose selected peer or
	// protocol version lacks a feature required to carry the requested semantics.
	ErrCapabilityMissing ErrorKind = "transport: capability missing"

	// ErrExpectationMismatch classifies client pushes whose explicit remote old-ID
	// or absence expectations differ from the remote advertisement.
	ErrExpectationMismatch ErrorKind = "transport: expectation mismatch"

	// ErrInvalidClientRequest classifies locally invalid client options, negative
	// bounds, contradictory depth forms, invalid wire names, repeated push
	// destinations, or unrepresentable certificate/option fields.
	ErrInvalidClientRequest ErrorKind = "transport: invalid client request"

	// ErrShallowUpdateRefused classifies wanted histories requiring new shallow
	// roots without update-shallow permission or an explicit depth request.
	ErrShallowUpdateRefused ErrorKind = "transport: shallow update refused"

	// ErrFetchIncomplete classifies completed fetch exchanges that leave a
	// non-refused wanted object unavailable or a wanted reference unresolved.
	ErrFetchIncomplete ErrorKind = "transport: fetch incomplete"

	// ErrShallowRemoteRefused classifies fetches asked to refuse shallow remotes
	// when the peer declares shallow commits without a caller depth boundary.
	ErrShallowRemoteRefused ErrorKind = "transport: shallow remote refused"
)

// ProtocolLimitKind identifies which wire bound caused a [ProtocolError].
type ProtocolLimitKind uint8

const (
	// LimitNone indicates that the error was not caused by a wire limit violation.
	LimitNone ProtocolLimitKind = 0
	// LimitPacketLength indicates that a packet exceeded the maximum packet length.
	LimitPacketLength ProtocolLimitKind = 1
	// LimitPhasePackets indicates that a phase exceeded its maximum packet count.
	LimitPhasePackets ProtocolLimitKind = 2
	// LimitTotalBytes indicates that an exchange exceeded its maximum total byte count.
	LimitTotalBytes ProtocolLimitKind = 3
	// LimitCapabilities indicates that an advertisement or request exceeded its capability count bound.
	LimitCapabilities ProtocolLimitKind = 4
	// LimitCapabilityBytes indicates that capability metadata exceeded its byte bound.
	LimitCapabilityBytes ProtocolLimitKind = 5
	// LimitNegotiationRounds indicates that negotiation exceeded its maximum round count.
	LimitNegotiationRounds ProtocolLimitKind = 6
	// LimitIdle indicates that a stream stalled beyond its idle duration bound.
	LimitIdle ProtocolLimitKind = 7
	// LimitWantRecords indicates that a fetch request exceeded its want record bound.
	LimitWantRecords ProtocolLimitKind = 8
	// LimitHaveRecords indicates that a fetch request exceeded its have record bound.
	LimitHaveRecords ProtocolLimitKind = 9
	// LimitCommandRecords indicates that a push request exceeded its command record bound.
	LimitCommandRecords ProtocolLimitKind = 10
	// LimitOptionRecords indicates that a push request exceeded its push-option record bound.
	LimitOptionRecords ProtocolLimitKind = 11
	// LimitCertificateBytes indicates that a push certificate exceeded its byte bound.
	LimitCertificateBytes ProtocolLimitKind = 12
	// LimitShallowRecords indicates that shallow framing exceeded its record bound.
	LimitShallowRecords ProtocolLimitKind = 13
	// LimitArgumentRecords indicates that a protocol v2 command exceeded its argument record bound.
	LimitArgumentRecords ProtocolLimitKind = 14
	// LimitArgumentBytes indicates that protocol v2 command arguments exceeded their byte bound.
	LimitArgumentBytes ProtocolLimitKind = 15
)

// Valid reports whether k is a defined [ProtocolLimitKind] constant.
func (k ProtocolLimitKind) Valid() bool {
	return k <= LimitArgumentBytes
}

// String returns the canonical name of k.
func (k ProtocolLimitKind) String() string {
	switch k {
	case LimitNone:
		return "none"
	case LimitPacketLength:
		return "packet-length"
	case LimitPhasePackets:
		return "phase-packets"
	case LimitTotalBytes:
		return "total-bytes"
	case LimitCapabilities:
		return "capabilities"
	case LimitCapabilityBytes:
		return "capability-bytes"
	case LimitNegotiationRounds:
		return "negotiation-rounds"
	case LimitIdle:
		return "idle"
	case LimitWantRecords:
		return "want-records"
	case LimitHaveRecords:
		return "have-records"
	case LimitCommandRecords:
		return "command-records"
	case LimitOptionRecords:
		return "option-records"
	case LimitCertificateBytes:
		return "certificate-bytes"
	case LimitShallowRecords:
		return "shallow-records"
	case LimitArgumentRecords:
		return "argument-records"
	case LimitArgumentBytes:
		return "argument-bytes"
	default:
		return fmt.Sprintf("ProtocolLimitKind(%d)", k)
	}
}

func fromPktlineLimit(k pktline.LimitKind) ProtocolLimitKind {
	switch k {
	case pktline.LimitPacketLength:
		return LimitPacketLength
	case pktline.LimitPhasePackets:
		return LimitPhasePackets
	case pktline.LimitTotalBytes:
		return LimitTotalBytes
	case pktline.LimitIdle:
		return LimitIdle
	default:
		return LimitNone
	}
}

// CarrierLimitKind identifies which carrier bound caused a
// [CarrierFailureError].
type CarrierLimitKind uint8

const (
	// CarrierLimitNone indicates that the failure was not caused by a carrier bound.
	CarrierLimitNone CarrierLimitKind = 0
	// CarrierLimitAddressBytes indicates that a remote address exceeded its byte bound.
	CarrierLimitAddressBytes CarrierLimitKind = 1
	// CarrierLimitHeaderBytes indicates that carrier headers exceeded their byte bound.
	CarrierLimitHeaderBytes CarrierLimitKind = 2
	// CarrierLimitRequestBytes indicates that a carrier request body exceeded its byte bound.
	CarrierLimitRequestBytes CarrierLimitKind = 3
	// CarrierLimitResponseBytes indicates that a carrier response body exceeded its byte bound.
	CarrierLimitResponseBytes CarrierLimitKind = 4
	// CarrierLimitDecompressedBytes indicates that a decompressed carrier stream exceeded its byte bound.
	CarrierLimitDecompressedBytes CarrierLimitKind = 5
	// CarrierLimitRedirects indicates that HTTP redirects exceeded their hop bound.
	CarrierLimitRedirects CarrierLimitKind = 6
	// CarrierLimitIdle indicates that a carrier stream stalled beyond its idle timeout.
	CarrierLimitIdle CarrierLimitKind = 7
	// CarrierLimitLowSpeed indicates that transfer throughput fell below the configured low-speed threshold.
	CarrierLimitLowSpeed CarrierLimitKind = 8
	// CarrierLimitRetries indicates that transient carrier retries exceeded their attempt bound.
	CarrierLimitRetries CarrierLimitKind = 9
	// CarrierLimitRetryWait indicates that retry backoff exceeded its wait duration bound.
	CarrierLimitRetryWait CarrierLimitKind = 10
	// CarrierLimitConnections indicates that concurrent carrier connections exceeded their bound.
	CarrierLimitConnections CarrierLimitKind = 11
)

// Valid reports whether k is a defined [CarrierLimitKind] constant.
func (k CarrierLimitKind) Valid() bool {
	return k <= CarrierLimitConnections
}

// String returns the canonical name of k.
func (k CarrierLimitKind) String() string {
	switch k {
	case CarrierLimitNone:
		return "none"
	case CarrierLimitAddressBytes:
		return "address-bytes"
	case CarrierLimitHeaderBytes:
		return "header-bytes"
	case CarrierLimitRequestBytes:
		return "request-bytes"
	case CarrierLimitResponseBytes:
		return "response-bytes"
	case CarrierLimitDecompressedBytes:
		return "decompressed-bytes"
	case CarrierLimitRedirects:
		return "redirects"
	case CarrierLimitIdle:
		return "idle"
	case CarrierLimitLowSpeed:
		return "low-speed"
	case CarrierLimitRetries:
		return "retries"
	case CarrierLimitRetryWait:
		return "retry-wait"
	case CarrierLimitConnections:
		return "connections"
	default:
		return fmt.Sprintf("CarrierLimitKind(%d)", k)
	}
}

// ProtocolError reports malformed or unexpected protocol framing, invalid local
// protocol inputs, premature stream endings, or wire-limit exhaustion.
type ProtocolError struct {
	Service    Service
	Version    ProtocolVersion
	HasVersion bool
	Phase      string
	Direction  pktline.Direction
	Offset     int64
	Field      string
	Limit      ProtocolLimitKind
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

// Error formats e and its diagnostic metadata.
func (e *ProtocolError) Error() string {
	if e == nil {
		return ErrProtocol.Error()
	}
	var b strings.Builder
	b.WriteString(ErrProtocol.Error())

	var meta []string
	if e.Service != "" {
		meta = append(meta, "service="+string(e.Service))
	}
	if e.HasVersion {
		meta = append(meta, fmt.Sprintf("version=%d", e.Version))
	}
	if e.Phase != "" {
		meta = append(meta, "phase="+e.Phase)
	}
	if e.Direction != pktline.DirectionUnknown {
		meta = append(meta, "dir="+e.Direction.String())
	}
	if e.Offset != 0 || e.Direction != pktline.DirectionUnknown {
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

// Is matches [ErrProtocol] and [pktline.ErrProtocol].
func (e *ProtocolError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrProtocol || target == pktline.ErrProtocol
}

// Unwrap returns e.Cause.
func (e *ProtocolError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// RemoteError reports a fatal error message sent by the remote peer via an "ERR
// " packet or sideband-3 frame.
type RemoteError struct {
	Source  pktline.RemoteErrorSource
	Service Service
	Phase   string
	Offset  int64
	Message string
	Raw     []byte
	Cause   error
}

// newRemoteError constructs a [*RemoteError] with inline URL credentials
// redacted from both Message and Raw.
func newRemoteError(source pktline.RemoteErrorSource, service Service, phase string, offset int64, msg string, raw []byte, cause error) *RemoteError {
	redMsg := urlpolicy.RedactInlineURLs(msg)
	var redRaw []byte
	if raw != nil {
		if len(raw) == 0 {
			redRaw = []byte{}
		} else {
			redRaw = []byte(urlpolicy.RedactInlineURLs(string(raw)))
		}
	}
	return &RemoteError{
		Source:  source,
		Service: service,
		Phase:   phase,
		Offset:  offset,
		Message: redMsg,
		Raw:     redRaw,
		Cause:   cause,
	}
}

// Sanitized returns a copy of e with inline URL credentials redacted from
// Message and Raw.
func (e *RemoteError) Sanitized() *RemoteError {
	if e == nil {
		return nil
	}
	return newRemoteError(e.Source, e.Service, e.Phase, e.Offset, e.Message, e.Raw, e.Cause)
}

// GoString formats e with redacted inline URL credentials for %#v.
func (e *RemoteError) GoString() string {
	if e == nil {
		return "(*transport.RemoteError)(nil)"
	}
	s := e.Sanitized()
	type plain RemoteError
	return fmt.Sprintf("&transport.RemoteError%+v", plain(*s))
}

// Kind returns [ErrRemote], or "" when e is nil.
func (e *RemoteError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrRemote
}

// Error formats e and its remote error metadata.
func (e *RemoteError) Error() string {
	if e == nil {
		return ErrRemote.Error()
	}
	var b strings.Builder
	b.WriteString(ErrRemote.Error())

	var meta []string
	if e.Source != pktline.RemoteErrorSource(0) {
		meta = append(meta, "source="+e.Source.String())
	}
	if e.Service != "" {
		meta = append(meta, "service="+string(e.Service))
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
		b.WriteString(urlpolicy.RedactInlineURLs(e.Message))
	}
	return b.String()
}

// Is matches [ErrRemote] and [pktline.ErrRemote].
func (e *RemoteError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrRemote || target == pktline.ErrRemote
}

// Unwrap returns e.Cause.
func (e *RemoteError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// CertificateMismatchError identifies push-certificate exclusivity and
// push-option mismatch violations carried as the Cause of [*ProtocolError].
type CertificateMismatchError struct {
	Field  string
	Reason string
}

// Kind returns [ErrCertificateMismatch], or "" when e is nil.
func (e *CertificateMismatchError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrCertificateMismatch
}

// Error formats e.
func (e *CertificateMismatchError) Error() string {
	if e == nil {
		return ErrCertificateMismatch.Error()
	}
	if e.Field != "" && e.Reason != "" {
		return fmt.Sprintf("%s (%s): %s", ErrCertificateMismatch, e.Field, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("%s: %s", ErrCertificateMismatch, e.Reason)
	}
	return ErrCertificateMismatch.Error()
}

// Is matches [ErrCertificateMismatch].
func (e *CertificateMismatchError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrCertificateMismatch
}

// CarrierFailureError reports a failure to parse or support a carrier address,
// connect, perform carrier framing, authenticate or verify a peer, satisfy a
// scheme or redirect policy, or remain within carrier bounds/idle limits, with
// secret URL components redacted.
type CarrierFailureError struct {
	Carrier             string
	ConversationKind    ConversationKind
	Phase               string
	Destination         string
	Bound               CarrierLimitKind
	Limit               int64
	Observed            int64
	IdleBound           time.Duration
	LowSpeedBytesPerSec int64
	LowSpeedDuration    time.Duration
	HTTPStatus          int
	RetryAfter          time.Duration
	HasRetryAfter       bool
	ExitCode            int
	HasExitCode         bool
	RepositoryAbsent    bool
	Reason              string
	Cause               error
}

// Kind returns [ErrCarrierFailure], or "" when e is nil.
func (e *CarrierFailureError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrCarrierFailure
}

func redactInlineURLs(s string) string {
	return urlpolicy.RedactInlineURLs(s)
}

// NewCarrierFailureError constructs a [*CarrierFailureError] with Destination
// sanitized via [urlpolicy.RedactURL].
func NewCarrierFailureError(carrier string, kind ConversationKind, phase, rawDest, reason string, cause error) *CarrierFailureError {
	redDest := urlpolicy.RedactURL(rawDest)
	if rawDest != "" && redDest != rawDest && reason != "" {
		reason = strings.ReplaceAll(reason, rawDest, redDest)
	}
	reason = redactInlineURLs(reason)
	return &CarrierFailureError{
		Carrier:          carrier,
		ConversationKind: kind,
		Phase:            phase,
		Destination:      redDest,
		Reason:           reason,
		Cause:            cause,
	}
}

// IsBoundExhausted reports whether e was caused by exhausting a finite carrier bound.
func (e *CarrierFailureError) IsBoundExhausted() bool {
	return e != nil && e.Bound != CarrierLimitNone
}

// Sanitized returns a shallow copy of e with Destination and inline URL secrets
// in Reason redacted via [urlpolicy.RedactURL].
func (e *CarrierFailureError) Sanitized() *CarrierFailureError {
	if e == nil {
		return nil
	}
	cp := *e
	raw := cp.Destination
	cp.Destination = urlpolicy.RedactURL(raw)
	if raw != "" && cp.Destination != raw && cp.Reason != "" {
		cp.Reason = strings.ReplaceAll(cp.Reason, raw, cp.Destination)
	}
	cp.Reason = redactInlineURLs(cp.Reason)
	return &cp
}

// Error formats e with secret URL components removed from Destination.
func (e *CarrierFailureError) Error() string {
	if e == nil {
		return ErrCarrierFailure.Error()
	}
	dest := urlpolicy.RedactURL(e.Destination)
	reason := e.Reason
	if e.Destination != "" && dest != e.Destination && reason != "" {
		reason = strings.ReplaceAll(reason, e.Destination, dest)
	}

	var b strings.Builder
	b.WriteString(ErrCarrierFailure.Error())

	var meta []string
	if e.Carrier != "" {
		meta = append(meta, "carrier="+e.Carrier)
	}
	if e.ConversationKind != ConversationUnknown && e.ConversationKind.Valid() {
		meta = append(meta, "kind="+e.ConversationKind.String())
	}
	if e.Phase != "" {
		meta = append(meta, "phase="+e.Phase)
	}
	if dest != "" {
		meta = append(meta, fmt.Sprintf("dest=%q", dest))
	}
	if e.HTTPStatus != 0 {
		meta = append(meta, fmt.Sprintf("status=%d", e.HTTPStatus))
	}
	if e.HasRetryAfter {
		meta = append(meta, fmt.Sprintf("retry_after=%s", e.RetryAfter))
	}
	if e.HasExitCode {
		meta = append(meta, fmt.Sprintf("exit=%d", e.ExitCode))
	}
	if e.Bound != CarrierLimitNone {
		switch e.Bound {
		case CarrierLimitIdle:
			meta = append(meta, fmt.Sprintf("bound=idle(%s)", e.IdleBound))
		case CarrierLimitLowSpeed:
			meta = append(meta, fmt.Sprintf("bound=low-speed(limit=%d,duration=%s)", e.LowSpeedBytesPerSec, e.LowSpeedDuration))
		default:
			meta = append(meta, fmt.Sprintf("bound=%s(limit=%d,observed=%d)", e.Bound, e.Limit, e.Observed))
		}
	}
	if len(meta) > 0 {
		b.WriteString(" [")
		b.WriteString(strings.Join(meta, " "))
		b.WriteByte(']')
	}
	if reason != "" {
		b.WriteString(": ")
		b.WriteString(redactInlineURLs(reason))
	}
	if e.Cause != nil {
		b.WriteString(": ")
		b.WriteString(redactInlineURLs(e.Cause.Error()))
	}
	return b.String()
}

// String returns e.Error() so fmt formatting never leaks raw URL secrets.
func (e *CarrierFailureError) String() string {
	return e.Error()
}

// GoString formats e with Destination and Reason sanitized via [CarrierFailureError.Sanitized].
func (e *CarrierFailureError) GoString() string {
	if e == nil {
		return "(*transport.CarrierFailureError)(nil)"
	}
	s := e.Sanitized()
	return fmt.Sprintf("&transport.CarrierFailureError{Carrier:%q, Phase:%q, Destination:%q, Reason:%q}",
		s.Carrier, s.Phase, s.Destination, s.Reason)
}

// Format implements [fmt.Formatter] so %v, %+v, and %#v never leak raw URL secrets.
func (e *CarrierFailureError) Format(f fmt.State, verb rune) {
	switch verb {
	case 'v':
		if f.Flag('#') {
			_, _ = f.Write([]byte(e.GoString()))
			return
		}
		_, _ = f.Write([]byte(e.Error()))
	case 's':
		_, _ = f.Write([]byte(e.Error()))
	case 'q':
		_, _ = fmt.Fprintf(f, "%q", e.Error())
	default:
		_, _ = fmt.Fprintf(f, "%%!%c(*transport.CarrierFailureError=%s)", verb, e.Error())
	}
}

// Is matches [ErrCarrierFailure].
func (e *CarrierFailureError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrCarrierFailure
}

// Unwrap returns e.Cause.
func (e *CarrierFailureError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// ServerUnverifiedError reports that TLS or pinned-public-key peer verification
// failed.
type ServerUnverifiedError struct {
	Host   string
	Reason string
	Cause  error
}

// Kind returns [ErrServerUnverified], or "" when e is nil.
func (e *ServerUnverifiedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrServerUnverified
}

// Error formats e.
func (e *ServerUnverifiedError) Error() string {
	if e == nil {
		return ErrServerUnverified.Error()
	}
	if e.Host != "" && e.Reason != "" {
		return fmt.Sprintf("%s (%s): %s", ErrServerUnverified, e.Host, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("%s: %s", ErrServerUnverified, e.Reason)
	}
	return ErrServerUnverified.Error()
}

// Is matches [ErrServerUnverified] and [credential.ErrServerUnverified].
func (e *ServerUnverifiedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrServerUnverified || target == credential.ErrServerUnverified
}

// Unwrap returns e.Cause.
func (e *ServerUnverifiedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// IsServerUnverified marks [*ServerUnverifiedError] for cross-package refusal checks.
func (e *ServerUnverifiedError) IsServerUnverified() bool { return e != nil }

// ProgramRefusedError reports that caller program permission denied launching
// an external SSH, proxy, helper, or access-hook subprocess.
type ProgramRefusedError struct {
	Program string
	Role    string
	Args    []string
	Reason  string
	Cause   error
}

// Kind returns [ErrProgramRefused], or "" when e is nil.
func (e *ProgramRefusedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrProgramRefused
}

// Error formats e.
func (e *ProgramRefusedError) Error() string {
	if e == nil {
		return ErrProgramRefused.Error()
	}
	if e.Program != "" && e.Role != "" && e.Reason != "" {
		return fmt.Sprintf("%s (%s role=%s): %s", ErrProgramRefused, e.Program, e.Role, e.Reason)
	}
	if e.Program != "" && e.Role != "" {
		return fmt.Sprintf("%s (%s role=%s)", ErrProgramRefused, e.Program, e.Role)
	}
	if e.Reason != "" {
		return fmt.Sprintf("%s: %s", ErrProgramRefused, e.Reason)
	}
	return ErrProgramRefused.Error()
}

// Is matches [ErrProgramRefused] and [credential.ErrProgramRefused].
func (e *ProgramRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrProgramRefused || target == credential.ErrProgramRefused
}

// Unwrap returns e.Cause.
func (e *ProgramRefusedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// IsProgramRefusal reports whether e is a non-nil [*ProgramRefusedError] for
// cross-package program-refusal propagation.
func (e *ProgramRefusedError) IsProgramRefusal() bool {
	return e != nil
}

// RequestDeniedError reports that server-side host authorization, an admitted
// access-hook, or a serving request-approval function denied a service request.
type RequestDeniedError struct {
	Service    Service
	Version    ProtocolVersion
	HasVersion bool
	Phase      string
	Command    string
	Path       string
	Reason     string
	Cause      error
}

// Kind returns [ErrRequestDenied], or "" when e is nil.
func (e *RequestDeniedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrRequestDenied
}

// Error formats e.
func (e *RequestDeniedError) Error() string {
	if e == nil {
		return ErrRequestDenied.Error()
	}
	if e.Service != "" && e.Path != "" && e.Reason != "" {
		return fmt.Sprintf("%s (%s %q): %s", ErrRequestDenied, e.Service, e.Path, e.Reason)
	}
	if e.Service != "" && e.Phase != "" && e.Reason != "" {
		return fmt.Sprintf("%s (%s phase=%s): %s", ErrRequestDenied, e.Service, e.Phase, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("%s: %s", ErrRequestDenied, e.Reason)
	}
	return ErrRequestDenied.Error()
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

// OutsideViewError reports that a required client-supplied object or reference
// name is outside the supplied served view and ID policy.
type OutsideViewError struct {
	Service    Service
	Version    ProtocolVersion
	HasVersion bool
	Phase      string
	ID         object.ID
	Ref        reference.Name
	Policy     string
	Reason     string
}

// Kind returns [ErrOutsideView], or "" when e is nil.
func (e *OutsideViewError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrOutsideView
}

// Error formats e.
func (e *OutsideViewError) Error() string {
	if e == nil {
		return ErrOutsideView.Error()
	}
	var subject string
	switch {
	case !e.Ref.IsZero() && e.ID.IsSet():
		subject = fmt.Sprintf("%s (%s)", e.Ref, e.ID)
	case !e.Ref.IsZero():
		subject = e.Ref.String()
	case e.ID.IsSet():
		subject = e.ID.String()
	}
	if subject != "" && e.Reason != "" {
		return fmt.Sprintf("%s (%s): %s", ErrOutsideView, subject, e.Reason)
	}
	if subject != "" {
		return fmt.Sprintf("%s: %s", ErrOutsideView, subject)
	}
	if e.Reason != "" {
		return fmt.Sprintf("%s: %s", ErrOutsideView, e.Reason)
	}
	return ErrOutsideView.Error()
}

// Is matches [ErrOutsideView].
func (e *OutsideViewError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrOutsideView
}

// MembershipUnavailableError reports that a required membership proof remained
// inconclusive under the selected proof policy or proof bounds.
type MembershipUnavailableError struct {
	Service     Service
	Version     ProtocolVersion
	HasVersion  bool
	Phase       string
	ID          object.ID
	Ref         reference.Name
	ProofPolicy string
	Bound       int64
	Observed    int64
	Reason      string
	Cause       error
}

// Kind returns [ErrMembershipUnavailable], or "" when e is nil.
func (e *MembershipUnavailableError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrMembershipUnavailable
}

// Error formats e.
func (e *MembershipUnavailableError) Error() string {
	if e == nil {
		return ErrMembershipUnavailable.Error()
	}
	if e.ID.IsSet() && e.Reason != "" {
		return fmt.Sprintf("%s (%s): %s", ErrMembershipUnavailable, e.ID, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("%s: %s", ErrMembershipUnavailable, e.Reason)
	}
	return ErrMembershipUnavailable.Error()
}

// Is matches [ErrMembershipUnavailable].
func (e *MembershipUnavailableError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrMembershipUnavailable
}

// Unwrap returns e.Cause.
func (e *MembershipUnavailableError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// InvalidServingPolicyError reports an invalid serving policy, negative serving
// bound, inconsistent part format, unbacked feature offer, or conflicting
// authority profile.
type InvalidServingPolicyError struct {
	Service Service
	Field   string
	Value   string
	Reason  string
	Cause   error
}

// Kind returns [ErrInvalidServingPolicy], or "" when e is nil.
func (e *InvalidServingPolicyError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidServingPolicy
}

// Error formats e.
func (e *InvalidServingPolicyError) Error() string {
	if e == nil {
		return ErrInvalidServingPolicy.Error()
	}
	if e.Field != "" && e.Reason != "" {
		return fmt.Sprintf("%s (%s): %s", ErrInvalidServingPolicy, e.Field, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("%s: %s", ErrInvalidServingPolicy, e.Reason)
	}
	return ErrInvalidServingPolicy.Error()
}

// Is matches [ErrInvalidServingPolicy].
func (e *InvalidServingPolicyError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidServingPolicy
}

// Unwrap returns e.Cause.
func (e *InvalidServingPolicyError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// ServingFunctionFailedError reports that a caller-supplied serving callback
// failed or that offered pack/bundle bytes violated their content assertion.
type ServingFunctionFailedError struct {
	Service    Service
	Version    ProtocolVersion
	HasVersion bool
	Phase      string
	Role       string
	Subject    string
	ID         object.ID
	Reason     string
	Cause      error
}

// Kind returns [ErrServingFunctionFailed], or "" when e is nil.
func (e *ServingFunctionFailedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrServingFunctionFailed
}

// Error formats e.
func (e *ServingFunctionFailedError) Error() string {
	if e == nil {
		return ErrServingFunctionFailed.Error()
	}
	if e.Role != "" && e.Reason != "" {
		return fmt.Sprintf("%s (%s): %s", ErrServingFunctionFailed, e.Role, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("%s: %s", ErrServingFunctionFailed, e.Reason)
	}
	if e.Cause != nil {
		return fmt.Sprintf("%s: %v", ErrServingFunctionFailed, e.Cause)
	}
	return ErrServingFunctionFailed.Error()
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

// NameRefusedError reports that a push command's original or resolved reference
// name was denied by the host's [NamePolicy].
type NameRefusedError struct {
	Command     PushCommand
	ResolvedRef reference.Name
	HasResolved bool
	Reason      string
	Cause       error
}

// Kind returns [ErrNameRefused], or "" when e is nil.
func (e *NameRefusedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrNameRefused
}

// Error formats e.
func (e *NameRefusedError) Error() string {
	if e == nil {
		return ErrNameRefused.Error()
	}
	if !e.Command.Ref.IsZero() && e.Reason != "" {
		return fmt.Sprintf("%s (%s): %s", ErrNameRefused, e.Command.Ref, e.Reason)
	}
	if !e.Command.Ref.IsZero() {
		return fmt.Sprintf("%s: %s", ErrNameRefused, e.Command.Ref)
	}
	return ErrNameRefused.Error()
}

// Is matches [ErrNameRefused].
func (e *NameRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrNameRefused
}

// Unwrap returns e.Cause.
func (e *NameRefusedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// VerdictRejectedError reports that the host push verdict or pre-commit policy
// hook rejected the whole push or specific push commands.
type VerdictRejectedError struct {
	Scope    string
	Commands []PushCommand
	Reason   string
	Cause    error
}

// Kind returns [ErrVerdictRejected], or "" when e is nil.
func (e *VerdictRejectedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrVerdictRejected
}

// Error formats e.
func (e *VerdictRejectedError) Error() string {
	if e == nil {
		return ErrVerdictRejected.Error()
	}
	if e.Scope != "" && e.Reason != "" {
		return fmt.Sprintf("%s (%s): %s", ErrVerdictRejected, e.Scope, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("%s: %s", ErrVerdictRejected, e.Reason)
	}
	return ErrVerdictRejected.Error()
}

// Is matches [ErrVerdictRejected].
func (e *VerdictRejectedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrVerdictRejected
}

// Unwrap returns e.Cause.
func (e *VerdictRejectedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// PushHookRefusedError reports that a pre-receive, update, or proc-receive hook
// refused a push or command, was missing when required, violated the hook
// protocol, or lacked required quarantine object access.
type PushHookRefusedError struct {
	Hook        string
	Commands    []PushCommand
	NotStarted  bool
	ExitCode    int
	HasExitCode bool
	Output      string
	Reason      string
	Cause       error
}

// Kind returns [ErrPushHookRefused], or "" when e is nil.
func (e *PushHookRefusedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrPushHookRefused
}

// Error formats e.
func (e *PushHookRefusedError) Error() string {
	if e == nil {
		return ErrPushHookRefused.Error()
	}
	if e.Hook != "" && e.Reason != "" {
		return fmt.Sprintf("%s (%s): %s", ErrPushHookRefused, e.Hook, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("%s: %s", ErrPushHookRefused, e.Reason)
	}
	return ErrPushHookRefused.Error()
}

// Is matches [ErrPushHookRefused].
func (e *PushHookRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrPushHookRefused
}

// Unwrap returns e.Cause.
func (e *PushHookRefusedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// NonceBadError reports that a push certificate's nonce status was rejected by
// the configured nonce acceptance policy.
type NonceBadError struct {
	Status        NonceStatus
	IssuedNonce   string
	ReceivedNonce string
	SlopSeconds   int64
	PermittedSlop int64
	Reason        string
}

// Kind returns [ErrNonceBad], or "" when e is nil.
func (e *NonceBadError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrNonceBad
}

// Error formats e.
func (e *NonceBadError) Error() string {
	if e == nil {
		return ErrNonceBad.Error()
	}
	if e.Status != NonceUnchecked && e.Reason != "" {
		return fmt.Sprintf("%s (status=%s diff=%ds): %s", ErrNonceBad, e.Status, e.SlopSeconds, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("%s: %s", ErrNonceBad, e.Reason)
	}
	return ErrNonceBad.Error()
}

// Is matches [ErrNonceBad].
func (e *NonceBadError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrNonceBad
}

// PushCommandRejection summarizes one refused push command inside a
// [*PushRejectedError].
type PushCommandRejection struct {
	Command      PushCommand
	ResolvedName reference.Name
	HasResolved  bool
	ClientReason string
	Cause        error
}

// PushRejectedError reports that one or more push commands were refused.
type PushRejectedError struct {
	Phase      string
	Version    ProtocolVersion
	HasVersion bool
	Rejections []PushCommandRejection
	Reason     string
	Cause      error
}

// Kind returns [ErrPushRejected], or "" when e is nil.
func (e *PushRejectedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrPushRejected
}

// Error formats e.
func (e *PushRejectedError) Error() string {
	if e == nil {
		return ErrPushRejected.Error()
	}
	if e.Reason != "" {
		return fmt.Sprintf("%s: %s", ErrPushRejected, e.Reason)
	}
	if len(e.Rejections) > 0 {
		first := e.Rejections[0]
		if first.ClientReason != "" {
			return fmt.Sprintf("%s (%s): %s", ErrPushRejected, first.Command.Ref, first.ClientReason)
		}
	}
	return ErrPushRejected.Error()
}

// Is matches [ErrPushRejected].
func (e *PushRejectedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrPushRejected
}

// Unwrap returns e.Cause when set, or the unique specific rejection cause error
// across e.Rejections so callers can inspect [ErrNameRefused],
// [ErrVerdictRejected], [ErrPushHookRefused], [ErrOutsideView], and
// [ErrNonceBad] via [errors.Is] and [errors.As].
func (e *PushRejectedError) Unwrap() []error {
	if e == nil {
		return nil
	}
	var errs []error
	if e.Cause != nil {
		errs = append(errs, e.Cause)
	}
	for _, r := range e.Rejections {
		if r.Cause != nil && !slices.Contains(errs, r.Cause) {
			errs = append(errs, r.Cause)
		}
	}
	return errs
}

// StaticFallbackError signals that HTTP discovery or an FTP carrier selected a
// static repository view (or WebDAV push composition) rather than a smart
// protocol conversation.
//
// When Handler is non-nil, callers invoking [Carrier.Open] directly rather than
// through [Peer] must call [StaticFallbackError.Close] if they do not execute a
// transfer on Handler.
type StaticFallbackError struct {
	Selection HTTPStaticSelection
	Handler   StaticTransferHandler
}

// Kind returns [ErrStaticFallbackSelected], or "" when e is nil.
func (e *StaticFallbackError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrStaticFallbackSelected
}

// Error formats e with a redacted BaseURL.
func (e *StaticFallbackError) Error() string {
	if e == nil {
		return ErrStaticFallbackSelected.Error()
	}
	base := urlpolicy.RedactURL(e.Selection.BaseURL)
	if base == "" && !e.Selection.ResolvedAddress.IsZero() {
		base = e.Selection.ResolvedAddress.Redacted()
	}
	if base != "" {
		return fmt.Sprintf("%s: %q", ErrStaticFallbackSelected, base)
	}
	return ErrStaticFallbackSelected.Error()
}

// String returns e.Error() so fmt formatting never exposes selection secrets.
func (e *StaticFallbackError) String() string {
	return e.Error()
}

// GoString formats e with BaseURL redacted so %#v never dumps selection fields.
func (e *StaticFallbackError) GoString() string {
	if e == nil {
		return "(*transport.StaticFallbackError)(nil)"
	}
	base := urlpolicy.RedactURL(e.Selection.BaseURL)
	if base == "" && !e.Selection.ResolvedAddress.IsZero() {
		base = e.Selection.ResolvedAddress.Redacted()
	}
	return fmt.Sprintf("&transport.StaticFallbackError{BaseURL:%q, Service:%q}", base, e.Selection.Service)
}

// Format implements [fmt.Formatter] so %s, %q, %v, %+v, and %#v never expose selection secrets.
func (e *StaticFallbackError) Format(f fmt.State, verb rune) {
	switch verb {
	case 'v':
		if f.Flag('#') {
			_, _ = f.Write([]byte(e.GoString()))
			return
		}
		_, _ = f.Write([]byte(e.Error()))
	case 's':
		_, _ = f.Write([]byte(e.Error()))
	case 'q':
		_, _ = fmt.Fprintf(f, "%q", e.Error())
	default:
		_, _ = fmt.Fprintf(f, "%%!%c(*transport.StaticFallbackError=%s)", verb, e.Error())
	}
}

// Is matches [ErrStaticFallbackSelected].
func (e *StaticFallbackError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrStaticFallbackSelected
}

// Close releases e.Handler when present.
func (e *StaticFallbackError) Close() error {
	if e == nil || e.Handler == nil {
		return nil
	}
	return e.Handler.Close()
}

func capPeerBytesToLimits(peer []byte, limits WireLimits) []byte {
	if len(peer) == 0 {
		return nil
	}
	maxKeep := limits.MaxPacketLength
	if maxKeep <= 0 || maxKeep > pktline.MaxPacketLength {
		maxKeep = pktline.MaxPacketLength
	}
	if limits.MaxTotalBytes >= 0 && int64(maxKeep) > limits.MaxTotalBytes {
		maxKeep = int(limits.MaxTotalBytes)
	}
	if maxKeep <= 0 {
		return nil
	}
	if len(peer) > maxKeep {
		peer = peer[:maxKeep]
	}
	return slices.Clone(peer)
}

func wrapProtocolError(
	ctx context.Context,
	err error,
	service Service,
	version ProtocolVersion,
	hasVersion bool,
	phase string,
	limits WireLimits,
) error {
	if err == nil {
		return nil
	}
	if ctx != nil && ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return ctx.Err()
	}
	var tperr *ProtocolError
	if errors.As(err, &tperr) && tperr != nil {
		cp := *tperr
		if cp.Service == "" {
			cp.Service = service
		}
		if !cp.HasVersion && hasVersion {
			cp.Version = version
			cp.HasVersion = true
		}
		if cp.Phase == "" {
			cp.Phase = phase
		}
		cp.PeerBytes = capPeerBytesToLimits(cp.PeerBytes, limits)
		return &cp
	}
	var trerr *RemoteError
	if errors.As(err, &trerr) && trerr != nil {
		cp := *trerr
		if cp.Service == "" {
			cp.Service = service
		}
		if cp.Phase == "" {
			cp.Phase = phase
		}
		return &cp
	}
	if errors.Is(err, object.ErrFormatMismatch) ||
		errors.Is(err, urlpolicy.ErrURLRefused) ||
		errors.Is(err, ErrCarrierFailure) ||
		errors.Is(err, ErrProgramRefused) ||
		errors.Is(err, ErrRequestDenied) ||
		errors.Is(err, ErrOutsideView) ||
		errors.Is(err, ErrMembershipUnavailable) ||
		errors.Is(err, ErrInvalidServingPolicy) ||
		errors.Is(err, ErrServingFunctionFailed) ||
		errors.Is(err, ErrPushRejected) ||
		errors.Is(err, ErrNameRefused) ||
		errors.Is(err, ErrVerdictRejected) ||
		errors.Is(err, ErrPushHookRefused) ||
		errors.Is(err, ErrNonceBad) ||
		errors.Is(err, ErrCapabilityMissing) ||
		errors.Is(err, ErrExpectationMismatch) ||
		errors.Is(err, ErrInvalidClientRequest) ||
		errors.Is(err, ErrShallowUpdateRefused) ||
		errors.Is(err, ErrFetchIncomplete) ||
		errors.Is(err, ErrShallowRemoteRefused) {
		return err
	}
	var pperr *pktline.ProtocolError
	if errors.As(err, &pperr) && pperr != nil {
		svc := service
		if svc == "" && pperr.Service != "" {
			svc = Service(pperr.Service)
		}
		ver := version
		hasVer := hasVersion
		if !hasVer && pperr.HasVersion {
			ver = ProtocolVersion(pperr.Version)
			hasVer = true
		}
		ph := phase
		if ph == "" {
			ph = pperr.Phase
		}
		return &ProtocolError{
			Service:    svc,
			Version:    ver,
			HasVersion: hasVer,
			Phase:      ph,
			Direction:  pperr.Direction,
			Offset:     pperr.Offset,
			Field:      pperr.Field,
			Limit:      fromPktlineLimit(pperr.Limit),
			Bound:      pperr.Bound,
			Observed:   pperr.Observed,
			IdleBound:  pperr.IdleBound,
			PeerBytes:  capPeerBytesToLimits(pperr.PeerBytes, limits),
			Reason:     pperr.Reason,
			Cause:      pperr.Cause,
		}
	}
	var prerr *pktline.RemoteError
	if errors.As(err, &prerr) && prerr != nil {
		svc := service
		if svc == "" && prerr.Service != "" {
			svc = Service(prerr.Service)
		}
		ph := phase
		if ph == "" {
			ph = prerr.Phase
		}
		return newRemoteError(prerr.Source, svc, ph, prerr.Offset, prerr.Message, prerr.Raw, prerr.Cause)
	}
	return &ProtocolError{
		Service:    service,
		Version:    version,
		HasVersion: hasVersion,
		Phase:      phase,
		Reason:     err.Error(),
		Cause:      err,
	}
}

// CapabilityMissingError reports that the peer's selected transport or protocol
// version lacks a feature required by the client request.
type CapabilityMissingError struct {
	Service    Service
	Version    ProtocolVersion
	HasVersion bool
	Phase      string
	Feature    string
	Advertised CapabilityList
	Reason     string
	Cause      error
}

// Kind returns [ErrCapabilityMissing], or "" when e is nil.
func (e *CapabilityMissingError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrCapabilityMissing
}

// Error formats e and its diagnostic metadata.
func (e *CapabilityMissingError) Error() string {
	if e == nil {
		return ErrCapabilityMissing.Error()
	}
	var b strings.Builder
	b.WriteString(ErrCapabilityMissing.Error())
	var meta []string
	if e.Service != "" {
		meta = append(meta, "service="+string(e.Service))
	}
	if e.HasVersion {
		meta = append(meta, fmt.Sprintf("version=%d", e.Version))
	}
	if e.Phase != "" {
		meta = append(meta, "phase="+e.Phase)
	}
	if e.Feature != "" {
		meta = append(meta, "feature="+e.Feature)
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

// Is matches [ErrCapabilityMissing].
func (e *CapabilityMissingError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrCapabilityMissing
}

// Unwrap returns e.Cause.
func (e *CapabilityMissingError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// ExpectationConflict describes one expected vs. observed remote reference
// value mismatch during push expectation verification.
type ExpectationConflict struct {
	Ref             reference.Name
	ExpectedPresent bool
	ExpectedID      object.ID
	ObservedPresent bool
	ObservedID      object.ID
}

// ExpectationMismatchError reports one or more explicit remote reference
// expectation mismatches detected before sending push commands.
type ExpectationMismatchError struct {
	Service    Service
	Version    ProtocolVersion
	HasVersion bool
	Phase      string
	Mismatches []ExpectationConflict
	Reason     string
	Cause      error
}

// Kind returns [ErrExpectationMismatch], or "" when e is nil.
func (e *ExpectationMismatchError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrExpectationMismatch
}

// Error formats e and its conflicting expectations.
func (e *ExpectationMismatchError) Error() string {
	if e == nil {
		return ErrExpectationMismatch.Error()
	}
	var b strings.Builder
	b.WriteString(ErrExpectationMismatch.Error())
	if len(e.Mismatches) > 0 {
		c := e.Mismatches[0]
		exp := "absent"
		if c.ExpectedPresent {
			exp = c.ExpectedID.String()
		}
		obs := "absent"
		if c.ObservedPresent {
			obs = c.ObservedID.String()
		}
		fmt.Fprintf(&b, " [ref=%s expected=%s observed=%s count=%d]", c.Ref, exp, obs, len(e.Mismatches))
	}
	if e.Reason != "" {
		b.WriteString(": ")
		b.WriteString(e.Reason)
	}
	return b.String()
}

// Is matches [ErrExpectationMismatch].
func (e *ExpectationMismatchError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrExpectationMismatch
}

// Unwrap returns e.Cause.
func (e *ExpectationMismatchError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// InvalidClientRequestError reports locally invalid client request parameters
// rejected during preflight.
type InvalidClientRequestError struct {
	Op     string
	Field  string
	Value  string
	Reason string
	Cause  error
}

// Kind returns [ErrInvalidClientRequest], or "" when e is nil.
func (e *InvalidClientRequestError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidClientRequest
}

// Error formats e with redacted field/value context.
func (e *InvalidClientRequestError) Error() string {
	if e == nil {
		return ErrInvalidClientRequest.Error()
	}
	var b strings.Builder
	b.WriteString(ErrInvalidClientRequest.Error())
	var meta []string
	if e.Op != "" {
		meta = append(meta, "op="+e.Op)
	}
	if e.Field != "" {
		meta = append(meta, "field="+e.Field)
	}
	if e.Value != "" {
		meta = append(meta, "value="+urlpolicy.RedactURL(e.Value))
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

// Is matches [ErrInvalidClientRequest].
func (e *InvalidClientRequestError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidClientRequest
}

// Unwrap returns e.Cause.
func (e *InvalidClientRequestError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// IsInvalidClientRequest marks [*InvalidClientRequestError] for cross-package checks.
func (e *InvalidClientRequestError) IsInvalidClientRequest() bool { return e != nil }

// ShallowUpdateRefusedError reports that a wanted history requires new shallow
// boundary roots from a shallow remote without update-shallow permission.
type ShallowUpdateRefusedError struct {
	WantedID      object.ID
	SourceName    string
	RequiredRoots []object.ID
	Reason        string
}

// Kind returns [ErrShallowUpdateRefused], or "" when e is nil.
func (e *ShallowUpdateRefusedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrShallowUpdateRefused
}

// Error formats e with wanted ID and required root count.
func (e *ShallowUpdateRefusedError) Error() string {
	if e == nil {
		return ErrShallowUpdateRefused.Error()
	}
	var b strings.Builder
	b.WriteString(ErrShallowUpdateRefused.Error())
	if e.WantedID.IsSet() {
		fmt.Fprintf(&b, " [want=%s roots=%d]", e.WantedID, len(e.RequiredRoots))
	}
	if e.Reason != "" {
		b.WriteString(": ")
		b.WriteString(e.Reason)
	}
	return b.String()
}

// Is matches [ErrShallowUpdateRefused].
func (e *ShallowUpdateRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrShallowUpdateRefused
}

// FetchIncompleteError reports that a completed fetch exchange left one or more
// non-refused wanted objects unavailable or wanted-ref names unresolved.
type FetchIncompleteError struct {
	Phase              string
	MissingWants       []object.ID
	UnresolvedWantRefs []reference.Name
	Reason             string
	Cause              error
}

// Kind returns [ErrFetchIncomplete], or "" when e is nil.
func (e *FetchIncompleteError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrFetchIncomplete
}

// Error formats e with missing wants and unresolved reference names.
func (e *FetchIncompleteError) Error() string {
	if e == nil {
		return ErrFetchIncomplete.Error()
	}
	var b strings.Builder
	b.WriteString(ErrFetchIncomplete.Error())
	if e.Phase != "" {
		fmt.Fprintf(&b, " [phase=%s missing=%d unresolved=%d]", e.Phase, len(e.MissingWants), len(e.UnresolvedWantRefs))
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

// Is matches [ErrFetchIncomplete].
func (e *FetchIncompleteError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrFetchIncomplete
}

// Unwrap returns e.Cause.
func (e *FetchIncompleteError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// ShallowRemoteRefusedError reports that a fetch configured to refuse shallow
// remotes received shallow commit declarations from the peer.
type ShallowRemoteRefusedError struct {
	Phase       string
	DeclaredIDs []object.ID
	Reason      string
}

// Kind returns [ErrShallowRemoteRefused], or "" when e is nil.
func (e *ShallowRemoteRefusedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrShallowRemoteRefused
}

// Error formats e with the number of declared shallow IDs.
func (e *ShallowRemoteRefusedError) Error() string {
	if e == nil {
		return ErrShallowRemoteRefused.Error()
	}
	var b strings.Builder
	b.WriteString(ErrShallowRemoteRefused.Error())
	fmt.Fprintf(&b, " [declared=%d]", len(e.DeclaredIDs))
	if e.Reason != "" {
		b.WriteString(": ")
		b.WriteString(e.Reason)
	}
	return b.String()
}

// Is matches [ErrShallowRemoteRefused].
func (e *ShallowRemoteRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrShallowRemoteRefused
}
