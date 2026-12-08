package transport

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// DefaultHTTPPostBuffer, MinHTTPPostBuffer, DefaultHTTPUserAgent, and
// DefaultHTTPMaxConcurrentRequests define the standard HTTP client constants.
const (
	DefaultHTTPPostBuffer            = 1048320
	MinHTTPPostBuffer                = 65520
	DefaultHTTPUserAgent             = "git-go"
	DefaultHTTPMaxConcurrentRequests = 5
)

// RedirectMode controls HTTP redirect following across discovery and POST
// rounds.
type RedirectMode uint8

const (
	// RedirectNever refuses all HTTP redirects.
	RedirectNever RedirectMode = 0
	// RedirectInitial follows HTTP redirects only on the initial discovery request.
	RedirectInitial RedirectMode = 1
	// RedirectAlways follows HTTP redirects across discovery and subsequent requests.
	RedirectAlways RedirectMode = 2
)

// Valid reports whether m is a defined [RedirectMode].
func (m RedirectMode) Valid() bool {
	return m <= RedirectAlways
}

// String returns "never", "initial", or "always".
func (m RedirectMode) String() string {
	switch m {
	case RedirectNever:
		return "never"
	case RedirectInitial:
		return "initial"
	case RedirectAlways:
		return "always"
	default:
		return fmt.Sprintf("RedirectMode(%d)", m)
	}
}

// HTTPStaticMode controls whether HTTP discovery rejects non-smart replies,
// falls back to the static repository view, or forces static discovery without
// `?service=`.
type HTTPStaticMode uint8

const (
	// HTTPStaticDisabled rejects non-smart HTTP discovery responses.
	HTTPStaticDisabled HTTPStaticMode = 0
	// HTTPStaticFallback falls back to static HTTP discovery when smart discovery is unsupported.
	HTTPStaticFallback HTTPStaticMode = 1
	// HTTPStaticForced performs static HTTP discovery directly without smart service query parameters.
	HTTPStaticForced HTTPStaticMode = 2
)

// Valid reports whether m is a defined [HTTPStaticMode].
func (m HTTPStaticMode) Valid() bool {
	return m <= HTTPStaticForced
}

// String returns "disabled", "fallback", or "forced".
func (m HTTPStaticMode) String() string {
	switch m {
	case HTTPStaticDisabled:
		return "disabled"
	case HTTPStaticFallback:
		return "fallback"
	case HTTPStaticForced:
		return "forced"
	default:
		return fmt.Sprintf("HTTPStaticMode(%d)", m)
	}
}

// HTTPProactiveAuth selects proactive credential attachment before an HTTP 401
// challenge.
type HTTPProactiveAuth uint8

const (
	// ProactiveAuthNone waits for an HTTP 401 challenge before attaching credentials.
	ProactiveAuthNone HTTPProactiveAuth = 0
	// ProactiveAuthBasic proactively sends HTTP Basic credentials before an HTTP 401 challenge.
	ProactiveAuthBasic HTTPProactiveAuth = 1
	// ProactiveAuthAuto proactively sends Basic or explicit Authorization credentials before an HTTP 401 challenge.
	ProactiveAuthAuto HTTPProactiveAuth = 2
)

// Valid reports whether p is a defined [HTTPProactiveAuth].
func (p HTTPProactiveAuth) Valid() bool {
	return p <= ProactiveAuthAuto
}

// HTTPProxyAuthMethod selects the authentication scheme constraint for HTTP
// proxy challenges.
type HTTPProxyAuthMethod uint8

const (
	// ProxyAuthAny permits any supported HTTP proxy authentication scheme.
	ProxyAuthAny HTTPProxyAuthMethod = 0
	// ProxyAuthBasic restricts HTTP proxy authentication to Basic.
	ProxyAuthBasic HTTPProxyAuthMethod = 1
	// ProxyAuthDigest restricts HTTP proxy authentication to Digest.
	ProxyAuthDigest HTTPProxyAuthMethod = 2
	// ProxyAuthNegotiate restricts HTTP proxy authentication to Negotiate.
	ProxyAuthNegotiate HTTPProxyAuthMethod = 3
	// ProxyAuthNTLM restricts HTTP proxy authentication to NTLM.
	ProxyAuthNTLM HTTPProxyAuthMethod = 4
)

// Valid reports whether m is a defined [HTTPProxyAuthMethod].
func (m HTTPProxyAuthMethod) Valid() bool {
	return m <= ProxyAuthNTLM
}

// String returns the canonical proxy authentication method name.
func (m HTTPProxyAuthMethod) String() string {
	switch m {
	case ProxyAuthAny:
		return "anyauth"
	case ProxyAuthBasic:
		return "basic"
	case ProxyAuthDigest:
		return "digest"
	case ProxyAuthNegotiate:
		return "negotiate"
	case ProxyAuthNTLM:
		return "ntlm"
	default:
		return fmt.Sprintf("HTTPProxyAuthMethod(%d)", m)
	}
}

// HTTPGSSAPIDelegation selects the GSSAPI credential delegation policy during
// Negotiate authentication.
type HTTPGSSAPIDelegation uint8

const (
	// GSSAPIDelegationDefault uses the provider's default GSSAPI delegation behavior.
	GSSAPIDelegationDefault HTTPGSSAPIDelegation = 0
	// GSSAPIDelegationNone disables GSSAPI credential delegation.
	GSSAPIDelegationNone HTTPGSSAPIDelegation = 1
	// GSSAPIDelegationPolicy delegates GSSAPI credentials only when permitted by KDC policy.
	GSSAPIDelegationPolicy HTTPGSSAPIDelegation = 2
	// GSSAPIDelegationAlways unconditionally requests GSSAPI credential delegation.
	GSSAPIDelegationAlways HTTPGSSAPIDelegation = 3
)

// Valid reports whether d is a defined [HTTPGSSAPIDelegation].
func (d HTTPGSSAPIDelegation) Valid() bool {
	return d <= GSSAPIDelegationAlways
}

// String returns the canonical delegation policy name.
func (d HTTPGSSAPIDelegation) String() string {
	switch d {
	case GSSAPIDelegationDefault:
		return "default"
	case GSSAPIDelegationNone:
		return "none"
	case GSSAPIDelegationPolicy:
		return "policy"
	case GSSAPIDelegationAlways:
		return "always"
	default:
		return fmt.Sprintf("HTTPGSSAPIDelegation(%d)", d)
	}
}

// HTTPProtocolVersion selects the HTTP wire version (`HTTP/1.1` or `HTTP/2`).
type HTTPProtocolVersion uint8

const (
	// HTTPVersionDefault permits normal HTTP version negotiation.
	HTTPVersionDefault HTTPProtocolVersion = 0
	// HTTPVersion11 restricts HTTP exchanges to HTTP/1.1.
	HTTPVersion11 HTTPProtocolVersion = 1
	// HTTPVersion2 enables HTTP/2 negotiation.
	HTTPVersion2 HTTPProtocolVersion = 2
)

// Valid reports whether v is a defined [HTTPProtocolVersion].
func (v HTTPProtocolVersion) Valid() bool {
	return v <= HTTPVersion2
}

// TLSMinVersion selects the minimum TLS protocol version for
// [HTTPClientSettings], explicitly representing legacy SSLv2/SSLv3 so they are
// refused before contact.
type TLSMinVersion uint8

const (
	// TLSVersionDefault uses the standard minimum TLS protocol version (TLS 1.2).
	TLSVersionDefault TLSMinVersion = 0
	// TLSVersionSSLv2 represents legacy SSLv2, which is always refused before network contact.
	TLSVersionSSLv2 TLSMinVersion = 1
	// TLSVersionSSLv3 represents legacy SSLv3, which is always refused before network contact.
	TLSVersionSSLv3 TLSMinVersion = 2
	// TLSVersion10 selects TLS 1.0 as the minimum protocol version.
	TLSVersion10 TLSMinVersion = 3
	// TLSVersion11 selects TLS 1.1 as the minimum protocol version.
	TLSVersion11 TLSMinVersion = 4
	// TLSVersion12 selects TLS 1.2 as the minimum protocol version.
	TLSVersion12 TLSMinVersion = 5
	// TLSVersion13 selects TLS 1.3 as the minimum protocol version.
	TLSVersion13 TLSMinVersion = 6
)

// Valid reports whether v is a defined [TLSMinVersion].
func (v TLSMinVersion) Valid() bool {
	return v <= TLSVersion13
}

// RedactProxyAddress removes userinfo credentials, query values, and fragments
// from a proxy address string (with or without an explicit `scheme://` prefix)
// so error diagnostics never expose proxy secrets.
func RedactProxyAddress(raw string) string {
	if raw == "" {
		return ""
	}
	if idx := strings.Index(raw, "://"); idx >= 0 {
		return raw[:idx] + "://" + strings.TrimPrefix(urlpolicy.RedactURL("//"+raw[idx+3:]), "//")
	}
	return strings.TrimPrefix(urlpolicy.RedactURL("//"+raw), "//")
}

// ProxyAddress is an immutable, validated HTTP or SOCKS proxy destination
// constructed via [ParseProxyAddress].
type ProxyAddress struct {
	scheme      string
	user        string
	hasUser     bool
	password    string
	hasPassword bool
	host        string
	ipv6Bracket bool
	port        int
	hasPort     bool
	path        string
	redacted    string
}

// IsZero reports whether p is the uninitialized zero-value [ProxyAddress].
func (p ProxyAddress) IsZero() bool { return p.scheme == "" && p.host == "" }

// Scheme returns the normalized lowercase proxy scheme (`http`, `https`, `socks4`, `socks4a`, `socks5`, or `socks5h`).
func (p ProxyAddress) Scheme() string { return p.scheme }

// User returns any proxy username parsed from the proxy authority.
func (p ProxyAddress) User() string { return p.user }

// HasUser reports whether a username component was present in the proxy authority.
func (p ProxyAddress) HasUser() bool { return p.hasUser }

// Password returns any inline proxy password parsed from the proxy authority.
func (p ProxyAddress) Password() string { return p.password }

// HasPassword reports whether a `:password` component was present in the proxy authority.
func (p ProxyAddress) HasPassword() bool { return p.hasPassword }

// Host returns the unbracketed proxy host name or IP literal.
func (p ProxyAddress) Host() string { return p.host }

// IPv6Bracket reports whether Host was enclosed in `[...]` brackets.
func (p ProxyAddress) IPv6Bracket() bool { return p.ipv6Bracket }

// Port returns the explicit numeric proxy port when [ProxyAddress.HasPort] is true.
func (p ProxyAddress) Port() int { return p.port }

// HasPort reports whether an explicit `:port` was present in the proxy authority.
func (p ProxyAddress) HasPort() bool { return p.hasPort }

// Path returns any path component parsed after the proxy authority.
func (p ProxyAddress) Path() string { return p.path }

// Redacted returns a sanitized form of p with userinfo secrets removed.
func (p ProxyAddress) Redacted() string { return p.redacted }

// String returns p.Redacted() so diagnostic formatting never exposes proxy secrets.
func (p ProxyAddress) String() string { return p.redacted }

// GoString formats p with secrets redacted so %#v never exposes password fields.
func (p ProxyAddress) GoString() string {
	if p.IsZero() {
		return "transport.ProxyAddress{}"
	}
	return fmt.Sprintf("transport.ProxyAddress{Scheme:%q, Redacted:%q}", p.scheme, p.redacted)
}

// Format implements [fmt.Formatter] so %s, %q, %v, %+v, and %#v never expose proxy secrets.
func (p ProxyAddress) Format(f fmt.State, verb rune) {
	switch verb {
	case 'v':
		if f.Flag('#') {
			_, _ = f.Write([]byte(p.GoString()))
			return
		}
		_, _ = f.Write([]byte(p.Redacted()))
	case 's':
		_, _ = f.Write([]byte(p.Redacted()))
	case 'q':
		_, _ = fmt.Fprintf(f, "%q", p.Redacted())
	default:
		_, _ = fmt.Fprintf(f, "%%!%c(transport.ProxyAddress=%s)", verb, p.Redacted())
	}
}

// WireHostPort returns `host[:port]` with brackets preserved for IPv6 hosts.
func (p ProxyAddress) WireHostPort() string {
	h := p.host
	if p.ipv6Bracket || strings.IndexByte(h, ':') >= 0 {
		h = "[" + h + "]"
	}
	if p.hasPort {
		return h + ":" + strconv.Itoa(p.port)
	}
	return h
}

// ParseProxyAddress parses a non-empty proxy address of the form
// `[scheme://][user[:password]@]host[:port][/path]`, defaulting scheme to
// `http`, admitting `http`, `https`, `socks4`, `socks4a`, `socks5`, and
// `socks5h`, and admitting a non-empty path only for a `socks*` scheme with
// host `localhost`.
func ParseProxyAddress(raw string) (ProxyAddress, error) {
	redactedRaw := RedactProxyAddress(raw)
	fail := func(reason string) (ProxyAddress, error) {
		return ProxyAddress{}, NewCarrierFailureError("http", ConversationStateless, "proxy", redactedRaw, reason, nil)
	}
	if raw == "" {
		return fail("empty proxy address")
	}
	if strings.IndexByte(raw, 0) >= 0 {
		return fail("proxy address contains NUL byte")
	}

	scheme := "http"
	rest := raw
	if idx := strings.Index(raw, "://"); idx >= 0 {
		if idx == 0 {
			return fail("missing scheme before '://' in proxy address")
		}
		scheme = strings.ToLower(raw[:idx])
		rest = raw[idx+3:]
	}
	switch scheme {
	case "http", "https", "socks4", "socks4a", "socks5", "socks5h":
	default:
		return fail(fmt.Sprintf("unsupported proxy scheme %q", scheme))
	}

	authority := rest
	pathPart := ""
	if slashIdx := strings.IndexByte(rest, '/'); slashIdx >= 0 {
		authority = rest[:slashIdx]
		pathPart = rest[slashIdx:]
	}
	if authority == "" {
		return fail("missing host in proxy address")
	}
	auth, err := parseURLAuthority(authority, true)
	if err != nil {
		return fail(err.Error())
	}
	if pathPart != "" && pathPart != "/" {
		isSocks := strings.HasPrefix(scheme, "socks")
		if !isSocks || !strings.EqualFold(auth.host, "localhost") {
			return fail("proxy path is permitted only for socks schemes on localhost")
		}
	}

	pa := ProxyAddress{
		scheme:      scheme,
		user:        auth.user,
		hasUser:     auth.hasUser,
		password:    auth.pass,
		hasPassword: auth.hasPass,
		host:        auth.host,
		ipv6Bracket: auth.ipv6Bracket,
		port:        auth.port,
		hasPort:     auth.hasPort,
		path:        pathPart,
	}
	pa.redacted = pa.scheme + "://" + pa.WireHostPort() + pa.path
	return pa, nil
}

// HostResolutionPin pins `Host:Port` to an ordered list of dialable IP
// addresses (`http.curloptResolve`).
type HostResolutionPin struct {
	Host      string
	Port      int
	Addresses []string
}

// FormatPublicKeyPinDER returns the canonical `sha256//<base64>` public-key pin
// string for a SubjectPublicKeyInfo DER payload.
func FormatPublicKeyPinDER(spkiDER []byte) string {
	hasher, _ := object.NewRawHasher(object.SHA256)
	_, _ = hasher.Write(spkiDER)
	id, _ := hasher.SumID()
	return "sha256//" + base64.StdEncoding.EncodeToString(id.RawBytes())
}

// HTTPClientSettings is the explicit typed Go value from which an HTTP
// carrier's client and transport behavior are constructed, with zero ambient
// configuration or environment reads.
type HTTPClientSettings struct {
	ProxyAddress            string
	ProxyAuthMethod         HTTPProxyAuthMethod
	ProxyRootCAs            *x509.CertPool
	ProxyClientCertificates []tls.Certificate
	NoProxy                 string
	TLSMinVersion           TLSMinVersion
	CipherSuites            []uint16
	InsecureSkipVerify      bool
	RootCAs                 *x509.CertPool
	ClientCertificates      []tls.Certificate
	PinnedPublicKey         string
	HTTPVersion             HTTPProtocolVersion
	ExtraHeaders            []string
	CookieJar               http.CookieJar
	UserAgent               string
	PostBuffer              int64
	LowSpeedLimit           int64
	LowSpeedTime            time.Duration
	KeepAliveIdle           time.Duration
	KeepAliveInterval       time.Duration
	KeepAliveCount          int
	EnableKeepAlive         bool
	MaxIdleConnsPerHost     int
	MaxConcurrentRequests   int
	MaxRetries              int
	RetryAfter              time.Duration
	MaxRetryTime            time.Duration
	ProactiveAuth           HTTPProactiveAuth
	EmptyAuth               bool
	GSSAPIDelegation        HTTPGSSAPIDelegation
	UseHTTPPath             bool
	HostResolutions         []HostResolutionPin
	AddressFamily           AddressFamily
	AllowCleartextCreds     bool
	Clock                   object.Clock
}

// DefaultHTTPClientSettings returns [HTTPClientSettings] initialized with
// standard finite defaults (`UserAgent: "git-go"`, `PostBuffer: 1048320`,
// `MaxConcurrentRequests: 5`, `MaxRetryTime: 300s`, `EnableKeepAlive: true`).
func DefaultHTTPClientSettings() HTTPClientSettings {
	return HTTPClientSettings{
		UserAgent:             DefaultHTTPUserAgent,
		PostBuffer:            DefaultHTTPPostBuffer,
		EnableKeepAlive:       true,
		MaxConcurrentRequests: DefaultHTTPMaxConcurrentRequests,
		MaxRetryTime:          300 * time.Second,
	}
}

func validateHTTPClientSettings(s HTTPClientSettings) (*ProxyAddress, [32]byte, bool, error) {
	fail := func(phase, reason string, cause error) (*ProxyAddress, [32]byte, bool, error) {
		return nil, [32]byte{}, false, NewCarrierFailureError("http", ConversationStateless, phase, "", reason, cause)
	}
	if !s.AddressFamily.Valid() {
		return fail("settings", "invalid AddressFamily", nil)
	}
	if !s.ProxyAuthMethod.Valid() {
		return fail("proxy-auth", "invalid ProxyAuthMethod", nil)
	}
	if !s.GSSAPIDelegation.Valid() {
		return fail("delegation", "invalid GSSAPIDelegation", nil)
	}
	if !s.TLSMinVersion.Valid() {
		return fail("tls", "invalid TLSMinVersion", nil)
	}
	if s.TLSMinVersion == TLSVersionSSLv2 || s.TLSMinVersion == TLSVersionSSLv3 {
		return fail("tls", "SSLv2 and SSLv3 are refused", nil)
	}
	if !s.HTTPVersion.Valid() {
		return fail("http-version", "invalid HTTPVersion", nil)
	}
	if !s.ProactiveAuth.Valid() {
		return fail("auth", "invalid ProactiveAuth", nil)
	}
	if s.PostBuffer < 0 {
		return fail("post-buffer", "negative PostBuffer", nil)
	}
	if s.MaxConcurrentRequests < 0 {
		return fail("concurrency", "negative MaxConcurrentRequests", nil)
	}
	if s.MaxRetries < 0 || s.RetryAfter < 0 || s.MaxRetryTime < 0 {
		return fail("rate-limit", "negative retry setting", nil)
	}
	for _, hdr := range s.ExtraHeaders {
		if strings.ContainsAny(hdr, "\x00\r\n") {
			return fail("extra-header", "extra HTTP header contains CR, LF, or NUL", nil)
		}
		name, _, hasColon := strings.Cut(hdr, ":")
		if !hasColon || strings.TrimSpace(name) == "" {
			return fail("extra-header", fmt.Sprintf("malformed extra HTTP header %q", hdr), nil)
		}
	}
	for _, pin := range s.HostResolutions {
		if pin.Host == "" || pin.Port < 1 || pin.Port > 65535 || len(pin.Addresses) == 0 {
			return fail("resolve", "invalid HostResolutionPin", nil)
		}
	}

	var parsedProxy *ProxyAddress
	if s.ProxyAddress != "" {
		pa, pErr := ParseProxyAddress(s.ProxyAddress)
		if pErr != nil {
			return nil, [32]byte{}, false, pErr
		}
		parsedProxy = &pa
	}

	var pinHash [32]byte
	hasPinHash := false
	if s.PinnedPublicKey != "" {
		b64 := strings.TrimPrefix(s.PinnedPublicKey, "sha256//")
		dec, err := base64.StdEncoding.DecodeString(b64)
		if err != nil || len(dec) != 32 {
			return fail("pinned-key", "PinnedPublicKey must decode to a 32-byte SHA-256 digest", err)
		}
		copy(pinHash[:], dec)
		hasPinHash = true
	}

	return parsedProxy, pinHash, hasPinHash, nil
}

type requestAddressFamilyKey struct{}

func effectiveAddressFamily(ctx context.Context, defaultFam AddressFamily) AddressFamily {
	if ctx != nil {
		if fam, ok := ctx.Value(requestAddressFamilyKey{}).(AddressFamily); ok && fam != AddressFamilyAll && fam.Valid() {
			return fam
		}
	}
	return defaultFam
}

type proxyConnectAuthError struct {
	headers []string
}

func (e *proxyConnectAuthError) Error() string {
	return "HTTP 407 proxy authentication required during CONNECT"
}

type socksAuthRequiredError struct{}

func (socksAuthRequiredError) Error() string {
	return "SOCKS5 proxy authentication required"
}

func buildHTTPClientWithProxyAuthHeader(settings HTTPClientSettings, extraProxyAuthHdr string) (*http.Client, error) {
	parsedProxy, pinHash, hasPinHash, err := validateHTTPClientSettings(settings)
	if err != nil {
		return nil, err
	}
	tr := buildHTTPTransport(settings, parsedProxy, pinHash, hasPinHash, extraProxyAuthHdr)
	return &http.Client{
		Transport: tr,
		Jar:       settings.CookieJar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

// BuildHTTPClient validates settings and constructs an [*http.Client] whose
// transport enforces TLS version/cipher/root/client-cert/pinned-key rules,
// HTTP/HTTPS/SOCKS4/SOCKS4a/SOCKS5/SOCKS5h proxy routing, host resolution pins,
// TCP keepalive, and address-family dialing.
func BuildHTTPClient(settings HTTPClientSettings) (*http.Client, error) {
	return buildHTTPClientWithProxyAuthHeader(settings, "")
}

func buildHTTPTransport(
	settings HTTPClientSettings,
	parsedProxy *ProxyAddress,
	pinHash [32]byte,
	hasPinHash bool,
	extraProxyAuthHdr string,
) *http.Transport {
	tlsCfg := &tls.Config{
		InsecureSkipVerify: settings.InsecureSkipVerify,
		RootCAs:            settings.RootCAs,
		Certificates:       slices.Clone(settings.ClientCertificates),
	}
	switch settings.TLSMinVersion {
	case TLSVersion10:
		tlsCfg.MinVersion = tls.VersionTLS10
	case TLSVersion11:
		tlsCfg.MinVersion = tls.VersionTLS11
	case TLSVersion12:
		tlsCfg.MinVersion = tls.VersionTLS12
	case TLSVersion13:
		tlsCfg.MinVersion = tls.VersionTLS13
	}
	if len(settings.CipherSuites) > 0 {
		tlsCfg.CipherSuites = slices.Clone(settings.CipherSuites)
	}
	if hasPinHash {
		expectedPin := pinHash
		tlsCfg.VerifyConnection = func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return &ServerUnverifiedError{Host: cs.ServerName, Reason: "peer presented no leaf certificate"}
			}
			leafSPKI := cs.PeerCertificates[0].RawSubjectPublicKeyInfo
			hasher, _ := object.NewRawHasher(object.SHA256)
			_, _ = hasher.Write(leafSPKI)
			gotID, _ := hasher.SumID()
			if !bytes.Equal(gotID.RawBytes(), expectedPin[:]) {
				return &ServerUnverifiedError{Host: cs.ServerName, Reason: "peer public key does not match pinned public key"}
			}
			return nil
		}
	}

	pinMap := make(map[string][]string, len(settings.HostResolutions))
	for _, pin := range settings.HostResolutions {
		key := strings.ToLower(pin.Host) + ":" + strconv.Itoa(pin.Port)
		pinMap[key] = slices.Clone(pin.Addresses)
	}

	var dialer net.Dialer
	if settings.EnableKeepAlive {
		dialer.KeepAliveConfig = net.KeepAliveConfig{
			Enable:   true,
			Idle:     settings.KeepAliveIdle,
			Interval: settings.KeepAliveInterval,
			Count:    settings.KeepAliveCount,
		}
	} else {
		dialer.KeepAlive = -1
	}

	dialDirect := func(ctx context.Context, addr string) (net.Conn, error) {
		fam := effectiveAddressFamily(ctx, settings.AddressFamily)
		network := fam.TCPNetwork()
		h, p, sErr := net.SplitHostPort(addr)
		if sErr == nil {
			if pinnedAddrs, ok := pinMap[strings.ToLower(h)+":"+p]; ok && len(pinnedAddrs) > 0 {
				var lastErr error
				for _, ipStr := range pinnedAddrs {
					conn, dErr := dialer.DialContext(ctx, network, net.JoinHostPort(ipStr, p))
					if dErr == nil {
						return conn, nil
					}
					lastErr = dErr
				}
				return nil, lastErr
			}
		}
		return dialer.DialContext(ctx, network, addr)
	}

	tr := &http.Transport{
		TLSClientConfig:   tlsCfg,
		ForceAttemptHTTP2: settings.HTTPVersion == HTTPVersion2,
	}
	if settings.HTTPVersion == HTTPVersion11 {
		tr.TLSNextProto = make(map[string]func(authority string, c *tls.Conn) http.RoundTripper)
	}
	if settings.MaxIdleConnsPerHost > 0 {
		tr.MaxIdleConnsPerHost = settings.MaxIdleConnsPerHost
	}

	switch {
	case parsedProxy == nil:
		tr.Proxy = nil
		tr.DialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
			return dialDirect(ctx, addr)
		}

	case strings.HasPrefix(parsedProxy.scheme, "socks"):
		proxyCopy := *parsedProxy
		tr.Proxy = nil
		tr.DialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
			targetHost, _, sErr := net.SplitHostPort(addr)
			if sErr == nil && isHostExcludedByNoProxy(targetHost, settings.NoProxy) {
				return dialDirect(ctx, addr)
			}
			fam := effectiveAddressFamily(ctx, settings.AddressFamily)
			return dialViaSOCKSProxy(ctx, &dialer, dialDirect, proxyCopy, addr, fam)
		}

	case parsedProxy.scheme == "https" && (settings.ProxyRootCAs != nil || len(settings.ProxyClientCertificates) > 0 || hasPinHash):
		proxyCopy := *parsedProxy
		proxyRoots := settings.ProxyRootCAs
		proxyInsecure := false
		if proxyRoots == nil {
			proxyRoots = settings.RootCAs
			proxyInsecure = settings.InsecureSkipVerify
		}
		proxyTLSCfg := &tls.Config{
			ServerName:         proxyCopy.host,
			RootCAs:            proxyRoots,
			InsecureSkipVerify: proxyInsecure,
			Certificates:       slices.Clone(settings.ProxyClientCertificates),
			MinVersion:         tlsCfg.MinVersion,
		}
		tr.Proxy = nil
		tr.DialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
			targetHost, _, sErr := net.SplitHostPort(addr)
			if sErr == nil && isHostExcludedByNoProxy(targetHost, settings.NoProxy) {
				return dialDirect(ctx, addr)
			}
			return dialHTTPSConnectProxy(ctx, dialDirect, proxyCopy, proxyTLSCfg, addr, extraProxyAuthHdr)
		}

	default:
		proxyURL := &url.URL{
			Scheme: parsedProxy.scheme,
			Host:   parsedProxy.WireHostPort(),
			Path:   parsedProxy.path,
		}
		if extraProxyAuthHdr != "" {
			tr.ProxyConnectHeader = http.Header{"Proxy-Authorization": []string{extraProxyAuthHdr}}
		} else if parsedProxy.hasUser {
			if parsedProxy.hasPassword {
				proxyURL.User = url.UserPassword(parsedProxy.user, parsedProxy.password)
			} else {
				proxyURL.User = url.User(parsedProxy.user)
			}
		}
		tr.Proxy = func(req *http.Request) (*url.URL, error) {
			if isHostExcludedByNoProxy(req.URL.Hostname(), settings.NoProxy) {
				return nil, nil
			}
			return proxyURL, nil
		}
		tr.OnProxyConnectResponse = func(_ context.Context, _ *url.URL, _ *http.Request, connectRes *http.Response) error {
			if connectRes != nil && connectRes.StatusCode == http.StatusProxyAuthRequired {
				return &proxyConnectAuthError{headers: slices.Clone(connectRes.Header.Values("Proxy-Authenticate"))}
			}
			return nil
		}
		tr.DialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
			return dialDirect(ctx, addr)
		}
	}

	return tr
}

func dialHTTPSConnectProxy(
	ctx context.Context,
	dialDirect func(context.Context, string) (net.Conn, error),
	pa ProxyAddress,
	proxyTLS *tls.Config,
	targetAddr string,
	extraProxyAuthHdr string,
) (net.Conn, error) {
	proxyPort := "443"
	if pa.hasPort {
		proxyPort = strconv.Itoa(pa.port)
	}
	rawConn, err := dialDirect(ctx, net.JoinHostPort(pa.host, proxyPort))
	if err != nil {
		return nil, err
	}
	tlsConn := tls.Client(rawConn, proxyTLS.Clone())
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		_ = rawConn.Close()
		return nil, err
	}

	afterDone := make(chan struct{})
	stopCancel := context.AfterFunc(ctx, func() {
		defer close(afterDone)
		_ = tlsConn.Close()
	})
	defer func() {
		if !stopCancel() {
			<-afterDone
		}
	}()
	if dl, ok := ctx.Deadline(); ok {
		_ = tlsConn.SetDeadline(dl)
		defer func() { _ = tlsConn.SetDeadline(time.Time{}) }()
	}

	hdr := make(http.Header)
	if extraProxyAuthHdr != "" {
		hdr.Set("Proxy-Authorization", extraProxyAuthHdr)
	} else if pa.hasUser || pa.hasPassword {
		tok := base64.StdEncoding.EncodeToString([]byte(pa.user + ":" + pa.password))
		hdr.Set("Proxy-Authorization", "Basic "+tok)
	}
	connectReq := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: targetAddr},
		Host:   targetAddr,
		Header: hdr,
	}
	if err := connectReq.Write(tlsConn); err != nil {
		_ = tlsConn.Close()
		return nil, err
	}
	br := bufio.NewReader(tlsConn)
	resp, err := http.ReadResponse(br, connectReq)
	if err != nil {
		_ = tlsConn.Close()
		return nil, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusProxyAuthRequired {
		_ = tlsConn.Close()
		return nil, &proxyConnectAuthError{headers: slices.Clone(resp.Header.Values("Proxy-Authenticate"))}
	}
	if resp.StatusCode != http.StatusOK {
		_ = tlsConn.Close()
		return nil, fmt.Errorf("https proxy CONNECT failed with status %s", resp.Status)
	}
	if br.Buffered() > 0 {
		return &bufferedNetConn{Conn: tlsConn, r: io.MultiReader(io.LimitReader(br, int64(br.Buffered())), tlsConn)}, nil
	}
	return tlsConn, nil
}

type bufferedNetConn struct {
	net.Conn
	r io.Reader
}

func (c *bufferedNetConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

func dialViaSOCKSProxy(
	ctx context.Context,
	unixDialer *net.Dialer,
	dialDirect func(context.Context, string) (net.Conn, error),
	pa ProxyAddress,
	targetAddr string,
	fam AddressFamily,
) (net.Conn, error) {
	targetHost, portStr, err := net.SplitHostPort(targetAddr)
	if err != nil {
		return nil, err
	}
	targetPort, err := strconv.Atoi(portStr)
	if err != nil || targetPort < 1 || targetPort > 65535 {
		return nil, fmt.Errorf("invalid target port %q for SOCKS proxy", portStr)
	}

	var conn net.Conn
	if !pa.hasPort && pa.path != "" && pa.path != "/" {
		conn, err = unixDialer.DialContext(ctx, "unix", pa.path)
	} else {
		proxyPort := "1080"
		if pa.hasPort {
			proxyPort = strconv.Itoa(pa.port)
		}
		conn, err = dialDirect(ctx, net.JoinHostPort(pa.host, proxyPort))
	}
	if err != nil {
		return nil, err
	}

	afterDone := make(chan struct{})
	stopCancel := context.AfterFunc(ctx, func() {
		defer close(afterDone)
		_ = conn.Close()
	})
	defer func() {
		if !stopCancel() {
			<-afterDone
		}
	}()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
		defer func() { _ = conn.SetDeadline(time.Time{}) }()
	}

	switch pa.scheme {
	case "socks5", "socks5h":
		if err := handshakeSOCKS5(ctx, conn, pa, targetHost, uint16(targetPort), fam); err != nil {
			_ = conn.Close()
			return nil, err
		}
		return conn, nil
	case "socks4", "socks4a":
		if err := handshakeSOCKS4(ctx, conn, pa, targetHost, uint16(targetPort), fam); err != nil {
			_ = conn.Close()
			return nil, err
		}
		return conn, nil
	default:
		_ = conn.Close()
		return nil, fmt.Errorf("unsupported SOCKS scheme %q", pa.scheme)
	}
}

func lookupIPForFamily(ctx context.Context, host string, fam AddressFamily) (netip.Addr, error) {
	ipNet := "ip"
	switch fam {
	case AddressFamilyIPv4:
		ipNet = "ip4"
	case AddressFamilyIPv6:
		ipNet = "ip6"
	}
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, ipNet, host)
	if err != nil {
		return netip.Addr{}, err
	}
	if len(addrs) == 0 {
		return netip.Addr{}, fmt.Errorf("no IP addresses resolved for %q", host)
	}
	return addrs[0].Unmap(), nil
}

func handshakeSOCKS5(
	ctx context.Context,
	conn net.Conn,
	pa ProxyAddress,
	targetHost string,
	targetPort uint16,
	fam AddressFamily,
) error {
	wantUserPass := pa.hasUser || pa.hasPassword
	var greet []byte
	if wantUserPass {
		greet = []byte{0x05, 0x02, 0x00, 0x02}
	} else {
		greet = []byte{0x05, 0x01, 0x00}
	}
	if _, err := conn.Write(greet); err != nil {
		return err
	}
	var methodReply [2]byte
	if _, err := io.ReadFull(conn, methodReply[:]); err != nil {
		return err
	}
	if methodReply[0] != 0x05 {
		return fmt.Errorf("unexpected SOCKS5 version %d", methodReply[0])
	}
	switch methodReply[1] {
	case 0x00:
	case 0x02:
		if !wantUserPass {
			return socksAuthRequiredError{}
		}
		if len(pa.user) > 255 || len(pa.password) > 255 {
			return errors.New("SOCKS5 username or password exceeds 255 bytes")
		}
		authBuf := make([]byte, 0, 3+len(pa.user)+len(pa.password))
		authBuf = append(authBuf, 0x01, byte(len(pa.user)))
		authBuf = append(authBuf, pa.user...)
		authBuf = append(authBuf, byte(len(pa.password)))
		authBuf = append(authBuf, pa.password...)
		if _, err := conn.Write(authBuf); err != nil {
			return err
		}
		var authReply [2]byte
		if _, err := io.ReadFull(conn, authReply[:]); err != nil {
			return err
		}
		if authReply[1] != 0x00 {
			dest, _ := credential.NewDestination(pa.scheme, pa.WireHostPort(), "")
			return &credential.RefusedError{
				Destination: dest,
				Phase:       credential.PhaseVerify,
				Reason:      "SOCKS5 username/password authentication rejected",
			}
		}
	default:
		if !wantUserPass && methodReply[1] == 0xFF {
			return socksAuthRequiredError{}
		}
		return fmt.Errorf("SOCKS5 proxy rejected authentication methods (0x%02x)", methodReply[1])
	}

	var reqBuf []byte
	cleanHost := targetHost
	if idx := strings.IndexByte(cleanHost, '%'); idx >= 0 {
		cleanHost = cleanHost[:idx]
	}
	parsedIP, ipErr := netip.ParseAddr(cleanHost)
	if ipErr != nil && pa.scheme == "socks5" {
		resolved, rErr := lookupIPForFamily(ctx, targetHost, fam)
		if rErr != nil {
			return rErr
		}
		parsedIP = resolved
		ipErr = nil
	}

	if ipErr == nil {
		unmapped := parsedIP.Unmap()
		if fam == AddressFamilyIPv4 && !unmapped.Is4() {
			return errors.New("IPv6 target address disallowed under IPv4 address family")
		}
		if fam == AddressFamilyIPv6 && !unmapped.Is6() {
			return errors.New("IPv4 target address disallowed under IPv6 address family")
		}
		if unmapped.Is4() {
			ip4 := unmapped.As4()
			reqBuf = append([]byte{0x05, 0x01, 0x00, 0x01}, ip4[:]...)
		} else {
			ip6 := unmapped.As16()
			reqBuf = append([]byte{0x05, 0x01, 0x00, 0x04}, ip6[:]...)
		}
	} else {
		if len(targetHost) > 255 {
			return errors.New("SOCKS5h target hostname exceeds 255 bytes")
		}
		reqBuf = make([]byte, 0, 5+len(targetHost)+2)
		reqBuf = append(reqBuf, 0x05, 0x01, 0x00, 0x03, byte(len(targetHost)))
		reqBuf = append(reqBuf, targetHost...)
	}

	var portBytes [2]byte
	binary.BigEndian.PutUint16(portBytes[:], targetPort)
	reqBuf = append(reqBuf, portBytes[:]...)
	if _, err := conn.Write(reqBuf); err != nil {
		return err
	}

	var replyHdr [4]byte
	if _, err := io.ReadFull(conn, replyHdr[:]); err != nil {
		return err
	}
	if replyHdr[0] != 0x05 {
		return fmt.Errorf("unexpected SOCKS5 reply version %d", replyHdr[0])
	}
	if replyHdr[1] != 0x00 {
		return fmt.Errorf("SOCKS5 connect failed with reply code 0x%02x", replyHdr[1])
	}
	var discardLen int
	switch replyHdr[3] {
	case 0x01:
		discardLen = 4 + 2
	case 0x04:
		discardLen = 16 + 2
	case 0x03:
		var domLen [1]byte
		if _, err := io.ReadFull(conn, domLen[:]); err != nil {
			return err
		}
		discardLen = int(domLen[0]) + 2
	default:
		return fmt.Errorf("unknown SOCKS5 bound address type 0x%02x", replyHdr[3])
	}
	discard := make([]byte, discardLen)
	_, err := io.ReadFull(conn, discard)
	return err
}

func handshakeSOCKS4(
	ctx context.Context,
	conn net.Conn,
	pa ProxyAddress,
	targetHost string,
	targetPort uint16,
	fam AddressFamily,
) error {
	if fam == AddressFamilyIPv6 {
		return errors.New("SOCKS4/SOCKS4a cannot dial IPv6 targets")
	}
	var ip4 [4]byte
	useDomain := false

	if parsed, err := netip.ParseAddr(targetHost); err == nil {
		unmapped := parsed.Unmap()
		if !unmapped.Is4() {
			return errors.New("SOCKS4/SOCKS4a cannot dial IPv6 literal target")
		}
		ip4 = unmapped.As4()
	} else if pa.scheme == "socks4" {
		resolved, rErr := lookupIPForFamily(ctx, targetHost, AddressFamilyIPv4)
		if rErr != nil {
			return rErr
		}
		ip4 = resolved.As4()
	} else {
		ip4 = [4]byte{0x00, 0x00, 0x00, 0x01}
		useDomain = true
	}

	reqBuf := make([]byte, 0, 9+len(pa.user)+len(targetHost)+1)
	reqBuf = append(reqBuf, 0x04, 0x01, byte(targetPort>>8), byte(targetPort))
	reqBuf = append(reqBuf, ip4[:]...)
	reqBuf = append(reqBuf, pa.user...)
	reqBuf = append(reqBuf, 0x00)
	if useDomain {
		reqBuf = append(reqBuf, targetHost...)
		reqBuf = append(reqBuf, 0x00)
	}
	if _, err := conn.Write(reqBuf); err != nil {
		return err
	}
	var reply [8]byte
	if _, err := io.ReadFull(conn, reply[:]); err != nil {
		return err
	}
	if (reply[0] != 0x00 && reply[0] != 0x04) || reply[1] != 0x5A {
		return fmt.Errorf("SOCKS4 connect rejected with code 0x%02x", reply[1])
	}
	return nil
}

func isHostExcludedByNoProxy(host, noProxy string) bool {
	if noProxy == "" || host == "" {
		return false
	}
	lowerHost := strings.ToLower(host)
	for entry := range strings.SplitSeq(noProxy, ",") {
		entry = strings.ToLower(strings.TrimSpace(entry))
		if entry == "" {
			continue
		}
		if entry == "*" {
			return true
		}
		if h, _, err := net.SplitHostPort(entry); err == nil {
			entry = h
		}
		entry = strings.TrimPrefix(entry, ".")
		if lowerHost == entry || strings.HasSuffix(lowerHost, "."+entry) {
			return true
		}
	}
	return false
}

// DiscoveryCacheEntry holds a caller-supplied cached discovery entity for
// optional HTTP `304 Not Modified` revalidation on discovery GET only.
type DiscoveryCacheEntry struct {
	ETag         string
	LastModified string
	ContentType  string
	Body         []byte
}

// HTTPStaticSelection describes a static HTTP repository endpoint selected
// during discovery when smart framing is absent or static mode is forced.
type HTTPStaticSelection struct {
	BaseURL              string
	DiscoveryRedirected  bool
	ResolvedAddress      Address
	Service              Service
	Request              ServiceRequest
	Settings             HTTPClientSettings
	FollowRedirects      RedirectMode
	DiscoveryInfoRefs    []byte
	HasDiscoveryInfoRefs bool
	Client               *http.Client
	Bounds               CarrierBounds
}

// HTTPStaticFallbackHandler opens a static HTTP conversation when smart HTTP
// discovery falls back or static mode is forced.
type HTTPStaticFallbackHandler interface {
	OpenStatic(ctx context.Context, sel HTTPStaticSelection) (Conversation, error)
}

// HTTPStaticFallbackHandlerFunc adapts a plain function to [HTTPStaticFallbackHandler].
type HTTPStaticFallbackHandlerFunc func(ctx context.Context, sel HTTPStaticSelection) (Conversation, error)

// OpenStatic invokes f(ctx, sel), returning [*StaticFallbackError] when f is nil.
func (f HTTPStaticFallbackHandlerFunc) OpenStatic(ctx context.Context, sel HTTPStaticSelection) (Conversation, error) {
	if ctx == nil {
		panic("transport: nil context.Context in HTTPStaticFallbackHandlerFunc.OpenStatic is misuse")
	}
	if f == nil {
		return nil, &StaticFallbackError{Selection: sel}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, sel)
}

// HTTPCarrierOptions configures protocol-level Smart/Static HTTP carrier
// behavior for [NewHTTPCarrier] and [NewHTTPCarrierFromSettings].
type HTTPCarrierOptions struct {
	StaticMode       HTTPStaticMode
	FollowRedirects  RedirectMode
	CompressRequests bool
	DiscoveryCache   *DiscoveryCacheEntry
	StaticFallback   HTTPStaticFallbackHandler
}

// DefaultHTTPCarrierOptions returns [HTTPCarrierOptions] with `StaticMode` set
// to [HTTPStaticFallback] and `FollowRedirects` set to [RedirectInitial].
func DefaultHTTPCarrierOptions() HTTPCarrierOptions {
	return HTTPCarrierOptions{
		StaticMode:      HTTPStaticFallback,
		FollowRedirects: RedirectInitial,
	}
}

// HTTPCarrier implements [Carrier] over an [*http.Client] with hop-by-hop
// redirect consent and suffix verification, bounded gzip request/response
// framing, 401/407 credential selection, 429 Retry-After handling, and smart
// discovery prelude parsing.
type HTTPCarrier struct {
	client       *http.Client
	customClient bool
	settings     HTTPClientSettings
	opts         HTTPCarrierOptions
}

// NewHTTPCarrier constructs an [*HTTPCarrier] using the caller's [*http.Client]
// (defaulting to an isolated proxy-free [*http.Client] when client or
// client.Transport is nil) without taking ownership of or mutating client.
func NewHTTPCarrier(client *http.Client, opts HTTPCarrierOptions) *HTTPCarrier {
	cp, _ := CloneSingleHopHTTPClient(client, 0)
	return &HTTPCarrier{
		client:       cp,
		customClient: true,
		settings:     DefaultHTTPClientSettings(),
		opts:         opts,
	}
}

// NewHTTPCarrierFromSettings validates settings, builds an [*http.Client] via
// [BuildHTTPClient], and constructs an [*HTTPCarrier] carrying settings's
// request-level policies without mutating caller-supplied scalar fields.
func NewHTTPCarrierFromSettings(settings HTTPClientSettings, opts HTTPCarrierOptions) (*HTTPCarrier, error) {
	cl, err := BuildHTTPClient(settings)
	if err != nil {
		return nil, err
	}
	return &HTTPCarrier{
		client:   cl,
		settings: settings,
		opts:     opts,
	}, nil
}

func cloneClientNoAutoRedirect(in *http.Client) *http.Client {
	cp, _ := CloneSingleHopHTTPClient(in, 0)
	return cp
}

func formatHTTPInternalBaseURL(addr Address) string {
	return FormatHTTPInternalBaseURL(addr)
}

func attachUserinfoToWireURL(wireURL, user, pass string, hasPass bool) string {
	return AttachUserinfoToWireURL(wireURL, user, pass, hasPass)
}

func buildDiscoveryURLAndSuffix(baseURL string, service Service, forceStatic bool) (fullURL, suffix string) {
	if forceStatic {
		suffix = "/info/refs"
		return baseURL + suffix, suffix
	}
	if strings.IndexByte(baseURL, '?') >= 0 {
		suffix = "/info/refs&service=" + string(service)
	} else {
		suffix = "/info/refs?service=" + string(service)
	}
	return baseURL + suffix, suffix
}

type proxyClientLease struct {
	client           *http.Client
	ownedTrans       *http.Transport
	hasProxy         bool
	proxyAddr        ProxyAddress
	proxyDest        credential.Destination
	proxyDestErr     error
	proxyCredSources []credential.Source
	proxyAns         *credential.Answer
	proxyState       []string
	proxyAuthHeader  string
	proactiveChecked bool
	presented        bool
}

func (l *proxyClientLease) closeOwned() {
	if l != nil && l.ownedTrans != nil {
		l.ownedTrans.CloseIdleConnections()
		l.ownedTrans = nil
	}
}

// Open performs HTTP discovery (smart or static) and returns a stateless
// [Conversation] whose [Conversation.Round] executes bounded `POST` rounds
// against the resolved repository base URL.
func (c *HTTPCarrier) Open(ctx context.Context, req ServiceRequest) (Conversation, error) {
	if ctx == nil {
		panic("transport: nil context.Context in HTTPCarrier.Open is misuse")
	}
	addr := req.Address
	carrierName := cmp.Or(addr.Scheme(), "http")
	if err := preflightDirectCarrierRequest(req, carrierName, ConversationStateless, true); err != nil {
		return nil, err
	}
	if addr.Kind() != AddressHTTP && addr.Kind() != AddressHTTPS {
		return nil, NewCarrierFailureError("http", ConversationStateless, "open", addr.Raw(), "address is not an http or https URL", nil)
	}
	if !c.opts.StaticMode.Valid() || !c.opts.FollowRedirects.Valid() {
		return nil, NewCarrierFailureError(carrierName, ConversationStateless, "open", addr.Raw(), "invalid HTTPCarrierOptions mode", nil)
	}

	// For upload-archive over Smart HTTP: discover git-upload-pack with v2 offer.
	discService := req.Service
	discOffered := req.OfferedVersion
	isArchive := req.Service == ServiceUploadArchive
	if isArchive {
		if c.opts.StaticMode == HTTPStaticForced {
			return nil, NewCarrierFailureError(carrierName, ConversationStateless, "discovery", addr.Raw(), "upload-archive is not supported over static HTTP", nil)
		}
		discService = ServiceUploadPack
		discOffered = ProtocolV2
	}

	protoHdr, pErr := FormatGitProtocolEnv(discOffered, discService, req.ExtraParameters)
	if pErr != nil {
		return nil, NewCarrierFailureError(carrierName, ConversationStateless, "open", addr.Raw(), pErr.Error(), pErr)
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := enforceInitialPoliciesIfUnchecked(ctx, req, carrierName, addr.Scheme()); err != nil {
		return nil, err
	}

	lease, err := c.prepareCarrierClient(ctx, req)
	if err != nil {
		return nil, err
	}
	cleanupLease := true
	defer func() {
		if cleanupLease {
			lease.closeOwned()
		}
	}()

	internalBase := formatHTTPInternalBaseURL(addr)
	forceStatic := c.opts.StaticMode == HTTPStaticForced
	discURL, discSuffix := buildDiscoveryURLAndSuffix(internalBase, discService, forceStatic)

	allowRedir := c.opts.FollowRedirects == RedirectInitial || c.opts.FollowRedirects == RedirectAlways
	discResp, err := c.doExchange(ctx, lease, req, httpExchangeSpec{
		method:       http.MethodGet,
		targetURL:    discURL,
		phase:        "discovery",
		gitProtocol:  protoHdr,
		allowRedir:   allowRedir,
		cacheEntry:   c.opts.DiscoveryCache,
		compressBody: false,
	})
	if err != nil {
		return nil, err
	}
	defer func() { _ = discResp.body.Close() }()

	// Verify discovery redirect preserved the exact suffix and derive newBase.
	if !strings.HasSuffix(discResp.finalWireURL, discSuffix) {
		return nil, NewCarrierFailureError(carrierName, ConversationStateless, "redirect", discResp.finalWireURL, fmt.Sprintf("redirected discovery URL does not preserve required suffix %q", discSuffix), nil)
	}
	resolvedWireBase := strings.TrimSuffix(discResp.finalWireURL, discSuffix)
	if resolvedWireBase == "" {
		return nil, NewCarrierFailureError(carrierName, ConversationStateless, "redirect", discResp.finalWireURL, "empty repository base URL after stripping discovery suffix", nil)
	}
	resolvedInternalBase := attachUserinfoToWireURL(resolvedWireBase, discResp.finalUser, discResp.finalEmbPass, discResp.finalHasEmbPass)
	resolvedAddr, _ := ParseAddress(resolvedInternalBase)

	discBodyBytes, err := io.ReadAll(discResp.body)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, ErrCarrierFailure) {
			return nil, err
		}
		return nil, NewCarrierFailureError(carrierName, ConversationStateless, "discovery", discResp.finalWireURL, "failed reading HTTP discovery body", err)
	}

	if forceStatic {
		conv, sErr := c.finishStaticSelection(ctx, HTTPStaticSelection{
			BaseURL:              resolvedWireBase,
			DiscoveryRedirected:  discResp.redirects > 0,
			ResolvedAddress:      resolvedAddr,
			Service:              req.Service,
			Request:              req,
			Settings:             c.settings,
			FollowRedirects:      c.opts.FollowRedirects,
			DiscoveryInfoRefs:    discBodyBytes,
			HasDiscoveryInfoRefs: true,
			Client:               lease.client,
			Bounds:               req.Bounds,
		})
		if sErr == nil {
			cleanupLease = false
		}
		return conv, sErr
	}

	mediaType, _, _ := mime.ParseMediaType(discResp.contentType)
	wantAdvType := "application/x-git-" + discService.ShortName() + "-advertisement"
	if mediaType != wantAdvType {
		if isArchive {
			return nil, NewCarrierFailureError(carrierName, ConversationStateless, "discovery", discResp.finalWireURL, "can't connect to subservice git-upload-archive over static HTTP", nil)
		}
		if c.opts.StaticMode == HTTPStaticFallback {
			conv, sErr := c.finishStaticSelection(ctx, HTTPStaticSelection{
				BaseURL:              resolvedWireBase,
				DiscoveryRedirected:  discResp.redirects > 0,
				ResolvedAddress:      resolvedAddr,
				Service:              req.Service,
				Request:              req,
				Settings:             c.settings,
				FollowRedirects:      c.opts.FollowRedirects,
				DiscoveryInfoRefs:    discBodyBytes,
				HasDiscoveryInfoRefs: true,
				Client:               lease.client,
				Bounds:               req.Bounds,
			})
			if sErr == nil {
				cleanupLease = false
			}
			return conv, sErr
		}
		return nil, NewCarrierFailureError(carrierName, ConversationStateless, "discovery", discResp.finalWireURL, fmt.Sprintf("unexpected discovery Content-Type %q (want %q)", discResp.contentType, wantAdvType), nil)
	}

	// Matching smart media type commits to smart framing: invalid prelude is
	// CarrierFailure, NEVER static fallback!
	advPayload, discoveredVer, err := stripSmartHTTPDiscoveryPrelude(ctx, discBodyBytes, discService, carrierName, discResp.finalWireURL)
	if err != nil {
		return nil, err
	}

	if isArchive {
		if discoveredVer != ProtocolV2 {
			return nil, NewCarrierFailureError(carrierName, ConversationStateless, "discovery", discResp.finalWireURL, "smart HTTP upload-archive requires protocol version 2 discovery", nil)
		}
		// Omit upload-pack discovery advertisement from the archive conversation!
		advPayload = nil
		protoHdr = "version=2"
		if extraStr, exErr := FormatGitProtocolEnv(ProtocolV0, ServiceUploadArchive, req.ExtraParameters); exErr == nil && extraStr != "" {
			protoHdr = "version=2:" + extraStr
		}
	} else {
		protoHdr, _ = FormatGitProtocolEnv(req.OfferedVersion, req.Service, req.ExtraParameters)
	}

	cleanupLease = false
	return &httpStatelessConversation{
		carrier:      c,
		lease:        lease,
		baseReq:      req,
		internalBase: resolvedInternalBase,
		wireBase:     resolvedWireBase,
		service:      req.Service,
		gitProtocol:  protoHdr,
		meta: CarrierMetadata{
			Carrier:              carrierName,
			Destination:          urlpolicy.RedactURL(resolvedWireBase),
			Kind:                 ConversationStateless,
			Service:              req.Service,
			DiscoveredVersion:    discoveredVer,
			HasDiscoveredVersion: true,
		},
		adv: bytes.NewReader(advPayload),
	}, nil
}

func (c *HTTPCarrier) finishStaticSelection(ctx context.Context, sel HTTPStaticSelection) (Conversation, error) {
	if c.opts.StaticFallback != nil {
		if fn, ok := c.opts.StaticFallback.(HTTPStaticFallbackHandlerFunc); !ok || fn != nil {
			return c.opts.StaticFallback.OpenStatic(ctx, sel)
		}
	}
	return nil, &StaticFallbackError{Selection: sel}
}

func (c *HTTPCarrier) currentTime() time.Time {
	if c.settings.Clock != nil {
		if fn, ok := c.settings.Clock.(object.ClockFunc); !ok || fn != nil {
			if t := c.settings.Clock.Now(); !t.IsZero() {
				return t.UTC()
			}
		}
	}
	return time.Now().UTC()
}

func stripSmartHTTPDiscoveryPrelude(
	ctx context.Context,
	body []byte,
	service Service,
	carrierName string,
	rawDest string,
) (stripped []byte, discovered ProtocolVersion, err error) {
	rd := pktline.NewReader(bytes.NewReader(body))
	firstPkt, pErr := rd.PeekPacket(ctx)
	if pErr != nil {
		return nil, ProtocolV0, NewCarrierFailureError(carrierName, ConversationStateless, "prelude", rawDest, "invalid smart HTTP discovery packet framing", pErr)
	}
	if firstPkt.Kind == pktline.KindData {
		txt, _ := firstPkt.Text()
		// v2 upload-pack discovery accepts `version 2` directly!
		if service == ServiceUploadPack && txt == "version 2" {
			return body, ProtocolV2, nil
		}
		wantPrelude := "# service=" + string(service)
		if txt == wantPrelude {
			// Consume `# service=...` + optional ignored metadata packets until flush.
			if _, err := rd.ReadPacket(ctx); err != nil {
				return nil, ProtocolV0, NewCarrierFailureError(carrierName, ConversationStateless, "prelude", rawDest, "failed reading smart HTTP prelude", err)
			}
			for {
				pkt, mErr := rd.ReadPacket(ctx)
				if mErr != nil {
					return nil, ProtocolV0, NewCarrierFailureError(carrierName, ConversationStateless, "prelude", rawDest, "missing flush after smart HTTP service prelude", mErr)
				}
				if pkt.Kind == pktline.KindFlush {
					break
				}
				if pkt.Kind != pktline.KindData {
					return nil, ProtocolV0, NewCarrierFailureError(carrierName, ConversationStateless, "prelude", rawDest, fmt.Sprintf("unexpected %s control packet inside smart HTTP prelude", pkt.Kind), nil)
				}
			}
			rem := slices.Clone(body[rd.TotalBytes():])
			// Inspect first post-prelude packet to record discovered version metadata.
			postRd := pktline.NewReader(bytes.NewReader(rem))
			if nextPkt, nErr := postRd.PeekPacket(ctx); nErr == nil && nextPkt.Kind == pktline.KindData {
				if nextTxt, _ := nextPkt.Text(); strings.IndexByte(nextTxt, 0) < 0 {
					switch nextTxt {
					case "version 1":
						return rem, ProtocolV1, nil
					case "version 2":
						if service == ServiceUploadPack {
							return rem, ProtocolV2, nil
						}
					}
				}
			}
			return rem, ProtocolV0, nil
		}
	}
	return nil, ProtocolV0, NewCarrierFailureError(carrierName, ConversationStateless, "prelude", rawDest, "missing or mismatched smart HTTP '# service=...' prelude", nil)
}

func proxyAuthChallengeFilter(challenges []string, method HTTPProxyAuthMethod) []string {
	if method == ProxyAuthAny {
		return challenges
	}
	wantScheme := strings.ToLower(method.String())
	if len(challenges) == 0 {
		switch method {
		case ProxyAuthBasic:
			return []string{"Basic"}
		case ProxyAuthDigest:
			return []string{"Digest"}
		case ProxyAuthNegotiate:
			return []string{"Negotiate"}
		case ProxyAuthNTLM:
			return []string{"NTLM"}
		}
		return nil
	}
	var filtered []string
	for _, ch := range challenges {
		trimmed := strings.TrimSpace(ch)
		scheme := trimmed
		if sp := strings.IndexAny(trimmed, " \t"); sp >= 0 {
			scheme = trimmed[:sp]
		}
		if strings.ToLower(scheme) == wantScheme {
			filtered = append(filtered, ch)
		}
	}
	return filtered
}

func (c *HTTPCarrier) gssapiDelegationValue() string {
	if c.settings.GSSAPIDelegation == GSSAPIDelegationDefault {
		return ""
	}
	return c.settings.GSSAPIDelegation.String()
}

func (c *HTTPCarrier) prepareCarrierClient(_ context.Context, req ServiceRequest) (*proxyClientLease, error) {
	lease := &proxyClientLease{
		client:           c.client,
		proxyCredSources: WrapCredentialRetrySources(req.Credentials),
	}

	if req.AddressFamily != AddressFamilyAll && req.AddressFamily != c.settings.AddressFamily {
		if c.customClient {
			// Wrap caller-supplied client transport to honor per-request AddressFamily without mutating caller's client or reusing wrong-family pooled connections.
			var baseTr *http.Transport
			if c.client.Transport == nil {
				baseTr = NewIsolatedHTTPTransport()
			} else if tr, ok := c.client.Transport.(*http.Transport); ok {
				baseTr = tr.Clone()
			}
			if baseTr != nil {
				famNet := req.AddressFamily.TCPNetwork()
				origDial := baseTr.DialContext
				var d net.Dialer
				baseTr.DialContext = func(dCtx context.Context, _, addr string) (net.Conn, error) {
					if origDial != nil {
						return origDial(dCtx, famNet, addr)
					}
					return d.DialContext(dCtx, famNet, addr)
				}
				cp := cloneClientNoAutoRedirect(c.client)
				cp.Transport = baseTr
				lease.client = cp
				lease.ownedTrans = baseTr
			}
		} else {
			famSettings := c.settings
			famSettings.AddressFamily = req.AddressFamily
			famClient, err := BuildHTTPClient(famSettings)
			if err != nil {
				return nil, err
			}
			lease.client = famClient
			if tr, ok := famClient.Transport.(*http.Transport); ok {
				lease.ownedTrans = tr
			}
		}
	}

	if c.settings.ProxyAddress == "" {
		return lease, nil
	}
	pa, err := ParseProxyAddress(c.settings.ProxyAddress)
	if err != nil {
		lease.closeOwned()
		return nil, err
	}
	lease.hasProxy = true
	lease.proxyAddr = pa
	dest, dErr := credential.NewDestination(pa.Scheme(), pa.WireHostPort(), "")
	if dErr == nil {
		lease.proxyDest = dest
	} else {
		lease.proxyDestErr = dErr
	}
	return lease, nil
}

func (c *HTTPCarrier) ensureProactiveProxyAuth(
	ctx context.Context,
	lease *proxyClientLease,
	req ServiceRequest,
	carrierName string,
) error {
	if lease == nil || !lease.hasProxy || lease.proactiveChecked {
		return nil
	}
	lease.proactiveChecked = true
	pa := lease.proxyAddr
	if pa.HasPassword() {
		lease.presented = true
		return nil
	}
	if !pa.HasUser() || len(lease.proxyCredSources) == 0 {
		return nil
	}
	if lease.proxyDestErr != nil {
		return NewCarrierFailureError(carrierName, ConversationStateless, "proxy-auth", pa.Redacted(), lease.proxyDestErr.Error(), lease.proxyDestErr)
	}
	allowClear := lease.proxyDest.IsEncrypted() || c.settings.AllowCleartextCreds
	if err := lease.proxyDest.CheckCleartext(allowClear); err != nil {
		return NewCarrierFailureError(carrierName, ConversationStateless, "proxy-auth", pa.Redacted(), err.Error(), err)
	}
	ans, found, cErr := credential.Select(ctx, credential.Request{
		Destination:      lease.proxyDest,
		Username:         pa.User(),
		WWWAuth:          proxyAuthChallengeFilter(nil, c.settings.ProxyAuthMethod),
		GSSAPIDelegation: c.gssapiDelegationValue(),
		Now:              c.currentTime(),
	}, false, lease.proxyCredSources...)
	if cErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return NewCarrierFailureError(carrierName, ConversationStateless, "proxy-auth", pa.Redacted(), "failed obtaining proxy credential", cErr)
	}
	if !found {
		return nil
	}
	return c.applyProxyCredentialToLease(lease, ans, allowClear, req.AddressFamily, carrierName)
}

func (c *HTTPCarrier) applyProxyCredentialToLease(
	lease *proxyClientLease,
	ans *credential.Answer,
	allowClear bool,
	reqFam AddressFamily,
	carrierName string,
) error {
	cred := ans.Credential()
	redactedProxy := lease.proxyAddr.Redacted()
	if err := cred.CheckSendScope(lease.proxyDest, allowClear); err != nil {
		return NewCarrierFailureError(carrierName, ConversationStateless, "proxy-auth", redactedProxy, err.Error(), err)
	}
	updatedSettings := c.settings
	if reqFam != AddressFamilyAll {
		updatedSettings.AddressFamily = reqFam
	}
	var extraProxyAuthHdr string
	if strings.HasPrefix(lease.proxyAddr.Scheme(), "socks") {
		proxyU := &url.URL{
			Scheme: lease.proxyAddr.Scheme(),
			Host:   lease.proxyAddr.WireHostPort(),
			Path:   lease.proxyAddr.Path(),
			User:   url.UserPassword(cmp.Or(cred.Username(), lease.proxyAddr.User()), cred.Password()),
		}
		updatedSettings.ProxyAddress = proxyU.String()
	} else {
		hdr, hErr := cred.AuthorizationHeader(lease.proxyDest, allowClear)
		if hErr != nil {
			return NewCarrierFailureError(carrierName, ConversationStateless, "proxy-auth", redactedProxy, hErr.Error(), hErr)
		}
		extraProxyAuthHdr = hdr
		proxyU := &url.URL{
			Scheme: lease.proxyAddr.Scheme(),
			Host:   lease.proxyAddr.WireHostPort(),
			Path:   lease.proxyAddr.Path(),
		}
		updatedSettings.ProxyAddress = proxyU.String()
	}
	newClient, err := buildHTTPClientWithProxyAuthHeader(updatedSettings, extraProxyAuthHdr)
	if err != nil {
		return err
	}
	lease.closeOwned()
	lease.client = newClient
	if tr, ok := newClient.Transport.(*http.Transport); ok {
		lease.ownedTrans = tr
	}
	lease.proxyAns = ans
	lease.proxyState = cred.StateHeaders()
	lease.proxyAuthHeader = extraProxyAuthHdr
	lease.presented = true
	return nil
}

type httpExchangeSpec struct {
	method       string
	targetURL    string
	phase        string
	contentType  string
	acceptType   string
	gitProtocol  string
	bodyStream   io.Reader
	compressBody bool
	allowRedir   bool
	cacheEntry   *DiscoveryCacheEntry
}

type httpExchangeResult struct {
	finalWireURL    string
	finalUser       string
	finalEmbPass    string
	finalHasEmbPass bool
	redirects       int
	status          int
	contentType     string
	body            io.ReadCloser
}

func (c *HTTPCarrier) doExchange(
	ctx context.Context,
	lease *proxyClientLease,
	svcReq ServiceRequest,
	spec httpExchangeSpec,
) (httpExchangeResult, error) {
	carrierName := cmp.Or(svcReq.Address.Scheme(), "http")

	if svcReq.Bounds.IdleTimeout <= 0 {
		cerr := NewCarrierFailureError(carrierName, ConversationStateless, spec.phase, spec.targetURL, "HTTP carrier IdleTimeout permits no waiting", nil)
		cerr.Bound = CarrierLimitIdle
		cerr.IdleBound = svcReq.Bounds.IdleTimeout
		return httpExchangeResult{}, cerr
	}

	// Prepare request body: stream replayable io.ReadSeeker bodies directly when
	// uncompressed, and buffer only gzip-compressed streams BEFORE compression so
	// MaxRequestBytes bounds uncompressed input first.
	replayable := spec.bodyStream == nil
	var wirePayload []byte
	var seekerCtrl *seekerAttemptController
	var seekerLen int64
	if spec.bodyStream != nil {
		if spec.compressBody {
			rawPayload, err := readBoundedClientRequestStream(ctx, spec.bodyStream, svcReq.Bounds.MaxRequestBytes, svcReq.Bounds.IdleTimeout, carrierName, spec.phase, spec.targetURL)
			if err != nil {
				return httpExchangeResult{}, err
			}
			replayable = true
			spec.bodyStream = nil
			var gzBuf bytes.Buffer
			gz := gzip.NewWriter(&gzBuf)
			if _, err := gz.Write(rawPayload); err != nil {
				return httpExchangeResult{}, NewCarrierFailureError(carrierName, ConversationStateless, spec.phase, spec.targetURL, "gzip request compression failed", err)
			}
			if err := gz.Close(); err != nil {
				return httpExchangeResult{}, NewCarrierFailureError(carrierName, ConversationStateless, spec.phase, spec.targetURL, "gzip request close failed", err)
			}
			wirePayload = gzBuf.Bytes()
			if int64(len(wirePayload)) > svcReq.Bounds.MaxRequestBytes {
				cerr := NewCarrierFailureError(carrierName, ConversationStateless, spec.phase, spec.targetURL, "HTTP request body exceeds MaxRequestBytes", nil)
				cerr.Bound = CarrierLimitRequestBytes
				cerr.Limit = svcReq.Bounds.MaxRequestBytes
				cerr.Observed = int64(len(wirePayload))
				return httpExchangeResult{}, cerr
			}
		} else if rs, isSeeker := spec.bodyStream.(io.ReadSeeker); isSeeker {
			if startOff, sErr := rs.Seek(0, io.SeekCurrent); sErr == nil {
				if endOff, eErr := rs.Seek(0, io.SeekEnd); eErr == nil {
					if _, rErr := rs.Seek(startOff, io.SeekStart); rErr != nil {
						return httpExchangeResult{}, NewCarrierFailureError(carrierName, ConversationStateless, spec.phase, spec.targetURL, "failed rewinding HTTP request stream", rErr)
					}
					if endOff < startOff {
						endOff = startOff
					}
					seekerLen = endOff - startOff
					if seekerLen > svcReq.Bounds.MaxRequestBytes {
						cerr := NewCarrierFailureError(carrierName, ConversationStateless, spec.phase, spec.targetURL, "HTTP request body exceeds MaxRequestBytes", nil)
						cerr.Bound = CarrierLimitRequestBytes
						cerr.Limit = svcReq.Bounds.MaxRequestBytes
						cerr.Observed = seekerLen
						return httpExchangeResult{}, cerr
					}
					seekerCtrl = &seekerAttemptController{
						rs:       rs,
						startOff: startOff,
					}
					replayable = true
				} else {
					_, _ = rs.Seek(startOff, io.SeekStart)
				}
			}
		}
	}

	curDest, urlUsername, embPass, hasEmbPass, wireURL, pErr := credential.ParseURL(spec.targetURL)
	if pErr != nil {
		wireURL = urlpolicy.RedactURL(spec.targetURL)
	}
	checkReq := urlpolicy.URLCheckRequest{
		Target: wireURL,
		Origin: svcReq.Origin,
	}

	// Proactive or embedded-URL authentication on initial destination.
	var activeAuthHeader string
	var activeAnswer *credential.Answer
	var activeEmbCred credential.Credential
	var credState []string
	var outcomeErrs []error
	presentedCred := false
	originCredSources := WrapCredentialRetrySources(svcReq.Credentials)

	initOriginAuth := func() error {
		if curDest.IsZero() {
			return nil
		}
		allowClear := curDest.IsEncrypted() || c.settings.AllowCleartextCreds
		if hasEmbPass && (urlUsername != "" || embPass != "") {
			embCred, eErr := credential.NewBasic(curDest.WithoutHTTPPath(false), urlUsername, embPass, credential.BasicOptions{})
			if eErr != nil {
				return NewCarrierFailureError(carrierName, ConversationStateless, "auth", wireURL, eErr.Error(), eErr)
			}
			hdr, hErr := embCred.AuthorizationHeader(curDest, allowClear)
			if hErr != nil {
				return NewCarrierFailureError(carrierName, ConversationStateless, "auth", wireURL, hErr.Error(), hErr)
			}
			activeEmbCred = embCred
			activeAuthHeader = hdr
			presentedCred = true
			return nil
		}
		if !c.settings.EmptyAuth && c.settings.ProactiveAuth != ProactiveAuthNone && len(originCredSources) > 0 {
			reqDest := curDest.WithoutHTTPPath(c.settings.UseHTTPPath)
			cReq := credential.Request{
				Destination:      reqDest,
				Username:         urlUsername,
				GSSAPIDelegation: c.gssapiDelegationValue(),
				UseHTTPPath:      c.settings.UseHTTPPath,
				Now:              c.currentTime(),
			}
			if c.settings.ProactiveAuth == ProactiveAuthBasic {
				cReq.WWWAuth = []string{"Basic"}
			}
			ans, found, sErr := credential.Select(ctx, cReq, false, originCredSources...)
			if sErr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return NewCarrierFailureError(carrierName, ConversationStateless, "auth", wireURL, "proactive credential selection failed", sErr)
			}
			if found {
				hdr, hErr := ans.Credential().AuthorizationHeader(curDest, allowClear)
				if hErr != nil {
					return NewCarrierFailureError(carrierName, ConversationStateless, "auth", wireURL, hErr.Error(), hErr)
				}
				activeAuthHeader = hdr
				activeAnswer = ans
				credState = ans.Credential().StateHeaders()
				presentedCred = true
			}
		}
		return nil
	}
	if err := initOriginAuth(); err != nil {
		return httpExchangeResult{}, err
	}

	approveProxyIfUsed := func() {
		if lease != nil && lease.proxyAns != nil {
			if pErr := lease.proxyAns.ApproveOnce(ctx, false, c.currentTime()); pErr != nil {
				outcomeErrs = append(outcomeErrs, pErr)
			}
			lease.proxyAns = nil
		}
	}

	redirects := 0
	retries429 := 0
	authAttempts := 0
	proxyAuthAttempts := 0
	const maxAuthAttempts = 4

	reqBaseCtx := ctx
	if svcReq.AddressFamily != AddressFamilyAll {
		reqBaseCtx = context.WithValue(ctx, requestAddressFamilyKey{}, svcReq.AddressFamily)
	}

	handleProxyAuthChallenge := func(rawChallenges []string, httpStatus int, fallbackCause error) (bool, error) {
		proxyChallenges := proxyAuthChallengeFilter(rawChallenges, c.settings.ProxyAuthMethod)
		now := c.currentTime()
		if lease != nil && lease.proxyAns != nil && !lease.proxyAns.Credential().Continue() {
			if rErr := lease.proxyAns.Reject(ctx, false, now); rErr != nil {
				outcomeErrs = append(outcomeErrs, rErr)
			}
			lease.proxyAns = nil
			lease.proxyState = nil
		}
		if lease != nil && lease.hasProxy && !lease.proxyDest.IsZero() && len(lease.proxyCredSources) > 0 && replayable && proxyAuthAttempts < maxAuthAttempts {
			allowClear := lease.proxyDest.IsEncrypted() || c.settings.AllowCleartextCreds
			if cErr := lease.proxyDest.CheckCleartext(allowClear); cErr != nil {
				cerr := NewCarrierFailureError(carrierName, ConversationStateless, "proxy-auth", wireURL, cErr.Error(), errors.Join(append([]error{cErr}, outcomeErrs...)...))
				if httpStatus > 0 {
					cerr.HTTPStatus = httpStatus
				}
				return false, cerr
			}
			ans, found, sErr := credential.Select(ctx, credential.Request{
				Destination:      lease.proxyDest,
				Username:         lease.proxyAddr.User(),
				WWWAuth:          proxyChallenges,
				State:            lease.proxyState,
				GSSAPIDelegation: c.gssapiDelegationValue(),
				Now:              now,
			}, false, lease.proxyCredSources...)
			if sErr != nil {
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				cerr := NewCarrierFailureError(carrierName, ConversationStateless, "proxy-auth", wireURL, "proxy credential selection failed", errors.Join(append([]error{sErr}, outcomeErrs...)...))
				if httpStatus > 0 {
					cerr.HTTPStatus = httpStatus
				}
				return false, cerr
			}
			if found {
				if aErr := c.applyProxyCredentialToLease(lease, ans, allowClear, svcReq.AddressFamily, carrierName); aErr != nil {
					if len(outcomeErrs) > 0 {
						return false, NewCarrierFailureError(carrierName, ConversationStateless, "proxy-auth", lease.proxyAddr.Redacted(), aErr.Error(), errors.Join(append([]error{aErr}, outcomeErrs...)...))
					}
					return false, aErr
				}
				proxyAuthAttempts++
				return true, nil
			}
		}
		if lease != nil && lease.proxyAns != nil {
			if rErr := lease.proxyAns.Reject(ctx, false, now); rErr != nil {
				outcomeErrs = append(outcomeErrs, rErr)
			}
			lease.proxyAns = nil
			lease.proxyState = nil
		}
		authCause := fallbackCause
		if authCause == nil {
			if lease != nil && lease.presented {
				authCause = &credential.RefusedError{
					Destination: lease.proxyDest,
					Phase:       credential.PhaseVerify,
					StatusCode:  httpStatus,
					Reason:      "proxy authentication refused",
				}
			} else if lease != nil {
				authCause = &credential.NoCredentialError{
					Destination: lease.proxyDest,
					Phase:       credential.PhaseGet,
					Reason:      "proxy authentication required",
				}
			}
		}
		cerr := NewCarrierFailureError(carrierName, ConversationStateless, "proxy-auth", wireURL, "proxy authentication failed", errors.Join(append([]error{authCause}, outcomeErrs...)...))
		if httpStatus > 0 {
			cerr.HTTPStatus = httpStatus
		}
		return false, cerr
	}

	for {
		if err := ctx.Err(); err != nil {
			return httpExchangeResult{}, err
		}

		bypassedProxy := lease == nil || !lease.hasProxy || isHostExcludedByNoProxy(curDest.Hostname(), c.settings.NoProxy)
		if !bypassedProxy {
			if err := c.ensureProactiveProxyAuth(ctx, lease, svcReq, carrierName); err != nil {
				return httpExchangeResult{}, err
			}
		}

		var reqBody io.Reader
		var contentLen int64 = -1
		postBuf := c.settings.PostBuffer
		if spec.method == http.MethodPost {
			if seekerCtrl != nil {
				fixedLen := int64(-1)
				if seekerLen <= postBuf {
					fixedLen = seekerLen
					contentLen = seekerLen
				}
				if seekerLen > 0 {
					ar, sErr := seekerCtrl.openAttempt(fixedLen, svcReq.Bounds.MaxRequestBytes, carrierName, spec.phase, wireURL)
					if sErr != nil {
						return httpExchangeResult{}, sErr
					}
					reqBody = ar
				}
			} else if replayable {
				if int64(len(wirePayload)) <= postBuf {
					reqBody = bytes.NewReader(wirePayload)
					contentLen = int64(len(wirePayload))
				} else {
					// Larger than PostBuffer: send with chunked transfer framing.
					reqBody = io.NopCloser(bytes.NewReader(wirePayload))
					contentLen = -1
				}
			} else {
				reqBody = &boundedClientRequestReader{
					r:       spec.bodyStream,
					max:     svcReq.Bounds.MaxRequestBytes,
					carrier: carrierName,
					phase:   spec.phase,
					dest:    wireURL,
				}
				contentLen = -1
			}
		}

		attemptCtx, cancelAttempt := context.WithCancelCause(reqBaseCtx)
		httpReq, err := http.NewRequestWithContext(attemptCtx, spec.method, wireURL, reqBody)
		if err != nil {
			if seekerCtrl != nil {
				seekerCtrl.abortActive()
			}
			cancelAttempt(nil)
			return httpExchangeResult{}, NewCarrierFailureError(carrierName, ConversationStateless, spec.phase, wireURL, "failed constructing HTTP request", err)
		}
		if spec.method == http.MethodPost {
			httpReq.ContentLength = contentLen
			if contentLen == 0 {
				httpReq.Body = http.NoBody
			}
		}
		httpReq.Header.Set("User-Agent", cmp.Or(c.settings.UserAgent, DefaultHTTPUserAgent))
		if spec.contentType != "" {
			httpReq.Header.Set("Content-Type", spec.contentType)
		}
		if spec.acceptType != "" {
			httpReq.Header.Set("Accept", spec.acceptType)
		}
		if spec.compressBody {
			httpReq.Header.Set("Content-Encoding", "gzip")
		}
		if spec.gitProtocol != "" {
			httpReq.Header.Set("Git-Protocol", spec.gitProtocol)
		}
		if spec.method == http.MethodGet && spec.cacheEntry != nil {
			if spec.cacheEntry.ETag != "" {
				httpReq.Header.Set("If-None-Match", spec.cacheEntry.ETag)
			}
			if spec.cacheEntry.LastModified != "" {
				httpReq.Header.Set("If-Modified-Since", spec.cacheEntry.LastModified)
			}
		}
		if activeAuthHeader != "" {
			httpReq.Header.Set("Authorization", activeAuthHeader)
		}
		if !bypassedProxy && lease != nil && lease.proxyAuthHeader != "" && curDest.Scheme() == "http" {
			if tr, ok := lease.client.Transport.(*http.Transport); ok && tr.Proxy != nil {
				httpReq.Header.Set("Proxy-Authorization", lease.proxyAuthHeader)
			}
		}
		for _, extraHdr := range c.settings.ExtraHeaders {
			k, v, ok := strings.Cut(extraHdr, ":")
			if ok {
				httpReq.Header.Add(strings.TrimSpace(k), strings.TrimLeft(v, " \t"))
			}
		}

		hdrWait := svcReq.Bounds.IdleTimeout
		lowSpeedHdr := false
		if c.settings.LowSpeedLimit > 0 && c.settings.LowSpeedTime > 0 && c.settings.LowSpeedTime < hdrWait {
			hdrWait = c.settings.LowSpeedTime
			lowSpeedHdr = true
		}
		var hdrTimedOut atomic.Bool
		hdrTimer := time.AfterFunc(hdrWait, func() {
			hdrTimedOut.Store(true)
			cancelAttempt(idleTimeoutErr{})
		})
		resp, doErr := lease.client.Do(httpReq)
		hdrTimer.Stop()

		if doErr != nil {
			if seekerCtrl != nil {
				seekerCtrl.abortActive()
			}
			cancelAttempt(nil)
			if ctx.Err() != nil {
				return httpExchangeResult{}, ctx.Err()
			}
			var connAuthErr *proxyConnectAuthError
			if errors.As(doErr, &connAuthErr) {
				retry, pErr := handleProxyAuthChallenge(connAuthErr.headers, http.StatusProxyAuthRequired, nil)
				if retry {
					continue
				}
				return httpExchangeResult{}, pErr
			}
			var socksAuthReq socksAuthRequiredError
			if errors.As(doErr, &socksAuthReq) {
				retry, pErr := handleProxyAuthChallenge(nil, 0, nil)
				if retry {
					continue
				}
				return httpExchangeResult{}, pErr
			}
			if errors.Is(doErr, credential.ErrCredentialRefused) {
				retry, pErr := handleProxyAuthChallenge(nil, 0, doErr)
				if retry {
					continue
				}
				return httpExchangeResult{}, pErr
			}
			var existingCFE *CarrierFailureError
			if errors.As(doErr, &existingCFE) {
				return httpExchangeResult{}, existingCFE
			}
			var unv *ServerUnverifiedError
			if errors.As(doErr, &unv) {
				return httpExchangeResult{}, NewCarrierFailureError(carrierName, ConversationStateless, spec.phase, wireURL, unv.Error(), unv)
			}
			if hdrTimedOut.Load() {
				if lowSpeedHdr {
					cerr := NewCarrierFailureError(carrierName, ConversationStateless, spec.phase, wireURL, "HTTP transfer speed below low-speed limit", nil)
					cerr.Bound = CarrierLimitLowSpeed
					cerr.LowSpeedBytesPerSec = c.settings.LowSpeedLimit
					cerr.LowSpeedDuration = c.settings.LowSpeedTime
					return httpExchangeResult{}, cerr
				}
				cerr := NewCarrierFailureError(carrierName, ConversationStateless, spec.phase, wireURL, "HTTP request timed out waiting for response headers", nil)
				cerr.Bound = CarrierLimitIdle
				cerr.IdleBound = svcReq.Bounds.IdleTimeout
				return httpExchangeResult{}, cerr
			}
			var te interface{ Timeout() bool }
			if errors.As(doErr, &te) && te.Timeout() {
				cerr := NewCarrierFailureError(carrierName, ConversationStateless, spec.phase, wireURL, "HTTP request timed out", doErr)
				cerr.Bound = CarrierLimitIdle
				cerr.IdleBound = svcReq.Bounds.IdleTimeout
				return httpExchangeResult{}, cerr
			}
			return httpExchangeResult{}, NewCarrierFailureError(carrierName, ConversationStateless, spec.phase, wireURL, "HTTP request failed", doErr)
		}

		closeResp := func() {
			if seekerCtrl != nil {
				seekerCtrl.abortActive()
			}
			_ = resp.Body.Close()
			cancelAttempt(nil)
		}

		// Enforce response header byte bound.
		hdrBytes := estimateHTTPHeaderBytes(resp.Header)
		if hdrBytes > svcReq.Bounds.MaxHeaderBytes {
			closeResp()
			cerr := NewCarrierFailureError(carrierName, ConversationStateless, spec.phase, wireURL, "HTTP response headers exceed MaxHeaderBytes", nil)
			cerr.Bound = CarrierLimitHeaderBytes
			cerr.Limit = int64(svcReq.Bounds.MaxHeaderBytes)
			cerr.Observed = int64(hdrBytes)
			return httpExchangeResult{}, cerr
		}

		status := resp.StatusCode

		// 0. `407 Proxy Authentication Required`.
		if status == http.StatusProxyAuthRequired {
			rawProxyHdrs := resp.Header.Values("Proxy-Authenticate")
			closeResp()
			retry, pErr := handleProxyAuthChallenge(rawProxyHdrs, status, nil)
			if retry {
				continue
			}
			return httpExchangeResult{}, pErr
		}

		// Proxy accepted request ONLY if this hop actually routed through the proxy (`!bypassedProxy`)!
		if !bypassedProxy {
			approveProxyIfUsed()
		}

		// 1. Redirect handling (`301`, `302`, `303`, `307`, `308`).
		if status == http.StatusMovedPermanently || status == http.StatusFound || status == http.StatusSeeOther || status == http.StatusTemporaryRedirect || status == http.StatusPermanentRedirect {
			loc := resp.Header.Get("Location")
			closeResp()
			if !spec.allowRedir {
				cerr := NewCarrierFailureError(carrierName, ConversationStateless, "redirect", wireURL, fmt.Sprintf("HTTP %d redirect refused by RedirectMode %s", status, c.opts.FollowRedirects), errors.Join(outcomeErrs...))
				cerr.HTTPStatus = status
				return httpExchangeResult{}, cerr
			}
			if redirects+1 > svcReq.Bounds.MaxRedirects {
				cerr := NewCarrierFailureError(carrierName, ConversationStateless, "redirect", wireURL, "HTTP redirect limit exceeded", errors.Join(outcomeErrs...))
				cerr.Bound = CarrierLimitRedirects
				cerr.Limit = int64(svcReq.Bounds.MaxRedirects)
				cerr.Observed = int64(redirects + 1)
				cerr.HTTPStatus = status
				return httpExchangeResult{}, cerr
			}
			if loc == "" {
				cerr := NewCarrierFailureError(carrierName, ConversationStateless, "redirect", wireURL, "HTTP redirect missing Location header", errors.Join(outcomeErrs...))
				cerr.HTTPStatus = status
				return httpExchangeResult{}, cerr
			}
			if spec.method == http.MethodPost {
				// replay POST body ONLY for a redirect preserving method (307/308) and
				// replayable body!
				if status != http.StatusTemporaryRedirect && status != http.StatusPermanentRedirect {
					cerr := NewCarrierFailureError(carrierName, ConversationStateless, "redirect", wireURL, fmt.Sprintf("refusing HTTP %d redirect that does not preserve POST method", status), errors.Join(outcomeErrs...))
					cerr.HTTPStatus = status
					return httpExchangeResult{}, cerr
				}
				if !replayable {
					cerr := NewCarrierFailureError(carrierName, ConversationStateless, "redirect", wireURL, "cannot replay non-buffered streaming POST across redirect", errors.Join(outcomeErrs...))
					cerr.HTTPStatus = status
					return httpExchangeResult{}, cerr
				}
			}

			// Resolve relative Location against wireURL so initial URL userinfo is
			// never inherited onto cross-origin redirect targets.
			baseParsed, bErr := url.Parse(wireURL)
			locParsed, lErr := url.Parse(loc)
			if bErr != nil || lErr != nil {
				cerr := NewCarrierFailureError(carrierName, ConversationStateless, "redirect", wireURL, "malformed redirect URL", cmp.Or(bErr, lErr))
				cerr.HTTPStatus = status
				return httpExchangeResult{}, cerr
			}
			resolvedURL := baseParsed.ResolveReference(locParsed).String()
			hopAddr, aErr := ParseAddress(resolvedURL)
			if aErr != nil {
				return httpExchangeResult{}, aErr
			}
			// Redirects must remain within http or https.
			if hopAddr.Kind() != AddressHTTP && hopAddr.Kind() != AddressHTTPS {
				return httpExchangeResult{}, NewCarrierFailureError(carrierName, ConversationStateless, "redirect", resolvedURL, fmt.Sprintf("redirect to non-HTTP scheme %q is forbidden", hopAddr.Scheme()), nil)
			}
			// Enforce scheme allow policy on every redirect target before contact.
			if err := checkSchemeAllowed(svcReq.SchemePolicy, hopAddr.Scheme(), svcReq.UserInitiated, carrierName, "redirect", resolvedURL); err != nil {
				return httpExchangeResult{}, err
			}
			hopDest, hopEmbUser, hopEmbPass, hopHasEmbPass, hopWireURL, hopPErr := credential.ParseURL(resolvedURL)
			if hopPErr != nil {
				hopWireURL = urlpolicy.RedactURL(resolvedURL)
			}
			// EVERY redirect hop MUST pass URL policy before contact!
			nextCheck := checkReq.WithRedirect(hopWireURL)
			if err := urlpolicy.Check(ctx, svcReq.URLPolicy, nextCheck); err != nil {
				return httpExchangeResult{}, err
			}

			// Strip or re-check credentials across redirect hops.
			sameOrigin, pathChanged := credential.ClassifyRedirect(curDest, hopDest)
			if !sameOrigin {
				activeAuthHeader = ""
				activeAnswer = nil
				activeEmbCred = credential.Credential{}
				credState = nil
				presentedCred = false
				originCredSources = WrapCredentialRetrySources(svcReq.Credentials)
				urlUsername = hopEmbUser
				embPass = hopEmbPass
				hasEmbPass = hopHasEmbPass
				curDest = hopDest
				wireURL = hopWireURL
				if err := initOriginAuth(); err != nil {
					return httpExchangeResult{}, err
				}
			} else {
				if hopEmbUser != "" || hopHasEmbPass {
					urlUsername = hopEmbUser
					embPass = hopEmbPass
					hasEmbPass = hopHasEmbPass
					activeEmbCred = credential.Credential{}
				}
				curDest = hopDest
				wireURL = hopWireURL
				if pathChanged {
					allowClear := curDest.IsEncrypted() || c.settings.AllowCleartextCreds
					if activeAnswer != nil {
						if hdr, hErr := activeAnswer.Credential().AuthorizationHeader(curDest, allowClear); hErr == nil {
							activeAuthHeader = hdr
						} else {
							activeAuthHeader = ""
							activeAnswer = nil
							credState = nil
							presentedCred = false
							if err := initOriginAuth(); err != nil {
								return httpExchangeResult{}, err
							}
						}
					} else if !activeEmbCred.IsZero() {
						hdr, hErr := activeEmbCred.AuthorizationHeader(curDest, allowClear)
						if hErr != nil {
							return httpExchangeResult{}, NewCarrierFailureError(carrierName, ConversationStateless, "auth", wireURL, hErr.Error(), hErr)
						}
						activeAuthHeader = hdr
					} else if hopEmbUser != "" || hopHasEmbPass {
						if err := initOriginAuth(); err != nil {
							return httpExchangeResult{}, err
						}
					}
				}
			}
			checkReq = nextCheck
			redirects++
			continue
		}

		// 2. Rate-limit `429 Too Many Requests`.
		if status == http.StatusTooManyRequests {
			retryAfterDur, hasHdr, _ := ParseHTTPRetryAfter(resp.Header.Get("Retry-After"), c.currentTime())
			closeResp()
			if spec.method == http.MethodPost {
				cerr := NewCarrierFailureError(carrierName, ConversationStateless, spec.phase, wireURL, "HTTP 429 rate limit on service POST", errors.Join(outcomeErrs...))
				cerr.HTTPStatus = status
				cerr.RetryAfter = retryAfterDur
				cerr.HasRetryAfter = hasHdr
				return httpExchangeResult{}, cerr
			}
			waitDur := retryAfterDur
			if !hasHdr || waitDur <= 0 {
				waitDur = c.settings.RetryAfter
			}
			maxRetryWait := c.settings.MaxRetryTime
			if retries429 >= c.settings.MaxRetries {
				cerr := NewCarrierFailureError(carrierName, ConversationStateless, spec.phase, wireURL, "HTTP 429 retries exhausted", errors.Join(outcomeErrs...))
				cerr.HTTPStatus = status
				cerr.Bound = CarrierLimitRetries
				cerr.Limit = int64(c.settings.MaxRetries)
				cerr.Observed = int64(retries429 + 1)
				cerr.RetryAfter = waitDur
				cerr.HasRetryAfter = true
				return httpExchangeResult{}, cerr
			}
			if waitDur > maxRetryWait {
				cerr := NewCarrierFailureError(carrierName, ConversationStateless, spec.phase, wireURL, "HTTP 429 Retry-After exceeds MaxRetryTime", errors.Join(outcomeErrs...))
				cerr.HTTPStatus = status
				cerr.Bound = CarrierLimitRetryWait
				cerr.Limit = int64(maxRetryWait)
				cerr.Observed = int64(waitDur)
				cerr.RetryAfter = waitDur
				cerr.HasRetryAfter = true
				return httpExchangeResult{}, cerr
			}
			if waitDur > 0 {
				timer := time.NewTimer(waitDur)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return httpExchangeResult{}, ctx.Err()
				}
			}
			retries429++
			continue
		}

		// 3. `401 Unauthorized` challenge handling via credential.Source.
		if status == http.StatusUnauthorized {
			challenges := resp.Header.Values("WWW-Authenticate")
			closeResp()
			now := c.currentTime()
			if activeAnswer != nil && !activeAnswer.Credential().Continue() {
				if rErr := activeAnswer.Reject(ctx, c.settings.UseHTTPPath, now); rErr != nil {
					outcomeErrs = append(outcomeErrs, rErr)
				}
				activeAnswer = nil
				activeAuthHeader = ""
				credState = nil
			} else if !activeEmbCred.IsZero() {
				activeEmbCred = credential.Credential{}
				activeAuthHeader = ""
			}

			if len(originCredSources) > 0 && replayable && authAttempts < maxAuthAttempts && !curDest.IsZero() {
				allowClear := curDest.IsEncrypted() || c.settings.AllowCleartextCreds
				reqDest := curDest.WithoutHTTPPath(c.settings.UseHTTPPath)
				ans, found, sErr := credential.Select(ctx, credential.Request{
					Destination:      reqDest,
					Username:         urlUsername,
					WWWAuth:          challenges,
					State:            credState,
					GSSAPIDelegation: c.gssapiDelegationValue(),
					UseHTTPPath:      c.settings.UseHTTPPath,
					Now:              now,
				}, false, originCredSources...)
				if sErr != nil {
					if ctx.Err() != nil {
						return httpExchangeResult{}, ctx.Err()
					}
					cerr := NewCarrierFailureError(carrierName, ConversationStateless, "auth", wireURL, "credential selection failed", errors.Join(append([]error{sErr}, outcomeErrs...)...))
					cerr.HTTPStatus = status
					return httpExchangeResult{}, cerr
				}
				if found {
					hdr, hErr := ans.Credential().AuthorizationHeader(curDest, allowClear)
					if hErr != nil {
						cerr := NewCarrierFailureError(carrierName, ConversationStateless, "auth", wireURL, hErr.Error(), errors.Join(append([]error{hErr}, outcomeErrs...)...))
						cerr.HTTPStatus = status
						return httpExchangeResult{}, cerr
					}
					activeAuthHeader = hdr
					activeAnswer = ans
					credState = ans.Credential().StateHeaders()
					presentedCred = true
					authAttempts++
					continue
				}
			}

			// Terminal 401: reject any remaining multistage answer and wrap
			// ErrCredentialRefused (if presented) or ErrNoCredential.
			if activeAnswer != nil {
				if rErr := activeAnswer.Reject(ctx, c.settings.UseHTTPPath, now); rErr != nil {
					outcomeErrs = append(outcomeErrs, rErr)
				}
				activeAnswer = nil
			}
			var authCause error
			if presentedCred {
				authCause = &credential.RefusedError{
					Destination: curDest,
					Phase:       credential.PhaseVerify,
					StatusCode:  status,
					Reason:      "HTTP 401 authentication refused",
				}
			} else {
				authCause = &credential.NoCredentialError{
					Destination: curDest,
					Phase:       credential.PhaseGet,
					Reason:      "HTTP 401 authentication required",
				}
			}
			cerr := NewCarrierFailureError(carrierName, ConversationStateless, "auth", wireURL, "HTTP 401 authentication failed", errors.Join(append([]error{authCause}, outcomeErrs...)...))
			cerr.HTTPStatus = status
			return httpExchangeResult{}, cerr
		}

		// 4. `304 Not Modified` on discovery GET with valid cache entry.
		if status == http.StatusNotModified && spec.method == http.MethodGet && spec.cacheEntry != nil && spec.cacheEntry.ContentType != "" {
			closeResp()
			if activeAnswer != nil {
				if aErr := activeAnswer.ApproveOnce(ctx, c.settings.UseHTTPPath, c.currentTime()); aErr != nil {
					outcomeErrs = append(outcomeErrs, aErr)
				}
			}
			if len(outcomeErrs) > 0 {
				oErr := errors.Join(outcomeErrs...)
				return httpExchangeResult{}, NewCarrierFailureError(carrierName, ConversationStateless, "auth-outcome", wireURL, oErr.Error(), oErr)
			}
			return httpExchangeResult{
				finalWireURL:    wireURL,
				finalUser:       urlUsername,
				finalEmbPass:    embPass,
				finalHasEmbPass: hasEmbPass,
				redirects:       redirects,
				status:          http.StatusOK,
				contentType:     spec.cacheEntry.ContentType,
				body:            io.NopCloser(bytes.NewReader(slices.Clone(spec.cacheEntry.Body))),
			}, nil
		}

		// Note: `403 Forbidden` is authorization/service refusal, NEVER credential
		// rejection!
		if status != http.StatusOK {
			closeResp()
			cerr := NewCarrierFailureError(carrierName, ConversationStateless, spec.phase, wireURL, fmt.Sprintf("unexpected HTTP status %d", status), errors.Join(outcomeErrs...))
			cerr.HTTPStatus = status
			return httpExchangeResult{}, cerr
		}

		if activeAnswer != nil {
			if aErr := activeAnswer.ApproveOnce(ctx, c.settings.UseHTTPPath, c.currentTime()); aErr != nil {
				outcomeErrs = append(outcomeErrs, aErr)
			}
		}
		if len(outcomeErrs) > 0 {
			closeResp()
			oErr := errors.Join(outcomeErrs...)
			return httpExchangeResult{}, NewCarrierFailureError(carrierName, ConversationStateless, "auth-outcome", wireURL, oErr.Error(), oErr)
		}

		wrappedBody, wErr := wrapHTTPResponseBody(
			ctx,
			resp.Body,
			cancelAttempt,
			resp.Header.Get("Content-Encoding"),
			svcReq.Bounds,
			c.settings.LowSpeedLimit,
			c.settings.LowSpeedTime,
			carrierName,
			spec.phase,
			wireURL,
		)
		if wErr != nil {
			closeResp()
			return httpExchangeResult{}, wErr
		}

		return httpExchangeResult{
			finalWireURL:    wireURL,
			finalUser:       urlUsername,
			finalEmbPass:    embPass,
			finalHasEmbPass: hasEmbPass,
			redirects:       redirects,
			status:          status,
			contentType:     resp.Header.Get("Content-Type"),
			body:            wrappedBody,
		}, nil
	}
}

func estimateHTTPHeaderBytes(h http.Header) int {
	return EstimateHTTPHeaderBytes(h)
}

func readBoundedClientRequestStream(ctx context.Context, r io.Reader, maxBytes int64, idle time.Duration, carrier, phase, rawDest string) ([]byte, error) {
	var abort io.Closer
	if cl, ok := r.(io.Closer); ok {
		abort = cl
	}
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
	var scratch [16 * 1024]byte
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, err := readWithStreamDeadlines(wrapped, adapter, &gate, scratch[:], idle, abort, carrier, ConversationStateless, phase, rawDest)
		if n > 0 {
			if int64(buf.Len()+n) > maxBytes {
				if abort != nil {
					_ = abort.Close()
					adapter.joinInFlight()
				}
				cerr := NewCarrierFailureError(carrier, ConversationStateless, phase, rawDest, "HTTP request stream exceeds MaxRequestBytes", nil)
				cerr.Bound = CarrierLimitRequestBytes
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
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errors.Is(err, ErrCarrierFailure) {
				return nil, err
			}
			return nil, NewCarrierFailureError(carrier, ConversationStateless, phase, rawDest, "failed reading HTTP request stream", err)
		}
	}
}

type seekerAttemptController struct {
	mu        sync.Mutex
	rs        io.ReadSeeker
	startOff  int64
	activeGen uint64
}

func (c *seekerAttemptController) abortActive() {
	c.mu.Lock()
	c.activeGen++
	c.mu.Unlock()
}

func (c *seekerAttemptController) openAttempt(fixedLen, maxBytes int64, carrier, phase, dest string) (*seekerAttemptReader, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.activeGen++
	gen := c.activeGen
	if _, err := c.rs.Seek(c.startOff, io.SeekStart); err != nil {
		return nil, NewCarrierFailureError(carrier, ConversationStateless, phase, dest, "failed rewinding HTTP request stream", err)
	}
	return &seekerAttemptReader{
		ctrl:     c,
		gen:      gen,
		fixedLen: fixedLen,
		max:      maxBytes,
		carrier:  carrier,
		phase:    phase,
		dest:     dest,
	}, nil
}

type seekerAttemptReader struct {
	ctrl     *seekerAttemptController
	gen      uint64
	fixedLen int64
	read     int64
	max      int64
	closed   bool
	carrier  string
	phase    string
	dest     string
}

func (r *seekerAttemptReader) Read(p []byte) (int, error) {
	r.ctrl.mu.Lock()
	defer r.ctrl.mu.Unlock()
	if r.closed || r.ctrl.activeGen != r.gen {
		return 0, io.ErrClosedPipe
	}
	if len(p) == 0 {
		return 0, nil
	}
	want := len(p)
	if r.fixedLen >= 0 {
		rem := r.fixedLen - r.read
		if rem <= 0 {
			return 0, io.EOF
		}
		if int64(want) > rem {
			want = int(rem)
		}
	}
	n, err := r.ctrl.rs.Read(p[:want])
	if n > 0 {
		r.read += int64(n)
		if r.read > r.max {
			cerr := NewCarrierFailureError(r.carrier, ConversationStateless, r.phase, r.dest, "HTTP request stream exceeds MaxRequestBytes", nil)
			cerr.Bound = CarrierLimitRequestBytes
			cerr.Limit = r.max
			cerr.Observed = r.read
			return 0, cerr
		}
		if r.fixedLen >= 0 && r.read == r.fixedLen && err == nil {
			return n, io.EOF
		}
	}
	if errors.Is(err, io.EOF) && r.fixedLen >= 0 && r.read < r.fixedLen {
		return n, NewCarrierFailureError(r.carrier, ConversationStateless, r.phase, r.dest, "HTTP request stream truncated before declared length", io.ErrUnexpectedEOF)
	}
	return n, err
}

func (r *seekerAttemptReader) Close() error {
	r.ctrl.mu.Lock()
	r.closed = true
	r.ctrl.mu.Unlock()
	return nil
}

type boundedClientRequestReader struct {
	r       io.Reader
	max     int64
	read    int64
	carrier string
	phase   string
	dest    string
}

func (b *boundedClientRequestReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if n > 0 {
		b.read += int64(n)
		if b.read > b.max {
			cerr := NewCarrierFailureError(b.carrier, ConversationStateless, b.phase, b.dest, "HTTP request stream exceeds MaxRequestBytes", nil)
			cerr.Bound = CarrierLimitRequestBytes
			cerr.Limit = b.max
			cerr.Observed = b.read
			return 0, cerr
		}
	}
	return n, err
}

type lowSpeedTimeoutErr struct{}

func (lowSpeedTimeoutErr) Error() string { return "http low-speed timeout" }

// timedRawBodyReader wraps raw `http.Response.Body` BELOW `gzip.NewReader` so
// idle timeouts and context cancellation abort `raw.Read` synchronously via a
// reusable timer + single body-scoped `context.AfterFunc` (`cancelAttempt` +
// `raw.Close()`) with zero child goroutines and zero concurrent `gzip.Reader`
// `Read`/`Close` races.
type timedRawBodyReader struct {
	ctx           context.Context
	raw           io.ReadCloser
	cancelAttempt context.CancelCauseFunc
	idle          time.Duration
	lowSpeedLimit int64
	lowSpeedTime  time.Duration

	dlMu        sync.Mutex
	pktDeadline time.Time
	inRead      bool
	closed      bool
	timerArmed  bool
	timer       *time.Timer
	timerDone   chan struct{}
	timedOut    atomic.Bool
	pktTimedOut atomic.Bool
	stopCtx     func() bool
	ctxDone     chan struct{}
}

func newTimedRawBodyReader(
	ctx context.Context,
	raw io.ReadCloser,
	cancelAttempt context.CancelCauseFunc,
	idle time.Duration,
	lowSpeedLimit int64,
	lowSpeedTime time.Duration,
) *timedRawBodyReader {
	t := &timedRawBodyReader{
		ctx:           ctx,
		raw:           raw,
		cancelAttempt: cancelAttempt,
		idle:          idle,
		lowSpeedLimit: lowSpeedLimit,
		lowSpeedTime:  lowSpeedTime,
	}
	if ctx != nil && ctx.Done() != nil {
		done := make(chan struct{})
		t.ctxDone = done
		t.stopCtx = context.AfterFunc(ctx, func() {
			defer close(done)
			if cancelAttempt != nil {
				cancelAttempt(ctx.Err())
			}
			_ = raw.Close()
		})
	}
	return t
}

func (t *timedRawBodyReader) closeWatchers() {
	t.dlMu.Lock()
	t.closed = true
	stop := t.stopCtx
	done := t.ctxDone
	t.stopCtx = nil
	t.ctxDone = nil
	var waitTimerDone chan struct{}
	if t.timerArmed && t.timer != nil {
		t.timerArmed = false
		if !t.timer.Stop() {
			waitTimerDone = t.timerDone
		}
	}
	t.timer = nil
	t.timerDone = nil
	t.dlMu.Unlock()
	if waitTimerDone != nil {
		<-waitTimerDone
	}
	if stop != nil && !stop() && done != nil {
		<-done
	}
}

func (t *timedRawBodyReader) SetReadDeadline(dl time.Time) error {
	t.dlMu.Lock()
	t.pktDeadline = dl
	shouldWake := t.inRead && !t.closed && !dl.IsZero() && !dl.After(time.Now())
	if shouldWake {
		t.pktTimedOut.Store(true)
	}
	t.dlMu.Unlock()
	if shouldWake {
		if t.cancelAttempt != nil {
			t.cancelAttempt(pktIdleTimeoutErr{})
		}
		_ = t.raw.Close()
	}
	return nil
}

func (t *timedRawBodyReader) Read(p []byte) (int, error) {
	if t.ctx != nil && t.ctx.Err() != nil {
		return 0, t.ctx.Err()
	}
	if t.idle <= 0 {
		return 0, idleTimeoutErr{}
	}
	wait := t.idle
	checkLowSpeed := false
	if t.lowSpeedLimit > 0 && t.lowSpeedTime > 0 && t.lowSpeedTime < wait {
		wait = t.lowSpeedTime
		checkLowSpeed = true
	}

	t.dlMu.Lock()
	if t.closed {
		t.dlMu.Unlock()
		return 0, io.ErrClosedPipe
	}
	pktDL := t.pktDeadline
	pktTighter := false
	if !pktDL.IsZero() {
		rem := time.Until(pktDL)
		if rem <= 0 {
			t.dlMu.Unlock()
			return 0, pktIdleTimeoutErr{}
		}
		if rem < wait {
			wait = rem
			pktTighter = true
			checkLowSpeed = false
		}
	}
	t.timedOut.Store(false)
	t.pktTimedOut.Store(false)
	t.inRead = true
	t.timerArmed = true
	if t.timer == nil {
		done := make(chan struct{})
		t.timerDone = done
		t.timer = time.AfterFunc(wait, func() {
			defer close(done)
			t.dlMu.Lock()
			shouldAbort := t.inRead && !t.closed
			if shouldAbort {
				t.timedOut.Store(true)
			}
			t.dlMu.Unlock()
			if shouldAbort {
				if t.cancelAttempt != nil {
					t.cancelAttempt(idleTimeoutErr{})
				}
				_ = t.raw.Close()
			}
		})
	} else {
		t.timer.Reset(wait)
	}
	t.dlMu.Unlock()

	n, err := t.raw.Read(p)

	var waitTimerDone chan struct{}
	t.dlMu.Lock()
	t.inRead = false
	if t.timerArmed && t.timer != nil {
		t.timerArmed = false
		if !t.timer.Stop() {
			waitTimerDone = t.timerDone
			t.timer = nil
			t.timerDone = nil
		}
	}
	t.dlMu.Unlock()
	if waitTimerDone != nil {
		<-waitTimerDone
	}

	if err != nil {
		if t.ctx != nil && t.ctx.Err() != nil {
			return n, t.ctx.Err()
		}
		if t.pktTimedOut.Load() || (t.timedOut.Load() && pktTighter) {
			return 0, pktIdleTimeoutErr{}
		}
		if t.timedOut.Load() {
			if checkLowSpeed {
				return 0, lowSpeedTimeoutErr{}
			}
			return 0, idleTimeoutErr{}
		}
	}
	return n, err
}

type boundedHTTPResponseBody struct {
	ctx           context.Context
	rawCloser     io.ReadCloser
	timedRaw      *timedRawBodyReader
	cancelAttempt context.CancelCauseFunc
	decompCloser  io.Closer
	reader        io.Reader
	decompMax     int64
	decompRead    int64
	hasDecomp     bool
	idle          time.Duration
	lowSpeedLimit int64
	lowSpeedTime  time.Duration
	windowStart   time.Time
	windowBytes   int64
	carrier       string
	phase         string
	dest          string
	readMu        sync.Mutex
	closed        atomic.Bool
	closeOnce     sync.Once
	closeErr      error
}

type byteBoundReader struct {
	r       io.Reader
	max     int64
	read    int64
	carrier string
	phase   string
	dest    string
}

func (b *byteBoundReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	want := len(p)
	rem := b.max - b.read
	if rem <= 0 {
		want = 1
	} else if int64(want) > rem+1 {
		want = int(rem + 1)
	}
	n, err := b.r.Read(p[:want])
	if n > 0 {
		b.read += int64(n)
		if b.read > b.max {
			cerr := NewCarrierFailureError(b.carrier, ConversationStateless, b.phase, b.dest, "HTTP response exceeded MaxResponseBytes", nil)
			cerr.Bound = CarrierLimitResponseBytes
			cerr.Limit = b.max
			cerr.Observed = b.read
			return 0, cerr
		}
	}
	return n, err
}

func wrapHTTPResponseBody(
	ctx context.Context,
	raw io.ReadCloser,
	cancelAttempt context.CancelCauseFunc,
	contentEncoding string,
	bounds CarrierBounds,
	lowSpeedLimit int64,
	lowSpeedTime time.Duration,
	carrier string,
	phase string,
	dest string,
) (io.ReadCloser, error) {
	timedRaw := newTimedRawBodyReader(
		ctx,
		raw,
		cancelAttempt,
		bounds.IdleTimeout,
		lowSpeedLimit,
		lowSpeedTime,
	)
	rawBounded := &byteBoundReader{
		r:       timedRaw,
		max:     bounds.MaxResponseBytes,
		carrier: carrier,
		phase:   phase,
		dest:    dest,
	}

	var reader io.Reader = rawBounded
	var decompCloser io.Closer
	hasDecomp := false

	enc := strings.ToLower(strings.TrimSpace(contentEncoding))
	switch enc {
	case "", "identity":
	case "gzip", "x-gzip":
		gz, err := gzip.NewReader(rawBounded)
		if err != nil {
			timedRaw.closeWatchers()
			if ctx != nil && ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errors.Is(err, ErrCarrierFailure) {
				return nil, err
			}
			if errors.Is(err, lowSpeedTimeoutErr{}) {
				cerr := NewCarrierFailureError(carrier, ConversationStateless, phase, dest, "HTTP transfer speed below low-speed limit", nil)
				cerr.Bound = CarrierLimitLowSpeed
				cerr.LowSpeedBytesPerSec = lowSpeedLimit
				cerr.LowSpeedDuration = lowSpeedTime
				return nil, cerr
			}
			if errors.Is(err, idleTimeoutErr{}) {
				cerr := NewCarrierFailureError(carrier, ConversationStateless, phase, dest, "HTTP response read idle timeout exceeded", nil)
				cerr.Bound = CarrierLimitIdle
				cerr.IdleBound = bounds.IdleTimeout
				return nil, cerr
			}
			return nil, NewCarrierFailureError(carrier, ConversationStateless, phase, dest, "invalid gzip HTTP response body", err)
		}
		reader = gz
		decompCloser = gz
		hasDecomp = true
	default:
		timedRaw.closeWatchers()
		return nil, NewCarrierFailureError(carrier, ConversationStateless, phase, dest, fmt.Sprintf("unsupported HTTP Content-Encoding %q", contentEncoding), nil)
	}

	return &boundedHTTPResponseBody{
		ctx:           ctx,
		rawCloser:     raw,
		timedRaw:      timedRaw,
		cancelAttempt: cancelAttempt,
		decompCloser:  decompCloser,
		reader:        reader,
		decompMax:     bounds.MaxDecompressedBytes,
		hasDecomp:     hasDecomp,
		idle:          bounds.IdleTimeout,
		lowSpeedLimit: lowSpeedLimit,
		lowSpeedTime:  lowSpeedTime,
		windowStart:   time.Now(),
		carrier:       carrier,
		phase:         phase,
		dest:          dest,
	}, nil
}

func (b *boundedHTTPResponseBody) SetReadDeadline(t time.Time) error {
	if b.timedRaw != nil {
		return b.timedRaw.SetReadDeadline(t)
	}
	return nil
}

func (b *boundedHTTPResponseBody) Read(p []byte) (int, error) {
	if b.ctx != nil && b.ctx.Err() != nil {
		return 0, b.ctx.Err()
	}
	if b.closed.Load() {
		return 0, NewCarrierFailureError(b.carrier, ConversationStateless, b.phase, b.dest, "HTTP response body is closed", io.ErrClosedPipe)
	}
	if len(p) == 0 {
		return 0, nil
	}

	b.readMu.Lock()
	defer b.readMu.Unlock()

	if b.closed.Load() {
		return 0, NewCarrierFailureError(b.carrier, ConversationStateless, b.phase, b.dest, "HTTP response body is closed", io.ErrClosedPipe)
	}

	want := len(p)
	if b.hasDecomp {
		rem := b.decompMax - b.decompRead
		if rem <= 0 {
			want = 1
		} else if int64(want) > rem+1 {
			want = int(rem + 1)
		}
	}

	n, err := b.reader.Read(p[:want])
	if n > 0 {
		if b.hasDecomp {
			b.decompRead += int64(n)
			if b.decompRead > b.decompMax {
				b.abortRaw()
				cerr := NewCarrierFailureError(b.carrier, ConversationStateless, b.phase, b.dest, "decompressed HTTP response exceeded MaxDecompressedBytes", nil)
				cerr.Bound = CarrierLimitDecompressedBytes
				cerr.Limit = b.decompMax
				cerr.Observed = b.decompRead
				return 0, cerr
			}
		}
		if b.lowSpeedLimit > 0 && b.lowSpeedTime > 0 {
			now := time.Now()
			b.windowBytes += int64(n)
			elapsed := now.Sub(b.windowStart)
			if elapsed >= b.lowSpeedTime {
				rate := int64(float64(b.windowBytes) / elapsed.Seconds())
				if rate < b.lowSpeedLimit {
					b.abortRaw()
					cerr := NewCarrierFailureError(b.carrier, ConversationStateless, b.phase, b.dest, "HTTP transfer speed below low-speed limit", nil)
					cerr.Bound = CarrierLimitLowSpeed
					cerr.LowSpeedBytesPerSec = b.lowSpeedLimit
					cerr.LowSpeedDuration = b.lowSpeedTime
					return 0, cerr
				}
				b.windowStart = now
				b.windowBytes = 0
			}
		}
	}

	if err != nil {
		if errors.Is(err, io.EOF) {
			return n, io.EOF
		}
		if b.ctx != nil && b.ctx.Err() != nil {
			return n, b.ctx.Err()
		}
		if errors.Is(err, ErrCarrierFailure) {
			return n, err
		}
		if errors.Is(err, lowSpeedTimeoutErr{}) {
			cerr := NewCarrierFailureError(b.carrier, ConversationStateless, b.phase, b.dest, "HTTP transfer speed below low-speed limit", nil)
			cerr.Bound = CarrierLimitLowSpeed
			cerr.LowSpeedBytesPerSec = b.lowSpeedLimit
			cerr.LowSpeedDuration = b.lowSpeedTime
			return n, cerr
		}
		if errors.Is(err, pktIdleTimeoutErr{}) {
			return n, err
		}
		if errors.Is(err, idleTimeoutErr{}) {
			cerr := NewCarrierFailureError(b.carrier, ConversationStateless, b.phase, b.dest, "HTTP response read idle timeout exceeded", nil)
			cerr.Bound = CarrierLimitIdle
			cerr.IdleBound = b.idle
			return n, cerr
		}
		return n, NewCarrierFailureError(b.carrier, ConversationStateless, b.phase, b.dest, "HTTP response body read failed", err)
	}
	return n, nil
}

func (b *boundedHTTPResponseBody) abortRaw() {
	b.closed.Store(true)
	if b.cancelAttempt != nil {
		b.cancelAttempt(io.ErrClosedPipe)
	}
	_ = b.rawCloser.Close()
}

func (b *boundedHTTPResponseBody) Close() error {
	b.closeOnce.Do(func() {
		b.closed.Store(true)
		if b.cancelAttempt != nil {
			b.cancelAttempt(io.ErrClosedPipe)
		}
		// Close rawCloser BEFORE acquiring readMu so any in-flight raw Read unblocks immediately,
		// then serialize decompCloser.Close() under readMu so gzip.Reader never races Read vs Close.
		b.closeErr = b.rawCloser.Close()
		if b.timedRaw != nil {
			b.timedRaw.closeWatchers()
		}
		if b.decompCloser != nil {
			b.readMu.Lock()
			_ = b.decompCloser.Close()
			b.readMu.Unlock()
		}
	})
	return b.closeErr
}

type httpStatelessConversation struct {
	carrier      *HTTPCarrier
	lease        *proxyClientLease
	baseReq      ServiceRequest
	internalBase string
	wireBase     string
	service      Service
	gitProtocol  string
	meta         CarrierMetadata
	adv          *bytes.Reader
	mu           sync.Mutex
	closed       bool
	openBodies   map[io.Closer]struct{}
}

func (c *httpStatelessConversation) Kind() ConversationKind    { return ConversationStateless }
func (c *httpStatelessConversation) Metadata() CarrierMetadata { return c.meta }
func (c *httpStatelessConversation) Advertisement() io.Reader  { return c.adv }
func (c *httpStatelessConversation) Reader() io.Reader         { return nil }
func (c *httpStatelessConversation) Writer() io.Writer         { return nil }

func (c *httpStatelessConversation) Round(ctx context.Context, req RoundRequest) (io.ReadCloser, error) {
	if ctx == nil {
		panic("transport: nil context.Context in Conversation.Round is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, NewCarrierFailureError(c.meta.Carrier, ConversationStateless, req.Phase, c.wireBase, "HTTP conversation is closed", io.ErrClosedPipe)
	}
	c.mu.Unlock()

	postURL := c.internalBase + "/" + string(c.service)
	reqType := "application/x-git-" + c.service.ShortName() + "-request"
	wantResType := "application/x-git-" + c.service.ShortName() + "-result"

	res, err := c.carrier.doExchange(ctx, c.lease, c.baseReq, httpExchangeSpec{
		method:       http.MethodPost,
		targetURL:    postURL,
		phase:        cmp.Or(req.Phase, "post"),
		contentType:  reqType,
		acceptType:   wantResType,
		gitProtocol:  c.gitProtocol,
		bodyStream:   req.Body,
		compressBody: req.CompressGzip || c.carrier.opts.CompressRequests,
		allowRedir:   c.carrier.opts.FollowRedirects == RedirectAlways,
	})
	if err != nil {
		return nil, err
	}

	gotType, _, _ := mime.ParseMediaType(res.contentType)
	if gotType != wantResType {
		_ = res.body.Close()
		return nil, NewCarrierFailureError(c.meta.Carrier, ConversationStateless, cmp.Or(req.Phase, "post"), res.finalWireURL, fmt.Sprintf("unexpected service POST result Content-Type %q (want %q)", res.contentType, wantResType), nil)
	}

	tracked := &trackedHTTPBody{
		rc:   res.body,
		conv: c,
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = res.body.Close()
		return nil, NewCarrierFailureError(c.meta.Carrier, ConversationStateless, req.Phase, c.wireBase, "HTTP conversation closed during round", io.ErrClosedPipe)
	}
	if c.openBodies == nil {
		c.openBodies = make(map[io.Closer]struct{})
	}
	c.openBodies[tracked] = struct{}{}
	c.mu.Unlock()
	return tracked, nil
}

func (c *httpStatelessConversation) Close() error {
	c.mu.Lock()
	c.closed = true
	bodies := make([]io.Closer, 0, len(c.openBodies))
	for b := range c.openBodies {
		bodies = append(bodies, b)
	}
	c.openBodies = nil
	lease := c.lease
	c.lease = nil
	c.mu.Unlock()

	var firstErr error
	for _, b := range bodies {
		if err := b.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if lease != nil {
		lease.closeOwned()
	}
	return firstErr
}

type trackedHTTPBody struct {
	rc        io.ReadCloser
	conv      *httpStatelessConversation
	closeOnce sync.Once
	closeErr  error
}

func (t *trackedHTTPBody) SetReadDeadline(dl time.Time) error {
	if rds, ok := t.rc.(pktline.ReadDeadlineSetter); ok {
		return rds.SetReadDeadline(dl)
	}
	return nil
}

func (t *trackedHTTPBody) Read(p []byte) (int, error) {
	return t.rc.Read(p)
}

func (t *trackedHTTPBody) Close() error {
	t.closeOnce.Do(func() {
		t.conv.mu.Lock()
		delete(t.conv.openBodies, t)
		t.conv.mu.Unlock()
		t.closeErr = t.rc.Close()
	})
	return t.closeErr
}
