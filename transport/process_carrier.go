package transport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// ProcessRequest describes an external subprocess invocation (such as program
// SSH, a Git TCP proxy command, `ext::`, or a daemon access hook) requested by
// a carrier or server adapter without importing os/exec in Tier 1.
type ProcessRequest struct {
	Program    string
	Args       []string
	Env        []string
	WorkingDir string
	Role       string
	UseShell   bool
}

// RunningProcess represents an active streaming subprocess whose method set
// matches [github.com/greatliontech/git-go/host.RunningProgram] for
// zero-boilerplate caller composition.
type RunningProcess interface {
	Stdin() io.WriteCloser
	Stdout() io.ReadCloser
	Stderr() []byte
	Wait() (exitCode int, err error)
	Close() error
}

// ProgramAuthorizer decides whether an external [ProcessRequest] is permitted
// to execute.
type ProgramAuthorizer interface {
	AuthorizeProgram(ctx context.Context, req ProcessRequest) (bool, error)
}

// ProgramAuthorizerFunc adapts a plain function to [ProgramAuthorizer]. A nil
// function denies all subprocess execution.
type ProgramAuthorizerFunc func(ctx context.Context, req ProcessRequest) (bool, error)

// AuthorizeProgram invokes f(ctx, req), returning (false, nil) when f is nil.
func (f ProgramAuthorizerFunc) AuthorizeProgram(ctx context.Context, req ProcessRequest) (bool, error) {
	if ctx == nil {
		panic("transport: nil context.Context in ProgramAuthorizerFunc.AuthorizeProgram is misuse")
	}
	if f == nil {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return f(ctx, req)
}

// ProcessStreamer starts an authorized [ProcessRequest] with streaming pipes.
type ProcessStreamer interface {
	StartProcess(ctx context.Context, req ProcessRequest) (RunningProcess, error)
}

// ProcessStreamerFunc adapts a plain function to [ProcessStreamer].
type ProcessStreamerFunc func(ctx context.Context, req ProcessRequest) (RunningProcess, error)

// StartProcess invokes f(ctx, req), failing with [*ProgramRefusedError] when f is nil.
func (f ProcessStreamerFunc) StartProcess(ctx context.Context, req ProcessRequest) (RunningProcess, error) {
	if ctx == nil {
		panic("transport: nil context.Context in ProcessStreamerFunc.StartProcess is misuse")
	}
	if f == nil {
		return nil, &ProgramRefusedError{
			Program: req.Program,
			Role:    req.Role,
			Args:    slices.Clone(req.Args),
			Reason:  "nil ProcessStreamerFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, req)
}

func authorizeAndStartProcess(
	ctx context.Context,
	req ProcessRequest,
	auth ProgramAuthorizer,
	streamer ProcessStreamer,
) (proc RunningProcess, startFailed bool, err error) {
	if auth == nil {
		return nil, false, &ProgramRefusedError{
			Program: req.Program,
			Role:    req.Role,
			Args:    slices.Clone(req.Args),
			Reason:  "no ProgramAuthorizer configured",
		}
	}
	if fn, ok := auth.(ProgramAuthorizerFunc); ok && fn == nil {
		return nil, false, &ProgramRefusedError{
			Program: req.Program,
			Role:    req.Role,
			Args:    slices.Clone(req.Args),
			Reason:  "nil ProgramAuthorizerFunc",
		}
	}
	allowed, err := auth.AuthorizeProgram(ctx, req)
	if err != nil {
		if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return nil, false, ctx.Err()
		}
		if errors.Is(err, ErrProgramRefused) {
			return nil, false, err
		}
		return nil, false, &ProgramRefusedError{
			Program: req.Program,
			Role:    req.Role,
			Args:    slices.Clone(req.Args),
			Reason:  err.Error(),
			Cause:   err,
		}
	}
	if !allowed {
		return nil, false, &ProgramRefusedError{
			Program: req.Program,
			Role:    req.Role,
			Args:    slices.Clone(req.Args),
			Reason:  "program execution denied by policy",
		}
	}
	if streamer == nil {
		return nil, false, &ProgramRefusedError{
			Program: req.Program,
			Role:    req.Role,
			Args:    slices.Clone(req.Args),
			Reason:  "no ProcessStreamer configured",
		}
	}
	if fn, ok := streamer.(ProcessStreamerFunc); ok && fn == nil {
		return nil, false, &ProgramRefusedError{
			Program: req.Program,
			Role:    req.Role,
			Args:    slices.Clone(req.Args),
			Reason:  "nil ProcessStreamerFunc",
		}
	}
	proc, err = streamer.StartProcess(ctx, req)
	if err != nil {
		if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return nil, false, ctx.Err()
		}
		if errors.Is(err, ErrProgramRefused) {
			return nil, false, err
		}
		return nil, true, err
	}
	return proc, false, nil
}

func startAuthorizedProcess(
	ctx context.Context,
	req ProcessRequest,
	auth ProgramAuthorizer,
	streamer ProcessStreamer,
	carrierName string,
	rawDest string,
) (RunningProcess, error) {
	proc, startFailed, err := authorizeAndStartProcess(ctx, req, auth, streamer)
	if err != nil {
		if startFailed {
			return nil, NewCarrierFailureError(carrierName, ConversationStream, "start-process", rawDest, fmt.Sprintf("failed to start %s", req.Program), err)
		}
		return nil, err
	}
	return proc, nil
}

// processStreamConversation wraps a RunningProcess as a ConversationStream that
// enforces CarrierBounds.IdleTimeout, forwards child stderr to EventSink as
// EventProgramMessage, and surfaces nonzero process exits as
// CarrierFailureError.
type processStreamConversation struct {
	meta         CarrierMetadata
	rawDest      string
	proc         RunningProcess
	stdout       io.Reader
	readAdapter  *deadlineReaderAdapter
	stdin        io.Writer
	writeAdapter *deadlineWriterAdapter
	bounds       CarrierBounds
	events       EventSink
	stderrSent   int
	mu           sync.Mutex
	prefetched   []byte
	bytesRead    int64
	bytesWritten int64
	readGate     streamDeadlineGate
	writeGate    streamDeadlineGate
	closed       bool
	waitOnce     sync.Once
	waitCode     int
	waitErr      error
	closeOnce    sync.Once
	closeResult  error
}

func newProcessStreamConversation(
	carrierName string,
	service Service,
	rawDest string,
	proc RunningProcess,
	bounds CarrierBounds,
	events EventSink,
) Conversation {
	stdout, rAdapter := wrapPersistentStreamReaderNoAutoClose(proc.Stdout())
	stdin, wAdapter := wrapPersistentStreamWriterNoAutoClose(proc.Stdin())
	return &processStreamConversation{
		meta: CarrierMetadata{
			Carrier:     carrierName,
			Destination: urlpolicy.RedactURL(rawDest),
			Kind:        ConversationStream,
			Service:     service,
		},
		rawDest:      rawDest,
		proc:         proc,
		stdout:       stdout,
		readAdapter:  rAdapter,
		stdin:        stdin,
		writeAdapter: wAdapter,
		bounds:       bounds,
		events:       events,
	}
}

func (c *processStreamConversation) waitProcess() (int, error) {
	c.waitOnce.Do(func() {
		c.waitCode, c.waitErr = c.proc.Wait()
	})
	return c.waitCode, c.waitErr
}

func (c *processStreamConversation) flushStderrEvents() {
	raw := c.proc.Stderr()
	c.mu.Lock()
	if len(raw) <= c.stderrSent {
		c.mu.Unlock()
		return
	}
	delta := slices.Clone(raw[c.stderrSent:])
	c.stderrSent = len(raw)
	c.mu.Unlock()

	emitEvent(c.events, Event{
		Kind:    EventProgramMessage,
		Service: c.meta.Service,
		Carrier: c.meta.Carrier,
		Phase:   "stderr",
		Message: delta,
	})
}

func (c *processStreamConversation) Kind() ConversationKind    { return ConversationStream }
func (c *processStreamConversation) Metadata() CarrierMetadata { return c.meta }
func (c *processStreamConversation) Advertisement() io.Reader  { return c }
func (c *processStreamConversation) Reader() io.Reader         { return c }
func (c *processStreamConversation) Writer() io.Writer         { return c }

func (c *processStreamConversation) SetReadDeadline(t time.Time) error {
	rds, _ := c.stdout.(pktline.ReadDeadlineSetter)
	return c.readGate.setReadDeadline(rds, t)
}

func (c *processStreamConversation) SetWriteDeadline(t time.Time) error {
	wds, _ := c.stdin.(pktline.WriteDeadlineSetter)
	return c.writeGate.setWriteDeadline(wds, t)
}

func (c *processStreamConversation) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c.mu.Lock()
	if len(c.prefetched) > 0 {
		n := copy(p, c.prefetched)
		c.prefetched = c.prefetched[n:]
		c.bytesRead += int64(n)
		total := c.bytesRead
		c.mu.Unlock()
		if total > c.bounds.MaxResponseBytes {
			_ = c.Close()
			cerr := NewCarrierFailureError(c.meta.Carrier, ConversationStream, "read", c.rawDest, "subprocess response exceeded MaxResponseBytes", nil)
			cerr.Bound = CarrierLimitResponseBytes
			cerr.Limit = c.bounds.MaxResponseBytes
			cerr.Observed = total
			return 0, cerr
		}
		c.flushStderrEvents()
		return n, nil
	}
	rem := c.bounds.MaxResponseBytes - c.bytesRead
	c.mu.Unlock()

	maxRead := len(p)
	if rem <= 0 {
		maxRead = 1
	} else if int64(maxRead) > rem+1 {
		maxRead = int(rem + 1)
	}

	n, err := readWithStreamDeadlines(c.stdout, c.readAdapter, &c.readGate, p[:maxRead], c.bounds.IdleTimeout, c.proc, c.meta.Carrier, ConversationStream, "read", c.rawDest)
	if n > 0 {
		c.mu.Lock()
		c.bytesRead += int64(n)
		total := c.bytesRead
		c.mu.Unlock()
		if total > c.bounds.MaxResponseBytes {
			_ = c.Close()
			cerr := NewCarrierFailureError(c.meta.Carrier, ConversationStream, "read", c.rawDest, "subprocess response exceeded MaxResponseBytes", nil)
			cerr.Bound = CarrierLimitResponseBytes
			cerr.Limit = c.bounds.MaxResponseBytes
			cerr.Observed = total
			return 0, cerr
		}
	}
	c.flushStderrEvents()
	if errors.Is(err, io.EOF) {
		_ = c.proc.Stdin().Close()
		code, waitErr := c.waitProcess()
		c.flushStderrEvents()
		if waitErr != nil || code != 0 {
			cerr := NewCarrierFailureError(c.meta.Carrier, ConversationStream, "wait", c.rawDest, "subprocess exited unsuccessfully", waitErr)
			cerr.ExitCode = code
			cerr.HasExitCode = true
			return n, cerr
		}
		return n, io.EOF
	}
	return n, err
}

func (c *processStreamConversation) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c.mu.Lock()
	nextTotal := c.bytesWritten + int64(len(p))
	c.mu.Unlock()

	if nextTotal > c.bounds.MaxRequestBytes {
		cerr := NewCarrierFailureError(c.meta.Carrier, ConversationStream, "write", c.rawDest, "subprocess request exceeded MaxRequestBytes", nil)
		cerr.Bound = CarrierLimitRequestBytes
		cerr.Limit = c.bounds.MaxRequestBytes
		cerr.Observed = nextTotal
		return 0, cerr
	}

	n, err := writeWithStreamDeadlines(c.stdin, c.writeAdapter, &c.writeGate, p, c.bounds.IdleTimeout, c.proc, c.meta.Carrier, ConversationStream, "write", c.rawDest)
	if n > 0 {
		c.mu.Lock()
		c.bytesWritten += int64(n)
		c.mu.Unlock()
	}
	c.flushStderrEvents()
	return n, err
}

func (c *processStreamConversation) CloseWrite() error {
	return c.proc.Stdin().Close()
}

func (c *processStreamConversation) Round(ctx context.Context, _ RoundRequest) (io.ReadCloser, error) {
	if ctx == nil {
		panic("transport: nil context.Context in Conversation.Round is misuse")
	}
	return nil, NewCarrierFailureError(c.meta.Carrier, ConversationStream, "round", c.rawDest, "stateless Round is not supported on a stream conversation", nil)
}

func (c *processStreamConversation) Close() error {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
		rds, _ := c.stdout.(pktline.ReadDeadlineSetter)
		c.readGate.wakeReadNow(rds)
		wds, _ := c.stdin.(pktline.WriteDeadlineSetter)
		c.writeGate.wakeWriteNow(wds)
		_ = c.proc.Stdin().Close()
		_ = c.proc.Close()
		c.readAdapter.joinInFlight()
		c.writeAdapter.joinInFlight()
		code, waitErr := c.waitProcess()
		c.flushStderrEvents()
		if waitErr != nil || code != 0 {
			cerr := NewCarrierFailureError(c.meta.Carrier, ConversationStream, "close", c.rawDest, "subprocess exited unsuccessfully", waitErr)
			cerr.ExitCode = code
			cerr.HasExitCode = true
			c.closeResult = cerr
		}
	})
	return c.closeResult
}

func waitProcessBounded(ctx context.Context, proc RunningProcess, idle time.Duration) (code int, waitErr error, timedOut bool) {
	var didTimeout atomic.Bool
	var timer *time.Timer
	if idle <= 0 {
		didTimeout.Store(true)
		_ = proc.Close()
	} else {
		timer = time.AfterFunc(idle, func() {
			didTimeout.Store(true)
			_ = proc.Close()
		})
	}
	var stopCancel func() bool
	var afterDone chan struct{}
	if ctx.Done() != nil {
		afterDone = make(chan struct{})
		stopCancel = context.AfterFunc(ctx, func() {
			defer close(afterDone)
			_ = proc.Close()
		})
	}
	code, waitErr = proc.Wait()
	if timer != nil {
		timer.Stop()
	}
	if stopCancel != nil && !stopCancel() {
		<-afterDone
	}
	return code, waitErr, didTimeout.Load()
}

type streamDeadlineGate struct {
	mu              sync.Mutex
	callerDL        time.Time
	activeCarrierDL time.Time
	activeGen       uint64
	woken           bool
}

func earliestStreamDeadline(a, b time.Time) time.Time {
	if a.IsZero() {
		return b
	}
	if b.IsZero() || a.Before(b) {
		return a
	}
	return b
}

func (g *streamDeadlineGate) setReadDeadline(rds pktline.ReadDeadlineSetter, t time.Time) error {
	g.mu.Lock()
	g.callerDL = t
	var err error
	if g.activeGen != 0 {
		if !t.IsZero() && !t.After(time.Now()) {
			g.woken = true
		}
		if rds != nil {
			err = rds.SetReadDeadline(earliestStreamDeadline(t, g.activeCarrierDL))
		}
	} else if rds != nil {
		err = rds.SetReadDeadline(t)
	}
	g.mu.Unlock()
	return err
}

func (g *streamDeadlineGate) setWriteDeadline(wds pktline.WriteDeadlineSetter, t time.Time) error {
	g.mu.Lock()
	g.callerDL = t
	var err error
	if g.activeGen != 0 {
		if !t.IsZero() && !t.After(time.Now()) {
			g.woken = true
		}
		if wds != nil {
			err = wds.SetWriteDeadline(earliestStreamDeadline(t, g.activeCarrierDL))
		}
	} else if wds != nil {
		err = wds.SetWriteDeadline(t)
	}
	g.mu.Unlock()
	return err
}

func (g *streamDeadlineGate) wakeReadNow(rds pktline.ReadDeadlineSetter) {
	now := time.Now()
	g.mu.Lock()
	g.callerDL = now
	if g.activeGen != 0 {
		g.woken = true
	}
	if rds != nil {
		_ = rds.SetReadDeadline(now)
	}
	g.mu.Unlock()
}

func (g *streamDeadlineGate) wakeWriteNow(wds pktline.WriteDeadlineSetter) {
	now := time.Now()
	g.mu.Lock()
	g.callerDL = now
	if g.activeGen != 0 {
		g.woken = true
	}
	if wds != nil {
		_ = wds.SetWriteDeadline(now)
	}
	g.mu.Unlock()
}

func (g *streamDeadlineGate) installContextReadWake(ctx context.Context, r io.Reader) func() {
	rds, _ := r.(pktline.ReadDeadlineSetter)
	if ctx == nil || ctx.Done() == nil {
		return func() {}
	}
	stop := context.AfterFunc(ctx, func() {
		g.wakeReadNow(rds)
	})
	return func() {
		stop()
		g.mu.Lock()
		g.callerDL = time.Time{}
		if rds != nil && g.activeGen == 0 {
			_ = rds.SetReadDeadline(time.Time{})
		}
		g.mu.Unlock()
	}
}

func readWithStreamDeadlines(
	r io.Reader,
	adapter *deadlineReaderAdapter,
	gate *streamDeadlineGate,
	p []byte,
	carrierIdle time.Duration,
	abortCloser io.Closer,
	carrier string,
	kind ConversationKind,
	phase, rawDest string,
) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	rds, hasRDS := r.(pktline.ReadDeadlineSetter)

	gate.mu.Lock()
	now := time.Now()
	carrierDL := now.Add(carrierIdle)
	callerDL := gate.callerDL
	useCallerDL := !callerDL.IsZero() && callerDL.Before(carrierDL)

	var effDL time.Time
	if useCallerDL {
		if !callerDL.After(now) {
			gate.mu.Unlock()
			return 0, idleTimeoutErr{}
		}
		effDL = callerDL
	} else {
		if carrierIdle <= 0 {
			switch r.(type) {
			case *bytes.Reader, *bytes.Buffer, *strings.Reader:
				gate.mu.Unlock()
				return r.Read(p)
			}
			gate.mu.Unlock()
			if abortCloser != nil {
				_ = abortCloser.Close()
				adapter.joinInFlight()
			}
			cerr := NewCarrierFailureError(carrier, kind, phase, rawDest, "zero carrier IdleTimeout permits no waiting", nil)
			cerr.Bound = CarrierLimitIdle
			cerr.IdleBound = carrierIdle
			return 0, cerr
		}
		effDL = carrierDL
	}
	if !hasRDS {
		gate.mu.Unlock()
		return r.Read(p)
	}
	gate.activeGen++
	gen := gate.activeGen
	gate.activeCarrierDL = carrierDL
	gate.woken = false
	setErr := rds.SetReadDeadline(effDL)
	gate.mu.Unlock()

	if setErr != nil && !errors.Is(setErr, io.ErrClosedPipe) {
		gate.mu.Lock()
		if gate.activeGen == gen {
			gate.activeGen = 0
			gate.activeCarrierDL = time.Time{}
		}
		gate.mu.Unlock()
		return 0, NewCarrierFailureError(carrier, kind, phase, rawDest, "failed setting read deadline", setErr)
	}

	n, err := r.Read(p)

	gate.mu.Lock()
	wasWoken := gate.woken
	if gate.activeGen == gen {
		gate.activeGen = 0
		gate.activeCarrierDL = time.Time{}
		gate.woken = false
		if setErr == nil {
			_ = rds.SetReadDeadline(gate.callerDL)
		}
	}
	gate.mu.Unlock()

	if err != nil {
		if errors.Is(err, io.EOF) {
			return n, io.EOF
		}
		var te interface{ Timeout() bool }
		if errors.As(err, &te) && te.Timeout() {
			if useCallerDL || wasWoken {
				return n, idleTimeoutErr{}
			}
			if abortCloser != nil {
				_ = abortCloser.Close()
				adapter.joinInFlight()
			}
			cerr := NewCarrierFailureError(carrier, kind, phase, rawDest, "carrier read idle timeout exceeded", nil)
			cerr.Bound = CarrierLimitIdle
			cerr.IdleBound = carrierIdle
			return n, cerr
		}
		if errors.Is(err, ErrCarrierFailure) {
			return n, err
		}
		return n, NewCarrierFailureError(carrier, kind, phase, rawDest, "carrier read failed", err)
	}
	return n, nil
}

func writeWithStreamDeadlines(
	w io.Writer,
	adapter *deadlineWriterAdapter,
	gate *streamDeadlineGate,
	p []byte,
	carrierIdle time.Duration,
	abortCloser io.Closer,
	carrier string,
	kind ConversationKind,
	phase, rawDest string,
) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	wds, hasWDS := w.(pktline.WriteDeadlineSetter)

	gate.mu.Lock()
	now := time.Now()
	carrierDL := now.Add(carrierIdle)
	callerDL := gate.callerDL
	useCallerDL := !callerDL.IsZero() && callerDL.Before(carrierDL)

	var effDL time.Time
	if useCallerDL {
		if !callerDL.After(now) {
			gate.mu.Unlock()
			return 0, idleTimeoutErr{}
		}
		effDL = callerDL
	} else {
		if carrierIdle <= 0 {
			if _, ok := w.(*bytes.Buffer); ok {
				gate.mu.Unlock()
				return w.Write(p)
			}
			gate.mu.Unlock()
			if abortCloser != nil {
				_ = abortCloser.Close()
				adapter.joinInFlight()
			}
			cerr := NewCarrierFailureError(carrier, kind, phase, rawDest, "zero carrier IdleTimeout permits no waiting", nil)
			cerr.Bound = CarrierLimitIdle
			cerr.IdleBound = carrierIdle
			return 0, cerr
		}
		effDL = carrierDL
	}
	if !hasWDS {
		gate.mu.Unlock()
		return w.Write(p)
	}
	gate.activeGen++
	gen := gate.activeGen
	gate.activeCarrierDL = carrierDL
	gate.woken = false
	setErr := wds.SetWriteDeadline(effDL)
	gate.mu.Unlock()

	if setErr != nil {
		gate.mu.Lock()
		if gate.activeGen == gen {
			gate.activeGen = 0
			gate.activeCarrierDL = time.Time{}
		}
		gate.mu.Unlock()
		return 0, NewCarrierFailureError(carrier, kind, phase, rawDest, "failed setting write deadline", setErr)
	}

	n, err := w.Write(p)

	gate.mu.Lock()
	wasWoken := gate.woken
	if gate.activeGen == gen {
		gate.activeGen = 0
		gate.activeCarrierDL = time.Time{}
		gate.woken = false
		_ = wds.SetWriteDeadline(gate.callerDL)
	}
	gate.mu.Unlock()

	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		var te interface{ Timeout() bool }
		if errors.As(err, &te) && te.Timeout() {
			if useCallerDL || wasWoken {
				return n, idleTimeoutErr{}
			}
			if abortCloser != nil {
				_ = abortCloser.Close()
				adapter.joinInFlight()
			}
			cerr := NewCarrierFailureError(carrier, kind, phase, rawDest, "carrier write idle timeout exceeded", nil)
			cerr.Bound = CarrierLimitIdle
			cerr.IdleBound = carrierIdle
			return n, cerr
		}
		if errors.Is(err, ErrCarrierFailure) {
			return n, err
		}
		return n, NewCarrierFailureError(carrier, kind, phase, rawDest, "carrier write failed", err)
	}
	return n, nil
}

// QuoteSSHPath quotes path as a single-quoted SSH shell argument, escaping
// embedded single quotes and exclamation marks with backslash escapes outside
// the single-quoted spans so path bytes cannot inject shell commands.
func QuoteSSHPath(path string) string {
	var b strings.Builder
	b.Grow(len(path) + 2)
	b.WriteByte('\'')
	for i := range len(path) {
		switch path[i] {
		case '\'':
			b.WriteString("'\\''")
		case '!':
			b.WriteString("'\\!'")
		default:
			b.WriteByte(path[i])
		}
	}
	b.WriteByte('\'')
	return b.String()
}

// FormatSSHServiceCommand formats `<program> '<escaped-path>'` for an SSH
// service request, defaulting an empty remoteProgram to string(service).
func FormatSSHServiceCommand(service Service, remoteProgram, repoPath string) (string, error) {
	if !service.Valid() {
		return "", NewCarrierFailureError("ssh", ConversationStream, "command", repoPath, fmt.Sprintf("invalid service %q", service), nil)
	}
	prog := remoteProgram
	if prog == "" {
		prog = string(service)
	}
	if strings.ContainsAny(prog, "\x00\r\n") || repoPath == "" || strings.IndexByte(repoPath, 0) >= 0 {
		return "", NewCarrierFailureError("ssh", ConversationStream, "command", repoPath, "invalid SSH remote service program or repository path", nil)
	}
	return prog + " " + QuoteSSHPath(repoPath), nil
}

func isSafeSSHProgramToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '-', '_', '.', '/':
			continue
		default:
			return false
		}
	}
	return true
}

func isSafeSSHArgToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '-', '_', '.', '=', ':':
			continue
		default:
			return false
		}
	}
	return true
}

func parseQuotedSSHPath(rest string) (path string, trailing string, errReason string) {
	if rest == "" || rest[0] != '\'' {
		return "", "", "SSH repository path argument must be Git single-quoted"
	}
	var pathBuf strings.Builder
	pos := 0
	for pos < len(rest) {
		if rest[pos] == '\'' {
			pos++
			closed := false
			for pos < len(rest) {
				if rest[pos] == '\'' {
					pos++
					closed = true
					break
				}
				pathBuf.WriteByte(rest[pos])
				pos++
			}
			if !closed {
				return "", "", "unclosed single quote in SSH path argument"
			}
			if pos+1 < len(rest) && rest[pos] == '\\' && (rest[pos+1] == '\'' || rest[pos+1] == '!') {
				pathBuf.WriteByte(rest[pos+1])
				pos += 2
				if pos < len(rest) && rest[pos] == '\'' {
					continue
				}
				break
			}
			break
		}
		return "", "", "unexpected unquoted token in SSH path argument"
	}
	if pos < len(rest) && rest[pos] != ' ' && rest[pos] != '\t' {
		return "", "", "unexpected unseparated token after quoted SSH path argument"
	}
	if pathBuf.Len() == 0 {
		return "", "", "empty repository path in SSH command"
	}
	return pathBuf.String(), strings.TrimLeft(rest[pos:], " \t"), ""
}

// FormatSSHCustomCommand formats `<program> '<escaped-path>' [trailingArgs...]`
// for an explicit SSH remote command (such as `git-lfs-authenticate` or
// `git-lfs-transfer`), quoting repoPath via [QuoteSSHPath] and rejecting unsafe
// program or trailing-argument tokens.
func FormatSSHCustomCommand(program, repoPath string, trailingArgs ...string) (string, error) {
	if !isSafeSSHProgramToken(program) || repoPath == "" || strings.IndexByte(repoPath, 0) >= 0 {
		return "", NewCarrierFailureError("ssh", ConversationStream, "command", repoPath, "invalid SSH remote program or repository path", nil)
	}
	var b strings.Builder
	b.WriteString(program)
	b.WriteByte(' ')
	b.WriteString(QuoteSSHPath(repoPath))
	for _, arg := range trailingArgs {
		if !isSafeSSHArgToken(arg) {
			return "", NewCarrierFailureError("ssh", ConversationStream, "command", repoPath, fmt.Sprintf("invalid SSH command argument %q", arg), nil)
		}
		b.WriteByte(' ')
		b.WriteString(arg)
	}
	return b.String(), nil
}

// ParseSSHCustomCommand parses an inbound SSH command line matching one of
// allowedPrograms followed by one Git single-quoted repository path argument
// and zero or more safe single-token trailing arguments without shell
// evaluation.
func ParseSSHCustomCommand(cmdLine string, allowedPrograms ...string) (program string, repoPath string, trailingArgs []string, err error) {
	fail := func(reason string) (string, string, []string, error) {
		return "", "", nil, NewCarrierFailureError("ssh-server", ConversationStream, "ssh-command", "", reason, nil)
	}
	if strings.ContainsAny(cmdLine, "\x00\r\n") {
		return fail("SSH command contains NUL, CR, or LF")
	}
	trimmed := strings.TrimLeft(cmdLine, " \t")
	var rest string
	for _, candidate := range allowedPrograms {
		if candidate == "" {
			continue
		}
		if after, ok := strings.CutPrefix(trimmed, candidate); ok && len(after) > 0 && (after[0] == ' ' || after[0] == '\t') {
			program = candidate
			rest = strings.TrimLeft(after, " \t")
			break
		}
	}
	if program == "" {
		return fail("unrecognized or missing SSH command program")
	}
	pathStr, trailing, reason := parseQuotedSSHPath(rest)
	if reason != "" {
		return fail(reason)
	}
	for trailing != "" {
		end := 0
		for end < len(trailing) && trailing[end] != ' ' && trailing[end] != '\t' {
			end++
		}
		tok := trailing[:end]
		if !isSafeSSHArgToken(tok) {
			return fail(fmt.Sprintf("invalid or unsafe argument %q in SSH command", tok))
		}
		trailingArgs = append(trailingArgs, tok)
		trailing = strings.TrimLeft(trailing[end:], " \t")
	}
	return program, pathStr, trailingArgs, nil
}

// ParseSSHServiceCommand parses an inbound SSH command line accepting only
// git-upload-pack, git-receive-pack, or git-upload-archive followed by one
// single-quoted path argument, dequoting backslash-escaped single quotes and
// exclamation marks without evaluating a shell and rejecting extra commands or
// arguments as [*CarrierFailureError].
func ParseSSHServiceCommand(cmdLine string) (Service, string, error) {
	prog, repoPath, args, err := ParseSSHCustomCommand(
		cmdLine,
		string(ServiceUploadPack),
		string(ServiceReceivePack),
		string(ServiceUploadArchive),
	)
	if err != nil {
		return "", "", err
	}
	if len(args) != 0 {
		return "", "", NewCarrierFailureError("ssh-server", ConversationStream, "ssh-command", "", "unexpected extra arguments or shell operators in SSH command", nil)
	}
	return Service(prog), repoPath, nil
}

// SSHServerOptions configures [ServeSSH].
type SSHServerOptions struct {
	CommandLine       string
	GitProtocolEnv    string
	AuthenticatedUser string
	PeerAddress       string
	Bounds            CarrierBounds
}

// DefaultSSHServerOptions returns standard [SSHServerOptions] with
// [DefaultCarrierBounds].
func DefaultSSHServerOptions() SSHServerOptions {
	return SSHServerOptions{
		Bounds: DefaultCarrierBounds(),
	}
}

type boundedServerStreamReader struct {
	r        io.Reader
	orig     io.Reader
	adapter  *deadlineReaderAdapter
	rds      pktline.ReadDeadlineSetter
	maxBytes int64
	idle     time.Duration
	carrier  string
	dest     string
	mu       sync.Mutex
	read     int64
	gate     streamDeadlineGate
}

func newBoundedServerStreamReader(r io.Reader, bounds CarrierBounds, carrier, dest string) *boundedServerStreamReader {
	wrapped, adapter := wrapPersistentStreamReaderNoAutoClose(r)
	br := &boundedServerStreamReader{
		r:        wrapped,
		orig:     r,
		adapter:  adapter,
		maxBytes: bounds.MaxRequestBytes,
		idle:     bounds.IdleTimeout,
		carrier:  carrier,
		dest:     dest,
	}
	if rds, ok := wrapped.(pktline.ReadDeadlineSetter); ok {
		br.rds = rds
	}
	return br
}

func (b *boundedServerStreamReader) BytesRead() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.read
}

func (b *boundedServerStreamReader) closeAndJoinInFlight() {
	if b == nil || b.adapter == nil {
		return
	}
	var abort io.Closer
	if cl, ok := b.orig.(io.Closer); ok {
		abort = cl
	}
	b.adapter.closeAndJoinInFlight(abort)
}

func (b *boundedServerStreamReader) SetReadDeadline(t time.Time) error {
	return b.gate.setReadDeadline(b.rds, t)
}

func (b *boundedServerStreamReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	b.mu.Lock()
	rem := b.maxBytes - b.read
	b.mu.Unlock()

	maxRead := len(p)
	if rem <= 0 {
		maxRead = 1
	} else if int64(maxRead) > rem+1 {
		maxRead = int(rem + 1)
	}
	var abort io.Closer
	if cl, ok := b.orig.(io.Closer); ok {
		abort = cl
	}
	n, err := readWithStreamDeadlines(b.r, b.adapter, &b.gate, p[:maxRead], b.idle, abort, b.carrier, ConversationStream, "read", b.dest)
	if n > 0 {
		b.mu.Lock()
		b.read += int64(n)
		total := b.read
		b.mu.Unlock()
		if total > b.maxBytes {
			cerr := NewCarrierFailureError(b.carrier, ConversationStream, "read", b.dest, "inbound client request exceeded MaxRequestBytes", nil)
			cerr.Bound = CarrierLimitRequestBytes
			cerr.Limit = b.maxBytes
			cerr.Observed = total
			return 0, cerr
		}
	}
	return n, err
}

type boundedServerStreamWriter struct {
	w        io.Writer
	orig     io.Writer
	adapter  *deadlineWriterAdapter
	wds      pktline.WriteDeadlineSetter
	maxBytes int64
	idle     time.Duration
	carrier  string
	dest     string
	mu       sync.Mutex
	written  int64
	gate     streamDeadlineGate
}

func newBoundedServerStreamWriter(w io.Writer, bounds CarrierBounds, carrier, dest string) *boundedServerStreamWriter {
	wrapped, adapter := wrapPersistentStreamWriterNoAutoClose(w)
	bw := &boundedServerStreamWriter{
		w:        wrapped,
		orig:     w,
		adapter:  adapter,
		maxBytes: bounds.MaxResponseBytes,
		idle:     bounds.IdleTimeout,
		carrier:  carrier,
		dest:     dest,
	}
	if wds, ok := wrapped.(pktline.WriteDeadlineSetter); ok {
		bw.wds = wds
	}
	return bw
}

func (b *boundedServerStreamWriter) BytesWritten() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.written
}

func (b *boundedServerStreamWriter) closeAndJoinInFlight() {
	if b == nil || b.adapter == nil {
		return
	}
	var abort io.Closer
	if cl, ok := b.orig.(io.Closer); ok {
		abort = cl
	}
	b.adapter.closeAndJoinInFlight(abort)
}

func (b *boundedServerStreamWriter) SetWriteDeadline(t time.Time) error {
	return b.gate.setWriteDeadline(b.wds, t)
}

func (b *boundedServerStreamWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	b.mu.Lock()
	nextTotal := b.written + int64(len(p))
	b.mu.Unlock()

	if nextTotal > b.maxBytes {
		cerr := NewCarrierFailureError(b.carrier, ConversationStream, "write", b.dest, "outbound server response exceeded MaxResponseBytes", nil)
		cerr.Bound = CarrierLimitResponseBytes
		cerr.Limit = b.maxBytes
		cerr.Observed = nextTotal
		return 0, cerr
	}
	var abort io.Closer
	if cl, ok := b.orig.(io.Closer); ok {
		abort = cl
	}
	n, err := writeWithStreamDeadlines(b.w, b.adapter, &b.gate, p, b.idle, abort, b.carrier, ConversationStream, "write", b.dest)
	if n > 0 {
		b.mu.Lock()
		b.written += int64(n)
		b.mu.Unlock()
	}
	return n, err
}

// ServeSSH parses opts.CommandLine under [ParseSSHServiceCommand] and delivers
// accepted GIT_PROTOCOL parameters and bounded streams to handler.
func ServeSSH(
	ctx context.Context,
	r io.Reader,
	w io.Writer,
	opts SSHServerOptions,
	handler ServiceHandler,
	events EventSink,
) error {
	if ctx == nil {
		panic("transport: nil context.Context in ServeSSH is misuse")
	}
	if err := ValidateCarrierBounds(opts.Bounds, "ssh-server", "preflight", ""); err != nil {
		return err
	}
	if r == nil || w == nil || handler == nil {
		return NewCarrierFailureError("ssh-server", ConversationStream, "preflight", "", "nil stream or ServiceHandler", nil)
	}
	if fn, ok := handler.(ServiceHandlerFunc); ok && fn == nil {
		return NewCarrierFailureError("ssh-server", ConversationStream, "preflight", "", "nil ServiceHandlerFunc", nil)
	}
	svc, repoPath, err := ParseSSHServiceCommand(opts.CommandLine)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	extras := ParseGitProtocolEnv(opts.GitProtocolEnv)
	ver := SelectServerVersion(svc, extras)
	br := newBoundedServerStreamReader(r, opts.Bounds, "ssh-server", repoPath)
	bw := newBoundedServerStreamWriter(w, opts.Bounds, "ssh-server", repoPath)
	defer br.closeAndJoinInFlight()
	defer bw.closeAndJoinInFlight()
	return handler.ServeGitService(ctx, ServiceServerRequest{
		Service:           svc,
		Kind:              ConversationStream,
		RepositoryPath:    repoPath,
		Version:           ver,
		ExtraParameters:   extras,
		AuthenticatedUser: opts.AuthenticatedUser,
		PeerAddress:       opts.PeerAddress,
	}, &ServiceStreams{
		Reader: br,
		Writer: bw,
		Events: events,
	})
}

// SSHVariant selects the external SSH client command-line dialect.
type SSHVariant string

const (
	// SSHVariantAuto infers the SSH command-line dialect from the configured executable.
	SSHVariantAuto SSHVariant = "auto"
	// SSHVariantSSH selects OpenSSH-style command-line flags (-p, -o, -4/-6).
	SSHVariantSSH SSHVariant = "ssh"
	// SSHVariantPlink selects PuTTY plink command-line flags (-P, -batch).
	SSHVariantPlink SSHVariant = "plink"
	// SSHVariantPutty selects PuTTY command-line flags (-P) without -batch.
	SSHVariantPutty SSHVariant = "putty"
	// SSHVariantTortoisePlink selects TortoisePlink command-line flags (-P, -batch).
	SSHVariantTortoisePlink SSHVariant = "tortoiseplink"
	// SSHVariantSimple passes only the destination host and remote command without port or protocol flags.
	SSHVariantSimple SSHVariant = "simple"
)

// Valid reports whether v is a defined non-empty [SSHVariant].
func (v SSHVariant) Valid() bool {
	switch v {
	case SSHVariantAuto, SSHVariantSSH, SSHVariantPlink, SSHVariantPutty, SSHVariantTortoisePlink, SSHVariantSimple:
		return true
	default:
		return false
	}
}

// inferSSHVariantFromProgram inspects the executable basename for `auto`
// variant resolution, returning ("", false) when `-G` probing is needed.
func inferSSHVariantFromProgram(prog string) (SSHVariant, bool) {
	base := prog
	if idx := strings.LastIndexAny(base, "/\\"); idx >= 0 {
		base = base[idx+1:]
	}
	lower := strings.TrimSuffix(strings.ToLower(base), ".exe")
	switch lower {
	case "ssh":
		return SSHVariantSSH, true
	case "plink":
		return SSHVariantPlink, true
	case "putty":
		return SSHVariantPutty, true
	case "tortoiseplink":
		return SSHVariantTortoisePlink, true
	default:
		return "", false
	}
}

// ValidateSSHOptionLookalikes refuses a resolved host, user@host target,
// explicit port text, or repository path beginning with "-" as
// [*CarrierFailureError] before cancellation or subprocess launch.
func ValidateSSHOptionLookalikes(addr Address) error {
	if strings.HasPrefix(addr.Host(), "-") {
		return NewCarrierFailureError("ssh-program", ConversationStream, "ssh-option", addr.Raw(), fmt.Sprintf("refusing SSH host %q beginning with '-'", addr.Host()), nil)
	}
	if addr.HasUser() && strings.HasPrefix(addr.User(), "-") {
		return NewCarrierFailureError("ssh-program", ConversationStream, "ssh-option", addr.Raw(), fmt.Sprintf("refusing SSH user %q beginning with '-'", addr.User()), nil)
	}
	if strings.HasPrefix(addr.PortText(), "-") || (addr.HasPort() && addr.Port() <= 0) {
		return NewCarrierFailureError("ssh-program", ConversationStream, "ssh-option", addr.Raw(), fmt.Sprintf("refusing SSH port %q beginning with '-'", addr.PortText()), nil)
	}
	if strings.HasPrefix(addr.Path(), "-") {
		return NewCarrierFailureError("ssh-program", ConversationStream, "ssh-option", addr.Raw(), fmt.Sprintf("refusing SSH repository path %q beginning with '-'", addr.Path()), nil)
	}
	return nil
}

// BuildSSHProgramArgs builds the subprocess argument slice and extra
// environment variables for an external SSH invocation under variant (not
// [SSHVariantAuto]), failing with [*CarrierFailureError] for option-lookalikes
// or typed options that `simple` cannot carry (`port` or `-4`/`-6`).
func BuildSSHProgramArgs(
	addr Address,
	variant SSHVariant,
	service Service,
	remoteProgram string,
	offeredVersion ProtocolVersion,
	extraParams []string,
	family AddressFamily,
) (args []string, extraEnv []string, err error) {
	if err := ValidateSSHOptionLookalikes(addr); err != nil {
		return nil, nil, err
	}
	if !family.Valid() {
		return nil, nil, NewCarrierFailureError("ssh-program", ConversationStream, "ssh-args", addr.Raw(), "invalid address family", nil)
	}
	effVer, vErr := EffectiveClientVersion(offeredVersion, service)
	if vErr != nil {
		return nil, nil, NewCarrierFailureError("ssh-program", ConversationStream, "ssh-args", addr.Raw(), vErr.Error(), vErr)
	}
	protoEnv, pErr := FormatGitProtocolEnv(effVer, service, extraParams)
	if pErr != nil {
		return nil, nil, NewCarrierFailureError("ssh-program", ConversationStream, "ssh-args", addr.Raw(), pErr.Error(), pErr)
	}
	remoteCmd, cErr := FormatSSHServiceCommand(service, remoteProgram, addr.Path())
	if cErr != nil {
		return nil, nil, cErr
	}

	switch variant {
	case SSHVariantSSH, SSHVariantPlink, SSHVariantPutty, SSHVariantTortoisePlink, SSHVariantSimple:
	default:
		return nil, nil, NewCarrierFailureError("ssh-program", ConversationStream, "ssh-args", addr.Raw(), fmt.Sprintf("unsupported resolved SSH variant %q", variant), nil)
	}

	if variant == SSHVariantSSH && protoEnv != "" {
		args = append(args, "-o", "SendEnv=GIT_PROTOCOL")
		extraEnv = append(extraEnv, "GIT_PROTOCOL="+protoEnv)
	}

	switch family {
	case AddressFamilyIPv4:
		if variant == SSHVariantSimple {
			return nil, nil, NewCarrierFailureError("ssh-program", ConversationStream, "ssh-args", addr.Raw(), "ssh variant 'simple' does not support -4", nil)
		}
		args = append(args, "-4")
	case AddressFamilyIPv6:
		if variant == SSHVariantSimple {
			return nil, nil, NewCarrierFailureError("ssh-program", ConversationStream, "ssh-args", addr.Raw(), "ssh variant 'simple' does not support -6", nil)
		}
		args = append(args, "-6")
	}

	if variant == SSHVariantTortoisePlink {
		args = append(args, "-batch")
	}

	if addr.HasPort() {
		switch variant {
		case SSHVariantSimple:
			return nil, nil, NewCarrierFailureError("ssh-program", ConversationStream, "ssh-args", addr.Raw(), "ssh variant 'simple' does not support setting port", nil)
		case SSHVariantSSH:
			args = append(args, "-p", strconv.Itoa(addr.Port()))
		case SSHVariantPlink, SSHVariantPutty, SSHVariantTortoisePlink:
			args = append(args, "-P", strconv.Itoa(addr.Port()))
		}
	}

	sshHost := addr.Host()
	if addr.HasUser() && addr.User() != "" {
		sshHost = addr.User() + "@" + sshHost
	}
	args = append(args, sshHost, remoteCmd)
	return args, extraEnv, nil
}

// SSHCommandRequest describes an explicit SSH remote command invocation (such
// as `git-lfs-authenticate` or `git-lfs-transfer`) over an SSH [Address].
type SSHCommandRequest struct {
	Address       Address
	Origin        urlpolicy.Origin
	UserInitiated bool
	Program       string
	Args          []string
	Bounds        CarrierBounds
	AddressFamily AddressFamily
	URLPolicy     urlpolicy.Policy
	SchemePolicy  SchemePolicy
	Credentials   []credential.Source
	Events        EventSink
}

// SSHCommandOpener opens a bounded duplex [Conversation] executing an explicit
// carrier-quoted SSH remote command (`<Program> '<escaped-path>' [Args...]`)
// after enforcing SSH option-lookalike refusal, URL/scheme policy, and either
// in-process host-key/auth verification or external SSH program authorization.
type SSHCommandOpener interface {
	OpenSSHCommand(ctx context.Context, req SSHCommandRequest) (Conversation, error)
}

// SSHCommandOpenerFunc adapts a plain function to [SSHCommandOpener].
type SSHCommandOpenerFunc func(ctx context.Context, req SSHCommandRequest) (Conversation, error)

// OpenSSHCommand invokes f(ctx, req), failing with [*CarrierFailureError] when f is nil.
func (f SSHCommandOpenerFunc) OpenSSHCommand(ctx context.Context, req SSHCommandRequest) (Conversation, error) {
	if ctx == nil {
		panic("transport: nil context.Context in SSHCommandOpenerFunc.OpenSSHCommand is misuse")
	}
	if f == nil {
		return nil, NewCarrierFailureError("ssh", ConversationStream, "open", req.Address.Raw(), "nil SSHCommandOpenerFunc", nil)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, req)
}

// BuildSSHCommandProgramArgs builds the subprocess argument slice for an
// explicit SSH remote command invocation (`<program> '<escaped-path>'
// [trailingArgs...]`) under a resolved non-auto [SSHVariant], enforcing
// [ValidateSSHOptionLookalikes] and variant port/address-family constraints.
func BuildSSHCommandProgramArgs(
	addr Address,
	variant SSHVariant,
	program string,
	trailingArgs []string,
	family AddressFamily,
) ([]string, error) {
	if err := ValidateSSHOptionLookalikes(addr); err != nil {
		return nil, err
	}
	if !family.Valid() {
		return nil, NewCarrierFailureError("ssh-program", ConversationStream, "ssh-args", addr.Raw(), "invalid address family", nil)
	}
	remoteCmd, cErr := FormatSSHCustomCommand(program, addr.Path(), trailingArgs...)
	if cErr != nil {
		return nil, cErr
	}
	switch variant {
	case SSHVariantSSH, SSHVariantPlink, SSHVariantPutty, SSHVariantTortoisePlink, SSHVariantSimple:
	default:
		return nil, NewCarrierFailureError("ssh-program", ConversationStream, "ssh-args", addr.Raw(), fmt.Sprintf("unsupported resolved SSH variant %q", variant), nil)
	}
	var args []string
	switch family {
	case AddressFamilyIPv4:
		if variant == SSHVariantSimple {
			return nil, NewCarrierFailureError("ssh-program", ConversationStream, "ssh-args", addr.Raw(), "ssh variant 'simple' does not support -4", nil)
		}
		args = append(args, "-4")
	case AddressFamilyIPv6:
		if variant == SSHVariantSimple {
			return nil, NewCarrierFailureError("ssh-program", ConversationStream, "ssh-args", addr.Raw(), "ssh variant 'simple' does not support -6", nil)
		}
		args = append(args, "-6")
	}
	if variant == SSHVariantTortoisePlink {
		args = append(args, "-batch")
	}
	if addr.HasPort() {
		switch variant {
		case SSHVariantSimple:
			return nil, NewCarrierFailureError("ssh-program", ConversationStream, "ssh-args", addr.Raw(), "ssh variant 'simple' does not support setting port", nil)
		case SSHVariantSSH:
			args = append(args, "-p", strconv.Itoa(addr.Port()))
		case SSHVariantPlink, SSHVariantPutty, SSHVariantTortoisePlink:
			args = append(args, "-P", strconv.Itoa(addr.Port()))
		}
	}
	sshHost := addr.Host()
	if addr.HasUser() && addr.User() != "" {
		sshHost = addr.User() + "@" + sshHost
	}
	args = append(args, sshHost, remoteCmd)
	return args, nil
}

// SSHProgramOptions configures [NewSSHProgramCarrier]; use
// [DefaultSSHProgramOptions] for `"ssh"` and [SSHVariantAuto].
type SSHProgramOptions struct {
	Program    string
	BaseArgs   []string
	UseShell   bool
	Variant    SSHVariant
	BaseEnv    []string
	Authorizer ProgramAuthorizer
	Streamer   ProcessStreamer
}

// DefaultSSHProgramOptions returns [SSHProgramOptions] with Program `"ssh"` and
// Variant [SSHVariantAuto].
func DefaultSSHProgramOptions() SSHProgramOptions {
	return SSHProgramOptions{
		Program: "ssh",
		Variant: SSHVariantAuto,
	}
}

// SSHProgramCarrier implements [Carrier] by invoking an external SSH client
// subprocess under explicit program permission.
type SSHProgramCarrier struct {
	opts SSHProgramOptions
}

// NewSSHProgramCarrier constructs an [*SSHProgramCarrier] from opts without
// rewriting zero-value fields (use [DefaultSSHProgramOptions] for standard
// `"ssh"` / [SSHVariantAuto] defaults).
func NewSSHProgramCarrier(opts SSHProgramOptions) *SSHProgramCarrier {
	opts.BaseArgs = slices.Clone(opts.BaseArgs)
	opts.BaseEnv = slices.Clone(opts.BaseEnv)
	return &SSHProgramCarrier{opts: opts}
}

func (c *SSHProgramCarrier) resolveSSHVariant(ctx context.Context, addr Address, bounds CarrierBounds) (SSHVariant, error) {
	variant := c.opts.Variant
	if variant != SSHVariantAuto {
		return variant, nil
	}
	if inferred, ok := inferSSHVariantFromProgram(c.opts.Program); ok {
		return inferred, nil
	}
	sshHost := addr.Host()
	if addr.HasUser() && addr.User() != "" {
		sshHost = addr.User() + "@" + sshHost
	}
	probeArgs := append(slices.Clone(c.opts.BaseArgs), "-G", sshHost)
	probeReq := ProcessRequest{
		Program:  c.opts.Program,
		Args:     probeArgs,
		Env:      slices.Clone(c.opts.BaseEnv),
		Role:     "ssh",
		UseShell: c.opts.UseShell,
	}
	probeProc, err := startAuthorizedProcess(ctx, probeReq, c.opts.Authorizer, c.opts.Streamer, "ssh-program", addr.Raw())
	if err != nil {
		return "", err
	}
	_ = probeProc.Stdin().Close()
	drainErr := drainProcessStdoutBounded(ctx, probeProc.Stdout(), probeProc, bounds.MaxResponseBytes, bounds.IdleTimeout, addr.Raw())
	code, waitErr, timedOut := waitProcessBounded(ctx, probeProc, bounds.IdleTimeout)
	_ = probeProc.Close()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var drainCFE *CarrierFailureError
	if errors.As(drainErr, &drainCFE) && drainCFE.IsBoundExhausted() {
		return "", drainErr
	}
	if timedOut {
		cerr := NewCarrierFailureError("ssh-program", ConversationStream, "probe", addr.Raw(), "ssh -G variant probe timeout exceeded", nil)
		cerr.Bound = CarrierLimitIdle
		cerr.IdleBound = bounds.IdleTimeout
		return "", cerr
	}
	if drainErr == nil && waitErr == nil && code == 0 {
		return SSHVariantSSH, nil
	}
	return SSHVariantSimple, nil
}

// Open validates SSH option-lookalikes and variant capabilities, authorizes and
// launches the external SSH program, and returns a [ConversationStream].
func (c *SSHProgramCarrier) Open(ctx context.Context, req ServiceRequest) (Conversation, error) {
	if ctx == nil {
		panic("transport: nil context.Context in SSHProgramCarrier.Open is misuse")
	}
	if err := preflightDirectCarrierRequest(req, "ssh-program", ConversationStream, true); err != nil {
		return nil, err
	}
	addr := req.Address
	if addr.Kind() != AddressSSH {
		return nil, NewCarrierFailureError("ssh-program", ConversationStream, "open", addr.Raw(), "address is not an SSH destination", nil)
	}
	if c.opts.Program == "" {
		return nil, NewCarrierFailureError("ssh-program", ConversationStream, "open", addr.Raw(), "empty SSHProgramOptions.Program", nil)
	}
	if !c.opts.Variant.Valid() {
		return nil, NewCarrierFailureError("ssh-program", ConversationStream, "open", addr.Raw(), fmt.Sprintf("invalid SSHProgramOptions.Variant %q", c.opts.Variant), nil)
	}
	// Preflight option-lookalike refusal BEFORE cancellation or permission checks.
	if err := ValidateSSHOptionLookalikes(addr); err != nil {
		return nil, err
	}

	if c.opts.Variant != SSHVariantAuto {
		if _, _, err := BuildSSHProgramArgs(addr, c.opts.Variant, req.Service, req.RemoteProgram, req.OfferedVersion, req.ExtraParameters, req.AddressFamily); err != nil {
			return nil, err
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := enforceInitialPoliciesIfUnchecked(ctx, req, "ssh-program", addr.PolicyScheme()); err != nil {
		return nil, err
	}

	variant, err := c.resolveSSHVariant(ctx, addr, req.Bounds)
	if err != nil {
		return nil, err
	}

	sshArgs, extraEnv, err := BuildSSHProgramArgs(addr, variant, req.Service, req.RemoteProgram, req.OfferedVersion, req.ExtraParameters, req.AddressFamily)
	if err != nil {
		return nil, err
	}
	fullArgs := append(slices.Clone(c.opts.BaseArgs), sshArgs...)
	fullEnv := mergeEnvOverrides(c.opts.BaseEnv, extraEnv, nil)

	procReq := ProcessRequest{
		Program:  c.opts.Program,
		Args:     fullArgs,
		Env:      fullEnv,
		Role:     "ssh",
		UseShell: c.opts.UseShell,
	}
	proc, err := startAuthorizedProcess(ctx, procReq, c.opts.Authorizer, c.opts.Streamer, "ssh-program", addr.Raw())
	if err != nil {
		return nil, err
	}
	return newProcessStreamConversation("ssh-program", req.Service, addr.Raw(), proc, req.Bounds, req.Events), nil
}

// OpenSSHCommand validates SSH option-lookalikes, command syntax, and variant
// capabilities, enforces URL/scheme policies and program authorization, and
// launches `<Program> '<escaped-path>' [Args...]` over the configured external
// SSH client program.
func (c *SSHProgramCarrier) OpenSSHCommand(ctx context.Context, req SSHCommandRequest) (Conversation, error) {
	if ctx == nil {
		panic("transport: nil context.Context in SSHProgramCarrier.OpenSSHCommand is misuse")
	}
	rawDest := req.Address.Raw()
	if err := ValidateCarrierBounds(req.Bounds, "ssh-program", "open", rawDest); err != nil {
		return nil, err
	}
	if req.Address.IsZero() || req.Address.Kind() != AddressSSH {
		return nil, NewCarrierFailureError("ssh-program", ConversationStream, "address", rawDest, "SSHCommandRequest.Address must be a parsed SSH address", nil)
	}
	if len(rawDest) > req.Bounds.MaxAddressBytes {
		cerr := NewCarrierFailureError("ssh-program", ConversationStream, "address", rawDest, "address length exceeds MaxAddressBytes", nil)
		cerr.Bound = CarrierLimitAddressBytes
		cerr.Limit = int64(req.Bounds.MaxAddressBytes)
		cerr.Observed = int64(len(rawDest))
		return nil, cerr
	}
	if !req.AddressFamily.Valid() {
		return nil, NewCarrierFailureError("ssh-program", ConversationStream, "open", rawDest, fmt.Sprintf("invalid address family %v", req.AddressFamily), nil)
	}
	if c == nil || c.opts.Program == "" {
		return nil, NewCarrierFailureError("ssh-program", ConversationStream, "open", rawDest, "empty SSHProgramOptions.Program", nil)
	}
	if !c.opts.Variant.Valid() {
		return nil, NewCarrierFailureError("ssh-program", ConversationStream, "open", rawDest, fmt.Sprintf("invalid SSHProgramOptions.Variant %q", c.opts.Variant), nil)
	}
	if err := ValidateSSHOptionLookalikes(req.Address); err != nil {
		return nil, err
	}
	if _, err := FormatSSHCustomCommand(req.Program, req.Address.Path(), req.Args...); err != nil {
		return nil, err
	}
	if c.opts.Variant != SSHVariantAuto {
		if _, err := BuildSSHCommandProgramArgs(req.Address, c.opts.Variant, req.Program, req.Args, req.AddressFamily); err != nil {
			return nil, err
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req.Origin.Kind != "" {
		if err := urlpolicy.Check(ctx, req.URLPolicy, urlpolicy.URLCheckRequest{
			Target: rawDest,
			Origin: req.Origin,
		}); err != nil {
			return nil, err
		}
	}
	if req.SchemePolicy != nil {
		if err := checkSchemeAllowed(req.SchemePolicy, req.Address.PolicyScheme(), req.UserInitiated, "ssh-program", "scheme-policy", rawDest); err != nil {
			return nil, err
		}
	}

	variant, err := c.resolveSSHVariant(ctx, req.Address, req.Bounds)
	if err != nil {
		return nil, err
	}
	sshArgs, err := BuildSSHCommandProgramArgs(req.Address, variant, req.Program, req.Args, req.AddressFamily)
	if err != nil {
		return nil, err
	}
	fullArgs := append(slices.Clone(c.opts.BaseArgs), sshArgs...)
	procReq := ProcessRequest{
		Program:  c.opts.Program,
		Args:     fullArgs,
		Env:      slices.Clone(c.opts.BaseEnv),
		Role:     "ssh",
		UseShell: c.opts.UseShell,
	}
	proc, err := startAuthorizedProcess(ctx, procReq, c.opts.Authorizer, c.opts.Streamer, "ssh-program", rawDest)
	if err != nil {
		return nil, err
	}
	return newProcessStreamConversation("ssh-program", "", rawDest, proc, req.Bounds, req.Events), nil
}

func mergeEnvOverrides(base []string, setKV []string, unsetKeys []string) []string {
	if base == nil && len(setKV) == 0 {
		return nil
	}
	unset := make(map[string]bool, len(unsetKeys))
	for _, k := range unsetKeys {
		unset[k] = true
	}
	overrideKeys := make(map[string]bool, len(setKV))
	for _, kv := range setKV {
		k, _, _ := strings.Cut(kv, "=")
		overrideKeys[k] = true
	}
	out := make([]string, 0, len(base)+len(setKV))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if unset[k] || overrideKeys[k] {
			continue
		}
		out = append(out, kv)
	}
	out = append(out, setKV...)
	return out
}

// ExtCommand holds the expanded program, arguments, and optional inline git://
// request extracted from an `ext::` address.
type ExtCommand struct {
	Program      string
	Args         []string
	GitPath      string
	HasGitPath   bool
	GitVHost     string
	HasGitVHost  bool
	InitialFrame []byte
}

// ParseExtAddress expands the opaque portion of an `ext::<opaque>` address for
// service without shell evaluation, consuming one separator space at a time so
// interior consecutive spaces yield empty arguments while a single trailing
// space adds no empty argument, and extracting `%G` / `%V` inline request
// arguments.
func ParseExtAddress(opaque string, service Service) (ExtCommand, error) {
	rawAddr := "ext::" + opaque
	fail := func(reason string) (ExtCommand, error) {
		return ExtCommand{}, NewCarrierFailureError("ext", ConversationStream, "ext-address", rawAddr, reason, nil)
	}
	if !service.Valid() {
		return fail(fmt.Sprintf("unsupported service %q", service))
	}
	if strings.IndexByte(opaque, 0) >= 0 {
		return fail("ext address contains NUL byte")
	}

	shortSvc := service.ShortName()
	longSvc := string(service)

	var argv []string
	var gitReqPath string
	hasGitReq := false
	var gitVHost string
	hasVHost := false

	pos := 0
	for pos < len(opaque) {
		rpos := 0
		escape := false
		var special byte
		rem := opaque[pos:]

		for rpos < len(rem) && (escape || rem[rpos] != ' ') {
			ch := rem[rpos]
			if escape {
				switch ch {
				case ' ', '%', 's', 'S':
				case 'G', 'V':
					if rpos != 1 {
						return fail(fmt.Sprintf("%%%c escape is permitted only at argument start", ch))
					}
					special = ch
				default:
					return fail(fmt.Sprintf("unknown ext percent escape '%%%c'", ch))
				}
				escape = false
			} else {
				escape = (ch == '%')
			}
			rpos++
		}
		if escape {
			return fail("incomplete trailing '%' escape in ext address")
		}

		token := rem[:rpos]
		pos += rpos
		if pos < len(opaque) && opaque[pos] == ' ' {
			pos++ // Consume exactly one separator space.
		}

		startIdx := 0
		if special != 0 {
			startIdx = 2
		}
		var expanded strings.Builder
		escape = false
		for i := startIdx; i < len(token); i++ {
			ch := token[i]
			if escape {
				switch ch {
				case ' ', '%':
					expanded.WriteByte(ch)
				case 's':
					expanded.WriteString(shortSvc)
				case 'S':
					expanded.WriteString(longSvc)
				}
				escape = false
			} else if ch == '%' {
				escape = true
			} else {
				expanded.WriteByte(ch)
			}
		}

		switch special {
		case 'G':
			gitReqPath = expanded.String()
			hasGitReq = true
		case 'V':
			gitVHost = expanded.String()
			hasVHost = true
		default:
			argv = append(argv, expanded.String())
		}
	}

	if len(argv) == 0 || argv[0] == "" {
		return fail("ext address missing command executable")
	}

	var initFrame []byte
	if hasGitReq {
		var payload bytes.Buffer
		payload.WriteString(longSvc)
		payload.WriteByte(' ')
		payload.WriteString(gitReqPath)
		payload.WriteByte(0)
		if hasVHost {
			payload.WriteString("host=")
			payload.WriteString(gitVHost)
			payload.WriteByte(0)
		}
		var err error
		initFrame, err = pktline.AppendDataPacket(nil, payload.Bytes())
		if err != nil {
			return fail(err.Error())
		}
	}

	return ExtCommand{
		Program:      argv[0],
		Args:         argv[1:],
		GitPath:      gitReqPath,
		HasGitPath:   hasGitReq,
		GitVHost:     gitVHost,
		HasGitVHost:  hasVHost,
		InitialFrame: initFrame,
	}, nil
}

// ExtCarrierOptions configures [NewExtCarrier].
type ExtCarrierOptions struct {
	BaseEnv    []string
	Authorizer ProgramAuthorizer
	Streamer   ProcessStreamer
}

// DefaultExtCarrierOptions returns standard [ExtCarrierOptions].
func DefaultExtCarrierOptions() ExtCarrierOptions {
	return ExtCarrierOptions{}
}

// ExtCarrier implements [Carrier] for `ext::<command>` addresses under explicit
// scheme and program permission.
type ExtCarrier struct {
	opts ExtCarrierOptions
}

// NewExtCarrier constructs an [*ExtCarrier] from opts.
func NewExtCarrier(opts ExtCarrierOptions) *ExtCarrier {
	opts.BaseEnv = slices.Clone(opts.BaseEnv)
	return &ExtCarrier{opts: opts}
}

// Open expands the `ext::` command vector, checks cancellation and program
// permission, sets `GIT_EXT_SERVICE` and `GIT_EXT_SERVICE_NOPREFIX` while
// omitting `GIT_PROTOCOL`, emits any `%G`/`%V` request packet, and returns a
// protocol-v0 [ConversationStream].
func (c *ExtCarrier) Open(ctx context.Context, req ServiceRequest) (Conversation, error) {
	if ctx == nil {
		panic("transport: nil context.Context in ExtCarrier.Open is misuse")
	}
	if err := preflightDirectCarrierRequest(req, "ext", ConversationStream, true); err != nil {
		return nil, err
	}
	addr := req.Address
	if addr.Kind() != AddressHelper || !strings.EqualFold(addr.Helper(), "ext") {
		return nil, NewCarrierFailureError("ext", ConversationStream, "open", addr.Raw(), "address is not an ext:: destination", nil)
	}
	extCmd, err := ParseExtAddress(addr.Opaque(), req.Service)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := enforceInitialPoliciesIfUnchecked(ctx, req, "ext", "ext"); err != nil {
		return nil, err
	}

	childEnv := mergeEnvOverrides(
		c.opts.BaseEnv,
		[]string{
			"GIT_EXT_SERVICE=" + string(req.Service),
			"GIT_EXT_SERVICE_NOPREFIX=" + req.Service.ShortName(),
		},
		[]string{"GIT_PROTOCOL"},
	)

	procReq := ProcessRequest{
		Program: extCmd.Program,
		Args:    extCmd.Args,
		Env:     childEnv,
		Role:    "remote-helper",
	}
	proc, err := startAuthorizedProcess(ctx, procReq, c.opts.Authorizer, c.opts.Streamer, "ext", addr.Raw())
	if err != nil {
		return nil, err
	}

	conv := newProcessStreamConversation("ext", req.Service, addr.Raw(), proc, req.Bounds, req.Events)
	if len(extCmd.InitialFrame) > 0 {
		if _, wErr := conv.Writer().Write(extCmd.InitialFrame); wErr != nil {
			_ = conv.Close()
			if errors.Is(wErr, ErrCarrierFailure) {
				return nil, wErr
			}
			return nil, NewCarrierFailureError("ext", ConversationStream, "ext-request", addr.Raw(), "failed writing %G service request", wErr)
		}
	}
	return conv, nil
}

// ParseFDAddress parses the opaque portion of `fd::in[,out][/label]` using
// ASCII whitespace-trimmed unsigned base-10 integer parsing truncated to a
// signed 32-bit integer, returning `(inFD, outFD, bidirectional, err)` and
// failing unavailable negative descriptor numbers as [*CarrierFailureError].
func ParseFDAddress(opaque string) (inFD, outFD int, bidirectional bool, err error) {
	rawAddr := "fd::" + opaque
	fail := func(reason string) (int, int, bool, error) {
		return -1, -1, false, NewCarrierFailureError("fd", ConversationStream, "fd-address", rawAddr, reason, nil)
	}
	if strings.IndexByte(opaque, 0) >= 0 {
		return fail("fd address contains NUL byte")
	}

	in32, rest, ok := parseCLocaleFDNumber(opaque)
	if !ok {
		return fail("invalid inbound descriptor syntax in fd:: address")
	}
	if rest == "" || rest[0] == '/' {
		if in32 < 0 {
			return fail(fmt.Sprintf("unavailable descriptor %d", in32))
		}
		return int(in32), int(in32), true, nil
	}
	if rest[0] != ',' {
		return fail("expected ',' or '/' after inbound descriptor in fd:: address")
	}
	out32, rest2, ok2 := parseCLocaleFDNumber(rest[1:])
	if !ok2 || (rest2 != "" && rest2[0] != '/') {
		return fail("invalid outbound descriptor syntax in fd:: address")
	}
	if in32 < 0 || out32 < 0 {
		return fail(fmt.Sprintf("unavailable descriptor (%d, %d)", in32, out32))
	}
	return int(in32), int(out32), false, nil
}

func parseCLocaleFDNumber(s string) (val int32, rest string, ok bool) {
	i := 0
	for i < len(s) && isCLocaleSpace(s[i]) {
		i++
	}
	neg := false
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		neg = (s[i] == '-')
		i++
	}
	digitStart := i
	var acc uint64
	overflow := false
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		d := uint64(s[i] - '0')
		if acc > (math.MaxUint64-d)/10 {
			overflow = true
		} else {
			acc = acc*10 + d
		}
		i++
	}
	if i == digitStart {
		return 0, "", false
	}
	// Clamp 64-bit unsigned overflow to math.MaxUint64, apply unary minus in
	// two's complement, and narrow to signed 32-bit descriptor range.
	if overflow {
		acc = math.MaxUint64
	}
	if neg {
		acc = -acc
	}
	return int32(uint32(acc)), s[i:], true
}

func isCLocaleSpace(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '\v', '\f':
		return true
	default:
		return false
	}
}

// FDStreamEndpoint describes caller-supplied read and write streams for
// [FDCarrier], leaving borrowed streams open on release while closing only
// OwnedCloser when non-nil.
type FDStreamEndpoint struct {
	Reader      io.Reader
	Writer      io.Writer
	HalfCloser  HalfCloser
	OwnedCloser io.Closer
}

// FDResolver resolves parsed descriptor numbers from an `fd::in[,out]` address
// into an [FDStreamEndpoint].
type FDResolver interface {
	ResolveFD(ctx context.Context, inFD, outFD int, bidirectional bool) (FDStreamEndpoint, error)
}

// FDResolverFunc adapts a plain function to [FDResolver].
type FDResolverFunc func(ctx context.Context, inFD, outFD int, bidirectional bool) (FDStreamEndpoint, error)

// ResolveFD invokes f(ctx, inFD, outFD, bidirectional).
func (f FDResolverFunc) ResolveFD(ctx context.Context, inFD, outFD int, bidirectional bool) (FDStreamEndpoint, error) {
	if ctx == nil {
		panic("transport: nil context.Context in FDResolverFunc.ResolveFD is misuse")
	}
	if f == nil {
		return FDStreamEndpoint{}, NewCarrierFailureError("fd", ConversationStream, "open", "", "nil FDResolverFunc", nil)
	}
	if err := ctx.Err(); err != nil {
		return FDStreamEndpoint{}, err
	}
	return f(ctx, inFD, outFD, bidirectional)
}

type oneShotFDResolver struct {
	mu       sync.Mutex
	ep       FDStreamEndpoint
	consumed bool
	closed   bool
}

func (r *oneShotFDResolver) ResolveFD(ctx context.Context, _, _ int, _ bool) (FDStreamEndpoint, error) {
	if err := ctx.Err(); err != nil {
		return FDStreamEndpoint{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return FDStreamEndpoint{}, NewCarrierFailureError("fd", ConversationStream, "open", "", "fd carrier is closed", nil)
	}
	if r.consumed {
		return FDStreamEndpoint{}, NewCarrierFailureError("fd", ConversationStream, "open", "", "one-shot fd endpoint has already been opened", nil)
	}
	r.consumed = true
	ep := r.ep
	r.ep = FDStreamEndpoint{}
	return ep, nil
}

func (r *oneShotFDResolver) Close() error {
	r.mu.Lock()
	if r.closed || r.consumed {
		r.closed = true
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	owned := r.ep.OwnedCloser
	r.ep = FDStreamEndpoint{}
	r.mu.Unlock()
	if owned != nil {
		return owned.Close()
	}
	return nil
}

// FDCarrier implements [Carrier] over caller-supplied streams (or an explicit
// descriptor resolver supplied by compatibility translation), sending no
// service handshake or version offer and leaving borrowed caller streams open
// on Close.
type FDCarrier struct {
	resolve      FDResolver
	requireFDURI bool
}

// NewFDCarrier constructs a one-shot [*FDCarrier] over borrowed caller streams
// (plus optional [FDStreamEndpoint.OwnedCloser] for resources explicitly
// transferred to the conversation or released via [FDCarrier.Close]).
func NewFDCarrier(ep FDStreamEndpoint) *FDCarrier {
	return &FDCarrier{
		resolve:      &oneShotFDResolver{ep: ep},
		requireFDURI: false,
	}
}

// NewFDResolverCarrier constructs an [*FDCarrier] that parses `fd::in[,out]`
// via [ParseFDAddress] and resolves streams via resolver.
func NewFDResolverCarrier(resolver FDResolver) *FDCarrier {
	return &FDCarrier{
		resolve:      resolver,
		requireFDURI: true,
	}
}

// Close releases any unopened [FDStreamEndpoint.OwnedCloser] held by a one-shot
// [NewFDCarrier]. Once an [FDCarrier.Open] conversation has claimed ownership
// of the endpoint, [FDCarrier.Close] is a no-op and the conversation's Close
// owns cleanup.
func (c *FDCarrier) Close() error {
	if c == nil {
		return nil
	}
	if cl, ok := c.resolve.(io.Closer); ok {
		return cl.Close()
	}
	return nil
}

func drainProcessStdoutBounded(ctx context.Context, r io.Reader, proc RunningProcess, maxBytes int64, idle time.Duration, rawDest string) error {
	wrapped, adapter := wrapStreamReaderNoAutoClose(r)
	var gate streamDeadlineGate
	stopWake := gate.installContextReadWake(ctx, wrapped)
	defer func() {
		stopWake()
		if adapter != nil && ctx.Err() != nil {
			_ = proc.Close()
			adapter.joinInFlight()
		}
	}()
	var total int64
	var scratch [4096]byte
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := readWithStreamDeadlines(wrapped, adapter, &gate, scratch[:], idle, proc, "ssh-program", ConversationStream, "probe", rawDest)
		if n > 0 {
			total += int64(n)
			if total > maxBytes {
				_ = proc.Close()
				adapter.joinInFlight()
				cerr := NewCarrierFailureError("ssh-program", ConversationStream, "probe", rawDest, "ssh -G variant probe stdout exceeded MaxResponseBytes", nil)
				cerr.Bound = CarrierLimitResponseBytes
				cerr.Limit = maxBytes
				cerr.Observed = total
				return cerr
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
	}
}

type fdConversation struct {
	meta         CarrierMetadata
	rawDest      string
	ep           FDStreamEndpoint
	reader       io.Reader
	readAdapter  *deadlineReaderAdapter
	writer       io.Writer
	writeAdapter *deadlineWriterAdapter
	bounds       CarrierBounds
	mu           sync.Mutex
	bytesRead    int64
	bytesWritten int64
	readGate     streamDeadlineGate
	writeGate    streamDeadlineGate
	closed       bool
	closeOnce    sync.Once
	closeErr     error
}

// Open validates bounds, `fd::` syntax (when using a resolver), and
// cancellation, returning a protocol-v0 [ConversationStream] that leaves
// borrowed caller streams open on release.
func (c *FDCarrier) Open(ctx context.Context, req ServiceRequest) (Conversation, error) {
	if ctx == nil {
		panic("transport: nil context.Context in FDCarrier.Open is misuse")
	}
	if c == nil {
		return nil, NewCarrierFailureError("fd", ConversationStream, "open", req.Address.Raw(), "nil FDCarrier", nil)
	}
	abortUnopened := func() {
		if !c.requireFDURI {
			_ = c.Close()
		}
	}
	requireAddr := c.requireFDURI || req.Origin.Kind != ""
	if err := preflightDirectCarrierRequest(req, "fd", ConversationStream, requireAddr); err != nil {
		abortUnopened()
		return nil, err
	}
	rawDest := req.Address.Raw()

	var (
		inFD, outFD int
		bidi        bool
	)
	if c.requireFDURI {
		addr := req.Address
		if addr.Kind() != AddressHelper || !strings.EqualFold(addr.Helper(), "fd") {
			return nil, NewCarrierFailureError("fd", ConversationStream, "open", rawDest, "address is not an fd:: destination", nil)
		}
		var err error
		inFD, outFD, bidi, err = ParseFDAddress(addr.Opaque())
		if err != nil {
			return nil, err
		}
	}

	if err := ctx.Err(); err != nil {
		abortUnopened()
		return nil, err
	}
	if err := enforceInitialPoliciesIfUnchecked(ctx, req, "fd", "fd"); err != nil {
		abortUnopened()
		return nil, err
	}

	if c.resolve == nil {
		return nil, NewCarrierFailureError("fd", ConversationStream, "open", rawDest, "nil FDResolver", nil)
	}
	if fn, ok := c.resolve.(FDResolverFunc); ok && fn == nil {
		return nil, NewCarrierFailureError("fd", ConversationStream, "open", rawDest, "nil FDResolverFunc", nil)
	}
	ep, err := c.resolve.ResolveFD(ctx, inFD, outFD, bidi)
	if err != nil {
		abortUnopened()
		if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return nil, ctx.Err()
		}
		if errors.Is(err, ErrCarrierFailure) {
			return nil, err
		}
		return nil, NewCarrierFailureError("fd", ConversationStream, "open", rawDest, "descriptor resolution failed", err)
	}
	if ep.Reader == nil || ep.Writer == nil {
		if ep.OwnedCloser != nil {
			_ = ep.OwnedCloser.Close()
		}
		return nil, NewCarrierFailureError("fd", ConversationStream, "open", rawDest, "nil fd Reader or Writer stream", nil)
	}

	wrappedR, rAdapter := wrapPersistentStreamReaderNoAutoClose(ep.Reader)
	wrappedW, wAdapter := wrapPersistentStreamWriterNoAutoClose(ep.Writer)

	return &fdConversation{
		meta: CarrierMetadata{
			Carrier:              "fd",
			Destination:          urlpolicy.RedactURL(rawDest),
			Kind:                 ConversationStream,
			Service:              req.Service,
			DiscoveredVersion:    ProtocolV0,
			HasDiscoveredVersion: true,
		},
		rawDest:      rawDest,
		ep:           ep,
		reader:       wrappedR,
		readAdapter:  rAdapter,
		writer:       wrappedW,
		writeAdapter: wAdapter,
		bounds:       req.Bounds,
	}, nil
}

func (c *fdConversation) Kind() ConversationKind    { return ConversationStream }
func (c *fdConversation) Metadata() CarrierMetadata { return c.meta }
func (c *fdConversation) Advertisement() io.Reader  { return c }
func (c *fdConversation) Reader() io.Reader         { return c }
func (c *fdConversation) Writer() io.Writer         { return c }

func (c *fdConversation) SetReadDeadline(t time.Time) error {
	rds, _ := c.reader.(pktline.ReadDeadlineSetter)
	return c.readGate.setReadDeadline(rds, t)
}

func (c *fdConversation) SetWriteDeadline(t time.Time) error {
	wds, _ := c.writer.(pktline.WriteDeadlineSetter)
	return c.writeGate.setWriteDeadline(wds, t)
}

func (c *fdConversation) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	rem := c.bounds.MaxResponseBytes - c.bytesRead
	c.mu.Unlock()

	maxRead := len(p)
	if rem <= 0 {
		maxRead = 1
	} else if int64(maxRead) > rem+1 {
		maxRead = int(rem + 1)
	}

	// Pass nil abortCloser so borrowed caller streams (and OwnedCloser until Close)
	// are NEVER closed on timeout!
	n, err := readWithStreamDeadlines(c.reader, c.readAdapter, &c.readGate, p[:maxRead], c.bounds.IdleTimeout, nil, "fd", ConversationStream, "read", c.rawDest)
	if n > 0 {
		c.mu.Lock()
		c.bytesRead += int64(n)
		total := c.bytesRead
		c.mu.Unlock()
		if total > c.bounds.MaxResponseBytes {
			cerr := NewCarrierFailureError("fd", ConversationStream, "read", c.rawDest, "fd stream response exceeded MaxResponseBytes", nil)
			cerr.Bound = CarrierLimitResponseBytes
			cerr.Limit = c.bounds.MaxResponseBytes
			cerr.Observed = total
			return 0, cerr
		}
	}
	return n, err
}

func (c *fdConversation) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	nextTotal := c.bytesWritten + int64(len(p))
	c.mu.Unlock()

	if nextTotal > c.bounds.MaxRequestBytes {
		cerr := NewCarrierFailureError("fd", ConversationStream, "write", c.rawDest, "fd stream request exceeded MaxRequestBytes", nil)
		cerr.Bound = CarrierLimitRequestBytes
		cerr.Limit = c.bounds.MaxRequestBytes
		cerr.Observed = nextTotal
		return 0, cerr
	}
	n, err := writeWithStreamDeadlines(c.writer, c.writeAdapter, &c.writeGate, p, c.bounds.IdleTimeout, nil, "fd", ConversationStream, "write", c.rawDest)
	if n > 0 {
		c.mu.Lock()
		c.bytesWritten += int64(n)
		c.mu.Unlock()
	}
	return n, err
}

func (c *fdConversation) CloseWrite() error {
	if c.ep.HalfCloser != nil {
		return c.ep.HalfCloser.CloseWrite()
	}
	if hc, ok := c.ep.Writer.(HalfCloser); ok {
		return hc.CloseWrite()
	}
	return nil
}

func (c *fdConversation) Round(ctx context.Context, _ RoundRequest) (io.ReadCloser, error) {
	if ctx == nil {
		panic("transport: nil context.Context in Conversation.Round is misuse")
	}
	return nil, NewCarrierFailureError("fd", ConversationStream, "round", c.rawDest, "stateless Round is not supported on an fd stream conversation", nil)
}

func (c *fdConversation) Close() error {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
		rds, _ := c.reader.(pktline.ReadDeadlineSetter)
		c.readGate.wakeReadNow(rds)
		wds, _ := c.writer.(pktline.WriteDeadlineSetter)
		c.writeGate.wakeWriteNow(wds)
		// Leave borrowed ep.Reader and ep.Writer open; close only OwnedCloser! Because
		// ep.Reader and ep.Writer remain caller-borrowed even when OwnedCloser != nil
		// (OwnedCloser may be an independent resource that does not unblock
		// ep.Reader/ep.Writer), stopWorker joins idle workers synchronously without
		// deadlocking on an unclosed borrowed stream.
		if c.ep.OwnedCloser != nil {
			c.closeErr = c.ep.OwnedCloser.Close()
		}
		c.readAdapter.stopWorker()
		c.writeAdapter.stopWorker()
	})
	return c.closeErr
}
