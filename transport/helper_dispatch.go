package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/multi"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// HelperPushOptions configures command-mode remote-helper push options on
// [PushOptions] when a helper carrier executes `push` or `export` rather than a
// wire `receive-pack` conversation, using plain scalar fields paired with
// [DefaultHelperPushOptions].
type HelperPushOptions struct {
	RequireFastForward bool
	Force              bool
	ForcedRefs         []reference.Name
	ForceIfIncludes    bool
}

// DefaultHelperPushOptions returns zero-initialized [HelperPushOptions]
// (`RequireFastForward: false`, selecting pure compare-and-swap on [Pusher.Push]).
func DefaultHelperPushOptions() HelperPushOptions {
	return HelperPushOptions{}
}

// HelperCommandMode identifies which remote-helper command transfer form
// produced a [ListResult], [FetchResult], or [PushResult] when
// [ClientTransferMode] is [TransferModeHelper].
type HelperCommandMode uint8

const (
	// HelperModeNone indicates that no helper command transfer mode was used.
	HelperModeNone HelperCommandMode = 0
	// HelperModeFetch indicates transfer via the remote-helper fetch command.
	HelperModeFetch HelperCommandMode = 1
	// HelperModePush indicates transfer via the remote-helper push command.
	HelperModePush HelperCommandMode = 2
	// HelperModeImport indicates fast-import stream transfer via the remote-helper import command.
	HelperModeImport HelperCommandMode = 3
	// HelperModeExport indicates fast-export stream transfer via the remote-helper export command.
	HelperModeExport HelperCommandMode = 4
)

// Valid reports whether m is a defined [HelperCommandMode] constant.
func (m HelperCommandMode) Valid() bool {
	return m <= HelperModeExport
}

// String returns "", "fetch", "push", "import", or "export".
func (m HelperCommandMode) String() string {
	switch m {
	case HelperModeNone:
		return ""
	case HelperModeFetch:
		return "fetch"
	case HelperModePush:
		return "push"
	case HelperModeImport:
		return "import"
	case HelperModeExport:
		return "export"
	default:
		return fmt.Sprintf("HelperCommandMode(%d)", m)
	}
}

// HelperFallbackHandler executes remote-helper listing, fetch/import, and
// push/export command transfers when a helper carrier falls back from or omits
// wire conversation support.
type HelperFallbackHandler interface {
	ListRefsHelper(ctx context.Context, svc Service, expectedFormat object.Format, opts ListRefsOptions) (ListResult, error)
	FetchHelper(ctx context.Context, expectedFormat object.Format, opts FetchOptions) (FetchResult, error)
	PushHelper(ctx context.Context, expectedFormat object.Format, opts PushOptions) (PushResult, error)
	io.Closer
}

// HelperFallbackError signals that a remote-helper carrier completed capability
// discovery without establishing a wire conversation and offers command-mode
// execution through [HelperFallbackError.Handler].
//
// Callers invoking [Carrier.Open] directly rather than through [Peer] must call
// [HelperFallbackError.Close] if they do not execute a transfer on Handler.
type HelperFallbackError struct {
	Helper      string
	Destination string
	Service     Service
	Handler     HelperFallbackHandler
}

// Kind returns [ErrHelperFallbackSelected], or "" when e is nil.
func (e *HelperFallbackError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrHelperFallbackSelected
}

// Error formats e with Destination redacted.
func (e *HelperFallbackError) Error() string {
	if e == nil {
		return ErrHelperFallbackSelected.Error()
	}
	dest := credential.RedactText(urlpolicy.RedactInlineURLs(urlpolicy.RedactURL(e.Destination)))
	if e.Helper != "" {
		return fmt.Sprintf("%s: helper=%q destination=%q", ErrHelperFallbackSelected, e.Helper, dest)
	}
	return fmt.Sprintf("%s: %q", ErrHelperFallbackSelected, dest)
}

// GoString formats e with Destination redacted.
func (e *HelperFallbackError) GoString() string {
	if e == nil {
		return "(*transport.HelperFallbackError)(nil)"
	}
	dest := credential.RedactText(urlpolicy.RedactInlineURLs(urlpolicy.RedactURL(e.Destination)))
	return fmt.Sprintf("&transport.HelperFallbackError{Helper:%q, Destination:%q, Service:%q}", e.Helper, dest, e.Service)
}

// Is matches [ErrHelperFallbackSelected].
func (e *HelperFallbackError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrHelperFallbackSelected
}

// Close releases e.Handler when present.
func (e *HelperFallbackError) Close() error {
	if e == nil || e.Handler == nil {
		return nil
	}
	return e.Handler.Close()
}

// StartAuthorizedHelperProcess checks program authorization via auth and starts
// req via streamer, preserving [ErrProgramRefused] and cancellation semantics.
func StartAuthorizedHelperProcess(
	ctx context.Context,
	req ProcessRequest,
	auth ProgramAuthorizer,
	streamer ProcessStreamer,
	carrierName string,
	rawDest string,
) (RunningProcess, error) {
	if ctx == nil {
		panic("transport: nil context.Context in StartAuthorizedHelperProcess is misuse")
	}
	return startAuthorizedProcess(ctx, req, auth, streamer, carrierName, rawDest)
}

// NewHelperStreamConversation wraps an authorized helper [RunningProcess] after
// a successful `connect` handoff into a continuous [ConversationStream],
// preserving any prefetched stdout bytes ahead of the protocol advertisement
// without sending a helper control disconnect line on Close.
func NewHelperStreamConversation(
	carrierName string,
	service Service,
	rawDest string,
	proc RunningProcess,
	prefetched []byte,
	bounds CarrierBounds,
	events EventSink,
) Conversation {
	conv := newProcessStreamConversation(carrierName, service, rawDest, proc, bounds, events)
	if len(prefetched) > 0 {
		if psc, ok := conv.(*processStreamConversation); ok {
			psc.prefetched = slices.Clone(prefetched)
		}
	}
	return conv
}

// WaitHelperProcessBounded waits for proc to exit within idle and ctx
// cancellation bounds, force-closing proc if the wait deadline expires.
func WaitHelperProcessBounded(
	ctx context.Context,
	proc RunningProcess,
	idle time.Duration,
) (code int, waitErr error, timedOut bool) {
	if ctx == nil {
		panic("transport: nil context.Context in WaitHelperProcessBounded is misuse")
	}
	if proc == nil {
		return 0, nil, false
	}
	return waitProcessBounded(ctx, proc, idle)
}

// HelperQuarantineParams configures [NewHelperFetchQuarantine] over verified
// helper receipt objects and optional pack receipts paired with
// [DefaultHelperQuarantineParams].
type HelperQuarantineParams struct {
	Format             object.Format
	BaseObjects        object.Reader
	Persister          object.Persister
	Staging            QuarantineStore
	Cleanup            QuarantineCleanupFunc
	ObservedBoundary   []object.ID
	PromisorRemote     string
	OriginalFilterSpec string
	ResolvedFilterSpec string
	MarkPromisor       bool
	Receipts           []PackReceiptRecord
}

// DefaultHelperQuarantineParams returns zero-initialized [HelperQuarantineParams].
func DefaultHelperQuarantineParams() HelperQuarantineParams {
	return HelperQuarantineParams{}
}

// NewHelperFetchQuarantine constructs an owned, unpromoted [*FetchQuarantine]
// over a verified helper staging store (or a fresh in-memory staging store when
// `params.Staging == nil`) layered above `params.BaseObjects`.
func NewHelperFetchQuarantine(params HelperQuarantineParams) (*FetchQuarantine, error) {
	if !params.Format.Valid() {
		return nil, &InvalidClientRequestError{
			Op:     "NewHelperFetchQuarantine",
			Field:  "Format",
			Reason: "object format must be SHA1 or SHA256",
		}
	}
	baseAdapter := stagingBaseAdapter{
		format: params.Format,
		reader: params.BaseObjects,
		pers:   params.Persister,
	}
	if params.Staging != nil {
		if f, ok := object.UnwrapAs[object.Formatter](params.Staging); ok && f.Format().Valid() && f.Format() != params.Format {
			return nil, &object.FormatMismatchError{Expected: params.Format, Actual: f.Format()}
		}
		comp := &quarantineCompositeReader{
			format: params.Format,
			stage:  params.Staging,
			base:   baseAdapter,
		}
		return &FetchQuarantine{
			format:             params.Format,
			baseObjects:        params.BaseObjects,
			staging:            params.Staging,
			unionView:          comp,
			cleanup:            params.Cleanup,
			observedBoundary:   slices.Clone(params.ObservedBoundary),
			promisorRemote:     params.PromisorRemote,
			originalFilterSpec: params.OriginalFilterSpec,
			resolvedFilterSpec: params.ResolvedFilterSpec,
			markPromisor:       params.MarkPromisor,
			receipts:           slices.Clone(params.Receipts),
			owned:              true,
		}, nil
	}

	memStage := newInMemQuarantineStore(params.Format)
	ov, err := multi.NewStagingOverlay(baseAdapter, memStage)
	if err != nil {
		return nil, err
	}
	return &FetchQuarantine{
		format:             params.Format,
		baseObjects:        params.BaseObjects,
		overlay:            ov,
		staging:            memStage,
		unionView:          ov.View(),
		cleanup:            params.Cleanup,
		observedBoundary:   slices.Clone(params.ObservedBoundary),
		promisorRemote:     params.PromisorRemote,
		originalFilterSpec: params.OriginalFilterSpec,
		resolvedFilterSpec: params.ResolvedFilterSpec,
		markPromisor:       params.MarkPromisor,
		receipts:           slices.Clone(params.Receipts),
		owned:              true,
	}, nil
}

// FinalizeHelperFetchQuarantine validates proposed shallow boundary updates,
// optional arrived-object checks, wanted-ID completeness, admitted-subset
// closure, unpromoted quarantine delivery, or immediate store promotion for a
// helper `fetch` or `import` transfer.
func FinalizeHelperFetchQuarantine(
	ctx context.Context,
	format object.Format,
	opts FetchOptions,
	quar *FetchQuarantine,
	shUpd ShallowUpdate,
	hasRemoteShallow bool,
	resolvedWants []object.ID,
	res *FetchResult,
) (FetchResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in FinalizeHelperFetchQuarantine is misuse")
	}
	if quar == nil {
		return FetchResult{}, &InvalidClientRequestError{
			Op:     "FinalizeHelperFetchQuarantine",
			Field:  "Quarantine",
			Reason: "nil FetchQuarantine",
		}
	}
	if res == nil {
		var zero FetchResult
		res = &zero
	}
	noFetchCtx := promisor.WithoutFetch(ctx)
	_, hasExplicitDepth := effectiveClientDepthSpec(opts)
	obsBoundary := quar.ObservedBoundary()
	res.ObservedBoundary = slices.Clone(obsBoundary)
	if len(res.Receipts) > 0 {
		quar.mu.Lock()
		quar.receipts = slices.Clone(res.Receipts)
		quar.mu.Unlock()
	}
	return finalizeFetchReceiptAndPublish(
		noFetchCtx,
		format,
		resolvedWants,
		obsBoundary,
		shUpd,
		hasExplicitDepth,
		hasRemoteShallow,
		quar,
		opts,
		res,
	)
}

func extractHelperFallback(openErr error) (*HelperFallbackError, bool) {
	var fb *HelperFallbackError
	if errors.As(openErr, &fb) && fb != nil && fb.Handler != nil {
		return fb, true
	}
	return nil, false
}

func rejectHelperObjectInfo(openErr error) (error, bool) {
	fb, ok := extractHelperFallback(openErr)
	if !ok {
		return nil, false
	}
	_ = fb.Close()
	return &CapabilityMissingError{
		Service: ServiceUploadPack,
		Phase:   "object-info",
		Feature: "object-info",
		Reason:  "remote helper does not offer a protocol v2 connection for object-info",
		Cause:   openErr,
	}, true
}

func rejectHelperPushNegotiate(openErr error) (error, bool) {
	fb, ok := extractHelperFallback(openErr)
	if !ok {
		return nil, false
	}
	_ = fb.Close()
	return &CapabilityMissingError{
		Service: ServiceUploadPack,
		Phase:   "negotiate",
		Feature: "wait-for-done",
		Reason:  "remote helper does not offer a protocol v2 connection for push negotiation",
		Cause:   openErr,
	}, true
}

func (p *remotePeer) tryListRefsHelperLocked(
	ctx context.Context,
	openErr error,
	svc Service,
	listOpts ListRefsOptions,
) (ListResult, bool, error) {
	fb, ok := extractHelperFallback(openErr)
	if !ok {
		return ListResult{}, false, nil
	}
	res, err := fb.Handler.ListRefsHelper(ctx, svc, p.format, listOpts)
	if err != nil {
		_ = fb.Close()
		if isEstablishedRepoAbsence(err) {
			return ListResult{Recognition: RecognitionAbsent, Mode: TransferModeHelper, Service: svc}, true, nil
		}
		return res, true, err
	}
	if p.helper != nil {
		_ = p.helper.Close()
	}
	p.helper = fb.Handler
	p.helperSvc = svc
	return res, true, nil
}

func (p *remotePeer) executeFetchHelperLocked(
	ctx context.Context,
	hlp HelperFallbackHandler,
	resolvedFmt object.Format,
	fetchOpts FetchOptions,
) (FetchResult, error) {
	defer func() { _ = hlp.Close() }()
	if fetchOpts.BundleURI != "" && hasBundleURIOpener(fetchOpts.BundleOpener) {
		bootRes, bootErr := runFetchBundleBootstrap(ctx, resolvedFmt, fetchOpts.BundleURI, nil, &fetchOpts)
		if bootErr != nil {
			return FetchResult{
				Mode:      TransferModeHelper,
				Format:    resolvedFmt,
				Bootstrap: &bootRes,
			}, bootErr
		}
		res, err := hlp.FetchHelper(ctx, resolvedFmt, fetchOpts)
		res.Bootstrap = &bootRes
		return res, err
	}
	return hlp.FetchHelper(ctx, resolvedFmt, fetchOpts)
}

func (p *remotePeer) tryFetchHelperLocked(
	ctx context.Context,
	openErr error,
	resolvedFmt object.Format,
	fetchOpts FetchOptions,
) (FetchResult, bool, error) {
	fb, ok := extractHelperFallback(openErr)
	if !ok {
		return FetchResult{}, false, nil
	}
	res, err := p.executeFetchHelperLocked(ctx, fb.Handler, resolvedFmt, fetchOpts)
	return res, true, err
}

func (p *remotePeer) executePushHelperLocked(
	ctx context.Context,
	hlp HelperFallbackHandler,
	resolvedFmt object.Format,
	pushOpts PushOptions,
) (PushResult, error) {
	defer func() { _ = hlp.Close() }()
	return hlp.PushHelper(ctx, resolvedFmt, pushOpts)
}

func (p *remotePeer) tryPushHelperLocked(
	ctx context.Context,
	openErr error,
	resolvedFmt object.Format,
	pushOpts PushOptions,
) (PushResult, bool, error) {
	fb, ok := extractHelperFallback(openErr)
	if !ok {
		return PushResult{}, false, nil
	}
	res, err := p.executePushHelperLocked(ctx, fb.Handler, resolvedFmt, pushOpts)
	return res, true, err
}
