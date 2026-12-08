package urlpolicy

import (
	"fmt"
	"strings"
)

// ErrorKind classifies refusal errors reported by [Policy] checks.
type ErrorKind string

// Error returns the canonical sentinel string for k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrURLRefused reports that an indirect destination or redirect was not
	// accepted by the caller's URL policy.
	ErrURLRefused ErrorKind = "transport/urlpolicy: url refused"
	// ErrInvalidURL reports that a URL or URL pattern failed RFC-3986
	// normalization.
	ErrInvalidURL ErrorKind = "transport/urlpolicy: invalid url"
)

// URLNormalizeError reports why a URL or URL pattern failed [NormalizeURL] or
// [NormalizeURLPattern], redacting any inline secrets from Value on display.
type URLNormalizeError struct {
	Value  string
	Detail string
	Cause  error
}

// Kind returns [ErrInvalidURL], or "" when e is nil.
func (e *URLNormalizeError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidURL
}

// Error formats the redacted URL value and normalization failure detail.
func (e *URLNormalizeError) Error() string {
	if e == nil {
		return ErrInvalidURL.Error()
	}
	red := RedactURL(e.Value)
	if e.Detail != "" && red != "" {
		return fmt.Sprintf("%s %q: %s", ErrInvalidURL, red, e.Detail)
	}
	if e.Detail != "" {
		return fmt.Sprintf("%s: %s", ErrInvalidURL, e.Detail)
	}
	return ErrInvalidURL.Error()
}

// Is reports whether target is [ErrInvalidURL].
func (e *URLNormalizeError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidURL
}

// Unwrap returns e.Cause, or nil when e is nil.
func (e *URLNormalizeError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// URLRefusedError reports a destination refused by [Policy], carrying the
// refused destination and its provenance with secret URL components removed.
type URLRefusedError struct {
	Target string
	Origin Origin
	Reason string
	Cause  error
}

// Kind returns [ErrURLRefused], or "" when e is nil.
func (e *URLRefusedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrURLRefused
}

// NewRefusedError constructs a [*URLRefusedError] whose Target and Origin.Base
// are sanitized via [RedactURL].
func NewRefusedError(req URLCheckRequest, reason string, cause error) *URLRefusedError {
	return &URLRefusedError{
		Target: RedactURL(req.Target),
		Origin: req.Origin.Sanitize(),
		Reason: sanitizeReason(reason, req),
		Cause:  cause,
	}
}

// Sanitized returns a copy of e with Target and Origin.Base sanitized via [RedactURL].
func (e *URLRefusedError) Sanitized() *URLRefusedError {
	if e == nil {
		return nil
	}
	origReq := URLCheckRequest{Target: e.Target, Origin: e.Origin}
	return &URLRefusedError{
		Target: RedactURL(e.Target),
		Origin: e.Origin.Sanitize(),
		Reason: sanitizeReason(e.Reason, origReq),
		Cause:  e.Cause,
	}
}

// IsURLPolicyRefusal reports that e represents a terminal URL-policy refusal.
func (e *URLRefusedError) IsURLPolicyRefusal() bool {
	return e != nil
}

// Error formats the redacted destination, sanitized provenance, and refusal reason.
func (e *URLRefusedError) Error() string {
	if e == nil {
		return ErrURLRefused.Error()
	}
	target := RedactURL(e.Target)
	origin := e.Origin.Sanitize()
	reason := sanitizeReason(e.Reason, URLCheckRequest{Target: e.Target, Origin: e.Origin})

	var detail strings.Builder
	detail.WriteString("url refused")
	if target != "" {
		fmt.Fprintf(&detail, " %q", target)
	}
	if origin.Kind != "" {
		fmt.Fprintf(&detail, " (origin: %s", origin.Kind)
		if origin.Source != "" {
			fmt.Fprintf(&detail, " from %s", origin.Source)
		}
		if origin.Key != "" {
			fmt.Fprintf(&detail, " key %s", origin.Key)
		}
		if origin.Base != "" {
			fmt.Fprintf(&detail, " base %q", origin.Base)
		}
		detail.WriteByte(')')
	}
	if reason != "" {
		detail.WriteString(": ")
		detail.WriteString(reason)
	}
	return detail.String()
}

// Is reports whether target is [ErrURLRefused].
func (e *URLRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrURLRefused
}

// Unwrap returns e.Cause, or nil when e is nil.
func (e *URLRefusedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func sanitizeReason(reason string, reqs ...URLCheckRequest) string {
	if reason == "" {
		return ""
	}
	scrub := func(s string) {
		if s == "" {
			return
		}
		if red := RedactURL(s); red != s {
			reason = strings.ReplaceAll(reason, s, red)
		}
	}
	for _, req := range reqs {
		scrub(req.Target)
		scrub(req.Origin.Base)
		scrub(req.Origin.Source)
	}
	return reason
}

// RedactURL removes secret URL components (userinfo credentials in hierarchical,
// network-path, malformed, helper-prefixed, and scp-like SSH addresses, query
// parameter values, and URL fragments) while retaining non-secret destination
// structure.
func RedactURL(raw string) string {
	if raw == "" {
		return ""
	}

	// Handle explicit remote-helper prefix `<helper>::<address>` before `://`.
	if helperIdx := strings.Index(raw, "::"); helperIdx > 0 && (helperIdx+2 >= len(raw) || raw[helperIdx+2] != '/') {
		if isHelperPrefix(raw[:helperIdx]) {
			return raw[:helperIdx+2] + RedactURL(raw[helperIdx+2:])
		}
	}

	// Handle hierarchical URLs with `://` (even if malformed for net/url.Parse).
	if schemeIdx := strings.Index(raw, "://"); schemeIdx > 0 && isSchemePrefix(raw[:schemeIdx]) {
		scheme := raw[:schemeIdx]
		rest := raw[schemeIdx+3:]
		return scheme + "://" + redactAuthorityPathQueryFragment(rest, true)
	}

	// Handle RFC 3986 network-path URLs (`//[userinfo@]host[:port][/path][?query][#frag]`),
	// while leaving plain UNC share paths (`//server/share`) untouched when they
	// carry no userinfo, query, or fragment secrets.
	if len(raw) > 2 && raw[0] == '/' && raw[1] == '/' && raw[2] != '/' {
		return "//" + redactAuthorityPathQueryFragment(raw[2:], true)
	}

	// Handle `file:/...` URLs without `//` (which still carry URL query/fragment components).
	if len(raw) > len("file:/") && strings.EqualFold(raw[:len("file:/")], "file:/") {
		return raw[:len("file:")] + redactAuthorityPathQueryFragment(raw[len("file:"):], false)
	}

	// Handle scp-like SSH syntax (`[user[:pass]@]host:path`,
	// `[user[:pass]@host:port]:path`, `user[:pass]@[::1]:path`), excluding
	// Windows drive-letter paths (`C:/...`, `C:\...`) and local paths whose
	// first slash precedes the separating colon (`./foo:bar`).
	if !isDrivePath(raw) {
		if redacted, ok := redactScpAddress(raw); ok {
			return redacted
		}
	}

	return raw
}

// RedactInlineURLs scans text for inline hierarchical (`scheme://...`),
// helper-prefixed (`helper::scheme://...`), and network-path (`//host/...`) URLs
// and redacts their credentials, query values, and fragments via [RedactURL]
// while preserving all surrounding bytes and whitespace (`\r`, `\n`, `\t`,
// spaces) verbatim.
func RedactInlineURLs(text string) string {
	if !strings.Contains(text, "//") {
		return text
	}
	var out strings.Builder
	out.Grow(len(text))
	written := 0
	for i := 0; i+1 < len(text); i++ {
		if text[i] != '/' || text[i+1] != '/' {
			continue
		}
		start := -1
		if i > 0 && text[i-1] == ':' {
			s := i - 1
			for s > 0 && (isASCIIAlphaNum(text[s-1]) || text[s-1] == '+' || text[s-1] == '-' || text[s-1] == '.') {
				s--
			}
			for s < i-1 && !isASCIIAlpha(text[s]) {
				s++
			}
			if s < i-1 && isASCIIAlpha(text[s]) {
				start = s
				if start >= 2 && text[start-2:start] == "::" {
					hs := start - 2
					for hs > 0 && (isASCIIAlphaNum(text[hs-1]) || text[hs-1] == '+' || text[hs-1] == '-' || text[hs-1] == '.' || text[hs-1] == '_') {
						hs--
					}
					if hs < start-2 {
						start = hs
					}
				}
			}
		} else if (i == 0 || isInlineURLBoundaryByte(text[i-1])) && i+2 < len(text) && text[i+2] != '/' {
			start = i
		}
		if start < 0 || start < written {
			continue
		}
		end := i + 2
		for end < len(text) && !isInlineURLStopByte(text[end]) {
			end++
		}
		for end > i+2 && isTrailingURLPunctuation(text[end-1]) {
			end--
		}
		out.WriteString(text[written:start])
		out.WriteString(RedactURL(text[start:end]))
		written = end
		i = end - 1
	}
	if written == 0 {
		return text
	}
	out.WriteString(text[written:])
	return out.String()
}

func isInlineURLBoundaryByte(b byte) bool {
	return b <= ' ' || b == '=' || b == '"' || b == '\'' || b == '(' || b == '[' || b == '<' || b == '{' || b == ',' || b == ';'
}

func isInlineURLStopByte(b byte) bool {
	return b <= ' ' || b == '"' || b == '\'' || b == '<' || b == '>' || b == ')' || b == ']' || b == '}'
}

func isTrailingURLPunctuation(b byte) bool {
	return b == '.' || b == ',' || b == ';'
}

func redactAuthorityPathQueryFragment(rest string, hasAuthority bool) string {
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

	var out strings.Builder
	if hasAuthority {
		authority := rest
		pathPart := ""
		if sepIdx := strings.IndexAny(rest, "/\\"); sepIdx >= 0 {
			authority = rest[:sepIdx]
			pathPart = rest[sepIdx:]
		}
		out.WriteString(stripAuthorityUserinfo(authority))
		out.WriteString(pathPart)
	} else {
		out.WriteString(rest)
	}

	if hasQuery && query != "" {
		out.WriteByte('?')
		out.WriteString(redactQuery(query))
	}
	return out.String()
}

func stripAuthorityUserinfo(authority string) string {
	if authority == "" {
		return ""
	}
	// Support bracketed IPv6 or `[user@host:port]` where `@` may appear before `[` or inside `[...]`.
	if openBr := strings.IndexByte(authority, '['); openBr >= 0 {
		if at := strings.LastIndexByte(authority[:openBr], '@'); at >= 0 {
			authority = authority[at+1:]
			openBr = strings.IndexByte(authority, '[')
		}
		if openBr == 0 {
			if closeBr := strings.IndexByte(authority, ']'); closeBr > 0 {
				inner := authority[1:closeBr]
				if at := strings.LastIndexByte(inner, '@'); at >= 0 {
					return "[" + inner[at+1:] + "]" + authority[closeBr+1:]
				}
				return authority
			}
		}
	}
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		return authority[at+1:]
	}
	return authority
}

func redactQuery(query string) string {
	var out strings.Builder
	start := 0
	for i := 0; i <= len(query); i++ {
		if i == len(query) || query[i] == '&' || query[i] == ';' {
			if start > 0 {
				out.WriteByte(query[start-1])
			}
			part := query[start:i]
			if part != "" {
				if eq := strings.IndexByte(part, '='); eq >= 0 {
					key := stripAuthorityUserinfo(part[:eq])
					out.WriteString(key)
					out.WriteString("=REDACTED")
				} else {
					out.WriteString("REDACTED")
				}
			}
			start = i + 1
		}
	}
	return out.String()
}

func isHelperPrefix(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		ch := s[i]
		if !isASCIIAlphaNum(ch) && ch != '+' && ch != '-' && ch != '.' && ch != '_' {
			return false
		}
	}
	return true
}

func isSchemePrefix(s string) bool {
	if s == "" || !isASCIIAlpha(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		ch := s[i]
		if !isASCIIAlphaNum(ch) && ch != '+' && ch != '-' && ch != '.' {
			return false
		}
	}
	return true
}

func redactScpAddress(raw string) (string, bool) {
	head := raw
	tail := ""
	if sep := strings.IndexAny(raw, "/\\"); sep >= 0 {
		head = raw[:sep]
		tail = raw[sep:]
	}
	if head == "" {
		return "", false
	}

	// Bracketed `[user@host:port]:path` form.
	if head[0] == '[' {
		closeBr := strings.IndexByte(head, ']')
		if closeBr > 0 && closeBr+1 < len(head) && head[closeBr+1] == ':' {
			inner := head[1:closeBr]
			if at := strings.LastIndexByte(inner, '@'); at >= 0 {
				return "[" + inner[at+1:] + "]" + head[closeBr+1:] + tail, true
			}
			return raw, true
		}
		return "", false
	}

	// `[user[:pass]@]host:path` or `user[:pass]@[::1]:path`.
	searchRegion := head
	if openBr := strings.IndexByte(head, '['); openBr >= 0 {
		searchRegion = head[:openBr]
	}
	if at := strings.LastIndexByte(searchRegion, '@'); at >= 0 {
		afterAt := head[at+1:]
		if findScpColon(afterAt) > 0 {
			return afterAt + tail, true
		}
		return "", false
	}

	if findScpColon(head) > 0 {
		return raw, true
	}
	return "", false
}

func isDrivePath(s string) bool {
	if len(s) < 2 || !isASCIIAlpha(s[0]) || s[1] != ':' {
		return false
	}
	return len(s) == 2 || s[2] == '/' || s[2] == '\\'
}

func findScpColon(s string) int {
	inBrackets := false
	for i := range len(s) {
		switch s[i] {
		case '[':
			inBrackets = true
		case ']':
			inBrackets = false
		case '/', '\\':
			if !inBrackets {
				return -1
			}
		case ':':
			if !inBrackets {
				return i
			}
		}
	}
	return -1
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isASCIIAlphaNum(b byte) bool {
	return isASCIIAlpha(b) || (b >= '0' && b <= '9')
}
