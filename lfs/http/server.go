package http

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport"
)

const downloadHoldbackBytes = 32 * 1024

func wrapHTTPServerError(err error, phase, role, path string) error {
	if err == nil {
		return nil
	}
	err = lfs.WrapServerCallbackError(err, phase, role, path)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if lfs.IsRequestDenied(err) {
		if errors.Is(err, transport.ErrRequestDenied) {
			return err
		}
		return &transport.RequestDeniedError{
			Path:   path,
			Reason: lfs.RedactDiagnostic(err.Error()),
			Cause:  err,
		}
	}
	if errors.Is(err, transport.ErrServingFunctionFailed) {
		return err
	}
	return &transport.ServingFunctionFailedError{
		Phase:  phase,
		Role:   role,
		Reason: lfs.RedactDiagnostic(err.Error()),
		Cause:  err,
	}
}

func runServerAuthorizer(ctx context.Context, auth lfs.ServerAuthorizer, req lfs.ServerAuthRequest) error {
	return wrapHTTPServerError(lfs.AuthorizeServerCall(ctx, auth, req, "lfs-http-auth"), "lfs-http-auth", "ServerAuthorizer", req.Path)
}

func readServerJSONBody(ctx context.Context, w http.ResponseWriter, body io.ReadCloser, op string, maxBytes int64, idleTimeout time.Duration) ([]byte, error) {
	src := wrapHTTPRequestBody(w, body)
	if idleTimeout > 0 {
		bounded := lfs.NewIdleBoundedReader(ctx, op, idleTimeout, src)
		defer func() { _ = bounded.Close() }()
		src = bounded
	}
	return ReadBoundedBody(op, "MaxJSONBytes", src, maxBytes)
}

// MintedActionSpec configures [NewMintedAction].
type MintedActionSpec struct {
	Href      string
	Header    map[string]string
	ExpiresIn opt.Val[int64]
	ExpiresAt time.Time
}

// MintedAction holds a host-minted HTTP action (`href`, optional `header`, and
// optional `expires_in` / `expires_at`).
type MintedAction struct {
	Href      string
	header    map[string]string
	ExpiresIn opt.Val[int64]
	ExpiresAt time.Time
}

// NewMintedAction constructs a [MintedAction] cloning any supplied headers.
func NewMintedAction(spec MintedActionSpec) MintedAction {
	return MintedAction{
		Href:      spec.Href,
		header:    maps.Clone(spec.Header),
		ExpiresIn: spec.ExpiresIn,
		ExpiresAt: spec.ExpiresAt,
	}
}

// IsZero reports whether a holds no href, headers, or expiration metadata.
func (a MintedAction) IsZero() bool {
	return a.Href == "" && len(a.header) == 0 && !a.ExpiresIn.IsSet() && a.ExpiresAt.IsZero()
}

// Header returns a copy of the action's HTTP headers.
func (a MintedAction) Header() map[string]string {
	if len(a.header) == 0 {
		return nil
	}
	return maps.Clone(a.header)
}

// String formats a with secrets redacted.
func (a MintedAction) String() string {
	return fmt.Sprintf("MintedAction{href=%q, headers=%d}", lfs.RedactEndpoint(a.Href), len(a.header))
}

// GoString formats a with secrets redacted.
func (a MintedAction) GoString() string { return a.String() }

// Format implements [fmt.Formatter] with secrets redacted.
func (a MintedAction) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, a.String()) }

// ActionMintRequest carries the repository, principal, operation, selected
// transfer adapter, payload pair, expiry bound, request path, base endpoint,
// and optional ref context passed to [ActionMinter].
type ActionMintRequest struct {
	Repo         lfs.RepositoryID
	Principal    lfs.PrincipalID
	Operation    lfs.TransferOperation
	Adapter      string
	Pair         lfs.PayloadPair
	Path         string
	RefName      string
	BaseEndpoint string
	MaxTTL       time.Duration
	Now          time.Time
}

// ActionMintResult holds the minted actions for one payload in an HTTP batch
// response.
type ActionMintResult struct {
	Authenticated opt.Toggle
	Download      MintedAction
	Upload        MintedAction
	Verify        MintedAction
}

// ActionMinter mints host-controlled HTTP action URLs and headers without
// library-generated signing secrets.
type ActionMinter interface {
	MintActions(ctx context.Context, req ActionMintRequest) (ActionMintResult, error)
}

// ActionMinterFunc adapts a function to [ActionMinter].
type ActionMinterFunc func(ctx context.Context, req ActionMintRequest) (ActionMintResult, error)

// MintActions invokes f(ctx, req), failing with [*transport.RequestDeniedError]
// when f is nil.
func (f ActionMinterFunc) MintActions(ctx context.Context, req ActionMintRequest) (ActionMintResult, error) {
	if ctx == nil {
		panic("lfs/http: nil context.Context in ActionMinterFunc.MintActions is misuse")
	}
	if f == nil {
		return ActionMintResult{}, &transport.RequestDeniedError{Reason: "nil ActionMinterFunc"}
	}
	if err := ctx.Err(); err != nil {
		return ActionMintResult{}, err
	}
	return f(ctx, req)
}

// ActionValidateRequest carries the repository, principal, operation, payload
// pair, and HTTP request metadata passed to [ActionValidator] before serving or
// accepting action bytes.
type ActionValidateRequest struct {
	Repo      lfs.RepositoryID
	Principal lfs.PrincipalID
	Operation lfs.TransferOperation
	Pair      lfs.PayloadPair
	Method    string
	Path      string
	RawQuery  string
	headers   map[string][]string
	Now       time.Time
}

// NewActionValidateRequest constructs an [ActionValidateRequest] cloning any
// supplied HTTP headers.
func NewActionValidateRequest(
	repo lfs.RepositoryID,
	principal lfs.PrincipalID,
	op lfs.TransferOperation,
	pair lfs.PayloadPair,
	method, path, rawQuery string,
	headers map[string][]string,
	now time.Time,
) ActionValidateRequest {
	cloned := make(map[string][]string, len(headers))
	for k, vv := range headers {
		cloned[k] = slices.Clone(vv)
	}
	return ActionValidateRequest{
		Repo:      repo,
		Principal: principal,
		Operation: op,
		Pair:      pair,
		Method:    method,
		Path:      path,
		RawQuery:  rawQuery,
		headers:   cloned,
		Now:       now,
	}
}

// Header returns the first value for canonical/case-insensitive header name k.
func (r ActionValidateRequest) Header(name string) string {
	for k, vv := range r.headers {
		if strings.EqualFold(k, name) && len(vv) > 0 {
			return vv[0]
		}
	}
	return ""
}

// String formats r with headers and query parameters redacted.
func (r ActionValidateRequest) String() string {
	return fmt.Sprintf(
		"ActionValidateRequest{repo=%q, op=%s, oid=%s, size=%d, method=%s, path=%q}",
		lfs.RedactDiagnostic(string(r.Repo)),
		r.Operation,
		r.Pair.OID.Hex(),
		r.Pair.Size,
		r.Method,
		lfs.RedactDiagnostic(r.Path),
	)
}

// GoString formats r with secrets redacted.
func (r ActionValidateRequest) GoString() string { return r.String() }

// Format implements [fmt.Formatter] with secrets redacted.
func (r ActionValidateRequest) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, r.String()) }

// ActionValidator verifies that an inbound download, upload, tus, or verify
// action request is bound to `(Repo, Pair, Operation)` and unexpired at `Now`.
type ActionValidator interface {
	ValidateAction(ctx context.Context, req ActionValidateRequest) error
}

// ActionValidatorFunc adapts a function to [ActionValidator].
type ActionValidatorFunc func(ctx context.Context, req ActionValidateRequest) error

// ValidateAction invokes f(ctx, req), failing with [*transport.RequestDeniedError]
// when f is nil.
func (f ActionValidatorFunc) ValidateAction(ctx context.Context, req ActionValidateRequest) error {
	if ctx == nil {
		panic("lfs/http: nil context.Context in ActionValidatorFunc.ValidateAction is misuse")
	}
	if f == nil {
		return &transport.RequestDeniedError{Reason: "nil ActionValidatorFunc"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return f(ctx, req)
}

// RequestIdentity carries the host-routed and authenticated repository and
// principal identity for one HTTP request.
type RequestIdentity struct {
	Repo          lfs.RepositoryID
	Principal     lfs.PrincipalID
	PrincipalName string
	BaseURL       string
}

// AuthOutcome describes the admission verdict returned by
// [RequestAuthenticator.AuthenticateRequest].
type AuthOutcome struct {
	Identity         RequestIdentity
	Allowed          bool
	StatusCode       int
	Message          string
	ChallengeHeaders map[string][]string
}

// RequestAuthenticator resolves or rejects an inbound `*http.Request` into an
// [AuthOutcome], optionally supplying an HTTP status code (`401`, `403`, `404`,
// `429`, `507`, `509`) and challenge headers on admission refusal.
type RequestAuthenticator interface {
	AuthenticateRequest(r *http.Request) (AuthOutcome, error)
}

// RequestAuthenticatorFunc adapts a function to [RequestAuthenticator].
type RequestAuthenticatorFunc func(r *http.Request) (AuthOutcome, error)

// AuthenticateRequest invokes f(r), rejecting with 403 when f is nil.
func (f RequestAuthenticatorFunc) AuthenticateRequest(r *http.Request) (AuthOutcome, error) {
	if f == nil {
		return AuthOutcome{
			StatusCode: http.StatusForbidden,
			Message:    "Access denied",
		}, nil
	}
	return f(r)
}

// CommittedUploadCallback receives each durable [lfs.PutPayloadResult]
// immediately after payload publication and BEFORE the HTTP response is written
// so host callers retain committed uploads even if writing the HTTP response
// fails.
type CommittedUploadCallback func(repo lfs.RepositoryID, principal lfs.PrincipalID, res lfs.PutPayloadResult)

// ServerOptions configures [NewServer] using plain scalar fields paired with
// [DefaultServerOptions].
//
// By default (`VerifyBeforeDownload == false`), full `GET` downloads stream and
// verify SHA-256 in a single pass while holding back a 32 KiB trailing window
// before committing `200 OK` headers; if stored payload corruption is detected
// after HTTP headers are committed (`> 32 KiB`), [Server.ServeHTTP] aborts the
// HTTP connection or HTTP/2 stream via `panic(http.ErrAbortHandler)`
// ([net/http.ErrAbortHandler]). Any custom HTTP `recover()` middleware wrapping
// the handler MUST re-panic [net/http.ErrAbortHandler] so `net/http` terminates
// the incomplete response cleanly. Set `VerifyBeforeDownload: true` to pre-read
// and verify the entire payload before writing response headers.
type ServerOptions struct {
	Repo                 lfs.RepositoryID
	Principal            lfs.PrincipalID
	BaseURL              string
	Authenticator        RequestAuthenticator
	Payloads             lfs.ServerPayloadStore
	TusUploads           lfs.TusUploadStore
	EnableTus            bool
	VerifyBeforeDownload bool
	Authorizer           lfs.ServerAuthorizer
	ActionMinter         ActionMinter
	ActionValidator      ActionValidator
	Bounds               Bounds
	MaxTTL               time.Duration
	Clock                object.Clock
	OnUpload             CommittedUploadCallback
}

// DefaultServerOptions returns [ServerOptions] initialized with [DefaultBounds]
// and a 15-minute `MaxTTL`.
func DefaultServerOptions() ServerOptions {
	return ServerOptions{
		Bounds: DefaultBounds(),
		MaxTTL: 15 * time.Minute,
	}
}

// Server serves symmetric Git LFS HTTP Batch, Basic Download (with single-pass
// streaming verification, `Accept-Ranges: bytes`, and HTTP Range `206`
// support), Basic Upload, tus 1.0.0 Upload (`HEAD` + `PATCH`), and Verify
// endpoints over narrow [lfs] store and authorization capabilities without
// touching Git objects, references, index, config, or worktrees.
//
// Note: When `VerifyBeforeDownload` is false and a payload larger than 32 KiB
// fails mid-stream verification after `200 OK` headers are committed,
// [Server.ServeHTTP] panics with [net/http.ErrAbortHandler] to abort the
// stream; custom HTTP `recover()` middleware wrapping [Server] MUST re-panic
// [net/http.ErrAbortHandler].
type Server struct {
	opts ServerOptions
}

// NewServer validates opts and constructs an LFS HTTP [*Server] implementing
// [net/http.Handler].
//
// Single-pass verified `GET` downloads (`VerifyBeforeDownload == false`) abort
// mid-stream corruption detected after headers are committed by panicking with
// [net/http.ErrAbortHandler], so custom HTTP `recover()` middleware wrapping
// the handler must re-panic [net/http.ErrAbortHandler].
func NewServer(opts ServerOptions) (*Server, error) {
	if opts.Payloads == nil {
		return nil, &lfs.InvalidOptionsError{
			Op:     "lfs-http-server",
			Option: "Payloads",
			Reason: "ServerPayloadStore is required",
		}
	}
	if opts.Repo.IsZero() && opts.Authenticator == nil {
		return nil, &lfs.InvalidOptionsError{
			Op:     "lfs-http-server",
			Option: "Repo",
			Reason: "either static Repo or RequestAuthenticator is required",
		}
	}
	if !opts.Repo.IsZero() {
		if err := lfs.CheckStoreOwner(opts.Payloads, opts.Repo, "lfs-http-server"); err != nil {
			return nil, err
		}
	}
	if fn, ok := opts.Clock.(object.ClockFunc); ok && fn == nil {
		return nil, &lfs.InvalidOptionsError{
			Op:     "lfs-http-server",
			Option: "Clock",
			Reason: "nil object.ClockFunc",
		}
	}
	if opts.MaxTTL < 0 {
		return nil, &lfs.InvalidOptionsError{
			Op:     "lfs-http-server",
			Option: "MaxTTL",
			Reason: "MaxTTL must be non-negative",
		}
	}
	if err := ValidateBounds("lfs-http-server", opts.Bounds); err != nil {
		return nil, err
	}
	if opts.EnableTus && opts.TusUploads == nil {
		opts.TusUploads = NewMemoryTusUploadStore()
	}
	return &Server{opts: opts}, nil
}

func clockNow(clock object.Clock) time.Time {
	if clock != nil {
		return clock.Now().UTC()
	}
	return time.Now().UTC()
}

func resolveRequestIdentity(
	w http.ResponseWriter,
	r *http.Request,
	base RequestIdentity,
	auth RequestAuthenticator,
) (RequestIdentity, bool) {
	id := base
	if auth != nil {
		outcome, err := auth.AuthenticateRequest(r)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "Internal server error")
			return RequestIdentity{}, false
		}
		if !outcome.Allowed {
			for k, vv := range outcome.ChallengeHeaders {
				for _, v := range vv {
					w.Header().Add(k, v)
				}
			}
			code := outcome.StatusCode
			if code == 0 {
				code = http.StatusUnauthorized
			}
			msg := outcome.Message
			if msg == "" {
				msg = http.StatusText(code)
			}
			writeJSONError(w, code, msg)
			return RequestIdentity{}, false
		}
		resolved := outcome.Identity
		if !resolved.Repo.IsZero() {
			id.Repo = resolved.Repo
		}
		if !resolved.Principal.IsZero() {
			id.Principal = resolved.Principal
		}
		if resolved.PrincipalName != "" {
			id.PrincipalName = resolved.PrincipalName
		}
		if resolved.BaseURL != "" {
			id.BaseURL = resolved.BaseURL
		}
	}
	if id.Repo.IsZero() {
		writeJSONError(w, http.StatusInternalServerError, "Missing repository identity")
		return RequestIdentity{}, false
	}
	return id, true
}

func (s *Server) now() time.Time {
	return clockNow(s.opts.Clock)
}

func (s *Server) resolveIdentity(w http.ResponseWriter, r *http.Request) (RequestIdentity, bool) {
	id, ok := resolveRequestIdentity(w, r, RequestIdentity{
		Repo:      s.opts.Repo,
		Principal: s.opts.Principal,
		BaseURL:   s.opts.BaseURL,
	}, s.opts.Authenticator)
	if !ok {
		return RequestIdentity{}, false
	}
	if err := lfs.CheckStoreOwner(s.opts.Payloads, id.Repo, "serve-http"); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "Repository store owner mismatch")
		return RequestIdentity{}, false
	}
	return id, true
}

// ServeHTTP routes inbound LFS HTTP API requests ending in:
//   - `POST .../objects/batch`
//   - `GET .../objects/<oid>/<size>` (or `.../objects/<oid>` with `?size=<size>`)
//   - `PUT .../objects/<oid>/<size>`
//   - `HEAD` / `PATCH .../tus/<oid>/<size>`
//   - `POST .../verify` or `.../objects/<oid>/<size>/verify`
//
// Single-pass verified `GET` downloads abort mid-stream corruption after
// headers are committed by panicking with [net/http.ErrAbortHandler]; custom
// HTTP `recover()` middleware wrapping ServeHTTP must re-panic
// [net/http.ErrAbortHandler].
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s == nil {
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if estimateHeaderBytes(r.Header) > s.opts.Bounds.MaxHeaderBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "Request headers exceed limit")
		return
	}

	id, ok := s.resolveIdentity(w, r)
	if !ok {
		return
	}

	cleanPath := strings.TrimRight(r.URL.Path, "/")
	switch {
	case strings.HasSuffix(cleanPath, "/objects/batch"):
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusNotImplemented, "Unsupported HTTP method for batch endpoint")
			return
		}
		s.serveBatch(w, r, id, strings.TrimSuffix(cleanPath, "/objects/batch"))
		return

	case strings.HasSuffix(cleanPath, "/verify"):
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusNotImplemented, "Unsupported HTTP method for verify endpoint")
			return
		}
		s.serveVerify(w, r, id)
		return
	}

	if pair, routeKind, matched := parseObjectActionRoute(cleanPath, r.URL.Query().Get("size")); matched {
		switch routeKind {
		case "tus":
			if !s.opts.EnableTus || s.opts.TusUploads == nil {
				writeJSONError(w, http.StatusNotImplemented, "tus upload is not enabled")
				return
			}
			switch r.Method {
			case http.MethodHead:
				s.serveTusHead(w, r, id, pair)
			case http.MethodPatch:
				s.serveTusPatch(w, r, id, pair)
			default:
				writeJSONError(w, http.StatusNotImplemented, "Unsupported HTTP method for tus resource")
			}
			return
		case "objects":
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				s.serveDownload(w, r, id, pair)
			case http.MethodPut:
				s.serveBasicUpload(w, r, id, pair)
			default:
				writeJSONError(w, http.StatusNotImplemented, "Unsupported HTTP method for object resource")
			}
			return
		}
	}

	writeJSONError(w, http.StatusNotFound, "Object does not exist")
}

func parseObjectActionRoute(cleanPath string, querySize string) (pair lfs.PayloadPair, kind string, ok bool) {
	parts := strings.Split(strings.TrimPrefix(cleanPath, "/"), "/")
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i] != "objects" && parts[i] != "tus" {
			continue
		}
		rem := parts[i+1:]
		if len(rem) == 2 {
			oid, oErr := lfs.ParseOID(rem[0])
			sz, sErr := strconv.ParseInt(rem[1], 10, 64)
			if oErr == nil && sErr == nil && sz >= 0 {
				return lfs.PayloadPair{OID: oid, Size: sz}, parts[i], true
			}
		} else if len(rem) == 1 && querySize != "" {
			oid, oErr := lfs.ParseOID(rem[0])
			sz, sErr := strconv.ParseInt(querySize, 10, 64)
			if oErr == nil && sErr == nil && sz >= 0 {
				return lfs.PayloadPair{OID: oid, Size: sz}, parts[i], true
			}
		}
	}
	return lfs.PayloadPair{}, "", false
}

func (s *Server) serveBatch(w http.ResponseWriter, r *http.Request, id RequestIdentity, prefixPath string) {
	ctx := r.Context()
	rawBody, rErr := readServerJSONBody(ctx, w, r.Body, "serve-batch", s.opts.Bounds.MaxJSONBytes, s.opts.Bounds.PayloadBounds.IdleTimeout)
	if rErr != nil {
		if errors.Is(rErr, lfs.ErrLimitExceeded) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "Batch request exceeds MaxJSONBytes")
			return
		}
		writeJSONError(w, http.StatusUnprocessableEntity, "Failed reading batch request")
		return
	}

	parsed, dErr := DecodeBatchRequest(rawBody)
	if dErr != nil {
		writeJSONError(w, http.StatusUnprocessableEntity, "Malformed batch request JSON")
		return
	}
	if len(parsed.RawObjects) > s.opts.Bounds.MaxObjects {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "Batch object count exceeds MaxObjects")
		return
	}

	// Repository-level authorization BEFORE existence-dependent checks!
	if aErr := runServerAuthorizer(ctx, s.opts.Authorizer, lfs.ServerAuthRequest{
		Repo:      id.Repo,
		Principal: id.Principal,
		Operation: parsed.Operation,
		RefName:   parsed.RefName,
	}); aErr != nil {
		if lfs.IsRequestDenied(aErr) {
			if parsed.Operation == lfs.TransferDownload {
				writeJSONError(w, http.StatusNotFound, "Object does not exist")
			} else {
				writeJSONError(w, http.StatusForbidden, "Access denied")
			}
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	// Unsupported `hash_algo` returns HTTP 200 with per-object 409 and NO actions
	// BEFORE SHA-256 digest validation!
	if parsed.HashAlgo != "sha256" {
		resp := BatchResponse{
			Transfer: "basic",
			Objects:  make([]BatchResponseObject, 0, len(parsed.RawObjects)),
		}
		for _, ro := range parsed.RawObjects {
			resp.Objects = append(resp.Objects, BatchResponseObject{
				OID:  ro.OID,
				Pair: lfs.PayloadPair{Size: ro.Size},
				Error: &BatchObjectError{
					Code:    http.StatusConflict,
					Message: "Unsupported hash algorithm",
				},
			})
		}
		writeBatchJSON(w, resp)
		return
	}

	// Validate SHA-256 pairs and check for conflicting sizes.
	pairs := make([]lfs.PayloadPair, 0, len(parsed.RawObjects))
	for _, ro := range parsed.RawObjects {
		oid, oErr := lfs.ParseOID(ro.OID)
		if oErr != nil {
			writeJSONError(w, http.StatusUnprocessableEntity, "Invalid SHA-256 oid in batch request")
			return
		}
		p := lfs.PayloadPair{OID: oid, Size: ro.Size}
		if err := p.ValidateForStorage("serve-batch"); err != nil {
			writeJSONError(w, http.StatusUnprocessableEntity, "Payload size outside SHA-256 domain")
			return
		}
		pairs = append(pairs, p)
	}
	dedup, vErr := lfs.ValidateBatchPairs("serve-batch", pairs)
	if vErr != nil {
		writeJSONError(w, http.StatusUnprocessableEntity, "Conflicting sizes for digest in batch request")
		return
	}

	selectedAdapter, adapterOK := s.selectServerAdapter(parsed.Operation, parsed.Transfers)
	if !adapterOK {
		writeJSONError(w, http.StatusUnprocessableEntity, "No supported common transfer adapter")
		return
	}

	now := s.now()
	var baseEndpoint string
	if id.BaseURL != "" {
		baseEndpoint = strings.TrimRight(id.BaseURL, "/") + prefixPath
	}
	resp := BatchResponse{
		Transfer: selectedAdapter,
		HashAlgo: "sha256",
		Objects:  make([]BatchResponseObject, 0, len(dedup)),
	}

	for _, pair := range dedup {
		// Per-payload authorization BEFORE existence-dependent lookup.
		pAuthErr := runServerAuthorizer(ctx, s.opts.Authorizer, lfs.ServerAuthRequest{
			Repo:      id.Repo,
			Principal: id.Principal,
			Operation: parsed.Operation,
			Pair:      pair,
			RefName:   parsed.RefName,
		})
		if pAuthErr != nil {
			if lfs.IsRequestDenied(pAuthErr) {
				if parsed.Operation == lfs.TransferDownload {
					resp.Objects = append(resp.Objects, BatchResponseObject{
						Pair:         pair,
						HasValidPair: true,
						Error:        &BatchObjectError{Code: http.StatusNotFound, Message: "Object does not exist"},
					})
				} else {
					resp.Objects = append(resp.Objects, BatchResponseObject{
						Pair:         pair,
						HasValidPair: true,
						Error:        &BatchObjectError{Code: http.StatusForbidden, Message: "Access denied"},
					})
				}
				continue
			}
			writeJSONError(w, http.StatusInternalServerError, "Internal server error")
			return
		}

		avail, avErr := s.opts.Payloads.HasAvailability(ctx, id.Repo, pair)
		if avErr != nil {
			writeJSONError(w, http.StatusInternalServerError, "Internal server error")
			return
		}
		held := false
		if avail {
			var hErr error
			held, hErr = s.opts.Payloads.HasPayload(ctx, pair)
			if hErr != nil {
				writeJSONError(w, http.StatusInternalServerError, "Internal server error")
				return
			}
		}

		if parsed.Operation == lfs.TransferDownload {
			if !avail || !held {
				// Missing and cross-repo unavailable payloads produce identical 404 errors!
				resp.Objects = append(resp.Objects, BatchResponseObject{
					Pair:         pair,
					HasValidPair: true,
					Error:        &BatchObjectError{Code: http.StatusNotFound, Message: "Object does not exist"},
				})
				continue
			}
			minted, mErr := s.mintObjectActions(ctx, id, parsed.Operation, selectedAdapter, pair, r.URL.Path, parsed.RefName, baseEndpoint, now)
			if mErr != nil {
				if lfs.IsRequestDenied(mErr) {
					resp.Objects = append(resp.Objects, BatchResponseObject{
						Pair:         pair,
						HasValidPair: true,
						Error:        &BatchObjectError{Code: http.StatusNotFound, Message: "Object does not exist"},
					})
					continue
				}
				writeJSONError(w, http.StatusInternalServerError, "Internal server error")
				return
			}
			if minted.Download.Href == "" {
				writeJSONError(w, http.StatusInternalServerError, "Internal server error")
				return
			}
			dlWire, wErr := toWireAction(minted.Download, now)
			if wErr != nil {
				writeJSONError(w, http.StatusInternalServerError, "Internal server error")
				return
			}
			resp.Objects = append(resp.Objects, BatchResponseObject{
				Pair:          pair,
				HasValidPair:  true,
				Authenticated: minted.Authenticated,
				Actions: map[string]WireAction{
					"download": dlWire,
				},
			})
		} else {
			if avail && held {
				// Already available to this repository: omit actions!
				resp.Objects = append(resp.Objects, BatchResponseObject{
					Pair:          pair,
					HasValidPair:  true,
					Authenticated: opt.ToggleTrue,
				})
				continue
			}
			if pair.Size > s.opts.Bounds.PayloadBounds.MaxPayloadBytes {
				resp.Objects = append(resp.Objects, BatchResponseObject{
					Pair:         pair,
					HasValidPair: true,
					Error:        &BatchObjectError{Code: http.StatusRequestEntityTooLarge, Message: "Object exceeds payload size limit"},
				})
				continue
			}
			minted, mErr := s.mintObjectActions(ctx, id, parsed.Operation, selectedAdapter, pair, r.URL.Path, parsed.RefName, baseEndpoint, now)
			if mErr != nil {
				if lfs.IsRequestDenied(mErr) {
					resp.Objects = append(resp.Objects, BatchResponseObject{
						Pair:         pair,
						HasValidPair: true,
						Error:        &BatchObjectError{Code: http.StatusForbidden, Message: "Access denied"},
					})
					continue
				}
				writeJSONError(w, http.StatusInternalServerError, "Internal server error")
				return
			}
			if minted.Upload.Href == "" {
				writeJSONError(w, http.StatusInternalServerError, "Internal server error")
				return
			}
			upWire, uErr := toWireAction(minted.Upload, now)
			if uErr != nil {
				writeJSONError(w, http.StatusInternalServerError, "Internal server error")
				return
			}
			acts := map[string]WireAction{"upload": upWire}
			if !minted.Verify.IsZero() {
				if minted.Verify.Href == "" {
					writeJSONError(w, http.StatusInternalServerError, "Internal server error")
					return
				}
				verWire, vwErr := toWireAction(minted.Verify, now)
				if vwErr != nil {
					writeJSONError(w, http.StatusInternalServerError, "Internal server error")
					return
				}
				acts["verify"] = verWire
			}
			resp.Objects = append(resp.Objects, BatchResponseObject{
				Pair:          pair,
				HasValidPair:  true,
				Authenticated: minted.Authenticated,
				Actions:       acts,
			})
		}
	}

	writeBatchJSON(w, resp)
}

func (s *Server) selectServerAdapter(op lfs.TransferOperation, offered []string) (string, bool) {
	if op == lfs.TransferUpload && s.opts.EnableTus && slices.Contains(offered, "tus") {
		return "tus", true
	}
	if slices.Contains(offered, "basic") {
		return "basic", true
	}
	return "", false
}

func (s *Server) mintObjectActions(
	ctx context.Context,
	id RequestIdentity,
	op lfs.TransferOperation,
	adapter string,
	pair lfs.PayloadPair,
	reqPath string,
	refName string,
	baseEndpoint string,
	now time.Time,
) (ActionMintResult, error) {
	if s.opts.ActionMinter != nil {
		if fn, ok := s.opts.ActionMinter.(ActionMinterFunc); ok && fn == nil {
			return ActionMintResult{}, wrapHTTPServerError(&lfs.RequestDeniedError{Reason: "nil ActionMinterFunc"}, "mint-http-action", "ActionMinter", reqPath)
		}
		res, err := s.opts.ActionMinter.MintActions(ctx, ActionMintRequest{
			Repo:         id.Repo,
			Principal:    id.Principal,
			Operation:    op,
			Adapter:      adapter,
			Pair:         pair,
			Path:         reqPath,
			RefName:      refName,
			BaseEndpoint: baseEndpoint,
			MaxTTL:       s.opts.MaxTTL,
			Now:          now,
		})
		if err != nil {
			return ActionMintResult{}, wrapHTTPServerError(err, "mint-http-action", "ActionMinter", reqPath)
		}
		return res, nil
	}

	if id.BaseURL == "" || baseEndpoint == "" {
		return ActionMintResult{}, wrapHTTPServerError(&lfs.ServingFunctionFailedError{
			Phase:  "mint-http-action",
			Role:   "BaseURL",
			Reason: "host-configured BaseURL or ActionMinter is required to mint batch actions",
		}, "mint-http-action", "BaseURL", reqPath)
	}

	// Default self-referential routes under host-configured `baseEndpoint` when no custom ActionMinter is supplied.
	var expOpt opt.Val[int64]
	if expSec := int64(s.opts.MaxTTL / time.Second); expSec > 0 {
		expOpt = opt.Of(expSec)
	}
	if op == lfs.TransferDownload {
		return ActionMintResult{
			Authenticated: opt.ToggleTrue,
			Download: NewMintedAction(MintedActionSpec{
				Href:      fmt.Sprintf("%s/objects/%s/%d", baseEndpoint, pair.OID.Hex(), pair.Size),
				ExpiresIn: expOpt,
			}),
		}, nil
	}
	routeSeg := "objects"
	if adapter == "tus" {
		routeSeg = "tus"
	}
	return ActionMintResult{
		Authenticated: opt.ToggleTrue,
		Upload: NewMintedAction(MintedActionSpec{
			Href:      fmt.Sprintf("%s/%s/%s/%d", baseEndpoint, routeSeg, pair.OID.Hex(), pair.Size),
			ExpiresIn: expOpt,
		}),
		Verify: NewMintedAction(MintedActionSpec{
			Href:      fmt.Sprintf("%s/verify", baseEndpoint),
			ExpiresIn: expOpt,
		}),
	}, nil
}

func toWireAction(m MintedAction, now time.Time) (WireAction, error) {
	hdrs := m.Header()
	if err := lfs.ValidateActionHeaders("mint-action", m.Href, hdrs); err != nil {
		return WireAction{}, err
	}
	var rawExp string
	if !m.ExpiresAt.IsZero() {
		rawExp = m.ExpiresAt.UTC().Format(time.RFC3339Nano)
	}
	expAt, hasExp, err := lfs.ResolveActionExpiry("mint-action", m.Href, now, m.ExpiresIn, rawExp)
	if err != nil {
		return WireAction{}, err
	}
	return WireAction{
		Href:         m.Href,
		header:       hdrs,
		ExpiresIn:    m.ExpiresIn,
		RawExpiresAt: rawExp,
		ExpiresAt:    expAt,
		HasExpiry:    hasExp,
	}, nil
}

func (s *Server) checkActionValidation(ctx context.Context, r *http.Request, id RequestIdentity, op lfs.TransferOperation, pair lfs.PayloadPair) error {
	if s.opts.ActionValidator == nil {
		return nil
	}
	if fn, ok := s.opts.ActionValidator.(ActionValidatorFunc); ok && fn == nil {
		return wrapHTTPServerError(&lfs.RequestDeniedError{Reason: "nil ActionValidatorFunc"}, "validate-http-action", "ActionValidator", r.URL.Path)
	}
	err := s.opts.ActionValidator.ValidateAction(ctx, NewActionValidateRequest(
		id.Repo,
		id.Principal,
		op,
		pair,
		r.Method,
		r.URL.Path,
		r.URL.RawQuery,
		r.Header,
		s.now(),
	))
	return wrapHTTPServerError(err, "validate-http-action", "ActionValidator", r.URL.Path)
}

func (s *Server) serveDownload(w http.ResponseWriter, r *http.Request, id RequestIdentity, pair lfs.PayloadPair) {
	ctx := r.Context()
	if err := pair.ValidateForStorage("serve-download"); err != nil {
		writeJSONError(w, http.StatusUnprocessableEntity, "Invalid oid or size")
		return
	}
	// Authorization and action validation BEFORE existence-dependent lookup;
	// denials return identical 404!
	if aErr := runServerAuthorizer(ctx, s.opts.Authorizer, lfs.ServerAuthRequest{
		Repo:      id.Repo,
		Principal: id.Principal,
		Operation: lfs.TransferDownload,
		Pair:      pair,
	}); aErr != nil {
		if lfs.IsRequestDenied(aErr) {
			writeJSONError(w, http.StatusNotFound, "Object does not exist")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if vErr := s.checkActionValidation(ctx, r, id, lfs.TransferDownload, pair); vErr != nil {
		if lfs.IsRequestDenied(vErr) {
			writeJSONError(w, http.StatusNotFound, "Object does not exist")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	avail, avErr := s.opts.Payloads.HasAvailability(ctx, id.Repo, pair)
	if avErr != nil {
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if !avail {
		writeJSONError(w, http.StatusNotFound, "Object does not exist")
		return
	}
	if err := lfs.CheckKnownSizeAdmission("serve-download", pair.Size, s.opts.Bounds.PayloadBounds); err != nil {
		if errors.Is(err, lfs.ErrLimitExceeded) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "Payload exceeds size limit")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	held, hErr := s.opts.Payloads.HasPayload(ctx, pair)
	if hErr != nil {
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if !held {
		writeJSONError(w, http.StatusNotFound, "Object does not exist")
		return
	}

	if s.opts.VerifyBeforeDownload {
		verifyRC, oErr := s.opts.Payloads.OpenPayload(ctx, pair, s.opts.Bounds.PayloadBounds)
		if oErr != nil {
			if errors.Is(oErr, lfs.ErrPayloadMissing) || errors.Is(oErr, lfs.ErrPayloadUnavailable) {
				writeJSONError(w, http.StatusNotFound, "Object does not exist")
				return
			}
			writeJSONError(w, http.StatusInternalServerError, "Internal server error")
			return
		}
		_, verifyErr := io.Copy(io.Discard, verifyRC)
		_ = verifyRC.Close()
		if verifyErr != nil {
			writeJSONError(w, http.StatusInternalServerError, "Internal server error")
			return
		}
	}

	if r.Method == http.MethodHead {
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Type", MediaTypeOctetStream)
		w.Header().Set("Content-Length", strconv.FormatInt(pair.Size, 10))
		w.WriteHeader(http.StatusOK)
		return
	}

	rangeHdr := strings.TrimSpace(r.Header.Get("Range"))
	var start, length int64
	isRange := false
	if rangeHdr != "" {
		var end int64
		var rOK bool
		start, end, rOK = parseSingleByteRange(rangeHdr, pair.Size)
		if !rOK {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", pair.Size))
			writeJSONError(w, http.StatusRequestedRangeNotSatisfiable, "Requested range not satisfiable")
			return
		}
		length = end - start + 1
		isRange = true
	} else {
		length = pair.Size
	}

	var streamRC io.ReadCloser
	var streamReader io.Reader
	if isRange {
		if rr, ok := lfs.UnwrapPayloadAs[lfs.RangePayloadReader](s.opts.Payloads); ok {
			rrc, rErr := rr.OpenPayloadRange(ctx, pair, start, length, s.opts.Bounds.PayloadBounds)
			if rErr != nil {
				if errors.Is(rErr, lfs.ErrPayloadMissing) || errors.Is(rErr, lfs.ErrPayloadUnavailable) {
					writeJSONError(w, http.StatusNotFound, "Object does not exist")
					return
				}
				writeJSONError(w, http.StatusInternalServerError, "Internal server error")
				return
			}
			streamRC = rrc
			streamReader = rrc
		} else {
			orc, sErr := s.opts.Payloads.OpenPayload(ctx, pair, s.opts.Bounds.PayloadBounds)
			if sErr != nil {
				if errors.Is(sErr, lfs.ErrPayloadMissing) || errors.Is(sErr, lfs.ErrPayloadUnavailable) {
					writeJSONError(w, http.StatusNotFound, "Object does not exist")
					return
				}
				writeJSONError(w, http.StatusInternalServerError, "Internal server error")
				return
			}
			if start > 0 {
				if seeker, ok := orc.(io.Seeker); ok {
					if _, seekErr := seeker.Seek(start, io.SeekStart); seekErr != nil {
						_ = orc.Close()
						writeJSONError(w, http.StatusInternalServerError, "Internal server error")
						return
					}
				} else if _, skipErr := io.CopyN(io.Discard, orc, start); skipErr != nil {
					_ = orc.Close()
					writeJSONError(w, http.StatusInternalServerError, "Internal server error")
					return
				}
			}
			brc, bErr := lfs.NewBoundedRangeReader(ctx, "serve-download-range", pair, start, length, s.opts.Bounds.PayloadBounds, orc)
			if bErr != nil {
				writeJSONError(w, http.StatusInternalServerError, "Internal server error")
				return
			}
			streamRC = brc
			streamReader = brc
		}
	} else {
		orc, sErr := s.opts.Payloads.OpenPayload(ctx, pair, s.opts.Bounds.PayloadBounds)
		if sErr != nil {
			if errors.Is(sErr, lfs.ErrPayloadMissing) || errors.Is(sErr, lfs.ErrPayloadUnavailable) {
				writeJSONError(w, http.StatusNotFound, "Object does not exist")
				return
			}
			writeJSONError(w, http.StatusInternalServerError, "Internal server error")
			return
		}
		streamRC = orc
		streamReader = orc
	}
	defer func() { _ = streamRC.Close() }()

	headersWritten := false
	commitHeaders := func() {
		if headersWritten {
			return
		}
		headersWritten = true
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Type", MediaTypeOctetStream)
		if isRange {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start+length-1, pair.Size))
			w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.Header().Set("Content-Length", strconv.FormatInt(pair.Size, 10))
			w.WriteHeader(http.StatusOK)
		}
	}

	hold := make([]byte, 0, downloadHoldbackBytes)
	scratch := make([]byte, downloadHoldbackBytes)
	for {
		n, rErr := streamReader.Read(scratch)
		if rErr != nil && !errors.Is(rErr, io.EOF) {
			if !headersWritten {
				if errors.Is(rErr, lfs.ErrPayloadMissing) || errors.Is(rErr, lfs.ErrPayloadUnavailable) {
					writeJSONError(w, http.StatusNotFound, "Object does not exist")
					return
				}
				writeJSONError(w, http.StatusInternalServerError, "Internal server error")
				return
			}
			panic(http.ErrAbortHandler)
		}
		if n > 0 {
			chunk := scratch[:n]
			totalBuf := len(hold) + len(chunk)
			if totalBuf <= downloadHoldbackBytes {
				hold = append(hold, chunk...)
			} else {
				commitHeaders()
				toFlush := totalBuf - downloadHoldbackBytes
				if toFlush <= len(hold) {
					if _, wErr := w.Write(hold[:toFlush]); wErr != nil {
						return
					}
					copy(hold, hold[toFlush:])
					hold = hold[:len(hold)-toFlush]
					hold = append(hold, chunk...)
				} else {
					if len(hold) > 0 {
						if _, wErr := w.Write(hold); wErr != nil {
							return
						}
					}
					extra := toFlush - len(hold)
					if _, wErr := w.Write(chunk[:extra]); wErr != nil {
						return
					}
					hold = append(hold[:0], chunk[extra:]...)
				}
			}
		}
		if errors.Is(rErr, io.EOF) {
			commitHeaders()
			if len(hold) > 0 {
				_, _ = w.Write(hold)
			}
			return
		}
	}
}

func parseSingleByteRange(hdr string, size int64) (start, end int64, ok bool) {
	rest, hasPrefix := strings.CutPrefix(hdr, "bytes=")
	if !hasPrefix || strings.Contains(rest, ",") {
		return 0, 0, false
	}
	sPart, ePart, hasDash := strings.Cut(rest, "-")
	if !hasDash {
		return 0, 0, false
	}
	if sPart == "" {
		if ePart == "" || size <= 0 {
			return 0, 0, false
		}
		sufLen, err := strconv.ParseInt(ePart, 10, 64)
		if err != nil || sufLen <= 0 {
			return 0, 0, false
		}
		if sufLen >= size {
			return 0, size - 1, true
		}
		return size - sufLen, size - 1, true
	}
	sVal, sErr := strconv.ParseInt(sPart, 10, 64)
	if sErr != nil || sVal < 0 || sVal >= size {
		return 0, 0, false
	}
	eVal := size - 1
	if ePart != "" {
		parsedEnd, eErr := strconv.ParseInt(ePart, 10, 64)
		if eErr != nil || parsedEnd < sVal {
			return 0, 0, false
		}
		if parsedEnd < eVal {
			eVal = parsedEnd
		}
	}
	return sVal, eVal, true
}

func (s *Server) serveBasicUpload(w http.ResponseWriter, r *http.Request, id RequestIdentity, pair lfs.PayloadPair) {
	ctx := r.Context()
	// Accept ANY Content-Type or its absence for basic upload!
	if err := pair.ValidateForStorage("serve-upload"); err != nil {
		writeJSONError(w, http.StatusUnprocessableEntity, "Invalid oid or size")
		return
	}
	if err := lfs.CheckKnownSizeAdmission("serve-upload", pair.Size, s.opts.Bounds.PayloadBounds); err != nil {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "Payload exceeds size limit")
		return
	}

	// Upload authorization or action validation denial returns 403!
	if aErr := runServerAuthorizer(ctx, s.opts.Authorizer, lfs.ServerAuthRequest{
		Repo:      id.Repo,
		Principal: id.Principal,
		Operation: lfs.TransferUpload,
		Pair:      pair,
	}); aErr != nil {
		if lfs.IsRequestDenied(aErr) {
			writeJSONError(w, http.StatusForbidden, "Access denied")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if vErr := s.checkActionValidation(ctx, r, id, lfs.TransferUpload, pair); vErr != nil {
		if lfs.IsRequestDenied(vErr) {
			writeJSONError(w, http.StatusForbidden, "Access denied")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	body := wrapHTTPRequestBody(w, r.Body)
	putRes, upErr := s.opts.Payloads.UploadAvailablePayload(
		ctx,
		id.Repo,
		id.Principal,
		body,
		pair,
		s.opts.Bounds.PayloadBounds,
		s.now(),
	)
	if upErr != nil {
		if errors.Is(upErr, lfs.ErrPayloadCorrupt) {
			// Wrong uploaded size or hash returns 422!
			writeJSONError(w, http.StatusUnprocessableEntity, "Uploaded payload digest or size mismatch")
			return
		}
		if errors.Is(upErr, lfs.ErrLimitExceeded) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "Uploaded payload exceeds size limit")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	// Preserve committed upload in host callback BEFORE writing response!
	if s.opts.OnUpload != nil {
		s.opts.OnUpload(id.Repo, id.Principal, putRes)
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) serveTusHead(w http.ResponseWriter, r *http.Request, id RequestIdentity, pair lfs.PayloadPair) {
	ctx := r.Context()
	if err := pair.ValidateForStorage("serve-tus-head"); err != nil {
		writeJSONError(w, http.StatusUnprocessableEntity, "Invalid oid or size")
		return
	}
	if aErr := runServerAuthorizer(ctx, s.opts.Authorizer, lfs.ServerAuthRequest{
		Repo:      id.Repo,
		Principal: id.Principal,
		Operation: lfs.TransferUpload,
		Pair:      pair,
	}); aErr != nil {
		if lfs.IsRequestDenied(aErr) {
			writeJSONError(w, http.StatusForbidden, "Access denied")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if vErr := s.checkActionValidation(ctx, r, id, lfs.TransferUpload, pair); vErr != nil {
		if lfs.IsRequestDenied(vErr) {
			writeJSONError(w, http.StatusForbidden, "Access denied")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	avail, avErr := s.opts.Payloads.HasAvailability(ctx, id.Repo, pair)
	if avErr != nil {
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if avail {
		held, hErr := s.opts.Payloads.HasPayload(ctx, pair)
		if hErr != nil {
			writeJSONError(w, http.StatusInternalServerError, "Internal server error")
			return
		}
		if held {
			w.Header().Set("Tus-Resumable", TusProtocolVersion)
			w.Header().Set("Upload-Offset", strconv.FormatInt(pair.Size, 10))
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
			return
		}
	}

	off, oErr := s.opts.TusUploads.CurrentOffset(ctx, id.Repo, pair)
	if oErr != nil {
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	w.Header().Set("Tus-Resumable", TusProtocolVersion)
	w.Header().Set("Upload-Offset", strconv.FormatInt(off, 10))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
}

func (s *Server) serveTusPatch(w http.ResponseWriter, r *http.Request, id RequestIdentity, pair lfs.PayloadPair) {
	ctx := r.Context()
	if err := pair.ValidateForStorage("serve-tus-patch"); err != nil {
		writeJSONError(w, http.StatusUnprocessableEntity, "Invalid oid or size")
		return
	}
	if err := lfs.CheckKnownSizeAdmission("serve-tus-patch", pair.Size, s.opts.Bounds.PayloadBounds); err != nil {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "Payload exceeds size limit")
		return
	}
	if strings.TrimSpace(r.Header.Get("Tus-Resumable")) != TusProtocolVersion {
		w.Header().Set("Tus-Version", TusProtocolVersion)
		writeJSONError(w, http.StatusPreconditionFailed, "Unsupported Tus-Resumable version")
		return
	}
	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Content-Type")), MediaTypeTusOffsetStream) {
		writeJSONError(w, http.StatusUnsupportedMediaType, "Invalid tus Content-Type")
		return
	}
	reqOff, offErr := ParseTusUploadOffset("serve-tus-patch", r.URL.Path, r.Header)
	if offErr != nil || reqOff > pair.Size {
		writeJSONError(w, http.StatusUnprocessableEntity, "Invalid Upload-Offset header")
		return
	}

	if aErr := runServerAuthorizer(ctx, s.opts.Authorizer, lfs.ServerAuthRequest{
		Repo:      id.Repo,
		Principal: id.Principal,
		Operation: lfs.TransferUpload,
		Pair:      pair,
	}); aErr != nil {
		if lfs.IsRequestDenied(aErr) {
			writeJSONError(w, http.StatusForbidden, "Access denied")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if vErr := s.checkActionValidation(ctx, r, id, lfs.TransferUpload, pair); vErr != nil {
		if lfs.IsRequestDenied(vErr) {
			writeJSONError(w, http.StatusForbidden, "Access denied")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	body := wrapHTTPRequestBody(w, r.Body)
	newOff, published, conflict, pErr := s.opts.TusUploads.AppendAndMaybePublish(
		ctx,
		id.Repo,
		id.Principal,
		pair,
		reqOff,
		body,
		s.opts.Bounds.PayloadBounds,
		s.opts.Payloads,
		s.now(),
	)
	if conflict {
		w.Header().Set("Tus-Resumable", TusProtocolVersion)
		w.Header().Set("Upload-Offset", strconv.FormatInt(newOff, 10))
		writeJSONError(w, http.StatusConflict, "Upload-Offset mismatch")
		return
	}
	if pErr != nil {
		if errors.Is(pErr, lfs.ErrPayloadCorrupt) {
			writeJSONError(w, http.StatusUnprocessableEntity, "Uploaded payload digest or size mismatch")
			return
		}
		if errors.Is(pErr, lfs.ErrLimitExceeded) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "Payload exceeds size limit")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	if published != nil && s.opts.OnUpload != nil {
		s.opts.OnUpload(id.Repo, id.Principal, *published)
	}

	w.Header().Set("Tus-Resumable", TusProtocolVersion)
	w.Header().Set("Upload-Offset", strconv.FormatInt(newOff, 10))
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) serveVerify(w http.ResponseWriter, r *http.Request, id RequestIdentity) {
	ctx := r.Context()
	raw, rErr := readServerJSONBody(ctx, w, r.Body, "serve-verify", s.opts.Bounds.MaxJSONBytes, s.opts.Bounds.PayloadBounds.IdleTimeout)
	if rErr != nil {
		if errors.Is(rErr, lfs.ErrLimitExceeded) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "Verify request exceeds MaxJSONBytes")
			return
		}
		writeJSONError(w, http.StatusUnprocessableEntity, "Failed reading verify request")
		return
	}
	pair, dErr := DecodeVerifyPayload(raw)
	if dErr != nil {
		writeJSONError(w, http.StatusUnprocessableEntity, "Malformed verify JSON body")
		return
	}

	// Verify denial, missing, and unavailable payloads all return identical 404
	// `Object does not exist`!
	if aErr := runServerAuthorizer(ctx, s.opts.Authorizer, lfs.ServerAuthRequest{
		Repo:      id.Repo,
		Principal: id.Principal,
		Operation: lfs.TransferVerify,
		Pair:      pair,
	}); aErr != nil {
		if lfs.IsRequestDenied(aErr) {
			writeJSONError(w, http.StatusNotFound, "Object does not exist")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if vErr := s.checkActionValidation(ctx, r, id, lfs.TransferVerify, pair); vErr != nil {
		if lfs.IsRequestDenied(vErr) {
			writeJSONError(w, http.StatusNotFound, "Object does not exist")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	avail, avErr := s.opts.Payloads.HasAvailability(ctx, id.Repo, pair)
	if avErr != nil {
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if !avail {
		writeJSONError(w, http.StatusNotFound, "Object does not exist")
		return
	}
	held, hErr := s.opts.Payloads.HasPayload(ctx, pair)
	if hErr != nil {
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if !held {
		writeJSONError(w, http.StatusNotFound, "Object does not exist")
		return
	}
	w.WriteHeader(http.StatusOK)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	body := EncodeAPIErrorBody(APIErrorBody{Message: msg})
	w.Header().Set("Content-Type", MediaTypeLFSJSON)
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func writeBatchJSON(w http.ResponseWriter, resp BatchResponse) {
	body, err := EncodeBatchResponse(resp)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	w.Header().Set("Content-Type", MediaTypeLFSJSON)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

type httpBodyDeadlineReader struct {
	r  io.Reader
	rc *http.ResponseController
}

func (b *httpBodyDeadlineReader) Read(p []byte) (int, error) {
	return b.r.Read(p)
}

func (b *httpBodyDeadlineReader) SetReadDeadline(t time.Time) error {
	if b.rc == nil {
		return http.ErrNotSupported
	}
	return b.rc.SetReadDeadline(t)
}

type httpPipeBodyDeadlineReader struct {
	httpBodyDeadlineReader
	pr *io.PipeReader
}

func (b *httpPipeBodyDeadlineReader) Close() error {
	return b.pr.Close()
}

// wrapHTTPRequestBody attaches http.ResponseController read deadlines to body.
// When ResponseController.SetReadDeadline is unsupported (such as httptest
// recorders), io.Closer is exposed only for *io.PipeReader (whose Close safely
// unblocks a concurrent Read); net/http's internal request body holds its own
// mutex across Read and Close, so concurrent Close would deadlock IdleTimeout.
func wrapHTTPRequestBody(w http.ResponseWriter, body io.ReadCloser) io.Reader {
	if body == nil {
		return bytes.NewReader(nil)
	}
	base := httpBodyDeadlineReader{
		r:  body,
		rc: http.NewResponseController(w),
	}
	if pr, ok := body.(*io.PipeReader); ok {
		return &httpPipeBodyDeadlineReader{
			httpBodyDeadlineReader: base,
			pr:                     pr,
		}
	}
	return &base
}
