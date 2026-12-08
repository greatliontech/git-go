package http

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// AccessMode represents the initial or challenge-selected HTTP authentication
// mode (`none`, `negotiate`, or `basic`).
type AccessMode string

const (
	// AccessNone sends unauthenticated initial requests until challenged by `401`.
	AccessNone AccessMode = "none"
	// AccessNegotiate sends SPNEGO Negotiate authentication on initial requests.
	AccessNegotiate AccessMode = "negotiate"
	// AccessBasic sends HTTP Basic authentication on initial requests.
	AccessBasic AccessMode = "basic"
)

// Valid reports whether m is `"none"`, `"negotiate"`, or `"basic"` (or `""`
// unset, treated as `"none"`).
func (m AccessMode) Valid() bool {
	switch m {
	case "", AccessNone, AccessNegotiate, AccessBasic:
		return true
	default:
		return false
	}
}

// Effective returns `AccessNone` when m is empty and m otherwise.
func (m AccessMode) Effective() AccessMode {
	if m == "" {
		return AccessNone
	}
	return m
}

// String returns the canonical mode name.
func (m AccessMode) String() string { return string(m.Effective()) }

// DefaultUserAgent is the User-Agent header value populated by
// [DefaultExchangeOptions].
const DefaultUserAgent = "git-go-lfs/1.0"

// Bounds holds finite limits for LFS HTTP JSON bodies, headers, object counts,
// pagination pages, redirects, retries, authentication continuation steps,
// retry backoff delay, concurrency, TLS handshake timeout, and payload I/O
// using plain scalar fields whose zero values admit none.
type Bounds struct {
	MaxJSONBytes   int64
	MaxHeaderBytes int
	MaxObjects     int
	MaxPages       int
	MaxRedirects   int
	MaxRetries     int
	MaxAuthSteps   int
	MaxRetryDelay  time.Duration
	Concurrency    int
	TLSTimeout     time.Duration
	PayloadBounds  lfs.IOBounds
}

// DefaultBounds returns standard finite [Bounds] (`MaxJSONBytes: 4 MiB`,
// `MaxHeaderBytes: 64 KiB`, `MaxObjects: 10000`, `MaxPages: 1000`,
// `MaxRedirects: 10`, `MaxRetries: 8`, `MaxAuthSteps: 8`,
// `MaxRetryDelay: 10s`, `Concurrency: 8`, `TLSTimeout: 30s`, and
// [lfs.DefaultIOBounds]).
func DefaultBounds() Bounds {
	return Bounds{
		MaxJSONBytes:   4 << 20,
		MaxHeaderBytes: 65536,
		MaxObjects:     10000,
		MaxPages:       1000,
		MaxRedirects:   10,
		MaxRetries:     8,
		MaxAuthSteps:   8,
		MaxRetryDelay:  10 * time.Second,
		Concurrency:    8,
		TLSTimeout:     30 * time.Second,
		PayloadBounds:  lfs.DefaultIOBounds(),
	}
}

// ValidateBounds checks b for negative fields or invalid payload bounds ahead
// of cancellation or network I/O.
func ValidateBounds(op string, b Bounds) error {
	if b.MaxJSONBytes < 0 {
		return &lfs.InvalidOptionsError{Op: op, Option: "MaxJSONBytes", Reason: "MaxJSONBytes must be non-negative"}
	}
	if b.MaxHeaderBytes < 0 {
		return &lfs.InvalidOptionsError{Op: op, Option: "MaxHeaderBytes", Reason: "MaxHeaderBytes must be non-negative"}
	}
	if b.MaxObjects < 0 {
		return &lfs.InvalidOptionsError{Op: op, Option: "MaxObjects", Reason: "MaxObjects must be non-negative"}
	}
	if b.MaxPages < 0 {
		return &lfs.InvalidOptionsError{Op: op, Option: "MaxPages", Reason: "MaxPages must be non-negative"}
	}
	if b.MaxRedirects < 0 {
		return &lfs.InvalidOptionsError{Op: op, Option: "MaxRedirects", Reason: "MaxRedirects must be non-negative"}
	}
	if b.MaxRetries < 0 {
		return &lfs.InvalidOptionsError{Op: op, Option: "MaxRetries", Reason: "MaxRetries must be non-negative"}
	}
	if b.MaxAuthSteps < 0 {
		return &lfs.InvalidOptionsError{Op: op, Option: "MaxAuthSteps", Reason: "MaxAuthSteps must be non-negative"}
	}
	if b.MaxRetryDelay < 0 {
		return &lfs.InvalidOptionsError{Op: op, Option: "MaxRetryDelay", Reason: "MaxRetryDelay must be non-negative"}
	}
	if b.Concurrency < 0 {
		return &lfs.InvalidOptionsError{Op: op, Option: "Concurrency", Reason: "Concurrency must be non-negative"}
	}
	if b.TLSTimeout < 0 {
		return &lfs.InvalidOptionsError{Op: op, Option: "TLSTimeout", Reason: "TLSTimeout must be non-negative"}
	}
	return lfs.ValidateIOBounds(op, b.PayloadBounds)
}

// ReadBoundedBody reads at most `limit + 1` bytes from r, failing with
// [*lfs.LimitExceededError] as soon as `limit` is exceeded without allocating
// buffers driven by peer Content-Length headers.
func ReadBoundedBody(op, limitName string, r io.Reader, limit int64) ([]byte, error) {
	if limit < 0 {
		return nil, &lfs.InvalidOptionsError{Op: op, Option: limitName, Reason: "limit must be non-negative"}
	}
	lr := &io.LimitedReader{R: r, N: limit + 1}
	var buf bytes.Buffer
	var scratch [8192]byte
	for {
		n, err := lr.Read(scratch[:])
		if n > 0 {
			buf.Write(scratch[:n])
			if int64(buf.Len()) > limit {
				return nil, &lfs.LimitExceededError{
					Op:          op,
					LimitName:   limitName,
					Limit:       limit,
					Observed:    int64(buf.Len()),
					HasObserved: true,
					Reason:      fmt.Sprintf("response body exceeded %s", limitName),
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return buf.Bytes(), nil
			}
			return nil, err
		}
	}
}

// ExtractOrderedChallenges extracts HTTP authentication challenges in exact
// header-value order: all `LFS-Authenticate` values followed by all
// `WWW-Authenticate` values.
func ExtractOrderedChallenges(h http.Header) []string {
	if len(h) == 0 {
		return nil
	}
	lfsVals := h.Values("LFS-Authenticate")
	wwwVals := h.Values("WWW-Authenticate")
	if len(lfsVals) == 0 && len(wwwVals) == 0 {
		return nil
	}
	out := make([]string, 0, len(lfsVals)+len(wwwVals))
	for _, v := range lfsVals {
		if v != "" && !strings.ContainsAny(v, "\x00\r\n") {
			out = append(out, v)
		}
	}
	for _, v := range wwwVals {
		if v != "" && !strings.ContainsAny(v, "\x00\r\n") {
			out = append(out, v)
		}
	}
	return out
}

// SPNEGOTokenProvider produces RFC 4178 SPNEGO initiator tokens for service
// principal `spn` (`HTTP/<host>` without port) without introducing third-party
// Kerberos dependencies or host filesystem reads into Tier 1 `lfs/http`.
type SPNEGOTokenProvider interface {
	NextToken(ctx context.Context, spn string) ([]byte, error)
}

// SPNEGOTokenProviderFunc adapts a function to [SPNEGOTokenProvider].
type SPNEGOTokenProviderFunc func(ctx context.Context, spn string) ([]byte, error)

// NextToken invokes f(ctx, spn), failing when f is nil.
func (f SPNEGOTokenProviderFunc) NextToken(ctx context.Context, spn string) ([]byte, error) {
	if ctx == nil {
		panic("lfs/http: nil context.Context in SPNEGOTokenProviderFunc.NextToken is misuse")
	}
	if f == nil {
		return nil, errors.New("nil SPNEGOTokenProviderFunc")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, spn)
}

// SPNEGOHostResolver resolves the canonical hostname used to construct
// `HTTP/<host>` for SPNEGO Negotiate while keeping `dest` unchanged for
// credential binding.
type SPNEGOHostResolver interface {
	ResolveSPNHost(ctx context.Context, dest credential.Destination) (string, error)
}

// SPNEGOHostResolverFunc adapts a function to [SPNEGOHostResolver].
type SPNEGOHostResolverFunc func(ctx context.Context, dest credential.Destination) (string, error)

// ResolveSPNHost invokes f(ctx, dest), returning `dest.Hostname()` without
// trailing dots when f is nil.
func (f SPNEGOHostResolverFunc) ResolveSPNHost(ctx context.Context, dest credential.Destination) (string, error) {
	if ctx == nil {
		panic("lfs/http: nil context.Context in SPNEGOHostResolverFunc.ResolveSPNHost is misuse")
	}
	if f == nil {
		return strings.TrimRight(dest.Hostname(), "."), nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return f(ctx, dest)
}

// SingleRoundFunc performs a single non-redirecting HTTP round-trip bound to
// `Destination`, enforcing header bounds and TLS peer verification.
type SingleRoundFunc func(ctx context.Context, authHeader string) (*http.Response, error)

// AuthContext carries the destination, credentials, ordered challenges, and
// single-exchange execution callback passed to an [AuthFunc].
type AuthContext struct {
	Destination    credential.Destination
	URLUsername    string
	AllowCleartext bool
	UseHTTPPath    bool
	HadChallenge   bool
	CanReplayBody  bool
	Challenges     []string
	Credentials    []credential.Source
	MaxSteps       int
	Now            time.Time
	DoSingleRound  SingleRoundFunc
}

// AuthFunc performs one destination-bound HTTP authentication conversation
// (such as `basic`, `negotiate`, or a caller-supplied custom scheme) over
// `authCtx.DoSingleRound`.
type AuthFunc func(ctx context.Context, authCtx AuthContext) (*http.Response, error)

// Authenticate invokes f(ctx, authCtx), failing with
// [*lfs.EndpointUnavailableError] when f is nil.
func (f AuthFunc) Authenticate(ctx context.Context, authCtx AuthContext) (*http.Response, error) {
	if ctx == nil {
		panic("lfs/http: nil context.Context in AuthFunc.Authenticate is misuse")
	}
	if f == nil {
		return nil, &lfs.EndpointUnavailableError{
			Op:     "http-auth",
			Reason: "nil AuthFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, authCtx)
}

// BasicAuthFunc returns the ready-made RFC 7617 HTTP Basic (and explicit
// `KindAuthorization`) [AuthFunc] backed by [credential.Select],
// destination/cleartext checks, and source outcome reporting.
func BasicAuthFunc() AuthFunc {
	return func(ctx context.Context, ac AuthContext) (*http.Response, error) {
		if ctx == nil {
			panic("lfs/http: nil context.Context in BasicAuthFunc is misuse")
		}
		if ac.DoSingleRound == nil {
			return nil, &lfs.InvalidOptionsError{
				Op:     "http-auth",
				Option: "DoSingleRound",
				Reason: "DoSingleRound is required",
			}
		}
		if ac.MaxSteps < 0 {
			return nil, &lfs.InvalidOptionsError{
				Op:     "http-auth",
				Option: "MaxSteps",
				Reason: "MaxSteps must be non-negative",
			}
		}
		if ac.MaxSteps == 0 {
			return nil, &lfs.LimitExceededError{
				Op:        "http-auth",
				LimitName: "MaxAuthSteps",
				Limit:     0,
				Reason:    "zero MaxAuthSteps admits no authentication attempts",
			}
		}
		maxSteps := ac.MaxSteps

		hadChallenge := ac.HadChallenge
		challenges := slices.Clone(ac.Challenges)
		var stateHdrs []string
		var lastRejectedSource string

		filteredSources := transport.WrapCredentialRetrySources(ac.Credentials)

		for step := 0; step < maxSteps; step++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			lookupDest := ac.Destination.WithoutHTTPPath(ac.UseHTTPPath)
			ans, found, selErr := credential.Select(ctx, credential.Request{
				Destination: lookupDest,
				Username:    ac.URLUsername,
				WWWAuth:     challenges,
				State:       stateHdrs,
				UseHTTPPath: ac.UseHTTPPath,
				Now:         ac.Now,
			}, false, filteredSources...)
			if selErr != nil {
				return nil, selErr
			}

			if !found {
				if lastRejectedSource != "" {
					return nil, &credential.RefusedError{
						Destination:     ac.Destination,
						Phase:           credential.PhaseSend,
						Source:          lastRejectedSource,
						ChallengeScheme: "Basic",
						StatusCode:      http.StatusUnauthorized,
					}
				}
				if hadChallenge {
					return nil, &credential.NoCredentialError{
						Destination:     ac.Destination,
						Phase:           credential.PhaseGet,
						ChallengeScheme: "Basic",
					}
				}
				// Proactive Basic with no available credential sends unauthenticated once;
				// if challenged with 401, retry with hadChallenge=true.
				resp, rErr := ac.DoSingleRound(ctx, "")
				if rErr != nil {
					return nil, rErr
				}
				if resp.StatusCode != http.StatusUnauthorized || !ac.CanReplayBody {
					return resp, nil
				}
				challenges = ExtractOrderedChallenges(resp.Header)
				drainAndCloseResponse(resp)
				hadChallenge = true
				continue
			}

			cred := ans.Credential()
			authHdr, hErr := cred.AuthorizationHeader(ac.Destination, ac.AllowCleartext)
			if hErr != nil {
				return nil, hErr
			}
			resp, rErr := ac.DoSingleRound(ctx, authHdr)
			if rErr != nil {
				return nil, rErr
			}
			if resp.StatusCode != http.StatusUnauthorized {
				if appErr := ans.ApproveOnce(ctx, ac.UseHTTPPath, ac.Now); appErr != nil {
					drainAndCloseResponse(resp)
					return nil, appErr
				}
				return resp, nil
			}

			challenges = ExtractOrderedChallenges(resp.Header)
			drainAndCloseResponse(resp)
			hadChallenge = true
			lastRejectedSource = ans.SourceName()

			if !ac.CanReplayBody {
				_ = ans.Reject(ctx, ac.UseHTTPPath, ac.Now)
				return nil, &credential.RefusedError{
					Destination:     ac.Destination,
					Phase:           credential.PhaseSend,
					Source:          lastRejectedSource,
					ChallengeScheme: "Basic",
					StatusCode:      http.StatusUnauthorized,
				}
			}

			if cred.Continue() {
				stateHdrs = cred.StateHeaders()
				continue
			}
			stateHdrs = nil
			if rejErr := ans.Reject(ctx, ac.UseHTTPPath, ac.Now); rejErr != nil {
				return nil, rejErr
			}
		}

		return nil, &credential.RefusedError{
			Destination:     ac.Destination,
			Phase:           credential.PhaseSend,
			Source:          lastRejectedSource,
			ChallengeScheme: "Basic",
			StatusCode:      http.StatusUnauthorized,
			Reason:          "exhausted MaxAuthSteps during HTTP Basic authentication",
		}
	}
}

type negotiateLocalFailureError struct {
	cause error
}

func (e *negotiateLocalFailureError) Error() string {
	if e == nil || e.cause == nil {
		return "<nil>"
	}
	return e.cause.Error()
}

func (e *negotiateLocalFailureError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// NegotiateAuthFunc returns the ready-made RFC 4559 HTTP Negotiate [AuthFunc]
// over `provider` and optional `hostResolver`, requesting SPNEGO tokens for
// `HTTP/<host>` without the URL port, encoding padded standard base64, leaving
// any server `WWW-Authenticate` response token unprocessed, and surfacing local
// provider failures to the access-mode state rule.
func NegotiateAuthFunc(provider SPNEGOTokenProvider, hostResolver SPNEGOHostResolver) AuthFunc {
	return func(ctx context.Context, ac AuthContext) (*http.Response, error) {
		if ctx == nil {
			panic("lfs/http: nil context.Context in NegotiateAuthFunc is misuse")
		}
		if ac.DoSingleRound == nil {
			return nil, &lfs.InvalidOptionsError{
				Op:     "http-auth",
				Option: "DoSingleRound",
				Reason: "DoSingleRound is required",
			}
		}
		if provider == nil {
			return nil, &negotiateLocalFailureError{
				cause: &credential.SourceFailedError{
					Destination: ac.Destination,
					Phase:       credential.PhaseGet,
					Source:      "negotiate",
					Reason:      "no SPNEGOTokenProvider configured",
				},
			}
		}
		if fn, ok := provider.(SPNEGOTokenProviderFunc); ok && fn == nil {
			return nil, &negotiateLocalFailureError{
				cause: &credential.SourceFailedError{
					Destination: ac.Destination,
					Phase:       credential.PhaseGet,
					Source:      "negotiate",
					Reason:      "nil SPNEGOTokenProviderFunc",
				},
			}
		}

		spnHost := strings.TrimRight(ac.Destination.Hostname(), ".")
		if hostResolver != nil {
			resolved, rErr := hostResolver.ResolveSPNHost(ctx, ac.Destination)
			if rErr != nil {
				// Host lookup failures MUST end as credential source failed rather than
				// silently falling back!
				if errors.Is(rErr, context.Canceled) || errors.Is(rErr, context.DeadlineExceeded) || errors.Is(rErr, credential.ErrSourceFailed) {
					return nil, rErr
				}
				return nil, &credential.SourceFailedError{
					Destination: ac.Destination,
					Phase:       credential.PhaseGet,
					Source:      "negotiate-spn",
					Cause:       credential.RedactError(rErr),
				}
			}
			if resolved != "" {
				spnHost = strings.TrimRight(resolved, ".")
			}
		}
		spn := "HTTP/" + spnHost

		// Check cleartext consent BEFORE requesting or transmitting SPNEGO token!
		if err := ac.Destination.CheckCleartext(ac.AllowCleartext); err != nil {
			return nil, err
		}

		rawToken, tErr := provider.NextToken(ctx, spn)
		if tErr != nil {
			if errors.Is(tErr, context.Canceled) || errors.Is(tErr, context.DeadlineExceeded) {
				return nil, tErr
			}
			return nil, &negotiateLocalFailureError{
				cause: &credential.SourceFailedError{
					Destination: ac.Destination,
					Phase:       credential.PhaseGet,
					Source:      "negotiate",
					Cause:       credential.RedactError(tErr),
				},
			}
		}
		if len(rawToken) == 0 {
			return nil, &negotiateLocalFailureError{
				cause: &credential.SourceFailedError{
					Destination: ac.Destination,
					Phase:       credential.PhaseGet,
					Source:      "negotiate",
					Reason:      "SPNEGOTokenProvider returned empty token",
				},
			}
		}

		hdr := "Negotiate " + base64.StdEncoding.EncodeToString(rawToken)
		// Server's WWW-Authenticate response token on 2xx is intentionally left
		// unprocessed.
		return ac.DoSingleRound(ctx, hdr)
	}
}

// NegotiateOutcomeRecord records a local SPNEGO provider failure or
// unconfigured provider outcome handed to the access-mode state rule.
type NegotiateOutcomeRecord struct {
	Destination credential.Destination
	Err         error
}

// ExchangeOptions configures [NewExchangeEngine] using plain scalar fields
// paired with [DefaultExchangeOptions].
type ExchangeOptions struct {
	Endpoint                   string
	Origin                     urlpolicy.Origin
	UserInitiated              bool
	HTTPClient                 *http.Client
	Bounds                     Bounds
	InitialAccess              AccessMode
	AllowCleartext             bool
	UseHTTPPath                bool
	InsecureSkipTLSVerify      bool
	RequireExplicitTLSVerifier bool
	TLSPeerVerifier            credential.TLSPeerVerifier
	URLPolicy                  urlpolicy.Policy
	SchemePolicy               transport.SchemePolicy
	Credentials                []credential.Source
	HybridSSHTokens            lfs.HybridTokenProvider
	SPNEGOProvider             SPNEGOTokenProvider
	SPNEGOHostResolver         SPNEGOHostResolver
	AuthFuncs                  map[string]AuthFunc
	UserAgent                  string
	Clock                      object.Clock
}

// DefaultExchangeOptions returns [ExchangeOptions] initialized with
// [DefaultBounds], `InitialAccess: AccessNone`, and `UserAgent: DefaultUserAgent`.
func DefaultExchangeOptions() ExchangeOptions {
	return ExchangeOptions{
		Bounds:        DefaultBounds(),
		InitialAccess: AccessNone,
		UserAgent:     DefaultUserAgent,
	}
}

type originTuple struct {
	scheme string
	host   string
	port   uint16
}

func makeOriginTuple(d credential.Destination) originTuple {
	return originTuple{
		scheme: d.Scheme(),
		host:   d.Hostname(),
		port:   d.EffectivePort(),
	}
}

type exchangeState struct {
	mu                sync.Mutex
	accessByOrigin    map[originTuple]AccessMode
	negotiateOutcomes []NegotiateOutcomeRecord
}

// ExchangeEngine executes single-exchange HTTP calls with explicit policy-gated
// redirect following, cross-origin secret-header stripping, and per-origin
// `AccessMode` (`none`, `negotiate`, `basic`) state transitions without
// mutating caller-owned `*http.Client` instances.
type ExchangeEngine struct {
	opts           ExchangeOptions
	singleClient   *http.Client
	ownedTransport *http.Transport
	endpointDest   credential.Destination
	state          *exchangeState
}

// NewExchangeEngine validates opts and constructs an [*ExchangeEngine].
func NewExchangeEngine(opts ExchangeOptions) (*ExchangeEngine, error) {
	return newExchangeEngineWithState(opts, &exchangeState{
		accessByOrigin: make(map[originTuple]AccessMode),
	}, nil)
}

func newExchangeEngineWithState(opts ExchangeOptions, st *exchangeState, reuseFrom *ExchangeEngine) (*ExchangeEngine, error) {
	if fn, ok := opts.Clock.(object.ClockFunc); ok && fn == nil {
		return nil, &lfs.InvalidOptionsError{
			Op:     "lfs-http-engine",
			Option: "Clock",
			Reason: "nil object.ClockFunc",
		}
	}
	if err := ValidateBounds("lfs-http-engine", opts.Bounds); err != nil {
		return nil, err
	}
	if !opts.InitialAccess.Valid() {
		return nil, &lfs.InvalidOptionsError{
			Op:     "lfs-http-engine",
			Option: "InitialAccess",
			Value:  string(opts.InitialAccess),
			Reason: "InitialAccess must be none, negotiate, or basic",
		}
	}
	var epDest credential.Destination
	if opts.Endpoint != "" {
		d, _, _, _, cleanEP, dErr := credential.ParseURL(opts.Endpoint)
		if dErr != nil || (d.Scheme() != "http" && d.Scheme() != "https") {
			return nil, &lfs.EndpointUnavailableError{
				Op:       "lfs-http-engine",
				Endpoint: lfs.RedactEndpoint(opts.Endpoint),
				Reason:   "Endpoint must be a valid http:// or https:// URL",
				Cause:    credential.RedactError(dErr),
			}
		}
		epDest = d
		opts.Endpoint = cleanEP
	}

	opts.Credentials = slices.Clone(opts.Credentials)
	opts.AuthFuncs = maps.Clone(opts.AuthFuncs)

	var (
		single  *http.Client
		ownedTr *http.Transport
	)
	if reuseFrom != nil &&
		reuseFrom.singleClient != nil &&
		opts.HTTPClient == reuseFrom.opts.HTTPClient &&
		opts.Bounds.TLSTimeout == reuseFrom.opts.Bounds.TLSTimeout {
		single = reuseFrom.singleClient
		ownedTr = reuseFrom.ownedTransport
	} else {
		single, ownedTr = buildSingleExchangeHTTPClient(opts.HTTPClient, opts.Bounds.TLSTimeout)
	}
	if st == nil {
		st = &exchangeState{accessByOrigin: make(map[originTuple]AccessMode)}
	}
	return &ExchangeEngine{
		opts:           opts,
		singleClient:   single,
		ownedTransport: ownedTr,
		endpointDest:   epDest,
		state:          st,
	}, nil
}

func buildSingleExchangeHTTPClient(caller *http.Client, tlsTimeout time.Duration) (*http.Client, *http.Transport) {
	copyClient, ownedTr := transport.CloneSingleHopHTTPClient(caller, tlsTimeout)
	copyClient.Jar = nil
	return copyClient, ownedTr
}

// Close closes any idle pooled HTTP connections owned by e.
func (e *ExchangeEngine) Close() error {
	if e != nil && e.ownedTransport != nil {
		e.ownedTransport.CloseIdleConnections()
	}
	return nil
}

// Endpoint returns the sanitized base endpoint URL configured on e.
func (e *ExchangeEngine) Endpoint() string {
	if e == nil {
		return ""
	}
	return e.opts.Endpoint
}

// Bounds returns the [Bounds] configured on e.
func (e *ExchangeEngine) Bounds() Bounds {
	if e == nil {
		return Bounds{}
	}
	return e.opts.Bounds
}

// Options returns a copy of the [ExchangeOptions] configured on e.
func (e *ExchangeEngine) Options() ExchangeOptions {
	if e == nil {
		return ExchangeOptions{}
	}
	out := e.opts
	out.Credentials = slices.Clone(e.opts.Credentials)
	out.AuthFuncs = maps.Clone(e.opts.AuthFuncs)
	return out
}

// WithOptions validates `opts` and returns a derived [*ExchangeEngine] that
// shares e's per-origin access-mode and Negotiate outcome state without
// mutating e.
func (e *ExchangeEngine) WithOptions(opts ExchangeOptions) (*ExchangeEngine, error) {
	var st *exchangeState
	if e != nil {
		st = e.state
	}
	return newExchangeEngineWithState(opts, st, e)
}

// HasExplicitClock reports whether e was configured with a caller-supplied
// clock rather than falling back to wall-clock [time.Now].
func (e *ExchangeEngine) HasExplicitClock() bool {
	return e != nil && e.opts.Clock != nil
}

// Now returns the current UTC timestamp from e's configured clock (or
// [time.Now] when nil).
func (e *ExchangeEngine) Now() time.Time {
	if e != nil && e.opts.Clock != nil {
		return e.opts.Clock.Now().UTC()
	}
	return time.Now().UTC()
}

// NegotiateOutcomes returns a copy of all recorded local SPNEGO provider
// outcomes handed to the access-mode state rule.
func (e *ExchangeEngine) NegotiateOutcomes() []NegotiateOutcomeRecord {
	if e == nil || e.state == nil {
		return nil
	}
	e.state.mu.Lock()
	defer e.state.mu.Unlock()
	return slices.Clone(e.state.negotiateOutcomes)
}

// AccessModeFor returns the current in-memory [AccessMode] tracked for `dest`'s
// `(scheme, host, effectivePort)` origin.
func (e *ExchangeEngine) AccessModeFor(dest credential.Destination) AccessMode {
	if e == nil || e.state == nil || dest.IsZero() {
		return AccessNone
	}
	e.state.mu.Lock()
	defer e.state.mu.Unlock()
	if m, ok := e.state.accessByOrigin[makeOriginTuple(dest)]; ok {
		return m
	}
	return e.opts.InitialAccess.Effective()
}

func (e *ExchangeEngine) setAccessMode(dest credential.Destination, mode AccessMode) {
	if e == nil || e.state == nil || dest.IsZero() {
		return
	}
	e.state.mu.Lock()
	e.state.accessByOrigin[makeOriginTuple(dest)] = mode.Effective()
	e.state.mu.Unlock()
}

func (e *ExchangeEngine) recordNegotiateOutcome(dest credential.Destination, err error) {
	if e == nil || e.state == nil {
		return
	}
	e.state.mu.Lock()
	e.state.negotiateOutcomes = append(e.state.negotiateOutcomes, NegotiateOutcomeRecord{
		Destination: dest,
		Err:         err,
	})
	e.state.mu.Unlock()
}

// ExchangeRequest describes one logical HTTP exchange (batch, action, or lock
// API call) executed by [ExchangeEngine.Do].
type ExchangeRequest struct {
	Op                 string
	Method             string
	URL                string
	Origin             urlpolicy.Origin
	UserInitiated      bool
	Operation          lfs.TransferOperation
	Headers            map[string]string
	ActionHeaders      map[string]string
	Authenticated      bool
	UseHybridSSH       bool
	OpenBody           func() (io.ReadCloser, int64, error)
	OnResponseReceived func(statusCode int)
	KnownLength        opt.Val[int64]
}

// Do executes req using single-exchange HTTP calls, enforcing URL/scheme
// policies on the initial URL and every redirect hop, stripping secret-bearing
// headers on cross-origin redirects, and running the destination-bound
// `AccessMode` (`none`, `negotiate`, `basic`) authentication state machine.
func (e *ExchangeEngine) Do(ctx context.Context, req ExchangeRequest) (*http.Response, error) {
	if ctx == nil {
		panic("lfs/http: nil context.Context in ExchangeEngine.Do is misuse")
	}
	if e == nil {
		return nil, &lfs.InvalidOptionsError{Op: req.Op, Option: "Engine", Reason: "nil ExchangeEngine"}
	}
	if req.Method == "" || req.URL == "" {
		return nil, &lfs.InvalidOptionsError{Op: req.Op, Option: "URL", Reason: "HTTP method and URL are required"}
	}
	if err := lfs.ValidateActionHeaders(req.Op, req.URL, req.Headers); err != nil {
		return nil, err
	}
	if err := lfs.ValidateActionHeaders(req.Op, req.URL, req.ActionHeaders); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	curMethod := req.Method
	curURL := req.URL
	curOrigin := req.Origin
	if curOrigin.Kind == "" {
		curOrigin = e.opts.Origin
	}
	userInit := req.UserInitiated || e.opts.UserInitiated
	openBody := req.OpenBody
	knownLen, hasLen := req.KnownLength.Get()

	initialDest, _, _, _, _, initErr := credential.ParseURL(curURL)
	if initErr != nil || (initialDest.Scheme() != "http" && initialDest.Scheme() != "https") {
		return nil, &lfs.EndpointUnavailableError{
			Op:       req.Op,
			Endpoint: lfs.RedactEndpoint(curURL),
			Reason:   "target URL is not a valid http:// or https:// URL",
			Cause:    credential.RedactError(initErr),
		}
	}

	actionOrigin := initialDest
	actionHdrs := maps.Clone(req.ActionHeaders)
	allowHybrid := req.UseHybridSSH && e.opts.HybridSSHTokens != nil

	for hop := 0; ; hop++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dest, urlUser, urlPass, hasURLPass, cleanURL, pErr := credential.ParseURL(curURL)
		if pErr != nil || (dest.Scheme() != "http" && dest.Scheme() != "https") {
			return nil, &lfs.EndpointUnavailableError{
				Op:       req.Op,
				Endpoint: lfs.RedactEndpoint(curURL),
				Reason:   "target URL is not a valid http:// or https:// URL",
				Cause:    credential.RedactError(pErr),
			}
		}

		// URL policy and scheme policy BEFORE contact!
		if curOrigin.Kind != "" {
			if err := urlpolicy.Check(ctx, e.opts.URLPolicy, urlpolicy.URLCheckRequest{
				Target: cleanURL,
				Origin: curOrigin,
			}); err != nil {
				return nil, err
			}
		}
		if e.opts.SchemePolicy != nil {
			if !e.opts.SchemePolicy.AllowScheme(transport.SchemeCheckRequest{
				Scheme:        dest.Scheme(),
				UserInitiated: userInit && hop == 0,
			}) {
				return nil, &lfs.EndpointUnavailableError{
					Op:       req.Op,
					Endpoint: lfs.RedactEndpoint(cleanURL),
					Scheme:   dest.Scheme(),
					Reason:   fmt.Sprintf("HTTP scheme %q is disabled by SchemePolicy", dest.Scheme()),
				}
			}
		}

		// Drop secret-bearing headers and hybrid SSH auth when redirected across
		// origins!
		var hopActionHeaders map[string]string
		hopPublicHeaders := req.Headers
		if actionOrigin.SameOrigin(dest) {
			if len(actionHdrs) > 0 {
				hopActionHeaders = actionHdrs
			}
		} else if len(req.Headers) > 0 {
			hopPublicHeaders = stripSecretHeaders(req.Headers)
		}

		var sources []credential.Source
		if hasURLPass {
			if embeddedCred, cErr := credential.NewBasic(dest, urlUser, urlPass, credential.BasicOptions{Ephemeral: true}); cErr == nil {
				sources = append(sources, credential.GetterFunc(func(_ context.Context, r credential.Request) (credential.Credential, bool, error) {
					if !dest.SameOrigin(r.Destination) {
						return credential.Credential{}, false, nil
					}
					return embeddedCred, true, nil
				}))
			}
		}
		sources = append(sources, e.opts.Credentials...)

		useHybridHere := allowHybrid && (e.endpointDest.IsZero() || e.endpointDest.SameOrigin(dest))
		resp, exErr := e.executeAtDestination(ctx, destExchangeSpec{
			op:            req.Op,
			method:        curMethod,
			cleanURL:      cleanURL,
			dest:          dest,
			urlUsername:   urlUser,
			operation:     req.Operation,
			publicHeaders: hopPublicHeaders,
			actionHeaders: hopActionHeaders,
			authenticated: req.Authenticated && actionOrigin.SameOrigin(dest),
			useHybridSSH:  useHybridHere,
			sources:       sources,
			openBody:      openBody,
			onResponse:    req.OnResponseReceived,
			hasKnownLen:   hasLen,
			knownLen:      knownLen,
		})
		if exErr != nil {
			return nil, exErr
		}

		if !isRedirectStatus(resp.StatusCode) {
			return resp, nil
		}

		loc := resp.Header.Get("Location")
		drainAndCloseResponse(resp)
		if loc == "" {
			return nil, &lfs.EndpointUnavailableError{
				Op:         req.Op,
				Endpoint:   lfs.RedactEndpoint(cleanURL),
				StatusCode: resp.StatusCode,
				Reason:     "HTTP redirect response missing Location header",
			}
		}
		if hop >= e.opts.Bounds.MaxRedirects {
			return nil, &lfs.LimitExceededError{
				Op:          req.Op,
				LimitName:   "MaxRedirects",
				Limit:       int64(e.opts.Bounds.MaxRedirects),
				Observed:    int64(hop + 1),
				HasObserved: true,
				Reason:      "HTTP redirect count exceeded MaxRedirects",
			}
		}

		baseParsed, _ := url.Parse(cleanURL)
		locParsed, lErr := url.Parse(loc)
		if lErr != nil {
			return nil, &lfs.EndpointUnavailableError{
				Op:         req.Op,
				Endpoint:   lfs.RedactEndpoint(cleanURL),
				StatusCode: resp.StatusCode,
				Reason:     "malformed redirect Location URL",
				Cause:      credential.RedactError(lErr),
			}
		}
		nextURL := baseParsed.ResolveReference(locParsed).String()

		switch resp.StatusCode {
		case http.StatusSeeOther:
			if curMethod != http.MethodGet && curMethod != http.MethodHead {
				curMethod = http.MethodGet
				openBody = nil
				hasLen = false
				knownLen = 0
			}
		case http.StatusMovedPermanently, http.StatusFound:
			if curMethod == http.MethodPost {
				curMethod = http.MethodGet
				openBody = nil
				hasLen = false
				knownLen = 0
			}
		case http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
			// Preserve method and body; if body was non-nil and cannot be re-opened, fail cleanly.
			if openBody == nil && hasLen && knownLen > 0 {
				return nil, &lfs.EndpointUnavailableError{
					Op:         req.Op,
					Endpoint:   lfs.RedactEndpoint(cleanURL),
					StatusCode: resp.StatusCode,
					Reason:     "cannot replay non-rewindable request body across 307/308 redirect",
				}
			}
		}

		nextCheck := urlpolicy.URLCheckRequest{
			Target: cleanURL,
			Origin: curOrigin,
		}.WithRedirect(nextURL)
		curURL = nextURL
		curOrigin = nextCheck.Origin
	}
}

func isRedirectStatus(code int) bool {
	return transport.IsHTTPRedirectStatus(code)
}

var errHopIdleTimedOut = errors.New("HTTP exchange idle timeout exceeded")

type hopIdleController struct {
	idle     time.Duration
	cancel   context.CancelCauseFunc
	timedOut atomic.Bool

	mu      sync.Mutex
	timer   *time.Timer
	stopped bool
}

func newHopIdleController(idle time.Duration, cancel context.CancelCauseFunc) *hopIdleController {
	return &hopIdleController{
		idle:   idle,
		cancel: cancel,
	}
}

func (h *hopIdleController) armOrReset() {
	if h == nil || h.idle <= 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopped {
		return
	}
	if h.timer == nil {
		h.timer = time.AfterFunc(h.idle, func() {
			h.timedOut.Store(true)
			h.cancel(errHopIdleTimedOut)
		})
		return
	}
	h.timer.Reset(h.idle)
}

func (h *hopIdleController) disarm() {
	if h == nil {
		return
	}
	h.mu.Lock()
	if h.timer != nil {
		h.timer.Stop()
	}
	h.mu.Unlock()
}

func (h *hopIdleController) closeHop() {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.stopped = true
	if h.timer != nil {
		h.timer.Stop()
	}
	h.mu.Unlock()
	h.cancel(nil)
}

type idleTouchReadCloser struct {
	rc  io.ReadCloser
	ctl *hopIdleController
}

func (r *idleTouchReadCloser) Read(p []byte) (int, error) {
	r.ctl.armOrReset()
	n, err := r.rc.Read(p)
	if n > 0 || err == nil {
		r.ctl.armOrReset()
	}
	return n, err
}

func (r *idleTouchReadCloser) Close() error {
	return r.rc.Close()
}

type idleWatchReadCloser struct {
	rc       io.ReadCloser
	ctl      *hopIdleController
	rCtx     context.Context
	op       string
	cleanURL string
}

func (r *idleWatchReadCloser) Read(p []byte) (int, error) {
	if err := r.rCtx.Err(); err != nil {
		return 0, err
	}
	r.ctl.armOrReset()
	n, err := r.rc.Read(p)
	r.ctl.disarm()
	if err != nil && !errors.Is(err, io.EOF) {
		if cErr := r.rCtx.Err(); cErr != nil {
			return n, cErr
		}
		if r.ctl.timedOut.Load() {
			cerr := transport.NewCarrierFailureError("http", transport.ConversationStateless, r.op, r.cleanURL, "HTTP response body read timed out", errHopIdleTimedOut)
			cerr.Bound = transport.CarrierLimitIdle
			cerr.IdleBound = r.ctl.idle
			return n, cerr
		}
	}
	return n, err
}

func (r *idleWatchReadCloser) Close() error {
	err := r.rc.Close()
	r.ctl.closeHop()
	return err
}

type destExchangeSpec struct {
	op            string
	method        string
	cleanURL      string
	dest          credential.Destination
	urlUsername   string
	operation     lfs.TransferOperation
	publicHeaders map[string]string
	actionHeaders map[string]string
	authenticated bool
	useHybridSSH  bool
	sources       []credential.Source
	openBody      func() (io.ReadCloser, int64, error)
	onResponse    func(statusCode int)
	hasKnownLen   bool
	knownLen      int64
}

func (e *ExchangeEngine) executeAtDestination(ctx context.Context, spec destExchangeSpec) (*http.Response, error) {
	now := e.Now()
	canReplay := spec.openBody != nil || !spec.hasKnownLen || spec.knownLen == 0

	// Check cleartext consent BEFORE transmitting any supplied action headers or
	// secret-bearing public headers!
	if len(spec.actionHeaders) > 0 || hasSecretActionHeader(spec.publicHeaders) {
		if err := spec.dest.CheckCleartext(e.opts.AllowCleartext); err != nil {
			return nil, err
		}
	}

	makeSingleRound := func(extraHeaders map[string]string) SingleRoundFunc {
		return func(rCtx context.Context, authHeader string) (*http.Response, error) {
			if err := rCtx.Err(); err != nil {
				return nil, err
			}
			var bodyRC io.ReadCloser
			contentLen := int64(-1)
			if spec.openBody != nil {
				rc, sz, bErr := spec.openBody()
				if bErr != nil {
					return nil, bErr
				}
				bodyRC = rc
				contentLen = sz
			} else if spec.hasKnownLen {
				contentLen = spec.knownLen
			}

			idle := e.opts.Bounds.PayloadBounds.IdleTimeout
			reqCtx := rCtx
			var hopCtl *hopIdleController
			if idle > 0 {
				var cancelHop context.CancelCauseFunc
				reqCtx, cancelHop = context.WithCancelCause(rCtx)
				hopCtl = newHopIdleController(idle, cancelHop)
				if bodyRC != nil {
					bodyRC = &idleTouchReadCloser{rc: bodyRC, ctl: hopCtl}
				}
			}

			httpReq, nErr := http.NewRequestWithContext(reqCtx, spec.method, spec.cleanURL, bodyRC)
			if nErr != nil {
				if bodyRC != nil {
					_ = bodyRC.Close()
				}
				hopCtl.closeHop()
				return nil, credential.RedactError(nErr)
			}
			if contentLen >= 0 {
				httpReq.ContentLength = contentLen
			}
			httpReq.Header.Set("User-Agent", e.opts.UserAgent)
			for k, v := range spec.publicHeaders {
				httpReq.Header.Set(k, v)
			}
			for k, v := range extraHeaders {
				httpReq.Header.Set(k, v)
			}
			if authHeader != "" {
				httpReq.Header.Set("Authorization", authHeader)
			}

			hopCtl.armOrReset()
			resp, doErr := e.singleClient.Do(httpReq)
			hopCtl.disarm()
			if doErr != nil {
				timedOut := hopCtl != nil && hopCtl.timedOut.Load()
				hopCtl.closeHop()
				if rCtx.Err() != nil && (errors.Is(doErr, context.Canceled) || errors.Is(doErr, context.DeadlineExceeded)) {
					return nil, rCtx.Err()
				}
				if timedOut {
					cerr := transport.NewCarrierFailureError("http", transport.ConversationStateless, spec.op, spec.cleanURL, "HTTP exchange idle timeout exceeded", errHopIdleTimedOut)
					cerr.Bound = transport.CarrierLimitIdle
					cerr.IdleBound = idle
					return nil, cerr
				}
				return nil, transport.NewCarrierFailureError("http", transport.ConversationStateless, spec.op, spec.cleanURL, "HTTP exchange failed", credential.RedactError(doErr))
			}
			if hopCtl != nil {
				if resp.Body != nil {
					resp.Body = &idleWatchReadCloser{
						rc:       resp.Body,
						ctl:      hopCtl,
						rCtx:     rCtx,
						op:       spec.op,
						cleanURL: spec.cleanURL,
					}
				} else {
					hopCtl.closeHop()
				}
			}
			if spec.onResponse != nil {
				spec.onResponse(resp.StatusCode)
			}

			// Enforce MaxHeaderBytes on response headers.
			hdrBytes := estimateHeaderBytes(resp.Header)
			if hdrBytes > e.opts.Bounds.MaxHeaderBytes {
				drainAndCloseResponse(resp)
				return nil, &lfs.LimitExceededError{
					Op:          spec.op,
					LimitName:   "MaxHeaderBytes",
					Limit:       int64(e.opts.Bounds.MaxHeaderBytes),
					Observed:    int64(hdrBytes),
					HasObserved: true,
					Reason:      "HTTP response headers exceeded MaxHeaderBytes",
				}
			}

			// Enforce explicit TLS peer verification when configured.
			if spec.dest.Scheme() == "https" && (e.opts.TLSPeerVerifier != nil || e.opts.RequireExplicitTLSVerifier) {
				var rawCerts [][]byte
				if resp.TLS != nil {
					for _, cert := range resp.TLS.PeerCertificates {
						if cert != nil {
							rawCerts = append(rawCerts, cert.Raw)
						}
					}
				}
				if vErr := credential.VerifyTLSPeer(rCtx, e.opts.TLSPeerVerifier, spec.dest, rawCerts, credential.TLSVerifyOptions{
					InsecureSkipVerify: e.opts.InsecureSkipTLSVerify,
				}); vErr != nil {
					drainAndCloseResponse(resp)
					return nil, vErr
				}
			}
			return resp, nil
		}
	}

	var challenges []string
	hadChallenge := false

	// 1. Hybrid SSH authentication headers (`git-lfs-authenticate`) when active.
	if spec.useHybridSSH && e.opts.HybridSSHTokens != nil && spec.operation.ValidDirection() {
		sshOp := spec.operation
		maxSSHAttempts := 2
		for sshAttempt := 0; sshAttempt < maxSSHAttempts; sshAttempt++ {
			tok, tErr := e.opts.HybridSSHTokens.Acquire(ctx, e.opts.Endpoint, sshOp, e.Now())
			if tErr != nil {
				return nil, tErr
			}
			if !tok.Destination().SameOrigin(spec.dest) {
				break
			}
			sshHdrs, hErr := tok.HeadersFor(spec.dest, sshOp, e.opts.AllowCleartext, e.Now())
			if hErr != nil {
				if errors.Is(hErr, credential.ErrCleartextRefused) {
					return nil, hErr
				}
				e.opts.HybridSSHTokens.Invalidate(tok.Endpoint(), sshOp)
				continue
			}
			merged := maps.Clone(sshHdrs)
			if merged == nil {
				merged = make(map[string]string, len(spec.actionHeaders))
			}
			maps.Copy(merged, spec.actionHeaders)

			resp, rErr := makeSingleRound(merged)(ctx, "")
			if rErr != nil {
				return nil, rErr
			}
			if resp.StatusCode != http.StatusUnauthorized {
				return resp, nil
			}
			challenges = ExtractOrderedChallenges(resp.Header)
			drainAndCloseResponse(resp)
			e.opts.HybridSSHTokens.Invalidate(tok.Endpoint(), sshOp)
			hadChallenge = true
			if !canReplay {
				return nil, &credential.RefusedError{
					Destination: spec.dest,
					Phase:       credential.PhaseSend,
					Source:      "git-lfs-authenticate",
					StatusCode:  http.StatusUnauthorized,
				}
			}
			break
		}
	}

	// 2. Explicit action `Authorization` or `authenticated: true` suppresses
	// proactive credentials until rejected with 401!
	explicitAuth := hasAuthorizationKey(spec.actionHeaders)
	if !hadChallenge && (spec.authenticated || explicitAuth) {
		resp, rErr := makeSingleRound(spec.actionHeaders)(ctx, "")
		if rErr != nil {
			return nil, rErr
		}
		if resp.StatusCode != http.StatusUnauthorized {
			return resp, nil
		}
		challenges = ExtractOrderedChallenges(resp.Header)
		drainAndCloseResponse(resp)
		hadChallenge = true
		if !canReplay {
			return nil, &credential.RefusedError{
				Destination: spec.dest,
				Phase:       credential.PhaseSend,
				Source:      "lfs-action",
				StatusCode:  http.StatusUnauthorized,
			}
		}
	}

	// Strip any rejected explicit Authorization header from actionHeaders before challenge retry.
	strippedActionHdrs := stripAuthorizationKey(spec.actionHeaders)
	roundFn := makeSingleRound(strippedActionHdrs)

	// 3. Destination-bound `AccessMode` state machine (`none`, `negotiate`,
	// `basic`).
	remaining := map[AccessMode]bool{
		AccessNone:      !hadChallenge,
		AccessNegotiate: true,
		AccessBasic:     true,
	}
	curMode := e.AccessModeFor(spec.dest)
	if hadChallenge && curMode == AccessNone {
		curMode = selectChallengeMode(challenges, remaining)
		e.setAccessMode(spec.dest, curMode)
	}

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		switch curMode {
		case AccessNone:
			resp, rErr := roundFn(ctx, "")
			if rErr != nil {
				return nil, rErr
			}
			if resp.StatusCode != http.StatusUnauthorized || !canReplay {
				return resp, nil
			}
			challenges = ExtractOrderedChallenges(resp.Header)
			drainAndCloseResponse(resp)
			hadChallenge = true
			delete(remaining, AccessNone)
			curMode = selectChallengeMode(challenges, remaining)
			e.setAccessMode(spec.dest, curMode)

		case AccessNegotiate:
			authFn := NegotiateAuthFunc(e.opts.SPNEGOProvider, e.opts.SPNEGOHostResolver)
			if custom, hasCustom := e.lookupAuthFunc("negotiate"); hasCustom {
				if custom == nil {
					return nil, &lfs.EndpointUnavailableError{
						Op:       spec.op,
						Endpoint: lfs.RedactEndpoint(spec.cleanURL),
						Scheme:   "negotiate",
						Reason:   "HTTP authentication function for negotiate is nil",
					}
				}
				authFn = custom
			}
			resp, nErr := authFn.Authenticate(ctx, AuthContext{
				Destination:    spec.dest,
				URLUsername:    spec.urlUsername,
				AllowCleartext: e.opts.AllowCleartext,
				UseHTTPPath:    e.opts.UseHTTPPath,
				HadChallenge:   hadChallenge,
				CanReplayBody:  canReplay,
				Challenges:     challenges,
				Credentials:    spec.sources,
				MaxSteps:       e.opts.Bounds.MaxAuthSteps,
				Now:            now,
				DoSingleRound:  roundFn,
			})
			var localNegErr *negotiateLocalFailureError
			if errors.As(nErr, &localNegErr) {
				// Record local SPNEGO provider failure as source outcome and advance
				// access-mode state rule!
				e.recordNegotiateOutcome(spec.dest, localNegErr.cause)
				delete(remaining, AccessNegotiate)
				delete(remaining, AccessNone)
				if !remaining[AccessBasic] {
					return nil, &credential.RefusedError{
						Destination:     spec.dest,
						Phase:           credential.PhaseSend,
						ChallengeScheme: "Negotiate",
						StatusCode:      http.StatusUnauthorized,
						Cause:           localNegErr.cause,
					}
				}
				curMode = selectChallengeMode(challenges, remaining)
				e.setAccessMode(spec.dest, curMode)
				continue
			}
			if nErr != nil {
				return nil, nErr
			}
			if resp.StatusCode != http.StatusUnauthorized {
				return resp, nil
			}
			challenges = ExtractOrderedChallenges(resp.Header)
			drainAndCloseResponse(resp)
			hadChallenge = true
			delete(remaining, AccessNegotiate)
			delete(remaining, AccessNone)
			if !canReplay || !remaining[AccessBasic] {
				return nil, &credential.RefusedError{
					Destination:     spec.dest,
					Phase:           credential.PhaseSend,
					ChallengeScheme: "Negotiate",
					StatusCode:      http.StatusUnauthorized,
				}
			}
			curMode = selectChallengeMode(challenges, remaining)
			e.setAccessMode(spec.dest, curMode)

		default:
			schemeKey := strings.ToLower(string(curMode))
			var authFn AuthFunc
			if custom, hasCustom := e.lookupAuthFunc(schemeKey); hasCustom {
				if custom == nil {
					return nil, &lfs.EndpointUnavailableError{
						Op:       spec.op,
						Endpoint: lfs.RedactEndpoint(spec.cleanURL),
						Scheme:   schemeKey,
						Reason:   fmt.Sprintf("HTTP authentication function for %q is unavailable", schemeKey),
					}
				}
				authFn = custom
			} else if curMode == AccessBasic {
				authFn = BasicAuthFunc()
			} else {
				return nil, &lfs.EndpointUnavailableError{
					Op:       spec.op,
					Endpoint: lfs.RedactEndpoint(spec.cleanURL),
					Scheme:   schemeKey,
					Reason:   fmt.Sprintf("unsupported HTTP authentication scheme %q", schemeKey),
				}
			}

			resp, bErr := authFn.Authenticate(ctx, AuthContext{
				Destination:    spec.dest,
				URLUsername:    spec.urlUsername,
				AllowCleartext: e.opts.AllowCleartext,
				UseHTTPPath:    e.opts.UseHTTPPath,
				HadChallenge:   hadChallenge,
				CanReplayBody:  canReplay,
				Challenges:     challenges,
				Credentials:    spec.sources,
				MaxSteps:       e.opts.Bounds.MaxAuthSteps,
				Now:            now,
				DoSingleRound:  roundFn,
			})
			if bErr != nil {
				// If Basic found no credential or rejected on 401 and Negotiate is still
				// untried and named by challenge, try Negotiate!
				delete(remaining, AccessBasic)
				delete(remaining, AccessNone)
				if (errors.Is(bErr, credential.ErrCredentialRefused) || errors.Is(bErr, credential.ErrNoCredential)) &&
					remaining[AccessNegotiate] &&
					challengeNamesMode(challenges, AccessNegotiate) &&
					canReplay {
					curMode = AccessNegotiate
					e.setAccessMode(spec.dest, curMode)
					continue
				}
				return nil, bErr
			}
			return resp, nil
		}
	}
}

func (e *ExchangeEngine) lookupAuthFunc(schemeLower string) (AuthFunc, bool) {
	if len(e.opts.AuthFuncs) == 0 {
		return nil, false
	}
	for k, fn := range e.opts.AuthFuncs {
		if strings.EqualFold(k, schemeLower) {
			return fn, true
		}
	}
	return nil, false
}

func selectChallengeMode(challenges []string, remaining map[AccessMode]bool) AccessMode {
	for _, raw := range challenges {
		for _, scheme := range extractChallengeSchemes(raw) {
			switch scheme {
			case "negotiate":
				if remaining[AccessNegotiate] {
					return AccessNegotiate
				}
			case "basic":
				if remaining[AccessBasic] {
					return AccessBasic
				}
			}
		}
	}
	if remaining[AccessBasic] {
		return AccessBasic
	}
	if remaining[AccessNegotiate] {
		return AccessNegotiate
	}
	return AccessBasic
}

func challengeNamesMode(challenges []string, target AccessMode) bool {
	want := strings.ToLower(string(target))
	for _, raw := range challenges {
		if slices.Contains(extractChallengeSchemes(raw), want) {
			return true
		}
	}
	return false
}

// extractChallengeSchemes splits an RFC 9110 `WWW-Authenticate` /
// `LFS-Authenticate` header value into lowercase scheme names in wire order,
// handling comma-separated challenges while ignoring commas inside quoted-string
// parameters and `token68` / `key=val` parameters.
func extractChallengeSchemes(raw string) []string {
	var schemes []string
	inQuotes := false
	escaped := false
	segStart := 0
	emitSegment := func(seg string) {
		trimmed := strings.TrimSpace(seg)
		if trimmed == "" {
			return
		}
		tok := trimmed
		if sp := strings.IndexAny(trimmed, " \t"); sp >= 0 {
			tok = trimmed[:sp]
		}
		// A comma-separated auth-param (`qop="auth", nonce="1"`) has `=` in `tok`,
		// whereas a challenge scheme (`Negotiate` or `Basic realm="x"`) is a bare RFC 9110 token.
		if strings.Contains(tok, "=") {
			return
		}
		schemes = append(schemes, strings.ToLower(tok))
	}

	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if escaped {
			escaped = false
			continue
		}
		if inQuotes {
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inQuotes = false
			}
			continue
		}
		if c == '"' {
			inQuotes = true
			continue
		}
		if c == ',' {
			emitSegment(raw[segStart:i])
			segStart = i + 1
		}
	}
	emitSegment(raw[segStart:])
	return schemes
}

func stripSecretHeaders(hdrs map[string]string) map[string]string {
	out := make(map[string]string, len(hdrs))
	for k, v := range hdrs {
		switch strings.ToLower(k) {
		case "authorization", "proxy-authorization", "cookie":
			continue
		default:
			out[k] = v
		}
	}
	return out
}

func hasSecretActionHeader(hdrs map[string]string) bool {
	for k := range hdrs {
		lower := strings.ToLower(k)
		switch lower {
		case "authorization", "proxy-authorization", "cookie":
			return true
		}
		if strings.Contains(lower, "token") || strings.Contains(lower, "auth") || strings.Contains(lower, "key") || strings.Contains(lower, "secret") || strings.Contains(lower, "sig") {
			return true
		}
	}
	return false
}

func hasAuthorizationKey(hdrs map[string]string) bool {
	for k, v := range hdrs {
		if strings.EqualFold(k, "Authorization") && v != "" {
			return true
		}
	}
	return false
}

func stripAuthorizationKey(hdrs map[string]string) map[string]string {
	if len(hdrs) == 0 {
		return nil
	}
	out := make(map[string]string, len(hdrs))
	for k, v := range hdrs {
		if !strings.EqualFold(k, "Authorization") {
			out[k] = v
		}
	}
	return out
}

func estimateHeaderBytes(h http.Header) int {
	return transport.EstimateHTTPHeaderBytes(h)
}

func drainAndCloseResponse(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
}

// ParseStatusRejection reads up to `maxBodyBytes` from `resp.Body`, closes it,
// and returns a structured [*lfs.BatchRejectedError] (or
// [*lfs.PayloadMissingError] on download 404/410) preserving status code,
// redacted body, `request_id`, and `documentation_url`.
func ParseStatusRejection(
	op string,
	endpoint string,
	resp *http.Response,
	maxBodyBytes int64,
	pair lfs.PayloadPair,
	lockID lfs.LockID,
	downloadMissingOn404 bool,
) error {
	defer func() { _ = resp.Body.Close() }()
	limit := min(max(int64(0), maxBodyBytes), int64(65536))
	var raw []byte
	if limit > 0 {
		raw, _ = io.ReadAll(io.LimitReader(resp.Body, limit))
	}
	if downloadMissingOn404 && (resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone) {
		return &lfs.PayloadMissingError{
			Op:   op,
			Pair: pair,
		}
	}
	parsedErr, ok := DecodeAPIErrorBody(raw, true)
	redactedBody := strings.TrimSpace(lfs.RedactDiagnostic(string(raw)))
	msg := redactedBody
	var reqID, docURL string
	if ok {
		msg = parsedErr.Message
		reqID = parsedErr.RequestID
		docURL = parsedErr.DocumentationURL
	}
	return &lfs.BatchRejectedError{
		Op:         op,
		Endpoint:   lfs.RedactEndpoint(endpoint),
		Pair:       pair,
		LockID:     lockID,
		StatusCode: resp.StatusCode,
		Message:    msg,
		Body:       redactedBody,
		RequestID:  reqID,
		DocURL:     docURL,
	}
}

// IsRetryableHTTPStatus reports whether status is one of `429, 500, 502, 503,
// 504`.
func IsRetryableHTTPStatus(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

// IsReplayableTransportError reports whether err is a transient network/carrier
// failure eligible for retry when the request has not mutated non-idempotent
// server state.
func IsReplayableTransportError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	return errors.Is(err, transport.ErrCarrierFailure)
}

// ComputeRetryWait parses optional `Retry-After` (delta-seconds or HTTP-date,
// capped at `3600s`) and computes the retry wait duration for `attempt`
// (`0`-indexed), honoring `MaxRetryDelay == 0` to disable exponential backoff
// while still honoring explicit `Retry-After` headers without exceeding caller
// context deadlines.
func ComputeRetryWait(header http.Header, attempt int, maxRetryDelay time.Duration, now time.Time) time.Duration {
	if len(header) > 0 {
		if d, ok, _ := transport.ParseHTTPRetryAfter(header.Get("Retry-After"), now); ok {
			const maxRetryAfter = 3600 * time.Second
			if d > maxRetryAfter {
				return maxRetryAfter
			}
			return d
		}
	}
	if maxRetryDelay <= 0 {
		return 0
	}
	shift := min(max(attempt, 0), 10)
	backoff := (100 * time.Millisecond) << shift
	if backoff > maxRetryDelay {
		backoff = maxRetryDelay
	}
	return backoff
}

func sleepCancellable(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	if dl, hasDL := ctx.Deadline(); hasDL && time.Now().Add(d).After(dl) {
		return context.DeadlineExceeded
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// ParseContentRangeStart parses an HTTP 206 `Content-Range` header requiring
// `"bytes "`, one or more ASCII decimal digits, and `"-"`, returning the parsed
// start offset without requiring a specific end or total suffix.
func ParseContentRangeStart(val string) (int64, bool) {
	rest, ok := strings.CutPrefix(val, "bytes ")
	if !ok || rest == "" {
		return 0, false
	}
	dash := strings.IndexByte(rest, '-')
	if dash <= 0 {
		return 0, false
	}
	digits := rest[:dash]
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return 0, false
		}
	}
	start, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || start < 0 {
		return 0, false
	}
	return start, true
}

// ClientOptions configures [NewClient] using plain scalar fields paired with
// [DefaultClientOptions].
type ClientOptions struct {
	Exchange        ExchangeOptions
	OfferedAdapters []string
}

// DefaultClientOptions returns [ClientOptions] initialized with
// [DefaultExchangeOptions] and `OfferedAdapters: ["basic"]`.
func DefaultClientOptions() ClientOptions {
	return ClientOptions{
		Exchange:        DefaultExchangeOptions(),
		OfferedAdapters: []string{"basic"},
	}
}

// ItemOutcome records the per-object result of a [Client.DownloadBatch] or
// [Client.UploadBatch] call.
type ItemOutcome struct {
	Pair            lfs.PayloadPair
	Adapter         string
	SkippedExisting bool
	Downloaded      bool
	Uploaded        bool
	Verified        bool
	PutResult       lfs.PutPayloadResult
	Err             error
}

// BatchTransferResult summarizes a completed [Client.DownloadBatch] or
// [Client.UploadBatch] call.
type BatchTransferResult struct {
	Endpoint        string
	SelectedAdapter string
	Outcomes        []ItemOutcome
}

// Client executes Git LFS HTTP batch discovery, Basic GET/Range-resume
// downloads, Basic PUT + Verify uploads, and tus 1.0.0 continuation uploads
// over narrow [lfs] store capabilities.
type Client struct {
	engine          *ExchangeEngine
	offeredAdapters []string
}

// NewClient validates opts and constructs an HTTP LFS [*Client].
func NewClient(opts ClientOptions) (*Client, error) {
	if opts.Exchange.Endpoint == "" {
		return nil, &lfs.InvalidOptionsError{
			Op:     "lfs-http-client",
			Option: "Endpoint",
			Reason: "HTTP LFS Endpoint is required",
		}
	}
	eng, err := NewExchangeEngine(opts.Exchange)
	if err != nil {
		return nil, err
	}
	adapters := slices.Clone(opts.OfferedAdapters)
	for _, a := range adapters {
		if a == "" {
			return nil, &lfs.InvalidOptionsError{
				Op:     "lfs-http-client",
				Option: "OfferedAdapters",
				Reason: "adapter name must be non-empty",
			}
		}
	}
	return &Client{
		engine:          eng,
		offeredAdapters: adapters,
	}, nil
}

// Engine returns the underlying [*ExchangeEngine] used by c.
func (c *Client) Engine() *ExchangeEngine {
	if c == nil {
		return nil
	}
	return c.engine
}

// Close closes any idle pooled HTTP connections owned by c's underlying
// [*ExchangeEngine].
func (c *Client) Close() error {
	if c == nil || c.engine == nil {
		return nil
	}
	return c.engine.Close()
}

// WithExchangeOptions validates `opts` (requiring a non-empty `Endpoint`) and
// returns a derived [*Client] sharing c's per-origin access-mode and Negotiate
// outcome state without mutating c.
func (c *Client) WithExchangeOptions(opts ExchangeOptions) (*Client, error) {
	if c == nil || c.engine == nil {
		return nil, &lfs.InvalidOptionsError{Op: "lfs-http-client", Option: "Client", Reason: "nil Client"}
	}
	if opts.Endpoint == "" {
		return nil, &lfs.InvalidOptionsError{
			Op:     "lfs-http-client",
			Option: "Endpoint",
			Reason: "HTTP LFS Endpoint is required",
		}
	}
	eng, err := c.engine.WithOptions(opts)
	if err != nil {
		return nil, err
	}
	return &Client{
		engine:          eng,
		offeredAdapters: slices.Clone(c.offeredAdapters),
	}, nil
}

// Batch executes `POST <endpoint>/objects/batch` and validates the peer's
// response against `offered` (defaulting to `c.offeredAdapters` when empty).
func (c *Client) Batch(
	ctx context.Context,
	op lfs.TransferOperation,
	pairs []lfs.PayloadPair,
	refName string,
	offered []string,
) (selectedAdapter string, matched []BatchResponseObject, err error) {
	if ctx == nil {
		panic("lfs/http: nil context.Context in Client.Batch is misuse")
	}
	if c == nil || c.engine == nil {
		return "", nil, &lfs.InvalidOptionsError{Op: "batch", Option: "Client", Reason: "nil Client"}
	}
	if !op.ValidDirection() {
		return "", nil, &lfs.InvalidOptionsError{Op: "batch", Option: "Operation", Value: string(op), Reason: "Operation must be download or upload"}
	}
	effAdapters := offered
	if len(effAdapters) == 0 {
		effAdapters = c.offeredAdapters
	}
	if len(effAdapters) == 0 {
		return "", nil, &lfs.InvalidOptionsError{Op: "batch", Option: "OfferedAdapters", Reason: "at least one transfer adapter must be offered"}
	}
	dedup, pErr := lfs.ValidateBatchPairs("batch", pairs)
	if pErr != nil {
		return "", nil, pErr
	}
	b := c.engine.Bounds()
	if len(dedup) > b.MaxObjects {
		return "", nil, &lfs.LimitExceededError{
			Op:          "batch",
			LimitName:   "MaxObjects",
			Limit:       int64(b.MaxObjects),
			Observed:    int64(len(dedup)),
			HasObserved: true,
			Reason:      "batch object count exceeds MaxObjects",
		}
	}
	if b.MaxJSONBytes == 0 {
		return "", nil, &lfs.LimitExceededError{
			Op:        "batch",
			LimitName: "MaxJSONBytes",
			Limit:     0,
			Reason:    "zero MaxJSONBytes admits no batch exchange",
		}
	}
	if len(dedup) == 0 {
		return effAdapters[0], nil, nil
	}
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	reqBytes, encErr := EncodeBatchRequest(BatchRequest{
		Operation: op,
		Objects:   dedup,
		Transfers: effAdapters,
		RefName:   refName,
		HashAlgo:  "sha256",
	})
	if encErr != nil {
		return "", nil, encErr
	}
	if int64(len(reqBytes)) > b.MaxJSONBytes {
		return "", nil, &lfs.LimitExceededError{
			Op:          "batch",
			LimitName:   "MaxJSONBytes",
			Limit:       b.MaxJSONBytes,
			Observed:    int64(len(reqBytes)),
			HasObserved: true,
			Reason:      "encoded batch request exceeds MaxJSONBytes",
		}
	}
	batchURL, uErr := BatchEndpointURL(c.engine.Endpoint())
	if uErr != nil {
		return "", nil, uErr
	}

	var lastErr error
	for attempt := 0; attempt <= b.MaxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
		resp, doErr := c.engine.Do(ctx, ExchangeRequest{
			Op:           "batch",
			Method:       http.MethodPost,
			URL:          batchURL,
			Operation:    op,
			UseHybridSSH: true,
			Headers: map[string]string{
				"Accept":       MediaTypeLFSJSON,
				"Content-Type": MediaTypeLFSJSONUTF8,
			},
			OpenBody: func() (io.ReadCloser, int64, error) {
				return io.NopCloser(bytes.NewReader(reqBytes)), int64(len(reqBytes)), nil
			},
			KnownLength: opt.Of(int64(len(reqBytes))),
		})
		if doErr != nil {
			if IsReplayableTransportError(doErr) && attempt < b.MaxRetries {
				lastErr = doErr
				if sErr := sleepCancellable(ctx, ComputeRetryWait(nil, attempt, b.MaxRetryDelay, c.engine.Now())); sErr != nil {
					return "", nil, sErr
				}
				continue
			}
			return "", nil, doErr
		}

		if IsRetryableHTTPStatus(resp.StatusCode) && attempt < b.MaxRetries {
			wait := ComputeRetryWait(resp.Header, attempt, b.MaxRetryDelay, c.engine.Now())
			lastErr = ParseStatusRejection("batch", batchURL, resp, b.MaxJSONBytes, lfs.PayloadPair{}, "", false)
			if sErr := sleepCancellable(ctx, wait); sErr != nil {
				return "", nil, sErr
			}
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return "", nil, ParseStatusRejection("batch", batchURL, resp, b.MaxJSONBytes, lfs.PayloadPair{}, "", false)
		}

		rawResp, rErr := ReadBoundedBody("batch", "MaxJSONBytes", resp.Body, b.MaxJSONBytes)
		_ = resp.Body.Close()
		if rErr != nil {
			return "", nil, rErr
		}
		decoded, decErr := DecodeBatchResponse(rawResp, batchURL, c.engine.Now())
		if decErr != nil {
			return "", nil, decErr
		}
		return ValidateAndMatchBatchResponse(op, dedup, effAdapters, decoded, batchURL)
	}
	return "", nil, lastErr
}

// ObjectErrorToErr converts a per-object [BatchObjectError] inside HTTP 200
// into [*lfs.PayloadMissingError] (for download 404/410) or
// [*lfs.BatchRejectedError] (for all other codes).
func ObjectErrorToErr(op lfs.TransferOperation, endpoint string, pair lfs.PayloadPair, objErr *BatchObjectError) error {
	if objErr == nil {
		return nil
	}
	if op == lfs.TransferDownload && (objErr.Code == http.StatusNotFound || objErr.Code == http.StatusGone) {
		return &lfs.PayloadMissingError{
			Op:   "batch-download",
			Pair: pair,
		}
	}
	return &lfs.BatchRejectedError{
		Op:         "batch-" + string(op),
		Endpoint:   lfs.RedactEndpoint(endpoint),
		Pair:       pair,
		StatusCode: objErr.Code,
		Message:    lfs.RedactDiagnostic(objErr.Message),
	}
}

// DownloadBatch negotiates and downloads `pairs` into `store` with bounded
// concurrency, HTTP Range 206 resume over [lfs.IncompleteDownloadStore] when
// supported, and per-item error isolation.
func (c *Client) DownloadBatch(
	ctx context.Context,
	store lfs.PayloadWriter,
	pairs []lfs.PayloadPair,
	refName string,
) (BatchTransferResult, error) {
	if ctx == nil {
		panic("lfs/http: nil context.Context in Client.DownloadBatch is misuse")
	}
	if c == nil || c.engine == nil {
		return BatchTransferResult{}, &lfs.InvalidOptionsError{Op: "download-batch", Option: "Client", Reason: "nil Client"}
	}
	if store == nil {
		return BatchTransferResult{}, &lfs.InvalidOptionsError{Op: "download-batch", Option: "Store", Reason: "nil PayloadWriter"}
	}
	dedup, err := lfs.ValidateBatchPairs("download-batch", pairs)
	if err != nil {
		return BatchTransferResult{}, err
	}
	b := c.engine.Bounds()
	for _, p := range dedup {
		if err := lfs.CheckKnownSizeAdmission("download-batch", p.Size, b.PayloadBounds); err != nil {
			return BatchTransferResult{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return BatchTransferResult{}, err
	}

	res := BatchTransferResult{
		Endpoint: lfs.RedactEndpoint(c.engine.Endpoint()),
		Outcomes: make([]ItemOutcome, len(dedup)),
	}
	presence, hasPresence := lfs.UnwrapPayloadAs[lfs.PayloadPresence](store)
	var needed []lfs.PayloadPair
	for i, p := range dedup {
		res.Outcomes[i] = ItemOutcome{Pair: p}
		if p.Size == 0 {
			res.Outcomes[i].SkippedExisting = true
			continue
		}
		if hasPresence {
			has, hErr := presence.HasPayload(ctx, p)
			if hErr != nil {
				return res, hErr
			}
			if has {
				res.Outcomes[i].SkippedExisting = true
				continue
			}
		}
		needed = append(needed, p)
	}
	if len(needed) == 0 {
		res.SelectedAdapter = "basic"
		return res, nil
	}
	if b.Concurrency == 0 {
		return res, &lfs.LimitExceededError{
			Op:        "download-batch",
			LimitName: "Concurrency",
			Limit:     0,
			Reason:    "zero Concurrency admits no non-empty payload transfer",
		}
	}

	dlOffered := filterBuiltInDownloadAdapters(c.offeredAdapters)
	if len(dlOffered) == 0 {
		return res, &lfs.EndpointUnavailableError{
			Op:       "download-batch",
			Endpoint: lfs.RedactEndpoint(c.engine.Endpoint()),
			Reason:   "no built-in HTTP download adapter offered",
		}
	}

	adapter, matched, bErr := c.Batch(ctx, lfs.TransferDownload, needed, refName, dlOffered)
	if bErr != nil {
		return res, bErr
	}
	return c.ExecuteDownloadBatch(ctx, store, adapter, matched, dedup, refName, dlOffered)
}

// ExecuteDownloadBatch executes built-in HTTP download transfers (`basic`) for
// an already-negotiated batch answer (`matched`) without issuing a duplicate
// `POST /objects/batch` request.
func (c *Client) ExecuteDownloadBatch(
	ctx context.Context,
	store lfs.PayloadWriter,
	adapter string,
	matched []BatchResponseObject,
	fullPairs []lfs.PayloadPair,
	refName string,
	offered []string,
) (BatchTransferResult, error) {
	if ctx == nil {
		panic("lfs/http: nil context.Context in Client.ExecuteDownloadBatch is misuse")
	}
	if c == nil || c.engine == nil {
		return BatchTransferResult{}, &lfs.InvalidOptionsError{Op: "download-batch", Option: "Client", Reason: "nil Client"}
	}
	if store == nil {
		return BatchTransferResult{}, &lfs.InvalidOptionsError{Op: "download-batch", Option: "Store", Reason: "nil PayloadWriter"}
	}
	dedup, err := lfs.ValidateBatchPairs("download-batch", fullPairs)
	if err != nil {
		return BatchTransferResult{}, err
	}
	b := c.engine.Bounds()
	for _, p := range dedup {
		if err := lfs.CheckKnownSizeAdmission("download-batch", p.Size, b.PayloadBounds); err != nil {
			return BatchTransferResult{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return BatchTransferResult{}, err
	}
	res := BatchTransferResult{
		SelectedAdapter: adapter,
		Endpoint:        lfs.RedactEndpoint(c.engine.Endpoint()),
		Outcomes:        make([]ItemOutcome, len(dedup)),
	}
	idxByPair := make(map[lfs.PayloadPair]int, len(dedup))
	for i, p := range dedup {
		res.Outcomes[i] = ItemOutcome{Pair: p, Adapter: adapter}
		idxByPair[p] = i
	}
	matchedSet := make(map[lfs.PayloadPair]bool, len(matched))
	for _, ans := range matched {
		matchedSet[ans.Pair] = true
	}
	for i, p := range dedup {
		if !matchedSet[p] {
			res.Outcomes[i].SkippedExisting = true
		}
	}
	if len(matched) == 0 {
		return res, nil
	}
	if adapter != "basic" {
		return res, &lfs.EndpointUnavailableError{
			Op:       "download-batch",
			Endpoint: lfs.RedactEndpoint(c.engine.Endpoint()),
			Adapter:  adapter,
			Reason:   fmt.Sprintf("adapter %q requires external agent dispatch", adapter),
		}
	}
	if b.Concurrency == 0 {
		return res, &lfs.LimitExceededError{
			Op:        "download-batch",
			LimitName: "Concurrency",
			Limit:     0,
			Reason:    "zero Concurrency admits no non-empty payload transfer",
		}
	}

	dlOffered := filterBuiltInDownloadAdapters(offered)
	if len(dlOffered) == 0 {
		dlOffered = []string{"basic"}
	}
	sem := make(chan struct{}, b.Concurrency)
	var wg sync.WaitGroup
	for _, ans := range matched {
		outIdx, ok := idxByPair[ans.Pair]
		if !ok {
			continue
		}
		res.Outcomes[outIdx].Adapter = adapter
		if ans.Error != nil {
			res.Outcomes[outIdx].Err = ObjectErrorToErr(lfs.TransferDownload, c.engine.Endpoint(), ans.Pair, ans.Error)
			continue
		}
		wg.Add(1)
		go func(idx int, obj BatchResponseObject) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				res.Outcomes[idx].Err = ctx.Err()
				return
			}
			if err := ctx.Err(); err != nil {
				res.Outcomes[idx].Err = err
				return
			}
			putRes, dErr := c.downloadBasicItem(ctx, store, obj, refName, dlOffered)
			if dErr != nil {
				res.Outcomes[idx].Err = dErr
				return
			}
			res.Outcomes[idx].Downloaded = true
			res.Outcomes[idx].PutResult = putRes
		}(outIdx, ans)
	}
	wg.Wait()

	var firstErr error
	for _, out := range res.Outcomes {
		if out.Err != nil {
			firstErr = out.Err
			break
		}
	}
	return res, firstErr
}

func filterBuiltInDownloadAdapters(offered []string) []string {
	var out []string
	for _, a := range offered {
		if a == "basic" {
			out = append(out, a)
		}
	}
	return out
}

func filterBuiltInUploadAdapters(offered []string) []string {
	var out []string
	for _, a := range offered {
		if a == "basic" || a == "tus" {
			out = append(out, a)
		}
	}
	return out
}

func (c *Client) downloadBasicItem(
	ctx context.Context,
	store lfs.PayloadWriter,
	initialObj BatchResponseObject,
	refName string,
	offered []string,
) (lfs.PutPayloadResult, error) {
	b := c.engine.Bounds()
	act := initialObj.Actions["download"]
	authenticated := initialObj.Authenticated.IsTrue()
	pair := initialObj.Pair

	incStore, hasInc := lfs.UnwrapPayloadAs[lfs.IncompleteDownloadStore](store)

	var lastErr error
	for attempt := 0; attempt <= b.MaxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return lfs.PutPayloadResult{}, err
		}
		if act.ExpiredAt(c.engine.Now()) {
			if attempt == b.MaxRetries {
				return lfs.PutPayloadResult{}, &lfs.EndpointUnavailableError{
					Op:       "basic-download",
					Endpoint: lfs.RedactEndpoint(act.Href),
					Reason:   "download action remained expired after MaxRetries",
				}
			}
			_, refreshed, rErr := c.Batch(ctx, lfs.TransferDownload, []lfs.PayloadPair{pair}, refName, offered)
			if rErr != nil {
				return lfs.PutPayloadResult{}, rErr
			}
			if refreshed[0].Error != nil {
				return lfs.PutPayloadResult{}, ObjectErrorToErr(lfs.TransferDownload, c.engine.Endpoint(), pair, refreshed[0].Error)
			}
			act = refreshed[0].Actions["download"]
			authenticated = refreshed[0].Authenticated.IsTrue()
			continue
		}

		if hasInc {
			lease, claimed, cErr := incStore.ClaimIncomplete(ctx, pair.OID)
			if cErr != nil {
				return lfs.PutPayloadResult{}, cErr
			}
			if claimed && lease != nil {
				putRes, retry, retryWait, dErr := c.downloadWithLease(ctx, lease, pair, act, authenticated, attempt)
				if !retry {
					return putRes, dErr
				}
				lastErr = dErr
				if attempt < b.MaxRetries {
					if sErr := sleepCancellable(ctx, retryWait); sErr != nil {
						return lfs.PutPayloadResult{}, sErr
					}
					continue
				}
				return lfs.PutPayloadResult{}, lastErr
			}
		}

		// Plain non-resumable download from zero.
		resp, doErr := c.engine.Do(ctx, ExchangeRequest{
			Op:            "basic-download",
			Method:        http.MethodGet,
			URL:           act.Href,
			Origin:        urlpolicy.Origin{Kind: urlpolicy.OriginHelper, Source: "lfs-download-action", Base: c.engine.Endpoint()},
			Operation:     lfs.TransferDownload,
			ActionHeaders: act.Header(),
			Authenticated: authenticated,
		})
		if doErr != nil {
			if IsReplayableTransportError(doErr) && attempt < b.MaxRetries {
				lastErr = doErr
				if sErr := sleepCancellable(ctx, ComputeRetryWait(nil, attempt, b.MaxRetryDelay, c.engine.Now())); sErr != nil {
					return lfs.PutPayloadResult{}, sErr
				}
				continue
			}
			return lfs.PutPayloadResult{}, doErr
		}
		if IsRetryableHTTPStatus(resp.StatusCode) && attempt < b.MaxRetries {
			wait := ComputeRetryWait(resp.Header, attempt, b.MaxRetryDelay, c.engine.Now())
			lastErr = ParseStatusRejection("basic-download", act.Href, resp, b.MaxJSONBytes, pair, "", true)
			if sErr := sleepCancellable(ctx, wait); sErr != nil {
				return lfs.PutPayloadResult{}, sErr
			}
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return lfs.PutPayloadResult{}, ParseStatusRejection("basic-download", act.Href, resp, b.MaxJSONBytes, pair, "", true)
		}

		putRes, pErr := store.PutPayload(ctx, resp.Body, lfs.PutPayloadOptions{
			Expected: pair,
			Bounds: lfs.IOBounds{
				MaxPayloadBytes: b.PayloadBounds.MaxPayloadBytes,
			},
			Now: c.engine.Now(),
		})
		_ = resp.Body.Close()
		if pErr != nil {
			if !errors.Is(pErr, lfs.ErrPayloadCorrupt) && !errors.Is(pErr, lfs.ErrLimitExceeded) && !errors.Is(pErr, lfs.ErrInvalidOptions) && ctx.Err() == nil && attempt < b.MaxRetries {
				lastErr = pErr
				if sErr := sleepCancellable(ctx, ComputeRetryWait(nil, attempt, b.MaxRetryDelay, c.engine.Now())); sErr != nil {
					return lfs.PutPayloadResult{}, sErr
				}
				continue
			}
			return lfs.PutPayloadResult{}, pErr
		}
		return putRes, nil
	}
	return lfs.PutPayloadResult{}, lastErr
}

func (c *Client) downloadWithLease(
	ctx context.Context,
	lease lfs.IncompleteLease,
	pair lfs.PayloadPair,
	act WireAction,
	authenticated bool,
	attempt int,
) (putRes lfs.PutPayloadResult, retry bool, retryWait time.Duration, err error) {
	b := c.engine.Bounds()
	retained := false
	defer func() {
		if !retained {
			_ = lease.CloseRetain()
		}
	}()

	_, existingLen, hErr := lease.HashExisting(ctx)
	if hErr != nil {
		_ = lease.Abandon()
		retained = true
		return lfs.PutPayloadResult{}, false, 0, hErr
	}

	var reqHdrs map[string]string
	sentRange := false
	// Resume iff `0 < n < size - 1`!
	if existingLen > 0 && existingLen < pair.Size-1 {
		reqHdrs = map[string]string{
			"Range": fmt.Sprintf("bytes=%d-%d", existingLen, pair.Size-1),
		}
		sentRange = true
	} else if existingLen != 0 {
		if rErr := lease.Reset(); rErr != nil {
			_ = lease.Abandon()
			retained = true
			return lfs.PutPayloadResult{}, false, 0, rErr
		}
		existingLen = 0
	}

	resp, doErr := c.engine.Do(ctx, ExchangeRequest{
		Op:            "basic-download",
		Method:        http.MethodGet,
		URL:           act.Href,
		Origin:        urlpolicy.Origin{Kind: urlpolicy.OriginHelper, Source: "lfs-download-action", Base: c.engine.Endpoint()},
		Operation:     lfs.TransferDownload,
		Headers:       reqHdrs,
		ActionHeaders: act.Header(),
		Authenticated: authenticated,
	})
	if doErr != nil {
		_ = lease.CloseRetain()
		retained = true
		if IsReplayableTransportError(doErr) {
			return lfs.PutPayloadResult{}, true, ComputeRetryWait(nil, attempt, b.MaxRetryDelay, c.engine.Now()), doErr
		}
		return lfs.PutPayloadResult{}, false, 0, doErr
	}

	if IsRetryableHTTPStatus(resp.StatusCode) {
		wait := ComputeRetryWait(resp.Header, attempt, b.MaxRetryDelay, c.engine.Now())
		rejErr := ParseStatusRejection("basic-download", act.Href, resp, b.MaxJSONBytes, pair, "", true)
		_ = lease.CloseRetain()
		retained = true
		return lfs.PutPayloadResult{}, true, wait, rejErr
	}

	if sentRange {
		switch {
		case resp.StatusCode == http.StatusPartialContent:
			startOff, ok := ParseContentRangeStart(resp.Header.Get("Content-Range"))
			if !ok || startOff != existingLen {
				// Malformed or wrong-start 206: discard prefix and restart GET without Range!
				drainAndCloseResponse(resp)
				if rErr := lease.Reset(); rErr != nil {
					_ = lease.Abandon()
					retained = true
					return lfs.PutPayloadResult{}, false, 0, rErr
				}
				_ = lease.CloseRetain()
				retained = true
				return lfs.PutPayloadResult{}, true, 0, &lfs.EndpointUnavailableError{
					Op:         "basic-download",
					Endpoint:   lfs.RedactEndpoint(act.Href),
					StatusCode: resp.StatusCode,
					Reason:     "rejected malformed or mismatched Content-Range on 206 partial download",
				}
			}
		case resp.StatusCode == http.StatusOK:
			// Status 200 on Range request: discard retained prefix and consume complete
			// body from zero!
			if rErr := lease.Reset(); rErr != nil {
				drainAndCloseResponse(resp)
				_ = lease.Abandon()
				retained = true
				return lfs.PutPayloadResult{}, false, 0, rErr
			}
			existingLen = 0
		case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable || (resp.StatusCode >= 200 && resp.StatusCode < 300):
			// Status 416 or other non-error status: discard prefix and start new GET
			// without Range!
			drainAndCloseResponse(resp)
			if rErr := lease.Reset(); rErr != nil {
				_ = lease.Abandon()
				retained = true
				return lfs.PutPayloadResult{}, false, 0, rErr
			}
			_ = lease.CloseRetain()
			retained = true
			return lfs.PutPayloadResult{}, true, 0, &lfs.EndpointUnavailableError{
				Op:         "basic-download",
				Endpoint:   lfs.RedactEndpoint(act.Href),
				StatusCode: resp.StatusCode,
				Reason:     "range request rejected; restarting full download from zero",
			}
		default:
			rejErr := ParseStatusRejection("basic-download", act.Href, resp, b.MaxJSONBytes, pair, "", true)
			_ = lease.CloseRetain()
			retained = true
			return lfs.PutPayloadResult{}, false, 0, rejErr
		}
	} else if resp.StatusCode != http.StatusOK {
		rejErr := ParseStatusRejection("basic-download", act.Href, resp, b.MaxJSONBytes, pair, "", true)
		_ = lease.CloseRetain()
		retained = true
		return lfs.PutPayloadResult{}, false, 0, rejErr
	}

	// Stream suffix (or full body) into lease up to `b.PayloadBounds.MaxPayloadBytes + 1`!
	curTotal := existingLen
	var scratch [32 * 1024]byte
	for {
		if err := ctx.Err(); err != nil {
			_ = resp.Body.Close()
			_ = lease.CloseRetain()
			retained = true
			return lfs.PutPayloadResult{}, false, 0, err
		}
		n, rErr := resp.Body.Read(scratch[:])
		if n > 0 {
			curTotal += int64(n)
			if curTotal > b.PayloadBounds.MaxPayloadBytes {
				_ = resp.Body.Close()
				_ = lease.Abandon()
				retained = true
				return lfs.PutPayloadResult{}, false, 0, &lfs.LimitExceededError{
					Op:          "basic-download",
					LimitName:   "MaxPayloadBytes",
					Limit:       b.PayloadBounds.MaxPayloadBytes,
					Observed:    curTotal,
					HasObserved: true,
					Reason:      "downloaded payload exceeded MaxPayloadBytes",
				}
			}
			if curTotal > pair.Size {
				_ = resp.Body.Close()
				_ = lease.Abandon()
				retained = true
				return lfs.PutPayloadResult{}, false, 0, &lfs.PayloadCorruptError{
					Op:            "basic-download",
					Expected:      pair,
					ActualSize:    curTotal,
					HasActualSize: true,
					Reason:        "downloaded payload exceeded expected size",
				}
			}
			if _, wErr := lease.Write(scratch[:n]); wErr != nil {
				_ = resp.Body.Close()
				_ = lease.CloseRetain()
				retained = true
				return lfs.PutPayloadResult{}, false, 0, wErr
			}
		}
		if rErr != nil {
			_ = resp.Body.Close()
			if errors.Is(rErr, io.EOF) {
				break
			}
			// Retain partial received bytes for a later attempt!
			_ = lease.CloseRetain()
			retained = true
			if ctx.Err() != nil {
				return lfs.PutPayloadResult{}, false, 0, ctx.Err()
			}
			return lfs.PutPayloadResult{}, true, ComputeRetryWait(nil, attempt, b.MaxRetryDelay, c.engine.Now()), rErr
		}
	}

	pubRes, pubErr := lease.PublishVerified(ctx, pair, b.PayloadBounds)
	retained = true
	if pubErr != nil {
		_ = lease.Abandon()
		return lfs.PutPayloadResult{}, false, 0, pubErr
	}
	return pubRes, false, 0, nil
}

// UploadBatch negotiates and uploads `pairs` from `store` over `basic` or `tus`
// with bounded concurrency, preserving uploaded state if optional `verify`
// fails.
func (c *Client) UploadBatch(
	ctx context.Context,
	store lfs.PayloadReader,
	pairs []lfs.PayloadPair,
	refName string,
) (BatchTransferResult, error) {
	if ctx == nil {
		panic("lfs/http: nil context.Context in Client.UploadBatch is misuse")
	}
	if c == nil || c.engine == nil {
		return BatchTransferResult{}, &lfs.InvalidOptionsError{Op: "upload-batch", Option: "Client", Reason: "nil Client"}
	}
	if store == nil {
		return BatchTransferResult{}, &lfs.InvalidOptionsError{Op: "upload-batch", Option: "Store", Reason: "nil PayloadReader"}
	}
	dedup, err := lfs.ValidateBatchPairs("upload-batch", pairs)
	if err != nil {
		return BatchTransferResult{}, err
	}
	b := c.engine.Bounds()
	for _, p := range dedup {
		if err := lfs.CheckKnownSizeAdmission("upload-batch", p.Size, b.PayloadBounds); err != nil {
			return BatchTransferResult{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return BatchTransferResult{}, err
	}

	res := BatchTransferResult{
		Endpoint: lfs.RedactEndpoint(c.engine.Endpoint()),
		Outcomes: make([]ItemOutcome, len(dedup)),
	}
	var nonZero []lfs.PayloadPair
	for i, p := range dedup {
		res.Outcomes[i] = ItemOutcome{Pair: p}
		if p.Size == 0 {
			res.Outcomes[i].SkippedExisting = true
			continue
		}
		nonZero = append(nonZero, p)
	}
	if len(nonZero) == 0 {
		res.SelectedAdapter = "basic"
		return res, nil
	}

	upOffered := filterBuiltInUploadAdapters(c.offeredAdapters)
	if len(upOffered) == 0 {
		return res, &lfs.EndpointUnavailableError{
			Op:       "upload-batch",
			Endpoint: lfs.RedactEndpoint(c.engine.Endpoint()),
			Reason:   "no built-in HTTP upload adapter offered",
		}
	}

	adapter, matched, bErr := c.Batch(ctx, lfs.TransferUpload, nonZero, refName, upOffered)
	if bErr != nil {
		return res, bErr
	}
	return c.ExecuteUploadBatch(ctx, store, adapter, matched, dedup, refName, upOffered)
}

// ExecuteUploadBatch executes built-in HTTP upload transfers (`basic` or `tus`)
// for an already-negotiated batch answer (`matched`) without issuing a
// duplicate `POST /objects/batch` request.
func (c *Client) ExecuteUploadBatch(
	ctx context.Context,
	store lfs.PayloadReader,
	adapter string,
	matched []BatchResponseObject,
	fullPairs []lfs.PayloadPair,
	refName string,
	offered []string,
) (BatchTransferResult, error) {
	if ctx == nil {
		panic("lfs/http: nil context.Context in Client.ExecuteUploadBatch is misuse")
	}
	if c == nil || c.engine == nil {
		return BatchTransferResult{}, &lfs.InvalidOptionsError{Op: "upload-batch", Option: "Client", Reason: "nil Client"}
	}
	if store == nil {
		return BatchTransferResult{}, &lfs.InvalidOptionsError{Op: "upload-batch", Option: "Store", Reason: "nil PayloadReader"}
	}
	dedup, err := lfs.ValidateBatchPairs("upload-batch", fullPairs)
	if err != nil {
		return BatchTransferResult{}, err
	}
	b := c.engine.Bounds()
	for _, p := range dedup {
		if err := lfs.CheckKnownSizeAdmission("upload-batch", p.Size, b.PayloadBounds); err != nil {
			return BatchTransferResult{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return BatchTransferResult{}, err
	}
	res := BatchTransferResult{
		SelectedAdapter: adapter,
		Endpoint:        lfs.RedactEndpoint(c.engine.Endpoint()),
		Outcomes:        make([]ItemOutcome, len(dedup)),
	}
	idxByPair := make(map[lfs.PayloadPair]int, len(dedup))
	for i, p := range dedup {
		res.Outcomes[i] = ItemOutcome{Pair: p, Adapter: adapter}
		idxByPair[p] = i
	}
	matchedSet := make(map[lfs.PayloadPair]bool, len(matched))
	for _, ans := range matched {
		matchedSet[ans.Pair] = true
	}
	for i, p := range dedup {
		if !matchedSet[p] {
			res.Outcomes[i].SkippedExisting = true
		}
	}
	if len(matched) == 0 {
		return res, nil
	}
	if adapter != "basic" && adapter != "tus" {
		return res, &lfs.EndpointUnavailableError{
			Op:       "upload-batch",
			Endpoint: lfs.RedactEndpoint(c.engine.Endpoint()),
			Adapter:  adapter,
			Reason:   fmt.Sprintf("adapter %q requires external agent dispatch", adapter),
		}
	}

	var toTransfer []BatchResponseObject
	for _, ans := range matched {
		outIdx, ok := idxByPair[ans.Pair]
		if !ok {
			continue
		}
		res.Outcomes[outIdx].Adapter = adapter
		if ans.Error != nil {
			res.Outcomes[outIdx].Err = ObjectErrorToErr(lfs.TransferUpload, c.engine.Endpoint(), ans.Pair, ans.Error)
			continue
		}
		if len(ans.Actions) == 0 {
			res.Outcomes[outIdx].SkippedExisting = true
			continue
		}
		toTransfer = append(toTransfer, ans)
	}
	if len(toTransfer) == 0 {
		var firstErr error
		for _, out := range res.Outcomes {
			if out.Err != nil {
				firstErr = out.Err
				break
			}
		}
		return res, firstErr
	}
	if b.Concurrency == 0 {
		return res, &lfs.LimitExceededError{
			Op:        "upload-batch",
			LimitName: "Concurrency",
			Limit:     0,
			Reason:    "zero Concurrency admits no non-empty payload transfer",
		}
	}

	upOffered := filterBuiltInUploadAdapters(offered)
	if len(upOffered) == 0 {
		upOffered = []string{adapter}
	}
	sem := make(chan struct{}, b.Concurrency)
	var wg sync.WaitGroup
	for _, ans := range toTransfer {
		outIdx := idxByPair[ans.Pair]
		wg.Add(1)
		go func(idx int, obj BatchResponseObject) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				res.Outcomes[idx].Err = ctx.Err()
				return
			}
			if err := ctx.Err(); err != nil {
				res.Outcomes[idx].Err = err
				return
			}
			var outcome ItemOutcome
			if adapter == "tus" {
				outcome = c.uploadTusItem(ctx, store, obj, refName, upOffered)
			} else {
				outcome = c.uploadBasicItem(ctx, store, obj, refName, upOffered)
			}
			outcome.Adapter = adapter
			res.Outcomes[idx] = outcome
		}(outIdx, ans)
	}
	wg.Wait()

	var firstErr error
	for _, out := range res.Outcomes {
		if out.Err != nil {
			firstErr = out.Err
			break
		}
	}
	return res, firstErr
}

func (c *Client) uploadBasicItem(
	ctx context.Context,
	store lfs.PayloadReader,
	initialObj BatchResponseObject,
	refName string,
	offered []string,
) ItemOutcome {
	b := c.engine.Bounds()
	pair := initialObj.Pair
	out := ItemOutcome{Pair: pair}

	upAct := initialObj.Actions["upload"]
	verAct, hasVer := initialObj.Actions["verify"]
	authenticated := initialObj.Authenticated.IsTrue()

	var lastErr error
	uploaded := false
	for attempt := 0; attempt <= b.MaxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			out.Err = err
			return out
		}
		if upAct.ExpiredAt(c.engine.Now()) {
			if attempt == b.MaxRetries {
				out.Err = &lfs.EndpointUnavailableError{
					Op:       "basic-upload",
					Endpoint: lfs.RedactEndpoint(upAct.Href),
					Reason:   "upload action remained expired after MaxRetries",
				}
				return out
			}
			_, refreshed, rErr := c.Batch(ctx, lfs.TransferUpload, []lfs.PayloadPair{pair}, refName, offered)
			if rErr != nil {
				out.Err = rErr
				return out
			}
			if refreshed[0].Error != nil {
				out.Err = ObjectErrorToErr(lfs.TransferUpload, c.engine.Endpoint(), pair, refreshed[0].Error)
				return out
			}
			if len(refreshed[0].Actions) == 0 {
				out.SkippedExisting = true
				return out
			}
			upAct = refreshed[0].Actions["upload"]
			verAct, hasVer = refreshed[0].Actions["verify"]
			authenticated = refreshed[0].Authenticated.IsTrue()
			continue
		}

		actHdrs := upAct.Header()
		pubHdrs := make(map[string]string, 1)
		if !hasHeaderCaseInsensitive(actHdrs, "Content-Type") {
			pubHdrs["Content-Type"] = MediaTypeOctetStream
		}

		var localErrMu sync.Mutex
		var localOpenErr error
		setLocalErr := func(e error) {
			localErrMu.Lock()
			localOpenErr = e
			localErrMu.Unlock()
		}
		getLocalErr := func() error {
			localErrMu.Lock()
			defer localErrMu.Unlock()
			return localOpenErr
		}
		var bytesReadFromStore atomic.Int64
		resp, doErr := c.engine.Do(ctx, ExchangeRequest{
			Op:            "basic-upload",
			Method:        http.MethodPut,
			URL:           upAct.Href,
			Origin:        urlpolicy.Origin{Kind: urlpolicy.OriginHelper, Source: "lfs-upload-action", Base: c.engine.Endpoint()},
			Operation:     lfs.TransferUpload,
			Headers:       pubHdrs,
			ActionHeaders: actHdrs,
			Authenticated: authenticated,
			OpenBody: func() (io.ReadCloser, int64, error) {
				bytesReadFromStore.Store(0)
				rc, oErr := store.OpenPayload(ctx, pair, b.PayloadBounds)
				if oErr != nil {
					setLocalErr(oErr)
					return nil, 0, oErr
				}
				return &countingReadCloser{
					rc:     rc,
					onRead: func(n int) { bytesReadFromStore.Add(int64(n)) },
					onErr:  setLocalErr,
				}, pair.Size, nil
			},
			KnownLength: opt.Of(pair.Size),
		})
		if doErr != nil {
			if lErr := getLocalErr(); lErr != nil {
				// Never retry corrupt/missing local content!
				out.Err = lErr
				return out
			}
			if IsReplayableTransportError(doErr) && attempt < b.MaxRetries {
				lastErr = doErr
				if sErr := sleepCancellable(ctx, ComputeRetryWait(nil, attempt, b.MaxRetryDelay, c.engine.Now())); sErr != nil {
					out.Err = sErr
					return out
				}
				continue
			}
			if bytesReadFromStore.Load() > 0 {
				out.Err = &lfs.OutcomeUnknownError{
					Op:     "basic-upload",
					Pair:   pair,
					Reason: "lost HTTP response during basic PUT payload upload",
					Cause:  doErr,
				}
				return out
			}
			out.Err = doErr
			return out
		}

		if IsRetryableHTTPStatus(resp.StatusCode) && attempt < b.MaxRetries {
			wait := ComputeRetryWait(resp.Header, attempt, b.MaxRetryDelay, c.engine.Now())
			lastErr = ParseStatusRejection("basic-upload", upAct.Href, resp, b.MaxJSONBytes, pair, "", false)
			if sErr := sleepCancellable(ctx, wait); sErr != nil {
				out.Err = sErr
				return out
			}
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			out.Err = ParseStatusRejection("basic-upload", upAct.Href, resp, b.MaxJSONBytes, pair, "", false)
			return out
		}
		drainAndCloseResponse(resp)
		uploaded = true
		break
	}
	if !uploaded {
		out.Err = lastErr
		return out
	}

	// Retain `Uploaded = true` BEFORE running verify!
	out.Uploaded = true
	if !hasVer {
		return out
	}

	vErr := c.VerifyAction(ctx, pair, verAct, authenticated, refName, offered)
	if vErr != nil {
		out.Err = vErr
		return out
	}
	out.Verified = true
	return out
}

// VerifyAction executes `POST` with compact `{"oid":"...","size":...}` to
// `verAct.Href`, retrying only verification or action rediscovery without
// re-uploading payload bytes.
func (c *Client) VerifyAction(
	ctx context.Context,
	pair lfs.PayloadPair,
	verAct WireAction,
	authenticated bool,
	refName string,
	offered []string,
) error {
	if ctx == nil {
		panic("lfs/http: nil context.Context in Client.VerifyAction is misuse")
	}
	if c == nil || c.engine == nil {
		return &lfs.InvalidOptionsError{Op: "verify", Option: "Client", Reason: "nil Client"}
	}
	bodyBytes, err := EncodeVerifyPayload(pair)
	if err != nil {
		return err
	}
	b := c.engine.Bounds()
	curAct := verAct
	curAuth := authenticated

	var lastErr error
	for attempt := 0; attempt <= b.MaxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if curAct.ExpiredAt(c.engine.Now()) {
			if attempt == b.MaxRetries {
				return &lfs.EndpointUnavailableError{
					Op:       "verify",
					Endpoint: lfs.RedactEndpoint(curAct.Href),
					Reason:   "verify action remained expired after MaxRetries",
				}
			}
			_, refreshed, rErr := c.Batch(ctx, lfs.TransferUpload, []lfs.PayloadPair{pair}, refName, offered)
			if rErr != nil {
				return rErr
			}
			if refreshed[0].Error != nil {
				return ObjectErrorToErr(lfs.TransferUpload, c.engine.Endpoint(), pair, refreshed[0].Error)
			}
			nextVer, hasNextVer := refreshed[0].Actions["verify"]
			if !hasNextVer {
				if len(refreshed[0].Actions) == 0 {
					return nil
				}
				return &lfs.EndpointUnavailableError{
					Op:       "verify",
					Endpoint: lfs.RedactEndpoint(curAct.Href),
					Reason:   "verify action rediscovery returned upload actions without verify",
				}
			}
			curAct = nextVer
			curAuth = refreshed[0].Authenticated.IsTrue()
			continue
		}

		resp, doErr := c.engine.Do(ctx, ExchangeRequest{
			Op:        "verify",
			Method:    http.MethodPost,
			URL:       curAct.Href,
			Origin:    urlpolicy.Origin{Kind: urlpolicy.OriginHelper, Source: "lfs-verify-action", Base: c.engine.Endpoint()},
			Operation: lfs.TransferUpload,
			Headers: map[string]string{
				"Accept":       MediaTypeLFSJSON,
				"Content-Type": MediaTypeLFSJSON,
			},
			ActionHeaders: curAct.Header(),
			Authenticated: curAuth,
			OpenBody: func() (io.ReadCloser, int64, error) {
				return io.NopCloser(bytes.NewReader(bodyBytes)), int64(len(bodyBytes)), nil
			},
			KnownLength: opt.Of(int64(len(bodyBytes))),
		})
		if doErr != nil {
			if IsReplayableTransportError(doErr) && attempt < b.MaxRetries {
				lastErr = doErr
				if sErr := sleepCancellable(ctx, ComputeRetryWait(nil, attempt, b.MaxRetryDelay, c.engine.Now())); sErr != nil {
					return sErr
				}
				continue
			}
			return doErr
		}
		if IsRetryableHTTPStatus(resp.StatusCode) && attempt < b.MaxRetries {
			wait := ComputeRetryWait(resp.Header, attempt, b.MaxRetryDelay, c.engine.Now())
			lastErr = ParseStatusRejection("verify", curAct.Href, resp, b.MaxJSONBytes, pair, "", false)
			if sErr := sleepCancellable(ctx, wait); sErr != nil {
				return sErr
			}
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return ParseStatusRejection("verify", curAct.Href, resp, b.MaxJSONBytes, pair, "", false)
		}
		drainAndCloseResponse(resp)
		return nil
	}
	return lastErr
}

func hasHeaderCaseInsensitive(hdrs map[string]string, target string) bool {
	for k := range hdrs {
		if strings.EqualFold(k, target) {
			return true
		}
	}
	return false
}

type countingReadCloser struct {
	rc     io.ReadCloser
	onRead func(int)
	onErr  func(error)
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	n, err := c.rc.Read(p)
	if n > 0 && c.onRead != nil {
		c.onRead(n)
	}
	if err != nil && !errors.Is(err, io.EOF) && c.onErr != nil {
		c.onErr(err)
	}
	return n, err
}

func (c *countingReadCloser) Close() error {
	return c.rc.Close()
}
