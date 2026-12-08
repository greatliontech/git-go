package static

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// FTPCarrierOptions configures [NewFTPCarrier] using plain scalar fields paired
// with [DefaultFTPCarrierOptions].
type FTPCarrierOptions struct {
	Capabilities              PathCapabilities
	Dialer                    FTPDialer
	TLSConfig                 *tls.Config
	TLSPeerVerifier           credential.TLSPeerVerifier
	TryExplicitTLS            bool
	DisableEPSV               bool
	AllowCleartextCredentials bool
	FollowRedirects           transport.RedirectMode
	MaxControlLineBytes       int
	MaxReplyLines             int
	Clock                     object.Clock
}

// DefaultFTPCarrierOptions returns standard [FTPCarrierOptions].
func DefaultFTPCarrierOptions() FTPCarrierOptions {
	var d net.Dialer
	return FTPCarrierOptions{
		Capabilities:        DefaultPathCapabilities(),
		Dialer:              &d,
		FollowRedirects:     transport.RedirectInitial,
		MaxControlLineBytes: 8192,
		MaxReplyLines:       256,
	}
}

// NewHTTPFallbackHandler returns a [transport.HTTPStaticFallbackHandler] that
// attaches a static HTTP/WebDAV [transport.StaticTransferHandler] onto
// [*transport.StaticFallbackError] when smart HTTP discovery falls back to
// static mode or static mode is forced.
func NewHTTPFallbackHandler() transport.HTTPStaticFallbackHandler {
	return transport.HTTPStaticFallbackHandlerFunc(func(_ context.Context, sel transport.HTTPStaticSelection) (transport.Conversation, error) {
		return nil, &transport.StaticFallbackError{
			Selection: sel,
			Handler:   &httpStaticTransferHandler{sel: sel},
		}
	})
}

// NewFTPCarrier constructs a [transport.Carrier] for `ftp://` and `ftps://`
// addresses that selects the static file-transfer view for `git-upload-pack`
// and fails `git-receive-pack` pushes as [*transport.CarrierFailureError]
// without opening FTP connections or sending DAV/FTP write commands.
func NewFTPCarrier(opts FTPCarrierOptions) transport.Carrier {
	return transport.CarrierFunc(func(ctx context.Context, req transport.ServiceRequest) (transport.Conversation, error) {
		if ctx == nil {
			panic("static: nil context.Context in FTPCarrier.Open is misuse")
		}
		scheme := cmp.Or(strings.ToLower(req.Address.Scheme()), "ftp")
		if err := preflightFTPRequest(req, scheme); err != nil {
			return nil, err
		}
		if !isSchemeEnabled(req.SchemePolicy, scheme, req.UserInitiated && req.Origin.Kind == "") {
			return nil, transport.NewCarrierFailureError(
				scheme,
				transport.ConversationUnknown,
				"scheme-policy",
				req.Address.Raw(),
				fmt.Sprintf("scheme %q is disabled by SchemePolicy", scheme),
				nil,
			)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if req.Origin.Kind != "" || req.URLPolicy != nil {
			if err := urlpolicy.Check(ctx, req.URLPolicy, urlpolicy.URLCheckRequest{
				Target: req.Address.Raw(),
				Origin: req.Origin,
			}); err != nil {
				return nil, err
			}
		}
		if req.Service == transport.ServiceReceivePack {
			fErr := RefuseFTPPush(req.Address.Raw())
			return nil, transport.NewCarrierFailureError(scheme, transport.ConversationUnknown, "push", req.Address.Raw(), fErr.Error(), fErr)
		}
		baseURL := formatInternalBaseURL(req.Address)
		return nil, &transport.StaticFallbackError{
			Selection: transport.HTTPStaticSelection{
				BaseURL:         baseURL,
				ResolvedAddress: req.Address,
				Service:         req.Service,
				Request:         req,
				FollowRedirects: opts.FollowRedirects,
				Bounds:          req.Bounds,
			},
			Handler: &ftpStaticTransferHandler{
				baseURL: baseURL,
				opts:    opts,
				req:     req,
			},
		}
	})
}

func preflightFTPRequest(req transport.ServiceRequest, carrierName string) error {
	rawDest := req.Address.Raw()
	if err := transport.ValidateCarrierBounds(req.Bounds, carrierName, "open", rawDest); err != nil {
		return err
	}
	if req.Address.IsZero() {
		return transport.NewCarrierFailureError(carrierName, transport.ConversationUnknown, "address", "", "missing parsed ServiceRequest.Address", nil)
	}
	if len(rawDest) > req.Bounds.MaxAddressBytes {
		cerr := transport.NewCarrierFailureError(carrierName, transport.ConversationUnknown, "address", rawDest, "address length exceeds MaxAddressBytes", nil)
		cerr.Bound = transport.CarrierLimitAddressBytes
		cerr.Limit = int64(req.Bounds.MaxAddressBytes)
		cerr.Observed = int64(len(rawDest))
		return cerr
	}
	if !req.Service.Valid() {
		return transport.NewCarrierFailureError(carrierName, transport.ConversationUnknown, "open", rawDest, fmt.Sprintf("unsupported service %q", req.Service), nil)
	}
	if !req.OfferedVersion.Valid() {
		return transport.NewCarrierFailureError(carrierName, transport.ConversationUnknown, "open", rawDest, fmt.Sprintf("invalid offered protocol version %s", req.OfferedVersion), nil)
	}
	if !req.AddressFamily.Valid() {
		return transport.NewCarrierFailureError(carrierName, transport.ConversationUnknown, "open", rawDest, fmt.Sprintf("invalid address family %v", req.AddressFamily), nil)
	}
	return nil
}

func isSchemeEnabled(sp transport.SchemePolicy, scheme string, userInitiated bool) bool {
	if sp == nil {
		return false
	}
	if fn, ok := sp.(transport.SchemePolicyFunc); ok && fn == nil {
		return false
	}
	return sp.AllowScheme(transport.SchemeCheckRequest{
		Scheme:        strings.ToLower(scheme),
		UserInitiated: userInitiated,
	})
}

func formatInternalBaseURL(addr transport.Address) string {
	return transport.FormatHTTPInternalBaseURL(addr)
}

func attachUserinfoToWireURL(wireURL, user, pass string, hasPass bool) string {
	return transport.AttachUserinfoToWireURL(wireURL, user, pass, hasPass)
}

func extractExplicitURLScheme(raw string) string {
	if idx := strings.Index(raw, "://"); idx > 0 {
		return strings.ToLower(raw[:idx])
	}
	return ""
}

func matchesAnyRefPrefix(name string, prefixes []string) bool {
	if len(prefixes) == 0 {
		return true
	}
	for _, p := range prefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func toStaticAllowedSchemes(sp transport.SchemePolicy) AllowedSchemes {
	if sp == nil {
		return AllowedSchemes{}
	}
	if fn, ok := sp.(transport.SchemePolicyFunc); ok && fn == nil {
		return AllowedSchemes{}
	}
	perm := func(sc string) SchemePermission {
		return SchemePermission{
			AllowDirect:   isSchemeEnabled(sp, sc, true),
			AllowIndirect: isSchemeEnabled(sp, sc, false),
		}
	}
	return AllowedSchemes{
		HTTP:  perm("http"),
		HTTPS: perm("https"),
		FTP:   perm("ftp"),
		FTPS:  perm("ftps"),
	}
}

func toBounds(cb transport.CarrierBounds) Bounds {
	sb := DefaultBounds()
	sb.MaxRedirects = cb.MaxRedirects
	sb.MaxCompressedBytes = cb.MaxResponseBytes
	sb.MaxDecodedBytes = cb.MaxDecompressedBytes
	sb.MaxFileBytes = min(sb.MaxFileBytes, cb.MaxDecompressedBytes)
	sb.IdleTimeout = cb.IdleTimeout
	return sb
}

type httpStaticTransferHandler struct {
	sel transport.HTTPStaticSelection
}

func (h *httpStaticTransferHandler) build(expectedFmt object.Format) (PathReader, *WebDAVTree, OpenOptions, Bounds, error) {
	sel := h.sel
	sb := toBounds(sel.Bounds)
	if sel.Settings.MaxConcurrentRequests > 0 {
		sb.MaxConcurrent = sel.Settings.MaxConcurrentRequests
	}
	b, bErr := NewBudgetTracker(sb.MaxConcurrent)
	if bErr != nil {
		return nil, nil, OpenOptions{}, Bounds{}, bErr
	}

	credSrcs := slices.Clone(sel.Request.Credentials)
	extraHdrs := make(http.Header)
	for _, rawHdr := range sel.Settings.ExtraHeaders {
		if k, v, ok := strings.Cut(rawHdr, ":"); ok {
			extraHdrs.Add(strings.TrimSpace(k), strings.TrimSpace(v))
		}
	}

	allowed := toStaticAllowedSchemes(sel.Request.SchemePolicy)
	redir := sel.FollowRedirects

	rawBase := sel.BaseURL
	if !sel.ResolvedAddress.IsZero() && sel.ResolvedAddress.HasUser() {
		rawBase = attachUserinfoToWireURL(rawBase, sel.ResolvedAddress.User(), sel.ResolvedAddress.Password(), sel.ResolvedAddress.HasPassword())
	}

	effOrigin := sel.Request.Origin
	initialWireBase := strings.TrimRight(urlpolicy.RedactURL(formatInternalBaseURL(sel.Request.Address)), "/")
	if sel.DiscoveryRedirected || (initialWireBase != "" && strings.TrimRight(urlpolicy.RedactURL(sel.BaseURL), "/") != initialWireBase) {
		effOrigin = urlpolicy.Origin{
			Kind: urlpolicy.OriginRedirect,
			Base: cmp.Or(initialWireBase, urlpolicy.RedactURL(sel.BaseURL)),
		}
	}

	htOpts := DefaultHTTPPathTreeOptions()
	htOpts.BaseURL = rawBase
	htOpts.Origin = effOrigin
	htOpts.Capabilities = DefaultWebDAVCapabilities()
	htOpts.Doer = NewHTTPClientDoer(sel.Client)
	htOpts.URLPolicy = sel.Request.URLPolicy
	htOpts.AllowedSchemes = allowed
	htOpts.RedirectMode = redir
	htOpts.Credentials = credSrcs
	htOpts.AllowCleartextCredentials = sel.Settings.AllowCleartextCreds
	htOpts.UseHTTPPath = sel.Settings.UseHTTPPath
	htOpts.UserAgent = cmp.Or(sel.Settings.UserAgent, transport.DefaultHTTPUserAgent)
	htOpts.ExtraHeaders = extraHdrs
	htOpts.Bounds = sb
	htOpts.Budget = b
	htOpts.MaxRetries = sel.Settings.MaxRetries
	htOpts.RetryAfter = sel.Settings.RetryAfter
	htOpts.MaxRetryDelay = sel.Settings.MaxRetryTime
	htOpts.Clock = sel.Settings.Clock

	davTree, dErr := NewWebDAVTree(WebDAVTreeOptions{HTTP: htOpts})
	if dErr != nil {
		return nil, nil, OpenOptions{}, Bounds{}, mapStaticError(dErr, sel.Service, "open")
	}

	var extractedTLS *tls.Config
	if sel.Client != nil {
		if tr, ok := sel.Client.Transport.(*http.Transport); ok && tr != nil && tr.TLSClientConfig != nil {
			extractedTLS = tr.TLSClientConfig.Clone()
		}
	}

	oOpts := DefaultOpenOptions()
	oOpts.Format = expectedFmt
	oOpts.BaseURL = davTree.BaseURL()
	oOpts.RedirectMode = redir
	oOpts.AllowedSchemes = allowed
	oOpts.URLPolicy = sel.Request.URLPolicy
	if sel.HasDiscoveryInfoRefs {
		infoCopy := slices.Clone(sel.DiscoveryInfoRefs)
		if infoCopy == nil {
			infoCopy = []byte{}
		}
		oOpts.DiscoveryInfoRefs = infoCopy
	}
	oOpts.AlternateOpener = AlternateOpenerFunc(func(_ context.Context, altBase string, origin urlpolicy.Origin) (PathReader, error) {
		altScheme := extractExplicitURLScheme(altBase)
		if altScheme == "ftp" || altScheme == "ftps" {
			fo := DefaultFTPPathTreeOptions()
			fo.BaseURL = altBase
			fo.Origin = origin
			fo.Network = sel.Request.AddressFamily.TCPNetwork()
			if extractedTLS != nil {
				fo.TLSConfig = extractedTLS.Clone()
			}
			fo.AllowedSchemes = allowed
			fo.URLPolicy = sel.Request.URLPolicy
			fo.Credentials = slices.Clone(credSrcs)
			fo.AllowCleartextCredentials = sel.Settings.AllowCleartextCreds
			fo.Bounds = sb
			fo.Budget = b
			fo.Clock = sel.Settings.Clock
			return NewFTPPathTree(fo)
		}
		ao := htOpts
		ao.BaseURL = altBase
		ao.Origin = origin
		ao.InitialCache = nil
		ao.Credentials = slices.Clone(credSrcs)
		return NewHTTPPathTree(ao)
	})
	return davTree, davTree, oOpts, sb, nil
}

func (h *httpStaticTransferHandler) ListRefsStatic(
	ctx context.Context,
	svc transport.Service,
	expectedFormat object.Format,
	opts transport.ListRefsOptions,
) (transport.ListResult, error) {
	tree, _, openOpts, _, bErr := h.build(expectedFormat)
	if bErr != nil {
		return transport.ListResult{Recognition: transport.RecognitionUnknown, Mode: transport.TransferModeStatic, Service: svc}, bErr
	}
	return executeStaticListRefs(ctx, tree, openOpts, svc, opts)
}

func (h *httpStaticTransferHandler) FetchStatic(
	ctx context.Context,
	req transport.StaticFetchRequest,
) (transport.StaticFetchOutcome, error) {
	tree, _, openOpts, sb, bErr := h.build(req.Format)
	if bErr != nil {
		return transport.StaticFetchOutcome{}, bErr
	}
	return executeStaticFetch(ctx, tree, openOpts, sb, req)
}

func (h *httpStaticTransferHandler) PushStatic(
	ctx context.Context,
	expectedFormat object.Format,
	pushOpts transport.PushOptions,
) (transport.PushResult, error) {
	_, davTree, openOpts, _, bErr := h.build(expectedFormat)
	baseRes := transport.PushResult{
		Mode:       transport.TransferModeStatic,
		HasVersion: false,
		Format:     expectedFormat,
	}
	if bErr != nil {
		return baseRes, bErr
	}

	spOpts := DefaultPushOptions()
	spOpts.Tree = davTree
	spOpts.Format = expectedFormat
	spOpts.LocalObjects = pushOpts.Objects
	spOpts.RequireFastForward = false
	spOpts.ForceWithLease = pushOpts.WebDAV.ForceWithLease
	spOpts.DryRun = pushOpts.DryRun
	spOpts.CheckAllObjects = pushOpts.WebDAV.CheckAllObjects
	spOpts.Atomic = pushOpts.Atomic
	spOpts.PushOptions = slices.Clone(pushOpts.PushOptions)
	spOpts.SignCert = pushOpts.Cert.Mode == transport.PushSignRequired
	spOpts.LockOwner = pushOpts.WebDAV.LockOwner
	spOpts.LockOwnerIsEmail = pushOpts.WebDAV.LockOwnerIsEmail
	spOpts.LockTimeout = pushOpts.WebDAV.LockTimeout
	spOpts.LockRefreshThreshold = pushOpts.WebDAV.LockRefreshThreshold
	spOpts.DecodeBounds = openOpts.Bounds

	for _, cmd := range pushOpts.Commands {
		spec := PushSpec{
			SourceID:  cmd.NewID,
			RemoteRef: cmd.Ref.String(),
			Delete:    cmd.Delete,
		}
		switch cmd.ExpectKind {
		case transport.PushExpectAbsent:
			if nullID, err := expectedFormat.NullID(); err == nil {
				spec.Expect = opt.Of(nullID)
			} else {
				spec.Expect = opt.Of(object.ID{})
			}
		case transport.PushExpectID:
			spec.Expect = opt.Of(cmd.ExpectedID)
		}
		spOpts.Specs = append(spOpts.Specs, spec)
	}

	spRes, spErr := PushWebDAV(ctx, spOpts)
	baseRes.Format = spRes.Format
	baseRes.PackObjectsSent = len(spRes.SentObjectIDs)
	// Leave UnpackStatus == "" (no invented unpack statuses for DAV updates)!
	for idx, o := range spRes.Outcomes {
		var origCmd transport.ClientPushCommand
		if idx < len(pushOpts.Commands) {
			origCmd = pushOpts.Commands[idx]
		} else {
			origCmd = transport.ClientPushCommand{Ref: o.RemoteRef, NewID: o.NewID, Delete: o.Delete}
		}
		var state transport.CommandExecutionState
		unchanged := false
		switch o.Status {
		case PushRefApplied, PushRefDryRun:
			state = transport.CommandStateAppliedOrdinary
		case PushRefUpToDate:
			state = transport.CommandStateAppliedOrdinary
			unchanged = true
		case PushRefRejected:
			state = transport.CommandStateRejectedBuiltIn
		case PushRefUnknown:
			state = transport.CommandStateOutcomeUnknown
		default:
			state = transport.CommandStateNotApplied
		}
		baseRes.Commands = append(baseRes.Commands, transport.PushCommandResult{
			Command:        origCmd,
			EffectiveOldID: o.OldID,
			Unchanged:      unchanged,
			Sent:           o.Status == PushRefApplied,
			State:          state,
			Reason:         o.Reason,
		})
	}
	if spErr != nil {
		return baseRes, mapStaticError(spErr, transport.ServiceReceivePack, "push")
	}
	return baseRes, nil
}

func (h *httpStaticTransferHandler) Close() error { return nil }

type ftpStaticTransferHandler struct {
	baseURL string
	opts    FTPCarrierOptions
	req     transport.ServiceRequest

	mu                sync.Mutex
	spawnedTransports []*http.Transport
}

func (h *ftpStaticTransferHandler) build(expectedFmt object.Format) (PathReader, OpenOptions, Bounds, error) {
	sb := toBounds(h.req.Bounds)
	b, bErr := NewBudgetTracker(sb.MaxConcurrent)
	if bErr != nil {
		return nil, OpenOptions{}, Bounds{}, bErr
	}
	credSrcs := slices.Clone(h.req.Credentials)
	allowed := toStaticAllowedSchemes(h.req.SchemePolicy)
	redir := h.opts.FollowRedirects
	tcpNet := h.req.AddressFamily.TCPNetwork()

	fOpts := DefaultFTPPathTreeOptions()
	fOpts.BaseURL = h.baseURL
	fOpts.Origin = h.req.Origin
	fOpts.Capabilities = h.opts.Capabilities
	fOpts.Dialer = h.opts.Dialer
	fOpts.Network = tcpNet
	fOpts.TLSConfig = h.opts.TLSConfig
	fOpts.TLSPeerVerifier = h.opts.TLSPeerVerifier
	fOpts.TryExplicitTLS = h.opts.TryExplicitTLS
	fOpts.DisableEPSV = h.opts.DisableEPSV
	fOpts.URLPolicy = h.req.URLPolicy
	fOpts.AllowedSchemes = allowed
	fOpts.Credentials = credSrcs
	fOpts.AllowCleartextCredentials = h.opts.AllowCleartextCredentials
	fOpts.Bounds = sb
	fOpts.Budget = b
	fOpts.MaxControlLineBytes = h.opts.MaxControlLineBytes
	fOpts.MaxReplyLines = h.opts.MaxReplyLines
	fOpts.Clock = h.opts.Clock

	ftpTree, fErr := NewFTPPathTree(fOpts)
	if fErr != nil {
		return nil, OpenOptions{}, Bounds{}, mapStaticError(fErr, h.req.Service, "open")
	}

	oOpts := DefaultOpenOptions()
	oOpts.Format = expectedFmt
	oOpts.BaseURL = ftpTree.BaseURL()
	oOpts.RedirectMode = redir
	oOpts.AllowedSchemes = allowed
	oOpts.URLPolicy = h.req.URLPolicy
	oOpts.AlternateOpener = AlternateOpenerFunc(func(_ context.Context, altBase string, origin urlpolicy.Origin) (PathReader, error) {
		altScheme := extractExplicitURLScheme(altBase)
		if altScheme == "http" || altScheme == "https" {
			altTr := &http.Transport{
				Proxy: nil,
				DialContext: func(dCtx context.Context, _, addr string) (net.Conn, error) {
					if h.opts.Dialer != nil {
						return h.opts.Dialer.DialContext(dCtx, tcpNet, addr)
					}
					var d net.Dialer
					return d.DialContext(dCtx, tcpNet, addr)
				},
			}
			if h.opts.TLSConfig != nil {
				altTr.TLSClientConfig = h.opts.TLSConfig.Clone()
			}
			h.mu.Lock()
			h.spawnedTransports = append(h.spawnedTransports, altTr)
			h.mu.Unlock()
			ho := DefaultHTTPPathTreeOptions()
			ho.BaseURL = altBase
			ho.Origin = origin
			ho.Doer = NewHTTPClientDoer(&http.Client{Transport: altTr})
			ho.AllowedSchemes = allowed
			ho.RedirectMode = redir
			ho.URLPolicy = h.req.URLPolicy
			ho.Credentials = slices.Clone(credSrcs)
			ho.AllowCleartextCredentials = h.opts.AllowCleartextCredentials
			ho.Bounds = sb
			ho.Budget = b
			ho.Clock = h.opts.Clock
			return NewHTTPPathTree(ho)
		}
		ao := fOpts
		ao.BaseURL = altBase
		ao.Origin = origin
		ao.Credentials = slices.Clone(credSrcs)
		return NewFTPPathTree(ao)
	})
	return ftpTree, oOpts, sb, nil
}

func (h *ftpStaticTransferHandler) ListRefsStatic(
	ctx context.Context,
	svc transport.Service,
	expectedFormat object.Format,
	opts transport.ListRefsOptions,
) (transport.ListResult, error) {
	tree, openOpts, _, bErr := h.build(expectedFormat)
	if bErr != nil {
		return transport.ListResult{Recognition: transport.RecognitionUnknown, Mode: transport.TransferModeStatic, Service: svc}, bErr
	}
	return executeStaticListRefs(ctx, tree, openOpts, svc, opts)
}

func (h *ftpStaticTransferHandler) FetchStatic(
	ctx context.Context,
	req transport.StaticFetchRequest,
) (transport.StaticFetchOutcome, error) {
	tree, openOpts, sb, bErr := h.build(req.Format)
	if bErr != nil {
		return transport.StaticFetchOutcome{}, bErr
	}
	return executeStaticFetch(ctx, tree, openOpts, sb, req)
}

func (h *ftpStaticTransferHandler) PushStatic(
	_ context.Context,
	expectedFormat object.Format,
	_ transport.PushOptions,
) (transport.PushResult, error) {
	scheme := cmp.Or(strings.ToLower(h.req.Address.Scheme()), "ftp")
	fErr := RefuseFTPPush(h.req.Address.Raw())
	return transport.PushResult{
		Mode:       transport.TransferModeStatic,
		HasVersion: false,
		Format:     expectedFormat,
	}, transport.NewCarrierFailureError(scheme, transport.ConversationUnknown, "push", h.req.Address.Raw(), fErr.Error(), fErr)
}

func (h *ftpStaticTransferHandler) Close() error {
	h.mu.Lock()
	list := slices.Clone(h.spawnedTransports)
	h.spawnedTransports = nil
	h.mu.Unlock()
	for _, tr := range list {
		tr.CloseIdleConnections()
	}
	return nil
}

func executeStaticListRefs(
	ctx context.Context,
	tree PathReader,
	openOpts OpenOptions,
	svc transport.Service,
	listOpts transport.ListRefsOptions,
) (transport.ListResult, error) {
	view, vErr := Open(ctx, tree, openOpts)
	if vErr != nil {
		return transport.ListResult{Recognition: transport.RecognitionUnknown, Mode: transport.TransferModeStatic, Service: svc}, mapStaticError(vErr, svc, "list-refs")
	}
	return buildListResultFromStaticView(view, svc, listOpts)
}

func executeStaticFetch(
	ctx context.Context,
	tree PathReader,
	openOpts OpenOptions,
	sb Bounds,
	req transport.StaticFetchRequest,
) (transport.StaticFetchOutcome, error) {
	view, vErr := Open(ctx, tree, openOpts)
	if vErr != nil {
		return transport.StaticFetchOutcome{}, mapStaticError(vErr, transport.ServiceUploadPack, "open")
	}
	effFmt := cmp.Or(req.Format, view.Format())
	listRes, _ := buildListResultFromStaticView(view, transport.ServiceUploadPack, transport.ListRefsOptions{Symrefs: true, Peel: true})
	out := transport.StaticFetchOutcome{
		Format:  effFmt,
		Listing: listRes,
	}
	if req.StageOpener == nil {
		return out, &transport.InvalidClientRequestError{
			Op:     "FetchStatic",
			Field:  "StageOpener",
			Reason: "nil StageOpener",
		}
	}
	overlay, oErr := req.StageOpener.OpenStage(effFmt)
	if oErr != nil {
		return out, oErr
	}

	fetchOpts := req.Options
	sfOpts := DefaultFetchOptions()
	sfOpts.View = view
	sfOpts.Format = effFmt
	sfOpts.Wants = slices.Clone(fetchOpts.WantIDs)
	sfOpts.WantRefs = slices.Clone(fetchOpts.WantRefs)
	sfOpts.Refetch = fetchOpts.Refetch
	if req.HasExplicitDepth || fetchOpts.Unshallow {
		sfOpts.Depth = max(1, fetchOpts.Depth.Deepen)
		sfOpts.DeepenSince = fetchOpts.Depth.DeepenSince.IsSet()
		sfOpts.DeepenNot = len(fetchOpts.Depth.DeepenNot) > 0
	}
	sfOpts.Shallow = slices.Clone(req.ObservedBoundary)
	sfOpts.FilterSpec = fetchOpts.FilterSpec
	sfOpts.ServerOptions = slices.Clone(fetchOpts.ServerOptions)
	sfOpts.Quarantine = overlay
	sfOpts.RetainQuarantine = true
	sfOpts.Bounds = sb
	if uint64(sfOpts.Bounds.MaxPackBytes) > fetchOpts.MaxPackBytes {
		sfOpts.Bounds.MaxPackBytes = int64(fetchOpts.MaxPackBytes)
	}
	if uint64(sfOpts.Bounds.MaxObjectBytes) > fetchOpts.MaxWholeObjectBytes {
		sfOpts.Bounds.MaxObjectBytes = int64(fetchOpts.MaxWholeObjectBytes)
	}

	sfRes, sfErr := Fetch(ctx, sfOpts)
	if sfErr != nil {
		return out, mapStaticError(sfErr, transport.ServiceUploadPack, "fetch")
	}

	var receipts []transport.PackReceiptRecord
	for _, pr := range sfRes.PackReceipts {
		receipts = append(receipts, transport.PackReceiptRecord{
			Checksum:      pr.PackChecksum,
			EntryCount:    pr.ObjectCount,
			BytesConsumed: pr.ConsumedBytes,
		})
	}
	out.ObtainedIDs = slices.Clone(sfRes.ObtainedIDs)
	out.HeldIDs = slices.Clone(sfRes.HeldIDs)
	out.Receipts = receipts
	return out, nil
}

func mapStaticError(err error, svc transport.Service, phase string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, object.ErrFormatMismatch) || errors.Is(err, urlpolicy.ErrURLRefused) {
		return err
	}
	var capErr *CapabilityMissingError
	if errors.As(err, &capErr) {
		return &transport.CapabilityMissingError{
			Service: svc,
			Phase:   phase,
			Feature: capErr.Feature,
			Reason:  capErr.Reason,
			Cause:   err,
		}
	}
	var expErr *ExpectationMismatchError
	if errors.As(err, &expErr) {
		return &transport.ExpectationMismatchError{
			Service: svc,
			Phase:   phase,
			Mismatches: []transport.ExpectationConflict{{
				Ref:             expErr.Ref,
				ExpectedPresent: !expErr.WantAbsent,
				ExpectedID:      expErr.ExpectedID,
				ObservedPresent: !expErr.WasAbsent,
				ObservedID:      expErr.ObservedID,
			}},
			Reason: expErr.Reason,
			Cause:  err,
		}
	}
	var incErr *FetchIncompleteError
	if errors.As(err, &incErr) {
		var missing []object.ID
		if incErr.ID.IsSet() {
			missing = []object.ID{incErr.ID}
		}
		return &transport.FetchIncompleteError{
			Phase:        phase,
			MissingWants: missing,
			Reason:       incErr.Error(),
			Cause:        err,
		}
	}
	var rejErr *PushRejectedError
	if errors.As(err, &rejErr) {
		var rejs []transport.PushCommandRejection
		for _, o := range rejErr.Outcomes {
			if o.Status == PushRefRejected {
				rejs = append(rejs, transport.PushCommandRejection{
					Command: transport.PushCommand{
						Old: o.OldID,
						New: o.NewID,
						Ref: o.RemoteRef,
					},
					ResolvedName: o.RemoteRef,
					HasResolved:  !o.RemoteRef.IsZero(),
					ClientReason: o.Reason,
					Cause:        o.Err,
				})
			}
		}
		return &transport.PushRejectedError{
			Phase:      phase,
			Rejections: rejs,
			Reason:     rejErr.Reason,
			Cause:      err,
		}
	}
	var carErr *CarrierFailureError
	if errors.As(err, &carErr) {
		out := transport.NewCarrierFailureError("static", transport.ConversationUnknown, cmp.Or(carErr.Phase, phase), carErr.Destination, carErr.Error(), err)
		if carErr.IsBoundExhausted() {
			out.Limit = carErr.Limit
			out.Observed = carErr.Observed
			switch carErr.Bound {
			case "IdleTimeout":
				out.Bound = transport.CarrierLimitIdle
				out.IdleBound = time.Duration(carErr.Limit)
			case "MaxRedirects":
				out.Bound = transport.CarrierLimitRedirects
			case "MaxRetries":
				out.Bound = transport.CarrierLimitRetries
			case "MaxRetryDelay":
				out.Bound = transport.CarrierLimitRetryWait
			case "MaxDecodedBytes", "MaxPackBytes", "MaxObjectBytes", "MaxFileBytes":
				out.Bound = transport.CarrierLimitDecompressedBytes
			default:
				out.Bound = transport.CarrierLimitResponseBytes
			}
		}
		if carErr.HasHTTPStatus {
			out.HTTPStatus = carErr.HTTPStatus
		}
		if carErr.HasRetryAfter {
			out.RetryAfter = carErr.RetryAfter
			out.HasRetryAfter = true
		}
		return out
	}
	return err
}

func buildListResultFromStaticView(view *View, svc transport.Service, listOpts transport.ListRefsOptions) (transport.ListResult, error) {
	if len(listOpts.ServerOptions) > 0 {
		return transport.ListResult{
			Recognition: transport.RecognitionPresent,
			Mode:        transport.TransferModeStatic,
			Service:     svc,
			Format:      view.Format(),
		}, &transport.CapabilityMissingError{
			Service: svc,
			Phase:   "list-refs",
			Feature: "server-option",
			Reason:  "static transport does not support server options",
		}
	}

	var refs []transport.ServedRef
	headVal, headResolved, hasHead, headUnborn := view.Head()
	if hasHead && matchesAnyRefPrefix("HEAD", listOpts.RefPrefixes) {
		if headUnborn {
			if listOpts.Unborn {
				sr := transport.ServedRef{
					Name:   reference.MustNewName("HEAD"),
					Unborn: true,
				}
				if listOpts.Symrefs && headVal.IsSymbolic() {
					sr.SymrefTarget = headVal.Target()
					sr.HasSymref = true
				}
				refs = append(refs, sr)
			}
		} else if headResolved.IsSet() {
			sr := transport.ServedRef{
				Name: reference.MustNewName("HEAD"),
				ID:   headResolved,
			}
			if listOpts.Symrefs && headVal.IsSymbolic() {
				sr.SymrefTarget = headVal.Target()
				sr.HasSymref = true
			}
			refs = append(refs, sr)
		}
	}

	for _, ar := range view.AdvertisedRefs() {
		if !matchesAnyRefPrefix(ar.Name.String(), listOpts.RefPrefixes) {
			continue
		}
		sr := transport.ServedRef{
			Name: ar.Name,
			ID:   ar.ID,
		}
		if listOpts.Peel && ar.HasPeeled {
			sr.PeeledID = ar.PeeledID
			sr.HasPeeled = true
			sr.PeeledCertified = true
		}
		refs = append(refs, sr)
	}

	return transport.ListResult{
		Recognition: transport.RecognitionPresent,
		Mode:        transport.TransferModeStatic,
		Service:     svc,
		HasVersion:  false,
		Format:      view.Format(),
		Refs:        refs,
	}, nil
}

var (
	_ transport.StaticTransferHandler = (*httpStaticTransferHandler)(nil)
	_ transport.StaticTransferHandler = (*ftpStaticTransferHandler)(nil)
)
