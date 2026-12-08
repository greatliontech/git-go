package transport

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/multi"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport/bundle"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

const (
	defaultMaxBundleNestingDepth = 4
	defaultMaxBootstrapBundles   = 64
	defaultMaxBootstrapBytes     = 4 << 30
)

// BundleURIOpener opens a byte stream for an admitted bundle or bundle-list
// URI.
type BundleURIOpener interface {
	OpenBundleURI(ctx context.Context, uri string, origin urlpolicy.Origin) (io.ReadCloser, error)
}

// BundleURIOpenerFunc adapts a plain function to [BundleURIOpener].
type BundleURIOpenerFunc func(ctx context.Context, uri string, origin urlpolicy.Origin) (io.ReadCloser, error)

// OpenBundleURI invokes f(ctx, uri, origin), returning [*CarrierFailureError]
// when f is nil.
func (f BundleURIOpenerFunc) OpenBundleURI(ctx context.Context, uri string, origin urlpolicy.Origin) (io.ReadCloser, error) {
	if ctx == nil {
		panic("transport: nil context.Context in BundleURIOpenerFunc.OpenBundleURI is misuse")
	}
	if f == nil {
		return nil, NewCarrierFailureError("bundle", ConversationUnknown, "open", uri, "nil BundleURIOpenerFunc", nil)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, uri, origin)
}

func hasBundleURIOpener(o BundleURIOpener) bool {
	if o == nil {
		return false
	}
	if fn, ok := o.(BundleURIOpenerFunc); ok && fn == nil {
		return false
	}
	return true
}

// BundleReceiptOutcome summarizes one attempted bundle or bundle-list download
// and receipt during [BootstrapBundles].
type BundleReceiptOutcome struct {
	ID            string
	URI           string
	CreationToken uint64
	HasToken      bool
	Applied       bool
	Deferred      bool
	Skipped       bool
	PackChecksum  object.ID
	ObjectCount   int
	FilterSpec    string
	MarkPromisor  bool
	Heads         []NamedTip
	Notice        string
}

// BundleBootstrapOptions configures [BootstrapBundles] using plain scalar
// fields paired with [DefaultBundleBootstrapOptions].
type BundleBootstrapOptions struct {
	URI                 string
	BaseURI             string
	AdvertisedList      *BundleURIResponse
	Opener              BundleURIOpener
	Format              object.Format
	Objects             object.Reader
	Persister           object.Persister
	Publisher           pack.IndexedPackPublisher
	Shallow             shallow.Source
	Promisor            promisor.Persister
	FromPromisor        bool
	EnableObjectCheck   bool
	ObjectCheck         ArrivedObjectCheckOptions
	SavedCreationToken  opt.Val[uint64]
	KeepPack            bool
	UnpackLimit         int
	URLPolicy           urlpolicy.Policy
	SchemePolicy        SchemePolicy
	MaxNestingDepth     int
	MaxBundles          int
	MaxAggregateBytes   int64
	HeaderBounds        bundle.HeaderBounds
	MaxPackBytes        uint64
	MaxWholeObjectBytes uint64
	MaxDeltaResultBytes uint64
	MaxDeltaChainDepth  uint64
	MaxWorkspaceBytes   uint64
	Bounds              CarrierBounds
	Events              EventSink
}

// DefaultBundleBootstrapOptions returns standard [BundleBootstrapOptions].
func DefaultBundleBootstrapOptions() BundleBootstrapOptions {
	return BundleBootstrapOptions{
		SchemePolicy:        DefaultGitSchemePolicy(),
		MaxNestingDepth:     defaultMaxBundleNestingDepth,
		MaxBundles:          defaultMaxBootstrapBundles,
		MaxAggregateBytes:   defaultMaxBootstrapBytes,
		HeaderBounds:        bundle.DefaultHeaderBounds(),
		MaxPackBytes:        2 << 30,
		MaxWholeObjectBytes: 512 << 20,
		MaxDeltaResultBytes: 512 << 20,
		MaxDeltaChainDepth:  500,
		MaxWorkspaceBytes:   512 << 20,
		Bounds:              DefaultCarrierBounds(),
	}
}

// BundleBootstrapResult holds the outcomes, published pack receipts, applied
// bundle tips (for negotiation), fallback notices, and proposed creation-token
// and bundle-URI values produced by [BootstrapBundles].
type BundleBootstrapResult struct {
	Format                   object.Format
	Outcomes                 []BundleReceiptOutcome
	Receipts                 []PackReceiptRecord
	PublishedPackNames       []string
	AppliedHeads             []NamedTip
	Notices                  []string
	ProposedCreationToken    uint64
	HasProposedCreationToken bool
	ProposedBundleURI        string
}

type downloadedBundleItem struct {
	id         string
	redacted   string
	token      uint64
	hasToken   bool
	hdr        bundle.Header
	rawBytes   []byte
	applied    bool
	failed     bool
	missingErr *bundle.PrerequisiteMissingError
}

// BootstrapBundles acquires and applies bundles from an explicit URI or
// server-advertised [BundleURIResponse] before an ordinary remote fetch,
// enforcing URL/scheme consent, finite nesting and aggregate byte bounds,
// `all`/`any` list modes, `creationToken` descending traversal with older-base
// fallback and newer-bundle retry, and atomic pack publication without writing
// local references or configuration.
func BootstrapBundles(ctx context.Context, opts BundleBootstrapOptions) (BundleBootstrapResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in BootstrapBundles is misuse")
	}

	var res BundleBootstrapResult

	// 1. Format mismatch FIRST!
	var resolvedFmt object.Format
	if opts.Objects != nil {
		storageFmt, compatFmt, isTrans := detectStorageAndCompatFormat(opts.Objects)
		if storageFmt.Valid() {
			resolvedFmt = storageFmt
		}
		if opts.Format.Valid() && isTrans && opts.Format == compatFmt {
			return res, &object.FormatMismatchError{Expected: storageFmt, Actual: opts.Format}
		}
	}
	if opts.Format != object.FormatUnset {
		if !opts.Format.Valid() {
			return res, &InvalidClientRequestError{
				Op:     "BootstrapBundles",
				Field:  "Format",
				Value:  fmt.Sprintf("%v", opts.Format),
				Reason: "invalid object format",
			}
		}
		if resolvedFmt.Valid() && opts.Format != resolvedFmt {
			return res, &object.FormatMismatchError{Expected: resolvedFmt, Actual: opts.Format}
		}
		resolvedFmt = opts.Format
	}
	if opts.Persister != nil {
		if pf, ok := object.UnwrapAs[object.Formatter](opts.Persister); ok && pf.Format().Valid() {
			if resolvedFmt.Valid() && pf.Format() != resolvedFmt {
				return res, &object.FormatMismatchError{Expected: resolvedFmt, Actual: pf.Format()}
			}
			resolvedFmt = pf.Format()
		}
	}
	if opts.Publisher != nil {
		if pubf, ok := object.UnwrapAs[object.Formatter](opts.Publisher); ok && pubf.Format().Valid() {
			if resolvedFmt.Valid() && pubf.Format() != resolvedFmt {
				return res, &object.FormatMismatchError{Expected: resolvedFmt, Actual: pubf.Format()}
			}
			resolvedFmt = pubf.Format()
		}
	}
	res.Format = resolvedFmt

	// 2. Local option validation!
	if !hasBundleURIOpener(opts.Opener) {
		return res, &InvalidClientRequestError{
			Op:     "BootstrapBundles",
			Field:  "Opener",
			Reason: "BootstrapBundles requires a non-nil BundleURIOpener",
		}
	}
	if opts.Persister == nil && opts.Publisher == nil {
		return res, &InvalidClientRequestError{
			Op:     "BootstrapBundles",
			Field:  "Persister",
			Reason: "BootstrapBundles requires Persister or Publisher",
		}
	}
	if opts.Persister == nil && opts.Publisher != nil && !opts.KeepPack && opts.UnpackLimit > 1 {
		return res, &InvalidClientRequestError{
			Op:     "BootstrapBundles",
			Field:  "Persister",
			Reason: "Persister is required when Publisher is paired with UnpackLimit > 1 without KeepPack",
		}
	}
	if opts.URI == "" && opts.AdvertisedList == nil {
		return res, &InvalidClientRequestError{
			Op:     "BootstrapBundles",
			Field:  "URI",
			Reason: "BootstrapBundles requires either URI or AdvertisedList",
		}
	}
	if opts.MaxNestingDepth < 0 || opts.MaxBundles < 0 || opts.MaxAggregateBytes < 0 || opts.UnpackLimit < 0 {
		return res, &InvalidClientRequestError{
			Op:     "BootstrapBundles",
			Field:  "Bounds",
			Reason: "bootstrap bounds must be non-negative",
		}
	}
	if err := bundle.ValidateHeaderBounds(opts.HeaderBounds); err != nil {
		return res, &InvalidClientRequestError{
			Op:     "BootstrapBundles",
			Field:  "HeaderBounds",
			Reason: err.Error(),
			Cause:  err,
		}
	}
	if err := ValidateCarrierBounds(opts.Bounds, "bundle", "preflight", opts.URI); err != nil {
		return res, &InvalidClientRequestError{
			Op:     "BootstrapBundles",
			Field:  "Bounds",
			Reason: err.Error(),
			Cause:  err,
		}
	}
	if opts.EnableObjectCheck {
		if _, cErr := NewArrivedObjectCheckerVerdict(opts.ObjectCheck); cErr != nil {
			return res, &InvalidClientRequestError{
				Op:     "BootstrapBundles",
				Field:  "ObjectCheck",
				Reason: cErr.Error(),
				Cause:  cErr,
			}
		}
	}
	if opts.FromPromisor && resolvePromisorStore(opts.Promisor, opts.Objects, opts.Persister) == nil {
		return res, &object.CapabilityUnavailableError{
			Capability: "promisor.Persister",
			Subject:    "BootstrapBundles",
		}
	}

	// 3. Cancellation check BEFORE contact!
	if err := ctx.Err(); err != nil {
		return res, err
	}

	// Composite live reader combining caller's store + newly installed bundles!
	effectiveFmt := cmp.Or(resolvedFmt, object.SHA1)
	installedMem := newInMemQuarantineStore(effectiveFmt)
	var liveReader object.Reader = installedMem
	if opts.Objects != nil {
		baseAdapter := stagingBaseAdapter{format: effectiveFmt, reader: opts.Objects, pers: installedMem}
		if ov, err := multi.NewStagingOverlay(baseAdapter, installedMem); err == nil {
			liveReader = ov.View()
		}
	}

	eng := &bundleBootstrapEngine{
		opts:         opts,
		format:       resolvedFmt,
		liveReader:   liveReader,
		installedMem: installedMem,
		res:          &res,
	}

	if opts.URI != "" {
		baseOrigin := urlpolicy.Origin{
			Kind:   urlpolicy.OriginBundleURI,
			Source: "bundle-uri",
			Base:   opts.BaseURI,
		}
		if err := eng.processExplicitURI(ctx, opts.URI, baseOrigin); err != nil {
			return res, err
		}
	} else if opts.AdvertisedList != nil {
		parsedList := toBundleList(*opts.AdvertisedList, cmp.Or(opts.BaseURI, opts.URI))
		if !parsedList.Usable() {
			res.Notices = append(res.Notices, cmp.Or(strings.Join(parsedList.InvalidNotes, "; "), "server-advertised bundle-uri list is unusable"))
			return res, nil
		}
		baseOrigin := urlpolicy.Origin{
			Kind:   urlpolicy.OriginBundleURI,
			Source: "protocol-v2-bundle-uri",
			Base:   opts.BaseURI,
		}
		if err := eng.executeParsedList(ctx, parsedList, baseOrigin, 1, false); err != nil {
			return res, err
		}
	}

	return res, nil
}

type bundleBootstrapEngine struct {
	opts          BundleBootstrapOptions
	format        object.Format
	liveReader    object.Reader
	installedMem  *inMemQuarantineStore
	res           *BundleBootstrapResult
	bundlesOpened int
	bytesRead     int64
}

func newBootstrapBoundExhaustedError(phase, dest, reason string, kind CarrierLimitKind, limit, observed int64) error {
	cerr := NewCarrierFailureError("bundle", ConversationUnknown, phase, dest, reason, nil)
	cerr.Bound = kind
	cerr.Limit = limit
	cerr.Observed = observed
	return cerr
}

func isSchemeEnabled(sp SchemePolicy, scheme string, userInitiated bool) bool {
	if sp == nil {
		return false
	}
	if fn, ok := sp.(SchemePolicyFunc); ok && fn == nil {
		return false
	}
	return sp.AllowScheme(SchemeCheckRequest{Scheme: strings.ToLower(scheme), UserInitiated: userInitiated})
}

func (e *bundleBootstrapEngine) checkAndDownloadURI(
	ctx context.Context,
	rawURI string,
	origin urlpolicy.Origin,
) (payload []byte, isTerminal bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	redactedURI := urlpolicy.RedactURL(rawURI)

	// Scheme policy check BEFORE contact!
	scheme, sErr := resolveBundleURIScheme(rawURI)
	if sErr != nil || scheme == "" {
		return nil, false, fmt.Errorf("invalid bundle URI %q", redactedURI)
	}
	if !isSchemeEnabled(e.opts.SchemePolicy, scheme, false) {
		return nil, true, NewCarrierFailureError(
			"bundle",
			ConversationUnknown,
			"scheme-policy",
			rawURI,
			fmt.Sprintf("bundle scheme %q is disabled by SchemePolicy", scheme),
			nil,
		)
	}
	if err := urlpolicy.Check(ctx, e.opts.URLPolicy, urlpolicy.URLCheckRequest{
		Target: rawURI,
		Origin: origin,
	}); err != nil {
		return nil, true, err
	}

	e.bundlesOpened++
	if e.bundlesOpened > e.opts.MaxBundles {
		return nil, true, newBootstrapBoundExhaustedError(
			"download",
			redactedURI,
			"MaxBundles exceeded",
			CarrierLimitResponseBytes,
			int64(e.opts.MaxBundles),
			int64(e.bundlesOpened),
		)
	}

	rc, oErr := e.opts.Opener.OpenBundleURI(ctx, rawURI, origin)
	if oErr != nil {
		if isTerminalBootstrapError(ctx, oErr) {
			return nil, true, oErr
		}
		return nil, false, oErr
	}
	defer func() { _ = rc.Close() }()

	var out bytes.Buffer
	buf := make([]byte, 32*1024)
	for {
		if err := ctx.Err(); err != nil {
			return nil, true, err
		}
		n, rErr := rc.Read(buf)
		if n > 0 {
			e.bytesRead += int64(n)
			if e.bytesRead > e.opts.MaxAggregateBytes {
				return nil, true, newBootstrapBoundExhaustedError(
					"download",
					redactedURI,
					"MaxAggregateBytes exceeded",
					CarrierLimitResponseBytes,
					e.opts.MaxAggregateBytes,
					e.bytesRead,
				)
			}
			if uint64(out.Len()+n) > e.opts.MaxPackBytes+uint64(max(0, e.opts.HeaderBounds.MaxHeaderBytes)) {
				return nil, true, newBootstrapBoundExhaustedError(
					"download",
					redactedURI,
					"MaxPackBytes exceeded",
					CarrierLimitResponseBytes,
					int64(e.opts.MaxPackBytes),
					int64(out.Len()+n),
				)
			}
			_, _ = out.Write(buf[:n])
		}
		if rErr == io.EOF {
			return out.Bytes(), false, nil
		}
		if rErr != nil {
			if isTerminalBootstrapError(ctx, rErr) {
				return nil, true, rErr
			}
			return nil, false, rErr
		}
	}
}

func isTerminalBootstrapError(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if errors.Is(err, urlpolicy.ErrURLRefused) || errors.Is(err, object.ErrFormatMismatch) {
		return true
	}
	return matchesErrorTree(err, func(e error) bool {
		if cfe, ok := e.(*CarrierFailureError); ok && cfe != nil && (cfe.Bound != CarrierLimitNone || cfe.Phase == "scheme-policy" || cfe.Phase == "redirect" || cfe.Phase == "scheme") {
			return true
		}
		if sfe, ok := e.(interface {
			IsBoundExhausted() bool
			CarrierFailurePhase() string
		}); ok && (sfe.IsBoundExhausted() || sfe.CarrierFailurePhase() == "redirect" || sfe.CarrierFailurePhase() == "scheme") {
			return true
		}
		if bfe, ok := e.(*bundle.CarrierFailureError); ok && bfe != nil && bfe.IsBoundExhausted() {
			return true
		}
		return false
	})
}

func isBundleSignaturePrefix(data []byte) bool {
	return bytes.HasPrefix(data, []byte("# v2 git bundle\n")) ||
		bytes.HasPrefix(data, []byte("# v3 git bundle\n"))
}

func (e *bundleBootstrapEngine) processExplicitURI(ctx context.Context, rawURI string, origin urlpolicy.Origin) error {
	redacted := urlpolicy.RedactURL(rawURI)
	data, term, err := e.checkAndDownloadURI(ctx, rawURI, origin)
	if err != nil {
		if term {
			return err
		}
		notice := fmt.Sprintf("bundle URI %q unavailable: %s", redacted, urlpolicy.RedactInlineURLs(err.Error()))
		e.res.Notices = append(e.res.Notices, notice)
		e.res.Outcomes = append(e.res.Outcomes, BundleReceiptOutcome{
			URI:     redacted,
			Skipped: true,
			Notice:  notice,
		})
		return nil
	}

	if isBundleSignaturePrefix(data) {
		hdr, hErr := bundle.ReadHeader(ctx, bytes.NewReader(data), bundle.ReadHeaderOptions{
			ExpectedFormat: e.format,
			Bounds:         e.opts.HeaderBounds,
		})
		if hErr != nil {
			if errors.Is(hErr, object.ErrFormatMismatch) || isTerminalBootstrapError(ctx, hErr) {
				return hErr
			}
			notice := fmt.Sprintf("invalid bundle at %q: %s", redacted, urlpolicy.RedactInlineURLs(hErr.Error()))
			e.res.Notices = append(e.res.Notices, notice)
			e.res.Outcomes = append(e.res.Outcomes, BundleReceiptOutcome{
				URI:     redacted,
				Skipped: true,
				Notice:  notice,
			})
			return nil
		}
		item := &downloadedBundleItem{
			id:       "explicit",
			redacted: redacted,
			hdr:      hdr,
			rawBytes: data,
		}
		applied, termErr := e.tryApplyBundleItem(ctx, item)
		if termErr != nil {
			return termErr
		}
		if !applied && item.missingErr != nil {
			notice := fmt.Sprintf("bundle %q unsatisfied prerequisites (%d missing)", redacted, len(item.missingErr.MissingIDs))
			e.res.Notices = append(e.res.Notices, notice)
			e.res.Outcomes = append(e.res.Outcomes, BundleReceiptOutcome{
				ID:       item.id,
				URI:      redacted,
				Deferred: true,
				Notice:   notice,
			})
		}
		return nil
	}

	// Config-format bundle list!
	list, lErr := bundle.ParseListConfig(rawURI, data)
	if lErr != nil {
		if isTerminalBootstrapError(ctx, lErr) {
			return lErr
		}
		notice := fmt.Sprintf("invalid bundle list at %q: %s", redacted, urlpolicy.RedactInlineURLs(lErr.Error()))
		e.res.Notices = append(e.res.Notices, notice)
		e.res.Outcomes = append(e.res.Outcomes, BundleReceiptOutcome{
			URI:     redacted,
			Skipped: true,
			Notice:  notice,
		})
		return nil
	}
	if !list.Usable() {
		notice := fmt.Sprintf("skipped unusable bundle list at %q: %s", redacted, cmp.Or(strings.Join(list.InvalidNotes, "; "), "unsupported version or mode"))
		e.res.Notices = append(e.res.Notices, notice)
		e.res.Outcomes = append(e.res.Outcomes, BundleReceiptOutcome{
			URI:     redacted,
			Skipped: true,
			Notice:  notice,
		})
		return nil
	}
	childOrigin := urlpolicy.Origin{
		Kind:   urlpolicy.OriginBundleURI,
		Source: "bundle-list",
		Base:   rawURI,
	}
	return e.executeParsedList(ctx, list, childOrigin, 1, true)
}

func (e *bundleBootstrapEngine) executeParsedList(
	ctx context.Context,
	list bundle.List,
	origin urlpolicy.Origin,
	depth int,
	explicitCreationTokenURI bool,
) error {
	if depth > e.opts.MaxNestingDepth {
		return newBootstrapBoundExhaustedError(
			"list",
			urlpolicy.RedactURL(origin.Base),
			"MaxNestingDepth exceeded",
			CarrierLimitRedirects,
			int64(e.opts.MaxNestingDepth),
			int64(depth),
		)
	}

	if list.Heuristic == bundle.HeuristicCreationToken {
		return e.executeCreationTokenList(ctx, list, origin, explicitCreationTokenURI)
	}

	// Non-heuristic `all` or `any` mode!
	var downloaded []*downloadedBundleItem
	if err := e.collectModeBundles(ctx, list, origin, depth, &downloaded); err != nil {
		return err
	}

	// Apply downloaded bundles whose prerequisites are held, repeating while progress occurs!
	for {
		progress := false
		for _, item := range downloaded {
			if item.applied || item.failed {
				continue
			}
			applied, termErr := e.tryApplyBundleItem(ctx, item)
			if termErr != nil {
				return termErr
			}
			if applied {
				progress = true
			}
		}
		if !progress {
			break
		}
	}

	for _, item := range downloaded {
		if !item.applied && !item.failed {
			notice := fmt.Sprintf("bundle %q (%s) unsatisfied prerequisites", item.id, item.redacted)
			e.res.Notices = append(e.res.Notices, notice)
			e.res.Outcomes = append(e.res.Outcomes, BundleReceiptOutcome{
				ID:       item.id,
				URI:      item.redacted,
				Deferred: true,
				Notice:   notice,
			})
		}
	}
	return nil
}

func (e *bundleBootstrapEngine) collectModeBundles(
	ctx context.Context,
	list bundle.List,
	origin urlpolicy.Origin,
	depth int,
	downloaded *[]*downloadedBundleItem,
) error {
	if depth > e.opts.MaxNestingDepth {
		return newBootstrapBoundExhaustedError(
			"list",
			urlpolicy.RedactURL(origin.Base),
			"MaxNestingDepth exceeded",
			CarrierLimitRedirects,
			int64(e.opts.MaxNestingDepth),
			int64(depth),
		)
	}

	for _, ent := range list.Entries {
		targetURI := bundle.ResolveRelativeBundleURI(list.BaseURI, ent.URI)
		redacted := urlpolicy.RedactURL(targetURI)
		entryOrigin := urlpolicy.ResolvePreservingOrigin(
			urlpolicy.URLCheckRequest{Target: origin.Base, Origin: origin},
			targetURI,
		).Origin

		data, term, err := e.checkAndDownloadURI(ctx, targetURI, entryOrigin)
		if err != nil {
			if term {
				return err
			}
			notice := fmt.Sprintf("bundle %q (%s) unavailable: %s", ent.ID, redacted, urlpolicy.RedactInlineURLs(err.Error()))
			e.res.Notices = append(e.res.Notices, notice)
			e.res.Outcomes = append(e.res.Outcomes, BundleReceiptOutcome{
				ID:      ent.ID,
				URI:     redacted,
				Skipped: true,
				Notice:  notice,
			})
			continue
		}

		if isBundleSignaturePrefix(data) {
			hdr, hErr := bundle.ReadHeader(ctx, bytes.NewReader(data), bundle.ReadHeaderOptions{
				ExpectedFormat: e.format,
				Bounds:         e.opts.HeaderBounds,
			})
			if hErr != nil {
				if errors.Is(hErr, object.ErrFormatMismatch) || isTerminalBootstrapError(ctx, hErr) {
					return hErr
				}
				notice := fmt.Sprintf("bundle %q (%s) invalid header: %s", ent.ID, redacted, urlpolicy.RedactInlineURLs(hErr.Error()))
				e.res.Notices = append(e.res.Notices, notice)
				e.res.Outcomes = append(e.res.Outcomes, BundleReceiptOutcome{
					ID:      ent.ID,
					URI:     redacted,
					Skipped: true,
					Notice:  notice,
				})
				continue
			}
			*downloaded = append(*downloaded, &downloadedBundleItem{
				id:       ent.ID,
				redacted: redacted,
				token:    ent.CreationToken,
				hasToken: ent.HasCreationToken,
				hdr:      hdr,
				rawBytes: data,
			})
			if list.Mode == bundle.ListModeAny {
				// stop downloading alternatives after first successful download in `any` mode!
				break
			}
			continue
		}

		// Nested list allowed in non-creationToken mode!
		nested, nErr := bundle.ParseListConfig(targetURI, data)
		if nErr != nil || !nested.Usable() {
			if isTerminalBootstrapError(ctx, nErr) {
				return nErr
			}
			reason := strings.Join(nested.InvalidNotes, "; ")
			if nErr != nil {
				reason = nErr.Error()
			}
			notice := fmt.Sprintf("nested bundle list %q (%s) unusable: %s", ent.ID, redacted, urlpolicy.RedactInlineURLs(reason))
			e.res.Notices = append(e.res.Notices, notice)
			e.res.Outcomes = append(e.res.Outcomes, BundleReceiptOutcome{
				ID:      ent.ID,
				URI:     redacted,
				Skipped: true,
				Notice:  notice,
			})
			continue
		}
		beforeLen := len(*downloaded)
		nestedOrigin := urlpolicy.Origin{
			Kind:   urlpolicy.OriginBundleURI,
			Source: "bundle-list",
			Base:   targetURI,
		}
		if err := e.collectModeBundles(ctx, nested, nestedOrigin, depth+1, downloaded); err != nil {
			return err
		}
		if list.Mode == bundle.ListModeAny && len(*downloaded) > beforeLen {
			break
		}
	}
	return nil
}

// executeCreationTokenList applies creation-token bundle lists:
//   - Considers entries with HasCreationToken in decreasing CreationToken order strictly above SavedCreationToken.
//   - Performs zero downloads when all tokens are <= SavedCreationToken.
//   - Requires bundle payloads rather than nested lists.
//   - Attempts older bundles when newer prerequisites are unavailable, and after a successful application retries pending newer bundles.
//   - Proposes fetch.bundleCreationToken (and fetch.bundleURI for an explicit URI) only when traversal completes with all needed pending bundles applied.
func (e *bundleBootstrapEngine) executeCreationTokenList(
	ctx context.Context,
	list bundle.List,
	origin urlpolicy.Origin,
	explicitURI bool,
) error {
	var candidates []bundle.ListEntry
	for _, ent := range list.Entries {
		if !ent.HasCreationToken {
			continue
		}
		if savedTok, ok := e.opts.SavedCreationToken.Get(); ok && ent.CreationToken <= savedTok {
			continue
		}
		candidates = append(candidates, ent)
	}
	if len(candidates) == 0 {
		// All tokens are <= saved token: zero downloads!
		return nil
	}

	// Sort in strictly descending CreationToken order.
	slices.SortFunc(candidates, func(a, b bundle.ListEntry) int {
		if a.CreationToken != b.CreationToken {
			if a.CreationToken > b.CreationToken {
				return -1
			}
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})

	pending := make([]*downloadedBundleItem, 0)
	var maxAppliedToken uint64
	hadFailure := false

	retryPendingNewer := func() error {
		for {
			progressed := false
			// Retry from oldest pending toward newest so chains apply cleanly!
			for i := len(pending) - 1; i >= 0; i-- {
				p := pending[i]
				if p.applied || p.failed {
					continue
				}
				applied, termErr := e.tryApplyBundleItem(ctx, p)
				if termErr != nil {
					return termErr
				}
				if p.failed {
					hadFailure = true
				}
				if applied {
					progressed = true
					if p.token > maxAppliedToken {
						maxAppliedToken = p.token
					}
				}
			}
			if !progressed {
				return nil
			}
		}
	}

	for _, ent := range candidates {
		targetURI := bundle.ResolveRelativeBundleURI(list.BaseURI, ent.URI)
		redacted := urlpolicy.RedactURL(targetURI)
		entryOrigin := urlpolicy.ResolvePreservingOrigin(
			urlpolicy.URLCheckRequest{Target: origin.Base, Origin: origin},
			targetURI,
		).Origin

		data, term, err := e.checkAndDownloadURI(ctx, targetURI, entryOrigin)
		if err != nil {
			if term {
				return err
			}
			hadFailure = true
			notice := fmt.Sprintf("creationToken bundle %q (%s) unavailable: %s", ent.ID, redacted, urlpolicy.RedactInlineURLs(err.Error()))
			e.res.Notices = append(e.res.Notices, notice)
			e.res.Outcomes = append(e.res.Outcomes, BundleReceiptOutcome{
				ID:            ent.ID,
				URI:           redacted,
				CreationToken: ent.CreationToken,
				HasToken:      true,
				Skipped:       true,
				Notice:        notice,
			})
			continue
		}

		// require bundle payloads rather than nested lists!
		if !isBundleSignaturePrefix(data) {
			hadFailure = true
			notice := fmt.Sprintf("creationToken entry %q (%s) is not a bundle payload (nested lists forbidden in creationToken mode)", ent.ID, redacted)
			e.res.Notices = append(e.res.Notices, notice)
			e.res.Outcomes = append(e.res.Outcomes, BundleReceiptOutcome{
				ID:            ent.ID,
				URI:           redacted,
				CreationToken: ent.CreationToken,
				HasToken:      true,
				Skipped:       true,
				Notice:        notice,
			})
			continue
		}

		hdr, hErr := bundle.ReadHeader(ctx, bytes.NewReader(data), bundle.ReadHeaderOptions{
			ExpectedFormat: e.format,
			Bounds:         e.opts.HeaderBounds,
		})
		if hErr != nil {
			if errors.Is(hErr, object.ErrFormatMismatch) || isTerminalBootstrapError(ctx, hErr) {
				return hErr
			}
			hadFailure = true
			notice := fmt.Sprintf("creationToken bundle %q (%s) invalid header: %s", ent.ID, redacted, urlpolicy.RedactInlineURLs(hErr.Error()))
			e.res.Notices = append(e.res.Notices, notice)
			e.res.Outcomes = append(e.res.Outcomes, BundleReceiptOutcome{
				ID:            ent.ID,
				URI:           redacted,
				CreationToken: ent.CreationToken,
				HasToken:      true,
				Skipped:       true,
				Notice:        notice,
			})
			continue
		}

		item := &downloadedBundleItem{
			id:       ent.ID,
			redacted: redacted,
			token:    ent.CreationToken,
			hasToken: true,
			hdr:      hdr,
			rawBytes: data,
		}
		applied, termErr := e.tryApplyBundleItem(ctx, item)
		if termErr != nil {
			return termErr
		}
		if applied {
			if item.token > maxAppliedToken {
				maxAppliedToken = item.token
			}
			// Retry pending newer bundles!
			if err := retryPendingNewer(); err != nil {
				return err
			}
			allPendingSatisfied := true
			for _, p := range pending {
				if !p.applied {
					allPendingSatisfied = false
					break
				}
			}
			// Once the newest contiguous chain down to an already-held base is satisfied without prior skipped newer entries, stop downloading older bundles!
			if allPendingSatisfied && !hadFailure {
				break
			}
		} else if item.failed {
			hadFailure = true
		} else {
			pending = append(pending, item)
		}
	}

	for _, p := range pending {
		if !p.applied && !p.failed {
			hadFailure = true
			notice := fmt.Sprintf("creationToken bundle %q (%s) unsatisfied prerequisites", p.id, p.redacted)
			e.res.Notices = append(e.res.Notices, notice)
			e.res.Outcomes = append(e.res.Outcomes, BundleReceiptOutcome{
				ID:            p.id,
				URI:           p.redacted,
				CreationToken: p.token,
				HasToken:      true,
				Deferred:      true,
				Notice:        notice,
			})
		}
	}

	// Return a new maximum applied creationToken ONLY when traversal completed
	// without missing/failed newer bundles!
	if !hadFailure && maxAppliedToken > 0 {
		e.res.ProposedCreationToken = maxAppliedToken
		e.res.HasProposedCreationToken = true
		if explicitURI && e.opts.URI != "" {
			e.res.ProposedBundleURI = urlpolicy.RedactURL(e.opts.URI)
		}
	}
	return nil
}

func (e *bundleBootstrapEngine) tryApplyBundleItem(ctx context.Context, item *downloadedBundleItem) (bool, error) {
	uOpts := bundle.DefaultUnbundleOptions()
	uOpts.Format = e.format
	uOpts.HeaderBounds = e.opts.HeaderBounds
	uOpts.Objects = e.liveReader
	stageFmt := cmp.Or(e.format, item.hdr.Format, object.SHA1)
	stage := newInMemQuarantineStore(stageFmt)
	uOpts.Store = stage
	uOpts.FixThin = e.opts.Publisher != nil && len(item.hdr.Prerequisites) > 0
	uOpts.MaxPackBytes = e.opts.MaxPackBytes
	uOpts.MaxWholeObjectBytes = e.opts.MaxWholeObjectBytes
	uOpts.MaxDeltaResultBytes = e.opts.MaxDeltaResultBytes
	uOpts.MaxDeltaChainDepth = e.opts.MaxDeltaChainDepth
	uOpts.MaxWorkspaceBytes = e.opts.MaxWorkspaceBytes

	uRes, uErr := bundle.Unbundle(ctx, bytes.NewReader(item.rawBytes), uOpts)
	if uErr != nil {
		var preErr *bundle.PrerequisiteMissingError
		if errors.As(uErr, &preErr) {
			item.missingErr = preErr
			return false, nil
		}
		if errors.Is(uErr, object.ErrFormatMismatch) || isTerminalBootstrapError(ctx, uErr) {
			return false, uErr
		}
		var polErr *object.InvalidObjectError
		var stErr *object.StorageFailureError
		var capErr *object.CapabilityUnavailableError
		if errors.As(uErr, &polErr) || errors.As(uErr, &stErr) || errors.As(uErr, &capErr) {
			return false, uErr
		}
		notice := fmt.Sprintf("bundle %q (%s) unbundle failed: %s", item.id, item.redacted, urlpolicy.RedactInlineURLs(uErr.Error()))
		e.res.Notices = append(e.res.Notices, notice)
		e.res.Outcomes = append(e.res.Outcomes, BundleReceiptOutcome{
			ID:            item.id,
			URI:           item.redacted,
			CreationToken: item.token,
			HasToken:      item.hasToken,
			Skipped:       true,
			Notice:        notice,
		})
		item.failed = true
		return false, nil
	}

	if !e.format.Valid() && uRes.Header.Format.Valid() {
		e.format = uRes.Header.Format
		e.res.Format = uRes.Header.Format
	}

	// Publish staged objects into receiving store (`Publisher` or `Persister.Persist`) — receiver failures are TERMINAL!
	var stagedObjs []object.Object
	if err := stage.Each(ctx, func(id object.ID) error {
		o, oErr := stage.Object(ctx, id)
		if oErr != nil {
			return oErr
		}
		stagedObjs = append(stagedObjs, o)
		return nil
	}); err != nil {
		return false, err
	}

	entryIDs := make([]object.ID, len(uRes.Pack.Entries))
	for i, ent := range uRes.Pack.Entries {
		entryIDs[i] = ent.ID
	}

	effMarkPromisor := e.opts.FromPromisor || uRes.MarkPromisor
	if e.opts.EnableObjectCheck && len(entryIDs) > 0 {
		noFetchCtx := promisor.WithoutFetch(ctx)
		var obsBoundary []object.ID
		shSrc := e.opts.Shallow
		if shSrc == nil && e.opts.Objects != nil {
			if ss, ok := object.UnwrapAs[shallow.Source](e.opts.Objects); ok {
				shSrc = ss
			}
		}
		if shSrc == nil && e.opts.Persister != nil {
			if ss, ok := object.UnwrapAs[shallow.Source](e.opts.Persister); ok {
				shSrc = ss
			}
		}
		if shSrc != nil {
			sb, sbErr := shSrc.ShallowBoundary(noFetchCtx)
			if sbErr != nil {
				return false, sbErr
			}
			obsBoundary = object.NormalizeIDSet(sb)
		}
		var itemUnion object.Reader = stage
		if ov, ovErr := multi.NewStagingOverlay(
			stagingBaseAdapter{format: stageFmt, reader: e.liveReader, pers: stage},
			stage,
		); ovErr == nil {
			itemUnion = ov.View()
		}
		itemQuar := &FetchQuarantine{
			format:    stageFmt,
			staging:   stage,
			unionView: itemUnion,
		}
		chkFetchOpts := FetchOptions{
			Format:            stageFmt,
			Objects:           e.liveReader,
			Persister:         e.opts.Persister,
			Promisor:          e.opts.Promisor,
			EnableObjectCheck: true,
			ObjectCheck:       e.opts.ObjectCheck,
			Events:            e.opts.Events,
		}
		if chkErr := evaluateArrivedObjectCheck(noFetchCtx, stageFmt, chkFetchOpts, itemQuar, entryIDs, obsBoundary, effMarkPromisor); chkErr != nil {
			return false, chkErr
		}
	}

	rawPack := item.rawBytes[uRes.Header.HeaderBytes:]
	if len(uRes.Pack.FixedThinPack) > 0 {
		rawPack = uRes.Pack.FixedThinPack
	}

	usePublisher := e.opts.Publisher != nil && !effMarkPromisor && len(entryIDs) > 0 && (e.opts.KeepPack || len(entryIDs) >= e.opts.UnpackLimit)
	if usePublisher {
		pubRes, pubErr := publishRawVerifiedPack(ctx, e.format, e.opts.Publisher, rawPack, uRes.Pack)
		if pubErr != nil {
			return false, pubErr
		}
		if pubRes != "" {
			e.res.PublishedPackNames = append(e.res.PublishedPackNames, pubRes)
		}
	} else if effMarkPromisor && len(stagedObjs) > 0 {
		promStore := resolvePromisorStore(e.opts.Promisor, e.opts.Objects, e.opts.Persister)
		if promStore == nil {
			return false, &object.CapabilityUnavailableError{
				Capability: "promisor.Persister",
				Subject:    "BootstrapBundles",
			}
		}
		if pErr := promStore.PersistPromisor(ctx, stagedObjs...); pErr != nil {
			return false, pErr
		}
	} else if len(stagedObjs) > 0 {
		if e.opts.Persister == nil {
			return false, &object.CapabilityUnavailableError{
				Capability: "object.Persister",
				Subject:    "BootstrapBundles",
			}
		}
		if pErr := e.opts.Persister.Persist(ctx, stagedObjs...); pErr != nil {
			return false, pErr
		}
	}

	if len(stagedObjs) > 0 {
		_ = e.installedMem.Persist(ctx, stagedObjs...)
	}

	var heads []NamedTip
	for _, h := range uRes.Header.Heads {
		var rName reference.Name
		if n, nErr := reference.NewName(h.Name); nErr == nil {
			rName = n
		}
		tip := NamedTip{Name: rName, ID: h.ID}
		heads = append(heads, tip)
		e.res.AppliedHeads = append(e.res.AppliedHeads, tip)
	}

	e.res.Receipts = append(e.res.Receipts, PackReceiptRecord{
		Checksum:        uRes.Pack.PackChecksum,
		EntryCount:      len(uRes.Pack.Entries),
		EntryIDs:        entryIDs,
		ExternalBaseIDs: slices.Clone(uRes.Pack.ExternalBaseIDs),
		BytesConsumed:   uRes.Pack.ConsumedBytes,
	})
	e.res.Outcomes = append(e.res.Outcomes, BundleReceiptOutcome{
		ID:            item.id,
		URI:           item.redacted,
		CreationToken: item.token,
		HasToken:      item.hasToken,
		Applied:       true,
		PackChecksum:  uRes.Pack.PackChecksum,
		ObjectCount:   len(uRes.Pack.Entries),
		FilterSpec:    uRes.FilterSpec,
		MarkPromisor:  uRes.MarkPromisor,
		Heads:         heads,
	})

	item.applied = true
	item.missingErr = nil
	return true, nil
}

func publishRawVerifiedPack(
	ctx context.Context,
	_ object.Format,
	pub pack.IndexedPackPublisher,
	rawPack []byte,
	ing pack.IngestResult,
) (string, error) {
	idxEntries := pack.IndexEntriesFromReceived(ing.Entries)
	return pub.PublishPack(ctx, rawPack, idxEntries, ing.PackChecksum, pack.DefaultPublishOptions())
}

func toBundleList(resp BundleURIResponse, baseURI string) bundle.List {
	out := bundle.List{
		BaseURI:     baseURI,
		Version:     resp.Version,
		HasVersion:  resp.HasVersion,
		SupportedV1: resp.SupportedV1,
		Mode:        bundle.ListMode(cmp.Or(string(resp.Mode), string(bundle.ListModeAll))),
		HasMode:     resp.Mode != "",
		Heuristic:   resp.Heuristic,
		Entries:     make([]bundle.ListEntry, len(resp.Bundles)),
	}
	for i, e := range resp.Bundles {
		out.Entries[i] = bundle.ListEntry{
			ID:               e.ID,
			URI:              bundle.ResolveRelativeBundleURI(baseURI, e.URI),
			CreationToken:    e.CreationToken,
			HasCreationToken: e.HasCreationToken,
		}
	}
	return out
}

func resolveBundleURIScheme(raw string) (string, error) {
	addr, err := ParseAddress(raw)
	if err != nil {
		return "", err
	}
	return addr.PolicyScheme(), nil
}

func extractExplicitURLScheme(raw string) string {
	if idx := strings.Index(raw, "://"); idx > 0 {
		return strings.ToLower(raw[:idx])
	}
	return ""
}

func convOriginURI(conv Conversation) string {
	if conv == nil {
		return ""
	}
	return conv.Metadata().Destination
}

func roundTripV2BundleURI(
	ctx context.Context,
	sess *openV2Session,
	serverOpts []string,
	wireLim WireLimits,
) (BundleURIResponse, error) {
	cmdReq := V2CommandRequest{
		Command: "bundle-uri",
		Format:  sess.format,
	}
	if len(serverOpts) > 0 && sess.adv.Capabilities.Has("server-option") {
		cmdReq.ServerOptions = slices.Clone(serverOpts)
	}
	if sess.conv.Kind() == ConversationStateless {
		var reqBuf bytes.Buffer
		pw, err := NewProtocolWriter(&reqBuf, ServiceUploadPack, opt.Of(ProtocolV2), "bundle-uri", wireLim)
		if err != nil {
			return BundleURIResponse{}, err
		}
		if err := WriteV2CommandRequest(ctx, pw, cmdReq, sess.adv.Capabilities, wireLim); err != nil {
			return BundleURIResponse{}, err
		}
		respRC, err := sess.conv.Round(ctx, NewBytesRoundRequest("bundle-uri", reqBuf.Bytes(), false))
		if err != nil {
			return BundleURIResponse{}, err
		}
		defer func() { _ = respRC.Close() }()
		pr, err := NewProtocolReader(respRC, ServiceUploadPack, opt.Of(ProtocolV2), "bundle-uri", wireLim)
		if err != nil {
			return BundleURIResponse{}, err
		}
		return ReadV2BundleURIReply(ctx, pr, wireLim)
	}
	if err := WriteV2CommandRequest(ctx, sess.pw, cmdReq, sess.adv.Capabilities, wireLim); err != nil {
		return BundleURIResponse{}, err
	}
	return ReadV2BundleURIReply(ctx, sess.pr, wireLim)
}

func runFetchBundleBootstrap(
	ctx context.Context,
	format object.Format,
	uri string,
	advList *BundleURIResponse,
	fetchOpts *FetchOptions,
) (BundleBootstrapResult, error) {
	bOpts := BundleBootstrapOptions{
		Opener:              fetchOpts.BundleOpener,
		Format:              format,
		Objects:             fetchOpts.Objects,
		Persister:           fetchOpts.Persister,
		Publisher:           fetchOpts.Publisher,
		Shallow:             fetchOpts.Shallow,
		Promisor:            fetchOpts.Promisor,
		FromPromisor:        fetchOpts.FromPromisor,
		EnableObjectCheck:   fetchOpts.EnableObjectCheck,
		ObjectCheck:         fetchOpts.ObjectCheck,
		SavedCreationToken:  fetchOpts.SavedBundleCreationToken,
		KeepPack:            fetchOpts.KeepPack,
		UnpackLimit:         fetchOpts.UnpackLimit,
		URLPolicy:           fetchOpts.BundleURLPolicy,
		SchemePolicy:        fetchOpts.BundleSchemePolicy,
		MaxNestingDepth:     fetchOpts.BundleMaxNestingDepth,
		MaxBundles:          fetchOpts.BundleMaxBundles,
		MaxAggregateBytes:   fetchOpts.BundleMaxAggregateBytes,
		HeaderBounds:        fetchOpts.BundleHeaderBounds,
		MaxPackBytes:        fetchOpts.MaxPackBytes,
		MaxWholeObjectBytes: fetchOpts.MaxWholeObjectBytes,
		MaxDeltaResultBytes: fetchOpts.MaxDeltaResultBytes,
		MaxDeltaChainDepth:  fetchOpts.MaxDeltaChainDepth,
		MaxWorkspaceBytes:   fetchOpts.MaxWorkspaceBytes,
		Bounds:              fetchOpts.BundleCarrierBounds,
		Events:              fetchOpts.Events,
	}
	if advList != nil {
		bOpts.BaseURI = uri
		bOpts.AdvertisedList = advList
	} else {
		bOpts.URI = uri
	}

	bootRes, err := BootstrapBundles(ctx, bOpts)
	if len(bootRes.AppliedHeads) > 0 {
		fetchOpts.LocalTips = append(slices.Clone(fetchOpts.LocalTips), bootRes.AppliedHeads...)
	}
	return bootRes, err
}

// --- Read-Only Bundle Peer ---

// BundleStreamOpener opens a fresh read stream for a single Git bundle source.
type BundleStreamOpener interface {
	OpenBundleStream(ctx context.Context) (io.ReadCloser, error)
}

// BundleStreamOpenerFunc adapts a plain function to [BundleStreamOpener].
type BundleStreamOpenerFunc func(ctx context.Context) (io.ReadCloser, error)

// OpenBundleStream invokes f(ctx), returning [*CarrierFailureError] when f is nil.
func (f BundleStreamOpenerFunc) OpenBundleStream(ctx context.Context) (io.ReadCloser, error) {
	if ctx == nil {
		panic("transport: nil context.Context in BundleStreamOpenerFunc.OpenBundleStream is misuse")
	}
	if f == nil {
		return nil, NewCarrierFailureError("bundle", ConversationUnknown, "open", "", "nil BundleStreamOpenerFunc", nil)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx)
}

func hasBundleStreamOpener(o BundleStreamOpener) bool {
	if o == nil {
		return false
	}
	if fn, ok := o.(BundleStreamOpenerFunc); ok && fn == nil {
		return false
	}
	return true
}

// BundlePeerOptions configures [OpenBundlePeer] over a [BundleStreamOpener]
// using plain scalar fields paired with [DefaultBundlePeerOptions].
type BundlePeerOptions struct {
	URI          string
	Opener       BundleStreamOpener
	Format       object.Format
	HeaderBounds bundle.HeaderBounds
	Events       EventSink
}

// DefaultBundlePeerOptions returns standard [BundlePeerOptions].
func DefaultBundlePeerOptions() BundlePeerOptions {
	return BundlePeerOptions{
		HeaderBounds: bundle.DefaultHeaderBounds(),
	}
}

type bundlePeer struct {
	opts   BundlePeerOptions
	hdr    bundle.Header
	closed atomic.Bool
}

// OpenBundlePeer opens a read-only [Peer] backed by a v2 or v3 Git bundle
// stream, reading its header for `ListRefs` / `Lookup` / `Each`, executing
// `Fetch` via [bundle.Unbundle], and refusing `Push` as [*CarrierFailureError].
func OpenBundlePeer(ctx context.Context, opts BundlePeerOptions) (Peer, error) {
	if ctx == nil {
		panic("transport: nil context.Context in OpenBundlePeer is misuse")
	}
	if !hasBundleStreamOpener(opts.Opener) {
		return nil, &InvalidClientRequestError{
			Op:     "OpenBundlePeer",
			Field:  "Opener",
			Reason: "OpenBundlePeer requires a non-nil BundleStreamOpener",
		}
	}
	if err := bundle.ValidateHeaderBounds(opts.HeaderBounds); err != nil {
		return nil, &InvalidClientRequestError{
			Op:     "OpenBundlePeer",
			Field:  "HeaderBounds",
			Reason: err.Error(),
			Cause:  err,
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	rc, err := opts.Opener.OpenBundleStream(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()

	hdr, err := bundle.ReadHeader(ctx, rc, bundle.ReadHeaderOptions{
		ExpectedFormat: opts.Format,
		Bounds:         opts.HeaderBounds,
	})
	if err != nil {
		return nil, err
	}
	return &bundlePeer{
		opts: opts,
		hdr:  hdr,
	}, nil
}

func (p *bundlePeer) checkOpen() error {
	if p == nil || p.closed.Load() {
		uri := ""
		if p != nil {
			uri = p.opts.URI
		}
		return NewCarrierFailureError("bundle", ConversationUnknown, "open", uri, "peer is closed", nil)
	}
	return nil
}

func (p *bundlePeer) Format() object.Format {
	if p == nil {
		return object.FormatUnset
	}
	return p.hdr.Format
}

func (p *bundlePeer) Close() error {
	if p != nil {
		p.closed.Store(true)
	}
	return nil
}

func (p *bundlePeer) ListRefs(ctx context.Context, listOpts ListRefsOptions) (ListResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in BundlePeer.ListRefs is misuse")
	}
	svc, err := preflightListRefsOptions("ListRefs", ServiceUploadPack, listOpts)
	if err != nil {
		return ListResult{Service: svc}, err
	}
	if err := p.checkOpen(); err != nil {
		return ListResult{Service: svc}, err
	}
	if svc == ServiceReceivePack {
		return ListResult{Service: svc}, NewCarrierFailureError("bundle", ConversationUnknown, "push", p.opts.URI, bundle.RefusePush().Error(), bundle.RefusePush())
	}
	if len(listOpts.ServerOptions) > 0 {
		return ListResult{Service: svc}, &CapabilityMissingError{
			Service: svc,
			Phase:   "list-refs",
			Feature: "server-option",
			Reason:  "bundle remote does not support server options",
		}
	}
	if err := ctx.Err(); err != nil {
		return ListResult{Service: svc}, err
	}
	var refs []ServedRef
	for _, h := range p.hdr.Heads {
		if !matchesAnyRefPrefix(h.Name, listOpts.RefPrefixes) {
			continue
		}
		rName, nErr := reference.NewName(h.Name)
		if nErr != nil {
			continue
		}
		refs = append(refs, ServedRef{
			Name: rName,
			ID:   h.ID,
		})
	}
	return ListResult{
		Recognition: RecognitionPresent,
		Mode:        TransferModeLocal,
		Service:     ServiceUploadPack,
		Format:      p.hdr.Format,
		Refs:        refs,
	}, nil
}

func (p *bundlePeer) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if ctx == nil {
		panic("transport: nil context.Context in BundlePeer.Lookup is misuse")
	}
	if err := p.checkOpen(); err != nil {
		return reference.Value{}, err
	}
	if err := ctx.Err(); err != nil {
		return reference.Value{}, err
	}
	for _, h := range p.hdr.Heads {
		if h.Name == name.String() {
			return reference.NewDirect(h.ID)
		}
	}
	return reference.Value{}, &reference.NotExistError{Name: name}
}

func (p *bundlePeer) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if ctx == nil {
		panic("transport: nil context.Context in BundlePeer.Each is misuse")
	}
	if fn == nil {
		panic("transport: nil callback in BundlePeer.Each is misuse")
	}
	if err := p.checkOpen(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, h := range p.hdr.Heads {
		if !strings.HasPrefix(h.Name, prefix) {
			continue
		}
		rName, nErr := reference.NewName(h.Name)
		if nErr != nil {
			continue
		}
		val, vErr := reference.NewDirect(h.ID)
		if vErr != nil {
			continue
		}
		if err := fn(reference.Ref{Name: h.Name, ValidName: rName, Value: val}); err != nil {
			return err
		}
	}
	return nil
}

func (p *bundlePeer) ObjectInfo(ctx context.Context, opts ObjectInfoOptions) (ObjectInfoResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in BundlePeer.ObjectInfo is misuse")
	}
	if err := preflightObjectInfoOptions("ObjectInfo", p.hdr.Format, opts); err != nil {
		return ObjectInfoResult{}, err
	}
	if err := p.checkOpen(); err != nil {
		return ObjectInfoResult{}, err
	}
	return ObjectInfoResult{}, &CapabilityMissingError{
		Service: ServiceUploadPack,
		Phase:   "object-info",
		Feature: "object-info",
		Reason:  "bundle remote does not support protocol v2 object-info",
	}
}

func (p *bundlePeer) Push(ctx context.Context, opts PushOptions) (PushResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in BundlePeer.Push is misuse")
	}
	if _, err := preflightPushOptions(p.hdr.Format, opts); err != nil {
		return PushResult{}, err
	}
	if err := p.checkOpen(); err != nil {
		return PushResult{}, err
	}
	bErr := bundle.RefusePush()
	return PushResult{}, NewCarrierFailureError("bundle", ConversationUnknown, "push", p.opts.URI, bErr.Error(), bErr)
}

func (p *bundlePeer) Fetch(ctx context.Context, opts FetchOptions) (FetchResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in BundlePeer.Fetch is misuse")
	}
	resolvedFmt, err := preflightFetchOptions(p.hdr.Format, opts)
	if err != nil {
		return FetchResult{}, err
	}
	if err := p.checkOpen(); err != nil {
		return FetchResult{}, err
	}
	// bundle fetch MUST NOT accept shallow negotiation parameters!
	_, hasExplicitDepth := effectiveClientDepthSpec(opts)
	if hasExplicitDepth || opts.Unshallow {
		return FetchResult{}, &CapabilityMissingError{
			Service: ServiceUploadPack,
			Phase:   "fetch",
			Feature: "shallow",
			Reason:  "bundle remote does not accept shallow or deepen parameters",
		}
	}
	if len(opts.WantRefs) > 0 {
		return FetchResult{}, &CapabilityMissingError{
			Service: ServiceUploadPack,
			Phase:   "fetch",
			Feature: "want-ref",
			Reason:  "bundle remote does not support server-time want-ref resolution",
		}
	}
	if opts.FilterSpec != "" {
		return FetchResult{}, &CapabilityMissingError{
			Service: ServiceUploadPack,
			Phase:   "fetch",
			Feature: "filter",
			Reason:  "bundle remote does not negotiate request-time object filters",
		}
	}
	if len(opts.ServerOptions) > 0 {
		return FetchResult{}, &CapabilityMissingError{
			Service: ServiceUploadPack,
			Phase:   "fetch",
			Feature: "server-option",
			Reason:  "bundle remote does not support server options",
		}
	}
	if err := ctx.Err(); err != nil {
		return FetchResult{}, err
	}

	noFetchCtx := promisor.WithoutFetch(ctx)
	obsBoundary, shErr := readObservedShallowBoundary(noFetchCtx, opts)
	if shErr != nil {
		return FetchResult{}, shErr
	}
	quar, qErr := openOrReuseFetchQuarantine(noFetchCtx, resolvedFmt, opts, obsBoundary)
	if qErr != nil {
		return FetchResult{}, qErr
	}
	discardOwned := func() {
		if opts.Quarantine == nil {
			_ = quar.Discard()
		}
	}

	rc, err := p.opts.Opener.OpenBundleStream(ctx)
	if err != nil {
		discardOwned()
		return FetchResult{}, err
	}
	maxBundleStream := opts.MaxPackBytes + uint64(max(0, p.opts.HeaderBounds.MaxHeaderBytes))
	var streamBuf bytes.Buffer
	var readChunk [32 * 1024]byte
	for {
		if err := ctx.Err(); err != nil {
			_ = rc.Close()
			discardOwned()
			return FetchResult{}, err
		}
		n, rErr := rc.Read(readChunk[:])
		if n > 0 {
			if uint64(streamBuf.Len()+n) > maxBundleStream {
				_ = rc.Close()
				discardOwned()
				return FetchResult{Format: resolvedFmt}, &bundle.InvalidBundleError{
					Offset: int64(streamBuf.Len() + n),
					Field:  "MaxPackBytes",
					Reason: fmt.Sprintf("bundle stream exceeds MaxPackBytes (%d)", opts.MaxPackBytes),
				}
			}
			_, _ = streamBuf.Write(readChunk[:n])
		}
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			_ = rc.Close()
			discardOwned()
			return FetchResult{Format: resolvedFmt}, rErr
		}
	}
	_ = rc.Close()
	rawBundleBytes := streamBuf.Bytes()

	uOpts := bundle.DefaultUnbundleOptions()
	uOpts.Format = resolvedFmt
	uOpts.HeaderBounds = p.opts.HeaderBounds
	uOpts.Objects = quar.unionView
	uOpts.Store = quar.staging
	uOpts.FixThin = opts.Publisher != nil && len(p.hdr.Prerequisites) > 0
	uOpts.MaxPackBytes = opts.MaxPackBytes
	uOpts.MaxWholeObjectBytes = opts.MaxWholeObjectBytes
	uOpts.MaxDeltaResultBytes = opts.MaxDeltaResultBytes
	uOpts.MaxDeltaChainDepth = opts.MaxDeltaChainDepth
	uOpts.MaxWorkspaceBytes = opts.MaxWorkspaceBytes

	uRes, err := bundle.Unbundle(ctx, bytes.NewReader(rawBundleBytes), uOpts)
	if err != nil {
		discardOwned()
		return FetchResult{Format: resolvedFmt}, err
	}

	entryIDs := make([]object.ID, len(uRes.Pack.Entries))
	idxEntries := make([]pack.IndexEntry, len(uRes.Pack.Entries))
	for i, e := range uRes.Pack.Entries {
		entryIDs[i] = e.ID
		idxEntries[i] = pack.IndexEntry{
			ID:       e.ID,
			Offset:   e.Offset,
			CRC32:    e.CRC32,
			HasCRC32: true,
		}
	}

	// Verify all requested WantIDs are satisfied!
	var missingWants []object.ID
	for _, wid := range opts.WantIDs {
		has, hErr := hasInUnion(noFetchCtx, quar.unionView, wid)
		if hErr != nil {
			discardOwned()
			return FetchResult{Format: resolvedFmt}, hErr
		}
		if !has {
			missingWants = append(missingWants, wid)
		}
	}
	if len(missingWants) > 0 {
		discardOwned()
		return FetchResult{Format: resolvedFmt}, &FetchIncompleteError{
			Phase:        "fetch",
			MissingWants: object.NormalizeIDSet(missingWants),
			Reason:       "bundle did not satisfy all requested WantIDs",
		}
	}

	effMarkPromisor := opts.FromPromisor || uRes.MarkPromisor
	if opts.EnableObjectCheck && len(entryIDs) > 0 {
		if chkErr := evaluateArrivedObjectCheck(noFetchCtx, resolvedFmt, opts, quar, entryIDs, obsBoundary, effMarkPromisor); chkErr != nil {
			discardOwned()
			return FetchResult{Format: resolvedFmt}, chkErr
		}
	}

	rawPack := rawBundleBytes[uRes.Header.HeaderBytes:]
	if len(uRes.Pack.FixedThinPack) > 0 {
		rawPack = uRes.Pack.FixedThinPack
	}
	receipt := PackReceiptRecord{
		Checksum:        uRes.Pack.PackChecksum,
		EntryCount:      len(uRes.Pack.Entries),
		EntryIDs:        entryIDs,
		ExternalBaseIDs: slices.Clone(uRes.Pack.ExternalBaseIDs),
		BytesConsumed:   uRes.Pack.ConsumedBytes,
		PackSource:      bytes.NewReader(rawPack),
		PackSize:        int64(len(rawPack)),
		IndexEntries:    idxEntries,
	}

	listRes, _ := p.ListRefs(ctx, DefaultListRefsOptions())
	res := FetchResult{
		Mode:               TransferModeLocal,
		Format:             resolvedFmt,
		Listing:            listRes,
		RequestedWantIDs:   slices.Clone(opts.WantIDs),
		ResolvedWants:      slices.Clone(opts.WantIDs),
		ObtainedIDs:        entryIDs,
		AdmittedIDs:        entryIDs,
		OriginalFilterSpec: uRes.FilterSpec,
		ResolvedFilterSpec: uRes.FilterSpec,
		MarkPromisor:       effMarkPromisor,
		PromisorRemote:     opts.PromisorRemoteName,
		Receipts:           []PackReceiptRecord{receipt},
	}

	quar.mu.Lock()
	quar.admittedIDs = appendUniqueIDs(quar.admittedIDs, entryIDs)
	quar.receipts = append(quar.receipts, receipt)
	if opts.PromisorRemoteName != "" {
		quar.promisorRemote = opts.PromisorRemoteName
	}
	if uRes.FilterSpec != "" {
		quar.originalFilterSpec = uRes.FilterSpec
		quar.resolvedFilterSpec = uRes.FilterSpec
	}
	quar.markPromisor = quar.markPromisor || effMarkPromisor
	isOwned := quar.owned
	if opts.UnpromotedDelivery || !isOwned {
		quar.owned = false
	}
	quar.mu.Unlock()

	if opts.UnpromotedDelivery || !isOwned {
		res.Quarantine = quar
		return res, nil
	}

	pubErr := PromoteFetchQuarantine(noFetchCtx, quar, PromoteQuarantineOptions{
		Persister:      opts.Persister,
		Publisher:      opts.Publisher,
		Shallow:        opts.Shallow,
		Promisor:       opts.Promisor,
		KeepPack:       opts.KeepPack,
		UnpackLimit:    opts.UnpackLimit,
		AllowWholePack: true,
	}, &res)
	_ = quar.Discard()
	if pubErr != nil {
		return res, pubErr
	}
	return res, nil
}
