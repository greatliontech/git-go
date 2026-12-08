package credential

import (
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
)

// Destination identifies the normalized `(scheme, host, effectivePort)` origin
// and optional repository path to which a [Credential] is bound.
type Destination struct {
	scheme string
	host   string
	port   uint16
	path   string
}

// DefaultPortForScheme returns the standard default TCP port for known Git/HTTP
// transport schemes, or `(0, false)` when scheme has no standard default port.
func DefaultPortForScheme(scheme string) (uint16, bool) {
	switch strings.ToLower(strings.TrimSpace(scheme)) {
	case "http", "ws":
		return 80, true
	case "https", "wss":
		return 443, true
	case "ssh", "sftp":
		return 22, true
	case "git":
		return 9418, true
	case "ftp":
		return 21, true
	case "ftps":
		return 990, true
	default:
		return 0, false
	}
}

// IsEncryptedScheme reports whether scheme provides transport-layer encryption
// by default (`https`, `ssh`, `ftps`, `sftp`, `wss`, or local `cert`) for
// cleartext credential enforcement.
func IsEncryptedScheme(scheme string) bool {
	switch strings.ToLower(strings.TrimSpace(scheme)) {
	case "https", "ssh", "ftps", "sftp", "wss", "cert":
		return true
	default:
		return false
	}
}

// NewDestination validates and normalizes a [Destination] from `(scheme,
// hostPort, path)`.
//
// Scheme `cert` or `file` permits an empty host when `path` names the resource
// path; network schemes require a non-empty host.
func NewDestination(scheme, hostPort, path string) (Destination, error) {
	if hasControlByte(scheme) || hasControlByte(hostPort) || hasControlByte(path) {
		return Destination{}, &InvalidCredentialError{
			Phase:  PhaseValidate,
			Field:  "destination",
			Reason: "destination component contains ASCII control bytes",
		}
	}
	normScheme := strings.ToLower(strings.TrimSpace(scheme))
	if normScheme == "" || !isValidScheme(normScheme) {
		return Destination{}, &InvalidCredentialError{
			Phase:  PhaseValidate,
			Field:  "protocol",
			Reason: "invalid destination scheme",
		}
	}

	rawHost := strings.TrimSpace(hostPort)
	normPath := strings.Trim(path, "/")
	var normHost string
	var port uint16

	if rawHost == "" {
		if normScheme != "cert" && normScheme != "file" {
			return Destination{}, &InvalidCredentialError{
				Phase:  PhaseValidate,
				Field:  "host",
				Reason: "destination host is required",
			}
		}
		if normPath == "" {
			return Destination{}, &InvalidCredentialError{
				Phase:  PhaseValidate,
				Field:  "path",
				Reason: "hostless cert or file destination requires a non-empty resource path",
			}
		}
	} else {
		if hasInvalidHostByte(rawHost) {
			return Destination{}, &InvalidCredentialError{
				Phase:  PhaseValidate,
				Field:  "host",
				Reason: "destination host contains userinfo, whitespace, or path/query delimiters",
			}
		}
		h, pStr, hasPort, isBracketed, errReason := splitHostOptionalPort(rawHost)
		if errReason != "" {
			return Destination{}, &InvalidCredentialError{
				Phase:  PhaseValidate,
				Field:  "host",
				Reason: errReason,
			}
		}
		if h == "" {
			return Destination{}, &InvalidCredentialError{
				Phase:  PhaseValidate,
				Field:  "host",
				Reason: "destination host is empty",
			}
		}
		var hostOK bool
		normHost, hostOK = normalizeAndValidateHost(h, isBracketed)
		if !hostOK {
			return Destination{}, &InvalidCredentialError{
				Phase:  PhaseValidate,
				Field:  "host",
				Reason: "invalid destination host literal",
			}
		}
		if hasPort && pStr != "" {
			pv, pErr := strconv.ParseUint(pStr, 10, 16)
			if pErr != nil || pv == 0 {
				return Destination{}, &InvalidCredentialError{
					Phase:  PhaseValidate,
					Field:  "port",
					Reason: "invalid destination TCP port",
				}
			}
			port = uint16(pv)
		} else if defPort, hasDef := DefaultPortForScheme(normScheme); hasDef {
			port = defPort
		}
	}

	return Destination{
		scheme: normScheme,
		host:   normHost,
		port:   port,
		path:   normPath,
	}, nil
}

func isCompleteBasicMaterial(scheme, host, path, username, password string) bool {
	if password == "" {
		return false
	}
	if username != "" {
		return true
	}
	return scheme == "cert" && host == "" && path != ""
}

// ParseURL parses rawURL into a normalized hierarchical [Destination],
// extracting any embedded URL userinfo as an optional `(username, password,
// hasPassword)` candidate and returning a sanitized URL string with userinfo
// stripped.
func ParseURL(rawURL string) (dest Destination, username string, password string, hasPassword bool, cleanURL string, err error) {
	if hasControlByte(rawURL) {
		return Destination{}, "", "", false, "", &InvalidCredentialError{
			Phase:  PhaseValidate,
			Field:  "url",
			Reason: "URL contains ASCII control bytes",
		}
	}
	u, parseErr := url.Parse(rawURL)
	if parseErr != nil || u.Scheme == "" || u.Opaque != "" || !strings.HasPrefix(rawURL[len(u.Scheme):], "://") {
		return Destination{}, "", "", false, "", &InvalidCredentialError{
			Phase:  PhaseValidate,
			Field:  "url",
			Reason: "invalid hierarchical credential URL",
		}
	}
	if u.User != nil {
		username = u.User.Username()
		password, hasPassword = u.User.Password()
		if hasForbiddenControl(username) || hasForbiddenControl(password) {
			return Destination{}, "", "", false, "", &InvalidCredentialError{
				Phase:  PhaseValidate,
				Field:  "userinfo",
				Reason: "decoded URL userinfo contains NUL, CR, or LF",
			}
		}
	}
	dest, err = NewDestination(u.Scheme, u.Host, u.Path)
	if err != nil {
		return Destination{}, "", "", false, "", err
	}
	cleanCopy := *u
	cleanCopy.User = nil
	cleanCopy.Fragment = ""
	return dest, username, password, hasPassword, cleanCopy.String(), nil
}

// IsZero reports whether d is the zero [Destination].
func (d Destination) IsZero() bool {
	return d.scheme == "" && d.host == "" && d.port == 0 && d.path == ""
}

// Scheme returns the lowercase transport scheme (e.g. `"https"`, `"http"`, `"ssh"`).
func (d Destination) Scheme() string { return d.scheme }

// Hostname returns the normalized host without port (IPv6 brackets stripped).
func (d Destination) Hostname() string { return d.host }

// EffectivePort returns the resolved TCP port (including scheme default when known).
func (d Destination) EffectivePort() uint16 { return d.port }

// HasExplicitPort reports whether the port differs from the scheme's default port.
func (d Destination) HasExplicitPort() bool {
	if d.port == 0 {
		return false
	}
	defPort, hasDef := DefaultPortForScheme(d.scheme)
	return !hasDef || d.port != defPort
}

// HelperHost returns the Git credential-helper `host` attribute (`host` when
// using the scheme's default port, or `host:port` / `[ipv6]:port` when
// non-default).
func (d Destination) HelperHost() string {
	if d.host == "" {
		return ""
	}
	if d.HasExplicitPort() {
		return net.JoinHostPort(d.host, strconv.Itoa(int(d.port)))
	}
	if strings.Contains(d.host, ":") {
		return "[" + d.host + "]"
	}
	return d.host
}

// Path returns the slash-trimmed repository path (without leading or trailing `/`).
func (d Destination) Path() string { return d.path }

// WithPath returns a copy of d with its path set to `strings.Trim(path, "/")`
// while preserving the exact `(scheme, host, effectivePort)` origin tuple,
// rejecting zero destinations, ASCII control bytes, and empty paths on hostless
// `cert`/`file` destinations.
func (d Destination) WithPath(path string) (Destination, error) {
	if d.IsZero() {
		return Destination{}, &InvalidCredentialError{
			Phase:  PhaseValidate,
			Field:  "destination",
			Reason: "cannot set path on zero destination",
		}
	}
	if hasControlByte(path) {
		return Destination{}, &InvalidCredentialError{
			Destination: d,
			Phase:       PhaseValidate,
			Field:       "path",
			Reason:      "destination path contains ASCII control bytes",
		}
	}
	normPath := strings.Trim(path, "/")
	if d.host == "" && normPath == "" {
		return Destination{}, &InvalidCredentialError{
			Destination: d,
			Phase:       PhaseValidate,
			Field:       "path",
			Reason:      "hostless cert or file destination requires a non-empty resource path",
		}
	}
	d.path = normPath
	return d, nil
}

// WithoutHTTPPath omits `Path` for `http` and `https` destinations when
// `useHTTPPath` is false, preserving `(scheme, host, effectivePort)` unchanged.
func (d Destination) WithoutHTTPPath(useHTTPPath bool) Destination {
	if !useHTTPPath && (d.scheme == "http" || d.scheme == "https") {
		d.path = ""
	}
	return d
}

// IsEncrypted reports whether d uses an encrypted transport scheme.
func (d Destination) IsEncrypted() bool {
	return IsEncryptedScheme(d.scheme)
}

// SameOrigin reports whether d and other have the exact same normalized
// `(scheme, host, effectivePort)` tuple.
func (d Destination) SameOrigin(other Destination) bool {
	if d.IsZero() || other.IsZero() {
		return false
	}
	return d.scheme == other.scheme && d.host == other.host && d.port == other.port
}

// ClassifyRedirect compares an initial `from` destination against a `to`
// redirect target:
//   - `sameOrigin == false`: caller MUST discard inherited credentials and
//     multistage continuation state and query sources anew for `to`.
//   - `sameOrigin == true`: origin binding holds; `pathChanged` indicates
//     whether path-scoped credentials must be rechecked against `to.Path`.
func ClassifyRedirect(from, to Destination) (sameOrigin bool, pathChanged bool) {
	if !from.SameOrigin(to) {
		return false, true
	}
	return true, from.path != to.path
}

// CheckCleartext verifies that d uses an encrypted scheme or that
// allowCleartext is true, returning [*CleartextRefusedError] otherwise before
// any secret-bearing output is produced.
func (d Destination) CheckCleartext(allowCleartext bool) error {
	if d.IsEncrypted() || allowCleartext {
		return nil
	}
	return &CleartextRefusedError{
		Destination: d,
		Phase:       PhaseSend,
		Reason:      fmt.Sprintf("refusing to send credentials over unencrypted %q destination without explicit consent", d.scheme),
	}
}

// PathCovers reports whether a credential scoped to `credPath` covers a request
// for `targetPath` (`credPath == ""` covers all paths on the same origin;
// otherwise `targetPath` must equal `credPath` or lie beneath `credPath +
// "/"`).
func PathCovers(credPath, targetPath string) bool {
	cp := strings.Trim(credPath, "/")
	if cp == "" {
		return true
	}
	tp := strings.Trim(targetPath, "/")
	return tp == cp || strings.HasPrefix(tp, cp+"/")
}

// DisplayString formats d as a secret-free URL (`scheme://host[:port][/path]`).
func (d Destination) DisplayString() string {
	if d.IsZero() {
		return "<unset>"
	}
	var b strings.Builder
	b.WriteString(d.scheme)
	b.WriteString("://")
	b.WriteString(d.HelperHost())
	if d.path != "" {
		b.WriteByte('/')
		b.WriteString(d.path)
	}
	return b.String()
}

// String returns [Destination.DisplayString].
func (d Destination) String() string { return d.DisplayString() }

// GoString returns [Destination.DisplayString].
func (d Destination) GoString() string { return d.DisplayString() }

func hasForbiddenControl(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == 0 || s[i] == '\n' || s[i] == '\r' {
			return true
		}
	}
	return false
}

func hasControlByte(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] <= 0x1f || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func hasInvalidHostByte(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '@', '/', '?', '#', '\\':
			return true
		}
		if s[i] <= 0x1f || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func isValidScheme(s string) bool {
	if s == "" {
		return false
	}
	c0 := s[0]
	if !((c0 >= 'a' && c0 <= 'z') || (c0 >= '0' && c0 <= '9')) {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !isSchemeByte(s[i]) {
			return false
		}
	}
	return true
}

func splitHostOptionalPort(hostPort string) (host string, port string, hasPort bool, bracketed bool, errReason string) {
	if strings.HasPrefix(hostPort, "[") {
		end := strings.IndexByte(hostPort, ']')
		if end < 0 {
			return "", "", false, true, "missing closing ']' in bracketed IPv6 host"
		}
		inner := hostPort[1:end]
		if strings.ContainsAny(inner, "[]") {
			return "", "", false, true, "nested brackets in host"
		}
		rest := hostPort[end+1:]
		if rest == "" {
			return inner, "", false, true, ""
		}
		if !strings.HasPrefix(rest, ":") {
			return "", "", false, true, "unexpected trailing characters after bracketed host"
		}
		return inner, rest[1:], true, true, ""
	}
	if strings.ContainsAny(hostPort, "[]") {
		return "", "", false, false, "unexpected bracket in unbracketed host"
	}
	firstColon := strings.IndexByte(hostPort, ':')
	if firstColon < 0 {
		return hostPort, "", false, false, ""
	}
	if strings.IndexByte(hostPort[firstColon+1:], ':') >= 0 {
		return "", "", false, false, "unbracketed IPv6 host literal"
	}
	return hostPort[:firstColon], hostPort[firstColon+1:], true, false, ""
}

func normalizeAndValidateHost(h string, isBracketed bool) (string, bool) {
	if isBracketed {
		addrPart := h
		zone := ""
		if pct := strings.IndexByte(h, '%'); pct >= 0 {
			addrPart = h[:pct]
			zone = h[pct+1:]
			if zone == "" || strings.Contains(zone, "%") {
				return "", false
			}
		}
		ip := net.ParseIP(addrPart)
		if ip == nil || !strings.Contains(addrPart, ":") {
			return "", false
		}
		canon := strings.ToLower(ip.String())
		if zone != "" {
			canon += "%" + zone
		}
		return canon, true
	}
	if ip := net.ParseIP(h); ip != nil && ip.To4() != nil {
		return ip.To4().String(), true
	}
	return strings.ToLower(h), true
}
