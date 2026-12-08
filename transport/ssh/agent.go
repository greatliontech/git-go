package ssh

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	gossh "golang.org/x/crypto/ssh"
	sshagent "golang.org/x/crypto/ssh/agent"
)

const defaultAgentIdleTimeout = 30 * time.Second

// AgentDialer opens a bidirectional connection to an SSH authentication agent
// without reading ambient environment variables in Tier 1.
type AgentDialer interface {
	OpenAgent(ctx context.Context) (io.ReadWriteCloser, error)
}

// AgentDialerFunc adapts a plain function to [AgentDialer].
type AgentDialerFunc func(ctx context.Context) (io.ReadWriteCloser, error)

// OpenAgent invokes f(ctx), failing with [*AgentError] when f is nil.
func (f AgentDialerFunc) OpenAgent(ctx context.Context) (io.ReadWriteCloser, error) {
	if ctx == nil {
		panic("transport/ssh: nil context.Context in AgentDialerFunc.OpenAgent is misuse")
	}
	if f == nil {
		return nil, &AgentError{
			Op:     "open",
			Reason: "nil AgentDialerFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx)
}

// UnixAgentDialer returns an [AgentDialer] that opens Unix-domain stream
// connections to the SSH authentication agent listening at socketPath without
// reading ambient environment variables. Dial failures on non-cancelled
// contexts wrap into [*AgentError].
func UnixAgentDialer(socketPath string) AgentDialer {
	return AgentDialerFunc(func(ctx context.Context) (io.ReadWriteCloser, error) {
		var d net.Dialer
		conn, err := d.DialContext(ctx, "unix", socketPath)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, &AgentError{
				Op:     "open",
				Reason: err.Error(),
				Cause:  err,
			}
		}
		return conn, nil
	})
}

func wrapAgentErr(op string, err error) error {
	var agErr *AgentError
	if errors.As(err, &agErr) {
		return err
	}
	return &AgentError{Op: op, Reason: err.Error(), Cause: err}
}

// deadlineTrackingRW adapts an io.ReadWriteCloser to a plain io.ReadWriter so
// single-RPC sshagent clients run synchronously without spawning a pipeline
// goroutine, while recording I/O timeout errors before sshagent formats them
// into plain strings.
type deadlineTrackingRW struct {
	rw       io.ReadWriter
	timedOut atomic.Bool
}

func (d *deadlineTrackingRW) Read(p []byte) (int, error) {
	n, err := d.rw.Read(p)
	d.timedOut.Store(err != nil && n < len(p) && isTimeoutError(err))
	return n, err
}

func (d *deadlineTrackingRW) Write(p []byte) (int, error) {
	n, err := d.rw.Write(p)
	d.timedOut.Store(err != nil && n < len(p) && isTimeoutError(err))
	return n, err
}

func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var te interface{ Timeout() bool }
	return errors.As(err, &te) && te.Timeout()
}

func applyContextDeadline(ctx context.Context, rwc io.ReadWriteCloser) bool {
	dl, ok := ctx.Deadline()
	if !ok {
		return false
	}
	setter, hasDL := rwc.(interface{ SetDeadline(time.Time) error })
	if !hasDL {
		return false
	}
	return setter.SetDeadline(dl) == nil
}

func callerOwnsDeadline(parent, derived context.Context) bool {
	parentDL, hasParent := parent.Deadline()
	if !hasParent {
		return false
	}
	derivedDL, hasDerived := derived.Deadline()
	return hasDerived && !derivedDL.Before(parentDL)
}

// classifyDerivedAgentErr classifies an error from an RPC bound to
// derived = context.WithTimeout(parent, idleTimeout), called before derived's
// cancel func runs. Caller cancellation or a caller-owned deadline returns the
// bare context error; an idle-timeout expiry while parent is live wraps
// context.DeadlineExceeded into *AgentError.
func classifyDerivedAgentErr(parent, derived context.Context, op string, err error, timedOut bool) error {
	if pErr := parent.Err(); pErr != nil {
		return pErr
	}
	if dErr := derived.Err(); dErr != nil {
		if errors.Is(dErr, context.Canceled) || callerOwnsDeadline(parent, derived) {
			return dErr
		}
		return wrapAgentErr(op, dErr)
	}
	if timedOut || isTimeoutError(err) {
		if callerOwnsDeadline(parent, derived) {
			return context.DeadlineExceeded
		}
		return wrapAgentErr(op, context.DeadlineExceeded)
	}
	return wrapAgentErr(op, err)
}

// AgentAuthOptions configures SSH agent authentication via [AgentSigners] and
// [NewAgentAuthProvider], paired with [DefaultAgentAuthOptions].
type AgentAuthOptions struct {
	Dialer      AgentDialer
	IdleTimeout time.Duration
}

// DefaultAgentAuthOptions returns standard [AgentAuthOptions] with a 30-second
// per-RPC `IdleTimeout`.
func DefaultAgentAuthOptions() AgentAuthOptions {
	return AgentAuthOptions{
		IdleTimeout: defaultAgentIdleTimeout,
	}
}

type dialerBoundSigner struct {
	ctx         context.Context
	dialer      AgentDialer
	idleTimeout time.Duration
	pub         gossh.PublicKey
}

func (s *dialerBoundSigner) PublicKey() gossh.PublicKey {
	return s.pub
}

func (s *dialerBoundSigner) Sign(randReader io.Reader, data []byte) (*gossh.Signature, error) {
	return s.SignWithAlgorithm(randReader, data, "")
}

func (s *dialerBoundSigner) SignWithAlgorithm(_ io.Reader, data []byte, algorithm string) (*gossh.Signature, error) {
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	if s.idleTimeout <= 0 {
		return nil, &AgentError{Op: "sign", Reason: "zero or negative agent IdleTimeout permits no waiting"}
	}
	rpcCtx, cancel := context.WithTimeout(s.ctx, s.idleTimeout)
	defer cancel()

	_, rpcHasDL := rpcCtx.Deadline()
	rwc, err := s.dialer.OpenAgent(rpcCtx)
	if err != nil {
		return nil, classifyDerivedAgentErr(s.ctx, rpcCtx, "open", err, rpcHasDL && isTimeoutError(err))
	}
	stopCancel := context.AfterFunc(rpcCtx, func() {
		_ = rwc.Close()
	})
	defer func() {
		stopCancel()
		_ = rwc.Close()
	}()
	hasDeadline := applyContextDeadline(rpcCtx, rwc)
	tracked := &deadlineTrackingRW{rw: rwc}

	ag := sshagent.NewClient(tracked)
	var flags sshagent.SignatureFlags
	switch algorithm {
	case gossh.KeyAlgoRSASHA256, gossh.CertAlgoRSASHA256v01:
		flags = sshagent.SignatureFlagRsaSha256
	case gossh.KeyAlgoRSASHA512, gossh.CertAlgoRSASHA512v01:
		flags = sshagent.SignatureFlagRsaSha512
	}
	var (
		sig  *gossh.Signature
		sErr error
	)
	if flags != 0 {
		sig, sErr = ag.SignWithFlags(s.pub, data, flags)
	} else {
		sig, sErr = ag.Sign(s.pub, data)
	}
	if sErr != nil {
		return nil, classifyDerivedAgentErr(s.ctx, rpcCtx, "sign", sErr, hasDeadline && tracked.timedOut.Load())
	}
	return sig, nil
}

// ListAgentPublicKeys connects through dialer, enumerates all public keys
// currently held by the SSH agent, and closes the agent connection before
// returning (interrupting stalled agent reads immediately on ctx cancellation).
func ListAgentPublicKeys(ctx context.Context, dialer AgentDialer) ([]gossh.PublicKey, error) {
	if ctx == nil {
		panic("transport/ssh: nil context.Context in ListAgentPublicKeys is misuse")
	}
	if dialer == nil {
		return nil, &AgentError{Op: "list", Reason: "nil AgentDialer"}
	}
	if fn, ok := dialer.(AgentDialerFunc); ok && fn == nil {
		return nil, &AgentError{Op: "list", Reason: "nil AgentDialerFunc"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	_, ctxHasDL := ctx.Deadline()
	rwc, err := dialer.OpenAgent(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if ctxHasDL && isTimeoutError(err) {
			return nil, context.DeadlineExceeded
		}
		return nil, wrapAgentErr("open", err)
	}
	stopCancel := context.AfterFunc(ctx, func() {
		_ = rwc.Close()
	})
	defer func() {
		stopCancel()
		_ = rwc.Close()
	}()
	hasDeadline := applyContextDeadline(ctx, rwc)
	tracked := &deadlineTrackingRW{rw: rwc}

	ag := sshagent.NewClient(tracked)
	keys, lErr := ag.List()
	if lErr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if hasDeadline && tracked.timedOut.Load() {
			return nil, context.DeadlineExceeded
		}
		return nil, &AgentError{Op: "list", Reason: lErr.Error(), Cause: lErr}
	}
	out := make([]gossh.PublicKey, 0, len(keys))
	for _, k := range keys {
		pub, pErr := gossh.ParsePublicKey(k.Marshal())
		if pErr != nil {
			return nil, &AgentError{Op: "parse-key", Reason: pErr.Error(), Cause: pErr}
		}
		out = append(out, pub)
	}
	return out, nil
}

// AgentSigners enumerates public keys from opts.Dialer under a bounded
// `opts.IdleTimeout` RPC and returns dialer-bound [gossh.Signer] handles whose
// individual signing RPCs each open and close their own bounded agent stream.
//
// When the agent is reachable and currently holds zero identities, AgentSigners
// returns `(nil, nil)`.
func AgentSigners(ctx context.Context, opts AgentAuthOptions) ([]gossh.Signer, error) {
	if ctx == nil {
		panic("transport/ssh: nil context.Context in AgentSigners is misuse")
	}
	if opts.Dialer == nil {
		return nil, &AgentError{Op: "auth", Reason: "nil AgentAuthOptions.Dialer"}
	}
	if fn, ok := opts.Dialer.(AgentDialerFunc); ok && fn == nil {
		return nil, &AgentError{Op: "auth", Reason: "nil AgentDialerFunc"}
	}
	if opts.IdleTimeout < 0 {
		return nil, &AgentError{Op: "auth", Reason: "negative AgentAuthOptions.IdleTimeout"}
	}
	if opts.IdleTimeout == 0 {
		return nil, &AgentError{Op: "auth", Reason: "zero AgentAuthOptions.IdleTimeout permits no waiting"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	listCtx, cancelList := context.WithTimeout(ctx, opts.IdleTimeout)
	pubs, err := ListAgentPublicKeys(listCtx, opts.Dialer)
	if err != nil {
		classified := classifyDerivedAgentErr(ctx, listCtx, "list", err, false)
		cancelList()
		return nil, classified
	}
	cancelList()
	if len(pubs) == 0 {
		return nil, nil
	}
	signers := make([]gossh.Signer, 0, len(pubs))
	for _, pub := range pubs {
		signers = append(signers, &dialerBoundSigner{
			ctx:         ctx,
			dialer:      opts.Dialer,
			idleTimeout: opts.IdleTimeout,
			pub:         pub,
		})
	}
	return signers, nil
}

// NewAgentAuthProvider returns an [AuthProvider] backed by an [AgentDialer].
// Every key-enumeration and signing exchange opens and closes its own bounded
// agent stream so no background agent descriptor outlives an SSH handshake.
func NewAgentAuthProvider(opts AgentAuthOptions) AuthProvider {
	return AuthProviderFunc(func(ctx context.Context, _ AuthRequest) ([]gossh.AuthMethod, error) {
		signers, err := AgentSigners(ctx, opts)
		if err != nil {
			return nil, err
		}
		if len(signers) == 0 {
			return nil, &AgentError{Op: "list", Reason: "ssh agent holds no identities"}
		}
		return []gossh.AuthMethod{newPublicKeysAuthMethod(signers, nil)}, nil
	})
}

type mutexAgentSigner struct {
	mu    *sync.Mutex
	inner gossh.Signer
}

func (s *mutexAgentSigner) PublicKey() gossh.PublicKey {
	return s.inner.PublicKey()
}

func (s *mutexAgentSigner) Sign(r io.Reader, data []byte) (*gossh.Signature, error) {
	if r == nil {
		r = rand.Reader
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sig, err := s.inner.Sign(r, data)
	if err != nil {
		return nil, &AgentError{Op: "sign", Reason: err.Error(), Cause: err}
	}
	return sig, nil
}

func (s *mutexAgentSigner) SignWithAlgorithm(r io.Reader, data []byte, algorithm string) (*gossh.Signature, error) {
	if r == nil {
		r = rand.Reader
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if algSigner, ok := s.inner.(gossh.AlgorithmSigner); ok && algorithm != "" {
		sig, err := algSigner.SignWithAlgorithm(r, data, algorithm)
		if err != nil {
			return nil, &AgentError{Op: "sign", Reason: err.Error(), Cause: err}
		}
		return sig, nil
	}
	sig, err := s.inner.Sign(r, data)
	if err != nil {
		return nil, &AgentError{Op: "sign", Reason: err.Error(), Cause: err}
	}
	return sig, nil
}

// NewInMemoryAgentAuthProvider adapts an in-process [sshagent.Agent] (such as
// [sshagent.NewKeyring]) into a concurrency-safe [AuthProvider].
func NewInMemoryAgentAuthProvider(ag sshagent.Agent) AuthProvider {
	var mu sync.Mutex
	return AuthProviderFunc(func(ctx context.Context, _ AuthRequest) ([]gossh.AuthMethod, error) {
		if ag == nil {
			return nil, &AgentError{Op: "auth", Reason: "nil ssh/agent.Agent"}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		mu.Lock()
		rawSigners, err := ag.Signers()
		mu.Unlock()
		if err != nil {
			return nil, &AgentError{Op: "signers", Reason: err.Error(), Cause: err}
		}
		if len(rawSigners) == 0 {
			return nil, &AgentError{Op: "signers", Reason: "ssh agent holds no identities"}
		}
		wrapped := make([]gossh.Signer, 0, len(rawSigners))
		for _, rs := range rawSigners {
			wrapped = append(wrapped, &mutexAgentSigner{mu: &mu, inner: rs})
		}
		return []gossh.AuthMethod{newPublicKeysAuthMethod(wrapped, nil)}, nil
	})
}
