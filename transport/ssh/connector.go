package ssh

import (
	"cmp"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	gossh "golang.org/x/crypto/ssh"
)

// DefaultPort is the standard TCP port for SSH connections when no explicit
// port is present in an SSH URL or bracketed SCP address.
const DefaultPort = 22

// Dialer opens an underlying stream connection for an SSH handshake.
type Dialer interface {
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
}

// DialerFunc adapts a plain function to [Dialer].
type DialerFunc func(ctx context.Context, network, address string) (net.Conn, error)

// DialContext invokes f(ctx, network, address), failing with [*transport.CarrierFailureError]
// when f is nil.
func (f DialerFunc) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if ctx == nil {
		panic("transport/ssh: nil context.Context in DialerFunc.DialContext is misuse")
	}
	if f == nil {
		return nil, transport.NewCarrierFailureError("ssh", transport.ConversationStream, "dial", address, "nil ssh.DialerFunc", nil)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, network, address)
}

// HostKeyCheckRequest carries the peer identity and presented server host key
// passed to [HostKeyVerifier] during an SSH handshake.
type HostKeyCheckRequest struct {
	Host       string
	Port       int
	RemoteAddr net.Addr
	PublicKey  gossh.PublicKey
	Address    transport.Address
}

// HostKeyVerifier decides whether an SSH server's presented host key is
// accepted before any Git service channel is opened.
type HostKeyVerifier interface {
	VerifyHostKey(ctx context.Context, req HostKeyCheckRequest) error
}

// HostKeyVerifierFunc adapts a plain function to [HostKeyVerifier]. A nil
// function always rejects the peer's host key.
type HostKeyVerifierFunc func(ctx context.Context, req HostKeyCheckRequest) error

// VerifyHostKey invokes f(ctx, req), rejecting when f is nil.
func (f HostKeyVerifierFunc) VerifyHostKey(ctx context.Context, req HostKeyCheckRequest) error {
	if ctx == nil {
		panic("transport/ssh: nil context.Context in HostKeyVerifierFunc.VerifyHostKey is misuse")
	}
	if f == nil {
		return &HostKeyRejectedError{
			Host:   req.Host,
			Reason: "nil HostKeyVerifierFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return f(ctx, req)
}

// PinnedHostKeysVerifier returns a [HostKeyVerifier] that accepts a peer host
// key only when its wire-encoded public key matches one of allowedKeys in
// constant time. An empty allowedKeys list rejects every host key.
func PinnedHostKeysVerifier(allowedKeys ...gossh.PublicKey) HostKeyVerifier {
	encoded := make([][]byte, 0, len(allowedKeys))
	for _, k := range allowedKeys {
		if k != nil {
			encoded = append(encoded, slices.Clone(k.Marshal()))
		}
	}
	return HostKeyVerifierFunc(func(_ context.Context, req HostKeyCheckRequest) error {
		if req.PublicKey == nil {
			return &HostKeyRejectedError{
				Host:   req.Host,
				Reason: "missing peer host public key",
			}
		}
		got := req.PublicKey.Marshal()
		for _, want := range encoded {
			if subtle.ConstantTimeCompare(got, want) == 1 {
				return nil
			}
		}
		var remoteStr string
		if req.RemoteAddr != nil {
			remoteStr = req.RemoteAddr.String()
		}
		return &HostKeyRejectedError{
			Host:         req.Host,
			RemoteAddr:   remoteStr,
			KeyAlgorithm: req.PublicKey.Type(),
			Fingerprint:  gossh.FingerprintSHA256(req.PublicKey),
			Reason:       "host key does not match any pinned public key",
		}
	})
}

// HostKeyCallbackVerifier adapts a [gossh.HostKeyCallback] (such as a callback
// returned by golang.org/x/crypto/ssh/knownhosts) into a [HostKeyVerifier].
// Zero or negative request ports normalize to [DefaultPort], nil RemoteAddr
// values receive an unspecified TCP fallback address for callbacks that require
// non-nil peer addresses, and non-nil callback rejections wrap into
// [*HostKeyRejectedError].
func HostKeyCallbackVerifier(cb gossh.HostKeyCallback) HostKeyVerifier {
	if cb == nil {
		return HostKeyVerifierFunc(nil)
	}
	return HostKeyVerifierFunc(func(_ context.Context, req HostKeyCheckRequest) error {
		if req.PublicKey == nil {
			return &HostKeyRejectedError{
				Host:   req.Host,
				Reason: "missing peer host public key",
			}
		}
		port := req.Port
		if port <= 0 {
			port = DefaultPort
		}
		hostPort := net.JoinHostPort(req.Host, strconv.Itoa(port))
		remote := req.RemoteAddr
		if remote == nil {
			remote = &net.TCPAddr{IP: net.IPv4zero, Port: port}
		}
		if err := cb(hostPort, remote, req.PublicKey); err != nil {
			var hErr *HostKeyRejectedError
			if errors.As(err, &hErr) {
				return err
			}
			var remoteStr string
			if req.RemoteAddr != nil {
				remoteStr = req.RemoteAddr.String()
			}
			return &HostKeyRejectedError{
				Host:         req.Host,
				RemoteAddr:   remoteStr,
				KeyAlgorithm: req.PublicKey.Type(),
				Fingerprint:  gossh.FingerprintSHA256(req.PublicKey),
				Reason:       err.Error(),
				Cause:        err,
			}
		}
		return nil
	})
}

// CertAuthorityCheckFunc reports whether an OpenSSH certificate-authority key
// is trusted for host certificates at hostPort (`host:port`).
type CertAuthorityCheckFunc func(caKey gossh.PublicKey, hostPort string) bool

// CertRevocationCheckFunc reports whether an OpenSSH host certificate has been
// revoked.
type CertRevocationCheckFunc func(cert *gossh.Certificate) bool

// CertAuthorityHostKeyVerifier returns a [HostKeyVerifier] backed by
// [gossh.CertChecker] validating OpenSSH host certificates signed by an
// accepted CA (and optional fallback plain host-key verification when fallback
// is non-nil). Zero or negative ports normalize to [DefaultPort] and nil
// `RemoteAddr` values receive an unspecified TCP fallback address.
func CertAuthorityHostKeyVerifier(
	isHostAuthority CertAuthorityCheckFunc,
	isRevoked CertRevocationCheckFunc,
	fallback HostKeyVerifier,
) HostKeyVerifier {
	return HostKeyVerifierFunc(func(ctx context.Context, req HostKeyCheckRequest) error {
		if req.PublicKey == nil {
			return &HostKeyRejectedError{Host: req.Host, Reason: "missing peer host public key"}
		}
		port := req.Port
		if port <= 0 {
			port = DefaultPort
		}
		hostPort := net.JoinHostPort(req.Host, strconv.Itoa(port))
		remote := req.RemoteAddr
		if remote == nil {
			remote = &net.TCPAddr{IP: net.IPv4zero, Port: port}
		}
		normReq := req
		normReq.Port = port
		checker := &gossh.CertChecker{
			IsHostAuthority: func(auth gossh.PublicKey, address string) bool {
				if isHostAuthority == nil {
					return false
				}
				return isHostAuthority(auth, address)
			},
			IsRevoked: func(cert *gossh.Certificate) bool {
				if isRevoked == nil {
					return false
				}
				return isRevoked(cert)
			},
			HostKeyFallback: func(_ string, _ net.Addr, key gossh.PublicKey) error {
				if fallback == nil {
					return &HostKeyRejectedError{
						Host:         req.Host,
						KeyAlgorithm: key.Type(),
						Fingerprint:  gossh.FingerprintSHA256(key),
						Reason:       "plain host key presented without fallback verifier",
					}
				}
				return fallback.VerifyHostKey(ctx, normReq)
			},
		}
		if err := checker.CheckHostKey(hostPort, remote, req.PublicKey); err != nil {
			var hErr *HostKeyRejectedError
			if errors.As(err, &hErr) {
				return err
			}
			var remoteStr string
			if req.RemoteAddr != nil {
				remoteStr = req.RemoteAddr.String()
			}
			return &HostKeyRejectedError{
				Host:         req.Host,
				RemoteAddr:   remoteStr,
				KeyAlgorithm: req.PublicKey.Type(),
				Fingerprint:  gossh.FingerprintSHA256(req.PublicKey),
				Reason:       err.Error(),
				Cause:        err,
			}
		}
		return nil
	})
}

// AuthRequest carries the target SSH user, host, port, and credential sources
// passed to [AuthProvider].
type AuthRequest struct {
	Address        transport.Address
	User           string
	Host           string
	Port           int
	Credentials    []credential.Source
	allowedMethods []string
}

// AuthProvider supplies ordered [gossh.AuthMethod] values for an SSH connection.
type AuthProvider interface {
	AuthMethods(ctx context.Context, req AuthRequest) ([]gossh.AuthMethod, error)
}

// AuthProviderFunc adapts a plain function to [AuthProvider].
type AuthProviderFunc func(ctx context.Context, req AuthRequest) ([]gossh.AuthMethod, error)

// AuthMethods invokes f(ctx, req), failing with [*AuthError] when f is nil.
func (f AuthProviderFunc) AuthMethods(ctx context.Context, req AuthRequest) ([]gossh.AuthMethod, error) {
	if ctx == nil {
		panic("transport/ssh: nil context.Context in AuthProviderFunc.AuthMethods is misuse")
	}
	if f == nil {
		return nil, &AuthError{
			Host:   req.Host,
			User:   req.User,
			Reason: "nil AuthProviderFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, req)
}

type outcomeHookFunc func(ctx context.Context, accepted bool, cause error) error

type taggedAuthMethod struct {
	gossh.AuthMethod
	methodName   string
	signers      []gossh.Signer
	overrideUser string
	onOutcome    outcomeHookFunc

	errMu     sync.Mutex
	signerErr error
}

func (m *taggedAuthMethod) recordLocalErr(err error) {
	if m == nil || err == nil {
		return
	}
	m.errMu.Lock()
	if m.signerErr == nil {
		m.signerErr = err
	}
	m.errMu.Unlock()
}

func (m *taggedAuthMethod) localErr() error {
	if m == nil {
		return nil
	}
	m.errMu.Lock()
	defer m.errMu.Unlock()
	return m.signerErr
}

func (m *taggedAuthMethod) clearLocalErr() {
	if m == nil {
		return
	}
	m.errMu.Lock()
	m.signerErr = nil
	m.errMu.Unlock()
}

type trackedSigner struct {
	inner gossh.Signer
	tm    *taggedAuthMethod
}

func (s *trackedSigner) PublicKey() gossh.PublicKey {
	return s.inner.PublicKey()
}

func (s *trackedSigner) Sign(rand io.Reader, data []byte) (*gossh.Signature, error) {
	sig, err := s.inner.Sign(rand, data)
	if err != nil {
		s.tm.recordLocalErr(err)
	}
	return sig, err
}

func (s *trackedSigner) SignWithAlgorithm(rand io.Reader, data []byte, algorithm string) (*gossh.Signature, error) {
	if as, ok := s.inner.(gossh.AlgorithmSigner); ok {
		sig, err := as.SignWithAlgorithm(rand, data, algorithm)
		if err != nil {
			s.tm.recordLocalErr(err)
		}
		return sig, err
	}
	if algorithm == "" || algorithm == s.inner.PublicKey().Type() {
		return s.Sign(rand, data)
	}
	err := fmt.Errorf("ssh: signer does not support algorithm %q", algorithm)
	s.tm.recordLocalErr(err)
	return nil, err
}

func deduplicateSigners(signers []gossh.Signer) []gossh.Signer {
	if len(signers) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(signers))
	out := make([]gossh.Signer, 0, len(signers))
	for _, s := range signers {
		if s == nil || s.PublicKey() == nil {
			continue
		}
		key := string(s.PublicKey().Marshal())
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, s)
	}
	return out
}

func newPublicKeysAuthMethod(signers []gossh.Signer, hook outcomeHookFunc) *taggedAuthMethod {
	dedup := deduplicateSigners(signers)
	tm := &taggedAuthMethod{
		methodName: "publickey",
		signers:    dedup,
		onOutcome:  hook,
	}
	wrapped := make([]gossh.Signer, len(dedup))
	for i, sg := range dedup {
		wrapped[i] = &trackedSigner{inner: sg, tm: tm}
	}
	tm.AuthMethod = gossh.PublicKeys(wrapped...)
	return tm
}

func newPasswordAuthMethod(password string, hook outcomeHookFunc) *taggedAuthMethod {
	return &taggedAuthMethod{
		AuthMethod: gossh.Password(password),
		methodName: "password",
		onOutcome:  hook,
	}
}

func newKeyboardInteractiveAuthMethod(challenge gossh.KeyboardInteractiveChallenge) *taggedAuthMethod {
	return &taggedAuthMethod{
		AuthMethod: gossh.KeyboardInteractive(challenge),
		methodName: "keyboard-interactive",
	}
}

func coalesceAdjacentPublicKeyMethods(methods []gossh.AuthMethod) []gossh.AuthMethod {
	if len(methods) <= 1 {
		return methods
	}
	out := make([]gossh.AuthMethod, 0, len(methods))
	for _, m := range methods {
		if m == nil {
			continue
		}
		tm, isTagged := m.(*taggedAuthMethod)
		if isTagged && tm.methodName == "publickey" && tm.onOutcome == nil && len(out) > 0 {
			if prev, prevOK := out[len(out)-1].(*taggedAuthMethod); prevOK &&
				prev.methodName == "publickey" &&
				prev.onOutcome == nil &&
				prev.overrideUser == tm.overrideUser {
				merged := deduplicateSigners(append(slices.Clone(prev.signers), tm.signers...))
				combined := newPublicKeysAuthMethod(merged, nil)
				combined.overrideUser = prev.overrideUser
				out[len(out)-1] = combined
				continue
			}
		}
		out = append(out, m)
	}
	return out
}

// PublicKeyAuth returns an [AuthProvider] offering the supplied [gossh.Signer]
// keys (including plain keys and [gossh.NewCertSigner] user certificates),
// deduplicated by wire public-key encoding in order.
func PublicKeyAuth(signers ...gossh.Signer) AuthProvider {
	nonNil := deduplicateSigners(signers)
	return AuthProviderFunc(func(_ context.Context, req AuthRequest) ([]gossh.AuthMethod, error) {
		if len(nonNil) == 0 {
			return nil, &AuthError{Host: req.Host, User: req.User, Reason: "no SSH signers supplied"}
		}
		return []gossh.AuthMethod{newPublicKeysAuthMethod(nonNil, nil)}, nil
	})
}

// PasswordAuth returns an [AuthProvider] offering static SSH password
// authentication.
func PasswordAuth(password string) AuthProvider {
	return AuthProviderFunc(func(_ context.Context, _ AuthRequest) ([]gossh.AuthMethod, error) {
		return []gossh.AuthMethod{newPasswordAuthMethod(password, nil)}, nil
	})
}

// KeyboardInteractiveAuth returns an [AuthProvider] offering SSH
// `keyboard-interactive` challenge-response authentication.
func KeyboardInteractiveAuth(challenge gossh.KeyboardInteractiveChallenge) AuthProvider {
	return AuthProviderFunc(func(_ context.Context, req AuthRequest) ([]gossh.AuthMethod, error) {
		if challenge == nil {
			return nil, &AuthError{Host: req.Host, User: req.User, Reason: "nil KeyboardInteractiveChallenge"}
		}
		return []gossh.AuthMethod{newKeyboardInteractiveAuthMethod(challenge)}, nil
	})
}

// ChainAuthProviders combines multiple [AuthProvider] instances in order,
// coalescing adjacent public-key providers into a single deduplicated
// `publickey` method and returning the last error only if no provider yielded a
// usable method.
func ChainAuthProviders(providers ...AuthProvider) AuthProvider {
	cloned := slices.Clone(providers)
	return AuthProviderFunc(func(ctx context.Context, req AuthRequest) ([]gossh.AuthMethod, error) {
		var methods []gossh.AuthMethod
		var lastErr error
		for _, p := range cloned {
			if p == nil {
				continue
			}
			if fn, ok := p.(AuthProviderFunc); ok && fn == nil {
				continue
			}
			m, err := p.AuthMethods(ctx, req)
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				lastErr = err
				continue
			}
			methods = append(methods, m...)
		}
		methods = coalesceAdjacentPublicKeyMethods(methods)
		if len(methods) == 0 {
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, &AuthError{Host: req.Host, User: req.User, Reason: "no SSH authentication methods available"}
		}
		return methods, nil
	})
}

// BannerHandler receives an SSH server's pre-authentication banner text.
type BannerHandler interface {
	OnBanner(message string) error
}

// BannerHandlerFunc adapts a plain function to [BannerHandler].
type BannerHandlerFunc func(message string) error

// OnBanner invokes f(message), returning nil when f is nil.
func (f BannerHandlerFunc) OnBanner(message string) error {
	if f == nil {
		return nil
	}
	return f(message)
}

// CarrierOptions configures [NewCarrier] using plain scalar fields paired with
// [DefaultCarrierOptions].
//
// HostKeyVerifier is mandatory: leaving HostKeyVerifier nil fails every Open
// call before opening any Git service channel.
type CarrierOptions struct {
	Dialer            Dialer
	HostKeyVerifier   HostKeyVerifier
	HostKeyAlgorithms []string
	Auth              AuthProvider
	DefaultUser       string
	ClientVersion     string
	BannerHandler     BannerHandler
}

// DefaultCarrierOptions returns [CarrierOptions] with DefaultUser set to "git".
// Callers MUST still supply HostKeyVerifier and Auth explicitly.
func DefaultCarrierOptions() CarrierOptions {
	return CarrierOptions{
		DefaultUser: "git",
	}
}

type sshCarrier struct {
	opts CarrierOptions
}

var _ transport.SSHCommandOpener = (*sshCarrier)(nil)

// NewCarrier constructs an in-process SSH [transport.Carrier] backed by
// golang.org/x/crypto/ssh.
//
// The returned value also implements [transport.SSHCommandOpener].
func NewCarrier(opts CarrierOptions) transport.Carrier {
	opts.HostKeyAlgorithms = slices.Clone(opts.HostKeyAlgorithms)
	return &sshCarrier{opts: opts}
}

// NewCommandOpener constructs an in-process [transport.SSHCommandOpener] backed
// by golang.org/x/crypto/ssh with mandatory host-key and authentication checks.
func NewCommandOpener(opts CarrierOptions) transport.SSHCommandOpener {
	opts.HostKeyAlgorithms = slices.Clone(opts.HostKeyAlgorithms)
	return &sshCarrier{opts: opts}
}

func buildGitProtocolEnv(offered transport.ProtocolVersion, extras []string) (string, error) {
	var parts []string
	switch offered {
	case transport.ProtocolV1:
		parts = append(parts, "version=1")
	case transport.ProtocolV2:
		parts = append(parts, "version=2")
	}
	for _, ex := range extras {
		if ex == "" || strings.ContainsAny(ex, "\x00\r\n") {
			return "", fmt.Errorf("invalid extra protocol parameter %q", ex)
		}
		parts = append(parts, ex)
	}
	return strings.Join(parts, ":"), nil
}

type sshExecSpec struct {
	address       transport.Address
	origin        urlpolicy.Origin
	userInitiated bool
	service       transport.Service
	cmdLine       string
	gitProtoEnv   string
	bounds        transport.CarrierBounds
	addressFamily transport.AddressFamily
	urlPolicy     urlpolicy.Policy
	schemePolicy  transport.SchemePolicy
	credentials   []credential.Source
	events        transport.EventSink
}

func (c *sshCarrier) validateClientConfig(addr transport.Address, rawDest string) error {
	if c.opts.HostKeyVerifier == nil {
		hkErr := &HostKeyRejectedError{
			Host:   addr.Host(),
			Reason: "HostKeyVerifier is required (no implicit accept-any-host default)",
		}
		return transport.NewCarrierFailureError("ssh", transport.ConversationStream, "host-key", rawDest, hkErr.Error(), hkErr)
	}
	if fn, ok := c.opts.HostKeyVerifier.(HostKeyVerifierFunc); ok && fn == nil {
		hkErr := &HostKeyRejectedError{
			Host:   addr.Host(),
			Reason: "nil HostKeyVerifierFunc",
		}
		return transport.NewCarrierFailureError("ssh", transport.ConversationStream, "host-key", rawDest, hkErr.Error(), hkErr)
	}
	if c.opts.Auth == nil {
		aErr := &AuthError{
			Host:   addr.Host(),
			User:   cmp.Or(addr.User(), c.opts.DefaultUser),
			Reason: "AuthProvider is required",
		}
		return transport.NewCarrierFailureError("ssh", transport.ConversationStream, "auth", rawDest, aErr.Error(), aErr)
	}
	if fn, ok := c.opts.Auth.(AuthProviderFunc); ok && fn == nil {
		aErr := &AuthError{
			Host:   addr.Host(),
			User:   cmp.Or(addr.User(), c.opts.DefaultUser),
			Reason: "nil AuthProviderFunc",
		}
		return transport.NewCarrierFailureError("ssh", transport.ConversationStream, "auth", rawDest, aErr.Error(), aErr)
	}
	return nil
}

type attemptedMethod struct {
	tm              *taggedAuthMethod
	triedBefore     int
	partialBefore   int
	peerRejected    bool
	outcomeReported bool
}

type handshakeConnTracker struct {
	net.Conn
	active atomic.Bool
	mu     sync.Mutex
	ioErr  error
}

func (t *handshakeConnTracker) record(err error) {
	if err == nil || !t.active.Load() {
		return
	}
	t.mu.Lock()
	if t.ioErr == nil {
		t.ioErr = err
	}
	t.mu.Unlock()
}

func (t *handshakeConnTracker) Err() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ioErr
}

func (t *handshakeConnTracker) Read(p []byte) (int, error) {
	n, err := t.Conn.Read(p)
	if err != nil && n == 0 {
		t.record(err)
	}
	return n, err
}

func (t *handshakeConnTracker) Write(p []byte) (int, error) {
	n, err := t.Conn.Write(p)
	if err != nil {
		t.record(err)
	}
	return n, err
}

func hasActiveBannerHandler(h BannerHandler) bool {
	if h == nil {
		return false
	}
	if fn, ok := h.(BannerHandlerFunc); ok && fn == nil {
		return false
	}
	return true
}

func hasActiveEventSink(s transport.EventSink) bool {
	if s == nil {
		return false
	}
	if fn, ok := s.(transport.EventSinkFunc); ok && fn == nil {
		return false
	}
	return true
}

func (c *sshCarrier) openRemoteCommand(ctx context.Context, spec sshExecSpec) (transport.Conversation, error) {
	rawDest := spec.address.Raw()

	// Cancellation check BEFORE policy callbacks or network contact!
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if spec.bounds.IdleTimeout == 0 {
		cerr := transport.NewCarrierFailureError("ssh", transport.ConversationStream, "open", rawDest, "carrier IdleTimeout is zero", nil)
		cerr.Bound = transport.CarrierLimitIdle
		cerr.IdleBound = 0
		return nil, cerr
	}

	// URL policy (when indirect) and scheme allow policy!
	if spec.origin.Kind != "" {
		if err := urlpolicy.Check(ctx, spec.urlPolicy, urlpolicy.URLCheckRequest{
			Target: rawDest,
			Origin: spec.origin,
		}); err != nil {
			return nil, err
		}
	}
	if spec.schemePolicy != nil {
		if fn, ok := spec.schemePolicy.(transport.SchemePolicyFunc); ok && fn == nil {
			return nil, transport.NewCarrierFailureError("ssh", transport.ConversationStream, "scheme-policy", rawDest, `protocol "ssh" is disabled (nil SchemePolicyFunc)`, nil)
		}
		if !spec.schemePolicy.AllowScheme(transport.SchemeCheckRequest{
			Scheme:        "ssh",
			UserInitiated: spec.userInitiated,
		}) {
			return nil, transport.NewCarrierFailureError("ssh", transport.ConversationStream, "scheme-policy", rawDest, `protocol "ssh" is not allowed`, nil)
		}
	}

	port := DefaultPort
	if spec.address.HasPort() {
		port = spec.address.Port()
	}
	defaultUser := cmp.Or(spec.address.User(), c.opts.DefaultUser, "git")
	user := defaultUser
	host := spec.address.Host()
	targetHostPort := net.JoinHostPort(host, strconv.Itoa(port))

	retryCreds := transport.WrapCredentialRetrySources(spec.credentials)
	authMethods, authErr := c.opts.Auth.AuthMethods(ctx, AuthRequest{
		Address:     spec.address,
		User:        defaultUser,
		Host:        host,
		Port:        port,
		Credentials: retryCreds,
	})
	if authErr != nil {
		if ctx.Err() != nil && (errors.Is(authErr, context.Canceled) || errors.Is(authErr, context.DeadlineExceeded)) {
			return nil, ctx.Err()
		}
		return nil, transport.NewCarrierFailureError("ssh", transport.ConversationStream, "auth", rawDest, authErr.Error(), authErr)
	}
	authMethods = coalesceAdjacentPublicKeyMethods(authMethods)
	if len(authMethods) == 0 {
		aErr := &AuthError{Host: host, User: user, Reason: "no SSH authentication methods returned"}
		return nil, transport.NewCarrierFailureError("ssh", transport.ConversationStream, "auth", rawDest, aErr.Error(), aErr)
	}
	if spec.address.User() == "" {
		for _, m := range authMethods {
			if tm, ok := m.(*taggedAuthMethod); ok && tm.overrideUser != "" {
				user = tm.overrideUser
				break
			}
		}
	}

	network := spec.addressFamily.TCPNetwork()
	dialer := c.opts.Dialer
	if dialer == nil {
		dialer = &net.Dialer{}
	}

	var (
		rawConn            net.Conn
		clientConn         gossh.Conn
		chans              <-chan gossh.NewChannel
		reqs               <-chan *gossh.Request
		idleTimer          *time.Timer
		stopCancelWatch    func() bool
		handshakeTimedOut  atomic.Bool
		earlyOutcomeCause  error
		earlySourceFailErr error
		lazyRefills        int
	)
	errUserSwitchRedial := errors.New("ssh: redial for credential username switch")

	for redial := 0; ; redial++ {
		handshakeTimedOut.Store(false)
		dialCtx, cancelDial := context.WithTimeout(ctx, spec.bounds.IdleTimeout)
		var dErr error
		rawConn, dErr = dialer.DialContext(dialCtx, network, targetHostPort)
		cancelDial()
		if dErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			var netErr net.Error
			if errors.Is(dErr, context.DeadlineExceeded) || (errors.As(dErr, &netErr) && netErr.Timeout()) {
				cerr := transport.NewCarrierFailureError("ssh", transport.ConversationStream, "dial", rawDest, "SSH dial timed out", dErr)
				cerr.Bound = transport.CarrierLimitIdle
				cerr.IdleBound = spec.bounds.IdleTimeout
				return nil, cerr
			}
			return nil, transport.NewCarrierFailureError("ssh", transport.ConversationStream, "dial", rawDest, "SSH dial failed", dErr)
		}

		trackedConn := &handshakeConnTracker{Conn: rawConn}
		trackedConn.active.Store(true)

		var (
			hostKeyFailure      error
			attempted           []attemptedMethod
			nextIdx             int
			authCallbackEntered bool
			skippedDisallowed   bool
			lazyAuthErr         error
			needRedial          bool
			redialMethods       []gossh.AuthMethod
			redialUser          string
		)
		sshCfg := &gossh.ClientConfig{
			User:              user,
			HostKeyAlgorithms: slices.Clone(c.opts.HostKeyAlgorithms),
			ClientVersion:     c.opts.ClientVersion,
			AuthCallback: func(actx *gossh.ClientAuthContext) (gossh.AuthMethod, error) {
				if actx == nil {
					return nil, nil
				}
				authCallbackEntered = true
				if len(attempted) > 0 {
					last := &attempted[len(attempted)-1]
					if len(actx.TriedMethods) > last.triedBefore &&
						len(actx.PartialSuccessMethods) == last.partialBefore &&
						trackedConn.Err() == nil &&
						last.tm.localErr() == nil {
						last.peerRejected = true
					}
				}
				if len(actx.AllowedMethods) == 0 {
					return nil, nil
				}
				for {
					for nextIdx < len(authMethods) {
						m := authMethods[nextIdx]
						nextIdx++
						if m == nil {
							continue
						}
						if tm, ok := m.(*taggedAuthMethod); ok {
							if tm.methodName != "" && !slices.Contains(actx.AllowedMethods, tm.methodName) {
								skippedDisallowed = true
								continue
							}
							tm.clearLocalErr()
							attempted = append(attempted, attemptedMethod{
								tm:            tm,
								triedBefore:   len(actx.TriedMethods),
								partialBefore: len(actx.PartialSuccessMethods),
							})
							return tm.AuthMethod, nil
						}
						return m, nil
					}

					if len(retryCreds) == 0 || lazyRefills >= max(4, len(retryCreds)) {
						return nil, nil
					}
					canAdvance := skippedDisallowed
					if len(attempted) > 0 {
						last := &attempted[len(attempted)-1]
						if last.peerRejected && !last.outcomeReported {
							canAdvance = true
							last.outcomeReported = true
							if last.tm != nil && last.tm.onOutcome != nil {
								if oErr := last.tm.onOutcome(ctx, false, errors.New("SSH authentication attempt rejected")); oErr != nil {
									earlyOutcomeCause = errors.Join(earlyOutcomeCause, oErr)
									if errors.Is(oErr, credential.ErrSourceFailed) {
										earlySourceFailErr = errors.Join(earlySourceFailErr, oErr)
										return nil, oErr
									}
								}
							}
						}
					}
					if !canAdvance {
						return nil, nil
					}
					lazyRefills++
					skippedDisallowed = false

					moreMethods, mErr := c.opts.Auth.AuthMethods(ctx, AuthRequest{
						Address:        spec.address,
						User:           defaultUser,
						Host:           host,
						Port:           port,
						Credentials:    retryCreds,
						allowedMethods: slices.Clone(actx.AllowedMethods),
					})
					if mErr != nil {
						if errors.Is(mErr, credential.ErrNoCredential) {
							return nil, nil
						}
						lazyAuthErr = mErr
						return nil, mErr
					}
					moreMethods = coalesceAdjacentPublicKeyMethods(moreMethods)
					if len(moreMethods) == 0 {
						return nil, nil
					}
					candUser := defaultUser
					if spec.address.User() == "" {
						for _, m := range moreMethods {
							if tm, ok := m.(*taggedAuthMethod); ok && tm.overrideUser != "" {
								candUser = tm.overrideUser
								break
							}
						}
					}
					if spec.address.User() == "" && candUser != user && redial < 4 {
						redialMethods = moreMethods
						redialUser = candUser
						needRedial = true
						return nil, errUserSwitchRedial
					}
					authMethods = append(authMethods, moreMethods...)
				}
			},
			HostKeyCallback: func(_ string, remote net.Addr, key gossh.PublicKey) error {
				err := c.opts.HostKeyVerifier.VerifyHostKey(ctx, HostKeyCheckRequest{
					Host:       host,
					Port:       port,
					RemoteAddr: remote,
					PublicKey:  key,
					Address:    spec.address,
				})
				if err != nil {
					var hkErr *HostKeyRejectedError
					if !errors.As(err, &hkErr) && ctx.Err() == nil {
						var remoteStr string
						if remote != nil {
							remoteStr = remote.String()
						}
						var keyType, fp string
						if key != nil {
							keyType = key.Type()
							fp = gossh.FingerprintSHA256(key)
						}
						err = &HostKeyRejectedError{
							Host:         host,
							RemoteAddr:   remoteStr,
							KeyAlgorithm: keyType,
							Fingerprint:  fp,
							Reason:       err.Error(),
							Cause:        err,
						}
					}
					hostKeyFailure = err
					return err
				}
				return nil
			},
		}

		hasBanner := hasActiveBannerHandler(c.opts.BannerHandler)
		hasEvents := hasActiveEventSink(spec.events)
		if hasBanner || hasEvents {
			sshCfg.BannerCallback = func(msg string) error {
				if hasBanner {
					if err := c.opts.BannerHandler.OnBanner(msg); err != nil {
						return err
					}
				}
				if hasEvents {
					spec.events.OnEvent(transport.Event{
						Kind:    transport.EventProgramMessage,
						Service: spec.service,
						Carrier: "ssh",
						Phase:   "banner",
						Message: []byte(urlpolicy.RedactInlineURLs(msg)),
					})
				}
				return nil
			}
		}

		_ = rawConn.SetDeadline(time.Now().Add(spec.bounds.IdleTimeout))
		stopCancelWatch = context.AfterFunc(ctx, func() {
			_ = rawConn.Close()
		})
		idleTimer = time.AfterFunc(spec.bounds.IdleTimeout, func() {
			handshakeTimedOut.Store(true)
			_ = rawConn.Close()
		})

		var hsErr error
		clientConn, chans, reqs, hsErr = gossh.NewClientConn(trackedConn, targetHostPort, sshCfg)
		trackedConn.active.Store(false)

		if hsErr != nil && needRedial && ctx.Err() == nil && !handshakeTimedOut.Load() && hostKeyFailure == nil {
			idleTimer.Stop()
			stopCancelWatch()
			_ = rawConn.Close()
			authMethods = redialMethods
			user = redialUser
			continue
		}

		if hsErr != nil {
			idleTimer.Stop()
			stopCancelWatch()
			_ = rawConn.Close()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if handshakeTimedOut.Load() {
				cerr := transport.NewCarrierFailureError("ssh", transport.ConversationStream, "handshake", rawDest, "SSH handshake timed out", hsErr)
				cerr.Bound = transport.CarrierLimitIdle
				cerr.IdleBound = spec.bounds.IdleTimeout
				return nil, cerr
			}
			if hostKeyFailure != nil {
				return nil, transport.NewCarrierFailureError("ssh", transport.ConversationStream, "host-key", rawDest, hostKeyFailure.Error(), hostKeyFailure)
			}
			if lazyAuthErr != nil {
				return nil, transport.NewCarrierFailureError("ssh", transport.ConversationStream, "auth", rawDest, lazyAuthErr.Error(), lazyAuthErr)
			}
			if !authCallbackEntered && trackedConn.Err() != nil {
				return nil, transport.NewCarrierFailureError("ssh", transport.ConversationStream, "handshake", rawDest, "SSH handshake failed", hsErr)
			}
			var (
				outcomeCause = earlyOutcomeCause
				localCause   error
			)
			for _, att := range attempted {
				if att.tm == nil {
					continue
				}
				if lErr := att.tm.localErr(); lErr != nil && !errors.Is(hsErr, lErr) {
					localCause = errors.Join(localCause, lErr)
				}
				if att.peerRejected && !att.outcomeReported && att.tm.onOutcome != nil {
					if oErr := att.tm.onOutcome(ctx, false, hsErr); oErr != nil {
						outcomeCause = errors.Join(outcomeCause, oErr)
					}
				}
			}
			if trackedConn.Err() != nil && outcomeCause == nil && localCause == nil {
				return nil, transport.NewCarrierFailureError("ssh", transport.ConversationStream, "handshake", rawDest, "SSH handshake failed", hsErr)
			}
			cause := hsErr
			if localCause != nil {
				cause = errors.Join(localCause, cause)
			}
			if outcomeCause != nil {
				cause = errors.Join(outcomeCause, cause)
			}
			aErr := &AuthError{Host: host, User: user, Reason: hsErr.Error(), Cause: cause}
			return nil, transport.NewCarrierFailureError("ssh", transport.ConversationStream, "handshake", rawDest, hsErr.Error(), aErr)
		}

		approveErr := earlySourceFailErr
		for _, att := range attempted {
			if att.tm != nil && att.tm.onOutcome != nil && !att.outcomeReported {
				if att.peerRejected {
					if oErr := att.tm.onOutcome(ctx, false, errors.New("SSH authentication attempt rejected")); oErr != nil && errors.Is(oErr, credential.ErrSourceFailed) {
						approveErr = errors.Join(approveErr, oErr)
					}
				} else if att.tm.localErr() == nil {
					if oErr := att.tm.onOutcome(ctx, true, nil); oErr != nil {
						approveErr = errors.Join(approveErr, oErr)
					}
				}
			}
		}
		if approveErr != nil {
			idleTimer.Stop()
			stopCancelWatch()
			_ = clientConn.Close()
			_ = rawConn.Close()
			return nil, transport.NewCarrierFailureError("ssh", transport.ConversationStream, "auth-outcome", rawDest, approveErr.Error(), approveErr)
		}
		break
	}

	resetSetupDeadline := func() {
		idleTimer.Reset(spec.bounds.IdleTimeout)
		_ = rawConn.SetDeadline(time.Now().Add(spec.bounds.IdleTimeout))
	}
	abortSetup := func(session *gossh.Session, sshClient *gossh.Client, phase, msg string, cause error) (transport.Conversation, error) {
		idleTimer.Stop()
		stopCancelWatch()
		_ = rawConn.Close()
		if sshClient != nil {
			_ = sshClient.Close()
		}
		if session != nil {
			_ = session.Close()
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if handshakeTimedOut.Load() {
			cerr := transport.NewCarrierFailureError("ssh", transport.ConversationStream, phase, rawDest, msg+" timed out", cause)
			cerr.Bound = transport.CarrierLimitIdle
			cerr.IdleBound = spec.bounds.IdleTimeout
			return nil, cerr
		}
		return nil, transport.NewCarrierFailureError("ssh", transport.ConversationStream, phase, rawDest, msg, cause)
	}

	sshClient := gossh.NewClient(clientConn, chans, reqs)
	resetSetupDeadline()
	session, sErr := sshClient.NewSession()
	if sErr != nil {
		return abortSetup(nil, sshClient, "session", "failed opening SSH session", sErr)
	}

	if spec.gitProtoEnv != "" {
		resetSetupDeadline()
		_ = session.Setenv("GIT_PROTOCOL", spec.gitProtoEnv)
	}

	stdinPipe, inErr := session.StdinPipe()
	if inErr != nil {
		return abortSetup(session, sshClient, "session", "failed acquiring SSH stdin pipe", inErr)
	}
	stdoutPipe, outErr := session.StdoutPipe()
	if outErr != nil {
		return abortSetup(session, sshClient, "session", "failed acquiring SSH stdout pipe", outErr)
	}
	stderrPipe, errErr := session.StderrPipe()
	if errErr != nil {
		return abortSetup(session, sshClient, "session", "failed acquiring SSH stderr pipe", errErr)
	}

	resetSetupDeadline()
	if startErr := session.Start(spec.cmdLine); startErr != nil {
		return abortSetup(session, sshClient, "exec", "failed starting remote Git SSH command", startErr)
	}

	idleTimer.Stop()
	stopCancelWatch()
	_ = rawConn.SetDeadline(time.Time{})

	conv := newSSHStreamConversation(
		rawDest,
		spec.service,
		rawConn,
		sshClient,
		session,
		stdinPipe,
		stdoutPipe,
		stderrPipe,
		spec.bounds,
		spec.events,
	)
	return conv, nil
}

func (c *sshCarrier) Open(ctx context.Context, req transport.ServiceRequest) (transport.Conversation, error) {
	if ctx == nil {
		panic("transport/ssh: nil context.Context in Carrier.Open is misuse")
	}
	rawDest := req.Address.Raw()

	// Local preflight BEFORE cancellation or contact!
	if err := transport.ValidateCarrierBounds(req.Bounds, "ssh", "open", rawDest); err != nil {
		return nil, err
	}
	if req.Address.IsZero() || req.Address.Kind() != transport.AddressSSH {
		return nil, transport.NewCarrierFailureError("ssh", transport.ConversationStream, "address", rawDest, "ServiceRequest.Address must be a parsed SSH address", nil)
	}
	if err := transport.ValidateSSHOptionLookalikes(req.Address); err != nil {
		return nil, err
	}
	if len(rawDest) > req.Bounds.MaxAddressBytes {
		cerr := transport.NewCarrierFailureError("ssh", transport.ConversationStream, "address", rawDest, "address length exceeds MaxAddressBytes", nil)
		cerr.Bound = transport.CarrierLimitAddressBytes
		cerr.Limit = int64(req.Bounds.MaxAddressBytes)
		cerr.Observed = int64(len(rawDest))
		return nil, cerr
	}
	if !req.Service.Valid() {
		return nil, transport.NewCarrierFailureError("ssh", transport.ConversationStream, "open", rawDest, fmt.Sprintf("unsupported service %q", req.Service), nil)
	}
	effVer, vErr := transport.EffectiveClientVersion(req.OfferedVersion, req.Service)
	if vErr != nil {
		return nil, transport.NewCarrierFailureError("ssh", transport.ConversationStream, "open", rawDest, vErr.Error(), vErr)
	}
	if !req.AddressFamily.Valid() {
		return nil, transport.NewCarrierFailureError("ssh", transport.ConversationStream, "open", rawDest, fmt.Sprintf("invalid address family %v", req.AddressFamily), nil)
	}
	gitProtoEnv, envErr := buildGitProtocolEnv(effVer, req.ExtraParameters)
	if envErr != nil {
		return nil, transport.NewCarrierFailureError("ssh", transport.ConversationStream, "open", rawDest, envErr.Error(), envErr)
	}
	cmdLine, cmdErr := transport.FormatSSHServiceCommand(req.Service, req.RemoteProgram, req.Address.Path())
	if cmdErr != nil {
		return nil, cmdErr
	}
	if err := c.validateClientConfig(req.Address, rawDest); err != nil {
		return nil, err
	}

	return c.openRemoteCommand(ctx, sshExecSpec{
		address:       req.Address,
		origin:        req.Origin,
		userInitiated: req.UserInitiated,
		service:       req.Service,
		cmdLine:       cmdLine,
		gitProtoEnv:   gitProtoEnv,
		bounds:        req.Bounds,
		addressFamily: req.AddressFamily,
		urlPolicy:     req.URLPolicy,
		schemePolicy:  req.SchemePolicy,
		credentials:   req.Credentials,
		events:        req.Events,
	})
}

func (c *sshCarrier) OpenSSHCommand(ctx context.Context, req transport.SSHCommandRequest) (transport.Conversation, error) {
	if ctx == nil {
		panic("transport/ssh: nil context.Context in SSHCommandOpener.OpenSSHCommand is misuse")
	}
	rawDest := req.Address.Raw()

	// Local preflight BEFORE cancellation or contact!
	if err := transport.ValidateCarrierBounds(req.Bounds, "ssh", "open", rawDest); err != nil {
		return nil, err
	}
	if req.Address.IsZero() || req.Address.Kind() != transport.AddressSSH {
		return nil, transport.NewCarrierFailureError("ssh", transport.ConversationStream, "address", rawDest, "SSHCommandRequest.Address must be a parsed SSH address", nil)
	}
	if err := transport.ValidateSSHOptionLookalikes(req.Address); err != nil {
		return nil, err
	}
	if len(rawDest) > req.Bounds.MaxAddressBytes {
		cerr := transport.NewCarrierFailureError("ssh", transport.ConversationStream, "address", rawDest, "address length exceeds MaxAddressBytes", nil)
		cerr.Bound = transport.CarrierLimitAddressBytes
		cerr.Limit = int64(req.Bounds.MaxAddressBytes)
		cerr.Observed = int64(len(rawDest))
		return nil, cerr
	}
	if !req.AddressFamily.Valid() {
		return nil, transport.NewCarrierFailureError("ssh", transport.ConversationStream, "open", rawDest, fmt.Sprintf("invalid address family %v", req.AddressFamily), nil)
	}
	cmdLine, cmdErr := transport.FormatSSHCustomCommand(req.Program, req.Address.Path(), req.Args...)
	if cmdErr != nil {
		return nil, cmdErr
	}
	if err := c.validateClientConfig(req.Address, rawDest); err != nil {
		return nil, err
	}

	return c.openRemoteCommand(ctx, sshExecSpec{
		address:       req.Address,
		origin:        req.Origin,
		userInitiated: req.UserInitiated,
		cmdLine:       cmdLine,
		bounds:        req.Bounds,
		addressFamily: req.AddressFamily,
		urlPolicy:     req.URLPolicy,
		schemePolicy:  req.SchemePolicy,
		credentials:   req.Credentials,
		events:        req.Events,
	})
}

type sshDeadlineTimeoutError struct{}

func (sshDeadlineTimeoutError) Error() string {
	return "transport/ssh: protocol stream deadline exceeded"
}
func (sshDeadlineTimeoutError) Timeout() bool   { return true }
func (sshDeadlineTimeoutError) Temporary() bool { return true }

type sshTimeoutKind uint8

const (
	sshTimeoutNone  sshTimeoutKind = 0
	sshTimeoutIdle  sshTimeoutKind = 1
	sshTimeoutProto sshTimeoutKind = 2
)

type sshStreamConversation struct {
	meta       transport.CarrierMetadata
	rawDest    string
	rawConn    net.Conn
	client     *gossh.Client
	session    *gossh.Session
	stdin      io.WriteCloser
	stdout     io.Reader
	bounds     transport.CarrierBounds
	events     transport.EventSink
	stderrDone chan struct{}

	mu                 sync.Mutex
	bytesRead          int64
	bytesWritten       int64
	stderrErr          error
	readDL             time.Time
	writeDL            time.Time
	reading            bool
	writing            bool
	readIdleAt         time.Time
	writeIdleAt        time.Time
	readTimeoutKind    sshTimeoutKind
	writeTimeoutKind   sshTimeoutKind
	stickyReadTimeout  sshTimeoutKind
	stickyWriteTimeout sshTimeoutKind
	readTimer          *time.Timer
	writeTimer         *time.Timer
	closed             bool

	waitOnce    sync.Once
	waitErr     error
	closeOnce   sync.Once
	closeResult error

	inFlightWg sync.WaitGroup
}

func newSSHStreamConversation(
	rawDest string,
	service transport.Service,
	rawConn net.Conn,
	client *gossh.Client,
	session *gossh.Session,
	stdin io.WriteCloser,
	stdout io.Reader,
	stderr io.Reader,
	bounds transport.CarrierBounds,
	events transport.EventSink,
) *sshStreamConversation {
	c := &sshStreamConversation{
		meta: transport.CarrierMetadata{
			Carrier:     "ssh",
			Destination: urlpolicy.RedactURL(rawDest),
			Kind:        transport.ConversationStream,
			Service:     service,
		},
		rawDest:    rawDest,
		rawConn:    rawConn,
		client:     client,
		session:    session,
		stdin:      stdin,
		stdout:     stdout,
		bounds:     bounds,
		events:     events,
		stderrDone: make(chan struct{}),
	}
	go c.pumpStderr(stderr)
	return c
}

func (c *sshStreamConversation) pumpStderr(stderr io.Reader) {
	defer close(c.stderrDone)
	buf := make([]byte, 4096)
	for {
		n, err := stderr.Read(buf)
		if n > 0 {
			chunk := slices.Clone(buf[:n])
			c.mu.Lock()
			c.bytesRead += int64(n)
			total := c.bytesRead
			exceeded := total > c.bounds.MaxResponseBytes && c.stderrErr == nil
			if exceeded {
				cerr := transport.NewCarrierFailureError("ssh", transport.ConversationStream, "stderr", c.rawDest, "SSH stderr + stdout exceeded MaxResponseBytes", nil)
				cerr.Bound = transport.CarrierLimitResponseBytes
				cerr.Limit = c.bounds.MaxResponseBytes
				cerr.Observed = total
				c.stderrErr = cerr
			}
			c.mu.Unlock()

			if hasActiveEventSink(c.events) {
				c.events.OnEvent(transport.Event{
					Kind:    transport.EventProgramMessage,
					Service: c.meta.Service,
					Carrier: "ssh",
					Phase:   "stderr",
					Message: []byte(urlpolicy.RedactInlineURLs(string(chunk))),
				})
			}
			if exceeded {
				c.forceCloseTransport()
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (c *sshStreamConversation) Kind() transport.ConversationKind {
	return transport.ConversationStream
}
func (c *sshStreamConversation) Metadata() transport.CarrierMetadata { return c.meta }
func (c *sshStreamConversation) Advertisement() io.Reader            { return c }
func (c *sshStreamConversation) Reader() io.Reader                   { return c }
func (c *sshStreamConversation) Writer() io.Writer                   { return c }

func (c *sshStreamConversation) nextReadWakeLocked(now time.Time) (time.Duration, sshTimeoutKind) {
	target := c.readIdleAt
	kind := sshTimeoutIdle
	if !c.readDL.IsZero() && c.readDL.Before(target) {
		target = c.readDL
		kind = sshTimeoutProto
	}
	return target.Sub(now), kind
}

func (c *sshStreamConversation) nextWriteWakeLocked(now time.Time) (time.Duration, sshTimeoutKind) {
	target := c.writeIdleAt
	kind := sshTimeoutIdle
	if !c.writeDL.IsZero() && c.writeDL.Before(target) {
		target = c.writeDL
		kind = sshTimeoutProto
	}
	return target.Sub(now), kind
}

func (c *sshStreamConversation) armReadTimerLocked(d time.Duration) {
	if c.readTimer == nil {
		c.readTimer = time.AfterFunc(d, c.onReadWatchdog)
	} else {
		c.readTimer.Reset(d)
	}
}

func (c *sshStreamConversation) armWriteTimerLocked(d time.Duration) {
	if c.writeTimer == nil {
		c.writeTimer = time.AfterFunc(d, c.onWriteWatchdog)
	} else {
		c.writeTimer.Reset(d)
	}
}

func (c *sshStreamConversation) onReadWatchdog() {
	c.mu.Lock()
	if !c.reading || c.closed {
		c.mu.Unlock()
		return
	}
	d, kind := c.nextReadWakeLocked(time.Now())
	if d > 0 {
		c.readTimer.Reset(d)
		c.mu.Unlock()
		return
	}
	c.readTimeoutKind = kind
	if c.stickyReadTimeout == sshTimeoutNone {
		c.stickyReadTimeout = kind
	}
	c.mu.Unlock()
	c.forceCloseTransport()
}

func (c *sshStreamConversation) onWriteWatchdog() {
	c.mu.Lock()
	if !c.writing || c.closed {
		c.mu.Unlock()
		return
	}
	d, kind := c.nextWriteWakeLocked(time.Now())
	if d > 0 {
		c.writeTimer.Reset(d)
		c.mu.Unlock()
		return
	}
	c.writeTimeoutKind = kind
	if c.stickyWriteTimeout == sshTimeoutNone {
		c.stickyWriteTimeout = kind
	}
	c.mu.Unlock()
	c.forceCloseTransport()
}

func (c *sshStreamConversation) SetReadDeadline(t time.Time) error {
	var abort bool
	c.mu.Lock()
	c.readDL = t
	if c.reading && !c.closed {
		d, kind := c.nextReadWakeLocked(time.Now())
		if d <= 0 {
			c.readTimeoutKind = kind
			if c.stickyReadTimeout == sshTimeoutNone {
				c.stickyReadTimeout = kind
			}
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
		c.forceCloseTransport()
	}
	return nil
}

func (c *sshStreamConversation) SetWriteDeadline(t time.Time) error {
	var abort bool
	c.mu.Lock()
	c.writeDL = t
	if c.writing && !c.closed {
		d, kind := c.nextWriteWakeLocked(time.Now())
		if d <= 0 {
			c.writeTimeoutKind = kind
			if c.stickyWriteTimeout == sshTimeoutNone {
				c.stickyWriteTimeout = kind
			}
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
		c.forceCloseTransport()
	}
	return nil
}

func (c *sshStreamConversation) waitSessionBounded() error {
	c.waitOnce.Do(func() {
		done := make(chan error, 1)
		go func() {
			done <- c.session.Wait()
		}()
		idle := c.bounds.IdleTimeout
		if idle <= 0 {
			c.forceCloseTransport()
			<-done
			cerr := transport.NewCarrierFailureError("ssh", transport.ConversationStream, "wait", c.rawDest, "SSH session wait exceeded zero IdleTimeout", nil)
			cerr.Bound = transport.CarrierLimitIdle
			cerr.IdleBound = 0
			c.waitErr = cerr
			return
		}
		timer := time.NewTimer(idle)
		defer timer.Stop()
		select {
		case err := <-done:
			c.waitErr = err
		case <-timer.C:
			c.forceCloseTransport()
			<-done
			cerr := transport.NewCarrierFailureError("ssh", transport.ConversationStream, "wait", c.rawDest, "SSH session wait timed out", nil)
			cerr.Bound = transport.CarrierLimitIdle
			cerr.IdleBound = idle
			c.waitErr = cerr
		}
	})
	return c.waitErr
}

func wrapSessionExitError(phase, rawDest string, waitErr error) error {
	if waitErr == nil {
		return nil
	}
	if errors.Is(waitErr, transport.ErrCarrierFailure) {
		return waitErr
	}
	cerr := transport.NewCarrierFailureError("ssh", transport.ConversationStream, phase, rawDest, "remote Git SSH command exited unsuccessfully", waitErr)
	var exitErr *gossh.ExitError
	if errors.As(waitErr, &exitErr) && exitErr != nil {
		cerr.ExitCode = exitErr.ExitStatus()
		cerr.HasExitCode = true
	}
	return cerr
}

func (c *sshStreamConversation) readTimeoutErr(kind sshTimeoutKind) error {
	if kind == sshTimeoutProto {
		return sshDeadlineTimeoutError{}
	}
	cerr := transport.NewCarrierFailureError("ssh", transport.ConversationStream, "read", c.rawDest, "SSH read timed out", nil)
	cerr.Bound = transport.CarrierLimitIdle
	cerr.IdleBound = c.bounds.IdleTimeout
	return cerr
}

func (c *sshStreamConversation) writeTimeoutErr(kind sshTimeoutKind) error {
	if kind == sshTimeoutProto {
		return sshDeadlineTimeoutError{}
	}
	cerr := transport.NewCarrierFailureError("ssh", transport.ConversationStream, "write", c.rawDest, "SSH write timed out", nil)
	cerr.Bound = transport.CarrierLimitIdle
	cerr.IdleBound = c.bounds.IdleTimeout
	return cerr
}

func (c *sshStreamConversation) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	now := time.Now()
	c.mu.Lock()
	if c.stderrErr != nil {
		err := c.stderrErr
		c.mu.Unlock()
		return 0, err
	}
	if c.stickyReadTimeout != sshTimeoutNone {
		kind := c.stickyReadTimeout
		c.mu.Unlock()
		return 0, c.readTimeoutErr(kind)
	}
	if c.closed {
		c.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	if !c.readDL.IsZero() && !now.Before(c.readDL) {
		c.mu.Unlock()
		return 0, sshDeadlineTimeoutError{}
	}
	if c.bounds.IdleTimeout <= 0 {
		c.stickyReadTimeout = sshTimeoutIdle
		c.mu.Unlock()
		c.forceCloseTransport()
		cerr := transport.NewCarrierFailureError("ssh", transport.ConversationStream, "read", c.rawDest, "SSH read exceeded zero IdleTimeout", nil)
		cerr.Bound = transport.CarrierLimitIdle
		cerr.IdleBound = 0
		return 0, cerr
	}

	rem := c.bounds.MaxResponseBytes - c.bytesRead
	maxRead := len(p)
	if rem <= 0 {
		maxRead = 1
	} else if int64(maxRead) > rem+1 {
		maxRead = int(rem + 1)
	}

	c.reading = true
	c.readTimeoutKind = sshTimeoutNone
	c.readIdleAt = now.Add(c.bounds.IdleTimeout)
	d, kind := c.nextReadWakeLocked(now)
	if d <= 0 {
		c.reading = false
		if c.stickyReadTimeout == sshTimeoutNone {
			c.stickyReadTimeout = kind
		}
		c.mu.Unlock()
		c.forceCloseTransport()
		return 0, c.readTimeoutErr(kind)
	}
	c.armReadTimerLocked(d)
	c.inFlightWg.Add(1)
	c.mu.Unlock()

	n, rErr := c.stdout.Read(p[:maxRead])

	c.mu.Lock()
	c.reading = false
	if c.readTimer != nil {
		c.readTimer.Stop()
	}
	toKind := cmp.Or(c.readTimeoutKind, c.stickyReadTimeout)
	closedNow := c.closed
	var total int64
	if n > 0 {
		c.bytesRead += int64(n)
		total = c.bytesRead
	}
	sErr := c.stderrErr
	c.mu.Unlock()
	c.inFlightWg.Done()

	if n > 0 {
		if sErr != nil {
			_ = c.Close()
			return 0, sErr
		}
		if total > c.bounds.MaxResponseBytes {
			_ = c.Close()
			cerr := transport.NewCarrierFailureError("ssh", transport.ConversationStream, "read", c.rawDest, "SSH response exceeded MaxResponseBytes", nil)
			cerr.Bound = transport.CarrierLimitResponseBytes
			cerr.Limit = c.bounds.MaxResponseBytes
			cerr.Observed = total
			return 0, cerr
		}
	}
	if toKind != sshTimeoutNone && rErr != nil {
		return n, c.readTimeoutErr(toKind)
	}
	if closedNow && rErr != nil {
		return n, io.ErrClosedPipe
	}
	if sErr != nil {
		return n, sErr
	}
	if errors.Is(rErr, io.EOF) {
		_ = c.CloseWrite()
		<-c.stderrDone
		c.mu.Lock()
		sErrAfter := c.stderrErr
		c.mu.Unlock()
		if sErrAfter != nil {
			return n, sErrAfter
		}
		waitErr := c.waitSessionBounded()
		if exitFailure := wrapSessionExitError("wait", c.rawDest, waitErr); exitFailure != nil {
			return n, exitFailure
		}
		return n, io.EOF
	}
	if rErr != nil {
		return n, transport.NewCarrierFailureError("ssh", transport.ConversationStream, "read", c.rawDest, "SSH channel read failed", rErr)
	}
	return n, nil
}

// forceCloseTransport closes the underlying TCP socket and SSH client BEFORE
// closing the SSH session so an in-flight channel packet write holding
// `ch.writeMu` on a full TCP send buffer unblocks immediately without deadlock.
func (c *sshStreamConversation) forceCloseTransport() {
	if c.rawConn != nil {
		_ = c.rawConn.Close()
	}
	if c.client != nil {
		_ = c.client.Close()
	}
	if c.session != nil {
		_ = c.session.Close()
	}
}

const maxSSHWriteChunk = 32 * 1024

func (c *sshStreamConversation) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	now := time.Now()
	c.mu.Lock()
	if c.stderrErr != nil {
		err := c.stderrErr
		c.mu.Unlock()
		return 0, err
	}
	if c.stickyWriteTimeout != sshTimeoutNone {
		kind := c.stickyWriteTimeout
		c.mu.Unlock()
		return 0, c.writeTimeoutErr(kind)
	}
	if c.closed {
		c.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	if !c.writeDL.IsZero() && !now.Before(c.writeDL) {
		c.mu.Unlock()
		return 0, sshDeadlineTimeoutError{}
	}
	nextTotal := c.bytesWritten + int64(len(p))
	if nextTotal > c.bounds.MaxRequestBytes {
		c.mu.Unlock()
		cerr := transport.NewCarrierFailureError("ssh", transport.ConversationStream, "write", c.rawDest, "SSH request exceeded MaxRequestBytes", nil)
		cerr.Bound = transport.CarrierLimitRequestBytes
		cerr.Limit = c.bounds.MaxRequestBytes
		cerr.Observed = nextTotal
		return 0, cerr
	}
	if c.bounds.IdleTimeout <= 0 {
		c.stickyWriteTimeout = sshTimeoutIdle
		c.mu.Unlock()
		c.forceCloseTransport()
		cerr := transport.NewCarrierFailureError("ssh", transport.ConversationStream, "write", c.rawDest, "SSH write exceeded zero IdleTimeout", nil)
		cerr.Bound = transport.CarrierLimitIdle
		cerr.IdleBound = 0
		return 0, cerr
	}
	c.mu.Unlock()

	written := 0
	rem := p
	for len(rem) > 0 {
		chunk := rem
		if len(chunk) > maxSSHWriteChunk {
			chunk = rem[:maxSSHWriteChunk]
		}
		chunkNow := time.Now()
		c.mu.Lock()
		if c.stderrErr != nil {
			err := c.stderrErr
			c.mu.Unlock()
			return written, err
		}
		if c.stickyWriteTimeout != sshTimeoutNone {
			kind := c.stickyWriteTimeout
			c.mu.Unlock()
			return written, c.writeTimeoutErr(kind)
		}
		if c.closed {
			c.mu.Unlock()
			return written, io.ErrClosedPipe
		}
		c.writing = true
		c.writeTimeoutKind = sshTimeoutNone
		c.writeIdleAt = chunkNow.Add(c.bounds.IdleTimeout)
		d, kind := c.nextWriteWakeLocked(chunkNow)
		if d <= 0 {
			c.writing = false
			if c.stickyWriteTimeout == sshTimeoutNone {
				c.stickyWriteTimeout = kind
			}
			c.mu.Unlock()
			c.forceCloseTransport()
			return written, c.writeTimeoutErr(kind)
		}
		c.armWriteTimerLocked(d)
		c.inFlightWg.Add(1)
		c.mu.Unlock()

		n, wErr := c.stdin.Write(chunk)

		c.mu.Lock()
		c.writing = false
		if c.writeTimer != nil {
			c.writeTimer.Stop()
		}
		toKind := cmp.Or(c.writeTimeoutKind, c.stickyWriteTimeout)
		closedNow := c.closed
		if n > 0 {
			c.bytesWritten += int64(n)
			written += n
			rem = rem[n:]
		}
		c.mu.Unlock()
		c.inFlightWg.Done()

		if toKind != sshTimeoutNone && wErr != nil {
			return written, c.writeTimeoutErr(toKind)
		}
		if closedNow && wErr != nil {
			return written, io.ErrClosedPipe
		}
		if wErr != nil {
			return written, transport.NewCarrierFailureError("ssh", transport.ConversationStream, "write", c.rawDest, "SSH channel write failed", wErr)
		}
		if n == 0 {
			return written, io.ErrShortWrite
		}
	}
	return written, nil
}

func (c *sshStreamConversation) CloseWrite() error {
	c.mu.Lock()
	closed := c.closed
	writeDL := c.writeDL
	c.mu.Unlock()
	if closed {
		return nil
	}
	wait := c.bounds.IdleTimeout
	if !writeDL.IsZero() {
		rem := time.Until(writeDL)
		if rem <= 0 {
			c.forceCloseTransport()
			return sshDeadlineTimeoutError{}
		}
		if wait <= 0 || rem < wait {
			wait = rem
		}
	}
	if wait <= 0 {
		c.forceCloseTransport()
		cerr := transport.NewCarrierFailureError("ssh", transport.ConversationStream, "close-write", c.rawDest, "SSH CloseWrite exceeded zero IdleTimeout", nil)
		cerr.Bound = transport.CarrierLimitIdle
		cerr.IdleBound = 0
		return cerr
	}

	c.inFlightWg.Add(1)
	doneCh := make(chan error, 1)
	go func() {
		defer c.inFlightWg.Done()
		doneCh <- c.stdin.Close()
	}()

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case err := <-doneCh:
		if err != nil {
			return transport.NewCarrierFailureError("ssh", transport.ConversationStream, "close-write", c.rawDest, "SSH CloseWrite failed", err)
		}
		return nil
	case <-timer.C:
		c.forceCloseTransport()
		<-doneCh
		cerr := transport.NewCarrierFailureError("ssh", transport.ConversationStream, "close-write", c.rawDest, "SSH CloseWrite timed out", nil)
		cerr.Bound = transport.CarrierLimitIdle
		cerr.IdleBound = wait
		return cerr
	}
}

func (c *sshStreamConversation) Round(ctx context.Context, _ transport.RoundRequest) (io.ReadCloser, error) {
	if ctx == nil {
		panic("transport/ssh: nil context.Context in Conversation.Round is misuse")
	}
	return nil, transport.NewCarrierFailureError("ssh", transport.ConversationStream, "round", c.rawDest, "stateless Round is not supported on an SSH stream conversation", nil)
}

func (c *sshStreamConversation) Close() error {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		activeIO := c.reading || c.writing
		if c.readTimer != nil {
			c.readTimer.Stop()
		}
		if c.writeTimer != nil {
			c.writeTimer.Stop()
		}
		c.mu.Unlock()

		graceWait := min(c.bounds.IdleTimeout, 250*time.Millisecond)
		if graceWait <= 0 || activeIO {
			c.forceCloseTransport()
		} else {
			watchdog := time.AfterFunc(graceWait, func() {
				if c.rawConn != nil {
					_ = c.rawConn.Close()
				}
			})
			_ = c.stdin.Close()
			_ = c.session.Close()
			watchdog.Stop()
			_ = c.client.Close()
			_ = c.rawConn.Close()
		}
		c.inFlightWg.Wait()
		<-c.stderrDone

		c.mu.Lock()
		sErr := c.stderrErr
		c.mu.Unlock()
		if sErr != nil {
			c.closeResult = sErr
			return
		}
		waitErr := c.waitSessionBounded()
		// Note: closing an already-finished or caller-aborted SSH session may
		// return io.EOF or ExitMissingError after explicit session.Close();
		// preserve concrete ExitError exit codes while treating clean post-close
		// teardown without ExitError as nil.
		var exitErr *gossh.ExitError
		if errors.As(waitErr, &exitErr) && exitErr != nil && exitErr.ExitStatus() != 0 {
			c.closeResult = wrapSessionExitError("close", c.rawDest, waitErr)
		}
	})
	return c.closeResult
}
