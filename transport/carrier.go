package transport

import (
	"context"
	"fmt"
	"io"
	"maps"
	"strings"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// AddressFamily selects the IP address family network carriers may resolve and
// connect to.
type AddressFamily uint8

const (
	// AddressFamilyAll permits resolving and connecting over either IPv4 or IPv6.
	AddressFamilyAll AddressFamily = 0
	// AddressFamilyIPv4 restricts network resolution and connections to IPv4.
	AddressFamilyIPv4 AddressFamily = 1
	// AddressFamilyIPv6 restricts network resolution and connections to IPv6.
	AddressFamilyIPv6 AddressFamily = 2
)

// Valid reports whether f is a defined [AddressFamily] constant.
func (f AddressFamily) Valid() bool {
	return f <= AddressFamilyIPv6
}

// String returns "all", "ipv4", or "ipv6".
func (f AddressFamily) String() string {
	switch f {
	case AddressFamilyAll:
		return "all"
	case AddressFamilyIPv4:
		return "ipv4"
	case AddressFamilyIPv6:
		return "ipv6"
	default:
		return fmt.Sprintf("AddressFamily(%d)", f)
	}
}

// TCPNetwork returns the Go net dial network ("tcp", "tcp4", or "tcp6") for f.
func (f AddressFamily) TCPNetwork() string {
	switch f {
	case AddressFamilyIPv4:
		return "tcp4"
	case AddressFamilyIPv6:
		return "tcp6"
	default:
		return "tcp"
	}
}

// CarrierBounds holds explicit finite caller bounds for carrier address/header
// bytes, request/response/decompressed bytes, redirects, and idle wait
// duration.
//
// Zero count or byte bounds admit none, and a zero IdleTimeout permits no
// waiting; use [DefaultCarrierBounds] for standard finite bounds.
type CarrierBounds struct {
	MaxAddressBytes      int
	MaxHeaderBytes       int
	MaxRequestBytes      int64
	MaxResponseBytes     int64
	MaxDecompressedBytes int64
	MaxRedirects         int
	IdleTimeout          time.Duration
}

// DefaultCarrierBounds returns explicit finite [CarrierBounds] suitable for
// standard network and subprocess carrier operations.
func DefaultCarrierBounds() CarrierBounds {
	return CarrierBounds{
		MaxAddressBytes:      8192,
		MaxHeaderBytes:       65536,
		MaxRequestBytes:      512 << 20,
		MaxResponseBytes:     2 << 30,
		MaxDecompressedBytes: 2 << 30,
		MaxRedirects:         10,
		IdleTimeout:          5 * time.Minute,
	}
}

// ValidateCarrierBounds rejects negative [CarrierBounds] fields with
// [*CarrierFailureError] ahead of cancellation or contact.
func ValidateCarrierBounds(b CarrierBounds, carrier, phase, rawDest string) error {
	mkErr := func(kind CarrierLimitKind, limit int64, idle time.Duration, reason string) error {
		cerr := NewCarrierFailureError(carrier, ConversationUnknown, phase, rawDest, reason, nil)
		cerr.Bound = kind
		cerr.Limit = limit
		cerr.IdleBound = idle
		return cerr
	}
	if b.MaxAddressBytes < 0 {
		return mkErr(CarrierLimitAddressBytes, int64(b.MaxAddressBytes), 0, "negative MaxAddressBytes")
	}
	if b.MaxHeaderBytes < 0 {
		return mkErr(CarrierLimitHeaderBytes, int64(b.MaxHeaderBytes), 0, "negative MaxHeaderBytes")
	}
	if b.MaxRequestBytes < 0 {
		return mkErr(CarrierLimitRequestBytes, b.MaxRequestBytes, 0, "negative MaxRequestBytes")
	}
	if b.MaxResponseBytes < 0 {
		return mkErr(CarrierLimitResponseBytes, b.MaxResponseBytes, 0, "negative MaxResponseBytes")
	}
	if b.MaxDecompressedBytes < 0 {
		return mkErr(CarrierLimitDecompressedBytes, b.MaxDecompressedBytes, 0, "negative MaxDecompressedBytes")
	}
	if b.MaxRedirects < 0 {
		return mkErr(CarrierLimitRedirects, int64(b.MaxRedirects), 0, "negative MaxRedirects")
	}
	if b.IdleTimeout < 0 {
		return mkErr(CarrierLimitIdle, 0, b.IdleTimeout, "negative IdleTimeout")
	}
	return nil
}

// SchemeCheckRequest describes a scheme or explicit helper name checked against
// a [SchemePolicy].
type SchemeCheckRequest struct {
	Scheme        string
	UserInitiated bool
}

// SchemePolicy decides whether a URL scheme or explicit helper name is enabled
// for an operation.
type SchemePolicy interface {
	AllowScheme(req SchemeCheckRequest) bool
}

// SchemePolicyFunc adapts a plain function to [SchemePolicy]. A nil function
// denies all schemes.
type SchemePolicyFunc func(req SchemeCheckRequest) bool

// AllowScheme invokes f(req), returning false when f is nil.
func (f SchemePolicyFunc) AllowScheme(req SchemeCheckRequest) bool {
	if f == nil {
		return false
	}
	return f(req)
}

// AllowAllSchemes returns a [SchemePolicy] that enables every scheme.
func AllowAllSchemes() SchemePolicy {
	return SchemePolicyFunc(func(SchemeCheckRequest) bool { return true })
}

// DenyAllSchemes returns a [SchemePolicy] that disables every scheme.
func DenyAllSchemes() SchemePolicy {
	return SchemePolicyFunc(func(SchemeCheckRequest) bool { return false })
}

// AllowSchemes returns a [SchemePolicy] that enables only the named lowercase
// schemes or helper names and denies all others.
func AllowSchemes(schemes ...string) SchemePolicy {
	allowed := make(map[string]bool, len(schemes))
	for _, s := range schemes {
		if s != "" {
			allowed[strings.ToLower(s)] = true
		}
	}
	return SchemePolicyFunc(func(req SchemeCheckRequest) bool {
		return allowed[strings.ToLower(req.Scheme)]
	})
}

type defaultGitSchemePolicy struct{}

func (defaultGitSchemePolicy) AllowScheme(req SchemeCheckRequest) bool {
	switch strings.ToLower(req.Scheme) {
	case "http", "https", "git", "ssh":
		return true
	case "ext":
		return false
	default:
		return req.UserInitiated
	}
}

// DefaultGitSchemePolicy returns the pure default scheme-allow policy table
// (`http`, `https`, `git`, and `ssh` always enabled; `ext` never enabled; all
// other schemes including `file` and `fd` enabled only when UserInitiated is
// true) without reading ambient configuration or environment variables.
func DefaultGitSchemePolicy() SchemePolicy {
	return defaultGitSchemePolicy{}
}

// AllowRegisteredCarriers returns a [SchemePolicy] that admits any custom
// scheme or helper name explicitly registered in set (while preserving base's
// rules for built-in local/process schemes "ext", "fd", and "file") and
// delegates all other scheme checks to base (denying when base is nil).
func AllowRegisteredCarriers(set CarrierSet, base SchemePolicy) SchemePolicy {
	return SchemePolicyFunc(func(req SchemeCheckRequest) bool {
		if base != nil {
			if fn, ok := base.(SchemePolicyFunc); !ok || fn != nil {
				if base.AllowScheme(req) {
					return true
				}
			}
		}
		s := strings.ToLower(strings.TrimSpace(req.Scheme))
		switch s {
		case "", "ext", "fd", "file":
			return false
		}
		_, ok := set.Lookup(s)
		return ok
	})
}

func checkSchemeAllowed(policy SchemePolicy, scheme string, userInitiated bool, carrier, phase, rawDest string) error {
	if policy == nil {
		return NewCarrierFailureError(carrier, ConversationUnknown, phase, rawDest, fmt.Sprintf("protocol %q is disabled (nil SchemePolicy)", scheme), nil)
	}
	if fn, ok := policy.(SchemePolicyFunc); ok && fn == nil {
		return NewCarrierFailureError(carrier, ConversationUnknown, phase, rawDest, fmt.Sprintf("protocol %q is disabled (nil SchemePolicyFunc)", scheme), nil)
	}
	if !policy.AllowScheme(SchemeCheckRequest{Scheme: strings.ToLower(scheme), UserInitiated: userInitiated}) {
		return NewCarrierFailureError(carrier, ConversationUnknown, phase, rawDest, fmt.Sprintf("protocol %q is not allowed", scheme), nil)
	}
	return nil
}

// ServiceRequest carries the explicit parameters needed by a [Carrier] to open
// a [Conversation] for one remote service.
type ServiceRequest struct {
	Address         Address
	Origin          urlpolicy.Origin
	UserInitiated   bool
	Service         Service
	RemoteProgram   string
	OfferedVersion  ProtocolVersion
	ExtraParameters []string
	Bounds          CarrierBounds
	AddressFamily   AddressFamily
	URLPolicy       urlpolicy.Policy
	SchemePolicy    SchemePolicy
	Credentials     []credential.Source
	Events          EventSink
}

type initialPolicyCheckedKey struct{}

func withInitialPolicyChecked(ctx context.Context) context.Context {
	return context.WithValue(ctx, initialPolicyCheckedKey{}, true)
}

func isInitialPolicyChecked(ctx context.Context) bool {
	v, _ := ctx.Value(initialPolicyCheckedKey{}).(bool)
	return v
}

func preflightDirectCarrierRequest(
	req ServiceRequest,
	carrierName string,
	kind ConversationKind,
	requireAddress bool,
) error {
	rawDest := req.Address.Raw()
	if err := ValidateCarrierBounds(req.Bounds, carrierName, "open", rawDest); err != nil {
		return err
	}
	if requireAddress && req.Address.IsZero() {
		return NewCarrierFailureError(carrierName, kind, "address", "", "missing parsed ServiceRequest.Address", nil)
	}
	if !req.Address.IsZero() && len(rawDest) > req.Bounds.MaxAddressBytes {
		cerr := NewCarrierFailureError(carrierName, kind, "address", rawDest, "address length exceeds MaxAddressBytes", nil)
		cerr.Bound = CarrierLimitAddressBytes
		cerr.Limit = int64(req.Bounds.MaxAddressBytes)
		cerr.Observed = int64(len(rawDest))
		return cerr
	}
	if !req.Service.Valid() {
		return NewCarrierFailureError(carrierName, kind, "open", rawDest, fmt.Sprintf("unsupported service %q", req.Service), nil)
	}
	if !req.OfferedVersion.Valid() {
		return NewCarrierFailureError(carrierName, kind, "open", rawDest, fmt.Sprintf("invalid offered protocol version %s", req.OfferedVersion), nil)
	}
	if !req.AddressFamily.Valid() {
		return NewCarrierFailureError(carrierName, kind, "open", rawDest, fmt.Sprintf("invalid address family %v", req.AddressFamily), nil)
	}
	return nil
}

func enforceInitialPoliciesIfUnchecked(
	ctx context.Context,
	req ServiceRequest,
	carrierName string,
	schemeKey string,
) error {
	if isInitialPolicyChecked(ctx) {
		return nil
	}
	rawDest := req.Address.Raw()
	if req.Origin.Kind != "" {
		checkReq := urlpolicy.URLCheckRequest{
			Target: rawDest,
			Origin: req.Origin,
		}
		if err := urlpolicy.Check(ctx, req.URLPolicy, checkReq); err != nil {
			return err
		}
	}
	if req.SchemePolicy != nil {
		if err := checkSchemeAllowed(req.SchemePolicy, schemeKey, req.UserInitiated, carrierName, "scheme-policy", rawDest); err != nil {
			return err
		}
	}
	return nil
}

// Carrier opens a [Conversation] for a validated [ServiceRequest].
type Carrier interface {
	Open(ctx context.Context, req ServiceRequest) (Conversation, error)
}

// CarrierFunc adapts a plain function to [Carrier].
type CarrierFunc func(ctx context.Context, req ServiceRequest) (Conversation, error)

// Open invokes f(ctx, req) after checking ctx and f.
func (f CarrierFunc) Open(ctx context.Context, req ServiceRequest) (Conversation, error) {
	if ctx == nil {
		panic("transport: nil context.Context in CarrierFunc.Open is misuse")
	}
	if f == nil {
		return nil, NewCarrierFailureError("custom", ConversationUnknown, "open", req.Address.Raw(), "nil CarrierFunc", nil)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, req)
}

// CarrierEntry binds one lowercase scheme or explicit helper name to a [Carrier]
// inside a [CarrierSet].
type CarrierEntry struct {
	Name    string
	Carrier Carrier
}

// CarrierSet is an immutable, value-passed mapping from URL schemes and
// explicit `<name>::` helper names to [Carrier] implementations with zero
// global registry or implicit subprocess fallback.
type CarrierSet struct {
	byName         map[string]Carrier
	fallbackHelper Carrier
}

// NewCarrierSet constructs a [CarrierSet] from entries (later entries with the
// same lowercase Name replace earlier ones).
func NewCarrierSet(entries ...CarrierEntry) CarrierSet {
	if len(entries) == 0 {
		return CarrierSet{}
	}
	m := make(map[string]Carrier, len(entries))
	for _, e := range entries {
		name := strings.ToLower(strings.TrimSpace(e.Name))
		if name == "" || e.Carrier == nil {
			continue
		}
		if fn, ok := e.Carrier.(CarrierFunc); ok && fn == nil {
			continue
		}
		m[name] = e.Carrier
	}
	return CarrierSet{byName: m}
}

// WithCarrier returns a new [CarrierSet] adding or replacing name with c
// without mutating s.
func (s CarrierSet) WithCarrier(name string, c Carrier) CarrierSet {
	norm := strings.ToLower(strings.TrimSpace(name))
	m := make(map[string]Carrier, len(s.byName)+1)
	maps.Copy(m, s.byName)
	if norm != "" && c != nil {
		if fn, ok := c.(CarrierFunc); !ok || fn != nil {
			m[norm] = c
		} else {
			delete(m, norm)
		}
	}
	return CarrierSet{byName: m, fallbackHelper: s.fallbackHelper}
}

// WithFallbackHelper returns a new [CarrierSet] that uses helper ONLY for
// `<name>::<address>` or `<scheme>://` addresses that have no explicit entry in
// s, never falling back to helper when an explicit carrier entry declines or
// fails.
func (s CarrierSet) WithFallbackHelper(helper Carrier) CarrierSet {
	m := make(map[string]Carrier, len(s.byName))
	maps.Copy(m, s.byName)
	if helper != nil {
		if fn, ok := helper.(CarrierFunc); ok && fn == nil {
			helper = nil
		}
	}
	return CarrierSet{byName: m, fallbackHelper: helper}
}

// Lookup returns the [Carrier] registered for name, if any.
func (s CarrierSet) Lookup(name string) (Carrier, bool) {
	if s.byName == nil {
		return nil, false
	}
	c, ok := s.byName[strings.ToLower(name)]
	return c, ok
}

// Open validates req's address, bounds, cancellation, indirect URL policy, and
// scheme allow policy in strict precedence order before dispatching to the
// matching [Carrier] in s.
func (s CarrierSet) Open(ctx context.Context, req ServiceRequest) (Conversation, error) {
	if ctx == nil {
		panic("transport: nil context.Context in CarrierSet.Open is misuse")
	}
	addr := req.Address
	rawTarget := addr.Raw()

	// 1. Preflight bounds, address, service, version, and family BEFORE
	// cancellation.
	if err := ValidateCarrierBounds(req.Bounds, "carrier", "open", rawTarget); err != nil {
		return nil, err
	}
	if addr.IsZero() {
		return nil, NewCarrierFailureError("carrier", ConversationUnknown, "address", "", "missing parsed ServiceRequest.Address", nil)
	}
	if len(rawTarget) > req.Bounds.MaxAddressBytes {
		cerr := NewCarrierFailureError("carrier", ConversationUnknown, "address", rawTarget, "address length exceeds MaxAddressBytes", nil)
		cerr.Bound = CarrierLimitAddressBytes
		cerr.Limit = int64(req.Bounds.MaxAddressBytes)
		cerr.Observed = int64(len(rawTarget))
		return nil, cerr
	}
	if !req.Service.Valid() {
		return nil, NewCarrierFailureError(addr.PolicyScheme(), ConversationUnknown, "open", rawTarget, fmt.Sprintf("unsupported service %q", req.Service), nil)
	}
	if !req.OfferedVersion.Valid() {
		return nil, NewCarrierFailureError(addr.PolicyScheme(), ConversationUnknown, "open", rawTarget, fmt.Sprintf("invalid offered protocol version %s", req.OfferedVersion), nil)
	}
	if !req.AddressFamily.Valid() {
		return nil, NewCarrierFailureError(addr.PolicyScheme(), ConversationUnknown, "open", rawTarget, fmt.Sprintf("invalid address family %v", req.AddressFamily), nil)
	}

	// Select target carrier before contact so missing-carrier fails cleanly.
	lookupKey := addr.PolicyScheme()
	if addr.Kind() == AddressHelper {
		lookupKey = strings.ToLower(addr.Helper())
	}
	chosen, foundExplicit := s.Lookup(lookupKey)
	if !foundExplicit && (addr.Kind() == AddressHelper || addr.Kind() == AddressHelperScheme) && s.fallbackHelper != nil {
		chosen = s.fallbackHelper
	}
	if chosen == nil {
		return nil, NewCarrierFailureError(lookupKey, ConversationUnknown, "open", rawTarget, fmt.Sprintf("no carrier available for %q", lookupKey), nil)
	}

	// 2. Check already-raised cancellation BEFORE policy callbacks or connections.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// 3. Indirect URL consent check BEFORE contact.
	if req.Origin.Kind != "" {
		checkReq := urlpolicy.URLCheckRequest{
			Target: rawTarget,
			Origin: req.Origin,
		}
		if err := urlpolicy.Check(ctx, req.URLPolicy, checkReq); err != nil {
			return nil, err
		}
	}

	// 4. Scheme allow policy check BEFORE contact.
	if err := checkSchemeAllowed(req.SchemePolicy, lookupKey, req.UserInitiated, lookupKey, "scheme-policy", rawTarget); err != nil {
		return nil, err
	}

	// 5. Open conversation on the selected carrier only, without falling back to
	// a remote helper if the selected carrier fails.
	return chosen.Open(withInitialPolicyChecked(ctx), req)
}

// ServiceServerRequest carries the carrier-decoded metadata delivered to a
// server [ServiceHandler] by [ServeGitTCP], [ServeHTTPRequest], or [ServeSSH].
type ServiceServerRequest struct {
	Service           Service
	Kind              ConversationKind
	AdvertiseOnly     bool
	RepositoryPath    string
	Version           ProtocolVersion
	ExtraParameters   []string
	AuthenticatedUser string
	PeerAddress       string
	RequestedHost     string
	CanonicalHost     string
	ResolvedIP        string
	RequestedPort     string
	ServingTimeout    time.Duration
}

// ServiceHandler executes one server-side Git service invocation
// (`upload-pack`, `receive-pack`, or `upload-archive`) over `(r, w)` once a
// server carrier adapter has decoded and authorized the request.
type ServiceHandler interface {
	ServeGitService(ctx context.Context, req ServiceServerRequest, r *ServiceStreams) error
}

// ServiceStreams carries the request input reader, response output writer, and
// optional event sink passed to [ServiceHandler.ServeGitService].
type ServiceStreams struct {
	Reader io.Reader
	Writer io.Writer
	Events EventSink
}

// ServiceHandlerFunc adapts a plain function to [ServiceHandler].
type ServiceHandlerFunc func(ctx context.Context, req ServiceServerRequest, streams *ServiceStreams) error

// ServeGitService invokes f(ctx, req, streams).
func (f ServiceHandlerFunc) ServeGitService(ctx context.Context, req ServiceServerRequest, streams *ServiceStreams) error {
	if ctx == nil {
		panic("transport: nil context.Context in ServiceHandlerFunc.ServeGitService is misuse")
	}
	if f == nil {
		return NewCarrierFailureError("server", req.Kind, "serve", req.RepositoryPath, "nil ServiceHandlerFunc", nil)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return f(ctx, req, streams)
}
