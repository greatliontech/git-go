package static

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// RangeReader is an optional remote path-tree capability for reading a bounded
// inclusive byte range `[start, end]` from a regular file without claiming
// directory-listing or fingerprint capabilities.
type RangeReader interface {
	ReadRange(ctx context.Context, path string, start, end int64) ([]byte, error)
}

// RangeReaderFunc adapts an ordinary function to [RangeReader].
type RangeReaderFunc func(ctx context.Context, path string, start, end int64) ([]byte, error)

// ReadRange invokes f(ctx, path, start, end), returning [*CarrierFailureError]
// when f is nil.
func (f RangeReaderFunc) ReadRange(ctx context.Context, path string, start, end int64) ([]byte, error) {
	if ctx == nil {
		panic("transport/static: nil context.Context in RangeReaderFunc.ReadRange is misuse")
	}
	if f == nil {
		return nil, &CarrierFailureError{Path: path, Reason: "nil RangeReaderFunc"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, path, start, end)
}

// PathCapabilities states the explicit file-tree capabilities and
// path-comparison traits of a remote HTTP, FTP, or WebDAV tree without
// inferring case/Unicode folding or reserved names from the URL scheme.
type PathCapabilities struct {
	ReadByPath    bool
	ListDirectory bool
	CaseFold      bool
	UnicodeFold   bool
	ReservedNames []string
}

// DefaultPathCapabilities returns standard read-by-path capabilities for an
// HTTP or FTP remote path tree (ReadByPath: true, ListDirectory: false).
func DefaultPathCapabilities() PathCapabilities {
	return PathCapabilities{
		ReadByPath: true,
	}
}

// DefaultWebDAVCapabilities returns standard capabilities for a WebDAV remote
// tree (ReadByPath: true, ListDirectory: true, with zero local fsync/lock/exec
// claims).
func DefaultWebDAVCapabilities() PathCapabilities {
	return PathCapabilities{
		ReadByPath:    true,
		ListDirectory: true,
	}
}

// NormalizeAndValidateRelPath validates a slash-separated relative path under
// caps, rejecting empty, absolute, backslash, NUL, `.`, `..`, or reserved-name
// segments with [*OutsideRootError] before any network request is sent.
func NormalizeAndValidateRelPath(relPath string, caps PathCapabilities, dest string) ([]string, error) {
	redactedDest := urlpolicy.RedactURL(dest)
	if relPath == "" {
		return nil, &OutsideRootError{Destination: redactedDest, Path: relPath, Reason: "empty relative path"}
	}
	if strings.HasPrefix(relPath, "/") || strings.HasSuffix(relPath, "/") {
		return nil, &OutsideRootError{Destination: redactedDest, Path: relPath, Reason: "leading or trailing slash"}
	}
	if strings.IndexByte(relPath, 0) >= 0 || strings.IndexByte(relPath, '\\') >= 0 {
		return nil, &OutsideRootError{Destination: redactedDest, Path: relPath, Reason: "contains NUL or backslash"}
	}
	parts := strings.Split(relPath, "/")
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return nil, &OutsideRootError{Destination: redactedDest, Path: relPath, Reason: "dot, dot-dot, or empty path segment"}
		}
		if matchesReservedSegment(seg, caps) {
			return nil, &OutsideRootError{Destination: redactedDest, Path: relPath, Reason: fmt.Sprintf("reserved path segment %q", seg)}
		}
	}
	return parts, nil
}

func matchesReservedSegment(seg string, caps PathCapabilities) bool {
	if len(caps.ReservedNames) == 0 {
		return false
	}
	normSeg := normalizeSegmentForCaps(seg, caps)
	for _, r := range caps.ReservedNames {
		if normSeg == normalizeSegmentForCaps(r, caps) {
			return true
		}
	}
	return false
}

func normalizeSegmentForCaps(s string, caps PathCapabilities) string {
	out := s
	if caps.UnicodeFold {
		var b strings.Builder
		for _, r := range out {
			if r == '\u200c' || r == '\u200d' || r == '\ufeff' {
				continue
			}
			if caps.CaseFold {
				r = unicode.ToLower(r)
			}
			b.WriteRune(r)
		}
		return b.String()
	}
	if caps.CaseFold {
		return strings.ToLower(out)
	}
	return out
}

// Bounds specifies finite per-item and aggregate resource limits across static
// HTTP, FTP, alternate, private tag-peeling, and WebDAV requests.
//
// Zero scalar values mean literal 0 (admitting zero requests/bytes); negative
// values fail with [*InvalidOptionsError]. Use [DefaultBounds] for standard
// finite bounds.
type Bounds struct {
	MaxRequests        int
	MaxRedirects       int
	MaxCompressedBytes int64
	MaxDecodedBytes    int64
	MaxFileBytes       int64
	MaxIndexBytes      int64
	MaxObjectBytes     int64
	MaxPackBytes       int64
	MaxXMLBytes        int64
	MaxXMLDepth        int
	MaxXMLResponses    int
	MaxAlternates      int
	MaxConcurrent      int
	IdleTimeout        time.Duration
}

// DefaultBounds returns standard finite [Bounds].
func DefaultBounds() Bounds {
	return Bounds{
		MaxRequests:        16384,
		MaxRedirects:       16,
		MaxCompressedBytes: 4 << 30,
		MaxDecodedBytes:    4 << 30,
		MaxFileBytes:       2 << 30,
		MaxIndexBytes:      256 << 20,
		MaxObjectBytes:     512 << 20,
		MaxPackBytes:       2 << 30,
		MaxXMLBytes:        16 << 20,
		MaxXMLDepth:        64,
		MaxXMLResponses:    32768,
		MaxAlternates:      32,
		MaxConcurrent:      5,
		IdleTimeout:        60 * time.Second,
	}
}

// ValidateBounds validates bounds for negative fields.
func ValidateBounds(b Bounds) error {
	check := func(bad bool, field, val string) error {
		if bad {
			return &InvalidOptionsError{Field: field, Value: val, Reason: "must be non-negative"}
		}
		return nil
	}
	return cmp.Or(
		check(b.MaxRequests < 0, "Bounds.MaxRequests", strconv.Itoa(b.MaxRequests)),
		check(b.MaxRedirects < 0, "Bounds.MaxRedirects", strconv.Itoa(b.MaxRedirects)),
		check(b.MaxCompressedBytes < 0, "Bounds.MaxCompressedBytes", strconv.FormatInt(b.MaxCompressedBytes, 10)),
		check(b.MaxDecodedBytes < 0, "Bounds.MaxDecodedBytes", strconv.FormatInt(b.MaxDecodedBytes, 10)),
		check(b.MaxFileBytes < 0, "Bounds.MaxFileBytes", strconv.FormatInt(b.MaxFileBytes, 10)),
		check(b.MaxIndexBytes < 0, "Bounds.MaxIndexBytes", strconv.FormatInt(b.MaxIndexBytes, 10)),
		check(b.MaxObjectBytes < 0, "Bounds.MaxObjectBytes", strconv.FormatInt(b.MaxObjectBytes, 10)),
		check(b.MaxPackBytes < 0, "Bounds.MaxPackBytes", strconv.FormatInt(b.MaxPackBytes, 10)),
		check(b.MaxXMLBytes < 0, "Bounds.MaxXMLBytes", strconv.FormatInt(b.MaxXMLBytes, 10)),
		check(b.MaxXMLDepth < 0, "Bounds.MaxXMLDepth", strconv.Itoa(b.MaxXMLDepth)),
		check(b.MaxXMLResponses < 0, "Bounds.MaxXMLResponses", strconv.Itoa(b.MaxXMLResponses)),
		check(b.MaxAlternates < 0, "Bounds.MaxAlternates", strconv.Itoa(b.MaxAlternates)),
		check(b.MaxConcurrent < 0, "Bounds.MaxConcurrent", strconv.Itoa(b.MaxConcurrent)),
		check(b.IdleTimeout < 0, "Bounds.IdleTimeout", b.IdleTimeout.String()),
	)
}

// BudgetTracker charges cumulative requests and compressed/decoded bytes across
// an entire static operation (including original, alternate, private
// tag-peeling, and WebDAV exchanges) without shadowing per-tree [Bounds].
type BudgetTracker struct {
	requests   atomic.Int64
	compressed atomic.Int64
	decoded    atomic.Int64
	sem        chan struct{}
}

// NewBudgetTracker constructs a shared [*BudgetTracker] with an optional
// concurrency limit (`maxConcurrent > 0`).
func NewBudgetTracker(maxConcurrent int) (*BudgetTracker, error) {
	if maxConcurrent < 0 {
		return nil, &InvalidOptionsError{
			Field:  "MaxConcurrent",
			Value:  strconv.Itoa(maxConcurrent),
			Reason: "must be non-negative",
		}
	}
	var sem chan struct{}
	if maxConcurrent > 0 {
		sem = make(chan struct{}, maxConcurrent)
	}
	return &BudgetTracker{
		sem: sem,
	}, nil
}

// RequestsUsed returns total requests charged so far.
func (t *BudgetTracker) RequestsUsed() int64 {
	if t == nil {
		return 0
	}
	return t.requests.Load()
}

// CompressedBytesUsed returns total compressed wire bytes charged so far.
func (t *BudgetTracker) CompressedBytesUsed() int64 {
	if t == nil {
		return 0
	}
	return t.compressed.Load()
}

// DecodedBytesUsed returns total decoded payload bytes charged so far.
func (t *BudgetTracker) DecodedBytesUsed() int64 {
	if t == nil {
		return 0
	}
	return t.decoded.Load()
}

// AcquireSlot bounds concurrent requests when MaxConcurrent > 0.
func (t *BudgetTracker) AcquireSlot(ctx context.Context) (func(), error) {
	if t == nil || t.sem == nil {
		return func() {}, nil
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case t.sem <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() { <-t.sem })
		}, nil
	}
}

// ChargeRequest charges one network request before contact, stopping with
// [*CarrierFailureError] if bounds.MaxRequests would be exceeded.
func (t *BudgetTracker) ChargeRequest(bounds Bounds, op, phase, dest, path string) error {
	if t == nil {
		return nil
	}
	used := t.requests.Add(1)
	if used > int64(bounds.MaxRequests) {
		return &CarrierFailureError{
			Operation:   op,
			Phase:       phase,
			Destination: urlpolicy.RedactURL(dest),
			Path:        path,
			Bound:       "MaxRequests",
			Limit:       int64(bounds.MaxRequests),
			Observed:    used,
		}
	}
	return nil
}

// ChargeCompressed charges n compressed wire bytes, failing before exceeding
// bounds.MaxCompressedBytes or itemLimit (when itemBound != "").
func (t *BudgetTracker) ChargeCompressed(bounds Bounds, n int64, itemBound string, itemLimit, itemSoFar int64, op, phase, dest, path string) error {
	if t == nil || n <= 0 {
		if t != nil && itemBound != "" && itemLimit == 0 && n == 0 && itemSoFar > 0 {
			return &CarrierFailureError{
				Operation:   op,
				Phase:       phase,
				Destination: urlpolicy.RedactURL(dest),
				Path:        path,
				Bound:       itemBound,
				Limit:       itemLimit,
				Observed:    itemSoFar,
			}
		}
		return nil
	}
	if itemBound != "" && itemSoFar > itemLimit {
		return &CarrierFailureError{
			Operation:   op,
			Phase:       phase,
			Destination: urlpolicy.RedactURL(dest),
			Path:        path,
			Bound:       itemBound,
			Limit:       itemLimit,
			Observed:    itemSoFar,
		}
	}
	tot := t.compressed.Add(n)
	if tot > bounds.MaxCompressedBytes {
		return &CarrierFailureError{
			Operation:   op,
			Phase:       phase,
			Destination: urlpolicy.RedactURL(dest),
			Path:        path,
			Bound:       "MaxCompressedBytes",
			Limit:       bounds.MaxCompressedBytes,
			Observed:    tot,
		}
	}
	return nil
}

// ChargeDecoded charges n decoded bytes against itemLimit (when itemBound != "")
// and aggregate bounds.MaxDecodedBytes.
func (t *BudgetTracker) ChargeDecoded(bounds Bounds, n int64, itemBound string, itemLimit, itemSoFar int64, op, phase, dest, path string) error {
	if t == nil {
		return nil
	}
	if itemBound != "" && itemSoFar > itemLimit {
		return &CarrierFailureError{
			Operation:   op,
			Phase:       phase,
			Destination: urlpolicy.RedactURL(dest),
			Path:        path,
			Bound:       itemBound,
			Limit:       itemLimit,
			Observed:    itemSoFar,
		}
	}
	if n <= 0 {
		return nil
	}
	tot := t.decoded.Add(n)
	if tot > bounds.MaxDecodedBytes {
		return &CarrierFailureError{
			Operation:   op,
			Phase:       phase,
			Destination: urlpolicy.RedactURL(dest),
			Path:        path,
			Bound:       "MaxDecodedBytes",
			Limit:       bounds.MaxDecodedBytes,
			Observed:    tot,
		}
	}
	return nil
}

// EventKind classifies diagnostic and progress events emitted during static
// opening, fetch walking, and WebDAV push.
type EventKind string

const (
	// EventDiscovery reports static advertisement discovery (`info/refs`, `HEAD`, or `objects/info/packs`).
	EventDiscovery EventKind = "discovery"
	// EventCandidateFailed reports a failed loose or pack candidate read or verification attempt.
	EventCandidateFailed EventKind = "candidate-failed"
	// EventAlternateNotice reports a skipped or diagnosed static alternates entry.
	EventAlternateNotice EventKind = "alternate-notice"
	// EventObjectWalked reports an object queued during static reachability traversal.
	EventObjectWalked EventKind = "object-walked"
	// EventObjectObtained reports an object fetched and verified from a static remote.
	EventObjectObtained EventKind = "object-obtained"
	// EventObjectSent reports an object uploaded during a WebDAV push.
	EventObjectSent EventKind = "object-sent"
	// EventRefClassified reports pre-push classification of a target remote reference.
	EventRefClassified EventKind = "ref-classified"
	// EventRefUpdated reports completion of a per-reference WebDAV update or deletion.
	EventRefUpdated EventKind = "ref-updated"
)

// Event carries a sanitized diagnostic event (never containing credentials or
// WebDAV lock tokens) to an [EventSink].
type Event struct {
	Kind         EventKind
	Operation    string
	Phase        string
	Destination  string
	Path         string
	ID           object.ID
	Method       string
	HTTPStatus   int
	FTPReplyCode int
	Notice       string
	Err          error
}

// EventSink observes [Event] records emitted by static operations.
type EventSink interface {
	OnEvent(event Event)
}

// EventSinkFunc adapts a plain function to [EventSink].
type EventSinkFunc func(event Event)

// OnEvent invokes f(event) after sanitizing Destination and Notice, or is a
// no-op when f is nil.
func (f EventSinkFunc) OnEvent(event Event) {
	if f == nil {
		return
	}
	event.Destination = urlpolicy.RedactURL(event.Destination)
	event.Notice = urlpolicy.RedactInlineURLs(event.Notice)
	f(event)
}

func emitStaticEvent(sink EventSink, ev Event) {
	if sink == nil {
		return
	}
	if fn, ok := sink.(EventSinkFunc); ok && fn == nil {
		return
	}
	ev.Destination = urlpolicy.RedactURL(ev.Destination)
	ev.Notice = urlpolicy.RedactInlineURLs(ev.Notice)
	sink.OnEvent(ev)
}

// SchemePermission specifies whether a URL scheme is enabled for direct
// user-chosen destinations and/or non-user-initiated indirect hops (redirects
// and alternates).
type SchemePermission struct {
	AllowDirect   bool
	AllowIndirect bool
}

// AllowedSchemes configures per-scheme admission for static HTTP(S) and FTP(S)
// trees and alternates.
type AllowedSchemes struct {
	HTTP  SchemePermission
	HTTPS SchemePermission
	FTP   SchemePermission
	FTPS  SchemePermission
}

// DefaultAllowedSchemes returns Git-like scheme permissions: `http`, `https`,
// `ftp`, and `ftps` allowed for both direct and indirect hops when consented by
// [urlpolicy.Policy].
func DefaultAllowedSchemes() AllowedSchemes {
	both := SchemePermission{AllowDirect: true, AllowIndirect: true}
	return AllowedSchemes{
		HTTP:  both,
		HTTPS: both,
		FTP:   both,
		FTPS:  both,
	}
}

// Allows reports whether scheme is enabled for an indirect or direct request.
func (s AllowedSchemes) Allows(scheme string, indirect bool) bool {
	var perm SchemePermission
	switch strings.ToLower(scheme) {
	case "http":
		perm = s.HTTP
	case "https":
		perm = s.HTTPS
	case "ftp":
		perm = s.FTP
	case "ftps":
		perm = s.FTPS
	default:
		return false
	}
	if indirect {
		return perm.AllowIndirect
	}
	return perm.AllowDirect
}

// HTTPDoer executes one single-hop HTTP request without automatic redirect
// following so [HTTPPathTree] and [WebDAVTree] enforce per-hop URL consent,
// redirect modes, and credential stripping.
type HTTPDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

// HTTPDoerFunc adapts a plain function to [HTTPDoer].
type HTTPDoerFunc func(req *http.Request) (*http.Response, error)

// Do invokes f(req), returning [*CarrierFailureError] when f is nil.
func (f HTTPDoerFunc) Do(req *http.Request) (*http.Response, error) {
	if f == nil {
		return nil, &CarrierFailureError{Operation: "http", Reason: "nil HTTPDoerFunc"}
	}
	return f(req)
}

// NewHTTPClientDoer wraps client (or an isolated proxy-free [*http.Client] when
// client or client.Transport is nil) as a single-hop [HTTPDoer] that returns
// [http.ErrUseLastResponse] on 3xx replies without mutating or closing the
// caller's client.
func NewHTTPClientDoer(client *http.Client) HTTPDoer {
	cloned, _ := transport.CloneSingleHopHTTPClient(client, 0)
	return HTTPDoerFunc(cloned.Do)
}

// CachedEntity holds an optional cached HTTP representation for conditional
// `304 Not Modified` revalidation.
type CachedEntity struct {
	ETag         string
	LastModified string
	Body         []byte
}

// HTTPPathTreeOptions configures [NewHTTPPathTree] using plain scalar fields
// paired with [DefaultHTTPPathTreeOptions].
type HTTPPathTreeOptions struct {
	BaseURL                   string
	Origin                    urlpolicy.Origin
	Capabilities              PathCapabilities
	Doer                      HTTPDoer
	URLPolicy                 urlpolicy.Policy
	AllowedSchemes            AllowedSchemes
	RedirectMode              transport.RedirectMode
	Credentials               []credential.Source
	AllowCleartextCredentials bool
	UseHTTPPath               bool
	AcceptGzip                bool
	UserAgent                 string
	ExtraHeaders              http.Header
	Bounds                    Bounds
	Budget                    *BudgetTracker
	MaxRetries                int
	RetryAfter                time.Duration
	MaxRetryDelay             time.Duration
	RevalidateMutable         bool
	InitialCache              map[string]CachedEntity
	Clock                     object.Clock
	Events                    EventSink
}

// DefaultHTTPPathTreeOptions returns standard [HTTPPathTreeOptions].
func DefaultHTTPPathTreeOptions() HTTPPathTreeOptions {
	return HTTPPathTreeOptions{
		Capabilities:      DefaultPathCapabilities(),
		Doer:              NewHTTPClientDoer(nil),
		AllowedSchemes:    DefaultAllowedSchemes(),
		RedirectMode:      transport.RedirectInitial,
		AcceptGzip:        true,
		UserAgent:         "git-go",
		Bounds:            DefaultBounds(),
		MaxRetries:        0,
		RetryAfter:        0,
		MaxRetryDelay:     300 * time.Second,
		RevalidateMutable: true,
	}
}

// HTTPPathTree is a read-by-path remote HTTP(S) file tree satisfying
// [PathReader] and [RangeReader].
type HTTPPathTree struct {
	baseMu                sync.RWMutex
	baseURL               *url.URL
	baseClean             string
	redactedURL           string
	retainedOrigin        urlpolicy.Origin
	inlineUser            string
	inlineCred            *credential.Credential
	crossOriginRedirected bool

	opts   HTTPPathTreeOptions
	budget *BudgetTracker

	cacheMu sync.Mutex
	cache   map[string]CachedEntity
}

var (
	_ PathReader  = (*HTTPPathTree)(nil)
	_ RangeReader = (*HTTPPathTree)(nil)
)

// NewHTTPPathTree validates opts and constructs an [*HTTPPathTree] rooted at
// opts.BaseURL (retaining any discovery-derived base for subsequent file reads).
func NewHTTPPathTree(opts HTTPPathTreeOptions) (*HTTPPathTree, error) {
	if !opts.RedirectMode.Valid() {
		return nil, &InvalidOptionsError{
			Field:  "RedirectMode",
			Value:  strconv.Itoa(int(opts.RedirectMode)),
			Reason: "unknown RedirectMode",
		}
	}
	if !opts.Capabilities.ReadByPath {
		return nil, &InvalidOptionsError{
			Field:  "Capabilities.ReadByPath",
			Value:  "false",
			Reason: "HTTPPathTree requires ReadByPath capability",
		}
	}
	if err := ValidateBounds(opts.Bounds); err != nil {
		return nil, err
	}
	if opts.MaxRetries < 0 {
		return nil, &InvalidOptionsError{
			Field:  "MaxRetries",
			Value:  strconv.Itoa(opts.MaxRetries),
			Reason: "must be non-negative",
		}
	}
	if opts.RetryAfter < 0 {
		return nil, &InvalidOptionsError{
			Field:  "RetryAfter",
			Value:  opts.RetryAfter.String(),
			Reason: "must be non-negative",
		}
	}
	if opts.MaxRetryDelay < 0 {
		return nil, &InvalidOptionsError{
			Field:  "MaxRetryDelay",
			Value:  opts.MaxRetryDelay.String(),
			Reason: "must be non-negative",
		}
	}
	for k, vals := range opts.ExtraHeaders {
		if strings.TrimSpace(k) == "" || strings.ContainsAny(k, "\x00\r\n") {
			return nil, &InvalidOptionsError{
				Field:  "ExtraHeaders",
				Reason: "extra HTTP header name is empty or contains CR, LF, or NUL",
			}
		}
		for _, v := range vals {
			if strings.ContainsAny(v, "\x00\r\n") {
				return nil, &InvalidOptionsError{
					Field:  "ExtraHeaders",
					Reason: "extra HTTP header value contains CR, LF, or NUL",
				}
			}
		}
	}
	budget := opts.Budget
	if budget == nil {
		b, err := NewBudgetTracker(opts.Bounds.MaxConcurrent)
		if err != nil {
			return nil, err
		}
		budget = b
	}
	if opts.Doer == nil {
		return nil, &InvalidOptionsError{Field: "Doer", Reason: "nil HTTPDoer"}
	}
	if fn, ok := opts.Doer.(HTTPDoerFunc); ok && fn == nil {
		return nil, &InvalidOptionsError{Field: "Doer", Reason: "nil HTTPDoerFunc"}
	}
	if fn, ok := opts.Clock.(object.ClockFunc); ok && fn == nil {
		return nil, &InvalidOptionsError{Field: "Clock", Reason: "nil object.ClockFunc"}
	}
	opts.Credentials = slices.Clone(opts.Credentials)

	parsed, baseClean, inlineUser, inlineCred, err := parseAndValidateHTTPBaseURL(opts.BaseURL, opts.AllowedSchemes, opts.Origin.Kind != "", opts.AllowCleartextCredentials, opts.UseHTTPPath)
	if err != nil {
		return nil, err
	}

	cacheMap := make(map[string]CachedEntity, len(opts.InitialCache))
	for k, v := range opts.InitialCache {
		cacheMap[k] = CachedEntity{
			ETag:         v.ETag,
			LastModified: v.LastModified,
			Body:         bytes.Clone(v.Body),
		}
	}

	return &HTTPPathTree{
		baseURL:        parsed,
		baseClean:      baseClean,
		redactedURL:    urlpolicy.RedactURL(baseClean),
		retainedOrigin: opts.Origin,
		inlineUser:     inlineUser,
		inlineCred:     inlineCred,
		opts:           opts,
		budget:         budget,
		cache:          cacheMap,
	}, nil
}

func parseAndValidateHTTPBaseURL(raw string, schemes AllowedSchemes, indirect bool, allowCleartext bool, useHTTPPath bool) (*url.URL, string, string, *credential.Credential, error) {
	if raw == "" || strings.IndexByte(raw, 0) >= 0 {
		return nil, "", "", nil, &InvalidOptionsError{Field: "BaseURL", Reason: "empty or NUL-containing BaseURL"}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, "", "", nil, &InvalidOptionsError{Field: "BaseURL", Value: urlpolicy.RedactURL(raw), Reason: "invalid HTTP(S) URL"}
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, "", "", nil, &InvalidOptionsError{Field: "BaseURL", Value: scheme, Reason: "scheme must be http or https"}
	}
	if !schemes.Allows(scheme, indirect) {
		return nil, "", "", nil, &CarrierFailureError{
			Operation:   "open",
			Phase:       "scheme",
			Destination: urlpolicy.RedactURL(raw),
			Reason:      fmt.Sprintf("scheme %q is disabled", scheme),
		}
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, "", "", nil, &InvalidOptionsError{Field: "BaseURL", Value: urlpolicy.RedactURL(raw), Reason: "repository base URL must not carry query or fragment"}
	}

	var inlineUser string
	var inlineCred *credential.Credential
	if u.User != nil {
		inlineUser = u.User.Username()
		password, hasPass := u.User.Password()
		if hasPass {
			if !credential.IsEncryptedScheme(scheme) && !allowCleartext {
				dest, _ := credential.NewDestination(scheme, u.Host, u.Path)
				return nil, "", "", nil, &credential.CleartextRefusedError{
					Destination: dest,
					Phase:       credential.PhaseSend,
					Reason:      "cleartext password in http URL refused without explicit permission",
				}
			}
			dest, dErr := credential.NewDestination(scheme, u.Host, u.Path)
			if dErr == nil {
				c, cErr := credential.NewBasic(dest.WithoutHTTPPath(useHTTPPath), inlineUser, password, credential.BasicOptions{})
				if cErr == nil {
					inlineCred = &c
				}
			}
		}
	}

	clean := *u
	clean.Scheme = scheme
	clean.User = nil
	clean.RawQuery = ""
	clean.Fragment = ""
	clean.Path = strings.TrimRight(clean.Path, "/")
	clean.RawPath = strings.TrimRight(clean.RawPath, "/")
	baseStr := clean.String()
	return &clean, baseStr, inlineUser, inlineCred, nil
}

func (t *HTTPPathTree) currentBase() (*url.URL, string, string) {
	t.baseMu.RLock()
	cp := *t.baseURL
	clean := t.baseClean
	redacted := t.redactedURL
	t.baseMu.RUnlock()
	return &cp, clean, redacted
}

func (t *HTTPPathTree) redactedBase() string {
	t.baseMu.RLock()
	r := t.redactedURL
	t.baseMu.RUnlock()
	return r
}

func (t *HTTPPathTree) retainRedirectedDiscoveryBase(finalURL string, relPath string, sameOrigin bool) {
	u, err := url.Parse(finalURL)
	if err != nil || u.Host == "" {
		return
	}
	suffix := "/" + relPath
	if !strings.HasSuffix(u.Path, suffix) {
		return
	}
	newClean := *u
	newClean.Scheme = strings.ToLower(newClean.Scheme)
	newClean.User = nil
	newClean.RawQuery = ""
	newClean.Fragment = ""
	newClean.Path = strings.TrimRight(strings.TrimSuffix(newClean.Path, suffix), "/")
	if rawEsc := newClean.EscapedPath(); strings.HasSuffix(rawEsc, suffix) {
		newClean.RawPath = strings.TrimRight(strings.TrimSuffix(rawEsc, suffix), "/")
	} else {
		newClean.RawPath = ""
	}
	baseStr := newClean.String()
	t.baseMu.Lock()
	oldBaseClean := t.baseClean
	t.baseURL = &newClean
	t.baseClean = baseStr
	t.redactedURL = urlpolicy.RedactURL(baseStr)
	if baseStr != oldBaseClean && oldBaseClean != "" {
		t.retainedOrigin = urlpolicy.Origin{
			Kind: urlpolicy.OriginRedirect,
			Base: oldBaseClean,
		}
	}
	if !sameOrigin {
		t.crossOriginRedirected = true
		t.inlineCred = nil
		t.inlineUser = ""
	}
	t.baseMu.Unlock()
}

// Capabilities returns the explicit [PathCapabilities] of t.
func (t *HTTPPathTree) Capabilities() PathCapabilities {
	if t == nil {
		return PathCapabilities{}
	}
	return t.opts.Capabilities
}

// Bounds returns the [Bounds] enforced by t.
func (t *HTTPPathTree) Bounds() Bounds {
	if t == nil {
		return Bounds{}
	}
	return t.opts.Bounds
}

// BaseURL returns the secret-free normalized repository base URL of t.
func (t *HTTPPathTree) BaseURL() string {
	if t == nil {
		return ""
	}
	t.baseMu.RLock()
	b := t.baseClean
	t.baseMu.RUnlock()
	return b
}

// Budget returns the [*BudgetTracker] charging t's requests and bytes.
func (t *HTTPPathTree) Budget() *BudgetTracker {
	if t == nil {
		return nil
	}
	return t.budget
}

// buildConfinedPathURL escapes each validated path segment ONCE with
// url.PathEscape so percent-escapes (`%2f`, `%2e`), `?`, or `#` inside a
// segment never introduce new path components, queries, or fragments.
func (t *HTTPPathTree) buildConfinedPathURL(segments []string) string {
	baseU, _, _ := t.currentBase()
	var rawPathBuf strings.Builder
	var decodedPathBuf strings.Builder
	baseRaw := baseU.EscapedPath()
	baseRaw = strings.TrimRight(baseRaw, "/")
	baseDec := strings.TrimRight(baseU.Path, "/")
	if baseRaw != "" {
		rawPathBuf.WriteString(baseRaw)
		decodedPathBuf.WriteString(baseDec)
	}
	for _, seg := range segments {
		rawPathBuf.WriteByte('/')
		rawPathBuf.WriteString(url.PathEscape(seg))
		decodedPathBuf.WriteByte('/')
		decodedPathBuf.WriteString(seg)
	}
	u := *baseU
	u.Path = decodedPathBuf.String()
	u.RawPath = rawPathBuf.String()
	return u.String()
}

func isMutableStaticPath(relPath string) bool {
	return relPath == "info/refs" ||
		relPath == "HEAD" ||
		relPath == "packed-refs" ||
		relPath == "objects/info/packs" ||
		relPath == "objects/info/http-alternates" ||
		relPath == "objects/info/alternates" ||
		strings.HasPrefix(relPath, "refs/")
}

func itemLimitForPath(relPath string, b Bounds) (string, int64) {
	switch {
	case strings.HasPrefix(relPath, "objects/pack/") && strings.HasSuffix(relPath, ".idx"):
		return "MaxIndexBytes", min(b.MaxFileBytes, b.MaxIndexBytes)
	case strings.HasPrefix(relPath, "objects/pack/") && strings.HasSuffix(relPath, ".pack"):
		return "MaxPackBytes", min(b.MaxFileBytes, b.MaxPackBytes)
	case strings.HasPrefix(relPath, "objects/") && !strings.HasPrefix(relPath, "objects/info/"):
		return "MaxObjectBytes", min(b.MaxFileBytes, b.MaxObjectBytes)
	default:
		return "MaxFileBytes", b.MaxFileBytes
	}
}

// ReadPath reads the complete regular-file bytes at relPath using HTTP GET,
// mapping ONLY 404 to [*NoEntryError] and all other failed statuses (including
// 410) to [*CarrierFailureError].
func (t *HTTPPathTree) ReadPath(ctx context.Context, relPath string) ([]byte, error) {
	if ctx == nil {
		panic("transport/static: nil context.Context in HTTPPathTree.ReadPath is misuse")
	}
	if t == nil {
		return nil, &CarrierFailureError{Operation: "read", Path: relPath, Reason: "nil HTTPPathTree"}
	}
	redacted := t.redactedBase()
	// outside-root precedence for path calls BEFORE cancellation/contact!
	segments, err := NormalizeAndValidateRelPath(relPath, t.opts.Capabilities, redacted)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var cached CachedEntity
	var hasCached bool
	t.cacheMu.Lock()
	if c, ok := t.cache[relPath]; ok {
		cached = c
		hasCached = true
	}
	t.cacheMu.Unlock()

	hdrs := make(http.Header)
	if hasCached && (!isMutableStaticPath(relPath) || t.opts.RevalidateMutable) {
		if cached.ETag != "" {
			hdrs.Set("If-None-Match", cached.ETag)
		}
		if cached.LastModified != "" {
			hdrs.Set("If-Modified-Since", cached.LastModified)
		}
	}
	if isMutableStaticPath(relPath) && t.opts.RevalidateMutable {
		hdrs.Set("Cache-Control", "no-cache")
		hdrs.Set("Pragma", "no-cache")
	}

	targetURL := t.buildConfinedPathURL(segments)
	itemBound, itemLimit := itemLimitForPath(relPath, t.opts.Bounds)
	resp, bodyBytes, err := t.executeHTTP(ctx, "read", relPath, http.MethodGet, targetURL, hdrs, nil, t.opts.AcceptGzip, itemBound, itemLimit)
	if err != nil {
		return nil, err
	}
	redacted = t.redactedBase()

	switch resp.StatusCode {
	case http.StatusOK:
		etag := resp.Header.Get("ETag")
		lastMod := resp.Header.Get("Last-Modified")
		if etag != "" || lastMod != "" {
			t.cacheMu.Lock()
			t.cache[relPath] = CachedEntity{
				ETag:         etag,
				LastModified: lastMod,
				Body:         bytes.Clone(bodyBytes),
			}
			t.cacheMu.Unlock()
		}
		return bodyBytes, nil

	case http.StatusNotModified:
		if !hasCached {
			return nil, &CarrierFailureError{
				Operation:     "read",
				Phase:         "http",
				Destination:   redacted,
				Method:        http.MethodGet,
				Path:          relPath,
				HTTPStatus:    http.StatusNotModified,
				HasHTTPStatus: true,
				Reason:        "received 304 Not Modified without a supplied cached entity",
			}
		}
		if cached.ETag != "" {
			if respETag := resp.Header.Get("ETag"); respETag != "" && respETag != cached.ETag {
				return nil, &CarrierFailureError{
					Operation:     "read",
					Phase:         "http",
					Destination:   redacted,
					Method:        http.MethodGet,
					Path:          relPath,
					HTTPStatus:    http.StatusNotModified,
					HasHTTPStatus: true,
					Reason:        "received 304 Not Modified with mismatched ETag",
				}
			}
		}
		return bytes.Clone(cached.Body), nil

	case http.StatusNotFound:
		return nil, &NoEntryError{Path: relPath}

	default:
		return nil, &CarrierFailureError{
			Operation:     "read",
			Phase:         "http",
			Destination:   redacted,
			Method:        http.MethodGet,
			Path:          relPath,
			HTTPStatus:    resp.StatusCode,
			HasHTTPStatus: true,
			Reason:        fmt.Sprintf("HTTP %d reading %q", resp.StatusCode, relPath),
		}
	}
}

// ReadRange requests inclusive byte range `[start, end]` of relPath with
// `Range: bytes=start-end` and `Accept-Encoding: identity`, accepting 206 only
// with a matching `Content-Range` and exact length, or slicing `[start:end+1]`
// from one complete bounded 200 response.
func (t *HTTPPathTree) ReadRange(ctx context.Context, relPath string, start, end int64) ([]byte, error) {
	if ctx == nil {
		panic("transport/static: nil context.Context in HTTPPathTree.ReadRange is misuse")
	}
	if t == nil {
		return nil, &CarrierFailureError{Operation: "range", Path: relPath, Reason: "nil HTTPPathTree"}
	}
	redacted := t.redactedBase()
	segments, err := NormalizeAndValidateRelPath(relPath, t.opts.Capabilities, redacted)
	if err != nil {
		return nil, err
	}
	if start < 0 || end < start {
		return nil, &InvalidOptionsError{
			Field:  "Range",
			Value:  fmt.Sprintf("%d-%d", start, end),
			Reason: "range requires 0 <= start <= end",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	wantLen := (end - start) + 1
	hdrs := make(http.Header)
	hdrs.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	hdrs.Set("Accept-Encoding", "identity")

	targetURL := t.buildConfinedPathURL(segments)
	itemBound, itemLimit := itemLimitForPath(relPath, t.opts.Bounds)
	resp, bodyBytes, err := t.executeHTTP(ctx, "range", relPath, http.MethodGet, targetURL, hdrs, nil, false, itemBound, itemLimit)
	if err != nil {
		return nil, err
	}
	redacted = t.redactedBase()

	switch resp.StatusCode {
	case http.StatusPartialContent:
		ce := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
		if ce != "" && ce != "identity" {
			return nil, &CarrierFailureError{
				Operation:     "range",
				Phase:         "http",
				Destination:   redacted,
				Method:        http.MethodGet,
				Path:          relPath,
				HTTPStatus:    resp.StatusCode,
				HasHTTPStatus: true,
				Reason:        fmt.Sprintf("206 Partial Content used non-identity Content-Encoding %q", ce),
			}
		}
		if !validContentRange(resp.Header.Get("Content-Range"), start, end) || int64(len(bodyBytes)) != wantLen {
			return nil, &CarrierFailureError{
				Operation:     "range",
				Phase:         "http",
				Destination:   redacted,
				Method:        http.MethodGet,
				Path:          relPath,
				HTTPStatus:    resp.StatusCode,
				HasHTTPStatus: true,
				Reason:        "206 Partial Content Content-Range or body length mismatch",
			}
		}
		return bodyBytes, nil

	case http.StatusOK:
		ce := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
		if ce != "" && ce != "identity" {
			return nil, &CarrierFailureError{
				Operation:     "range",
				Phase:         "http",
				Destination:   redacted,
				Method:        http.MethodGet,
				Path:          relPath,
				HTTPStatus:    resp.StatusCode,
				HasHTTPStatus: true,
				Reason:        fmt.Sprintf("200 range fallback used non-identity Content-Encoding %q", ce),
			}
		}
		if int64(len(bodyBytes)) <= end {
			return nil, &CarrierFailureError{
				Operation:     "range",
				Phase:         "http",
				Destination:   redacted,
				Method:        http.MethodGet,
				Path:          relPath,
				HTTPStatus:    resp.StatusCode,
				HasHTTPStatus: true,
				Reason:        fmt.Sprintf("200 response length %d shorter than requested range end %d", len(bodyBytes), end),
			}
		}
		return bytes.Clone(bodyBytes[start : end+1]), nil

	case http.StatusNotFound:
		return nil, &NoEntryError{Path: relPath}

	default:
		return nil, &CarrierFailureError{
			Operation:     "range",
			Phase:         "http",
			Destination:   redacted,
			Method:        http.MethodGet,
			Path:          relPath,
			HTTPStatus:    resp.StatusCode,
			HasHTTPStatus: true,
			Reason:        fmt.Sprintf("HTTP %d reading range of %q", resp.StatusCode, relPath),
		}
	}
}

func validContentRange(hdr string, wantStart, wantEnd int64) bool {
	// RFC 9110: "bytes start-end/complete-length" or "bytes start-end/*"
	if !strings.HasPrefix(hdr, "bytes ") {
		return false
	}
	spec := strings.TrimSpace(hdr[len("bytes "):])
	rangePart, totalPart, hasSlash := strings.Cut(spec, "/")
	if !hasSlash || totalPart == "" {
		return false
	}
	sStr, eStr, hasDash := strings.Cut(rangePart, "-")
	if !hasDash {
		return false
	}
	gotStart, err1 := strconv.ParseInt(sStr, 10, 64)
	gotEnd, err2 := strconv.ParseInt(eStr, 10, 64)
	if err1 != nil || err2 != nil || gotStart != wantStart || gotEnd != wantEnd {
		return false
	}
	if totalPart != "*" {
		tot, err3 := strconv.ParseInt(totalPart, 10, 64)
		if err3 != nil || tot <= wantEnd {
			return false
		}
	}
	return true
}

var errHTTPIdleTimeout = errors.New("HTTP idle timeout exceeded")

func (t *HTTPPathTree) executeHTTP(
	ctx context.Context,
	op string,
	relPath string,
	method string,
	initialURL string,
	reqHeaders http.Header,
	reqBody []byte,
	acceptGzip bool,
	itemBound string,
	itemLimit int64,
) (*http.Response, []byte, error) {
	idle := t.opts.Bounds.IdleTimeout
	if idle <= 0 {
		return nil, nil, &CarrierFailureError{
			Operation:   op,
			Phase:       "http",
			Destination: urlpolicy.RedactURL(initialURL),
			Method:      method,
			Path:        relPath,
			Bound:       "IdleTimeout",
			Limit:       int64(idle),
			Reason:      "zero idle duration permits no waiting",
		}
	}

	release, err := t.budget.AcquireSlot(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer release()

	t.baseMu.RLock()
	curBaseClean := t.baseClean
	curOrigin := t.retainedOrigin
	inlineUser := t.inlineUser
	var activeInlineCred *credential.Credential
	if t.inlineCred != nil {
		cp := *t.inlineCred
		activeInlineCred = &cp
	}
	sameOriginAsBase := !t.crossOriginRedirected
	t.baseMu.RUnlock()

	curURL := initialURL
	curCheckReq := urlpolicy.URLCheckRequest{
		Target: curBaseClean,
		Origin: curOrigin,
	}
	// Consent on indirect initial origin before contact!
	if curOrigin.Kind != "" || t.opts.URLPolicy != nil {
		if err := urlpolicy.Check(ctx, t.opts.URLPolicy, curCheckReq); err != nil {
			return nil, nil, err
		}
	}

	curDest, _ := fullDestinationFromHTTPURL(curURL)

	var activeAnswer *credential.Answer
	var activeAuthHeader string
	var credState []string
	var sawCredAttempt bool
	credSources := transport.WrapCredentialRetrySources(t.opts.Credentials)
	if activeInlineCred != nil {
		hdr, hErr := activeInlineCred.AuthorizationHeader(curDest, curDest.IsEncrypted() || t.opts.AllowCleartextCredentials)
		if hErr != nil {
			return nil, nil, hErr
		}
		activeAuthHeader = hdr
		sawCredAttempt = true
	}

	redirects := 0
	authAttempts := 0
	retries := 0

	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if err := t.budget.ChargeRequest(t.opts.Bounds, op, "http", curURL, relPath); err != nil {
			return nil, nil, err
		}

		var bodyReader io.Reader
		if reqBody != nil {
			bodyReader = bytes.NewReader(reqBody)
		}
		hopCtx, cancelHop := context.WithCancelCause(ctx)
		var timedOut atomic.Bool
		idleTimer := time.AfterFunc(idle, func() {
			timedOut.Store(true)
			cancelHop(errHTTPIdleTimeout)
		})

		req, rErr := http.NewRequestWithContext(hopCtx, method, curURL, bodyReader)
		if rErr != nil {
			idleTimer.Stop()
			cancelHop(nil)
			return nil, nil, &CarrierFailureError{
				Operation:   op,
				Phase:       "request",
				Destination: urlpolicy.RedactURL(curURL),
				Method:      method,
				Path:        relPath,
				Reason:      "failed to construct HTTP request",
				Cause:       credential.RedactError(rErr),
			}
		}
		if reqBody != nil {
			req.ContentLength = int64(len(reqBody))
		}
		if t.opts.UserAgent != "" {
			req.Header.Set("User-Agent", t.opts.UserAgent)
		}
		if acceptGzip {
			req.Header.Set("Accept-Encoding", "gzip")
		} else if reqHeaders.Get("Accept-Encoding") == "" {
			req.Header.Set("Accept-Encoding", "identity")
		}
		// Attach configured ExtraHeaders on every request including redirect hops!
		for k, vals := range t.opts.ExtraHeaders {
			for _, v := range vals {
				req.Header.Add(k, v)
			}
		}
		for k, vals := range reqHeaders {
			req.Header[k] = slices.Clone(vals)
		}
		if activeAuthHeader != "" {
			req.Header.Set("Authorization", activeAuthHeader)
		}

		resp, doErr := t.opts.Doer.Do(req)
		if doErr != nil {
			idleTimer.Stop()
			cancelHop(nil)
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			if timedOut.Load() {
				return nil, nil, &CarrierFailureError{
					Operation:   op,
					Phase:       "http",
					Destination: urlpolicy.RedactURL(curURL),
					Method:      method,
					Path:        relPath,
					Bound:       "IdleTimeout",
					Limit:       int64(idle),
					Reason:      "HTTP response header timed out",
				}
			}
			return nil, nil, &CarrierFailureError{
				Operation:   op,
				Phase:       "http",
				Destination: urlpolicy.RedactURL(curURL),
				Method:      method,
				Path:        relPath,
				Reason:      "HTTP exchange failed",
				Cause:       credential.RedactError(doErr),
			}
		}

		// Handle 3xx redirects!
		if isRedirectStatus(resp.StatusCode) {
			idleTimer.Reset(idle)
			_ = drainAndCloseBounded(hopCtx, resp.Body, 4096)
			idleTimer.Stop()
			cancelHop(nil)

			loc := resp.Header.Get("Location")
			isInitialDiscovery := t.opts.RedirectMode == transport.RedirectInitial && (method == http.MethodGet || method == http.MethodHead) && isDiscoveryRelPath(relPath)
			canRedirect := t.opts.RedirectMode == transport.RedirectAlways || isInitialDiscovery
			if !canRedirect || loc == "" {
				return nil, nil, &CarrierFailureError{
					Operation:     op,
					Phase:         "redirect",
					Destination:   urlpolicy.RedactURL(curURL),
					Method:        method,
					Path:          relPath,
					HTTPStatus:    resp.StatusCode,
					HasHTTPStatus: true,
					Reason:        fmt.Sprintf("HTTP %d redirect refused under RedirectMode=%s", resp.StatusCode, t.opts.RedirectMode),
				}
			}
			redirects++
			if redirects > t.opts.Bounds.MaxRedirects {
				return nil, nil, &CarrierFailureError{
					Operation:   op,
					Phase:       "redirect",
					Destination: urlpolicy.RedactURL(curURL),
					Method:      method,
					Path:        relPath,
					Bound:       "MaxRedirects",
					Limit:       int64(t.opts.Bounds.MaxRedirects),
					Observed:    int64(redirects),
				}
			}
			curParsed, _ := url.Parse(curURL)
			locParsed, pErr := curParsed.Parse(loc)
			if pErr != nil || locParsed.Host == "" {
				return nil, nil, &CarrierFailureError{
					Operation:     op,
					Phase:         "redirect",
					Destination:   urlpolicy.RedactURL(curURL),
					Method:        method,
					Path:          relPath,
					HTTPStatus:    resp.StatusCode,
					HasHTTPStatus: true,
					Reason:        "invalid redirect Location",
				}
			}
			nextScheme := strings.ToLower(locParsed.Scheme)
			if (nextScheme != "http" && nextScheme != "https") || !t.opts.AllowedSchemes.Allows(nextScheme, true) {
				return nil, nil, &CarrierFailureError{
					Operation:     op,
					Phase:         "redirect",
					Destination:   urlpolicy.RedactURL(locParsed.String()),
					Method:        method,
					Path:          relPath,
					HTTPStatus:    resp.StatusCode,
					HasHTTPStatus: true,
					Reason:        fmt.Sprintf("redirect scheme %q is disabled", nextScheme),
				}
			}
			locParsed.User = nil
			if isInitialDiscovery {
				wantSuffix := "/" + relPath
				if !strings.HasSuffix(locParsed.Path, wantSuffix) || locParsed.RawQuery != "" || locParsed.Fragment != "" {
					return nil, nil, &CarrierFailureError{
						Operation:     op,
						Phase:         "redirect",
						Destination:   urlpolicy.RedactURL(locParsed.String()),
						Method:        method,
						Path:          relPath,
						HTTPStatus:    resp.StatusCode,
						HasHTTPStatus: true,
						Reason:        fmt.Sprintf("discovery redirect target did not preserve %q suffix", wantSuffix),
					}
				}
			}
			nextURL := locParsed.String()
			nextCheck := curCheckReq.WithRedirect(nextURL)
			if err := urlpolicy.Check(ctx, t.opts.URLPolicy, nextCheck); err != nil {
				return nil, nil, err
			}
			nextDest, _ := fullDestinationFromHTTPURL(nextURL)
			sameOrig, pathChanged := credential.ClassifyRedirect(curDest, nextDest)
			if !sameOrig {
				sameOriginAsBase = false
				activeAnswer = nil
				activeInlineCred = nil
				activeAuthHeader = ""
				credState = nil
				sawCredAttempt = false
				credSources = transport.WrapCredentialRetrySources(t.opts.Credentials)
				inlineUser = ""
			} else if pathChanged {
				allowClear := nextDest.IsEncrypted() || t.opts.AllowCleartextCredentials
				if activeAnswer != nil {
					if hdr, hErr := activeAnswer.Credential().AuthorizationHeader(nextDest, allowClear); hErr == nil {
						activeAuthHeader = hdr
					} else {
						activeAnswer = nil
						activeAuthHeader = ""
						credState = nil
						sawCredAttempt = false
					}
				} else if activeInlineCred != nil {
					if hdr, hErr := activeInlineCred.AuthorizationHeader(nextDest, allowClear); hErr == nil {
						activeAuthHeader = hdr
					} else {
						activeInlineCred = nil
						activeAuthHeader = ""
						sawCredAttempt = false
					}
				}
			}
			curURL = nextURL
			curCheckReq = nextCheck
			curDest = nextDest
			continue
		}

		// Handle 429 Too Many Requests with Retry-After!
		if resp.StatusCode == http.StatusTooManyRequests {
			retryAfterDur, hasRetryHdr, _ := transport.ParseHTTPRetryAfter(resp.Header.Get("Retry-After"), t.currentTime())
			idleTimer.Reset(idle)
			_ = drainAndCloseBounded(hopCtx, resp.Body, 4096)
			idleTimer.Stop()
			cancelHop(nil)

			// Only GET and HEAD requests are eligible for 429 retries!
			if method != http.MethodGet && method != http.MethodHead {
				return nil, nil, &CarrierFailureError{
					Operation:     op,
					Phase:         "http",
					Destination:   urlpolicy.RedactURL(curURL),
					Method:        method,
					Path:          relPath,
					HTTPStatus:    http.StatusTooManyRequests,
					HasHTTPStatus: true,
					RetryAfter:    retryAfterDur,
					HasRetryAfter: hasRetryHdr,
					Reason:        fmt.Sprintf("HTTP 429 rate limit on %s %q", method, relPath),
				}
			}
			waitDur := retryAfterDur
			if !hasRetryHdr || waitDur <= 0 {
				waitDur = t.opts.RetryAfter
			}
			if retries >= t.opts.MaxRetries {
				return nil, nil, &CarrierFailureError{
					Operation:     op,
					Phase:         "http",
					Destination:   urlpolicy.RedactURL(curURL),
					Method:        method,
					Path:          relPath,
					HTTPStatus:    http.StatusTooManyRequests,
					HasHTTPStatus: true,
					Bound:         "MaxRetries",
					Limit:         int64(t.opts.MaxRetries),
					Observed:      int64(retries + 1),
					RetryAfter:    waitDur,
					HasRetryAfter: true,
					Reason:        "HTTP 429 retries exhausted",
				}
			}
			if waitDur > t.opts.MaxRetryDelay {
				return nil, nil, &CarrierFailureError{
					Operation:     op,
					Phase:         "http",
					Destination:   urlpolicy.RedactURL(curURL),
					Method:        method,
					Path:          relPath,
					HTTPStatus:    http.StatusTooManyRequests,
					HasHTTPStatus: true,
					Bound:         "MaxRetryDelay",
					Limit:         int64(t.opts.MaxRetryDelay),
					Observed:      int64(waitDur),
					RetryAfter:    waitDur,
					HasRetryAfter: true,
					Reason:        "HTTP 429 Retry-After exceeds MaxRetryDelay",
				}
			}
			retries++
			if waitDur > 0 {
				waitTimer := time.NewTimer(waitDur)
				select {
				case <-ctx.Done():
					waitTimer.Stop()
					return nil, nil, ctx.Err()
				case <-waitTimer.C:
				}
			}
			continue
		}

		// Handle 401 authentication challenge!
		if resp.StatusCode == http.StatusUnauthorized {
			wwwAuth := slices.Clone(resp.Header.Values("WWW-Authenticate"))
			idleTimer.Reset(idle)
			_ = drainAndCloseBounded(hopCtx, resp.Body, 8192)
			idleTimer.Stop()
			cancelHop(nil)

			now := t.currentTime()
			var outcomeErrs []error
			if activeAnswer != nil && !activeAnswer.Credential().Continue() {
				if rErr := activeAnswer.Reject(ctx, t.opts.UseHTTPPath, now); rErr != nil {
					outcomeErrs = append(outcomeErrs, rErr)
				}
				activeAnswer = nil
				activeAuthHeader = ""
				credState = nil
			} else if activeInlineCred != nil {
				activeInlineCred = nil
				activeAuthHeader = ""
			}
			if len(credSources) > 0 && authAttempts < 4 && !curDest.IsZero() {
				authAttempts++
				var reqUser string
				if sameOriginAsBase {
					reqUser = inlineUser
				}
				allowClear := curDest.IsEncrypted() || t.opts.AllowCleartextCredentials
				reqDest := curDest.WithoutHTTPPath(t.opts.UseHTTPPath)
				ans, found, cErr := credential.Select(ctx, credential.Request{
					Destination: reqDest,
					Username:    reqUser,
					WWWAuth:     wwwAuth,
					State:       credState,
					UseHTTPPath: t.opts.UseHTTPPath,
					Now:         now,
				}, false, credSources...)
				if cErr != nil {
					return nil, nil, errors.Join(append([]error{cErr}, outcomeErrs...)...)
				}
				if found {
					hdr, hErr := ans.Credential().AuthorizationHeader(curDest, allowClear)
					if hErr != nil {
						return nil, nil, errors.Join(append([]error{hErr}, outcomeErrs...)...)
					}
					activeAnswer = ans
					activeAuthHeader = hdr
					credState = ans.Credential().StateHeaders()
					sawCredAttempt = true
					continue
				}
			}
			if activeAnswer != nil {
				if rErr := activeAnswer.Reject(ctx, t.opts.UseHTTPPath, now); rErr != nil {
					outcomeErrs = append(outcomeErrs, rErr)
				}
				activeAnswer = nil
			}
			var authCause error
			if sawCredAttempt {
				authCause = &credential.RefusedError{
					Destination: curDest,
					Phase:       credential.PhaseVerify,
					StatusCode:  http.StatusUnauthorized,
					Reason:      "HTTP 401 authentication refused",
				}
			} else {
				authCause = &credential.NoCredentialError{
					Destination: curDest,
					Phase:       credential.PhaseGet,
					Reason:      "HTTP 401 authentication required",
				}
			}
			return nil, nil, &CarrierFailureError{
				Operation:     op,
				Phase:         "http",
				Destination:   urlpolicy.RedactURL(curURL),
				Method:        method,
				Path:          relPath,
				HTTPStatus:    http.StatusUnauthorized,
				HasHTTPStatus: true,
				Reason:        fmt.Sprintf("HTTP 401 Unauthorized reading %q", relPath),
				Cause:         errors.Join(append([]error{authCause}, outcomeErrs...)...),
			}
		}

		// Retain discovery-derived base URL when RedirectInitial followed discovery
		// redirects!
		if redirects > 0 && t.opts.RedirectMode == transport.RedirectInitial && (method == http.MethodGet || method == http.MethodHead) && isDiscoveryRelPath(relPath) {
			t.retainRedirectedDiscoveryBase(curURL, relPath, sameOriginAsBase)
		}

		// Read and decode response body under compressed + decoded + idle bounds!
		bodyBytes, readErr := t.readHTTPResponseBody(ctx, hopCtx, idleTimer, &timedOut, idle, resp, acceptGzip, op, curURL, relPath, itemBound, itemLimit)
		_ = resp.Body.Close()
		idleTimer.Stop()
		cancelHop(nil)
		if readErr != nil {
			return nil, nil, readErr
		}

		if activeAnswer != nil && resp.StatusCode >= 200 && resp.StatusCode < 400 {
			if oErr := activeAnswer.ApproveOnce(ctx, t.opts.UseHTTPPath, t.currentTime()); oErr != nil {
				return nil, nil, oErr
			}
		}

		return resp, bodyBytes, nil
	}
}

func (t *HTTPPathTree) currentTime() time.Time {
	if t != nil && t.opts.Clock != nil {
		if now := t.opts.Clock.Now(); !now.IsZero() {
			return now.UTC()
		}
	}
	return time.Now().UTC()
}

func isRedirectStatus(code int) bool {
	return transport.IsHTTPRedirectStatus(code)
}

func isDiscoveryRelPath(relPath string) bool {
	return relPath == "info/refs" || relPath == "HEAD"
}

func fullDestinationFromHTTPURL(raw string) (credential.Destination, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return credential.Destination{}, err
	}
	return credential.NewDestination(u.Scheme, u.Host, u.Path)
}

func (t *HTTPPathTree) readHTTPResponseBody(
	callerCtx context.Context,
	hopCtx context.Context,
	idleTimer *time.Timer,
	timedOut *atomic.Bool,
	idle time.Duration,
	resp *http.Response,
	acceptGzip bool,
	op string,
	curURL string,
	relPath string,
	itemBound string,
	itemLimit int64,
) ([]byte, error) {
	// Pre-check Content-Length if known before reading!
	if resp.ContentLength > 0 {
		if itemBound != "" && resp.ContentLength > itemLimit {
			return nil, &CarrierFailureError{
				Operation:   op,
				Phase:       "body",
				Destination: urlpolicy.RedactURL(curURL),
				Path:        relPath,
				Bound:       itemBound,
				Limit:       itemLimit,
				Observed:    resp.ContentLength,
			}
		}
		if t.budget != nil && t.budget.CompressedBytesUsed()+resp.ContentLength > t.opts.Bounds.MaxCompressedBytes {
			return nil, &CarrierFailureError{
				Operation:   op,
				Phase:       "body",
				Destination: urlpolicy.RedactURL(curURL),
				Path:        relPath,
				Bound:       "MaxCompressedBytes",
				Limit:       t.opts.Bounds.MaxCompressedBytes,
				Observed:    t.budget.CompressedBytesUsed() + resp.ContentLength,
			}
		}
	}

	ce := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	isGzip := false
	switch ce {
	case "", "identity":
		isGzip = false
	case "gzip", "x-gzip":
		if !acceptGzip {
			return nil, &CarrierFailureError{
				Operation:     op,
				Phase:         "encoding",
				Destination:   urlpolicy.RedactURL(curURL),
				Path:          relPath,
				HTTPStatus:    resp.StatusCode,
				HasHTTPStatus: true,
				Reason:        fmt.Sprintf("unexpected HTTP Content-Encoding %q when gzip was not requested", ce),
			}
		}
		isGzip = true
	default:
		return nil, &CarrierFailureError{
			Operation:     op,
			Phase:         "encoding",
			Destination:   urlpolicy.RedactURL(curURL),
			Path:          relPath,
			HTTPStatus:    resp.StatusCode,
			HasHTTPStatus: true,
			Reason:        fmt.Sprintf("unsupported HTTP Content-Encoding %q", ce),
		}
	}

	compReader := &budgetCompressedReader{
		callerCtx: callerCtx,
		hopCtx:    hopCtx,
		idleTimer: idleTimer,
		timedOut:  timedOut,
		idle:      idle,
		r:         resp.Body,
		bounds:    t.opts.Bounds,
		budget:    t.budget,
		itemBound: "",
		itemLimit: 0,
		op:        op,
		dest:      curURL,
		path:      relPath,
	}
	if !isGzip {
		compReader.itemBound = itemBound
		compReader.itemLimit = itemLimit
	}

	var decReader io.Reader = compReader
	var gzCloser io.Closer
	if isGzip {
		gz, gErr := gzip.NewReader(compReader)
		if gErr != nil {
			if callerCtx.Err() != nil {
				return nil, callerCtx.Err()
			}
			if timedOut != nil && timedOut.Load() {
				return nil, &CarrierFailureError{
					Operation:   op,
					Phase:       "body",
					Destination: urlpolicy.RedactURL(curURL),
					Path:        relPath,
					Bound:       "IdleTimeout",
					Limit:       int64(idle),
					Reason:      "HTTP response body read timed out",
				}
			}
			return nil, &CarrierFailureError{
				Operation:   op,
				Phase:       "gzip",
				Destination: urlpolicy.RedactURL(curURL),
				Path:        relPath,
				Reason:      "invalid gzip response stream",
				Cause:       gErr,
			}
		}
		decReader = gz
		gzCloser = gz
	}
	defer func() {
		if gzCloser != nil {
			_ = gzCloser.Close()
		}
	}()

	var out bytes.Buffer
	buf := make([]byte, 32*1024)
	var decodedSoFar int64
	for {
		if err := callerCtx.Err(); err != nil {
			return nil, err
		}
		n, rErr := decReader.Read(buf)
		if n > 0 {
			decodedSoFar += int64(n)
			if bErr := t.budget.ChargeDecoded(t.opts.Bounds, int64(n), itemBound, itemLimit, decodedSoFar, op, "body", curURL, relPath); bErr != nil {
				return nil, bErr
			}
			_, _ = out.Write(buf[:n])
		}
		if rErr == io.EOF {
			return out.Bytes(), nil
		}
		if rErr != nil {
			if callerCtx.Err() != nil {
				return nil, callerCtx.Err()
			}
			if timedOut != nil && timedOut.Load() {
				return nil, &CarrierFailureError{
					Operation:     op,
					Phase:         "body",
					Destination:   urlpolicy.RedactURL(curURL),
					Path:          relPath,
					Bound:         "IdleTimeout",
					Limit:         int64(idle),
					ReceivedBytes: decodedSoFar,
					Reason:        "HTTP response body read timed out",
				}
			}
			var cf *CarrierFailureError
			if errors.As(rErr, &cf) || errors.Is(rErr, context.Canceled) || errors.Is(rErr, context.DeadlineExceeded) {
				return nil, rErr
			}
			return nil, &CarrierFailureError{
				Operation:     op,
				Phase:         "body",
				Destination:   urlpolicy.RedactURL(curURL),
				Path:          relPath,
				ReceivedBytes: decodedSoFar,
				Reason:        "error reading HTTP response body",
				Cause:         credential.RedactError(rErr),
			}
		}
	}
}

type budgetCompressedReader struct {
	callerCtx context.Context
	hopCtx    context.Context
	idleTimer *time.Timer
	timedOut  *atomic.Bool
	idle      time.Duration
	r         io.Reader
	bounds    Bounds
	budget    *BudgetTracker
	itemBound string
	itemLimit int64
	compSoFar int64
	op        string
	dest      string
	path      string
}

func (b *budgetCompressedReader) Read(p []byte) (int, error) {
	if err := b.callerCtx.Err(); err != nil {
		return 0, err
	}
	if b.idleTimer != nil && b.idle > 0 {
		b.idleTimer.Reset(b.idle)
	}
	n, err := b.r.Read(p)
	if n > 0 {
		b.compSoFar += int64(n)
		if cErr := b.budget.ChargeCompressed(b.bounds, int64(n), b.itemBound, b.itemLimit, b.compSoFar, b.op, "body", b.dest, b.path); cErr != nil {
			return n, cErr
		}
	}
	if err != nil && b.timedOut != nil && b.timedOut.Load() && b.callerCtx.Err() == nil {
		return n, &CarrierFailureError{
			Operation:   b.op,
			Phase:       "body",
			Destination: urlpolicy.RedactURL(b.dest),
			Path:        b.path,
			Bound:       "IdleTimeout",
			Limit:       int64(b.idle),
			Reason:      "HTTP response body read timed out",
		}
	}
	return n, err
}

func drainAndCloseBounded(ctx context.Context, rc io.ReadCloser, limit int64) error {
	if rc == nil {
		return nil
	}
	defer rc.Close()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(rc, limit))
	return nil
}
