package transport

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
)

const httpForeverSeconds = 31536000

// HTTPServiceConfigOption represents an optional explicit boolean override for
// one Smart HTTP service (`upload-pack`, `receive-pack`, or `upload-archive`).
type HTTPServiceConfigOption struct {
	Set     bool
	Enabled bool
}

// HTTPServiceEnablement holds resolved boolean enablement for the three HTTP
// Git services.
type HTTPServiceEnablement struct {
	UploadPack    bool
	ReceivePack   bool
	UploadArchive bool
}

// ResolveHTTPServiceEnablement resolves per-service [HTTPServiceConfigOption]
// overrides against authenticatedUser: `upload-pack` is enabled unless
// explicitly false, while `receive-pack` and `upload-archive` are enabled when
// explicitly true, disabled when explicitly false, and otherwise enabled iff
// authenticatedUser is non-empty.
func ResolveHTTPServiceEnablement(
	uploadPack HTTPServiceConfigOption,
	receivePack HTTPServiceConfigOption,
	uploadArchive HTTPServiceConfigOption,
	authenticatedUser string,
) HTTPServiceEnablement {
	up := true
	if uploadPack.Set {
		up = uploadPack.Enabled
	}
	rp := authenticatedUser != ""
	if receivePack.Set {
		rp = receivePack.Enabled
	}
	ua := authenticatedUser != ""
	if uploadArchive.Set {
		ua = uploadArchive.Enabled
	}
	return HTTPServiceEnablement{
		UploadPack:    up,
		ReceivePack:   rp,
		UploadArchive: ua,
	}
}

func isHTTPServiceEnabled(e HTTPServiceEnablement, svc Service) bool {
	switch svc {
	case ServiceUploadPack:
		return e.UploadPack
	case ServiceReceivePack:
		return e.ReceivePack
	case ServiceUploadArchive:
		return e.UploadArchive
	default:
		return false
	}
}

// StaticFileMetadata holds the content reader, exact byte size, and
// modification time of one raw static repository file
// (`objects/info/alternates`, `objects/info/http-alternates`, loose object,
// `.pack`, or `.idx`).
type StaticFileMetadata struct {
	Reader  io.ReadCloser
	Size    int64
	ModTime time.Time
}

// StaticFileSource opens raw static repository files under host confinement
// without directory enumeration, returning `present=false, err=nil` when a file
// does not exist.
type StaticFileSource interface {
	OpenStaticFile(ctx context.Context, relPath string) (meta StaticFileMetadata, present bool, err error)
}

// StaticFileSourceFunc adapts a plain function to [StaticFileSource].
type StaticFileSourceFunc func(ctx context.Context, relPath string) (StaticFileMetadata, bool, error)

// OpenStaticFile invokes f(ctx, relPath).
func (f StaticFileSourceFunc) OpenStaticFile(ctx context.Context, relPath string) (StaticFileMetadata, bool, error) {
	if ctx == nil {
		panic("transport: nil context.Context in StaticFileSourceFunc.OpenStaticFile is misuse")
	}
	if f == nil {
		return StaticFileMetadata{}, false, NewCarrierFailureError("http-server", ConversationStateless, "static-file", relPath, "nil StaticFileSourceFunc", nil)
	}
	if err := ctx.Err(); err != nil {
		return StaticFileMetadata{}, false, err
	}
	return f(ctx, relPath)
}

// HTTPStaticRepository configures static HTTP serving for one routed
// repository. Tenant namespace confinement composes by wrapping References via
// [github.com/greatliontech/git-go/reference/namespace.Wrap].
type HTTPStaticRepository struct {
	GetAnyFile bool
	References ReferenceSource
	Objects    object.Reader
	LocalPacks []string
	Files      StaticFileSource
	Clock      object.Clock
}

// HTTPCompletionHandler receives the completed [HTTPServeRecord] and terminal
// error (nil when the request completed or produced an HTTP refusal response)
// after an HTTP Git request finishes.
type HTTPCompletionHandler interface {
	OnHTTPComplete(r *http.Request, rec HTTPServeRecord, err error)
}

// HTTPCompletionHandlerFunc adapts a plain function to [HTTPCompletionHandler].
type HTTPCompletionHandlerFunc func(r *http.Request, rec HTTPServeRecord, err error)

// OnHTTPComplete invokes f(r, rec, err) when f is non-nil.
func (f HTTPCompletionHandlerFunc) OnHTTPComplete(r *http.Request, rec HTTPServeRecord, err error) {
	if f != nil {
		f(r, rec, err)
	}
}

// HTTPServerOptions configures [ServeHTTPRequest] and [NewHTTPHandler] for an
// already routed and authenticated HTTP request.
type HTTPServerOptions struct {
	BasePath          string
	RepositoryPath    string
	Exported          bool
	AuthenticatedUser string
	PeerAddress       string
	Services          HTTPServiceEnablement
	SmartHandler      ServiceHandler
	Static            *HTTPStaticRepository
	Bounds            CarrierBounds
	OnComplete        HTTPCompletionHandler
}

// DefaultHTTPServerOptions returns [HTTPServerOptions] with `Exported: true`,
// default service enablement for an anonymous request, and [DefaultCarrierBounds].
func DefaultHTTPServerOptions() HTTPServerOptions {
	return HTTPServerOptions{
		Exported: true,
		Services: ResolveHTTPServiceEnablement(HTTPServiceConfigOption{}, HTTPServiceConfigOption{}, HTTPServiceConfigOption{}, ""),
		Bounds:   DefaultCarrierBounds(),
	}
}

// ParsedHTTPRoute describes the repository base path and Git endpoint suffix
// matched from an HTTP request URL path and raw query string.
type ParsedHTTPRoute struct {
	BasePath     string
	GitPath      string
	Service      Service
	QueryService string
	IsDiscovery  bool
	IsStatic     bool
}

// ParseHTTPRoute matches urlPath and rawQuery against smart and static Git HTTP
// endpoint suffixes, splitting any repository prefix (including nested group
// paths such as `/org/team/repo.git`) into BasePath and the Git route suffix
// into GitPath.
func ParseHTTPRoute(urlPath, rawQuery string) (ParsedHTTPRoute, bool) {
	if strings.IndexByte(urlPath, 0) >= 0 {
		return ParsedHTTPRoute{}, false
	}
	cleanPath := urlPath
	if !strings.HasPrefix(cleanPath, "/") {
		cleanPath = "/" + cleanPath
	}
	basePath, gitPath, kind, postSvc := splitGitHTTPRouteSuffix(cleanPath)
	if kind == httpRouteUnknown {
		return ParsedHTTPRoute{}, false
	}
	if basePath != "" && strings.HasSuffix(basePath, "/") {
		return ParsedHTTPRoute{}, false
	}
	if gitPath == "/info/refs" {
		if hasSvcParam, svcParam := lookupQueryParameter(rawQuery, "service"); hasSvcParam {
			var parsedSvc Service
			if svc, okSvc := ParseService(svcParam); okSvc && svc != ServiceUploadArchive {
				parsedSvc = svc
			}
			return ParsedHTTPRoute{
				BasePath:     basePath,
				GitPath:      gitPath,
				Service:      parsedSvc,
				QueryService: svcParam,
				IsDiscovery:  true,
				IsStatic:     false,
			}, true
		}
	}
	if kind == httpRoutePostService {
		return ParsedHTTPRoute{
			BasePath: basePath,
			GitPath:  gitPath,
			Service:  postSvc,
			IsStatic: false,
		}, true
	}
	return ParsedHTTPRoute{
		BasePath: basePath,
		GitPath:  gitPath,
		IsStatic: true,
	}, true
}

// HTTPRequestResolution carries the per-request server configuration resolved
// by an [HTTPRequestResolver] for a matched [ParsedHTTPRoute].
//
// When StatusCode is non-zero (for example 401, 403, or 404),
// [NewDynamicHTTPHandler] writes StatusCode with no-cache headers (plus any
// Headers entries, such as WWW-Authenticate) without invoking
// [ServeHTTPRequest]. When Close is non-nil, it is called after the request
// completes.
type HTTPRequestResolution struct {
	Options    HTTPServerOptions
	StatusCode int
	Headers    http.Header
	Close      func() error
}

// HTTPRequestResolver resolves per-request [HTTPServerOptions] (and optional
// cleanup or early HTTP refusal status) for a dynamically routed Git HTTP
// request.
type HTTPRequestResolver interface {
	ResolveHTTPRequest(ctx context.Context, r *http.Request, route ParsedHTTPRoute) (HTTPRequestResolution, error)
}

// HTTPRequestResolverFunc adapts a plain function to [HTTPRequestResolver].
type HTTPRequestResolverFunc func(ctx context.Context, r *http.Request, route ParsedHTTPRoute) (HTTPRequestResolution, error)

// ResolveHTTPRequest invokes f(ctx, r, route).
func (f HTTPRequestResolverFunc) ResolveHTTPRequest(ctx context.Context, r *http.Request, route ParsedHTTPRoute) (HTTPRequestResolution, error) {
	if ctx == nil {
		panic("transport: nil context.Context in HTTPRequestResolverFunc.ResolveHTTPRequest is misuse")
	}
	if f == nil {
		return HTTPRequestResolution{}, NewCarrierFailureError("http-server", ConversationStateless, "resolve", "", "nil HTTPRequestResolverFunc", nil)
	}
	if err := ctx.Err(); err != nil {
		return HTTPRequestResolution{}, err
	}
	return f(ctx, r, route)
}

// DynamicHTTPHandlerOptions configures [NewDynamicHTTPHandler].
type DynamicHTTPHandlerOptions struct {
	Resolver   HTTPRequestResolver
	Events     EventSink
	OnComplete HTTPCompletionHandler
}

// DefaultDynamicHTTPHandlerOptions returns zero-value [DynamicHTTPHandlerOptions].
func DefaultDynamicHTTPHandlerOptions() DynamicHTTPHandlerOptions {
	return DynamicHTTPHandlerOptions{}
}

// NewDynamicHTTPHandler constructs a multi-repository [http.Handler] that
// parses each incoming Git HTTP route with [ParseHTTPRoute], resolves
// per-request [HTTPServerOptions] via opts.Resolver, delegates to
// [ServeHTTPRequest], closes any resolved repository handle, and notifies
// opts.OnComplete.
func NewDynamicHTTPHandler(opts DynamicHTTPHandlerOptions) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rec HTTPServeRecord
		var retErr error
		sw := &statusRecordingWriter{ResponseWriter: w}
		defer func() {
			if rec.Status == 0 {
				rec.Status = sw.status
			}
			if rec.BytesWritten == 0 {
				rec.BytesWritten = sw.bytes
			}
			notifyHTTPComplete(opts.OnComplete, r, rec, retErr)
		}()

		if r == nil || r.URL == nil {
			retErr = NewCarrierFailureError("http-server", ConversationStateless, "preflight", "", "nil HTTP Request", nil)
			writeInternalErrorIfUnwritten(sw)
			return
		}
		ctx := r.Context()
		if err := ctx.Err(); err != nil {
			retErr = err
			return
		}

		route, ok := ParseHTTPRoute(r.URL.Path, r.URL.RawQuery)
		if !ok {
			writeHTTPRefusal(sw, http.StatusNotFound, "")
			return
		}

		// Method check on known Git route before invoking resolver.
		if !route.IsDiscovery && route.Service != "" {
			if r.Method != http.MethodPost {
				writeWrongMethod(sw, r, "POST")
				return
			}
		} else {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				writeWrongMethod(sw, r, "GET, HEAD")
				return
			}
		}

		if opts.Resolver == nil {
			retErr = NewCarrierFailureError("http-server", ConversationStateless, "resolve", route.GitPath, "nil HTTPRequestResolver", nil)
			writeInternalErrorIfUnwritten(sw)
			return
		}
		if fn, isFn := opts.Resolver.(HTTPRequestResolverFunc); isFn && fn == nil {
			retErr = NewCarrierFailureError("http-server", ConversationStateless, "resolve", route.GitPath, "nil HTTPRequestResolverFunc", nil)
			writeInternalErrorIfUnwritten(sw)
			return
		}

		res, rErr := opts.Resolver.ResolveHTTPRequest(ctx, r, route)
		if res.Close != nil {
			defer func() {
				if cErr := res.Close(); cErr != nil && retErr == nil {
					retErr = cErr
				}
			}()
		}
		if rErr != nil {
			retErr = rErr
			if ctx.Err() == nil {
				writeInternalErrorIfUnwritten(sw)
			}
			return
		}
		if res.StatusCode != 0 {
			setNoCacheHeaders(sw.Header())
			for k, vals := range res.Headers {
				sw.Header()[k] = slices.Clone(vals)
			}
			sw.WriteHeader(res.StatusCode)
			return
		}

		srvOpts := res.Options
		if srvOpts.BasePath == "" && route.BasePath != "" {
			srvOpts.BasePath = route.BasePath
		}
		if srvOpts.RepositoryPath == "" && route.BasePath != "" {
			srvOpts.RepositoryPath = route.BasePath
		}
		for k, vals := range res.Headers {
			sw.Header()[k] = slices.Clone(vals)
		}
		rec, retErr = ServeHTTPRequest(ctx, sw, r, srvOpts, opts.Events)
	})
}

func notifyHTTPComplete(h HTTPCompletionHandler, r *http.Request, rec HTTPServeRecord, err error) {
	if h == nil {
		return
	}
	if fn, ok := h.(HTTPCompletionHandlerFunc); ok && fn == nil {
		return
	}
	h.OnHTTPComplete(r, rec, err)
}

// HTTPServeRecord summarizes the HTTP status, emitted byte count, and any
// static-reference omissions recorded during [ServeHTTPRequest].
type HTTPServeRecord struct {
	Status       int
	BytesWritten int64
	Omissions    []string
}

type statusRecordingWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	bytes       int64
}

func (w *statusRecordingWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *statusRecordingWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status = code
		w.wroteHeader = true
		w.ResponseWriter.WriteHeader(code)
	}
}

func (w *statusRecordingWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}

func (w *statusRecordingWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func setNoCacheHeaders(h http.Header) {
	h.Set("Expires", "Fri, 01 Jan 1980 00:00:00 GMT")
	h.Set("Pragma", "no-cache")
	h.Set("Cache-Control", "no-cache, max-age=0, must-revalidate")
}

func setCacheForeverHeaders(h http.Header, now time.Time) {
	utc := now.UTC()
	h.Set("Date", utc.Format(http.TimeFormat))
	h.Set("Expires", utc.Add(httpForeverSeconds*time.Second).Format(http.TimeFormat))
	h.Set("Cache-Control", "public, max-age=31536000")
}

// NewHTTPHandler adapts opts into a standard [http.Handler].
func NewHTTPHandler(opts HTTPServerOptions, events EventSink) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = ServeHTTPRequest(r.Context(), w, r, opts, events)
	})
}

// ServeHTTPRequest serves one routed smart or static Git HTTP request on `(w,
// r)` without mutating repository state in the carrier adapter.
func ServeHTTPRequest(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	opts HTTPServerOptions,
	events EventSink,
) (rec HTTPServeRecord, retErr error) {
	if ctx == nil {
		panic("transport: nil context.Context in ServeHTTPRequest is misuse")
	}

	var sw *statusRecordingWriter
	defer func() {
		if sw != nil {
			rec.Status = sw.status
			rec.BytesWritten = sw.bytes
		}
		notifyHTTPComplete(opts.OnComplete, r, rec, retErr)
	}()

	// 1. Preflight bounds BEFORE cancellation or reads.
	if err := ValidateCarrierBounds(opts.Bounds, "http-server", "preflight", ""); err != nil {
		return rec, err
	}
	if w == nil || r == nil || r.URL == nil {
		return rec, NewCarrierFailureError("http-server", ConversationStateless, "preflight", "", "nil HTTP ResponseWriter or Request", nil)
	}
	if err := ctx.Err(); err != nil {
		return rec, err
	}

	sw = &statusRecordingWriter{ResponseWriter: w}
	peerAddr := cmp.Or(opts.PeerAddress, r.RemoteAddr)

	relPath, okBase := trimHTTPBasePath(r.URL.Path, opts.BasePath)
	if !okBase {
		writeHTTPRefusal(sw, http.StatusNotFound, "")
		return rec, nil
	}

	routeKind, routeSvc, staticCategory := matchGitHTTPRoute(relPath)
	if routeKind == httpRouteUnknown {
		writeHTTPRefusal(sw, http.StatusNotFound, "")
		return rec, nil
	}

	// 2. Method check BEFORE export/service invocation.
	isHead := r.Method == http.MethodHead
	switch routeKind {
	case httpRouteGetHead:
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeWrongMethod(sw, r, "GET, HEAD")
			return rec, nil
		}
	case httpRoutePostService:
		if r.Method != http.MethodPost {
			writeWrongMethod(sw, r, "POST")
			return rec, nil
		}
	}

	// 3. Export admission (`404` when unexported).
	if !opts.Exported {
		writeHTTPRefusal(sw, http.StatusNotFound, "")
		return rec, nil
	}

	// 4. Dispatch `/info/refs` (smart when `?service=` query parameter is present, static otherwise).
	if relPath == "/info/refs" {
		hasSvcParam, svcParam := lookupQueryParameter(r.URL.RawQuery, "service")
		if hasSvcParam {
			// Smart discovery (`GET /info/refs?service=git-upload-pack` or `git-receive-pack`; archive has no discovery!).
			svc, okSvc := ParseService(svcParam)
			if !okSvc || svc == ServiceUploadArchive || !isHTTPServiceEnabled(opts.Services, svc) {
				writeHTTPRefusal(sw, http.StatusForbidden, "")
				return rec, nil
			}
			if opts.SmartHandler == nil {
				writeInternalErrorIfUnwritten(sw)
				return rec, NewCarrierFailureError("http-server", ConversationStateless, "discovery", relPath, "nil SmartHandler", nil)
			}
			if fn, ok := opts.SmartHandler.(ServiceHandlerFunc); ok && fn == nil {
				writeInternalErrorIfUnwritten(sw)
				return rec, NewCarrierFailureError("http-server", ConversationStateless, "discovery", relPath, "nil ServiceHandlerFunc", nil)
			}

			extras := ParseGitProtocolEnv(r.Header.Get("Git-Protocol"))
			ver := SelectServerVersion(svc, extras)

			var advBuf bytes.Buffer
			if ver != ProtocolV2 {
				prelude, _ := pktline.AppendTextPacket(nil, "# service="+string(svc))
				flushPkt, _ := pktline.AppendControlPacket(nil, pktline.KindFlush)
				advBuf.Write(prelude)
				advBuf.Write(flushPkt)
			}

			err := opts.SmartHandler.ServeGitService(ctx, ServiceServerRequest{
				Service:           svc,
				Kind:              ConversationStateless,
				AdvertiseOnly:     true,
				RepositoryPath:    opts.RepositoryPath,
				Version:           ver,
				ExtraParameters:   extras,
				AuthenticatedUser: opts.AuthenticatedUser,
				PeerAddress:       peerAddr,
			}, &ServiceStreams{
				Reader: bytes.NewReader(nil),
				Writer: &advBuf,
				Events: events,
			})
			if err != nil {
				if ctx.Err() != nil {
					return rec, ctx.Err()
				}
				writeInternalErrorIfUnwritten(sw)
				return rec, err
			}

			payload := stripTrailingResponseEndPacket(advBuf.Bytes())
			if int64(len(payload)) > opts.Bounds.MaxResponseBytes {
				writeInternalErrorIfUnwritten(sw)
				cerr := NewCarrierFailureError("http-server", ConversationStateless, "discovery", relPath, "advertisement exceeds MaxResponseBytes", nil)
				cerr.Bound = CarrierLimitResponseBytes
				cerr.Limit = opts.Bounds.MaxResponseBytes
				cerr.Observed = int64(len(payload))
				return rec, cerr
			}
			setNoCacheHeaders(sw.Header())
			sw.Header().Set("Content-Type", "application/x-git-"+svc.ShortName()+"-advertisement")
			sw.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			sw.WriteHeader(http.StatusOK)
			if !isHead {
				_, _ = sw.Write(payload)
			}
			return rec, nil
		}
	}

	// 5. Dispatch `POST /<service>`.
	if routeKind == httpRoutePostService {
		if !isHTTPServiceEnabled(opts.Services, routeSvc) {
			writeHTTPRefusal(sw, http.StatusForbidden, "")
			return rec, nil
		}
		wantReqType := "application/x-git-" + routeSvc.ShortName() + "-request"
		gotReqType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if gotReqType != wantReqType {
			setNoCacheHeaders(sw.Header())
			sw.WriteHeader(http.StatusUnsupportedMediaType)
			return rec, nil
		}
		if opts.SmartHandler == nil {
			writeInternalErrorIfUnwritten(sw)
			return rec, NewCarrierFailureError("http-server", ConversationStateless, "post", relPath, "nil SmartHandler", nil)
		}
		if fn, ok := opts.SmartHandler.(ServiceHandlerFunc); ok && fn == nil {
			writeInternalErrorIfUnwritten(sw)
			return rec, NewCarrierFailureError("http-server", ConversationStateless, "post", relPath, "nil ServiceHandlerFunc", nil)
		}

		reqStream, rErr := openBoundedHTTPServerRequestStream(ctx, sw, r.Body, r.Header.Get("Content-Encoding"), opts.Bounds, relPath)
		if rErr != nil {
			if ctx.Err() != nil {
				return rec, ctx.Err()
			}
			writeInternalErrorIfUnwritten(sw)
			return rec, rErr
		}
		defer func() { _ = reqStream.Close() }()

		extras := ParseGitProtocolEnv(r.Header.Get("Git-Protocol"))
		ver := SelectServerVersion(routeSvc, extras)

		outWriter := newStreamingSmartResponseWriter(
			ctx,
			sw,
			"application/x-git-"+routeSvc.ShortName()+"-result",
			relPath,
			opts.Bounds.MaxResponseBytes,
			opts.Bounds.IdleTimeout,
		)
		defer outWriter.Close()

		err := opts.SmartHandler.ServeGitService(ctx, ServiceServerRequest{
			Service:           routeSvc,
			Kind:              ConversationStateless,
			AdvertiseOnly:     false,
			RepositoryPath:    opts.RepositoryPath,
			Version:           ver,
			ExtraParameters:   extras,
			AuthenticatedUser: opts.AuthenticatedUser,
			PeerAddress:       peerAddr,
		}, &ServiceStreams{
			Reader: reqStream,
			Writer: outWriter,
			Events: events,
		})
		if err == nil {
			err = cmp.Or(reqStream.err(), outWriter.stickyErr)
		}
		if err != nil {
			if ctx.Err() != nil {
				return rec, ctx.Err()
			}
			// If the service handler already committed HTTP 200 OK (for example after
			// writing an ERR or sideband-3 fatal packet > 4 bytes), flush the trailing
			// 4-byte window (stripping any terminal 0002) so protocol error frames are
			// never truncated on the wire while still returning err to the caller.
			if outWriter.committed && outWriter.stickyErr == nil {
				_ = outWriter.Finish()
				return rec, err
			}
			writeInternalErrorIfUnwritten(sw)
			return rec, err
		}

		if fErr := outWriter.Finish(); fErr != nil {
			if ctx.Err() != nil {
				return rec, ctx.Err()
			}
			writeInternalErrorIfUnwritten(sw)
			return rec, fErr
		}
		return rec, nil
	}

	// 6. Serve read-only static HTTP repository routes when enabled.
	if opts.Static == nil {
		writeInternalErrorIfUnwritten(sw)
		return rec, NewCarrierFailureError("http-server", ConversationStateless, "static", relPath, "static repository export capability unavailable", nil)
	}
	if !opts.Static.GetAnyFile {
		writeHTTPRefusal(sw, http.StatusForbidden, "")
		return rec, nil
	}

	switch staticCategory {
	case staticRouteHead:
		body, hErr := generateLiveHTTPHead(ctx, opts.Static)
		if hErr != nil {
			if ctx.Err() != nil {
				return rec, ctx.Err()
			}
			writeInternalErrorIfUnwritten(sw)
			return rec, hErr
		}
		if int64(len(body)) > opts.Bounds.MaxResponseBytes {
			writeInternalErrorIfUnwritten(sw)
			cerr := NewCarrierFailureError("http-server", ConversationStateless, "static-head", relPath, "HEAD exceeds MaxResponseBytes", nil)
			cerr.Bound = CarrierLimitResponseBytes
			cerr.Limit = opts.Bounds.MaxResponseBytes
			cerr.Observed = int64(len(body))
			return rec, cerr
		}
		// generated HEAD adds NO adapter cache headers!
		sw.Header().Set("Content-Type", "text/plain")
		sw.Header().Set("Content-Length", strconv.Itoa(len(body)))
		sw.WriteHeader(http.StatusOK)
		if !isHead {
			_, _ = sw.Write(body)
		}
		return rec, nil

	case staticRouteInfoRefs:
		body, omissions, iErr := generateLiveHTTPInfoRefs(ctx, opts.Static, events)
		rec.Omissions = omissions
		if iErr != nil {
			if ctx.Err() != nil {
				return rec, ctx.Err()
			}
			writeInternalErrorIfUnwritten(sw)
			return rec, iErr
		}
		if int64(len(body)) > opts.Bounds.MaxResponseBytes {
			writeInternalErrorIfUnwritten(sw)
			cerr := NewCarrierFailureError("http-server", ConversationStateless, "static-refs", relPath, "info/refs exceeds MaxResponseBytes", nil)
			cerr.Bound = CarrierLimitResponseBytes
			cerr.Limit = opts.Bounds.MaxResponseBytes
			cerr.Observed = int64(len(body))
			return rec, cerr
		}
		setNoCacheHeaders(sw.Header())
		sw.Header().Set("Content-Type", "text/plain")
		sw.Header().Set("Content-Length", strconv.Itoa(len(body)))
		sw.WriteHeader(http.StatusOK)
		if !isHead {
			_, _ = sw.Write(body)
		}
		return rec, nil

	case staticRouteInfoPacks:
		body := formatStaticInfoPacks(opts.Static.LocalPacks)
		if int64(len(body)) > opts.Bounds.MaxResponseBytes {
			writeInternalErrorIfUnwritten(sw)
			cerr := NewCarrierFailureError("http-server", ConversationStateless, "static-packs", relPath, "info/packs exceeds MaxResponseBytes", nil)
			cerr.Bound = CarrierLimitResponseBytes
			cerr.Limit = opts.Bounds.MaxResponseBytes
			cerr.Observed = int64(len(body))
			return rec, cerr
		}
		setNoCacheHeaders(sw.Header())
		sw.Header().Set("Content-Type", "text/plain; charset=utf-8")
		sw.Header().Set("Content-Length", strconv.Itoa(len(body)))
		sw.WriteHeader(http.StatusOK)
		if !isHead {
			_, _ = sw.Write(body)
		}
		return rec, nil

	case staticRouteAlternates, staticRouteLoose, staticRoutePack, staticRouteIdx:
		if opts.Static.Files == nil {
			writeInternalErrorIfUnwritten(sw)
			return rec, NewCarrierFailureError("http-server", ConversationStateless, "static-file", relPath, "physical static file tree capability unavailable", nil)
		}
		if fn, ok := opts.Static.Files.(StaticFileSourceFunc); ok && fn == nil {
			writeInternalErrorIfUnwritten(sw)
			return rec, NewCarrierFailureError("http-server", ConversationStateless, "static-file", relPath, "nil StaticFileSourceFunc", nil)
		}
		fileRel := strings.TrimPrefix(relPath, "/")
		meta, present, fErr := opts.Static.Files.OpenStaticFile(ctx, fileRel)
		if fErr != nil {
			if ctx.Err() != nil {
				return rec, ctx.Err()
			}
			writeInternalErrorIfUnwritten(sw)
			return rec, fErr
		}
		if !present {
			if meta.Reader != nil {
				_ = meta.Reader.Close()
			}
			// refusal carries the no-cache set ONLY!
			writeHTTPRefusal(sw, http.StatusNotFound, "")
			return rec, nil
		}
		defer func() {
			if meta.Reader != nil {
				_ = meta.Reader.Close()
			}
		}()

		if meta.Size > opts.Bounds.MaxResponseBytes {
			writeInternalErrorIfUnwritten(sw)
			cerr := NewCarrierFailureError("http-server", ConversationStateless, "static-file", relPath, "static file exceeds MaxResponseBytes", nil)
			cerr.Bound = CarrierLimitResponseBytes
			cerr.Limit = opts.Bounds.MaxResponseBytes
			cerr.Observed = meta.Size
			return rec, cerr
		}

		var contentType string
		switch staticCategory {
		case staticRouteAlternates:
			contentType = "text/plain"
			setNoCacheHeaders(sw.Header())
		case staticRouteLoose:
			contentType = "application/x-git-loose-object"
		case staticRoutePack:
			contentType = "application/x-git-packed-objects"
		case staticRouteIdx:
			contentType = "application/x-git-packed-objects-toc"
		}
		if staticCategory != staticRouteAlternates {
			if opts.Static.Clock == nil {
				writeInternalErrorIfUnwritten(sw)
				return rec, NewCarrierFailureError("http-server", ConversationStateless, "static-file", relPath, "missing Static.Clock for forever-cached response", nil)
			}
			if fn, ok := opts.Static.Clock.(object.ClockFunc); ok && fn == nil {
				writeInternalErrorIfUnwritten(sw)
				return rec, NewCarrierFailureError("http-server", ConversationStateless, "static-file", relPath, "nil Static.ClockFunc for forever-cached response", nil)
			}
			now := opts.Static.Clock.Now()
			if now.IsZero() {
				writeInternalErrorIfUnwritten(sw)
				return rec, NewCarrierFailureError("http-server", ConversationStateless, "static-file", relPath, "zero time returned by Static.Clock for forever-cached response", nil)
			}
			setCacheForeverHeaders(sw.Header(), now)
		}
		sw.Header().Set("Content-Type", contentType)
		sw.Header().Set("Content-Length", strconv.FormatInt(meta.Size, 10))
		if !meta.ModTime.IsZero() {
			sw.Header().Set("Last-Modified", meta.ModTime.UTC().Format(http.TimeFormat))
		}
		sw.WriteHeader(http.StatusOK)
		if !isHead {
			if meta.Reader == nil {
				return rec, NewCarrierFailureError("http-server", ConversationStateless, "static-file", relPath, "nil StaticFileMetadata.Reader", nil)
			}
			written, cErr := copyBoundedStaticStream(ctx, sw, meta.Reader, opts.Bounds.MaxResponseBytes, relPath)
			if cErr != nil {
				return rec, cErr
			}
			if written != meta.Size {
				return rec, NewCarrierFailureError("http-server", ConversationStateless, "static-file", relPath, fmt.Sprintf("static file short read (%d != %d)", written, meta.Size), io.ErrUnexpectedEOF)
			}
		}
		return rec, nil
	}

	writeHTTPRefusal(sw, http.StatusNotFound, "")
	return rec, nil
}

func copyBoundedStaticStream(ctx context.Context, dst io.Writer, src io.Reader, maxBytes int64, relPath string) (int64, error) {
	var scratch [32 * 1024]byte
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		nr, rErr := src.Read(scratch[:])
		if nr > 0 {
			if total+int64(nr) > maxBytes {
				cerr := NewCarrierFailureError("http-server", ConversationStateless, "static-file", relPath, "static file stream exceeded MaxResponseBytes", nil)
				cerr.Bound = CarrierLimitResponseBytes
				cerr.Limit = maxBytes
				cerr.Observed = total + int64(nr)
				return total, cerr
			}
			nw, wErr := dst.Write(scratch[:nr])
			total += int64(nw)
			if wErr == nil && nw != nr {
				wErr = io.ErrShortWrite
			}
			if wErr != nil {
				return total, NewCarrierFailureError("http-server", ConversationStateless, "static-file", relPath, "failed writing static HTTP response", wErr)
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				return total, nil
			}
			return total, rErr
		}
	}
}

type pktIdleTimeoutErr struct{}

func (pktIdleTimeoutErr) Error() string   { return "transport: protocol idle deadline exceeded" }
func (pktIdleTimeoutErr) Timeout() bool   { return true }
func (pktIdleTimeoutErr) Temporary() bool { return true }

type rawHTTPServerRequestReader struct {
	ctx         context.Context
	body        io.ReadCloser
	rc          *http.ResponseController
	dlMu        sync.Mutex
	rcProbed    bool
	rcOK        bool
	canceled    bool
	inRead      bool
	pktWoken    bool
	pktDeadline time.Time
	stopRC      func() bool
	rcAfterDone chan struct{}
	wrapped     io.Reader
	adapter     *deadlineReaderAdapter
	gate        streamDeadlineGate
	stopWake    func()
	maxBytes    int64
	readBytes   int64
	idle        time.Duration
	relPath     string
	stickyErr   error
}

func (r *rawHTTPServerRequestReader) initLocked() {
	if r.rcProbed {
		return
	}
	r.rcProbed = true
	if r.rc != nil {
		if err := r.rc.SetReadDeadline(time.Time{}); err == nil {
			r.rcOK = true
			if r.ctx.Done() != nil {
				done := make(chan struct{})
				r.rcAfterDone = done
				r.stopRC = context.AfterFunc(r.ctx, func() {
					defer close(done)
					r.dlMu.Lock()
					r.canceled = true
					_ = r.rc.SetReadDeadline(time.Now())
					r.dlMu.Unlock()
				})
			}
		}
	}
	if !r.rcOK {
		r.wrapped, r.adapter = wrapPersistentStreamReaderNoAutoClose(r.body)
		r.stopWake = r.gate.installContextReadWake(r.ctx, r.wrapped)
	}
}

func (r *rawHTTPServerRequestReader) SetReadDeadline(t time.Time) error {
	r.dlMu.Lock()
	r.initLocked()
	r.pktDeadline = t
	rcOK := r.rcOK
	canceled := r.canceled
	wakeNow := !t.IsZero() && !t.After(time.Now())
	if wakeNow && r.inRead {
		r.pktWoken = true
	}
	if rcOK {
		if canceled || r.ctx.Err() != nil {
			_ = r.rc.SetReadDeadline(time.Now())
		} else if wakeNow {
			_ = r.rc.SetReadDeadline(t)
		}
		r.dlMu.Unlock()
		return nil
	}
	r.dlMu.Unlock()
	var rds pktline.ReadDeadlineSetter
	if s, ok := r.wrapped.(pktline.ReadDeadlineSetter); ok {
		rds = s
	}
	return r.gate.setReadDeadline(rds, t)
}

func (r *rawHTTPServerRequestReader) Read(p []byte) (int, error) {
	if r.stickyErr != nil {
		return 0, r.stickyErr
	}
	if err := r.ctx.Err(); err != nil {
		r.stickyErr = err
		return 0, err
	}
	if r.body == nil {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}

	want := len(p)
	rem := r.maxBytes - r.readBytes
	if rem <= 0 {
		want = 1
	} else if int64(want) > rem+1 {
		want = int(rem + 1)
	}

	r.dlMu.Lock()
	r.initLocked()
	rcOK := r.rcOK
	pktDL := r.pktDeadline
	now := time.Now()
	carrierDL := now.Add(r.idle)
	pktTighter := !pktDL.IsZero() && pktDL.Before(carrierDL)
	var effDL time.Time
	if pktTighter {
		if !pktDL.After(now) {
			r.dlMu.Unlock()
			return 0, pktIdleTimeoutErr{}
		}
		effDL = pktDL
	} else {
		if r.idle <= 0 && rcOK {
			r.dlMu.Unlock()
			_ = r.body.Close()
			cerr := NewCarrierFailureError("http-server", ConversationStateless, "request-body", r.relPath, "zero HTTP request read IdleTimeout permits no waiting", nil)
			cerr.Bound = CarrierLimitIdle
			cerr.IdleBound = r.idle
			r.stickyErr = cerr
			return 0, cerr
		}
		effDL = carrierDL
	}
	r.pktWoken = false
	r.inRead = true
	if rcOK {
		if r.canceled || r.ctx.Err() != nil {
			r.inRead = false
			r.dlMu.Unlock()
			r.stickyErr = cmp.Or(r.ctx.Err(), context.Canceled)
			return 0, r.stickyErr
		}
		_ = r.rc.SetReadDeadline(effDL)
	}
	r.dlMu.Unlock()

	var n int
	var err error
	if rcOK {
		n, err = r.body.Read(p[:want])
		r.dlMu.Lock()
		woken := r.pktWoken
		r.inRead = false
		r.pktWoken = false
		if !r.canceled && r.ctx.Err() == nil {
			_ = r.rc.SetReadDeadline(time.Time{})
		}
		r.dlMu.Unlock()
		if err != nil && !errors.Is(err, io.EOF) {
			if r.ctx.Err() != nil {
				err = r.ctx.Err()
			} else {
				var te interface{ Timeout() bool }
				if errors.As(err, &te) && te.Timeout() {
					if pktTighter || woken {
						return n, pktIdleTimeoutErr{}
					}
					cerr := NewCarrierFailureError("http-server", ConversationStateless, "request-body", r.relPath, "HTTP request read idle timeout exceeded", nil)
					cerr.Bound = CarrierLimitIdle
					cerr.IdleBound = r.idle
					err = cerr
				}
			}
		}
	} else {
		effIdle := r.idle
		if pktTighter {
			effIdle = max(time.Nanosecond, effDL.Sub(now))
		}
		n, err = readWithStreamDeadlines(r.wrapped, r.adapter, &r.gate, p[:want], effIdle, r.body, "http-server", ConversationStateless, "request-body", r.relPath)
		r.dlMu.Lock()
		r.inRead = false
		r.pktWoken = false
		r.dlMu.Unlock()
		if err != nil && !errors.Is(err, io.EOF) {
			if r.ctx.Err() != nil {
				err = r.ctx.Err()
			} else if pktTighter {
				var cfe *CarrierFailureError
				if errors.As(err, &cfe) && cfe.Bound == CarrierLimitIdle {
					return n, pktIdleTimeoutErr{}
				}
			}
		}
	}

	if n > 0 {
		r.readBytes += int64(n)
		if r.readBytes > r.maxBytes {
			_ = r.body.Close()
			if r.adapter != nil {
				r.adapter.joinInFlight()
			}
			cerr := NewCarrierFailureError("http-server", ConversationStateless, "request-body", r.relPath, "HTTP request stream exceeds MaxRequestBytes", nil)
			cerr.Bound = CarrierLimitRequestBytes
			cerr.Limit = r.maxBytes
			cerr.Observed = r.readBytes
			r.stickyErr = cerr
			return 0, cerr
		}
	}
	if err != nil && !errors.Is(err, io.EOF) {
		if !errors.Is(err, ErrCarrierFailure) && r.ctx.Err() == nil {
			err = NewCarrierFailureError("http-server", ConversationStateless, "request-body", r.relPath, "failed reading HTTP request stream", err)
		}
		r.stickyErr = err
		return n, err
	}
	return n, err
}

func (r *rawHTTPServerRequestReader) closeRaw() error {
	r.dlMu.Lock()
	stopRC := r.stopRC
	rcDone := r.rcAfterDone
	r.stopRC = nil
	r.rcAfterDone = nil
	r.dlMu.Unlock()
	if stopRC != nil && !stopRC() && rcDone != nil {
		<-rcDone
	}
	if r.stopWake != nil {
		r.stopWake()
		r.stopWake = nil
	}
	var closeErr error
	if r.body != nil {
		closeErr = r.body.Close()
	}
	if r.adapter != nil {
		r.adapter.joinInFlight()
	}
	return closeErr
}

type boundedHTTPServerRequestStream struct {
	mu         sync.Mutex
	raw        *rawHTTPServerRequestReader
	gz         *gzip.Reader
	decompMax  int64
	decompRead int64
	relPath    string
	stickyErr  error
	closed     bool
}

func openBoundedHTTPServerRequestStream(
	ctx context.Context,
	w http.ResponseWriter,
	body io.ReadCloser,
	contentEncoding string,
	bounds CarrierBounds,
	relPath string,
) (*boundedHTTPServerRequestStream, error) {
	enc := strings.ToLower(strings.TrimSpace(contentEncoding))
	switch enc {
	case "", "identity", "gzip", "x-gzip":
	default:
		if body != nil {
			_ = body.Close()
		}
		return nil, NewCarrierFailureError("http-server", ConversationStateless, "request-encoding", relPath, fmt.Sprintf("unsupported request Content-Encoding %q", contentEncoding), nil)
	}

	raw := &rawHTTPServerRequestReader{
		ctx:      ctx,
		body:     body,
		rc:       http.NewResponseController(w),
		maxBytes: bounds.MaxRequestBytes,
		idle:     bounds.IdleTimeout,
		relPath:  relPath,
	}

	st := &boundedHTTPServerRequestStream{
		raw:       raw,
		decompMax: bounds.MaxDecompressedBytes,
		relPath:   relPath,
	}

	if enc == "gzip" || enc == "x-gzip" {
		var src io.Reader = raw
		if body == nil {
			src = bytes.NewReader(nil)
		}
		gz, gErr := gzip.NewReader(src)
		if gErr != nil {
			_ = raw.closeRaw()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if raw.stickyErr != nil {
				return nil, raw.stickyErr
			}
			return nil, NewCarrierFailureError("http-server", ConversationStateless, "request-gzip", relPath, "invalid gzip request body", gErr)
		}
		st.gz = gz
	}
	return st, nil
}

func (s *boundedHTTPServerRequestStream) err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stickyErr != nil {
		return s.stickyErr
	}
	return s.raw.stickyErr
}

func (s *boundedHTTPServerRequestStream) SetReadDeadline(t time.Time) error {
	return s.raw.SetReadDeadline(t)
}

func (s *boundedHTTPServerRequestStream) Read(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stickyErr != nil {
		return 0, s.stickyErr
	}
	if s.closed {
		return 0, io.ErrClosedPipe
	}
	if s.gz == nil {
		return s.raw.Read(p)
	}
	if len(p) == 0 {
		return 0, nil
	}
	want := len(p)
	rem := s.decompMax - s.decompRead
	if rem <= 0 {
		want = 1
	} else if int64(want) > rem+1 {
		want = int(rem + 1)
	}
	n, rErr := s.gz.Read(p[:want])
	if n > 0 {
		s.decompRead += int64(n)
		if s.decompRead > s.decompMax {
			_ = s.raw.closeRaw()
			cerr := NewCarrierFailureError("http-server", ConversationStateless, "request-gzip", s.relPath, "decompressed HTTP request body exceeds MaxDecompressedBytes", nil)
			cerr.Bound = CarrierLimitDecompressedBytes
			cerr.Limit = s.decompMax
			cerr.Observed = s.decompRead
			s.stickyErr = cerr
			return 0, cerr
		}
	}
	if rErr != nil {
		if errors.Is(rErr, io.EOF) {
			return n, io.EOF
		}
		if s.raw.ctx.Err() != nil {
			s.stickyErr = s.raw.ctx.Err()
			return n, s.stickyErr
		}
		if s.raw.stickyErr != nil {
			s.stickyErr = s.raw.stickyErr
			return n, s.stickyErr
		}
		if errors.Is(rErr, ErrCarrierFailure) {
			s.stickyErr = rErr
			return n, rErr
		}
		cerr := NewCarrierFailureError("http-server", ConversationStateless, "request-gzip", s.relPath, "corrupt gzip request body", rErr)
		s.stickyErr = cerr
		return n, cerr
	}
	return n, nil
}

func (s *boundedHTTPServerRequestStream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	rawErr := s.raw.closeRaw()
	if s.gz != nil {
		_ = s.gz.Close()
	}
	return rawErr
}

// streamingSmartResponseWriter streams a Smart HTTP POST service response while
// holding back a 4-byte trailing window and tracking pkt-line frame boundaries
// so a terminal 0002 response-end control packet is stripped in O(1) memory
// identically to stripTrailingResponseEndPacket.
type streamingSmartResponseWriter struct {
	ctx         context.Context
	sw          *statusRecordingWriter
	rc          *http.ResponseController
	contentType string
	relPath     string
	maxBytes    int64
	idle        time.Duration

	dlMu        sync.Mutex
	rcOK        bool
	canceled    bool
	inWrite     bool
	pktWoken    bool
	pktDeadline time.Time
	afterStop   func() bool
	afterDone   chan struct{}

	emitted    int64
	committed  bool
	tail       [pktline.HeaderLength]byte
	tailLen    int
	pktValid   bool
	hdrBuf     [pktline.HeaderLength]byte
	hdrLen     int
	remPayload int
	stickyErr  error
}

func newStreamingSmartResponseWriter(
	ctx context.Context,
	sw *statusRecordingWriter,
	contentType string,
	relPath string,
	maxBytes int64,
	idle time.Duration,
) *streamingSmartResponseWriter {
	rc := http.NewResponseController(sw)
	rcOK := rc.SetWriteDeadline(time.Time{}) == nil
	w := &streamingSmartResponseWriter{
		ctx:         ctx,
		sw:          sw,
		rc:          rc,
		contentType: contentType,
		relPath:     relPath,
		maxBytes:    maxBytes,
		idle:        idle,
		rcOK:        rcOK,
		pktValid:    true,
	}
	if rcOK && ctx.Done() != nil {
		done := make(chan struct{})
		w.afterDone = done
		w.afterStop = context.AfterFunc(ctx, func() {
			defer close(done)
			w.dlMu.Lock()
			w.canceled = true
			_ = w.rc.SetWriteDeadline(time.Now())
			w.dlMu.Unlock()
		})
	}
	return w
}

func (w *streamingSmartResponseWriter) SetWriteDeadline(t time.Time) error {
	w.dlMu.Lock()
	w.pktDeadline = t
	wakeNow := !t.IsZero() && !t.After(time.Now())
	if wakeNow && w.inWrite {
		w.pktWoken = true
	}
	if w.rcOK {
		if w.canceled || w.ctx.Err() != nil {
			_ = w.rc.SetWriteDeadline(time.Now())
		} else if wakeNow {
			_ = w.rc.SetWriteDeadline(t)
		}
	}
	w.dlMu.Unlock()
	return nil
}

func (w *streamingSmartResponseWriter) Close() {
	w.dlMu.Lock()
	stop := w.afterStop
	done := w.afterDone
	w.afterStop = nil
	w.afterDone = nil
	w.dlMu.Unlock()
	if stop != nil && !stop() && done != nil {
		<-done
	}
}

func (w *streamingSmartResponseWriter) advancePktState(data []byte) {
	for len(data) > 0 && w.pktValid {
		if w.remPayload > 0 {
			n := min(w.remPayload, len(data))
			w.remPayload -= n
			data = data[n:]
			continue
		}
		need := pktline.HeaderLength - w.hdrLen
		n := min(need, len(data))
		copy(w.hdrBuf[w.hdrLen:], data[:n])
		w.hdrLen += n
		data = data[n:]
		if w.hdrLen == pktline.HeaderLength {
			kind, payloadLen, err := pktline.ParseHeader(w.hdrBuf)
			w.hdrLen = 0
			if err != nil {
				w.pktValid = false
				return
			}
			if !kind.IsControl() {
				w.remPayload = payloadLen
			}
		}
	}
}

func (w *streamingSmartResponseWriter) emitFlushed(chunk []byte) error {
	if len(chunk) == 0 {
		return nil
	}
	w.dlMu.Lock()
	rcOK := w.rcOK
	pktDL := w.pktDeadline
	canceled := w.canceled
	now := time.Now()
	carrierDL := now.Add(w.idle)
	pktTighter := !pktDL.IsZero() && pktDL.Before(carrierDL)
	var effDL time.Time
	if pktTighter {
		if !pktDL.After(now) {
			w.dlMu.Unlock()
			return pktIdleTimeoutErr{}
		}
		effDL = pktDL
	} else {
		if w.idle <= 0 && rcOK {
			w.dlMu.Unlock()
			cerr := NewCarrierFailureError("http-server", ConversationStateless, "post", w.relPath, "zero HTTP response write IdleTimeout permits no waiting", nil)
			cerr.Bound = CarrierLimitIdle
			cerr.IdleBound = w.idle
			w.stickyErr = cerr
			return cerr
		}
		effDL = carrierDL
	}
	w.pktWoken = false
	w.inWrite = true
	if rcOK {
		if canceled || w.ctx.Err() != nil {
			w.inWrite = false
			w.dlMu.Unlock()
			w.stickyErr = cmp.Or(w.ctx.Err(), context.Canceled)
			return w.stickyErr
		}
		_ = w.rc.SetWriteDeadline(effDL)
	}
	w.dlMu.Unlock()

	w.advancePktState(chunk)
	nw, err := w.sw.Write(chunk)
	w.dlMu.Lock()
	woken := w.pktWoken
	w.inWrite = false
	w.pktWoken = false
	if rcOK && !w.canceled && w.ctx.Err() == nil {
		_ = w.rc.SetWriteDeadline(time.Time{})
	}
	w.dlMu.Unlock()
	w.emitted += int64(nw)
	if err == nil && nw != len(chunk) {
		err = io.ErrShortWrite
	}
	if err != nil {
		if w.ctx.Err() != nil {
			w.stickyErr = w.ctx.Err()
			return w.stickyErr
		}
		var te interface{ Timeout() bool }
		if errors.As(err, &te) && te.Timeout() {
			if pktTighter || woken {
				return pktIdleTimeoutErr{}
			}
			cerr := NewCarrierFailureError("http-server", ConversationStateless, "post", w.relPath, "HTTP response write idle timeout exceeded", nil)
			cerr.Bound = CarrierLimitIdle
			cerr.IdleBound = w.idle
			w.stickyErr = cerr
			return cerr
		}
		cerr := NewCarrierFailureError("http-server", ConversationStateless, "post", w.relPath, "failed writing HTTP service response", err)
		w.stickyErr = cerr
		return cerr
	}
	return nil
}

func (w *streamingSmartResponseWriter) Write(p []byte) (int, error) {
	if w.stickyErr != nil {
		return 0, w.stickyErr
	}
	if err := w.ctx.Err(); err != nil {
		w.stickyErr = err
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}

	totalAvail := w.tailLen + len(p)
	if totalAvail <= pktline.HeaderLength {
		copy(w.tail[w.tailLen:], p)
		w.tailLen += len(p)
		return len(p), nil
	}

	flushTotal := totalAvail - pktline.HeaderLength
	if w.emitted+int64(flushTotal) > w.maxBytes {
		cerr := NewCarrierFailureError("http-server", ConversationStateless, "post", w.relPath, "service response exceeds MaxResponseBytes", nil)
		cerr.Bound = CarrierLimitResponseBytes
		cerr.Limit = w.maxBytes
		cerr.Observed = w.emitted + int64(flushTotal)
		w.stickyErr = cerr
		return 0, cerr
	}

	if !w.committed {
		setNoCacheHeaders(w.sw.Header())
		w.sw.Header().Set("Content-Type", w.contentType)
		w.sw.WriteHeader(http.StatusOK)
		w.committed = true
	}

	if flushTotal < w.tailLen {
		if err := w.emitFlushed(w.tail[:flushTotal]); err != nil {
			return 0, err
		}
		remTail := w.tailLen - flushTotal
		copy(w.tail[:remTail], w.tail[flushTotal:w.tailLen])
		copy(w.tail[remTail:], p)
		w.tailLen = pktline.HeaderLength
	} else {
		if w.tailLen > 0 {
			if err := w.emitFlushed(w.tail[:w.tailLen]); err != nil {
				return 0, err
			}
		}
		fromP := flushTotal - w.tailLen
		if fromP > 0 {
			if err := w.emitFlushed(p[:fromP]); err != nil {
				return 0, err
			}
		}
		copy(w.tail[:], p[fromP:])
		w.tailLen = pktline.HeaderLength
	}

	if w.hdrLen == 0 && w.remPayload == 0 {
		w.sw.Flush()
	}
	return len(p), nil
}

func (w *streamingSmartResponseWriter) Finish() error {
	if w.stickyErr != nil {
		return w.stickyErr
	}
	finalTail := w.tail[:w.tailLen]
	if w.tailLen == pktline.HeaderLength &&
		string(finalTail) == "0002" &&
		w.pktValid &&
		w.hdrLen == 0 &&
		w.remPayload == 0 {
		finalTail = nil
	}
	if len(finalTail) > 0 && w.emitted+int64(len(finalTail)) > w.maxBytes {
		cerr := NewCarrierFailureError("http-server", ConversationStateless, "post", w.relPath, "service response exceeds MaxResponseBytes", nil)
		cerr.Bound = CarrierLimitResponseBytes
		cerr.Limit = w.maxBytes
		cerr.Observed = w.emitted + int64(len(finalTail))
		w.stickyErr = cerr
		return cerr
	}
	if !w.committed {
		setNoCacheHeaders(w.sw.Header())
		w.sw.Header().Set("Content-Type", w.contentType)
		w.sw.Header().Set("Content-Length", strconv.Itoa(len(finalTail)))
		w.sw.WriteHeader(http.StatusOK)
		w.committed = true
	}
	if len(finalTail) > 0 {
		if err := w.emitFlushed(finalTail); err != nil {
			return err
		}
	}
	w.sw.Flush()
	return nil
}

func writeHTTPRefusal(sw *statusRecordingWriter, code int, allow string) {
	setNoCacheHeaders(sw.Header())
	if allow != "" {
		sw.Header().Set("Allow", allow)
	}
	sw.WriteHeader(code)
}

func writeWrongMethod(sw *statusRecordingWriter, r *http.Request, allow string) {
	if r != nil && r.ProtoAtLeast(1, 1) {
		writeHTTPRefusal(sw, http.StatusMethodNotAllowed, allow)
	} else {
		writeHTTPRefusal(sw, http.StatusBadRequest, "")
	}
}

func writeInternalErrorIfUnwritten(sw *statusRecordingWriter) {
	if !sw.wroteHeader {
		setNoCacheHeaders(sw.Header())
		sw.WriteHeader(http.StatusInternalServerError)
	}
}

func trimHTTPBasePath(urlPath, basePath string) (string, bool) {
	base := strings.TrimRight(basePath, "/")
	if base == "" {
		if !strings.HasPrefix(urlPath, "/") {
			return "/" + urlPath, true
		}
		return urlPath, true
	}
	if !strings.HasPrefix(base, "/") {
		base = "/" + base
	}
	if !strings.HasPrefix(urlPath, base+"/") {
		return "", false
	}
	return urlPath[len(base):], true
}

func lookupQueryParameter(rawQuery, key string) (bool, string) {
	if rawQuery == "" {
		return false, ""
	}
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		return false, ""
	}
	list, ok := vals[key]
	if !ok || len(list) == 0 {
		return false, ""
	}
	return true, list[len(list)-1]
}

type httpRouteKind uint8

const (
	httpRouteUnknown     httpRouteKind = 0
	httpRouteGetHead     httpRouteKind = 1
	httpRoutePostService httpRouteKind = 2
)

type staticRouteCategory uint8

const (
	staticRouteNone       staticRouteCategory = 0
	staticRouteHead       staticRouteCategory = 1
	staticRouteInfoRefs   staticRouteCategory = 2
	staticRouteAlternates staticRouteCategory = 3
	staticRouteInfoPacks  staticRouteCategory = 4
	staticRouteLoose      staticRouteCategory = 5
	staticRoutePack       staticRouteCategory = 6
	staticRouteIdx        staticRouteCategory = 7
)

var fixedGitHTTPSuffixes = [...]string{
	"/objects/info/http-alternates",
	"/objects/info/alternates",
	"/objects/info/packs",
	"/info/refs",
	"/HEAD",
	"/git-upload-pack",
	"/git-receive-pack",
	"/git-upload-archive",
}

var objectGitHTTPSuffixLengths = [...]int{50, 63, 64, 74, 87, 88}

func splitGitHTTPRouteSuffix(cleanPath string) (basePath, gitPath string, kind httpRouteKind, postSvc Service) {
	for _, suf := range fixedGitHTTPSuffixes {
		if strings.HasSuffix(cleanPath, suf) {
			k, svc, _ := matchGitHTTPRoute(suf)
			return cleanPath[:len(cleanPath)-len(suf)], suf, k, svc
		}
	}
	for _, sufLen := range objectGitHTTPSuffixLengths {
		if len(cleanPath) >= sufLen {
			suf := cleanPath[len(cleanPath)-sufLen:]
			if k, svc, _ := matchGitHTTPRoute(suf); k != httpRouteUnknown {
				return cleanPath[:len(cleanPath)-sufLen], suf, k, svc
			}
		}
	}
	return "", "", httpRouteUnknown, ""
}

func matchGitHTTPRoute(relPath string) (httpRouteKind, Service, staticRouteCategory) {
	switch relPath {
	case "/HEAD":
		return httpRouteGetHead, "", staticRouteHead
	case "/info/refs":
		return httpRouteGetHead, "", staticRouteInfoRefs
	case "/objects/info/alternates", "/objects/info/http-alternates":
		return httpRouteGetHead, "", staticRouteAlternates
	case "/objects/info/packs":
		return httpRouteGetHead, "", staticRouteInfoPacks
	case "/git-upload-pack":
		return httpRoutePostService, ServiceUploadPack, staticRouteNone
	case "/git-receive-pack":
		return httpRoutePostService, ServiceReceivePack, staticRouteNone
	case "/git-upload-archive":
		return httpRoutePostService, ServiceUploadArchive, staticRouteNone
	}

	// Loose object: `/objects/[0-9a-f]{2}/[0-9a-f]{38}` or `[0-9a-f]{62}`.
	if rest, ok := strings.CutPrefix(relPath, "/objects/"); ok {
		if len(rest) == 2+1+38 || len(rest) == 2+1+62 {
			if rest[2] == '/' && isLowerHexString(rest[:2]) && isLowerHexString(rest[3:]) {
				return httpRouteGetHead, "", staticRouteLoose
			}
		}
		if packRest, pOK := strings.CutPrefix(rest, "pack/pack-"); pOK {
			if hexPart, sOK := strings.CutSuffix(packRest, ".pack"); sOK && (len(hexPart) == 40 || len(hexPart) == 64) && isLowerHexString(hexPart) {
				return httpRouteGetHead, "", staticRoutePack
			}
			if hexPart, sOK := strings.CutSuffix(packRest, ".idx"); sOK && (len(hexPart) == 40 || len(hexPart) == 64) && isLowerHexString(hexPart) {
				return httpRouteGetHead, "", staticRouteIdx
			}
		}
	}
	return httpRouteUnknown, "", staticRouteNone
}

func isLowerHexString(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		ch := s[i]
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return false
		}
	}
	return true
}

func generateLiveHTTPHead(ctx context.Context, st *HTTPStaticRepository) ([]byte, error) {
	if st.References == nil {
		return nil, NewCarrierFailureError("http-server", ConversationStateless, "static-head", "/HEAD", "nil Static.References", nil)
	}
	noFetchCtx := promisor.WithoutFetch(ctx)
	res, err := reference.ResolveWithOptions(noFetchCtx, st.References, reference.MustNewName("HEAD"), reference.ResolveOptions{Validator: reference.AllowAllValidator()})
	if err != nil {
		if errors.Is(err, reference.ErrNotExist) || errors.Is(err, reference.ErrUnresolvable) {
			return []byte{}, nil
		}
		return nil, err
	}
	if res.Unborn {
		return []byte{}, nil
	}
	if len(res.Chain) > 1 {
		return []byte("ref: " + res.Name.String() + "\n"), nil
	}
	if res.ID.IsSet() && !res.ID.IsNull() {
		return []byte(res.ID.String() + "\n"), nil
	}
	return []byte{}, nil
}

func generateLiveHTTPInfoRefs(ctx context.Context, st *HTTPStaticRepository, events EventSink) ([]byte, []string, error) {
	if st.References == nil || st.Objects == nil {
		return nil, nil, NewCarrierFailureError("http-server", ConversationStateless, "static-refs", "/info/refs", "nil Static.References or Static.Objects", nil)
	}
	noFetchCtx := promisor.WithoutFetch(ctx)

	var listed []reference.Ref
	if err := st.References.Each(noFetchCtx, "refs/", func(r reference.Ref) error {
		if !strings.HasPrefix(r.Name, "refs/") {
			return nil
		}
		if r.Broken {
			return &reference.CorruptError{Location: r.Name, Detail: r.BrokenDetail}
		}
		listed = append(listed, r)
		return nil
	}); err != nil {
		return nil, nil, err
	}

	slices.SortFunc(listed, func(a, b reference.Ref) int {
		return cmp.Compare(a.Name, b.Name)
	})

	var buf bytes.Buffer
	var omissions []string

	for _, ref := range listed {
		if err := ctx.Err(); err != nil {
			return nil, omissions, err
		}
		var targetID object.ID
		switch {
		case ref.Value.IsDirect():
			targetID = ref.Value.TargetID()
			if !targetID.IsSet() || targetID.IsNull() {
				continue
			}
		case ref.Value.IsSymbolic():
			refName, nErr := reference.NewName(ref.Name)
			if nErr != nil {
				msg := fmt.Sprintf("omitted %s: %v", ref.Name, nErr)
				omissions = append(omissions, msg)
				emitEvent(events, Event{
					Kind:    EventNotice,
					Carrier: "http-server",
					Phase:   "static-refs",
					Message: []byte(msg),
				})
				continue
			}
			res, rErr := reference.ResolveWithOptions(noFetchCtx, st.References, refName, reference.ResolveOptions{Validator: reference.AllowAllValidator()})
			if rErr != nil {
				if errors.Is(rErr, reference.ErrNotExist) || errors.Is(rErr, reference.ErrUnresolvable) {
					continue
				}
				return nil, omissions, rErr
			}
			if res.Unborn {
				continue
			}
			targetID = res.ID
		default:
			continue
		}

		obj, oErr := st.Objects.Object(noFetchCtx, targetID)
		if oErr != nil {
			msg := fmt.Sprintf("omitted %s (%s): %v", ref.Name, targetID, oErr)
			omissions = append(omissions, msg)
			emitEvent(events, Event{
				Kind:    EventNotice,
				Carrier: "http-server",
				Phase:   "static-refs",
				Message: []byte(msg),
			})
			continue
		}

		buf.WriteString(targetID.String())
		buf.WriteByte('\t')
		buf.WriteString(ref.Name)
		buf.WriteByte('\n')

		if obj.Kind() == object.KindTag {
			peeledID, pOK := peelTagLenientNoFetch(noFetchCtx, st.Objects, obj)
			if !pOK {
				msg := fmt.Sprintf("omitted peeled row %s^{} (%s)", ref.Name, targetID)
				omissions = append(omissions, msg)
				emitEvent(events, Event{
					Kind:    EventNotice,
					Carrier: "http-server",
					Phase:   "static-refs",
					Message: []byte(msg),
				})
				continue
			}
			buf.WriteString(peeledID.String())
			buf.WriteByte('\t')
			buf.WriteString(ref.Name)
			buf.WriteString("^{}\n")
		}
	}

	return buf.Bytes(), omissions, nil
}

func peelTagLenientNoFetch(noFetchCtx context.Context, objs object.Reader, firstTag object.Object) (object.ID, bool) {
	visited := map[object.ID]bool{firstTag.ID(): true}
	cur := firstTag
	for {
		tag, ok := cur.(object.Tag)
		if !ok {
			wrapped, wErr := object.NewLazyObject(cur.ID(), object.KindTag, cur, objs)
			if wErr != nil {
				return object.ID{}, false
			}
			tag = wrapped.(object.Tag)
		}
		target, err := tag.Target(noFetchCtx)
		if err != nil {
			return object.ID{}, false
		}
		nextID := target.ID()
		if visited[nextID] {
			return object.ID{}, false
		}
		visited[nextID] = true
		nextObj, err := objs.Object(noFetchCtx, nextID)
		if err != nil || nextObj.Kind() != target.Kind() {
			return object.ID{}, false
		}
		if nextObj.Kind() != object.KindTag {
			return nextObj.ID(), true
		}
		cur = nextObj
	}
}

func formatStaticInfoPacks(orderedPackNames []string) []byte {
	var buf bytes.Buffer
	for _, name := range orderedPackNames {
		buf.WriteString("P " + name + "\n")
	}
	buf.WriteByte('\n')
	return buf.Bytes()
}
