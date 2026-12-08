package commitgraph

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"sync"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/revision"
)

// CommitData holds the decoded graph projections of a commit at a global
// commit-graph position.
type CommitData struct {
	GlobalPosition   uint32
	LayerIndex       int
	LocalPosition    uint32
	Location         string
	CommitID         object.ID
	TreeID           object.ID
	ParentPositions  []uint32
	ParentIDs        []object.ID
	RawCommitterTime uint64
	TopologicalLevel uint32
	CorrectedDate    uint64
	HasCorrectedDate bool
}

// Graph is an immutable read-only commit-graph snapshot (implemented by [*File]
// and [*Chain]).
type Graph interface {
	object.Formatter
	NumCommits() uint32
	Lookup(id object.ID) (globalPos uint32, ok bool)
	CommitDataAt(globalPos uint32) (CommitData, error)
	BloomFilterFor(globalPos uint32) (BloomFilter, bool)
	BloomSettings() (BloomSettings, bool)
	UsesCorrectedDates() bool
	Layers() []*File
}

// Source supplies the active [Graph] snapshot (or nil when no commit-graph
// accelerator is present) for a [Reader] or verification call. Both [*File] and
// [*Chain] implement Source directly.
type Source interface {
	CommitGraph(ctx context.Context) (Graph, error)
}

// SourceFunc adapts a function to [Source]. A nil function returns (nil, nil)
// after validating ctx.
type SourceFunc func(ctx context.Context) (Graph, error)

// CommitGraph invokes f(ctx), returning (nil, nil) if f is nil.
func (f SourceFunc) CommitGraph(ctx context.Context) (Graph, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if f == nil {
		return nil, nil
	}
	return f(ctx)
}

// TrustMode selects whether [Reader] requires correspondence with authoritative
// objects before serving cached projections or trusts trailer-verified records.
type TrustMode uint8

const (
	// TrustNativeChecksum (the default) trusts trailer-verified commit-graph
	// records directly once store membership (Has) is confirmed, reproducing
	// native cache-trusting behavior (including 34-bit committer timestamp truncation).
	TrustNativeChecksum TrustMode = 0
	// TrustVerified serves cached commit projections, generation pruning bounds,
	// and negative Bloom answers only after correspondence with the authoritative
	// object source is established.
	TrustVerified TrustMode = 1
)

// Valid reports whether m is a defined [TrustMode].
func (m TrustMode) Valid() bool {
	return m == TrustVerified || m == TrustNativeChecksum
}

// String returns the human-readable name of m.
func (m TrustMode) String() string {
	switch m {
	case TrustVerified:
		return "verified"
	case TrustNativeChecksum:
		return "native-checksum"
	default:
		return fmt.Sprintf("TrustMode(%d)", m)
	}
}

// DamagePolicy selects how [Reader] handles damaged commit-graph sources or
// established correspondence mismatches.
type DamagePolicy uint8

const (
	// DamageFallback (the default) falls back to the authoritative object source
	// on damaged graph data or correspondence mismatches (including truncated
	// timestamps >= 2^34).
	DamageFallback DamagePolicy = 0
	// DamageError fails with [*object.CorruptError] naming the affected graph
	// location when graph data is damaged or disagrees with authoritative objects.
	DamageError DamagePolicy = 1
)

// Valid reports whether p is a defined [DamagePolicy].
func (p DamagePolicy) Valid() bool {
	return p == DamageFallback || p == DamageError
}

// String returns the human-readable name of p.
func (p DamagePolicy) String() string {
	switch p {
	case DamageFallback:
		return "fallback"
	case DamageError:
		return "error"
	default:
		return fmt.Sprintf("DamagePolicy(%d)", p)
	}
}

// ReaderOptions configures a commit-graph [Reader] decorator.
type ReaderOptions struct {
	Format               object.Format
	Shallow              shallow.Source
	Trust                TrustMode
	Damage               DamagePolicy
	DisableGenerations   bool
	DisableCorrectedDate bool
	DisableBloom         bool
	BloomVersion         BloomHashVersion
}

// DefaultReaderOptions returns [ReaderOptions] configured for checksum-trusted
// acceleration ([TrustNativeChecksum]) with authoritative fallback ([DamageFallback]).
func DefaultReaderOptions() ReaderOptions {
	return ReaderOptions{
		Trust:        TrustNativeChecksum,
		Damage:       DamageFallback,
		BloomVersion: BloomVersionInherit,
	}
}

// ValidateReaderOptions validates opts ahead of opening or wrapping a reader.
func ValidateReaderOptions(opts ReaderOptions) error {
	if opts.Format != object.FormatUnset && !opts.Format.Valid() {
		return &object.InvalidIDError{Format: opts.Format}
	}
	if !opts.Trust.Valid() {
		return &InvalidOptionsError{
			Option: "Trust",
			Value:  fmt.Sprintf("%d", opts.Trust),
			Reason: "unknown commit-graph trust mode",
		}
	}
	if !opts.Damage.Valid() {
		return &InvalidOptionsError{
			Option: "Damage",
			Value:  fmt.Sprintf("%d", opts.Damage),
			Reason: "unknown commit-graph damage policy",
		}
	}
	if !opts.BloomVersion.Valid() {
		return &InvalidOptionsError{
			Option: "BloomVersion",
			Value:  fmt.Sprintf("%d", opts.BloomVersion),
			Reason: "Bloom hash version must be inherit (0), 1, or 2",
		}
	}
	return nil
}

type commitCorrespondence struct {
	topologyMatch bool
	timeMatch     bool
	authTime      int64
	mismatchErr   *object.CorruptError
}

type bloomCorrespondence struct {
	valid       bool
	mismatchErr *object.CorruptError
}

type genCorrespondence struct {
	valid       bool
	mismatchErr *object.CorruptError
}

type graphVerifyState struct {
	mu      sync.RWMutex
	commits map[object.ID]commitCorrespondence
	bloom   map[object.ID]bloomCorrespondence
	gen     map[uint32]genCorrespondence
}

func newGraphVerifyState() *graphVerifyState {
	return &graphVerifyState{
		commits: make(map[object.ID]commitCorrespondence),
		bloom:   make(map[object.ID]bloomCorrespondence),
		gen:     make(map[uint32]genCorrespondence),
	}
}

// Reader decorates an [object.Reader] with commit-graph acceleration while
// preserving [object.Formatter], [object.StoreUnwrapper], and [revision.GraphAccelerator].
type Reader struct {
	format          object.Format
	base            object.Reader
	src             Source
	opts            ReaderOptions
	baseChecker     object.Checker
	hasBaseChecker  bool
	authBaseIsBase  bool
	baseOverlayFree bool
	staticRootBase  object.Reader

	stateMu     sync.Mutex
	cachedGraph Graph
	cachedState *graphVerifyState
}

var (
	_ object.Reader                = (*Reader)(nil)
	_ object.BoundObjectReader     = (*Reader)(nil)
	_ object.Formatter             = (*Reader)(nil)
	_ object.StoreUnwrapper        = (*Reader)(nil)
	_ object.CapabilityInterceptor = (*Reader)(nil)
	_ revision.GraphAccelerator    = (*Reader)(nil)
)

// WrapReader wraps base with commit-graph acceleration supplied by src.
func WrapReader(base object.Reader, src Source, opts ReaderOptions) (*Reader, error) {
	if err := ValidateReaderOptions(opts); err != nil {
		return nil, err
	}
	if base == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "commitgraph.WrapReader",
		}
	}

	var baseFmt object.Format
	if f, ok := object.UnwrapAs[object.Formatter](base); ok {
		baseFmt = f.Format()
	}
	if baseFmt != object.FormatUnset && !baseFmt.Valid() {
		return nil, &object.InvalidIDError{Format: baseFmt}
	}
	if baseFmt.Valid() && opts.Format.Valid() && baseFmt != opts.Format {
		return nil, &object.FormatMismatchError{
			Expected: baseFmt,
			Actual:   opts.Format,
		}
	}

	format := baseFmt
	if !format.Valid() {
		format = opts.Format
	}
	if !format.Valid() && src != nil {
		if sf, ok := src.(object.Formatter); ok && sf.Format().Valid() {
			format = sf.Format()
		}
	}
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}

	if fn, ok := src.(SourceFunc); ok && fn == nil {
		src = nil
	}
	if fn, ok := opts.Shallow.(shallow.SourceFunc); ok && fn == nil {
		opts.Shallow = nil
	}
	baseChecker, hasBaseChecker := object.UnwrapAs[object.Checker](base)
	authBaseIsBase := sameComparableReader(UnwrapAuthoritativeReader(base), base)
	staticRootBase, baseOverlayFree := inspectStaticReaderBase(format, base)
	return &Reader{
		format:          format,
		base:            base,
		src:             src,
		opts:            opts,
		baseChecker:     baseChecker,
		hasBaseChecker:  hasBaseChecker,
		authBaseIsBase:  authBaseIsBase,
		baseOverlayFree: baseOverlayFree,
		staticRootBase:  staticRootBase,
	}, nil
}

// Format returns the object hash format served by r.
func (r *Reader) Format() object.Format {
	if r == nil {
		return object.FormatUnset
	}
	return r.format
}

// UnwrapStore returns the underlying [object.Reader] wrapped by r.
func (r *Reader) UnwrapStore() object.Reader {
	if r == nil {
		return nil
	}
	return r.base
}

func hasShallowSource(src shallow.Source) bool {
	if src == nil {
		return false
	}
	if fn, ok := src.(shallow.SourceFunc); ok && fn == nil {
		return false
	}
	return true
}

type readerShallowSource struct {
	r *Reader
}

func (s readerShallowSource) ShallowBoundary(ctx context.Context) ([]object.ID, error) {
	return shallow.ResolveBoundary(ctx, s.r.format, s.r.opts.Shallow, nil)
}

// InterceptedCapabilities conditionally exposes a [shallow.Source]
// when [ReaderOptions.Shallow] is configured, preserving underlying reader
// capability discovery and decorator ordering when unset.
func (r *Reader) InterceptedCapabilities() []any {
	if r == nil || !hasShallowSource(r.opts.Shallow) {
		return nil
	}
	return []any{readerShallowSource{r: r}}
}

func (r *Reader) shallowBoundary(ctx context.Context) ([]object.ID, error) {
	if r == nil {
		return shallow.ResolveBoundary(ctx, object.FormatUnset, nil, nil)
	}
	if r.baseOverlayFree {
		if !hasShallowSource(r.opts.Shallow) {
			return nil, nil
		}
		return shallow.ResolveBoundary(ctx, r.format, r.opts.Shallow, nil)
	}
	return shallow.ResolveBoundary(ctx, r.format, r.opts.Shallow, r.base)
}

func (r *Reader) baseOverlays(ctx context.Context) (baseOverlayState, error) {
	if r == nil || r.baseOverlayFree {
		return baseOverlayState{}, nil
	}
	return inspectBaseOverlays(ctx, r.format, r.base)
}

type activeParentOverlayLayer struct {
	overrideSource shallow.ParentOverrideSource
	boundarySet    map[object.ID]struct{}
}

type baseOverlayState struct {
	hasActiveReplace   bool
	hasParentOverrides bool
	hasActiveShallow   bool
	layers             []activeParentOverlayLayer
}

func (st baseOverlayState) hasAnyParentOverlay() bool {
	return st.hasParentOverrides || st.hasActiveShallow
}

func (st baseOverlayState) lookupParentOverlay(id object.ID) ([]object.ID, bool) {
	for _, layer := range st.layers {
		if layer.overrideSource != nil {
			if parents, ok := layer.overrideSource.LookupParentOverride(id); ok {
				return parents, true
			}
		}
		if layer.boundarySet != nil {
			if _, ok := layer.boundarySet[id]; ok {
				return nil, true
			}
		}
	}
	return nil, false
}

func inspectBaseOverlays(ctx context.Context, format object.Format, base object.Reader) (baseOverlayState, error) {
	var st baseOverlayState
	if base == nil {
		return st, nil
	}
	startFmt := format
	if !startFmt.Valid() {
		if f, ok := object.UnwrapAs[object.Formatter](base); ok {
			startFmt = f.Format()
		}
	}
	cur := any(base)
	for range maxReaderChainHops {
		if cur == nil {
			break
		}
		err := inspectNodeAndIntercepted(cur, func(target any) error {
			if rs, ok := target.(replace.Source); ok && rs.HasActiveReplacements() {
				st.hasActiveReplace = true
			}
			if pos, ok := target.(shallow.ParentOverrideSource); ok && pos.HasParentOverrides() {
				st.hasParentOverrides = true
				st.layers = append(st.layers, activeParentOverlayLayer{overrideSource: pos})
			}
			if ass, ok := target.(shallow.ActiveSource); ok {
				b, sErr := ass.LookupActiveShallowBoundary(ctx)
				if sErr != nil {
					return sErr
				}
				if vErr := validateBoundaryIDs(startFmt, b); vErr != nil {
					return vErr
				}
				if len(b) > 0 {
					st.hasActiveShallow = true
					bset := make(map[object.ID]struct{}, len(b))
					for _, bid := range b {
						bset[bid] = struct{}{}
					}
					st.layers = append(st.layers, activeParentOverlayLayer{boundarySet: bset})
				}
			}
			return nil
		})
		if err != nil {
			return baseOverlayState{}, err
		}
		next, ok := stepCapabilityChain(cur, startFmt)
		if !ok {
			break
		}
		cur = next
	}
	return st, nil
}

func (r *Reader) lookupActiveParentOverlay(ctx context.Context, id object.ID) ([]object.ID, bool, error) {
	if r == nil || r.baseOverlayFree {
		return nil, false, nil
	}
	ov, err := r.baseOverlays(ctx)
	if err != nil {
		return nil, false, err
	}
	parents, matched := ov.lookupParentOverlay(id)
	return parents, matched, nil
}

func graphLocation(g Graph) string {
	if g == nil {
		return ""
	}
	layers := g.Layers()
	if len(layers) == 0 {
		return ""
	}
	return layers[len(layers)-1].Location()
}

func isGraphProvenanceVerified(g Graph, root object.Reader) bool {
	if g == nil || root == nil {
		return false
	}
	switch v := g.(type) {
	case *File:
		return v.isVerifiedForReader(root)
	case *Chain:
		return v.isVerifiedForReader(root)
	default:
		return false
	}
}

func markGraphVerifiedFor(g Graph, root object.Reader) {
	if g == nil || root == nil {
		return
	}
	switch v := g.(type) {
	case *File:
		v.markVerifiedForReader(root)
	case *Chain:
		v.markVerifiedForReader(root)
	}
}

func isComparableValue(v any) bool {
	if v == nil {
		return false
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Pointer {
		return true
	}
	return rv.Comparable()
}

func sameComparableGraph(a, b Graph) bool {
	if a == nil || b == nil {
		return false
	}
	va := reflect.ValueOf(a)
	vb := reflect.ValueOf(b)
	if va.Type() != vb.Type() {
		return false
	}
	if va.Kind() == reflect.Pointer {
		return va.Pointer() == vb.Pointer()
	}
	return va.Comparable() && vb.Comparable() && a == b
}

func (r *Reader) stateForGraph(g Graph) *graphVerifyState {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	if r.cachedGraph != nil && sameComparableGraph(r.cachedGraph, g) {
		return r.cachedState
	}
	st := newGraphVerifyState()
	if isComparableValue(g) {
		r.cachedGraph = g
		r.cachedState = st
	}
	return st
}

func (r *Reader) activeGraph(ctx context.Context) (Graph, bool, error) {
	if r.src == nil {
		return nil, false, nil
	}
	g, err := r.src.CommitGraph(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, object.ErrStorageFailure) {
			return nil, false, err
		}
		if errors.Is(err, object.ErrCorrupt) || errors.Is(err, object.ErrFormatMismatch) {
			if r.opts.Damage == DamageFallback {
				return nil, false, nil
			}
			var ce *object.CorruptError
			if errors.As(err, &ce) {
				return nil, false, ce
			}
			return nil, false, &object.CorruptError{Detail: err.Error()}
		}
		return nil, false, err
	}
	if g == nil {
		return nil, false, nil
	}
	if g.Format() != r.format {
		if r.opts.Damage == DamageFallback {
			return nil, false, nil
		}
		return nil, false, &object.CorruptError{
			Location: graphLocation(g),
			Detail:   fmt.Sprintf("commit-graph hash format %s does not match store format %s", g.Format(), r.format),
		}
	}
	if f, isFile := g.(*File); isFile && f.NumBaseGraphs() > 0 {
		if r.opts.Damage == DamageFallback {
			return nil, false, nil
		}
		return nil, false, &object.CorruptError{
			Location: f.Location(),
			Detail:   "split commit-graph layer opened without its base layers",
		}
	}
	var (
		rootBase   object.Reader
		hasOverlay bool
	)
	if r.baseOverlayFree {
		rootBase = r.staticRootBase
	} else {
		var oErr error
		rootBase, hasOverlay, oErr = inspectReaderProvenanceRoot(ctx, r.format, r.base)
		if oErr != nil {
			return nil, false, oErr
		}
	}
	if r.opts.Shallow != nil {
		b, sErr := shallow.ResolveBoundary(ctx, r.format, r.opts.Shallow, nil)
		if sErr != nil {
			return nil, false, sErr
		}
		if len(b) > 0 {
			hasOverlay = true
		}
	}
	if r.opts.Trust == TrustNativeChecksum {
		return g, true, nil
	}
	provOK := !hasOverlay && isGraphProvenanceVerified(g, rootBase)
	return g, provOK, nil
}

func (r *Reader) delegateBaseObject(ctx context.Context, id object.ID, bound object.Reader) (object.Object, error) {
	obj, err := object.ReadObjectBoundTo(ctx, r.base, id, bound)
	if err != nil {
		return nil, object.AttachSourceErrorID(id, err)
	}
	return obj, nil
}

// ensureCommitHeldOn verifies store membership on target via Checker.Has without
// decoding the commit when Checker is available, delegating to target.Object
// when absent so missing/promised/hydrating behaviors match target identically.
func (r *Reader) ensureCommitHeldOn(ctx context.Context, target object.Reader, id object.ID) (object.Commit, error) {
	if checker, ok := object.UnwrapAs[object.Checker](target); ok {
		held, err := checker.Has(ctx, id)
		if err != nil {
			return nil, object.AttachSourceErrorID(id, err)
		}
		if held {
			return nil, nil
		}
	}
	obj, err := target.Object(ctx, id)
	if err != nil {
		return nil, object.AttachSourceErrorID(id, err)
	}
	if obj.Kind() != object.KindCommit {
		return nil, &object.UnexpectedObjectTypeError{
			ID:       id,
			Expected: object.KindCommit,
			Actual:   obj.Kind(),
		}
	}
	return obj.(object.Commit), nil
}

func (r *Reader) ensureCommitHeld(ctx context.Context, id object.ID) (object.Commit, error) {
	if r.hasBaseChecker {
		held, err := r.baseChecker.Has(ctx, id)
		if err != nil {
			return nil, object.AttachSourceErrorID(id, err)
		}
		if held {
			return nil, nil
		}
		obj, err := r.base.Object(ctx, id)
		if err != nil {
			return nil, object.AttachSourceErrorID(id, err)
		}
		if obj.Kind() != object.KindCommit {
			return nil, &object.UnexpectedObjectTypeError{
				ID:       id,
				Expected: object.KindCommit,
				Actual:   obj.Kind(),
			}
		}
		return obj.(object.Commit), nil
	}
	return r.ensureCommitHeldOn(ctx, r.base, id)
}

func (r *Reader) loadAuthoritativeCommit(ctx context.Context, id object.ID, preloaded object.Commit) (object.Commit, error) {
	authBase := UnwrapAuthoritativeReader(r.base)
	if preloaded != nil && sameComparableReader(authBase, r.base) {
		return preloaded, nil
	}
	obj, err := authBase.Object(ctx, id)
	if err != nil {
		return nil, object.AttachSourceErrorID(id, err)
	}
	if obj.Kind() != object.KindCommit {
		return nil, &object.UnexpectedObjectTypeError{
			ID:       id,
			Expected: object.KindCommit,
			Actual:   obj.Kind(),
		}
	}
	return object.BindReader(obj, authBase).(object.Commit), nil
}

func (r *Reader) verifyCommitCorrespondence(
	ctx context.Context,
	g Graph,
	data CommitData,
	preloaded object.Commit,
) (commitCorrespondence, object.Commit, error) {
	st := r.stateForGraph(g)
	st.mu.RLock()
	cached, ok := st.commits[data.CommitID]
	st.mu.RUnlock()
	if ok {
		return cached, preloaded, nil
	}

	authC, err := r.loadAuthoritativeCommit(ctx, data.CommitID, preloaded)
	if err != nil {
		return commitCorrespondence{}, nil, err
	}
	authTree, err := authC.Tree(ctx)
	if err != nil {
		return commitCorrespondence{}, authC, object.AttachSourceErrorID(data.CommitID, err)
	}
	authParents, err := authC.Parents(ctx)
	if err != nil {
		return commitCorrespondence{}, authC, object.AttachSourceErrorID(data.CommitID, err)
	}
	authIdent, err := authC.Committer(ctx)
	if err != nil {
		return commitCorrespondence{}, authC, object.AttachSourceErrorID(data.CommitID, err)
	}

	res := commitCorrespondence{
		topologyMatch: true,
		timeMatch:     true,
		authTime:      authIdent.When.Seconds,
	}
	if authTree.ID() != data.TreeID {
		res.topologyMatch = false
		res.mismatchErr = &object.CorruptError{
			ID:       data.CommitID,
			Location: data.Location,
			Detail:   fmt.Sprintf("commit-graph tree %s does not match object tree %s", data.TreeID, authTree.ID()),
		}
	} else if len(authParents) != len(data.ParentIDs) {
		res.topologyMatch = false
		res.mismatchErr = &object.CorruptError{
			ID:       data.CommitID,
			Location: data.Location,
			Detail:   fmt.Sprintf("commit-graph parent count %d does not match object parent count %d", len(data.ParentIDs), len(authParents)),
		}
	} else {
		for i, p := range authParents {
			if p.ID() != data.ParentIDs[i] {
				res.topologyMatch = false
				res.mismatchErr = &object.CorruptError{
					ID:       data.CommitID,
					Location: data.Location,
					Detail:   fmt.Sprintf("commit-graph parent[%d] %s does not match object parent %s", i, data.ParentIDs[i], p.ID()),
				}
				break
			}
		}
	}

	if authIdent.When.Seconds < 0 || uint64(authIdent.When.Seconds) > MaxCommitterTime || uint64(authIdent.When.Seconds) != data.RawCommitterTime {
		res.timeMatch = false
		if res.mismatchErr == nil {
			res.mismatchErr = &object.CorruptError{
				ID:       data.CommitID,
				Location: data.Location,
				Detail:   fmt.Sprintf("commit-graph committer time %d does not match authoritative time %d", data.RawCommitterTime, authIdent.When.Seconds),
			}
		}
	}

	st.mu.Lock()
	st.commits[data.CommitID] = res
	st.mu.Unlock()
	return res, authC, nil
}

// Object implements [object.Reader]. Covered commits whose store membership is
// confirmed return a commit-graph-backed [object.Commit] serving Tree and
// Parents lazily without decoding commit bytes when correspondence holds.
func (r *Reader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return r.ObjectBoundTo(ctx, id, nil)
}

// ObjectBoundTo reads id from r and binds outgoing object references on the
// returned [object.Object] directly to bound (or r when bound is nil).
func (r *Reader) ObjectBoundTo(ctx context.Context, id object.ID, bound object.Reader) (object.Object, error) {
	if r == nil {
		if ctx == nil {
			panic("commitgraph: nil context.Context is misuse")
		}
		return nil, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "commitgraph.Reader.Object",
		}
	}
	if err := object.AdmitLookup(ctx, r.format, id); err != nil {
		return nil, err
	}
	if bound == nil {
		bound = r
	}
	g, provOK, err := r.activeGraph(ctx)
	if err != nil {
		return nil, object.AttachSourceErrorID(id, err)
	}
	ov, err := r.baseOverlays(ctx)
	if err != nil {
		return nil, object.AttachSourceErrorID(id, err)
	}
	if g == nil {
		return r.delegateBaseObject(ctx, id, bound)
	}
	pos, inGraph := g.Lookup(id)
	if !inGraph {
		return r.delegateBaseObject(ctx, id, bound)
	}

	if ov.hasActiveReplace {
		data, dErr := g.CommitDataAt(pos)
		if dErr != nil {
			if r.opts.Damage == DamageFallback {
				return r.delegateBaseObject(ctx, id, bound)
			}
			var ce *object.CorruptError
			if errors.As(dErr, &ce) {
				return nil, object.AttachSourceErrorID(id, ce)
			}
			return nil, &object.CorruptError{ID: id, Location: graphLocation(g), Detail: dErr.Error()}
		}
		if r.opts.Trust == TrustVerified && !provOK && r.opts.Damage == DamageError {
			authBase := UnwrapAuthoritativeReader(r.base)
			preloadedAuth, hErr := r.ensureCommitHeldOn(ctx, authBase, id)
			if hErr == nil {
				corr, _, vErr := r.verifyCommitCorrespondence(ctx, g, data, preloadedAuth)
				if vErr != nil {
					return nil, vErr
				}
				if corr.mismatchErr != nil {
					return nil, corr.mismatchErr
				}
			} else if !errors.Is(hErr, object.ErrNotFound) {
				return nil, hErr
			}
		}
		return r.delegateBaseObject(ctx, id, bound)
	}

	preloaded, err := r.ensureCommitHeld(ctx, id)
	if err != nil {
		return nil, err
	}
	data, err := g.CommitDataAt(pos)
	if err != nil {
		if r.opts.Damage == DamageFallback {
			return r.delegateBaseObject(ctx, id, bound)
		}
		var ce *object.CorruptError
		if errors.As(err, &ce) {
			return nil, object.AttachSourceErrorID(id, ce)
		}
		return nil, &object.CorruptError{ID: id, Location: graphLocation(g), Detail: err.Error()}
	}

	var boundPreloaded object.Commit
	if preloaded != nil && r.authBaseIsBase {
		boundPreloaded = object.BindReader(preloaded, bound).(object.Commit)
	}

	if r.opts.Trust == TrustNativeChecksum || provOK {
		return &graphCommit{
			owner:       r,
			boundReader: bound,
			data:        data,
			loadedBase:  boundPreloaded,
		}, nil
	}

	corr, authC, err := r.verifyCommitCorrespondence(ctx, g, data, preloaded)
	if err != nil {
		return nil, err
	}
	if corr.mismatchErr != nil && r.opts.Damage == DamageError {
		return nil, corr.mismatchErr
	}
	if !corr.topologyMatch {
		return r.delegateBaseObject(ctx, id, bound)
	}
	var boundAuth object.Commit
	if authC != nil && r.authBaseIsBase {
		boundAuth = object.BindReader(authC, bound).(object.Commit)
	}
	return &graphCommit{
		owner:       r,
		boundReader: bound,
		data:        data,
		loadedBase:  boundAuth,
	}, nil
}

// CommitterTime implements [revision.GraphAccelerator].
func (r *Reader) CommitterTime(ctx context.Context, id object.ID) (int64, bool, error) {
	if err := object.AdmitLookup(ctx, r.format, id); err != nil {
		return 0, false, err
	}
	g, provOK, err := r.activeGraph(ctx)
	if err != nil {
		return 0, false, object.AttachSourceErrorID(id, err)
	}
	ov, err := r.baseOverlays(ctx)
	if err != nil {
		return 0, false, object.AttachSourceErrorID(id, err)
	}
	if g == nil {
		return 0, false, nil
	}
	pos, inGraph := g.Lookup(id)
	if !inGraph {
		return 0, false, nil
	}

	if ov.hasActiveReplace {
		data, dErr := g.CommitDataAt(pos)
		if dErr != nil {
			if r.opts.Damage == DamageFallback {
				return 0, false, nil
			}
			return 0, false, &object.CorruptError{ID: id, Location: graphLocation(g), Detail: dErr.Error()}
		}
		if r.opts.Trust == TrustVerified && !provOK && r.opts.Damage == DamageError {
			authBase := UnwrapAuthoritativeReader(r.base)
			preloadedAuth, hErr := r.ensureCommitHeldOn(ctx, authBase, id)
			if hErr == nil {
				corr, _, vErr := r.verifyCommitCorrespondence(ctx, g, data, preloadedAuth)
				if vErr != nil {
					return 0, false, vErr
				}
				if corr.mismatchErr != nil {
					return 0, false, corr.mismatchErr
				}
			} else if !errors.Is(hErr, object.ErrNotFound) {
				return 0, false, hErr
			}
		}
		return 0, false, nil
	}

	preloaded, err := r.ensureCommitHeld(ctx, id)
	if err != nil {
		return 0, false, err
	}
	if r.opts.Trust == TrustNativeChecksum || provOK {
		switch gv := g.(type) {
		case *File:
			rawT, tErr := gv.localRawCommitterTime(pos)
			if tErr != nil {
				if r.opts.Damage == DamageFallback {
					return 0, false, nil
				}
				return 0, false, &object.CorruptError{ID: id, Location: graphLocation(g), Detail: tErr.Error()}
			}
			return int64(rawT), true, nil
		case *Chain:
			rawT, tErr := gv.rawCommitterTimeAt(pos)
			if tErr != nil {
				if r.opts.Damage == DamageFallback {
					return 0, false, nil
				}
				return 0, false, &object.CorruptError{ID: id, Location: graphLocation(g), Detail: tErr.Error()}
			}
			return int64(rawT), true, nil
		}
	}
	data, err := g.CommitDataAt(pos)
	if err != nil {
		if r.opts.Damage == DamageFallback {
			return 0, false, nil
		}
		return 0, false, &object.CorruptError{ID: id, Location: graphLocation(g), Detail: err.Error()}
	}

	if r.opts.Trust == TrustNativeChecksum || provOK {
		return int64(data.RawCommitterTime), true, nil
	}

	corr, _, err := r.verifyCommitCorrespondence(ctx, g, data, preloaded)
	if err != nil {
		return 0, false, err
	}
	if corr.mismatchErr != nil && r.opts.Damage == DamageError {
		return 0, false, corr.mismatchErr
	}
	if !corr.timeMatch {
		// Authoritative fallback for truncated (>= 2^34) or mismatched record timestamp.
		return corr.authTime, true, nil
	}
	return int64(data.RawCommitterTime), true, nil
}

// CommitGeneration implements [revision.GraphAccelerator].
func (r *Reader) CommitGeneration(ctx context.Context, id object.ID) (topoLevel uint32, correctedDate uint64, ok bool, err error) {
	if err := object.AdmitLookup(ctx, r.format, id); err != nil {
		return 0, 0, false, err
	}
	if r.opts.DisableGenerations {
		return 0, 0, false, nil
	}
	g, provOK, err := r.activeGraph(ctx)
	if err != nil {
		return 0, 0, false, object.AttachSourceErrorID(id, err)
	}
	boundary, err := r.shallowBoundary(ctx)
	if err != nil {
		return 0, 0, false, object.AttachSourceErrorID(id, err)
	}
	if len(boundary) > 0 {
		return 0, 0, false, nil
	}
	ov, err := r.baseOverlays(ctx)
	if err != nil {
		return 0, 0, false, object.AttachSourceErrorID(id, err)
	}
	if ov.hasActiveReplace || ov.hasAnyParentOverlay() {
		return 0, 0, false, nil
	}
	if g == nil {
		return 0, 0, false, nil
	}
	pos, inGraph := g.Lookup(id)
	if !inGraph {
		return 0, 0, false, nil
	}
	preloaded, err := r.ensureCommitHeld(ctx, id)
	if err != nil {
		return 0, 0, false, err
	}
	data, err := g.CommitDataAt(pos)
	if err != nil {
		if r.opts.Damage == DamageFallback {
			return 0, 0, false, nil
		}
		return 0, 0, false, &object.CorruptError{ID: id, Location: graphLocation(g), Detail: err.Error()}
	}

	if r.opts.Trust != TrustNativeChecksum && !provOK {
		genRes, err := r.verifyGenerationSubgraph(ctx, g, pos, preloaded)
		if err != nil {
			return 0, 0, false, err
		}
		if !genRes.valid {
			if r.opts.Damage == DamageError && genRes.mismatchErr != nil {
				return 0, 0, false, genRes.mismatchErr
			}
			return 0, 0, false, nil
		}
	}

	var corr uint64
	if !r.opts.DisableCorrectedDate && g.UsesCorrectedDates() && data.HasCorrectedDate {
		corr = data.CorrectedDate
	}
	return data.TopologicalLevel, corr, true, nil
}

func (r *Reader) verifyGenerationSubgraph(
	ctx context.Context,
	g Graph,
	rootPos uint32,
	preloadedRoot object.Commit,
) (genCorrespondence, error) {
	st := r.stateForGraph(g)
	st.mu.RLock()
	if cached, ok := st.gen[rootPos]; ok {
		st.mu.RUnlock()
		return cached, nil
	}
	st.mu.RUnlock()

	visiting := make(map[uint32]bool)
	var dfs func(pos uint32, preloaded object.Commit) (genCorrespondence, CommitData, error)
	dfs = func(pos uint32, preloaded object.Commit) (genCorrespondence, CommitData, error) {
		if err := ctx.Err(); err != nil {
			return genCorrespondence{}, CommitData{}, err
		}
		data, err := g.CommitDataAt(pos)
		if err != nil {
			return genCorrespondence{
				valid:       false,
				mismatchErr: &object.CorruptError{Location: graphLocation(g), Detail: err.Error()},
			}, CommitData{}, nil
		}

		st.mu.RLock()
		cached, ok := st.gen[pos]
		st.mu.RUnlock()
		if ok {
			return cached, data, nil
		}
		if visiting[pos] {
			bad := genCorrespondence{
				valid: false,
				mismatchErr: &object.CorruptError{
					ID:       data.CommitID,
					Location: data.Location,
					Detail:   "cycle in commit-graph parent positions",
				},
			}
			return bad, data, nil
		}
		visiting[pos] = true
		defer delete(visiting, pos)

		corr, _, err := r.verifyCommitCorrespondence(ctx, g, data, preloaded)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, object.ErrStorageFailure) {
				return genCorrespondence{}, data, err
			}
			return genCorrespondence{
				valid: false,
				mismatchErr: &object.CorruptError{
					ID:       data.CommitID,
					Location: data.Location,
					Detail:   err.Error(),
				},
			}, data, nil
		}
		if !corr.topologyMatch {
			res := genCorrespondence{valid: false, mismatchErr: corr.mismatchErr}
			st.mu.Lock()
			st.gen[pos] = res
			st.mu.Unlock()
			return res, data, nil
		}
		needCorrDate := !r.opts.DisableCorrectedDate && g.UsesCorrectedDates() && data.HasCorrectedDate
		if needCorrDate && !corr.timeMatch {
			res := genCorrespondence{valid: false, mismatchErr: corr.mismatchErr}
			st.mu.Lock()
			st.gen[pos] = res
			st.mu.Unlock()
			return res, data, nil
		}

		var maxParentTopo uint32
		maxCorr := max(data.RawCommitterTime, uint64(1))
		sawZeroParentLevel := false

		for _, ppos := range data.ParentPositions {
			pGen, pData, err := dfs(ppos, nil)
			if err != nil {
				return genCorrespondence{}, data, err
			}
			if !pGen.valid {
				st.mu.Lock()
				st.gen[pos] = pGen
				st.mu.Unlock()
				return pGen, data, nil
			}
			if pData.TopologicalLevel == 0 {
				sawZeroParentLevel = true
			} else if pData.TopologicalLevel > maxParentTopo {
				maxParentTopo = pData.TopologicalLevel
			}
			if needCorrDate {
				if pData.CorrectedDate+1 > maxCorr {
					maxCorr = pData.CorrectedDate + 1
				}
			}
		}

		if data.TopologicalLevel != 0 {
			if sawZeroParentLevel {
				res := genCorrespondence{
					valid: false,
					mismatchErr: &object.CorruptError{
						ID:       data.CommitID,
						Location: data.Location,
						Detail:   "commit-graph mixes zero and non-zero topological levels",
					},
				}
				st.mu.Lock()
				st.gen[pos] = res
				st.mu.Unlock()
				return res, data, nil
			}
			wantTopo := uint32(1)
			if len(data.ParentPositions) > 0 {
				if maxParentTopo >= MaxTopologicalLevel {
					wantTopo = MaxTopologicalLevel
				} else {
					wantTopo = maxParentTopo + 1
				}
			}
			if data.TopologicalLevel != wantTopo {
				res := genCorrespondence{
					valid: false,
					mismatchErr: &object.CorruptError{
						ID:       data.CommitID,
						Location: data.Location,
						Detail:   fmt.Sprintf("commit-graph topological level %d != expected %d", data.TopologicalLevel, wantTopo),
					},
				}
				st.mu.Lock()
				st.gen[pos] = res
				st.mu.Unlock()
				return res, data, nil
			}
		}

		if needCorrDate && data.CorrectedDate != maxCorr {
			res := genCorrespondence{
				valid: false,
				mismatchErr: &object.CorruptError{
					ID:       data.CommitID,
					Location: data.Location,
					Detail:   fmt.Sprintf("commit-graph corrected date %d != expected %d", data.CorrectedDate, maxCorr),
				},
			}
			st.mu.Lock()
			st.gen[pos] = res
			st.mu.Unlock()
			return res, data, nil
		}

		okRes := genCorrespondence{valid: true}
		st.mu.Lock()
		st.gen[pos] = okRes
		st.mu.Unlock()
		return okRes, data, nil
	}

	res, _, err := dfs(rootPos, preloadedRoot)
	return res, err
}

// MayContainChangedPath implements [revision.GraphAccelerator]. It returns
// false only when a usable, version-compatible Bloom filter proves that path
// did not change relative to the commit's first parent.
func (r *Reader) MayContainChangedPath(ctx context.Context, id object.ID, path string) (bool, error) {
	if err := object.AdmitLookup(ctx, r.format, id); err != nil {
		return true, err
	}
	if r.opts.DisableBloom {
		return true, nil
	}
	g, provOK, err := r.activeGraph(ctx)
	if err != nil {
		return true, object.AttachSourceErrorID(id, err)
	}
	boundary, err := r.shallowBoundary(ctx)
	if err != nil {
		return true, object.AttachSourceErrorID(id, err)
	}
	if slices.Contains(boundary, id) {
		return true, nil
	}
	ov, err := r.baseOverlays(ctx)
	if err != nil {
		return true, object.AttachSourceErrorID(id, err)
	}
	if g == nil {
		return true, nil
	}
	if ov.hasActiveReplace {
		if r.opts.Trust == TrustVerified && !provOK && r.opts.Damage == DamageError {
			if pos, inGraph := g.Lookup(id); inGraph {
				if bf, hasBloom := g.BloomFilterFor(pos); hasBloom && !bf.IsUncomputed() {
					if r.opts.BloomVersion == BloomVersionInherit || bf.Settings().HashVersion == uint32(r.opts.BloomVersion) {
						if bf.QueryPath(path) == BloomDefinitelyNot {
							authBase := UnwrapAuthoritativeReader(r.base)
							preloadedAuth, hErr := r.ensureCommitHeldOn(ctx, authBase, id)
							if hErr == nil {
								bCorr, bErr := r.verifyCommitBloomCorrespondence(ctx, g, pos, bf, preloadedAuth)
								if bErr != nil {
									return true, bErr
								}
								if !bCorr.valid && bCorr.mismatchErr != nil {
									return true, bCorr.mismatchErr
								}
							} else if !errors.Is(hErr, object.ErrNotFound) {
								return true, hErr
							}
						}
					}
				}
			}
		}
		return true, nil
	}
	if _, matched := ov.lookupParentOverlay(id); matched {
		return true, nil
	}
	pos, inGraph := g.Lookup(id)
	if !inGraph {
		return true, nil
	}
	preloaded, err := r.ensureCommitHeld(ctx, id)
	if err != nil {
		return true, err
	}

	bf, hasBloom := g.BloomFilterFor(pos)
	if !hasBloom || bf.IsUncomputed() {
		return true, nil
	}
	if r.opts.BloomVersion != BloomVersionInherit && bf.Settings().HashVersion != uint32(r.opts.BloomVersion) {
		return true, nil
	}

	ans := bf.QueryPath(path)
	if ans != BloomDefinitelyNot {
		return true, nil
	}

	if r.opts.Trust == TrustNativeChecksum || provOK {
		return false, nil
	}

	// Under TrustVerified on an external graph without pre-established provenance,
	// verify the commit's stored Bloom filter has zero false negatives once and memoize.
	bCorr, err := r.verifyCommitBloomCorrespondence(ctx, g, pos, bf, preloaded)
	if err != nil {
		return true, err
	}
	if !bCorr.valid {
		if r.opts.Damage == DamageError && bCorr.mismatchErr != nil {
			return true, bCorr.mismatchErr
		}
		return true, nil
	}
	return false, nil
}

func (r *Reader) verifyCommitBloomCorrespondence(
	ctx context.Context,
	g Graph,
	pos uint32,
	bf BloomFilter,
	preloaded object.Commit,
) (bloomCorrespondence, error) {
	data, err := g.CommitDataAt(pos)
	if err != nil {
		return bloomCorrespondence{
			valid:       false,
			mismatchErr: &object.CorruptError{Location: graphLocation(g), Detail: err.Error()},
		}, nil
	}

	st := r.stateForGraph(g)
	st.mu.RLock()
	if cached, ok := st.bloom[data.CommitID]; ok {
		st.mu.RUnlock()
		return cached, nil
	}
	st.mu.RUnlock()

	corr, authC, err := r.verifyCommitCorrespondence(ctx, g, data, preloaded)
	if err != nil {
		return bloomCorrespondence{}, err
	}
	if !corr.topologyMatch {
		res := bloomCorrespondence{valid: false, mismatchErr: corr.mismatchErr}
		st.mu.Lock()
		st.bloom[data.CommitID] = res
		st.mu.Unlock()
		return res, nil
	}
	authC, err = r.loadAuthoritativeCommit(ctx, data.CommitID, authC)
	if err != nil {
		return bloomCorrespondence{}, err
	}
	commitTree, err := authC.Tree(ctx)
	if err != nil {
		return bloomCorrespondence{}, object.AttachSourceErrorID(data.CommitID, err)
	}
	authParents, err := authC.Parents(ctx)
	if err != nil {
		return bloomCorrespondence{}, object.AttachSourceErrorID(data.CommitID, err)
	}
	var firstParentTree object.Tree
	if len(authParents) > 0 {
		firstParentTree, err = authParents[0].Tree(ctx)
		if err != nil {
			return bloomCorrespondence{}, object.AttachSourceErrorID(authParents[0].ID(), err)
		}
	}

	keySet := make(map[string]struct{})
	for d, wErr := range diff.WalkTrees(ctx, firstParentTree, commitTree, diff.DefaultTreeWalkOptions()) {
		if wErr != nil {
			return bloomCorrespondence{}, wErr
		}
		addPathAndAncestors(keySet, d.Path)
	}
	for k := range keySet {
		if bf.QueryPath(k) == BloomDefinitelyNot {
			res := bloomCorrespondence{
				valid: false,
				mismatchErr: &object.CorruptError{
					ID:       data.CommitID,
					Location: data.Location,
					Detail:   fmt.Sprintf("Bloom filter false negative on changed path %q", k),
				},
			}
			st.mu.Lock()
			st.bloom[data.CommitID] = res
			st.mu.Unlock()
			return res, nil
		}
	}

	res := bloomCorrespondence{valid: true}
	st.mu.Lock()
	st.bloom[data.CommitID] = res
	st.mu.Unlock()
	return res, nil
}

type graphCommit struct {
	owner       *Reader
	boundReader object.Reader
	data        CommitData

	mu         sync.Mutex
	loadedBase object.Commit
}

var (
	_ object.Commit              = (*graphCommit)(nil)
	_ object.BoundReaderProvider = (*graphCommit)(nil)
)

func (c *graphCommit) activeReader() object.Reader {
	if c.boundReader != nil {
		return c.boundReader
	}
	return c.owner
}

func (c *graphCommit) Format() object.Format { return c.data.CommitID.Format() }
func (c *graphCommit) Kind() object.Kind     { return object.KindCommit }
func (c *graphCommit) ID() object.ID         { return c.data.CommitID }

func (c *graphCommit) BoundReader() object.Reader {
	if c == nil {
		return nil
	}
	return c.activeReader()
}

func (c *graphCommit) BindReader(r object.Reader) object.Object {
	if c == nil {
		return nil
	}
	if (c.boundReader == nil && r == nil) || sameComparableReader(c.boundReader, r) {
		return c
	}
	c.mu.Lock()
	loaded := c.loadedBase
	c.mu.Unlock()
	return &graphCommit{
		owner:       c.owner,
		boundReader: r,
		data:        c.data,
		loadedBase:  loaded,
	}
}

func (c *graphCommit) UnwrapObject() object.Object {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	loaded := c.loadedBase
	c.mu.Unlock()
	if loaded != nil {
		return loaded
	}
	lazy, _ := object.NewLazyObject(c.data.CommitID, object.KindCommit, nil, c.owner.base)
	return lazy
}

func (c *graphCommit) Tree(ctx context.Context) (object.Tree, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	tr, err := object.NewLazyObject(c.data.TreeID, object.KindTree, nil, c.activeReader())
	if err != nil {
		return nil, err
	}
	return tr.(object.Tree), nil
}

func (c *graphCommit) Parents(ctx context.Context) ([]object.Commit, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	parentIDs := c.data.ParentIDs
	if c.owner != nil {
		ovParents, matched, err := c.owner.lookupActiveParentOverlay(ctx, c.data.CommitID)
		if err != nil {
			return nil, object.AttachSourceErrorID(c.data.CommitID, err)
		}
		if matched {
			parentIDs = ovParents
		}
	}
	if len(parentIDs) == 0 {
		return []object.Commit{}, nil
	}
	active := c.activeReader()
	cFmt := c.Format()
	out := make([]object.Commit, len(parentIDs))
	for i, pid := range parentIDs {
		if !pid.Format().Valid() {
			return nil, &object.InvalidIDError{Format: pid.Format()}
		}
		if pid.Format() != cFmt {
			return nil, &object.FormatMismatchError{
				Expected: cFmt,
				Actual:   pid.Format(),
				ID:       pid,
			}
		}
		out[i] = &lazyGraphCommit{
			id:     pid,
			reader: active,
		}
	}
	return out, nil
}

func (c *graphCommit) resolveBase(ctx context.Context) (object.Commit, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.loadedBase != nil {
		res := c.loadedBase
		c.mu.Unlock()
		return res, nil
	}
	c.mu.Unlock()

	obj, err := c.owner.base.Object(ctx, c.data.CommitID)
	if err != nil {
		return nil, object.AttachSourceErrorID(c.data.CommitID, err)
	}
	if obj.Kind() != object.KindCommit {
		return nil, &object.UnexpectedObjectTypeError{
			ID:       c.data.CommitID,
			Expected: object.KindCommit,
			Actual:   obj.Kind(),
		}
	}
	if obj.ID() != c.data.CommitID {
		return nil, &object.CorruptError{ID: c.data.CommitID, Detail: "resolved commit ID mismatch"}
	}
	resolved := object.BindReader(obj, c.activeReader()).(object.Commit)
	c.mu.Lock()
	c.loadedBase = resolved
	c.mu.Unlock()
	return resolved, nil
}

func (c *graphCommit) Size(ctx context.Context) (uint64, error) {
	base, err := c.resolveBase(ctx)
	if err != nil {
		return 0, err
	}
	return base.Size(ctx)
}

func (c *graphCommit) Open(ctx context.Context) (io.ReadCloser, error) {
	base, err := c.resolveBase(ctx)
	if err != nil {
		return nil, err
	}
	return base.Open(ctx)
}

func (c *graphCommit) OpenSized(ctx context.Context) (io.ReadCloser, uint64, error) {
	base, err := c.resolveBase(ctx)
	if err != nil {
		return nil, 0, err
	}
	return object.OpenContentSized(ctx, base)
}

func (c *graphCommit) Author(ctx context.Context) (object.Identity, error) {
	base, err := c.resolveBase(ctx)
	if err != nil {
		return object.Identity{}, err
	}
	return base.Author(ctx)
}

func (c *graphCommit) Committer(ctx context.Context) (object.Identity, error) {
	base, err := c.resolveBase(ctx)
	if err != nil {
		return object.Identity{}, err
	}
	return base.Committer(ctx)
}

func (c *graphCommit) Encoding(ctx context.Context) (string, bool, error) {
	base, err := c.resolveBase(ctx)
	if err != nil {
		return "", false, err
	}
	return base.Encoding(ctx)
}

func (c *graphCommit) ExtraHeaders(ctx context.Context) ([]object.Header, error) {
	base, err := c.resolveBase(ctx)
	if err != nil {
		return nil, err
	}
	headers, err := base.ExtraHeaders(ctx)
	if err != nil {
		return nil, err
	}
	return slices.Clone(headers), nil
}

func (c *graphCommit) Message(ctx context.Context) (object.Content, error) {
	base, err := c.resolveBase(ctx)
	if err != nil {
		return nil, err
	}
	return base.Message(ctx)
}

// lazyGraphCommit defers resolving a parent commit through its bound Reader
// until a projection method is invoked, so both Tree(ctx) and Parents(ctx)
// hit commitgraph.Reader.Object without decoding raw commit bytes.
type lazyGraphCommit struct {
	id     object.ID
	reader object.Reader

	mu       sync.Mutex
	resolved object.Commit
}

var (
	_ object.Commit              = (*lazyGraphCommit)(nil)
	_ object.BoundReaderProvider = (*lazyGraphCommit)(nil)
)

func (c *lazyGraphCommit) Format() object.Format { return c.id.Format() }
func (c *lazyGraphCommit) Kind() object.Kind     { return object.KindCommit }
func (c *lazyGraphCommit) ID() object.ID         { return c.id }

func (c *lazyGraphCommit) BoundReader() object.Reader {
	if c == nil {
		return nil
	}
	return c.reader
}

func (c *lazyGraphCommit) BindReader(r object.Reader) object.Object {
	if c == nil {
		return nil
	}
	if (c.reader == nil && r == nil) || sameComparableReader(c.reader, r) {
		return c
	}
	return &lazyGraphCommit{id: c.id, reader: r}
}

func (c *lazyGraphCommit) UnwrapObject() object.Object {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	res := c.resolved
	c.mu.Unlock()
	if res != nil {
		return res
	}
	if c.reader == nil {
		return nil
	}
	lazy, _ := object.NewLazyObject(c.id, object.KindCommit, nil, c.reader)
	return lazy
}

func (c *lazyGraphCommit) resolve(ctx context.Context) (object.Commit, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.resolved != nil {
		res := c.resolved
		c.mu.Unlock()
		return res, nil
	}
	c.mu.Unlock()

	if c.reader == nil {
		return nil, &object.MissingObjectError{ID: c.id}
	}
	obj, err := c.reader.Object(ctx, c.id)
	if err != nil {
		return nil, object.AttachSourceErrorID(c.id, err)
	}
	if obj.Kind() != object.KindCommit {
		return nil, &object.UnexpectedObjectTypeError{
			ID:       c.id,
			Expected: object.KindCommit,
			Actual:   obj.Kind(),
		}
	}
	if obj.ID() != c.id {
		return nil, &object.CorruptError{ID: c.id, Detail: "resolved commit ID mismatch"}
	}
	bound := object.BindReader(obj, c.reader).(object.Commit)
	c.mu.Lock()
	c.resolved = bound
	c.mu.Unlock()
	return bound, nil
}

func (c *lazyGraphCommit) Tree(ctx context.Context) (object.Tree, error) {
	res, err := c.resolve(ctx)
	if err != nil {
		return nil, err
	}
	return res.Tree(ctx)
}

func (c *lazyGraphCommit) Parents(ctx context.Context) ([]object.Commit, error) {
	res, err := c.resolve(ctx)
	if err != nil {
		return nil, err
	}
	return res.Parents(ctx)
}

func (c *lazyGraphCommit) Author(ctx context.Context) (object.Identity, error) {
	res, err := c.resolve(ctx)
	if err != nil {
		return object.Identity{}, err
	}
	return res.Author(ctx)
}

func (c *lazyGraphCommit) Committer(ctx context.Context) (object.Identity, error) {
	res, err := c.resolve(ctx)
	if err != nil {
		return object.Identity{}, err
	}
	return res.Committer(ctx)
}

func (c *lazyGraphCommit) Encoding(ctx context.Context) (string, bool, error) {
	res, err := c.resolve(ctx)
	if err != nil {
		return "", false, err
	}
	return res.Encoding(ctx)
}

func (c *lazyGraphCommit) ExtraHeaders(ctx context.Context) ([]object.Header, error) {
	res, err := c.resolve(ctx)
	if err != nil {
		return nil, err
	}
	return res.ExtraHeaders(ctx)
}

func (c *lazyGraphCommit) Message(ctx context.Context) (object.Content, error) {
	res, err := c.resolve(ctx)
	if err != nil {
		return nil, err
	}
	return res.Message(ctx)
}

func (c *lazyGraphCommit) Size(ctx context.Context) (uint64, error) {
	res, err := c.resolve(ctx)
	if err != nil {
		return 0, err
	}
	return res.Size(ctx)
}

func (c *lazyGraphCommit) Open(ctx context.Context) (io.ReadCloser, error) {
	res, err := c.resolve(ctx)
	if err != nil {
		return nil, err
	}
	return res.Open(ctx)
}

func (c *lazyGraphCommit) OpenSized(ctx context.Context) (io.ReadCloser, uint64, error) {
	res, err := c.resolve(ctx)
	if err != nil {
		return nil, 0, err
	}
	return object.OpenContentSized(ctx, res)
}
