package filterproto

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
)

// Conn represents a bidirectional byte stream to a long-running filter process
// (such as subprocess stdio pipes or an in-memory [pktline.MemoryPipe]).
type Conn interface {
	Reader() io.Reader
	Writer() io.Writer
	Close() error
}

type streamConn struct {
	r       io.Reader
	w       io.Writer
	closeFn func() error
	once    sync.Once
	err     error
}

// NewStreamConn wraps r, w, and an optional closeFn as a [Conn] whose Close
// method invokes closeFn at most once.
func NewStreamConn(r io.Reader, w io.Writer, closeFn func() error) Conn {
	return &streamConn{
		r:       r,
		w:       w,
		closeFn: closeFn,
	}
}

func (c *streamConn) Reader() io.Reader { return c.r }
func (c *streamConn) Writer() io.Writer { return c.w }
func (c *streamConn) Close() error {
	c.once.Do(func() {
		if c.closeFn != nil {
			c.err = c.closeFn()
		}
	})
	return c.err
}

// Dialer opens a fresh bidirectional [Conn] to a long-running filter server
// whenever the client needs to start or restart the process.
type Dialer interface {
	DialFilter(ctx context.Context) (Conn, error)
}

// DialerFunc adapts an ordinary function to [Dialer].
type DialerFunc func(ctx context.Context) (Conn, error)

// DialFilter invokes f(ctx) after validating ctx and f.
func (f DialerFunc) DialFilter(ctx context.Context) (Conn, error) {
	if ctx == nil {
		panic("filterproto: nil context.Context in DialerFunc.DialFilter is misuse")
	}
	if f == nil {
		return nil, &InvalidOptionsError{
			Field:  "Dialer",
			Reason: "nil DialerFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx)
}

// CheckoutMetadata holds optional outbound checkout context sent alongside a
// filter request.
type CheckoutMetadata struct {
	Ref     reference.Name
	Treeish object.ID
	Blob    object.ID
}

// Request describes one clean or smudge conversion invocation on a [Client].
type Request struct {
	Direction Direction
	Pathname  string
	Metadata  CheckoutMetadata
	CanDelay  bool
}

// ClientOptions configures a long-running filter protocol [Client].
//
// In accordance with plain-value option semantics, the zero value offers zero
// capabilities; use [DefaultClientOptions] to offer [AllCapabilities].
type ClientOptions struct {
	Driver       string
	Capabilities Capability
}

// DefaultClientOptions returns [ClientOptions] offering [AllCapabilities]
// ("clean", "smudge", and "delay").
func DefaultClientOptions() ClientOptions {
	return ClientOptions{
		Capabilities: AllCapabilities,
	}
}

type delayedEntry struct {
	path      string
	meta      CheckoutMetadata
	doneOnce  sync.Once
	ready     chan struct{}
	data      []byte
	err       error
	abandoned bool
}

func newDelayedEntry(path string, meta CheckoutMetadata) *delayedEntry {
	return &delayedEntry{
		path:  path,
		meta:  meta,
		ready: make(chan struct{}),
	}
}

func (e *delayedEntry) complete(data []byte, err error) {
	e.doneOnce.Do(func() {
		e.data = data
		e.err = err
		close(e.ready)
	})
}

func (e *delayedEntry) isReady() bool {
	select {
	case <-e.ready:
		return true
	default:
		return false
	}
}

type clientConn struct {
	raw               Conn
	r                 *pktline.Reader
	w                 *pktline.Writer
	negotiatedCaps    Capability
	activeCaps        Capability
	abortedCaps       Capability
	pending           map[string]*delayedEntry
	needFinalListPoll bool
	closeOnce         sync.Once
	closeErr          error
}

func (cc *clientConn) closeRaw() error {
	cc.closeOnce.Do(func() {
		if cc.raw != nil {
			cc.closeErr = cc.raw.Close()
		}
	})
	return cc.closeErr
}

// Client manages a stateful version 2 long-running content filter connection,
// including lazy startup, broken-process restart, per-direction abort
// disabling, and concurrent delayed-smudge multiplexing and routing.
type Client struct {
	dialer      Dialer
	closeUnused func() error
	opts        ClientOptions

	// Lock order: wireMu ALWAYS precedes stateMu. Never acquire wireMu while
	// holding stateMu.
	wireMu          sync.Mutex
	stateMu         sync.Mutex
	conn            *clientConn
	pendingBatchErr error
	closed          bool
}

// NewClient constructs a [Client] using dialer to establish and, after broken
// protocol exchanges, re-establish filter connections.
func NewClient(dialer Dialer, opts ClientOptions) (*Client, error) {
	if dialer == nil {
		return nil, &InvalidOptionsError{Field: "Dialer", Reason: "nil Dialer"}
	}
	if fn, ok := dialer.(DialerFunc); ok && fn == nil {
		return nil, &InvalidOptionsError{Field: "Dialer", Reason: "nil DialerFunc"}
	}
	if !opts.Capabilities.Valid() {
		return nil, &InvalidOptionsError{
			Field:  "Capabilities",
			Value:  opts.Capabilities.String(),
			Reason: "unknown capability bits",
		}
	}
	return &Client{
		dialer: dialer,
		opts:   opts,
	}, nil
}

// NewClientConn constructs a [Client] over an already-opened single-use [Conn].
// If conn is later discarded due to a broken process or protocol error, later
// invocations fail with [FailureProcessBroken] rather than redialing.
func NewClientConn(conn Conn, opts ClientOptions) (*Client, error) {
	if conn == nil {
		return nil, &InvalidOptionsError{Field: "Conn", Reason: "nil Conn"}
	}
	if conn.Reader() == nil || conn.Writer() == nil {
		return nil, &InvalidOptionsError{Field: "Conn", Reason: "Conn has nil Reader or Writer"}
	}
	if !opts.Capabilities.Valid() {
		return nil, &InvalidOptionsError{
			Field:  "Capabilities",
			Value:  opts.Capabilities.String(),
			Reason: "unknown capability bits",
		}
	}
	var closeOnce sync.Once
	var closeErr error
	closeConnOnce := func() error {
		closeOnce.Do(func() {
			closeErr = conn.Close()
		})
		return closeErr
	}
	wrappedConn := NewStreamConn(conn.Reader(), conn.Writer(), closeConnOnce)

	var dialOnce sync.Once
	dialer := DialerFunc(func(_ context.Context) (Conn, error) {
		var out Conn
		dialOnce.Do(func() {
			out = wrappedConn
		})
		if out != nil {
			return out, nil
		}
		return nil, &FilterError{
			Driver: opts.Driver,
			Reason: FailureProcessBroken,
			Detail: "single-use filter connection was closed",
		}
	})
	return &Client{
		dialer:      dialer,
		closeUnused: closeConnOnce,
		opts:        opts,
	}, nil
}

func validateRequest(req Request, src io.Reader) error {
	if !req.Direction.Valid() {
		return &InvalidOptionsError{
			Field:  "Direction",
			Value:  req.Direction.String(),
			Reason: "direction must be clean or smudge",
		}
	}
	if req.Pathname == "" {
		return &InvalidOptionsError{
			Field:  "Pathname",
			Reason: "pathname must not be empty",
		}
	}
	if strings.ContainsAny(req.Pathname, "\x00\n") {
		return &InvalidOptionsError{
			Field:  "Pathname",
			Value:  req.Pathname,
			Reason: "pathname must not contain NUL or LF",
		}
	}
	if len("pathname=")+len(req.Pathname)+1 > pktline.MaxPayloadLength {
		return &InvalidOptionsError{
			Field:  "Pathname",
			Reason: "pathname exceeds maximum pkt-line payload length",
		}
	}
	if !req.Metadata.Ref.IsZero() {
		refStr := req.Metadata.Ref.String()
		if _, err := reference.NewName(refStr); err != nil {
			return &InvalidOptionsError{
				Field:  "Metadata.Ref",
				Value:  refStr,
				Reason: "ref must not contain NUL, LF, or CR",
			}
		}
		if len("ref=")+len(refStr)+1 > pktline.MaxPayloadLength {
			return &InvalidOptionsError{
				Field:  "Metadata.Ref",
				Reason: "ref exceeds maximum pkt-line payload length",
			}
		}
	}
	if src == nil {
		return &InvalidOptionsError{
			Field:  "src",
			Reason: "nil source io.Reader",
		}
	}
	return nil
}

func isUnexpectedAvailablePathErr(err error) bool {
	var ferr *FilterError
	return errors.As(err, &ferr) && ferr.Reason == FailureUnexpectedAvailablePath
}

func (c *Client) recordBatchErrLocked(err error) {
	if err != nil && c.pendingBatchErr == nil {
		c.pendingBatchErr = err
	}
}

func (c *Client) ensureConnLocked(ctx context.Context, path string, dir Direction) (*clientConn, error) {
	c.stateMu.Lock()
	if c.closed {
		c.stateMu.Unlock()
		return nil, &FilterError{
			Driver:    c.opts.Driver,
			Path:      path,
			Direction: dir,
			Reason:    FailureProcessBroken,
			Detail:    "filter client is closed",
		}
	}
	if c.conn != nil {
		cc := c.conn
		c.stateMu.Unlock()
		return cc, nil
	}
	c.stateMu.Unlock()

	rawConn, err := c.dialer.DialFilter(ctx)
	if err != nil {
		var ferr *FilterError
		if errors.As(err, &ferr) {
			out := *ferr
			if out.Driver == "" {
				out.Driver = c.opts.Driver
			}
			if out.Path == "" {
				out.Path = path
			}
			if !out.Direction.Valid() && dir.Valid() {
				out.Direction = dir
			}
			out.Cause = sanitizeFilterCause(out.Cause)
			return nil, &out
		}
		return nil, err
	}
	if rawConn == nil || rawConn.Reader() == nil || rawConn.Writer() == nil {
		if rawConn != nil {
			_ = rawConn.Close()
		}
		return nil, &FilterError{
			Driver:    c.opts.Driver,
			Path:      path,
			Direction: dir,
			Reason:    FailureProcessBroken,
			Detail:    "Dialer returned Conn with nil Reader or Writer",
		}
	}

	pktR := pktline.NewReader(rawConn.Reader())
	pktW := pktline.NewWriter(rawConn.Writer())
	negCaps, err := HandshakeClient(ctx, pktR, pktW, c.opts.Driver, c.opts.Capabilities)
	if err != nil {
		_ = rawConn.Close()
		return nil, classifyWireError(c.opts.Driver, path, dir, FailureHandshake, err)
	}

	cc := &clientConn{
		raw:            rawConn,
		r:              pktR,
		w:              pktW,
		negotiatedCaps: negCaps,
		activeCaps:     negCaps,
		pending:        make(map[string]*delayedEntry),
	}

	c.stateMu.Lock()
	if c.closed {
		c.stateMu.Unlock()
		_ = cc.closeRaw()
		return nil, &FilterError{
			Driver:    c.opts.Driver,
			Path:      path,
			Direction: dir,
			Reason:    FailureProcessBroken,
			Detail:    "filter client is closed",
		}
	}
	c.conn = cc
	c.closeUnused = nil
	c.pendingBatchErr = nil
	c.stateMu.Unlock()
	return cc, nil
}

func (c *Client) discardConnOnWireFailure(cc *clientConn, cause error) {
	if cc == nil {
		return
	}
	c.stateMu.Lock()
	if c.conn == cc {
		c.conn = nil
	}
	cc.needFinalListPoll = false
	if len(cc.pending) > 0 {
		keys := make([]string, 0, len(cc.pending))
		for k := range cc.pending {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, p := range keys {
			ent := cc.pending[p]
			delete(cc.pending, p)
			pErr := c.pendingFailureFromCause(p, cause)
			ent.complete(nil, pErr)
			c.recordBatchErrLocked(pErr)
		}
	}
	c.stateMu.Unlock()
	_ = cc.closeRaw()
}

func (c *Client) pendingFailureFromCause(path string, cause error) error {
	reason := FailureProcessBroken
	status := ""
	detail := "filter connection closed while delayed conversion was pending"
	var preservedCause error
	var ferr *FilterError
	if errors.As(cause, &ferr) {
		if ferr.Reason != FailureUnknown {
			reason = ferr.Reason
		}
		status = ferr.Status
		if ferr.Detail != "" {
			detail = ferr.Detail
		}
		preservedCause = sanitizeFilterCause(ferr.Cause)
	}
	return &FilterError{
		Driver:    c.opts.Driver,
		Path:      path,
		Direction: DirectionSmudge,
		Reason:    reason,
		Status:    status,
		Detail:    detail,
		Cause:     preservedCause,
	}
}

func (c *Client) disableCapabilityOnAbort(cc *clientConn, dir Direction, triggerPath string) {
	capBit := dir.Capability()
	if capBit == 0 {
		return
	}
	c.stateMu.Lock()
	cc.activeCaps &^= capBit
	cc.abortedCaps |= capBit
	if dir == DirectionSmudge {
		cc.needFinalListPoll = false
		keys := make([]string, 0, len(cc.pending))
		for k := range cc.pending {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, p := range keys {
			ent := cc.pending[p]
			delete(cc.pending, p)
			aErr := &FilterError{
				Driver:    c.opts.Driver,
				Path:      p,
				Direction: DirectionSmudge,
				Reason:    FailureStatusAbort,
				Status:    "abort",
				Detail:    fmt.Sprintf("smudge capability aborted while %q was pending (triggered by %q)", p, triggerPath),
			}
			ent.complete(nil, aErr)
			c.recordBatchErrLocked(aErr)
		}
	}
	c.stateMu.Unlock()
}

func writeRequestHeader(ctx context.Context, w *pktline.Writer, dir Direction, path string, meta CheckoutMetadata, canDelay bool) error {
	if _, err := w.WriteText(ctx, "command="+dir.String()); err != nil {
		return err
	}
	if _, err := w.WriteText(ctx, "pathname="+path); err != nil {
		return err
	}
	if !meta.Ref.IsZero() {
		if _, err := w.WriteText(ctx, "ref="+meta.Ref.String()); err != nil {
			return err
		}
	}
	if !meta.Treeish.IsAbsent() {
		if _, err := w.WriteText(ctx, "treeish="+meta.Treeish.String()); err != nil {
			return err
		}
	}
	if !meta.Blob.IsAbsent() {
		if _, err := w.WriteText(ctx, "blob="+meta.Blob.String()); err != nil {
			return err
		}
	}
	if canDelay {
		if _, err := w.WriteText(ctx, "can-delay=1"); err != nil {
			return err
		}
	}
	return w.WriteFlush(ctx)
}

// Capabilities ensures an active handshaked connection (starting the filter via
// [Dialer] if needed) and returns its currently active [Capability] mask.
func (c *Client) Capabilities(ctx context.Context) (Capability, error) {
	if ctx == nil {
		panic("filterproto: nil context.Context in Client.Capabilities is misuse")
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	c.wireMu.Lock()
	defer c.wireMu.Unlock()

	cc, err := c.ensureConnLocked(ctx, "", 0)
	if err != nil {
		return 0, err
	}
	c.stateMu.Lock()
	caps := cc.activeCaps
	c.stateMu.Unlock()
	return caps, nil
}

// PendingPaths returns a sorted snapshot of pathnames currently awaiting
// delayed smudge completion on the active filter connection.
func (c *Client) PendingPaths() []string {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if c.conn == nil || len(c.conn.pending) == 0 {
		return nil
	}
	out := make([]string, 0, len(c.conn.pending))
	for p := range c.conn.pending {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

// Start submits req and streams src to the filter process, returning the
// converted output stream and whether the server deferred delivery via
// status=delayed.
func (c *Client) Start(ctx context.Context, req Request, src io.Reader) (io.ReadCloser, bool, error) {
	if ctx == nil {
		panic("filterproto: nil context.Context in Client.Start is misuse")
	}
	if err := validateRequest(req, src); err != nil {
		return nil, false, err
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}

	// Fast check before acquiring wireMu so duplicate pending paths fail
	// immediately even while another immediate stream is reading from the wire.
	c.stateMu.Lock()
	if c.closed {
		c.stateMu.Unlock()
		return nil, false, &FilterError{
			Driver:    c.opts.Driver,
			Path:      req.Pathname,
			Direction: req.Direction,
			Reason:    FailureProcessBroken,
			Detail:    "filter client is closed",
		}
	}
	if c.conn != nil && c.conn.pending[req.Pathname] != nil {
		c.stateMu.Unlock()
		return nil, false, &FilterError{
			Driver:    c.opts.Driver,
			Path:      req.Pathname,
			Direction: req.Direction,
			Reason:    FailureDuplicatePendingPath,
			Detail:    "path already pending delayed conversion",
		}
	}
	c.stateMu.Unlock()

	c.wireMu.Lock()
	unlockWire := true
	defer func() {
		if unlockWire {
			c.wireMu.Unlock()
		}
	}()

	if err := ctx.Err(); err != nil {
		return nil, false, err
	}

	// Re-check duplicate pending after acquiring wireMu before any wire traffic,
	// and clear any stale batch error from a completed earlier batch when no
	// paths remain pending on the connection (unless an unexpected available path
	// is still awaiting DrainDelayed on the live connection).
	c.stateMu.Lock()
	if c.conn != nil && c.conn.pending[req.Pathname] != nil {
		c.stateMu.Unlock()
		return nil, false, &FilterError{
			Driver:    c.opts.Driver,
			Path:      req.Pathname,
			Direction: req.Direction,
			Reason:    FailureDuplicatePendingPath,
			Detail:    "path already pending delayed conversion",
		}
	}
	if c.conn == nil || len(c.conn.pending) == 0 {
		if c.conn == nil || !isUnexpectedAvailablePathErr(c.pendingBatchErr) {
			c.pendingBatchErr = nil
		}
	}
	c.stateMu.Unlock()

	cc, err := c.ensureConnLocked(ctx, req.Pathname, req.Direction)
	if err != nil {
		return nil, false, err
	}

	wantCap := req.Direction.Capability()
	c.stateMu.Lock()
	activeCaps := cc.activeCaps
	wasAborted := cc.abortedCaps.Has(wantCap)
	c.stateMu.Unlock()

	if !activeCaps.Has(wantCap) {
		return nil, false, &DirectionAbsentError{
			Driver:    c.opts.Driver,
			Path:      req.Pathname,
			Direction: req.Direction,
			Aborted:   wasAborted,
		}
	}

	canDelaySent := req.Direction == DirectionSmudge && req.CanDelay && activeCaps.Has(CapDelay)
	if err := writeRequestHeader(ctx, cc.w, req.Direction, req.Pathname, req.Metadata, canDelaySent); err != nil {
		wErr := classifyWireError(c.opts.Driver, req.Pathname, req.Direction, FailureProcessBroken, err)
		c.discardConnOnWireFailure(cc, wErr)
		return nil, false, wErr
	}

	buf := make([]byte, pktline.MaxPayloadLength)
	for {
		if err := ctx.Err(); err != nil {
			c.discardConnOnWireFailure(cc, err)
			return nil, false, err
		}
		nr, rerr := src.Read(buf)
		if nr > 0 {
			if _, werr := cc.w.WriteData(ctx, buf[:nr]); werr != nil {
				wErr := classifyWireError(c.opts.Driver, req.Pathname, req.Direction, FailureProcessBroken, werr)
				c.discardConnOnWireFailure(cc, wErr)
				return nil, false, wErr
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			// Preserve input source stream failure verbatim while discarding the
			// half-written wire request.
			c.discardConnOnWireFailure(cc, &FilterError{
				Driver:    c.opts.Driver,
				Path:      req.Pathname,
				Direction: req.Direction,
				Reason:    FailureProcessBroken,
				Detail:    "filter connection discarded after input stream failure",
			})
			return nil, false, rerr
		}
	}

	if err := cc.w.WriteFlush(ctx); err != nil {
		wErr := classifyWireError(c.opts.Driver, req.Pathname, req.Direction, FailureProcessBroken, err)
		c.discardConnOnWireFailure(cc, wErr)
		return nil, false, wErr
	}

	initStatus, err := ReadStatusList(ctx, cc.r, c.opts.Driver, req.Pathname, req.Direction, "")
	if err != nil {
		c.discardConnOnWireFailure(cc, err)
		return nil, false, err
	}

	switch {
	case canDelaySent && initStatus == "delayed":
		ent := newDelayedEntry(req.Pathname, req.Metadata)
		c.stateMu.Lock()
		cc.pending[req.Pathname] = ent
		cc.needFinalListPoll = true
		c.stateMu.Unlock()
		return &delayedResponseStream{
			client: c,
			conn:   cc,
			ctx:    ctx,
			entry:  ent,
		}, true, nil

	case initStatus == "success":
		unlockWire = false
		return &immediateResponseStream{
			client: c,
			conn:   cc,
			ctx:    ctx,
			path:   req.Pathname,
			dir:    req.Direction,
		}, false, nil

	case initStatus == "error":
		return nil, false, &FilterError{
			Driver:    c.opts.Driver,
			Path:      req.Pathname,
			Direction: req.Direction,
			Reason:    FailureStatusError,
			Status:    "error",
			Detail:    "filter reported status=error",
		}

	case initStatus == "abort":
		c.disableCapabilityOnAbort(cc, req.Direction, req.Pathname)
		return nil, false, &FilterError{
			Driver:    c.opts.Driver,
			Path:      req.Pathname,
			Direction: req.Direction,
			Reason:    FailureStatusAbort,
			Status:    "abort",
			Detail:    "filter reported status=abort",
		}

	default:
		ferr := &FilterError{
			Driver:    c.opts.Driver,
			Path:      req.Pathname,
			Direction: req.Direction,
			Reason:    FailureProtocol,
			Status:    initStatus,
			Detail:    fmt.Sprintf("unexpected initial filter status %q", initStatus),
		}
		c.discardConnOnWireFailure(cc, ferr)
		return nil, false, ferr
	}
}

// Convert executes req against src and returns the resulting content stream,
// transparently handling both immediate and delayed responses.
func (c *Client) Convert(ctx context.Context, req Request, src io.Reader) (io.ReadCloser, error) {
	stream, _, err := c.Start(ctx, req, src)
	if err != nil {
		return nil, err
	}
	return stream, nil
}

// DrainDelayed polls list_available_blobs and retrieves any remaining pending
// delayed smudge conversions on the active connection until availability
// polling finishes cleanly or fails.
func (c *Client) DrainDelayed(ctx context.Context) error {
	if ctx == nil {
		panic("filterproto: nil context.Context in Client.DrainDelayed is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	c.wireMu.Lock()
	defer c.wireMu.Unlock()

	for {
		c.stateMu.Lock()
		if c.closed {
			c.stateMu.Unlock()
			return &FilterError{
				Driver:    c.opts.Driver,
				Direction: DirectionSmudge,
				Reason:    FailureProcessBroken,
				Detail:    "filter client is closed",
			}
		}
		cc := c.conn
		needMore := cc != nil && (len(cc.pending) > 0 || cc.needFinalListPoll)
		if !needMore {
			err := c.pendingBatchErr
			c.pendingBatchErr = nil
			c.stateMu.Unlock()
			return err
		}
		c.stateMu.Unlock()

		if err := ctx.Err(); err != nil {
			return err
		}
		if pErr := c.pollAvailableBatchLocked(ctx, cc); pErr != nil {
			if errors.Is(pErr, context.Canceled) || errors.Is(pErr, context.DeadlineExceeded) {
				return pErr
			}
		}
	}
}

func (c *Client) pollAvailableBatchLocked(ctx context.Context, cc *clientConn) error {
	c.stateMu.Lock()
	if c.closed {
		c.stateMu.Unlock()
		return &FilterError{
			Driver:    c.opts.Driver,
			Direction: DirectionSmudge,
			Reason:    FailureProcessBroken,
			Detail:    "filter client is closed",
		}
	}
	if c.conn != cc {
		c.stateMu.Unlock()
		return &FilterError{
			Driver:    c.opts.Driver,
			Direction: DirectionSmudge,
			Reason:    FailureProcessBroken,
			Detail:    "filter connection was reset",
		}
	}
	if len(cc.pending) == 0 && !cc.needFinalListPoll {
		c.stateMu.Unlock()
		return nil
	}
	c.stateMu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}

	if _, err := cc.w.WriteText(ctx, "command=list_available_blobs"); err != nil {
		wErr := classifyWireError(c.opts.Driver, "", DirectionSmudge, FailureProcessBroken, err)
		c.discardConnOnWireFailure(cc, wErr)
		return wErr
	}
	if err := cc.w.WriteFlush(ctx); err != nil {
		wErr := classifyWireError(c.opts.Driver, "", DirectionSmudge, FailureProcessBroken, err)
		c.discardConnOnWireFailure(cc, wErr)
		return wErr
	}

	var availPaths []string
	seenAvail := make(map[string]struct{})
	for {
		pkt, err := cc.r.ReadPacket(ctx)
		if err != nil {
			wErr := classifyWireError(c.opts.Driver, "", DirectionSmudge, FailureProcessBroken, err)
			c.discardConnOnWireFailure(cc, wErr)
			return wErr
		}
		if pkt.Kind == pktline.KindFlush {
			break
		}
		if pkt.IsControl() {
			ferr := &FilterError{
				Driver:    c.opts.Driver,
				Direction: DirectionSmudge,
				Reason:    FailureProtocol,
				Detail:    fmt.Sprintf("unexpected %s packet in list_available_blobs response", pkt.Kind),
			}
			c.discardConnOnWireFailure(cc, ferr)
			return ferr
		}
		line, _ := pkt.Text()
		if p, ok := strings.CutPrefix(line, "pathname="); ok {
			if _, dup := seenAvail[p]; !dup {
				seenAvail[p] = struct{}{}
				availPaths = append(availPaths, p)
			}
		}
	}

	listStatus, err := ReadStatusList(ctx, cc.r, c.opts.Driver, "", DirectionSmudge, "")
	if err != nil {
		c.discardConnOnWireFailure(cc, err)
		return err
	}

	switch listStatus {
	case "abort":
		ferr := &FilterError{
			Driver:    c.opts.Driver,
			Direction: DirectionSmudge,
			Reason:    FailureStatusAbort,
			Status:    "abort",
			Detail:    "list_available_blobs reported status=abort",
		}
		c.discardConnOnWireFailure(cc, ferr)
		c.stateMu.Lock()
		c.recordBatchErrLocked(ferr)
		c.stateMu.Unlock()
		return ferr

	case "error":
		var firstErr error
		c.stateMu.Lock()
		cc.needFinalListPoll = false
		keys := make([]string, 0, len(cc.pending))
		for k := range cc.pending {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, p := range keys {
			ent := cc.pending[p]
			delete(cc.pending, p)
			pErr := &FilterError{
				Driver:    c.opts.Driver,
				Path:      p,
				Direction: DirectionSmudge,
				Reason:    FailureStatusError,
				Status:    "error",
				Detail:    "list_available_blobs reported status=error",
			}
			ent.complete(nil, pErr)
			if firstErr == nil {
				firstErr = pErr
			}
		}
		if firstErr == nil {
			firstErr = &FilterError{
				Driver:    c.opts.Driver,
				Direction: DirectionSmudge,
				Reason:    FailureStatusError,
				Status:    "error",
				Detail:    "list_available_blobs reported status=error",
			}
		}
		c.recordBatchErrLocked(firstErr)
		c.stateMu.Unlock()
		return firstErr

	case "success":
		if len(availPaths) == 0 {
			var firstErr error
			c.stateMu.Lock()
			cc.needFinalListPoll = false
			if len(cc.pending) > 0 {
				keys := make([]string, 0, len(cc.pending))
				for k := range cc.pending {
					keys = append(keys, k)
				}
				slices.Sort(keys)
				for _, p := range keys {
					ent := cc.pending[p]
					delete(cc.pending, p)
					pErr := &FilterError{
						Driver:    c.opts.Driver,
						Path:      p,
						Direction: DirectionSmudge,
						Reason:    FailureDelayedIncomplete,
						Detail:    "empty available blob list while paths remain pending",
					}
					ent.complete(nil, pErr)
					if firstErr == nil {
						firstErr = pErr
					}
				}
				c.recordBatchErrLocked(firstErr)
			}
			c.stateMu.Unlock()
			return firstErr
		}

		type batchItem struct {
			path  string
			entry *delayedEntry
		}
		items := make([]batchItem, 0, len(availPaths))
		stopPollingAfterBatch := false
		var firstBatchErr error

		c.stateMu.Lock()
		for _, ap := range availPaths {
			if ent, ok := cc.pending[ap]; ok {
				delete(cc.pending, ap)
				items = append(items, batchItem{path: ap, entry: ent})
				continue
			}
			uErr := &FilterError{
				Driver:    c.opts.Driver,
				Path:      ap,
				Direction: DirectionSmudge,
				Reason:    FailureUnexpectedAvailablePath,
				Detail:    "was not delayed earlier",
			}
			if firstBatchErr == nil {
				firstBatchErr = uErr
			}
			c.recordBatchErrLocked(uErr)
			stopPollingAfterBatch = true
			cc.needFinalListPoll = false
			items = append(items, batchItem{path: ap, entry: nil})
		}
		c.stateMu.Unlock()

		for idx, item := range items {
			if item.entry == nil {
				continue
			}
			abortedOrBroken, rErr := c.retrieveDelayedBlobLocked(ctx, cc, item.entry)
			if rErr != nil && firstBatchErr == nil {
				firstBatchErr = rErr
			}
			if abortedOrBroken {
				pFail := c.pendingFailureFromCause(item.path, rErr)
				c.stateMu.Lock()
				c.recordBatchErrLocked(pFail)
				c.stateMu.Unlock()
				for _, rem := range items[idx+1:] {
					if rem.entry != nil {
						rem.entry.complete(nil, c.pendingFailureFromCause(rem.path, rErr))
					}
				}
				return firstBatchErr
			}
		}

		if stopPollingAfterBatch {
			c.stateMu.Lock()
			cc.needFinalListPoll = false
			keys := make([]string, 0, len(cc.pending))
			for k := range cc.pending {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			for _, p := range keys {
				ent := cc.pending[p]
				delete(cc.pending, p)
				pErr := &FilterError{
					Driver:    c.opts.Driver,
					Path:      p,
					Direction: DirectionSmudge,
					Reason:    FailureDelayedIncomplete,
					Detail:    "delayed conversion incomplete after unexpected available path",
				}
				ent.complete(nil, pErr)
			}
			c.stateMu.Unlock()
		}
		return firstBatchErr

	default:
		ferr := &FilterError{
			Driver:    c.opts.Driver,
			Direction: DirectionSmudge,
			Reason:    FailureProtocol,
			Status:    listStatus,
			Detail:    fmt.Sprintf("unexpected list_available_blobs status %q", listStatus),
		}
		c.discardConnOnWireFailure(cc, ferr)
		c.stateMu.Lock()
		c.recordBatchErrLocked(ferr)
		c.stateMu.Unlock()
		return ferr
	}
}

func (c *Client) retrieveDelayedBlobLocked(ctx context.Context, cc *clientConn, ent *delayedEntry) (abortedOrBroken bool, err error) {
	if err := writeRequestHeader(ctx, cc.w, DirectionSmudge, ent.path, ent.meta, false); err != nil {
		wErr := classifyWireError(c.opts.Driver, ent.path, DirectionSmudge, FailureProcessBroken, err)
		ent.complete(nil, c.pendingFailureFromCause(ent.path, wErr))
		c.discardConnOnWireFailure(cc, wErr)
		return true, wErr
	}
	// Empty content section terminated by flush.
	if err := cc.w.WriteFlush(ctx); err != nil {
		wErr := classifyWireError(c.opts.Driver, ent.path, DirectionSmudge, FailureProcessBroken, err)
		ent.complete(nil, c.pendingFailureFromCause(ent.path, wErr))
		c.discardConnOnWireFailure(cc, wErr)
		return true, wErr
	}

	initStatus, err := ReadStatusList(ctx, cc.r, c.opts.Driver, ent.path, DirectionSmudge, "")
	if err != nil {
		ent.complete(nil, c.pendingFailureFromCause(ent.path, err))
		c.discardConnOnWireFailure(cc, err)
		return true, err
	}

	switch initStatus {
	case "error":
		ferr := &FilterError{
			Driver:    c.opts.Driver,
			Path:      ent.path,
			Direction: DirectionSmudge,
			Reason:    FailureStatusError,
			Status:    "error",
			Detail:    "delayed smudge retrieval reported status=error",
		}
		ent.complete(nil, ferr)
		c.stateMu.Lock()
		c.recordBatchErrLocked(ferr)
		c.stateMu.Unlock()
		return false, ferr

	case "abort":
		ferr := &FilterError{
			Driver:    c.opts.Driver,
			Path:      ent.path,
			Direction: DirectionSmudge,
			Reason:    FailureStatusAbort,
			Status:    "abort",
			Detail:    "delayed smudge retrieval reported status=abort",
		}
		ent.complete(nil, ferr)
		c.disableCapabilityOnAbort(cc, DirectionSmudge, ent.path)
		c.stateMu.Lock()
		c.recordBatchErrLocked(ferr)
		c.stateMu.Unlock()
		return true, ferr

	case "success":
		c.stateMu.Lock()
		abandoned := ent.abandoned
		c.stateMu.Unlock()

		var out []byte
		if !abandoned {
			out = []byte{}
		}
		for {
			pkt, rErr := cc.r.ReadPacket(ctx)
			if rErr != nil {
				wErr := classifyWireError(c.opts.Driver, ent.path, DirectionSmudge, FailureProcessBroken, rErr)
				ent.complete(out, c.pendingFailureFromCause(ent.path, wErr))
				c.discardConnOnWireFailure(cc, wErr)
				return true, wErr
			}
			if pkt.Kind == pktline.KindFlush {
				break
			}
			if pkt.IsControl() {
				ferr := &FilterError{
					Driver:    c.opts.Driver,
					Path:      ent.path,
					Direction: DirectionSmudge,
					Reason:    FailureProtocol,
					Detail:    fmt.Sprintf("unexpected %s packet in delayed smudge content", pkt.Kind),
				}
				ent.complete(out, ferr)
				c.discardConnOnWireFailure(cc, ferr)
				return true, ferr
			}
			if !abandoned && len(pkt.Payload) > 0 {
				out = append(out, pkt.Payload...)
			}
		}

		finalStatus, fErr := ReadStatusList(ctx, cc.r, c.opts.Driver, ent.path, DirectionSmudge, "success")
		if fErr != nil {
			ent.complete(out, c.pendingFailureFromCause(ent.path, fErr))
			c.discardConnOnWireFailure(cc, fErr)
			return true, fErr
		}

		switch finalStatus {
		case "success":
			ent.complete(out, nil)
			return false, nil
		case "error":
			ferr := &FilterError{
				Driver:    c.opts.Driver,
				Path:      ent.path,
				Direction: DirectionSmudge,
				Reason:    FailureStatusError,
				Status:    "error",
				Detail:    "delayed smudge retrieval reported final status=error",
			}
			ent.complete(out, ferr)
			c.stateMu.Lock()
			c.recordBatchErrLocked(ferr)
			c.stateMu.Unlock()
			return false, ferr
		case "abort":
			ferr := &FilterError{
				Driver:    c.opts.Driver,
				Path:      ent.path,
				Direction: DirectionSmudge,
				Reason:    FailureStatusAbort,
				Status:    "abort",
				Detail:    "delayed smudge retrieval reported final status=abort",
			}
			ent.complete(out, ferr)
			c.disableCapabilityOnAbort(cc, DirectionSmudge, ent.path)
			c.stateMu.Lock()
			c.recordBatchErrLocked(ferr)
			c.stateMu.Unlock()
			return true, ferr
		default:
			ferr := &FilterError{
				Driver:    c.opts.Driver,
				Path:      ent.path,
				Direction: DirectionSmudge,
				Reason:    FailureProtocol,
				Status:    finalStatus,
				Detail:    fmt.Sprintf("unexpected final status %q in delayed smudge retrieval", finalStatus),
			}
			ent.complete(out, ferr)
			c.discardConnOnWireFailure(cc, ferr)
			return true, ferr
		}

	default:
		ferr := &FilterError{
			Driver:    c.opts.Driver,
			Path:      ent.path,
			Direction: DirectionSmudge,
			Reason:    FailureProtocol,
			Status:    initStatus,
			Detail:    fmt.Sprintf("unexpected initial status %q in delayed smudge retrieval", initStatus),
		}
		ent.complete(nil, ferr)
		c.discardConnOnWireFailure(cc, ferr)
		return true, ferr
	}
}

// Close closes the active filter connection (if any) and prevents future
// invocations on c.
func (c *Client) Close() error {
	c.stateMu.Lock()
	c.closed = true
	cc := c.conn
	c.conn = nil
	closeUnused := c.closeUnused
	c.closeUnused = nil
	if cc != nil {
		cc.needFinalListPoll = false
		keys := make([]string, 0, len(cc.pending))
		for k := range cc.pending {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, p := range keys {
			ent := cc.pending[p]
			delete(cc.pending, p)
			ent.complete(nil, &FilterError{
				Driver:    c.opts.Driver,
				Path:      p,
				Direction: DirectionSmudge,
				Reason:    FailureProcessBroken,
				Detail:    "filter client closed while delayed conversion was pending",
			})
		}
	}
	c.stateMu.Unlock()

	if cc != nil {
		return cc.closeRaw()
	}
	if closeUnused != nil {
		return closeUnused()
	}
	return nil
}

type immediateResponseStream struct {
	client     *Client
	conn       *clientConn
	ctx        context.Context
	path       string
	dir        Direction
	mu         sync.Mutex
	pending    []byte
	done       bool
	closed     bool
	termErr    error
	unlockOnce sync.Once
}

func (s *immediateResponseStream) finishLocked(termErr error) {
	if !s.done {
		s.done = true
		s.termErr = termErr
	}
	s.unlockOnce.Do(func() {
		s.client.wireMu.Unlock()
	})
}

func (s *immediateResponseStream) Read(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return 0, io.ErrClosedPipe
	}
	if len(s.pending) > 0 {
		if len(p) == 0 {
			return 0, nil
		}
		n := copy(p, s.pending)
		s.pending = s.pending[n:]
		return n, nil
	}
	if s.done {
		return 0, s.termErr
	}
	if err := s.ctx.Err(); err != nil {
		s.client.discardConnOnWireFailure(s.conn, err)
		s.finishLocked(err)
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}

	for len(s.pending) == 0 {
		pkt, err := s.conn.r.ReadPacket(s.ctx)
		if err != nil {
			wErr := classifyWireError(s.client.opts.Driver, s.path, s.dir, FailureProcessBroken, err)
			s.client.discardConnOnWireFailure(s.conn, wErr)
			s.finishLocked(wErr)
			return 0, wErr
		}
		if pkt.Kind == pktline.KindFlush {
			finalStatus, fErr := ReadStatusList(s.ctx, s.conn.r, s.client.opts.Driver, s.path, s.dir, "success")
			if fErr != nil {
				s.client.discardConnOnWireFailure(s.conn, fErr)
				s.finishLocked(fErr)
				return 0, fErr
			}
			switch finalStatus {
			case "success":
				s.finishLocked(io.EOF)
				return 0, io.EOF
			case "error":
				ferr := &FilterError{
					Driver:    s.client.opts.Driver,
					Path:      s.path,
					Direction: s.dir,
					Reason:    FailureStatusError,
					Status:    "error",
					Detail:    "filter reported final status=error",
				}
				s.finishLocked(ferr)
				return 0, ferr
			case "abort":
				s.client.disableCapabilityOnAbort(s.conn, s.dir, s.path)
				ferr := &FilterError{
					Driver:    s.client.opts.Driver,
					Path:      s.path,
					Direction: s.dir,
					Reason:    FailureStatusAbort,
					Status:    "abort",
					Detail:    "filter reported final status=abort",
				}
				s.finishLocked(ferr)
				return 0, ferr
			default:
				ferr := &FilterError{
					Driver:    s.client.opts.Driver,
					Path:      s.path,
					Direction: s.dir,
					Reason:    FailureProtocol,
					Status:    finalStatus,
					Detail:    fmt.Sprintf("unexpected final filter status %q", finalStatus),
				}
				s.client.discardConnOnWireFailure(s.conn, ferr)
				s.finishLocked(ferr)
				return 0, ferr
			}
		}
		if pkt.IsControl() {
			ferr := &FilterError{
				Driver:    s.client.opts.Driver,
				Path:      s.path,
				Direction: s.dir,
				Reason:    FailureProtocol,
				Detail:    fmt.Sprintf("unexpected %s packet in filter content stream", pkt.Kind),
			}
			s.client.discardConnOnWireFailure(s.conn, ferr)
			s.finishLocked(ferr)
			return 0, ferr
		}
		if len(pkt.Payload) == 0 {
			continue
		}
		s.pending = pkt.Payload
	}

	n := copy(p, s.pending)
	s.pending = s.pending[n:]
	return n, nil
}

func (s *immediateResponseStream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return nil
	}
	s.closed = true
	s.pending = nil
	if !s.done {
		// Discard the connection so an unread content/final-status suffix is never
		// misinterpreted as the response to a subsequent request.
		s.client.discardConnOnWireFailure(s.conn, &FilterError{
			Driver:    s.client.opts.Driver,
			Path:      s.path,
			Direction: s.dir,
			Reason:    FailureProcessBroken,
			Detail:    "filter connection closed due to early stream release",
		})
		s.finishLocked(io.ErrClosedPipe)
	}
	return nil
}

type delayedResponseStream struct {
	client *Client
	conn   *clientConn
	ctx    context.Context
	entry  *delayedEntry
	mu     sync.Mutex
	offset int
	closed bool
}

func (s *delayedResponseStream) Read(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return 0, io.ErrClosedPipe
	}
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}

	for !s.entry.isReady() {
		s.client.wireMu.Lock()
		if err := s.ctx.Err(); err != nil {
			s.client.wireMu.Unlock()
			return 0, err
		}
		if s.entry.isReady() {
			s.client.wireMu.Unlock()
			break
		}
		pErr := s.client.pollAvailableBatchLocked(s.ctx, s.conn)
		s.client.wireMu.Unlock()
		if err := s.ctx.Err(); err != nil {
			return 0, err
		}
		if s.entry.isReady() {
			break
		}
		s.client.stateMu.Lock()
		canPoll := !s.client.closed &&
			s.client.conn == s.conn &&
			(len(s.conn.pending) > 0 || s.conn.needFinalListPoll)
		s.client.stateMu.Unlock()
		if canPoll {
			continue
		}
		if pErr != nil {
			return 0, pErr
		}
		return 0, &FilterError{
			Driver:    s.client.opts.Driver,
			Path:      s.entry.path,
			Direction: DirectionSmudge,
			Reason:    FailureProcessBroken,
			Detail:    "delayed conversion ended without completing path",
		}
	}

	if s.offset < len(s.entry.data) {
		if len(p) == 0 {
			return 0, nil
		}
		n := copy(p, s.entry.data[s.offset:])
		s.offset += n
		return n, nil
	}
	if s.entry.err != nil {
		return 0, s.entry.err
	}
	return 0, io.EOF
}

func (s *delayedResponseStream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return nil
	}
	s.closed = true
	s.client.stateMu.Lock()
	s.entry.abandoned = true
	s.client.stateMu.Unlock()
	return nil
}
