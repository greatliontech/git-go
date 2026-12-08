package remote

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/file"
	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/gitdir"
	hostpkg "github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/namespace"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/archive"
	"github.com/greatliontech/git-go/transport/remotehelper"
	tssh "github.com/greatliontech/git-go/transport/ssh"
	"github.com/greatliontech/git-go/transport/static"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// SchemePolicyOptions configures [TranslateSchemePolicy] using plain value
// fields paired with [DefaultSchemePolicyOptions].
type SchemePolicyOptions struct {
	UserInitiated opt.Toggle
}

// DefaultSchemePolicyOptions returns zero-initialized [SchemePolicyOptions].
func DefaultSchemePolicyOptions() SchemePolicyOptions {
	return SchemePolicyOptions{}
}

// TranslateSchemePolicy translates `GIT_ALLOW_PROTOCOL`,
// `GIT_PROTOCOL_FROM_USER`, `protocol.<name>.allow`, and `protocol.allow` into
// a pure [transport.SchemePolicy] and resolved `userInitiated` boolean.
func TranslateSchemePolicy(
	view *config.View,
	e hostpkg.Environment,
	opts SchemePolicyOptions,
) (policy transport.SchemePolicy, userInitiated bool, err error) {
	userInitiated = true
	if ui, ok := opts.UserInitiated.Get(); ok {
		userInitiated = ui
	} else if rawUser, ok := e.LookupEnv("GIT_PROTOCOL_FROM_USER"); ok {
		b, bErr := parseEnvConfigBool("GIT_PROTOCOL_FROM_USER", rawUser)
		if bErr != nil {
			return nil, false, bErr
		}
		userInitiated = b
	}

	if allowEnv, ok := e.LookupEnv("GIT_ALLOW_PROTOCOL"); ok {
		var allowed []string
		for part := range strings.SplitSeq(allowEnv, ":") {
			if part != "" {
				allowed = append(allowed, strings.ToLower(part))
			}
		}
		return transport.AllowSchemes(allowed...), userInitiated, nil
	}

	type allowMode uint8
	const (
		modeUnset allowMode = iota
		modeAlways
		modeNever
		modeUser
	)
	parseAllow := func(entry config.Entry) (allowMode, error) {
		if entry.Valueless {
			return 0, &InvalidConfigError{
				Key:    entry.Key.String(),
				Origin: entry.Origin,
				Reason: "protocol allow setting requires a value",
			}
		}
		switch strings.ToLower(strings.TrimSpace(entry.Value)) {
		case "always":
			return modeAlways, nil
		case "never":
			return modeNever, nil
		case "user":
			return modeUser, nil
		default:
			b, bErr := entry.Bool()
			if bErr != nil {
				return 0, &InvalidConfigError{
					Key:    entry.Key.String(),
					Value:  entry.Value,
					Origin: entry.Origin,
					Reason: fmt.Sprintf("invalid protocol allow policy %q (want always, never, or user)", entry.Value),
					Cause:  bErr,
				}
			}
			if b {
				return modeAlways, nil
			}
			return modeNever, nil
		}
	}

	var defaultMode allowMode
	perScheme := make(map[string]allowMode)
	if view != nil {
		entries, _ := view.Entries()
		for _, entry := range entries {
			if entry.Key.Section() != "protocol" || entry.Key.Name() != "allow" {
				continue
			}
			m, pErr := parseAllow(entry)
			if pErr != nil {
				return nil, false, pErr
			}
			if entry.Key.HasSubsection() {
				perScheme[strings.ToLower(entry.Key.Subsection())] = m
			} else {
				defaultMode = m
			}
		}
	}

	pol := transport.SchemePolicyFunc(func(req transport.SchemeCheckRequest) bool {
		scheme := strings.ToLower(req.Scheme)
		m := perScheme[scheme]
		if m == modeUnset {
			m = defaultMode
		}
		if m != modeUnset {
			switch m {
			case modeAlways:
				return true
			case modeNever:
				return false
			case modeUser:
				return req.UserInitiated
			}
		}
		return transport.DefaultGitSchemePolicy().AllowScheme(req)
	})
	return pol, userInitiated, nil
}

func parseEnvConfigBool(envName, raw string) (bool, error) {
	if raw == "" {
		return false, nil
	}
	if b, ok := config.ParseBool(raw, false); ok {
		return b, nil
	}
	origin := config.Origin{
		Kind: config.OriginKindValue,
		Name: envName,
	}
	convErr := &config.ConversionError{
		Key:    config.MustNewKey("env", "", "bool"),
		Value:  raw,
		Type:   "bool",
		Origin: origin,
		Detail: fmt.Sprintf("invalid boolean value %q", raw),
	}
	return false, wrapConversionErr(envName, raw, origin, convErr.Error(), convErr)
}

func parseEnvConfigInt64(envName, raw string) (int64, error) {
	entry := config.Entry{
		Key:   config.MustNewKey("env", "", "int"),
		Value: raw,
		Origin: config.Origin{
			Kind: config.OriginKindValue,
			Name: envName,
		},
	}
	v, err := entry.Int64()
	if err != nil {
		return 0, wrapConversionErr(envName, raw, entry.Origin, err.Error(), err)
	}
	return v, nil
}

// NetscapeCookieJar is an [http.CookieJar] reading and saving LF-terminated
// Netscape 7-field TAB records (including `#HttpOnly_`) and `Set-Cookie:`
// lines.
type NetscapeCookieJar struct {
	mu       sync.Mutex
	filePath string
	saveBack bool
	clock    hostpkg.Clock
	entries  []storedCookie
}

// SetClock configures the clock consulted by [NetscapeCookieJar.SetCookies] and
// [NetscapeCookieJar.Cookies] for cookie expiry and `Max-Age` calculations.
// When unset or nil, epoch `0` UTC is used without reading the ambient wall clock.
func (j *NetscapeCookieJar) SetClock(clock hostpkg.Clock) {
	if j == nil {
		return
	}
	j.mu.Lock()
	j.clock = clock
	j.mu.Unlock()
}

func (j *NetscapeCookieJar) nowUnixLocked() int64 {
	if j.clock != nil {
		return j.clock().Unix()
	}
	return 0
}

type storedCookie struct {
	domain     string
	subdomains bool
	path       string
	secure     bool
	expires    int64 // 0 = session
	httpOnly   bool
	name       string
	value      string
}

var _ http.CookieJar = (*NetscapeCookieJar)(nil)

// ParseCookieFile parses LF-terminated Netscape cookie records and
// `Set-Cookie:` header lines into an in-memory [*NetscapeCookieJar].
func ParseCookieFile(data []byte, defaultURL *url.URL) *NetscapeCookieJar {
	jar := &NetscapeCookieJar{}
	for rawLine := range strings.SplitSeq(string(data), "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if line == "" {
			continue
		}
		httpOnly := false
		if after, ok := strings.CutPrefix(line, "#HttpOnly_"); ok {
			httpOnly = true
			line = after
		} else if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}

		if len(line) >= len("Set-Cookie:") && strings.EqualFold(line[:len("Set-Cookie:")], "Set-Cookie:") {
			hdr := http.Header{"Set-Cookie": {strings.TrimSpace(line[len("Set-Cookie:"):])}}
			resp := http.Response{Header: hdr}
			for _, c := range resp.Cookies() {
				dom := strings.ToLower(strings.TrimPrefix(c.Domain, "."))
				sub := c.Domain != ""
				p := c.Path
				if dom == "" && defaultURL != nil {
					dom = strings.ToLower(defaultURL.Hostname())
				}
				if p == "" {
					p = "/"
				}
				var exp int64
				if !c.Expires.IsZero() {
					exp = c.Expires.Unix()
				}
				jar.upsertLocked(storedCookie{
					domain:     dom,
					subdomains: sub,
					path:       p,
					secure:     c.Secure,
					expires:    exp,
					httpOnly:   c.HttpOnly,
					name:       c.Name,
					value:      c.Value,
				})
			}
			continue
		}

		fields := strings.Split(line, "\t")
		if len(fields) != 7 {
			continue
		}
		dom := strings.ToLower(strings.TrimPrefix(fields[0], "."))
		if dom == "" {
			continue
		}
		sub := strings.EqualFold(fields[1], "TRUE")
		pathVal := cmp.Or(fields[2], "/")
		sec := strings.EqualFold(fields[3], "TRUE")
		exp, err := strconv.ParseInt(strings.TrimSpace(fields[4]), 10, 64)
		if err != nil {
			continue
		}
		jar.upsertLocked(storedCookie{
			domain:     dom,
			subdomains: sub,
			path:       pathVal,
			secure:     sec,
			expires:    exp,
			httpOnly:   httpOnly,
			name:       fields[5],
			value:      fields[6],
		})
	}
	return jar
}

func (j *NetscapeCookieJar) upsertLocked(sc storedCookie) {
	for i := range j.entries {
		if j.entries[i].domain == sc.domain && j.entries[i].path == sc.path && j.entries[i].name == sc.name {
			j.entries[i] = sc
			return
		}
	}
	j.entries = append(j.entries, sc)
}

// SetCookies implements [http.CookieJar].
func (j *NetscapeCookieJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	if j == nil || u == nil {
		return
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, c := range cookies {
		if c == nil || c.Name == "" {
			continue
		}
		dom := strings.ToLower(strings.TrimPrefix(c.Domain, "."))
		sub := c.Domain != ""
		if dom == "" {
			dom = host
			sub = false
		} else if host != dom && !strings.HasSuffix(host, "."+dom) {
			continue
		}
		p := cmp.Or(c.Path, "/")
		var exp int64
		if c.MaxAge < 0 {
			exp = 1
		} else if c.MaxAge > 0 {
			exp = j.nowUnixLocked() + int64(c.MaxAge)
		} else if !c.Expires.IsZero() {
			exp = c.Expires.Unix()
		}
		j.upsertLocked(storedCookie{
			domain:     dom,
			subdomains: sub,
			path:       p,
			secure:     c.Secure,
			expires:    exp,
			httpOnly:   c.HttpOnly,
			name:       c.Name,
			value:      c.Value,
		})
	}
}

// Cookies implements [http.CookieJar], returning cookies whose domain, path,
// secure flag, and expiry match `u`.
func (j *NetscapeCookieJar) Cookies(u *url.URL) []*http.Cookie {
	if j == nil || u == nil {
		return nil
	}
	host := strings.ToLower(u.Hostname())
	reqPath := cmp.Or(u.Path, "/")
	isSecure := strings.EqualFold(u.Scheme, "https")

	j.mu.Lock()
	defer j.mu.Unlock()
	nowUnix := j.nowUnixLocked()
	var out []*http.Cookie
	for _, sc := range j.entries {
		if sc.expires != 0 && sc.expires < nowUnix {
			continue
		}
		if sc.secure && !isSecure {
			continue
		}
		if sc.subdomains {
			if host != sc.domain && !strings.HasSuffix(host, "."+sc.domain) {
				continue
			}
		} else if host != sc.domain {
			continue
		}
		if !cookiePathMatches(reqPath, sc.path) {
			continue
		}
		out = append(out, &http.Cookie{
			Name:  sc.name,
			Value: sc.value,
		})
	}
	return out
}

func cookiePathMatches(reqPath, cookiePath string) bool {
	if reqPath == cookiePath {
		return true
	}
	if strings.HasPrefix(reqPath, cookiePath) {
		if strings.HasSuffix(cookiePath, "/") || reqPath[len(cookiePath)] == '/' {
			return true
		}
	}
	return false
}

// FormatNetscape serializes non-expired persistent and session cookies in
// 7-field Netscape format.
func (j *NetscapeCookieJar) FormatNetscape(now time.Time) []byte {
	if j == nil {
		return nil
	}
	nowUnix := now.Unix()
	j.mu.Lock()
	defer j.mu.Unlock()
	var buf bytes.Buffer
	buf.WriteString("# Netscape HTTP Cookie File\n")
	for _, sc := range j.entries {
		if sc.expires != 0 && sc.expires < nowUnix {
			continue
		}
		if sc.httpOnly {
			buf.WriteString("#HttpOnly_")
		}
		dom := sc.domain
		if sc.subdomains && !strings.HasPrefix(dom, ".") {
			dom = "." + dom
		}
		subFlag := "FALSE"
		if sc.subdomains {
			subFlag = "TRUE"
		}
		secFlag := "FALSE"
		if sc.secure {
			secFlag = "TRUE"
		}
		fmt.Fprintf(&buf, "%s\t%s\t%s\t%s\t%d\t%s\t%s\n",
			dom, subFlag, sc.path, secFlag, sc.expires, sc.name, sc.value)
	}
	return buf.Bytes()
}

// SaveIfEnabled writes `j` in Netscape format to its configured cookie file
// atomically via lockfile when `http.saveCookies` is true and `http.cookieFile`
// is non-empty.
func (j *NetscapeCookieJar) SaveIfEnabled(ctx context.Context, now time.Time) error {
	if ctx == nil {
		panic("config/remote: nil context.Context in NetscapeCookieJar.SaveIfEnabled is misuse")
	}
	if j == nil || !j.saveBack || j.filePath == "" {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(j.filePath), 0o700); err != nil {
		return err
	}
	lk, err := lockfile.Acquire(ctx, j.filePath, lockfile.AcquireOptions{
		Perm:      fsio.SharedPerm{},
		BaseMode:  0o600,
		WaitBound: 1000 * time.Millisecond,
	})
	if err != nil {
		return err
	}
	defer func() { _ = lk.Rollback() }()
	if _, err := lk.Write(j.FormatNetscape(now)); err != nil {
		return err
	}
	return lk.Commit(ctx)
}

// TranslatedHTTPSettings bundles the pure [transport.HTTPClientSettings],
// [transport.HTTPCarrierOptions], [static.FTPCarrierOptions], and optional
// [*NetscapeCookieJar] resolved for one caller-selected URL.
type TranslatedHTTPSettings struct {
	ClientSettings transport.HTTPClientSettings
	CarrierOptions transport.HTTPCarrierOptions
	FTPOptions     static.FTPCarrierOptions
	CookieJar      *NetscapeCookieJar
}

// TranslateHTTPSettingsOptions configures [TranslateHTTPSettings] using plain
// scalar fields paired with [DefaultTranslateHTTPSettingsOptions].
type TranslateHTTPSettingsOptions struct {
	AddressFamily       transport.AddressFamily
	AllowCleartextCreds bool
	Credentials         []credential.Source
	HostFiles           config.HostFileReader
	Events              transport.EventSink
}

// DefaultTranslateHTTPSettingsOptions returns zero-initialized
// [TranslateHTTPSettingsOptions] (`AddressFamilyAll`, `HostFiles == nil`).
func DefaultTranslateHTTPSettingsOptions() TranslateHTTPSettingsOptions {
	return TranslateHTTPSettingsOptions{}
}

// TranslateHTTPSettings resolves all URL-matched `http.*` keys, `remote.*`
// proxy overrides, and `GIT_*` / `*_proxy` environment overrides for the
// caller-selected `selectedURL` (never a redirect target, ignoring URL
// passwords and skipping non-normalizing configuration URL patterns).
func TranslateHTTPSettings(
	ctx context.Context,
	view *config.View,
	e hostpkg.Environment,
	rem *Config,
	selectedURL string,
	opts TranslateHTTPSettingsOptions,
) (TranslatedHTTPSettings, error) {
	if ctx == nil {
		panic("config/remote: nil context.Context in TranslateHTTPSettings is misuse")
	}
	if err := ctx.Err(); err != nil {
		return TranslatedHTTPSettings{}, err
	}

	out := TranslatedHTTPSettings{
		ClientSettings: transport.DefaultHTTPClientSettings(),
		CarrierOptions: transport.DefaultHTTPCarrierOptions(),
		FTPOptions:     static.DefaultFTPCarrierOptions(),
	}
	out.CarrierOptions.StaticFallback = static.NewHTTPFallbackHandler()
	out.ClientSettings.AddressFamily = opts.AddressFamily
	out.ClientSettings.AllowCleartextCreds = opts.AllowCleartextCreds
	out.ClientSettings.Clock = e.ObjectClock()
	out.FTPOptions.AllowCleartextCredentials = opts.AllowCleartextCreds

	normTarget, normErr := config.NormalizeURL(selectedURL)
	hasNormTarget := normErr == nil
	parsedTargetURL, _ := url.Parse(selectedURL)
	schemeLower := ""
	if parsedTargetURL != nil {
		schemeLower = strings.ToLower(parsedTargetURL.Scheme)
	}

	var (
		httpProxy            string
		hasHTTPProxy         bool
		proxyAuthRaw         string
		hasProxyAuth         bool
		proxySSLCert         string
		proxySSLKey          string
		proxySSLCAInfo       string
		proxySSLPwProtected  bool
		sslVerify            = true
		sslCAInfo            string
		sslCAPath            string
		sslCert              string
		sslKey               string
		sslCertTypeRaw       string
		sslKeyTypeRaw        string
		sslPwProtected       bool
		sslVersionRaw        string
		hasSSLVersion        bool
		sslCipherRaw         string
		hasSSLCipher         bool
		pinnedPubkeyPath     string
		sslBackend           string
		hasSchannelRevoke    bool
		hasSchannelUseCAInfo bool
		cookieFile           string
		hasCookieFile        bool
		saveCookies          bool
		rawResolutions       []string
		lowSpeedLimit        int64
		lowSpeedTimeSec      int64
		keepIdleSec          int64 = -1
		keepIntvlSec         int64 = -1
		keepCnt              int64 = -1
		minSessions          int64 = 1
	)

	pctx := e.PathContext()
	resolveCfgPath := func(entry config.Entry) (string, error) {
		p, present, pErr := entry.Path(ctx, pctx)
		if pErr != nil {
			return "", wrapConversionErr(entry.Key.String(), entry.Value, entry.Origin, pErr.Error(), pErr)
		}
		if !present || p == "" {
			return "", nil
		}
		if !filepath.IsAbs(p) && e.WorkingDir() != "" {
			p = filepath.Join(e.WorkingDir(), p)
		}
		return p, nil
	}

	if view != nil {
		bestByKey := make(map[string]urlpolicy.URLMatch)
		seenByKey := make(map[string]bool)

		entries, _ := view.Entries()
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return TranslatedHTTPSettings{}, err
			}
			if entry.Key.Section() != "http" {
				continue
			}
			var matched urlpolicy.URLMatch
			if entry.Key.HasSubsection() {
				if !hasNormTarget {
					continue
				}
				pat, pErr := config.NormalizeURLPattern(entry.Key.Subsection())
				if pErr != nil {
					// Skip configuration URL patterns that do not normalise.
					continue
				}
				var ok bool
				matched, ok = config.MatchURL(normTarget, pat)
				if !ok {
					continue
				}
			}
			varName := entry.Key.Name()
			if seenByKey[varName] && matched.Compare(bestByKey[varName]) < 0 {
				continue
			}
			seenByKey[varName] = true
			bestByKey[varName] = matched
			keyStr := entry.Key.String()

			switch varName {
			case "proxy":
				val, sErr := entry.StringValue()
				if sErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, sErr.Error(), sErr)
				}
				httpProxy = val
				hasHTTPProxy = true

			case "proxyauthmethod":
				val, sErr := entry.StringValue()
				if sErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, sErr.Error(), sErr)
				}
				proxyAuthRaw = val
				hasProxyAuth = true

			case "proxysslcert":
				p, pErr := resolveCfgPath(entry)
				if pErr != nil {
					return TranslatedHTTPSettings{}, pErr
				}
				proxySSLCert = p

			case "proxysslkey":
				p, pErr := resolveCfgPath(entry)
				if pErr != nil {
					return TranslatedHTTPSettings{}, pErr
				}
				proxySSLKey = p

			case "proxysslcainfo":
				p, pErr := resolveCfgPath(entry)
				if pErr != nil {
					return TranslatedHTTPSettings{}, pErr
				}
				proxySSLCAInfo = p

			case "proxysslcertpasswordprotected":
				b, bErr := entry.Bool()
				if bErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
				}
				proxySSLPwProtected = b

			case "sslverify":
				b, bErr := entry.Bool()
				if bErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
				}
				sslVerify = b

			case "sslcainfo":
				p, pErr := resolveCfgPath(entry)
				if pErr != nil {
					return TranslatedHTTPSettings{}, pErr
				}
				sslCAInfo = p

			case "sslcapath":
				p, pErr := resolveCfgPath(entry)
				if pErr != nil {
					return TranslatedHTTPSettings{}, pErr
				}
				sslCAPath = p

			case "sslcert":
				p, pErr := resolveCfgPath(entry)
				if pErr != nil {
					return TranslatedHTTPSettings{}, pErr
				}
				sslCert = p

			case "sslkey":
				p, pErr := resolveCfgPath(entry)
				if pErr != nil {
					return TranslatedHTTPSettings{}, pErr
				}
				sslKey = p

			case "sslcerttype":
				val, sErr := entry.StringValue()
				if sErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, sErr.Error(), sErr)
				}
				sslCertTypeRaw = val

			case "sslkeytype":
				val, sErr := entry.StringValue()
				if sErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, sErr.Error(), sErr)
				}
				sslKeyTypeRaw = val

			case "sslcertpasswordprotected":
				b, bErr := entry.Bool()
				if bErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
				}
				sslPwProtected = b

			case "sslversion":
				val, sErr := entry.StringValue()
				if sErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, sErr.Error(), sErr)
				}
				sslVersionRaw = val
				hasSSLVersion = true

			case "sslcipherlist":
				val, sErr := entry.StringValue()
				if sErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, sErr.Error(), sErr)
				}
				sslCipherRaw = val
				hasSSLCipher = true

			case "pinnedpubkey":
				if !entry.Valueless && strings.HasPrefix(entry.Value, "sha256//") {
					pinnedPubkeyPath = entry.Value
				} else {
					p, pErr := resolveCfgPath(entry)
					if pErr != nil {
						return TranslatedHTTPSettings{}, pErr
					}
					pinnedPubkeyPath = p
				}

			case "sslbackend":
				val, sErr := entry.StringValue()
				if sErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, sErr.Error(), sErr)
				}
				sslBackend = val

			case "schannelcheckrevoke":
				if _, bErr := entry.Bool(); bErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
				}
				hasSchannelRevoke = true

			case "schannelusesslcainfo":
				if _, bErr := entry.Bool(); bErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
				}
				hasSchannelUseCAInfo = true

			case "version":
				val, sErr := entry.StringValue()
				if sErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, sErr.Error(), sErr)
				}
				switch val {
				case "", "HTTP/1.1":
					if val == "HTTP/1.1" {
						out.ClientSettings.HTTPVersion = transport.HTTPVersion11
					} else {
						out.ClientSettings.HTTPVersion = transport.HTTPVersionDefault
					}
				case "HTTP/2":
					out.ClientSettings.HTTPVersion = transport.HTTPVersion2
				default:
					out.ClientSettings.HTTPVersion = transport.HTTPVersionDefault
					emitNotice(opts.Events, "http.version", fmt.Sprintf("warning: unsupported http.version %q; using default\n", val))
				}

			case "extraheader":
				if entry.Valueless {
					return TranslatedHTTPSettings{}, &InvalidConfigError{Key: keyStr, Origin: entry.Origin, Reason: "http.extraHeader requires a value"}
				}
				val, sErr := entry.StringValue()
				if sErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, sErr.Error(), sErr)
				}
				if val == "" {
					out.ClientSettings.ExtraHeaders = nil
				} else {
					if strings.ContainsAny(val, "\r\n\x00") {
						return TranslatedHTTPSettings{}, &InvalidConfigError{
							Key:    keyStr,
							Origin: entry.Origin,
							Reason: "http.extraHeader must not contain CR, LF, or NUL",
						}
					}
					hdrName, _, hasColon := strings.Cut(val, ":")
					if !hasColon || strings.TrimSpace(hdrName) == "" {
						return TranslatedHTTPSettings{}, &InvalidConfigError{
							Key:    keyStr,
							Origin: entry.Origin,
							Reason: "http.extraHeader must have 'Name: value' syntax",
						}
					}
					out.ClientSettings.ExtraHeaders = append(out.ClientSettings.ExtraHeaders, val)
				}

			case "cookiefile":
				if !entry.Valueless && entry.Value == "" {
					cookieFile = ""
					hasCookieFile = true
				} else {
					p, pErr := resolveCfgPath(entry)
					if pErr != nil {
						return TranslatedHTTPSettings{}, pErr
					}
					cookieFile = p
					hasCookieFile = true
				}

			case "savecookies":
				b, bErr := entry.Bool()
				if bErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
				}
				saveCookies = b

			case "useragent":
				val, sErr := entry.StringValue()
				if sErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, sErr.Error(), sErr)
				}
				if val != "" {
					out.ClientSettings.UserAgent = val
				}

			case "postbuffer":
				v, iErr := entry.Int64()
				if iErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, iErr.Error(), iErr)
				}
				if v < transport.MinHTTPPostBuffer {
					emitNotice(opts.Events, "http.postBuffer", fmt.Sprintf("warning: raising http.postBuffer=%d to minimum %d\n", v, transport.MinHTTPPostBuffer))
					v = transport.MinHTTPPostBuffer
				}
				out.ClientSettings.PostBuffer = v

			case "lowspeedlimit":
				v, iErr := entry.Int64()
				if iErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, iErr.Error(), iErr)
				}
				lowSpeedLimit = v

			case "lowspeedtime":
				v, iErr := entry.Int64()
				if iErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, iErr.Error(), iErr)
				}
				lowSpeedTimeSec = v

			case "keepaliveidle":
				v, iErr := entry.Int64()
				if iErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, iErr.Error(), iErr)
				}
				keepIdleSec = v

			case "keepaliveinterval":
				v, iErr := entry.Int64()
				if iErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, iErr.Error(), iErr)
				}
				keepIntvlSec = v

			case "keepalivecount":
				v, iErr := entry.Int64()
				if iErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, iErr.Error(), iErr)
				}
				keepCnt = v

			case "maxretries":
				v, iErr := entry.Int64()
				if iErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, iErr.Error(), iErr)
				}
				out.ClientSettings.MaxRetries = int(v)

			case "retryafter":
				v, iErr := entry.Int64()
				if iErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, iErr.Error(), iErr)
				}
				out.ClientSettings.RetryAfter = time.Duration(v) * time.Second

			case "maxretrytime":
				v, iErr := entry.Int64()
				if iErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, iErr.Error(), iErr)
				}
				out.ClientSettings.MaxRetryTime = time.Duration(v) * time.Second

			case "maxrequests":
				v, iErr := entry.Int64()
				if iErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, iErr.Error(), iErr)
				}
				if v < 1 {
					v = transport.DefaultHTTPMaxConcurrentRequests
				}
				out.ClientSettings.MaxConcurrentRequests = int(v)

			case "minsessions":
				v, iErr := entry.Int64()
				if iErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, iErr.Error(), iErr)
				}
				if v > 1 {
					v = 1
				}
				minSessions = v

			case "proactiveauth":
				val, sErr := entry.StringValue()
				if sErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, sErr.Error(), sErr)
				}
				switch strings.ToLower(strings.TrimSpace(val)) {
				case "", "none":
					out.ClientSettings.ProactiveAuth = transport.ProactiveAuthNone
				case "basic":
					out.ClientSettings.ProactiveAuth = transport.ProactiveAuthBasic
				case "auto":
					out.ClientSettings.ProactiveAuth = transport.ProactiveAuthAuto
				default:
					out.ClientSettings.ProactiveAuth = transport.ProactiveAuthNone
					emitNotice(opts.Events, "http.proactiveAuth", fmt.Sprintf("warning: unknown http.proactiveAuth %q; using none\n", val))
				}

			case "emptyauth":
				b, bErr := entry.Bool()
				if bErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
				}
				out.ClientSettings.EmptyAuth = b

			case "delegation":
				val, sErr := entry.StringValue()
				if sErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, sErr.Error(), sErr)
				}
				switch strings.ToLower(strings.TrimSpace(val)) {
				case "":
					out.ClientSettings.GSSAPIDelegation = transport.GSSAPIDelegationDefault
				case "none":
					out.ClientSettings.GSSAPIDelegation = transport.GSSAPIDelegationNone
				case "policy":
					out.ClientSettings.GSSAPIDelegation = transport.GSSAPIDelegationPolicy
				case "always":
					out.ClientSettings.GSSAPIDelegation = transport.GSSAPIDelegationAlways
				default:
					out.ClientSettings.GSSAPIDelegation = transport.GSSAPIDelegationDefault
					emitNotice(opts.Events, "http.delegation", fmt.Sprintf("warning: unknown http.delegation %q; using default\n", val))
				}

			case "curloptresolve":
				if entry.Valueless {
					return TranslatedHTTPSettings{}, &InvalidConfigError{Key: keyStr, Origin: entry.Origin, Reason: "http.curloptResolve requires a value"}
				}
				val, sErr := entry.StringValue()
				if sErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, sErr.Error(), sErr)
				}
				if val == "" {
					rawResolutions = nil
				} else {
					rawResolutions = append(rawResolutions, val)
				}

			case "followredirects":
				if !entry.Valueless && entry.Value == "initial" {
					out.CarrierOptions.FollowRedirects = transport.RedirectInitial
					out.FTPOptions.FollowRedirects = transport.RedirectInitial
				} else {
					b, bErr := entry.Bool()
					if bErr != nil {
						return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
					}
					if b {
						out.CarrierOptions.FollowRedirects = transport.RedirectAlways
						out.FTPOptions.FollowRedirects = transport.RedirectAlways
					} else {
						out.CarrierOptions.FollowRedirects = transport.RedirectNever
						out.FTPOptions.FollowRedirects = transport.RedirectNever
					}
				}

			case "noepsv":
				b, bErr := entry.Bool()
				if bErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
				}
				out.FTPOptions.DisableEPSV = b

			case "ssltry":
				b, bErr := entry.Bool()
				if bErr != nil {
					return TranslatedHTTPSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
				}
				out.FTPOptions.TryExplicitTLS = b
			}
		}
	}

	// TLS backend notices.
	if sslBackend != "" || hasSchannelRevoke || hasSchannelUseCAInfo {
		emitNotice(opts.Events, "tls-backend", "notice: using built-in Go crypto/tls implementation; http.sslCAInfo remains in effect\n")
	}

	// Proxy address precedence.
	if rem != nil && rem.HasProxy {
		out.ClientSettings.ProxyAddress = rem.Proxy
	} else if hasHTTPProxy {
		out.ClientSettings.ProxyAddress = httpProxy
	} else {
		var envProxy string
		if schemeLower == "https" {
			if v, ok := e.LookupEnv("https_proxy"); ok {
				envProxy = v
			} else if v, ok := e.LookupEnv("HTTPS_PROXY"); ok {
				envProxy = v
			} else if v, ok := e.LookupEnv("all_proxy"); ok {
				envProxy = v
			} else if v, ok := e.LookupEnv("ALL_PROXY"); ok {
				envProxy = v
			}
		} else {
			if v, ok := e.LookupEnv("http_proxy"); ok {
				envProxy = v
			} else if v, ok := e.LookupEnv("all_proxy"); ok {
				envProxy = v
			} else if v, ok := e.LookupEnv("ALL_PROXY"); ok {
				envProxy = v
			}
		}
		out.ClientSettings.ProxyAddress = envProxy
	}
	if np, ok := e.LookupEnv("no_proxy"); ok {
		out.ClientSettings.NoProxy = np
	} else if np, ok := e.LookupEnv("NO_PROXY"); ok {
		out.ClientSettings.NoProxy = np
	}

	// Proxy auth precedence.
	effectiveProxyAuth := ""
	if envPA, ok := e.LookupEnv("GIT_HTTP_PROXY_AUTHMETHOD"); ok {
		effectiveProxyAuth = envPA
	} else if rem != nil && rem.HasProxyAuthMethod {
		effectiveProxyAuth = rem.ProxyAuthMethod
	} else if hasProxyAuth {
		effectiveProxyAuth = proxyAuthRaw
	}
	switch strings.ToLower(strings.TrimSpace(effectiveProxyAuth)) {
	case "", "anyauth":
		out.ClientSettings.ProxyAuthMethod = transport.ProxyAuthAny
	case "basic":
		out.ClientSettings.ProxyAuthMethod = transport.ProxyAuthBasic
	case "digest":
		out.ClientSettings.ProxyAuthMethod = transport.ProxyAuthDigest
	case "negotiate":
		out.ClientSettings.ProxyAuthMethod = transport.ProxyAuthNegotiate
	case "ntlm":
		out.ClientSettings.ProxyAuthMethod = transport.ProxyAuthNTLM
	default:
		out.ClientSettings.ProxyAuthMethod = transport.ProxyAuthAny
		emitNotice(opts.Events, "http.proxyAuthMethod", fmt.Sprintf("warning: unknown proxyAuthMethod %q; using anyauth\n", effectiveProxyAuth))
	}

	// Proxy TLS overrides.
	if v, ok := e.LookupEnv("GIT_PROXY_SSL_CERT"); ok {
		proxySSLCert = v
	}
	if v, ok := e.LookupEnv("GIT_PROXY_SSL_KEY"); ok {
		proxySSLKey = v
	}
	if v, ok := e.LookupEnv("GIT_PROXY_SSL_CAINFO"); ok {
		proxySSLCAInfo = v
	}
	if _, ok := e.LookupEnv("GIT_PROXY_SSL_CERT_PASSWORD_PROTECTED"); ok {
		proxySSLPwProtected = true
	}
	if out.ClientSettings.ProxyAddress != "" {
		pa, pErr := transport.ParseProxyAddress(out.ClientSettings.ProxyAddress)
		if pErr != nil {
			return TranslatedHTTPSettings{}, pErr
		}
		if strings.HasPrefix(strings.ToLower(out.ClientSettings.ProxyAddress), "https://") {
			if proxySSLCAInfo != "" {
				pool, cErr := loadCertPoolFromFilesAndDirs(ctx, opts.HostFiles, proxySSLCAInfo, "")
				if cErr != nil {
					return TranslatedHTTPSettings{}, cErr
				}
				out.ClientSettings.ProxyRootCAs = pool
			}
			if proxySSLCert != "" {
				tlsCert, _, lErr := LoadTLSClientCertificateWithHostFiles(ctx, proxySSLCert, proxySSLKey, credential.CertPEM, credential.KeyPEM, proxySSLPwProtected, opts.Credentials, e.Now(), opts.HostFiles)
				if lErr != nil {
					return TranslatedHTTPSettings{}, lErr
				}
				out.ClientSettings.ProxyClientCertificates = []tls.Certificate{tlsCert}
			}
		}
		_ = pa
	}

	// Peer TLS verification, CA roots, and client certificates.
	if noVer, ok := e.LookupEnv("GIT_SSL_NO_VERIFY"); ok {
		b, bErr := parseEnvConfigBool("GIT_SSL_NO_VERIFY", noVer)
		if bErr != nil {
			return TranslatedHTTPSettings{}, bErr
		}
		if b {
			sslVerify = false
		}
	}
	out.ClientSettings.InsecureSkipVerify = !sslVerify
	if v, ok := e.LookupEnv("GIT_SSL_CAINFO"); ok {
		sslCAInfo = v
	}
	if v, ok := e.LookupEnv("GIT_SSL_CAPATH"); ok {
		sslCAPath = v
	}
	if sslCAInfo != "" || sslCAPath != "" {
		pool, cErr := loadCertPoolFromFilesAndDirs(ctx, opts.HostFiles, sslCAInfo, sslCAPath)
		if cErr != nil {
			return TranslatedHTTPSettings{}, cErr
		}
		out.ClientSettings.RootCAs = pool
	}
	if v, ok := e.LookupEnv("GIT_SSL_CERT"); ok {
		sslCert = v
	}
	if v, ok := e.LookupEnv("GIT_SSL_KEY"); ok {
		sslKey = v
	}
	if v, ok := e.LookupEnv("GIT_SSL_CERT_TYPE"); ok {
		sslCertTypeRaw = v
	}
	if v, ok := e.LookupEnv("GIT_SSL_KEY_TYPE"); ok {
		sslKeyTypeRaw = v
	}
	if _, ok := e.LookupEnv("GIT_SSL_CERT_PASSWORD_PROTECTED"); ok && schemeLower == "https" {
		sslPwProtected = true
	}
	certEnc, cTypeErr := parseCertEncoding(sslCertTypeRaw)
	if cTypeErr != nil {
		return TranslatedHTTPSettings{}, cTypeErr
	}
	keyEnc, kTypeErr := parseKeyEncoding(sslKeyTypeRaw)
	if kTypeErr != nil {
		return TranslatedHTTPSettings{}, kTypeErr
	}
	if sslCert != "" {
		tlsCert, _, lErr := LoadTLSClientCertificateWithHostFiles(ctx, sslCert, sslKey, certEnc, keyEnc, sslPwProtected, opts.Credentials, e.Now(), opts.HostFiles)
		if lErr != nil {
			return TranslatedHTTPSettings{}, lErr
		}
		out.ClientSettings.ClientCertificates = []tls.Certificate{tlsCert}
	}

	// Minimum TLS version.
	if v, ok := e.LookupEnv("GIT_SSL_VERSION"); ok {
		sslVersionRaw = v
		hasSSLVersion = true
	}
	if hasSSLVersion {
		minVer, vErr := resolveTLSMinVersion(sslVersionRaw, opts.Events)
		if vErr != nil {
			return TranslatedHTTPSettings{}, vErr
		}
		out.ClientSettings.TLSMinVersion = minVer
	}

	// Cipher suites.
	if v, ok := e.LookupEnv("GIT_SSL_CIPHER_LIST"); ok {
		sslCipherRaw = v
		hasSSLCipher = true
	}
	if hasSSLCipher && sslCipherRaw != "" {
		suites, sErr := resolveCipherSuites(sslCipherRaw)
		if sErr != nil {
			return TranslatedHTTPSettings{}, sErr
		}
		out.ClientSettings.CipherSuites = suites
	}

	// Pinned public key.
	if pinnedPubkeyPath != "" {
		pinStr, pErr := resolvePinnedPubkey(ctx, opts.HostFiles, pinnedPubkeyPath)
		if pErr != nil {
			return TranslatedHTTPSettings{}, pErr
		}
		out.ClientSettings.PinnedPublicKey = pinStr
	}

	// Cookie jar.
	if hasCookieFile {
		var jar *NetscapeCookieJar
		if cookieFile == "" {
			jar = &NetscapeCookieJar{}
		} else {
			data, _, rErr := readRemoteHostFile(ctx, opts.HostFiles, "TranslateHTTPSettings", cookieFile)
			if rErr != nil {
				return TranslatedHTTPSettings{}, rErr
			}
			jar = ParseCookieFile(data, parsedTargetURL)
			jar.filePath = cookieFile
			jar.saveBack = saveCookies
		}
		jar.SetClock(e.Clock())
		out.CookieJar = jar
		out.ClientSettings.CookieJar = jar
	}

	// User-Agent, low-speed, keepalive, rate-limit, concurrency.
	if ua, ok := e.LookupEnv("GIT_HTTP_USER_AGENT"); ok && ua != "" {
		out.ClientSettings.UserAgent = ua
	}
	if v, ok := e.LookupEnv("GIT_HTTP_LOW_SPEED_LIMIT"); ok && v != "" {
		n, iErr := parseEnvConfigInt64("GIT_HTTP_LOW_SPEED_LIMIT", v)
		if iErr != nil {
			return TranslatedHTTPSettings{}, iErr
		}
		lowSpeedLimit = n
	}
	if v, ok := e.LookupEnv("GIT_HTTP_LOW_SPEED_TIME"); ok && v != "" {
		n, iErr := parseEnvConfigInt64("GIT_HTTP_LOW_SPEED_TIME", v)
		if iErr != nil {
			return TranslatedHTTPSettings{}, iErr
		}
		lowSpeedTimeSec = n
	}
	if lowSpeedLimit > 0 && lowSpeedTimeSec > 0 {
		out.ClientSettings.LowSpeedLimit = lowSpeedLimit
		out.ClientSettings.LowSpeedTime = time.Duration(lowSpeedTimeSec) * time.Second
	}

	if v, ok := e.LookupEnv("GIT_TCP_KEEPIDLE"); ok && v != "" {
		n, iErr := parseEnvConfigInt64("GIT_TCP_KEEPIDLE", v)
		if iErr != nil {
			return TranslatedHTTPSettings{}, iErr
		}
		keepIdleSec = n
	}
	if v, ok := e.LookupEnv("GIT_TCP_KEEPINTVL"); ok && v != "" {
		n, iErr := parseEnvConfigInt64("GIT_TCP_KEEPINTVL", v)
		if iErr != nil {
			return TranslatedHTTPSettings{}, iErr
		}
		keepIntvlSec = n
	}
	if v, ok := e.LookupEnv("GIT_TCP_KEEPCNT"); ok && v != "" {
		n, iErr := parseEnvConfigInt64("GIT_TCP_KEEPCNT", v)
		if iErr != nil {
			return TranslatedHTTPSettings{}, iErr
		}
		keepCnt = n
	}
	out.ClientSettings.EnableKeepAlive = true
	if keepIdleSec >= 0 {
		out.ClientSettings.KeepAliveIdle = time.Duration(keepIdleSec) * time.Second
	}
	if keepIntvlSec >= 0 {
		out.ClientSettings.KeepAliveInterval = time.Duration(keepIntvlSec) * time.Second
	}
	if keepCnt >= 0 {
		out.ClientSettings.KeepAliveCount = int(keepCnt)
	}

	if v, ok := e.LookupEnv("GIT_HTTP_MAX_RETRIES"); ok && v != "" {
		n, iErr := parseEnvConfigInt64("GIT_HTTP_MAX_RETRIES", v)
		if iErr != nil {
			return TranslatedHTTPSettings{}, iErr
		}
		out.ClientSettings.MaxRetries = int(n)
	}
	if v, ok := e.LookupEnv("GIT_HTTP_RETRY_AFTER"); ok && v != "" {
		n, iErr := parseEnvConfigInt64("GIT_HTTP_RETRY_AFTER", v)
		if iErr != nil {
			return TranslatedHTTPSettings{}, iErr
		}
		out.ClientSettings.RetryAfter = time.Duration(n) * time.Second
	}
	if v, ok := e.LookupEnv("GIT_HTTP_MAX_RETRY_TIME"); ok && v != "" {
		n, iErr := parseEnvConfigInt64("GIT_HTTP_MAX_RETRY_TIME", v)
		if iErr != nil {
			return TranslatedHTTPSettings{}, iErr
		}
		out.ClientSettings.MaxRetryTime = time.Duration(n) * time.Second
	}
	if v, ok := e.LookupEnv("GIT_HTTP_MAX_REQUESTS"); ok && v != "" {
		n, iErr := parseEnvConfigInt64("GIT_HTTP_MAX_REQUESTS", v)
		if iErr != nil {
			return TranslatedHTTPSettings{}, iErr
		}
		if n < 1 {
			n = transport.DefaultHTTPMaxConcurrentRequests
		}
		out.ClientSettings.MaxConcurrentRequests = int(n)
	}
	if minSessions > 0 {
		out.ClientSettings.MaxIdleConnsPerHost = int(minSessions)
	}

	// Host resolutions.
	pins, rErr := applyCurloptResolutions(rawResolutions)
	if rErr != nil {
		return TranslatedHTTPSettings{}, rErr
	}
	out.ClientSettings.HostResolutions = pins

	// Static HTTP & FTP settings.
	if rawSmart, ok := e.LookupEnv("GIT_SMART_HTTP"); ok {
		b, bErr := parseEnvConfigBool("GIT_SMART_HTTP", rawSmart)
		if bErr != nil {
			return TranslatedHTTPSettings{}, bErr
		}
		if !b {
			out.CarrierOptions.StaticMode = transport.HTTPStaticForced
		}
	}
	if rawNoEPSV, ok := e.LookupEnv("GIT_CURL_FTP_NO_EPSV"); ok {
		b, bErr := parseEnvConfigBool("GIT_CURL_FTP_NO_EPSV", rawNoEPSV)
		if bErr != nil {
			return TranslatedHTTPSettings{}, bErr
		}
		out.FTPOptions.DisableEPSV = b
	}
	if out.ClientSettings.InsecureSkipVerify || out.ClientSettings.RootCAs != nil || len(out.ClientSettings.ClientCertificates) > 0 {
		out.FTPOptions.TLSConfig = &tls.Config{
			InsecureSkipVerify: out.ClientSettings.InsecureSkipVerify,
			RootCAs:            out.ClientSettings.RootCAs,
			Certificates:       slices.Clone(out.ClientSettings.ClientCertificates),
		}
	}

	return out, nil
}

func parseCertEncoding(raw string) (credential.CertEncoding, error) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "", "PEM":
		return credential.CertPEM, nil
	case "DER":
		return credential.CertDER, nil
	case "P12":
		return credential.CertP12, nil
	default:
		return "", &credential.InvalidCredentialError{
			Phase:  credential.PhaseValidate,
			Field:  "sslCertType",
			Reason: fmt.Sprintf("unsupported sslCertType %q (want PEM, DER, or P12)", raw),
		}
	}
}

func parseKeyEncoding(raw string) (credential.KeyEncoding, error) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "", "PEM":
		return credential.KeyPEM, nil
	case "DER":
		return credential.KeyDER, nil
	case "ENG":
		return credential.KeyENG, nil
	default:
		return "", &credential.InvalidCredentialError{
			Phase:  credential.PhaseValidate,
			Field:  "sslKeyType",
			Reason: fmt.Sprintf("unsupported sslKeyType %q (want PEM, DER, or ENG)", raw),
		}
	}
}

func resolveTLSMinVersion(raw string, events transport.EventSink) (transport.TLSMinVersion, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "default":
		return transport.TLSVersionDefault, nil
	case "tlsv1", "tlsv1.0":
		return transport.TLSVersion10, nil
	case "tlsv1.1":
		return transport.TLSVersion11, nil
	case "tlsv1.2":
		return transport.TLSVersion12, nil
	case "tlsv1.3":
		return transport.TLSVersion13, nil
	case "sslv2":
		return transport.TLSVersionSSLv2, transport.NewCarrierFailureError("http", transport.ConversationStateless, "tls", "", "SSLv2 is refused", nil)
	case "sslv3":
		return transport.TLSVersionSSLv3, transport.NewCarrierFailureError("http", transport.ConversationStateless, "tls", "", "SSLv3 is refused", nil)
	default:
		emitNotice(events, "http.sslVersion", fmt.Sprintf("warning: unknown http.sslVersion %q; using default\n", raw))
		return transport.TLSVersionDefault, nil
	}
}

var openSSLCipherMap = map[string]uint16{
	"ECDHE-ECDSA-AES128-GCM-SHA256": tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
	"ECDHE-RSA-AES128-GCM-SHA256":   tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
	"ECDHE-ECDSA-AES256-GCM-SHA384": tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
	"ECDHE-RSA-AES256-GCM-SHA384":   tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
	"ECDHE-ECDSA-CHACHA20-POLY1305": tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
	"ECDHE-RSA-CHACHA20-POLY1305":   tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
	"ECDHE-ECDSA-AES128-SHA":        tls.TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA,
	"ECDHE-RSA-AES128-SHA":          tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA,
	"ECDHE-ECDSA-AES256-SHA":        tls.TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA,
	"ECDHE-RSA-AES256-SHA":          tls.TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA,
	"AES128-GCM-SHA256":             tls.TLS_RSA_WITH_AES_128_GCM_SHA256,
	"AES256-GCM-SHA384":             tls.TLS_RSA_WITH_AES_256_GCM_SHA384,
	"AES128-SHA":                    tls.TLS_RSA_WITH_AES_128_CBC_SHA,
	"AES256-SHA":                    tls.TLS_RSA_WITH_AES_256_CBC_SHA,
	"TLS_AES_128_GCM_SHA256":        tls.TLS_AES_128_GCM_SHA256,
	"TLS_AES_256_GCM_SHA384":        tls.TLS_AES_256_GCM_SHA384,
	"TLS_CHACHA20_POLY1305_SHA256":  tls.TLS_CHACHA20_POLY1305_SHA256,
}

func resolveCipherSuites(raw string) ([]uint16, error) {
	ianaByName := make(map[string]uint16)
	for _, cs := range tls.CipherSuites() {
		ianaByName[strings.ToUpper(cs.Name)] = cs.ID
	}
	for _, cs := range tls.InsecureCipherSuites() {
		ianaByName[strings.ToUpper(cs.Name)] = cs.ID
	}
	var out []uint16
	for tok := range strings.FieldsFuncSeq(raw, func(r rune) bool {
		return r == ':' || r == ',' || r == ' ' || r == '\t'
	}) {
		if tok == "" {
			continue
		}
		upper := strings.ToUpper(tok)
		if id, ok := openSSLCipherMap[upper]; ok {
			if !slices.Contains(out, id) {
				out = append(out, id)
			}
			continue
		}
		if id, ok := ianaByName[upper]; ok {
			if !slices.Contains(out, id) {
				out = append(out, id)
			}
		}
	}
	if len(out) == 0 {
		return nil, transport.NewCarrierFailureError("http", transport.ConversationStateless, "tls-ciphers", "", fmt.Sprintf("cipher list %q contains no recognized cipher suite", raw), nil)
	}
	return out, nil
}

func loadCertPoolFromFilesAndDirs(ctx context.Context, hostFiles config.HostFileReader, caInfo, caPath string) (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	added := false
	if caInfo != "" {
		pemBytes, found, err := readRemoteHostFile(ctx, hostFiles, "TranslateHTTPSettings", caInfo)
		if err != nil || !found {
			return nil, &credential.ServerUnverifiedError{
				Phase:  credential.PhaseVerify,
				Reason: fmt.Sprintf("failed reading sslCAInfo %q", caInfo),
			}
		}
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, &credential.ServerUnverifiedError{
				Phase:  credential.PhaseVerify,
				Reason: fmt.Sprintf("no PEM certificates found in sslCAInfo %q", caInfo),
			}
		}
		added = true
	}
	if caPath != "" {
		dirReader, ok := hostFiles.(config.HostDirReader)
		if !ok || dirReader == nil {
			return nil, &credential.ServerUnverifiedError{
				Phase:  credential.PhaseVerify,
				Reason: fmt.Sprintf("failed reading sslCAPath %q: host directory reader unavailable", caPath),
			}
		}
		names, found, err := dirReader.ReadHostDir(ctx, caPath)
		if err != nil || !found {
			return nil, &credential.ServerUnverifiedError{
				Phase:  credential.PhaseVerify,
				Reason: fmt.Sprintf("failed reading sslCAPath %q", caPath),
			}
		}
		for _, name := range names {
			pemBytes, found, rErr := readRemoteHostFile(ctx, hostFiles, "TranslateHTTPSettings", filepath.Join(caPath, name))
			if errors.Is(rErr, context.Canceled) || errors.Is(rErr, context.DeadlineExceeded) {
				return nil, rErr
			}
			if rErr == nil && found && pool.AppendCertsFromPEM(pemBytes) {
				added = true
			}
		}
	}
	if !added && caInfo != "" {
		return nil, &credential.ServerUnverifiedError{
			Phase:  credential.PhaseVerify,
			Reason: "no CA certificates loaded",
		}
	}
	return pool, nil
}

func resolvePinnedPubkey(ctx context.Context, hostFiles config.HostFileReader, val string) (string, error) {
	if strings.HasPrefix(val, "sha256//") {
		return val, nil
	}
	raw, found, err := readRemoteHostFile(ctx, hostFiles, "TranslateHTTPSettings", val)
	if err != nil || !found {
		return "", transport.NewCarrierFailureError("http", transport.ConversationStateless, "pinned-pubkey", "", fmt.Sprintf("failed reading http.pinnedPubkey %q", val), &credential.ServerUnverifiedError{
			Phase:  credential.PhaseVerify,
			Reason: "pinned public key file unreadable",
		})
	}
	if blk, _ := pem.Decode(raw); blk != nil {
		switch blk.Type {
		case "PUBLIC KEY":
			if _, pErr := x509.ParsePKIXPublicKey(blk.Bytes); pErr == nil {
				return transport.FormatPublicKeyPinDER(blk.Bytes), nil
			}
		case "CERTIFICATE":
			if cert, cErr := x509.ParseCertificate(blk.Bytes); cErr == nil {
				return transport.FormatPublicKeyPinDER(cert.RawSubjectPublicKeyInfo), nil
			}
		}
	}
	if _, pErr := x509.ParsePKIXPublicKey(raw); pErr == nil {
		return transport.FormatPublicKeyPinDER(raw), nil
	}
	if cert, cErr := x509.ParseCertificate(raw); cErr == nil {
		return transport.FormatPublicKeyPinDER(cert.RawSubjectPublicKeyInfo), nil
	}
	return "", transport.NewCarrierFailureError("http", transport.ConversationStateless, "pinned-pubkey", "", "unsupported http.pinnedPubkey file format", &credential.ServerUnverifiedError{
		Phase:  credential.PhaseVerify,
		Reason: "invalid pinned public key",
	})
}

func applyCurloptResolutions(entries []string) ([]transport.HostResolutionPin, error) {
	var pins []transport.HostResolutionPin
	for _, raw := range entries {
		isRemove := false
		rest := raw
		if strings.HasPrefix(rest, "-") {
			isRemove = true
			rest = rest[1:]
		} else if strings.HasPrefix(rest, "+") {
			rest = rest[1:]
		}
		host, port, addrList, ok := splitCurloptResolve(rest, isRemove)
		if !ok {
			return nil, &InvalidConfigError{
				Key:    "http.curloptResolve",
				Value:  raw,
				Reason: "malformed http.curloptResolve entry (want [+|-]host:port[:addr[,addr...]])",
			}
		}
		lowerHost := strings.ToLower(host)
		if isRemove {
			pins = slices.DeleteFunc(pins, func(p transport.HostResolutionPin) bool {
				return strings.EqualFold(p.Host, lowerHost) && p.Port == port
			})
			continue
		}
		replaced := false
		for i := range pins {
			if strings.EqualFold(pins[i].Host, lowerHost) && pins[i].Port == port {
				pins[i].Addresses = addrList
				replaced = true
				break
			}
		}
		if !replaced {
			pins = append(pins, transport.HostResolutionPin{
				Host:      lowerHost,
				Port:      port,
				Addresses: addrList,
			})
		}
	}
	return pins, nil
}

func splitCurloptResolve(s string, isRemove bool) (host string, port int, addrs []string, ok bool) {
	if s == "" {
		return "", 0, nil, false
	}
	var rest string
	if s[0] == '[' {
		endB := strings.IndexByte(s, ']')
		if endB <= 1 || endB+1 >= len(s) || s[endB+1] != ':' {
			return "", 0, nil, false
		}
		host = s[1:endB]
		rest = s[endB+2:]
	} else {
		colon := strings.IndexByte(s, ':')
		if colon <= 0 {
			return "", 0, nil, false
		}
		host = s[:colon]
		rest = s[colon+1:]
	}
	var portStr, addrRaw string
	if isRemove {
		portStr, _, _ = strings.Cut(rest, ":")
	} else {
		var hasColon bool
		portStr, addrRaw, hasColon = strings.Cut(rest, ":")
		if !hasColon || addrRaw == "" {
			return "", 0, nil, false
		}
	}
	p, err := strconv.Atoi(portStr)
	if err != nil || p < 1 || p > 65535 {
		return "", 0, nil, false
	}
	if !isRemove {
		for a := range strings.SplitSeq(addrRaw, ",") {
			a = strings.Trim(strings.TrimSpace(a), "[]")
			if a == "" {
				return "", 0, nil, false
			}
			addrs = append(addrs, a)
		}
		if len(addrs) == 0 {
			return "", 0, nil, false
		}
	}
	return host, p, addrs, true
}

// ResolveServiceProgram resolves an explicit remote service program ahead of
// `remote.<name>.uploadpack` or `remote.<name>.receivepack`, defaulting to
// `svc`'s standard program name (`git-upload-pack`, `git-receive-pack`, or
// `git-upload-archive`).
func ResolveServiceProgram(svc transport.Service, explicit string, rem *Config) string {
	if explicit != "" {
		return explicit
	}
	if rem != nil {
		switch svc {
		case transport.ServiceUploadPack:
			if rem.UploadPackProgram != "" {
				return rem.UploadPackProgram
			}
		case transport.ServiceReceivePack:
			if rem.ReceivePackProgram != "" {
				return rem.ReceivePackProgram
			}
		}
	}
	return string(svc)
}

// TranslateSSHProgramOptions resolves `GIT_SSH_COMMAND` > `core.sshCommand`
// (shell-dispatched), otherwise `GIT_SSH` > `"ssh"` (direct), and
// `GIT_SSH_VARIANT` > `ssh.variant` into pure [transport.SSHProgramOptions].
func TranslateSSHProgramOptions(
	view *config.View,
	e hostpkg.Environment,
	shellPath string,
	auth transport.ProgramAuthorizer,
	streamer transport.ProcessStreamer,
	baseEnv []string,
) (transport.SSHProgramOptions, error) {
	opts := transport.DefaultSSHProgramOptions()
	if baseEnv == nil {
		opts.BaseEnv = flattenEnvironment(e)
	} else {
		opts.BaseEnv = slices.Clone(baseEnv)
		if opts.BaseEnv == nil {
			opts.BaseEnv = []string{}
		}
	}
	opts.Authorizer = auth
	opts.Streamer = streamer

	var (
		cfgSSHCommand string
		hasCfgSSHCmd  bool
		cfgVariant    string
		hasCfgVariant bool
	)
	if view != nil {
		if ent, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "sshCommand"), config.SelectAllValues()); err != nil {
			return transport.SSHProgramOptions{}, err
		} else if ok {
			s, sErr := ent.StringValue()
			if sErr != nil {
				return transport.SSHProgramOptions{}, wrapConversionErr(ent.Key.String(), ent.Value, ent.Origin, sErr.Error(), sErr)
			}
			cfgSSHCommand = s
			hasCfgSSHCmd = true
		}
		if ent, ok, _, err := config.LookupEffective(*view, config.MustNewKey("ssh", "", "variant"), config.SelectAllValues()); err != nil {
			return transport.SSHProgramOptions{}, err
		} else if ok {
			s, sErr := ent.StringValue()
			if sErr != nil {
				return transport.SSHProgramOptions{}, wrapConversionErr(ent.Key.String(), ent.Value, ent.Origin, sErr.Error(), sErr)
			}
			cfgVariant = s
			hasCfgVariant = true
		}
	}

	if envCmd, ok := e.LookupEnv("GIT_SSH_COMMAND"); ok && envCmd != "" {
		prog, args, useShell := hostpkg.PrepareShellCommandPrefix(shellPath, envCmd)
		opts.Program = prog
		opts.BaseArgs = args
		opts.UseShell = useShell
	} else if hasCfgSSHCmd && cfgSSHCommand != "" {
		prog, args, useShell := hostpkg.PrepareShellCommandPrefix(shellPath, cfgSSHCommand)
		opts.Program = prog
		opts.BaseArgs = args
		opts.UseShell = useShell
	} else if envSSH, ok := e.LookupEnv("GIT_SSH"); ok && envSSH != "" {
		opts.Program = envSSH
		opts.BaseArgs = nil
		opts.UseShell = false
	}

	rawVar := ""
	if envVar, ok := e.LookupEnv("GIT_SSH_VARIANT"); ok {
		rawVar = envVar
	} else if hasCfgVariant {
		rawVar = cfgVariant
	}
	if rawVar != "" {
		v := transport.SSHVariant(strings.ToLower(strings.TrimSpace(rawVar)))
		if !v.Valid() {
			return transport.SSHProgramOptions{}, &InvalidConfigError{
				Key:    "ssh.variant",
				Value:  rawVar,
				Reason: fmt.Sprintf("unknown ssh variant %q", rawVar),
			}
		}
		opts.Variant = v
	}
	return opts, nil
}

// SelectGitProxyCommand selects the proxy command for `git://` host from
// `GIT_PROXY_COMMAND`, otherwise the first `core.gitProxy` entry read whose
// value has no ` for ` suffix or whose suffix after ` for ` equals `host` or is
// a dot-bounded suffix of `host` (`"none"` or `""` disables proxying).
func SelectGitProxyCommand(view *config.View, e hostpkg.Environment, host string) (programName string, baseArgs []string, err error) {
	if envProxy, ok := e.LookupEnv("GIT_PROXY_COMMAND"); ok {
		if envProxy == "" || envProxy == "none" {
			return "", nil, nil
		}
		if strings.HasPrefix(host, "-") {
			return "", nil, transport.NewCarrierFailureError("git", transport.ConversationStream, "git-proxy", host, "refusing git proxy target host beginning with '-'", nil)
		}
		return envProxy, nil, nil
	}
	if view == nil {
		return "", nil, nil
	}
	lowerHost := strings.ToLower(host)
	entries, _ := view.Entries()
	for _, entry := range entries {
		if entry.Key.Section() != "core" || entry.Key.HasSubsection() || entry.Key.Name() != "gitproxy" {
			continue
		}
		val, sErr := entry.StringValue()
		if sErr != nil {
			return "", nil, wrapConversionErr(entry.Key.String(), entry.Value, entry.Origin, sErr.Error(), sErr)
		}
		cmdPart := strings.TrimSpace(val)
		matched := true
		if idx := strings.LastIndex(val, " for "); idx >= 0 {
			cmdPart = strings.TrimSpace(val[:idx])
			suffix := strings.ToLower(strings.TrimSpace(val[idx+len(" for "):]))
			if suffix == "" {
				matched = false
			} else if strings.HasPrefix(suffix, ".") {
				matched = strings.HasSuffix(lowerHost, suffix) && len(lowerHost) > len(suffix)
			} else {
				matched = (lowerHost == suffix || strings.HasSuffix(lowerHost, "."+suffix))
			}
		}
		if !matched {
			continue
		}
		if cmdPart == "" || cmdPart == "none" {
			return "", nil, nil
		}
		if strings.HasPrefix(host, "-") {
			return "", nil, transport.NewCarrierFailureError("git", transport.ConversationStream, "git-proxy", host, "refusing git proxy target host beginning with '-'", nil)
		}
		return cmdPart, nil, nil
	}
	return "", nil, nil
}

// OpenFDCarrier resolves an `fd::in[,out][/label]` carrier using explicit
// caller-supplied `lookupFD` streams, refusing to touch ambient process file
// descriptors when `lookupFD` is nil and failing unavailable descriptors as
// [*transport.CarrierFailureError].
func OpenFDCarrier(lookupFD func(fd int, write bool) (io.ReadWriteCloser, bool, error)) transport.Carrier {
	return transport.NewFDResolverCarrier(transport.FDResolverFunc(func(_ context.Context, inFD, outFD int, bidir bool) (transport.FDStreamEndpoint, error) {
		resolveOne := func(fd int, write bool) (io.ReadWriteCloser, bool, error) {
			if lookupFD == nil {
				return nil, false, transport.NewCarrierFailureError("fd", transport.ConversationStream, "fd-address", fmt.Sprintf("fd::%d", fd), fmt.Sprintf("unavailable descriptor %d: no descriptor resolver supplied", fd), nil)
			}
			return lookupFD(fd, write)
		}

		inStream, ownIn, rErr := resolveOne(inFD, false)
		if rErr != nil {
			return transport.FDStreamEndpoint{}, rErr
		}
		var outStream io.ReadWriteCloser
		ownOut := false
		if bidir {
			outStream = inStream
		} else {
			outRWC, own2, oErr := resolveOne(outFD, true)
			if oErr != nil {
				if ownIn {
					_ = inStream.Close()
				}
				return transport.FDStreamEndpoint{}, oErr
			}
			outStream = outRWC
			ownOut = own2
		}

		var owned io.Closer
		switch {
		case ownIn && ownOut && !bidir:
			owned = multiCloser{inStream, outStream}
		case ownIn:
			owned = inStream
		case ownOut && !bidir:
			owned = outStream
		}
		var hc transport.HalfCloser
		if h, ok := outStream.(transport.HalfCloser); ok {
			hc = h
		} else if !bidir && ownOut {
			hc = halfCloseWriter{outStream}
		}
		return transport.FDStreamEndpoint{
			Reader:      inStream,
			Writer:      outStream,
			HalfCloser:  hc,
			OwnedCloser: owned,
		}, nil
	}))
}

type multiCloser struct {
	a, b io.Closer
}

func (m multiCloser) Close() error {
	errA := m.a.Close()
	errB := m.b.Close()
	return errors.Join(errA, errB)
}

type halfCloseWriter struct {
	c io.Closer
}

func (h halfCloseWriter) CloseWrite() error {
	return h.c.Close()
}

// LocalRemoteOptions configures [OpenLocalRemote] using plain scalar fields
// paired with [DefaultLocalRemoteOptions].
type LocalRemoteOptions struct {
	Environment    hostpkg.Environment
	ProtectedView  *config.View
	TrustChecker   hostpkg.TrustChecker
	URLPolicy      urlpolicy.Policy
	TreeSupplier   gitdir.TreeSupplier
	UseWireCarrier bool
	Events         transport.EventSink
}

// DefaultLocalRemoteOptions returns standard [LocalRemoteOptions] with
// ownership trust enforcement enabled and `OSTreeSupplier`.
func DefaultLocalRemoteOptions() LocalRemoteOptions {
	return LocalRemoteOptions{
		TreeSupplier: gitdir.OSTreeSupplier(fsio.SharedPerm{}),
	}
}

// LocalRemoteHandle holds an opened local-path or `file://` remote repository
// whose own `.git/config` program settings are never executed.
type LocalRemoteHandle struct {
	Repository *repository.Repository
	Peer       transport.Peer
	Carrier    transport.Carrier
}

// Close closes the underlying local repository.
func (h *LocalRemoteHandle) Close() error {
	if h == nil || h.Repository == nil {
		return nil
	}
	return gitdir.Close(h.Repository)
}

func resolveLocalRemoteCandidate(targetPath string, e hostpkg.Environment) (gitDir, gitFile, worktreeRoot string, isBare bool, err error) {
	if targetPath == "" || strings.IndexByte(targetPath, 0) >= 0 {
		return "", "", "", false, &repository.NoRepositoryError{Location: targetPath}
	}
	base := targetPath
	if strings.HasPrefix(base, "~") && (len(base) == 1 || base[1] == '/') {
		if home, ok := e.HomeDir(); ok && home != "" {
			if len(base) == 1 {
				base = home
			} else {
				base = filepath.Join(home, base[2:])
			}
		}
	}
	if !filepath.IsAbs(base) {
		wd := e.WorkingDir()
		if wd == "" {
			return "", "", "", false, &repository.NoRepositoryError{Location: targetPath}
		}
		base = filepath.Join(wd, base)
	}
	for len(base) > 1 && os.IsPathSeparator(base[len(base)-1]) {
		base = base[:len(base)-1]
	}

	for _, suffix := range []string{"/.git", "", ".git/.git", ".git"} {
		candPath := base + suffix
		targetDir, isDir, gfErr := gitdir.ReadGitFile(candPath)
		switch {
		case gfErr == nil && !isDir:
			commonDir, _, cErr := gitdir.ResolveCommonDir(targetDir)
			if cErr != nil {
				continue
			}
			ok, rErr := gitdir.IsRecognizedGitDir(targetDir, commonDir, filepath.Join(commonDir, "objects"))
			if rErr != nil {
				return "", "", "", false, rErr
			}
			if !ok {
				continue
			}
			wtRoot := filepath.Dir(candPath)
			return targetDir, candPath, wtRoot, false, nil

		case gfErr == nil && isDir:
			commonDir, _, cErr := gitdir.ResolveCommonDir(candPath)
			if cErr != nil {
				continue
			}
			ok, rErr := gitdir.IsRecognizedGitDir(candPath, commonDir, filepath.Join(commonDir, "objects"))
			if rErr != nil {
				return "", "", "", false, rErr
			}
			if !ok {
				continue
			}
			switch suffix {
			case "/.git":
				return candPath, "", base, false, nil
			case ".git/.git":
				return candPath, "", base + ".git", false, nil
			default:
				return candPath, "", "", true, nil
			}
		}
	}
	return "", "", "", false, &repository.NoRepositoryError{Location: targetPath}
}

// OpenLocalRemote opens a local-path or `file://` remote repository after:
//  1. Validating any `GIT_NAMESPACE` in `opts.Environment` BEFORE repository or
//     reference listing (failing invalid namespaces as
//     [*transport.InvalidServingPolicyError]);
//  2. Enforcing `opts.TrustChecker` (defaulting to [host.LikeGitOwnershipTrust])
//     on the recognized repository candidate BEFORE reading its repository
//     configuration, even when the remote path was supplied as an exact `.git`
//     or bare path;
//  3. Opening the repository purely via `gitdir.Open` with zero external
//     program hooks or helpers from the remote repository's own configuration.
func OpenLocalRemote(ctx context.Context, rawAddr string, opts LocalRemoteOptions) (*LocalRemoteHandle, error) {
	if ctx == nil {
		panic("config/remote: nil context.Context in OpenLocalRemote is misuse")
	}
	nsPrefix, err := resolveServingNamespacePrefix(opts.Environment.Getenv("GIT_NAMESPACE"))
	if err != nil {
		return nil, err
	}
	addr, err := transport.ParseAddress(rawAddr)
	if err != nil {
		return nil, err
	}
	if addr.Kind() != transport.AddressLocal {
		return nil, transport.NewCarrierFailureError("file", transport.ConversationUnknown, "open", rawAddr, "address is not a local path or file:// URL", nil)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	gitDirPath, gitFilePath, wtRoot, isBare, err := resolveLocalRemoteCandidate(addr.Path(), opts.Environment)
	if err != nil {
		return nil, err
	}

	checker := opts.TrustChecker
	if checker == nil {
		checker = hostpkg.LikeGitOwnershipTrust(hostpkg.OwnershipTrustOptions{
			Environment:   opts.Environment,
			ProtectedView: opts.ProtectedView,
		})
	}
	canonGitDir := fsio.CanonicalizeBestEffort(gitDirPath)
	var canonWT string
	if wtRoot != "" {
		canonWT = fsio.CanonicalizeBestEffort(wtRoot)
	}
	if err := checker.CheckTrust(ctx, hostpkg.CandidateRepo{
		Path:             cmp.Or(gitFilePath, canonGitDir),
		GitDir:           canonGitDir,
		WorktreeRoot:     canonWT,
		GitFile:          gitFilePath,
		StartingDir:      opts.Environment.WorkingDir(),
		IsBare:           isBare,
		InPlaceDiscovery: false,
	}); err != nil {
		return nil, err
	}

	openOpts := gitdir.DefaultOpenOptions()
	openOpts.TreeSupplier = opts.TreeSupplier
	openOpts.URLPolicy = opts.URLPolicy
	openOpts.Trust = func(tCtx context.Context, cand gitdir.Candidate) error {
		return checker.CheckTrust(tCtx, hostpkg.CandidateRepo{
			Path:             cand.Path,
			GitDir:           cand.GitDir,
			WorktreeRoot:     cand.WorktreeRoot,
			GitFile:          cand.GitFile,
			StartingDir:      cand.StartingDir,
			IsBare:           cand.IsBare,
			InPlaceDiscovery: cand.InPlaceDiscovery,
		})
	}
	if wtRoot != "" {
		openOpts.Resolve.StartingDir = wtRoot
	} else {
		openOpts.Resolve.NoImplicitWorktree = true
	}

	repo, err := gitdir.Open(ctx, cmp.Or(gitFilePath, gitDirPath), openOpts)
	if err != nil {
		return nil, err
	}

	objs := repo.Objects()
	refs := repo.References()
	var servedRefs transport.ReferenceSource = refs
	var upd reference.Updater = refs
	if nsPrefix != "" {
		pfx, nErr := namespace.NewPrefix(nsPrefix)
		if nErr != nil {
			_ = gitdir.Close(repo)
			return nil, &transport.InvalidServingPolicyError{
				Field:  "GIT_NAMESPACE",
				Value:  opts.Environment.Getenv("GIT_NAMESPACE"),
				Reason: nErr.Error(),
				Cause:  nErr,
			}
		}
		nsStore := namespace.Wrap(refs, pfx)
		servedRefs = nsStore
		upd = nsStore
	}
	var worktrees reference.CheckedOutWorktreeSource
	if gdReg, ok := gitdir.RegistryOf(repo); ok {
		worktrees = gdReg
	}

	upOpts := transport.DefaultUploadPackOptions()
	upOpts.Format = repo.Format()
	upOpts.Objects = objs
	upOpts.References = servedRefs
	upOpts.IDPolicy = transport.IDPolicyAnythingInStore
	upOpts.SparsePatternParser = wildmatch.PathPatternParser(wildmatch.DefaultPathPatternOptions())
	upOpts.Events = opts.Events

	rpOpts := transport.DefaultReceivePackOptions()
	rpOpts.Format = repo.Format()
	rpOpts.Objects = objs
	rpOpts.Persister = objs
	rpOpts.References = servedRefs
	rpOpts.AllReferences = refs
	rpOpts.Updater = upd
	rpOpts.IDPolicy = transport.IDPolicyAnythingInStore
	rpOpts.Events = opts.Events
	// Never attach pre-receive/update/proc-receive/packObjectsHook from the
	// remote's own config.

	uaOpts := archive.DefaultServeArchiveOptions()
	uaOpts.Format = repo.Format()
	uaOpts.Objects = objs
	uaOpts.References = servedRefs
	uaOpts.Clock = object.ClockFunc(opts.Environment.Clock())
	uaOpts.Events = opts.Events

	inProcCarrier := newLocalInProcessCarrier(upOpts, rpOpts, uaOpts)

	var peer transport.Peer
	if opts.UseWireCarrier {
		dOpts := transport.DefaultDialOptions()
		dOpts.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "file", Carrier: inProcCarrier})
		dOpts.SchemePolicy = transport.AllowAllSchemes()
		peer, err = transport.Dial(ctx, rawAddr, dOpts)
		if err != nil {
			_ = gitdir.Close(repo)
			return nil, err
		}
	} else {
		lpOpts := transport.DefaultLocalPeerOptions()
		lpOpts.Format = repo.Format()
		lpOpts.Objects = objs
		lpOpts.Persister = objs
		lpOpts.References = servedRefs
		lpOpts.AllReferences = refs
		lpOpts.Updater = upd
		lpOpts.Worktrees = worktrees
		lpOpts.SparsePatternParser = upOpts.SparsePatternParser
		lpOpts.Events = opts.Events
		peer, err = transport.Local(lpOpts)
		if err != nil {
			_ = gitdir.Close(repo)
			return nil, err
		}
	}

	return &LocalRemoteHandle{
		Repository: repo,
		Peer:       peer,
		Carrier:    inProcCarrier,
	}, nil
}

func newLocalInProcessCarrier(
	upOpts transport.UploadPackOptions,
	rpOpts transport.ReceivePackOptions,
	uaOpts archive.ServeArchiveOptions,
) transport.Carrier {
	return transport.NewInMemoryCarrier(transport.InMemoryDialerOptions{
		Mode:           transport.ConversationStream,
		OfferedVersion: transport.ProtocolV2,
		Format:         upOpts.Format,
		UploadPack:     upOpts,
		ReceivePack:    rpOpts,
		UploadArchive:  archive.NewServiceHandler(uaOpts, nil),
	})
}

// LikeGitCarrierSetOptions configures [BuildLikeGitCarrierSet] using plain
// scalar fields and explicit capabilities paired with
// [DefaultLikeGitCarrierSetOptions].
type LikeGitCarrierSetOptions struct {
	View                *config.View
	Environment         hostpkg.Environment
	Remote              *Config
	TargetURL           string
	AddressFamily       transport.AddressFamily
	AllowCleartextCreds bool
	Credentials         []credential.Source
	HostFiles           config.HostFileReader
	SSHHostKeyVerifier  tssh.HostKeyVerifier
	SSHAuthProvider     tssh.AuthProvider
	PreferInProcessSSH  bool
	ProgramAuthorizer   hostpkg.ProgramAuthorizer
	ProgramStreamer     hostpkg.ProgramStreamer
	HelperCarrier       remotehelper.CarrierOptions
	CustomCarriers      []transport.CarrierEntry
	FDLookup            func(fd int, write bool) (io.ReadWriteCloser, bool, error)
	LocalTrustChecker   hostpkg.TrustChecker
	TreeSupplier        gitdir.TreeSupplier
	Events              transport.EventSink
}

// DefaultLikeGitCarrierSetOptions returns standard [LikeGitCarrierSetOptions]
// with `OSTreeSupplier` for local remotes and host-file reading enabled via
// [file.AllowAnyPath].
func DefaultLikeGitCarrierSetOptions() LikeGitCarrierSetOptions {
	return LikeGitCarrierSetOptions{
		HostFiles:    file.NewHostFileReader(file.AllowAnyPath()),
		TreeSupplier: gitdir.OSTreeSupplier(fsio.SharedPerm{}),
	}
}

// BuildLikeGitCarrierSet constructs the compatibility [transport.CarrierSet]
// mapping `http`/`https` (with static fallback & WebDAV push), `ftp`/`ftps`,
// `ssh` (in-process when `PreferInProcessSSH` is set with `SSHHostKeyVerifier`,
// otherwise external SSH program), `git` (with `core.gitProxy` /
// `GIT_PROXY_COMMAND`), `file`, `ext`, `fd`, and the `remotehelper` fallback
// carrier for unknown schemes and `<helper>::` addresses — while applying
// `CustomCarriers` as explicit overrides that never fall back to spawning a
// remote helper on failure.
func BuildLikeGitCarrierSet(
	ctx context.Context,
	opts LikeGitCarrierSetOptions,
) (transport.CarrierSet, TranslatedHTTPSettings, error) {
	if ctx == nil {
		panic("config/remote: nil context.Context in BuildLikeGitCarrierSet is misuse")
	}
	if err := ctx.Err(); err != nil {
		return transport.CarrierSet{}, TranslatedHTTPSettings{}, err
	}

	tAuth := AdaptProgramAuthorizer(opts.ProgramAuthorizer, config.Origin{})
	tStreamer := AdaptProcessStreamer(opts.ProgramStreamer, config.Origin{})
	baseEnv := flattenEnvironment(opts.Environment)

	var httpTranslated TranslatedHTTPSettings
	if opts.TargetURL != "" && (strings.HasPrefix(strings.ToLower(opts.TargetURL), "http://") ||
		strings.HasPrefix(strings.ToLower(opts.TargetURL), "https://") ||
		strings.HasPrefix(strings.ToLower(opts.TargetURL), "ftp://") ||
		strings.HasPrefix(strings.ToLower(opts.TargetURL), "ftps://")) {
		var err error
		httpTranslated, err = TranslateHTTPSettings(ctx, opts.View, opts.Environment, opts.Remote, opts.TargetURL, TranslateHTTPSettingsOptions{
			AddressFamily:       opts.AddressFamily,
			AllowCleartextCreds: opts.AllowCleartextCreds,
			Credentials:         opts.Credentials,
			HostFiles:           opts.HostFiles,
			Events:              opts.Events,
		})
		if err != nil {
			return transport.CarrierSet{}, TranslatedHTTPSettings{}, err
		}
	} else {
		httpTranslated = TranslatedHTTPSettings{
			ClientSettings: transport.DefaultHTTPClientSettings(),
			CarrierOptions: transport.DefaultHTTPCarrierOptions(),
			FTPOptions:     static.DefaultFTPCarrierOptions(),
		}
		httpTranslated.CarrierOptions.StaticFallback = static.NewHTTPFallbackHandler()
		httpTranslated.ClientSettings.AddressFamily = opts.AddressFamily
		httpTranslated.ClientSettings.AllowCleartextCreds = opts.AllowCleartextCreds
		httpTranslated.ClientSettings.Clock = opts.Environment.ObjectClock()
		httpTranslated.FTPOptions.AllowCleartextCredentials = opts.AllowCleartextCreds
	}

	httpCarrier, err := transport.NewHTTPCarrierFromSettings(httpTranslated.ClientSettings, httpTranslated.CarrierOptions)
	if err != nil {
		return transport.CarrierSet{}, TranslatedHTTPSettings{}, err
	}
	ftpCarrier := static.NewFTPCarrier(httpTranslated.FTPOptions)

	var sshCarrier transport.Carrier
	if opts.PreferInProcessSSH {
		sshOpts := tssh.DefaultCarrierOptions()
		sshOpts.HostKeyVerifier = opts.SSHHostKeyVerifier
		sshOpts.Auth = opts.SSHAuthProvider
		if sshOpts.Auth == nil {
			sshOpts.Auth = tssh.ChainAuthProviders(
				tssh.CredentialAuthProvider("git"),
				NewDefaultSSHAuthProvider(opts.Environment, opts.HostFiles),
			)
		}
		sshCarrier = tssh.NewCarrier(sshOpts)
	} else {
		sshProgOpts, sErr := TranslateSSHProgramOptions(opts.View, opts.Environment, "/bin/sh", tAuth, tStreamer, baseEnv)
		if sErr != nil {
			return transport.CarrierSet{}, TranslatedHTTPSettings{}, sErr
		}
		sshCarrier = transport.NewSSHProgramCarrier(sshProgOpts)
	}

	gitCarrier := transport.CarrierFunc(func(cCtx context.Context, req transport.ServiceRequest) (transport.Conversation, error) {
		proxyProg, proxyArgs, pErr := SelectGitProxyCommand(opts.View, opts.Environment, req.Address.Host())
		if pErr != nil {
			return nil, pErr
		}
		return transport.NewGitTCPCarrier(transport.GitTCPOptions{
			ProxyProgram: proxyProg,
			ProxyArgs:    proxyArgs,
			ProxyEnv:     baseEnv,
			Authorizer:   tAuth,
			Streamer:     tStreamer,
		}).Open(cCtx, req)
	})

	fileCarrier := transport.CarrierFunc(func(cCtx context.Context, req transport.ServiceRequest) (transport.Conversation, error) {
		h, oErr := OpenLocalRemote(cCtx, req.Address.Raw(), LocalRemoteOptions{
			Environment:    opts.Environment,
			ProtectedView:  opts.View,
			TrustChecker:   opts.LocalTrustChecker,
			URLPolicy:      req.URLPolicy,
			TreeSupplier:   cmp.Or(opts.TreeSupplier, gitdir.OSTreeSupplier(fsio.SharedPerm{})),
			UseWireCarrier: true,
			Events:         req.Events,
		})
		if oErr != nil {
			return nil, oErr
		}
		conv, cErr := h.Carrier.Open(cCtx, req)
		if cErr != nil {
			_ = h.Close()
			return nil, cErr
		}
		return &closingLocalConversation{Conversation: conv, handle: h}, nil
	})

	extCarrier := transport.NewExtCarrier(transport.ExtCarrierOptions{
		BaseEnv:    baseEnv,
		Authorizer: tAuth,
		Streamer:   tStreamer,
	})
	fdCarrier := OpenFDCarrier(opts.FDLookup)

	helperOpts := opts.HelperCarrier
	if helperOpts.Authorizer == nil {
		helperOpts.Authorizer = tAuth
	}
	if helperOpts.Streamer == nil {
		helperOpts.Streamer = tStreamer
	}
	if helperOpts.BaseEnv == nil {
		helperOpts.BaseEnv = baseEnv
	}
	if opts.Remote != nil && helperOpts.RemoteName == "" {
		helperOpts.RemoteName = opts.Remote.Name
	}
	helperFallback := remotehelper.NewCarrier(helperOpts)

	set := transport.NewCarrierSet(
		transport.CarrierEntry{Name: "http", Carrier: httpCarrier},
		transport.CarrierEntry{Name: "https", Carrier: httpCarrier},
		transport.CarrierEntry{Name: "ftp", Carrier: ftpCarrier},
		transport.CarrierEntry{Name: "ftps", Carrier: ftpCarrier},
		transport.CarrierEntry{Name: "ssh", Carrier: sshCarrier},
		transport.CarrierEntry{Name: "git", Carrier: gitCarrier},
		transport.CarrierEntry{Name: "file", Carrier: fileCarrier},
		transport.CarrierEntry{Name: "ext", Carrier: extCarrier},
		transport.CarrierEntry{Name: "fd", Carrier: fdCarrier},
	).WithFallbackHelper(helperFallback)

	// Apply caller-supplied custom carriers LAST so they override built-in or
	// helper entries and never fall back to spawning a helper on failure.
	for _, entry := range opts.CustomCarriers {
		set = set.WithCarrier(entry.Name, entry.Carrier)
	}
	return set, httpTranslated, nil
}

type closingLocalConversation struct {
	transport.Conversation
	handle *LocalRemoteHandle
	once   sync.Once
}

func (c *closingLocalConversation) Close() error {
	err := c.Conversation.Close()
	c.once.Do(func() {
		_ = c.handle.Close()
	})
	return err
}

func flattenEnvironment(e hostpkg.Environment) []string {
	return e.Environ()
}
