package transport

import (
	"context"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/credential"
)

// NewIsolatedHTTPTransport returns a baseline [*http.Transport] cloned from
// [http.DefaultTransport] (when available) with Proxy cleared (`Proxy: nil`) so
// pure Tier 1 HTTP exchanges never read ambient OS proxy environment variables.
func NewIsolatedHTTPTransport() *http.Transport {
	if defTr, ok := http.DefaultTransport.(*http.Transport); ok && defTr != nil {
		tr := defTr.Clone()
		tr.Proxy = nil
		return tr
	}
	return &http.Transport{Proxy: nil}
}

// CloneSingleHopHTTPClient returns a shallow copy of caller (or a fresh
// [*http.Client] when caller is nil) that disables automatic redirect following
// ([http.ErrUseLastResponse]), avoids inheriting [http.DefaultClient] or
// [http.DefaultTransport]'s ambient proxy configuration when caller or
// caller.Transport is nil, and optionally applies tlsTimeout on a cloned
// [*http.Transport]. When a new or cloned [*http.Transport] is allocated, it is
// returned as ownedTransport so callers can close idle pooled connections.
func CloneSingleHopHTTPClient(caller *http.Client, tlsTimeout time.Duration) (client *http.Client, ownedTransport *http.Transport) {
	var cp http.Client
	if caller != nil {
		cp = *caller
	}
	cp.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	if caller == nil || caller.Transport == nil {
		tr := NewIsolatedHTTPTransport()
		if tlsTimeout > 0 {
			tr.TLSHandshakeTimeout = tlsTimeout
		}
		cp.Transport = tr
		return &cp, tr
	}
	if tlsTimeout > 0 {
		if tr, ok := caller.Transport.(*http.Transport); ok && tr != nil {
			cloned := tr.Clone()
			cloned.TLSHandshakeTimeout = tlsTimeout
			cp.Transport = cloned
			return &cp, cloned
		}
	}
	return &cp, nil
}

// IsHTTPRedirectStatus reports whether code is one of HTTP 301, 302, 303, 307,
// or 308.
func IsHTTPRedirectStatus(code int) bool {
	switch code {
	case http.StatusMovedPermanently,
		http.StatusFound,
		http.StatusSeeOther,
		http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}

// EstimateHTTPHeaderBytes estimates the serialized wire byte count of h.
func EstimateHTTPHeaderBytes(h http.Header) int {
	total := 0
	for k, vals := range h {
		for _, v := range vals {
			total += len(k) + len(v) + 4
		}
	}
	return total
}

// ParseHTTPRetryAfter parses an RFC 9110 `Retry-After` header value (either
// non-negative delta-seconds or an HTTP-date relative to now, defaulting zero
// now to `time.Now().UTC()`).
func ParseHTTPRetryAfter(raw string, now time.Time) (d time.Duration, ok bool, isDate bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, false, false
	}
	if secs, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		if secs < 0 {
			return 0, false, false
		}
		const maxDurSeconds = math.MaxInt64 / int64(time.Second)
		if secs > maxDurSeconds {
			return time.Duration(math.MaxInt64), true, false
		}
		return time.Duration(secs) * time.Second, true, false
	}
	if when, err := http.ParseTime(trimmed); err == nil {
		refNow := now
		if refNow.IsZero() {
			refNow = time.Now().UTC()
		}
		return max(0, when.Sub(refNow)), true, true
	}
	return 0, false, false
}

// FormatHTTPInternalBaseURL formats addr as a normalized base URL without
// trailing path slashes while retaining any parsed userinfo and query.
func FormatHTTPInternalBaseURL(addr Address) string {
	u := &url.URL{
		Scheme:   addr.Scheme(),
		Host:     addr.URLHostPort(),
		Path:     strings.TrimRight(addr.Path(), "/"),
		RawQuery: addr.Query(),
	}
	if addr.HasUser() {
		if addr.HasPassword() {
			u.User = url.UserPassword(addr.User(), addr.Password())
		} else {
			u.User = url.User(addr.User())
		}
	}
	return u.String()
}

// AttachUserinfoToWireURL attaches user (and optional pass when hasPass is
// true) to wireURL when present.
func AttachUserinfoToWireURL(wireURL, user, pass string, hasPass bool) string {
	if user == "" && !hasPass {
		return wireURL
	}
	u, err := url.Parse(wireURL)
	if err != nil {
		return wireURL
	}
	if hasPass {
		u.User = url.UserPassword(user, pass)
	} else {
		u.User = url.User(user)
	}
	return u.String()
}

type credentialAttemptKey struct {
	index    int
	kind     credential.Kind
	user     string
	authType string
	secret   string
}

type credentialRetryState struct {
	mu       sync.Mutex
	rejected map[credentialAttemptKey]bool
}

func (st *credentialRetryState) isRejected(k credentialAttemptKey) bool {
	st.mu.Lock()
	rej := st.rejected[k]
	st.mu.Unlock()
	return rej
}

func (st *credentialRetryState) markRejected(k credentialAttemptKey) {
	st.mu.Lock()
	if st.rejected == nil {
		st.rejected = make(map[credentialAttemptKey]bool, 4)
	}
	st.rejected[k] = true
	st.mu.Unlock()
}

func makeCredentialAttemptKey(index int, cred credential.Credential, dest credential.Destination) credentialAttemptKey {
	var secret string
	if secrets := cred.Secrets(); len(secrets) > 0 {
		secret = secrets[0]
	} else if cred.Kind() == credential.KindSSHSigners && !dest.IsZero() {
		if signers, err := cred.SSHSignersFor(dest); err == nil && len(signers) > 0 {
			var b strings.Builder
			for i, sg := range signers {
				if sg == nil {
					continue
				}
				if i > 0 {
					b.WriteByte('|')
				}
				b.WriteString(sg.PublicKeyAlgorithm())
				b.WriteByte(':')
				b.Write(sg.PublicKeyBytes())
			}
			secret = b.String()
		}
	}
	if secret == "" && cred.Kind() == credential.KindSSHSigners {
		secret = cred.RedactedSummary()
	}
	return credentialAttemptKey{
		index:    index,
		kind:     cred.Kind(),
		user:     cred.Username(),
		authType: cred.AuthType(),
		secret:   secret,
	}
}

type credentialRetrySource struct {
	index int
	inner credential.Source
	state *credentialRetryState
}

func (s *credentialRetrySource) Name() string { return s.inner.Name() }

func (s *credentialRetrySource) Get(ctx context.Context, req credential.Request) (credential.Credential, bool, error) {
	cred, found, err := s.inner.Get(ctx, req)
	if err != nil || !found {
		return cred, found, err
	}
	if s.state.isRejected(makeCredentialAttemptKey(s.index, cred, req.Destination)) {
		return credential.Credential{}, false, nil
	}
	return cred, true, nil
}

func (s *credentialRetrySource) ReportOutcome(ctx context.Context, outcome credential.Outcome) error {
	if outcome.Kind == credential.OutcomeRejected {
		s.state.markRejected(makeCredentialAttemptKey(s.index, outcome.Credential, outcome.Destination))
	}
	return s.inner.ReportOutcome(ctx, outcome)
}

// WrapCredentialRetrySources wraps ordered credential sources for a single
// exchange or handshake so any non-continuing credential rejected via
// [credential.Answer.Reject] is skipped on subsequent [credential.Select]
// retries from that same source index, advancing cleanly past stateless or
// read-only providers while keeping outcome reporting strictly isolated to the
// originating source.
func WrapCredentialRetrySources(sources []credential.Source) []credential.Source {
	if len(sources) == 0 {
		return nil
	}
	st := &credentialRetryState{}
	out := make([]credential.Source, 0, len(sources))
	for i, src := range sources {
		if src == nil {
			continue
		}
		out = append(out, &credentialRetrySource{
			index: i,
			inner: src,
			state: st,
		})
	}
	return out
}
