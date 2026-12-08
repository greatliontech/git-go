package transport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/greatliontech/git-go/lib/iobound"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// Service names one of Git's wire transport services.
type Service string

const (
	// ServiceUploadPack names the git-upload-pack fetch and discovery service.
	ServiceUploadPack Service = "git-upload-pack"
	// ServiceReceivePack names the git-receive-pack push service.
	ServiceReceivePack Service = "git-receive-pack"
	// ServiceUploadArchive names the git-upload-archive archive service.
	ServiceUploadArchive Service = "git-upload-archive"
)

// Valid reports whether s is a recognized Git wire service.
func (s Service) Valid() bool {
	switch s {
	case ServiceUploadPack, ServiceReceivePack, ServiceUploadArchive:
		return true
	default:
		return false
	}
}

// ShortName returns s without its leading "git-" prefix ("upload-pack",
// "receive-pack", or "upload-archive"), or string(s) if invalid.
func (s Service) ShortName() string {
	if s.Valid() {
		return strings.TrimPrefix(string(s), "git-")
	}
	return string(s)
}

// ParseService parses a full wire service name ("git-upload-pack",
// "git-receive-pack", or "git-upload-archive").
func ParseService(raw string) (Service, bool) {
	svc := Service(raw)
	return svc, svc.Valid()
}

// ServiceFromShortName resolves a short service name ("upload-pack",
// "receive-pack", or "upload-archive") or full "git-*" name to [Service].
func ServiceFromShortName(name string) (Service, bool) {
	if svc, ok := ParseService(name); ok {
		return svc, true
	}
	svc := Service("git-" + name)
	return svc, svc.Valid()
}

// ConversationKind distinguishes continuous bidirectional stream conversations
// from stateless request/response round conversations.
type ConversationKind uint8

const (
	// ConversationUnknown denotes an unspecified conversation framing mode.
	ConversationUnknown ConversationKind = 0
	// ConversationStream denotes a continuous full-duplex stream conversation.
	ConversationStream ConversationKind = 1
	// ConversationStateless denotes a stateless request/response round conversation.
	ConversationStateless ConversationKind = 2
)

// Valid reports whether k is a defined [ConversationKind] constant.
func (k ConversationKind) Valid() bool {
	return k <= ConversationStateless
}

// String returns the canonical name of k.
func (k ConversationKind) String() string {
	switch k {
	case ConversationUnknown:
		return "unknown"
	case ConversationStream:
		return "stream"
	case ConversationStateless:
		return "stateless"
	default:
		return fmt.Sprintf("ConversationKind(%d)", k)
	}
}

// WireLimits specifies explicit finite nonnegative caller bounds for protocol
// packet counts per phase, total bytes per operation, capability count and
// bytes, negotiation rounds, and idle wait duration.
//
// Zero count or byte bounds permit none, and a zero IdleTimeout permits no
// waiting on a blocking stream; use [DefaultWireLimits] for standard finite
// bounds.
type WireLimits struct {
	MaxPacketLength      int
	MaxPhasePackets      int64
	MaxTotalBytes        int64
	MaxCapabilities      int
	MaxCapabilityBytes   int
	MaxNegotiationRounds int
	IdleTimeout          time.Duration
}

// DefaultWireLimits returns explicit finite [WireLimits] suitable for ordinary
// client and server exchanges.
func DefaultWireLimits() WireLimits {
	return WireLimits{
		MaxPacketLength:      pktline.MaxPacketLength,
		MaxPhasePackets:      262144,
		MaxTotalBytes:        2 << 30,
		MaxCapabilities:      1024,
		MaxCapabilityBytes:   65536,
		MaxNegotiationRounds: 1024,
		IdleTimeout:          5 * time.Minute,
	}
}

// ValidateWireLimits rejects negative or out-of-range [WireLimits] fields with
// [*ProtocolError] ahead of cancellation or wire I/O.
func ValidateWireLimits(lim WireLimits, dir pktline.Direction, service Service, version opt.Val[ProtocolVersion], phase string) error {
	ver, hasVersion := version.Get()
	mkErr := func(field string, kind ProtocolLimitKind, bound, observed int64, idle time.Duration, reason string) error {
		return &ProtocolError{
			Service:    service,
			Version:    ver,
			HasVersion: hasVersion,
			Phase:      phase,
			Direction:  dir,
			Field:      field,
			Limit:      kind,
			Bound:      bound,
			Observed:   observed,
			IdleBound:  idle,
			Reason:     reason,
		}
	}
	if !dir.Valid() {
		return mkErr("Direction", LimitNone, 0, 0, 0, "invalid direction")
	}
	if lim.MaxPacketLength < 0 || lim.MaxPacketLength > pktline.MaxPacketLength || (lim.MaxPacketLength > 0 && lim.MaxPacketLength < pktline.HeaderLength) {
		return mkErr("MaxPacketLength", LimitPacketLength, pktline.MaxPacketLength, int64(lim.MaxPacketLength), 0, "MaxPacketLength outside valid range")
	}
	if lim.MaxPhasePackets < 0 {
		return mkErr("MaxPhasePackets", LimitPhasePackets, lim.MaxPhasePackets, 0, 0, "negative MaxPhasePackets")
	}
	if lim.MaxTotalBytes < 0 {
		return mkErr("MaxTotalBytes", LimitTotalBytes, lim.MaxTotalBytes, 0, 0, "negative MaxTotalBytes")
	}
	if lim.MaxCapabilities < 0 {
		return mkErr("MaxCapabilities", LimitCapabilities, int64(lim.MaxCapabilities), 0, 0, "negative MaxCapabilities")
	}
	if lim.MaxCapabilityBytes < 0 {
		return mkErr("MaxCapabilityBytes", LimitCapabilityBytes, int64(lim.MaxCapabilityBytes), 0, 0, "negative MaxCapabilityBytes")
	}
	if lim.MaxNegotiationRounds < 0 {
		return mkErr("MaxNegotiationRounds", LimitNegotiationRounds, int64(lim.MaxNegotiationRounds), 0, 0, "negative MaxNegotiationRounds")
	}
	if lim.IdleTimeout < 0 {
		return mkErr("IdleTimeout", LimitIdle, 0, 0, lim.IdleTimeout, "negative IdleTimeout")
	}
	return nil
}

func toPktlineLimits(lim WireLimits) pktline.Limits {
	return pktline.Limits{
		MaxPhasePackets: opt.Of(lim.MaxPhasePackets),
		MaxTotalBytes:   opt.Of(lim.MaxTotalBytes),
		IdleTimeout:     opt.Of(lim.IdleTimeout),
	}
}

// EventKind classifies diagnostic events emitted by protocol codecs and
// carriers without writing to stdout/stderr.
type EventKind uint8

const (
	// EventProgress identifies sideband-2 progress messages.
	EventProgress EventKind = 1
	// EventProgramMessage identifies subprocess standard-error messages.
	EventProgramMessage EventKind = 2
	// EventNotice identifies informational protocol or carrier notices.
	EventNotice EventKind = 3
	// EventRemoteError identifies fatal peer-reported error messages.
	EventRemoteError EventKind = 4
)

// Valid reports whether k is a defined non-zero [EventKind].
func (k EventKind) Valid() bool {
	return k >= EventProgress && k <= EventRemoteError
}

// String returns the canonical name of k.
func (k EventKind) String() string {
	switch k {
	case EventProgress:
		return "progress"
	case EventProgramMessage:
		return "program-message"
	case EventNotice:
		return "notice"
	case EventRemoteError:
		return "remote-error"
	default:
		return fmt.Sprintf("EventKind(%d)", k)
	}
}

// Event carries one progress frame, subprocess stderr message, or informational
// notice emitted during a protocol or carrier operation.
type Event struct {
	Kind    EventKind
	Service Service
	Carrier string
	Phase   string
	Message []byte
}

// EventSink receives non-fatal protocol and carrier events.
type EventSink interface {
	OnEvent(ev Event)
}

// EventSinkFunc adapts a plain function to [EventSink].
type EventSinkFunc func(ev Event)

// OnEvent invokes f(ev) when f is non-nil.
func (f EventSinkFunc) OnEvent(ev Event) {
	if f == nil {
		return
	}
	f(ev)
}

func emitEvent(sink EventSink, ev Event) {
	if sink == nil {
		return
	}
	if fn, ok := sink.(EventSinkFunc); ok && fn == nil {
		return
	}
	if ev.Message != nil {
		if bytes.Contains(ev.Message, []byte("//")) {
			ev.Message = []byte(redactInlineURLs(string(ev.Message)))
		} else {
			ev.Message = slices.Clone(ev.Message)
		}
	}
	sink.OnEvent(ev)
}

func emitRemoteErrorIfPresent(sink EventSink, defaultService Service, defaultPhase string, err error) {
	if sink == nil || err == nil {
		return
	}
	var rerr *RemoteError
	if !errors.As(err, &rerr) || rerr == nil {
		return
	}
	svc := rerr.Service
	if svc == "" {
		svc = defaultService
	}
	ph := rerr.Phase
	if ph == "" {
		ph = defaultPhase
	}
	emitEvent(sink, Event{
		Kind:    EventRemoteError,
		Service: svc,
		Phase:   ph,
		Message: []byte(rerr.Message),
	})
}

func progressSinkForEvents(sink EventSink, service Service, phase string) pktline.ProgressSink {
	if sink == nil {
		return nil
	}
	if fn, ok := sink.(EventSinkFunc); ok && fn == nil {
		return nil
	}
	return pktline.ProgressSinkFunc(func(msg []byte) {
		emitEvent(sink, Event{
			Kind:    EventProgress,
			Service: service,
			Phase:   phase,
			Message: msg,
		})
	})
}

func progressSinkForDynamicPhase(sink EventSink, service Service, phaseHolder *atomic.Value) pktline.ProgressSink {
	if sink == nil {
		return nil
	}
	if fn, ok := sink.(EventSinkFunc); ok && fn == nil {
		return nil
	}
	return pktline.ProgressSinkFunc(func(msg []byte) {
		phase, _ := phaseHolder.Load().(string)
		emitEvent(sink, Event{
			Kind:    EventProgress,
			Service: service,
			Phase:   phase,
			Message: msg,
		})
	})
}

// CarrierMetadata describes the carrier identity, sanitized destination, and
// conversation kind associated with an open [Conversation].
type CarrierMetadata struct {
	Carrier              string
	Destination          string
	Kind                 ConversationKind
	Service              Service
	DiscoveredVersion    ProtocolVersion
	HasDiscoveredVersion bool
}

// RoundRequest describes one discrete request/response exchange on a
// [ConversationStateless] conversation. Pass an [io.ReadSeeker] (such as
// [*bytes.Reader]) in Body when the request body may be replayed across
// method-preserving HTTP redirects or authentication challenges.
type RoundRequest struct {
	Phase        string
	Body         io.Reader
	CompressGzip bool
}

// NewBytesRoundRequest constructs a replayable [RoundRequest] backed by a
// [*bytes.Reader] over body.
func NewBytesRoundRequest(phase string, body []byte, compressGzip bool) RoundRequest {
	return RoundRequest{
		Phase:        phase,
		Body:         bytes.NewReader(body),
		CompressGzip: compressGzip,
	}
}

// Conversation connects client protocol operations to a peer service over
// either a continuous bidirectional stream ([ConversationStream]) or discrete
// request/response rounds ([ConversationStateless]), owning its underlying
// transport resources until [Conversation.Close] returns.
type Conversation interface {
	Kind() ConversationKind
	Metadata() CarrierMetadata
	Advertisement() io.Reader
	Reader() io.Reader
	Writer() io.Writer
	Round(ctx context.Context, req RoundRequest) (io.ReadCloser, error)
	Close() error
}

// HalfCloser is optionally implemented by stream conversations whose outbound
// write half can be closed independently of their inbound read half.
type HalfCloser interface {
	CloseWrite() error
}

// ServerStream is the server-side endpoint of an in-process bidirectional
// stream conversation.
type ServerStream interface {
	Reader() io.Reader
	Writer() io.Writer
	Close() error
}

// StatelessRoundHandler serves stateless discovery (advertise=true) and
// stateless RPC rounds (advertise=false) for [NewInMemoryStateless].
type StatelessRoundHandler interface {
	ServeRound(ctx context.Context, advertise bool, req io.Reader, resp io.Writer) error
}

// StatelessRoundHandlerFunc adapts a plain function to [StatelessRoundHandler].
type StatelessRoundHandlerFunc func(ctx context.Context, advertise bool, req io.Reader, resp io.Writer) error

// ServeRound invokes f(ctx, advertise, req, resp).
func (f StatelessRoundHandlerFunc) ServeRound(ctx context.Context, advertise bool, req io.Reader, resp io.Writer) error {
	if ctx == nil {
		panic("transport: nil context.Context in StatelessRoundHandlerFunc.ServeRound is misuse")
	}
	if f == nil {
		return NewCarrierFailureError("in-memory", ConversationStateless, "round", "", "nil StatelessRoundHandlerFunc", nil)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return f(ctx, advertise, req, resp)
}

type streamConversation struct {
	meta         CarrierMetadata
	r            io.Reader
	w            io.Writer
	readAdapter  *deadlineReaderAdapter
	writeAdapter *deadlineWriterAdapter
	closeWriteF  func() error
	closeF       func() error
	closeOnce    sync.Once
	closeErr     error
}

// NewStreamConversation wraps a continuous bidirectional byte stream (r, w) and
// an optional closeFn as a [ConversationStream] [Conversation], automatically
// wiring [HalfCloser.CloseWrite] when w implements [HalfCloser].
func NewStreamConversation(meta CarrierMetadata, r io.Reader, w io.Writer, closeFn func() error) (Conversation, error) {
	return NewStreamConversationWithHalfClose(meta, r, w, nil, closeFn)
}

// NewStreamConversationWithHalfClose wraps a continuous bidirectional byte
// stream (r, w) with explicit half-close (closeWriteFn) and teardown (closeFn)
// callbacks as a [ConversationStream] [Conversation]. When closeWriteFn is nil
// and w implements [HalfCloser], w.CloseWrite is used.
func NewStreamConversationWithHalfClose(
	meta CarrierMetadata,
	r io.Reader,
	w io.Writer,
	closeWriteFn func() error,
	closeFn func() error,
) (Conversation, error) {
	if r == nil || w == nil {
		return nil, NewCarrierFailureError(meta.Carrier, ConversationStream, "open", meta.Destination, "nil stream reader or writer", nil)
	}
	meta.Kind = ConversationStream
	meta.Destination = urlpolicy.RedactURL(meta.Destination)
	cwFn := closeWriteFn
	if cwFn == nil {
		if hc, ok := w.(HalfCloser); ok {
			cwFn = hc.CloseWrite
		} else if wc, ok := w.(io.WriteCloser); ok {
			if _, isDuplex := w.(io.Reader); !isDuplex {
				cwFn = wc.Close
			}
		}
	}
	wrappedR, rAdapter := wrapPersistentStreamReaderNoAutoClose(r)
	wrappedW, wAdapter := wrapPersistentStreamWriterNoAutoClose(w)
	return &streamConversation{
		meta:         meta,
		r:            wrappedR,
		w:            wrappedW,
		readAdapter:  rAdapter,
		writeAdapter: wAdapter,
		closeWriteF:  cwFn,
		closeF:       closeFn,
	}, nil
}

func (c *streamConversation) Kind() ConversationKind    { return ConversationStream }
func (c *streamConversation) Metadata() CarrierMetadata { return c.meta }
func (c *streamConversation) Advertisement() io.Reader  { return c.r }
func (c *streamConversation) Reader() io.Reader         { return c.r }
func (c *streamConversation) Writer() io.Writer         { return c.w }

func (c *streamConversation) Round(ctx context.Context, _ RoundRequest) (io.ReadCloser, error) {
	if ctx == nil {
		panic("transport: nil context.Context in Conversation.Round is misuse")
	}
	return nil, NewCarrierFailureError(c.meta.Carrier, ConversationStream, "round", c.meta.Destination, "stateless Round is not supported on a continuous stream conversation", nil)
}

func (c *streamConversation) CloseWrite() error {
	if c.closeWriteF != nil {
		return c.closeWriteF()
	}
	return nil
}

func (c *streamConversation) Close() error {
	c.closeOnce.Do(func() {
		if c.closeF != nil {
			c.closeErr = c.closeF()
		}
		c.readAdapter.stopWorker()
		c.writeAdapter.stopWorker()
	})
	return c.closeErr
}

type memoryServerStream struct {
	pipe      *pktline.MemoryPipe
	closeOnce sync.Once
	closeErr  error
}

func (s *memoryServerStream) Reader() io.Reader { return s.pipe }
func (s *memoryServerStream) Writer() io.Writer { return s.pipe }
func (s *memoryServerStream) Close() error {
	s.closeOnce.Do(func() {
		s.closeErr = s.pipe.Close()
	})
	return s.closeErr
}

// NewInMemoryStream constructs a connected client [Conversation]
// ([ConversationStream]) and [ServerStream] pair over in-process
// [pktline.MemoryPipe] endpoints without opening OS files, sockets, or
// subprocesses.
func NewInMemoryStream(service Service) (Conversation, ServerStream) {
	clientPipe, serverPipe := pktline.NewMemoryPipe()
	meta := CarrierMetadata{
		Carrier:     "in-memory",
		Destination: "memory://stream",
		Kind:        ConversationStream,
		Service:     service,
	}
	conv := &streamConversation{
		meta:   meta,
		r:      clientPipe,
		w:      clientPipe,
		closeF: clientPipe.Close,
	}
	srv := &memoryServerStream{pipe: serverPipe}
	return conv, srv
}

type inMemoryStatelessConversation struct {
	meta      CarrierMetadata
	adv       *bytes.Reader
	handler   StatelessRoundHandler
	mu        sync.Mutex
	closed    bool
	activeRnd sync.WaitGroup
}

// NewInMemoryStateless opens an in-process [ConversationStateless] conversation
// by running handler once with advertise=true to capture the initial
// advertisement and executing each subsequent [Conversation.Round] as an
// independent stateless request/response invocation without OS files, sockets,
// or subprocesses.
func NewInMemoryStateless(ctx context.Context, service Service, handler StatelessRoundHandler) (Conversation, error) {
	if ctx == nil {
		panic("transport: nil context.Context in NewInMemoryStateless is misuse")
	}
	if handler == nil {
		return nil, NewCarrierFailureError("in-memory", ConversationStateless, "open", "memory://stateless", "nil StatelessRoundHandler", nil)
	}
	if fn, ok := handler.(StatelessRoundHandlerFunc); ok && fn == nil {
		return nil, NewCarrierFailureError("in-memory", ConversationStateless, "open", "memory://stateless", "nil StatelessRoundHandlerFunc", nil)
	}
	if !service.Valid() {
		return nil, NewCarrierFailureError("in-memory", ConversationStateless, "open", "memory://stateless", fmt.Sprintf("invalid service %q", service), nil)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var advBytes []byte
	if service != ServiceUploadArchive {
		var advBuf bytes.Buffer
		if err := handler.ServeRound(ctx, true, bytes.NewReader(nil), &advBuf); err != nil {
			if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
				return nil, ctx.Err()
			}
			if errors.Is(err, ErrCarrierFailure) {
				return nil, err
			}
			return nil, NewCarrierFailureError("in-memory", ConversationStateless, "discovery", "memory://stateless", "stateless advertisement handler failed", err)
		}
		advBytes = stripTrailingResponseEndPacket(advBuf.Bytes())
	}
	return &inMemoryStatelessConversation{
		meta: CarrierMetadata{
			Carrier:     "in-memory",
			Destination: "memory://stateless",
			Kind:        ConversationStateless,
			Service:     service,
		},
		adv:     bytes.NewReader(advBytes),
		handler: handler,
	}, nil
}

func (c *inMemoryStatelessConversation) Kind() ConversationKind    { return ConversationStateless }
func (c *inMemoryStatelessConversation) Metadata() CarrierMetadata { return c.meta }
func (c *inMemoryStatelessConversation) Advertisement() io.Reader  { return c.adv }
func (c *inMemoryStatelessConversation) Reader() io.Reader         { return nil }
func (c *inMemoryStatelessConversation) Writer() io.Writer         { return nil }

func (c *inMemoryStatelessConversation) Round(ctx context.Context, req RoundRequest) (io.ReadCloser, error) {
	if ctx == nil {
		panic("transport: nil context.Context in Conversation.Round is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, NewCarrierFailureError("in-memory", ConversationStateless, req.Phase, c.meta.Destination, "conversation closed", io.ErrClosedPipe)
	}
	c.activeRnd.Add(1)
	c.mu.Unlock()

	var bodyBytes []byte
	if req.Body != nil {
		var err error
		bodyBytes, err = io.ReadAll(req.Body)
		if err != nil {
			c.activeRnd.Done()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, NewCarrierFailureError("in-memory", ConversationStateless, req.Phase, c.meta.Destination, "failed reading round request body", err)
		}
	}

	var respBuf bytes.Buffer
	err := c.handler.ServeRound(ctx, false, bytes.NewReader(bodyBytes), &respBuf)
	if err != nil {
		c.activeRnd.Done()
		if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return nil, ctx.Err()
		}
		if errors.Is(err, ErrCarrierFailure) {
			return nil, err
		}
		return nil, NewCarrierFailureError("in-memory", ConversationStateless, req.Phase, c.meta.Destination, "stateless round handler failed", err)
	}

	respBytes := stripTrailingResponseEndPacket(respBuf.Bytes())
	return &trackedBytesReadCloser{
		r: bytes.NewReader(respBytes),
		onClose: func() {
			c.activeRnd.Done()
		},
	}, nil
}

func (c *inMemoryStatelessConversation) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.activeRnd.Wait()
	return nil
}

// StatelessRoundFunc executes a single stateless request/response round for a
// custom [ConversationStateless] [Carrier], returning the response body stream.
type StatelessRoundFunc func(ctx context.Context, req RoundRequest) (io.ReadCloser, error)

type customStatelessConversation struct {
	meta      CarrierMetadata
	adv       io.Reader
	roundFn   StatelessRoundFunc
	closeFn   func() error
	mu        sync.Mutex
	closed    bool
	openResp  map[*trackedCustomRoundBody]struct{}
	activeRnd sync.WaitGroup
	closeOnce sync.Once
	closeErr  error
}

type trackedCustomRoundBody struct {
	rc      io.ReadCloser
	once    sync.Once
	err     error
	onClose func()
}

func (b *trackedCustomRoundBody) Read(p []byte) (int, error) {
	return b.rc.Read(p)
}

func (b *trackedCustomRoundBody) Close() error {
	b.once.Do(func() {
		b.err = b.rc.Close()
		if b.onClose != nil {
			b.onClose()
		}
	})
	return b.err
}

// NewStatelessConversation constructs a [ConversationStateless] [Conversation]
// over an initial advertisement reader, a per-round request/response function,
// and an optional closeFn that joins and releases carrier resources.
func NewStatelessConversation(
	meta CarrierMetadata,
	adv io.Reader,
	roundFn StatelessRoundFunc,
	closeFn func() error,
) (Conversation, error) {
	carrier := meta.Carrier
	if carrier == "" {
		carrier = "custom"
	}
	if roundFn == nil {
		return nil, NewCarrierFailureError(carrier, ConversationStateless, "open", meta.Destination, "nil StatelessRoundFunc", nil)
	}
	if adv == nil {
		if meta.Service == ServiceUploadArchive {
			adv = bytes.NewReader(nil)
		} else {
			return nil, NewCarrierFailureError(carrier, ConversationStateless, "open", meta.Destination, "nil advertisement reader", nil)
		}
	}
	meta.Carrier = carrier
	meta.Kind = ConversationStateless
	meta.Destination = urlpolicy.RedactURL(meta.Destination)
	return &customStatelessConversation{
		meta:     meta,
		adv:      adv,
		roundFn:  roundFn,
		closeFn:  closeFn,
		openResp: make(map[*trackedCustomRoundBody]struct{}),
	}, nil
}

func (c *customStatelessConversation) Kind() ConversationKind    { return ConversationStateless }
func (c *customStatelessConversation) Metadata() CarrierMetadata { return c.meta }
func (c *customStatelessConversation) Advertisement() io.Reader  { return c.adv }
func (c *customStatelessConversation) Reader() io.Reader         { return nil }
func (c *customStatelessConversation) Writer() io.Writer         { return nil }
func (c *customStatelessConversation) CloseWrite() error         { return nil }

func (c *customStatelessConversation) Round(ctx context.Context, req RoundRequest) (io.ReadCloser, error) {
	if ctx == nil {
		panic("transport: nil context.Context in Conversation.Round is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, NewCarrierFailureError(c.meta.Carrier, ConversationStateless, req.Phase, c.meta.Destination, "conversation closed", io.ErrClosedPipe)
	}
	c.activeRnd.Add(1)
	c.mu.Unlock()

	rc, err := c.roundFn(ctx, req)
	if err != nil {
		c.activeRnd.Done()
		if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return nil, ctx.Err()
		}
		if errors.Is(err, ErrCarrierFailure) {
			return nil, err
		}
		return nil, NewCarrierFailureError(c.meta.Carrier, ConversationStateless, req.Phase, c.meta.Destination, "stateless round failed", err)
	}
	if rc == nil {
		c.activeRnd.Done()
		return nil, NewCarrierFailureError(c.meta.Carrier, ConversationStateless, req.Phase, c.meta.Destination, "nil stateless round response body", nil)
	}

	wrapped := &trackedCustomRoundBody{rc: rc}
	wrapped.onClose = func() {
		c.mu.Lock()
		delete(c.openResp, wrapped)
		c.mu.Unlock()
		c.activeRnd.Done()
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = wrapped.Close()
		return nil, NewCarrierFailureError(c.meta.Carrier, ConversationStateless, req.Phase, c.meta.Destination, "conversation closed", io.ErrClosedPipe)
	}
	c.openResp[wrapped] = struct{}{}
	c.mu.Unlock()
	return wrapped, nil
}

func (c *customStatelessConversation) Close() error {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		open := make([]*trackedCustomRoundBody, 0, len(c.openResp))
		for b := range c.openResp {
			open = append(open, b)
		}
		c.mu.Unlock()
		for _, b := range open {
			_ = b.Close()
		}
		if ac, ok := c.adv.(io.Closer); ok {
			_ = ac.Close()
		}
		c.activeRnd.Wait()
		if c.closeFn != nil {
			c.closeErr = c.closeFn()
		}
	})
	return c.closeErr
}

type trackedBytesReadCloser struct {
	r        *bytes.Reader
	once     sync.Once
	closed   bool
	deadline time.Time
	mu       sync.Mutex
	onClose  func()
}

func (t *trackedBytesReadCloser) SetReadDeadline(dl time.Time) error {
	t.mu.Lock()
	t.deadline = dl
	t.mu.Unlock()
	return nil
}

func (t *trackedBytesReadCloser) Read(p []byte) (int, error) {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	dl := t.deadline
	t.mu.Unlock()
	if !dl.IsZero() && !time.Now().Before(dl) {
		return 0, idleTimeoutErr{}
	}
	return t.r.Read(p)
}

func (t *trackedBytesReadCloser) Close() error {
	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()
	t.once.Do(func() {
		if t.onClose != nil {
			t.onClose()
		}
	})
	return nil
}

// stripTrailingResponseEndPacket strips a terminal 0002 response-end control
// packet at a stateless round boundary when all preceding packets form valid
// pkt-line frames ending right before that final 4-byte 0002 packet.
func stripTrailingResponseEndPacket(raw []byte) []byte {
	if len(raw) < pktline.HeaderLength || string(raw[len(raw)-pktline.HeaderLength:]) != "0002" {
		return raw
	}
	pos := 0
	limit := len(raw) - pktline.HeaderLength
	for pos < limit {
		if limit-pos < pktline.HeaderLength {
			return raw
		}
		var hdr [pktline.HeaderLength]byte
		copy(hdr[:], raw[pos:pos+pktline.HeaderLength])
		kind, payloadLen, err := pktline.ParseHeader(hdr)
		if err != nil {
			return raw
		}
		step := pktline.HeaderLength
		if !kind.IsControl() {
			step += payloadLen
		}
		if pos+step > limit {
			return raw
		}
		pos += step
	}
	if pos == limit {
		return raw[:limit]
	}
	return raw
}

// deadlineReaderAdapter adapts an arbitrary io.Reader onto [iobound.DeadlineReader]
// so pktline.Reader, PackStream, and stream carriers enforce IdleTimeout and
// context cancellation without per-packet goroutine allocations or closing
// borrowed streams unless explicitly owned.
type deadlineReaderAdapter struct {
	inner *iobound.DeadlineReader
}

func wrapReaderForDeadlines(r io.Reader) io.Reader {
	if r == nil {
		return nil
	}
	switch r.(type) {
	case *pktline.MemoryPipe, pktline.ReadDeadlineSetter, *bytes.Reader, *bytes.Buffer, *strings.Reader:
		return r
	default:
		var owned io.Closer
		if cl, ok := r.(io.Closer); ok {
			owned = cl
		}
		return &deadlineReaderAdapter{
			inner: iobound.NewDeadlineReader(r, iobound.ReaderOptions{OwnedCloser: owned}),
		}
	}
}

func wrapStreamReaderNoAutoClose(r io.Reader) (io.Reader, *deadlineReaderAdapter) {
	if r == nil {
		return nil, nil
	}
	switch r.(type) {
	case *pktline.MemoryPipe, pktline.ReadDeadlineSetter, *bytes.Reader, *bytes.Buffer, *strings.Reader:
		return r, nil
	default:
		da := &deadlineReaderAdapter{
			inner: iobound.NewDeadlineReader(r, iobound.ReaderOptions{}),
		}
		return da, da
	}
}

func wrapPersistentStreamReaderNoAutoClose(r io.Reader) (io.Reader, *deadlineReaderAdapter) {
	if r == nil {
		return nil, nil
	}
	switch r.(type) {
	case *pktline.MemoryPipe, pktline.ReadDeadlineSetter, *bytes.Reader, *bytes.Buffer, *strings.Reader:
		return r, nil
	default:
		da := &deadlineReaderAdapter{
			inner: iobound.NewDeadlineReader(r, iobound.ReaderOptions{Persistent: true}),
		}
		return da, da
	}
}

type idleTimeoutErr struct{}

func (idleTimeoutErr) Error() string   { return "transport: idle deadline exceeded" }
func (idleTimeoutErr) Timeout() bool   { return true }
func (idleTimeoutErr) Temporary() bool { return true }

func (d *deadlineReaderAdapter) SetReadDeadline(t time.Time) error {
	if d == nil || d.inner == nil {
		return nil
	}
	return d.inner.SetReadDeadline(t)
}

func (d *deadlineReaderAdapter) Read(p []byte) (int, error) {
	if d == nil || d.inner == nil {
		return 0, io.ErrClosedPipe
	}
	n, err := d.inner.Read(p)
	if errors.Is(err, iobound.ErrIdleTimeout) {
		return n, idleTimeoutErr{}
	}
	return n, err
}

func (d *deadlineReaderAdapter) stopWorker() {
	if d != nil && d.inner != nil {
		d.inner.Stop()
	}
}

func (d *deadlineReaderAdapter) joinInFlight() {
	if d != nil && d.inner != nil {
		d.inner.JoinInFlight()
	}
}

func (d *deadlineReaderAdapter) closeAndJoinInFlight(abort io.Closer) {
	if d != nil && d.inner != nil {
		d.inner.AbortAndWait(abort)
	}
}

func (d *deadlineReaderAdapter) Close() error {
	if d == nil || d.inner == nil {
		return nil
	}
	return d.inner.Close()
}

type deadlineWriterAdapter struct {
	inner *iobound.DeadlineWriter
}

func wrapWriterForDeadlines(w io.Writer) io.Writer {
	if w == nil {
		return nil
	}
	switch w.(type) {
	case *pktline.MemoryPipe, pktline.WriteDeadlineSetter, *bytes.Buffer:
		return w
	default:
		var owned io.Closer
		if cl, ok := w.(io.Closer); ok {
			owned = cl
		}
		return &deadlineWriterAdapter{
			inner: iobound.NewDeadlineWriter(w, iobound.WriterOptions{OwnedCloser: owned}),
		}
	}
}

func wrapStreamWriterNoAutoClose(w io.Writer) (io.Writer, *deadlineWriterAdapter) {
	if w == nil {
		return nil, nil
	}
	switch w.(type) {
	case *pktline.MemoryPipe, pktline.WriteDeadlineSetter, *bytes.Buffer:
		return w, nil
	default:
		da := &deadlineWriterAdapter{
			inner: iobound.NewDeadlineWriter(w, iobound.WriterOptions{}),
		}
		return da, da
	}
}

func wrapPersistentStreamWriterNoAutoClose(w io.Writer) (io.Writer, *deadlineWriterAdapter) {
	if w == nil {
		return nil, nil
	}
	switch w.(type) {
	case *pktline.MemoryPipe, pktline.WriteDeadlineSetter, *bytes.Buffer:
		return w, nil
	default:
		da := &deadlineWriterAdapter{
			inner: iobound.NewDeadlineWriter(w, iobound.WriterOptions{Persistent: true}),
		}
		return da, da
	}
}

func (d *deadlineWriterAdapter) SetWriteDeadline(t time.Time) error {
	if d == nil || d.inner == nil {
		return nil
	}
	return d.inner.SetWriteDeadline(t)
}

func (d *deadlineWriterAdapter) Write(p []byte) (int, error) {
	if d == nil || d.inner == nil {
		return 0, io.ErrClosedPipe
	}
	n, err := d.inner.Write(p)
	if errors.Is(err, iobound.ErrIdleTimeout) {
		return n, idleTimeoutErr{}
	}
	return n, err
}

func (d *deadlineWriterAdapter) stopWorker() {
	if d != nil && d.inner != nil {
		d.inner.Stop()
	}
}

func (d *deadlineWriterAdapter) joinInFlight() {
	if d != nil && d.inner != nil {
		d.inner.JoinInFlight()
	}
}

func (d *deadlineWriterAdapter) closeAndJoinInFlight(abort io.Closer) {
	if d != nil && d.inner != nil {
		d.inner.AbortAndWait(abort)
	}
}

func (d *deadlineWriterAdapter) Close() error {
	if d == nil || d.inner == nil {
		return nil
	}
	return d.inner.Close()
}

// NewProtocolReader validates limits and constructs a [*pktline.Reader] over r
// with full protocol metadata and deadline support.
func NewProtocolReader(r io.Reader, service Service, version opt.Val[ProtocolVersion], phase string, limits WireLimits) (*pktline.Reader, error) {
	if err := ValidateWireLimits(limits, pktline.DirectionRead, service, version, phase); err != nil {
		return nil, err
	}
	ver, hasVersion := version.Get()
	if r == nil {
		return nil, &ProtocolError{
			Service:    service,
			Version:    ver,
			HasVersion: hasVersion,
			Phase:      phase,
			Direction:  pktline.DirectionRead,
			Field:      "Reader",
			Reason:     "nil io.Reader",
		}
	}
	var pktVer opt.Val[int]
	if hasVersion {
		pktVer = opt.Of(int(ver))
	}
	rd, err := pktline.NewReaderWithOptions(wrapReaderForDeadlines(r), pktline.ReaderOptions{
		Service:         string(service),
		Version:         pktVer,
		Phase:           phase,
		MaxPacketLength: opt.Of(limits.MaxPacketLength),
		Limits:          toPktlineLimits(limits),
	})
	if err != nil {
		return nil, wrapProtocolError(nil, err, service, ver, hasVersion, phase, limits)
	}
	return rd, nil
}

// NewProtocolWriter validates limits and constructs a [*pktline.Writer] over w
// with full protocol metadata and deadline support.
func NewProtocolWriter(w io.Writer, service Service, version opt.Val[ProtocolVersion], phase string, limits WireLimits) (*pktline.Writer, error) {
	if err := ValidateWireLimits(limits, pktline.DirectionWrite, service, version, phase); err != nil {
		return nil, err
	}
	ver, hasVersion := version.Get()
	if w == nil {
		return nil, &ProtocolError{
			Service:    service,
			Version:    ver,
			HasVersion: hasVersion,
			Phase:      phase,
			Direction:  pktline.DirectionWrite,
			Field:      "Writer",
			Reason:     "nil io.Writer",
		}
	}
	var pktVer opt.Val[int]
	if hasVersion {
		pktVer = opt.Of(int(ver))
	}
	wr, err := pktline.NewWriterWithOptions(wrapWriterForDeadlines(w), pktline.WriterOptions{
		Service:         string(service),
		Version:         pktVer,
		Phase:           phase,
		MaxPacketLength: opt.Of(limits.MaxPacketLength),
		Limits:          toPktlineLimits(limits),
	})
	if err != nil {
		return nil, wrapProtocolError(nil, err, service, ver, hasVersion, phase, limits)
	}
	return wr, nil
}

// PackStream exposes an inbound pack payload as a forward-only byte stream
// whose completion requires the enclosing protocol terminator (when
// sideband-framed) and releases owned stream/conversation resources on Close.
type PackStream struct {
	ctx        context.Context
	service    Service
	version    ProtocolVersion
	hasVersion bool
	phase      string
	limits     WireLimits

	// Sideband-demultiplexed mode (v0/v1 sideband or v2 packfile section).
	demux *pktline.SidebandDemux

	// Raw unframed mode (v0/v1 non-sideband fetch or receive-pack inbound push).
	rawR       io.Reader
	rds        pktline.ReadDeadlineSetter
	mp         *pktline.MemoryPipe
	startBytes int64

	bytesRead int64
	eof       bool
	verified  bool
	closed    bool
	termErr   error
	releaseFn func() error
	closeOnce sync.Once
	closeErr  error
}

func newSidebandPackStream(
	ctx context.Context,
	r *pktline.Reader,
	mode pktline.SidebandMode,
	events EventSink,
	service Service,
	version ProtocolVersion,
	hasVersion bool,
	phase string,
	limits WireLimits,
	releaseFn func() error,
) (*PackStream, error) {
	r.ResetPhase(phase)
	demux, err := pktline.NewSidebandDemux(r, mode, progressSinkForEvents(events, service, phase))
	if err != nil {
		if releaseFn != nil {
			_ = releaseFn()
		}
		return nil, wrapProtocolError(ctx, err, service, version, hasVersion, phase, limits)
	}
	return &PackStream{
		ctx:        ctx,
		service:    service,
		version:    version,
		hasVersion: hasVersion,
		phase:      phase,
		limits:     limits,
		demux:      demux,
		releaseFn:  releaseFn,
	}, nil
}

func newRawPackStream(
	ctx context.Context,
	raw io.Reader,
	alreadyReadBytes int64,
	service Service,
	version ProtocolVersion,
	hasVersion bool,
	phase string,
	limits WireLimits,
	releaseFn func() error,
) (*PackStream, error) {
	if raw == nil {
		if releaseFn != nil {
			_ = releaseFn()
		}
		return nil, &ProtocolError{
			Service:    service,
			Version:    version,
			HasVersion: hasVersion,
			Phase:      phase,
			Direction:  pktline.DirectionRead,
			Field:      "PackStream",
			Reason:     "nil raw pack reader",
		}
	}
	wrapped := wrapReaderForDeadlines(raw)
	ps := &PackStream{
		ctx:        ctx,
		service:    service,
		version:    version,
		hasVersion: hasVersion,
		phase:      phase,
		limits:     limits,
		rawR:       wrapped,
		startBytes: alreadyReadBytes,
		releaseFn:  releaseFn,
	}
	if mp, ok := wrapped.(*pktline.MemoryPipe); ok {
		ps.mp = mp
	}
	if rds, ok := wrapped.(pktline.ReadDeadlineSetter); ok {
		ps.rds = rds
	}
	return ps, nil
}

// Read reads forward-only pack bytes under the stream's bound cancellation
// signal and wire limits.
func (p *PackStream) Read(dst []byte) (int, error) {
	if p == nil {
		return 0, &ProtocolError{
			Direction: pktline.DirectionRead,
			Field:     "PackStream",
			Reason:    "nil PackStream",
		}
	}
	if p.termErr != nil {
		return 0, p.termErr
	}
	if p.eof {
		return 0, io.EOF
	}
	if p.closed {
		perr := &ProtocolError{
			Service:    p.service,
			Version:    p.version,
			HasVersion: p.hasVersion,
			Phase:      p.phase,
			Direction:  pktline.DirectionRead,
			Offset:     p.bytesRead,
			Field:      "PackStream",
			Reason:     "pack stream closed before completion",
		}
		p.termErr = perr
		return 0, perr
	}
	if p.ctx != nil {
		if err := p.ctx.Err(); err != nil {
			p.fail(err)
			return 0, err
		}
	}
	if len(dst) == 0 {
		return 0, nil
	}

	if p.demux != nil {
		n, err := p.demux.ReadContext(p.ctx, dst)
		if n > 0 {
			p.bytesRead += int64(n)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				p.eof = true
				p.verified = true
				_ = p.closeInternal()
				return n, io.EOF
			}
			wrapped := wrapProtocolError(p.ctx, err, p.service, p.version, p.hasVersion, p.phase, p.limits)
			p.fail(wrapped)
			return n, wrapped
		}
		return n, nil
	}

	totalNow := p.startBytes + p.bytesRead
	maxRead := len(dst)
	if p.limits.MaxTotalBytes >= 0 {
		rem := p.limits.MaxTotalBytes - totalNow
		if rem <= 0 {
			maxRead = 1
		} else if int64(maxRead) > rem+1 {
			maxRead = int(rem + 1)
		}
	}

	if p.rds != nil {
		if dErr := p.rds.SetReadDeadline(time.Now().Add(p.limits.IdleTimeout)); dErr != nil {
			wrapped := wrapProtocolError(p.ctx, dErr, p.service, p.version, p.hasVersion, p.phase, p.limits)
			p.fail(wrapped)
			return 0, wrapped
		}
		defer func() { _ = p.rds.SetReadDeadline(time.Time{}) }()
		if p.ctx != nil && p.ctx.Done() != nil {
			afterDone := make(chan struct{})
			stop := context.AfterFunc(p.ctx, func() {
				defer close(afterDone)
				_ = p.rds.SetReadDeadline(time.Now())
			})
			defer func() {
				if !stop() {
					<-afterDone
					_ = p.rds.SetReadDeadline(time.Time{})
				}
			}()
		}
	}

	n, err := p.rawR.Read(dst[:maxRead])
	if n > 0 {
		p.bytesRead += int64(n)
		if p.startBytes+p.bytesRead > p.limits.MaxTotalBytes {
			perr := &ProtocolError{
				Service:    p.service,
				Version:    p.version,
				HasVersion: p.hasVersion,
				Phase:      p.phase,
				Direction:  pktline.DirectionRead,
				Offset:     totalNow,
				Field:      "total-bytes",
				Limit:      LimitTotalBytes,
				Bound:      p.limits.MaxTotalBytes,
				Observed:   p.startBytes + p.bytesRead,
				PeerBytes:  capPeerBytesToLimits(dst[:n], p.limits),
				Reason:     "pack stream exceeded total byte limit",
			}
			p.fail(perr)
			return 0, perr
		}
	}
	if err != nil {
		if errors.Is(err, io.EOF) {
			p.eof = true
			p.verified = true
			_ = p.closeInternal()
			return n, io.EOF
		}
		if p.ctx != nil && p.ctx.Err() != nil {
			cErr := p.ctx.Err()
			p.fail(cErr)
			return n, cErr
		}
		var te interface{ Timeout() bool }
		if errors.As(err, &te) && te.Timeout() {
			perr := &ProtocolError{
				Service:    p.service,
				Version:    p.version,
				HasVersion: p.hasVersion,
				Phase:      p.phase,
				Direction:  pktline.DirectionRead,
				Offset:     p.startBytes + p.bytesRead,
				Field:      "pack",
				Limit:      LimitIdle,
				IdleBound:  p.limits.IdleTimeout,
				Reason:     "pack read idle timeout exceeded",
			}
			p.fail(perr)
			return n, perr
		}
		wrapped := wrapProtocolError(p.ctx, err, p.service, p.version, p.hasVersion, p.phase, p.limits)
		p.fail(wrapped)
		return n, wrapped
	}
	return n, nil
}

// VerifyComplete drains any remaining sideband keepalive/progress frames
// through the required enclosing protocol terminator so a trailing fatal band-3
// frame after pack trailer delivery is surfaced as [*RemoteError] rather than
// treated as pack success.
func (p *PackStream) VerifyComplete() error {
	if p == nil {
		return &ProtocolError{
			Direction: pktline.DirectionRead,
			Field:     "PackStream",
			Reason:    "nil PackStream",
		}
	}
	if p.termErr != nil {
		return p.termErr
	}
	if p.demux != nil && !p.eof {
		var scratch [1024]byte
		for !p.eof {
			n, err := p.Read(scratch[:])
			if n > 0 {
				perr := &ProtocolError{
					Service:    p.service,
					Version:    p.version,
					HasVersion: p.hasVersion,
					Phase:      p.phase,
					Direction:  pktline.DirectionRead,
					Offset:     p.bytesRead - int64(n),
					Field:      "pack",
					Reason:     "unexpected trailing data bytes after pack payload",
				}
				p.fail(perr)
				return perr
			}
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return err
			}
		}
	}
	p.verified = true
	return p.closeInternal()
}

// BytesRead returns the number of pack payload bytes read from p.
func (p *PackStream) BytesRead() int64 {
	if p == nil {
		return 0
	}
	return p.bytesRead
}

func (p *PackStream) fail(err error) {
	if p.termErr == nil && err != nil {
		p.termErr = err
	}
	_ = p.closeInternal()
}

func (p *PackStream) closeInternal() error {
	p.closed = true
	p.closeOnce.Do(func() {
		if p.releaseFn != nil {
			p.closeErr = p.releaseFn()
		}
	})
	return p.closeErr
}

// Close releases any owned round or conversation resources associated with p,
// marking an incomplete stream as released before completion so a later
// [PackStream.VerifyComplete] or [PackStream.Read] fails with [*ProtocolError].
func (p *PackStream) Close() error {
	if p == nil {
		return nil
	}
	if !p.eof && !p.verified && p.termErr == nil {
		p.termErr = &ProtocolError{
			Service:    p.service,
			Version:    p.version,
			HasVersion: p.hasVersion,
			Phase:      p.phase,
			Direction:  pktline.DirectionRead,
			Offset:     p.bytesRead,
			Field:      "PackStream",
			Reason:     "pack stream closed before completion",
		}
	}
	return p.closeInternal()
}
