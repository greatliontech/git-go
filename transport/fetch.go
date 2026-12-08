package transport

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/multi"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/transport/bundle"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

const (
	gitInfiniteDepth            = 2147483647
	initialHaveBatchSize        = 16
	streamHaveWindowCap         = 64
	statelessHaveBatchCap       = 4096
	defaultMaxUnproductiveHaves = 256
	maxSkipNegotiationStride    = 1 << 20
)

// Negotiator selects local commit object IDs to advertise as wire `have` lines
// during client fetch and push common-object negotiation.
type Negotiator interface {
	// KnownCommon records a commit known to be held by both client and server
	// (such as an advertised remote tip already present locally).
	KnownCommon(ctx context.Context, commit object.Commit) error
	// AddTip seeds a local commit tip for negotiation traversal.
	AddTip(ctx context.Context, commit object.Commit) error
	// Next returns the next candidate commit ID to emit as a wire `have`, or
	// (_, false, nil) when no further candidates remain.
	Next(ctx context.Context) (object.ID, bool, error)
	// Ack records a server `ACK` for id and reports whether id was already
	// known common and whether id was emitted by this negotiator.
	Ack(ctx context.Context, id object.ID) (wasCommon bool, recognized bool, err error)
	// RecordHaveSent informs the negotiator that commit was emitted directly
	// (for example via [FetchOptions.UnconditionalTips]) so its ancestry is
	// pruned and recognized on subsequent ACKs.
	RecordHaveSent(ctx context.Context, commit object.Commit) error
}

// NegotiatorFactory constructs a fresh [Negotiator] backed by objs for one
// negotiation session.
type NegotiatorFactory interface {
	NewNegotiator(objs object.Reader) Negotiator
}

// NegotiatorFactoryFunc adapts a plain function to [NegotiatorFactory].
type NegotiatorFactoryFunc func(objs object.Reader) Negotiator

// NewNegotiator invokes f(objs), returning nil when f is nil.
func (f NegotiatorFactoryFunc) NewNegotiator(objs object.Reader) Negotiator {
	if f == nil {
		return nil
	}
	return f(objs)
}

// NegotiationAlgorithm selects a built-in client `have` traversal strategy
// during fetch and push negotiation and satisfies [NegotiatorFactory].
type NegotiationAlgorithm uint8

const (
	// NegotiationConsecutive walks commit history consecutively when emitting have lines.
	NegotiationConsecutive NegotiationAlgorithm = 0
	// NegotiationSkipping advances commit traversal with exponentially growing skips.
	NegotiationSkipping NegotiationAlgorithm = 1
	// NegotiationNoop emits no have lines during fetch negotiation.
	NegotiationNoop NegotiationAlgorithm = 2
)

// Valid reports whether a is a defined [NegotiationAlgorithm] constant.
func (a NegotiationAlgorithm) Valid() bool {
	return a <= NegotiationNoop
}

// NewNegotiator returns a [Negotiator] implementing a over objs, or nil if a is
// not a defined [NegotiationAlgorithm] constant.
func (a NegotiationAlgorithm) NewNegotiator(objs object.Reader) Negotiator {
	switch a {
	case NegotiationConsecutive:
		return newConsecutiveNegotiator(objs)
	case NegotiationSkipping:
		return newSkippingNegotiator(objs)
	case NegotiationNoop:
		return newNoopNegotiator()
	default:
		return nil
	}
}

// String returns "consecutive", "skipping", or "noop".
func (a NegotiationAlgorithm) String() string {
	switch a {
	case NegotiationConsecutive:
		return "consecutive"
	case NegotiationSkipping:
		return "skipping"
	case NegotiationNoop:
		return "noop"
	default:
		return fmt.Sprintf("NegotiationAlgorithm(%d)", a)
	}
}

// FetchTagFollowMode selects whether protocol `include-tag` optimization is
// requested on fetch.
type FetchTagFollowMode uint8

const (
	// FetchTagsNone disables automatic include-tag negotiation.
	FetchTagsNone FetchTagFollowMode = 0
	// FetchTagsIncludeTag requests annotated tags pointing to fetched objects via include-tag.
	FetchTagsIncludeTag FetchTagFollowMode = 1
)

// Valid reports whether m is a defined [FetchTagFollowMode] constant.
func (m FetchTagFollowMode) Valid() bool {
	return m <= FetchTagsIncludeTag
}

// String returns "none" or "include-tag".
func (m FetchTagFollowMode) String() string {
	switch m {
	case FetchTagsNone:
		return "none"
	case FetchTagsIncludeTag:
		return "include-tag"
	default:
		return fmt.Sprintf("FetchTagFollowMode(%d)", m)
	}
}

// NamedTip associates an optional reference name with a locally held tip object
// ID for client negotiation seed traversal.
type NamedTip struct {
	Name reference.Name
	ID   object.ID
}

// PackReceiptRecord summarizes one incoming packfile ingested into the fetch
// quarantine store.
type PackReceiptRecord struct {
	Checksum        object.ID
	EntryCount      int
	EntryIDs        []object.ID
	ExternalBaseIDs []object.ID
	BytesConsumed   uint64
	PackSource      io.ReaderAt
	PackSize        int64
	IndexEntries    []pack.IndexEntry
}

// FetchQuarantine holds an unpromoted fetch quarantine store, union view, and
// shallow/promisor publication inputs returned by unpromoted delivery or
// supplied across multi-step remote fetch + tag backfill.
type FetchQuarantine struct {
	mu                  sync.Mutex
	format              object.Format
	baseObjects         object.Reader
	overlay             *multi.StagingOverlay
	staging             QuarantineStore
	unionView           object.Reader
	cleanup             QuarantineCleanupFunc
	observedBoundary    []object.ID
	replacementBoundary []object.ID
	boundaryChanged     bool
	hasBoundarySet      bool
	promisorRemote      string
	originalFilterSpec  string
	resolvedFilterSpec  string
	markPromisor        bool
	admittedIDs         []object.ID
	receipts            []PackReceiptRecord
	postPromote         []func(context.Context) error
	owned               bool
	closed              bool
}

// Format returns the hash format of q.
func (q *FetchQuarantine) Format() object.Format {
	if q == nil {
		return object.FormatUnset
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.format
}

// BaseObjects returns the base [object.Reader] underlying q.
func (q *FetchQuarantine) BaseObjects() object.Reader {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.baseObjects
}

// AttachCleanup chains fn onto q's resource-release callbacks so it runs when
// [FetchQuarantine.Discard] or [PromoteFetchQuarantine] closes q (or invokes fn
// immediately if q is already closed).
func (q *FetchQuarantine) AttachCleanup(fn QuarantineCleanupFunc) {
	if q == nil || fn == nil {
		return
	}
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		_ = fn()
		return
	}
	prev := q.cleanup
	if prev == nil {
		q.cleanup = fn
	} else {
		q.cleanup = func() error {
			return errors.Join(prev(), fn())
		}
	}
	q.mu.Unlock()
}

// AttachPostPromote registers a hook invoked by [PromoteFetchQuarantine] after
// staged objects and shallow boundaries are durable (and discarded without
// invocation when [FetchQuarantine.Discard] runs before promotion).
func (q *FetchQuarantine) AttachPostPromote(fn func(context.Context) error) {
	if q == nil || fn == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.closed {
		q.postPromote = append(q.postPromote, fn)
	}
}

// Staging returns the private [QuarantineStore] backing q.
func (q *FetchQuarantine) Staging() QuarantineStore {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.staging
}

// UnionView returns an [object.Reader] combining staged quarantine objects over
// the base object reader.
func (q *FetchQuarantine) UnionView() object.Reader {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.unionView
}

// ObservedBoundary returns a copy of the shallow boundary observed when q was opened.
func (q *FetchQuarantine) ObservedBoundary() []object.ID {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.Clone(q.observedBoundary)
}

// ReplacementBoundary returns a copy of the computed replacement shallow boundary.
func (q *FetchQuarantine) ReplacementBoundary() []object.ID {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.Clone(q.replacementBoundary)
}

// BoundaryChanged reports whether the replacement shallow boundary differs from
// the observed shallow boundary.
func (q *FetchQuarantine) BoundaryChanged() bool {
	if q == nil {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.boundaryChanged
}

// PromisorRemote returns the promisor remote provenance recorded on q.
func (q *FetchQuarantine) PromisorRemote() string {
	if q == nil {
		return ""
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.promisorRemote
}

// OriginalFilterSpec returns the caller-supplied object filter spelling on q.
func (q *FetchQuarantine) OriginalFilterSpec() string {
	if q == nil {
		return ""
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.originalFilterSpec
}

// ResolvedFilterSpec returns the effective wire object filter spelling on q.
func (q *FetchQuarantine) ResolvedFilterSpec() string {
	if q == nil {
		return ""
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.resolvedFilterSpec
}

// MarkPromisor reports whether objects promoted from q require promisor marking.
func (q *FetchQuarantine) MarkPromisor() bool {
	if q == nil {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.markPromisor
}

// AdmittedIDs returns a copy of the admitted object IDs staged in q.
func (q *FetchQuarantine) AdmittedIDs() []object.ID {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.Clone(q.admittedIDs)
}

// Receipts returns a copy of the pack receipt records ingested into q.
func (q *FetchQuarantine) Receipts() []PackReceiptRecord {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.Clone(q.receipts)
}

// StageObjects records verified objects backed by random-access readers into q's
// staging store without forcing eager full-payload buffering when q uses its
// built-in quarantine staging map.
func (q *FetchQuarantine) StageObjects(ctx context.Context, objs ...object.Object) error {
	if ctx == nil {
		panic("transport: nil context.Context in FetchQuarantine.StageObjects is misuse")
	}
	if q == nil || q.staging == nil {
		return &object.CapabilityUnavailableError{
			Capability: "QuarantineStore",
			Subject:    "FetchQuarantine.StageObjects",
		}
	}
	if mem, ok := q.staging.(*inMemQuarantineStore); ok {
		return mem.stageLazy(ctx, objs...)
	}
	return q.staging.Persist(ctx, objs...)
}

// IsClosed reports whether q has already been discarded or promoted.
func (q *FetchQuarantine) IsClosed() bool {
	if q == nil {
		return true
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.closed
}

// Discard releases any underlying quarantine staging resources without
// promoting staged objects into the receiving store.
func (q *FetchQuarantine) Discard() error {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	q.closed = true
	ov := q.overlay
	q.overlay = nil
	fn := q.cleanup
	q.cleanup = nil
	q.postPromote = nil
	q.mu.Unlock()

	if ov != nil {
		ov.Discard()
	}
	if fn != nil {
		return fn()
	}
	return nil
}

// OpenQuarantineOptions configures [OpenFetchQuarantine] over narrow base store
// capabilities paired with [DefaultOpenQuarantineOptions].
type OpenQuarantineOptions struct {
	Format    object.Format
	Objects   object.Reader
	Persister object.Persister
	Shallow   shallow.Source
	Opener    QuarantineOpener
}

// DefaultOpenQuarantineOptions returns zero-initialized [OpenQuarantineOptions].
func DefaultOpenQuarantineOptions() OpenQuarantineOptions {
	return OpenQuarantineOptions{}
}

// OpenFetchQuarantine opens an active, unpromoted [FetchQuarantine] layered
// over `opts.Objects` and recording the observed shallow boundary from
// `opts.Shallow` (or unwrapped `opts.Objects` / `opts.Persister`).
func OpenFetchQuarantine(ctx context.Context, opts OpenQuarantineOptions) (*FetchQuarantine, error) {
	if ctx == nil {
		panic("transport: nil context.Context in OpenFetchQuarantine is misuse")
	}
	format := opts.Format
	if !format.Valid() && opts.Objects != nil {
		if f, ok := object.UnwrapAs[object.Formatter](opts.Objects); ok {
			format = f.Format()
		}
	}
	if !format.Valid() && opts.Persister != nil {
		if f, ok := object.UnwrapAs[object.Formatter](opts.Persister); ok {
			format = f.Format()
		}
	}
	if !format.Valid() {
		return nil, &InvalidClientRequestError{
			Op:     "OpenFetchQuarantine",
			Field:  "Format",
			Reason: "object format must be SHA1 or SHA256",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	noFetchCtx := promisor.WithoutFetch(ctx)
	var observed []object.ID
	shSrc := opts.Shallow
	if shSrc == nil && opts.Objects != nil {
		if ss, ok := object.UnwrapAs[shallow.Source](opts.Objects); ok {
			shSrc = ss
		}
	}
	if shSrc == nil && opts.Persister != nil {
		if ss, ok := object.UnwrapAs[shallow.Source](opts.Persister); ok {
			shSrc = ss
		}
	}
	if shSrc != nil {
		sb, err := shSrc.ShallowBoundary(noFetchCtx)
		if err != nil {
			return nil, err
		}
		observed = object.NormalizeIDSet(sb)
	}
	quar, err := openOrReuseFetchQuarantine(noFetchCtx, format, FetchOptions{
		Format:           format,
		Objects:          opts.Objects,
		Persister:        opts.Persister,
		QuarantineOpener: opts.Opener,
	}, observed)
	if err != nil {
		return nil, err
	}
	quar.mu.Lock()
	quar.replacementBoundary = slices.Clone(observed)
	quar.hasBoundarySet = true
	quar.mu.Unlock()
	return quar, nil
}

// PromoteQuarantineOptions configures [PromoteFetchQuarantine] over narrow
// destination capabilities and plain scalar representation controls paired with
// [DefaultPromoteQuarantineOptions].
type PromoteQuarantineOptions struct {
	Persister      object.Persister
	Publisher      pack.IndexedPackPublisher
	Shallow        shallow.Store
	Promisor       promisor.Persister
	KeepPack       bool
	UnpackLimit    int
	AllowWholePack bool
}

// DefaultPromoteQuarantineOptions returns standard [PromoteQuarantineOptions]
// enabling whole-pack publication (`AllowWholePack: true`, `UnpackLimit: 0`).
func DefaultPromoteQuarantineOptions() PromoteQuarantineOptions {
	return PromoteQuarantineOptions{
		AllowWholePack: true,
	}
}

// FetchOptions configures [Fetcher.Fetch], [Fetch], and [FetchConversation] using
// plain scalar toggles/bounds and narrow object, pack-publication, shallow,
// promisor, and graph capabilities paired with [DefaultFetchOptions].
type FetchOptions struct {
	Format                   object.Format
	Objects                  object.Reader
	Persister                object.Persister
	Publisher                pack.IndexedPackPublisher
	Quarantine               *FetchQuarantine
	QuarantineOpener         QuarantineOpener
	Shallow                  shallow.Store
	Promisor                 promisor.Persister
	GraphAccelerator         revision.GraphAccelerator
	BlobResolver             revision.BlobExpressionResolver
	SparsePatternParser      pattern.PathPatternParser
	Listing                  *ListResult
	WantIDs                  []object.ID
	WantRefs                 []reference.Name
	LocalTips                []NamedTip
	UnconditionalTips        []object.ID
	Depth                    DepthSpec
	Unshallow                bool
	UpdateShallow            bool
	CloneMode                bool
	RejectShallowRemote      bool
	Refetch                  bool
	FilterSpec               string
	PromisorRemoteName       string
	FromPromisor             bool
	PromisorAcceptance       *PromisorAcceptOptions
	ConfiguredPromisors      []ConfiguredPromisorRemote
	TagFollowing             FetchTagFollowMode
	Negotiator               NegotiatorFactory
	MaxUnproductiveHaves     int
	ServerOptions            []string
	NoProgress               bool
	ThinPack                 bool
	OFSDelta                 bool
	KeepPack                 bool
	UnpackLimit              int
	DryRun                   bool
	NoDependents             bool
	UnpromotedDelivery       bool
	EnableObjectCheck        bool
	ObjectCheck              ArrivedObjectCheckOptions
	EnableBundleURI          bool
	BundleURI                string
	BundleOpener             BundleURIOpener
	SavedBundleCreationToken opt.Val[uint64]
	BundleURLPolicy          urlpolicy.Policy
	BundleSchemePolicy       SchemePolicy
	BundleMaxNestingDepth    int
	BundleMaxBundles         int
	BundleMaxAggregateBytes  int64
	BundleHeaderBounds       bundle.HeaderBounds
	BundleCarrierBounds      CarrierBounds
	MaxPackBytes             uint64
	MaxWholeObjectBytes      uint64
	MaxDeltaResultBytes      uint64
	MaxDeltaChainDepth       uint64
	MaxWorkspaceBytes        uint64
	Wire                     WireLimits
	Events                   EventSink
}

// DefaultFetchOptions returns standard [FetchOptions] (`ThinPack: true`,
// `OFSDelta: true`, unset `Negotiator` defaulting to [NegotiationConsecutive],
// `MaxUnproductiveHaves: 256`, finite pack receipt bounds, and
// `UnpackLimit: 0` promoting non-empty packs via [pack.IndexedPackPublisher]
// when available).
func DefaultFetchOptions() FetchOptions {
	bootBase := DefaultBundleBootstrapOptions()
	return FetchOptions{
		ThinPack:                true,
		OFSDelta:                true,
		MaxUnproductiveHaves:    defaultMaxUnproductiveHaves,
		BundleSchemePolicy:      bootBase.SchemePolicy,
		BundleMaxNestingDepth:   bootBase.MaxNestingDepth,
		BundleMaxBundles:        bootBase.MaxBundles,
		BundleMaxAggregateBytes: bootBase.MaxAggregateBytes,
		BundleHeaderBounds:      bootBase.HeaderBounds,
		BundleCarrierBounds:     bootBase.Bounds,
		MaxPackBytes:            2 << 30,
		MaxWholeObjectBytes:     512 << 20,
		MaxDeltaResultBytes:     512 << 20,
		MaxDeltaChainDepth:      500,
		MaxWorkspaceBytes:       512 << 20,
		Wire:                    DefaultWireLimits(),
	}
}

// FetchResult summarizes a completed or partially completed [Fetch] operation.
type FetchResult struct {
	Mode                  ClientTransferMode
	HelperMode            HelperCommandMode
	Version               ProtocolVersion
	HasVersion            bool
	Format                object.Format
	Listing               ListResult
	RequestedWantIDs      []object.ID
	RequestedWantRefs     []reference.Name
	WantedRefs            map[reference.Name]object.ID
	ResolvedWants         []object.ID
	AlreadyHeldIDs        []object.ID
	SentHaves             []object.ID
	CommonIDs             []object.ID
	NegotiationRounds     int
	ObtainedIDs           []object.ID
	AdmittedIDs           []object.ID
	ReceivedTags          []object.ID
	ShallowRefusals       []ShallowUpdateRefusedError
	ObservedBoundary      []object.ID
	ReplacementBoundary   []object.ID
	BoundaryChanged       bool
	OriginalFilterSpec    string
	ResolvedFilterSpec    string
	PromisorRemote        string
	MarkPromisor          bool
	PromisorAcceptance    PromisorAcceptResult
	HasPromisorAcceptance bool
	Receipts              []PackReceiptRecord
	ObjectsPublished      bool
	PublishedViaPack      bool
	PublishedPackNames    []string
	ShallowPublished      bool
	Quarantine            *FetchQuarantine
	Bootstrap             *BundleBootstrapResult
}

type inMemQuarantineStore struct {
	mu     sync.RWMutex
	format object.Format
	objs   map[object.ID]object.Object
}

func newInMemQuarantineStore(format object.Format) *inMemQuarantineStore {
	return &inMemQuarantineStore{
		format: format,
		objs:   make(map[object.ID]object.Object),
	}
}

func (s *inMemQuarantineStore) Format() object.Format { return s.format }

func (s *inMemQuarantineStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return false, err
	}
	s.mu.RLock()
	_, ok := s.objs[id]
	s.mu.RUnlock()
	return ok, nil
}

func (s *inMemQuarantineStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	s.mu.RLock()
	obj, ok := s.objs[id]
	s.mu.RUnlock()
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return obj, nil
}

func (s *inMemQuarantineStore) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	norm, err := object.AdmitResolvePrefix(ctx, s.format, 0, hexPrefix)
	if err != nil {
		return object.ID{}, err
	}
	s.mu.RLock()
	var matches []object.ID
	for id := range s.objs {
		if object.MatchesPrefix(id, norm) {
			matches = append(matches, id)
		}
	}
	s.mu.RUnlock()
	object.SortIDs(matches)
	if len(matches) == 0 {
		return object.ID{}, &object.MissingObjectError{}
	}
	if len(matches) > 1 {
		return object.ID{}, &object.AmbiguousPrefixError{Prefix: hexPrefix, Candidates: matches}
	}
	return matches[0], nil
}

func (s *inMemQuarantineStore) Each(ctx context.Context, fn func(object.ID) error) error {
	if fn == nil {
		panic("transport: nil callback in inMemQuarantineStore.Each is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.RLock()
	ids := make([]object.ID, 0, len(s.objs))
	for id := range s.objs {
		ids = append(ids, id)
	}
	s.mu.RUnlock()
	object.SortIDs(ids)
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

func (s *inMemQuarantineStore) Persist(ctx context.Context, objs ...object.Object) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var buffered []object.Object
	for _, o := range objs {
		if o == nil {
			return &object.InvalidObjectError{Detail: "nil object in Persist"}
		}
		if o.Format() != s.format {
			return &object.FormatMismatchError{Expected: s.format, Actual: o.Format(), ID: o.ID()}
		}
		raw, rErr := object.ReadAll(ctx, o)
		if rErr != nil {
			return rErr
		}
		memObj, mErr := object.NewLazyObject(o.ID(), o.Kind(), object.NewBytesContent(raw), s)
		if mErr != nil {
			return mErr
		}
		buffered = append(buffered, memObj)
	}
	s.mu.Lock()
	for _, m := range buffered {
		s.objs[m.ID()] = m
	}
	s.mu.Unlock()
	return nil
}

func (s *inMemQuarantineStore) stageLazy(ctx context.Context, objs ...object.Object) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	bound := make([]object.Object, 0, len(objs))
	for _, o := range objs {
		if o == nil {
			return &object.InvalidObjectError{Detail: "nil object in StageObjects"}
		}
		if o.Format() != s.format {
			return &object.FormatMismatchError{Expected: s.format, Actual: o.Format(), ID: o.ID()}
		}
		bound = append(bound, object.BindReader(o, s))
	}
	s.mu.Lock()
	for _, m := range bound {
		s.objs[m.ID()] = m
	}
	s.mu.Unlock()
	return nil
}

func (s *inMemQuarantineStore) Delete(ctx context.Context, ids ...object.ID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	for _, id := range ids {
		delete(s.objs, id)
	}
	s.mu.Unlock()
	return nil
}

type emptyPrefixResolver struct {
	format object.Format
}

func (e emptyPrefixResolver) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	if _, err := object.AdmitResolvePrefix(ctx, e.format, 0, hexPrefix); err != nil {
		return object.ID{}, err
	}
	return object.ID{}, &object.MissingObjectError{}
}

type stagingBaseAdapter struct {
	format object.Format
	reader object.Reader
	pers   object.Persister
}

func (a stagingBaseAdapter) Format() object.Format { return a.format }

func (a stagingBaseAdapter) UnwrapStore() object.Reader { return a.reader }

func (a stagingBaseAdapter) InterceptedCapabilities() []any {
	if a.reader == nil {
		return []any{emptyPrefixResolver{format: a.format}}
	}
	return nil
}

func (a stagingBaseAdapter) Has(ctx context.Context, id object.ID) (bool, error) {
	if a.reader == nil {
		if err := object.AdmitLookup(ctx, a.format, id); err != nil {
			return false, err
		}
		return false, nil
	}
	if ch, ok := object.UnwrapAs[object.Checker](a.reader); ok {
		return ch.Has(ctx, id)
	}
	_, err := a.reader.Object(ctx, id)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
		return false, nil
	}
	return false, err
}

func (a stagingBaseAdapter) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if a.reader == nil {
		if err := object.AdmitLookup(ctx, a.format, id); err != nil {
			return nil, err
		}
		return nil, &object.MissingObjectError{ID: id}
	}
	return a.reader.Object(ctx, id)
}

func (a stagingBaseAdapter) Persist(ctx context.Context, objs ...object.Object) error {
	if a.pers == nil {
		return &object.CapabilityUnavailableError{Capability: "object.Persister"}
	}
	return a.pers.Persist(ctx, objs...)
}

func resolveShallowSource(opts FetchOptions) shallow.Source {
	if opts.Shallow != nil {
		return opts.Shallow
	}
	if opts.Objects != nil {
		if ss, ok := object.UnwrapAs[shallow.Source](opts.Objects); ok {
			return ss
		}
	}
	if opts.Persister != nil {
		if ss, ok := object.UnwrapAs[shallow.Source](opts.Persister); ok {
			return ss
		}
	}
	return nil
}

func resolveShallowStore(explicit shallow.Store, objs object.Reader, pers object.Persister) shallow.Store {
	if explicit != nil {
		return explicit
	}
	if pers != nil {
		if ss, ok := object.UnwrapAs[shallow.Store](pers); ok {
			return ss
		}
	}
	if objs != nil {
		if ss, ok := object.UnwrapAs[shallow.Store](objs); ok {
			return ss
		}
	}
	return nil
}

func resolvePromisorStore(explicit promisor.Persister, objs object.Reader, pers object.Persister) promisor.Persister {
	if explicit != nil {
		return explicit
	}
	if pers != nil {
		if ps, ok := object.UnwrapAs[promisor.Persister](pers); ok {
			return ps
		}
	}
	if objs != nil {
		if ps, ok := object.UnwrapAs[promisor.Persister](objs); ok {
			return ps
		}
	}
	return nil
}

func resolvePromisorSource(explicit promisor.Persister, objs object.Reader, pers object.Persister) promisor.Source {
	if explicit != nil {
		return explicit
	}
	if objs != nil {
		if ps, ok := object.UnwrapAs[promisor.Source](objs); ok {
			return ps
		}
	}
	if pers != nil {
		if ps, ok := object.UnwrapAs[promisor.Source](pers); ok {
			return ps
		}
	}
	return nil
}

func openOrReuseFetchQuarantine(ctx context.Context, format object.Format, opts FetchOptions, observedBoundary []object.ID) (*FetchQuarantine, error) {
	if opts.Quarantine != nil {
		if opts.Quarantine.IsClosed() {
			return nil, &object.CapabilityUnavailableError{Capability: "active-quarantine", Subject: "FetchQuarantine"}
		}
		qFmt := opts.Quarantine.Format()
		if qFmt.Valid() && qFmt != format {
			return nil, &object.FormatMismatchError{Expected: format, Actual: qFmt}
		}
		return opts.Quarantine, nil
	}
	baseAdapter := stagingBaseAdapter{
		format: format,
		reader: opts.Objects,
		pers:   opts.Persister,
	}
	if opts.QuarantineOpener != nil {
		sess, err := opts.QuarantineOpener.OpenQuarantine(ctx, format)
		if err != nil {
			return nil, err
		}
		if sess.Store == nil {
			if sess.Discard != nil {
				_ = sess.Discard()
			}
			return nil, &InvalidClientRequestError{
				Op:     "Fetch",
				Field:  "QuarantineOpener",
				Reason: "QuarantineOpener returned nil Store",
			}
		}
		comp := &quarantineCompositeReader{
			format: format,
			stage:  sess.Store,
			base:   baseAdapter,
		}
		return &FetchQuarantine{
			format:           format,
			baseObjects:      opts.Objects,
			staging:          sess.Store,
			unionView:        comp,
			cleanup:          sess.Discard,
			observedBoundary: slices.Clone(observedBoundary),
			owned:            true,
		}, nil
	}
	memStage := newInMemQuarantineStore(format)
	ov, err := multi.NewStagingOverlay(baseAdapter, memStage)
	if err != nil {
		return nil, err
	}
	return &FetchQuarantine{
		format:           format,
		baseObjects:      opts.Objects,
		overlay:          ov,
		staging:          memStage,
		unionView:        ov.View(),
		observedBoundary: slices.Clone(observedBoundary),
		owned:            true,
	}, nil
}

func preflightFetchOptions(peerFmt object.Format, opts FetchOptions) (object.Format, error) {
	// 1. Format mismatch FIRST!
	var resolvedFmt object.Format
	if opts.Objects != nil {
		storageFmt, compatFmt, isTrans := detectStorageAndCompatFormat(opts.Objects)
		if storageFmt.Valid() {
			resolvedFmt = storageFmt
		}
		if opts.Format.Valid() && isTrans && opts.Format == compatFmt {
			return object.FormatUnset, &object.FormatMismatchError{Expected: storageFmt, Actual: opts.Format}
		}
	}
	if peerFmt.Valid() {
		if resolvedFmt.Valid() && peerFmt != resolvedFmt {
			return object.FormatUnset, &object.FormatMismatchError{Expected: resolvedFmt, Actual: peerFmt}
		}
		resolvedFmt = peerFmt
	}
	if opts.Format != object.FormatUnset {
		if !opts.Format.Valid() {
			return object.FormatUnset, &InvalidClientRequestError{
				Op:     "Fetch",
				Field:  "Format",
				Value:  fmt.Sprintf("%v", opts.Format),
				Reason: "invalid object format",
			}
		}
		if resolvedFmt.Valid() && opts.Format != resolvedFmt {
			return object.FormatUnset, &object.FormatMismatchError{Expected: resolvedFmt, Actual: opts.Format}
		}
		resolvedFmt = opts.Format
	}
	if opts.Persister != nil {
		if pf, ok := object.UnwrapAs[object.Formatter](opts.Persister); ok && pf.Format().Valid() {
			if resolvedFmt.Valid() && pf.Format() != resolvedFmt {
				return object.FormatUnset, &object.FormatMismatchError{Expected: resolvedFmt, Actual: pf.Format()}
			}
			resolvedFmt = pf.Format()
		}
	}
	if opts.Publisher != nil {
		if pubf, ok := object.UnwrapAs[object.Formatter](opts.Publisher); ok && pubf.Format().Valid() {
			if resolvedFmt.Valid() && pubf.Format() != resolvedFmt {
				return object.FormatUnset, &object.FormatMismatchError{Expected: resolvedFmt, Actual: pubf.Format()}
			}
			resolvedFmt = pubf.Format()
		}
	}
	checkIDList := func(field string, ids []object.ID, allowEmpty bool) error {
		for i, id := range ids {
			if !id.IsSet() || id.IsNull() || !id.Format().Valid() {
				return &InvalidClientRequestError{
					Op:     "Fetch",
					Field:  fmt.Sprintf("%s[%d]", field, i),
					Value:  id.String(),
					Reason: "object ID must be valid and non-null",
				}
			}
			if resolvedFmt.Valid() && id.Format() != resolvedFmt {
				return &object.FormatMismatchError{Expected: resolvedFmt, Actual: id.Format(), ID: id}
			}
			resolvedFmt = id.Format()
		}
		_ = allowEmpty
		return nil
	}
	if err := checkIDList("WantIDs", opts.WantIDs, true); err != nil {
		return object.FormatUnset, err
	}
	if err := checkIDList("UnconditionalTips", opts.UnconditionalTips, true); err != nil {
		return object.FormatUnset, err
	}
	if opts.Quarantine != nil && opts.Quarantine.IsClosed() {
		return object.FormatUnset, &object.CapabilityUnavailableError{Capability: "active-quarantine", Subject: "FetchQuarantine"}
	}
	for i, tip := range opts.LocalTips {
		if !tip.ID.IsSet() || tip.ID.IsNull() || !tip.ID.Format().Valid() {
			return object.FormatUnset, &InvalidClientRequestError{
				Op:     "Fetch",
				Field:  fmt.Sprintf("LocalTips[%d].ID", i),
				Value:  tip.ID.String(),
				Reason: "local tip ID must be valid and non-null",
			}
		}
		if resolvedFmt.Valid() && tip.ID.Format() != resolvedFmt {
			return object.FormatUnset, &object.FormatMismatchError{Expected: resolvedFmt, Actual: tip.ID.Format(), ID: tip.ID}
		}
		resolvedFmt = tip.ID.Format()
	}

	// 2. Validate filter syntax ahead of cancellation so invalid filter specs
	// report revision.ErrInvalidObjectFilter rather than a generic cancellation error.
	if opts.FilterSpec != "" && opts.FilterSpec != "auto" {
		parseFmt := resolvedFmt
		if !parseFmt.Valid() {
			parseFmt = object.SHA1
		}
		pOpts := revision.DefaultParseFilterOptions()
		pOpts.BlobResolver = opts.BlobResolver
		if strings.HasPrefix(opts.FilterSpec, "sparse:oid=") && opts.BlobResolver == nil {
			// Server-evaluated `sparse:oid=<expr>` is wire-valid when non-empty without NUL/CR/LF.
			if _, nErr := NormalizeFilterSpec(opts.FilterSpec, pktline.DirectionWrite, ServiceUploadPack, ProtocolV2, "preflight"); nErr != nil {
				return object.FormatUnset, &revision.InvalidObjectFilterError{
					Spec:   opts.FilterSpec,
					Reason: nErr.Error(),
				}
			}
		} else if _, fErr := revision.ParseFilterSpec(context.Background(), parseFmt, opts.FilterSpec, pOpts); fErr != nil {
			return object.FormatUnset, fErr
		}
	}

	// 3. Validate other local request fields!
	if err := validateNegotiationOptions("Fetch", opts.Negotiator, opts.MaxUnproductiveHaves); err != nil {
		return object.FormatUnset, err
	}
	if !opts.TagFollowing.Valid() {
		return object.FormatUnset, &InvalidClientRequestError{
			Op:     "Fetch",
			Field:  "TagFollowing",
			Value:  opts.TagFollowing.String(),
			Reason: "unknown FetchTagFollowMode",
		}
	}
	if opts.UnpackLimit < 0 {
		return object.FormatUnset, &InvalidClientRequestError{
			Op:     "Fetch",
			Field:  "UnpackLimit",
			Value:  fmt.Sprintf("%d", opts.UnpackLimit),
			Reason: "negative UnpackLimit",
		}
	}
	if opts.Depth.Deepen < 0 {
		return object.FormatUnset, &InvalidClientRequestError{
			Op:     "Fetch",
			Field:  "Depth.Deepen",
			Value:  fmt.Sprintf("%d", opts.Depth.Deepen),
			Reason: "Deepen must be non-negative",
		}
	}
	if opts.Depth.Deepen > 0 && (opts.Depth.DeepenSince.IsSet() || len(opts.Depth.DeepenNot) > 0) {
		return object.FormatUnset, &InvalidClientRequestError{
			Op:     "Fetch",
			Field:  "Depth",
			Reason: "Deepen is mutually exclusive with DeepenSince and DeepenNot",
		}
	}
	if opts.Unshallow && (opts.Depth.Deepen > 0 || opts.Depth.DeepenSince.IsSet() || len(opts.Depth.DeepenNot) > 0 || opts.Depth.DeepenRelative) {
		return object.FormatUnset, &InvalidClientRequestError{
			Op:     "Fetch",
			Field:  "Unshallow",
			Reason: "Unshallow cannot be combined with explicit Depth options",
		}
	}
	if opts.Depth.DeepenRelative && opts.Depth.Deepen == 0 {
		return object.FormatUnset, &InvalidClientRequestError{
			Op:     "Fetch",
			Field:  "Depth.DeepenRelative",
			Reason: "DeepenRelative requires positive Deepen",
		}
	}
	for i, dn := range opts.Depth.DeepenNot {
		if dn == "" || strings.ContainsAny(dn, "\x00\r\n") {
			return object.FormatUnset, &InvalidClientRequestError{
				Op:     "Fetch",
				Field:  fmt.Sprintf("Depth.DeepenNot[%d]", i),
				Value:  dn,
				Reason: "deepen-not revision must be non-empty without NUL, CR, or LF",
			}
		}
	}
	for i, wr := range opts.WantRefs {
		if _, nErr := reference.NewName(wr.String()); nErr != nil || wr.IsZero() {
			return object.FormatUnset, &InvalidClientRequestError{
				Op:     "Fetch",
				Field:  fmt.Sprintf("WantRefs[%d]", i),
				Value:  wr.String(),
				Reason: "invalid wire reference name in WantRefs",
				Cause:  nErr,
			}
		}
	}
	if err := validateServerOptionsList("Fetch", opts.ServerOptions); err != nil {
		return object.FormatUnset, err
	}
	if !opts.UnpromotedDelivery && !opts.DryRun && opts.Quarantine == nil {
		needPromisor := opts.FromPromisor || (opts.FilterSpec != "" && opts.FilterSpec != "auto")
		if needPromisor && resolvePromisorStore(opts.Promisor, opts.Objects, opts.Persister) == nil {
			return object.FormatUnset, &object.CapabilityUnavailableError{
				Capability: "promisor.Persister",
				Subject:    "Fetch",
			}
		}
		hasPackPub := opts.Publisher != nil || objectCanPublishPack(opts.Persister)
		if opts.Persister == nil && (!hasPackPub || (!opts.KeepPack && opts.UnpackLimit > 1)) {
			return object.FormatUnset, &InvalidClientRequestError{
				Op:     "Fetch",
				Field:  "Persister",
				Reason: "receiving object.Persister (or Publisher with KeepPack / UnpackLimit <= 1) is required unless UnpromotedDelivery is enabled",
			}
		}
	}
	if err := ValidateWireLimits(opts.Wire, pktline.DirectionRead, ServiceUploadPack, opt.Unset[ProtocolVersion](), "preflight"); err != nil {
		return object.FormatUnset, &InvalidClientRequestError{
			Op:     "Fetch",
			Field:  "Wire",
			Reason: err.Error(),
			Cause:  err,
		}
	}
	return resolvedFmt, nil
}

// Fetch opens a one-shot client [Peer] to `rawAddress` and executes
// [FetchOptions] without modifying any local reference, history entry,
// `FETCH_HEAD`, configuration, or worktree.
func Fetch(ctx context.Context, rawAddress string, dialOpts DialOptions, fetchOpts FetchOptions) (FetchResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in Fetch is misuse")
	}
	if _, err := preflightFetchOptions(dialOpts.Format, fetchOpts); err != nil {
		return FetchResult{}, err
	}
	peer, err := Dial(ctx, rawAddress, dialOpts)
	if err != nil {
		return FetchResult{}, err
	}
	defer func() { _ = peer.Close() }()
	return peer.Fetch(ctx, fetchOpts)
}

// FetchConversation executes [FetchOptions] over an already-open `upload-pack`
// [Conversation] without closing `conv`.
func FetchConversation(ctx context.Context, conv Conversation, fetchOpts FetchOptions) (FetchResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in FetchConversation is misuse")
	}
	resolvedFmt, err := preflightFetchOptions(object.FormatUnset, fetchOpts)
	if err != nil {
		return FetchResult{}, err
	}
	if conv == nil {
		return FetchResult{}, &InvalidClientRequestError{
			Op:     "FetchConversation",
			Field:  "Conversation",
			Reason: "nil Conversation",
		}
	}
	if err := ctx.Err(); err != nil {
		return FetchResult{}, err
	}
	res, err := executeProtocolFetchOverConv(ctx, conv, nil, resolvedFmt, fetchOpts, fetchOpts.Wire)
	if err != nil {
		emitRemoteErrorIfPresent(fetchOpts.Events, ServiceUploadPack, "fetch", err)
	}
	return res, err
}

func (p *remotePeer) Fetch(ctx context.Context, fetchOpts FetchOptions) (FetchResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in Peer.Fetch is misuse")
	}
	p.mu.Lock()
	peerFmt := p.format
	p.mu.Unlock()

	resolvedFmt, err := preflightFetchOptions(peerFmt, fetchOpts)
	if err != nil {
		return FetchResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return FetchResult{}, err
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	wireLim := fetchOpts.Wire
	if fetchOpts.Events == nil && p.dialOpts.Events != nil {
		fetchOpts.Events = p.dialOpts.Events
	}

	if p.v2Up != nil {
		sess := p.v2Up
		res, err := executeProtocolFetchOverConv(ctx, sess.conv, sess, resolvedFmt, fetchOpts, wireLim)
		if err != nil {
			emitRemoteErrorIfPresent(fetchOpts.Events, ServiceUploadPack, "fetch", err)
			_ = sess.conv.Close()
			p.v2Up = nil
		}
		return res, err
	}

	if p.helper != nil && p.helperSvc == ServiceUploadPack {
		hlp := p.helper
		p.helper = nil
		p.helperSvc = ""
		res, hErr := p.executeFetchHelperLocked(ctx, hlp, resolvedFmt, fetchOpts)
		if hErr != nil {
			emitRemoteErrorIfPresent(fetchOpts.Events, ServiceUploadPack, "fetch", hErr)
		} else if res.Format.Valid() && !p.format.Valid() {
			p.format = res.Format
		}
		return res, hErr
	}

	conv, err := p.openConversationLocked(ctx, ServiceUploadPack, p.dialOpts.OfferedVersion, fetchOpts.Events)
	if err != nil {
		if res, handled, hErr := p.tryFetchHelperLocked(ctx, err, resolvedFmt, fetchOpts); handled {
			if hErr != nil {
				emitRemoteErrorIfPresent(fetchOpts.Events, ServiceUploadPack, "fetch", hErr)
			} else if res.Format.Valid() && !p.format.Valid() {
				p.format = res.Format
			}
			return res, hErr
		}
		if res, handled, sErr := p.tryFetchStaticLocked(ctx, err, resolvedFmt, fetchOpts); handled {
			if sErr != nil {
				emitRemoteErrorIfPresent(fetchOpts.Events, ServiceUploadPack, "fetch", sErr)
			} else if res.Format.Valid() && !p.format.Valid() {
				p.format = res.Format
			}
			return res, sErr
		}
		emitRemoteErrorIfPresent(fetchOpts.Events, ServiceUploadPack, "open", err)
		return FetchResult{}, err
	}
	res, err := executeProtocolFetchOverConv(ctx, conv, nil, resolvedFmt, fetchOpts, wireLim)
	if err != nil {
		emitRemoteErrorIfPresent(fetchOpts.Events, ServiceUploadPack, "fetch", err)
		_ = conv.Close()
		return res, err
	}
	if res.Format.Valid() && !p.format.Valid() {
		p.format = res.Format
	}
	_ = conv.Close()
	return res, nil
}

// --- Client Negotiators (`Consecutive`, `Skipping`, `Noop`) ---

type commitNegState uint8

const (
	commitStatePending commitNegState = iota
	commitStateKnownCommon
	commitStateExternalSent
	commitStateCommon
)

func isActiveNegState(s commitNegState) bool {
	return s == commitStatePending || s == commitStateKnownCommon
}

type commitQueueNode struct {
	commit    object.Commit
	ts        int64
	seq       uint64
	state     commitNegState
	popped    bool
	stride    int
	countdown int
}

type commitPriorityQueue struct {
	items   []*commitQueueNode
	nextSeq uint64
}

func (q *commitPriorityQueue) less(i, j int) bool {
	a, b := q.items[i], q.items[j]
	if a.ts != b.ts {
		return a.ts > b.ts
	}
	return a.seq < b.seq
}

func (q *commitPriorityQueue) push(node *commitQueueNode) {
	node.seq = q.nextSeq
	q.nextSeq++
	q.items = append(q.items, node)
	ix := len(q.items) - 1
	for ix > 0 {
		parent := (ix - 1) / 2
		if !q.less(ix, parent) {
			break
		}
		q.items[parent], q.items[ix] = q.items[ix], q.items[parent]
		ix = parent
	}
}

func (q *commitPriorityQueue) pop() *commitQueueNode {
	if len(q.items) == 0 {
		return nil
	}
	top := q.items[0]
	lastIdx := len(q.items) - 1
	q.items[0] = q.items[lastIdx]
	q.items[lastIdx] = nil
	q.items = q.items[:lastIdx]
	if len(q.items) > 0 {
		q.siftDown(0)
	}
	return top
}

func (q *commitPriorityQueue) siftDown(ix int) {
	n := len(q.items)
	for ix*2+1 < n {
		child := ix*2 + 1
		if child+1 < n && !q.less(child, child+1) {
			child++
		}
		if !q.less(child, ix) {
			break
		}
		q.items[ix], q.items[child] = q.items[child], q.items[ix]
		ix = child
	}
}

type negotiationGraph struct {
	objs         object.Reader
	nodes        map[object.ID]*commitQueueNode
	sent         map[object.ID]bool
	pq           commitPriorityQueue
	pendingCount int
}

func newNegotiationGraph(objs object.Reader) negotiationGraph {
	return negotiationGraph{
		objs:  objs,
		nodes: make(map[object.ID]*commitQueueNode),
		sent:  make(map[object.ID]bool),
	}
}

func (g *negotiationGraph) enqueue(ctx context.Context, cm object.Commit, state commitNegState) (*commitQueueNode, error) {
	if cm == nil {
		return nil, nil
	}
	id := cm.ID()
	if existing, ok := g.nodes[id]; ok {
		return existing, nil
	}
	ts, err := commitTimestampSeconds(ctx, g.objs, cm)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
			return nil, nil
		}
		return nil, err
	}
	node := &commitQueueNode{
		commit: cm,
		ts:     ts,
		state:  state,
	}
	g.nodes[id] = node
	g.pq.push(node)
	if isActiveNegState(state) {
		g.pendingCount++
	}
	return node, nil
}

func (g *negotiationGraph) transitionNode(node *commitQueueNode, next commitNegState) {
	if node == nil || node.state == next {
		return
	}
	wasActive := isActiveNegState(node.state)
	nowActive := isActiveNegState(next)
	if !node.popped {
		if wasActive && !nowActive {
			g.pendingCount--
		} else if !wasActive && nowActive {
			g.pendingCount++
		}
	}
	node.state = next
}

func (g *negotiationGraph) markCommon(ctx context.Context, start *commitQueueNode) error {
	if start == nil || start.state == commitStateCommon {
		return nil
	}
	g.transitionNode(start, commitStateCommon)
	return g.pruneSeenAncestors(ctx, start)
}

func (g *negotiationGraph) pruneSeenAncestors(ctx context.Context, root *commitQueueNode) error {
	if root == nil || !root.popped {
		return nil
	}
	stack := []*commitQueueNode{root}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if !cur.popped {
			continue
		}
		parents, pErr := cur.commit.Parents(ctx)
		if pErr != nil {
			if errors.Is(pErr, object.ErrNotFound) || errors.Is(pErr, promisor.ErrPromised) {
				continue
			}
			return pErr
		}
		for _, p := range parents {
			pNode := g.nodes[p.ID()]
			if pNode == nil || pNode.state == commitStateCommon {
				continue
			}
			g.transitionNode(pNode, commitStateCommon)
			if pNode.popped {
				stack = append(stack, pNode)
			}
		}
	}
	return nil
}

func (g *negotiationGraph) knownCommon(ctx context.Context, cm object.Commit) error {
	if cm == nil {
		return nil
	}
	if existing, ok := g.nodes[cm.ID()]; ok {
		if existing.state == commitStatePending {
			existing.countdown = 0
			g.transitionNode(existing, commitStateKnownCommon)
			if existing.popped {
				return g.pruneSeenAncestors(ctx, existing)
			}
		}
		return nil
	}
	_, err := g.enqueue(ctx, cm, commitStateKnownCommon)
	return err
}

func (g *negotiationGraph) addTip(ctx context.Context, cm object.Commit) error {
	if cm == nil {
		return nil
	}
	if _, ok := g.nodes[cm.ID()]; ok {
		return nil
	}
	_, err := g.enqueue(ctx, cm, commitStatePending)
	return err
}

func (g *negotiationGraph) recordHaveSent(ctx context.Context, cm object.Commit) error {
	if cm == nil {
		return nil
	}
	id := cm.ID()
	g.sent[id] = true
	if existing, ok := g.nodes[id]; ok {
		if existing.state != commitStateCommon {
			g.transitionNode(existing, commitStateExternalSent)
			if existing.popped {
				return g.pruneSeenAncestors(ctx, existing)
			}
		}
		return nil
	}
	_, err := g.enqueue(ctx, cm, commitStateExternalSent)
	return err
}

func (g *negotiationGraph) ack(ctx context.Context, id object.ID) (bool, bool, error) {
	if !g.sent[id] {
		return false, false, nil
	}
	node := g.nodes[id]
	if node == nil {
		return false, true, nil
	}
	wasCommon := node.state == commitStateCommon
	if err := g.markCommon(ctx, node); err != nil {
		return false, false, err
	}
	return wasCommon, true, nil
}

type consecutiveNegotiator struct {
	g negotiationGraph
}

func newConsecutiveNegotiator(objs object.Reader) *consecutiveNegotiator {
	return &consecutiveNegotiator{g: newNegotiationGraph(objs)}
}

func (n *consecutiveNegotiator) KnownCommon(ctx context.Context, cm object.Commit) error {
	return n.g.knownCommon(ctx, cm)
}

func (n *consecutiveNegotiator) AddTip(ctx context.Context, cm object.Commit) error {
	return n.g.addTip(ctx, cm)
}

func (n *consecutiveNegotiator) RecordHaveSent(ctx context.Context, cm object.Commit) error {
	return n.g.recordHaveSent(ctx, cm)
}

func (n *consecutiveNegotiator) Ack(ctx context.Context, id object.ID) (bool, bool, error) {
	return n.g.ack(ctx, id)
}

func (n *consecutiveNegotiator) Next(ctx context.Context) (object.ID, bool, error) {
	for n.g.pendingCount > 0 {
		node := n.g.pq.pop()
		if node == nil {
			return object.ID{}, false, nil
		}
		node.popped = true
		active := isActiveNegState(node.state)
		if active {
			n.g.pendingCount--
		}
		propagateCommon := node.state != commitStatePending

		parents, pErr := node.commit.Parents(ctx)
		if pErr != nil && !errors.Is(pErr, object.ErrNotFound) && !errors.Is(pErr, promisor.ErrPromised) {
			return object.ID{}, false, pErr
		}
		for _, p := range parents {
			pNode, seen := n.g.nodes[p.ID()]
			if propagateCommon {
				if !seen {
					if _, err := n.g.enqueue(ctx, p, commitStateCommon); err != nil {
						return object.ID{}, false, err
					}
				} else if pNode.state != commitStateCommon {
					if err := n.g.markCommon(ctx, pNode); err != nil {
						return object.ID{}, false, err
					}
				}
				continue
			}
			if !seen {
				if _, err := n.g.enqueue(ctx, p, commitStatePending); err != nil {
					return object.ID{}, false, err
				}
			}
		}

		if active {
			id := node.commit.ID()
			n.g.sent[id] = true
			return id, true, nil
		}
	}
	return object.ID{}, false, nil
}

type skippingNegotiator struct {
	g negotiationGraph
}

func newSkippingNegotiator(objs object.Reader) *skippingNegotiator {
	return &skippingNegotiator{g: newNegotiationGraph(objs)}
}

func (n *skippingNegotiator) KnownCommon(ctx context.Context, cm object.Commit) error {
	return n.g.knownCommon(ctx, cm)
}

func (n *skippingNegotiator) AddTip(ctx context.Context, cm object.Commit) error {
	return n.g.addTip(ctx, cm)
}

func (n *skippingNegotiator) RecordHaveSent(ctx context.Context, cm object.Commit) error {
	return n.g.recordHaveSent(ctx, cm)
}

func (n *skippingNegotiator) Ack(ctx context.Context, id object.ID) (bool, bool, error) {
	return n.g.ack(ctx, id)
}

func (n *skippingNegotiator) Next(ctx context.Context) (object.ID, bool, error) {
	for n.g.pendingCount > 0 {
		node := n.g.pq.pop()
		if node == nil {
			return object.ID{}, false, nil
		}
		node.popped = true
		active := isActiveNegState(node.state)
		if active {
			n.g.pendingCount--
		}
		propagateCommon := node.state != commitStatePending
		shouldEmit := active && node.countdown == 0

		parents, pErr := node.commit.Parents(ctx)
		if pErr != nil && !errors.Is(pErr, object.ErrNotFound) && !errors.Is(pErr, promisor.ErrPromised) {
			return object.ID{}, false, pErr
		}

		nextStride := node.stride
		nextCountdown := node.countdown - 1
		if node.countdown <= 0 {
			if node.stride <= 0 {
				nextStride = 1
			} else {
				nextStride = min(node.stride*2, maxSkipNegotiationStride)
			}
			nextCountdown = nextStride
		}

		anyParentQueued := false
		for _, p := range parents {
			pNode, seen := n.g.nodes[p.ID()]
			if propagateCommon {
				if !seen {
					if _, err := n.g.enqueue(ctx, p, commitStateCommon); err != nil {
						return object.ID{}, false, err
					}
				} else if pNode.state != commitStateCommon {
					if err := n.g.markCommon(ctx, pNode); err != nil {
						return object.ID{}, false, err
					}
				}
				continue
			}
			if !seen {
				var err error
				pNode, err = n.g.enqueue(ctx, p, commitStatePending)
				if err != nil {
					return object.ID{}, false, err
				}
				if pNode != nil {
					pNode.stride = nextStride
					pNode.countdown = nextCountdown
					anyParentQueued = true
				}
				continue
			}
			if pNode.popped {
				continue
			}
			anyParentQueued = true
			if pNode.state == commitStatePending {
				if nextCountdown < pNode.countdown || (nextCountdown == pNode.countdown && nextStride < pNode.stride) {
					pNode.countdown = nextCountdown
					pNode.stride = nextStride
				}
			}
		}

		if active && !anyParentQueued {
			shouldEmit = true
		}
		if shouldEmit {
			id := node.commit.ID()
			n.g.sent[id] = true
			return id, true, nil
		}
	}
	return object.ID{}, false, nil
}

type noopNegotiator struct {
	sent map[object.ID]bool
}

func newNoopNegotiator() *noopNegotiator {
	return &noopNegotiator{sent: make(map[object.ID]bool)}
}

func (n *noopNegotiator) KnownCommon(context.Context, object.Commit) error { return nil }
func (n *noopNegotiator) AddTip(context.Context, object.Commit) error      { return nil }
func (n *noopNegotiator) Next(context.Context) (object.ID, bool, error) {
	return object.ID{}, false, nil
}
func (n *noopNegotiator) Ack(_ context.Context, id object.ID) (bool, bool, error) {
	return false, n.sent[id], nil
}
func (n *noopNegotiator) RecordHaveSent(_ context.Context, cm object.Commit) error {
	if cm != nil {
		n.sent[cm.ID()] = true
	}
	return nil
}

func validateNegotiationOptions(op string, factory NegotiatorFactory, maxUnproductive int) error {
	if factory != nil {
		if fn, ok := factory.(NegotiatorFactoryFunc); ok && fn == nil {
			return &InvalidClientRequestError{
				Op:     op,
				Field:  "Negotiator",
				Reason: "nil NegotiatorFactoryFunc",
			}
		}
		if alg, ok := factory.(NegotiationAlgorithm); ok && !alg.Valid() {
			return &InvalidClientRequestError{
				Op:     op,
				Field:  "Negotiator",
				Value:  alg.String(),
				Reason: "unknown NegotiationAlgorithm",
			}
		}
	}
	if maxUnproductive < 0 {
		return &InvalidClientRequestError{
			Op:     op,
			Field:  "MaxUnproductiveHaves",
			Value:  fmt.Sprintf("%d", maxUnproductive),
			Reason: "negative MaxUnproductiveHaves",
		}
	}
	return nil
}

func nextHaveBatchSize(stateless bool, current int) int {
	if current < initialHaveBatchSize {
		return initialHaveBatchSize
	}
	if stateless {
		if current >= statelessHaveBatchCap {
			return statelessHaveBatchCap
		}
		return min(current*2, statelessHaveBatchCap)
	}
	if current >= streamHaveWindowCap {
		return streamHaveWindowCap
	}
	return min(current*2, streamHaveWindowCap)
}

func buildSeededClientNegotiator(
	noFetchCtx context.Context,
	op string,
	factory NegotiatorFactory,
	refetch bool,
	hasExplicitDepth bool,
	walkObjs object.Reader,
	advertisedRefs []ServedRef,
	localTips []NamedTip,
	wantIDs []object.ID,
) (Negotiator, map[object.ID]bool, error) {
	var neg Negotiator
	switch {
	case refetch:
		neg = newNoopNegotiator()
	case factory == nil:
		neg = NegotiationConsecutive.NewNegotiator(walkObjs)
	default:
		neg = factory.NewNegotiator(walkObjs)
	}
	if neg == nil {
		return nil, nil, &InvalidClientRequestError{
			Op:     op,
			Field:  "Negotiator",
			Reason: "NegotiatorFactory returned nil Negotiator",
		}
	}

	completeHeldSet := make(map[object.ID]bool)
	if walkObjs == nil || len(localTips) == 0 {
		return neg, completeHeldSet, nil
	}

	var tipCommits []object.Commit
	for _, tip := range localTips {
		obj, err := walkObjs.Object(noFetchCtx, tip.ID)
		if err != nil {
			if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
				continue
			}
			return nil, nil, err
		}
		if !refetch && !hasExplicitDepth {
			completeHeldSet[tip.ID] = true
		}
		cur := obj
		for cur != nil && cur.Kind() == object.KindTag {
			tg, ok := cur.(object.Tag)
			if !ok {
				break
			}
			tgt, tErr := tg.Target(noFetchCtx)
			if tErr != nil || tgt == nil {
				break
			}
			if !refetch && !hasExplicitDepth {
				completeHeldSet[tgt.ID()] = true
			}
			cur = tgt
		}
		if cur != nil && cur.Kind() == object.KindCommit {
			if cm, ok := cur.(object.Commit); ok {
				tipCommits = append(tipCommits, cm)
			}
		}
	}

	if !refetch && !hasExplicitDepth && len(tipCommits) > 0 {
		// Identify candidate commits among advertised refs and requested wants that
		// exist locally, then walk ancestry from `tipCommits` so ONLY commits reachable
		// from `localTips` are marked complete / `knownCommon`!
		pendingCommitTargets := make(map[object.ID]bool)
		advCommits := make([]object.Commit, 0, len(advertisedRefs))
		for _, ar := range advertisedRefs {
			if !ar.ID.IsSet() || ar.ID.IsNull() {
				continue
			}
			obj, err := walkObjs.Object(noFetchCtx, ar.ID)
			if err != nil {
				if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
					continue
				}
				return nil, nil, err
			}
			if cm, cErr := peelObjectToCommit(noFetchCtx, obj, walkObjs); cErr == nil && cm != nil {
				advCommits = append(advCommits, cm)
				if !completeHeldSet[cm.ID()] {
					pendingCommitTargets[cm.ID()] = true
				}
			}
		}
		for _, wid := range wantIDs {
			if completeHeldSet[wid] || !wid.IsSet() || wid.IsNull() {
				continue
			}
			obj, err := walkObjs.Object(noFetchCtx, wid)
			if err != nil {
				if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
					continue
				}
				return nil, nil, err
			}
			if obj.Kind() == object.KindCommit {
				pendingCommitTargets[wid] = true
			}
		}

		if len(pendingCommitTargets) > 0 {
			visited := make(map[object.ID]bool, len(tipCommits)*2)
			stack := slices.Clone(tipCommits)
			for len(stack) > 0 && len(pendingCommitTargets) > 0 {
				cur := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				cid := cur.ID()
				if visited[cid] {
					continue
				}
				visited[cid] = true
				completeHeldSet[cid] = true
				delete(pendingCommitTargets, cid)
				if len(pendingCommitTargets) == 0 {
					break
				}
				parents, pErr := cur.Parents(noFetchCtx)
				if pErr != nil {
					if errors.Is(pErr, object.ErrNotFound) || errors.Is(pErr, promisor.ErrPromised) {
						continue
					}
					return nil, nil, pErr
				}
				stack = append(stack, parents...)
			}
		}

		for _, cm := range advCommits {
			if completeHeldSet[cm.ID()] {
				if err := neg.KnownCommon(noFetchCtx, cm); err != nil {
					return nil, nil, err
				}
			}
		}
	}

	if !refetch {
		for _, cm := range tipCommits {
			if err := neg.AddTip(noFetchCtx, cm); err != nil {
				return nil, nil, err
			}
		}
	}
	return neg, completeHeldSet, nil
}

func validateAndDedupeUnconditionalTips(
	noFetchCtx context.Context,
	walkObjs object.Reader,
	raw []object.ID,
) ([]object.ID, []object.Commit, error) {
	if len(raw) == 0 {
		return nil, nil, nil
	}
	if walkObjs == nil {
		return nil, nil, &InvalidClientRequestError{
			Op:     "Fetch",
			Field:  "UnconditionalTips",
			Reason: "UnconditionalTips requires a local object.Reader",
		}
	}
	seen := make(map[object.ID]bool, len(raw))
	var ids []object.ID
	var commits []object.Commit
	for i, id := range raw {
		if seen[id] {
			continue
		}
		obj, err := walkObjs.Object(noFetchCtx, id)
		if err != nil {
			if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
				return nil, nil, &InvalidClientRequestError{
					Op:     "Fetch",
					Field:  fmt.Sprintf("UnconditionalTips[%d]", i),
					Value:  id.String(),
					Reason: "unconditional negotiation tip does not exist locally",
					Cause:  err,
				}
			}
			return nil, nil, err
		}
		seen[id] = true
		ids = append(ids, id)
		if cm, cErr := peelObjectToCommit(noFetchCtx, obj, walkObjs); cErr == nil && cm != nil {
			commits = append(commits, cm)
		}
	}
	return ids, commits, nil
}

func effectiveClientDepthSpec(opts FetchOptions) (DepthSpec, bool) {
	d := opts.Depth
	if opts.Unshallow {
		d = DepthSpec{
			Deepen: gitInfiniteDepth,
		}
	}
	hasExplicit := d.Deepen > 0 || d.DeepenSince.IsSet() || len(d.DeepenNot) > 0
	return d, hasExplicit
}

func readObservedShallowBoundary(noFetchCtx context.Context, opts FetchOptions) ([]object.ID, error) {
	if opts.Quarantine != nil {
		if obs := opts.Quarantine.ObservedBoundary(); len(obs) > 0 {
			return obs, nil
		}
	}
	if ss := resolveShallowSource(opts); ss != nil {
		sh, err := ss.ShallowBoundary(noFetchCtx)
		if err != nil {
			return nil, err
		}
		return object.NormalizeIDSet(sh), nil
	}
	return nil, nil
}

// executeProtocolFetchOverConv executes a protocol v0/v1/v2 fetch over `conv`.
func executeProtocolFetchOverConv(
	ctx context.Context,
	conv Conversation,
	existingV2 *openV2Session,
	expectedFmt object.Format,
	opts FetchOptions,
	wireLim WireLimits,
) (res FetchResult, retErr error) {
	noFetchCtx := promisor.WithoutFetch(ctx)
	res.Mode = TransferModeProtocol
	res.RequestedWantIDs = slices.Clone(opts.WantIDs)
	res.RequestedWantRefs = slices.Clone(opts.WantRefs)
	res.OriginalFilterSpec = opts.FilterSpec

	observedBoundary, err := readObservedShallowBoundary(noFetchCtx, opts)
	if err != nil {
		return res, err
	}
	res.ObservedBoundary = slices.Clone(observedBoundary)

	// an explicit bundle URI takes precedence over server discovery and runs before
	// negotiation!
	if opts.BundleURI != "" && hasBundleURIOpener(opts.BundleOpener) {
		bootRes, bErr := runFetchBundleBootstrap(ctx, expectedFmt, opts.BundleURI, nil, &opts)
		res.Bootstrap = &bootRes
		if bErr != nil {
			return res, bErr
		}
	}

	if existingV2 != nil {
		return executeV2FetchExchange(ctx, noFetchCtx, existingV2, expectedFmt, observedBoundary, opts, wireLim, &res)
	}

	if conv.Kind() == ConversationStateless {
		advR := conv.Advertisement()
		if advR == nil {
			return res, NewCarrierFailureError("stateless", ConversationStateless, "advertisement", conv.Metadata().Destination, "nil stateless advertisement reader", nil)
		}
		pr, err := NewProtocolReader(advR, ServiceUploadPack, opt.Unset[ProtocolVersion](), "advertisement", wireLim)
		if err != nil {
			return res, err
		}
		ver, err := DiscoverVersion(ctx, pr, ServiceUploadPack, wireLim)
		if err != nil {
			return res, err
		}
		res.Version = ver
		res.HasVersion = true
		if ver == ProtocolV2 {
			v2Adv, err := ReadV2Advertisement(ctx, pr, ServiceUploadPack, expectedFmt, wireLim)
			if err != nil {
				return res, err
			}
			selFmt, err := selectClientWireFormat(expectedFmt, v2Adv.Capabilities, ServiceUploadPack, ProtocolV2, "advertisement")
			if err != nil {
				return res, err
			}
			sess := &openV2Session{
				conv:   conv,
				adv:    v2Adv,
				format: selFmt,
			}
			return executeV2FetchExchange(ctx, noFetchCtx, sess, selFmt, observedBoundary, opts, wireLim, &res)
		}
		v0Adv, err := ReadV0Advertisement(ctx, pr, ServiceUploadPack, ver, expectedFmt, wireLim)
		if err != nil {
			return res, err
		}
		return executeV0FetchExchange(ctx, noFetchCtx, conv, nil, nil, v0Adv, observedBoundary, opts, wireLim, &res)
	}

	// Continuous stream:
	streamR := conv.Reader()
	streamW := conv.Writer()
	if streamR == nil || streamW == nil {
		return res, NewCarrierFailureError("stream", ConversationStream, "advertisement", conv.Metadata().Destination, "nil stream reader or writer", nil)
	}
	pr, err := NewProtocolReader(streamR, ServiceUploadPack, opt.Unset[ProtocolVersion](), "advertisement", wireLim)
	if err != nil {
		return res, err
	}
	pw, err := NewProtocolWriter(streamW, ServiceUploadPack, opt.Unset[ProtocolVersion](), "fetch", wireLim)
	if err != nil {
		return res, err
	}
	ver, err := DiscoverVersion(ctx, pr, ServiceUploadPack, wireLim)
	if err != nil {
		return res, err
	}
	res.Version = ver
	res.HasVersion = true
	if ver == ProtocolV2 {
		v2Adv, err := ReadV2Advertisement(ctx, pr, ServiceUploadPack, expectedFmt, wireLim)
		if err != nil {
			return res, err
		}
		selFmt, err := selectClientWireFormat(expectedFmt, v2Adv.Capabilities, ServiceUploadPack, ProtocolV2, "advertisement")
		if err != nil {
			return res, err
		}
		sess := &openV2Session{
			conv:   conv,
			pr:     pr,
			pw:     pw,
			adv:    v2Adv,
			format: selFmt,
		}
		return executeV2FetchExchange(ctx, noFetchCtx, sess, selFmt, observedBoundary, opts, wireLim, &res)
	}
	v0Adv, err := ReadV0Advertisement(ctx, pr, ServiceUploadPack, ver, expectedFmt, wireLim)
	if err != nil {
		return res, err
	}
	return executeV0FetchExchange(ctx, noFetchCtx, conv, pr, pw, v0Adv, observedBoundary, opts, wireLim, &res)
}

func executeV2FetchExchange(
	ctx context.Context,
	noFetchCtx context.Context,
	sess *openV2Session,
	format object.Format,
	observedBoundary []object.ID,
	opts FetchOptions,
	wireLim WireLimits,
	res *FetchResult,
) (FetchResult, error) {
	if expected, mismatch := checkFormatMatch(format, sess.format); mismatch {
		return *res, &object.FormatMismatchError{Expected: expected, Actual: sess.format}
	}
	format = sess.format
	res.Format = format
	res.Version = ProtocolV2
	res.HasVersion = true

	caps := sess.adv.Capabilities
	if !caps.Has("fetch") {
		return *res, &CapabilityMissingError{
			Service:    ServiceUploadPack,
			Version:    ProtocolV2,
			HasVersion: true,
			Phase:      "fetch",
			Feature:    "fetch",
			Advertised: caps,
			Reason:     "server did not advertise v2 fetch command",
		}
	}
	if len(opts.ServerOptions) > 0 && !caps.Has("server-option") {
		return *res, &CapabilityMissingError{
			Service:    ServiceUploadPack,
			Version:    ProtocolV2,
			HasVersion: true,
			Phase:      "fetch",
			Feature:    "server-option",
			Advertised: caps,
			Reason:     "server did not advertise server-option capability",
		}
	}
	fetchFeats := V2FeatureSet(caps, "fetch")

	// when EnableBundleURI is true (and no explicit BundleURI already ran) and the
	// server advertises `bundle-uri`, query the server's bundle list and bootstrap
	// before negotiation!
	if opts.BundleURI == "" && opts.EnableBundleURI && hasBundleURIOpener(opts.BundleOpener) && caps.Has("bundle-uri") {
		advList, listErr := roundTripV2BundleURI(ctx, sess, opts.ServerOptions, wireLim)
		if listErr != nil {
			if ctx.Err() != nil {
				return *res, ctx.Err()
			}
			res.Bootstrap = &BundleBootstrapResult{
				Notices: []string{fmt.Sprintf("bundle-uri command failed: %v", listErr)},
			}
		} else {
			bootRes, bErr := runFetchBundleBootstrap(ctx, format, convOriginURI(sess.conv), &advList, &opts)
			res.Bootstrap = &bootRes
			if bErr != nil {
				return *res, bErr
			}
		}
	}

	effDepth, hasExplicitDepth := effectiveClientDepthSpec(opts)
	needShallow := len(observedBoundary) > 0 || hasExplicitDepth
	if needShallow && !fetchFeats["shallow"] {
		return *res, &CapabilityMissingError{
			Service:    ServiceUploadPack,
			Version:    ProtocolV2,
			HasVersion: true,
			Phase:      "fetch",
			Feature:    "shallow",
			Advertised: caps,
			Reason:     "server did not advertise fetch=shallow",
		}
	}
	if len(opts.WantRefs) > 0 && !fetchFeats["ref-in-want"] {
		return *res, &CapabilityMissingError{
			Service:    ServiceUploadPack,
			Version:    ProtocolV2,
			HasVersion: true,
			Phase:      "fetch",
			Feature:    "ref-in-want",
			Advertised: caps,
			Reason:     "server did not advertise fetch=ref-in-want",
		}
	}

	// Promisor remote acceptance & `auto` filter resolution!
	var acceptedPromisorReply []string
	if rawProm, ok := caps.Value("promisor-remote"); ok && opts.PromisorAcceptance != nil {
		if advProms, pErr := ParsePromisorRemoteCapability(rawProm); pErr == nil {
			paOpts := *opts.PromisorAcceptance
			if !paOpts.Format.Valid() {
				paOpts.Format = format
			}
			if paOpts.Events == nil {
				paOpts.Events = opts.Events
			}
			paRes := EvaluatePromisorAcceptance(advProms, opts.ConfiguredPromisors, paOpts)
			res.PromisorAcceptance = paRes
			res.HasPromisorAcceptance = true
			acceptedPromisorReply = slices.Clone(paRes.ReplyNames)
		}
	}

	resolvedFilter := opts.FilterSpec
	if opts.FilterSpec == "auto" {
		if spec, ok := ResolveAutoFilterSpec(format, res.PromisorAcceptance.Accepted, opts.Events); ok {
			resolvedFilter = spec
		} else {
			resolvedFilter = ""
		}
	}
	if resolvedFilter != "" && !fetchFeats["filter"] {
		// NEVER fall back to an unfiltered fetch!
		return *res, &CapabilityMissingError{
			Service:    ServiceUploadPack,
			Version:    ProtocolV2,
			HasVersion: true,
			Phase:      "fetch",
			Feature:    "filter",
			Advertised: caps,
			Reason:     "server did not advertise fetch=filter",
		}
	}
	res.ResolvedFilterSpec = resolvedFilter
	res.PromisorRemote = opts.PromisorRemoteName
	res.MarkPromisor = opts.FromPromisor || resolvedFilter != ""
	if !opts.UnpromotedDelivery && !opts.DryRun && opts.Quarantine == nil && res.MarkPromisor && resolvePromisorStore(opts.Promisor, opts.Objects, opts.Persister) == nil {
		return *res, &object.CapabilityUnavailableError{
			Capability: "promisor.Persister",
			Subject:    "Fetch",
		}
	}

	// Obtain listing if caller didn't supply one and we have local tips (or want listing metadata).
	if opts.Listing != nil {
		res.Listing = *opts.Listing
	} else if caps.Has("ls-refs") && len(opts.WantRefs) == 0 && len(opts.LocalTips) > 0 {
		lsRes, lsErr := executeV2ListRefsOnSession(ctx, sess, DefaultListRefsOptions(), wireLim)
		if lsErr == nil {
			res.Listing = lsRes
		}
	}
	if opts.RejectShallowRemote && len(res.Listing.Shallow) > 0 && !hasExplicitDepth {
		return *res, &ShallowRemoteRefusedError{
			Phase:       "advertisement",
			DeclaredIDs: slices.Clone(res.Listing.Shallow),
			Reason:      "source repository is shallow",
		}
	}

	walkObjs := opts.Objects
	if walkObjs != nil {
		promSrc := resolvePromisorSource(opts.Promisor, opts.Objects, opts.Persister)
		walkObjs = wrapReaderWithAccelerators(walkObjs, opts.GraphAccelerator, nil, promSrc)
		if len(observedBoundary) > 0 {
			walkObjs = shallow.WithBoundaries(walkObjs, observedBoundary)
		}
	}

	uncondIDs, uncondCommits, err := validateAndDedupeUnconditionalTips(noFetchCtx, walkObjs, opts.UnconditionalTips)
	if err != nil {
		return *res, err
	}
	neg, completeHeld, err := buildSeededClientNegotiator(noFetchCtx, "Fetch", opts.Negotiator, opts.Refetch, hasExplicitDepth, walkObjs, res.Listing.Refs, opts.LocalTips, opts.WantIDs)
	if err != nil {
		return *res, err
	}
	for _, uid := range uncondIDs {
		if !slices.Contains(res.SentHaves, uid) {
			res.SentHaves = append(res.SentHaves, uid)
		}
	}
	for _, ucm := range uncondCommits {
		if err := neg.RecordHaveSent(noFetchCtx, ucm); err != nil {
			return *res, err
		}
	}

	// Filter out already-held wants unless Refetch or explicit depth is requested!
	var effectiveWantIDs []object.ID
	seenWant := make(map[object.ID]bool, len(opts.WantIDs))
	for _, wid := range opts.WantIDs {
		if seenWant[wid] {
			continue
		}
		seenWant[wid] = true
		if !opts.Refetch && !hasExplicitDepth && completeHeld[wid] {
			res.AlreadyHeldIDs = append(res.AlreadyHeldIDs, wid)
			continue
		}
		effectiveWantIDs = append(effectiveWantIDs, wid)
	}

	// return empty result without sending empty v2 fetch!
	if len(effectiveWantIDs) == 0 && len(opts.WantRefs) == 0 {
		res.ReplacementBoundary = slices.Clone(observedBoundary)
		if opts.UnpromotedDelivery {
			quar, qErr := openOrReuseFetchQuarantine(noFetchCtx, format, opts, observedBoundary)
			if qErr != nil {
				return *res, qErr
			}
			quar.mu.Lock()
			if !quar.hasBoundarySet {
				quar.replacementBoundary = slices.Clone(observedBoundary)
				quar.hasBoundarySet = true
			}
			quar.mu.Unlock()
			res.Quarantine = quar
		}
		return *res, nil
	}

	quar, err := openOrReuseFetchQuarantine(noFetchCtx, format, opts, observedBoundary)
	if err != nil {
		return *res, err
	}
	discardOwnedOnFailure := func() {
		if quar != nil && quar.owned {
			_ = quar.Discard()
		}
	}

	useSidebandAll := fetchFeats["sideband-all"]
	useIncludeTag := opts.TagFollowing == FetchTagsIncludeTag
	roundAllowance := initialHaveBatchSize
	unproductive := 0
	seenAck := false
	var commonReplay []object.ID
	commonReplaySet := make(map[object.ID]bool)

	var finalResp V2FetchResponse
	for {
		res.NegotiationRounds++
		var roundHaves []object.ID
		roundHaveSet := make(map[object.ID]bool)

		// Replay previously acknowledged common commits!
		for _, cid := range commonReplay {
			if !roundHaveSet[cid] {
				roundHaveSet[cid] = true
				roundHaves = append(roundHaves, cid)
			}
		}
		// Unconditional tips in every v2 round!
		for _, uid := range uncondIDs {
			if !roundHaveSet[uid] {
				roundHaveSet[uid] = true
				roundHaves = append(roundHaves, uid)
			}
		}
		// Negotiator-selected haves up to `roundAllowance` (clamped by `MaxUnproductiveHaves` once an ACK has arrived):
		algoAdded := 0
		for algoAdded < roundAllowance {
			if seenAck && opts.MaxUnproductiveHaves > 0 && unproductive >= opts.MaxUnproductiveHaves {
				break
			}
			hid, ok, nErr := neg.Next(noFetchCtx)
			if nErr != nil {
				discardOwnedOnFailure()
				return *res, nErr
			}
			if !ok {
				break
			}
			algoAdded++
			unproductive++
			if !roundHaveSet[hid] {
				roundHaveSet[hid] = true
				roundHaves = append(roundHaves, hid)
				res.SentHaves = append(res.SentHaves, hid)
			}
		}
		sendDone := algoAdded == 0 || (seenAck && opts.MaxUnproductiveHaves > 0 && unproductive >= opts.MaxUnproductiveHaves)

		v2Args := V2FetchArgs{
			Wants:       effectiveWantIDs,
			WantRefs:    opts.WantRefs,
			Haves:       roundHaves,
			Done:        sendDone,
			ThinPack:    opts.ThinPack,
			NoProgress:  opts.NoProgress,
			IncludeTag:  useIncludeTag,
			OFSDelta:    opts.OFSDelta,
			SidebandAll: useSidebandAll,
			Shallow:     observedBoundary,
			Depth:       effDepth,
			FilterSpec:  resolvedFilter,
		}
		rawArgs, encErr := EncodeV2FetchArgs(format, v2Args, caps)
		if encErr != nil {
			discardOwnedOnFailure()
			return *res, encErr
		}
		cmdReq := V2CommandRequest{
			Command:               "fetch",
			Format:                format,
			ServerOptions:         slices.Clone(opts.ServerOptions),
			AcceptedPromisorNames: slices.Clone(acceptedPromisorReply),
			Args:                  rawArgs,
		}

		resp, roundCloser, rErr := sendAndOpenV2FetchRound(ctx, sess, format, cmdReq, v2Args, opts.Events, wireLim)
		if rErr != nil {
			discardOwnedOnFailure()
			return *res, rErr
		}

		if resp.HasAcknowledgments {
			for _, ackID := range resp.Acknowledgments.ACKs {
				wasCommon, validAck, aErr := neg.Ack(noFetchCtx, ackID)
				if aErr != nil {
					if roundCloser != nil {
						_ = roundCloser.Close()
					}
					discardOwnedOnFailure()
					return *res, aErr
				}
				if !validAck && !slices.Contains(uncondIDs, ackID) {
					if roundCloser != nil {
						_ = roundCloser.Close()
					}
					discardOwnedOnFailure()
					return *res, &ProtocolError{
						Service:    ServiceUploadPack,
						Version:    ProtocolV2,
						HasVersion: true,
						Phase:      "acknowledgments",
						Direction:  pktline.DirectionRead,
						Field:      "ACK",
						Reason:     fmt.Sprintf("received ACK for %s which was not sent as have", ackID),
					}
				}
				if !wasCommon && !commonReplaySet[ackID] {
					unproductive = 0
				}
				seenAck = true
				if !commonReplaySet[ackID] {
					commonReplaySet[ackID] = true
					commonReplay = append(commonReplay, ackID)
				}
			}
		}

		if sendDone || (resp.HasAcknowledgments && resp.Acknowledgments.Ready) {
			// Ingest inline pack before closing `roundCloser`!
			if resp.HasPackfile() {
				rec, iErr := ingestPackIntoQuarantine(noFetchCtx, format, resp.Pack, quar, opts)
				if roundCloser != nil {
					_ = roundCloser.Close()
				}
				if iErr != nil {
					discardOwnedOnFailure()
					return *res, iErr
				}
				res.Receipts = append(res.Receipts, rec)
			} else if roundCloser != nil {
				_ = roundCloser.Close()
			}
			finalResp = resp
			break
		}
		if roundCloser != nil {
			_ = roundCloser.Close()
		}
		roundAllowance = nextHaveBatchSize(true, roundAllowance)
	}

	res.CommonIDs = slices.Clone(commonReplay)

	// Record wanted-refs bindings!
	if len(opts.WantRefs) > 0 {
		res.WantedRefs = make(map[reference.Name]object.ID, len(finalResp.WantedRefs))
		for _, wr := range finalResp.WantedRefs {
			res.WantedRefs[wr.Name] = wr.ID
		}
		var unresolved []reference.Name
		for _, reqRef := range opts.WantRefs {
			resolvedID, ok := res.WantedRefs[reqRef]
			if !ok || !resolvedID.IsSet() || resolvedID.IsNull() {
				unresolved = append(unresolved, reqRef)
				continue
			}
			if !slices.Contains(effectiveWantIDs, resolvedID) {
				effectiveWantIDs = append(effectiveWantIDs, resolvedID)
			}
		}
		if len(unresolved) > 0 {
			discardOwnedOnFailure()
			return *res, &FetchIncompleteError{
				Phase:              "wanted-refs",
				UnresolvedWantRefs: unresolved,
				Reason:             "server response omitted requested want-ref resolution",
			}
		}
	}
	res.ResolvedWants = slices.Clone(effectiveWantIDs)

	var shUpd ShallowUpdate
	hasRemoteShallow := false
	if finalResp.HasShallowInfo {
		shUpd = finalResp.ShallowInfo
		if len(shUpd.Shallow) > 0 && !hasExplicitDepth && len(shUpd.Unshallow) == 0 {
			hasRemoteShallow = true
		}
	}
	if opts.RejectShallowRemote && hasRemoteShallow && !hasExplicitDepth {
		discardOwnedOnFailure()
		return *res, &ShallowRemoteRefusedError{
			Phase:       "shallow-info",
			DeclaredIDs: slices.Clone(shUpd.Shallow),
			Reason:      "source repository is shallow",
		}
	}

	return finalizeFetchReceiptAndPublish(noFetchCtx, format, effectiveWantIDs, observedBoundary, shUpd, hasExplicitDepth, hasRemoteShallow, quar, opts, res)
}

func sendAndOpenV2FetchRound(
	ctx context.Context,
	sess *openV2Session,
	format object.Format,
	cmdReq V2CommandRequest,
	v2Args V2FetchArgs,
	events EventSink,
	wireLim WireLimits,
) (V2FetchResponse, io.Closer, error) {
	if sess.conv.Kind() == ConversationStateless {
		var reqBuf bytes.Buffer
		pw, err := NewProtocolWriter(&reqBuf, ServiceUploadPack, opt.Of(ProtocolV2), "fetch", wireLim)
		if err != nil {
			return V2FetchResponse{}, nil, err
		}
		if err := WriteV2CommandRequest(ctx, pw, cmdReq, sess.adv.Capabilities, wireLim); err != nil {
			return V2FetchResponse{}, nil, err
		}
		respRC, err := sess.conv.Round(ctx, NewBytesRoundRequest("fetch", reqBuf.Bytes(), false))
		if err != nil {
			return V2FetchResponse{}, nil, err
		}
		pr, err := NewProtocolReader(respRC, ServiceUploadPack, opt.Of(ProtocolV2), "fetch-response", wireLim)
		if err != nil {
			_ = respRC.Close()
			return V2FetchResponse{}, nil, err
		}
		resp, err := ReadV2FetchResponse(ctx, pr, format, v2Args, events, wireLim, nil)
		if err != nil {
			_ = respRC.Close()
			return V2FetchResponse{}, nil, err
		}
		return resp, respRC, nil
	}

	if err := WriteV2CommandRequest(ctx, sess.pw, cmdReq, sess.adv.Capabilities, wireLim); err != nil {
		return V2FetchResponse{}, nil, err
	}
	resp, err := ReadV2FetchResponse(ctx, sess.pr, format, v2Args, events, wireLim, nil)
	if err != nil {
		return V2FetchResponse{}, nil, err
	}
	return resp, nil, nil
}

func executeV0FetchExchange(
	ctx context.Context,
	noFetchCtx context.Context,
	conv Conversation,
	pr *pktline.Reader,
	pw *pktline.Writer,
	adv V0Advertisement,
	observedBoundary []object.ID,
	opts FetchOptions,
	wireLim WireLimits,
	res *FetchResult,
) (FetchResult, error) {
	format := adv.Format
	res.Format = format
	res.Version = adv.Version
	res.HasVersion = true

	listRes, lErr := buildV0ListResult(adv, DefaultListRefsOptions())
	if lErr == nil {
		res.Listing = listRes
	}
	caps := adv.Capabilities

	if len(opts.ServerOptions) > 0 {
		if pw != nil {
			_ = pw.WriteFlush(ctx)
		}
		return *res, &CapabilityMissingError{
			Service:    ServiceUploadPack,
			Version:    adv.Version,
			HasVersion: true,
			Phase:      "fetch",
			Feature:    "server-option",
			Advertised: caps,
			Reason:     "protocol v0/v1 does not support server-option",
		}
	}
	if len(opts.WantRefs) > 0 {
		if pw != nil {
			_ = pw.WriteFlush(ctx)
		}
		return *res, &CapabilityMissingError{
			Service:    ServiceUploadPack,
			Version:    adv.Version,
			HasVersion: true,
			Phase:      "fetch",
			Feature:    "ref-in-want",
			Advertised: caps,
			Reason:     "protocol v0/v1 does not support want-ref",
		}
	}
	if opts.FilterSpec != "" && opts.FilterSpec != "auto" && !caps.Has("filter") {
		if pw != nil {
			_ = pw.WriteFlush(ctx)
		}
		return *res, &CapabilityMissingError{
			Service:    ServiceUploadPack,
			Version:    adv.Version,
			HasVersion: true,
			Phase:      "fetch",
			Feature:    "filter",
			Advertised: caps,
			Reason:     "server did not advertise filter capability",
		}
	}

	effDepth, hasExplicitDepth := effectiveClientDepthSpec(opts)
	if opts.RejectShallowRemote && len(adv.Shallow) > 0 && !hasExplicitDepth {
		if pw != nil {
			_ = pw.WriteFlush(ctx)
		}
		return *res, &ShallowRemoteRefusedError{
			Phase:       "advertisement",
			DeclaredIDs: slices.Clone(adv.Shallow),
			Reason:      "source repository is shallow",
		}
	}
	if (len(observedBoundary) > 0 || hasExplicitDepth) && !caps.Has("shallow") {
		if pw != nil {
			_ = pw.WriteFlush(ctx)
		}
		return *res, &CapabilityMissingError{
			Service:    ServiceUploadPack,
			Version:    adv.Version,
			HasVersion: true,
			Phase:      "fetch",
			Feature:    "shallow",
			Advertised: caps,
			Reason:     "server did not advertise shallow capability",
		}
	}
	if effDepth.DeepenRelative && !caps.Has("deepen-relative") {
		if pw != nil {
			_ = pw.WriteFlush(ctx)
		}
		return *res, &CapabilityMissingError{
			Service:    ServiceUploadPack,
			Version:    adv.Version,
			HasVersion: true,
			Phase:      "fetch",
			Feature:    "deepen-relative",
			Advertised: caps,
			Reason:     "server did not advertise deepen-relative capability",
		}
	}
	if effDepth.DeepenSince.IsSet() && !caps.Has("deepen-since") {
		if pw != nil {
			_ = pw.WriteFlush(ctx)
		}
		return *res, &CapabilityMissingError{
			Service:    ServiceUploadPack,
			Version:    adv.Version,
			HasVersion: true,
			Phase:      "fetch",
			Feature:    "deepen-since",
			Advertised: caps,
			Reason:     "server did not advertise deepen-since capability",
		}
	}
	if len(effDepth.DeepenNot) > 0 && !caps.Has("deepen-not") {
		if pw != nil {
			_ = pw.WriteFlush(ctx)
		}
		return *res, &CapabilityMissingError{
			Service:    ServiceUploadPack,
			Version:    adv.Version,
			HasVersion: true,
			Phase:      "fetch",
			Feature:    "deepen-not",
			Advertised: caps,
			Reason:     "server did not advertise deepen-not capability",
		}
	}

	// Check v0/v1 ID want wire permissions!
	advTipSet := make(map[object.ID]bool, len(adv.Refs)*2)
	for _, r := range adv.Refs {
		advTipSet[r.ID] = true
		if r.HasPeeled && r.PeeledID.IsSet() {
			advTipSet[r.PeeledID] = true
		}
	}
	wantPerms := ParseWantPermissions(caps)
	for _, wid := range opts.WantIDs {
		if !advTipSet[wid] && !wantPerms.AllowTipInWant && !wantPerms.AllowReachableInWant {
			if pw != nil {
				_ = pw.WriteFlush(ctx)
			}
			return *res, &CapabilityMissingError{
				Service:    ServiceUploadPack,
				Version:    adv.Version,
				HasVersion: true,
				Phase:      "wants",
				Feature:    "allow-reachable-sha1-in-want",
				Advertised: caps,
				Reason:     fmt.Sprintf("unadvertised want %s is not permitted by v0/v1 server capabilities", wid),
			}
		}
	}

	resolvedFilter := opts.FilterSpec
	if resolvedFilter == "auto" {
		resolvedFilter = ""
	}
	res.ResolvedFilterSpec = resolvedFilter
	res.PromisorRemote = opts.PromisorRemoteName
	res.MarkPromisor = opts.FromPromisor || resolvedFilter != ""

	walkObjs := opts.Objects
	if walkObjs != nil {
		promSrc := resolvePromisorSource(opts.Promisor, opts.Objects, opts.Persister)
		walkObjs = wrapReaderWithAccelerators(walkObjs, opts.GraphAccelerator, nil, promSrc)
		if len(observedBoundary) > 0 {
			walkObjs = shallow.WithBoundaries(walkObjs, observedBoundary)
		}
	}
	uncondIDs, uncondCommits, err := validateAndDedupeUnconditionalTips(noFetchCtx, walkObjs, opts.UnconditionalTips)
	if err != nil {
		if pw != nil {
			_ = pw.WriteFlush(ctx)
		}
		return *res, err
	}
	neg, completeHeld, err := buildSeededClientNegotiator(noFetchCtx, "Fetch", opts.Negotiator, opts.Refetch, hasExplicitDepth, walkObjs, res.Listing.Refs, opts.LocalTips, opts.WantIDs)
	if err != nil {
		if pw != nil {
			_ = pw.WriteFlush(ctx)
		}
		return *res, err
	}

	var effectiveWantIDs []object.ID
	seenWant := make(map[object.ID]bool, len(opts.WantIDs))
	for _, wid := range opts.WantIDs {
		if seenWant[wid] {
			continue
		}
		seenWant[wid] = true
		if !opts.Refetch && !hasExplicitDepth && completeHeld[wid] {
			res.AlreadyHeldIDs = append(res.AlreadyHeldIDs, wid)
			continue
		}
		effectiveWantIDs = append(effectiveWantIDs, wid)
	}
	if len(effectiveWantIDs) == 0 {
		if pw != nil {
			_ = pw.WriteFlush(ctx)
		}
		res.ReplacementBoundary = slices.Clone(observedBoundary)
		if opts.UnpromotedDelivery {
			quar, qErr := openOrReuseFetchQuarantine(noFetchCtx, format, opts, observedBoundary)
			if qErr != nil {
				return *res, qErr
			}
			quar.mu.Lock()
			if !quar.hasBoundarySet {
				quar.replacementBoundary = slices.Clone(observedBoundary)
				quar.hasBoundarySet = true
			}
			quar.mu.Unlock()
			res.Quarantine = quar
		}
		return *res, nil
	}
	res.ResolvedWants = slices.Clone(effectiveWantIDs)

	quar, err := openOrReuseFetchQuarantine(noFetchCtx, format, opts, observedBoundary)
	if err != nil {
		if pw != nil {
			_ = pw.WriteFlush(ctx)
		}
		return *res, err
	}
	discardOwnedOnFailure := func() {
		if quar != nil && quar.owned {
			_ = quar.Discard()
		}
	}

	isStateless := conv.Kind() == ConversationStateless
	feats := V0FetchFeatures{
		SideBand64k:    caps.Has("side-band-64k"),
		SideBand:       !caps.Has("side-band-64k") && caps.Has("side-band"),
		ThinPack:       opts.ThinPack && caps.Has("thin-pack"),
		NoProgress:     opts.NoProgress && caps.Has("no-progress"),
		IncludeTag:     opts.TagFollowing == FetchTagsIncludeTag && caps.Has("include-tag"),
		OFSDelta:       opts.OFSDelta && caps.Has("ofs-delta"),
		Shallow:        (len(observedBoundary) > 0 || hasExplicitDepth) && caps.Has("shallow"),
		DeepenRelative: effDepth.DeepenRelative && caps.Has("deepen-relative"),
		Filter:         resolvedFilter != "" && caps.Has("filter"),
	}
	if caps.Has("multi_ack_detailed") {
		feats.MultiAckDetailed = true
		if isStateless && caps.Has("no-done") {
			feats.NoDone = true
		}
	} else if !isStateless && caps.Has("multi_ack") {
		feats.MultiAck = true
	} else if isStateless {
		discardOwnedOnFailure()
		return *res, &CapabilityMissingError{
			Service:    ServiceUploadPack,
			Version:    adv.Version,
			HasVersion: true,
			Phase:      "fetch",
			Feature:    "multi_ack_detailed",
			Advertised: caps,
			Reason:     "stateless v0/v1 fetch requires multi_ack_detailed",
		}
	}

	v0Req := V0FetchRequest{
		Format:     format,
		Wants:      effectiveWantIDs,
		Shallow:    observedBoundary,
		Depth:      DepthSpec{Deepen: effDepth.Deepen, DeepenSince: effDepth.DeepenSince, DeepenNot: slices.Clone(effDepth.DeepenNot), DeepenRelative: effDepth.DeepenRelative},
		FilterSpec: resolvedFilter,
		Features:   feats,
	}

	var shUpd ShallowUpdate
	var commonIDs []object.ID

	if isStateless {
		rec, shReply, cIDs, sErr := executeStatelessV0FetchLoop(ctx, noFetchCtx, conv, format, adv.Version, caps, v0Req, hasExplicitDepth, uncondIDs, uncondCommits, neg, quar, opts, wireLim, res)
		if sErr != nil {
			discardOwnedOnFailure()
			return *res, sErr
		}
		shUpd = shReply
		commonIDs = cIDs
		res.Receipts = append(res.Receipts, rec)
	} else {
		rec, shReply, cIDs, sErr := executeStreamV0FetchLoop(ctx, noFetchCtx, conv, pr, pw, format, adv.Version, caps, v0Req, hasExplicitDepth, uncondIDs, uncondCommits, neg, quar, opts, wireLim, res)
		if sErr != nil {
			discardOwnedOnFailure()
			return *res, sErr
		}
		shUpd = shReply
		commonIDs = cIDs
		res.Receipts = append(res.Receipts, rec)
	}
	res.CommonIDs = commonIDs

	hasRemoteShallow := len(adv.Shallow) > 0 && !hasExplicitDepth
	if hasRemoteShallow && len(shUpd.Shallow) == 0 {
		shUpd.Shallow = slices.Clone(adv.Shallow)
	}
	return finalizeFetchReceiptAndPublish(noFetchCtx, format, effectiveWantIDs, observedBoundary, shUpd, hasExplicitDepth, hasRemoteShallow, quar, opts, res)
}

func executeStatelessV0FetchLoop(
	ctx context.Context,
	noFetchCtx context.Context,
	conv Conversation,
	format object.Format,
	ver ProtocolVersion,
	caps CapabilityList,
	v0Req V0FetchRequest,
	hasExplicitDepth bool,
	uncondIDs []object.ID,
	uncondCommits []object.Commit,
	neg Negotiator,
	quar *FetchQuarantine,
	opts FetchOptions,
	wireLim WireLimits,
	res *FetchResult,
) (PackReceiptRecord, ShallowUpdate, []object.ID, error) {
	var shUpd ShallowUpdate
	// If `hasExplicitDepth`, perform stateless Round 1 depth-only exchange for shallow-list!
	if hasExplicitDepth {
		var r1Buf bytes.Buffer
		w1, err := NewProtocolWriter(&r1Buf, ServiceUploadPack, opt.Of(ver), "wants", wireLim)
		if err != nil {
			return PackReceiptRecord{}, shUpd, nil, err
		}
		if err := WriteV0FetchRequest(ctx, w1, v0Req, caps, ConversationStateless, ver, wireLim); err != nil {
			return PackReceiptRecord{}, shUpd, nil, err
		}
		rc1, err := conv.Round(ctx, NewBytesRoundRequest("wants", r1Buf.Bytes(), false))
		if err != nil {
			return PackReceiptRecord{}, shUpd, nil, err
		}
		rd1, err := NewProtocolReader(rc1, ServiceUploadPack, opt.Of(ver), "shallow", wireLim)
		if err != nil {
			_ = rc1.Close()
			return PackReceiptRecord{}, shUpd, nil, err
		}
		shUpd, err = ReadShallowReply(ctx, rd1, format, v0Req.Shallow, ver, wireLim)
		_ = rc1.Close()
		if err != nil {
			return PackReceiptRecord{}, shUpd, nil, err
		}
		res.NegotiationRounds++
	}

	for _, uid := range uncondIDs {
		if !slices.Contains(res.SentHaves, uid) {
			res.SentHaves = append(res.SentHaves, uid)
		}
	}
	for _, ucm := range uncondCommits {
		if err := neg.RecordHaveSent(noFetchCtx, ucm); err != nil {
			return PackReceiptRecord{}, shUpd, nil, err
		}
	}

	ackMode := EffectiveAckMode(v0Req.Features)
	sbMode := EffectiveSidebandMode(v0Req.Features)
	var commonReplay []object.ID
	commonSet := make(map[object.ID]bool)
	roundAllowance := initialHaveBatchSize
	unproductive := 0
	gotContinue := false
	peerReady := false

	for {
		var batchHaves []object.ID
		batchSet := make(map[object.ID]bool)
		for _, cid := range commonReplay {
			if !batchSet[cid] {
				batchSet[cid] = true
				batchHaves = append(batchHaves, cid)
			}
		}
		for _, uid := range uncondIDs {
			if !batchSet[uid] {
				batchSet[uid] = true
				batchHaves = append(batchHaves, uid)
			}
		}
		negExhausted := false
		algoAdded := 0
		if !peerReady {
			for algoAdded < roundAllowance {
				if gotContinue && opts.MaxUnproductiveHaves > 0 && unproductive >= opts.MaxUnproductiveHaves {
					break
				}
				hid, ok, nErr := neg.Next(noFetchCtx)
				if nErr != nil {
					return PackReceiptRecord{}, shUpd, nil, nErr
				}
				if !ok {
					negExhausted = true
					break
				}
				algoAdded++
				unproductive++
				if !batchSet[hid] {
					batchSet[hid] = true
					batchHaves = append(batchHaves, hid)
					res.SentHaves = append(res.SentHaves, hid)
				}
			}
		}

		giveUp := gotContinue && opts.MaxUnproductiveHaves > 0 && unproductive >= opts.MaxUnproductiveHaves
		sendDone := peerReady || negExhausted || giveUp
		if !sendDone {
			roundAllowance = nextHaveBatchSize(true, roundAllowance)
		}
		res.NegotiationRounds++

		var reqBuf bytes.Buffer
		pw, err := NewProtocolWriter(&reqBuf, ServiceUploadPack, opt.Of(ver), "wants", wireLim)
		if err != nil {
			return PackReceiptRecord{}, shUpd, nil, err
		}
		if err := WriteV0FetchRequest(ctx, pw, v0Req, caps, ConversationStateless, ver, wireLim); err != nil {
			return PackReceiptRecord{}, shUpd, nil, err
		}
		if err := WriteHaveBatch(ctx, pw, format, HaveBatch{Haves: batchHaves, Done: sendDone}, ver, wireLim); err != nil {
			return PackReceiptRecord{}, shUpd, nil, err
		}

		respRC, err := conv.Round(ctx, NewBytesRoundRequest("negotiation", reqBuf.Bytes(), false))
		if err != nil {
			return PackReceiptRecord{}, shUpd, nil, err
		}
		rd, err := NewProtocolReader(respRC, ServiceUploadPack, opt.Of(ver), "negotiation", wireLim)
		if err != nil {
			_ = respRC.Close()
			return PackReceiptRecord{}, shUpd, nil, err
		}
		if hasExplicitDepth {
			if _, sErr := ReadShallowReply(ctx, rd, format, v0Req.Shallow, ver, wireLim); sErr != nil {
				_ = respRC.Close()
				return PackReceiptRecord{}, shUpd, nil, sErr
			}
		}

		gotReady := false
		gotFinal := false
		for {
			ackPkt, aErr := ReadAckPacket(ctx, rd, format, ackMode, ver, wireLim)
			if aErr != nil {
				_ = respRC.Close()
				return PackReceiptRecord{}, shUpd, nil, aErr
			}
			if ackPkt.Kind == AckNAK {
				if gotReady && v0Req.Features.NoDone && !sendDone {
					continue
				}
				break
			}
			if ackPkt.Kind == AckFinal {
				if ackPkt.ID.IsSet() && !commonSet[ackPkt.ID] {
					_, validAck, err := neg.Ack(noFetchCtx, ackPkt.ID)
					if err != nil {
						_ = respRC.Close()
						return PackReceiptRecord{}, shUpd, nil, err
					}
					if !validAck && !slices.Contains(uncondIDs, ackPkt.ID) {
						_ = respRC.Close()
						return PackReceiptRecord{}, shUpd, nil, &ProtocolError{Service: ServiceUploadPack, Version: ver, HasVersion: true, Phase: "negotiation", Direction: pktline.DirectionRead, Field: "ACK", Reason: "unexpected ACK ID"}
					}
					commonSet[ackPkt.ID] = true
					commonReplay = append(commonReplay, ackPkt.ID)
				}
				gotFinal = true
				break
			}
			// AckCommon / AckContinue / AckReady:
			wasCommon, validAck, err := neg.Ack(noFetchCtx, ackPkt.ID)
			if err != nil {
				_ = respRC.Close()
				return PackReceiptRecord{}, shUpd, nil, err
			}
			if !validAck && !slices.Contains(uncondIDs, ackPkt.ID) {
				_ = respRC.Close()
				return PackReceiptRecord{}, shUpd, nil, &ProtocolError{Service: ServiceUploadPack, Version: ver, HasVersion: true, Phase: "negotiation", Direction: pktline.DirectionRead, Field: "ACK", Reason: "unexpected ACK ID"}
			}
			if !wasCommon && !commonSet[ackPkt.ID] {
				unproductive = 0
			}
			if !commonSet[ackPkt.ID] {
				commonSet[ackPkt.ID] = true
				commonReplay = append(commonReplay, ackPkt.ID)
			}
			gotContinue = true
			if ackPkt.Kind == AckReady {
				gotReady = true
				peerReady = true
			}
		}

		if sendDone || (gotReady && v0Req.Features.NoDone) || gotFinal {
			ps, pErr := ReadV0PackStream(ctx, rd, nil, sbMode, opts.Events, ver, wireLim, nil)
			if pErr != nil {
				_ = respRC.Close()
				return PackReceiptRecord{}, shUpd, nil, pErr
			}
			rec, iErr := ingestPackIntoQuarantine(noFetchCtx, format, ps, quar, opts)
			_ = ps.Close()
			_ = respRC.Close()
			if iErr != nil {
				return PackReceiptRecord{}, shUpd, nil, iErr
			}
			return rec, shUpd, commonReplay, nil
		}
		_ = respRC.Close()
	}
}

func executeStreamV0FetchLoop(
	ctx context.Context,
	noFetchCtx context.Context,
	conv Conversation,
	pr *pktline.Reader,
	pw *pktline.Writer,
	format object.Format,
	ver ProtocolVersion,
	caps CapabilityList,
	v0Req V0FetchRequest,
	hasExplicitDepth bool,
	uncondIDs []object.ID,
	uncondCommits []object.Commit,
	neg Negotiator,
	quar *FetchQuarantine,
	opts FetchOptions,
	wireLim WireLimits,
	res *FetchResult,
) (PackReceiptRecord, ShallowUpdate, []object.ID, error) {
	var shUpd ShallowUpdate
	if err := WriteV0FetchRequest(ctx, pw, v0Req, caps, ConversationStream, ver, wireLim); err != nil {
		return PackReceiptRecord{}, shUpd, nil, err
	}
	if hasExplicitDepth {
		var sErr error
		shUpd, sErr = ReadShallowReply(ctx, pr, format, v0Req.Shallow, ver, wireLim)
		if sErr != nil {
			return PackReceiptRecord{}, shUpd, nil, sErr
		}
	}

	ackMode := EffectiveAckMode(v0Req.Features)
	sbMode := EffectiveSidebandMode(v0Req.Features)
	var commonIDs []object.ID
	commonSet := make(map[object.ID]bool)

	var pendingBatch []object.ID
	batchTarget := initialHaveBatchSize
	sentFirstBatch := false
	flushes := 0
	unproductive := 0
	gotContinue := false
	gotReady := false
	gotFinalAck := false
	multiAckActive := ackMode != AckModeSingle
	hasAckedAny := false

	for _, uid := range uncondIDs {
		pendingBatch = append(pendingBatch, uid)
		res.SentHaves = append(res.SentHaves, uid)
	}
	for _, ucm := range uncondCommits {
		if err := neg.RecordHaveSent(noFetchCtx, ucm); err != nil {
			return PackReceiptRecord{}, shUpd, nil, err
		}
	}

	readRawAckRound := func(readCtx context.Context) ([]AckPacket, error) {
		var pkts []AckPacket
		for {
			ackPkt, aErr := ReadAckPacket(readCtx, pr, format, ackMode, ver, wireLim)
			if aErr != nil {
				return pkts, aErr
			}
			pkts = append(pkts, ackPkt)
			if ackPkt.Kind == AckNAK || ackPkt.Kind == AckFinal || ackMode == AckModeSingle {
				return pkts, nil
			}
		}
	}

	applyAckRound := func(pkts []AckPacket) error {
		for _, ackPkt := range pkts {
			if ackPkt.Kind == AckNAK {
				return nil
			}
			if ackPkt.Kind == AckFinal {
				if ackPkt.ID.IsSet() {
					_, validAck, err := neg.Ack(noFetchCtx, ackPkt.ID)
					if err != nil {
						return err
					}
					if !validAck && !slices.Contains(uncondIDs, ackPkt.ID) {
						return &ProtocolError{Service: ServiceUploadPack, Version: ver, HasVersion: true, Phase: "negotiation", Direction: pktline.DirectionRead, Field: "ACK", Reason: "unexpected ACK ID"}
					}
					if !commonSet[ackPkt.ID] {
						commonSet[ackPkt.ID] = true
						commonIDs = append(commonIDs, ackPkt.ID)
					}
				}
				gotFinalAck = true
				hasAckedAny = true
				multiAckActive = false
				flushes = 0
				return nil
			}
			wasCommon, validAck, err := neg.Ack(noFetchCtx, ackPkt.ID)
			if err != nil {
				return err
			}
			if !validAck && !slices.Contains(uncondIDs, ackPkt.ID) {
				return &ProtocolError{Service: ServiceUploadPack, Version: ver, HasVersion: true, Phase: "negotiation", Direction: pktline.DirectionRead, Field: "ACK", Reason: "unexpected ACK ID"}
			}
			if !wasCommon && !commonSet[ackPkt.ID] {
				unproductive = 0
			}
			hasAckedAny = true
			gotContinue = true
			if !commonSet[ackPkt.ID] {
				commonSet[ackPkt.ID] = true
				commonIDs = append(commonIDs, ackPkt.ID)
			}
			if ackPkt.Kind == AckReady {
				gotReady = true
			}
			if ackMode == AckModeSingle {
				gotFinalAck = true
				multiAckActive = false
				flushes = 0
				return nil
			}
		}
		return nil
	}

	for !gotFinalAck {
		if gotContinue && opts.MaxUnproductiveHaves > 0 && unproductive >= opts.MaxUnproductiveHaves {
			break
		}
		hid, ok, nErr := neg.Next(noFetchCtx)
		if nErr != nil {
			return PackReceiptRecord{}, shUpd, nil, nErr
		}
		if !ok {
			break
		}
		pendingBatch = append(pendingBatch, hid)
		res.SentHaves = append(res.SentHaves, hid)
		unproductive++
		if gotContinue && opts.MaxUnproductiveHaves > 0 && unproductive >= opts.MaxUnproductiveHaves {
			break
		}

		if len(pendingBatch) >= batchTarget {
			res.NegotiationRounds++
			batchToSend := pendingBatch
			pendingBatch = nil
			batchTarget = nextHaveBatchSize(false, batchTarget)

			// Continuous stream first-batch pipelining: keep one window ahead!
			if !sentFirstBatch {
				sentFirstBatch = true
				if err := WriteHaveBatch(ctx, pw, format, HaveBatch{Haves: batchToSend, Done: false}, ver, wireLim); err != nil {
					return PackReceiptRecord{}, shUpd, nil, err
				}
				flushes++
				continue
			}

			// Read the previous window's ACK round concurrently with writing `batchToSend`
			// so unbuffered or small-window full-duplex streams never deadlock!
			flushes++
			type rawAckRes struct {
				pkts []AckPacket
				err  error
			}
			roundCtx, cancelRound := context.WithCancel(ctx)
			ackCh := make(chan rawAckRes, 1)
			go func() {
				pkts, rErr := readRawAckRound(roundCtx)
				ackCh <- rawAckRes{pkts: pkts, err: rErr}
			}()
			wErr := WriteHaveBatch(ctx, pw, format, HaveBatch{Haves: batchToSend, Done: false}, ver, wireLim)
			if wErr != nil {
				cancelRound()
				if hc, ok := conv.(HalfCloser); ok {
					_ = hc.CloseWrite()
				}
			}
			ar := <-ackCh
			cancelRound()
			if wErr != nil {
				if ar.err != nil && !errors.Is(ar.err, context.Canceled) {
					return PackReceiptRecord{}, shUpd, nil, ar.err
				}
				return PackReceiptRecord{}, shUpd, nil, wErr
			}
			if ar.err != nil {
				return PackReceiptRecord{}, shUpd, nil, ar.err
			}
			if err := applyAckRound(ar.pkts); err != nil {
				return PackReceiptRecord{}, shUpd, nil, err
			}
			if gotFinalAck {
				break
			}
			flushes--
			if gotContinue && opts.MaxUnproductiveHaves > 0 && unproductive >= opts.MaxUnproductiveHaves {
				break
			}
			if gotReady {
				break
			}
		}
	}

	// Continuous stream always terminates negotiation by sending `done`!
	res.NegotiationRounds++
	doneBatch := pendingBatch
	pendingBatch = nil
	if !hasAckedAny {
		multiAckActive = false
		flushes++
	}
	initFlushes := flushes
	initMultiAck := multiAckActive

	type drainRes struct {
		pkts []AckPacket
		err  error
	}
	drainCtx, cancelDrain := context.WithCancel(ctx)
	drainCh := make(chan drainRes, 1)
	go func() {
		var pkts []AckPacket
		remFlushes := initFlushes
		remMulti := initMultiAck
		for remFlushes > 0 || remMulti {
			ackPkt, aErr := ReadAckPacket(drainCtx, pr, format, ackMode, ver, wireLim)
			if aErr != nil {
				drainCh <- drainRes{pkts: pkts, err: aErr}
				return
			}
			pkts = append(pkts, ackPkt)
			if ackPkt.Kind == AckNAK {
				remFlushes--
				continue
			}
			if ackPkt.Kind == AckFinal {
				break
			}
			remMulti = true
		}
		drainCh <- drainRes{pkts: pkts}
	}()
	wDoneErr := WriteHaveBatch(ctx, pw, format, HaveBatch{Haves: doneBatch, Done: true}, ver, wireLim)
	if wDoneErr != nil {
		cancelDrain()
		if hc, ok := conv.(HalfCloser); ok {
			_ = hc.CloseWrite()
		}
	}
	dr := <-drainCh
	cancelDrain()
	if wDoneErr != nil {
		if dr.err != nil && !errors.Is(dr.err, context.Canceled) {
			return PackReceiptRecord{}, shUpd, nil, dr.err
		}
		return PackReceiptRecord{}, shUpd, nil, wDoneErr
	}
	if dr.err != nil {
		return PackReceiptRecord{}, shUpd, nil, dr.err
	}
	for _, ackPkt := range dr.pkts {
		if ackPkt.ID.IsSet() {
			_, validAck, err := neg.Ack(noFetchCtx, ackPkt.ID)
			if err != nil {
				return PackReceiptRecord{}, shUpd, nil, err
			}
			if !validAck && !slices.Contains(uncondIDs, ackPkt.ID) {
				return PackReceiptRecord{}, shUpd, nil, &ProtocolError{Service: ServiceUploadPack, Version: ver, HasVersion: true, Phase: "negotiation", Direction: pktline.DirectionRead, Field: "ACK", Reason: "unexpected ACK ID"}
			}
			if !commonSet[ackPkt.ID] {
				commonSet[ackPkt.ID] = true
				commonIDs = append(commonIDs, ackPkt.ID)
			}
		}
	}

	ps, pErr := ReadV0PackStream(ctx, pr, nil, sbMode, opts.Events, ver, wireLim, nil)
	if pErr != nil {
		return PackReceiptRecord{}, shUpd, nil, pErr
	}
	rec, iErr := ingestPackIntoQuarantine(noFetchCtx, format, ps, quar, opts)
	_ = ps.Close()
	if iErr != nil {
		return PackReceiptRecord{}, shUpd, nil, iErr
	}
	return rec, shUpd, commonIDs, nil
}

func ingestBoundedTransportPack(
	ctx context.Context,
	format object.Format,
	r io.Reader,
	ingOpts pack.IngestOptions,
	maxPack, maxWhole, maxDelta, maxDepth, maxWorkspace uint64,
) (*pack.IngestResult, error) {
	if maxPack == 0 {
		var probe [1]byte
		n, rErr := r.Read(probe[:])
		if n > 0 {
			return nil, &pack.LimitExceededError{
				Kind:     pack.LimitInputBytes,
				Limit:    0,
				Observed: uint64(n),
			}
		}
		if rErr != nil && !errors.Is(rErr, io.EOF) {
			return nil, rErr
		}
		r = bytes.NewReader(nil)
	}
	ingOpts.MaxInputBytes = maxPack
	ingOpts.MaxWholeObjectBytes = max(1, maxWhole)
	ingOpts.MaxDeltaResultBytes = max(1, maxDelta)
	ingOpts.MaxDeltaChainDepth = max(1, maxDepth)
	ingOpts.MaxWorkspaceBytes = max(1, maxWorkspace)

	ingRes, err := pack.Ingest(ctx, format, r, ingOpts)
	if err != nil {
		return nil, err
	}
	wireCount := max(0, len(ingRes.Entries)-len(ingRes.ExternalBaseIDs))
	for _, e := range ingRes.Entries[:wireCount] {
		if maxDepth == 0 && e.WireType.IsDelta() {
			return nil, &pack.LimitExceededError{
				Kind:     pack.LimitDeltaChainDepth,
				Limit:    0,
				Observed: 1,
				Offset:   e.Offset,
			}
		}
		if maxDelta == 0 && e.WireType.IsDelta() && e.Size > 0 {
			return nil, &pack.LimitExceededError{
				Kind:     pack.LimitDeltaResultBytes,
				Limit:    0,
				Observed: e.Size,
				Offset:   e.Offset,
			}
		}
		if maxWhole == 0 && !e.WireType.IsDelta() && e.Size > 0 {
			return nil, &pack.LimitExceededError{
				Kind:     pack.LimitWholeObjectBytes,
				Limit:    0,
				Observed: e.Size,
				Offset:   e.Offset,
			}
		}
		if maxWorkspace == 0 && e.Size > 0 {
			return nil, &pack.LimitExceededError{
				Kind:     pack.LimitWorkspaceBytes,
				Limit:    0,
				Observed: e.Size,
				Offset:   e.Offset,
			}
		}
	}
	return ingRes, nil
}

type sidebandPackByteReader struct {
	r            io.Reader
	buf          [16 * 1024]byte
	pos          int
	n            int
	remAllowance uint64
	unlimited    bool
	pendingErr   error
}

func (s *sidebandPackByteReader) Read(p []byte) (int, error) {
	if s.pos < s.n {
		copied := copy(p, s.buf[s.pos:s.n])
		s.pos += copied
		return copied, nil
	}
	if s.pendingErr != nil {
		err := s.pendingErr
		s.pendingErr = nil
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	if !s.unlimited {
		if s.remAllowance == 0 {
			return 0, io.EOF
		}
		if uint64(len(p)) > s.remAllowance {
			p = p[:int(s.remAllowance)]
		}
	}
	nr, err := s.r.Read(p)
	if nr > 0 && !s.unlimited {
		s.remAllowance -= min(s.remAllowance, uint64(nr))
	}
	return nr, err
}

func (s *sidebandPackByteReader) ReadByte() (byte, error) {
	for s.pos >= s.n {
		if s.pendingErr != nil {
			err := s.pendingErr
			s.pendingErr = nil
			return 0, err
		}
		toRead := len(s.buf)
		if !s.unlimited {
			if s.remAllowance == 0 {
				return 0, io.EOF
			}
			toRead = int(min(uint64(toRead), s.remAllowance))
		}
		for zeroReads := 0; ; {
			nr, err := s.r.Read(s.buf[:toRead])
			if nr > 0 {
				s.pos, s.n = 0, nr
				if !s.unlimited {
					s.remAllowance -= min(s.remAllowance, uint64(nr))
				}
				if err != nil {
					s.pendingErr = err
				}
				break
			}
			if err != nil {
				return 0, err
			}
			if zeroReads++; zeroReads >= 100 {
				return 0, io.ErrNoProgress
			}
		}
	}
	b := s.buf[s.pos]
	s.pos++
	return b, nil
}

func ingestPackIntoQuarantine(
	noFetchCtx context.Context,
	format object.Format,
	r io.Reader,
	quar *FetchQuarantine,
	opts FetchOptions,
) (PackReceiptRecord, error) {
	needRawPack := opts.UnpromotedDelivery || opts.Quarantine != nil || opts.Publisher != nil || objectCanPublishPack(opts.Persister)
	ingestReader := r
	var sbr *sidebandPackByteReader
	if ps, ok := r.(*PackStream); ok && ps != nil && ps.demux != nil && opts.MaxPackBytes > 0 {
		allowance := uint64(math.MaxUint64)
		if opts.MaxPackBytes < math.MaxUint64 {
			allowance = opts.MaxPackBytes + 1
		}
		sbr = &sidebandPackByteReader{
			r:            ps,
			remAllowance: allowance,
		}
		ingestReader = sbr
	}
	ingRes, err := ingestBoundedTransportPack(
		noFetchCtx,
		format,
		ingestReader,
		pack.IngestOptions{
			Store:      quar.staging,
			BaseSource: quar.unionView,
			AllowThin:  true,
			FixThin:    needRawPack,
		},
		opts.MaxPackBytes,
		opts.MaxWholeObjectBytes,
		opts.MaxDeltaResultBytes,
		opts.MaxDeltaChainDepth,
		opts.MaxWorkspaceBytes,
	)
	if err != nil {
		return PackReceiptRecord{}, err
	}
	if sbr != nil {
		sbr.unlimited = true
		ingestReader = sbr
	}
	// Drain any trailing sideband keepalive / flush frames cleanly!
	_, _ = io.Copy(io.Discard, ingestReader)

	wireEntryCount := max(0, len(ingRes.Entries)-len(ingRes.ExternalBaseIDs))
	entryIDs := make([]object.ID, 0, wireEntryCount)
	for _, e := range ingRes.Entries[:wireEntryCount] {
		entryIDs = append(entryIDs, e.ID)
	}
	idxEntries := make([]pack.IndexEntry, len(ingRes.Entries))
	for i, e := range ingRes.Entries {
		idxEntries[i] = pack.IndexEntry{
			ID:       e.ID,
			Offset:   e.Offset,
			CRC32:    e.CRC32,
			HasCRC32: true,
		}
	}
	rec := PackReceiptRecord{
		Checksum:        ingRes.PackChecksum,
		EntryCount:      wireEntryCount,
		EntryIDs:        entryIDs,
		ExternalBaseIDs: object.NormalizeIDSet(ingRes.ExternalBaseIDs),
		BytesConsumed:   ingRes.ConsumedBytes,
		IndexEntries:    idxEntries,
	}
	if needRawPack && len(ingRes.FixedThinPack) > 0 {
		cloned := slices.Clone(ingRes.FixedThinPack)
		rec.PackSource = bytes.NewReader(cloned)
		rec.PackSize = int64(len(cloned))
	}
	quar.mu.Lock()
	quar.receipts = append(quar.receipts, rec)
	quar.mu.Unlock()
	return rec, nil
}

func objectCanPublishPack(p object.Persister) bool {
	if p == nil {
		return false
	}
	_, ok := object.UnwrapAs[pack.IndexedPackPublisher](p)
	return ok
}

func checkFormatMatch(a, b object.Format) (object.Format, bool) {
	if a.Valid() && b.Valid() && a != b {
		return a, true
	}
	return a, false
}

// finalizeFetchReceiptAndPublish validates shallow-update rules, receiving
// object checks, wanted-ID completeness, and either returns `quar` unpromoted
// or promotes admitted objects + shallow boundary + promisor marks!
func finalizeFetchReceiptAndPublish(
	noFetchCtx context.Context,
	format object.Format,
	resolvedWants []object.ID,
	observedBoundary []object.ID,
	shUpd ShallowUpdate,
	hasExplicitDepth bool,
	hasRemoteShallow bool,
	quar *FetchQuarantine,
	opts FetchOptions,
	res *FetchResult,
) (FetchResult, error) {
	discardOwned := func() {
		if quar != nil && quar.owned {
			_ = quar.Discard()
		}
	}

	// Collect distinct obtained entry IDs!
	obtainedSet := make(map[object.ID]bool)
	if len(res.ObtainedIDs) > 0 {
		for _, id := range res.ObtainedIDs {
			obtainedSet[id] = true
			if !slices.Contains(res.ReceivedTags, id) {
				if obj, oErr := quar.staging.Object(noFetchCtx, id); oErr == nil && obj.Kind() == object.KindTag {
					res.ReceivedTags = append(res.ReceivedTags, id)
				}
			}
		}
	}
	for _, rec := range res.Receipts {
		for _, id := range rec.EntryIDs {
			if !obtainedSet[id] {
				obtainedSet[id] = true
				res.ObtainedIDs = append(res.ObtainedIDs, id)
				if obj, oErr := quar.staging.Object(noFetchCtx, id); oErr == nil && obj.Kind() == object.KindTag {
					res.ReceivedTags = append(res.ReceivedTags, id)
				}
			}
		}
	}

	// Compute replacement shallow boundary & per-want shallow refusals!
	obsSet := make(map[object.ID]bool, len(observedBoundary))
	for _, id := range observedBoundary {
		obsSet[id] = true
	}
	unshallowSet := make(map[object.ID]bool, len(shUpd.Unshallow))
	for _, id := range shUpd.Unshallow {
		if !obsSet[id] {
			discardOwned()
			return *res, &ProtocolError{
				Service:    ServiceUploadPack,
				Version:    res.Version,
				HasVersion: res.HasVersion,
				Phase:      "shallow",
				Direction:  pktline.DirectionRead,
				Field:      "unshallow",
				Reason:     fmt.Sprintf("peer sent unshallow for %s which is not in local shallow boundary", id),
			}
		}
		unshallowSet[id] = true
	}

	var newRemoteRoots []object.ID
	for _, id := range shUpd.Shallow {
		if !obsSet[id] {
			newRemoteRoots = append(newRemoteRoots, id)
		}
	}
	newRemoteRootSet := make(map[object.ID]bool, len(newRemoteRoots))
	for _, id := range newRemoteRoots {
		newRemoteRootSet[id] = true
	}

	refusedWants := make(map[object.ID]bool)
	admittedNewRoots := make(map[object.ID]bool)

	if hasExplicitDepth || opts.CloneMode || !hasRemoteShallow {
		for _, id := range newRemoteRoots {
			if hasObj, _ := hasInUnion(noFetchCtx, quar.unionView, id); hasObj {
				admittedNewRoots[id] = true
			}
		}
	} else if len(newRemoteRoots) > 0 {
		// Remote is shallow and caller made NO explicit depth request!
		for _, wid := range resolvedWants {
			reqRoots, rErr := findReachableRemoteShallowRoots(noFetchCtx, quar.unionView, wid, observedBoundary, newRemoteRootSet)
			if rErr != nil {
				discardOwned()
				return *res, rErr
			}
			if len(reqRoots) > 0 {
				if opts.UpdateShallow {
					for _, rr := range reqRoots {
						admittedNewRoots[rr] = true
					}
				} else {
					refusedWants[wid] = true
					res.ShallowRefusals = append(res.ShallowRefusals, ShallowUpdateRefusedError{
						WantedID:      wid,
						RequiredRoots: reqRoots,
						Reason:        "shallow roots are not allowed to be updated",
					})
				}
			}
		}
	}

	var replacement []object.ID
	for _, id := range observedBoundary {
		if !unshallowSet[id] {
			replacement = append(replacement, id)
		}
	}
	for _, id := range newRemoteRoots {
		if admittedNewRoots[id] {
			replacement = append(replacement, id)
		}
	}
	replacement = object.NormalizeIDSet(replacement)
	res.ReplacementBoundary = slices.Clone(replacement)
	res.BoundaryChanged = !slices.Equal(observedBoundary, replacement)

	// Receiving object check!
	if opts.EnableObjectCheck && len(res.ObtainedIDs) > 0 {
		if chkErr := evaluateArrivedObjectCheck(noFetchCtx, format, opts, quar, res.ObtainedIDs, replacement, res.MarkPromisor); chkErr != nil {
			discardOwned()
			return *res, chkErr
		}
	}

	// Determine admitted wants and verify completeness!
	var admittedWants []object.ID
	var missingWants []object.ID
	checkView := quar.unionView
	if len(replacement) > 0 {
		checkView = shallow.WithBoundaries(checkView, replacement)
	}
	for _, wid := range resolvedWants {
		if refusedWants[wid] {
			continue
		}
		admittedWants = append(admittedWants, wid)
		ok, hErr := hasInUnion(noFetchCtx, checkView, wid)
		if hErr != nil {
			discardOwned()
			return *res, hErr
		}
		if !ok {
			missingWants = append(missingWants, wid)
		}
	}
	if len(missingWants) > 0 {
		discardOwned()
		return *res, &FetchIncompleteError{
			Phase:        "complete",
			MissingWants: missingWants,
			Reason:       "peer pack did not supply all requested want objects",
		}
	}

	// Compute admitted subset of received objects!
	var admittedReceived []object.ID
	if len(refusedWants) == 0 {
		admittedReceived = slices.Clone(res.ObtainedIDs)
	} else if len(admittedWants) > 0 {
		subset, sErr := computeAdmittedReceivedClosure(noFetchCtx, checkView, admittedWants, res.ReceivedTags, obtainedSet)
		if sErr != nil {
			discardOwned()
			return *res, sErr
		}
		admittedReceived = subset
	}
	res.AdmittedIDs = slices.Clone(admittedReceived)

	quar.mu.Lock()
	if opts.Quarantine != nil && quar.hasBoundarySet {
		// Merge state on caller-supplied shared quarantine (e.g. primary fetch + tag
		// backfill) without clobbering primary admitted objects or shallow boundary
		// updates!
		if res.BoundaryChanged {
			quar.replacementBoundary = slices.Clone(replacement)
			quar.boundaryChanged = true
		}
		quar.admittedIDs = appendUniqueIDs(quar.admittedIDs, admittedReceived)
		if res.PromisorRemote != "" {
			quar.promisorRemote = res.PromisorRemote
		}
		if res.OriginalFilterSpec != "" {
			quar.originalFilterSpec = res.OriginalFilterSpec
		}
		if res.ResolvedFilterSpec != "" {
			quar.resolvedFilterSpec = res.ResolvedFilterSpec
		}
		quar.markPromisor = quar.markPromisor || res.MarkPromisor
	} else {
		quar.replacementBoundary = slices.Clone(replacement)
		quar.boundaryChanged = res.BoundaryChanged
		quar.hasBoundarySet = true
		quar.promisorRemote = res.PromisorRemote
		quar.originalFilterSpec = res.OriginalFilterSpec
		quar.resolvedFilterSpec = res.ResolvedFilterSpec
		quar.markPromisor = res.MarkPromisor
		quar.admittedIDs = slices.Clone(admittedReceived)
	}
	isOwned := quar.owned
	if opts.UnpromotedDelivery || !isOwned {
		quar.owned = false
	}
	quar.mu.Unlock()

	// Unpromoted delivery: transfer ownership to caller!
	if opts.UnpromotedDelivery || !isOwned {
		res.Quarantine = quar
		return *res, nil
	}
	if opts.DryRun {
		_ = quar.Discard()
		return *res, nil
	}

	// Promote quarantine into receiving store!
	canDirectPack := len(refusedWants) == 0
	pubErr := PromoteFetchQuarantine(noFetchCtx, quar, PromoteQuarantineOptions{
		Persister:      opts.Persister,
		Publisher:      opts.Publisher,
		Shallow:        opts.Shallow,
		Promisor:       opts.Promisor,
		KeepPack:       opts.KeepPack,
		UnpackLimit:    opts.UnpackLimit,
		AllowWholePack: canDirectPack,
	}, res)
	_ = quar.Discard()
	if pubErr != nil {
		return *res, pubErr
	}
	return *res, nil
}

func appendUniqueIDs(existing, added []object.ID) []object.ID {
	if len(added) == 0 {
		return existing
	}
	seen := make(map[object.ID]bool, len(existing)+len(added))
	out := make([]object.ID, 0, len(existing)+len(added))
	for _, id := range existing {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	for _, id := range added {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// PromoteFetchQuarantine promotes the admitted objects, shallow-boundary
// updates, and promisor marks from `quar` into the receiving store configured
// on `opts`.
func PromoteFetchQuarantine(
	ctx context.Context,
	quar *FetchQuarantine,
	opts PromoteQuarantineOptions,
	res *FetchResult,
) error {
	if ctx == nil {
		panic("transport: nil context.Context in PromoteFetchQuarantine is misuse")
	}
	if quar == nil {
		return &InvalidClientRequestError{
			Op:     "PromoteFetchQuarantine",
			Field:  "Quarantine",
			Reason: "nil FetchQuarantine",
		}
	}
	if opts.UnpackLimit < 0 {
		return &InvalidClientRequestError{
			Op:     "PromoteFetchQuarantine",
			Field:  "UnpackLimit",
			Value:  fmt.Sprintf("%d", opts.UnpackLimit),
			Reason: "negative UnpackLimit",
		}
	}
	if quar.IsClosed() {
		return &object.CapabilityUnavailableError{Capability: "active-quarantine", Subject: "FetchQuarantine"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	quar.mu.Lock()
	qFmt := quar.format
	qBase := quar.baseObjects
	qStaging := quar.staging
	qUnion := quar.unionView
	qObs := slices.Clone(quar.observedBoundary)
	qRep := slices.Clone(quar.replacementBoundary)
	qBoundaryChanged := quar.boundaryChanged
	qMarkPromisor := quar.markPromisor
	qAdmitted := slices.Clone(quar.admittedIDs)
	qReceipts := slices.Clone(quar.receipts)
	qPostPromote := slices.Clone(quar.postPromote)
	quar.postPromote = nil
	quar.mu.Unlock()

	promStore := resolvePromisorStore(opts.Promisor, qBase, opts.Persister)
	shStore := resolveShallowStore(opts.Shallow, qBase, opts.Persister)

	if qMarkPromisor && len(qAdmitted) > 0 && promStore == nil {
		return &object.CapabilityUnavailableError{
			Capability: "promisor.Persister",
			Subject:    "PromoteFetchQuarantine",
		}
	}
	if qBoundaryChanged && shStore == nil {
		return &object.CapabilityUnavailableError{
			Capability: "shallow.Store",
			Subject:    "PromoteFetchQuarantine",
		}
	}

	noFetchCtx := promisor.WithoutFetch(ctx)

	publishObjects := func(pubCtx context.Context, dst object.Persister) error {
		if len(qAdmitted) == 0 {
			return nil
		}
		packPub := resolvePackPublisher(opts.Publisher, dst)
		if opts.AllowWholePack && packPub != nil && len(qReceipts) > 0 && !qMarkPromisor {
			allCanPack := true
			for _, r := range qReceipts {
				if r.EntryCount == 0 {
					continue
				}
				if r.PackSource == nil || r.PackSize <= 0 || (!opts.KeepPack && r.EntryCount < opts.UnpackLimit) {
					allCanPack = false
					break
				}
			}
			if allCanPack {
				var names []string
				for _, r := range qReceipts {
					if r.EntryCount == 0 {
						continue
					}
					var pName string
					var pErr error
					sec := io.NewSectionReader(r.PackSource, 0, r.PackSize)
					if sp, ok := object.UnwrapAs[pack.PackStreamPublisher](packPub); ok {
						pName, pErr = sp.PublishPackStream(pubCtx, sec, r.IndexEntries, r.Checksum, pack.DefaultPublishOptions())
					} else if sp, ok := packPub.(pack.PackStreamPublisher); ok {
						pName, pErr = sp.PublishPackStream(pubCtx, sec, r.IndexEntries, r.Checksum, pack.DefaultPublishOptions())
					} else {
						rawBytes, rErr := io.ReadAll(sec)
						if rErr != nil {
							return rErr
						}
						pName, pErr = packPub.PublishPack(pubCtx, rawBytes, r.IndexEntries, r.Checksum, pack.DefaultPublishOptions())
					}
					if pErr != nil {
						if errors.Is(pErr, object.ErrCapabilityUnavailable) {
							names = nil
							break
						}
						return pErr
					}
					names = append(names, pName)
				}
				if len(names) > 0 {
					if res != nil {
						res.PublishedViaPack = true
						res.PublishedPackNames = append(res.PublishedPackNames, names...)
					}
					return nil
				}
			}
		}

		readSrc := cmp.Or[object.Reader](qUnion, qStaging)
		if len(qRep) > 0 && readSrc != nil {
			readSrc = shallow.WithBoundaries(readSrc, qRep)
		}
		objsToPersist := make([]object.Object, 0, len(qAdmitted))
		for _, id := range qAdmitted {
			if _, sErr := qStaging.Object(pubCtx, id); sErr != nil {
				return sErr
			}
			sobj, oErr := readSrc.Object(pubCtx, id)
			if oErr != nil {
				return oErr
			}
			objsToPersist = append(objsToPersist, sobj)
		}
		if qMarkPromisor {
			return promStore.PersistPromisor(pubCtx, objsToPersist...)
		}
		if dst == nil && packPub != nil && (opts.KeepPack || len(objsToPersist) >= opts.UnpackLimit) {
			pwOpts := pack.DefaultWriteOptions()
			pwOpts.AllowThin = false
			pwRC, wErr := pack.OpenWriter(pubCtx, qStaging, qAdmitted, pwOpts)
			if wErr != nil {
				return wErr
			}
			rawSynth, rErr := io.ReadAll(pwRC)
			_ = pwRC.Close()
			if rErr != nil {
				return rErr
			}
			ingSynth, iErr := pack.Ingest(pubCtx, qFmt, bytes.NewReader(rawSynth), pack.IngestOptions{})
			if iErr != nil {
				return iErr
			}
			pName, pErr := publishRawVerifiedPack(pubCtx, qFmt, packPub, rawSynth, *ingSynth)
			if pErr != nil {
				return pErr
			}
			if res != nil && pName != "" {
				res.PublishedViaPack = true
				res.PublishedPackNames = append(res.PublishedPackNames, pName)
			}
			return nil
		}
		if dst == nil {
			return &object.CapabilityUnavailableError{Capability: "object.Persister", Subject: "PromoteFetchQuarantine"}
		}
		return dst.Persist(pubCtx, objsToPersist...)
	}

	if qBoundaryChanged {
		if _, shErr := shStore.ChangeShallow(noFetchCtx, shallow.ChangeOptions{
			Expected:    qObs,
			Replacement: qRep,
			Persist: func(pCtx context.Context, scopedDst object.Persister) error {
				return publishObjects(pCtx, cmp.Or(scopedDst, opts.Persister))
			},
		}); shErr != nil {
			return shErr
		}
		for _, fn := range qPostPromote {
			if err := fn(noFetchCtx); err != nil {
				_ = quar.Discard()
				return err
			}
		}
		_ = quar.Discard()
		if res != nil {
			res.ObjectsPublished = len(qAdmitted) > 0
			res.ShallowPublished = true
		}
		return nil
	}

	if err := publishObjects(noFetchCtx, opts.Persister); err != nil {
		return err
	}
	for _, fn := range qPostPromote {
		if err := fn(noFetchCtx); err != nil {
			_ = quar.Discard()
			return err
		}
	}
	_ = quar.Discard()
	if res != nil {
		res.ObjectsPublished = len(qAdmitted) > 0
	}
	return nil
}

func evaluateArrivedObjectCheck(
	noFetchCtx context.Context,
	format object.Format,
	opts FetchOptions,
	quar *FetchQuarantine,
	obtainedIDs []object.ID,
	replacement []object.ID,
	markPromisor bool,
) error {
	chkOpts := opts.ObjectCheck
	promSrc := resolvePromisorSource(opts.Promisor, opts.Objects, opts.Persister)
	chkReader := wrapReaderWithAccelerators(quar.unionView, nil, nil, promSrc)
	if len(replacement) > 0 {
		chkReader = shallow.WithBoundaries(chkReader, replacement)
	}
	arrivedEntries := make([]ArrivedEntrySummary, 0, len(obtainedIDs))
	var promisedMap map[object.ID]bool
	if markPromisor || len(chkOpts.PromisedIDs) > 0 {
		promisedMap = maps.Clone(chkOpts.PromisedIDs)
		if promisedMap == nil {
			promisedMap = make(map[object.ID]bool)
		}
	}
	for idx, id := range obtainedIDs {
		sobj, oErr := quar.staging.Object(noFetchCtx, id)
		if oErr != nil {
			return oErr
		}
		sz, szErr := sobj.Size(noFetchCtx)
		if szErr != nil {
			return szErr
		}
		arrivedEntries = append(arrivedEntries, ArrivedEntrySummary{
			Index: uint32(idx),
			ID:    id,
			Kind:  sobj.Kind(),
			Size:  sz,
		})
		if markPromisor && sobj.Kind() == object.KindTree {
			if tr, ok := sobj.(object.Tree); ok {
				entries, eErr := tr.Entries(noFetchCtx)
				if eErr == nil {
					for _, te := range entries {
						teID := te.TargetID()
						if hasChild, _ := hasInUnion(noFetchCtx, quar.unionView, teID); !hasChild {
							promisedMap[teID] = true
						}
					}
				}
			}
		}
	}
	if len(promisedMap) > 0 {
		chkOpts.PromisedIDs = promisedMap
	}
	chkVerdict, cErr := NewArrivedObjectCheckerVerdict(chkOpts)
	if cErr != nil {
		return &InvalidClientRequestError{
			Op:     "Fetch",
			Field:  "ObjectCheck",
			Reason: cErr.Error(),
			Cause:  cErr,
		}
	}
	vRes, vErr := chkVerdict.EvaluatePush(noFetchCtx, PushVerdictRequest{
		Format:  format,
		Objects: chkReader,
		Sets: PushObjectSets{
			ArrivedIDs:     slices.Clone(obtainedIDs),
			ArrivedEntries: arrivedEntries,
		},
		Events: opts.Events,
	})
	if vErr != nil {
		return vErr
	}
	if vRes.RejectWhole {
		if vRes.WholeCause != nil {
			return vRes.WholeCause
		}
		return &VerdictRejectedError{
			Scope:  "fetch-object-check",
			Reason: cmp.Or(vRes.WholeReason, "received object failed check"),
		}
	}
	return nil
}

func hasInUnion(noFetchCtx context.Context, r object.Reader, id object.ID) (bool, error) {
	if r == nil {
		return false, nil
	}
	if ch, ok := object.UnwrapAs[object.Checker](r); ok {
		return ch.Has(noFetchCtx, id)
	}
	_, err := r.Object(noFetchCtx, id)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
		return false, nil
	}
	return false, err
}

func findReachableRemoteShallowRoots(
	noFetchCtx context.Context,
	unionView object.Reader,
	wantID object.ID,
	observedBoundary []object.ID,
	newRemoteRootSet map[object.ID]bool,
) ([]object.ID, error) {
	walkView := unionView
	if len(observedBoundary) > 0 {
		walkView = shallow.WithBoundaries(unionView, observedBoundary)
	}
	obj, err := walkView.Object(noFetchCtx, wantID)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
			return nil, nil
		}
		return nil, err
	}
	cm, cErr := peelObjectToCommit(noFetchCtx, obj, walkView)
	if cErr != nil || cm == nil {
		return nil, nil
	}
	var found []object.ID
	visited := make(map[object.ID]bool)
	stack := []object.Commit{cm}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		cid := cur.ID()
		if visited[cid] {
			continue
		}
		visited[cid] = true
		if newRemoteRootSet[cid] {
			found = append(found, cid)
			continue
		}
		parents, pErr := cur.Parents(noFetchCtx)
		if pErr != nil {
			if errors.Is(pErr, object.ErrNotFound) || errors.Is(pErr, promisor.ErrPromised) {
				continue
			}
			return nil, pErr
		}
		stack = append(stack, parents...)
	}
	return object.NormalizeIDSet(found), nil
}

func computeAdmittedReceivedClosure(
	noFetchCtx context.Context,
	checkView object.Reader,
	admittedWants []object.ID,
	receivedTags []object.ID,
	obtainedSet map[object.ID]bool,
) ([]object.ID, error) {
	var starts []object.Commit
	var roots []revision.ExplicitRoot
	for _, wid := range admittedWants {
		obj, err := checkView.Object(noFetchCtx, wid)
		if err != nil {
			return nil, err
		}
		if obj.Kind() == object.KindCommit {
			if cm, ok := obj.(object.Commit); ok {
				starts = append(starts, cm)
			}
		} else {
			roots = append(roots, revision.ExplicitObjectRoot(obj))
			if cm, cErr := peelObjectToCommit(noFetchCtx, obj, checkView); cErr == nil && cm != nil {
				starts = append(starts, cm)
			}
		}
	}
	def := revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: starts},
		Roots:   roots,
		Options: revision.ObjectWalkOptions{
			MissingPolicy: revision.MissingOmit,
			PathMode:      revision.ObjectPathsNone,
		},
	}
	var admitted []object.ID
	seen := make(map[object.ID]bool)
	_, err := revision.WalkObjects(noFetchCtx, checkView, def, func(e revision.ObjectWalkEntry) error {
		if obtainedSet[e.ID] && !seen[e.ID] {
			seen[e.ID] = true
			admitted = append(admitted, e.ID)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Also retain received annotated tags whose ultimate target is in `seen` or held!
	for _, tid := range receivedTags {
		if seen[tid] {
			continue
		}
		tobj, tErr := checkView.Object(noFetchCtx, tid)
		if tErr != nil {
			continue
		}
		if tg, ok := tobj.(object.Tag); ok {
			if tgt, gErr := tg.Target(noFetchCtx); gErr == nil && tgt != nil {
				if okHeld, _ := hasInUnion(noFetchCtx, checkView, tgt.ID()); okHeld && (seen[tgt.ID()] || !obtainedSet[tgt.ID()]) {
					seen[tid] = true
					admitted = append(admitted, tid)
				}
			}
		}
	}
	return admitted, nil
}

// Fetch on localPeer executes an in-process object-graph walk without pkt-line
// wire serialization.
func (p *localPeer) Fetch(ctx context.Context, opts FetchOptions) (FetchResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in localPeer.Fetch is misuse")
	}
	if opts.Events == nil && p.opts.Events != nil {
		opts.Events = p.opts.Events
	}
	resolvedFmt, err := preflightFetchOptions(p.opts.Format, opts)
	if err != nil {
		return FetchResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return FetchResult{}, err
	}
	noFetchCtx := promisor.WithoutFetch(ctx)
	res := FetchResult{
		Mode:               TransferModeLocal,
		Format:             resolvedFmt,
		RequestedWantIDs:   slices.Clone(opts.WantIDs),
		RequestedWantRefs:  slices.Clone(opts.WantRefs),
		OriginalFilterSpec: opts.FilterSpec,
		PromisorRemote:     opts.PromisorRemoteName,
	}
	observedBoundary, err := readObservedShallowBoundary(noFetchCtx, opts)
	if err != nil {
		return res, err
	}
	res.ObservedBoundary = slices.Clone(observedBoundary)

	listRes, err := p.ListRefs(ctx, DefaultListRefsOptions())
	if err != nil {
		return res, err
	}
	res.Listing = listRes

	effDepth, hasExplicitDepth := effectiveClientDepthSpec(opts)
	if opts.RejectShallowRemote && len(listRes.Shallow) > 0 && !hasExplicitDepth {
		return res, &ShallowRemoteRefusedError{
			Phase:       "advertisement",
			DeclaredIDs: slices.Clone(listRes.Shallow),
			Reason:      "source repository is shallow",
		}
	}

	resolvedFilter := opts.FilterSpec
	if resolvedFilter == "auto" {
		resolvedFilter = ""
	}
	res.ResolvedFilterSpec = resolvedFilter
	res.MarkPromisor = opts.FromPromisor || resolvedFilter != ""

	var parsedFilter revision.ObjectFilter
	if resolvedFilter != "" {
		pOpts := revision.DefaultParseFilterOptions()
		pOpts.BlobResolver = opts.BlobResolver
		f, fErr := revision.ParseFilterSpec(noFetchCtx, resolvedFmt, resolvedFilter, pOpts)
		if fErr != nil {
			return res, fErr
		}
		parsedFilter = f
	}

	refByName := make(map[reference.Name]object.ID, len(listRes.Refs))
	for _, r := range listRes.Refs {
		if r.ID.IsSet() && !r.ID.IsNull() {
			refByName[r.Name] = r.ID
		}
	}

	var effectiveWants []object.ID
	if len(opts.WantRefs) > 0 {
		res.WantedRefs = make(map[reference.Name]object.ID, len(opts.WantRefs))
		var unresolved []reference.Name
		for _, wr := range opts.WantRefs {
			id, ok := refByName[wr]
			if !ok {
				unresolved = append(unresolved, wr)
				continue
			}
			res.WantedRefs[wr] = id
			if !slices.Contains(effectiveWants, id) {
				effectiveWants = append(effectiveWants, id)
			}
		}
		if len(unresolved) > 0 {
			return res, &FetchIncompleteError{
				Phase:              "wanted-refs",
				UnresolvedWantRefs: unresolved,
				Reason:             "wanted reference absent in local peer",
			}
		}
	}
	for _, wid := range opts.WantIDs {
		if !slices.Contains(effectiveWants, wid) {
			effectiveWants = append(effectiveWants, wid)
		}
	}
	if len(effectiveWants) == 0 {
		res.ReplacementBoundary = slices.Clone(observedBoundary)
		if opts.UnpromotedDelivery {
			quar, qErr := openOrReuseFetchQuarantine(noFetchCtx, resolvedFmt, opts, observedBoundary)
			if qErr != nil {
				return res, qErr
			}
			quar.mu.Lock()
			if !quar.hasBoundarySet {
				quar.replacementBoundary = slices.Clone(observedBoundary)
				quar.hasBoundarySet = true
			}
			quar.mu.Unlock()
			res.Quarantine = quar
		}
		return res, nil
	}
	res.ResolvedWants = slices.Clone(effectiveWants)

	if p.opts.Objects == nil {
		return res, &FetchIncompleteError{
			Phase:        "complete",
			MissingWants: slices.Clone(effectiveWants),
			Reason:       "local peer has no object reader",
		}
	}

	quar, err := openOrReuseFetchQuarantine(noFetchCtx, resolvedFmt, opts, observedBoundary)
	if err != nil {
		return res, err
	}
	discardOwned := func() {
		if quar != nil && quar.owned {
			_ = quar.Discard()
		}
	}

	srcObjs := wrapReaderWithAccelerators(p.opts.Objects, p.opts.GraphAccelerator, p.opts.ReachabilityAccelerator, p.opts.Promisor)
	var wantObjs []object.Object
	for _, wid := range effectiveWants {
		o, oErr := srcObjs.Object(noFetchCtx, wid)
		if oErr != nil {
			discardOwned()
			return res, &FetchIncompleteError{
				Phase:        "wants",
				MissingWants: []object.ID{wid},
				Reason:       "wanted object absent in local source",
				Cause:        oErr,
			}
		}
		wantObjs = append(wantObjs, o)
	}

	var shUpd ShallowUpdate
	var effSrcBoundary []object.ID
	var unshallowParents []object.Object
	var localView *ServedView
	var allView *ServedView
	refSrc := p.opts.References
	if refSrc == nil {
		refSrc = p.opts.AllReferences
	}
	if refSrc != nil {
		var vErr error
		localView, vErr = SnapshotServedView(noFetchCtx, resolvedFmt, refSrc, srcObjs, opts.TagFollowing == FetchTagsIncludeTag, nil)
		if vErr != nil {
			discardOwned()
			return res, vErr
		}
	} else {
		localView, _ = NewServedView(resolvedFmt)
	}
	allView = localView
	if p.opts.AllReferences != nil && p.opts.References != nil {
		if av, avErr := SnapshotServedView(noFetchCtx, resolvedFmt, p.opts.AllReferences, srcObjs, false, nil); avErr == nil {
			allView = av
		}
	}
	if hasExplicitDepth || len(listRes.Shallow) > 0 || len(observedBoundary) > 0 {
		auth := newUploadAuthorityEvaluator(ProtocolV2, ConversationStream, srcObjs, localView, allView, UploadPackOptions{
			Format:   resolvedFmt,
			IDPolicy: IDPolicyAnythingInStore,
		})
		shUpd, effSrcBoundary, unshallowParents, _, err = computeUploadShallow(
			noFetchCtx, srcObjs, listRes.Shallow, wantObjs, observedBoundary, effDepth, localView, auth, nil, false, ProtocolV2,
		)
		if err != nil {
			discardOwned()
			return res, err
		}
	}
	walkSrc := srcObjs
	if len(effSrcBoundary) > 0 {
		walkSrc = shallow.WithBoundaries(srcObjs, effSrcBoundary)
	}

	var excludeObjs []object.Object
	if !opts.Refetch && opts.Objects != nil {
		for _, tip := range opts.LocalTips {
			if so, sErr := walkSrc.Object(noFetchCtx, tip.ID); sErr == nil {
				excludeObjs = append(excludeObjs, so)
			}
		}
		for _, uid := range opts.UnconditionalTips {
			if so, sErr := walkSrc.Object(noFetchCtx, uid); sErr == nil {
				excludeObjs = append(excludeObjs, so)
			}
		}
	}

	effSparseParser := opts.SparsePatternParser
	if effSparseParser == nil {
		effSparseParser = p.opts.SparsePatternParser
	}
	selectedIDs, _, selErr := selectFetchObjects(
		noFetchCtx, walkSrc, wantObjs, unshallowParents, excludeObjs,
		parsedFilter, opts.TagFollowing == FetchTagsIncludeTag, false, localView, p.opts.ReachabilityAccelerator, effSparseParser,
	)
	if selErr != nil {
		discardOwned()
		return res, selErr
	}

	var staged []object.Object
	var stagedIDs []object.ID
	for _, id := range selectedIDs {
		if !opts.Refetch {
			if hasHeld, _ := hasInUnion(noFetchCtx, quar.unionView, id); hasHeld {
				continue
			}
		}
		sobj, oErr := srcObjs.Object(noFetchCtx, id)
		if oErr != nil {
			discardOwned()
			return res, oErr
		}
		staged = append(staged, sobj)
		stagedIDs = append(stagedIDs, id)
		if sobj.Kind() == object.KindTag {
			res.ReceivedTags = append(res.ReceivedTags, id)
		}
	}
	if len(staged) > 0 {
		if pErr := quar.staging.Persist(noFetchCtx, staged...); pErr != nil {
			discardOwned()
			return res, pErr
		}
	}
	res.ObtainedIDs = slices.Clone(stagedIDs)

	hasRemoteShallow := len(listRes.Shallow) > 0 && !hasExplicitDepth
	return finalizeFetchReceiptAndPublish(noFetchCtx, resolvedFmt, effectiveWants, observedBoundary, shUpd, hasExplicitDepth, hasRemoteShallow, quar, opts, &res)
}
