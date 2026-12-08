package ssh

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	gossh "golang.org/x/crypto/ssh"
)

// DefaultMaxConcurrentSessions is the default per-connection concurrent SSH
// `"session"` channel limit configured by [DefaultServerConnOptions].
const DefaultMaxConcurrentSessions = 16

// DefaultDrainTimeout is the default graceful drain budget configured by
// [DefaultServerConnOptions] when `ServeConn`'s context is cancelled while
// sessions are active.
const DefaultDrainTimeout = 250 * time.Millisecond

// SessionKind classifies an SSH `"session"` channel request dispatched to
// [SessionHandler].
type SessionKind uint8

const (
	// SessionExec identifies an SSH `"exec"` request carrying an explicit command line.
	SessionExec SessionKind = 1
	// SessionShell identifies an SSH `"shell"` request (such as `ssh -T git@host`).
	SessionShell SessionKind = 2
)

// Valid reports whether k is [SessionExec] or [SessionShell].
func (k SessionKind) Valid() bool {
	return k == SessionExec || k == SessionShell
}

// String returns `"exec"` or `"shell"`.
func (k SessionKind) String() string {
	switch k {
	case SessionExec:
		return "exec"
	case SessionShell:
		return "shell"
	default:
		return fmt.Sprintf("SessionKind(%d)", uint8(k))
	}
}

// ConnMetadata carries immutable post-handshake SSH connection identity,
// including a defensive deep copy of any `*gossh.Permissions` returned by
// `ServerConfig.PublicKeyCallback`, `PasswordCallback`, or `KeyboardInteractiveCallback`.
type ConnMetadata struct {
	User          string
	RemoteAddr    net.Addr
	LocalAddr     net.Addr
	SessionID     []byte
	ClientVersion []byte
	ServerVersion []byte
	Permissions   *gossh.Permissions
}

func clonePermissions(p *gossh.Permissions) *gossh.Permissions {
	if p == nil {
		return nil
	}
	out := &gossh.Permissions{}
	if p.CriticalOptions != nil {
		out.CriticalOptions = maps.Clone(p.CriticalOptions)
	}
	if p.Extensions != nil {
		out.Extensions = maps.Clone(p.Extensions)
	}
	return out
}

func cloneConnMetadata(m ConnMetadata) ConnMetadata {
	m.SessionID = slices.Clone(m.SessionID)
	m.ClientVersion = slices.Clone(m.ClientVersion)
	m.ServerVersion = slices.Clone(m.ServerVersion)
	m.Permissions = clonePermissions(m.Permissions)
	return m
}

func buildConnMetadata(srvConn *gossh.ServerConn) ConnMetadata {
	return ConnMetadata{
		User:          srvConn.User(),
		RemoteAddr:    srvConn.RemoteAddr(),
		LocalAddr:     srvConn.LocalAddr(),
		SessionID:     slices.Clone(srvConn.SessionID()),
		ClientVersion: slices.Clone(srvConn.ClientVersion()),
		ServerVersion: slices.Clone(srvConn.ServerVersion()),
		Permissions:   clonePermissions(srvConn.Permissions),
	}
}

// SessionContext carries one accepted SSH `"session"` channel and its
// pre-dispatch metadata passed to [SessionHandler.ServeSession].
type SessionContext struct {
	Conn         ConnMetadata
	Channel      gossh.Channel
	Env          map[string]string
	Command      string
	Kind         SessionKind
	PTYRequested bool
	Bounds       transport.CarrierBounds
	Events       transport.EventSink
}

// SessionHandler serves an accepted `"exec"` or `"shell"` SSH session and
// returns the exit status (`0..255`) reported to the client.
type SessionHandler interface {
	ServeSession(ctx context.Context, sess *SessionContext) (exitStatus uint32, err error)
}

// SessionHandlerFunc adapts an ordinary function to [SessionHandler].
type SessionHandlerFunc func(ctx context.Context, sess *SessionContext) (uint32, error)

// ServeSession invokes f(ctx, sess), failing with [*transport.CarrierFailureError]
// when f is nil.
func (f SessionHandlerFunc) ServeSession(ctx context.Context, sess *SessionContext) (uint32, error) {
	if ctx == nil {
		panic("transport/ssh: nil context.Context in SessionHandlerFunc.ServeSession is misuse")
	}
	if f == nil {
		return 128, transport.NewCarrierFailureError("ssh-server", transport.ConversationStream, "session", "", "nil SessionHandlerFunc", nil)
	}
	return f(ctx, sess)
}

// GitExecHandler returns a [SessionHandler] that dispatches `"exec"` sessions to
// [transport.ServeSSH] using `sess.Conn.User`, `sess.Conn.RemoteAddr`, and
// `sess.Env["GIT_PROTOCOL"]`, while rejecting interactive `"shell"` requests.
func GitExecHandler(handler transport.ServiceHandler) SessionHandler {
	if handler == nil {
		return SessionHandlerFunc(nil)
	}
	if fn, ok := handler.(transport.ServiceHandlerFunc); ok && fn == nil {
		return SessionHandlerFunc(nil)
	}
	return SessionHandlerFunc(func(ctx context.Context, sess *SessionContext) (uint32, error) {
		if sess == nil || sess.Channel == nil {
			return 128, transport.NewCarrierFailureError("ssh-server", transport.ConversationStream, "session", "", "nil SessionContext or Channel", nil)
		}
		if sess.Kind != SessionExec {
			msg := "Interactive shell access is not enabled.\n"
			_, _ = sess.Channel.Stderr().Write([]byte(msg))
			return 128, transport.NewCarrierFailureError("ssh-server", transport.ConversationStream, "shell", "", "interactive shell sessions are disabled", nil)
		}
		var peerAddr string
		if sess.Conn.RemoteAddr != nil {
			peerAddr = sess.Conn.RemoteAddr.String()
		}
		serveErr := transport.ServeSSH(ctx, sess.Channel, sess.Channel, transport.SSHServerOptions{
			CommandLine:       sess.Command,
			GitProtocolEnv:    sess.Env["GIT_PROTOCOL"],
			AuthenticatedUser: sess.Conn.User,
			PeerAddress:       peerAddr,
			Bounds:            sess.Bounds,
		}, handler, sess.Events)
		if serveErr != nil {
			_, _ = sess.Channel.Stderr().Write([]byte("fatal: " + urlpolicy.RedactInlineURLs(serveErr.Error()) + "\n"))
			return 128, serveErr
		}
		return 0, nil
	})
}

// deadlineServerChannel wraps a [gossh.Channel] with zero-goroutine-per-call
// `SetReadDeadline` and `SetWriteDeadline` support so downstream protocol
// readers/writers (including `pktline` and `lfs/ssh.ServeTransfer`) enforce idle
// and protocol deadlines natively over SSH channels without spawning per-read
// goroutines.
type deadlineServerChannel struct {
	gossh.Channel

	forceCloseConn  func()
	teardownTimeout time.Duration
	abortOnce       sync.Once

	mu                 sync.Mutex
	closed             bool
	reading            bool
	writing            bool
	readDL             time.Time
	writeDL            time.Time
	readTimedOut       bool
	writeTimedOut      bool
	stickyReadTimeout  bool
	stickyWriteTimeout bool
	readTimer          *time.Timer
	writeTimer         *time.Timer
}

func newDeadlineServerChannel(ch gossh.Channel, teardownTimeout time.Duration, forceCloseConn func()) *deadlineServerChannel {
	return &deadlineServerChannel{
		Channel:         ch,
		forceCloseConn:  forceCloseConn,
		teardownTimeout: teardownTimeout,
	}
}

// abortChannel closes the SSH channel first so sibling multiplexed channels on
// the same connection remain undisturbed when only this channel stalled; if
// `c.Channel.Close()` blocks on `ch.writeMu` behind a full TCP send buffer,
// `forceCloseConn` fires after `teardownTimeout` to break the deadlock.
func (c *deadlineServerChannel) abortChannel() {
	c.abortOnce.Do(func() {
		if c.forceCloseConn == nil {
			_ = c.Channel.Close()
			return
		}
		if c.teardownTimeout <= 0 {
			c.forceCloseConn()
			_ = c.Channel.Close()
			return
		}
		wd := time.AfterFunc(c.teardownTimeout, c.forceCloseConn)
		_ = c.Channel.Close()
		wd.Stop()
	})
}

func (c *deadlineServerChannel) SetReadDeadline(t time.Time) error {
	var abort bool
	c.mu.Lock()
	c.readDL = t
	c.readTimedOut = false
	if c.reading && !c.closed {
		if t.IsZero() {
			if c.readTimer != nil {
				c.readTimer.Stop()
			}
		} else if d := time.Until(t); d <= 0 {
			c.readTimedOut = true
			c.stickyReadTimeout = true
			if c.readTimer != nil {
				c.readTimer.Stop()
			}
			abort = true
		} else {
			c.armReadTimerLocked(d)
		}
	}
	c.mu.Unlock()
	if abort {
		c.abortChannel()
	}
	return nil
}

func (c *deadlineServerChannel) SetWriteDeadline(t time.Time) error {
	var abort bool
	c.mu.Lock()
	c.writeDL = t
	c.writeTimedOut = false
	if c.writing && !c.closed {
		if t.IsZero() {
			if c.writeTimer != nil {
				c.writeTimer.Stop()
			}
		} else if d := time.Until(t); d <= 0 {
			c.writeTimedOut = true
			c.stickyWriteTimeout = true
			if c.writeTimer != nil {
				c.writeTimer.Stop()
			}
			abort = true
		} else {
			c.armWriteTimerLocked(d)
		}
	}
	c.mu.Unlock()
	if abort {
		c.abortChannel()
	}
	return nil
}

func (c *deadlineServerChannel) armReadTimerLocked(d time.Duration) {
	if c.readTimer == nil {
		c.readTimer = time.AfterFunc(d, c.onReadTimeout)
	} else {
		c.readTimer.Reset(d)
	}
}

func (c *deadlineServerChannel) armWriteTimerLocked(d time.Duration) {
	if c.writeTimer == nil {
		c.writeTimer = time.AfterFunc(d, c.onWriteTimeout)
	} else {
		c.writeTimer.Reset(d)
	}
}

func (c *deadlineServerChannel) onReadTimeout() {
	c.mu.Lock()
	if !c.reading || c.closed || c.readDL.IsZero() {
		c.mu.Unlock()
		return
	}
	if d := time.Until(c.readDL); d > 0 {
		c.readTimer.Reset(d)
		c.mu.Unlock()
		return
	}
	c.readTimedOut = true
	c.stickyReadTimeout = true
	c.mu.Unlock()
	c.abortChannel()
}

func (c *deadlineServerChannel) onWriteTimeout() {
	c.mu.Lock()
	if !c.writing || c.closed || c.writeDL.IsZero() {
		c.mu.Unlock()
		return
	}
	if d := time.Until(c.writeDL); d > 0 {
		c.writeTimer.Reset(d)
		c.mu.Unlock()
		return
	}
	c.writeTimedOut = true
	c.stickyWriteTimeout = true
	c.mu.Unlock()
	c.abortChannel()
}

func (c *deadlineServerChannel) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c.mu.Lock()
	if c.stickyReadTimeout {
		c.mu.Unlock()
		return 0, sshDeadlineTimeoutError{}
	}
	if c.closed {
		c.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	if !c.readDL.IsZero() {
		d := time.Until(c.readDL)
		if d <= 0 {
			c.mu.Unlock()
			return 0, sshDeadlineTimeoutError{}
		}
		c.armReadTimerLocked(d)
	}
	c.reading = true
	c.readTimedOut = false
	c.mu.Unlock()

	n, err := c.Channel.Read(p)

	c.mu.Lock()
	c.reading = false
	if c.readTimer != nil {
		c.readTimer.Stop()
	}
	timedOut := c.readTimedOut || c.stickyReadTimeout
	c.mu.Unlock()

	if timedOut && err != nil {
		return n, sshDeadlineTimeoutError{}
	}
	return n, err
}

func (c *deadlineServerChannel) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c.mu.Lock()
	if c.stickyWriteTimeout {
		c.mu.Unlock()
		return 0, sshDeadlineTimeoutError{}
	}
	if c.closed {
		c.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	if !c.writeDL.IsZero() {
		d := time.Until(c.writeDL)
		if d <= 0 {
			c.mu.Unlock()
			return 0, sshDeadlineTimeoutError{}
		}
		c.armWriteTimerLocked(d)
	}
	c.writing = true
	c.writeTimedOut = false
	c.mu.Unlock()

	n, err := c.Channel.Write(p)

	c.mu.Lock()
	c.writing = false
	if c.writeTimer != nil {
		c.writeTimer.Stop()
	}
	timedOut := c.writeTimedOut || c.stickyWriteTimeout
	c.mu.Unlock()

	if timedOut && err != nil {
		return n, sshDeadlineTimeoutError{}
	}
	return n, err
}

func (c *deadlineServerChannel) Close() error {
	c.mu.Lock()
	c.closed = true
	if c.readTimer != nil {
		c.readTimer.Stop()
	}
	if c.writeTimer != nil {
		c.writeTimer.Stop()
	}
	c.mu.Unlock()
	if c.forceCloseConn != nil && c.teardownTimeout > 0 {
		wd := time.AfterFunc(c.teardownTimeout, c.forceCloseConn)
		err := c.Channel.Close()
		wd.Stop()
		return err
	}
	return c.Channel.Close()
}

// ServerConnOptions configures [ServeConn] for serving Git, LFS, and custom SSH
// `"session"` channels over an accepted [net.Conn] using
// golang.org/x/crypto/ssh.
type ServerConnOptions struct {
	ServerConfig          *gossh.ServerConfig
	AcceptedEnv           []string
	Bounds                transport.CarrierBounds
	MaxConcurrentSessions int
	DrainTimeout          time.Duration
	OnHandshake           func(ctx context.Context, meta ConnMetadata) (context.Context, error)
	Handler               SessionHandler
	Events                transport.EventSink
}

// DefaultServerConnOptions returns [ServerConnOptions] accepting `GIT_PROTOCOL`
// environment requests, [DefaultMaxConcurrentSessions] concurrent channels,
// [DefaultDrainTimeout] graceful drain budget, and [transport.DefaultCarrierBounds].
func DefaultServerConnOptions() ServerConnOptions {
	return ServerConnOptions{
		AcceptedEnv:           []string{"GIT_PROTOCOL"},
		Bounds:                transport.DefaultCarrierBounds(),
		MaxConcurrentSessions: DefaultMaxConcurrentSessions,
		DrainTimeout:          DefaultDrainTimeout,
	}
}

type sshEnvPayload struct {
	Name  string
	Value string
}

type sshExecPayload struct {
	Command string
}

type sshExitStatusPayload struct {
	Status uint32
}

// ServeConn performs an SSH server handshake on conn and dispatches accepted
// `"session"` (`"exec"` and `"shell"`) channels to `opts.Handler`.
//
// For Git-only servers, wrap a [transport.ServiceHandler] via [GitExecHandler].
func ServeConn(ctx context.Context, conn net.Conn, opts ServerConnOptions) error {
	if ctx == nil {
		panic("transport/ssh: nil context.Context in ServeConn is misuse")
	}
	if err := transport.ValidateCarrierBounds(opts.Bounds, "ssh-server", "preflight", ""); err != nil {
		return err
	}
	if conn == nil || opts.ServerConfig == nil || opts.Handler == nil {
		return transport.NewCarrierFailureError("ssh-server", transport.ConversationStream, "preflight", "", "nil conn, ServerConfig, or Handler", nil)
	}
	if fn, ok := opts.Handler.(SessionHandlerFunc); ok && fn == nil {
		return transport.NewCarrierFailureError("ssh-server", transport.ConversationStream, "preflight", "", "nil SessionHandlerFunc", nil)
	}
	if opts.MaxConcurrentSessions <= 0 {
		return transport.NewCarrierFailureError("ssh-server", transport.ConversationStream, "preflight", "", "non-positive MaxConcurrentSessions", nil)
	}
	if opts.DrainTimeout < 0 {
		return transport.NewCarrierFailureError("ssh-server", transport.ConversationStream, "preflight", "", "negative DrainTimeout", nil)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if opts.Bounds.IdleTimeout == 0 {
		_ = conn.Close()
		cerr := transport.NewCarrierFailureError("ssh-server", transport.ConversationStream, "open", "", "SSH server IdleTimeout is zero", nil)
		cerr.Bound = transport.CarrierLimitIdle
		cerr.IdleBound = 0
		return cerr
	}

	stopHandshakeCancel := context.AfterFunc(ctx, func() {
		_ = conn.Close()
	})

	var hsTimedOut atomic.Bool
	hsTimer := time.AfterFunc(opts.Bounds.IdleTimeout, func() {
		hsTimedOut.Store(true)
		_ = conn.Close()
	})
	_ = conn.SetDeadline(time.Now().Add(opts.Bounds.IdleTimeout))
	srvConn, chans, reqs, err := gossh.NewServerConn(conn, opts.ServerConfig)
	hsTimer.Stop()
	stopHandshakeCancel()
	_ = conn.SetDeadline(time.Time{})
	if err != nil {
		_ = conn.Close()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if hsTimedOut.Load() {
			cerr := transport.NewCarrierFailureError("ssh-server", transport.ConversationStream, "handshake", "", "SSH server handshake timed out", err)
			cerr.Bound = transport.CarrierLimitIdle
			cerr.IdleBound = opts.Bounds.IdleTimeout
			return cerr
		}
		return transport.NewCarrierFailureError("ssh-server", transport.ConversationStream, "handshake", "", "SSH server handshake failed", err)
	}

	connMeta := buildConnMetadata(srvConn)
	connCtx := ctx
	if opts.OnHandshake != nil {
		nextCtx, hsHookErr := opts.OnHandshake(ctx, cloneConnMetadata(connMeta))
		if hsHookErr != nil {
			_ = srvConn.Close()
			_ = conn.Close()
			if ctx.Err() != nil && (errors.Is(hsHookErr, context.Canceled) || errors.Is(hsHookErr, context.DeadlineExceeded)) {
				return ctx.Err()
			}
			if errors.Is(hsHookErr, transport.ErrCarrierFailure) || errors.Is(hsHookErr, transport.ErrRequestDenied) {
				return hsHookErr
			}
			return transport.NewCarrierFailureError("ssh-server", transport.ConversationStream, "handshake", "", hsHookErr.Error(), hsHookErr)
		}
		if nextCtx != nil {
			connCtx = nextCtx
		}
	}

	var bgWg sync.WaitGroup
	bgWg.Add(1)
	go func() {
		defer bgWg.Done()
		gossh.DiscardRequests(reqs)
	}()

	allowedEnv := make(map[string]struct{}, len(opts.AcceptedEnv))
	for _, name := range opts.AcceptedEnv {
		if name != "" {
			allowedEnv[name] = struct{}{}
		}
	}

	var firstErrMu sync.Mutex
	var firstErr error
	recordErr := func(e error) {
		if e == nil {
			return
		}
		firstErrMu.Lock()
		if firstErr == nil {
			firstErr = e
		}
		firstErrMu.Unlock()
	}

	var (
		activeSessions   atomic.Int32
		lastActivityNano atomic.Int64
		sessionWg        sync.WaitGroup
		drainTriggered   bool
		forceCloseOnce   sync.Once
	)
	lastActivityNano.Store(time.Now().UnixNano())
	forceCloseConn := func() {
		forceCloseOnce.Do(func() {
			_ = conn.Close()
			_ = srvConn.Close()
		})
	}
	teardownTimeout := min(opts.Bounds.IdleTimeout, cmp.Or(opts.DrainTimeout, DefaultDrainTimeout))

	tryAcquireSessionSlot := func() bool {
		limit := int32(opts.MaxConcurrentSessions)
		if limit <= 0 {
			return false
		}
		for {
			cur := activeSessions.Load()
			if cur >= limit {
				return false
			}
			if activeSessions.CompareAndSwap(cur, cur+1) {
				lastActivityNano.Store(time.Now().UnixNano())
				return true
			}
		}
	}
	releaseSessionSlot := func() {
		lastActivityNano.Store(time.Now().UnixNano())
		activeSessions.Add(-1)
	}

	idleChanTimer := time.NewTimer(opts.Bounds.IdleTimeout)
	defer idleChanTimer.Stop()
	nextIdleWait := opts.Bounds.IdleTimeout

acceptLoop:
	for {
		if !idleChanTimer.Stop() {
			select {
			case <-idleChanTimer.C:
			default:
			}
		}
		idleChanTimer.Reset(nextIdleWait)
		nextIdleWait = opts.Bounds.IdleTimeout

		select {
		case newCh, ok := <-chans:
			if !ok {
				break acceptLoop
			}
			lastActivityNano.Store(time.Now().UnixNano())
			if newCh.ChannelType() != "session" {
				_ = newCh.Reject(gossh.UnknownChannelType, "unsupported channel type")
				continue
			}
			if !tryAcquireSessionSlot() {
				_ = newCh.Reject(gossh.ResourceShortage, "maximum concurrent SSH sessions reached")
				continue
			}
			ch, chReqs, accErr := newCh.Accept()
			if accErr != nil {
				releaseSessionSlot()
				recordErr(accErr)
				continue
			}
			sessionWg.Add(1)
			go func(ch gossh.Channel, chReqs <-chan *gossh.Request) {
				defer sessionWg.Done()
				defer releaseSessionSlot()
				wrappedCh := newDeadlineServerChannel(ch, teardownTimeout, forceCloseConn)
				defer func() { _ = wrappedCh.Close() }()

				var (
					envVars            map[string]string
					ptyRequested       bool
					preExecHeaderBytes int64
				)
				reqIdle := time.NewTimer(opts.Bounds.IdleTimeout)
				defer reqIdle.Stop()

				startRemainingReqDrain := func() {
					bgWg.Add(1)
					go func() {
						defer bgWg.Done()
						gossh.DiscardRequests(chReqs)
					}()
				}

				dispatchSession := func(kind SessionKind, cmd string) {
					startRemainingReqDrain()
					sess := &SessionContext{
						Conn:         cloneConnMetadata(connMeta),
						Channel:      wrappedCh,
						Env:          envVars,
						Command:      cmd,
						Kind:         kind,
						PTYRequested: ptyRequested,
						Bounds:       opts.Bounds,
						Events:       opts.Events,
					}
					exitStatus, serveErr := opts.Handler.ServeSession(connCtx, sess)
					if serveErr != nil {
						if exitStatus == 0 {
							exitStatus = 128
						}
						recordErr(serveErr)
					}
					var tdTimer *time.Timer
					if teardownTimeout > 0 {
						tdTimer = time.AfterFunc(teardownTimeout, forceCloseConn)
					}
					_ = wrappedCh.CloseWrite()
					_, _ = wrappedCh.SendRequest("exit-status", false, gossh.Marshal(&sshExitStatusPayload{Status: exitStatus}))
					if tdTimer != nil {
						tdTimer.Stop()
					}
				}

				for {
					var (
						req *gossh.Request
						rOK bool
					)
					select {
					case req, rOK = <-chReqs:
						if !reqIdle.Stop() {
							select {
							case <-reqIdle.C:
							default:
							}
						}
						if rOK {
							reqIdle.Reset(opts.Bounds.IdleTimeout)
						}
					case <-reqIdle.C:
						startRemainingReqDrain()
						cerr := transport.NewCarrierFailureError("ssh-server", transport.ConversationStream, "exec", "", "SSH session timed out waiting for exec or shell request", nil)
						cerr.Bound = transport.CarrierLimitIdle
						cerr.IdleBound = opts.Bounds.IdleTimeout
						recordErr(cerr)
						return
					case <-connCtx.Done():
						startRemainingReqDrain()
						recordErr(connCtx.Err())
						return
					}
					if !rOK {
						return
					}

					if req.Type != "exec" && req.Type != "shell" {
						preExecHeaderBytes += max(int64(len(req.Type)+len(req.Payload)), 1)
						if preExecHeaderBytes > int64(opts.Bounds.MaxHeaderBytes) {
							if req.WantReply {
								_ = req.Reply(false, nil)
							}
							startRemainingReqDrain()
							cerr := transport.NewCarrierFailureError("ssh-server", transport.ConversationStream, "session", "", "SSH pre-exec channel requests exceeded MaxHeaderBytes", nil)
							cerr.Bound = transport.CarrierLimitHeaderBytes
							cerr.Limit = int64(opts.Bounds.MaxHeaderBytes)
							cerr.Observed = preExecHeaderBytes
							recordErr(cerr)
							return
						}
					}

					switch req.Type {
					case "env":
						var env sshEnvPayload
						if uErr := gossh.Unmarshal(req.Payload, &env); uErr != nil {
							if req.WantReply {
								_ = req.Reply(false, nil)
							}
							continue
						}
						if _, ok := allowedEnv[env.Name]; ok {
							if envVars == nil {
								envVars = make(map[string]string, 1)
							}
							envVars[env.Name] = env.Value
							if req.WantReply {
								_ = req.Reply(true, nil)
							}
						} else if req.WantReply {
							_ = req.Reply(false, nil)
						}

					case "pty-req":
						ptyRequested = true
						if req.WantReply {
							_ = req.Reply(false, nil)
						}

					case "exec":
						reqIdle.Stop()
						var execReq sshExecPayload
						if uErr := gossh.Unmarshal(req.Payload, &execReq); uErr != nil {
							if req.WantReply {
								_ = req.Reply(false, nil)
							}
							startRemainingReqDrain()
							recordErr(transport.NewCarrierFailureError("ssh-server", transport.ConversationStream, "exec", "", "malformed SSH exec request payload", uErr))
							return
						}
						if req.WantReply {
							_ = req.Reply(true, nil)
						}
						dispatchSession(SessionExec, execReq.Command)
						return

					case "shell":
						reqIdle.Stop()
						if req.WantReply {
							_ = req.Reply(true, nil)
						}
						dispatchSession(SessionShell, "")
						return

					default:
						if req.WantReply {
							_ = req.Reply(false, nil)
						}
					}
				}
			}(ch, chReqs)

		case <-idleChanTimer.C:
			if activeSessions.Load() == 0 {
				elapsed := time.Since(time.Unix(0, lastActivityNano.Load()))
				if elapsed < opts.Bounds.IdleTimeout {
					nextIdleWait = opts.Bounds.IdleTimeout - elapsed
					continue
				}
				cerr := transport.NewCarrierFailureError("ssh-server", transport.ConversationStream, "channel", "", "SSH server timed out waiting for session channel", nil)
				cerr.Bound = transport.CarrierLimitIdle
				cerr.IdleBound = opts.Bounds.IdleTimeout
				recordErr(cerr)
				forceCloseConn()
				break acceptLoop
			}

		case <-connCtx.Done():
			recordErr(connCtx.Err())
			drainTriggered = true
			break acceptLoop
		}
	}

	if drainTriggered && activeSessions.Load() > 0 {
		grace := min(opts.DrainTimeout, opts.Bounds.IdleTimeout)
		if grace <= 0 {
			forceCloseConn()
			sessionWg.Wait()
		} else {
			watchdog := time.AfterFunc(grace, forceCloseConn)
			sessionWg.Wait()
			watchdog.Stop()
		}
	} else {
		if drainTriggered {
			forceCloseConn()
		}
		sessionWg.Wait()
	}

	forceCloseConn()
	bgWg.Wait()
	return firstErr
}
