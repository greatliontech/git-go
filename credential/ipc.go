package credential

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// MaxHelperLineBytes is Git's maximum single credential-helper attribute line
// length including its terminating LF.
const MaxHelperLineBytes = 65535

// HelperOp names the operation argument passed to a Git credential helper
// (`get`, `store`, or `erase`).
type HelperOp string

const (
	// HelperOpGet requests credential material matching the input attributes.
	HelperOpGet HelperOp = "get"
	// HelperOpStore records approved credential material.
	HelperOpStore HelperOp = "store"
	// HelperOpErase removes rejected or stale credential material.
	HelperOpErase HelperOp = "erase"
)

// Valid reports whether op is one of `get`, `store`, or `erase`.
func (op HelperOp) Valid() bool {
	return op == HelperOpGet || op == HelperOpStore || op == HelperOpErase
}

// HelperLimits configures finite resource bounds across credential-helper
// invocations. Zero values carry literal zero semantics (`0` bytes, `0`
// records, `0` calls, `0` idle wait); pass [DefaultHelperLimits] for standard
// finite limits. Negative values are rejected as [ErrInvalidCredential].
type HelperLimits struct {
	MaxBytes   int64
	MaxRecords int64
	MaxCalls   int
	IdleBound  time.Duration
}

// DefaultHelperLimits returns standard finite [HelperLimits] (`MaxBytes: 1 MiB`,
// `MaxRecords: 4096`, `MaxCalls: 32`, `IdleBound: 60s`).
func DefaultHelperLimits() HelperLimits {
	return HelperLimits{
		MaxBytes:   1 << 20,
		MaxRecords: 4096,
		MaxCalls:   32,
		IdleBound:  60 * time.Second,
	}
}

func validateHelperLimits(l HelperLimits) error {
	if l.MaxBytes < 0 {
		return &InvalidCredentialError{Phase: PhaseValidate, Field: "MaxBytes", Reason: "negative MaxBytes bound"}
	}
	if l.MaxRecords < 0 {
		return &InvalidCredentialError{Phase: PhaseValidate, Field: "MaxRecords", Reason: "negative MaxRecords bound"}
	}
	if l.MaxCalls < 0 {
		return &InvalidCredentialError{Phase: PhaseValidate, Field: "MaxCalls", Reason: "negative MaxCalls bound"}
	}
	if l.IdleBound < 0 {
		return &InvalidCredentialError{Phase: PhaseValidate, Field: "IdleBound", Reason: "negative IdleBound"}
	}
	return nil
}

// FormatHelperCommand resolves a Git `credential.helper` value and [HelperOp]
// into the exact shell command string Git invokes:
//   - leading `!`: `<spec[1:]> <op>`
//   - absolute path (`/...` or Windows drive `<letter>:/...` / `<letter>:\...`): `<spec> <op>`
//   - short name: `git credential-<spec> <op>`
func FormatHelperCommand(spec string, op HelperOp) (string, error) {
	if !op.Valid() {
		return "", &InvalidCredentialError{
			Phase:  PhaseValidate,
			Field:  "operation",
			Reason: "invalid helper operation",
		}
	}
	if spec == "" || hasForbiddenControl(spec) {
		return "", &InvalidCredentialError{
			Phase:  PhaseValidate,
			Field:  "helper",
			Reason: "helper specification is empty or contains control characters",
		}
	}
	var base string
	switch {
	case strings.HasPrefix(spec, "!"):
		base = spec[1:]
	case isAbsoluteHelperPath(spec):
		base = spec
	default:
		base = "git credential-" + spec
	}
	return base + " " + string(op), nil
}

func isAbsoluteHelperPath(s string) bool {
	if strings.HasPrefix(s, "/") {
		return true
	}
	if len(s) >= 3 && ((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z')) &&
		s[1] == ':' && (s[2] == '/' || s[2] == '\\') {
		return true
	}
	return false
}

// HelperMessage represents the attribute set exchanged on a Git credential
// helper's standard input or standard output. A positive `ExpiryUTC` (<
// `math.MaxInt64`) denotes an active expiration timestamp (`0` denotes no
// expiry).
type HelperMessage struct {
	CapAuthType       bool
	CapState          bool
	AuthType          string
	Credential        string
	Ephemeral         bool
	Protocol          string
	Host              string
	Path              string
	Username          string
	Password          string
	OAuthRefreshToken string
	ExpiryUTC         uint64
	WWWAuth           []string
	Continue          bool
	State             []string
	Quit              bool
}

// String redacts secret fields in diagnostic output.
func (m HelperMessage) String() string {
	return fmt.Sprintf("HelperMessage{protocol=%q, host=%q, path=%q, username=%q}", m.Protocol, m.Host, m.Path, m.Username)
}

// GoString redacts secret fields in `%#v` output.
func (m HelperMessage) GoString() string { return m.String() }

// Format implements [fmt.Formatter] so `%v`, `%+v`, and `%#v` redact secrets.
func (m HelperMessage) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, m.String()) }

// WriteHelperInput serializes msg to w in standard credential-helper attribute
// order, rejecting embedded NUL, CR, or LF bytes and lines exceeding
// [MaxHelperLineBytes], and gating capability-dependent attributes behind
// negotiated capability flags.
//
// allowAuthCap and allowStateCap indicate whether the authtype and state
// capabilities are active for this write (initial get announcement or mutually
// negotiated store/erase outcome).
func WriteHelperInput(w io.Writer, msg HelperMessage, allowAuthCap, allowStateCap bool) error {
	if msg.Protocol == "" {
		return &InvalidCredentialError{Phase: PhaseValidate, Field: "protocol", Reason: "helper input requires protocol"}
	}
	// Allow empty host only when path is non-empty (e.g.
	// `cert:///path/to/cert.pem`).
	if msg.Host == "" && msg.Path == "" {
		return &InvalidCredentialError{Phase: PhaseValidate, Field: "host", Reason: "helper input requires host or path"}
	}

	var buf bytes.Buffer
	writeItem := func(key, value string, includeEmpty bool) error {
		if value == "" && !includeEmpty {
			return nil
		}
		if hasForbiddenControl(value) {
			return &InvalidCredentialError{
				Phase:  PhaseValidate,
				Field:  key,
				Reason: fmt.Sprintf("credential helper attribute %q contains NUL, CR, or LF", key),
			}
		}
		lineLen := len(key) + 1 + len(value) + 1
		if lineLen > MaxHelperLineBytes {
			return &InvalidCredentialError{
				Phase:  PhaseValidate,
				Field:  key,
				Reason: fmt.Sprintf("credential helper attribute %q exceeds %d bytes", key, MaxHelperLineBytes),
			}
		}
		buf.WriteString(key)
		buf.WriteByte('=')
		buf.WriteString(value)
		buf.WriteByte('\n')
		return nil
	}

	if allowAuthCap && msg.CapAuthType {
		if err := writeItem("capability[]", "authtype", false); err != nil {
			return err
		}
	}
	if allowStateCap && msg.CapState {
		if err := writeItem("capability[]", "state", false); err != nil {
			return err
		}
	}
	if allowAuthCap && msg.CapAuthType {
		if err := writeItem("authtype", msg.AuthType, false); err != nil {
			return err
		}
		if err := writeItem("credential", msg.Credential, false); err != nil {
			return err
		}
		if msg.Ephemeral {
			if err := writeItem("ephemeral", "1", false); err != nil {
				return err
			}
		}
	}

	if err := writeItem("protocol", msg.Protocol, true); err != nil {
		return err
	}
	if err := writeItem("host", msg.Host, true); err != nil {
		return err
	}
	if err := writeItem("path", msg.Path, false); err != nil {
		return err
	}
	if err := writeItem("username", msg.Username, msg.Protocol == "cert" && msg.Host == ""); err != nil {
		return err
	}
	if err := writeItem("password", msg.Password, false); err != nil {
		return err
	}
	if err := writeItem("oauth_refresh_token", msg.OAuthRefreshToken, false); err != nil {
		return err
	}
	if msg.ExpiryUTC > 0 && msg.ExpiryUTC < math.MaxInt64 {
		if err := writeItem("password_expiry_utc", strconv.FormatUint(msg.ExpiryUTC, 10), false); err != nil {
			return err
		}
	}
	for _, wa := range msg.WWWAuth {
		if err := writeItem("wwwauth[]", wa, true); err != nil {
			return err
		}
	}
	if allowStateCap && msg.CapState {
		if msg.Continue {
			if err := writeItem("continue", "1", false); err != nil {
				return err
			}
		}
		for _, st := range msg.State {
			if err := writeItem("state[]", st, true); err != nil {
				return err
			}
		}
	}

	_, err := w.Write(buf.Bytes())
	return err
}

// ReadHelperOutput parses `key=value` lines from `r` into `acc` up to a blank
// line or EOF, enforcing 65535-byte line limits, NUL rejection, `url=` full
// reset semantics, and `limits`.
func ReadHelperOutput(r io.Reader, acc *HelperMessage, limits HelperLimits) (bytesRead int64, recordsRead int64, err error) {
	b, rec, _, err := readHelperOutputWithReset(r, acc, limits)
	return b, rec, err
}

func readHelperOutputWithReset(r io.Reader, acc *HelperMessage, limits HelperLimits) (bytesRead int64, recordsRead int64, sawURLReset bool, err error) {
	if err := validateHelperLimits(limits); err != nil {
		return 0, 0, false, err
	}
	if acc == nil {
		return 0, 0, false, &InvalidCredentialError{Phase: PhaseGet, Field: "accumulator", Reason: "nil HelperMessage"}
	}

	var lineBuf []byte
	var one [1]byte
	for {
		n, rErr := r.Read(one[:])
		if n > 0 {
			bytesRead++
			if bytesRead > limits.MaxBytes {
				return bytesRead, recordsRead, sawURLReset, &SourceFailedError{
					Phase:     PhaseGet,
					LimitName: "bytes",
					Limit:     limits.MaxBytes,
					Observed:  bytesRead,
					Reason:    "helper output exceeded byte limit",
				}
			}
			lineBuf = append(lineBuf, one[0])
			if len(lineBuf) > MaxHelperLineBytes {
				return bytesRead, recordsRead, sawURLReset, &InvalidCredentialError{
					Phase:  PhaseGet,
					Field:  "line",
					Reason: fmt.Sprintf("helper output line exceeds %d bytes", MaxHelperLineBytes),
				}
			}
			if one[0] == 0 {
				return bytesRead, recordsRead, sawURLReset, &InvalidCredentialError{
					Phase:  PhaseGet,
					Field:  "line",
					Reason: "helper output contains NUL byte",
				}
			}
		}

		isEOL := n > 0 && one[0] == '\n'
		isEOF := errors.Is(rErr, io.EOF)
		if rErr != nil && !isEOF {
			return bytesRead, recordsRead, sawURLReset, &SourceFailedError{
				Phase: PhaseGet,
				Cause: RedactError(rErr),
			}
		}
		if !isEOL && !isEOF {
			continue
		}

		if len(lineBuf) == 0 && isEOF {
			break
		}
		rawLine := lineBuf
		lineBuf = lineBuf[:0]
		if len(rawLine) > 0 && rawLine[len(rawLine)-1] == '\n' {
			rawLine = rawLine[:len(rawLine)-1]
		}
		if len(rawLine) > 0 && rawLine[len(rawLine)-1] == '\r' {
			rawLine = rawLine[:len(rawLine)-1]
		}
		// Blank line terminates the helper record set.
		if len(rawLine) == 0 {
			break
		}

		recordsRead++
		if recordsRead > limits.MaxRecords {
			return bytesRead, recordsRead, sawURLReset, &SourceFailedError{
				Phase:     PhaseGet,
				LimitName: "records",
				Limit:     limits.MaxRecords,
				Observed:  recordsRead,
				Reason:    "helper output exceeded record limit",
			}
		}

		eq := bytes.IndexByte(rawLine, '=')
		if eq < 0 {
			return bytesRead, recordsRead, sawURLReset, &InvalidCredentialError{
				Phase:  PhaseGet,
				Field:  "record",
				Reason: "malformed helper line missing '='",
			}
		}
		key := string(rawLine[:eq])
		val := string(rawLine[eq+1:])
		if key == "url" {
			sawURLReset = true
		}
		if err := applyHelperRecord(acc, key, val); err != nil {
			return bytesRead, recordsRead, sawURLReset, err
		}
		if isEOF {
			break
		}
	}
	return bytesRead, recordsRead, sawURLReset, nil
}

func applyHelperRecord(acc *HelperMessage, key, val string) error {
	switch key {
	case "protocol":
		acc.Protocol = val
	case "host":
		acc.Host = val
	case "path":
		acc.Path = val
	case "username":
		acc.Username = val
	case "password":
		acc.Password = val
	case "credential":
		acc.Credential = val
	case "authtype":
		acc.AuthType = val
	case "oauth_refresh_token":
		acc.OAuthRefreshToken = val
	case "ephemeral":
		b, err := parseGitBoolAttr("ephemeral", val)
		if err != nil {
			return err
		}
		acc.Ephemeral = b
	case "continue":
		b, err := parseGitBoolAttr("continue", val)
		if err != nil {
			return err
		}
		acc.Continue = b
	case "quit":
		b, err := parseGitBoolAttr("quit", val)
		if err != nil {
			return err
		}
		acc.Quit = b
	case "wwwauth[]":
		acc.WWWAuth = append(acc.WWWAuth, val)
	case "state[]":
		acc.State = append(acc.State, val)
	case "capability[]":
		switch val {
		case "authtype":
			acc.CapAuthType = true
		case "state":
			acc.CapState = true
		}
	case "password_expiry_utc":
		acc.ExpiryUTC = parseHelperExpiryUTC(val)
	case "url":
		// `url=` clears the entire accumulated credential before parsing
		// `<protocol>://[<username>[:<password>]@]<host>[/<path>]`.
		*acc = HelperMessage{}
		if err := populateHelperFromURL(acc, val); err != nil {
			return err
		}
	default:
		// Unknown attributes are ignored.
	}
	return nil
}

func parseGitBoolAttr(field, val string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "true", "yes", "on":
		return true, nil
	case "false", "no", "off", "":
		return false, nil
	default:
		n, err := strconv.ParseInt(strings.TrimSpace(val), 10, 64)
		if err != nil {
			return false, &InvalidCredentialError{
				Phase:  PhaseGet,
				Field:  field,
				Reason: fmt.Sprintf("invalid boolean attribute value for %s", field),
			}
		}
		return n != 0, nil
	}
}

// parseHelperExpiryUTC matches native Git's `password_expiry_utc` parsing:
// decimal Unix seconds, with 0, non-digits, or overflow interpreted as no
// expiry (`0`).
func parseHelperExpiryUTC(val string) uint64 {
	if val == "" {
		return 0
	}
	for i := 0; i < len(val); i++ {
		if val[i] < '0' || val[i] > '9' {
			return 0
		}
	}
	u, err := strconv.ParseUint(val, 10, 64)
	if err != nil || u == 0 || u >= math.MaxInt64 {
		return 0
	}
	return u
}

func populateHelperFromURL(acc *HelperMessage, raw string) error {
	schemeEnd := strings.Index(raw, "://")
	if schemeEnd <= 0 {
		return &InvalidCredentialError{
			Phase:  PhaseGet,
			Field:  "url",
			Reason: "credential url attribute has no scheme",
		}
	}
	protocol := raw[:schemeEnd]
	cp := raw[schemeEnd+3:]

	slashIdx := strings.IndexAny(cp, "/?#")
	authHost := cp
	rest := ""
	if slashIdx >= 0 {
		authHost = cp[:slashIdx]
		rest = cp[slashIdx:]
	}

	atIdx := strings.IndexByte(authHost, '@')
	colonIdx := strings.IndexByte(authHost, ':')
	var rawHost string
	if atIdx < 0 {
		rawHost = authHost
	} else if colonIdx < 0 || atIdx <= colonIdx {
		uDec, err := percentDecodeOnce(authHost[:atIdx])
		if err != nil {
			return err
		}
		acc.Username = uDec
		rawHost = authHost[atIdx+1:]
	} else {
		uDec, err := percentDecodeOnce(authHost[:colonIdx])
		if err != nil {
			return err
		}
		pDec, err := percentDecodeOnce(authHost[colonIdx+1 : atIdx])
		if err != nil {
			return err
		}
		acc.Username = uDec
		acc.Password = pDec
		rawHost = authHost[atIdx+1:]
	}

	hDec, err := percentDecodeOnce(rawHost)
	if err != nil {
		return err
	}
	acc.Protocol = protocol
	acc.Host = hDec

	rest = strings.TrimLeft(rest, "/")
	if rest != "" {
		pathDec, err := percentDecodeOnce(rest)
		if err != nil {
			return err
		}
		for len(pathDec) > 1 && strings.HasSuffix(pathDec, "/") {
			pathDec = pathDec[:len(pathDec)-1]
		}
		acc.Path = pathDec
	}

	for _, pair := range [][2]string{
		{"protocol", acc.Protocol},
		{"host", acc.Host},
		{"path", acc.Path},
		{"username", acc.Username},
		{"password", acc.Password},
	} {
		if strings.ContainsAny(pair[1], "\x00\n") {
			return &InvalidCredentialError{
				Phase:  PhaseGet,
				Field:  pair[0],
				Reason: fmt.Sprintf("decoded credential url %s contains NUL or LF", pair[0]),
			}
		}
	}
	return nil
}

func percentDecodeOnce(s string) (string, error) {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == 0 {
			return "", &InvalidCredentialError{
				Phase:  PhaseGet,
				Field:  "url",
				Reason: "credential url contains NUL byte",
			}
		}
		if s[i] == '%' && i+2 < len(s) {
			hi, ok1 := fromHexDigit(s[i+1])
			lo, ok2 := fromHexDigit(s[i+2])
			if ok1 && ok2 {
				val := (hi << 4) | lo
				if val == 0 {
					return "", &InvalidCredentialError{
						Phase:  PhaseGet,
						Field:  "url",
						Reason: "decoded credential url contains NUL byte",
					}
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

func fromHexDigit(c byte) (byte, bool) {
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

// ProgramPermissionChecker gates execution of external credential helpers.
type ProgramPermissionChecker interface {
	CheckProgram(ctx context.Context, helperSpec string, role string) error
}

// ProgramPermissionCheckerFunc adapts an ordinary function to [ProgramPermissionChecker].
type ProgramPermissionCheckerFunc func(ctx context.Context, helperSpec string, role string) error

// CheckProgram invokes f, refusing execution if f is nil.
func (f ProgramPermissionCheckerFunc) CheckProgram(ctx context.Context, helperSpec string, role string) error {
	if ctx == nil {
		panic("credential: nil context.Context in ProgramPermissionCheckerFunc.CheckProgram is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if f == nil {
		return &ProgramRefusedError{
			Helper: helperSpec,
			Role:   role,
			Reason: "nil ProgramPermissionCheckerFunc",
		}
	}
	return f(ctx, helperSpec, role)
}

// HelperInvocation describes one helper execution passed to [HelperRunner].
type HelperInvocation struct {
	Spec        string
	Command     string
	Operation   HelperOp
	Input       []byte
	WantOutput  bool
	IdleTimeout time.Duration
}

// String redacts secret-bearing `Input` bytes in diagnostic output.
func (inv HelperInvocation) String() string {
	return fmt.Sprintf("HelperInvocation{op=%s, spec=%q, inputBytes=%d}", inv.Operation, RedactText(inv.Spec), len(inv.Input))
}

// GoString redacts `Input` bytes in `%#v` output.
func (inv HelperInvocation) GoString() string { return inv.String() }

// Format implements [fmt.Formatter] so `%v`, `%+v`, and `%#v` never dump secret
// helper stdin lines.
func (inv HelperInvocation) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, inv.String()) }

// HelperRunner executes a resolved credential-helper invocation (`get`,
// `store`, or `erase`) and returns its standard output bytes.
type HelperRunner interface {
	RunHelper(ctx context.Context, inv HelperInvocation) (stdout []byte, err error)
}

// HelperRunnerFunc adapts an ordinary function to [HelperRunner].
type HelperRunnerFunc func(ctx context.Context, inv HelperInvocation) ([]byte, error)

// RunHelper invokes f, failing with [ErrSourceFailed] if f is nil.
func (f HelperRunnerFunc) RunHelper(ctx context.Context, inv HelperInvocation) ([]byte, error) {
	if ctx == nil {
		panic("credential: nil context.Context in HelperRunnerFunc.RunHelper is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f == nil {
		return nil, &SourceFailedError{
			Phase:  PhaseGet,
			Source: inv.Spec,
			Reason: "nil HelperRunnerFunc",
		}
	}
	return f(ctx, inv)
}

// HelperSourceOptions configures [NewHelperSource] using plain scalar fields.
type HelperSourceOptions struct {
	Name               string
	EnableCapabilities bool
	Limits             HelperLimits
}

// DefaultHelperSourceOptions returns standard helper-source options with
// `authtype` and `state` capability announcements enabled and
// [DefaultHelperLimits].
func DefaultHelperSourceOptions() HelperSourceOptions {
	return HelperSourceOptions{
		Name:               "git-helper",
		EnableCapabilities: true,
		Limits:             DefaultHelperLimits(),
	}
}

// HelperSource implements [Source] over an ordered list of Git credential
// helpers, accumulating partial `username`/`password` answers across helpers,
// enforcing destination-rebinding protection, multistage `state[]` forwarding,
// capability gating on `store`/`erase`, and aggregate byte/record/call bounds.
type HelperSource struct {
	name       string
	helpers    []string
	permission ProgramPermissionChecker
	runner     HelperRunner
	enableCaps bool
	limits     HelperLimits
}

// NewHelperSource validates `(helpers, perm, runner, opts)` and constructs a
// [HelperSource].
func NewHelperSource(
	helpers []string,
	perm ProgramPermissionChecker,
	runner HelperRunner,
	opts HelperSourceOptions,
) (*HelperSource, error) {
	if err := validateHelperLimits(opts.Limits); err != nil {
		return nil, err
	}
	if runner == nil {
		return nil, &InvalidCredentialError{
			Phase:  PhaseValidate,
			Field:  "runner",
			Reason: "HelperSource requires a HelperRunner",
		}
	}
	if fn, ok := runner.(HelperRunnerFunc); ok && fn == nil {
		return nil, &InvalidCredentialError{
			Phase:  PhaseValidate,
			Field:  "runner",
			Reason: "nil HelperRunnerFunc",
		}
	}
	for _, h := range helpers {
		if _, err := FormatHelperCommand(h, HelperOpGet); err != nil {
			return nil, err
		}
	}
	name := opts.Name
	if name == "" {
		name = "git-helper"
	}
	return &HelperSource{
		name:       name,
		helpers:    slices.Clone(helpers),
		permission: perm,
		runner:     runner,
		enableCaps: opts.EnableCapabilities,
		limits:     opts.Limits,
	}, nil
}

// Name returns the helper source's diagnostic name.
func (s *HelperSource) Name() string {
	if s == nil {
		return "git-helper"
	}
	return s.name
}

// String returns a secret-free diagnostic summary of s.
func (s *HelperSource) String() string {
	if s == nil {
		return "HelperSource{<nil>}"
	}
	return fmt.Sprintf("HelperSource{name=%q, helpers=%d, enableCapabilities=%v}", s.name, len(s.helpers), s.enableCaps)
}

// GoString returns [HelperSource.String].
func (s *HelperSource) GoString() string { return s.String() }

// Format implements [fmt.Formatter] without printing raw `!` helper scripts.
func (s *HelperSource) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, s.String()) }

func (s *HelperSource) checkPermission(ctx context.Context, helperSpec string, secrets ...string) error {
	safeSpec := RedactText(helperSpec, secrets...)
	if s.permission == nil {
		return &ProgramRefusedError{
			Helper: safeSpec,
			Role:   "credential-helper",
			Reason: "program permission checker is required to run external credential helper",
		}
	}
	if fn, ok := s.permission.(ProgramPermissionCheckerFunc); ok && fn == nil {
		return &ProgramRefusedError{
			Helper: safeSpec,
			Role:   "credential-helper",
			Reason: "program permission checker is required to run external credential helper",
		}
	}
	if err := s.permission.CheckProgram(ctx, helperSpec, "credential-helper"); err != nil {
		if cErr, ok := callerCancellationError(ctx, err, secrets...); ok {
			return cErr
		}
		if errors.Is(err, ErrProgramRefused) || errors.Is(err, ErrSourceFailed) {
			return redactPassthroughError(err, secrets...)
		}
		return &ProgramRefusedError{
			Helper: safeSpec,
			Role:   "credential-helper",
			Reason: RedactError(err, secrets...).Error(),
		}
	}
	return nil
}

// Get queries configured helpers in order until a complete
// `username`+`password` or `authtype`+`credential` answer is assembled.
func (s *HelperSource) Get(ctx context.Context, req Request) (Credential, bool, error) {
	if ctx == nil {
		panic("credential: nil context.Context in HelperSource.Get is misuse")
	}
	if err := req.Validate(); err != nil {
		return Credential{}, false, err
	}
	if err := ctx.Err(); err != nil {
		return Credential{}, false, err
	}
	if s == nil || len(s.helpers) == 0 {
		return Credential{}, false, nil
	}

	helperDest := req.Destination.WithoutHTTPPath(req.UseHTTPPath)
	expectedProto := helperDest.Scheme()
	expectedHost := helperDest.HelperHost()

	initialAuthCap := s.enableCaps
	initialStateCap := s.enableCaps
	toSendState := slices.Clone(req.State)

	work := HelperMessage{
		Protocol: expectedProto,
		Host:     expectedHost,
		Path:     helperDest.Path(),
		Username: req.Username,
		WWWAuth:  slices.Clone(req.WWWAuth),
	}

	var totalBytes int64
	var totalRecords int64
	calls := 0

	collectSecrets := func() []string {
		out := []string{work.Password, work.Credential, work.OAuthRefreshToken}
		out = append(out, toSendState...)
		out = append(out, work.State...)
		return out
	}

	for _, spec := range s.helpers {
		calls++
		if calls > s.limits.MaxCalls {
			return Credential{}, false, &SourceFailedError{
				Destination: req.Destination,
				Phase:       PhaseGet,
				Source:      spec,
				LimitName:   "calls",
				Limit:       int64(s.limits.MaxCalls),
				Observed:    int64(calls),
				Reason:      "credential helper call limit exhausted",
			}
		}

		cmd, err := FormatHelperCommand(spec, HelperOpGet)
		if err != nil {
			return Credential{}, false, err
		}
		inMsg := work
		inMsg.CapAuthType = initialAuthCap
		inMsg.CapState = initialStateCap
		inMsg.State = toSendState

		var inBuf bytes.Buffer
		if err := WriteHelperInput(&inBuf, inMsg, initialAuthCap, initialStateCap); err != nil {
			return Credential{}, false, err
		}
		if err := s.checkPermission(ctx, spec, collectSecrets()...); err != nil {
			return Credential{}, false, err
		}
		if err := ctx.Err(); err != nil {
			return Credential{}, false, err
		}
		if s.limits.IdleBound == 0 {
			return Credential{}, false, &SourceFailedError{
				Destination: req.Destination,
				Phase:       PhaseGet,
				Source:      RedactText(spec, collectSecrets()...),
				LimitName:   "idle",
				Limit:       0,
				Reason:      "credential helper idle bound exhausted",
			}
		}

		outBytes, runErr := s.runner.RunHelper(ctx, HelperInvocation{
			Spec:        spec,
			Command:     cmd,
			Operation:   HelperOpGet,
			Input:       inBuf.Bytes(),
			WantOutput:  true,
			IdleTimeout: s.limits.IdleBound,
		})
		if runErr != nil {
			return Credential{}, false, wrapHelperRunError(ctx, req.Destination, PhaseGet, spec, runErr, collectSecrets()...)
		}

		remBytes := s.limits.MaxBytes - totalBytes
		if remBytes < 0 {
			remBytes = 0
		}
		remRecords := s.limits.MaxRecords - totalRecords
		if remRecords < 0 {
			remRecords = 0
		}
		remLimits := HelperLimits{
			MaxBytes:   remBytes,
			MaxRecords: remRecords,
			MaxCalls:   s.limits.MaxCalls,
			IdleBound:  s.limits.IdleBound,
		}

		bRead, rRead, sawURLReset, pErr := readHelperOutputWithReset(bytes.NewReader(outBytes), &work, remLimits)
		totalBytes += bRead
		totalRecords += rRead
		if sawURLReset {
			// `url=` resets the entire accumulated credential including capabilities and
			// queued continuation `state[]` headers.
			initialAuthCap = false
			initialStateCap = false
			toSendState = nil
		}
		if pErr != nil {
			var sf *SourceFailedError
			if errors.As(pErr, &sf) && sf != nil {
				sf.Destination = req.Destination
				sf.Source = spec
				if sf.LimitName == "bytes" {
					sf.Limit = s.limits.MaxBytes
					sf.Observed = totalBytes
				} else if sf.LimitName == "records" {
					sf.Limit = s.limits.MaxRecords
					sf.Observed = totalRecords
				}
				return Credential{}, false, sf
			}
			var ic *InvalidCredentialError
			if errors.As(pErr, &ic) && ic != nil {
				ic.Destination = req.Destination
				ic.Source = spec
				return Credential{}, false, ic
			}
			return Credential{}, false, pErr
		}

		// Verify helper did not rebind `(protocol, host, port)`.
		if work.Protocol != expectedProto || work.Host != expectedHost {
			ansDest, dErr := NewDestination(work.Protocol, work.Host, work.Path)
			if dErr != nil || !ansDest.SameOrigin(req.Destination) {
				return Credential{}, false, &InvalidCredentialError{
					Destination: req.Destination,
					Phase:       PhaseGet,
					Source:      spec,
					Field:       "destination",
					Reason:      "helper attempted to rebind credential destination",
				}
			}
		}
		if expectedHost == "" && work.Path == "" {
			return Credential{}, false, &InvalidCredentialError{
				Destination: req.Destination,
				Phase:       PhaseGet,
				Source:      spec,
				Field:       "path",
				Reason:      "helper cleared required path on hostless destination",
			}
		}
		if work.Path != "" && !PathCovers(work.Path, req.Destination.Path()) {
			return Credential{}, false, &InvalidCredentialError{
				Destination: req.Destination,
				Phase:       PhaseGet,
				Source:      spec,
				Field:       "path",
				Reason:      "helper returned path incompatible with pending destination",
			}
		}

		// Discard expired secrets so later helpers can still answer.
		if work.ExpiryUTC > 0 && work.ExpiryUTC < math.MaxInt64 {
			if req.Now.IsZero() {
				return Credential{}, false, &InvalidCredentialError{
					Destination: req.Destination,
					Phase:       PhaseGet,
					Source:      spec,
					Field:       "Now",
					Reason:      "current time Now is required to evaluate helper password_expiry_utc",
				}
			}
			if int64(work.ExpiryUTC) < req.Now.Unix() {
				work.Password = ""
				work.Credential = ""
				work.ExpiryUTC = 0
			}
		}

		negotiatedAuth := initialAuthCap && work.CapAuthType
		negotiatedState := initialStateCap && work.CapState
		credDest, dErr := req.Destination.WithPath(work.Path)
		if dErr != nil {
			var ic *InvalidCredentialError
			if errors.As(dErr, &ic) && ic != nil {
				ic.Destination = req.Destination
				ic.Phase = PhaseGet
				ic.Source = spec
			}
			return Credential{}, false, dErr
		}

		// Check completion BEFORE testing `quit`.
		if work.Credential != "" {
			if work.AuthType == "" {
				return Credential{}, false, &InvalidCredentialError{
					Destination: req.Destination,
					Phase:       PhaseGet,
					Source:      spec,
					Field:       "authtype",
					Reason:      "helper supplied credential field without authtype",
				}
			}
			var exp time.Time
			if work.ExpiryUTC > 0 && work.ExpiryUTC < math.MaxInt64 {
				exp = time.Unix(int64(work.ExpiryUTC), 0).UTC()
			}
			var nextState []string
			if negotiatedState {
				nextState = work.State
			}
			cred, cErr := NewAuthorization(credDest, work.AuthType, work.Credential, AuthOptions{
				Username:          work.Username,
				OAuthRefreshToken: work.OAuthRefreshToken,
				ExpiryUTC:         exp,
				Ephemeral:         work.Ephemeral,
				Continue:          negotiatedState && work.Continue,
				State:             nextState,
				NegotiatedAuthCap: negotiatedAuth,
				NegotiatedState:   negotiatedState,
			})
			if cErr != nil {
				return Credential{}, false, cErr
			}
			return cred, true, nil
		}

		if isCompleteBasicMaterial(expectedProto, expectedHost, work.Path, work.Username, work.Password) {
			var exp time.Time
			if work.ExpiryUTC > 0 && work.ExpiryUTC < math.MaxInt64 {
				exp = time.Unix(int64(work.ExpiryUTC), 0).UTC()
			}
			var nextState []string
			if negotiatedState {
				nextState = work.State
			}
			cred, cErr := NewBasic(credDest, work.Username, work.Password, BasicOptions{
				OAuthRefreshToken: work.OAuthRefreshToken,
				ExpiryUTC:         exp,
				Ephemeral:         work.Ephemeral,
				Continue:          negotiatedState && work.Continue,
				State:             nextState,
				NegotiatedAuthCap: negotiatedAuth,
				NegotiatedState:   negotiatedState,
			})
			if cErr != nil {
				return Credential{}, false, cErr
			}
			return cred, true, nil
		}

		if work.Quit {
			return Credential{}, false, &NoCredentialError{
				Destination: req.Destination,
				Phase:       PhaseGet,
				Source:      spec,
				Quit:        true,
				Reason:      "credential helper requested quit",
			}
		}
	}

	return Credential{}, false, nil
}

// ReportOutcome sends `store` (on approval) or `erase` (on rejection) to every
// configured helper, forwarding `authtype`/`credential`/`ephemeral` and
// `state[]` only when mutually negotiated.
func (s *HelperSource) ReportOutcome(ctx context.Context, outcome Outcome) error {
	if ctx == nil {
		panic("credential: nil context.Context in HelperSource.ReportOutcome is misuse")
	}
	if err := outcome.Validate(); err != nil {
		return err
	}
	cred := outcome.Credential
	dest := outcome.Destination
	if dest.IsZero() {
		dest = cred.Destination()
	}
	expTime, hasExp := cred.Expiry()
	if outcome.Kind == OutcomeApproved && hasExp && outcome.Now.IsZero() {
		return &InvalidCredentialError{
			Destination: dest,
			Phase:       PhaseApprove,
			Source:      s.Name(),
			Field:       "Now",
			Reason:      "current time Now is required to approve an expiring credential",
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil || len(s.helpers) == 0 {
		return nil
	}

	helperDest := dest.WithoutHTTPPath(outcome.UseHTTPPath)

	var op HelperOp
	var phase Phase
	switch outcome.Kind {
	case OutcomeApproved:
		op = HelperOpStore
		phase = PhaseApprove
		hasBasic := isCompleteBasicMaterial(helperDest.Scheme(), helperDest.HelperHost(), helperDest.Path(), cred.Username(), cred.Password())
		hasAuth := cred.AuthType() != "" && cred.SecretValue() != ""
		if (!hasBasic && !hasAuth) || (hasExp && cred.ExpiredAt(outcome.Now)) {
			return nil
		}
	case OutcomeRejected:
		op = HelperOpErase
		phase = PhaseReject
	}

	credAuthCap, credStateCap := cred.NegotiatedCapabilities()
	allowAuth := s.enableCaps && credAuthCap
	allowState := s.enableCaps && credStateCap

	var expUnix uint64
	if hasExp && expTime.Unix() > 0 && expTime.Unix() < math.MaxInt64 {
		expUnix = uint64(expTime.Unix())
	}

	msg := HelperMessage{
		CapAuthType:       allowAuth,
		CapState:          allowState,
		AuthType:          cred.AuthType(),
		Credential:        cred.SecretValue(),
		Ephemeral:         cred.Ephemeral(),
		Protocol:          helperDest.Scheme(),
		Host:              helperDest.HelperHost(),
		Path:              helperDest.Path(),
		Username:          cred.Username(),
		Password:          cred.Password(),
		OAuthRefreshToken: cred.OAuthRefreshToken(),
		ExpiryUTC:         expUnix,
		State:             cred.StateHeaders(),
	}

	var inBuf bytes.Buffer
	if err := WriteHelperInput(&inBuf, msg, allowAuth, allowState); err != nil {
		return err
	}

	for idx, spec := range s.helpers {
		if idx+1 > s.limits.MaxCalls {
			return &SourceFailedError{
				Destination: dest,
				Phase:       phase,
				Source:      spec,
				LimitName:   "calls",
				Limit:       int64(s.limits.MaxCalls),
				Observed:    int64(idx + 1),
				Reason:      "credential helper call limit exhausted",
			}
		}
		cmd, err := FormatHelperCommand(spec, op)
		if err != nil {
			return err
		}
		if err := s.checkPermission(ctx, spec, cred.Secrets()...); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.limits.IdleBound == 0 {
			return &SourceFailedError{
				Destination: dest,
				Phase:       phase,
				Source:      RedactText(spec, cred.Secrets()...),
				LimitName:   "idle",
				Limit:       0,
				Reason:      "credential helper idle bound exhausted",
			}
		}
		if _, runErr := s.runner.RunHelper(ctx, HelperInvocation{
			Spec:        spec,
			Command:     cmd,
			Operation:   op,
			Input:       inBuf.Bytes(),
			WantOutput:  false,
			IdleTimeout: s.limits.IdleBound,
		}); runErr != nil {
			return wrapHelperRunError(ctx, dest, phase, spec, runErr, cred.Secrets()...)
		}
	}
	return nil
}

func wrapHelperRunError(ctx context.Context, dest Destination, phase Phase, spec string, runErr error, secrets ...string) error {
	if cErr, ok := callerCancellationError(ctx, runErr, secrets...); ok {
		return cErr
	}
	if errors.Is(runErr, ErrProgramRefused) {
		return redactPassthroughError(runErr, secrets...)
	}
	var sf *SourceFailedError
	if errors.As(runErr, &sf) && sf != nil {
		if _, direct := runErr.(*SourceFailedError); direct {
			cp := *sf
			cp.Destination = dest
			cp.Phase = phase
			cp.Source = RedactText(spec, secrets...)
			if cp.Reason != "" {
				cp.Reason = RedactText(cp.Reason, secrets...)
			}
			if cp.Cause != nil {
				cp.Cause = RedactError(cp.Cause, secrets...)
			}
			return &cp
		}
		return redactPassthroughError(runErr, secrets...)
	}
	return &SourceFailedError{
		Destination: dest,
		Phase:       phase,
		Source:      RedactText(spec, secrets...),
		Cause:       RedactError(runErr, secrets...),
	}
}
