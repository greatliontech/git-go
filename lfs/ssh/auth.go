// Package ssh implements symmetric Git LFS hybrid SSH authentication
// ("git-lfs-authenticate") and the pure-SSH pkt-line v3 transfer and lock
// protocol ("git-lfs-transfer") over narrow lfs store, authorization, and
// [transport.SSHCommandOpener] interfaces.
package ssh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// DeriveHTTPSFallbackEndpoint derives `https://<host>/<path>[.git]/info/lfs`
// from a parsed SSH [transport.Address] without using the SSH port or
// `lfs.gitprotocol`.
func DeriveHTTPSFallbackEndpoint(addr transport.Address) (string, error) {
	if addr.IsZero() || addr.Kind() != transport.AddressSSH || addr.Host() == "" {
		return "", &lfs.InvalidOptionsError{
			Op:     "ssh-auth-endpoint",
			Option: "Address",
			Reason: "Address must be a non-zero parsed SSH address",
		}
	}
	rawPath := strings.TrimPrefix(addr.Path(), "/")
	rawPath = strings.TrimSuffix(rawPath, "/")
	if rawPath == "" {
		return "", &lfs.InvalidOptionsError{
			Op:     "ssh-auth-endpoint",
			Option: "Address",
			Reason: "SSH address has an empty repository path",
		}
	}
	if !strings.HasSuffix(rawPath, ".git") {
		rawPath += ".git"
	}
	rawPath += "/info/lfs"

	hostExpr := addr.Host()
	if strings.Contains(hostExpr, ":") && !strings.HasPrefix(hostExpr, "[") {
		hostExpr = "[" + hostExpr + "]"
	}
	u := url.URL{
		Scheme: "https",
		Host:   hostExpr,
		Path:   "/" + rawPath,
	}
	return u.String(), nil
}

// AuthenticateOptions configures [Authenticate] using plain scalar fields
// paired with [DefaultAuthenticateOptions].
type AuthenticateOptions struct {
	Address          transport.Address
	Origin           urlpolicy.Origin
	UserInitiated    bool
	Operation        lfs.TransferOperation
	Opener           transport.SSHCommandOpener
	CarrierBounds    transport.CarrierBounds
	AddressFamily    transport.AddressFamily
	URLPolicy        urlpolicy.Policy
	SchemePolicy     transport.SchemePolicy
	HTTPSchemePolicy transport.SchemePolicy
	Credentials      []credential.Source
	Events           transport.EventSink
	MaxJSONBytes     int64
	SafetyMargin     time.Duration
	Now              time.Time
}

// DefaultAuthenticateOptions returns [AuthenticateOptions] initialized with
// [transport.DefaultCarrierBounds], `MaxJSONBytes: 1 MiB`, and a 5s TTL
// `SafetyMargin`.
func DefaultAuthenticateOptions() AuthenticateOptions {
	return AuthenticateOptions{
		CarrierBounds: transport.DefaultCarrierBounds(),
		MaxJSONBytes:  1 << 20,
		SafetyMargin:  5 * time.Second,
	}
}

// Authenticate executes `git-lfs-authenticate <quoted-path> upload|download`
// over `opts.Opener`, reads and validates the bounded JSON reply, applies URL
// and scheme policies to the returned or derived HTTPS endpoint, and clamps any
// advertised lifetime by `opts.SafetyMargin`.
func Authenticate(ctx context.Context, opts AuthenticateOptions) (lfs.HybridToken, error) {
	if ctx == nil {
		panic("lfs/ssh: nil context.Context in Authenticate is misuse")
	}
	if opts.Address.IsZero() || opts.Address.Kind() != transport.AddressSSH {
		return lfs.HybridToken{}, &lfs.InvalidOptionsError{
			Op:     "ssh-authenticate",
			Option: "Address",
			Reason: "Address must be a non-zero parsed SSH address",
		}
	}
	if !opts.Operation.ValidDirection() {
		return lfs.HybridToken{}, &lfs.InvalidOptionsError{
			Op:     "ssh-authenticate",
			Option: "Operation",
			Value:  string(opts.Operation),
			Reason: "Operation must be download or upload",
		}
	}
	if opts.Opener == nil {
		return lfs.HybridToken{}, &lfs.InvalidOptionsError{
			Op:     "ssh-authenticate",
			Option: "Opener",
			Reason: "SSHCommandOpener is required",
		}
	}
	if fn, ok := opts.Opener.(transport.SSHCommandOpenerFunc); ok && fn == nil {
		return lfs.HybridToken{}, &lfs.InvalidOptionsError{
			Op:     "ssh-authenticate",
			Option: "Opener",
			Reason: "nil SSHCommandOpenerFunc",
		}
	}
	if opts.MaxJSONBytes < 0 {
		return lfs.HybridToken{}, &lfs.InvalidOptionsError{
			Op:     "ssh-authenticate",
			Option: "MaxJSONBytes",
			Value:  strconv.FormatInt(opts.MaxJSONBytes, 10),
			Reason: "MaxJSONBytes must be non-negative",
		}
	}
	if opts.SafetyMargin < 0 {
		return lfs.HybridToken{}, &lfs.InvalidOptionsError{
			Op:     "ssh-authenticate",
			Option: "SafetyMargin",
			Reason: "SafetyMargin must be non-negative",
		}
	}
	if err := transport.ValidateCarrierBounds(opts.CarrierBounds, "ssh", "authenticate", opts.Address.Raw()); err != nil {
		return lfs.HybridToken{}, err
	}
	if err := transport.ValidateSSHOptionLookalikes(opts.Address); err != nil {
		return lfs.HybridToken{}, err
	}
	fallbackEndpoint, fbErr := DeriveHTTPSFallbackEndpoint(opts.Address)
	if fbErr != nil {
		return lfs.HybridToken{}, fbErr
	}
	if opts.MaxJSONBytes == 0 {
		return lfs.HybridToken{}, &lfs.LimitExceededError{
			Op:        "ssh-authenticate",
			LimitName: "MaxJSONBytes",
			Limit:     0,
			Reason:    "zero MaxJSONBytes admits no JSON response",
		}
	}

	if err := ctx.Err(); err != nil {
		return lfs.HybridToken{}, err
	}
	if opts.Origin.Kind != "" {
		if err := urlpolicy.Check(ctx, opts.URLPolicy, urlpolicy.URLCheckRequest{
			Target: opts.Address.Raw(),
			Origin: opts.Origin,
		}); err != nil {
			return lfs.HybridToken{}, err
		}
	}
	if opts.SchemePolicy != nil {
		if fn, ok := opts.SchemePolicy.(transport.SchemePolicyFunc); ok && fn == nil {
			return lfs.HybridToken{}, transport.NewCarrierFailureError("ssh", transport.ConversationUnknown, "authenticate", opts.Address.Redacted(), `protocol "ssh" is disabled (nil SchemePolicyFunc)`, nil)
		}
		if !opts.SchemePolicy.AllowScheme(transport.SchemeCheckRequest{
			Scheme:        "ssh",
			UserInitiated: opts.UserInitiated && opts.Origin.Kind == "",
		}) {
			return lfs.HybridToken{}, transport.NewCarrierFailureError("ssh", transport.ConversationUnknown, "authenticate", opts.Address.Redacted(), `protocol "ssh" is disabled by SchemePolicy`, nil)
		}
	}

	conv, err := opts.Opener.OpenSSHCommand(ctx, transport.SSHCommandRequest{
		Address:       opts.Address,
		Origin:        opts.Origin,
		UserInitiated: opts.UserInitiated,
		Program:       "git-lfs-authenticate",
		Args:          []string{string(opts.Operation)},
		Bounds:        opts.CarrierBounds,
		AddressFamily: opts.AddressFamily,
		URLPolicy:     opts.URLPolicy,
		SchemePolicy:  opts.SchemePolicy,
		Credentials:   opts.Credentials,
		Events:        opts.Events,
	})
	if err != nil {
		return lfs.HybridToken{}, err
	}

	rawJSON, readErr := readBoundedBytes(conv.Reader(), opts.MaxJSONBytes)
	closeErr := conv.Close()
	if readErr != nil {
		return lfs.HybridToken{}, readErr
	}
	if closeErr != nil {
		return lfs.HybridToken{}, closeErr
	}

	parsed, parseErr := decodeAuthenticateJSON(rawJSON, fallbackEndpoint)
	if parseErr != nil {
		return lfs.HybridToken{}, parseErr
	}

	effEndpoint := fallbackEndpoint
	checkOrigin := opts.Origin
	if parsed.hasHref && parsed.href != "" {
		effEndpoint = parsed.href
		base := opts.Origin.Base
		if base == "" {
			base = opts.Address.Raw()
		}
		checkOrigin = urlpolicy.Origin{
			Kind:   urlpolicy.OriginHelper,
			Source: "git-lfs-authenticate",
			Base:   base,
		}
	}

	dest, _, _, hasEmbeddedPass, cleanEndpoint, dErr := credential.ParseURL(effEndpoint)
	if dErr != nil || (dest.Scheme() != "http" && dest.Scheme() != "https") {
		return lfs.HybridToken{}, &lfs.EndpointUnavailableError{
			Op:       "ssh-authenticate",
			Endpoint: lfs.RedactEndpoint(effEndpoint),
			Reason:   "authenticate reply href is not a valid HTTP(S) URL",
			Cause:    credential.RedactError(dErr),
		}
	}
	if hasEmbeddedPass {
		effEndpoint = cleanEndpoint
	}

	if checkOrigin.Kind != "" {
		if err := urlpolicy.Check(ctx, opts.URLPolicy, urlpolicy.URLCheckRequest{
			Target: effEndpoint,
			Origin: checkOrigin,
		}); err != nil {
			return lfs.HybridToken{}, err
		}
	}
	httpSchemePol := opts.HTTPSchemePolicy
	if httpSchemePol == nil {
		httpSchemePol = opts.SchemePolicy
	}
	if httpSchemePol != nil {
		userInit := opts.UserInitiated && !(parsed.hasHref && parsed.href != "")
		if !httpSchemePol.AllowScheme(transport.SchemeCheckRequest{
			Scheme:        dest.Scheme(),
			UserInitiated: userInit,
		}) {
			return lfs.HybridToken{}, &lfs.EndpointUnavailableError{
				Op:       "ssh-authenticate",
				Endpoint: lfs.RedactEndpoint(effEndpoint),
				Scheme:   dest.Scheme(),
				Reason:   fmt.Sprintf("HTTP scheme %q is disabled by SchemePolicy", dest.Scheme()),
			}
		}
	}

	if err := lfs.ValidateActionHeaders("ssh-authenticate", effEndpoint, parsed.header); err != nil {
		return lfs.HybridToken{}, err
	}

	now := opts.Now
	if now.IsZero() && (parsed.hasExpiresIn || parsed.expiresAt != "") {
		now = time.Now().UTC()
	}
	var expInOpt opt.Val[int64]
	if parsed.hasExpiresIn {
		expInOpt = opt.Of(parsed.expiresIn)
	}
	rawExp, hasExp, expErr := lfs.ResolveActionExpiry("ssh-authenticate", effEndpoint, now, expInOpt, parsed.expiresAt)
	if expErr != nil {
		return lfs.HybridToken{}, expErr
	}
	var effExp time.Time
	if hasExp {
		effExp = rawExp.Add(-opts.SafetyMargin)
	} else {
		rawExp = time.Time{}
	}

	return lfs.NewHybridToken(lfs.HybridTokenOptions{
		Endpoint:           effEndpoint,
		Destination:        dest,
		Operation:          opts.Operation,
		Headers:            parsed.header,
		RawExpiresAt:       rawExp,
		EffectiveExpiresAt: effExp,
	})
}

func readBoundedBytes(r io.Reader, limit int64) ([]byte, error) {
	lr := &io.LimitedReader{R: r, N: limit + 1}
	data, err := io.ReadAll(lr)
	if int64(len(data)) > limit {
		return nil, &lfs.LimitExceededError{
			Op:          "ssh-authenticate",
			LimitName:   "MaxJSONBytes",
			Limit:       limit,
			Observed:    int64(len(data)),
			HasObserved: true,
			Reason:      "git-lfs-authenticate response exceeded MaxJSONBytes",
		}
	}
	if err != nil {
		return nil, err
	}
	return data, nil
}

type parsedAuthJSON struct {
	href         string
	hasHref      bool
	header       map[string]string
	expiresIn    int64
	hasExpiresIn bool
	expiresAt    string
}

func decodeAuthenticateJSON(raw []byte, endpointHint string) (parsedAuthJSON, error) {
	endpointHint = lfs.RedactEndpoint(endpointHint)
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return parsedAuthJSON{}, &lfs.EndpointUnavailableError{
			Op:       "ssh-authenticate",
			Endpoint: endpointHint,
			Reason:   "empty git-lfs-authenticate JSON output",
		}
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return parsedAuthJSON{}, &lfs.EndpointUnavailableError{
			Op:       "ssh-authenticate",
			Endpoint: endpointHint,
			Reason:   "malformed git-lfs-authenticate JSON",
			Cause:    credential.RedactError(err),
		}
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return parsedAuthJSON{}, &lfs.EndpointUnavailableError{
			Op:       "ssh-authenticate",
			Endpoint: endpointHint,
			Reason:   "git-lfs-authenticate JSON root must be an object",
		}
	}

	var out parsedAuthJSON
	seen := make(map[string]bool, 4)
	for dec.More() {
		kTok, kErr := dec.Token()
		key, ok := kTok.(string)
		if kErr != nil || !ok {
			return parsedAuthJSON{}, &lfs.EndpointUnavailableError{
				Op:       "ssh-authenticate",
				Endpoint: endpointHint,
				Reason:   "malformed object key in git-lfs-authenticate JSON",
			}
		}
		switch key {
		case "href", "header", "expires_in", "expires_at":
			if seen[key] {
				return parsedAuthJSON{}, &lfs.EndpointUnavailableError{
					Op:       "ssh-authenticate",
					Endpoint: endpointHint,
					Reason:   fmt.Sprintf("duplicate known member %q in git-lfs-authenticate JSON", key),
				}
			}
			seen[key] = true
		}

		switch key {
		case "href":
			var s string
			if err := dec.Decode(&s); err != nil {
				return parsedAuthJSON{}, &lfs.EndpointUnavailableError{
					Op:       "ssh-authenticate",
					Endpoint: endpointHint,
					Reason:   "invalid href field in git-lfs-authenticate JSON",
				}
			}
			out.href = s
			out.hasHref = true
		case "header":
			hdrs, hErr := decodeStrictStringMap(dec)
			if hErr != nil {
				return parsedAuthJSON{}, &lfs.EndpointUnavailableError{
					Op:       "ssh-authenticate",
					Endpoint: endpointHint,
					Reason:   hErr.Error(),
				}
			}
			out.header = hdrs
		case "expires_in":
			var num json.Number
			if err := dec.Decode(&num); err != nil {
				return parsedAuthJSON{}, &lfs.EndpointUnavailableError{
					Op:       "ssh-authenticate",
					Endpoint: endpointHint,
					Reason:   "expires_in must be an integer",
				}
			}
			v, iErr := strconv.ParseInt(num.String(), 10, 64)
			if iErr != nil {
				return parsedAuthJSON{}, &lfs.EndpointUnavailableError{
					Op:       "ssh-authenticate",
					Endpoint: endpointHint,
					Reason:   "expires_in must be an exact signed 64-bit integer",
				}
			}
			out.expiresIn = v
			out.hasExpiresIn = true
		case "expires_at":
			var s string
			if err := dec.Decode(&s); err != nil {
				return parsedAuthJSON{}, &lfs.EndpointUnavailableError{
					Op:       "ssh-authenticate",
					Endpoint: endpointHint,
					Reason:   "expires_at must be a string",
				}
			}
			out.expiresAt = s
		default:
			var ignored json.RawMessage
			if err := dec.Decode(&ignored); err != nil {
				return parsedAuthJSON{}, &lfs.EndpointUnavailableError{
					Op:       "ssh-authenticate",
					Endpoint: endpointHint,
					Reason:   "malformed unknown member in git-lfs-authenticate JSON",
				}
			}
		}
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return parsedAuthJSON{}, &lfs.EndpointUnavailableError{
			Op:       "ssh-authenticate",
			Endpoint: endpointHint,
			Reason:   "unterminated git-lfs-authenticate JSON object",
		}
	}
	if _, extraErr := dec.Token(); !errors.Is(extraErr, io.EOF) {
		return parsedAuthJSON{}, &lfs.EndpointUnavailableError{
			Op:       "ssh-authenticate",
			Endpoint: endpointHint,
			Reason:   "unexpected trailing data after git-lfs-authenticate JSON object",
		}
	}
	return out, nil
}

func decodeStrictStringMap(dec *json.Decoder) (map[string]string, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, errors.New("malformed header map")
	}
	if tok == nil {
		return nil, nil
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("header field must be a JSON object")
	}
	m := make(map[string]string)
	for dec.More() {
		kTok, kErr := dec.Token()
		k, ok := kTok.(string)
		if kErr != nil || !ok {
			return nil, errors.New("invalid header key")
		}
		if _, dup := m[k]; dup {
			return nil, fmt.Errorf("duplicate header key %q", lfs.RedactDiagnostic(k))
		}
		vTok, vErr := dec.Token()
		if vErr != nil {
			return nil, errors.New("invalid header value")
		}
		v, ok := vTok.(string)
		if !ok {
			return nil, fmt.Errorf("header %q value must be a string", lfs.RedactDiagnostic(k))
		}
		m[k] = v
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return nil, errors.New("unterminated header map")
	}
	return m, nil
}

// TokenProviderOptions configures [NewTokenProvider] using plain scalar fields
// paired with [DefaultTokenProviderOptions].
type TokenProviderOptions struct {
	Authenticate AuthenticateOptions
	MaxRetries   int
	Clock        object.Clock
}

// DefaultTokenProviderOptions returns [TokenProviderOptions] initialized with
// [DefaultAuthenticateOptions] and `MaxRetries: 1`.
func DefaultTokenProviderOptions() TokenProviderOptions {
	return TokenProviderOptions{
		Authenticate: DefaultAuthenticateOptions(),
		MaxRetries:   1,
	}
}

type tokenCacheKey struct {
	endpoint string
	op       lfs.TransferOperation
}

type inFlightTokenCall struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	tok     lfs.HybridToken
	err     error
}

var _ lfs.HybridTokenProvider = (*TokenProvider)(nil)

// TokenProvider caches destination-bound hybrid SSH authentication tokens per
// `(endpoint, operation)`, clamps lifetime by `SafetyMargin`, reacquires after
// expiry within `MaxRetries`, and coalesces concurrent acquisitions for the
// same `(endpoint, operation)` onto a single in-flight SSH session.
type TokenProvider struct {
	base       AuthenticateOptions
	maxRetries int
	clock      object.Clock

	mu       sync.Mutex
	cached   map[tokenCacheKey]lfs.HybridToken
	inFlight map[tokenCacheKey]*inFlightTokenCall
}

// NewTokenProvider constructs a [*TokenProvider] from opts.
func NewTokenProvider(opts TokenProviderOptions) (*TokenProvider, error) {
	if fn, ok := opts.Clock.(object.ClockFunc); ok && fn == nil {
		return nil, &lfs.InvalidOptionsError{
			Op:     "ssh-token-provider",
			Option: "Clock",
			Reason: "nil object.ClockFunc",
		}
	}
	if opts.MaxRetries < 0 {
		return nil, &lfs.InvalidOptionsError{
			Op:     "ssh-token-provider",
			Option: "MaxRetries",
			Value:  strconv.Itoa(opts.MaxRetries),
			Reason: "MaxRetries must be non-negative",
		}
	}
	opts.Authenticate.Credentials = slices.Clone(opts.Authenticate.Credentials)
	return &TokenProvider{
		base:       opts.Authenticate,
		maxRetries: opts.MaxRetries,
		clock:      opts.Clock,
		cached:     make(map[tokenCacheKey]lfs.HybridToken),
		inFlight:   make(map[tokenCacheKey]*inFlightTokenCall),
	}, nil
}

func (p *TokenProvider) nowOr(explicit time.Time) time.Time {
	if !explicit.IsZero() {
		return explicit.UTC()
	}
	if p.clock != nil {
		return p.clock.Now().UTC()
	}
	if !p.base.Now.IsZero() {
		return p.base.Now.UTC()
	}
	return time.Now().UTC()
}

// Acquire returns a fresh unexpired [lfs.HybridToken] for `op` (and optional
// `endpointHint`, defaulting to the derived HTTPS fallback endpoint when
// empty), coalescing concurrent in-flight SSH `git-lfs-authenticate` handshakes
// for the same `(endpoint, operation)`.
func (p *TokenProvider) Acquire(ctx context.Context, endpointHint string, op lfs.TransferOperation, now time.Time) (lfs.HybridToken, error) {
	if ctx == nil {
		panic("lfs/ssh: nil context.Context in TokenProvider.Acquire is misuse")
	}
	if p == nil {
		return lfs.HybridToken{}, &lfs.InvalidOptionsError{Op: "ssh-token-acquire", Option: "Provider", Reason: "nil TokenProvider"}
	}
	if !op.ValidDirection() {
		return lfs.HybridToken{}, &lfs.InvalidOptionsError{Op: "ssh-token-acquire", Option: "Operation", Value: string(op), Reason: "Operation must be download or upload"}
	}
	if err := ctx.Err(); err != nil {
		return lfs.HybridToken{}, err
	}

	canonicalKey := endpointHint
	if canonicalKey == "" {
		fb, err := DeriveHTTPSFallbackEndpoint(p.base.Address)
		if err != nil {
			return lfs.HybridToken{}, err
		}
		canonicalKey = fb
	}

	curNow := p.nowOr(now)
	maxAttempts := 1 + p.maxRetries
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return lfs.HybridToken{}, err
		}
		tok, fromCache, err := p.acquireOnce(ctx, tokenCacheKey{endpoint: canonicalKey, op: op}, curNow)
		if err != nil {
			return lfs.HybridToken{}, err
		}
		curNow = p.nowOr(now)
		if !tok.ExpiredAt(curNow) {
			return tok, nil
		}
		p.Invalidate(tok.Endpoint(), op)
		if canonicalKey != tok.Endpoint() {
			p.Invalidate(canonicalKey, op)
		}
		if fromCache {
			// A cached token found expired does not consume a network retry slot before refreshing once;
			// count network acquisitions against 1 + MaxRetries.
			attempt--
		}
	}
	return lfs.HybridToken{}, &lfs.EndpointUnavailableError{
		Op:       "ssh-token-acquire",
		Endpoint: lfs.RedactEndpoint(canonicalKey),
		Reason:   "git-lfs-authenticate returned an already-expired token after exhausting retries",
	}
}

func (p *TokenProvider) acquireOnce(ctx context.Context, key tokenCacheKey, now time.Time) (lfs.HybridToken, bool, error) {
	p.mu.Lock()
	if tok, ok := p.cached[key]; ok && !tok.ExpiredAt(now) {
		p.mu.Unlock()
		return tok, true, nil
	}
	call, joined := p.inFlight[key]
	if joined {
		call.waiters++
		p.mu.Unlock()
	} else {
		flightCtx, cancelFlight := context.WithCancel(context.WithoutCancel(ctx))
		call = &inFlightTokenCall{
			done:    make(chan struct{}),
			cancel:  cancelFlight,
			waiters: 1,
		}
		p.inFlight[key] = call
		p.mu.Unlock()

		authOpts := p.base
		authOpts.Operation = key.op
		authOpts.Now = now

		go func() {
			defer cancelFlight()
			tok, err := Authenticate(flightCtx, authOpts)
			p.mu.Lock()
			delete(p.inFlight, key)
			if err == nil && !tok.ExpiredAt(p.nowOr(now)) {
				p.cached[key] = tok
				resolvedKey := tokenCacheKey{endpoint: tok.Endpoint(), op: key.op}
				p.cached[resolvedKey] = tok
			}
			call.tok = tok
			call.err = err
			close(call.done)
			p.mu.Unlock()
		}()
	}

	select {
	case <-call.done:
		p.mu.Lock()
		call.waiters--
		p.mu.Unlock()
		return call.tok, false, call.err
	case <-ctx.Done():
		p.mu.Lock()
		call.waiters--
		last := call.waiters == 0
		if last {
			call.cancel()
		}
		p.mu.Unlock()
		if last {
			<-call.done
		}
		return lfs.HybridToken{}, false, ctx.Err()
	}
}

// Invalidate evicts all cached tokens for `op` matching `endpoint` under either
// their lookup key or their resolved `tok.Endpoint` (for example after an HTTP
// 401 rejection).
func (p *TokenProvider) Invalidate(endpoint string, op lfs.TransferOperation) {
	if p == nil {
		return
	}
	p.mu.Lock()
	for k, tok := range p.cached {
		if k.op == op && (k.endpoint == endpoint || tok.Endpoint() == endpoint) {
			delete(p.cached, k)
		}
	}
	p.mu.Unlock()
}

func wrapSSHServerError(err error, phase, role, path string) error {
	if err == nil {
		return nil
	}
	err = lfs.WrapServerCallbackError(err, phase, role, path)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if lfs.IsRequestDenied(err) {
		if errors.Is(err, transport.ErrRequestDenied) {
			return err
		}
		return &transport.RequestDeniedError{
			Path:   path,
			Reason: lfs.RedactDiagnostic(err.Error()),
			Cause:  err,
		}
	}
	if errors.Is(err, transport.ErrServingFunctionFailed) {
		return err
	}
	return &transport.ServingFunctionFailedError{
		Phase:  phase,
		Role:   role,
		Reason: lfs.RedactDiagnostic(err.Error()),
		Cause:  err,
	}
}

func runServerAuth(ctx context.Context, auth lfs.ServerAuthorizer, req lfs.ServerAuthRequest) error {
	return wrapSSHServerError(lfs.AuthorizeServerCall(ctx, auth, req, "lfs-auth"), "lfs-auth", "ServerAuthorizer", req.Path)
}

// AuthenticateMintRequest carries the verified repository, principal, and
// direction passed to [AuthenticateMinter].
type AuthenticateMintRequest struct {
	Repo      lfs.RepositoryID
	Principal lfs.PrincipalID
	Operation lfs.TransferOperation
	MaxTTL    time.Duration
	Now       time.Time
}

// AuthenticateReply holds the JSON payload minted for a `git-lfs-authenticate`
// server response (`{href, header, expires_in, expires_at}`).
type AuthenticateReply struct {
	Href      string
	Header    map[string]string
	ExpiresIn opt.Val[int64]
	ExpiresAt time.Time
}

// String formats r with header secrets redacted.
func (r AuthenticateReply) String() string {
	return fmt.Sprintf("AuthenticateReply{href=%q, headers=%d}", lfs.RedactEndpoint(r.Href), len(r.Header))
}

// GoString formats r with header secrets redacted.
func (r AuthenticateReply) GoString() string { return r.String() }

// Format implements [fmt.Formatter] with header secrets redacted.
func (r AuthenticateReply) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, r.String()) }

// AuthenticateMinter mints host-controlled hybrid SSH `{href, header,
// expires_in, expires_at}` replies without library-generated signing secrets.
type AuthenticateMinter interface {
	MintAuthenticate(ctx context.Context, req AuthenticateMintRequest) (AuthenticateReply, error)
}

// AuthenticateMinterFunc adapts a function to [AuthenticateMinter].
type AuthenticateMinterFunc func(ctx context.Context, req AuthenticateMintRequest) (AuthenticateReply, error)

// MintAuthenticate invokes f(ctx, req), failing with [*transport.RequestDeniedError]
// when f is nil.
func (f AuthenticateMinterFunc) MintAuthenticate(ctx context.Context, req AuthenticateMintRequest) (AuthenticateReply, error) {
	if ctx == nil {
		panic("lfs/ssh: nil context.Context in AuthenticateMinterFunc.MintAuthenticate is misuse")
	}
	if f == nil {
		return AuthenticateReply{}, &transport.RequestDeniedError{Reason: "nil AuthenticateMinterFunc"}
	}
	if err := ctx.Err(); err != nil {
		return AuthenticateReply{}, err
	}
	return f(ctx, req)
}

// ParseAuthenticateCommand parses an inbound `git-lfs-authenticate
// '<escaped-path>' download|upload` SSH command line without evaluating a
// shell.
func ParseAuthenticateCommand(cmdLine string) (repoPath string, op lfs.TransferOperation, err error) {
	_, pathStr, args, pErr := transport.ParseSSHCustomCommand(cmdLine, "git-lfs-authenticate")
	if pErr != nil {
		return "", "", pErr
	}
	if len(args) != 1 {
		return "", "", transport.NewCarrierFailureError("ssh-server", transport.ConversationStream, "ssh-command", pathStr, "git-lfs-authenticate requires exactly one direction argument (download or upload)", nil)
	}
	dir := lfs.TransferOperation(args[0])
	if !dir.ValidDirection() {
		return "", "", transport.NewCarrierFailureError("ssh-server", transport.ConversationStream, "ssh-command", pathStr, fmt.Sprintf("unsupported git-lfs-authenticate operation %q", args[0]), nil)
	}
	return pathStr, dir, nil
}

// AuthenticateServerOptions configures [ServeAuthenticate] using plain scalar
// fields paired with [DefaultAuthenticateServerOptions].
type AuthenticateServerOptions struct {
	Repo       lfs.RepositoryID
	Principal  lfs.PrincipalID
	Operation  lfs.TransferOperation
	Authorizer lfs.ServerAuthorizer
	Minter     AuthenticateMinter
	MaxTTL     time.Duration
	Clock      object.Clock
}

// DefaultAuthenticateServerOptions returns [AuthenticateServerOptions] with a
// 15-minute `MaxTTL`.
func DefaultAuthenticateServerOptions() AuthenticateServerOptions {
	return AuthenticateServerOptions{
		MaxTTL: 15 * time.Minute,
	}
}

// ServeAuthenticate authorizes `(Repo, Principal, Operation)` and invokes
// `opts.Minter` to emit compact JSON `{href, header, expires_in, expires_at}`
// onto w without requiring `net/http` or an assembled `repository.Repository`.
func ServeAuthenticate(ctx context.Context, w io.Writer, opts AuthenticateServerOptions) error {
	if ctx == nil {
		panic("lfs/ssh: nil context.Context in ServeAuthenticate is misuse")
	}
	if w == nil {
		return &lfs.InvalidOptionsError{Op: "serve-authenticate", Option: "Writer", Reason: "nil output writer"}
	}
	if opts.Repo.IsZero() {
		return &lfs.InvalidOptionsError{Op: "serve-authenticate", Option: "Repo", Reason: "repository identity is required"}
	}
	if !opts.Operation.ValidDirection() {
		return &lfs.InvalidOptionsError{Op: "serve-authenticate", Option: "Operation", Value: string(opts.Operation), Reason: "Operation must be download or upload"}
	}
	if fn, ok := opts.Clock.(object.ClockFunc); ok && fn == nil {
		return &lfs.InvalidOptionsError{Op: "serve-authenticate", Option: "Clock", Reason: "nil object.ClockFunc"}
	}
	if opts.MaxTTL < 0 {
		return &lfs.InvalidOptionsError{Op: "serve-authenticate", Option: "MaxTTL", Reason: "MaxTTL must be non-negative"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := runServerAuth(ctx, opts.Authorizer, lfs.ServerAuthRequest{
		Repo:      opts.Repo,
		Principal: opts.Principal,
		Operation: opts.Operation,
	}); err != nil {
		return err
	}
	if opts.Minter == nil {
		return wrapSSHServerError(&lfs.RequestDeniedError{Reason: "no AuthenticateMinter configured"}, "mint-authenticate", "AuthenticateMinter", "")
	}
	if fn, ok := opts.Minter.(AuthenticateMinterFunc); ok && fn == nil {
		return wrapSSHServerError(&lfs.RequestDeniedError{Reason: "nil AuthenticateMinterFunc"}, "mint-authenticate", "AuthenticateMinter", "")
	}

	var now time.Time
	if opts.Clock != nil {
		now = opts.Clock.Now().UTC()
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	reply, err := opts.Minter.MintAuthenticate(ctx, AuthenticateMintRequest{
		Repo:      opts.Repo,
		Principal: opts.Principal,
		Operation: opts.Operation,
		MaxTTL:    opts.MaxTTL,
		Now:       now,
	})
	if err != nil {
		return wrapSSHServerError(err, "mint-authenticate", "AuthenticateMinter", "")
	}
	if err := lfs.ValidateActionHeaders("serve-authenticate", reply.Href, reply.Header); err != nil {
		return wrapSSHServerError(err, "mint-authenticate", "AuthenticateMinter", "")
	}
	if expIn, ok := reply.ExpiresIn.Get(); ok && (expIn < -lfs.MaxActionExpiresInSeconds || expIn > lfs.MaxActionExpiresInSeconds) {
		return wrapSSHServerError(&lfs.ServingFunctionFailedError{
			Phase:  "mint-authenticate",
			Role:   "AuthenticateMinter",
			Reason: "minted expires_in outside [-2147483647, 2147483647]",
		}, "mint-authenticate", "AuthenticateMinter", "")
	}

	var buf bytes.Buffer
	buf.WriteByte('{')
	wroteField := false
	writeSep := func() {
		if wroteField {
			buf.WriteByte(',')
		}
		wroteField = true
	}
	if reply.Href != "" {
		writeSep()
		buf.WriteString(`"href":`)
		b, _ := json.Marshal(reply.Href)
		buf.Write(b)
	}
	if len(reply.Header) > 0 {
		writeSep()
		buf.WriteString(`"header":{`)
		keys := slices.Sorted(maps.Keys(reply.Header))
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			kb, _ := json.Marshal(k)
			vb, _ := json.Marshal(reply.Header[k])
			buf.Write(kb)
			buf.WriteByte(':')
			buf.Write(vb)
		}
		buf.WriteByte('}')
	}
	if expIn, ok := reply.ExpiresIn.Get(); ok {
		writeSep()
		buf.WriteString(`"expires_in":`)
		buf.WriteString(strconv.FormatInt(expIn, 10))
	}
	if !reply.ExpiresAt.IsZero() {
		writeSep()
		buf.WriteString(`"expires_at":`)
		tb, _ := json.Marshal(reply.ExpiresAt.UTC().Format(time.RFC3339Nano))
		buf.Write(tb)
	}
	buf.WriteByte('}')

	_, wErr := w.Write(buf.Bytes())
	return wErr
}
