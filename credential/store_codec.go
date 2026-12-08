package credential

import (
	"bytes"
	"fmt"
	"io"
	"strings"
)

// StoreEntry represents one credential URL entry in a `.git-credentials` file
// (`scheme://user:password@host[/path]`).
type StoreEntry struct {
	Protocol string
	Host     string
	Path     string
	Username string
	Password string
}

// String redacts `Password` if formatted diagnostically.
func (e StoreEntry) String() string {
	return fmt.Sprintf("StoreEntry{protocol=%q, host=%q, path=%q, username=%q}", e.Protocol, e.Host, e.Path, e.Username)
}

// GoString redacts `Password` in `%#v` output.
func (e StoreEntry) GoString() string { return e.String() }

// Format implements [fmt.Formatter] so `%v`, `%+v`, and `%#v` redact `Password`.
func (e StoreEntry) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, e.String()) }

// StoreQuery specifies field predicates for `.git-credentials` `get` and
// `erase` operations. Empty fields act as wildcards; when `Password` is
// non-empty, `entry.Password` must match it exactly.
type StoreQuery struct {
	Protocol string
	Host     string
	Path     string
	Username string
	Password string
}

// String redacts `Password` in diagnostic output.
func (q StoreQuery) String() string {
	return fmt.Sprintf("StoreQuery{protocol=%q, host=%q, path=%q, username=%q}", q.Protocol, q.Host, q.Path, q.Username)
}

// GoString redacts `Password` in `%#v` output.
func (q StoreQuery) GoString() string { return q.String() }

// Format implements [fmt.Formatter] so `%v`, `%+v`, and `%#v` redact `Password`.
func (q StoreQuery) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, q.String()) }

// IsBlank reports whether q specifies none of `Protocol`, `Host`, `Path`, or
// `Username`.
func (q StoreQuery) IsBlank() bool {
	return q.Protocol == "" && q.Host == "" && q.Path == "" && q.Username == ""
}

// Matches reports whether `entry` satisfies `q`.
func (q StoreQuery) Matches(entry StoreEntry) bool {
	return matchAttr(q.Protocol, entry.Protocol) &&
		matchAttr(q.Host, entry.Host) &&
		matchAttr(q.Path, entry.Path) &&
		matchAttr(q.Username, entry.Username) &&
		matchAttr(q.Password, entry.Password)
}

// FormatStoreLine encodes `entry` as a single LF-terminated `.git-credentials`
// line (`scheme://user:password@host[/path]\n`), percent-encoding bytes outside
// RFC 3986's unreserved set in `user`, `password`, and `host` (so `h:8443`
// becomes `h%3a8443`) and bytes outside RFC 3986's unreserved+reserved sets in
// `path` using lowercase hexadecimal.
func FormatStoreLine(entry StoreEntry) ([]byte, error) {
	if entry.Protocol == "" || (entry.Host == "" && entry.Path == "") || entry.Username == "" || entry.Password == "" {
		return nil, &InvalidCredentialError{
			Phase:  PhaseValidate,
			Field:  "store-entry",
			Reason: "credential store entry requires protocol, host or path, username, and password",
		}
	}
	if hasForbiddenControl(entry.Protocol) || !isValidScheme(strings.ToLower(entry.Protocol)) {
		return nil, &InvalidCredentialError{
			Phase:  PhaseValidate,
			Field:  "protocol",
			Reason: "invalid credential store protocol",
		}
	}
	if strings.ContainsAny(entry.Username, "\x00\n") ||
		strings.ContainsAny(entry.Password, "\x00\n") ||
		strings.ContainsAny(entry.Host, "\x00\n") ||
		strings.ContainsAny(entry.Path, "\x00\n") {
		return nil, &InvalidCredentialError{
			Phase:  PhaseValidate,
			Field:  "store-entry",
			Reason: "credential store entry contains NUL or LF",
		}
	}

	var buf bytes.Buffer
	buf.WriteString(entry.Protocol)
	buf.WriteString("://")
	appendPercentEncoded(&buf, entry.Username, isRFC3986Unreserved)
	buf.WriteByte(':')
	appendPercentEncoded(&buf, entry.Password, isRFC3986Unreserved)
	buf.WriteByte('@')
	if entry.Host != "" {
		appendPercentEncoded(&buf, entry.Host, isRFC3986Unreserved)
	}
	if entry.Path != "" {
		buf.WriteByte('/')
		appendPercentEncoded(&buf, strings.Trim(entry.Path, "/"), isRFC3986ReservedOrUnreserved)
	}
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}

// ParseStoreLine parses a single `.git-credentials` line (without trailing LF),
// returning `(entry, true)` only when it is a valid URL carrying both a
// non-empty username and non-empty password.
func ParseStoreLine(line []byte) (StoreEntry, bool) {
	if len(line) == 0 || bytes.IndexByte(line, 0) >= 0 || bytes.IndexByte(line, '\n') >= 0 {
		return StoreEntry{}, false
	}
	var m HelperMessage
	if err := populateHelperFromURL(&m, string(line)); err != nil {
		return StoreEntry{}, false
	}
	if m.Protocol == "" || m.Username == "" || m.Password == "" {
		return StoreEntry{}, false
	}
	return StoreEntry{
		Protocol: m.Protocol,
		Host:     m.Host,
		Path:     m.Path,
		Username: m.Username,
		Password: m.Password,
	}, true
}

// LookupStoreBytes returns the first [StoreEntry] in `data` matching `q`.
func LookupStoreBytes(data []byte, q StoreQuery) (StoreEntry, bool) {
	rem := data
	for len(rem) > 0 {
		line, rest := nextLFLine(rem)
		rem = rest
		if entry, ok := ParseStoreLine(line); ok && q.Matches(entry) {
			return entry, true
		}
	}
	return StoreEntry{}, false
}

// StoreInBytes returns updated `.git-credentials` file contents with `entry`
// prepended ahead of all non-matching lines (preserving comments and unparsed
// lines verbatim).
//
// When `entry` lacks any of `Protocol`, (`Host` or `Path`), `Username`, or
// `Password`, `StoreInBytes` returns `(data, false, nil)` without changing
// bytes.
func StoreInBytes(data []byte, entry StoreEntry) ([]byte, bool, error) {
	if entry.Protocol == "" || (entry.Host == "" && entry.Path == "") || entry.Username == "" || entry.Password == "" {
		return bytes.Clone(data), false, nil
	}
	formatted, err := FormatStoreLine(entry)
	if err != nil {
		return nil, false, err
	}

	q := StoreQuery{
		Protocol: entry.Protocol,
		Host:     entry.Host,
		Path:     entry.Path,
		Username: entry.Username,
	}
	var out bytes.Buffer
	out.Write(formatted)

	rem := data
	for len(rem) > 0 {
		line, rest := nextLFLine(rem)
		rem = rest
		if parsed, ok := ParseStoreLine(line); ok && q.Matches(parsed) {
			continue
		}
		out.Write(line)
		out.WriteByte('\n')
	}
	return out.Bytes(), true, nil
}

// EraseFromBytes removes every credential line in `data` matching `q` while
// preserving non-matching and unparsed lines verbatim. When `q.IsBlank` is
// true, `EraseFromBytes` returns `(data, false)` unchanged.
func EraseFromBytes(data []byte, q StoreQuery) ([]byte, bool) {
	if q.IsBlank() || len(data) == 0 {
		return bytes.Clone(data), false
	}

	var out bytes.Buffer
	changed := false
	rem := data
	for len(rem) > 0 {
		line, rest := nextLFLine(rem)
		rem = rest
		if parsed, ok := ParseStoreLine(line); ok && q.Matches(parsed) {
			changed = true
			continue
		}
		out.Write(line)
		out.WriteByte('\n')
	}
	if !changed {
		return bytes.Clone(data), false
	}
	return out.Bytes(), true
}

func nextLFLine(b []byte) (line []byte, rest []byte) {
	idx := bytes.IndexByte(b, '\n')
	if idx < 0 {
		return b, nil
	}
	return b[:idx], b[idx+1:]
}

func isRFC3986Unreserved(c byte) bool {
	return (c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9') ||
		c == '-' || c == '_' || c == '.' || c == '~'
}

func isRFC3986ReservedOrUnreserved(c byte) bool {
	if isRFC3986Unreserved(c) {
		return true
	}
	switch c {
	case '!', '*', '\'', '(', ')', ';', ':', '@', '&', '=', '+', '$', ',', '/', '?', '#', '[', ']':
		return true
	default:
		return false
	}
}

const lowerHexDigits = "0123456789abcdef"

func appendPercentEncoded(buf *bytes.Buffer, s string, safe func(byte) bool) {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if safe(c) {
			buf.WriteByte(c)
		} else {
			buf.WriteByte('%')
			buf.WriteByte(lowerHexDigits[c>>4])
			buf.WriteByte(lowerHexDigits[c&0x0f])
		}
	}
}
