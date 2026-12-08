package transport

import (
	"cmp"
	"context"
	"errors"
	"io"
	"slices"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/multi"
	"github.com/greatliontech/git-go/object/promisor"
)

type quarantineStoreWithScan struct {
	QuarantineStore
	format object.Format
}

func (q quarantineStoreWithScan) Format() object.Format { return q.format }

func (q quarantineStoreWithScan) Has(ctx context.Context, id object.ID) (bool, error) {
	if ch, ok := object.UnwrapAs[object.Checker](q.QuarantineStore); ok {
		return ch.Has(ctx, id)
	}
	_, err := q.QuarantineStore.Object(ctx, id)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
		return false, nil
	}
	return false, err
}

func (q quarantineStoreWithScan) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	if pr, ok := object.UnwrapAs[object.PrefixResolver](q.QuarantineStore); ok {
		return pr.ResolvePrefix(ctx, hexPrefix)
	}
	return object.ID{}, &object.MissingObjectError{}
}

func (q quarantineStoreWithScan) Each(ctx context.Context, fn func(object.ID) error) error {
	if sc, ok := object.UnwrapAs[object.Scanner](q.QuarantineStore); ok {
		return sc.Each(ctx, fn)
	}
	return ctx.Err()
}

// StaticWebDAVPushOptions configures WebDAV-specific static push options on
// [PushOptions] using plain scalar fields paired with
// [DefaultStaticWebDAVPushOptions].
type StaticWebDAVPushOptions struct {
	ForceWithLease       bool
	CheckAllObjects      bool
	LockOwner            string
	LockOwnerIsEmail     bool
	LockTimeout          time.Duration
	LockRefreshThreshold time.Duration
}

// DefaultStaticWebDAVPushOptions returns standard [StaticWebDAVPushOptions]
// (600s lock timeout and 30s lock refresh threshold).
func DefaultStaticWebDAVPushOptions() StaticWebDAVPushOptions {
	return StaticWebDAVPushOptions{
		LockTimeout:          600 * time.Second,
		LockRefreshThreshold: 30 * time.Second,
	}
}

// StaticFetchStageOpener opens or reuses the fetch quarantine overlay once a
// static endpoint's object hash format has been discovered.
type StaticFetchStageOpener interface {
	OpenStage(format object.Format) (*multi.StagingOverlay, error)
}

// StaticFetchStageOpenerFunc adapts an ordinary function to
// [StaticFetchStageOpener].
type StaticFetchStageOpenerFunc func(format object.Format) (*multi.StagingOverlay, error)

// OpenStage invokes f(format), returning [*InvalidClientRequestError] when f is nil.
func (f StaticFetchStageOpenerFunc) OpenStage(format object.Format) (*multi.StagingOverlay, error) {
	if f == nil {
		return nil, &InvalidClientRequestError{
			Op:     "StaticFetchStageOpener",
			Field:  "OpenStage",
			Reason: "nil stage opener",
		}
	}
	return f(format)
}

// StaticFetchRequest describes the resolved parameters and quarantine stage
// opener supplied by [Fetcher.Fetch] to [StaticTransferHandler.FetchStatic].
type StaticFetchRequest struct {
	Format           object.Format
	Options          FetchOptions
	HasExplicitDepth bool
	ObservedBoundary []object.ID
	StageOpener      StaticFetchStageOpener
}

// StaticFetchOutcome reports the discovered format, reference listing,
// downloaded objects, already-held objects, and pack receipts produced by
// [StaticTransferHandler.FetchStatic].
type StaticFetchOutcome struct {
	Format      object.Format
	Listing     ListResult
	ObtainedIDs []object.ID
	HeldIDs     []object.ID
	Receipts    []PackReceiptRecord
}

// StaticTransferHandler executes static repository listing, fetch, and push
// transfers when an HTTP or FTP carrier falls back to static object and
// reference access rather than a smart protocol conversation.
type StaticTransferHandler interface {
	ListRefsStatic(ctx context.Context, svc Service, expectedFormat object.Format, opts ListRefsOptions) (ListResult, error)
	FetchStatic(ctx context.Context, req StaticFetchRequest) (StaticFetchOutcome, error)
	PushStatic(ctx context.Context, expectedFormat object.Format, opts PushOptions) (PushResult, error)
	io.Closer
}

func extractStaticFallback(openErr error) (*StaticFallbackError, bool) {
	var fb *StaticFallbackError
	if errors.As(openErr, &fb) && fb != nil && fb.Handler != nil {
		return fb, true
	}
	return nil, false
}

// --- Static Client Dispatch ---

func (p *remotePeer) tryListRefsStaticLocked(
	ctx context.Context,
	openErr error,
	svc Service,
	listOpts ListRefsOptions,
) (ListResult, bool, error) {
	fb, ok := extractStaticFallback(openErr)
	if !ok {
		return ListResult{}, false, nil
	}
	defer func() { _ = fb.Close() }()
	res, err := fb.Handler.ListRefsStatic(ctx, svc, p.format, listOpts)
	res.Mode = TransferModeStatic
	res.Service = svc
	if err != nil {
		if res.Recognition == 0 {
			res.Recognition = RecognitionUnknown
		}
		return res, true, err
	}
	return res, true, nil
}

func (p *remotePeer) tryFetchStaticLocked(
	ctx context.Context,
	openErr error,
	resolvedFmt object.Format,
	fetchOpts FetchOptions,
) (FetchResult, bool, error) {
	fb, ok := extractStaticFallback(openErr)
	if !ok {
		return FetchResult{}, false, nil
	}
	defer func() { _ = fb.Close() }()
	baseRes := FetchResult{
		Mode:               TransferModeStatic,
		HasVersion:         false,
		Format:             resolvedFmt,
		RequestedWantIDs:   slices.Clone(fetchOpts.WantIDs),
		RequestedWantRefs:  slices.Clone(fetchOpts.WantRefs),
		OriginalFilterSpec: fetchOpts.FilterSpec,
		MarkPromisor:       fetchOpts.FromPromisor,
		PromisorRemote:     fetchOpts.PromisorRemoteName,
	}

	// Explicit BundleURI bootstrap runs ahead of static fetch too when supplied!
	if fetchOpts.BundleURI != "" && hasBundleURIOpener(fetchOpts.BundleOpener) {
		bootRes, bootErr := runFetchBundleBootstrap(ctx, resolvedFmt, fetchOpts.BundleURI, nil, &fetchOpts)
		baseRes.Bootstrap = &bootRes
		if bootErr != nil {
			return baseRes, true, bootErr
		}
	}

	// Check local shallow boundary ahead of fetch.
	noFetchCtx := promisor.WithoutFetch(ctx)
	obsBoundary, shErr := readObservedShallowBoundary(noFetchCtx, fetchOpts)
	if shErr != nil {
		return baseRes, true, shErr
	}
	_, hasExplicitDepth := effectiveClientDepthSpec(fetchOpts)

	var (
		quar    *FetchQuarantine
		overlay *multi.StagingOverlay
		effFmt  = resolvedFmt
	)
	discardOwned := func() {
		if quar != nil && fetchOpts.Quarantine == nil {
			_ = quar.Discard()
		}
	}
	openStage := func(discoveredFmt object.Format) (*multi.StagingOverlay, error) {
		if overlay != nil {
			return overlay, nil
		}
		effFmt = cmp.Or(resolvedFmt, discoveredFmt)
		baseRes.Format = effFmt
		q, qErr := openOrReuseFetchQuarantine(noFetchCtx, effFmt, fetchOpts, obsBoundary)
		if qErr != nil {
			return nil, qErr
		}
		quar = q
		ov := quar.overlay
		if ov == nil {
			created, ovErr := multi.NewStagingOverlay(
				stagingBaseAdapter{format: effFmt, reader: fetchOpts.Objects, pers: quar.staging},
				quarantineStoreWithScan{QuarantineStore: quar.staging, format: effFmt},
			)
			if ovErr != nil {
				discardOwned()
				quar = nil
				return nil, ovErr
			}
			ov = created
		}
		overlay = ov
		return overlay, nil
	}

	out, sfErr := fb.Handler.FetchStatic(ctx, StaticFetchRequest{
		Format:           resolvedFmt,
		Options:          fetchOpts,
		HasExplicitDepth: hasExplicitDepth,
		ObservedBoundary: slices.Clone(obsBoundary),
		StageOpener:      StaticFetchStageOpenerFunc(openStage),
	})
	if out.Format.Valid() {
		effFmt = cmp.Or(resolvedFmt, out.Format)
		baseRes.Format = effFmt
	}
	if out.Listing.Recognition != 0 || len(out.Listing.Refs) > 0 {
		baseRes.Listing = out.Listing
	}
	if sfErr != nil {
		discardOwned()
		return baseRes, true, sfErr
	}

	if quar == nil {
		if _, qErr := openStage(effFmt); qErr != nil {
			return baseRes, true, qErr
		}
	}

	if fetchOpts.EnableObjectCheck && len(out.ObtainedIDs) > 0 {
		if chkErr := evaluateArrivedObjectCheck(noFetchCtx, effFmt, fetchOpts, quar, out.ObtainedIDs, obsBoundary, fetchOpts.FromPromisor); chkErr != nil {
			discardOwned()
			return baseRes, true, chkErr
		}
	}

	// Preserve ONLY actual pack receipts without inventing receipts for loose
	// objects!
	receipts := slices.Clone(out.Receipts)

	quar.mu.Lock()
	quar.admittedIDs = appendUniqueIDs(quar.admittedIDs, out.ObtainedIDs)
	quar.receipts = append(quar.receipts, receipts...)
	if fetchOpts.PromisorRemoteName != "" {
		quar.promisorRemote = fetchOpts.PromisorRemoteName
	}
	quar.markPromisor = quar.markPromisor || fetchOpts.FromPromisor
	isOwned := quar.owned
	if fetchOpts.UnpromotedDelivery || !isOwned {
		quar.owned = false
	}
	quar.mu.Unlock()

	baseRes.ResolvedWants = slices.Clone(fetchOpts.WantIDs)
	baseRes.ObtainedIDs = slices.Clone(out.ObtainedIDs)
	baseRes.AdmittedIDs = slices.Clone(out.ObtainedIDs)
	baseRes.AlreadyHeldIDs = slices.Clone(out.HeldIDs)
	baseRes.Receipts = receipts

	if fetchOpts.UnpromotedDelivery || !isOwned {
		baseRes.Quarantine = quar
		return baseRes, true, nil
	}

	pubErr := PromoteFetchQuarantine(noFetchCtx, quar, PromoteQuarantineOptions{
		Persister:      fetchOpts.Persister,
		Publisher:      fetchOpts.Publisher,
		Shallow:        fetchOpts.Shallow,
		Promisor:       fetchOpts.Promisor,
		KeepPack:       fetchOpts.KeepPack,
		UnpackLimit:    fetchOpts.UnpackLimit,
		AllowWholePack: false,
	}, &baseRes)
	_ = quar.Discard()
	if pubErr != nil {
		return baseRes, true, pubErr
	}
	return baseRes, true, nil
}

func (p *remotePeer) tryPushStaticLocked(
	ctx context.Context,
	openErr error,
	resolvedFmt object.Format,
	pushOpts PushOptions,
) (PushResult, bool, error) {
	fb, ok := extractStaticFallback(openErr)
	if !ok {
		return PushResult{}, false, nil
	}
	defer func() { _ = fb.Close() }()
	res, spErr := fb.Handler.PushStatic(ctx, resolvedFmt, pushOpts)
	res.Mode = TransferModeStatic
	res.HasVersion = false
	if !res.Format.Valid() {
		res.Format = resolvedFmt
	}
	return res, true, spErr
}
