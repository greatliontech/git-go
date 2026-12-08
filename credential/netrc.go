package credential

import (
	"context"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
)

// NetrcEntry represents one `machine <host>` or `default` stanza parsed from a
// `.netrc` / `_netrc` file.
type NetrcEntry struct {
	Machine  string
	Default  bool
	Login    string
	Password string
	Account  string
}

// String redacts `Password` and `Account` in diagnostic output.
func (e NetrcEntry) String() string {
	if e.Default {
		return fmt.Sprintf("NetrcEntry{default=true, login=%q}", e.Login)
	}
	return fmt.Sprintf("NetrcEntry{machine=%q, login=%q}", e.Machine, e.Login)
}

// GoString redacts `Password` and `Account` in `%#v` output.
func (e NetrcEntry) GoString() string { return e.String() }

// Format implements [fmt.Formatter] so `%v`, `%+v`, and `%#v` redact `Password` and `Account`.
func (e NetrcEntry) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, e.String()) }

// ParseNetrc parses `.netrc` bytes (`machine`, `default`, `login`/`user`,
// `password`/`passwd`, `account`, and `macdef` blocks, including quoted and
// backslash-escaped tokens and `#` comments).
func ParseNetrc(data []byte) ([]NetrcEntry, error) {
	var entries []NetrcEntry
	var cur *NetrcEntry
	flush := func() {
		if cur != nil {
			entries = append(entries, *cur)
			cur = nil
		}
	}

	i := 0
	n := len(data)
	readValueToken := func(field, keyword string) (string, error) {
		idx := skipNetrcSpaceAndComments(data, i)
		if idx >= n {
			return "", &InvalidCredentialError{
				Phase:  PhaseValidate,
				Field:  field,
				Reason: fmt.Sprintf("netrc %q keyword missing value token", keyword),
			}
		}
		tok, _, nextIdx, err := readOneNetrcToken(data, idx)
		if err != nil {
			return "", err
		}
		i = nextIdx
		return tok, nil
	}

	for {
		i = skipNetrcSpaceAndComments(data, i)
		if i >= n {
			break
		}
		tok, quoted, nextIdx, err := readOneNetrcToken(data, i)
		if err != nil {
			return nil, err
		}
		i = nextIdx
		if quoted {
			continue
		}

		switch strings.ToLower(tok) {
		case "machine":
			flush()
			val, vErr := readValueToken("netrc.machine", "machine")
			if vErr != nil {
				return nil, vErr
			}
			cur = &NetrcEntry{Machine: normalizeNetrcMachine(val)}
		case "default":
			flush()
			cur = &NetrcEntry{Default: true}
		case "login", "user":
			val, vErr := readValueToken("netrc.login", tok)
			if vErr != nil {
				return nil, vErr
			}
			if cur != nil {
				cur.Login = val
			}
		case "password", "passwd":
			val, vErr := readValueToken("netrc.password", tok)
			if vErr != nil {
				return nil, vErr
			}
			if cur != nil {
				cur.Password = val
			}
		case "account":
			val, vErr := readValueToken("netrc.account", "account")
			if vErr != nil {
				return nil, vErr
			}
			if cur != nil {
				cur.Account = val
			}
		case "macdef":
			// Consume macro name on the same line (stopping before `#`, `\r`, or `\n`),
			// then skip macro body lines up to the first blank line or EOF.
			for i < n && (data[i] == ' ' || data[i] == '\t') {
				i++
			}
			if i >= n || data[i] == '\n' || data[i] == '\r' || data[i] == '#' {
				return nil, &InvalidCredentialError{
					Phase:  PhaseValidate,
					Field:  "netrc.macdef",
					Reason: "netrc 'macdef' missing macro name",
				}
			}
			for i < n && data[i] != '\n' {
				if data[i] == 0 {
					return nil, &InvalidCredentialError{Phase: PhaseValidate, Field: "netrc", Reason: "netrc contains NUL byte"}
				}
				i++
			}
			if i < n && data[i] == '\n' {
				i++
			}
			for i < n {
				lineStart := i
				for i < n && data[i] != '\n' {
					if data[i] == 0 {
						return nil, &InvalidCredentialError{Phase: PhaseValidate, Field: "netrc", Reason: "netrc contains NUL byte"}
					}
					i++
				}
				line := data[lineStart:i]
				if len(line) > 0 && line[len(line)-1] == '\r' {
					line = line[:len(line)-1]
				}
				if i < n && data[i] == '\n' {
					i++
				}
				if len(line) == 0 {
					break
				}
			}
		}
	}
	flush()
	return entries, nil
}

func skipNetrcSpaceAndComments(data []byte, i int) int {
	n := len(data)
	for i < n {
		c := data[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ',' {
			i++
			continue
		}
		if c == '#' {
			for i < n && data[i] != '\n' {
				i++
			}
			continue
		}
		break
	}
	return i
}

func normalizeNetrcMachine(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
		inner := trimmed[1 : len(trimmed)-1]
		if ip := net.ParseIP(inner); ip != nil && strings.Contains(inner, ":") {
			return strings.ToLower(ip.String())
		}
		return strings.ToLower(inner)
	}
	if ip := net.ParseIP(trimmed); ip != nil {
		return strings.ToLower(ip.String())
	}
	return strings.ToLower(trimmed)
}

func readOneNetrcToken(data []byte, start int) (tok string, quoted bool, next int, err error) {
	n := len(data)
	var b strings.Builder
	i := start

	if data[i] == '"' {
		quoted = true
		i++
		closed := false
		for i < n {
			c := data[i]
			if c == 0 {
				return "", true, i, &InvalidCredentialError{Phase: PhaseValidate, Field: "netrc", Reason: "netrc contains NUL byte"}
			}
			if c == '\\' {
				if i+1 >= n {
					return "", true, n, &InvalidCredentialError{Phase: PhaseValidate, Field: "netrc", Reason: "unterminated escape in quoted netrc token"}
				}
				esc, eErr := decodeNetrcEscape(data[i+1])
				if eErr != nil {
					return "", true, i + 2, eErr
				}
				b.WriteByte(esc)
				i += 2
				continue
			}
			if c == '"' {
				i++
				closed = true
				break
			}
			b.WriteByte(c)
			i++
		}
		if !closed {
			return "", true, i, &InvalidCredentialError{Phase: PhaseValidate, Field: "netrc", Reason: "unterminated quoted netrc token"}
		}
	} else {
		for i < n {
			c := data[i]
			if c == 0 {
				return "", quoted, i, &InvalidCredentialError{Phase: PhaseValidate, Field: "netrc", Reason: "netrc contains NUL byte"}
			}
			if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ',' || c == '#' {
				break
			}
			if c == '\\' {
				if i+1 >= n {
					return "", quoted, n, &InvalidCredentialError{Phase: PhaseValidate, Field: "netrc", Reason: "trailing backslash in netrc token"}
				}
				esc, eErr := decodeNetrcEscape(data[i+1])
				if eErr != nil {
					return "", quoted, i + 2, eErr
				}
				b.WriteByte(esc)
				i += 2
				continue
			}
			if c == '"' {
				quoted = true
				seg, _, nextIdx, sErr := readOneNetrcToken(data, i)
				if sErr != nil {
					return "", true, nextIdx, sErr
				}
				b.WriteString(seg)
				i = nextIdx
				continue
			}
			b.WriteByte(c)
			i++
		}
	}

	tok = b.String()
	if hasForbiddenControl(tok) {
		return "", quoted, i, &InvalidCredentialError{
			Phase:  PhaseValidate,
			Field:  "netrc",
			Reason: "decoded netrc token contains NUL, CR, or LF",
		}
	}
	return tok, quoted, i, nil
}

func decodeNetrcEscape(c byte) (byte, error) {
	switch c {
	case 0:
		return 0, &InvalidCredentialError{Phase: PhaseValidate, Field: "netrc", Reason: "escaped NUL in netrc token"}
	case 'n':
		return '\n', nil
	case 'r':
		return '\r', nil
	case 't':
		return '\t', nil
	default:
		return c, nil
	}
}

// NetrcOptions configures [NewNetrcSource] using plain scalar fields.
type NetrcOptions struct {
	Name         string
	AllowDefault bool
}

// DefaultNetrcOptions returns standard [NetrcOptions].
func DefaultNetrcOptions() NetrcOptions {
	return NetrcOptions{}
}

// NetrcSource is a read-only [Source] backed by parsed `.netrc` entries.
type NetrcSource struct {
	name         string
	allowDefault bool
	entries      []NetrcEntry
}

// NewNetrcSource parses `data` and constructs a read-only [NetrcSource].
func NewNetrcSource(data []byte, opts NetrcOptions) (*NetrcSource, error) {
	entries, err := ParseNetrc(data)
	if err != nil {
		return nil, err
	}
	name := opts.Name
	if name == "" {
		name = "netrc"
	}
	return &NetrcSource{
		name:         name,
		allowDefault: opts.AllowDefault,
		entries:      slices.Clone(entries),
	}, nil
}

// Name returns the netrc source's diagnostic name.
func (s *NetrcSource) Name() string {
	if s == nil {
		return "netrc"
	}
	return s.name
}

// String redacts secret entries in diagnostic output.
func (s *NetrcSource) String() string {
	if s == nil {
		return "NetrcSource{<nil>}"
	}
	return fmt.Sprintf("NetrcSource{name=%q, entries=%d, allowDefault=%v}", s.name, len(s.entries), s.allowDefault)
}

// GoString redacts secret entries in `%#v` output.
func (s *NetrcSource) GoString() string { return s.String() }

// Format implements [fmt.Formatter] so `%v`, `%+v`, and `%#v` never reflect
// into unexported secret-bearing entries.
func (s *NetrcSource) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, s.String()) }

// Get returns the first matching `machine` entry (or `default` entry only when
// `AllowDefault` is true) whose hostname and optional username match `req`.
func (s *NetrcSource) Get(ctx context.Context, req Request) (Credential, bool, error) {
	if ctx == nil {
		panic("credential: nil context.Context in NetrcSource.Get is misuse")
	}
	if err := req.Validate(); err != nil {
		return Credential{}, false, err
	}
	if err := ctx.Err(); err != nil {
		return Credential{}, false, err
	}
	if s == nil || req.Destination.Hostname() == "" {
		return Credential{}, false, nil
	}

	wantHost := req.Destination.Hostname()
	wantHelperHost := req.Destination.HelperHost()
	wantUser := req.Username
	originOnlyDest, err := req.Destination.WithPath("")
	if err != nil {
		return Credential{}, false, err
	}

	for _, e := range s.entries {
		if e.Default {
			if !s.allowDefault {
				continue
			}
		} else {
			normMachine := normalizeNetrcMachine(e.Machine)
			if normMachine != wantHost && e.Machine != wantHelperHost {
				continue
			}
		}
		if wantUser != "" && e.Login != wantUser {
			continue
		}
		if e.Login == "" && e.Password == "" {
			continue
		}
		cred, err := NewBasic(originOnlyDest, e.Login, e.Password, BasicOptions{})
		if err != nil {
			return Credential{}, false, err
		}
		return cred, true, nil
	}
	return Credential{}, false, nil
}

// ReportOutcome is a no-op on [NetrcSource] because netrc files are read-only.
func (s *NetrcSource) ReportOutcome(ctx context.Context, outcome Outcome) error {
	if ctx == nil {
		panic("credential: nil context.Context in NetrcSource.ReportOutcome is misuse")
	}
	if err := outcome.Validate(); err != nil {
		return err
	}
	return ctx.Err()
}
