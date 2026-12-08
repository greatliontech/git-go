// Package credential provides Git credential models, exact (scheme, host, port)
// destination binding, secret-redacting formatting, ordered source composition,
// timed in-memory caching, .git-credentials and .netrc byte codecs, and
// key=value helper stream IPC.
package credential

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"reflect"
	"strings"
)

// ErrorKind classifies credential, destination-binding, server-verification,
// cleartext-consent, and source/helper failures.
type ErrorKind string

const (
	// ErrCredentialRefused reports that a peer rejected a presented credential
	// after any permitted authentication continuation was exhausted.
	ErrCredentialRefused ErrorKind = "credential: credential refused"
	// ErrNoCredential reports that authentication required a credential and all
	// selected sources declined (or a helper requested `quit` before completing
	// an answer).
	ErrNoCredential ErrorKind = "credential: no credential"
	// ErrCleartextRefused reports an attempt to transmit a secret over an
	// unencrypted carrier without explicit cleartext permission for that
	// destination.
	ErrCleartextRefused ErrorKind = "credential: cleartext refused"
	// ErrServerUnverified reports that an SSH host key or TLS peer certificate
	// failed verification or lacked required verification without an explicit
	// caller override.
	ErrServerUnverified ErrorKind = "credential: server unverified"
	// ErrInvalidCredential reports an unrepresentable credential field, malformed
	// helper input/output, destination mismatch, incomplete authorization pair,
	// unknown credential kind, or invalid option.
	ErrInvalidCredential ErrorKind = "credential: invalid credential"
	// ErrSourceFailed reports that a credential source, outcome callback, or helper
	// process failed or exhausted a byte, record, retry, lock, or idle bound.
	ErrSourceFailed ErrorKind = "credential: source failed"
	// ErrProgramRefused reports that invoking an external credential helper was
	// denied by missing or withheld program permission.
	ErrProgramRefused ErrorKind = "credential: program refused"
)

// Error implements the standard error interface on scalar [ErrorKind] sentinels.
func (k ErrorKind) Error() string { return string(k) }

// IsProgramRefusal reports whether k classifies a refused external program execution.
func (k ErrorKind) IsProgramRefusal() bool { return k == ErrProgramRefused }

// Phase identifies the credential lifecycle step during which an error
// occurred.
type Phase string

const (
	// PhaseValidate identifies input, destination, or option validation.
	PhaseValidate Phase = "validate"
	// PhaseGet identifies credential lookup from a source or helper.
	PhaseGet Phase = "get"
	// PhaseSend identifies outbound credential scope and cleartext checks.
	PhaseSend Phase = "send"
	// PhaseVerify identifies remote SSH host-key or TLS peer verification.
	PhaseVerify Phase = "verify"
	// PhaseApprove identifies reporting an approved credential outcome.
	PhaseApprove Phase = "approve"
	// PhaseReject identifies reporting a rejected credential outcome.
	PhaseReject Phase = "reject"
)

const redactedPlaceholder = "<redacted>"

// SanitizeURL removes userinfo credentials and redacts secret-bearing query
// parameters or malformed raw URLs so diagnostic strings never expose secrets.
func SanitizeURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.ContainsAny(trimmed, "\r\n\x00") {
		return redactedPlaceholder
	}

	if !strings.Contains(trimmed, "://") && !strings.HasPrefix(trimmed, "//") {
		head := trimmed
		tail := ""
		if delim := strings.IndexAny(trimmed, "/?#"); delim >= 0 {
			head = trimmed[:delim]
			tail = trimmed[delim:]
		}
		if lastAt := strings.LastIndexByte(head, '@'); lastAt >= 0 {
			if strings.HasPrefix(strings.ToLower(head), "mailto:") {
				return "mailto:" + redactedPlaceholder
			}
			afterAt := head[lastAt+1:]
			if afterAt == "" {
				return redactedPlaceholder
			}
			return sanitizePathAndQuerySuffix(afterAt + tail)
		}
		if colon := strings.IndexByte(head, ':'); colon > 0 {
			portCandidate := head[colon+1:]
			if isAllASCIIDigits(portCandidate) {
				return sanitizePathAndQuerySuffix(trimmed)
			}
			u, pErr := url.Parse(trimmed)
			if pErr != nil {
				return redactedPlaceholder
			}
			if u.Scheme != "" && u.Opaque != "" {
				return u.Scheme + ":" + redactedPlaceholder
			}
		}
		return sanitizePathAndQuerySuffix(trimmed)
	}

	u, err := url.Parse(trimmed)
	if err != nil {
		return redactedPlaceholder
	}

	if u.Opaque != "" {
		return u.Scheme + ":" + redactedPlaceholder
	}

	u.User = nil
	u.RawQuery = sanitizeRawQuery(u.RawQuery)
	u.Fragment = ""
	out := u.String()
	out = strings.ReplaceAll(out, "%3Credacted%3E", redactedPlaceholder)
	out = strings.ReplaceAll(out, "%3credacted%3e", redactedPlaceholder)
	return out
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func sanitizePathAndQuerySuffix(s string) string {
	if hash := strings.IndexByte(s, '#'); hash >= 0 {
		s = s[:hash]
	}
	qIdx := strings.IndexByte(s, '?')
	if qIdx < 0 {
		return s
	}
	cleanQuery := sanitizeRawQuery(s[qIdx+1:])
	if cleanQuery == "" {
		return s[:qIdx]
	}
	out := s[:qIdx+1] + cleanQuery
	out = strings.ReplaceAll(out, "%3Credacted%3E", redactedPlaceholder)
	out = strings.ReplaceAll(out, "%3credacted%3e", redactedPlaceholder)
	return out
}

func sanitizeRawQuery(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	vals, qErr := url.ParseQuery(rawQuery)
	if qErr != nil {
		return redactedPlaceholder
	}
	changed := false
	for k := range vals {
		if isSecretQueryKey(k) {
			vals[k] = []string{redactedPlaceholder}
			changed = true
		}
	}
	if changed {
		return vals.Encode()
	}
	return rawQuery
}

func isSecretQueryKey(k string) bool {
	lower := strings.ToLower(k)
	for _, sub := range []string{
		"token", "pass", "secret", "key", "sig", "auth", "cred",
	} {
		if strings.Contains(lower, sub) {
			return true
		}
	}
	return false
}

// RedactText replaces occurrences of any non-empty secret values, encoded
// variants, helper secret attributes, HTTP authorization headers, PEM private
// keys, and embedded URL credentials in text with `<redacted>`.
func RedactText(text string, secrets ...string) string {
	out := text
	for _, s := range secrets {
		if s == "" {
			continue
		}
		out = strings.ReplaceAll(out, s, redactedPlaceholder)
		for _, enc := range []string{
			url.QueryEscape(s),
			percentEncodeUpper(s),
			encodeLowerRFC3986(s),
		} {
			if enc != "" && enc != s {
				out = strings.ReplaceAll(out, enc, redactedPlaceholder)
			}
		}
	}
	out = scrubPEMPrivateKeys(out)
	out = scrubInlineURLUserinfo(out)
	out = scrubSecretPatterns(out)
	return out
}

func percentEncodeUpper(s string) string {
	const upperHex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if isRFC3986Unreserved(c) {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(upperHex[c>>4])
			b.WriteByte(upperHex[c&0x0f])
		}
	}
	return b.String()
}

func encodeLowerRFC3986(s string) string {
	allSafe := true
	for i := 0; i < len(s); i++ {
		if !isRFC3986Unreserved(s[i]) {
			allSafe = false
			break
		}
	}
	if allSafe {
		return s
	}
	var buf bytes.Buffer
	buf.Grow(len(s) + 8)
	appendPercentEncoded(&buf, s, isRFC3986Unreserved)
	return buf.String()
}

func scrubPEMPrivateKeys(s string) string {
	for {
		begin := strings.Index(s, "-----BEGIN ")
		if begin < 0 {
			return s
		}
		hdrEnd := strings.Index(s[begin+11:], "-----")
		if hdrEnd < 0 {
			return s
		}
		label := s[begin+11 : begin+11+hdrEnd]
		if !strings.Contains(strings.ToUpper(label), "KEY") {
			return s[:begin+11+hdrEnd+5] + scrubPEMPrivateKeys(s[begin+11+hdrEnd+5:])
		}
		endMarker := "-----END " + label + "-----"
		endIdx := strings.Index(s[begin:], endMarker)
		if endIdx < 0 {
			return s[:begin] + redactedPlaceholder
		}
		s = s[:begin] + redactedPlaceholder + s[begin+endIdx+len(endMarker):]
	}
}

func scrubSecretPatterns(s string) string {
	lines := strings.Split(s, "\n")
	for idx, line := range lines {
		lines[idx] = scrubSecretTokensInLine(line)
	}
	return strings.Join(lines, "\n")
}

func scrubSecretTokensInLine(line string) string {
	crSuffix := ""
	if strings.HasSuffix(line, "\r") {
		crSuffix = "\r"
		line = line[:len(line)-1]
	}
	trimmed := strings.TrimSpace(line)
	lowerTrimmed := strings.ToLower(trimmed)
	for _, hdr := range []string{"authorization:", "proxy-authorization:"} {
		if strings.Index(lowerTrimmed, hdr) >= 0 {
			origPos := strings.Index(strings.ToLower(line), hdr)
			if origPos >= 0 {
				return line[:origPos+len(hdr)] + " " + redactedPlaceholder + crSuffix
			}
		}
	}
	for _, attr := range []string{"password=", "credential=", "oauth_refresh_token=", "state[]="} {
		if strings.HasPrefix(lowerTrimmed, attr) {
			origPos := strings.Index(strings.ToLower(line), attr)
			if origPos >= 0 {
				return line[:origPos+len(attr)] + redactedPlaceholder + crSuffix
			}
		}
	}

	out := line
	for _, key := range []string{"password=", "credential=", "oauth_refresh_token=", "state[]="} {
		out = scrubKeyValueInLine(out, key)
	}
	return scrubInlineSCPUserinfo(out) + crSuffix
}

func scrubKeyValueInLine(line, keyLower string) string {
	var b strings.Builder
	rem := line
	for {
		lower := strings.ToLower(rem)
		idx := strings.Index(lower, keyLower)
		if idx < 0 {
			b.WriteString(rem)
			break
		}
		if idx > 0 {
			prev := rem[idx-1]
			if (prev >= 'a' && prev <= 'z') || (prev >= 'A' && prev <= 'Z') || (prev >= '0' && prev <= '9') || prev == '_' || prev == '-' {
				b.WriteString(rem[:idx+len(keyLower)])
				rem = rem[idx+len(keyLower):]
				continue
			}
		}
		b.WriteString(rem[:idx+len(keyLower)])
		valRest := rem[idx+len(keyLower):]
		end := len(valRest)
		if len(valRest) > 0 && (valRest[0] == '"' || valRest[0] == '\'') {
			quote := valRest[0]
			i := 1
			for i < len(valRest) {
				if valRest[i] == '\\' && i+1 < len(valRest) {
					i += 2
					continue
				}
				if valRest[i] == quote {
					i++
					break
				}
				i++
			}
			end = i
		} else {
			for i := 0; i < len(valRest); i++ {
				switch valRest[i] {
				case ' ', '\t', '\r', ';', '"', '\'', '&', ')', ']':
					end = i
				}
				if end != len(valRest) {
					break
				}
			}
		}
		b.WriteString(redactedPlaceholder)
		rem = valRest[end:]
	}
	return b.String()
}

func scrubInlineSCPUserinfo(line string) string {
	if !strings.Contains(line, "@") && !strings.Contains(line, "//") {
		return line
	}
	const trimPunct = `"'(),;[]<>`
	var b strings.Builder
	i := 0
	for i < len(line) {
		if line[i] == ' ' || line[i] == '\t' {
			b.WriteByte(line[i])
			i++
			continue
		}
		start := i
		for i < len(line) && line[i] != ' ' && line[i] != '\t' {
			i++
		}
		tok := line[start:i]
		clean := strings.Trim(tok, trimPunct)
		if clean != "" && !strings.Contains(clean, "://") {
			if strings.HasPrefix(clean, "//") {
				leadLen := strings.Index(tok, clean)
				if leadLen >= 0 {
					b.WriteString(tok[:leadLen])
					b.WriteString(SanitizeURL(clean))
					b.WriteString(tok[leadLen+len(clean):])
					continue
				}
			}
			head := clean
			if delim := strings.IndexAny(clean, "/?#"); delim >= 0 {
				head = clean[:delim]
			}
			if lastAt := strings.LastIndexByte(head, '@'); lastAt > 0 {
				if strings.IndexByte(head[:lastAt], ':') >= 0 || strings.ContainsAny(clean, "?#") {
					leadLen := strings.Index(tok, clean)
					if leadLen >= 0 {
						b.WriteString(tok[:leadLen])
						b.WriteString(SanitizeURL(clean))
						b.WriteString(tok[leadLen+len(clean):])
						continue
					}
				}
			}
		}
		b.WriteString(tok)
	}
	return b.String()
}

func scrubInlineURLUserinfo(s string) string {
	var b strings.Builder
	rem := s
	for {
		idx := strings.Index(rem, "://")
		if idx < 0 {
			b.WriteString(rem)
			break
		}
		schemeStart := idx
		for schemeStart > 0 && isSchemeByte(rem[schemeStart-1]) {
			schemeStart--
		}
		if schemeStart == idx {
			b.WriteString(rem[:idx+3])
			rem = rem[idx+3:]
			continue
		}
		b.WriteString(rem[:schemeStart])
		rest := rem[schemeStart:]
		end := len(rest)
		for i := 0; i < len(rest); i++ {
			if rest[i] == '<' && strings.HasPrefix(rest[i:], redactedPlaceholder) {
				i += len(redactedPlaceholder) - 1
				continue
			}
			if rest[i] <= ' ' || rest[i] == '"' || rest[i] == '\'' || rest[i] == '>' || rest[i] == ')' {
				end = i
				break
			}
		}
		b.WriteString(SanitizeURL(rest[:end]))
		rem = rest[end:]
	}
	return b.String()
}

func isSchemeByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.'
}

type redactedCauseError struct {
	msg      string
	kinds    []error
	children []error
}

func (e *redactedCauseError) Error() string {
	if e == nil {
		return ""
	}
	return e.msg
}

func (e *redactedCauseError) String() string { return e.Error() }
func (e *redactedCauseError) GoString() string {
	return fmt.Sprintf("credential.redactedError(%q)", e.Error())
}
func (e *redactedCauseError) Format(f fmt.State, verb rune) {
	formatRedactedError(f, verb, e.Error(), e.GoString())
}

func (e *redactedCauseError) Is(target error) bool {
	if e == nil {
		return false
	}
	if target == nil {
		return false
	}
	for _, k := range e.kinds {
		if errors.Is(k, target) {
			return true
		}
	}
	return false
}

func (e *redactedCauseError) Unwrap() []error {
	if e == nil {
		return nil
	}
	return e.children
}

type redactedDomainWrapper struct {
	msg      string
	children []error
	isFn     func(error) bool
	refusal  bool
}

func (e *redactedDomainWrapper) Error() string {
	if e == nil {
		return ""
	}
	return e.msg
}

func (e *redactedDomainWrapper) String() string { return e.Error() }
func (e *redactedDomainWrapper) GoString() string {
	return fmt.Sprintf("credential.redactedError(%q)", e.Error())
}
func (e *redactedDomainWrapper) Format(f fmt.State, verb rune) {
	formatRedactedError(f, verb, e.Error(), e.GoString())
}

func (e *redactedDomainWrapper) Is(target error) bool {
	if e == nil {
		return false
	}
	if target == nil {
		return false
	}
	if e.isFn != nil && e.isFn(target) {
		return true
	}
	for _, ch := range e.children {
		if errors.Is(ch, target) {
			return true
		}
	}
	return false
}

func (e *redactedDomainWrapper) Unwrap() []error {
	if e == nil {
		return nil
	}
	return e.children
}

func (e *redactedDomainWrapper) IsProgramRefusal() bool {
	if e == nil {
		return false
	}
	return e.refusal
}

func callerCancellationError(ctx context.Context, err error, secrets ...string) (error, bool) {
	if ctx == nil || ctx.Err() == nil || err == nil {
		return nil, false
	}
	if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, ctx.Err()) {
		return nil, false
	}
	if err == context.Canceled || err == context.DeadlineExceeded {
		return err, true
	}
	red := RedactError(err, secrets...)
	if rc, ok := red.(*redactedCauseError); ok && !errors.Is(red, ctx.Err()) {
		rc.kinds = append(rc.kinds, ctx.Err())
	}
	return red, true
}

func redactPassthroughError(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	switch e := err.(type) {
	case ErrorKind:
		return e
	case *url.Error:
		return RedactError(err, secrets...)
	case *SourceFailedError:
		if e == nil {
			return nil
		}
		cp := *e
		cp.Source = RedactText(cp.Source, secrets...)
		cp.Reason = RedactText(cp.Reason, secrets...)
		if cp.Cause != nil {
			cp.Cause = RedactError(cp.Cause, secrets...)
		}
		return &cp
	case *ProgramRefusedError:
		if e == nil {
			return nil
		}
		cp := *e
		cp.Helper = RedactText(cp.Helper, secrets...)
		cp.Reason = RedactText(cp.Reason, secrets...)
		return &cp
	case *InvalidCredentialError:
		if e == nil {
			return nil
		}
		cp := *e
		cp.Source = RedactText(cp.Source, secrets...)
		cp.Field = RedactText(cp.Field, secrets...)
		cp.Reason = RedactText(cp.Reason, secrets...)
		if cp.Cause != nil {
			cp.Cause = RedactError(cp.Cause, secrets...)
		}
		return &cp
	case *ServerUnverifiedError:
		if e == nil {
			return nil
		}
		cp := *e
		cp.Mechanism = RedactText(cp.Mechanism, secrets...)
		cp.Reason = RedactText(cp.Reason, secrets...)
		if cp.Cause != nil {
			cp.Cause = RedactError(cp.Cause, secrets...)
		}
		return &cp
	case *RefusedError:
		if e == nil {
			return nil
		}
		cp := *e
		cp.Source = RedactText(cp.Source, secrets...)
		cp.ChallengeScheme = RedactText(cp.ChallengeScheme, secrets...)
		cp.Reason = RedactText(cp.Reason, secrets...)
		if cp.Cause != nil {
			cp.Cause = RedactError(cp.Cause, secrets...)
		}
		return &cp
	case *NoCredentialError:
		if e == nil {
			return nil
		}
		cp := *e
		cp.Source = RedactText(cp.Source, secrets...)
		cp.ChallengeScheme = RedactText(cp.ChallengeScheme, secrets...)
		cp.Reason = RedactText(cp.Reason, secrets...)
		return &cp
	case *CleartextRefusedError:
		if e == nil {
			return nil
		}
		cp := *e
		cp.Reason = RedactText(cp.Reason, secrets...)
		return &cp
	case *redactedCauseError:
		if e == nil {
			return nil
		}
		cp := *e
		cp.msg = RedactText(cp.msg, secrets...)
		if len(cp.children) > 0 {
			kids := make([]error, 0, len(cp.children))
			for _, k := range cp.children {
				if k != nil {
					kids = append(kids, redactPassthroughError(k, secrets...))
				}
			}
			cp.children = kids
		}
		return &cp
	case *redactedDomainWrapper:
		if e == nil {
			return nil
		}
		cp := *e
		cp.msg = RedactText(cp.msg, secrets...)
		if len(cp.children) > 0 {
			kids := make([]error, 0, len(cp.children))
			for _, k := range cp.children {
				if k != nil {
					kids = append(kids, redactPassthroughError(k, secrets...))
				}
			}
			cp.children = kids
		}
		return &cp
	}

	var prCheck interface{ IsProgramRefusal() bool }
	isRefusal := errors.As(err, &prCheck) && prCheck.IsProgramRefusal()

	var outerIsFn func(error) bool
	if outerIs, ok := err.(interface{ Is(error) bool }); ok {
		outerIsFn = outerIs.Is
	}

	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		rawKids := multi.Unwrap()
		kids := make([]error, 0, len(rawKids))
		for _, k := range rawKids {
			if k != nil {
				kids = append(kids, redactPassthroughError(k, secrets...))
			}
		}
		return &redactedDomainWrapper{
			msg:      RedactText(err.Error(), secrets...),
			children: kids,
			isFn:     outerIsFn,
			refusal:  isRefusal,
		}
	}
	if single, ok := err.(interface{ Unwrap() error }); ok {
		var kids []error
		if inner := single.Unwrap(); inner != nil {
			kids = []error{redactPassthroughError(inner, secrets...)}
		}
		return &redactedDomainWrapper{
			msg:      RedactText(err.Error(), secrets...),
			children: kids,
			isFn:     outerIsFn,
			refusal:  isRefusal,
		}
	}
	orig := err
	return &redactedDomainWrapper{
		msg:      RedactText(err.Error(), secrets...),
		children: []error{RedactError(err, secrets...)},
		isFn: func(target error) bool {
			if outerIsFn != nil && outerIsFn(target) {
				return true
			}
			return reflect.ValueOf(orig).Comparable() && reflect.ValueOf(target).Comparable() && orig == target
		},
		refusal: isRefusal,
	}
}

// RedactError returns a secret-safe error preserving well-known standard and
// credential error kinds via [errors.Is] without exposing raw `*url.Error` or
// untrusted third-party error payloads through [errors.Unwrap].
func RedactError(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	var kinds []error
	for _, sentinel := range []error{
		ErrCredentialRefused,
		ErrNoCredential,
		ErrCleartextRefused,
		ErrServerUnverified,
		ErrInvalidCredential,
		ErrSourceFailed,
		ErrProgramRefused,
		context.Canceled,
		context.DeadlineExceeded,
		io.EOF,
		io.ErrUnexpectedEOF,
		io.ErrClosedPipe,
		net.ErrClosed,
		fs.ErrNotExist,
		fs.ErrPermission,
		fs.ErrExist,
		fs.ErrInvalid,
		fs.ErrClosed,
	} {
		if errors.Is(err, sentinel) {
			kinds = append(kinds, sentinel)
		}
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		rawKids := multi.Unwrap()
		var children []error
		for _, k := range rawKids {
			if k != nil {
				children = append(children, RedactError(k, secrets...))
			}
		}
		return &redactedCauseError{
			msg:      RedactText(err.Error(), secrets...),
			kinds:    kinds,
			children: children,
		}
	}
	var uErr *url.Error
	if errors.As(err, &uErr) && uErr != nil {
		inner := RedactError(uErr.Err, secrets...)
		safeURL := SanitizeURL(uErr.URL)
		msg := uErr.Op
		if safeURL != "" {
			msg += " " + safeURL
		}
		if inner != nil {
			msg += ": " + inner.Error()
			kinds = append(kinds, inner)
		}
		return &redactedCauseError{
			msg:   RedactText(msg, secrets...),
			kinds: kinds,
		}
	}
	return &redactedCauseError{
		msg:   RedactText(err.Error(), secrets...),
		kinds: kinds,
	}
}

func formatRedactedError(f fmt.State, verb rune, text, goStr string) {
	if verb == 'v' && f.Flag('#') {
		_, _ = io.WriteString(f, goStr)
		return
	}
	if verb == 'q' {
		_, _ = fmt.Fprintf(f, "%q", text)
		return
	}
	_, _ = io.WriteString(f, text)
}

// RefusedError reports rejection of presented credentials by a remote peer.
type RefusedError struct {
	Destination     Destination
	Phase           Phase
	Source          string
	ChallengeScheme string
	StatusCode      int
	Reason          string
	Cause           error
}

// Kind returns [ErrCredentialRefused], or "" when e is nil.
func (e *RefusedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrCredentialRefused
}

// Error formats e with any diagnostic text redacted.
func (e *RefusedError) Error() string {
	if e == nil {
		return ErrCredentialRefused.Error()
	}
	msg := fmt.Sprintf("credential: refused for %s", e.Destination.DisplayString())
	if e.ChallengeScheme != "" {
		msg += fmt.Sprintf(" (scheme %s)", RedactText(e.ChallengeScheme))
	}
	if e.StatusCode != 0 {
		msg += fmt.Sprintf(" (status %d)", e.StatusCode)
	}
	if e.Reason != "" {
		msg += ": " + RedactText(e.Reason)
	} else if e.Cause != nil {
		msg += ": " + RedactText(e.Cause.Error())
	}
	return msg
}

// GoString formats e with secret fields redacted in %#v output.
func (e *RefusedError) GoString() string {
	return fmt.Sprintf("&credential.RefusedError{%q}", e.Error())
}

// Format implements [fmt.Formatter] with secret fields redacted.
func (e *RefusedError) Format(f fmt.State, verb rune) {
	formatRedactedError(f, verb, e.Error(), e.GoString())
}

// Is reports whether target matches [ErrCredentialRefused].
func (e *RefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrCredentialRefused
}

// Unwrap returns e's underlying Cause, or nil when e is nil.
func (e *RefusedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// NoCredentialError reports that authentication required credentials and every
// selected source declined or quit.
type NoCredentialError struct {
	Destination     Destination
	Phase           Phase
	Source          string
	ChallengeScheme string
	Quit            bool
	Reason          string
}

// Kind returns [ErrNoCredential], or "" when e is nil.
func (e *NoCredentialError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrNoCredential
}

// Error formats e with any diagnostic text redacted.
func (e *NoCredentialError) Error() string {
	if e == nil {
		return ErrNoCredential.Error()
	}
	msg := fmt.Sprintf("credential: no credential available for %s", e.Destination.DisplayString())
	if e.Quit && e.Source != "" {
		msg += fmt.Sprintf(" (source %q requested quit)", RedactText(e.Source))
	}
	if e.Reason != "" {
		msg += ": " + RedactText(e.Reason)
	}
	return msg
}

// GoString formats e with secret fields redacted in %#v output.
func (e *NoCredentialError) GoString() string {
	return fmt.Sprintf("&credential.NoCredentialError{%q}", e.Error())
}

// Format implements [fmt.Formatter] with secret fields redacted.
func (e *NoCredentialError) Format(f fmt.State, verb rune) {
	formatRedactedError(f, verb, e.Error(), e.GoString())
}

// Is reports whether target matches [ErrNoCredential].
func (e *NoCredentialError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrNoCredential
}

// CleartextRefusedError reports an attempt to send credentials over an
// unencrypted carrier without explicit cleartext consent.
type CleartextRefusedError struct {
	Destination Destination
	Phase       Phase
	Reason      string
}

// Kind returns [ErrCleartextRefused], or "" when e is nil.
func (e *CleartextRefusedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrCleartextRefused
}

// Error formats e with any diagnostic text redacted.
func (e *CleartextRefusedError) Error() string {
	if e == nil {
		return ErrCleartextRefused.Error()
	}
	if e.Reason != "" {
		return fmt.Sprintf("credential: cleartext refused for %s: %s", e.Destination.DisplayString(), RedactText(e.Reason))
	}
	return fmt.Sprintf("credential: cleartext refused for %s", e.Destination.DisplayString())
}

// GoString formats e with secret fields redacted in %#v output.
func (e *CleartextRefusedError) GoString() string {
	return fmt.Sprintf("&credential.CleartextRefusedError{%q}", e.Error())
}

// Format implements [fmt.Formatter] with secret fields redacted.
func (e *CleartextRefusedError) Format(f fmt.State, verb rune) {
	formatRedactedError(f, verb, e.Error(), e.GoString())
}

// Is reports whether target matches [ErrCleartextRefused].
func (e *CleartextRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrCleartextRefused
}

// ServerUnverifiedError reports failed or missing SSH host-key or TLS peer
// verification.
type ServerUnverifiedError struct {
	Destination Destination
	Phase       Phase
	Mechanism   string
	Reason      string
	Cause       error
}

// Kind returns [ErrServerUnverified], or "" when e is nil.
func (e *ServerUnverifiedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrServerUnverified
}

// Error formats e with any diagnostic text redacted.
func (e *ServerUnverifiedError) Error() string {
	if e == nil {
		return ErrServerUnverified.Error()
	}
	msg := fmt.Sprintf("credential: server unverified for %s", e.Destination.DisplayString())
	if e.Mechanism != "" {
		msg += fmt.Sprintf(" (%s)", RedactText(e.Mechanism))
	}
	if e.Reason != "" {
		msg += ": " + RedactText(e.Reason)
	} else if e.Cause != nil {
		msg += ": " + RedactText(e.Cause.Error())
	}
	return msg
}

// GoString formats e with secret fields redacted in %#v output.
func (e *ServerUnverifiedError) GoString() string {
	return fmt.Sprintf("&credential.ServerUnverifiedError{%q}", e.Error())
}

// Format implements [fmt.Formatter] with secret fields redacted.
func (e *ServerUnverifiedError) Format(f fmt.State, verb rune) {
	formatRedactedError(f, verb, e.Error(), e.GoString())
}

// Is reports whether target matches [ErrServerUnverified].
func (e *ServerUnverifiedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrServerUnverified
}

// Unwrap returns e's underlying Cause, or nil when e is nil.
func (e *ServerUnverifiedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// InvalidCredentialError reports invalid credential fields, malformed helper
// records, destination rebinding attempts, or invalid options.
type InvalidCredentialError struct {
	Destination Destination
	Phase       Phase
	Source      string
	Field       string
	Reason      string
	Cause       error
}

// Kind returns [ErrInvalidCredential], or "" when e is nil.
func (e *InvalidCredentialError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidCredential
}

// Error formats e with any diagnostic text redacted.
func (e *InvalidCredentialError) Error() string {
	if e == nil {
		return ErrInvalidCredential.Error()
	}
	msg := "credential: invalid credential"
	if e.Field != "" {
		msg += fmt.Sprintf(" (%s)", RedactText(e.Field))
	}
	if !e.Destination.IsZero() {
		msg += fmt.Sprintf(" for %s", e.Destination.DisplayString())
	}
	if e.Reason != "" {
		msg += ": " + RedactText(e.Reason)
	} else if e.Cause != nil {
		msg += ": " + RedactText(e.Cause.Error())
	}
	return msg
}

// GoString formats e with secret fields redacted in %#v output.
func (e *InvalidCredentialError) GoString() string {
	return fmt.Sprintf("&credential.InvalidCredentialError{%q}", e.Error())
}

// Format implements [fmt.Formatter] with secret fields redacted.
func (e *InvalidCredentialError) Format(f fmt.State, verb rune) {
	formatRedactedError(f, verb, e.Error(), e.GoString())
}

// Is reports whether target matches [ErrInvalidCredential].
func (e *InvalidCredentialError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidCredential
}

// Unwrap returns e's underlying Cause, or nil when e is nil.
func (e *InvalidCredentialError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// SourceFailedError reports failure of a credential source, helper invocation,
// outcome callback, or resource bound.
type SourceFailedError struct {
	Destination Destination
	Phase       Phase
	Source      string
	LimitName   string
	Limit       int64
	Observed    int64
	Reason      string
	Cause       error
}

// Kind returns [ErrSourceFailed], or "" when e is nil.
func (e *SourceFailedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrSourceFailed
}

// Error formats e with any diagnostic text redacted.
func (e *SourceFailedError) Error() string {
	if e == nil {
		return ErrSourceFailed.Error()
	}
	msg := "credential: source failed"
	if e.Source != "" {
		msg += fmt.Sprintf(" (%s)", RedactText(e.Source))
	}
	if e.Phase != "" {
		msg += fmt.Sprintf(" during %s", e.Phase)
	}
	if !e.Destination.IsZero() {
		msg += fmt.Sprintf(" for %s", e.Destination.DisplayString())
	}
	if e.LimitName != "" {
		msg += fmt.Sprintf(" [%s limit=%d observed=%d]", e.LimitName, e.Limit, e.Observed)
	}
	if e.Reason != "" {
		msg += ": " + RedactText(e.Reason)
	} else if e.Cause != nil {
		msg += ": " + RedactText(e.Cause.Error())
	}
	return msg
}

// GoString formats e with secret fields redacted in %#v output.
func (e *SourceFailedError) GoString() string {
	return fmt.Sprintf("&credential.SourceFailedError{%q}", e.Error())
}

// Format implements [fmt.Formatter] with secret fields redacted.
func (e *SourceFailedError) Format(f fmt.State, verb rune) {
	formatRedactedError(f, verb, e.Error(), e.GoString())
}

// Is reports whether target matches [ErrSourceFailed].
func (e *SourceFailedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrSourceFailed
}

// Unwrap returns e's underlying Cause, or nil when e is nil.
func (e *SourceFailedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// ProgramRefusedError reports withheld permission to execute an external
// credential helper.
type ProgramRefusedError struct {
	Helper string
	Role   string
	Reason string
}

// Kind returns [ErrProgramRefused], or "" when e is nil.
func (e *ProgramRefusedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrProgramRefused
}

// Error formats e with any diagnostic text redacted.
func (e *ProgramRefusedError) Error() string {
	if e == nil {
		return ErrProgramRefused.Error()
	}
	role := e.Role
	if role == "" {
		role = "credential-helper"
	}
	if e.Reason != "" {
		return fmt.Sprintf("credential: program %q (%s) refused: %s", RedactText(e.Helper), role, RedactText(e.Reason))
	}
	return fmt.Sprintf("credential: program %q (%s) refused", RedactText(e.Helper), role)
}

// GoString formats e with secret fields redacted in %#v output.
func (e *ProgramRefusedError) GoString() string {
	return fmt.Sprintf("&credential.ProgramRefusedError{%q}", e.Error())
}

// Format implements [fmt.Formatter] with secret fields redacted.
func (e *ProgramRefusedError) Format(f fmt.State, verb rune) {
	formatRedactedError(f, verb, e.Error(), e.GoString())
}

// Is reports whether target matches [ErrProgramRefused].
func (e *ProgramRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrProgramRefused
}

// IsProgramRefusal reports whether e is a non-nil [*ProgramRefusedError] for
// cross-package program-refusal detection.
func (e *ProgramRefusedError) IsProgramRefusal() bool {
	return e != nil
}
