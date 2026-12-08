package lfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"strings"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// StandaloneFileAdapterName is the canonical adapter name for local-file
// standalone transfers.
const StandaloneFileAdapterName = "lfs-standalone-file"

// MaxActionExpiresInSeconds is the maximum absolute magnitude permitted for an
// action or hybrid-authentication `expires_in` integer field (`2^31 - 1`).
const MaxActionExpiresInSeconds = 2147483647

// TransferOperation identifies the direction or verification phase of an LFS
// Batch, HTTP, pure-SSH, or standalone-file transfer operation.
type TransferOperation string

const (
	// TransferDownload identifies a payload download operation.
	TransferDownload TransferOperation = "download"
	// TransferUpload identifies a payload upload operation.
	TransferUpload TransferOperation = "upload"
	// TransferVerify identifies a post-upload payload verification operation.
	TransferVerify TransferOperation = "verify"
)

// ValidDirection reports whether op is `"download"` or `"upload"`.
func (op TransferOperation) ValidDirection() bool {
	return op == TransferDownload || op == TransferUpload
}

// Valid reports whether op is `"download"`, `"upload"`, or `"verify"`.
func (op TransferOperation) Valid() bool {
	return op == TransferDownload || op == TransferUpload || op == TransferVerify
}

// String returns the canonical wire name of op.
func (op TransferOperation) String() string { return string(op) }

// ServerPayloadStore combines the narrow payload-store capabilities required by
// symmetric LFS HTTP and pure-SSH server handlers.
type ServerPayloadStore interface {
	PayloadPresence
	PayloadReader
	AvailabilityStore
	RepositoryAvailabilityLookup
}

// ServerAuthRequest carries the repository, authenticated principal, operation,
// and optional payload/path/ref context passed to [ServerAuthorizer] before any
// existence-dependent lookup.
type ServerAuthRequest struct {
	Repo      RepositoryID
	Principal PrincipalID
	Operation TransferOperation
	Pair      PayloadPair
	Path      string
	RefName   string
}

// HasPair reports whether r scopes authorization to a specific payload
// (`!r.Pair.IsZero()`).
func (r ServerAuthRequest) HasPair() bool { return !r.Pair.IsZero() }

// ServerAuthorizer decides whether `Principal` is authorized to perform
// `Operation` in `Repo`.
//
// Repository-level authorization (`!req.HasPair`) and per-payload authorization
// (`req.HasPair`) are invoked separately so repository-level approval never
// substitutes for per-payload approval.
type ServerAuthorizer interface {
	Authorize(ctx context.Context, req ServerAuthRequest) (bool, error)
}

// ServerAuthorizerFunc adapts a function to [ServerAuthorizer]. A nil function
// denies all operations.
type ServerAuthorizerFunc func(ctx context.Context, req ServerAuthRequest) (bool, error)

// Authorize invokes f(ctx, req), returning `(false, ctx.Err())` when f is nil.
func (f ServerAuthorizerFunc) Authorize(ctx context.Context, req ServerAuthRequest) (bool, error) {
	if ctx == nil {
		panic("lfs: nil context.Context in ServerAuthorizerFunc.Authorize is misuse")
	}
	if f == nil {
		return false, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return f(ctx, req)
}

// WrapServerCallbackError normalizes a non-nil host server callback error into
// [*RequestDeniedError] (when [IsRequestDenied] holds) or
// [*ServingFunctionFailedError], preserving cancellation and avoiding
// double-wrapping existing [*RequestDeniedError] or
// [*ServingFunctionFailedError] values.
func WrapServerCallbackError(err error, phase, role, path string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if IsRequestDenied(err) {
		if errors.Is(err, ErrRequestDenied) {
			return err
		}
		return &RequestDeniedError{
			Path:   path,
			Reason: RedactDiagnostic(err.Error()),
			Cause:  err,
		}
	}
	if errors.Is(err, ErrServingFunctionFailed) {
		return err
	}
	return &ServingFunctionFailedError{
		Phase:  phase,
		Role:   role,
		Reason: RedactDiagnostic(err.Error()),
		Cause:  err,
	}
}

// AuthorizeServerCall runs auth ahead of existence-dependent LFS server
// operations, translating nil/typed-nil authorizers and `(false, nil)` into
// [*RequestDeniedError] and callback failures into [*ServingFunctionFailedError].
func AuthorizeServerCall(ctx context.Context, auth ServerAuthorizer, req ServerAuthRequest, phase string) error {
	if ctx == nil {
		panic("lfs: nil context.Context in AuthorizeServerCall is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if auth == nil {
		return &RequestDeniedError{
			Path:   req.Path,
			Reason: "LFS operation denied: no ServerAuthorizer configured",
		}
	}
	if fn, ok := auth.(ServerAuthorizerFunc); ok && fn == nil {
		return &RequestDeniedError{
			Path:   req.Path,
			Reason: "LFS operation denied: nil ServerAuthorizerFunc",
		}
	}
	allowed, err := auth.Authorize(ctx, req)
	if err != nil {
		return WrapServerCallbackError(err, phase, "ServerAuthorizer", req.Path)
	}
	if !allowed {
		return &RequestDeniedError{
			Path:   req.Path,
			Reason: "LFS operation denied by host policy",
		}
	}
	return nil
}

// HybridTokenOptions configures an immutable [HybridToken] via [NewHybridToken].
// Expiry enforcement is active whenever either `EffectiveExpiresAt` or
// `RawExpiresAt` is non-zero.
type HybridTokenOptions struct {
	Endpoint           string
	Destination        credential.Destination
	Operation          TransferOperation
	Headers            map[string]string
	RawExpiresAt       time.Time
	EffectiveExpiresAt time.Time
}

// DefaultHybridTokenOptions returns standard [HybridTokenOptions].
func DefaultHybridTokenOptions() HybridTokenOptions {
	return HybridTokenOptions{}
}

// HybridToken holds destination-bound hybrid authentication headers and clamped
// expiration metadata.
type HybridToken struct {
	endpoint           string
	destination        credential.Destination
	operation          TransferOperation
	headers            map[string]string
	rawExpiresAt       time.Time
	effectiveExpiresAt time.Time
	hasExpiry          bool
}

// NewHybridToken validates opts and constructs an immutable [HybridToken].
func NewHybridToken(opts HybridTokenOptions) (HybridToken, error) {
	if opts.Endpoint == "" {
		return HybridToken{}, &InvalidOptionsError{Op: "hybrid-token", Option: "Endpoint", Reason: "Endpoint is required"}
	}
	if opts.Destination.IsZero() {
		return HybridToken{}, &InvalidOptionsError{Op: "hybrid-token", Option: "Destination", Reason: "Destination is required"}
	}
	if !opts.Operation.ValidDirection() {
		return HybridToken{}, &InvalidOptionsError{Op: "hybrid-token", Option: "Operation", Value: string(opts.Operation), Reason: "Operation must be download or upload"}
	}
	if err := ValidateActionHeaders("hybrid-token", opts.Endpoint, opts.Headers); err != nil {
		return HybridToken{}, err
	}
	hasExpiry := !opts.EffectiveExpiresAt.IsZero() || !opts.RawExpiresAt.IsZero()
	var rawExp, effExp time.Time
	if hasExpiry {
		rawExp = opts.RawExpiresAt
		effExp = opts.EffectiveExpiresAt
		if effExp.IsZero() {
			effExp = rawExp
		}
		if rawExp.IsZero() {
			rawExp = effExp
		}
		rawExp = rawExp.UTC()
		effExp = effExp.UTC()
	}
	return HybridToken{
		endpoint:           opts.Endpoint,
		destination:        opts.Destination,
		operation:          opts.Operation,
		headers:            maps.Clone(opts.Headers),
		rawExpiresAt:       rawExp,
		effectiveExpiresAt: effExp,
		hasExpiry:          hasExpiry,
	}, nil
}

// Endpoint returns the resolved HTTP(S) LFS endpoint URL.
func (t HybridToken) Endpoint() string { return t.endpoint }

// Destination returns the normalized `(scheme, host, effectivePort)`
// destination to which t's headers are bound.
func (t HybridToken) Destination() credential.Destination { return t.destination }

// Operation returns the direction (`download` or `upload`) to which t is bound.
func (t HybridToken) Operation() TransferOperation { return t.operation }

// HasExpiry reports whether the server advertised an expiration time.
func (t HybridToken) HasExpiry() bool { return t.hasExpiry }

// RawExpiresAt returns the unclamped UTC expiration timestamp when HasExpiry is true.
func (t HybridToken) RawExpiresAt() time.Time { return t.rawExpiresAt }

// EffectiveExpiresAt returns the safety-margin-clamped UTC expiration timestamp
// when HasExpiry is true.
func (t HybridToken) EffectiveExpiresAt() time.Time { return t.effectiveExpiresAt }

// ExpiredAt reports whether t has an expiry at or before now after applying its
// configured TTL safety margin.
func (t HybridToken) ExpiredAt(now time.Time) bool {
	if !t.hasExpiry {
		return false
	}
	return !t.effectiveExpiresAt.After(now)
}

// HeadersFor returns a copy of t's validated HTTP headers iff target matches
// t's bound `(scheme, host, effectivePort)` origin, `op` matches t's bound
// operation, cleartext policy permits sending secrets, and t is not expired at
// now.
func (t HybridToken) HeadersFor(
	target credential.Destination,
	op TransferOperation,
	allowCleartext bool,
	now time.Time,
) (map[string]string, error) {
	if t.destination.IsZero() {
		return nil, &InvalidOptionsError{Op: "ssh-token-headers", Option: "Token", Reason: "zero HybridToken"}
	}
	if op != t.operation {
		return nil, &InvalidOptionsError{
			Op:     "ssh-token-headers",
			Option: "Operation",
			Value:  string(op),
			Reason: fmt.Sprintf("hybrid SSH token bound to %q cannot be used for %q", t.operation, op),
		}
	}
	if !t.destination.SameOrigin(target) {
		return nil, &credential.InvalidCredentialError{
			Destination: target,
			Phase:       credential.PhaseSend,
			Field:       "destination",
			Reason:      fmt.Sprintf("hybrid SSH token bound to %s cannot be sent to %s", t.destination.DisplayString(), target.DisplayString()),
		}
	}
	if len(t.headers) == 0 {
		return nil, nil
	}
	if err := target.CheckCleartext(allowCleartext); err != nil {
		return nil, err
	}
	if t.hasExpiry {
		if now.IsZero() {
			return nil, &InvalidOptionsError{Op: "ssh-token-headers", Option: "Now", Reason: "Now is required to check expiring hybrid SSH token"}
		}
		if t.ExpiredAt(now) {
			return nil, &EndpointUnavailableError{
				Op:       "ssh-token-headers",
				Endpoint: RedactEndpoint(t.endpoint),
				Reason:   "hybrid SSH authentication token has expired",
			}
		}
	}
	return maps.Clone(t.headers), nil
}

// Secrets returns all secret header values carried by t for diagnostic scrubbing.
func (t HybridToken) Secrets() []string {
	if len(t.headers) == 0 {
		return nil
	}
	out := make([]string, 0, len(t.headers))
	for _, v := range t.headers {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// String formats t with all header values and endpoint credentials redacted.
func (t HybridToken) String() string {
	return fmt.Sprintf(
		"HybridToken{endpoint=%q, op=%s, headers=%d, hasExpiry=%v}",
		RedactEndpoint(t.endpoint),
		t.operation,
		len(t.headers),
		t.hasExpiry,
	)
}

// GoString formats t with all header values redacted.
func (t HybridToken) GoString() string { return t.String() }

// Format implements [fmt.Formatter] so `%v`, `%+v`, and `%#v` never print
// private authentication header values.
func (t HybridToken) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, t.String())
}

// HybridTokenProvider acquires and invalidates destination-bound hybrid SSH
// authentication tokens for HTTP LFS exchanges.
type HybridTokenProvider interface {
	Acquire(ctx context.Context, fallbackEndpoint string, op TransferOperation, now time.Time) (HybridToken, error)
	Invalidate(endpoint string, op TransferOperation)
}

// HybridTokenAcquireFunc adapts a stateless token-acquisition function to
// [HybridTokenProvider] with a no-op [HybridTokenAcquireFunc.Invalidate].
type HybridTokenAcquireFunc func(ctx context.Context, fallbackEndpoint string, op TransferOperation, now time.Time) (HybridToken, error)

// Acquire invokes f, failing with [*InvalidOptionsError] when f is nil.
func (f HybridTokenAcquireFunc) Acquire(ctx context.Context, fallbackEndpoint string, op TransferOperation, now time.Time) (HybridToken, error) {
	if ctx == nil {
		panic("lfs: nil context.Context in HybridTokenAcquireFunc.Acquire is misuse")
	}
	if f == nil {
		return HybridToken{}, &InvalidOptionsError{Op: "ssh-token-acquire", Option: "HybridTokenAcquireFunc", Reason: "nil HybridTokenAcquireFunc"}
	}
	if err := ctx.Err(); err != nil {
		return HybridToken{}, err
	}
	return f(ctx, fallbackEndpoint, op, now)
}

// Invalidate is a no-op on stateless [HybridTokenAcquireFunc] adapters.
func (f HybridTokenAcquireFunc) Invalidate(string, TransferOperation) {
	if f == nil {
		return
	}
}

// ValidateActionHeaders validates action or hybrid-authentication HTTP header
// fields, rejecting empty or invalid RFC 9110 field names, CR/LF/NUL/control
// bytes, and forbidden framing or `Host` overrides as
// [*EndpointUnavailableError] with sanitized endpoint text.
func ValidateActionHeaders(op string, endpoint string, headers map[string]string) error {
	safeEndpoint := RedactEndpoint(endpoint)
	for k, v := range headers {
		if !isHTTPFieldToken(k) {
			return &EndpointUnavailableError{
				Op:       op,
				Endpoint: safeEndpoint,
				Reason:   fmt.Sprintf("invalid HTTP header field name %q", RedactDiagnostic(k)),
			}
		}
		switch strings.ToLower(k) {
		case "host", "content-length", "transfer-encoding", "trailer", "te", "upgrade", "connection", "keep-alive", "proxy-authenticate", "proxy-authorization":
			return &EndpointUnavailableError{
				Op:       op,
				Endpoint: safeEndpoint,
				Reason:   fmt.Sprintf("forbidden framing or host header override %q", k),
			}
		}
		if !isValidHTTPFieldValue(v) {
			return &EndpointUnavailableError{
				Op:       op,
				Endpoint: safeEndpoint,
				Reason:   fmt.Sprintf("invalid control bytes in HTTP header %q", k),
			}
		}
	}
	return nil
}

func isHTTPFieldToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		default:
			return false
		}
	}
	return true
}

func isValidHTTPFieldValue(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == 0 || c == '\r' || c == '\n' || (c < 0x20 && c != '\t') || c == 0x7f {
			return false
		}
	}
	return true
}

// ResolveActionExpiry validates and resolves action `expires_in` and `expires_at`
// expiration metadata:
//   - `expires_in` must lie within `[-2147483647, 2147483647]` and takes
//     precedence over `expires_at` when both are present.
//   - `expires_at` (when used) must be a valid RFC 3339 timestamp (with
//     `0001-01-01T00:00:00Z` treated as no advertised expiry).
func ResolveActionExpiry(
	op string,
	endpoint string,
	now time.Time,
	expiresIn opt.Val[int64],
	expiresAtRaw string,
) (expiresAt time.Time, hasExpiry bool, err error) {
	safeEndpoint := RedactEndpoint(endpoint)
	if sec, ok := expiresIn.Get(); ok {
		if sec < -MaxActionExpiresInSeconds || sec > MaxActionExpiresInSeconds {
			return time.Time{}, false, &EndpointUnavailableError{
				Op:       op,
				Endpoint: safeEndpoint,
				Reason:   fmt.Sprintf("action expires_in %d outside [-2147483647, 2147483647]", sec),
			}
		}
		if now.IsZero() {
			return time.Time{}, false, &InvalidOptionsError{
				Op:     op,
				Option: "Now",
				Reason: "current time Now is required to evaluate relative action expiry",
			}
		}
		dur := time.Duration(sec) * time.Second
		return now.UTC().Add(dur), true, nil
	}
	if expiresAtRaw != "" {
		t, pErr := time.Parse(time.RFC3339Nano, expiresAtRaw)
		if pErr != nil {
			return time.Time{}, false, &EndpointUnavailableError{
				Op:       op,
				Endpoint: safeEndpoint,
				Reason:   "malformed RFC 3339 expires_at timestamp",
				Cause:    credential.RedactError(pErr),
			}
		}
		if t.UTC().Equal(time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)) {
			return time.Time{}, false, nil
		}
		return t.UTC(), true, nil
	}
	return time.Time{}, false, nil
}

// ValidateBatchPairs checks that every pair in pairs is valid for SHA-256
// storage and that no digest appears with conflicting sizes, returning
// deduplicated pairs in request order or [*InvalidOptionsError].
func ValidateBatchPairs(op string, pairs []PayloadPair) ([]PayloadPair, error) {
	seenSize := make(map[OID]int64, len(pairs))
	seenSet := make(map[PayloadPair]bool, len(pairs))
	dedup := make([]PayloadPair, 0, len(pairs))
	for _, p := range pairs {
		if err := p.ValidateForStorage(op); err != nil {
			return nil, err
		}
		if prevSize, exists := seenSize[p.OID]; exists && prevSize != p.Size {
			return nil, &InvalidOptionsError{
				Op:     op,
				Option: "Objects",
				Value:  p.OID.Hex(),
				Reason: fmt.Sprintf("conflicting sizes (%d vs %d) for digest %s in batch", prevSize, p.Size, p.OID.Hex()),
			}
		}
		seenSize[p.OID] = p.Size
		if !seenSet[p] {
			seenSet[p] = true
			dedup = append(dedup, p)
		}
	}
	return dedup, nil
}

// SSHTransferMode classifies pure-SSH vs. HTTP/hybrid transfer selection
// (`negotiate`, `always`, or `never`).
type SSHTransferMode uint8

const (
	// SSHTransferNegotiate probes pure-SSH v3 transfer first and falls back to HTTP/hybrid when unavailable.
	SSHTransferNegotiate SSHTransferMode = iota
	// SSHTransferAlways requires pure-SSH v3 transfer without HTTP fallback.
	SSHTransferAlways
	// SSHTransferNever skips pure-SSH v3 transfer and uses HTTP or hybrid authentication directly.
	SSHTransferNever
)

// Valid reports whether m is a defined [SSHTransferMode].
func (m SSHTransferMode) Valid() bool {
	return m <= SSHTransferNever
}

// String returns `"negotiate"`, `"always"`, or `"never"`.
func (m SSHTransferMode) String() string {
	switch m {
	case SSHTransferNegotiate:
		return "negotiate"
	case SSHTransferAlways:
		return "always"
	case SSHTransferNever:
		return "never"
	default:
		return fmt.Sprintf("SSHTransferMode(%d)", m)
	}
}

// LocksVerifyMode classifies pre-push lock verification policy (`discover`,
// `off`, or `required`).
type LocksVerifyMode uint8

const (
	// LocksVerifyDiscover queries remote lock verification opportunistically and treats unsupported endpoints as non-fatal.
	LocksVerifyDiscover LocksVerifyMode = iota
	// LocksVerifyOff disables pre-push remote lock verification.
	LocksVerifyOff
	// LocksVerifyRequired requires pre-push remote lock verification to succeed.
	LocksVerifyRequired
)

// Valid reports whether m is a defined [LocksVerifyMode].
func (m LocksVerifyMode) Valid() bool {
	return m <= LocksVerifyRequired
}

// String returns `"discover"`, `"off"`, or `"required"`.
func (m LocksVerifyMode) String() string {
	switch m {
	case LocksVerifyDiscover:
		return "discover"
	case LocksVerifyOff:
		return "off"
	case LocksVerifyRequired:
		return "required"
	default:
		return fmt.Sprintf("LocksVerifyMode(%d)", m)
	}
}

// AgentDirection classifies the transfer directions supported by an external
// custom transfer agent.
type AgentDirection uint8

const (
	// AgentDirectionBoth enables the custom transfer agent for both downloads and uploads.
	AgentDirectionBoth AgentDirection = iota
	// AgentDirectionDownload enables the custom transfer agent for downloads only.
	AgentDirectionDownload
	// AgentDirectionUpload enables the custom transfer agent for uploads only.
	AgentDirectionUpload
	// AgentDirectionNone disables the custom transfer agent for both directions.
	AgentDirectionNone
)

// Valid reports whether d is a defined [AgentDirection].
func (d AgentDirection) Valid() bool {
	return d <= AgentDirectionNone
}

// Supports reports whether d makes an external custom transfer agent eligible
// for `op` (`download` or `upload`).
func (d AgentDirection) Supports(op TransferOperation) bool {
	switch d {
	case AgentDirectionBoth:
		return op == TransferDownload || op == TransferUpload
	case AgentDirectionDownload:
		return op == TransferDownload
	case AgentDirectionUpload:
		return op == TransferUpload
	default:
		return false
	}
}

// String returns `"both"`, `"download"`, `"upload"`, or `"none"`.
func (d AgentDirection) String() string {
	switch d {
	case AgentDirectionBoth:
		return "both"
	case AgentDirectionDownload:
		return "download"
	case AgentDirectionUpload:
		return "upload"
	case AgentDirectionNone:
		return "none"
	default:
		return fmt.Sprintf("AgentDirection(%d)", d)
	}
}

// CustomAgent describes one external custom LFS transfer agent program and its
// concurrency and direction policy.
type CustomAgent struct {
	Name       string
	Program    string
	Args       []string
	Concurrent bool
	Direction  AgentDirection
}

// OfferedAdapters computes the ordered batch `transfers` offer list for `op`.
func OfferedAdapters(
	op TransferOperation,
	basicTransfersOnly bool,
	tusTransfers bool,
	agents []CustomAgent,
) []string {
	if basicTransfersOnly {
		return []string{"basic"}
	}
	var offers []string
	seen := map[string]bool{
		"basic": true,
		"ssh":   true,
	}
	if op == TransferUpload && tusTransfers {
		offers = append(offers, "tus")
		seen["tus"] = true
	}
	offers = append(offers, "basic")
	for _, ag := range agents {
		if !ag.Direction.Supports(op) {
			continue
		}
		if ag.Name == "basic" || ag.Name == "ssh" || (ag.Name == "tus" && seen["tus"]) {
			continue
		}
		if !seen[ag.Name] {
			seen[ag.Name] = true
			offers = append(offers, ag.Name)
		}
	}
	return offers
}

// Endpoint holds a resolved LFS endpoint URL, any pure or hybrid SSH address or
// local-file path, and its indirect [urlpolicy.Origin] provenance.
type Endpoint struct {
	Remote         string
	Endpoint       string
	SSHAddress     string
	LocalPath      string
	IsFileEndpoint bool
	Origin         urlpolicy.Origin
	GitProtocol    string
	SchemeMissing  bool
}

// HasSSH reports whether e carries a pure or hybrid SSH endpoint address.
func (e Endpoint) HasSSH() bool {
	return e.SSHAddress != ""
}

// String formats e with any embedded URL userinfo or query secrets redacted.
func (e Endpoint) String() string {
	return fmt.Sprintf(
		"Endpoint{Remote:%q, Endpoint:%q, HasSSH:%v, SSHAddress:%q, IsFileEndpoint:%v}",
		RedactDiagnostic(e.Remote),
		RedactEndpoint(e.Endpoint),
		e.HasSSH(),
		RedactEndpoint(e.SSHAddress),
		e.IsFileEndpoint,
	)
}

// GoString formats e with any embedded URL userinfo or query secrets redacted.
func (e Endpoint) GoString() string {
	return fmt.Sprintf(
		"Endpoint{Remote:%q, Endpoint:%q, HasSSH:%v, SSHAddress:%q, LocalPath:%q, IsFileEndpoint:%v, Origin:%+v, GitProtocol:%q, SchemeMissing:%v}",
		RedactDiagnostic(e.Remote),
		RedactEndpoint(e.Endpoint),
		e.HasSSH(),
		RedactEndpoint(e.SSHAddress),
		RedactDiagnostic(e.LocalPath),
		e.IsFileEndpoint,
		e.Origin.Sanitize(),
		RedactDiagnostic(e.GitProtocol),
		e.SchemeMissing,
	)
}

// Format implements [fmt.Formatter] so `%v`, `%+v`, and `%#v` never print
// unredacted URL credentials or query tokens.
func (e Endpoint) Format(f fmt.State, verb rune) {
	switch verb {
	case 'v':
		if f.Flag('#') || f.Flag('+') {
			_, _ = io.WriteString(f, e.GoString())
			return
		}
		_, _ = io.WriteString(f, e.String())
	case 'q':
		_, _ = fmt.Fprintf(f, "%q", e.String())
	default:
		_, _ = io.WriteString(f, e.String())
	}
}

// PointerCandidate pairs a root-relative tree path with its referenced LFS
// [PayloadPair] for pre-push and payload-fetch workflows.
type PointerCandidate struct {
	Path string
	Pair PayloadPair
}

// StandaloneOpenRequest describes a validated local-path or `file://` target
// passed to [StandaloneFactory.OpenStandaloneStore] after scheme and target
// URL-policy checks succeed.
type StandaloneOpenRequest struct {
	Target    string
	LocalPath string
	IsFileURL bool
	Operation TransferOperation
	URLPolicy urlpolicy.Policy
	Origin    urlpolicy.Origin
}

// String formats r with any embedded URL userinfo or query secrets redacted.
func (r StandaloneOpenRequest) String() string {
	return fmt.Sprintf(
		"StandaloneOpenRequest{Target:%q, LocalPath:%q, IsFileURL:%v, Operation:%s}",
		RedactEndpoint(r.Target),
		RedactDiagnostic(r.LocalPath),
		r.IsFileURL,
		r.Operation,
	)
}

// GoString formats r with any embedded URL userinfo or query secrets redacted.
func (r StandaloneOpenRequest) GoString() string {
	return fmt.Sprintf(
		"StandaloneOpenRequest{Target:%q, LocalPath:%q, IsFileURL:%v, Operation:%s, Origin:%+v}",
		RedactEndpoint(r.Target),
		RedactDiagnostic(r.LocalPath),
		r.IsFileURL,
		r.Operation,
		r.Origin.Sanitize(),
	)
}

// Format implements [fmt.Formatter] so `%v`, `%+v`, and `%#v` never print
// unredacted URL credentials or query tokens.
func (r StandaloneOpenRequest) Format(f fmt.State, verb rune) {
	switch verb {
	case 'v':
		if f.Flag('#') || f.Flag('+') {
			_, _ = io.WriteString(f, r.GoString())
			return
		}
		_, _ = io.WriteString(f, r.String())
	case 'q':
		_, _ = fmt.Fprintf(f, "%q", r.String())
	default:
		_, _ = io.WriteString(f, r.String())
	}
}

// StandaloneFactory opens a local LFS payload store for an in-process or
// wire-protocol `lfs-standalone-file` transfer without coupling callers to
// concrete `.git` layout or filesystem store packages.
//
// When the returned `io.Closer` is non-nil, the caller closes it once the
// transfer or probe completes.
type StandaloneFactory interface {
	OpenStandaloneStore(ctx context.Context, req StandaloneOpenRequest) (PayloadReadWriter, io.Closer, error)
}

// StandaloneFactoryFunc adapts a function to [StandaloneFactory].
type StandaloneFactoryFunc func(ctx context.Context, req StandaloneOpenRequest) (PayloadReadWriter, io.Closer, error)

// OpenStandaloneStore invokes f(ctx, req), failing with [ErrInvalidOptions]
// when f is nil.
func (f StandaloneFactoryFunc) OpenStandaloneStore(ctx context.Context, req StandaloneOpenRequest) (PayloadReadWriter, io.Closer, error) {
	if ctx == nil {
		panic("lfs: nil context.Context in StandaloneFactoryFunc.OpenStandaloneStore is misuse")
	}
	if f == nil {
		return nil, nil, &InvalidOptionsError{
			Op:     "standalone-file",
			Option: "StandaloneFactory",
			Reason: "StandaloneFactoryFunc is nil",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return f(ctx, req)
}

// TusUploadStore manages server-side partial upload resources for tus 1.0.0
// `HEAD`, `PATCH`, `Abort`, and idle-TTL garbage collection without coupling
// storage bricks to HTTP wire packages.
type TusUploadStore interface {
	CurrentOffset(ctx context.Context, repo RepositoryID, pair PayloadPair) (int64, error)
	AppendAndMaybePublish(
		ctx context.Context,
		repo RepositoryID,
		uploader PrincipalID,
		pair PayloadPair,
		expectedOffset int64,
		r io.Reader,
		bounds IOBounds,
		payloads ServerPayloadStore,
		now time.Time,
	) (newOffset int64, published *PutPayloadResult, conflict bool, err error)
	Abort(ctx context.Context, repo RepositoryID, pair PayloadPair) error
	PruneExpired(ctx context.Context, cutoff time.Time) (int, error)
}
