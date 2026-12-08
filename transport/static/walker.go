package static

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/loose"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// AlternateEntry represents one decoded alternate repository base URL from
// `objects/info/http-alternates` or `objects/info/alternates`.
type AlternateEntry struct {
	BaseURL string
	Scheme  string
	RawLine string
}

// ResolveRelativeAlternate resolves a `../` or `/`-rooted alternate entry
// ending in `objects` against repoBaseURL, preserving Git's exact concatenation
// rule (`../` drops the first `../` without modifying repoBaseURL, removes one
// path component per further `../` while retaining its preceding `/`,
// concatenates without inserting a separator, and strips the terminal `objects`
// suffix).
func ResolveRelativeAlternate(repoBaseURL, entry string) (string, bool) {
	base := strings.TrimRight(repoBaseURL, "/")
	colonSS := strings.Index(base, "://")
	if colonSS <= 0 {
		return "", false
	}
	authStart := colonSS + 3
	if authStart >= len(base) {
		return "", false
	}

	var prefix string
	var rest string
	switch {
	case strings.HasPrefix(entry, "/"):
		slashAfterAuth := strings.IndexByte(base[authStart:], '/')
		if slashAfterAuth >= 0 {
			prefix = base[:authStart+slashAfterAuth]
		} else {
			prefix = base
		}
		rest = entry

	case strings.HasPrefix(entry, "../"):
		// Drop the first leading "../" without changing base!
		rem := entry[3:]
		serverLen := len(base)
		for strings.HasPrefix(rem, "../") {
			for {
				serverLen--
				if serverLen == 0 || base[serverLen-1] == '/' {
					break
				}
			}
			rem = rem[3:]
		}
		// Reject if traversal stripped into or removed the authority (`scheme://host`).
		if serverLen <= authStart {
			return "", false
		}
		prefix = base[:serverLen]
		rest = rem

	default:
		return "", false
	}

	target := prefix + rest
	if !strings.HasSuffix(target, "objects") {
		return "", false
	}
	altBase := strings.TrimSuffix(target, "objects")
	return altBase, true
}

// DecodeAlternates decodes LF-terminated alternate object-store entries from r
// (`objects/info/http-alternates` when isHTTPAlternates is true, or
// `objects/info/alternates` when false) under bounds.
func DecodeAlternates(
	ctx context.Context,
	r io.Reader,
	repoBaseURL string,
	isHTTPAlternates bool,
	bounds DecodeBounds,
) (entries []AlternateEntry, notices []string, err error) {
	if ctx == nil {
		panic("transport/static: nil context.Context in DecodeAlternates is misuse")
	}
	if r == nil {
		panic("transport/static: nil io.Reader in DecodeAlternates is misuse")
	}
	if err := validateDecodeBounds(bounds); err != nil {
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}

	fileName := "objects/info/alternates"
	if isHTTPAlternates {
		fileName = "objects/info/http-alternates"
	}
	data, err := readBounded(ctx, r, fileName, bounds.MaxBytes)
	if err != nil {
		return nil, nil, err
	}
	if len(data) == 0 {
		return nil, nil, nil
	}

	lineCount := 0
	recordCount := 0

	for pos := 0; pos < len(data); {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		lineOffset := int64(pos)
		nlRel := bytes.IndexByte(data[pos:], '\n')
		if nlRel < 0 {
			// Only LF-terminated entries are considered.
			unterm := string(data[pos:])
			if strings.TrimSpace(unterm) != "" {
				notices = append(notices, fmt.Sprintf("ignored unterminated alternate entry in %s", fileName))
			}
			break
		}
		lineCount++
		if lineCount > bounds.MaxLines {
			return nil, nil, &CorruptError{
				File:   fileName,
				Offset: lineOffset,
				Field:  "MaxLines",
				Reason: fmt.Sprintf("alternates exceeds MaxLines (%d)", bounds.MaxLines),
			}
		}

		rawLine := string(data[pos : pos+nlRel])
		pos += nlRel + 1

		if rawLine == "" || strings.HasPrefix(rawLine, "#") {
			continue
		}
		if strings.IndexByte(rawLine, 0) >= 0 {
			notices = append(notices, fmt.Sprintf("ignored NUL-containing alternate entry in %s", fileName))
			continue
		}

		var altBase string
		var ok bool
		switch {
		case strings.HasPrefix(rawLine, "/") || strings.HasPrefix(rawLine, "../"):
			altBase, ok = ResolveRelativeAlternate(repoBaseURL, rawLine)
		case isHTTPAlternates && strings.Contains(rawLine, "://"):
			if strings.HasSuffix(rawLine, "objects") {
				cand := strings.TrimSuffix(rawLine, "objects")
				u, uErr := url.Parse(cand)
				if uErr == nil && u.Host != "" && u.RawQuery == "" && u.Fragment == "" {
					sc := strings.ToLower(u.Scheme)
					if sc == "http" || sc == "https" || sc == "ftp" || sc == "ftps" {
						altBase = cand
						ok = true
					}
				}
			}
		}

		if !ok {
			notices = append(notices, fmt.Sprintf("ignored inadmissible alternate entry %q in %s", urlpolicy.RedactInlineURLs(rawLine), fileName))
			continue
		}

		u, uErr := url.Parse(altBase)
		if uErr != nil || u.Host == "" {
			notices = append(notices, fmt.Sprintf("ignored malformed alternate URL in %s", fileName))
			continue
		}
		recordCount++
		if recordCount > bounds.MaxRecords {
			return nil, nil, &CorruptError{
				File:   fileName,
				Offset: lineOffset,
				Field:  "MaxRecords",
				Reason: fmt.Sprintf("alternates exceeds MaxRecords (%d)", bounds.MaxRecords),
			}
		}
		entries = append(entries, AlternateEntry{
			BaseURL: altBase,
			Scheme:  strings.ToLower(u.Scheme),
			RawLine: urlpolicy.RedactInlineURLs(rawLine),
		})
	}
	return entries, notices, nil
}

// Alternates returns the admitted alternate repository roots of v in
// lookup order alongside any non-terminal candidate failures.
func (v *View) Alternates(ctx context.Context) ([]AlternateTree, []CandidateFailure, error) {
	if ctx == nil {
		panic("static: nil context.Context in View.Alternates is misuse")
	}
	if v == nil {
		return nil, nil, nil
	}
	alts, fails, err := v.ensureAlternates(ctx)
	if err != nil {
		return nil, fails, err
	}
	out := make([]AlternateTree, len(alts))
	for i, a := range alts {
		out[i] = AlternateTree{
			Destination: a.redactedURL,
			Tree:        a.tree,
		}
	}
	return out, fails, nil
}

func (v *View) ensureAlternates(ctx context.Context) ([]*alternateRoot, []CandidateFailure, error) {
	if v.openOpts.AlternateOpener == nil || v.baseURL == "" {
		return nil, nil, nil
	}
	if fn, ok := v.openOpts.AlternateOpener.(AlternateOpenerFunc); ok && fn == nil {
		return nil, nil, nil
	}

	v.altMu.Lock()
	if v.altsLoaded {
		out := slices.Clone(v.alternates)
		v.altMu.Unlock()
		return out, nil, nil
	}
	v.altMu.Unlock()

	var failures []CandidateFailure
	var rawData []byte
	var isHTTPAlt bool
	var containingFile string

	// read objects/info/http-alternates first, falling back to
	// objects/info/alternates when absent, empty, or unavailable (while policy
	// refusal, cancellation, and exhausted bounds remain terminal).
	httpAltBytes, hErr := v.readObserved(ctx, "objects/info/http-alternates")
	if hErr != nil {
		if isTerminalReadError(ctx, hErr) {
			return nil, nil, hErr
		}
		if !errors.Is(hErr, ErrNoEntry) {
			failures = append(failures, CandidateFailure{Root: v.redactedURL, Path: "objects/info/http-alternates", Err: hErr})
		}
	}
	if hErr == nil && len(httpAltBytes) > 0 {
		rawData = httpAltBytes
		isHTTPAlt = true
		containingFile = "objects/info/http-alternates"
	} else {
		altBytes, aErr := v.readObserved(ctx, "objects/info/alternates")
		if aErr != nil {
			if isTerminalReadError(ctx, aErr) {
				return nil, nil, aErr
			}
			if !errors.Is(aErr, ErrNoEntry) {
				failures = append(failures, CandidateFailure{Root: v.redactedURL, Path: "objects/info/alternates", Err: aErr})
			}
		} else if len(altBytes) > 0 {
			rawData = altBytes
			isHTTPAlt = false
			containingFile = "objects/info/alternates"
		}
	}

	if len(rawData) == 0 {
		v.altMu.Lock()
		v.altsLoaded = true
		v.altMu.Unlock()
		return nil, failures, nil
	}

	entries, notices, decErr := DecodeAlternates(ctx, bytes.NewReader(rawData), v.baseURL, isHTTPAlt, v.bounds)
	if decErr != nil {
		return nil, nil, decErr
	}
	for _, n := range notices {
		emitStaticEvent(v.openOpts.Events, Event{
			Kind:        EventAlternateNotice,
			Operation:   "fetch",
			Phase:       "alternates",
			Destination: v.redactedURL,
			Path:        containingFile,
			Notice:      n,
		})
	}

	seenRoots := map[string]bool{
		normalizeRootDedupKey(v.baseURL): true,
	}
	var admitted []*alternateRoot
	for _, ent := range entries {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		cleanCand := strings.TrimRight(ent.BaseURL, "/")
		dedupKey := normalizeRootDedupKey(cleanCand)
		if seenRoots[dedupKey] {
			continue
		}

		// 1. Require RedirectMode == RedirectAlways (otherwise skip with notice!).
		if v.openOpts.RedirectMode != transport.RedirectAlways {
			emitStaticEvent(v.openOpts.Events, Event{
				Kind:        EventAlternateNotice,
				Operation:   "fetch",
				Phase:       "alternates",
				Destination: urlpolicy.RedactURL(cleanCand),
				Path:        containingFile,
				Notice:      "skipped alternate because RedirectMode is not always",
			})
			continue
		}
		// 2. Require enabled non-user-initiated scheme (otherwise skip with notice!).
		if !v.openOpts.AllowedSchemes.Allows(ent.Scheme, true) {
			emitStaticEvent(v.openOpts.Events, Event{
				Kind:        EventAlternateNotice,
				Operation:   "fetch",
				Phase:       "alternates",
				Destination: urlpolicy.RedactURL(cleanCand),
				Path:        containingFile,
				Notice:      fmt.Sprintf("skipped alternate because scheme %q is disabled", ent.Scheme),
			})
			continue
		}
		// 3. Require URLPolicy acceptance BEFORE contact (denial returns ErrURLRefused!).
		origin := urlpolicy.Origin{
			Kind:   urlpolicy.OriginAlternates,
			Source: containingFile,
			Base:   v.baseURL,
		}
		if err := urlpolicy.Check(ctx, v.openOpts.URLPolicy, urlpolicy.URLCheckRequest{
			Target: cleanCand,
			Origin: origin,
		}); err != nil {
			return nil, nil, err
		}

		if len(admitted)+1 > v.openOpts.MaxAlternates {
			return nil, nil, &CarrierFailureError{
				Operation:   "fetch",
				Phase:       "alternates",
				Destination: v.redactedURL,
				Path:        containingFile,
				Bound:       "MaxAlternates",
				Limit:       int64(v.openOpts.MaxAlternates),
				Observed:    int64(len(admitted) + 1),
			}
		}

		altTree, oErr := v.openOpts.AlternateOpener.OpenAlternate(ctx, cleanCand, origin)
		if oErr != nil {
			if isTerminalReadError(ctx, oErr) {
				return nil, nil, oErr
			}
			failures = append(failures, CandidateFailure{Root: urlpolicy.RedactURL(cleanCand), Path: containingFile, Err: oErr})
			continue
		}
		seenRoots[dedupKey] = true
		admitted = append(admitted, &alternateRoot{
			baseURL:     cleanCand,
			redactedURL: urlpolicy.RedactURL(cleanCand),
			tree:        altTree,
			cachedIdx:   make(map[string]cachedPackIndex),
			cachedPacks: make(map[string]*pack.IndexedPack),
		})
	}

	v.altMu.Lock()
	if !v.altsLoaded {
		v.altsLoaded = true
		v.alternates = admitted
	}
	out := slices.Clone(v.alternates)
	v.altMu.Unlock()
	return out, failures, nil
}

func normalizeRootDedupKey(raw string) string {
	trimmed := strings.TrimRight(raw, "/")
	u, err := url.Parse(trimmed)
	if err != nil {
		return trimmed
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.User = nil
	return strings.TrimRight(u.String(), "/")
}

// PackReceipt records one verified remote `.pack` ingested into the receiving
// quarantine store during [Fetch].
type PackReceipt struct {
	Root          string
	PackName      string
	PackChecksum  object.ID
	ConsumedBytes uint64
	ObjectCount   int
}

// AlternateTree identifies one admitted alternate repository root and its
// confined [PathReader] returned by [FetchSource.Alternates].
type AlternateTree struct {
	Destination string
	Tree        PathReader
}

// FetchSource supplies the repository format, primary confined [PathReader],
// and admitted alternate roots traversed by [Fetch], satisfied implicitly by
// [*View].
type FetchSource interface {
	Format() object.Format
	Destination() string
	Tree() PathReader
	Alternates(ctx context.Context) ([]AlternateTree, []CandidateFailure, error)
}

// Quarantine manages isolated staging, union read-back, atomic publication,
// and discard of objects acquired during [Fetch], satisfied implicitly by
// `*multi.StagingOverlay`.
type Quarantine interface {
	View() object.Store
	StagingStore() object.Store
	Commit(ctx context.Context) error
	Discard()
}

// FetchOptions configures static object acquisition and quarantine publication
// via [Fetch] using plain scalar fields paired with [DefaultFetchOptions].
type FetchOptions struct {
	View             FetchSource
	Format           object.Format
	Wants            []object.ID
	WantRefs         []reference.Name
	Refetch          bool
	Depth            int
	DeepenSince      bool
	DeepenNot        bool
	Shallow          []object.ID
	FilterSpec       string
	ServerOptions    []string
	Quarantine       Quarantine
	RetainQuarantine bool
	Validator        object.Validator
	Bounds           Bounds
	Events           EventSink
}

// DefaultFetchOptions returns standard [FetchOptions] with [DefaultBounds].
func DefaultFetchOptions() FetchOptions {
	return FetchOptions{
		Bounds: DefaultBounds(),
	}
}

// FetchResult reports the static delivery mode, obtained and already-held IDs,
// verified pack receipts, candidate failures that were recovered via fallback,
// and quarantine publication state produced by [Fetch].
type FetchResult struct {
	StaticDelivery    bool
	Format            object.Format
	ObtainedIDs       []object.ID
	HeldIDs           []object.ID
	PackReceipts      []PackReceipt
	CandidateFailures []CandidateFailure
	Published         bool
	Quarantine        Quarantine
}

// Fetch walks every wanted object (including raw storage-format object IDs
// whether or not advertised), acquiring missing loose objects and verified
// packs across the original and admitted alternate roots into a single
// [Quarantine], completing link closure of any extra pack entries through the
// same walker before publication, and publishing or returning the quarantine
// store without writing local references.
func Fetch(ctx context.Context, opts FetchOptions) (FetchResult, error) {
	if ctx == nil {
		panic("transport/static: nil context.Context in Fetch is misuse")
	}

	// 1. Check for a closed receiving quarantine store first.
	checkCtx := context.Background()
	var quarView object.Store
	if opts.Quarantine != nil {
		quarView = opts.Quarantine.View()
		if quarView != nil {
			if err := quarView.Persist(checkCtx); err != nil {
				return FetchResult{StaticDelivery: true}, err
			}
		}
	}

	// 2. Known format mismatch NEXT!
	var expectedFmt object.Format
	if opts.Format != object.FormatUnset {
		if !opts.Format.Valid() {
			return FetchResult{StaticDelivery: true}, &InvalidOptionsError{
				Field:  "Format",
				Value:  opts.Format.String(),
				Reason: "unknown object format",
			}
		}
		expectedFmt = opts.Format
	}
	if quarView != nil && quarView.Format().Valid() {
		if expectedFmt.Valid() && expectedFmt != quarView.Format() {
			return FetchResult{StaticDelivery: true}, &object.FormatMismatchError{Expected: expectedFmt, Actual: quarView.Format()}
		}
		expectedFmt = quarView.Format()
	}
	if opts.View != nil && opts.View.Format().Valid() {
		if expectedFmt.Valid() && expectedFmt != opts.View.Format() {
			return FetchResult{StaticDelivery: true}, &object.FormatMismatchError{Expected: expectedFmt, Actual: opts.View.Format()}
		}
		expectedFmt = opts.View.Format()
	}
	for _, wid := range opts.Wants {
		if wid.IsSet() && expectedFmt.Valid() && wid.Format() != expectedFmt {
			return FetchResult{StaticDelivery: true}, &object.FormatMismatchError{Expected: expectedFmt, Actual: wid.Format(), ID: wid}
		}
	}

	// 3. Invalid static options / invalid client request NEXT!
	if err := ValidateBounds(opts.Bounds); err != nil {
		return FetchResult{StaticDelivery: true}, err
	}
	if opts.Depth < 0 {
		return FetchResult{StaticDelivery: true}, &InvalidOptionsError{Field: "Depth", Value: fmt.Sprintf("%d", opts.Depth), Reason: "must be non-negative"}
	}
	if opts.View == nil || opts.View.Tree() == nil {
		return FetchResult{StaticDelivery: true}, &InvalidOptionsError{Field: "View", Reason: "Fetch requires a non-nil FetchSource"}
	}
	if opts.Quarantine == nil || quarView == nil || opts.Quarantine.StagingStore() == nil {
		return FetchResult{StaticDelivery: true}, &InvalidOptionsError{
			Field:  "Quarantine",
			Reason: "Fetch requires a non-nil Quarantine",
		}
	}
	for _, wid := range opts.Wants {
		if !wid.IsSet() || wid.IsNull() {
			return FetchResult{StaticDelivery: true}, &InvalidOptionsError{
				Field:  "Wants",
				Value:  wid.String(),
				Reason: "wanted object ID must be non-null",
			}
		}
	}

	destRedacted := urlpolicy.RedactURL(opts.View.Destination())

	// 4. Missing required capabilities NEXT!
	if opts.Depth > 0 || opts.DeepenSince || opts.DeepenNot || len(opts.Shallow) > 0 {
		return FetchResult{StaticDelivery: true}, &CapabilityMissingError{
			Operation:   "fetch",
			Destination: destRedacted,
			Feature:     "shallow",
			Reason:      "static transport does not support shallow or deepen requests",
		}
	}
	if opts.FilterSpec != "" {
		return FetchResult{StaticDelivery: true}, &CapabilityMissingError{
			Operation:   "fetch",
			Destination: destRedacted,
			Feature:     "filter",
			Reason:      "static transport does not support object filtering",
		}
	}
	if len(opts.ServerOptions) > 0 {
		return FetchResult{StaticDelivery: true}, &CapabilityMissingError{
			Operation:   "fetch",
			Destination: destRedacted,
			Feature:     "server-option",
			Reason:      "static transport does not support server options",
		}
	}
	if len(opts.WantRefs) > 0 {
		return FetchResult{StaticDelivery: true}, &CapabilityMissingError{
			Operation:   "fetch",
			Destination: destRedacted,
			Feature:     "want-ref",
			Reason:      "static transport does not support server-time want-ref resolution",
		}
	}

	// 5. Raised cancellation BEFORE contact!
	if err := ctx.Err(); err != nil {
		return FetchResult{StaticDelivery: true}, err
	}

	backingView, _ := opts.View.(*View)
	customSrc := false
	if backingView == nil {
		customSrc = true
		backingView = &View{
			tree:        opts.View.Tree(),
			redactedURL: destRedacted,
			format:      expectedFmt,
			bounds:      DefaultDecodeBounds(),
			cachedIdx:   make(map[string]cachedPackIndex),
			cachedPacks: make(map[string]*pack.IndexedPack),
		}
	}

	quarantine := opts.Quarantine
	noFetchCtx := promisor.WithoutFetch(ctx)
	w := &staticFetchWalker{
		src:             opts.View,
		customSrc:       customSrc,
		view:            backingView,
		format:          expectedFmt,
		refetch:         opts.Refetch,
		quarantine:      quarantine,
		staging:         quarantine.StagingStore(),
		union:           quarView,
		validator:       opts.Validator,
		bounds:          opts.Bounds,
		events:          opts.Events,
		obtainedSet:     make(map[object.ID]bool),
		heldSet:         make(map[object.ID]bool),
		closureVerified: make(map[object.ID]bool),
		ingestedPacks:   make(map[string]bool),
	}

	for _, wid := range opts.Wants {
		w.enqueue(wid, object.KindInvalid)
	}

	if err := w.drainQueue(noFetchCtx); err != nil {
		if !opts.RetainQuarantine {
			quarantine.Discard()
		}
		return w.partialResult(false, nil), err
	}

	// before publication, walk ALL objects in the quarantine staging store
	// (including extra objects received inside packs!) so any missing nonexempt
	// link targets of extra received pack objects are ALSO obtained through the
	// same bounded walker before publication!
	for {
		extraQueued := 0
		if err := w.staging.Each(noFetchCtx, func(id object.ID) error {
			if !w.closureVerified[id] {
				w.enqueue(id, object.KindInvalid)
				extraQueued++
			}
			return nil
		}); err != nil {
			if !opts.RetainQuarantine {
				quarantine.Discard()
			}
			return w.partialResult(false, nil), err
		}
		if extraQueued == 0 {
			break
		}
		if err := w.drainQueue(noFetchCtx); err != nil {
			if !opts.RetainQuarantine {
				quarantine.Discard()
			}
			return w.partialResult(false, nil), err
		}
	}

	if opts.RetainQuarantine {
		return w.partialResult(false, quarantine), nil
	}

	if err := quarantine.Commit(noFetchCtx); err != nil {
		quarantine.Discard()
		return w.partialResult(false, nil), err
	}
	return w.partialResult(true, nil), nil
}

type walkItem struct {
	id           object.ID
	expectedKind object.Kind
}

type staticFetchWalker struct {
	src             FetchSource
	customSrc       bool
	customAlts      []*alternateRoot
	customAltsReady bool
	view            *View
	format          object.Format
	refetch         bool
	quarantine      Quarantine
	staging         object.Store
	union           object.Store
	validator       object.Validator
	bounds          Bounds
	events          EventSink
	queue           []walkItem
	obtainedIDs     []object.ID
	obtainedSet     map[object.ID]bool
	heldIDs         []object.ID
	heldSet         map[object.ID]bool
	closureVerified map[object.ID]bool
	ingestedPacks   map[string]bool
	packReceipts    []PackReceipt
	failures        []CandidateFailure
}

func (w *staticFetchWalker) loadAlternates(noFetchCtx context.Context) ([]*alternateRoot, []CandidateFailure, error) {
	if !w.customSrc {
		return w.view.ensureAlternates(noFetchCtx)
	}
	if w.customAltsReady {
		return w.customAlts, nil, nil
	}
	alts, fails, err := w.src.Alternates(noFetchCtx)
	if err != nil {
		return nil, fails, err
	}
	roots := make([]*alternateRoot, 0, len(alts))
	for _, a := range alts {
		if a.Tree == nil {
			continue
		}
		roots = append(roots, &alternateRoot{
			redactedURL: urlpolicy.RedactURL(a.Destination),
			tree:        a.Tree,
			cachedIdx:   make(map[string]cachedPackIndex),
			cachedPacks: make(map[string]*pack.IndexedPack),
		})
	}
	w.customAlts = roots
	w.customAltsReady = true
	return roots, fails, nil
}

func (w *staticFetchWalker) partialResult(published bool, q Quarantine) FetchResult {
	obt := slices.Clone(w.obtainedIDs)
	object.SortIDs(obt)
	held := slices.Clone(w.heldIDs)
	object.SortIDs(held)
	return FetchResult{
		StaticDelivery:    true,
		Format:            w.format,
		ObtainedIDs:       obt,
		HeldIDs:           held,
		PackReceipts:      slices.Clone(w.packReceipts),
		CandidateFailures: slices.Clone(w.failures),
		Published:         published,
		Quarantine:        q,
	}
}

func (w *staticFetchWalker) enqueue(id object.ID, expectedKind object.Kind) {
	if !id.IsSet() || id.IsNull() {
		return
	}
	w.queue = append(w.queue, walkItem{id: id, expectedKind: expectedKind})
}

func (w *staticFetchWalker) drainQueue(noFetchCtx context.Context) error {
	visiting := make(map[object.ID]bool)
	for len(w.queue) > 0 {
		if err := noFetchCtx.Err(); err != nil {
			return err
		}
		item := w.queue[0]
		w.queue = w.queue[1:]

		obj, err := w.ensureObjectPresent(noFetchCtx, item.id)
		if err != nil {
			return err
		}
		if item.expectedKind.Valid() && obj.Kind() != item.expectedKind {
			return &object.UnexpectedObjectTypeError{
				ID:       item.id,
				Expected: item.expectedKind,
				Actual:   obj.Kind(),
			}
		}
		if w.closureVerified[item.id] || visiting[item.id] {
			continue
		}
		visiting[item.id] = true
		emitStaticEvent(w.events, Event{
			Kind:        EventObjectWalked,
			Operation:   "fetch",
			Phase:       "walk",
			Destination: w.view.redactedURL,
			ID:          item.id,
		})

		if err := w.enqueueLinks(noFetchCtx, obj); err != nil {
			return err
		}
		w.closureVerified[item.id] = true
	}
	return nil
}

func (w *staticFetchWalker) ensureObjectPresent(noFetchCtx context.Context, id object.ID) (object.Object, error) {
	// 1. Check quarantine staging store first.
	if stHas, sErr := w.staging.Has(noFetchCtx, id); sErr != nil {
		return nil, sErr
	} else if stHas {
		return w.union.Object(noFetchCtx, id)
	}

	// 2. When !Refetch, check Quarantine's union view (whose base store is queried
	// with promisor fetching suppressed since stHas was false).
	if !w.refetch {
		bObj, bErr := w.union.Object(noFetchCtx, id)
		if bErr == nil {
			if !w.heldSet[id] {
				w.heldSet[id] = true
				w.heldIDs = append(w.heldIDs, id)
			}
			return bObj, nil
		}
		if !errors.Is(bErr, object.ErrNotFound) && !errors.Is(bErr, promisor.ErrPromised) {
			return nil, bErr
		}
	}

	// 3. Acquire from remote roots into quarantine!
	if err := w.acquireRemoteObject(noFetchCtx, id); err != nil {
		return nil, err
	}
	return w.union.Object(noFetchCtx, id)
}

func (w *staticFetchWalker) acquireRemoteObject(noFetchCtx context.Context, id object.ID) error {
	var localFails []CandidateFailure
	relLoose, err := loose.RelativePath(id)
	if err != nil {
		return err
	}
	loosePath := "objects/" + relLoose

	// 1. Original loose root.
	if ok, termErr := w.tryAcquireLoose(noFetchCtx, w.view.tree, w.view.redactedURL, loosePath, id, &localFails); ok || termErr != nil {
		w.failures = append(w.failures, localFails...)
		return termErr
	}

	// 2. Admitted alternate loose roots.
	alts, altFails, altTermErr := w.loadAlternates(noFetchCtx)
	if altTermErr != nil {
		return altTermErr
	}
	localFails = append(localFails, altFails...)
	for _, alt := range alts {
		if ok, termErr := w.tryAcquireLoose(noFetchCtx, alt.tree, alt.redactedURL, loosePath, id, &localFails); ok || termErr != nil {
			w.failures = append(w.failures, localFails...)
			return termErr
		}
	}

	// 3. Original advertised packs.
	if ok, termErr := w.tryAcquireFromPacks(noFetchCtx, nil, id, &localFails); ok || termErr != nil {
		w.failures = append(w.failures, localFails...)
		return termErr
	}

	// 4. Admitted alternate advertised packs.
	for _, alt := range alts {
		if ok, termErr := w.tryAcquireFromPacks(noFetchCtx, alt, id, &localFails); ok || termErr != nil {
			w.failures = append(w.failures, localFails...)
			return termErr
		}
	}

	w.failures = append(w.failures, localFails...)
	if len(localFails) > 0 {
		return &FetchIncompleteError{
			ID:         id,
			Candidates: localFails,
		}
	}
	return &object.MissingObjectError{ID: id}
}

func (w *staticFetchWalker) tryAcquireLoose(
	noFetchCtx context.Context,
	tree PathReader,
	rootLabel string,
	loosePath string,
	id object.ID,
	localFails *[]CandidateFailure,
) (bool, error) {
	looseBytes, lErr := w.view.readObservedFrom(noFetchCtx, tree, rootLabel, loosePath)
	switch {
	case lErr == nil:
		obj, vErr := w.view.decodeAndVerifyLoose(noFetchCtx, loosePath, id, looseBytes)
		if vErr != nil {
			if isTerminalReadError(noFetchCtx, vErr) {
				return false, vErr
			}
			*localFails = append(*localFails, CandidateFailure{Root: rootLabel, Path: loosePath, Err: vErr})
			return false, nil
		}
		if w.validator != nil {
			if valErr := w.validator.ValidateObject(noFetchCtx, obj); valErr != nil {
				return false, valErr
			}
		}
		// Receiver storage failures MUST remain terminal!
		if pErr := w.staging.Persist(noFetchCtx, obj); pErr != nil {
			return false, pErr
		}
		if !w.obtainedSet[id] {
			w.obtainedSet[id] = true
			w.obtainedIDs = append(w.obtainedIDs, id)
		}
		emitStaticEvent(w.events, Event{
			Kind:        EventObjectObtained,
			Operation:   "fetch",
			Phase:       "loose",
			Destination: rootLabel,
			Path:        loosePath,
			ID:          id,
		})
		return true, nil

	case errors.Is(lErr, ErrNoEntry):
		return false, nil

	default:
		if isTerminalReadError(noFetchCtx, lErr) {
			return false, lErr
		}
		*localFails = append(*localFails, CandidateFailure{Root: rootLabel, Path: loosePath, Err: lErr})
		return false, nil
	}
}

func (w *staticFetchWalker) tryAcquireFromPacks(
	noFetchCtx context.Context,
	alt *alternateRoot,
	id object.ID,
	localFails *[]CandidateFailure,
) (bool, error) {
	rootLabel := w.view.redactedURL
	tree := w.view.tree
	if alt != nil {
		rootLabel = alt.redactedURL
		tree = alt.tree
	}

	packNames, ipFail, termErr := w.view.ensureRootInfoPacks(noFetchCtx, alt)
	if termErr != nil {
		return false, termErr
	}
	if ipFail != nil {
		*localFails = append(*localFails, *ipFail)
	}

	for _, packName := range packNames {
		if err := noFetchCtx.Err(); err != nil {
			return false, err
		}
		stem := strings.TrimSuffix(packName, ".pack")
		idxPath := "objects/pack/" + stem + ".idx"
		packPath := "objects/pack/" + packName
		packKey := rootLabel + "|" + packName

		if w.ingestedPacks[packKey] {
			if has, _ := w.staging.Has(noFetchCtx, id); has {
				return true, nil
			}
			continue
		}

		idxInfo, idxFail, idxTermErr := w.view.ensureRootPackIndex(noFetchCtx, alt, packName, idxPath)
		if idxTermErr != nil {
			return false, idxTermErr
		}
		if idxFail != nil {
			*localFails = append(*localFails, *idxFail)
			continue
		}

		if _, _, present := idxInfo.idx.Lookup(id); !present {
			continue
		}

		packBytes, pErr := w.view.readObservedFrom(noFetchCtx, tree, rootLabel, packPath)
		if pErr != nil {
			if isTerminalReadError(noFetchCtx, pErr) {
				return false, pErr
			}
			*localFails = append(*localFails, CandidateFailure{Root: rootLabel, Path: packPath, Pack: packName, Err: pErr})
			continue
		}

		// Validate index + pack association BEFORE ingesting into quarantine so failed
		// candidate bytes NEVER enter StagingOverlay!
		nonNil := func(b []byte) []byte {
			if b == nil {
				return []byte{}
			}
			return b
		}
		var rep object.VerifyReport
		vErr := pack.VerifyPackfile(noFetchCtx, w.format, pack.VerifyInput{
			Stem:      stem,
			PackPath:  packPath,
			IdxPath:   idxPath,
			PackBytes: nonNil(packBytes),
			IdxBytes:  nonNil(idxInfo.idxBytes),
		}, &rep)
		if vErr != nil {
			if isTerminalReadError(noFetchCtx, vErr) {
				return false, vErr
			}
			cErr := &CorruptError{File: packPath, Field: "pack", Reason: vErr.Error(), Cause: vErr}
			*localFails = append(*localFails, CandidateFailure{Root: rootLabel, Path: packPath, Pack: packName, Err: cErr})
			continue
		}
		if !rep.OK() {
			var damaged object.VerificationFinding
			for _, f := range rep.Findings {
				if f.Status == object.StatusDamaged {
					damaged = f
					break
				}
			}
			cErr := &CorruptError{
				File:   cmp.Or(damaged.Path, packPath),
				Offset: int64(damaged.Offset),
				Field:  damaged.Check,
				Reason: damaged.Observed,
			}
			*localFails = append(*localFails, CandidateFailure{Root: rootLabel, Path: packPath, Pack: packName, Err: cErr})
			continue
		}

		// Ingest into a temporary batch collector first or directly into staging once
		// verified: VerifyPackfile already verified pack checksum, index association,
		// and entry CRCs; any Persister/Policy failure during pack.Ingest is a terminal
		// receiver failure!
		ingRes, ingErr := pack.Ingest(noFetchCtx, w.format, bytes.NewReader(packBytes), pack.IngestOptions{
			Store:               w.staging,
			BaseSource:          w.union,
			AllowThin:           true,
			RecordEntries:       true,
			Policy:              w.validator,
			MaxInputBytes:       uint64(w.bounds.MaxPackBytes),
			MaxWholeObjectBytes: uint64(w.bounds.MaxObjectBytes),
			MaxDeltaResultBytes: uint64(w.bounds.MaxObjectBytes),
			MaxDeltaChainDepth:  50,
			MaxWorkspaceBytes:   uint64(max(w.bounds.MaxPackBytes, w.bounds.MaxObjectBytes)),
		})
		if ingErr != nil {
			// Check whether failure was a receiver storage/policy error (terminal!) vs corrupt delta in candidate pack.
			var polErr *object.InvalidObjectError
			var stErr *object.StorageFailureError
			var capErr *object.CapabilityUnavailableError
			if errors.As(ingErr, &polErr) || errors.As(ingErr, &stErr) || errors.As(ingErr, &capErr) || isTerminalReadError(noFetchCtx, ingErr) {
				return false, ingErr
			}
			cErr := &CorruptError{File: packPath, Field: "ingest", Reason: ingErr.Error(), Cause: ingErr}
			*localFails = append(*localFails, CandidateFailure{Root: rootLabel, Path: packPath, Pack: packName, Err: cErr})
			continue
		}

		w.ingestedPacks[packKey] = true
		w.packReceipts = append(w.packReceipts, PackReceipt{
			Root:          rootLabel,
			PackName:      packName,
			PackChecksum:  ingRes.PackChecksum,
			ConsumedBytes: ingRes.ConsumedBytes,
			ObjectCount:   len(ingRes.Entries),
		})
		for _, ent := range ingRes.Entries {
			if !w.obtainedSet[ent.ID] {
				w.obtainedSet[ent.ID] = true
				w.obtainedIDs = append(w.obtainedIDs, ent.ID)
			}
		}
		if has, _ := w.staging.Has(noFetchCtx, id); has {
			emitStaticEvent(w.events, Event{
				Kind:        EventObjectObtained,
				Operation:   "fetch",
				Phase:       "pack",
				Destination: rootLabel,
				Path:        packPath,
				ID:          id,
			})
			return true, nil
		}
	}
	return false, nil
}

func (w *staticFetchWalker) enqueueLinks(noFetchCtx context.Context, obj object.Object) error {
	switch obj.Kind() {
	case object.KindCommit:
		// Parse raw commit wire headers so local shallow boundaries do not mask missing history!
		rawBytes, err := object.ReadAll(noFetchCtx, obj)
		if err != nil {
			return err
		}
		hdrs, _, _, err := object.InspectHeaders(rawBytes)
		if err != nil {
			return err
		}
		var hasTree bool
		for _, rh := range hdrs {
			switch rh.Name {
			case "tree":
				tid, pErr := object.ParseID(w.format, rh.Value)
				if pErr != nil || tid.IsNull() {
					return &object.MalformedObjectError{ID: obj.ID(), Field: "tree"}
				}
				hasTree = true
				w.enqueue(tid, object.KindTree)
			case "parent":
				pid, pErr := object.ParseID(w.format, rh.Value)
				if pErr != nil || pid.IsNull() {
					return &object.MalformedObjectError{ID: obj.ID(), Field: "parent"}
				}
				w.enqueue(pid, object.KindCommit)
			}
		}
		if !hasTree {
			return &object.MalformedObjectError{ID: obj.ID(), Field: "tree"}
		}

	case object.KindTree:
		tr, ok := obj.(object.Tree)
		if !ok {
			wrapped, wErr := object.NewLazyObject(obj.ID(), object.KindTree, obj, w.union)
			if wErr != nil {
				return wErr
			}
			tr = wrapped.(object.Tree)
		}
		entries, err := tr.Entries(noFetchCtx)
		if err != nil {
			return err
		}
		for _, ent := range entries {
			if ent.Mode() == object.ModeGitlink {
				continue
			}
			targetKind, ok := ent.Mode().TargetKind()
			if !ok {
				continue
			}
			w.enqueue(ent.TargetID(), targetKind)
		}

	case object.KindTag:
		tg, ok := obj.(object.Tag)
		if !ok {
			wrapped, wErr := object.NewLazyObject(obj.ID(), object.KindTag, obj, w.union)
			if wErr != nil {
				return wErr
			}
			tg = wrapped.(object.Tag)
		}
		tgt, err := tg.Target(noFetchCtx)
		if err != nil {
			return err
		}
		w.enqueue(tgt.ID(), tgt.Kind())
	}
	return nil
}
