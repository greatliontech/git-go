package urlpolicy

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"
)

// NormalizedURL holds an immutable RFC 3986 normalized URL and its validated
// components for deterministic policy and configuration matching.
//
// Formatting ([NormalizedURL.String], [NormalizedURL.GoString], and
// [NormalizedURL.Format]) always redacts embedded secrets via [RedactURL];
// callers explicitly needing the full normalized string call
// [NormalizedURL.CanonicalURL].
type NormalizedURL struct {
	canonical   string
	scheme      string
	user        string
	hasUser     bool
	hasPassword bool
	host        string
	port        string
	path        string
	suffix      string
}

// IsZero reports whether u is the zero NormalizedURL.
func (u NormalizedURL) IsZero() bool {
	return u.canonical == ""
}

// CanonicalURL returns the full normalized URL string.
func (u NormalizedURL) CanonicalURL() string {
	return u.canonical
}

// Redacted returns the secret-redacted normalized URL string.
func (u NormalizedURL) Redacted() string {
	if u.canonical == "" {
		return ""
	}
	return RedactURL(u.canonical)
}

// String returns the secret-redacted normalized URL string.
func (u NormalizedURL) String() string {
	return u.Redacted()
}

// GoString returns a secret-redacted Go representation of u.
func (u NormalizedURL) GoString() string {
	return fmt.Sprintf("urlpolicy.NormalizedURL(%q)", u.Redacted())
}

// Format implements [fmt.Formatter] so `%v`, `%+v`, `%#v`, `%s`, and `%q`
// never emit cleartext passwords, query values, or fragments.
func (u NormalizedURL) Format(f fmt.State, verb rune) {
	switch verb {
	case 'q':
		_, _ = fmt.Fprintf(f, "%q", u.Redacted())
	case 'v':
		if f.Flag('#') {
			_, _ = fmt.Fprint(f, u.GoString())
			return
		}
		_, _ = fmt.Fprint(f, u.Redacted())
	default:
		_, _ = fmt.Fprint(f, u.Redacted())
	}
}

// Scheme returns the normalized lowercase scheme name.
func (u NormalizedURL) Scheme() string {
	return u.scheme
}

// HasUser reports whether an '@' userinfo delimiter was present in the URL.
func (u NormalizedURL) HasUser() bool {
	return u.hasUser
}

// User returns the normalized user name, or "" if none was present.
func (u NormalizedURL) User() string {
	return u.user
}

// HasPassword reports whether a ':password' userinfo segment was present.
func (u NormalizedURL) HasPassword() bool {
	return u.hasPassword
}

// Host returns the normalized host name.
func (u NormalizedURL) Host() string {
	return u.host
}

// Port returns the normalized non-default port digits, or "" if omitted/default.
func (u NormalizedURL) Port() string {
	return u.port
}

// Path returns the normalized path portion (excluding any query or fragment).
func (u NormalizedURL) Path() string {
	return u.path
}

// URLMatch records the specificity of a URL pattern match against a target URL.
type URLMatch struct {
	HostMatchLen int
	PathMatchLen int
	UserMatched  bool
}

// Compare ranks m against other by match specificity:
//  1. Longer HostMatchLen wins.
//  2. Longer PathMatchLen wins.
//  3. UserMatched == true wins over false.
func (m URLMatch) Compare(other URLMatch) int {
	if c := cmp.Compare(m.HostMatchLen, other.HostMatchLen); c != 0 {
		return c
	}
	if c := cmp.Compare(m.PathMatchLen, other.PathMatchLen); c != 0 {
		return c
	}
	if m.UserMatched != other.UserMatched {
		if m.UserMatched {
			return 1
		}
		return -1
	}
	return 0
}

// NormalizeURL normalizes rawURL without allowing '*' host wildcards.
func NormalizeURL(rawURL string) (NormalizedURL, error) {
	return parseAndNormalizeURL(rawURL, false)
}

// NormalizeURLPattern normalizes rawPattern allowing '*' host wildcards.
func NormalizeURLPattern(rawPattern string) (NormalizedURL, error) {
	return parseAndNormalizeURL(rawPattern, true)
}

func parseAndNormalizeURL(raw string, allowHostWildcards bool) (NormalizedURL, error) {
	scheme, rest, ok := parseNormalizedScheme(raw)
	if !ok {
		return NormalizedURL{}, &URLNormalizeError{
			Value:  RedactURL(raw),
			Detail: "missing or invalid URL scheme before '://'",
		}
	}

	authority, pathAndSuffix := splitAuthority(rest)

	var (
		normUserInfo string
		user         string
		hasUser      bool
		hasPassword  bool
		hostPort     = authority
	)
	if rawUserInfo, afterAt, found := strings.Cut(authority, "@"); found {
		hasUser = true
		hostPort = afterAt
		if rawUserInfo != "" {
			var escOK bool
			normUserInfo, escOK = normalizePercentEscapes(rawUserInfo)
			if !escOK {
				return NormalizedURL{}, &URLNormalizeError{
					Value:  RedactURL(raw),
					Detail: "malformed percent-encoding in userinfo",
				}
			}
			if uPart, _, hasColon := strings.Cut(normUserInfo, ":"); hasColon {
				user = uPart
				hasPassword = true
			} else {
				user = normUserInfo
			}
		}
	}

	host, port, err := parseNormalizedHostPort(raw, scheme, hostPort, allowHostWildcards)
	if err != nil {
		return NormalizedURL{}, err
	}

	rawPath, rawSuffix := splitPathAndSuffix(pathAndSuffix)
	normPath, err := normalizeURLPath(raw, rawPath)
	if err != nil {
		return NormalizedURL{}, err
	}

	normSuffix := ""
	if rawSuffix != "" {
		var escOK bool
		normSuffix, escOK = normalizePercentEscapes(rawSuffix)
		if !escOK {
			return NormalizedURL{}, &URLNormalizeError{
				Value:  RedactURL(raw),
				Detail: "malformed percent-encoding in query or fragment",
			}
		}
	}

	var b strings.Builder
	b.Grow(len(scheme) + 3 + len(normUserInfo) + 1 + len(host) + 1 + len(port) + len(normPath) + len(normSuffix))
	b.WriteString(scheme)
	b.WriteString("://")
	if hasUser {
		b.WriteString(normUserInfo)
		b.WriteByte('@')
	}
	b.WriteString(host)
	if port != "" {
		b.WriteByte(':')
		b.WriteString(port)
	}
	b.WriteString(normPath)
	b.WriteString(normSuffix)

	return NormalizedURL{
		canonical:   b.String(),
		scheme:      scheme,
		user:        user,
		hasUser:     hasUser,
		hasPassword: hasPassword,
		host:        host,
		port:        port,
		path:        normPath,
		suffix:      normSuffix,
	}, nil
}

// MatchURL matches a normalized pattern URL against a normalized target URL.
func MatchURL(target, pattern NormalizedURL) (URLMatch, bool) {
	if target.canonical == "" || pattern.canonical == "" {
		return URLMatch{}, false
	}
	if target.scheme != pattern.scheme {
		return URLMatch{}, false
	}
	userMatched := false
	if pattern.hasUser {
		if !target.hasUser || target.user != pattern.user {
			return URLMatch{}, false
		}
		userMatched = true
	}
	if !matchHostLabels(target.host, pattern.host) {
		return URLMatch{}, false
	}
	if target.port != pattern.port {
		return URLMatch{}, false
	}
	pathMatchLen := matchPathPrefix(target.path+target.suffix, pattern.path+pattern.suffix)
	if pathMatchLen == 0 {
		return URLMatch{}, false
	}
	return URLMatch{
		HostMatchLen: len(pattern.host),
		PathMatchLen: pathMatchLen,
		UserMatched:  userMatched,
	}, true
}

func parseNormalizedScheme(raw string) (scheme, rest string, ok bool) {
	sep := strings.Index(raw, "://")
	if sep <= 0 || !isASCIILetter(raw[0]) {
		return "", "", false
	}
	var b strings.Builder
	b.Grow(sep)
	for i := range sep {
		c := raw[i]
		if !isASCIILetter(c) && !isASCIIDigit(c) && c != '+' && c != '.' && c != '-' {
			return "", "", false
		}
		b.WriteByte(lowerASCII(c))
	}
	return b.String(), raw[sep+3:], true
}

func splitAuthority(s string) (authority, rest string) {
	if idx := strings.IndexAny(s, "/?#"); idx >= 0 {
		return s[:idx], s[idx:]
	}
	return s, ""
}

func splitPathAndSuffix(s string) (path, suffix string) {
	if idx := strings.IndexAny(s, "?#"); idx >= 0 {
		return s[:idx], s[idx:]
	}
	return s, ""
}

func parseNormalizedHostPort(rawInput, scheme, hostPort string, allowWildcards bool) (host, port string, err error) {
	rawHost := hostPort
	rawPort := ""
	hasPortColon := false

	// Separate an optional trailing ":port" only outside IPv6 bracket literals.
	for i := len(hostPort) - 1; i >= 0; i-- {
		if hostPort[i] == ']' {
			break
		}
		if hostPort[i] == ':' {
			rawHost = hostPort[:i]
			rawPort = hostPort[i+1:]
			hasPortColon = true
			break
		}
	}

	if rawHost == "" {
		if scheme != "file" {
			return "", "", &URLNormalizeError{
				Value:  RedactURL(rawInput),
				Detail: "non-file URL requires a host",
			}
		}
		if hasPortColon && rawPort != "" {
			return "", "", &URLNormalizeError{
				Value:  RedactURL(rawInput),
				Detail: "hostless file URL cannot include a port",
			}
		}
		return "", "", nil
	}

	var hostBuf strings.Builder
	hostBuf.Grow(len(rawHost))
	for i := range len(rawHost) {
		c := rawHost[i]
		if !isHostByte(c, allowWildcards) {
			return "", "", &URLNormalizeError{
				Value:  RedactURL(rawInput),
				Detail: "unsupported character in URL host",
			}
		}
		hostBuf.WriteByte(lowerASCII(c))
	}
	host = hostBuf.String()

	if !hasPortColon || rawPort == "" {
		return host, "", nil
	}

	trimmed := strings.TrimLeft(rawPort, "0")
	if trimmed == "" {
		return "", "", &URLNormalizeError{
			Value:  RedactURL(rawInput),
			Detail: "URL port must be between 1 and 65535",
		}
	}
	for i := range len(trimmed) {
		if !isASCIIDigit(trimmed[i]) {
			return "", "", &URLNormalizeError{
				Value:  RedactURL(rawInput),
				Detail: "URL port must contain only decimal digits",
			}
		}
	}
	pnum, parseErr := strconv.ParseUint(trimmed, 10, 16)
	if parseErr != nil || pnum == 0 {
		return "", "", &URLNormalizeError{
			Value:  RedactURL(rawInput),
			Detail: "URL port must be between 1 and 65535",
		}
	}
	if (scheme == "http" && pnum == 80) || (scheme == "https" && pnum == 443) {
		return host, "", nil
	}
	return host, strconv.FormatUint(pnum, 10), nil
}

func normalizeURLPath(rawInput, rawPath string) (string, error) {
	if rawPath == "" || rawPath == "/" {
		return "/", nil
	}
	trimmed := strings.TrimPrefix(rawPath, "/")
	rawSegs := strings.Split(trimmed, "/")

	stack := make([]string, 0, len(rawSegs))
	trailingSlash := false

	for i, segRaw := range rawSegs {
		seg, ok := normalizePercentEscapes(segRaw)
		if !ok {
			return "", &URLNormalizeError{
				Value:  RedactURL(rawInput),
				Detail: "malformed percent-encoding in URL path",
			}
		}
		isLast := i == len(rawSegs)-1
		switch seg {
		case ".":
			if isLast {
				trailingSlash = false
			}
		case "..":
			if len(stack) == 0 {
				return "", &URLNormalizeError{
					Value:  RedactURL(rawInput),
					Detail: "URL path parent traversal escapes root",
				}
			}
			stack = stack[:len(stack)-1]
			if isLast {
				trailingSlash = false
			}
		case "":
			if isLast {
				trailingSlash = true
			} else {
				stack = append(stack, "")
			}
		default:
			stack = append(stack, seg)
			trailingSlash = false
		}
	}

	if len(stack) == 0 {
		return "/", nil
	}
	var b strings.Builder
	b.Grow(len(rawPath) + 1)
	for _, seg := range stack {
		b.WriteByte('/')
		b.WriteString(seg)
	}
	if trailingSlash {
		b.WriteByte('/')
	}
	return b.String(), nil
}

func matchHostLabels(targetHost, patternHost string) bool {
	if targetHost == "" && patternHost == "" {
		return true
	}
	if targetHost == "" || patternHost == "" {
		return false
	}
	tLabels := strings.Split(targetHost, ".")
	pLabels := strings.Split(patternHost, ".")
	if len(tLabels) != len(pLabels) {
		return false
	}
	for i := range pLabels {
		if pLabels[i] != "*" && pLabels[i] != tLabels[i] {
			return false
		}
	}
	return true
}

func matchPathPrefix(targetPath, patternPath string) int {
	if patternPath == "" || patternPath == "/" {
		if targetPath == "" || targetPath[0] == '/' {
			return 1
		}
		return 0
	}
	trimmed := strings.TrimSuffix(patternPath, "/")
	if !strings.HasPrefix(targetPath, trimmed) {
		return 0
	}
	if len(targetPath) == len(trimmed) || targetPath[len(trimmed)] == '/' {
		return len(trimmed) + 1
	}
	return 0
}

func normalizePercentEscapes(src string) (string, bool) {
	var b strings.Builder
	b.Grow(len(src))
	const upperHex = "0123456789ABCDEF"

	for i := 0; i < len(src); {
		ch := src[i]
		i++
		fromEscape := false
		if ch == '%' {
			if i+2 > len(src) {
				return "", false
			}
			hi, ok1 := parseHexDigit(src[i])
			lo, ok2 := parseHexDigit(src[i+1])
			if !ok1 || !ok2 {
				return "", false
			}
			ch = (hi << 4) | lo
			i += 2
			fromEscape = true
		}
		if mustPercentEncode(ch, fromEscape) {
			b.WriteByte('%')
			b.WriteByte(upperHex[ch>>4])
			b.WriteByte(upperHex[ch&0x0F])
		} else {
			b.WriteByte(ch)
		}
	}
	return b.String(), true
}

func mustPercentEncode(ch byte, fromEscape bool) bool {
	if ch <= 0x1F || ch >= 0x7F {
		return true
	}
	switch ch {
	case ' ', '<', '>', '"', '%', '{', '}', '|', '\\', '^', '`':
		return true
	}
	if fromEscape {
		switch ch {
		case ':', '/', '?', '#', '[', ']', '@',
			'!', '$', '&', '\'', '(', ')', '*', '+', ',', ';', '=':
			return true
		}
	}
	return false
}

func isHostByte(b byte, allowWildcards bool) bool {
	if isASCIILetter(b) || isASCIIDigit(b) {
		return true
	}
	switch b {
	case '.', '-', '_', '[', ':', ']':
		return true
	case '*':
		return allowWildcards
	default:
		return false
	}
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func lowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func parseHexDigit(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}
