package transport

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// DefaultGitPort is the default TCP port (9418) for `git://` connections.
const DefaultGitPort = 9418

// FormatGitTCPRequest encodes the initial `git://` service request pkt-line:
// `<service>
// <path>\x00host=<host[:port]>\x00[\x00version=<v>\x00[extra\x00...]]`.
func FormatGitTCPRequest(
	service Service,
	repoPath string,
	hostAndPort string,
	offeredVersion ProtocolVersion,
	extraParams []string,
) ([]byte, error) {
	if !service.Valid() {
		return nil, NewCarrierFailureError("git", ConversationStream, "request", "", fmt.Sprintf("invalid service %q", service), nil)
	}
	if repoPath == "" || strings.ContainsAny(repoPath, "\x00\n") {
		return nil, NewCarrierFailureError("git", ConversationStream, "request", "", "git:// repository path must be non-empty without NUL or LF", nil)
	}
	if hostAndPort == "" || strings.ContainsAny(hostAndPort, "\x00\n") {
		return nil, NewCarrierFailureError("git", ConversationStream, "request", "", "git:// host attribute must be non-empty without NUL or LF", nil)
	}
	effVer, err := EffectiveClientVersion(offeredVersion, service)
	if err != nil {
		return nil, NewCarrierFailureError("git", ConversationStream, "request", "", err.Error(), err)
	}

	var extras []string
	if effVer > ProtocolV0 {
		extras = append(extras, fmt.Sprintf("version=%d", effVer))
	}
	for _, ex := range extraParams {
		if ex == "" {
			continue
		}
		if strings.ContainsAny(ex, "\x00\r\n") {
			return nil, NewCarrierFailureError("git", ConversationStream, "request", "", "git:// extra parameter contains NUL, CR, or LF", nil)
		}
		extras = append(extras, ex)
	}

	var payload bytes.Buffer
	payload.WriteString(string(service))
	payload.WriteByte(' ')
	payload.WriteString(repoPath)
	payload.WriteByte(0)
	payload.WriteString("host=")
	payload.WriteString(hostAndPort)
	payload.WriteByte(0)
	if len(extras) > 0 {
		payload.WriteByte(0)
		for _, ex := range extras {
			payload.WriteString(ex)
			payload.WriteByte(0)
		}
	}

	frame, fErr := pktline.AppendDataPacket(nil, payload.Bytes())
	if fErr != nil {
		return nil, NewCarrierFailureError("git", ConversationStream, "request", "", fErr.Error(), fErr)
	}
	return frame, nil
}

// NetDialer dials network connections for [GitTCPCarrier] (`*net.Dialer`
// satisfies this interface implicitly).
type NetDialer interface {
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
}

// NetDialerFunc adapts a plain function to [NetDialer].
type NetDialerFunc func(ctx context.Context, network, address string) (net.Conn, error)

// DialContext invokes f(ctx, network, address).
func (f NetDialerFunc) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if ctx == nil {
		panic("transport: nil context.Context in NetDialerFunc.DialContext is misuse")
	}
	if f == nil {
		return nil, NewCarrierFailureError("git", ConversationStream, "connect", address, "nil NetDialerFunc", nil)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, network, address)
}

// GitTCPOptions configures [NewGitTCPCarrier].
type GitTCPOptions struct {
	Dialer       NetDialer
	VirtualHost  string
	ProxyProgram string
	ProxyArgs    []string
	ProxyEnv     []string
	Authorizer   ProgramAuthorizer
	Streamer     ProcessStreamer
}

// DefaultGitTCPOptions returns standard [GitTCPOptions].
func DefaultGitTCPOptions() GitTCPOptions {
	return GitTCPOptions{}
}

// GitTCPCarrier implements [Carrier] for `git://` plain TCP (and optional
// proxy-command) connections.
type GitTCPCarrier struct {
	opts GitTCPOptions
}

// NewGitTCPCarrier constructs a [*GitTCPCarrier] from opts.
func NewGitTCPCarrier(opts GitTCPOptions) *GitTCPCarrier {
	opts.ProxyArgs = slices.Clone(opts.ProxyArgs)
	opts.ProxyEnv = slices.Clone(opts.ProxyEnv)
	return &GitTCPCarrier{opts: opts}
}

type tcpConversation struct {
	meta      CarrierMetadata
	rawDest   string
	conn      net.Conn
	bounds    CarrierBounds
	readBytes int64
	sentBytes int64
	readDL    time.Time
	writeDL   time.Time
	mu        sync.Mutex
	closed    bool
	closeOnce sync.Once
	closeErr  error
}

// Open dials the parsed `git://` host and port (default 9418) in the requested
// [AddressFamily] (or starts the configured proxy program under permission),
// sends the initial service request pkt-line, and returns a continuous
// [ConversationStream].
func (c *GitTCPCarrier) Open(ctx context.Context, req ServiceRequest) (Conversation, error) {
	if ctx == nil {
		panic("transport: nil context.Context in GitTCPCarrier.Open is misuse")
	}
	if err := preflightDirectCarrierRequest(req, "git", ConversationStream, true); err != nil {
		return nil, err
	}
	addr := req.Address
	if addr.Kind() != AddressGit {
		return nil, NewCarrierFailureError("git", ConversationStream, "open", addr.Raw(), "address is not a git:// destination", nil)
	}

	port := DefaultGitPort
	portStr := strconv.Itoa(DefaultGitPort)
	if addr.HasPort() {
		port = addr.Port()
		portStr = strconv.Itoa(port)
	}
	if c.opts.ProxyProgram != "" && c.opts.ProxyProgram != "none" {
		// Refuse host or port beginning with "-" before cancellation or invocation.
		if strings.HasPrefix(addr.Host(), "-") || strings.HasPrefix(portStr, "-") || strings.HasPrefix(addr.PortText(), "-") {
			return nil, NewCarrierFailureError("git", ConversationStream, "proxy-option", addr.Raw(), "refusing git proxy host or port beginning with '-'", nil)
		}
	}

	vhost := c.opts.VirtualHost
	if vhost == "" {
		vhost = addr.WireHostPort()
	}
	reqFrame, err := FormatGitTCPRequest(req.Service, addr.Path(), vhost, req.OfferedVersion, req.ExtraParameters)
	if err != nil {
		return nil, err
	}
	if int64(len(reqFrame)) > req.Bounds.MaxRequestBytes {
		cerr := NewCarrierFailureError("git", ConversationStream, "request", addr.Raw(), "git:// initial request exceeds MaxRequestBytes", nil)
		cerr.Bound = CarrierLimitRequestBytes
		cerr.Limit = req.Bounds.MaxRequestBytes
		cerr.Observed = int64(len(reqFrame))
		return nil, cerr
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := enforceInitialPoliciesIfUnchecked(ctx, req, "git", "git"); err != nil {
		return nil, err
	}

	if c.opts.ProxyProgram != "" && c.opts.ProxyProgram != "none" {
		pArgs := append(slices.Clone(c.opts.ProxyArgs), addr.Host(), portStr)
		procReq := ProcessRequest{
			Program: c.opts.ProxyProgram,
			Args:    pArgs,
			Env:     slices.Clone(c.opts.ProxyEnv),
			Role:    "git-proxy",
		}
		proc, pErr := startAuthorizedProcess(ctx, procReq, c.opts.Authorizer, c.opts.Streamer, "git", addr.Raw())
		if pErr != nil {
			return nil, pErr
		}
		conv := newProcessStreamConversation("git", req.Service, addr.Raw(), proc, req.Bounds, req.Events)
		if _, wErr := conv.Writer().Write(reqFrame); wErr != nil {
			_ = conv.Close()
			if errors.Is(wErr, ErrCarrierFailure) {
				return nil, wErr
			}
			return nil, NewCarrierFailureError("git", ConversationStream, "request", addr.Raw(), "failed writing initial git:// request to proxy", wErr)
		}
		return conv, nil
	}

	dialer := c.opts.Dialer
	if dialer == nil {
		dialer = &net.Dialer{}
	}
	if fn, ok := dialer.(NetDialerFunc); ok && fn == nil {
		return nil, NewCarrierFailureError("git", ConversationStream, "connect", addr.Raw(), "nil NetDialerFunc", nil)
	}
	dialCtx := ctx
	var cancel context.CancelFunc
	if req.Bounds.IdleTimeout > 0 {
		dialCtx, cancel = context.WithTimeout(ctx, req.Bounds.IdleTimeout)
	} else {
		dialCtx, cancel = context.WithTimeout(ctx, 0)
	}
	conn, dErr := dialer.DialContext(dialCtx, req.AddressFamily.TCPNetwork(), net.JoinHostPort(addr.Host(), portStr))
	cancel()
	if dErr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var te interface{ Timeout() bool }
		if errors.As(dErr, &te) && te.Timeout() {
			cerr := NewCarrierFailureError("git", ConversationStream, "connect", addr.Raw(), "git:// TCP dial idle timeout exceeded", nil)
			cerr.Bound = CarrierLimitIdle
			cerr.IdleBound = req.Bounds.IdleTimeout
			return nil, cerr
		}
		return nil, NewCarrierFailureError("git", ConversationStream, "connect", addr.Raw(), "git:// TCP connection failed", dErr)
	}

	conv := &tcpConversation{
		meta: CarrierMetadata{
			Carrier:     "git",
			Destination: urlpolicy.RedactURL(addr.Raw()),
			Kind:        ConversationStream,
			Service:     req.Service,
		},
		rawDest: addr.Raw(),
		conn:    conn,
		bounds:  req.Bounds,
	}
	if _, wErr := conv.Write(reqFrame); wErr != nil {
		_ = conv.Close()
		return nil, wErr
	}
	return conv, nil
}

func (c *tcpConversation) Kind() ConversationKind    { return ConversationStream }
func (c *tcpConversation) Metadata() CarrierMetadata { return c.meta }
func (c *tcpConversation) Advertisement() io.Reader  { return c }
func (c *tcpConversation) Reader() io.Reader         { return c }
func (c *tcpConversation) Writer() io.Writer         { return c }

func (c *tcpConversation) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.readDL = t
	c.mu.Unlock()
	err := c.conn.SetReadDeadline(t)
	if errors.Is(err, io.ErrClosedPipe) {
		return nil
	}
	return err
}

func (c *tcpConversation) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	c.writeDL = t
	c.mu.Unlock()
	return c.conn.SetWriteDeadline(t)
}

func (c *tcpConversation) Read(p []byte) (int, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	already := c.readBytes
	callerDL := c.readDL
	c.mu.Unlock()

	if len(p) == 0 {
		return 0, nil
	}
	maxRead := len(p)
	rem := c.bounds.MaxResponseBytes - already
	if rem <= 0 {
		maxRead = 1
	} else if int64(maxRead) > rem+1 {
		maxRead = int(rem + 1)
	}

	now := time.Now()
	carrierDL := now.Add(c.bounds.IdleTimeout)
	useCallerDL := !callerDL.IsZero() && callerDL.Before(carrierDL)
	var effDL time.Time
	if useCallerDL {
		if !callerDL.After(now) {
			return 0, idleTimeoutErr{}
		}
		effDL = callerDL
	} else {
		if c.bounds.IdleTimeout <= 0 {
			cerr := NewCarrierFailureError("git", ConversationStream, "read", c.rawDest, "zero git:// TCP read IdleTimeout permits no waiting", nil)
			cerr.Bound = CarrierLimitIdle
			cerr.IdleBound = c.bounds.IdleTimeout
			return 0, cerr
		}
		effDL = carrierDL
	}
	if err := c.conn.SetReadDeadline(effDL); err != nil && !errors.Is(err, io.ErrClosedPipe) {
		return 0, NewCarrierFailureError("git", ConversationStream, "read", c.rawDest, "failed setting TCP read deadline", err)
	}
	defer func() { _ = c.conn.SetReadDeadline(time.Time{}) }()

	n, err := c.conn.Read(p[:maxRead])
	if n > 0 {
		c.mu.Lock()
		c.readBytes += int64(n)
		obs := c.readBytes
		c.mu.Unlock()
		if obs > c.bounds.MaxResponseBytes {
			_ = c.Close()
			cerr := NewCarrierFailureError("git", ConversationStream, "read", c.rawDest, "git:// response exceeded MaxResponseBytes", nil)
			cerr.Bound = CarrierLimitResponseBytes
			cerr.Limit = c.bounds.MaxResponseBytes
			cerr.Observed = obs
			return 0, cerr
		}
	}
	if err != nil {
		if errors.Is(err, io.EOF) {
			return n, io.EOF
		}
		var te interface{ Timeout() bool }
		if errors.As(err, &te) && te.Timeout() {
			c.mu.Lock()
			curDL := c.readDL
			c.mu.Unlock()
			if useCallerDL || (!curDL.IsZero() && curDL.Before(carrierDL)) {
				return n, idleTimeoutErr{}
			}
			cerr := NewCarrierFailureError("git", ConversationStream, "read", c.rawDest, "git:// TCP read idle timeout exceeded", nil)
			cerr.Bound = CarrierLimitIdle
			cerr.IdleBound = c.bounds.IdleTimeout
			return n, cerr
		}
		return n, NewCarrierFailureError("git", ConversationStream, "read", c.rawDest, "git:// TCP read failed", err)
	}
	return n, nil
}

func (c *tcpConversation) Write(p []byte) (int, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	if c.sentBytes+int64(len(p)) > c.bounds.MaxRequestBytes {
		obs := c.sentBytes + int64(len(p))
		c.mu.Unlock()
		cerr := NewCarrierFailureError("git", ConversationStream, "write", c.rawDest, "git:// request exceeded MaxRequestBytes", nil)
		cerr.Bound = CarrierLimitRequestBytes
		cerr.Limit = c.bounds.MaxRequestBytes
		cerr.Observed = obs
		return 0, cerr
	}
	callerDL := c.writeDL
	c.mu.Unlock()

	now := time.Now()
	carrierDL := now.Add(c.bounds.IdleTimeout)
	useCallerDL := !callerDL.IsZero() && callerDL.Before(carrierDL)
	var effDL time.Time
	if useCallerDL {
		if !callerDL.After(now) {
			return 0, idleTimeoutErr{}
		}
		effDL = callerDL
	} else {
		if c.bounds.IdleTimeout <= 0 {
			cerr := NewCarrierFailureError("git", ConversationStream, "write", c.rawDest, "zero git:// TCP write IdleTimeout permits no waiting", nil)
			cerr.Bound = CarrierLimitIdle
			cerr.IdleBound = c.bounds.IdleTimeout
			return 0, cerr
		}
		effDL = carrierDL
	}
	if err := c.conn.SetWriteDeadline(effDL); err != nil {
		return 0, NewCarrierFailureError("git", ConversationStream, "write", c.rawDest, "failed setting TCP write deadline", err)
	}
	defer func() { _ = c.conn.SetWriteDeadline(time.Time{}) }()

	n, err := c.conn.Write(p)
	if n > 0 {
		c.mu.Lock()
		c.sentBytes += int64(n)
		c.mu.Unlock()
	}
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		var te interface{ Timeout() bool }
		if errors.As(err, &te) && te.Timeout() {
			c.mu.Lock()
			curDL := c.writeDL
			c.mu.Unlock()
			if useCallerDL || (!curDL.IsZero() && curDL.Before(carrierDL)) {
				return n, idleTimeoutErr{}
			}
			cerr := NewCarrierFailureError("git", ConversationStream, "write", c.rawDest, "git:// TCP write idle timeout exceeded", nil)
			cerr.Bound = CarrierLimitIdle
			cerr.IdleBound = c.bounds.IdleTimeout
			return n, cerr
		}
		return n, NewCarrierFailureError("git", ConversationStream, "write", c.rawDest, "git:// TCP write failed", err)
	}
	return n, nil
}

func (c *tcpConversation) CloseWrite() error {
	if cw, ok := c.conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

func (c *tcpConversation) Round(ctx context.Context, _ RoundRequest) (io.ReadCloser, error) {
	if ctx == nil {
		panic("transport: nil context.Context in Conversation.Round is misuse")
	}
	return nil, NewCarrierFailureError("git", ConversationStream, "round", c.rawDest, "stateless Round is not supported on a git:// stream conversation", nil)
}

func (c *tcpConversation) Close() error {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
		c.closeErr = c.conn.Close()
	})
	return c.closeErr
}

// DecodedGitTCPRequest holds the decoded service, raw requested path, sanitized
// lowercase host and port, and extra parameters from a `git://` client packet.
type DecodedGitTCPRequest struct {
	Service         Service
	RequestedPath   string
	SanitizedHost   string
	SanitizedPort   string
	SawExtendedArgs bool
	ExtraParameters []string
	BytesRead       int64
}

// SanitizeDaemonClient sanitizes client-supplied host or port text for
// filesystem interpolation by scanning left-to-right while dropping `/` and
// `\`, dropping any `.` when the accumulated output is empty or already ends
// with `.`, stripping trailing `.` bytes, and lowercasing when lowercase is
// true.
func SanitizeDaemonClient(in string, lowercase bool) string {
	var out []byte
	for i := range len(in) {
		ch := in[i]
		if ch == '/' || ch == '\\' {
			continue
		}
		if ch == '.' && (len(out) == 0 || out[len(out)-1] == '.') {
			continue
		}
		if lowercase && ch >= 'A' && ch <= 'Z' {
			ch += 'a' - 'A'
		}
		out = append(out, ch)
	}
	for len(out) > 0 && out[len(out)-1] == '.' {
		out = out[:len(out)-1]
	}
	return string(out)
}

// ParseDaemonHostAttribute parses a `host=` attribute value into sanitized
// lowercase host and sanitized port, separating `[ipv6]` from optional `:port`
// or splitting unbracketed values at the last colon, and rejecting unclosed `[`
// or garbage after `]` as [*CarrierFailureError].
func ParseDaemonHostAttribute(val string) (sanitizedHost, sanitizedPort string, err error) {
	if val == "" {
		return "", "", nil
	}
	var rawHost, rawPort string
	hasPort := false
	if strings.HasPrefix(val, "[") {
		closeBr := strings.IndexByte(val, ']')
		if closeBr < 0 {
			return "", "", NewCarrierFailureError("git-daemon", ConversationStream, "request-host", "", "unclosed '[' in daemon host attribute", nil)
		}
		rawHost = val[1:closeBr]
		rem := val[closeBr+1:]
		if rem != "" {
			if rem[0] != ':' {
				return "", "", NewCarrierFailureError("git-daemon", ConversationStream, "request-host", "", "garbage after closing ']' in daemon host attribute", nil)
			}
			rawPort = rem[1:]
			hasPort = true
		}
	} else {
		if lastColon := strings.LastIndexByte(val, ':'); lastColon >= 0 {
			rawHost = val[:lastColon]
			rawPort = val[lastColon+1:]
			hasPort = true
		} else {
			rawHost = val
		}
	}
	sanitizedHost = SanitizeDaemonClient(rawHost, true)
	if hasPort {
		sanitizedPort = SanitizeDaemonClient(rawPort, false)
	}
	return sanitizedHost, sanitizedPort, nil
}

// DecodeGitTCPRequest reads and decodes exactly one initial `git://` service
// request pkt-line from r without consuming any following service bytes,
// wrapping packet decoding errors as [*CarrierFailureError].
func DecodeGitTCPRequest(ctx context.Context, r io.Reader, maxPacketBytes int, idle time.Duration) (DecodedGitTCPRequest, error) {
	if ctx == nil {
		panic("transport: nil context.Context in DecodeGitTCPRequest is misuse")
	}
	if r == nil {
		return DecodedGitTCPRequest{}, NewCarrierFailureError("git-daemon", ConversationStream, "request", "", "nil request reader", nil)
	}
	if maxPacketBytes < 0 || maxPacketBytes > pktline.MaxPacketLength {
		cerr := NewCarrierFailureError("git-daemon", ConversationStream, "request", "", fmt.Sprintf("maxPacketBytes %d outside [0, %d]", maxPacketBytes, pktline.MaxPacketLength), nil)
		cerr.Bound = CarrierLimitRequestBytes
		cerr.Limit = int64(maxPacketBytes)
		return DecodedGitTCPRequest{}, cerr
	}
	if idle < 0 {
		cerr := NewCarrierFailureError("git-daemon", ConversationStream, "request", "", "negative idle timeout", nil)
		cerr.Bound = CarrierLimitIdle
		cerr.IdleBound = idle
		return DecodedGitTCPRequest{}, cerr
	}
	if maxPacketBytes < pktline.HeaderLength {
		cerr := NewCarrierFailureError("git-daemon", ConversationStream, "request", "", "maxPacketBytes below 4-byte pkt-line header", nil)
		cerr.Bound = CarrierLimitRequestBytes
		cerr.Limit = int64(maxPacketBytes)
		cerr.Observed = pktline.HeaderLength
		return DecodedGitTCPRequest{}, cerr
	}
	if err := ctx.Err(); err != nil {
		return DecodedGitTCPRequest{}, err
	}

	var origAbort io.Closer
	if cl, ok := r.(io.Closer); ok {
		origAbort = cl
	}
	wrappedR, rAdapter := wrapStreamReaderNoAutoClose(r)

	var hdr [pktline.HeaderLength]byte
	if err := readExactDaemonBytes(ctx, wrappedR, rAdapter, origAbort, hdr[:], idle); err != nil {
		return DecodedGitTCPRequest{}, err
	}
	kind, payloadLen, hErr := pktline.ParseHeader(hdr)
	if hErr != nil {
		return DecodedGitTCPRequest{}, NewCarrierFailureError("git-daemon", ConversationStream, "request", "", "invalid initial pkt-line header", hErr)
	}
	if kind.IsControl() {
		return DecodedGitTCPRequest{}, NewCarrierFailureError("git-daemon", ConversationStream, "request", "", fmt.Sprintf("unexpected %s control packet as daemon service request", kind), nil)
	}
	wireLen := pktline.HeaderLength + payloadLen
	if wireLen > maxPacketBytes {
		cerr := NewCarrierFailureError("git-daemon", ConversationStream, "request", "", "daemon initial request packet exceeds maxPacketBytes", nil)
		cerr.Bound = CarrierLimitRequestBytes
		cerr.Limit = int64(maxPacketBytes)
		cerr.Observed = int64(wireLen)
		return DecodedGitTCPRequest{}, cerr
	}

	payload := make([]byte, payloadLen)
	if payloadLen > 0 {
		if err := readExactDaemonBytes(ctx, wrappedR, rAdapter, origAbort, payload, idle); err != nil {
			return DecodedGitTCPRequest{}, err
		}
	}

	var mainLine string
	var extraBuf []byte
	if nulIdx := bytes.IndexByte(payload, 0); nulIdx >= 0 {
		mainLine = string(payload[:nulIdx])
		extraBuf = payload[nulIdx+1:]
	} else {
		mainLine = string(payload)
	}
	mainLine = strings.TrimSuffix(mainLine, "\n")

	var matchedSvc Service
	var reqPath string
	for _, candidate := range []Service{ServiceUploadArchive, ServiceUploadPack, ServiceReceivePack} {
		if after, ok := strings.CutPrefix(mainLine, string(candidate)+" "); ok {
			matchedSvc = candidate
			reqPath = after
			break
		}
	}
	if matchedSvc == "" {
		return DecodedGitTCPRequest{}, NewCarrierFailureError("git-daemon", ConversationStream, "request", "", fmt.Sprintf("unknown or malformed daemon service request %q", mainLine), nil)
	}

	out := DecodedGitTCPRequest{
		Service:       matchedSvc,
		RequestedPath: reqPath,
		BytesRead:     int64(wireLen),
	}

	if len(extraBuf) > 0 {
		if extraBuf[0] != 0 {
			out.SawExtendedArgs = true
			attrEnd := bytes.IndexByte(extraBuf, 0)
			if attrEnd < 0 {
				return DecodedGitTCPRequest{}, NewCarrierFailureError("git-daemon", ConversationStream, "request", "", "unterminated extended daemon attribute", nil)
			}
			firstAttr := string(extraBuf[:attrEnd])
			if len(firstAttr) < 5 || !strings.EqualFold(firstAttr[:5], "host=") {
				return DecodedGitTCPRequest{}, NewCarrierFailureError("git-daemon", ConversationStream, "request", "", "unsupported non-host primary daemon attribute", nil)
			}
			h, p, hErr := ParseDaemonHostAttribute(firstAttr[5:])
			if hErr != nil {
				return DecodedGitTCPRequest{}, hErr
			}
			out.SanitizedHost = h
			out.SanitizedPort = p
			extraBuf = extraBuf[attrEnd+1:]
			// Any further primary attribute before the extra NUL separator is invalid!
			if len(extraBuf) > 0 && extraBuf[0] != 0 {
				return DecodedGitTCPRequest{}, NewCarrierFailureError("git-daemon", ConversationStream, "request", "", "unexpected second primary daemon attribute before NUL separator", nil)
			}
		}

		// Skip extra NUL separator and collect NUL-terminated extra parameters.
		if len(extraBuf) > 0 && extraBuf[0] == 0 {
			extraBuf = extraBuf[1:]
			for len(extraBuf) > 0 {
				nulIdx := bytes.IndexByte(extraBuf, 0)
				var param string
				if nulIdx < 0 {
					param = string(extraBuf)
					extraBuf = nil
				} else {
					param = string(extraBuf[:nulIdx])
					extraBuf = extraBuf[nulIdx+1:]
				}
				if param != "" {
					out.ExtraParameters = append(out.ExtraParameters, param)
				}
			}
		}
	}

	return out, nil
}

func readExactDaemonBytes(ctx context.Context, r io.Reader, adapter *deadlineReaderAdapter, abort io.Closer, dst []byte, idle time.Duration) error {
	got := 0
	var gate streamDeadlineGate
	stopWake := gate.installContextReadWake(ctx, r)
	defer stopWake()
	for got < len(dst) {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := readWithStreamDeadlines(r, adapter, &gate, dst[got:], idle, abort, "git-daemon", ConversationStream, "request", "")
		got += n
		if err != nil {
			if ctx.Err() != nil {
				if adapter != nil && abort != nil {
					_ = abort.Close()
					adapter.joinInFlight()
				}
				return ctx.Err()
			}
			if errors.Is(err, io.EOF) {
				return NewCarrierFailureError("git-daemon", ConversationStream, "request", "", "unexpected EOF reading daemon service request", io.ErrUnexpectedEOF)
			}
			return err
		}
	}
	return nil
}

// InterpolateDaemonPath expands `%%`, `%H`, `%CH`, `%IP`, `%P`, and `%D` in
// template, preserving unknown `%x` sequences literally.
func InterpolateDaemonPath(template, sanitizedHost, canonHost, resolvedIP, sanitizedPort, requestedPath string) string {
	var b strings.Builder
	b.Grow(len(template) + len(requestedPath))
	for i := 0; i < len(template); i++ {
		if template[i] != '%' {
			b.WriteByte(template[i])
			continue
		}
		rem := template[i+1:]
		switch {
		case strings.HasPrefix(rem, "%"):
			b.WriteByte('%')
			i++
		case strings.HasPrefix(rem, "CH"):
			b.WriteString(canonHost)
			i += 2
		case strings.HasPrefix(rem, "IP"):
			b.WriteString(resolvedIP)
			i += 2
		case strings.HasPrefix(rem, "H"):
			b.WriteString(sanitizedHost)
			i++
		case strings.HasPrefix(rem, "P"):
			b.WriteString(sanitizedPort)
			i++
		case strings.HasPrefix(rem, "D"):
			b.WriteString(requestedPath)
			i++
		default:
			b.WriteByte('%')
		}
	}
	return b.String()
}

// DaemonAvoidAlias reports whether dir violates daemon path-alias rules (not
// beginning with `/` or `~`, containing doubled `/`, or containing a `.` or
// `..` path component).
func DaemonAvoidAlias(dir string) bool {
	if dir == "" || (dir[0] != '/' && dir[0] != '~') {
		return true
	}
	// Check components separated by '/'.
	if strings.Contains(dir, "//") {
		return true
	}
	slashIdx := strings.IndexByte(dir, '/')
	if dir[0] == '~' {
		firstComp := dir
		if slashIdx >= 0 {
			firstComp = dir[:slashIdx]
		}
		if firstComp == "~." || firstComp == "~.." {
			return true
		}
		if slashIdx < 0 {
			return false
		}
		dir = dir[slashIdx+1:]
	} else {
		dir = dir[1:]
	}
	if dir == "" {
		return false
	}
	for comp := range strings.SplitSeq(dir, "/") {
		if comp == "." || comp == ".." {
			return true
		}
	}
	return false
}

// DaemonServiceRule configures default enablement and per-repository config
// override permission for one daemon service.
type DaemonServiceRule struct {
	Enabled       bool
	AllowOverride bool
}

// DaemonServicePolicy holds per-service daemon rules for `upload-pack`,
// `receive-pack`, and `upload-archive`.
type DaemonServicePolicy struct {
	UploadPack    DaemonServiceRule
	ReceivePack   DaemonServiceRule
	UploadArchive DaemonServiceRule
}

// DefaultDaemonServicePolicy returns native daemon defaults (`upload-pack`
// enabled, `receive-pack` and `upload-archive` disabled, overrides allowed for
// all three).
func DefaultDaemonServicePolicy() DaemonServicePolicy {
	return DaemonServicePolicy{
		UploadPack:    DaemonServiceRule{Enabled: true, AllowOverride: true},
		ReceivePack:   DaemonServiceRule{Enabled: false, AllowOverride: true},
		UploadArchive: DaemonServiceRule{Enabled: false, AllowOverride: true},
	}
}

func ruleForDaemonService(p DaemonServicePolicy, svc Service) (DaemonServiceRule, bool) {
	switch svc {
	case ServiceUploadPack:
		return p.UploadPack, true
	case ServiceReceivePack:
		return p.ReceivePack, true
	case ServiceUploadArchive:
		return p.UploadArchive, true
	default:
		return DaemonServiceRule{}, false
	}
}

// DaemonRepository describes a candidate repository opened by a
// [DaemonRepositoryOpener] during [ServeGitTCP] path resolution.
type DaemonRepository struct {
	ResolvedPath  string
	ExportOK      bool
	ServiceConfig map[Service]bool
	Handler       ServiceHandler
	// Close, when non-nil, is invoked by [ServeGitTCP] when the request ends
	// (including post-lookup refusals) to release repository handles.
	Close func() error
}

// DaemonRepositoryOpener probes a translated candidate path (including
// gitfiles) under host confinement without mutating the process working
// directory.
type DaemonRepositoryOpener interface {
	OpenDaemonRepository(ctx context.Context, candidatePath string) (*DaemonRepository, bool, error)
}

// DaemonRepositoryOpenerFunc adapts a plain function to [DaemonRepositoryOpener].
type DaemonRepositoryOpenerFunc func(ctx context.Context, candidatePath string) (*DaemonRepository, bool, error)

// OpenDaemonRepository invokes f(ctx, candidatePath).
func (f DaemonRepositoryOpenerFunc) OpenDaemonRepository(ctx context.Context, candidatePath string) (*DaemonRepository, bool, error) {
	if ctx == nil {
		panic("transport: nil context.Context in DaemonRepositoryOpenerFunc.OpenDaemonRepository is misuse")
	}
	if f == nil {
		return nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return f(ctx, candidatePath)
}

type activeDaemonSlot struct {
	id       uint64
	peerIP   string
	admitted bool
	cancel   context.CancelFunc
}

// DefaultDaemonMaxConnections is the default active connection cap (32) when
// daemon connection limiting is enabled.
const DefaultDaemonMaxConnections = 32

// DaemonConnectionLimiter tracks active daemon connections across a
// caller-owned cap, treating zero or a negative cap as disabling only the
// daemon connection cap, evicting only an unadmitted newest connection from the
// first duplicated peer-IP group when full, and never cancelling an admitted
// service.
type DaemonConnectionLimiter struct {
	mu      sync.Mutex
	maxConn int
	nextID  uint64
	active  []*activeDaemonSlot
	notify  chan struct{}
}

// NewDaemonConnectionLimiter constructs a [*DaemonConnectionLimiter] with
// maxConnections (use [DefaultDaemonMaxConnections] for the standard 32-slot
// cap; zero or a negative value disables only this daemon connection cap).
func NewDaemonConnectionLimiter(maxConnections int) *DaemonConnectionLimiter {
	return &DaemonConnectionLimiter{
		maxConn: maxConnections,
		notify:  make(chan struct{}),
	}
}

func (l *DaemonConnectionLimiter) acquire(ctx context.Context, peerIP string, maxWait time.Duration) (slot *activeDaemonSlot, connCtx context.Context, release func(), ok bool) {
	connCtx, cancel := context.WithCancel(ctx)
	if l == nil || l.maxConn <= 0 {
		s := &activeDaemonSlot{peerIP: peerIP, cancel: cancel}
		return s, connCtx, cancel, true
	}

	l.mu.Lock()
	if len(l.active) < l.maxConn {
		l.nextID++
		s := &activeDaemonSlot{id: l.nextID, peerIP: peerIP, cancel: cancel}
		l.active = append(l.active, s)
		l.mu.Unlock()
		return s, connCtx, func() { l.releaseSlot(s); cancel() }, true
	}

	// At capacity: find the first duplicated peer-IP group and request cancellation
	// ONLY if its newest connection has NOT yet been admitted to a service!
	counts := make(map[string]int, len(l.active))
	var firstDupIP string
	for _, s := range l.active {
		if s.peerIP == "" {
			continue
		}
		counts[s.peerIP]++
		if counts[s.peerIP] == 2 && firstDupIP == "" {
			firstDupIP = s.peerIP
		}
	}
	if firstDupIP != "" {
		for i := len(l.active) - 1; i >= 0; i-- {
			cand := l.active[i]
			if cand.peerIP == firstDupIP && !cand.admitted {
				cand.cancel()
				break
			}
		}
	}

	wait := min(time.Second, maxWait)
	if wait > 0 {
		deadline := time.Now().Add(wait)
		for len(l.active) >= l.maxConn {
			rem := time.Until(deadline)
			if rem <= 0 {
				break
			}
			ch := l.notify
			l.mu.Unlock()
			timer := time.NewTimer(rem)
			select {
			case <-ch:
			case <-ctx.Done():
			case <-timer.C:
			}
			timer.Stop()
			l.mu.Lock()
			if ctx.Err() != nil {
				l.mu.Unlock()
				cancel()
				return nil, nil, nil, false
			}
		}
	}

	if len(l.active) < l.maxConn {
		l.nextID++
		s := &activeDaemonSlot{id: l.nextID, peerIP: peerIP, cancel: cancel}
		l.active = append(l.active, s)
		l.mu.Unlock()
		return s, connCtx, func() { l.releaseSlot(s); cancel() }, true
	}
	l.mu.Unlock()
	cancel()
	return nil, nil, nil, false
}

func (l *DaemonConnectionLimiter) markAdmitted(s *activeDaemonSlot) {
	if l == nil || s == nil {
		return
	}
	l.mu.Lock()
	s.admitted = true
	l.mu.Unlock()
}

func (l *DaemonConnectionLimiter) releaseSlot(s *activeDaemonSlot) {
	l.mu.Lock()
	if idx := slices.Index(l.active, s); idx >= 0 {
		l.active = slices.Delete(l.active, idx, idx+1)
		close(l.notify)
		l.notify = make(chan struct{})
	}
	l.mu.Unlock()
}

// DaemonUserHomeResolver resolves `~<username>` paths when `AllowUserPath` is
// enabled on [DaemonOptions].
type DaemonUserHomeResolver interface {
	ResolveUserHome(ctx context.Context, username string) (homeDir string, ok bool, err error)
}

// DaemonUserHomeResolverFunc adapts a plain function to [DaemonUserHomeResolver].
type DaemonUserHomeResolverFunc func(ctx context.Context, username string) (string, bool, error)

// ResolveUserHome invokes f(ctx, username), returning ("", false, nil) when f is nil.
func (f DaemonUserHomeResolverFunc) ResolveUserHome(ctx context.Context, username string) (string, bool, error) {
	if ctx == nil {
		panic("transport: nil context.Context in DaemonUserHomeResolverFunc.ResolveUserHome is misuse")
	}
	if f == nil {
		return "", false, nil
	}
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	return f(ctx, username)
}

// DaemonHostnameResolver resolves a sanitized `host=` attribute into a
// canonical hostname and IP string for `%CH`/`%IP` interpolation and access
// hooks.
type DaemonHostnameResolver interface {
	ResolveHostname(ctx context.Context, sanitizedHost string) (canonicalHost, resolvedIP string, err error)
}

// DaemonHostnameResolverFunc adapts a plain function to [DaemonHostnameResolver].
type DaemonHostnameResolverFunc func(ctx context.Context, sanitizedHost string) (string, string, error)

// ResolveHostname invokes f(ctx, sanitizedHost), returning ("", "", nil) when f is nil.
func (f DaemonHostnameResolverFunc) ResolveHostname(ctx context.Context, sanitizedHost string) (string, string, error) {
	if ctx == nil {
		panic("transport: nil context.Context in DaemonHostnameResolverFunc.ResolveHostname is misuse")
	}
	if f == nil {
		return "", "", nil
	}
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	return f(ctx, sanitizedHost)
}

// DaemonHostAuthorizer performs host-level request authorization before
// `git-daemon-export-ok` or per-repository service overrides are consulted.
type DaemonHostAuthorizer interface {
	AuthorizeHostRequest(ctx context.Context, req DecodedGitTCPRequest, resolvedPath string) (allowed bool, reason string, err error)
}

// DaemonHostAuthorizerFunc adapts a plain function to [DaemonHostAuthorizer].
type DaemonHostAuthorizerFunc func(ctx context.Context, req DecodedGitTCPRequest, resolvedPath string) (bool, string, error)

// AuthorizeHostRequest invokes f(ctx, req, resolvedPath), denying when f is nil.
func (f DaemonHostAuthorizerFunc) AuthorizeHostRequest(ctx context.Context, req DecodedGitTCPRequest, resolvedPath string) (bool, string, error) {
	if ctx == nil {
		panic("transport: nil context.Context in DaemonHostAuthorizerFunc.AuthorizeHostRequest is misuse")
	}
	if f == nil {
		return false, "denied by nil DaemonHostAuthorizerFunc", nil
	}
	if err := ctx.Err(); err != nil {
		return false, "", err
	}
	return f(ctx, req, resolvedPath)
}

// DaemonOptions configures [ServeGitTCP] using explicit typed Go options.
type DaemonOptions struct {
	Services            DaemonServicePolicy
	ExportAll           bool
	StrictPaths         bool
	BasePath            string
	BasePathUnavailable bool
	BasePathRelaxed     bool
	InterpolatedPath    string
	AllowUserPath       bool
	UserPathSubdir      string
	AllowedDirectories  []string
	InformativeErrors   bool
	InitTimeout         time.Duration
	Timeout             time.Duration
	PeerAddress         string
	PeerIP              string
	// Limiter enforces a shared connection cap across concurrent [ServeGitTCP]
	// calls when non-nil (construct one via [NewDaemonConnectionLimiter] per
	// listener and reuse it across accepted connections).
	Limiter          *DaemonConnectionLimiter
	Bounds           CarrierBounds
	UserHomeResolver DaemonUserHomeResolver
	HostnameResolver DaemonHostnameResolver
	HostAuthorizer   DaemonHostAuthorizer
	AccessHook       string
	ShellPath        string
	Authorizer       ProgramAuthorizer
	Streamer         ProcessStreamer
	Opener           DaemonRepositoryOpener
	DefaultHandler   ServiceHandler
}

// DefaultDaemonOptions returns [DaemonOptions] initialized with
// [DefaultDaemonServicePolicy] and [DefaultCarrierBounds]. Callers enforcing a
// listener-wide connection cap should assign a shared
// [NewDaemonConnectionLimiter] to [DaemonOptions.Limiter].
func DefaultDaemonOptions() DaemonOptions {
	return DaemonOptions{
		Services: DefaultDaemonServicePolicy(),
		Bounds:   DefaultCarrierBounds(),
	}
}

// DaemonServeRecord summarizes the decoded request, routed path, admission
// checks, and byte counts of a [ServeGitTCP] call.
type DaemonServeRecord struct {
	Request        DecodedGitTCPRequest
	HasRequest     bool
	RoutedPath     string
	PathAdmitted   bool
	ExportAdmitted bool
	ServiceEnabled bool
	HookAdmitted   bool
	RefusalSent    bool
	RefusalPacket  string
	BytesRead      int64
	BytesWritten   int64
}

// ServeGitTCP decodes one `git://` service request, applies daemon connection,
// path, export, service, host-authorization, and access-hook rules, and
// dispatches the admitted repository to its [ServiceHandler] on `(r, w)`.
func ServeGitTCP(
	ctx context.Context,
	r io.Reader,
	w io.Writer,
	opts DaemonOptions,
	events EventSink,
) (rec DaemonServeRecord, retErr error) {
	if ctx == nil {
		panic("transport: nil context.Context in ServeGitTCP is misuse")
	}

	// 1. Preflight local options BEFORE initial cancellation.
	if err := ValidateCarrierBounds(opts.Bounds, "git-daemon", "preflight", ""); err != nil {
		return rec, err
	}
	if opts.InitTimeout < 0 || opts.Timeout < 0 {
		return rec, NewCarrierFailureError("git-daemon", ConversationStream, "preflight", "", "negative daemon timeout", nil)
	}
	if opts.BasePath != "" && (!strings.HasPrefix(opts.BasePath, "/") || opts.BasePathUnavailable) {
		return rec, NewCarrierFailureError("git-daemon", ConversationStream, "preflight", "", "unavailable or non-absolute daemon BasePath", nil)
	}
	if opts.StrictPaths && len(opts.AllowedDirectories) == 0 {
		return rec, NewCarrierFailureError("git-daemon", ConversationStream, "preflight", "", "strict-paths mode requires a non-empty AllowedDirectories list", nil)
	}
	if r == nil || w == nil || opts.Opener == nil {
		return rec, NewCarrierFailureError("git-daemon", ConversationStream, "preflight", "", "nil stream or DaemonRepositoryOpener", nil)
	}
	if fn, ok := opts.Opener.(DaemonRepositoryOpenerFunc); ok && fn == nil {
		return rec, NewCarrierFailureError("git-daemon", ConversationStream, "preflight", "", "nil DaemonRepositoryOpenerFunc", nil)
	}

	svcPolicy := opts.Services

	// 2. Check initial cancellation BEFORE connection admission or reads.
	if err := ctx.Err(); err != nil {
		return rec, err
	}

	// 3. Connection cap admission.
	slot, connCtx, releaseSlot, admittedSlot := opts.Limiter.acquire(ctx, opts.PeerIP, opts.Bounds.IdleTimeout)
	if !admittedSlot {
		if ctx.Err() != nil {
			return rec, ctx.Err()
		}
		cerr := NewCarrierFailureError("git-daemon", ConversationStream, "connections", "", "daemon max-connections capacity reached", nil)
		cerr.Bound = CarrierLimitConnections
		if opts.Limiter != nil {
			cerr.Limit = int64(opts.Limiter.maxConn)
			cerr.Observed = int64(opts.Limiter.maxConn)
		}
		return rec, cerr
	}
	defer releaseSlot()

	bw := newBoundedServerStreamWriter(w, opts.Bounds, "git-daemon", "")
	defer func() {
		bw.closeAndJoinInFlight()
		rec.BytesWritten = bw.BytesWritten()
	}()

	// 4. Initial request timeout (`InitTimeout` if >0, else `Timeout`, alongside
	// independent `Bounds.IdleTimeout`).
	reqIdle := opts.Bounds.IdleTimeout
	daemonReqTimeout := cmp.Or(opts.InitTimeout, opts.Timeout)
	maxReqPkt := int(min(int64(pktline.MaxPacketLength), opts.Bounds.MaxRequestBytes))
	if opts.Bounds.MaxRequestBytes <= 0 {
		cerr := NewCarrierFailureError("git-daemon", ConversationStream, "request", "", "MaxRequestBytes permits zero request bytes", nil)
		cerr.Bound = CarrierLimitRequestBytes
		cerr.Limit = opts.Bounds.MaxRequestBytes
		cerr.Observed = 1
		return rec, cerr
	}

	reqCtx := connCtx
	var cancelReq context.CancelFunc
	if daemonReqTimeout > 0 {
		reqCtx, cancelReq = context.WithTimeout(connCtx, daemonReqTimeout)
	}
	decoded, err := DecodeGitTCPRequest(reqCtx, r, maxReqPkt, reqIdle)
	reqTimedOut := daemonReqTimeout > 0 && reqCtx.Err() != nil && connCtx.Err() == nil
	if cancelReq != nil {
		cancelReq()
	}
	if err != nil {
		if ctx.Err() != nil {
			return rec, ctx.Err()
		}
		if connCtx.Err() != nil {
			cerr := NewCarrierFailureError("git-daemon", ConversationStream, "connections", "", "connection cancelled before admission", connCtx.Err())
			return rec, cerr
		}
		if reqTimedOut {
			cerr := NewCarrierFailureError("git-daemon", ConversationStream, "init-timeout", "", "daemon initial request timeout exceeded", context.DeadlineExceeded)
			cerr.Bound = CarrierLimitIdle
			cerr.IdleBound = daemonReqTimeout
			return rec, cerr
		}
		return rec, err
	}
	rec.Request = decoded
	rec.HasRequest = true
	rec.BytesRead = decoded.BytesRead

	sendRefusal := func(informativeReason string, retErr error) (DaemonServeRecord, error) {
		msg := "access denied or repository not exported"
		if opts.InformativeErrors && informativeReason != "" {
			msg = informativeReason
		}
		wireText := "ERR " + msg + ": " + decoded.RequestedPath
		pkt, pErr := pktline.AppendDataPacket(nil, []byte(wireText))
		if pErr == nil {
			stopCancel := context.AfterFunc(connCtx, func() {
				_ = bw.SetWriteDeadline(time.Now())
			})
			_, wErr := bw.Write(pkt)
			stopCancel()
			_ = bw.SetWriteDeadline(time.Time{})
			if wErr == nil {
				rec.RefusalSent = true
				rec.RefusalPacket = wireText
			} else {
				var cfe *CarrierFailureError
				if errors.As(wErr, &cfe) && cfe.IsBoundExhausted() {
					return rec, wErr
				}
			}
		}
		return rec, retErr
	}

	// 5. Disabled non-overridable service check FIRST — even ahead of
	// empty/aliased path.
	svcRule, okSvc := ruleForDaemonService(svcPolicy, decoded.Service)
	if !okSvc || (!svcRule.Enabled && !svcRule.AllowOverride) {
		return sendRefusal("service not enabled", NewCarrierFailureError("git-daemon", ConversationStream, "service", decoded.RequestedPath, fmt.Sprintf("service %s not enabled", decoded.Service.ShortName()), nil))
	}

	// 6. Alias / dot-component / path translation & repository lookup.
	if DaemonAvoidAlias(decoded.RequestedPath) {
		return sendRefusal("no such repository", NewCarrierFailureError("git-daemon", ConversationStream, "path", decoded.RequestedPath, "invalid or aliased requested daemon path", nil))
	}

	var canonHost, resolvedIP string
	resolveHostOnce := sync.OnceFunc(func() {
		if decoded.SanitizedHost != "" && opts.HostnameResolver != nil {
			if fn, ok := opts.HostnameResolver.(DaemonHostnameResolverFunc); !ok || fn != nil {
				ch, ip, hErr := opts.HostnameResolver.ResolveHostname(connCtx, decoded.SanitizedHost)
				if hErr == nil {
					canonHost = SanitizeDaemonClient(ch, false)
					resolvedIP = ip
					if canonHost == "" && resolvedIP != "" {
						canonHost = SanitizeDaemonClient(resolvedIP, false)
					}
				}
			}
		}
	})

	translated, okTrans, transErr := translateDaemonPath(connCtx, decoded, opts, resolveHostOnce, &canonHost, &resolvedIP)
	if transErr != nil {
		return rec, transErr
	}
	if !okTrans {
		return sendRefusal("no such repository", NewCarrierFailureError("git-daemon", ConversationStream, "path", decoded.RequestedPath, "requested daemon path disallowed", nil))
	}

	repo, selectedSpelling, repoErr := lookupDaemonRepository(connCtx, translated, opts)
	if repoErr != nil {
		return rec, repoErr
	}
	if repo == nil && opts.BasePath != "" && opts.BasePathRelaxed && translated != decoded.RequestedPath {
		repo, selectedSpelling, repoErr = lookupDaemonRepository(connCtx, decoded.RequestedPath, opts)
		if repoErr != nil {
			return rec, repoErr
		}
	}
	if repo != nil && repo.Close != nil {
		defer func(opened *DaemonRepository) {
			if cErr := opened.Close(); cErr != nil && retErr == nil {
				retErr = cErr
			}
		}(repo)
	}
	if repo == nil || !daemonAllowlistAdmits(selectedSpelling, opts.AllowedDirectories, opts.StrictPaths) {
		return sendRefusal("no such repository", NewCarrierFailureError("git-daemon", ConversationStream, "path", decoded.RequestedPath, "repository not found or not in directory allowlist", nil))
	}
	rec.RoutedPath = cmp.Or(repo.ResolvedPath, selectedSpelling)
	rec.PathAdmitted = true

	// 7. Host authorization check.
	if opts.HostAuthorizer != nil {
		allowed, denyReason, authErr := opts.HostAuthorizer.AuthorizeHostRequest(connCtx, decoded, rec.RoutedPath)
		if authErr != nil {
			if ctx.Err() != nil {
				return rec, ctx.Err()
			}
			return rec, authErr
		}
		if !allowed {
			return sendRefusal(denyReason, &RequestDeniedError{
				Service: decoded.Service,
				Path:    rec.RoutedPath,
				Reason:  cmp.Or(denyReason, "denied by host authorization"),
			})
		}
	}

	// 8. Export check (`git-daemon-export-ok` unless `ExportAll`).
	if !opts.ExportAll && !repo.ExportOK {
		return sendRefusal("repository not exported", NewCarrierFailureError("git-daemon", ConversationStream, "export", rec.RoutedPath, "repository not exported", nil))
	}
	rec.ExportAdmitted = true

	// 9. Per-repository config override & final service enablement check.
	enabled := svcRule.Enabled
	if svcRule.AllowOverride && repo.ServiceConfig != nil {
		if cfgVal, hasCfg := repo.ServiceConfig[decoded.Service]; hasCfg {
			enabled = cfgVal
		}
	}
	if !enabled {
		return sendRefusal("service not enabled", NewCarrierFailureError("git-daemon", ConversationStream, "service", rec.RoutedPath, fmt.Sprintf("service %s disabled for repository", decoded.Service.ShortName()), nil))
	}
	rec.ServiceEnabled = true

	// 10. Access-hook program check.
	if opts.AccessHook != "" {
		resolveHostOnce()
		shell := cmp.Or(opts.ShellPath, "/bin/sh")
		hookCmd := opts.AccessHook + ` "$@"`
		hookArgs := []string{
			"-c",
			hookCmd,
			opts.AccessHook,
			decoded.Service.ShortName(),
			rec.RoutedPath,
			decoded.SanitizedHost,
			canonHost,
			resolvedIP,
			decoded.SanitizedPort,
		}
		procReq := ProcessRequest{
			Program:    shell,
			Args:       hookArgs,
			WorkingDir: rec.RoutedPath,
			Role:       "daemon-access-hook",
			UseShell:   true,
		}
		proc, pErr := startAuthorizedProcess(connCtx, procReq, opts.Authorizer, opts.Streamer, "git-daemon", rec.RoutedPath)
		if pErr != nil {
			if ctx.Err() != nil {
				return rec, ctx.Err()
			}
			if connCtx.Err() != nil {
				return rec, NewCarrierFailureError("git-daemon", ConversationStream, "connections", rec.RoutedPath, "connection cancelled before admission", connCtx.Err())
			}
			if errors.Is(pErr, ErrProgramRefused) {
				return rec, pErr
			}
			return sendRefusal("service rejected", &RequestDeniedError{
				Service: decoded.Service,
				Path:    rec.RoutedPath,
				Reason:  "service rejected",
				Cause:   pErr,
			})
		}
		_ = proc.Stdin().Close()
		outBytes, outErr := readBoundedDaemonBytes(connCtx, proc.Stdout(), proc, opts.Bounds.MaxResponseBytes, opts.Bounds.IdleTimeout)
		code, waitErr, hookTimedOut := waitProcessBounded(connCtx, proc, opts.Bounds.IdleTimeout)
		_ = proc.Close()
		if hookTimedOut && outErr == nil {
			cerr := NewCarrierFailureError("git-daemon", ConversationStream, "hook-wait", rec.RoutedPath, "access-hook wait idle timeout exceeded", nil)
			cerr.Bound = CarrierLimitIdle
			cerr.IdleBound = opts.Bounds.IdleTimeout
			outErr = cerr
		}
		if outErr != nil || waitErr != nil || code != 0 {
			if ctx.Err() != nil {
				return rec, ctx.Err()
			}
			if connCtx.Err() != nil {
				return rec, NewCarrierFailureError("git-daemon", ConversationStream, "connections", rec.RoutedPath, "connection cancelled before admission", connCtx.Err())
			}
			var cfe *CarrierFailureError
			if errors.As(outErr, &cfe) && cfe.IsBoundExhausted() {
				return rec, outErr
			}
			hookLine := strings.TrimLeft(string(outBytes), " \t\r\n")
			if nl := strings.IndexByte(hookLine, '\n'); nl >= 0 {
				hookLine = hookLine[:nl]
			}
			hookLine = strings.TrimSuffix(hookLine, "\r")
			if hookLine == "" {
				hookLine = "service rejected"
			}
			return sendRefusal(hookLine, &RequestDeniedError{
				Service: decoded.Service,
				Path:    rec.RoutedPath,
				Reason:  hookLine,
				Cause:   cmp.Or(outErr, waitErr),
			})
		}
	}
	rec.HookAdmitted = true

	// Mark connection admitted so DaemonConnectionLimiter NEVER cancels it to make
	// room!
	opts.Limiter.markAdmitted(slot)

	handler := cmp.Or(repo.Handler, opts.DefaultHandler)
	if handler == nil {
		return rec, NewCarrierFailureError("git-daemon", ConversationStream, "serve", rec.RoutedPath, "no ServiceHandler configured for admitted repository", nil)
	}
	if fn, ok := handler.(ServiceHandlerFunc); ok && fn == nil {
		return rec, NewCarrierFailureError("git-daemon", ConversationStream, "serve", rec.RoutedPath, "nil ServiceHandlerFunc", nil)
	}

	resolveHostOnce()
	// DaemonOptions.Timeout applies only to initial request decoding (when
	// InitTimeout == 0) and as upload-pack's per-demand/inactivity ServingTimeout,
	// never as a wall-clock connection limit aborting active upload-pack,
	// receive-pack, or upload-archive streams.
	var servingTimeout time.Duration
	if decoded.Service == ServiceUploadPack {
		servingTimeout = opts.Timeout
	}

	ver := SelectServerVersion(decoded.Service, decoded.ExtraParameters)
	remBounds := opts.Bounds
	remBounds.MaxRequestBytes = max(0, opts.Bounds.MaxRequestBytes-decoded.BytesRead)
	br := newBoundedServerStreamReader(r, remBounds, "git-daemon", rec.RoutedPath)
	defer br.closeAndJoinInFlight()
	bw.dest = rec.RoutedPath
	serveErr := handler.ServeGitService(connCtx, ServiceServerRequest{
		Service:         decoded.Service,
		Kind:            ConversationStream,
		RepositoryPath:  rec.RoutedPath,
		Version:         ver,
		ExtraParameters: decoded.ExtraParameters,
		PeerAddress:     opts.PeerAddress,
		RequestedHost:   decoded.SanitizedHost,
		CanonicalHost:   canonHost,
		ResolvedIP:      resolvedIP,
		RequestedPort:   decoded.SanitizedPort,
		ServingTimeout:  servingTimeout,
	}, &ServiceStreams{
		Reader: br,
		Writer: bw,
		Events: events,
	})
	rec.BytesRead += br.BytesRead()
	if serveErr != nil {
		if ctx.Err() != nil {
			return rec, ctx.Err()
		}
		var cfe *CarrierFailureError
		if errors.As(serveErr, &cfe) && cfe.Phase == "serve-timeout" && cfe.Carrier == "server" {
			cerr := NewCarrierFailureError("git-daemon", ConversationStream, "serve-timeout", rec.RoutedPath, "daemon upload-pack serving timeout exceeded", cfe.Cause)
			cerr.Bound = CarrierLimitIdle
			cerr.IdleBound = cfe.IdleBound
			return rec, cerr
		}
		return rec, serveErr
	}
	return rec, nil
}

func readBoundedDaemonBytes(ctx context.Context, r io.Reader, abort io.Closer, maxBytes int64, idle time.Duration) ([]byte, error) {
	wrapped, adapter := wrapStreamReaderNoAutoClose(r)
	var gate streamDeadlineGate
	stopWake := gate.installContextReadWake(ctx, wrapped)
	defer func() {
		stopWake()
		if adapter != nil && ctx.Err() != nil && abort != nil {
			_ = abort.Close()
			adapter.joinInFlight()
		}
	}()
	var buf bytes.Buffer
	var scratch [4096]byte
	for {
		if err := ctx.Err(); err != nil {
			return buf.Bytes(), err
		}
		n, err := readWithStreamDeadlines(wrapped, adapter, &gate, scratch[:], idle, abort, "git-daemon", ConversationStream, "hook-stdout", "")
		if n > 0 {
			if int64(buf.Len()+n) > maxBytes {
				if abort != nil {
					_ = abort.Close()
					adapter.joinInFlight()
				}
				cerr := NewCarrierFailureError("git-daemon", ConversationStream, "hook-stdout", "", "hook stdout exceeded MaxResponseBytes", nil)
				cerr.Bound = CarrierLimitResponseBytes
				cerr.Limit = maxBytes
				cerr.Observed = int64(buf.Len() + n)
				return nil, cerr
			}
			buf.Write(scratch[:n])
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return buf.Bytes(), nil
			}
			return buf.Bytes(), err
		}
	}
}

func translateDaemonPath(
	ctx context.Context,
	decoded DecodedGitTCPRequest,
	opts DaemonOptions,
	resolveHostOnce func(),
	canonHost *string,
	resolvedIP *string,
) (string, bool, error) {
	dir := decoded.RequestedPath
	if strings.HasPrefix(dir, "~") {
		if opts.StrictPaths || !opts.AllowUserPath || opts.UserHomeResolver == nil {
			return "", false, nil
		}
		if fn, ok := opts.UserHomeResolver.(DaemonUserHomeResolverFunc); ok && fn == nil {
			return "", false, nil
		}
		rest := dir[1:]
		user := rest
		tail := ""
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			user = rest[:slash]
			tail = rest[slash:]
		}
		home, ok, err := opts.UserHomeResolver.ResolveUserHome(ctx, user)
		if err != nil {
			return "", false, err
		}
		if !ok || home == "" || !strings.HasPrefix(home, "/") {
			return "", false, nil
		}
		home = strings.TrimRight(home, "/")
		if opts.UserPathSubdir != "" {
			sub := strings.Trim(opts.UserPathSubdir, "/")
			return home + "/" + sub + tail, true, nil
		}
		return home + tail, true, nil
	}

	if opts.InterpolatedPath != "" && decoded.SawExtendedArgs {
		if !strings.HasPrefix(dir, "/") {
			return "", false, nil
		}
		resolveHostOnce()
		out := InterpolateDaemonPath(opts.InterpolatedPath, decoded.SanitizedHost, *canonHost, *resolvedIP, decoded.SanitizedPort, dir)
		if DaemonAvoidAlias(out) {
			return "", false, nil
		}
		return out, true, nil
	}

	if opts.BasePath != "" {
		if !strings.HasPrefix(dir, "/") {
			return "", false, nil
		}
		base := strings.TrimRight(opts.BasePath, "/")
		return base + dir, true, nil
	}

	return dir, true, nil
}

func lookupDaemonRepository(ctx context.Context, dir string, opts DaemonOptions) (*DaemonRepository, string, error) {
	if opts.StrictPaths {
		repo, ok, err := opts.Opener.OpenDaemonRepository(ctx, dir)
		if err != nil || !ok {
			if repo != nil && repo.Close != nil {
				_ = repo.Close()
			}
			return nil, "", err
		}
		return repo, dir, nil
	}
	trimmed := strings.TrimRight(dir, "/")
	if trimmed == "" {
		trimmed = "/"
	}
	// Native suffix probing order: `/.git`, empty, `.git/.git`, `.git`.
	var candidates []string
	if trimmed == "/" {
		candidates = []string{"/.git", "/"}
	} else {
		candidates = []string{
			trimmed + "/.git",
			trimmed,
			trimmed + ".git/.git",
			trimmed + ".git",
		}
	}
	for _, cand := range candidates {
		repo, ok, err := opts.Opener.OpenDaemonRepository(ctx, cand)
		if err != nil {
			if repo != nil && repo.Close != nil {
				_ = repo.Close()
			}
			return nil, "", err
		}
		if ok && repo != nil {
			return repo, cand, nil
		}
		if repo != nil && repo.Close != nil {
			_ = repo.Close()
		}
	}
	return nil, "", nil
}

func daemonAllowlistAdmits(selectedSpelling string, allowlist []string, strict bool) bool {
	if len(allowlist) == 0 {
		return !strict
	}
	for _, okDir := range allowlist {
		if okDir == "" {
			continue
		}
		if selectedSpelling == okDir {
			return true
		}
		if !strict {
			prefix := strings.TrimRight(okDir, "/") + "/"
			if strings.HasPrefix(selectedSpelling, prefix) {
				return true
			}
		}
	}
	return false
}
