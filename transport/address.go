package transport

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"runtime"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// PathSyntax selects the host path interpretation used to disambiguate local
// drive/share paths and file:// URLs from SCP-like SSH addresses.
type PathSyntax uint8

const (
	// PathSyntaxPOSIX interprets paths using POSIX path rules.
	PathSyntaxPOSIX PathSyntax = 0
	// PathSyntaxWindows interprets Windows drive-letter and UNC share paths locally before SCP syntax.
	PathSyntaxWindows PathSyntax = 1
)

// Valid reports whether s is [PathSyntaxPOSIX] or [PathSyntaxWindows].
func (s PathSyntax) Valid() bool {
	return s <= PathSyntaxWindows
}

// String returns "posix" or "windows".
func (s PathSyntax) String() string {
	switch s {
	case PathSyntaxPOSIX:
		return "posix"
	case PathSyntaxWindows:
		return "windows"
	default:
		return fmt.Sprintf("PathSyntax(%d)", s)
	}
}

// HostPathSyntax returns the active [PathSyntax] for [runtime.GOOS].
func HostPathSyntax() PathSyntax {
	if runtime.GOOS == "windows" {
		return PathSyntaxWindows
	}
	return PathSyntaxPOSIX
}

// AddressKind classifies a parsed remote or local transport address.
type AddressKind uint8

const (
	// AddressInvalid denotes an uninitialized or invalid transport address.
	AddressInvalid AddressKind = 0
	// AddressHTTP denotes an http:// remote address.
	AddressHTTP AddressKind = 1
	// AddressHTTPS denotes an https:// remote address.
	AddressHTTPS AddressKind = 2
	// AddressSSH denotes an ssh:// or SCP-like remote address.
	AddressSSH AddressKind = 3
	// AddressGit denotes a git:// TCP remote address.
	AddressGit AddressKind = 4
	// AddressFTP denotes an ftp:// remote address.
	AddressFTP AddressKind = 5
	// AddressFTPS denotes an ftps:// remote address.
	AddressFTPS AddressKind = 6
	// AddressFile denotes a file:// URL address.
	AddressFile AddressKind = 7
	// AddressLocal denotes a direct local filesystem path address.
	AddressLocal AddressKind = 8
	// AddressHelper denotes an explicit <name>::<address> remote-helper address.
	AddressHelper AddressKind = 9
	// AddressHelperScheme denotes a custom <scheme>://<rest> remote-helper address.
	AddressHelperScheme AddressKind = 10
)

// Valid reports whether k is a non-zero defined [AddressKind].
func (k AddressKind) Valid() bool {
	return k >= AddressHTTP && k <= AddressHelperScheme
}

// String returns the canonical name of k.
func (k AddressKind) String() string {
	switch k {
	case AddressHTTP:
		return "http"
	case AddressHTTPS:
		return "https"
	case AddressSSH:
		return "ssh"
	case AddressGit:
		return "git"
	case AddressFTP:
		return "ftp"
	case AddressFTPS:
		return "ftps"
	case AddressFile:
		return "file"
	case AddressLocal:
		return "local"
	case AddressHelper:
		return "helper"
	case AddressHelperScheme:
		return "helper-scheme"
	default:
		return fmt.Sprintf("AddressKind(%d)", k)
	}
}

// Address is an immutable, validated representation of a remote or local
// repository address constructed via [ParseAddress] or
// [ParseAddressWithSyntax].
type Address struct {
	kind         AddressKind
	raw          string
	redacted     string
	scheme       string
	policyScheme string
	helper       string
	opaque       string
	user         string
	hasUser      bool
	password     string
	hasPassword  bool
	host         string
	ipv6Bracket  bool
	port         int
	portText     string
	hasPort      bool
	path         string
	query        string
	hasQuery     bool
	isSCP        bool
}

// IsZero reports whether a is the uninitialized zero-value [Address].
func (a Address) IsZero() bool { return !a.kind.Valid() }

// Kind returns the classified [AddressKind] of a.
func (a Address) Kind() AddressKind { return a.kind }

// Raw returns the verbatim raw address string from which a was parsed.
func (a Address) Raw() string { return a.raw }

// Redacted returns a sanitized form of a with URL secrets removed.
func (a Address) Redacted() string { return a.redacted }

// String returns a.Redacted() so diagnostic formatting never exposes URL secrets.
func (a Address) String() string { return a.redacted }

// GoString formats a with secrets redacted so %#v never exposes raw or password.
func (a Address) GoString() string {
	if a.IsZero() {
		return "transport.Address{}"
	}
	return fmt.Sprintf("transport.Address{Kind:%q, Redacted:%q}", a.kind, a.redacted)
}

// Format implements [fmt.Formatter] so %s, %q, %v, %+v, and %#v never expose URL secrets.
func (a Address) Format(f fmt.State, verb rune) {
	switch verb {
	case 'v':
		if f.Flag('#') {
			_, _ = f.Write([]byte(a.GoString()))
			return
		}
		_, _ = f.Write([]byte(a.Redacted()))
	case 's':
		_, _ = f.Write([]byte(a.Redacted()))
	case 'q':
		_, _ = fmt.Fprintf(f, "%q", a.Redacted())
	default:
		_, _ = fmt.Fprintf(f, "%%!%c(transport.Address=%s)", verb, a.Redacted())
	}
}

// Scheme returns the normalized lowercase transport scheme of a.
func (a Address) Scheme() string { return a.scheme }

// PolicyScheme returns the lowercase scheme name checked against [SchemePolicy].
func (a Address) PolicyScheme() string { return a.policyScheme }

// Helper returns the explicit helper prefix name for [AddressHelper] or
// [AddressHelperScheme] addresses.
func (a Address) Helper() string { return a.helper }

// Opaque returns the helper-specific payload after `<name>::` or custom URL raw text.
func (a Address) Opaque() string { return a.opaque }

// User returns the decoded username component when [Address.HasUser] is true.
func (a Address) User() string { return a.user }

// HasUser reports whether a carried an explicit user component.
func (a Address) HasUser() bool { return a.hasUser }

// Password returns the decoded password component when [Address.HasPassword] is true.
func (a Address) Password() string { return a.password }

// HasPassword reports whether a carried an explicit password component.
func (a Address) HasPassword() bool { return a.hasPassword }

// Host returns the decoded hostname or IP literal (without enclosing brackets).
func (a Address) Host() string { return a.host }

// IPv6Bracket reports whether Host was enclosed in IPv6 brackets.
func (a Address) IPv6Bracket() bool { return a.ipv6Bracket }

// Port returns the numeric TCP port when [Address.HasPort] is true.
func (a Address) Port() int { return a.port }

// PortText returns the verbatim port substring when supplied.
func (a Address) PortText() string { return a.portText }

// HasPort reports whether an explicit non-empty numeric port was supplied.
func (a Address) HasPort() bool { return a.hasPort }

// Path returns the normalized repository path component of a.
func (a Address) Path() string { return a.path }

// Query returns the raw URL query string without leading '?' when [Address.HasQuery] is true.
func (a Address) Query() string { return a.query }

// HasQuery reports whether a carried a '?' query component.
func (a Address) HasQuery() bool { return a.hasQuery }

// IsSCP reports whether a was parsed from SCP-like `[user@]host:path` syntax.
func (a Address) IsSCP() bool { return a.isSCP }

// WireHostPort formats Host (with enclosing brackets when IPv6Bracket or Host
// contains ':') and optional Port for wire Host headers and socket dialing.
func (a Address) WireHostPort() string {
	h := a.host
	if a.ipv6Bracket || strings.IndexByte(h, ':') >= 0 {
		h = "[" + h + "]"
	}
	if a.hasPort {
		return h + ":" + strconv.Itoa(a.port)
	}
	return h
}

// URLHostPort formats Host and optional Port for RFC 3986 / RFC 6874 URL
// strings, percent-encoding any IPv6 zone separator '%' as '%25'.
func (a Address) URLHostPort() string {
	h := a.host
	if a.ipv6Bracket || strings.IndexByte(h, ':') >= 0 {
		h = "[" + strings.ReplaceAll(h, "%", "%25") + "]"
	}
	if a.hasPort {
		return h + ":" + strconv.Itoa(a.port)
	}
	return h
}

// ParseURL parses a URL-formed [Address] (including custom hierarchical
// `<scheme>://...` addresses and `<helper>::<scheme>://...` helper addresses)
// into a [*url.URL] with secret redaction on parse failure. Non-URL local and
// SCP-like addresses fail with [*CarrierFailureError].
func (a Address) ParseURL() (*url.URL, error) {
	if a.IsZero() {
		return nil, NewCarrierFailureError("address", ConversationUnknown, "address", "", "zero Address", nil)
	}
	carrierName := a.scheme
	if carrierName == "" {
		carrierName = "address"
	}
	var target string
	switch a.kind {
	case AddressHTTP, AddressHTTPS, AddressGit, AddressFTP, AddressFTPS, AddressFile, AddressHelperScheme:
		target = a.raw
	case AddressSSH:
		if a.isSCP {
			return nil, NewCarrierFailureError("ssh", ConversationUnknown, "address", a.raw, "SCP-style SSH address is not an RFC 3986 URL", nil)
		}
		target = a.raw
	case AddressHelper:
		if _, _, ok := cutURLScheme(a.opaque); !ok {
			return nil, NewCarrierFailureError(carrierName, ConversationUnknown, "address", a.raw, "helper address payload is not an RFC 3986 URL", nil)
		}
		target = a.opaque
	default:
		return nil, NewCarrierFailureError(carrierName, ConversationUnknown, "address", a.raw, "local path address is not an RFC 3986 URL", nil)
	}
	u, err := url.Parse(target)
	if err != nil {
		var uErr *url.Error
		if errors.As(err, &uErr) {
			redacted := *uErr
			redacted.URL = urlpolicy.RedactURL(redacted.URL)
			err = &redacted
		}
		return nil, NewCarrierFailureError(carrierName, ConversationUnknown, "address", a.raw, "malformed URL in address", err)
	}
	return u, nil
}

// ParseAddress parses raw under [HostPathSyntax].
func ParseAddress(raw string) (Address, error) {
	return ParseAddressWithSyntax(raw, HostPathSyntax())
}

// MustParseAddress is like [ParseAddress] but panics if raw is invalid.
func MustParseAddress(raw string) Address {
	addr, err := ParseAddress(raw)
	if err != nil {
		panic(err)
	}
	return addr
}

// ParseAddressWithSyntax parses raw under the specified platform [PathSyntax]
// without making any network or filesystem calls.
func ParseAddressWithSyntax(raw string, syntax PathSyntax) (Address, error) {
	fail := func(carrier, reason string) (Address, error) {
		return Address{}, NewCarrierFailureError(carrier, ConversationUnknown, "address", raw, reason, nil)
	}
	if raw == "" {
		return fail("address", "empty repository address")
	}
	if strings.IndexByte(raw, 0) >= 0 {
		return fail("address", "address contains embedded NUL byte")
	}

	// 1. Check explicit `<name>::<address>` before `://`.
	if helperName, opaque, ok := cutExplicitHelperPrefix(raw); ok {
		normHelper := strings.ToLower(helperName)
		return Address{
			kind:         AddressHelper,
			raw:          raw,
			redacted:     urlpolicy.RedactURL(raw),
			scheme:       normHelper,
			policyScheme: normHelper,
			helper:       helperName,
			opaque:       opaque,
		}, nil
	}

	// 2. Check hierarchical `<scheme>://` URLs.
	if schemePart, rest, hasURLScheme := cutURLScheme(raw); hasURLScheme {
		scheme := strings.ToLower(schemePart)
		switch scheme {
		case "file":
			return parseFileURL(raw, rest, syntax)
		case "ssh":
			return parseSSHOrGitURL(raw, scheme, rest, true)
		case "git":
			return parseSSHOrGitURL(raw, scheme, rest, false)
		case "http", "https", "ftp", "ftps":
			return parseNetworkURL(raw, scheme, rest)
		default:
			if rest == "" {
				return fail(scheme, "empty helper URL body")
			}
			return Address{
				kind:         AddressHelperScheme,
				raw:          raw,
				redacted:     urlpolicy.RedactURL(raw),
				scheme:       scheme,
				policyScheme: scheme,
				helper:       scheme,
				opaque:       raw,
			}, nil
		}
	}

	// 3. Check native Windows drive/UNC local paths before SCP colon scanning.
	if syntax == PathSyntaxWindows && isNativeWindowsLocalPath(raw) {
		return Address{
			kind:         AddressLocal,
			raw:          raw,
			redacted:     raw,
			scheme:       "file",
			policyScheme: "file",
			path:         raw,
		}, nil
	}

	// 4. Disambiguate SCP `[user@]host:path` / `[host:port]:path` vs local path.
	sepColon, sawBracketError := findSCPPathColon(raw, syntax)
	if sawBracketError {
		return fail("ssh", "malformed bracketed SCP authority")
	}
	if sepColon >= 0 {
		return parseSCPAddress(raw, sepColon)
	}

	return Address{
		kind:         AddressLocal,
		raw:          raw,
		redacted:     raw,
		scheme:       "file",
		policyScheme: "file",
		path:         raw,
	}, nil
}

func isValidIPv6Literal(s string) bool {
	if s == "" || strings.IndexByte(s, ':') < 0 {
		return false
	}
	addr, err := netip.ParseAddr(s)
	return err == nil && addr.Is6()
}

func cutExplicitHelperPrefix(raw string) (helper, opaque string, ok bool) {
	idx := strings.Index(raw, "::")
	if idx <= 0 {
		return "", "", false
	}
	if urlIdx := strings.Index(raw, "://"); urlIdx >= 0 && urlIdx < idx {
		return "", "", false
	}
	prefix := raw[:idx]
	for i := range len(prefix) {
		ch := prefix[i]
		isAlpha := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
		isDigit := ch >= '0' && ch <= '9'
		if !isAlpha && !isDigit && ch != '+' && ch != '-' && ch != '.' && ch != '_' {
			return "", "", false
		}
	}
	return prefix, raw[idx+2:], true
}

func cutURLScheme(raw string) (scheme, rest string, ok bool) {
	idx := strings.Index(raw, "://")
	if idx <= 0 {
		return "", "", false
	}
	s := raw[:idx]
	for i := range len(s) {
		ch := s[i]
		isAlpha := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
		isDigit := ch >= '0' && ch <= '9'
		if i == 0 {
			if !isAlpha && !isDigit {
				return "", "", false
			}
			continue
		}
		if !isAlpha && !isDigit && ch != '+' && ch != '-' && ch != '.' {
			return "", "", false
		}
	}
	return s, raw[idx+3:], true
}

func isNativeWindowsLocalPath(raw string) bool {
	if len(raw) >= 2 {
		c0 := raw[0]
		isAlpha := (c0 >= 'a' && c0 <= 'z') || (c0 >= 'A' && c0 <= 'Z')
		if isAlpha && raw[1] == ':' && (len(raw) == 2 || raw[2] == '/' || raw[2] == '\\') {
			return true
		}
		if (raw[0] == '\\' && raw[1] == '\\') || (raw[0] == '/' && raw[1] == '/') {
			return true
		}
	}
	return false
}

// findSCPPathColon returns the index of the path-separating colon when raw has
// a colon outside brackets preceding every path separator, or -1 if raw is a
// local path.
func findSCPPathColon(raw string, syntax PathSyntax) (colonIdx int, bracketErr bool) {
	inBrackets := false
	for i := range len(raw) {
		ch := raw[i]
		switch ch {
		case '[':
			if !inBrackets {
				if i == 0 || raw[i-1] == '@' {
					inBrackets = true
				}
			}
		case ']':
			if inBrackets {
				inBrackets = false
			}
		case '/':
			// Any '/' before a path-separating ':' makes raw a local path, even inside '[...]'.
			return -1, false
		case '\\':
			if syntax == PathSyntaxWindows {
				return -1, false
			}
		case ':':
			if !inBrackets {
				return i, false
			}
		}
	}
	if inBrackets {
		if strings.IndexByte(raw, ':') >= 0 {
			return -1, true
		}
	}
	return -1, false
}

func parseSCPAddress(raw string, sepColon int) (Address, error) {
	fail := func(reason string) (Address, error) {
		return Address{}, NewCarrierFailureError("ssh", ConversationUnknown, "address", raw, reason, nil)
	}
	authPart := raw[:sepColon]
	pathPart := raw[sepColon+1:]
	if authPart == "" {
		return fail("empty SSH host in SCP address")
	}
	if pathPart == "" {
		return fail("empty repository path in SCP address")
	}

	var (
		user        string
		hasUser     bool
		host        string
		ipv6Bracket bool
		port        int
		portText    string
		hasPort     bool
	)

	// Case A: `[...]` authority (`[host:port]`, `[user@host:port]`, `[::1]`, `[fe80::1%eth0]`).
	if strings.HasPrefix(authPart, "[") {
		if !strings.HasSuffix(authPart, "]") {
			return fail("garbage after closing bracket in SCP address")
		}
		inner := authPart[1 : len(authPart)-1]
		if at := strings.LastIndexByte(inner, '@'); at >= 0 {
			user = inner[:at]
			hasUser = true
			inner = inner[at+1:]
		}
		if inner == "" {
			return fail("empty host inside brackets in SCP address")
		}
		colonCount := strings.Count(inner, ":")
		switch {
		case colonCount == 0:
			host = inner
		case colonCount == 1:
			h, pStr, _ := strings.Cut(inner, ":")
			if h == "" {
				return fail("empty host in bracketed SCP address")
			}
			host = h
			portText = pStr
			if pStr != "" {
				pNum, err := parseStrictPort(pStr)
				if err != nil {
					return fail(err.Error())
				}
				port = pNum
				hasPort = true
			}
		default:
			if !isValidIPv6Literal(inner) {
				return fail("malformed IPv6 host in bracketed SCP address")
			}
			host = inner
			ipv6Bracket = true
		}
	} else {
		// Case B: `[user@]host` or `user@[::1]` or `user@[fe80::1%eth0]` or `user@[host:port]`.
		beforeAt := authPart
		afterAt := authPart
		if brIdx := strings.IndexByte(authPart, '['); brIdx >= 0 {
			if at := strings.LastIndexByte(authPart[:brIdx], '@'); at >= 0 {
				beforeAt = authPart[:at]
				afterAt = authPart[at+1:]
				user = beforeAt
				hasUser = true
			}
		} else if at := strings.LastIndexByte(authPart, '@'); at >= 0 {
			user = authPart[:at]
			hasUser = true
			afterAt = authPart[at+1:]
		}
		if strings.HasPrefix(afterAt, "[") {
			if !strings.HasSuffix(afterAt, "]") {
				return fail("malformed bracketed host after '@' in SCP address")
			}
			inner := afterAt[1 : len(afterAt)-1]
			if inner == "" {
				return fail("empty bracketed host in SCP address")
			}
			colonCount := strings.Count(inner, ":")
			switch {
			case colonCount == 0:
				host = inner
			case colonCount == 1:
				h, pStr, _ := strings.Cut(inner, ":")
				if h == "" {
					return fail("empty host in bracketed SCP address")
				}
				host = h
				portText = pStr
				if pStr != "" {
					pNum, err := parseStrictPort(pStr)
					if err != nil {
						return fail(err.Error())
					}
					port = pNum
					hasPort = true
				}
			default:
				if !isValidIPv6Literal(inner) {
					return fail("malformed IPv6 host in SCP address")
				}
				host = inner
				ipv6Bracket = true
			}
		} else {
			if strings.ContainsAny(afterAt, "[]") {
				return fail("unexpected bracket in SCP host")
			}
			host = afterAt
		}
	}

	if host == "" {
		return fail("empty SSH host in SCP address")
	}

	return Address{
		kind:         AddressSSH,
		raw:          raw,
		redacted:     urlpolicy.RedactURL(raw),
		scheme:       "ssh",
		policyScheme: "ssh",
		user:         user,
		hasUser:      hasUser,
		host:         host,
		ipv6Bracket:  ipv6Bracket,
		port:         port,
		portText:     portText,
		hasPort:      hasPort,
		path:         pathPart,
		isSCP:        true,
	}, nil
}

func parseFileURL(raw, rest string, syntax PathSyntax) (Address, error) {
	fail := func(reason string) (Address, error) {
		return Address{}, NewCarrierFailureError("file", ConversationUnknown, "address", raw, reason, nil)
	}
	decoded, err := percentDecodeOnceNoNUL(rest)
	if err != nil {
		return fail(err.Error())
	}
	if decoded == "" {
		return fail("empty file:// URL path")
	}

	var resolvedPath string
	if syntax == PathSyntaxWindows {
		if isWindowsDrivePrefix(decoded) {
			resolvedPath = decoded
		} else if len(decoded) >= 3 && decoded[0] == '/' && isWindowsDrivePrefix(decoded[1:]) {
			resolvedPath = decoded[1:]
		} else if decoded[0] != '/' {
			slashIdx := strings.IndexByte(decoded, '/')
			if slashIdx <= 0 || slashIdx+1 >= len(decoded) {
				return fail("file:// network share missing share path")
			}
			resolvedPath = "//" + decoded
		} else {
			resolvedPath = decoded
		}
	} else {
		slashIdx := strings.IndexByte(decoded, '/')
		if slashIdx < 0 {
			return fail("file:// URL missing '/' path separator")
		}
		resolvedPath = decoded[slashIdx:]
		if resolvedPath == "" {
			return fail("empty file:// path")
		}
	}

	return Address{
		kind:         AddressFile,
		raw:          raw,
		redacted:     urlpolicy.RedactURL(raw),
		scheme:       "file",
		policyScheme: "file",
		path:         resolvedPath,
	}, nil
}

func isWindowsDrivePrefix(s string) bool {
	if len(s) < 2 {
		return false
	}
	c := s[0]
	isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
	return isAlpha && s[1] == ':' && (len(s) == 2 || s[2] == '/' || s[2] == '\\')
}

func parseSSHOrGitURL(raw, scheme, rest string, allowUser bool) (Address, error) {
	fail := func(reason string) (Address, error) {
		return Address{}, NewCarrierFailureError(scheme, ConversationUnknown, "address", raw, reason, nil)
	}
	slashIdx := strings.IndexByte(rest, '/')
	if slashIdx <= 0 {
		return fail("missing host or '/' repository path in " + scheme + " URL")
	}
	authority := rest[:slashIdx]
	rawPath := rest[slashIdx:]

	auth, err := parseURLAuthority(authority, allowUser)
	if err != nil {
		return fail(err.Error())
	}
	if !allowUser && (auth.hasUser || auth.hasPass) {
		return fail("userinfo is not permitted in git:// URLs")
	}

	decPath, err := percentDecodeOnceNoNUL(rawPath)
	if err != nil {
		return fail(err.Error())
	}
	// preserve leading '/' except for `/~user/` or `/~/`.
	if strings.HasPrefix(decPath, "/~") {
		decPath = decPath[1:]
	}
	if decPath == "" {
		return fail("empty decoded repository path")
	}

	kind := AddressGit
	if scheme == "ssh" {
		kind = AddressSSH
	}
	return Address{
		kind:         kind,
		raw:          raw,
		redacted:     urlpolicy.RedactURL(raw),
		scheme:       scheme,
		policyScheme: scheme,
		user:         auth.user,
		hasUser:      auth.hasUser,
		password:     auth.pass,
		hasPassword:  auth.hasPass,
		host:         auth.host,
		ipv6Bracket:  auth.ipv6Bracket,
		port:         auth.port,
		portText:     auth.portText,
		hasPort:      auth.hasPort,
		path:         decPath,
	}, nil
}

func parseNetworkURL(raw, scheme, rest string) (Address, error) {
	fail := func(reason string) (Address, error) {
		return Address{}, NewCarrierFailureError(scheme, ConversationUnknown, "address", raw, reason, nil)
	}
	if fragIdx := strings.IndexByte(rest, '#'); fragIdx >= 0 {
		rest = rest[:fragIdx]
	}
	var query string
	hasQuery := false
	if qIdx := strings.IndexByte(rest, '?'); qIdx >= 0 {
		query = rest[qIdx+1:]
		rest = rest[:qIdx]
		hasQuery = true
	}

	authority := rest
	rawPath := "/"
	if slashIdx := strings.IndexByte(rest, '/'); slashIdx >= 0 {
		authority = rest[:slashIdx]
		rawPath = rest[slashIdx:]
	}
	if authority == "" {
		return fail("empty authority in " + scheme + " URL")
	}
	auth, err := parseURLAuthority(authority, true)
	if err != nil {
		return fail(err.Error())
	}

	var kind AddressKind
	switch scheme {
	case "http":
		kind = AddressHTTP
	case "https":
		kind = AddressHTTPS
	case "ftp":
		kind = AddressFTP
	case "ftps":
		kind = AddressFTPS
	}
	return Address{
		kind:         kind,
		raw:          raw,
		redacted:     urlpolicy.RedactURL(raw),
		scheme:       scheme,
		policyScheme: scheme,
		user:         auth.user,
		hasUser:      auth.hasUser,
		password:     auth.pass,
		hasPassword:  auth.hasPass,
		host:         auth.host,
		ipv6Bracket:  auth.ipv6Bracket,
		port:         auth.port,
		portText:     auth.portText,
		hasPort:      auth.hasPort,
		path:         rawPath,
		query:        query,
		hasQuery:     hasQuery,
	}, nil
}

type parsedAuthority struct {
	user        string
	hasUser     bool
	pass        string
	hasPass     bool
	host        string
	ipv6Bracket bool
	port        int
	portText    string
	hasPort     bool
}

func parseURLAuthority(authority string, decodeUser bool) (parsedAuthority, error) {
	var out parsedAuthority
	hostPort := authority

	searchEnd := len(authority)
	if brIdx := strings.IndexByte(authority, '['); brIdx >= 0 {
		searchEnd = brIdx
	}
	if atIdx := strings.LastIndexByte(authority[:searchEnd], '@'); atIdx >= 0 {
		uinfo := authority[:atIdx]
		hostPort = authority[atIdx+1:]
		rawUser, rawPass, hasPass := strings.Cut(uinfo, ":")
		if decodeUser {
			decU, err := percentDecodeOnceNoNUL(rawUser)
			if err != nil {
				return out, err
			}
			out.user = decU
			if hasPass {
				decP, pErr := percentDecodeOnceNoNUL(rawPass)
				if pErr != nil {
					return out, pErr
				}
				out.pass = decP
				out.hasPass = true
			}
		} else {
			out.user = rawUser
			if hasPass {
				out.pass = rawPass
				out.hasPass = true
			}
		}
		out.hasUser = true
	}

	if hostPort == "" {
		return out, fmt.Errorf("empty host in authority")
	}

	if strings.HasPrefix(hostPort, "[") {
		closeBr := strings.IndexByte(hostPort, ']')
		if closeBr <= 1 {
			return out, fmt.Errorf("missing or empty bracketed IPv6 host")
		}
		innerHost := hostPort[1:closeBr]
		decHost, hErr := percentDecodeOnceNoNUL(innerHost)
		if hErr != nil {
			return out, hErr
		}
		if !isValidIPv6Literal(decHost) {
			return out, fmt.Errorf("bracketed URL host %q is not a valid IPv6 literal", decHost)
		}
		out.host = decHost
		out.ipv6Bracket = true
		rem := hostPort[closeBr+1:]
		if rem != "" {
			if rem[0] != ':' {
				return out, fmt.Errorf("unexpected characters after closing bracket in authority")
			}
			pStr := rem[1:]
			out.portText = pStr
			if pStr != "" {
				pNum, pErr := parseStrictPort(pStr)
				if pErr != nil {
					return out, pErr
				}
				out.port = pNum
				out.hasPort = true
			}
		}
	} else {
		if strings.ContainsAny(hostPort, "[]") {
			return out, fmt.Errorf("unexpected bracket in unbracketed host")
		}
		if colonIdx := strings.IndexByte(hostPort, ':'); colonIdx >= 0 {
			if strings.IndexByte(hostPort[colonIdx+1:], ':') >= 0 {
				return out, fmt.Errorf("unbracketed IPv6 literal in authority")
			}
			decHost, hErr := percentDecodeOnceNoNUL(hostPort[:colonIdx])
			if hErr != nil {
				return out, hErr
			}
			out.host = decHost
			pStr := hostPort[colonIdx+1:]
			out.portText = pStr
			if pStr != "" {
				pNum, pErr := parseStrictPort(pStr)
				if pErr != nil {
					return out, pErr
				}
				out.port = pNum
				out.hasPort = true
			}
		} else {
			decHost, hErr := percentDecodeOnceNoNUL(hostPort)
			if hErr != nil {
				return out, hErr
			}
			out.host = decHost
		}
	}

	if out.host == "" || strings.ContainsAny(out.host, " \t\r\n") {
		return out, fmt.Errorf("empty or invalid host in authority")
	}
	return out, nil
}

func parseStrictPort(s string) (int, error) {
	if s == "" {
		return 0, fmt.Errorf("empty port")
	}
	if s[0] == '-' || s[0] == '+' {
		return 0, fmt.Errorf("signed port %q is not valid", s)
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return 0, fmt.Errorf("non-numeric port %q", s)
		}
	}
	p, err := strconv.Atoi(s)
	if err != nil || p < 1 || p > 65535 {
		return 0, fmt.Errorf("port %q outside [1, 65535]", s)
	}
	return p, nil
}

func percentDecodeOnceNoNUL(s string) (string, error) {
	if strings.IndexByte(s, '%') < 0 {
		if strings.IndexByte(s, 0) >= 0 {
			return "", fmt.Errorf("embedded NUL byte")
		}
		return s, nil
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == 0 {
			return "", fmt.Errorf("embedded NUL byte")
		}
		if s[i] == '%' && i+2 < len(s) {
			hi, ok1 := fromHexNibble(s[i+1])
			lo, ok2 := fromHexNibble(s[i+2])
			if ok1 && ok2 {
				val := (hi << 4) | lo
				if val == 0 {
					return "", fmt.Errorf("percent-encoded NUL byte %%00 is forbidden")
				}
				b.WriteByte(val)
				i += 2
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String(), nil
}
